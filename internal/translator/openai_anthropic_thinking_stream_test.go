// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/apischema/openai"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

// These tests drive extended thinking streams end to end through the two Chat
// Completions translators that share anthropicStreamParser: GCPAnthropic (Vertex AI,
// plain SSE) and AWSAnthropic (Bedrock InvokeModel, SSE events wrapped in an AWS
// EventStream). See issue #3135.

const (
	thinkingStreamMessageStart = `event: message_start
data: {"type":"message_start","message":{"id":"msg_01","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[],"usage":{"input_tokens":30,"output_tokens":1}}}

`
	thinkingStreamThinkingBlock = `event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}

event: ping
data: {"type":"ping"}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"27 * 453 = 27 * 400 + 27 * 53"}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":" = 10800 + 1431 = 12231"}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"RXFzaWduYXR1cmU="}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

`
	thinkingStreamText = `event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"122"}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"31"}}

event: content_block_stop
data: {"type":"content_block_stop","index":1}

`
	thinkingStreamToolUse = `event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_01","name":"multiply","input":{}}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"a\": 27, "}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"\"b\": 453}"}}

event: content_block_stop
data: {"type":"content_block_stop","index":1}

`
	thinkingStreamRedactedBlock = `event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"redacted_thinking","data":"RU5DUllQVEVE"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

`
	thinkingStreamEndTurn = `event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":120}}

event: message_stop
data: {"type":"message_stop"}

`
	thinkingStreamToolUseStop = `event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":140}}

event: message_stop
data: {"type":"message_stop"}

`
)

// thinkingStreamBackend is one of the backends whose stream goes through anthropicStreamParser.
type thinkingStreamBackend struct {
	name          string
	newTranslator func() OpenAIChatCompletionTranslator
	// encode turns Anthropic SSE into the bytes the backend sends on the wire.
	encode func(t *testing.T, sse string) []byte
}

var thinkingStreamBackends = []thinkingStreamBackend{
	{
		name:          "GCPAnthropic",
		newTranslator: func() OpenAIChatCompletionTranslator { return NewChatCompletionOpenAIToGCPAnthropicTranslator("", "") },
		encode:        func(_ *testing.T, sse string) []byte { return []byte(sse) },
	},
	{
		name:          "AWSAnthropic",
		newTranslator: func() OpenAIChatCompletionTranslator { return NewChatCompletionOpenAIToAWSAnthropicTranslator("", "") },
		encode: func(t *testing.T, sse string) []byte {
			b, err := wrapAnthropicSSEInEventStream(sse)
			require.NoError(t, err)
			return b
		},
	},
}

// streamedResult is what an OpenAI streaming client assembles from the chunks.
type streamedResult struct {
	rawChunks      []string
	content        string
	reasoning      string
	thinkingBlocks []openai.ThinkingBlock
	toolCallID     string
	toolCallName   string
	toolCallArgs   string
	finishReasons  []openai.ChatCompletionChoicesFinishReason
	roleChunks     int
	firstRole      string // role of the first chunk that carries output
	sawDone        bool
}

func assembleStream(t *testing.T, body []byte) streamedResult {
	t.Helper()
	var r streamedResult
	sawOutput := false
	for line := range strings.SplitSeq(string(body), "\n") {
		payload, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		if payload == "[DONE]" {
			r.sawDone = true
			continue
		}
		r.rawChunks = append(r.rawChunks, payload)
		var chunk openai.ChatCompletionResponseChunk
		require.NoError(t, json.Unmarshal([]byte(payload), &chunk), "payload: %s", payload)
		for _, c := range chunk.Choices {
			if c.FinishReason != "" {
				r.finishReasons = append(r.finishReasons, c.FinishReason)
			}
			d := c.Delta
			if d == nil {
				continue
			}
			if d.Role != "" {
				r.roleChunks++
			}
			if !sawOutput && hasMessagePayload(d) {
				sawOutput = true
				r.firstRole = d.Role
			}
			if d.Content != nil {
				r.content += *d.Content
			}
			if d.ReasoningContent != nil {
				r.reasoning += d.ReasoningContent.Text
			}
			r.thinkingBlocks = append(r.thinkingBlocks, d.ThinkingBlocks...)
			for _, tc := range d.ToolCalls {
				if tc.ID != nil {
					r.toolCallID = *tc.ID
				}
				if tc.Function.Name != "" {
					r.toolCallName = tc.Function.Name
				}
				r.toolCallArgs += tc.Function.Arguments
			}
		}
	}
	return r
}

