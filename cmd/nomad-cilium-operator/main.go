// nomad-cilium-operator labels Cilium endpoints from Nomad job metadata, on
// clusters that run Cilium without Kubernetes. See README.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/dotlabshq/nomad-cilium-operator/internal/cilium"
	"github.com/dotlabshq/nomad-cilium-operator/internal/config"
	"github.com/dotlabshq/nomad-cilium-operator/internal/metrics"
	"github.com/dotlabshq/nomad-cilium-operator/internal/names"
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
		case "names-probe":
			os.Exit(namesProbe(os.Args[2:]))
		default:
			fmt.Fprintln(os.Stderr, "nomad-cilium-operator takes no arguments (except version and names-probe); it is configured through environment variables (see docs/configuration.md)")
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

	// The names listener starts before anything waits for Nomad: it is the
	// only resolver of the node's application jobs, and answers from its
	// state file while Nomad cannot be reached. It never holds up labelling.
	if cfg.Names.Enabled() {
		startNames(ctx, cfg, agent, sched, reg, log)
	} else if wd := names.WatchdogInterval(); wd > 0 {
		go func() {
			for {
				names.Notify("WATCHDOG=1")
				select {
				case <-ctx.Done():
					return
				case <-time.After(wd):
				}
			}
		}()
	}
	if err := names.Notify("READY=1"); err != nil {
		log.Warn("cannot notify systemd", "error", err)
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

// startNames starts the scoped names resolver in the background. Binding
// the listen address is retried until it succeeds (the address may not be up
// yet, or another resolver may still hold it); labelling goes on meanwhile.
func startNames(ctx context.Context, cfg *config.Config, agent *cilium.Client, sched *nomad.Client, reg *metrics.Registry, log *slog.Logger) {
	n := cfg.Names
	nm := names.NewMetrics(reg)
	table := names.NewTable(log)
	if n.StateFile != "" {
		count, err := table.Load(n.StateFile)
		switch {
		case err != nil:
			log.Warn("names: state file not loaded", "error", err)
		case count > 0:
			log.Info("names: table loaded from the state file; it is stale until Nomad answers", "allocations", count)
		}
	}
	syncer := names.NewSyncer(cfg, sched, table, nm, log)
	askers := names.NewAskers(agent, nm, log)
	res := names.NewResolver(n, table, askers, syncer, nm, log)
	go syncer.Run(ctx)
	go askers.Run(ctx, cfg.PollInterval)

	interval := names.WatchdogInterval()
	notify := interval > 0
	if interval == 0 {
		interval = 5 * time.Second // the self-probe still feeds the metrics
	}
	go func() {
		var srv *names.Server
		var lastLog time.Time
		for {
			var err error
			if srv, err = names.Listen(n.Listen, names.Limits{
				MaxInFlight: n.MaxInFlight, MaxTCP: n.MaxTCP, AskerInFlight: n.AskerInFlight, AskerTCP: n.AskerTCP,
			}, res, nm, log); err == nil {
				break
			}
			nm.BindFailed()
			if time.Since(lastLog) > time.Minute {
				log.Error("names: cannot listen; retrying every 2 s", "listen", n.Listen.String(), "error", err)
				lastLog = time.Now()
			}
			// A restart would not free the address: keep systemd's watchdog
			// fed while waiting. names_listener_up stays 0 for the alert.
			if notify {
				names.Notify("WATCHDOG=1")
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
		}
		upstreams := make([]string, len(n.Upstreams))
		for i, u := range n.Upstreams {
			upstreams[i] = u.String()
		}
		log.Info("names on",
			"listen", n.Listen.String(),
			"key", n.Key,
			"boundary_keys", n.BoundaryKeys,
			"upstreams", upstreams,
			"ttl", n.TTL.String(),
			"state_file", n.StateFile,
		)
		go srv.Serve(ctx)
		notifyFn := names.Notify
		if !notify {
			notifyFn = func(string) error { return nil }
		}
		(&names.Watchdog{
			Target:    names.ProbeTarget(n.Listen),
			ProbeName: n.ProbeName,
			// A public question may wait for every upstream before SERVFAIL.
			Timeout:  n.UpstreamTimeout*time.Duration(len(n.Upstreams)) + time.Second,
			Interval: interval,
			M:        nm,
			Log:      log,
			Notify:   notifyFn,
		}).Run(ctx)
	}()
}

// namesProbe is the names-probe command: it asks a names listener for its
// probe name and for a public name, prints what it saw and exits 0 when both
// were answered well, 1 when the listener answered but not well (table not
// filled, upstream failing), 2 when it did not answer.
func namesProbe(args []string) int {
	fs := flag.NewFlagSet("names-probe", flag.ContinueOnError)
	listen := os.Getenv("NCO_NAMES_LISTEN")
	if listen == "" {
		listen = "127.0.0.1:53"
	}
	target := fs.String("target", listen, "the listener, ip:port (default: $NCO_NAMES_LISTEN)")
	probeName := fs.String("name", envOr("NCO_NAMES_PROBE_NAME", "_nco-probe"), "the probe name")
	public := fs.String("public", ".", `a public name to resolve ("." asks for the root's name servers)`)
	timeout := fs.Duration("timeout", 3*time.Second, "per question")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	ap, err := netip.ParseAddrPort(*target)
	if err != nil {
		fmt.Fprintln(os.Stderr, "names-probe: -target must be ip:port")
		return 2
	}
	r := names.Probe(context.Background(), names.ProbeTarget(ap), strings.ToLower(*probeName), *public, *timeout)
	fmt.Println(r.String())
	switch {
	case r.Healthy():
		return 0
	case r.Alive():
		return 1
	}
	if r.Err != nil {
		fmt.Fprintln(os.Stderr, r.Err)
	}
	return 2
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
