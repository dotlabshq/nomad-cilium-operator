// Package operator keeps the labels of the local Cilium endpoints equal to
// what the Nomad allocations they belong to ask for.
//
// It is level-triggered: every pass compares the desired state (from Nomad)
// with the actual state (from the Cilium agent) and fixes the difference.
// Events only make a pass happen sooner; a missed event is picked up by the
// next pass.
package operator

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/dotlabshq/nomad-cilium-operator/internal/cilium"
	"github.com/dotlabshq/nomad-cilium-operator/internal/config"
	"github.com/dotlabshq/nomad-cilium-operator/internal/labels"
	"github.com/dotlabshq/nomad-cilium-operator/internal/metrics"
	"github.com/dotlabshq/nomad-cilium-operator/internal/nomad"
)

// Agent is the Cilium agent API the operator uses.
type Agent interface {
	Endpoints(ctx context.Context) ([]cilium.Endpoint, error)
	SetUserLabels(ctx context.Context, id int64, labels []string) error
	DeleteEndpoint(ctx context.Context, id int64) error
}

// Scheduler is the Nomad API the operator uses.
type Scheduler interface {
	Allocation(ctx context.Context, id string) (nomad.Alloc, error)
	StreamAllocations(ctx context.Context, index uint64, connected func(), fn func(nomad.AllocEvent)) (uint64, error)
}

// Why a pass ran. It is recorded with every label change, so the metrics show
// how often the periodic passes catch what the event stream missed.
const (
	TriggerTick   = "tick"
	TriggerEvent  = "event"
	TriggerResync = "resync"
)

type cached struct {
	alloc   nomad.Alloc
	missing bool      // Nomad does not know the allocation
	gone    time.Time // when it was first seen missing or terminal
}

// Operator is one reconciler for one node.
type Operator struct {
	cfg    *config.Config
	agent  Agent
	nomad  Scheduler
	nodeID string
	log    *slog.Logger
	now    func() time.Time

	mu        sync.Mutex
	cache     map[string]*cached  // by allocation id
	firstSeen map[int64]time.Time // unlabelled endpoints, by endpoint id
	reported  map[int64]string    // last problem logged per endpoint
	wake      chan string

	m struct {
		endpoints     metrics.Gauge
		applied       metrics.Counter
		latency       metrics.Histogram
		passes        metrics.Counter
		errors        metrics.Counter
		lastPass      metrics.Gauge
		agentUp       metrics.Gauge
		streamUp      metrics.Gauge
		reconnects    metrics.Counter
		liveChanges   metrics.Counter
		orphans       metrics.Gauge
		orphanDeletes metrics.Counter
	}
}

// New builds an operator. nodeID is the Nomad node id of this host; it is
// used to ignore events about other nodes.
func New(cfg *config.Config, agent Agent, sched Scheduler, nodeID string, reg *metrics.Registry, log *slog.Logger) *Operator {
	o := &Operator{
		cfg: cfg, agent: agent, nomad: sched, nodeID: nodeID, log: log, now: time.Now,
		cache:     map[string]*cached{},
		firstSeen: map[int64]time.Time{},
		reported:  map[int64]string{},
		wake:      make(chan string, 1),
	}
	const p = "nomad_cilium_operator_"
	o.m.endpoints = reg.Gauge(p+"endpoints", "Local Cilium endpoints by state.")
	o.m.applied = reg.Counter(p+"labels_applied_total", "Label changes written to endpoints, by the trigger of the pass.")
	o.m.latency = reg.Histogram(p+"label_latency_seconds", "Time from first seeing an unlabelled endpoint to labelling it.",
		[]float64{0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 30})
	o.m.passes = reg.Counter(p+"passes_total", "Reconcile passes, by trigger.")
	o.m.errors = reg.Counter(p+"errors_total", "Errors, by kind.")
	o.m.lastPass = reg.Gauge(p+"last_pass_timestamp_seconds", "Unix time of the last successful pass.")
	o.m.agentUp = reg.Gauge(p+"agent_reachable", "1 when the Cilium agent answered the last pass.")
	o.m.streamUp = reg.Gauge(p+"event_stream_connected", "1 while the Nomad event stream is connected.")
	o.m.reconnects = reg.Counter(p+"event_stream_reconnects_total", "Reconnects of the Nomad event stream.")
	o.m.liveChanges = reg.Counter(p+"label_changes_on_live_endpoint_total", "Label changes on endpoints that already had labels.")
	o.m.orphans = reg.Gauge(p+"orphan_endpoints", "Endpoints whose allocation is gone or terminal for longer than the grace period.")
	o.m.orphanDeletes = reg.Counter(p+"orphan_endpoints_deleted_total", "Orphan endpoints deleted.")
	return o
}

// Run reconciles until ctx is cancelled.
func (o *Operator) Run(ctx context.Context) {
	if o.cfg.Events {
		go o.watchEvents(ctx)
	}

	tick := time.NewTicker(o.cfg.PollInterval)
	defer tick.Stop()
	resync := time.NewTicker(o.cfg.ResyncInterval)
	defer resync.Stop()

	o.Pass(ctx, TriggerResync)
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			o.Pass(ctx, TriggerTick)
		case <-resync.C:
			o.Pass(ctx, TriggerResync)
		case trigger := <-o.wake:
			o.Pass(ctx, trigger)
		}
	}
}

