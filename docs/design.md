# Design

## The problem

Cilium's security model is identity-based: each endpoint has a set of labels, the set maps to a numeric identity, and
policy selects identities. On Kubernetes the labels come from the pod. On Nomad the `cilium-cni` plugin creates the
endpoint with no labels at all, and nothing fills them in.

An endpoint without identity labels carries `reserved:init`. That gives two bad choices: with default deny, the workload
has no network; without it, every workload looks the same and policy cannot separate them.

The Cilium agent has a local REST API on a unix socket that can set labels on an endpoint. This operator connects the two
sides: it finds the Nomad allocation behind each endpoint and writes labels taken from the allocation's job metadata.

## How an endpoint is matched to an allocation

Nomad calls CNI with the allocation id as the container id. Cilium records it on the endpoint as
`cni-attachment-id` = `<allocation id>:<interface>`. The operator takes the part before the colon. Endpoints without an
allocation id (the host endpoint, the health endpoint, anything created by another CNI caller) are ignored and counted as
`foreign`.

## What gets written

From the allocation's job, the operator merges job `meta` and task group `meta` (group wins; `NCO_META_FROM` can limit it
to one of them). It then writes:

1. **The selected meta keys**, as `<source>:<key>=<value>`. `NCO_META_KEYS` is a closed list; `NCO_META_PREFIX` selects by
   prefix. Nothing is selected by default. Keep the list short: every distinct label set is a distinct identity.
2. **Built-in labels** (on by default): `nomad.job-id`, `nomad.namespace`, `nomad.task-group`.
3. **Two Kubernetes-shaped labels** (on by default), because Cilium's policy engine expects them even without Kubernetes:
   - `k8s:io.kubernetes.pod.namespace=<namespace>`
   - `k8s:io.cilium.k8s.policy.cluster=<cluster name>`

   Every policy selector implicitly requires both. Without them, a policy loaded from a file selects nothing.
   The namespace can be the Nomad namespace, a meta key (for example the tenant) or a fixed value. A namespaced
   `CiliumNetworkPolicy` is confined to its namespace, so mapping the tenant to the namespace means one tenant's policy
   cannot select another tenant's endpoints.

The operator owns the endpoint's *user labels*: it sets the complete set, so a key that is removed from the job is removed
from the endpoint.

## The reconcile loop

The loop is level-triggered. A pass does this:

1. List the local endpoints from the agent (one call on the unix socket).
2. For each endpoint with an allocation id, get the allocation: from the cache, or from Nomad on a miss.
3. Compute the desired labels. If they cannot be computed (a required key is missing, a value is not valid), leave the
   endpoint alone and report it.
4. If the endpoint's labels differ from the desired ones, set them. If the endpoint still has `reserved:init`, send the
   same labels once more (see [compatibility.md](compatibility.md) for why).

Three triggers start a pass:

- **Tick** (`NCO_POLL_INTERVAL`, default 1 s). New endpoints are found here. The endpoint, not the Nomad allocation, is
  what starts the `reserved:init` window, and the agent has no push API for new endpoints, so a short local poll is the
  reliable signal.
- **Event.** The operator follows Nomad's event stream (topic `Allocation`). An event for an allocation on this node drops
  it from the cache and starts a pass immediately. This is how a change to a running allocation's meta (an in-place job
  update) is seen quickly.
- **Resync** (`NCO_RESYNC_INTERVAL`, default 5 min; also at start and whenever the event stream reconnects). The cache is
  dropped and everything is read again.

### Why not events only

Event-driven designs fail quietly: a dropped connection, a missed event or a restart at the wrong moment leaves an
endpoint wrong until something else touches it. Here the passes are the mechanism and events are an optimisation:

| Situation | What catches it |
|---|---|
| New endpoint | the next tick (at most one poll interval) |
| Event stream down or never connected | ticks still label new endpoints; the resync picks up meta changes |
| An event was lost | the next resync |
| The operator restarted | the resync at start |
| The agent restarted | the next pass re-asserts every label |
| Nomad unreachable | endpoints already cached keep working; new ones wait in `init` and are labelled when Nomad is back |

The cache holds one entry per allocation that has an endpoint on this node. In steady state a pass costs one local agent
call and no Nomad calls.

## The `reserved:init` window

Between the moment the endpoint exists and the moment it is labelled, the workload has the `init` identity. With
`--enable-policy=always` it can reach nothing during that window. The window is at most one poll interval plus one Nomad
lookup. The histogram `label_latency_seconds` measures from the pass that first saw the endpoint, so it does not
include the wait for that pass: add up to one poll interval. In the conformance test an endpoint was labelled within
milliseconds of being seen.

