// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator_test

import (
	"bufio"
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
	"github.com/tidwall/gjson"

	"github.com/envoyproxy/ai-gateway/internal/endpointspec"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/metrics"
	"github.com/envoyproxy/ai-gateway/internal/translator"
)

type spec[ReqT any, SpanT any] interface {
	ParseBody([]byte, bool) (internalapi.OriginalModel, *ReqT, bool, []byte, error)
	GetTranslator(filterapi.VersionedAPISchema, string) (translator.Translator[ReqT, SpanT], error)
}

// usage is the normalised usage a client or the gateway ends up with.
// -1 means the field was absent.
type usage struct {
	InTotal, Out, CacheRead, CacheWrite, C5m, C1h, Reasoning int
}

func (u usage) String() string {
	f := func(n int) string {
		if n < 0 {
			return "-"
		}
		return fmt.Sprint(n)
	}
	return fmt.Sprintf("in=%s out=%s read=%s write=%s 5m=%s 1h=%s reason=%s",
		f(u.InTotal), f(u.Out), f(u.CacheRead), f(u.CacheWrite), f(u.C5m), f(u.C1h), f(u.Reasoning))
}

func absent() usage { return usage{-1, -1, -1, -1, -1, -1, -1} }

func internalUsage(u metrics.TokenUsage) usage {
	out := absent()
	if v, ok := u.InputTokens(); ok {
		out.InTotal = int(v)
	}
	if v, ok := u.OutputTokens(); ok {
		out.Out = int(v)
	}
	if v, ok := u.CachedInputTokens(); ok {
		out.CacheRead = int(v)
	}
	if v, ok := u.CacheCreationInputTokens(); ok {
		out.CacheWrite = int(v)
	}
	if v, ok := u.ReasoningTokens(); ok {
		out.Reasoning = int(v)
	}
	return out
}

func sseData(b []byte) []string {
	var out []string
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		l := sc.Text()
		if strings.HasPrefix(l, "data:") {
			d := strings.TrimSpace(strings.TrimPrefix(l, "data:"))
			if d != "" && d != "[DONE]" {
				out = append(out, d)
			}
		}
	}
	return out
}

func getInt(r *gjson.Result, path string) (int, bool) {
	v := r.Get(path)
	return int(v.Int()), v.Exists()
}

// anthropicClientUsage folds message_start then message_delta usage the way
// the Anthropic SDKs do: later events override earlier fields they carry.
func anthropicClientUsage(b []byte) usage {
	u := absent()
	in, read, write := -1, -1, -1
	apply := func(r gjson.Result) {
		if v, ok := getInt(&r, "input_tokens"); ok {
			in = v
		}
		if v, ok := getInt(&r, "cache_read_input_tokens"); ok {
			read = v
		}
		if v, ok := getInt(&r, "cache_creation_input_tokens"); ok {
			write = v
		}
		if v, ok := getInt(&r, "output_tokens"); ok {
			u.Out = v
		}
		if v, ok := getInt(&r, "cache_creation.ephemeral_5m_input_tokens"); ok {
			u.C5m = v
		}
		if v, ok := getInt(&r, "cache_creation.ephemeral_1h_input_tokens"); ok {
			u.C1h = v
		}
	}
	for _, d := range sseData(b) {
		r := gjson.Parse(d)
		switch r.Get("type").String() {
		case "message_start":
			apply(r.Get("message.usage"))
		case "message_delta":
			apply(r.Get("usage"))
		}
	}
	if in >= 0 {
		u.InTotal = in + max(read, 0) + max(write, 0)
	}
	u.CacheRead, u.CacheWrite = read, write
	return u
}

func openAIChatClientUsage(b []byte) usage {
	u := absent()
	for _, d := range sseData(b) {
		r := gjson.Parse(d).Get("usage")
		if !r.Exists() || r.Type == gjson.Null {
			continue
		}
		u = absent()
		u.InTotal, _ = getInt(&r, "prompt_tokens")
		u.Out, _ = getInt(&r, "completion_tokens")
		if v, ok := getInt(&r, "prompt_tokens_details.cached_tokens"); ok {
			u.CacheRead = v
		}
		if v, ok := getInt(&r, "prompt_tokens_details.cache_write_tokens"); ok {
			u.CacheWrite = v
		}
		if v, ok := getInt(&r, "prompt_tokens_details.cache_creation_input_tokens"); ok {
			u.CacheWrite = v
		}
		if v, ok := getInt(&r, "completion_tokens_details.reasoning_tokens"); ok {
			u.Reasoning = v
		}
	}
	return u
}

