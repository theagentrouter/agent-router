// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package awsbedrock

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/sdk/trace"
	oteltrace "go.opentelemetry.io/otel/trace"
	"k8s.io/utils/ptr"

	bedrockschema "github.com/envoyproxy/ai-gateway/internal/apischema/awsbedrock"
	"github.com/envoyproxy/ai-gateway/internal/testing/testotel"
	"github.com/envoyproxy/ai-gateway/internal/tracing/openinference"
)

var (
	converseReq     = &bedrockschema.ConverseRequest{ModelID: "anthropic.claude-3"}
	converseReqBody = []byte(`{"messages":[{"role":"user","content":[{"text":"hi"}]}]}`)
	converseUsage   = &bedrockschema.TokenUsage{InputTokens: 10, OutputTokens: 20, TotalTokens: 30}
	converseAttrs   = []attribute.KeyValue{
		attribute.Int(openinference.LLMTokenCountPrompt, 10),
		attribute.Int(openinference.LLMTokenCountCompletion, 20),
		attribute.Int(openinference.LLMTokenCountTotal, 30),
	}
)

func TestConverseRecorder_StartParams(t *testing.T) {
	spanName, opts := NewConverseRecorder(nil).StartParams(converseReq, converseReqBody)
	actualSpan := testotel.RecordNewSpan(t, spanName, opts...)

	require.Equal(t, "Converse", actualSpan.Name)
	require.Equal(t, oteltrace.SpanKindInternal, actualSpan.SpanKind)
}

func TestConverseRecorder_RecordRequest(t *testing.T) {
	base := []attribute.KeyValue{
		attribute.String(openinference.SpanKind, openinference.SpanKindLLM),
		attribute.String(openinference.LLMSystem, openinference.LLMSystemAmazon),
		attribute.String(openinference.LLMModelName, "anthropic.claude-3"),
	}

	t.Run("basic request", func(t *testing.T) {
		recorder := NewConverseRecorder(&openinference.TraceConfig{})
		actualSpan := testotel.RecordWithSpan(t, func(span oteltrace.Span) bool {
			recorder.RecordRequest(span, converseReq, converseReqBody)
			return false
		})
		openinference.RequireAttributesEqual(t, append(base,
			attribute.String(openinference.InputValue, string(converseReqBody)),
			attribute.String(openinference.InputMimeType, openinference.MimeTypeJSON),
		), actualSpan.Attributes)
	})

	t.Run("hide inputs", func(t *testing.T) {
		recorder := NewConverseRecorder(&openinference.TraceConfig{HideInputs: true})
		actualSpan := testotel.RecordWithSpan(t, func(span oteltrace.Span) bool {
			recorder.RecordRequest(span, converseReq, converseReqBody)
			return false
		})
		openinference.RequireAttributesEqual(t, append(base,
			attribute.String(openinference.InputValue, openinference.RedactedValue),
		), actualSpan.Attributes)
	})
}

func TestConverseRecorder_RecordResponse(t *testing.T) {
	recorder := NewConverseRecorder(&openinference.TraceConfig{})
	actualSpan := testotel.RecordWithSpan(t, func(span oteltrace.Span) bool {
		recorder.RecordResponse(span, &bedrockschema.ConverseResponse{Usage: converseUsage})
		return false
	})

	openinference.RequireAttributesEqual(t, converseAttrs, actualSpan.Attributes)
	require.Equal(t, trace.Status{Code: codes.Ok}, actualSpan.Status)
}

func TestConverseRecorder_RecordResponseChunks(t *testing.T) {
	recorder := NewConverseRecorder(&openinference.TraceConfig{})
	actualSpan := testotel.RecordWithSpan(t, func(span oteltrace.Span) bool {
		recorder.RecordResponseChunks(span, []*bedrockschema.ConverseStreamEvent{
			{EventType: "messageStart"},
			{EventType: "metadata", Usage: converseUsage},
		})
		return false
	})

	openinference.RequireAttributesEqual(t, converseAttrs, actualSpan.Attributes)
	require.Equal(t, trace.Status{Code: codes.Ok}, actualSpan.Status)
}

func TestConverseRecorder_RecordResponseChunks_lastUsageWins(t *testing.T) {
	recorder := NewConverseRecorder(&openinference.TraceConfig{})
	actualSpan := testotel.RecordWithSpan(t, func(span oteltrace.Span) bool {
		recorder.RecordResponseChunks(span, []*bedrockschema.ConverseStreamEvent{
			{EventType: "metadata", Usage: &bedrockschema.TokenUsage{InputTokens: 1, OutputTokens: 2, TotalTokens: 3}},
			{EventType: "metadata", Usage: converseUsage},
		})
		return false
	})

	openinference.RequireAttributesEqual(t, converseAttrs, actualSpan.Attributes)
}

func TestConverseRecorder_RecordResponseOnError(t *testing.T) {
	recorder := NewConverseRecorder(&openinference.TraceConfig{})
	actualSpan := testotel.RecordWithSpan(t, func(span oteltrace.Span) bool {
		recorder.RecordResponseOnError(span, 429, []byte(`{"message":"slow down"}`))
		return false
	})

	require.Equal(t, trace.Status{Code: codes.Error, Description: "Error code: 429 - {\"message\":\"slow down\"}"}, actualSpan.Status)
}

func TestConverseRecorder_RecordResponse_CacheTokens(t *testing.T) {
	recorder := NewConverseRecorder(&openinference.TraceConfig{})
	usage := &bedrockschema.TokenUsage{
		InputTokens: 10, OutputTokens: 20, TotalTokens: 37,
		CacheReadInputTokens: ptr.To(int64(5)), CacheWriteInputTokens: ptr.To(int64(2)),
	}
	actualSpan := testotel.RecordWithSpan(t, func(span oteltrace.Span) bool {
		recorder.RecordResponse(span, &bedrockschema.ConverseResponse{Usage: usage})
		return false
	})

	openinference.RequireAttributesEqual(t, []attribute.KeyValue{
		attribute.Int(openinference.LLMTokenCountPrompt, 17),
		attribute.Int(openinference.LLMTokenCountCompletion, 20),
		attribute.Int(openinference.LLMTokenCountTotal, 37),
		attribute.Int(openinference.LLMTokenCountPromptCacheHit, 5),
		attribute.Int(openinference.LLMTokenCountPromptCacheWrite, 2),
	}, actualSpan.Attributes)
}
