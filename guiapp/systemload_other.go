//go:build !windows

package guiapp

// systemBusy is Windows-only: the health checks on other platforms did not
// show the same CPU-starvation false positives, so they keep their existing
// behaviour.
func systemBusy() bool { return false }
