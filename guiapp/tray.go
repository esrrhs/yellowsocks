package guiapp

import (
	_ "embed"
	"encoding/binary"
	"fmt"
	goruntime "runtime"
	"sync"
	"sync/atomic"
	"time"

	wailsruntime "github.com/wailsapp/wails/v2/pkg/runtime"

	"github.com/energye/systray"
	"github.com/esrrhs/gohome/loggo"
)

//go:embed appicon.png
var appIconPNG []byte

// The library removes the icon only when its message loop handles the WM_CLOSE
// that Quit posts; Quit itself just posts and returns. Exiting right afterwards
// leaves the icon on the taskbar as a dead picture: it stays until the pointer
// crosses it, and clicking it does nothing. A shutdown that waits for the loop
// turns that ghost into a clean exit.
var (
	trayStarted atomic.Bool
	trayExited  = make(chan struct{})
	// trayArmedAt is when runTray began; the self-check uses it to give the
	// systray library a grace period before a missing tray window counts as
	// a failure.
	trayArmedAt atomic.Int64
)

// runTray populates and serves the system tray menu. It runs in its own
// goroutine started by App.startup. energye/systray is the community fork
// designed to coexist with Wails' event loop.
//
// The menu mirrors the dashboard instead of offering a second, independent set
// of switches: every title is refreshed from the same state the window reads,
// once a second. A tray that silently disagrees with the window is worse than
// no tray at all.
func runTray(a *App) {
	stop := make(chan struct{})
	trayStarted.Store(true)
	trayArmedAt.Store(time.Now().UnixNano())
	trayRun(func() {
		trayStart(a, stop)
	}, func() { close(stop) })
	close(trayExited)
}

// trayStart builds the menu and starts the refresh ticker. It runs once the
// platform tray backend is ready.
func trayStart(a *App, stop chan struct{}) {
	{
		systray.SetIcon(trayIcon())
		systray.SetTooltip("YellowSocks")

		// Every label comes from the shared catalogue, in the language the
		// window is using. The titles set here are the first paint; refreshTray
		// rewrites them once a second, which is also how a language switch in
		// the window reaches the menu without the menu being rebuilt.
		lang := a.GetLanguage()
		m := newTrayMenu()

		// Status lines: disabled items used as read-only text. Two of them
		// keep the icon useful without opening the window.
		m.status = systray.AddMenuItem(tr(lang, "tray.stopped", nil), "Current transfer rate")
		m.status.Disable()
		m.conns = systray.AddMenuItem(tr(lang, "tray.conns", map[string]string{"n": "0"}), "Active connections")
		m.conns.Disable()
		systray.AddSeparator()

		m.show = systray.AddMenuItem(tr(lang, "tray.show", nil), "Show the YellowSocks window")
		systray.AddSeparator()
		m.start = systray.AddMenuItem(tr(lang, "tray.start", nil), "Start the proxy engine")
		m.stop = systray.AddMenuItem(tr(lang, "tray.stop", nil), "Stop the proxy engine")
		m.stop.Disable()
		m.sysProxy = systray.AddMenuItem(tr(lang, "tray.systemProxyOff", nil), "Toggle the OS-wide system proxy")
		m.tun = systray.AddMenuItem(tr(lang, "tray.tunOff", nil), "Toggle TUN mode (needs administrator)")
		// Routing mode: one item that names the active mode with the three
		// choices nested under it, the same shape as every tray proxy client.
		// Hidden entirely when the policy in use has no modes (a stock build).
		m.mode = systray.AddMenuItem(tr(lang, "mode.label", nil), "Routing mode")
		m.modeRule = m.mode.AddSubMenuItemCheckbox(tr(lang, "tray.modeRule", nil), "Route by the rule sets", true)
		m.modeGlobal = m.mode.AddSubMenuItemCheckbox(tr(lang, "tray.modeGlobal", nil), "Proxy everything", false)
		m.modeDirect = m.mode.AddSubMenuItemCheckbox(tr(lang, "tray.modeDirect", nil), "Connect directly", false)

		systray.AddSeparator()
		m.quit = systray.AddMenuItem(tr(lang, "tray.quit", nil), "Quit YellowSocks")

		// A left click on the icon is the reflex for "open it again" once the
		// window has been closed to the tray, and on Windows it did nothing
		// at all before: only the menu item was wired. The menu keeps its own
		// entry as the discoverable equivalent, and the right click still
		// opens the menu because only the left button is claimed here.
		//
		// These handlers run on the tray's message-loop thread, inside its
		// window procedure. Anything slow or blocking there does not just make
		// the window late -- it stops the loop itself, and the icon answers no
		// click until the app restarts. Every handler therefore only spawns a
		// goroutine; showMainWindow and quitWithWatchdog do the actual work.
		systray.SetOnClick(func(systray.IMenu) { go showMainWindow(a) })
		m.show.Click(func() { go showMainWindow(a) })
		m.start.Click(func() {
			go func() {
				_ = a.StartEngine()
				refreshTray(a, m)
			}()
		})
		m.stop.Click(func() {
			go func() {
				_ = a.StopEngine()
				refreshTray(a, m)
			}()
		})
		m.sysProxy.Click(func() {
			go func() {
				_ = a.SetSystemProxy(!a.GetSystemProxy())
				refreshTray(a, m)
			}()
		})
		m.tun.Click(func() {
			// SetTunMode can block for the UAC handover; never do that on the
			// menu's own goroutine, which also serves the window messages.
			go func() {
				_ = a.SetTunMode(!a.GetTunMode())
				refreshTray(a, m)
			}()
		})
		modeClick := func(mode string) func() {
			return func() {
				go func() {
					_ = a.SetRouteMode(mode)
					refreshTray(a, m)
				}()
			}
		}
		m.modeRule.Click(modeClick("rule"))
		m.modeGlobal.Click(modeClick("global"))
		m.modeDirect.Click(modeClick("direct"))
		m.quit.Click(func() {
			// Quit tears the engine down, which with TUN up can take seconds;
			// the tray loop must not wait for that to unwind.
			go a.quitWithWatchdog()
		})

		refreshTray(a, m)

		go func() {
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					refreshTray(a, m)
				case <-stop:
					return
				}
			}
		}()

		go watchTrayLoop(stop)
	}
}

