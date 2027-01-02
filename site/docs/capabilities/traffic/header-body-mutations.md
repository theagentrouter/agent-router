---
id: header-body-mutations
title: Header and Body Mutations
sidebar_position: 7
---

# Header and Body Mutations

Agent Router allows you to mutate HTTP headers and JSON request body fields before requests are sent to backends. This is useful for adding provider-specific headers, setting service tiers, or removing internal fields before forwarding to upstream providers.

## Use Cases

- Add custom headers required by specific backends (e.g., organization IDs, API keys).
- Set JSON body fields like `service_tier`, `max_tokens`, or `temperature` per backend.
- Remove internal or sensitive fields before forwarding requests to upstream providers.
- Override default values on a per-backend or per-route basis.

## Where Mutations Can Be Configured

Mutations can be configured at two levels:

- **AIServiceBackend** — Mutations defined here apply to **all requests** routed to this backend, regardless of which route matched.
- **AIGatewayRoute backendRef** — Mutations defined here apply **only when traffic matches a specific route rule** and is sent to the referenced backend.

:::note Precedence
When both route-level and backend-level mutations are defined, **route-level takes precedence** over backend-level for conflicting operations. Non-conflicting operations from both levels are applied together.
:::

## Header Mutations

Use `headerMutation` to add, overwrite, or remove HTTP headers on the outgoing request.

### Setting Headers

The `set` field overwrites an existing header or adds it if not present. A maximum of 16 entries is allowed.

```yaml
headerMutation:
  set:
    - name: "x-custom-header"
      value: "my-value"
```

For example, given an incoming request with `my-header: foo`, the following configuration changes it to `my-header: bar`:

```yaml
headerMutation:
  set:
    - name: "my-header"
      value: "bar"
```

### Removing Headers

