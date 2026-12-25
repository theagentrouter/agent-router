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
	"github.com/tidwall/gjson"

	"github.com/envoyproxy/ai-gateway/internal/endpointspec"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/tracing/tracingapi"
)

//nolint:testifylint // Formatting and the original request bytes must be preserved.
func TestNormalizeBedrockThinking(t *testing.T) {
	const input = `{ "model": "alias", "thinking": { "type": "adaptive" }, "stream": false }`
	const want = `{ "model": "alias", "thinking": {"type":"enabled"}, "stream": false }`
	body := []byte(input)
	require.Equal(t, []byte(want), normalizeBedrockThinking(body, "/openai/v1/chat/completions?x=1"))
	require.Equal(t, []byte(input), body)
	require.Nil(t, normalizeBedrockThinking(body, "/openai/v1/responses"))
}

func TestBedrockThinkingOnChatCompletions(t *testing.T) {
	const (
		adaptive   = `{"type":"adaptive","display":"summarized"}`
		enabled    = `{"type":"enabled"}`
		withBudget = `{"type":"enabled","budget_tokens":4096}`
		disabled   = `{"type":"disabled"}`
		runtime    = "bedrock-runtime.us-east-1.amazonaws.com"
		mantle     = "bedrock-mantle.us-east-1.api.aws"
	)
	chat := NewFactory(&mockMetricsFactory{}, tracingapi.NoopChatCompletionTracer{}, endpointspec.ChatCompletionsEndpointSpec{})
	messages := NewFactory(&mockMetricsFactory{}, tracingapi.NoopMessageTracer{}, endpointspec.MessagesEndpointSpec{})
	for _, tc := range []struct {
		name, path, host       string
		schema                 filterapi.APISchemaName
		factory                ProcessorFactory
		thinking, wantThinking string
		wantReplace            bool
	}{
		{"AWSOpenAI Messages", "/v1/messages", "", filterapi.APISchemaAWSOpenAI, messages, adaptive, enabled, true},
		{"AWSOpenAI Chat Completions", "/v1/chat/completions", "", filterapi.APISchemaAWSOpenAI, chat, adaptive, enabled, true},
		{"Runtime host with OpenAI schema", "/v1/messages", runtime, filterapi.APISchemaOpenAI, messages, adaptive, enabled, true},
		{"Mantle host with OpenAI schema", "/v1/messages", mantle, filterapi.APISchemaOpenAI, messages, adaptive, enabled, true},
		{"Bedrock host without replacement", "/v1/chat/completions", runtime, filterapi.APISchemaOpenAI, chat, adaptive, "", false},
		{"generic OpenAI", "/v1/messages", "example.org", filterapi.APISchemaOpenAI, messages, adaptive, "", true},
		{"explicit budget", "/v1/messages", "", filterapi.APISchemaAWSOpenAI, messages, withBudget, withBudget, true},
		{"disabled", "/v1/messages", "", filterapi.APISchemaAWSOpenAI, messages, disabled, disabled, true},
		{"unset", "/v1/messages", "", filterapi.APISchemaAWSOpenAI, messages, "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"model":"alias","max_tokens":8192,"messages":[{"role":"user","content":"Hello"}]`
			if tc.thinking != "" {
				body += `,"thinking":` + tc.thinking
			}
			cfg := &filterapi.RuntimeConfig{}
			headers := map[string]string{":path": tc.path, ":method": "POST", "content-type": "application/json"}
			router, err := tc.factory(cfg, headers, slog.Default(), false, false)
			require.NoError(t, err)
			resp, err := router.ProcessRequestBody(t.Context(), &extprocv3.HttpBody{Body: []byte(body + "}"), EndOfStream: true})
			require.NoError(t, err)
			require.Nil(t, resp.GetImmediateResponse())

			headers = map[string]string{":path": tc.path, ":method": "POST", internalapi.UpstreamHostHeader: tc.host}
			upstream, err := tc.factory(cfg, headers, slog.Default(), true, false)
			require.NoError(t, err)
			backend := &filterapi.RuntimeBackend{Backend: &filterapi.Backend{
				Name:   "upstream",
				Schema: filterapi.VersionedAPISchema{Name: tc.schema, Prefix: "/openai/v1"},
			}}
			require.NoError(t, upstream.SetBackend(t.Context(), backend, "route", router))
			resp, err = upstream.ProcessRequestHeaders(t.Context(), nil)
			require.NoError(t, err)
			result := resp.GetRequestHeaders().GetResponse()
			require.NotNil(t, result)
			require.Equal(t, "/openai/v1/chat/completions", headers[":path"])
			if !tc.wantReplace {
				require.Equal(t, extprocv3.CommonResponse_CONTINUE, result.Status)
				require.Nil(t, result.BodyMutation)
				return
			}
			require.Equal(t, extprocv3.CommonResponse_CONTINUE_AND_REPLACE, result.Status)
			out := result.GetBodyMutation().GetBody()
			require.Equal(t, "alias", gjson.GetBytes(out, "model").String())
			thinking := gjson.GetBytes(out, "thinking")
			if tc.wantThinking == "" {
				require.False(t, thinking.Exists())
			} else {
				require.JSONEq(t, tc.wantThinking, thinking.Raw)
			}
		})
	}
}

