// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	openaisdk "github.com/openai/openai-go/v3"
	"k8s.io/utils/ptr"

	"github.com/envoyproxy/ai-gateway/internal/apischema/openai"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/metrics"
	"github.com/envoyproxy/ai-gateway/internal/tracing/tracingapi"
)

func defaultTextConfig() openai.ResponseTextConfig {
	return openai.ResponseTextConfig{
		Format: openai.ResponseFormatTextConfigUnionParam{
			OfText: &openai.ResponseFormatTextParam{Type: "text"},
		},
	}
}

func chatCompletionToResponse(chatResp *openai.ChatCompletionResponse, requestModel string) *openai.Response {
	if chatResp == nil {
		return nil
	}

	resp := &openai.Response{
		ID:          chatResp.ID,
		Object:      "response",
		Model:       cmp.Or(chatResp.Model, requestModel),
		CreatedAt:   chatResp.Created,
		Status:      "completed",
		Text:        defaultTextConfig(),
		Output:      []openai.ResponseOutputItemUnion{},
		ServiceTier: chatResp.ServiceTier,
	}

	if chatResp.Usage != (openai.Usage{}) {
		resp.Usage = responsesUsage(&chatResp.Usage)
	}

	for i := range chatResp.Choices {
		choice := &chatResp.Choices[i]
		messageID, reasoningID := "msg_"+chatResp.ID, "rs_"+chatResp.ID
		if len(chatResp.Choices) > 1 {
			messageID = fmt.Sprintf("%s_%d", messageID, choice.Index)
			reasoningID = fmt.Sprintf("%s_%d", reasoningID, choice.Index)
		}
		status := applyResponsesFinishReason(resp, choice.FinishReason)
		if text := responsesReasoningText(choice.Message.ReasoningContent); text != "" {
			resp.Output = append(resp.Output, responsesReasoningItem(reasoningID, text, status))
		}
		content := []openai.ResponseOutputMessageContentArrayUnion{}
		if text := choice.Message.Content; text != nil && *text != "" {
			content = append(content, openai.ResponseOutputMessageContentArrayUnion{OfOutputText: &openai.ResponseOutputTextParam{Type: "output_text", Text: *text}})
		}
		if refusal := choice.Message.Refusal; refusal != nil && *refusal != "" {
			content = append(content, openai.ResponseOutputMessageContentArrayUnion{OfRefusal: &openai.ResponseOutputRefusalParam{Type: "refusal", Refusal: *refusal}})
		}
		if len(content) > 0 {
			resp.Output = append(resp.Output, responsesMessageItem(messageID, content, status))
		}

		for _, tc := range choice.Message.ToolCalls {
			resp.Output = append(resp.Output, openai.ResponseOutputItemUnion{
				OfFunctionCall: &openai.ResponseFunctionToolCall{
					ID:        ptr.Deref(tc.ID, ""),
					CallID:    ptr.Deref(tc.ID, ""),
					Name:      tc.Function.Name,
					Arguments: tc.Function.Arguments,
					Type:      "function_call",
					Status:    status,
				},
			})
		}
	}

	return resp
}

func responsesUsage(usage *openai.Usage) *openai.ResponseUsage {
	if usage == nil {
		return nil
	}
	result := &openai.ResponseUsage{
		InputTokens: int64(usage.PromptTokens), OutputTokens: int64(usage.CompletionTokens), TotalTokens: int64(usage.TotalTokens),
	}
	if details := usage.PromptTokensDetails; details != nil {
		result.InputTokensDetails.CachedTokens = int64(details.CachedTokens)
		result.InputTokensDetails.CacheWriteTokens = int64(details.CacheWriteTokensValue())
	}
	if details := usage.CompletionTokensDetails; details != nil {
		result.OutputTokensDetails.ReasoningTokens = int64(details.ReasoningTokens)
	}
	return result
}

func applyResponsesRequestSettings(resp *openai.Response, req *openai.ResponseRequest) {
	if req == nil {
		return
	}
	resp.Temperature = ptr.Deref(req.Temperature, 1)
	resp.TopP = ptr.Deref(req.TopP, 1)
	resp.PresencePenalty = req.PresencePenalty
	resp.FrequencyPenalty = req.FrequencyPenalty
	resp.Tools = req.Tools
	resp.ToolChoice = req.ToolChoice
	resp.ParallelToolCalls = req.ParallelToolCalls
	resp.User = req.User
	resp.Metadata = req.Metadata
	if req.Instructions != "" {
		resp.Instructions.OfString = ptr.To(req.Instructions)
	}
	resp.Store = ptr.To(false)
	resp.MaxOutputTokens = req.MaxOutputTokens
	resp.Reasoning = req.Reasoning
	resp.Text = openai.ResponseTextConfig{Format: req.Text.Format, Verbosity: req.Text.Verbosity}
	if resp.Text.Format == (openai.ResponseFormatTextConfigUnionParam{}) {
		resp.Text.Format = defaultTextConfig().Format
	}
}

func responsesMessageItem(id string, content []openai.ResponseOutputMessageContentArrayUnion, status string) openai.ResponseOutputItemUnion {
	return openai.ResponseOutputItemUnion{OfOutputMessage: &openai.ResponseOutputMessage{
		ID: id, Role: "assistant", Type: "message", Status: status,
		Content: openai.ResponseOutputMessageContentUnion{OfContentArray: content},
	}}
}

func responsesReasoningText(content *openai.ReasoningContentUnion) string {
	if content != nil {
		switch value := content.Value.(type) {
		case string:
			return value
		case *openai.ReasoningContent:
			if value != nil && value.ReasoningContent != nil && value.ReasoningContent.ReasoningText != nil {
				return value.ReasoningContent.ReasoningText.Text
			}
		}
	}
	return ""
}

func responsesReasoningItem(id, text, status string) openai.ResponseOutputItemUnion {
	return openai.ResponseOutputItemUnion{OfReasoning: &openai.ResponseReasoningItem{
		ID: id, Type: "reasoning", Status: status,
		Summary: []openai.ResponseReasoningItemSummaryParam{},
		Content: []openai.ResponseReasoningItemContentParam{{Type: "reasoning_text", Text: text}},
	}}
}

func responsesIncompleteReason(reason openai.ChatCompletionChoicesFinishReason) string {
	switch reason {
	case openai.ChatCompletionChoicesFinishReasonLength, openai.ChatCompletionChoicesFinishReasonContextWindowExceeded:
		return "max_output_tokens"
	case openai.ChatCompletionChoicesFinishReasonContentFilter, openai.ChatCompletionChoicesFinishReasonRecitation:
		return "content_filter"
	default:
		return ""
	}
}

func applyResponsesFinishReason(resp *openai.Response, reason openai.ChatCompletionChoicesFinishReason) string {
	switch reason {
	case openai.ChatCompletionChoicesFinishReasonError, openai.ChatCompletionChoicesFinishReasonMalformedFunctionCall,
		openai.ChatCompletionChoicesFinishReasonUnexpectedToolCall, openai.ChatCompletionChoicesFinishReasonLanguage,
		openai.ChatCompletionChoicesFinishReasonNoImage:
		resp.Status = "failed"
		resp.Error = openai.ResponseError{Code: "server_error", Message: "upstream model terminated with an error"}
		resp.IncompleteDetails = openai.ResponseIncompleteDetails{}
		return "incomplete"
	}
	if incomplete := responsesIncompleteReason(reason); incomplete != "" {
		if resp.Status != "failed" {
			resp.Status = "incomplete"
			resp.IncompleteDetails.Reason = incomplete
		}
		return "incomplete"
	}
	return "completed"
}