func responsesClientUsage(b []byte) usage {
	u := absent()
	for _, d := range sseData(b) {
		r := gjson.Parse(d)
		if r.Get("type").String() != "response.completed" {
			continue
		}
		x := r.Get("response.usage")
		u.InTotal, _ = getInt(&x, "input_tokens")
		u.Out, _ = getInt(&x, "output_tokens")
		if v, ok := getInt(&x, "input_tokens_details.cached_tokens"); ok {
			u.CacheRead = v
		}
		if v, ok := getInt(&x, "output_tokens_details.reasoning_tokens"); ok {
			u.Reasoning = v
		}
	}
	return u
}

// streamRun feeds pre-cut reads through a fresh translator. internal folds the reads with
// Override like the processor does; perRead keeps each raw translator return.
type streamRun func(reads [][]byte) (client []byte, internal metrics.TokenUsage, perRead []metrics.TokenUsage, err error)

func newStreamRun[ReqT any, SpanT any](s spec[ReqT, SpanT], schema filterapi.VersionedAPISchema, req string, respHeaders map[string]string) streamRun {
	return func(reads [][]byte) ([]byte, metrics.TokenUsage, []metrics.TokenUsage, error) {
		var internal metrics.TokenUsage
		_, parsed, _, _, err := s.ParseBody([]byte(req), false)
		if err != nil {
			return nil, internal, nil, err
		}
		tr, err := s.GetTranslator(schema, "")
		if err != nil {
			return nil, internal, nil, err
		}
		if hs, ok := any(tr).(translator.RequestHeadersSetter); ok {
			hs.SetRequestHeaders(map[string]string{})
		}
		if _, _, err = tr.RequestBody([]byte(req), parsed, false); err != nil {
			return nil, internal, nil, err
		}
		if _, err = tr.ResponseHeaders(respHeaders); err != nil {
			return nil, internal, nil, err
		}
		var client bytes.Buffer
		var span SpanT
		perRead := make([]metrics.TokenUsage, 0, len(reads))
		for i, r := range reads {
			_, body, u, _, err := tr.ResponseBody(respHeaders, bytes.NewReader(r), i == len(reads)-1, span)
			if err != nil {
				return nil, internal, nil, err
			}
			if body == nil {
				body = r
			}
			client.Write(body)
			internal.Override(u)
			perRead = append(perRead, u)
		}
		return client.Bytes(), internal, perRead, nil
	}
}

type splitPlan struct {
	name  string
	reads [][]byte
}

func splits(events [][]byte) []splitPlan {
	one := bytes.Join(events, nil)
	plans := []splitPlan{{"all-in-one", [][]byte{one}}, {"one-per-read", events}}
	for i := 0; i+1 < len(events); i++ {
		var r [][]byte
		r = append(r, events[:i]...)
		r = append(r, append(append([]byte{}, events[i]...), events[i+1]...))
		r = append(r, events[i+2:]...)
		plans = append(plans, splitPlan{fmt.Sprintf("merge-%d+%d", i, i+1), r})
	}
	for i := range events {
		var r [][]byte
		r = append(r, events[:i]...)
		h := len(events[i]) / 2
		r = append(r, events[i][:h], events[i][h:])
		r = append(r, events[i+1:]...)
		plans = append(plans, splitPlan{fmt.Sprintf("halve-%d", i), r})
	}
	return plans
}

type streamCase struct {
	name    string
	run     streamRun
	events  [][]byte
	client  func([]byte) usage
	wantCli usage
	wantInt usage
}

func match(got, want usage) []string {
	var bad []string
	g := []int{got.InTotal, got.Out, got.CacheRead, got.CacheWrite, got.C5m, got.C1h, got.Reasoning}
	w := []int{want.InTotal, want.Out, want.CacheRead, want.CacheWrite, want.C5m, want.C1h, want.Reasoning}
	n := []string{"in", "out", "read", "write", "5m", "1h", "reason"}
	for i := range g {
		if w[i] != -2 && g[i] != w[i] {
			bad = append(bad, fmt.Sprintf("%s=%d want %d", n[i], g[i], w[i]))
		}
	}
	return bad
}

