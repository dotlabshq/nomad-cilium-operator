package operator

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dotlabshq/nomad-cilium-operator/internal/cilium"
	"github.com/dotlabshq/nomad-cilium-operator/internal/config"
	"github.com/dotlabshq/nomad-cilium-operator/internal/labels"
	"github.com/dotlabshq/nomad-cilium-operator/internal/metrics"
	"github.com/dotlabshq/nomad-cilium-operator/internal/nomad"
)

const (
	allocA = "11111111-1111-1111-1111-111111111111"
	allocB = "22222222-2222-2222-2222-222222222222"
)

// fakeAgent behaves like the Cilium agent for user labels: a request that
// changes the label set keeps reserved:init; a request that changes nothing
// removes it.
type fakeAgent struct {
	mu      sync.Mutex
	eps     map[int64]*cilium.Endpoint
	patches int
	deleted []int64
	listErr error
}

func (f *fakeAgent) add(id int64, alloc string, lbls ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.eps == nil {
		f.eps = map[int64]*cilium.Endpoint{}
	}
	if lbls == nil {
		lbls = []string{labels.Init}
	}
	f.eps[id] = &cilium.Endpoint{ID: id, AttachmentID: alloc + ":eth0", Labels: lbls}
}

func (f *fakeAgent) Endpoints(context.Context) ([]cilium.Endpoint, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []cilium.Endpoint
	for _, e := range f.eps {
		c := *e
		c.Labels = append([]string(nil), e.Labels...)
		out = append(out, c)
	}
	return out, nil
}

// SetUserLabels copies the agent's behaviour (Cilium 1.20,
// SplitUserLabelChanges and ModifyIdentityLabels): labels are keyed by key
// without source; a requested key that is already present is left as it is,
// even with another value; a present key missing from the request is
// deleted; reserved:init goes away only on a request that changes nothing.
func (f *fakeAgent) SetUserLabels(_ context.Context, id int64, want []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.eps[id]
	if !ok {
		return cilium.ErrNotFound
	}
	f.patches++
	cur := map[string]string{}
	init := false
	for _, l := range e.Labels {
		if l == labels.Init {
			init = true
			continue
		}
		cur[labels.Key(l)] = l
	}
	req := map[string]string{}
	for _, l := range want {
		req[labels.Key(l)] = l
	}
	changed := false
	for k, l := range req {
		if _, ok := cur[k]; !ok {
			cur[k] = l
			changed = true
		}
	}
	for k := range cur {
		if _, ok := req[k]; !ok {
			delete(cur, k)
			changed = true
		}
	}
	if !changed {
		init = false
	}
	e.Labels = nil
	for _, l := range cur {
		e.Labels = append(e.Labels, l)
	}
	if init {
		e.Labels = append(e.Labels, labels.Init)
	}
	sort.Strings(e.Labels)
	return nil
}

func (f *fakeAgent) DeleteEndpoint(_ context.Context, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.eps, id)
	f.deleted = append(f.deleted, id)
	return nil
}

func (f *fakeAgent) labelsOf(id int64) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := append([]string(nil), f.eps[id].Labels...)
	sort.Strings(out)
	return out
}

type fakeNomad struct {
	mu     sync.Mutex
	allocs map[string]nomad.Alloc
	calls  int
	err    error
	events chan nomad.AllocEvent
}

func (f *fakeNomad) set(id string, meta map[string]string, terminal bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.allocs == nil {
		f.allocs = map[string]nomad.Alloc{}
	}
	f.allocs[id] = nomad.Alloc{
		Alloc:    labels.Alloc{ID: id, Namespace: "default", JobID: "web", TaskGroup: "app", GroupMeta: meta},
		NodeID:   "node-1",
		Terminal: terminal,
	}
}

func (f *fakeNomad) Allocation(_ context.Context, id string) (nomad.Alloc, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nomad.Alloc{}, f.err
	}
	a, ok := f.allocs[id]
	if !ok {
		return nomad.Alloc{}, nomad.ErrNotFound
	}
	return a, nil
}

func (f *fakeNomad) StreamAllocations(ctx context.Context, index uint64, connected func(), fn func(nomad.AllocEvent)) (uint64, error) {
	connected()
	for {
		select {
		case <-ctx.Done():
			return index, ctx.Err()
		case ev := <-f.events:
			fn(ev)
		}
	}
}

