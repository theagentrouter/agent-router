#!/usr/bin/env bash
# Copyright Envoy AI Gateway Authors
# SPDX-License-Identifier: Apache-2.0
# The full text of the Apache license is available in the LICENSE file at
# the root of the repo.

# Local checks for the harness itself. All external commands that would
# contact a cluster are replaced in this process.
set -euo pipefail
cd "$(dirname "$0")"
source install.sh
source checks.sh
work=$(mktemp -d "${TMPDIR:-/tmp}/mcp-checks.XXXXXXXX")
trap 'rm -rf -- "$work"' EXIT

cluster=review
export KUBECONFIG="$work/config" HELM_KUBECONTEXT=other HELM_KUBEAPISERVER=https://other.invalid
helm() {
    [[ -z "${HELM_KUBECONTEXT:-}" && -z "${HELM_KUBEAPISERVER:-}" ]]
    [[ "$*" == "--kubeconfig $KUBECONFIG --kube-context kind-review install" ]]
}
cluster_helm install
[[ "$HELM_KUBECONTEXT" == other ]]

# Simulate old credentials on the second Service. A successful echo or
# another request with the right credential must not satisfy this probe.
kubectl() { cat "$work/log"; }
curl() {
    [[ "$*" == *'Mcp-Name: second__echo'* ]] || return 1
    echo "echo=$marker credential=call-second-$observed" > "$work/log"
    echo "echo=probe-0 credential=call-second-b" >> "$work/log"
    jq -nc --arg text "$marker" '{result:{content:[{text:$text}]}}' > "$work/result"
    echo 200
}
observed=a
if probe one second 200 b; then echo "Accepted stale credential" >&2; exit 1; fi
observed=b
probe one second 200 b
if probe one second 503 ''; then echo "Accepted withdrawn target" >&2; exit 1; fi

# Verify the exact set of probes on a full rotation and a withdrawal.
probe() { echo "$*" >> "$work/probes"; }
endpoints=(one two)
await_status 200 b c >/dev/null
await_status 503 >/dev/null
for pod in one two; do
    grep -Fxq "$pod legacy 200 b" "$work/probes"
    grep -Fxq "$pod second 200 c" "$work/probes"
    for target in legacy second; do
        grep -q "^$pod $target 503 " "$work/probes"
    done
done
echo "session-opened credential=call-second-b" > "$work/log"
echo "session-error DELETE status=404" >> "$work/log"
if await_cleanup 2>/dev/null; then echo "Accepted failed cleanup" >&2; exit 1; fi
echo "Harness checks passed"
