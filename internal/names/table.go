// Package names answers DNS questions for service names inside a boundary
// (RFC-0023 of Flect: service names inside a scope).
//
// A single-label question ("org.") is answered only for an asker that is a
// labelled Cilium endpoint on this node. The asker's boundary (the values of
// the configured meta keys, for example org and scope) is read from its
// Nomad allocation. The answer is the addresses of the healthy allocations,
// on any node, whose name key equals the label and whose boundary equals the
// asker's. Every other question is forwarded to the upstream resolvers.
package names

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dotlabshq/nomad-cilium-operator/internal/config"
	"github.com/dotlabshq/nomad-cilium-operator/internal/labels"
	"github.com/dotlabshq/nomad-cilium-operator/internal/nomad"
)

// Instance is what the table knows about one allocation that is not
// terminal, on any node.
type Instance struct {
	AllocID   string `json:"alloc"`
	Namespace string `json:"namespace"`
	JobID     string `json:"job"`
	NodeID    string `json:"node"`
	// Trusted: the allocation's namespace may set labels (and so names).
	Trusted bool `json:"trusted"`
	// Name is the value of the name key, "" when it is missing or is not a
	// valid DNS label.
	Name string `json:"name,omitempty"`
	// Boundary holds the values of the boundary keys, in their configured
	// order; nil when any is missing or not a valid label value.
	Boundary []string   `json:"boundary,omitempty"`
	Addr     netip.Addr `json:"addr"`
	// Running: the client runs it and the scheduler wants it to run.
	Running bool `json:"running"`
	// InDeployment: it belongs to a deployment, which decides its health.
	InDeployment bool   `json:"in_deployment"`
	Healthy      *bool  `json:"healthy,omitempty"`
	ModifyIndex  uint64 `json:"modify_index"`
}

// How an instance takes part in answers.
const (
	unusable = iota // never answered
	starting        // answered only when no instance of the name is ready
	ready
)

func (in *Instance) state() int {
	switch {
	case !in.Trusted || in.Boundary == nil || in.Name == "" || !in.Running || !in.Addr.Is4():
		return unusable
	case in.Healthy != nil && !*in.Healthy:
		return unusable // the deployment marked it unhealthy
	case in.InDeployment && in.Healthy == nil:
		return starting // its deployment has not decided yet
	}
	return ready
}

// NewInstance reads an allocation with the label rules of its namespace.
func NewInstance(cfg *config.Config, a nomad.Alloc) *Instance {
	in := &Instance{
		AllocID:      a.ID,
		Namespace:    a.Namespace,
		JobID:        a.JobID,
		NodeID:       a.NodeID,
		Running:      a.ClientStatus == "running" && a.DesiredStatus == "run",
		InDeployment: a.DeploymentID != "",
		Healthy:      a.Healthy,
		ModifyIndex:  a.ModifyIndex,
	}
	rules := cfg.RulesFor(a.Namespace)
	if rules == nil {
		return in
	}
	in.Trusted = true
	meta := labels.Meta(rules, a.Alloc)
	b := make([]string, 0, len(cfg.Names.BoundaryKeys))
	for _, k := range cfg.Names.BoundaryKeys {
		v := meta[k]
		if !labels.ValidValue(v) {
			b = nil
			break
		}
		b = append(b, v)
	}
	in.Boundary = b
	if n := meta[cfg.Names.Key]; ValidName(n) {
		in.Name = n
	}
	if ip, err := netip.ParseAddr(a.Address); err == nil && ip.Unmap().Is4() {
		in.Addr = ip.Unmap()
	}
	return in
}

