// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extproc

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/envoyproxy/ai-gateway/internal/endpointspec"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/tracing/tracingapi"
)

func TestNormalizeBedrockToolSchemas(t *testing.T) {
	body := []byte(`{
  "input": { "maxLength": 14000000 },
  "text": {"format":{"schema":{"maxLength":14000000}}},
  "tools": [
    {"type":"function","name":"upload","parameters":{
      "type":"object",
      "properties":{
	        "path":{"description":"a <b> & c","type":"string"},
	        "content.with*dot":{"anyOf":[{"type":"string","maxLength":14000000},{"type":"null"}]},
        "maxLength":{"type":"string","maxLength":1000000},
        "refs":{"type":"array","prefixItems":[{"maxLength":1000001},{"maxLength":999999}]}
      },
      "$defs":{"upload":{"maxLength":5592408}},
      "additionalProperties":false,
      "default":{"maxLength":14000000,"id":9007199254740993},
      "examples":[{"maxLength":14000000}]
    }},
	    {"type":"function","name":"strict_upload","strict":true,"parameters":{"max\u004cength":5e6}},
    {"type":"custom","parameters":{"maxLength":5592408}}
  ]
}`)
	normalized := normalizeBedrockToolSchemas(body, "/openai/v1/responses")
	want := strings.NewReplacer(
		`"type":"string","maxLength":14000000`, `"type":"string","maxLength":1000000`,
		`{"maxLength":1000001}`, `{"maxLength":1000000}`,
		`"upload":{"maxLength":5592408}`, `"upload":{"maxLength":1000000}`,
		`"max\u004cength":5e6`, `"max\u004cength":1000000`,
	).Replace(string(body))
	require.Equal(t, want, string(normalized))
	require.Nil(t, normalizeBedrockToolSchemas(normalized, "/openai/v1/responses"))
}

func TestNormalizeBedrockToolSchemasSkipsUnsupportedRequests(t *testing.T) {
	const function = `{"type":"function","parameters":{"maxLength":1000001}}`
	require.Nil(t, normalizeBedrockToolSchemas([]byte(`{"tools":[`+function+`]}`), "/openai/v1/embeddings"))
	require.Nil(t, normalizeBedrockToolSchemas([]byte(`{"input":"Hi"}`), "/openai/v1/responses"))
	require.Nil(t, normalizeBedrockToolSchemas([]byte(`{"tools":`+function+`}`), "/openai/v1/responses"))
}

func TestNormalizeEscapedBedrockBound(t *testing.T) {
	body := []byte(`{"tools":[{"type":"function","parameters":{"max\u004cength":1e9}}]}`)
	want := `{"tools":[{"type":"function","parameters":{"max\u004cength":1000000}}]}`
	require.Equal(t, want, string(normalizeBedrockToolSchemas(body, "/v1/responses")))
}

type recordingBedrockAuth struct {
	body []byte
}

func (a *recordingBedrockAuth) Do(_ context.Context, _ map[string]string, body []byte) ([]internalapi.Header, error) {
	a.body = body
	return nil, nil
}

