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

set -o errexit
set -o nounset
set -o pipefail

echo "Starting the kinder workflow runner for Kubernetes CI..."

if [ "$#" -ne 1 ]; then
    echo "error: expected exactly one argument for the workflow name"
    echo "usage:"
    echo "# build Kubernetes from KUBE_ROOT and use it in a workflow from /ci/workflows/"
    echo "KUBE_ROOT=/some-path/kubernetes kinder-run-kubernetes-ci.sh some-workflow"
    echo "# KUBE_ROOT defaults to \$GOPATH/src/k8s.io/kubernetes"
    exit 1
fi

SCRIPT_PATH="$(dirname "$(readlink -f "$0")")"
KUBE_ROOT="$(readlink -f "${KUBE_ROOT:-$(go env GOPATH)/src/k8s.io/kubernetes}")"

KINDER_LOCAL_KUBE_BUILD="${KUBE_ROOT}" "${SCRIPT_PATH}/kinder-run.sh" "${1%.yaml}"
