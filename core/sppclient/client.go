package sppclient

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/esrrhs/gohome/loggo"
	"github.com/esrrhs/spp/proxy"
)

// Config is an SPP client configuration
type Config struct {
	ServerProto   string // main channel protocol: tcp, udp, kcp, quic, rudp, rdns, ...
	Server        string // remote SPP server address: ip:port
	Key           string // connection key
	Encrypt       string // encryption key
	Compress      int    // compression threshold (0 means no compression)
	LocalSocks5   string // local SOCKS5 listen address, e.g. 127.0.0.1:10808
	Name          string
	KcpFecData    int    // KCP forward-error-correction data shards (optional)
	KcpFecParity  int    // KCP forward-error-correction parity shards (optional)
	RdnsDomain    string // RDNS tunnel base domain (e.g. tunnel.example.com)
	RdnsUpstream  string // RDNS upstream DNS server
	RdnsPsk       string // RDNS underlying AES-GCM payload encryption key
	RdnsQueryType string // RDNS DNS query type (TXT or NULL)
}

// Client wraps the spp proxy.Client.
type Client struct {
	sppProxy *proxy.Client
	mu       sync.Mutex
	closed   bool
}

// NewClient starts SPP in socks5_client mode
func NewClient(cfg *Config) (*Client, error) {
	if cfg.Server == "" {
		return nil, fmt.Errorf("spp server address cannot be empty")
	}
	if cfg.ServerProto == "" {
		cfg.ServerProto = "tcp"
	}
	if cfg.LocalSocks5 == "" {
		// dynamic allocation or the default port
		cfg.LocalSocks5 = "127.0.0.1:10808"
	}
	if cfg.Name == "" {
		cfg.Name = "yellowsocks_spp"
	}

	proxyCfg := proxy.DefaultConfig()
	proxyCfg.ConnBuffer = 32
	proxyCfg.MainBuffer = 128
	proxyCfg.MainWriteChannelTimeoutMs = 0 // 0: drop the write timeout entirely; only real errors disconnect
	proxyCfg.ConnTimeout = 0               // 0: drop the idle timeout entirely; never disconnect on inactivity
	proxyCfg.Key = cfg.Key
	// Both "default" and an empty value mean encryption off, matching an empty
	// spp -encrypt. spp rejects weak keys such as default/password, so they
	// cannot be passed through as-is.
	enc := strings.TrimSpace(cfg.Encrypt)
	if strings.EqualFold(enc, "default") {
		enc = ""
	}
	proxyCfg.Encrypt = enc
	proxyCfg.Compress = cfg.Compress
	if cfg.KcpFecData > 0 {
		proxyCfg.KcpFecDataShards = cfg.KcpFecData
	}
	if cfg.KcpFecParity > 0 {
		proxyCfg.KcpFecParityShards = cfg.KcpFecParity
	}
	if cfg.RdnsDomain != "" {
		proxyCfg.RdnsDomain = cfg.RdnsDomain
	}
	if cfg.RdnsUpstream != "" {
		proxyCfg.RdnsUpstream = cfg.RdnsUpstream
	}
	if cfg.RdnsPsk != "" {
		proxyCfg.RdnsPsk = cfg.RdnsPsk
	}
	if cfg.RdnsQueryType != "" {
		proxyCfg.RdnsQueryType = cfg.RdnsQueryType
	}

	// Build the NewClient arguments
	// starting socks5_client mode:
	// clienttypestr: SOCKS5
	// proxyproto: []string{"tcp"}
	// fromaddr: []string{cfg.LocalSocks5}
	// toaddr: []string{""} (socks5 needs no fixed peer)
	fromAddrs := []string{cfg.LocalSocks5}
	proxyProtos := []string{"tcp"}
	toAddrs := []string{""}

	loggo.Info("[SPP] Starting SPP Client connecting to %s via %s, local socks5: %s", cfg.Server, cfg.ServerProto, cfg.LocalSocks5)

	c, err := proxy.NewClient(
		proxyCfg,
		strings.ToLower(cfg.ServerProto),
		cfg.Server,
		cfg.Name,
		"SOCKS5",
		proxyProtos,
		fromAddrs,
		toAddrs,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to init SPP client: %w", err)
	}

	return &Client{sppProxy: c}, nil
}

// HasRecentTraffic reports whether the underlying SPP client session is
// established and has recent bidirectional frame activity within window.
func (c *Client) HasRecentTraffic(window time.Duration) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	p := c.sppProxy
	closed := c.closed
	c.mu.Unlock()
	if closed || p == nil {
		return false
	}
	return p.HasRecentTraffic(window)
}

// Close shuts the client down
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	if c.sppProxy != nil {
		c.sppProxy.Close()
	}
	return nil
}
