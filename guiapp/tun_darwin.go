//go:build darwin

package guiapp

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/esrrhs/gohome/loggo"
	appdns "github.com/esrrhs/yellowsocks/core/dns"
	"github.com/esrrhs/yellowsocks/core/netdial"
	"github.com/xjasonlyu/tun2socks/v2/core"
	"github.com/xjasonlyu/tun2socks/v2/core/device"
	tundev "github.com/xjasonlyu/tun2socks/v2/core/device/tun"
	tlog "github.com/xjasonlyu/tun2socks/v2/log"
	"github.com/xjasonlyu/tun2socks/v2/proxy"
	_ "github.com/xjasonlyu/tun2socks/v2/proxy/socks5"
	"github.com/xjasonlyu/tun2socks/v2/tunnel"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

// macOS TUN mode: a utun device created in-process (the app runs as root after
// the one-time authorization), pointed at the engine's SOCKS5 inbound. All
// routing decisions stay in the engine; this layer only captures traffic and
// feeds it in.
//
// Differences from the Windows shell that are deliberate:
//   - The adapter name is assigned by the kernel (utunN), so it is discovered
//     from the opened device instead of configured by name.
//   - The packet stack is created per enable and closed on disable. The
//     tun2socks global engine is single-shot, so unlike Windows we do not keep
//     it alive between toggles; a fresh stack also picks up a changed inbound
//     port.
//   - Take-over is the same two half-routes (0.0.0.0/1 + 128.0.0.0/1) plus
//     host routes for the proxy's own upstreams through the physical gateway.
//     The engine gets an interface-scoped mirror of the pair, which in turn
//     needs the physical on-link subnets re-announced inside that scope, or
//     same-subnet traffic is handed to the gateway instead of the neighbour.

// probeURL / probeProxyHost / fakeIPNet mirror the Windows watchdog constants.
const probeURL = "https://www.baidu.com"
const probeProxyHost = "www.google.com"

var fakeIPNet = func() *net.IPNet {
	_, n, err := net.ParseCIDR(appdns.DefaultFakeIPRange)
	if err != nil {
		panic("invalid DefaultFakeIPRange: " + err.Error())
	}
	return n
}()

const tunBringUpDeadline = 120 * time.Second

var tunHalfRoutes = []string{"0.0.0.0/1", "128.0.0.0/1"}

// tunHalfRoutes6 covers the whole IPv6 space with a pair of more specific
// routes, the same trick as the IPv4 pair: they win over the physical ::/0
// default without disturbing it. Clients that ship their own resolver (Firefox
// DoH / HTTPS RR) learn AAAA records that the engine's DNS hijack cannot
// suppress; without these routes those connections leave v6 directly and their
// bytes never reach the counters.
var tunHalfRoutes6 = []string{"::/1", "8000::/1"}

// tunIPv6 gives the utun a global v6 source address; its /64 also supplies the
// link-local neighbour the -interface routes resolve through.
const tunIPv6 = "fd00::1"

// tunManager owns the utun/stack lifecycle and the macOS routing state.
type tunManager struct {
	mu         sync.Mutex
	active     atomic.Bool
	bringingUp atomic.Bool
	hung       atomic.Bool
	stopped    atomic.Bool
	epoch      atomic.Uint64

	dev  device.Device
	st   *stack.Stack
	name string

	// Published for the lock-free forced teardown.
	devName    atomic.Value // string
	physIfName atomic.Value // string
	physIfIdx  atomic.Value // int
	physGw     atomic.Value // string
	upstreamRT atomic.Value // []string
	routesUp   atomic.Bool
	physScoped atomic.Bool
	lanRT      atomic.Value // []string: scoped direct routes for on-link subnets
	// IPv6 capture state, tracked separately because it is best-effort: a
	// machine without working v6 keeps the v4 tunnel untouched.
	v6Routes   atomic.Bool
	v6Scoped   atomic.Bool
	physIf6    atomic.Value // string
	physGw6    atomic.Value // string
	dnsBackup  atomic.Value // []tunDNSEntry
	rollbackFn atomic.Value // func(string)
}

type tunDNSEntry struct {
	Service string   `json:"service"`
	Servers []string `json:"servers"`
}

type tunDNSState struct {
	DNS []tunDNSEntry `json:"dns"`
}

var manager = &tunManager{}

// The functions below are the host side: they run inside the privileged helper
// daemon, never in the GUI process (the GUI talks to the helper over a Unix
// socket; see tunclient_darwin.go).
func hostTunEnable(params TunParams) error { return manager.enable(params) }
func hostTunShutdown() error               { manager.shutdown(); return nil }
func hostTunDisable() error                { return manager.disable() }
func hostTunIsActive() bool                { return manager.isActive() }

func (m *tunManager) isActive() bool { return m.active.Load() }

func hostTunStats() string {
	m := manager
	if !m.active.Load() {
		return "inactive"
	}
	if m.hung.Load() {
		return "hung"
	}
	name, _ := m.devName.Load().(string)
	gw, _ := m.physGw.Load().(string)
	thru, _ := m.upstreamRT.Load().([]string)
	return fmt.Sprintf("utun=%s physical=%s gw=%s upstreamExceptions=%d ipv6=%t", name, ifaceName(m), gw, len(thru), m.v6Routes.Load())
}

func ifaceName(m *tunManager) string {
	v, _ := m.physIfName.Load().(string)
	return v
}

