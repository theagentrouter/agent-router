// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extproc

import (
	"bytes"
	"encoding/base64"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"github.com/stretchr/testify/require"

	awsbedrockschema "github.com/envoyproxy/ai-gateway/internal/apischema/awsbedrock"
	"github.com/envoyproxy/ai-gateway/internal/backendauth"
	"github.com/envoyproxy/ai-gateway/internal/endpointspec"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/tracing/tracingapi"
)

type (
	converseRouterFilter    = routerProcessor[awsbedrockschema.ConverseRequest, awsbedrockschema.ConverseResponse, awsbedrockschema.ConverseStreamEvent, endpointspec.ConverseEndpointSpec]
	invokeModelRouterFilter = routerProcessor[awsbedrockschema.InvokeModelRequest, awsbedrockschema.InvokeModelResponse, awsbedrockschema.InvokeModelStreamChunk, endpointspec.InvokeModelEndpointSpec]
)

func newTestBedrockRuntimeFactory() ProcessorFactory {
	return NewBedrockRuntimeFactory("/aws-bedrock",
		&mockMetricsFactory{}, tracingapi.NoopConverseTracer{}, &mockMetricsFactory{}, tracingapi.NoopInvokeModelTracer{})
}

func TestNewBedrockRuntimeFactory(t *testing.T) {
	factory := newTestBedrockRuntimeFactory()
	newProc := func(method, path string) (Processor, error) {
		return factory(&filterapi.RuntimeConfig{}, map[string]string{":method": method, ":path": path}, slog.New(slog.DiscardHandler), false, false)
	}

	for _, tc := range []struct {
		path       string
		wantInvoke bool
	}{
		{"/aws-bedrock/model/m/converse", false},
		{"/aws-bedrock/model/m/converse-stream?x=1", false},
		{"/aws-bedrock/model/m/invoke", true},
		{"/aws-bedrock/model/m/invoke-with-response-stream", true},
	} {
		t.Run(tc.path, func(t *testing.T) {
			p, err := newProc(http.MethodPost, tc.path)
			require.NoError(t, err)
			if tc.wantInvoke {
				require.IsType(t, &invokeModelRouterFilter{}, p)
			} else {
				require.IsType(t, &converseRouterFilter{}, p)
			}
		})
	}
	for _, tc := range []struct{ name, method, path string }{
		{"wrong method", http.MethodGet, "/aws-bedrock/model/m/converse"},
		{"wrong method invoke", http.MethodGet, "/aws-bedrock/model/m/invoke"},
		{"other operation", http.MethodPost, "/aws-bedrock/model/m/async-invoke"},
		{"empty model", http.MethodPost, "/aws-bedrock/model//invoke"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := newProc(tc.method, tc.path)
			require.ErrorIs(t, err, errNoProcessor)
			require.Nil(t, p)
		})
	}
	t.Run("upstream without original path", func(t *testing.T) {
		p, err := factory(&filterapi.RuntimeConfig{}, map[string]string{":path": "/model/m/invoke"}, slog.New(slog.DiscardHandler), true, false)
		require.ErrorIs(t, err, errNoProcessor)
		require.Nil(t, p)
	})
}

func TestNewBedrockRuntimeFactory_routerProcessRequestBody(t *testing.T) {
	factory := newTestBedrockRuntimeFactory()
	for _, action := range []string{"converse-stream", "invoke"} {
		newRouter := func(t *testing.T) Processor {
			p, err := factory(&filterapi.RuntimeConfig{}, map[string]string{
				":method": http.MethodPost, ":path": "/aws-bedrock/model/m/" + action,
			}, slog.New(slog.DiscardHandler), false, false)
			require.NoError(t, err)
			return p
		}

		t.Run(action+" valid body", func(t *testing.T) {
			resp, err := newRouter(t).ProcessRequestBody(t.Context(), &extprocv3.HttpBody{
				Body: []byte(`{"messages":[{"role":"user","content":[{"text":"hi"}]}]}`),
			})
			require.NoError(t, err)
			common := resp.GetRequestBody().GetResponse()
			require.True(t, common.ClearRouteCache)
			var model string
			for _, h := range common.GetHeaderMutation().GetSetHeaders() {
				if h.GetHeader().GetKey() == internalapi.ModelNameHeaderKeyDefault {
					model = string(h.GetHeader().GetRawValue())
				}
			}
			require.Equal(t, "m", model)
		})

		t.Run(action+" invalid JSON", func(t *testing.T) {
			resp, err := newRouter(t).ProcessRequestBody(t.Context(), &extprocv3.HttpBody{Body: []byte(`{`)})
			require.NoError(t, err)
			require.EqualValues(t, 400, resp.GetImmediateResponse().GetStatus().GetCode())
		})
	}
}

