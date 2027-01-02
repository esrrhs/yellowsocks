//go:build windows

package guiapp

import (
	"context"
	"time"

	"github.com/esrrhs/gohome/loggo"
)

var (
	procShowWindowAsync = user32.NewProc("ShowWindowAsync")
	procSetWindowPos    = user32.NewProc("SetWindowPos")
)

const (
	swpNoSize         = 0x0001
	swpNoMove         = 0x0002
	swpNoActivate     = 0x0010
	swpAsyncWindowPos = 0x4000
	hwndTopmost       = ^uintptr(0) // (HWND)-1
	hwndNotTopmost    = ^uintptr(1) // (HWND)-2
)

// showMainWindowSteps raises the Wails window on Windows without ever making
// a blocking cross-thread Win32 call from this goroutine.
//
// On 2027-01-02 the tray raise used the Wails runtime here: WindowUnminimise
// and WindowSetAlwaysOnTop are synchronous cross-thread sends (ShowWindow /
// SetWindowPos) that wait for the UI thread, while WindowShow posts a callback
// to that thread whose SetFocus blocked for 2m44s. The UI thread and this
// goroutine then waited on each other and the whole app stopped answering.
//
// The primitives below either post to the owning thread (ShowWindowAsync,
// SetWindowPos with SWP_ASYNCWINDOWPOS) or refuse fast without a synchronous
// send (SetForegroundWindow when the window is still hidden). Wails' explicit
// SetFocus is dropped on purpose: showing the window must not depend on the
// WebView's input queue answering.
func showMainWindowSteps(_ context.Context) {
	hwnd := findMainWindow()
	if hwnd == 0 {
		loggo.Warn("[GUI] tray show: main window not found")
		return
	}

	timedTrayStep("show", func() {
		cmd := uintptr(swShow)
		if iconic, _, _ := procIsIconic.Call(hwnd); iconic != 0 {
			cmd = swRestore
		}
		procShowWindowAsync.Call(hwnd, cmd)
	})

	timedTrayStep("topmost", func() {
		const flags = swpNoSize | swpNoMove | swpNoActivate | swpAsyncWindowPos
		procSetWindowPos.Call(hwnd, hwndTopmost, 0, 0, 0, 0, flags)
		procSetWindowPos.Call(hwnd, hwndNotTopmost, 0, 0, 0, 0, flags)
	})

	timedTrayStep("activate", func() {
		// The show above was posted, and SetForegroundWindow ignores a window
		// that is still hidden; wait briefly for the UI thread to make it
		// visible. If it does not, the UI thread is stalled, and calling
		// SetForegroundWindow now would just park this goroutine in another
		// cross-thread send.
		deadline := time.Now().Add(800 * time.Millisecond)
		for {
			if visible, _, _ := procIsWindowVisible.Call(hwnd); visible != 0 {
				procSetForegroundWindow.Call(hwnd)
				return
			}
			if time.Now().After(deadline) {
				loggo.Warn("[GUI] tray show: window stayed hidden for 800ms; skipping foreground activation")
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	})
}