func (m *tunManager) lockOrForce(what string) bool {
	deadline := time.Now().Add(3 * time.Second)
	for {
		if m.mu.TryLock() {
			return true
		}
		if time.Now().After(deadline) {
			loggo.Error("[TUN] %s: state lock still held after 3s (a bring-up or teardown is stuck)", what)
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (m *tunManager) enable(params TunParams) (err error) {
	if !isElevated() {
		return errors.New("TUN mode requires administrator rights")
	}
	if !m.lockOrForce("enable") {
		m.forceTeardown("state lock unavailable before enable (a previous bring-up is stuck)")
		return errors.New("TUN state is locked by a stuck bring-up; forced cleanup requested")
	}
	defer m.mu.Unlock()
	if m.active.Load() {
		return nil
	}
	m.stopped.Store(false)
	m.hung.Store(false)
	m.bringingUp.Store(true)
	epoch := m.epoch.Load()
	canceled := func() bool { return m.epoch.Load() != epoch }

	rollback := params.OnRollback
	if rollback == nil {
		rollback = func(string) {}
	}
	m.rollbackFn.Store(rollback)

	guardStop := make(chan struct{})
	guardDone := make(chan struct{})
	go func() {
		defer close(guardDone)
		select {
		case <-time.After(tunBringUpDeadline):
			if m.bringingUp.Load() {
				m.forceTeardown(fmt.Sprintf("bring-up did not finish within %v", tunBringUpDeadline))
			}
		case <-guardStop:
		}
	}()
	defer func() {
		m.bringingUp.Store(false)
		close(guardStop)
		<-guardDone
	}()
	defer func() {
		if r := recover(); r != nil {
			m.forceTeardown(fmt.Sprintf("panic during bring-up: %v", r))
			err = fmt.Errorf("TUN bring-up panicked: %v", r)
		}
	}()

	// 0. Undo a resolver takeover a crashed run left behind before taking a
	// fresh snapshot, otherwise the journal would record our own servers as
	// the "originals".
	recoverDNSJournal()

	// 1. Physical default route first: once the /1 routes exist, the default
	// lookup would still be physical, but reading it now keeps the ordering
	// trivially correct.
	ifName, ifIdx, gw, perr := physicalDefaultRoute()
	if perr != nil {
		m.teardownLocked()
		return fmt.Errorf("find physical default route: %w", perr)
	}
	m.physIfName.Store(ifName)
	m.physIfIdx.Store(ifIdx)
	m.physGw.Store(gw)

	// 2. Open the utun. Root is required and already checked.
	dev, derr := tundev.Open("utun", tunMTU)
	if derr != nil {
		m.teardownLocked()
		return fmt.Errorf("open utun: %w", derr)
	}
	m.dev = dev
	m.name = dev.Name()
	m.devName.Store(m.name)
	loggo.Info("[TUN] utun device %s opened", m.name)

	// 3. Address and MTU. The peer address doubles as the gateway for the
	// takeover routes; macOS creates its connected route automatically.
	for _, step := range [][]string{
		{"ifconfig", m.name, "inet", tunIPv4, tunGateway4, "netmask", "255.255.255.252"},
		{"ifconfig", m.name, "mtu", strconv.Itoa(tunMTU)},
		{"ifconfig", m.name, "up"},
	} {
		if out, e := exec.Command(step[0], step[1:]...).CombinedOutput(); e != nil {
			m.teardownLocked()
			return fmt.Errorf("%s: %v: %s", strings.Join(step, " "), e, strings.TrimSpace(string(out)))
		}
	}
	if canceled() {
		m.teardownLocked()
		return errTunBringUpCanceled
	}

	// 3b. IPv6 capture, best effort. Do it before the stacks and the default
	// routes so the teardown path always sees consistent state. Any failure
	// only warns: an IPv4 tunnel must never be lost because v6 is unusual.
	v6capture := m.prepareIPv6Locked()

	// 4. Packet stack: captured TCP/UDP is relayed into the engine's SOCKS5
	// inbound, where the normal routing, stats and DNS hijack apply.
	// Match Windows: keep tun2socks at warn level so per-flow info lines do not
	// bloat yellowsocks-tun-helper.stderr to hundreds of MB.
	if logger, lerr := tlog.NewLeveled(tlog.WarnLevel); lerr == nil {
		tlog.SetLogger(logger)
	}
	px, perr2 := proxy.Parse(&url.URL{Scheme: "socks5", Host: params.Socks5Addr})
	if perr2 != nil {
		m.teardownLocked()
		return fmt.Errorf("parse upstream proxy %s: %w", params.Socks5Addr, perr2)
	}
	tunnel.T().SetProxy(px)
	st, serr := core.CreateStack(&core.Config{
		LinkEndpoint:     dev,
		TransportHandler: tunnel.T(),
	})
	if serr != nil {
		m.teardownLocked()
		return fmt.Errorf("create packet stack: %w", serr)
	}
	m.st = st

	// 5. Host routes for the proxy's own upstream servers. The SPP library
	// dials from its own code where no socket option can be injected, so the
	// route table keeps those flows off the TUN.
	var upstream []string
	for _, ipStr := range params.UpstreamIPs {
		ip := net.ParseIP(ipStr)
		if ip == nil || ip.To4() == nil {
			continue // IPv6 upstreams are out of scope, same as Windows
		}
		if out, e := exec.Command("route", "-n", "add", "-host", ip.String(), gw).CombinedOutput(); e != nil {
			loggo.Warn("[TUN] upstream host route %s via %s: %v: %s", ip, gw, e, strings.TrimSpace(string(out)))
			continue
		}
		upstream = append(upstream, ip.String())
	}
	m.upstreamRT.Store(upstream)

	// 6b. Physical-scoped mirror of the take-over routes. The engine's own
	// dials are pinned to the physical NIC (netdial → IP_BOUND_IF). Those
	// sockets carry an interface scope, so they match this pair (scope=en0)
	// instead of the unscoped utun routes added below. Without it the engine's
	// relay/DNS traffic is dragged into the TUN and loops. Off-link application
	// traffic never matches an -ifscope route, which is exactly the split
	// needed: apps are captured, the engine is not. On-link destinations are the
	// exception (macOS prefers the scope there), handled by 6c.
	for _, netPrefix := range tunHalfRoutes {
		out, e := exec.Command("route", "-n", "add", "-net", netPrefix, gw, "-ifscope", ifName).CombinedOutput()
		if e != nil && strings.Contains(string(out), "File exists") {
			_ = exec.Command("route", "-n", "delete", "-net", netPrefix, "-ifscope", ifName).Run()
			out, e = exec.Command("route", "-n", "add", "-net", netPrefix, gw, "-ifscope", ifName).CombinedOutput()
		}
		if e != nil {
			m.teardownLocked()
			return fmt.Errorf("add physical-scoped route %s: %v: %s", netPrefix, e, strings.TrimSpace(string(out)))
		}
		m.physScoped.Store(true)
	}

	// 6c. On-link subnet exemption. The pair above has a side effect that is not
	// obvious: in the IPv4 table an interface-scoped route outranks the physical
	// interface's own connected subnet route, so a layer-2 neighbour without a
	// fresh ARP entry is looked up through the /1 mirror and sent to the gateway.
	// ICMP and the TCP handshake still complete through the router, but payload
	// flows stall (SSH hangs in the banner exchange, HTTP reads zero bytes).
	// Re-announce every on-link subnet as a scoped direct route: it is longer
	// than the /1, so it wins inside the scope, and staying scoped keeps the
	// unscoped take-over routes that capture applications untouched.
	var onLink []string
	for _, cidr := range lanPrefixes4(ifName) {
		out, e := exec.Command("route", "-n", "add", "-net", cidr, "-ifscope", ifName, "-interface", ifName).CombinedOutput()
		if e != nil && strings.Contains(string(out), "File exists") {
			_ = exec.Command("route", "-n", "delete", "-net", cidr, "-ifscope", ifName).Run()
			out, e = exec.Command("route", "-n", "add", "-net", cidr, "-ifscope", ifName, "-interface", ifName).CombinedOutput()
		}
		if e != nil {
			// Not fatal: the tunnel itself works, only same-subnet traffic keeps
			// taking the gateway detour.
			loggo.Warn("[TUN] on-link subnet %s exemption: %v: %s", cidr, e, strings.TrimSpace(string(out)))
			continue
		}
		onLink = append(onLink, cidr)
	}
	m.lanRT.Store(onLink)

	// 7. Resolver takeover: every service points at one address that the
	// adapter captures; the engine answers the :53 datagram in-process, so the
	// smart split and fake-ip apply system-wide.
	backup := snapshotDNS()
	if len(backup) > 0 {
		saveDNSJournal(backup)
		m.dnsBackup.Store(backup)
		if e := applyDNSTakeover(); e != nil {
			loggo.Warn("[TUN] apply DNS takeover: %v", e)
		}
		flushDNSCache()
	} else {
		loggo.Warn("[TUN] no network services found; DNS takeover skipped")
	}

	// 8. Default-route takeover LAST, so no packet goes into a pipeline that
	// is not ready yet. These routes are deliberately NOT scoped: unbound
	// application sockets must match them, otherwise nothing is captured.
	for _, netPrefix := range tunHalfRoutes {
		if out, e := exec.Command("route", "-n", "add", "-net", netPrefix, "-interface", m.name).CombinedOutput(); e != nil {
			m.teardownLocked()
			return fmt.Errorf("add route %s: %v: %s", netPrefix, e, strings.TrimSpace(string(out)))
		}
	}
	m.routesUp.Store(true)

	// 8b. IPv6 take-over, after the v4 one and only when both the address and
	// the physical-scoped mirror are in place. Without that mirror the engine's
	// own v6 dials (pinned to the physical NIC) would re-enter the tunnel and
	// loop, so a partial setup stays uncaptured instead.
	if v6capture {
		if m.addIPv6TakeoverLocked() {
			loggo.Info("[TUN] IPv6 captured via %s (::/1 + 8000::/1)", m.name)
		} else {
			loggo.Warn("[TUN] IPv6 take-over routes could not be installed; v6 traffic stays outside the tunnel")
		}
	}

	if canceled() {
		m.teardownLocked()
		return errTunBringUpCanceled
	}
	m.active.Store(true)
	m.bringingUp.Store(false)
	m.stopped.Store(false)
	loggo.Info("[TUN] %s up (%s/30, MTU %d); physical %s via %s; upstream exceptions: %d; on-link exemptions: %d",
		m.name, tunIPv4, tunMTU, ifName, gw, len(upstream), len(onLink))
	m.startWatchdog(params)
	m.startNetworkMonitor(params)
	return nil
}

// prepareIPv6Locked gives the utun a v6 address and installs the
// physical-scoped mirror routes that keep the engine's own v6 dials on the
// physical NIC. It reports whether IPv6 is safe to take over; every failure is
// a warning because v4 capture must survive a machine with odd v6 setup.
func (m *tunManager) prepareIPv6Locked() bool {
	gw6, if6, ok := physicalDefaultRoute6()
	if !ok {
		loggo.Info("[TUN] no IPv6 default route; IPv6 stays outside the tunnel")
		return false
	}
	if out, e := exec.Command("ifconfig", m.name, "inet6", tunIPv6, "prefixlen", "64", "up").CombinedOutput(); e != nil {
		loggo.Warn("[TUN] IPv6 address on %s: %v: %s", m.name, e, strings.TrimSpace(string(out)))
		return false
	}
	m.physIf6.Store(if6)
	m.physGw6.Store(gw6)
	m.v6Scoped.Store(true)
	scoped := true
	for _, netPrefix := range tunHalfRoutes6 {
		out, e := exec.Command("route", "-n", "add", "-inet6", "-net", netPrefix, gw6, "-ifscope", if6).CombinedOutput()
		if e != nil {
			loggo.Warn("[TUN] IPv6 physical-scoped route %s via %s: %v: %s", netPrefix, gw6, e, strings.TrimSpace(string(out)))
			scoped = false
		}
	}
	return scoped
}

// addIPv6TakeoverLocked installs the two unscoped half routes that actually put
// v6 traffic into the tunnel. Callers must have a successful prepareIPv6Locked.
func (m *tunManager) addIPv6TakeoverLocked() bool {
	// Recorded before the loop so a partial pair is still cleaned up.
	m.v6Routes.Store(true)
	ok := true
	for _, netPrefix := range tunHalfRoutes6 {
		if out, e := exec.Command("route", "-n", "add", "-inet6", "-net", netPrefix, "-interface", m.name).CombinedOutput(); e != nil {
			loggo.Warn("[TUN] IPv6 route %s via %s: %v: %s", netPrefix, m.name, e, strings.TrimSpace(string(out)))
			ok = false
		}
	}
	return ok
}

func (m *tunManager) disable() error {
	if !m.lockOrForce("disable") {
		m.forceTeardown("state lock unavailable during disable")
		return nil
	}
	defer m.mu.Unlock()
	if !m.active.Load() && m.dev == nil {
		return nil
	}
	m.teardownLocked()
	loggo.Info("[TUN] adapter down")
	return nil
}

// teardownLocked reverses enable() step by step. Callers hold m.mu.
func (m *tunManager) teardownLocked() {
	m.epoch.Add(1)
	m.stopped.Store(true)
	netdial.SetBindInterface(0)

	// 1. Routing state first: with the /1 routes gone the machine is back on
	// its physical default route even if the rest unwinds slowly.
	if name := m.name; name != "" {
		for _, netPrefix := range tunHalfRoutes {
			_ = exec.Command("route", "-n", "delete", "-net", netPrefix, "-interface", name).Run()
			_ = exec.Command("route", "-n", "delete", "-net", netPrefix, "-ifscope", name).Run()
		}
		if m.v6Routes.Swap(false) {
			for _, netPrefix := range tunHalfRoutes6 {
				_ = exec.Command("route", "-n", "delete", "-inet6", "-net", netPrefix, "-interface", name).Run()
			}
		}
	}
	m.routesUp.Store(false)
	if m.physScoped.Swap(false) {
		ifName, _ := m.physIfName.Load().(string)
		gw, _ := m.physGw.Load().(string)
		for _, netPrefix := range tunHalfRoutes {
			_ = exec.Command("route", "-n", "delete", "-net", netPrefix, gw, "-ifscope", ifName).Run()
			_ = exec.Command("route", "-n", "delete", "-net", netPrefix, "-ifscope", ifName).Run()
		}
	}
	if lan, ok := m.lanRT.Swap([]string{}).([]string); ok {
		ifName, _ := m.physIfName.Load().(string)
		for _, cidr := range lan {
			_ = exec.Command("route", "-n", "delete", "-net", cidr, "-ifscope", ifName).Run()
		}
	}
	if m.v6Scoped.Swap(false) {
		if6, _ := m.physIf6.Load().(string)
		gw6, _ := m.physGw6.Load().(string)
		for _, netPrefix := range tunHalfRoutes6 {
			_ = exec.Command("route", "-n", "delete", "-inet6", "-net", netPrefix, gw6, "-ifscope", if6).Run()
			_ = exec.Command("route", "-n", "delete", "-inet6", "-net", netPrefix, "-ifscope", if6).Run()
		}
	}

	// 2. Resolvers back before the interface disappears.
	restoreDNS()
	flushDNSCache()

	// 3. Upstream host routes.
	if thru, ok := m.upstreamRT.Load().([]string); ok {
		for _, ip := range thru {
			_ = exec.Command("route", "-n", "delete", "-host", ip).Run()
		}
	}
	m.upstreamRT.Store([]string{})

	// 4. Device first, then the stack: stack.Wait blocks until the endpoint
	// read loop returns, and that loop only exits when the device closes.
	if m.dev != nil {
		m.dev.Close()
		m.dev = nil
	}
	if m.st != nil {
		m.st.Close()
		m.st.Wait()
		m.st = nil
	}
	m.name = ""
	m.devName.Store("")
	m.active.Store(false)
}

// forceTeardown unwinds without taking m.mu; the last line of defence when a
// bring-up is stuck holding the lock.
func (m *tunManager) forceTeardown(reason string) {
	if m.stopped.Swap(true) && !m.active.Load() && !m.bringingUp.Load() {
		return
	}
	m.epoch.Add(1)
	m.hung.Store(true)
	loggo.Error("[TUN] FORCED teardown: %s", reason)

	name, _ := m.devName.Load().(string)
	if name == "" {
		name = findUtunByAddress()
	}
	if name != "" {
		for _, netPrefix := range tunHalfRoutes {
			_ = exec.Command("route", "-n", "delete", "-net", netPrefix, "-interface", name).Run()
		}
		if m.v6Routes.Swap(false) {
			for _, netPrefix := range tunHalfRoutes6 {
				_ = exec.Command("route", "-n", "delete", "-inet6", "-net", netPrefix, "-interface", name).Run()
			}
		}
		_ = exec.Command("ifconfig", name, "down").Run()
	}
	m.routesUp.Store(false)
	if m.physScoped.Swap(false) {
		ifName, _ := m.physIfName.Load().(string)
		gw, _ := m.physGw.Load().(string)
		for _, netPrefix := range tunHalfRoutes {
			_ = exec.Command("route", "-n", "delete", "-net", netPrefix, gw, "-ifscope", ifName).Run()
			_ = exec.Command("route", "-n", "delete", "-net", netPrefix, "-ifscope", ifName).Run()
		}
	}
	if lan, ok := m.lanRT.Swap([]string{}).([]string); ok {
		ifName, _ := m.physIfName.Load().(string)
		for _, cidr := range lan {
			_ = exec.Command("route", "-n", "delete", "-net", cidr, "-ifscope", ifName).Run()
		}
	}
	if m.v6Scoped.Swap(false) {
		if6, _ := m.physIf6.Load().(string)
		gw6, _ := m.physGw6.Load().(string)
		for _, netPrefix := range tunHalfRoutes6 {
			_ = exec.Command("route", "-n", "delete", "-inet6", "-net", netPrefix, gw6, "-ifscope", if6).Run()
			_ = exec.Command("route", "-n", "delete", "-inet6", "-net", netPrefix, "-ifscope", if6).Run()
		}
	}
	restoreDNS()
	flushDNSCache()
	if thru, ok := m.upstreamRT.Load().([]string); ok {
		for _, ip := range thru {
			_ = exec.Command("route", "-n", "delete", "-host", ip).Run()
		}
	}
	m.active.Store(false)
	m.bringingUp.Store(false)

	if fn, ok := m.rollbackFn.Load().(func(string)); ok && fn != nil {
		go fn(reason)
	}
}

// shutdown releases everything for process exit.
func (m *tunManager) shutdown() {
	if !m.lockOrForce("shutdown") {
		m.forceTeardown("shutdown with the state lock held")
		return
	}
	defer m.mu.Unlock()
	m.teardownLocked()
}

// findUtunByAddress locates our adapter without any recorded state: the
// address is unique to us.
func findUtunByAddress() string {
	out, err := exec.Command("ifconfig", "-l").Output()
	if err != nil {
		return ""
	}
	for _, name := range strings.Fields(string(out)) {
		if !strings.HasPrefix(name, "utun") {
			continue
		}
		detail, derr := exec.Command("ifconfig", name).Output()
		if derr == nil && strings.Contains(string(detail), tunIPv4+" ") {
			return name
		}
	}
	return ""
}

// lanPrefixes4 lists the IPv4 subnets the interface is attached to, i.e. the
// destinations it can reach at layer 2 without a router.
func lanPrefixes4(ifName string) []string {
	ifi, err := net.InterfaceByName(ifName)
	if err != nil {
		loggo.Warn("[TUN] inspect interface %s: %v", ifName, err)
		return nil
	}
	addrs, aerr := ifi.Addrs()
	if aerr != nil {
		loggo.Warn("[TUN] list addresses of %s: %v", ifName, aerr)
		return nil
	}
	return onLinkPrefixes4(addrs)
}

// onLinkPrefixes4 keeps the addresses that describe a real IPv4 subnet: a /32
// carries no neighbours to exempt, and a loopback address never reaches the
// physical link.
func onLinkPrefixes4(addrs []net.Addr) []string {
	var out []string
	for _, addr := range addrs {
		ipn, ok := addr.(*net.IPNet)
		if !ok {
			continue
		}
		ip4 := ipn.IP.To4()
		if ip4 == nil || ip4.IsLoopback() {
			continue
		}
		ones, bits := ipn.Mask.Size()
		if bits != 32 || ones >= 32 {
			continue
		}
		out = append(out, (&net.IPNet{IP: ip4.Mask(ipn.Mask), Mask: ipn.Mask}).String())
	}
	return out
}

// physicalDefaultRoute reads the current IPv4 default route and its gateway.
func physicalDefaultRoute() (ifName string, ifIdx int, gw string, err error) {
	out, rerr := exec.Command("route", "-n", "get", "default").Output()
	if rerr != nil {
		return "", 0, "", rerr
	}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, "gateway:"); ok {
			gw = strings.TrimSpace(v)
		}
		if v, ok := strings.CutPrefix(line, "interface:"); ok {
			ifName = strings.TrimSpace(v)
		}
	}
	if ifName == "" || gw == "" {
		return "", 0, "", errors.New("no IPv4 default gateway found (is the network up?)")
	}
	ifi, ierr := net.InterfaceByName(ifName)
	if ierr != nil {
		return "", 0, "", ierr
	}
	return ifName, ifi.Index, gw, nil
}

// physicalDefaultRoute6 reads the current IPv6 default route. Unlike IPv4 a
// missing v6 default is normal (v4-only network), so the caller treats the
// result as optional.
func physicalDefaultRoute6() (gw string, ifName string, ok bool) {
	out, err := exec.Command("route", "-n", "get", "-inet6", "default").Output()
	if err != nil {
		return "", "", false
	}
	return parseIPv6DefaultRoute(string(out))
}

// parseIPv6DefaultRoute extracts gateway and interface from `route -n get
// -inet6 default` output. Split out so the parsing is testable without root.
func parseIPv6DefaultRoute(out string) (gw string, ifName string, ok bool) {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if v, found := strings.CutPrefix(line, "gateway:"); found {
			gw = strings.TrimSpace(v)
		}
		if v, found := strings.CutPrefix(line, "interface:"); found {
			ifName = strings.TrimSpace(v)
		}
	}
	// A link-local gateway ("fe80::1%en0") is the normal macOS case; anything
	// empty means there is no usable v6 path.
	if gw == "" || ifName == "" {
		return "", "", false
	}
	return gw, ifName, true
}

