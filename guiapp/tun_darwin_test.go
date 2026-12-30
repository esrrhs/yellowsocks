//go:build darwin

package guiapp

import (
	"net"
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

// The exemption routes only make sense for real IPv4 subnets: a host address
// has no neighbours, a loopback prefix never reaches the physical link and v6
// belongs to the separate take-over.
func TestOnLinkPrefixes4(t *testing.T) {
	cidr := func(s string) *net.IPNet {
		ip, n, err := net.ParseCIDR(s)
		if err != nil {
			t.Fatalf("parse %s: %v", s, err)
		}
		return &net.IPNet{IP: ip, Mask: n.Mask}
	}
	addrs := []net.Addr{
		cidr("192.168.1.7/24"),
		cidr("169.254.3.4/16"),
		cidr("10.1.2.3/32"),
		cidr("127.0.0.1/8"),
		cidr("fd00::1/64"),
		cidr("2409:8a55:30d5:ad90::1/64"),
	}
	got := onLinkPrefixes4(addrs)
	want := []string{"192.168.1.0/24", "169.254.0.0/16"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func TestPhysNetEqual(t *testing.T) {
	base := physNetSnapshot{
		ifName: "en0",
		ifIdx:  14,
		gw:     "192.168.1.1",
		lan:    []string{"192.168.1.0/24"},
		if6:    "en0",
		gw6:    "fe80::1%en0",
	}
	same := base
	same.lan = []string{"192.168.1.0/24"}
	if !physNetEqual(base, same) {
		t.Fatal("identical snapshots must compare equal")
	}
	gwChanged := base
	gwChanged.gw = "192.168.31.1"
	if physNetEqual(base, gwChanged) {
		t.Fatal("gateway change must be detected")
	}
	lanChanged := base
	lanChanged.lan = []string{"192.168.31.0/24"}
	if physNetEqual(base, lanChanged) {
		t.Fatal("on-link subnet change must be detected")
	}
	v6Changed := base
	v6Changed.gw6 = ""
	v6Changed.if6 = ""
	if physNetEqual(base, v6Changed) {
		t.Fatal("IPv6 default route change must be detected")
	}
}
