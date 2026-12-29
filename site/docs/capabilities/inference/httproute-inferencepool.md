---
id: httproute-inferencepool
title: HTTPRoute + InferencePool Guide
sidebar_position: 2
---

import Setup from './\_setup.mdx';

# HTTPRoute + InferencePool Guide

This guide shows how to use InferencePool with the standard Gateway API HTTPRoute for intelligent inference routing. This approach provides basic load balancing and endpoint selection capabilities for inference workloads.

![](/img/inference-httproute.svg)

<Setup />

## Step 4: Configure Gateway and HTTPRoute

Create a Gateway and HTTPRoute that uses the InferencePool:

```yaml
cat <<EOF | kubectl apply -f -
apiVersion: gateway.networking.k8s.io/v1
kind: GatewayClass
metadata:
  name: inference-pool-with-httproute
spec:
  controllerName: gateway.envoyproxy.io/gatewayclass-controller
---
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: inference-pool-with-httproute
  namespace: default
spec:
  gatewayClassName: inference-pool-with-httproute
  listeners:
    - name: http
      protocol: HTTP
      port: 80
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: inference-pool-with-httproute
  namespace: default
spec:
  parentRefs:
    - group: gateway.networking.k8s.io
      kind: Gateway
      name: inference-pool-with-httproute
      namespace: default
  rules:
    - backendRefs:
        - group: inference.networking.k8s.io
          kind: InferencePool
          name: vllm-llama3-8b-instruct
          namespace: default
          weight: 1
      matches:
        - path:
            type: PathPrefix
            value: /
      timeouts:
        request: 60s
EOF
```

## Step 5: Test the Configuration

Once deployed, you can test the inference routing:

```bash
# Get the Gateway external IP
GATEWAY_IP=$(kubectl get gateway inference-pool-with-httproute -o jsonpath='{.status.addresses[0].value}')
```

```bash
# Send a test inference request
curl -X POST "http://${GATEWAY_IP}/v1/chat/completions" \
  -H "Content-Type: application/json" \
  -d '{
    "messages": [
      {
        "role": "user",
        "content": "Say this is a test"
      }
    ],
    "model": "meta-llama/Llama-3.1-8B-Instruct"
  }'
```

## How It Works

### Request Processing Flow

1. **Client Request**: Client sends inference request to the Gateway
2. **Route Matching**: HTTPRoute matches the request based on path prefix
3. **InferencePool Resolution**: Envoy Gateway resolves the InferencePool backend reference
4. **Endpoint Selection**: Endpoint Picker Provider (EPP) selects the optimal endpoint
5. **Request Forwarding**: Request is forwarded to the selected inference backend
6. **Response Return**: Response is returned to the client

## Weighted Routing Across Multiple InferencePools

A single HTTPRoute rule can list more than one `InferencePool` backendRef. Agent Router splits traffic across the referenced pools according to each backendRef's `weight`, using the same weight semantics defined by the [Gateway API `BackendRef`](https://gateway-api.sigs.k8s.io/reference/api-spec/main/spec/#backendref) (default `1`; a `weight: 0` backendRef receives no traffic).

This is useful for canary rollouts of a new model version, splitting load across pools running different accelerators, or gradually shifting traffic from one InferencePool to another.

For example, to send roughly 70% of traffic to `primary-inference-pool` and 30% to `secondary-inference-pool`:

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: inference-pool-weighted
  namespace: default
spec:
  parentRefs:
    - group: gateway.networking.k8s.io
      kind: Gateway
      name: inference-pool-with-httproute
      namespace: default
  rules:
    - backendRefs:
        - group: inference.networking.k8s.io
          kind: InferencePool
          name: primary-inference-pool
          namespace: default
          port: 8080
          weight: 70
        - group: inference.networking.k8s.io
          kind: InferencePool
          name: secondary-inference-pool
          namespace: default
          port: 8080
          weight: 30
      matches:
        - path:
            type: PathPrefix
            value: /
