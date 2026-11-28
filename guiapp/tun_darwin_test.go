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

func TestParseIPv6DefaultRoute(t *testing.T) {
	out := `   route to: ::
destination: ::
       mask: default
    gateway: fe80::1%en0
  interface: en0
      flags: <UP,GATEWAY,DONE,PRCLONING,GLOBAL>
`
	gw, ifName, ok := parseIPv6DefaultRoute(out)
	if !ok || gw != "fe80::1%en0" || ifName != "en0" {
		t.Fatalf("got gw=%q if=%q ok=%t, want fe80::1%%en0/en0/true", gw, ifName, ok)
	}
	if _, _, ok := parseIPv6DefaultRoute("route: writing to routing socket: not found\n"); ok {
		t.Fatal("missing default route must report ok=false")
	}
}
