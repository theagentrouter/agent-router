// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"bytes"
	"errors"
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

func TestResponsesViaChatCompletion_ReplayEmptyToolArguments(t *testing.T) {
	const anthropicStream = `event: message_start
data: {"type":"message_start","message":{"id":"msg_1","role":"assistant","model":"claude","content":[]}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call_1","name":"clock","input":{}}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":5}}

event: message_stop
data: {"type":"message_stop"}

`
	awsStream, err := wrapAnthropicSSEInEventStream(anthropicStream)
	require.NoError(t, err)
	var bedrock bytes.Buffer
	writeEventStreamMessage(t, &bedrock, "messageStart", []byte(`{"role":"assistant"}`))
	writeEventStreamMessage(t, &bedrock, "contentBlockStart", []byte(`{"start":{"toolUse":{"toolUseId":"call_1","name":"clock"}}}`))
	writeEventStreamMessage(t, &bedrock, "contentBlockStop", []byte(`{"contentBlockIndex":0}`))
	writeEventStreamMessage(t, &bedrock, "messageStop", []byte(`{"stopReason":"tool_use"}`))
	for _, tc := range []struct {
		name   string
		inner  OpenAIChatCompletionTranslator
		stream []byte
	}{
		{"AWSAnthropic", NewChatCompletionOpenAIToAWSAnthropicTranslator("", ""), awsStream},
		{"GCPAnthropic", NewChatCompletionOpenAIToGCPAnthropicTranslator("", ""), []byte(anthropicStream)},
		{"AWSBedrock", NewChatCompletionOpenAIToAWSBedrockTranslator(""), bedrock.Bytes()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := NewResponsesViaChatCompletionTranslator(tc.inner)
			req := &openai.ResponseRequest{Model: "claude", Stream: true, Input: openai.ResponseNewParamsInputUnion{OfString: ptr.To("Check the time")}}
			_, _, err := tr.RequestBody(nil, req, false)
			require.NoError(t, err)
			span := &recordingResponsesSpan{}
			_, _, _, _, err = tr.ResponseBody(nil, bytes.NewReader(tc.stream), true, span)
			require.NoError(t, err)
			var args, itemArgs string
			for _, event := range span.chunks {
				if done := event.OfResponseFunctionCallArgumentsDone; done != nil {
					args = done.Arguments
				}
				if done := event.OfResponseOutputItemDone; done != nil && done.Item.OfFunctionCall != nil {
					itemArgs = done.Item.OfFunctionCall.Arguments
				}
			}
			completed := span.chunks[len(span.chunks)-1].OfResponseCompleted
			require.NotNil(t, completed)
			require.Len(t, completed.Response.Output, 1)
			call, err := json.Marshal(completed.Response.Output[0])
			require.NoError(t, err)
			var replay openai.ResponseRequest
			require.NoError(t, json.Unmarshal([]byte(`{"model":"claude","input":[{"role":"user","content":"Check the time"},`+string(call)+`,{"type":"function_call_output","call_id":"call_1","output":"noon"}]}`), &replay))
			_, _, err = tr.RequestBody(nil, &replay, false)
			require.NoError(t, err)
			require.Equal(t, "{}", args)
			require.Equal(t, "{}", itemArgs)
			require.Equal(t, "{}", completed.Response.Output[0].OfFunctionCall.Arguments)
		})
	}
}

func TestResponsesViaChatCompletion_TruncatedEmptyArguments(t *testing.T) {
	stream := `data: {"id":"chat_1","choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"clock"}}]}}]}

data: {"choices":[{"delta":{},"finish_reason":"length"}]}

`
	inner := &responsesBridgeTestTranslator{requestBody: []byte(`{}`), responseBodyCalls: []responsesBridgeBodyCall{{body: []byte(stream)}}}
	tr := NewResponsesViaChatCompletionTranslator(inner)
	_, _, err := tr.RequestBody(nil, &openai.ResponseRequest{Model: "model", Stream: true}, false)
	require.NoError(t, err)
	span := &recordingResponsesSpan{}
	_, _, _, _, err = tr.ResponseBody(nil, strings.NewReader("ignored"), true, span)
	require.NoError(t, err)
	incomplete := span.chunks[len(span.chunks)-1].OfResponseIncomplete
	require.NotNil(t, incomplete)
	require.Len(t, incomplete.Response.Output, 1)
	require.Empty(t, incomplete.Response.Output[0].OfFunctionCall.Arguments)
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
	chat, err := responsesRequestToChatCompletionRequest(&request, "backend")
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
		_, requestErr := responsesRequestToChatCompletionRequest(&invalid, "model")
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
			chat, err := responsesRequestToChatCompletionRequest(&request, "model")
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
			_, err := responsesRequestToChatCompletionRequest(&request, "model")
			require.ErrorIs(t, err, internalapi.ErrInvalidRequestBody)
		})
	}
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
			chat, err := responsesRequestToChatCompletionRequest(&request, "model")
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
