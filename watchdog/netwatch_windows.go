//go:build windows

package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/esrrhs/gohome/loggo"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// Network guard.
//
// While TUN mode is on, the machine's traffic and name resolution depend on
// state this pair of processes installed: the adapter's routes, its resolver,
// the physical adapters' resolver settings. A bug in any of them used to leave
// the machine offline — every app failing with "no such host" or hanging on
// connect while the LAN itself was fine.
//
// The guard is deliberately separate from the app's own TUN watchdog: that one
// lives inside the process that may itself be wedged, and it only knows about
// the packet pipeline. This one asks the question the user asks — "does the
// network actually work?" — and, when the answer is no while the LAN is
// demonstrably alive, tears the injected state back out from the outside.
//
// Health is measured twice on purpose: with a raw DNS datagram to the adapter
// resolver (what the OS is told to use) and with a real TCP connection to a
// well-known domestic endpoint. The old DNS-only check passed whenever the
// in-process resolver answered while the capture pipeline black-holed every TCP
// connection, which is exactly the outage this guard is meant to stop.
const (
	// netCheckInterval is how often the guard looks at the network state.
	netCheckInterval = 15 * time.Second
	// dnsProbeTimeout bounds one raw DNS query.
	dnsProbeTimeout = 2 * time.Second
	// netFailThreshold is how many consecutive failed checks make an outage
	// (6 x 15s ~= 90s). A single miss is a retry, not a broken machine. The
	// threshold sits above the app's own TUN watchdog (which rolls a dead
	// pipeline back within ~45-65s): this guard is the outside backstop for
	// when that process is wedged, so it must not race a healthy rollback.
	netFailThreshold = 6
	// netResolveName is a name every network in the app's environment can
	// answer without the tunnel.
	netResolveName = "www.baidu.com"
	// netPathProbeTimeout bounds the end-to-end TCP connect probe.
	netPathProbeTimeout = 5 * time.Second
	// netRawProbeTimeout bounds the TCP probe of the LAN gateway.
	netRawProbeTimeout = 3 * time.Second
	// netRescueSettle is how long the machine gets to pick up the restored
	// resolver settings before the guard re-tests.
	netRescueSettle = 5 * time.Second
	// netPowerShellTimeout bounds the one-off rescue script so a wedged
	// PowerShell host cannot pin the guard forever.
	netPowerShellTimeout = 60 * time.Second
	// tunAdapterName is the prefix of the adapter the app creates.
	tunAdapterName = "YellowSocks"
	// tunAdapterPattern matches the adapter in PowerShell cmdlets.
	tunAdapterPattern = "YellowSocks*"
	// tunStateFile is the app's DNS/IPv6 journal.
	tunStateFile = "tun-dns-state.json"
	// dnsClientPolicyKey holds the multi-homed resolution policy values.
	dnsClientPolicyKey = `Software\Policies\Microsoft\Windows NT\DNSClient`
	// inetSettingsKey holds the WinINET proxy registration.
	inetSettingsKey = `Software\Microsoft\Windows\CurrentVersion\Internet Settings`
)

// netWatch restores the machine's own network path when the TUN capture state
// breaks connectivity while the LAN is fine.
type netWatch struct {
	dir   string // app data directory (holds the journal and stop marker)
	fails int    // consecutive failed checks
}

func newNetWatch(dir string) *netWatch {
	return &netWatch{dir: dir}
}

// run drives the guard on its own goroutine and ticker. Everything it does
// (resolver probes, TCP connects, occasionally a rescue script) is kept out of
// the app-liveness poll, so a slow probe or a saturated host can never delay
// restarting a dead GUI.
func (n *netWatch) run(appUp func() bool) {
	ticker := time.NewTicker(netCheckInterval)
	defer ticker.Stop()
	for range ticker.C {
		n.tick(appUp())
	}
}

