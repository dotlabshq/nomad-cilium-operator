// Package config reads the operator's settings from environment variables.
package config

import (
	"fmt"
	"net/netip"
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

	Policy Policy

	Names Names

	// Profiles give groups of Nomad namespaces their own label rules. When
	// set, only namespaces listed in a profile may set labels.
	Profiles []*Profile
}

// Profile is a set of Nomad namespaces with their own label rules. Rules is
// a copy of the top-level configuration with the profile's overrides
// applied; only the label rule fields differ.
type Profile struct {
	Name       string
	Namespaces []string
	Rules      *Config
}

// Policy configures the optional policy sync: Nomad Variables in, policy
// files for the agent's --static-cnp-path out. It is off unless Dir and at
// least one prefix are set.
type Policy struct {
	Dir            string   // the agent's static policy directory
	VarNamespace   string   // Nomad namespace that holds the variables
	NamespacedPath string   // variables under <this>/<namespace>/... hold namespaced policies
	ClusterPath    string   // variables under <this>/... may hold clusterwide policies
	AckPath        string   // write what was applied to <this>/<node id>; "" for none
	DenyFields     []string // rule fields refused in namespaced policies
	MaxBytes       int
}

// Names configures the optional scoped names resolver (RFC-0023 of Flect).
// It is off unless Listen is set.
type Names struct {
	Listen       netip.AddrPort   // where the resolver listens, UDP and TCP
	Key          string           // the meta key that holds a service's name
	BoundaryKeys []string         // askers and instances must agree on these
	Upstreams    []netip.AddrPort // where every other question goes
	TTL          time.Duration
	// How long one upstream may take before the next is tried.
	UpstreamTimeout time.Duration
	// How often the full allocation list is read (events come in between).
	SyncInterval time.Duration
	// The single-label name the resolver answers for the node itself, so a
	// watchdog can test the internal path.
	ProbeName string
	// File that keeps the last table across restarts; "" for none.
	StateFile string
	// Limits: questions being answered at once and open TCP connections,
	// for the whole listener and per asker (source address).
	MaxInFlight, MaxTCP     int
	AskerInFlight, AskerTCP int
}

// Enabled reports whether the names resolver should run.
func (n Names) Enabled() bool { return n.Listen.IsValid() }

