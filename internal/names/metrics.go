package names

import (
	"github.com/dotlabshq/nomad-cilium-operator/internal/dnsmsg"
	"github.com/dotlabshq/nomad-cilium-operator/internal/metrics"
)

// Metrics are the names resolver's metrics, all prefixed
// nomad_cilium_operator_names_.
type Metrics struct {
	questions      metrics.Counter
	answers        metrics.Counter
	dropped        metrics.Counter
	askerDropped   metrics.Counter
	upstreamErrors metrics.Counter
	forwardSeconds metrics.Histogram
	instances      metrics.Gauge
	allocations    metrics.Gauge
	conflicts      metrics.Gauge
	ready          metrics.Gauge
	stale          metrics.Gauge
	age            metrics.Gauge
	syncs          metrics.Counter
	streamUp       metrics.Gauge
	errors         metrics.Counter
	listenerUp     metrics.Gauge
	probeLast      metrics.Gauge
	probeFailures  metrics.Counter
}

// NewMetrics registers the metrics.
func NewMetrics(reg *metrics.Registry) *Metrics {
	const p = "nomad_cilium_operator_names_"
	m := &Metrics{
		questions:      reg.Counter(p+"questions_total", "Questions, by kind: internal, refused (internal name from an asker outside any boundary), forwarded, probe."),
		answers:        reg.Counter(p+"answers_total", "Answers sent, by kind and result (noerror, nxdomain, refused, servfail, ...)."),
		dropped:        reg.Counter(p+"dropped_total", "Questions and TCP connections dropped without an answer, by reason: asker_limit, overload, malformed, unparsable."),
		askerDropped:   reg.Counter(p+"asker_dropped_total", "Questions and TCP connections dropped because their asker (source address) was over its limit."),
		upstreamErrors: reg.Counter(p+"upstream_errors_total", "Forwarded questions an upstream did not answer, by upstream."),
		forwardSeconds: reg.Histogram(p+"forward_seconds", "Time to answer a forwarded question.", []float64{0.001, 0.005, 0.01, 0.05, 0.1, 0.25, 0.5, 1, 2, 5}),
		instances:      reg.Gauge(p+"table_instances", "Allocations that can be answered for a name."),
		allocations:    reg.Gauge(p+"table_allocations", "Allocations in the table, on every node."),
		conflicts:      reg.Gauge(p+"table_conflicts", "Names claimed by more than one job in one boundary."),
		ready:          reg.Gauge(p+"table_ready", "1 once the table was filled from Nomad or from the state file."),
		stale:          reg.Gauge(p+"table_stale", "1 when the last full sync failed or only the state file was loaded."),
		age:            reg.Gauge(p+"table_age_seconds", "Seconds since the last successful full sync."),
		syncs:          reg.Counter(p+"syncs_total", "Successful full syncs."),
		streamUp:       reg.Gauge(p+"event_stream_connected", "1 while the event stream for all nodes is connected."),
		errors:         reg.Counter(p+"errors_total", "Errors, by kind: nomad, agent, event_stream, state_file, listener."),
		listenerUp:     reg.Gauge(p+"listener_up", "1 when the last self-probe through the listener succeeded."),
		probeLast:      reg.Gauge(p+"probe_last_success_timestamp_seconds", "Unix time of the last successful self-probe."),
		probeFailures:  reg.Counter(p+"probe_failures_total", "Self-probes that failed."),
	}
	m.streamUp.Set(0)
	m.listenerUp.Set(0)
	return m
}

func (m *Metrics) refreshTable(t *Table) {
	m.instances.Set(float64(t.instances.Load()))
	m.allocations.Set(float64(t.allocations.Load()))
	m.conflicts.Set(float64(t.conflictCount.Load()))
	m.ready.Set(b2f(t.Ready()))
	age, stale := t.Age()
	m.age.Set(age.Seconds())
	m.stale.Set(b2f(stale))
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

func rcodeName(rc int) string {
	switch rc {
	case dnsmsg.RcodeSuccess:
		return "noerror"
	case dnsmsg.RcodeFormErr:
		return "formerr"
	case dnsmsg.RcodeServFail:
		return "servfail"
	case dnsmsg.RcodeNXDomain:
		return "nxdomain"
	case dnsmsg.RcodeNotImp:
		return "notimp"
	case dnsmsg.RcodeRefused:
		return "refused"
	}
	return "other"
}

// BindFailed records a failed attempt to bind the listen address.
func (m *Metrics) BindFailed() {
	m.errors.Inc("kind", "listener")
	m.listenerUp.Set(0)
}