// tick runs one health check. appUp gates the TUN part: with the app gone there
// is no adapter state left to undo, but a proxy registration it left behind
// still black-holes every app that honours it.
func (n *netWatch) tick(appUp bool) {
	if !appUp {
		n.fails = 0
		n.clearDeadProxy()
		return
	}

	snap := snapshotNetwork()
	// Guard only while there is TUN state to undo: the adapter must exist and
	// either carry the /1 capture routes or a resolver pointing at us. An
	// adapter left over with no address, route or DNS captures nothing.
	if !snap.tunPresent || (!snap.capturing && len(snap.tun.dns) == 0) {
		if n.fails > 0 {
			loggo.Info("[WATCHDOG] TUN capture state is gone; network guard idle")
		}
		n.fails = 0
		return
	}

	dnsOK := true
	dnsServer := ""
	if len(snap.tun.dns) > 0 {
		dnsServer = snap.tun.dns[0]
		dnsOK = dnsRespondsOn(dnsServer, netResolveName, dnsProbeTimeout)
	}
	pathOK := tcpPathProbe()
	if dnsOK && pathOK {
		if n.fails > 0 {
			loggo.Info("[WATCHDOG] TUN path answers again")
		}
		n.fails = 0
		return
	}
	n.fails++
	detail := "dns"
	switch {
	case !dnsOK && !pathOK:
		detail = "dns+path"
	case !pathOK:
		detail = "path"
	}
	loggo.Warn("[WATCHDOG] TUN path unhealthy (%s; resolver=%q dns=%v tcp=%v) (%d/%d)",
		detail, dnsServer, dnsOK, pathOK, n.fails, netFailThreshold)
	if n.fails < netFailThreshold {
		return
	}
	n.fails = 0

	// Only an outage whose LAN path is demonstrably fine is ours to repair:
	// with the router unreachable the machine is offline for reasons no
	// cleanup here can fix.
	gw := snap.gateway
	if gw == "" {
		loggo.Warn("[WATCHDOG] no physical default gateway found; leaving the network alone")
		return
	}
	if !dialOK(net.JoinHostPort(gw, "53"), netRawProbeTimeout) &&
		!dnsRespondsOn(gw, netResolveName, dnsProbeTimeout) {
		loggo.Warn("[WATCHDOG] gateway %s does not answer either: the outage is upstream of yellowsocks", gw)
		return
	}
	loggo.Error("[WATCHDOG] TUN capture is black-holing traffic while the LAN answers: removing the injected TUN/DNS state")
	n.rescue()
}

// rescue removes everything the app may have installed for TUN mode, verifies
// the network path is back, and — when even that fails — asks the pair to shut
// down so no further traffic is captured.
func (n *netWatch) rescue() {
	// Remove the TUN capture routes in-process first: that single step gives
	// the machine its traffic back immediately, before PowerShell (slow on a
	// saturated host) even starts for the remaining cleanup.
	if snap := snapshotNetwork(); snap.tunPresent {
		if removed := dropTUNRoutes(snap.tun.luid); removed > 0 {
			loggo.Warn("[WATCHDOG] removed %d route(s) from the TUN adapter directly", removed)
		}
	}
	clearSmartResolutionPolicy()
	entries := readTunDNSJournal(filepath.Join(n.dir, tunStateFile))
	if out, err := runPowerShell(buildRescueScript(entries)); err != nil {
		loggo.Warn("[WATCHDOG] rescue script failed: %v: %s", err, summarise(out))
	}
	time.Sleep(netRescueSettle)

	snap := snapshotNetwork()
	if !snap.tunPresent || (!snap.capturing && len(snap.tun.dns) == 0) {
		loggo.Info("[WATCHDOG] rescue succeeded: TUN capture state removed, traffic uses the physical adapter")
		return
	}
	dnsOK := true
	if len(snap.tun.dns) > 0 {
		dnsOK = dnsRespondsOn(snap.tun.dns[0], netResolveName, dnsProbeTimeout)
	}
	if dnsOK && tcpPathProbe() {
		loggo.Info("[WATCHDOG] rescue succeeded: the network path answers again")
		return
	}
	if snap.gateway != "" && dnsRespondsOn(snap.gateway, netResolveName, dnsProbeTimeout) {
		loggo.Warn("[WATCHDOG] the LAN resolver answers, the TUN path does not; leaving the app to its own watchdog")
		return
	}
	loggo.Error("[WATCHDOG] rescue did not restore connectivity; stopping the app and its watchdog")
	if err := os.WriteFile(filepath.Join(n.dir, stopFlagName), []byte("net-rescue\n"), 0o644); err != nil {
		loggo.Warn("[WATCHDOG] cannot write the stop marker: %v", err)
	}
}

