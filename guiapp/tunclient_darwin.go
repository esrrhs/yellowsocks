//go:build darwin

package guiapp

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/esrrhs/gohome/loggo"
	"github.com/esrrhs/yellowsocks/core/netdial"
)

// The GUI never runs as root. TUN needs root (utun, routes, resolver changes),
// so the work is delegated to a small privileged daemon installed once with a
// single authorization prompt and then started by launchd at every boot.
// Toggling TUN afterwards is only a socket command — no further password
// prompts, which is the whole point of this split.
const (
	tunHelperLabel     = "com.yellowsocks.tun-helper"
	tunHelperSocket    = "/var/run/yellowsocks-tun.sock"
	tunHelperInstall   = "/Library/PrivilegedHelperTools/" + tunHelperLabel
	tunHelperPlist     = "/Library/LaunchDaemons/" + tunHelperLabel + ".plist"
	tunHelperVersion   = "10"
	tunHelperCallLimit = 60 * time.Second
)

type tunHelperRequest struct {
	Cmd       string   `json:"cmd"`
	Socks5    string   `json:"socks5,omitempty"`
	DNS       string   `json:"dns,omitempty"`
	Upstreams []string `json:"upstreams,omitempty"`
	// System proxy, for Cmd "sysproxy". networksetup needs root, so the GUI
	// cannot apply it itself.
	ProxyOn   bool `json:"proxy_on,omitempty"`
	HTTPPort  int  `json:"http_port,omitempty"`
	SocksPort int  `json:"socks_port,omitempty"`
}

type tunHelperReply struct {
	OK      bool   `json:"ok"`
	Active  bool   `json:"active"`
	Version string `json:"version,omitempty"`
	Detail  string `json:"detail,omitempty"`
	Error   string `json:"error,omitempty"`
}

func helperCall(req tunHelperRequest, timeout time.Duration) (tunHelperReply, error) {
	var rep tunHelperReply
	conn, err := net.DialTimeout("unix", tunHelperSocket, timeout)
	if err != nil {
		return rep, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return rep, err
	}
	if err := json.NewDecoder(conn).Decode(&rep); err != nil {
		return rep, err
	}
	return rep, nil
}

// ensureTunHelper makes sure the daemon is installed and answering. The first
// call on a machine raises one authorization prompt; every later call is a
// local socket round trip. A failed install is remembered for the life of the
// process: the automatic retry ladder must never turn one failure into a
// stream of password prompts.
func ensureTunHelper() error {
	if helperReady() {
		return nil
	}
	if helperInstalled() {
		// Installed but not answering (yet). At login launchd starts the GUI
		// agent and the privileged daemon at the same time, and the socket can
		// be a few seconds late; asking for a password to reinstall something
		// that is already on disk was the "why does it ask again" bug. Wait for
		// the running daemon first, and only fall through when it answers with
		// a different build (a real update).
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			rep, err := helperCall(tunHelperRequest{Cmd: "status"}, 800*time.Millisecond)
			if err == nil && rep.OK {
				if rep.Version == tunHelperVersion {
					return nil
				}
				break // right daemon, old build: an update needs authorization
			}
			time.Sleep(300 * time.Millisecond)
		}
	}
	helperInstallMu.Lock()
	if !helperInstallTried {
		helperInstallTried = true
		helperInstallErr = installTunHelper()
	}
	err := helperInstallErr
	helperInstallMu.Unlock()
	if err != nil {
		return err
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if helperReady() {
			return nil
		}
		time.Sleep(300 * time.Millisecond)
	}
	return errors.New("the privileged helper did not start")
}

// helperInstalled reports whether a previous install is already on disk.
func helperInstalled() bool {
	if _, err := os.Stat(tunHelperInstall); err != nil {
		return false
	}
	_, err := os.Stat(tunHelperPlist)
	return err == nil
}

var (
	helperInstallMu    sync.Mutex
	helperInstallTried bool
	helperInstallErr   error
)

func helperReady() bool {
	rep, err := helperCall(tunHelperRequest{Cmd: "status"}, 800*time.Millisecond)
	return err == nil && rep.OK && rep.Version == tunHelperVersion
}

