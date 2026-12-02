package dns

import (
	"net"
	"strings"
)

// directHosts is a test route.Policy: the listed names resolve locally, every
// other destination goes through the remote resolver. It stands in for the
// rule-based router that used to drive these tests.
type directHosts map[string]struct{}

func newDirectHosts(hosts ...string) directHosts {
	m := make(directHosts, len(hosts))
	for _, h := range hosts {
		m[strings.ToLower(strings.Trim(h, "."))] = struct{}{}
	}
	return m
}

func (d directHosts) Direct(host string, ip net.IP) bool {
	_, ok := d[strings.ToLower(strings.Trim(host, "."))]
	return ok
}
