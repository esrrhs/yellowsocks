//go:build !windows && !darwin

package guiapp

import "errors"

// TUN mode is Windows-only right now: the shells for other platforms keep
// the bindings so the frontend works everywhere, and report the feature as
// unavailable instead of silently pretending to enable it.

func tunEnable(params TunParams) error {
	return errors.New("TUN mode is not supported on this platform yet")
}

func tunDisable() error { return nil }

func tunIsActive() bool { return false }

func (a *App) bindEngineToPhysical() {}

func (a *App) startEnginePinMonitor() {}

func (a *App) stopEnginePinMonitor() {}

func tunShutdownPlatform() error { return nil }

func tunSessionStatsLive() string { return "unsupported" }

func recoverTunResidue() {}

// tunDNSHandledInEnable reports whether the platform's bring-up starts the
// engine's TUN resolver itself (Windows does, see TunParams.StartDNSListener).
func tunDNSHandledInEnable() bool { return false }
