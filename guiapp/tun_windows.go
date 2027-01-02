//go:build windows

package guiapp

import (
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf16"

	"github.com/esrrhs/gohome/loggo"
	appdns "github.com/esrrhs/yellowsocks/core/dns"
	"github.com/esrrhs/yellowsocks/core/netdial"
	tun2socks_engine "github.com/xjasonlyu/tun2socks/v2/engine"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	wintun "golang.zx2c4.com/wintun"
	wgwinipcfg "golang.zx2c4.com/wireguard/windows/tunnel/winipcfg"
)

// probeURL is a domestic HTTPS endpoint: a full GET crosses the whole
// pipeline (DNS via the adapter DNS through the TUN → capture → SOCKS5 →
// engine inbound → direct dial bound to the physical NIC) and comes back,
// matching what a real user request exercises.
const probeURL = "https://www.baidu.com"

// probeProxyHost is a name that is always routed through the upstream. Its
// answer must come back from the fake-ip pool; a real address means the DNS
// hijack is not in effect.
const probeProxyHost = "www.google.com"

// fakeIPNet is the pool the DNS layer hands out, used to recognise a fake
// answer without duplicating the range.
var fakeIPNet = func() *net.IPNet {
	_, n, err := net.ParseCIDR(appdns.DefaultFakeIPRange)
	if err != nil {
		panic("invalid DefaultFakeIPRange: " + err.Error())
	}
	return n
}()

//go:embed tun/wintun_amd64.dll
var wintunDLL []byte

// The adapter is created by tun2socks (plain "tun://YellowSocks"), so its
// device GUID is the library's; what matters here is that the SwDevice is
// bound to the creating process — when that process dies, the device and its
// takeover routes are removed with it, which is the last-resort recovery from
// a crash that never got to run teardown.

// tunBringUpDeadline bounds how long a single enable() may keep the OS in a
// half-configured state before the bring-up guard force-rolls it back. The
// normal bring-up takes a few seconds; on a loaded machine it can stretch far
// past a minute (every step shells out to netsh/PowerShell), so the deadline
// only sits above that and triggers on a genuinely hung wintun call or a stuck
// route transaction.
//
// The guard is not the only way out: forceTeardown bumps the manager epoch, and
// a bring-up that sees the bump unwinds itself instead of finalising on top of
// the teardown (see enable's cancelled checks).
const tunBringUpDeadline = 120 * time.Second

// A bring-up that is still advancing (each OS step records a beat) under a
// saturated host only gets its guard extended while it keeps making progress;
// a genuinely wedged call goes quiet and is rolled back.
const (
	tunBringUpStall = 90 * time.Second
	// On a saturated host (other processes pegging every core) every
	// PowerShell step in the bring-up can take tens of seconds; 4 minutes cut
	// off a bring-up that was still making progress, so the bounded limit
	// keeps room for a full sequence of slow steps while a genuinely wedged
	// call is still unwound.
	tunBringUpMax = 6 * time.Minute
)

// tunManager owns the tun2socks engine lifecycle and the Windows routing
// state around it.
type tunManager struct {
	mu         sync.Mutex
	active     atomic.Bool     // lock-free: the guard and disable() read it
	bringingUp atomic.Bool     // true between "touch the OS" and "verified"
	hung       atomic.Bool     // latched by forceTeardown; later calls skip mu
	stopped    atomic.Bool     // stops the pipeline watchdog
	stopMu     sync.Mutex      // serializes tun2socks Stop calls
	openHandle *wintun.Adapter // keeps our OpenAdapter reference alive
	luid       wgwinipcfg.LUID
	physIfIdx  uint32
	physLUID   wgwinipcfg.LUID
	physGw     netip.Addr
	upstreamRT []netip.Prefix // /32 routes for upstream servers on the physical adapter
	// stackUp records that the tun2socks stack was started in this process.
	// It is never stopped until exit (see enable()): the library cannot be
	// restarted, and its failure path exits the process.
	stackUp    atomic.Bool
	stackProxy string // upstream the running stack forwards into
	// dnsBackup holds the resolver lists replaced for the take-over. It is
	// published atomically as well so forceTeardown() can put them back
	// without taking mu (which a stuck enable() may hold forever).
	dnsBackup atomic.Value // []dnsOverride
	// rollbackFn is the OnRollback callback of the current run, published so
	// the forced teardown can report why the adapter disappeared.
	rollbackFn atomic.Value // func(string)
	// stopDNS releases the engine's TUN resolver (bound on the adapter
	// address). Published so the lock-free forced teardown can stop it too.
	stopDNS atomic.Value // func()
	// localDNS records that the adapter resolver is the engine's own loopback
	// socket (instead of the captured :53 hijack). Guarded by mu.
	localDNS bool
	// epoch increments on every teardown (forced or not). A bring-up captures
	// it at start and unwinds itself when it changes: forceTeardown may fire
	// while enable() is still between steps, and without this check the
	// bring-up would finish installing state on top of the teardown and report
	// success — leaving the app convinced TUN is on while the adapter is
	// empty.
	epoch atomic.Uint64
	// progressAt is the unix-nano stamp of the last bring-up step that
	// completed; the guard uses it to distinguish a slow machine from a
	// wedged call.
	progressAt atomic.Int64
}

func (m *tunManager) noteProgress() { m.progressAt.Store(time.Now().UnixNano()) }

// dnsOverride remembers one interface's resolver lists so they can be put back
// when the TUN goes down.
type dnsOverride struct {
	luid         wgwinipcfg.LUID
	alias        string // friendly name, used for the crash-recovery journal
	servers      []netip.Addr
	ipv6Servers  []netip.Addr
	ipv6Disabled bool
}

// setIPv6BindingEnabled toggles the IPv6 protocol binding on a physical
// adapter. Router-advertised IPv6 resolvers (typically fe80::1) bypass the
// IPv4-only :53 hijack and return polluted answers for proxied domains, so
// while TUN is active the IPv6 binding is disabled on physical adapters to
// force every lookup through the hijacked IPv4 resolver. It is re-enabled on
// teardown and on crash recovery.
func setIPv6BindingEnabled(alias string, enabled bool) error {
	if alias == "" {
		return errors.New("empty adapter alias")
	}
	verb := "Disable-NetAdapterBinding"
	if enabled {
		verb = "Enable-NetAdapterBinding"
	}
	escaped := strings.ReplaceAll(alias, "'", "''")
	script := fmt.Sprintf("$ErrorActionPreference='Stop'; %s -Name '%s' -ComponentID ms_tcpip6", verb, escaped)
	// Windows PowerShell 5.1 decodes -Command as ANSI, which mangles Chinese
	// adapter names; -EncodedCommand takes UTF-16LE base64 and preserves them.
	words := utf16.Encode([]rune(script))
	raw := make([]byte, 2*len(words))
	for i, w := range words {
		binary.LittleEndian.PutUint16(raw[2*i:], w)
	}
	encoded := base64.StdEncoding.EncodeToString(raw)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := hiddenCommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-EncodedCommand", encoded).CombinedOutput()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("%s %s: timed out after 30s", verb, alias)
	}
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s", verb, alias, err, strings.TrimSpace(string(out)))
	}
	return nil
}

var manager = &tunManager{}

func tunEnable(params TunParams) error { return manager.enable(params) }
func tunShutdownPlatform() error       { manager.shutdown(); return nil }
func tunDisable() error                { return manager.disable() }
func tunIsActive() bool                { return manager.isActive() }

// bindEngineToPhysical is handled inside the Windows TUN manager, which runs
// in this process and pins dials while the adapter is up.
func (a *App) bindEngineToPhysical() {}

// The Windows manager re-pins on its own network-change handling, so the GUI
// needs no separate pin monitor.
func (a *App) startEnginePinMonitor() {}

func (a *App) stopEnginePinMonitor() {}

// recoverTunResidue restores resolver lists a crashed run left hijacked.
func recoverTunResidue() { recoverDNSState() }

// tunDNSHandledInEnable reports whether the platform's bring-up starts the
// engine's TUN resolver itself. The Windows manager does, from step 4b of
// enable(), so the address and the listener appear together.
func tunDNSHandledInEnable() bool { return true }

