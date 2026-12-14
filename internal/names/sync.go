package names

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/dotlabshq/nomad-cilium-operator/internal/config"
	"github.com/dotlabshq/nomad-cilium-operator/internal/nomad"
)

// Nomad is the Nomad API the names table is filled from.
type Nomad interface {
	Allocations(ctx context.Context) ([]nomad.AllocStub, uint64, error)
	Allocation(ctx context.Context, id string) (nomad.Alloc, error)
	StreamAllocations(ctx context.Context, index uint64, connected func(), fn func(nomad.AllocEvent)) (uint64, error)
}

// Syncer keeps the table equal to Nomad's allocations on every node: a full
// list every SyncInterval (and when the event stream reconnects), events in
// between, and a lookup of one allocation when an asker is not known yet.
type Syncer struct {
	cfg   *config.Config
	nomad Nomad
	table *Table
	m     *Metrics
	log   *slog.Logger
	now   func() time.Time

	syncNow chan struct{}
	queue   chan string

	mu       sync.Mutex
	queued   map[string]bool
	inflight map[string]*fetch
	missing  map[string]time.Time // allocations Nomad does not know, recently
	reread   map[string]time.Time // last Reread per allocation
	failing  bool                 // the last full sync failed (log once)
}

type fetch struct {
	done chan struct{}
	in   *Instance
	err  error
}

// missingTTL is how long "Nomad does not know this allocation" is
// remembered for an asker, so an unknown asker does not cost a Nomad call
// per question.
const missingTTL = 5 * time.Second

// NewSyncer builds a syncer for the table.
func NewSyncer(cfg *config.Config, n Nomad, t *Table, m *Metrics, log *slog.Logger) *Syncer {
	return &Syncer{
		cfg: cfg, nomad: n, table: t, m: m, log: log, now: time.Now,
		syncNow:  make(chan struct{}, 1),
		queue:    make(chan string, 4096),
		queued:   map[string]bool{},
		inflight: map[string]*fetch{},
		missing:  map[string]time.Time{},
		reread:   map[string]time.Time{},
	}
}

// Run syncs until ctx is cancelled.
func (s *Syncer) Run(ctx context.Context) {
	if s.cfg.Events {
		go s.watchEvents(ctx)
	}
	go s.worker(ctx)
	go s.gauges(ctx)

	tick := time.NewTicker(s.cfg.Names.SyncInterval)
	defer tick.Stop()
	s.Sync(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-s.syncNow:
		}
		s.Sync(ctx)
	}
}

// gauges keeps the table metrics current, the age in particular, and
// writes the state file within a second of any change, events included.
func (s *Syncer) gauges(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		s.m.refreshTable(s.table)
		s.save()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Syncer) requestSync() {
	select {
	case s.syncNow <- struct{}{}:
	default:
	}
}

// Sync reads the full allocation list and replaces the table. Allocations
// whose modify index did not change are not read again. On failure the
// table keeps answering and is marked stale.
func (s *Syncer) Sync(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	stubs, index, err := s.nomad.Allocations(ctx)
	if err != nil {
		if ctx.Err() != nil && errors.Is(err, context.Canceled) {
			return
		}
		s.table.SyncFailed()
		s.m.errors.Inc("kind", "nomad")
		s.mu.Lock()
		first := !s.failing
		s.failing = true
		s.mu.Unlock()
		if first {
			s.log.Warn("names: cannot list allocations; answering from the last table", "error", err)
		}
		return
	}

	have := s.table.All()
	var keep []*Instance
	var toFetch []nomad.AllocStub
	for _, st := range stubs {
		if st.Terminal() {
			continue
		}
		if cur, ok := have[st.ID]; ok && cur.ModifyIndex == st.ModifyIndex {
			keep = append(keep, cur)
			continue
		}
		if s.cfg.RulesFor(st.Namespace) == nil {
			// Untrusted: its meta does not matter, so it is not read.
			keep = append(keep, &Instance{AllocID: st.ID, Namespace: st.Namespace, NodeID: st.NodeID, ModifyIndex: st.ModifyIndex,
				Running: st.ClientStatus == "running" && st.DesiredStatus == "run"})
			continue
		}
		toFetch = append(toFetch, st)
	}

	// Read the changed allocations, a few at a time.
	type result struct {
		in  *Instance
		err error
		id  string
	}
	results := make(chan result, len(toFetch))
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for _, st := range toFetch {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			a, err := s.nomad.Allocation(ctx, id)
			switch {
			case errors.Is(err, nomad.ErrNotFound):
				results <- result{id: id}
			case err != nil:
				results <- result{id: id, err: err}
			case a.Terminal:
				results <- result{id: id}
			default:
				results <- result{id: id, in: NewInstance(s.cfg, a)}
			}
		}(st.ID)
	}
	wg.Wait()
	close(results)
	failed := 0
	for r := range results {
		switch {
		case r.err != nil:
			failed++
			if cur, ok := have[r.id]; ok {
				keep = append(keep, cur) // keep what we had
			}
		case r.in != nil:
			keep = append(keep, r.in)
		}
	}
	if failed > 0 {
		s.m.errors.Add(float64(failed), "kind", "nomad")
		s.log.Warn("names: some allocations could not be read; the next sync retries them", "failed", failed)
	}

	s.table.Replace(keep, index)
	s.mu.Lock()
	if s.failing {
		s.log.Info("names: allocation list readable again")
	}
	s.failing = false
	s.mu.Unlock()
	s.m.syncs.Inc()

	s.save()
}

