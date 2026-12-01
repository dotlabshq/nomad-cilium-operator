// Package policy keeps the Cilium agent's static policy directory equal to a
// set of Nomad Variables.
//
// Cilium without Kubernetes loads policy from files (--static-cnp-path), and
// every node reads its own directory. Something has to put the same files on
// every node. Here the author writes each policy document into a Nomad
// Variable; the operator on each node validates it, writes it to the
// directory, and reports what it applied.
package policy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/dotlabshq/nomad-cilium-operator/internal/config"
	"github.com/dotlabshq/nomad-cilium-operator/internal/metrics"
	"github.com/dotlabshq/nomad-cilium-operator/internal/nomad"
)

const (
	// Files the operator writes start with this. It never touches other
	// files in the directory.
	filePrefix = "nco-"

	kindNamespaced  = "CiliumNetworkPolicy"
	kindClusterwide = "CiliumClusterwideNetworkPolicy"

	// Item names inside a variable.
	itemPolicy   = "policy"
	itemRevision = "revision"
)

var namespaceRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Vars is the Nomad Variables API the sync uses.
type Vars interface {
	ListVars(ctx context.Context, namespace, prefix string, index uint64, wait time.Duration) ([]nomad.VarMeta, uint64, error)
	GetVar(ctx context.Context, namespace, path string) (map[string]string, error)
	PutVar(ctx context.Context, namespace, path string, items map[string]string) error
}

// Ack is what a node reports after a sync. It is stored as JSON in the item
// "state" of the variable <ack path>/<node id>.
type Ack struct {
	// Applied maps a variable path to the revision that is on disk.
	Applied map[string]string `json:"applied"`
	// Rejected maps a variable path to why its current content was refused.
	// The previous version of that policy, if any, stays on disk.
	Rejected map[string]string `json:"rejected,omitempty"`
}

type applied struct {
	modifyIndex uint64
	revision    string
	base        string   // file name without the "-<n>.yaml" suffix
	files       []string // one file per policy in the document
	rejected    string   // why the current content was refused, or ""
}

// Syncer syncs one node's policy directory.
type Syncer struct {
	cfg    config.Policy
	vars   Vars
	nodeID string
	log    *slog.Logger

	state   map[string]*applied // by variable path
	lastAck string

	m struct {
		docs     metrics.Gauge
		synced   metrics.Gauge
		lastSync metrics.Gauge
		errors   metrics.Counter
		writes   metrics.Counter
	}
}

// New builds a syncer.
func New(cfg config.Policy, vars Vars, nodeID string, reg *metrics.Registry, log *slog.Logger) *Syncer {
	s := &Syncer{cfg: cfg, vars: vars, nodeID: nodeID, log: log, state: map[string]*applied{}}
	const p = "nomad_cilium_operator_policy_"
	s.m.docs = reg.Gauge(p+"documents", "Policy variables by state: applied or rejected.")
	s.m.synced = reg.Gauge(p+"synced", "1 after the policy directory matched the variables at least once since start.")
	s.m.lastSync = reg.Gauge(p+"last_sync_timestamp_seconds", "Unix time of the last successful sync.")
	s.m.errors = reg.Counter(p+"errors_total", "Policy sync errors, by kind.")
	s.m.writes = reg.Counter(p+"file_changes_total", "Policy files written or removed.")
	s.m.synced.Set(0)
	return s
}

// Run syncs until ctx is cancelled. It uses a blocking query, so a change to
// a variable is applied within moments, and it re-checks the files on disk
// every resync interval.
func (s *Syncer) Run(ctx context.Context, resync time.Duration) {
	// One listing covers both paths: their common parent.
	prefix := commonPrefix(s.cfg.NamespacedPath, s.cfg.ClusterPath)
	var index uint64
	backoff := time.Second
	lastFull := time.Time{}

	for ctx.Err() == nil {
		list, newIndex, err := s.vars.ListVars(ctx, s.cfg.VarNamespace, prefix, index, resync)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			s.m.errors.Inc("kind", "nomad")
			s.log.Warn("cannot list policy variables; retrying", "error", err, "retry_in", backoff.String())
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			if backoff < 30*time.Second {
				backoff *= 2
			}
			index = 0 // read again without blocking
			continue
		}
		backoff = time.Second
		if newIndex > 0 {
			index = newIndex
		} else {
			index = 1
		}

		full := time.Since(lastFull) >= resync
		if err := s.Sync(ctx, list, full); err != nil {
			if ctx.Err() == nil {
				s.log.Warn("policy sync incomplete", "error", err)
			}
			index = 0
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
			continue
		}
		if full {
			lastFull = time.Now()
		}
	}
}