// tunSessionStatsLive returns live TUN diagnostics for the driver/GUI. It
// never blocks on mu: a stuck bring-up must not freeze the diagnostics the
// watchdog and the GUI poll.
func tunSessionStatsLive() string {
	m := manager
	if !m.active.Load() {
		return "inactive"
	}
	if m.hung.Load() {
		return "hung"
	}
	if m.mu.TryLock() {
		defer m.mu.Unlock()
		return fmt.Sprintf("physIfIdx=%d upstreamExceptions=%d", m.physIfIdx, len(m.upstreamRT))
	}
	return "busy"
}

func (m *tunManager) isActive() bool {
	return m.active.Load()
}

// lockOrForce takes m.mu, giving up when a bring-up or teardown is stuck on
// it. A hung enable() holds the lock forever, and every later disable would
// block on it — the user could then never switch TUN off, and the watchdog
// could never roll back. Returning false tells the caller to unwind with the
// lock-free path instead.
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
	if !m.lockOrForce("enable") {
		m.forceTeardown("state lock unavailable before enable (a previous bring-up is stuck)")
		return errors.New("TUN state is locked by a stuck bring-up; forced cleanup requested")
	}
	defer m.mu.Unlock()
	if m.active.Load() {
		return errors.New("TUN mode already active")
	}
	m.stopped.Store(false)
	m.hung.Store(false)
	m.bringingUp.Store(true)
	// The bring-up epoch: any teardown that happens from here on (the guard,
	// a user toggle racing through forceTeardown) bumps it, and every check
	// below turns that into a clean unwind instead of a half-installed state.
	epoch := m.epoch.Load()
	canceled := func() bool { return m.epoch.Load() != epoch }
	// atomic.Value panics on a nil store, and the callback is published so
	// the forced teardown can report a rollback it did not initiate.
	rollback := params.OnRollback
	if rollback == nil {
		rollback = func(string) {}
	}
	m.rollbackFn.Store(rollback)

	// Bring-up guard: a hung wintun/tun2socks call must never leave the
	// machine routed into a half-built adapter. This goroutine does not take
	// m.mu — if enable() deadlocks while holding it, the guard is the only
	// thing that can still unwind the routing state. It is disarmed as soon
	// as enable() returns (success or failure).
	m.noteProgress()
	guardStop := make(chan struct{})
	guardDone := make(chan struct{})
	go func() {
		defer close(guardDone)
		// A heavily loaded machine can spend minutes in PowerShell/WMI/tun2socks
		// setup before the bring-up finishes. Extend the guard while steps are
		// still completing or the host is saturated, bounded so a genuinely
		// wedged call is still unwound.
		start := time.Now()
		timer := time.NewTimer(tunBringUpDeadline)
		defer timer.Stop()
		for {
			select {
			case <-guardStop:
				return
			case <-timer.C:
				if !m.bringingUp.Load() {
					return
				}
				elapsed := time.Since(start)
				idle := time.Since(time.Unix(0, m.progressAt.Load()))
				busy := systemBusy()
				if elapsed < tunBringUpMax && (idle < tunBringUpStall || busy) {
					why := fmt.Sprintf("last step finished %v ago", idle.Round(time.Second))
					if busy {
						why += ", system under heavy CPU load"
					}
					loggo.Warn("[TUN] bring-up still advancing after %v (%s); extending guard (limit %v)",
						elapsed.Round(time.Second), why, tunBringUpMax)
					timer.Reset(15 * time.Second)
					continue
				}
				m.forceTeardown(fmt.Sprintf("bring-up did not finish within %v", elapsed.Round(time.Second)))
				return
			}
		}
	}()
	// Registered after the unlock defer, so it runs BEFORE the lock is
	// released: the guard is never left armed against a finished bring-up.
	defer func() {
		m.bringingUp.Store(false)
		close(guardStop)
		<-guardDone
	}()
	// A panic in the middle of the OS setup would otherwise leave the
	// adapter up with the takeover routes installed.
	defer func() {
		if r := recover(); r != nil {
			m.forceTeardown(fmt.Sprintf("panic during bring-up: %v", r))
			err = fmt.Errorf("TUN bring-up panicked: %v", r)
		}
	}()
	var perr error

	// 1. wintun.dll on disk: the standalone wintun module loads it with
	// LoadLibraryEx from the application directory (or System32).
	if err := ensureWintunDLL(); err != nil {
		return fmt.Errorf("prepare wintun.dll: %w", err)
	}
	m.noteProgress()

	// 1b. Pin every engine dial to the physical adapter BEFORE the capture
	// point exists.
	//
	// wintun leaves its adapter device behind between processes, so at this
	// point the adapter may still carry the previous run's 198.18.0.1 address,
	// resolver and takeover routes. The tun2socks stack starts reading from it
	// during step 2 and Windows immediately sends it DNS queries (the adapter
	// resolver still points at 223.5.5.5). With no interface pin those queries
	// are sent back through the takeover route into the adapter, captured
	// again, and every round trip allocates a fresh UDP flow — a feedback loop
	// that exhausts the machine's UDP port space (and with it DNS) before the
	// bring-up below ever reaches the pinning step. Setting the pin first makes
	// the relay's very first socket leave through the physical NIC.
	excludeLUID, _ := luidByName(tunAdapterName)
	m.physIfIdx, m.physGw, perr = physicalDefaultRoute(excludeLUID)
	if perr != nil {
		m.teardownLocked()
		return fmt.Errorf("find physical default route: %w", perr)
	}
	m.physLUID, perr = wgwinipcfg.LUIDFromIndex(m.physIfIdx)
	if perr != nil {
		m.teardownLocked()
		return fmt.Errorf("resolve physical interface LUID: %w", perr)
	}
	netdial.SetBindInterface(m.physIfIdx)
	m.noteProgress()

	// 1c. Clear what a previous run left on the adapter device, still before
	// the stack reads from it. A surviving address, resolver or takeover route
	// makes Windows route traffic into a pipeline that is not built yet; the
	// bring-up below installs all three again, so nothing here is needed for
	// this run.
	if excludeLUID != 0 {
		family := wgwinipcfg.AddressFamily(windows.AF_INET)
		_ = excludeLUID.FlushRoutes(family)
		_ = excludeLUID.FlushIPAddresses(family)
		_ = excludeLUID.FlushDNS(family)
		m.noteProgress()
	}

	// 2. The tun2socks engine creates the wintun adapter itself, the gvisor
	// stack, and forwards every captured flow into the engine's SOCKS5
	// inbound — the same proxy Clash Verge's kernel forwards into.
	//
	// The stack is started AT MOST ONCE per process. tun2socks v2 keeps its
	// device/stack in package globals: Stop() closes them but leaves the
	// globals set, and a later Start() runs against that torn-down state —
	// on failure it calls log.Fatalf, which exits the process. Turning TUN
	// off and on again would therefore kill the GUI (silently: the fatal
	// line goes to a console that dies with the process). Keeping the stack
	// alive and treating "TUN off" as "remove the capture point" (the
	// adapter address and the takeover routes) is what Clash does too, and
	// it makes toggling instant instead of a full adapter rebuild.
	if !m.stackUp.Load() {
		tun2socks_engine.Insert(&tun2socks_engine.Key{
			Device: "tun://" + tunAdapterName,
			Proxy:  "socks5://" + params.Socks5Addr,
			// tun2socks logs one "[UDP] src <-> dst" info line per flow at
			// info level, which grows the captured stderr file by hundreds
			// of KB/min under real traffic. Warn keeps dial failures and
			// other fault signals while dropping per-connection chatter.
			LogLevel:   "warn",
			MTU:        tunMTU,
			UDPTimeout: 60 * time.Second,
		})
		tun2socks_engine.Start()
		m.stackUp.Store(true)
		m.stackProxy = params.Socks5Addr
		m.noteProgress()
	} else if m.stackProxy != params.Socks5Addr {
		// The captured flows must reach the engine's inbound on the address
		// it listens on now. Re-pointing the stack means restarting it,
		// which cannot be done safely in-process, so refuse instead of
		// risking an exit or a silently dead pipeline.
		return uiErr("err.tunPortChanged", map[string]string{
			"from": m.stackProxy,
			"to":   params.Socks5Addr,
		})
	}
	// Starting tun2socks is the slow step (on a loaded machine it can take
	// most of a minute): re-check right after it before any routing state is
	// touched.
	if canceled() {
		m.teardownLocked()
		return errTunBringUpCanceled
	}

	// 3. The adapter now exists: grab its LUID for the routing config.
	// OpenAdapter keeps a second handle open for the lifetime of the
	// process; NEVER close it (WintunCloseAdapter removes the adapter
	// instance, and the next enable would have nothing to route into). It is
	// released only when the app exits, after which the process-bound
	// SwDevice is removed too, self-healing leftovers.
	adapterDev := m.openHandle
	if adapterDev == nil {
		opened, oerr := openAdapterRetry(tunAdapterName, 5*time.Second)
		if oerr != nil {
			m.teardownLocked()
			return fmt.Errorf("open TUN adapter: %w", oerr)
		}
		adapterDev = opened
		m.openHandle = adapterDev
	}
	luid := adapterDev.LUID()
	tunLUID := wgwinipcfg.LUID(luid)
	m.luid = tunLUID
	m.noteProgress()

	// 4. Addresses FIRST: routes added before the interface owns an address
	// sit in a half-valid state that Windows never uses for delivery. The
	// /30 gives the adapter a connected subnet whose PEER (198.18.0.2)
	// serves as the route gateway and the advertised DNS — sing-tun's
	// Windows configuration exactly.
	addresses := []netip.Prefix{
		netip.MustParsePrefix(tunIPv4 + "/30"),
	}
	if err := tunLUID.SetIPAddresses(addresses); err != nil {
		m.teardownLocked()
		return fmt.Errorf("assign TUN address: %w", err)
	}
	m.noteProgress()

	// 4b. The engine's resolver, bound on the address that was just assigned.
	//
	// The system resolver then hands its queries to this process directly:
	// 198.18.0.1 is a local address, so the packet never enters the wintun
	// capture or the SOCKS5 UDP relay. That is what keeps name resolution
	// working when the forwarding pipeline is slow or broken — the earlier
	// design published a public resolver on the adapter and answered it from
	// inside the captured UDP relay, which turned any stall in that pipeline
	// into a machine-wide "no such host" while the adapter still swallowed the
	// traffic.
	//
	// The listener must exist before the adapter publishes its DNS server:
	// queries would otherwise be sent to a socket nobody owns.
	var stopDNS func()
	if params.StopDNSListener != nil {
		stopDNS = params.StopDNSListener
	}
	m.stopDNS.Store(stopDNS)
	m.localDNS = false
	if params.StartDNSListener != nil {
		if derr := params.StartDNSListener(tunDNSAddr); derr != nil {
			// Without the local socket there is nothing to point the adapter
			// at: fall back to the old hijack path, which at least answers as
			// long as the pipeline is healthy.
			loggo.Warn("[TUN] cannot bind the resolver on %s: %v; falling back to the captured :53 hijack", tunDNSAddr, derr)
		} else {
			m.localDNS = true
		}
	}
	m.noteProgress()

	// 5. Interface tuning (mirrors wireguard-windows / sing-tun): router
	// discovery and DAD off (the address must be usable instantly, not sit
	// tentative while traffic black-holes), fixed MTU, and an interface
	// metric of 0 so the takeover routes win immediately.
	//
	// IP forwarding MUST stay off. With forwarding enabled tcpip.sys treats
	// the machine as a router for packets arriving on this interface: an
	// inbound SYN-ACK is not delivered to the local TCP stack, Windows emits
	// an ICMP redirect ("198.18.0.1 to net 198.18.0.1") and resets the
	// connection. pktmon shows the exact sequence — SYN, a correct
	// SYN-ACK, ICMP redirect, RST — and tun2socks consequently reports
	// "connection was refused" for every TCP forward while UDP (which has no
	// handshake to lose) keeps working.
	ipif, err := tunLUID.IPInterface(wgwinipcfg.AddressFamily(windows.AF_INET))
	if err != nil {
		m.teardownLocked()
		return fmt.Errorf("read IP interface: %w", err)
	}
	ipif.ForwardingEnabled = false
	ipif.RouterDiscoveryBehavior = wgwinipcfg.RouterDiscoveryDisabled
	ipif.DadTransmits = 0
	ipif.ManagedAddressConfigurationSupported = false
	ipif.OtherStatefulConfigurationSupported = false
	ipif.NLMTU = tunMTU
	ipif.UseAutomaticMetric = false
	ipif.Metric = 0
	if err := ipif.Set(); err != nil {
		m.teardownLocked()
		return fmt.Errorf("apply interface tuning: %w", err)
	}
	m.noteProgress()

	// 6. Default-route takeover as two half-routes (0.0.0.0/1 + 128.0.0.0/1)
	// so the physical default route stays in place as the fallback when the
	// TUN goes down.
	//
	// NextHop is the zero address = ON-LINK, which is mandatory for wintun:
	// it is a pure L3 adapter (NdisMediumIP) that cannot resolve neighbours
	// (New-NetNeighbor -LinkLayerAddress fails with "does not support
	// setting LinkLayerAddress").
	//
	// On-link routes (NextHop 0.0.0.0) are NOT usable here either: they turn
	// every destination into a directly-connected neighbour, Windows starts
	// neighbour unreachability detection for each of them, and since an L3
	// adapter can never answer, popular destinations end up "Unreachable" in
	// the neighbour table — traffic then dies a few seconds after enable.
	//
	// The working combination is a gateway next hop plus a PERMANENT
	// neighbour entry for that gateway that carries no link-layer address:
	// Windows keeps the entry reachable, so it never probes, and the packets
	// are handed to wintun, which needs no L2 address at all.
	gateway := netip.MustParseAddr(tunGateway4)
	halfs := []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/1"),
		netip.MustParsePrefix("128.0.0.0/1"),
	}
	routesFor := func() []*wgwinipcfg.RouteData {
		var out []*wgwinipcfg.RouteData
		for _, half := range halfs {
			out = append(out, &wgwinipcfg.RouteData{
				Destination: half,
				NextHop:     gateway,
				Metric:      0,
			})
		}
		return out
	}
	// Permanent gateway neighbour, best effort: Windows rejects the
	// LinkLayerAddress form on this media type, but accepts the entry without
	// one, which is all the stack needs to stop probing.
	ps := fmt.Sprintf("New-NetNeighbor -InterfaceAlias '%s' -IPAddress %s -State Permanent -PolicyStore ActiveStore -ErrorAction Stop",
		tunAdapterName, tunGateway4)
	if output, nerr := hiddenCommand("powershell", "-NoProfile", "-Command", ps).CombinedOutput(); nerr != nil {
		text := string(output)
		if strings.Contains(strings.ToLower(text), "already exists") || strings.Contains(text, "已存在") {
			// Retries after a torn-down bring-up find the permanent entry
			// left behind on the adapter; it is exactly the entry wanted.
			loggo.Info("[TUN] permanent gateway neighbour %s already present", tunGateway4)
		} else {
			loggo.Warn("[TUN] permanent gateway neighbour %s: %v: %s", tunGateway4, nerr, text)
		}
	}
	m.noteProgress()
	// The takeover routes (0.0.0.0/1 + 128.0.0.0/1) are installed LAST, in
	// step 11: they are the capture point, so nothing may be routed into the
	// adapter until the stack, resolver, policy and firewall are all ready.
	// Installing them here used to black-hole the whole machine for minutes
	// whenever a PowerShell step ran slowly on a loaded host.

	// 6b. Firewall: the adapter is created as a Public network where Windows
	// blocks inbound, and every answer tun2socks injects into wintun is
	// inbound on it. Without this rule the tunnel forwards requests and the
	// replies are dropped, which looks exactly like a dead pipeline.
	if err := setTunFirewallRules(true); err != nil {
		// Without the inbound allow rule every reply tun2socks writes back
		// into wintun is dropped: installing the capture routes would only
		// black-hole the machine. Abort before touching the routing table.
		m.teardownLocked()
		return fmt.Errorf("inbound firewall rule: %w", err)
	}
	m.noteProgress()

	// 7. Adapter DNS: the engine's resolver on loopback, so the query is
	// delivered locally to this process (see step 4b) and answered through the
	// smart resolver, with a fake-ip for proxied domains.
	//
	// No public resolver is published here on purpose. The earlier design put
	// 223.5.5.5 on the adapter and answered it from inside the captured UDP
	// relay, so every lookup depended on the whole pipeline being healthy: one
	// stalled hop left the machine unable to resolve anything at all.
	//
	// Do NOT call wgwinipcfg's LUID.FlushDNS here: it is implemented as
	// SetDNS(family, nil, nil), which CLEARS the very servers just set.
	// Resolver-cache invalidation is a separate concern and is done through
	// ipconfig /flushdns below.
	dnsServer := tunProbeDNS
	if m.localDNS {
		dnsServer = tunDNSHost
	}
	if err := tunLUID.SetDNS(
		wgwinipcfg.AddressFamily(windows.AF_INET),
		[]netip.Addr{netip.MustParseAddr(dnsServer)}, []string{},
	); err != nil {
		if !m.localDNS {
			m.teardownLocked()
			return fmt.Errorf("set TUN DNS: %w", err)
		}
		// Windows rejects a loopback resolver on some builds. The hijack is
		// weaker (it needs the pipeline) but keeps the adapter usable.
		loggo.Warn("[TUN] the system refused %s as the adapter resolver: %v; falling back to the captured :53 hijack", tunDNSHost, err)
		m.localDNS = false
		if serr := tunLUID.SetDNS(
			wgwinipcfg.AddressFamily(windows.AF_INET),
			[]netip.Addr{netip.MustParseAddr(tunProbeDNS)}, []string{},
		); serr != nil {
			m.teardownLocked()
			return fmt.Errorf("set TUN DNS: %w", serr)
		}
	}
	m.noteProgress()
	// The cache still holds answers learned before the takeover (polluted
	// real IPs for proxied names): without this flush the first lookups of
	// every domain return those stale records and skip fake-ip entirely.
	if output, ferr := hiddenCommand("ipconfig", "/flushdns").CombinedOutput(); ferr != nil {
		loggo.Warn("[TUN] flush resolver cache: %v: %s", ferr, string(output))
	}
	m.noteProgress()
	// Windows answers a lookup by asking EVERY interface's DNS servers in
	// parallel and taking the first reply ("smart multi-homed name
	// resolution"). The physical NIC's resolver answers a polluted record in
	// milliseconds, so without turning that behaviour off the TUN's fake-ip
	// answer loses the race and proxied names keep resolving to blocked real
	// addresses. This is the same policy Clash/sing-box apply on Windows.
	if err := setSmartResolutionDisabled(true); err != nil {
		loggo.Warn("[TUN] disable smart name resolution: %v", err)
	}
	m.noteProgress()
	// No service restart follows, on purpose. Dnscache is registered without
	// SERVICE_ACCEPT_STOP, so `Restart-Service -Force` can never stop it: it
	// sat on the stop request for the full service timeout and then failed
	// with "cannot stop the DNS Client service", which cost ~8s of the
	// bring-up on every single start while changing nothing. The policy is a
	// registry value the client watches, so writing it is the whole job, and
	// one more flush covers any answer cached between the first flush and the
	// policy write.
	if output, ferr := hiddenCommand("ipconfig", "/flushdns").CombinedOutput(); ferr != nil {
		loggo.Warn("[TUN] flush resolver cache after policy: %v: %s", ferr, string(output))
	}
	m.noteProgress()
	if servers, serr := tunLUID.DNS(); serr != nil {
		loggo.Warn("[TUN] read back TUN DNS: %v", serr)
	} else if len(servers) == 0 {
		loggo.Warn("[TUN] TUN adapter has no IPv4 DNS server: system lookups will stay on the physical adapters")
	}
	// Undo a take-over a previous (older) run may have left behind: earlier
	// builds pointed every physical adapter at a public resolver, and a crash
	// left that in place.
	recoverDNSState()
	m.disablePhysicalIPv6Resolvers(tunLUID)
	m.noteProgress()

	// 9. The engine's dials were pinned to the physical adapter in step 1b,
	// before the capture point could see a single packet, so there is nothing
	// left to pin here.

	// 10. /32 exceptions for the proxy's own upstream servers: the SPP
	// library dials from code where no socket option can be injected, so
	// those flows are kept off the TUN at the routing layer.
	//
	// An "already exists" answer is not success: it means a previous run (or
	// another adapter now gone) left a route for this prefix, and if it points
	// at a dead interface the proxy's own tunnel would be black-holed. Replace
	// it so the route is this run's — and therefore gets removed on teardown.
	for _, ipStr := range params.UpstreamIPs {
		ip := netip.MustParseAddr(ipStr)
		prefix := netip.PrefixFrom(ip, ip.BitLen())
		if err := m.physLUID.AddRoute(prefix, m.physGw, 1); err != nil {
			// Delete is best effort: the stale route may live on an
			// interface that no longer exists.
			_ = m.physLUID.DeleteRoute(prefix, m.physGw)
			if derr := m.physLUID.AddRoute(prefix, m.physGw, 1); derr != nil {
				loggo.Warn("[TUN] upstream /32 route %s via %s: %v (after replacing a stale route: %v)",
					prefix, m.physGw, derr, err)
				continue
			}
			loggo.Info("[TUN] upstream /32 route %s replaced a stale entry", prefix)
		}
		m.upstreamRT = append(m.upstreamRT, prefix)
	}
	m.noteProgress()

	// The two earlier flushes ran BEFORE overridePhysicalDNS, which shells out
	// to PowerShell for every adapter and can take tens of seconds. During that
	// window Windows' DNS Client still has half-updated resolver lists and can
	// cache negative answers (which surface as "no such host") or polluted
	// records from the old resolvers. Flush once more now that the takeover and
	// the exception routes are fully installed, so the first real lookup goes
	// through the hijacked :53 path.
	if output, ferr := hiddenCommand("ipconfig", "/flushdns").CombinedOutput(); ferr != nil {
		loggo.Warn("[TUN] flush resolver cache after DNS take-over: %v: %s", ferr, string(output))
	}
	m.noteProgress()

	// 11. Capture point LAST: the two /1 routes pull every packet into the
	// adapter. Everything the pipeline needs (stack, address, in-process
	// resolver, policy, firewall rule, upstream exceptions) is already in
	// place, so the window in which traffic can enter a not-yet-ready
	// pipeline is a single route-table update instead of the whole slow
	// bring-up (PowerShell steps can take tens of seconds on a loaded host).
	// Do NOT FlushRoutes on the adapter here: it also deletes the connected
	// 198.18.0.0/30 route Windows created with the adapter address, and
	// without it the gateway 198.18.0.2 is no longer on-link, so every packet
	// sent to the /1 routes' next hop is dropped. Remove only stale copies of
	// the takeover halves instead; step 1c already flushed anything a previous
	// run left behind.
	for _, half := range halfs {
		_ = tunLUID.DeleteRoute(half, gateway)
	}
	if err := tunLUID.AddRoutes(routesFor()); err != nil {
		m.teardownLocked()
		return fmt.Errorf("add v4 routes: %w", err)
	}
	m.noteProgress()

	// Final gate: if the guard (or a racing disable) tore the state down after
	// the slow steps, publishing success now would overwrite that teardown's
	// flags and leave the app convinced TUN is up on an empty adapter.
	if canceled() {
		m.teardownLocked()
		loggo.Warn("[TUN] bring-up was cancelled by a concurrent teardown; state unwound")
		return errTunBringUpCanceled
	}
	resolver := "captured :53 hijack (pipeline-dependent)"
	if m.localDNS {
		resolver = tunDNSAddr + " (in-process)"
	}
	loggo.Info("[TUN] resolver for system lookups: %s", resolver)
	// Publish order matters: `active` first, `stopped` last. A forceTeardown
	// landing between the two leaves `stopped` set, so the watchdog started
	// below exits -- but that teardown also fired OnRollback, and the armed
	// retry re-enables (applyTun checks the manager, not the flag). The reverse
	// order would leave the adapter flushed, `stopped` cleared and no watchdog.
	m.active.Store(true)
	m.bringingUp.Store(false)
	m.stopped.Store(false)
	loggo.Info("[TUN] adapter %s up (%s/30, MTU %d); physical iface #%d via %s; upstream exceptions: %d",
		tunAdapterName, tunIPv4, tunMTU, m.physIfIdx, m.physGw, len(m.upstreamRT))
	m.startWatchdog(params)
	return nil
}

