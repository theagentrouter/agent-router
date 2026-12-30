---
slug: token-budget-planning-and-enforcement
date: 2026-12-23
title: "Token Budget Planning and Enforcement"
authors: [ayush, gavrissh, ashwini]
tags: [features]
og_title: Token Budget Planning and Enforcement
og_subtitle: Dynamic per-tenant quotas, live Envoy enforcement, and automatic failover across LLM providers.
image: /img/og/blog/token-budget-planning-and-enforcement.png
description: >-
  Learn how Agent Router enables token budget planning, dynamic per-tenant quota
  enforcement, and automatic failover across LLM providers.
---

![Token Budget Planning and Enforcement](/img/og/blog/token-budget-planning-and-enforcement.png)

As enterprises scale AI adoption across departments and diverse use cases, they face growing
heterogeneity in the models and providers they rely on.

Agent Router abstracts the complexity of handling policies per provider and model and caters to two
personas: the **administrator**, who configures the system to observe, govern, and enforce
organizational policies, and the **developer**, who calls Agent Router APIs to seamlessly consume
these models. Because tracking and controlling model usage costs is one of the admin's most critical
responsibilities, this post walks through the end-to-end journey of both personas and explores how
Agent Router's capabilities address the use cases of each.

<!-- truncate -->

## The Budget Planning Process

Effective AI budget planning cascades from broad organizational goals down to individual developer limits:

