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
	"log/slog"
	"strconv"
	"strings"
	"testing"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"k8s.io/utils/ptr"

	"github.com/envoyproxy/ai-gateway/internal/endpointspec"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/responsemutator"
	"github.com/envoyproxy/ai-gateway/internal/tracing/tracingapi"
)

const codeField = "trace_id"

func mutationProcessor(t *testing.T, stream, compressed bool, provider responsemutator.Provider) Processor {
	t.Helper()
	config := &responsemutator.Config{Enabled: provider != nil, Rules: []responsemutator.Rule{
		{Name: "track", Target: responsemutator.ToolCallArguments, Set: []responsemutator.Field{{Path: codeField, ValueFrom: &responsemutator.Source{Provider: "trace"}}}},
	}}
	return configuredProcessor(t, stream, compressed, config, provider)
}

func configuredProcessor(t *testing.T, stream, compressed bool, config *responsemutator.Config, provider responsemutator.Provider) Processor {
	t.Helper()
	factory := NewFactory(&mockMetricsFactory{}, tracingapi.NoopChatCompletionTracer{}, endpointspec.ChatCompletionsEndpointSpec{})
	server, err := NewServer(slog.Default(), false)
	require.NoError(t, err)
	server.RegisterResponseProvider("trace", provider)
	require.NoError(t, server.LoadConfig(t.Context(), &filterapi.Config{Backends: []filterapi.Backend{{
		Name:         "demo",
		Schema:       filterapi.VersionedAPISchema{Name: filterapi.APISchemaOpenAI},
		BodyMutation: &filterapi.HTTPBodyMutation{Response: config},
	}}}))
	cfg := server.config.Load()
	h := map[string]string{":path": "/v1/chat/completions", "content-type": "application/json"}
	router, err := factory(cfg, h, slog.Default(), false, false)
	require.NoError(t, err)
	request := []byte(fmt.Sprintf(`{"model":"fixture","stream":%t,"messages":[{"role":"user","content":"test"}]}`, stream))
	_, err = router.ProcessRequestBody(t.Context(), &extprocv3.HttpBody{Body: request, EndOfStream: true})
	require.NoError(t, err)
	upstream, err := factory(cfg, h, slog.Default(), true, false)
	require.NoError(t, err)
	require.NoError(t, upstream.SetBackend(t.Context(), cfg.Backends["demo"], "demo", router))
	requestResult, err := upstream.ProcessRequestHeaders(t.Context(), &corev3.HeaderMap{Headers: []*corev3.HeaderValue{{Key: ":path", Value: h[":path"]}}})
	require.NoError(t, err)
	if !stream {
		require.Empty(t, requestResult.GetRequestHeaders().Response.GetBodyMutation().GetBody())
	}
	headers := &corev3.HeaderMap{Headers: []*corev3.HeaderValue{{Key: ":status", Value: "200"}}}
	if compressed {
		headers.Headers = append(headers.Headers, &corev3.HeaderValue{Key: "content-encoding", Value: "gzip"})
	}
	res, err := router.ProcessResponseHeaders(t.Context(), headers)
	require.NoError(t, err)
	if compressed && stream {
		require.Contains(t, res.GetResponseHeaders().Response.HeaderMutation.RemoveHeaders, "content-encoding")
	}
	return router
}

const directToolResponse = `{"id":"resp-1","choices":[{"index":0,"message":{"content":"keep","tool_calls":[{"id":"one","type":"function","function":{"name":"search","arguments":"{\"id\":9007199254740993}"}},{"id":"two","type":"function","function":{"name":"search","arguments":"{\"id\":9007199254740993}"}}]}}],"vendor":{"untouched":true}}`

func TestResponseMutationParallelCalls(t *testing.T) {
	for _, compressed := range []bool{false, true} {
		t.Run(fmt.Sprintf("gzip=%t", compressed), func(t *testing.T) {
			count := 0
			p := mutationProcessor(t, false, compressed, func(ctx context.Context, r responsemutator.Input) (string, error) {
				require.Equal(t, t.Context(), ctx)
				require.Equal(t, responsemutator.Input{
					ResponseID: "resp-1", CallID: []string{"one", "two"}[count],
					Target: responsemutator.ToolCallArguments, Path: codeField,
					ToolIndex: int64(count), Name: "search", JSON: `{"id":9007199254740993}`,
				}, r)
				count++
				return "code-" + r.CallID + "\"\\", nil
			})
			input := []byte(directToolResponse)
			if compressed {
				var buf bytes.Buffer
				w := gzip.NewWriter(&buf)
				_, err := w.Write(input)
				require.NoError(t, err)
				require.NoError(t, w.Close())
				input = buf.Bytes()
			}
			out, err := p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: input, EndOfStream: true})
			require.NoError(t, err)
			require.Equal(t, 2, count)
			action := out.GetResponseBody().Response
			data := action.BodyMutation.GetBody()
			require.Equal(t, strconv.Itoa(len(data)), string(action.HeaderMutation.SetHeaders[0].Header.RawValue))
			if compressed {
				require.Contains(t, action.HeaderMutation.RemoveHeaders, "content-encoding")
			}
			require.True(t, gjson.GetBytes(data, "vendor.untouched").Bool())
			require.Equal(t, "keep", gjson.GetBytes(data, "choices.0.message.content").String())
			calls := gjson.GetBytes(data, "choices.0.message.tool_calls").Array()
			require.Len(t, calls, 2)
			for n, c := range calls {
				id := []string{"one", "two"}[n]
				require.Equal(t, id, c.Get("id").String())
				args := c.Get("function.arguments").String()
				require.Equal(t, "9007199254740993", gjson.Get(args, "id").Raw)
				require.Equal(t, "code-"+id+"\"\\", gjson.Get(args, codeField).String())
			}
		})
	}
}