func (m *tunManager) disable() error {
	if !m.lockOrForce("disable") {
		// enable() (or a previous teardown) is stuck holding the lock. The
		// only way to get the user's network back is the lock-free path.
		m.forceTeardown("state lock unavailable during disable")
		return nil
	}
	defer m.mu.Unlock()
	if !m.active.Load() {
		return nil
	}
	m.teardownLocked()
	loggo.Info("[TUN] adapter %s down", tunAdapterName)
	return nil
}

// teardownLocked reverses enable() step by step. Safe on partially built
// state: everything below tolerates nils. Callers hold m.mu.
func (m *tunManager) teardownLocked() {
	// Cancel any bring-up that is still between steps: it must not finish
	// installing state after this teardown (see enable's cancelled checks).
	m.epoch.Add(1)
	m.stopped.Store(true)
	netdial.SetBindInterface(0)

	// 1. Routing state down first: nothing new may be routed into the dead
	// pipeline while the unwind continues.
	if m.luid != 0 {
		family := wgwinipcfg.AddressFamily(windows.AF_INET)
		_ = m.luid.FlushRoutes(family)      // removes the /1 takeover routes
		_ = m.luid.FlushIPAddresses(family) // removes 198.18.0.1
		_ = m.luid.FlushDNS(family)
		m.luid = 0
	}
	// Put the interfaces' own resolvers back before the policy is released:
	// with the TUN gone the physical adapters must answer lookups again.
	m.stopTUNDNS()
	m.restorePhysicalDNS()
	// Restore the resolver policy: with the TUN gone the physical adapters
	// must answer lookups again, and a stale policy would keep them from
	// being consulted.
	if err := setSmartResolutionDisabled(false); err != nil {
		loggo.Warn("[TUN] restore smart name resolution: %v", err)
	}
	_, _ = hiddenCommand("ipconfig", "/flushdns").CombinedOutput()
	for _, prefix := range m.upstreamRT {
		if err := m.physLUID.DeleteRoute(prefix, m.physGw); err != nil {
			loggo.Warn("[TUN] delete upstream route %s: %v", prefix, err)
		}
	}
	m.upstreamRT = nil
	// Firewall rule cleanup last: loading the PowerShell firewall module is
	// the slowest step on a saturated host (tens of seconds), and the rule is
	// harmless without the adapter's routes. Running it here keeps the
	// network-restoring steps ahead of it.
	if err := setTunFirewallRules(false); err != nil {
		loggo.Warn("[TUN] %v", err)
	}

	// 2. The tun2socks stack and our adapter handle stay up on purpose: the
	// library is single-shot per process (see enable), and with no address
	// and no route on the adapter it captures nothing, so the machine is
	// back on its own default route. The next enable reuses both, which is
	// also why toggling is fast.
	m.active.Store(false)
}

