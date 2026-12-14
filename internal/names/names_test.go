package names

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dotlabshq/nomad-cilium-operator/internal/cilium"
	"github.com/dotlabshq/nomad-cilium-operator/internal/config"
	"github.com/dotlabshq/nomad-cilium-operator/internal/dnsmsg"
	"github.com/dotlabshq/nomad-cilium-operator/internal/labels"
	"github.com/dotlabshq/nomad-cilium-operator/internal/metrics"
	"github.com/dotlabshq/nomad-cilium-operator/internal/nomad"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func yes() *bool { b := true; return &b }
func no() *bool  { b := false; return &b }

// fakeNomad holds allocations of every node.
type fakeNomad struct {
	mu      sync.Mutex
	allocs  map[string]nomad.Alloc
	index   uint64
	down    bool
	gets    map[string]int
	lists   int
	events  chan nomad.AllocEvent
	getHook func(id string) // runs inside Allocation, unlocked
}

func newFakeNomad() *fakeNomad {
	return &fakeNomad{allocs: map[string]nomad.Alloc{}, gets: map[string]int{}, events: make(chan nomad.AllocEvent, 16)}
}

// put adds or changes an allocation; meta is group meta.
func (f *fakeNomad) put(id, ns, job, addr string, meta map[string]string, mod func(*nomad.Alloc)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.index++
	a := nomad.Alloc{
		Alloc:         labels.Alloc{ID: id, Namespace: ns, JobID: job, TaskGroup: "app", GroupMeta: meta},
		NodeID:        "node-2",
		ClientStatus:  "running",
		DesiredStatus: "run",
		Address:       addr,
		ModifyIndex:   f.index,
	}
	if mod != nil {
		mod(&a)
	}
	a.Terminal = a.ClientStatus == "complete" || a.ClientStatus == "failed" || a.ClientStatus == "lost" ||
		a.DesiredStatus == "stop" || a.DesiredStatus == "evict"
	f.allocs[id] = a
}

func (f *fakeNomad) Allocations(context.Context) ([]nomad.AllocStub, uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lists++
	if f.down {
		return nil, 0, errors.New("nomad is down")
	}
	var out []nomad.AllocStub
	for _, a := range f.allocs {
		out = append(out, nomad.AllocStub{ID: a.ID, Namespace: a.Namespace, NodeID: a.NodeID,
			ClientStatus: a.ClientStatus, DesiredStatus: a.DesiredStatus, ModifyIndex: a.ModifyIndex})
	}
	return out, f.index, nil
}

