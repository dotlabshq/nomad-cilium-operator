// Package config reads the operator's settings from environment variables.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config is the full runtime configuration. Every field has an environment
// variable; see docs/configuration.md.
type Config struct {
	CiliumSocket string

	NomadAddr      string
	NomadToken     string
	NomadNamespace string
	NomadCACert    string
	NodeID         string

	// Which Nomad meta becomes Cilium labels.
	MetaKeys      []string // exact keys
	MetaPrefix    string   // or every key with this prefix
	MetaFromJob   bool     // read job meta (group meta wins)
	MetaFromGroup bool     // read group meta
	LabelSource   string   // source of the written labels, e.g. "nomad"
	BuiltinLabels bool     // job id, namespace, task group

	RequiredKeys []string // meta keys that must be present and valid
	// Nomad namespaces whose jobs may set labels. Empty: every namespace.
	TrustedNamespaces []string
	// "key=value" written (with LabelSource) on endpoints of allocations from
	// other namespaces, or "" to leave them in reserved:init.
	UntrustedLabel string
	AllowedValues  map[string][]string // meta key -> allowed values

	// Kubernetes-shaped labels Cilium's policy selectors need.
	K8sNamespaceFrom string // "nomad-namespace", "meta:<key>", "static:<value>" or "off"
	ClusterName      string

	PollInterval   time.Duration
	ResyncInterval time.Duration
	Events         bool

	OrphanGrace  time.Duration
	OrphanDelete bool

	MetricsAddr string
	LogLevel    string
}

// Load reads the configuration from the environment and validates it.
func Load() (*Config, error) {
	return FromEnv(os.Getenv, os.ReadFile)
}

// FromEnv builds a Config from the given lookup functions (for tests).
func FromEnv(get func(string) string, readFile func(string) ([]byte, error)) (*Config, error) {
	str := func(k, def string) string {
		if v := strings.TrimSpace(get(k)); v != "" {
			return v
		}
		return def
	}
	var errs []string
	dur := func(k, def string) time.Duration {
		d, err := time.ParseDuration(str(k, def))
		if err != nil || d <= 0 {
			errs = append(errs, fmt.Sprintf("%s: not a positive duration", k))
		}
		return d
	}
	boolean := func(k string, def bool) bool {
		v := str(k, "")
		if v == "" {
			return def
		}
		b, err := strconv.ParseBool(v)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: not a boolean", k))
		}
		return b
	}

	c := &Config{
		CiliumSocket:      str("NCO_CILIUM_SOCKET", "/var/run/cilium/cilium.sock"),
		NomadAddr:         strings.TrimRight(str("NOMAD_ADDR", "http://127.0.0.1:4646"), "/"),
		NomadToken:        str("NOMAD_TOKEN", ""),
		NomadNamespace:    str("NOMAD_NAMESPACE", "*"),
		NomadCACert:       str("NOMAD_CACERT", ""),
		NodeID:            str("NCO_NODE_ID", ""),
		MetaKeys:          list(str("NCO_META_KEYS", "")),
		MetaPrefix:        str("NCO_META_PREFIX", ""),
		LabelSource:       str("NCO_LABEL_SOURCE", "nomad"),
		BuiltinLabels:     boolean("NCO_BUILTIN_LABELS", true),
		RequiredKeys:      list(str("NCO_REQUIRED_KEYS", "")),
		TrustedNamespaces: list(str("NCO_TRUSTED_NAMESPACES", "")),
		UntrustedLabel:    str("NCO_UNTRUSTED_LABEL", "untrusted=true"),
		K8sNamespaceFrom:  str("NCO_K8S_NAMESPACE_FROM", "nomad-namespace"),
		ClusterName:       str("NCO_CLUSTER_NAME", "default"),
		PollInterval:      dur("NCO_POLL_INTERVAL", "1s"),
		ResyncInterval:    dur("NCO_RESYNC_INTERVAL", "5m"),
		Events:            boolean("NCO_EVENTS", true),
		OrphanGrace:       dur("NCO_ORPHAN_GRACE", "10m"),
		OrphanDelete:      boolean("NCO_ORPHAN_DELETE", false),
		MetricsAddr:       str("NCO_METRICS_ADDR", "127.0.0.1:9477"),
		LogLevel:          strings.ToLower(str("NCO_LOG_LEVEL", "info")),
	}
	if c.MetricsAddr == "off" {
		c.MetricsAddr = ""
	}

	if f := str("NCO_NOMAD_TOKEN_FILE", ""); f != "" {
		b, err := readFile(f)
		if err != nil {
			errs = append(errs, "NCO_NOMAD_TOKEN_FILE: cannot read the file")
		} else {
			c.NomadToken = strings.TrimSpace(string(b))
		}
	}

	switch src := str("NCO_META_FROM", "job,group"); src {
	case "job,group", "group,job":
		c.MetaFromJob, c.MetaFromGroup = true, true
	case "group":
		c.MetaFromGroup = true
	case "job":
		c.MetaFromJob = true
	default:
		errs = append(errs, "NCO_META_FROM: use job, group or job,group")
	}

	if c.UntrustedLabel == "off" {
		c.UntrustedLabel = ""
	} else if k, v, ok := strings.Cut(c.UntrustedLabel, "="); !ok || !plain(k) || !plain(v) {
		errs = append(errs, "NCO_UNTRUSTED_LABEL: use key=value with letters, digits, dots and dashes, or off")
	}

	if !validSource(c.LabelSource) {
		errs = append(errs, "NCO_LABEL_SOURCE: use lowercase letters, digits and dashes; reserved, k8s and any are not allowed")
	}

	av, err := parseAllowed(str("NCO_ALLOWED_VALUES", ""))
	if err != nil {
		errs = append(errs, "NCO_ALLOWED_VALUES: "+err.Error())
	}
	c.AllowedValues = av

	ns := c.K8sNamespaceFrom
	switch {
	case ns == "off", ns == "nomad-namespace":
	case strings.HasPrefix(ns, "meta:") && len(ns) > len("meta:"):
	case strings.HasPrefix(ns, "static:") && len(ns) > len("static:"):
	default:
		errs = append(errs, "NCO_K8S_NAMESPACE_FROM: use nomad-namespace, meta:<key>, static:<value> or off")
	}

	if len(errs) > 0 {
		return nil, fmt.Errorf("invalid configuration: %s", strings.Join(errs, "; "))
	}
	return c, nil
}

func list(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// parseAllowed parses "key=a|b;other=x|y".
func parseAllowed(s string) (map[string][]string, error) {
	out := map[string][]string{}
	for _, part := range strings.Split(s, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return nil, fmt.Errorf("%q is not key=a|b", part)
		}
		for _, val := range strings.Split(v, "|") {
			if val = strings.TrimSpace(val); val != "" {
				out[k] = append(out[k], val)
			}
		}
		if len(out[k]) == 0 {
			return nil, fmt.Errorf("%q lists no values", part)
		}
	}
	return out, nil
}

// Trusted reports whether jobs in the Nomad namespace may set labels.
func (c *Config) Trusted(namespace string) bool {
	if len(c.TrustedNamespaces) == 0 {
		return true
	}
	for _, n := range c.TrustedNamespaces {
		if n == namespace {
			return true
		}
	}
	return false
}

func plain(s string) bool {
	if s == "" || len(s) > 63 {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '.') {
			return false
		}
	}
	return true
}

func validSource(s string) bool {
	if s == "" || s == "reserved" || s == "k8s" || s == "any" {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
			return false
		}
	}
	return true
}
