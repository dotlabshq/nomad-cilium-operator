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

// Limits of the listener. Questions beyond them are dropped and counted:
// clients retry, and a flood cannot exhaust the node.
const (
	maxInFlight  = 2048 // questions being answered at once
	maxTCPConns  = 256
	tcpIdle      = 10 * time.Second
	questionTime = 10 * time.Second // upper bound for one answer
)

// Handler answers one question; nil means no answer.
type Handler interface {
	Handle(ctx context.Context, src netip.Addr, msg []byte, tcp bool) []byte
}

// Server is the DNS listener, UDP and TCP on one address.
type Server struct {
	h   Handler
	m   *Metrics
	log *slog.Logger

	udp *net.UDPConn
	tcp *net.TCPListener
	sem chan struct{}
}

// Listen binds the UDP and TCP sockets. Both must succeed.
func Listen(addr netip.AddrPort, h Handler, m *Metrics, log *slog.Logger) (*Server, error) {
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
	return &Server{h: h, m: m, log: log, udp: u, tcp: t, sem: make(chan struct{}, maxInFlight)}, nil
}

// Addr returns the bound UDP address (the TCP one has the same port when
// the given port was not 0).
func (s *Server) Addr() netip.AddrPort { return s.udp.LocalAddr().(*net.UDPAddr).AddrPort() }

// TCPAddr returns the bound TCP address.
func (s *Server) TCPAddr() netip.AddrPort { return s.tcp.Addr().(*net.TCPAddr).AddrPort() }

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
		n, src, err := s.udp.ReadFromUDPAddrPort(buf)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			s.m.errors.Inc("kind", "listener")
			s.log.Warn("names: udp read failed", "error", err)
			time.Sleep(10 * time.Millisecond)
			continue
		}
		select {
		case s.sem <- struct{}{}:
		default:
			s.m.dropped.Inc("reason", "overload")
			continue
		}
		msg := append([]byte(nil), buf[:n]...)
		go func() {
			defer func() { <-s.sem }()
			qctx, cancel := context.WithTimeout(ctx, questionTime)
			defer cancel()
			if resp := s.h.Handle(qctx, src.Addr().Unmap(), msg, false); resp != nil {
				if _, err := s.udp.WriteToUDPAddrPort(resp, src); err != nil && ctx.Err() == nil {
					s.m.errors.Inc("kind", "listener")
				}
			}
		}()
	}
}

func (s *Server) serveTCP(ctx context.Context) {
	conns := make(chan struct{}, maxTCPConns)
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
		select {
		case conns <- struct{}{}:
		default:
			s.m.dropped.Inc("reason", "overload")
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
				<-conns
			}()
			s.serveConn(ctx, c)
		}()
	}
}

// serveConn answers the questions of one TCP connection in order.
func (s *Server) serveConn(ctx context.Context, c *net.TCPConn) {
	src := c.RemoteAddr().(*net.TCPAddr).AddrPort().Addr().Unmap()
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
		select {
		case s.sem <- struct{}{}:
		default:
			s.m.dropped.Inc("reason", "overload")
			return
		}
		qctx, cancel := context.WithTimeout(ctx, questionTime)
		resp := s.h.Handle(qctx, src, msg, true)
		cancel()
		<-s.sem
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
