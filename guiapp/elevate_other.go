//go:build !windows && !darwin

package guiapp

import "errors"

func isElevated() bool { return false }

func tunNeedsElevation() bool { return true }

func relaunchElevated() error {
	return errors.New("TUN mode is not supported on this platform yet")
}