func TestNewBedrockRuntimeFactory_upstreamPath(t *testing.T) {
	factory := newTestBedrockRuntimeFactory()
	for _, tc := range []struct {
		action     string
		schema     filterapi.APISchemaName
		wantStream bool
	}{
		{"converse", filterapi.APISchemaAWSBedrock, false},
		{"converse-stream", filterapi.APISchemaAWSBedrock, true},
		{"invoke", filterapi.APISchemaAWSBedrock, false},
		{"invoke", filterapi.APISchemaAWSAnthropic, false},
		{"invoke-with-response-stream", filterapi.APISchemaAWSOpenAI, true},
	} {
		t.Run(tc.action+" "+string(tc.schema), func(t *testing.T) {
			path := "/aws-bedrock/model/m/" + tc.action
			logger := slog.New(slog.DiscardHandler)
			cfg := &filterapi.RuntimeConfig{}

			router, err := factory(cfg, map[string]string{":method": http.MethodPost, ":path": path}, logger, false, false)
			require.NoError(t, err)
			_, err = router.ProcessRequestBody(t.Context(), &extprocv3.HttpBody{Body: []byte(`{}`)})
			require.NoError(t, err)
			switch r := router.(type) {
			case *converseRouterFilter:
				require.Equal(t, tc.wantStream, r.stream)
			case *invokeModelRouterFilter:
				require.Equal(t, tc.wantStream, r.stream)
			default:
				t.Fatalf("unexpected router type %T", router)
			}

			upstream, err := factory(cfg, map[string]string{":path": "/model/m/" + tc.action, originalPathHeader: path}, logger, true, false)
			require.NoError(t, err)
			require.NoError(t, upstream.SetBackend(t.Context(), &filterapi.RuntimeBackend{
				Backend: &filterapi.Backend{Name: "b", Schema: filterapi.VersionedAPISchema{Name: tc.schema}},
			}, "route", router))
			resp, err := upstream.ProcessRequestHeaders(t.Context(), nil)
			require.NoError(t, err)
			var gotPath string
			for _, h := range resp.GetRequestHeaders().GetResponse().GetHeaderMutation().GetSetHeaders() {
				if h.GetHeader().GetKey() == ":path" {
					gotPath = string(h.GetHeader().GetRawValue())
				}
			}
			require.Equal(t, "/model/m/"+tc.action, gotPath)
		})
	}
}

