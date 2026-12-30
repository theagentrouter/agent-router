# Copyright Envoy AI Gateway Authors
# SPDX-License-Identifier: Apache-2.0
# The full text of the Apache license is available in the LICENSE file at
# the root of the repo.

enable_interactive() {
    local route port patch
    export MCP_TEST_LIVE="$work/live"
    mkdir -m 700 "$MCP_TEST_LIVE"
    # Keep the background test itself as our child for reliable cleanup.
    go test -mod=readonly -c -o "$work/live.test" "./$suite"
    live_test Credentials
    kubectl create configmap jwks-configmap --from-file=jwks="$MCP_TEST_LIVE/jwks"
    printf 'Authorization: Bearer %s\n' "$(<"$MCP_TEST_LIVE/owner")" > "$MCP_TEST_LIVE/auth"
    for route in modern legacy; do
        port=8081
        if [[ "$route" == legacy ]]; then port=8443; fi
        patch=$(jq -nc --arg route "$route" --argjson port "$port" '
            {spec:{path:("/live-"+$route),protocolTranslation:"Auto",
                translationCallbacks:true,translationSubscriptions:true,
                backendRefs:[{name:$route,port:$port,path:"/live"}],
                securityPolicy:{oauth:{issuer:"https://auth-server.example.com",audiences:["interactive"],
                    jwks:{localJWKS:{type:"ValueRef",valueRef:{group:"",kind:"ConfigMap",name:"jwks-configmap"}}},
                    protectedResourceMetadata:{resource:"https://gw.example.com/mcp"}}}}}')
        kubectl patch mcproute "$route" --type merge -p "$patch"
    done
    revision legacy live
    approve legacy-live
}

# Wait for both OAuth enforcement and translated capabilities. Each poll
# uses a fresh discovery or initialize, never a tool call.
live_ready() {
    local url=$1 target=$2 expected=$3 body status
    local args=(--noproxy 127.0.0.1 -s --max-time 6 -o "$work/result" -w '%{http_code}'
        -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream')
    if [[ "$target" == legacy ]]; then
        args+=(-H 'Mcp-Protocol-Version: 2026-07-28' -H 'Mcp-Method: server/discover')
        body='{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"probe","version":"1"},"io.modelcontextprotocol/clientCapabilities":{}}}}'
    else
        body='{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"probe","version":"1"}}}'
    fi
    args+=(-d "$body" "$url/live-$target")
    status=$(curl "${args[@]}") || return 1
    [[ "$status" == 401 ]] || return 1
    status=$(curl -H "@$MCP_TEST_LIVE/auth" "${args[@]}") || return 1
    if [[ "$expected" == withdrawn ]]; then
        [[ "$status" == 503 ]] && jq -e '.error.code == -32603 and .error.message=="upstream session binding unavailable"' "$work/result" >/dev/null
        return
    fi
    [[ "$status" == 200 ]] && jq -e --argjson enabled "$expected" '
        .result.capabilities.resources | . != null and
        ((.subscribe // false) == $enabled) and ((.listChanged // false) == $enabled)' "$work/result" >/dev/null
}

await_live() {
    local url deadline
    for url in "${endpoints[@]}"; do
        deadline=$((SECONDS+90))
        until live_ready "$url" "$1" "$2"; do
            if ((SECONDS >= deadline)); then
                echo "Timed out waiting for $url/live-$1 ($2)" >&2
                return 1
            fi
            sleep 1
        done
        echo "$url/live-$1 $2"
    done
}

live_test() {
    "$work/live.test" -test.v -test.timeout=3m -test.run "^TestLive$1\$"
}

legacy_sdk() {
    MCP_TEST_VERSION=2025-11-25 go test -modfile="$work/legacy.mod" -mod=readonly -v -count=1 -run "^TestLive$1\$" "./$suite"
}

live_sdk() {
    legacy_sdk SDK
    MCP_TEST_VERSION=2026-07-28 live_test SDK
}

pending_pid=""
stop_pending() {
    if [[ -n "$pending_pid" ]]; then
        kill "$pending_pid" 2>/dev/null || true
        for _ in {1..10}; do
            if ! kill -0 "$pending_pid" 2>/dev/null; then break; fi
            sleep 0.1
        done
        if kill -0 "$pending_pid" 2>/dev/null; then
            kill -KILL "$pending_pid" 2>/dev/null || true
        fi
        wait "$pending_pid" 2>/dev/null || true
        pending_pid=""
    fi
}

withdraw_live() {
    local deadline=$((SECONDS+45)) result=0
    rm -f "$MCP_TEST_LIVE/ready"
    "$work/live.test" -test.v -test.timeout=2m -test.run '^TestLivePending$' &
    pending_pid=$!
    until [[ -f "$MCP_TEST_LIVE/ready" ]]; do
        if ! kill -0 "$pending_pid" 2>/dev/null || ((SECONDS >= deadline)); then
            echo "Could not establish pending callbacks and subscriptions" >&2
            stop_pending
            return 1
        fi
        sleep 0.2
    done
    approve
    wait "$pending_pid" || result=$?
    pending_pid=""
    if ((result != 0)); then return "$result"; fi
    await_live legacy withdrawn
    approve legacy-live
    await_live legacy true
    live_test Retired
}

check_interactive() {
    echo "Checking authenticated Auto callbacks and subscriptions"
    enable_interactive
    await_live modern true
    await_live legacy true
    live_sdk
    live_test '(CallbackOwner|LegacyGET|Capacity)'

    echo "Withdrawing approval during callbacks and subscriptions"
    withdraw_live

    # Publishing even an unrelated route update cancels pending callbacks.
    # Check replacement before making any changes to the modern route.
    echo "Replacing proxies with callbacks outstanding"
    local previous="$replica_pods" pod
    MCP_TEST_RESTART=1 live_test Pending
    curl --noproxy 127.0.0.1 --max-time 4 -fsS "$MCP_TEST_CONTROL/live" | jq -e '.waiting == 2' >/dev/null
    kubectl patch envoyproxy proxy --type merge -p \
        '{"spec":{"provider":{"kubernetes":{"envoyDeployment":{"pod":{"annotations":{"test.example.com/rollout":"interactive"}}}}}}}'
    wait_replicas "$images:extproc" interactive
    for pod in $replica_pods; do
        if grep -Fxq "$pod" <<< "$previous"; then
            echo "Proxy $pod was not replaced" >&2
            return 1
        fi
    done
    connect_control
    await_live modern true
    await_live legacy true
    live_test Retired
    live_sdk

    echo "Reloading the subscription setting"
    kubectl patch mcproute modern --type merge -p '{"spec":{"translationSubscriptions":false}}'
    await_live modern false
    legacy_sdk CallbacksOnly
    kubectl patch mcproute modern --type merge -p '{"spec":{"translationCallbacks":false,"translationSubscriptions":true}}'
    await_live modern true
    legacy_sdk SubscriptionsOnly
}
