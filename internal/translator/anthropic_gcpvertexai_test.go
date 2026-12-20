// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"bytes"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genai"
	"k8s.io/utils/ptr"

	anthropicschema "github.com/envoyproxy/ai-gateway/internal/apischema/anthropic"
	"github.com/envoyproxy/ai-gateway/internal/apischema/gcp"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

func TestAnthropicToGCPVertexAITranslator_RequestBody(t *testing.T) {
	translator := NewAnthropicToGCPVertexAITranslator("")

	req := &anthropicschema.MessagesRequest{
		Model:     "gemini-2.5-flash",
		MaxTokens: 64,
		System:    &anthropicschema.SystemPrompt{Text: "be terse"},
		Messages: []anthropicschema.MessageParam{
			{Role: anthropicschema.MessageRoleUser, Content: anthropicschema.MessageContent{Text: "hi"}},
		},
	}
	rawBody, err := json.Marshal(req)
	require.NoError(t, err)

	headers, body, err := translator.RequestBody(rawBody, req, false)
	require.NoError(t, err)
	require.NotNil(t, headers)
	require.NotNil(t, body)

	assert.Equal(t, pathHeaderName, headers[0].Key())
	assert.Equal(t, "publishers/google/models/gemini-2.5-flash:generateContent", headers[0].Value())

	assert.Equal(t, contentLengthHeaderName, headers[1].Key())

	var gcpReq gcp.GenerateContentRequest
	require.NoError(t, json.Unmarshal(body, &gcpReq))
	require.NotNil(t, gcpReq.SystemInstruction)
	require.Len(t, gcpReq.SystemInstruction.Parts, 1)
	assert.Equal(t, "be terse", gcpReq.SystemInstruction.Parts[0].Text)
	require.Len(t, gcpReq.Contents, 1)
	assert.Equal(t, genai.RoleUser, gcpReq.Contents[0].Role)
	require.Len(t, gcpReq.Contents[0].Parts, 1)
	assert.Equal(t, "hi", gcpReq.Contents[0].Parts[0].Text)
	require.NotNil(t, gcpReq.GenerationConfig)
	assert.Equal(t, int32(64), gcpReq.GenerationConfig.MaxOutputTokens)
}

func TestAnthropicToGCPVertexAITranslator_RequestBody_PromotesSystemMessages(t *testing.T) {
	translator := NewAnthropicToGCPVertexAITranslator("")
	req := &anthropicschema.MessagesRequest{
		Model:     "gemini-2.5-flash",
		MaxTokens: 64,
		System:    &anthropicschema.SystemPrompt{Text: "be terse"},
		Messages: []anthropicschema.MessageParam{
			{Role: anthropicschema.MessageRoleUser, Content: anthropicschema.MessageContent{Text: "hi"}},
			{Role: "system", Content: anthropicschema.MessageContent{Text: "answer in French"}},
			{Role: anthropicschema.MessageRoleUser, Content: anthropicschema.MessageContent{Text: "again"}},
		},
	}
	rawBody, err := json.Marshal(req)
	require.NoError(t, err)
	_, body, err := translator.RequestBody(rawBody, req, false)
	require.NoError(t, err)

	var gcpReq gcp.GenerateContentRequest
	require.NoError(t, json.Unmarshal(body, &gcpReq))
	require.NotNil(t, gcpReq.SystemInstruction)
	var system []string
	for _, p := range gcpReq.SystemInstruction.Parts {
		system = append(system, p.Text)
	}
	assert.Equal(t, []string{"be terse", "answer in French"}, system)
	var turns []string
	for _, c := range gcpReq.Contents {
		for _, p := range c.Parts {
			turns = append(turns, c.Role+":"+p.Text)
		}
	}
	assert.Equal(t, []string{"user:hi", "user:again"}, turns)
}

func TestCoalesceAnthropicAssistantMessages(t *testing.T) {
	text := func(s string) anthropicschema.ContentBlockParam {
		return anthropicschema.ContentBlockParam{Text: &anthropicschema.TextBlockParam{Type: "text", Text: s}}
	}
	first := []anthropicschema.ContentBlockParam{text("a")}
	messages := []anthropicschema.MessageParam{
		{Role: anthropicschema.MessageRoleUser, Content: anthropicschema.MessageContent{Text: "q"}},
		{Role: anthropicschema.MessageRoleAssistant, Content: anthropicschema.MessageContent{Array: first}},
		{Role: anthropicschema.MessageRoleAssistant, Content: anthropicschema.MessageContent{Text: "b"}},
		{Role: anthropicschema.MessageRoleAssistant, Content: anthropicschema.MessageContent{Array: []anthropicschema.ContentBlockParam{text("c")}}},
		{Role: anthropicschema.MessageRoleUser, Content: anthropicschema.MessageContent{Text: "q2"}},
		{Role: anthropicschema.MessageRoleAssistant, Content: anthropicschema.MessageContent{Text: "d"}},
	}
	got := coalesceAnthropicAssistantMessages(messages)
	require.Len(t, got, 4)
	require.Equal(t, []anthropicschema.ContentBlockParam{text("a"), text("b"), text("c")}, got[1].Content.Array)
	require.Equal(t, "d", got[3].Content.Text)
	require.Len(t, first, 1)
	require.Equal(t, "b", messages[2].Content.Text)

	long := make([]anthropicschema.MessageParam, 8000)
	for i := range long {
		long[i] = anthropicschema.MessageParam{Role: anthropicschema.MessageRoleAssistant, Content: anthropicschema.MessageContent{Text: "x"}}
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	coalesceAnthropicAssistantMessages(long)
	runtime.ReadMemStats(&after)
	require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(64<<20))
}

func TestAnthropicToGCPVertexAITranslator_RequestBody_Effort(t *testing.T) {
	tests := []struct {
		name         string
		model        string
		thinking     *anthropicschema.Thinking
		effort       anthropicschema.OutputConfigEffort
		wantLevel    genai.ThinkingLevel
		wantIncludes *bool
		wantBudget   *int32
	}{
		{name: "low effort maps to low thinking", model: "gemini-3.6-flash", effort: anthropicschema.OutputConfigEffortLow, wantLevel: genai.ThinkingLevelLow},
		{name: "high effort maps to high thinking", model: "gemini-3.6-flash", effort: anthropicschema.OutputConfigEffortHigh, wantLevel: genai.ThinkingLevelHigh},
		{name: "effort is omitted for unsupported model", model: "gemini-2.5-flash", effort: anthropicschema.OutputConfigEffortHigh},
		{name: "max effort maps to high thinking before Gemini 4", model: "gemini-3-pro", effort: anthropicschema.OutputConfigEffortMax, wantLevel: genai.ThinkingLevelHigh},
		{name: "max effort maps to xhigh thinking on Gemini 4", model: "gemini-4-neon", effort: anthropicschema.OutputConfigEffortMax, wantLevel: genai.ThinkingLevelXhigh},
		{name: "xhigh effort is capped to high before Gemini 4", model: "gemini-3-flash", effort: anthropicschema.OutputConfigEffortXhigh, wantLevel: genai.ThinkingLevelHigh},
		{name: "xhigh effort maps to xhigh thinking on Gemini 4", model: "gemini-4-neon", effort: anthropicschema.OutputConfigEffortXhigh, wantLevel: genai.ThinkingLevelXhigh},
		{
			name:      "effort preserves thoughts requested by adaptive thinking",
			model:     "gemini-3.6-flash",
			thinking:  &anthropicschema.Thinking{Adaptive: &anthropicschema.ThinkingAdaptive{Type: "adaptive"}},
			effort:    anthropicschema.OutputConfigEffortHigh,
			wantLevel: genai.ThinkingLevelHigh, wantIncludes: ptr.To(true),
		},
		{
			name:      "effort with enabled thinking replaces the budget with a level",
			model:     "gemini-3.6-flash",
			thinking:  &anthropicschema.Thinking{Enabled: &anthropicschema.ThinkingEnabled{Type: "enabled", BudgetTokens: 2048}},
			effort:    anthropicschema.OutputConfigEffortLow,
			wantLevel: genai.ThinkingLevelLow, wantIncludes: ptr.To(true),
		},
		{
			name:         "effort keeps thoughts unrequested for omitted display",
			model:        "gemini-3.6-flash",
			thinking:     &anthropicschema.Thinking{Enabled: &anthropicschema.ThinkingEnabled{Type: "enabled", BudgetTokens: 2048, Display: "omitted"}},
			effort:       anthropicschema.OutputConfigEffortHigh,
			wantLevel:    genai.ThinkingLevelHigh,
			wantIncludes: ptr.To(false),
		},
		{
			name:         "effort without level support keeps the thinking budget",
			model:        "gemini-2.5-flash",
			thinking:     &anthropicschema.Thinking{Enabled: &anthropicschema.ThinkingEnabled{Type: "enabled", BudgetTokens: 2048}},
			effort:       anthropicschema.OutputConfigEffortHigh,
			wantIncludes: ptr.To(true),
			wantBudget:   ptr.To(int32(2048)),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			translator := NewAnthropicToGCPVertexAITranslator("")
			req := &anthropicschema.MessagesRequest{
				Model:        tt.model,
				MaxTokens:    64,
				Thinking:     tt.thinking,
				OutputConfig: &anthropicschema.OutputConfig{Effort: tt.effort},
				Messages: []anthropicschema.MessageParam{
					{Role: anthropicschema.MessageRoleUser, Content: anthropicschema.MessageContent{Text: "think"}},
				},
			}
			rawBody, err := json.Marshal(req)
			require.NoError(t, err)
			_, body, err := translator.RequestBody(rawBody, req, false)
			require.NoError(t, err)

			var gcpReq gcp.GenerateContentRequest
			require.NoError(t, json.Unmarshal(body, &gcpReq))
			require.NotNil(t, gcpReq.GenerationConfig)
			if tt.wantLevel == "" && tt.wantIncludes == nil && tt.wantBudget == nil {
				assert.Nil(t, gcpReq.GenerationConfig.ThinkingConfig)
				return
			}
			tc := gcpReq.GenerationConfig.ThinkingConfig
			require.NotNil(t, tc)
			assert.Equal(t, tt.wantLevel, tc.ThinkingLevel)
			if tt.wantIncludes == nil {
				assert.False(t, tc.IncludeThoughts)
			} else {
				assert.Equal(t, *tt.wantIncludes, tc.IncludeThoughts)
			}
			if tt.wantBudget == nil {
				assert.Nil(t, tc.ThinkingBudget)
			} else {
				require.NotNil(t, tc.ThinkingBudget)
				assert.Equal(t, *tt.wantBudget, *tc.ThinkingBudget)
			}
		})
	}
}

