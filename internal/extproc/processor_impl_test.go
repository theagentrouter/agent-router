// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extproc

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unsafe"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extprocv3http "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/ext_proc/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/google/cel-go/cel"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/propagation"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	anthropicschema "github.com/envoyproxy/ai-gateway/internal/apischema/anthropic"
	"github.com/envoyproxy/ai-gateway/internal/apischema/openai"
	"github.com/envoyproxy/ai-gateway/internal/backendauth"
	"github.com/envoyproxy/ai-gateway/internal/bodymutator"
	"github.com/envoyproxy/ai-gateway/internal/endpointspec"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/headermutator"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/llmcostcel"
	"github.com/envoyproxy/ai-gateway/internal/metrics"
	"github.com/envoyproxy/ai-gateway/internal/testing/testotel"
	"github.com/envoyproxy/ai-gateway/internal/tracing/tracingapi"
	"github.com/envoyproxy/ai-gateway/internal/translator"
)

func TestNewFactory(t *testing.T) {
	cfg := &filterapi.RuntimeConfig{}
	headers := map[string]string{"foo": "bar"}

	t.Run("router", func(t *testing.T) {
		t.Parallel()

		factory := NewFactory(nil, tracingapi.NoopChatCompletionTracer{}, endpointspec.ChatCompletionsEndpointSpec{})
		proc, err := factory(cfg, headers, slog.Default(), false, false)
		require.NoError(t, err)
		require.IsType(t, &chatCompletionProcessorRouterFilter{}, proc)

		router := proc.(*chatCompletionProcessorRouterFilter)
		require.Equal(t, cfg, router.config)
		require.Equal(t, headers, router.requestHeaders)
		require.NotNil(t, router.logger)
		require.NotNil(t, router.tracer)
	})

	t.Run("upstream", func(t *testing.T) {
		t.Parallel()

		factory := NewFactory(&mockMetricsFactory{}, tracingapi.NoopChatCompletionTracer{}, endpointspec.ChatCompletionsEndpointSpec{})
		proc, err := factory(cfg, headers, slog.Default(), true, false)
		require.NoError(t, err)
		require.IsType(t, &chatCompletionProcessorUpstreamFilter{}, proc)

		upstream := proc.(*chatCompletionProcessorUpstreamFilter)
		require.Equal(t, headers, upstream.requestHeaders)
		require.IsType(t, &mockMetrics{}, upstream.metrics)
	})
}

func TestNewFactory_routerKeepsSpecValue(t *testing.T) {
	factory := NewFactory(&mockMetricsFactory{}, tracingapi.NoopConverseTracer{}, endpointspec.ConverseEndpointSpec{ModelID: "model-from-spec"})
	proc, err := factory(&filterapi.RuntimeConfig{}, map[string]string{":path": "/x"}, slog.Default(), false, false)
	require.NoError(t, err)

	resp, err := proc.ProcessRequestBody(t.Context(), &extprocv3.HttpBody{Body: []byte(`{}`)})
	require.NoError(t, err)
	var model string
	for _, h := range resp.GetRequestBody().GetResponse().GetHeaderMutation().GetSetHeaders() {
		if h.GetHeader().GetKey() == internalapi.ModelNameHeaderKeyDefault {
			model = string(h.GetHeader().GetRawValue())
		}
	}
	require.Equal(t, "model-from-spec", model)
}

type (
	chatCompletionProcessorRouterFilter   = routerProcessor[openai.ChatCompletionRequest, openai.ChatCompletionResponse, openai.ChatCompletionResponseChunk, endpointspec.ChatCompletionsEndpointSpec]
	chatCompletionProcessorUpstreamFilter = upstreamProcessor[openai.ChatCompletionRequest, openai.ChatCompletionResponse, openai.ChatCompletionResponseChunk, endpointspec.ChatCompletionsEndpointSpec]
	transcriptionProcessorRouterFilter    = routerProcessor[openai.TranscriptionRequest, openai.TranscriptionResponse, openai.TranscriptionStreamEvent, endpointspec.TranscriptionEndpointSpec]
	transcriptionProcessorUpstreamFilter  = upstreamProcessor[openai.TranscriptionRequest, openai.TranscriptionResponse, openai.TranscriptionStreamEvent, endpointspec.TranscriptionEndpointSpec]
	messagesProcessorRouterFilter         = routerProcessor[anthropicschema.MessagesRequest, anthropicschema.MessagesResponse, anthropicschema.MessagesStreamChunk, endpointspec.MessagesEndpointSpec]
	messagesProcessorUpstreamFilter       = upstreamProcessor[anthropicschema.MessagesRequest, anthropicschema.MessagesResponse, anthropicschema.MessagesStreamChunk, endpointspec.MessagesEndpointSpec]
)

type mockTracer struct {
	tracingapi.NoopChatCompletionTracer
	startSpanCalled bool
	returnedSpan    tracingapi.ChatCompletionSpan
	gotBody         []byte
}

func (m *mockTracer) StartSpanAndInjectHeaders(_ context.Context, _ map[string]string, carrier propagation.TextMapCarrier, _ *openai.ChatCompletionRequest, body []byte) tracingapi.ChatCompletionSpan {
	m.startSpanCalled = true
	m.gotBody = body
	carrier.Set("tracing-header", "1")
	if m.returnedSpan != nil {
		return m.returnedSpan
	}
	return nil
}

func Test_chatCompletionProcessorRouterFilter_ProcessRequestBody(t *testing.T) {
	t.Run("body parser error", func(t *testing.T) {
		p := &chatCompletionProcessorRouterFilter{
			tracer: tracingapi.NoopTracer[openai.ChatCompletionRequest, openai.ChatCompletionResponse, openai.ChatCompletionResponseChunk]{},
			config: &filterapi.RuntimeConfig{},
			logger: slog.Default(),
		}
		resp, err := p.ProcessRequestBody(t.Context(), &extprocv3.HttpBody{Body: []byte("nonjson")})
		require.NoError(t, err, "Should not return error when returning immediate response")
		require.NotNil(t, resp, "Response should not be nil")

		immediateResp, ok := resp.Response.(*extprocv3.ProcessingResponse_ImmediateResponse)
		require.True(t, ok, "Response should be an immediate response")
		require.Equal(t, typev3.StatusCode(400), immediateResp.ImmediateResponse.Status.Code)
		body := string(immediateResp.ImmediateResponse.Body)
		require.Contains(t, body, `"type":"error"`)
		require.Contains(t, body, `"type":"BadRequest"`)
		require.Contains(t, body, `"code":"400"`)
		require.Contains(t, body, "malformed request: failed to parse JSON for /v1/chat/completions:")
	})

	t.Run("model name with invalid characters", func(t *testing.T) {
		for _, model := range []string{"gpt-4\n", "gpt-4\r", "gpt-4\x00", "gpt\n-4", "\rgpt\n-4", "gpt-4\x0b", "gpt-4\x1f", "gpt-4\x7f"} {
			p := &chatCompletionProcessorRouterFilter{
				tracer:         tracingapi.NoopTracer[openai.ChatCompletionRequest, openai.ChatCompletionResponse, openai.ChatCompletionResponseChunk]{},
				config:         &filterapi.RuntimeConfig{},
				requestHeaders: map[string]string{":path": "/foo"},
				logger:         slog.Default(),
			}
			resp, err := p.ProcessRequestBody(t.Context(), &extprocv3.HttpBody{Body: bodyFromModel(t, model, false, nil)})
			require.NoError(t, err, "Should not return error when returning immediate response")
			require.NotNil(t, resp, "Response should not be nil")

			immediateResp, ok := resp.Response.(*extprocv3.ProcessingResponse_ImmediateResponse)
			require.True(t, ok, "Response should be an immediate response")
			require.Equal(t, typev3.StatusCode(400), immediateResp.ImmediateResponse.Status.Code)
			body := string(immediateResp.ImmediateResponse.Body)
			require.Contains(t, body, `"type":"error"`)
			require.Contains(t, body, `"type":"BadRequest"`)
			require.Contains(t, body, `"code":"400"`)
			require.Contains(t, string(immediateResp.ImmediateResponse.Body),
				"malformed request: model name contains invalid characters")
		}
	})

	t.Run("ok", func(t *testing.T) {
		headers := map[string]string{":path": "/foo"}
		p := &chatCompletionProcessorRouterFilter{
			config:         &filterapi.RuntimeConfig{},
			requestHeaders: headers,
			logger:         slog.Default(),
			tracer:         tracingapi.NoopTracer[openai.ChatCompletionRequest, openai.ChatCompletionResponse, openai.ChatCompletionResponseChunk]{},
		}
		resp, err := p.ProcessRequestBody(t.Context(), &extprocv3.HttpBody{Body: bodyFromModel(t, "some-model", false, nil)})
		require.NoError(t, err)
		require.NotNil(t, resp)
		re, ok := resp.Response.(*extprocv3.ProcessingResponse_RequestBody)
		require.True(t, ok)
		require.NotNil(t, re)
		require.NotNil(t, re.RequestBody)
		setHeaders := re.RequestBody.GetResponse().GetHeaderMutation().SetHeaders
		require.Len(t, setHeaders, 2)
		require.Equal(t, internalapi.ModelNameHeaderKeyDefault, setHeaders[0].Header.Key)
		require.Equal(t, "some-model", string(setHeaders[0].Header.RawValue))
		require.Equal(t, corev3.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD, setHeaders[0].AppendAction)
		require.Equal(t, internalapi.OriginalPathHeader, setHeaders[1].Header.Key)
		require.Equal(t, "/foo", string(setHeaders[1].Header.RawValue))
	})

	t.Run("original path header overwrites pre-existing value and reserved header is not set", func(t *testing.T) {
		// A client-supplied or pre-existing original-path header must not shadow the
		// gateway's own value: extproc is the authoritative writer of this header.
		headers := map[string]string{
			":path":                             "/foo",
			internalapi.OriginalPathHeader:      "/client-supplied",
			internalapi.EnvoyOriginalPathHeader: "/client-supplied",
		}
		p := &chatCompletionProcessorRouterFilter{
			config:         &filterapi.RuntimeConfig{},
			requestHeaders: headers,
			logger:         slog.Default(),
			tracer:         tracingapi.NoopTracer[openai.ChatCompletionRequest, openai.ChatCompletionResponse, openai.ChatCompletionResponseChunk]{},
		}
		resp, err := p.ProcessRequestBody(t.Context(), &extprocv3.HttpBody{Body: bodyFromModel(t, "some-model", false, nil)})
		require.NoError(t, err)
		re, ok := resp.Response.(*extprocv3.ProcessingResponse_RequestBody)
		require.True(t, ok)
		setHeaders := re.RequestBody.GetResponse().GetHeaderMutation().SetHeaders
		require.Len(t, setHeaders, 2)
		require.Equal(t, internalapi.OriginalPathHeader, setHeaders[1].Header.Key)
		require.Equal(t, "/foo", string(setHeaders[1].Header.RawValue))
		require.Equal(t, corev3.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD, setHeaders[1].AppendAction)
		for _, h := range setHeaders {
			require.NotEqual(t, internalapi.EnvoyOriginalPathHeader, h.Header.Key,
				"extproc must not set the reserved x-envoy-original-path header")
		}
		// The in-place request header map is updated for the extproc-owned header,
		// while the reserved header is left exactly as the client sent it.
		require.Equal(t, "/foo", headers[internalapi.OriginalPathHeader])
		require.Equal(t, "/client-supplied", headers[internalapi.EnvoyOriginalPathHeader])
	})

	t.Run("model header overwrites pre-existing value", func(t *testing.T) {
		// x-ai-eg-model is owned by the gateway, so a client-supplied value must be
		// overwritten rather than appended (which would produce a multi-value header).
		headers := map[string]string{
			":path":                               "/foo",
			internalapi.ModelNameHeaderKeyDefault: "client-supplied",
		}
		p := &chatCompletionProcessorRouterFilter{
			config:         &filterapi.RuntimeConfig{},
			requestHeaders: headers,
			logger:         slog.Default(),
			tracer:         tracingapi.NoopTracer[openai.ChatCompletionRequest, openai.ChatCompletionResponse, openai.ChatCompletionResponseChunk]{},
		}
		resp, err := p.ProcessRequestBody(t.Context(), &extprocv3.HttpBody{Body: bodyFromModel(t, "some-model", false, nil)})
		require.NoError(t, err)
		re, ok := resp.Response.(*extprocv3.ProcessingResponse_RequestBody)
		require.True(t, ok)
		setHeaders := re.RequestBody.GetResponse().GetHeaderMutation().SetHeaders
		require.Equal(t, internalapi.ModelNameHeaderKeyDefault, setHeaders[0].Header.Key)
		require.Equal(t, "some-model", string(setHeaders[0].Header.RawValue))
		require.Equal(t, corev3.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD, setHeaders[0].AppendAction)
		// The in-place request header map is updated too, not just the mutation.
		require.Equal(t, "some-model", headers[internalapi.ModelNameHeaderKeyDefault])
	})

	t.Run("original model does not alias the request body", func(t *testing.T) {
		headers := map[string]string{":path": "/foo"}
		p := &chatCompletionProcessorRouterFilter{
			config:         &filterapi.RuntimeConfig{},
			requestHeaders: headers,
			logger:         slog.Default(),
			tracer:         tracingapi.NoopTracer[openai.ChatCompletionRequest, openai.ChatCompletionResponse, openai.ChatCompletionResponseChunk]{},
		}
		body := bodyFromModel(t, "some-model", false, nil)
		_, err := p.ProcessRequestBody(t.Context(), &extprocv3.HttpBody{Body: body})
		require.NoError(t, err)

		decoded := unsafe.StringData(p.originalRequestBody.Model)
		for _, s := range []string{p.originalModel, headers[internalapi.ModelNameHeaderKeyDefault]} {
			require.Equal(t, "some-model", s)
			require.NotSame(t, decoded, unsafe.StringData(s))
		}
	})

	t.Run("span creation", func(t *testing.T) {
		headers := map[string]string{":path": "/v1/chat/completions"}
		span := &testotel.MockSpan{}
		mockTracerInstance := &mockTracer{returnedSpan: span}

		p := &chatCompletionProcessorRouterFilter{
			config:         &filterapi.RuntimeConfig{},
			requestHeaders: headers,
			logger:         slog.Default(),
			tracer:         mockTracerInstance,
		}

		// Test with streaming request.
		resp, err := p.ProcessRequestBody(t.Context(), &extprocv3.HttpBody{Body: bodyFromModel(t, "test-model", true, nil)})
		require.NoError(t, err)
		require.NotNil(t, resp)
		require.True(t, mockTracerInstance.startSpanCalled)
		require.Equal(t, span, p.span)
		require.True(t, p.originalRequestBody.Stream)

		// Verify headers are injected.
		re, ok := resp.Response.(*extprocv3.ProcessingResponse_RequestBody)
		require.True(t, ok)
		headerMutation := re.RequestBody.GetResponse().GetHeaderMutation()
		require.Contains(t, headerMutation.SetHeaders, &corev3.HeaderValueOption{
			Header: &corev3.HeaderValue{
				Key:      "tracing-header",
				RawValue: []byte("1"),
			},
		})
	})

	t.Run("ok_stream_without_include_usage", func(t *testing.T) {
		for _, opt := range []*openai.StreamOptions{nil, {IncludeUsage: false}} {
			headers := map[string]string{":path": "/foo"}
			tracer := &mockTracer{}
			clientBody := bodyFromModel(t, "some-model", true, opt)
			p := &chatCompletionProcessorRouterFilter{
				config: &filterapi.RuntimeConfig{
					// Ensure that the stream_options.include_usage be forced to true.
					RequestCosts: []filterapi.RuntimeRequestCost{{}},
				},
				requestHeaders: headers,
				logger:         slog.Default(),
				tracer:         tracer,
			}
			resp, err := p.ProcessRequestBody(t.Context(), &extprocv3.HttpBody{Body: clientBody})
			require.NoError(t, err)
			require.NotNil(t, resp)
			require.NotNil(t, p.originalRequestBody.StreamOptions)
			require.True(t, p.forceBodyMutation)
			require.True(t, p.originalRequestBody.StreamOptions.IncludeUsage)
			require.Equal(t, "some-model", p.originalModel)
			require.Contains(t, string(p.originalRequestBodyRaw), `"stream_options":{"include_usage":true}`)
			// Tracing must see the client body; include_usage injection is only for upstream replay.
			require.True(t, tracer.startSpanCalled)
			require.Equal(t, clientBody, tracer.gotBody)
			require.NotEqual(t, string(clientBody), string(p.originalRequestBodyRaw))
		}
	})

	t.Run("ok_stream_without_include_usage_global_costs_only", func(t *testing.T) {
		for _, opt := range []*openai.StreamOptions{nil, {IncludeUsage: false}} {
			headers := map[string]string{":path": "/foo"}
			tracer := &mockTracer{}
			clientBody := bodyFromModel(t, "some-model", true, opt)
			p := &chatCompletionProcessorRouterFilter{
				config: &filterapi.RuntimeConfig{
					// Gateway-level defaults alone must still force include_usage for streaming token accounting.
					GlobalRequestCosts: []filterapi.RuntimeGlobalRequestCost{{}},
				},
				requestHeaders: headers,
				logger:         slog.Default(),
				tracer:         tracer,
			}
			resp, err := p.ProcessRequestBody(t.Context(), &extprocv3.HttpBody{Body: clientBody})
			require.NoError(t, err)
			require.NotNil(t, resp)
			require.NotNil(t, p.originalRequestBody.StreamOptions)
			require.True(t, p.forceBodyMutation)
			require.True(t, p.originalRequestBody.StreamOptions.IncludeUsage)
			require.Contains(t, string(p.originalRequestBodyRaw), `"stream_options":{"include_usage":true}`)
			// Tracing must see the client body; include_usage injection is only for upstream replay.
			require.True(t, tracer.startSpanCalled)
			require.Equal(t, clientBody, tracer.gotBody)
			require.NotEqual(t, string(clientBody), string(p.originalRequestBodyRaw))
		}
	})
}

func Test_chatCompletionProcessorUpstreamFilter_ProcessResponseHeaders(t *testing.T) {
	t.Run("error translation", func(t *testing.T) {
		mm := &mockMetrics{}
		mt := &mockTranslator{t: t, expHeaders: make(map[string]string)}
		p := &chatCompletionProcessorUpstreamFilter{
			translator: mt,
			metrics:    mm,
			parent:     &chatCompletionProcessorRouterFilter{},
		}
		mt.retErr = errors.New("test error")
		_, err := p.ProcessResponseHeaders(t.Context(), nil)
		require.ErrorContains(t, err, "test error")
		mm.RequireRequestFailure(t)
	})
	t.Run("ok/non-streaming", func(t *testing.T) {
		inHeaders := &corev3.HeaderMap{
			Headers: []*corev3.HeaderValue{{Key: "foo", Value: "bar"}, {Key: "dog", RawValue: []byte("cat")}},
		}
		expHeaders := map[string]string{"foo": "bar", "dog": "cat"}
		mm := &mockMetrics{}
		mt := &mockTranslator{t: t, expHeaders: expHeaders}
		p := &chatCompletionProcessorUpstreamFilter{
			translator: mt,
			metrics:    mm,
			parent:     &chatCompletionProcessorRouterFilter{},
		}
		res, err := p.ProcessResponseHeaders(t.Context(), inHeaders)
		require.NoError(t, err)
		commonRes := res.Response.(*extprocv3.ProcessingResponse_ResponseHeaders).ResponseHeaders.Response
		require.Empty(t, commonRes.HeaderMutation.SetHeaders)
		mm.RequireRequestNotCompleted(t)
		require.Nil(t, res.ModeOverride)
	})
	t.Run("ok/streaming", func(t *testing.T) {
		inHeaders := &corev3.HeaderMap{
			Headers: []*corev3.HeaderValue{{Key: ":status", Value: "200"}, {Key: "dog", RawValue: []byte("cat")}},
		}
		expHeaders := map[string]string{":status": "200", "dog": "cat"}
		mm := &mockMetrics{}
		mt := &mockTranslator{t: t, expHeaders: expHeaders}
		p := &chatCompletionProcessorUpstreamFilter{
			translator:               mt,
			metrics:                  mm,
			parent:                   &chatCompletionProcessorRouterFilter{stream: true},
			responseStreamTerminated: true,
		}
		res, err := p.ProcessResponseHeaders(t.Context(), inHeaders)
		require.NoError(t, err)
		require.False(t, p.responseStreamTerminated)
		commonRes := res.Response.(*extprocv3.ProcessingResponse_ResponseHeaders).ResponseHeaders.Response
		require.Empty(t, commonRes.HeaderMutation.SetHeaders)
		require.Equal(t, []string{"content-length"}, commonRes.HeaderMutation.RemoveHeaders)
		require.Equal(t, &extprocv3http.ProcessingMode{ResponseBodyMode: extprocv3http.ProcessingMode_STREAMED}, res.ModeOverride)
	})
	t.Run("error/streaming", func(t *testing.T) {
		inHeaders := &corev3.HeaderMap{
			Headers: []*corev3.HeaderValue{{Key: ":status", Value: "500"}, {Key: "dog", RawValue: []byte("cat")}},
		}
		expHeaders := map[string]string{":status": "500", "dog": "cat"}
		mm := &mockMetrics{}
		mt := &mockTranslator{t: t, expHeaders: expHeaders}
		p := &chatCompletionProcessorUpstreamFilter{translator: mt, metrics: mm, parent: &chatCompletionProcessorRouterFilter{stream: true}}
		res, err := p.ProcessResponseHeaders(t.Context(), inHeaders)
		require.NoError(t, err)
		commonRes := res.Response.(*extprocv3.ProcessingResponse_ResponseHeaders).ResponseHeaders.Response
		require.Empty(t, commonRes.HeaderMutation)
		require.Nil(t, res.ModeOverride)
	})
}