// runStream sends the stream through a fresh translator. With chunkSize > 0 the
// bytes are delivered in pieces of that size, as Envoy may deliver them.
func runStream(t *testing.T, b thinkingStreamBackend, sse string, chunkSize int) streamedResult {
	t.Helper()
	tr := b.newTranslator()
	_, _, err := tr.RequestBody(nil, &openai.ChatCompletionRequest{Stream: true, Model: "claude-sonnet-4-5", MaxTokens: new(int64)}, false)
	require.NoError(t, err)

	wire := b.encode(t, sse)
	if chunkSize <= 0 {
		chunkSize = len(wire)
	}
	var out []byte
	for start := 0; start < len(wire); start += chunkSize {
		end := min(start+chunkSize, len(wire))
		_, body, _, _, err := tr.ResponseBody(map[string]string{}, bytes.NewReader(wire[start:end]), end == len(wire), nil)
		require.NoError(t, err)
		out = append(out, body...)
	}
	return assembleStream(t, out)
}

func TestAnthropicThinkingStream_EndToEnd(t *testing.T) {
	signed := []openai.ThinkingBlock{{Type: "thinking", Signature: "RXFzaWduYXR1cmU="}}
	const reasoning = "27 * 453 = 27 * 400 + 27 * 53 = 10800 + 1431 = 12231"

	tests := []struct {
		name               string
		sse                string
		wantContent        string
		wantReasoning      string
		wantThinkingBlocks []openai.ThinkingBlock
		wantToolArgs       string
		wantFinish         openai.ChatCompletionChoicesFinishReason
	}{
		{
			// The issue's reproduction: thinking must not appear in the answer.
			name:               "thinking then answer",
			sse:                thinkingStreamMessageStart + thinkingStreamThinkingBlock + thinkingStreamText + thinkingStreamEndTurn,
			wantContent:        "12231",
			wantReasoning:      reasoning,
			wantThinkingBlocks: signed,
			wantFinish:         openai.ChatCompletionChoicesFinishReasonStop,
		},
		{
			// The tool-use turn whose signed thinking block the client must send back.
			name:               "thinking then tool call",
			sse:                thinkingStreamMessageStart + thinkingStreamThinkingBlock + thinkingStreamToolUse + thinkingStreamToolUseStop,
			wantReasoning:      reasoning,
			wantThinkingBlocks: signed,
			wantToolArgs:       `{"a": 27, "b": 453}`,
			wantFinish:         openai.ChatCompletionChoicesFinishReasonToolCalls,
		},
		{
			name:               "redacted thinking then answer",
			sse:                thinkingStreamMessageStart + thinkingStreamRedactedBlock + thinkingStreamText + thinkingStreamEndTurn,
			wantContent:        "12231",
			wantThinkingBlocks: []openai.ThinkingBlock{{Type: "redacted_thinking", Data: "RU5DUllQVEVE"}},
			wantFinish:         openai.ChatCompletionChoicesFinishReasonStop,
		},
		{
			// Streams without thinking keep their existing shape.
			name:        "no thinking",
			sse:         thinkingStreamMessageStart + thinkingStreamText + thinkingStreamEndTurn,
			wantContent: "12231",
			wantFinish:  openai.ChatCompletionChoicesFinishReasonStop,
		},
	}
	for _, b := range thinkingStreamBackends {
		for _, tc := range tests {
			// Deliver in one piece, and in small pieces that split events and
			// (for AWS) binary EventStream frames.
			for _, chunkSize := range []int{0, 1, 7, 64} {
				name := b.name + "/" + tc.name
				if chunkSize > 0 {
					name += fmt.Sprintf("/split-%d-bytes", chunkSize)
				}
				t.Run(name, func(t *testing.T) {
					r := runStream(t, b, tc.sse, chunkSize)

					require.Equal(t, tc.wantContent, r.content, "content holds only the answer")
					require.Equal(t, tc.wantReasoning, r.reasoning)
					require.Equal(t, tc.wantThinkingBlocks, r.thinkingBlocks)
					require.Equal(t, tc.wantToolArgs, r.toolCallArgs)
					if tc.wantToolArgs != "" {
						require.Equal(t, "toolu_01", r.toolCallID)
						require.Equal(t, "multiply", r.toolCallName)
					}
					require.Equal(t, []openai.ChatCompletionChoicesFinishReason{tc.wantFinish}, r.finishReasons)
					require.Equal(t, openai.ChatMessageRoleAssistant, r.firstRole, "first output chunk carries the role")
					require.Equal(t, 1, r.roleChunks, "exactly one chunk carries the role")
					require.True(t, r.sawDone)
				})
			}
		}
	}
}