func testConfig(t *testing.T, env map[string]string) *config.Config {
	t.Helper()
	base := map[string]string{
		"NCO_META_KEYS":          "tenant,app",
		"NCO_REQUIRED_KEYS":      "tenant",
		"NCO_K8S_NAMESPACE_FROM": "meta:tenant",
		"NCO_CLUSTER_NAME":       "test",
		"NCO_BUILTIN_LABELS":     "false",
	}
	for k, v := range env {
		base[k] = v
	}
	c, err := config.FromEnv(func(k string) string { return base[k] }, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func newOp(t *testing.T, env map[string]string, a *fakeAgent, n *fakeNomad) (*Operator, *metrics.Registry) {
	reg := &metrics.Registry{}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return New(testConfig(t, env), a, n, "node-1", reg, log), reg
}

func metric(reg *metrics.Registry, line string) bool {
	var b strings.Builder
	reg.Write(&b)
	return strings.Contains(b.String(), line+"\n")
}

var wantA = []string{
	"k8s:io.cilium.k8s.policy.cluster=test",
	"k8s:io.kubernetes.pod.namespace=acme",
	"nomad:app=api",
	"nomad:tenant=acme",
}

func TestLabelsNewEndpointAndClearsInit(t *testing.T) {
	a, n := &fakeAgent{}, &fakeNomad{}
	a.add(1, allocA)
	n.set(allocA, map[string]string{"tenant": "acme", "app": "api", "other": "ignored"}, false)
	o, reg := newOp(t, nil, a, n)

	o.Pass(context.Background(), TriggerTick)

	if got := a.labelsOf(1); !labels.Equal(got, wantA) {
		t.Fatalf("labels = %v, want %v", got, wantA)
	}
	if a.patches != 2 {
		t.Errorf("patches = %d, want 2 (set, then clear init)", a.patches)
	}
	if !metric(reg, `nomad_cilium_operator_labels_applied_total{trigger="tick"} 1`) {
		t.Error("labels_applied_total{trigger=tick} not 1")
	}
	if !metric(reg, `nomad_cilium_operator_endpoints{state="labelled"} 1`) {
		t.Error("endpoints{state=labelled} not 1")
	}
}

func TestSteadyStateMakesNoCalls(t *testing.T) {
	a, n := &fakeAgent{}, &fakeNomad{}
	a.add(1, allocA)
	n.set(allocA, map[string]string{"tenant": "acme", "app": "api"}, false)
	o, _ := newOp(t, nil, a, n)

	o.Pass(context.Background(), TriggerTick)
	patches, calls := a.patches, n.calls
	for i := 0; i < 5; i++ {
		o.Pass(context.Background(), TriggerTick)
	}
	if a.patches != patches {
		t.Errorf("steady state patched the agent %d more times", a.patches-patches)
	}
	if n.calls != calls {
		t.Errorf("steady state called Nomad %d more times", n.calls-calls)
	}
}

func TestInitLeftOverIsCleared(t *testing.T) {
	// The labels are right but init is still there, e.g. the operator was
	// stopped between its two requests.
	a, n := &fakeAgent{}, &fakeNomad{}
	a.add(1, allocA, append(append([]string(nil), wantA...), labels.Init)...)
	n.set(allocA, map[string]string{"tenant": "acme", "app": "api"}, false)
	o, _ := newOp(t, nil, a, n)

	o.Pass(context.Background(), TriggerTick)

	if got := a.labelsOf(1); !labels.Equal(got, wantA) {
		t.Fatalf("labels = %v, want %v", got, wantA)
	}
}

func TestMissingRequiredKeyLeavesInit(t *testing.T) {
	a, n := &fakeAgent{}, &fakeNomad{}
	a.add(1, allocA)
	n.set(allocA, map[string]string{"app": "api"}, false)
	o, reg := newOp(t, nil, a, n)

	o.Pass(context.Background(), TriggerTick)

	if got := a.labelsOf(1); !labels.Equal(got, []string{labels.Init}) {
		t.Fatalf("labels = %v, want only reserved:init", got)
	}
	if a.patches != 0 {
		t.Errorf("patches = %d, want 0", a.patches)
	}
	if !metric(reg, `nomad_cilium_operator_endpoints{state="invalid"} 1`) {
		t.Error("endpoints{state=invalid} not 1")
	}
}

func TestInvalidValueLeavesInit(t *testing.T) {
	a, n := &fakeAgent{}, &fakeNomad{}
	a.add(1, allocA)
	n.set(allocA, map[string]string{"tenant": "acme", "app": "has space"}, false)
	o, _ := newOp(t, nil, a, n)

	o.Pass(context.Background(), TriggerTick)

	if got := a.labelsOf(1); !labels.Equal(got, []string{labels.Init}) {
		t.Fatalf("labels = %v, want only reserved:init", got)
	}
}

func TestNomadDownLeavesInitThenRecovers(t *testing.T) {
	a, n := &fakeAgent{}, &fakeNomad{err: errors.New("connection refused")}
	a.add(1, allocA)
	n.set(allocA, map[string]string{"tenant": "acme", "app": "api"}, false)
	o, _ := newOp(t, nil, a, n)

	o.Pass(context.Background(), TriggerTick)
	if got := a.labelsOf(1); !labels.Equal(got, []string{labels.Init}) {
		t.Fatalf("labels = %v, want only reserved:init while Nomad is down", got)
	}

	n.mu.Lock()
	n.err = nil
	n.mu.Unlock()
	o.Pass(context.Background(), TriggerTick)
	if got := a.labelsOf(1); !labels.Equal(got, wantA) {
		t.Fatalf("labels = %v, want %v", got, wantA)
	}
}

func TestMissedEventIsCaughtByResync(t *testing.T) {
	// The allocation's meta changes in place and no event arrives. The cache
	// hides the change from tick passes; the resync pass picks it up.
	a, n := &fakeAgent{}, &fakeNomad{}
	a.add(1, allocA)
	n.set(allocA, map[string]string{"tenant": "acme", "app": "api"}, false)
	o, reg := newOp(t, nil, a, n)
	o.Pass(context.Background(), TriggerTick)

	n.set(allocA, map[string]string{"tenant": "acme", "app": "worker"}, false)
	o.Pass(context.Background(), TriggerTick)
	if got := a.labelsOf(1); !labels.Equal(got, wantA) {
		t.Fatalf("tick pass saw the change without an event: %v", got)
	}

	o.Pass(context.Background(), TriggerResync)
	got := strings.Join(a.labelsOf(1), " ")
	if !strings.Contains(got, "nomad:app=worker") || strings.Contains(got, "nomad:app=api") {
		t.Fatalf("labels after resync = %v", got)
	}
	if !metric(reg, `nomad_cilium_operator_labels_applied_total{trigger="resync"} 1`) {
		t.Error("labels_applied_total{trigger=resync} not 1")
	}
	if !metric(reg, `nomad_cilium_operator_label_changes_on_live_endpoint_total 1`) {
		t.Error("label_changes_on_live_endpoint_total not 1")
	}
}

func TestEventInvalidatesCacheAndWakes(t *testing.T) {
	a, n := &fakeAgent{}, &fakeNomad{events: make(chan nomad.AllocEvent)}
	a.add(1, allocA)
	n.set(allocA, map[string]string{"tenant": "acme", "app": "api"}, false)
	o, _ := newOp(t, map[string]string{"NCO_POLL_INTERVAL": "1h", "NCO_RESYNC_INTERVAL": "1h"}, a, n)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go o.Run(ctx)
	waitFor(t, func() bool { return labels.Equal(a.labelsOf(1), wantA) })

	// With hour-long timers only the event can cause the next pass.
	n.set(allocA, map[string]string{"tenant": "acme", "app": "worker"}, false)
	n.events <- nomad.AllocEvent{AllocID: allocA, NodeID: "node-1"}
	waitFor(t, func() bool { return strings.Contains(strings.Join(a.labelsOf(1), " "), "nomad:app=worker") })
}

func TestEventForOtherNodeIsIgnored(t *testing.T) {
	a, n := &fakeAgent{}, &fakeNomad{events: make(chan nomad.AllocEvent)}
	a.add(1, allocA)
	n.set(allocA, map[string]string{"tenant": "acme", "app": "api"}, false)
	o, _ := newOp(t, map[string]string{"NCO_POLL_INTERVAL": "1h", "NCO_RESYNC_INTERVAL": "1h"}, a, n)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go o.Run(ctx)
	waitFor(t, func() bool { return labels.Equal(a.labelsOf(1), wantA) })

	n.mu.Lock()
	calls := n.calls
	n.mu.Unlock()
	n.events <- nomad.AllocEvent{AllocID: allocB, NodeID: "node-2"}
	time.Sleep(50 * time.Millisecond)
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.calls != calls {
		t.Errorf("an event for another node caused %d Nomad calls", n.calls-calls)
	}
}

func TestOrphanIsReportedThenDeletedWhenEnabled(t *testing.T) {
	for _, del := range []bool{false, true} {
		a, n := &fakeAgent{}, &fakeNomad{}
		a.add(1, allocA, wantA...)
		// Nomad does not know allocA.
		env := map[string]string{"NCO_ORPHAN_GRACE": "10m"}
		if del {
			env["NCO_ORPHAN_DELETE"] = "true"
		}
		o, reg := newOp(t, env, a, n)
		now := time.Unix(1_700_000_000, 0)
		o.now = func() time.Time { return now }

		o.Pass(context.Background(), TriggerTick)
		if len(a.deleted) != 0 || metric(reg, `nomad_cilium_operator_orphan_endpoints 1`) {
			t.Fatalf("delete=%v: acted inside the grace period", del)
		}

		now = now.Add(11 * time.Minute)
		o.Pass(context.Background(), TriggerResync) // a resync must not restart the grace period
		if del {
			if len(a.deleted) != 1 {
				t.Fatalf("orphan not deleted")
			}
		} else {
			if len(a.deleted) != 0 {
				t.Fatalf("orphan deleted although deletion is off")
			}
			if !metric(reg, `nomad_cilium_operator_orphan_endpoints 1`) {
				t.Errorf("orphan_endpoints not 1")
			}
		}
	}
}

func TestTerminalAllocIsNotLabelled(t *testing.T) {
	a, n := &fakeAgent{}, &fakeNomad{}
	a.add(1, allocA)
	n.set(allocA, map[string]string{"tenant": "acme", "app": "api"}, true)
	o, _ := newOp(t, nil, a, n)

	o.Pass(context.Background(), TriggerTick)
	if a.patches != 0 {
		t.Errorf("a terminal allocation's endpoint was labelled")
	}
}

func TestForeignEndpointsAreIgnored(t *testing.T) {
	a, n := &fakeAgent{}, &fakeNomad{}
	a.mu.Lock()
	a.eps = map[int64]*cilium.Endpoint{
		7: {ID: 7, Labels: []string{"reserved:host"}},
		8: {ID: 8, AttachmentID: "not-an-alloc:eth0", Labels: []string{labels.Init}},
	}
	a.mu.Unlock()
	o, reg := newOp(t, nil, a, n)

	o.Pass(context.Background(), TriggerTick)
	if a.patches != 0 || n.calls != 0 {
		t.Errorf("foreign endpoints caused patches=%d nomad calls=%d", a.patches, n.calls)
	}
	if !metric(reg, `nomad_cilium_operator_endpoints{state="foreign"} 2`) {
		t.Error("endpoints{state=foreign} not 2")
	}
}

func TestAgentDownIsReported(t *testing.T) {
	a, n := &fakeAgent{listErr: errors.New("dial unix: no such file")}, &fakeNomad{}
	o, reg := newOp(t, nil, a, n)
	o.Pass(context.Background(), TriggerTick)
	if !metric(reg, `nomad_cilium_operator_agent_reachable 0`) {
		t.Error("agent_reachable not 0")
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not reached in time")
}

func TestUntrustedNamespaceGetsOnlyTheMarker(t *testing.T) {
	a, n := &fakeAgent{}, &fakeNomad{}
	a.add(1, allocA)
	a.add(2, allocB)
	// Both jobs claim the same tenant. Only the one in the trusted namespace
	// may.
	n.set(allocA, map[string]string{"tenant": "acme", "app": "api"}, false)
	n.set(allocB, map[string]string{"tenant": "acme", "app": "api"}, false)
	n.mu.Lock()
	b := n.allocs[allocB]
	b.Namespace = "sandbox"
	n.allocs[allocB] = b
	n.mu.Unlock()
	o, reg := newOp(t, map[string]string{"NCO_TRUSTED_NAMESPACES": "default"}, a, n)

	o.Pass(context.Background(), TriggerTick)

	if got := a.labelsOf(1); !labels.Equal(got, wantA) {
		t.Errorf("trusted labels = %v, want %v", got, wantA)
	}
	if got := a.labelsOf(2); !labels.Equal(got, []string{"nomad:untrusted=true"}) {
		t.Errorf("untrusted labels = %v, want only the marker", got)
	}
	if !metric(reg, `nomad_cilium_operator_endpoints{state="untrusted"} 1`) {
		t.Error("endpoints{state=untrusted} not 1")
	}

	patches := a.patches
	o.Pass(context.Background(), TriggerTick)
	if a.patches != patches {
		t.Errorf("the untrusted endpoint is patched again in steady state")
	}
}

func TestUntrustedNamespaceStaysInInitWhenMarkerIsOff(t *testing.T) {
	a, n := &fakeAgent{}, &fakeNomad{}
	a.add(1, allocA)
	n.set(allocA, map[string]string{"tenant": "acme", "app": "api"}, false)
	o, _ := newOp(t, map[string]string{"NCO_TRUSTED_NAMESPACES": "platform", "NCO_UNTRUSTED_LABEL": "off"}, a, n)

	o.Pass(context.Background(), TriggerTick)

	if got := a.labelsOf(1); !labels.Equal(got, []string{labels.Init}) {
		t.Errorf("labels = %v, want only reserved:init", got)
	}
}

func TestAnEndpointThatBecomesUntrustedLosesItsLabels(t *testing.T) {
	a, n := &fakeAgent{}, &fakeNomad{}
	a.add(1, allocA, wantA...) // labelled earlier, e.g. before the setting was turned on
	n.set(allocA, map[string]string{"tenant": "acme", "app": "api"}, false)
	o, _ := newOp(t, map[string]string{"NCO_TRUSTED_NAMESPACES": "platform"}, a, n)

	o.Pass(context.Background(), TriggerTick)

	if got := a.labelsOf(1); !labels.Equal(got, []string{"nomad:untrusted=true"}) {
		t.Errorf("labels = %v, want only the marker", got)
	}
}

// The edge-proxy case: platform jobs have their own namespace, keys and label
// source. An app cannot claim the platform identity, even with the same meta.
func TestProfilesKeepPlatformAndAppLabelsApart(t *testing.T) {
	const allocC = "33333333-3333-3333-3333-333333333333"
	a, n := &fakeAgent{}, &fakeNomad{}
	a.add(1, allocA) // the edge proxy, in the platform namespace
	a.add(2, allocB) // an app that copies the proxy's meta
	a.add(3, allocC) // an app in a namespace no profile lists
	edgeMeta := map[string]string{"role": "edge", "tenant": "acme", "app": "api"}
	n.set(allocA, edgeMeta, false)
	n.set(allocB, edgeMeta, false)
	n.set(allocC, edgeMeta, false)
	n.mu.Lock()
	for id, ns := range map[string]string{allocA: "platform", allocB: "apps", allocC: "default"} {
		x := n.allocs[id]
		x.Namespace = ns
		n.allocs[id] = x
	}
	n.mu.Unlock()
	o, reg := newOp(t, map[string]string{
		"NCO_PROFILES":                            "apps,platform",
		"NCO_PROFILE_APPS_NAMESPACES":             "apps",
		"NCO_PROFILE_PLATFORM_NAMESPACES":         "platform",
		"NCO_PROFILE_PLATFORM_META_KEYS":          "role",
		"NCO_PROFILE_PLATFORM_REQUIRED_KEYS":      "role",
		"NCO_PROFILE_PLATFORM_ALLOWED_VALUES":     "role=edge",
		"NCO_PROFILE_PLATFORM_LABEL_SOURCE":       "platform",
		"NCO_PROFILE_PLATFORM_K8S_NAMESPACE_FROM": "static:platform",
	}, a, n)

	o.Pass(context.Background(), TriggerTick)

	edge := []string{
		"k8s:io.cilium.k8s.policy.cluster=test",
		"k8s:io.kubernetes.pod.namespace=platform",
		"platform:role=edge",
	}
	if got := a.labelsOf(1); !labels.Equal(got, edge) {
		t.Errorf("edge proxy labels = %v, want %v", got, edge)
	}
	if got := a.labelsOf(2); !labels.Equal(got, wantA) {
		t.Errorf("app labels = %v, want %v (no role label, no platform source)", got, wantA)
	}
	if got := a.labelsOf(3); !labels.Equal(got, []string{"nomad:untrusted=true"}) {
		t.Errorf("unlisted namespace labels = %v, want only the marker", got)
	}
	if !metric(reg, `nomad_cilium_operator_endpoints{state="labelled"} 2`) ||
		!metric(reg, `nomad_cilium_operator_endpoints{state="untrusted"} 1`) {
		t.Error("endpoint state metrics are wrong")
	}

	// Steady state: labels of both sources are recognised as the operator's
	// own, so nothing is rewritten.
	patches := a.patches
	o.Pass(context.Background(), TriggerTick)
	if a.patches != patches {
		t.Errorf("steady state patched %d times", a.patches-patches)
	}
}

func TestPlatformProfileRefusesAValueOutsideItsList(t *testing.T) {
	a, n := &fakeAgent{}, &fakeNomad{}
	a.add(1, allocA)
	n.set(allocA, map[string]string{"role": "admin"}, false)
	n.mu.Lock()
	x := n.allocs[allocA]
	x.Namespace = "platform"
	n.allocs[allocA] = x
	n.mu.Unlock()
	o, _ := newOp(t, map[string]string{
		"NCO_PROFILES":                            "platform",
		"NCO_PROFILE_PLATFORM_NAMESPACES":         "platform",
		"NCO_PROFILE_PLATFORM_META_KEYS":          "role",
		"NCO_PROFILE_PLATFORM_REQUIRED_KEYS":      "role",
		"NCO_PROFILE_PLATFORM_ALLOWED_VALUES":     "role=edge",
		"NCO_PROFILE_PLATFORM_K8S_NAMESPACE_FROM": "static:platform",
	}, a, n)

	o.Pass(context.Background(), TriggerTick)
	if got := a.labelsOf(1); !labels.Equal(got, []string{labels.Init}) {
		t.Errorf("labels = %v, want only reserved:init", got)
	}
}

// A value change under a key the endpoint already has: the agent keeps the
// old value unless the key is removed first. Seen when the cluster name was
// changed on a running cluster.
func TestValueChangeOfAnExistingKey(t *testing.T) {
	old := []string{
		"k8s:io.cilium.k8s.policy.cluster=spike",
		"k8s:io.kubernetes.pod.namespace=acme",
		"nomad:app=api",
		"nomad:tenant=acme",
	}
	a, n := &fakeAgent{}, &fakeNomad{}
	a.add(1, allocA, old...)
	n.set(allocA, map[string]string{"tenant": "acme", "app": "api"}, false)
	o, reg := newOp(t, nil, a, n) // NCO_CLUSTER_NAME=test

	o.Pass(context.Background(), TriggerTick)
	if got := a.labelsOf(1); !labels.Equal(got, wantA) {
		t.Fatalf("labels = %v, want %v", got, wantA)
	}

	// And it stays converged: no write loop.
	patches := a.patches
	for i := 0; i < 3; i++ {
		o.Pass(context.Background(), TriggerTick)
	}
	if a.patches != patches {
		t.Errorf("%d more writes after convergence", a.patches-patches)
	}
	if !metric(reg, `nomad_cilium_operator_label_changes_on_live_endpoint_total 1`) {
		t.Error("label_changes_on_live_endpoint_total not 1")
	}
}

func TestValueChangeOfMetaOnAnEndpointInInit(t *testing.T) {
	a, n := &fakeAgent{}, &fakeNomad{}
	// Labelled once with an old value and init never cleared.
	a.add(1, allocA, "k8s:io.cilium.k8s.policy.cluster=test", "k8s:io.kubernetes.pod.namespace=acme",
		"nomad:app=worker", "nomad:tenant=acme", labels.Init)
	n.set(allocA, map[string]string{"tenant": "acme", "app": "api"}, false)
	o, _ := newOp(t, nil, a, n)

	o.Pass(context.Background(), TriggerTick)
	if got := a.labelsOf(1); !labels.Equal(got, wantA) {
		t.Fatalf("labels = %v, want %v", got, wantA)
	}
}
