// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package awsbedrock

// InvokeModelRequest is an InvokeModel or InvokeModelWithResponseStream request.
//
// The body format depends on the model family, so it is not decoded on the request path.
type InvokeModelRequest struct {
	ModelID string `json:"modelId"`
	Stream  bool   `json:"stream"`
	RawBody []byte `json:"-"`
	// Body is only set on a redacted copy, for debug logs.
	Body any `json:"body,omitempty"`
}

// InvokeModelResponse is what the gateway reads from an InvokeModel response. The body itself
// is model specific and is not decoded.
type InvokeModelResponse struct {
	Usage *TokenUsage
}

// InvokeModelStreamChunk is the "chunk" event of InvokeModelWithResponseStream that carries
// [InvocationMetrics], or an empty placeholder recorded at the end of a stream without one.
type InvokeModelStreamChunk struct {
	Usage *TokenUsage
}

// InvokeModelPayloadPart is the payload of a "chunk" event: the model's own JSON chunk, base64 encoded.
type InvokeModelPayloadPart struct {
	Bytes []byte `json:"bytes"`
}

// InvocationMetricsKey is the field Bedrock adds to the last streamed chunk of every model family.
const InvocationMetricsKey = "amazon-bedrock-invocationMetrics"

// InvocationMetrics is the value of [InvocationMetricsKey].
type InvocationMetrics struct {
	InputTokenCount           int64  `json:"inputTokenCount"`
	OutputTokenCount          int64  `json:"outputTokenCount"`
	CacheReadInputTokenCount  *int64 `json:"cacheReadInputTokenCount,omitempty"`
	CacheWriteInputTokenCount *int64 `json:"cacheWriteInputTokenCount,omitempty"`
}

// Response headers in which Bedrock reports the token usage of a non-streaming InvokeModel call.
const (
	InputTokenCountHeader           = "x-amzn-bedrock-input-token-count"             //nolint:gosec // G101: a header name, not a credential.
	OutputTokenCountHeader          = "x-amzn-bedrock-output-token-count"            //nolint:gosec // G101: a header name, not a credential.
	CacheReadInputTokenCountHeader  = "x-amzn-bedrock-cache-read-input-token-count"  //nolint:gosec // G101: a header name, not a credential.
	CacheWriteInputTokenCountHeader = "x-amzn-bedrock-cache-write-input-token-count" //nolint:gosec // G101: a header name, not a credential.
)
