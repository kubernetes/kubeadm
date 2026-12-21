#!/usr/bin/env bash
# Copyright 2026 The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

set -euo pipefail

kinder_root=$(cd "$(dirname "$0")/.." && pwd)
kube_root=$(cd "${KUBE_ROOT:-$kinder_root/../../kubernetes}" && pwd)
suite="$kube_root/test/e2e_kubeadm/workflows/regression.yaml"
[[ -f "$suite" ]] || { echo "Missing $suite. Set KUBE_ROOT to the Kubernetes checkout." >&2; exit 1; }

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
export KINDER_RUN_ID
KINDER_RUN_ID=$(basename "$work" | tr '[:upper:].' '[:lower:]-')
if [[ -z ${KINDER_BINARY:-} ]]; then
  (cd "$kinder_root" && GOWORK=off go build -o "$work/kinder" .)
else
  ln -s "$(realpath "$KINDER_BINARY")" "$work/kinder"
fi
export PATH="$work:$PATH"

if [[ -z ${KINDER_KUBEADM_BINARY:-} ]]; then
  make -C "$kube_root" WHAT=cmd/kubeadm
  KINDER_KUBEADM_BINARY="$kube_root/_output/bin/kubeadm"
fi
KINDER_KUBEADM_BINARY=$(realpath "$KINDER_KUBEADM_BINARY")
export KINDER_KUBEADM_BINARY
"$KINDER_KUBEADM_BINARY" version

# Share immutable inputs across scenarios. Each child owns its cluster and logs.
if [[ -z ${KINDER_NODE_IMAGE:-} ]]; then
  base=kindest/base:v20260820-69b56db7
  docker pull "$base"
  KINDER_NODE_IMAGE="kindest/node:$KINDER_RUN_ID"
  kinder build node-image-variant --base-image="$base" --image="$KINDER_NODE_IMAGE" --with-init-artifacts=ci/latest
  trap 'docker image rm "$KINDER_NODE_IMAGE" || true; rm -rf "$work"' EXIT
fi
export KINDER_NODE_IMAGE
export KINDER_BUSYBOX_IMAGE="${KINDER_BUSYBOX_IMAGE:-registry.k8s.io/e2e-test-images/busybox:1.37.0-2}"
docker image inspect "$KINDER_BUSYBOX_IMAGE" >/dev/null 2>&1 || docker pull "$KINDER_BUSYBOX_IMAGE"
kinder test workflow "$suite" --verbose
