package guiapp

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/esrrhs/gohome/loggo"
	"github.com/esrrhs/yellowsocks/core"
)

// errTunBringUpCanceled reports that the bring-up guard tore the state down
// while enable() was still running, so nothing was installed and the retry the
// guard scheduled is the recovery path. Declared here, not in the Windows file:
// applyTun (shared code) inspects it on every platform.
var errTunBringUpCanceled = errors.New("TUN bring-up was cancelled by the bring-up guard")

// errTunWaitCanceled reports that the slow-start gate aborted because the user
// turned TUN off, the engine stopped, or the app is quitting while it waited.
// Nothing was touched, so no retry should be scheduled for it.
var errTunWaitCanceled = errors.New("TUN bring-up cancelled while waiting for the network")

// TUN slow start. Installing the takeover routes before Windows has finished
// its boot-time network/DNS setup black-holed the machine, and retrying within
// seconds re-entered the same half-ready state. Booting YellowSocks a little
// later is acceptable; an outage is not. While the gate waits, the machine
// stays on its normal network path (and the system proxy, when enabled).
const (
	// tunReadyTimeout bounds how long one bring-up waits for the direct DNS
	// server to answer before giving up and scheduling a later retry.
	tunReadyTimeout = 2 * time.Minute
	// tunReadyPoll is how often readiness is re-checked while waiting.
	tunReadyPoll = 2 * time.Second
	// tunStartupSettle is the quiet period after the network is detected,
	// applied once per process around startup (boot/logon or elevated
	// handover), before any route or resolver is touched.
	tunStartupSettle = 8 * time.Second
	// tunStartupSettleWindow is how soon after process start the settle still
	// applies; manual toggles later stay instant.
	tunStartupSettleWindow = 3 * time.Minute
)

// waitForTUNReady is the pre-flight gate before tunEnable. It waits until the
// configured direct DNS server resolves a real name over the normal network,
// then lets a freshly started app settle. Any cancellation (user switched TUN
// off, engine stopped, app quitting) ends the wait without touching routes.
func (a *App) waitForTUNReady(cfg core.EngineConfig) error {
	start := time.Now()
	waitLogged := false
	for {
		if !a.tunWaitStillWanted() {
			return errTunWaitCanceled
		}
		err := directDNSReady(cfg.DirectDNS)
		if err == nil {
			if waitLogged {
				loggo.Info("[GUI] TUN bring-up: network ready after %v", time.Since(start).Round(100*time.Millisecond))
			}
			break
		}
		if !waitLogged {
			loggo.Warn("[GUI] TUN bring-up waiting for the network (direct DNS %s): %v", directDNSAddress(cfg.DirectDNS), err)
			waitLogged = true
		}
		if time.Since(start) >= tunReadyTimeout {
			return fmt.Errorf("network not ready after %v: %v", tunReadyTimeout, err)
		}
		if !a.sleepTunWait(tunReadyPoll) {
			return errTunWaitCanceled
		}
	}
	if tunWatchdogSoak == 0 && a.claimStartupSettle() {
		loggo.Info("[GUI] TUN bring-up: settling %v before enabling the adapter", tunStartupSettle)
		if !a.sleepTunWait(tunStartupSettle) {
			return errTunWaitCanceled
		}
	}
	return nil
}

// tunWaitStillWanted reports whether a waiting bring-up should keep waiting.
func (a *App) tunWaitStillWanted() bool {
	a.mu.Lock()
	wanted, quitting, running, stopping := a.tunWanted, a.quitting, a.running, a.tunStopping
	a.mu.Unlock()
	if !wanted || quitting || !running || stopping {
		return false
	}
	select {
	case <-a.shutdownDone:
		return false
	default:
		return true
	}
}

// sleepTunWait sleeps for d while staying interruptible by a toggle, engine
// stop or shutdown. Returns false when the wait was interrupted.
func (a *App) sleepTunWait(d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		if !a.tunWaitStillWanted() {
			return false
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return true
		}
		step := remaining
		if step > 200*time.Millisecond {
			step = 200 * time.Millisecond
		}
		t := time.NewTimer(step)
		select {
		case <-t.C:
		case <-a.shutdownDone:
			t.Stop()
			return false
		}
	}
}

// claimStartupSettle reports whether this bring-up should take the one-time
// startup settle pause. It is true only for the first bring-up of a process
// started recently, so a logon start is slow on purpose and later toggles are
// not.
func (a *App) claimStartupSettle() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.tunStartupSettled {
		return false
	}
	a.tunStartupSettled = true
	return !a.startedAt.IsZero() && time.Since(a.startedAt) <= tunStartupSettleWindow
}

// directDNSAddress normalises a configured resolver into host:port.
func directDNSAddress(server string) string {
	server = strings.TrimSpace(server)
	if server == "" {
		return "223.5.5.5:53"
	}
	if _, _, err := net.SplitHostPort(server); err == nil {
		return server
	}
	return net.JoinHostPort(server, "53")
}