type streamingToolCallState struct {
	itemID      string
	id          string
	name        string
	arguments   strings.Builder
	outputIndex int64
	added       bool
}

type streamingReasoningState struct {
	text        strings.Builder
	outputIndex int64
}

type streamingRefusalState struct {
	text         strings.Builder
	contentIndex int64
}

type chatCompletionStreamToResponsesConverter struct {
	started         bool
	responseID      string
	model           string
	serviceTier     string
	created         openai.JSONUNIXTime
	seqNum          int64
	messageStarted  bool
	messageID       string
	accText         strings.Builder
	textStarted     bool
	textIndex       int64
	refusal         *streamingRefusalState
	messageIndex    int64
	itemCount       int64
	toolCalls       map[int64]*streamingToolCallState
	translatedTools responsesChatTools
	reasoning       *streamingReasoningState
	finished        bool
	pendingStatus   string
	stopReason      openai.ChatCompletionChoicesFinishReason
	requestModel    string
	requestConfig   *openai.ResponseRequest
	lastUsage       *openai.Usage
	terminalEmitted bool
	receivedError   bool
	err             error
}

func (c *chatCompletionStreamToResponsesConverter) nextSeq() int64 {
	c.seqNum++
	return c.seqNum - 1
}

func (c *chatCompletionStreamToResponsesConverter) ensureMessage(output []byte) []byte {
	if c.messageStarted {
		return output
	}
	c.messageStarted = true
	c.messageIndex = c.itemCount
	c.itemCount++
	return append(output, c.marshalSSEEvent("response.output_item.added", openai.ResponseOutputItemAddedEvent{
		Item:        responsesMessageItem(c.messageID, []openai.ResponseOutputMessageContentArrayUnion{}, "in_progress"),
		OutputIndex: c.messageIndex, SequenceNumber: c.nextSeq(), Type: "response.output_item.added",
	})...)
}

func formatSSEEvent(eventType string, data []byte) []byte {
	var buf []byte
	buf = append(buf, "event: "...)
	buf = append(buf, eventType...)
	buf = append(buf, '\n')
	buf = append(buf, "data: "...)
	buf = append(buf, data...)
	buf = append(buf, '\n', '\n')
	return buf
}

func (c *chatCompletionStreamToResponsesConverter) marshalSSEEvent(eventType string, v any) []byte {
	if c.err != nil {
		return nil
	}
	data, err := json.Marshal(v)
	if err != nil {
		c.err = fmt.Errorf("failed to marshal %s: %w", eventType, err)
		return nil
	}
	return formatSSEEvent(eventType, data)
}

func (c *chatCompletionStreamToResponsesConverter) appendTerminalEvent(output []byte, status string, usage *openai.Usage) []byte {
	if c.terminalEmitted {
		return output
	}
	resp := c.buildFinalResponse(status, usage)
	// Keep the original indices for item events and omit unfinished calls from the terminal response.
	resp.Output = withoutOmittedResponsesItems(resp.Output)
	eventType := "response." + resp.Status
	output = append(output, c.marshalSSEEvent(eventType, openai.ResponseCompletedEvent{
		Response:       resp,
		SequenceNumber: c.nextSeq(),
		Type:           eventType,
	})...)
	c.finished = false
	c.pendingStatus = ""
	c.terminalEmitted = true
	return output
}

func (c *chatCompletionStreamToResponsesConverter) processLine(line []byte) (output []byte) {
	if c.terminalEmitted || c.err != nil {
		return nil
	}
	if !bytes.HasPrefix(line, sseDataPrefix) {
		return nil
	}
	data := bytes.TrimPrefix(line, sseDataPrefix)
	if bytes.Equal(data, sseDoneMessage) {
		return nil
	}

	chunk := &struct {
		openai.ChatCompletionResponseChunk
		Error *openai.ErrorType `json:"error"`
	}{}
	if err := json.Unmarshal(data, chunk); err != nil {
		return nil
	}
	if chunk.Error != nil {
		c.receivedError = true
		c.finished = false
		c.pendingStatus = ""
		return c.marshalSSEEvent("error", openai.ResponseErrorEvent{
			Type: "error", SequenceNumber: c.nextSeq(),
			Code:    cmp.Or(ptr.Deref(chunk.Error.Code, ""), chunk.Error.Type),
			Message: chunk.Error.Message, Param: ptr.Deref(chunk.Error.Param, ""),
		})
	}

	if chunk.Model != "" {
		c.model = chunk.Model
	}
	if chunk.ServiceTier != "" {
		c.serviceTier = chunk.ServiceTier
	}

	if !c.started {
		c.started = true
		c.responseID = cmp.Or(chunk.ID, fmt.Sprintf("resp_%d", time.Now().UnixNano()))
		c.created = chunk.Created
		c.messageID = fmt.Sprintf("msg_%s", c.responseID)

		resp := c.buildFinalResponse("in_progress", nil)
		output = append(output, c.marshalSSEEvent("response.created", openai.ResponseCreatedEvent{
			Response:       resp,
			SequenceNumber: c.nextSeq(),
			Type:           "response.created",
		})...)
		output = append(output, c.marshalSSEEvent("response.in_progress", openai.ResponseInProgressEvent{
			Response:       resp,
			SequenceNumber: c.nextSeq(),
			Type:           "response.in_progress",
		})...)
	}

	usage := chunk.Usage
	if usage != nil {
		c.lastUsage = usage
		if c.finished {
			output = c.appendTerminalEvent(output, c.pendingStatus, usage)
		}
	}

	if len(chunk.Choices) == 0 {
		return output
	}

	choice := chunk.Choices[0]
	delta := choice.Delta

	if delta != nil && delta.ReasoningContent != nil && delta.ReasoningContent.Text != "" {
		id := "rs_" + c.responseID
		if c.reasoning == nil {
			c.reasoning = &streamingReasoningState{outputIndex: c.itemCount}
			c.itemCount++
			output = append(output, c.marshalSSEEvent("response.output_item.added", openai.ResponseOutputItemAddedEvent{
				Type: "response.output_item.added", SequenceNumber: c.nextSeq(), OutputIndex: c.reasoning.outputIndex,
				Item: responsesReasoningItem(id, "", "in_progress"),
			})...)
			output = append(output, c.marshalSSEEvent("response.content_part.added", openai.ResponseContentPartAddedEvent{
				Type: "response.content_part.added", SequenceNumber: c.nextSeq(), ItemID: id,
				OutputIndex: c.reasoning.outputIndex, ContentIndex: 0,
				Part: openai.ResponseContentPartAddedEventPartUnion{
					OfResponsContentPartAddedEventPartReasoningText: &openai.ResponseContentPartAddedEventPartReasoningText{Type: "reasoning_text"},
				},
			})...)
		}
		c.reasoning.text.WriteString(delta.ReasoningContent.Text)
		output = append(output, c.marshalSSEEvent("response.reasoning_text.delta", openai.ResponseReasoningTextDeltaEvent{
			Type: "response.reasoning_text.delta", SequenceNumber: c.nextSeq(),
			ItemID: id, OutputIndex: c.reasoning.outputIndex, ContentIndex: 0, Delta: delta.ReasoningContent.Text,
		})...)
	}

	if delta != nil && delta.Content != nil && *delta.Content != "" {
		output = c.ensureMessage(output)
		if !c.textStarted {
			c.textStarted = true
			if c.refusal != nil {
				c.textIndex = 1
			}
			output = append(output, c.marshalSSEEvent("response.content_part.added", openai.ResponseContentPartAddedEvent{
				ContentIndex: c.textIndex,
				ItemID:       c.messageID,
				OutputIndex:  c.messageIndex,
				Part: openai.ResponseContentPartAddedEventPartUnion{
					OfResponseOutputText: &openai.ResponseOutputTextParam{
						Text: "",
						Type: "output_text",
					},
				},
				SequenceNumber: c.nextSeq(),
				Type:           "response.content_part.added",
			})...)
		}
		c.accText.WriteString(*delta.Content)
		output = append(output, c.marshalSSEEvent("response.output_text.delta", openai.ResponseTextDeltaEvent{
			ContentIndex:   c.textIndex,
			Delta:          *delta.Content,
			ItemID:         c.messageID,
			OutputIndex:    c.messageIndex,
			SequenceNumber: c.nextSeq(),
			Type:           "response.output_text.delta",
		})...)
	}

	if delta != nil && delta.Refusal != nil && *delta.Refusal != "" {
		output = c.ensureMessage(output)
		if c.refusal == nil {
			c.refusal = &streamingRefusalState{}
			if c.textStarted {
				c.refusal.contentIndex = 1
			}
			output = append(output, c.marshalSSEEvent("response.content_part.added", openai.ResponseContentPartAddedEvent{
				Type: "response.content_part.added", SequenceNumber: c.nextSeq(), ItemID: c.messageID,
				OutputIndex: c.messageIndex, ContentIndex: c.refusal.contentIndex,
				Part: openai.ResponseContentPartAddedEventPartUnion{OfResponseOutputRefusal: &openai.ResponseOutputRefusalParam{Type: "refusal"}},
			})...)
		}
		c.refusal.text.WriteString(*delta.Refusal)
		output = append(output, c.marshalSSEEvent("response.refusal.delta", openai.ResponseRefusalDeltaEvent{
			Type: "response.refusal.delta", SequenceNumber: c.nextSeq(), ItemID: c.messageID,
			OutputIndex: c.messageIndex, ContentIndex: c.refusal.contentIndex, Delta: *delta.Refusal,
		})...)
	}

	if delta != nil && len(delta.ToolCalls) > 0 {
		if c.toolCalls == nil {
			c.toolCalls = make(map[int64]*streamingToolCallState)
		}
		for _, tc := range delta.ToolCalls {
			output = c.appendToolCallDelta(output, &tc)
			if c.err != nil {
				return output
			}
		}
	}

	if choice.FinishReason != "" {
		c.stopReason = choice.FinishReason
		response := c.buildFinalResponse("completed", nil)
		output = c.appendOutputDoneEvents(output, &response)
		if usage != nil {
			output = c.appendTerminalEvent(output, response.Status, usage)
		} else {
			c.finished = true
			c.pendingStatus = response.Status
		}
	}
	return output
}

