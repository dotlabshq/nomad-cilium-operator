# Policy sync (optional)

Cilium without Kubernetes loads network policy from files: the agent watches the directory given with
`--static-cnp-path`. Every node has its own directory, so the same files have to reach every node. The operator can do
that: you write policy into **Nomad Variables**, and the operator on each node validates it, writes it into the
directory, and reports what it applied.

It is off by default. It turns on when `NCO_POLICY_DIR` and at least one policy path are set.

```
 author (a person, CI, a deploy service)
   │  writes the variable net/tenants/acme/web: policy=… revision=7
   ▼
 Nomad Variables ──► operator on node 1 ──► /etc/cilium/policies/nco-….yaml ──► agent
                 ──► operator on node 2 ──► …
                 ◄── net/ack/<node id>: {"applied": {"net/tenants/acme/web": "7"}}
```

Why Nomad Variables: they are already there, they are protected by Nomad ACLs, they are replicated by the servers, and a
blocking query delivers a change within moments. No extra store and no extra listener are needed.

## The variables

A policy variable has two items:

| Item | Meaning |
|---|---|
| `policy` | The policy as **JSON**: one policy object, or an array of them. JSON is valid YAML, and the operator does not parse other YAML. |
| `revision` | Any string. The operator reports it back in the ack. Optional. |

A variable can hold at most 60 KiB of policy (Nomad's own limit per variable is 64 KiB). Split larger sets over several
variables.

There are two kinds of path:

| Setting | Path shape | What it may hold |
|---|---|---|
| `NCO_POLICY_NAMESPACED_PATH` | `<path>/<namespace>/<anything>` | Only `CiliumNetworkPolicy` whose `metadata.namespace` equals the `<namespace>` segment. |
| `NCO_POLICY_CLUSTERWIDE_PATH` | `<path>` and `<path>/<anything>` | `CiliumClusterwideNetworkPolicy`, and `CiliumNetworkPolicy` for any namespace. |

The split exists so that the two can have different writers. Give the clusterwide path to whoever owns the cluster's
baseline (default egress, DNS, health checks). Give the namespaced path, or one namespace under it, to whoever writes
per-tenant policy. A document under `…/acme/…` can only ever contain policy for the namespace `acme`, and a namespaced
Cilium policy only selects endpoints in its own namespace, so a mistake or a compromise in one tenant's policy cannot
reach another tenant's endpoints.

`NCO_POLICY_NAMESPACED_DENY_FIELDS` narrows namespaced policies further: any rule field listed there is refused. For
example `fromEntities,toEntities,fromCIDR,fromCIDRSet,toCIDR,toCIDRSet,toFQDNs,fromNodes,toNodes` leaves only
endpoint-to-endpoint rules, so that everything about the outside world stays in the clusterwide baseline.

## What the operator does

1. It follows the variable listing with a blocking query, and re-checks everything every `NCO_RESYNC_INTERVAL`.
2. For each new or changed variable it validates the document:
   - valid JSON, `apiVersion: cilium.io/v2`, a name, a spec;
   - the kind and namespace allowed for its path;
   - no denied rule field (namespaced paths);
   - not larger than the limit.
3. A valid document is written to the directory, one file per policy, through a rename, so the agent never sees a
   half-written file.
4. **An invalid document is not written, and the previous version stays in place.** The reason is logged, counted and
   reported in the ack.
5. Files whose variable is gone are removed. The operator only ever touches files whose name starts with `nco-`; files
   you put in the directory yourself are left alone.
6. The periodic re-check rewrites a file that was changed or deleted on disk.
7. If Nomad cannot be read, nothing is removed. The directory stays as it was.

## Acknowledgements

With `NCO_POLICY_ACK_PATH` set, each node writes the variable `<ack path>/<node id>` with one item, `state`, a JSON
object:

```json
{
  "applied":  { "net/tenants/acme/web": "7", "net/baseline": "3" },
  "rejected": { "net/tenants/acme/api": "policy \"api\": metadata.namespace must be \"acme\"" }
}
```

- `applied`: the revision that is on this node's disk, per variable.
- `rejected`: variables whose current content was refused. If the variable also appears in `applied`, that is the older
  revision still in force.

A deploy tool can use this to wait until every node has a policy before it starts the workload that needs it. Decide
for yourself which nodes to wait for (for example the ready, eligible nodes that run Cilium) and how long. "Applied"
means the file is in the directory; the agent picks it up within seconds after that.

The metric `nomad_cilium_operator_policy_synced` is 1 once the directory has matched the variables since the operator
started.

## Settings

| Variable | Default | Meaning |
|---|---|---|
| `NCO_POLICY_DIR` | (none) | The agent's `--static-cnp-path` directory, as seen by the operator. |
| `NCO_POLICY_NAMESPACED_PATH` | (none) | Variable path for namespaced policy. |
| `NCO_POLICY_CLUSTERWIDE_PATH` | (none) | Variable path for clusterwide policy. |
| `NCO_POLICY_ACK_PATH` | (none) | Variable path for acknowledgements. Must be outside the two policy paths. |
| `NCO_POLICY_VAR_NAMESPACE` | `default` | The Nomad namespace that holds these variables. |
| `NCO_POLICY_NAMESPACED_DENY_FIELDS` | (none) | Rule fields refused in namespaced policies, comma-separated. |

Put the paths under one common parent (`net/tenants`, `net/baseline`, `net/ack`): the operator lists that parent.

## Nomad ACLs

The operator's token needs, in the namespace that holds the variables:

```hcl
namespace "default" {
  variables {
    path "net/tenants/*"  { capabilities = ["list", "read"] }
    path "net/baseline*"  { capabilities = ["list", "read"] }
    path "net/ack/*"      { capabilities = ["write"] }
  }
}
```

Give write access on the policy paths only to the authors. **Whoever can write a policy variable decides what the
network allows**; treat that permission like the policy directory itself.

## Example

```sh
cat > web.json <<'JSON'
{
  "apiVersion": "cilium.io/v2",
  "kind": "CiliumNetworkPolicy",
  "metadata": { "name": "web-accepts-client", "namespace": "acme" },
  "spec": {
    "endpointSelector": { "matchLabels": { "nomad:app": "web" } },
    "ingress": [ { "fromEndpoints": [ { "matchLabels": { "nomad:app": "client" } } ] } ]
  }
}
JSON
jq -n --rawfile doc web.json '{Path: "net/tenants/acme/web", Items: {policy: $doc, revision: "1"}}' \
  | curl -fsS -X PUT -H "X-Nomad-Token: $NOMAD_TOKEN" -d @- "$NOMAD_ADDR/v1/var/net/tenants/acme/web"

# what this node applied
curl -fsS -H "X-Nomad-Token: $NOMAD_TOKEN" "$NOMAD_ADDR/v1/var/net/ack/<node id>" | jq -r .Items.state
```

## What it does not do

- It does not write policy for you.
- It does not check that a policy is semantically right. The agent does that when it loads the file; watch the agent's
  log and its policy metrics.
- It does not order policy and workloads. If a workload must not start before its policy is on the node, wait for the
  ack before you submit the job. Without the policy the workload is denied (with default deny), not exposed.
