package policy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/dotlabshq/nomad-cilium-operator/internal/config"
	"github.com/dotlabshq/nomad-cilium-operator/internal/metrics"
	"github.com/dotlabshq/nomad-cilium-operator/internal/nomad"
)

type fakeVars struct {
	vars   map[string]map[string]string
	index  map[string]uint64
	next   uint64
	getErr error
	puts   int
}

func newVars() *fakeVars {
	return &fakeVars{vars: map[string]map[string]string{}, index: map[string]uint64{}, next: 10}
}

func (f *fakeVars) set(path, policy, revision string) {
	f.next++
	f.vars[path] = map[string]string{"policy": policy, "revision": revision}
	f.index[path] = f.next
}

func (f *fakeVars) del(path string) { delete(f.vars, path); delete(f.index, path) }

func (f *fakeVars) list() []nomad.VarMeta {
	var out []nomad.VarMeta
	for p := range f.vars {
		if strings.HasPrefix(p, "net/ack/") {
			continue
		}
		out = append(out, nomad.VarMeta{Path: p, ModifyIndex: f.index[p]})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func (f *fakeVars) ListVars(context.Context, string, string, uint64, time.Duration) ([]nomad.VarMeta, uint64, error) {
	return f.list(), f.next, nil
}

func (f *fakeVars) GetVar(_ context.Context, _, path string) (map[string]string, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	v, ok := f.vars[path]
	if !ok {
		return nil, nomad.ErrNotFound
	}
	return v, nil
}

func (f *fakeVars) PutVar(_ context.Context, _, path string, items map[string]string) error {
	f.puts++
	f.vars[path] = items
	return nil
}

func (f *fakeVars) ack(t *testing.T) Ack {
	t.Helper()
	var a Ack
	if err := json.Unmarshal([]byte(f.vars["net/ack/node-1"]["state"]), &a); err != nil {
		t.Fatalf("ack: %v", err)
	}
	return a
}

func cnp(namespace, name, extra string) string {
	return `{"apiVersion":"cilium.io/v2","kind":"CiliumNetworkPolicy","metadata":{"name":"` + name + `","namespace":"` + namespace + `"},
	 "spec":{"endpointSelector":{},"ingress":[{"fromEndpoints":[{}]` + extra + `}]}}`
}

const ccnp = `{"apiVersion":"cilium.io/v2","kind":"CiliumClusterwideNetworkPolicy","metadata":{"name":"baseline"},
 "spec":{"endpointSelector":{},"egress":[{"toEntities":["host"]}]}}`

func setup(t *testing.T) (*Syncer, *fakeVars, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "policies")
	cfg := config.Policy{
		Dir: dir, VarNamespace: "default",
		NamespacedPath: "net/tenants", ClusterPath: "net/baseline", AckPath: "net/ack",
		DenyFields: []string{"fromEntities", "toEntities", "toCIDR", "toCIDRSet"},
		MaxBytes:   60 * 1024,
	}
	v := newVars()
	return New(cfg, v, "node-1", &metrics.Registry{}, slog.New(slog.NewTextHandler(io.Discard, nil))), v, dir
}

func files(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func sync(t *testing.T, s *Syncer, v *fakeVars) {
	t.Helper()
	if err := s.Sync(context.Background(), v.list(), false); err != nil {
		t.Fatal(err)
	}
}

func TestWritesUpdatesAndRemoves(t *testing.T) {
	s, v, dir := setup(t)
	v.set("net/tenants/acme/web", cnp("acme", "web", ""), "1")
	v.set("net/baseline", ccnp, "7")
	sync(t, s, v)

	got := files(t, dir)
	if len(got) != 2 {
		t.Fatalf("files = %v, want 2", got)
	}
	for _, f := range got {
		if !strings.HasPrefix(f, "nco-") || !strings.HasSuffix(f, ".yaml") {
			t.Errorf("unexpected file name %q", f)
		}
	}
	a := v.ack(t)
	if a.Applied["net/tenants/acme/web"] != "1" || a.Applied["net/baseline"] != "7" || len(a.Rejected) != 0 {
		t.Errorf("ack = %+v", a)
	}

	// An unchanged listing writes nothing, not even the ack.
	puts := v.puts
	sync(t, s, v)
	if v.puts != puts {
		t.Errorf("an unchanged sync wrote the ack again")
	}

	// Two policies in one variable, then back to one.
	v.set("net/tenants/acme/web", "["+cnp("acme", "web", "")+","+cnp("acme", "web-2", "")+"]", "2")
	sync(t, s, v)
	if n := len(files(t, dir)); n != 3 {
		t.Fatalf("files = %d, want 3", n)
	}
	v.set("net/tenants/acme/web", cnp("acme", "web", ""), "3")
	sync(t, s, v)
	if n := len(files(t, dir)); n != 2 {
		t.Fatalf("files = %d, want 2 after the document shrank", n)
	}
	if v.ack(t).Applied["net/tenants/acme/web"] != "3" {
		t.Errorf("ack revision not 3")
	}

	// The variable is deleted: its file goes, the other stays.
	v.del("net/tenants/acme/web")
	sync(t, s, v)
	got = files(t, dir)
	if len(got) != 1 || !strings.Contains(got[0], "baseline") {
		t.Fatalf("files = %v, want only the baseline", got)
	}
}

func TestRejectedContentKeepsThePreviousVersion(t *testing.T) {
	s, v, dir := setup(t)
	v.set("net/tenants/acme/web", cnp("acme", "web", ""), "1")
	sync(t, s, v)
	before, _ := os.ReadFile(filepath.Join(dir, files(t, dir)[0]))

	// The new revision claims another tenant's namespace.
	v.set("net/tenants/acme/web", cnp("globex", "web", ""), "2")
	sync(t, s, v)

	after, _ := os.ReadFile(filepath.Join(dir, files(t, dir)[0]))
	if string(before) != string(after) {
		t.Error("the rejected content replaced the file")
	}
	a := v.ack(t)
	if a.Applied["net/tenants/acme/web"] != "1" || !strings.Contains(a.Rejected["net/tenants/acme/web"], "namespace") {
		t.Errorf("ack = %+v", a)
	}
}

func TestRejectedContentKeepsThePreviousVersionAcrossARestart(t *testing.T) {
	s, v, dir := setup(t)
	v.set("net/tenants/acme/web", cnp("acme", "web", ""), "1")
	sync(t, s, v)
	v.set("net/tenants/acme/web", "not json", "2")

	// A new process: nothing in memory, the old file on disk.
	s2 := New(s.cfg, v, "node-1", &metrics.Registry{}, s.log)
	if err := s2.Sync(context.Background(), v.list(), true); err != nil {
		t.Fatal(err)
	}
	if n := len(files(t, dir)); n != 1 {
		t.Fatalf("files = %d, want the previous version kept", n)
	}
}

func TestLeftoverAndForeignFiles(t *testing.T) {
	s, v, dir := setup(t)
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "nco-old-deadbeef-1.yaml"), []byte("{}"), 0o644)
	os.WriteFile(filepath.Join(dir, "nco-net_tenants_acme_web-5b896268-1.yaml"), []byte("{}"), 0o644) // a name from an older version
	os.WriteFile(filepath.Join(dir, "hand-written.yaml"), []byte("{}"), 0o644)
	v.set("net/baseline", ccnp, "1")
	sync(t, s, v)

	got := strings.Join(files(t, dir), " ")
	if strings.Contains(got, "nco-old") {
		t.Errorf("a leftover operator file was kept: %s", got)
	}
	if !strings.Contains(got, "hand-written.yaml") {
		t.Errorf("a file the operator does not own was removed: %s", got)
	}
}

