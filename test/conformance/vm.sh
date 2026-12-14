#!/usr/bin/env bash
# Conformance test: Nomad + etcd + Cilium (no Kubernetes) + the operator on one
# throwaway Linux machine. Run as root INSIDE a disposable VM, never on a host
# you care about: it installs packages, starts privileged containers and
# changes the machine's networking.
#
#   sudo OPERATOR_BIN=/path/to/nomad-cilium-operator ./vm.sh        # run
#   sudo ./vm.sh down                                               # stop everything
#
# Versions can be overridden: CILIUM_IMAGE, ETCD_IMAGE, NOMAD_VERSION,
# CNI_PLUGINS_VERSION. The script exits non-zero when a check fails.
set -uo pipefail

CILIUM_IMAGE=${CILIUM_IMAGE:-quay.io/cilium/cilium:v1.20.5}
ETCD_IMAGE=${ETCD_IMAGE:-quay.io/coreos/etcd:v3.5.17}
NOMAD_VERSION=${NOMAD_VERSION:-latest}
CNI_PLUGINS_VERSION=${CNI_PLUGINS_VERSION:-v1.6.2}
APP_IMAGE=${APP_IMAGE:-busybox:1.36.1}
POD_RANGE=${POD_RANGE:-10.250.1.0/24}
DEVICE=${DEVICE:-$(ip -o route get 1.1.1.1 2>/dev/null | sed -n 's/.* dev \([^ ]*\).*/\1/p')}

HERE=$(cd "$(dirname "$0")" && pwd)
W=/opt/nco-conformance
POLICIES=$W/policies
export NOMAD_ADDR=http://127.0.0.1:4646

[ "$(id -u)" = 0 ] || { echo "run as root, inside a throwaway VM"; exit 2; }

down() {
  nomad job stop -purge acme-api acme-client globex-client nolabel late fake-edge >/dev/null 2>&1
  nomad job stop -purge -namespace platform edge >/dev/null 2>&1
  curl -fsS -X DELETE "$NOMAD_ADDR/v1/var/nco/baseline/edge" >/dev/null 2>&1
  curl -fsS -X DELETE "$NOMAD_ADDR/v1/var/nco/tenants/acme/client-accepts-api" >/dev/null 2>&1
  sleep 2
  pkill -CONT -f "$W/bin/nomad-cilium-operator" 2>/dev/null
  pkill -f "$W/bin/nomad-cilium-operator" 2>/dev/null
  pkill -x nomad 2>/dev/null
  iptables -D OUTPUT -o lo -p tcp --dport 4646 -m owner --uid-owner 0 -m comment --comment nco-conformance -j REJECT --reject-with tcp-reset 2>/dev/null
  ip link del nco-dns 2>/dev/null
  # Containers of the dev agent's allocations outlive it; remove them, and the
  # agent's saved endpoints, so that every run starts clean.
  docker ps -aq --filter name='^app-' --filter name='^nomad_init_' | xargs -r docker rm -f >/dev/null 2>&1
  docker rm -f nco-cilium nco-etcd >/dev/null 2>&1
  rm -rf /var/run/cilium/state
  echo "stopped"
}
if [ "${1:-}" = down ]; then down; exit 0; fi

PASS=0; FAIL=0
ok()   { PASS=$((PASS+1)); echo "  PASS  $*"; }
bad()  { FAIL=$((FAIL+1)); echo "  FAIL  $*"; }
check() { # check "<description>" <command...>
  local d=$1; shift
  if "$@" >/dev/null 2>&1; then ok "$d"; else bad "$d"; fi
}
section() { echo; echo "== $*"; }
retry() { # retry <seconds> <command...>
  local n=$1; shift
  for _ in $(seq 1 "$n"); do "$@" >/dev/null 2>&1 && return 0; sleep 1; done
  return 1
}