// physNetSnapshot captures the physical routing inputs that the TUN helper's
// bypass and mirror routes depend on. When Wi-Fi switches or DHCP hands out a
// new gateway/subnet, these values change and the routes must be refreshed.
type physNetSnapshot struct {
	ifName string
	ifIdx  int
	gw     string
	lan    []string
	if6    string
	gw6    string
}

func (s physNetSnapshot) String() string {
	return fmt.Sprintf("if=%s(idx=%d) gw=%s lan=%v if6=%s gw6=%s",
		s.ifName, s.ifIdx, s.gw, s.lan, s.if6, s.gw6)
}

func physNetEqual(a, b physNetSnapshot) bool {
	if a.ifName != b.ifName || a.ifIdx != b.ifIdx || a.gw != b.gw ||
		a.if6 != b.if6 || a.gw6 != b.gw6 || len(a.lan) != len(b.lan) {
		return false
	}
	for i := range a.lan {
		if a.lan[i] != b.lan[i] {
			return false
		}
	}
	return true
}

func currentPhysNet() (physNetSnapshot, error) {
	ifName, ifIdx, gw, err := physicalDefaultRoute()
	if err != nil {
		return physNetSnapshot{}, err
	}
	lan := lanPrefixes4(ifName)
	sort.Strings(lan)
	gw6, if6, ok := physicalDefaultRoute6()
	if !ok {
		gw6, if6 = "", ""
	}
	return physNetSnapshot{
		ifName: ifName,
		ifIdx:  ifIdx,
		gw:     gw,
		lan:    lan,
		if6:    if6,
		gw6:    gw6,
	}, nil
}

