// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	"github.com/envoyproxy/ai-gateway/internal/apischema/openai"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/metrics"
	"github.com/envoyproxy/ai-gateway/internal/tracing/tracingapi"
)

type responsesBridgeBodyCall struct {
	body []byte
	err  error
}

type responsesBridgeTestTranslator struct {
	OpenAIChatCompletionTranslator
	requestBody       []byte
	forceBodyMutation bool
	responseBodyCalls []responsesBridgeBodyCall
}

func (s *responsesBridgeTestTranslator) RequestBody(_ []byte, _ *openai.ChatCompletionRequest, forceBodyMutation bool) ([]internalapi.Header, []byte, error) {
	s.forceBodyMutation = forceBodyMutation
	return nil, s.requestBody, nil
}

func (s *responsesBridgeTestTranslator) ResponseBody(_ map[string]string, _ io.Reader, _ bool, _ tracingapi.ChatCompletionSpan) ([]internalapi.Header, []byte, metrics.TokenUsage, string, error) {
	call := s.responseBodyCalls[0]
	s.responseBodyCalls = s.responseBodyCalls[1:]
	return nil, call.body, metrics.TokenUsage{}, "model", call.err
}

type recordingResponsesSpan struct {
	tracingapi.ResponsesSpan
	response *openai.Response
	chunks   []*openai.ResponseStreamEventUnion
}

func (s *recordingResponsesSpan) RecordResponse(response *openai.Response) {
	s.response = response
}

func (s *recordingResponsesSpan) RecordResponseChunk(chunk *openai.ResponseStreamEventUnion) {
	s.chunks = append(s.chunks, chunk)
}

func TestResponsesViaChatCompletion_RequestMutation(t *testing.T) {
	for _, force := range []bool{false, true} {
		inner := &responsesBridgeTestTranslator{requestBody: []byte(`{"messages":[]}`)}
		translator := NewResponsesViaChatCompletionTranslator(inner)
		_, body, err := translator.RequestBody(nil, &openai.ResponseRequest{Model: "model"}, force)
		require.NoError(t, err)
		require.True(t, inner.forceBodyMutation, "bridging must always return the converted body")
		require.Equal(t, inner.requestBody, body)
	}
	for _, empty := range [][]byte{nil, {}} {
		translator := NewResponsesViaChatCompletionTranslator(&responsesBridgeTestTranslator{requestBody: empty})
		headers, body, err := translator.RequestBody(nil, &openai.ResponseRequest{Model: "model"}, true)
		require.ErrorContains(t, err, "empty request body")
		require.Nil(t, headers)
		require.Nil(t, body)
	}
	for _, inner := range []OpenAIChatCompletionTranslator{
		NewChatCompletionOpenAIToOpenAITranslator("v1", ""),
		NewChatCompletionOpenAIToAzureOpenAITranslator("2025-03-01-preview", ""),
	} {
		translator := NewResponsesViaChatCompletionTranslator(inner)
		_, body, err := translator.RequestBody(nil, &openai.ResponseRequest{Model: "model", Input: openai.ResponseNewParamsInputUnion{OfString: ptr.To("Hello")}}, false)
		require.NoError(t, err)
		var request openai.ChatCompletionRequest
		require.NoError(t, json.Unmarshal(body, &request))
		require.Equal(t, "Hello", request.Messages[0].OfUser.Content.Value)
	}
}

func TestResponsesViaChatCompletion_StreamTermination(t *testing.T) {
	const first = "data: {\"id\":\"chat_1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hello\"}}]}\n\n"
	const finish = `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`
	const usage = "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n"
	for _, tc := range []struct {
		name, stream string
		hasUsage     bool
	}{
		{"no usage", first + finish + "\n\ndata: [DONE]\n\n", false},
		{"no trailing newline", first + finish, false},
		{"usage before finish", first + usage + finish, true},
		{"usage after finish", first + finish + "\n\n" + usage, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inner := &responsesBridgeTestTranslator{requestBody: []byte(`{}`), responseBodyCalls: []responsesBridgeBodyCall{{body: []byte(tc.stream)}, {body: []byte{}}}}
			translator := NewResponsesViaChatCompletionTranslator(inner)
			_, _, err := translator.RequestBody(nil, &openai.ResponseRequest{Model: "model", Stream: true}, false)
			require.NoError(t, err)
			span := &recordingResponsesSpan{}
			_, body, _, _, err := translator.ResponseBody(nil, strings.NewReader("ignored"), true, span)
			require.NoError(t, err)
			events := parseSSEEventsFromBytes(body)
			require.Equal(t, "response.completed", events[len(events)-1].eventType)
			require.Len(t, span.chunks, len(events))
			for i, chunk := range span.chunks {
				data, marshalErr := json.Marshal(chunk)
				require.NoError(t, marshalErr)
				require.JSONEq(t, events[i].data, string(data))
			}
			var terminal openai.ResponseCompletedEvent
			require.NoError(t, json.Unmarshal([]byte(events[len(events)-1].data), &terminal))
			require.Equal(t, "Hello", terminal.Response.Output[0].OfOutputMessage.Content.OfContentArray[0].OfOutputText.Text)
			if tc.hasUsage {
				require.NotNil(t, terminal.Response.Usage)
				require.EqualValues(t, 10, terminal.Response.Usage.InputTokens)
				require.EqualValues(t, 5, terminal.Response.Usage.OutputTokens)
				require.EqualValues(t, 15, terminal.Response.Usage.TotalTokens)
			} else {
				require.Nil(t, terminal.Response.Usage)
			}
			_, repeated, _, _, err := translator.ResponseBody(nil, strings.NewReader("ignored"), true, nil)
			require.NoError(t, err)
			require.Empty(t, repeated, "terminal event must only be sent once")
		})
	}
}

func TestResponsesViaChatCompletion_AbortedStream(t *testing.T) {
	inner := &responsesBridgeTestTranslator{requestBody: []byte(`{}`), responseBodyCalls: []responsesBridgeBodyCall{{body: []byte("data: {\"id\":\"chat_1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"}}]}\n\n")}}}
	translator := NewResponsesViaChatCompletionTranslator(inner)
	_, _, err := translator.RequestBody(nil, &openai.ResponseRequest{Model: "model", Stream: true}, false)
	require.NoError(t, err)
	_, body, _, _, err := translator.ResponseBody(nil, strings.NewReader("ignored"), true, nil)
	require.NoError(t, err)
	events := parseSSEEventsFromBytes(body)
	require.Equal(t, "response.failed", events[len(events)-1].eventType)
	var terminal openai.ResponseFailedEvent
	require.NoError(t, json.Unmarshal([]byte(events[len(events)-1].data), &terminal))
	require.Equal(t, "failed", terminal.Response.Status)
	require.Equal(t, "server_error", terminal.Response.Error.Code)
	require.Equal(t, "incomplete", terminal.Response.Output[0].OfOutputMessage.Status)
}