func assertStreamingTranslatorRegistryCovered(t *testing.T, cases []streamCase) {
	t.Helper()
	rows := make(map[string]bool, len(cases))
	for i := range cases {
		pair, _, _ := strings.Cut(cases[i].name, " ")
		rows[pair] = true
	}
	msg := endpointspec.MessagesEndpointSpec{}
	chat := endpointspec.ChatCompletionsEndpointSpec{}
	resp := endpointspec.ResponsesEndpointSpec{}
	schemas := []filterapi.VersionedAPISchema{
		{Name: filterapi.APISchemaOpenAI},
		{Name: filterapi.APISchemaCohere},
		{Name: filterapi.APISchemaAWSBedrock},
		{Name: filterapi.APISchemaAzureOpenAI, Version: "2024-10-21"},
		{Name: filterapi.APISchemaGCPVertexAI},
		{Name: filterapi.APISchemaGCPAnthropic, Version: "vertex-2023-10-16"},
		{Name: filterapi.APISchemaAnthropic},
		{Name: filterapi.APISchemaAWSAnthropic},
		{Name: filterapi.APISchemaAWSOpenAI},
		{Name: filterapi.APISchemaTypeSafe},
	}
	_, _, messageStreams, _, err := msg.ParseBody([]byte(msgStreamReq), false)
	if err != nil || !messageStreams {
		t.Fatalf("Messages stream request: streaming=%t, err=%v", messageStreams, err)
	}
	_, _, chatStreams, _, err := chat.ParseBody([]byte(chatStreamReq), false)
	if err != nil || !chatStreams {
		t.Fatalf("Chat stream request: streaming=%t, err=%v", chatStreams, err)
	}
	_, _, responseStreams, _, err := resp.ParseBody([]byte(`{"model":"gpt-5","stream":true,"input":"hi"}`), false)
	if err != nil || !responseStreams {
		t.Fatalf("Responses stream request: streaming=%t, err=%v", responseStreams, err)
	}
	for _, schema := range schemas {
		if _, err := msg.GetTranslator(schema, ""); err == nil {
			pair := "messages->" + string(schema.Name)
			if !rows[pair] {
				t.Errorf("streaming endpoint/schema pair %s has no split-matrix row", pair)
			}
		}
		if _, err := chat.GetTranslator(schema, ""); err == nil {
			pair := "chat->" + string(schema.Name)
			if !rows[pair] {
				t.Errorf("streaming endpoint/schema pair %s has no split-matrix row", pair)
			}
		}
		if _, err := resp.GetTranslator(schema, ""); err == nil {
			pair := "responses->" + string(schema.Name)
			if !rows[pair] {
				t.Errorf("streaming endpoint/schema pair %s has no split-matrix row", pair)
			}
		}
	}
}

func runStreamCases(t *testing.T, cases []streamCase) {
	for i := range cases {
		c := &cases[i]
		t.Run(c.name, func(t *testing.T) {
			var first string
			for _, plan := range splits(c.events) {
				client, internal, perRead, err := c.run(plan.reads)
				if err != nil {
					t.Errorf("%s: %v", plan.name, err)
					continue
				}
				// Without the processor's Override: a read returns usage only when it changed,
				// and the last usage returned is the complete total.
				var last metrics.TokenUsage
				for i, u := range perRead {
					if u.IsZero() {
						continue
					}
					if u == last {
						t.Errorf("%s: read %d repeated unchanged usage %s", plan.name, i, internalUsage(u))
					}
					last = u
				}
				if bad := match(internalUsage(last), c.wantInt); len(bad) > 0 {
					t.Errorf("%s: last translator usage %s; %s", plan.name, internalUsage(last), strings.Join(bad, ", "))
				}
				clientUsage := c.client(client)
				gatewayUsage := internalUsage(internal)
				if bad := match(clientUsage, c.wantCli); len(bad) > 0 {
					t.Errorf("%s: client usage %s; %s", plan.name, clientUsage, strings.Join(bad, ", "))
				}
				if bad := match(gatewayUsage, c.wantInt); len(bad) > 0 {
					t.Errorf("%s: gateway usage %s; %s", plan.name, gatewayUsage, strings.Join(bad, ", "))
				}
				current := fmt.Sprintf("client{%s}|gateway{%s}", clientUsage, gatewayUsage)
				if first == "" {
					first = current
				} else if current != first {
					t.Errorf("%s changed usage across read boundaries: %s != %s", plan.name, current, first)
				}
			}
		})
	}
}

