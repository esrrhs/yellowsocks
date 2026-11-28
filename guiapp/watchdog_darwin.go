//go:build darwin

package guiapp

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/esrrhs/gohome/loggo"
)

// Mutual-restart guard on macOS. Windows builds it on named kernel objects;
// the same contract is expressed here with files and signals:
//
//   - watchdog.stop is the "the user asked to quit, do not resurrect me"
//     marker. It is written by an intentional quit and removed at every
//     startup, before the guard is ensured.
//   - watchdog.pid names the live guard so the app can tell a missing one from
//     a running one and replace it.
//   - instance.state records the app's pid, which is what the guard polls.
//
// The two processes stay in the same data directory, so a helper started by
// either copy — user or the elevated TUN copy — finds the same files.

const (
	watchdogStopName = "watchdog.stop"
	watchdogPidName  = "watchdog.pid"
	instanceState    = "instance.state"
)

func watchdogStopPath() string  { return filepath.Join(DataDir(), watchdogStopName) }
func watchdogPidPath() string   { return filepath.Join(DataDir(), watchdogPidName) }
func instanceStatePath() string { return filepath.Join(DataDir(), instanceState) }

// clearWatchdogStop drops a marker left by a previous intentional quit.
func clearWatchdogStop() { _ = os.Remove(watchdogStopPath()) }

// stopWatchdog tells the guard this exit is deliberate, then waits briefly for
// it to go away.
func stopWatchdog() {
	// Marker first: a guard that reads it between our signal and its own death
	// must not restart the app.
	_ = os.WriteFile(watchdogStopPath(), []byte(time.Now().Format(time.RFC3339Nano)), 0o644)
	pid, ok := readPidFile(watchdogPidPath())
	if !ok {
		return
	}
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Signal(syscall.SIGTERM)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if p, err := os.FindProcess(pid); err != nil || p.Signal(syscall.Signal(0)) != nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// writeInstanceState records this instance's pid for the guard.
func writeInstanceState() {
	_ = os.WriteFile(instanceStatePath(), []byte(strconv.Itoa(os.Getpid())), 0o644)
}

// watchdogLoop keeps the guard alive for the life of the app. The guard, in
// turn, starts this app again if it disappears.
func (a *App) watchdogLoop() {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	ensureWatchdog()
	for {
		select {
		case <-a.shutdownDone:
			return
		case <-ticker.C:
			ensureWatchdog()
		}
	}
}

func ensureWatchdog() {
	// An intentional quit is in progress (or already happened): the marker is
	// authoritative until the next startup clears it.
	if _, err := os.Stat(watchdogStopPath()); err == nil {
		return
	}
	if pid, ok := readPidFile(watchdogPidPath()); ok {
		if p, err := os.FindProcess(pid); err == nil && p.Signal(syscall.Signal(0)) == nil {
			return
		}
	}
	exe, err := os.Executable()
	if err != nil {
		return
	}
	guard := filepath.Join(filepath.Dir(exe), "yellowsocks-watchdog")
	if _, err := os.Stat(guard); err != nil {
		// Development builds do not ship the guard; the app still works, just
		// without mutual restart.
		return
	}
	cmd := exec.Command(guard, "--watch", exe, "--data-dir", DataDir())
	cmd.Dir = filepath.Dir(exe)
	// Its own session: the guard must outlive this process, not die with its
	// process group.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdout = nil
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		loggo.Warn("[GUI] start watchdog: %v", err)
		return
	}
	_ = os.WriteFile(watchdogPidPath(), []byte(strconv.Itoa(cmd.Process.Pid)), 0o644)
	loggo.Info("[GUI] watchdog started (pid %d)", cmd.Process.Pid)
	_ = cmd.Process.Release()
}

func readPidFile(path string) (int, bool) {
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
