package proxy

import (
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/esrrhs/yellowsocks/core/netdial"
)

// canonicalHost rewrites an address the way gohome's SOCKS encoder expects it.
// IPv4-mapped IPv6 becomes IPv4. A real IPv6 address is left as IPv6 text.
func canonicalHost(host string) string {
	host = strings.TrimSpace(host)
	if len(host) >= 2 && host[0] == '[' && host[len(host)-1] == ']' {
		host = host[1 : len(host)-1]
	}
	if ip := net.ParseIP(host); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			return v4.String()
		}
		return ip.String()
	}
	return host
}

// isIPv6Literal returns true if host is an IPv6 address (excluding IPv4-mapped IPv6).
func isIPv6Literal(host string) bool {
	host = strings.TrimSpace(host)
	if len(host) >= 2 && host[0] == '[' && host[len(host)-1] == ']' {
		host = host[1 : len(host)-1]
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.To4() == nil
}

func joinDialAddr(host string, port int) string {
	return net.JoinHostPort(canonicalHost(host), strconv.Itoa(port))
}

// addrString renders a peer address, tolerating a nil one (a closed
// connection reports nil).
func addrString(a net.Addr) string {
	if a == nil {
		return ""
	}
	return a.String()
}

// nonRelayableUDPIP reports whether ip is a destination the direct UDP relay
// must drop instead of dialing it.
//
// The relay's sockets are pinned to the physical interface with IP_UNICAST_IF,
// but that option only steers unicast routing: a broadcast or multicast
// datagram still follows the routing table, which in TUN mode points back into
// the virtual adapter. The capture then forwards the same datagram into the
// relay again, the relay sends it again, and the feedback loop consumes the
// machine's whole UDP ephemeral port range within seconds. Once the ports are
// gone UDP/53 fails as well, so every application looks offline. The classic
// trigger is NetBIOS name resolution to 169.254.255.255:137/:138, which Windows
// broadcasts periodically.
//
// None of these destinations can mean anything through a TUN-captured relay
// anyway: they are scoped to a local link the tunnel is not part of.
func nonRelayableUDPIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	v4 := ip.To4()
	if v4 == nil {
		return ip.IsUnspecified() || ip.IsMulticast() || ip.IsLinkLocalUnicast()
	}
	switch {
	case v4[0] == 0:
		// 0.0.0.0/8: "this network", never a real peer.
		return true
	case v4[0] == 169 && v4[1] == 254:
		// 169.254.0.0/16 link-local, including the 169.254.255.255 broadcast
		// NetBIOS name resolution uses.
		return true
	case v4[0] >= 224:
		// 224.0.0.0/4 multicast and 240.0.0.0/4 reserved (which contains
		// 255.255.255.255).
		return true
	}
	return false
}

// listenUDPFor opens a socket that can send to host. IPv6 literals use udp6
// so the write is not stuck on an IPv4-only wildcard socket.
func listenUDPFor(host string) (*net.UDPConn, error) {
	var conn *net.UDPConn
	var err error
	network := "udp4"
	if ip := net.ParseIP(canonicalHost(host)); ip != nil && ip.To4() == nil {
		network = "udp6"
		conn, err = net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6unspecified, Port: 0})
	} else {
		conn, err = net.ListenUDP("udp4", nil)
	}
	if err != nil {
		return nil, err
	}
	// Direct UDP relays send to arbitrary real targets; under TUN mode the
	// interface pin keeps those sends off the virtual adapter. The bind is a
	// no-op unless TUN mode is active.
	if berr := netdial.BindUDPConnFamily(conn, network); berr != nil {
		_ = conn.Close()
		return nil, berr
	}
	return conn, nil
}

