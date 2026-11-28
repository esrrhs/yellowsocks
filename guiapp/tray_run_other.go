//go:build !darwin

package guiapp

import "github.com/energye/systray"

// trayRun starts the platform tray. Outside macOS systray owns its event loop
// and blocks here until Quit.
func trayRun(onReady, onExit func()) {
	systray.Run(onReady, onExit)
}