func TestAnthropicToGCPVertexAITranslator_RequestBody_StreamingPaths(t *testing.T) {
	tests := []struct {
		name         string
		stream       bool
		expectedPath string
	}{
		{
			name:         "non-streaming uses generateContent",
			stream:       false,
			expectedPath: "publishers/google/models/gemini-2.5-flash:generateContent",
		},
		{
			name:         "streaming uses streamGenerateContent with alt=sse",
			stream:       true,
			expectedPath: "publishers/google/models/gemini-2.5-flash:streamGenerateContent?alt=sse",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			translator := NewAnthropicToGCPVertexAITranslator("")

			req := &anthropicschema.MessagesRequest{
				Model:     "gemini-2.5-flash",
				MaxTokens: 100,
				Stream:    tt.stream,
				Messages: []anthropicschema.MessageParam{
					{Role: anthropicschema.MessageRoleUser, Content: anthropicschema.MessageContent{Text: "Hello"}},
				},
			}
			rawBody, err := json.Marshal(req)
			require.NoError(t, err)

			headers, _, err := translator.RequestBody(rawBody, req, false)
			require.NoError(t, err)

			pathHeader := headers[0]
			require.Equal(t, pathHeaderName, pathHeader.Key())
			assert.Equal(t, tt.expectedPath, pathHeader.Value())
		})
	}
}

func TestAnthropicToGCPVertexAITranslator_RequestBody_ModelNameOverride(t *testing.T) {
	translator := NewAnthropicToGCPVertexAITranslator("gemini-2.5-pro")

	req := &anthropicschema.MessagesRequest{
		Model:     "gemini-2.5-flash",
		MaxTokens: 100,
		Messages: []anthropicschema.MessageParam{
			{Role: anthropicschema.MessageRoleUser, Content: anthropicschema.MessageContent{Text: "Hello"}},
		},
	}
	rawBody, err := json.Marshal(req)
	require.NoError(t, err)

	headers, _, err := translator.RequestBody(rawBody, req, false)
	require.NoError(t, err)
	assert.Equal(t, "publishers/google/models/gemini-2.5-pro:generateContent", headers[0].Value())
}

func TestAnthropicToGCPVertexAITranslator_RequestBody_ToolResultFollowupStartsNewTurn(t *testing.T) {
	translator := NewAnthropicToGCPVertexAITranslator("")
	req := &anthropicschema.MessagesRequest{
		Model:     "gemini-2.5-flash",
		MaxTokens: 100,
		Messages: []anthropicschema.MessageParam{
			{Role: anthropicschema.MessageRoleAssistant, Content: anthropicschema.MessageContent{Array: []anthropicschema.ContentBlockParam{
				{ToolUse: &anthropicschema.ToolUseBlockParam{Type: "tool_use", ID: "t1", Name: "search", Input: map[string]any{"q": "a"}}},
				{ToolUse: &anthropicschema.ToolUseBlockParam{Type: "tool_use", ID: "t2", Name: "search", Input: map[string]any{"q": "b"}}},
			}}},
			{Role: anthropicschema.MessageRoleUser, Content: anthropicschema.MessageContent{Array: []anthropicschema.ContentBlockParam{
				{Text: &anthropicschema.TextBlockParam{Type: "text", Text: "before results"}},
				{ToolResult: &anthropicschema.ToolResultBlockParam{Type: "tool_result", ToolUseID: "t1", Content: &anthropicschema.ToolResultContent{Text: "result a"}}},
			}}},
			{Role: anthropicschema.MessageRoleUser, Content: anthropicschema.MessageContent{Array: []anthropicschema.ContentBlockParam{
				{ToolResult: &anthropicschema.ToolResultBlockParam{Type: "tool_result", ToolUseID: "t2", Content: &anthropicschema.ToolResultContent{Text: "result b"}}},
				{Text: &anthropicschema.TextBlockParam{Type: "text", Text: "continue"}},
			}}},
		},
	}
	rawBody, err := json.Marshal(req)
	require.NoError(t, err)
	_, body, err := translator.RequestBody(rawBody, req, false)
	require.NoError(t, err)

	var gcpReq gcp.GenerateContentRequest
	require.NoError(t, json.Unmarshal(body, &gcpReq))
	require.Len(t, gcpReq.Contents, 4)
	require.Len(t, gcpReq.Contents[1].Parts, 1)
	require.Equal(t, "before results", gcpReq.Contents[1].Parts[0].Text)
	require.Len(t, gcpReq.Contents[2].Parts, 2)
	require.NotNil(t, gcpReq.Contents[2].Parts[0].FunctionResponse)
	require.NotNil(t, gcpReq.Contents[2].Parts[1].FunctionResponse)
	require.Equal(t, "result a", gcpReq.Contents[2].Parts[0].FunctionResponse.Response["output"])
	require.Equal(t, "result b", gcpReq.Contents[2].Parts[1].FunctionResponse.Response["output"])
	require.Len(t, gcpReq.Contents[3].Parts, 1)
	require.Equal(t, "continue", gcpReq.Contents[3].Parts[0].Text)
}

func TestAnthropicToGCPVertexAITranslator_RequestBody_ToolResultTurnBoundaries(t *testing.T) {
	const firstCall = `{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"first","input":{}}]}`
	const firstResult = `{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"first result"}]}`
	const secondCall = `{"role":"assistant","content":[{"type":"tool_use","id":"t2","name":"second","input":{}}]}`
	const secondResult = `{"role":"user","content":[{"type":"tool_result","tool_use_id":"t2","content":"second result"}]}`
	const text = `{"role":"user","content":"continue"}`
	for _, tt := range []struct {
		name     string
		boundary string
		wantRole string
	}{
		{name: "text turn", boundary: text, wantRole: genai.RoleUser},
		{name: "model turn", boundary: secondCall, wantRole: genai.RoleModel},
	} {
		t.Run(tt.name, func(t *testing.T) {
			raw := []byte(`{"model":"gemini-2.5-flash","max_tokens":100,"messages":[` + strings.Join([]string{firstCall, firstResult, tt.boundary, secondResult}, ",") + `]}`)
			var req anthropicschema.MessagesRequest
			require.NoError(t, json.Unmarshal(raw, &req))
			_, body, err := NewAnthropicToGCPVertexAITranslator("").RequestBody(raw, &req, false)
			require.NoError(t, err)

			var translated gcp.GenerateContentRequest
			require.NoError(t, json.Unmarshal(body, &translated))
			require.Len(t, translated.Contents, 4)
			require.Equal(t, tt.wantRole, translated.Contents[2].Role)
			for i, want := range []string{"first result", "second result"} {
				parts := translated.Contents[2*i+1].Parts
				require.Len(t, parts, 1)
				res := parts[0].FunctionResponse
				require.NotNil(t, res)
				require.Equal(t, want, res.Response["output"])
			}
		})
	}
}

func TestAnthropicToGCPVertexAITranslator_RequestBody_RejectsUntranslatableToolResult(t *testing.T) {
	for _, tt := range []struct {
		name  string
		block string
	}{
		{name: "search result", block: `{"type":"search_result","source":"https://example.com","title":"Search","content":[{"type":"text","text":"evidence"}]}`},
		{name: "document", block: `{"type":"document","source":{"type":"text","media_type":"text/plain","data":"evidence"}}`},
		{name: "URL image", block: `{"type":"image","source":{"type":"url","url":"https://example.com/image.png"}}`},
		{name: "malformed base64 image", block: `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"not-base64!"}}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			raw := []byte(`{"model":"gemini-3-flash","max_tokens":100,"messages":[
				{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"search","input":{}}]},
				{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"text","text":"partial evidence"},` + tt.block + `]}]}
			]}`)
			var req anthropicschema.MessagesRequest
			require.NoError(t, json.Unmarshal(raw, &req))
			_, body, err := NewAnthropicToGCPVertexAITranslator("").RequestBody(raw, &req, false)
			require.ErrorIs(t, err, internalapi.ErrInvalidRequestBody)
			require.Empty(t, body)
		})
	}
}

func TestAnthropicToGCPVertexAITranslator_RequestBody_ToolResultImageByModel(t *testing.T) {
	const messages = `[
		{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"screenshot","input":{}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}]}
	]`
	request := func(t *testing.T, model string) ([]byte, error) {
		raw := []byte(`{"model":"` + model + `","max_tokens":100,"messages":` + messages + `}`)
		var req anthropicschema.MessagesRequest
		require.NoError(t, json.Unmarshal(raw, &req))
		_, body, err := NewAnthropicToGCPVertexAITranslator("").RequestBody(raw, &req, false)
		return body, err
	}

	t.Run("Gemini 2.5 rejects", func(t *testing.T) {
		body, err := request(t, "gemini-2.5-flash")
		require.ErrorIs(t, err, internalapi.ErrInvalidRequestBody)
		require.Empty(t, body)
	})
	t.Run("Gemini 3 nests the image in the function response", func(t *testing.T) {
		body, err := request(t, "gemini-3-flash")
		require.NoError(t, err)
		var gcr gcp.GenerateContentRequest
		require.NoError(t, json.Unmarshal(body, &gcr))
		response := gcr.Contents[len(gcr.Contents)-1].Parts[0].FunctionResponse
		require.NotNil(t, response)
		require.Len(t, response.Parts, 1)
		require.Equal(t, "image/png", response.Parts[0].InlineData.MIMEType)
	})
}

func TestAnthropicToGCPVertexAITranslator_RequestBody_JsonSchema(t *testing.T) {
	translator := NewAnthropicToGCPVertexAITranslator("")
	req := &anthropicschema.MessagesRequest{
		Model:     "gemini-2.5-flash",
		MaxTokens: 100,
		OutputConfig: &anthropicschema.OutputConfig{Format: &anthropicschema.JSONOutputFormat{
			Type: "json_schema", Schema: json.RawMessage(`{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"]}`),
		}},
		Messages: []anthropicschema.MessageParam{
			{Role: anthropicschema.MessageRoleUser, Content: anthropicschema.MessageContent{Text: "answer as JSON"}},
		},
	}
	rawBody, err := json.Marshal(req)
	require.NoError(t, err)
	_, body, err := translator.RequestBody(rawBody, req, false)
	require.NoError(t, err)

	var gcpReq gcp.GenerateContentRequest
	require.NoError(t, json.Unmarshal(body, &gcpReq))
	require.Equal(t, "application/json", gcpReq.GenerationConfig.ResponseMIMEType)
	require.Equal(t, map[string]any{
		"type": "object", "properties": map[string]any{"answer": map[string]any{"type": "string"}}, "required": []any{"answer"},
	}, gcpReq.GenerationConfig.ResponseJsonSchema)
}