func TestResponsesViaChatCompletion_BedrockWithoutUsage(t *testing.T) {
	var stream bytes.Buffer
	for _, event := range []struct{ eventType, payload string }{
		{"messageStart", `{"role":"assistant"}`},
		{"contentBlockDelta", `{"contentBlockIndex":0,"delta":{"text":"Hello"}}`},
		{"messageStop", `{"stopReason":"end_turn"}`},
		{"metadata", `{"metrics":{"latencyMs":1}}`},
	} {
		writeEventStreamMessage(t, &stream, event.eventType, []byte(event.payload))
	}
	translator := NewResponsesViaChatCompletionTranslator(NewChatCompletionOpenAIToAWSBedrockTranslator(""))
	_, _, err := translator.RequestBody(nil, &openai.ResponseRequest{Model: "claude-sonnet-4", Stream: true, Input: openai.ResponseNewParamsInputUnion{OfString: ptr.To("hello")}}, false)
	require.NoError(t, err)
	var output []byte
	for i, b := range stream.Bytes() {
		_, body, _, _, responseErr := translator.ResponseBody(nil, bytes.NewReader([]byte{b}), i == stream.Len()-1, nil)
		require.NoError(t, responseErr)
		require.NotNil(t, body, "buffered provider bytes must not pass through")
		output = append(output, body...)
	}
	events := parseSSEEventsFromBytes(output)
	require.Equal(t, "response.completed", events[len(events)-1].eventType)
	var completed openai.ResponseCompletedEvent
	require.NoError(t, json.Unmarshal([]byte(events[len(events)-1].data), &completed))
	require.Equal(t, "Hello", completed.Response.Output[0].OfOutputMessage.Content.OfContentArray[0].OfOutputText.Text)
}

func TestResponsesViaChatCompletion_OutputIndexes(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"id":"chat_1","choices":[{"index":0,"delta":{"tool_calls":[{"index":7,"id":"call_7","function":{"name":"first","arguments":"{"}}]}}]}`,
		`data: {"choices":[{"index":0,"delta":{"content":"Hello"}}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":2,"id":"call_2","function":{"name":"second","arguments":"{}"}},{"index":7,"function":{"arguments":"}"}}]}}]}`,
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	}, "\n\n")
	inner := &responsesBridgeTestTranslator{requestBody: []byte(`{}`), responseBodyCalls: []responsesBridgeBodyCall{{body: []byte(stream)}}}
	translator := NewResponsesViaChatCompletionTranslator(inner)
	_, _, err := translator.RequestBody(nil, &openai.ResponseRequest{Model: "model", Stream: true}, false)
	require.NoError(t, err)
	_, body, _, _, err := translator.ResponseBody(nil, strings.NewReader("ignored"), true, nil)
	require.NoError(t, err)
	indexes := map[string]int64{}
	done := map[string]bool{}
	for _, event := range parseSSEEventsFromBytes(body) {
		var data struct {
			OutputIndex int64                          `json:"output_index"`
			ItemID      string                         `json:"item_id"`
			Item        openai.ResponseOutputItemUnion `json:"item"`
			Response    openai.Response                `json:"response"`
		}
		require.NoError(t, json.Unmarshal([]byte(event.data), &data))
		id := data.ItemID
		if data.Item.OfFunctionCall != nil {
			id = data.Item.OfFunctionCall.ID
		}
		if data.Item.OfOutputMessage != nil {
			id = data.Item.OfOutputMessage.ID
		}
		if event.eventType == "response.output_item.added" {
			require.EqualValues(t, len(indexes), data.OutputIndex)
			indexes[id] = data.OutputIndex
		} else if id != "" {
			index, exists := indexes[id]
			require.True(t, exists)
			require.Equal(t, index, data.OutputIndex)
		}
		if event.eventType == "response.output_item.done" {
			done[id] = true
		}
		if event.eventType == "response.completed" {
			require.Len(t, data.Response.Output, 3)
			require.Equal(t, "call_7", data.Response.Output[0].OfFunctionCall.ID)
			require.NotNil(t, data.Response.Output[1].OfOutputMessage)
			require.Equal(t, "call_2", data.Response.Output[2].OfFunctionCall.ID)
		}
	}
	require.Len(t, indexes, 3)
	require.Len(t, done, 3)
}

func TestResponsesViaChatCompletion_NonStreamingTracing(t *testing.T) {
	inner := &responsesBridgeTestTranslator{responseBodyCalls: []responsesBridgeBodyCall{{body: []byte(`{"id":"chat_1","choices":[{"index":0,"message":{"role":"assistant","content":"Hello"},"finish_reason":"stop"}]}`)}}}
	translator := NewResponsesViaChatCompletionTranslator(inner)
	span := &recordingResponsesSpan{}
	_, body, _, _, err := translator.ResponseBody(nil, strings.NewReader("ignored"), true, span)
	require.NoError(t, err)
	require.NotNil(t, span.response)
	data, err := json.Marshal(span.response)
	require.NoError(t, err)
	require.JSONEq(t, string(body), string(data))
}

func TestResponsesViaChatCompletion_MarshalError(t *testing.T) {
	translator := &responsesViaChatCompletionTranslator{stream: true, inner: &responsesBridgeTestTranslator{responseBodyCalls: []responsesBridgeBodyCall{{body: []byte{}}}}}
	require.Nil(t, translator.streamConverter.marshalSSEEvent("response.completed", make(chan int)))
	_, _, _, _, err := translator.ResponseBody(nil, bytes.NewReader(nil), true, nil)
	require.ErrorContains(t, err, "failed to marshal response.completed")
}