func (c *chatCompletionStreamToResponsesConverter) appendToolCallDelta(output []byte, tc *openai.ChatCompletionChunkChoiceDeltaToolCall) []byte {
	state := c.toolCalls[tc.Index]
	if state == nil {
		state = &streamingToolCallState{itemID: cmp.Or(ptr.Deref(tc.ID, ""), fmt.Sprintf("fc_%d", tc.Index))}
		c.toolCalls[tc.Index] = state
	}
	if len(c.translatedTools) > 0 && state.added && tc.Function.Name != "" && tc.Function.Name != state.name {
		c.err = fmt.Errorf("tool name changed from %q to %q in Chat Completions stream", state.name, tc.Function.Name)
		return output
	}
	state.id = cmp.Or(ptr.Deref(tc.ID, ""), state.id)
	state.name = cmp.Or(tc.Function.Name, state.name)
	arguments := tc.Function.Arguments
	state.arguments.WriteString(arguments)
	if !state.added {
		// A mapped tool's name determines which type of item to emit.
		if state.name == "" && len(c.translatedTools) > 0 {
			return output
		}
		state.outputIndex = c.itemCount
		c.itemCount++
		// In-progress calls skip argument validation, the only step that can fail.
		item, _ := c.restoreToolCall(state, "in_progress", "")
		output = append(output, c.marshalSSEEvent("response.output_item.added", openai.ResponseOutputItemAddedEvent{
			Item: item, OutputIndex: state.outputIndex, SequenceNumber: c.nextSeq(), Type: "response.output_item.added",
		})...)
		state.added = true
		arguments = state.arguments.String()
	}
	// The Chat Completions arguments for a custom tool are a JSON wrapper, not raw input.
	if arguments != "" && !c.translatedTools[state.name].custom {
		output = append(output, c.marshalSSEEvent("response.function_call_arguments.delta", openai.ResponseFunctionCallArgumentsDeltaEvent{
			Delta: arguments, ItemID: state.itemID, OutputIndex: state.outputIndex,
			SequenceNumber: c.nextSeq(), Type: "response.function_call_arguments.delta",
		})...)
	}
	return output
}

func (c *chatCompletionStreamToResponsesConverter) restoreToolCall(state *streamingToolCallState, status, arguments string) (openai.ResponseOutputItemUnion, error) {
	return c.translatedTools.restore(&openai.ResponseFunctionToolCall{
		ID: state.itemID, CallID: state.id, Name: state.name, Arguments: arguments, Type: "function_call", Status: status,
	})
}

