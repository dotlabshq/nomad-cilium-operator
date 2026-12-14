# nomad-cilium-operator

Gives [Cilium](https://cilium.io) endpoints an identity from [Nomad](https://www.nomadproject.io) job metadata, on clusters
that run Cilium **without Kubernetes**.

It is one small daemon per node. It reads the `meta` of each Nomad allocation on its node and writes the values you select
as labels on the allocation's Cilium endpoint. Cilium turns those labels into a security identity, and network policy can
then select workloads by what they are (`tenant=acme`, `app=api`) instead of by IP address.

> **Status: early.** Tested against Cilium 1.20.5 and Nomad 2.1.1 with the [conformance test](docs/testing.md), on one
> node. Cilium does not document or test running without Kubernetes, so pin your Cilium version and run the conformance
> test before every upgrade (see [docs/compatibility.md](docs/compatibility.md)).

## Why this exists

On Kubernetes, Cilium learns a pod's labels from the Kubernetes API. On Nomad there is nothing that does this:

- Nomad starts a task group's network through CNI and calls the `cilium-cni` plugin.
- The plugin creates the endpoint with **no labels**. It reads only Kubernetes pod fields from the CNI arguments, so Nomad's
  `cni { args = … }` cannot carry labels to Cilium.
- An endpoint without labels has the identity `reserved:init`. With default-deny policy it can talk to nothing, and no
  policy can tell one workload from another.

The only way to label an endpoint outside Kubernetes is the Cilium agent's local API. Something on each node has to know
which allocation an endpoint belongs to, look up that allocation's metadata in Nomad, and write the labels. That is this
program. [netreap](https://github.com/cosmonic-labs/netreap) did the same for Cilium 1.12/1.13; see
[docs/netreap.md](docs/netreap.md) for the differences.

## How it works

```
 Nomad job                      Nomad client               Cilium agent
 group "app" {                       │                          │
   meta { tenant = "acme"            │  CNI ADD (alloc id)      │
          app    = "api" }           ├─────────────────────────►│ endpoint, no labels
   network { mode = "cni/cilium" }   │                          │ identity: reserved:init
 }                                   │                          │
                                     │       nomad-cilium-operator
                                     │   1. list local endpoints (agent socket)
                                     │◄──2. read the allocation's meta
                                     │   3. write labels ──────►│ nomad:tenant=acme
                                     │                          │ nomad:app=api
                                     │                          │ identity: 12345
```

The operator is **level-triggered**. Every pass compares what the labels should be (from Nomad) with what they are (from
the agent) and fixes the difference. Three things start a pass:

| Trigger | When | Purpose |
|---|---|---|
| **Tick** | every `NCO_POLL_INTERVAL` (1 s) | Finds new endpoints. It is one local call to the agent; allocations are cached, so a quiet node makes no Nomad calls. |
| **Event** | a Nomad allocation event for this node | Drops that allocation from the cache and starts a pass at once. |
| **Resync** | at start, when the event stream reconnects, every `NCO_RESYNC_INTERVAL` (5 min) | Drops the whole cache and compares everything again. |

Events only make things faster. If an event is lost, or the event stream is down, the tick and the resync still converge:
correctness never depends on receiving an event. The metric `labels_applied_total{trigger=…}` shows which trigger did the
work.

It **fails closed**:

- An endpoint is labelled only when every required key is present and every value is a valid label value. Otherwise it is
  left alone, and a new endpoint stays in `reserved:init`.
- If the operator is not running, new endpoints stay in `reserved:init`. Endpoints that already have labels keep them, and
  the agent keeps enforcing policy.
- The operator never invents or defaults a label.

More detail: [docs/design.md](docs/design.md).

## Quick start

Requirements: Cilium running on the node with `--enable-k8s=false` and a kvstore, Nomad with the `cilium-cni` plugin
configured as a CNI network, and a Nomad token that can read jobs (when ACLs are on).

1. Put the labels in the job, in the group's `meta`:

   ```hcl
   group "app" {
     meta {
       tenant = "acme"
       app    = "api"
     }
     network { mode = "cni/cilium" }
     # …
   }
   ```

2. Run the operator on every Cilium node, as root (it needs the agent socket):

   ```sh
   NCO_META_KEYS=tenant,app \
   NCO_REQUIRED_KEYS=tenant \
   NCO_K8S_NAMESPACE_FROM=meta:tenant \
   NCO_CLUSTER_NAME=default \
   NCO_NOMAD_TOKEN_FILE=/etc/nomad-cilium-operator/nomad-token \
   nomad-cilium-operator
   ```

   A systemd unit is in [deploy/](deploy/).

3. Write policy against the labels. Use the label source (`nomad:`) in the selector:

   ```yaml
   apiVersion: cilium.io/v2
   kind: CiliumNetworkPolicy
   metadata:
     name: api-accepts-client
     namespace: acme          # the tenant; selectors below stay inside it
   spec:
     endpointSelector:
       matchLabels: { "nomad:app": api }
     ingress:
       - fromEndpoints:
           - matchLabels: { "nomad:app": client }
   ```

   Load it with the agent's `--static-cnp-path` directory. The operator can put the files there on every node; see
   [docs/policy-sync.md](docs/policy-sync.md).

## Configuration

Everything is set through environment variables. The common ones:

| Variable | Default | Meaning |
|---|---|---|
| `NCO_META_KEYS` | (none) | Meta keys that become labels, comma-separated. |
| `NCO_META_PREFIX` | (none) | Or: every meta key with this prefix. |
| `NCO_META_FROM` | `job,group` | Where meta is read: `job`, `group`, or both (group wins). |
| `NCO_REQUIRED_KEYS` | (none) | Keys that must be present, or the endpoint is not labelled. |
| `NCO_ALLOWED_VALUES` | (none) | `key=a\|b;other=x\|y`: a value outside the list means the endpoint is not labelled. |
| `NCO_TRUSTED_NAMESPACES` | (all) | Nomad namespaces whose jobs may set labels. Others get only a marker label. |
| `NCO_PROFILES` | (none) | Groups of Nomad namespaces with their own label rules (for example apps and platform). |
| `NCO_LABEL_SOURCE` | `nomad` | Source of the written labels (`nomad:key=value`). |
| `NCO_K8S_NAMESPACE_FROM` | `nomad-namespace` | What the Kubernetes-shaped namespace label is: `nomad-namespace`, `meta:<key>`, `static:<value>` or `off`. |
| `NCO_CLUSTER_NAME` | `default` | Must equal the agent's `--cluster-name`. |
| `NOMAD_ADDR`, `NOMAD_TOKEN`, `NCO_NOMAD_TOKEN_FILE` | `http://127.0.0.1:4646` | How to reach Nomad. |

The full list, including orphan clean-up, intervals and metrics, is in [docs/configuration.md](docs/configuration.md).

## Documentation

- [docs/design.md](docs/design.md): how it works, the `reserved:init` window, failure behaviour.
- [docs/configuration.md](docs/configuration.md): every setting.
- [docs/policy-sync.md](docs/policy-sync.md): optional: distribute policy files to every node from Nomad Variables.
- [docs/names.md](docs/names.md): optional: a DNS resolver on each node that answers service names only inside the
  asker's own boundary (org, scope), and forwards everything else.
- [docs/security.md](docs/security.md): the trust model, and what you must protect for labels to mean anything.
- [docs/compatibility.md](docs/compatibility.md): the Cilium behaviour this relies on, and what to check on an upgrade.
- [docs/testing.md](docs/testing.md): unit tests and the conformance test.
- [docs/netreap.md](docs/netreap.md): how this differs from netreap.

## Install

Static Linux binaries for amd64 and arm64 are on the [releases page](https://github.com/dotlabshq/nomad-cilium-operator/releases).

```sh
version=v0.3.0
arch=$(dpkg --print-architecture 2>/dev/null || uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')
base=https://github.com/dotlabshq/nomad-cilium-operator/releases/download/$version
curl -fsSLO "$base/nomad-cilium-operator-linux-$arch" -fsSLO "$base/SHA256SUMS"
sha256sum --check --ignore-missing SHA256SUMS
sudo install -m 0755 "nomad-cilium-operator-linux-$arch" /usr/local/bin/nomad-cilium-operator
nomad-cilium-operator version
```

Pin a version and its checksum in your configuration management. Then follow [deploy/README.md](deploy/README.md).

## Build and release

Needs Go 1.23 or newer and [just](https://github.com/casey/just). There are no third-party dependencies.

```sh
just build          # ./bin/nomad-cilium-operator for this machine
just build-linux    # ./dist: linux amd64 and arm64, with SHA256SUMS
just test           # unit tests with the race detector
just check          # go vet and gofmt
just conformance    # the conformance test in an OrbStack VM (docs/testing.md)
```

Releases follow [semantic versioning](https://semver.org). `just release v1.2.3` tags `main` (it must be clean and
pushed), builds both binaries from a clean checkout of the tag, and publishes them with `SHA256SUMS` as a GitHub release.
It needs the GitHub CLI (`gh`), logged in with write access.

## License

Apache-2.0. See [LICENSE](LICENSE).
