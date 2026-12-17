// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extproc

import (
	"log/slog"
	"testing"

	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/apischema/openai"
	"github.com/envoyproxy/ai-gateway/internal/endpointspec"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/tracing/tracingapi"
)

func TestUnsupportedOutputContractReturns400InStrictMode(t *testing.T) {
	setFieldCoverage(t, internalapi.FieldCoverageStrict)
	body := []byte(`{"model":"chat-model","messages":[{"role":"user","content":"hello"}],"response_format":{"type":"json_schema","json_schema":{"name":"result","schema":{"type":"object"}}}}`)
	router := &chatCompletionProcessorRouterFilter{
		eh:             endpointspec.ChatCompletionsEndpointSpec{},
		config:         &filterapi.RuntimeConfig{},
		requestHeaders: map[string]string{":path": "/v1/chat/completions"},
		logger:         slog.Default(),
		tracer:         tracingapi.NoopTracer[openai.ChatCompletionRequest, openai.ChatCompletionResponse, openai.ChatCompletionResponseChunk]{},
	}
	parsed, err := router.ProcessRequestBody(t.Context(), &extprocv3.HttpBody{Body: body})
	require.NoError(t, err)
	require.IsType(t, &extprocv3.ProcessingResponse_RequestBody{}, parsed.Response)

	upstream := &chatCompletionProcessorUpstreamFilter{requestHeaders: router.requestHeaders, metrics: &mockMetrics{}, logger: slog.Default()}
	err = upstream.SetBackend(t.Context(), &filterapi.RuntimeBackend{Backend: &filterapi.Backend{
		Name: "test-backend", Schema: filterapi.VersionedAPISchema{Name: filterapi.APISchemaAWSBedrock},
	}}, "test-route", router)
	require.NoError(t, err)

	response, err := upstream.ProcessRequestHeaders(t.Context(), nil)
	require.NoError(t, err)
	immediate := response.GetImmediateResponse()
	require.NotNil(t, immediate)
	require.Equal(t, typev3.StatusCode(400), immediate.Status.Code)
	require.Contains(t, string(immediate.Body), `"type":"unsupported_field"`)
	require.Contains(t, string(immediate.Body), "response_format")
	require.Contains(t, string(immediate.Body), "AWSBedrock")
}
