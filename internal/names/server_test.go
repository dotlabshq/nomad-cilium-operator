package names

import (
	"context"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dotlabshq/nomad-cilium-operator/internal/dnsmsg"
)

// upstream is a real DNS server on loopback (UDP and TCP) that answers
// every question with 192.0.2.1, or with nothing when mute.
func upstream(t *testing.T, mute bool) netip.AddrPort {
	t.Helper()
	h := handlerFunc(func(_ context.Context, _ netip.Addr, msg []byte, _ bool) []byte {
		if mute {
			return nil
		}
		q, err := dnsmsg.Parse(msg)
		if err != nil {
			return nil
		}
		return dnsmsg.Reply(q, msg, dnsmsg.RcodeSuccess, false, []netip.Addr{netip.MustParseAddr("192.0.2.1")}, 60, 0)
	})
	srv := bindSame(t, h, NewMetrics(newEnv(t, nil).reg))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go srv.Serve(ctx)
	return srv.Addr()
}

type handlerFunc func(context.Context, netip.Addr, []byte, bool) []byte

func (f handlerFunc) Handle(ctx context.Context, src netip.Addr, msg []byte, tcp bool) []byte {
	return f(ctx, src, msg, tcp)
}

var testLimits = Limits{MaxInFlight: 2048, MaxTCP: 256, AskerInFlight: 64, AskerTCP: 8}

// listenSame binds UDP and TCP on one free loopback port.
func listenSame(t *testing.T, e *env) *Server { return bindSame(t, e.res, e.m) }

func bindSame(t *testing.T, h Handler, m *Metrics) *Server {
	t.Helper()
	for i := 0; i < 20; i++ {
		l, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := l.LocalAddr().(*net.UDPAddr).AddrPort()
		l.Close()
		if srv, err := Listen(addr, testLimits, h, m, quiet); err == nil {
			return srv
		}
	}
	t.Fatal("no free port")
	return nil
}

func TestServerEndToEnd(t *testing.T) {
	up := upstream(t, false)
	e := newEnv(t, map[string]string{"NCO_NAMES_UPSTREAM": up.String()})
	e.res.exchange = exchange // the real one
	e.scene()
	// In this test the asker is loopback: an allocation of acme/prod there.
	e.nomad.put(aid(60), "apps", "acme-local", "127.0.0.1", meta("acme", "prod", "local"), nil)
	e.agent.add(200, aid(60), "127.0.0.1", "nomad:x=y")
	e.syncer.Sync(context.Background())

	srv := listenSame(t, e)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go srv.Serve(ctx)
	target := srv.Addr()

	ask := func(name string, tcp bool) []byte {
		t.Helper()
		msg, _ := dnsmsg.NewQuery(77, name, dnsmsg.TypeA)
		qctx, qcancel := context.WithTimeout(ctx, 2*time.Second)
		defer qcancel()
		resp, err := exchange(qctx, target, msg, tcp)
		if err != nil {
			t.Fatalf("%s (tcp=%v): %v", name, tcp, err)
		}
		return resp
	}
	for _, tcp := range []bool{false, true} {
		if got := strings.Join(ips(t, ask("org", tcp)), ","); got != "10.250.2.2,10.250.3.3" {
			t.Errorf("internal (tcp=%v): %q", tcp, got)
		}
		if got := strings.Join(ips(t, ask("api.stripe.com", tcp)), ","); got != "192.0.2.1" {
			t.Errorf("forwarded (tcp=%v): %q", tcp, got)
		}
		if got := rc(ask("billing", tcp)); got != "nxdomain" {
			t.Errorf("unknown (tcp=%v): %s", tcp, got)
		}
	}

	// The probe sees a healthy listener.
	r := Probe(ctx, target, "_nco-probe", ".", time.Second)
	if !r.Healthy() || !r.Alive() {
		t.Errorf("probe: %s (%v)", r, r.Err)
	}
}

func TestProbeSeesAMuteUpstreamAsAlive(t *testing.T) {
	up := upstream(t, true)
	e := newEnv(t, map[string]string{"NCO_NAMES_UPSTREAM": up.String(), "NCO_NAMES_UPSTREAM_TIMEOUT": "100ms"})
	e.res.exchange = exchange
	e.syncer.Sync(context.Background())
	srv := listenSame(t, e)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go srv.Serve(ctx)

	// The listener answers SERVFAIL for the public name: it is alive, so no
	// restart, but not healthy.
	r := Probe(ctx, srv.Addr(), "_nco-probe", "example.com", time.Second)
	if !r.Alive() || r.Healthy() || r.Public != dnsmsg.RcodeServFail {
		t.Errorf("probe: %s (%v)", r, r.Err)
	}
}

func TestProbeSeesADeadListener(t *testing.T) {
	l, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.LocalAddr().(*net.UDPAddr).AddrPort()
	defer l.Close() // bound but never read: a hung listener
	r := Probe(context.Background(), addr, "_nco-probe", ".", 200*time.Millisecond)
	if r.Alive() {
		t.Errorf("a hung listener looks alive: %s", r)
	}
}

