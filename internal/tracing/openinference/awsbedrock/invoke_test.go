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
	invokeReq     = &bedrockschema.InvokeModelRequest{ModelID: "amazon.titan-text-express-v1"}
	invokeReqBody = []byte(`{"inputText":"hi"}`)
)

func TestInvokeModelRecorder_StartParams(t *testing.T) {
	spanName, opts := NewInvokeModelRecorder(nil).StartParams(invokeReq, invokeReqBody)
	actualSpan := testotel.RecordNewSpan(t, spanName, opts...)

	require.Equal(t, "InvokeModel", actualSpan.Name)
	require.Equal(t, oteltrace.SpanKindInternal, actualSpan.SpanKind)
}

func TestInvokeModelRecorder_RecordRequest(t *testing.T) {
	base := []attribute.KeyValue{
		attribute.String(openinference.SpanKind, openinference.SpanKindLLM),
		attribute.String(openinference.LLMSystem, openinference.LLMSystemAmazon),
		attribute.String(openinference.LLMModelName, "amazon.titan-text-express-v1"),
	}

	t.Run("basic request", func(t *testing.T) {
		recorder := NewInvokeModelRecorder(&openinference.TraceConfig{})
		actualSpan := testotel.RecordWithSpan(t, func(span oteltrace.Span) bool {
			recorder.RecordRequest(span, invokeReq, invokeReqBody)
			return false
		})
		openinference.RequireAttributesEqual(t, append(base,
			attribute.String(openinference.InputValue, string(invokeReqBody)),
			attribute.String(openinference.InputMimeType, openinference.MimeTypeJSON),
		), actualSpan.Attributes)
	})

	t.Run("hide inputs", func(t *testing.T) {
		recorder := NewInvokeModelRecorder(&openinference.TraceConfig{HideInputs: true})
		actualSpan := testotel.RecordWithSpan(t, func(span oteltrace.Span) bool {
			recorder.RecordRequest(span, invokeReq, invokeReqBody)
			return false
		})
		openinference.RequireAttributesEqual(t, append(base,
			attribute.String(openinference.InputValue, openinference.RedactedValue),
		), actualSpan.Attributes)
	})
}

func TestInvokeModelRecorder_RecordResponse(t *testing.T) {
	recorder := NewInvokeModelRecorder(&openinference.TraceConfig{})
	actualSpan := testotel.RecordWithSpan(t, func(span oteltrace.Span) bool {
		recorder.RecordResponse(span, &bedrockschema.InvokeModelResponse{Usage: converseUsage})
		return false
	})

	openinference.RequireAttributesEqual(t, converseAttrs, actualSpan.Attributes)
	require.Equal(t, trace.Status{Code: codes.Ok}, actualSpan.Status)
}

func TestInvokeModelRecorder_RecordResponse_NoUsage(t *testing.T) {
	recorder := NewInvokeModelRecorder(&openinference.TraceConfig{})
	actualSpan := testotel.RecordWithSpan(t, func(span oteltrace.Span) bool {
		recorder.RecordResponse(span, &bedrockschema.InvokeModelResponse{})
		return false
	})

	require.Empty(t, actualSpan.Attributes)
	require.Equal(t, trace.Status{Code: codes.Ok}, actualSpan.Status)
}

func TestInvokeModelRecorder_RecordResponse_CacheTokens(t *testing.T) {
	recorder := NewInvokeModelRecorder(&openinference.TraceConfig{})
	usage := &bedrockschema.TokenUsage{
		InputTokens: 10, OutputTokens: 20,
		CacheReadInputTokens: ptr.To(int64(5)), CacheWriteInputTokens: ptr.To(int64(2)),
	}
	actualSpan := testotel.RecordWithSpan(t, func(span oteltrace.Span) bool {
		recorder.RecordResponse(span, &bedrockschema.InvokeModelResponse{Usage: usage})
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

func TestInvokeModelRecorder_RecordResponseChunks(t *testing.T) {
	recorder := NewInvokeModelRecorder(&openinference.TraceConfig{})
	actualSpan := testotel.RecordWithSpan(t, func(span oteltrace.Span) bool {
		recorder.RecordResponseChunks(span, []*bedrockschema.InvokeModelStreamChunk{
			{Usage: &bedrockschema.TokenUsage{InputTokens: 1, OutputTokens: 2}},
			{Usage: converseUsage},
			nil,
			{},
		})
		return false
	})

	openinference.RequireAttributesEqual(t, converseAttrs, actualSpan.Attributes)
	require.Equal(t, trace.Status{Code: codes.Ok}, actualSpan.Status)
}

func TestInvokeModelRecorder_RecordResponseOnError(t *testing.T) {
	recorder := NewInvokeModelRecorder(&openinference.TraceConfig{})
	actualSpan := testotel.RecordWithSpan(t, func(span oteltrace.Span) bool {
		recorder.RecordResponseOnError(span, 429, []byte(`{"message":"slow down"}`))
		return false
	})

	require.Equal(t, trace.Status{Code: codes.Error, Description: "Error code: 429 - {\"message\":\"slow down\"}"}, actualSpan.Status)
}