// trayMenu groups the items refreshTray rewrites. One value instead of a
// ten-argument list: the refresh runs from the ticker and from every click
// handler, and a new item is easy to forget in half of those call sites.
type trayMenu struct {
	status     *systray.MenuItem
	conns      *systray.MenuItem
	show       *systray.MenuItem
	start      *systray.MenuItem
	stop       *systray.MenuItem
	sysProxy   *systray.MenuItem
	tun        *systray.MenuItem
	mode       *systray.MenuItem
	modeRule   *systray.MenuItem
	modeGlobal *systray.MenuItem
	modeDirect *systray.MenuItem
	quit       *systray.MenuItem

	// mu serialises refreshTray: the ticker and one goroutine per click all
	// call it, and the systray library's menu updates are neither safe to
	// interleave with each other nor with a menu that is currently tracked.
	mu sync.Mutex
	// The four maps remember what the native menu was last told, so a tick
	// that changes nothing writes nothing: every setter call ends inside a
	// synchronous cross-thread Win32 call, and running those every second for
	// hours is what turned a slow menu into a wedged one.
	titles  map[*systray.MenuItem]string
	checked map[*systray.MenuItem]bool
	enabled map[*systray.MenuItem]bool
	hidden  map[*systray.MenuItem]bool
	tooltip string
	// tooltipSet distinguishes "never applied" from "applied the empty string".
	tooltipSet bool
}

func newTrayMenu() *trayMenu {
	return &trayMenu{
		titles:  make(map[*systray.MenuItem]string),
		checked: make(map[*systray.MenuItem]bool),
		enabled: make(map[*systray.MenuItem]bool),
		hidden:  make(map[*systray.MenuItem]bool),
	}
}

// setTitle and friends apply a value only when it differs from the one last
// applied. The cache is written after the call, so a panic mid-update leaves
// the next tick free to retry.
func (m *trayMenu) setTitle(item *systray.MenuItem, text string) {
	if m.titles[item] == text {
		return
	}
	item.SetTitle(text)
	m.titles[item] = text
}

func (m *trayMenu) setChecked(item *systray.MenuItem, on bool) {
	if prev, ok := m.checked[item]; ok && prev == on {
		return
	}
	if on {
		item.Check()
	} else {
		item.Uncheck()
	}
	m.checked[item] = on
}

func (m *trayMenu) setEnabled(item *systray.MenuItem, on bool) {
	if prev, ok := m.enabled[item]; ok && prev == on {
		return
	}
	if on {
		item.Enable()
	} else {
		item.Disable()
	}
	m.enabled[item] = on
}

func (m *trayMenu) setHidden(item *systray.MenuItem, hidden bool) {
	if prev, ok := m.hidden[item]; ok && prev == hidden {
		return
	}
	if hidden {
		item.Hide()
	} else {
		item.Show()
	}
	m.hidden[item] = hidden
}

