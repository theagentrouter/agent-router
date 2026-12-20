// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extproc

import (
	"log/slog"
	"testing"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/stretchr/testify/require"

	anthropicschema "github.com/envoyproxy/ai-gateway/internal/apischema/anthropic"
	openaischema "github.com/envoyproxy/ai-gateway/internal/apischema/openai"
	"github.com/envoyproxy/ai-gateway/internal/endpointspec"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/tracing/tracingapi"
)

func newMessagesCoverageProcessor(t *testing.T, schema filterapi.APISchemaName, body []byte) *messagesProcessorUpstreamFilter {
	t.Helper()
	router := &messagesProcessorRouterFilter{
		eh:             endpointspec.MessagesEndpointSpec{},
		config:         &filterapi.RuntimeConfig{},
		requestHeaders: map[string]string{":path": "/v1/messages"},
		logger:         slog.Default(),
		tracer:         tracingapi.NoopTracer[anthropicschema.MessagesRequest, anthropicschema.MessagesResponse, anthropicschema.MessagesStreamChunk]{},
	}
	parsed, err := router.ProcessRequestBody(t.Context(), &extprocv3.HttpBody{Body: body})
	require.NoError(t, err)
	require.IsType(t, &extprocv3.ProcessingResponse_RequestBody{}, parsed.Response)

	upstream := &messagesProcessorUpstreamFilter{requestHeaders: router.requestHeaders, metrics: &mockMetrics{}, logger: slog.Default()}
	err = upstream.SetBackend(t.Context(), &filterapi.RuntimeBackend{Backend: &filterapi.Backend{
		Name: "test-backend", Schema: filterapi.VersionedAPISchema{Name: schema, Version: "2023-06-01"},
	}}, "test-route", router)
	require.NoError(t, err)
	return upstream
}

func newEmbeddingsCoverageProcessor(t *testing.T, schema filterapi.APISchemaName, body []byte) *upstreamProcessor[openaischema.EmbeddingRequest, openaischema.EmbeddingResponse, struct{}, endpointspec.EmbeddingsEndpointSpec] {
	t.Helper()
	router := &routerProcessor[openaischema.EmbeddingRequest, openaischema.EmbeddingResponse, struct{}, endpointspec.EmbeddingsEndpointSpec]{
		eh:             endpointspec.EmbeddingsEndpointSpec{},
		config:         &filterapi.RuntimeConfig{},
		requestHeaders: map[string]string{":path": "/v1/embeddings"},
		logger:         slog.Default(),
		tracer:         tracingapi.NoopTracer[openaischema.EmbeddingRequest, openaischema.EmbeddingResponse, struct{}]{},
	}
	parsed, err := router.ProcessRequestBody(t.Context(), &extprocv3.HttpBody{Body: body})
	require.NoError(t, err)
	require.IsType(t, &extprocv3.ProcessingResponse_RequestBody{}, parsed.Response)

	upstream := &upstreamProcessor[openaischema.EmbeddingRequest, openaischema.EmbeddingResponse, struct{}, endpointspec.EmbeddingsEndpointSpec]{
		requestHeaders: router.requestHeaders,
		metrics:        &mockMetrics{},
		logger:         slog.Default(),
	}
	err = upstream.SetBackend(t.Context(), &filterapi.RuntimeBackend{Backend: &filterapi.Backend{
		Name: "test-backend", Schema: filterapi.VersionedAPISchema{Name: schema},
	}}, "test-route", router)
	require.NoError(t, err)
	return upstream
}

func setFieldCoverage(t *testing.T, mode string) {
	t.Helper()
	previous := FieldCoverage
	FieldCoverage = mode
	t.Cleanup(func() { FieldCoverage = previous })
}

func ignoredFieldsHeaderValue(t *testing.T, upstream *messagesProcessorUpstreamFilter) string {
	t.Helper()
	response, err := upstream.ProcessResponseHeaders(t.Context(), &corev3.HeaderMap{Headers: []*corev3.HeaderValue{{Key: ":status", RawValue: []byte("200")}}})
	require.NoError(t, err)
	var ignored string
	for _, header := range response.GetResponseHeaders().GetResponse().GetHeaderMutation().GetSetHeaders() {
		if header.Header.Key == IgnoredFieldsHeader {
			ignored = string(header.Header.RawValue)
		}
	}
	return ignored
}