// ValidName reports whether s can be a service name: a DNS label of
// lowercase letters, digits and dashes that starts with a letter, at most
// 63 characters, and not "localhost".
func ValidName(s string) bool {
	if s == "" || len(s) > 63 || s[0] < 'a' || s[0] > 'z' || s[len(s)-1] == '-' || s == "localhost" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

func nameKey(boundary []string, name string) string {
	return strings.Join(boundary, "\x00") + "\x00\x00" + name
}

// view is an immutable copy of the table that answers questions. A new one
// is built after every change, so a question never waits for a writer.
type tomb struct {
	index uint64
	at    time.Time
}

// tombTTL is how long a removal is remembered: longer than any full sync.
const tombTTL = 10 * time.Minute

type view struct {
	byAlloc map[string]*Instance
	byName  map[string][]*Instance // usable instances only
	ready   bool
}

// Table holds every allocation that is not terminal.
type Table struct {
	log *slog.Logger
	now func() time.Time

	mu        sync.Mutex
	all       map[string]*Instance
	ready     bool      // a full sync or a snapshot was loaded
	synced    time.Time // last successful full sync (or the snapshot's time)
	stale     bool      // the last full sync failed, or only a snapshot is loaded
	version   uint64
	saved     uint64
	conflicts map[string]bool // reported, by name key
	// Allocations removed by an event, so that a full list read before the
	// event does not bring them back.
	removed map[string]tomb

	v atomic.Pointer[view]

	// Counts after the last change, for the metrics.
	instances, allocations, conflictCount atomic.Int64
}

// NewTable returns an empty table that is not ready.
func NewTable(log *slog.Logger) *Table {
	t := &Table{log: log, now: time.Now, all: map[string]*Instance{}, conflicts: map[string]bool{}, removed: map[string]tomb{}}
	t.v.Store(&view{byAlloc: map[string]*Instance{}, byName: map[string][]*Instance{}})
	return t
}

// publish builds a new view. Call with t.mu held.
func (t *Table) publish() {
	t.version++
	v := &view{byAlloc: make(map[string]*Instance, len(t.all)), byName: map[string][]*Instance{}, ready: t.ready}
	usable := 0
	for id, in := range t.all {
		v.byAlloc[id] = in
		if in.state() != unusable {
			k := nameKey(in.Boundary, in.Name)
			v.byName[k] = append(v.byName[k], in)
			usable++
		}
	}
	// Two jobs claiming one name in one boundary: both are answered, and it
	// is logged once (the deploy service is meant to prevent it).
	conflicts := 0
	seen := map[string]bool{}
	for k, ins := range v.byName {
		jobs := map[string]bool{}
		for _, in := range ins {
			jobs[in.Namespace+"/"+in.JobID] = true
		}
		if len(jobs) < 2 {
			continue
		}
		conflicts++
		seen[k] = true
		if !t.conflicts[k] {
			list := make([]string, 0, len(jobs))
			for j := range jobs {
				list = append(list, j)
			}
			sort.Strings(list)
			t.log.Warn("names: several jobs claim one name in one boundary; all are answered",
				"name", ins[0].Name, "boundary", ins[0].Boundary, "jobs", list)
		}
	}
	t.conflicts = seen
	t.v.Store(v)
	t.instances.Store(int64(usable))
	t.allocations.Store(int64(len(t.all)))
	t.conflictCount.Store(int64(conflicts))
}

// Upsert adds or replaces an allocation, unless the table already has a
// newer version of it.
func (t *Table) Upsert(in *Instance) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if cur, ok := t.all[in.AllocID]; ok && cur.ModifyIndex > in.ModifyIndex {
		return
	}
	if tb, ok := t.removed[in.AllocID]; ok && tb.index >= in.ModifyIndex {
		return
	}
	t.all[in.AllocID] = in
	t.publish()
}

// Remove drops an allocation that stopped at index (0: whatever the
// table has).
func (t *Table) Remove(allocID string, index uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if index == 0 {
		index = ^uint64(0)
	}
	if tb, ok := t.removed[allocID]; !ok || tb.index < index {
		t.removed[allocID] = tomb{index: index, at: t.now()}
	}
	cur, ok := t.all[allocID]
	if !ok || cur.ModifyIndex > index {
		return
	}
	delete(t.all, allocID)
	t.publish()
}

