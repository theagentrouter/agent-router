// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/apischema/anthropic"
	"github.com/envoyproxy/ai-gateway/internal/apischema/awsbedrock"
	"github.com/envoyproxy/ai-gateway/internal/apischema/openai"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

func deterministicToolInputSample() (map[string]any, string) {
	input := map[string]any{
		"replace_all": false,
		"old_string":  "a<b",
		"new_string":  "b>a",
		"file_path":   "/src/a.go",
		"description": "rename",
		"nested": map[string]any{
			"z": 1,
			"a": 2,
			"m": 3,
		},
	}
	const want = `{"description":"rename","file_path":"/src/a.go","nested":{"a":2,"m":3,"z":1},"new_string":"b>a","old_string":"a<b","replace_all":false}`
	return input, want
}

func TestDeterministicToolCallArguments(t *testing.T) {
	input, wantArgs := deterministicToolInputSample()

	t.Run("AnthropicToOpenAI_RequestBody", func(t *testing.T) {
		tr := NewAnthropicToChatCompletionOpenAITranslator("v1", "")
		req := &anthropic.MessagesRequest{
			Model:     "m",
			MaxTokens: 16,
			Messages: []anthropic.MessageParam{
				{
					Role:    anthropic.MessageRoleUser,
					Content: anthropic.MessageContent{Text: "Rename a to b."},
				},
				{
					Role: anthropic.MessageRoleAssistant,
					Content: anthropic.MessageContent{
						Array: []anthropic.ContentBlockParam{
							{
								ToolUse: &anthropic.ToolUseBlockParam{
									Type:  "tool_use",
									ID:    "call_1",
									Name:  "Edit",
									Input: input,
								},
							},
						},
					},
				},
			},
		}

		for range 32 {
			_, newBody, err := tr.RequestBody(nil, req, false)
			require.NoError(t, err)

			var got openai.ChatCompletionRequest
			require.NoError(t, json.Unmarshal(newBody, &got))
			require.Len(t, got.Messages, 2)
			require.NotNil(t, got.Messages[1].OfAssistant)
			require.Len(t, got.Messages[1].OfAssistant.ToolCalls, 1)
			require.Equal(t, wantArgs, got.Messages[1].OfAssistant.ToolCalls[0].Function.Arguments) //nolint:testifylint // Exact string comparison verifies key order, which JSONEq ignores.
		}
	})

	t.Run("AnthropicToOpenAI_ResponseBody", func(t *testing.T) {
		tr := NewAnthropicToChatCompletionOpenAITranslator("v1", "")
		callID := "call_1"
		respBody, err := json.Marshal(openai.ChatCompletionResponse{
			ID:    "resp_1",
			Model: "m",
			Choices: []openai.ChatCompletionResponseChoice{
				{
					FinishReason: openai.ChatCompletionChoicesFinishReasonToolCalls,
					Message: openai.ChatCompletionResponseChoiceMessage{
						Role: openai.ChatMessageRoleAssistant,
						ToolCalls: []openai.ChatCompletionMessageToolCallParam{
							{
								ID:   &callID,
								Type: openai.ChatCompletionMessageToolCallTypeFunction,
								Function: openai.ChatCompletionMessageToolCallFunctionParam{
									Name:      "Edit",
									Arguments: `{"replace_all":false,"old_string":"a<b","new_string":"b>a","file_path":"/src/a.go","description":"rename","nested":{"z":1,"a":2,"m":3}}`,
								},
							},
						},
					},
				},
			},
		})
		require.NoError(t, err)

		wantFragment := `"input":` + wantArgs
		for range 32 {
			_, newBody, _, _, err := tr.ResponseBody(nil, bytes.NewReader(respBody), true, nil)
			require.NoError(t, err)
			require.Contains(t, string(newBody), wantFragment)
		}
	})

	t.Run("AnthropicToAWSBedrock_RequestBody", func(t *testing.T) {
		tr := NewAnthropicToAWSBedrockTranslator("")
		rawSchema := json.RawMessage(`{"type":"object","properties":{"z":{"type":"string"},"a":{"type":"string"}}}`)
		req := &anthropic.MessagesRequest{
			Model:     "anthropic.claude-3-5-sonnet",
			MaxTokens: 16,
			Tools: []anthropic.ToolUnion{
				{
					Tool: &anthropic.Tool{
						Type:        "custom",
						Name:        "Edit",
						InputSchema: rawSchema,
					},
				},
			},
			Messages: []anthropic.MessageParam{
				{
					Role:    anthropic.MessageRoleUser,
					Content: anthropic.MessageContent{Text: "Rename a to b."},
				},
				{
					Role: anthropic.MessageRoleAssistant,
					Content: anthropic.MessageContent{
						Array: []anthropic.ContentBlockParam{
							{
								ToolUse: &anthropic.ToolUseBlockParam{
									Type:  "tool_use",
									ID:    "call_1",
									Name:  "Edit",
									Input: input,
								},
							},
						},
					},
				},
			},
		}

		wantFragment := `"input":` + wantArgs
		for range 32 {
			_, newBody, err := tr.RequestBody(nil, req, false)
			require.NoError(t, err)
			bodyStr := string(newBody)
			require.Contains(t, bodyStr, wantFragment)
			// RawMessage input_schema must retain its original key order.
			require.Contains(t, bodyStr, string(rawSchema))
		}
	})

	t.Run("AnthropicToAWSBedrock_ResponseBody", func(t *testing.T) {
		tr := NewAnthropicToAWSBedrockTranslator("")
		stopReason := awsbedrock.StopReasonToolUse
		bedrockResp := awsbedrock.ConverseResponse{
			StopReason: &stopReason,
			Output: &awsbedrock.ConverseOutput{
				Message: awsbedrock.Message{
					Role: awsbedrock.ConversationRoleAssistant,
					Content: []*awsbedrock.ContentBlock{
						{
							ToolUse: &awsbedrock.ToolUseBlock{
								ToolUseID: "call_1",
								Name:      "Edit",
								Input:     input,
							},
						},
					},
				},
			},
		}
		respBytes, err := json.Marshal(bedrockResp)
		require.NoError(t, err)

		wantFragment := `"input":` + wantArgs
		for range 32 {
			_, newBody, _, _, err := tr.ResponseBody(nil, bytes.NewReader(respBytes), true, nil)
			require.NoError(t, err)
			require.Contains(t, string(newBody), wantFragment)
		}
	})

	t.Run("OpenAIToAWSBedrock_RequestAndResponse", func(t *testing.T) {
		tr := NewChatCompletionOpenAIToAWSBedrockTranslator("")
		callID := "call_1"
		openAIReq := &openai.ChatCompletionRequest{
			Model: "anthropic.claude-3-5-sonnet",
			Messages: []openai.ChatCompletionMessageParamUnion{
				{
					OfUser: &openai.ChatCompletionUserMessageParam{
						Role:    openai.ChatMessageRoleUser,
						Content: openai.StringOrUserRoleContentUnion{Value: "Rename a to b."},
					},
				},
				{
					OfAssistant: &openai.ChatCompletionAssistantMessageParam{
						Role: openai.ChatMessageRoleAssistant,
						ToolCalls: []openai.ChatCompletionMessageToolCallParam{
							{
								ID:   &callID,
								Type: openai.ChatCompletionMessageToolCallTypeFunction,
								Function: openai.ChatCompletionMessageToolCallFunctionParam{
									Name:      "Edit",
									Arguments: `{"replace_all":false,"old_string":"a<b","new_string":"b>a","file_path":"/src/a.go","description":"rename","nested":{"z":1,"a":2,"m":3}}`,
								},
							},
						},
					},
				},
			},
		}

		wantInputFragment := `"input":` + wantArgs
		for range 32 {
			_, newBody, err := tr.RequestBody(nil, openAIReq, false)
			require.NoError(t, err)
			require.Contains(t, string(newBody), wantInputFragment)
		}

		stopReason := awsbedrock.StopReasonToolUse
		bedrockResp := awsbedrock.ConverseResponse{
			StopReason: &stopReason,
			Output: &awsbedrock.ConverseOutput{
				Message: awsbedrock.Message{
					Role: awsbedrock.ConversationRoleAssistant,
					Content: []*awsbedrock.ContentBlock{
						{
							ToolUse: &awsbedrock.ToolUseBlock{
								ToolUseID: "call_1",
								Name:      "Edit",
								Input:     input,
							},
						},
					},
				},
			},
		}
		respBytes, err := json.Marshal(bedrockResp)
		require.NoError(t, err)

		for range 32 {
			_, newBody, _, _, err := tr.ResponseBody(nil, bytes.NewReader(respBytes), true, nil)
			require.NoError(t, err)

			var got openai.ChatCompletionResponse
			require.NoError(t, json.Unmarshal(newBody, &got))
			require.Len(t, got.Choices, 1)
			require.Len(t, got.Choices[0].Message.ToolCalls, 1)
			require.Equal(t, wantArgs, got.Choices[0].Message.ToolCalls[0].Function.Arguments) //nolint:testifylint // Exact string comparison verifies key order, which JSONEq ignores.
		}
	})

	t.Run("AnthropicStreamParser_ContentBlockStartInlineInput", func(t *testing.T) {
		eventData := []byte(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call_1","name":"Edit","input":{"replace_all":false,"old_string":"a<b","new_string":"b>a","file_path":"/src/a.go","description":"rename","nested":{"z":1,"a":2,"m":3}}}}`)
		for range 32 {
			parser := newAnthropicStreamParser("m")
			chunk, err := parser.handleAnthropicStreamEvent([]byte("content_block_start"), eventData)
			require.NoError(t, err)
			require.NotNil(t, chunk)
			require.Len(t, chunk.Choices, 1)
			require.Len(t, chunk.Choices[0].Delta.ToolCalls, 1)
			gotArgs := chunk.Choices[0].Delta.ToolCalls[0].Function.Arguments
			require.Equal(t, wantArgs, gotArgs) //nolint:testifylint // Exact string comparison verifies key order, which JSONEq ignores.
		}
	})

	t.Run("AnthropicContentBlockParam_MarshalJSON", func(t *testing.T) {
		toolUseBlock := anthropic.ContentBlockParam{
			ToolUse: &anthropic.ToolUseBlockParam{
				Type:  "tool_use",
				ID:    "call_1",
				Name:  "Edit",
				Input: input,
			},
		}
		serverToolUseBlock := anthropic.ContentBlockParam{
			ServerToolUse: &anthropic.ServerToolUseBlockParam{
				Type:  "server_tool_use",
				ID:    "srv_1",
				Name:  "web_search",
				Input: input,
			},
		}
		wantFragment := `"input":` + wantArgs
		for range 32 {
			b1, err := json.Marshal(&toolUseBlock)
			require.NoError(t, err)
			require.Contains(t, string(b1), wantFragment)

			b2, err := json.Marshal(&serverToolUseBlock)
			require.NoError(t, err)
			require.Contains(t, string(b2), wantFragment)
		}
	})
}
