package names

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/dotlabshq/nomad-cilium-operator/internal/dnsmsg"
)

// ProbeTarget is where a probe on this node sends its questions: the
// listen address, or loopback when the listener binds every address.
func ProbeTarget(listen netip.AddrPort) netip.AddrPort {
	if listen.Addr().IsUnspecified() {
		if listen.Addr().Is6() {
			return netip.AddrPortFrom(netip.IPv6Loopback(), listen.Port())
		}
		return netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), listen.Port())
	}
	return listen
}

// ProbeResult is what one probe saw.
type ProbeResult struct {
	Internal    int // rcode of the probe name over UDP, -1 for no answer
	InternalTCP int // the same over TCP
	Public      int // rcode of the public question, -1 for no answer
	Err         error
}

// Alive reports whether the listener answered all three questions, whatever
// the answers were. A SERVFAIL for the public name only means the upstream
// is down; restarting the listener would not help.
func (p ProbeResult) Alive() bool { return p.Internal >= 0 && p.InternalTCP >= 0 && p.Public >= 0 }

// Healthy reports whether the answers were good too: the table is filled
// and the upstream resolves the public name.
func (p ProbeResult) Healthy() bool {
	return p.Internal == dnsmsg.RcodeSuccess && p.InternalTCP == dnsmsg.RcodeSuccess && p.Public == dnsmsg.RcodeSuccess
}

func (p ProbeResult) String() string {
	f := func(rc int) string {
		if rc < 0 {
			return "no answer"
		}
		return rcodeName(rc)
	}
	return fmt.Sprintf("internal udp: %s, internal tcp: %s, public: %s", f(p.Internal), f(p.InternalTCP), f(p.Public))
}

// Probe asks the listener at target for the probe name (UDP and TCP) and for
// a public name (UDP; "." asks for the root's name servers). Each question
// gets timeout. The questions are sent from the target's own address, so the
// listener sees the node as the asker.
func Probe(ctx context.Context, target netip.AddrPort, probeName, public string, timeout time.Duration) ProbeResult {
	r := ProbeResult{Internal: -1, InternalTCP: -1, Public: -1}
	var errs []error
	ask := func(name string, qtype uint16, tcp bool) int {
		qctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		rc, err := query(qctx, target, name, qtype, tcp)
		if err != nil {
			proto := "udp"
			if tcp {
				proto = "tcp"
			}
			errs = append(errs, fmt.Errorf("%s %s: %w", proto, name, err))
			return -1
		}
		return rc
	}
	qtype := dnsmsg.TypeA
	if public == "." {
		qtype = dnsmsg.TypeNS
	}
	r.Internal = ask(probeName+".", dnsmsg.TypeA, false)
	r.InternalTCP = ask(probeName+".", dnsmsg.TypeA, true)
	r.Public = ask(public, qtype, false)
	r.Err = errors.Join(errs...)
	return r
}

func query(ctx context.Context, target netip.AddrPort, name string, qtype uint16, tcp bool) (int, error) {
	id := uint16(rand.Uint32())
	msg, err := dnsmsg.NewQuery(id, name, qtype)
	if err != nil {
		return -1, err
	}
	deadline, _ := ctx.Deadline()
	local := netip.AddrPortFrom(target.Addr(), 0)
	if tcp {
		d := net.Dialer{LocalAddr: net.TCPAddrFromAddrPort(local)}
		c, err := d.DialContext(ctx, "tcp", target.String())
		if err != nil {
			return -1, err
		}
		defer c.Close()
		c.SetDeadline(deadline)
		out := binary.BigEndian.AppendUint16(nil, uint16(len(msg)))
		if _, err := c.Write(append(out, msg...)); err != nil {
			return -1, err
		}
		var l [2]byte
		if _, err := io.ReadFull(c, l[:]); err != nil {
			return -1, err
		}
		resp := make([]byte, binary.BigEndian.Uint16(l[:]))
		if _, err := io.ReadFull(c, resp); err != nil {
			return -1, err
		}
		if !dnsmsg.IsResponse(resp, id) {
			return -1, errMismatch
		}
		return dnsmsg.Rcode(resp), nil
	}
	d := net.Dialer{LocalAddr: net.UDPAddrFromAddrPort(local)}
	c, err := d.DialContext(ctx, "udp", target.String())
	if err != nil {
		return -1, err
	}
	defer c.Close()
	c.SetDeadline(deadline)
	if _, err := c.Write(msg); err != nil {
		return -1, err
	}
	buf := make([]byte, 65535)
	for {
		n, err := c.Read(buf)
		if err != nil {
			return -1, err
		}
		if dnsmsg.IsResponse(buf[:n], id) {
			return dnsmsg.Rcode(buf[:n]), nil
		}
	}
}

// Watchdog probes the listener from inside the process and tells systemd
// that the service is alive only while the probe passes. With WatchdogSec in
// the unit, systemd restarts the service when the listener stops answering
// or the whole process hangs.
type Watchdog struct {
	Target    netip.AddrPort
	ProbeName string
	Timeout   time.Duration // per question
	Interval  time.Duration
	M         *Metrics
	Log       *slog.Logger
	Notify    func(state string) error
}

// Run probes every Interval until ctx is cancelled.
func (w *Watchdog) Run(ctx context.Context) {
	t := time.NewTicker(w.Interval)
	defer t.Stop()
	failing := false
	for {
		r := Probe(ctx, w.Target, w.ProbeName, ".", w.Timeout)
		if ctx.Err() != nil {
			return
		}
		if r.Alive() {
			w.M.listenerUp.Set(1)
			w.M.probeLast.Set(float64(time.Now().Unix()))
			if err := w.Notify("WATCHDOG=1"); err != nil {
				w.Log.Warn("names: cannot notify systemd", "error", err)
			}
			if failing {
				w.Log.Info("names: the listener answers again", "probe", r.String())
			}
			failing = false
		} else {
			w.M.listenerUp.Set(0)
			w.M.probeFailures.Inc()
			if !failing {
				w.Log.Error("names: the listener does not answer its own probe; systemd's watchdog will restart the service",
					"probe", r.String(), "error", r.Err)
			}
			failing = true
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Notify sends a state to systemd ($NOTIFY_SOCKET). It does nothing when
// the service was not started by systemd with notify access.
func Notify(state string) error {
	sock := os.Getenv("NOTIFY_SOCKET")
	if sock == "" {
		return nil
	}
	name := sock
	if strings.HasPrefix(sock, "@") {
		name = "\x00" + sock[1:]
	}
	c, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: name, Net: "unixgram"})
	if err != nil {
		return err
	}
	defer c.Close()
	_, err = c.Write([]byte(state))
	return err
}

// WatchdogInterval returns how often systemd must hear from the service
// (a third of WatchdogSec), or 0 when the watchdog is off.
func WatchdogInterval() time.Duration {
	usec, err := strconv.ParseInt(os.Getenv("WATCHDOG_USEC"), 10, 64)
	if err != nil || usec <= 0 {
		return 0
	}
	if pid := os.Getenv("WATCHDOG_PID"); pid != "" && pid != strconv.Itoa(os.Getpid()) {
		return 0
	}
	d := time.Duration(usec) * time.Microsecond / 3
	if d < time.Second {
		d = time.Second
	}
	return d
}
