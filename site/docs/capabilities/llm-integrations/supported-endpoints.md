---
id: supported-endpoints
title: Supported API Endpoints
sidebar_position: 9
---

The Agent Router provides OpenAI-compatible API endpoints as well as the Anthropic-compatible API for routing and managing LLM/AI traffic. This page documents which OpenAI API endpoints and Anthropic-compatible API endpoints are currently supported and their capabilities.

## Overview

The Agent Router acts as a proxy that accepts OpenAI-compatible and Anthropic-compatible requests and routes them to various AI providers. While it maintains compatibility with the OpenAI API specification, it currently supports a subset of the full OpenAI API.

## Supported Endpoints

### Chat Completions

**Endpoint:** `POST /v1/chat/completions`

**Status:** ✅ Fully Supported

**Description:** Create a chat completion response for the given conversation.

**Features:**

- ✅ Streaming and non-streaming responses
- ✅ Function calling
- ✅ Response format specification (including JSON schema)
- ✅ Temperature, top_p, and other sampling parameters
- ✅ System and user messages
- ✅ Audio and video inputs
- ✅ Model selection via request body or `x-ai-eg-model` header
- ✅ Token usage tracking and cost calculation
- ✅ Provider fallback and load balancing

**Supported Providers:**

- OpenAI
- AWS Bedrock (with automatic translation)
- Azure OpenAI (with automatic translation)
- GCP VertexAI (with automatic translation)
- GCP Anthropic (with automatic translation)
- Any OpenAI-compatible provider (Groq, Together AI, Mistral, Tetrate Agent Router Service, etc.)

**Example:**

```bash
curl -H "Content-Type: application/json" \
  -d '{
    "model": "gpt-4o-mini",
    "messages": [
      {
        "role": "user",
        "content": "Hello, how are you?"
      }
    ]
  }' \
  $GATEWAY_URL/v1/chat/completions
```

### Anthropic Messages

**Endpoint:** `POST /anthropic/v1/messages`

**Status:** ✅ Fully Supported

**Description:** Send a structured list of input messages with text and/or image content, and the model will generate the next message in the conversation.

**Features:**

- ✅ Streaming and non-streaming responses
- ✅ Function calling
- ✅ Extended thinking
- ✅ Response format specification (including JSON schema)
- ✅ Temperature, top_p, and other sampling parameters
- ✅ System and user messages
- ✅ Model selection via request body or `x-ai-eg-model` header
- ✅ Token usage tracking and cost calculation
- ✅ Provider fallback and load balancing

**Supported Providers:**

- Anthropic
- GCP Anthropic
- AWS Anthropic
- AWS Bedrock
- AWS Bedrock OpenAI-compatible Chat Completions (`AWSOpenAI`, with automatic translation)

For Bedrock OpenAI-compatible Chat Completions, Agent Router maps adaptive thinking to `enabled` without setting a token budget. This also applies to direct Chat Completions requests when Agent Router replaces the request body. Use `AWSOpenAI` if an `OpenAI` passthrough route needs this behavior.

**Example:**

```bash
curl -H "Content-Type: application/json" \
  -d '{
    "model": "claude-sonnet-4",
    "messages": [
      {
        "role": "user",
        "content": "Hello, how are you?"
      }
    ],
    "max_tokens": 100
  }' \
  $GATEWAY_URL/anthropic/v1/messages
```

### Anthropic Count Tokens

**Endpoint:** `POST /anthropic/v1/messages/count_tokens`

**Status:** ✅ Fully Supported

**Description:** Count the number of input tokens for a Messages API request without actually creating a message. Useful for estimating costs and validating request sizes before sending.

**Features:**

- ✅ Token counting for messages, system prompts, and tools
- ✅ Model selection via request body or `x-ai-eg-model` header
- ✅ Provider fallback and load balancing

**Supported Providers:**

- Anthropic
- GCP Anthropic
- AWS Anthropic

**Example:**

```bash
curl -H "Content-Type: application/json" \
  -H "anthropic-version: 2023-06-01" \
  -d '{
    "model": "claude-sonnet-4",
    "messages": [
      {
        "role": "user",
        "content": "Hello, how are you?"
      }
    ]
  }' \
  $GATEWAY_URL/anthropic/v1/messages/count_tokens
```

**Response:**

```json
{
  "input_tokens": 14
}
```

### Completions

**Endpoint:** `POST /v1/completions`

**Status:** ✅ Fully Supported

**Description:** Create a text completion for the given prompt (legacy endpoint).

**Features:**

- ✅ Non-streaming responses
- ✅ Streaming responses
- ✅ Model selection via request body or `x-ai-eg-model` header
- ✅ Temperature, top_p, and other sampling parameters
- ✅ Single and batch prompt processing
- ✅ Token usage tracking and cost calculation
- ✅ Provider fallback and load balancing
- ✅ Full metrics support (token usage, request duration, time to first token, inter-token latency)

**Supported Providers:**

- OpenAI
- Any OpenAI-compatible provider that supports completions

**Example:**

```bash
curl -H "Content-Type: application/json" \
  -d '{
    "model": "babbage-002",
    "prompt": "def fib(n):\n    if n <= 1:\n        return n\n    else:\n        return fib(n-1) + fib(n-2)",
    "max_tokens": 25,
    "temperature": 0.4,
    "top_p": 0.9
  }' \
  $GATEWAY_URL/v1/completions
```

### Embeddings

**Endpoint:** `POST /v1/embeddings`

**Status:** ✅ Fully Supported

**Description:** Create embeddings for the given input text.

**Features:**