Consequences:

- An application whose very first network call happens in its first second may see that call fail. Applications should
  retry at start, which they need anyway.
- Do not "fix" the window by allowing traffic for `reserved:init`. That would give network access to every workload the
  operator refused to label.

## Failure behaviour

| Failure | Result |
|---|---|
| Operator not running | Labelled endpoints keep their labels and policy. New endpoints stay in `init`. |
| Cilium agent not running | Nothing to do: Nomad cannot create endpoints either. `agent_reachable` is 0. |
| Nomad unreachable | Cached allocations are unaffected. Endpoints of unknown allocations stay in `init` (state `pending`). |
| Required key missing, or a value that is not a valid label | The endpoint is not labelled (state `invalid`), logged once. |
| Allocation in a namespace outside `NCO_TRUSTED_NAMESPACES` or every profile | Its meta is ignored. The endpoint gets only the marker label (state `untrusted`). |
| Labels change on a running endpoint | The new labels are written (Nomad is the source of truth). It is logged and counted, because open connections keep the old identity until they close. |

## Orphan endpoints

Normally Nomad calls CNI DEL when an allocation stops, and Cilium removes the endpoint. If that call is missed (a client
crash, a reboot during a stop), the endpoint and its address stay. The operator counts an endpoint as an orphan when its
allocation is unknown to Nomad, or terminal, for longer than `NCO_ORPHAN_GRACE` (10 min). It deletes orphans only when
`NCO_ORPHAN_DELETE=true`; the default is to report them (`orphan_endpoints`).

A terminal allocation's endpoint is never labelled.

## Policy sync

Optionally, the operator also keeps the agent's static policy directory equal to a set of Nomad Variables, and reports
per node what it applied. See [policy-sync.md](policy-sync.md).

## Scoped names

Optionally, the operator also answers DNS for the node's workloads: a single-label name is answered with the healthy
instances of that service in the asker's own boundary (for example org and scope), found from the asker's address, its
Cilium endpoint and its Nomad allocation. Everything else is forwarded to an upstream resolver. The table follows the
allocations of every node (a full list every 30 s, events in between, a state file across restarts), and a self-probe
feeds systemd's watchdog, because the listener may be the only resolver its jobs have. See [names.md](names.md).

## What it does not do

- **Node clean-up in the kvstore.** When a node is removed for good, delete its Cilium node entry from the kvstore as part
  of your node removal procedure.
- **Installing or running Cilium.**

## Metrics

Served on `NCO_METRICS_ADDR` (default `127.0.0.1:9477`) at `/metrics`, all prefixed `nomad_cilium_operator_`:

| Metric | Type | Meaning |
|---|---|---|
| `endpoints{state}` | gauge | `labelled`, `unlabelled`, `invalid`, `untrusted` (namespace may not set labels), `pending` (Nomad lookup failed), `foreign`. |
| `labels_applied_total{trigger}` | counter | Label writes by the trigger of the pass: `tick`, `event`, `resync`. |
| `label_latency_seconds` | histogram | From first seeing an unlabelled endpoint to labelling it. |
| `label_changes_on_live_endpoint_total` | counter | Label changes on endpoints that already had labels. |
| `passes_total{trigger}` | counter | Reconcile passes. |
| `last_pass_timestamp_seconds` | gauge | Unix time of the last completed pass. |
| `agent_reachable` | gauge | 1 when the agent answered the last pass. |
| `event_stream_connected` | gauge | 1 while the Nomad event stream is connected. |
| `event_stream_reconnects_total` | counter | Reconnects of the event stream. |
| `orphan_endpoints` | gauge | Orphans past the grace period. |
| `orphan_endpoints_deleted_total` | counter | Orphans deleted. |
| `errors_total{kind}` | counter | `agent`, `nomad`, `event_stream`. |

With policy sync on, also: `policy_documents{state}` (`applied`, `rejected`), `policy_synced`,
`policy_last_sync_timestamp_seconds`, `policy_file_changes_total` and `policy_errors_total{kind}` (`nomad`, `disk`,
`rejected`, `ack`).

With scoped names on, also the `names_*` metrics listed in [names.md](names.md#metrics).

Worth alerting on: `endpoints{state="invalid"} > 0`, `endpoints{state="pending"} > 0` for more than a few seconds,
`agent_reachable == 0`, a stale `last_pass_timestamp_seconds`, `orphan_endpoints > 0`, and `policy_documents{state="rejected"} > 0`.