func TestResponsesViaChatCompletion_ResponseValues(t *testing.T) {
	response := chatCompletionToResponse(&openai.ChatCompletionResponse{ID: "chat_1", Choices: []openai.ChatCompletionResponseChoice{
		{Index: 0, Message: openai.ChatCompletionResponseChoiceMessage{Content: ptr.To("first")}},
		{Index: 1, Message: openai.ChatCompletionResponseChoiceMessage{Content: ptr.To("second")}},
	}}, "model")
	require.NotEqual(t, response.Output[0].OfOutputMessage.ID, response.Output[1].OfOutputMessage.ID)
	response.Text.Format.OfText.Type = "changed"
	other := chatCompletionToResponse(&openai.ChatCompletionResponse{}, "model")
	require.Equal(t, "text", other.Text.Format.OfText.Type)
}

func TestResponsesBridge_RequestControls(t *testing.T) {
	var request openai.ResponseRequest
	require.NoError(t, json.Unmarshal([]byte(`{
		"model":"model","instructions":"Be brief","input":"Hello","max_output_tokens":128,
		"parallel_tool_calls":false,"tool_choice":{"type":"function","name":"read"},
		"tools":[{"type":"function","name":"read","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}],
		"text":{"format":{"type":"json_schema","name":"answer","schema":{"type":"object","properties":{"ok":{"type":"boolean"}}}}}
	}`), &request))
	original, err := json.Marshal(request)
	require.NoError(t, err)
	chat, err := responsesRequestToChatCompletionRequest(&request, "backend", make(responsesChatTools))
	require.NoError(t, err)
	require.Equal(t, "backend", chat.Model)
	require.EqualValues(t, 128, *chat.MaxCompletionTokens)
	require.Equal(t, "Be brief", chat.Messages[0].OfSystem.Content.Value)
	require.Equal(t, "Hello", chat.Messages[1].OfUser.Content.Value)
	require.False(t, *chat.ParallelToolCalls)
	choice, ok := chat.ToolChoice.Value.(openai.ChatCompletionNamedToolChoice)
	require.True(t, ok)
	require.Equal(t, "read", choice.Function.Name)
	require.Equal(t, "answer", chat.ResponseFormat.OfJSONSchema.JSONSchema.Name)
	require.True(t, chat.Tools[0].Function.Strict)
	parameters, ok := chat.Tools[0].Function.Parameters.(map[string]any)
	require.True(t, ok)
	require.Equal(t, []any{"path"}, parameters["required"])
	require.Equal(t, false, parameters["additionalProperties"])
	unchanged, err := json.Marshal(request)
	require.NoError(t, err)
	require.JSONEq(t, string(original), string(unchanged))
	for _, unsupported := range []string{
		`{"previous_response_id":"resp_1"}`,
		`{"conversation":"conv_1"}`,
		`{"tools":[{"type":"web_search"}]}`,
		`{"input":[{"role":"user","content":[{"type":"input_file","file_id":"file_1"}]}]}`,
	} {
		var invalid openai.ResponseRequest
		require.NoError(t, json.Unmarshal([]byte(unsupported), &invalid))
		_, requestErr := responsesRequestToChatCompletionRequest(&invalid, "model", make(responsesChatTools))
		require.ErrorIs(t, requestErr, internalapi.ErrInvalidRequestBody)
	}
}

