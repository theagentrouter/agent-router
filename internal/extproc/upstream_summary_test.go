// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extproc

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSummarizeUpstreamRequest(t *testing.T) {
	tests := []struct {
		name, body, path, want string
	}{
		{
			name: "Bedrock Converse",
			body: `{"inferenceConfig":{"maxTokens":32000},"additionalModelRequestFields":{"output_config":{"effort":"high"}},"system":[{"text":"secret system text","cachePoint":{"type":"default","ttl":"1h"}}],"messages":[{"content":[{"text":"secret user text","cachePoint":{"type":"default","ttl":"1h"}}]}],"toolConfig":{"tools":[{"toolSpec":{"name":"lookup","description":"secret tool description","inputSchema":{"json":{"properties":{"secret":{"type":"string","default":"secret schema value"}}}}}},{"toolSpec":{"name":"write","description":"another secret","inputSchema":{"json":{"properties":{"secret":"secret schema value"}}}}}]}}`,
			path: "/model/anthropic.claude-v3/invoke",
			want: "path=/model/anthropic.claude-v3/invoke, additionalModelRequestFields.output_config.effort=high, cachePoint (2), cachePoint.ttl=1h (2), cachePoint.type=default (2), inferenceConfig.maxTokens=32000, toolConfig.tools[] (2)",
		},
		{
			name: "Anthropic Messages",
			body: `{"max_tokens":2048,"thinking":{"type":"adaptive","budget_tokens":4000},"tool_choice":{"type":"tool","name":"lookup"},"tools":[{"name":"lookup","description":"secret tool","input_schema":{"properties":{"secret":"schema secret"}}}],"messages":[{"content":[{"type":"text","text":"message secret"},{"type":"thinking","text":"thinking secret"}]}],"system":"system secret","cache_control":{"type":"ephemeral","ttl":"1h"}}`,
			path: "/v1/messages",
			want: "path=/v1/messages, cache_control, cache_control.ttl=1h, cache_control.type=ephemeral, max_tokens=2048, thinking.budget_tokens=4000, thinking.type=adaptive, tool_choice.type=tool, tools[]",
		},
		{
			name: "OpenAI chat",
			body: `{"max_completion_tokens":99,"reasoning_effort":"high","top_p":0.5,"parallel_tool_calls":true,"tools":[{"type":"function","function":{"name":"lookup","description":"secret tool","parameters":{"properties":{"secret":{"type":"string"}}}}}],"messages":[{"role":"user","content":"message secret"}]}`,
			path: "/v1/chat/completions",
			want: "path=/v1/chat/completions, max_completion_tokens=99, parallel_tool_calls=true, reasoning_effort=high, tools[], top_p=0.5",
		},
		{
			name: "OpenAI chat scalar tool choice",
			body: `{"tool_choice":"none","tools":[{"type":"function","function":{"name":"lookup"}}]}`,
			path: "/v1/chat/completions",
			want: "path=/v1/chat/completions, tool_choice=none, tools[]",
		},
		{
			name: "tool call payloads are not settings",
			body: `{"max_tokens":5,"messages":[{"role":"assistant","content":[{"type":"tool_use","name":"lookup","input":{"ttl":"secret ttl","temperature":"secret temperature"}}]}],"contents":[{"parts":[{"functionCall":{"name":"lookup","args":{"ttl":"secret"}}},{"functionResponse":{"name":"lookup","response":{"stream":"secret"}}}]}]}`,
			path: "/v1/messages",
			want: "path=/v1/messages, max_tokens=5",
		},
		{
			name: "OpenAI metadata is not a setting",
			body: `{"max_completion_tokens":5,"metadata":{"ttl":"secret ttl","temperature":"secret temperature"}}`,
			path: "/v1/chat/completions",
			want: "path=/v1/chat/completions, max_completion_tokens=5",
		},
		{
			name: "Gemini output token limit",
			body: `{"generationConfig":{"maxOutputTokens":128}}`,
			path: "/v1/messages",
			want: "path=/v1/messages, generationConfig.maxOutputTokens=128",
		},
		{
			name: "Gemini reasoning settings without request payload",
			body: `{"generationConfig":{"thinkingConfig":{"thinkingLevel":"HIGH"}},"toolConfig":{"functionCallingConfig":{"mode":"ANY"}},"tools":[{"functionDeclarations":[{"name":"secret_tool","description":"secret tool","parameters":{"properties":{"secret":{"type":"string"}}}},{"name":"another"}]},{"googleSearch":{}}],"messages":[{"content":[{"mode":"secret mode","text":"secret prompt"}]}],"metadata":{"mode":"secret metadata"}}`,
			path: "/v1beta/models/m:generateContent",
			want: "path=/v1beta/models/m:generateContent, generationConfig.thinkingConfig.thinkingLevel=HIGH, toolConfig.functionCallingConfig.mode=ANY, tools[] (3)",
		},
		{
			name: "Gemini explicit thinking budget",
			body: `{"generationConfig":{"thinkingConfig":{"thinkingBudget":2048}},"metadata":{"thinkingBudget":"secret"}}`,
			path: "/v1beta/models/m:generateContent",
			want: "path=/v1beta/models/m:generateContent, generationConfig.thinkingConfig.thinkingBudget=2048",
		},
		{
			name: "Converse translated reasoning effort",
			body: `{"additionalModelRequestFields":{"reasoning_config":"low"},"messages":[{"content":[{"reasoning_config":"secret"}]}]}`,
			path: "/model/m/converse",
			want: "path=/model/m/converse, additionalModelRequestFields.reasoning_config=low",
		},
		{
			name: "Converse request metadata is not a setting",
			body: `{"inferenceConfig":{"maxTokens":5},"requestMetadata":{"ttl":"secret ttl","stream":"secret stream","cachePoint":{"type":"secret type"}}}`,
			path: "/model/m/converse",
			want: "path=/model/m/converse, inferenceConfig.maxTokens=5",
		},
		{
			name: "Converse cached tool",
			body: `{"toolConfig":{"tools":[{"toolSpec":{"name":"lookup","description":"secret"}},{"cachePoint":{"type":"default","ttl":"1h"}}]}}`,
			path: "/model/m/converse",
			want: "path=/model/m/converse, toolConfig.tools[], toolConfig.tools[].cachePoint, toolConfig.tools[].cachePoint.ttl=1h, toolConfig.tools[].cachePoint.type=default",
		},
		{
			name: "Anthropic cached tool",
			body: `{"tools":[{"name":"lookup","input_schema":{"properties":{"secret":{}}},"cache_control":{"type":"ephemeral","ttl":"1h"}},{"name":"another"}]}`,
			path: "/v1/messages",
			want: "path=/v1/messages, tools[] (2), tools[].cache_control, tools[].cache_control.ttl=1h, tools[].cache_control.type=ephemeral",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			summary := summarizeUpstreamRequest([]byte(tt.body), tt.path)
			require.Equal(t, tt.want, summary)
			for _, secret := range []string{"secret", "lookup", "another"} {
				require.NotContains(t, summary, secret)
			}
		})
	}
}

