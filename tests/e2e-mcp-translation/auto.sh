# Copyright Envoy AI Gateway Authors
# SPDX-License-Identifier: Apache-2.0
# The full text of the Apache license is available in the LICENSE file at
# the root of the repo.

# Use fresh paths and forward a discovery-only test signal to the
# plaintext listeners. Leave the two revision-bound Services unchanged.
enable_auto() {
    local route patch
    for route in native modern legacy; do
        patch=$(kubectl get mcproute "$route" -o json | jq -ce '
            {spec:{path:("/auto-" + .metadata.name),protocolTranslation:"Auto",
                backendRefs:[.spec.backendRefs[] | del(.protocolVersion) |
                    if .name == "native" or .name == "modern" then
                        .forwardHeaders = [{name:"X-Test-Deny-Discovery"}]
                    else . end]}}')
        kubectl patch mcproute "$route" --type merge -p "$patch"
    done
    kubectl create -f "$suite/auto.yaml"
}

connect_control() {
    local log="$work/control.log" port
    : > "$log"
    kubectl port-forward --address 127.0.0.1 pod/backend :9090 > "$log" 2>&1 &
    forwards+=("$!")
    for _ in {1..100}; do
        port=$(sed -nE 's/^Forwarding from 127.0.0.1:([0-9]+) .*/\1/p' "$log")
        if [[ -n "$port" ]]; then break; fi
        sleep 0.1
    done
    if [[ -z "$port" ]]; then cat "$log" >&2; return 1; fi
    export MCP_TEST_CONTROL="http://127.0.0.1:$port"
}

check_transitions() {
    connect_control
    go test -mod=readonly -run '^TestAutoClusterTransitions$' -v -count=2 ./tests/internal/testmcp
}

check_auto() {
    echo "Checking Auto routes on both replicas"
    local service
    export MCP_TEST_PREFIX=auto-
    enable_auto
    await_status 503
    revision legacy auto
    revision second auto
    approve legacy-auto second-auto
    await_status 200 auto auto
    check_clients
    await_cleanup
    for service in legacy second; do
        grep -q "discovery credential=call-$service-auto$" "$work/backend.log"
    done

    echo "Withdrawing the second Auto approval"
    approve legacy-auto
    assert_withdrawn
    approve legacy-auto second-auto
    await_status 200 auto auto
    await_cleanup
    check_transitions
}