func (m *tunManager) snapshotFromStateLocked() physNetSnapshot {
	ifName, _ := m.physIfName.Load().(string)
	ifIdx, _ := m.physIfIdx.Load().(int)
	gw, _ := m.physGw.Load().(string)
	rawLan, _ := m.lanRT.Load().([]string)
	lan := append([]string(nil), rawLan...)
	sort.Strings(lan)
	if6, _ := m.physIf6.Load().(string)
	gw6, _ := m.physGw6.Load().(string)
	return physNetSnapshot{
		ifName: ifName,
		ifIdx:  ifIdx,
		gw:     gw,
		lan:    lan,
		if6:    if6,
		gw6:    gw6,
	}
}

// startNetworkMonitor polls the physical default route and refreshes the
// helper's gateway-scoped, upstream-host, on-link, and IPv6 mirror routes when
// Wi-Fi or the underlying network changes.
func (m *tunManager) startNetworkMonitor(params TunParams) {
	go func() {
		epoch := m.epoch.Load()
		stale := func() bool { return m.stopped.Load() || m.epoch.Load() != epoch || !m.active.Load() }

		ticker := time.NewTicker(3 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			if stale() {
				return
			}
			next, err := currentPhysNet()
			if err != nil {
				// Temporarily offline mid-switch: wait for the next tick.
				continue
			}
			if !m.mu.TryLock() {
				continue
			}
			if stale() {
				m.mu.Unlock()
				return
			}
			cur := m.snapshotFromStateLocked()
			if !physNetEqual(cur, next) {
				m.refreshNetworkLocked(params, cur, next)
			}
			m.mu.Unlock()
		}
	}()
}