func TestResponsesBridge_FunctionStrictDefaults(t *testing.T) {
	const parameters = `{"type":"object","properties":{"location":{"type":"string"},"units":{"type":["string","null"]}},"required":["location"]}`
	const normalized = `{"type":"object","properties":{"location":{"type":"string"},"units":{"type":["string","null"]}},"required":["location","units"],"additionalProperties":false}`
	for _, tc := range []struct {
		name       string
		strict     *bool
		parameters string
		expected   string
		wantStrict bool
	}{
		{"default", nil, parameters, normalized, true},
		{"explicit non-strict", ptr.To(false), parameters, parameters, false},
		{"explicit strict", ptr.To(true), normalized, normalized, true},
		{"incompatible schema", nil, `{"type":"object","allOf":[{"type":"object"}]}`, `{"type":"object","allOf":[{"type":"object"}]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool := &openai.FunctionToolParam{Strict: tc.strict}
			require.NoError(t, json.Unmarshal([]byte(tc.parameters), &tool.Parameters))
			parameters, strict, err := responsesFunctionParameters(tool)
			require.NoError(t, err)
			require.Equal(t, tc.wantStrict, strict)
			body, err := json.Marshal(parameters)
			require.NoError(t, err)
			require.JSONEq(t, tc.expected, string(body))
			original, err := json.Marshal(tool.Parameters)
			require.NoError(t, err)
			require.JSONEq(t, tc.parameters, string(original))
		})
	}
}

func TestResponsesBridge_ReasoningHistory(t *testing.T) {
	for _, tc := range []struct{ name, reasoning, expected string }{
		{"empty", `{"type":"reasoning","id":"rs_1","summary":[]}`, "answer"},
		{"summary", `{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"summary"}]}`, "summary\n\nanswer"},
		{"content", `{"type":"reasoning","id":"rs_1","summary":[],"content":[{"type":"reasoning_text","text":"plan"}]}`, "plan\n\nanswer"},
		{"legacy text", `{"type":"reasoning","id":"rs_1","summary":[],"content":[{"type":"text","text":"plan"}]}`, "plan\n\nanswer"},
		{"summary and content", `{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"summary"}],"content":[{"type":"reasoning_text","text":"first"},{"type":"reasoning_text","text":"second"}]}`, "summary\n\nfirst\n\nsecond\n\nanswer"},
		{"consecutive reasoning", `{"type":"reasoning","id":"rs_1","summary":[],"content":[{"type":"reasoning_text","text":"first"}]},{"type":"reasoning","id":"rs_2","summary":[],"content":[{"type":"reasoning_text","text":"second"}]}`, "first\n\nsecond\n\nanswer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var request openai.ResponseRequest
			require.NoError(t, json.Unmarshal([]byte(`{"model":"model","input":[
				{"role":"user","content":"question"},`+tc.reasoning+`,
				{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]},
				{"type":"function_call","call_id":"call_1","name":"weather","arguments":"{}"},
				{"type":"function_call_output","call_id":"call_1","output":"sunny"},
				{"role":"user","content":"continue"}
			]}`), &request))
			original, err := json.Marshal(request)
			require.NoError(t, err)
			chat, err := responsesRequestToChatCompletionRequest(&request, "model", make(responsesChatTools))
			require.NoError(t, err)
			require.Len(t, chat.Messages, 4)
			require.Equal(t, "question", chat.Messages[0].OfUser.Content.Value)
			require.Equal(t, tc.expected, chat.Messages[1].OfAssistant.Content.Value)
			require.Len(t, chat.Messages[1].OfAssistant.ToolCalls, 1)
			require.Equal(t, "call_1", *chat.Messages[1].OfAssistant.ToolCalls[0].ID)
			require.Equal(t, "sunny", chat.Messages[2].OfTool.Content.Value)
			require.Equal(t, "continue", chat.Messages[3].OfUser.Content.Value)
			unchanged, err := json.Marshal(request)
			require.NoError(t, err)
			require.JSONEq(t, string(original), string(unchanged))
		})
	}
}

func TestResponsesBridge_ProtectedHistory(t *testing.T) {
	for _, item := range []string{
		`{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"encrypted"}`,
		`{"type":"reasoning","id":"rs_1","summary":[{"type":"unknown","text":"context"}]}`,
		`{"type":"reasoning","id":"rs_1","summary":[],"content":[{"type":"unknown","text":"context"}]}`,
		`{"type":"item_reference","id":"msg_1"}`,
		`{"type":"compaction","encrypted_content":"encrypted history"}`,
		`{"type":"compaction_trigger"}`,
		`{"type":"agent_reasoning","encrypted_content":"encrypted"}`,
		`{"type":"agent_reasoning","encrypted_content":123}`,
	} {
		t.Run(item, func(t *testing.T) {
			var request openai.ResponseRequest
			require.NoError(t, json.Unmarshal([]byte(`{"input":[{"role":"user","content":"question"},`+item+`]}`), &request))
			_, err := responsesRequestToChatCompletionRequest(&request, "model", make(responsesChatTools))
			require.ErrorIs(t, err, internalapi.ErrInvalidRequestBody)
		})
	}
}

func TestResponsesBridge_CodexToolTurn(t *testing.T) {
	const request = `{
		"model":"backend","stream":true,"store":false,"prompt_cache_key":"codex-session",
		"include":["reasoning.encrypted_content"],"reasoning":{"summary":"auto","effort":"medium"},
		"tool_choice":"auto","input":[{"role":"user","content":"Use a tool"}],
		"tools":[
			{"type":"custom","name":"apply_patch","description":"Apply a patch",
			 "format":{"type":"grammar","syntax":"lark","definition":"start: /.+/"}},
			{"type":"namespace","name":"workspace","description":"Workspace tools","tools":[
				{"name":"read_file","parameters":{"type":"object"}}
			]}
		]
	}`
	var req openai.ResponseRequest
	require.NoError(t, json.Unmarshal([]byte(request), &req))
	tr := newResponsesChatCompletionTestTranslator()
	_, body, err := tr.RequestBody(nil, &req, false)
	require.NoError(t, err)
	var chat openai.ChatCompletionRequest
	require.NoError(t, json.Unmarshal(body, &chat))
	require.Equal(t, openai.ReasoningEffortMedium, chat.ReasoningEffort)
	require.NotContains(t, string(body), "prompt_cache_key")
	require.NotContains(t, string(body), "encrypted_content")
	require.Len(t, chat.Tools, 2)
	require.Equal(t, "apply_patch", chat.Tools[0].Function.Name)
	require.Contains(t, chat.Tools[0].Function.Description, "start: /.+/")
	require.Equal(t, "workspace__read_file", chat.Tools[1].Function.Name)
	require.Contains(t, chat.Tools[1].Function.Description, "Workspace tools")

	const stream = `data: {"id":"chat_1","choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_patch","function":{"arguments":"{\"input\":"}}]}}]}

data: {"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_read","function":{"name":"workspace__read_file","arguments":"{}"}}]}}]}

data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"apply_patch","arguments":"\"patch text\\n\"}"}}]}}]}

data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}

data: {"choices":[],"usage":{"prompt_tokens":8,"completion_tokens":3,"total_tokens":11}}

`
	span := &responsesRecordingSpan{}
	_, body, _, _, err = tr.ResponseBody(nil, strings.NewReader(stream), true, span)
	require.NoError(t, err)
	require.Contains(t, string(body), "event: response.custom_tool_call_input.done")
	require.NotContains(t, string(body), `"delta":"{\"input\":`)
	var added []int64
	for _, event := range span.events {
		if item := event.OfResponseOutputItemAdded; item != nil {
			added = append(added, item.OutputIndex)
		}
		if args := event.OfResponseFunctionCallArgumentsDelta; args != nil {
			require.Less(t, args.OutputIndex, int64(len(added)))
		}
	}
	require.Equal(t, []int64{0, 1}, added)
	completed := span.events[len(span.events)-1].OfResponseCompleted
	require.NotNil(t, completed)
	require.NotNil(t, completed.Response.Usage)
	require.Equal(t, int64(11), completed.Response.Usage.TotalTokens)
	require.Equal(t, "function", completed.Response.Tools[1].OfNamespace.Tools[0].OfFunction.Type)
	output := completed.Response.Output
	require.Len(t, output, 2)
	require.Equal(t, &openai.ResponseCustomToolCall{ID: "call_patch", CallID: "call_patch", Name: "apply_patch", Input: "patch text\n", Type: "custom_tool_call"}, output[1].OfCustomToolCall)
	require.Equal(t, "workspace", output[0].OfFunctionCall.Namespace)
	require.Equal(t, "read_file", output[0].OfFunctionCall.Name)

	var replay []openai.ResponseInputItemUnionParam
	items, err := json.Marshal(output)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(items, &replay))
	var results []openai.ResponseInputItemUnionParam
	require.NoError(t, json.Unmarshal([]byte(`[
		{"type":"custom_tool_call_output","call_id":"call_patch","output":[{"type":"input_text","text":"patch result"}]},
		{"type":"function_call_output","call_id":"call_read","output":"file result"}
	]`), &results))
	req.Input.OfInputItemList = append(req.Input.OfInputItemList, append(replay, results...)...)
	_, body, err = newResponsesChatCompletionTestTranslator().RequestBody(nil, &req, false)
	require.NoError(t, err)
	requireJSONFields(t, `{"messages":[
		{"role":"user","content":"Use a tool"},
		{"role":"assistant","content":null,"tool_calls":[
			{"id":"call_read","type":"function","function":{"name":"workspace__read_file","arguments":"{}"}},
			{"id":"call_patch","type":"function","function":{"name":"apply_patch","arguments":"{\"input\":\"patch text\\n\"}"}}
		]},
		{"role":"tool","tool_call_id":"call_patch","content":"patch result"},
		{"role":"tool","tool_call_id":"call_read","content":"file result"}
	]}`, body)
}

