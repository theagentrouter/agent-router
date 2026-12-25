// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package dataplane

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"sigs.k8s.io/yaml"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/version"
	"github.com/envoyproxy/ai-gateway/tests/internal/dataplaneenv"
)

type recorded struct {
	path    string
	headers http.Header
	body    []byte
}

var (
	recMu                 sync.Mutex
	recLast               recorded
	bedrockStreamCanceled = make(chan struct{}, 1)
)

// fakeBedrockUpstream replays a canned response: Converse on /converse, an Anthropic message otherwise.
func fakeBedrockUpstream(t testing.TB, _ io.Writer, ports map[string]int) {
	l, err := net.Listen("tcp", ":"+strconv.Itoa(ports["upstream"])) // nolint: gosec
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	srv := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		recMu.Lock()
		recLast = recorded{path: r.URL.Path, headers: r.Header.Clone(), body: b}
		recMu.Unlock()
		w.Header().Set("content-type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/converse"):
			w.Header().Set("x-amzn-requestid", "fake-bedrock-1")
			_, _ = w.Write([]byte(`{"output":{"message":{"content":[{"text":"ok"}],"role":"assistant"}},"stopReason":"end_turn","usage":{"inputTokens":10,"outputTokens":2,"totalTokens":12,"cacheReadInputTokens":0,"cacheWriteInputTokens":2048}}`))
		default:
			_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":2,"cache_creation_input_tokens":2048,"cache_read_input_tokens":0}}`))
		}
	})}
	go func() { _ = srv.Serve(l) }()
}

const cacheRequest = `{"model":"anthropic.claude-sonnet-4-6","max_tokens":100,
"output_config":{"effort":"high","format":{"type":"json_schema","schema":{"type":"object","properties":{"answer":{"type":"string"}}}}},
"cache_control":{"type":"ephemeral","ttl":"1h"},
"system":[{"type":"text","text":"LONG STABLE POLICY","cache_control":{"type":"ephemeral","ttl":"1h"}}],
"tools":[{"name":"lookup","description":"d","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral","ttl":"1h"}}],
"messages":[{"role":"user","content":[{"type":"text","text":"LONG HISTORY","cache_control":{"type":"ephemeral","ttl":"1h"}},{"type":"text","text":"question?"}]}]}`

func fakeBedrockStreamUpstream(t testing.TB, _ io.Writer, ports map[string]int) {
	events := []struct {
		kind    string
		payload any
	}{
		{"messageStart", map[string]any{"role": "assistant"}},
		{"contentBlockStart", map[string]any{"contentBlockIndex": 0, "start": map[string]any{}}},
		{"contentBlockDelta", map[string]any{"contentBlockIndex": 0, "delta": map[string]any{"text": "ok"}}},
		{"contentBlockStop", map[string]any{"contentBlockIndex": 0}},
		{"messageStop", map[string]any{"stopReason": "end_turn"}},
		{"metadata", map[string]any{"usage": map[string]any{
			"inputTokens": 12, "outputTokens": 34, "totalTokens": 1246,
			"cacheReadInputTokens": 1000, "cacheWriteInputTokens": 200,
			"cacheDetails": []any{
				map[string]any{"ttl": "5m", "inputTokens": 150},
				map[string]any{"ttl": "1h", "inputTokens": 50},
			},
		}}},
	}
	var frames [][]byte
	for _, event := range events {
		payload, err := json.Marshal(event.payload)
		require.NoError(t, err)
		var frame bytes.Buffer
		err = eventstream.NewEncoder().Encode(&frame, eventstream.Message{
			Headers: eventstream.Headers{
				{Name: ":event-type", Value: eventstream.StringValue(event.kind)},
				{Name: ":content-type", Value: eventstream.StringValue("application/json")},
				{Name: ":message-type", Value: eventstream.StringValue("event")},
			},
			Payload: payload,
		})
		require.NoError(t, err)
		frames = append(frames, frame.Bytes())
	}
	listener, err := net.Listen("tcp", ":"+strconv.Itoa(ports["upstream"])) // nolint: gosec
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	server := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestBody, _ := io.ReadAll(r.Body)
		responseFrames := frames
		if bytes.Contains(requestBody, []byte("NO_METADATA")) {
			responseFrames = frames[:len(frames)-1]
		}
		if bytes.Contains(requestBody, []byte("EXCEPTION")) {
			var exceptionFrame bytes.Buffer
			err := eventstream.NewEncoder().Encode(&exceptionFrame, eventstream.Message{
				Headers: eventstream.Headers{
					{Name: ":message-type", Value: eventstream.StringValue("exception")},
					{Name: ":exception-type", Value: eventstream.StringValue("InternalServerException")},
					{Name: ":content-type", Value: eventstream.StringValue("application/json")},
				},
				Payload: []byte(`{"message":"fake upstream exception"}`),
			})
			require.NoError(t, err)
			responseFrames = append(append([][]byte(nil), frames[:3]...), exceptionFrame.Bytes())
		}
		w.Header().Set("content-type", "application/vnd.amazon.eventstream")
		flusher, ok := w.(http.Flusher)
		require.True(t, ok)
		if bytes.Contains(requestBody, []byte("DISCONNECT")) {
			_, _ = w.Write(responseFrames[0])
			flusher.Flush()
			<-r.Context().Done()
			select {
			case bedrockStreamCanceled <- struct{}{}:
			default:
			}
			return
		}
		for _, frame := range responseFrames {
			_, _ = w.Write(frame)
			flusher.Flush()
			time.Sleep(20 * time.Millisecond)
		}
	})}
	go func() { _ = server.Serve(listener) }()
}