The `remove` field removes the specified headers from the request. Header names are **case-insensitive** (per [RFC 2616](https://datatracker.ietf.org/doc/html/rfc2616#section-4.2)). A maximum of 16 entries is allowed.

```yaml
headerMutation:
  remove:
    - "x-internal-header"
    - "x-debug-header"
```

## Body Mutations

Use `bodyMutation` to add, overwrite, or remove top-level JSON fields in the HTTP request body.

:::warning
Only **top-level** fields are currently supported. Nested field paths are not available.
:::

### Setting Body Fields

The `set` field overwrites an existing JSON field or adds it if not present. A maximum of 16 entries is allowed.

```yaml
bodyMutation:
  set:
    - path: "service_tier"
      value: '"scale"'
    - path: "max_tokens"
      value: "4096"
    - path: "temperature"
      value: "0.7"
```

The `value` field is parsed as raw JSON. This means different value types require different formatting:

| Type    | Example `value`      | Result in JSON body |
| ------- | -------------------- | ------------------- |
| String  | `'"scale"'`          | `"scale"`           |
| Number  | `"42"`               | `42`                |
| Boolean | `"true"`             | `true`              |
| Object  | `'{"key": "value"}'` | `{"key": "value"}`  |
| Array   | `"[1, 2, 3]"`        | `[1, 2, 3]`         |
| Null    | `"null"`             | `null`              |

:::tip
String values require inner quotes. For example, to set a field to the string `"scale"`, use `'"scale"'` in YAML. Numeric and boolean values do not need inner quotes.
:::

### Removing Body Fields

The `remove` field removes the specified top-level fields from the request body. A maximum of 16 entries is allowed.

```yaml
bodyMutation:
  remove:
    - "internal_flag"
    - "debug_mode"
```

## Conditional Mutations

The `conditionalMutations` list on an AIGatewayRoute backendRef applies header and body mutations only when a CEL expression evaluates to true for the current upstream attempt. The entries are applied **after** the regular `headerMutation` / `bodyMutation`, in list order.

This is useful when a mutation only makes sense on some attempts of a request: try a cheaper service tier on the first attempts and retry the same backends on the regular tier after a failure, drop a "fail fast" hint on retries, or mark retries with a header. Without this, the same effect requires duplicating every backendRef at another priority, which halves the number of distinct backends a rule can fall back across due to the 16 backendRefs limit per rule.

```yaml
apiVersion: aigateway.envoyproxy.io/v1beta1
kind: AIGatewayRoute
metadata:
  name: my-route
spec:
  rules:
    - backendRefs:
        - name: my-openai-backend
          bodyMutation:
            remove: ["serviceTier"] # every attempt: drop any client-supplied tier
          conditionalMutations:
            - name: flex
              when: "upstream.attempt <= 2"
              bodyMutation:
                set:
                  - path: "serviceTier"
                    value: '{"type":"flex"}'
              headerMutation:
                set:
                  - name: "x-service-tier"
                    value: "flex"
```

With the Envoy Gateway `BackendTrafficPolicy` retry settings (`retry.numAttemptsPerPriority: 1` and `retry.numRetries`) and one pass over the backends per attempt, `upstream.attempt <= 2` gives two passes over the backends: the first two attempts carry the mutation and the later attempts do not, without duplicating backendRefs.

### CEL Attributes

The following attributes are available in the `when` expression:

| Attribute          | Type              | Description                                                                                                                  |
| ------------------ | ----------------- | ---------------------------------------------------------------------------------------------------------------------------- |
| `upstream.attempt` | int               | The 1-based attempt number for the request. It counts all upstream attempts, including retries to the same backend priority. |
| `request.headers`  | map[string]string | The request headers with lowercased header names, e.g. `request.headers['x-foo'] == 'bar'`.                                  |
| `request.model`    | string            | The model name in the request after any `modelNameOverride`, e.g. `request.model == 'gpt-4'`.                                |

Expressions are compiled once at configuration time: an expression that fails to compile fails the configuration. During request processing, an expression that errors or returns a non-boolean value is treated as false (the mutation is skipped).

### Semantics and Observability

- "Attempt" means the attempt of the request, not per backend: the same conditional mutation applies to whichever backend the attempt lands on.
- When a mutation does not apply on a retry, nothing from earlier attempts leaks: on retry the gateway rebuilds the headers and body from the original request before applying the mutations.
- The names of the conditional mutations that applied to the attempt that produced the response are recorded in the dynamic metadata under the `io.envoy.ai_gateway/conditional_mutations` key, so access logs can tell which mutations were in effect (for example, for usage or billing of a lower tier). When a backend has conditional mutations configured, the key is present on every attempt, as an empty list when none applied.

:::note Scope
Conditional mutations are only supported on AIGatewayRoute backendRefs for the chat/completions style endpoints. The Batches and Files APIs do not support them at first, and they are ignored when a backendRef references an InferencePool.
:::

## Complete Examples

### Example 1: AIServiceBackend with Mutations

This example configures an `AIServiceBackend` that adds a custom organization header and sets `service_tier` while removing an internal tracking field for all requests routed to this backend:

```yaml
apiVersion: aigateway.envoyproxy.io/v1alpha1
kind: AIServiceBackend
metadata:
  name: my-openai-backend
spec:
  schema:
    name: OpenAI
  backendRef:
    name: my-openai-backend
    kind: Backend
    group: gateway.envoyproxy.io
  headerMutation:
    set:
      - name: "x-custom-org"
        value: "my-org-id"
  bodyMutation:
    set:
      - path: "service_tier"
        value: '"scale"'
    remove:
      - "internal_tracking_id"
```

### Example 2: AIGatewayRoute backendRef with Mutations

This example configures route-level mutations that apply only when requests match a specific route rule. Here, requests for `gpt-4` get a premium header and an increased `max_tokens` value:

```yaml
apiVersion: aigateway.envoyproxy.io/v1alpha1
kind: AIGatewayRoute
metadata:
  name: my-route
spec:
  parentRefs:
    - name: my-gateway
      kind: Gateway
      group: gateway.networking.k8s.io
  rules:
    - matches:
        - headers:
            - type: Exact
              name: x-ai-eg-model
              value: gpt-4
      backendRefs:
        - name: my-openai-backend
          headerMutation:
            set:
              - name: "x-route-specific"
                value: "premium"
          bodyMutation:
            set:
              - path: "max_tokens"
                value: "8192"
```

## Precedence Rules

:::note
When both route-level and backend-level mutations are defined for the same backend:

- **Route-level mutations take precedence** over backend-level mutations for conflicting operations (e.g., both setting the same header name or body field path).
- **Non-conflicting operations from both levels are applied together.** For example, if the backend-level sets header `x-org` and the route-level sets header `x-tier`, both headers are added to the request.
  :::

## References

- [AIServiceBackend](../../api/api.mdx#aiservicebackend)
- [AIGatewayRoute](../../api/api.mdx#aigatewayroute)
