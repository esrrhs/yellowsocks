//go:build !darwin

package guiapp

// Non-macOS platforms keep their native Dock/taskbar presence, so the
// menu-bar-only configuration and extra activation hop are no-ops.
func configureDock() {}

func activateWindowApp() {}
