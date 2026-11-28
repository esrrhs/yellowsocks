//go:build !darwin

package guiapp

// Portable ("green") mode: when the executable's directory is writable the
// data files live next to it. Windows and the CLI use this.
func allowPortableDataDir() bool { return true }