func (m *trayMenu) setTooltip(text string) {
	if m.tooltipSet && m.tooltip == text {
		return
	}
	systray.SetTooltip(text)
	m.tooltip, m.tooltipSet = text, true
}

// refreshTray pulls one snapshot and rewrites the menu titles. Everything is
// read through the App methods, so the tray cannot drift from the window --
// language included: the titles are re-rendered from the catalogue on every
// tick, so switching the language in the window changes the menu within a
// second without restarting anything. Only values that changed reach the
// native menu (see trayMenu.mu and the setters); an idle tick costs nothing.
func refreshTray(a *App, m *trayMenu) {
	defer func() {
		// The menu is destroyed at exit while this may still be in flight;
		// a panic here would take down the shutdown path.
		_ = recover()
	}()

	m.mu.Lock()
	defer m.mu.Unlock()
	// A menu being open is not a reason to write to it: while it is tracked
	// the Win32 menu calls block until the user dismisses it, and the ticker
	// would sit in one for as long as the menu stays up (observed 46 s on
	// 2026-12-01). The next tick after it closes applies the latest state.
	if trayMenuOpen() {
		return
	}

	st := a.EngineStatus()
	lang := a.GetLanguage()
	text := func(key string, vars map[string]string) string { return tr(lang, key, vars) }

	m.setEnabled(m.start, !st.Running)
	m.setEnabled(m.stop, st.Running)

	active := 0
	up, down := int64(0), int64(0)
	if ov := a.GetOverview(); ov != nil {
		active = ov.ActiveConns
		up = ov.Rate.Upload
		down = ov.Rate.Download
	}
	activeStr := fmt.Sprintf("%d", active)
	if st.Running {
		m.setTitle(m.status, fmt.Sprintf("↓ %s  ↑ %s", trayRate(down), trayRate(up)))
		// The exit address rides along when a self-check has seen one: it is
		// the answer to "is this traffic actually leaving from where the
		// rules promise", visible without opening the window at all.
		tooltipVars := map[string]string{
			"down": trayRate(down), "up": trayRate(up), "n": activeStr,
		}
		tooltipKey := "tray.tooltipRate"
		if r := a.GetLastProbe(); r != nil && r.ExitIP != "" {
			tooltipVars["ip"] = r.ExitIP
			tooltipKey = "tray.tooltipExit"
		}
		m.setTooltip(text(tooltipKey, tooltipVars))
	} else {
		m.setTitle(m.status, text("tray.stopped", nil))
		m.setTooltip(text("tray.tooltipStopped", nil))
	}
	m.setTitle(m.conns, text("tray.conns", map[string]string{"n": activeStr}))

	m.setTitle(m.show, text("tray.show", nil))
	m.setTitle(m.start, text("tray.start", nil))
	m.setTitle(m.stop, text("tray.stop", nil))
	m.setTitle(m.quit, text("tray.quit", nil))

	if st.SystemProxy {
		m.setTitle(m.sysProxy, text("tray.systemProxyOn", nil))
	} else {
		m.setTitle(m.sysProxy, text("tray.systemProxyOff", nil))
	}
	switch {
	case st.Tun:
		m.setTitle(m.tun, text("tray.tunOn", nil))
	case st.TunError != "":
		m.setTitle(m.tun, text("tray.tunFailed", nil))
	default:
		m.setTitle(m.tun, text("tray.tunOff", nil))
	}

	// Routing mode. A policy without modes -- the built-in default, and
	// therefore every stock build -- hides the item instead of offering dead
	// switches; the overlay build shows it and a click switches live.
	modes := a.RouteModes()
	m.setHidden(m.mode, len(modes) == 0)
	if len(modes) > 0 {
		cur := a.RouteMode()
		m.setEnabled(m.mode, st.Running)
		m.setTitle(m.mode, text("tray.mode", map[string]string{"mode": trayModeLabel(lang, cur)}))
		m.setTitle(m.modeRule, text("tray.modeRule", nil))
		m.setTitle(m.modeGlobal, text("tray.modeGlobal", nil))
		m.setTitle(m.modeDirect, text("tray.modeDirect", nil))
		m.setChecked(m.modeRule, cur == "rule")
		m.setChecked(m.modeGlobal, cur == "global")
		m.setChecked(m.modeDirect, cur == "direct")
	}
}