func ebEvent(eventType string, payload string) []byte {
	var buf bytes.Buffer
	err := eventstream.NewEncoder().Encode(&buf, eventstream.Message{
		Headers: eventstream.Headers{
			{Name: ":event-type", Value: eventstream.StringValue(eventType)},
			{Name: ":content-type", Value: eventstream.StringValue("application/json")},
			{Name: ":message-type", Value: eventstream.StringValue("event")},
		},
		Payload: []byte(payload),
	})
	if err != nil {
		panic(err)
	}
	return buf.Bytes()
}

func sse(lines ...string) [][]byte {
	out := make([][]byte, len(lines))
	for i, l := range lines {
		out[i] = []byte(l)
	}
	return out
}

func wrapAnthropicEvents(events [][]byte) [][]byte {
	out := make([][]byte, 0, len(events))
	for _, event := range events {
		var eventType string
		for _, line := range bytes.Split(event, []byte("\n")) {
			if after, ok := bytes.CutPrefix(line, []byte("event: ")); ok {
				eventType = string(after)
				break
			}
		}
		data := sseData(event)
		if len(data) == 0 {
			continue
		}
		payload, err := json.Marshal(map[string][]byte{"bytes": []byte(data[0])})
		if err != nil {
			panic(err)
		}
		var buf bytes.Buffer
		err = eventstream.NewEncoder().Encode(&buf, eventstream.Message{
			Headers: eventstream.Headers{
				{Name: ":event-type", Value: eventstream.StringValue("chunk")},
				{Name: ":content-type", Value: eventstream.StringValue("application/json")},
				{Name: ":message-type", Value: eventstream.StringValue("event")},
				{Name: "event", Value: eventstream.StringValue(eventType)},
			},
			Payload: payload,
		})
		if err != nil {
			panic(err)
		}
		out = append(out, buf.Bytes())
	}
	return out
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

var (
	bedrockEvents = [][]byte{
		ebEvent("messageStart", `{"role":"assistant"}`),
		ebEvent("contentBlockDelta", `{"contentBlockIndex":0,"delta":{"text":"Hello"}}`),
		ebEvent("contentBlockStop", `{"contentBlockIndex":0}`),
		ebEvent("messageStop", `{"stopReason":"end_turn"}`),
		ebEvent("metadata", `{"usage":{"inputTokens":12,"outputTokens":34,"totalTokens":1246,"cacheReadInputTokens":1000,"cacheWriteInputTokens":200,"cacheDetails":[{"ttl":"5m","inputTokens":150},{"ttl":"1h","inputTokens":50}]},"metrics":{"latencyMs":120}}`),
	}
	openAIChatEvents = sse(
		"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"gpt-5\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n\n",
		"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"gpt-5\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hello\"}}]}\n\n",
		"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"gpt-5\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n",
		"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"gpt-5\",\"choices\":[],\"usage\":{\"prompt_tokens\":1212,\"completion_tokens\":34,\"total_tokens\":1246,\"prompt_tokens_details\":{\"cached_tokens\":1000},\"completion_tokens_details\":{\"reasoning_tokens\":20}}}\n\n",
		"data: [DONE]\n\n",
	)
	geminiEvents = sse(
		"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Hel\"}]}}],\"usageMetadata\":{\"promptTokenCount\":1212,\"totalTokenCount\":1212,\"cachedContentTokenCount\":1000},\"modelVersion\":\"gemini-3-pro-preview\"}\r\n\r\n",
		"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"lo\"}]}}],\"usageMetadata\":{\"promptTokenCount\":1212,\"candidatesTokenCount\":10,\"totalTokenCount\":1222,\"cachedContentTokenCount\":1000},\"modelVersion\":\"gemini-3-pro-preview\"}\r\n\r\n",
		"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":1212,\"candidatesTokenCount\":34,\"thoughtsTokenCount\":20,\"totalTokenCount\":1266,\"cachedContentTokenCount\":1000},\"modelVersion\":\"gemini-3-pro-preview\"}\r\n\r\n",
	)
	anthropicEvents = sse(
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-4-6\",\"content\":[],\"stop_reason\":null,\"usage\":{\"input_tokens\":12,\"cache_creation_input_tokens\":200,\"cache_read_input_tokens\":1000,\"cache_creation\":{\"ephemeral_5m_input_tokens\":150,\"ephemeral_1h_input_tokens\":50},\"output_tokens\":1}}}\n\n",
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Hello\"}}\n\n",
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\",\"stop_sequence\":null},\"usage\":{\"input_tokens\":12,\"cache_creation_input_tokens\":200,\"cache_read_input_tokens\":1000,\"output_tokens\":34}}\n\n",
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
	)
	responsesEvents = sse(
		"event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0,\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"status\":\"in_progress\",\"model\":\"gpt-5\",\"output\":[]}}\n\n",
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":1,\"item_id\":\"m1\",\"output_index\":0,\"content_index\":0,\"delta\":\"Hello\"}\n\n",
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":2,\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"gpt-5\",\"output\":[],\"usage\":{\"input_tokens\":1212,\"input_tokens_details\":{\"cached_tokens\":1000},\"output_tokens\":34,\"output_tokens_details\":{\"reasoning_tokens\":20},\"total_tokens\":1246}}}\n\n",
	)
)

const (
	msgStreamReq  = `{"model":"claude-opus-4-6","max_tokens":100,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
	chatStreamReq = `{"model":"claude-opus-4-6","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]}`
)

var awsAnthropicEvents = wrapAnthropicEvents(anthropicEvents)

func TestStreamUsageAcrossReadBoundaries(t *testing.T) {
	msg := endpointspec.MessagesEndpointSpec{}
	chat := endpointspec.ChatCompletionsEndpointSpec{}
	resp := endpointspec.ResponsesEndpointSpec{}
	ebHdr := map[string]string{"content-type": "application/vnd.amazon.eventstream", ":status": "200"}
	sseHdr := map[string]string{"content-type": "text/event-stream", ":status": "200"}
	gem := strings.Replace(chatStreamReq, "claude-opus-4-6", "gemini-3-pro-preview", 1)
	X := -2
	// Anthropic-shaped clients: in = uncached + read + write; output; cache read/write; TTL split when the provider reports it.
	anthWant := usage{1212, 34, 1000, 200, 150, 50, X}
	intWant := usage{1212, 34, 1000, 200, X, X, X}
	cases := []streamCase{
		{"messages->AWSBedrock (Converse)", newStreamRun(msg, filterapi.VersionedAPISchema{Name: filterapi.APISchemaAWSBedrock}, msgStreamReq, ebHdr), bedrockEvents, anthropicClientUsage, anthWant, intWant},
		{"messages->AWSAnthropic", newStreamRun(msg, filterapi.VersionedAPISchema{Name: filterapi.APISchemaAWSAnthropic}, msgStreamReq, ebHdr), awsAnthropicEvents, anthropicClientUsage, anthWant, intWant},
		{"messages->OpenAI", newStreamRun(msg, filterapi.VersionedAPISchema{Name: filterapi.APISchemaOpenAI}, msgStreamReq, sseHdr), openAIChatEvents, anthropicClientUsage, usage{1212, 34, 1000, X, X, X, X}, usage{1212, 34, 1000, X, X, X, 20}},
		{"messages->GCPAnthropic", newStreamRun(msg, filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPAnthropic, Version: "vertex-2023-10-16"}, msgStreamReq, sseHdr), anthropicEvents, anthropicClientUsage, anthWant, intWant},
		{"messages->Anthropic", newStreamRun(msg, filterapi.VersionedAPISchema{Name: filterapi.APISchemaAnthropic}, msgStreamReq, sseHdr), anthropicEvents, anthropicClientUsage, anthWant, intWant},
		{"chat->AWSBedrock (Converse)", newStreamRun(chat, filterapi.VersionedAPISchema{Name: filterapi.APISchemaAWSBedrock}, chatStreamReq, ebHdr), bedrockEvents, openAIChatClientUsage, usage{1212, 34, 1000, 200, X, X, X}, intWant},
		{"chat->AWSAnthropic", newStreamRun(chat, filterapi.VersionedAPISchema{Name: filterapi.APISchemaAWSAnthropic}, chatStreamReq, ebHdr), awsAnthropicEvents, openAIChatClientUsage, usage{1212, 34, 1000, X, X, X, X}, intWant},
		{"chat->GCPAnthropic", newStreamRun(chat, filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPAnthropic, Version: "vertex-2023-10-16"}, chatStreamReq, sseHdr), anthropicEvents, openAIChatClientUsage, usage{1212, 34, 1000, 200, X, X, X}, intWant},
		{"chat->GCPVertexAI (Gemini)", newStreamRun(chat, filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPVertexAI}, gem, sseHdr), geminiEvents, openAIChatClientUsage, usage{1212, 54, 1000, X, X, X, 20}, usage{1212, 54, 1000, X, X, X, 20}},
		{"chat->OpenAI", newStreamRun(chat, filterapi.VersionedAPISchema{Name: filterapi.APISchemaOpenAI}, chatStreamReq, sseHdr), openAIChatEvents, openAIChatClientUsage, usage{1212, 34, 1000, X, X, X, 20}, usage{1212, 34, 1000, X, X, X, 20}},
		{"chat->AWSOpenAI", newStreamRun(chat, filterapi.VersionedAPISchema{Name: filterapi.APISchemaAWSOpenAI}, chatStreamReq, sseHdr), openAIChatEvents, openAIChatClientUsage, usage{1212, 34, 1000, X, X, X, 20}, usage{1212, 34, 1000, X, X, X, 20}},
		{"chat->AzureOpenAI", newStreamRun(chat, filterapi.VersionedAPISchema{Name: filterapi.APISchemaAzureOpenAI, Version: "2024-10-21"}, chatStreamReq, sseHdr), openAIChatEvents, openAIChatClientUsage, usage{1212, 34, 1000, X, X, X, 20}, usage{1212, 34, 1000, X, X, X, 20}},
		{"responses->OpenAI", newStreamRun(resp, filterapi.VersionedAPISchema{Name: filterapi.APISchemaOpenAI}, `{"model":"gpt-5","stream":true,"input":"hi"}`, sseHdr), responsesEvents, responsesClientUsage, usage{1212, 34, 1000, X, X, X, 20}, usage{1212, 34, 1000, X, X, X, 20}},
		{"responses->AWSOpenAI", newStreamRun(resp, filterapi.VersionedAPISchema{Name: filterapi.APISchemaAWSOpenAI}, `{"model":"gpt-5","stream":true,"input":"hi"}`, sseHdr), responsesEvents, responsesClientUsage, usage{1212, 34, 1000, X, X, X, 20}, usage{1212, 34, 1000, X, X, X, 20}},
		{"responses->AzureOpenAI", newStreamRun(resp, filterapi.VersionedAPISchema{Name: filterapi.APISchemaAzureOpenAI, Version: "2024-10-21"}, `{"model":"gpt-5","stream":true,"input":"hi"}`, sseHdr), responsesEvents, responsesClientUsage, usage{1212, 34, 1000, X, X, X, 20}, usage{1212, 34, 1000, X, X, X, 20}},
		{"responses->AWSAnthropic", newStreamRun(resp, filterapi.VersionedAPISchema{Name: filterapi.APISchemaAWSAnthropic}, `{"model":"claude-opus-4-6","stream":true,"input":"hi"}`, ebHdr), awsAnthropicEvents, responsesClientUsage, usage{1212, 34, 1000, X, X, X, X}, intWant},
		{"responses->GCPAnthropic", newStreamRun(resp, filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPAnthropic, Version: "vertex-2023-10-16"}, `{"model":"claude-opus-4-6","stream":true,"input":"hi"}`, sseHdr), anthropicEvents, responsesClientUsage, usage{1212, 34, 1000, X, X, X, X}, intWant},
		{"responses->GCPVertexAI", newStreamRun(resp, filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPVertexAI}, `{"model":"gemini-3-pro-preview","stream":true,"input":"hi"}`, sseHdr), geminiEvents, responsesClientUsage, usage{1212, 54, 1000, X, X, X, 20}, usage{1212, 54, 1000, X, X, X, 20}},
	}
	t.Run("every streaming endpointspec pair has a matrix row", func(t *testing.T) {
		assertStreamingTranslatorRegistryCovered(t, cases)
	})
	runStreamCases(t, cases)
}

