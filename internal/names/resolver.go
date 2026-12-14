package names

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"time"

	"github.com/dotlabshq/nomad-cilium-operator/internal/config"
	"github.com/dotlabshq/nomad-cilium-operator/internal/dnsmsg"
)

// Question kinds, for the metrics.
const (
	KindInternal  = "internal"
	KindRefused   = "refused"
	KindForwarded = "forwarded"
	KindProbe     = "probe"
	KindMalformed = "malformed"
)

// probeAddr is the address the probe name is answered with.
var probeAddr = netip.AddrFrom4([4]byte{127, 0, 0, 1})

// Resolver answers one question. It is safe for concurrent use.
type Resolver struct {
	cfg    config.Names
	table  *Table
	askers interface {
		Lookup(ctx context.Context, ip netip.Addr) (Asker, bool, error)
		Recheck(ctx context.Context, ip netip.Addr) (Asker, bool, error)
	}
	allocs interface {
		Asker(ctx context.Context, id string) (*Instance, error)
		Reread(ctx context.Context, id string) (*Instance, error)
	}
	m   *Metrics
	log *slog.Logger
	// exchange sends a question to one upstream (replaced in tests).
	exchange func(ctx context.Context, up netip.AddrPort, msg []byte, tcp bool) ([]byte, error)
}

// NewResolver builds a resolver.
func NewResolver(cfg config.Names, t *Table, a *Askers, s *Syncer, m *Metrics, log *slog.Logger) *Resolver {
	return &Resolver{cfg: cfg, table: t, askers: a, allocs: s, m: m, log: log, exchange: exchange}
}

// Handle returns the answer to msg, which came from src, or nil to send
// nothing.
func (r *Resolver) Handle(ctx context.Context, src netip.Addr, msg []byte, tcp bool) []byte {
	q, err := dnsmsg.Parse(msg)
	if err != nil {
		// Not one well-formed question (two questions, a pointer in the
		// question, garbage): FORMERR, never forwarded, so no single-label
		// name can reach the upstream this way.
		resp := dnsmsg.FormErr(msg)
		if resp == nil {
			r.m.dropped.Inc("reason", "malformed")
			return nil
		}
		r.m.answers.Inc("kind", KindMalformed, "result", "formerr")
		return resp
	}
	if len(q.Labels) != 1 {
		// Not a single-label question: forwarded unchanged.
		return r.forward(ctx, msg, q, tcp)
	}

	limit := 0
	if !tcp {
		limit = q.MaxResponse()
	}
	reply := func(kind string, rcode int, ips []netip.Addr, ttl uint32) []byte {
		r.m.answers.Inc("kind", kind, "result", rcodeName(rcode))
		return dnsmsg.Reply(q, msg, rcode, rcode == dnsmsg.RcodeSuccess || rcode == dnsmsg.RcodeNXDomain, ips, ttl, limit)
	}
	name := q.Labels[0]

	// The node's own probe of the internal path.
	if name == r.cfg.ProbeName && r.local(src) {
		r.m.questions.Inc("kind", KindProbe)
		if !r.table.Ready() {
			return reply(KindProbe, dnsmsg.RcodeServFail, nil, 0)
		}
		return reply(KindProbe, dnsmsg.RcodeSuccess, []netip.Addr{probeAddr}, 0)
	}

	if q.Opcode != 0 {
		r.m.questions.Inc("kind", KindInternal)
		return reply(KindInternal, dnsmsg.RcodeNotImp, nil, 0)
	}

	// Who asks, and in which boundary?
	ask, found, err := r.askers.Lookup(ctx, src)
	if err != nil {
		r.m.questions.Inc("kind", KindInternal)
		return reply(KindInternal, dnsmsg.RcodeServFail, nil, 0)
	}
	if !found || ask.Init || ask.AllocID == "" {
		r.m.questions.Inc("kind", KindRefused)
		return reply(KindRefused, dnsmsg.RcodeRefused, nil, 0)
	}
	in, err := r.allocs.Asker(ctx, ask.AllocID)
	if err == nil && (in == nil || !bound(in, src)) {
		// The address must be the allocation's own, and the allocation must
		// run. The asker list or the table may be a moment old (an address
		// given to a new endpoint, an allocation that just got its
		// address): look once more at both, then refuse.
		ask, found, err = r.askers.Recheck(ctx, src)
		switch {
		case err != nil:
		case !found || ask.Init || ask.AllocID == "":
			in = nil
		default:
			in, err = r.allocs.Reread(ctx, ask.AllocID)
		}
	}
	if err != nil {
		r.m.questions.Inc("kind", KindInternal)
		return reply(KindInternal, dnsmsg.RcodeServFail, nil, 0)
	}
	if in == nil || !in.Trusted || in.Boundary == nil || !bound(in, src) {
		r.m.questions.Inc("kind", KindRefused)
		return reply(KindRefused, dnsmsg.RcodeRefused, nil, 0)
	}
	r.m.questions.Inc("kind", KindInternal)
	if q.Class != dnsmsg.ClassIN && q.Class != 255 {
		return reply(KindInternal, dnsmsg.RcodeRefused, nil, 0)
	}
	if !r.table.Ready() {
		// Never NXDOMAIN before the table was filled once.
		return reply(KindInternal, dnsmsg.RcodeServFail, nil, 0)
	}

	ips := r.table.Lookup(in.Boundary, name)
	if len(ips) == 0 {
		// No SOA in the answer: nobody caches this "no".
		return reply(KindInternal, dnsmsg.RcodeNXDomain, nil, 0)
	}
	ttl := uint32(r.cfg.TTL / time.Second)
	switch q.Type {
	case dnsmsg.TypeA, dnsmsg.TypeANY:
		return reply(KindInternal, dnsmsg.RcodeSuccess, ips, ttl)
	default:
		// AAAA and the rest: the name exists, with no records of that type.
		return reply(KindInternal, dnsmsg.RcodeSuccess, nil, ttl)
	}
}