// refreshNetworkLocked updates all physical-gateway-dependent routes in place
// so TUN mode survives Wi-Fi switches without tearing down utun. Callers hold
// m.mu.
//
// Every step rewrites the existing entry in place (route change) or installs
// the new entry before dropping the old one. Deleting first — the previous
// shape — opened a window in which the engine's interface-pinned dials matched
// the TUN take-over routes instead of the physical bypass, so every dial to the
// SPP upstream failed with EADDRNOTAVAIL ("can't assign requested address") and
// two of those took the only channel down.
func (m *tunManager) refreshNetworkLocked(params TunParams, old, next physNetSnapshot) {
	loggo.Info("[TUN] physical network changed: %s -> %s; refreshing routes", old, next)

	// 1. Upstream host routes via the new gateway, swapped in place.
	var upstream []string
	for _, ipStr := range params.UpstreamIPs {
		ip := net.ParseIP(ipStr)
		if ip == nil || ip.To4() == nil {
			continue
		}
		if err := routeUpdate("-host", ip.String(), next.gw); err != nil {
			loggo.Warn("[TUN] refresh upstream host route %s via %s: %v", ip, next.gw, err)
			continue
		}
		upstream = append(upstream, ip.String())
	}
	m.upstreamRT.Store(upstream)

	// 2. IPv4 physical-scoped mirror routes. The scope (interface name) is part
	// of the route key, so when the network moved to another NIC the new pair is
	// installed first and the stale scope dropped afterwards.
	if m.physScoped.Load() && next.ifName != old.ifName {
		for _, netPrefix := range tunHalfRoutes {
			if err := routeUpdate("-net", netPrefix, next.gw, "-ifscope", next.ifName); err != nil {
				loggo.Warn("[TUN] refresh physical-scoped route %s via %s (%s): %v", netPrefix, next.gw, next.ifName, err)
			}
			_ = exec.Command("route", "-n", "delete", "-net", netPrefix, old.gw, "-ifscope", old.ifName).Run()
			_ = exec.Command("route", "-n", "delete", "-net", netPrefix, "-ifscope", old.ifName).Run()
		}
	}
	physScopedOK := false
	for _, netPrefix := range tunHalfRoutes {
		if err := routeUpdate("-net", netPrefix, next.gw, "-ifscope", next.ifName); err != nil {
			loggo.Warn("[TUN] refresh physical-scoped route %s via %s (%s): %v", netPrefix, next.gw, next.ifName, err)
			continue
		}
		physScopedOK = true
	}
	m.physScoped.Store(physScopedOK)

	// 3. On-link subnet exemptions. These depend only on the interface, so a
	// pure gateway change leaves them alone; new subnets go in before the stale
	// ones come out.
	var onLink []string
	for _, cidr := range next.lan {
		if err := routeUpdate("-net", cidr, "-ifscope", next.ifName, "-interface", next.ifName); err != nil {
			loggo.Warn("[TUN] refresh on-link subnet %s (%s): %v", cidr, next.ifName, err)
			continue
		}
		onLink = append(onLink, cidr)
	}
	for _, cidr := range old.lan {
		if next.ifName == old.ifName && containsString(next.lan, cidr) {
			continue
		}
		_ = exec.Command("route", "-n", "delete", "-net", cidr, "-ifscope", old.ifName).Run()
	}
	m.lanRT.Store(onLink)

	// 4. IPv6 mirror and takeover routes when the v6 default changed.
	if old.if6 != next.if6 || old.gw6 != next.gw6 {
		if m.v6Routes.Swap(false) && m.name != "" {
			for _, netPrefix := range tunHalfRoutes6 {
				_ = exec.Command("route", "-n", "delete", "-inet6", "-net", netPrefix, "-interface", m.name).Run()
			}
		}
		if m.v6Scoped.Swap(false) {
			for _, netPrefix := range tunHalfRoutes6 {
				_ = exec.Command("route", "-n", "delete", "-inet6", "-net", netPrefix, old.gw6, "-ifscope", old.if6).Run()
				_ = exec.Command("route", "-n", "delete", "-inet6", "-net", netPrefix, "-ifscope", old.if6).Run()
			}
		}
		m.physIf6.Store("")
		m.physGw6.Store("")
		if m.name != "" && next.if6 != "" && next.gw6 != "" {
			if m.prepareIPv6Locked() {
				if m.addIPv6TakeoverLocked() {
					loggo.Info("[TUN] IPv6 routes refreshed via %s (%s)", m.name, next.if6)
				}
			}
		}
	}

	m.physIfName.Store(next.ifName)
	m.physIfIdx.Store(next.ifIdx)
	m.physGw.Store(next.gw)
	netdial.SetBindInterface(uint32(next.ifIdx))
	flushDNSCache()
	loggo.Info("[TUN] routes refreshed: physical %s via %s; upstream exceptions: %d; on-link exemptions: %d",
		next.ifName, next.gw, len(upstream), len(onLink))
}