// Enabled reports whether the policy sync should run.
func (p Policy) Enabled() bool {
	return p.Dir != "" && (p.NamespacedPath != "" || p.ClusterPath != "")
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
		LabelSource:       "nomad",
		BuiltinLabels:     true,
		MetaFromJob:       true,
		MetaFromGroup:     true,
		AllowedValues:     map[string][]string{},
		K8sNamespaceFrom:  "nomad-namespace",
		TrustedNamespaces: list(str("NCO_TRUSTED_NAMESPACES", "")),
		UntrustedLabel:    str("NCO_UNTRUSTED_LABEL", "untrusted=true"),
		ClusterName:       str("NCO_CLUSTER_NAME", "default"),
		PollInterval:      dur("NCO_POLL_INTERVAL", "1s"),
		ResyncInterval:    dur("NCO_RESYNC_INTERVAL", "5m"),
		Events:            boolean("NCO_EVENTS", true),
		OrphanGrace:       dur("NCO_ORPHAN_GRACE", "10m"),
		OrphanDelete:      boolean("NCO_ORPHAN_DELETE", false),
		MetricsAddr:       str("NCO_METRICS_ADDR", "127.0.0.1:9477"),
		LogLevel:          strings.ToLower(str("NCO_LOG_LEVEL", "info")),
	}
	c.Policy = Policy{
		Dir:            str("NCO_POLICY_DIR", ""),
		VarNamespace:   str("NCO_POLICY_VAR_NAMESPACE", "default"),
		NamespacedPath: strings.Trim(str("NCO_POLICY_NAMESPACED_PATH", ""), "/"),
		ClusterPath:    strings.Trim(str("NCO_POLICY_CLUSTERWIDE_PATH", ""), "/"),
		AckPath:        strings.Trim(str("NCO_POLICY_ACK_PATH", ""), "/"),
		DenyFields:     list(str("NCO_POLICY_NAMESPACED_DENY_FIELDS", "")),
		MaxBytes:       60 * 1024,
	}
	if p := c.Policy; (p.NamespacedPath != "" || p.ClusterPath != "") && p.Dir == "" {
		errs = append(errs, "NCO_POLICY_DIR: required when a policy path is set")
	} else if p.Dir != "" && !strings.HasPrefix(p.Dir, "/") {
		errs = append(errs, "NCO_POLICY_DIR: use an absolute path")
	} else if p.Dir != "" && p.NamespacedPath == "" && p.ClusterPath == "" {
		errs = append(errs, "NCO_POLICY_DIR: set NCO_POLICY_NAMESPACED_PATH or NCO_POLICY_CLUSTERWIDE_PATH too")
	}
	if p := c.Policy; p.NamespacedPath != "" && p.ClusterPath != "" && overlap(p.NamespacedPath, p.ClusterPath) {
		errs = append(errs, "NCO_POLICY_NAMESPACED_PATH and NCO_POLICY_CLUSTERWIDE_PATH: one must not contain the other")
	}
	if p := c.Policy; p.AckPath != "" && (overlap(p.AckPath, p.NamespacedPath) || overlap(p.AckPath, p.ClusterPath)) {
		errs = append(errs, "NCO_POLICY_ACK_PATH: must be outside the policy paths")
	}

	errs = append(errs, parseNames(str, dur, c)...)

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

	if c.UntrustedLabel == "off" {
		c.UntrustedLabel = ""
	} else if k, v, ok := strings.Cut(c.UntrustedLabel, "="); !ok || !plain(k) || !plain(v) {
		errs = append(errs, "NCO_UNTRUSTED_LABEL: use key=value with letters, digits, dots and dashes, or off")
	}

	errs = append(errs, parseRules(get, "NCO_", c)...)

	if names := list(str("NCO_PROFILES", "")); len(names) > 0 {
		if len(c.TrustedNamespaces) > 0 {
			errs = append(errs, "NCO_TRUSTED_NAMESPACES and NCO_PROFILES: use one of them")
		}
		owner := map[string]string{}
		seen := map[string]bool{}
		for _, name := range names {
			if !profileName(name) || seen[name] {
				errs = append(errs, fmt.Sprintf("NCO_PROFILES: %q is not a valid, unique profile name (a-z, 0-9, _)", name))
				continue
			}
			seen[name] = true
			prefix := "NCO_PROFILE_" + strings.ToUpper(name) + "_"
			rules := *c
			rules.Profiles = nil
			rules.TrustedNamespaces = nil
			pr := &Profile{Name: name, Namespaces: list(str(prefix+"NAMESPACES", "")), Rules: &rules}
			if len(pr.Namespaces) == 0 {
				errs = append(errs, prefix+"NAMESPACES: required")
			}
			for _, ns := range pr.Namespaces {
				if other, dup := owner[ns]; dup {
					errs = append(errs, fmt.Sprintf("%sNAMESPACES: the Nomad namespace %q is already in profile %q", prefix, ns, other))
				}
				owner[ns] = name
			}
			errs = append(errs, parseRules(get, prefix, &rules)...)
			c.Profiles = append(c.Profiles, pr)
		}
	}

	if len(errs) > 0 {
		return nil, fmt.Errorf("invalid configuration: %s", strings.Join(errs, "; "))
	}
	return c, nil
}

