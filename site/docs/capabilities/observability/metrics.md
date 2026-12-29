---
id: metrics
title: AI/LLM Metrics
sidebar_position: 6
---

import CodeBlock from '@theme/CodeBlock';
import vars from '../../\_vars.json';

When using the Agent Router, it will collect AI specific metrics and expose them to Prometheus for monitoring by default.
This guide provides an overview of the metrics collected by the AI Gateway and how to monitor them using Prometheus.

## Overview

Agent Router is designed to intercept and process AI/LLM requests, that enables it to collect metrics for monitoring and observability.
Currently, it collects metrics and exports them to Prometheus for monitoring in the OpenTelemetry format as specified by the [OpenTelemetry Gen AI Semantic Conventions](https://opentelemetry.io/docs/specs/semconv/attributes-registry/gen-ai/).
Not all metrics are supported yet, but the Agent Router will continue to add more metrics in the future.

### Supported Endpoints

Metrics are collected for the following LLM endpoints:

- **`/v1/chat/completions`** - Chat completions (streaming and non-streaming)
- **`/v1/completions`** - Legacy text completions (streaming and non-streaming)
- **`/v1/embeddings`** - Text embeddings
- **`/cohere/v2/rerank`** - Rerank
- **`/typesafe/v1/systemone`** - TypeSafe System One (Jev)
- **`/anthropic/v1/messages`** - Anthropic messages (streaming and non-streaming)

For example, the Agent Router collects metrics such as:

- [**`gen_ai.client.token.usage`**](https://opentelemetry.io/docs/specs/semconv/gen-ai/gen-ai-metrics/#metric-gen_aiclienttokenusage): Number of tokens processed. The attribute `gen_ai.token.type` can be used to differentiate between input, output, and total tokens.
- [**`gen_ai.server.request.duration`**](https://opentelemetry.io/docs/specs/semconv/gen-ai/gen-ai-metrics/#metric-gen_aiserverrequestduration): Measured from the start of the received request headers in the Agent Router filter to the end of the processed response body processing.
- [**`gen_ai.server.time_to_first_token`**](https://opentelemetry.io/docs/specs/semconv/gen-ai/gen-ai-metrics/#metric-gen_aiservertime_to_first_token): Measured from the start of the received request headers in the Agent Router filter to the receiving of the first token in the response body handling.
- [**`gen_ai.server.time_per_output_token`**](https://opentelemetry.io/docs/specs/semconv/gen-ai/gen-ai-metrics/#metric-gen_aiservertime_per_output_token): The latency between consecutive tokens, if supported, or by chunks/tokens otherwise.

Each metric comes with some default attributes such as:

- `gen_ai.operation.name`
  - `chat`: For `/v1/chat/completions` endpoint.
  - `completion`: For `/v1/completions` endpoint.
  - `embedding`: For `/v1/embeddings` endpoint.
  - `rerank`: For `/cohere/v2/rerank` endpoint.
  - `systemone`: For `/typesafe/v1/systemone` endpoint.
  - `image_generation`: For `/v1/images/generations` endpoint.
  - `messages`: For `/anthropic/v1/messages` endpoint.
- `gen_ai.original.model` - The original model name from the request body
- `gen_ai.request.model` - The model name requested (may be overridden)
- `gen_ai.response.model` - The model name returned in the response
- `gen_ai.provider.name` - The provider name (e.g., `openai`, `anthropic`)
- `gen_ai.backend` - The `AIServiceBackend` that served the request, as `namespace/name`

:::tip

You can enrich the metrics with custom labels extracted from HTTP request headers. Use `controller.requestHeaderAttributes` for a base mapping shared with spans and access logs, and `controller.metricsRequestHeaderAttributes` for metrics-only mappings. Metrics never default to `session.id` because it is high-cardinality. See [values.yaml](https://github.com/theagentrouter/agent-router/blob/main/manifests/charts/ai-gateway-helm/values.yaml) for more details including other configurations.

:::

## Customizing histogram buckets

The metrics above are histograms. When the default bucket boundaries do not match your workload, for example when long-context requests take minutes to return a first token and all land in the `+Inf` bucket, override them with the `controller.metricsHistogramBuckets` Helm value:

```yaml
controller:
  metricsHistogramBuckets:
    gen_ai.server.time_to_first_token: [0.1, 0.5, 1, 5, 30, 60, 120, 300, 600]
    gen_ai.client.token.usage: [256, 4096, 65536, 1048576]
```

Metrics that are not listed keep their defaults:

| Name                                  | Unit    | Default buckets                                                                                          |
| ------------------------------------- | ------- | -------------------------------------------------------------------------------------------------------- |
| `gen_ai.client.token.usage`           | tokens  | 1, 4, 16, 64, 256, 1024, 4096, 16384, 65536, 262144, 1048576, 4194304, 16777216, 67108864                |
| `gen_ai.server.request.duration`      | seconds | 0.01, 0.02, 0.04, 0.08, 0.16, 0.32, 0.64, 1.28, 2.56, 5.12, 10.24, 20.48, 40.96, 81.92                   |
| `gen_ai.server.time_to_first_token`   | seconds | 0.001, 0.005, 0.01, 0.02, 0.04, 0.06, 0.08, 0.1, 0.25, 0.5, 0.75, 1, 2.5, 5, 7.5, 10, 15, 20, 30, 45, 60 |
| `gen_ai.server.time_per_output_token` | seconds | 0.01, 0.025, 0.05, 0.075, 0.1, 0.15, 0.2, 0.3, 0.4, 0.5, 0.75, 1, 2.5                                    |
| `mcp.request.duration`                | seconds | 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10                                                  |
| `mcp.initialization.duration`         | seconds | 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10                                                  |

Boundaries replace the defaults of that metric rather than extending them, and must be strictly increasing, with at most 64 per metric. The `+Inf` bucket is added automatically. They apply to both the Prometheus endpoint and OTLP export.

With `aigw run`, use the `OTEL_AIGW_METRICS_HISTOGRAM_BUCKETS` environment variable described in [aigw run](../../cli/run.md).

:::note
The setting applies to all Gateways managed by the controller, and changing it rolls their pods. Each additional bucket adds a Prometheus time series per label combination.
:::

## Trying it out

Before you begin, you'll need to complete the basic setup from the [Basic Usage](/docs/getting-started/basic-usage) guide.

Then, you can install the prometheus using the following commands:

<CodeBlock language="shell">
{`kubectl apply -f https://raw.githubusercontent.com/theagentrouter/agent-router/${vars.aigwGitRef}/examples/monitoring/monitoring.yaml`}
</CodeBlock>

Let's wait for a while until the Prometheus is up and running.

```shell
kubectl wait --for=condition=ready pod -l app=prometheus -n monitoring
```

To access the Prometheus dashboard, you need to port-forward the Prometheus service to your local machine like this:

```shell
kubectl port-forward -n monitoring svc/prometheus 9090:9090
```

Now open your browser and navigate to `http://localhost:9090` to access the Prometheus dashboard to explore the metrics.

Alternatively, you can make the following requests to see the raw metrics:

```shell
curl http://localhost:9090/api/v1/query --data-urlencode \
  'query=sum(gen_ai_client_token_usage_sum{gateway_envoyproxy_io_owning_gateway_name = "envoy-ai-gateway-basic"}) by (gen_ai_request_model, gen_ai_token_type)' \
  | jq '.data.result[]'
```

and then you would get the response like this, assuming you have made some requests with the model `gpt-4o-mini`:

```json lines
{
  "metric": {
    "gen_ai_request_model": "gpt-4o-mini",
    "gen_ai_token_type": "input"
  },
  "value": [
    1743105857.684,
    "12"
  ]
}
{
  "metric": {
    "gen_ai_request_model": "gpt-4o-mini",
    "gen_ai_token_type": "output"
  },
  "value": [
    1743105857.684,
    "13"
  ]
}
{
  "metric": {
    "gen_ai_request_model": "gpt-4o-mini",
    "gen_ai_token_type": "total"
  },
  "value": [
    1743105857.684,
    "25"
  ]
}
```
