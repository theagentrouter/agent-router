// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extproc

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/envoyproxy/ai-gateway/internal/endpointspec"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/metrics"
	"github.com/envoyproxy/ai-gateway/internal/tracing/tracingapi"
)

// The tests in this file change the configuration under a running server, as a route change on a live gateway does:
// Envoy gets the new route from Envoy Gateway, while this filter reads the new filter config from the mounted bundle
// on its own schedule. For a few seconds the two can disagree on the backend names.

const (
	configChangeTestPath  = "/v1/chat/completions"
	configChangeTestRoute = "default/chat"
	// configChangeTestCosts prices the requests on the test route by their total tokens.
	configChangeTestCosts = "llmRequestCosts:\n- metadataKey: tokens\n  routeName: " + configChangeTestRoute + "\n  type: TotalToken\n"
	// configChangeTestRequestBody is a streamed request that does not ask for usage.
	configChangeTestRequestBody = `{"model":"some-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	// configChangeTestRequestBodyWithUsage is configChangeTestRequestBody changed to ask for usage.
	configChangeTestRequestBodyWithUsage = `{"model":"some-model","stream":true,"messages":[{"role":"user","content":"hi"}],"stream_options":{"include_usage":true}}`
	// configChangeTestResponseBody is a streamed response whose last chunk has the usage, 7 tokens in total.
	configChangeTestResponseBody = "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\n" +
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":4,\"total_tokens\":7}}\n\n" +
		"data: [DONE]\n\n"
	// configChangeTestBedrockResponseBody is an AWS Bedrock Converse response with 7 tokens in total.
	configChangeTestBedrockResponseBody = `{"output":{"message":{"role":"assistant","content":[{"text":"hello"}]}},` +
		`"stopReason":"end_turn","usage":{"inputTokens":3,"outputTokens":4,"totalTokens":7}}`
)

var (
	configChangeTestBackend0 = internalapi.PerRouteRuleRefBackendName("default", "chat", "chat", 0, 0)
	configChangeTestBackend1 = internalapi.PerRouteRuleRefBackendName("default", "chat", "chat", 0, 1)
)

// configChangeTestProcessor is the upstream filter's processor. It records the backend it is given.
type configChangeTestProcessor struct {
	passThroughProcessor
	backend string
}

// SetBackend implements [Processor.SetBackend].
func (p *configChangeTestProcessor) SetBackend(_ context.Context, b *filterapi.RuntimeBackend, _ string, _ Processor) error {
	p.backend = b.Backend.Name
	return nil
}

// configChangeTestStream sends the server the given requests, then ends the stream, and records the responses.
type configChangeTestStream struct {
	grpc.ServerStream
	ctx  context.Context
	reqs []*extprocv3.ProcessingRequest
	sent []*extprocv3.ProcessingResponse
}

// Context implements [extprocv3.ExternalProcessor_ProcessServer].
func (s *configChangeTestStream) Context() context.Context { return s.ctx }

// Recv implements [extprocv3.ExternalProcessor_ProcessServer].
func (s *configChangeTestStream) Recv() (*extprocv3.ProcessingRequest, error) {
	if len(s.reqs) == 0 {
		return nil, io.EOF
	}
	req := s.reqs[0]
	s.reqs = s.reqs[1:]
	return req, nil
}

// Send implements [extprocv3.ExternalProcessor_ProcessServer].
func (s *configChangeTestStream) Send(resp *extprocv3.ProcessingResponse) error {
	s.sent = append(s.sent, resp)
	return nil
}

// writeConfigChangeTestBundle writes a one-part filter config bundle with the given backends into dir, and sets the
// modification time of its files to mtime.
func writeConfigChangeTestBundle(t *testing.T, dir string, mtime time.Time, backends ...string) {
	t.Helper()
	writeConfigChangeTestBundleWithCosts(t, dir, mtime, "", backends...)
}

// writeConfigChangeTestBundleWithCosts is writeConfigChangeTestBundle for a config that also has costs, its request
// cost lists in YAML.
func writeConfigChangeTestBundleWithCosts(t *testing.T, dir string, mtime time.Time, costs string, backends ...string) {
	t.Helper()
	var cfg strings.Builder
	cfg.WriteString("version: dev\n" + costs + "backends:\n")
	for _, b := range backends {
		cfg.WriteString("- name: " + b + "\n  schema:\n    name: OpenAI\n")
	}
	writeConfigChangeTestConfig(t, dir, mtime, cfg.String())
}

// writeConfigChangeTestConfig writes the filter config cfg, in YAML, as a one-part bundle in dir.
func writeConfigChangeTestConfig(t *testing.T, dir string, mtime time.Time, cfg string) {
	t.Helper()
	raw := []byte(cfg)
	part := filepath.Join(dir, "parts", "000")
	require.NoError(t, os.MkdirAll(filepath.Dir(part), 0o700))
	require.NoError(t, os.WriteFile(part, raw, 0o600))
	idx, err := filterapi.MarshalConfigBundleIndex(&filterapi.ConfigBundleIndex{
		Checksum: filterapi.ConfigBundleChecksum(raw),
		Parts:    []filterapi.ConfigBundlePart{{Name: "part-000", Path: "parts/000"}},
	})
	require.NoError(t, err)
	// The index goes into place only once both files have mtime, so that a watcher never sees it with another one.
	staged := filepath.Join(dir, "parts", filterapi.ConfigBundleIndexFileName)
	require.NoError(t, os.WriteFile(staged, idx, 0o600))
	for _, f := range []string{part, staged} {
		require.NoError(t, os.Chtimes(f, mtime, mtime))
	}
	require.NoError(t, os.Rename(staged, filepath.Join(dir, filterapi.ConfigBundleIndexFileName)))
}

// newConfigChangeTestServer starts a server that loads its config from a bundle in dir with the ext-proc's own
// watcher, and registers a router filter request whose upstream filter request the test then sends. The watcher
// ticks once an hour, so a bundle the test writes later is not loaded by a tick.
func newConfigChangeTestServer(t *testing.T, dir string, backends ...string) (*Server, *configChangeTestProcessor) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := NewServer(logger, false)
	require.NoError(t, err)
	upstream := &configChangeTestProcessor{}
	s.Register(configChangeTestPath, func(_ *filterapi.RuntimeConfig, _ map[string]string, _ *slog.Logger, isUpstreamFilter bool, _ bool) (Processor, error) {
		if isUpstreamFilter {
			return upstream, nil
		}
		return passThroughProcessor{}, nil
	})
	writeConfigChangeTestBundle(t, dir, time.Now(), backends...)
	require.NoError(t, filterapi.StartConfigBundleWatcher(t.Context(), dir, s, logger, time.Hour))
	s.routerProcessorsPerReqID["req-1"] = passThroughProcessor{}
	return s, upstream
}

// configChangeTestUpstreamRequest is the request headers message from the upstream ext_proc filter after Envoy
// picked the given backend.
func configChangeTestUpstreamRequest(backend string) *extprocv3.ProcessingRequest {
	return &extprocv3.ProcessingRequest{
		Attributes: map[string]*structpb.Struct{"envoy.filters.http.ext_proc": {Fields: map[string]*structpb.Value{
			internalapi.XDSUpstreamHostMetadataBackendNamePath: structpb.NewStringValue(backend),
			internalapi.XDSRouteMetadataRouteNamePath:          structpb.NewStringValue(configChangeTestRoute),
		}}},
		Request: &extprocv3.ProcessingRequest_RequestHeaders{RequestHeaders: &extprocv3.HttpHeaders{
			Headers: &corev3.HeaderMap{Headers: []*corev3.HeaderValue{
				{Key: originalPathHeader, Value: configChangeTestPath},
				{Key: internalReqIDHeader, Value: "req-1"},
			}},
		}},
	}
}

// Envoy already routes to a backend that was just added to the route. The controller has written the bundle that
// has it, but the watcher has not loaded that bundle yet.
func TestServer_requestForBackendAddedBeforeConfigLoad(t *testing.T) {
	dir := t.TempDir()
	s, upstream := newConfigChangeTestServer(t, dir, configChangeTestBackend0)
	writeConfigChangeTestBundle(t, dir, time.Now().Add(time.Minute), configChangeTestBackend0, configChangeTestBackend1)

	stream := &configChangeTestStream{ctx: t.Context(), reqs: []*extprocv3.ProcessingRequest{
		configChangeTestUpstreamRequest(configChangeTestBackend1),
	}}
	err := s.Process(stream)
	require.NoError(t, err, "the stream ended with an error, which Envoy turns into HTTP 500 for the client")
	require.Equal(t, configChangeTestBackend1, upstream.backend)
	require.Len(t, stream.sent, 1)
}

// The loaded config does not have the backend Envoy routes to, and the bundle on disk does not either: the
// filter has loaded a change that Envoy has not applied yet, or the reverse with the bundle not yet on disk.
func TestServer_requestForBackendNotInConfig(t *testing.T) {
	dir := t.TempDir()
	s, upstream := newConfigChangeTestServer(t, dir, configChangeTestBackend0)

	stream := &configChangeTestStream{ctx: t.Context(), reqs: []*extprocv3.ProcessingRequest{
		configChangeTestUpstreamRequest(configChangeTestBackend1),
	}}
	err := s.Process(stream)
	require.Equal(t, codes.Unavailable, status.Code(err), "stream error: %v", err)
	require.Len(t, stream.sent, 1, "without an immediate response, Envoy answers the client with HTTP 500")
	ir := stream.sent[0].GetImmediateResponse()
	require.NotNil(t, ir, "sent: %v", stream.sent[0])
	require.Equal(t, typev3.StatusCode_ServiceUnavailable, ir.GetStatus().GetCode())
	require.Equal(t, uint32(codes.Unavailable), ir.GetGrpcStatus().GetStatus())
	require.Empty(t, upstream.backend)
}

// requestWithConfigChange sends a streamed chat completion request through the router filter of a server whose
// config has costsBefore. Envoy then routes it to a backend that only the bundle on disk has, which has costsAfter.
// It returns the upstream filter's answer to the request headers and the metadata the response body was priced with.
func requestWithConfigChange(t *testing.T, costsBefore, costsAfter string) (*extprocv3.CommonResponse, *structpb.Struct) {
	t.Helper()
	dir := t.TempDir()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := NewServer(logger, false)
	require.NoError(t, err)
	s.Register(configChangeTestPath, NewFactory(&mockMetricsFactory{}, tracingapi.NoopChatCompletionTracer{},
		endpointspec.ChatCompletionsEndpointSpec{}))
	writeConfigChangeTestBundleWithCosts(t, dir, time.Now(), costsBefore, configChangeTestBackend0)
	require.NoError(t, filterapi.StartConfigBundleWatcher(t.Context(), dir, s, logger, time.Hour))

	router, err := s.processorForPath(map[string]string{":path": configChangeTestPath}, false, logger)
	require.NoError(t, err)
	_, err = router.ProcessRequestBody(t.Context(), &extprocv3.HttpBody{Body: []byte(configChangeTestRequestBody), EndOfStream: true})
	require.NoError(t, err)
	s.routerProcessorsPerReqID["req-1"] = router

	writeConfigChangeTestBundleWithCosts(t, dir, time.Now().Add(time.Minute), costsAfter,
		configChangeTestBackend0, configChangeTestBackend1)
	stream := &configChangeTestStream{ctx: t.Context(), reqs: []*extprocv3.ProcessingRequest{
		configChangeTestUpstreamRequest(configChangeTestBackend1),
	}}
	require.NoError(t, s.Process(stream))
	require.Len(t, stream.sent, 1)

	_, err = router.ProcessResponseHeaders(t.Context(), &corev3.HeaderMap{Headers: []*corev3.HeaderValue{{Key: ":status", Value: "200"}}})
	require.NoError(t, err)
	resp, err := router.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: []byte(configChangeTestResponseBody), EndOfStream: true})
	require.NoError(t, err)
	return stream.sent[0].GetRequestHeaders().GetResponse(), resp.GetDynamicMetadata()
}

// configChangeTestBedrockConfig is a config that prices the test route and has backend 0, an AWS Bedrock backend.
var configChangeTestBedrockConfig = "version: dev\n" + configChangeTestCosts +
	"backends:\n- name: " + configChangeTestBackend0 + "\n  schema:\n    name: AWSBedrock\n"

// configChangeTestAttempt sends the upstream filter's stream for one attempt of the request, which Envoy routed to the
// given backend, and returns what the server sent on it.
func configChangeTestAttempt(ctx context.Context, s *Server, backend string) ([]*extprocv3.ProcessingResponse, error) {
	stream := &configChangeTestStream{ctx: ctx, reqs: []*extprocv3.ProcessingRequest{
		configChangeTestUpstreamRequest(backend),
	}}
	err := s.Process(stream)
	return stream.sent, err
}

// attemptMetricsFactory implements [metrics.Factory] and keeps the metrics of each attempt, in order.
type attemptMetricsFactory struct{ attempts []*mockMetrics }

// NewMetrics implements [metrics.Factory.NewMetrics].
func (f *attemptMetricsFactory) NewMetrics() metrics.Metrics {
	m := &mockMetrics{}
	f.attempts = append(f.attempts, m)
	return m
}

// newBedrockTest starts a server with configChangeTestBedrockConfig in dir and sends it a request up to the point where
// Envoy picks a backend. It returns the server, the request's router processor, its span and the metrics of its attempts.
func newBedrockTest(t *testing.T, dir string) (*Server, Processor, *mockChatCompletionSpan, *attemptMetricsFactory) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := NewServer(logger, false)
	require.NoError(t, err)
	attempts := &attemptMetricsFactory{}
	s.Register(configChangeTestPath, NewFactory(attempts, tracingapi.NoopChatCompletionTracer{},
		endpointspec.ChatCompletionsEndpointSpec{}))
	writeConfigChangeTestConfig(t, dir, time.Now(), configChangeTestBedrockConfig)
	require.NoError(t, filterapi.StartConfigBundleWatcher(t.Context(), dir, s, logger, time.Hour))

	router, err := s.processorForPath(map[string]string{":path": configChangeTestPath}, false, logger)
	require.NoError(t, err)
	_, err = router.ProcessRequestBody(t.Context(), &extprocv3.HttpBody{
		Body: []byte(`{"model":"some-model","messages":[{"role":"user","content":"hi"}]}`), EndOfStream: true,
	})
	require.NoError(t, err)
	s.routerProcessorsPerReqID["req-1"] = router
	span := &mockChatCompletionSpan{}
	router.(*chatCompletionProcessorRouterFilter).span = span
	return s, router, span, attempts
}

// Envoy sends a request to a backend that neither the loaded config nor the bundle on disk has, on the first attempt or
// on a retry after an attempt that went to an AWS Bedrock backend. On the retry, the router's response path still uses
// the first attempt's upstream filter, which must pass the gateway's 503 through instead of translating it as a Bedrock
// error. The completion is recorded for the attempt that failed, and the span ends, once the reply reaches the response
// path.
func TestServer_replyForBackendNotInConfig(t *testing.T) {
	for _, tc := range []struct {
		name    string
		earlier []string
	}{
		{name: "first attempt"},
		{name: "retry after bedrock", earlier: []string{configChangeTestBackend0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, router, span, recorded := newBedrockTest(t, t.TempDir())
			for _, backend := range tc.earlier {
				_, err := configChangeTestAttempt(t.Context(), s, backend)
				require.NoError(t, err)
			}
			sent, err := configChangeTestAttempt(t.Context(), s, configChangeTestBackend1)
			require.Equal(t, codes.Unavailable, status.Code(err))
			require.Len(t, sent, 1)
			reply := sent[0].GetImmediateResponse().GetBody()
			require.NotEmpty(t, reply)
			require.Equal(t, mockChatCompletionSpan{}, *span, "Envoy can still send another attempt")
			require.Len(t, recorded.attempts, len(tc.earlier)+1)
			for _, m := range recorded.attempts {
				m.RequireRequestNotCompleted(t)
			}

			_, err = router.ProcessResponseHeaders(t.Context(), &corev3.HeaderMap{Headers: []*corev3.HeaderValue{
				{Key: ":status", Value: "503"}, {Key: "content-type", Value: "application/json"},
			}})
			require.NoError(t, err)
			resp, err := router.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: reply, EndOfStream: true})
			require.NoError(t, err)
			require.Nil(t, resp.GetResponseBody().GetResponse().GetBodyMutation(), "the 503 must reach the client as the gateway wrote it")
			require.Equal(t, mockChatCompletionSpan{endedOnErrorCount: 1, errorStatusCode: 503, errorBody: reply}, *span)
			failed := recorded.attempts[len(tc.earlier)]
			failed.RequireRequestFailure(t)
			failed.RequireSelectedModel(t, "some-model", "some-model", "")
			require.False(t, failed.requestStart.IsZero())
			for _, m := range recorded.attempts[:len(tc.earlier)] {
				m.RequireRequestNotCompleted(t)
			}
		})
	}
}

// The first and the last attempt of a request go to an AWS Bedrock backend, and the one between them to a backend that is
// not in the loaded config. The response to the last attempt comes from Bedrock, so it is translated and priced, ends the
// span and is the only completion, whatever became of the attempt before it.
func TestServer_bedrockAttemptAfterRetryForBackendNotInConfig(t *testing.T) {
	for _, tc := range []struct {
		name string
		// newBackends are the backends that the reload for the retry adds to the config, in YAML.
		newBackends string
		// canceled is whether Envoy cancels the retry during the reload, for example on a shorter per-try timeout.
		canceled bool
	}{
		{name: "canceled during a reload that does not find the backend", canceled: true},
		{
			// Without the cancel, the server would answer 422: a Cohere backend does not support this endpoint.
			name:        "canceled during a reload that finds the backend",
			newBackends: "- name: " + configChangeTestBackend1 + "\n  schema:\n    name: Cohere\n",
			canceled:    true,
		},
		// Envoy canceled the retry too late for the server to see it, or it retries the 503.
		{name: "answered with 503"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			s, router, span, recorded := newBedrockTest(t, dir)
			_, err := configChangeTestAttempt(t.Context(), s, configChangeTestBackend0)
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			reload := s.reloadConfig
			s.SetConfigReloader(func(ctx context.Context) error {
				// The bundle changes only now, so that the retry always has to wait for a reload.
				writeConfigChangeTestConfig(t, dir, time.Now().Add(time.Minute), configChangeTestBedrockConfig+tc.newBackends)
				if tc.canceled {
					defer cancel()
				}
				return reload(ctx)
			})
			retrySent, retryErr := configChangeTestAttempt(ctx, s, configChangeTestBackend1)

			_, err = configChangeTestAttempt(t.Context(), s, configChangeTestBackend0)
			require.NoError(t, err)
			_, err = router.ProcessResponseHeaders(t.Context(), &corev3.HeaderMap{Headers: []*corev3.HeaderValue{
				{Key: ":status", Value: "200"}, {Key: "content-type", Value: "application/json"},
			}})
			require.NoError(t, err)
			resp, err := router.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{
				Body:        []byte(configChangeTestBedrockResponseBody),
				EndOfStream: true,
			})
			require.NoError(t, err)
			body := resp.GetResponseBody().GetResponse().GetBodyMutation().GetBody()
			require.Equal(t, "hello", gjson.GetBytes(body, "choices.0.message.content").String(), "body mutation: %q", body)
			require.Equal(t, 7.0, configChangeTestTokens(t, resp.GetDynamicMetadata()))
			require.Equal(t, mockChatCompletionSpan{endedCount: 1}, *span)
			require.Len(t, recorded.attempts, 3)
			for _, m := range recorded.attempts[:2] {
				m.RequireRequestNotCompleted(t)
			}
			recorded.attempts[2].RequireRequestSuccess(t)

			if tc.canceled {
				require.ErrorIs(t, retryErr, context.Canceled)
				require.Empty(t, retrySent)
			} else {
				require.Equal(t, codes.Unavailable, status.Code(retryErr))
				require.Len(t, retrySent, 1)
			}
		})
	}
}

// The clock of a request starts before the reload that finds its backend, and the backend does not start it again. So the
// request's duration and its time to first token include the wait.
func TestServer_requestDurationIncludesTheReload(t *testing.T) {
	dir := t.TempDir()
	s, _, _, recorded := newBedrockTest(t, dir)
	var start time.Time
	reload := s.reloadConfig
	s.SetConfigReloader(func(ctx context.Context) error {
		require.Len(t, recorded.attempts, 1)
		start = recorded.attempts[0].requestStart
		writeConfigChangeTestConfig(t, dir, time.Now().Add(time.Minute), configChangeTestBedrockConfig+
			"- name: "+configChangeTestBackend1+"\n  schema:\n    name: OpenAI\n")
		return reload(ctx)
	})

	sent, err := configChangeTestAttempt(t.Context(), s, configChangeTestBackend1)

	require.NoError(t, err)
	require.Len(t, sent, 1)
	require.NotNil(t, sent[0].GetRequestHeaders(), "the reload found the backend")
	require.False(t, start.IsZero())
	require.Equal(t, start, recorded.attempts[0].requestStart)
}

// configChangeTestTokens returns the cost the test route's request costs put in metadata.
func configChangeTestTokens(t *testing.T, metadata *structpb.Struct) float64 {
	t.Helper()
	tokens, ok := metadata.GetFields()[internalapi.AIGatewayFilterMetadataNamespace].GetStructValue().GetFields()["tokens"]
	require.True(t, ok, "metadata: %v", metadata)
	return tokens.GetNumberValue()
}

// The config that adds the backend also prices the route. The router filter read the request with the config before
// it, which has no request costs, so the streamed request did not ask for usage. The rest of the request uses the new
// config: the request sent upstream asks for usage, and the response is priced with the new costs.
func TestServer_requestForBackendAddedWithNewRequestCosts(t *testing.T) {
	upstream, metadata := requestWithConfigChange(t, "", configChangeTestCosts)
	require.Equal(t, extprocv3.CommonResponse_CONTINUE_AND_REPLACE, upstream.GetStatus())
	require.JSONEq(t, configChangeTestRequestBodyWithUsage, string(upstream.GetBodyMutation().GetBody()))
	require.Equal(t, 7.0, configChangeTestTokens(t, metadata))
}

// The same change when the config the router filter read the request with prices the route the same way: the request
// goes on as the router filter read it.
func TestServer_requestForBackendAddedWithSameRequestCosts(t *testing.T) {
	upstream, metadata := requestWithConfigChange(t, configChangeTestCosts, configChangeTestCosts)
	require.Equal(t, extprocv3.CommonResponse_CONTINUE_AND_REPLACE, upstream.GetStatus())
	require.JSONEq(t, configChangeTestRequestBodyWithUsage, string(upstream.GetBodyMutation().GetBody()))
	require.Equal(t, 7.0, configChangeTestTokens(t, metadata))
}

// The config that adds the backend no longer prices requests: the request goes upstream as the client sent it, and
// the response is not priced.
func TestServer_requestForBackendAddedWithoutRequestCosts(t *testing.T) {
	upstream, metadata := requestWithConfigChange(t, configChangeTestCosts, "")
	require.Equal(t, extprocv3.CommonResponse_CONTINUE, upstream.GetStatus())
	require.Nil(t, upstream.GetBodyMutation())
	require.Nil(t, metadata)
}

// The watcher replaces the config while requests read it. Run with -race.
func TestServer_LoadConfigWhileServing(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := NewServer(logger, false)
	require.NoError(t, err)
	s.Register(configChangeTestPath, func(*filterapi.RuntimeConfig, map[string]string, *slog.Logger, bool, bool) (Processor, error) {
		return passThroughProcessor{}, nil
	})
	require.NoError(t, s.LoadConfig(t.Context(), &filterapi.Config{}))

	done := make(chan error)
	go func() {
		var loadErr error
		for range 100 {
			if loadErr == nil {
				loadErr = s.LoadConfig(t.Context(), &filterapi.Config{})
			}
		}
		done <- loadErr
	}()
	headers := map[string]string{":path": configChangeTestPath}
	for range 100 {
		_, err = s.processorForPath(headers, false, logger)
		require.NoError(t, err)
	}
	require.NoError(t, <-done)
}