func TestSummarizeUpstreamRequestSkipsNonJSON(t *testing.T) {
	for _, body := range []string{"", "  \n\t[]", "not json", " null", "  \"text\""} {
		require.Empty(t, summarizeUpstreamRequest([]byte(body), "/path"), "body: %q", body)
	}
}

func TestSummarizeUpstreamRequestCap(t *testing.T) {
	for _, tc := range []struct {
		count       int
		wantMore    string
		wantEntries int
	}{
		{count: 0},
		{count: 1, wantEntries: 2},
		{count: 32, wantEntries: 32, wantMore: "and 1 more"},
		{count: 33, wantEntries: 32, wantMore: "and 2 more"},
		{count: 1000, wantEntries: 32, wantMore: "and 969 more"},
	} {
		t.Run(fmt.Sprint(tc.count), func(t *testing.T) {
			var body strings.Builder
			body.WriteString(`{"system":[`)
			for i := range tc.count {
				if i > 0 {
					body.WriteByte(',')
				}
				fmt.Fprintf(&body, `{"cachePoint":{"ttl":"v%04d"}}`, i)
			}
			body.WriteString(`]}`)
			got := summarizeUpstreamRequest([]byte(body.String()), "/cache")
			if tc.count == 0 {
				require.Equal(t, "path=/cache", got)
				return
			}
			parts := strings.Split(got, ", ")
			if tc.wantMore != "" {
				require.Equal(t, tc.wantMore, parts[len(parts)-1])
				parts = parts[:len(parts)-1]
			}
			require.Len(t, parts, tc.wantEntries+1, "includes path prefix")
			if tc.count == 1 {
				require.Equal(t, "path=/cache, cachePoint, cachePoint.ttl=v0000", got)
			}
		})
	}
}

func TestSummarizeUpstreamRequestMixedDedupeAndTruncation(t *testing.T) {
	body := `{"cachePoint":{"ttl":"` + strings.Repeat("x", 70) + `"},"cachePoint":{"ttl":"` + strings.Repeat("x", 70) + `"},"toolConfig":{"tools":[{},{}]},"max_tokens":7}`
	got := summarizeUpstreamRequest([]byte(body), "/mixed")
	require.Equal(t, "path=/mixed, cachePoint (2), cachePoint.ttl="+strings.Repeat("x", 63)+"… (2), max_tokens=7, toolConfig.tools[] (2)", got)
}

func BenchmarkSummarizeUpstreamRequest1MiB(b *testing.B) {
	body := []byte(`{"max_tokens":128,"messages":[{"content":"` + strings.Repeat("x", 1<<20) + `"}],"tools":[{},{}]}`)
	b.ReportAllocs()
	b.SetBytes(int64(len(body)))
	b.ResetTimer()
	for b.Loop() {
		summarizeUpstreamRequest(body, "/v1/messages")
	}
}

func BenchmarkBuildUpstreamRequestSummaryDisabled1MiB(b *testing.B) {
	UpstreamRequestSummary = false
	body := []byte(`{"max_tokens":128,"messages":[{"content":"` + strings.Repeat("x", 1<<20) + `"}],"tools":[{},{}]}`)
	b.ReportAllocs()
	b.SetBytes(int64(len(body)))
	b.ResetTimer()
	for b.Loop() {
		buildUpstreamRequestSummaryDynamicMetadata(body, "/v1/messages")
	}
}
