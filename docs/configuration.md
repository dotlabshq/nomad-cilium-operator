# Configuration

The operator takes no flags and no config file. Every setting is an environment variable. An invalid value stops it at
start with a message that names the variable.

## Cilium

| Variable | Default | Meaning |
|---|---|---|
| `NCO_CILIUM_SOCKET` | `/var/run/cilium/cilium.sock` | The agent's API socket. |
| `NCO_CLUSTER_NAME` | `default` | Written as `k8s:io.cilium.k8s.policy.cluster`. It must equal the agent's `--cluster-name`, or no policy selects the endpoint. |

## Nomad

| Variable | Default | Meaning |
|---|---|---|
| `NOMAD_ADDR` | `http://127.0.0.1:4646` | Nomad's HTTP API. Prefer the local client agent. |
| `NOMAD_TOKEN` | (none) | ACL token. |
| `NCO_NOMAD_TOKEN_FILE` | (none) | File that holds the token. It wins over `NOMAD_TOKEN`. Prefer this: a file can be `0400 root`, an environment variable shows up in process listings. |
| `NOMAD_NAMESPACE` | `*` | Namespace to read allocations and events from. |
| `NOMAD_CACERT` | (none) | CA certificate file, for an HTTPS `NOMAD_ADDR`. |
| `NCO_NODE_ID` | (asked from the agent) | The Nomad node id of this host. Set it only when `NOMAD_ADDR` is not this host's client agent. |

The token needs to read allocations and their jobs (`read-job` in the namespaces you use) and, when `NCO_NODE_ID` is not
set, `agent:read` for the local agent. It needs no write permission, except for its own acknowledgement variable when
policy sync is on.

## Which meta becomes labels

| Variable | Default | Meaning |
|---|---|---|
| `NCO_META_KEYS` | (none) | Exact meta keys, comma-separated: `tenant,app`. |
| `NCO_META_PREFIX` | (none) | Every meta key that starts with this: `net.`. Can be combined with `NCO_META_KEYS`. |
| `NCO_META_FROM` | `job,group` | `job`, `group` or `job,group`. With both, a group key overrides the job key. |
| `NCO_LABEL_SOURCE` | `nomad` | The label source: labels are written as `<source>:<key>=<value>`. Lowercase letters, digits and dashes. `reserved`, `k8s` and `any` are refused. |
| `NCO_BUILTIN_LABELS` | `true` | Also write `nomad.job-id`, `nomad.namespace` and `nomad.task-group`. A job or group name that is not a valid label value is skipped. |

A closed list (`NCO_META_KEYS`) is safer than a prefix. Each distinct set of labels is one Cilium identity, so do not
select keys with many values (versions, build ids, timestamps).

## Validation

| Variable | Default | Meaning |
|---|---|---|
| `NCO_REQUIRED_KEYS` | (none) | Meta keys that must be present and non-empty. |
| `NCO_ALLOWED_VALUES` | (none) | Allowed values per key: `tier=front\|back;egress=none\|public`. |

Always checked, for every selected key:

- the value is a valid Kubernetes label value: at most 63 characters, letters and digits, with `-`, `_` and `.` inside;
- the key can be a label key.

If any check fails, the endpoint is **not labelled at all**. A new endpoint then keeps `reserved:init`. This is on
purpose: a half-labelled endpoint would get an identity that policies were not written for.

## Trusted namespaces and profiles

Use these when only some Nomad namespaces are restricted to trusted submitters (a deploy service, a platform team). Meta
from a job in any other namespace is ignored, whatever it says.

| Variable | Default | Meaning |
|---|---|---|
| `NCO_TRUSTED_NAMESPACES` | (none: every namespace) | Nomad namespaces whose jobs may set labels, with the top-level rules. |
| `NCO_PROFILES` | (none) | Instead: named groups of namespaces, each with its own rules (below). Do not combine with `NCO_TRUSTED_NAMESPACES`. |
| `NCO_UNTRUSTED_LABEL` | `untrusted=true` | The one label written on endpoints of allocations from any other namespace, as `<source>:<key>=<value>`. `off` leaves them in `reserved:init`. |