// clearSmartResolutionPolicy releases the multi-homed name resolution policy
// TUN bring-up writes, so Windows queries the physical resolvers again.
func clearSmartResolutionPolicy() {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, dnsClientPolicyKey, registry.SET_VALUE)
	if err != nil {
		if !errors.Is(err, registry.ErrNotExist) {
			loggo.Warn("[WATCHDOG] open DNS client policy key: %v", err)
		}
		return
	}
	defer key.Close()
	for _, name := range []string{"DisableSmartNameResolution", "DisableSmartMultiHomedNameResolution"} {
		if derr := key.DeleteValue(name); derr != nil && !errors.Is(derr, registry.ErrNotExist) {
			loggo.Warn("[WATCHDOG] clear DNS policy %s: %v", name, derr)
		}
	}
}

// clearDeadProxy withdraws a system proxy registration that points at a port
// nothing listens on. It only runs while the app is gone: with the app up, its
// own guard owns that decision. Registry access is native; the old PowerShell
// probe launched a shell every 15 seconds even when no proxy was set.
func (n *netWatch) clearDeadProxy() {
	k, err := registry.OpenKey(registry.CURRENT_USER, inetSettingsKey, registry.QUERY_VALUE)
	if err != nil {
		return
	}
	enabled, _, _ := k.GetIntegerValue("ProxyEnable")
	server, _, _ := k.GetStringValue("ProxyServer")
	k.Close()
	if enabled != 1 {
		return
	}
	host, port := parseProxyServer(server)
	if host == "" || port == "" {
		return
	}
	if dialOK(net.JoinHostPort(host, port), time.Second) {
		return
	}
	loggo.Warn("[WATCHDOG] the system proxy still points at %s:%s but nothing listens there; withdrawing it", host, port)
	kw, werr := registry.OpenKey(registry.CURRENT_USER, inetSettingsKey, registry.SET_VALUE)
	if werr != nil {
		loggo.Warn("[WATCHDOG] cannot open Internet Settings to withdraw the dead proxy: %v", werr)
		return
	}
	defer kw.Close()
	if serr := kw.SetDWordValue("ProxyEnable", 0); serr != nil {
		loggo.Warn("[WATCHDOG] cannot withdraw the dead system proxy: %v", serr)
	}
}

// parseProxyServer extracts host and port from a WinINET ProxyServer value,
// which is either "host:port" or a "scheme=host:port;..." list.
func parseProxyServer(value string) (string, string) {
	if value == "" {
		return "", ""
	}
	entry := value
	if strings.Contains(value, "=") {
		entry = ""
		for _, part := range strings.Split(value, ";") {
			if strings.Contains(part, "=") {
				entry = strings.SplitN(part, "=", 2)[1]
				break
			}
		}
	}
	host, port, err := net.SplitHostPort(entry)
	if err != nil {
		return "", ""
	}
	return host, port
}

// adapterEntry is the slice of one IPv4 adapter the guard cares about.
type adapterEntry struct {
	name    string
	luid    uint64
	ifIndex uint32
	up      bool
	dns     []string
}