func TestNothingIsDeletedOnAPartialRead(t *testing.T) {
	s, v, dir := setup(t)
	v.set("net/tenants/acme/web", cnp("acme", "web", ""), "1")
	sync(t, s, v)

	v.set("net/tenants/acme/web", cnp("acme", "web", ""), "2")
	v.getErr = errors.New("nomad is down")
	if err := s.Sync(context.Background(), v.list(), false); err == nil {
		t.Fatal("a failed read did not return an error")
	}
	if n := len(files(t, dir)); n != 1 {
		t.Fatalf("files = %d, want 1", n)
	}
}

func TestVerifyRestoresATamperedFile(t *testing.T) {
	s, v, dir := setup(t)
	v.set("net/baseline", ccnp, "1")
	sync(t, s, v)
	f := filepath.Join(dir, files(t, dir)[0])
	good, _ := os.ReadFile(f)
	os.WriteFile(f, []byte("{}"), 0o644)

	if err := s.Sync(context.Background(), v.list(), true); err != nil {
		t.Fatal(err)
	}
	if now, _ := os.ReadFile(f); string(now) != string(good) {
		t.Error("the verify pass did not restore the file")
	}
}

func TestPathsOutsideThePolicyPathsAreIgnored(t *testing.T) {
	s, v, dir := setup(t)
	v.set("net/other/thing", ccnp, "1")
	v.set("net/tenants/Not_A_Namespace/x", cnp("acme", "x", ""), "1")
	sync(t, s, v)
	if n := len(files(t, dir)); n != 0 {
		t.Fatalf("files = %v", files(t, dir))
	}
}

