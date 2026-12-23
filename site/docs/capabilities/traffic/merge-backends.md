---
id: merge-backends
title: Merge Backends
sidebar_position: 8
---

# Merge Backends

:::caution Experimental
Support for Envoy Gateway's `MergeBackends` is experimental. Which rules are merged may change in future releases. Do not enable it with Agent Router v1.3 or earlier: requests can reach the provider without schema translation or credentials.
:::

## Overview

By default, Envoy Gateway generates a separate Envoy cluster for every route rule, even when many rules use the same provider. With `EnvoyProxy.spec.mergeBackends`, rules that reference the same `Backend` share one cluster instead. For how Envoy Gateway merges backends in general, see [Merge Backends](https://gateway.envoyproxy.io/docs/tasks/traffic/merge-backends/) in the Envoy Gateway documentation.

Because the number of clusters follows the number of backends instead of the number of rules, enabling it gives:

- **Smaller xDS configuration and lower Envoy memory usage:** each cluster carries its own endpoints, health check state, connection pools and stats, so fewer clusters use less memory.
- **Less overhead per cluster:** there are fewer active health checks and cluster metrics, and rules share upstream connection pools.

## When to Use It

`mergeBackends` helps when the number of rules grows much faster than the number of providers. Two setups are common in Agent Router.

### One Rule per Model

Many deployments give each model its own rule, for example to map a model alias to the provider's model name with `modelNameOverride`, or to set headers for each model. The number of rules then grows with the number of models, while the models are served by only a few providers. With `mergeBackends`, Envoy keeps one cluster for each provider instead of one for each model.

### Multi-Tenant Gateways

Platform teams often give each tenant its own `AIGatewayRoute` and its own API key, while all tenants call the same providers. The number of rules then grows with the number of tenants times the number of models. Clusters are merged per `Backend`, so the routes of different tenants share them, and each request still uses the API key of its own tenant's `AIServiceBackend`.

Note that the tenants also share what is stored on the cluster, such as circuit breaker limits. See [BackendTrafficPolicy](#backendtrafficpolicy) for how to keep separate limits.

### When It Helps Little

- **Each provider is used by only one rule.** There is nothing to share.
- **Most rules [are not merged](#rules-that-are-not-merged)**, for example because they use [Provider Fallback](./provider-fallback.md) with `priority`, or because their `BackendTrafficPolicy` sets cluster-scoped fields.

## How It Works

Suppose two rules route different models to the same provider. Without `mergeBackends`, each rule has its own cluster. With it, both rules use one cluster:

```mermaid
graph TB
    subgraph with["With mergeBackends"]
        direction LR
        A2[Rule 0] --> C3[Shared cluster]
        B2[Rule 1] --> C3
    end
    subgraph without["Without mergeBackends"]
        direction LR
        A1[Rule 0] --> C1[Cluster 0]
        B1[Rule 1] --> C2[Cluster 1]
    end
```

1. **Envoy Gateway decides which backends to merge.** Rules on the same Gateway share a cluster when their `AIServiceBackend` resources point to the same `Backend` and port. The rules can belong to different `AIGatewayRoute` resources. A rule that [cannot be merged](#rules-that-are-not-merged) keeps its own cluster and works as it does without `mergeBackends`.
2. **Agent Router records the backend of each rule on its route.** A shared cluster does not show which rule a request came from, so Agent Router adds this information to the Envoy route, which is not shared.
3. **The external processor applies the settings of that rule.** It combines the route information with the selected cluster to find the right `AIServiceBackend`, then translates the request and adds credentials. If it cannot find one, it rejects the request instead of sending it to the provider unchanged.

As a result, some settings stay separate and others are shared:

| Separate for each rule             | Shared by all rules on the cluster       |
| ---------------------------------- | ---------------------------------------- |
| `modelNameOverride`                | Upstream connection pools                |
| Header and body mutations          | Active health checks                     |
| Schema translation and credentials | Circuit breaker limits and retry budgets |

For example, two `AIServiceBackend` resources can point to the same `Backend` with different API keys. Their rules share a cluster, but each request still uses the key of its own `AIServiceBackend`.

## Configuration

`mergeBackends` is configured in Envoy Gateway, so Agent Router needs no extra configuration. It requires a version of Envoy Gateway supported by your Agent Router release; see the [Compatibility Matrix](../../compatibility.md).

### Enable It for Gateway

The examples on this page use the resources from [Basic Usage](../../getting-started/basic-usage.md). There, Gateway `envoy-ai-gateway-basic` already references `EnvoyProxy` of the same name, so add `mergeBackends` to it and apply it again. An empty object enables it for every eligible backend:

```yaml
apiVersion: gateway.envoyproxy.io/v1alpha1
kind: EnvoyProxy
metadata:
  name: envoy-ai-gateway-basic
  namespace: default
spec:
  mergeBackends: {}
  provider:
    type: Kubernetes
    kubernetes:
      envoyDeployment:
        container:
          resources: {}
```

If your Gateway does not reference `EnvoyProxy` yet, create one and set it in `spec.infrastructure.parametersRef` of the Gateway. `mergeBackends` cannot be combined with `mergeGateways`.

To enable it for many Gateways at once, set `mergeBackends` in `EnvoyProxy` referenced from `spec.parametersRef` of GatewayClass, or in the default `EnvoyProxy` spec of Envoy Gateway. For example, add the following to the Helm values of Envoy Gateway:

```yaml
config:
  envoyGateway:
    envoyProxy:
      mergeBackends: {}
```

### Enable It for Selected Backends

To adopt it gradually, use `selector` to merge only the backends with a matching label:

```yaml
apiVersion: gateway.envoyproxy.io/v1alpha1
kind: EnvoyProxy
metadata:
  name: envoy-ai-gateway-basic
  namespace: default
spec:
  mergeBackends:
    selector:
      matchLabels:
        merge-backends: "true"
  provider:
    type: Kubernetes
    kubernetes:
      envoyDeployment:
        container:
          resources: {}
```

Then set the label on Envoy Gateway's `Backend`, not on `AIServiceBackend`:

```yaml
apiVersion: gateway.envoyproxy.io/v1alpha1
kind: Backend
metadata:
  name: envoy-ai-gateway-basic-testupstream
  namespace: default
  labels:
    merge-backends: "true"
spec:
  endpoints:
    - fqdn:
        hostname: envoy-ai-gateway-basic-testupstream.default.svc.cluster.local
        port: 80
```

### Check Which Backends Are Merged

List the cluster names with [`egctl`](https://gateway.envoyproxy.io/docs/install/install-egctl/) and `jq`:

```shell
egctl config envoy-proxy cluster \
  -l gateway.envoyproxy.io/owning-gateway-namespace=default \
  -l gateway.envoyproxy.io/owning-gateway-name=envoy-ai-gateway-basic \
  | jq -r '.[][].dynamicActiveClusters[]?.cluster.name' | sort -u
```

For Basic Usage, the output includes a name that starts with `backend/default/envoy-ai-gateway-basic-testupstream/` when the backend is merged, and `httproute/default/envoy-ai-gateway-basic/rule/0` when it is not. In general, the name of a merged cluster starts with `backend/<namespace>/<name>/`, and the name of a cluster that belongs to one rule starts with `httproute/<namespace>/<route>/rule/`.

## Rules That Are Not Merged

These are the common cases in which a rule of `AIGatewayRoute`, or one of its backends, keeps its own cluster:

| Case                                                                                                                                                                     | What is not merged              |
| ------------------------------------------------------------------------------------------------------------------------------------------------------------------------ | ------------------------------- |
| A `backendRef` has a non-zero `priority`, as in [Provider Fallback](./provider-fallback.md)                                                                              | The whole rule                  |
| The rule has several backends and one of their `Backend` resources has `fallback: true`                                                                                  | The whole rule                  |
| One rule reaches the same `Backend` and port through two or more `backendRefs`, for example to split traffic between two models of one provider with `modelNameOverride` | The whole rule                  |
| The rule has several backends and [QuotaPolicy](./quota-policy.md) targets at least one of them                                                                          | The whole rule                  |
| `BackendTrafficPolicy` on the generated `HTTPRoute` sets a cluster-scoped field or has no `mergeType`                                                                    | The rules the policy applies to |
| The backend is `InferencePool` or `Backend` of type `DynamicResolver`                                                                                                    | That backend                    |
| `Backend` does not match `mergeBackends.selector`                                                                                                                        | That backend                    |

### BackendTrafficPolicy

Whether a policy on a route prevents merging depends on the fields it sets:

- **Cluster-scoped fields prevent merging.** Envoy stores these settings on the cluster, so rules that share a cluster cannot have different values. Examples are `circuitBreaker` (including `circuitBreaker.retryBudget`), `healthCheck`, `loadBalancer`, `timeout`, and `connection`.
- **Other fields, such as `retry` and `rateLimit`, do not prevent merging.** They apply to each route separately. The policy must still set `mergeType`; without it, the route is not merged.

To merge a route that has its own retry settings, set `mergeType` and keep cluster-scoped fields out of the policy:

```yaml
apiVersion: gateway.envoyproxy.io/v1alpha1
kind: BackendTrafficPolicy
metadata:
  name: envoy-ai-gateway-basic-retry
  namespace: default
spec:
  targetRefs:
    - group: gateway.networking.k8s.io
      kind: HTTPRoute
      name: envoy-ai-gateway-basic # HTTPRoute is created with the same name as AIGatewayRoute
  mergeType: StrategicMerge
  retry:
    numRetries: 3
    retryOn:
      triggers:
        - connect-failure
```

Cluster-scoped settings can go in `BackendTrafficPolicy` that targets Gateway or `Backend` instead. They then apply to the shared cluster: a circuit breaker limit or a retry budget is counted across all the rules that share it. To keep a separate limit for each rule, leave the policy on the route and the route unmerged.

## Limitations

- **The forward proxy applies to the whole cluster.** If [forward proxy](../gateway-config.md#forward-proxy-egress) is configured and regular `HTTPRoute` shares a merged cluster with `AIGatewayRoute`, the traffic of `HTTPRoute` also goes through the proxy.
- **Cluster names change.** Update dashboards and alerts that use Envoy cluster names. Metrics of a merged cluster cover all the rules that share it.

## References

- [Envoy Gateway Merge Backends task](https://gateway.envoyproxy.io/docs/tasks/traffic/merge-backends/)
- [Envoy Gateway `EnvoyProxy` API](https://gateway.envoyproxy.io/docs/api/extension_types/#envoyproxyspec)
