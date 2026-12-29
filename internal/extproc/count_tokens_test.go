// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extproc

import (
	"log/slog"
	"testing"

	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/endpointspec"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/llmcostcel"
)

// TestTokenCounting_notChargedAsUsage checks that the endpoints that only count tokens draw down no token
// budget: no inference runs, so neither the request costs nor the token usage metric may see the count.
func TestTokenCounting_notChargedAsUsage(t *testing.T) {
	const claude = `{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}]}`
	const gpt = `{"model":"gpt-5","input":"hi"}`

	t.Run("messages/count_tokens Anthropic", func(t *testing.T) {
		requireCountNotCharged(t, endpointspec.MessagesCountTokensEndpointSpec{}, filterapi.APISchemaAnthropic, claude, `{"input_tokens":100000}`)
	})
	t.Run("messages/count_tokens GCPAnthropic", func(t *testing.T) {
		requireCountNotCharged(t, endpointspec.MessagesCountTokensEndpointSpec{}, filterapi.APISchemaGCPAnthropic, claude, `{"input_tokens":100000}`)
	})
	t.Run("messages/count_tokens AWSAnthropic", func(t *testing.T) {
		requireCountNotCharged(t, endpointspec.MessagesCountTokensEndpointSpec{}, filterapi.APISchemaAWSAnthropic, claude, `{"inputTokens":100000}`)
	})
	t.Run("responses/input_tokens OpenAI", func(t *testing.T) {
		requireCountNotCharged(t, endpointspec.ResponsesInputTokensEndpointSpec{}, filterapi.APISchemaOpenAI, gpt, `{"object":"response.input_tokens","input_tokens":100000}`)
	})
	t.Run("responses/input_tokens AzureOpenAI", func(t *testing.T) {
		requireCountNotCharged(t, endpointspec.ResponsesInputTokensEndpointSpec{}, filterapi.APISchemaAzureOpenAI, gpt, `{"object":"response.input_tokens","input_tokens":100000}`)
	})
}

func requireCountNotCharged[ReqT, RespT, RespChunkT any, EndpointSpecT endpointspec.Spec[ReqT, RespT, RespChunkT]](
	t *testing.T, spec EndpointSpecT, schema filterapi.APISchemaName, requestBody, responseBody string,
) {
	_, req, stream, _, err := spec.ParseBody([]byte(requestBody), true)
	require.NoError(t, err)
	require.False(t, stream)
	tr, err := spec.GetTranslator(filterapi.VersionedAPISchema{Name: schema, Version: "v1"}, "")
	require.NoError(t, err)
	_, _, err = tr.RequestBody([]byte(requestBody), req, false)
	require.NoError(t, err)

	cel, err := llmcostcel.NewProgram("input_tokens * 3u")
	require.NoError(t, err)
	mm := &mockMetrics{}
	u := newUpstreamProcessor[ReqT, RespT, RespChunkT, EndpointSpecT](nil, mm, slog.New(slog.DiscardHandler))
	u.translator = tr
	u.responseHeaders = map[string]string{":status": "200"}
	u.parent = &routerProcessor[ReqT, RespT, RespChunkT, EndpointSpecT]{config: &filterapi.RuntimeConfig{
		RequestCosts: []filterapi.RuntimeRequestCost{
			{LLMRequestCost: &filterapi.LLMRequestCost{Type: filterapi.LLMRequestCostTypeInputToken, MetadataKey: "input"}},
			{LLMRequestCost: &filterapi.LLMRequestCost{Type: filterapi.LLMRequestCostTypeTotalToken, MetadataKey: "total"}},
			{LLMRequestCost: &filterapi.LLMRequestCost{Type: filterapi.LLMRequestCostTypeCEL, MetadataKey: "cel"}, CELProg: cel},
		},
	}}

	res, err := u.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: []byte(responseBody), EndOfStream: true})
	require.NoError(t, err)

	costs := res.DynamicMetadata.Fields[internalapi.AIGatewayFilterMetadataNamespace].GetStructValue().Fields
	for _, key := range []string{"input", "total", "cel"} {
		require.Contains(t, costs, key)
		require.Zero(t, costs[key].GetNumberValue(), "cost %q", key)
	}
	require.Zero(t, mm.inputTokenCount, "token usage metric")
	mm.RequireRequestSuccess(t)
}