// Replace sets the table to a full list read at listIndex. An allocation
// the table has with a newer index than the list (an event came in while
// the list was read) is kept.
func (t *Table) Replace(list []*Instance, listIndex uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for id, tb := range t.removed {
		if t.now().Sub(tb.at) > tombTTL {
			delete(t.removed, id)
		}
	}
	next := make(map[string]*Instance, len(list))
	for _, in := range list {
		if tb, ok := t.removed[in.AllocID]; ok && tb.index >= in.ModifyIndex {
			continue
		}
		next[in.AllocID] = in
	}
	for id, cur := range t.all {
		n, ok := next[id]
		switch {
		case !ok && cur.ModifyIndex > listIndex:
			next[id] = cur
		case ok && cur.ModifyIndex > n.ModifyIndex:
			next[id] = cur
		}
	}
	t.all = next
	t.ready = true
	t.stale = false
	t.synced = t.now()
	t.publish()
}

// SyncFailed records that a full sync failed: the table keeps answering.
func (t *Table) SyncFailed() {
	t.mu.Lock()
	t.stale = true
	t.mu.Unlock()
}

// All returns the table's allocations (for a full sync to compare against).
func (t *Table) All() map[string]*Instance {
	return t.v.Load().byAlloc
}

// Alloc returns one allocation.
func (t *Table) Alloc(id string) (*Instance, bool) {
	in, ok := t.v.Load().byAlloc[id]
	return in, ok
}

// Ready reports whether the table has been filled at least once, from Nomad
// or from a snapshot.
func (t *Table) Ready() bool { return t.v.Load().ready }

// Age returns the time since the last successful full sync, and whether the
// table is stale (the last sync failed, or it holds only a snapshot).
func (t *Table) Age() (time.Duration, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.synced.IsZero() {
		return 0, true
	}
	return t.now().Sub(t.synced), t.stale
}

// Lookup returns the addresses to answer for name in boundary, shuffled:
// the ready instances, or the starting ones when none is ready.
func (t *Table) Lookup(boundary []string, name string) []netip.Addr {
	ins := t.v.Load().byName[nameKey(boundary, name)]
	var rd, st []netip.Addr
	for _, in := range ins {
		if in.state() == ready {
			rd = append(rd, in.Addr)
		} else {
			st = append(st, in.Addr)
		}
	}
	out := rd
	if len(out) == 0 {
		out = st
	}
	rand.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
	return out
}

type snapshotFile struct {
	Saved     time.Time   `json:"saved"`
	Instances []*Instance `json:"instances"`
}

// SnapshotMaxAge is how old a snapshot may be and still be loaded at start.
const SnapshotMaxAge = time.Hour

// Save writes the table to path, atomically, when it changed since the last
// save.
func (t *Table) Save(path string) error {
	t.mu.Lock()
	if t.version == t.saved || !t.ready {
		t.mu.Unlock()
		return nil
	}
	snap := snapshotFile{Saved: t.synced}
	for _, in := range t.all {
		snap.Instances = append(snap.Instances, in)
	}
	version := t.version
	t.mu.Unlock()

	sort.Slice(snap.Instances, func(i, j int) bool { return snap.Instances[i].AllocID < snap.Instances[j].AllocID })
	b, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".names-*.tmp")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(b)
	cerr := tmp.Close()
	if werr != nil || cerr != nil {
		os.Remove(tmp.Name())
		return errors.Join(werr, cerr)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	t.mu.Lock()
	t.saved = version
	t.mu.Unlock()
	return nil
}

// Load fills an empty table from a snapshot, marked stale, so that internal
// names keep working after a restart while Nomad cannot be reached. A
// missing file is not an error; one older than SnapshotMaxAge is ignored.
func (t *Table) Load(path string) (int, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var snap snapshotFile
	if err := json.Unmarshal(b, &snap); err != nil {
		return 0, fmt.Errorf("names snapshot %s: %w", path, err)
	}
	if t.now().Sub(snap.Saved) > SnapshotMaxAge {
		return 0, fmt.Errorf("names snapshot %s is older than %s; ignored", path, SnapshotMaxAge)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ready {
		return 0, nil // Nomad was faster
	}
	for _, in := range snap.Instances {
		if in != nil && in.AllocID != "" {
			t.all[in.AllocID] = in
		}
	}
	t.ready = true
	t.stale = true
	t.synced = snap.Saved
	t.publish()
	t.saved = t.version
	return len(t.all), nil
}