// Sync makes the directory match the listed variables. With verify it also
// re-reads every variable and rewrites files that differ on disk.
func (s *Syncer) Sync(ctx context.Context, list []nomad.VarMeta, verify bool) error {
	if err := os.MkdirAll(s.cfg.Dir, 0o755); err != nil {
		s.m.errors.Inc("kind", "disk")
		return err
	}

	wanted := map[string]bool{}
	var firstErr error
	for _, v := range list {
		kind, namespace, ok := s.classify(v.Path)
		if !ok {
			continue // not a policy variable (for example an ack)
		}
		wanted[v.Path] = true
		st := s.state[v.Path]
		if st != nil && st.modifyIndex == v.ModifyIndex && !verify {
			continue
		}

		items, err := s.vars.GetVar(ctx, s.cfg.VarNamespace, v.Path)
		if errors.Is(err, nomad.ErrNotFound) {
			delete(wanted, v.Path) // deleted between the listing and the read
			continue
		}
		if err != nil {
			s.m.errors.Inc("kind", "nomad")
			if firstErr == nil {
				firstErr = err
			}
			continue
		}

		if st == nil {
			st = &applied{base: fileBase(v.Path)}
			s.state[v.Path] = st
		}
		st.modifyIndex = v.ModifyIndex

		docs, err := Validate([]byte(items[itemPolicy]), kind, namespace, s.cfg.DenyFields, s.cfg.MaxBytes)
		if err != nil {
			// Refuse the new content and keep whatever is on disk.
			if st.rejected != err.Error() {
				s.log.Warn("policy rejected; the previous version stays", "variable", v.Path, "reason", err.Error())
			}
			st.rejected = err.Error()
			s.m.errors.Inc("kind", "rejected")
			if len(st.files) == 0 {
				// After a restart: the previous version's files are on disk
				// but not in memory. Adopt them so the sweep keeps them.
				st.files = existing(s.cfg.Dir, st.base)
			}
			continue
		}
		st.rejected = ""

		// One file per policy. Files of policies that left the document are
		// removed by the sweep below.
		files := make([]string, 0, len(docs))
		failed := false
		for i, doc := range docs {
			name := fmt.Sprintf("%s-%d.yaml", st.base, i+1)
			changed, err := writeIfDifferent(s.cfg.Dir, name, doc)
			if err != nil {
				s.m.errors.Inc("kind", "disk")
				if firstErr == nil {
					firstErr = err
				}
				failed = true
				break
			}
			files = append(files, name)
			if changed {
				s.m.writes.Inc()
				s.log.Info("policy written", "variable", v.Path, "file", name, "revision", items[itemRevision])
			}
		}
		if failed {
			st.modifyIndex = 0 // try again on the next sync
			continue
		}
		st.files = files
		st.revision = items[itemRevision]
	}

	// Remove our files whose variable is gone. This also clears files left
	// by an earlier run.
	keep := map[string]bool{}
	for path, st := range s.state {
		if !wanted[path] {
			delete(s.state, path)
			continue
		}
		for _, f := range st.files {
			keep[f] = true
		}
	}
	entries, err := os.ReadDir(s.cfg.Dir)
	if err != nil {
		s.m.errors.Inc("kind", "disk")
		return err
	}
	if firstErr == nil { // never delete on a partial read
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || !strings.HasPrefix(name, filePrefix) || keep[name] {
				continue
			}
			if err := os.Remove(filepath.Join(s.cfg.Dir, name)); err != nil {
				s.m.errors.Inc("kind", "disk")
				firstErr = err
				continue
			}
			s.m.writes.Inc()
			s.log.Info("policy removed", "file", name)
		}
	}

	ok, rejected := 0, 0
	ack := Ack{Applied: map[string]string{}, Rejected: map[string]string{}}
	for path, st := range s.state {
		if st.rejected != "" {
			rejected++
			ack.Rejected[path] = st.rejected
		}
		if len(st.files) > 0 {
			ack.Applied[path] = st.revision
			if st.rejected == "" {
				ok++
			}
		}
	}
	s.m.docs.Set(float64(ok), "state", "applied")
	s.m.docs.Set(float64(rejected), "state", "rejected")

	if firstErr != nil {
		return firstErr
	}
	s.m.synced.Set(1)
	s.m.lastSync.Set(float64(time.Now().Unix()))
	return s.writeAck(ctx, ack)
}

