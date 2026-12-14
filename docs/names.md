# Scoped names (optional)

Kubernetes gives every pod a DNS name for its services. Nomad without Consul DNS does not, and a plain resolver cannot
tell who is asking. The operator can answer names itself: a service asks for `org` and gets the addresses of the healthy
`org` instances **of its own boundary** (for example its own org and scope). Another boundary cannot resolve the name at
all.

It is off by default. It turns on when `NCO_NAMES_LISTEN` is set. It was built for Flect's RFC-0023 ("service names
inside a scope"), but nothing in it is specific to Flect: the name key and the boundary keys are settings.

```
 app in acme/prod ── "org." ──► names listener (10.250.0.53) ── asker 10.250.1.7 = endpoint 812
                                    │                              = allocation a1 (acme/prod)
                                    │◄─ table: org in acme/prod = 10.250.2.2, 10.250.3.3 (any node, healthy)
                                    └─► A 10.250.2.2, A 10.250.3.3, TTL 5
 app in acme/prod ── "api.stripe.com." ──► forwarded unchanged to the upstream (unbound on 10.250.0.54)
```

Resolving a name grants nothing. Who may connect to whom is still decided by Cilium policy.

## What is answered

A question with **one label** (`org.`) is an internal name. Every other well-formed query, including the root,
`.consul` names and reverse lookups, is forwarded to `NCO_NAMES_UPSTREAM` unchanged, and the upstream's answer is passed
back unchanged.

A message that is not exactly one well-formed question (two questions, a compression pointer or a bad length in the
question, garbage after a valid header) gets `FORMERR` and is never forwarded, so no single-label name reaches the
upstream that way. A message shorter than a header, or a response, is dropped.

For an internal name:

| Asker | Name | Answer |
|---|---|---|
| A labelled endpoint of this node, in a trusted namespace, with every boundary key | an instance of the asker's boundary has it | `NOERROR`, one `A` record per healthy instance on any node, shuffled, TTL `NCO_NAMES_TTL` |
| the same | no instance of the asker's boundary has it | `NXDOMAIN` |
| the same, asking `AAAA` (or any type but `A`) for a known name | | `NOERROR` with no records, so clients do not wait |
| Not an endpoint of this node (the host, a host-network job, an unknown address) | any | `REFUSED` |
| An endpoint still in `reserved:init` | any | `REFUSED` |
| An endpoint of an untrusted namespace, or one missing a boundary key (platform jobs) | any | `REFUSED` |
| An endpoint whose allocation is not running, or whose allocation's address is not the source address | any | `REFUSED` (after one fresh look, see below) |
| This node itself (loopback or the listen address) | `NCO_NAMES_PROBE_NAME` (`_nco-probe`) | `127.0.0.1`, for the watchdog |

`NXDOMAIN` carries no SOA record, so no resolver caches the "no". An internal name is never forwarded: a second
resolver must not be able to race an `NXDOMAIN` for it.

The answer can also be `SERVFAIL`, which clients retry and never cache:

- the table has never been filled (the operator just started, Nomad cannot be reached and there is no state file); the
  resolver never says `NXDOMAIN` before it knows;
- the asker is new and its allocation cannot be read because Nomad, or the Cilium agent, cannot be reached;
- every upstream failed to answer a forwarded question within `NCO_NAMES_UPSTREAM_TIMEOUT`.

Over UDP an answer holds as many records as fit in 512 bytes, or the size the asker offered with EDNS. It is cut, not
truncated: the instances are shuffled, so each asker gets a different subset. Over TCP every instance is answered.

## Who asks

The listener takes the question's source address and finds the local Cilium endpoint with that address (the agent's
endpoint list, refreshed every `NCO_POLL_INTERVAL`, and at once, at most four times a second, when an unknown address
asks). The endpoint's `cni-attachment-id` gives the Nomad allocation, and the allocation's job meta gives the boundary:
the values of `NCO_NAMES_BOUNDARY_KEYS`, read with the label rules of the allocation's namespace (its profile, or the
top-level rules). An allocation the table does not have yet, because it started a moment ago, is read from Nomad once
and shared by every question that waits for it.