An untrusted endpoint gets only the marker label: no namespace label, no cluster label, none of its meta. Policy
selectors require a namespace label, so no policy can select it, and with `--enable-policy=always` it reaches nothing.
The marker gives it its own identity, so flow logs show "untrusted" rather than "still waiting for labels". This relies on
the agent running with `--enable-policy=always`: in Cilium's default enforcement mode an endpoint that no policy selects
is allowed everything.

### Profiles

A profile is a set of Nomad namespaces with their own label rules. Typical use: application jobs in one namespace, written
by a deploy service, and platform jobs (an edge proxy, monitoring) in another, written by the platform team, with keys
the applications must never be able to set.

```sh
NCO_PROFILES=apps,platform

NCO_PROFILE_APPS_NAMESPACES=apps                    # takes the top-level rules

NCO_PROFILE_PLATFORM_NAMESPACES=platform
NCO_PROFILE_PLATFORM_META_KEYS=role
NCO_PROFILE_PLATFORM_REQUIRED_KEYS=role
NCO_PROFILE_PLATFORM_ALLOWED_VALUES=role=edge|monitoring
NCO_PROFILE_PLATFORM_LABEL_SOURCE=platform
NCO_PROFILE_PLATFORM_K8S_NAMESPACE_FROM=static:platform
```

- `NCO_PROFILE_<NAME>_NAMESPACES` is required. A Nomad namespace can be in one profile only. Names are lowercase letters,
  digits and `_`; the variable uses the name in upper case.
- Each profile starts from the top-level rules and can override any of: `META_KEYS`, `META_PREFIX`, `META_FROM`,
  `REQUIRED_KEYS`, `ALLOWED_VALUES`, `LABEL_SOURCE`, `BUILTIN_LABELS`, `K8S_NAMESPACE_FROM`, as
  `NCO_PROFILE_<NAME>_<SETTING>`. The cluster name is shared.
- With profiles set, a namespace that no profile lists is untrusted.

**Give the privileged profile its own label source.** In the example a platform job gets `platform:role=edge`, and a
policy that selects `"platform:role": edge` can only ever match an endpoint in the `platform` namespace: the application
profile writes only the `nomad` source, whatever meta an application job carries. A separate key list alone also works,
but a separate source makes the boundary visible in every policy.

## Kubernetes-shaped labels

| Variable | Default | Meaning |
|---|---|---|
| `NCO_K8S_NAMESPACE_FROM` | `nomad-namespace` | Where `k8s:io.kubernetes.pod.namespace` comes from. |

Values:

- `nomad-namespace`: the allocation's Nomad namespace.
- `meta:<key>`: a meta key, for example `meta:tenant`. The key does not have to be in `NCO_META_KEYS`.
- `static:<value>`: one fixed namespace for every endpoint.
- `off`: do not write the namespace and cluster labels. Policies loaded through `--static-cnp-path` will then select
  nothing; use this only if you know your setup does not need them.

The namespace must be a DNS-1123 label: lowercase letters, digits and `-`, at most 63 characters. Otherwise the endpoint
is not labelled.

## Loop

| Variable | Default | Meaning |
|---|---|---|
| `NCO_POLL_INTERVAL` | `1s` | How often the local endpoints are listed. This bounds the `reserved:init` window. |
| `NCO_RESYNC_INTERVAL` | `5m` | How often the allocation cache is dropped and everything is compared again. |
| `NCO_EVENTS` | `true` | Follow Nomad's event stream. With `false`, a meta change on a running allocation is seen at the next resync. |

## Orphans

| Variable | Default | Meaning |
|---|---|---|
| `NCO_ORPHAN_GRACE` | `10m` | How long an endpoint's allocation must be gone or terminal before the endpoint counts as an orphan. |
| `NCO_ORPHAN_DELETE` | `false` | Delete orphans. With `false` they are only reported. |

## Policy sync

Off unless set. See [policy-sync.md](policy-sync.md) for the full description.

