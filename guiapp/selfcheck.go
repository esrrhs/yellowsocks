package guiapp

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/esrrhs/gohome/loggo"
)

// Health self-check.
//
// The mutual-restart guard only sees a process that is GONE. This loop covers
// the other failure mode: the process is alive but its visible parts stopped
// working — the window shows a stale (often empty) page while the engine keeps
// proxying, or the tray icon answers nothing. Neither heals on its own, and
// from the user's side the app simply "broke". The loop turns sustained
// trouble into an ordinary restart handover, the same path an update takes.
//
// The signals are cheap and local:
//   - UI heartbeat: the frontend calls Ping() every few seconds; a visible
//     window whose renderer stopped pinging means the WebView (or its JS) is
//     wedged.
//   - Window thread ping: WM_NULL to the main window; a blocked handler on the
//     Wails thread stops that even while the process looks alive.
//   - Tray ping: the probe the tray watchdog uses; a dead tray loop leaves the
//     icon clickable-looking but useless.
//
// A sleeping or thrashing machine makes every clock in here lie, so a round is
// skipped whenever the loop itself was not scheduled on time, and the restart
// budget stops a wedged installation from turning into a boot loop.
const (
	selfCheckInterval   = 10 * time.Second
	selfCheckStrikes    = 4 // four consecutive failed rounds is ~40s of trouble
	heartbeatMaxAge     = 90 * time.Second
	selfRestartWindow   = 15 * time.Minute
	selfRestartMaxCount = 3
)

// Ping records that the window content is alive. Called from the frontend on a
// short interval; any failure of the WebView or its JS stops it.
func (a *App) Ping() {
	a.uiHeartbeat.Store(time.Now().UnixNano())
}

func (a *App) healthSelfCheckLoop() {
	loggo.Info("[GUI] self-check armed: UI heartbeat, window thread and tray loop; sustained failure restarts the app")
	prev := time.Now()
	strikes := 0
	ticker := time.NewTicker(selfCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-a.shutdownDone:
			return
		case now := <-ticker.C:
			// A suspend or a machine-wide stall makes this tick late; that is
			// not evidence about the window.
			if now.Sub(prev) > 3*selfCheckInterval {
				prev = now
				strikes = 0
				continue
			}
			prev = now
			// A machine pegged by something else starves a 4s message probe
			// and the WebView heartbeat while the app itself is fine; restart
			// adds load and makes the outage worse. Defer the verdict until
			// the load settles instead of counting strikes.
			if systemBusy() {
				if strikes > 0 {
					loggo.Info("[GUI] self-check: system is under heavy CPU load; deferring verdict")
				}
				strikes = 0
				continue
			}
			reason := a.healthProblem(now)
			if reason != "" && systemBusy() {
				// The probes themselves can straddle the moment load spikes.
				strikes = 0
				continue
			}
			if reason == "" {
				if strikes > 0 {
					loggo.Info("[GUI] self-check: healthy again after %d failed round(s)", strikes)
				}
				strikes = 0
				continue
			}
			strikes++
			if strikes == 1 {
				loggo.Warn("[GUI] self-check: %s; watching", reason)
				continue
			}
			if strikes >= selfCheckStrikes {
				strikes = 0
				a.selfRestart(reason)
			}
		}
	}
}

// healthProblem names the first failed signal, or returns "" when everything
// that should be answering is answering.
func (a *App) healthProblem(now time.Time) string {
	a.mu.Lock()
	quitting := a.quitting
	a.mu.Unlock()
	if quitting {
		return ""
	}
	if !trayLoopResponsive() {
		return "the tray icon is not answering"
	}
	visible, mainOK := mainWindowState()
	if !mainOK {
		return "the window thread is not answering"
	}
	// A hidden window is allowed to be quiet (Chromium throttles background
	// timers); only a window the user is looking at must keep beating.
	if visible {
		if age := time.Duration(now.UnixNano() - a.uiHeartbeat.Load()); age > heartbeatMaxAge {
			return fmt.Sprintf("the window content has not answered for %s", age.Round(time.Second))
		}
	}
	return ""
}

// selfRestart falls back to the ordinary restart handover. The guard process
// stays alive, the replacement waits for this copy's teardown exactly like an
// update does, and restart.request is consumed before the handover so it
// cannot loop.
func (a *App) selfRestart(reason string) {
	now := time.Now()
	if !allowSelfRestart(now) {
		loggo.Error("[GUI] self-check: %s; already %d self-restarts within %s, leaving the app as is",
			reason, selfRestartMaxCount, selfRestartWindow)
		return
	}
	loggo.Error("[GUI] self-check: %s; restarting the app", reason)
	if err := os.WriteFile(RestartRequestPath(), []byte(now.Format(time.RFC3339)+"\n"), 0o644); err != nil {
		loggo.Error("[GUI] self-check: writing the restart request: %v", err)
	}
}

// allowSelfRestart records the attempt and reports whether it fits the budget.
// The journal is a plain list of unix timestamps, pruned to the sliding window
// on every check.
func allowSelfRestart(now time.Time) bool {
	path := filepath.Join(DataDir(), "selfcheck-restarts.log")
	data, _ := os.ReadFile(path)
	cutoff := now.Add(-selfRestartWindow).Unix()
	var recent []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if ts, err := strconv.ParseInt(line, 10, 64); err == nil && ts >= cutoff {
			recent = append(recent, line)
		}
	}
	if len(recent) >= selfRestartMaxCount {
		return false
	}
	recent = append(recent, strconv.FormatInt(now.Unix(), 10))
	if err := os.WriteFile(path, []byte(strings.Join(recent, "\n")+"\n"), 0o644); err != nil {
		// Without a working journal the budget cannot be enforced; treat the
		// attempt as allowed once rather than skipping the recovery entirely.
		loggo.Warn("[GUI] self-check: writing the restart journal: %v", err)
	}
	return true
}
