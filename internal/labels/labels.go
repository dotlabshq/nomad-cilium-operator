// Package labels computes the Cilium labels an endpoint should carry from the
// Nomad allocation it belongs to.
package labels

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/dotlabshq/nomad-cilium-operator/internal/config"
)

const (
	// K8sNamespace and K8sCluster are the two labels Cilium's policy selectors
	// require implicitly, also when the agent runs without Kubernetes.
	K8sNamespace = "k8s:io.kubernetes.pod.namespace"
	K8sCluster   = "k8s:io.cilium.k8s.policy.cluster"

	// Init is the label of an endpoint that has no identity labels yet.
	Init = "reserved:init"
)

var (
	// A Kubernetes label value: at most 63 characters, alphanumeric at both
	// ends, with dashes, underscores and dots inside.
	valueRE = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9_.-]{0,61}[A-Za-z0-9])?$`)
	// A Kubernetes namespace name (DNS-1123 label).
	namespaceRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	// A meta key we accept as a label key.
	keyRE = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9_./-]{0,251}[A-Za-z0-9])?$`)
)

// Alloc is the part of a Nomad allocation the label computation needs.
type Alloc struct {
	ID        string
	Namespace string
	JobID     string
	TaskGroup string
	JobMeta   map[string]string
	GroupMeta map[string]string
}

// Desired returns the labels the allocation's endpoint should carry, sorted,
// in Cilium's "source:key=value" form. It returns an error when the endpoint
// must not be labelled: a required key is missing, or a value is not valid.
// An endpoint that is not labelled keeps reserved:init, which default-deny
// policy treats as "no access".
func Desired(c *config.Config, a Alloc) ([]string, error) {
	meta := Meta(c, a)

	for _, k := range c.RequiredKeys {
		if meta[k] == "" {
			return nil, fmt.Errorf("required meta key %q is missing", k)
		}
	}

	var out []string
	for k, v := range meta {
		if !selected(c, k) {
			continue
		}
		if !keyRE.MatchString(k) {
			return nil, fmt.Errorf("meta key %q cannot be a label key", k)
		}
		if !valueRE.MatchString(v) {
			return nil, fmt.Errorf("meta key %q: value is not a valid label value", k)
		}
		if allowed, ok := c.AllowedValues[k]; ok && !contains(allowed, v) {
			return nil, fmt.Errorf("meta key %q: value is not in the allowed list", k)
		}
		out = append(out, fmt.Sprintf("%s:%s=%s", c.LabelSource, k, v))
	}

	if c.BuiltinLabels {
		for k, v := range map[string]string{
			"nomad.job-id":     a.JobID,
			"nomad.namespace":  a.Namespace,
			"nomad.task-group": a.TaskGroup,
		} {
			// Job and group names are free text in Nomad. A value that cannot
			// be a label is skipped, not fatal: these labels are informative.
			if valueRE.MatchString(v) {
				out = append(out, fmt.Sprintf("%s:%s=%s", c.LabelSource, k, v))
			}
		}
	}

	if ns := c.K8sNamespaceFrom; ns != "off" {
		var value string
		switch {
		case ns == "nomad-namespace":
			value = a.Namespace
		case strings.HasPrefix(ns, "meta:"):
			value = meta[strings.TrimPrefix(ns, "meta:")]
		case strings.HasPrefix(ns, "static:"):
			value = strings.TrimPrefix(ns, "static:")
		}
		if !namespaceRE.MatchString(value) {
			return nil, fmt.Errorf("namespace label (%s): value is missing or not a valid namespace name", ns)
		}
		if !valueRE.MatchString(c.ClusterName) {
			return nil, fmt.Errorf("cluster name is not a valid label value")
		}
		out = append(out, K8sNamespace+"="+value, K8sCluster+"="+c.ClusterName)
	}

	sort.Strings(out)
	return out, nil
}

// Meta returns the allocation's meta as the rules read it: job meta, group
// meta, or both with the group winning.
func Meta(c *config.Config, a Alloc) map[string]string {
	meta := map[string]string{}
	if c.MetaFromJob {
		for k, v := range a.JobMeta {
			meta[k] = v
		}
	}
	if c.MetaFromGroup {
		for k, v := range a.GroupMeta { // group wins
			meta[k] = v
		}
	}
	return meta
}

// ValidValue reports whether v is a valid label value.
func ValidValue(v string) bool { return valueRE.MatchString(v) }

// Managed returns, sorted, the labels in current that the operator owns: the
// ones with any of its label sources, and the two Kubernetes-shaped labels
// when it writes them. Pass the top-level configuration.
func Managed(c *config.Config, current []string) []string {
	sources := c.Sources()
	k8s := c.WritesK8sLabels()
	var out []string
	for _, l := range current {
		owned := k8s && (strings.HasPrefix(l, K8sNamespace+"=") || strings.HasPrefix(l, K8sCluster+"="))
		for _, src := range sources {
			owned = owned || strings.HasPrefix(l, src+":")
		}
		if owned {
			out = append(out, l)
		}
	}
	sort.Strings(out)
	return out
}

// Key returns the key of a "source:key=value" label, without its source:
// the agent keys labels by this alone.
func Key(label string) string {
	k, _, _ := strings.Cut(label, "=")
	if _, after, ok := strings.Cut(k, ":"); ok {
		return after
	}
	return k
}

// ChangedKeys returns the keys that have and want both carry, with a
// different value or source.
func ChangedKeys(have, want []string) []string {
	cur := map[string]string{}
	for _, l := range have {
		cur[Key(l)] = l
	}
	var out []string
	for _, l := range want {
		if old, ok := cur[Key(l)]; ok && old != l {
			out = append(out, Key(l))
		}
	}
	sort.Strings(out)
	return out
}

// WithoutKeys returns the labels whose key is not in keys.
func WithoutKeys(lbls, keys []string) []string {
	drop := map[string]bool{}
	for _, k := range keys {
		drop[k] = true
	}
	out := []string{}
	for _, l := range lbls {
		if !drop[Key(l)] {
			out = append(out, l)
		}
	}
	return out
}

// HasInit reports whether the endpoint still carries reserved:init.
func HasInit(current []string) bool {
	return contains(current, Init)
}

// Equal compares two sorted label lists.
func Equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func selected(c *config.Config, key string) bool {
	if contains(c.MetaKeys, key) {
		return true
	}
	return c.MetaPrefix != "" && strings.HasPrefix(key, c.MetaPrefix)
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