func TestResponsesBridge_NamespacedToolAliases(t *testing.T) {
	t.Run("long name", func(t *testing.T) {
		prefix := strings.Repeat("workspace_", 9)
		alias := roundTripNamespacedTool(t, prefix+".read", prefix+".write")
		require.Regexp(t, `^[a-zA-Z0-9_-]{64}$`, alias)
	})
	t.Run("short name with invalid character", func(t *testing.T) {
		alias := roundTripNamespacedTool(t, "a.b", "a_b")
		require.Regexp(t, `^mcp__codex_apps__a_b_[0-9a-f]{16}$`, alias)
	})
}

func roundTripNamespacedTool(t *testing.T, original, other string) string {
	t.Helper()
	const namespace = "mcp__codex_apps__"
	request := fmt.Sprintf(`{
		"tools":[{"type":"namespace","name":%q,"tools":[
			{"name":"read","parameters":{"type":"object"}},
			{"type":"function","name":%q,"parameters":{"type":"object"}},
			{"type":"function","name":%q,"parameters":{"type":"object"}}
		]}],
		"input":[{"type":"function_call","call_id":"old_call","namespace":%q,"name":%q,"arguments":"{}"},
			{"type":"function_call_output","call_id":"old_call","output":"ok"}]
	}`, namespace, original, other, namespace, original)
	var req openai.ResponseRequest
	require.NoError(t, json.Unmarshal([]byte(request), &req))
	tr := newResponsesChatCompletionTestTranslator()
	_, body, err := tr.RequestBody(nil, &req, false)
	require.NoError(t, err)
	var chat openai.ChatCompletionRequest
	require.NoError(t, json.Unmarshal(body, &chat))
	require.Len(t, chat.Tools, 3)
	require.Equal(t, openai.ToolTypeFunction, chat.Tools[0].Type)
	require.Equal(t, "mcp__codex_apps__read", chat.Tools[0].Function.Name)
	name := chat.Tools[1].Function.Name
	require.NotEqual(t, name, chat.Tools[2].Function.Name)
	require.Equal(t, name, chat.Messages[0].OfAssistant.ToolCalls[0].Function.Name)

	upstream := fmt.Sprintf(`{"choices":[{"finish_reason":"tool_calls","message":{"tool_calls":[{"type":"function","id":"new_call","function":{"name":%q,"arguments":"{}"}}]}}]}`, name)
	_, body, _, _, err = tr.ResponseBody(nil, strings.NewReader(upstream), true, nil)
	require.NoError(t, err)
	var resp openai.Response
	require.NoError(t, json.Unmarshal(body, &resp))
	require.Equal(t, "function", resp.Tools[0].OfNamespace.Tools[0].OfFunction.Type)
	require.Len(t, resp.Output, 1)
	call := resp.Output[0].OfFunctionCall
	require.NotNil(t, call)
	require.Equal(t, namespace, call.Namespace)
	require.Equal(t, original, call.Name)
	return name
}

func TestResponsesBridge_CustomToolArguments(t *testing.T) {
	for _, tc := range []struct {
		arguments, want string
		malformed       bool
	}{
		{`{"input":"text"}`, "text", false},
		{`{"input":""}`, "", false},
		{`{"input":42}`, "", true},
		{`{}`, "", true},
		{`{"input":`, "", true},
	} {
		t.Run(tc.arguments, func(t *testing.T) {
			var req openai.ResponseRequest
			require.NoError(t, json.Unmarshal([]byte(`{"tools":[{"type":"custom","name":"freeform"}],"tool_choice":{"type":"custom","name":"freeform"}}`), &req))
			tr := newResponsesChatCompletionTestTranslator()
			_, body, err := tr.RequestBody(nil, &req, false)
			require.NoError(t, err)
			requireJSONFields(t, `{"tool_choice":{"type":"function","function":{"name":"freeform"}}}`, body)
			upstream := fmt.Sprintf(`{"choices":[{"finish_reason":"tool_calls","message":{"tool_calls":[{"type":"function","id":"call_1","function":{"name":"freeform","arguments":%q}}]}}]}`, tc.arguments)
			_, response, _, _, err := tr.ResponseBody(nil, strings.NewReader(upstream), true, nil)
			require.NoError(t, err)
			var resp openai.Response
			require.NoError(t, json.Unmarshal(response, &resp))
			if tc.malformed {
				require.Equal(t, "failed", resp.Status)
				require.Equal(t, "server_error", resp.Error.Code)
				require.Contains(t, resp.Error.Message, "arguments must contain a string input")
				require.Empty(t, resp.Output)
				return
			}
			require.Len(t, resp.Output, 1)
			require.NotNil(t, resp.Output[0].OfCustomToolCall)
			require.Equal(t, tc.want, resp.Output[0].OfCustomToolCall.Input)
		})
	}
}

func TestResponsesBridge_IncompleteNamespacedCallSkipsDoneEvents(t *testing.T) {
	var req openai.ResponseRequest
	require.NoError(t, json.Unmarshal([]byte(`{"stream":true,"tools":[{"type":"namespace","name":"workspace","tools":[{"type":"function","name":"read"}]}]}`), &req))
	tr := newResponsesChatCompletionTestTranslator()
	_, _, err := tr.RequestBody(nil, &req, false)
	require.NoError(t, err)
	const stream = `data: {"id":"chat_1","choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"workspace__read","arguments":"{\"path\":"}}]}}]}

data: {"choices":[{"delta":{},"finish_reason":"length"}]}

`
	span := &responsesRecordingSpan{}
	_, body, _, _, err := tr.ResponseBody(nil, strings.NewReader(stream), true, span)
	require.NoError(t, err)
	require.NotContains(t, string(body), "event: response.function_call_arguments.done")
	require.NotContains(t, string(body), "event: response.output_item.done")
	incomplete := span.events[len(span.events)-1].OfResponseIncomplete
	require.NotNil(t, incomplete)
	require.Len(t, incomplete.Response.Output, 1)
	call := incomplete.Response.Output[0].OfFunctionCall
	require.NotNil(t, call)
	require.Equal(t, "workspace", call.Namespace)
	require.Equal(t, "incomplete", call.Status)
	require.Equal(t, `{"path":`, call.Arguments)
}

