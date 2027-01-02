package dns

import (
	"errors"
	"fmt"
	"net"
	"sync"

	"github.com/esrrhs/gohome/loggo"
	"github.com/miekg/dns"
)

// TUN DNS listener.
//
// While the TUN adapter is up the system resolver has to be answered by this
// engine, because only the engine knows which names go direct and which get a
// fake address. That used to happen by publishing a public resolver (223.5.5.5)
// on the adapter and hijacking the captured :53 datagram in the SOCKS5 UDP
// relay. The hijack only works when the whole packet pipeline (wintun capture →
// tun2socks UDP NAT → SOCKS5 UDP associate → this process) is healthy: when any
// hop stalls, every lookup on the machine fails ("no such host") while the
// adapter still swallows the traffic, which is exactly the machine-wide outage
// this listener removes.
//
// Binding a real socket on the adapter's own address (198.18.0.1:53) instead
// means the resolver query is delivered straight to this process by the IP
// stack: no capture, no UDP relay, no tun2socks. It answers or it does not, and
// if it does not the TUN watchdog rolls the adapter back instead of black-holing
// name resolution.

// tunListenerSet owns the extra UDP/TCP resolver bound to the TUN address.
type tunListenerSet struct {
	mu   sync.Mutex
	addr string
	pc   net.PacketConn
	ln   net.Listener
	udp  *dns.Server
	tcp  *dns.Server
}

// StartTUNListener binds an extra UDP+TCP DNS listener on addr, normally the
// TUN adapter's own address and port 53. Safe to call again with the same
// address (no-op) or a different one (the previous socket is replaced).
func (s *Server) StartTUNListener(addr string) error {
	if addr == "" {
		return errors.New("empty TUN DNS listen address")
	}
	t := &s.tunListeners
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.addr == addr && t.pc != nil {
		return nil
	}
	t.closeLocked()

	mux := dns.NewServeMux()
	mux.HandleFunc(".", s.handleDNSRequest)

	pc, err := net.ListenPacket("udp", addr)
	if err != nil {
		return fmt.Errorf("listen udp %s: %w", addr, err)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		_ = pc.Close()
		return fmt.Errorf("listen tcp %s: %w", addr, err)
	}
	udpSrv := &dns.Server{PacketConn: pc, Net: "udp", Handler: mux}
	tcpSrv := &dns.Server{Listener: ln, Net: "tcp", Handler: mux}
	t.addr, t.pc, t.ln, t.udp, t.tcp = addr, pc, ln, udpSrv, tcpSrv

	go func() {
		if serr := udpSrv.ActivateAndServe(); serr != nil {
			loggo.Info("[DNS] TUN UDP listener on %s stopped: %v", addr, serr)
		}
	}()
	go func() {
		if serr := tcpSrv.ActivateAndServe(); serr != nil {
			loggo.Info("[DNS] TUN TCP listener on %s stopped: %v", addr, serr)
		}
	}()
	loggo.Info("[DNS] TUN DNS listener on %s (UDP+TCP): the system resolver reaches this engine directly", addr)
	return nil
}

// StopTUNListener releases the TUN listener. Idempotent.
func (s *Server) StopTUNListener() {
	t := &s.tunListeners
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closeLocked()
}

// TUNListenerAddr reports the address the TUN listener is bound to ("" when it
// is not running).
func (s *Server) TUNListenerAddr() string {
	t := &s.tunListeners
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.addr
}

func (t *tunListenerSet) closeLocked() {
	if t.pc != nil {
		// Close the socket first: dns.Server.Shutdown ignores a PacketConn whose
		// server never reached the started state, which would leak the port.
		_ = t.pc.Close()
	}
	if t.ln != nil {
		_ = t.ln.Close()
	}
	if t.udp != nil {
		_ = t.udp.Shutdown()
	}
	if t.tcp != nil {
		_ = t.tcp.Shutdown()
	}
	if t.addr != "" {
		loggo.Info("[DNS] TUN DNS listener on %s stopped", t.addr)
	}
	// Clear field by field: resetting the whole struct would also reset the
	// mutex the caller is holding.
	t.addr, t.pc, t.ln, t.udp, t.tcp = "", nil, nil, nil, nil
}