```

Each InferencePool keeps its own Endpoint Picker Provider (EPP), so a request assigned to `secondary-inference-pool` is only ever scored and forwarded by that pool's EPP — the pools remain fully independent of one another. Weights can be changed at any time by updating the HTTPRoute; there's no need to touch the InferencePool resources themselves.

:::info
This weighted, multi-pool split is currently only available through HTTPRoute. [AIGatewayRoute](./aigatewayroute-inferencepool.md) rules still allow only one InferencePool backend each.
:::

A rule can also mix InferencePools with other backend kinds, such as a Service, for example to move traffic from a Service to an InferencePool gradually. Requests sent to the Service don't go through any endpoint picker.

The following rules apply to any HTTPRoute rule that references an InferencePool:

- Every referenced InferencePool must set `endpointPickerRef`. An InferencePool that doesn't is treated like an invalid backendRef: its share of the traffic fails and the other backends keep their weights. The failed share returns `500`, unless another backend of the same rule has no ready endpoints: Envoy can only return one status code for a route's missing backends, so the failed share then returns `503`.
- If every backendRef has `weight: 0`, the rule returns `500`. A `weight: 0` backendRef receives no traffic ([`BackendRef`](https://gateway-api.sigs.k8s.io/reference/api-spec/main/spec/#backendref)), so this follows the [`HTTPRouteRule`](https://gateway-api.sigs.k8s.io/reference/api-spec/main/spec/#httprouterule) rule that requests with no backend to go to get a `500`.
- If a backendRef is invalid, for example because the InferencePool doesn't exist, its share of the traffic returns `500` and the other backends keep their weights, as the [`HTTPRouteRule`](https://gateway-api.sigs.k8s.io/reference/api-spec/main/spec/#httprouterule) specifies. As above, the share returns `503` instead when another backend of the same rule has no ready endpoints.

InferencePools without an `endpointPickerRef` may be supported in a future release.

:::info
Weighted routing across InferencePools requires Envoy Gateway v1.11.0 or later, which includes [envoyproxy/gateway#10328](https://github.com/envoyproxy/gateway/pull/10328).
:::

:::warning
On an older Envoy Gateway, an HTTPRoute rule that references more than one InferencePool isn't split: every request it matches returns `500`. Other rules and routes on the Gateway aren't affected.
:::

## Endpoint Picker Failure Mode

By default, requests to an InferencePool fail with `500` while its Endpoint Picker Provider (EPP) is unavailable. Set `failureMode: FailOpen` to keep serving them:

```yaml
apiVersion: inference.networking.k8s.io/v1
kind: InferencePool
metadata:
  name: my-pool
  namespace: default
spec:
  endpointPickerRef:
    name: my-pool-epp
    port:
      number: 9002
    failureMode: FailOpen
  # ... other configuration ...
```

For a FailOpen pool, Agent Router:

- Creates a headless Service named `<pool name>-epp-fallback` in the pool's namespace, with the pool's selector and target ports, so that Envoy knows the pool's Pods. A pool name that doesn't make a valid Service name gets a hashed name instead.
- Sends each request to the Pod the endpoint picker chose. While the endpoint picker is unavailable, or when its choice isn't a Pod Envoy has resolved yet, Envoy picks a Pod of the pool with least-request load balancing.
- Reports the Pod that served each request back to the endpoint picker, under the `x-gateway-destination-endpoint-served` key of the `envoy.lb` dynamic metadata namespace, including when Envoy didn't use the endpoint picker's choice.
- Health-checks the endpoint picker over TCP every second.

:::warning
For a FailOpen pool, Envoy reads the endpoint picker's choice only from the `x-gateway-destination-endpoint` key of the `envoy.lb` dynamic metadata namespace, not from the `x-gateway-destination-endpoint` header: while the endpoint picker is bypassed, nothing would replace a header the client sent. Endpoint pickers that follow the [Endpoint Picker Protocol](https://github.com/kubernetes-sigs/gateway-api-inference-extension/blob/main/docs/proposals/004-endpoint-picker-protocol/README.md#destination-endpoint) set both. With an endpoint picker that sets only the header, requests still succeed, but its choices are ignored: Envoy picks a Pod with least-request load balancing, and no error is returned.
:::

Requests served without the endpoint picker succeed, but they aren't scheduled: prefix-cache and load-aware scheduling don't apply, and no error is returned. One failed health check is enough to bypass the endpoint picker until the next check succeeds. That keeps the window of failed requests after a real outage to about one second, at the cost of bypassing the endpoint picker for about a second when a single check is lost.

:::warning
If a Service named `<pool name>-epp-fallback` already exists and wasn't created by Agent Router, the pool is not accepted and its status says which Service is in the way. Envoy still resolves that name, so rename or delete the Service, or rename the pool.
:::

FailOpen covers an endpoint picker that Envoy can't connect to. In the default `duplex` processing body mode, Envoy hands the request body to the endpoint picker without keeping a copy, so it can't fail open once it has sent the body: if the endpoint picker accepts the connection and then fails, for example with a gRPC `Unavailable` error, the request still fails with `500`. Envoy doesn't apply the ext_proc message timeout in this mode either, so an endpoint picker that accepts connections but stops answering doesn't trigger FailOpen. With the `aigateway.envoyproxy.io/processing-body-mode: "buffered"` annotation, Envoy keeps the body and fails open in these cases too, after 300 seconds for an endpoint picker that stops answering. The annotation also applies to responses, though: Envoy buffers each response until it is complete, so a streamed response reaches the client all at once.

## Next Steps

- Explore [AIGatewayRoute + InferencePool](./aigatewayroute-inferencepool.md) for advanced AI-specific features
- Review [monitoring and observability](../observability/) best practices for inference workloads
- Learn more about the [Gateway API Inference Extension](https://gateway-api-inference-extension.sigs.k8s.io/) for advanced endpoint picker configurations
