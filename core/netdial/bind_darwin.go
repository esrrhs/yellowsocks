//go:build darwin

package netdial

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// IP_BOUND_IF / IPV6_BOUND_IF pin a socket to one interface before connect.
// macOS also has IP_UNICAST_IF, but IP_BOUND_IF is the documented, widely used
// option (Clash and sing-box use it here).
func bindControl(index uint32, network string, c syscall.RawConn) error {
	return c.Control(func(fd uintptr) {
		_ = bindSocketFDFamily(fd, index, network)
	})
}

// bindSocketFD pins an existing socket (e.g. a ListenUDP socket whose sends
// follow the routing table) to the pinned interface, assuming IPv4.
func bindSocketFD(fd uintptr) error {
	return bindSocketFDFamily(fd, BindInterface(), "udp4")
}

func bindSocketFDFamily(fd uintptr, index uint32, network string) error {
	switch network {
	case "ip6", "tcp6", "udp6":
		return unix.SetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_BOUND_IF, int(index))
	default:
		return unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_BOUND_IF, int(index))
	}
}
