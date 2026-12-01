#!/usr/bin/env bash
# Runs the conformance test in a throwaway OrbStack machine (macOS).
#   ./test/conformance/run-orbstack.sh          # create the machine if needed, build, run
#   ./test/conformance/run-orbstack.sh delete   # delete the machine
set -euo pipefail
MACHINE=${MACHINE:-nco-conformance}
DISTRO=${DISTRO:-ubuntu:noble}
ROOT=$(cd "$(dirname "$0")/../.." && pwd)

if [ "${1:-}" = delete ]; then orb delete -f "$MACHINE"; exit 0; fi

orb list | awk '{print $1}' | grep -qx "$MACHINE" || orb create "$DISTRO" "$MACHINE"
ARCH=$(orb run -m "$MACHINE" dpkg --print-architecture)
mkdir -p "$ROOT/dist"
(cd "$ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH="$ARCH" go build -trimpath -o "dist/nomad-cilium-operator-linux-$ARCH" ./cmd/nomad-cilium-operator)

# OrbStack mounts the macOS home directory in the machine at the same path.
orb run -m "$MACHINE" -u root env \
  OPERATOR_BIN="$ROOT/dist/nomad-cilium-operator-linux-$ARCH" \
  ${CILIUM_IMAGE:+CILIUM_IMAGE="$CILIUM_IMAGE"} ${NOMAD_VERSION:+NOMAD_VERSION="$NOMAD_VERSION"} \
  bash "$ROOT/test/conformance/vm.sh" "$@"