- ✅ Single and batch text embedding
- ✅ Model selection via request body or `x-ai-eg-model` header
- ✅ Token usage tracking and cost calculation
- ✅ Provider fallback and load balancing

**Supported Providers:**

- OpenAI
- AWS Bedrock (Titan models, with automatic translation)
- GCP VertexAI (with automatic translation)
- Any OpenAI-compatible provider that supports embeddings, including Azure OpenAI.

### Image Generation

**Endpoint:** `POST /v1/images/generations`

**Status:** ✅ Supported

**Description:** Generate one or more images from a text prompt using OpenAI-compatible models.

**Features:**

- **Non-streaming responses**: Returns JSON payload with image URLs or base64 content
- **Model selection**: Via request body `model` or `x-ai-eg-model` header
- **Parameters**: `prompt`, `size`, `n`, `quality`, `response_format`
- **Metrics**: Records image count, model, and size; token usage when provided
- **Provider fallback and load balancing**

**Supported Providers:**

- OpenAI
- Any OpenAI-compatible provider that supports image generations

**Example:**

```bash
curl -H "Content-Type: application/json" \
  -d '{
    "model": "gpt-image-1",
    "prompt": "a serene mountain landscape at sunrise in watercolor",
    "size": "1024x1024",
    "n": 1
  }' \
  $GATEWAY_URL/v1/images/generations
```

### Audio Transcriptions

**Endpoint:** `POST /v1/audio/transcriptions`

**Status:** ✅ Supported

**Description:** Transcribe audio into text in the language of the audio.

**Features:**

- ✅ Multipart/form-data file upload (OpenAI-compatible)
- ✅ Model selection via form field `model` or `x-ai-eg-model` header
- ✅ Optional parameters: `language`, `prompt`, `response_format`, `temperature`, `timestamp_granularities[]`
- ✅ JSON and verbose JSON response formats
- ✅ Provider fallback and load balancing
- ✅ Model name virtualization (override model names for backends)

**Supported Providers:**

- OpenAI
- Any OpenAI-compatible provider that supports audio transcriptions

**Example:**

```bash
curl -F "model=whisper-1" \
  -F "file=@audio.mp3" \
  -F "language=en" \
  $GATEWAY_URL/v1/audio/transcriptions
```

### Audio Translations

**Endpoint:** `POST /v1/audio/translations`

**Status:** ✅ Supported

**Description:** Translate audio into English text.

**Features:**

- ✅ Multipart/form-data file upload (OpenAI-compatible)
- ✅ Model selection via form field `model` or `x-ai-eg-model` header
- ✅ Optional parameters: `prompt`, `response_format`, `temperature`
- ✅ Provider fallback and load balancing
- ✅ Model name virtualization (override model names for backends)

**Supported Providers:**

- OpenAI
- Any OpenAI-compatible provider that supports audio translations

**Example:**

```bash
curl -F "model=whisper-1" \
  -F "file=@audio.mp3" \
  $GATEWAY_URL/v1/audio/translations
```

### Responses

**Endpoint:** `POST /v1/responses`

**Status:** ✅ Fully Supported

**Description:** Creates a model response. Provide text or image inputs to generate text or JSON outputs. Have the model call your own custom code or use built-in tools.

**Features:**

- ✅ Streaming and non-streaming responses
- ✅ Function calling
- ✅ MCP Tools support
- ✅ Reasoning
- ✅ Multi-turn conversations
- ✅ Native multimodal support for text and images
- ✅ Response format specification (including JSON schema)
- ✅ Temperature, top_p, and other sampling parameters
- ✅ System and user messages
- ✅ Model selection via request body or `x-ai-eg-model` header
- ✅ Token usage tracking and cost calculation
- ✅ Provider fallback and load balancing

**Supported Providers:**

- OpenAI
- Azure OpenAI with an API version that supports Responses, such as `2025-04-01-preview`
- Any OpenAI-compatible provider (Groq, Together AI, Mistral, Tetrate Agent Router Service, etc.)

Responses requests can also use AWS-hosted Claude (`AWSAnthropic`), Vertex AI Gemini (`GCPVertexAI`), and Vertex AI Claude (`GCPAnthropic`) through their Chat Completions translators.