// bound reports whether src is the allocation's own address and the
// allocation runs.
func bound(in *Instance, src netip.Addr) bool {
	return in.Running && in.Addr == src.Unmap()
}

// local reports whether src is this node itself, the only asker the probe
// name is answered for. A Cilium endpoint cannot send from these addresses.
func (r *Resolver) local(src netip.Addr) bool {
	src = src.Unmap()
	return src.IsLoopback() || src == r.cfg.Listen.Addr().Unmap()
}

// forward sends msg to the upstreams in order and returns the first answer.
// When none answers it returns SERVFAIL, so that clients do not wait.
func (r *Resolver) forward(ctx context.Context, msg []byte, q dnsmsg.Query, tcp bool) []byte {
	r.m.questions.Inc("kind", KindForwarded)
	start := time.Now()
	for _, up := range r.cfg.Upstreams {
		uctx, cancel := context.WithTimeout(ctx, r.cfg.UpstreamTimeout)
		resp, err := r.exchange(uctx, up, msg, tcp)
		cancel()
		if err == nil {
			r.m.forwardSeconds.Observe(time.Since(start).Seconds())
			r.m.answers.Inc("kind", KindForwarded, "result", rcodeName(dnsmsg.Rcode(resp)))
			return resp
		}
		r.m.upstreamErrors.Inc("upstream", up.String())
		r.log.Debug("names: upstream did not answer", "upstream", up.String(), "error", err)
		if ctx.Err() != nil {
			break
		}
	}
	limit := 0
	if !tcp {
		limit = q.MaxResponse()
	}
	r.m.answers.Inc("kind", KindForwarded, "result", "servfail")
	return dnsmsg.Reply(q, msg, dnsmsg.RcodeServFail, false, nil, 0, limit)
}

var errMismatch = errors.New("dns: reply does not match the question")

// exchange sends one message to one upstream and reads the reply, over UDP
// (from a fresh socket, so a fresh source port) or TCP.
func exchange(ctx context.Context, up netip.AddrPort, msg []byte, tcp bool) ([]byte, error) {
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(5 * time.Second)
	}
	id := dnsmsg.ID(msg)
	var d net.Dialer
	if tcp {
		c, err := d.DialContext(ctx, "tcp", up.String())
		if err != nil {
			return nil, err
		}
		defer c.Close()
		c.SetDeadline(deadline)
		out := make([]byte, 2+len(msg))
		binary.BigEndian.PutUint16(out, uint16(len(msg)))
		copy(out[2:], msg)
		if _, err := c.Write(out); err != nil {
			return nil, err
		}
		var l [2]byte
		if _, err := io.ReadFull(c, l[:]); err != nil {
			return nil, err
		}
		resp := make([]byte, binary.BigEndian.Uint16(l[:]))
		if _, err := io.ReadFull(c, resp); err != nil {
			return nil, err
		}
		if !dnsmsg.IsResponse(resp, id) {
			return nil, errMismatch
		}
		return resp, nil
	}

	c, err := d.DialContext(ctx, "udp", up.String())
	if err != nil {
		return nil, err
	}
	defer c.Close()
	c.SetDeadline(deadline)
	if _, err := c.Write(msg); err != nil {
		return nil, err
	}
	buf := make([]byte, 65535)
	for {
		n, err := c.Read(buf)
		if err != nil {
			return nil, err
		}
		// A connected socket only receives from the upstream; still, a late
		// reply to another question is skipped.
		if dnsmsg.IsResponse(buf[:n], id) {
			return append([]byte(nil), buf[:n]...), nil
		}
	}
}
