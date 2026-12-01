# Cilium compatibility

Cilium is developed and tested for Kubernetes. Running the agent with `--enable-k8s=false` works, but it is not
documented and upstream gives no compatibility promise for it. This page lists exactly what the operator relies on, so
that each point can be checked again on every Cilium upgrade.

## Status

| Cilium | State |
|---|---|
| 1.20.x | The agent behaviour below was read from the v1.20.5 source and the same label path, driven through the agent CLI, was seen working on a real 1.20.5 cluster (labels become identities, policy by identity is enforced, labels survive a reschedule and an agent restart). **The automated conformance test in this repository has not completed a run yet.** |
| older | Not tested. Before 1.16 the allocation id was in `container-id`; the operator still reads that field as a fallback. |

## What the operator relies on

1. **The agent runs without Kubernetes**: `--enable-k8s=false` with a kvstore (`--kvstore=etcd`,
   `--identity-allocation-mode=kvstore`).

2. **The endpoint carries the allocation id.** `GET /v1/endpoint` returns, per endpoint,
   `status.external-identifiers.cni-attachment-id` = `<CNI container id>:<interface>`, and Nomad passes the allocation
   id as the CNI container id.

3. **`cilium-cni` creates endpoints without labels**, so they start with `reserved:init`. If a future plugin could take
   labels from CNI arguments, most of this operator would be unnecessary.

4. **User labels are set with `PATCH /v1/endpoint/{id}/labels`** and a body `{"user": ["source:key=value", …]}`. The
   list is the complete desired set; the agent computes what to add and delete.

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

Not used by the operator, but needed by any setup like this: policy is loaded from files with `--static-cnp-path`
(the `cilium-dbg policy import` command no longer exists in 1.20).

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