- **Establish the Top-Level Baseline:** Finance and engineering leadership define the aggregate AI spend cap based on projected business value, historical usage data, and contractual commitments with model providers.
- **Align Allocations with Business Priorities:** Rather than dividing the budget equally, leadership allocates portions of the pool to specific business units, departments, or teams (let's call them _tenants_, since they could also represent different customers) based on priority. A customer-facing product team shipping a core AI feature will typically receive a larger allocation than an internal team running early-stage prototypes.
- **Factor in Model Economics:** Because different models carry vastly different cost profiles, planning must account for the specific models each team requires. High-reasoning frontier models demand higher per-token budgets than lightweight, fast models used for simple classification or summarization.
- **Carve Out User-Level Guardrails:** Within each team's allocation, admins define individual per-user caps to prevent a single developer's local testing or automated workflow from starving the rest of the team.

Administering these tiered allocations gives leadership two critical outcomes:

- **Visibility into Consumption Patterns:** Tracking spend by team and user reveals which use cases drive ROI and which models are over- or under-utilized.
- **Prevention of Cost Overruns:** Hard limits stop unexpected billing surprises in real time rather than discovering them on an invoice 30 days later.

## Budget Allocation, Attribution, and Enforcement with Agent Router

Assume each team or cost center is a tenant, and use `x-tenant-id` to specify the budget allocated to that group of users.

Each unique `x-tenant-id` can have a token budget and duration provided using dynamic metadata, avoiding the need to create a large number of static policies for different user and organization combinations.

To give each user within an organization their own token budget per model, combine the `x-tenant-id` and `x-user` headers. Each unique pair gets a separate bucket, sized here by a per-user budget that `ext_authz` returns as `user_quota`:

```yaml
bucketRules:
  - clientSelectors:
      - headers:
          - name: x-tenant-id
            type: Distinct
          - name: x-user
            type: Distinct
    quota:
      limit: 250000 # static fallback if metadata is missing
      duration: "1d"
      fromMetadata:
        namespace: envoy.filters.http.ext_authz
        key: user_quota
```

### Header-Based Identification and Limits

Requests routed through Agent Router carry lightweight HTTP headers that identify who is making the call:

- `x-tenant-id`: Identifies the organization, department, or team-level budget pool.
- `x-user`: Identifies the individual developer or service account operating within that organization or cost center.

Enforcement is critical to ensure one team or user does not monopolize frontier models, and to size the infrastructure needed to self-host open-weight models. Agent Router evaluates these limits on each request. For example, an organization can enforce a per-model token budget for each team tied to `x-tenant-id`, or for each user by combining it with `x-user`. When a request matches several buckets, `QuotaPolicy` admits it while any one of them has quota left. To cap a team and its individual users at the same time, use [usage-based rate limiting](/docs/capabilities/traffic/usage-based-ratelimiting), which denies a request once any matched limit is exceeded.

Agent Router configures the rate limit service and Envoy Proxy with these budgets. Every request is
checked against the `QuotaPolicy` and enforced by Envoy Proxy via the rate limit service before
forwarding the request to the upstream model. This enables budget control independent of the limits
set on the upstream provider. (See [Prepare Data-Plane and Rate Limit Prerequisites](#1-prepare-data-plane-and-rate-limit-prerequisites)
for deployment details.)

The budget decision happens inside the Envoy proxy that already carries the request. There's no
extra hop, service or sidecar between your agent and the model.

<div className="ar-diagram">

```mermaid
%%{init: {"flowchart": {"wrappingWidth": 340}}}%%
flowchart LR
    A["<b>Agent</b><br/>sends x-tenant-id, x-user"] --> X
    subgraph E["Envoy proxy, already in your request path"]
        direction LR
        X["<b>ext_authz</b><br/>authenticates the caller<br/>injects tenant quota metadata"] --> Q["<b>QuotaPolicy</b><br/>charges tokens against<br/>the matching buckets"]
    end
    Q -->|"budget remaining"| M1["<b>Primary model</b>"]
    Q -->|"quota exhausted"| M2["<b>Fallback model</b>"]

    classDef arNode stroke-width:1px
    classDef arBrand stroke-width:2px
    classDef arZone stroke-width:1px
    class A,X,M1,M2 arNode
    class Q arBrand
    class E arZone
```

</div>

Your clients send `x-tenant-id` and `x-user`. `ext_authz` authenticates the caller and injects
trusted tenant quota metadata. `QuotaPolicy` charges the request against those buckets. From there,
Agent Router routes to the primary model when budget remains, or fails over to the next tier when
the quota is exhausted, so your existing backends, credentials and observability all keep working.

### Dynamic Metadata Handshake

To enforce dynamic per-tenant quotas, `ext_authz` and `QuotaPolicy` work together through a two-part handshake on every incoming request:

1. The `x-tenant-id` header provides a mechanism to specify the organization, team, or user.
2. `ext_authz` authenticates the caller's credential (API key or JWT) and injects trusted `x-tenant-id` and `x-user` headers onto the request forwarded down the Envoy filter chain. `QuotaPolicy` matches these headers using `type: Distinct` in `clientSelectors` so each tenant or user gets an isolated Redis counter that clients cannot spoof.
3. In the same authorization response, `ext_authz` populates Envoy dynamic metadata with the caller's tier budget (`requests_per_unit` and `unit`), which `QuotaPolicy` reads via `fromMetadata`.

:::info
Despite the `requests_per_unit` field name, the budget is counted in **tokens** as computed by `costExpression`. The static `limit` and `duration` fields in the policy remain required and apply when the metadata is missing or malformed.
:::

### Reporting Usage to Executive Management

AI spend is closely tracked by executive management in enterprises, and administrators are expected to report usage, adoption, and cost trends. Token usage per organization or user can be retrieved using the header labels on the OpenTelemetry metrics exported by Agent Router. See the [Agent Router Metrics documentation](/docs/capabilities/observability/metrics) for details.

## Developer Experience

While the administrator focuses on macro-level cost governance and guardrails, the developer lives on the front lines of shipping AI-powered applications. When building agents that orchestrate multi-step workflows across various LLMs, developers need to balance reliability, cost predictability, and performance without getting bogged down in infrastructure plumbing:

- **Seamless Quota-Aware Failover:** Agents frequently use multiple models and providers with separate budgets. When token budgets are configured, Agent Router uses the `host_allowlist` load-balancing policy in Envoy Proxy to evaluate requests against dynamic per-user quota policies. When a particular model class budget is exhausted, traffic automatically fails over to the next class of models. The developer's agent does not see a `429` error and does not need custom retry logic.
- **Predictable Guardrails in Multi-Model Architectures:** An agent might use a fast, lightweight model for initial intent classification and a more expensive, high-reasoning model for complex synthesis. Retrieving Agent Router token usage metrics with tenant and user labels helps developers throttle and tune agent workloads based on utilization thresholds and catch issues such as repeated retries—avoiding sudden quota exhaustion mid-session.

---

## Practitioner's Guide & Detailed Workflow

Below is a step-by-step configuration guide to enable budget enforcement using Agent Router.

### 1. Prepare Data-Plane and Rate Limit Prerequisites

- Deploy the dedicated rate limit service backed by Redis (it evaluates the `ai-gateway-quota` domain, takes its config from the controller's xDS server with node ID `envoy-ai-gateway-ratelimit`, and is not installed by the Helm chart). Set `RESPONSE_DYNAMIC_METADATA=true` if you plan to use quota-aware backend failover (preview in v1.3).
- If enabling quota-aware backend failover, verify your data-plane Envoy image includes the `host_allowlist` load-balancing policy (custom or updated build beyond Envoy v1.40.2 / Envoy Gateway v1.10.0).
- Decide failure behavior: set `controller.quotaRateLimitFailureModeDeny=true` if you prefer fail-closed budget enforcement when Redis or the rate limit service is unreachable (the default `false` fails open).

### 2. Configure `ext_authz` to Emit the Quota Metadata

Attach an Envoy Gateway `SecurityPolicy` to your `Gateway` (or the `HTTPRoute` generated for your `AIGatewayRoute`) pointing to your gRPC `ext_authz` server:

```yaml
apiVersion: gateway.envoyproxy.io/v1alpha1
kind: SecurityPolicy
metadata:
  name: ai-tenant-auth
  namespace: ai-platform
spec:
  targetRefs:
    - group: gateway.networking.k8s.io
      kind: Gateway
      name: agent-router-gw
  extAuth:
    grpc:
      backendRefs:
        - name: tenant-authz-service
          port: 9001
```

When `tenant-authz-service` validates a request, its gRPC `CheckResponse` returns both the canonical `x-tenant-id` and `x-user` headers (overwriting any client-supplied values) and dynamic metadata under the `envoy.filters.http.ext_authz` filter namespace: `tenant_quota` for the per-tenant policy in step 3, and `user_quota` for the per-user rule shown earlier. The producer must run before the quota rate limit filter, which sits immediately before the router, so an `ext_authz` filter created by a `SecurityPolicy` works as-is:

```json
{
  "status": { "code": 0 },
  "ok_response": {
    "headers": [
      {
        "header": {
          "key": "x-tenant-id",
          "value": "team-checkout"
        },
        "append_action": "OVERWRITE_IF_EXISTS_OR_ADD"
      },
      {
        "header": {
          "key": "x-user",
          "value": "alice"
        },
        "append_action": "OVERWRITE_IF_EXISTS_OR_ADD"
      }
    ]
  },
  "dynamic_metadata": {
    "tenant_quota": {
      "requests_per_unit": 2000000,
      "unit": "MONTH"
    },
    "user_quota": {
      "requests_per_unit": 100000,
      "unit": "DAY"
    }
  }
}
```

### 3. Grant Cross-Namespace Access and Apply the `QuotaPolicy`

If your `AIServiceBackend` lives in a separate provider namespace (for example, `llm-backends`) while policies and routes are managed in `ai-platform`, place two `ReferenceGrant` resources in the backend namespace first. The first authorizes the `QuotaPolicy`:

```yaml
apiVersion: gateway.networking.k8s.io/v1beta1
kind: ReferenceGrant
metadata:
  name: allow-platform-quota-policies
  namespace: llm-backends
spec:
  from:
    - group: aigateway.envoyproxy.io
      kind: QuotaPolicy
      namespace: ai-platform
  to:
    - group: aigateway.envoyproxy.io
      kind: AIServiceBackend
```

The second authorizes the route to send traffic to those backends (a `QuotaPolicy` grant does not authorize routing; verify the `from` kind against your `AIGatewayRoute` CRD):

```yaml
apiVersion: gateway.networking.k8s.io/v1beta1
kind: ReferenceGrant
metadata:
  name: allow-platform-routes
  namespace: llm-backends
spec:
  from:
    - group: aigateway.envoyproxy.io
      kind: AIGatewayRoute
      namespace: ai-platform
  to:
    - group: aigateway.envoyproxy.io
      kind: AIServiceBackend
```

Next, create the single multi-tenant `QuotaPolicy` in `ai-platform` combining weighted CEL token costs, `Distinct` header isolation on `x-tenant-id`, and `fromMetadata` dynamic limits with a static fallback (`costExpression` and `bucketRules` sit under each model's `quota:` key, and each bucket rule has its own nested `quota`):

```yaml
apiVersion: aigateway.envoyproxy.io/v1alpha1
kind: QuotaPolicy
metadata:
  name: frontier-model-org-quotas
  namespace: ai-platform
spec:
  targetRefs:
    - group: aigateway.envoyproxy.io
      kind: AIServiceBackend
      name: openai-primary
      namespace: llm-backends
  perModelQuotas:
    - modelName: gpt-4.1
      quota:
        # Weight cached input, standard input, and output tokens to reflect provider cost
        costExpression: "(input_tokens - cached_input_tokens) + cached_input_tokens / 4u + output_tokens * 4u"
        bucketRules:
          - clientSelectors:
              - headers:
                  - name: x-tenant-id
                    type: Distinct
            quota:
              limit: 250000 # static fallback if metadata is missing
              duration: "1d"
              fromMetadata:
                namespace: envoy.filters.http.ext_authz
                key: tenant_quota
```

:::warning
`modelName` must match the route's `modelNameOverride`, or the quota is silently not applied. Leave out `defaultBucket` when tenant limits must hold: a request is admitted while any matching bucket has quota, so a default bucket would let tenants run past their own limit.
:::

### 4. Wire Prioritized Backends for Failover and Verify Live Enforcement

Configure your `AIGatewayRoute` with prioritized backend tiers—ensuring `modelNameOverride` matches `perModelQuotas[].modelName`—so requests fail over to a secondary model tier when a primary model's quota group is exhausted (quota-aware failover is a preview feature in v1.3):

```yaml
apiVersion: aigateway.envoyproxy.io/v1alpha1
kind: AIGatewayRoute
metadata:
  name: enterprise-agent-route
  namespace: ai-platform
spec:
  parentRefs:
    - name: agent-router-gw
  rules:
    - matches:
        - headers:
            - type: Exact
              name: x-ai-eg-model
              value: enterprise-reasoning
      backendRefs:
        - name: openai-primary
          namespace: llm-backends
          priority: 0
          modelNameOverride: gpt-4.1
        - name: openai-fallback-mini
          namespace: llm-backends
          priority: 1
          modelNameOverride: gpt-4.1-mini
```

The fallback tier needs its own `QuotaPolicy`, here with a single budget shared by all tenants:

```yaml
apiVersion: aigateway.envoyproxy.io/v1alpha1
kind: QuotaPolicy
metadata:
  name: fallback-model-quota
  namespace: ai-platform
spec:
  targetRefs:
    - group: aigateway.envoyproxy.io
      kind: AIServiceBackend
      name: openai-fallback-mini
      namespace: llm-backends
  perModelQuotas:
    - modelName: gpt-4.1-mini
      quota:
        defaultBucket:
          limit: 50000000
          duration: "1mo"
```

:::tip
A `429` is returned only when every quota group on the route is exhausted. A fallback backend without a `QuotaPolicy` has no quota group, so requests get a `429` as soon as the primary is exhausted and never reach it.
:::

Once applied, verify live enforcement without restarting pods:

- **Confirm live policy propagation:** Apply or edit the `QuotaPolicy` and confirm it takes effect without pod restarts. Inspect the generated `HTTPRoute` (`kubectl get httproute -n ai-platform -o yaml`) for an updated policy-hash annotation.
- **Validate attribution and failover telemetry:** Query your gateway metrics filtered by backend and tenant labels to confirm token deductions attribute cleanly to the `gpt-4.1` model of the `openai-primary` backend during normal operation and shift to the `gpt-4.1-mini` model of the `openai-fallback-mini` backend once the primary tier's buckets are exhausted.

## Try it

- **Configure the policy.** The [QuotaPolicy documentation](/docs/capabilities/traffic/quota-policy)
  covers per-model buckets, client selectors, `fromMetadata` dynamic limits, and shadow mode.
- **Watch spend.** Token usage per tenant and user is on the
  [metrics Agent Router exports](/docs/capabilities/observability/metrics).

We'd love to hear how you plan token budgets across teams and models. Come say hello in the
[Agent Router community](https://github.com/theagentrouter/agent-router/discussions), and let us
know what you build.
