// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"bytes"
	"cmp"
	"fmt"
	"io"
	"strconv"

	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"

	"github.com/envoyproxy/ai-gateway/internal/apischema/awsbedrock"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/metrics"
	"github.com/envoyproxy/ai-gateway/internal/tracing/tracingapi"
)

// NewInvokeModelToAWSBedrockTranslator creates a passthrough translator for native Bedrock
// InvokeModel and InvokeModelWithResponseStream requests.
func NewInvokeModelToAWSBedrockTranslator(modelNameOverride internalapi.ModelNameOverride) InvokeModelTranslator {
	return &invokeModelToAWSBedrockTranslator{modelNameOverride: modelNameOverride}
}

type invokeModelToAWSBedrockTranslator struct {
	modelNameOverride internalapi.ModelNameOverride
	requestModel      internalapi.RequestModel
	stream            bool
	events            awsEventStream
	chunkRecorded     bool
}

// RemovedRequestHeaders implements [RequestHeadersRemover].
func (t *invokeModelToAWSBedrockTranslator) RemovedRequestHeaders() []string {
	return awsBedrockRuntimeRemovedHeaders
}

// RequestBody implements [InvokeModelTranslator.RequestBody].
func (t *invokeModelToAWSBedrockTranslator) RequestBody(raw []byte, body *awsbedrock.InvokeModelRequest, _ bool) (
	newHeaders []internalapi.Header, newBody []byte, err error,
) {
	t.stream = body.Stream
	t.requestModel = cmp.Or(t.modelNameOverride, body.ModelID)
	action := awsbedrock.ModelActionInvoke
	if t.stream {
		action = awsbedrock.ModelActionInvokeStream
	}
	headers, err := awsBedrockRuntimeRequestHeaders(raw, t.requestModel, action)
	if err != nil {
		return nil, nil, err
	}
	return headers, raw, nil
}

// ResponseHeaders implements [InvokeModelTranslator.ResponseHeaders].
func (t *invokeModelToAWSBedrockTranslator) ResponseHeaders(map[string]string) ([]internalapi.Header, error) {
	return nil, nil
}

// ResponseBody implements [InvokeModelTranslator.ResponseBody].
//
// The response is never modified. Usage is read from what Bedrock adds for every model family:
// the token count headers of a non-streaming response, and the invocation metrics of the last
// streamed chunk.
func (t *invokeModelToAWSBedrockTranslator) ResponseBody(respHeaders map[string]string, body io.Reader, endOfStream bool, span tracingapi.InvokeModelSpan) (
	newHeaders []internalapi.Header, newBody []byte, tokenUsage metrics.TokenUsage, responseModel internalapi.ResponseModel, err error,
) {
	if t.stream {
		buf, err := io.ReadAll(body)
		if err != nil {
			return nil, nil, metrics.TokenUsage{}, "", fmt.Errorf("failed to read body: %w", err)
		}
		return nil, nil, t.consumeEvents(buf, endOfStream, span), t.requestModel, nil
	}
	// The body is not needed, but it is drained so that a decoding error is still reported.
	if _, err := io.Copy(io.Discard, body); err != nil {
		return nil, nil, metrics.TokenUsage{}, "", fmt.Errorf("failed to read body: %w", err)
	}
	return nil, nil, recordInvokeResponse(respHeaders, span), t.requestModel, nil
}

func (t *invokeModelToAWSBedrockTranslator) consumeEvents(buf []byte, endOfStream bool, span tracingapi.InvokeModelSpan) (tokenUsage metrics.TokenUsage) {
	t.events.push(buf)
	for {
		msg, ok := t.events.next()
		if !ok {
			break
		}
		usage := invocationMetricsUsage(msg)
		if usage == nil {
			continue
		}
		tokenUsage = converseTokenUsage(usage)
		t.recordChunk(span, usage)
	}
	// The span only gets its final status from a recorded chunk, so a stream without metrics
	// still needs one.
	if endOfStream && !t.chunkRecorded {
		t.recordChunk(span, nil)
	}
	return tokenUsage
}

// recordChunk records only the chunk with the invocation metrics: the recorders read nothing else,
// and a span would otherwise keep every chunk of a long stream.
func (t *invokeModelToAWSBedrockTranslator) recordChunk(span tracingapi.InvokeModelSpan, usage *awsbedrock.TokenUsage) {
	if span == nil {
		return
	}
	span.RecordResponseChunk(&awsbedrock.InvokeModelStreamChunk{Usage: usage})
	t.chunkRecorded = true
}

func recordInvokeResponse(respHeaders map[string]string, span tracingapi.InvokeModelSpan) (tokenUsage metrics.TokenUsage) {
	resp := awsbedrock.InvokeModelResponse{Usage: invokeHeaderUsage(respHeaders)}
	if resp.Usage != nil {
		tokenUsage = converseTokenUsage(resp.Usage)
	}
	if span != nil {
		span.RecordResponse(&resp)
	}
	return tokenUsage
}

func invokeHeaderUsage(h map[string]string) *awsbedrock.TokenUsage {
	in, okIn := headerInt(h, awsbedrock.InputTokenCountHeader)
	out, okOut := headerInt(h, awsbedrock.OutputTokenCountHeader)
	if !okIn && !okOut {
		return nil
	}
	u := &awsbedrock.TokenUsage{InputTokens: in, OutputTokens: out}
	if v, ok := headerInt(h, awsbedrock.CacheReadInputTokenCountHeader); ok {
		u.CacheReadInputTokens = &v
	}
	if v, ok := headerInt(h, awsbedrock.CacheWriteInputTokenCountHeader); ok {
		u.CacheWriteInputTokens = &v
	}
	return u
}

func headerInt(h map[string]string, name string) (int64, bool) {
	v, ok := h[name]
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// invocationMetricsUsage returns the usage of a "chunk" event, or nil when the message carries
// no invocation metrics, as an exception frame does.
func invocationMetricsUsage(msg eventstream.Message) *awsbedrock.TokenUsage {
	var part awsbedrock.InvokeModelPayloadPart
	// Only the last chunk has the metrics, so the model's own JSON is not parsed for the others.
	if json.Unmarshal(msg.Payload, &part) != nil || !bytes.Contains(part.Bytes, []byte(awsbedrock.InvocationMetricsKey)) {
		return nil
	}
	var inner struct {
		Metrics *awsbedrock.InvocationMetrics `json:"amazon-bedrock-invocationMetrics"`
	}
	if json.Unmarshal(part.Bytes, &inner) != nil || inner.Metrics == nil {
		return nil
	}
	m := inner.Metrics
	return &awsbedrock.TokenUsage{
		InputTokens:           m.InputTokenCount,
		OutputTokens:          m.OutputTokenCount,
		CacheReadInputTokens:  m.CacheReadInputTokenCount,
		CacheWriteInputTokens: m.CacheWriteInputTokenCount,
	}
}

// ResponseError implements [InvokeModelTranslator.ResponseError]. The native AWS error is
// returned to the client untouched so SDK error types keep working.
func (t *invokeModelToAWSBedrockTranslator) ResponseError(map[string]string, io.Reader) ([]internalapi.Header, []byte, error) {
	return nil, nil, nil
}