func Test_chatCompletionProcessorUpstreamFilter_ProcessResponseBody(t *testing.T) {
	const overloadEvent = "data: {\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n"

	for _, tc := range []struct {
		name, event string
		err         error
	}{
		{"overload", overloadEvent, &translator.StreamOverloadedError{Err: errors.New("overloaded")}},
		{"api error", "data: {\"error\":{\"type\":\"api_error\",\"message\":\"failed\"}}\n\n", &translator.StreamResponseError{Err: errors.New("failed")}},
	} {
		t.Run(tc.name+" as first response event", func(t *testing.T) {
			inBody := &extprocv3.HttpBody{Body: []byte("overload"), EndOfStream: true}
			mm := &mockMetrics{}
			mt := &mockTranslator{
				t:               t,
				expResponseBody: inBody,
				retBodyMutation: []byte(tc.event),
				retErr:          tc.err,
			}
			p := &chatCompletionProcessorUpstreamFilter{
				translator:      mt,
				metrics:         mm,
				parent:          &chatCompletionProcessorRouterFilter{stream: true, config: &filterapi.RuntimeConfig{}},
				responseHeaders: map[string]string{":status": "200"},
			}

			res, err := p.ProcessResponseBody(t.Context(), inBody)
			require.NoError(t, err)
			require.Nil(t, res.GetImmediateResponse())
			require.Equal(t, tc.event, string(res.GetResponseBody().GetResponse().GetBodyMutation().GetBody()))
			require.True(t, p.responseStreamTerminated)
			mm.RequireRequestFailure(t)

			res, err = p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: []byte("ignored"), EndOfStream: true})
			require.NoError(t, err)
			require.Empty(t, res.GetResponseBody().GetResponse().GetBodyMutation().GetBody())
			mm.RequireRequestFailure(t)
		})
	}

	t.Run("overload after response content", func(t *testing.T) {
		firstBody := &extprocv3.HttpBody{Body: []byte("first")}
		mm := &mockMetrics{}
		mt := &mockTranslator{t: t, expResponseBody: firstBody, retBodyMutation: []byte("translated")}
		p := &chatCompletionProcessorUpstreamFilter{
			translator:      mt,
			metrics:         mm,
			parent:          &chatCompletionProcessorRouterFilter{stream: true, config: &filterapi.RuntimeConfig{}},
			responseHeaders: map[string]string{":status": "200"},
		}

		_, err := p.ProcessResponseBody(t.Context(), firstBody)
		require.NoError(t, err)
		mm.RequireRequestNotCompleted(t)

		overloadBody := &extprocv3.HttpBody{Body: []byte("overload")}
		mt.expResponseBody = overloadBody
		mt.retBodyMutation = []byte(overloadEvent)
		mt.retErr = &translator.StreamOverloadedError{Err: errors.New("overloaded")}
		res, err := p.ProcessResponseBody(t.Context(), overloadBody)
		require.NoError(t, err)
		require.Equal(t, overloadEvent, string(res.GetResponseBody().GetResponse().GetBodyMutation().GetBody()))
		require.True(t, p.responseStreamTerminated)
		mm.RequireRequestFailure(t)
	})

	t.Run("non-overload stream error", func(t *testing.T) {
		mm := &mockMetrics{}
		mt := &mockTranslator{
			t:      t,
			retErr: errors.New("upstream stream error"),
		}
		p := &chatCompletionProcessorUpstreamFilter{
			translator: mt,
			metrics:    mm,
			parent:     &chatCompletionProcessorRouterFilter{stream: true},
		}

		res, err := p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{})
		require.Nil(t, res)
		require.ErrorContains(t, err, "upstream stream error")
		mm.RequireRequestFailure(t)
	})

	t.Run("error translation", func(t *testing.T) {
		mm := &mockMetrics{}
		mt := &mockTranslator{t: t}
		p := &chatCompletionProcessorUpstreamFilter{
			translator: mt,
			metrics:    mm,
			parent:     &chatCompletionProcessorRouterFilter{},
		}
		mt.retErr = errors.New("test error")
		_, err := p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{})
		require.ErrorContains(t, err, "test error")
		mm.RequireRequestFailure(t)
		require.Zero(t, mm.inputTokenCount)
	})
	t.Run("ok", func(t *testing.T) {
		inBody := &extprocv3.HttpBody{Body: []byte("some-body"), EndOfStream: true}
		mm := &mockMetrics{}
		mt := &mockTranslator{
			t: t, expResponseBody: inBody,
			retHeaderMutation: []internalapi.Header{{"foo", "bar"}},
			retResponseModel:  internalapi.ResponseModel("some_model"),
		}
		mt.retUsedToken.SetOutputTokens(123)
		mt.retUsedToken.SetInputTokens(1)
		mt.retUsedToken.SetCachedInputTokens(1)
		mt.retUsedToken.SetCacheCreationInputTokens(3)

		celProgInt, err := llmcostcel.NewProgram("54321")
		require.NoError(t, err)
		celProgUint, err := llmcostcel.NewProgram("uint(9999)")
		require.NoError(t, err)
		p := &chatCompletionProcessorUpstreamFilter{
			translator: mt,
			metrics:    mm,
			parent: &chatCompletionProcessorRouterFilter{
				stream: true,
				config: &filterapi.RuntimeConfig{
					RequestCosts: []filterapi.RuntimeRequestCost{
						{LLMRequestCost: &filterapi.LLMRequestCost{RouteName: "some_route", Type: filterapi.LLMRequestCostTypeOutputToken, MetadataKey: "output_token_usage"}},
						{LLMRequestCost: &filterapi.LLMRequestCost{RouteName: "some_route", Type: filterapi.LLMRequestCostTypeInputToken, MetadataKey: "input_token_usage"}},
						{LLMRequestCost: &filterapi.LLMRequestCost{RouteName: "some_route", Type: filterapi.LLMRequestCostTypeCachedInputToken, MetadataKey: "cached_input_token_usage"}},
						{LLMRequestCost: &filterapi.LLMRequestCost{RouteName: "some_route", Type: filterapi.LLMRequestCostTypeCacheCreationInputToken, MetadataKey: "cache_creation_input_token_usage"}},
						{
							CELProg:        celProgInt,
							LLMRequestCost: &filterapi.LLMRequestCost{RouteName: "some_route", Type: filterapi.LLMRequestCostTypeCEL, MetadataKey: "cel_int"},
						},
						{
							CELProg:        celProgUint,
							LLMRequestCost: &filterapi.LLMRequestCost{RouteName: "some_route", Type: filterapi.LLMRequestCostTypeCEL, MetadataKey: "cel_uint"},
						},
					},
				},
			},
			requestHeaders:    map[string]string{internalapi.ModelNameHeaderKeyDefault: "ai_gateway_llm"},
			responseHeaders:   map[string]string{":status": "200"},
			backendName:       "some_backend",
			routeName:         "some_route",
			modelNameOverride: "ai_gateway_llm",
		}
		res, err := p.ProcessResponseBody(t.Context(), inBody)
		require.NoError(t, err)
		commonRes := res.Response.(*extprocv3.ProcessingResponse_ResponseBody).ResponseBody.Response
		require.Nil(t, commonRes.BodyMutation)
		require.Len(t, commonRes.HeaderMutation.SetHeaders, 1)
		require.Equal(t, "foo", commonRes.HeaderMutation.SetHeaders[0].Header.Key)
		require.Equal(t, "bar", string(commonRes.HeaderMutation.SetHeaders[0].Header.RawValue))
		mm.RequireRequestSuccess(t)
		require.Equal(t, 1, mm.inputTokenCount)
		require.Equal(t, 123, mm.outputTokenCount)

		md := res.DynamicMetadata
		require.NotNil(t, md)
		require.Equal(t, float64(123), md.Fields[internalapi.AIGatewayFilterMetadataNamespace].
			GetStructValue().Fields["output_token_usage"].GetNumberValue())
		require.Equal(t, float64(1), md.Fields[internalapi.AIGatewayFilterMetadataNamespace].
			GetStructValue().Fields["input_token_usage"].GetNumberValue())
		require.Equal(t, float64(1), md.Fields[internalapi.AIGatewayFilterMetadataNamespace].
			GetStructValue().Fields["cached_input_token_usage"].GetNumberValue())
		require.Equal(t, float64(3), md.Fields[internalapi.AIGatewayFilterMetadataNamespace].
			GetStructValue().Fields["cache_creation_input_token_usage"].GetNumberValue())
		require.Equal(t, float64(54321), md.Fields[internalapi.AIGatewayFilterMetadataNamespace].
			GetStructValue().Fields["cel_int"].GetNumberValue())
		require.Equal(t, float64(9999), md.Fields[internalapi.AIGatewayFilterMetadataNamespace].
			GetStructValue().Fields["cel_uint"].GetNumberValue())
		require.Equal(t, "ai_gateway_llm", md.Fields[internalapi.AIGatewayFilterMetadataNamespace].GetStructValue().Fields["model_name_override"].GetStringValue())
		require.Equal(t, "some_backend", md.Fields[internalapi.AIGatewayFilterMetadataNamespace].GetStructValue().Fields["ai_service_backend_name"].GetStringValue())
		require.Equal(t, "some_route", md.Fields[internalapi.AIGatewayFilterMetadataNamespace].GetStructValue().Fields["route_name"].GetStringValue())
		require.Equal(t, "some_model", md.Fields[internalapi.AIGatewayFilterMetadataNamespace].GetStructValue().Fields["response_model"].GetStringValue())
	})

	// Verify we record failure for non-2xx responses and do it exactly once (defer suppressed).
	t.Run("non-2xx status failure once", func(t *testing.T) {
		inBody := &extprocv3.HttpBody{Body: []byte("error-body"), EndOfStream: true}
		expHeadMut := []internalapi.Header{{"foo", "bar"}}
		expBodyMut := []byte("error-body")
		mm := &mockMetrics{}
		mt := &mockTranslator{t: t, expResponseBody: inBody, retHeaderMutation: expHeadMut, retBodyMutation: expBodyMut}
		p := &chatCompletionProcessorUpstreamFilter{
			translator:      mt,
			metrics:         mm,
			responseHeaders: map[string]string{":status": "500"},
			parent:          &chatCompletionProcessorRouterFilter{},
		}
		res, err := p.ProcessResponseBody(t.Context(), inBody)
		require.NoError(t, err)
		commonRes := res.Response.(*extprocv3.ProcessingResponse_ResponseBody).ResponseBody.Response
		require.Equal(t, "error-body", string(commonRes.BodyMutation.GetBody()))
		require.Len(t, commonRes.HeaderMutation.SetHeaders, 1)
		require.Equal(t, "foo", commonRes.HeaderMutation.SetHeaders[0].Header.Key)
		require.Equal(t, []byte("bar"), commonRes.HeaderMutation.SetHeaders[0].Header.RawValue)
		require.Len(t, commonRes.HeaderMutation.SetHeaders, 1)
		require.Equal(t, "foo", commonRes.HeaderMutation.SetHeaders[0].Header.Key)
		require.Equal(t, []byte("bar"), commonRes.HeaderMutation.SetHeaders[0].Header.RawValue)
		mm.RequireRequestFailure(t)
	})

	// Verify the stale content-encoding header is removed when a compressed error body is replaced
	// with the uncompressed translated error.
	t.Run("non-2xx status removes content-encoding", func(t *testing.T) {
		var compressed bytes.Buffer
		gz := gzip.NewWriter(&compressed)
		_, err := gz.Write([]byte("error-body"))
		require.NoError(t, err)
		require.NoError(t, gz.Close())

		expHeadMut := []internalapi.Header{{"foo", "bar"}}
		expBodyMut := []byte("translated-error-body")
		mm := &mockMetrics{}
		mt := &mockTranslator{
			t: t,
			// The translator must receive the decompressed body.
			expResponseBody:   &extprocv3.HttpBody{Body: []byte("error-body")},
			retHeaderMutation: expHeadMut,
			retBodyMutation:   expBodyMut,
		}
		p := &chatCompletionProcessorUpstreamFilter{
			translator:       mt,
			metrics:          mm,
			responseHeaders:  map[string]string{":status": "500", "content-encoding": "gzip"},
			responseEncoding: "gzip",
			parent:           &chatCompletionProcessorRouterFilter{},
		}
		res, err := p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: compressed.Bytes(), EndOfStream: true})
		require.NoError(t, err)
		commonRes := res.Response.(*extprocv3.ProcessingResponse_ResponseBody).ResponseBody.Response
		require.Equal(t, "translated-error-body", string(commonRes.BodyMutation.GetBody()))
		require.Contains(t, commonRes.HeaderMutation.RemoveHeaders, "content-encoding")
		mm.RequireRequestFailure(t)
	})

	// Verify streaming only records completion on EndOfStream.
	t.Run("streaming completion only at end", func(t *testing.T) {
		mm := &mockMetrics{}
		mt := &mockTranslator{t: t}
		p := &chatCompletionProcessorUpstreamFilter{
			translator:      mt,
			metrics:         mm,
			responseHeaders: map[string]string{":status": "200"},
			parent: &chatCompletionProcessorRouterFilter{
				stream: true,
				config: &filterapi.RuntimeConfig{},
			},
		}
		// First chunk (not end of stream) should not complete the request.
		chunk := &extprocv3.HttpBody{Body: []byte("chunk-1"), EndOfStream: false}
		mt.expResponseBody = chunk
		mt.retUsedToken = metrics.TokenUsage{} // no usage yet in early chunks.
		_, err := p.ProcessResponseBody(t.Context(), chunk)
		require.NoError(t, err)
		mm.RequireRequestNotCompleted(t)
		require.Zero(t, mm.inputTokenCount)
		require.Zero(t, mm.streamingOutputTokens) // first chunk has 0 output tokens

		// Final chunk should mark success and record usage once.
		final := &extprocv3.HttpBody{Body: []byte("chunk-final"), EndOfStream: true}
		mt.expResponseBody = final
		mt.retUsedToken.SetInputTokens(5)
		mt.retUsedToken.SetCachedInputTokens(3)
		mt.retUsedToken.SetCacheCreationInputTokens(21)
		mt.retUsedToken.SetOutputTokens(138)
		mt.retUsedToken.SetTotalTokens(143)
		_, err = p.ProcessResponseBody(t.Context(), final)
		require.NoError(t, err)
		mm.RequireRequestSuccess(t)
		require.Equal(t, 5, mm.inputTokenCount)
		require.Equal(t, 138, mm.outputTokenCount)
		require.Equal(t, 138, mm.streamingOutputTokens) // accumulated output tokens from stream
		require.Equal(t, 3, mm.cachedInputTokenCount)
		require.Equal(t, 21, mm.cacheCreationInputTokenCount)
	})

	// Verify dynamic metadata (used for the access log) is populated as soon as a chunk carries
	// usage, even if the stream never reaches EndOfStream (e.g. the downstream client disconnects
	// right after the terminal SSE frame, before Envoy observes end of stream).
	t.Run("streaming usage chunk without EndOfStream still sets dynamic metadata", func(t *testing.T) {
		mm := &mockMetrics{}
		mt := &mockTranslator{t: t}
		p := &chatCompletionProcessorUpstreamFilter{
			translator:      mt,
			metrics:         mm,
			responseHeaders: map[string]string{":status": "200"},
			parent: &chatCompletionProcessorRouterFilter{
				stream: true,
				config: &filterapi.RuntimeConfig{
					RequestCosts: []filterapi.RuntimeRequestCost{
						{LLMRequestCost: &filterapi.LLMRequestCost{RouteName: "some_route", Type: filterapi.LLMRequestCostTypeOutputToken, MetadataKey: "output_token_usage"}},
					},
				},
			},
			routeName: "some_route",
		}

		// First chunk carries no usage: dynamic metadata must not be set yet.
		chunk := &extprocv3.HttpBody{Body: []byte("chunk-1"), EndOfStream: false}
		mt.expResponseBody = chunk
		mt.retUsedToken = metrics.TokenUsage{}
		res, err := p.ProcessResponseBody(t.Context(), chunk)
		require.NoError(t, err)
		require.Nil(t, res.DynamicMetadata)

		// The chunk carrying the terminal usage payload is not EndOfStream (the client disconnected
		// right after reading it), but dynamic metadata must be populated from this chunk anyway.
		usageChunk := &extprocv3.HttpBody{Body: []byte("chunk-usage"), EndOfStream: false}
		mt.expResponseBody = usageChunk
		mt.retUsedToken.SetOutputTokens(138)
		res, err = p.ProcessResponseBody(t.Context(), usageChunk)
		require.NoError(t, err)
		md := res.DynamicMetadata
		require.NotNil(t, md)
		require.Equal(t, float64(138), md.Fields[internalapi.AIGatewayFilterMetadataNamespace].
			GetStructValue().Fields["output_token_usage"].GetNumberValue())
	})
}

func bodyFromModel(t *testing.T, model string, stream bool, streamOptions *openai.StreamOptions) []byte {
	openAIReq := &openai.ChatCompletionRequest{}
	openAIReq.Model = model
	openAIReq.Stream = stream
	openAIReq.StreamOptions = streamOptions
	bytes, err := json.Marshal(openAIReq)
	require.NoError(t, err)
	return bytes
}

func Test_chatCompletionProcessorUpstreamFilter_SetBackend(t *testing.T) {
	headers := map[string]string{":path": "/foo"}
	mm := &mockMetrics{}
	p := &chatCompletionProcessorUpstreamFilter{
		requestHeaders: headers,
		metrics:        mm,
		logger:         slog.Default(),
	}
	span := &mockChatCompletionSpan{}
	r := &chatCompletionProcessorRouterFilter{span: span, config: &filterapi.RuntimeConfig{}}
	err := p.SetBackend(t.Context(), &filterapi.RuntimeBackend{
		Backend: &filterapi.Backend{
			Name:              "some-backend",
			Schema:            filterapi.VersionedAPISchema{Name: "some-schema", Version: "v10.0"},
			ModelNameOverride: "ai_gateway_llm",
		},
	}, "test-route", r)
	require.NoError(t, err, "an unsupported API schema must not fail the stream")
	mm.RequireRequestNotCompleted(t)
	mm.RequireSelectedBackend(t, "some-backend")
	require.Equal(t, r, p.parent)
	// Verify upstreamFilter is NOT set when translator creation fails.
	// This prevents a nil-translator panic when the router processes the response
	// (the nil check on upstreamFilter at ProcessResponseHeaders/ProcessResponseBody
	// must fall through to passThroughProcessor).
	require.Nil(t, r.upstreamFilter, "upstreamFilter must remain nil when translator creation fails")

	// The request is answered locally with a 4xx instead.
	resp, err := p.ProcessRequestHeaders(t.Context(), nil)
	require.NoError(t, err)
	immediateResp, ok := resp.Response.(*extprocv3.ProcessingResponse_ImmediateResponse)
	require.True(t, ok)
	require.Equal(t, typev3.StatusCode(422), immediateResp.ImmediateResponse.Status.Code)
	require.JSONEq(t, `{"type":"error","error":{"type":"UnprocessableEntity","code":"422","message":"invalid request body: unsupported API schema: backend={some-schema v10.0  }"}}`,
		string(immediateResp.ImmediateResponse.Body))
	require.True(t, r.localReplyEmitted, "the gateway answered the request itself")
	mm.RequireRequestFailure(t)
	require.Zero(t, mm.inputTokenCount)
	require.Equal(t, 1, span.endedOnErrorCount)
	require.Equal(t, 422, span.errorStatusCode)
}

// Test_chatCompletionProcessorUpstreamFilter_SetBackend_recordsBackend pins that
// the resolved backend reaches the span, and that recording it is optional: the
// backend is only known after routing, and only some semantic conventions record
// it, so the span is type-asserted rather than required to implement it.
func Test_chatCompletionProcessorUpstreamFilter_SetBackend_recordsBackend(t *testing.T) {
	setBackend := func(t *testing.T, span tracingapi.ChatCompletionSpan) {
		t.Helper()
		p := &chatCompletionProcessorUpstreamFilter{
			requestHeaders: map[string]string{":path": "/foo"},
			metrics:        &mockMetrics{},
			logger:         slog.Default(),
		}
		// The schema is unsupported so translator creation fails, but the
		// backend is recorded before that, which is what this asserts.
		err := p.SetBackend(t.Context(), &filterapi.RuntimeBackend{
			Backend: &filterapi.Backend{
				Name:   "some-backend",
				Schema: filterapi.VersionedAPISchema{Name: "some-schema", Version: "v10.0"},
			},
		}, "test-route", &chatCompletionProcessorRouterFilter{span: span})
		require.NoError(t, err)
	}

	t.Run("span that records backends", func(t *testing.T) {
		span := &mockBackendChatCompletionSpan{}
		setBackend(t, span)
		require.Equal(t, []tracingapi.Backend{
			{Schema: "some-schema", Name: "some-backend"},
		}, span.backends)
	})

	t.Run("span that does not", func(t *testing.T) {
		setBackend(t, &mockChatCompletionSpan{})
	})

	t.Run("no span at all", func(t *testing.T) {
		setBackend(t, nil)
	})
}

// Test_chatCompletionProcessorUpstreamFilter_SetBackend_unsupportedSchema_noResponsePanic
// verifies that when SetBackend fails due to an unsupported schema, subsequent
// response processing does not panic. Before the fix for #1941, upstreamFilter
// was assigned before the translator was created, so the router's nil check on
// upstreamFilter would pass but the nil translator would cause a panic.
func Test_chatCompletionProcessorUpstreamFilter_SetBackend_unsupportedSchema_noResponsePanic(t *testing.T) {
	headers := map[string]string{":path": "/foo"}
	mm := &mockMetrics{}
	p := &chatCompletionProcessorUpstreamFilter{
		requestHeaders: headers,
		metrics:        mm,
		logger:         slog.Default(),
	}
	r := &chatCompletionProcessorRouterFilter{}

	err := p.SetBackend(t.Context(), &filterapi.RuntimeBackend{
		Backend: &filterapi.Backend{
			Name:   "bad-backend",
			Schema: filterapi.VersionedAPISchema{Name: "unsupported-schema", Version: "v1"},
		},
	}, "", r)
	require.NoError(t, err)
	require.Nil(t, r.upstreamFilter, "upstreamFilter must remain nil on translator creation failure")

	// Simulate response arriving after the failed SetBackend.
	// This must NOT panic; it should fall through to passThroughProcessor.
	resp, err := r.ProcessResponseHeaders(t.Context(), nil)
	require.NoError(t, err)
	require.NotNil(t, resp)

	resp, err = r.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: []byte("error"), EndOfStream: true})
	require.NoError(t, err)
	require.NotNil(t, resp)
}