// routeUpdate installs a route without removing the working entry first: route
// change rewrites it in place, and when it does not exist yet add creates it.
// Only a destination the kernel reports as already present falls back to
// delete+add. A plain delete-then-add leaves a gap in which interface-pinned
// engine dials land on the TUN take-over routes and fail with EADDRNOTAVAIL.
func routeUpdate(spec ...string) error {
	changeOut, changeErr := exec.Command("route", append([]string{"-n", "change"}, spec...)...).CombinedOutput()
	if changeErr == nil {
		return nil
	}
	addOut, addErr := exec.Command("route", append([]string{"-n", "add"}, spec...)...).CombinedOutput()
	if addErr == nil {
		return nil
	}
	if strings.Contains(string(addOut), "File exists") {
		_ = exec.Command("route", append([]string{"-n", "delete"}, spec...)...).Run()
		if addOut, addErr = exec.Command("route", append([]string{"-n", "add"}, spec...)...).CombinedOutput(); addErr == nil {
			return nil
		}
	}
	return fmt.Errorf("change: %v: %s; add: %v: %s",
		changeErr, strings.TrimSpace(string(changeOut)), addErr, strings.TrimSpace(string(addOut)))
}

// containsString reports whether list holds want.
func containsString(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

// startWatchdog mirrors the Windows guard: prove the pipeline works shortly
// after enable, then keep probing; tear down after three consecutive failures.
func (m *tunManager) startWatchdog(params TunParams) {
	go func() {
		epoch := m.epoch.Load()
		stale := func() bool { return m.stopped.Load() || m.epoch.Load() != epoch }

		rollback := func(reason string) {
			loggo.Error("[TUN] watchdog rollback: %s", reason)
			_ = m.disable()
			if params.OnRollback != nil {
				params.OnRollback(reason)
			}
		}

		deadline := 6 * time.Second
		interval := 3 * time.Second
		if params.Soak > 0 {
			deadline = params.Soak
			interval = 5 * time.Second
		}
		soakStart := time.Now()
		var lastErr error
		for time.Since(soakStart) < deadline {
			time.Sleep(interval)
			if stale() {
				return
			}
			if err := pipelineProbe(); err == nil {
				lastErr = nil
				break
			} else {
				lastErr = err
				loggo.Warn("[TUN] watchdog soak probe failed: %v", err)
			}
		}
		if lastErr != nil {
			rollback(fmt.Sprintf("self-probe failed: %v", lastErr))
			return
		}
		loggo.Info("[TUN] watchdog: pipeline verified, probing every 15s")

		if err := proxiedProbe(); err != nil {
			loggo.Warn("[TUN] watchdog: proxied path not working yet: %v", err)
		}

		failures := 0
		proxyFailures := 0
		for {
			time.Sleep(15 * time.Second)
			if stale() {
				return
			}
			if err := pipelineProbe(); err != nil {
				failures++
				if failures >= 3 {
					rollback(fmt.Sprintf("pipeline dead: %v", err))
					return
				}
			} else {
				failures = 0
				if err := proxiedProbe(); err != nil {
					proxyFailures++
					if proxyFailures%4 == 1 {
						loggo.Warn("[TUN] proxied path failing (domestic still fine): %v", err)
					}
				} else {
					proxyFailures = 0
				}
			}
		}
	}()
}

// pipelineProbe fetches probeURL on a fresh connection (no keep-alive), so
// every probe re-exercises DNS instead of reusing an earlier socket.
func pipelineProbe() error {
	tr := &http.Transport{
		Proxy:             nil,
		DisableKeepAlives: true,
		ForceAttemptHTTP2: false,
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Timeout: 8 * time.Second, Transport: tr}
	resp, err := client.Get(probeURL)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return nil
}

func proxiedProbe() error {
	ips, err := net.LookupIP(probeProxyHost)
	if err != nil {
		return fmt.Errorf("resolve %s: %w", probeProxyHost, err)
	}
	var fake net.IP
	for _, ip := range ips {
		if v4 := ip.To4(); v4 != nil && fakeIPNet.Contains(v4) {
			fake = v4
			break
		}
	}
	if fake == nil {
		return fmt.Errorf("%s did not resolve to a fake address (%v): DNS hijack not in effect", probeProxyHost, ips)
	}
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(fake.String(), "443"), 6*time.Second)
	if err != nil {
		return fmt.Errorf("connect to fake %s: %w", fake, err)
	}
	_ = conn.Close()
	return nil
}

