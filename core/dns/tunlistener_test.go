package dns

import (
	"net"
	"testing"
	"time"

	"github.com/miekg/dns"
)

// TestTUNListenerAnswersAndReleases covers the socket the system resolver talks
// to while TUN mode is on: it must answer on the bound address (both transport)
// and give the port back on stop, otherwise a TUN toggle would either black-hole
// lookups or leave the address unusable for the next bring-up.
func TestTUNListenerAnswersAndReleases(t *testing.T) {
	upstream := localUDPResolver(t)
	s, err := NewServer(Config{
		ListenAddr: "127.0.0.1:0",
		DirectDNS:  upstream,
		Policy:     newDirectHosts("direct.example"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.EnableTUN(""); err != nil {
		t.Fatalf("EnableTUN: %v", err)
	}
	defer s.DisableTUN()

	// Pick a free port: binding :0 would work too, but the assertions need the
	// address the caller asked for.
	probe, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := probe.LocalAddr().String()
	_ = probe.Close()

	if err := s.StartTUNListener(addr); err != nil {
		t.Fatalf("StartTUNListener(%s): %v", addr, err)
	}
	if got := s.TUNListenerAddr(); got != addr {
		t.Fatalf("TUNListenerAddr() = %q, want %q", got, addr)
	}

	// A proxied name must come back from the fake-ip pool over the new socket.
	client := &dns.Client{Net: "udp", Timeout: 3 * time.Second}
	m := new(dns.Msg)
	m.SetQuestion("proxy.example.", dns.TypeA)
	resp, _, err := client.Exchange(m, addr)
	if err != nil {
		t.Fatalf("query %s over UDP: %v", addr, err)
	}
	if len(resp.Answer) == 0 {
		t.Fatal("no answer over the TUN listener")
	}
	a, ok := resp.Answer[0].(*dns.A)
	if !ok {
		t.Fatalf("answer is %T, want *dns.A", resp.Answer[0])
	}
	if !s.IsFakeIP(a.A.String()) {
		t.Fatalf("proxy.example -> %s, want a fake-ip address", a.A)
	}

	// The same socket must speak TCP: a truncated UDP answer makes clients
	// retry over TCP (RFC 7766).
	tcpClient := &dns.Client{Net: "tcp", Timeout: 3 * time.Second}
	if _, _, err := tcpClient.Exchange(m, addr); err != nil {
		t.Fatalf("query %s over TCP: %v", addr, err)
	}

	// Stopping must release the port so the next bring-up can bind it again.
	s.StopTUNListener()
	if got := s.TUNListenerAddr(); got != "" {
		t.Fatalf("TUNListenerAddr() = %q after stop, want empty", got)
	}
	reclaim, err := net.ListenPacket("udp", addr)
	if err != nil {
		t.Fatalf("port %s was not released: %v", addr, err)
	}
	_ = reclaim.Close()
}

// TestTUNListenerIdempotent pins that arming the listener twice (a retry that
// reuses the same address) does not leak or fail.
func TestTUNListenerIdempotent(t *testing.T) {
	s, err := NewServer(Config{ListenAddr: "127.0.0.1:0", DirectDNS: localUDPResolver(t)})
	if err != nil {
		t.Fatal(err)
	}
	probe, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := probe.LocalAddr().String()
	_ = probe.Close()

	if err := s.StartTUNListener(addr); err != nil {
		t.Fatalf("first StartTUNListener: %v", err)
	}
	if err := s.StartTUNListener(addr); err != nil {
		t.Fatalf("second StartTUNListener: %v", err)
	}
	s.StopTUNListener()
	s.StopTUNListener()
}