func installTunHelper() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	src := filepath.Join(filepath.Dir(exe), "yellowsocks-tun-helper")
	if _, err := os.Stat(src); err != nil {
		return fmt.Errorf("helper binary is missing next to the app: %w", err)
	}
	script := fmt.Sprintf(`#!/bin/sh
set -e
mkdir -p /Library/PrivilegedHelperTools
install -m 0755 -o root -g wheel %s %s
cat > %s <<'YS_PLIST'
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key><string>%s</string>
    <key>ProgramArguments</key>
    <array>
        <string>%s</string>
        <string>--data-dir</string>
        <string>%s</string>
        <string>--socket</string>
        <string>%s</string>
    </array>
    <key>RunAtLoad</key><true/>
    <key>KeepAlive</key><true/>
    <key>StandardOutPath</key><string>/var/log/%s.log</string>
    <key>StandardErrorPath</key><string>/var/log/%s.log</string>
</dict>
</plist>
YS_PLIST
launchctl bootout system/%s >/dev/null 2>&1 || true
sleep 1
if ! launchctl bootstrap system %s >/dev/null 2>&1; then
    # Older launchd (and some bootstrap namespaces) reject the modern
    # bootstrap with EIO; the legacy loader still registers the same job.
    launchctl load -w %s
fi
`, shellQuote(src), shellQuote(tunHelperInstall),
		shellQuote(tunHelperPlist), tunHelperLabel, tunHelperInstall, DataDir(), tunHelperSocket,
		tunHelperLabel, tunHelperLabel, tunHelperLabel, tunHelperPlist, tunHelperPlist)

	path := filepath.Join(os.TempDir(), "yellowsocks-install-helper.sh")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		return err
	}
	defer func() { _ = os.Remove(path) }()

	apple := fmt.Sprintf("do shell script %s with administrator privileges", appleScriptQuote("/bin/sh "+shellQuote(path)))
	out, err := exec.Command("/usr/bin/osascript", "-e", apple).CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("installing the privileged helper failed: %s", msg)
	}
	loggo.Info("[TUN] privileged helper installed")
	return nil
}

// --- GUI-side bindings -----------------------------------------------------

func tunEnable(params TunParams) error {
	if err := ensureTunHelper(); err != nil {
		return err
	}
	rep, err := helperCall(tunHelperRequest{
		Cmd:       "enable",
		Socks5:    params.Socks5Addr,
		DNS:       params.DNSAddr,
		Upstreams: params.UpstreamIPs,
	}, tunHelperCallLimit)
	if err != nil {
		return fmt.Errorf("TUN helper: %w", err)
	}
	if !rep.OK {
		return errors.New(rep.Error)
	}
	return nil
}

func tunDisable() error {
	// The helper owns the adapter; the engine pin lives in this process.
	netdial.SetBindInterface(0)
	rep, err := helperCall(tunHelperRequest{Cmd: "disable"}, 15*time.Second)
	if err != nil {
		return nil // helper not installed or already gone: nothing to undo
	}
	if !rep.OK {
		return errors.New(rep.Error)
	}
	return nil
}

func tunIsActive() bool { return tunActiveProbe() }

// tunActiveProbe is the helper query; unit tests replace it so they do not
// depend on whether a privileged daemon happens to be installed on the host.
var tunActiveProbe = func() bool {
	rep, err := helperCall(tunHelperRequest{Cmd: "status"}, time.Second)
	return err == nil && rep.OK && rep.Active
}

func tunShutdownPlatform() error { return tunDisable() }

func tunSessionStatsLive() string {
	rep, err := helperCall(tunHelperRequest{Cmd: "status"}, time.Second)
	if err != nil {
		return "helper-unavailable"
	}
	if !rep.Active {
		return "inactive"
	}
	return rep.Detail
}

// enginePinInterval is how often the GUI re-checks which NIC carries the
// default route while TUN mode owns the engine.
const enginePinInterval = 3 * time.Second

// bindEngineToPhysical pins this process' engine dials to the NIC that carries
// the default route. On macOS that is mandatory while TUN is up: without it the
// engine's own relay/DNS dials would be captured by its own tunnel. It is also
// idempotent, so the pin monitor can call it every few seconds.
func (a *App) bindEngineToPhysical() {
	phys := defaultPhysicalInterface()
	if phys == "" {
		return
	}
	iface, err := net.InterfaceByName(phys)
	if err != nil {
		loggo.Warn("[GUI] bind engine to %s: %v", phys, err)
		return
	}
	idx := uint32(iface.Index)
	if netdial.BindInterface() == idx {
		return
	}
	netdial.SetBindInterface(idx)
	loggo.Info("[GUI] engine dials pinned to %s (index %d)", phys, idx)
}

// startEnginePinMonitor keeps the engine pin on the physical NIC carrying the
// default route. The TUN manager and its own network-change handler run in the
// privileged helper, where netdial.SetBindInterface only affects the helper:
// without this loop a Wi-Fi switch onto another adapter would leave every
// engine dial pinned to a NIC that no longer carries the default route, and
// each dial would fail with EADDRNOTAVAIL until TUN was restarted by hand.
func (a *App) startEnginePinMonitor() {
	a.mu.Lock()
	if a.enginePinStop != nil {
		a.mu.Unlock()
		return
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	a.enginePinStop, a.enginePinDone = stop, done
	a.mu.Unlock()

	go func() {
		defer close(done)
		ticker := time.NewTicker(enginePinInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				a.bindEngineToPhysical()
			}
		}
	}()
}

// stopEnginePinMonitor stops the pin monitor and waits for the loop to exit, so
// a teardown never races a re-pin.
func (a *App) stopEnginePinMonitor() {
	a.mu.Lock()
	stop, done := a.enginePinStop, a.enginePinDone
	a.enginePinStop, a.enginePinDone = nil, nil
	a.mu.Unlock()
	if stop == nil {
		return
	}
	close(stop)
	<-done
}