func Test_chatCompletionProcessorUpstreamFilter_ProcessRequestHeaders(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		stream, forcedIncludeUsage bool
	}{
		{name: "non-streaming", stream: false, forcedIncludeUsage: false},
		{name: "streaming", stream: true, forcedIncludeUsage: false},
		{name: "streaming with forced include usage", stream: true, forcedIncludeUsage: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("translator error - internal", func(t *testing.T) {
				headers := map[string]string{":path": "/foo", internalapi.ModelNameHeaderKeyDefault: "some-model"}
				someBody := bodyFromModel(t, "some-model", tc.stream, nil)
				var body openai.ChatCompletionRequest
				require.NoError(t, json.Unmarshal(someBody, &body))
				tr := &mockTranslator{t: t, retErr: errors.New("internal database error with credentials"), expRequestBody: &body}
				mm := &mockMetrics{}
				p := &chatCompletionProcessorUpstreamFilter{
					parent: &chatCompletionProcessorRouterFilter{
						config:                 &filterapi.RuntimeConfig{},
						logger:                 slog.Default(),
						originalRequestBodyRaw: someBody,
						originalRequestBody:    &body,
						originalModel:          "some-model",
						stream:                 tc.stream,
					},
					requestHeaders: headers,
					metrics:        mm,
					translator:     tr,
				}
				resp, err := p.ProcessRequestHeaders(t.Context(), nil)
				require.Error(t, err, "Should return an error")
				require.Contains(t, err.Error(), "failed to transform request")
				// Internal errors should use the normal error path (nil response)
				require.Nil(t, resp, "Response should be nil for internal errors")

				mm.RequireRequestFailure(t)
				require.Zero(t, mm.inputTokenCount)
				// Verify models were set even though processing failed
				require.Equal(t, "some-model", mm.originalModel)
				require.Equal(t, "some-model", mm.requestModel)
			})
			t.Run("translator error - user facing", func(t *testing.T) {
				headers := map[string]string{":path": "/foo", internalapi.ModelNameHeaderKeyDefault: "some-model"}
				someBody := bodyFromModel(t, "some-model", tc.stream, nil)
				var body openai.ChatCompletionRequest
				require.NoError(t, json.Unmarshal(someBody, &body))
				tr := &mockTranslator{t: t, retErr: fmt.Errorf("%w: missing required field", internalapi.ErrInvalidRequestBody), expRequestBody: &body}
				mm := &mockMetrics{}
				p := &chatCompletionProcessorUpstreamFilter{
					parent: &chatCompletionProcessorRouterFilter{
						config:                 &filterapi.RuntimeConfig{},
						logger:                 slog.Default(),
						originalRequestBodyRaw: someBody,
						originalRequestBody:    &body,
						originalModel:          "some-model",
						stream:                 tc.stream,
					},
					requestHeaders: headers,
					metrics:        mm,
					translator:     tr,
					logger:         slog.Default(),
				}
				resp, err := p.ProcessRequestHeaders(t.Context(), nil)
				require.NoError(t, err, "Should not return error when returning immediate response")
				require.NotNil(t, resp, "Response should not be nil")

				immediateResp, ok := resp.Response.(*extprocv3.ProcessingResponse_ImmediateResponse)
				require.True(t, ok, "Response should be an immediate response")
				require.Equal(t, typev3.StatusCode(422), immediateResp.ImmediateResponse.Status.Code)
				require.JSONEq(t, `{"type":"error","error":{"type":"UnprocessableEntity","code":"422","message":"invalid request body: missing required field"}}`, string(immediateResp.ImmediateResponse.Body))

				mm.RequireRequestFailure(t)
				require.Zero(t, mm.inputTokenCount)
				// Verify models were set even though processing failed
				require.Equal(t, "some-model", mm.originalModel)
				require.Equal(t, "some-model", mm.requestModel)
			})
			t.Run("local reply is not reprocessed as an upstream response", func(t *testing.T) {
				headers := map[string]string{":path": "/foo", internalapi.ModelNameHeaderKeyDefault: "some-model"}
				someBody := bodyFromModel(t, "some-model", tc.stream, nil)
				var body openai.ChatCompletionRequest
				require.NoError(t, json.Unmarshal(someBody, &body))
				// retErr doubles as a probe: if the response path translated this local reply,
				// ResponseError would return it and ProcessResponseBody would fail.
				tr := &mockTranslator{t: t, retErr: fmt.Errorf("%w: missing required field", internalapi.ErrInvalidRequestBody), expRequestBody: &body}
				mm := &mockMetrics{}
				span := &mockChatCompletionSpan{}
				p := &chatCompletionProcessorUpstreamFilter{
					parent: &chatCompletionProcessorRouterFilter{
						config:                 &filterapi.RuntimeConfig{},
						logger:                 slog.Default(),
						originalRequestBodyRaw: someBody,
						originalRequestBody:    &body,
						originalModel:          "some-model",
						stream:                 tc.stream,
						span:                   span,
					},
					requestHeaders: headers,
					metrics:        mm,
					translator:     tr,
					logger:         slog.Default(),
				}

				resp, err := p.ProcessRequestHeaders(t.Context(), nil)
				require.NoError(t, err)
				immediateResp, ok := resp.Response.(*extprocv3.ProcessingResponse_ImmediateResponse)
				require.True(t, ok)
				require.Equal(t, typev3.StatusCode(422), immediateResp.ImmediateResponse.Status.Code)
				require.True(t, p.parent.localReplyEmitted, "the gateway answered the request itself")

				// The span is ended where the local reply is produced, since the response path skips it.
				require.Equal(t, 1, span.endedOnErrorCount)
				require.Equal(t, 422, span.errorStatusCode)
				require.Equal(t, immediateResp.ImmediateResponse.Body, span.errorBody)

				// Envoy delivers the local reply back through the response path.
				headersResp, err := p.ProcessResponseHeaders(t.Context(), &corev3.HeaderMap{
					Headers: []*corev3.HeaderValue{{Key: ":status", RawValue: []byte("422")}},
				})
				require.NoError(t, err)
				require.Nil(t, headersResp.GetResponseHeaders().GetResponse(), "the headers of the local reply must be left untouched")

				bodyResp, err := p.ProcessResponseBody(t.Context(),
					&extprocv3.HttpBody{Body: immediateResp.ImmediateResponse.Body, EndOfStream: true})
				require.NoError(t, err, "the local reply must not be translated as an upstream error")
				require.Nil(t, bodyResp.GetResponseBody().GetResponse(), "the body written by the gateway must be left untouched")

				// Completion was already recorded when the local reply was produced.
				mm.RequireRequestFailure(t)
				require.Equal(t, 1, span.endedOnErrorCount, "the span must not be ended twice")
				require.Zero(t, span.endedCount)
			})
			t.Run("auth handler error", func(t *testing.T) {
				headers := map[string]string{":path": "/foo", internalapi.ModelNameHeaderKeyDefault: "some-model"}
				someBody := bodyFromModel(t, "some-model", tc.stream, nil)
				var body openai.ChatCompletionRequest
				require.NoError(t, json.Unmarshal(someBody, &body))
				tr := &mockTranslator{t: t, expRequestBody: &body}
				mm := &mockMetrics{}
				// Create a mock auth handler that returns an error
				authHandler := &mockBackendAuthHandlerError{err: errors.New("authentication failed")}
				p := &chatCompletionProcessorUpstreamFilter{
					parent: &chatCompletionProcessorRouterFilter{
						config:                 &filterapi.RuntimeConfig{},
						logger:                 slog.Default(),
						originalRequestBodyRaw: someBody,
						originalRequestBody:    &body,
						originalModel:          "some-model",
						stream:                 tc.stream,
					},
					requestHeaders: headers,
					metrics:        mm,
					translator:     tr,
					handler:        authHandler,
				}
				resp, err := p.ProcessRequestHeaders(t.Context(), nil)
				require.Error(t, err, "Should return an error")
				require.Contains(t, err.Error(), "failed to do auth request: authentication failed")
				require.Nil(t, resp, "Response should be nil for auth errors")

				mm.RequireRequestFailure(t)
				require.Zero(t, mm.inputTokenCount)
				require.Equal(t, "some-model", mm.originalModel)
				require.Equal(t, "some-model", mm.requestModel)
			})
			t.Run("credential missing returns 401", func(t *testing.T) {
				headers := map[string]string{":path": "/foo", internalapi.ModelNameHeaderKeyDefault: "some-model"}
				someBody := bodyFromModel(t, "some-model", tc.stream, nil)
				var body openai.ChatCompletionRequest
				require.NoError(t, json.Unmarshal(someBody, &body))
				tr := &mockTranslator{t: t, expRequestBody: &body}
				mm := &mockMetrics{}
				// Handler returns ErrCredentialMissing — simulates fallbackToConfigured=false with absent source.
				authHandler := &mockBackendAuthHandlerError{err: backendauth.ErrCredentialMissing}
				p := &chatCompletionProcessorUpstreamFilter{
					parent: &chatCompletionProcessorRouterFilter{
						config:                 &filterapi.RuntimeConfig{},
						logger:                 slog.Default(),
						originalRequestBodyRaw: someBody,
						originalRequestBody:    &body,
						originalModel:          "some-model",
						stream:                 tc.stream,
					},
					requestHeaders: headers,
					metrics:        mm,
					translator:     tr,
					handler:        authHandler,
				}
				resp, err := p.ProcessRequestHeaders(t.Context(), nil)
				require.NoError(t, err, "ErrCredentialMissing must not propagate as a Go error")
				require.NotNil(t, resp)

				immediateResp, ok := resp.Response.(*extprocv3.ProcessingResponse_ImmediateResponse)
				require.True(t, ok, "response should be an ImmediateResponse")
				require.Equal(t, typev3.StatusCode(401), immediateResp.ImmediateResponse.Status.Code)
				require.Contains(t, string(immediateResp.ImmediateResponse.Body), "missing upstream credential")
				require.True(t, p.parent.localReplyEmitted)

				// Envoy delivers the local reply back through the response path.
				headersResp, err := p.ProcessResponseHeaders(t.Context(), &corev3.HeaderMap{
					Headers: []*corev3.HeaderValue{{Key: ":status", RawValue: []byte("401")}},
				})
				require.NoError(t, err)
				require.Nil(t, headersResp.GetResponseHeaders().GetResponse())
				bodyResp, err := p.ProcessResponseBody(t.Context(),
					&extprocv3.HttpBody{Body: immediateResp.ImmediateResponse.Body, EndOfStream: true})
				require.NoError(t, err)
				require.Nil(t, bodyResp.GetResponseBody().GetResponse())

				// The completion recorded below stays at one despite that second pass.
				mm.RequireRequestFailure(t)
				require.Equal(t, "some-model", mm.originalModel)
				require.Equal(t, "some-model", mm.requestModel)
			})
			t.Run("ok", func(t *testing.T) {
				LogRequestHeaderAttributes = map[string]string{"agent-session-id": "session.id"}
				t.Cleanup(func() { LogRequestHeaderAttributes = nil })
				someBody := bodyFromModel(t, "some-model", tc.stream, nil)
				headers := map[string]string{
					":path":                               "/foo",
					internalapi.ModelNameHeaderKeyDefault: "some-model",
					"agent-session-id":                    "session-123",
				}
				headerMut := []internalapi.Header{{"a", "b"}}
				bodyMut := []byte("some body")

				var expBody openai.ChatCompletionRequest
				require.NoError(t, json.Unmarshal(someBody, &expBody))
				if tc.stream && tc.forcedIncludeUsage {
					expBody.StreamOptions = &openai.StreamOptions{IncludeUsage: true}
				}

				mt := &mockTranslator{
					t: t, expRequestBody: &expBody, retHeaderMutation: headerMut,
					retBodyMutation: bodyMut, expForceRequestBodyMutation: tc.forcedIncludeUsage,
				}
				mm := &mockMetrics{}
				p := &chatCompletionProcessorUpstreamFilter{
					parent: &chatCompletionProcessorRouterFilter{
						config:                 &filterapi.RuntimeConfig{},
						logger:                 slog.Default(),
						originalRequestBodyRaw: someBody,
						originalRequestBody:    &expBody,
						stream:                 tc.stream,
						originalModel:          "some-model",
						forceBodyMutation:      tc.forcedIncludeUsage,
					},
					requestHeaders: headers,
					metrics:        mm,
					translator:     mt,
					handler:        &mockBackendAuthHandler{},
				}
				resp, err := p.ProcessRequestHeaders(t.Context(), nil)
				require.NoError(t, err)
				require.Equal(t, mt, p.translator)
				require.NotNil(t, resp)
				commonRes := resp.Response.(*extprocv3.ProcessingResponse_RequestHeaders).RequestHeaders.Response
				require.Equal(t, string(bodyMut), string(commonRes.BodyMutation.GetBody()))
				require.Len(t, commonRes.HeaderMutation.SetHeaders, 2)
				require.Equal(t, "a", commonRes.HeaderMutation.SetHeaders[0].Header.Key)
				require.Equal(t, []byte("b"), commonRes.HeaderMutation.SetHeaders[0].Header.RawValue)
				require.Equal(t, "foo", commonRes.HeaderMutation.SetHeaders[1].Header.Key)
				require.Equal(t, "mock-auth-handler", string(commonRes.HeaderMutation.SetHeaders[1].Header.RawValue))
				// The internal AWS signing-host header is stripped before egress so a client can't spoof it.
				require.Contains(t, commonRes.HeaderMutation.RemoveHeaders, internalapi.UpstreamHostHeader)

				md := resp.DynamicMetadata
				require.NotNil(t, md)
				require.Equal(t, "session-123", md.Fields[internalapi.AIGatewayFilterMetadataNamespace].
					GetStructValue().Fields["session.id"].GetStringValue())

				mm.RequireRequestNotCompleted(t)
				// Verify models were set
				require.Equal(t, "some-model", mm.originalModel)
				require.Equal(t, "some-model", mm.requestModel)
				// Response model not set yet - only set when we get actual response
				require.Empty(t, mm.responseModel)
			})
		})
	}
}

func Test_messagesProcessorUpstreamFilter_ProcessRequestHeaders_AWSAnthropicBetaHeader(t *testing.T) {
	body := anthropicschema.MessagesRequest{
		Model:     "anthropic.claude-3-sonnet-20240229-v1:0",
		MaxTokens: 128,
		Messages: []anthropicschema.MessageParam{
			{
				Role:    anthropicschema.MessageRoleUser,
				Content: anthropicschema.MessageContent{Text: "hello"},
			},
		},
	}
	raw, err := json.Marshal(body)
	require.NoError(t, err)

	headers := map[string]string{
		":path":                               "/v1/messages",
		internalapi.ModelNameHeaderKeyDefault: body.Model,
		"anthropic-beta":                      "interleaved-thinking-2025-05-14,context-1m-2025-08-07",
	}
	mm := &mockMetrics{}
	p := &messagesProcessorUpstreamFilter{
		requestHeaders: headers,
		metrics:        mm,
	}
	r := &messagesProcessorRouterFilter{
		eh:                     endpointspec.MessagesEndpointSpec{},
		config:                 &filterapi.RuntimeConfig{},
		logger:                 slog.Default(),
		originalRequestBodyRaw: raw,
		originalRequestBody:    &body,
		originalModel:          body.Model,
	}

	err = p.SetBackend(t.Context(), &filterapi.RuntimeBackend{
		Backend: &filterapi.Backend{
			Name:   "aws-anthropic",
			Schema: filterapi.VersionedAPISchema{Name: filterapi.APISchemaAWSAnthropic, Version: "bedrock-2023-05-31"},
		},
	}, "test-route", r)
	require.NoError(t, err)

	resp, err := p.ProcessRequestHeaders(t.Context(), nil)
	require.NoError(t, err)
	commonRes := resp.Response.(*extprocv3.ProcessingResponse_RequestHeaders).RequestHeaders.Response

	var translatedBody map[string]any
	err = json.Unmarshal(commonRes.BodyMutation.GetBody(), &translatedBody)
	require.NoError(t, err)
	require.Equal(t, "bedrock-2023-05-31", translatedBody["anthropic_version"])
	require.NotContains(t, translatedBody, "model")
	require.NotContains(t, translatedBody, "stream")

	betaValues, ok := translatedBody["anthropic_beta"].([]any)
	require.True(t, ok)
	require.Equal(t, []any{"interleaved-thinking-2025-05-14", "context-1m-2025-08-07"}, betaValues)
}

// Test_chatCompletionProcessorUpstreamFilter_ProcessRequestHeaders_BodyReplaceContract
// locks the contract for when the upstream filter must NOT replace the request
// body: when the translator returns no body, no backend HTTPBodyMutation is
// configured, and forceBodyMutation is false, the upstream filter must emit
// CONTINUE rather than CONTINUE_AND_REPLACE. Issuing CONTINUE_AND_REPLACE with
// the captured original body would clobber any body mutation applied by an
// earlier ext_proc filter in the chain. Header mutations and auth headers
// must still apply on the CONTINUE branch.
//
// The sibling subtest pins the opposite half of the contract: when the
// translator DID emit a body, the upstream filter must continue to issue
// CONTINUE_AND_REPLACE, so a future refactor cannot quietly flip the contract
// back.
func Test_chatCompletionProcessorUpstreamFilter_ProcessRequestHeaders_BodyReplaceContract(t *testing.T) {
	t.Run("no translator body, no mutator, no force -> CONTINUE", func(t *testing.T) {
		someBody := bodyFromModel(t, "some-model", false, nil)
		headers := map[string]string{
			":path":                               "/foo",
			internalapi.ModelNameHeaderKeyDefault: "some-model",
		}
		var expBody openai.ChatCompletionRequest
		require.NoError(t, json.Unmarshal(someBody, &expBody))

		pathRewrite := []internalapi.Header{{":path", "/v1/chat/completions"}}
		mt := &mockTranslator{
			t:                           t,
			expRequestBody:              &expBody,
			retHeaderMutation:           pathRewrite,
			retBodyMutation:             nil,
			expForceRequestBodyMutation: false,
		}
		mm := &mockMetrics{}
		p := &chatCompletionProcessorUpstreamFilter{
			parent: &chatCompletionProcessorRouterFilter{
				config:                 &filterapi.RuntimeConfig{},
				logger:                 slog.Default(),
				originalRequestBodyRaw: someBody,
				originalRequestBody:    &expBody,
				originalModel:          "some-model",
				stream:                 false,
				forceBodyMutation:      false,
			},
			requestHeaders: headers,
			metrics:        mm,
			translator:     mt,
			handler:        &mockBackendAuthHandler{},
			// No-config body mutator: HasMutations() returns false. This mirrors
			// SetBackend's call to bodymutator.NewBodyMutator(nil, ...) when the
			// route has no HTTPBodyMutation.
			bodyMutator: bodymutator.NewBodyMutator(nil, someBody),
		}

		resp, err := p.ProcessRequestHeaders(t.Context(), nil)
		require.NoError(t, err)
		require.NotNil(t, resp)

		commonRes := resp.Response.(*extprocv3.ProcessingResponse_RequestHeaders).RequestHeaders.Response
		require.Equal(t, extprocv3.CommonResponse_CONTINUE, commonRes.Status,
			"must NOT issue CONTINUE_AND_REPLACE when nothing actually needs to mutate the body — that path silently replays the original body and clobbers earlier filters' mutations")
		require.Nil(t, commonRes.BodyMutation, "no body mutation should ride on a CONTINUE response")

		require.NotNil(t, commonRes.HeaderMutation)
		require.Len(t, commonRes.HeaderMutation.SetHeaders, 2,
			"header mutations from the translator (path rewrite) and the auth handler must still apply on the CONTINUE branch")
		require.Equal(t, ":path", commonRes.HeaderMutation.SetHeaders[0].Header.Key)
		require.Equal(t, []byte("/v1/chat/completions"), commonRes.HeaderMutation.SetHeaders[0].Header.RawValue)
		require.Equal(t, "foo", commonRes.HeaderMutation.SetHeaders[1].Header.Key)
		require.Equal(t, "mock-auth-handler", string(commonRes.HeaderMutation.SetHeaders[1].Header.RawValue))

		// No body change -> no content-length restamp.
		// buildRequestHeaderDynamicMetadata returns nil when LogRequestHeaderAttributes is empty.
		require.Nil(t, resp.DynamicMetadata,
			"buildContentLengthDynamicMetadataOnRequest must not be called when the body is not replaced")
	})

	t.Run("translator body present -> CONTINUE_AND_REPLACE", func(t *testing.T) {
		someBody := bodyFromModel(t, "some-model", false, nil)
		headers := map[string]string{
			":path":                               "/foo",
			internalapi.ModelNameHeaderKeyDefault: "some-model",
		}
		var expBody openai.ChatCompletionRequest
		require.NoError(t, json.Unmarshal(someBody, &expBody))

		bodyMut := []byte("translator-emitted body")
		mt := &mockTranslator{
			t:                           t,
			expRequestBody:              &expBody,
			retHeaderMutation:           []internalapi.Header{{":path", "/v1/chat/completions"}},
			retBodyMutation:             bodyMut,
			expForceRequestBodyMutation: false,
		}
		mm := &mockMetrics{}
		p := &chatCompletionProcessorUpstreamFilter{
			parent: &chatCompletionProcessorRouterFilter{
				config:                 &filterapi.RuntimeConfig{},
				logger:                 slog.Default(),
				originalRequestBodyRaw: someBody,
				originalRequestBody:    &expBody,
				originalModel:          "some-model",
				stream:                 false,
				forceBodyMutation:      false,
			},
			requestHeaders: headers,
			metrics:        mm,
			translator:     mt,
			handler:        &mockBackendAuthHandler{},
			bodyMutator:    bodymutator.NewBodyMutator(nil, someBody),
		}

		resp, err := p.ProcessRequestHeaders(t.Context(), nil)
		require.NoError(t, err)
		require.NotNil(t, resp)

		commonRes := resp.Response.(*extprocv3.ProcessingResponse_RequestHeaders).RequestHeaders.Response
		require.Equal(t, extprocv3.CommonResponse_CONTINUE_AND_REPLACE, commonRes.Status,
			"existing CONTINUE_AND_REPLACE behavior must be preserved when the translator produced a body")
		require.Equal(t, bodyMut, commonRes.BodyMutation.GetBody())
	})
}