For `OpenAI`, `AWSOpenAI`, and `AzureOpenAI` backends without a native Responses API, opt in with `schema.responsesTranslation: ChatCompletions`. See [Responses Through Chat Completions](./connect-providers.md#responses-through-chat-completions) for configuration and limitations. Bridged backends do not support all native Responses features listed above.

**Example:**

```bash
curl -H "Content-Type: application/json" \
  -d '{
    "model": "gpt-4.1",
    "input": [
      {
        "role": "user",
        "content": [
          {"type": "input_text", "text": "what is in this image?"},
          {
            "type": "input_image",
            "image_url": "https://upload.wikimedia.org/wikipedia/commons/thumb/d/dd/Gfp-wisconsin-madison-the-nature-boardwalk.jpg/2560px-Gfp-wisconsin-madison-the-nature-boardwalk.jpg"
          }
        ]
      }
    ]
  }' \
  $GATEWAY_URL/v1/responses
```

### Decisions

**Endpoint:** `POST /v1/decisions`

**Status:** ✅ Supported for OpenAI and Azure OpenAI backends

**Description:** Evaluate shared text or image evidence against typed questions and return probabilities, fixed choices, or rubric scores. The request and response use the native OpenAI Decisions API format.

**Features:**

- ✅ `predicate`, `choice`, and `score` questions, including multiple independent questions in one request
- ✅ `refusal` answers when the model declines an individual question
- ✅ Question `instructions` as a string or as an array of `input_text` and `input_image` parts, to give each question its own images
- ✅ Text input and user messages containing text, JSON, and images as inline base64 data URLs or public HTTP or HTTPS URLs
- ✅ Model selection via request body or `x-ai-eg-model` header
- ✅ Model name virtualization, provider fallback, and load balancing
- ✅ Token usage and model metadata from the upstream response
- ❌ Streaming (not documented by the OpenAI Decisions API)
- ❌ `file_id` inputs (not supported by the OpenAI Decisions API)

**Supported Providers:**

- OpenAI
- Azure OpenAI, through the v1 API at `/openai/v1/decisions` without an `api-version` query parameter. Set `model` (or `modelNameOverride`) to the name of your `gpt-6-luna` deployment. For region availability, see the [Azure OpenAI Decisions API guide](https://learn.microsoft.com/en-us/azure/foundry/openai/how-to/decisions).

**Example:**

```bash
curl -H "Content-Type: application/json" \
  -d '{
    "model": "gpt-6-luna",
    "input": "I was charged twice for my order.",
    "questions": [{
      "type": "choice",
      "name": "department",
      "instructions": "Which department should handle this complaint?",
      "choices": [
        {"value": "billing", "description": "Payments, invoices, and refunds."},
        {"value": "technical", "description": "Problems using the product."},
        {"value": "other", "description": "Requests outside these categories."}
      ]
    }]
  }' \
  $GATEWAY_URL/v1/decisions
```

### Responses Input Tokens

**Endpoint:** `POST /v1/responses/input_tokens`

**Status:** ✅ Supported

**Description:** Count the number of input tokens for a Responses API request without generating a response. Accepts the same request body as `/v1/responses` and returns the input token count. This is useful for validating context window fit and estimating cost before making an inference call.

**Features:**

- ✅ Same request body format as `/v1/responses`
- ✅ Model selection via request body or `x-ai-eg-model` header
- ✅ Token usage tracking
- ✅ Provider fallback and load balancing

**Supported Providers:**

- OpenAI
- Azure OpenAI (with automatic `api-version` injection)

**Example:**

```bash
curl -H "Content-Type: application/json" \
  -d '{
    "model": "gpt-4.1",
    "input": "Hello, how are you?",
    "instructions": "You are a helpful assistant."
  }' \
  $GATEWAY_URL/v1/responses/input_tokens
```

**Response Format:**

```json
{
  "input_tokens": 15
}
```

### Rerank

**Endpoint:** `POST /cohere/v2/rerank`

**Status:** ✅ Fully Supported

**Description:** Rerank a list of documents for a given query to return relevance scores and an ordered list. Cohere-compatible API.

**Features:**

- ✅ Single-query document reranking
- ✅ Model selection via request body or `x-ai-eg-model` header
- ✅ Token usage tracking and cost calculation
- ✅ Provider fallback and load balancing

**Supported Providers:**

- Cohere
- Any Cohere-compatible provider that supports rerank, including vLLM.

**Example:**

```bash
curl -H "Content-Type: application/json" \
  -d '{
    "model": "rerank-english-v3.0",
    "query": "What is the capital of France?",
    "documents": [
      "Paris is the capital of France.",
      "Berlin is the capital of Germany."
    ]
  }' \
  $GATEWAY_URL/cohere/v2/rerank
```

### System One (TypeSafe Jev)

**Endpoint:** `POST /typesafe/v1/systemone`

**Status:** ✅ Fully Supported

**Description:** Evaluate application state against typed questions and return structured decisions with probabilities and confidence. Native [TypeSafe AI](https://docs.typesafe.ai/api.md) API, passed through unchanged, so the official TypeSafe SDKs work by changing only the base URL.

**Features:**

- ✅ `noul` (yes/no probability), `choice` (single selection) and `score` (rubric) questions, batched in one call
- ✅ Model selection via request body or `x-ai-eg-model` header, including the `jev-latest` and `jev-preview` aliases
- ✅ Token usage tracking and cost calculation (TypeSafe bills input tokens only)
- ✅ Provider fallback and load balancing
- ❌ Streaming (not offered by the TypeSafe API)

**Supported Providers:**

- TypeSafe AI

**Example:**

```bash
curl -H "Content-Type: application/json" \
  -d '{
    "model": "jev-latest",
    "state": {"ticket": "I was charged twice for order #4471."},
    "questions": {
      "is_billing": {"type": "noul", "instructions": "Is this ticket about billing?"},
      "team": {
        "type": "choice",
        "instructions": "Which team should handle this?",
        "criteria": {"billing": null, "shipping": null, "other": null}
      }
    }
  }' \
  $GATEWAY_URL/typesafe/v1/systemone
```

### Tokenize

**Endpoint:** `POST /tokenize`

**Status:** ✅ Supported

**Description:** Count tokens for text input without generating a response. Useful for cost estimation, prompt optimization, and understanding model input limits. The request format is compatible with the [vLLM tokenize API](https://docs.vllm.ai/en/latest/api/tokenization.html).

**Features:**

- ✅ Chat message tokenization (OpenAI messages format)
- ✅ Completion prompt tokenization (single string prompt)
- ✅ Model selection via `model` field in request body
- ✅ Tool/function call tokenization support
- ✅ Provider fallback and load balancing
- ✅ Metrics support (request duration)

**Supported Providers:**

| Provider                            | API Schema     | Translation Target                                                                                                           | Notes                                                                                 |
| ----------------------------------- | -------------- | ---------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------- |
| OpenAI-compatible (e.g., vLLM)      | `OpenAI`       | Passthrough                                                                                                                  | vLLM natively supports `/tokenize`. OpenAI itself does not offer a tokenize REST API. |
| GCP Vertex AI (Gemini)              | `GCPVertexAI`  | [Gemini CountTokens API](https://cloud.google.com/vertex-ai/generative-ai/docs/model-reference/count-tokens)                 | Supports `media_resolution` parameter.                                                |
| GCP Anthropic (Claude on Vertex AI) | `GCPAnthropic` | [Anthropic MessageCountTokens API](https://cloud.google.com/vertex-ai/generative-ai/docs/partner-models/claude/count-tokens) | Uses `rawPredict` method with `count-tokens` virtual model.                           |
| AWS Bedrock                         | `AWSBedrock`   | [AWS Bedrock CountTokens API](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_CountTokens.html)          | Supports models that implement the Converse API.                                      |
| AWS Bedrock (Anthropic)             | `AWSAnthropic` | [AWS Bedrock CountTokens API](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_CountTokens.html)          | Uses the InvokeModel-style CountTokens API with the Anthropic Messages body.          |

**Chat Message Example:**

```bash
curl -H "Content-Type: application/json" \
  -d '{
    "model": "meta-llama/Llama-3.1-8B-Instruct",
    "messages": [
      {
        "role": "system",
        "content": "You are a helpful assistant."
      },
      {
        "role": "user",
        "content": "How many tokens is this message?"
      }
    ]
  }' \
  $GATEWAY_URL/tokenize
```

**Completion Prompt Example:**

```bash
curl -H "Content-Type: application/json" \
  -d '{
    "model": "meta-llama/Llama-3.1-8B-Instruct",
    "prompt": "Once upon a time, in a land far away"
  }' \
  $GATEWAY_URL/tokenize
```

**Response Format:**

For translated backends (GCP Vertex AI, GCP Anthropic, AWS Bedrock, AWS Bedrock Anthropic), the response contains only the token count:

```json
{
  "count": 15
}
```

For OpenAI-compatible backends that natively support tokenization (e.g., vLLM), the response contains the token count and additional fields may be present depending on request parameters:

```json
{
  "count": 15,
  "max_model_len": 131072,
  "tokens": [1234, 5678, 9012],
  "token_strs": ["Hello", " world", "!"]
}
```

**Configuration Notes:**

- For **vLLM backends**: Configure with `OpenAI` schema. vLLM natively provides `/tokenize` and the gateway passes the request through.
- For **GCP Vertex AI**: Configure with `GCPVertexAI` schema. Requests are automatically translated to the Gemini CountTokens API. Completion prompts are automatically converted to chat messages.
- For **GCP Anthropic**: Configure with `GCPAnthropic` schema. Requests are translated to the Anthropic MessageCountTokens API via `rawPredict`. Completion prompts are automatically converted to chat messages. Model version suffixes (`@default`, `@latest`) are automatically stripped.
- For **AWS Bedrock**: Configure with `AWSBedrock` schema. Requests are translated to the AWS Bedrock CountTokens API using the Converse-style input. Completion prompts are automatically converted to chat messages. Cross-region inference (CRIS) model ID prefixes are automatically stripped.
- For **AWS Bedrock (Anthropic)**: Configure with `AWSAnthropic` schema. Requests are translated to the AWS Bedrock CountTokens API using the InvokeModel-style Anthropic Messages body. Completion prompts are automatically converted to chat messages. Cross-region inference (CRIS) model ID prefixes are automatically stripped.

### Models

**Endpoint:** `GET /v1/models`

**Description:** List available models configured in the AI Gateway.

**Features:**

- ✅ Returns models declared in AIGatewayRoute configurations
- ✅ OpenAI-compatible response format
- ✅ Model metadata (ID, optional display name, owned_by, created timestamp)

Set `modelDisplayName` alongside `headers` in an `AIGatewayRoute` match to give
each model in a rule its own label. Only exact `x-ai-eg-model` matches contribute
to the model list. The match type defaults to `Exact`.

```yaml
spec:
  rules:
    - matches:
        - headers:
            - name: x-ai-eg-model
              value: gpt-4o-mini
          modelDisplayName: "GPT-4o mini"
        - headers:
            - name: x-ai-eg-model
              value: gpt-4o
          modelDisplayName: "GPT-4o"
      backendRefs:
        - name: openai-backend
```

If several matches publish the same ID, use the same label on each or set
`excludeFromModelsEndpoint: true` on rules that should stay out of the list.

Clients still send `gpt-4o-mini` in requests. Agent Router trims surrounding
whitespace and returns the label as `name` on `/v1/models` and `display_name`
on `/anthropic/v1/models`. If the label is missing or blank, the OpenAI response
omits `name` and the Anthropic response uses the ID as `display_name`.

**Example:**

```bash
curl $GATEWAY_URL/v1/models
```

**Response Format:**

```json
{
  "object": "list",
  "data": [
    {
      "id": "gpt-4o-mini",
      "name": "GPT-4o mini",
      "object": "model",
      "created": 1677610602,
      "owned_by": "openai"
    },
    {
      "id": "gpt-4o",
      "name": "GPT-4o",
      "object": "model",
      "created": 1677610602,
      "owned_by": "openai"
    }
  ]
}
```

### Files

**Endpoints:**

- `POST /v1/files` (upload)
- `GET /v1/files` (list)
- `GET /v1/files/{file_id}` (retrieve)
- `GET /v1/files/{file_id}/content` (download content)
- `DELETE /v1/files/{file_id}` (delete)

**Status:** ✅ Supported (OpenAI schema only)

**Description:** Upload, list, retrieve, download, and delete files. Files are backend-scoped
objects; the gateway routes every id-bearing request back to the backend that created the file.

**Features:**

- ✅ Multipart/form-data upload (OpenAI-compatible)
- ✅ Backend-sticky routing via gateway-issued, encrypted file ids
- ✅ List pagination (`after` cursors are gateway-issued ids)
- ✅ Model selection via the `model` form field (upload) or `?model=` query parameter (list) — **required**
- ⚠️ Exactly **one backend per route rule** — rules with multiple `backendRefs` are rejected, so
  provider fallback and load balancing are not supported for Files

**Supported Providers:**

- OpenAI
- Any OpenAI-compatible provider that supports the Files API

Non-OpenAI backend schemas are not supported and the request fails with an error.

:::danger Set a secret file id encryption seed

If the file id encryption seed is left at the well-known default, anyone can decrypt and forge file
and batch ids. Set `--fileIDEncryptionSeed` (or the Helm value `controller.fileIDEncryption.seed`) to
a secret, randomly generated value. See
[Encryption of file ids](./files-api.md#encryption-of-file-ids).

:::

**Example:**

```bash
# Upload (model selects the backend and is stripped before forwarding upstream)
curl -F "purpose=batch" \
  -F "model=gpt-4o-mini" \
  -F "file=@batchinput.jsonl" \
  $GATEWAY_URL/v1/files

# List (model is required)
curl "$GATEWAY_URL/v1/files?model=gpt-4o-mini&limit=20"
```

See the [Files API](./files-api.md) guide for full usage, configuration, and caveats.

### Batches

**Endpoints:**

- `POST /v1/batches` (create)
- `GET /v1/batches` (list)
- `GET /v1/batches/{batch_id}` (retrieve)
- `POST /v1/batches/{batch_id}/cancel` (cancel)

**Status:** ✅ Supported (OpenAI schema only)

**Description:** Create and manage asynchronous batch jobs. A batch is routed to the backend that
holds its input file; batch output and error files are downloadable via the Files API.

**Features:**

- ✅ Backend-sticky routing via gateway-issued, encrypted batch ids
- ✅ No `model` needed on create: the backend is taken from the gateway `input_file_id`
- ✅ List pagination (`?model=` on the first page; `after` cursors are gateway-issued ids)
- ✅ Output and error file ids are gateway file ids, downloadable via `/v1/files/{id}/content`
- ⚠️ Exactly **one backend per route rule** — rules with multiple `backendRefs` are rejected, so
  provider fallback and load balancing are not supported for Batches
- ❌ Token usage of batch work is not metered

**Supported Providers:**

- OpenAI
- Any OpenAI-compatible provider that supports the Batch API

Non-OpenAI backend schemas are not supported and the request fails with an error.

Batch ids use the same encryption seed as file ids; see the warning in [Files](#files).

**Example:**

```bash
curl $GATEWAY_URL/v1/batches -H "Content-Type: application/json" \
  -d '{"input_file_id":"file-<gateway-id>","endpoint":"/v1/chat/completions","completion_window":"24h"}'
```

See the [Batch API](./batch-api.md) guide for full usage and caveats.

### AWS Bedrock Converse (native)

**Endpoints:**

- `POST /aws-bedrock/model/{modelId}/converse`
- `POST /aws-bedrock/model/{modelId}/converse-stream`

**Status:** ✅ Supported (passthrough only, AWS Bedrock backends only)

**Description:** Native AWS Bedrock Converse API for AWS SDK clients. The request body is forwarded to the backend as is, and the native AWS response or error is returned untouched. There is no translation: if the selected backend uses any schema other than `AWSBedrock`, `AWSAnthropic` or `AWSOpenAI`, the request fails with HTTP 422 `invalid request body`.

**Features:**

- ✅ Routing on the model in the URL: the gateway sets the `x-ai-eg-model` header from `{modelId}`, so `AIGatewayRoute` header matches and model name override work as for the other endpoints
- ✅ The client's SigV4 signature is replaced with the credentials of the `BackendSecurityPolicy`; the client's `x-amz-security-token` and `x-amz-content-sha256` headers are dropped
- ✅ Streaming and non-streaming responses
- ✅ Token usage tracking and cost calculation, including cache read and cache write tokens
- ✅ Metrics with the operation label `converse`
- ✅ Tracing records the model and token usage. With OpenInference (the default convention) the raw request is recorded as `input.value` (replaced by a redacted placeholder when `OPENINFERENCE_HIDE_INPUTS=true`), and responses are not recorded. The `gen_ai` convention records no message content
- ✅ Provider fallback and load balancing across AWS Bedrock backends

**Unsupported:**

- `CountTokens`, `ApplyGuardrail` and any other Bedrock operation are not supported and return 404
- An unknown action under `/model/{modelId}/` returns 404, and so does any method other than `POST`

**Supported Providers:**

- AWS Bedrock (`AWSBedrock`, `AWSAnthropic` and `AWSOpenAI` schemas)

The schema only selects how the other endpoints translate requests, so a native Converse request is forwarded the same way for all three. The backend must be the Bedrock runtime endpoint (`bedrock-runtime.<region>.amazonaws.com`).

`InvokeModel` is served under the same prefix, see [AWS Bedrock InvokeModel (native)](#aws-bedrock-invokemodel-native).

**Example:**

Point the AWS SDK at the gateway by overriding the endpoint, including the `/aws-bedrock` prefix. With boto3:

```python
import boto3

client = boto3.client(
    "bedrock-runtime",
    region_name="us-east-1",
    endpoint_url="https://<gateway>/aws-bedrock",
    aws_access_key_id="placeholder",
    aws_secret_access_key="placeholder",
)
client.converse(
    modelId="<model>",
    messages=[{"role": "user", "content": [{"text": "Hello"}]}],
)
```

This sends `POST /aws-bedrock/model/<model>/converse`. Other AWS SDKs and the AWS CLI have an equivalent endpoint override setting.

**Errors:** errors produced by the gateway itself (HTTP 400 invalid JSON, 404 unsupported path or method, 422 unsupported backend schema) are not shaped like AWS errors, so SDKs report them as unknown errors. Errors returned by Bedrock are passed through untouched.

An exception that Bedrock sends inside a streaming response that already started with HTTP 200, such as `ModelStreamErrorException`, also reaches the client unchanged, and the SDK reports it as an error. The gateway does not treat it as a failure: the request is not marked as failed in the metrics or on the trace span. HTTP error statuses, such as 429, are recorded as errors.

**Backend credentials:** every backend needs a `BackendSecurityPolicy`, with AWS credentials (the request is signed with SigV4) or with a Bedrock API key (type `APIKey`, sent as a bearer token). It replaces the client's `Authorization` header, and the client's `x-amz-security-token` and `x-amz-content-sha256` headers are dropped. Without a policy, the client's `Authorization` header is forwarded to AWS as is: a client signature then fails, because it covers the original path, and a client bearer token is used as the Bedrock API key.

**Client credentials:** the gateway does not validate the AWS credentials of the client, because it replaces them with the backend credentials. AWS SDKs that support Bedrock API keys can send a bearer token instead of signing, for example boto3 with the `AWS_BEARER_TOKEN_BEDROCK` environment variable: use the token your gateway authenticates clients with, or a placeholder. Older SDKs can use placeholder AWS credentials. Protect the gateway with an Envoy Gateway `SecurityPolicy` or another authentication mechanism.

**Prefix:** the `/aws-bedrock` prefix is configurable with the Helm value `endpointConfig.awsbedrock` or the extproc flag `--endpointPrefixes=awsbedrock:/x`. An empty value of the flag (`awsbedrock:`) drops the segment and routes at `/model/{modelId}/converse`; the Helm chart does not pass an empty `endpointConfig.awsbedrock` at all, so the default applies. See [Custom endpoint prefixes](#custom-endpoint-prefixes).

:::note Model IDs containing a slash

AWS SDKs send a slash inside a model ID as `%2F`. This covers inference profile ARNs and any alias that contains a slash, such as `bedrock/claude-haiku-4.5`. Envoy Gateway handles escaped slashes according to the `path.escapedSlashesAction` field of the `ClientTrafficPolicy`. Its default, `UnescapeAndRedirect`, unescapes `%2F` and answers with a 307 redirect to the new path. SDKs do not follow redirects on `POST`, so the call fails.

Set `escapedSlashesAction: UnescapeAndForward` on the `ClientTrafficPolicy` targeting the Gateway to forward the request without a redirect. The gateway then sees the plain path and takes the action from its last segment, so the model ID can contain slashes. Filters that read the path see the slash as a separator.

```yaml
apiVersion: gateway.envoyproxy.io/v1alpha1
kind: ClientTrafficPolicy
metadata:
  name: forward-unescaped-slashes
spec:
  targetRefs:
    - group: gateway.networking.k8s.io
      kind: Gateway
      name: <gateway>
  path:
    escapedSlashesAction: UnescapeAndForward
```

`KeepUnchanged` also avoids the redirect. It passes the escaped path through and the gateway decodes `%2F` once, but every other filter in the chain that reads the path, such as authorization or usage, must then decode it itself. The remaining value is `RejectRequest`.

:::

### AWS Bedrock InvokeModel (native)

**Endpoints:**

- `POST /aws-bedrock/model/{modelId}/invoke`
- `POST /aws-bedrock/model/{modelId}/invoke-with-response-stream`

**Status:** ✅ Supported (passthrough only, AWS Bedrock backends only)

**Description:** Native AWS Bedrock InvokeModel API for AWS SDK clients, for any model family (Anthropic Claude, Amazon Titan and Nova, Meta Llama, embeddings, and so on). The request body is forwarded to the backend as is, and the native AWS response, event stream or error is returned untouched. There is no translation: on an `AWSAnthropic` backend, for example, the gateway does not add `anthropic_version` or remove `model`, so the body must already be in the format Bedrock expects for the model. The model is only in the URL: the gateway never adds or rewrites a `model` field in the body, so one that is present reaches Bedrock, which may reject it. If the selected backend uses a schema other than `AWSBedrock`, `AWSAnthropic` or `AWSOpenAI`, the request fails with HTTP 422 `invalid request body`.

**Features:**

- ✅ Routing on the model in the URL, backend and client credentials (AWS credentials or a Bedrock API key on the backend, the SDKs' bearer token mode on the client) and the prefix work as for [Converse](#aws-bedrock-converse-native), including the note on model IDs that contain a slash
- ✅ Streaming and non-streaming responses
- ✅ Token usage tracking and cost calculation for every model family. Bedrock reports usage outside the model's own body: in the `x-amzn-bedrock-input-token-count` and `x-amzn-bedrock-output-token-count` response headers (plus the cache read and cache write headers when prompt caching is used), and in the `amazon-bedrock-invocationMetrics` object of the last streamed chunk. The gateway reads those, so it does not depend on the body format of the model. A response that carries neither records no usage
- ✅ Metrics with the operation label `invoke_model`
- ✅ Tracing records the model and token usage, with the `invoke_model` operation for the `gen_ai` convention and an `InvokeModel` span for OpenInference. The raw request is recorded as for Converse; responses and message content are not recorded
- ✅ Provider fallback and load balancing across AWS Bedrock backends

**Unsupported:**

- `StartAsyncInvoke`, `CountTokens` and any other Bedrock operation return 404
- Request bodies that do not parse as JSON return 400. Bedrock requires JSON for every model and rejects any other invalid body itself

**Supported Providers:**

- AWS Bedrock (`AWSBedrock`, `AWSAnthropic` and `AWSOpenAI` schemas). The backend must be the Bedrock runtime endpoint (`bedrock-runtime.<region>.amazonaws.com`)

**Example:**

With boto3, using the same client as in the Converse example:

```python
import json

client.invoke_model(
    modelId="<model>",
    body=json.dumps({
        "anthropic_version": "bedrock-2023-05-31",
        "max_tokens": 256,
        "messages": [{"role": "user", "content": "Hello"}],
    }),
)
```

This sends `POST /aws-bedrock/model/<model>/invoke`.

**Errors:** as for Converse, errors produced by the gateway itself are not shaped like AWS errors, and errors returned by Bedrock are passed through untouched. An exception event inside a streamed response that started with HTTP 200 is passed through to the client, but the request is recorded as successful.

## Provider-Endpoint Compatibility Table

The following table summarizes which providers support which endpoints:

| Provider                                                                                              | Chat Completions | Completions | Embeddings | Image Generation | Anthropic Messages | Count Tokens | Rerank | System One | Tokenize | Files | Notes                                                                                                                |
| ----------------------------------------------------------------------------------------------------- | :--------------: | :---------: | :--------: | :--------------: | :----------------: | :----------: | :----: | :--------: | :------: | :---: | -------------------------------------------------------------------------------------------------------------------- |
| [OpenAI](https://platform.openai.com/docs/api-reference)                                              |        ✅        |     ✅      |     ✅     |        ❌        |         ✅         |      ❌      |   ❌   |     ❌     |    ❌    |  ✅   | OpenAI does not offer a tokenize REST API                                                                            |
| [AWS Bedrock](https://docs.aws.amazon.com/bedrock/latest/APIReference/)                               |        ✅        |     🚧      |     ✅     |        ❌        |         ❌         |      ❌      |   ❌   |     ❌     |    ❌    |  ❌   | Via API translation (embeddings: Titan models only); also native Converse and InvokeModel passthrough                |
| [Azure OpenAI](https://learn.microsoft.com/en-us/azure/ai-services/openai/reference)                  |        ✅        |     🚧      |     ✅     |        ❌        |         ⚠️         |      ❌      |   ❌   |     ❌     |    ❌    |  ⚠️   | Via API translation or via [OpenAI-compatible API](https://learn.microsoft.com/en-us/azure/ai-foundry/openai/latest) |
| [Google Gemini](https://ai.google.dev/gemini-api/docs/openai)                                         |        ✅        |     ⚠️      |     ✅     |        ⚠️        |         ❌         |      ❌      |   ❌   |     ❌     |    ❌    |  ❌   | Via OpenAI-compatible API                                                                                            |
| [Groq](https://console.groq.com/docs/openai)                                                          |        ✅        |     ❌      |     ❌     |        ❌        |         ❌         |      ❌      |   ❌   |     ❌     |    ❌    |  ❌   | Via OpenAI-compatible API                                                                                            |
| [Grok](https://docs.x.ai/docs/api-reference)                                                          |        ✅        |     ⚠️      |     ❌     |        ⚠️        |         ❌         |      ❌      |   ❌   |     ❌     |    ❌    |  ❌   | Via OpenAI-compatible API                                                                                            |
| [Together AI](https://docs.together.ai/docs/openai-api-compatibility)                                 |        ⚠️        |     ⚠️      |     ⚠️     |        ⚠️        |         ❌         |      ❌      |   ❌   |     ❌     |    ❌    |  ❌   | Via OpenAI-compatible API                                                                                            |
| [Cohere](https://docs.cohere.com/v2/docs/compatibility-api)                                           |        ⚠️        |     ⚠️      |     ⚠️     |        ❌        |         ❌         |      ❌      |   ✅   |     ❌     |    ❌    |  ❌   | Via OpenAI-compatible API and Cohere V2 API for rerank                                                               |
| [Mistral](https://docs.mistral.ai/api/)                                                               |        ⚠️        |     ⚠️      |     ⚠️     |        ❌        |         ❌         |      ❌      |   ❌   |     ❌     |    ❌    |  ❌   | Via OpenAI-compatible API                                                                                            |
| [DeepInfra](https://deepinfra.com/docs/inference)                                                     |        ✅        |     ⚠️      |     ✅     |        ⚠️        |         ❌         |      ❌      |   ❌   |     ❌     |    ❌    |  ❌   | Via OpenAI-compatible API                                                                                            |
| [DeepSeek](https://api-docs.deepseek.com/)                                                            |        ⚠️        |     ⚠️      |     ❌     |        ❌        |         ❌         |      ❌      |   ❌   |     ❌     |    ❌    |  ❌   | Via OpenAI-compatible API                                                                                            |
| [FlexAI](https://docs.flex.ai/inference-api/overview)                                                 |        ⚠️        |     ⚠️      |     ⚠️     |        ⚠️        |         ❌         |      ❌      |   ❌   |     ❌     |    ❌    |  ⚠️   | Via OpenAI-compatible API; also serves `/v1/audio/transcriptions` and `/v1/audio/speech`                             |
| [Heabsy](https://api.heabsy.com/docs)                                                                 |        ⚠️        |     ❌      |     ❌     |        ❌        |         ❌         |      ❌      |   ❌   |     ❌     |    ❌    |  ❌   | Via OpenAI-compatible API                                                                                            |
| [Hunyuan](https://cloud.tencent.com/document/product/1729/111007)                                     |        ⚠️        |     ⚠️      |     ⚠️     |        ❌        |         ❌         |      ❌      |   ❌   |     ❌     |    ❌    |  ❌   | Via OpenAI-compatible API                                                                                            |
| [Tencent LLM Knowledge Engine](https://www.tencentcloud.com/document/product/1255/70381)              |        ⚠️        |     ❌      |     ❌     |        ❌        |         ❌         |      ❌      |   ❌   |     ❌     |    ❌    |  ❌   | Via OpenAI-compatible API                                                                                            |
| [Tetrate Agent Router Service (TARS)](https://router.tetrate.ai/)                                     |        ⚠️        |     ⚠️      |     ⚠️     |        ❌        |         ❌         |      ❌      |   ❌   |     ❌     |    ❌    |  ❌   | Via OpenAI-compatible API                                                                                            |
| [Google Vertex AI](https://cloud.google.com/vertex-ai/docs/reference/rest)                            |        ✅        |     🚧      |     ✅     |        ❌        |         ❌         |      ❌      |   ❌   |     ❌     |    ✅    |  ❌   | Via API translation                                                                                                  |
| [Anthropic on Vertex AI](https://cloud.google.com/vertex-ai/generative-ai/docs/partner-models/claude) |        ✅        |     ❌      |     🚧     |        ❌        |         ✅         |      ✅      |   ❌   |     ❌     |    ✅    |  ❌   | Via API translation                                                                                                  |
| [Anthropic on AWS Bedrock](https://aws.amazon.com/bedrock/anthropic/)                                 |        🚧        |     ❌      |     ❌     |        ❌        |         ✅         |      ✅      |   ❌   |     ❌     |    ✅    |  ❌   | Native Anthropic API                                                                                                 |
| [SambaNova](https://docs.sambanova.ai/sambastudio/latest/open-ai-api.html)                            |        ✅        |     ⚠️      |     ✅     |        ❌        |         ❌         |      ❌      |   ❌   |     ❌     |    ❌    |  ❌   | Via OpenAI-compatible API                                                                                            |
| [Anthropic](https://docs.claude.com/en/home)                                                          |        ✅        |     ❌      |     ❌     |        ❌        |         ✅         |      ✅      |   ❌   |     ❌     |    ❌    |  ❌   | Via OpenAI-compatible API and Native Anthropic API                                                                   |
| [vLLM](https://docs.vllm.ai/en/latest/)                                                               |        ✅        |     ✅      |     ✅     |        ❌        |         ❌         |      ❌      |   ❌   |     ❌     |    ✅    |  ⚠️   | Via OpenAI-compatible API; native `/tokenize` support                                                                |
| [TypeSafe AI](https://docs.typesafe.ai/api.md)                                                        |        ❌        |     ❌      |     ❌     |        ❌        |         ❌         |      ❌      |   ❌   |     ✅     |    ❌    |  ❌   | Native System One API for the Jev decision model                                                                     |

- ✅ - Supported and Tested on Agent Router CI
- ⚠️️ - Expected to work based on provider documentation, but not tested on the CI.
- ❌ - Not supported according to provider documentation.
- 🚧 - Unimplemented, or under active development but planned for future releases

## Custom endpoint prefixes

By default, the gateway registers provider endpoints under these prefixes:

- OpenAI: `/`
- Cohere: `/cohere`
- Anthropic: `/anthropic`
- TypeSafe: `/typesafe`
- AWS Bedrock native APIs (Converse, InvokeModel): `/aws-bedrock`

You can override them via Helm using values under `endpointConfig`:

```yaml
# values.yaml
endpointConfig:
  # Explicit provider roots
  openai: ""
  cohere: "/cohere"
  anthropic: "/anthropic"
  typesafe: "/typesafe"
  awsbedrock: "/aws-bedrock"
  # rootPrefix applies to all routes; final paths are <rootPrefix><providerPrefix>/...
  # endpointConfig:
  #   rootPrefix: "/"
```

Or with helm CLI:

```bash
helm upgrade --install ai-gateway envoyproxy/ai-gateway-helm \
  -n envoy-ai-gateway-system --create-namespace \
  --set 'endpointConfig.openai=/' \
  --set 'endpointConfig.cohere=/cohere' \
  --set 'endpointConfig.anthropic=/anthropic' \
  --set 'endpointConfig.typesafe=/typesafe' \
  --set 'endpointConfig.awsbedrock=/aws-bedrock'
```

Notes:

- `endpointConfig.rootPrefix` (default `/`) is prepended to all provider prefixes.
- Only these keys are accepted: `openai`, `cohere`, `anthropic`, `typesafe`, `awsbedrock`.
- Omitted keys use the defaults listed above. An empty value removes that provider's path segment, except for `awsbedrock`, which the chart then leaves unset (useful when pinning an extproc image that predates it).

## What's Next

To learn more about configuring and using the Agent Router with these endpoints:

- **[Supported Providers](./supported-providers.md)** - Complete list of supported AI providers and their configurations
- **[Usage-Based Rate Limiting](../traffic/usage-based-ratelimiting.md)** - Configure token-based rate limiting and cost controls
- **[Provider Fallback](../traffic/provider-fallback.md)** - Set up automatic failover between providers for high availability
- **[Metrics and Monitoring](../observability/metrics.md)** - Monitor usage, costs, and performance metrics

[issue#609]: https://github.com/theagentrouter/agent-router/issues/609
