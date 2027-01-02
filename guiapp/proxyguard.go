package guiapp

import (
	"net"
	"strconv"
	"time"

	"github.com/esrrhs/gohome/loggo"
)

// System proxy guard.
//
// The OS proxy registration is a single per-user registry value, and any other
// proxy client, VPN or "network optimiser" is free to overwrite it. Without a
// guard the user's traffic silently leaves through whatever was registered
// last, which is exactly the failure that is hardest to notice: everything
// still works, just not through this app.
//
// The guard is opt-in (settings.json: proxy_guard). Turning it on makes the
// switch authoritative, which also means the user cannot turn the system proxy
// off from the Windows settings page while it is enabled — that surprise is why
// the default is off.

// proxyGuardInterval is deliberately slow: this is a repair loop, not a race.
const proxyGuardInterval = 30 * time.Second

// proxyDeadStreak counts consecutive checks where the registration was ours but
// the engine behind it was not accepting connections.
var proxyDeadStreak int

// proxyDeadLimit is how many checks in a row (90s) the engine may be gone
// before the registration is withdrawn.
const proxyDeadLimit = 3

// proxyGuardLoop runs for the lifetime of the process and does nothing unless
// the guard is on and the registration is currently ours.
func (a *App) proxyGuardLoop() {
	ticker := time.NewTicker(proxyGuardInterval)
	defer ticker.Stop()
	for range ticker.C {
		a.proxyGuardCheck()
	}
}

func (a *App) proxyGuardCheck() {
	a.mu.Lock()
	active := a.proxyGuard && a.sysProxyActive && a.running
	cfg := a.lastCfg
	a.mu.Unlock()
	if !active {
		return
	}
	httpPort, socksPort, err := proxyPorts(cfg.HTTPListen, cfg.Socks5Listen)
	if err != nil {
		return
	}
	// Still pointing at us: nothing to repair — unless the engine behind the
	// registration stopped accepting connections. A wedged engine with the OS
	// proxy still registered black-holes every app that honours it, which the
	// user experiences as "no internet" while the network is fine. Withdrawing
	// the registration falls back to the direct path instead.
	if sysproxyEnabled() && sysproxyProxyServerContains(httpPort, socksPort) {
		if engineAccepting(httpPort, socksPort) {
			proxyDeadStreak = 0
			return
		}
		proxyDeadStreak++
		loggo.Warn("[GUI] system proxy is still registered but the engine is not accepting connections (%d/%d)",
			proxyDeadStreak, proxyDeadLimit)
		if proxyDeadStreak < proxyDeadLimit {
			return
		}
		proxyDeadStreak = 0
		loggo.Error("[GUI] withdrawing the system proxy: the engine stopped listening behind it")
		a.mu.Lock()
		defer a.mu.Unlock()
		if err := a.applySystemProxyLocked(false); err != nil {
			loggo.Warn("[GUI] withdraw the dead system proxy: %s", err.Error())
		}
		return
	}
	loggo.Warn("[GUI] system proxy was changed by another program; restoring it")
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.applySystemProxyLocked(true); err != nil {
		loggo.Warn("[GUI] proxy guard could not restore the system proxy: %s", err.Error())
	}
}

// engineAccepting reports whether the engine's HTTP and SOCKS5 inbound ports
// still accept a loopback connection. It is a liveness check, not a proxy test:
// the guard only needs to know whether the port advertised in the OS setting
// leads anywhere.
func engineAccepting(httpPort, socksPort int) bool {
	for _, port := range []int{httpPort, socksPort} {
		if port <= 0 {
			continue
		}
		conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second)
		if err != nil {
			return false
		}
		_ = conn.Close()
	}
	return true
}
