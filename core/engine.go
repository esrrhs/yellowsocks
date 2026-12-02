package core

import (
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/esrrhs/gohome/loggo"
	"github.com/esrrhs/yellowsocks/core/api"
	appdns "github.com/esrrhs/yellowsocks/core/dns"
	"github.com/esrrhs/yellowsocks/core/proxy"
	"github.com/esrrhs/yellowsocks/core/router"
	"github.com/esrrhs/yellowsocks/core/sppclient"
	"github.com/esrrhs/yellowsocks/core/stats"
	"github.com/esrrhs/yellowsocks/core/version"
)

// EngineConfig is the Linux proxy engine configuration.
type EngineConfig struct {
	SPPServer string // remote SPP server ip:port (single node); also the SOCKS5 upstream address when SPPProto is "socks5"
	SPPProto  string // tcp, udp, kcp, quic, rudp, rdns, pingtunnel, socks5
	SPPKey    string
	SPPEncrypt       string
	SPPCompress      int
	// SPPUsername/SPPPassword authenticate against the upstream when
	// SPPProto is "socks5"; ignored for the other protocols.
	SPPUsername      string
	SPPPassword      string
	SPPRdnsDomain    string
	SPPRdnsUpstream  string
	SPPRdnsPsk       string
	SPPRdnsQueryType string
	SPPNodes         []*sppclient.Node

	// ProcessResolver attributes relayed sessions to OS processes for the
	// connections page. Platform-specific; nil on platforms without one.
	ProcessResolver proxy.ProcessResolver

	LocalSocks5 string // local SOCKS5 published by the SPP client

	DNSListen   string
	DoHListen   string
	DoTListen   string
	TLSCertFile string
	TLSKeyFile  string
	DirectDNS   string
	RemoteDoH   string

	Socks5Listen  string
	HTTPListen    string
	ProxyUsername string
	ProxyPassword string

	// EnableIPv6 lets IPv6 destinations go through SPP. Off by default because
	// the upstream usually has no IPv6 route.
	EnableIPv6 bool

	DirectDomains    []string
	DirectCIDRs      []string
	GeoIPFile        string
	ChinaDomainsFile string
	GFWDomainsFile   string
	SkipCountry      string

	// APIListen serves the statistics HTTP API. Empty disables it.
	APIListen string
	// APIToken is the admin secret: read and reset. Keep it on the reverse
	// proxy, not in a page. When empty a random one is generated and logged.
	// The sentinel "none" disables auth entirely, for trusted networks only.
	APIToken string
	// APIReadonlyToken grants GET access only.
	APIReadonlyToken string
	// APIAllowedCIDRs limits which peers may connect, by CIDR. Set it to the
	// reverse proxy so the API is unreachable from anywhere else.
	APIAllowedCIDRs []string
	// APIClientCIDRs limits the forwarded client address, by CIDR. Only
	// meaningful together with APITrustedProxies.
	APIClientCIDRs []string
	// APITrustedProxies lists CIDRs whose X-Forwarded-For is honored.
	APITrustedProxies []string
	// APIOrigins lists CORS origins allowed to call the API from a browser.
	// Empty allows any origin; ["none"] disables CORS (use behind a
	// same-origin reverse proxy).
	APIOrigins []string
	// APIDashboard serves the built-in dashboard at "/".
	APIDashboard bool
	// APIPProf serves /debug/pprof/ behind the admin token. Leave it off
	// unless you are profiling: the profiles name the hosts being relayed.
	APIPProf bool

	// StatsFile persists counters and history across restarts. Empty
	// disables persistence.
	StatsFile string
	// StatsHistoryHours is how many hours of minute-resolution history are
	// kept (default 24, capped at 24*30).
	StatsHistoryHours int
}

// Engine runs DNS, DoT, DoH, SOCKS5 and HTTP proxy, with SPP as the upstream.
type Engine struct {
	cfg          EngineConfig
	router       *router.Router
	dnsServer    *appdns.Server
	socks5Server *proxy.Socks5Server
	httpServer   *proxy.HTTPServer
	sppManager   *sppclient.Manager
	upstream     proxy.UpstreamProvider
	collector    *stats.Collector
	apiServer    *api.Server
	mu           sync.Mutex
	running      bool
	// routingMode outlives the router: the router is rebuilt on every Start,
	// so the policy has to be remembered here and re-applied to the new one.
	routingMode atomic.Int32
}

// NewEngine builds an engine and fills defaults.
func NewEngine(cfg EngineConfig) *Engine {
	if cfg.LocalSocks5 == "" {
		cfg.LocalSocks5 = "127.0.0.1:10808"
	}
	if cfg.DNSListen == "" {
		cfg.DNSListen = "127.0.0.1:53"
	}
	if cfg.DirectDNS == "" {
		cfg.DirectDNS = "223.5.5.5:53"
	}
	if cfg.RemoteDoH == "" {
		cfg.RemoteDoH = "https://223.5.5.5/dns-query"
	}
	if cfg.SPPProto == "" {
		cfg.SPPProto = "tcp"
	}
	return &Engine{cfg: cfg}
}

