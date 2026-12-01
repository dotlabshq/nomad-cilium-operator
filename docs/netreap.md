# Differences from netreap

[netreap](https://github.com/cosmonic-labs/netreap) is the project that showed how to run Cilium on Nomad. It labels
endpoints, removes stale Cilium nodes from a Consul kvstore, and distributes policy from a Consul key. It targets Cilium
1.12/1.13 and has not been updated since early 2024. This project takes its central idea (label endpoints from job
metadata through the agent API) and makes different choices.

| | netreap | nomad-cilium-operator |
|---|---|---|
| Cilium versions | 1.12, 1.13 | tested on 1.20 |
| Which meta becomes labels | every job and group meta key | only the keys you select |
| Validation | none | required keys, allowed values, label syntax; fails closed |
| Trigger | Nomad allocation events, full reconcile every hour | local endpoint poll every second, Nomad events, resync every 5 minutes |
| A lost event | fixed at the next hourly reconcile | fixed by the next tick or resync |
| `reserved:init` | not handled explicitly | removed explicitly |
| Kubernetes-shaped labels (namespace, cluster) | not written | written, configurable |
| Cilium client | the `cilium/cilium` Go module | a small REST client; no third-party dependencies |
| Policy distribution | one Consul key holding all policy, pushed through the agent's policy API | optional: Nomad Variables, validated, written as files for `--static-cnp-path`, with per-node acknowledgements |
| Node clean-up | deletes node keys from Consul, with leader election | not included |
| Consul | required | not used |
| Deployment | Nomad system job with the socket mounted | host service (systemd) |
| Automated tests | none | unit tests and a conformance test |

Why policy distribution works differently: netreap replaced the agent's whole policy through its API, from one key that
one writer owns. Recent Cilium releases load policy from a directory (`--static-cnp-path`) instead, and the
`policy import` command is gone. Separate variables also let the baseline and each tenant's policy have different
writers.