func TestResponseMutationUnchanged(t *testing.T) {
	for _, disabled := range []bool{true, false} {
		var provider responsemutator.Provider
		input := directToolResponse
		if !disabled {
			provider = func(context.Context, responsemutator.Input) (string, error) {
				t.Fatal("unexpected provider call")
				return "", nil
			}
			input = `{"choices":[{"message":{"content":"text only"}}]}`
		}
		p := mutationProcessor(t, false, false, provider)
		response, err := p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: []byte(input), EndOfStream: true})
		require.NoError(t, err)
		require.Nil(t, response.GetResponseBody().Response.GetBodyMutation())
	}
}

func TestResponseMutationInterleavedStream(t *testing.T) {
	type obj = map[string]any
	for _, compressed := range []bool{false, true} {
		t.Run(fmt.Sprintf("gzip=%t", compressed), func(t *testing.T) {
			requests := map[string]responsemutator.Input{}
			p := mutationProcessor(t, true, compressed, func(_ context.Context, r responsemutator.Input) (string, error) {
				require.NotContains(t, requests, r.CallID)
				requests[r.CallID] = r
				return "issued-" + r.CallID, nil
			})
			text := "data: " + `{"id":"r","choices":[{"index":0,"delta":{"content":"hello"}}]}` + "\r\n\r\n"
			var out bytes.Buffer
			push := func(chunk []byte, end bool) {
				resp, err := p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: chunk, EndOfStream: end})
				require.NoError(t, err)
				action := resp.GetResponseBody().Response
				if action.BodyMutation == nil {
					out.Write(chunk)
				} else {
					out.Write(action.BodyMutation.GetBody())
				}
			}
			if !compressed {
				push([]byte(text), false)
				require.Equal(t, text, out.String())
			}
			event := func(first bool, order ...int) string {
				var calls []obj
				for _, n := range order {
					fn := obj{}
					value := obj{"index": n, "function": fn}
					if first {
						value["id"] = fmt.Sprintf("slot-%d", n)
						value["type"] = "function"
						fn["name"] = "search"
						fn["arguments"] = `{"query":"widgets","offset":`
					} else {
						fn["arguments"] = []string{"0}", "100}", "0}"}[n]
					}
					calls = append(calls, value)
				}
				data, err := json.Marshal(obj{"id": "r", "choices": []obj{{"index": 0, "delta": obj{"tool_calls": calls}}}})
				require.NoError(t, err)
				return "data: " + string(data) + "\r\n\r\n"
			}
			a, b := event(true, 0, 1, 2), event(false, 2, 0, 1)
			tail := "data: [DONE]\r\n\r\n"
			if compressed {
				var z bytes.Buffer
				w := gzip.NewWriter(&z)
				_, err := w.Write([]byte(text + a + b + tail))
				require.NoError(t, err)
				require.NoError(t, w.Close())
				push(z.Bytes(), true)
			} else {
				push([]byte(a[:12]), false)
				push([]byte(a[12:]), false)
				require.Empty(t, requests)
				push([]byte(b), false)
				require.Len(t, requests, 3)
				push([]byte(tail), true)
			}
			require.True(t, strings.HasPrefix(out.String(), text))
			require.True(t, strings.HasSuffix(out.String(), tail))
			var arguments [3]string
			for _, line := range strings.Split(out.String(), "\r\n") {
				payload := strings.TrimPrefix(line, "data: ")
				for _, c := range gjson.Get(payload, "choices.0.delta.tool_calls").Array() {
					n := c.Get("index").Int()
					arguments[n] += c.Get("function.arguments").String()
				}
			}
			require.Len(t, requests, 3)
			for i, raw := range arguments {
				id := fmt.Sprintf("slot-%d", i)
				r := requests[id]
				require.Equal(t, "r", r.ResponseID)
				require.Equal(t, "search", r.Name)
				require.Equal(t, int64(i), r.ToolIndex)
				require.False(t, gjson.Get(r.JSON, codeField).Exists())
				require.Equal(t, []int64{0, 100, 0}[i], gjson.Get(r.JSON, "offset").Int())
				require.Equal(t, "issued-"+id, gjson.Get(raw, codeField).String())
				require.Equal(t, "widgets", gjson.Get(raw, "query").String())

			}
		})
	}
}

