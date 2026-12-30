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
source auto.sh
source interactive.sh
unset MCP_TEST_PREFIX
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

# The same HTTP status on the old route must not satisfy Auto readiness.
curl() {
    [[ "$*" == *'one/auto-legacy'* ]] || return 1
    jq -nc --arg msg "$observed" '{error:{code:-32603,message:$msg}}' > "$work/result"
    echo 503
}
observed="MCP protocol translation unavailable"
if MCP_TEST_PREFIX=auto- probe one second 503 ''; then echo "Accepted explicit route response for Auto" >&2; exit 1; fi
observed="upstream session binding unavailable"
MCP_TEST_PREFIX=auto- probe one second 503 ''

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
# A new control port may take several polls to appear. Never use stale output.
echo "Forwarding from 127.0.0.1:9000 -> 9090" > "$work/control.log"
kubectl() {
    sleep 0.2
    echo "Forwarding from 127.0.0.1:9001 -> 9090"
}
go() { [[ "$MCP_TEST_CONTROL" == http://127.0.0.1:9001 ]]; }
check_transitions
wait "${forwards[0]}"

# A route with the right capabilities but no OAuth enforcement must fail.
MCP_TEST_LIVE=$work
curl() {
    if [[ "$*" != *"@$work/auth"* ]]; then echo "$unauthenticated"; return; fi
    echo "$discovery" > "$work/result"
    echo 200
}
discovery='{"result":{"capabilities":{"resources":{"subscribe":true,"listChanged":true}}}}'
unauthenticated=200
if live_ready one legacy true; then echo "Accepted anonymous discovery" >&2; exit 1; fi
unauthenticated=401
live_ready one legacy true
if live_ready one modern false; then echo "Accepted stale subscription capabilities" >&2; exit 1; fi
discovery='{"result":{"capabilities":{"resources":{}}}}'
live_ready one modern false
discovery='{"error":{"code":-32603}}'
if live_ready one modern false; then echo "Accepted failed initialize" >&2; exit 1; fi
# Simulate an unfinished withdrawal test that ignores TERM.
( trap '' TERM; touch "$work/started"; exec sleep 10 ) &
child=$!
pending_pid=$child
for _ in {1..100}; do
    if [[ -e "$work/started" ]]; then break; fi
    sleep 0.01
done
started=$SECONDS
stop_pending
[[ -e "$work/started" && $((SECONDS - started)) -lt 5 ]]
[[ -z "$pending_pid" ]]
if kill -0 "$child" 2>/dev/null; then echo "Test process leaked" >&2; exit 1; fi
stop_pending
echo "Harness checks passed"