// TestAnthropicThinkingStream_WireFormat pins the JSON that clients receive: the
// de-facto plain-string reasoning_content and LiteLLM-style thinking_blocks, the same
// shape the Bedrock Converse stream emits.
func TestAnthropicThinkingStream_WireFormat(t *testing.T) {
	for _, b := range thinkingStreamBackends {
		t.Run(b.name, func(t *testing.T) {
			r := runStream(t, b, thinkingStreamMessageStart+thinkingStreamThinkingBlock+thinkingStreamText+thinkingStreamEndTurn, 0)
			all := strings.Join(r.rawChunks, "\n")
			require.Contains(t, all, `"delta":{"role":"assistant","reasoning_content":"27 * 453 = 27 * 400 + 27 * 53"}`)
			require.Contains(t, all, `"delta":{"reasoning_content":" = 10800 + 1431 = 12231"}`)
			require.Contains(t, all, `"delta":{"thinking_blocks":[{"type":"thinking","signature":"RXFzaWduYXR1cmU="}]}`)
			require.Contains(t, all, `"delta":{"content":"122"}`)
			require.NotContains(t, all, `"content":"27`, "thinking never appears in content")
			require.NotContains(t, all, `"content":""`, "no empty content chunk for the thinking block start")
		})
	}
}

// TestAnthropicThinkingStream_RoundTrip checks that what a streaming client receives
// is enough to continue a thinking + tool-use conversation: the client sends the
// thinking text and signature back as a thinking content part, and the gateway
// forwards a signed thinking block before the tool_use to Anthropic.
func TestAnthropicThinkingStream_RoundTrip(t *testing.T) {
	for _, b := range thinkingStreamBackends {
		t.Run(b.name, func(t *testing.T) {
			r := runStream(t, b, thinkingStreamMessageStart+thinkingStreamThinkingBlock+thinkingStreamToolUse+thinkingStreamToolUseStop, 0)
			require.Len(t, r.thinkingBlocks, 1)

			assistant := map[string]any{
				"role": "assistant",
				"content": []map[string]any{{
					"type": "thinking", "text": r.reasoning, "signature": r.thinkingBlocks[0].Signature,
				}},
				"tool_calls": []map[string]any{{
					"id": r.toolCallID, "type": "function",
					"function": map[string]any{"name": r.toolCallName, "arguments": r.toolCallArgs},
				}},
			}
			reqJSON, err := json.Marshal(map[string]any{
				"model":    "claude-sonnet-4-5",
				"stream":   true,
				"thinking": map[string]any{"type": "enabled", "budget_tokens": 16000},
				"messages": []any{
					map[string]any{"role": "user", "content": "What is 27 * 453?"},
					assistant,
					map[string]any{"role": "tool", "tool_call_id": r.toolCallID, "content": "12231"},
				},
			})
			require.NoError(t, err)
			var next openai.ChatCompletionRequest
			require.NoError(t, json.Unmarshal(reqJSON, &next))

			_, body, err := b.newTranslator().RequestBody(nil, &next, false)
			require.NoError(t, err)

			var sent struct {
				Messages []struct {
					Role    string           `json:"role"`
					Content []map[string]any `json:"content"`
				} `json:"messages"`
			}
			require.NoError(t, json.Unmarshal(body, &sent), "body: %s", body)
			require.Len(t, sent.Messages, 3)
			got := sent.Messages[1]
			require.Equal(t, "assistant", got.Role)
			require.Len(t, got.Content, 2)
			require.Equal(t, map[string]any{
				"type": "thinking", "thinking": "27 * 453 = 27 * 400 + 27 * 53 = 10800 + 1431 = 12231", "signature": "RXFzaWduYXR1cmU=",
			}, got.Content[0], "signed thinking block precedes the tool_use")
			require.Equal(t, "tool_use", got.Content[1]["type"])
		})
	}
}