// hostRecoverTunResidue restores resolver lists a crashed run left hijacked.
func hostRecoverTunResidue() { recoverDNSJournal() }

// --- resolver takeover -----------------------------------------------------

const tunDNSJournalName = "tun-dns-state.json"

var tunStateDir = DataDir

func tunDNSJournalPath() string { return filepath.Join(tunStateDir(), tunDNSJournalName) }

func snapshotDNS() []tunDNSEntry {
	services, err := networkServices()
	if err != nil {
		loggo.Warn("[TUN] list network services: %v", err)
		return nil
	}
	out := make([]tunDNSEntry, 0, len(services))
	for _, svc := range services {
		out = append(out, tunDNSEntry{Service: svc, Servers: currentDNSServers(svc)})
	}
	return out
}

func currentDNSServers(service string) []string {
	out, err := exec.Command("networksetup", "-getdnsservers", service).Output()
	if err != nil {
		return nil
	}
	var servers []string
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.Contains(strings.ToLower(line), "aren't any") {
			continue
		}
		if net.ParseIP(line) != nil {
			servers = append(servers, line)
		}
	}
	return servers
}

func applyDNSTakeover() error {
	services, err := networkServices()
	if err != nil {
		return err
	}
	var firstErr error
	for _, svc := range services {
		if err := runNetworkSetup("-setdnsservers", svc, tunProbeDNS); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// restoreDNS puts every recorded service back to its original resolver list.
func restoreDNS() {
	if v, ok := manager.dnsBackup.Load().([]tunDNSEntry); ok && len(v) > 0 {
		restoreDNSEntries(v)
		manager.dnsBackup.Store([]tunDNSEntry{})
	} else if entries, ok := loadDNSJournal(); ok {
		// No in-memory snapshot (forced teardown): fall back to the journal.
		restoreDNSEntries(entries)
	}
	clearDNSJournal()
}

func restoreDNSEntries(entries []tunDNSEntry) {
	for _, e := range entries {
		if len(e.Servers) == 0 {
			_ = runNetworkSetup("-setdnsservers", e.Service, "Empty")
			continue
		}
		_ = runNetworkSetup(append([]string{"-setdnsservers", e.Service}, e.Servers...)...)
	}
}

func flushDNSCache() {
	_ = exec.Command("dscacheutil", "-flushcache").Run()
	_ = exec.Command("killall", "-HUP", "mDNSResponder").Run()
}

func saveDNSJournal(entries []tunDNSEntry) {
	data, err := json.MarshalIndent(tunDNSState{DNS: entries}, "", "  ")
	if err != nil {
		loggo.Warn("[TUN] encode DNS journal: %v", err)
		return
	}
	if err := os.WriteFile(tunDNSJournalPath(), data, 0o644); err != nil {
		loggo.Warn("[TUN] write DNS journal: %v", err)
	}
}

func loadDNSJournal() ([]tunDNSEntry, bool) {
	data, err := os.ReadFile(tunDNSJournalPath())
	if err != nil {
		return nil, false
	}
	var st tunDNSState
	if err := json.Unmarshal(data, &st); err != nil || len(st.DNS) == 0 {
		return nil, false
	}
	return st.DNS, true
}

func clearDNSJournal() {
	if err := os.Remove(tunDNSJournalPath()); err != nil && !os.IsNotExist(err) {
		loggo.Warn("[TUN] remove DNS journal: %v", err)
	}
}

// recoverDNSJournal restores resolvers from a journal a previous (crashed) run
// left behind.
func recoverDNSJournal() {
	entries, ok := loadDNSJournal()
	if !ok {
		return
	}
	loggo.Warn("[TUN] restoring DNS settings left behind by a previous run")
	restoreDNSEntries(entries)
	clearDNSJournal()
}