// TestThinkingMappingPerBackendAttempt checks that a translated Messages request keeps thinking
// for Bedrock and maps it to reasoning_effort for other OpenAI backends, decided again on every
// attempt when a retry switches between them.
func TestThinkingMappingPerBackendAttempt(t *testing.T) {
	const (
		bedrock = "bedrock-runtime.us-east-1.amazonaws.com"
		generic = "example.org"
		body    = `{"model":"alias","max_tokens":8192,"messages":[{"role":"user","content":"Hello"}],"thinking":{"type":"enabled","budget_tokens":4096}}`
	)
	messages := NewFactory(&mockMetricsFactory{}, tracingapi.NoopMessageTracer{}, endpointspec.MessagesEndpointSpec{})
	for _, hosts := range [][]string{{bedrock, generic, bedrock}, {generic, bedrock, generic}} {
		t.Run(hosts[0]+" first", func(t *testing.T) {
			cfg := &filterapi.RuntimeConfig{}
			headers := map[string]string{":path": "/v1/messages", ":method": "POST", "content-type": "application/json"}
			router, err := messages(cfg, headers, slog.Default(), false, false)
			require.NoError(t, err)
			resp, err := router.ProcessRequestBody(t.Context(), &extprocv3.HttpBody{Body: []byte(body), EndOfStream: true})
			require.NoError(t, err)
			require.Nil(t, resp.GetImmediateResponse())

			for i, host := range hosts {
				headers = map[string]string{":path": "/v1/messages", ":method": "POST", internalapi.UpstreamHostHeader: host}
				upstream, err := messages(cfg, headers, slog.Default(), true, false)
				require.NoError(t, err)
				backend := &filterapi.RuntimeBackend{Backend: &filterapi.Backend{
					Name:   "upstream",
					Schema: filterapi.VersionedAPISchema{Name: filterapi.APISchemaOpenAI, Prefix: "/openai/v1"},
				}}
				require.NoError(t, upstream.SetBackend(t.Context(), backend, "route", router))
				resp, err = upstream.ProcessRequestHeaders(t.Context(), nil)
				require.NoError(t, err)
				out := resp.GetRequestHeaders().GetResponse().GetBodyMutation().GetBody()
				require.NotNil(t, out, "attempt %d", i)
				if host == bedrock {
					require.JSONEq(t, `{"type":"enabled","budget_tokens":4096}`, gjson.GetBytes(out, "thinking").Raw, "attempt %d", i)
					require.False(t, gjson.GetBytes(out, "reasoning_effort").Exists(), "attempt %d", i)
				} else {
					require.False(t, gjson.GetBytes(out, "thinking").Exists(), "attempt %d", i)
					require.Equal(t, "medium", gjson.GetBytes(out, "reasoning_effort").String(), "attempt %d", i)
				}
			}
		})
	}
}