func (c *chatCompletionStreamToResponsesConverter) appendOutputDoneEvents(output []byte, response *openai.Response) []byte {
	// After a malformed custom call, a done event could make the client run a sibling call.
	if response.Status == "failed" && len(response.Output) == 0 {
		return output
	}
	if c.reasoning != nil {
		output = append(output, c.marshalSSEEvent("response.reasoning_text.done", openai.ResponseReasoningTextDoneEvent{
			Type: "response.reasoning_text.done", SequenceNumber: c.nextSeq(),
			ItemID: "rs_" + c.responseID, OutputIndex: c.reasoning.outputIndex, ContentIndex: 0, Text: c.reasoning.text.String(),
		})...)
		output = append(output, c.marshalSSEEvent("response.content_part.done", openai.ResponseContentPartDoneEvent{
			Type: "response.content_part.done", SequenceNumber: c.nextSeq(), ItemID: "rs_" + c.responseID,
			OutputIndex: c.reasoning.outputIndex, ContentIndex: 0,
			Part: openai.ResponseContentPartDoneEventPartUnion{
				OfResponsContentPartDoneEventPartReasoningText: &openai.ResponseContentPartDoneEventPartReasoningText{Type: "reasoning_text", Text: c.reasoning.text.String()},
			},
		})...)
	}
	if c.textStarted {
		output = append(output, c.marshalSSEEvent("response.output_text.done", openai.ResponseTextDoneEvent{
			ContentIndex:   c.textIndex,
			ItemID:         c.messageID,
			OutputIndex:    c.messageIndex,
			SequenceNumber: c.nextSeq(),
			Text:           c.accText.String(),
			Type:           "response.output_text.done",
		})...)
		output = append(output, c.marshalSSEEvent("response.content_part.done", openai.ResponseContentPartDoneEvent{
			ContentIndex: c.textIndex,
			ItemID:       c.messageID,
			OutputIndex:  c.messageIndex,
			Part: openai.ResponseContentPartDoneEventPartUnion{
				OfResponseOutputText: &openai.ResponseOutputTextParam{
					Text: c.accText.String(),
					Type: "output_text",
				},
			},
			SequenceNumber: c.nextSeq(),
			Type:           "response.content_part.done",
		})...)
	}
	if c.refusal != nil {
		text := c.refusal.text.String()
		output = append(output, c.marshalSSEEvent("response.refusal.done", openai.ResponseRefusalDoneEvent{
			Type: "response.refusal.done", SequenceNumber: c.nextSeq(), ItemID: c.messageID,
			OutputIndex: c.messageIndex, ContentIndex: c.refusal.contentIndex, Refusal: text,
		})...)
		output = append(output, c.marshalSSEEvent("response.content_part.done", openai.ResponseContentPartDoneEvent{
			Type: "response.content_part.done", SequenceNumber: c.nextSeq(), ItemID: c.messageID,
			OutputIndex: c.messageIndex, ContentIndex: c.refusal.contentIndex,
			Part: openai.ResponseContentPartDoneEventPartUnion{OfResponseOutputRefusal: &openai.ResponseOutputRefusalParam{Type: "refusal", Refusal: text}},
		})...)
	}
	items := response.Output
	for i := range items {
		item := &items[i]
		if *item == (openai.ResponseOutputItemUnion{}) {
			continue
		}
		if tool := item.OfCustomToolCall; tool != nil {
			output = append(output, c.marshalSSEEvent("response.custom_tool_call_input.delta", openai.ResponseCustomToolCallInputDeltaEvent{
				Delta: tool.Input, ItemID: tool.ID, OutputIndex: int64(i),
				SequenceNumber: c.nextSeq(), Type: "response.custom_tool_call_input.delta",
			})...)
			output = append(output, c.marshalSSEEvent("response.custom_tool_call_input.done", openai.ResponseCustomToolCallInputDoneEvent{
				Input: tool.Input, ItemID: tool.ID, OutputIndex: int64(i),
				SequenceNumber: c.nextSeq(), Type: "response.custom_tool_call_input.done",
			})...)
		} else if tool := item.OfFunctionCall; tool != nil {
			// Codex dispatches calls on output_item.done even when the arguments are incomplete.
			if tool.Namespace != "" && tool.Status == "incomplete" {
				continue
			}
			output = append(output, c.marshalSSEEvent("response.function_call_arguments.done", openai.ResponseFunctionCallArgumentsDoneEvent{
				Arguments:      tool.Arguments,
				ItemID:         tool.ID,
				Name:           tool.Name,
				OutputIndex:    int64(i),
				SequenceNumber: c.nextSeq(),
				Type:           "response.function_call_arguments.done",
			})...)
		}
		output = append(output, c.marshalSSEEvent("response.output_item.done", openai.ResponseOutputItemDoneEvent{
			Item:           *item,
			OutputIndex:    int64(i),
			SequenceNumber: c.nextSeq(),
			Type:           "response.output_item.done",
		})...)
	}
	return output
}

func (c *chatCompletionStreamToResponsesConverter) buildFinalResponse(status string, usage *openai.Usage) openai.Response {
	resp := openai.Response{
		ID:          c.responseID,
		Object:      "response",
		Model:       cmp.Or(c.model, c.requestModel),
		CreatedAt:   c.created,
		Status:      status,
		Text:        defaultTextConfig(),
		ServiceTier: c.serviceTier,
	}
	itemStatus := status
	if c.stopReason != "" {
		itemStatus = applyResponsesFinishReason(&resp, c.stopReason)
	}
	resp.Usage = responsesUsage(usage)
	applyResponsesRequestSettings(&resp, c.requestConfig)

	outputItems := make([]openai.ResponseOutputItemUnion, c.itemCount)
	if c.reasoning != nil {
		outputItems[c.reasoning.outputIndex] = responsesReasoningItem("rs_"+c.responseID, c.reasoning.text.String(), itemStatus)
	}
	if c.messageStarted {
		content := []openai.ResponseOutputMessageContentArrayUnion{}
		if c.textStarted {
			content = append(content, openai.ResponseOutputMessageContentArrayUnion{OfOutputText: &openai.ResponseOutputTextParam{Type: "output_text", Text: c.accText.String()}})
		}
		if c.refusal != nil {
			content = append(content, openai.ResponseOutputMessageContentArrayUnion{OfRefusal: &openai.ResponseOutputRefusalParam{Type: "refusal", Refusal: c.refusal.text.String()}})
			if c.textStarted && c.refusal.contentIndex == 0 {
				content[0], content[1] = content[1], content[0]
			}
		}
		outputItems[c.messageIndex] = responsesMessageItem(c.messageID, content, itemStatus)
	}
	for _, state := range c.toolCalls {
		if !state.added {
			if itemStatus == "incomplete" {
				continue
			}
			c.err = fmt.Errorf("missing tool name in Chat Completions stream")
			return resp
		}
		item, err := c.restoreToolCall(state, itemStatus, state.arguments.String())
		if err != nil {
			failResponsesCustomToolCall(&resp, err)
			return resp
		}
		outputItems[state.outputIndex] = item
	}
	resp.Output = outputItems
	return resp
}