// Start brings up SPP, DNS/DoH/DoT, and the inbound proxies.
func (e *Engine) Start() error {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.running {
		return nil
	}

	var chinaFiles, gfwFiles []string
	if e.cfg.ChinaDomainsFile != "" {
		chinaFiles = append(chinaFiles, e.cfg.ChinaDomainsFile)
	}
	if e.cfg.GFWDomainsFile != "" {
		gfwFiles = append(gfwFiles, e.cfg.GFWDomainsFile)
	}

	e.router = router.NewRouterWithOptions(router.Options{
		DirectDomains:    e.cfg.DirectDomains,
		DirectCIDRs:      e.cfg.DirectCIDRs,
		GeoIPFile:        e.cfg.GeoIPFile,
		ChinaDomainFiles: chinaFiles,
		GFWDomainFiles:   gfwFiles,
		SkipCountry:      e.cfg.SkipCountry,
	})
	// The router is fresh on every start; carry the policy over.
	e.router.SetMode(router.Mode(e.routingMode.Load()))

	// A SOCKS5 upstream (spp_proto: "socks5") bypasses the SPP manager
	// entirely: proxied traffic is forwarded to a plain RFC 1928 SOCKS5
	// server (TCP CONNECT + UDP ASSOCIATE).
	useSocks5Upstream := strings.EqualFold(strings.TrimSpace(e.cfg.SPPProto), "socks5")
	if useSocks5Upstream && strings.TrimSpace(e.cfg.SPPServer) == "" {
		e.cleanupServices()
		return fmt.Errorf("socks5 upstream requires spp_server")
	}

	nodes := e.cfg.SPPNodes
	if !useSocks5Upstream {
		if len(nodes) == 0 && e.cfg.SPPServer != "" {
			nodes = []*sppclient.Node{
				{
					Name:          "default_node",
					Server:        e.cfg.SPPServer,
					ServerProto:   e.cfg.SPPProto,
					Key:           e.cfg.SPPKey,
					Encrypt:       e.cfg.SPPEncrypt,
					Compress:      e.cfg.SPPCompress,
					RdnsDomain:    e.cfg.SPPRdnsDomain,
					RdnsUpstream:  e.cfg.SPPRdnsUpstream,
					RdnsPsk:       e.cfg.SPPRdnsPsk,
					RdnsQueryType: e.cfg.SPPRdnsQueryType,
				},
			}
		}
		if len(nodes) == 0 {
			e.cleanupServices()
			return fmt.Errorf("no SPP servers or nodes specified")
		}
	}

	// Statistics precede every service so DNS and the proxies can record
	// from the first query and the first connection.
	e.collector = stats.New(stats.Config{
		HistoryMinutes: historyMinutes(e.cfg.StatsHistoryHours),
		File:           e.cfg.StatsFile,
		SaveInterval:   stats.DefaultSaveInterval,
	})

	var upstream proxy.UpstreamProvider
	if useSocks5Upstream {
		upstream = proxy.NewStaticUpstream(strings.TrimSpace(e.cfg.SPPServer), e.cfg.SPPUsername, e.cfg.SPPPassword)
		loggo.Info("[Engine] Using SOCKS5 upstream %s", e.cfg.SPPServer)
	} else {
		loggo.Info("[Engine] Initializing SPP manager with %d nodes...", len(nodes))
		mgr, err := sppclient.NewManager(nodes, e.cfg.LocalSocks5)
		if err != nil {
			e.cleanupServices()
			return fmt.Errorf("failed to init SPP manager: %w", err)
		}
		e.sppManager = mgr
		upstream = mgr
	}
	e.upstream = upstream

	loggo.Info("[Engine] Starting DNS (UDP: %s, DoH: %s, DoT: %s)...",
		e.cfg.DNSListen, e.cfg.DoHListen, e.cfg.DoTListen)
	dnsSrv, err := appdns.NewServer(appdns.Config{
		ListenAddr:    e.cfg.DNSListen,
		DoHListenAddr: e.cfg.DoHListen,
		DoTListenAddr: e.cfg.DoTListen,
		TLSCertFile:   e.cfg.TLSCertFile,
		TLSKeyFile:    e.cfg.TLSKeyFile,
		DoHURL:        e.cfg.RemoteDoH,
		DirectDNS:     e.cfg.DirectDNS,
		Socks5Addr:    e.upstream.Socks5Addr(),
		Router:        e.router,
		EnableIPv6:    e.cfg.EnableIPv6,
		Stats:         e.collector,
	})
	if err != nil {
		e.cleanupServices()
		return fmt.Errorf("failed to init DNS server: %w", err)
	}
	// SPP node hostnames must resolve and connect directly, never via SPP.
	for _, n := range nodes {
		host := sppHost(n.Server)
		if host != "" && net.ParseIP(host) == nil {
			e.router.AddDirectDomain(host)
		}
	}
	if err := dnsSrv.Start(); err != nil {
		// Start may have bound some listeners (UDP/TCP/DoH) before failing;
		// release them along with the SPP manager and router instead of
		// leaking sockets and the GeoIP mapping.
		_ = dnsSrv.Stop()
		e.cleanupServices()
		if strings.Contains(err.Error(), "address already in use") {
			return fmt.Errorf("DNS port already in use: %w", err)
		}
		return fmt.Errorf("failed to run DNS server: %w", err)
	}
	e.dnsServer = dnsSrv

	if e.cfg.Socks5Listen != "" {
		loggo.Info("[Engine] Starting SOCKS5 on %s...", e.cfg.Socks5Listen)
		s5 := proxy.NewSocks5Server(proxy.Socks5Config{
			ListenAddr: e.cfg.Socks5Listen,
			Username:   e.cfg.ProxyUsername,
			Password:   e.cfg.ProxyPassword,
			Router:     e.router,
			DNS:        e.dnsServer,
			Upstream:   e.upstream,
			Stats:      e.collector,
			ActiveNode:      e.activeNodeName,
		ProcessResolver: e.cfg.ProcessResolver,
			EnableIPv6: e.cfg.EnableIPv6,
		})
		if err := s5.Start(); err != nil {
			e.cleanupServices()
			return fmt.Errorf("start SOCKS5: %w", err)
		}
		e.socks5Server = s5
	}

	if e.cfg.HTTPListen != "" {
		loggo.Info("[Engine] Starting HTTP proxy on %s...", e.cfg.HTTPListen)
		hSrv := proxy.NewHTTPServer(proxy.HTTPConfig{
			ListenAddr: e.cfg.HTTPListen,
			Username:   e.cfg.ProxyUsername,
			Password:   e.cfg.ProxyPassword,
			Router:     e.router,
			DNS:        e.dnsServer,
			Upstream:   e.upstream,
			Stats:      e.collector,
			ActiveNode: e.activeNodeName,
			EnableIPv6:  e.cfg.EnableIPv6,
			ProcessResolver: e.cfg.ProcessResolver,
		})
		if err := hSrv.Start(); err != nil {
			e.cleanupServices()
			return fmt.Errorf("start HTTP proxy: %w", err)
		}
		e.httpServer = hSrv
	}

	if e.cfg.APIListen != "" {
		apiSrv, err := api.New(api.Config{
			ListenAddr:     e.cfg.APIListen,
			Token:          e.cfg.APIToken,
			ReadonlyToken:  e.cfg.APIReadonlyToken,
			AllowedCIDRs:   e.cfg.APIAllowedCIDRs,
			ClientCIDRs:    e.cfg.APIClientCIDRs,
			TrustedProxies: e.cfg.APITrustedProxies,
			AllowedOrigins: e.cfg.APIOrigins,
			Dashboard:      e.cfg.APIDashboard,
			PProf:          e.cfg.APIPProf,
		}, api.Deps{
			Stats:   e.collector,
			Info:    e,
			Version: version.String(),
		})
		if err != nil {
			e.cleanupServices()
			return fmt.Errorf("init statistics API: %w", err)
		}
		if err := apiSrv.Start(); err != nil {
			_ = apiSrv.Stop()
			e.cleanupServices()
			return fmt.Errorf("start statistics API: %w", err)
		}
		e.apiServer = apiSrv
		// The token is the only credential to the API; print it so an
		// operator who did not set one can still use it.
		loggo.Info("[Engine] Statistics API on http://%s  token=%s", apiSrv.Addr(), apiSrv.Token())
	}

	e.running = true
	loggo.Info("[Engine] YellowSocks is up")
	return nil
}