func Test_chatCompletionProcessorUpstreamFilter_MergeWithTokenLatencyMetadata(t *testing.T) {
	t.Run("empty metadata", func(t *testing.T) {
		mm := &mockMetrics{}
		mt := &mockTranslator{}
		p := &chatCompletionProcessorUpstreamFilter{
			translator: mt,
			metrics:    mm,
			parent: &chatCompletionProcessorRouterFilter{
				logger: slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{})),
				stream: true,
				config: &filterapi.RuntimeConfig{},
			},
		}
		metadata := &structpb.Struct{Fields: map[string]*structpb.Value{}}
		p.mergeWithTokenLatencyMetadata(metadata)

		val, ok := metadata.Fields[internalapi.AIGatewayFilterMetadataNamespace]
		require.True(t, ok)

		inner := val.GetStructValue()
		require.NotNil(t, inner)
		require.Equal(t, 1000.0, inner.Fields["token_latency_ttft"].GetNumberValue())
		require.Equal(t, 500.0, inner.Fields["token_latency_itl"].GetNumberValue())
	})
	t.Run("existing metadata", func(t *testing.T) {
		mm := &mockMetrics{}
		mt := &mockTranslator{}
		p := &chatCompletionProcessorUpstreamFilter{
			translator: mt,
			metrics:    mm,
			parent: &chatCompletionProcessorRouterFilter{
				logger: slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{})),
				stream: true,
				config: &filterapi.RuntimeConfig{},
			},
		}
		existingInner := &structpb.Struct{Fields: map[string]*structpb.Value{
			"tokenCost":        {Kind: &structpb.Value_NumberValue{NumberValue: float64(200)}},
			"inputTokenUsage":  {Kind: &structpb.Value_NumberValue{NumberValue: float64(300)}},
			"outputTokenUsage": {Kind: &structpb.Value_NumberValue{NumberValue: float64(400)}},
		}}
		metadata := &structpb.Struct{Fields: map[string]*structpb.Value{
			internalapi.AIGatewayFilterMetadataNamespace: structpb.NewStructValue(existingInner),
		}}
		p.mergeWithTokenLatencyMetadata(metadata)

		val, ok := metadata.Fields[internalapi.AIGatewayFilterMetadataNamespace]
		require.True(t, ok)
		inner := val.GetStructValue()
		require.NotNil(t, inner)
		require.Equal(t, 1000.0, inner.Fields["token_latency_ttft"].GetNumberValue())
		require.Equal(t, 500.0, inner.Fields["token_latency_itl"].GetNumberValue())
		require.Equal(t, 200.0, inner.Fields["tokenCost"].GetNumberValue())
		require.Equal(t, 300.0, inner.Fields["inputTokenUsage"].GetNumberValue())
		require.Equal(t, 400.0, inner.Fields["outputTokenUsage"].GetNumberValue())
	})
}

func TestChatCompletionsProcessorRouterFilter_ProcessResponseHeaders_ProcessResponseBody(t *testing.T) {
	t.Run("no ok path with passthrough", func(t *testing.T) {
		p := &chatCompletionProcessorRouterFilter{
			span:                nil,
			originalRequestBody: &openai.ChatCompletionRequest{Stream: true},
		}
		_, err := p.ProcessResponseHeaders(t.Context(), nil)
		require.NoError(t, err)
		_, err = p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{EndOfStream: true})
		require.NoError(t, err)
	})
	t.Run("ok path with upstream filter", func(t *testing.T) {
		p := &chatCompletionProcessorRouterFilter{
			span:                nil,
			originalRequestBody: &openai.ChatCompletionRequest{Stream: true},
			upstreamFilter: &chatCompletionProcessorUpstreamFilter{
				translator: &mockTranslator{t: t, expHeaders: map[string]string{}},
				metrics:    &mockMetrics{},
				parent: &chatCompletionProcessorRouterFilter{
					logger: slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{})),
					config: &filterapi.RuntimeConfig{},
				},
			},
		}
		resp, err := p.ProcessResponseHeaders(t.Context(), &corev3.HeaderMap{Headers: []*corev3.HeaderValue{}})
		require.NoError(t, err)
		require.NotNil(t, resp)

		resp, err = p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: []byte("some body")})
		require.NoError(t, err)
		require.NotNil(t, resp)
		re, ok := resp.Response.(*extprocv3.ProcessingResponse_ResponseBody)
		require.True(t, ok)
		require.NotNil(t, re)
		require.NotNil(t, re.ResponseBody)
		require.NotNil(t, re.ResponseBody.Response)
		require.IsType(t, &extprocv3.BodyMutation{}, re.ResponseBody.Response.BodyMutation)
		require.IsType(t, &extprocv3.HeaderMutation{}, re.ResponseBody.Response.HeaderMutation)
	})
}

func TestChatCompletionProcessorRouterFilter_ProcessResponseBody_SpanHandling(t *testing.T) {
	t.Run("passthrough without span", func(t *testing.T) {
		p := &chatCompletionProcessorRouterFilter{
			span:                nil,
			originalRequestBody: &openai.ChatCompletionRequest{Stream: false},
		}
		_, err := p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{EndOfStream: true, Body: []byte("response")})
		require.NoError(t, err)
		// Should not panic when span is nil.
	})

	t.Run("upstream filter span", func(t *testing.T) {
		span := &testotel.MockSpan{}
		mt := &mockTranslator{t: t}
		p := &chatCompletionProcessorRouterFilter{
			originalRequestBody: &openai.ChatCompletionRequest{Stream: true},
			upstreamFilter: &chatCompletionProcessorUpstreamFilter{
				responseHeaders: map[string]string{":status": "200"},
				translator:      mt,
				metrics:         &mockMetrics{},
				parent: &chatCompletionProcessorRouterFilter{
					logger: slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{})),
					config: &filterapi.RuntimeConfig{},
					span:   span,
				},
			},
		}

		finalBody := &extprocv3.HttpBody{EndOfStream: true, Body: []byte("final")}
		mt.expResponseBody = finalBody
		_, err := p.ProcessResponseBody(t.Context(), finalBody)
		require.NoError(t, err)
		require.True(t, span.EndSpanCalled)
	})

	t.Run("upstream filter error with span", func(t *testing.T) {
		span := &testotel.MockSpan{}
		p := &chatCompletionProcessorRouterFilter{
			originalRequestBody: &openai.ChatCompletionRequest{Stream: false},
			upstreamFilter: &chatCompletionProcessorUpstreamFilter{
				responseHeaders: map[string]string{":status": "500"},
				translator:      &mockTranslator{t: t},
				metrics:         &mockMetrics{},
				parent: &chatCompletionProcessorRouterFilter{
					logger: slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{})),
					config: &filterapi.RuntimeConfig{},
					span:   span,
				},
			},
		}

		errorBody := "error response"
		_, err := p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{EndOfStream: true, Body: []byte(errorBody)})
		require.NoError(t, err)
		require.Equal(t, 500, span.ErrorStatus)
		require.Equal(t, errorBody, span.ErrBody)
	})
}

func Test_chatCompletionProcessorUpstreamFilter_SensitiveHeaders_RemoveAndRestore(t *testing.T) {
	headerMutation := filterapi.HTTPHeaderMutation{
		Remove: []string{"authorization", "x-api-key"},
		Set:    []filterapi.HTTPHeader{{Name: "x-new-header", Value: "new-value"}},
	}
	originalHeaders := map[string]string{
		"authorization": "secret",
		"x-api-key":     "key123",
		"other":         "value",
	}
	body := openai.ChatCompletionRequest{Model: "test-model"}
	raw := []byte(`{"model":"test-model"}`)

	t.Run("remove headers", func(t *testing.T) {
		p := &chatCompletionProcessorUpstreamFilter{
			requestHeaders: map[string]string{"authorization": "secret", "x-api-key": "key123", "other": "value"},
			headerMutator:  headermutator.NewHeaderMutator(&headerMutation, originalHeaders),
			metrics:        &mockMetrics{},
			translator:     &mockTranslator{t: t, expForceRequestBodyMutation: true, expRequestBody: &body},
			parent: &chatCompletionProcessorRouterFilter{
				upstreamFilterCount:    2, // simulate retry scenario
				originalRequestBody:    &body,
				originalRequestBodyRaw: raw,
				logger:                 slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{})),
				config:                 &filterapi.RuntimeConfig{},
			},
		}

		resp, err := p.ProcessRequestHeaders(context.Background(), nil)
		require.NoError(t, err)

		headerMutation := resp.Response.(*extprocv3.ProcessingResponse_RequestHeaders).RequestHeaders.Response.HeaderMutation
		require.NotNil(t, headerMutation)
		require.ElementsMatch(t, []string{"authorization", "x-api-key", internalapi.UpstreamHostHeader}, headerMutation.RemoveHeaders)
		// Sensitive headers remain locally for metrics, but will be stripped upstream by Envoy.
		require.Equal(t, "secret", p.requestHeaders["authorization"])
		require.Equal(t, "key123", p.requestHeaders["x-api-key"])
		require.Equal(t, "value", p.requestHeaders["other"])
	})

	t.Run("set headers", func(t *testing.T) {
		// Simulate that sensitive headers were removed and now need to be restored.
		p := &chatCompletionProcessorUpstreamFilter{
			requestHeaders: map[string]string{"other": "value"},
			headerMutator:  headermutator.NewHeaderMutator(&filterapi.HTTPHeaderMutation{Set: headerMutation.Set}, originalHeaders),
			metrics:        &mockMetrics{},
			translator:     &mockTranslator{t: t, expForceRequestBodyMutation: true, expRequestBody: &body},
			parent: &chatCompletionProcessorRouterFilter{
				upstreamFilterCount:    2, // simulate retry scenario
				originalRequestBody:    &body,
				originalRequestBodyRaw: raw,
				logger:                 slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{})),
				config:                 &filterapi.RuntimeConfig{},
			},
		}

		// Call the actual method to trigger restoration logic.
		_, err := p.ProcessRequestHeaders(context.Background(), nil)
		require.NoError(t, err)

		// Now check that sensitive headers are restored.
		require.Equal(t, "secret", p.requestHeaders["authorization"])
		require.Equal(t, "key123", p.requestHeaders["x-api-key"])
		require.Equal(t, "value", p.requestHeaders["other"])

		// Now check the set headers in the mutation.
		require.Equal(t, "new-value", p.requestHeaders["x-new-header"])
	})

	t.Run("restore headers", func(t *testing.T) {
		// Simulate that sensitive headers were removed and now need to be restored.
		p := &chatCompletionProcessorUpstreamFilter{
			requestHeaders: map[string]string{"other": "value"},
			headerMutator:  headermutator.NewHeaderMutator(nil, originalHeaders),
			metrics:        &mockMetrics{},
			translator:     &mockTranslator{t: t, expForceRequestBodyMutation: true, expRequestBody: &body},
			parent: &chatCompletionProcessorRouterFilter{
				upstreamFilterCount:    2, // simulate retry scenario
				originalRequestBody:    &body,
				originalRequestBodyRaw: raw,
				logger:                 slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{})),
				config:                 &filterapi.RuntimeConfig{},
			},
		}

		// Call the actual method to trigger restoration logic.
		_, err := p.ProcessRequestHeaders(context.Background(), nil)
		require.NoError(t, err)

		// Now check that sensitive headers are restored.
		require.Equal(t, "secret", p.requestHeaders["authorization"])
		require.Equal(t, "key123", p.requestHeaders["x-api-key"])
		require.Equal(t, "value", p.requestHeaders["other"])
	})
}

func Test_chatCompletionProcessorUpstreamFilter_ProcessRequestHeaders_SpoofedUpstreamHostStrippedOnRetry(t *testing.T) {
	body := openai.ChatCompletionRequest{Model: "test-model"}
	raw := []byte(`{"model":"test-model"}`)

	p := &chatCompletionProcessorUpstreamFilter{
		// A downstream client spoofed the internal upstream-host header; it must never reach the
		// upstream provider, on a retry same as on the initial request.
		requestHeaders: map[string]string{internalapi.UpstreamHostHeader: "attacker.example.com"},
		metrics:        &mockMetrics{},
		translator:     &mockTranslator{t: t, expForceRequestBodyMutation: true, expRequestBody: &body},
		handler:        &mockBackendAuthHandler{},
		parent: &chatCompletionProcessorRouterFilter{
			upstreamFilterCount:    2, // simulate retry scenario
			originalRequestBody:    &body,
			originalRequestBodyRaw: raw,
			logger:                 slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{})),
			config:                 &filterapi.RuntimeConfig{},
		},
	}
	require.True(t, p.onRetry())

	resp, err := p.ProcessRequestHeaders(context.Background(), nil)
	require.NoError(t, err)

	headerMutation := resp.Response.(*extprocv3.ProcessingResponse_RequestHeaders).RequestHeaders.Response.HeaderMutation
	require.Contains(t, headerMutation.RemoveHeaders, internalapi.UpstreamHostHeader)
	for _, h := range headerMutation.SetHeaders {
		require.NotEqual(t, internalapi.UpstreamHostHeader, h.Header.Key, "spoofed upstream-host header must not be re-set")
	}
}

func Test_ProcessRequestHeaders_SetsRequestModel(t *testing.T) {
	headers := map[string]string{":path": "/v1/chat/completions", internalapi.ModelNameHeaderKeyDefault: "header-model"}
	body := openai.ChatCompletionRequest{Model: "body-model"}
	raw, _ := json.Marshal(body)
	mm := &mockMetrics{}
	p := &chatCompletionProcessorUpstreamFilter{
		requestHeaders: headers,
		metrics:        mm,
		translator:     &mockTranslator{t: t, expRequestBody: &body},
		parent: &chatCompletionProcessorRouterFilter{
			originalRequestBody:    &body,
			originalRequestBodyRaw: raw,
			originalModel:          "body-model",
			logger:                 slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{})),
			config:                 &filterapi.RuntimeConfig{},
		},
	}
	_, _ = p.ProcessRequestHeaders(t.Context(), nil)
	// Should use the override model from the header, as that's what is sent upstream.
	require.Equal(t, "body-model", mm.originalModel)
	require.Equal(t, "header-model", mm.requestModel)
	// Response model is not set until we get actual response
	require.Empty(t, mm.responseModel)
}

// Test_ProcessResponseBody_UsesActualResponseModel verifies that
// the actual response model from the API response is used for metrics, not the request model.
// This is important because OpenAI may return a more specific model version than what was
// requested (e.g., "gpt-5-nano-2025-08-07" instead of "gpt-5-nano"), as described in the
// model virtualization documentation.
func Test_ProcessResponseBody_UsesActualResponseModel(t *testing.T) {
	headers := map[string]string{":path": "/v1/chat/completions"}
	body := openai.ChatCompletionRequest{Model: "gpt-5-nano"}
	raw, _ := json.Marshal(body)
	mm := &mockMetrics{}

	// Create a mock translator that returns token usage with response model
	// Simulating OpenAI's automatic routing where gpt-5-nano routes to gpt-5-nano-2025-08-07
	mt := &mockTranslator{
		t:                t,
		expRequestBody:   &body,
		expHeaders:       map[string]string{":status": "200"},
		retResponseModel: "gpt-5-nano-2025-08-07",
	}
	mt.retUsedToken.SetInputTokens(10)
	mt.retUsedToken.SetOutputTokens(20)

	p := &chatCompletionProcessorUpstreamFilter{
		requestHeaders: headers,
		metrics:        mm,
		translator:     mt,
		parent: &chatCompletionProcessorRouterFilter{
			originalRequestBody:    &body,
			originalRequestBodyRaw: raw,
			logger:                 slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{})),
			config:                 &filterapi.RuntimeConfig{},
			originalModel:          "gpt-5-nano",
		},
	}

	// First process request headers
	_, err := p.ProcessRequestHeaders(t.Context(), nil)
	require.NoError(t, err)

	// Process response headers (required before body)
	responseHeaders := &corev3.HeaderMap{
		Headers: []*corev3.HeaderValue{
			{Key: ":status", Value: "200"},
		},
	}
	_, err = p.ProcessResponseHeaders(t.Context(), responseHeaders)
	require.NoError(t, err)

	// Now process response body (should override with actual response model)
	// Simple response JSON that the translator will parse
	responseBytes := []byte(`{"model":"gpt-5-nano-2025-08-07","choices":[{"message":{"content":"test"}}],"usage":{"prompt_tokens":10,"completion_tokens":20}}`)
	_, err = p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{
		Body:        responseBytes,
		EndOfStream: true,
	})
	require.NoError(t, err)

	// Verify that response model was set from the actual API response
	// Request was for gpt-5-nano but OpenAI returned the versioned gpt-5-nano-2025-08-07
	// In this test, original and request are the same (no override)
	mm.RequireSelectedModel(t, "gpt-5-nano", "gpt-5-nano", "gpt-5-nano-2025-08-07")
	require.Equal(t, 10, mm.inputTokenCount)
	require.Equal(t, 20, mm.outputTokenCount)
	mm.RequireRequestSuccess(t)
}