func TestResponsesBridge_TruncatedMixedCallsKeepItemIDs(t *testing.T) {
	const custom = `"id":"call_custom","function":{"name":"freeform","arguments":"{\"input\":"}`
	const read = `"id":"call_read","function":{"name":"workspace__read","arguments":"{\"path\":"}`
	for _, tc := range []struct {
		name, first, second string
		readIndex           int64
	}{
		{"custom first", custom, read, 1},
		{"namespace first", read, custom, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var req openai.ResponseRequest
			require.NoError(t, json.Unmarshal([]byte(`{"stream":true,"tools":[{"type":"custom","name":"freeform"},
				{"type":"namespace","name":"workspace","tools":[{"type":"function","name":"read"}]}]}`), &req))
			tr := newResponsesChatCompletionTestTranslator()
			_, _, err := tr.RequestBody(nil, &req, false)
			require.NoError(t, err)
			stream := fmt.Sprintf(`data: {"id":"chat_1","choices":[{"delta":{"tool_calls":[{"index":0,%s},{"index":1,%s}]}}]}

data: {"choices":[{"delta":{},"finish_reason":"length"}]}

`, tc.first, tc.second)
			span := &responsesRecordingSpan{}
			_, _, _, _, err = tr.ResponseBody(nil, strings.NewReader(stream), true, span)
			require.NoError(t, err)
			var addedID, deltaID string
			for _, event := range span.events {
				if added := event.OfResponseOutputItemAdded; added != nil && added.Item.OfFunctionCall != nil {
					require.Equal(t, tc.readIndex, added.OutputIndex)
					addedID = added.Item.OfFunctionCall.ID
				}
				if delta := event.OfResponseFunctionCallArgumentsDelta; delta != nil {
					require.Equal(t, tc.readIndex, delta.OutputIndex)
					deltaID = delta.ItemID
				}
			}
			incomplete := span.events[len(span.events)-1].OfResponseIncomplete
			require.NotNil(t, incomplete)
			require.Len(t, incomplete.Response.Output, 1)
			call := incomplete.Response.Output[0].OfFunctionCall
			require.NotNil(t, call)
			require.Equal(t, "call_read", call.CallID)
			require.NotEmpty(t, call.ID)
			require.Equal(t, call.ID, addedID)
			require.Equal(t, call.ID, deltaID)
		})
	}
}

func TestResponsesBridge_IncompleteCustomToolIsNotEmitted(t *testing.T) {
	var req openai.ResponseRequest
	require.NoError(t, json.Unmarshal([]byte(`{"stream":true,"tools":[{"type":"custom","name":"freeform"}]}`), &req))
	tr := newResponsesChatCompletionTestTranslator()
	_, _, err := tr.RequestBody(nil, &req, false)
	require.NoError(t, err)
	const stream = `data: {"id":"chat_1","choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"freeform","arguments":"{\"input\":"}},{"index":1,"id":"call_2","function":{"arguments":"{"}}]}}]}

data: {"choices":[{"delta":{"content":"Partial text"},"finish_reason":"length"}]}

data: {"choices":[],"usage":{"prompt_tokens":8,"completion_tokens":3,"total_tokens":11}}

`
	span := &responsesRecordingSpan{}
	_, body, _, _, err := tr.ResponseBody(nil, strings.NewReader(stream), true, span)
	require.NoError(t, err)
	require.NotContains(t, string(body), "event: response.custom_tool_call_input.")
	for _, event := range span.events {
		if done := event.OfResponseOutputItemDone; done != nil {
			require.EqualValues(t, 1, done.OutputIndex)
			require.NotNil(t, done.Item.OfOutputMessage)
		}
	}
	incomplete := span.events[len(span.events)-1].OfResponseIncomplete
	require.NotNil(t, incomplete)
	require.Equal(t, "max_output_tokens", incomplete.Response.IncompleteDetails.Reason)
	require.EqualValues(t, 11, incomplete.Response.Usage.TotalTokens)
	require.Len(t, incomplete.Response.Output, 1)
	require.NotNil(t, incomplete.Response.Output[0].OfOutputMessage)

	req.Stream = false
	tr = newResponsesChatCompletionTestTranslator()
	_, _, err = tr.RequestBody(nil, &req, false)
	require.NoError(t, err)
	const response = `{"choices":[{"finish_reason":"length","message":{"content":"Partial text","tool_calls":[{"type":"function","id":"call_1","function":{"name":"freeform","arguments":"{\"input\":"}}]}}]}`
	_, body, _, _, err = tr.ResponseBody(nil, strings.NewReader(response), true, nil)
	require.NoError(t, err)
	var resp openai.Response
	require.NoError(t, json.Unmarshal(body, &resp))
	require.Equal(t, "incomplete", resp.Status)
	require.Equal(t, "max_output_tokens", resp.IncompleteDetails.Reason)
	require.Len(t, resp.Output, 1)
	require.NotNil(t, resp.Output[0].OfOutputMessage)
}