// parseRules reads the label rule settings with the given prefix into c.
// A setting that is not set keeps the value c already has.
func parseRules(get func(string) string, prefix string, c *Config) []string {
	var errs []string
	val := func(k string) (string, bool) {
		v := strings.TrimSpace(get(prefix + k))
		return v, v != ""
	}
	if v, ok := val("META_KEYS"); ok {
		c.MetaKeys = list(v)
	}
	if v, ok := val("META_PREFIX"); ok {
		c.MetaPrefix = v
	}
	if v, ok := val("META_FROM"); ok {
		switch v {
		case "job,group", "group,job":
			c.MetaFromJob, c.MetaFromGroup = true, true
		case "group":
			c.MetaFromJob, c.MetaFromGroup = false, true
		case "job":
			c.MetaFromJob, c.MetaFromGroup = true, false
		default:
			errs = append(errs, prefix+"META_FROM: use job, group or job,group")
		}
	}
	if v, ok := val("LABEL_SOURCE"); ok {
		c.LabelSource = v
		if !validSource(v) {
			errs = append(errs, prefix+"LABEL_SOURCE: use lowercase letters, digits and dashes; reserved, k8s and any are not allowed")
		}
	}
	if v, ok := val("BUILTIN_LABELS"); ok {
		b, err := strconv.ParseBool(v)
		if err != nil {
			errs = append(errs, prefix+"BUILTIN_LABELS: not a boolean")
		}
		c.BuiltinLabels = b
	}
	if v, ok := val("REQUIRED_KEYS"); ok {
		c.RequiredKeys = list(v)
	}
	if v, ok := val("ALLOWED_VALUES"); ok {
		av, err := parseAllowed(v)
		if err != nil {
			errs = append(errs, prefix+"ALLOWED_VALUES: "+err.Error())
		}
		c.AllowedValues = av
	}
	if v, ok := val("K8S_NAMESPACE_FROM"); ok {
		c.K8sNamespaceFrom = v
		switch {
		case v == "off", v == "nomad-namespace":
		case strings.HasPrefix(v, "meta:") && len(v) > len("meta:"):
		case strings.HasPrefix(v, "static:") && len(v) > len("static:"):
		default:
			errs = append(errs, prefix+"K8S_NAMESPACE_FROM: use nomad-namespace, meta:<key>, static:<value> or off")
		}
	}
	return errs
}

func parseNames(str func(k, def string) string, dur func(k, def string) time.Duration, c *Config) []string {
	var errs []string
	n := &c.Names
	n.TTL = dur("NCO_NAMES_TTL", "5s")
	n.UpstreamTimeout = dur("NCO_NAMES_UPSTREAM_TIMEOUT", "2s")
	n.SyncInterval = dur("NCO_NAMES_SYNC_INTERVAL", "30s")
	n.ProbeName = strings.ToLower(str("NCO_NAMES_PROBE_NAME", "_nco-probe"))
	n.StateFile = str("NCO_NAMES_STATE_FILE", "")
	count := func(k string, def int) int {
		v := str(k, strconv.Itoa(def))
		i, err := strconv.Atoi(v)
		if err != nil || i < 1 || i > 1<<20 {
			errs = append(errs, k+": not a positive whole number")
		}
		return i
	}
	n.MaxInFlight = count("NCO_NAMES_MAX_INFLIGHT", 2048)
	n.MaxTCP = count("NCO_NAMES_MAX_TCP", 256)
	n.AskerInFlight = count("NCO_NAMES_ASKER_INFLIGHT", 64)
	n.AskerTCP = count("NCO_NAMES_ASKER_TCP", 8)
	if n.AskerInFlight > n.MaxInFlight {
		errs = append(errs, "NCO_NAMES_ASKER_INFLIGHT: must not be above NCO_NAMES_MAX_INFLIGHT")
	}
	if n.AskerTCP > n.MaxTCP {
		errs = append(errs, "NCO_NAMES_ASKER_TCP: must not be above NCO_NAMES_MAX_TCP")
	}
	listen := str("NCO_NAMES_LISTEN", "")
	if listen == "" || listen == "off" {
		return errs
	}
	ap, err := addrPort(listen)
	if err != nil {
		return append(errs, "NCO_NAMES_LISTEN: use ip:port, for example 10.250.0.53:53")
	}
	n.Listen = ap
	n.Key = str("NCO_NAMES_KEY", "")
	if n.Key == "" {
		errs = append(errs, "NCO_NAMES_KEY: required when NCO_NAMES_LISTEN is set")
	}
	n.BoundaryKeys = list(str("NCO_NAMES_BOUNDARY_KEYS", ""))
	if len(n.BoundaryKeys) == 0 {
		errs = append(errs, "NCO_NAMES_BOUNDARY_KEYS: required when NCO_NAMES_LISTEN is set (at least one key)")
	}
	for _, k := range n.BoundaryKeys {
		if k == n.Key {
			errs = append(errs, "NCO_NAMES_BOUNDARY_KEYS: must not contain NCO_NAMES_KEY")
		}
	}
	for _, u := range list(str("NCO_NAMES_UPSTREAM", "")) {
		up, err := addrPort(u)
		if err != nil {
			errs = append(errs, fmt.Sprintf("NCO_NAMES_UPSTREAM: %q is not ip or ip:port", u))
			continue
		}
		if up == ap || (ap.Addr().IsUnspecified() && up.Port() == ap.Port() && (up.Addr().IsLoopback() || up.Addr().IsUnspecified())) {
			errs = append(errs, "NCO_NAMES_UPSTREAM: must not be the resolver's own address")
			continue
		}
		n.Upstreams = append(n.Upstreams, up)
	}
	if len(n.Upstreams) == 0 {
		errs = append(errs, "NCO_NAMES_UPSTREAM: required when NCO_NAMES_LISTEN is set")
	}
	if n.TTL%time.Second != 0 || n.TTL > time.Hour {
		errs = append(errs, "NCO_NAMES_TTL: use whole seconds, at most 1h")
	}
	if !probeName(n.ProbeName) {
		errs = append(errs, "NCO_NAMES_PROBE_NAME: use one DNS label that starts with _ (so no service can have it)")
	}
	if n.StateFile != "" && !strings.HasPrefix(n.StateFile, "/") {
		errs = append(errs, "NCO_NAMES_STATE_FILE: use an absolute path")
	}
	return errs
}

