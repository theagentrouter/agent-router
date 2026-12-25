// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extproc

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"log/slog"
	"maps"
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

func mutationProcessor(t *testing.T, stream, compressed bool, header string) Processor {
	t.Helper()
	config := &responsemutator.Config{ToolCallArguments: responsemutator.Fields{Set: []responsemutator.Field{
		{Path: codeField, ValueFrom: &responsemutator.Source{RequestHeader: header}},
	}}}
	return configuredProcessor(t, stream, compressed, config)
}

func configuredProcessor(t *testing.T, stream, compressed bool, config *responsemutator.Config) Processor {
	t.Helper()
	factory := NewFactory(&mockMetricsFactory{}, tracingapi.NoopChatCompletionTracer{}, endpointspec.ChatCompletionsEndpointSpec{})
	server, err := NewServer(slog.Default(), false)
	require.NoError(t, err)
	require.NoError(t, server.LoadConfig(t.Context(), &filterapi.Config{Backends: []filterapi.Backend{{
		Name:         "demo",
		Schema:       filterapi.VersionedAPISchema{Name: filterapi.APISchemaOpenAI},
		BodyMutation: &filterapi.HTTPBodyMutation{Response: config},
	}}}))
	cfg := server.config.Load()
	h := map[string]string{":path": "/v1/chat/completions", "content-type": "application/json", "x-id": "123"}
	router, err := factory(cfg, h, slog.Default(), false, false)
	require.NoError(t, err)
	request := []byte(fmt.Sprintf(`{"model":"fixture","stream":%t,"messages":[{"role":"user","content":"test"}]}`, stream))
	_, err = router.ProcessRequestBody(t.Context(), &extprocv3.HttpBody{Body: request, EndOfStream: true})
	require.NoError(t, err)
	upHeaders := maps.Clone(h)
	upHeaders["x-id"] = "upstream"
	upstream, err := factory(cfg, upHeaders, slog.Default(), true, false)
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
			p := mutationProcessor(t, false, compressed, "X-Id")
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
				require.Equal(t, "123", gjson.Get(args, codeField).String())
			}
		})
	}
}

func TestResponseMutationUnchanged(t *testing.T) {
	for _, disabled := range []bool{true, false} {
		input := directToolResponse
		var p Processor
		if disabled {
			p = configuredProcessor(t, false, false, nil)
		} else {
			p = mutationProcessor(t, false, false, "missing")
			input = `{"choices":[{"message":{"content":"text only"}}]}`
		}
		response, err := p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: []byte(input), EndOfStream: true})
		require.NoError(t, err)
		require.Nil(t, response.GetResponseBody().Response.GetBodyMutation())
	}
}

func TestResponseMutationInterleavedStream(t *testing.T) {
	type obj = map[string]any
	for _, compressed := range []bool{false, true} {
		t.Run(fmt.Sprintf("gzip=%t", compressed), func(t *testing.T) {
			p := mutationProcessor(t, true, compressed, "X-Id")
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
				require.Contains(t, out.String(), "widgets")
				push([]byte(b), false)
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
			for i, raw := range arguments {
				require.Equal(t, []int64{0, 100, 0}[i], gjson.Get(raw, "offset").Int())
				require.Equal(t, "123", gjson.Get(raw, codeField).String())
				require.Equal(t, "widgets", gjson.Get(raw, "query").String())

			}
		})
	}
}

func TestResponseBodyRule(t *testing.T) {
	config := &responsemutator.Config{Fields: responsemutator.Fields{Remove: []string{"vendor"}, Set: []responsemutator.Field{
		{Path: "flag", Value: ptr.To("true")}, {Path: "tag", ValueFrom: &responsemutator.Source{RequestHeader: "X-Id"}},
	}}}
	for _, stream := range []bool{false, true} {
		p := configuredProcessor(t, stream, false, config)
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
		{directToolResponse, "missing request header", false},
		{strings.ReplaceAll(directToolResponse, `{\"id\":9007199254740993}`, "[]"), "expected function arguments", false},
		{"data: invalid\n", "invalid response event", true},
		{"data: " + `{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"{}"}}]}}]}` + "\n", "missing tool call index", true},
		{"data: " + `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{"}}]}}]}` + "\n\ndata: [DONE]\n", "incomplete tool calls", true},
		{"data: " + `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{"}}]}}]}`, "incomplete tool calls", true},
	} {
		p := mutationProcessor(t, tc.stream, false, "missing")
		out, err := p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: []byte(tc.data), EndOfStream: true})
		require.ErrorContains(t, err, tc.expected)
		require.Nil(t, out)
	}
}

func TestInvalidResponseSourceKeepsPreviousConfig(t *testing.T) {
	server, err := NewServer(slog.Default(), false)
	require.NoError(t, err)
	require.NoError(t, server.LoadConfig(t.Context(), &filterapi.Config{UUID: "old"}))
	response := &responsemutator.Config{Fields: responsemutator.Fields{Set: []responsemutator.Field{
		{Path: "id", ValueFrom: &responsemutator.Source{HTTP: &responsemutator.HTTPRequest{URL: "invalid"}}},
	}}}
	err = server.LoadConfig(t.Context(), &filterapi.Config{Backends: []filterapi.Backend{{Name: "test", BodyMutation: &filterapi.HTTPBodyMutation{Response: response}}}})
	require.ErrorContains(t, err, "expected an absolute HTTP")
	require.Equal(t, "old", server.config.Load().UUID)
}

