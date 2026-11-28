//go:build !darwin

package guiapp

// Only the macOS TUN handover runs the app as another user; elsewhere the
// process that writes the data directory is the one that owns it.
func recordDataDirOwner() {}

func restoreDataDirOwnership() {}