// wakeUp asks for a pass soon. A resync request is never downgraded.
func (o *Operator) wakeUp(trigger string) {
	select {
	case o.wake <- trigger:
	default:
		if trigger == TriggerResync {
			select { // replace a pending event wake-up
			case <-o.wake:
			default:
			}
			select {
			case o.wake <- trigger:
			default:
			}
		}
	}
}

func (o *Operator) watchEvents(ctx context.Context) {
	var index uint64
	backoff := time.Second
	for ctx.Err() == nil {
		last, err := o.nomad.StreamAllocations(ctx, index,
			func() {
				o.m.streamUp.Set(1)
				backoff = time.Second
				// Anything may have changed while the stream was down.
				o.wakeUp(TriggerResync)
			},
			func(ev nomad.AllocEvent) {
				if ev.NodeID != "" && o.nodeID != "" && ev.NodeID != o.nodeID {
					return
				}
				o.mu.Lock()
				delete(o.cache, ev.AllocID)
				o.mu.Unlock()
				o.wakeUp(TriggerEvent)
			})
		index = last
		o.m.streamUp.Set(0)
		if ctx.Err() != nil {
			return
		}
		o.m.reconnects.Inc()
		o.m.errors.Inc("kind", "event_stream")
		o.log.Warn("event stream ended; reconnecting", "error", err, "retry_in", backoff.String())
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

// Pass runs one reconcile pass over all local endpoints.
func (o *Operator) Pass(ctx context.Context, trigger string) {
	o.m.passes.Inc("trigger", trigger)

	eps, err := o.agent.Endpoints(ctx)
	if err != nil {
		if ctx.Err() == nil {
			o.m.agentUp.Set(0)
			o.m.errors.Inc("kind", "agent")
			o.log.Warn("cannot list endpoints", "error", err)
		}
		return
	}
	o.m.agentUp.Set(1)

	o.mu.Lock()
	if trigger == TriggerResync {
		// Drop what we know about live allocations. Keep "gone since" times,
		// or the orphan grace period would restart on every resync.
		for id, c := range o.cache {
			if c.gone.IsZero() {
				delete(o.cache, id)
			}
		}
	}
	o.mu.Unlock()

	counts := map[string]int{}
	orphans := 0
	live := map[int64]bool{}
	liveAllocs := map[string]bool{}

	for _, ep := range eps {
		aid := ep.AllocID()
		if aid == "" {
			counts["foreign"]++ // host, health, or not created for a Nomad allocation
			continue
		}
		live[ep.ID] = true
		liveAllocs[aid] = true
		state, orphan := o.reconcile(ctx, ep, aid, trigger)
		counts[state]++
		if orphan {
			orphans++
		}
	}

	for _, s := range []string{"labelled", "unlabelled", "invalid", "untrusted", "pending", "foreign"} {
		o.m.endpoints.Set(float64(counts[s]), "state", s)
	}
	o.m.orphans.Set(float64(orphans))
	o.m.lastPass.Set(float64(o.now().Unix()))

	// Forget endpoints and allocations that no longer exist on this node.
	o.mu.Lock()
	for id := range o.firstSeen {
		if !live[id] {
			delete(o.firstSeen, id)
		}
	}
	for id := range o.reported {
		if !live[id] {
			delete(o.reported, id)
		}
	}
	for id := range o.cache {
		if !liveAllocs[id] {
			delete(o.cache, id)
		}
	}
	o.mu.Unlock()
}

// reconcile handles one endpoint. It returns the endpoint's state for the
// metrics and whether it counts as an orphan.
func (o *Operator) reconcile(ctx context.Context, ep cilium.Endpoint, aid, trigger string) (state string, orphan bool) {
	log := o.log.With("endpoint", ep.ID, "alloc", aid)
	have := labels.Managed(o.cfg, ep.Labels)
	init := labels.HasInit(ep.Labels)
	current := func() string {
		if len(have) > 0 && !init {
			return "labelled"
		}
		return "unlabelled"
	}

	c, err := o.lookup(ctx, aid)
	if err != nil {
		o.m.errors.Inc("kind", "nomad")
		o.problem(log, ep.ID, "cannot read the allocation from Nomad", "error", err)
		return "pending", false
	}

	if c.missing || c.alloc.Terminal {
		// The allocation is gone but its endpoint is still here: CNI DEL may
		// still come, or it was missed. Never label; maybe clean up.
		if o.now().Sub(c.gone) < o.cfg.OrphanGrace {
			return current(), false
		}
		if o.cfg.OrphanDelete {
			if err := o.agent.DeleteEndpoint(ctx, ep.ID); err != nil && !errors.Is(err, cilium.ErrNotFound) {
				o.m.errors.Inc("kind", "agent")
				log.Warn("cannot delete orphan endpoint", "error", err)
				return current(), true
			}
			o.m.orphanDeletes.Inc()
			log.Info("deleted orphan endpoint", "gone_for", o.now().Sub(c.gone).Round(time.Second).String())
			return current(), false
		}
		o.problem(log, ep.ID, "orphan endpoint: its allocation is gone or terminal")
		return current(), true
	}

	labelled := "labelled"
	var want []string
	rules := o.cfg.RulesFor(c.alloc.Namespace)
	if rules == nil {
		// The job is in a namespace that may not set labels. Its meta is
		// ignored. It gets one marker label and nothing else, so no policy
		// written for real workloads selects it, and flow logs can tell it
		// apart from an endpoint that is still waiting.
		labelled = "untrusted"
		o.problem(log, ep.ID, "allocation is in a namespace that may not set labels", "namespace", c.alloc.Namespace, "job", c.alloc.JobID)
		if o.cfg.UntrustedLabel == "" {
			return "untrusted", false
		}
		want = []string{o.cfg.LabelSource + ":" + o.cfg.UntrustedLabel}
	} else {
		want, err = labels.Desired(rules, c.alloc.Alloc)
		if err != nil {
			// Fail closed: an endpoint we cannot label correctly is left alone.
			// A new endpoint keeps reserved:init, which default deny blocks.
			o.problem(log, ep.ID, "endpoint not labelled", "reason", err.Error(), "job", c.alloc.JobID)
			return "invalid", false
		}
	}

	o.mu.Lock()
	if init || len(have) == 0 {
		if _, ok := o.firstSeen[ep.ID]; !ok {
			o.firstSeen[ep.ID] = o.now()
		}
	}
	seen, wasWaiting := o.firstSeen[ep.ID]
	o.mu.Unlock()

	if labels.Equal(have, want) && !init {
		return labelled, false
	}

	if !labels.Equal(have, want) {
		// The agent compares a label request with the current labels by key
		// only: a key that is already there keeps its old value. So a key
		// whose value changes is first removed, then written with the new
		// value.
		if changed := labels.ChangedKeys(have, want); len(changed) > 0 {
			if err := o.agent.SetUserLabels(ctx, ep.ID, labels.WithoutKeys(want, changed)); err != nil {
				o.m.errors.Inc("kind", "agent")
				log.Warn("cannot remove the old value of changed labels", "error", err)
				return current(), false
			}
		}
		if err := o.agent.SetUserLabels(ctx, ep.ID, want); err != nil {
			o.m.errors.Inc("kind", "agent")
			log.Warn("cannot set labels", "error", err)
			return current(), false
		}
		if len(have) > 0 && !init {
			// The labels of a running endpoint changed. Connections that are
			// already open keep the old identity until they close.
			o.m.liveChanges.Inc()
			log.Warn("labels changed on a live endpoint", "before", have, "after", want, "trigger", trigger)
		}
	}
	if init {
		// The agent drops reserved:init only on a request that changes
		// nothing, so the same labels are sent once more.
		if err := o.agent.SetUserLabels(ctx, ep.ID, want); err != nil {
			o.m.errors.Inc("kind", "agent")
			log.Warn("cannot clear the init label", "error", err)
			return "unlabelled", false
		}
	}

	o.m.applied.Inc("trigger", trigger)
	attrs := []any{"labels", want, "trigger", trigger, "job", c.alloc.JobID}
	if wasWaiting {
		d := o.now().Sub(seen)
		o.m.latency.Observe(d.Seconds())
		attrs = append(attrs, "after", d.Round(time.Millisecond).String())
	}
	log.Info("endpoint labelled", attrs...)

	o.mu.Lock()
	delete(o.firstSeen, ep.ID)
	if labelled == "labelled" {
		delete(o.reported, ep.ID)
	}
	o.mu.Unlock()
	return labelled, false
}

// lookup returns the allocation from the cache or from Nomad.
func (o *Operator) lookup(ctx context.Context, aid string) (cached, error) {
	o.mu.Lock()
	c, ok := o.cache[aid]
	o.mu.Unlock()
	// A live allocation is cached until an event or a resync drops it. One
	// that is missing or terminal is asked again every pass while it still
	// has an endpoint; that is a short-lived state.
	if ok && c.gone.IsZero() {
		return *c, nil
	}

	a, err := o.nomad.Allocation(ctx, aid)
	n := &cached{alloc: a}
	switch {
	case errors.Is(err, nomad.ErrNotFound):
		n.missing = true
	case err != nil:
		return cached{}, err
	}
	if n.missing || a.Terminal {
		n.gone = o.now()
		if ok && !c.gone.IsZero() {
			n.gone = c.gone
		}
	}
	o.mu.Lock()
	o.cache[aid] = n
	o.mu.Unlock()
	return *n, nil
}

// problem logs a per-endpoint problem once, not on every pass.
func (o *Operator) problem(log *slog.Logger, id int64, msg string, attrs ...any) {
	key := msg
	for _, a := range attrs {
		if s, ok := a.(string); ok {
			key += "|" + s
		}
	}
	o.mu.Lock()
	same := o.reported[id] == key
	o.reported[id] = key
	o.mu.Unlock()
	if !same {
		log.Warn(msg, attrs...)
	}
}