// listenClientUDPRelay binds the SOCKS5 UDP relay on the same family as the
// client TCP connection. An IPv6 client cannot send to an IPv4 wildcard socket.
func listenClientUDPRelay(client net.Conn) (*net.UDPConn, string, error) {
	local := addrIP(client.LocalAddr())
	remote := addrIP(client.RemoteAddr())
	// nil guards must precede To4(): addrIP returns nil for a non-IP
	// address, and calling To4() on nil would panic.
	ipv6 := remote != nil && remote.To4() == nil
	if remote == nil && local != nil && local.To4() == nil {
		ipv6 = true
	}

	network := "udp4"
	laddr := &net.UDPAddr{IP: net.IPv4zero, Port: 0}
	if ipv6 {
		network = "udp6"
		laddr = &net.UDPAddr{IP: net.IPv6unspecified, Port: 0}
	}
	conn, err := net.ListenUDP(network, laddr)
	if err != nil {
		return nil, "", err
	}

	port := conn.LocalAddr().(*net.UDPAddr).Port
	replyIP := "127.0.0.1"
	if ipv6 {
		replyIP = "::1"
		if local != nil && local.To4() == nil && !local.IsUnspecified() {
			replyIP = local.String()
		}
	} else if local != nil {
		if v4 := local.To4(); v4 != nil && !v4.IsUnspecified() {
			replyIP = v4.String()
		}
	}
	return conn, net.JoinHostPort(replyIP, strconv.Itoa(port)), nil
}

func addrIP(addr net.Addr) net.IP {
	if addr == nil {
		return nil
	}
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		return net.ParseIP(addr.String())
	}
	return net.ParseIP(host)
}

// sameUDPAddr reports whether two UDP endpoints share IP and port.
func sameUDPAddr(a, b *net.UDPAddr) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Port == b.Port && a.IP.Equal(b.IP)
}

// maxDirectUDPSessions bounds how many distinct direct targets a single UDP
// association may open sockets to. Each entry owns a socket and a read goroutine;
// without the limit one client could exhaust the process's file descriptors.
const maxDirectUDPSessions = 256

// maxGlobalDirectUDPSessions bounds outbound direct UDP sockets across every
// association. One association can name up to maxDirectUDPSessions targets, so
// the per-association cap alone cannot keep the process inside the OS's
// ephemeral UDP port budget (Windows exposes 16384 ports; exhaustion breaks
// DNS as well and looks like a total network outage).
const maxGlobalDirectUDPSessions = 2048

var globalDirectUDPSessions atomic.Int64

// directUDPSession is one outbound socket plus the single endpoint its
// target resolved to. The endpoint is resolved once on creation and shared by
// every send and the reply filter for the whole association, so a round-robin
// domain (RFC 1794) cannot make later datagrams hit a peer whose replies the
// read loop drops.
type directUDPSession struct {
	conn *net.UDPConn
	addr *net.UDPAddr
}

// directUDPRegistry tracks one outbound UDP session per direct target.
type directUDPRegistry struct {
	mu       sync.Mutex
	sessions map[string]*directUDPSession
}

func newDirectUDPRegistry() *directUDPRegistry {
	return &directUDPRegistry{sessions: make(map[string]*directUDPSession)}
}

// get returns the cached session for targetAddr, resolving the name and
// creating a socket only on first use. fresh is true when a new session was
// made so the caller can start its read loop.
func (r *directUDPRegistry) get(targetAddr string) (sess *directUDPSession, fresh bool, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s, ok := r.sessions[targetAddr]; ok {
		return s, false, nil
	}
	if len(r.sessions) >= maxDirectUDPSessions {
		return nil, false, fmt.Errorf("too many direct UDP sessions (%d cap)", maxDirectUDPSessions)
	}
	addr, err := net.ResolveUDPAddr("udp", targetAddr)
	if err != nil {
		return nil, false, err
	}
	if n := globalDirectUDPSessions.Add(1); n > maxGlobalDirectUDPSessions {
		globalDirectUDPSessions.Add(-1)
		return nil, false, fmt.Errorf("too many direct UDP sessions (%d global cap)", maxGlobalDirectUDPSessions)
	}
	c, err := listenUDPFor(addr.IP.String())
	if err != nil {
		globalDirectUDPSessions.Add(-1)
		return nil, false, err
	}
	sess = &directUDPSession{conn: c, addr: addr}
	r.sessions[targetAddr] = sess
	return sess, true, nil
}

// closeAll releases every tracked socket; afterward the registry must not be used.
func (r *directUDPRegistry) closeAll() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range r.sessions {
		_ = s.conn.Close()
		globalDirectUDPSessions.Add(-1)
	}
	r.sessions = map[string]*directUDPSession{}
}
