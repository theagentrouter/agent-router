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

// A tuned-model endpoint resource hides the served model, but the translator still applies the
// requested reasoning effort, so the coverage assessment must use the same feature model.
func TestVertexEndpointModelEffortGateUsesFeatureModel(t *testing.T) {
	body := []byte(`{"model":"endpoints/1234567890","messages":[{"role":"user","content":"hello"}],"reasoning_effort":"low"}`)

	newUpstream := func(t *testing.T) *chatCompletionProcessorUpstreamFilter {
		t.Helper()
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
			Name: "test-backend", Schema: filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPVertexAI},
		}}, "test-route", router)
		require.NoError(t, err)
		return upstream
	}

	t.Run("report mode does not warn about the applied effort", func(t *testing.T) {
		setFieldCoverage(t, internalapi.FieldCoverageReport)
		response, err := newUpstream(t).ProcessRequestHeaders(t.Context(), nil)
		require.NoError(t, err)
		require.Nil(t, response.GetImmediateResponse())
		require.NotNil(t, response.GetRequestHeaders())
		recorded := response.GetDynamicMetadata().Fields[internalapi.AIGatewayFilterMetadataNamespace].
			GetStructValue().GetFields()[IgnoredFieldsMetadataKey].GetStringValue()
		require.Empty(t, recorded, "reasoning_effort is applied for an endpoint resource, not dropped")
		translated := string(response.GetRequestHeaders().GetResponse().GetBodyMutation().GetBody())
		require.Contains(t, translated, "thinkingConfig")
	})

	t.Run("strict mode does not reject the applied effort", func(t *testing.T) {
		setFieldCoverage(t, internalapi.FieldCoverageStrict)
		response, err := newUpstream(t).ProcessRequestHeaders(t.Context(), nil)
		require.NoError(t, err)
		require.Nil(t, response.GetImmediateResponse())
		require.NotNil(t, response.GetRequestHeaders())
	})
}
