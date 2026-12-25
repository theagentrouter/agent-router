// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package awsbedrock

import (
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	bedrockschema "github.com/envoyproxy/ai-gateway/internal/apischema/awsbedrock"
	"github.com/envoyproxy/ai-gateway/internal/tracing/openinference"
	"github.com/envoyproxy/ai-gateway/internal/tracing/tracingapi"
)

// InvokeModelRecorder implements recorders for OpenInference Bedrock InvokeModel spans.
//
// The raw request body is recorded as the input value, or a redacted placeholder when inputs are hidden.
type InvokeModelRecorder struct {
	traceConfig *openinference.TraceConfig
}

// NewInvokeModelRecorder creates a tracingapi.InvokeModelRecorder with the given
// config, falling back to the OpenInference environment configuration.
func NewInvokeModelRecorder(config *openinference.TraceConfig) tracingapi.InvokeModelRecorder {
	if config == nil {
		config = openinference.NewTraceConfigFromEnv()
	}
	return &InvokeModelRecorder{traceConfig: config}
}

// StartParams implements the same method as defined in tracingapi.InvokeModelRecorder.
func (r *InvokeModelRecorder) StartParams(*bedrockschema.InvokeModelRequest, []byte) (spanName string, opts []trace.SpanStartOption) {
	return "InvokeModel", startOpts
}

// RecordRequest implements the same method as defined in tracingapi.InvokeModelRecorder.
func (r *InvokeModelRecorder) RecordRequest(span trace.Span, req *bedrockschema.InvokeModelRequest, body []byte) {
	recordRequest(span, r.traceConfig, req.ModelID, body)
}

// RecordResponse implements the same method as defined in tracingapi.InvokeModelRecorder.
func (r *InvokeModelRecorder) RecordResponse(span trace.Span, resp *bedrockschema.InvokeModelResponse) {
	recordUsage(span, resp.Usage)
	span.SetStatus(codes.Ok, "")
}

// RecordResponseChunks implements the same method as defined in tracingapi.InvokeModelRecorder.
func (r *InvokeModelRecorder) RecordResponseChunks(span trace.Span, chunks []*bedrockschema.InvokeModelStreamChunk) {
	for i := len(chunks) - 1; i >= 0; i-- {
		if chunks[i] != nil && chunks[i].Usage != nil {
			recordUsage(span, chunks[i].Usage)
			break
		}
	}
	span.SetStatus(codes.Ok, "")
}

// RecordResponseOnError implements the same method as defined in tracingapi.InvokeModelRecorder.
func (r *InvokeModelRecorder) RecordResponseOnError(span trace.Span, statusCode int, body []byte) {
	openinference.RecordResponseError(span, statusCode, string(body))
}
