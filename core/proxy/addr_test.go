package proxy

import (
	"fmt"
	"net"
	"testing"
	"time"
)

func TestAddrIP(t *testing.T) {
	if ip := addrIP(nil); ip != nil {
		t.Fatalf("addrIP(nil) = %v, want nil", ip)
	}
	if ip := addrIP(&net.TCPAddr{IP: net.ParseIP("192.0.2.7"), Port: 1080}); ip == nil || !ip.Equal(net.ParseIP("192.0.2.7")) {
		t.Fatalf("tcp addr parsed as %v", ip)
	}
	if ip := addrIP(unparseableAddr{}); ip != nil {
		t.Fatalf("non-IP addr parsed as %v, want nil", ip)
	}
}

// unparseableAddr is a net.Addr whose String() is neither host:port nor an
// IP literal, forcing addrIP down its nil-return branch.
type unparseableAddr struct{}

// The direct UDP relay must never dial broadcast, multicast or link-local
// destinations: under TUN mode the send follows the takeover route back into
// the adapter and the capture loops it into the relay again, exhausting the
// machine's UDP ports (and with them DNS) within seconds.
func TestNonRelayableUDPIP(t *testing.T) {
	cases := []struct {
		ip   string
		want bool
	}{
		{"169.254.255.255", true}, // NetBIOS broadcast, the classic loop trigger
		{"169.254.0.1", true},     // link-local unicast
		{"255.255.255.255", true}, // limited broadcast
		{"224.0.0.251", true},     // mDNS
		{"239.255.255.250", true}, // SSDP
		{"0.0.0.0", true},
		{"1.1.1.1", false},
		{"223.5.5.5", false},
		{"192.168.0.103", false},
		{"192.168.0.255", false}, // subnet broadcast keeps its physical route
		{"198.18.0.3", false},    // fake-ip is dropped by the DNS check instead
		{"::1", false},
		{"ff02::1", true},
		{"fe80::1", true},
	}
	for _, tc := range cases {
		if got := nonRelayableUDPIP(net.ParseIP(tc.ip)); got != tc.want {
			t.Errorf("nonRelayableUDPIP(%s) = %v, want %v", tc.ip, got, tc.want)
		}
	}
	if nonRelayableUDPIP(nil) {
		t.Error("nonRelayableUDPIP(nil) = true, want false")
	}
}

func (unparseableAddr) Network() string { return "tcp" }
func (unparseableAddr) String() string  { return "not-an-address" }

type fakeRelayConn struct {
	local  net.Addr
	remote net.Addr
}

func (c *fakeRelayConn) Read([]byte) (int, error)         { return 0, nil }
func (c *fakeRelayConn) Write(b []byte) (int, error)      { return len(b), nil }
func (c *fakeRelayConn) Close() error                     { return nil }
func (c *fakeRelayConn) LocalAddr() net.Addr              { return c.local }
func (c *fakeRelayConn) RemoteAddr() net.Addr             { return c.remote }
func (c *fakeRelayConn) SetDeadline(time.Time) error      { return nil }
func (c *fakeRelayConn) SetReadDeadline(time.Time) error  { return nil }
func (c *fakeRelayConn) SetWriteDeadline(time.Time) error { return nil }

// listenClientUDPRelay used to call remote.To4() before checking remote for
// nil, which panicked when the peer address was not IP-parsable.
func TestListenClientUDPRelayNilAddrDoesNotPanic(t *testing.T) {
	cases := []struct {
		name   string
		conn   net.Conn
		wantV6 bool
	}{
		{
			name:   "both addresses unparsable falls back to ipv4",
			conn:   &fakeRelayConn{local: unparseableAddr{}, remote: unparseableAddr{}},
			wantV6: false,
		},
		{
			name: "ipv4 peer",
			conn: &fakeRelayConn{
				local:  &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1080},
				remote: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 40001},
			},
			wantV6: false,
		},
		{
			name: "ipv6 peer",
			conn: &fakeRelayConn{
				local:  &net.TCPAddr{IP: net.ParseIP("::1"), Port: 1080},
				remote: &net.TCPAddr{IP: net.ParseIP("::1"), Port: 40001},
			},
			wantV6: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conn, bnd, err := listenClientUDPRelay(tc.conn)
			if err != nil {
				t.Fatalf("listen: %v", err)
			}
			defer conn.Close()

			host, _, err := net.SplitHostPort(bnd)
			if err != nil {
				t.Fatalf("bnd addr %q: %v", bnd, err)
			}
			isV6 := net.ParseIP(host).To4() == nil
			if isV6 != tc.wantV6 {
				t.Fatalf("relay bound to %s, wantIPv6=%v", bnd, tc.wantV6)
			}
		})
	}
}

// A UDP association must not grow one socket (plus read goroutine) per arbitrary
// target forever: the registry reuses sockets by target, caps the count, and closeAll
// releases every socket.
func TestDirectUDPRegistryReuseCapAndClose(t *testing.T) {
	r := newDirectUDPRegistry()

	first, fresh, err := r.get("127.0.0.1:9000")
	if err != nil || !fresh {
		t.Fatalf("first get: fresh=%v err=%v", fresh, err)
	}
	if !sameUDPAddr(first.addr, &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 9000}) {
		t.Fatalf("resolved endpoint mismatch: %v", first.addr)
	}
	again, fresh, err := r.get("127.0.0.1:9000")
	if err != nil || fresh || again != first {
		t.Fatalf("second get must reuse: fresh=%v same=%v err=%v", fresh, again == first, err)
	}
	r.mu.Lock()
	if len(r.sessions) != 1 {
		r.mu.Unlock()
		t.Fatalf("map len=%d, want 1", len(r.sessions))
	}
	r.mu.Unlock()

	// A domain target is resolved exactly once: every later lookup returns the
	// same cached session and endpoint, so sends and the reply filter can never
	// disagree on which peer owns the association.
	domA, domFresh, err := r.get("localhost:9000")
	if err != nil || !domFresh {
		t.Fatalf("domain first get: fresh=%v err=%v", domFresh, err)
	}
	domB, domFresh, err := r.get("localhost:9000")
	if err != nil || domFresh || domB != domA || !sameUDPAddr(domA.addr, domB.addr) {
		t.Fatalf("domain endpoint must be resolved once and reused: same=%v err=%v", domB == domA, err)
	}

	// Fill up to the cap with distinct ephemeral targets; none of these sockets
	// ever send a packet, they only consume a wildcard local port.
	for i := 2; i < maxDirectUDPSessions; i++ {
		if _, _, err := r.get(fmt.Sprintf("127.0.0.1:%d", 20000+i)); err != nil {
			t.Fatalf("session %d: %v", i, err)
		}
	}
	if _, _, err := r.get("127.0.0.1:1"); err == nil {
		t.Fatal("session beyond the cap must be rejected")
	}

r.closeAll()
	r.mu.Lock()
	got := len(r.sessions)
	r.mu.Unlock()
	if got != 0 {
		t.Fatalf("closeAll left %d tracked sessions", got)
	}
	// A closed socket fails immediately; no deadline needed, the close unblocks reads.
	if _, _, err := first.conn.ReadFromUDP(make([]byte, 1)); err == nil {
		t.Fatal("read from closed socket unexpectedly succeeded")
	}
}