func TestAnthropicToGCPVertexAITranslator_RequestBody_ToolUseRoundTrip(t *testing.T) {
	translator := NewAnthropicToGCPVertexAITranslator("")

	req := &anthropicschema.MessagesRequest{
		Model:     "gemini-2.5-flash",
		MaxTokens: 100,
		Tools: []anthropicschema.ToolUnion{
			{Tool: &anthropicschema.Tool{
				Name:        "get_weather",
				Description: "Get the weather",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}}}`),
			}},
		},
		Messages: []anthropicschema.MessageParam{
			{Role: anthropicschema.MessageRoleUser, Content: anthropicschema.MessageContent{Text: "weather?"}},
			{Role: anthropicschema.MessageRoleAssistant, Content: anthropicschema.MessageContent{Array: []anthropicschema.ContentBlockParam{
				{ToolUse: &anthropicschema.ToolUseBlockParam{
					Type:  "tool_use",
					ID:    "toolu_1",
					Name:  "get_weather",
					Input: map[string]any{"city": "SF"},
				}},
			}}},
			{Role: anthropicschema.MessageRoleUser, Content: anthropicschema.MessageContent{Array: []anthropicschema.ContentBlockParam{
				{ToolResult: &anthropicschema.ToolResultBlockParam{
					Type:      "tool_result",
					ToolUseID: "toolu_1",
					Content:   &anthropicschema.ToolResultContent{Text: `{"temp":18}`},
				}},
			}}},
		},
	}
	rawBody, err := json.Marshal(req)
	require.NoError(t, err)

	_, body, err := translator.RequestBody(rawBody, req, false)
	require.NoError(t, err)

	var gcpReq gcp.GenerateContentRequest
	require.NoError(t, json.Unmarshal(body, &gcpReq))

	require.Len(t, gcpReq.Tools, 1)
	require.Len(t, gcpReq.Tools[0].FunctionDeclarations, 1)
	assert.Equal(t, "get_weather", gcpReq.Tools[0].FunctionDeclarations[0].Name)
	assert.NotNil(t, gcpReq.Tools[0].FunctionDeclarations[0].ParametersJsonSchema)

	require.Len(t, gcpReq.Contents, 3)
	assert.Equal(t, genai.RoleModel, gcpReq.Contents[1].Role)
	require.Len(t, gcpReq.Contents[1].Parts, 1)
	require.NotNil(t, gcpReq.Contents[1].Parts[0].FunctionCall)
	assert.Equal(t, "get_weather", gcpReq.Contents[1].Parts[0].FunctionCall.Name)
	assert.Equal(t, map[string]any{"city": "SF"}, gcpReq.Contents[1].Parts[0].FunctionCall.Args)

	assert.Equal(t, genai.RoleUser, gcpReq.Contents[2].Role)
	require.Len(t, gcpReq.Contents[2].Parts, 1)
	funcResp := gcpReq.Contents[2].Parts[0].FunctionResponse
	require.NotNil(t, funcResp)
	assert.Equal(t, "get_weather", funcResp.Name)
	assert.Equal(t, map[string]any{"output": `{"temp":18}`}, funcResp.Response)
}

func TestAnthropicToGCPVertexAITranslator_RequestBody_ParallelSameNameToolUse(t *testing.T) {
	translator := NewAnthropicToGCPVertexAITranslator("")

	req := &anthropicschema.MessagesRequest{
		Model:     "gemini-2.5-flash",
		MaxTokens: 100,
		Messages: []anthropicschema.MessageParam{
			{Role: anthropicschema.MessageRoleAssistant, Content: anthropicschema.MessageContent{Array: []anthropicschema.ContentBlockParam{
				{ToolUse: &anthropicschema.ToolUseBlockParam{Type: "tool_use", ID: "t1", Name: "search", Input: map[string]any{"q": "a"}}},
				{ToolUse: &anthropicschema.ToolUseBlockParam{Type: "tool_use", ID: "t2", Name: "search", Input: map[string]any{"q": "b"}}},
			}}},
			{Role: anthropicschema.MessageRoleUser, Content: anthropicschema.MessageContent{Array: []anthropicschema.ContentBlockParam{
				{ToolResult: &anthropicschema.ToolResultBlockParam{Type: "tool_result", ToolUseID: "t1", Content: &anthropicschema.ToolResultContent{Text: "result a"}}},
				{ToolResult: &anthropicschema.ToolResultBlockParam{Type: "tool_result", ToolUseID: "t2", Content: &anthropicschema.ToolResultContent{Text: "result b"}}},
			}}},
		},
	}
	rawBody, err := json.Marshal(req)
	require.NoError(t, err)

	_, body, err := translator.RequestBody(rawBody, req, false)
	require.NoError(t, err)

	var gcpReq gcp.GenerateContentRequest
	require.NoError(t, json.Unmarshal(body, &gcpReq))
	require.Len(t, gcpReq.Contents, 2)
	require.Len(t, gcpReq.Contents[0].Parts, 2)
	// Gemini signs only the first function call of a turn.
	assert.Equal(t, dummyThoughtSignature, gcpReq.Contents[0].Parts[0].ThoughtSignature)
	assert.Nil(t, gcpReq.Contents[0].Parts[1].ThoughtSignature)
	require.Len(t, gcpReq.Contents[1].Parts, 2)
	for _, part := range gcpReq.Contents[1].Parts {
		require.NotNil(t, part.FunctionResponse)
		assert.Equal(t, "search", part.FunctionResponse.Name)
	}
}

func TestAnthropicToGCPVertexAITranslator_RequestBody_CoalescesAdjacentAssistantMessages(t *testing.T) {
	t.Run("thinking and parallel tool uses form one model turn", func(t *testing.T) {
		translator := NewAnthropicToGCPVertexAITranslator("")
		req := &anthropicschema.MessagesRequest{
			Model:     "gemini-2.5-flash",
			MaxTokens: 100,
			Messages: []anthropicschema.MessageParam{
				{Role: anthropicschema.MessageRoleAssistant, Content: anthropicschema.MessageContent{Array: []anthropicschema.ContentBlockParam{
					{Thinking: &anthropicschema.ThinkingBlockParam{Type: "thinking", Thinking: "let me think", Signature: "sig-t1"}},
					{ToolUse: &anthropicschema.ToolUseBlockParam{Type: "tool_use", ID: "t1", Name: "search", Input: map[string]any{"q": "a"}}},
				}}},
				{Role: anthropicschema.MessageRoleAssistant, Content: anthropicschema.MessageContent{Array: []anthropicschema.ContentBlockParam{
					{ToolUse: &anthropicschema.ToolUseBlockParam{Type: "tool_use", ID: "t2", Name: "search", Input: map[string]any{"q": "b"}}},
				}}},
				{Role: anthropicschema.MessageRoleUser, Content: anthropicschema.MessageContent{Array: []anthropicschema.ContentBlockParam{
					{ToolResult: &anthropicschema.ToolResultBlockParam{Type: "tool_result", ToolUseID: "t1", Content: &anthropicschema.ToolResultContent{Text: "result a"}}},
					{ToolResult: &anthropicschema.ToolResultBlockParam{Type: "tool_result", ToolUseID: "t2", Content: &anthropicschema.ToolResultContent{Text: "result b"}}},
				}}},
			},
		}
		rawBody, err := json.Marshal(req)
		require.NoError(t, err)
		_, body, err := translator.RequestBody(rawBody, req, false)
		require.NoError(t, err)

		var gcpReq gcp.GenerateContentRequest
		require.NoError(t, json.Unmarshal(body, &gcpReq))
		require.Len(t, gcpReq.Contents, 2)
		modelTurn := gcpReq.Contents[0]
		require.Equal(t, genai.RoleModel, modelTurn.Role)
		require.Len(t, modelTurn.Parts, 3)
		// Anthropic thinking signatures are not valid Gemini thought signatures, so replay unsigned.
		assert.True(t, modelTurn.Parts[0].Thought)
		assert.Equal(t, "let me think", modelTurn.Parts[0].Text)
		assert.Empty(t, modelTurn.Parts[0].ThoughtSignature)
		// Gemini signs only the first function call of a turn.
		require.NotNil(t, modelTurn.Parts[1].FunctionCall)
		assert.Equal(t, dummyThoughtSignature, modelTurn.Parts[1].ThoughtSignature)
		require.NotNil(t, modelTurn.Parts[2].FunctionCall)
		assert.Nil(t, modelTurn.Parts[2].ThoughtSignature)

		responseTurn := gcpReq.Contents[1]
		require.Equal(t, genai.RoleUser, responseTurn.Role)
		require.Len(t, responseTurn.Parts, 2)
		for i, want := range []string{"result a", "result b"} {
			res := responseTurn.Parts[i].FunctionResponse
			require.NotNil(t, res)
			assert.Equal(t, "search", res.Name)
			assert.Equal(t, want, res.Response["output"])
		}
	})

	t.Run("adjacent assistant text joins the same turn", func(t *testing.T) {
		translator := NewAnthropicToGCPVertexAITranslator("")
		req := &anthropicschema.MessagesRequest{
			Model:     "gemini-2.5-flash",
			MaxTokens: 100,
			Messages: []anthropicschema.MessageParam{
				{Role: anthropicschema.MessageRoleAssistant, Content: anthropicschema.MessageContent{Text: "let me check"}},
				{Role: anthropicschema.MessageRoleAssistant, Content: anthropicschema.MessageContent{Array: []anthropicschema.ContentBlockParam{
					{ToolUse: &anthropicschema.ToolUseBlockParam{Type: "tool_use", ID: "t1", Name: "search", Input: map[string]any{"q": "a"}}},
				}}},
				{Role: anthropicschema.MessageRoleUser, Content: anthropicschema.MessageContent{Array: []anthropicschema.ContentBlockParam{
					{ToolResult: &anthropicschema.ToolResultBlockParam{Type: "tool_result", ToolUseID: "t1", Content: &anthropicschema.ToolResultContent{Text: "result a"}}},
				}}},
			},
		}
		rawBody, err := json.Marshal(req)
		require.NoError(t, err)
		_, body, err := translator.RequestBody(rawBody, req, false)
		require.NoError(t, err)

		var gcpReq gcp.GenerateContentRequest
		require.NoError(t, json.Unmarshal(body, &gcpReq))
		require.Len(t, gcpReq.Contents, 2)
		require.Equal(t, genai.RoleModel, gcpReq.Contents[0].Role)
		require.Len(t, gcpReq.Contents[0].Parts, 2)
		assert.Equal(t, "let me check", gcpReq.Contents[0].Parts[0].Text)
		require.NotNil(t, gcpReq.Contents[0].Parts[1].FunctionCall)
		assert.Equal(t, dummyThoughtSignature, gcpReq.Contents[0].Parts[1].ThoughtSignature)
		require.Len(t, gcpReq.Contents[1].Parts, 1)
		require.NotNil(t, gcpReq.Contents[1].Parts[0].FunctionResponse)
	})

	t.Run("no coalescing across a user turn", func(t *testing.T) {
		translator := NewAnthropicToGCPVertexAITranslator("")
		req := &anthropicschema.MessagesRequest{
			Model:     "gemini-2.5-flash",
			MaxTokens: 100,
			Messages: []anthropicschema.MessageParam{
				{Role: anthropicschema.MessageRoleAssistant, Content: anthropicschema.MessageContent{Array: []anthropicschema.ContentBlockParam{
					{ToolUse: &anthropicschema.ToolUseBlockParam{Type: "tool_use", ID: "t1", Name: "search", Input: map[string]any{"q": "a"}}},
				}}},
				{Role: anthropicschema.MessageRoleUser, Content: anthropicschema.MessageContent{Array: []anthropicschema.ContentBlockParam{
					{ToolResult: &anthropicschema.ToolResultBlockParam{Type: "tool_result", ToolUseID: "t1", Content: &anthropicschema.ToolResultContent{Text: "result a"}}},
				}}},
				{Role: anthropicschema.MessageRoleAssistant, Content: anthropicschema.MessageContent{Array: []anthropicschema.ContentBlockParam{
					{ToolUse: &anthropicschema.ToolUseBlockParam{Type: "tool_use", ID: "t2", Name: "search", Input: map[string]any{"q": "b"}}},
				}}},
				{Role: anthropicschema.MessageRoleUser, Content: anthropicschema.MessageContent{Array: []anthropicschema.ContentBlockParam{
					{ToolResult: &anthropicschema.ToolResultBlockParam{Type: "tool_result", ToolUseID: "t2", Content: &anthropicschema.ToolResultContent{Text: "result b"}}},
				}}},
			},
		}
		rawBody, err := json.Marshal(req)
		require.NoError(t, err)
		_, body, err := translator.RequestBody(rawBody, req, false)
		require.NoError(t, err)

		var gcpReq gcp.GenerateContentRequest
		require.NoError(t, json.Unmarshal(body, &gcpReq))
		require.Len(t, gcpReq.Contents, 4)
		for i, wantRole := range []string{genai.RoleModel, genai.RoleUser, genai.RoleModel, genai.RoleUser} {
			require.Equal(t, wantRole, gcpReq.Contents[i].Role)
			require.Len(t, gcpReq.Contents[i].Parts, 1)
		}
		// Each turn's only call is its first, so both carry a signature.
		assert.Equal(t, dummyThoughtSignature, gcpReq.Contents[0].Parts[0].ThoughtSignature)
		assert.Equal(t, dummyThoughtSignature, gcpReq.Contents[2].Parts[0].ThoughtSignature)
	})
}

func TestAnthropicToolsToGeminiTools_KeepsFullSchema(t *testing.T) {
	tools, err := anthropicToolsToGeminiTools([]anthropicschema.ToolUnion{
		{Tool: &anthropicschema.Tool{Name: "locate", InputSchema: json.RawMessage(
			`{"properties":{"where":{"$ref":"#/$defs/location"}},"$defs":{"location":{"type":"string"}},"additionalProperties":false}`)}},
	})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{
		"type":                 "object",
		"properties":           map[string]any{"where": map[string]any{"$ref": "#/$defs/location"}},
		"$defs":                map[string]any{"location": map[string]any{"type": "string"}},
		"additionalProperties": false,
	}, tools[0].FunctionDeclarations[0].ParametersJsonSchema)
}

func TestAnthropicToGCPVertexAITranslator_RequestBody_Image(t *testing.T) {
	translator := NewAnthropicToGCPVertexAITranslator("")

	req := &anthropicschema.MessagesRequest{
		Model:     "gemini-2.5-flash",
		MaxTokens: 100,
		Messages: []anthropicschema.MessageParam{
			{Role: anthropicschema.MessageRoleUser, Content: anthropicschema.MessageContent{Array: []anthropicschema.ContentBlockParam{
				{Image: &anthropicschema.ImageBlockParam{
					Type: "image",
					Source: anthropicschema.ImageSource{
						Base64: &anthropicschema.Base64ImageSource{Type: "base64", MediaType: "image/png", Data: "AAAA"},
					},
				}},
			}}},
		},
	}
	rawBody, err := json.Marshal(req)
	require.NoError(t, err)

	_, body, err := translator.RequestBody(rawBody, req, false)
	require.NoError(t, err)

	var gcpReq gcp.GenerateContentRequest
	require.NoError(t, json.Unmarshal(body, &gcpReq))
	require.Len(t, gcpReq.Contents, 1)
	require.Len(t, gcpReq.Contents[0].Parts, 1)
	inlineData := gcpReq.Contents[0].Parts[0].InlineData
	require.NotNil(t, inlineData)
	assert.Equal(t, "image/png", inlineData.MIMEType)
	// "AAAA" base64-decodes to three zero bytes.
	assert.Equal(t, []byte{0, 0, 0}, inlineData.Data)
}

func TestAnthropicToGCPVertexAITranslator_ResponseBody_NullAndStreamingNull(t *testing.T) {
	t.Run("non-streaming", func(t *testing.T) {
		translator := &anthropicToGCPVertexAITranslator{requestModel: "gemini-2.5-flash"}
		_, body, _, _, err := translator.ResponseBody(nil, strings.NewReader("null"), false, nil)
		require.NoError(t, err)
		var response anthropicschema.MessagesResponse
		require.NoError(t, json.Unmarshal(body, &response))
		require.Equal(t, "gemini-2.5-flash", response.Model)
		require.Empty(t, response.Content)
	})

	t.Run("streaming", func(t *testing.T) {
		translator := &anthropicToGCPVertexAITranslator{requestModel: "gemini-2.5-flash", stream: true}
		_, body, _, _, err := translator.ResponseBody(nil, strings.NewReader("data: null\n\n"), false, nil)
		require.NoError(t, err)
		require.Empty(t, body)
	})
}

func TestAnthropicToGCPVertexAITranslator_ResponseBody_NonStreamingText(t *testing.T) {
	translator := NewAnthropicToGCPVertexAITranslator("")
	req := &anthropicschema.MessagesRequest{
		Model:     "gemini-2.5-flash",
		MaxTokens: 100,
		Messages: []anthropicschema.MessageParam{
			{Role: anthropicschema.MessageRoleUser, Content: anthropicschema.MessageContent{Text: "hi"}},
		},
	}
	rawBody, _ := json.Marshal(req)
	_, _, _ = translator.RequestBody(rawBody, req, false)

	gcpResp := genai.GenerateContentResponse{
		ResponseID: "resp-123",
		Candidates: []*genai.Candidate{
			{
				Content:      &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "hello"}}},
				FinishReason: genai.FinishReasonStop,
			},
		},
		UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
			PromptTokenCount:     3,
			CandidatesTokenCount: 2,
			TotalTokenCount:      5,
		},
	}
	respBody, err := json.Marshal(gcpResp)
	require.NoError(t, err)

	headers, body, tokenUsage, responseModel, err := translator.ResponseBody(nil, bytes.NewReader(respBody), false, nil)
	require.NoError(t, err)
	assert.Equal(t, "gemini-2.5-flash", responseModel)
	require.NotNil(t, headers)
	require.NotNil(t, body)

	inputTokens, ok := tokenUsage.InputTokens()
	require.True(t, ok)
	assert.Equal(t, uint32(3), inputTokens)
	outputTokens, ok := tokenUsage.OutputTokens()
	require.True(t, ok)
	assert.Equal(t, uint32(2), outputTokens)

	var anthropicResp anthropicschema.MessagesResponse
	require.NoError(t, json.Unmarshal(body, &anthropicResp))
	assert.Equal(t, "resp-123", anthropicResp.ID)
	assert.Equal(t, "gemini-2.5-flash", anthropicResp.Model)
	assert.Equal(t, anthropicschema.ConstantMessagesResponseRoleAssistant("assistant"), anthropicResp.Role)
	require.NotNil(t, anthropicResp.StopReason)
	assert.Equal(t, anthropicschema.StopReasonEndTurn, *anthropicResp.StopReason)
	require.Len(t, anthropicResp.Content, 1)
	require.NotNil(t, anthropicResp.Content[0].Text)
	assert.Equal(t, "hello", anthropicResp.Content[0].Text.Text)
	require.NotNil(t, anthropicResp.Usage)
	assert.Equal(t, float64(3), anthropicResp.Usage.InputTokens)
	assert.Equal(t, float64(2), anthropicResp.Usage.OutputTokens)
}

func TestAnthropicToGCPVertexAITranslator_ResponseBody_ToolUse(t *testing.T) {
	translator := NewAnthropicToGCPVertexAITranslator("")
	req := &anthropicschema.MessagesRequest{
		Model:     "gemini-2.5-flash",
		MaxTokens: 100,
		Messages: []anthropicschema.MessageParam{
			{Role: anthropicschema.MessageRoleUser, Content: anthropicschema.MessageContent{Text: "weather?"}},
		},
	}
	rawBody, _ := json.Marshal(req)
	_, _, _ = translator.RequestBody(rawBody, req, false)

	gcpResp := genai.GenerateContentResponse{
		Candidates: []*genai.Candidate{
			{
				Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
					{FunctionCall: &genai.FunctionCall{Name: "get_weather", Args: map[string]any{"city": "SF"}}},
				}},
				FinishReason: genai.FinishReasonStop,
			},
		},
	}
	respBody, err := json.Marshal(gcpResp)
	require.NoError(t, err)

	_, body, _, _, err := translator.ResponseBody(nil, bytes.NewReader(respBody), false, nil)
	require.NoError(t, err)

	var anthropicResp anthropicschema.MessagesResponse
	require.NoError(t, json.Unmarshal(body, &anthropicResp))
	require.NotNil(t, anthropicResp.StopReason)
	assert.Equal(t, anthropicschema.StopReasonToolUse, *anthropicResp.StopReason)
	require.Len(t, anthropicResp.Content, 1)
	toolUse := anthropicResp.Content[0].Tool
	require.NotNil(t, toolUse)
	assert.Equal(t, "get_weather", toolUse.Name)
	assert.Equal(t, map[string]any{"city": "SF"}, toolUse.Input)
	assert.True(t, strings.HasPrefix(toolUse.ID, "toolu_"), "tool_use id must be synthesized: %s", toolUse.ID)
}

func TestAnthropicToGCPVertexAITranslator_ResponseBody_MaxTokens(t *testing.T) {
	translator := NewAnthropicToGCPVertexAITranslator("")
	req := &anthropicschema.MessagesRequest{
		Model:     "gemini-2.5-flash",
		MaxTokens: 5,
		Messages: []anthropicschema.MessageParam{
			{Role: anthropicschema.MessageRoleUser, Content: anthropicschema.MessageContent{Text: "hi"}},
		},
	}
	rawBody, _ := json.Marshal(req)
	_, _, _ = translator.RequestBody(rawBody, req, false)

	gcpResp := genai.GenerateContentResponse{
		Candidates: []*genai.Candidate{
			{
				Content:      &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "trunc"}}},
				FinishReason: genai.FinishReasonMaxTokens,
			},
		},
	}
	respBody, err := json.Marshal(gcpResp)
	require.NoError(t, err)

	_, body, _, _, err := translator.ResponseBody(nil, bytes.NewReader(respBody), false, nil)
	require.NoError(t, err)

	var anthropicResp anthropicschema.MessagesResponse
	require.NoError(t, json.Unmarshal(body, &anthropicResp))
	require.NotNil(t, anthropicResp.StopReason)
	assert.Equal(t, anthropicschema.StopReasonMaxTokens, *anthropicResp.StopReason)
}

func TestAnthropicToGCPVertexAITranslator_ResponseBody_Thinking(t *testing.T) {
	translator := NewAnthropicToGCPVertexAITranslator("")
	req := &anthropicschema.MessagesRequest{
		Model:     "gemini-2.5-flash",
		MaxTokens: 100,
		Messages: []anthropicschema.MessageParam{
			{Role: anthropicschema.MessageRoleUser, Content: anthropicschema.MessageContent{Text: "think"}},
		},
	}
	rawBody, _ := json.Marshal(req)
	_, _, _ = translator.RequestBody(rawBody, req, false)

	gcpResp := genai.GenerateContentResponse{
		Candidates: []*genai.Candidate{
			{
				Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
					{Text: "let me think", Thought: true},
					{Text: "answer"},
				}},
				FinishReason: genai.FinishReasonStop,
			},
		},
	}
	respBody, err := json.Marshal(gcpResp)
	require.NoError(t, err)

	_, body, _, _, err := translator.ResponseBody(nil, bytes.NewReader(respBody), false, nil)
	require.NoError(t, err)

	var anthropicResp anthropicschema.MessagesResponse
	require.NoError(t, json.Unmarshal(body, &anthropicResp))
	require.Len(t, anthropicResp.Content, 2)
	thinking := anthropicResp.Content[0].Thinking
	require.NotNil(t, thinking)
	assert.Equal(t, "let me think", thinking.Thinking)
	assert.Empty(t, thinking.Signature)
	require.NotNil(t, anthropicResp.Content[1].Text)
	assert.Equal(t, "answer", anthropicResp.Content[1].Text.Text)
}

func TestAnthropicToGCPVertexAITranslator_ResponseBody_ThinkingDisplayOmitted(t *testing.T) {
	for _, tc := range []struct {
		name     string
		thinking *anthropicschema.Thinking
	}{
		{"enabled", &anthropicschema.Thinking{Enabled: &anthropicschema.ThinkingEnabled{Type: "enabled", BudgetTokens: 2048, Display: "omitted"}}},
		{"adaptive", &anthropicschema.Thinking{Adaptive: &anthropicschema.ThinkingAdaptive{Type: "adaptive", Display: "omitted"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			translator := NewAnthropicToGCPVertexAITranslator("")
			req := &anthropicschema.MessagesRequest{
				Model: "gemini-2.5-flash", MaxTokens: 100, Thinking: tc.thinking,
				Messages: []anthropicschema.MessageParam{{Role: anthropicschema.MessageRoleUser, Content: anthropicschema.MessageContent{Text: "think"}}},
			}
			rawBody, err := json.Marshal(req)
			require.NoError(t, err)
			_, _, err = translator.RequestBody(rawBody, req, false)
			require.NoError(t, err)

			gcpResp := genai.GenerateContentResponse{Candidates: []*genai.Candidate{{
				Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
					{Text: "private thought", Thought: true},
					{Text: "answer"},
				}},
				FinishReason: genai.FinishReasonStop,
			}}}
			respBody, err := json.Marshal(gcpResp)
			require.NoError(t, err)
			_, body, _, _, err := translator.ResponseBody(nil, bytes.NewReader(respBody), false, nil)
			require.NoError(t, err)

			var anthropicResp anthropicschema.MessagesResponse
			require.NoError(t, json.Unmarshal(body, &anthropicResp))
			require.Len(t, anthropicResp.Content, 1)
			require.NotNil(t, anthropicResp.Content[0].Text)
			assert.Equal(t, "answer", anthropicResp.Content[0].Text.Text)
			assert.NotContains(t, string(body), "private thought")
		})
	}
}

func TestAnthropicToGCPVertexAITranslator_ResponseBody_StreamingThinkingDisplayOmitted(t *testing.T) {
	translator := NewAnthropicToGCPVertexAITranslator("")
	req := &anthropicschema.MessagesRequest{
		Model: "gemini-2.5-flash", MaxTokens: 100, Stream: true,
		Thinking: &anthropicschema.Thinking{Enabled: &anthropicschema.ThinkingEnabled{Type: "enabled", BudgetTokens: 2048, Display: "omitted"}},
		Messages: []anthropicschema.MessageParam{{Role: anthropicschema.MessageRoleUser, Content: anthropicschema.MessageContent{Text: "think"}}},
	}
	rawBody, err := json.Marshal(req)
	require.NoError(t, err)
	_, _, err = translator.RequestBody(rawBody, req, false)
	require.NoError(t, err)

	sseBody := `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"private thought","thought":true},{"text":"answer"}]},"finishReason":"STOP"}]}