// Drives the router and upstream processors end to end, so that the response headers reaching the
// translator and the usage reaching the metrics are both covered.
func TestNewBedrockRuntimeFactory_invokeUsage(t *testing.T) {
	invocationMetrics := `{"type":"message_stop","amazon-bedrock-invocationMetrics":` +
		`{"inputTokenCount":8,"outputTokenCount":16,"cacheReadInputTokenCount":14002,"cacheWriteInputTokenCount":0}}`
	var stream bytes.Buffer
	for _, chunk := range []string{`{"type":"message_start"}`, invocationMetrics} {
		require.NoError(t, eventstream.NewEncoder().Encode(&stream, eventstream.Message{
			Headers: eventstream.Headers{
				{Name: ":event-type", Value: eventstream.StringValue("chunk")},
				{Name: ":message-type", Value: eventstream.StringValue("event")},
			},
			Payload: []byte(`{"bytes":"` + base64.StdEncoding.EncodeToString([]byte(chunk)) + `"}`),
		}))
	}

	for _, tc := range []struct {
		action   string
		headers  map[string]string
		response []byte
	}{
		{
			action: "invoke",
			headers: map[string]string{
				"content-type":                                 "application/json",
				"x-amzn-bedrock-input-token-count":             "8",
				"x-amzn-bedrock-output-token-count":            "16",
				"x-amzn-bedrock-cache-read-input-token-count":  "14002",
				"x-amzn-bedrock-cache-write-input-token-count": "0",
			},
			response: []byte(`{"type":"message","content":[{"type":"text","text":"hi"}]}`),
		},
		{
			action:   "invoke-with-response-stream",
			headers:  map[string]string{"content-type": "application/vnd.amazon.eventstream"},
			response: stream.Bytes(),
		},
	} {
		t.Run(tc.action, func(t *testing.T) {
			factory := newTestBedrockRuntimeFactory()
			path := "/aws-bedrock/model/m/" + tc.action
			logger := slog.New(slog.DiscardHandler)
			cfg := &filterapi.RuntimeConfig{}

			router, err := factory(cfg, map[string]string{":method": http.MethodPost, ":path": path}, logger, false, false)
			require.NoError(t, err)
			_, err = router.ProcessRequestBody(t.Context(), &extprocv3.HttpBody{Body: []byte(`{"anthropic_version":"bedrock-2023-05-31"}`)})
			require.NoError(t, err)

			upstream, err := factory(cfg, map[string]string{":path": "/model/m/" + tc.action, originalPathHeader: path}, logger, true, false)
			require.NoError(t, err)
			require.NoError(t, upstream.SetBackend(t.Context(), &filterapi.RuntimeBackend{
				Backend: &filterapi.Backend{Name: "b", Schema: filterapi.VersionedAPISchema{Name: filterapi.APISchemaAWSAnthropic}},
			}, "route", router))
			_, err = upstream.ProcessRequestHeaders(t.Context(), nil)
			require.NoError(t, err)

			respHeaders := &corev3.HeaderMap{Headers: []*corev3.HeaderValue{{Key: ":status", RawValue: []byte("200")}}}
			for k, v := range tc.headers {
				respHeaders.Headers = append(respHeaders.Headers, &corev3.HeaderValue{Key: k, RawValue: []byte(v)})
			}
			_, err = upstream.ProcessResponseHeaders(t.Context(), respHeaders)
			require.NoError(t, err)
			resp, err := upstream.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: tc.response, EndOfStream: true})
			require.NoError(t, err)
			require.Nil(t, resp.GetResponseBody().GetResponse().GetBodyMutation(), "the response must pass through untouched")

			m := upstream.(*upstreamProcessor[awsbedrockschema.InvokeModelRequest, awsbedrockschema.InvokeModelResponse,
				awsbedrockschema.InvokeModelStreamChunk, endpointspec.InvokeModelEndpointSpec]).metrics.(*mockMetrics)
			m.RequireTokensRecorded(t, 8+14002, 14002, 0, 16)
		})
	}
}

// Clients put a placeholder or the gateway's own token in the SDK's bearer slot, so what reaches
// Bedrock must be the backend policy's credential. Without a policy the client's header is left
// alone, as on every other endpoint, which is why the docs require one.
func TestNewBedrockRuntimeFactory_invokeBackendAuth(t *testing.T) {
	sigV4, err := backendauth.NewHandler(t.Context(), &filterapi.BackendAuth{AWSAuth: &filterapi.AWSAuth{
		CredentialFileLiteral: "[default]\naws_access_key_id=test\naws_secret_access_key=secret\n",
		Region:                "us-east-1",
	}})
	require.NoError(t, err)
	apiKey, err := backendauth.NewHandler(t.Context(), &filterapi.BackendAuth{APIKey: &filterapi.APIKeyAuth{Key: "bedrock-api-key"}})
	require.NoError(t, err)

	for _, tc := range []struct {
		name     string
		handler  filterapi.BackendAuthHandler
		wantAuth func(t *testing.T, auth string, set bool)
	}{
		{"SigV4", sigV4, func(t *testing.T, auth string, set bool) {
			require.True(t, set)
			require.Contains(t, auth, "AWS4-HMAC-SHA256 Credential=test/")
		}},
		{"Bedrock API key", apiKey, func(t *testing.T, auth string, set bool) {
			require.True(t, set)
			require.Equal(t, "Bearer bedrock-api-key", auth)
		}},
		{"no backend auth", nil, func(t *testing.T, _ string, set bool) {
			require.False(t, set)
		}},
	} {
		for _, action := range []string{"invoke", "invoke-with-response-stream"} {
			t.Run(tc.name+" "+action, func(t *testing.T) {
				mutation := upstreamHeaderMutation(t, action, tc.handler)
				set := lowerSetHeaders(mutation)
				require.Equal(t, "/model/m/"+action, set[":path"])
				auth, authSet := set["authorization"]
				require.NotContains(t, auth, "client-token")
				tc.wantAuth(t, auth, authSet)
				requireClientAWSHeadersGone(t, mutation, set)
			})
		}
	}
}