func TestChatCompletionProcessorUpstreamFilter_ProcessRequestHeaders_WithBodyMutations(t *testing.T) {
	t.Run("body mutations applied correctly", func(t *testing.T) {
		headers := map[string]string{
			":path":         "/v1/chat/completions",
			"x-ai-eg-model": "gpt-4",
		}

		requestBody := &openai.ChatCompletionRequest{
			Model: "gpt-4",
		}
		requestBodyRaw := []byte(`{"model": "gpt-4", "messages": [{"role": "user", "content": "Hello"}], "service_tier": "default", "max_tokens": 1000}`)

		bodyMutations := &filterapi.HTTPBodyMutation{
			Remove: []string{"internal_flag"},
			Set: []filterapi.HTTPBodyField{
				{Path: "service_tier", Value: "\"scale\""},
				{Path: "max_tokens", Value: "2000"},
				{Path: "temperature", Value: "0.8"},
			},
		}

		translator := mockTranslator{
			t:                           t,
			expRequestBody:              requestBody,
			expForceRequestBodyMutation: false,
			retBodyMutation:             requestBodyRaw,
			retErr:                      nil,
		}

		chatMetrics := &mockMetrics{}
		p := &chatCompletionProcessorUpstreamFilter{
			requestHeaders: headers,
			metrics:        chatMetrics,
			handler:        &mockBackendAuthHandler{},
		}

		backend := &filterapi.Backend{
			Name:         "test-backend",
			Schema:       filterapi.VersionedAPISchema{Name: filterapi.APISchemaOpenAI},
			BodyMutation: bodyMutations,
		}

		rp := &chatCompletionProcessorRouterFilter{
			config:                 &filterapi.RuntimeConfig{},
			originalRequestBody:    requestBody,
			originalRequestBodyRaw: requestBodyRaw,
			requestHeaders:         headers,
		}

		err := p.SetBackend(context.Background(), &filterapi.RuntimeBackend{
			Backend: backend,
			Handler: &mockBackendAuthHandler{},
		}, "test-route", rp)
		require.NoError(t, err)

		p.translator = &translator

		require.NotNil(t, p.bodyMutator)

		ctx := context.Background()
		response, err := p.ProcessRequestHeaders(ctx, nil)
		require.NoError(t, err)
		require.NotNil(t, response)

		testBodyMutation := []byte(`{"model": "gpt-4", "messages": [{"role": "user", "content": "Hello"}], "service_tier": "default", "internal_flag": true, "max_tokens": 1000}`)
		mutatedBody, err := p.bodyMutator.Mutate(testBodyMutation)
		require.NoError(t, err)

		var result map[string]interface{}
		err = json.Unmarshal(mutatedBody, &result)
		require.NoError(t, err)

		require.Equal(t, "scale", result["service_tier"])
		require.Equal(t, float64(2000), result["max_tokens"])
		require.Equal(t, 0.8, result["temperature"])
		require.NotContains(t, result, "internal_flag")
		require.Equal(t, "gpt-4", result["model"])
	})

	t.Run("body mutator with retry", func(t *testing.T) {
		headers := map[string]string{":path": "/v1/chat/completions"}
		chatMetrics := &mockMetrics{}

		originalRequestBodyRaw := []byte(`{"model": "gpt-4", "service_tier": "default", "messages": [{"role": "user", "content": "Hello"}]}`)
		requestBody := &openai.ChatCompletionRequest{
			Model: "gpt-4",
		}

		p := &chatCompletionProcessorUpstreamFilter{
			requestHeaders: headers,
			metrics:        chatMetrics,
		}

		bodyMutations := &filterapi.HTTPBodyMutation{
			Set: []filterapi.HTTPBodyField{
				{Path: "service_tier", Value: "\"reserved\""},
				{Path: "temperature", Value: "0.7"},
			},
		}

		backend := &filterapi.Backend{
			Name:         "test-backend",
			Schema:       filterapi.VersionedAPISchema{Name: filterapi.APISchemaOpenAI},
			BodyMutation: bodyMutations,
		}

		rp := &chatCompletionProcessorRouterFilter{
			config:                 &filterapi.RuntimeConfig{},
			originalRequestBody:    requestBody,
			originalRequestBodyRaw: originalRequestBodyRaw,
			requestHeaders:         headers,
			upstreamFilterCount:    2,
		}

		err := p.SetBackend(context.Background(), &filterapi.RuntimeBackend{
			Backend: backend,
			Handler: &mockBackendAuthHandler{},
		}, "test-route", rp)
		require.NoError(t, err)

		require.NotNil(t, p.bodyMutator)
		require.True(t, p.onRetry())

		// Modified body from previous backend attempt - mutations applied to this WITHOUT restoration
		modifiedBody := []byte(`{"model": "gpt-4", "service_tier": "modified", "extra": "field", "messages": [{"role": "user", "content": "Modified"}]}`)
		mutatedBody, err := p.bodyMutator.Mutate(modifiedBody)
		require.NoError(t, err)

		var result map[string]interface{}
		err = json.Unmarshal(mutatedBody, &result)
		require.NoError(t, err)

		// Verify mutations were applied to the modified body (not restored to original)
		require.Equal(t, "reserved", result["service_tier"], "Mutation should set service_tier to reserved")
		require.Equal(t, 0.7, result["temperature"], "Mutation should set temperature to 0.7")
		require.Equal(t, "gpt-4", result["model"], "Model should be preserved from modified body")
		require.Equal(t, "field", result["extra"], "Extra field from modified body should be preserved")

		messages, ok := result["messages"].([]interface{})
		require.True(t, ok)
		require.Len(t, messages, 1)
		firstMessage, ok := messages[0].(map[string]interface{})
		require.True(t, ok)
		require.Equal(t, "Modified", firstMessage["content"], "Message content from modified body should be preserved")
	})

	t.Run("initial streaming request with forceBodyMutation and route body mutations", func(t *testing.T) {
		// This test verifies the bug fix: when forceBodyMutation=true (due to stream_options)
		// but onRetry=false (initial request), route body mutations should be applied to the
		// translated body, NOT restore the original OpenAI body.
		//
		// Bug scenario: Initial streaming Bedrock request with cost config enabled
		// - forceBodyMutation=true (stream_options.include_usage injected)
		// - onRetry=false (initial request, not retry)
		// - Route has body mutations configured
		// Expected: Body mutations applied to Bedrock-translated body
		// Bug behavior: Body mutator incorrectly restored original OpenAI body, erasing translation

		headers := map[string]string{":path": "/v1/chat/completions"}
		chatMetrics := &mockMetrics{}

		// Original OpenAI request body (before translation)
		originalRequestBodyRaw := []byte(`{"model":"bedrock.us.claude-sonnet-4.5","messages":[{"role":"user","content":"Hello"}],"stream":true,"stream_options":{"include_usage":true}}`)
		requestBody := &openai.ChatCompletionRequest{
			Model:  "bedrock.us.claude-sonnet-4.5",
			Stream: true,
			StreamOptions: &openai.StreamOptions{
				IncludeUsage: true,
			},
		}

		// Route-level body mutations to apply
		bodyMutations := &filterapi.HTTPBodyMutation{
			Set: []filterapi.HTTPBodyField{
				{Path: "serviceTier", Value: `{"type": "default"}`},
			},
		}

		// Simulated Bedrock-translated body (different format than OpenAI)
		bedrockTranslatedBody := []byte(`{"messages":[{"role":"user","content":[{"text":"Hello"}]}],"inferenceConfig":{"maxTokens":1000}}`)

		// Mock translator that returns Bedrock format
		translator := mockTranslator{
			t:                           t,
			expRequestBody:              requestBody,
			expForceRequestBodyMutation: true, // Should be true due to stream_options
			retBodyMutation:             bedrockTranslatedBody,
		}

		p := &chatCompletionProcessorUpstreamFilter{
			requestHeaders: headers,
			metrics:        chatMetrics,
			logger:         slog.Default(),
			translator:     &translator,
			handler:        &mockBackendAuthHandler{},
		}

		backend := &filterapi.Backend{
			Name:         "test-bedrock-backend",
			Schema:       filterapi.VersionedAPISchema{Name: filterapi.APISchemaAWSBedrock},
			BodyMutation: bodyMutations,
		}

		rp := &chatCompletionProcessorRouterFilter{
			originalRequestBody:    requestBody,
			originalRequestBodyRaw: originalRequestBodyRaw,
			requestHeaders:         headers,
			upstreamFilterCount:    0,    // Initial request (SetBackend will increment to 1)
			forceBodyMutation:      true, // Set by stream_options injection
			config:                 &filterapi.RuntimeConfig{},
			logger:                 slog.Default(),
		}

		err := p.SetBackend(context.Background(), &filterapi.RuntimeBackend{
			Backend: backend,
			Handler: &mockBackendAuthHandler{},
		}, "test-route", rp)
		require.NoError(t, err)

		// Restore translator after SetBackend
		p.translator = &translator

		require.NotNil(t, p.bodyMutator)
		require.False(t, p.onRetry()) // Initial request, NOT a retry

		ctx := context.Background()
		response, err := p.ProcessRequestHeaders(ctx, nil)
		require.NoError(t, err)
		require.NotNil(t, response)

		// Verify the body mutation was applied to the Bedrock-translated body
		commonRes := response.Response.(*extprocv3.ProcessingResponse_RequestHeaders).RequestHeaders.Response
		mutatedBody := commonRes.BodyMutation.GetBody()
		require.NotNil(t, mutatedBody)

		// Parse the mutated body
		var result map[string]interface{}
		err = json.Unmarshal(mutatedBody, &result)
		require.NoError(t, err)

		// Verify route mutations were applied
		serviceTier, ok := result["serviceTier"].(map[string]interface{})
		require.True(t, ok, "serviceTier should be an object")
		require.Equal(t, "default", serviceTier["type"], "Route body mutation should set serviceTier.type")

		// Verify Bedrock format is preserved (has messages, inferenceConfig)
		require.Contains(t, result, "messages", "Bedrock translation should be preserved")
		require.Contains(t, result, "inferenceConfig", "Bedrock translation should be preserved")

		inferenceConfig, ok := result["inferenceConfig"].(map[string]interface{})
		require.True(t, ok, "inferenceConfig should be an object")
		require.Equal(t, float64(1000), inferenceConfig["maxTokens"], "Original maxTokens from Bedrock translation should be preserved")

		// Verify OpenAI-specific fields are NOT present (confirming translation wasn't erased)
		require.NotContains(t, result, "stream", "OpenAI format should not be present - translation was erased if this fails")
		require.NotContains(t, result, "stream_options", "OpenAI format should not be present - translation was erased if this fails")
	})

	t.Run("body mutation without body restoration", func(t *testing.T) {
		// Tests both first attempt and retry: body mutations are applied to translated body without restoration
		// First attempt: OpenAI format -> Bedrock format with body mutations applied
		// Retry: Mutations applied to modified Bedrock body (not restored to original OpenAI)
		headers := map[string]string{":path": "/v1/chat/completions"}
		chatMetrics := &mockMetrics{}

		originalRequestBodyRaw := []byte(`{"model":"claude-sonnet-4.5","messages":[{"role":"user","content":"Hello"}],"stream":true}`)
		requestBody := &openai.ChatCompletionRequest{
			Model:  "claude-sonnet-4.5",
			Stream: true,
		}

		bodyMutations := &filterapi.HTTPBodyMutation{
			Set: []filterapi.HTTPBodyField{
				{Path: "serviceTier", Value: `{"type": "default"}`},
			},
		}

		bedrockTranslatedBody := []byte(`{"messages":[{"role":"user","content":[{"text":"Hello"}]}],"inferenceConfig":{"temperature":0.7,"maxTokens":1024}}`)

		translator := mockTranslator{
			t:                           t,
			expRequestBody:              requestBody,
			expForceRequestBodyMutation: false,
			retBodyMutation:             bedrockTranslatedBody,
		}

		p := &chatCompletionProcessorUpstreamFilter{
			requestHeaders: headers,
			metrics:        chatMetrics,
			logger:         slog.Default(),
			translator:     &translator,
			handler:        &mockBackendAuthHandler{},
		}

		backend := &filterapi.Backend{
			Name:         "retry-backend",
			Schema:       filterapi.VersionedAPISchema{Name: filterapi.APISchemaAWSBedrock},
			BodyMutation: bodyMutations,
		}

		rp := &chatCompletionProcessorRouterFilter{
			originalRequestBody:    requestBody,
			originalRequestBodyRaw: originalRequestBodyRaw,
			requestHeaders:         headers,
			upstreamFilterCount:    0,
			forceBodyMutation:      false,
			config:                 &filterapi.RuntimeConfig{},
			logger:                 slog.Default(),
		}

		err := p.SetBackend(context.Background(), &filterapi.RuntimeBackend{
			Backend: backend,
			Handler: &mockBackendAuthHandler{},
		}, "test-route", rp)
		require.NoError(t, err)

		p.translator = &translator

		require.NotNil(t, p.bodyMutator)
		require.False(t, p.onRetry())

		// --- First Attempt ---
		ctx := context.Background()
		response, err := p.ProcessRequestHeaders(ctx, nil)
		require.NoError(t, err)
		require.NotNil(t, response)

		commonRes := response.Response.(*extprocv3.ProcessingResponse_RequestHeaders).RequestHeaders.Response
		mutatedBody := commonRes.BodyMutation.GetBody()
		require.NotNil(t, mutatedBody)

		var result map[string]interface{}
		err = json.Unmarshal(mutatedBody, &result)
		require.NoError(t, err)

		// Verify mutations were applied to the translated Bedrock body
		serviceTier, ok := result["serviceTier"].(map[string]interface{})
		require.True(t, ok, "serviceTier should be present after mutation")
		require.Equal(t, "default", serviceTier["type"], "Body mutation should set serviceTier.type to default")

		// Verify other Bedrock fields from translation are preserved
		inferenceConfig, ok := result["inferenceConfig"].(map[string]interface{})
		require.True(t, ok, "inferenceConfig should be present in Bedrock format")
		require.Equal(t, 0.7, inferenceConfig["temperature"], "Temperature from Bedrock translation should be preserved")
		require.Equal(t, float64(1024), inferenceConfig["maxTokens"], "maxTokens from Bedrock translation should be preserved")

		// Verify Bedrock format is maintained (mutations applied to translated body, not original)
		require.NotContains(t, result, "stream", "OpenAI 'stream' field should NOT be present in Bedrock format")
		require.NotContains(t, result, "model", "OpenAI 'model' field should NOT be present in Bedrock format")
		require.Contains(t, result, "messages", "Bedrock 'messages' field should be present")

		// --- Retry Scenario ---
		modifiedBedrockBody := []byte(`{"messages":[{"role":"user","content":[{"text":"Hello"}]}],"inferenceConfig":{"temperature":0.7,"maxTokens":1024},"serviceTier":{"type":"auto"}}`)

		retryTranslator := mockTranslator{
			t:                           t,
			expRequestBody:              requestBody,
			expForceRequestBodyMutation: true,
			retBodyMutation:             modifiedBedrockBody,
		}

		retryBackend := &filterapi.Backend{
			Name:         "retry-backend-2",
			Schema:       filterapi.VersionedAPISchema{Name: filterapi.APISchemaAWSBedrock},
			BodyMutation: bodyMutations, // Use same mutation as first attempt
		}

		// Simulate retry by incrementing upstreamFilterCount
		err = p.SetBackend(context.Background(), &filterapi.RuntimeBackend{
			Backend: retryBackend,
			Handler: &mockBackendAuthHandler{},
		}, "test-route", rp)
		require.NoError(t, err)

		// Restore translator for retry
		p.translator = &retryTranslator

		require.NotNil(t, p.bodyMutator)
		require.True(t, p.onRetry())

		// Process request headers for retry
		retryResponse, err := p.ProcessRequestHeaders(ctx, nil)
		require.NoError(t, err)
		require.NotNil(t, retryResponse)

		// Verify the body mutation was applied to the modified Bedrock body
		retryCommonRes := retryResponse.Response.(*extprocv3.ProcessingResponse_RequestHeaders).RequestHeaders.Response
		retryMutatedBody := retryCommonRes.BodyMutation.GetBody()
		require.NotNil(t, retryMutatedBody)

		var retryResult map[string]interface{}
		err = json.Unmarshal(retryMutatedBody, &retryResult)
		require.NoError(t, err)

		// Verify retry mutations were applied to the modified Bedrock body (NOT restored to original)
		retryServiceTier, ok := retryResult["serviceTier"].(map[string]interface{})
		require.True(t, ok, "serviceTier should be present after retry mutation")
		require.Equal(t, "default", retryServiceTier["type"], "Retry mutation should set serviceTier.type to default")

		retryInferenceConfig, ok := retryResult["inferenceConfig"].(map[string]interface{})
		require.True(t, ok, "inferenceConfig should be present in Bedrock format")
		require.Equal(t, 0.7, retryInferenceConfig["temperature"], "Temperature should be preserved from modified body")
		require.Equal(t, float64(1024), retryInferenceConfig["maxTokens"], "maxTokens should be preserved from modified body")

		// Verify Bedrock format is still maintained (not restored to OpenAI)
		require.NotContains(t, retryResult, "stream", "OpenAI 'stream' field should NOT be present on retry")
		require.NotContains(t, retryResult, "model", "OpenAI 'model' field should NOT be present on retry")
		require.Contains(t, retryResult, "messages", "Bedrock 'messages' field should be present on retry")
	})
}

func Test_buildDynamicMetadata(t *testing.T) {
	t.Run("sets model_name_override from request headers", func(t *testing.T) {
		costs := &metrics.TokenUsage{}
		headers := map[string]string{internalapi.ModelNameHeaderKeyDefault: "gpt-4"}

		md, err := buildDynamicMetadata(nil, []filterapi.RuntimeRequestCost{}, costs, headers, "", "", "")
		require.NoError(t, err)
		require.NotNil(t, md)

		inner := md.Fields[internalapi.AIGatewayFilterMetadataNamespace].GetStructValue()
		require.Equal(t, "gpt-4", inner.Fields["model_name_override"].GetStringValue())
	})

	t.Run("model_name_override reflects actual model after backend override", func(t *testing.T) {
		costs := &metrics.TokenUsage{}
		// After backend override, the header contains the backend-specific model name.
		headers := map[string]string{internalapi.ModelNameHeaderKeyDefault: "us.anthropic.claude-sonnet-4.5-v2"}

		md, err := buildDynamicMetadata(nil, []filterapi.RuntimeRequestCost{}, costs, headers, "default/my-backend", "", "")
		require.NoError(t, err)
		require.NotNil(t, md)

		inner := md.Fields[internalapi.AIGatewayFilterMetadataNamespace].GetStructValue()
		require.Equal(t, "us.anthropic.claude-sonnet-4.5-v2", inner.Fields["model_name_override"].GetStringValue())
	})

	t.Run("sets ai_service_backend_name when provided", func(t *testing.T) {
		costs := &metrics.TokenUsage{}
		headers := map[string]string{internalapi.ModelNameHeaderKeyDefault: "gpt-4"}

		md, err := buildDynamicMetadata(nil, []filterapi.RuntimeRequestCost{}, costs, headers, "ns/backend-a", "", "")
		require.NoError(t, err)
		require.NotNil(t, md)

		inner := md.Fields[internalapi.AIGatewayFilterMetadataNamespace].GetStructValue()
		require.Equal(t, "ns/backend-a", inner.Fields["ai_service_backend_name"].GetStringValue())
		require.Nil(t, inner.Fields["backend_name"], "emitted in the request headers phase instead")
	})

	t.Run("omits ai_service_backend_name when empty", func(t *testing.T) {
		costs := &metrics.TokenUsage{}
		headers := map[string]string{internalapi.ModelNameHeaderKeyDefault: "gpt-4"}

		md, err := buildDynamicMetadata(nil, []filterapi.RuntimeRequestCost{}, costs, headers, "", "", "")
		require.NoError(t, err)
		require.NotNil(t, md)

		inner := md.Fields[internalapi.AIGatewayFilterMetadataNamespace].GetStructValue()
		require.Nil(t, inner.Fields["ai_service_backend_name"])
	})

	t.Run("includes token usage costs alongside model_name_override", func(t *testing.T) {
		config := &filterapi.RuntimeConfig{
			RequestCosts: []filterapi.RuntimeRequestCost{
				{LLMRequestCost: &filterapi.LLMRequestCost{Type: filterapi.LLMRequestCostTypeOutputToken, MetadataKey: "output_tokens"}},
				{LLMRequestCost: &filterapi.LLMRequestCost{Type: filterapi.LLMRequestCostTypeInputToken, MetadataKey: "input_tokens"}},
			},
		}
		costs := &metrics.TokenUsage{}
		costs.SetOutputTokens(100)
		costs.SetInputTokens(50)
		headers := map[string]string{internalapi.ModelNameHeaderKeyDefault: "claude-sonnet"}

		md, err := buildDynamicMetadata(nil, config.RequestCosts, costs, headers, "default/backend", "", "")
		require.NoError(t, err)
		require.NotNil(t, md)

		inner := md.Fields[internalapi.AIGatewayFilterMetadataNamespace].GetStructValue()
		require.Equal(t, "claude-sonnet", inner.Fields["model_name_override"].GetStringValue())
		require.Equal(t, "default/backend", inner.Fields["ai_service_backend_name"].GetStringValue())
		require.Equal(t, float64(100), inner.Fields["output_tokens"].GetNumberValue())
		require.Equal(t, float64(50), inner.Fields["input_tokens"].GetNumberValue())
	})

	t.Run("model_name_override is empty string when header not set", func(t *testing.T) {
		costs := &metrics.TokenUsage{}
		headers := map[string]string{}

		md, err := buildDynamicMetadata(nil, []filterapi.RuntimeRequestCost{}, costs, headers, "", "", "")
		require.NoError(t, err)
		require.NotNil(t, md)

		inner := md.Fields[internalapi.AIGatewayFilterMetadataNamespace].GetStructValue()
		// model_name_override should still be present, just with empty value.
		require.Empty(t, inner.Fields["model_name_override"].GetStringValue())
	})
}

func Test_buildContentLengthDynamicMetadataOnRequest(t *testing.T) {
	// Round lengths are the regression: as numeric metadata Envoy rendered them as "1e+05" etc.,
	// producing an invalid content-length header on the upstream request.
	for _, n := range []int{0, 1, 99_999, 100_000, 100_001, 150_000, 200_000, 1_000_000, 90_896_542} {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			md := buildContentLengthDynamicMetadataOnRequest(n)
			v := md.Fields[internalapi.AIGatewayFilterMetadataNamespace].GetStructValue().Fields["content_length"]
			require.NotNil(t, v)
			_, isString := v.GetKind().(*structpb.Value_StringValue)
			require.True(t, isString, "content_length must be a string so Envoy copies it verbatim, got %T", v.GetKind())
			require.Equal(t, strconv.Itoa(n), v.GetStringValue())
		})
	}
}

func Test_buildBackendDynamicMetadata(t *testing.T) {
	t.Run("empty backend name yields no metadata", func(t *testing.T) {
		require.Nil(t, buildBackendDynamicMetadata("", "gpt-5"))
	})

	t.Run("emits the full per-route rule ref name and the model", func(t *testing.T) {
		name := internalapi.PerRouteRuleRefBackendName("ns", "backend", "route", 0, 1)
		md := buildBackendDynamicMetadata(name, "gpt-5")
		require.NotNil(t, md)
		inner := md.Fields[internalapi.AIGatewayFilterMetadataNamespace].GetStructValue()
		require.Equal(t, name, inner.Fields["backend_name"].GetStringValue())
		require.Equal(t, "gpt-5", inner.Fields["model_name_override"].GetStringValue())
	})

	t.Run("sets an empty model_name_override when there is no model", func(t *testing.T) {
		// An empty value replaces the model of a previous attempt, which omitting the key would keep.
		md := buildBackendDynamicMetadata("ns/backend", "")
		require.NotNil(t, md)
		inner := md.Fields[internalapi.AIGatewayFilterMetadataNamespace].GetStructValue()
		require.Contains(t, inner.Fields, "model_name_override")
		require.Empty(t, inner.Fields["model_name_override"].GetStringValue())
	})
}

func Test_chatCompletionProcessorUpstreamFilter_ProcessRequestHeaders_backendMetadata(t *testing.T) {
	const backendName = "ns/backend/route/route-a/rule/0/ref/1"

	for _, tc := range []struct {
		name            string
		retBodyMutation []byte // drives the CONTINUE vs CONTINUE_AND_REPLACE branch.
	}{
		{name: "body replaced", retBodyMutation: []byte("some body")},
		{name: "body untouched", retBodyMutation: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := bodyFromModel(t, "some-model", false, nil)
			var expBody openai.ChatCompletionRequest
			require.NoError(t, json.Unmarshal(body, &expBody))

			p := &chatCompletionProcessorUpstreamFilter{
				parent: &chatCompletionProcessorRouterFilter{
					config:                 &filterapi.RuntimeConfig{},
					logger:                 slog.Default(),
					originalRequestBodyRaw: body,
					originalRequestBody:    &expBody,
					originalModel:          "some-model",
				},
				// SetBackend has replaced the client's model with the backend's modelNameOverride.
				requestHeaders: map[string]string{internalapi.ModelNameHeaderKeyDefault: "gpt-5"},
				metrics:        &mockMetrics{},
				translator:     &mockTranslator{t: t, expRequestBody: &expBody, retBodyMutation: tc.retBodyMutation},
				backendName:    backendName,
			}

			resp, err := p.ProcessRequestHeaders(t.Context(), nil)
			require.NoError(t, err)
			require.NotNil(t, resp.DynamicMetadata)
			inner := resp.DynamicMetadata.Fields[internalapi.AIGatewayFilterMetadataNamespace].GetStructValue()
			require.Equal(t, backendName, inner.Fields["backend_name"].GetStringValue())
			require.Equal(t, "gpt-5", inner.Fields["model_name_override"].GetStringValue())
		})
	}
}

