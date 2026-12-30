# Copyright Envoy AI Gateway Authors
# SPDX-License-Identifier: Apache-2.0
# The full text of the Apache license is available in the LICENSE file at
# the root of the repo.

selector=gateway.envoyproxy.io/owning-gateway-name=gw
forwards=()

close_forwards() {
    local pid
    for pid in "${forwards[@]}"; do
        kill "$pid" 2>/dev/null || true
        wait "$pid" || true
    done
    forwards=()
}

connect_replicas() {
    local pods pod log port
    close_forwards
    endpoints=()
    pods=$(kubectl -n "$eg" get pods -l "$selector" -o json |
        jq -er --arg image "$1" --arg previous "${old_hash:-}" --arg rollout "${2:-}" '[.items[]|select((.metadata.annotations["aigateway.envoyproxy.io/extproc-config-hash"] // "") as $hash |
            .metadata.deletionTimestamp==null and $hash!="" and $hash!=$previous and
            (.metadata.annotations["test.example.com/rollout"] // "")==$rollout and
            any(.status.conditions[]?; .type=="Ready" and .status=="True") and
            any(.spec.initContainers[]?; .name=="ai-gateway-extproc" and .image==$image))|
            .metadata.name] | if length == 2 then .[] else empty end') || return 1
    for pod in $pods; do
        log="$work/$pod.log"
        kubectl -n "$eg" port-forward --address 127.0.0.1 "pod/$pod" :8080 > "$log" 2>&1 &
        forwards+=("$!")
        port=""
        for _ in {1..100}; do
            port=$(sed -nE 's/^Forwarding from 127.0.0.1:([0-9]+) .*/\1/p' "$log")
            if [[ -n "$port" ]]; then break; fi
            sleep 0.1
        done
        if [[ -z "$port" ]]; then cat "$log" >&2; return 1; fi
        endpoints+=("http://127.0.0.1:$port")
        echo "Connected to $pod ($1)"
    done
    replica_pods=$pods
    export MCP_TEST_ENDPOINTS="${endpoints[*]}"
}

check_clients() {
    MCP_TEST_VERSION=2025-11-25 go test -modfile="$work/legacy.mod" -mod=readonly -v -count=1 -skip '^TestLive' "./$suite"
    MCP_TEST_VERSION=2026-07-28 go test -mod=readonly -v -count=1 -skip '^TestLive' "./$suite"
}

# Correlate a single operation and its client certificate. Shared backend
# logs may include requests sent by another replica during convergence.
sequence=0
probe() {
    local endpoint=$1 service=$2 expected=$3 status marker name="${2}__echo" payload
    sequence=$((sequence+1))
    marker="probe-$sequence"
    payload=$(jq -nc --arg name "$name" --arg marker "$marker" '
        {jsonrpc:"2.0",id:1,method:"tools/call",params:{name:$name,arguments:{text:$marker},
         _meta:{"io.modelcontextprotocol/protocolVersion":"2026-07-28",
         "io.modelcontextprotocol/clientInfo":{name:"probe",version:"1"},"io.modelcontextprotocol/clientCapabilities":{}}}}') || return 1
    status=$(curl --noproxy 127.0.0.1 -s --max-time 6 -o "$work/result" -w '%{http_code}' "$endpoint/${MCP_TEST_PREFIX:-}legacy" \
        -H 'Content-Type: application/json' -H 'Accept: application/json' \
        -H 'Mcp-Protocol-Version: 2026-07-28' -H 'Mcp-Method: tools/call' -H "Mcp-Name: $name" \
        -d "$payload") || return 1
    last_probe_status=$status
    [[ "$status" == "$expected" ]] || return 1
    case "$expected" in
        200) jq -e --arg marker "$marker" '.result.content[0].text==$marker' "$work/result" >/dev/null &&
            kubectl logs backend | grep "echo=$marker credential=call-$service-$4$" >/dev/null ;;
        503) local reason="MCP protocol translation unavailable"
            if [[ -n "${MCP_TEST_PREFIX:-}" ]]; then reason="upstream session binding unavailable"; fi
            jq -e --arg reason "$reason" '.error.code == -32603 and .error.message==$reason' "$work/result" >/dev/null ;;
        500) jq -e '.error.code == -32603' "$work/result" >/dev/null ;;
        *) return 1 ;;
    esac
}

await_status() {
    local expected=$1 url service revision deadline last_probe_status
    for url in "${endpoints[@]}"; do
        for service in legacy second; do
            revision=${2:-}
            if [[ "$service" == second ]]; then revision=${3:-}; fi
            last_probe_status=none
            deadline=$((SECONDS+120))
            until probe "$url" "$service" "$expected" "$revision"; do
                if ((SECONDS >= deadline)); then
                    echo "Timed out waiting for HTTP $expected at $url/${MCP_TEST_PREFIX:-}legacy ($service $revision), last HTTP $last_probe_status" >&2
                    return 1
                fi
                sleep 2
            done
            echo "$url/${MCP_TEST_PREFIX:-}legacy $service HTTP $expected ${revision:+credential=call-$service-$revision}"
        done
    done
}