| Variable | Default | Meaning |
|---|---|---|
| `NCO_POLICY_DIR` | (none) | The agent's `--static-cnp-path` directory. |
| `NCO_POLICY_NAMESPACED_PATH` | (none) | Variable path for namespaced policy: `<path>/<namespace>/…`. |
| `NCO_POLICY_CLUSTERWIDE_PATH` | (none) | Variable path for clusterwide policy. |
| `NCO_POLICY_ACK_PATH` | (none) | Variable path where each node reports what it applied. |
| `NCO_POLICY_VAR_NAMESPACE` | `default` | Nomad namespace of these variables. |
| `NCO_POLICY_NAMESPACED_DENY_FIELDS` | (none) | Rule fields refused in namespaced policies. |

## Scoped names

Off unless `NCO_NAMES_LISTEN` is set. See [names.md](names.md) for the full description.

| Variable | Default | Meaning |
|---|---|---|
| `NCO_NAMES_LISTEN` | (none: off) | `ip:port` the resolver listens on, UDP and TCP: `10.250.0.53:53`. The address must exist on the node; the operator retries until it can bind it. |
| `NCO_NAMES_KEY` | (none, required) | The meta key that holds a service's name: `flect.svc`. A value that is not a DNS label (lowercase letters, digits, `-`, starting with a letter, at most 63) is never answered. |
| `NCO_NAMES_BOUNDARY_KEYS` | (none, required) | Meta keys an asker and an instance must agree on, comma-separated: `flect.org,flect.scope`. An asker missing any of them is refused. |
| `NCO_NAMES_UPSTREAM` | (none, required) | Resolvers for every other question, `ip` or `ip:port`, comma-separated, tried in order: `10.250.0.54`. |
| `NCO_NAMES_TTL` | `5s` | TTL of internal answers, whole seconds. |
| `NCO_NAMES_UPSTREAM_TIMEOUT` | `2s` | How long one upstream may take before the next is tried. |
| `NCO_NAMES_SYNC_INTERVAL` | `30s` | How often the full allocation list is read. Events arrive in between. |
| `NCO_NAMES_STATE_FILE` | (none) | File that keeps the table across restarts, so names keep working when the operator restarts while Nomad is unreachable. Recommended: `/var/lib/nomad-cilium-operator/names.json` (the drop-in creates the directory). |
| `NCO_NAMES_ASKER_INFLIGHT` | `64` | Questions one asker (source address) may have being answered at once. Beyond it, its questions are dropped. |
| `NCO_NAMES_ASKER_TCP` | `8` | TCP connections one asker may keep open. |
| `NCO_NAMES_MAX_INFLIGHT` | `2048` | Questions being answered at once, all askers together. |
| `NCO_NAMES_MAX_TCP` | `256` | TCP connections open, all askers together. |
| `NCO_NAMES_PROBE_NAME` | `_nco-probe` | The name the resolver answers with `127.0.0.1` for the node itself, for the watchdog. It starts with `_`, so no service can have it. |

Meta is read with the label rules of the allocation's namespace (`NCO_META_FROM`, profiles, trusted namespaces). The
keys do not have to be label keys, but in practice they are: the boundary should be what policy separates.

Binding port 53 needs `CAP_NET_BIND_SERVICE`; the shipped unit has no capabilities, so install
[deploy/names.conf](../deploy/names.conf) as a drop-in. The token needs `read-job` in every namespace whose allocations
are answered, on every node (it already has it with the policy in the deploy README).

## Observability

| Variable | Default | Meaning |
|---|---|---|
| `NCO_METRICS_ADDR` | `127.0.0.1:9477` | Listen address for `/metrics`. `off` disables it. Do not bind it to an address workloads can reach. |
| `NCO_LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error`. Logs are JSON on stdout. The token is never logged. |

## Example: tenants and apps

```sh
NCO_META_KEYS=tenant,app
NCO_META_FROM=group
NCO_REQUIRED_KEYS=tenant,app
NCO_K8S_NAMESPACE_FROM=meta:tenant
NCO_CLUSTER_NAME=prod
NCO_BUILTIN_LABELS=false
NCO_NOMAD_TOKEN_FILE=/etc/nomad-cilium-operator/nomad-token
```

A job with `meta { tenant = "acme", app = "api" }` gets:

```
nomad:tenant=acme
nomad:app=api
k8s:io.kubernetes.pod.namespace=acme
k8s:io.cilium.k8s.policy.cluster=prod
```
