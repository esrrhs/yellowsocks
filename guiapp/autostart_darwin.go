//go:build darwin

package guiapp

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/esrrhs/gohome/loggo"
)

// Launch-at-login on macOS is a per-user LaunchAgent: a property list in
// ~/Library/LaunchAgents that launchd reads at login. It is the direct
// counterpart of the Windows logon task, with one honest difference: an agent
// runs as the logged-in user, so TUN mode still needs the one-time
// authorization prompt after a login start (a root daemon cannot draw the GUI
// and would need a signed helper, which is out of scope for this milestone).

const launchAgentLabel = "com.yellowsocks.gui"

func launchAgentPath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, "Library", "LaunchAgents", launchAgentLabel+".plist")
}

// launchAtLoginEnabled reports whether the agent is registered. The file is
// the source of truth, exactly like the registry key on Windows.
func launchAtLoginEnabled() bool {
	p := launchAgentPath()
	if p == "" {
		return false
	}
	_, err := os.Stat(p)
	return err == nil
}

func enableLaunchAtLogin() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	p := launchAgentPath()
	if p == "" {
		return fmt.Errorf("cannot locate the user home directory")
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	plist := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>%s</string>
    <key>ProgramArguments</key>
    <array>
        <string>%s</string>
        <string>--hidden</string>
    </array>
    <key>RunAtLoad</key>
    <true/>
    <key>ProcessType</key>
    <string>Interactive</string>
</dict>
</plist>
`, launchAgentLabel, exe)
	if err := os.WriteFile(p, []byte(plist), 0o644); err != nil {
		return err
	}
	// RunAtLoad only fires at the next login; bootstrap now so the entry is
	// live for the current session too. Best effort: launchd may already know
	// the label from a previous registration.
	_ = exec.Command("launchctl", "bootout", launchAgentDomain(), p).Run()
	if err := exec.Command("launchctl", "bootstrap", launchAgentDomain(), p).Run(); err != nil {
		loggo.Warn("[GUI] launchctl bootstrap: %v", err)
	}
	loggo.Info("[GUI] launch at login registered: %s", p)
	return nil
}

func disableLaunchAtLogin() error {
	p := launchAgentPath()
	if p == "" {
		return nil
	}
	_ = exec.Command("launchctl", "bootout", launchAgentDomain(), p).Run()
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	}
	loggo.Info("[GUI] launch at login removed")
	return nil
}

// syncLaunchAtLogin repairs a registration that points at an older copy of the
// app (the bundle may have been moved, or replaced by an update).
func syncLaunchAtLogin(st guiSettings) {
	if !st.LaunchAtLogin || !launchAtLoginEnabled() {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		return
	}
	data, err := os.ReadFile(launchAgentPath())
	if err == nil && strings.Contains(string(data), exe) {
		return
	}
	if err := enableLaunchAtLogin(); err != nil {
		loggo.Warn("[GUI] repair launch at login: %v", err)
	}
}

func launchAgentDomain() string {
	return "gui/" + strconv.Itoa(os.Getuid())
}