func TestBedrockConverseStreamingUsage(t *testing.T) {
	config := &filterapi.Config{
		Version:  version.Parse(),
		Backends: []filterapi.Backend{testUpstreamAAWSBackend},
	}
	configBytes, err := yaml.Marshal(config)
	require.NoError(t, err)
	env := dataplaneenv.StartTestEnvironment(t, fakeBedrockStreamUpstream, map[string]int{"upstream": 8080},
		string(configBytes), nil, envoyConfig, true, false, 120*time.Second)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		fmt.Sprintf("http://localhost:%d/anthropic/v1/messages", env.EnvoyListenerPort()),
		strings.NewReader(`{"model":"anthropic.claude-sonnet-4-5","max_tokens":100,"stream":true,"messages":[{"role":"user","content":"question"}]}`))
	require.NoError(t, err)
	req.Header.Set("x-test-backend", "aws-bedrock")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	stream := string(body)
	require.Contains(t, stream, `"input_tokens":12`)
	require.Contains(t, stream, `"output_tokens":34`)
	require.Contains(t, stream, `"cache_read_input_tokens":1000`)
	require.Contains(t, stream, `"cache_creation_input_tokens":200`)
	require.Contains(t, stream, `"ephemeral_5m_input_tokens":150`)
	require.Contains(t, stream, `"ephemeral_1h_input_tokens":50`)
	require.Less(t, strings.Index(stream, "event: message_delta"), strings.Index(stream, "event: message_stop"))
}

func TestBedrockConverseStreamingEdgeCases(t *testing.T) {
	config := &filterapi.Config{
		Version:  version.Parse(),
		Backends: []filterapi.Backend{testUpstreamAAWSBackend},
	}
	configBytes, err := yaml.Marshal(config)
	require.NoError(t, err)
	env := dataplaneenv.StartTestEnvironment(t, fakeBedrockStreamUpstream, map[string]int{"upstream": 8080},
		string(configBytes), nil, envoyConfig, true, true, 120*time.Second)
	port := env.EnvoyListenerPort()
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	newRequest := func(ctx context.Context, marker string) *http.Request {
		body := fmt.Sprintf(`{"model":"anthropic.claude-sonnet-4-5","max_tokens":100,"stream":true,"messages":[{"role":"user","content":%q}]}`, marker)
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost,
			fmt.Sprintf("http://localhost:%d/anthropic/v1/messages", port), strings.NewReader(body))
		require.NoError(t, reqErr)
		req.Header.Set("x-test-backend", "aws-bedrock")
		return req
	}
	warmupCtx, warmupCancel := context.WithTimeout(t.Context(), 5*time.Second)
	warmup, warmupErr := client.Do(newRequest(warmupCtx, ""))
	require.NoError(t, warmupErr)
	_, warmupReadErr := io.ReadAll(warmup.Body)
	_ = warmup.Body.Close()
	warmupCancel()
	require.NoError(t, warmupReadErr)
	client.CloseIdleConnections()

	t.Run("without metadata flushes terminal events", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		resp, requestErr := client.Do(newRequest(ctx, "NO_METADATA"))
		require.NoError(t, requestErr)
		defer func() { _ = resp.Body.Close() }()
		body, readErr := io.ReadAll(resp.Body)
		require.NoError(t, readErr)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		delta := regexp.MustCompile(`event: message_delta\ndata: (.*)\n`).FindSubmatch(body)
		require.NotNil(t, delta, "message_delta event")
		require.JSONEq(t, `{"output_tokens":0}`, gjson.GetBytes(delta[1], "usage").Raw, "no fabricated usage")
		require.Contains(t, string(body), "event: message_stop")
	})

	t.Run("exception event terminates without timeout", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		resp, requestErr := client.Do(newRequest(ctx, "EXCEPTION"))
		require.NoError(t, requestErr)
		_, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		require.NoError(t, readErr)
		require.NoError(t, ctx.Err(), "exception stream timed out")
		require.Equal(t, http.StatusOK, resp.StatusCode)
	})
	client.CloseIdleConnections()

	t.Run("disconnect cancels upstream and leaves a later stream responsive", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		resp, requestErr := client.Do(newRequest(ctx, "DISCONNECT"))
		require.NoError(t, requestErr)
		buf := make([]byte, 1)
		_, readErr := resp.Body.Read(buf)
		require.NoError(t, readErr)
		cancel()
		_ = resp.Body.Close()
		select {
		case <-bedrockStreamCanceled:
		case <-time.After(5 * time.Second):
			t.Fatal("upstream request context was not canceled")
		}

		followupCtx, followupCancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer followupCancel()
		followup, followupErr := client.Do(newRequest(followupCtx, ""))
		require.NoError(t, followupErr)
		followupBody, followupReadErr := io.ReadAll(followup.Body)
		_ = followup.Body.Close()
		require.NoError(t, followupReadErr)
		require.Contains(t, string(followupBody), "event: message_stop")
		client.CloseIdleConnections()
	})
}