func responsesRequestToChatCompletionRequest(req *openai.ResponseRequest, model string, tools responsesChatTools) (openai.ChatCompletionRequest, error) {
	chatReq := openai.ChatCompletionRequest{
		Model:               model,
		Temperature:         req.Temperature,
		TopP:                req.TopP,
		PresencePenalty:     req.PresencePenalty,
		FrequencyPenalty:    req.FrequencyPenalty,
		Verbosity:           openaisdk.ChatCompletionNewParamsVerbosity(req.Text.Verbosity),
		MaxCompletionTokens: req.MaxOutputTokens,
		Stream:              req.Stream,
		ParallelToolCalls:   req.ParallelToolCalls,
		ReasoningEffort:     openai.ReasoningEffort(req.Reasoning.Effort),
		ServiceTier:         req.ServiceTier,
		User:                req.User,
	}
	if req.SafetyIdentifier != "" || req.PromptCacheRetention != "" {
		return chatReq, fmt.Errorf("%w: safety_identifier and prompt_cache_retention are not supported by Chat Completion backends", internalapi.ErrInvalidRequestBody)
	}
	if req.PreviousResponseID != "" {
		return chatReq, fmt.Errorf("%w: previous_response_id is not supported by Chat Completion backends; provide the conversation in input", internalapi.ErrInvalidRequestBody)
	}
	if req.Conversation.OfConversationObject != nil || ptr.Deref(req.Conversation.OfString, "") != "" {
		return chatReq, fmt.Errorf("%w: conversation is not supported by Chat Completion backends; provide the conversation in input", internalapi.ErrInvalidRequestBody)
	}
	if ptr.Deref(req.Background, false) {
		return chatReq, fmt.Errorf("%w: background mode is not supported by Chat Completion backends", internalapi.ErrInvalidRequestBody)
	}
	if req.StreamOptions.IncludeObfuscation {
		return chatReq, fmt.Errorf("%w: stream obfuscation is not supported by Chat Completion backends", internalapi.ErrInvalidRequestBody)
	}
	if ptr.Deref(req.Store, false) {
		return chatReq, fmt.Errorf("%w: response storage is not supported by Chat Completion backends", internalapi.ErrInvalidRequestBody)
	}
	if (req.Truncation != "" && req.Truncation != "disabled") || len(req.ContextManagement) > 0 {
		return chatReq, fmt.Errorf("%w: automatic truncation and context management are not supported by Chat Completion backends", internalapi.ErrInvalidRequestBody)
	}
	if (req.Reasoning.Summary != "" && req.Reasoning.Summary != "auto") || req.Reasoning.GenerateSummary != "" {
		return chatReq, fmt.Errorf("%w: explicit reasoning summaries are not supported by Chat Completion backends", internalapi.ErrInvalidRequestBody)
	}
	if req.Prompt.ID != "" || req.Prompt.Version != "" || len(req.Prompt.Variables) > 0 {
		return chatReq, fmt.Errorf("%w: reusable prompts are not supported by Chat Completion backends", internalapi.ErrInvalidRequestBody)
	}
	if req.TopLogprobs != nil {
		return chatReq, fmt.Errorf("%w: top_logprobs is not supported by Chat Completion backends", internalapi.ErrInvalidRequestBody)
	}
	// Stateless Codex requests ask for this optional output even when there is no encrypted state to replay.
	for _, include := range req.Include {
		if include != "reasoning.encrypted_content" {
			return chatReq, fmt.Errorf("%w: include value %q is not supported by Chat Completion backends", internalapi.ErrInvalidRequestBody, include)
		}
	}

	format := req.Text.Format
	switch {
	case format.OfJSONSchema != nil:
		f := format.OfJSONSchema
		schema, err := json.Marshal(f.Schema)
		if err != nil {
			return chatReq, fmt.Errorf("%w: invalid response format schema: %w", internalapi.ErrInvalidRequestBody, err)
		}
		chatReq.ResponseFormat = &openai.ChatCompletionResponseFormatUnion{OfJSONSchema: &openai.ChatCompletionResponseFormatJSONSchema{
			Type: openai.ChatCompletionResponseFormatTypeJSONSchema,
			JSONSchema: openai.ChatCompletionResponseFormatJSONSchemaJSONSchema{
				Name: f.Name, Description: f.Description, Schema: schema, Strict: ptr.Deref(f.Strict, false),
			},
		}}
	case format.OfJSONObject != nil:
		chatReq.ResponseFormat = &openai.ChatCompletionResponseFormatUnion{OfJSONObject: &openai.ChatCompletionResponseFormatJSONObjectParam{Type: openai.ChatCompletionResponseFormatTypeJSONObject}}
	case format.OfText != nil:
		chatReq.ResponseFormat = &openai.ChatCompletionResponseFormatUnion{OfText: &openai.ChatCompletionResponseFormatTextParam{Type: openai.ChatCompletionResponseFormatTypeText}}
	}
	var err error
	chatReq.Tools, err = tools.convert(req.Tools)
	if err != nil {
		return chatReq, err
	}
	switch choice := req.ToolChoice; {
	case choice.OfToolChoiceMode != nil:
		chatReq.ToolChoice = &openai.ChatCompletionToolChoiceUnion{Value: *choice.OfToolChoiceMode}
	case choice.OfFunctionTool != nil && tools[choice.OfFunctionTool.Name] == (responsesChatTool{}):
		chatReq.ToolChoice = &openai.ChatCompletionToolChoiceUnion{Value: openai.ChatCompletionNamedToolChoice{
			Type:     openai.ToolTypeFunction,
			Function: openai.ChatCompletionNamedToolChoiceFunction{Name: choice.OfFunctionTool.Name},
		}}
	case choice.OfCustomTool != nil && tools[choice.OfCustomTool.Name].custom:
		chatReq.ToolChoice = &openai.ChatCompletionToolChoiceUnion{Value: openai.ChatCompletionNamedToolChoice{
			Type:     openai.ToolTypeFunction,
			Function: openai.ChatCompletionNamedToolChoiceFunction{Name: choice.OfCustomTool.Name},
		}}
	case choice != (openai.ResponseToolChoiceUnion{}):
		return chatReq, fmt.Errorf("%w: unsupported Responses tool choice", internalapi.ErrInvalidRequestBody)
	}

	if req.Stream {
		chatReq.StreamOptions = &openai.StreamOptions{IncludeUsage: true}
	}

	var messages []openai.ChatCompletionMessageParamUnion

	if req.Instructions != "" {
		messages = append(messages, openai.ChatCompletionMessageParamUnion{
			OfSystem: &openai.ChatCompletionSystemMessageParam{
				Role:    openai.ChatMessageRoleSystem,
				Content: openai.ContentUnion{Value: req.Instructions},
			},
		})
	}

	if req.Input.OfString != nil {
		messages = append(messages, openai.ChatCompletionMessageParamUnion{
			OfUser: &openai.ChatCompletionUserMessageParam{
				Role:    openai.ChatMessageRoleUser,
				Content: openai.StringOrUserRoleContentUnion{Value: *req.Input.OfString},
			},
		})
	} else if req.Input.OfInputItemList != nil {
		messages, err = convertInputItemsToMessages(req.Input.OfInputItemList, messages)
		if err != nil {
			return chatReq, err
		}
	}

	chatReq.Messages = messages

	return chatReq, nil
}

func copyResponsesSchema(value any, depth int) (any, error) {
	if depth >= 100 {
		return nil, fmt.Errorf("maximum function schema depth exceeded")
	}
	switch source := value.(type) {
	case map[string]any:
		if source == nil {
			return source, nil
		}
		result := make(map[string]any, len(source))
		for key, value := range source {
			var err error
			result[key], err = copyResponsesSchema(value, depth+1)
			if err != nil {
				return nil, err
			}
		}
		return result, nil
	case []any:
		result := make([]any, len(source))
		for i, value := range source {
			var err error
			result[i], err = copyResponsesSchema(value, depth+1)
			if err != nil {
				return nil, err
			}
		}
		return result, nil
	default:
		return value, nil
	}
}

