//go:build darwin

package guiapp

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// TUN mode needs root on macOS (utun creation, route table, DNS changes).
// Like the Windows shell, the whole app is relaunched elevated once and keeps
// the GUI: `open` starts the bundle inside the user's Aqua session with the
// authorization, so the window still appears.
func isElevated() bool { return os.Geteuid() == 0 }

// The GUI never elevates itself on macOS: TUN runs in the privileged helper
// daemon, which is installed once (see tunclient_darwin.go).
func tunNeedsElevation() bool { return false }

// relaunchElevated asks for authorization with osascript and starts a copy of
// this app with --elevated. The data directory is passed explicitly: a root
// process would otherwise resolve ~/Library/Application Support to root's home
// and lose the user's config, settings and traffic record.
func relaunchElevated() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	dataDir := DataDir()

	var command string
	// Run the executable itself, not `open`: LaunchServices re-launches the
	// bundle as the console user and the TUN bring-up then fails the
	// isElevated() check. `do shell script` runs this command as root inside
	// the user's graphical session, so the window still appears.
	command = fmt.Sprintf("nohup %s --elevated --data-dir %s >/dev/null 2>&1 &",
		shellQuote(exe), shellQuote(dataDir))

	scriptPath := filepath.Join(os.TempDir(), "yellowsocks-elevate.sh")
	script := "#!/bin/sh\n" + command + "\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		return err
	}
	defer func() { _ = os.Remove(scriptPath) }()

	apple := fmt.Sprintf("do shell script %s with administrator privileges",
		appleScriptQuote("/bin/sh "+shellQuote(scriptPath)))
	out, err := exec.Command("/usr/bin/osascript", "-e", apple).CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("authorization failed: %s", msg)
	}
	return nil
}

// shellQuote single-quotes an argument for /bin/sh.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// appleScriptQuote escapes a string for an AppleScript string literal.
func appleScriptQuote(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}