`
	_, body, _, _, err := translator.ResponseBody(nil, strings.NewReader(sseBody), true, nil)
	require.NoError(t, err)
	assert.NotContains(t, string(body), "private thought")
	assert.NotContains(t, string(body), "thinking_delta")
	assert.Equal(t, "answer", anthropicSSETextDeltas(t, body))
}

func TestAnthropicToGCPVertexAITranslator_ResponseBody_Streaming(t *testing.T) {
	translator := NewAnthropicToGCPVertexAITranslator("")
	req := &anthropicschema.MessagesRequest{
		Model:     "gemini-2.5-flash",
		MaxTokens: 100,
		Stream:    true,
		Messages: []anthropicschema.MessageParam{
			{Role: anthropicschema.MessageRoleUser, Content: anthropicschema.MessageContent{Text: "hi"}},
		},
	}
	rawBody, _ := json.Marshal(req)
	_, _, _ = translator.RequestBody(rawBody, req, false)

	sseBody := `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Hel"}]}}],"responseId":"stream-123"}

data: {"candidates":[{"content":{"role":"model","parts":[{"text":"lo"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2,"totalTokenCount":7}}

`
	span := &mockMessageSpan{}
	_, body, tokenUsage, responseModel, err := translator.ResponseBody(nil, strings.NewReader(sseBody), true, span)
	require.NoError(t, err)
	assert.Equal(t, "gemini-2.5-flash", responseModel)

	inputTokens, ok := tokenUsage.InputTokens()
	require.True(t, ok)
	assert.Equal(t, uint32(5), inputTokens)
	outputTokens, ok := tokenUsage.OutputTokens()
	require.True(t, ok)
	assert.Equal(t, uint32(2), outputTokens)

	names := anthropicSSEEventNames(t, body)
	assert.Equal(t, []string{
		"message_start",
		"content_block_start",
		"content_block_delta",
		"content_block_delta",
		"content_block_stop",
		"message_delta",
		"message_stop",
	}, names)
	require.Len(t, span.recordedChunks, len(names))
	var tracedEventNames []string
	for _, chunk := range span.recordedChunks {
		tracedEventNames = append(tracedEventNames, string(chunk.Type))
	}
	assert.Equal(t, names, tracedEventNames)

	assert.Equal(t, "message_stop", names[len(names)-1])

	assert.Equal(t, "Hello", anthropicSSETextDeltas(t, body))

	bodyStr := string(body)
	assert.Contains(t, bodyStr, `"stop_reason":"end_turn"`)
	assert.Contains(t, bodyStr, `"output_tokens":2`)
	assert.Contains(t, bodyStr, `"input_tokens":5`)
	assert.Contains(t, bodyStr, `"id":"stream-123"`)
}

func TestAnthropicToGCPVertexAITranslator_ResponseBody_StreamingError(t *testing.T) {
	const text = `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"partial answer"}]}}]}`
	const unavailable = `data: {"error":{"code":503,"message":"Unavailable","status":"UNAVAILABLE"}}`
	const late = `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"must not leak"}]}}]}`

	for _, tt := range []struct {
		name      string
		delimiter string
		split     int
	}{
		{name: "same HTTP chunk", delimiter: "\n\n"},
		{name: "split data prefix", delimiter: "\n\n", split: 2},
		{name: "split error payload", delimiter: "\n\n", split: strings.Index(unavailable, "Unavailable") + 3},
		{name: "split CRLF delimiter", delimiter: "\r\n\r\n", split: len(unavailable) + 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			translator := &anthropicToGCPVertexAITranslator{stream: true, requestModel: "gemini-2.5-flash"}
			span := &mockMessageSpan{}
			frame := unavailable + tt.delimiter
			var prefix []byte
			input := text + tt.delimiter + frame + late + tt.delimiter
			if tt.split != 0 {
				var err error
				_, prefix, _, _, err = translator.ResponseBody(nil, strings.NewReader(text+tt.delimiter+frame[:tt.split]), false, span)
				require.NoError(t, err)
				require.Equal(t, "partial answer", anthropicSSETextDeltas(t, prefix))
				input = frame[tt.split:] + late + tt.delimiter
			}

			_, body, _, _, err := translator.ResponseBody(nil, strings.NewReader(input), true, span)
			var streamErr *StreamResponseError
			require.ErrorAs(t, err, &streamErr)
			require.ErrorContains(t, streamErr, "Unavailable")
			combined := slices.Concat(prefix, body)
			require.Equal(t, []string{"message_start", "content_block_start", "content_block_delta", "error"}, anthropicSSEEventNames(t, combined))
			require.Equal(t, "partial answer", anthropicSSETextDeltas(t, combined))
			require.Contains(t, string(body), `"type":"service_unavailable_error"`)
			require.Contains(t, string(body), `"message":"Unavailable"`)
			folded := anthropicschema.MessagesResponseFromStream(span.recordedChunks)
			require.Len(t, folded.Content, 1)
			require.NotNil(t, folded.Content[0].Text)
			require.Equal(t, "partial answer", folded.Content[0].Text.Text)
			require.Nil(t, folded.StopReason)
		})
	}

	t.Run("undecodable final frame ends with an error", func(t *testing.T) {
		translator := &anthropicToGCPVertexAITranslator{stream: true, requestModel: "gemini-2.5-flash"}
		span := &mockMessageSpan{}
		input := text + "\n\n" + `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"trunc`
		_, body, _, _, err := translator.ResponseBody(nil, strings.NewReader(input), true, span)
		var streamErr *StreamResponseError
		require.ErrorAs(t, err, &streamErr)
		require.Equal(t, []string{"message_start", "content_block_start", "content_block_delta", "error"}, anthropicSSEEventNames(t, body))
		require.Equal(t, "partial answer", anthropicSSETextDeltas(t, body))
		require.Nil(t, anthropicschema.MessagesResponseFromStream(span.recordedChunks).StopReason)
	})

	t.Run("SSE comments are skipped", func(t *testing.T) {
		translator := &anthropicToGCPVertexAITranslator{stream: true, requestModel: "gemini-2.5-flash"}
		_, body, _, _, err := translator.ResponseBody(nil, strings.NewReader(": keepalive\n\n"+text+"\n\n"), false, nil)
		require.NoError(t, err)
		require.Equal(t, "partial answer", anthropicSSETextDeltas(t, body))
	})

	t.Run("stream ending without a finish reason is an error", func(t *testing.T) {
		translator := &anthropicToGCPVertexAITranslator{stream: true, requestModel: "gemini-2.5-flash"}
		_, body, _, _, err := translator.ResponseBody(nil, strings.NewReader(text+"\n\n"), true, nil)
		var streamErr *StreamResponseError
		require.ErrorAs(t, err, &streamErr)
		require.Equal(t, "partial answer", anthropicSSETextDeltas(t, body))
		events := anthropicSSEEventNames(t, body)
		require.Equal(t, "error", events[len(events)-1])
		require.NotContains(t, events, "message_stop")
	})

	t.Run("error before any content does not start a message", func(t *testing.T) {
		translator := &anthropicToGCPVertexAITranslator{stream: true, requestModel: "gemini-2.5-flash"}
		input := "data: {\"error\":{\"code\":400,\"message\":\"Invalid request\"}}\n\n"
		_, body, _, _, err := translator.ResponseBody(nil, strings.NewReader(input), false, nil)
		var streamErr *StreamResponseError
		require.ErrorAs(t, err, &streamErr)
		require.Equal(t, []string{"error"}, anthropicSSEEventNames(t, body))
		require.Contains(t, string(body), `"type":"invalid_request_error"`)
	})
}