func Test_mergeDynamicMetadata(t *testing.T) {
	t.Run("nil base returns extra", func(t *testing.T) {
		extra := &structpb.Struct{
			Fields: map[string]*structpb.Value{
				internalapi.AIGatewayFilterMetadataNamespace: structpb.NewStructValue(&structpb.Struct{
					Fields: map[string]*structpb.Value{
						"key1": structpb.NewStringValue("val1"),
					},
				}),
			},
		}
		result := mergeDynamicMetadata(nil, extra)
		require.Equal(t, extra, result)
	})

	t.Run("nil extra returns base", func(t *testing.T) {
		base := &structpb.Struct{
			Fields: map[string]*structpb.Value{
				internalapi.AIGatewayFilterMetadataNamespace: structpb.NewStructValue(&structpb.Struct{
					Fields: map[string]*structpb.Value{
						"key1": structpb.NewStringValue("val1"),
					},
				}),
			},
		}
		result := mergeDynamicMetadata(base, nil)
		require.Equal(t, base, result)
	})

	t.Run("merges extra fields into base", func(t *testing.T) {
		base := &structpb.Struct{
			Fields: map[string]*structpb.Value{
				internalapi.AIGatewayFilterMetadataNamespace: structpb.NewStructValue(&structpb.Struct{
					Fields: map[string]*structpb.Value{
						"backend_name": structpb.NewStringValue("ns/backend"),
					},
				}),
			},
		}
		extra := &structpb.Struct{
			Fields: map[string]*structpb.Value{
				internalapi.AIGatewayFilterMetadataNamespace: structpb.NewStructValue(&structpb.Struct{
					Fields: map[string]*structpb.Value{
						"model_name_override": structpb.NewStringValue("gpt-4"),
					},
				}),
			},
		}
		result := mergeDynamicMetadata(base, extra)
		inner := result.Fields[internalapi.AIGatewayFilterMetadataNamespace].GetStructValue()
		require.Equal(t, "ns/backend", inner.Fields["backend_name"].GetStringValue())
		require.Equal(t, "gpt-4", inner.Fields["model_name_override"].GetStringValue())
	})

	t.Run("extra overwrites existing keys in base", func(t *testing.T) {
		base := &structpb.Struct{
			Fields: map[string]*structpb.Value{
				internalapi.AIGatewayFilterMetadataNamespace: structpb.NewStructValue(&structpb.Struct{
					Fields: map[string]*structpb.Value{
						"key": structpb.NewStringValue("old-value"),
					},
				}),
			},
		}
		extra := &structpb.Struct{
			Fields: map[string]*structpb.Value{
				internalapi.AIGatewayFilterMetadataNamespace: structpb.NewStructValue(&structpb.Struct{
					Fields: map[string]*structpb.Value{
						"key": structpb.NewStringValue("new-value"),
					},
				}),
			},
		}
		result := mergeDynamicMetadata(base, extra)
		inner := result.Fields[internalapi.AIGatewayFilterMetadataNamespace].GetStructValue()
		require.Equal(t, "new-value", inner.Fields["key"].GetStringValue())
	})
}

func buildTestMultipartBody(t *testing.T, fields map[string]string, filename string, fileData []byte) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	for k, v := range fields {
		require.NoError(t, writer.WriteField(k, v))
	}
	if filename != "" && fileData != nil {
		part, err := writer.CreateFormFile("file", filename)
		require.NoError(t, err)
		_, err = part.Write(fileData)
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())
	return buf.Bytes(), writer.FormDataContentType()
}

func Test_transcriptionProcessorRouterFilter_ProcessRequestBody_MultipartDispatch(t *testing.T) {
	body, ct := buildTestMultipartBody(t, map[string]string{
		"model": "whisper-1",
	}, "test.mp3", []byte("fake-audio-data"))

	headers := map[string]string{":path": "/v1/audio/transcriptions", "content-type": ct}
	p := &transcriptionProcessorRouterFilter{
		config:         &filterapi.RuntimeConfig{},
		requestHeaders: headers,
		logger:         slog.Default(),
		tracer:         tracingapi.NoopTracer[openai.TranscriptionRequest, openai.TranscriptionResponse, openai.TranscriptionStreamEvent]{},
	}

	resp, err := p.ProcessRequestBody(t.Context(), &extprocv3.HttpBody{Body: body})
	require.NoError(t, err)
	require.NotNil(t, resp)

	re, ok := resp.Response.(*extprocv3.ProcessingResponse_RequestBody)
	require.True(t, ok)
	require.NotNil(t, re.RequestBody)

	setHeaders := re.RequestBody.GetResponse().GetHeaderMutation().SetHeaders
	require.GreaterOrEqual(t, len(setHeaders), 1)
	require.Equal(t, internalapi.ModelNameHeaderKeyDefault, setHeaders[0].Header.Key)
	require.Equal(t, "whisper-1", string(setHeaders[0].Header.RawValue))
}

func Test_transcriptionProcessorUpstreamFilter_SetBackend_ContentTypeSetter(t *testing.T) {
	contentType := "multipart/form-data; boundary=testboundary"
	headers := map[string]string{":path": "/v1/audio/transcriptions", "content-type": contentType}
	mm := &mockMetrics{}
	p := &transcriptionProcessorUpstreamFilter{
		requestHeaders: headers,
		metrics:        mm,
	}
	r := &transcriptionProcessorRouterFilter{
		requestHeaders: headers,
	}

	err := p.SetBackend(t.Context(), &filterapi.RuntimeBackend{
		Backend: &filterapi.Backend{
			Name:   "transcription-backend",
			Schema: filterapi.VersionedAPISchema{Name: filterapi.APISchemaOpenAI},
		},
	}, "", r)
	require.NoError(t, err)
	require.NotNil(t, p.translator)
	require.NotNil(t, r.upstreamFilter)
}

func TestBuildDynamicMetadata_routeScoped(t *testing.T) {
	hdr := map[string]string{internalapi.ModelNameHeaderKeyDefault: "m"}

	tests := []struct {
		name           string
		requestCosts   []filterapi.RuntimeRequestCost
		inputTokens    uint32
		totalTokens    uint32
		requestHeaders map[string]string
		backendName    string
		routeName      string
		wantCostValues map[string]float64
		wantAbsent     []string
	}{
		{
			name: "route name mismatch key absent",
			requestCosts: []filterapi.RuntimeRequestCost{
				{LLMRequestCost: &filterapi.LLMRequestCost{MetadataKey: "k", RouteName: "ns/other", Type: filterapi.LLMRequestCostTypeInputToken}},
			},
			inputTokens:    10,
			requestHeaders: hdr,
			backendName:    "be",
			routeName:      "ns/this",
			wantAbsent:     []string{"k"},
		},
		{
			name: "two routes same key different route names",
			requestCosts: []filterapi.RuntimeRequestCost{
				{LLMRequestCost: &filterapi.LLMRequestCost{MetadataKey: "billing", RouteName: "ns/free", Type: filterapi.LLMRequestCostTypeTotalToken}},
				{LLMRequestCost: &filterapi.LLMRequestCost{MetadataKey: "billing", RouteName: "ns/paid", Type: filterapi.LLMRequestCostTypeInputToken}},
			},
			inputTokens:    3,
			totalTokens:    99,
			requestHeaders: hdr,
			backendName:    "be",
			routeName:      "ns/paid",
			wantCostValues: map[string]float64{"billing": 3},
		},
		{
			name: "model filter skips non-matching model",
			requestCosts: []filterapi.RuntimeRequestCost{
				{LLMRequestCost: &filterapi.LLMRequestCost{MetadataKey: "quota_cost", RouteName: "ns/r", Type: filterapi.LLMRequestCostTypeInputToken, Model: "claude"}},
				{LLMRequestCost: &filterapi.LLMRequestCost{MetadataKey: "quota_cost", RouteName: "ns/r", Type: filterapi.LLMRequestCostTypeTotalToken, Model: "gpt-4"}},
			},
			inputTokens:    10,
			totalTokens:    25,
			requestHeaders: map[string]string{internalapi.ModelNameHeaderKeyDefault: "gpt-4"},
			backendName:    "be",
			routeName:      "ns/r",
			wantCostValues: map[string]float64{"quota_cost": 25},
		},
		{
			name: "empty model field matches any model",
			requestCosts: []filterapi.RuntimeRequestCost{
				{LLMRequestCost: &filterapi.LLMRequestCost{MetadataKey: "cost", RouteName: "ns/r", Type: filterapi.LLMRequestCostTypeInputToken, Model: ""}},
			},
			inputTokens:    7,
			requestHeaders: map[string]string{internalapi.ModelNameHeaderKeyDefault: "any-model"},
			backendName:    "be",
			routeName:      "ns/r",
			wantCostValues: map[string]float64{"cost": 7},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var tu metrics.TokenUsage
			tu.SetInputTokens(tt.inputTokens)
			tu.SetTotalTokens(tt.totalTokens)

			md, err := buildDynamicMetadata(nil, tt.requestCosts, &tu, tt.requestHeaders, tt.backendName, tt.routeName, "")
			require.NoError(t, err)

			ns := md.Fields[internalapi.AIGatewayFilterMetadataNamespace].GetStructValue().Fields
			for k, want := range tt.wantCostValues {
				require.Equal(t, want, ns[k].GetNumberValue(), "key %q", k)
			}
			for _, k := range tt.wantAbsent {
				_, exists := ns[k]
				require.False(t, exists, "key %q should be absent from metadata", k)
			}
		})
	}
}

// TestBuildDynamicMetadata_GlobalAndRouteScoped tests the two-tier precedence logic
// where route-scoped costs override global costs on a per-metadataKey basis.
func TestBuildDynamicMetadata_GlobalAndRouteScoped(t *testing.T) {
	tests := []struct {
		name           string
		globalCosts    []filterapi.RuntimeGlobalRequestCost
		routeCosts     []filterapi.RuntimeRequestCost
		inputTokens    uint32
		outputTokens   uint32
		totalTokens    uint32
		requestHeaders map[string]string
		backendName    string
		routeName      string
		wantCostValues map[string]float64
		wantAbsent     []string
	}{
		{
			name: "global cost used when no route override",
			globalCosts: []filterapi.RuntimeGlobalRequestCost{
				{GlobalLLMRequestCost: &filterapi.GlobalLLMRequestCost{MetadataKey: "billing_charges", Type: filterapi.LLMRequestCostTypeInputToken}},
			},
			routeCosts:     []filterapi.RuntimeRequestCost{},
			inputTokens:    100,
			requestHeaders: map[string]string{internalapi.ModelNameHeaderKeyDefault: "model"},
			backendName:    "backend",
			routeName:      "ns/standard-route",
			wantCostValues: map[string]float64{"billing_charges": 100},
		},
		{
			name: "route cost overrides global for same metadataKey",
			globalCosts: []filterapi.RuntimeGlobalRequestCost{
				{GlobalLLMRequestCost: &filterapi.GlobalLLMRequestCost{MetadataKey: "billing_charges", Type: filterapi.LLMRequestCostTypeInputToken}},
			},
			routeCosts: []filterapi.RuntimeRequestCost{
				{LLMRequestCost: &filterapi.LLMRequestCost{MetadataKey: "billing_charges", RouteName: "ns/premium-route", Type: filterapi.LLMRequestCostTypeOutputToken}},
			},
			inputTokens:    100,
			outputTokens:   50,
			requestHeaders: map[string]string{internalapi.ModelNameHeaderKeyDefault: "model"},
			backendName:    "backend",
			routeName:      "ns/premium-route",
			wantCostValues: map[string]float64{"billing_charges": 50}, // Route override (output tokens) wins
		},
		{
			name: "global cost used for different route",
			globalCosts: []filterapi.RuntimeGlobalRequestCost{
				{GlobalLLMRequestCost: &filterapi.GlobalLLMRequestCost{MetadataKey: "billing_charges", Type: filterapi.LLMRequestCostTypeInputToken}},
			},
			routeCosts: []filterapi.RuntimeRequestCost{
				{LLMRequestCost: &filterapi.LLMRequestCost{MetadataKey: "billing_charges", RouteName: "ns/premium-route", Type: filterapi.LLMRequestCostTypeOutputToken}},
			},
			inputTokens:    100,
			outputTokens:   50,
			requestHeaders: map[string]string{internalapi.ModelNameHeaderKeyDefault: "model"},
			backendName:    "backend",
			routeName:      "ns/standard-route", // Different route - uses global
			wantCostValues: map[string]float64{"billing_charges": 100},
		},
		{
			name: "multiple keys mixed global and route",
			globalCosts: []filterapi.RuntimeGlobalRequestCost{
				{GlobalLLMRequestCost: &filterapi.GlobalLLMRequestCost{MetadataKey: "billing_charges", Type: filterapi.LLMRequestCostTypeInputToken}},
				{GlobalLLMRequestCost: &filterapi.GlobalLLMRequestCost{MetadataKey: "total_tokens", Type: filterapi.LLMRequestCostTypeTotalToken}},
			},
			routeCosts: []filterapi.RuntimeRequestCost{
				{LLMRequestCost: &filterapi.LLMRequestCost{MetadataKey: "billing_charges", RouteName: "ns/route1", Type: filterapi.LLMRequestCostTypeOutputToken}},
			},
			inputTokens:    100,
			outputTokens:   50,
			totalTokens:    150,
			requestHeaders: map[string]string{internalapi.ModelNameHeaderKeyDefault: "model"},
			backendName:    "backend",
			routeName:      "ns/route1",
			wantCostValues: map[string]float64{
				"billing_charges": 50,  // Route override
				"total_tokens":    150, // Global (no route override)
			},
		},
		{
			name: "route cost for wrong route does not override global",
			globalCosts: []filterapi.RuntimeGlobalRequestCost{
				{GlobalLLMRequestCost: &filterapi.GlobalLLMRequestCost{MetadataKey: "cost", Type: filterapi.LLMRequestCostTypeInputToken}},
			},
			routeCosts: []filterapi.RuntimeRequestCost{
				{LLMRequestCost: &filterapi.LLMRequestCost{MetadataKey: "cost", RouteName: "ns/other-route", Type: filterapi.LLMRequestCostTypeOutputToken}},
			},
			inputTokens:    100,
			outputTokens:   50,
			requestHeaders: map[string]string{internalapi.ModelNameHeaderKeyDefault: "model"},
			backendName:    "backend",
			routeName:      "ns/this-route",
			wantCostValues: map[string]float64{"cost": 100}, // Global wins (route cost is for different route)
		},
		{
			name: "no global or route cost for key means key absent",
			globalCosts: []filterapi.RuntimeGlobalRequestCost{
				{GlobalLLMRequestCost: &filterapi.GlobalLLMRequestCost{MetadataKey: "other_key", Type: filterapi.LLMRequestCostTypeInputToken}},
			},
			routeCosts: []filterapi.RuntimeRequestCost{
				{LLMRequestCost: &filterapi.LLMRequestCost{MetadataKey: "route_key", RouteName: "ns/other-route", Type: filterapi.LLMRequestCostTypeOutputToken}},
			},
			inputTokens:    100,
			requestHeaders: map[string]string{internalapi.ModelNameHeaderKeyDefault: "model"},
			backendName:    "backend",
			routeName:      "ns/this-route",
			wantCostValues: map[string]float64{"other_key": 100},
			wantAbsent:     []string{"missing_key", "route_key"}, // route_key doesn't match route
		},
		{
			name: "CEL expression in global cost",
			globalCosts: []filterapi.RuntimeGlobalRequestCost{
				{
					GlobalLLMRequestCost: &filterapi.GlobalLLMRequestCost{MetadataKey: "custom_cost", Type: filterapi.LLMRequestCostTypeCEL, CEL: "input_tokens + input_tokens + output_tokens"},
					CELProg:              mustCompileCEL(t, "input_tokens + input_tokens + output_tokens"),
				},
			},
			routeCosts:     []filterapi.RuntimeRequestCost{},
			inputTokens:    100,
			outputTokens:   50,
			requestHeaders: map[string]string{internalapi.ModelNameHeaderKeyDefault: "model"},
			backendName:    "backend",
			routeName:      "ns/route1",
			wantCostValues: map[string]float64{"custom_cost": 250}, // 100 + 100 + 50 = 250
		},
		{
			name: "CEL expression in route overrides global",
			globalCosts: []filterapi.RuntimeGlobalRequestCost{
				{
					GlobalLLMRequestCost: &filterapi.GlobalLLMRequestCost{MetadataKey: "custom_cost", Type: filterapi.LLMRequestCostTypeCEL, CEL: "input_tokens + output_tokens"},
					CELProg:              mustCompileCEL(t, "input_tokens + output_tokens"),
				},
			},
			routeCosts: []filterapi.RuntimeRequestCost{
				{
					LLMRequestCost: &filterapi.LLMRequestCost{MetadataKey: "custom_cost", RouteName: "ns/free-route", Type: filterapi.LLMRequestCostTypeCEL, CEL: "0"},
					CELProg:        mustCompileCEL(t, "0"),
				},
			},
			inputTokens:    100,
			outputTokens:   50,
			requestHeaders: map[string]string{internalapi.ModelNameHeaderKeyDefault: "model"},
			backendName:    "backend",
			routeName:      "ns/free-route",
			wantCostValues: map[string]float64{"custom_cost": 0}, // Route CEL overrides global
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var tu metrics.TokenUsage
			tu.SetInputTokens(tt.inputTokens)
			tu.SetOutputTokens(tt.outputTokens)
			tu.SetTotalTokens(tt.totalTokens)

			md, err := buildDynamicMetadata(tt.globalCosts, tt.routeCosts, &tu, tt.requestHeaders, tt.backendName, tt.routeName, "")
			require.NoError(t, err)

			ns := md.Fields[internalapi.AIGatewayFilterMetadataNamespace].GetStructValue().Fields
			for k, want := range tt.wantCostValues {
				require.Equal(t, want, ns[k].GetNumberValue(), "key %q", k)
			}
			for _, k := range tt.wantAbsent {
				_, exists := ns[k]
				require.False(t, exists, "key %q should be absent from metadata", k)
			}
		})
	}
}

// mustCompileCEL is a test helper that compiles a CEL expression or fails the test.
func mustCompileCEL(t *testing.T, expr string) cel.Program {
	t.Helper()
	prog, err := llmcostcel.NewProgram(expr)
	require.NoError(t, err)
	return prog
}