# Wait for the asynchronous DELETEs. The fixture reports success only
# after validating the service, revision, session ID and SDK response.
await_cleanup() {
    local deadline=$((SECONDS+15)) opened cleaned
    while :; do
        kubectl logs backend > "$work/backend.log"
        if grep 'session-error' "$work/backend.log" >&2; then return 1; fi
        opened=$(awk '/session-opened / {n++} END {print n+0}' "$work/backend.log")
        cleaned=$(awk '/session-cleaned / {n++} END {print n+0}' "$work/backend.log")
        if ((opened > 0 && cleaned == opened)); then
            echo "Confirmed $cleaned successful session cleanups"
            return
        fi
        if ((SECONDS >= deadline)); then
            echo "Only $cleaned of $opened sessions cleaned up" >&2
            return 1
        fi
        sleep 1
    done
}

assert_withdrawn() {
    await_status 503
    await_cleanup
    local before after
    before=$(kubectl logs backend | grep -c 'upstream-request')
    MCP_TEST_WITHDRAWN=1 check_clients
    await_status 503
    after=$(kubectl logs backend | grep -c 'upstream-request')
    [[ "$before" == "$after" ]] || { echo "Call reached withdrawn backend" >&2; return 1; }
    echo "No new upstream POST after withdrawal ($after)"
}

check_lifecycle() {
    echo "Rotating both approvals"
    revision legacy b
    revision second b
    approve legacy-b second-b
    await_status 200 b b
    await_cleanup

    echo "Removing only the second approval"
    approve legacy-b
    assert_withdrawn
    revision second c
    approve legacy-b second-c
    await_status 200 b c
    await_cleanup

    echo "Invalidating a pinned Service resource version"
    kubectl annotate service second test.example.com/version=stale
    assert_withdrawn
    revision legacy d
    revision second d
    approve legacy-d second-d
    await_status 200 d d
    check_clients
    await_cleanup
}

wait_replicas() {
    local deadline=$((SECONDS+180))
    until connect_replicas "$@"; do
        if ((SECONDS >= deadline)); then
            kubectl -n "$eg" get pods
            return 1
        fi
        sleep 2
    done
}

native_post() {
    local endpoint=$1 body=$2
    shift 2
    curl --noproxy 127.0.0.1 --max-time 10 -fsS -D "$work/headers" \
        -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' "$@" \
        -d "$body" "$endpoint/native"
}

# Do not opt in until every replica runs the new image. Keep an initialized
# native session open over the rollout to exercise the chart's seed reuse.
roll_proxy() {
    local current="$images:extproc" url old_hash=""
    wait_replicas "$initial"
    local deadline=$((SECONDS+90))
    until native_post "${endpoints[0]}" \
        '{"jsonrpc":"2.0","method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"upgrade","version":"1"}},"id":1}' \
        | grep -F '"protocolVersion":"2025-11-25"' >/dev/null; do
        if ((SECONDS >= deadline)); then echo "Native session unavailable" >&2; return 1; fi
        sleep 2
    done
    grep -i '^mcp-session-id:' "$work/headers" > "$work/session"
    local headers=(-H "@$work/session" -H 'Mcp-Protocol-Version: 2025-11-25')
    native_post "${endpoints[0]}" '{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}' "${headers[@]}" >/dev/null
    native_post "${endpoints[1]}" '{"jsonrpc":"2.0","method":"tools/list","params":{},"id":2}' "${headers[@]}" | grep -F native__echo >/dev/null
    close_forwards

    if [[ "$initial" != "$current" ]]; then
        # Wait for the reconciled pod template too. A newly injected sidecar
        # can already have the new image while the deployment still carries
        # the previous configuration hash and a second rollout is pending.
        old_hash=$(kubectl -n "$eg" get deploy -l "$selector" -o json |
            jq -er '.items[0].spec.template.metadata.annotations["aigateway.envoyproxy.io/extproc-config-hash"]')
        cluster_helm upgrade ai-gateway manifests/charts/ai-gateway-helm -n "$ai" --reuse-values --wait \
            --set extProc.image.repository="$images" --set extProc.image.tag=extproc
    fi
    kubectl patch envoyproxy proxy --type merge -p \
        '{"spec":{"provider":{"kubernetes":{"envoyDeployment":{"pod":{"annotations":{"test.example.com/rollout":"new"}}}}}}}'
    wait_replicas "$current" new
    for url in "${endpoints[@]}"; do
        native_post "$url" '{"jsonrpc":"2.0","method":"tools/list","params":{},"id":3}' "${headers[@]}" | grep -F native__echo >/dev/null
    done
    curl --noproxy 127.0.0.1 -fsS --max-time 10 -X DELETE "${headers[@]}" "${endpoints[0]}/native" >/dev/null
    echo "Native session survived rollout across both replicas"
}

check_outage() {
    echo "Replacing the backend Pod without changing the Service or approvals"
    kubectl delete pod backend --wait --timeout=60s
    await_status 500
    start_backend
    await_status 200 d d
    check_clients
    await_cleanup
}
