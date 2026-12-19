//go:build windows

package guiapp

import (
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Probes behind the health self-check. The tray helpers (findTrayWindow,
// trayResponds) come from the tray watchdog; this file adds the main window.

var (
	procIsWindowVisible = moduser32.NewProc("IsWindowVisible")

	mainEnumOnce  sync.Once
	mainEnumProc  uintptr
	mainEnumMu    sync.Mutex
	mainEnumFound uintptr
	mainEnumSelf  = windows.GetCurrentProcessId()
)

// findMainWindow locates the Wails window of this process. Registered once for
// the same reason as the tray callback (syscall.NewCallback has a hard cap).
// The mutex serialises callers (visibility loop and self-check can overlap)
// because the callback writes a shared result slot.
func findMainWindow() uintptr {
	mainEnumOnce.Do(func() {
		mainEnumProc = syscall.NewCallback(func(hwnd uintptr, _ uintptr) uintptr {
			var pid uint32
			procGetWindowPID.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
			if pid != mainEnumSelf {
				return 1
			}
			var buf [64]uint16
			n, _, _ := procGetClassNameW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
			if n == 0 || windows.UTF16ToString(buf[:n]) != "wailsWindow" {
				return 1
			}
			mainEnumFound = hwnd
			return 0
		})
	})
	mainEnumMu.Lock()
	defer mainEnumMu.Unlock()
	mainEnumFound = 0
	procEnumWindows.Call(mainEnumProc, 0)
	return mainEnumFound
}

// mainWindowState reports whether the main window is on screen and whether its
// thread still dispatches messages. A window that no longer exists reports
// "responsive": the self-check must not fight the shutdown path.
func mainWindowState() (visible bool, responsive bool) {
	hwnd := findMainWindow()
	if hwnd == 0 {
		return false, true
	}
	v, _, _ := procIsWindowVisible.Call(hwnd)
	return v != 0, windowResponds(hwnd)
}

// windowResponds sends WM_NULL and waits for the owning thread to dispatch it.
func windowResponds(hwnd uintptr) bool {
	// Alt+Space and the title-bar menu run the UI thread in menu mode, which
	// postpones sent messages by design; that is not a wedged thread.
	if windowInMenuMode(hwnd) {
		return true
	}
	// Generous on purpose: a loaded machine can hold the UI thread for
	// seconds, and a false probe miss used to feed the restart loop.
	var res uintptr
	const timeoutMS = 4000
	r1, _, _ := procSendMsgTimeout.Call(hwnd, wmNull, 0, 0, 0, timeoutMS, uintptr(unsafe.Pointer(&res)))
	return r1 != 0
}

// windowIsVisible reports only whether the Wails window is on screen. Unlike
// mainWindowState it skips the WM_NULL responsiveness probe: the visibility
// loop runs every second and must never block on a stalled UI thread.
func windowIsVisible() bool {
	hwnd := findMainWindow()
	if hwnd == 0 {
		return false
	}
	v, _, _ := procIsWindowVisible.Call(hwnd)
	return v != 0
}

// trayLoopResponsive reports whether the tray's message loop answers. A tray
// window that is gone (still starting, or already shut down) counts as
// responsive; only a window that is there and silent is the failure. A window
// that never appeared after the grace period IS a failure: without it the
// icon cannot exist and the user cannot reach the app, and a fresh process is
// the only thing that can retry the systray initialization.
func trayLoopResponsive() bool {
	hwnd := findTrayWindow()
	if hwnd == 0 {
		start := trayArmedAt.Load()
		return start == 0 || time.Since(time.Unix(0, start)) < 90*time.Second
	}
	return trayResponds(hwnd)
}
