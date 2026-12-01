package labels

import (
	"strings"
	"testing"

	"github.com/dotlabshq/nomad-cilium-operator/internal/config"
)

func cfg(t *testing.T, env map[string]string) *config.Config {
	t.Helper()
	c, err := config.FromEnv(func(k string) string { return env[k] }, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestDesired(t *testing.T) {
	alloc := Alloc{
		ID: "a", Namespace: "prod", JobID: "web", TaskGroup: "app",
		JobMeta:   map[string]string{"tenant": "from-job", "team": "core"},
		GroupMeta: map[string]string{"tenant": "acme", "net.tier": "front"},
	}
	tests := []struct {
		name    string
		env     map[string]string
		alloc   Alloc
		want    string // space-joined, sorted
		wantErr string
	}{
		{
			name:  "defaults: built-in labels and the Nomad namespace",
			alloc: alloc,
			want: "k8s:io.cilium.k8s.policy.cluster=default k8s:io.kubernetes.pod.namespace=prod " +
				"nomad:nomad.job-id=web nomad:nomad.namespace=prod nomad:nomad.task-group=app",
		},
		{
			name:  "exact keys, group wins over job",
			env:   map[string]string{"NCO_META_KEYS": "tenant,team", "NCO_BUILTIN_LABELS": "false", "NCO_K8S_NAMESPACE_FROM": "off"},
			alloc: alloc,
			want:  "nomad:team=core nomad:tenant=acme",
		},
		{
			name:  "group only ignores job meta",
			env:   map[string]string{"NCO_META_KEYS": "tenant,team", "NCO_META_FROM": "group", "NCO_BUILTIN_LABELS": "false", "NCO_K8S_NAMESPACE_FROM": "off"},
			alloc: alloc,
			want:  "nomad:tenant=acme",
		},
		{
			name:  "prefix and a custom source",
			env:   map[string]string{"NCO_META_PREFIX": "net.", "NCO_LABEL_SOURCE": "acme", "NCO_BUILTIN_LABELS": "false", "NCO_K8S_NAMESPACE_FROM": "off"},
			alloc: alloc,
			want:  "acme:net.tier=front",
		},
		{
			name:  "namespace from meta and a cluster name",
			env:   map[string]string{"NCO_META_KEYS": "tenant", "NCO_K8S_NAMESPACE_FROM": "meta:tenant", "NCO_CLUSTER_NAME": "eu", "NCO_BUILTIN_LABELS": "false"},
			alloc: alloc,
			want:  "k8s:io.cilium.k8s.policy.cluster=eu k8s:io.kubernetes.pod.namespace=acme nomad:tenant=acme",
		},
		{
			name:    "required key missing",
			env:     map[string]string{"NCO_REQUIRED_KEYS": "owner"},
			alloc:   alloc,
			wantErr: `required meta key "owner" is missing`,
		},
		{
			name:    "value not in the allowed list",
			env:     map[string]string{"NCO_META_KEYS": "net.tier", "NCO_ALLOWED_VALUES": "net.tier=back|none"},
			alloc:   alloc,
			wantErr: "not in the allowed list",
		},
		{
			name:    "value that cannot be a label",
			env:     map[string]string{"NCO_META_KEYS": "tenant"},
			alloc:   Alloc{Namespace: "prod", GroupMeta: map[string]string{"tenant": "a b"}},
			wantErr: "not a valid label value",
		},
		{
			name:    "value longer than 63 characters",
			env:     map[string]string{"NCO_META_KEYS": "tenant"},
			alloc:   Alloc{Namespace: "prod", GroupMeta: map[string]string{"tenant": strings.Repeat("a", 64)}},
			wantErr: "not a valid label value",
		},
		{
			name:    "namespace must be lowercase DNS-1123",
			env:     map[string]string{"NCO_META_KEYS": "tenant", "NCO_K8S_NAMESPACE_FROM": "meta:tenant"},
			alloc:   Alloc{Namespace: "prod", GroupMeta: map[string]string{"tenant": "Acme_1"}},
			wantErr: "not a valid namespace name",
		},
		{
			name:    "namespace meta key missing",
			env:     map[string]string{"NCO_K8S_NAMESPACE_FROM": "meta:tenant"},
			alloc:   Alloc{Namespace: "prod"},
			wantErr: "not a valid namespace name",
		},
		{
			name:  "a job name that cannot be a label is skipped, not fatal",
			env:   map[string]string{"NCO_K8S_NAMESPACE_FROM": "off"},
			alloc: Alloc{Namespace: "prod", JobID: "web/periodic 1", TaskGroup: "app"},
			want:  "nomad:nomad.namespace=prod nomad:nomad.task-group=app",
		},
		{
			name:    "a value cannot inject a second label",
			env:     map[string]string{"NCO_META_KEYS": "tenant"},
			alloc:   Alloc{Namespace: "prod", GroupMeta: map[string]string{"tenant": "a=b"}},
			wantErr: "not a valid label value",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Desired(cfg(t, tt.env), tt.alloc)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want one containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if s := strings.Join(got, " "); s != tt.want {
				t.Errorf("labels =\n  %s\nwant\n  %s", s, tt.want)
			}
		})
	}
}

func TestManaged(t *testing.T) {
	c := cfg(t, nil)
	got := Managed(c, []string{
		"reserved:init",
		"nomad:tenant=acme",
		"k8s:io.kubernetes.pod.namespace=acme",
		"k8s:io.cilium.k8s.policy.cluster=default",
		"k8s:app=other",
		"container:tenant=evil",
	})
	want := "k8s:io.cilium.k8s.policy.cluster=default k8s:io.kubernetes.pod.namespace=acme nomad:tenant=acme"
	if s := strings.Join(got, " "); s != want {
		t.Errorf("managed = %s, want %s", s, want)
	}
}

func TestChangedKeys(t *testing.T) {
	have := []string{"k8s:io.cilium.k8s.policy.cluster=spike", "nomad:app=api", "nomad:tenant=acme"}
	want := []string{"k8s:io.cilium.k8s.policy.cluster=prod", "nomad:app=api", "platform:tenant=acme", "nomad:new=x"}
	got := ChangedKeys(have, want)
	if strings.Join(got, ",") != "io.cilium.k8s.policy.cluster,tenant" {
		t.Errorf("changed = %v", got)
	}
	rest := WithoutKeys(want, got)
	if strings.Join(rest, ",") != "nomad:app=api,nomad:new=x" {
		t.Errorf("without = %v", rest)
	}
	if Key("k8s:io.kubernetes.pod.namespace=a") != "io.kubernetes.pod.namespace" || Key("reserved:init") != "init" {
		t.Error("Key")
	}
}