func TestAnthropicToGCPVertexAITranslator_ResponseBody_StreamingToolUse(t *testing.T) {
	translator := NewAnthropicToGCPVertexAITranslator("")
	req := &anthropicschema.MessagesRequest{
		Model:     "gemini-2.5-flash",
		MaxTokens: 100,
		Stream:    true,
		Messages: []anthropicschema.MessageParam{
			{Role: anthropicschema.MessageRoleUser, Content: anthropicschema.MessageContent{Text: "weather?"}},
		},
	}
	rawBody, _ := json.Marshal(req)
	_, _, _ = translator.RequestBody(rawBody, req, false)

	sseBody := `data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"get_weather","args":{"city":"SF"}}}]},"finishReason":"STOP"}]}

`
	_, body, _, _, err := translator.ResponseBody(nil, strings.NewReader(sseBody), true, nil)
	require.NoError(t, err)

	names := anthropicSSEEventNames(t, body)
	assert.Equal(t, []string{
		"message_start",
		"content_block_start",
		"content_block_delta",
		"content_block_stop",
		"message_delta",
		"message_stop",
	}, names)

	bodyStr := string(body)
	assert.Contains(t, bodyStr, `"type":"tool_use"`)
	assert.Contains(t, bodyStr, `"name":"get_weather"`)
	assert.Contains(t, bodyStr, `"input_json_delta"`)
	assert.Contains(t, bodyStr, `\"city\":\"SF\"`)
	assert.Contains(t, bodyStr, `"stop_reason":"tool_use"`)
}

