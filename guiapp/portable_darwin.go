//go:build darwin

package guiapp

// A macOS .app is a signed unit: writing settings, logs and the instance
// socket into Contents/MacOS both breaks code signing and lands in a directory
// that is read-only for a properly installed bundle. The per-user directory is
// the only sane location; --data-dir still overrides it (the elevated TUN copy
// passes the same path).
func allowPortableDataDir() bool { return false }
