//go:build darwin

package guiapp

import (
	"os"
	"testing"
)

// The darwin TUN state lives in a privileged daemon, so the package tests must
// not consult the host's real helper: whether it is installed and active is
// machine state, not code behaviour.
func TestMain(m *testing.M) {
	tunActiveProbe = func() bool { return false }
	os.Exit(m.Run())
}