cilium() { docker exec nco-cilium cilium-dbg "$@"; }
alloc_of() { nomad job allocs -json "$1" | jq -r '[.[] | select(.ClientStatus=="running")][0].ID'; }
ip_of() { curl -fsS "$NOMAD_ADDR/v1/allocation/$1" | jq -r '.NetworkStatus.Address'; }
put_var() { # put_var <path> <policy file> <revision>
  jq -n --arg p "$1" --rawfile doc "$2" --arg r "$3" '{Path: $p, Items: {policy: $doc, revision: $r}}' \
    | curl -fsS -X PUT -d @- "$NOMAD_ADDR/v1/var/$1" >/dev/null
}
ack() { curl -fsS "$NOMAD_ADDR/v1/var/nco/ack/$NODE_ID" | jq -r '.Items.state'; }
ep_labels() { # endpoint labels of an allocation, one per line
  cilium endpoint list -o json | jq -r --arg a "$1" \
    '.[] | select((.status["external-identifiers"]["cni-attachment-id"] // "") | startswith($a)) | .status.labels["security-relevant"][]'
}
has_label() { ep_labels "$1" | grep -qxF "$2"; }
no_label() { ! has_label "$1" "$2"; }
# Probe from inside the allocation's network namespace. (nomad alloc exec is
# not used: its exit status is not reliable enough to assert on.)
reach() {
  local pid; pid=$(docker inspect -f '{{.State.Pid}}' "app-$1") || return 1
  nsenter -t "$pid" -n curl -s -m 3 -o /dev/null "http://$2:8080/"
}
# never_reach: every one of 10 attempts must fail. always_reach: every one must succeed.
never_reach() { for _ in 1 2 3 4 5 6 7 8 9 10; do reach "$1" "$2" && return 1; done; return 0; }
always_reach() { for _ in 1 2 3 4 5 6 7 8 9 10; do reach "$1" "$2" || return 1; done; return 0; }
blocked() { never_reach "$1" "$2"; }
metric() { curl -fsS http://127.0.0.1:9477/metrics | grep -F "$1"; }

run_raw() { # run_raw <job> <namespace> <meta lines>
  cat > "$W/$1.nomad.hcl" <<HCL
job "$1" {
  namespace = "$2"
  type      = "service"
  group "app" {
    meta {
      $3
    }
    network { mode = "cni/cilium" }
    task "app" {
      driver = "docker"
      config {
        image   = "$APP_IMAGE"
        command = "/bin/sh"
        args    = ["-c", "mkdir -p /www && echo $1 > /www/index.html && exec httpd -f -p 8080 -h /www"]
      }
      resources {
        cpu    = 50
        memory = 32
      }
    }
  }
}
HCL
  nomad job run -detach "$W/$1.nomad.hcl" >/dev/null 2>&1
}
running_in() { # running_in <namespace> <job>
  retry 60 sh -c "[ \"\$(nomad job allocs -namespace $1 -json $2 | jq -r '[.[] | select(.ClientStatus==\"running\")] | length')\" -ge 1 ]"
}

run_job() { # run_job <job> [tenant] [app]
  local job=$1 tenant=${2:-} app=${3:-} meta=""
  [ -n "$tenant" ] && meta="tenant = \"$tenant\""
  [ -n "$app" ] && meta="$meta
      app = \"$app\""
  cat > "$W/$job.nomad.hcl" <<HCL
job "$job" {
  type = "service"
  group "app" {
    meta {
      $meta
    }
    network { mode = "cni/cilium" }
    task "app" {
      driver = "docker"
      config {
        image   = "$APP_IMAGE"
        command = "/bin/sh"
        args    = ["-c", "mkdir -p /www && echo $job > /www/index.html && exec httpd -f -p 8080 -h /www"]
      }
      resources {
        cpu    = 50
        memory = 32
      }
    }
  }
}
HCL
  nomad job run -detach "$W/$job.nomad.hcl" >/dev/null 2>&1
}

start_operator() {
  NCO_META_KEYS=tenant,app NCO_META_FROM=group NCO_REQUIRED_KEYS=tenant \
  NCO_PROFILES=apps,platform NCO_PROFILE_APPS_NAMESPACES=default \
  NCO_PROFILE_PLATFORM_NAMESPACES=platform NCO_PROFILE_PLATFORM_META_KEYS=role \
  NCO_PROFILE_PLATFORM_REQUIRED_KEYS=role NCO_PROFILE_PLATFORM_ALLOWED_VALUES=role=edge \
  NCO_PROFILE_PLATFORM_LABEL_SOURCE=platform NCO_PROFILE_PLATFORM_K8S_NAMESPACE_FROM=static:platform \
  NCO_K8S_NAMESPACE_FROM=meta:tenant NCO_CLUSTER_NAME=${NCO_CLUSTER_NAME_OVERRIDE:-conformance} \
  NCO_POLICY_DIR="$POLICIES" NCO_POLICY_NAMESPACED_PATH=nco/tenants NCO_POLICY_CLUSTERWIDE_PATH=nco/baseline \
  NCO_POLICY_ACK_PATH=nco/ack NCO_POLICY_NAMESPACED_DENY_FIELDS=fromEntities,toEntities,toCIDR,toCIDRSet \
    env ${NAMES_ENV:-} nohup "$W/bin/nomad-cilium-operator" >>"$W/operator.log" 2>&1 &
}

start_agent() {
  docker rm -f nco-cilium >/dev/null 2>&1
  docker run -d --name nco-cilium --privileged --network host --pid host \
    -v /sys/fs/bpf:/sys/fs/bpf:shared -v /sys/fs/cgroup:/sys/fs/cgroup -v /var/run/cilium:/var/run/cilium \
    -v /lib/modules:/lib/modules:ro -v /run/xtables.lock:/run/xtables.lock \
    -v "$W/etc:/etc/nco:ro" -v "$POLICIES:/etc/nco-policies:ro" \
    "$CILIUM_IMAGE" cilium-agent \
      --enable-k8s=false \
      --kvstore=etcd --kvstore-opt=etcd.config=/etc/nco/etcd.yaml --identity-allocation-mode=kvstore \
      --ipam=kubernetes --ipv4-range="$POD_RANGE" --enable-ipv6=false \
      --routing-mode=tunnel --tunnel-protocol=vxlan \
      --devices="$DEVICE" --enable-ipv4-masquerade --enable-bpf-masquerade=false \
      --cluster-name=conformance \
      --enable-policy=always \
      --static-cnp-path=/etc/nco-policies >/dev/null
  retry 120 cilium status --brief
}

# ---------------------------------------------------------------- setup
section "setup"
ARCH=$(dpkg --print-architecture)
mkdir -p "$W/bin" "$W/etc" "$POLICIES" /opt/cni/bin /opt/cni/config /var/run/cilium
: > "$W/operator.log"

if ! command -v docker >/dev/null || ! command -v jq >/dev/null || ! command -v unzip >/dev/null; then
  export DEBIAN_FRONTEND=noninteractive
  apt-get update -qq && apt-get install -y -qq docker.io jq unzip curl iproute2 >/dev/null
fi
if ! command -v dig >/dev/null || ! command -v iptables >/dev/null || ! command -v python3 >/dev/null; then
  DEBIAN_FRONTEND=noninteractive apt-get install -y -qq dnsutils iptables python3 >/dev/null
fi
systemctl start docker 2>/dev/null || service docker start 2>/dev/null
retry 30 docker info || { echo "docker does not start"; exit 1; }
mountpoint -q /sys/fs/bpf || mount -t bpf bpf /sys/fs/bpf

if ! command -v nomad >/dev/null; then
  v=$NOMAD_VERSION
  [ "$v" = latest ] && v=$(curl -fsS https://checkpoint-api.hashicorp.com/v1/check/nomad | jq -r .current_version)
  curl -fsSL -o /tmp/nomad.zip "https://releases.hashicorp.com/nomad/${v}/nomad_${v}_linux_${ARCH}.zip"
  unzip -oq /tmp/nomad.zip nomad -d /usr/local/bin
fi
if [ ! -x /opt/cni/bin/portmap ]; then
  curl -fsSL "https://github.com/containernetworking/plugins/releases/download/${CNI_PLUGINS_VERSION}/cni-plugins-linux-${ARCH}-${CNI_PLUGINS_VERSION}.tgz" \
    | tar -xz -C /opt/cni/bin
fi

[ -n "${OPERATOR_BIN:-}" ] && install -m 0755 "$OPERATOR_BIN" "$W/bin/nomad-cilium-operator"
[ -x "$W/bin/nomad-cilium-operator" ] || { echo "set OPERATOR_BIN to a linux/$ARCH build of the operator"; exit 2; }

down >/dev/null 2>&1
rm -f "$POLICIES"/*

docker pull -q "$ETCD_IMAGE" >/dev/null; docker pull -q "$CILIUM_IMAGE" >/dev/null || { echo "cannot pull $CILIUM_IMAGE"; exit 1; }
docker run -d --name nco-etcd --network host "$ETCD_IMAGE" etcd --name conformance --data-dir /tmp/etcd \
  --listen-client-urls http://127.0.0.1:2379 --advertise-client-urls http://127.0.0.1:2379 \
  --listen-peer-urls http://127.0.0.1:2380 --initial-advertise-peer-urls http://127.0.0.1:2380 \
  --initial-cluster conformance=http://127.0.0.1:2380 >/dev/null
printf 'endpoints:\n- http://127.0.0.1:2379\n' > "$W/etc/etcd.yaml"

cp "$HERE"/policies/*.yaml "$POLICIES"/
start_agent || { echo "the Cilium agent does not become ready"; docker logs --tail 40 nco-cilium; exit 1; }
docker cp nco-cilium:/opt/cni/bin/cilium-cni /opt/cni/bin/cilium-cni
cat > /opt/cni/config/cilium.conflist <<'JSON'
{
  "cniVersion": "0.3.1",
  "name": "cilium",
  "plugins": [
    { "type": "cilium-cni", "enable-debug": false },
    { "type": "portmap", "capabilities": { "portMappings": true }, "snat": true }
  ]
}
JSON

cat > "$W/etc/nomad.hcl" <<'HCL'
client {
  cni_path       = "/opt/cni/bin"
  cni_config_dir = "/opt/cni/config"
}
HCL
nohup nomad agent -dev -config "$W/etc/nomad.hcl" >"$W/nomad.log" 2>&1 &
retry 60 nomad node status -self || { echo "nomad does not start"; tail -20 "$W/nomad.log"; exit 1; }
retry 30 sh -c 'nomad node status -self -json | jq -e ".Attributes[\"plugins.cni.version.cilium-cni\"]"' \
  || { echo "nomad does not see the cilium CNI plugin"; exit 1; }
docker pull -q "$APP_IMAGE" >/dev/null
NODE_ID=$(nomad node status -self -json | jq -r .ID)

echo "cilium: $(cilium version 2>/dev/null | head -1)"
echo "nomad:  $(nomad version | head -1)"
echo "kernel: $(uname -r)  arch: $ARCH  device: $DEVICE"

# ---------------------------------------------------------------- checks
section "1. an endpoint is born with reserved:init and stays there without the operator"
run_job acme-api acme api
retry 60 sh -c '[ "$(nomad job allocs -json acme-api | jq -r ".[0].ClientStatus")" = running ]'
API=$(alloc_of acme-api)
check "the endpoint carries the alloc id as cni-attachment-id" retry 20 sh -c "[ -n \"\$(docker exec nco-cilium cilium-dbg endpoint list -o json | jq -r '.[].status[\"external-identifiers\"][\"cni-attachment-id\"] // empty' | grep '^$API')\" ]"
check "it has reserved:init" has_label "$API" reserved:init
sleep 3
check "it still has reserved:init after 3 s (nothing else labels it)" has_label "$API" reserved:init

section "2. the operator labels it and init goes away"
start_operator
check "label nomad:tenant=acme" retry 15 has_label "$API" nomad:tenant=acme
check "label nomad:app=api" has_label "$API" nomad:app=api
check "namespace label from the tenant" has_label "$API" k8s:io.kubernetes.pod.namespace=acme
check "cluster label" has_label "$API" k8s:io.cilium.k8s.policy.cluster=conformance
check "reserved:init is gone" retry 10 no_label "$API" reserved:init

section "3. a new allocation is labelled while the operator runs"
run_job acme-client acme client
run_job globex-client globex client
run_job nolabel
for j in acme-client globex-client nolabel; do
  retry 60 sh -c "[ \"\$(nomad job allocs -json $j | jq -r '.[0].ClientStatus')\" = running ]"
done
ACLIENT=$(alloc_of acme-client); GCLIENT=$(alloc_of globex-client); NOLABEL=$(alloc_of nolabel)
check "acme-client labelled" retry 15 has_label "$ACLIENT" nomad:tenant=acme
check "globex-client labelled with its own namespace" retry 15 has_label "$GCLIENT" k8s:io.kubernetes.pod.namespace=globex
check "init gone on both" retry 10 sh -c "! docker exec nco-cilium cilium-dbg endpoint list -o json | jq -r '.[] | select((.status[\"external-identifiers\"][\"cni-attachment-id\"] // \"\") | (startswith(\"$ACLIENT\") or startswith(\"$GCLIENT\"))) | .status.labels[\"security-relevant\"][]' | grep -qx reserved:init"
echo "  label latency: $(metric 'label_latency_seconds_sum' | awk '{print $2}') s over $(metric 'label_latency_seconds_count' | awk '{print $2}') endpoints (first one waited for the operator to start)"

section "4. fail closed: a job without the required key stays in init"
sleep 3
check "nolabel keeps reserved:init" has_label "$NOLABEL" reserved:init
check "nolabel has no tenant label" sh -c "! docker exec nco-cilium cilium-dbg endpoint list -o json | jq -r '.[] | select((.status[\"external-identifiers\"][\"cni-attachment-id\"] // \"\") | startswith(\"$NOLABEL\")) | .status.labels[\"security-relevant\"][]' | grep -q '^nomad:'"
check "the operator reports one invalid endpoint" sh -c "curl -fsS http://127.0.0.1:9477/metrics | grep -qx 'nomad_cilium_operator_endpoints{state=\"invalid\"} 1'"

section "5. policy by identity (static policy files, explicit label source)"
API_IP=$(ip_of "$API"); ACLIENT_IP=$(ip_of "$ACLIENT")
echo "  acme-api $API_IP, acme-client $ACLIENT_IP"
check "acme/client -> acme/api is open" retry 20 reach "$ACLIENT" "$API_IP"
check "and it stays open (10 of 10)" always_reach "$ACLIENT" "$API_IP"
check "globex/client -> acme/api is dropped (same app label, other namespace)" blocked "$GCLIENT" "$API_IP"
check "unlabelled (init) -> acme/api is dropped" blocked "$NOLABEL" "$API_IP"
check "acme/api -> acme/client is dropped (one-way allow)" blocked "$API" "$ACLIENT_IP"

section "6. the static policy directory follows deletes and renames"
mv "$POLICIES/acme.yaml" "$W/acme.yaml.off"
check "policy file removed: acme/client -> acme/api becomes dropped" retry 30 blocked "$ACLIENT" "$API_IP"
cp "$W/acme.yaml.off" "$POLICIES/.acme.yaml.tmp" && mv "$POLICIES/.acme.yaml.tmp" "$POLICIES/acme.yaml"
check "policy file put back with a rename: open again" retry 30 reach "$ACLIENT" "$API_IP"

section "7. reschedule: new address, same labels"
OLD_IP=$API_IP
nomad alloc stop -detach "$API" >/dev/null
retry 60 sh -c "a=\$(nomad job allocs -json acme-api | jq -r '[.[] | select(.ClientStatus==\"running\")][0].ID'); [ -n \"\$a\" ] && [ \"\$a\" != null ] && [ \"\$a\" != \"$API\" ]"
API=$(alloc_of acme-api); API_IP=$(ip_of "$API")
echo "  acme-api moved $OLD_IP -> $API_IP"
check "the new allocation is labelled" retry 15 has_label "$API" nomad:app=api
check "acme/client -> new acme/api is open" retry 20 reach "$ACLIENT" "$API_IP"
check "globex/client -> new acme/api is dropped" blocked "$GCLIENT" "$API_IP"

section "8. agent restart: labels are restored and enforced"
docker restart nco-cilium >/dev/null
retry 120 cilium status --brief
check "labels still there after the agent restart" retry 30 has_label "$API" nomad:tenant=acme
check "init did not come back" no_label "$API" reserved:init
check "acme/client -> acme/api is open" retry 30 reach "$ACLIENT" "$API_IP"
check "globex/client -> acme/api is dropped" blocked "$GCLIENT" "$API_IP"

section "9. operator down: new allocations wait in init; it catches up on start"
pkill -f "$W/bin/nomad-cilium-operator"; sleep 1
run_job late acme client
retry 60 sh -c '[ "$(nomad job allocs -json late | jq -r ".[0].ClientStatus")" = running ]'
LATE=$(alloc_of late)
sleep 3
check "with the operator down the new endpoint stays in init" has_label "$LATE" reserved:init
check "and it reaches nothing" blocked "$LATE" "$API_IP"
check "existing endpoints keep working" reach "$ACLIENT" "$API_IP"
start_operator
check "after the operator starts it is labelled" retry 15 has_label "$LATE" nomad:tenant=acme
check "and init is gone" retry 10 no_label "$LATE" reserved:init
check "and it reaches acme/api" retry 20 reach "$LATE" "$API_IP"

section "10. policy sync from Nomad Variables"
V=nco/tenants/acme/client-accepts-api
cat > "$W/var-ok.json" <<'JSON'
{"apiVersion":"cilium.io/v2","kind":"CiliumNetworkPolicy",
 "metadata":{"name":"client-accepts-api","namespace":"acme"},
 "spec":{"endpointSelector":{"matchLabels":{"nomad:app":"client"}},
         "ingress":[{"fromEndpoints":[{"matchLabels":{"nomad:app":"api"}}],
                     "toPorts":[{"ports":[{"port":"8080","protocol":"TCP"}]}]}]}}
JSON
sed 's/"namespace":"acme"/"namespace":"globex"/' "$W/var-ok.json" > "$W/var-other-ns.json"
sed 's/"ingress":\[{/"ingress":[{"fromEntities":["world"],/' "$W/var-ok.json" > "$W/var-denied-field.json"
check "before: acme/api -> acme/client is dropped" blocked "$API" "$ACLIENT_IP"
put_var "$V" "$W/var-ok.json" 1
check "a policy variable becomes a file in the policy directory" retry 15 sh -c "ls $POLICIES | grep -q '^nco-.*client-accepts-api'"
check "the agent accepts the file name" sh -c "sleep 3; ! docker logs nco-cilium 2>&1 | grep -q 'validation failed.*nco-'"
check "and the agent enforces it: acme/api -> acme/client is open" retry 30 reach "$API" "$ACLIENT_IP"
check "and it stays open (10 of 10)" always_reach "$API" "$ACLIENT_IP"
check "the node acks revision 1" retry 15 sh -c "curl -fsS $NOMAD_ADDR/v1/var/nco/ack/$NODE_ID | jq -r .Items.state | jq -e '.applied[\"$V\"] == \"1\"'"
check "hand-placed policy files are left alone" sh -c "[ -f $POLICIES/acme.yaml ] && [ -f $POLICIES/egress.yaml ]"
put_var "$V" "$W/var-other-ns.json" 2
check "a document for another namespace is rejected and reported" retry 15 sh -c "curl -fsS $NOMAD_ADDR/v1/var/nco/ack/$NODE_ID | jq -r .Items.state | jq -e '(.rejected[\"$V\"] | test(\"namespace\")) and .applied[\"$V\"] == \"1\"'"
check "the previous version stays enforced (10 of 10)" always_reach "$API" "$ACLIENT_IP"
put_var "$V" "$W/var-denied-field.json" 3
check "a denied rule field is rejected" retry 15 sh -c "curl -fsS $NOMAD_ADDR/v1/var/nco/ack/$NODE_ID | jq -r .Items.state | jq -e '.rejected[\"$V\"] | test(\"fromEntities\")'"
curl -fsS -X DELETE "$NOMAD_ADDR/v1/var/$V" >/dev/null
check "variable deleted: the file goes" retry 15 sh -c "! ls $POLICIES | grep -q client-accepts-api"
check "and acme/api -> acme/client is dropped again" retry 30 blocked "$API" "$ACLIENT_IP"
check "the agent did not complain about temporary files" sh -c "! docker logs nco-cilium 2>&1 | grep -q 'nco-tmp'"
echo "  ack: $(ack)"

section "11. profiles: a platform namespace with its own keys and label source"
nomad namespace apply -description "platform jobs" platform >/dev/null
run_raw edge platform 'role = "edge"'
run_raw fake-edge default 'role = "edge"
      tenant = "acme"
      app = "other"'
running_in platform edge; running_in default fake-edge
EDGE=$(nomad job allocs -namespace platform -json edge | jq -r '[.[] | select(.ClientStatus=="running")][0].ID')
FAKE=$(alloc_of fake-edge)
check "the platform job gets platform:role=edge" retry 15 has_label "$EDGE" platform:role=edge
check "and the static namespace label" has_label "$EDGE" k8s:io.kubernetes.pod.namespace=platform
check "an app with the same meta gets no role label" retry 15 has_label "$FAKE" nomad:tenant=acme
check "and nothing with the platform source" sh -c "! docker exec nco-cilium cilium-dbg endpoint list -o json | jq -r '.[] | select((.status[\"external-identifiers\"][\"cni-attachment-id\"] // \"\") | startswith(\"$FAKE\")) | .status.labels[\"security-relevant\"][]' | grep -q '^platform:'"
cat > "$W/edge-policy.json" <<'JSON'
{"apiVersion":"cilium.io/v2","kind":"CiliumClusterwideNetworkPolicy",
 "metadata":{"name":"edge-to-api"},
 "spec":{"endpointSelector":{"matchLabels":{"nomad:app":"api"}},
         "ingress":[{"fromEndpoints":[{"matchLabels":{"platform:role":"edge"}}],
                     "toPorts":[{"ports":[{"port":"8080","protocol":"TCP"}]}]}]}}
JSON
put_var nco/baseline/edge "$W/edge-policy.json" 1
check "edge -> acme/api is open through the clusterwide rule" retry 30 reach "$EDGE" "$API_IP"
check "and it stays open (10 of 10)" always_reach "$EDGE" "$API_IP"
check "the app copying the edge meta -> acme/api is dropped" blocked "$FAKE" "$API_IP"
curl -fsS -X DELETE "$NOMAD_ADDR/v1/var/nco/baseline/edge" >/dev/null
check "rule removed: edge -> acme/api is dropped" retry 30 blocked "$EDGE" "$API_IP"

section "12. a label value changes on running endpoints (the cluster name is renamed)"
# The agent keeps an existing key's old value unless the key is removed first.
pkill -f "$W/bin/nomad-cilium-operator"; sleep 1
NCO_CLUSTER_NAME_OVERRIDE=renamed start_operator
check "the cluster label gets the new value" retry 15 has_label "$ACLIENT" k8s:io.cilium.k8s.policy.cluster=renamed
check "the old value is gone" no_label "$ACLIENT" k8s:io.cilium.k8s.policy.cluster=conformance
sleep 3
C1=$(metric 'label_changes_on_live_endpoint_total ' | grep -v '^#' | awk '{print $2}'); sleep 4
C2=$(metric 'label_changes_on_live_endpoint_total ' | grep -v '^#' | awk '{print $2}')
check "no write loop afterwards ($C1 -> $C2)" [ "$C1" = "$C2" ]
pkill -f "$W/bin/nomad-cilium-operator"; sleep 1
start_operator
check "and back: the original cluster name returns" retry 15 has_label "$ACLIENT" k8s:io.cilium.k8s.policy.cluster=conformance
check "acme/client -> acme/api is open again" retry 30 reach "$ACLIENT" "$API_IP"

section "13. the operator is quiet in steady state"
sleep 5
A1=$(metric 'labels_applied_total' | awk '{s+=$2} END {print s+0}')
sleep 5
A2=$(metric 'labels_applied_total' | awk '{s+=$2} END {print s+0}')
check "no label writes in 5 s of steady state ($A1 -> $A2)" [ "$A1" = "$A2" ]
check "the event stream is connected" sh -c "curl -fsS http://127.0.0.1:9477/metrics | grep -qx 'nomad_cilium_operator_event_stream_connected 1'"

section "14. scoped names (RFC-0023): a resolver on the node, answered per boundary"
# The names listener gets an address of its own on the node, as in production
# (10.250.0.53); the machine's own resolver is the upstream.
ip link add nco-dns type dummy 2>/dev/null; ip link set nco-dns up
ip addr add 10.250.0.53/32 dev nco-dns 2>/dev/null
UPSTREAM=$(awk '/^nameserver/ {print $2; exit}' /etc/resolv.conf)
NAMES_ENV="NCO_NAMES_LISTEN=10.250.0.53:53 NCO_NAMES_KEY=app NCO_NAMES_BOUNDARY_KEYS=tenant
  NCO_NAMES_UPSTREAM=$UPSTREAM NCO_NAMES_SYNC_INTERVAL=3s NCO_NAMES_STATE_FILE=$W/names.json NCO_NAMES_ASKER_TCP=4"
NOMAD_BLOCK=(OUTPUT -o lo -p tcp --dport 4646 -m owner --uid-owner 0 -m comment --comment nco-conformance -j REJECT --reject-with tcp-reset)
probe() { "$W/bin/nomad-cilium-operator" names-probe -target 10.250.0.53:53 -public example.com "$@"; }
# dig from inside an allocation's network namespace: the asker is the endpoint.
dns() { # dns <alloc> <dig args...>
  local pid; pid=$(docker inspect -f '{{.State.Pid}}' "app-$1") || return 1; shift
  nsenter -t "$pid" -n dig @10.250.0.53 +time=2 +tries=1 "$@"
}
status_of() { dns "$1" +noall +comments "${@:2}" | sed -n 's/.*status: \([A-Z]*\).*/\1/p'; }
addrs_of() { dns "$1" +short "${@:2}" | grep -E '^[0-9.]+$' | sort | tr '\n' ' ' | sed 's/ $//'; }
resolves() { [ "$(addrs_of "$1" "$2")" = "$3" ]; }        # resolves <alloc> <name> <sorted addresses>
status_is() { [ "$(status_of "$1" "${@:3}")" = "$2" ]; }  # status_is <alloc> <STATUS> <dig args...>
ttl_is() { [ "$(dns "$1" +noall +answer "$2" | awk '{print $2}' | sort -u)" = "$3" ]; }
# A two-question query (the second question is "api."), sent from inside an
# allocation; prints the response code.
two_questions() {
  local pid; pid=$(docker inspect -f '{{.State.Pid}}' "app-$1") || return 1
  nsenter -t "$pid" -n python3 -c '
import socket, struct
q = b"\x03api\x00\x00\x01\x00\x01"
msg = struct.pack(">HHHHHH", 4242, 0x0100, 2, 0, 0, 0) + q + q
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM); s.settimeout(3)
s.sendto(msg, ("10.250.0.53", 53)); r = s.recv(512)
print(r[3] & 0x0f if struct.unpack(">H", r[:2])[0] == 4242 else "bad id")'
}
# hold_tcp <alloc> <n> <seconds>: open n idle TCP connections to the listener.
hold_tcp() {
  local pid; pid=$(docker inspect -f '{{.State.Pid}}' "app-$1") || return 1
  for _ in $(seq 1 "$2"); do
    nsenter -t "$pid" -n bash -c "exec 3<>/dev/tcp/10.250.0.53/53 && sleep $3" >/dev/null 2>&1 &
  done
  sleep 1
}
names_metric() { curl -fsS http://127.0.0.1:9477/metrics | grep -qx "nomad_cilium_operator_names_$1"; }

pkill -f "$W/bin/nomad-cilium-operator"; sleep 1
start_operator
retry 20 probe
LATE_IP=$(ip_of "$LATE"); GCLIENT_IP=$(ip_of "$GCLIENT")
CLIENTS=$(printf '%s\n' "$ACLIENT_IP" "$LATE_IP" | sort | tr '\n' ' ' | sed 's/ $//')
echo "  upstream $UPSTREAM; acme-api $API_IP; acme clients $CLIENTS; globex client $GCLIENT_IP"
check "the node's probe answers (names-probe exits 0)" probe
check "acme/client resolves api to acme-api" retry 10 resolves "$ACLIENT" api "$API_IP"
check "with TTL 5" ttl_is "$ACLIENT" api 5
check "globex/client gets NXDOMAIN for api (another boundary)" status_is "$GCLIENT" NXDOMAIN api
check "globex/client resolves its own client name" resolves "$GCLIENT" client "$GCLIENT_IP"
check "two jobs with one name in one boundary: both answered" resolves "$API" client "$CLIENTS"
check "an unknown name is NXDOMAIN" status_is "$ACLIENT" NXDOMAIN billing
check "AAAA for a known name is empty (NOERROR)" status_is "$ACLIENT" NOERROR AAAA api
check "the platform job (no tenant) is REFUSED for api" status_is "$EDGE" REFUSED api
check "the unlabelled job (init) gets no address for api" resolves "$NOLABEL" api ""
check "a public name is forwarded (acme/client)" status_is "$ACLIENT" NOERROR example.com
check "a public name is forwarded for the platform job" status_is "$EDGE" NOERROR example.com
F1=$(curl -fsS http://127.0.0.1:9477/metrics | grep '^nomad_cilium_operator_names_questions_total{kind="forwarded"}' | awk '{print $2}')
check "a two-question query gets FORMERR (S5)" [ "$(two_questions "$ACLIENT")" = 1 ]
F2=$(curl -fsS http://127.0.0.1:9477/metrics | grep '^nomad_cilium_operator_names_questions_total{kind="forwarded"}' | awk '{print $2}')
check "and it is not forwarded ($F1 -> $F2)" [ "$F1" = "$F2" ]
hold_tcp "$ACLIENT" 4 8
check "per-asker limit (S2): acme/client holding 4 TCP connections gets no 5th" sh -c "! nsenter -t \$(docker inspect -f '{{.State.Pid}}' app-$ACLIENT) -n dig @10.250.0.53 +tcp +time=2 +tries=1 +short api | grep -q '^[0-9]'"
check "while its neighbour in the same org still resolves over TCP" sh -c "nsenter -t \$(docker inspect -f '{{.State.Pid}}' app-$API) -n dig @10.250.0.53 +tcp +time=2 +tries=1 +short client | grep -q '^[0-9]'"
check "and another org still resolves over TCP" sh -c "nsenter -t \$(docker inspect -f '{{.State.Pid}}' app-$GCLIENT) -n dig @10.250.0.53 +tcp +time=2 +tries=1 +short client | grep -q '^[0-9]'"
check "and acme/client itself still resolves over UDP" resolves "$ACLIENT" api "$API_IP"
check "the drop is counted for acme/client" sh -c "curl -fsS http://127.0.0.1:9477/metrics | grep -q 'names_asker_dropped_total{asker=\"$ACLIENT_IP\"}'"
sleep 9
check "when its connections close it resolves over TCP again" sh -c "nsenter -t \$(docker inspect -f '{{.State.Pid}}' app-$ACLIENT) -n dig @10.250.0.53 +tcp +time=2 +tries=1 +short api | grep -q '^[0-9]'"

OLD_IP=$API_IP
nomad alloc stop -detach "$API" >/dev/null
retry 60 sh -c "a=\$(nomad job allocs -json acme-api | jq -r '[.[] | select(.ClientStatus==\"running\")][0].ID'); [ -n \"\$a\" ] && [ \"\$a\" != null ] && [ \"\$a\" != \"$API\" ]"
API=$(alloc_of acme-api); API_IP=$(ip_of "$API")
check "after a reschedule api resolves to the new address ($OLD_IP -> $API_IP)" retry 15 resolves "$ACLIENT" api "$API_IP"

# Nomad unreachable for the operator (root, on loopback); the dev agent runs on.
iptables -I "${NOMAD_BLOCK[@]}"
check "Nomad unreachable: the table says it is stale" retry 30 names_metric "table_stale 1"
check "and api still resolves from the table" resolves "$ACLIENT" api "$API_IP"
pkill -f "$W/bin/nomad-cilium-operator"; sleep 1
start_operator
check "operator restarted while Nomad is unreachable: api resolves from the state file" retry 15 resolves "$ACLIENT" api "$API_IP"
iptables -D "${NOMAD_BLOCK[@]}"
check "Nomad back: the table is fresh again" retry 30 names_metric "table_stale 0"

pkill -STOP -f "$W/bin/nomad-cilium-operator"
check "a hung listener: names-probe exits 2 (what the watchdog acts on)" sh -c "'$W/bin/nomad-cilium-operator' names-probe -target 10.250.0.53:53 -timeout 1s; [ \$? = 2 ]"
check "and the app gets no answer meanwhile, not a stale one" resolves "$ACLIENT" api ""
pkill -CONT -f "$W/bin/nomad-cilium-operator"
check "it answers again when it runs" retry 10 resolves "$ACLIENT" api "$API_IP"
check "the self-probe reports the listener up" retry 15 names_metric "listener_up 1"
echo "  $(curl -fsS http://127.0.0.1:9477/metrics | grep '^nomad_cilium_operator_names_questions_total' | tr '\n' ' ')"

section "result"
echo "  $PASS passed, $FAIL failed"
echo "  operator log: $W/operator.log    stop everything: sudo $0 down"
[ "$FAIL" = 0 ]