// upstreamHeaderMutation runs a request that carries client credentials through the router and
// the upstream processor, and returns what the upstream processor does to the headers.
func upstreamHeaderMutation(t *testing.T, action string, handler filterapi.BackendAuthHandler) *extprocv3.HeaderMutation {
	t.Helper()
	backend := &filterapi.Backend{Name: "b", Schema: filterapi.VersionedAPISchema{Name: filterapi.APISchemaAWSBedrock}}
	return upstreamCommonResponse(t, action, []byte(`{"inputText":"hi"}`), backend, handler).GetHeaderMutation()
}

func upstreamCommonResponse(t *testing.T, action string, body []byte, backend *filterapi.Backend, handler filterapi.BackendAuthHandler) *extprocv3.CommonResponse {
	t.Helper()
	factory := newTestBedrockRuntimeFactory()
	path := "/aws-bedrock/model/m/" + action
	logger := slog.New(slog.DiscardHandler)
	cfg := &filterapi.RuntimeConfig{}

	router, err := factory(cfg, map[string]string{":method": http.MethodPost, ":path": path}, logger, false, false)
	require.NoError(t, err)
	_, err = router.ProcessRequestBody(t.Context(), &extprocv3.HttpBody{Body: body})
	require.NoError(t, err)

	upstream, err := factory(cfg, map[string]string{
		":method": http.MethodPost, ":path": "/model/m/" + action, originalPathHeader: path,
		"authorization":        "Bearer client-token",
		"x-amz-security-token": "client-session",
		"x-amz-content-sha256": "client-hash",
	}, logger, true, false)
	require.NoError(t, err)
	require.NoError(t, upstream.SetBackend(t.Context(), &filterapi.RuntimeBackend{Backend: backend, Handler: handler}, "route", router))
	resp, err := upstream.ProcessRequestHeaders(t.Context(), nil)
	require.NoError(t, err)
	return resp.GetRequestHeaders().GetResponse()
}

func lowerSetHeaders(mutation *extprocv3.HeaderMutation) map[string]string {
	set := map[string]string{}
	for _, h := range mutation.GetSetHeaders() {
		set[strings.ToLower(h.GetHeader().GetKey())] = string(h.GetHeader().GetRawValue())
	}
	return set
}

// The model override only changes the upstream path. Bedrock rejects a "model" field in a Claude
// body, so the body that is sent must be the client's own bytes.
func TestNewBedrockRuntimeFactory_invokeModelNameOverride(t *testing.T) {
	const override = "us.anthropic.claude-haiku-4-5-20251001-v1:0"
	body := []byte(`{"anthropic_version":"bedrock-2023-05-31","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	for _, schema := range []filterapi.APISchemaName{filterapi.APISchemaAWSBedrock, filterapi.APISchemaAWSAnthropic, filterapi.APISchemaAWSOpenAI} {
		for _, action := range []string{"invoke", "invoke-with-response-stream"} {
			t.Run(string(schema)+" "+action, func(t *testing.T) {
				backend := &filterapi.Backend{Name: "b", ModelNameOverride: override, Schema: filterapi.VersionedAPISchema{Name: schema}}
				common := upstreamCommonResponse(t, action, body, backend, nil)
				set := lowerSetHeaders(common.GetHeaderMutation())
				require.Equal(t, "/model/"+override+"/"+action, set[":path"])
				require.Equal(t, strconv.Itoa(len(body)), set["content-length"])
				require.Equal(t, body, common.GetBodyMutation().GetBody())
			})
		}
	}
}

// requireClientAWSHeadersGone checks that the client's SigV4 leftovers are either replaced by the
// backend auth or removed.
func requireClientAWSHeadersGone(t *testing.T, mutation *extprocv3.HeaderMutation, set map[string]string) {
	t.Helper()
	for _, name := range []string{"x-amz-security-token", "x-amz-content-sha256"} {
		if v, ok := set[name]; ok {
			require.NotContains(t, v, "client", name)
			continue
		}
		require.Contains(t, mutation.GetRemoveHeaders(), name)
	}
}