func TestAnthropicToGCPVertexAITranslator_ResponseBody_StreamingBuffersIncompleteChunks(t *testing.T) {
	translator := NewAnthropicToGCPVertexAITranslator("")
	req := &anthropicschema.MessagesRequest{
		Model:     "gemini-2.5-flash",
		MaxTokens: 100,
		Stream:    true,
		Messages: []anthropicschema.MessageParam{
			{Role: anthropicschema.MessageRoleUser, Content: anthropicschema.MessageContent{Text: "hi"}},
		},
	}
	rawBody, _ := json.Marshal(req)
	_, _, _ = translator.RequestBody(rawBody, req, false)

	full := `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Hello"}]},"finishReason":"STOP"}]}

`
	// Feed the chunk split across two calls; the first half alone is unparsable.
	_, body1, _, _, err := translator.ResponseBody(nil, strings.NewReader(full[:30]), false, nil)
	require.NoError(t, err)
	require.NotNil(t, body1)

	_, body2, _, _, err := translator.ResponseBody(nil, strings.NewReader(full[30:]), true, nil)
	require.NoError(t, err)

	names := anthropicSSEEventNames(t, append(body1, body2...))
	assert.Equal(t, []string{
		"message_start",
		"content_block_start",
		"content_block_delta",
		"content_block_stop",
		"message_delta",
		"message_stop",
	}, names)
	assert.Equal(t, "Hello", anthropicSSETextDeltas(t, append(body1, body2...)))
}

func TestAnthropicToGCPVertexAITranslator_ResponseBody_StreamingKeepsSpaceAtSplit(t *testing.T) {
	full := `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Hello world"}]},"finishReason":"STOP"}]}

`
	split := strings.Index(full, "Hello ") + len("Hello ")
	translator := NewAnthropicToGCPVertexAITranslator("")
	req := &anthropicschema.MessagesRequest{
		Model:     "gemini-2.5-flash",
		MaxTokens: 100,
		Stream:    true,
		Messages:  []anthropicschema.MessageParam{{Role: anthropicschema.MessageRoleUser, Content: anthropicschema.MessageContent{Text: "hi"}}},
	}
	rawBody, _ := json.Marshal(req)
	_, _, _ = translator.RequestBody(rawBody, req, false)

	_, body1, _, _, err := translator.ResponseBody(nil, strings.NewReader(full[:split]), false, nil)
	require.NoError(t, err)
	_, body2, _, _, err := translator.ResponseBody(nil, strings.NewReader(full[split:]), true, nil)
	require.NoError(t, err)
	assert.Equal(t, "Hello world", anthropicSSETextDeltas(t, append(body1, body2...)))
}

func TestAnthropicToGCPVertexAITranslator_ResponseBody_CachedTokensSplit(t *testing.T) {
	const usageJSON = `"usageMetadata":{"promptTokenCount":15,"cachedContentTokenCount":10,"candidatesTokenCount":2,"totalTokenCount":17}`
	newTranslator := func(stream bool) AnthropicMessagesTranslator {
		translator := NewAnthropicToGCPVertexAITranslator("")
		req := &anthropicschema.MessagesRequest{
			Model:     "gemini-2.5-flash",
			MaxTokens: 100,
			Stream:    stream,
			Messages:  []anthropicschema.MessageParam{{Role: anthropicschema.MessageRoleUser, Content: anthropicschema.MessageContent{Text: "hi"}}},
		}
		rawBody, _ := json.Marshal(req)
		_, _, _ = translator.RequestBody(rawBody, req, false)
		return translator
	}

	t.Run("non-streaming", func(t *testing.T) {
		resp := `{"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]},"finishReason":"STOP"}],` + usageJSON + `}`
		_, body, _, _, err := newTranslator(false).ResponseBody(nil, strings.NewReader(resp), true, nil)
		require.NoError(t, err)
		var anthropicResp anthropicschema.MessagesResponse
		require.NoError(t, json.Unmarshal(body, &anthropicResp))
		require.NotNil(t, anthropicResp.Usage)
		assert.Equal(t, float64(5), anthropicResp.Usage.InputTokens)
		assert.Equal(t, float64(10), anthropicResp.Usage.CacheReadInputTokens)
	})

	t.Run("streaming", func(t *testing.T) {
		sse := `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]},"finishReason":"STOP"}],` + usageJSON + "}\n\n"
		span := &mockMessageSpan{}
		_, body, _, _, err := newTranslator(true).ResponseBody(nil, strings.NewReader(sse), true, span)
		require.NoError(t, err)
		var usage map[string]any
		for _, line := range strings.Split(string(body), "\n") {
			data, ok := strings.CutPrefix(line, "data: ")
			if !ok {
				continue
			}
			var event struct {
				Type  string         `json:"type"`
				Usage map[string]any `json:"usage"`
			}
			require.NoError(t, json.Unmarshal([]byte(data), &event))
			if event.Type == "message_delta" {
				usage = event.Usage
			}
		}
		require.NotNil(t, usage)
		assert.Equal(t, float64(5), usage["input_tokens"])
		assert.Equal(t, float64(10), usage["cache_read_input_tokens"])
		folded := anthropicschema.MessagesResponseFromStream(span.recordedChunks)
		require.Equal(t, &anthropicschema.Usage{InputTokens: 5, CacheReadInputTokens: 10, OutputTokens: 2}, folded.Usage)
	})
}

func TestAnthropicToGCPVertexAITranslator_ResponseHeaders(t *testing.T) {
	t.Run("non-streaming does not modify headers", func(t *testing.T) {
		translator := NewAnthropicToGCPVertexAITranslator("")
		headers, err := translator.ResponseHeaders(map[string]string{"content-type": "application/json"})
		require.NoError(t, err)
		assert.Nil(t, headers)
	})

	t.Run("streaming sets text/event-stream", func(t *testing.T) {
		translator := NewAnthropicToGCPVertexAITranslator("")
		req := &anthropicschema.MessagesRequest{
			Model:     "gemini-2.5-flash",
			MaxTokens: 100,
			Stream:    true,
			Messages: []anthropicschema.MessageParam{
				{Role: anthropicschema.MessageRoleUser, Content: anthropicschema.MessageContent{Text: "hi"}},
			},
		}
		rawBody, _ := json.Marshal(req)
		_, _, _ = translator.RequestBody(rawBody, req, false)

		headers, err := translator.ResponseHeaders(map[string]string{"content-type": "application/json"})
		require.NoError(t, err)
		require.Len(t, headers, 1)
		assert.Equal(t, contentTypeHeaderName, headers[0].Key())
		assert.Equal(t, eventStreamContentType, headers[0].Value())
	})
}

func TestAnthropicToGCPVertexAITranslator_ResponseError(t *testing.T) {
	t.Run("GCP JSON error body", func(t *testing.T) {
		translator := NewAnthropicToGCPVertexAITranslator("")
		errorBody := `{"error":{"code":404,"message":"Model not found","status":"NOT_FOUND"}}`
		headers, body, err := translator.ResponseError(
			map[string]string{
				statusHeaderName:      "404",
				contentTypeHeaderName: "application/json",
			},
			strings.NewReader(errorBody),
		)
		require.NoError(t, err)
		require.NotNil(t, headers)

		var errResp anthropicschema.ErrorResponse
		require.NoError(t, json.Unmarshal(body, &errResp))
		assert.Equal(t, "error", errResp.Type)
		assert.Equal(t, "not_found_error", errResp.Error.Type)
		assert.Equal(t, "Model not found", errResp.Error.Message)
	})

	t.Run("non-JSON error body", func(t *testing.T) {
		translator := NewAnthropicToGCPVertexAITranslator("")
		_, body, err := translator.ResponseError(
			map[string]string{
				statusHeaderName:      "503",
				contentTypeHeaderName: "text/plain",
			},
			strings.NewReader("Service Unavailable"),
		)
		require.NoError(t, err)

		var errResp anthropicschema.ErrorResponse
		require.NoError(t, json.Unmarshal(body, &errResp))
		assert.Equal(t, "error", errResp.Type)
		assert.Equal(t, "service_unavailable_error", errResp.Error.Type)
		assert.Equal(t, "Service Unavailable", errResp.Error.Message)
	})
}