// listAdapters enumerates IPv4 adapters with their LUID, DNS servers and
// friendly name through GetAdaptersAddresses (no PowerShell, no WMI).
func listAdapters() ([]adapterEntry, error) {
	size := uint32(15000)
	var buf []byte
	for {
		buf = make([]byte, size)
		err := windows.GetAdaptersAddresses(
			windows.AF_INET,
			windows.GAA_FLAG_SKIP_ANYCAST|windows.GAA_FLAG_SKIP_MULTICAST,
			0,
			(*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0])),
			&size,
		)
		if err == nil {
			break
		}
		if err != windows.ERROR_BUFFER_OVERFLOW || size <= uint32(len(buf)) {
			return nil, err
		}
	}
	var out []adapterEntry
	for p := (*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0])); p != nil; p = p.Next {
		e := adapterEntry{
			luid:    p.Luid,
			ifIndex: p.IfIndex,
			up:      p.OperStatus == windows.IfOperStatusUp,
		}
		if p.FriendlyName != nil {
			e.name = windows.UTF16PtrToString(p.FriendlyName)
		}
		for d := p.FirstDnsServerAddress; d != nil; d = d.Next {
			if d.Address.Sockaddr == nil {
				continue
			}
			if ip := d.Address.IP(); ip != nil {
				if v4 := ip.To4(); v4 != nil {
					e.dns = append(e.dns, v4.String())
				}
			}
		}
		out = append(out, e)
	}
	runtime.KeepAlive(buf)
	return out, nil
}

var procDeleteIpForwardEntry2 = windows.NewLazySystemDLL("iphlpapi.dll").NewProc("DeleteIpForwardEntry2")

// dropTUNRoutes deletes every IPv4 route on the TUN adapter through the IP
// helper API. Removing the /1 capture routes is what restores traffic, and
// doing it in-process means the machine is back online before any PowerShell
// cleanup script starts.
func dropTUNRoutes(luid uint64) int {
	if procDeleteIpForwardEntry2.Find() != nil {
		return 0
	}
	var table *windows.MibIpForwardTable2
	if err := windows.GetIpForwardTable2(uint16(windows.AF_INET), &table); err != nil {
		return 0
	}
	defer windows.FreeMibTable(unsafe.Pointer(table))
	rows := table.Rows()
	removed := 0
	for i := range rows {
		if rows[i].InterfaceLuid != luid {
			continue
		}
		r1, _, _ := procDeleteIpForwardEntry2.Call(uintptr(unsafe.Pointer(&rows[i])))
		if r1 == 0 {
			removed++
		}
	}
	return removed
}

// routeEntry is one row of the IPv4 forwarding table.
type routeEntry struct {
	interfaceLUID uint64
	dest          netip.Addr
	prefixLen     int
	nextHop       netip.Addr
	metric        uint32
}

// routeTableV4 reads the IPv4 forwarding table through GetIpForwardTable2.
func routeTableV4() ([]routeEntry, error) {
	var table *windows.MibIpForwardTable2
	if err := windows.GetIpForwardTable2(uint16(windows.AF_INET), &table); err != nil {
		return nil, err
	}
	defer windows.FreeMibTable(unsafe.Pointer(table))
	rows := table.Rows()
	out := make([]routeEntry, 0, len(rows))
	for i := range rows {
		r := &rows[i]
		e := routeEntry{
			interfaceLUID: r.InterfaceLuid,
			prefixLen:     int(r.DestinationPrefix.PrefixLength),
			metric:        r.Metric,
		}
		if sa := (*windows.RawSockaddrInet4)(unsafe.Pointer(&r.DestinationPrefix.Prefix)); sa.Family == windows.AF_INET {
			e.dest = netip.AddrFrom4(sa.Addr)
		}
		if sa := (*windows.RawSockaddrInet4)(unsafe.Pointer(&r.NextHop)); sa.Family == windows.AF_INET {
			e.nextHop = netip.AddrFrom4(sa.Addr)
		}
		out = append(out, e)
	}
	return out, nil
}

// netSnapshot is one consistent read of the machine's routing state.
type netSnapshot struct {
	tunPresent bool
	tun        adapterEntry
	capturing  bool   // a /1 takeover route is installed on the TUN adapter
	gateway    string // IPv4 next hop of the physical default route
}

func isTUNAdapter(name string) bool {
	return strings.HasPrefix(strings.ToLower(name), strings.ToLower(tunAdapterName))
}