func TestResponsesBridge_InvalidToolRequests(t *testing.T) {
	for _, tc := range []struct{ name, request, want string }{
		{"duplicate functions", `{"tools":[{"type":"function","name":"lookup"},{"type":"function","name":"lookup"}]}`, `duplicate translated tool name "lookup"`},
		{"duplicate custom tool", `{"tools":[{"type":"function","name":"lookup"},{"type":"custom","name":"lookup"}]}`, `duplicate translated tool name "lookup"`},
		{"unnamed custom tool", `{"tools":[{"type":"custom"}]}`, "a custom tool must have a name"},
		{"unnamed namespace", `{"tools":[{"type":"namespace","tools":[{"type":"function","name":"lookup"}]}]}`, "a namespace must have a name"},
		{"unknown namespace member", `{"tools":[{"type":"namespace","name":"workspace","tools":[{"type":"unknown","name":"lookup"}]}]}`, "must contain eager function tools"},
		{"deferred namespace member", `{"tools":[{"type":"namespace","name":"workspace","tools":[{"name":"lookup","defer_loading":true}]}]}`, "must contain eager function tools"},
		{"non-object parameters", `{"tools":[{"type":"namespace","name":"workspace","tools":[{"type":"function","name":"lookup","parameters":[]}]}]}`, `parameters for tool "workspace__lookup" must be an object`},
		{"deep namespace schema", `{"tools":[{"type":"namespace","name":"workspace","tools":[{"type":"function","name":"lookup","parameters":` + strings.Repeat(`{"items":`, 101) + `{}` + strings.Repeat(`}`, 101) + `}]}]}`, "invalid function parameters"},
		{"image tool output", `{"input":[{"type":"custom_tool_call_output","call_id":"call_1","output":[{"type":"input_image","image_url":"https://example.com/image.png","detail":"auto"}]}]}`, "only text custom tool outputs are supported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var req openai.ResponseRequest
			require.NoError(t, json.Unmarshal([]byte(tc.request), &req))
			_, _, err := newResponsesChatCompletionTestTranslator().RequestBody(nil, &req, false)
			require.ErrorIs(t, err, internalapi.ErrInvalidRequestBody)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestResponsesBridge_CustomToolInputRequiredForAnthropic(t *testing.T) {
	for _, tc := range []struct {
		name  string
		inner OpenAIChatCompletionTranslator
	}{
		{"AWSAnthropic", NewChatCompletionOpenAIToAWSAnthropicTranslator("", "")},
		{"GCPAnthropic", NewChatCompletionOpenAIToGCPAnthropicTranslator("", "")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var req openai.ResponseRequest
			require.NoError(t, json.Unmarshal([]byte(`{"model":"claude-sonnet-4-6","input":"Hi","tools":[{"type":"custom","name":"freeform"}]}`), &req))
			tr := NewResponsesViaChatCompletionTranslator(tc.inner)
			_, body, err := tr.RequestBody(nil, &req, false)
			require.NoError(t, err)
			requireJSONFields(t, `{"tools":[{"name":"freeform","description":"","strict":true,"input_schema":{"type":"object","required":["input"],"properties":{"input":{"type":"string"}},"additionalProperties":false}}]}`, body)
		})
	}
}

func TestResponsesBridge_InvalidStreamedTools(t *testing.T) {
	for _, tc := range []struct{ name, chunks, want string }{
		{"missing name", `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`, "missing tool name"},
		{"changed name", `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"freeform"}}]}}]}
data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"other","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`, `tool name changed from "freeform" to "other"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var req openai.ResponseRequest
			require.NoError(t, json.Unmarshal([]byte(`{"stream":true,"tools":[{"type":"custom","name":"freeform"}]}`), &req))
			tr := newResponsesChatCompletionTestTranslator()
			_, _, err := tr.RequestBody(nil, &req, false)
			require.NoError(t, err)
			_, body, _, _, err := tr.ResponseBody(nil, strings.NewReader(tc.chunks+"\n\n"), true, nil)
			require.ErrorContains(t, err, tc.want)
			require.NotContains(t, string(body), "event: response.custom_tool_call_input.done")
			require.NotContains(t, string(body), "event: response.completed")
		})
	}
}

func TestResponsesBridge_MalformedStreamedCustomTool(t *testing.T) {
	var req openai.ResponseRequest
	require.NoError(t, json.Unmarshal([]byte(`{"stream":true,"tools":[{"type":"custom","name":"freeform"}]}`), &req))
	tr := newResponsesChatCompletionTestTranslator()
	_, _, err := tr.RequestBody(nil, &req, false)
	require.NoError(t, err)
	const finish = `data: {"id":"chat_1","choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"freeform","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`
	span := &responsesRecordingSpan{}
	_, body, _, _, err := tr.ResponseBody(nil, strings.NewReader(finish+"\n\n"), false, span)
	require.NoError(t, err)
	require.NotContains(t, string(body), "event: response.output_item.done")
	require.NotContains(t, string(body), "event: response.custom_tool_call_input.")
	const usage = `data: {"choices":[],"usage":{"prompt_tokens":8,"completion_tokens":3,"total_tokens":11}}`
	_, body, _, _, err = tr.ResponseBody(nil, strings.NewReader(usage+"\n\n"), true, span)
	require.NoError(t, err)
	require.NotContains(t, string(body), "event: response.completed")
	require.Equal(t, 1, strings.Count(string(body), "event: response.failed"))
	failed := span.events[len(span.events)-1].OfResponseFailed
	require.NotNil(t, failed)
	require.Equal(t, "failed", failed.Response.Status)
	require.Equal(t, "server_error", failed.Response.Error.Code)
	require.Contains(t, failed.Response.Error.Message, "arguments must contain a string input")
	require.Empty(t, failed.Response.Output)
	require.NotNil(t, failed.Response.Usage)
	require.EqualValues(t, 11, failed.Response.Usage.TotalTokens)
}

func TestResponsesBridge_SkipsUnsupportedHistory(t *testing.T) {
	for _, item := range []string{
		`{"type":"file_search_call","id":"fs_1","queries":["test"],"status":"completed"}`,
		`{"type":"web_search_call","id":"ws_1","status":"completed"}`,
		`{"type":"agent_message","author":"agent","recipient":"parent","content":[{"type":"encrypted_content","encrypted_content":"encrypted"}]}`,
		`{"type":"agent_message","role":"agent","content":[{"type":"text","text":"context"}]}`,
		`{"type":"agent_reasoning","summary":"context"}`,
	} {
		t.Run(item, func(t *testing.T) {
			var request openai.ResponseRequest
			require.NoError(t, json.Unmarshal([]byte(`{"input":[
				{"role":"user","content":"question"},
				{"type":"function_call","call_id":"call_1","name":"weather","arguments":"{}"},`+item+`,
				{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]},
				{"type":"function_call_output","call_id":"call_1","output":"sunny"},
				{"role":"user","content":"continue"}
			]}`), &request))
			original, err := json.Marshal(request)
			require.NoError(t, err)
			chat, err := responsesRequestToChatCompletionRequest(&request, "model", make(responsesChatTools))
			require.NoError(t, err)
			require.Len(t, chat.Messages, 4)
			require.Equal(t, "question", chat.Messages[0].OfUser.Content.Value)
			require.Equal(t, "answer", chat.Messages[1].OfAssistant.Content.Value)
			require.Len(t, chat.Messages[1].OfAssistant.ToolCalls, 1)
			require.Equal(t, "call_1", *chat.Messages[1].OfAssistant.ToolCalls[0].ID)
			require.Equal(t, "sunny", chat.Messages[2].OfTool.Content.Value)
			require.Equal(t, "continue", chat.Messages[3].OfUser.Content.Value)
			unchanged, err := json.Marshal(request)
			require.NoError(t, err)
			require.JSONEq(t, string(original), string(unchanged))
		})
	}
}

func TestResponsesBridge_ReplayReasoningOutput(t *testing.T) {
	response := chatCompletionToResponse(&openai.ChatCompletionResponse{ID: "chat_1", Choices: []openai.ChatCompletionResponseChoice{{
		FinishReason: openai.ChatCompletionChoicesFinishReasonStop,
		Message: openai.ChatCompletionResponseChoiceMessage{
			ReasoningContent: &openai.ReasoningContentUnion{Value: "plan"},
			Content:          ptr.To("answer"),
		},
	}}}, "model")
	output, err := json.Marshal(response.Output)
	require.NoError(t, err)
	var request openai.ResponseRequest
	require.NoError(t, json.Unmarshal([]byte(`{"model":"model","input":[{"role":"user","content":"question"},`+string(output[1:len(output)-1])+`,{"role":"user","content":"continue"}]}`), &request))
	translator := NewResponsesViaChatCompletionTranslator(NewChatCompletionOpenAIToAWSBedrockTranslator(""))
	_, body, err := translator.RequestBody(nil, &request, false)
	require.NoError(t, err)
	var converted struct {
		Messages []struct {
			Role    string `json:"role"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(body, &converted))
	require.Len(t, converted.Messages, 3)
	require.Equal(t, "assistant", converted.Messages[1].Role)
	require.Len(t, converted.Messages[1].Content, 1)
	require.Equal(t, "plan\n\nanswer", converted.Messages[1].Content[0].Text)
}

func TestResponsesBridge_ReasoningAndRefusal(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"id":"chat_1","choices":[{"index":0,"delta":{"reasoning_content":"plan"}}]}`,
		`data: {"choices":[{"index":0,"delta":{"refusal":"No"}}]}`,
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"content_filter"}]}`,
	}, "\n\n")
	inner := &responsesBridgeTestTranslator{requestBody: []byte(`{}`), responseBodyCalls: []responsesBridgeBodyCall{{body: []byte(stream)}}}
	translator := NewResponsesViaChatCompletionTranslator(inner)
	_, _, err := translator.RequestBody(nil, &openai.ResponseRequest{Model: "model", Stream: true}, false)
	require.NoError(t, err)
	_, body, _, _, err := translator.ResponseBody(nil, strings.NewReader("ignored"), true, nil)
	require.NoError(t, err)
	events := parseSSEEventsFromBytes(body)
	require.Contains(t, responsesBridgeEventTypes(events), "response.reasoning_text.delta")
	require.Contains(t, responsesBridgeEventTypes(events), "response.refusal.delta")
	require.Equal(t, "response.incomplete", events[len(events)-1].eventType)
	var terminal openai.ResponseIncompleteEvent
	require.NoError(t, json.Unmarshal([]byte(events[len(events)-1].data), &terminal))
	require.Equal(t, "content_filter", terminal.Response.IncompleteDetails.Reason)
	require.Len(t, terminal.Response.Output, 2)
	require.Equal(t, "plan", terminal.Response.Output[0].OfReasoning.Content[0].Text)
	require.Equal(t, "No", terminal.Response.Output[1].OfOutputMessage.Content.OfContentArray[0].OfRefusal.Refusal)
}

