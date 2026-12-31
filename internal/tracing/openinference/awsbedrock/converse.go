// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

// Package awsbedrock provides OpenInference span recorders for AWS Bedrock APIs.
package awsbedrock

import (
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	bedrockschema "github.com/envoyproxy/ai-gateway/internal/apischema/awsbedrock"
	"github.com/envoyproxy/ai-gateway/internal/metrics"
	"github.com/envoyproxy/ai-gateway/internal/tracing/openinference"
	"github.com/envoyproxy/ai-gateway/internal/tracing/tracingapi"
)

var startOpts = []trace.SpanStartOption{trace.WithSpanKind(trace.SpanKindInternal)}

// ConverseRecorder implements recorders for OpenInference Bedrock Converse spans.
//
// The raw request body is recorded as the input value, or a redacted placeholder when inputs are hidden.
type ConverseRecorder struct {
	traceConfig *openinference.TraceConfig
}

// NewConverseRecorder creates a tracingapi.ConverseRecorder with the given
// config, falling back to the OpenInference environment configuration.
func NewConverseRecorder(config *openinference.TraceConfig) tracingapi.ConverseRecorder {
	if config == nil {
		config = openinference.NewTraceConfigFromEnv()
	}
	return &ConverseRecorder{traceConfig: config}
}

// StartParams implements the same method as defined in tracingapi.ConverseRecorder.
func (r *ConverseRecorder) StartParams(*bedrockschema.ConverseRequest, []byte) (spanName string, opts []trace.SpanStartOption) {
	return "Converse", startOpts
}

// RecordRequest implements the same method as defined in tracingapi.ConverseRecorder.
func (r *ConverseRecorder) RecordRequest(span trace.Span, req *bedrockschema.ConverseRequest, body []byte) {
	recordRequest(span, r.traceConfig, req.ModelID, body)
}

// recordRequest records the attributes shared by the native Bedrock requests, whose model is in
// the URL and whose raw body is the input value.
func recordRequest(span trace.Span, config *openinference.TraceConfig, modelID string, body []byte) {
	attrs := []attribute.KeyValue{
		attribute.String(openinference.SpanKind, openinference.SpanKindLLM),
		attribute.String(openinference.LLMSystem, openinference.LLMSystemAmazon),
		attribute.String(openinference.LLMModelName, modelID),
	}
	if config.HideInputs {
		attrs = append(attrs, attribute.String(openinference.InputValue, openinference.RedactedValue))
	} else {
		attrs = append(attrs,
			attribute.String(openinference.InputValue, openinference.StringView(body)),
			attribute.String(openinference.InputMimeType, openinference.MimeTypeJSON),
		)
	}
	span.SetAttributes(attrs...)
}

// RecordResponse implements the same method as defined in tracingapi.ConverseRecorder.
func (r *ConverseRecorder) RecordResponse(span trace.Span, resp *bedrockschema.ConverseResponse) {
	recordUsage(span, resp.Usage)
	span.SetStatus(codes.Ok, "")
}

// RecordResponseChunks implements the same method as defined in tracingapi.ConverseRecorder.
func (r *ConverseRecorder) RecordResponseChunks(span trace.Span, chunks []*bedrockschema.ConverseStreamEvent) {
	for i := len(chunks) - 1; i >= 0; i-- {
		if chunks[i] != nil && chunks[i].Usage != nil {
			recordUsage(span, chunks[i].Usage)
			break
		}
	}
	span.SetStatus(codes.Ok, "")
}

// RecordResponseOnError implements the same method as defined in tracingapi.ConverseRecorder.
func (r *ConverseRecorder) RecordResponseOnError(span trace.Span, statusCode int, body []byte) {
	openinference.RecordResponseError(span, statusCode, string(body))
}

func recordUsage(span trace.Span, usage *bedrockschema.TokenUsage) {
	if usage == nil {
		return
	}
	u := metrics.ExtractTokenUsageFromExplicitCaching(usage.InputTokens, usage.OutputTokens, usage.CacheReadInputTokens, usage.CacheWriteInputTokens)
	input, _ := u.InputTokens()
	output, _ := u.OutputTokens()
	total, _ := u.TotalTokens()
	attrs := []attribute.KeyValue{
		attribute.Int(openinference.LLMTokenCountPrompt, int(input)),
		attribute.Int(openinference.LLMTokenCountCompletion, int(output)),
		attribute.Int(openinference.LLMTokenCountTotal, int(total)),
	}
	if usage.CacheReadInputTokens != nil {
		attrs = append(attrs, attribute.Int(openinference.LLMTokenCountPromptCacheHit, int(*usage.CacheReadInputTokens)))
	}
	if usage.CacheWriteInputTokens != nil {
		attrs = append(attrs, attribute.Int(openinference.LLMTokenCountPromptCacheWrite, int(*usage.CacheWriteInputTokens)))
	}
	span.SetAttributes(attrs...)
}
