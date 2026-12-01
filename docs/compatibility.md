# Cilium compatibility

Cilium is developed and tested for Kubernetes. Running the agent with `--enable-k8s=false` works, but it is not
documented and upstream gives no compatibility promise for it. This page lists exactly what the operator relies on, so
that each point can be checked again on every Cilium upgrade.

## Status

| Cilium | Nomad | State |
|---|---|---|
| 1.20.5 | 2.1.1 | The [conformance test](testing.md) passes (62 checks, one node, arm64, kernel 7.2). Also run on two amd64 nodes with WireGuard and Nomad ACLs (labelling only). |
| older | | Not tested. Before 1.16 the allocation id was in `container-id`; the operator still reads that field as a fallback. |

The points below were first read from the v1.20.5 source and are each exercised by the conformance test.

## What the operator relies on

1. **The agent runs without Kubernetes**: `--enable-k8s=false` with a kvstore (`--kvstore=etcd`,
   `--identity-allocation-mode=kvstore`).

2. **The endpoint carries the allocation id.** `GET /v1/endpoint` returns, per endpoint,
   `status.external-identifiers.cni-attachment-id` = `<CNI container id>:<interface>`, and Nomad passes the allocation
   id as the CNI container id.

3. **`cilium-cni` creates endpoints without labels**, so they start with `reserved:init`. If a future plugin could take
   labels from CNI arguments, most of this operator would be unnecessary.

4. **User labels are set with `PATCH /v1/endpoint/{id}/labels`** and a body `{"user": ["source:key=value", …]}`. The
   list is the complete desired set; the agent computes what to add and delete **by key only, ignoring the source and the
   value** (`SplitUserLabelChanges` in `pkg/labels/oplabels.go`). A key that is already present keeps its old value. To
   change a value, the operator first sends the set without that key, then the full set. (v0.1.0 and v0.2.0 did not, and
   rewrote such a label every second without effect.)

5. **`reserved:init` is removed by a request that changes nothing.** In 1.20 the agent keeps `reserved:init` next to
   the new labels when labels are added. It removes it when a label request arrives that adds and deletes nothing while
   the endpoint is in `init` (`ModifyIdentityLabels` in `pkg/endpoint/endpoint.go`). The API refuses to delete
   `reserved:` labels directly. So the operator sends the desired set, then sends the same set once more.
   In between, the endpoint's identity is "the labels plus `init`"; policies that select the labels already match it.

6. **Labels are security-relevant.** Labels with a custom source (`nomad:`) are part of the identity under the agent's
   default label filter. If you configure `--labels` on the agent, make sure it includes the keys you use.

7. **Policy selectors implicitly require a namespace and the cluster name**: the endpoint must carry
   `k8s:io.kubernetes.pod.namespace` and `k8s:io.cilium.k8s.policy.cluster=<--cluster-name>`. The operator writes both.

8. **Labels survive an agent restart.** The agent restores endpoints, with their labels, from its state directory.

9. **The agent rate-limits endpoint changes** and answers HTTP 429. The operator retries with backoff.

10. **`DELETE /v1/endpoint/{id}`** removes an endpoint (used only with `NCO_ORPHAN_DELETE=true`).

Policy, for policy sync and for any setup like this:

11. **Policy is loaded from files** in the `--static-cnp-path` directory (the `cilium-dbg policy import` command no
    longer exists in 1.20). The agent picks up a new file, a file replaced through a rename, and a deleted file within
    seconds.

12. **The agent names a policy after its file, not after `metadata.name`, and refuses a file whose name is not a
    lowercase RFC 1123 subdomain.** A file name with an underscore or an upper-case letter is skipped with only a log
    line (`CNP name parse validation failed`). The operator therefore writes one policy per file and builds file names
    from `[a-z0-9-]` only.

13. **A namespaced `CiliumNetworkPolicy` is confined to its namespace**, also without Kubernetes: its selectors only
    match endpoints whose `k8s:io.kubernetes.pod.namespace` label equals `metadata.namespace`.

14. **Selectors can name the label source**: `matchLabels: {"nomad:app": "api"}`.

15. **JSON policy files are accepted** under a `.yaml` name.

## Upgrade checklist

Before moving any node to a new Cilium version:

1. Read the release notes for changes to: running without Kubernetes, kvstore identity allocation, the endpoint API,
   label sources and filters, `--static-cnp-path`, and the CNI plugin's arguments.
2. Run the conformance test against the new image (see [testing.md](testing.md)):
   `CILIUM_IMAGE=quay.io/cilium/cilium:<version> ./test/conformance/run-orbstack.sh`
3. If a check fails, compare the points above with the new source before changing anything else.
4. Upgrade one node. Check `nomad_cilium_operator_endpoints` (no `invalid`, no `pending`, no stuck `unlabelled`) and
   run your own reachability checks.
5. Upgrade the rest, one node at a time.

Pin the Cilium image by digest so that an upgrade is always a deliberate step.
