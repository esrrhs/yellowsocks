package core

import (
	"net"
	"strings"

	"github.com/esrrhs/yellowsocks/core/route"
)

// suffixDirectPolicy resolves one domain suffix locally and delegates every
// other destination to the built-in policy. It stands in for the rule-based
// router that the integration tests used to configure.
type suffixDirectPolicy struct {
	suffix string
}

func (p suffixDirectPolicy) Direct(host string, ip net.IP) bool {
	h := strings.ToLower(strings.Trim(host, "."))
	if h == p.suffix || strings.HasSuffix(h, "."+p.suffix) {
		return true
	}
	return route.Fallback.Direct(host, ip)
}