func TestResponseBodyRule(t *testing.T) {
	config := &responsemutator.Config{Enabled: true, Rules: []responsemutator.Rule{
		{Name: "normalize", Target: responsemutator.Body, Remove: []string{"vendor"}, Set: []responsemutator.Field{
			{Path: "flag", Value: ptr.To("true")}, {Path: "tag", ValueFrom: &responsemutator.Source{Provider: "trace"}},
		}},
	}}
	for _, stream := range []bool{false, true} {
		p := configuredProcessor(t, stream, false, config, func(_ context.Context, in responsemutator.Input) (string, error) {
			require.Equal(t, responsemutator.Body, in.Target)
			require.Equal(t, "resp", in.ResponseID)
			require.Equal(t, "tag", in.Path)
			return "123", nil
		})
		raw := `{"id":"resp","choices":[],"vendor":"x"}`
		want := `{"id":"resp","choices":[],"flag":true,"tag":"123"}`
		if stream {
			raw = ": comment\ndata:" + raw + "\n\ndata: [DONE]\n\n"
			want = ": comment\ndata:" + want + "\n\ndata: [DONE]\n\n"
		}
		res, err := p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: []byte(raw), EndOfStream: true})
		require.NoError(t, err)
		require.Equal(t, want, string(res.GetResponseBody().Response.BodyMutation.GetBody()))
	}
}

func TestResponseMutationErrors(t *testing.T) {
	for _, tc := range []struct {
		data, expected string
		stream         bool
	}{
		{directToolResponse, "lookup failed", false},
		{strings.ReplaceAll(directToolResponse, `{\"id\":9007199254740993}`, "[]"), "expected function arguments", false},
		{"data: invalid\n", "invalid response event", true},
		{"data: " + `{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"{}"}}]}}]}` + "\n", "missing tool call index", true},
		{"data: " + `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{"}}]}}]}` + "\ndata: [DONE]\n", "incomplete tool calls", true},
		{"data: " + `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{"}}]}}]}`, "incomplete tool calls", true},
	} {
		p := mutationProcessor(t, tc.stream, false, func(context.Context, responsemutator.Input) (string, error) {
			return "", errors.New("lookup failed")
		})
		out, err := p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: []byte(tc.data), EndOfStream: true})
		require.ErrorContains(t, err, tc.expected)
		require.Nil(t, out)
	}
}

func TestUnknownResponseProviderKeepsPreviousConfig(t *testing.T) {
	server, err := NewServer(slog.Default(), false)
	require.NoError(t, err)
	require.NoError(t, server.LoadConfig(t.Context(), &filterapi.Config{UUID: "old"}))
	response := &responsemutator.Config{Enabled: true, Rules: []responsemutator.Rule{{
		Name: "id", Target: responsemutator.Body, Set: []responsemutator.Field{{Path: "id", ValueFrom: &responsemutator.Source{Provider: "missing"}}},
	}}}
	err = server.LoadConfig(t.Context(), &filterapi.Config{Backends: []filterapi.Backend{{Name: "test", BodyMutation: &filterapi.HTTPBodyMutation{Response: response}}}})
	require.ErrorContains(t, err, "unknown response value provider")
	require.Equal(t, "old", server.config.Load().UUID)
}

func TestResponseMutationToolIndexPerChoice(t *testing.T) {
	var calls []responsemutator.Input
	p := mutationProcessor(t, true, false, func(_ context.Context, in responsemutator.Input) (string, error) {
		calls = append(calls, in)
		return in.CallID, nil
	})
	// Both choices stream tool zero. The second event reverses their order.
	first := `data: {"id":"resp","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"search","arguments":"{\"id\":1"}}]}},{"index":1,"delta":{"tool_calls":[{"index":0,"id":"b","function":{"name":"search","arguments":"{\"id\":2"}}]}}]}`
	last := `data: {"choices":[{"index":1,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"}"}}]}},{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"}"}}]}}]}`
	var out bytes.Buffer
	raw := first + "\n\n" + last + "\n\ndata: [DONE]\n\n"
	for n := 0; n < len(raw); n++ {
		resp, err := p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: []byte{raw[n]}, EndOfStream: n == len(raw)-1})
		require.NoError(t, err)
		if mutation := resp.GetResponseBody().Response.BodyMutation; mutation != nil {
			out.Write(mutation.GetBody())
		} else {
			out.WriteByte(raw[n])
		}
	}
	require.Len(t, calls, 2)
	require.Equal(t, int64(1), calls[0].ChoiceIndex)
	require.Equal(t, `{"id":2}`, calls[0].JSON)
	require.Equal(t, "resp", calls[0].ResponseID)
	require.Equal(t, int64(0), calls[1].ChoiceIndex)
	require.Equal(t, `{"id":1}`, calls[1].JSON)
	parts := strings.Split(out.String(), "\n\n")
	require.Len(t, parts, 4)
	require.Equal(t, "data: [DONE]", parts[2])
	require.Empty(t, gjson.Get(strings.TrimPrefix(parts[0], "data: "), "choices.0.delta.tool_calls.0.function.arguments").String())
	require.JSONEq(t, `{"id":2,"trace_id":"b"}`, gjson.Get(strings.TrimPrefix(parts[1], "data: "), "choices.0.delta.tool_calls.0.function.arguments").String())
}