func TestResponseMutationToolIndexPerChoice(t *testing.T) {
	p := mutationProcessor(t, true, false, "X-Id")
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
	parts := strings.Split(out.String(), "\n\n")
	require.Len(t, parts, 4)
	require.Equal(t, "data: [DONE]", parts[2])
	args := func(i, ci int) string {
		return gjson.Get(strings.TrimPrefix(parts[i], "data: "), fmt.Sprintf("choices.%d.delta.tool_calls.0.function.arguments", ci)).String()
	}
	require.JSONEq(t, `{"id":2,"trace_id":"123"}`, args(0, 1)+args(1, 0))
	require.JSONEq(t, `{"id":1,"trace_id":"123"}`, args(0, 0)+args(1, 1))
}

func TestResponseMutationSSEFraming(t *testing.T) {
	const first = "\uFEFF" + `data: {"id":"r",` + "\r\n: keepalive\r\nid: 1\r\n" +
		`data:"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"query","arguments":"{}"}}]}}]}` + "\r\n\r\n"
	const custom = `data: {"choices":[{"delta":{"tool_calls":[{"index":1,"type":"custom","custom":{"name":"other","input":"a"}}]}}]}` + "\n\n" +
		`data: {"choices":[{"delta":{"tool_calls":[{"index":1,"custom":{"input":"b"}}]}}]}` + "\n\ndata: [DONE]\n\n"
	for _, enc := range []string{"", "gzip"} {
		t.Run("encoding="+enc, func(t *testing.T) {
			p := mutationProcessor(t, true, enc != "", "X-Id")
			wire := []byte(first + custom)
			cuts := []int{1, 2, len(first) - 1, len(first), len(wire)}
			if enc != "" {
				wire = compressBody(t, enc, wire)
				cuts = []int{2, len(wire) / 2, len(wire)}
			}
			var out bytes.Buffer
			start := 0
			for _, stop := range cuts {
				part := wire[start:stop]
				res, err := p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: part, EndOfStream: stop == len(wire)})
				require.NoError(t, err)
				if change := res.GetResponseBody().Response.BodyMutation; change != nil {
					part = change.GetBody()
				}
				out.Write(part)
				if enc == "" && stop < len(first) {
					require.Empty(t, out.Bytes())
				}
				start = stop
			}
			require.Equal(t, strings.Replace(first, `"arguments":"{}"`, `"arguments":"{\"trace_id\":\"123\"}"`, 1)+custom, out.String())
		})
	}
}

func TestRejectMixedToolFragments(t *testing.T) {
	const first = `data: {"id":"r","choices":[{"delta":{"tool_calls":[{"id":"c","index":0,"function":{"name":"query","arguments":"{"}}]}}]}`
	const last = `data: {"id":"r","choices":[{"delta":{"tool_calls":[{"id":"c","index":0,"function":{"name":"query","arguments":"}"}}]}}]}`
	for _, part := range []string{`"r"`, `"c"`, `"query"`} {
		p := mutationProcessor(t, true, false, "X-Id")
		data := first + "\n\n" + strings.Replace(last, part, `"changed"`, 1) + "\n\n"
		_, err := p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: []byte(data), EndOfStream: true})
		require.ErrorContains(t, err, "changed")
	}
}

func TestStreamRewriteBeforeLookup(t *testing.T) {
	for _, fail := range []bool{false, true} {
		header := "X-Id"
		if fail {
			header = "missing"
		}
		p := mutationProcessor(t, true, false, header)
		send := func(fragment string) (string, error) {
			t.Helper()
			value, err := json.Marshal(fragment)
			require.NoError(t, err)
			data := []byte(`data: {"choices":[{"delta":{"content":"keep","tool_calls":[{"index":0,"function":{"name":"query","arguments":` + string(value) + `}}]}}]}` + "\n\n")
			res, err := p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: data})
			if err != nil {
				require.Nil(t, res)
				return "", err
			}
			if change := res.GetResponseBody().Response.BodyMutation; change != nil {
				data = change.GetBody()
			}
			payload := strings.TrimPrefix(string(data), "data: ")
			require.Equal(t, "keep", gjson.Get(payload, "choices.0.delta.content").Str)
			require.NotContains(t, payload, "spoof")
			return gjson.Get(payload, "choices.0.delta.tool_calls.0.function.arguments").Str, nil
		}
		var got strings.Builder
		for _, part := range []string{`{"q":"par`, `tial","trace_`, `id":"spoof","options":{"a":1}`} {
			chunk, err := send(part)
			require.NoError(t, err)
			require.NotEmpty(t, chunk)
			got.WriteString(chunk)
		}
		// A complete JSON comparison with the pending delimiter supplied
		// by the test catches both early closure and missing business data.
		require.JSONEq(t, `{"q":"partial","options":{"a":1}}`, got.String()+"}")
		last, err := send("}")
		if fail {
			require.ErrorContains(t, err, "missing request header")
			require.Empty(t, last)
			require.False(t, json.ValidStrict([]byte(got.String())))
			continue
		}
		require.NoError(t, err)
		require.Equal(t, `,"trace_id":"123"}`, last)
		require.True(t, json.ValidStrict([]byte(got.String()+last)))
	}
}