// stopStack shuts tun2socks down for good. Only valid on the way out of the
// process: the library cannot be started again afterwards.
func (m *tunManager) stopStack() {
	if !m.stackUp.CompareAndSwap(true, false) {
		return
	}
	if m.stopMu.TryLock() {
		tun2socks_engine.Stop()
		m.stopMu.Unlock()
	}
}

// forceTeardown unwinds the TUN state WITHOUT taking m.mu.
//
// It is the last line of defence: enable() holds mu for the whole bring-up,
// so if a wintun/tun2socks call deadlocks inside it, both the pipeline
// watchdog's rollback and a user toggle would block on that lock forever —
// leaving the machine routed into a pipeline that never answers. Everything
// here reads only atomics or re-discovers state from the OS, and every step
// is best effort, so it makes progress (and gives the network back) even in
// that state.
func (m *tunManager) forceTeardown(reason string) {
	if m.stopped.Swap(true) && !m.active.Load() && !m.bringingUp.Load() {
		return // already unwound and nothing was up
	}
	// First thing: cancel any in-flight bring-up. enable() checks the epoch
	// after its slow steps and unwinds instead of finalising on top of this
	// teardown.
	m.epoch.Add(1)
	m.hung.Store(true)
	loggo.Error("[TUN] FORCED teardown: %s", reason)

	// 1. Routing state first: find our adapter by name (the LUID may never
	// have been stored if the bring-up died early) and drop its takeover
	// routes, address and resolver. With no /1 route left, traffic falls
	// back to the physical default route even if the adapter lingers.
	family := wgwinipcfg.AddressFamily(windows.AF_INET)
	if luid, ok := luidByName(tunAdapterName); ok {
		_ = luid.FlushRoutes(family)
		_ = luid.FlushIPAddresses(family)
		_ = luid.FlushDNS(family)
	}
	// 2. Resolvers back on every interface we redirected, and the
	// multi-homed policy released, before anything else can fail.
	m.stopTUNDNS()
	m.restorePhysicalDNS()
	if err := setSmartResolutionDisabled(false); err != nil {
		loggo.Warn("[TUN] forced teardown: restore smart name resolution: %v", err)
	}
	_, _ = hiddenCommand("ipconfig", "/flushdns").CombinedOutput()
	if err := setTunFirewallRules(false); err != nil {
		loggo.Warn("[TUN] forced teardown: %v", err)
	}

	// 3. The tun2socks stack is deliberately left running: with the adapter's
	// address and routes gone it captures nothing, and stopping it would be
	// both unnecessary and unsafe (single-shot library). Everything that can
	// block is above; this path never waits on the stack.

	m.active.Store(false)
	m.bringingUp.Store(false)

	// 4. Tell the UI why the adapter vanished so the user is not left with a
	// silent "TUN on" indicator and no connectivity. The callback adds its own
	// "watchdog rollback:" prefix, so the reason goes through bare here.
	if fn, ok := m.rollbackFn.Load().(func(string)); ok && fn != nil {
		go fn(reason)
	}
}