// activeNodeName reports the SPP node currently used for proxy traffic.
// NodeStatuses exposes the live per-node probe state (TCP liveness plus
// the real-request availability the nodes page displays). Nil when the
// engine has no node pool (single socks5 upstream or not started).
func (e *Engine) NodeStatuses() []sppclient.NodeStatus {
	if e.sppManager == nil {
		return nil
	}
	return e.sppManager.NodeStatuses()
}

func (e *Engine) activeNodeName() string {
	if e.sppManager == nil {
		return ""
	}
	return e.sppManager.ActiveNodeName()
}

// historyMinutes converts the configured hours into history buckets.
func historyMinutes(hours int) int {
	if hours <= 0 {
		return stats.DefaultHistoryMinutes
	}
	if hours > 24*30 {
		hours = 24 * 30
	}
	return hours * 60
}

// APIInfo implements api.InfoProvider: it reports the engine state the
// statistics collector cannot observe.
func (e *Engine) APIInfo() api.SystemInfo {
	e.mu.Lock()
	defer e.mu.Unlock()

	info := api.SystemInfo{
		Version: version.String(),
		Running: e.running,
		IPv6:    e.cfg.EnableIPv6,
		Listeners: api.Listeners{
			DNS:    e.cfg.DNSListen,
			DoH:    e.cfg.DoHListen,
			DoT:    e.cfg.DoTListen,
			Socks5: e.cfg.Socks5Listen,
			HTTP:   e.cfg.HTTPListen,
			API:    e.cfg.APIListen,
		},
		Nodes: []api.NodeInfo{},
	}
	if e.router != nil {
		r := e.router.Info()
		info.Router = api.RouterInfo{
			DirectDomains: r.DirectDomains,
			ProxyDomains:  r.ProxyDomains,
			DirectCIDRs:   r.DirectCIDRs,
			GeoIP:         r.GeoIP,
			SkipCountry:   r.SkipCountry,
		}
	}
	if e.sppManager != nil {
		for _, n := range e.sppManager.NodeStatuses() {
			info.Nodes = append(info.Nodes, api.NodeInfo{
				Name:        n.Name,
				Server:      n.Server,
				Proto:       n.Proto,
				Priority:    n.Priority,
				Bandwidth:   n.Bandwidth,
				RTTMs:       n.RTTMs,
				Alive:       n.Alive,
				Active:      n.Active,
				ActiveConns: n.ActiveConns,
			})
		}
	} else if su, ok := e.upstream.(*proxy.StaticUpstream); ok {
		info.Nodes = append(info.Nodes, api.NodeInfo{
			Name:   "socks5",
			Server: su.Addr(),
			Proto:  "socks5",
			Alive:  true,
			Active: true,
		})
	}
	return info
}

