#!/usr/bin/env bash
# Copyright Envoy AI Gateway Authors
# SPDX-License-Identifier: Apache-2.0
# The full text of the Apache license is available in the LICENSE file at
# the root of the repo.

set -euo pipefail
unset MCP_TEST_WITHDRAWN MCP_TEST_PREFIX MCP_TEST_CONTROL MCP_TEST_LIVE MCP_TEST_RESTART
cd "$(dirname "$0")/../.."
suite=tests/e2e-mcp-translation
source "$suite/install.sh"
source "$suite/checks.sh"
source "$suite/auto.sh"
source "$suite/interactive.sh"
bash "$suite/checks_test.sh"

# Never point kubectl or Helm at a pre-existing cluster.
work=$(mktemp -d "${TMPDIR:-/tmp}/mcp-e2e.XXXXXXXX")
cluster="mcp-$(basename "$work" | cut -d. -f2 | tr '[:upper:]' '[:lower:]')"
export KUBECONFIG="$work/kubeconfig" images="docker.io/local/$cluster"
created=()
owned=false

cleanup() {
    stop_pending
    close_forwards
    if $owned; then kind delete cluster --name "$cluster" || echo "Failed to remove $cluster" >&2; fi
    for image in "${created[@]}"; do docker image rm "$image" >/dev/null || true; done
    rm -rf -- "$work"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

eg_version=$(make --no-print-directory -s envoy-gateway-version)
envoy_image=${MCP_ENVOY_IMAGE:-docker.io/envoyproxy/envoy:distroless-v$(<.envoy-version)}
export envoy_image
gateway_image=${MCP_EG_IMAGE:-docker.io/envoyproxy/gateway:$eg_version}
chart=${MCP_EG_CHART:-$work/gateway-helm-$eg_version.tgz}
initial=${MCP_PREVIOUS_EXTPROC_IMAGE:-$images:extproc}

build_image() {
    local name=$1 pkg=$2 image="local/$cluster:$1"
    if docker image inspect "$image" >/dev/null 2>&1; then
        echo "Image tag already exists: $image" >&2
        return 1
    fi
    CGO_ENABLED=0 GOOS=linux go build -mod=readonly -ldflags='-s -w' -o "$work/app" "$pkg"
    tar -C "$work" -cf - app tmp | docker import --change 'ENTRYPOINT ["/app"]' \
        --change 'USER 65532:65532' - "$image"
    created+=("$image")
}

mkdir -m 1777 "$work/tmp"
build_image fixture "./$suite/fixture"
build_image controller ./cmd/controller
build_image extproc ./cmd/extproc
cp go.mod "$work/legacy.mod"
cp go.sum "$work/legacy.sum"
go mod edit -modfile="$work/legacy.mod" -replace=github.com/modelcontextprotocol/go-sdk=github.com/modelcontextprotocol/go-sdk@v1.6.0
go mod download -modfile="$work/legacy.mod" github.com/modelcontextprotocol/go-sdk
if [[ -z "${MCP_EG_CHART:-}" ]]; then
    helm pull oci://docker.io/envoyproxy/gateway-helm --version "$eg_version" --destination "$work"
fi
node=()
if [[ -n "${MCP_KIND_IMAGE:-}" ]]; then node=(--image "$MCP_KIND_IMAGE"); fi
kind create cluster --name "$cluster" --kubeconfig "$KUBECONFIG" "${node[@]}" --wait 150s
owned=true
[[ "$(kubectl config current-context)" == "kind-$cluster" ]]

# Preload local builds. Let Kubernetes pull public dependencies unless
# explicit local image names were supplied for an offline cluster.
load=("${created[@]}")
for ref in "${MCP_PREVIOUS_EXTPROC_IMAGE:-}" "${MCP_EG_IMAGE:-}" "${MCP_ENVOY_IMAGE:-}"; do
    if [[ -n "$ref" ]]; then load+=("$ref"); fi
done
kind load docker-image --name "$cluster" "${load[@]}"
if [[ "$gateway_image" != "docker.io/envoyproxy/gateway:$eg_version" ]]; then
    # The shutdown manager uses the release tag even with a chart override.
    docker exec "$cluster-control-plane" ctr -n k8s.io images tag "$gateway_image" "docker.io/envoyproxy/gateway:$eg_version"
fi

install_controllers
install_routes
roll_proxy
kubectl create -f "$suite/routes.yaml"
await_status 503
revision legacy a
revision second a
approve legacy-a second-a
await_status 200 a a
check_clients
await_cleanup
check_lifecycle
check_outage
check_auto
check_interactive