The asker is answered only if its allocation is running and the allocation's own address (from Nomad) is the source
address. If not, the endpoint list and the allocation are read again once (the list may be up to a poll interval old,
for example when an address was just given to a new endpoint; the table may not have a fresh allocation's address yet),
and the asker is refused if they still do not agree. The allocation is read again at most once a second.

The asker is identified by address only. That is sound because Cilium drops packets an endpoint sends from an address
that is not its own, and the listener is on the node, so the packet never crossed a network where it could be forged.
See [security.md](security.md).

## The table

The table holds every allocation that is not terminal, **on every node**: its namespace, its name (the value of
`NCO_NAMES_KEY`), its boundary, its address on the CNI network (`NetworkStatus.Address`) and its health.

It is filled from Nomad:

- **A full list** at start, every `NCO_NAMES_SYNC_INTERVAL` (30 s) and whenever the event stream reconnects. Only
  allocations whose modify index changed are read again, so a quiet cluster costs one list call per interval.
- **Events** (topic `Allocation`, all nodes) in between. A stop is applied at once, without a Nomad call: the instance
  is no longer answered from the moment the scheduler decides to stop it, before the task gets its shutdown delay. Any
  other event reads the allocation again, because event payloads carry no job meta.
- **A state file** (`NCO_NAMES_STATE_FILE`), written within a second of any change (events included), and loaded at start. A
  restart while Nomad is unreachable then keeps answering. A file older than one hour is ignored.

An allocation in a namespace no profile trusts is kept only as "untrusted", without reading its meta: it can neither ask
nor be answered.

### Health

Health comes from Nomad only:

- **ready**: the client runs it, the scheduler wants it to run, it has an address, and either its deployment marked it
  healthy or it is not part of a deployment;
- **starting**: as above, but its deployment has not decided yet;
- not answered: anything else, including an allocation its deployment marked unhealthy.

A name is answered with its ready instances, or with its starting ones when none is ready (the first deploy of a
service, or every instance replaced at once). During a rolling deploy callers therefore move to a new instance only
once Nomad finds it healthy.

Nomad does not keep checking a running allocation's health after its deployment; that lives in Consul. Until Nomad
restarts a failing instance it is still answered. Give service checks a `check_restart` block so that Nomad acts on
them. (RFC-0023, open question 1.)

### Two jobs, one name

If allocations of two different jobs carry the same name in the same boundary, both are answered and it is logged once
(`names_table_conflicts`). Keeping names unique is the deploy service's job.

## Liveness

For the jobs that use it, the listener is the only resolver, public names included. So:

- **A self-probe.** Every few seconds the process asks its own listener, from the node's address, for the probe name over
  UDP and TCP and for the root's name servers. It counts as alive when all three are answered, whatever the answer: a
  `SERVFAIL` for the public question means the upstream is down, and restarting the listener would not help.
- **systemd's watchdog.** With `WatchdogSec=` in the unit, the process tells systemd it is alive only after a
  self-probe that passed. A listener that stops answering, or a process that hangs, is restarted by systemd. The drop-in
  in [deploy/names.conf](../deploy/names.conf) sets this up, together with `Restart=always`.
- **`names-probe`.** `nomad-cilium-operator names-probe -target 10.250.0.53:53 -public example.com` asks the same three
  questions from outside the process. It exits 0 when all were answered well, 1 when the listener answered but not well
  (table not filled, upstream failing), and 2 when it did not answer. Use it for an external check or by hand.
- **Metrics** for an alert: `names_listener_up`, `names_probe_last_success_timestamp_seconds`.

The listener starts before the operator waits for anything else, and it does not need Nomad: it answers from the state
file until Nomad is back. If the address cannot be bound (the interface is not up yet, or another resolver still holds
it), it retries every 2 seconds and reports `names_listener_up 0`, and keeps systemd's watchdog fed meanwhile, since a
restart would not free the address. Labelling never waits for the names listener.

## Failure behaviour

| Failure | Result |
|---|---|
| Nomad unreachable | The table keeps answering. `names_table_stale` is 1 and `names_table_age_seconds` grows. New askers whose allocation is not in the table get `SERVFAIL`. |
| Operator restarted while Nomad is unreachable | The state file is loaded (if younger than an hour) and answers. Without it, internal names get `SERVFAIL` until Nomad is back; forwarding works. |
| Cilium agent unreachable | Askers already known keep working. Unknown askers get `SERVFAIL`. |
| The upstream does not answer | The next upstream is tried; when none answers, `SERVFAIL`. Internal names are not affected. |
| The listener stops or hangs | The jobs that use it have no DNS on this node until systemd restarts it (watchdog: about `WatchdogSec`; process exit: `RestartSec`). Jobs that also list another resolver fall back to it. |
| Internal answers break but forwarding works (a bug in the table) | The probe name goes through the internal path, so the self-probe sees it. |
| Two jobs claim one name in one boundary | Both are answered, it is logged once, `names_table_conflicts` counts it. |
| An allocation is stopped | It is removed when the stop is scheduled (event), at the latest at the next full sync. Callers may still hold its address for the TTL. |
| One asker floods the listener, or asks for names whose servers never answer | Each asker (source address) has at most `NCO_NAMES_ASKER_INFLIGHT` (64) questions being answered and `NCO_NAMES_ASKER_TCP` (8) TCP connections open; beyond that its questions are dropped (`names_dropped_total{reason="asker_limit"}`, `names_asker_dropped_total{asker}`, a warning at most once a minute per asker). Other askers on the node are not affected. |
| Overload of the whole listener | At most `NCO_NAMES_MAX_INFLIGHT` (2048) questions are answered at once and `NCO_NAMES_MAX_TCP` (256) TCP connections kept; beyond that questions are dropped (`reason="overload"`) and clients retry. |

## Metrics

All prefixed `nomad_cilium_operator_names_`:

| Metric | Type | Meaning |
|---|---|---|
| `questions_total{kind}` | counter | `internal`, `refused` (internal name from an asker outside any boundary), `forwarded`, `probe`. |
| `answers_total{kind,result}` | counter | By the result: `noerror`, `nxdomain`, `refused`, `servfail`, … |
| `dropped_total{reason}` | counter | Questions and TCP connections dropped: `asker_limit`, `overload`, `malformed` (shorter than a header, or a response). |
| `asker_dropped_total{asker}` | counter | The same for `asker_limit`, by source address. Bounded by the node's endpoint address range. |
| `upstream_errors_total{upstream}` | counter | Forwarded questions an upstream did not answer in time. |
| `forward_seconds` | histogram | Time to answer a forwarded question. |
| `table_instances` | gauge | Allocations that can be answered for a name. |
| `table_allocations` | gauge | Allocations in the table, every node. |
| `table_conflicts` | gauge | Names claimed by more than one job in one boundary. |
| `table_ready` | gauge | 1 once the table was filled from Nomad or the state file. |
| `table_stale` | gauge | 1 when the last full sync failed, or only the state file was loaded. |
| `table_age_seconds` | gauge | Seconds since the last successful full sync. |
| `syncs_total` | counter | Successful full syncs. |
| `event_stream_connected` | gauge | 1 while the event stream (all nodes) is connected. |
| `errors_total{kind}` | counter | `nomad`, `agent`, `event_stream`, `state_file`, `listener`. |
| `listener_up` | gauge | 1 when the last self-probe passed. |
| `probe_last_success_timestamp_seconds` | gauge | Unix time of the last self-probe that passed. |
| `probe_failures_total` | counter | Self-probes that failed. |

Worth alerting on: `listener_up == 0`, a `probe_last_success_timestamp_seconds` older than a minute (also catches a hung
process that still serves metrics), `table_ready == 0`, `table_age_seconds > 300`, `table_conflicts > 0`, a rising
`upstream_errors_total`, and a rising `dropped_total{reason="asker_limit"}` (one endpoint is flooding).

## Setting it up

1. Give the listener an address on every node that the jobs can reach and nothing else listens on. A `/32` on a dummy
   interface works; RFC-0023 uses `10.250.0.53`, the address the endpoints already had as their resolver.
2. Move the existing resolver to another address and make it the upstream (`NCO_NAMES_UPSTREAM=10.250.0.54`). It must
   not forward single-label names back to this listener.
3. Set the variables (see [configuration.md](configuration.md#scoped-names)), install the drop-in
   [deploy/names.conf](../deploy/names.conf), and restart the operator.
4. Check it: `nomad-cilium-operator names-probe -target 10.250.0.53:53 -public example.com` exits 0.
5. Policy must allow DNS from the endpoints to the node's address (the `host` entity, UDP and TCP 53).
6. Give the jobs that should use names the listener as their resolver (`dns { servers = ["10.250.0.53"] }`). Platform
   jobs that never ask single-label names can list the upstream as a second server.

A job that lists the listener and another resolver at once may get an answer from either: musl asks every server in
parallel and takes the first answer, so another resolver's `NXDOMAIN` for `org.` can win. Give such jobs the listener
alone.
