package config

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func load(env map[string]string) (*Config, error) {
	return FromEnv(func(k string) string { return env[k] }, func(p string) ([]byte, error) {
		if p == "/token" {
			return []byte("  from-file\n"), nil
		}
		return nil, errors.New("no such file")
	})
}

func TestDefaults(t *testing.T) {
	c, err := load(nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.CiliumSocket != "/var/run/cilium/cilium.sock" || c.NomadAddr != "http://127.0.0.1:4646" ||
		c.PollInterval != time.Second || c.ResyncInterval != 5*time.Minute || !c.Events ||
		c.OrphanDelete || c.LabelSource != "nomad" || c.K8sNamespaceFrom != "nomad-namespace" ||
		!c.MetaFromJob || !c.MetaFromGroup || len(c.MetaKeys) != 0 || c.MetricsAddr != "127.0.0.1:9477" {
		t.Errorf("defaults = %+v", c)
	}
}

func TestValues(t *testing.T) {
	c, err := load(map[string]string{
		"NCO_META_KEYS":        " tenant , app ,",
		"NCO_ALLOWED_VALUES":   "tier=front|back; egress = none ",
		"NCO_NOMAD_TOKEN_FILE": "/token",
		"NCO_META_FROM":        "group",
		"NCO_METRICS_ADDR":     "off",
		"NOMAD_ADDR":           "https://nomad.example:4646/",
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(c.MetaKeys, ",") != "tenant,app" || c.NomadToken != "from-file" || c.MetaFromJob ||
		c.MetricsAddr != "" || c.NomadAddr != "https://nomad.example:4646" ||
		strings.Join(c.AllowedValues["tier"], ",") != "front,back" || c.AllowedValues["egress"][0] != "none" {
		t.Errorf("config = %+v", c)
	}
}

func TestInvalid(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"duration":        {"NCO_POLL_INTERVAL": "soon"},
		"zero duration":   {"NCO_POLL_INTERVAL": "0s"},
		"boolean":         {"NCO_EVENTS": "maybe"},
		"meta from":       {"NCO_META_FROM": "task"},
		"reserved source": {"NCO_LABEL_SOURCE": "reserved"},
		"k8s source":      {"NCO_LABEL_SOURCE": "k8s"},
		"source syntax":   {"NCO_LABEL_SOURCE": "a:b"},
		"namespace from":  {"NCO_K8S_NAMESPACE_FROM": "meta:"},
		"allowed values":  {"NCO_ALLOWED_VALUES": "tier"},
		"token file":      {"NCO_NOMAD_TOKEN_FILE": "/missing"},
		"untrusted label": {"NCO_UNTRUSTED_LABEL": "reserved:host"},
		"untrusted empty": {"NCO_UNTRUSTED_LABEL": "key="},
	} {
		if _, err := load(env); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestTrusted(t *testing.T) {
	c, _ := load(nil)
	if !c.Trusted("anything") || c.UntrustedLabel != "untrusted=true" {
		t.Errorf("default: every namespace should be trusted; label = %q", c.UntrustedLabel)
	}
	c, err := load(map[string]string{"NCO_TRUSTED_NAMESPACES": "platform, apps", "NCO_UNTRUSTED_LABEL": "off"})
	if err != nil {
		t.Fatal(err)
	}
	if !c.Trusted("apps") || c.Trusted("default") || c.Trusted("") || c.UntrustedLabel != "" {
		t.Errorf("config = %+v", c)
	}
}

func TestProfiles(t *testing.T) {
	c, err := load(map[string]string{
		"NCO_META_KEYS":                           "tenant,app",
		"NCO_REQUIRED_KEYS":                       "tenant",
		"NCO_K8S_NAMESPACE_FROM":                  "meta:tenant",
		"NCO_PROFILES":                            "apps, platform",
		"NCO_PROFILE_APPS_NAMESPACES":             "apps",
		"NCO_PROFILE_PLATFORM_NAMESPACES":         "platform,infra",
		"NCO_PROFILE_PLATFORM_META_KEYS":          "role",
		"NCO_PROFILE_PLATFORM_REQUIRED_KEYS":      "role",
		"NCO_PROFILE_PLATFORM_ALLOWED_VALUES":     "role=edge|monitoring",
		"NCO_PROFILE_PLATFORM_LABEL_SOURCE":       "platform",
		"NCO_PROFILE_PLATFORM_K8S_NAMESPACE_FROM": "static:platform",
		"NCO_PROFILE_PLATFORM_META_FROM":          "group",
	})
	if err != nil {
		t.Fatal(err)
	}
	apps, plat := c.RulesFor("apps"), c.RulesFor("platform")
	if apps == nil || plat == nil || c.RulesFor("infra") != plat || c.RulesFor("default") != nil {
		t.Fatalf("RulesFor: apps=%v platform=%v infra=%v default=%v", apps, plat, c.RulesFor("infra"), c.RulesFor("default"))
	}
	// apps inherits the top-level rules.
	if strings.Join(apps.MetaKeys, ",") != "tenant,app" || apps.LabelSource != "nomad" || apps.K8sNamespaceFrom != "meta:tenant" {
		t.Errorf("apps rules = %+v", apps)
	}
	// platform overrides them.
	if strings.Join(plat.MetaKeys, ",") != "role" || strings.Join(plat.RequiredKeys, ",") != "role" ||
		plat.LabelSource != "platform" || plat.K8sNamespaceFrom != "static:platform" || plat.MetaFromJob ||
		strings.Join(plat.AllowedValues["role"], ",") != "edge,monitoring" {
		t.Errorf("platform rules = %+v", plat)
	}
	// The override did not leak into the top level.
	if strings.Join(c.MetaKeys, ",") != "tenant,app" || c.LabelSource != "nomad" {
		t.Errorf("top level changed: %+v", c)
	}
	if strings.Join(c.Sources(), ",") != "nomad,platform" || !c.WritesK8sLabels() {
		t.Errorf("sources = %v, k8s = %v", c.Sources(), c.WritesK8sLabels())
	}
}

func TestProfileErrors(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"no namespaces":      {"NCO_PROFILES": "apps"},
		"bad name":           {"NCO_PROFILES": "Apps", "NCO_PROFILE_APPS_NAMESPACES": "a"},
		"duplicate name":     {"NCO_PROFILES": "a,a", "NCO_PROFILE_A_NAMESPACES": "x"},
		"namespace twice":    {"NCO_PROFILES": "a,b", "NCO_PROFILE_A_NAMESPACES": "x", "NCO_PROFILE_B_NAMESPACES": "x"},
		"with trusted":       {"NCO_PROFILES": "a", "NCO_PROFILE_A_NAMESPACES": "x", "NCO_TRUSTED_NAMESPACES": "x"},
		"bad source":         {"NCO_PROFILES": "a", "NCO_PROFILE_A_NAMESPACES": "x", "NCO_PROFILE_A_LABEL_SOURCE": "reserved"},
		"bad namespace from": {"NCO_PROFILES": "a", "NCO_PROFILE_A_NAMESPACES": "x", "NCO_PROFILE_A_K8S_NAMESPACE_FROM": "meta:"},
		"bad allowed values": {"NCO_PROFILES": "a", "NCO_PROFILE_A_NAMESPACES": "x", "NCO_PROFILE_A_ALLOWED_VALUES": "role"},
		"bad meta from":      {"NCO_PROFILES": "a", "NCO_PROFILE_A_NAMESPACES": "x", "NCO_PROFILE_A_META_FROM": "task"},
		"bad builtin labels": {"NCO_PROFILES": "a", "NCO_PROFILE_A_NAMESPACES": "x", "NCO_PROFILE_A_BUILTIN_LABELS": "maybe"},
	} {
		if _, err := load(env); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