// defaultPhysicalInterface names the NIC carrying the default route. Used when
// the GUI attaches to an adapter the helper brought up earlier.
func defaultPhysicalInterface() string {
	if out, err := exec.Command("route", "-n", "get", "default").Output(); err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "interface:") {
				continue
			}
			ifName := strings.TrimSpace(strings.TrimPrefix(line, "interface:"))
			if isPhysicalInterfaceName(ifName) {
				return ifName
			}
			break
		}
	}
	// A default route pointing at a tunnel is useless as an engine pin: this
	// app's own utun can own it while an earlier bring-up is still settling.
	// Fall back to the routing table and take a real NIC.
	out, err := exec.Command("netstat", "-rn", "-f", "inet").Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 || fields[0] != "default" {
			continue
		}
		if name := fields[len(fields)-1]; isPhysicalInterfaceName(name) {
			return name
		}
	}
	return ""
}

// isPhysicalInterfaceName rejects the virtual adapters an engine dial must never
// be pinned to: the app's own tunnel, loopback, tunnel stubs and Wi-Fi peer
// interfaces.
func isPhysicalInterfaceName(name string) bool {
	if name == "" || name == "lo0" {
		return false
	}
	for _, prefix := range []string{"utun", "gif", "stf", "ipsec", "awdl", "llw", "bridge", "lo"} {
		if strings.HasPrefix(name, prefix) {
			return false
		}
	}
	return true
}

// recoverTunResidue asks the helper to restore resolver settings a crashed run
// left hijacked. When the helper is not installed there is nothing it could
// have changed.
func recoverTunResidue() {	// An active adapter still owns the resolver settings; restoring them now
	// would break the running hijack (and the journal must stay in place until
	// that adapter tears down).
	if tunIsActive() {
		return
	}
	if _, err := os.Stat(tunHelperSocket); err != nil {
		return
	}
	_, _ = helperCall(tunHelperRequest{Cmd: "recover"}, 5*time.Second)
}

// tunDNSHandledInEnable reports whether the platform's bring-up starts the
// engine's TUN resolver itself. The macOS helper applies the resolver settings
// and the :53 hijack stays in the engine, so the GUI arms it after tunEnable.
func tunDNSHandledInEnable() bool { return false }

// --- privileged helper -----------------------------------------------------

// RunTunHelper serves the TUN control socket. It must run as root; launchd
// starts it at boot from the installed launchd job.
func RunTunHelper(socket string) error {
	if os.Geteuid() != 0 {
		return errors.New("the TUN helper must run as root")
	}
	hostRecoverTunResidue()
	if err := os.MkdirAll(filepath.Dir(socket), 0o755); err != nil {
		return err
	}
	_ = os.Remove(socket)
	ln, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	if err := os.Chmod(socket, 0o666); err != nil {
		loggo.Warn("[TUN] chmod helper socket: %v", err)
	}
	loggo.Info("[TUN] helper listening on %s", socket)

	var mu sync.Mutex
	for {
		conn, err := ln.Accept()
		if err != nil {
			return err
		}
		go func() {
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(2 * time.Minute))
			var req tunHelperRequest
			if err := json.NewDecoder(conn).Decode(&req); err != nil {
				return
			}
			mu.Lock()
			rep := handleTunHelperRequest(req)
			mu.Unlock()
			_ = json.NewEncoder(conn).Encode(rep)
		}()
	}
}

func handleTunHelperRequest(req tunHelperRequest) tunHelperReply {
	reply := func(err error) tunHelperReply {
		if err != nil {
			loggo.Warn("[TUN] helper %s: %v", req.Cmd, err)
			return tunHelperReply{OK: false, Active: hostTunIsActive(), Version: tunHelperVersion, Detail: hostTunStats(), Error: err.Error()}
		}
		return tunHelperReply{OK: true, Active: hostTunIsActive(), Version: tunHelperVersion, Detail: hostTunStats()}
	}
	switch req.Cmd {
	case "ping", "status":
		return reply(nil)
	case "recover":
		hostRecoverTunResidue()
		return reply(nil)
	case "enable":
		if err := validateHelperProxy(req.Socks5); err != nil {
			return reply(err)
		}
		var upstreams []string
		for _, s := range req.Upstreams {
			if ip := net.ParseIP(s); ip != nil {
				upstreams = append(upstreams, ip.String())
			}
		}
		return reply(hostTunEnable(TunParams{
			Socks5Addr:  req.Socks5,
			DNSAddr:     req.DNS,
			UpstreamIPs: upstreams,
		}))
	case "disable":
		return reply(hostTunDisable())
	case "sysproxy":
		return reply(hostApplySystemProxy(req.ProxyOn, req.HTTPPort, req.SocksPort))
	default:
		return reply(fmt.Errorf("unknown command %q", req.Cmd))
	}
}

// validateHelperProxy refuses anything but a loopback SOCKS5 endpoint: the
// socket is reachable by local users, and pointing system traffic at an
// arbitrary host would be a local traffic-interception primitive.
func validateHelperProxy(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid SOCKS5 address %q", addr)
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("SOCKS5 address must be loopback, got %q", addr)
	}
	return nil
}
