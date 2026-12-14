# Testing

## Unit tests

```sh
just test
```

They run without Cilium or Nomad. The reconcile loop and the policy sync are tested against in-memory fakes; the two API clients are tested
against local HTTP servers (the Cilium one over a unix socket). The fake agent copies one behaviour of the real one that
the operator depends on: a label request that changes something keeps `reserved:init`, and a request that changes nothing
removes it.

Covered cases include: a new endpoint is labelled and leaves `init`; a quiet node makes no agent writes and no Nomad
calls; a missing required key or an invalid value leaves the endpoint in `init`; Nomad being down and coming back; a meta
change whose event was lost is picked up by the resync; an event starts a pass; events for other nodes are ignored;
orphans are reported, and deleted only when enabled; terminal allocations are never labelled.

For scoped names ([names.md](names.md)), `internal/names` is tested the same way, against a fake agent and a fake Nomad
with allocations on several nodes. The answer table is one test: a name of the asker's scope returns every healthy
instance on any node; another scope of the same org gets its own instance, another org `NXDOMAIN`; `AAAA` for a known
name is empty; untrusted, platform, `reserved:init`, host and unknown askers are refused; public names are forwarded and
single-label names never are; the probe name is answered only for the node itself. Other tests cover: health during a
rolling deploy (ready first, starting as a fallback, unhealthy never); a fresh asker read from Nomad once, also by ten
questions at the same time; Nomad down (the table keeps answering and is marked stale, a new asker gets `SERVFAIL`); the
agent down; an empty table (`SERVFAIL`, never `NXDOMAIN`); upstream failover; a stop event applied at once and not undone
by an older full list; an in-place meta change; the state file; the asker's address bound to its running allocation
(another address, a stopping allocation, a fresh allocation whose address is only in Nomad, an address reused by
another org's new endpoint); `FORMERR` and no forwarding for malformed questions; the per-asker limits (a flood of
slow questions from one asker is cut at its limit, other askers are admitted); the wire format; and the listener over real UDP and TCP
sockets, with the probe telling a healthy, a degraded (upstream mute) and a hung listener apart, and the systemd watchdog
pinged only while the listener answers.

## Conformance test

The unit tests cannot tell whether a new Cilium release still behaves the way the operator assumes. The conformance test
can. It starts, on one throwaway Linux machine:

- etcd, and a Cilium agent with `--enable-k8s=false`, default deny and a static policy directory;
- a Nomad dev agent with `cilium-cni` as a CNI network;
- the operator;
- small HTTP workloads for two tenants, plus one without the required meta key.

Then it checks, in order:

1. An endpoint is created with the allocation id and `reserved:init`, and nothing else labels it.
2. The operator writes the labels, including the namespace and cluster labels, and `init` goes away.
3. New allocations are labelled while the operator runs.
4. A job without the required key stays in `init`.
5. Policy by identity: the allowed call inside a tenant is open; the same call from another tenant, from the unlabelled
   workload, and in the reverse direction is dropped. The policy uses the explicit label source and is namespaced.
6. The static policy directory follows a file delete and a rename.
7. A rescheduled allocation gets a new address and the same labels, and policy still holds.
8. After an agent restart the labels are still there and enforced.
9. With the operator stopped, a new allocation stays in `init` and reaches nothing; existing ones keep working; when the
   operator starts it catches up.
10. Policy sync: a policy variable becomes a file the agent accepts and enforces; the node acknowledges the revision; a
    document for another namespace, or with a denied rule field, is refused while the previous version stays enforced;
    deleting the variable removes the file and the access; hand-placed files are left alone.
11. Profiles: a job in a platform namespace gets labels with the platform profile's own key and source; an application
    job with the same meta does not; a clusterwide rule that selects the platform source admits only the platform job.
12. A label value changes on running endpoints (the operator's cluster name is changed): the new value replaces the old
    one, with no write loop, and changing it back restores access.
13. In steady state the operator writes nothing, and the event stream is connected.
14. Scoped names, with the listener on a dummy interface at 10.250.0.53, `app` as the name key and `tenant` as the
    boundary, and the machine's resolver as the upstream. Asked with `dig` from inside each allocation's network
    namespace: `names-probe` passes; acme/client resolves `api` to acme-api with TTL 5; globex/client gets `NXDOMAIN`
    for `api` and its own address for `client`; two jobs named `client` in acme are both answered; an unknown name is
    `NXDOMAIN`; `AAAA` is empty; the platform job is `REFUSED`; the unlabelled job gets no address; public names are
    forwarded for an app and for the platform job; a two-question query gets `FORMERR` and is not forwarded; an endpoint
holding its 4 allowed TCP connections gets no fifth, while its neighbour and another org still resolve over TCP, and
the drop is counted; after a reschedule `api` resolves to the new address; with Nomad
    unreachable (an iptables rule for the operator) `api` still resolves and the table says stale, also after an
    operator restart (from the state file); when Nomad is back the table is fresh; with the process stopped
    (`SIGSTOP`), `names-probe` exits 2 and the app gets no answer at all rather than a stale one; after `SIGCONT` it
    answers and the self-probe reports the listener up.

Reachability is probed with `curl` from inside each allocation's network namespace. "Dropped" means ten attempts in a
row failed. `nomad alloc exec` is not used for this: its exit status turned out not to be reliable enough to assert on,
in both directions.

### Running it

**It must run in a disposable VM.** It installs packages, runs privileged containers and changes the machine's
networking. It downloads about 2 GB (Docker, Nomad, etcd and the Cilium image); make sure the host has at least 10 GB of
free disk first. On OrbStack a full host disk stops every machine and container, not only this one.

On macOS with [OrbStack](https://orbstack.dev):

```sh
just conformance                             # creates the machine "nco-conformance" if needed
./test/conformance/run-orbstack.sh down      # stop everything inside it
./test/conformance/run-orbstack.sh delete    # delete the machine
```

On any Debian or Ubuntu VM, as root:

```sh
just build-linux
sudo OPERATOR_BIN=$PWD/dist/nomad-cilium-operator-linux-amd64 ./test/conformance/vm.sh
```

To test another Cilium or Nomad version:

```sh
CILIUM_IMAGE=quay.io/cilium/cilium:v1.20.5 NOMAD_VERSION=1.10.0 ./test/conformance/run-orbstack.sh
```

The script prints `PASS` or `FAIL` per check and exits non-zero if any check failed.

### What it does not cover

- More than one node (tunnels, encryption between nodes). For names: instances on other nodes are covered by the unit
  tests only.
- systemd: the watchdog restart itself (the test runs the operator without systemd; it checks what the watchdog acts on).
- Resolver behaviour of base images (musl, glibc, search domains): that is RFC-0023's trial.
- Egress policy to the internet, DNS policy, and L7 policy.
- Orphan endpoints.
- Nomad ACLs (the dev agent runs without them).
- Kernel differences: the VM's kernel is not your nodes' kernel.

Run your own reachability checks on a staging node before a production upgrade.
