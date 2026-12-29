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
	"k8s.io/utils/ptr"

	"github.com/envoyproxy/ai-gateway/internal/apischema/openai"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

// Newer Claude models can stop a structured output or strict tool call response with
// stop_reason "schema_enforcement_failed" (HTTP 200). The translators must pass it on as a
// finish reason instead of failing the request.
// https://platform.claude.com/docs/en/build-with-claude/structured-outputs/later-models

const (
	schemaEnforcementFailedMessage = `{"id":"msg_01","type":"message","role":"assistant","model":"claude","content":[{"type":"text","text":"{\"city\":"}],"stop_reason":"schema_enforcement_failed","stop_sequence":null,"usage":{"input_tokens":30,"output_tokens":5}}`

	schemaEnforcementFailedStream = `event: message_start
data: {"type":"message_start","message":{"id":"msg_01","type":"message","role":"assistant","model":"claude","content":[],"usage":{"input_tokens":30,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"{\"city\":"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"schema_enforcement_failed","stop_sequence":null},"usage":{"output_tokens":5}}

event: message_stop
data: {"type":"message_stop"}

`
)

func TestChatCompletionAnthropicSchemaEnforcementFailed(t *testing.T) {
	for _, b := range thinkingStreamBackends {
		t.Run(b.name+"/non-stream", func(t *testing.T) {
			tr := b.newTranslator()
			_, _, err := tr.RequestBody(nil, &openai.ChatCompletionRequest{Model: "claude", MaxTokens: ptr.To(int64(100))}, false)
			require.NoError(t, err)
			_, body, _, _, err := tr.ResponseBody(map[string]string{}, strings.NewReader(schemaEnforcementFailedMessage), true, nil)
			require.NoError(t, err)
			var resp openai.ChatCompletionResponse
			require.NoError(t, json.Unmarshal(body, &resp))
			require.Len(t, resp.Choices, 1)
			require.Equal(t, openai.ChatCompletionChoicesFinishReasonSchemaEnforcementFailed, resp.Choices[0].FinishReason)
			require.Equal(t, `{"city":`, *resp.Choices[0].Message.Content)
		})
		for _, chunkSize := range []int{0, 7} {
			t.Run(fmt.Sprintf("%s/stream/chunk=%d", b.name, chunkSize), func(t *testing.T) {
				got := runStream(t, b, schemaEnforcementFailedStream, chunkSize)
				require.Equal(t, []openai.ChatCompletionChoicesFinishReason{openai.ChatCompletionChoicesFinishReasonSchemaEnforcementFailed}, got.finishReasons)
				require.Equal(t, `{"city":`, got.content)
				require.True(t, got.sawDone)
			})
		}
	}
}

func TestResponsesViaChatCompletion_AnthropicSchemaEnforcementFailed(t *testing.T) {
	for _, b := range thinkingStreamBackends {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", b.name, stream), func(t *testing.T) {
				translator := NewResponsesViaChatCompletionTranslator(b.newTranslator())
				_, _, err := translator.RequestBody(nil, &openai.ResponseRequest{Model: "claude", Stream: stream}, false)
				require.NoError(t, err)
				wire := []byte(schemaEnforcementFailedMessage)
				if stream {
					wire = b.encode(t, schemaEnforcementFailedStream)
				}
				_, out, _, _, err := translator.ResponseBody(nil, bytes.NewReader(wire), true, nil)
				require.NoError(t, err)
				var response openai.Response
				if stream {
					events := parseSSEEventsFromBytes(out)
					require.Equal(t, "response.failed", events[len(events)-1].eventType)
					var terminal struct {
						Response openai.Response `json:"response"`
					}
					require.NoError(t, json.Unmarshal([]byte(events[len(events)-1].data), &terminal))
					response = terminal.Response
				} else {
					require.NoError(t, json.Unmarshal(out, &response))
				}
				require.Equal(t, "failed", response.Status)
				require.Equal(t, "server_error", response.Error.Code)
				require.Empty(t, response.IncompleteDetails.Reason)
				require.Equal(t, "incomplete", response.Output[0].OfOutputMessage.Status)
			})
		}
	}
}
