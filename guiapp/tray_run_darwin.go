//go:build darwin

package guiapp

import (
	"github.com/energye/systray"
	"github.com/esrrhs/gohome/loggo"
)

// trayRun hosts the tray inside Wails' own NSApp loop. energye/systray's macOS
// backend creates the status item on the main thread, so its external-loop
// entry point is used and start() is queued onto that thread instead of
// starting a second application loop (which traps in AppKit).
func trayRun(onReady, onExit func()) {
	start, _ := systray.RunWithExternalLoop(onReady, onExit)
	runOnMainThread(func() {
		loggo.Info("[GUI] tray: creating status item on the main thread")
		start()
		loggo.Info("[GUI] tray: status item created")
	})
}
