package netdial

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"time"

	"github.com/esrrhs/gohome/loggo"
)

// Engine-side name resolution.
//
// Every lookup the engine makes for its own traffic (the upstream node's host
// name, a direct relay's host name) used to go through Go's system resolver,
// which reads the adapter list and tries the servers in it. A machine whose
// list carries a resolver that does not answer — a stale DHCP entry for another
// subnet, an IPv6 server on a network without IPv6 routing — makes those
// lookups slow or failing, while ordinary applications never notice because
// Windows' own resolver client has its own cache and server health tracking.
//
// That asymmetry is exactly the "the same build works on another machine"
// report: here the node probe fails with "lookup <upstream>: i/o timeout" every
// minute, the channel is marked down, and proxied requests answer "no upstream
// SPP proxy available" even though the network is fine.
//
// The engine already knows a resolver it trusts: the configured direct DNS (the
// one the DNS server forwards domestic names to). Routing its own lookups there
// keeps the tunnel's bootstrap independent from whatever the adapter list says.
var directResolver atomic.Value // string: "host:port", "" = system resolver

// resolverTimeout bounds one lookup against the direct resolver. The configured
// resolver is on the LAN, so anything slower is a failure worth reporting.
const resolverTimeout = 3 * time.Second

// SetDirectResolver configures the resolver used for the engine's own lookups.
// Empty restores the system resolver (CLI, and configurations that do not set
// direct_dns).
func SetDirectResolver(addr string) { directResolver.Store(strings.TrimSpace(addr)) }

// DirectResolver reports the configured resolver address ("" = system).
func DirectResolver() string {
	v, _ := directResolver.Load().(string)
	return v
}

// directNetResolver wraps the configured resolver in a *net.Resolver. Its Dial
// goes through Control, so in TUN mode the query leaves on the physical NIC
// instead of being captured by the adapter.
func directNetResolver(addr string) *net.Resolver {
	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			d := net.Dialer{Timeout: resolverTimeout, Control: Control}
			return d.DialContext(ctx, network, addr)
		},
	}
}

// LookupHost resolves host with the configured resolver and falls back to the
// system resolver when none is configured or the direct one fails, so a wrong
// direct_dns can never make the tunnel worse than it was.
//
// Partial answers are used: a resolver that returns A records but does not
// answer the AAAA query (common on a home router) reports an error alongside
// the addresses, and treating that as a failure would send every lookup to the
// system resolver — the slow path this exists to avoid.
func LookupHost(ctx context.Context, host string) ([]string, error) {
	if ip := net.ParseIP(host); ip != nil {
		return []string{host}, nil
	}
	if addr := DirectResolver(); addr != "" {
		ips, err := directNetResolver(addr).LookupHost(ctx, host)
		if len(ips) > 0 {
			return ips, nil
		}
		if err != nil {
			loggo.Info("[netdial] %s did not resolve %s (%v); falling back to the system resolver", addr, host, err)
		}
	}
	return net.DefaultResolver.LookupHost(ctx, host)
}

// dialHost resolves host through LookupHost and dials each address in turn. It
// is only used when a direct resolver is configured; without one the dialers
// keep Go's own behaviour untouched.
//
// The lookup gets its own budget instead of sharing the dial's: a resolver that
// spends most of the timeout leaves nothing for the connect, which used to turn
// a slow lookup into "connection timed out" for every hop of the tunnel.
func dialHost(network, host, port string, timeout time.Duration) (net.Conn, error) {
	lookupTimeout := resolverTimeout
	if timeout > 0 && timeout < lookupTimeout {
		lookupTimeout = timeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), lookupTimeout)
	ips, err := LookupHost(ctx, host)
	cancel()
	if len(ips) == 0 {
		if err == nil {
			err = fmt.Errorf("no address")
		}
		return nil, fmt.Errorf("resolve %s: %w", host, err)
	}
	// IPv4 first. A machine with IPv6 DNS answers but no working IPv6 route
	// (a common home-router setup) otherwise spends the whole timeout on an
	// unreachable AAAA address before never reaching the A one.
	ordered := make([]string, 0, len(ips))
	for _, ip := range ips {
		if parsed := net.ParseIP(ip); parsed != nil && parsed.To4() != nil {
			ordered = append(ordered, ip)
		}
	}
	for _, ip := range ips {
		if parsed := net.ParseIP(ip); parsed != nil && parsed.To4() == nil {
			ordered = append(ordered, ip)
		}
	}
	var lastErr error
	for _, ip := range ordered {
		d := net.Dialer{Timeout: timeout, Control: Control}
		conn, derr := d.Dial(network, net.JoinHostPort(ip, port))
		if derr == nil {
			return conn, nil
		}
		lastErr = derr
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("resolve %s: no address", host)
	}
	return nil, lastErr
}

// needsEngineResolution reports whether addr carries a host name that must be
// resolved by the engine instead of the OS.
func needsEngineResolution(addr string) bool {
	if DirectResolver() == "" {
		return false
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	return net.ParseIP(host) == nil
}
