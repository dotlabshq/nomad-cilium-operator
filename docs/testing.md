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

- More than one node (tunnels, encryption between nodes).
- Egress to the internet, DNS, and L7 policy.
- Orphan endpoints.
- Nomad ACLs (the dev agent runs without them).
- Kernel differences: the VM's kernel is not your nodes' kernel.

Run your own reachability checks on a staging node before a production upgrade.