func Test_formatUserFacingErrorJSON(t *testing.T) {
	for _, tc := range []struct {
		name       string
		errorType  string
		statusCode int
		message    string
		want       string
	}{
		{
			name:       "plain message keeps the documented shape",
			errorType:  "BadRequest",
			statusCode: 400,
			message:    "ordinary error",
			want:       `{"type":"error","error":{"type":"BadRequest","code":"400","message":"ordinary error"}}`,
		},
		{
			name:       "quotes in the type and the message",
			errorType:  `Bad"Request`,
			statusCode: 400,
			message:    `message says "hello"`,
			want:       `{"type":"error","error":{"type":"Bad\"Request","code":"400","message":"message says \"hello\""}}`,
		},
		{
			name:       "backslashes",
			errorType:  `Bad\Request`,
			statusCode: 422,
			message:    `path C:\temp`,
			want:       `{"type":"error","error":{"type":"Bad\\Request","code":"422","message":"path C:\\temp"}}`,
		},
		{
			name:       "newline, tab and NUL",
			errorType:  "BadRequest",
			statusCode: 400,
			message:    "line one\nline two\ttab\x00nul",
			want:       `{"type":"error","error":{"type":"BadRequest","code":"400","message":"line one\nline two\ttab\u0000nul"}}`,
		},
		{
			name:       "the malformed temperature message from the transcription path",
			errorType:  "BadRequest",
			statusCode: 400,
			message:    "malformed request: invalid temperature value \"bad\": strconv.ParseFloat: parsing \"bad\": invalid syntax",
			want:       `{"type":"error","error":{"type":"BadRequest","code":"400","message":"malformed request: invalid temperature value \"bad\": strconv.ParseFloat: parsing \"bad\": invalid syntax"}}`,
		},
		{
			name:       "unicode",
			errorType:  "BadRequest",
			statusCode: 422,
			message:    "temperature 雪 🌡️",
			want:       `{"type":"error","error":{"type":"BadRequest","code":"422","message":"temperature 雪 🌡️"}}`,
		},
		{
			name:       "empty strings",
			errorType:  "",
			statusCode: 400,
			message:    "",
			want:       `{"type":"error","error":{"type":"","code":"400","message":""}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := formatUserFacingErrorJSON(tc.errorType, tc.statusCode, tc.message)
			// The decoder behind JSONEq is lenient about raw control bytes in
			// strings, so the exact escaped form is what pins the escaping.
			require.JSONEq(t, tc.want, string(body))
			require.NotContains(t, string(body), "\n", "control bytes must be escaped, not written raw")
			require.NotContains(t, string(body), "\t")
			require.NotContains(t, string(body), "\x00")
		})
	}
}

func Test_createUserFacingErrorResponse(t *testing.T) {
	message := `temperature "bad" at 20°C ☃`
	for _, tc := range []struct {
		statusCode int
		want       typev3.StatusCode
	}{
		{400, typev3.StatusCode_BadRequest},
		{422, typev3.StatusCode_UnprocessableEntity},
	} {
		statusCode := tc.statusCode
		t.Run(strconv.Itoa(statusCode), func(t *testing.T) {
			resp := createUserFacingErrorResponse(statusCode, "BadRequest", message)
			imm := resp.GetImmediateResponse()
			require.NotNil(t, imm)
			require.Equal(t, tc.want, imm.Status.Code)
			require.Equal(t, uint32(codes.InvalidArgument), imm.GetGrpcStatus().GetStatus())

			headers := map[string]string{}
			for _, h := range imm.Headers.SetHeaders {
				headers[h.Header.Key] = string(h.Header.RawValue)
			}
			require.Equal(t, map[string]string{
				"content-type":   "application/json",
				"content-length": strconv.Itoa(len(imm.Body)),
			}, headers)
			require.JSONEq(t, fmt.Sprintf(`{"type":"error","error":{"type":"BadRequest","code":"%d","message":"temperature \"bad\" at 20°C ☃"}}`, statusCode), string(imm.Body))
		})
	}
}

const streamCostRoute = "route-a"

var streamCostRequestBody = []byte(`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"` +
	strings.Repeat("tell me a story ", 64) + `"}]}`)

func streamCostConfig(tb testing.TB) *filterapi.RuntimeConfig {
	prog, err := llmcostcel.NewProgram("input_tokens + 2u * output_tokens")
	require.NoError(tb, err)
	cost := func(typ filterapi.LLMRequestCostType, key string) *filterapi.LLMRequestCost {
		return &filterapi.LLMRequestCost{RouteName: streamCostRoute, Type: typ, MetadataKey: key}
	}
	return &filterapi.RuntimeConfig{RequestCosts: []filterapi.RuntimeRequestCost{
		{LLMRequestCost: cost(filterapi.LLMRequestCostTypeInputToken, "in")},
		{LLMRequestCost: cost(filterapi.LLMRequestCostTypeOutputToken, "out")},
		{LLMRequestCost: cost(filterapi.LLMRequestCostTypeTotalToken, "total")},
		{CELProg: prog, LLMRequestCost: cost(filterapi.LLMRequestCostTypeCEL, "cel")},
	}}
}

func newStreamCostProcessor(tb testing.TB, config *filterapi.RuntimeConfig, stream bool) (*chatCompletionProcessorUpstreamFilter, *mockTranslator) {
	var req openai.ChatCompletionRequest
	require.NoError(tb, json.Unmarshal(streamCostRequestBody, &req))
	tr := &mockTranslator{t: tb, expRequestBody: &req, expHeaders: map[string]string{":status": "200"}}
	return &chatCompletionProcessorUpstreamFilter{
		parent: &chatCompletionProcessorRouterFilter{
			config:                 config,
			logger:                 slog.Default(),
			requestHeaders:         map[string]string{"content-type": "application/json"},
			originalRequestBodyRaw: streamCostRequestBody,
			originalRequestBody:    &req,
			originalModel:          "gpt-4o",
			stream:                 stream,
		},
		requestHeaders: map[string]string{internalapi.ModelNameHeaderKeyDefault: "gpt-4o"},
		metrics:        &mockMetrics{},
		translator:     tr,
		logger:         slog.Default(),
		backendName:    "ns/backend",
		routeName:      streamCostRoute,
	}, tr
}

func openAIDeltaEvent(text string) []byte {
	return []byte(`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"gpt-4o","choices":[{"index":0,"delta":{"content":"` +
		text + `"},"logprobs":null,"finish_reason":null}]}` + "\n\n")
}

func costValues(t *testing.T, md *structpb.Struct) map[string]float64 {
	t.Helper()
	require.NotNil(t, md)
	fields := md.Fields[internalapi.AIGatewayFilterMetadataNamespace].GetStructValue().GetFields()
	values := map[string]float64{}
	for _, key := range []string{"in", "out", "total", "cel"} {
		require.Contains(t, fields, key)
		values[key] = fields[key].GetNumberValue()
	}
	return values
}

func requireCosts(t *testing.T, md *structpb.Struct, in, out float64) {
	t.Helper()
	require.Equal(t, map[string]float64{"in": in, "out": out, "total": in + out, "cel": in + 2*out}, costValues(t, md))
}

func respond200(t *testing.T, p *chatCompletionProcessorUpstreamFilter) {
	t.Helper()
	_, err := p.ProcessResponseHeaders(t.Context(), &corev3.HeaderMap{Headers: []*corev3.HeaderValue{{Key: ":status", RawValue: []byte("200")}}})
	require.NoError(t, err)
}

func TestUpstreamProcessor_StreamCostEstimate(t *testing.T) {
	requestEstimate := float64((len(streamCostRequestBody) + 3) / 4)
	text := strings.Repeat("abcd", 4)
	const tokensPerDelta = 4

	t.Run("request phase charges the request body estimate", func(t *testing.T) {
		p, _ := newStreamCostProcessor(t, streamCostConfig(t), true)
		resp, err := p.ProcessRequestHeaders(t.Context(), nil)
		require.NoError(t, err)
		requireCosts(t, resp.DynamicMetadata, requestEstimate, 0)
		inner := resp.DynamicMetadata.Fields[internalapi.AIGatewayFilterMetadataNamespace].GetStructValue().GetFields()
		require.Equal(t, "ns/backend", inner["backend_name"].GetStringValue())
		require.Equal(t, "gpt-4o", inner["model_name_override"].GetStringValue())
	})

	t.Run("stream ended before usage charges the streamed output", func(t *testing.T) {
		p, _ := newStreamCostProcessor(t, streamCostConfig(t), true)
		resp, err := p.ProcessRequestHeaders(t.Context(), nil)
		require.NoError(t, err)
		last := resp.DynamicMetadata
		respond200(t, p)
		const deltas = 40
		for range deltas {
			res, err := p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: openAIDeltaEvent(text)})
			require.NoError(t, err)
			if res.DynamicMetadata != nil {
				last = res.DynamicMetadata
			}
		}
		streamed := float64(deltas * tokensPerDelta)
		out := costValues(t, last)["out"]
		require.Greater(t, out, streamed-costEstimateStep)
		require.LessOrEqual(t, out, streamed)
		requireCosts(t, last, requestEstimate, out)
	})

	t.Run("metadata is rewritten each time the estimate grows by the step", func(t *testing.T) {
		p, _ := newStreamCostProcessor(t, streamCostConfig(t), true)
		_, err := p.ProcessRequestHeaders(t.Context(), nil)
		require.NoError(t, err)
		respond200(t, p)
		for i := 1; i <= 3*costEstimateStep/tokensPerDelta; i++ {
			res, err := p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: openAIDeltaEvent(text)})
			require.NoError(t, err)
			if streamed := i * tokensPerDelta; streamed%costEstimateStep == 0 {
				requireCosts(t, res.DynamicMetadata, requestEstimate, float64(streamed))
			} else {
				require.Nil(t, res.DynamicMetadata, "delta %d", i)
			}
		}
	})

	t.Run("output reported before any text is a floor until the upstream updates it", func(t *testing.T) {
		p, tr := newStreamCostProcessor(t, streamCostConfig(t), true)
		_, err := p.ProcessRequestHeaders(t.Context(), nil)
		require.NoError(t, err)
		respond200(t, p)
		// Like Anthropic's message_start, which the translator keeps reporting on every chunk.
		tr.retUsedToken = metrics.ExtractTokenUsageFromExplicitCaching(1000, 1, nil, nil)
		res, err := p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: []byte("event: message_start\n\n")})
		require.NoError(t, err)
		requireCosts(t, res.DynamicMetadata, 1000, 1)
		for range 20 {
			res, err = p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: openAIDeltaEvent(text)})
			require.NoError(t, err)
		}
		out := costValues(t, res.DynamicMetadata)["out"]
		require.InEpsilon(t, 20*tokensPerDelta, out, 0.1)
		requireCosts(t, res.DynamicMetadata, 1000, out)

		tr.retUsedToken = metrics.ExtractTokenUsageFromExplicitCaching(1000, 37, nil, nil)
		res, err = p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: []byte("event: message_delta\n\n")})
		require.NoError(t, err)
		requireCosts(t, res.DynamicMetadata, 1000, 37)
	})

	t.Run("terminal usage in the same chunk as the last text is the charge", func(t *testing.T) {
		delta := []byte("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"" + strings.Repeat(" information", 100) + "\"}\n\n")
		completed := []byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":10,\"output_tokens\":100}}}\n\n")
		for _, tc := range []struct {
			name   string
			chunks [][]byte
		}{
			{"together", [][]byte{slices.Concat(delta, completed)}},
			{"flush before the delta", [][]byte{[]byte("event: response.created\n\n"), slices.Concat(delta, completed)}},
			{"flush before the terminal event", [][]byte{delta, completed}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p, tr := newStreamCostProcessor(t, streamCostConfig(t), true)
				_, err := p.ProcessRequestHeaders(t.Context(), nil)
				require.NoError(t, err)
				respond200(t, p)
				var last *structpb.Struct
				for i, chunk := range tc.chunks {
					if i == len(tc.chunks)-1 {
						tr.retUsedToken = metrics.ExtractTokenUsageFromExplicitCaching(10, 100, nil, nil)
						tr.retUsedToken.SetFinal()
					}
					res, err := p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: chunk})
					require.NoError(t, err)
					if res.DynamicMetadata != nil {
						last = res.DynamicMetadata
					}
				}
				requireCosts(t, last, 10, 100)
			})
		}
	})

	t.Run("a Messages stream that reports one output token twice is charged one", func(t *testing.T) {
		p, tr := newStreamCostProcessor(t, streamCostConfig(t), true)
		_, err := p.ProcessRequestHeaders(t.Context(), nil)
		require.NoError(t, err)
		respond200(t, p)
		tr.retUsedToken = metrics.ExtractTokenUsageFromExplicitCaching(10, 1, nil, nil)
		_, err = p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: []byte("event: message_start\n\n")})
		require.NoError(t, err)
		_, err = p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: bytes.Repeat(openAIDeltaEvent(text), 8)})
		require.NoError(t, err)
		tr.retUsedToken.SetFinal()
		res, err := p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: []byte("event: message_delta\n\n")})
		require.NoError(t, err)
		requireCosts(t, res.DynamicMetadata, 10, 1)
	})

	t.Run("upstream error response zeroes the request estimate", func(t *testing.T) {
		p, tr := newStreamCostProcessor(t, streamCostConfig(t), true)
		_, err := p.ProcessRequestHeaders(t.Context(), nil)
		require.NoError(t, err)
		tr.expHeaders = map[string]string{":status": "503"}
		resp, err := p.ProcessResponseHeaders(t.Context(), &corev3.HeaderMap{Headers: []*corev3.HeaderValue{{Key: ":status", RawValue: []byte("503")}}})
		require.NoError(t, err)
		require.Equal(t, map[string]float64{"in": 0, "out": 0, "total": 0, "cel": 0}, costValues(t, resp.DynamicMetadata))
		res, err := p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: []byte("overloaded"), EndOfStream: true})
		require.NoError(t, err)
		require.Nil(t, res.DynamicMetadata)
	})

	t.Run("upstream error response zeroes a CEL cost undefined at zero usage", func(t *testing.T) {
		config := streamCostConfig(t)
		prog, err := llmcostcel.NewProgram("model == 'gpt-4o' ? 1000u * total_tokens / input_tokens : 0u")
		require.NoError(t, err)
		config.RequestCosts[3].CELProg = prog
		p, tr := newStreamCostProcessor(t, config, true)
		_, err = p.ProcessRequestHeaders(t.Context(), nil)
		require.NoError(t, err)
		tr.expHeaders = map[string]string{":status": "503"}
		resp, err := p.ProcessResponseHeaders(t.Context(), &corev3.HeaderMap{Headers: []*corev3.HeaderValue{{Key: ":status", RawValue: []byte("503")}}})
		require.NoError(t, err)
		require.Equal(t, map[string]float64{"in": 0, "out": 0, "total": 0, "cel": 0}, costValues(t, resp.DynamicMetadata))
	})

	t.Run("in-stream error publishes the final charge", func(t *testing.T) {
		manyDeltas := bytes.Repeat(openAIDeltaEvent(text), 2*costEstimateStep/tokensPerDelta)
		for _, tc := range []struct {
			name   string
			before [][]byte
			batch  []byte
			zeroed bool
			minOut float64
		}{
			{name: "first event", zeroed: true},
			{name: "after a textless event", before: [][]byte{[]byte("event: ping\ndata: {\"type\":\"ping\"}\n\n")}, zeroed: true},
			{name: "after streamed text", before: [][]byte{openAIDeltaEvent(text)}, minOut: tokensPerDelta},
			{name: "text in the same batch", batch: openAIDeltaEvent(text), minOut: tokensPerDelta},
			{name: "more than a step of text in the same batch", batch: manyDeltas, minOut: 2 * costEstimateStep},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p, tr := newStreamCostProcessor(t, streamCostConfig(t), true)
				_, err := p.ProcessRequestHeaders(t.Context(), nil)
				require.NoError(t, err)
				respond200(t, p)
				for _, b := range tc.before {
					_, err = p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: b})
					require.NoError(t, err)
				}
				tr.retErr = &translator.StreamOverloadedError{Err: errors.New("overloaded")}
				tr.retBodyMutation = slices.Concat(tc.batch, []byte("event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\"}}\n\n"))
				res, err := p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: []byte("event: error\n\n")})
				require.NoError(t, err)
				if tc.zeroed {
					require.Equal(t, map[string]float64{"in": 0, "out": 0, "total": 0, "cel": 0}, costValues(t, res.DynamicMetadata))
				} else {
					out := costValues(t, res.DynamicMetadata)["out"]
					require.GreaterOrEqual(t, out, tc.minOut)
					requireCosts(t, res.DynamicMetadata, requestEstimate, out)
				}
			})
		}
	})

	t.Run("a retry answered locally zeroes the earlier attempt's request estimate", func(t *testing.T) {
		first, _ := newStreamCostProcessor(t, streamCostConfig(t), true)
		first.parent.upstreamFilterCount = 1
		resp, err := first.ProcessRequestHeaders(t.Context(), nil)
		require.NoError(t, err)
		require.NotZero(t, costValues(t, resp.DynamicMetadata)["in"])

		// Only the router sees the final response, so the 5xx of the first attempt never drops its estimate.
		retry, _ := newStreamCostProcessor(t, streamCostConfig(t), true)
		retry.parent = first.parent
		retry.parent.upstreamFilterCount = 2
		retry.unsupportedBackendErr = errors.New("unsupported")
		resp, err = retry.ProcessRequestHeaders(t.Context(), nil)
		require.NoError(t, err)
		require.NotNil(t, resp.GetImmediateResponse())
		require.Equal(t, map[string]float64{"in": 0, "out": 0, "total": 0, "cel": 0}, costValues(t, resp.DynamicMetadata))
	})

	t.Run("a cost keyed content_length does not replace the request body length", func(t *testing.T) {
		config := streamCostConfig(t)
		config.RequestCosts[1].MetadataKey = "content_length"
		p, tr := newStreamCostProcessor(t, config, true)
		tr.retBodyMutation = []byte(`{"model":"gpt-4o"}`)
		resp, err := p.ProcessRequestHeaders(t.Context(), nil)
		require.NoError(t, err)
		inner := resp.DynamicMetadata.Fields[internalapi.AIGatewayFilterMetadataNamespace].GetStructValue().GetFields()
		require.Equal(t, strconv.Itoa(len(tr.retBodyMutation)), inner["content_length"].GetStringValue())
	})

	t.Run("a retry whose estimate cannot be evaluated replaces the previous attempt", func(t *testing.T) {
		config := streamCostConfig(t)
		prog, err := llmcostcel.NewProgram("backend == 'ns/b' ? total_tokens / output_tokens : total_tokens")
		require.NoError(t, err)
		config.RequestCosts[0].Type, config.RequestCosts[0].CELProg = filterapi.LLMRequestCostTypeCEL, prog
		p, _ := newStreamCostProcessor(t, config, true)
		p.backendName = "ns/b"
		resp, err := p.ProcessRequestHeaders(t.Context(), nil)
		require.NoError(t, err)
		requireCosts(t, resp.DynamicMetadata, 0, 0)
		inner := resp.DynamicMetadata.Fields[internalapi.AIGatewayFilterMetadataNamespace].GetStructValue().GetFields()
		require.Equal(t, "ns/b", inner["ai_service_backend_name"].GetStringValue())
	})

	t.Run("multipart request is not estimated", func(t *testing.T) {
		p, _ := newStreamCostProcessor(t, streamCostConfig(t), false)
		p.parent.requestHeaders["content-type"] = "multipart/form-data; boundary=x"
		resp, err := p.ProcessRequestHeaders(t.Context(), nil)
		require.NoError(t, err)
		require.NotContains(t, resp.DynamicMetadata.Fields[internalapi.AIGatewayFilterMetadataNamespace].GetStructValue().GetFields(), "in")
	})

	t.Run("no cost rules", func(t *testing.T) {
		p, _ := newStreamCostProcessor(t, &filterapi.RuntimeConfig{}, true)
		resp, err := p.ProcessRequestHeaders(t.Context(), nil)
		require.NoError(t, err)
		inner := resp.DynamicMetadata.Fields[internalapi.AIGatewayFilterMetadataNamespace].GetStructValue().GetFields()
		require.Contains(t, inner, "model_name_override")
		require.Nil(t, p.estimate)
		respond200(t, p)
		for range 3 * costEstimateStep {
			res, err := p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: openAIDeltaEvent(text)})
			require.NoError(t, err)
			require.Nil(t, res.DynamicMetadata)
		}
	})
}

func TestUpstreamProcessor_StreamCostEstimate_CompletedMetadataUnchanged(t *testing.T) {
	usage := metrics.ExtractTokenUsageFromExplicitCaching(12, 34, ptr(int64(1000)), ptr(int64(200)))
	type chunk struct {
		body  []byte
		usage metrics.TokenUsage
		eos   bool
	}
	var deltas []chunk
	for range 100 {
		deltas = append(deltas, chunk{body: openAIDeltaEvent("some streamed text")})
	}
	done := chunk{body: []byte("data: [DONE]\n\n"), eos: true}

	for _, tc := range []struct {
		name    string
		stream  bool
		chunks  []chunk
		in, out float64
	}{
		{
			name: "streaming", stream: true, in: 1212, out: 34,
			chunks: append(append([]chunk{}, deltas...), chunk{body: []byte(`data: {"usage":{}}` + "\n\n"), usage: usage}, done),
		},
		{name: "streaming without usage", stream: true, chunks: append(append([]chunk{}, deltas...), done)},
		{name: "non-streaming", stream: false, in: 1212, out: 34, chunks: []chunk{{body: []byte(`{"choices":[]}`), usage: usage, eos: true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Without cost rules at request time, the request phase emits what it did before estimates.
			run := func(estimate bool) []*structpb.Struct {
				config := streamCostConfig(t)
				p, tr := newStreamCostProcessor(t, config, tc.stream)
				if !estimate {
					p.parent.config = &filterapi.RuntimeConfig{}
				}
				resp, err := p.ProcessRequestHeaders(t.Context(), nil)
				require.NoError(t, err)
				p.parent.config = config
				emitted := []*structpb.Struct{resp.DynamicMetadata}
				respond200(t, p)
				for _, c := range tc.chunks {
					tr.retUsedToken = c.usage
					tr.retResponseModel = "gpt-4o-2024-08-06"
					res, err := p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: c.body, EndOfStream: c.eos})
					require.NoError(t, err)
					emitted = append(emitted, res.DynamicMetadata)
				}
				return emitted
			}
			fold := func(emitted []*structpb.Struct) *structpb.Struct {
				acc := &structpb.Struct{Fields: map[string]*structpb.Value{}}
				for _, md := range emitted {
					if md != nil {
						acc = mergeDynamicMetadata(acc, proto.Clone(md).(*structpb.Struct))
					}
				}
				return acc
			}

			want, got := run(false), run(true)
			for i := range len(tc.chunks) {
				if tc.chunks[i].usage.IsZero() && !tc.chunks[i].eos {
					continue
				}
				require.True(t, proto.Equal(want[i+1], got[i+1]), "chunk %d:\nwant %v\ngot  %v", i, want[i+1], got[i+1])
			}
			require.True(t, proto.Equal(fold(want), fold(got)), "want %v\ngot  %v", fold(want), fold(got))
			requireCosts(t, got[len(got)-1], tc.in, tc.out)
		})
	}
}

func ptr[T any](v T) *T { return &v }

func Test_newCostEstimate_inlineBinaryIsNotInput(t *testing.T) {
	const prefix, suffix = `{"messages":[{"role":"user","content":[{"type":"text","text":"what is this"},{"x":"`, `"}]}]}`
	envelope := len(prefix) + len(suffix)
	payload := strings.Repeat("iVBORw0K", 512*1024)
	for _, tc := range []struct {
		name, value string
		want        int
	}{
		{name: "raw base64", value: payload + "==", want: envelope},
		{name: "data URL", value: "data:image/png;base64," + payload, want: envelope},
		{name: "escaped slashes", value: `data:image\/png;base64,` + strings.Repeat(`iVBOR\/0K`, 1024), want: envelope},
		{name: "url-safe alphabet", value: strings.Repeat("iV-ORw_K", 1024), want: envelope},
		{name: "escaped plus sign", value: strings.Repeat(`iVBOR\u002B0K`, 1024), want: envelope},
		{name: "wrapped lines", value: strings.Repeat(`iVBORw0K\n`, 1024), want: envelope},
		{name: "wrapped lines, unicode escapes", value: strings.Repeat(`iVBORw0K\u000d\u000a`, 1024), want: envelope},
		{name: "prose with escaped spaces", value: strings.Repeat(`tell\u0020me\u0020a\u0020story\u0020`, 1024), want: envelope + 36*1024},
		{name: "escaped non-Latin prose", value: strings.Repeat(`\u4e2d\u6587`, 1024), want: envelope + 12*1024},
		{name: "prose", value: strings.Repeat("tell me a story ", 1024), want: envelope + 16*1024},
		{name: "short identifier", value: "call_abc123", want: envelope + 11},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newCostEstimate([]byte(prefix+tc.value+suffix), &openai.ChatCompletionRequest{})
			require.Equal(t, estimatedTokens(tc.want), e.inputTokens)
		})
	}
}

// decodingTranslator counts the text itself, as a translator of a binary stream does.
type decodingTranslator struct {
	*mockTranslator
	textBytes int
}

func (d *decodingTranslator) StreamedTextBytes() int { return d.textBytes }