// responsesFunctionParameters mirrors the Responses default by normalizing compatible
// schemas into strict mode on a copy. Every property becomes required; optional values
// must allow null, or callers can set strict:false to keep their schema unchanged.
// See https://developers.openai.com/api/docs/guides/function-calling#strict-mode.
func responsesFunctionParameters(tool *openai.FunctionToolParam) (map[string]any, bool, error) {
	if tool.Strict != nil {
		return tool.Parameters, *tool.Strict, nil
	}
	copied, err := copyResponsesSchema(tool.Parameters, 0)
	if err != nil {
		return nil, false, err
	}
	schema := copied.(map[string]any)
	if schema == nil {
		schema = map[string]any{"type": "object"}
	}
	if schema["type"] != "object" {
		return tool.Parameters, false, nil
	}
	pending := []map[string]any{schema}
	for visited := 0; len(pending) > 0; visited++ {
		if visited >= 50000 {
			return nil, false, fmt.Errorf("maximum number of function schema nodes exceeded")
		}
		current := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		for _, key := range []string{"allOf", "oneOf", "not", "if", "then", "else", "dependentRequired", "dependentSchemas", "patternProperties", "prefixItems"} {
			if _, unsupported := current[key]; unsupported {
				return tool.Parameters, false, nil
			}
		}
		for _, key := range []string{"properties", "$defs", "definitions"} {
			children, _ := current[key].(map[string]any)
			for _, child := range children {
				if child, ok := child.(map[string]any); ok {
					pending = append(pending, child)
				} else {
					return tool.Parameters, false, nil
				}
			}
		}
		if properties, ok := current["properties"].(map[string]any); ok || current["type"] == "object" {
			required := make([]any, 0, len(properties))
			for _, name := range slices.Sorted(maps.Keys(properties)) {
				required = append(required, name)
			}
			current["required"] = required
			current["additionalProperties"] = false
		}
		if items, ok := current["items"].(map[string]any); ok {
			pending = append(pending, items)
		}
		if variants, ok := current["anyOf"].([]any); ok {
			for _, variant := range variants {
				if variant, ok := variant.(map[string]any); ok {
					pending = append(pending, variant)
				}
			}
		}
	}
	return schema, true, nil
}

func convertInputItemsToMessages(items []openai.ResponseInputItemUnionParam, messages []openai.ChatCompletionMessageParamUnion) ([]openai.ChatCompletionMessageParamUnion, error) {
	for i := range items {
		item := &items[i]
		switch {
		case item.OfMessage != nil || item.OfInputMessage != nil:
			msg := item.OfMessage
			if msg == nil {
				msg = &openai.EasyInputMessageParam{
					Role:    item.OfInputMessage.Role,
					Content: openai.EasyInputMessageContentUnionParam{OfInputItemContentList: item.OfInputMessage.Content},
				}
			}
			for _, part := range msg.Content.OfInputItemContentList {
				if part.OfInputText == nil && part.OfInputImage == nil {
					return nil, fmt.Errorf("%w: only text and image message content is supported by Chat Completion backends", internalapi.ErrInvalidRequestBody)
				}
				if image := part.OfInputImage; image != nil && (image.FileID != "" || image.ImageURL == "") {
					return nil, fmt.Errorf("%w: image inputs must use image_url; file_id is not supported by Chat Completion backends", internalapi.ErrInvalidRequestBody)
				}
				if part.OfInputImage != nil && msg.Role != openai.ChatMessageRoleUser {
					return nil, fmt.Errorf("%w: image content is only supported in user messages", internalapi.ErrInvalidRequestBody)
				}
			}
			messages = append(messages, convertEasyInputMessage(msg))

		case item.OfOutputMessage != nil:
			messages = appendAssistantText(messages, extractOutputMessageText(item.OfOutputMessage))

		case item.OfReasoning != nil:
			text, err := responsesReasoningHistoryText(item.OfReasoning)
			if err != nil {
				return nil, err
			}
			if text != "" {
				messages = appendAssistantText(messages, text)
			}

		case item.OfFunctionCall != nil:
			fc := item.OfFunctionCall
			name := fc.Name
			if fc.Namespace != "" {
				name = namespacedChatToolName(fc.Namespace, fc.Name)
			}
			messages = appendToolCallAsAssistantMessage(messages, openai.ChatCompletionMessageToolCallParam{
				ID: ptr.To(fc.CallID),
				Function: openai.ChatCompletionMessageToolCallFunctionParam{
					Name:      name,
					Arguments: fc.Arguments,
				},
				Type: openai.ChatCompletionMessageToolCallTypeFunction,
			})

		case item.OfCustomToolCall != nil:
			fc := item.OfCustomToolCall
			// This wrapper only contains a string, which always has a JSON encoding.
			arguments, _ := json.Marshal(customChatToolArguments{Input: &fc.Input})
			messages = appendToolCallAsAssistantMessage(messages, openai.ChatCompletionMessageToolCallParam{
				ID: ptr.To(fc.CallID), Type: openai.ChatCompletionMessageToolCallTypeFunction,
				Function: openai.ChatCompletionMessageToolCallFunctionParam{Name: fc.Name, Arguments: string(arguments)},
			})

		case item.OfFunctionCallOutput != nil:
			fco := item.OfFunctionCallOutput
			var content string
			if fco.Output.OfString != nil {
				content = *fco.Output.OfString
			} else {
				var parts []string
				for _, part := range fco.Output.OfResponseFunctionCallOutputItemArray {
					if part.OfInputText == nil {
						return nil, fmt.Errorf("%w: only text function call outputs are supported", internalapi.ErrInvalidRequestBody)
					}
					parts = append(parts, part.OfInputText.Text)
				}
				content = strings.Join(parts, "\n\n")
			}
			messages = append(messages, responsesToolOutputMessage(fco.CallID, content))

		case item.OfCustomToolCallOutput != nil:
			fco := item.OfCustomToolCallOutput
			content := ptr.Deref(fco.Output.OfString, "")
			if fco.Output.OfString == nil {
				var parts []string
				for _, part := range fco.Output.OfOutputContentList {
					if part.OfInputText == nil {
						return nil, fmt.Errorf("%w: only text custom tool outputs are supported", internalapi.ErrInvalidRequestBody)
					}
					parts = append(parts, part.OfInputText.Text)
				}
				content = strings.Join(parts, "\n\n")
			}
			messages = append(messages, responsesToolOutputMessage(fco.CallID, content))
		case item.OfAgentReasoning != nil:
			var reasoning struct {
				EncryptedContent string `json:"encrypted_content"`
			}
			if err := json.Unmarshal(*item.OfAgentReasoning, &reasoning); err != nil {
				return nil, fmt.Errorf("%w: invalid agent reasoning: %w", internalapi.ErrInvalidRequestBody, err)
			}
			if reasoning.EncryptedContent != "" {
				return nil, fmt.Errorf("%w: encrypted reasoning history is not supported by Chat Completion backends", internalapi.ErrInvalidRequestBody)
			}
		case item.OfCompaction != nil || item.OfCompactionTrigger != nil || item.OfItemReference != nil:
			return nil, fmt.Errorf("%w: compaction and item references are not supported by Chat Completion backends at input index %d; provide the full conversation in input", internalapi.ErrInvalidRequestBody, i)
		default:
			// Skip input item kinds without a Chat Completion equivalent.
			continue
		}
	}

	return messages, nil
}

func responsesToolOutputMessage(callID, content string) openai.ChatCompletionMessageParamUnion {
	return openai.ChatCompletionMessageParamUnion{OfTool: &openai.ChatCompletionToolMessageParam{
		Role: openai.ChatMessageRoleTool, Content: openai.ContentUnion{Value: content}, ToolCallID: callID,
	}}
}

