//go:build !darwin

package guiapp

import (
	"runtime"

	"github.com/energye/systray"
)

// trayRun starts the platform tray. Outside macOS systray owns its event loop
// and blocks here until Quit.
//
// The tray window belongs to the OS thread that created it and its WM_* work
// is dispatched on that thread's message loop. Without LockOSThread the
// goroutine can be preempted and resumed on another OS thread between
// creating the window and entering GetMessage, leaving the tray window
// orphaned: the dump shows the loop parked in GetMessage while sent probes
// never get an answer. Pinning the goroutine keeps window and loop together.
func trayRun(onReady, onExit func()) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	systray.Run(onReady, onExit)
}