// snapshotNetwork reads the adapters and route table in-process. No
// PowerShell: earlier versions spawned a shell every 15 seconds on a loaded
// machine, where each call took 10-90 seconds and effectively serialised all
// guard checks.
func snapshotNetwork() netSnapshot {
	var snap netSnapshot
	adapters, err := listAdapters()
	if err != nil {
		loggo.Warn("[WATCHDOG] enumerate adapters: %v", err)
		return snap
	}
	for _, a := range adapters {
		if isTUNAdapter(a.name) {
			snap.tun = a
			snap.tunPresent = true
			break
		}
	}
	routes, err := routeTableV4()
	if err != nil {
		loggo.Warn("[WATCHDOG] read route table: %v", err)
		return snap
	}
	var bestMetric uint32
	for _, r := range routes {
		if snap.tunPresent && r.interfaceLUID == snap.tun.luid && r.prefixLen == 1 {
			// The app installs 0.0.0.0/1 + 128.0.0.0/1: their presence is the
			// signal that traffic is actually being captured.
			snap.capturing = true
			continue
		}
		if r.prefixLen != 0 || !r.dest.IsValid() || !r.dest.IsUnspecified() {
			continue
		}
		if snap.tunPresent && r.interfaceLUID == snap.tun.luid {
			continue
		}
		if !r.nextHop.IsValid() || r.nextHop.IsUnspecified() {
			continue
		}
		if snap.gateway == "" || r.metric < bestMetric {
			bestMetric = r.metric
			snap.gateway = r.nextHop.String()
		}
	}
	return snap
}

// tcpPathProbe opens a TCP connection to a well-known domestic HTTPS endpoint
// over the route the operating system would use for any application. With TUN
// up this crosses the capture routes, tun2socks, the SOCKS5 inbound and the
// engine's outbound dial; when any hop is dead the connect times out even
// though the adapter's resolver still answers.
func tcpPathProbe() bool {
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(netResolveName, "443"), netPathProbeTimeout)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// dnsRespondsOn sends one A query for name to server and reports whether a
// response with at least one answer came back. Raw datagrams on purpose: no
// adapter list, no resolver client, no cache.
func dnsRespondsOn(server, name string, timeout time.Duration) bool {
	if net.ParseIP(server) == nil {
		return false
	}
	conn, err := net.DialTimeout("udp", net.JoinHostPort(server, "53"), timeout)
	if err != nil {
		return false
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))

	query := buildDNSQuery(name)
	if _, werr := conn.Write(query); werr != nil {
		return false
	}
	buf := make([]byte, 1500)
	n, rerr := conn.Read(buf)
	if rerr != nil || n < 12 {
		return false
	}
	// DNS header: QR in the flags, then ANCOUNT.
	if buf[2]&0x80 == 0 {
		return false // not a response
	}
	if rcode := buf[3] & 0x0F; rcode != 0 {
		return false
	}
	return binary.BigEndian.Uint16(buf[6:8]) > 0
}

// buildDNSQuery encodes a minimal A/IN query with the RD bit set.
func buildDNSQuery(name string) []byte {
	buf := make([]byte, 12, 12+len(name)+6)
	binary.BigEndian.PutUint16(buf[0:], 0x4242) // id
	buf[2] = 0x01                               // RD
	binary.BigEndian.PutUint16(buf[4:], 1)      // QDCOUNT
	for _, label := range strings.Split(name, ".") {
		buf = append(buf, byte(len(label)))
		buf = append(buf, label...)
	}
	buf = append(buf, 0)    // root label
	buf = append(buf, 0, 1) // QTYPE A
	buf = append(buf, 0, 1) // QCLASS IN
	return buf
}

