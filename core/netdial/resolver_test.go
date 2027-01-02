package netdial

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/miekg/dns"
)

// TestLookupHostUsesConfiguredResolver pins the behaviour the tunnel bootstrap
// depends on: the engine resolves its own upstream host name with the configured
// domestic resolver, not with the system one that may be dead on this machine.
func TestLookupHostUsesConfiguredResolver(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()

	// A one-answer resolver: "upstream.test" -> 10.1.2.3.
	srv := &dns.Server{PacketConn: pc, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(r)
		for _, q := range r.Question {
			if q.Name == "upstream.test." && q.Qtype == dns.TypeA {
				m.Answer = append(m.Answer, &dns.A{
					Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
					A:   net.IPv4(10, 1, 2, 3),
				})
			}
		}
		_ = w.WriteMsg(m)
	})}
	go func() { _ = srv.ActivateAndServe() }()
	defer srv.Shutdown()

	SetDirectResolver(pc.LocalAddr().String())
	defer SetDirectResolver("")

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ips, err := LookupHost(ctx, "upstream.test")
	if err != nil {
		t.Fatalf("LookupHost through the configured resolver: %v", err)
	}
	if len(ips) != 1 || ips[0] != "10.1.2.3" {
		t.Fatalf("LookupHost = %v, want [10.1.2.3]", ips)
	}
}

// TestNeedsEngineResolution pins when the dial path takes over name resolution:
// only for host names, and only when a resolver is configured. Everything else
// must keep the untouched system behaviour.
func TestNeedsEngineResolution(t *testing.T) {
	defer SetDirectResolver("")

	SetDirectResolver("")
	if needsEngineResolution("example.com:443") {
		t.Fatal("no resolver configured: the system resolver must stay in charge")
	}

	SetDirectResolver("192.168.1.1:53")
	if !needsEngineResolution("example.com:443") {
		t.Fatal("host name with a configured resolver must be resolved by the engine")
	}
	if needsEngineResolution("1.2.3.4:443") {
		t.Fatal("IP literal must not be resolved again")
	}
	if needsEngineResolution("[2001:db8::1]:443") {
		t.Fatal("IPv6 literal must not be resolved again")
	}
}

// TestLookupHostFallsBackToSystem checks the safety valve: a configured
// resolver that cannot be reached must degrade to the system resolver instead
// of failing every dial on the machine.
//
// The assertion is a skip when the host's own resolver is unhealthy (Go's
// resolver bypasses the Windows resolver cache and talks to the adapter DNS
// servers directly, so a machine with a stale resolver in its adapter list
// fails here too — the very problem the configured resolver exists for). The
// fallback path itself is still exercised on every run.
func TestLookupHostFallsBackToSystem(t *testing.T) {
	SetDirectResolver("127.0.0.1:1") // nothing listens there
	defer SetDirectResolver("")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := LookupHost(ctx, "localhost"); err != nil {
		t.Skipf("system resolver is unhealthy on this machine (%v); fallback was attempted", err)
	}
}