func (s *Syncer) writeAck(ctx context.Context, ack Ack) error {
	if s.cfg.AckPath == "" {
		return nil
	}
	b, err := json.Marshal(ack) // map keys are sorted, so this is stable
	if err != nil {
		return err
	}
	if string(b) == s.lastAck {
		return nil
	}
	if err := s.vars.PutVar(ctx, s.cfg.VarNamespace, s.cfg.AckPath+"/"+s.nodeID, map[string]string{"state": string(b)}); err != nil {
		s.m.errors.Inc("kind", "ack")
		return err
	}
	s.lastAck = string(b)
	return nil
}

// classify says what kind of policy a variable path may hold. For a
// namespaced path the first segment after the configured path is the
// namespace.
func (s *Syncer) classify(path string) (kind, namespace string, ok bool) {
	if p := s.cfg.ClusterPath; p != "" && (path == p || strings.HasPrefix(path, p+"/")) {
		return kindClusterwide, "", true
	}
	if p := s.cfg.NamespacedPath; p != "" && strings.HasPrefix(path, p+"/") {
		ns, _, _ := strings.Cut(strings.TrimPrefix(path, p+"/"), "/")
		if namespaceRE.MatchString(ns) {
			return kindNamespaced, ns, true
		}
	}
	return "", "", false
}

