// Package route decides, for one destination, whether to dial it directly or
// forward it through the upstream.
//
// This is the entire routing surface YellowSocks ships. Destinations that a
// remote node cannot reach anyway — private, loopback, link-local, CGNAT,
// multicast and reserved ranges — go direct; everything else goes through the
// upstream. There are no domain tables, CIDR allow-lists, GeoIP lookups or
// rule/global/direct modes in this project.
//
// A host that wants rule-based splitting can implement Policy itself and hand
// it to the engine; github.com/esrrhs/split-routing is the extracted
// implementation, and its *Router satisfies this interface as-is.
package route

import (
	"net"
)

// Policy maps one destination to direct or proxied. ip is nil when only the
// host name is known.
type Policy interface {
	Direct(host string, ip net.IP) bool // true = dial directly
}

// reservedCIDRs are the RFC private, loopback, link-local, CGNAT, multicast
// and reserved ranges. They are never reachable through a remote node, so they
// always stay direct even when everything else is proxied.
var reservedCIDRs = []string{
	"10.0.0.0/8",
	"172.16.0.0/12",
	"192.168.0.0/16",
	"127.0.0.0/8",
	"169.254.0.0/16",
	"100.64.0.0/10", // CGNAT
	"224.0.0.0/4",   // multicast
	"240.0.0.0/4",   // reserved (includes 255.255.255.255 broadcast)
	"::/128",        // unspecified
	"::1/128",       // loopback
	"fc00::/7",      // unique local
	"fe80::/10",     // link-local
	"ff00::/8",      // IPv6 multicast
}

// Default is the policy every YellowSocks build uses: proxy everything except
// the reserved ranges above. It carries no data beyond those ranges and is
// safe for concurrent use.
type Default struct {
	nets []*net.IPNet
}

// NewDefault builds the default policy with the reserved ranges pre-parsed.
func NewDefault() *Default {
	d := &Default{nets: make([]*net.IPNet, 0, len(reservedCIDRs))}
	for _, cidr := range reservedCIDRs {
		if _, ipnet, err := net.ParseCIDR(cidr); err == nil {
			d.nets = append(d.nets, ipnet)
		}
	}
	return d
}

// Fallback is the nil-safe policy the servers use when their configuration
// leaves Policy unset.
var Fallback Policy = NewDefault()

// Direct reports whether the destination must be dialed locally.
func (d *Default) Direct(host string, ip net.IP) bool {
	ip = canonicalIP(ip)
	if ip == nil {
		if parsed := net.ParseIP(host); parsed != nil {
			ip = canonicalIP(parsed)
		}
	}
	if ip == nil {
		return false
	}
	for _, ipnet := range d.nets {
		if ipnet.Contains(ip) {
			return true
		}
	}
	return false
}

// canonicalIP turns IPv4 and IPv4-mapped IPv6 into a 4-byte address so the
// same CIDR applies to both spellings.
func canonicalIP(ip net.IP) net.IP {
	if ip == nil {
		return nil
	}
	if v4 := ip.To4(); v4 != nil {
		return v4
	}
	return ip
}