func (f *fakeNomad) Allocation(_ context.Context, id string) (nomad.Alloc, error) {
	if f.getHook != nil {
		f.getHook(id)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gets[id]++
	if f.down {
		return nomad.Alloc{}, errors.New("nomad is down")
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

func (f *fakeNomad) getCount(id string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gets[id]
}

// fakeAgent holds this node's endpoints.
type fakeAgent struct {
	mu    sync.Mutex
	eps   []cilium.Endpoint
	err   error
	calls int
}

func (f *fakeAgent) add(id int64, alloc, ip string, lbls ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	att := ""
	if alloc != "" {
		att = alloc + ":eth0"
	}
	f.eps = append(f.eps, cilium.Endpoint{ID: id, AttachmentID: att, Labels: lbls, Addresses: []netip.Addr{netip.MustParseAddr(ip)}})
}

func (f *fakeAgent) Endpoints(context.Context) ([]cilium.Endpoint, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return append([]cilium.Endpoint(nil), f.eps...), nil
}

func testConfig(t *testing.T, env map[string]string) *config.Config {
	t.Helper()
	base := map[string]string{
		"NCO_META_KEYS":                   "flect.org,flect.scope,flect.svc",
		"NCO_PROFILES":                    "apps,platform",
		"NCO_PROFILE_APPS_NAMESPACES":     "apps",
		"NCO_PROFILE_PLATFORM_NAMESPACES": "platform",
		"NCO_PROFILE_PLATFORM_META_KEYS":  "role",
		"NCO_NAMES_LISTEN":                "10.250.0.53:53",
		"NCO_NAMES_KEY":                   "flect.svc",
		"NCO_NAMES_BOUNDARY_KEYS":         "flect.org,flect.scope",
		"NCO_NAMES_UPSTREAM":              "10.250.0.54:53,10.250.0.55:53",
		"NCO_NAMES_UPSTREAM_TIMEOUT":      "200ms",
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

func meta(org, scope, svc string) map[string]string {
	m := map[string]string{}
	if org != "" {
		m["flect.org"] = org
	}
	if scope != "" {
		m["flect.scope"] = scope
	}
	if svc != "" {
		m["flect.svc"] = svc
	}
	return m
}

// Allocation ids (they must look like Nomad's for cilium.Endpoint.AllocID).
func aid(n int) string { return fmt.Sprintf("00000000-0000-0000-0000-%012d", n) }

type env struct {
	cfg    *config.Config
	nomad  *fakeNomad
	agent  *fakeAgent
	table  *Table
	syncer *Syncer
	askers *Askers
	res    *Resolver
	m      *Metrics
	reg    *metrics.Registry
	sent   []string // upstreams asked, in order
	upErr  map[string]bool
	mu     sync.Mutex
}

func newEnv(t *testing.T, cfgEnv map[string]string) *env {
	t.Helper()
	e := &env{cfg: testConfig(t, cfgEnv), nomad: newFakeNomad(), agent: &fakeAgent{}, reg: &metrics.Registry{}, upErr: map[string]bool{}}
	e.m = NewMetrics(e.reg)
	e.table = NewTable(quiet)
	e.syncer = NewSyncer(e.cfg, e.nomad, e.table, e.m, quiet)
	e.askers = NewAskers(e.agent, e.m, quiet)
	e.res = NewResolver(e.cfg.Names, e.table, e.askers, e.syncer, e.m, quiet)
	e.res.exchange = func(_ context.Context, up netip.AddrPort, msg []byte, tcp bool) ([]byte, error) {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.sent = append(e.sent, up.String())
		if e.upErr[up.String()] {
			return nil, errors.New("timeout")
		}
		q, _ := dnsmsg.Parse(msg)
		// The fake upstream answers every name with 192.0.2.1.
		return dnsmsg.Reply(q, msg, dnsmsg.RcodeSuccess, false, []netip.Addr{netip.MustParseAddr("192.0.2.1")}, 300, 0), nil
	}
	return e
}

// scene is the standard cluster: org "acme" with scopes prod and staging,
// org "globex" with scope prod, a platform job, an untrusted job, and
// several endpoints on this node.
//
//	alloc 1  acme/prod    auth     10.250.1.1  (local endpoint)
//	alloc 2  acme/prod    org      10.250.2.2  (other node)
//	alloc 3  acme/prod    org      10.250.3.3  (other node, second replica)
//	alloc 4  acme/staging org      10.250.1.4  (local endpoint)
//	alloc 5  globex/prod  auth     10.250.1.5  (local endpoint)
//	alloc 6  platform     traefik  10.250.1.6  (local endpoint, no boundary)
//	alloc 7  untrusted ns, claims acme/prod  10.250.1.7 (local endpoint)
//	alloc 8  acme/prod, no flect.svc         10.250.1.8 (local endpoint)
//	         endpoint 9 at 10.250.1.9 is in reserved:init (alloc 9 acme/prod)
func (e *env) scene() {
	n := e.nomad
	n.put(aid(1), "apps", "acme-auth", "10.250.1.1", meta("acme", "prod", "auth"), nil)
	n.put(aid(2), "apps", "acme-org", "10.250.2.2", meta("acme", "prod", "org"), nil)
	n.put(aid(3), "apps", "acme-org", "10.250.3.3", meta("acme", "prod", "org"), nil)
	n.put(aid(4), "apps", "acme-staging-org", "10.250.1.4", meta("acme", "staging", "org"), nil)
	n.put(aid(5), "apps", "globex-auth", "10.250.1.5", meta("globex", "prod", "auth"), nil)
	n.put(aid(6), "platform", "traefik", "10.250.1.6", map[string]string{"role": "edge"}, nil)
	n.put(aid(7), "default", "intruder", "10.250.1.7", meta("acme", "prod", "intruder"), nil)
	n.put(aid(8), "apps", "acme-worker", "10.250.1.8", meta("acme", "prod", ""), nil)
	n.put(aid(9), "apps", "acme-new", "10.250.1.9", meta("acme", "prod", "new"), nil)
	a := e.agent
	for _, i := range []int{1, 4, 5, 6, 7, 8} {
		a.add(int64(100+i), aid(i), fmt.Sprintf("10.250.1.%d", i), "nomad:x=y")
	}
	a.add(109, aid(9), "10.250.1.9", labels.Init)
	a.add(1, "", "10.0.0.10", "reserved:host")
}

func (e *env) ask(t *testing.T, src, name string, qtype uint16) []byte {
	t.Helper()
	msg, err := dnsmsg.NewQuery(42, name, qtype)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return e.res.Handle(ctx, netip.MustParseAddr(src), msg, false)
}

func ips(t *testing.T, resp []byte) []string {
	t.Helper()
	a, err := dnsmsg.Answers(resp)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, ip := range a {
		out = append(out, ip.String())
	}
	sort.Strings(out)
	return out
}

func rc(resp []byte) string {
	if resp == nil {
		return "no answer"
	}
	return rcodeName(dnsmsg.Rcode(resp))
}

func TestAnswerTable(t *testing.T) {
	e := newEnv(t, nil)
	e.scene()
	e.syncer.Sync(context.Background())

	cases := []struct {
		name   string
		src    string
		q      string
		qtype  uint16
		rcode  string
		answer string // sorted, comma-separated
	}{
		{"a service reaches a name of its scope: every healthy instance, on any node", "10.250.1.1", "org", dnsmsg.TypeA, "noerror", "10.250.2.2,10.250.3.3"},
		{"case does not matter", "10.250.1.1", "ORG.", dnsmsg.TypeA, "noerror", "10.250.2.2,10.250.3.3"},
		{"another scope of the same org gets its own org", "10.250.1.4", "org", dnsmsg.TypeA, "noerror", "10.250.1.4"},
		{"another org has no org: NXDOMAIN", "10.250.1.5", "org", dnsmsg.TypeA, "nxdomain", ""},
		{"a name of another org is not visible", "10.250.1.1", "auth", dnsmsg.TypeA, "noerror", "10.250.1.1"},
		{"no such name in the scope", "10.250.1.1", "billing", dnsmsg.TypeA, "nxdomain", ""},
		{"AAAA for a known name: empty, at once", "10.250.1.1", "org", dnsmsg.TypeAAAA, "noerror", ""},
		{"AAAA for an unknown name", "10.250.1.1", "billing", dnsmsg.TypeAAAA, "nxdomain", ""},
		{"an asker without a name of its own still resolves", "10.250.1.8", "org", dnsmsg.TypeA, "noerror", "10.250.2.2,10.250.3.3"},
		{"an untrusted job claiming the boundary is refused", "10.250.1.7", "org", dnsmsg.TypeA, "refused", ""},
		{"an untrusted job's name is never answered", "10.250.1.1", "intruder", dnsmsg.TypeA, "nxdomain", ""},
		{"a platform job (no boundary) is refused", "10.250.1.6", "org", dnsmsg.TypeA, "refused", ""},
		{"an endpoint in reserved:init is refused", "10.250.1.9", "org", dnsmsg.TypeA, "refused", ""},
		{"the host is refused", "10.0.0.10", "org", dnsmsg.TypeA, "refused", ""},
		{"an unknown address is refused", "10.250.9.9", "org", dnsmsg.TypeA, "refused", ""},
		{"a public name is forwarded", "10.250.1.1", "api.stripe.com", dnsmsg.TypeA, "noerror", "192.0.2.1"},
		{"a platform job's public name is forwarded", "10.250.1.6", "letsencrypt.org", dnsmsg.TypeA, "noerror", "192.0.2.1"},
		{"an unknown asker's public name is forwarded", "10.250.9.9", "example.com", dnsmsg.TypeA, "noerror", "192.0.2.1"},
		{"the probe name from the node itself", "10.250.0.53", "_nco-probe", dnsmsg.TypeA, "noerror", "127.0.0.1"},
		{"the probe name from loopback", "127.0.0.1", "_nco-probe", dnsmsg.TypeA, "noerror", "127.0.0.1"},
		{"the probe name from an endpoint is just a name", "10.250.1.1", "_nco-probe", dnsmsg.TypeA, "nxdomain", ""},
	}
	for _, c := range cases {
		resp := e.ask(t, c.src, c.q, c.qtype)
		if got := rc(resp); got != c.rcode {
			t.Errorf("%s: rcode %s, want %s", c.name, got, c.rcode)
			continue
		}
		if got := strings.Join(ips(t, resp), ","); got != c.answer {
			t.Errorf("%s: answer %q, want %q", c.name, got, c.answer)
		}
	}

	// TTL and the authoritative flag on internal answers.
	resp := e.ask(t, "10.250.1.1", "org", dnsmsg.TypeA)
	if ttls := dnsmsg.TTLs(resp); len(ttls) != 2 || ttls[0] != 5 {
		t.Errorf("ttls = %v", ttls)
	}
	if resp[2]&0x04 == 0 {
		t.Error("internal answer is not authoritative")
	}
	// A single-label name is never forwarded.
	e.mu.Lock()
	forwarded := len(e.sent)
	e.mu.Unlock()
	if forwarded != 3 {
		t.Errorf("%d questions forwarded, want the 3 public ones", forwarded)
	}
}

func TestOrderIsShuffled(t *testing.T) {
	e := newEnv(t, nil)
	e.scene()
	for i := 10; i < 20; i++ {
		e.nomad.put(aid(i), "apps", "acme-org", fmt.Sprintf("10.250.4.%d", i), meta("acme", "prod", "org"), nil)
	}
	e.syncer.Sync(context.Background())
	firsts := map[string]bool{}
	for i := 0; i < 50; i++ {
		a, _ := dnsmsg.Answers(e.ask(t, "10.250.1.1", "org", dnsmsg.TypeA))
		firsts[a[0].String()] = true
	}
	if len(firsts) < 3 {
		t.Errorf("the first answer was one of only %d addresses in 50 questions", len(firsts))
	}
}

func TestHealth(t *testing.T) {
	e := newEnv(t, nil)
	e.scene()
	n := e.nomad
	// A rolling deploy of "org": the old instance is healthy, the new one is
	// starting, a third was marked unhealthy, a fourth is pending.
	n.put(aid(2), "apps", "acme-org", "10.250.2.2", meta("acme", "prod", "org"), func(a *nomad.Alloc) { a.DeploymentID = "d1"; a.Healthy = yes() })
	n.put(aid(3), "apps", "acme-org", "10.250.3.3", meta("acme", "prod", "org"), func(a *nomad.Alloc) { a.DeploymentID = "d2" })
	n.put(aid(10), "apps", "acme-org", "10.250.3.10", meta("acme", "prod", "org"), func(a *nomad.Alloc) { a.DeploymentID = "d2"; a.Healthy = no() })
	n.put(aid(11), "apps", "acme-org", "10.250.3.11", meta("acme", "prod", "org"), func(a *nomad.Alloc) { a.ClientStatus = "pending" })
	n.put(aid(12), "apps", "acme-org", "", meta("acme", "prod", "org"), nil) // no address yet
	e.syncer.Sync(context.Background())

	if got := strings.Join(ips(t, e.ask(t, "10.250.1.1", "org", dnsmsg.TypeA)), ","); got != "10.250.2.2" {
		t.Errorf("during the deploy: %q, want only the healthy instance", got)
	}

	// The old one stops (its stop is an event): the starting one is answered
	// rather than nothing.
	n.put(aid(2), "apps", "acme-org", "10.250.2.2", meta("acme", "prod", "org"), func(a *nomad.Alloc) { a.DesiredStatus = "stop" })
	e.syncer.onEvent(nomad.AllocEvent{AllocID: aid(2), Namespace: "apps", ClientStatus: "running", DesiredStatus: "stop", ModifyIndex: n.index})
	if got := strings.Join(ips(t, e.ask(t, "10.250.1.1", "org", dnsmsg.TypeA)), ","); got != "10.250.3.3" {
		t.Errorf("after the old one stopped: %q, want the starting one", got)
	}

	// An allocation outside any deployment (a reschedule) counts as ready.
	n.put(aid(13), "apps", "acme-org", "10.250.3.13", meta("acme", "prod", "org"), nil)
	e.syncer.Sync(context.Background())
	if got := strings.Join(ips(t, e.ask(t, "10.250.1.1", "org", dnsmsg.TypeA)), ","); got != "10.250.3.13" {
		t.Errorf("with a ready instance outside deployments: %q", got)
	}
}

func TestFreshAskerIsReadFromNomad(t *testing.T) {
	e := newEnv(t, nil)
	e.scene()
	e.syncer.Sync(context.Background())
	// A new allocation starts and asks before any event or sync saw it.
	e.nomad.put(aid(20), "apps", "acme-fresh", "10.250.1.20", meta("acme", "prod", "fresh"), nil)
	e.agent.add(120, aid(20), "10.250.1.20", "nomad:x=y")
	time.Sleep(missRefresh) // the asker map may refresh on a miss
	resp := e.ask(t, "10.250.1.20", "org", dnsmsg.TypeA)
	if rc(resp) != "noerror" || len(ips(t, resp)) != 2 {
		t.Errorf("fresh asker: %s %v", rc(resp), ips(t, resp))
	}
	if e.nomad.getCount(aid(20)) != 1 {
		t.Errorf("fresh asker read %d times", e.nomad.getCount(aid(20)))
	}
	e.ask(t, "10.250.1.20", "org", dnsmsg.TypeA)
	if e.nomad.getCount(aid(20)) != 1 {
		t.Error("a known asker is read from Nomad again")
	}

	// An endpoint whose allocation Nomad does not know is refused, and
	// Nomad is asked once, not per question.
	e.agent.add(121, aid(21), "10.250.1.21", "nomad:x=y")
	time.Sleep(missRefresh)
	for i := 0; i < 3; i++ {
		if got := rc(e.ask(t, "10.250.1.21", "org", dnsmsg.TypeA)); got != "refused" {
			t.Errorf("unknown allocation: %s", got)
		}
	}
	if e.nomad.getCount(aid(21)) != 1 {
		t.Errorf("unknown allocation read %d times", e.nomad.getCount(aid(21)))
	}
}

func TestConcurrentFreshAskersShareOneRead(t *testing.T) {
	e := newEnv(t, nil)
	e.scene()
	e.syncer.Sync(context.Background())
	e.nomad.put(aid(22), "apps", "acme-fresh", "10.250.1.22", meta("acme", "prod", "fresh"), nil)
	e.agent.add(122, aid(22), "10.250.1.22", "nomad:x=y")
	gate := make(chan struct{})
	e.nomad.getHook = func(string) { <-gate }
	time.Sleep(missRefresh)
	var wg sync.WaitGroup
	results := make(chan string, 10)
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); results <- rc(e.ask(t, "10.250.1.22", "org", dnsmsg.TypeA)) }()
	}
	time.Sleep(50 * time.Millisecond)
	close(gate)
	wg.Wait()
	close(results)
	for r := range results {
		if r != "noerror" {
			t.Errorf("result %s", r)
		}
	}
	if e.nomad.getCount(aid(22)) != 1 {
		t.Errorf("%d reads for one fresh asker", e.nomad.getCount(aid(22)))
	}
}

func TestFailures(t *testing.T) {
	e := newEnv(t, nil)
	e.scene()

	// Before the table was ever filled: SERVFAIL, never NXDOMAIN.
	e.syncer.table.Upsert(NewInstance(e.cfg, e.nomad.allocs[aid(1)])) // the asker is known
	if got := rc(e.ask(t, "10.250.1.1", "org", dnsmsg.TypeA)); got != "servfail" {
		t.Errorf("empty table: %s", got)
	}
	if got := rc(e.ask(t, "127.0.0.1", "_nco-probe", dnsmsg.TypeA)); got != "servfail" {
		t.Errorf("probe on an empty table: %s", got)
	}

	e.syncer.Sync(context.Background())

	// Nomad goes down: the last table keeps answering, and it says stale.
	e.nomad.mu.Lock()
	e.nomad.down = true
	e.nomad.mu.Unlock()
	e.syncer.Sync(context.Background())
	if got := strings.Join(ips(t, e.ask(t, "10.250.1.1", "org", dnsmsg.TypeA)), ","); got != "10.250.2.2,10.250.3.3" {
		t.Errorf("Nomad down: %q", got)
	}
	if _, stale := e.table.Age(); !stale {
		t.Error("the table is not marked stale")
	}
	// A new asker cannot be checked while Nomad is down: SERVFAIL, so that
	// the client retries rather than believing a "no".
	e.agent.add(130, aid(30), "10.250.1.30", "nomad:x=y")
	time.Sleep(missRefresh)
	if got := rc(e.ask(t, "10.250.1.30", "org", dnsmsg.TypeA)); got != "servfail" {
		t.Errorf("unknown asker with Nomad down: %s", got)
	}
	e.nomad.mu.Lock()
	e.nomad.down = false
	e.nomad.mu.Unlock()
	e.syncer.Sync(context.Background())
	if _, stale := e.table.Age(); stale {
		t.Error("still stale after a good sync")
	}

	// The Cilium agent goes down: known askers keep working; an unknown one
	// gets SERVFAIL.
	e.agent.mu.Lock()
	e.agent.err = errors.New("agent down")
	e.agent.mu.Unlock()
	time.Sleep(missRefresh)
	if got := rc(e.ask(t, "10.250.1.1", "org", dnsmsg.TypeA)); got != "noerror" {
		t.Errorf("known asker with the agent down: %s", got)
	}
	if got := rc(e.ask(t, "10.250.8.8", "org", dnsmsg.TypeA)); got != "servfail" {
		t.Errorf("unknown asker with the agent down: %s", got)
	}

	// The first upstream fails: the second answers. Both fail: SERVFAIL.
	e.upErr["10.250.0.54:53"] = true
	if got := rc(e.ask(t, "10.250.1.1", "example.com", dnsmsg.TypeA)); got != "noerror" {
		t.Errorf("first upstream down: %s", got)
	}
	e.upErr["10.250.0.55:53"] = true
	if got := rc(e.ask(t, "10.250.1.1", "example.com", dnsmsg.TypeA)); got != "servfail" {
		t.Errorf("all upstreams down: %s", got)
	}
	// An unparsable message with no upstream: nothing to answer.
	ctx := context.Background()
	if resp := e.res.Handle(ctx, netip.MustParseAddr("10.250.1.1"), []byte{1, 2, 3}, false); resp != nil {
		t.Errorf("garbage answered: % x", resp)
	}
}

func TestConflictBothAnswered(t *testing.T) {
	e := newEnv(t, nil)
	e.scene()
	e.nomad.put(aid(40), "apps", "acme-org-copy", "10.250.4.40", meta("acme", "prod", "org"), nil)
	e.syncer.Sync(context.Background())
	if got := strings.Join(ips(t, e.ask(t, "10.250.1.1", "org", dnsmsg.TypeA)), ","); got != "10.250.2.2,10.250.3.3,10.250.4.40" {
		t.Errorf("conflict: %q", got)
	}
	if e.table.conflictCount.Load() != 1 {
		t.Errorf("conflicts = %d", e.table.conflictCount.Load())
	}
}

func TestSyncAndEvents(t *testing.T) {
	e := newEnv(t, nil)
	e.scene()
	ctx := context.Background()
	e.syncer.Sync(ctx)
	if e.nomad.getCount(aid(7)) != 0 {
		t.Error("an untrusted allocation was read in full")
	}
	before := e.nomad.getCount(aid(2))
	e.syncer.Sync(ctx)
	if e.nomad.getCount(aid(2)) != before {
		t.Error("an unchanged allocation was read again")
	}

	// A stop event removes the instance at once, without a Nomad call.
	e.nomad.put(aid(3), "apps", "acme-org", "10.250.3.3", meta("acme", "prod", "org"), func(a *nomad.Alloc) { a.DesiredStatus = "stop" })
	e.syncer.onEvent(nomad.AllocEvent{AllocID: aid(3), Namespace: "apps", ClientStatus: "running", DesiredStatus: "stop", ModifyIndex: e.nomad.index})
	if got := strings.Join(ips(t, e.ask(t, "10.250.1.1", "org", dnsmsg.TypeA)), ","); got != "10.250.2.2" {
		t.Errorf("after the stop event: %q", got)
	}

	// An event for a new allocation on another node is read and answered.
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go e.syncer.worker(runCtx)
	e.nomad.put(aid(41), "apps", "acme-org", "10.250.5.41", meta("acme", "prod", "org"), nil)
	e.syncer.onEvent(nomad.AllocEvent{AllocID: aid(41), NodeID: "node-3", Namespace: "apps", ClientStatus: "pending", DesiredStatus: "run", ModifyIndex: e.nomad.index})
	deadline := time.Now().Add(2 * time.Second)
	for {
		got := strings.Join(ips(t, e.ask(t, "10.250.1.1", "org", dnsmsg.TypeA)), ",")
		if got == "10.250.2.2,10.250.5.41" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the event's allocation is not answered: %q", got)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// A full list read before the stop event must not bring the stopped
	// allocation back.
	e.table.Replace([]*Instance{NewInstance(e.cfg, nomad.Alloc{Alloc: labels.Alloc{ID: aid(3), Namespace: "apps", JobID: "acme-org",
		GroupMeta: meta("acme", "prod", "org")}, ClientStatus: "running", DesiredStatus: "run", Address: "10.250.3.3", ModifyIndex: 3})}, 3)
	if got := strings.Join(ips(t, e.ask(t, "10.250.1.1", "org", dnsmsg.TypeA)), ","); strings.Contains(got, "10.250.3.3") {
		t.Errorf("an old list brought a stopped allocation back: %q", got)
	}
	// ... and keeps what came in by event after the list's index.
	if got := strings.Join(ips(t, e.ask(t, "10.250.1.1", "org", dnsmsg.TypeA)), ","); !strings.Contains(got, "10.250.5.41") {
		t.Errorf("an old list dropped a newer allocation: %q", got)
	}

	// A meta change (in-place update) moves the instance to its new name.
	e.nomad.put(aid(41), "apps", "acme-org", "10.250.5.41", meta("acme", "prod", "orgs"), nil)
	e.syncer.Sync(ctx)
	if got := strings.Join(ips(t, e.ask(t, "10.250.1.1", "orgs", dnsmsg.TypeA)), ","); got != "10.250.5.41" {
		t.Errorf("after the rename: %q", got)
	}
}

func TestStateFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "names.json")
	e := newEnv(t, map[string]string{"NCO_NAMES_STATE_FILE": file})
	e.scene()
	e.syncer.Sync(context.Background())

	// A restart while Nomad is down: the snapshot answers.
	e2 := newEnv(t, map[string]string{"NCO_NAMES_STATE_FILE": file})
	e2.scene()
	e2.nomad.down = true
	count, err := e2.table.Load(file)
	if err != nil || count != 9 {
		t.Fatalf("loaded %d, %v", count, err)
	}
	if got := strings.Join(ips(t, e2.ask(t, "10.250.1.1", "org", dnsmsg.TypeA)), ","); got != "10.250.2.2,10.250.3.3" {
		t.Errorf("from the snapshot: %q", got)
	}
	if _, stale := e2.table.Age(); !stale {
		t.Error("a snapshot is not marked stale")
	}

	// Too old: ignored.
	e3 := newEnv(t, nil)
	e3.table.now = func() time.Time { return time.Now().Add(2 * SnapshotMaxAge) }
	if n, err := e3.table.Load(file); err == nil || n != 0 || e3.table.Ready() {
		t.Errorf("old snapshot loaded: %d, %v", n, err)
	}
	// Missing: no error, not ready.
	if n, err := NewTable(quiet).Load(filepath.Join(t.TempDir(), "none.json")); err != nil || n != 0 {
		t.Errorf("missing file: %d, %v", n, err)
	}
}

func TestNewInstance(t *testing.T) {
	cfg := testConfig(t, map[string]string{"NCO_META_FROM": "job,group"})
	a := nomad.Alloc{
		Alloc: labels.Alloc{ID: aid(1), Namespace: "apps", JobID: "j",
			JobMeta:   map[string]string{"flect.org": "acme", "flect.scope": "prod", "flect.svc": "job-name"},
			GroupMeta: map[string]string{"flect.svc": "org"}},
		ClientStatus: "running", DesiredStatus: "run", Address: "10.250.1.1",
	}
	in := NewInstance(cfg, a)
	if !in.Trusted || in.Name != "org" || strings.Join(in.Boundary, "/") != "acme/prod" || in.Addr.String() != "10.250.1.1" || in.state() != ready {
		t.Errorf("instance = %+v", in)
	}
	for name, mod := range map[string]func(*nomad.Alloc){
		"untrusted namespace": func(a *nomad.Alloc) { a.Namespace = "other" },
		"invalid name":        func(a *nomad.Alloc) { a.GroupMeta = map[string]string{"flect.svc": "Org_1"} },
		"localhost":           func(a *nomad.Alloc) { a.GroupMeta = map[string]string{"flect.svc": "localhost"} },
		"no scope":            func(a *nomad.Alloc) { a.JobMeta = map[string]string{"flect.org": "acme"} },
		"bad scope value":     func(a *nomad.Alloc) { a.JobMeta = map[string]string{"flect.org": "acme", "flect.scope": "a=b"} },
		"IPv6 only":           func(a *nomad.Alloc) { a.Address = "fd00::1" },
		"stopping":            func(a *nomad.Alloc) { a.DesiredStatus = "stop" },
	} {
		b := a
		mod(&b)
		if s := NewInstance(cfg, b).state(); s != unusable {
			t.Errorf("%s: state %d", name, s)
		}
	}
}

func TestStateFileFollowsEvents(t *testing.T) {
	file := filepath.Join(t.TempDir(), "names.json")
	e := newEnv(t, map[string]string{"NCO_NAMES_STATE_FILE": file, "NCO_NAMES_SYNC_INTERVAL": "1h"})
	e.scene()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go e.syncer.Run(ctx)

	// A rescheduled instance arrives by event only (no full sync for an
	// hour); a restart right after must still know it.
	time.Sleep(100 * time.Millisecond)
	e.nomad.put(aid(50), "apps", "acme-org", "10.250.5.50", meta("acme", "prod", "org"), nil)
	e.nomad.events <- nomad.AllocEvent{AllocID: aid(50), Namespace: "apps", ClientStatus: "running", DesiredStatus: "run", ModifyIndex: e.nomad.index}
	deadline := time.Now().Add(3 * time.Second)
	for {
		restarted := NewTable(quiet)
		restarted.Load(file)
		if in, ok := restarted.Alloc(aid(50)); ok && in.Addr.String() == "10.250.5.50" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the state file does not have the allocation that came by event")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// S4: an asker is answered only from its allocation's own address, while
// the allocation runs.
func TestAskerAddressBinding(t *testing.T) {
	e := newEnv(t, nil)
	e.scene()
	e.syncer.Sync(context.Background())

	// An endpoint whose allocation has another address is refused.
	e.agent.add(130, aid(1), "10.250.1.30", "nomad:x=y")
	time.Sleep(missRefresh)
	if got := rc(e.ask(t, "10.250.1.30", "org", dnsmsg.TypeA)); got != "refused" {
		t.Errorf("address not the allocation's own: %s", got)
	}

	// An allocation that is being stopped, endpoint still there: refused.
	e.nomad.put(aid(8), "apps", "acme-worker", "10.250.1.8", meta("acme", "prod", ""), func(a *nomad.Alloc) { a.DesiredStatus = "stop" })
	e.table.Upsert(NewInstance(e.cfg, e.nomad.allocs[aid(8)]))
	time.Sleep(rereadEvery)
	if got := rc(e.ask(t, "10.250.1.8", "org", dnsmsg.TypeA)); got != "refused" {
		t.Errorf("stopping asker: %s", got)
	}

	// A fresh allocation the table has without an address yet (its first
	// event came before its network): read again, then answered.
	e.nomad.put(aid(31), "apps", "acme-fresh", "", meta("acme", "prod", "fresh"), func(a *nomad.Alloc) { a.ClientStatus = "pending" })
	e.table.Upsert(NewInstance(e.cfg, e.nomad.allocs[aid(31)]))
	e.nomad.put(aid(31), "apps", "acme-fresh", "10.250.1.31", meta("acme", "prod", "fresh"), nil)
	e.agent.add(131, aid(31), "10.250.1.31", "nomad:x=y")
	time.Sleep(missRefresh)
	if got := strings.Join(ips(t, e.ask(t, "10.250.1.31", "org", dnsmsg.TypeA)), ","); got != "10.250.2.2,10.250.3.3" {
		t.Errorf("fresh asker with its address only in Nomad: %q", got)
	}

	// An address reused by a new endpoint of another org while the asker
	// map is a moment old: the old allocation stopped, so the map is read
	// again and the new endpoint gets its own boundary, never the old one.
	e.nomad.put(aid(4), "apps", "acme-staging-org", "10.250.1.4", meta("acme", "staging", "org"), func(a *nomad.Alloc) { a.ClientStatus = "complete" })
	e.syncer.onEvent(nomad.AllocEvent{AllocID: aid(4), Namespace: "apps", ClientStatus: "complete", DesiredStatus: "run", ModifyIndex: e.nomad.index})
	e.nomad.put(aid(32), "apps", "globex-new", "10.250.1.4", meta("globex", "prod", "new"), nil)
	e.agent.mu.Lock()
	for i := range e.agent.eps {
		if e.agent.eps[i].ID == 104 {
			e.agent.eps[i] = cilium.Endpoint{ID: 132, AttachmentID: aid(32) + ":eth0", Labels: []string{"nomad:x=y"},
				Addresses: []netip.Addr{netip.MustParseAddr("10.250.1.4")}}
		}
	}
	e.agent.mu.Unlock()
	time.Sleep(missRefresh)
	if got := strings.Join(ips(t, e.ask(t, "10.250.1.4", "auth", dnsmsg.TypeA)), ","); got != "10.250.1.5" {
		t.Errorf("reused address: %q, want globex's auth", got)
	}
	if got := rc(e.ask(t, "10.250.1.4", "org", dnsmsg.TypeA)); got != "nxdomain" {
		t.Errorf("reused address sees acme's org: %s", got)
	}
}

// S5: a message the parser refuses gets FORMERR and is never forwarded.
func TestMalformedIsNotForwarded(t *testing.T) {
	e := newEnv(t, nil)
	e.scene()
	e.syncer.Sync(context.Background())
	one, _ := dnsmsg.NewQuery(5, "org", dnsmsg.TypeA)
	two := append([]byte(nil), one...)
	two[5] = 2 // two questions, carrying a single-label name
	two = append(two, one[12:]...)
	pointer := append(append(append([]byte(nil), one[:12]...), 0xC0, 0x0C), 0, 1, 0, 1)
	response := append([]byte(nil), one...)
	response[2] |= 0x80
	ctx := context.Background()
	src := netip.MustParseAddr("10.250.1.1")
	for name, msg := range map[string][]byte{"two questions": two, "pointer": pointer, "label too long": append(append([]byte(nil), one[:12]...), 64, 1)} {
		resp := e.res.Handle(ctx, src, msg, false)
		if rc(resp) != "formerr" || dnsmsg.ID(resp) != 5 {
			t.Errorf("%s: %s", name, rc(resp))
		}
	}
	for name, msg := range map[string][]byte{"short": one[:6], "a response": response} {
		if resp := e.res.Handle(ctx, src, msg, false); resp != nil {
			t.Errorf("%s answered: %s", name, rc(resp))
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.sent) != 0 {
		t.Errorf("forwarded: %v", e.sent)
	}
}