// dialOK reports whether a TCP connection to addr succeeds inside timeout.
func dialOK(addr string, timeout time.Duration) bool {
	conn, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// tunDNSJournalEntry mirrors the DNS/IPv6 journal the GUI writes before it
// touches physical adapters.
type tunDNSJournalEntry struct {
	Alias        string   `json:"alias"`
	Servers      []string `json:"servers"`
	IPv6Servers  []string `json:"ipv6_servers"`
	IPv6Disabled bool     `json:"ipv6_disabled"`
}

type tunDNSJournal struct {
	DNS []tunDNSJournalEntry `json:"dns"`
}

func readTunDNSJournal(path string) []tunDNSJournalEntry {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var st tunDNSJournal
	if err := json.Unmarshal(data, &st); err != nil {
		loggo.Warn("[WATCHDOG] parse %s: %v", path, err)
		return nil
	}
	return st.DNS
}

// buildRescueScript undoes the machine-wide state TUN mode installs. It is
// targeted: it clears the TUN adapter itself and the resolver policy, and
// restores physical adapter settings only from the app's journal instead of
// resetting every adapter's DNS and re-enabling IPv6 everywhere.
func buildRescueScript(entries []tunDNSJournalEntry) string {
	var b strings.Builder
	b.WriteString(`$ErrorActionPreference = 'SilentlyContinue'
# 1. Drop the TUN adapter's capture state: its routes, its address and its
#    resolver. With no route left, traffic falls back to the physical NIC even
#    if the adapter object survives.
$tun = Get-NetAdapter -Name '` + tunAdapterPattern + `'
if ($tun) {
  foreach ($a in @($tun)) {
    Get-NetRoute -InterfaceIndex $a.ifIndex | Remove-NetRoute -Confirm:$false
    Get-NetIPAddress -InterfaceIndex $a.ifIndex -AddressFamily IPv4 | Remove-NetIPAddress -Confirm:$false
    Set-DnsClientServerAddress -InterfaceIndex $a.ifIndex -ResetServerAddresses
  }
}
# 2. Release the resolver policy written by TUN bring-up.
Remove-ItemProperty -Path 'HKLM:\SOFTWARE\Policies\Microsoft\Windows NT\DNSClient' -Name 'DisableSmartNameResolution'
Remove-ItemProperty -Path 'HKLM:\SOFTWARE\Policies\Microsoft\Windows NT\DNSClient' -Name 'DisableSmartMultiHomedNameResolution'
`)
	if len(entries) > 0 {
		b.WriteString("# 3. Restore what the app journalled: IPv6 bindings it disabled, and\n#    IPv4 resolvers still pointing at an injected address (older builds).\n")
		for _, e := range entries {
			alias := strings.TrimSpace(e.Alias)
			if alias == "" {
				continue
			}
			q := "'" + strings.ReplaceAll(alias, "'", "''") + "'"
			if e.IPv6Disabled {
				b.WriteString("Enable-NetAdapterBinding -Name " + q + " -ComponentID ms_tcpip6\n")
			}
			b.WriteString("$cur = (Get-DnsClientServerAddress -InterfaceAlias " + q + " -AddressFamily IPv4).ServerAddresses\n")
			b.WriteString("if ($cur -contains '223.5.5.5' -or $cur -contains '127.0.0.1') { Set-DnsClientServerAddress -InterfaceAlias " + q + " -ResetServerAddresses }\n")
		}
	} else {
		b.WriteString(`# 3. No journal available: re-enable the IPv6 binding only on physical
#    adapters where it is currently off (stock Windows has it on).
Get-NetAdapter -Physical | ForEach-Object {
  $b = Get-NetAdapterBinding -Name $_.Name -ComponentID ms_tcpip6
  if ($b -and -not $b.Enabled) { Enable-NetAdapterBinding -Name $_.Name -ComponentID ms_tcpip6 }
}
`)
	}
	b.WriteString("ipconfig /flushdns | Out-Null\n'rescued'")
	return b.String()
}

// runPowerShell runs an inline script with no profile and no window, returning
// its combined output. Bounded by a timeout: a wedged PowerShell host under
// CPU starvation must not pin the guard forever.
func runPowerShell(script string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), netPowerShellTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	cmd.WaitDelay = 3 * time.Second
	out, err := cmd.CombinedOutput()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return string(out), errors.New("powershell timed out")
	}
	return string(out), err
}

// summarise trims command output to a single log-friendly line.
func summarise(out string) string {
	s := strings.Join(strings.Fields(out), " ")
	if len(s) > 300 {
		s = s[:300] + "..."
	}
	return s
}