// save writes the state file if the table changed since the last save.
func (s *Syncer) save() {
	f := s.cfg.Names.StateFile
	if f == "" {
		return
	}
	if err := s.table.Save(f); err != nil {
		s.m.errors.Inc("kind", "state_file")
		s.log.Warn("names: cannot write the state file", "file", f, "error", err)
	}
}

func (s *Syncer) watchEvents(ctx context.Context) {
	var index uint64
	backoff := time.Second
	for ctx.Err() == nil {
		last, err := s.nomad.StreamAllocations(ctx, index,
			func() {
				s.m.streamUp.Set(1)
				backoff = time.Second
				s.requestSync() // anything may have changed while it was down
			},
			s.onEvent)
		index = last
		s.m.streamUp.Set(0)
		if ctx.Err() != nil {
			return
		}
		s.m.errors.Inc("kind", "event_stream")
		s.log.Warn("names: event stream ended; reconnecting", "error", err, "retry_in", backoff.String())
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

func (s *Syncer) onEvent(ev nomad.AllocEvent) {
	if ev.AllocID == "" {
		return
	}
	if ev.Terminal() {
		// Stopping or stopped: no longer answered, at once.
		s.table.Remove(ev.AllocID, ev.ModifyIndex)
		return
	}
	if ev.Namespace != "" && s.cfg.RulesFor(ev.Namespace) == nil {
		s.table.Upsert(&Instance{AllocID: ev.AllocID, Namespace: ev.Namespace, NodeID: ev.NodeID, ModifyIndex: ev.ModifyIndex,
			Running: ev.ClientStatus == "running" && ev.DesiredStatus == "run"})
		return
	}
	// The event's allocation has no job, so its meta is read again.
	s.mu.Lock()
	if s.queued[ev.AllocID] {
		s.mu.Unlock()
		return
	}
	s.queued[ev.AllocID] = true
	s.mu.Unlock()
	select {
	case s.queue <- ev.AllocID:
	default:
		// The queue is full: a full sync catches up.
		s.mu.Lock()
		delete(s.queued, ev.AllocID)
		s.mu.Unlock()
		s.requestSync()
	}
}

func (s *Syncer) worker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case id := <-s.queue:
			s.mu.Lock()
			delete(s.queued, id)
			s.mu.Unlock()
			s.refresh(ctx, id)
		}
	}
}

// refresh reads one allocation and puts it in the table, or removes it.
func (s *Syncer) refresh(ctx context.Context, id string) (*Instance, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	a, err := s.nomad.Allocation(ctx, id)
	switch {
	case errors.Is(err, nomad.ErrNotFound):
		s.table.Remove(id, 0)
		return nil, nil
	case err != nil:
		s.m.errors.Inc("kind", "nomad")
		return nil, err
	case a.Terminal:
		s.table.Remove(id, a.ModifyIndex)
		return nil, nil
	}
	in := NewInstance(s.cfg, a)
	s.table.Upsert(in)
	return in, nil
}

// Asker returns the allocation of an asker: from the table, or read from
// Nomad when the table does not have it yet (an allocation that started a
// moment ago). It returns nil when Nomad does not know it or it stopped, and
// an error when Nomad could not be asked. Concurrent questions for one
// allocation share one Nomad call.
func (s *Syncer) Asker(ctx context.Context, id string) (*Instance, error) {
	if in, ok := s.table.Alloc(id); ok {
		return in, nil
	}
	return s.shared(ctx, id)
}

// rereadEvery limits how often Reread asks Nomad for one allocation.
const rereadEvery = time.Second

// Reread reads an asker's allocation from Nomad again, even when the table
// has it: the table's copy may be a moment old (an allocation that just got
// its address). At most once per rereadEvery per allocation; otherwise the
// table's copy is returned.
func (s *Syncer) Reread(ctx context.Context, id string) (*Instance, error) {
	s.mu.Lock()
	last, ok := s.reread[id]
	now := s.now()
	if ok && now.Sub(last) < rereadEvery {
		s.mu.Unlock()
		in, _ := s.table.Alloc(id)
		return in, nil
	}
	s.reread[id] = now
	for k, t := range s.reread {
		if now.Sub(t) > time.Minute {
			delete(s.reread, k)
		}
	}
	s.mu.Unlock()
	return s.shared(ctx, id)
}

// shared reads one allocation from Nomad; concurrent callers share the read.
func (s *Syncer) shared(ctx context.Context, id string) (*Instance, error) {
	s.mu.Lock()
	if t, ok := s.missing[id]; ok && s.now().Sub(t) < missingTTL {
		s.mu.Unlock()
		return nil, nil
	}
	f, ok := s.inflight[id]
	if !ok {
		f = &fetch{done: make(chan struct{})}
		s.inflight[id] = f
		go func() {
			// Not bound to the question: the answer is shared.
			fctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			f.in, f.err = s.refresh(fctx, id)
			cancel()
			s.mu.Lock()
			delete(s.inflight, id)
			if f.err == nil && f.in == nil {
				s.missing[id] = s.now()
				for k, t := range s.missing {
					if s.now().Sub(t) > missingTTL {
						delete(s.missing, k)
					}
				}
			}
			s.mu.Unlock()
			close(f.done)
		}()
	}
	s.mu.Unlock()
	select {
	case <-f.done:
		return f.in, f.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