// trayModeLabel maps a routing mode to its menu label.
func trayModeLabel(lang, mode string) string {
	switch mode {
	case "global":
		return tr(lang, "tray.modeGlobal", nil)
	case "direct":
		return tr(lang, "tray.modeDirect", nil)
	default:
		return tr(lang, "tray.modeRule", nil)
	}
}

// trayRate is the compact form used in the tooltip: one decimal is noise at a
// glance, so rates get integer units.
func trayRate(n int64) string {
	if n <= 0 {
		return "0B/s"
	}
	units := []string{"B/s", "K/s", "M/s", "G/s"}
	v := float64(n)
	i := 0
	for v >= 1024 && i < len(units)-1 {
		v /= 1024
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%d%s", int64(v), units[i])
	}
	return fmt.Sprintf("%.1f%s", v, units[i])
}

// trayShowInFlight keeps repeated clicks from piling up waiters behind a raise
// that is already running (or stuck). It is a diagnostic and a throttle, not a
// correctness lock: a show that finishes lets the next click through at once.
var trayShowInFlight atomic.Bool

// showMainWindow raises the window from the tray, from a goroutine of its own.
// The Wails runtime calls below marshal to the window's UI thread and some of
// them wait for it; running them on the tray message thread made one stuck
// call take the whole tray down with it (the icon stays, clicks do nothing).
// Unminimising is not enough for a window that was closed to the tray (that
// one is hidden, not minimised), and Windows will not hand the foreground to
// a process that is not already in front of the user, so the always-on-top
// round trip is what actually pulls it above whatever had focus.
func showMainWindow(a *App) {
	ctx := a.ctx
	if ctx == nil {
		return
	}
	if !trayShowInFlight.CompareAndSwap(false, true) {
		loggo.Warn("[GUI] tray show: an earlier raise is still in flight")
		return
	}
	defer trayShowInFlight.Store(false)

	// A step that returns late names itself in the log; a step that never
	// returns is caught by the tray watchdog and its goroutine dump instead.
	step := func(name string, f func()) {
		start := time.Now()
		f()
		if d := time.Since(start); d > 2*time.Second {
			loggo.Warn("[GUI] tray show: %s took %s", name, d.Round(time.Millisecond))
		}
	}
	step("unminimise", func() { wailsruntime.WindowUnminimise(ctx) })
	step("show", func() { wailsruntime.WindowShow(ctx) })
	step("topmost", func() {
		wailsruntime.WindowSetAlwaysOnTop(ctx, true)
		wailsruntime.WindowSetAlwaysOnTop(ctx, false)
	})
	// Accessory apps are not activated by WindowShow alone.
	step("activate", activateWindowApp)
}

// trayIcon returns icon bytes in the format the platform expects: Windows
// wants an ICO container, everything else takes PNG directly.
func trayIcon() []byte {
	if goruntime.GOOS == "windows" {
		return icoFromPNG(appIconPNG)
	}
	return appIconPNG
}

// icoFromPNG wraps a PNG into the single-image ICO container format. Windows
// supports PNG-compressed entries since Vista; a width byte of 0 means 256px
// and Windows scales it down for the tray.
func icoFromPNG(png []byte) []byte {
	const headerSize = 6 + 16 // ICONDIR + one ICONDIRENTRY
	buf := make([]byte, headerSize+len(png))
	buf[2] = 1                                  // ICONDIR.type: 1 = icon
	buf[4] = 1                                  // ICONDIR.count: 1 image
	binary.LittleEndian.PutUint16(buf[10:], 1)  // planes
	binary.LittleEndian.PutUint16(buf[12:], 32) // bits per pixel
	binary.LittleEndian.PutUint32(buf[14:], uint32(len(png)))
	binary.LittleEndian.PutUint32(buf[18:], headerSize)
	copy(buf[headerSize:], png)
	return buf
}

// systrayQuit removes the tray icon; called from App.shutdown when the app
// really exits. Quit is asynchronous, so the caller waits for the loop to
// finish (bounded) before Shutdown returns and the process goes away.
func systrayQuit() {
	// On macOS the status item is owned by the process and disappears with it;
	// systray.Quit would call NSApp terminate from inside the shutdown path,
	// re-entering the termination Wails is already running.
	if goruntime.GOOS == "darwin" {
		return
	}
	systray.Quit()
	if !trayStarted.Load() {
		return
	}
	select {
	case <-trayExited:
		loggo.Info("[GUI] tray icon removed")
	case <-time.After(3 * time.Second):
		loggo.Warn("[GUI] tray loop did not stop in time; the icon may linger until the pointer crosses it")
	}
}