func TestBedrockToolSchemasBeforeBackendAuth(t *testing.T) {
	const parameters = `{"type":"object","properties":{"text":{"type":"string","maxLength":1000001}}}`
	const chat = `{"model":"example","service_tier":"priority","messages":[{"role":"user","content":"Hi"}],"tools":[{"type":"function","function":{"name":"echo","parameters":` + parameters + `}}]}`
	const messages = `{"model":"example","max_tokens":100,"messages":[{"role":"user","content":"Hi"}],"tools":[{"name":"echo","input_schema":` + parameters + `}]}`
	const responses = `{"model":"example","input":"Hi","tools":[{"type":"function","name":"echo","strict":false,"parameters":` + parameters + `}]}`
	chatFactory := NewFactory(&mockMetricsFactory{}, tracingapi.NoopChatCompletionTracer{}, endpointspec.ChatCompletionsEndpointSpec{})
	for _, tc := range []struct {
		name, host, path, body, toolPath string
		factory                          ProcessorFactory
		schema                           filterapi.APISchemaName
		wantUnchangedBound               bool
		passthrough                      bool
	}{
		{name: "Runtime Chat Completions", host: "bedrock-runtime.us-east-1.amazonaws.com", path: "/v1/chat/completions", body: chat, toolPath: "tools.0.function.parameters", factory: chatFactory},
		{name: "Runtime explicit schema without host metadata", path: "/v1/chat/completions", body: chat, toolPath: "tools.0.function.parameters", factory: chatFactory, schema: filterapi.APISchemaAWSOpenAI},
		{name: "Runtime body already passes through", host: "bedrock-runtime.us-east-1.amazonaws.com", path: "/v1/chat/completions", body: chat, factory: chatFactory, passthrough: true},
		{name: "Runtime FIPS Chat Completions", host: "bedrock-runtime-fips.us-east-1.amazonaws.com", path: "/v1/chat/completions", body: chat, toolPath: "tools.0.function.parameters", factory: chatFactory},
		{name: "Runtime translated Messages", host: "bedrock-runtime.us-east-1.amazonaws.com", path: "/v1/messages", body: messages, toolPath: "tools.0.function.parameters", factory: NewFactory(&mockMetricsFactory{}, tracingapi.NoopMessageTracer{}, endpointspec.MessagesEndpointSpec{})},
		{name: "Mantle Responses", host: "bedrock-mantle.us-east-1.api.aws", path: "/v1/responses", body: responses, toolPath: "tools.0.parameters", factory: NewFactory(&mockMetricsFactory{}, tracingapi.NoopResponsesTracer{}, endpointspec.ResponsesEndpointSpec{})},
		{name: "Mantle PrivateLink Chat Completions", host: "vpce-123-abc.bedrock-mantle.us-east-1.vpce.amazonaws.com", path: "/v1/chat/completions", body: chat, toolPath: "tools.0.function.parameters", factory: chatFactory},
		{name: "unrelated OpenAI backend", host: "bedrock-mantle.us-east-1.api.aws.example.com", path: "/v1/chat/completions", body: chat, toolPath: "tools.0.function.parameters", factory: chatFactory, wantUnchangedBound: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &filterapi.RuntimeConfig{}
			headers := map[string]string{":path": tc.path, ":method": "POST", "content-type": "application/json"}
			router, err := tc.factory(cfg, headers, slog.Default(), false, false)
			require.NoError(t, err)
			resp, err := router.ProcessRequestBody(t.Context(), &extprocv3.HttpBody{Body: []byte(tc.body), EndOfStream: true})
			require.NoError(t, err)
			require.Nil(t, resp.GetImmediateResponse())

			upstreamHeaders := map[string]string{":path": tc.path, ":method": "POST", internalapi.UpstreamHostHeader: tc.host}
			upstream, err := tc.factory(cfg, upstreamHeaders, slog.Default(), true, false)
			require.NoError(t, err)
			auth := &recordingBedrockAuth{}
			schema := tc.schema
			if schema == "" {
				schema = filterapi.APISchemaOpenAI
			}
			backend := &filterapi.RuntimeBackend{Handler: auth, Backend: &filterapi.Backend{
				Name:   "upstream",
				Schema: filterapi.VersionedAPISchema{Name: schema, Prefix: "/openai/v1"},
			}}
			if !tc.passthrough {
				backend.Backend.ModelNameOverride = "upstream-model"
				backend.Backend.BodyMutation = &filterapi.HTTPBodyMutation{Remove: []string{"service_tier"}}
			}
			require.NoError(t, upstream.SetBackend(t.Context(), backend, "route", router))
			resp, err = upstream.ProcessRequestHeaders(t.Context(), nil)
			require.NoError(t, err)
			result := resp.GetRequestHeaders().GetResponse()
			require.NotNil(t, result)
			if tc.passthrough {
				require.Equal(t, extprocv3.CommonResponse_CONTINUE, result.Status)
				require.Nil(t, result.BodyMutation)
				require.Nil(t, auth.body)
				return
			}
			require.Equal(t, extprocv3.CommonResponse_CONTINUE_AND_REPLACE, result.Status)
			out := result.GetBodyMutation().GetBody()
			require.Equal(t, out, auth.body)
			require.Equal(t, "upstream-model", gjson.GetBytes(out, "model").String())
			require.False(t, gjson.GetBytes(out, "service_tier").Exists())
			require.Equal(t, "string", gjson.GetBytes(out, tc.toolPath+".properties.text.type").String())
			wantBound := int64(bedrockToolSchemaMaxLength)
			if tc.wantUnchangedBound {
				wantBound++
			}
			require.Equal(t, wantBound, gjson.GetBytes(out, tc.toolPath+".properties.text.maxLength").Int())
		})
	}
}