var _ = mustJSON

var anthropicEventsOutputOnlyDelta = func() [][]byte {
	ev := append([][]byte{}, anthropicEvents...)
	ev[4] = []byte("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\",\"stop_sequence\":null},\"usage\":{\"output_tokens\":34}}\n\n")
	return ev
}()

func TestStreamUsageWithOutputOnlyFinalDelta(t *testing.T) {
	msg := endpointspec.MessagesEndpointSpec{}
	chat := endpointspec.ChatCompletionsEndpointSpec{}
	sseHdr := map[string]string{"content-type": "text/event-stream", ":status": "200"}
	X := -2
	intWant := usage{1212, 34, 1000, 200, X, X, X}
	runStreamCases(t, []streamCase{
		{"messages->GCPAnthropic (delta=output only)", newStreamRun(msg, filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPAnthropic, Version: "vertex-2023-10-16"}, msgStreamReq, sseHdr), anthropicEventsOutputOnlyDelta, anthropicClientUsage, usage{1212, 34, 1000, 200, 150, 50, X}, intWant},
		{"messages->Anthropic (delta=output only)", newStreamRun(msg, filterapi.VersionedAPISchema{Name: filterapi.APISchemaAnthropic}, msgStreamReq, sseHdr), anthropicEventsOutputOnlyDelta, anthropicClientUsage, usage{1212, 34, 1000, 200, 150, 50, X}, intWant},
		{"chat->GCPAnthropic (delta=output only)", newStreamRun(chat, filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPAnthropic, Version: "vertex-2023-10-16"}, chatStreamReq, sseHdr), anthropicEventsOutputOnlyDelta, openAIChatClientUsage, usage{1212, 34, 1000, 200, X, X, X}, intWant},
	})
}

