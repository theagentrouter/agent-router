---
id: translation
title: API Translation Reference
sidebar_position: 13
---

Clients call the Agent Router with one API, such as OpenAI Chat Completions or Anthropic Messages, while the backend behind a route may speak a different one. When the two differ, the gateway translates the request and the response. The pages in this section list, for each client API and backend, which fields are mapped and to what, which values change (finish reasons, reasoning effort, tool choice), which fields are dropped without an error, and which requests are rejected. Use them to predict what a client will receive from a given backend, and to see why a field you send has no effect.

## Backend schemas

The API a backend speaks is set by `spec.schema.name` on its `AIServiceBackend` (see [Supported AI Providers](../supported-providers.md) and the [API reference](../../../api/api.mdx)):

| Schema         | Backend API                                                              |
| -------------- | ------------------------------------------------------------------------ |
| `OpenAI`       | OpenAI API and OpenAI-compatible servers                                 |
| `AzureOpenAI`  | Azure OpenAI                                                             |
| `AWSOpenAI`    | The OpenAI-compatible API provided by AWS                                |
| `Anthropic`    | The Anthropic API                                                        |
| `GCPAnthropic` | Claude on Google Cloud Vertex AI (Anthropic Messages format)             |
| `AWSAnthropic` | Claude on Amazon Bedrock through InvokeModel (Anthropic Messages format) |
| `AWSBedrock`   | The Amazon Bedrock Converse API (embeddings use InvokeModel)             |
| `GCPVertexAI`  | Gemini on Google Cloud Vertex AI                                         |

A route can also replace the model the client sent: when a `backendRefs` entry of an `AIGatewayRoute` rule sets `modelNameOverride`, the gateway sends that name to the backend instead of the client's `model` (see [Model Virtualization](../../traffic/model-virtualization.md)).

## Which backends each client API reaches

Each cell says what the gateway does with a request to that endpoint for a backend with that schema:

- **Same API**: the body is sent in the client's API. The gateway rewrites the path, applies `modelNameOverride` (in the body; for `AzureOpenAI`, in the deployment segment of the path), and can change a few fields listed on the endpoint's page.
- **Translated**: the gateway converts the request to the backend's API and converts the response back.
- **Via Chat Completions**: the gateway converts the Responses request to Chat Completions and then applies the Chat Completions translation for that backend.
- **Not supported**: the gateway returns HTTP 422 before calling the backend.

| Schema         | `/v1/chat/completions` | `/anthropic/v1/messages` | `/v1/responses`      | `/v1/embeddings` | `/anthropic/v1/messages/count_tokens` | `/v1/responses/input_tokens` | `/tokenize`   |
| -------------- | ---------------------- | ------------------------ | -------------------- | ---------------- | ------------------------------------- | ---------------------------- | ------------- |
| `OpenAI`       | Same API               | Translated               | Same API¹            | Same API         | Not supported                         | Same API                     | Same API      |
| `AzureOpenAI`  | Same API               | Not supported            | Same API¹            | Same API         | Not supported                         | Same API                     | Not supported |
| `AWSOpenAI`    | Same API               | Not supported            | Same API¹            | Not supported    | Not supported                         | Not supported                | Not supported |
| `Anthropic`    | Not supported          | Same API                 | Not supported        | Not supported    | Same API                              | Not supported                | Not supported |
| `GCPAnthropic` | Translated             | Same API                 | Via Chat Completions | Not supported    | Same API                              | Not supported                | Translated    |
| `AWSAnthropic` | Translated             | Same API                 | Via Chat Completions | Not supported    | Same API                              | Not supported                | Translated    |
| `AWSBedrock`   | Translated             | Translated               | Not supported        | Translated       | Translated                            | Not supported                | Translated    |
| `GCPVertexAI`  | Translated             | Not supported            | Via Chat Completions | Translated       | Not supported                         | Not supported                | Translated    |

¹ Via Chat Completions when the backend sets `spec.schema.responsesTranslation: ChatCompletions` (see [Connecting to AI Providers](../connect-providers.md)).

The paths are the default ones; see [Supported API Endpoints](../supported-endpoints.md) for every endpoint and for custom prefixes. The `Cohere` and `TypeSafe` schemas serve only their own endpoints (rerank and System One) and reject all of the endpoints above.

## Status codes for requests the gateway refuses

| Status | When                                                                                                                                    |
| ------ | --------------------------------------------------------------------------------------------------------------------------------------- |
| 400    | The body cannot be parsed for the endpoint (for example, malformed JSON).                                                               |
| 422    | The body parses but uses a value or feature the backend translation does not support. The response carries the gateway's error message. |
| 500    | Any other failure while translating the request or the response. The client does not receive the gateway's error message.               |

## Pages

- [Chat Completions Translation](./chat-completions.md): OpenAI Chat Completions requests to Claude (Vertex AI, Bedrock InvokeModel), Amazon Bedrock Converse and Gemini backends.
- [Anthropic Messages Translation](./messages.md): Anthropic Messages requests to Claude (Anthropic API, Vertex AI, Bedrock InvokeModel), OpenAI-compatible and Amazon Bedrock Converse backends.
- [Responses API Translation](./responses.md): OpenAI Responses requests on backends with a native Responses API and through the Responses-to-Chat Completions bridge.
- [Embeddings and Token Counting Translation](./embeddings-and-token-counting.md): OpenAI embeddings, Anthropic `count_tokens`, Responses `input_tokens` and `/tokenize` per backend.