// directDNSReady sends a real A query for a domestic name to the direct DNS
// server on the normal network path and requires a successful, non-empty
// answer. A server that is unreachable, refuses, or has no upstream yet means
// the machine itself is not ready for TUN: bringing the adapter up then would
// black-hole every lookup.
func directDNSReady(server string) error {
	addr := directDNSAddress(server)
	conn, err := net.DialTimeout("udp", addr, 3*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	id := uint16(time.Now().UnixNano() & 0xffff)
	if _, err := conn.Write(buildDNSQuery(id, "www.baidu.com")); err != nil {
		return err
	}
	buf := make([]byte, 512)
	n, err := conn.Read(buf)
	if err != nil {
		return err
	}
	if n < 12 {
		return fmt.Errorf("short DNS reply (%d bytes)", n)
	}
	if binary.BigEndian.Uint16(buf[0:2]) != id {
		return fmt.Errorf("DNS reply id mismatch from %s", addr)
	}
	if rcode := buf[3] & 0x0f; rcode != 0 {
		return fmt.Errorf("direct DNS %s answered rcode %d", addr, rcode)
	}
	if binary.BigEndian.Uint16(buf[6:8]) == 0 {
		return fmt.Errorf("direct DNS %s returned no answers", addr)
	}
	return nil
}

// buildDNSQuery encodes a minimal recursive A query.
func buildDNSQuery(id uint16, name string) []byte {
	b := make([]byte, 12, 12+len(name)+6)
	binary.BigEndian.PutUint16(b[0:2], id)
	binary.BigEndian.PutUint16(b[2:4], 0x0100) // standard query, recursion desired
	binary.BigEndian.PutUint16(b[4:6], 1)      // one question
	for _, label := range strings.Split(strings.TrimSuffix(name, "."), ".") {
		if label == "" {
			continue
		}
		b = append(b, byte(len(label)))
		b = append(b, label...)
	}
	b = append(b, 0, 0, 1, 0, 1) // root terminator, QTYPE A, QCLASS IN
	return b
}

// TunParams describes the engine endpoints the TUN stack forwards into.
// The engine keeps making every routing decision (China direct vs proxy)
// and keeps the statistics; the TUN layer only feeds system traffic into
// the engine's existing SOCKS5 inbound and hijacks port 53 DNS.
type TunParams struct {
	// Socks5Addr is the engine's inbound SOCKS5 listen address (TCP CONNECT
	// and UDP ASSOCIATE), e.g. "127.0.0.1:10808".
	Socks5Addr string
	// DNSAddr is the engine's DNS listener (e.g. "127.0.0.1:1053"); port-53
	// datagrams captured on the TUN are forwarded here raw, so the smart
	// China/foreign DNS split applies system-wide.
	DNSAddr string
	// UpstreamIPs are the upstream server IPs; they get /32 routes through
	// the physical gateway so the proxy's own tunnel never loops into the
	// TUN (the SPP library dials from inside its own code, where no socket
	// option can be injected).
	UpstreamIPs []string
	// OnRollback is called when the watchdog tears the TUN down because the
	// forwarding pipeline failed its self-probe. It receives the reason.
	OnRollback func(reason string)
	// StartDNSListener binds the engine's DNS server on the given address (the
	// adapter's own address, port 53) so the system resolver reaches the engine
	// directly instead of through the captured packet pipeline. Called by the
	// platform once the adapter owns its address; nil means the platform keeps
	// using the in-process :53 hijack alone.
	StartDNSListener func(addr string) error
	// StopDNSListener releases that listener and reverts the engine's TUN-mode
	// DNS handling. Called on every teardown path, including the forced one.
	StopDNSListener func()
	// Soak extends the watchdog's self-probe window (default: two probes
	// 3s apart). Diagnostics runs set a longer soak so the live adapter can
	// be inspected before any rollback.
	Soak time.Duration
}

// tunWatchdogSoak overrides the watchdog soak window for all subsequent
// enables (diagnostics hook, see SetTunWatchdogSoak).
var tunWatchdogSoak time.Duration

// SetTunWatchdogSoak overrides the watchdog soak window.
func SetTunWatchdogSoak(d time.Duration) { tunWatchdogSoak = d }

// tunShutdown releases the platform TUN resources for process exit. Unlike
// tunDisable — which only takes the capture point down so the machine goes
// back to its own default route — this stops the packet stack for good.
func tunShutdown() error { return tunShutdownPlatform() }

// The self-probe rollback in startWatchdog is deliberately not switchable:
// a TUN that is up while the pipeline is dead black-holes the whole machine,
// so there must be no way to leave it running unattended.

// Tun constants shared by the platform implementations and the GUI wiring.
const (
	tunAdapterName = "YellowSocks"
	// tunIPv4/30 gives the adapter a connected subnet whose peer
	// (198.18.0.2) documents the gateway sing-tun uses. Takeover routes are
	// ON-LINK (NextHop 0.0.0.0) because wintun cannot resolve neighbours.
	tunIPv4     = "198.18.0.1"
	tunGateway4 = "198.18.0.2" // /30 peer used as the takeover next hop
	tunProbeDNS = "223.5.5.5"  // adapter DNS (AliDNS); the :53 datagram is hijacked in-process
	tunMTU      = 1500
	// tunDNSHost is the resolver address published on the adapter; it matches
	// the host part of tunDNSAddr.
	tunDNSHost = "127.0.0.1"
	// tunDNSAddr is where the engine answers the system resolver while the
	// adapter is up. Loopback on purpose: the query never leaves the machine
	// and never depends on the capture path, so name resolution keeps working
	// even while the packet pipeline is being verified or is dead. The
	// adapter's own address would be routed into wintun instead of being
	// delivered locally, which is exactly the dependency this avoids.
	tunDNSAddr = "127.0.0.1:53"
)