func TestAnthropicToGCPVertexAITranslator_RequestBody_GenerationConfig(t *testing.T) {
	translator := NewAnthropicToGCPVertexAITranslator("")

	req := &anthropicschema.MessagesRequest{
		Model:         "gemini-2.5-flash",
		MaxTokens:     256,
		Temperature:   ptr.To(0.5),
		TopP:          ptr.To(0.9),
		TopK:          ptr.To(40),
		StopSequences: []string{"STOP"},
		Thinking: &anthropicschema.Thinking{
			Enabled: &anthropicschema.ThinkingEnabled{Type: "enabled", BudgetTokens: 1024},
		},
		Messages: []anthropicschema.MessageParam{
			{Role: anthropicschema.MessageRoleUser, Content: anthropicschema.MessageContent{Text: "hi"}},
		},
	}
	rawBody, err := json.Marshal(req)
	require.NoError(t, err)

	_, body, err := translator.RequestBody(rawBody, req, false)
	require.NoError(t, err)

	var gcpReq gcp.GenerateContentRequest
	require.NoError(t, json.Unmarshal(body, &gcpReq))
	gc := gcpReq.GenerationConfig
	require.NotNil(t, gc)
	assert.Equal(t, int32(256), gc.MaxOutputTokens)
	require.NotNil(t, gc.Temperature)
	assert.InDelta(t, 0.5, float64(*gc.Temperature), 1e-6)
	require.NotNil(t, gc.TopP)
	assert.InDelta(t, 0.9, float64(*gc.TopP), 1e-6)
	require.NotNil(t, gc.TopK)
	assert.InDelta(t, 40, float64(*gc.TopK), 1e-6)
	assert.Equal(t, []string{"STOP"}, gc.StopSequences)
	require.NotNil(t, gc.ThinkingConfig)
	assert.True(t, gc.ThinkingConfig.IncludeThoughts)
	require.NotNil(t, gc.ThinkingConfig.ThinkingBudget)
	assert.Equal(t, int32(1024), *gc.ThinkingConfig.ThinkingBudget)
}

func anthropicSSEEventNames(t *testing.T, body []byte) []string {
	t.Helper()
	var names []string
	for _, line := range strings.Split(string(body), "\n") {
		if after, ok := strings.CutPrefix(line, "event: "); ok {
			names = append(names, after)
		}
	}
	return names
}

func anthropicSSETextDeltas(t *testing.T, body []byte) string {
	t.Helper()
	var sb strings.Builder
	for _, line := range strings.Split(string(body), "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		var event map[string]any
		require.NoError(t, json.Unmarshal([]byte(data), &event))
		if event["type"] != "content_block_delta" {
			continue
		}
		delta, ok := event["delta"].(map[string]any)
		if !ok || delta["type"] != "text_delta" {
			continue
		}
		if text, ok := delta["text"].(string); ok {
			sb.WriteString(text)
		}
	}
	return sb.String()
}

func TestGeminiFinishReasonToAnthropicStopReason(t *testing.T) {
	tests := []struct {
		name       string
		reason     genai.FinishReason
		sawToolUse bool
		want       anthropicschema.StopReason
	}{
		{"max_tokens truncating a tool call -> max_tokens", genai.FinishReasonMaxTokens, true, anthropicschema.StopReasonMaxTokens},
		{"max_tokens without tool -> max_tokens", genai.FinishReasonMaxTokens, false, anthropicschema.StopReasonMaxTokens},
		{"safety without tool -> refusal", genai.FinishReasonSafety, false, anthropicschema.StopReasonRefusal},
		{"prohibited content without tool -> refusal", genai.FinishReasonProhibitedContent, false, anthropicschema.StopReasonRefusal},
		{"safety with tool -> refusal, tool use not advertised as runnable", genai.FinishReasonSafety, true, anthropicschema.StopReasonRefusal},
		{"prohibited content with tool -> refusal, tool use not advertised as runnable", genai.FinishReasonProhibitedContent, true, anthropicschema.StopReasonRefusal},
		{"stop with tool -> tool_use", genai.FinishReasonStop, true, anthropicschema.StopReasonToolUse},
		{"stop without tool -> end_turn", genai.FinishReasonStop, false, anthropicschema.StopReasonEndTurn},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, geminiFinishReasonToAnthropicStopReason(tt.reason, tt.sawToolUse))
		})
	}
}

func TestAnthropicReqToGeminiGenerationConfig_ThinkingModes(t *testing.T) {
	const thinkingModel = "gemini-2.5-flash" // supports thinking
	t.Run("enabled -> include thoughts + budget", func(t *testing.T) {
		gc := anthropicReqToGeminiGenerationConfig(&anthropicschema.MessagesRequest{
			MaxTokens: 100,
			Thinking:  &anthropicschema.Thinking{Enabled: &anthropicschema.ThinkingEnabled{Type: "enabled", BudgetTokens: 2048}},
		}, thinkingModel)
		require.NotNil(t, gc.ThinkingConfig)
		assert.True(t, gc.ThinkingConfig.IncludeThoughts)
		require.NotNil(t, gc.ThinkingConfig.ThinkingBudget)
		assert.Equal(t, int32(2048), *gc.ThinkingConfig.ThinkingBudget)
	})
	t.Run("disabled -> thinking off (budget 0)", func(t *testing.T) {
		gc := anthropicReqToGeminiGenerationConfig(&anthropicschema.MessagesRequest{
			MaxTokens: 100,
			Thinking:  &anthropicschema.Thinking{Disabled: &anthropicschema.ThinkingDisabled{Type: "disabled"}},
		}, thinkingModel)
		require.NotNil(t, gc.ThinkingConfig)
		assert.False(t, gc.ThinkingConfig.IncludeThoughts)
		require.NotNil(t, gc.ThinkingConfig.ThinkingBudget)
		assert.Equal(t, int32(0), *gc.ThinkingConfig.ThinkingBudget)
	})
	t.Run("disabled on Flash-Lite -> budget 0", func(t *testing.T) {
		gc := anthropicReqToGeminiGenerationConfig(&anthropicschema.MessagesRequest{
			MaxTokens: 100,
			Thinking:  &anthropicschema.Thinking{Disabled: &anthropicschema.ThinkingDisabled{Type: "disabled"}},
		}, "gemini-2.5-flash-lite")
		require.NotNil(t, gc.ThinkingConfig)
		require.NotNil(t, gc.ThinkingConfig.ThinkingBudget)
		assert.Equal(t, int32(0), *gc.ThinkingConfig.ThinkingBudget)
	})
	t.Run("disabled stays unset when model requires thinking", func(t *testing.T) {
		req := &anthropicschema.MessagesRequest{
			MaxTokens: 100,
			Thinking:  &anthropicschema.Thinking{Disabled: &anthropicschema.ThinkingDisabled{Type: "disabled"}},
		}
		for _, model := range []string{"gemini-2.5-pro", "gemini-3-flash"} {
			assert.Nil(t, anthropicReqToGeminiGenerationConfig(req, model).ThinkingConfig, "%s requires thinking", model)
		}
	})
	t.Run("adaptive -> dynamic budget (-1)", func(t *testing.T) {
		gc := anthropicReqToGeminiGenerationConfig(&anthropicschema.MessagesRequest{
			MaxTokens: 100,
			Thinking:  &anthropicschema.Thinking{Adaptive: &anthropicschema.ThinkingAdaptive{Type: "adaptive"}},
		}, thinkingModel)
		require.NotNil(t, gc.ThinkingConfig)
		require.NotNil(t, gc.ThinkingConfig.ThinkingBudget)
		assert.Equal(t, int32(-1), *gc.ThinkingConfig.ThinkingBudget)
	})
	t.Run("enabled with omitted display -> thoughts not requested", func(t *testing.T) {
		gc := anthropicReqToGeminiGenerationConfig(&anthropicschema.MessagesRequest{
			MaxTokens: 100,
			Thinking:  &anthropicschema.Thinking{Enabled: &anthropicschema.ThinkingEnabled{Type: "enabled", BudgetTokens: 2048, Display: "omitted"}},
		}, thinkingModel)
		require.NotNil(t, gc.ThinkingConfig)
		assert.False(t, gc.ThinkingConfig.IncludeThoughts)
		require.NotNil(t, gc.ThinkingConfig.ThinkingBudget)
		assert.Equal(t, int32(2048), *gc.ThinkingConfig.ThinkingBudget)
	})
	t.Run("adaptive with omitted display -> thoughts not requested", func(t *testing.T) {
		gc := anthropicReqToGeminiGenerationConfig(&anthropicschema.MessagesRequest{
			MaxTokens: 100,
			Thinking:  &anthropicschema.Thinking{Adaptive: &anthropicschema.ThinkingAdaptive{Type: "adaptive", Display: "omitted"}},
		}, thinkingModel)
		require.NotNil(t, gc.ThinkingConfig)
		assert.False(t, gc.ThinkingConfig.IncludeThoughts)
		require.NotNil(t, gc.ThinkingConfig.ThinkingBudget)
		assert.Equal(t, int32(-1), *gc.ThinkingConfig.ThinkingBudget)
	})
	t.Run("none -> no thinking config", func(t *testing.T) {
		gc := anthropicReqToGeminiGenerationConfig(&anthropicschema.MessagesRequest{MaxTokens: 100}, thinkingModel)
		assert.Nil(t, gc.ThinkingConfig)
	})
	t.Run("thinking dropped on models that do not support it", func(t *testing.T) {
		req := &anthropicschema.MessagesRequest{
			MaxTokens: 100,
			Thinking:  &anthropicschema.Thinking{Enabled: &anthropicschema.ThinkingEnabled{Type: "enabled", BudgetTokens: 2048}},
		}
		for _, model := range []string{"gemini-2.0-flash", "gemini-1.5-pro", "gemini-1.0-pro"} {
			assert.Nil(t, anthropicReqToGeminiGenerationConfig(req, model).ThinkingConfig, "thinking must be dropped for %s", model)
		}
	})
}

func TestGeminiModelSupportsThinking(t *testing.T) {
	supported := []string{"gemini-2.5-flash", "gemini-2.5-pro", "gemini-3.6-flash", "gemini-3.1-flash-lite", "gemini-2.0-flash-thinking-exp", "gemini-flash-latest"}
	unsupported := []string{"gemini-2.0-flash", "gemini-1.5-flash-002", "gemini-1.0-pro"}
	for _, m := range supported {
		assert.True(t, geminiModelSupportsThinking(m), "%s should support thinking", m)
	}
	for _, m := range unsupported {
		assert.False(t, geminiModelSupportsThinking(m), "%s should not support thinking", m)
	}
}

func TestAnthropicToolResultToGeminiPart_Image(t *testing.T) {
	tr := &anthropicschema.ToolResultBlockParam{
		ToolUseID: "toolu_1",
		Content: &anthropicschema.ToolResultContent{
			Array: []anthropicschema.ToolResultContentItem{
				{Text: &anthropicschema.TextBlockParam{Type: "text", Text: "see image"}},
				{Image: &anthropicschema.ImageBlockParam{
					Type:   "image",
					Source: anthropicschema.ImageSource{Base64: &anthropicschema.Base64ImageSource{Type: "base64", MediaType: "image/png", Data: "AAAA"}},
				}},
			},
		},
	}
	part, err := anthropicToolResultToGeminiPart(tr, map[string]string{"toolu_1": "get_image"}, true)
	require.NoError(t, err)
	require.NotNil(t, part.FunctionResponse)
	assert.Equal(t, "get_image", part.FunctionResponse.Name)
	assert.Equal(t, "see image", part.FunctionResponse.Response["output"])
	require.Len(t, part.FunctionResponse.Parts, 1)
	require.NotNil(t, part.FunctionResponse.Parts[0].InlineData)
	assert.Equal(t, "image/png", part.FunctionResponse.Parts[0].InlineData.MIMEType)
	assert.Equal(t, []byte{0, 0, 0}, part.FunctionResponse.Parts[0].InlineData.Data)
}