// Non-streaming: one read, whole body.
func TestNonStreamUsage(t *testing.T) {
	msg := endpointspec.MessagesEndpointSpec{}
	chat := endpointspec.ChatCompletionsEndpointSpec{}
	resp := endpointspec.ResponsesEndpointSpec{}
	js := map[string]string{"content-type": "application/json", ":status": "200"}
	bedrock := `{"output":{"message":{"role":"assistant","content":[{"text":"Hello"}]}},"stopReason":"end_turn","usage":{"inputTokens":12,"outputTokens":34,"totalTokens":1246,"cacheReadInputTokens":1000,"cacheWriteInputTokens":200,"cacheDetails":[{"ttl":"5m","inputTokens":150},{"ttl":"1h","inputTokens":50}]},"metrics":{"latencyMs":1}}`
	oai := `{"id":"c1","object":"chat.completion","created":1,"model":"gpt-5","choices":[{"index":0,"message":{"role":"assistant","content":"Hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1212,"completion_tokens":34,"total_tokens":1246,"prompt_tokens_details":{"cached_tokens":1000},"completion_tokens_details":{"reasoning_tokens":20}}}`
	gemini := `{"candidates":[{"content":{"role":"model","parts":[{"text":"Hello"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1212,"candidatesTokenCount":34,"thoughtsTokenCount":20,"totalTokenCount":1266,"cachedContentTokenCount":1000},"modelVersion":"gemini-3-pro-preview"}`
	anth := `{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-4-6","content":[{"type":"text","text":"Hello"}],"stop_reason":"end_turn","usage":{"input_tokens":12,"cache_creation_input_tokens":200,"cache_read_input_tokens":1000,"cache_creation":{"ephemeral_5m_input_tokens":150,"ephemeral_1h_input_tokens":50},"output_tokens":34}}`
	responses := `{"id":"resp_1","object":"response","status":"completed","model":"gpt-5","output":[],"usage":{"input_tokens":1212,"input_tokens_details":{"cached_tokens":1000},"output_tokens":34,"output_tokens_details":{"reasoning_tokens":20},"total_tokens":1246}}`
	msgReq := strings.Replace(msgStreamReq, `"stream":true,`, "", 1)
	chatReq := `{"model":"claude-opus-4-6","messages":[{"role":"user","content":"hi"}]}`
	gemChat := strings.Replace(chatReq, "claude-opus-4-6", "gemini-3-pro-preview", 1)
	anthCli := func(b []byte) usage {
		r := gjson.ParseBytes(b).Get("usage")
		u := absent()
		in, _ := getInt(&r, "input_tokens")
		u.CacheRead = -1
		if v, ok := getInt(&r, "cache_read_input_tokens"); ok {
			u.CacheRead = v
		}
		if v, ok := getInt(&r, "cache_creation_input_tokens"); ok {
			u.CacheWrite = v
		}
		u.InTotal = in + max(u.CacheRead, 0) + max(u.CacheWrite, 0)
		u.Out, _ = getInt(&r, "output_tokens")
		if v, ok := getInt(&r, "cache_creation.ephemeral_5m_input_tokens"); ok {
			u.C5m = v
		}
		if v, ok := getInt(&r, "cache_creation.ephemeral_1h_input_tokens"); ok {
			u.C1h = v
		}
		return u
	}
	oaiCli := func(b []byte) usage {
		return openAIChatClientUsage([]byte("data: " + string(b) + "\n\n"))
	}
	respCli := func(b []byte) usage {
		return responsesClientUsage([]byte("data: " + `{"type":"response.completed","response":` + string(b) + "}\n\n"))
	}
	one := func(s string) [][]byte { return [][]byte{[]byte(s)} }
	X := -2
	cases := []streamCase{
		{"messages->AWSBedrock", newStreamRun(msg, filterapi.VersionedAPISchema{Name: filterapi.APISchemaAWSBedrock}, msgReq, js), one(bedrock), anthCli, usage{1212, 34, 1000, 200, 150, 50, X}, usage{1212, 34, 1000, 200, X, X, X}},
		{"messages->OpenAI", newStreamRun(msg, filterapi.VersionedAPISchema{Name: filterapi.APISchemaOpenAI}, msgReq, js), one(oai), anthCli, usage{1212, 34, 1000, X, X, X, X}, usage{1212, 34, 1000, X, X, X, 20}},
		{"messages->GCPAnthropic", newStreamRun(msg, filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPAnthropic, Version: "vertex-2023-10-16"}, msgReq, js), one(anth), anthCli, usage{1212, 34, 1000, 200, 150, 50, X}, usage{1212, 34, 1000, 200, X, X, X}},
		{"messages->Anthropic", newStreamRun(msg, filterapi.VersionedAPISchema{Name: filterapi.APISchemaAnthropic}, msgReq, js), one(anth), anthCli, usage{1212, 34, 1000, 200, 150, 50, X}, usage{1212, 34, 1000, 200, X, X, X}},
		{"chat->AWSBedrock", newStreamRun(chat, filterapi.VersionedAPISchema{Name: filterapi.APISchemaAWSBedrock}, chatReq, js), one(bedrock), oaiCli, usage{1212, 34, 1000, 200, X, X, X}, usage{1212, 34, 1000, 200, X, X, X}},
		{"chat->GCPAnthropic", newStreamRun(chat, filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPAnthropic, Version: "vertex-2023-10-16"}, chatReq, js), one(anth), oaiCli, usage{1212, 34, 1000, 200, X, X, X}, usage{1212, 34, 1000, 200, X, X, X}},
		{"chat->GCPVertexAI", newStreamRun(chat, filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPVertexAI}, gemChat, js), one(gemini), oaiCli, usage{1212, 54, 1000, X, X, X, 20}, usage{1212, 54, 1000, X, X, X, 20}},
		{"chat->OpenAI", newStreamRun(chat, filterapi.VersionedAPISchema{Name: filterapi.APISchemaOpenAI}, chatReq, js), one(oai), oaiCli, usage{1212, 34, 1000, X, X, X, 20}, usage{1212, 34, 1000, X, X, X, 20}},
		{"responses->OpenAI", newStreamRun(resp, filterapi.VersionedAPISchema{Name: filterapi.APISchemaOpenAI}, `{"model":"gpt-5","input":"hi"}`, js), one(responses), respCli, usage{1212, 34, 1000, X, X, X, 20}, usage{1212, 34, 1000, X, X, X, 20}},
	}
	for i := range cases {
		cases[i].events = cases[i].events[:1]
	}
	runNonStream(t, cases)
}

func runNonStream(t *testing.T, cases []streamCase) {
	for i := range cases {
		c := &cases[i]
		t.Run(c.name, func(t *testing.T) {
			client, internal, _, err := c.run(c.events)
			if err != nil {
				t.Fatal(err)
			}
			clientUsage := c.client(client)
			gatewayUsage := internalUsage(internal)
			if bad := match(clientUsage, c.wantCli); len(bad) > 0 {
				t.Errorf("client usage %s; %s", clientUsage, strings.Join(bad, ", "))
			}
			if bad := match(gatewayUsage, c.wantInt); len(bad) > 0 {
				t.Errorf("gateway usage %s; %s", gatewayUsage, strings.Join(bad, ", "))
			}
		})
	}
}
