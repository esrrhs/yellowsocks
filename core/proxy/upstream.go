package proxy

// StaticUpstream is an UpstreamProvider that points at a single, fixed
// SOCKS5 server. It lets the engine forward proxied traffic to any generic
// RFC 1928 SOCKS5 server (supporting TCP CONNECT and optionally UDP
// ASSOCIATE) without going through the SPP manager.
type StaticUpstream struct {
	addr string
	user string
	pass string
}

// NewStaticUpstream creates a static upstream provider. user/pass may be
// empty when the server needs no authentication.
func NewStaticUpstream(addr, user, pass string) *StaticUpstream {
	return &StaticUpstream{addr: addr, user: user, pass: pass}
}

// Socks5Addr returns the fixed upstream address.
func (u *StaticUpstream) Socks5Addr() string { return u.addr }

// Socks5Auth returns the configured upstream credentials.
func (u *StaticUpstream) Socks5Auth() (string, string) { return u.user, u.pass }

// Addr returns the upstream address (used for display in the API).
func (u *StaticUpstream) Addr() string { return u.addr }

// SupportsIPv6 reports whether the upstream can carry an IPv6 destination.
// A generic SOCKS5 server is addressed with ATYP 0x04 by RFC 1928 and most
// servers route it, so a static upstream is treated as capable. SPP channels
// are not.
func (u *StaticUpstream) SupportsIPv6(string) bool { return true }

// IPv6Forwarder is implemented by upstream providers that can forward an IPv6
// destination. nodeName is the node chosen for the connection; providers
// without a pool may ignore it. A provider that does not implement this is
// treated as IPv4-only, which keeps the historical SPP behaviour.
type IPv6Forwarder interface {
	SupportsIPv6(nodeName string) bool
}

// canForwardIPv6 reports whether the upstream (and the selected node) can
// carry an IPv6 destination.
func canForwardIPv6(u UpstreamProvider, nodeName string) bool {
	if f, ok := u.(IPv6Forwarder); ok {
		return f.SupportsIPv6(nodeName)
	}
	return false
}