func TestFieldCoverageOffChangesNothing(t *testing.T) {
	setFieldCoverage(t, internalapi.FieldCoverageOff)
	body := []byte(`{"model":"claude","max_tokens":10,"messages":[{"role":"user","content":"hello"}],"tools":[{"name":"f","input_schema":{"type":"object"}}],"tool_choice":{"type":"none"},"metadata":{"user_id":"user"}}`)
	upstream := newMessagesCoverageProcessor(t, filterapi.APISchemaAWSBedrock, body)
	resp, err := upstream.ProcessRequestHeaders(t.Context(), nil)
	require.NoError(t, err)
	require.Nil(t, resp.GetImmediateResponse())
	require.NotNil(t, resp.GetRequestHeaders())
	_, recorded := resp.GetDynamicMetadata().Fields[internalapi.AIGatewayFilterMetadataNamespace].GetStructValue().GetFields()[IgnoredFieldsMetadataKey]
	require.False(t, recorded)
	require.Empty(t, ignoredFieldsHeaderValue(t, upstream))
}

func TestDropFreeAssessmentClearsIgnoredFieldsMetadata(t *testing.T) {
	setFieldCoverage(t, internalapi.FieldCoverageReport)
	body := []byte(`{"model":"claude","max_tokens":10,"messages":[{"role":"user","content":"hello"}],"metadata":{"user_id":"user"}}`)
	upstream := newMessagesCoverageProcessor(t, filterapi.APISchemaAnthropic, body)
	resp, err := upstream.ProcessRequestHeaders(t.Context(), nil)
	require.NoError(t, err)
	value, recorded := resp.GetDynamicMetadata().Fields[internalapi.AIGatewayFilterMetadataNamespace].GetStructValue().GetFields()[IgnoredFieldsMetadataKey]
	require.True(t, recorded)
	require.Empty(t, value.GetStringValue())
	require.Empty(t, ignoredFieldsHeaderValue(t, upstream))
}

func TestUnsupportedFieldReturns400WithBackendAndPath(t *testing.T) {
	setFieldCoverage(t, internalapi.FieldCoverageStrict)
	body := []byte(`{"model":"claude","max_tokens":10,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"text","data":"hidden"}}]}],"thinking":{"type":"adaptive","display":"omitted"}}`)
	upstream := newMessagesCoverageProcessor(t, filterapi.APISchemaAWSBedrock, body)
	coverage, ok := (endpointspec.MessagesEndpointSpec{}).FieldCoverage(upstream.coverageSchema)
	require.True(t, ok)
	assessment, err := endpointspec.AssessFieldCoverage(body, coverage, "", true)
	require.NoError(t, err)
	require.Equal(t, []string{"messages[].content[].document.source"}, assessment.Rejected)
	require.Empty(t, assessment.Ignored)

	resp, err := upstream.ProcessRequestHeaders(t.Context(), nil)
	require.NoError(t, err)
	immediate := resp.GetImmediateResponse()
	require.NotNil(t, immediate)
	require.Equal(t, typev3.StatusCode(400), immediate.Status.Code)
	require.Contains(t, string(immediate.Body), `"type":"unsupported_field"`)
	require.Contains(t, string(immediate.Body), "messages[].content[].document")
	require.Contains(t, string(immediate.Body), "AWSBedrock")
}

func TestRemoteImageURLToBedrockReturnsUnsupportedFieldInReportAndStrictMode(t *testing.T) {
	body := []byte(`{"model":"claude","max_tokens":10,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"url","url":"https://example.com/cat.png"}}]}]}`)
	for _, mode := range []string{internalapi.FieldCoverageReport, internalapi.FieldCoverageStrict} {
		setFieldCoverage(t, mode)
		upstream := newMessagesCoverageProcessor(t, filterapi.APISchemaAWSBedrock, body)

		resp, err := upstream.ProcessRequestHeaders(t.Context(), nil)
		require.NoError(t, err)
		immediate := resp.GetImmediateResponse()
		require.NotNil(t, immediate, "mode=%s", mode)
		require.Equal(t, typev3.StatusCode(400), immediate.Status.Code)
		require.Contains(t, string(immediate.Body), `"type":"unsupported_field"`)
		require.Contains(t, string(immediate.Body), "messages[].content[].image.source.url")
		require.Contains(t, string(immediate.Body), "AWSBedrock")
	}
}