// Stats returns the collector feeding the statistics API.
func (e *Engine) Stats() *stats.Collector {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.collector
}

// SetRoutingMode switches between rule-based, global-proxy and direct routing.
// It works on a running engine (the router's mode is an atomic) and is
// remembered for the next Start, which rebuilds the router from scratch.
func (e *Engine) SetRoutingMode(m router.Mode) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.routingMode.Store(int32(m))
	if e.router != nil {
		e.router.SetMode(m)
	}
}

// RoutingMode reports the current policy (Rule when the engine is stopped and
// nothing has been chosen yet).
func (e *Engine) RoutingMode() router.Mode {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.router != nil {
		return e.router.GetMode()
	}
	return router.Mode(e.routingMode.Load())
}

// DNS returns the engine's DNS server, or nil before Start completes. TUN
// mode uses it to flip in-process :53 hijack and fake-ip at runtime without
// restarting the engine.
func (e *Engine) DNS() *appdns.Server {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.dnsServer
}

func sppHost(server string) string {
	host, _, err := net.SplitHostPort(server)
	if err != nil || host == "" {
		host = server
	}
	return strings.ToLower(strings.Trim(host, "."))
}

// cleanupServices releases every resource Start acquired, including the
// router's GeoIP mapping. It is used both on normal shutdown and on failed
// startup, so any partially built engine leaves nothing behind.
func (e *Engine) cleanupServices() {
	if e.apiServer != nil {
		_ = e.apiServer.Stop()
		e.apiServer = nil
	}
	if e.socks5Server != nil {
		_ = e.socks5Server.Stop()
		e.socks5Server = nil
	}
	if e.httpServer != nil {
		_ = e.httpServer.Stop()
		e.httpServer = nil
	}
	if e.dnsServer != nil {
		_ = e.dnsServer.Stop()
		e.dnsServer = nil
	}
	if e.sppManager != nil {
		e.sppManager.Close()
		e.sppManager = nil
	}
	e.upstream = nil
	if e.router != nil {
		e.router.Close()
		e.router = nil
	}
	if e.collector != nil {
		e.collector.Close()
		e.collector = nil
	}
}

// Stop shuts the engine down. It is safe to call after a failed Start: all
// resources acquired up to the failure have already been released, and the
// call is a no-op.
func (e *Engine) Stop() error {
	e.mu.Lock()
	defer e.mu.Unlock()

	if !e.running {
		// A failed Start cleans up after itself; nothing remains to stop.
		return nil
	}
	e.running = false

	loggo.Info("[Engine] Shutting down...")
	e.cleanupServices()
	loggo.Info("[Engine] Stopped")
	return nil
}