// addrPort parses "ip:port" or "ip" (port 53).
func addrPort(s string) (netip.AddrPort, error) {
	if ap, err := netip.ParseAddrPort(s); err == nil {
		return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port()), nil
	}
	ip, err := netip.ParseAddr(s)
	if err != nil {
		return netip.AddrPort{}, err
	}
	return netip.AddrPortFrom(ip.Unmap(), 53), nil
}

func probeName(s string) bool {
	if len(s) < 2 || len(s) > 63 || s[0] != '_' {
		return false
	}
	for _, r := range s[1:] {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
			return false
		}
	}
	return true
}

func profileName(s string) bool {
	if s == "" || len(s) > 32 || !(s[0] >= 'a' && s[0] <= 'z') {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_') {
			return false
		}
	}
	return true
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

// RulesFor returns the label rules for allocations in the Nomad namespace, or
// nil when jobs in that namespace may not set labels.
//
//   - With profiles: the rules of the profile that lists the namespace.
//   - Else with NCO_TRUSTED_NAMESPACES: the top-level rules if it is listed.
//   - Else: the top-level rules for every namespace.
func (c *Config) RulesFor(namespace string) *Config {
	if len(c.Profiles) > 0 {
		for _, p := range c.Profiles {
			for _, n := range p.Namespaces {
				if n == namespace {
					return p.Rules
				}
			}
		}
		return nil
	}
	if len(c.TrustedNamespaces) == 0 {
		return c
	}
	for _, n := range c.TrustedNamespaces {
		if n == namespace {
			return c
		}
	}
	return nil
}

// Trusted reports whether jobs in the Nomad namespace may set labels.
func (c *Config) Trusted(namespace string) bool { return c.RulesFor(namespace) != nil }

// Sources returns every label source the operator writes, so that labels it
// wrote under any profile are recognised as its own.
func (c *Config) Sources() []string {
	out := []string{c.LabelSource}
	for _, p := range c.Profiles {
		dup := false
		for _, s := range out {
			dup = dup || s == p.Rules.LabelSource
		}
		if !dup {
			out = append(out, p.Rules.LabelSource)
		}
	}
	return out
}

// WritesK8sLabels reports whether any rule set writes the Kubernetes-shaped
// namespace and cluster labels.
func (c *Config) WritesK8sLabels() bool {
	if len(c.Profiles) == 0 {
		return c.K8sNamespaceFrom != "off"
	}
	for _, p := range c.Profiles {
		if p.Rules.K8sNamespaceFrom != "off" {
			return true
		}
	}
	return false
}

// overlap reports whether one variable path is the other or contains it.
func overlap(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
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