func TestWatchdogNotifiesOnlyWhileAlive(t *testing.T) {
	e := newEnv(t, nil)
	e.syncer.Sync(context.Background())
	e.res.exchange = func(context.Context, netip.AddrPort, []byte, bool) ([]byte, error) {
		return nil, context.DeadlineExceeded
	}
	srv := listenSame(t, e)
	ctx, cancel := context.WithCancel(context.Background())
	go srv.Serve(ctx)

	notes := make(chan string, 16)
	w := &Watchdog{Target: srv.Addr(), ProbeName: "_nco-probe", Timeout: 500 * time.Millisecond, Interval: 50 * time.Millisecond,
		M: e.m, Log: quiet, Notify: func(s string) error { notes <- s; return nil }}
	wctx, wcancel := context.WithCancel(context.Background())
	defer wcancel()
	go w.Run(wctx)
	select {
	case n := <-notes:
		if n != "WATCHDOG=1" {
			t.Errorf("notified %q", n)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no watchdog ping while the listener answers")
	}

	cancel() // the listener stops
	time.Sleep(200 * time.Millisecond)
	for len(notes) > 0 {
		<-notes
	}
	select {
	case n := <-notes:
		t.Errorf("pinged %q with the listener down", n)
	case <-time.After(1500 * time.Millisecond):
	}
}

// S2: one asker cannot take every slot.
func TestPerAskerLimits(t *testing.T) {
	e := newEnv(t, nil)
	s := &Server{m: e.m, log: quiet, limits: Limits{MaxInFlight: 10, MaxTCP: 4, AskerInFlight: 3, AskerTCP: 2}, askers: map[netip.Addr]*askerLoad{}}
	a, b := netip.MustParseAddr("10.250.1.1"), netip.MustParseAddr("10.250.1.5")
	for i := 0; i < 3; i++ {
		if !s.admit(a, false) {
			t.Fatalf("question %d of a refused", i)
		}
	}
	if s.admit(a, false) {
		t.Error("a fourth question of a admitted")
	}
	if !s.admit(b, false) {
		t.Error("b is refused because of a")
	}
	s.release(a, false)
	if !s.admit(a, false) {
		t.Error("a is still refused after a slot was released")
	}
	if !s.admit(a, true) || !s.admit(a, true) || s.admit(a, true) {
		t.Error("TCP connections of a are not limited to 2")
	}
	if !s.admit(b, true) || !s.admit(b, true) || s.admit(netip.MustParseAddr("10.250.1.9"), true) {
		t.Error("the node-wide TCP limit (4) does not hold")
	}
	var buf strings.Builder
	e.reg.Write(&buf)
	for _, want := range []string{
		`nomad_cilium_operator_names_dropped_total{reason="asker_limit"} 2`,
		`nomad_cilium_operator_names_dropped_total{reason="overload"} 1`,
		`nomad_cilium_operator_names_asker_dropped_total{asker="10.250.1.1"} 2`,
	} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("metrics lack %s", want)
		}
	}
	// Idle askers are forgotten (unless logged recently).
	s.release(b, false)
	s.release(b, true)
	s.release(b, true)
	if _, ok := s.askers[b]; ok {
		t.Error("an idle asker is kept")
	}
}

// S2 over a real socket: a flood of slow questions from one asker is cut at
// its limit; the questions within the limit are answered.
func TestAskerFloodIsDropped(t *testing.T) {
	e := newEnv(t, nil)
	release := make(chan struct{})
	var handled sync.WaitGroup
	h := handlerFunc(func(ctx context.Context, _ netip.Addr, msg []byte, _ bool) []byte {
		handled.Add(1)
		defer handled.Done()
		<-release // a name whose servers never answer
		q, _ := dnsmsg.Parse(msg)
		return dnsmsg.Reply(q, msg, dnsmsg.RcodeServFail, false, nil, 0, 512)
	})
	srv := bindSame(t, h, e.m)
	srv.limits = Limits{MaxInFlight: 100, MaxTCP: 10, AskerInFlight: 4, AskerTCP: 2}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go srv.Serve(ctx)

	c, err := net.Dial("udp", srv.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for i := 0; i < 20; i++ {
		msg, _ := dnsmsg.NewQuery(uint16(i), "slow.example", dnsmsg.TypeA)
		c.Write(msg)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		var buf strings.Builder
		e.reg.Write(&buf)
		if strings.Contains(buf.String(), `names_asker_dropped_total{asker="127.0.0.1"} 16`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("drops not counted:\n%s", buf.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	close(release)
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	answered := 0
	buf := make([]byte, 512)
	for {
		if _, err := c.Read(buf); err != nil {
			break
		}
		answered++
		c.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	}
	if answered != 4 {
		t.Errorf("%d answered, want the 4 within the limit", answered)
	}
}
