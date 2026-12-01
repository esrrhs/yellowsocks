//go:build !windows

package guiapp

// The tray health watchdog pings a Win32 message-only window; on the other
// platforms the systray implementation has no equivalent handle to probe.
func watchTrayLoop(<-chan struct{}) {}

// trayMenuOpen reports whether a tray menu is tracked; the native backends
// elsewhere do not block on it, so the refresh never needs to back off.
func trayMenuOpen() bool { return false }