// tunFirewallRule is the display name of the interface-scoped allow rule that
// makes the captured replies reachable. See setTunFirewallRules.
const tunFirewallRule = "YellowSocks TUN"

// setTunFirewallRules installs (enabled=true) or removes the inbound allow rule
// for the TUN adapter.
//
// Windows categorises a freshly created adapter as Public, where inbound
// traffic is blocked unless a rule allows it. Every packet tun2socks writes
// back into wintun — SYN+ACK, TLS records, UDP replies — arrives as *inbound*
// on that adapter, so without this rule the capture works and the answers are
// silently dropped: DNS lookups through the hijack time out, every TCP
// connection hangs until the client gives up, and the tunnel looks "dead" while
// the adapter carries traffic in one direction only. That is the failure the
// users of TUN mode report as "it freezes my network".
//
// The rule is scoped to this adapter by name, so it cannot widen what the
// physical NICs accept; it is removed on teardown, and a leftover rule from a
// crash matches no adapter until the next bring-up replaces it.
func setTunFirewallRules(enabled bool) error {
	var script string
	if enabled {
		script = fmt.Sprintf(
			"$ErrorActionPreference='SilentlyContinue'; "+
				"Get-NetFirewallRule -DisplayName '%s' | Remove-NetFirewallRule; "+
				"New-NetFirewallRule -DisplayName '%s' -Direction Inbound -InterfaceAlias '%s*' "+
				"-Action Allow -Profile Any -ErrorAction Stop | Out-Null",
			tunFirewallRule, tunFirewallRule, tunAdapterName)
	} else {
		script = fmt.Sprintf(
			"$ErrorActionPreference='SilentlyContinue'; "+
				"Get-NetFirewallRule -DisplayName '%s' | Remove-NetFirewallRule",
			tunFirewallRule)
	}
	// Loading the NetSecurity module is the slowest step of the bring-up on a
	// CPU-saturated machine (the module import alone can exceed 20s), so the
	// timeout has to tolerate that or every attempt burns out before writing
	// the rule and TUN can never come up.
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	out, err := hiddenCommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-Command", script).CombinedOutput()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("firewall rule for %s: timed out after 90s", tunAdapterName)
	}
	if err != nil {
		return fmt.Errorf("firewall rule for %s: %w: %s", tunAdapterName, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// stopTUNDNS releases the engine's TUN resolver without touching m.mu, so both
// the normal teardown and the lock-free forced path can use it.
func (m *tunManager) stopTUNDNS() {
	v := m.stopDNS.Load()
	if v == nil {
		return
	}
	// Clear first: a teardown that runs twice must not stop the resolver the
	// next bring-up just installed.
	m.stopDNS.Store((func())(nil))
	if fn, ok := v.(func()); ok && fn != nil {
		fn()
	}
}

// luidByName resolves an adapter's LUID from its friendly name. Used by the
// forced teardown, which must not depend on state the bring-up may never
// have recorded.
func luidByName(name string) (wgwinipcfg.LUID, bool) {
	adapters, err := wgwinipcfg.GetAdaptersAddresses(windows.AF_INET, wgwinipcfg.GAAFlagIncludeAll)
	if err != nil {
		loggo.Warn("[TUN] enumerate adapters: %v", err)
		return 0, false
	}
	for _, a := range adapters {
		if a.FriendlyName() == name {
			return a.LUID, true
		}
	}
	return 0, false
}

const dnsClientPolicyKey = `SOFTWARE\Policies\Microsoft\Windows NT\DNSClient`

// setSmartResolutionDisabled turns Windows' multi-homed name resolution off
// (disabled=true) so lookups go to the TUN's hijacking resolver only, and
// removes the policy again on teardown. Deleting the values restores the
// default behaviour instead of pinning a policy the user never asked for.
func setSmartResolutionDisabled(disabled bool) error {
	key, _, err := registry.CreateKey(registry.LOCAL_MACHINE, dnsClientPolicyKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer key.Close()
	for _, name := range []string{"DisableSmartNameResolution", "DisableSmartMultiHomedNameResolution"} {
		if !disabled {
			if derr := key.DeleteValue(name); derr != nil && !errors.Is(derr, registry.ErrNotExist) {
				return derr
			}
			continue
		}
		if serr := key.SetDWordValue(name, 1); serr != nil {
			return serr
		}
	}
	return nil
}

// disablePhysicalIPv6Resolvers silences the physical adapters' IPv6 resolvers
// for the lifetime of the adapter, and leaves their IPv4 resolvers alone.
//
// Only the IPv6 side is touched, and only for a reason that cannot cost the
// machine its network: router-advertised IPv6 resolvers (typically fe80::1)
// answer AAAA queries with real addresses that the IPv4-only TUN capture never
// sees, so clients would connect out of the physical NIC while the dashboard
// reads zero. The IPv6 binding is disabled (and journalled, and restored on
// teardown) instead of rewriting resolver lists.
//
// IPv4 resolvers are deliberately NOT redirected at the TUN. An earlier build
// published a public resolver (223.5.5.5) on every physical adapter, which made
// the machine's name resolution depend on a working packet pipeline to answer a
// query for the very server name that pipeline dials: one stall inside the
// tunnel took DNS down system-wide — the "yellowsocks froze my network" failure.
// The TUN adapter carries the engine's resolver on its own address and has the
// lowest interface metric, which is what makes Windows prefer it.
func (m *tunManager) disablePhysicalIPv6Resolvers(tunLUID wgwinipcfg.LUID) {
	rows, err := wgwinipcfg.GetIPInterfaceTable(wgwinipcfg.AddressFamily(windows.AF_INET))
	if err != nil {
		loggo.Warn("[TUN] enumerate interfaces for the IPv6 resolver release: %v", err)
		return
	}
	var backup []dnsOverride
	for i := range rows {
		row := &rows[i]
		// Loopback (index 1) and our own adapter keep their settings.
		if row.InterfaceLUID == tunLUID || row.InterfaceIndex == 1 {
			continue
		}
		// Unconnected virtual adapters (Wi-Fi Direct, Hyper-V, ...) cannot
		// answer and their binding cmdlet fails after a long PowerShell
		// round trip; skipping them keeps the bring-up from stalling on
		// interfaces that are not carrying the user's traffic anyway.
		if !row.Connected {
			continue
		}
		prev, derr := row.InterfaceLUID.DNS()
		if derr != nil {
			continue
		}
		var prev4, prev6 []netip.Addr
		for _, srv := range prev {
			if srv.Is4() {
				prev4 = append(prev4, srv)
			} else {
				prev6 = append(prev6, srv)
			}
		}
		alias := tunAliasByLUID(row.InterfaceLUID)
		if len(prev6) == 0 {
			continue // no IPv6 resolver to release
		}
		// RA-supplied IPv6 resolvers (fe80::1) answer AAAA queries with real
		// addresses that bypass the TUN capture entirely.
		if serr := setIPv6BindingEnabled(alias, false); serr != nil {
			loggo.Warn("[TUN] disable IPv6 binding on %s: %v", alias, serr)
			continue
		}
		backup = append(backup, dnsOverride{
			luid:         row.InterfaceLUID,
			alias:        alias,
			servers:      prev4,
			ipv6Servers:  prev6,
			ipv6Disabled: true,
		})
	}
	// Journal first, then apply: a crash between the two leaves a file the
	// next bring-up repairs, while a crash after both leaves the change
	// recorded. Publishing comes before the release is reported so a forced
	// teardown racing this point still sees the list it has to put back.
	entries := make([]tunStateEntry, 0, len(backup))
	for _, b := range backup {
		e := tunStateEntry{Alias: b.alias, IPv6Disabled: b.ipv6Disabled}
		for _, srv := range b.servers {
			e.Servers = append(e.Servers, srv.String())
		}
		for _, srv := range b.ipv6Servers {
			e.IPv6Servers = append(e.IPv6Servers, srv.String())
		}
		entries = append(entries, e)
	}
	saveDNSState(entries)
	m.dnsBackup.Store(backup)
	if len(backup) > 0 {
		loggo.Info("[TUN] released the IPv6 resolvers of %d interface(s); their IPv4 resolvers are left untouched", len(backup))
	}
}

// dnsOverrideSnapshot returns the resolver lists replaced by the take-over.
func (m *tunManager) dnsOverrideSnapshot() []dnsOverride {
	if v := m.dnsBackup.Load(); v != nil {
		if list, ok := v.([]dnsOverride); ok {
			return list
		}
	}
	return nil
}

// restorePhysicalDNS puts every resolver list saved by overridePhysicalDNS
// back. Best effort: each interface is restored independently, and the saved
// list is cleared first so a concurrent path cannot restore twice.
func (m *tunManager) restorePhysicalDNS() {
	saved := m.dnsOverrideSnapshot()
	if len(saved) == 0 {
		return
	}
	m.dnsBackup.Store([]dnsOverride(nil))
	family := wgwinipcfg.AddressFamily(windows.AF_INET)
	family6 := wgwinipcfg.AddressFamily(windows.AF_INET6)
	for _, b := range saved {
		servers := b.servers
		if len(servers) == 0 {
			// The interface had no explicit servers (DHCP-provided): an
			// empty list hands it back to DHCP.
			servers = nil
		}
		if err := b.luid.SetDNS(family, servers, nil); err != nil {
			loggo.Warn("[TUN] restore interface DNS: %v", err)
		}
		if b.ipv6Disabled {
			if err := setIPv6BindingEnabled(b.alias, true); err != nil {
				loggo.Warn("[TUN] re-enable IPv6 binding on %s: %v", b.alias, err)
			} else if len(b.ipv6Servers) > 0 {
				if err := b.luid.SetDNS(family6, b.ipv6Servers, nil); err != nil {
					loggo.Warn("[TUN] restore interface IPv6 DNS: %v", err)
				}
			}
		}
	}
	clearDNSState()
	if output, ferr := hiddenCommand("ipconfig", "/flushdns").CombinedOutput(); ferr != nil {
		loggo.Warn("[TUN] flush resolver cache after DNS restore: %v: %s", ferr, string(output))
	}
	loggo.Info("[TUN] DNS take-over released: %d interface(s) restored", len(saved))
}

// physicalDefaultRoute finds the current default IPv4 route (0.0.0.0/0)
// excluding our own adapter; its interface is where the engine's sockets
// must bind, and its next hop is the gateway for the upstream /32 routes.
func physicalDefaultRoute(exclude wgwinipcfg.LUID) (uint32, netip.Addr, error) {
	rows, err := wgwinipcfg.GetIPForwardTable2(wgwinipcfg.AddressFamily(windows.AF_INET))
	if err != nil {
		return 0, netip.Addr{}, err
	}
	found := false
	var bestMetric uint32
	var bestRow wgwinipcfg.MibIPforwardRow2
	for i := range rows {
		r := &rows[i]
		if r.InterfaceLUID == exclude {
			continue
		}
		prefix := r.DestinationPrefix.Prefix()
		if prefix.Addr().IsUnspecified() && prefix.Bits() == 0 {
			if !found || r.Metric < bestMetric {
				found = true
				bestMetric = r.Metric
				bestRow = *r
			}
		}
	}
	if !found {
		return 0, netip.Addr{}, errors.New("no IPv4 default route found")
	}
	return bestRow.InterfaceIndex, bestRow.NextHop.Addr(), nil
}

// watchdogFailLimit is how many consecutive failed probes (15s apart) roll the
// TUN back, and watchdogMaxUnverified bounds how long the pipeline may go
// without a single good probe regardless of CPU load.
const (
	watchdogFailLimit     = 3
	watchdogMaxUnverified = 90 * time.Second
)

// startWatchdog guards the user's network against a dead pipeline: if the
// self-probe (an HTTPS fetch routed through the whole TUN pipeline) does
// not succeed shortly after enable — or stops succeeding later — the TUN
// is torn down automatically and traffic falls back to the physical
// adapter. Without this a broken forwarding path would black-hole every
// connection on the machine until manual cleanup.
func (m *tunManager) startWatchdog(params TunParams) {
	go func() {
		// This watchdog belongs to exactly one bring-up: any teardown after it
		// started (epoch bump) or an explicit stop retires it, so a stale loop
		// can never fight a later enable's adapter.
		epoch := m.epoch.Load()
		stale := func() bool { return m.stopped.Load() || m.epoch.Load() != epoch }

		rollback := func(reason string) {
			loggo.Error("[TUN] watchdog rollback: %s", reason)
			_ = m.disable()
			if params.OnRollback != nil {
				params.OnRollback(reason)
			}
		}

		// soakProbe demands both halves of the domestic path: a fresh HTTPS
		// fetch (a brand-new connection each time, so DNS and TCP are really
		// re-exercised instead of riding a keep-alive socket) and a fresh
		// resolution of a proxied name, which must come back from the fake-ip
		// pool. The second check catches a dead :53 hijack that a keep-alive
		// HTTP probe would silently mask.
		soakProbe := func() error {
			if err := pipelineProbe(); err != nil {
				return err
			}
			if _, err := resolveProxiedFakeIP(); err != nil {
				return fmt.Errorf("DNS hijack probe: %w", err)
			}
			return nil
		}

		// Soak: give the stack a moment, then demand a working pipeline.
		// A freshly booted machine can take longer than a few seconds to
		// settle, so the default window allows several attempts; rolling back
		// stays the fallback when nothing works. A params.Soak override keeps
		// the adapter up longer (diagnostics).
		deadline := 18 * time.Second
		interval := 3 * time.Second
		if params.Soak > 0 {
			deadline = params.Soak
			interval = 5 * time.Second
		}
		// A saturated host stretches probes (CPU starvation, not a dead
		// pipeline), so failures seen under heavy load earn extra attempts up
		// to this hard cap. The cap is bounded on purpose: an unverified
		// capture point may never stay installed indefinitely, and every
		// recorded failure must still end in a rollback if nothing verifies.
		hardDeadline := deadline
		if params.Soak <= 0 {
			hardDeadline = deadline + 45*time.Second
		}
		loggo.Info("[TUN] watchdog: soak=%v deadline=%v interval=%v", params.Soak, deadline, interval)
		soakStart := time.Now()
		limit := deadline
		var lastErr error
		verified := false
		busyLogged := false
		for time.Since(soakStart) < limit {
			time.Sleep(interval)
			if stale() {
				return
			}
			err := soakProbe()
			if err == nil {
				lastErr, verified = nil, true
				break
			}
			lastErr = err
			if systemBusy() {
				// Do not judge the pipeline on a starved probe alone: grant
				// the remaining attempts up to the hard cap. lastErr stays
				// recorded so a pipeline that never verifies rolls back below.
				if limit < hardDeadline {
					limit = hardDeadline
					if !busyLogged {
						loggo.Warn("[TUN] watchdog: system under heavy CPU load; extending pipeline verification up to %v (%v)", hardDeadline, err)
						busyLogged = true
					}
					continue
				}
			}
			loggo.Warn("[TUN] watchdog soak probe failed: %v", err)
		}
		if !verified {
			reason := "self-probe did not pass during soak"
			if lastErr != nil {
				reason = fmt.Sprintf("self-probe failed: %v", lastErr)
			}
			rollback(reason)
			return
		}
		loggo.Info("[TUN] watchdog: pipeline verified, probing every 15s")

		// The international path is monitored separately: a broken upstream
		// means "no internet" while the machine is still online, which is the
		// failure users actually report. It is reported, never rolled back —
		// tearing the adapter down would not bring the upstream back, and it
		// would take the working domestic path with it. A broken DNS hijack is
		// different: it breaks name resolution for every application, so it is
		// rolled back like a dead pipeline.
		if !systemBusy() {
			if err := proxiedProbe(); err != nil {
				loggo.Warn("[TUN] watchdog: proxied path not working yet: %v", err)
			}
		}

		failures := 0
		dnsFailures := 0
		proxyFailures := 0
		lastHealthy := time.Now()
		for {
			time.Sleep(15 * time.Second)
			if stale() {
				return
			}
			// Probes always run: a dead pipeline must be caught even while the
			// host is saturated. Heavy load only widens the tolerance by one
			// failure; it must never disable failure counting, otherwise a
			// pegged machine leaves a black-holed TUN up forever. The
			// lastHealthy deadline is the backstop for the whole loop.
			if err := pipelineProbe(); err != nil {
				failures++
				loggo.Warn("[TUN] watchdog: fresh pipeline probe failed (%d/%d): %v", failures, watchdogFailLimit, err)
				limit := watchdogFailLimit
				if systemBusy() {
					limit++
				}
				if failures >= limit || time.Since(lastHealthy) >= watchdogMaxUnverified {
					rollback(fmt.Sprintf("pipeline dead: %v", err))
					return
				}
				continue
			}
			failures = 0
			lastHealthy = time.Now()
			fake, derr := resolveProxiedFakeIP()
			if derr != nil {
				dnsFailures++
				loggo.Warn("[TUN] watchdog: DNS hijack probe failed (%d/%d): %v", dnsFailures, watchdogFailLimit, derr)
				limit := watchdogFailLimit
				if systemBusy() {
					limit++
				}
				if dnsFailures >= limit || time.Since(lastHealthy) >= watchdogMaxUnverified {
					rollback(fmt.Sprintf("DNS hijack dead: %v", derr))
					return
				}
				continue
			}
			dnsFailures = 0
			if err := proxiedDial(fake); err != nil {
				proxyFailures++
				if proxyFailures%4 == 1 {
					loggo.Warn("[TUN] proxied path failing (domestic and DNS are fine): %v", err)
				}
			} else {
				proxyFailures = 0
			}
		}
	}()
}

// pipelineProbe fetches probeURL with no proxy over a brand-new connection:
// the request crosses TUN capture, the DNS hijack, the handler, the engine
// inbound and a bound direct dial — exactly the path a real user request
// takes. Keep-alives are disabled on purpose: a reused socket would stop
// re-exercising DNS and mask a dead resolver while still reporting success.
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

// resolveProxiedFakeIP resolves a proxied name (which must come back from the
// fake-ip pool, proving the DNS hijack is in effect). Go's Windows resolver
// sends its own fresh UDP query instead of reading the OS cache, so a cached
// answer cannot hide a hijack that stopped answering.
func resolveProxiedFakeIP() (net.IP, error) {
	ips, err := net.LookupIP(probeProxyHost)
	if err != nil {
		return nil, fmt.Errorf("resolve %s: %w", probeProxyHost, err)
	}
	var fake net.IP
	for _, ip := range ips {
		if v4 := ip.To4(); v4 != nil && fakeIPNet.Contains(v4) {
			fake = v4
			break
		}
	}
	if fake == nil {
		return nil, fmt.Errorf("%s did not resolve to a fake address (%v): DNS hijack not in effect", probeProxyHost, ips)
	}
	return fake, nil
}

// proxiedDial connects to a fake address returned by resolveProxiedFakeIP:
// the engine translates it back to the domain and forwards it to the upstream.
// No HTTP: the TLS payload is not what is under test, and a 443 connect is the
// cheapest proof the relay works.
func proxiedDial(fake net.IP) error {
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(fake.String(), "443"), 6*time.Second)
	if err != nil {
		return fmt.Errorf("connect to fake %s: %w", fake, err)
	}
	_ = conn.Close()
	return nil
}

// proxiedProbe walks the foreign path end to end.
func proxiedProbe() error {
	fake, err := resolveProxiedFakeIP()
	if err != nil {
		return err
	}
	return proxiedDial(fake)
}

// ensureWintunDLL puts the embedded wintun.dll where the standalone wintun
// module's LoadLibraryEx finds it: next to the exe (application directory)
// or, when that directory is read-only, in System32 (we are elevated when
// TUN runs).
func ensureWintunDLL() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	exeDir := filepath.Dir(exe)
	dst := filepath.Join(exeDir, "wintun.dll")
	if wintunDLLPresent(dst) {
		return nil
	}
	if err := os.WriteFile(dst, wintunDLL, 0o644); err == nil {
		loggo.Info("[TUN] extracted wintun.dll to %s", dst)
		return nil
	}
	sys32 := filepath.Join(os.Getenv("SystemRoot"), "System32", "wintun.dll")
	if wintunDLLPresent(sys32) {
		return nil
	}
	if err := os.WriteFile(sys32, wintunDLL, 0o644); err != nil {
		return fmt.Errorf("write wintun.dll to %s and %s: %w", dst, sys32, err)
	}
	loggo.Info("[TUN] extracted wintun.dll to %s", sys32)
	return nil
}

// wintunDLLPresent checks size, not just existence: a truncated copy from
// a crashed write would make every later LoadLibraryEx fail confusingly.
func wintunDLLPresent(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Size() == int64(len(wintunDLL))
}

// openAdapterRetry opens the wintun adapter, retrying briefly: right after the
// engine creates it the device node can take a moment to become openable.
func openAdapterRetry(name string, timeout time.Duration) (*wintun.Adapter, error) {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		a, err := wintun.OpenAdapter(name)
		if err == nil {
			return a, nil
		}
		lastErr = err
		if time.Now().After(deadline) {
			return nil, lastErr
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// shutdown releases the TUN for good: routes and address come off, then the
// tun2socks stack (and with it the adapter) is stopped. Only App.Shutdown
// calls this — the stack cannot be started again afterwards.
func (m *tunManager) shutdown() {
	if m.lockOrForce("shutdown") {
		if m.active.Load() {
			m.teardownLocked()
		}
		m.mu.Unlock()
	} else {
		m.forceTeardown("shutdown with the state lock held")
	}
	m.stopStack()
	if m.openHandle != nil {
		_ = m.openHandle.Close()
		m.openHandle = nil
	}
}

// tunStateName is the crash-recovery journal for the DNS take-over. It is
// written BEFORE an interface's resolvers are replaced and removed after they
// are put back; a leftover file therefore means the previous run died while
// the take-over was active and its original servers still have to be
// restored. Without it, a crash leaves every adapter pointing at our resolver
// and nobody remembers what DHCP handed out.
const tunStateName = "tun-dns-state.json"

type tunStateEntry struct {
	Alias        string   `json:"alias"`
	Servers      []string `json:"servers"`
	IPv6Servers  []string `json:"ipv6_servers,omitempty"`
	IPv6Disabled bool     `json:"ipv6_disabled,omitempty"`
}

type tunState struct {
	DNS []tunStateEntry `json:"dns"`
}

// tunStateDir is where the journal is written: the app's data directory in
// production, a temp directory under test.
var tunStateDir = DataDir

func tunStatePath() string { return filepath.Join(tunStateDir(), tunStateName) }

// saveDNSState persists the resolver lists the take-over is about to replace.
func saveDNSState(entries []tunStateEntry) {
	if len(entries) == 0 {
		return
	}
	data, err := json.MarshalIndent(tunState{DNS: entries}, "", "  ")
	if err != nil {
		loggo.Warn("[TUN] encode DNS recovery state: %v", err)
		return
	}
	if err := os.WriteFile(tunStatePath(), data, 0o644); err != nil {
		loggo.Warn("[TUN] write DNS recovery state: %v", err)
	}
}

// clearDNSState drops the journal once the resolvers are back.
func clearDNSState() {
	if err := os.Remove(tunStatePath()); err != nil && !os.IsNotExist(err) {
		loggo.Warn("[TUN] remove DNS recovery state: %v", err)
	}
}

// loadDNSState reads the journal left behind by a crashed run. A corrupt or
// empty journal is dropped rather than kept: it can never be applied, and
// leaving it in place would mean warning on every later bring-up.
func loadDNSState() ([]tunStateEntry, bool) {
	data, err := os.ReadFile(tunStatePath())
	if err != nil {
		return nil, false
	}
	var st tunState
	if err := json.Unmarshal(data, &st); err != nil {
		loggo.Warn("[TUN] parse DNS recovery state: %v", err)
		clearDNSState()
		return nil, false
	}
	if len(st.DNS) == 0 {
		clearDNSState()
		return nil, false
	}
	return st.DNS, true
}

// recoverDNSState undoes a take-over left behind by a crashed run. It runs at
// the start of enable(), before this run installs its own (and journals its
// own) resolvers, so the aliases and server lists are the previous run's
// originals rather than our own 223.5.5.5.
func recoverDNSState() {
	entries, ok := loadDNSState()
	if !ok {
		return
	}
	family := wgwinipcfg.AddressFamily(windows.AF_INET)
	family6 := wgwinipcfg.AddressFamily(windows.AF_INET6)
	restored := 0
	for _, e := range entries {
		luid, ok := luidByFriendlyName(e.Alias)
		if !ok {
			continue
		}
		var servers []netip.Addr
		for _, s := range e.Servers {
			if addr, err := netip.ParseAddr(s); err == nil {
				servers = append(servers, addr)
			}
		}
		if len(servers) == 0 {
			servers = nil // DHCP-provided originally
		}
		if err := luid.SetDNS(family, servers, nil); err != nil {
			loggo.Warn("[TUN] recover resolvers on %s: %v", e.Alias, err)
			continue
		}
		if e.IPv6Disabled {
			if err := setIPv6BindingEnabled(e.Alias, true); err != nil {
				loggo.Warn("[TUN] recover IPv6 binding on %s: %v", e.Alias, err)
			} else if len(e.IPv6Servers) > 0 {
				var servers6 []netip.Addr
				for _, s := range e.IPv6Servers {
					if addr, err := netip.ParseAddr(s); err == nil {
						servers6 = append(servers6, addr)
					}
				}
				if err := luid.SetDNS(family6, servers6, nil); err != nil {
					loggo.Warn("[TUN] recover IPv6 resolvers on %s: %v", e.Alias, err)
				}
			}
		}
		restored++
	}
	clearDNSState()
	if restored > 0 {
		loggo.Info("[TUN] recovered %d adapter(s) from a previous run that died with the DNS take-over active", restored)
		_, _ = hiddenCommand("ipconfig", "/flushdns").CombinedOutput()
	}
}

// luidByFriendlyName resolves an adapter LUID from the alias stored in the
// recovery journal.
func luidByFriendlyName(alias string) (wgwinipcfg.LUID, bool) {
	adapters, err := wgwinipcfg.GetAdaptersAddresses(windows.AF_INET, wgwinipcfg.GAAFlagIncludeAll)
	if err != nil {
		return 0, false
	}
	for _, a := range adapters {
		if a.FriendlyName() == alias {
			return a.LUID, true
		}
	}
	return 0, false
}

// tunAliasByLUID returns an interface's friendly name (empty when unknown),
// used to key the crash-recovery journal by a name that survives reboots.
func tunAliasByLUID(luid wgwinipcfg.LUID) string {
	adapters, err := wgwinipcfg.GetAdaptersAddresses(windows.AF_INET, wgwinipcfg.GAAFlagIncludeAll)
	if err != nil {
		return ""
	}
	for _, a := range adapters {
		if a.LUID == luid {
			return a.FriendlyName()
		}
	}
	return ""
}
