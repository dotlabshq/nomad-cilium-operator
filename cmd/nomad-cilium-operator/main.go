// nomad-cilium-operator labels Cilium endpoints from Nomad job metadata, on
// clusters that run Cilium without Kubernetes. See README.md.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/dotlabshq/nomad-cilium-operator/internal/cilium"
	"github.com/dotlabshq/nomad-cilium-operator/internal/config"
	"github.com/dotlabshq/nomad-cilium-operator/internal/metrics"
	"github.com/dotlabshq/nomad-cilium-operator/internal/nomad"
	"github.com/dotlabshq/nomad-cilium-operator/internal/operator"
	"github.com/dotlabshq/nomad-cilium-operator/internal/policy"
)

var version = "dev"

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "version", "--version", "-v":
			fmt.Println(version)
			return
		default:
			fmt.Fprintln(os.Stderr, "nomad-cilium-operator takes no arguments; it is configured through environment variables (see docs/configuration.md)")
			os.Exit(2)
		}
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "nomad-cilium-operator:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	level := slog.LevelInfo
	switch cfg.LogLevel {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	agent := cilium.New(cfg.CiliumSocket)
	sched, err := nomad.New(cfg.NomadAddr, cfg.NomadToken, cfg.NomadNamespace, cfg.NomadCACert)
	if err != nil {
		return err
	}

	nodeID := cfg.NodeID
	if nodeID == "" {
		// Wait for Nomad instead of exiting: the unit may start before it.
		for {
			id, err := sched.NodeID(ctx)
			if err == nil {
				nodeID = id
				break
			}
			log.Warn("cannot read the local Nomad node id; retrying", "error", err)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(3 * time.Second):
			}
		}
	}

	reg := &metrics.Registry{}
	if cfg.MetricsAddr != "" {
		mux := http.NewServeMux()
		mux.Handle("/metrics", reg.Handler())
		srv := &http.Server{Addr: cfg.MetricsAddr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
		go func() {
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Error("metrics listener failed", "error", err)
			}
		}()
		defer srv.Close()
	}

	// The token is never logged.
	log.Info("starting",
		"version", version,
		"node", nodeID,
		"cilium_socket", cfg.CiliumSocket,
		"nomad_addr", cfg.NomadAddr,
		"meta_keys", cfg.MetaKeys,
		"meta_prefix", cfg.MetaPrefix,
		"required_keys", cfg.RequiredKeys,
		"label_source", cfg.LabelSource,
		"k8s_namespace_from", cfg.K8sNamespaceFrom,
		"cluster", cfg.ClusterName,
		"poll", cfg.PollInterval.String(),
		"resync", cfg.ResyncInterval.String(),
		"events", cfg.Events,
		"orphan_delete", cfg.OrphanDelete,
		"trusted_namespaces", cfg.TrustedNamespaces,
		"profiles", len(cfg.Profiles),
	)

	for _, p := range cfg.Profiles {
		log.Info("profile",
			"name", p.Name,
			"namespaces", p.Namespaces,
			"meta_keys", p.Rules.MetaKeys,
			"meta_prefix", p.Rules.MetaPrefix,
			"required_keys", p.Rules.RequiredKeys,
			"label_source", p.Rules.LabelSource,
			"k8s_namespace_from", p.Rules.K8sNamespaceFrom,
		)
	}

	if cfg.Policy.Enabled() {
		log.Info("policy sync on",
			"dir", cfg.Policy.Dir,
			"namespaced_path", cfg.Policy.NamespacedPath,
			"clusterwide_path", cfg.Policy.ClusterPath,
			"ack_path", cfg.Policy.AckPath,
		)
		go policy.New(cfg.Policy, sched, nodeID, reg, log).Run(ctx, cfg.ResyncInterval)
	}

	operator.New(cfg, agent, sched, nodeID, reg, log).Run(ctx)
	log.Info("stopped")
	return nil
}
