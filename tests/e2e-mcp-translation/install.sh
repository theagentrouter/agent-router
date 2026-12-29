# Copyright Envoy AI Gateway Authors
# SPDX-License-Identifier: Apache-2.0
# The full text of the Apache license is available in the LICENSE file at
# the root of the repo.

# Sourced by run.sh inside its disposable cluster.
eg=envoy-gateway-system
ai=envoy-ai-gateway-system

# Helm's HELM_KUBE* variables can override the kubeconfig endpoint,
# identity and TLS settings. Scope the clean environment to this Helm call.
cluster_helm() (
    unset "${!HELM_KUBE@}"
    helm --kubeconfig "$KUBECONFIG" --kube-context "kind-$cluster" "$@"
)

new_ca() {
    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 1 \
        -subj "/CN=$1" -keyout "$work/$1.key" -out "$work/$1.crt" 2>/dev/null
}

issue() {
    local ca=$1 name=$2 san=$3
    openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -subj "/CN=$name" \
        -keyout "$work/$name.key" 2>/dev/null |
        openssl x509 -req -days 1 -CA "$work/$ca.crt" -CAkey "$work/$ca.key" \
            -extfile <(echo "subjectAltName=$san") -out "$work/$name.crt" 2>/dev/null
}

install_controllers() {
    kubectl create namespace "$eg"
    kubectl create namespace "$ai"
    new_ca extension
    issue extension controller "DNS:ai-gateway-controller.$ai.svc.cluster.local,DNS:ai-gateway-controller.$ai.svc"
    issue extension gateway DNS:gateway
    kubectl -n "$ai" create secret generic extension-tls --from-file=ca.crt="$work/extension.crt" \
        --from-file=tls.crt="$work/controller.crt" --from-file=tls.key="$work/controller.key"
    kubectl -n "$eg" create secret generic extension-ca --from-file=tls.crt="$work/extension.crt"
    kubectl -n "$eg" create secret tls extension-client --cert="$work/gateway.crt" --key="$work/gateway.key"
    kubectl -n "$ai" create secret generic approvals --type=aigateway.envoyproxy.io/mcp-session-approvals \
        --from-literal=gateway=default/gw --from-literal=revisions=
    local uid
    uid=$(kubectl -n "$ai" get secret approvals -o jsonpath='{.metadata.uid}')
    cluster_helm install eg "$chart" -n "$eg" --wait --timeout 3m -f manifests/envoy-gateway-values.yaml \
        --set global.images.envoyGateway.image="$gateway_image" \
        --set config.envoyGateway.extensionManager.service.tls.certificateRef.name=extension-ca \
        --set config.envoyGateway.extensionManager.service.tls.clientCertificateRef.name=extension-client
    cluster_helm install crds manifests/charts/ai-gateway-crds-helm -n "$ai" --wait
    cluster_helm install ai-gateway manifests/charts/ai-gateway-helm -n "$ai" --wait --timeout 3m \
        --set controller.image.repository="$images" --set controller.image.tag=controller \
        --set extProc.image.repository="${initial%:*}" --set extProc.image.tag="${initial##*:}" \
        --set controller.extensionServer.tls.secretName=extension-tls \
        --set-string "controller.mcpSessionProfiles[0]=default/gw=$ai/approvals@$uid"
}

install_routes() {
    new_ca backend
    issue backend server DNS:legacy.default.svc,DNS:second.default.svc
    kubectl create secret generic backend-tls --from-file=ca.crt="$work/backend.crt" \
        --from-file=tls.crt="$work/server.crt" --from-file=tls.key="$work/server.key"
    envsubst '$envoy_image' < "$suite/native.yaml" | kubectl create -f -
    start_backend
}

start_backend() {
    envsubst '$images' < "$suite/backend.yaml" | kubectl create -f -
    kubectl wait --for=condition=Ready pod/backend --timeout=90s
}

# Read the live identities, including the Service resource version. Do not
# print the generated Secret, even on a failed admission.
revision() {
    local service=$1 name="$1-$2" gateway route svc pin
    issue backend "call-$name" DNS:call
    issue backend "cleanup-$name" DNS:cleanup
    gateway=$(kubectl get gateway gw -o json | jq '.metadata | {gatewayUID:.uid,gatewayGeneration:.generation}')
    route=$(kubectl get mcproute legacy -o json | jq '.metadata | {route:.name,routeUID:.uid,routeGeneration:.generation}')
    svc=$(kubectl get service "$service" -o json | jq '.metadata | {service:.name,serviceUID:.uid,serviceVersion:.resourceVersion}')
    pin=$(openssl x509 -in "$work/server.crt" -pubkey -noout | openssl pkey -pubin -outform DER |
        openssl dgst -sha256 -binary | openssl base64 -A)
    jq -n --argjson gw "$gateway" --argjson route "$route" --argjson svc "$svc" --arg pin "$pin" \
        '$gw + $route + $svc + {serverSPKI:$pin,sharedStore:true,trustedLoopback:true,
            domain:"backend",enforcedQuota:1024,remoteTtlMillis:120000}' > "$work/binding.json"
    kubectl create secret generic "$name" --dry-run=client -o json \
        --from-file="$work/binding.json" --from-file=ca.crt="$work/backend.crt" \
        --from-file=tls.crt="$work/call-$name.crt" --from-file=tls.key="$work/call-$name.key" \
        --from-file=cleanup.crt="$work/cleanup-$name.crt" --from-file=cleanup.key="$work/cleanup-$name.key" |
        jq --argjson gw "$gateway" '.immutable=true | .metadata.ownerReferences=[
            {apiVersion:"gateway.networking.k8s.io/v1",kind:"Gateway",name:"gw",uid:$gw.gatewayUID,controller:true}]' |
        kubectl create -f - -o jsonpath='{.metadata.name}{"@"}{.metadata.uid}' > "$work/$name.ref"
}

approve() {
    local refs=() name
    for name in "$@"; do refs+=("$(< "$work/$name.ref")"); done
    printf '%s\n' "${refs[@]}" | jq -Rs '{stringData:{revisions:rtrimstr("\n")}}' |
        kubectl -n "$ai" patch secret approvals --type merge --patch-file=/dev/stdin
}