func TestStrictFieldCoverageGatesFieldsTheTranslatorDrops(t *testing.T) {
	body := []byte(`{"model":"claude","max_tokens":10,"messages":[{"role":"user","content":"hello"}],"tools":[{"name":"f","input_schema":{"type":"object"}}],"tool_choice":{"type":"none"}}`)

	t.Run("report", func(t *testing.T) {
		setFieldCoverage(t, internalapi.FieldCoverageReport)
		upstream := newMessagesCoverageProcessor(t, filterapi.APISchemaAWSBedrock, body)
		resp, err := upstream.ProcessRequestHeaders(t.Context(), nil)
		require.NoError(t, err)
		require.Nil(t, resp.GetImmediateResponse())
		require.NotNil(t, resp.GetRequestHeaders())
		recorded := resp.GetDynamicMetadata().Fields[internalapi.AIGatewayFilterMetadataNamespace].GetStructValue().Fields[IgnoredFieldsMetadataKey].GetStringValue()
		require.Equal(t, "tool_choice.none", recorded)
	})
	t.Run("strict", func(t *testing.T) {
		setFieldCoverage(t, internalapi.FieldCoverageStrict)
		upstream := newMessagesCoverageProcessor(t, filterapi.APISchemaAWSBedrock, body)
		resp, err := upstream.ProcessRequestHeaders(t.Context(), nil)
		require.NoError(t, err)
		immediate := resp.GetImmediateResponse()
		require.NotNil(t, immediate)
		require.Equal(t, typev3.StatusCode(400), immediate.Status.Code)
		require.Contains(t, string(immediate.Body), `"type":"unsupported_field"`)
		require.Contains(t, string(immediate.Body), "tool_choice.none")
	})
}

func TestIgnoredFieldsAreAddedToResponseHeaders(t *testing.T) {
	setFieldCoverage(t, internalapi.FieldCoverageReport)
	body := []byte(`{"model":"claude","max_tokens":10,"messages":[{"role":"user","content":"hello"}],"thinking":{"type":"adaptive","display":"omitted"},"metadata":{"user_id":"user"},"context_management":{"edits":[{"type":"clear_thinking_20251015","keep":"all"}]}}`)
	upstream := newMessagesCoverageProcessor(t, filterapi.APISchemaOpenAI, body)
	resp, err := upstream.ProcessRequestHeaders(t.Context(), nil)
	require.NoError(t, err)
	require.NotNil(t, resp.GetRequestHeaders())
	recorded := resp.GetDynamicMetadata().Fields[internalapi.AIGatewayFilterMetadataNamespace].GetStructValue().Fields[IgnoredFieldsMetadataKey].GetStringValue()
	require.Equal(t, "context_management.edits[], metadata.user_id, thinking.adaptive.display", recorded)
	require.Equal(t, "context_management.edits[], metadata.user_id, thinking.adaptive.display", ignoredFieldsHeaderValue(t, upstream))
}

func TestEmbeddingsFieldCoverageIsReportedAndEnforced(t *testing.T) {
	body := []byte(`{"model":"text-embedding-3-small","input":"hello","encoding_format":"base64"}`)
	setFieldCoverage(t, internalapi.FieldCoverageReport)
	report := newEmbeddingsCoverageProcessor(t, filterapi.APISchemaAWSBedrock, body)
	coverage, found := (endpointspec.EmbeddingsEndpointSpec{}).FieldCoverage(report.coverageSchema)
	require.True(t, found)
	assessment, err := endpointspec.AssessFieldCoverage(body, coverage, "", false)
	require.NoError(t, err)
	require.Equal(t, []string{"encoding_format"}, assessment.Ignored)

	response, err := report.ProcessRequestHeaders(t.Context(), nil)
	require.NoError(t, err)
	require.NotNil(t, response.GetRequestHeaders())
	require.NotNil(t, response.GetDynamicMetadata())
	require.Equal(t, "encoding_format", response.GetDynamicMetadata().Fields[internalapi.AIGatewayFilterMetadataNamespace].
		GetStructValue().Fields[IgnoredFieldsMetadataKey].GetStringValue())

	headerResponse, err := report.ProcessResponseHeaders(t.Context(), &corev3.HeaderMap{Headers: []*corev3.HeaderValue{{Key: ":status", RawValue: []byte("200")}}})
	require.NoError(t, err)
	var ignored string
	for _, header := range headerResponse.GetResponseHeaders().GetResponse().GetHeaderMutation().GetSetHeaders() {
		if header.Header.Key == IgnoredFieldsHeader {
			ignored = string(header.Header.RawValue)
		}
	}
	require.Equal(t, "encoding_format", ignored)

	setFieldCoverage(t, internalapi.FieldCoverageStrict)
	strict := newEmbeddingsCoverageProcessor(t, filterapi.APISchemaAWSBedrock, body)
	strictResponse, err := strict.ProcessRequestHeaders(t.Context(), nil)
	require.NoError(t, err)
	require.Equal(t, typev3.StatusCode(400), strictResponse.GetImmediateResponse().Status.Code)
	require.Contains(t, string(strictResponse.GetImmediateResponse().Body), "encoding_format")
}