func TestAnthropicToGCPVertexAITranslator_ResponseBody_MaxTokensWithToolUse(t *testing.T) {
	translator := NewAnthropicToGCPVertexAITranslator("")
	req := &anthropicschema.MessagesRequest{
		Model: "gemini-2.5-flash", MaxTokens: 5,
		Messages: []anthropicschema.MessageParam{{Role: anthropicschema.MessageRoleUser, Content: anthropicschema.MessageContent{Text: "hi"}}},
	}
	rawBody, _ := json.Marshal(req)
	_, _, _ = translator.RequestBody(rawBody, req, false)

	gcpResp := genai.GenerateContentResponse{Candidates: []*genai.Candidate{{
		Content:      &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{Name: "f", Args: map[string]any{}}}}},
		FinishReason: genai.FinishReasonMaxTokens,
	}}}
	respBody, err := json.Marshal(gcpResp)
	require.NoError(t, err)
	_, body, _, _, err := translator.ResponseBody(nil, bytes.NewReader(respBody), false, nil)
	require.NoError(t, err)

	var anthropicResp anthropicschema.MessagesResponse
	require.NoError(t, json.Unmarshal(body, &anthropicResp))
	require.NotNil(t, anthropicResp.StopReason)
	assert.Equal(t, anthropicschema.StopReasonMaxTokens, *anthropicResp.StopReason)
}

func TestAnthropicToGCPVertexAITranslator_ResponseBody_Refusal(t *testing.T) {
	for _, tt := range []struct {
		name         string
		finishReason genai.FinishReason
	}{
		{name: "safety", finishReason: genai.FinishReasonSafety},
		{name: "prohibited content", finishReason: genai.FinishReasonProhibitedContent},
	} {
		t.Run(tt.name, func(t *testing.T) {
			translator := NewAnthropicToGCPVertexAITranslator("")
			req := &anthropicschema.MessagesRequest{
				Model: "gemini-2.5-flash", MaxTokens: 100,
				Messages: []anthropicschema.MessageParam{{Role: anthropicschema.MessageRoleUser, Content: anthropicschema.MessageContent{Text: "hi"}}},
			}
			rawBody, _ := json.Marshal(req)
			_, _, _ = translator.RequestBody(rawBody, req, false)

			gcpResp := genai.GenerateContentResponse{Candidates: []*genai.Candidate{{
				Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
					{Text: "I can't help with that"},
					{FunctionCall: &genai.FunctionCall{Name: "get_weather", Args: map[string]any{}}},
				}},
				FinishReason: tt.finishReason,
			}}}
			respBody, err := json.Marshal(gcpResp)
			require.NoError(t, err)
			_, body, _, _, err := translator.ResponseBody(nil, bytes.NewReader(respBody), false, nil)
			require.NoError(t, err)

			var anthropicResp anthropicschema.MessagesResponse
			require.NoError(t, json.Unmarshal(body, &anthropicResp))
			require.NotNil(t, anthropicResp.StopReason)
			assert.Equal(t, anthropicschema.StopReasonRefusal, *anthropicResp.StopReason)
			// Text emitted before the block is preserved, while the tool call is
			// not advertised as runnable.
			require.Len(t, anthropicResp.Content, 2)
			require.NotNil(t, anthropicResp.Content[0].Text)
			assert.Equal(t, "I can't help with that", anthropicResp.Content[0].Text.Text)
			require.NotNil(t, anthropicResp.Content[1].Tool)
		})
	}
}

func TestAnthropicToGCPVertexAITranslator_ResponseBody_StreamingRefusal(t *testing.T) {
	for _, tt := range []struct {
		name         string
		finishReason string
	}{
		{name: "safety", finishReason: "SAFETY"},
		{name: "prohibited content", finishReason: "PROHIBITED_CONTENT"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			translator := NewAnthropicToGCPVertexAITranslator("")
			req := &anthropicschema.MessagesRequest{
				Model: "gemini-2.5-flash", MaxTokens: 100, Stream: true,
				Messages: []anthropicschema.MessageParam{{Role: anthropicschema.MessageRoleUser, Content: anthropicschema.MessageContent{Text: "hi"}}},
			}
			rawBody, _ := json.Marshal(req)
			_, _, _ = translator.RequestBody(rawBody, req, false)

			sseBody := `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"I can't help with that"},{"functionCall":{"name":"get_weather","args":{}}}]},"finishReason":"` + tt.finishReason + `"}]}

`
			_, body, _, _, err := translator.ResponseBody(nil, strings.NewReader(sseBody), true, nil)
			require.NoError(t, err)

			assert.Equal(t, "I can't help with that", anthropicSSETextDeltas(t, body))
			assert.Contains(t, string(body), `"type":"tool_use"`)
			assert.Contains(t, string(body), `"stop_reason":"refusal"`)
		})
	}
}

func TestAnthropicToGCPVertexAITranslator_ResponseBody_FunctionCallFailure(t *testing.T) {
	for _, reason := range []string{"MALFORMED_FUNCTION_CALL", "UNEXPECTED_TOOL_CALL"} {
		resp := `{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"` + reason + `"}]}`
		t.Run(reason+"/buffered", func(t *testing.T) {
			translator := &anthropicToGCPVertexAITranslator{requestModel: "gemini-2.5-flash"}
			_, _, _, _, err := translator.ResponseBody(nil, strings.NewReader(resp), true, nil)
			require.ErrorContains(t, err, reason)
		})
		t.Run(reason+"/streaming", func(t *testing.T) {
			translator := &anthropicToGCPVertexAITranslator{requestModel: "gemini-2.5-flash", stream: true}
			_, body, _, _, err := translator.ResponseBody(nil, strings.NewReader("data: "+resp+"\n\n"), true, nil)
			var streamErr *StreamResponseError
			require.ErrorAs(t, err, &streamErr)
			require.Contains(t, string(body), "event: error")
			require.NotContains(t, string(body), "message_stop")
		})
	}
}

func TestAnthropicToGCPVertexAITranslator_ResponseBody_StreamingModelVersion(t *testing.T) {
	translator := &anthropicToGCPVertexAITranslator{requestModel: "chat", stream: true}
	_, body, _, model, err := translator.ResponseBody(nil, strings.NewReader(`data: {"modelVersion":"gemini-2.5-flash-001","candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]}}]}`+"\n\n"), false, nil)
	require.NoError(t, err)
	require.Equal(t, "gemini-2.5-flash-001", model)
	require.Contains(t, string(body), `"model":"gemini-2.5-flash-001"`)
	_, _, _, model, err = translator.ResponseBody(nil, strings.NewReader(`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"!"}]},"finishReason":"STOP"}]}`+"\n\n"), true, nil)
	require.NoError(t, err)
	require.Equal(t, "gemini-2.5-flash-001", model)
}

func TestAnthropicToGCPVertexAITranslator_ResponseBody_PromptBlocked(t *testing.T) {
	const blocked = `{"promptFeedback":{"blockReason":"OTHER"},"usageMetadata":{"promptTokenCount":3}}`
	t.Run("buffered", func(t *testing.T) {
		translator := &anthropicToGCPVertexAITranslator{requestModel: "gemini-2.5-flash"}
		_, body, _, _, err := translator.ResponseBody(nil, strings.NewReader(blocked), true, nil)
		require.NoError(t, err)
		var response anthropicschema.MessagesResponse
		require.NoError(t, json.Unmarshal(body, &response))
		require.Equal(t, anthropicschema.StopReasonRefusal, *response.StopReason)
	})
	t.Run("streaming", func(t *testing.T) {
		translator := &anthropicToGCPVertexAITranslator{requestModel: "gemini-2.5-flash", stream: true}
		_, body, _, _, err := translator.ResponseBody(nil, strings.NewReader("data: "+blocked+"\n\n"), true, nil)
		require.NoError(t, err)
		require.Contains(t, string(body), `"stop_reason":"refusal"`)
	})
}

func TestAnthropicToGCPVertexAITranslator_RequestBody_RejectsMalformedImage(t *testing.T) {
	raw := []byte(`{"model":"gemini-2.5-flash","max_tokens":10,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"not-base64!"}}]}]}`)
	var req anthropicschema.MessagesRequest
	require.NoError(t, json.Unmarshal(raw, &req))
	_, _, err := NewAnthropicToGCPVertexAITranslator("").RequestBody(raw, &req, false)
	require.ErrorIs(t, err, internalapi.ErrInvalidRequestBody)
}

func TestAnthropicToGCPVertexAITranslator_RequestBody_DisableParallelToolUse(t *testing.T) {
	for _, tt := range []struct {
		toolChoice string
		wantErr    bool
	}{
		{`{"type":"auto","disable_parallel_tool_use":true}`, true},
		{`{"type":"any","disable_parallel_tool_use":true}`, true},
		{`{"type":"tool","name":"f","disable_parallel_tool_use":true}`, true},
		{`{"type":"any","disable_parallel_tool_use":false}`, false},
		{`{"type":"any"}`, false},
	} {
		t.Run(tt.toolChoice, func(t *testing.T) {
			raw := []byte(`{"model":"gemini-2.5-flash","max_tokens":10,"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"f","input_schema":{"type":"object"}}],"tool_choice":` + tt.toolChoice + `}`)
			var req anthropicschema.MessagesRequest
			require.NoError(t, json.Unmarshal(raw, &req))
			_, body, err := NewAnthropicToGCPVertexAITranslator("").RequestBody(raw, &req, false)
			if tt.wantErr {
				require.ErrorIs(t, err, internalapi.ErrInvalidRequestBody)
				return
			}
			require.NoError(t, err)
			var gcr gcp.GenerateContentRequest
			require.NoError(t, json.Unmarshal(body, &gcr))
			require.Equal(t, genai.FunctionCallingConfigModeAny, gcr.ToolConfig.FunctionCallingConfig.Mode)
		})
	}
}

func TestAnthropicToGCPVertexAITranslator_ResponseBody_EmptyThought(t *testing.T) {
	translator := NewAnthropicToGCPVertexAITranslator("")
	req := &anthropicschema.MessagesRequest{
		Model: "gemini-2.5-flash", MaxTokens: 100,
		Messages: []anthropicschema.MessageParam{{Role: anthropicschema.MessageRoleUser, Content: anthropicschema.MessageContent{Text: "hi"}}},
	}
	rawBody, _ := json.Marshal(req)
	_, _, _ = translator.RequestBody(rawBody, req, false)

	gcpResp := genai.GenerateContentResponse{Candidates: []*genai.Candidate{{
		Content:      &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Thought: true, Text: ""}, {Text: "answer"}}},
		FinishReason: genai.FinishReasonStop,
	}}}
	respBody, err := json.Marshal(gcpResp)
	require.NoError(t, err)
	_, body, _, _, err := translator.ResponseBody(nil, bytes.NewReader(respBody), false, nil)
	require.NoError(t, err)

	var anthropicResp anthropicschema.MessagesResponse
	require.NoError(t, json.Unmarshal(body, &anthropicResp))
	require.Len(t, anthropicResp.Content, 1)
	require.NotNil(t, anthropicResp.Content[0].Text)
	assert.Equal(t, "answer", anthropicResp.Content[0].Text.Text)
}
