# Deploying

Run one operator on every node that runs a Cilium agent, as a host service.

Download the binary for your architecture from the releases page and check it (see the README's Install section), then:

```sh
install -m 0755 nomad-cilium-operator-linux-$arch /usr/local/bin/nomad-cilium-operator
install -d -m 0700 /etc/nomad-cilium-operator
install -m 0600 env.example /etc/nomad-cilium-operator/env        # then edit it
install -m 0400 /dev/stdin /etc/nomad-cilium-operator/nomad-token # paste the token, Ctrl-D
install -m 0644 nomad-cilium-operator.service /etc/systemd/system/
systemctl daemon-reload && systemctl enable --now nomad-cilium-operator
```

Check it:

```sh
journalctl -u nomad-cilium-operator -n 20
curl -s 127.0.0.1:9477/metrics | grep nomad_cilium_operator_endpoints
```

## The Nomad token

With Nomad ACLs on, create a policy that can only read:

```hcl
namespace "*" {
  capabilities = ["read-job"]
}
agent {
  policy = "read"
}
```

With policy sync on, add the variable rules from `docs/policy-sync.md`, and add the policy directory to the unit's
writable paths (`ReadWritePaths=/etc/cilium/policies` in a drop-in), because the unit runs with a read-only file system.

`agent:read` is used once at start to learn the local node id; leave it out and set `NCO_NODE_ID` instead if you prefer.

## Scoped names

With `NCO_NAMES_LISTEN` set (see `docs/names.md`), also install the drop-in, which grants `CAP_NET_BIND_SERVICE`, turns on
systemd's watchdog and creates the state directory:

```sh
install -d /etc/systemd/system/nomad-cilium-operator.service.d
install -m 0644 names.conf /etc/systemd/system/nomad-cilium-operator.service.d/names.conf
systemctl daemon-reload && systemctl restart nomad-cilium-operator
nomad-cilium-operator names-probe -target 10.250.0.53:53 -public example.com   # exit 0: answers well
```

The listen address must exist on the node, and no other resolver may hold it, before the operator can answer (a `/32` on a
dummy interface works). Until then it retries every 2 seconds, logs it once a minute and reports
`nomad_cilium_operator_names_listener_up 0`; labelling is not affected. So the switch from another resolver on the same
address is: move that resolver to its new address, and the operator binds within 2 seconds. Restarting the operator interrupts DNS for the jobs that
use the listener for about a second: upgrade one node at a time.

The token's `read-job` on `namespace "*"` already covers the allocations of every node that names need.

## Upgrading

Restarting the operator is safe: endpoints that are already labelled keep their labels and their policy, and allocations
that start during the restart are labelled when it is back. Upgrade one node at a time.

Before upgrading **Cilium**, run the conformance test against the new version (see `docs/testing.md`).

## Why not a Nomad system job

It would work, but the job would need the Cilium agent socket mounted, which means allowing host volumes for jobs. The
socket can relabel any endpoint, so it is better kept out of the scheduler's reach. A host service also keeps identity
assignment independent of the scheduler it serves.