func TestUpstreamProcessor_StreamCostEstimate_decodedText(t *testing.T) {
	p, tr := newStreamCostProcessor(t, streamCostConfig(t), true)
	_, err := p.ProcessRequestHeaders(t.Context(), nil)
	require.NoError(t, err)
	respond200(t, p)
	dec := &decodingTranslator{mockTranslator: tr}
	p.translator = dec
	input := float64(estimatedTokens(len(streamCostRequestBody)))
	frame := &extprocv3.HttpBody{Body: []byte{0, 0, 0, 1}}

	dec.textBytes = 4096
	res, err := p.ProcessResponseBody(t.Context(), frame)
	require.NoError(t, err)
	requireCosts(t, res.DynamicMetadata, input, 1024)

	dec.textBytes = 8192
	res, err = p.ProcessResponseBody(t.Context(), frame)
	require.NoError(t, err)
	requireCosts(t, res.DynamicMetadata, input, 2048)

	tr.retUsedToken = metrics.ExtractTokenUsageFromExplicitCaching(10, 7, nil, nil)
	res, err = p.ProcessResponseBody(t.Context(), frame)
	require.NoError(t, err)
	requireCosts(t, res.DynamicMetadata, 10, 7)
}

func TestUpstreamProcessor_StreamCostEstimate_failureWithoutUsage(t *testing.T) {
	failed := &extprocv3.HttpBody{Body: []byte("event: response.failed\ndata: {\"type\":\"response.failed\"}\n\n")}
	input := float64(estimatedTokens(len(streamCostRequestBody)))

	t.Run("before any output charges nothing", func(t *testing.T) {
		p, tr := newStreamCostProcessor(t, streamCostConfig(t), true)
		_, err := p.ProcessRequestHeaders(t.Context(), nil)
		require.NoError(t, err)
		respond200(t, p)
		tr.retUsedToken.SetFinal()
		res, err := p.ProcessResponseBody(t.Context(), failed)
		require.NoError(t, err)
		requireCosts(t, res.DynamicMetadata, 0, 0)
	})

	t.Run("after output keeps the streamed estimate", func(t *testing.T) {
		p, tr := newStreamCostProcessor(t, streamCostConfig(t), true)
		_, err := p.ProcessRequestHeaders(t.Context(), nil)
		require.NoError(t, err)
		respond200(t, p)
		res, err := p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: openAIDeltaEvent(strings.Repeat("abcd", 100))})
		require.NoError(t, err)
		requireCosts(t, res.DynamicMetadata, input, 100)
		tr.retUsedToken.SetFinal()
		res, err = p.ProcessResponseBody(t.Context(), failed)
		require.NoError(t, err)
		require.Nil(t, res.DynamicMetadata, "the estimate already written must stay")
	})
}

func TestUpstreamProcessor_StreamCostEstimate_realMessagesTerminalUsage(t *testing.T) {
	p, _ := newStreamCostProcessor(t, streamCostConfig(t), true)
	_, err := p.ProcessRequestHeaders(t.Context(), nil)
	require.NoError(t, err)
	respond200(t, p)
	tr := translator.NewAnthropicToAnthropicTranslator("", "")
	_, _, err = tr.RequestBody(nil, &anthropicschema.MessagesRequest{Model: "claude", Stream: true}, false)
	require.NoError(t, err)

	var usage metrics.TokenUsage
	for _, chunk := range []string{
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude\",\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n",
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Hello there\"}}\n\n",
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n",
	} {
		_, _, got, _, rerr := tr.ResponseBody(nil, strings.NewReader(chunk), false, nil)
		require.NoError(t, rerr)
		usage.Override(got)
		p.estimate.observe(&usage, []byte(chunk))
	}
	charged, _ := p.estimate.charge(usage)
	out, _ := charged.OutputTokens()
	require.Equal(t, uint32(1), out)
}

func Test_streamedTextBytes(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want int
	}{
		{name: "chat completions delta", in: string(openAIDeltaEvent("Hello")), want: 5},
		{name: "chat completions role and tool call", in: `data: {"choices":[{"delta":{"role":"assistant","content":null,"tool_calls":[{"function":{"name":"f","arguments":"{\"a\":1}"}}]}}]}` + "\n\n", want: 9},
		{name: "messages text and thinking deltas", in: "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Hi there\"}}\n\nevent: content_block_delta\ndata: {\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"hmm\"}}\n\n", want: 11},
		{name: "messages signature is not text", in: `data: {"delta":{"type":"signature_delta","signature":"EqQBCgIYAhIM"}}` + "\n\n", want: 0},
		{name: "responses delta", in: `data: {"type":"response.output_text.delta","item_id":"msg_1","delta":"Hey"}` + "\n\n", want: 3},
		{name: "escaped quotes stay inside the value", in: `data: {"delta":{"content":"say \"text\":\"x\" \\"}}` + "\n\n", want: 21},
		{name: "whitespace around the colon", in: `data: {"content" : "abc"}` + "\n", want: 3},
		{name: "keys as values are not keys", in: `data: {"type":"content","x":["text","delta"]}` + "\n", want: 0},
		{name: "ends inside a value", in: `data: {"delta":{"content":"abcdef`, want: 6},
		{name: "empty", in: "", want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, streamedTextBytes([]byte(tc.in)))
		})
	}
}

func Test_costEstimate_sampledChunkCompletesTheCarriedLine(t *testing.T) {
	event := openAIDeltaEvent(strings.Repeat("abcd", 4))
	half := len(event) / 2
	var none metrics.TokenUsage
	e := &costEstimate{}
	for range costEstimateSampleInterval - 2 {
		e.observe(&none, event)
	}
	e.observe(&none, event[:half])
	e.observe(&none, append(slices.Clone(event[half:]), event...))
	require.Equal(t, uint32(48), e.sampledText)
}

func Test_costEstimate_textlessFirstChunkDoesNotLowerTheEstimate(t *testing.T) {
	var none metrics.TokenUsage
	e := &costEstimate{}
	e.observe(&none, []byte("data: "+`{"type":"message_start","message":{"id":"msg_1","role":"assistant","model":"m","usage":{"input_tokens":0}}}`+strings.Repeat(" ", 140)+"\n\n"))
	for range 272 {
		e.observe(&none, openAIDeltaEvent("abcde"))
	}
	require.InEpsilon(t, 340, e.outputTokens(), 0.02)
}

func Test_costEstimate_textAfterTextlessChunksIsCounted(t *testing.T) {
	var none metrics.TokenUsage
	e := &costEstimate{}
	for range costEstimateSampleInterval {
		e.observe(&none, []byte("event: ping\ndata: {\"type\":\"ping\"}\n\n"))
	}
	for range costEstimateSampleInterval - 1 {
		e.observe(&none, openAIDeltaEvent("abcd"))
	}
	require.Equal(t, uint32(costEstimateSampleInterval-1), e.outputTokens())
}

// An empty delta never reaches the estimate step, so "below step" is the per-chunk cost alone.
func BenchmarkUpstreamProcessor_ProcessResponseBody_streamChunk(b *testing.B) {
	for _, bc := range []struct {
		name       string
		text       string
		translator bool
	}{
		{name: "mock/below step", text: ""},
		{name: "mock/one token per chunk", text: "word"},
		{name: "openai/below step", text: "", translator: true},
		{name: "openai/one token per chunk", text: "word", translator: true},
	} {
		b.Run(bc.name, func(b *testing.B) {
			p, _ := newStreamCostProcessor(b, streamCostConfig(b), true)
			if bc.translator {
				tr, err := p.parent.eh.GetTranslator(filterapi.VersionedAPISchema{Name: filterapi.APISchemaOpenAI}, "")
				require.NoError(b, err)
				p.translator = tr
			}
			_, err := p.ProcessRequestHeaders(b.Context(), nil)
			require.NoError(b, err)
			p.responseHeaders = map[string]string{":status": "200"}
			body := &extprocv3.HttpBody{Body: openAIDeltaEvent(bc.text)}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := p.ProcessResponseBody(b.Context(), body); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func reportedOutput(n uint32) *metrics.TokenUsage {
	var u metrics.TokenUsage
	u.SetOutputTokens(n)
	return &u
}

func Test_costEstimate_finalUsageCoalescedWithFirstText(t *testing.T) {
	usage := []byte(`data: {"id":"c","choices":[],"usage":{"completion_tokens":100}}` + "\n\n")
	t.Run("usage after the text is final", func(t *testing.T) {
		e := &costEstimate{}
		e.observe(reportedOutput(100), append(openAIDeltaEvent(strings.Repeat("abcd", 300)), usage...))
		require.True(t, e.outputReported)
		got, _ := e.charge(*reportedOutput(100))
		out, _ := got.OutputTokens()
		require.Equal(t, uint32(100), out)
	})
	t.Run("usage before the text is a floor", func(t *testing.T) {
		e := &costEstimate{}
		start := []byte(`data: {"type":"message_start","message":{"usage":{"input_tokens":5,"output_tokens":1}}}` + "\n\n")
		e.observe(reportedOutput(1), append(start, openAIDeltaEvent(strings.Repeat("abcd", 300))...))
		require.False(t, e.outputReported)
	})
}

func Test_costEstimate_ignoresCumulativeResponsesSnapshots(t *testing.T) {
	var none metrics.TokenUsage
	e := &costEstimate{}
	text := strings.Repeat("abcd", 64)
	for range 31 {
		e.observe(&none, []byte("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\""+text+"\"}\n\n"))
	}
	before := e.outputTokens()
	all := strings.Repeat(text, 31)
	for _, name := range []string{"response.output_text.done", "response.content_part.done", "response.output_item.done"} {
		e.observe(&none, []byte("event: "+name+"\ndata: {\"type\":\""+name+"\",\"text\":\""+all+"\"}\n\n"))
	}
	require.Equal(t, before, e.outputTokens())
}

func Test_costEstimate_textAfterAChunkBoundaryInsideAnEvent(t *testing.T) {
	var none metrics.TokenUsage
	e := &costEstimate{}
	for range 100 {
		e.observe(&none, []byte(`data: {"id":"c","choices":[{"index":0,"delta":{`))
		e.observe(&none, []byte(`"content":"`+strings.Repeat("abcd", 64)+`"},"finish_reason":null}]}`+"\n\n"))
	}
	require.InEpsilon(t, 6400, e.outputTokens(), 0.1)
}

func Test_costEstimate_ignoresOpaqueAnthropicBlobs(t *testing.T) {
	var none metrics.TokenUsage
	e := &costEstimate{}
	for range 20 {
		e.observe(&none, []byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\""+strings.Repeat("abcd", 64)+"\"}}\n\n"))
	}
	before := e.outputTokens()
	blob := strings.Repeat("EqQB", 4096)
	e.observe(&none, []byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\""+blob+"\"}}\n\n"))
	e.observe(&none, []byte("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"redacted_thinking\",\"data\":\""+blob+"\"}}\n\n"))
	require.InEpsilon(t, before, e.outputTokens(), 0.02)
}

func Test_costEstimate_echoedPromptIsNotOutput(t *testing.T) {
	body := []byte(`{"model":"m","prompt":"` + strings.Repeat("abc ", 1024) + `","stream":true}`)
	for _, tc := range []struct {
		name       string
		req        any
		wantOutput bool
	}{
		{name: "completions with echo", req: &openai.CompletionRequest{Echo: true}},
		{name: "completions", req: &openai.CompletionRequest{}, wantOutput: true},
		{name: "chat completions", req: &openai.ChatCompletionRequest{}, wantOutput: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newCostEstimate(body, tc.req)
			var none metrics.TokenUsage
			for range 20 {
				e.observe(&none, []byte(`data: {"id":"c","object":"text_completion","choices":[{"index":0,"text":"`+strings.Repeat("abcd", 64)+`"}]}`+"\n\n"))
			}
			got, _ := e.charge(none)
			out, _ := got.OutputTokens()
			require.Equal(t, tc.wantOutput, out > 0)
			in, _ := got.InputTokens()
			require.Equal(t, estimatedTokens(len(body)), in)
		})
	}
}

func Test_upstreamProcessor_ProcessRequestHeaders_RequestHeadersRemover(t *testing.T) {
	removed := []string{"x-amz-security-token", "x-amz-content-sha256"}
	for _, tc := range []struct {
		name          string
		remover       bool
		authHeaders   []internalapi.Header
		wantRemoved   []string
		wantNotRemove []string
		wantSet       map[string]string
	}{
		{
			name:        "auth sets nothing",
			remover:     true,
			wantRemoved: removed,
		},
		{
			name:          "auth sets a listed header",
			remover:       true,
			authHeaders:   []internalapi.Header{{"X-Amz-Security-Token", "gw-token"}},
			wantRemoved:   []string{"x-amz-content-sha256"},
			wantNotRemove: []string{"x-amz-security-token"},
			wantSet:       map[string]string{"X-Amz-Security-Token": "gw-token"},
		},
		{
			name:          "translator without the interface",
			wantNotRemove: removed,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := openai.ChatCompletionRequest{Model: "m"}
			var tr translator.OpenAIChatCompletionTranslator = &mockTranslator{t: t, expRequestBody: &body}
			if tc.remover {
				tr = &mockRemovingTranslator{mockTranslator: tr.(*mockTranslator), removed: removed}
			}
			p := &chatCompletionProcessorUpstreamFilter{
				requestHeaders: map[string]string{},
				metrics:        &mockMetrics{},
				translator:     tr,
				handler:        &mockBackendAuthHandlerHeaders{headers: tc.authHeaders},
				parent: &chatCompletionProcessorRouterFilter{
					originalRequestBody:    &body,
					originalRequestBodyRaw: []byte(`{"model":"m"}`),
					logger:                 slog.New(slog.DiscardHandler),
					config:                 &filterapi.RuntimeConfig{},
				},
			}
			resp, err := p.ProcessRequestHeaders(t.Context(), nil)
			require.NoError(t, err)
			hm := resp.Response.(*extprocv3.ProcessingResponse_RequestHeaders).RequestHeaders.Response.HeaderMutation
			requireHeaderMutation(t, hm, tc.wantRemoved, tc.wantNotRemove, tc.wantSet)
			if !tc.remover {
				require.Equal(t, []string{internalapi.UpstreamHostHeader}, hm.RemoveHeaders)
			}
		})
	}
}

func requireHeaderMutation(t *testing.T, hm *extprocv3.HeaderMutation, wantRemoved, wantNotRemoved []string, wantSet map[string]string) {
	t.Helper()
	lower := make([]string, 0, len(hm.RemoveHeaders))
	for _, h := range hm.RemoveHeaders {
		lower = append(lower, strings.ToLower(h))
	}
	for _, name := range wantRemoved {
		require.Contains(t, lower, name)
	}
	for _, name := range wantNotRemoved {
		require.NotContains(t, lower, name)
	}
	set := map[string]string{}
	for _, h := range hm.SetHeaders {
		set[h.Header.Key] = string(h.Header.RawValue)
	}
	for k, v := range wantSet {
		require.Equal(t, v, set[k])
	}
}

// On a retry the client's own AWS session token must not reach the upstream, even though the
// header mutator restores original client headers into the set list.
func Test_upstreamProcessor_ProcessRequestHeaders_RetryDoesNotRestoreClientAWSToken(t *testing.T) {
	removed := []string{"x-amz-security-token", "x-amz-content-sha256"}
	body := openai.ChatCompletionRequest{Model: "m"}
	var tr translator.OpenAIChatCompletionTranslator = &mockRemovingTranslator{
		mockTranslator: &mockTranslator{t: t, expRequestBody: &body, expForceRequestBodyMutation: true}, removed: removed,
	}
	p := &chatCompletionProcessorUpstreamFilter{
		requestHeaders: map[string]string{},
		metrics:        &mockMetrics{},
		translator:     tr,
		handler:        &mockBackendAuthHandlerHeaders{},
		headerMutator: headermutator.NewHeaderMutator(nil, map[string]string{
			"x-amz-security-token": "client-session-token",
		}),
		parent: &chatCompletionProcessorRouterFilter{
			originalRequestBody:    &body,
			originalRequestBodyRaw: []byte(`{"model":"m"}`),
			logger:                 slog.New(slog.DiscardHandler),
			config:                 &filterapi.RuntimeConfig{},
			upstreamFilterCount:    2,
		},
	}
	resp, err := p.ProcessRequestHeaders(t.Context(), nil)
	require.NoError(t, err)
	hm := resp.Response.(*extprocv3.ProcessingResponse_RequestHeaders).RequestHeaders.Response.HeaderMutation
	requireHeaderMutation(t, hm, []string{"x-amz-security-token"}, nil, nil)
	for _, h := range hm.SetHeaders {
		require.NotEqual(t, "x-amz-security-token", strings.ToLower(h.Header.Key), "client token restored on retry")
	}
}

// A value the route sets explicitly is the gateway's own, so it stays even though the client header is dropped.
func Test_upstreamProcessor_ProcessRequestHeaders_RouteSetTokenIsKept(t *testing.T) {
	removed := []string{"x-amz-security-token", "x-amz-content-sha256"}
	body := openai.ChatCompletionRequest{Model: "m"}
	var tr translator.OpenAIChatCompletionTranslator = &mockRemovingTranslator{
		mockTranslator: &mockTranslator{t: t, expRequestBody: &body, expForceRequestBodyMutation: true}, removed: removed,
	}
	p := &chatCompletionProcessorUpstreamFilter{
		requestHeaders: map[string]string{},
		metrics:        &mockMetrics{},
		translator:     tr,
		handler:        &mockBackendAuthHandlerHeaders{},
		headerMutator: headermutator.NewHeaderMutator(
			&filterapi.HTTPHeaderMutation{Set: []filterapi.HTTPHeader{{Name: "x-amz-security-token", Value: "route-token"}}},
			map[string]string{"x-amz-security-token": "client-session-token"},
		),
		parent: &chatCompletionProcessorRouterFilter{
			originalRequestBody:    &body,
			originalRequestBodyRaw: []byte(`{"model":"m"}`),
			logger:                 slog.New(slog.DiscardHandler),
			config:                 &filterapi.RuntimeConfig{},
			upstreamFilterCount:    2,
		},
	}
	resp, err := p.ProcessRequestHeaders(t.Context(), nil)
	require.NoError(t, err)
	hm := resp.Response.(*extprocv3.ProcessingResponse_RequestHeaders).RequestHeaders.Response.HeaderMutation
	set := map[string]string{}
	for _, h := range hm.SetHeaders {
		set[strings.ToLower(h.Header.Key)] = string(h.Header.RawValue)
	}
	require.Equal(t, "route-token", set["x-amz-security-token"])
	for _, h := range hm.RemoveHeaders {
		require.NotEqual(t, "x-amz-security-token", strings.ToLower(h))
	}
}

func Test_chatCompletionProcessorUpstreamFilter_ProcessResponseHeaders_headerOnlyError(t *testing.T) {
	headers := func(length string) *corev3.HeaderMap {
		return &corev3.HeaderMap{Headers: []*corev3.HeaderValue{{Key: ":status", Value: "429"}, {Key: "content-length", Value: length}}}
	}
	t.Run("content-length 0 gets the translated error body", func(t *testing.T) {
		mm, span := &mockMetrics{}, &mockChatCompletionSpan{}
		p := &chatCompletionProcessorUpstreamFilter{
			translator: &mockTranslator{t: t, expHeaders: map[string]string{":status": "429", "content-length": "0"}, retBodyMutation: []byte(`{"error":"empty"}`)},
			metrics:    mm,
			parent:     &chatCompletionProcessorRouterFilter{span: span},
		}
		res, err := p.ProcessResponseHeaders(t.Context(), headers("0"))
		require.NoError(t, err)
		common := res.GetResponseHeaders().GetResponse()
		require.JSONEq(t, `{"error":"empty"}`, string(common.GetBodyMutation().GetBody()))
		require.Equal(t, extprocv3.CommonResponse_CONTINUE_AND_REPLACE, common.GetStatus())
		mm.RequireRequestFailure(t)
		require.Equal(t, 1, span.endedOnErrorCount)
		require.Equal(t, 429, span.errorStatusCode)
	})
	t.Run("content-length 0 drops the upstream encoding of the replaced body", func(t *testing.T) {
		p := &chatCompletionProcessorUpstreamFilter{
			translator: &mockTranslator{t: t, expHeaders: map[string]string{":status": "429", "content-length": "0", "content-encoding": "gzip"}, retBodyMutation: []byte(`{"error":"empty"}`)},
			metrics:    &mockMetrics{},
			parent:     &chatCompletionProcessorRouterFilter{},
		}
		h := headers("0")
		h.Headers = append(h.Headers, &corev3.HeaderValue{Key: "content-encoding", Value: "gzip"})
		res, err := p.ProcessResponseHeaders(t.Context(), h)
		require.NoError(t, err)
		require.Contains(t, res.GetResponseHeaders().GetResponse().GetHeaderMutation().GetRemoveHeaders(), "content-encoding")
	})
	t.Run("content-length 0 zeroes the request estimate", func(t *testing.T) {
		p, tr := newStreamCostProcessor(t, streamCostConfig(t), true)
		_, err := p.ProcessRequestHeaders(t.Context(), nil)
		require.NoError(t, err)
		tr.expHeaders = map[string]string{":status": "429", "content-length": "0"}
		tr.retBodyMutation = []byte(`{"error":"empty"}`)
		res, err := p.ProcessResponseHeaders(t.Context(), headers("0"))
		require.NoError(t, err)
		require.Equal(t, map[string]float64{"in": 0, "out": 0, "total": 0, "cel": 0}, costValues(t, res.DynamicMetadata))
	})
	t.Run("an error with a payload is left to the body callback", func(t *testing.T) {
		mm := &mockMetrics{}
		p := &chatCompletionProcessorUpstreamFilter{
			translator: &mockTranslator{t: t, expHeaders: map[string]string{":status": "429", "content-length": "12"}, retBodyMutation: []byte("unused")},
			metrics:    mm,
			parent:     &chatCompletionProcessorRouterFilter{},
		}
		res, err := p.ProcessResponseHeaders(t.Context(), headers("12"))
		require.NoError(t, err)
		require.Nil(t, res.GetResponseHeaders().GetResponse().GetBodyMutation())
		mm.RequireRequestNotCompleted(t)
	})
}
