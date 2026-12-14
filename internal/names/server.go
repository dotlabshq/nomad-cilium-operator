package names

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"time"
)

const (
	tcpIdle      = 10 * time.Second
	questionTime = 10 * time.Second // upper bound for one answer
	// How often a dropping asker is logged, at most.
	limitLogEvery = time.Minute
)

// Limits bound the work the listener takes on. A question beyond them is
// dropped and counted; clients retry. The per-asker limits keep one
// endpoint (flooding, or asking for names whose servers never answer) from
// taking the node's DNS away from every other asker.
type Limits struct {
	MaxInFlight   int // questions being answered at once, all askers
	MaxTCP        int // open TCP connections, all askers
	AskerInFlight int // questions being answered at once, per source address
	AskerTCP      int // open TCP connections, per source address
}

// Handler answers one question; nil means no answer.
type Handler interface {
	Handle(ctx context.Context, src netip.Addr, msg []byte, tcp bool) []byte
}

// Server is the DNS listener, UDP and TCP on one address.
type Server struct {
	h      Handler
	m      *Metrics
	log    *slog.Logger
	limits Limits

	udp *net.UDPConn
	tcp *net.TCPListener

	mu       sync.Mutex
	inFlight int
	tcpConns int
	askers   map[netip.Addr]*askerLoad
}

type askerLoad struct {
	inFlight, tcp int
	logged        time.Time
}

// Listen binds the UDP and TCP sockets. Both must succeed.
func Listen(addr netip.AddrPort, limits Limits, h Handler, m *Metrics, log *slog.Logger) (*Server, error) {
	u, err := net.ListenUDP("udp", net.UDPAddrFromAddrPort(addr))
	if err != nil {
		return nil, err
	}
	t, err := net.ListenTCP("tcp", net.TCPAddrFromAddrPort(addr))
	if err != nil {
		u.Close()
		return nil, err
	}
	_ = u.SetReadBuffer(4 << 20)
	return &Server{h: h, m: m, log: log, limits: limits, udp: u, tcp: t, askers: map[netip.Addr]*askerLoad{}}, nil
}

// Addr returns the bound UDP address.
func (s *Server) Addr() netip.AddrPort { return s.udp.LocalAddr().(*net.UDPAddr).AddrPort() }

// TCPAddr returns the bound TCP address.
func (s *Server) TCPAddr() netip.AddrPort { return s.tcp.Addr().(*net.TCPAddr).AddrPort() }

// admit takes a slot for one question (tcp=false) or one connection
// (tcp=true) of src, or refuses it and counts the drop.
func (s *Server) admit(src netip.Addr, conn bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.askers[src]
	if a == nil {
		a = &askerLoad{}
		s.askers[src] = a
	}
	var reason string
	switch {
	case conn && a.tcp >= s.limits.AskerTCP, !conn && a.inFlight >= s.limits.AskerInFlight:
		reason = "asker_limit"
	case conn && s.tcpConns >= s.limits.MaxTCP, !conn && s.inFlight >= s.limits.MaxInFlight:
		reason = "overload"
	}
	if reason != "" {
		s.m.dropped.Inc("reason", reason)
		if reason == "asker_limit" {
			s.m.askerDropped.Inc("asker", src.String())
			if time.Since(a.logged) > limitLogEvery {
				a.logged = time.Now()
				s.log.Warn("names: an asker is over its limit; its questions are dropped",
					"asker", src.String(), "in_flight", a.inFlight, "tcp_connections", a.tcp)
			}
		}
		s.forget(src, a)
		return false
	}
	if conn {
		a.tcp++
		s.tcpConns++
	} else {
		a.inFlight++
		s.inFlight++
	}
	return true
}

func (s *Server) release(src netip.Addr, conn bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.askers[src]
	if a == nil {
		return
	}
	if conn {
		a.tcp--
		s.tcpConns--
	} else {
		a.inFlight--
		s.inFlight--
	}
	s.forget(src, a)
}

// forget drops an idle asker's entry, unless it was logged recently (so the
// log stays rate-limited). Call with s.mu held.
func (s *Server) forget(src netip.Addr, a *askerLoad) {
	if a.inFlight == 0 && a.tcp == 0 && time.Since(a.logged) > limitLogEvery {
		delete(s.askers, src)
	}
}

// Serve answers until ctx is cancelled, then closes the sockets.
func (s *Server) Serve(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); s.serveUDP(ctx) }()
	go func() { defer wg.Done(); s.serveTCP(ctx) }()
	<-ctx.Done()
	s.udp.Close()
	s.tcp.Close()
	wg.Wait()
}

func (s *Server) serveUDP(ctx context.Context) {
	buf := make([]byte, 65535)
	for {
		n, from, err := s.udp.ReadFromUDPAddrPort(buf)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			s.m.errors.Inc("kind", "listener")
			s.log.Warn("names: udp read failed", "error", err)
			time.Sleep(10 * time.Millisecond)
			continue
		}
		src := from.Addr().Unmap()
		if !s.admit(src, false) {
			continue
		}
		msg := append([]byte(nil), buf[:n]...)
		go func() {
			defer s.release(src, false)
			qctx, cancel := context.WithTimeout(ctx, questionTime)
			defer cancel()
			if resp := s.h.Handle(qctx, src, msg, false); resp != nil {
				if _, err := s.udp.WriteToUDPAddrPort(resp, from); err != nil && ctx.Err() == nil {
					s.m.errors.Inc("kind", "listener")
				}
			}
		}()
	}
}

func (s *Server) serveTCP(ctx context.Context) {
	var mu sync.Mutex
	open := map[net.Conn]bool{}
	defer func() {
		mu.Lock()
		for c := range open {
			c.Close()
		}
		mu.Unlock()
	}()
	for {
		c, err := s.tcp.AcceptTCP()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			s.m.errors.Inc("kind", "listener")
			time.Sleep(10 * time.Millisecond)
			continue
		}
		src := c.RemoteAddr().(*net.TCPAddr).AddrPort().Addr().Unmap()
		if !s.admit(src, true) {
			c.Close()
			continue
		}
		mu.Lock()
		open[c] = true
		mu.Unlock()
		go func() {
			defer func() {
				c.Close()
				mu.Lock()
				delete(open, c)
				mu.Unlock()
				s.release(src, true)
			}()
			s.serveConn(ctx, c, src)
		}()
	}
}

// serveConn answers the questions of one TCP connection in order.
func (s *Server) serveConn(ctx context.Context, c *net.TCPConn, src netip.Addr) {
	var l [2]byte
	for ctx.Err() == nil {
		c.SetReadDeadline(time.Now().Add(tcpIdle))
		if _, err := io.ReadFull(c, l[:]); err != nil {
			return
		}
		msg := make([]byte, binary.BigEndian.Uint16(l[:]))
		if _, err := io.ReadFull(c, msg); err != nil {
			return
		}
		if !s.admit(src, false) {
			return
		}
		qctx, cancel := context.WithTimeout(ctx, questionTime)
		resp := s.h.Handle(qctx, src, msg, true)
		cancel()
		s.release(src, false)
		if resp == nil {
			return
		}
		out := make([]byte, 2+len(resp))
		binary.BigEndian.PutUint16(out, uint16(len(resp)))
		copy(out[2:], resp)
		c.SetWriteDeadline(time.Now().Add(tcpIdle))
		if _, err := c.Write(out); err != nil {
			return
		}
	}
}
