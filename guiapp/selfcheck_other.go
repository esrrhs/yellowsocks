//go:build !windows

package guiapp

// The window and tray probes are Win32 message pings. Elsewhere the window
// can be closed to a menu bar with its timers throttled, so visibility is
// reported as false and the self-check enforces nothing it cannot measure.
func mainWindowState() (visible bool, responsive bool) { return false, true }

func trayLoopResponsive() bool { return true }

// Non-Windows shells handle their own window visibility. Reporting visible
// leaves the frontend on document.visibilityState alone, which is the only
// signal available there.
func windowIsVisible() bool { return true }
