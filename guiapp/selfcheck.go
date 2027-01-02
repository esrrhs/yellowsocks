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
	selfCheckInterval = 10 * time.Second
	selfCheckStrikes  = 4 // four consecutive failed rounds is ~40s of trouble
	// Whole-machine CPU saturation can delay a message probe, so a blocked
	// thread under load needs far longer continuous evidence before the app
	// restarts. A genuine wedge never recovers and still crosses this bound
	// (the 2027-01-02 Wails SetFocus stall lasted 2m44s).
	selfCheckBusyStrikes = 12 // ~2 minutes of uninterrupted probe failures
	heartbeatMaxAge      = 90 * time.Second
	selfRestartWindow    = 15 * time.Minute
	selfRestartMaxCount  = 3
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
	lastBusy := false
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
			// adds load and makes the outage worse. The probes still run so a
			// genuinely blocked message loop (a hung SetFocus/SendMessage in
			// the UI thread) can be told apart from a merely slow one by
			// requiring far longer continuous failure while the machine is busy.
			reason, threadBlocked := a.healthProblem(now)
			if reason == "" {
				// Under load a single missed probe is routine noise; only log
				// recovery for a run long enough to have been worth noticing.
				if strikes > 0 && (!lastBusy || strikes >= selfCheckStrikes) {
					loggo.Info("[GUI] self-check: healthy again after %d failed round(s)", strikes)
				}
				strikes = 0
				lastBusy = false
				continue
			}
			busy := systemBusy()
			if busy && !threadBlocked {
				// A late WebView heartbeat under CPU starvation is expected;
				// wait for the load to settle instead of restarting into it.
				if strikes >= selfCheckStrikes {
					loggo.Info("[GUI] self-check: system is under heavy CPU load; deferring verdict")
				}
				strikes = 0
				lastBusy = false
				continue
			}
			strikes++
			lastBusy = busy
			if busy {
				if strikes == selfCheckStrikes {
					loggo.Warn("[GUI] self-check: %s; still failing under heavy CPU load, watching (%d rounds before restart)", reason, selfCheckBusyStrikes)
				}
				if strikes >= selfCheckBusyStrikes {
					strikes = 0
					a.selfRestart(reason)
				}
				continue
			}
			if strikes == 1 {
				loggo.Warn("[GUI] self-check: %s; watching", reason)
			}
			if strikes >= selfCheckStrikes {
				strikes = 0
				a.selfRestart(reason)
			}
		}
	}
}

// healthProblem names the first failed signal, or returns "" when everything
// that should be answering is answering. threadBlocked distinguishes a silent
// Win32 message loop (tray or window thread) from a late WebView heartbeat.
func (a *App) healthProblem(now time.Time) (reason string, threadBlocked bool) {
	a.mu.Lock()
	quitting := a.quitting
	a.mu.Unlock()
	if quitting {
		return "", false
	}
	if !trayLoopResponsive() {
		return "the tray icon is not answering", true
	}
	visible, mainOK := mainWindowState()
	if !mainOK {
		return "the window thread is not answering", true
	}
	// A hidden window is allowed to be quiet (Chromium throttles background
	// timers); only a window the user is looking at must keep beating.
	if visible {
		if age := time.Duration(now.UnixNano() - a.uiHeartbeat.Load()); age > heartbeatMaxAge {
			return fmt.Sprintf("the window content has not answered for %s", age.Round(time.Second)), false
		}
	}
	return "", false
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