// Validate checks a policy document and returns its policies, one JSON
// document each.
//
// The document is JSON (which is also valid YAML): one policy object or an
// array of them. Under a namespaced path every policy must be a
// CiliumNetworkPolicy in exactly that namespace, and may not use any of the
// denied rule fields. Under the clusterwide path both kinds are accepted.
func Validate(raw []byte, kind, namespace string, denyFields []string, maxBytes int) ([][]byte, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, errors.New(`the variable has no "policy" item`)
	}
	if maxBytes > 0 && len(raw) > maxBytes {
		return nil, fmt.Errorf("the document is larger than %d bytes", maxBytes)
	}
	var one map[string]any
	var many []map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if bytes.TrimSpace(raw)[0] == '[' {
		if err := dec.Decode(&many); err != nil {
			return nil, fmt.Errorf("not valid JSON: %v", err)
		}
	} else {
		if err := dec.Decode(&one); err != nil {
			return nil, fmt.Errorf("not valid JSON: %v", err)
		}
		many = []map[string]any{one}
	}
	if dec.More() {
		return nil, errors.New("more than one JSON value; use an array")
	}
	if len(many) == 0 {
		return nil, errors.New("the document holds no policy")
	}

	names := map[string]bool{}
	for i, p := range many {
		where := fmt.Sprintf("policy %d", i+1)
		if v, _ := p["apiVersion"].(string); v != "cilium.io/v2" {
			return nil, fmt.Errorf("%s: apiVersion must be cilium.io/v2", where)
		}
		k, _ := p["kind"].(string)
		meta, _ := p["metadata"].(map[string]any)
		name, _ := meta["name"].(string)
		if name == "" {
			return nil, fmt.Errorf("%s: metadata.name is missing", where)
		}
		where = fmt.Sprintf("policy %q", name)
		ns, hasNS := meta["namespace"]

		switch kind {
		case kindNamespaced:
			if k != kindNamespaced {
				return nil, fmt.Errorf("%s: kind must be %s here", where, kindNamespaced)
			}
			if s, _ := ns.(string); s != namespace {
				return nil, fmt.Errorf("%s: metadata.namespace must be %q", where, namespace)
			}
			for _, key := range []string{"spec", "specs"} {
				if f := findField(p[key], denyFields); f != "" {
					return nil, fmt.Errorf("%s: the rule field %q is not allowed here", where, f)
				}
			}
		case kindClusterwide:
			switch k {
			case kindClusterwide:
				if hasNS {
					return nil, fmt.Errorf("%s: a clusterwide policy has no namespace", where)
				}
			case kindNamespaced:
				if s, _ := ns.(string); !namespaceRE.MatchString(s) {
					return nil, fmt.Errorf("%s: metadata.namespace is missing or not valid", where)
				}
			default:
				return nil, fmt.Errorf("%s: kind must be %s or %s", where, kindClusterwide, kindNamespaced)
			}
		}
		if p["spec"] == nil && p["specs"] == nil {
			return nil, fmt.Errorf("%s: spec is missing", where)
		}
		id := k + "/" + fmt.Sprint(ns) + "/" + name
		if names[id] {
			return nil, fmt.Errorf("%s: the name is used twice", where)
		}
		names[id] = true
	}

	out := make([][]byte, 0, len(many))
	for _, p := range many {
		b, err := json.MarshalIndent(p, "", "  ")
		if err != nil {
			return nil, err
		}
		out = append(out, append(b, '\n'))
	}
	return out, nil
}

// findField returns the first denied field name used anywhere in v.
func findField(v any, deny []string) string {
	if len(deny) == 0 {
		return ""
	}
	switch t := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			for _, d := range deny {
				if k == d {
					return k
				}
			}
			if f := findField(t[k], deny); f != "" {
				return f
			}
		}
	case []any:
		for _, e := range t {
			if f := findField(e, deny); f != "" {
				return f
			}
		}
	}
	return ""
}

// fileBase maps a variable path to the start of its file names.
//
// The agent takes a policy's name from its file name and refuses names that
// are not lowercase RFC 1123 subdomains, so only [a-z0-9-] is used here. The
// readable part helps a person; the hash keeps two paths from ever sharing a
// file, also when they differ only in case or punctuation.
func fileBase(path string) string {
	sum := sha256.Sum256([]byte(path))
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(path) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	readable := strings.Trim(b.String(), "-")
	if len(readable) > 150 {
		readable = strings.Trim(readable[len(readable)-150:], "-")
	}
	if readable == "" {
		readable = "policy"
	}
	return filePrefix + readable + "-" + hex.EncodeToString(sum[:4])
}

// existing lists the files in dir that belong to one variable.
func existing(dir, base string) []string {
	matches, _ := filepath.Glob(filepath.Join(dir, base+"-*.yaml"))
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		out = append(out, filepath.Base(m))
	}
	return out
}

// writeIfDifferent replaces dir/name with data through a rename, so the agent
// never reads a half-written file. The temporary file has no .yaml suffix.
func writeIfDifferent(dir, name string, data []byte) (bool, error) {
	target := filepath.Join(dir, name)
	if old, err := os.ReadFile(target); err == nil && bytes.Equal(old, data) {
		return false, nil
	}
	tmp, err := os.CreateTemp(dir, ".nco-tmp-*")
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return false, err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return false, err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	return true, os.Rename(tmp.Name(), target)
}

// commonPrefix returns the longest variable path that contains both a and b.
func commonPrefix(a, b string) string {
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	as, bs := strings.Split(a, "/"), strings.Split(b, "/")
	var out []string
	for i := 0; i < len(as) && i < len(bs) && as[i] == bs[i]; i++ {
		out = append(out, as[i])
	}
	return strings.Join(out, "/")
}