func TestValidate(t *testing.T) {
	deny := []string{"fromEntities", "toEntities", "toCIDRSet"}
	tests := []struct {
		name, doc, kind, ns, wantErr string
	}{
		{"namespaced ok", cnp("acme", "a", ""), kindNamespaced, "acme", ""},
		{"array ok", "[" + cnp("acme", "a", "") + "," + cnp("acme", "b", "") + "]", kindNamespaced, "acme", ""},
		{"empty", "", kindNamespaced, "acme", `no "policy" item`},
		{"not json", "kind: CiliumNetworkPolicy", kindNamespaced, "acme", "not valid JSON"},
		{"two values", cnp("acme", "a", "") + cnp("acme", "b", ""), kindNamespaced, "acme", "use an array"},
		{"empty array", "[]", kindNamespaced, "acme", "no policy"},
		{"other namespace", cnp("globex", "a", ""), kindNamespaced, "acme", `metadata.namespace must be "acme"`},
		{"no namespace", strings.Replace(cnp("acme", "a", ""), `,"namespace":"acme"`, "", 1), kindNamespaced, "acme", "metadata.namespace must be"},
		{"clusterwide under a namespaced path", ccnp, kindNamespaced, "acme", "kind must be CiliumNetworkPolicy"},
		{"denied field", cnp("acme", "a", `,"fromEntities":["world"]`), kindNamespaced, "acme", `"fromEntities" is not allowed`},
		{"denied field nested in specs", `{"apiVersion":"cilium.io/v2","kind":"CiliumNetworkPolicy","metadata":{"name":"a","namespace":"acme"},
		  "specs":[{"endpointSelector":{},"egress":[{"toCIDRSet":[{"cidr":"0.0.0.0/0"}]}]}]}`, kindNamespaced, "acme", `"toCIDRSet" is not allowed`},
		{"duplicate name", "[" + cnp("acme", "a", "") + "," + cnp("acme", "a", "") + "]", kindNamespaced, "acme", "used twice"},
		{"no name", strings.Replace(cnp("acme", "a", ""), `"name":"a",`, "", 1), kindNamespaced, "acme", "metadata.name is missing"},
		{"wrong apiVersion", strings.Replace(cnp("acme", "a", ""), "cilium.io/v2", "v1", 1), kindNamespaced, "acme", "apiVersion"},
		{"no spec", `{"apiVersion":"cilium.io/v2","kind":"CiliumNetworkPolicy","metadata":{"name":"a","namespace":"acme"}}`, kindNamespaced, "acme", "spec is missing"},
		{"clusterwide ok, deny list does not apply", ccnp, kindClusterwide, "", ""},
		{"namespaced under the clusterwide path", cnp("acme", "a", ""), kindClusterwide, "", ""},
		{"clusterwide with a namespace", strings.Replace(ccnp, `"name":"baseline"`, `"name":"baseline","namespace":"acme"`, 1), kindClusterwide, "", "has no namespace"},
		{"another kind", strings.Replace(ccnp, "CiliumClusterwideNetworkPolicy", "NetworkPolicy", 1), kindClusterwide, "", "kind must be"},
		{"too large", cnp("acme", "a", "") + strings.Repeat(" ", 70*1024), kindNamespaced, "acme", "larger than"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := Validate([]byte(tt.doc), tt.kind, tt.ns, deny, 60*1024)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				for _, o := range out {
					var m map[string]any
					if json.Unmarshal(o, &m) != nil || m["kind"] == nil {
						t.Errorf("output is not one JSON policy: %s", o)
					}
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want one containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestFileNamesAreValidPolicyNames(t *testing.T) {
	// The agent refuses a policy file whose name is not a lowercase RFC 1123
	// subdomain.
	valid := regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)
	paths := []string{
		"net/tenants/acme/web", "net/tenants/acme_web", "Net/Tenants/ACME/Web", "../../etc/passwd",
		"a/b c/d", "___", "net/tenants/acme/" + strings.Repeat("x", 300),
	}
	seen := map[string]string{}
	for _, p := range paths {
		name := fileBase(p) + "-1.yaml"
		if !valid.MatchString(name) || len(name) > 253 {
			t.Errorf("%q gives the invalid file name %q", p, name)
		}
		if other, dup := seen[name]; dup {
			t.Errorf("%q and %q share the file name %q", p, other, name)
		}
		seen[name] = p
	}
}
