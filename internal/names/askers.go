package names

import (
	"context"
	"log/slog"
	"net/netip"
	"sync"
	"time"

	"github.com/dotlabshq/nomad-cilium-operator/internal/cilium"
	"github.com/dotlabshq/nomad-cilium-operator/internal/labels"
)

// Agent is the Cilium agent API the asker lookup uses.
type Agent interface {
	Endpoints(ctx context.Context) ([]cilium.Endpoint, error)
}

// Asker is a local endpoint, found by its address.
type Asker struct {
	EndpointID int64
	AllocID    string // "" when the endpoint is not a Nomad allocation's
	Init       bool   // it still has reserved:init
}

// Askers maps the addresses of this node's Cilium endpoints to the
// endpoints. It is refreshed every poll interval, and at once (at most every
// missRefresh) when a question comes from an address it does not know.
type Askers struct {
	agent Agent
	m     *Metrics
	log   *slog.Logger
	now   func() time.Time

	mu        sync.Mutex
	byIP      map[netip.Addr]Asker
	lastErr   error // of the last refresh
	lastStart time.Time
	inflight  chan struct{}
	failing   bool
}

// missRefresh limits refreshes caused by unknown askers.
const missRefresh = 250 * time.Millisecond

// NewAskers returns an empty asker map.
func NewAskers(agent Agent, m *Metrics, log *slog.Logger) *Askers {
	return &Askers{agent: agent, m: m, log: log, now: time.Now, byIP: map[netip.Addr]Asker{}}
}

// Run refreshes the map every interval until ctx is cancelled.
func (a *Askers) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		a.refresh(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// refresh starts a refresh, or joins the one that is running, and waits for
// it or for ctx.
func (a *Askers) refresh(ctx context.Context) {
	a.mu.Lock()
	ch := a.inflight
	if ch == nil {
		ch = make(chan struct{})
		a.inflight = ch
		a.lastStart = a.now()
		go func() {
			rctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			eps, err := a.agent.Endpoints(rctx)
			cancel()
			a.mu.Lock()
			a.lastErr = err
			if err == nil {
				m := make(map[netip.Addr]Asker, len(eps))
				for _, ep := range eps {
					for _, ip := range ep.Addresses {
						m[ip.Unmap()] = Asker{EndpointID: ep.ID, AllocID: ep.AllocID(), Init: labels.HasInit(ep.Labels)}
					}
				}
				a.byIP = m
				if a.failing {
					a.log.Info("names: endpoint list readable again")
				}
				a.failing = false
			} else {
				a.m.errors.Inc("kind", "agent")
				if !a.failing {
					a.log.Warn("names: cannot list endpoints; using the last list", "error", err)
				}
				a.failing = true
			}
			a.inflight = nil
			a.mu.Unlock()
			close(ch)
		}()
	}
	a.mu.Unlock()
	select {
	case <-ch:
	case <-ctx.Done():
	}
}

// Lookup returns the endpoint with the address. When the address is not
// known it refreshes the list once (rate-limited) and looks again. It
// returns an error only when the address is unknown and the agent could not
// be asked.
func (a *Askers) Lookup(ctx context.Context, ip netip.Addr) (Asker, bool, error) {
	return a.lookup(ctx, ip, false)
}

// Recheck refreshes the list (rate-limited like a miss) and looks again:
// for an asker whose entry may be a moment old.
func (a *Askers) Recheck(ctx context.Context, ip netip.Addr) (Asker, bool, error) {
	return a.lookup(ctx, ip, true)
}

func (a *Askers) lookup(ctx context.Context, ip netip.Addr, force bool) (Asker, bool, error) {
	ip = ip.Unmap()
	a.mu.Lock()
	e, ok := a.byIP[ip]
	recent := a.now().Sub(a.lastStart) < missRefresh
	a.mu.Unlock()
	if ok && !force {
		return e, true, nil
	}
	if !recent {
		a.refresh(ctx)
	} else {
		// Join a refresh that is running, if any.
		a.mu.Lock()
		ch := a.inflight
		a.mu.Unlock()
		if ch != nil {
			select {
			case <-ch:
			case <-ctx.Done():
			}
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if e, ok := a.byIP[ip]; ok {
		return e, true, nil
	}
	if a.lastErr != nil {
		return Asker{}, false, a.lastErr
	}
	return Asker{}, false, ctx.Err()
}
