---
id: quota-policy
title: Quota Policy
sidebar_position: 6
---

# Quota Policy

`QuotaPolicy` enables token-based quota management for AI inference services in Agent Router.
When all related backend's quota are exceeded, requests are rejected with a `429 Too Many Requests` status code.

:::note QuotaPolicy vs. usage-based rate limiting
`QuotaPolicy` manages the platform's upstream consumption budget: how many tokens the gateway may
spend against a provider backend and model across all routes and consumers. [Usage-based rate
limiting](./usage-based-ratelimiting.md) manages consumer usage: how much a client may consume on a
route. Both can count tokens and return `429 Too Many Requests`, but they answer different questions:
whether the platform has exhausted its budget for a provider/model, or whether a client has exceeded
its allowance. See [Choosing a policy](#choosing-a-policy) for details.
:::

## Overview

Key features of QuotaPolicy:

- **Per-model token quotas** — assign token budgets to individual models served by an `AIServiceBackend`.
- **CEL cost expressions** — weight input, output, cached, and reasoning tokens differently when
  computing how much a request burns down a quota.
- **Client-selector bucket rules** — carve out per-tenant or per-header quotas using request attributes.
- **Shadow mode** — evaluate quota rules without enforcing them, for safe rollout.

## Choosing a Policy

Both policies use Envoy's rate limit protocol and Redis-backed counters, but `QuotaPolicy` is enforced
by a dedicated AI Gateway rate limit service. Usage-based rate limiting uses Envoy Gateway's global
rate limit service. Choose between them based on the budget's intent and scope:

|                  | `QuotaPolicy`                                                                                                                                                                                                                                                                                                                                                   | Usage-based rate limiting                                                                                             |
| ---------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | --------------------------------------------------------------------------------------------------------------------- |
| Configuration    | One AI Gateway policy containing the token cost and quota buckets                                                                                                                                                                                                                                                                                               | `llmRequestCosts` on an `AIGatewayRoute`, plus an Envoy Gateway `BackendTrafficPolicy`                                |
| Scope            | Backend- and model-scoped - the budget follows an `AIServiceBackend` across every route that sends traffic to it                                                                                                                                                                                                                                                | Route/Gateway-scoped - budgets are keyed by client descriptors on a route                                             |
| Token accounting | One default or custom CEL cost per model                                                                                                                                                                                                                                                                                                                        | Multiple metadata keys can track and limit input, output, total, or custom token costs separately                     |
| Client budgets   | Default and header-selected buckets, with optional shadow mode                                                                                                                                                                                                                                                                                                  | Envoy Gateway client selectors and rate limit rules                                                                   |
| Enforcement      | Within each `(backend, model)` quota group in `Shared` mode, all matching buckets (`bucketRules` and `defaultBucket`) must have available quota; on multi-backend routes, `429` is returned only when every candidate backend's quota group is exhausted (skipping exhausted backends requires Envoy `host_allowlist` and RLS `RESPONSE_DYNAMIC_METADATA=true`) | A request is denied when any matched rate limit is exceeded; limits are evaluated from the route's client descriptors |
| Time windows     | Exactly one second, minute, hour, or day                                                                                                                                                                                                                                                                                                                        | One second, minute, hour, day, month, or year                                                                         |

Use `QuotaPolicy` when the platform needs to protect its provider budget for a backend and model.
For example, a platform team can give every tenant a separate daily budget for an expensive model,
set a shared backend budget alongside those tenant budgets, and evaluate a new tenant rule in shadow
mode. The policy stays with the `AIServiceBackend` even when multiple routes send traffic to it.

Use usage-based rate limiting when you need to define each client's allowance on a route. It is also
the natural choice when you need lower-level Envoy Gateway controls, route-specific token cost
metadata, separate limits for input and output tokens, or a monthly or yearly window.

## How It Works

1. A `QuotaPolicy` is attached to one or more `AIServiceBackend` resources via `targetRefs`.
2. For each completed request, the token cost is computed using the configured cost expression
   (defaults to `total_tokens`).
3. In `Shared` mode, the cost is charged against **all** matching quota buckets for that `(backend, model)` (every matching bucket rule **and** the per-model `defaultBucket`).
4. A `(backend, model)` quota group is over its limit as soon as **any** matching bucket in that group is exhausted. Subsequent matching requests receive `429 Too Many Requests` once every candidate backend's quota group on the route is exhausted. On multi-backend routes, skipping an exhausted backend in favor of another backend with remaining quota is a preview capability that requires an Envoy build with the `host_allowlist` load-balancing extension (not included in Envoy v1.40.2 shipped by Envoy Gateway v1.10.0) and a quota rate limit service configured with `RESPONSE_DYNAMIC_METADATA=true`; without both, the data plane falls back to normal load balancing and may continue routing to the exhausted backend until every candidate group is exhausted.

### Cross-Namespace Backends

`targetRefs[].namespace` is optional. If it is omitted, the backend is looked up in the
`QuotaPolicy` namespace. Set it explicitly when the policy and backend are in different namespaces:

```yaml
apiVersion: aigateway.envoyproxy.io/v1alpha1
kind: QuotaPolicy
metadata:
  name: shared-provider-budget
  namespace: platform
spec:
  targetRefs:
    - group: aigateway.envoyproxy.io
      kind: AIServiceBackend
      name: provider
      namespace: providers
```

Same-namespace QuotaPolicy references do not require a `ReferenceGrant`. A cross-namespace
QuotaPolicy reference must be authorized by a `ReferenceGrant` in the AIServiceBackend namespace.
The grant must allow `QuotaPolicy` from the policy namespace to reference `AIServiceBackend`; a
`to.name` restricts the grant to one backend, while an omitted `to.name` allows all AIServiceBackends
in that namespace:

```yaml
apiVersion: gateway.networking.k8s.io/v1beta1
kind: ReferenceGrant
metadata:
  name: allow-platform-quota
  namespace: providers
spec:
  from:
    - group: aigateway.envoyproxy.io
      kind: QuotaPolicy
      namespace: platform
  to:
    - group: aigateway.envoyproxy.io
      kind: AIServiceBackend
      name: provider # omit name to allow every AIServiceBackend in providers
```

The QuotaPolicy and route relationships are independent. A route that references this backend from
another namespace still requires its own route-to-backend `ReferenceGrant`. Grant only the
controller service account the cross-namespace `get/list/watch` permissions it needs; a QuotaPolicy
grant does not authorize routing traffic.

:::tip Prerequisites
Quota enforcement requires two components that are not deployed by the AI Gateway Helm chart today:

1. **Redis** stores quota counters. See the
   [redis.yaml example](https://github.com/theagentrouter/agent-router/blob/main/examples/token_ratelimit/redis.yaml)
   for a simple deployment.
2. **A dedicated rate limit service** evaluates the `ai-gateway-quota` domain. It must use the AI
   Gateway controller's xDS server for configuration, with node ID `envoy-ai-gateway-ratelimit`, and
   listen at the controller's `quotaRateLimitServiceAddr`. The
   [quota E2E manifest](https://github.com/theagentrouter/agent-router/blob/main/tests/e2e/testdata/backend_quota_ratelimit.yaml)
   provides a deployment example.

Envoy Gateway's rate-limit addon is a separate service used by usage-based rate limiting. It is not
required for a QuotaPolicy-only deployment, although both services can use the same Redis instance.

By default, `controller.quotaRateLimitFailureModeDeny` is `false`. If the dedicated service is absent
or unreachable, quota checks fail open and requests continue without enforcement. Set it to `true`
if unavailable quota enforcement should reject requests instead.

For a deployment example, including the rate-limit service, Redis, xDS, service discovery, and
verification, see the
[quota E2E manifest](https://github.com/theagentrouter/agent-router/blob/main/tests/e2e/testdata/backend_quota_ratelimit.yaml).
:::

## Configuration

### Per-Model Quotas

Use `perModelQuotas` to apply a token budget to a specific model served by the targeted backend(s).

:::warning The model name must match the route
A `perModelQuotas` entry only applies when its `modelName` matches the `modelNameOverride` set on the
`AIGatewayRoute` rule's `backendRefs` for the targeted backend. If they do not match, the quota is
silently **not** applied.
:::

Given an `AIGatewayRoute` that routes a model to the backend:

```yaml
apiVersion: aigateway.envoyproxy.io/v1alpha1
kind: AIGatewayRoute
metadata:
  name: my-route
spec:
  rules:
    - backendRefs:
        - name: my-backend
          modelNameOverride: my-model # <-- the QuotaPolicy modelName must match this
```

attach a `QuotaPolicy` to the backend:

```yaml
apiVersion: aigateway.envoyproxy.io/v1alpha1
kind: QuotaPolicy
metadata:
  name: my-quota-policy
spec:
  targetRefs:
    - group: aigateway.envoyproxy.io
      kind: AIServiceBackend
      name: my-backend
  perModelQuotas:
    - modelName: "my-model"
      quota:
        mode: Shared
        defaultBucket:
          limit: 10000 # Maximum tokens allowed in the window.
          duration: "1h" # Sliding window.
```

You can attach quotas for multiple models, each with its own budget:

```yaml
perModelQuotas:
  - modelName: gpt-4
    quota:
      defaultBucket:
        limit: 10000 # Strict limit for the expensive model.
        duration: "1h"
  - modelName: gpt-3.5-turbo
    quota:
      defaultBucket:
        limit: 100000 # Higher limit for the cost-effective model.
        duration: "1h"
```

:::note
When multiple `QuotaPolicy` resources define the same model for the same `AIServiceBackend`, the
policy whose namespace/name sorts alphabetically first takes precedence.
:::

### Custom Cost Expression

By default, a request's cost is its `total_tokens`. You can override this with a
[CEL](https://github.com/google/cel-spec) expression that weights token types differently. The
following variables are available in a `costExpression`:

| Variable                      | Type   | Description                                      |
| ----------------------------- | ------ | ------------------------------------------------ |
| `input_tokens`                | uint   | Prompt / input tokens.                           |
| `output_tokens`               | uint   | Completion / output tokens.                      |
| `total_tokens`                | uint   | Total tokens (the default cost).                 |
| `cached_input_tokens`         | uint   | Input tokens served from the provider's cache.   |
| `cache_creation_input_tokens` | uint   | Input tokens charged for writing to the cache.   |
| `reasoning_tokens`            | uint   | Reasoning tokens (for reasoning-capable models). |
| `model`                       | string | The resolved model name.                         |
| `backend`                     | string | The serving backend name.                        |
| `route_name`                  | string | The route name.                                  |

```yaml
perModelQuotas:
  - modelName: gpt-4
    quota:
      # Cached input tokens count as 1/10 of a regular input token;
      # output tokens count 6x.
      costExpression: "input_tokens + cached_input_tokens / 10u + output_tokens * 6u"
      defaultBucket:
        limit: 50000
        duration: "1h"
```

:::tip
Use a custom cost expression when token types have significantly different costs with your provider —
for example, output tokens are typically more expensive than input tokens.

The token variables are **unsigned integers**, so numeric literals must carry a `u` suffix (for
example `output_tokens * 6u`) and the expression must evaluate to a non-negative integer. Integer
division truncates (`cached_input_tokens / 10u`); for an exact fractional weight, cast through
floating point — for example `uint(double(cached_input_tokens) * 0.1)`.
:::

### Bucket Mode

The `mode` field on a per-model `quota` controls how the `defaultBucket` and matching `bucketRules`
interact when a request matches one or more rules.

Currently only **`Shared`** mode is supported (it is also the default, so the field can be omitted):

- The request is charged to **all** matching `bucketRules` **and** the `defaultBucket` for that `(backend, model)`.
- Within a `(backend, model)` quota group, the request is allowed only if quota is available in **all** matching buckets — if **any** matching bucket (either a matching rule in `bucketRules` or `defaultBucket`) is exhausted, that `(backend, model)` group is over its limit.
- Across multiple candidate backends on a route, `429 Too Many Requests` is returned only when **every** candidate backend's quota group is exhausted. Quota-aware failover (excluding exhausted backends while another candidate still has capacity) requires an Envoy build with the `host_allowlist` load-balancing extension (not included in Envoy v1.40.2 shipped by Envoy Gateway v1.10.0) and the rate limit service running with `RESPONSE_DYNAMIC_METADATA=true`. Without both prerequisites, the data plane falls back to normal load balancing when at least one candidate group still has quota and may still route requests to an exhausted backend.

#### How `defaultBucket` and `bucketRules` interact in `Shared` mode

Suppose a single backend defines a `gpt-4` quota in `Shared` mode with:

- `defaultBucket`: `10000` tokens per hour (shared ceiling across all clients on this backend/model)
- `bucketRules`: `x-tenant-id: tenant-a` with `5000` tokens per hour

When `tenant-a` sends requests:

1. Each request burns tokens from **both** `tenant-a`'s bucket and `defaultBucket`.
2. Once `tenant-a` consumes `5000` tokens, `tenant-a`'s bucket is exhausted (even though `defaultBucket` still has ~`5000` tokens left). Because every matching bucket in the `(backend, model)` group must have available quota, subsequent requests from `tenant-a` are rejected with `429` on this single-backend route (or, on a multi-backend route with Envoy `host_allowlist` and RLS `RESPONSE_DYNAMIC_METADATA=true`, routed to another candidate backend that still has quota).
3. Meanwhile, requests from other tenants (that do not match `tenant-a`'s rule) are still allowed until `defaultBucket` reaches `10000` tokens, at which point all traffic to this backend/model is over its limit even if another tenant's rule bucket still has remaining quota.

Because both `defaultBucket` and matching `bucketRules` are enforced together, set `defaultBucket` to the overall backend/model ceiling (at least as large as any individual tenant's `bucketRules` limit).

```yaml
perModelQuotas:
  - modelName: gpt-4
    quota:
      mode: Shared # Default — may be omitted.
      defaultBucket:
        limit: 10000
        duration: "1h"
```

:::note
An exclusive bucket mode (charging matching rules **or** the default bucket, but not both) is planned
but not yet available. The only accepted value today is `Shared`.
:::

### Client Selectors with Bucket Rules

Bucket rules let you carve out dedicated quotas for specific clients identified by request attributes
such as headers. This is useful for multi-tenant deployments where each tenant needs its own budget.
Because the mode is `Shared`, a request that matches a bucket rule is charged against **both** that
rule's bucket **and** the `defaultBucket`.

```yaml
perModelQuotas:
  - modelName: gpt-4
    quota:
      defaultBucket:
        limit: 100000 # Shared backend/model ceiling across all tenants.
        duration: "1h"
      bucketRules:
        # Premium tenant gets a dedicated per-tenant sub-budget within the shared ceiling.
        - clientSelectors:
            - headers:
                - name: x-tenant-id
                  type: Exact
                  value: premium-tenant
          quota:
            limit: 50000
            duration: "1h"
```

Use `type: Distinct` to create a separate bucket for every unique value of a header — for example, a
per-tenant budget keyed on the tenant ID:

```yaml
bucketRules:
  - clientSelectors:
      - headers:
          - name: x-tenant-id
            type: Distinct # One bucket per unique tenant ID.
    quota:
      limit: 5000
      duration: "1h"
```

Supported header match types are `Exact`, `Distinct`, and `RegularExpression`.

`clientSelectors` reuse the Envoy Gateway [`RateLimitSelectCondition`](https://gateway.envoyproxy.io/docs/api/extension_types/#ratelimitselectcondition) type, but QuotaPolicy currently applies only the `headers` matcher. The other fields on that type (`sourceCIDR`, `methods`, `path`, `queryParams`) are accepted by the schema but **not yet honored** for quota buckets.

### Dynamic Bucket Limits with `fromMetadata`

`QuotaPolicy` can resolve a bucket's limit for each request from Envoy dynamic
metadata. This is useful when an authentication or entitlement filter already
knows the tenant's budget and should serve many tenants with one policy.

Both the metadata namespace and key are configurable. The producer must write
`requests_per_unit` and `unit` at that configured path:

```json
{
  "envoy.filters.http.ext_authz": {
    "total_limit": {
      "requests_per_unit": 50000,
      "unit": "HOUR"
    }
  }
}
```

The metadata namespace and key are configured on each `QuotaValue`:

```yaml
defaultBucket:
  limit: 1000 # Required static RLS baseline and fallback.
  duration: "1h"
  fromMetadata:
    namespace: envoy.filters.http.ext_authz
    key: total_limit
```

`ext_authz` is the usual producer. Its dynamic metadata is stored under
`envoy.filters.http.ext_authz`, but an `ext_proc`, Lua, or other HTTP filter can
write the same contract. The producer must execute before the AI Gateway quota
rate-limit filter, which is inserted immediately before the router.

The static `limit` and `duration` remain required. They are emitted to the
dedicated quota rate-limit service and are used when the metadata is missing or
malformed. An override with `requests_per_unit: 0` is a real zero limit and
suspends the matching tenant; it does not mean “use the fallback”. The metadata
unit uses Envoy names such as `SECOND`, `MINUTE`, `HOUR`, and `DAY`, while the
CRD duration uses values such as `1s`, `1m`, `1h`, and `1d`. The unit string is
case-sensitive: lowercase values such as `hour` are ignored and the static
baseline applies. Keep the static `limit` a conservative ceiling; missing or
malformed metadata fails open to that baseline.

When multiple quotas contribute to the same route-level descriptor, their
dynamic metadata references must use the same namespace and key. Static quotas
may share that descriptor with a dynamic quota; requests without the dynamic
metadata use the static baseline. Different routes or descriptors may use
different metadata references.

With token charging, a suspended tenant (`requests_per_unit: 0`) can still
complete one already-admitted request before subsequent matching requests are
denied. Request-count charging (no response cost) denies immediately.

Dynamic limits affect only the bucket size. Token cost is still computed from
the response and charged through `quota_cost` after the response or stream
ends. See the [dynamic metadata proposal](https://github.com/theagentrouter/agent-router/blob/main/docs/proposals/013-quota-policy-from-metadata/proposal.md)
for the xDS flow and implementation details.

### Shadow Mode

Shadow mode lets you test a bucket rule without rejecting traffic. When `shadowMode` is enabled on a
bucket rule, all quota checks are performed (cache lookups, counter updates, telemetry), but the
outcome is never enforced — the request always succeeds even if the quota is exceeded.

```yaml
bucketRules:
  - clientSelectors:
      - headers:
          - name: x-tenant-id
            type: Distinct
    quota:
      limit: 5000
      duration: "1h"
    shadowMode: true # Evaluate but do not enforce.
```

:::tip
Use shadow mode when rolling out a new quota rule. Monitor the telemetry to confirm the limit is set
correctly, then enable enforcement by removing `shadowMode` (or setting it to `false`).
:::

Shadow mode is configured per bucket rule. It cannot be set on the `defaultBucket`.

## Duration Format

The `duration` field selects the sliding-window size. It must be exactly one of the following values:

| Value   | Window     |
| ------- | ---------- |
| `"1s"`  | One second |
| `"1m"`  | One minute |
| `"1h"`  | One hour   |
| `"1d"`  | One day    |
| `"1w"`  | One week   |
| `"1mo"` | One month  |
| `"1y"`  | One year   |

The window is fixed-size — arbitrary multiples such as `"30s"` or `"15m"` are **not** valid and will
be rejected by the CRD schema. Choose the `limit` to express your budget within one of these windows.

The one-day maximum is a current `QuotaPolicy` API restriction, not an inherent limitation of token
accounting. Token-based rate limiting configured through an Envoy Gateway `BackendTrafficPolicy`
also supports `Month` and `Year` units. Use [usage-based rate limiting](./usage-based-ratelimiting.md)
when a token budget needs either of those longer windows.

## Service-Wide Quota

:::warning Not yet available
The API exposes a backend-wide `serviceQuota` field — intended to apply a single budget across all
models on a backend — but it is **not yet enforced** (it is currently a known TODO in the API).
Configuring it has no effect on traffic, so use [Per-Model Quotas](#per-model-quotas) to enforce
token quotas today. This section will document `serviceQuota` once enforcement lands.
:::

## Full Example

The following `QuotaPolicy` combines per-model quotas, custom cost expressions, bucket rules with
client selectors, and shadow mode.

```yaml
apiVersion: aigateway.envoyproxy.io/v1alpha1
kind: QuotaPolicy
metadata:
  name: full-quota-policy
spec:
  targetRefs:
    - group: aigateway.envoyproxy.io
      kind: AIServiceBackend
      name: my-backend

  perModelQuotas:
    - modelName: gpt-4
      quota:
        costExpression: "input_tokens + cached_input_tokens / 10u + output_tokens * 6u"
        mode: Shared
        defaultBucket:
          limit: 100000
          duration: "1h"
        bucketRules:
          # Premium tenant gets a dedicated per-tenant sub-budget within the shared ceiling.
          - clientSelectors:
              - headers:
                  - name: x-tenant-id
                    type: Exact
                    value: premium-tenant
            quota:
              limit: 50000
              duration: "1h"
          # Track per-tenant usage in shadow mode (no enforcement).
          - clientSelectors:
              - headers:
                  - name: x-tenant-id
                    type: Distinct
            quota:
              limit: 5000
              duration: "1h"
            shadowMode: true

    - modelName: gpt-3.5-turbo
      quota:
        defaultBucket:
          limit: 100000
          duration: "1h"
```

## References

- [API Reference](../../api/api.mdx)
- [Usage-Based Rate Limiting](./usage-based-ratelimiting.md)
- [Provider Fallback](./provider-fallback.md)