func TestResponsesBridge_InnerStreamErrors(t *testing.T) {
	cause := errors.New("upstream failed")
	for _, upstreamErr := range []error{&StreamResponseError{Err: cause}, &StreamOverloadedError{Err: cause}} {
		inner := &responsesBridgeTestTranslator{requestBody: []byte(`{}`), responseBodyCalls: []responsesBridgeBodyCall{{
			body: []byte(`data: {"error":{"message":"upstream failed","type":"server_error"}}`), err: upstreamErr,
		}}}
		translator := NewResponsesViaChatCompletionTranslator(inner)
		_, _, err := translator.RequestBody(nil, &openai.ResponseRequest{Model: "model", Stream: true}, false)
		require.NoError(t, err)
		_, body, _, _, err := translator.ResponseBody(nil, strings.NewReader("ignored"), true, nil)
		require.ErrorIs(t, err, cause)
		require.ErrorIs(t, err, upstreamErr)
		events := parseSSEEventsFromBytes(body)
		require.Len(t, events, 1)
		require.Equal(t, "error", events[0].eventType)
		var event openai.ResponseErrorEvent
		require.NoError(t, json.Unmarshal([]byte(events[0].data), &event))
		require.Equal(t, "upstream failed", event.Message)
	}
}

func TestResponsesBridge_ContextLimit(t *testing.T) {
	response := chatCompletionToResponse(&openai.ChatCompletionResponse{Choices: []openai.ChatCompletionResponseChoice{{
		FinishReason: openai.ChatCompletionChoicesFinishReasonContextWindowExceeded,
		Message:      openai.ChatCompletionResponseChoiceMessage{Content: ptr.To("partial")},
	}}}, "model")
	require.Equal(t, "incomplete", response.Status)
	require.Equal(t, "max_output_tokens", response.IncompleteDetails.Reason)
	inner := &responsesBridgeTestTranslator{requestBody: []byte(`{}`), responseBodyCalls: []responsesBridgeBodyCall{{
		body: []byte("data: {\"id\":\"chat_1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"},\"finish_reason\":\"context_window_exceeded\"}]}"),
	}}}
	translator := NewResponsesViaChatCompletionTranslator(inner)
	_, _, err := translator.RequestBody(nil, &openai.ResponseRequest{Model: "model", Stream: true}, false)
	require.NoError(t, err)
	_, body, _, _, err := translator.ResponseBody(nil, strings.NewReader("ignored"), true, nil)
	require.NoError(t, err)
	events := parseSSEEventsFromBytes(body)
	require.Equal(t, "response.incomplete", events[len(events)-1].eventType)
	var terminal openai.ResponseIncompleteEvent
	require.NoError(t, json.Unmarshal([]byte(events[len(events)-1].data), &terminal))
	require.Equal(t, "max_output_tokens", terminal.Response.IncompleteDetails.Reason)
	require.Equal(t, "incomplete", terminal.Response.Output[0].OfOutputMessage.Status)
}

func responsesBridgeEventTypes(events []sseEvent) []string {
	types := make([]string, len(events))
	for i, event := range events {
		types[i] = event.eventType
	}
	return types
}