func TestMappedCacheControlReachesBedrockWithoutIgnoredHeader(t *testing.T) {
	setFieldCoverage(t, internalapi.FieldCoverageReport)
	body := []byte(`{"model":"claude","max_tokens":10,"messages":[{"role":"user","content":[{"type":"text","text":"hello","cache_control":{"type":"ephemeral"}}]}]}`)
	upstream := newMessagesCoverageProcessor(t, filterapi.APISchemaAWSBedrock, body)
	request, err := upstream.ProcessRequestHeaders(t.Context(), nil)
	require.NoError(t, err)
	require.NotNil(t, request.GetRequestHeaders())
	translated := string(request.GetRequestHeaders().GetResponse().GetBodyMutation().GetBody())
	require.Contains(t, translated, `"cachePoint":{"type":"default"}`)

	response, err := upstream.ProcessResponseHeaders(t.Context(), &corev3.HeaderMap{Headers: []*corev3.HeaderValue{{Key: ":status", RawValue: []byte("200")}}})
	require.NoError(t, err)
	for _, header := range response.GetResponseHeaders().GetResponse().GetHeaderMutation().GetSetHeaders() {
		require.NotEqual(t, IgnoredFieldsHeader, header.Header.Key)
	}
}

func TestClaudeCodeRequestShapesDoNotBecome400AcrossMessagesTranslators(t *testing.T) {
	setFieldCoverage(t, internalapi.FieldCoverageReport)
	toolBody := []byte(`{"model":"claude-opus-4-8","max_tokens":64000,"messages":[{"role":"user","content":"hello"}],"system":[{"type":"text","text":"system","cache_control":{"type":"ephemeral"}}],"tools":[{"name":"Bash","description":"local tool","input_schema":{"type":"object","properties":{}}}],"metadata":{"user_id":"redacted"},"thinking":{"type":"adaptive","display":"omitted"},"context_management":{"edits":[{"type":"clear_thinking_20251015","keep":"all"}]},"output_config":{"effort":"high"},"stream":true}`)
	jsonSchemaBody := []byte(`{"model":"claude-haiku-4-5-20251001","max_tokens":32000,"messages":[{"role":"user","content":"hello"}],"thinking":{"type":"disabled"},"output_config":{"format":{"type":"json_schema","schema":{"type":"object","properties":{"title":{"type":"string"}},"required":["title"],"additionalProperties":false}}},"stream":false}`)
	for _, schema := range []filterapi.APISchemaName{
		filterapi.APISchemaGCPAnthropic,
		filterapi.APISchemaAWSAnthropic,
		filterapi.APISchemaAnthropic,
		filterapi.APISchemaOpenAI,
		filterapi.APISchemaAWSBedrock,
	} {
		for bodyIndex, body := range [][]byte{toolBody, jsonSchemaBody} {
			upstream := newMessagesCoverageProcessor(t, schema, body)
			response, err := upstream.ProcessRequestHeaders(t.Context(), nil)
			require.NoError(t, err, "schema %s", schema)
			if immediate := response.GetImmediateResponse(); immediate != nil {
				require.NotEqual(t, typev3.StatusCode(400), immediate.Status.Code, "%s: %s", schema, immediate.Body)
				require.FailNow(t, "Claude Code-shaped request returned a local error", "%s: %s", schema, immediate.Body)
			}
			require.NotNil(t, response.GetRequestHeaders(), "schema %s", schema)
			ignored := ignoredFieldsHeaderValue(t, upstream)
			switch {
			case schema == filterapi.APISchemaAWSBedrock && bodyIndex == 0:
				require.Equal(t, "context_management.edits[], metadata.user_id, output_config.effort", ignored)
			case (schema == filterapi.APISchemaAWSBedrock || schema == filterapi.APISchemaOpenAI) && bodyIndex == 1:
				require.Equal(t, "output_config.format", ignored)
			case schema == filterapi.APISchemaOpenAI && bodyIndex == 0:
				require.Equal(t, "context_management.edits[], metadata.user_id, system[].cache_control, and 1 more", ignored)
			default:
				require.Empty(t, ignored, "%s body %d", schema, bodyIndex)
			}
		}
	}
}
