---
id: gmi-cloud
title: Connect GMI Cloud
sidebar_position: 9
---

import CodeBlock from '@theme/CodeBlock';
import vars from '../../\_vars.json';

# Connect GMI Cloud

This guide will help you configure Agent Router to work with GMI Cloud's serverless models through its OpenAI-compatible API.

## Prerequisites

Before you begin, you'll need:

- An API key from the [GMI Cloud Console](https://console.gmicloud.ai) (**Settings → API Keys**)
- Basic setup completed from the [Basic Usage](../basic-usage.md) guide
- Basic configuration removed as described in the [Advanced Configuration](./index.md) overview

## Configuration Steps

:::info
Ready to proceed? Ensure you have followed the steps in [Connect Providers](./index.md).
:::

### 1. Download configuration template

<CodeBlock language="shell">{`curl -O https://raw.githubusercontent.com/theagentrouter/agent-router/${vars.aigwGitRef}/examples/basic/gmi-cloud.yaml`}</CodeBlock>

### 2. Configure GMI Cloud Credentials

Edit the `gmi-cloud.yaml` file to replace the GMI Cloud placeholder value:

- Find the section containing `GMI_API_KEY`
- Replace it with your actual GMI Cloud API key

:::caution Security Note
Make sure to keep your API key secure and never commit it to version control. The key will be stored in a Kubernetes secret.
:::

### 3. Apply Configuration

Apply the updated configuration and wait for the Gateway pod to be ready. If you already have a Gateway running, the secret credential update will be picked up automatically in a few seconds.

```shell
kubectl apply -f gmi-cloud.yaml
kubectl wait pods --timeout=2m \
  -l gateway.envoyproxy.io/owning-gateway-name=envoy-ai-gateway-basic \
  -n envoy-gateway-system \
  --for=condition=Ready
```

The template sends requests to GMI Cloud's OpenAI-compatible endpoint at `https://api.gmi-serving.com/v1`.

### 4. Test the Configuration

You should have set `$GATEWAY_URL` as part of the basic setup before connecting to providers. See the [Basic Usage](../basic-usage.md) page for instructions.

#### Test Chat Completions

```shell
curl -H "Content-Type: application/json" \
  -d '{
    "model": "deepseek-ai/DeepSeek-V4-Pro",
    "messages": [
      { "role": "user", "content": "Explain serverless inference in one sentence." }
    ]
  }' \
  $GATEWAY_URL/v1/chat/completions
```

#### Test Streaming

```shell
curl -N -H "Content-Type: application/json" \
  -d '{
    "model": "deepseek-ai/DeepSeek-V4-Pro",
    "messages": [
      { "role": "user", "content": "Write a short poem about inference." }
    ],
    "stream": true
  }' \
  $GATEWAY_URL/v1/chat/completions
```

## Supported Models

The template configures `deepseek-ai/DeepSeek-V4-Pro`. See the [GMI Cloud model catalog](https://docs.gmicloud.ai/model-quickstarts/text/overview) for other model IDs and what each model supports.

To use another model, add a matching rule to the `AIGatewayRoute` in `gmi-cloud.yaml` and set its `x-ai-eg-model` header value to the model ID.

## Troubleshooting

If you encounter issues:

- Verify your API key is correct and active
- Confirm the requested model ID appears in the GMI Cloud model catalog
- Check pod status:

  ```shell
  kubectl get pods -n envoy-gateway-system
  ```

- View controller logs:

  ```shell
  kubectl logs -n envoy-ai-gateway-system deployment/ai-gateway-controller
  ```

- View External Processor logs:

  ```shell
  kubectl logs -n envoy-gateway-system \
    -l gateway.envoyproxy.io/owning-gateway-name=envoy-ai-gateway-basic \
    -c ai-gateway-extproc
  ```

Common errors:

- `401`: Invalid API key
- `429`: [Rate limit](https://docs.gmicloud.ai/inference-engine/api-reference/rate-limit) exceeded

## Next Steps

After configuring GMI Cloud, return to [Connect Providers](./index.md) to add another provider.