// responsesReasoningHistoryText preserves readable reasoning as assistant history.
// Opaque state requires a native Responses backend and must not be silently dropped.
func responsesReasoningHistoryText(item *openai.ResponseReasoningItem) (string, error) {
	if item.EncryptedContent != "" {
		return "", fmt.Errorf("%w: encrypted reasoning history is not supported by Chat Completion backends", internalapi.ErrInvalidRequestBody)
	}
	var parts []string
	for _, summary := range item.Summary {
		if summary.Type != "summary_text" {
			return "", fmt.Errorf("%w: unsupported reasoning summary type %q", internalapi.ErrInvalidRequestBody, summary.Type)
		}
		if summary.Text != "" {
			parts = append(parts, summary.Text)
		}
	}
	for _, content := range item.Content {
		if content.Type != "reasoning_text" && content.Type != "text" {
			return "", fmt.Errorf("%w: unsupported reasoning content type %q", internalapi.ErrInvalidRequestBody, content.Type)
		}
		if content.Text != "" {
			parts = append(parts, content.Text)
		}
	}
	return strings.Join(parts, "\n\n"), nil
}

func appendAssistantText(messages []openai.ChatCompletionMessageParamUnion, text string) []openai.ChatCompletionMessageParamUnion {
	if n := len(messages); n > 0 && messages[n-1].OfAssistant != nil {
		previous := messages[n-1].OfAssistant
		if before, ok := previous.Content.Value.(string); ok && before != "" {
			if text == "" {
				return messages
			}
			text = before + "\n\n" + text
		}
		previous.Content = openai.StringOrAssistantRoleContentUnion{Value: text}
		return messages
	}
	return append(messages, openai.ChatCompletionMessageParamUnion{
		OfAssistant: &openai.ChatCompletionAssistantMessageParam{
			Role:    openai.ChatMessageRoleAssistant,
			Content: openai.StringOrAssistantRoleContentUnion{Value: text},
		},
	})
}

func appendToolCallAsAssistantMessage(messages []openai.ChatCompletionMessageParamUnion, toolCall openai.ChatCompletionMessageToolCallParam) []openai.ChatCompletionMessageParamUnion {
	n := len(messages)
	if n > 0 && messages[n-1].OfAssistant != nil {
		messages[n-1].OfAssistant.ToolCalls = append(messages[n-1].OfAssistant.ToolCalls, toolCall)
		return messages
	}
	return append(messages, openai.ChatCompletionMessageParamUnion{
		OfAssistant: &openai.ChatCompletionAssistantMessageParam{
			Role:      openai.ChatMessageRoleAssistant,
			ToolCalls: []openai.ChatCompletionMessageToolCallParam{toolCall},
		},
	})
}

func convertEasyInputMessage(msg *openai.EasyInputMessageParam) openai.ChatCompletionMessageParamUnion {
	contentValue := ptr.Deref(msg.Content.OfString, extractInputContentText(msg.Content.OfInputItemContentList))
	switch msg.Role {
	case openai.ChatMessageRoleAssistant:
		return openai.ChatCompletionMessageParamUnion{
			OfAssistant: &openai.ChatCompletionAssistantMessageParam{
				Role:    openai.ChatMessageRoleAssistant,
				Content: openai.StringOrAssistantRoleContentUnion{Value: contentValue},
			},
		}
	case openai.ChatMessageRoleSystem:
		return openai.ChatCompletionMessageParamUnion{
			OfSystem: &openai.ChatCompletionSystemMessageParam{
				Role:    openai.ChatMessageRoleSystem,
				Content: openai.ContentUnion{Value: contentValue},
			},
		}
	case openai.ChatMessageRoleDeveloper:
		return openai.ChatCompletionMessageParamUnion{
			OfDeveloper: &openai.ChatCompletionDeveloperMessageParam{
				Role:    openai.ChatMessageRoleDeveloper,
				Content: openai.ContentUnion{Value: contentValue},
			},
		}
	default:
		return openai.ChatCompletionMessageParamUnion{
			OfUser: &openai.ChatCompletionUserMessageParam{
				Role:    openai.ChatMessageRoleUser,
				Content: convertEasyInputContent(msg.Content),
			},
		}
	}
}

func extractInputContentText(content []openai.ResponseInputContentUnionParam) string {
	var parts []string
	for _, c := range content {
		if c.OfInputText != nil {
			parts = append(parts, c.OfInputText.Text)
		}
	}
	return strings.Join(parts, "\n\n")
}

func convertEasyInputContent(content openai.EasyInputMessageContentUnionParam) openai.StringOrUserRoleContentUnion {
	if content.OfString != nil {
		return openai.StringOrUserRoleContentUnion{Value: *content.OfString}
	}
	if content.OfInputItemContentList != nil {
		var parts []openai.ChatCompletionContentPartUserUnionParam
		for _, c := range content.OfInputItemContentList {
			switch {
			case c.OfInputText != nil:
				parts = append(parts, openai.ChatCompletionContentPartUserUnionParam{
					OfText: &openai.ChatCompletionContentPartTextParam{
						Text: c.OfInputText.Text,
						Type: string(openai.ChatCompletionContentPartTextTypeText),
					},
				})
			case c.OfInputImage != nil:
				parts = append(parts, openai.ChatCompletionContentPartUserUnionParam{
					OfImageURL: &openai.ChatCompletionContentPartImageParam{
						ImageURL: openai.ChatCompletionContentPartImageImageURLParam{
							URL:    c.OfInputImage.ImageURL,
							Detail: openai.ChatCompletionContentPartImageImageURLDetail(c.OfInputImage.Detail),
						},
						Type: openai.ChatCompletionContentPartImageTypeImageURL,
					},
				})
			}
		}
		return openai.StringOrUserRoleContentUnion{Value: parts}
	}
	return openai.StringOrUserRoleContentUnion{Value: ""}
}

func NewResponsesViaChatCompletionTranslator(inner OpenAIChatCompletionTranslator) OpenAIResponsesTranslator {
	return &responsesViaChatCompletionTranslator{inner: inner}
}

type responsesViaChatCompletionTranslator struct {
	inner           OpenAIChatCompletionTranslator
	requestModel    internalapi.RequestModel
	stream          bool
	buffered        []byte
	streamConverter chatCompletionStreamToResponsesConverter
	tokenUsage      metrics.TokenUsage
}

func (t *responsesViaChatCompletionTranslator) RequestBody(_ []byte, req *openai.ResponseRequest, _ bool) (
	newHeaders []internalapi.Header, newBody []byte, err error,
) {
	t.requestModel = req.Model
	t.stream = req.Stream
	t.streamConverter.requestModel = req.Model
	t.streamConverter.requestConfig = &openai.ResponseRequest{
		Temperature: req.Temperature, TopP: req.TopP, Text: req.Text, Reasoning: req.Reasoning,
		PresencePenalty: req.PresencePenalty, FrequencyPenalty: req.FrequencyPenalty,
		Tools: req.Tools, ToolChoice: req.ToolChoice, ParallelToolCalls: req.ParallelToolCalls, User: req.User,
		Instructions: req.Instructions, Metadata: req.Metadata,
	}

	t.streamConverter.translatedTools = make(responsesChatTools)
	chatReq, err := responsesRequestToChatCompletionRequest(req, req.Model, t.streamConverter.translatedTools)
	if err != nil {
		return nil, nil, err
	}
	t.streamConverter.requestConfig.MaxOutputTokens = chatReq.MaxCompletionTokens

	raw, err := json.Marshal(chatReq)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to marshal chat completion request: %w", err)
	}

	// Bridging always changes the wire format, so require a body even from passthrough translators.
	newHeaders, newBody, err = t.inner.RequestBody(raw, &chatReq, true)
	if err != nil {
		return nil, nil, err
	}

	if len(newBody) == 0 {
		return nil, nil, fmt.Errorf("inner translator returned an empty request body")
	}

	return
}

