//go:build darwin

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// run is the macOS guard half of the mutual-restart pair. It is started by the
// GUI with --watch <app-binary> --data-dir <dir> and lives in its own session,
// so it survives the app it guards.
//
// Contract (mirrored in guiapp/watchdog_darwin.go):
//   - watchdog.stop present  → deliberate quit; exit and stay out of the way.
//   - instance.state pid dead → the app disappeared; start a replacement.
func run() int {
	target, dataDir := "", ""
	args := os.Args[1:]
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--watch":
			if i+1 < len(args) {
				target = args[i+1]
				i++
			}
		case "--data-dir":
			if i+1 < len(args) {
				dataDir = args[i+1]
				i++
			}
		}
	}
	if target == "" {
		fmt.Fprintln(os.Stderr, "yellowsocks-watchdog: --watch <app-binary> is required")
		return 2
	}
	if dataDir == "" {
		dataDir = filepath.Dir(target)
	}

	stopPath := filepath.Join(dataDir, "watchdog.stop")
	pidPath := filepath.Join(dataDir, "watchdog.pid")
	statePath := filepath.Join(dataDir, "instance.state")
	_ = os.WriteFile(pidPath, []byte(strconv.Itoa(os.Getpid())), 0o644)
	defer func() { _ = os.Remove(pidPath) }()

	for {
		if _, err := os.Stat(stopPath); err == nil {
			return 0
		}
		if pid, ok := readPid(statePath); ok && alive(pid) {
			time.Sleep(time.Second)
			continue
		}
		// The app is gone without an intentional quit: bring it back.
		cmd := exec.Command(target, "--restarted", "--data-dir", dataDir)
		cmd.Dir = filepath.Dir(target)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			time.Sleep(2 * time.Second)
			continue
		}
		_ = cmd.Process.Release()
		// Give it time to claim the instance lock and rewrite instance.state.
		time.Sleep(3 * time.Second)
	}
}

func readPid(path string) (int, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}

// alive checks the pid and, when ps answers, that it is still our app: a
// recycled pid must not keep the guard from restarting a dead GUI.
func alive(pid int) bool {
	p, err := os.FindProcess(pid)
	if err != nil || p.Signal(syscall.Signal(0)) != nil {
		return false
	}
	out, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "comm=").Output()
	if err != nil {
		return true // cannot tell; assume alive rather than spawn duplicates
	}
	return strings.Contains(string(out), "yellowsocks-gui")
}