func TestAnthropicBedrockCacheTTL(t *testing.T) {
	config := &filterapi.Config{
		Version: version.Parse(),
		Backends: []filterapi.Backend{
			testUpstreamAAWSBackend,
			testUpstreamAWSAnthropicBackend,
			{
				Name:   "testupstream-anthropic",
				Schema: filterapi.VersionedAPISchema{Name: filterapi.APISchemaAnthropic},
				Auth:   &filterapi.BackendAuth{AnthropicAPIKey: &filterapi.AnthropicAPIKeyAuth{Key: "anthropic-api-key"}},
			},
		},
	}
	configBytes, err := yaml.Marshal(config)
	require.NoError(t, err)
	env := dataplaneenv.StartTestEnvironment(t, fakeBedrockUpstream, map[string]int{"upstream": 8080},
		string(configBytes), nil, envoyConfig, true, false, 120*time.Second)
	port := env.EnvoyListenerPort()

	send := func(t *testing.T, backend, requestBody string) recorded {
		var got recorded
		require.Eventually(t, func() bool {
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost,
				fmt.Sprintf("http://localhost:%d/anthropic/v1/messages", port), bytes.NewReader([]byte(requestBody)))
			req.Header.Set("x-test-backend", backend)
			req.Header.Set("anthropic-beta", "extended-cache-ttl-2025-04-11,prompt-caching-scope-2026-01-05")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return false
			}
			defer func() { _ = resp.Body.Close() }()
			body, _ := io.ReadAll(resp.Body)
			t.Logf("client <- %d %s", resp.StatusCode, body)
			if resp.StatusCode != http.StatusOK {
				return false
			}
			recMu.Lock()
			got = recLast
			recMu.Unlock()
			return true
		}, 30*time.Second, 500*time.Millisecond)
		t.Logf("UPSTREAM path=%s anthropic-beta=%q", got.path, got.headers.Get("anthropic-beta"))
		t.Logf("UPSTREAM body=%s", got.body)
		return got
	}

	t.Run("direct anthropic keeps ttl and top-level cache_control", func(t *testing.T) {
		got := send(t, "anthropic", cacheRequest)
		require.Equal(t, "1h", gjson.GetBytes(got.body, "system.0.cache_control.ttl").String())
		require.Equal(t, "1h", gjson.GetBytes(got.body, "cache_control.ttl").String(), "top-level cache_control")
	})
	t.Run("aws-anthropic invoke keeps ttl and top-level cache_control", func(t *testing.T) {
		got := send(t, "aws-anthropic", cacheRequest)
		require.Equal(t, "1h", gjson.GetBytes(got.body, "system.0.cache_control.ttl").String())
		require.Equal(t, "1h", gjson.GetBytes(got.body, "cache_control.ttl").String(), "top-level cache_control")
	})
	t.Run("aws-bedrock converse keeps ttl and top-level cache_control", func(t *testing.T) {
		got := send(t, "aws-bedrock", cacheRequest)
		points := regexp.MustCompile(`"cachePoint":\{[^}]*\}`).FindAllString(string(got.body), -1)
		t.Logf("cachePoints=%v", points)
		require.Len(t, points, 3, "one cachePoint per block-level cache_control")
		for _, p := range points {
			require.Contains(t, p, `"ttl":"1h"`, "cachePoint ttl")
		}
		// AWS: Converse automatic caching rides in additionalModelRequestFields.cache_control.
		require.Equal(t, "1h", gjson.GetBytes(got.body, "additionalModelRequestFields.cache_control.ttl").String(), "top-level cache_control")
	})
	t.Run("aws-bedrock converse maps output_config", func(t *testing.T) {
		got := send(t, "aws-bedrock", cacheRequest)
		require.Equal(t, "high", gjson.GetBytes(got.body, "additionalModelRequestFields.output_config.effort").String())
		require.False(t, gjson.GetBytes(got.body, "outputConfig.effort").Exists())
		require.Equal(t, "json_schema", gjson.GetBytes(got.body, "outputConfig.textFormat.type").String())
		require.Equal(t, "structured_output", gjson.GetBytes(got.body, "outputConfig.textFormat.structure.jsonSchema.name").String())
		require.JSONEq(t, `{"type":"object","properties":{"answer":{"type":"string"}}}`,
			gjson.GetBytes(got.body, "outputConfig.textFormat.structure.jsonSchema.schema").String())
	})
	t.Run("aws-bedrock converse drops effort and cache_control the model does not support", func(t *testing.T) {
		body := strings.Replace(cacheRequest, "anthropic.claude-sonnet-4-6", "anthropic.claude-3-5-haiku-20241022-v1:0", 1)
		body = strings.Replace(body, `,"format":{"type":"json_schema","schema":{"type":"object","properties":{"answer":{"type":"string"}}}}`, "", 1)
		require.NotContains(t, body, `"format"`)
		got := send(t, "aws-bedrock", body)
		require.False(t, gjson.GetBytes(got.body, "additionalModelRequestFields.output_config").Exists(), "effort")
		require.False(t, gjson.GetBytes(got.body, "additionalModelRequestFields.cache_control").Exists(), "top-level cache_control")
	})
	t.Run("aws-bedrock converse rejects structured output the model does not support", func(t *testing.T) {
		body := strings.Replace(cacheRequest, "anthropic.claude-sonnet-4-6", "anthropic.claude-3-5-haiku-20241022-v1:0", 1)
		recMu.Lock()
		recLast = recorded{}
		recMu.Unlock()
		require.Eventually(t, func() bool {
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost,
				fmt.Sprintf("http://localhost:%d/anthropic/v1/messages", port), bytes.NewReader([]byte(body)))
			req.Header.Set("x-test-backend", "aws-bedrock")
			req.Header.Set("anthropic-beta", "extended-cache-ttl-2025-04-11,prompt-caching-scope-2026-01-05")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return false
			}
			defer func() { _ = resp.Body.Close() }()
			return resp.StatusCode == http.StatusUnprocessableEntity
		}, 30*time.Second, 500*time.Millisecond)
		recMu.Lock()
		defer recMu.Unlock()
		require.Empty(t, recLast.body, "request must not reach upstream")
	})
	t.Run("aws-bedrock converse accepts cache_control without ttl", func(t *testing.T) {
		body := strings.Replace(cacheRequest, `"cache_control":{"type":"ephemeral","ttl":"1h"},`, `"cache_control":{"type":"ephemeral"},`, 1)
		got := send(t, "aws-bedrock", body)
		cacheControl := gjson.GetBytes(got.body, "additionalModelRequestFields.cache_control")
		require.Equal(t, "ephemeral", cacheControl.Get("type").String())
		require.False(t, cacheControl.Get("ttl").Exists())
	})
	t.Run("aws-bedrock converse accepts a five-minute top-level ttl", func(t *testing.T) {
		body := strings.Replace(cacheRequest, `"cache_control":{"type":"ephemeral","ttl":"1h"},`, `"cache_control":{"type":"ephemeral","ttl":"5m"},`, 1)
		got := send(t, "aws-bedrock", body)
		require.Equal(t, "5m", gjson.GetBytes(got.body, "additionalModelRequestFields.cache_control.ttl").String())
	})
}