func (t *responsesViaChatCompletionTranslator) ResponseHeaders(headers map[string]string) ([]internalapi.Header, error) {
	return t.inner.ResponseHeaders(headers)
}

func (t *responsesViaChatCompletionTranslator) ResponseBody(respHeaders map[string]string, body io.Reader, endOfStream bool, span tracingapi.ResponsesSpan) (
	newHeaders []internalapi.Header, newBody []byte, tokenUsage metrics.TokenUsage, responseModel string, err error,
) {
	if body == nil {
		return nil, nil, tokenUsage, t.requestModel, fmt.Errorf("body is nil")
	}

	rawBody, err := io.ReadAll(body)
	if err != nil {
		return nil, nil, tokenUsage, t.requestModel, fmt.Errorf("failed to read body: %w", err)
	}

	innerHeaders, innerBody, tokenUsage, innerModel, innerErr := t.inner.ResponseBody(
		respHeaders, bytes.NewReader(rawBody), endOfStream, nil,
	)
	var overloaded *StreamOverloadedError
	var streamErr *StreamResponseError
	if innerErr != nil && (!t.stream || (!errors.As(innerErr, &overloaded) && !errors.As(innerErr, &streamErr))) {
		return innerHeaders, innerBody, tokenUsage, cmp.Or(innerModel, t.requestModel), innerErr
	}

	chatData := innerBody
	if chatData == nil {
		chatData = rawBody
	}

	if !t.stream {
		if len(chatData) == 0 {
			return nil, nil, tokenUsage, cmp.Or(innerModel, t.requestModel), fmt.Errorf("empty response body")
		}

		resp := &openai.ChatCompletionResponse{}
		if err = json.Unmarshal(chatData, resp); err != nil {
			return nil, nil, tokenUsage, cmp.Or(innerModel, t.requestModel), fmt.Errorf("failed to unmarshal chat completion response: %w", err)
		}
		fallbackModel := cmp.Or(innerModel, t.requestModel)
		responsesResp := chatCompletionToResponse(resp, fallbackModel)
		for i := range responsesResp.Output {
			if call := responsesResp.Output[i].OfFunctionCall; call != nil {
				responsesResp.Output[i], err = t.streamConverter.translatedTools.restore(call)
				if err != nil {
					failResponsesCustomToolCall(responsesResp, err)
					break
				}
			}
		}
		responsesResp.Output = withoutOmittedResponsesItems(responsesResp.Output)
		applyResponsesRequestSettings(responsesResp, t.streamConverter.requestConfig)
		newBody, err = json.Marshal(responsesResp)
		if err != nil {
			return nil, nil, tokenUsage, fallbackModel, fmt.Errorf("failed to marshal response: %w", err)
		}
		if span != nil {
			span.RecordResponse(responsesResp)
		}
		return withContentLengthHeader(innerHeaders, len(newBody)), newBody, tokenUsage, fallbackModel, nil
	}

	t.streamConverter.requestModel = cmp.Or(innerModel, t.requestModel)
	newBody = []byte{}
	t.buffered = append(t.buffered, chatData...)
	for {
		i := bytes.IndexByte(t.buffered, '\n')
		if i == -1 {
			break
		}
		line := t.buffered[:i]
		t.buffered = t.buffered[i+1:]
		newBody = append(newBody, t.streamConverter.processLine(line)...)
	}
	t.tokenUsage.Override(tokenUsage)
	if endOfStream && t.streamConverter.err == nil {
		if len(t.buffered) > 0 {
			newBody = append(newBody, t.streamConverter.processLine(t.buffered)...)
			t.buffered = nil
		}
		if t.streamConverter.started && !t.streamConverter.finished && !t.streamConverter.terminalEmitted && !t.streamConverter.receivedError {
			t.streamConverter.stopReason = openai.ChatCompletionChoicesFinishReasonError
			response := t.streamConverter.buildFinalResponse("failed", nil)
			newBody = t.streamConverter.appendOutputDoneEvents(newBody, &response)
			t.streamConverter.finished = true
			t.streamConverter.pendingStatus = "failed"
		}
		if t.streamConverter.finished {
			usage := t.streamConverter.lastUsage
			if usage == nil && !t.tokenUsage.IsZero() {
				input, _ := t.tokenUsage.InputTokens()
				output, _ := t.tokenUsage.OutputTokens()
				total, hasTotal := t.tokenUsage.TotalTokens()
				if !hasTotal {
					total = input + output
				}
				usage = &openai.Usage{PromptTokens: int(input), CompletionTokens: int(output), TotalTokens: int(total)}
				cached, hasCached := t.tokenUsage.CachedInputTokens()
				written, hasWritten := t.tokenUsage.CacheCreationInputTokens()
				if hasCached || hasWritten {
					usage.PromptTokensDetails = &openai.PromptTokensDetails{CachedTokens: int(cached), CacheWriteTokens: int(written)}
				}
				if reasoning, ok := t.tokenUsage.ReasoningTokens(); ok {
					usage.CompletionTokensDetails = &openai.CompletionTokensDetails{ReasoningTokens: int(reasoning)}
				}
			}
			newBody = t.streamConverter.appendTerminalEvent(newBody, t.streamConverter.pendingStatus, usage)
		}
	}
	if t.streamConverter.err != nil {
		return innerHeaders, newBody, tokenUsage, cmp.Or(innerModel, t.requestModel), t.streamConverter.err
	}
	if span != nil {
		for line := range bytes.SplitSeq(newBody, []byte("\n")) {
			if data, ok := cutSSEDataPrefix(line); ok {
				var event openai.ResponseStreamEventUnion
				if err := json.Unmarshal(data, &event); err != nil {
					return innerHeaders, newBody, tokenUsage, cmp.Or(innerModel, t.requestModel), fmt.Errorf("failed to decode converted response event: %w", err)
				}
				span.RecordResponseChunk(&event)
			}
		}
	}
	responseModel = cmp.Or(t.streamConverter.model, innerModel, t.requestModel)
	return innerHeaders, newBody, tokenUsage, responseModel, innerErr
}

func (t *responsesViaChatCompletionTranslator) ResponseError(respHeaders map[string]string, body io.Reader) ([]internalapi.Header, []byte, error) {
	return t.inner.ResponseError(respHeaders, body)
}

func withContentLengthHeader(headers []internalapi.Header, bodyLen int) []internalapi.Header {
	for i := range headers {
		if headers[i].Key() == contentLengthHeaderName {
			headers[i] = internalapi.Header{contentLengthHeaderName, strconv.Itoa(bodyLen)}
			return headers
		}
	}
	return append(headers, internalapi.Header{contentLengthHeaderName, strconv.Itoa(bodyLen)})
}

func extractOutputMessageText(msg *openai.ResponseOutputMessage) string {
	var textParts []string
	if msg.Content.OfString != nil {
		textParts = append(textParts, *msg.Content.OfString)
	} else if msg.Content.OfContentArray != nil {
		for _, block := range msg.Content.OfContentArray {
			if block.OfOutputText != nil {
				textParts = append(textParts, block.OfOutputText.Text)
			}
			if block.OfRefusal != nil {
				textParts = append(textParts, block.OfRefusal.Refusal)
			}
		}
	}
	return strings.Join(textParts, "\n\n")
}
