// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/tidwall/gjson"
	"google.golang.org/genai"
	"k8s.io/utils/ptr"

	anthropicschema "github.com/envoyproxy/ai-gateway/internal/apischema/anthropic"
	"github.com/envoyproxy/ai-gateway/internal/apischema/gcp"
	"github.com/envoyproxy/ai-gateway/internal/apischema/openai"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/metrics"
	"github.com/envoyproxy/ai-gateway/internal/tracing/tracingapi"
)

// NewAnthropicToGCPVertexAITranslator translates the Anthropic Messages API to and from Gemini on GCP Vertex AI.
func NewAnthropicToGCPVertexAITranslator(modelNameOverride internalapi.ModelNameOverride) AnthropicMessagesTranslator {
	return &anthropicToGCPVertexAITranslator{modelNameOverride: modelNameOverride}
}

// anthropicToGCPVertexAITranslator targets the native Gemini API, not Vertex AI's Anthropic-compatible API.
type anthropicToGCPVertexAITranslator struct {
	modelNameOverride internalapi.ModelNameOverride
	requestModel      internalapi.RequestModel
	responseModel     internalapi.ResponseModel
	stream            bool
	streamDelimiter   []byte
	bufferedBody      []byte
	// Gemini streams carry no message or content-block boundaries, so the open
	// Anthropic block is tracked here and closed at end of stream.
	responseID       string
	messageStartSent bool
	blockOpen        bool
	blockType        string
	blockIndex       int
	sawToolUse       bool
	finishReason     genai.FinishReason
	streamUsage      *genai.GenerateContentResponseUsageMetadata
	omitThoughts     bool
}

// RequestBody implements [AnthropicMessagesTranslator.RequestBody].
func (a *anthropicToGCPVertexAITranslator) RequestBody(_ []byte, body *anthropicschema.MessagesRequest, _ bool) (
	newHeaders []internalapi.Header, newBody []byte, err error,
) {
	a.stream = body.Stream
	a.requestModel = cmp.Or(a.modelNameOverride, body.Model)
	a.omitThoughts = anthropicThinkingDisplayOmitted(body.Thinking)

	gcpReq, err := a.anthropicMessagesToGeminiRequest(body)
	if err != nil {
		return nil, nil, err
	}
	newBody, err = json.Marshal(gcpReq)
	if err != nil {
		return nil, nil, fmt.Errorf("error marshaling Gemini request: %w", err)
	}

	method, queryParams := gcpMethodGenerateContent, []string(nil)
	if a.stream {
		method, queryParams = gcpMethodStreamGenerateContent, []string{"alt=sse"}
	}
	path, err := buildGCPGeminiPathSuffix(a.requestModel, method, queryParams...)
	if err != nil {
		return nil, nil, err
	}
	newHeaders = []internalapi.Header{
		{pathHeaderName, path},
		{contentLengthHeaderName, strconv.Itoa(len(newBody))},
	}
	return
}

func (a *anthropicToGCPVertexAITranslator) anthropicMessagesToGeminiRequest(body *anthropicschema.MessagesRequest) (*gcp.GenerateContentRequest, error) {
	model := gcpFeatureModel(a.requestModel)
	messages, system := promoteAnthropicSystemMessagesToParam(body)
	contents, err := anthropicMessagesToGeminiContents(messages, multimodalFunctionResponseAvailable(model))
	if err != nil {
		return nil, err
	}

	tools, err := anthropicToolsToGeminiTools(body.Tools)
	if err != nil {
		return nil, fmt.Errorf("invalid tools: %w", err)
	}
	toolConfig, err := anthropicToolChoiceToGeminiToolConfig(body.ToolChoice)
	if err != nil {
		return nil, err
	}

	generationConfig := anthropicReqToGeminiGenerationConfig(body, model)
	if outputConfig := body.OutputConfig; outputConfig != nil && outputConfig.Effort != "" {
		effort, err := anthropicEffortToOpenAI(outputConfig.Effort)
		if err != nil {
			return nil, err
		}
		if reasoningEffortAvailable(model) {
			if effort == openai.ReasoningEffortMax || effort == openai.ReasoningEffortXhigh {
				// Gemini has no max level; xhigh is documented only from Gemini 4.
				effort = openai.ReasoningEffortHigh
				if geminiMajorVersion(model) >= 4 {
					effort = openai.ReasoningEffortXhigh
				}
			}
			thinkingLevel, err := mapReasoningEffortToThinkingLevel(effort, model)
			if err != nil {
				return nil, fmt.Errorf("invalid output_config.effort: %w", err)
			}
			if generationConfig.ThinkingConfig == nil {
				generationConfig.ThinkingConfig = &genai.ThinkingConfig{}
			}
			// Effort supersedes the budget; Gemini rejects level and budget together.
			generationConfig.ThinkingConfig.ThinkingBudget = nil
			generationConfig.ThinkingConfig.ThinkingLevel = thinkingLevel
		}
	}
	if outputConfig := body.OutputConfig; outputConfig != nil && outputConfig.Format != nil && outputConfig.Format.Type == "json_schema" {
		var schema map[string]any
		if err := json.Unmarshal(outputConfig.Format.Schema, &schema); err != nil || schema == nil {
			return nil, fmt.Errorf("%w: invalid output_config.format.schema", internalapi.ErrInvalidRequestBody)
		}
		generationConfig.ResponseMIMEType = mimeTypeApplicationJSON
		generationConfig.ResponseJsonSchema = schema
	}

	gcr := &gcp.GenerateContentRequest{
		Contents:          contents,
		Tools:             tools,
		ToolConfig:        toolConfig,
		GenerationConfig:  generationConfig,
		SystemInstruction: anthropicSystemToGeminiInstruction(system),
	}
	return gcr, nil
}

func anthropicSystemToGeminiInstruction(system *anthropicschema.SystemPrompt) *genai.Content {
	switch {
	case system == nil:
		return nil
	case system.Text != "":
		return &genai.Content{Parts: []*genai.Part{genai.NewPartFromText(system.Text)}}
	case len(system.Texts) > 0:
		parts := make([]*genai.Part, 0, len(system.Texts))
		for i := range system.Texts {
			parts = append(parts, genai.NewPartFromText(system.Texts[i].Text))
		}
		return &genai.Content{Parts: parts}
	default:
		return nil
	}
}

func anthropicMessagesToGeminiContents(messages []anthropicschema.MessageParam, multimodalToolResults bool) ([]genai.Content, error) {
	// Gemini functionResponse matches by function name, not call id, so parallel
	// calls to the same function cannot be told apart.
	toolUseIDToName := make(map[string]string)

	// The Messages API treats adjacent assistant messages as one turn, and Gemini
	// rejects a user turn whose function responses outnumber the preceding model
	// turn's function calls.
	messages = coalesceAnthropicAssistantMessages(messages)

	contents := make([]genai.Content, 0, len(messages))
	canMergeResponses := false
	for i := range messages {
		msg := &messages[i]
		var role string
		switch msg.Role {
		case anthropicschema.MessageRoleUser:
			role = genai.RoleUser
		case anthropicschema.MessageRoleAssistant:
			role = genai.RoleModel
			canMergeResponses = false
		default:
			return nil, fmt.Errorf("%w: unexpected role: %s", internalapi.ErrInvalidRequestBody, msg.Role)
		}
		parts, err := anthropicContentToGeminiParts(&msg.Content, toolUseIDToName, multimodalToolResults)
		if err != nil {
			return nil, err
		}
		if len(parts) == 0 {
			// Gemini rejects contents without parts, e.g. only redacted_thinking.
			continue
		}
		if role == genai.RoleModel {
			contents = append(contents, genai.Content{Role: role, Parts: parts})
			continue
		}
		for start := 0; start < len(parts); {
			isResponse := parts[start].FunctionResponse != nil
			end := start + 1
			for end < len(parts) && (parts[end].FunctionResponse != nil) == isResponse {
				end++
			}
			turnParts := parts[start:end:end]
			if isResponse && canMergeResponses {
				prev := &contents[len(contents)-1]
				prev.Parts = append(prev.Parts, turnParts...)
			} else {
				contents = append(contents, genai.Content{Role: role, Parts: turnParts})
			}
			canMergeResponses = isResponse
			start = end
		}
	}
	return contents, nil
}

// coalesceAnthropicAssistantMessages merges runs of adjacent assistant messages
// into a single turn so their thinking and tool uses translate into one Gemini
// model turn. Messages separated by a user message stay separate turns, and the
// input is left unmutated.
func coalesceAnthropicAssistantMessages(messages []anthropicschema.MessageParam) []anthropicschema.MessageParam {
	coalesced := make([]anthropicschema.MessageParam, 0, len(messages))
	// owned reports whether the last coalesced message's array was allocated here and may be appended to.
	owned := false
	for i := range messages {
		msg := messages[i]
		if msg.Role != anthropicschema.MessageRoleAssistant ||
			len(coalesced) == 0 || coalesced[len(coalesced)-1].Role != anthropicschema.MessageRoleAssistant {
			coalesced = append(coalesced, msg)
			owned = false
			continue
		}
		prev := &coalesced[len(coalesced)-1]
		next := anthropicMessageBlocks(msg.Content)
		merged := prev.Content.Array
		if !owned {
			blocks := anthropicMessageBlocks(prev.Content)
			merged = make([]anthropicschema.ContentBlockParam, 0, 2*(len(blocks)+len(next)))
			merged = append(merged, blocks...)
			owned = true
		}
		prev.Content = anthropicschema.MessageContent{Array: append(merged, next...)}
	}
	return coalesced
}

// anthropicMessageBlocks returns a message's content blocks, expanding the
// single-text shorthand so blocks from adjacent messages concatenate.
func anthropicMessageBlocks(content anthropicschema.MessageContent) []anthropicschema.ContentBlockParam {
	if content.Text != "" {
		return []anthropicschema.ContentBlockParam{{Text: &anthropicschema.TextBlockParam{Type: "text", Text: content.Text}}}
	}
	return content.Array
}

func anthropicContentToGeminiParts(content *anthropicschema.MessageContent, toolUseIDToName map[string]string, multimodalToolResults bool) ([]*genai.Part, error) {
	if content.Text != "" {
		return []*genai.Part{genai.NewPartFromText(content.Text)}, nil
	}
	parts := make([]*genai.Part, 0, len(content.Array))
	signed := false
	for i := range content.Array {
		block := &content.Array[i]
		switch {
		case block.Text != nil:
			parts = append(parts, genai.NewPartFromText(block.Text.Text))
		case block.Image != nil:
			if block.Image.Source.Base64 == nil {
				return nil, fmt.Errorf("%w: only base64 image sources are supported", internalapi.ErrInvalidRequestBody)
			}
			decoded, err := base64.StdEncoding.DecodeString(block.Image.Source.Base64.Data)
			if err != nil {
				return nil, fmt.Errorf("%w: invalid base64 image data: %w", internalapi.ErrInvalidRequestBody, err)
			}
			parts = append(parts, genai.NewPartFromBytes(decoded, block.Image.Source.Base64.MediaType))
		case block.ToolUse != nil:
			toolUseIDToName[block.ToolUse.ID] = block.ToolUse.Name
			callPart := genai.NewPartFromFunctionCall(block.ToolUse.Name, block.ToolUse.Input)
			// Gemini 3 requires a signature on a turn's first function call, and Anthropic clients
			// cannot echo the one Gemini sent.
			if !signed {
				callPart.ThoughtSignature = dummyThoughtSignature
				signed = true
			}
			parts = append(parts, callPart)
		case block.ToolResult != nil:
			part, err := anthropicToolResultToGeminiPart(block.ToolResult, toolUseIDToName, multimodalToolResults)
			if err != nil {
				return nil, err
			}
			parts = append(parts, part)
		case block.Thinking != nil:
			// Anthropic signatures are not valid Gemini thought signatures, so replay unsigned.
			thoughtPart := genai.NewPartFromText(block.Thinking.Thinking)
			thoughtPart.Thought = true
			parts = append(parts, thoughtPart)
		case block.RedactedThinking != nil:
			// Redacted thinking has no Gemini equivalent; drop it.
		default:
			return nil, fmt.Errorf("%w: unsupported content block type for GCP Vertex AI", internalapi.ErrInvalidRequestBody)
		}
	}
	return parts, nil
}

func anthropicToolResultToGeminiPart(tr *anthropicschema.ToolResultBlockParam, toolUseIDToName map[string]string, multimodal bool) (*genai.Part, error) {
	// An unknown id falls back to itself so the request stays well-formed.
	name := toolUseIDToName[tr.ToolUseID]
	if name == "" {
		name = tr.ToolUseID
	}
	var sb strings.Builder
	var parts []*genai.FunctionResponsePart
	if tr.Content != nil {
		if tr.Content.Text != "" {
			sb.WriteString(tr.Content.Text)
		} else {
			for i := range tr.Content.Array {
				switch item := &tr.Content.Array[i]; {
				case item.Text != nil:
					sb.WriteString(item.Text.Text)
				case item.Image != nil:
					if !multimodal {
						return nil, fmt.Errorf("%w: images in tool results require Gemini 3 or later on GCP Vertex AI", internalapi.ErrInvalidRequestBody)
					}
					source := item.Image.Source.Base64
					if source == nil {
						return nil, fmt.Errorf("%w: only base64 image sources are supported in Vertex tool results", internalapi.ErrInvalidRequestBody)
					}
					decoded, err := base64.StdEncoding.DecodeString(source.Data)
					if err != nil {
						return nil, fmt.Errorf("%w: invalid base64 image in Vertex tool result: %w", internalapi.ErrInvalidRequestBody, err)
					}
					parts = append(parts, &genai.FunctionResponsePart{
						InlineData: &genai.FunctionResponseBlob{MIMEType: source.MediaType, Data: decoded},
					})
				default:
					return nil, fmt.Errorf("%w: unsupported tool-result content block for GCP Vertex AI", internalapi.ErrInvalidRequestBody)
				}
			}
		}
	}
	// Gemini expects "output" for function output and "error" for error details.
	key := "output"
	if tr.IsError {
		key = "error"
	}
	response := map[string]any{key: sb.String()}
	if len(parts) > 0 {
		return genai.NewPartFromFunctionResponseWithParts(name, response, parts), nil
	}
	return genai.NewPartFromFunctionResponse(name, response), nil
}

// anthropicToolsToGeminiTools puts every declaration in one Gemini Tool, as openAIToolsToGeminiTools does.
func anthropicToolsToGeminiTools(tools []anthropicschema.ToolUnion) ([]genai.Tool, error) {
	if len(tools) == 0 {
		return nil, nil
	}
	functionDecls := make([]*genai.FunctionDeclaration, 0, len(tools))
	for i := range tools {
		tool := tools[i].Tool
		if tool == nil {
			return nil, fmt.Errorf("%w: only custom tools are supported for GCP Vertex AI", internalapi.ErrInvalidRequestBody)
		}
		functionDecl := &genai.FunctionDeclaration{
			Name:        tool.Name,
			Description: tool.Description,
		}
		var schema map[string]any
		if len(tool.InputSchema) > 0 {
			if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
				return nil, fmt.Errorf("%w: invalid input_schema in tool %s: %w", internalapi.ErrInvalidRequestBody, tool.Name, err)
			}
		}
		if schema == nil {
			schema = map[string]any{}
		}
		if _, ok := schema["type"]; !ok {
			schema["type"] = "object"
		}
		// Every supported Gemini model accepts JSON Schema as is.
		functionDecl.ParametersJsonSchema = schema
		functionDecls = append(functionDecls, functionDecl)
	}
	return []genai.Tool{{FunctionDeclarations: functionDecls}}, nil
}

func anthropicToolChoiceToGeminiToolConfig(toolChoice *anthropicschema.ToolChoice) (*genai.ToolConfig, error) {
	if toolChoice == nil {
		return nil, nil
	}
	var disableParallel *bool
	var config *genai.FunctionCallingConfig
	switch {
	case toolChoice.Auto != nil:
		disableParallel = toolChoice.Auto.DisableParallelToolUse
		config = &genai.FunctionCallingConfig{Mode: genai.FunctionCallingConfigModeAuto}
	case toolChoice.Any != nil:
		disableParallel = toolChoice.Any.DisableParallelToolUse
		config = &genai.FunctionCallingConfig{Mode: genai.FunctionCallingConfigModeAny}
	case toolChoice.Tool != nil:
		disableParallel = toolChoice.Tool.DisableParallelToolUse
		config = &genai.FunctionCallingConfig{Mode: genai.FunctionCallingConfigModeAny, AllowedFunctionNames: []string{toolChoice.Tool.Name}}
	case toolChoice.None != nil:
		config = &genai.FunctionCallingConfig{Mode: genai.FunctionCallingConfigModeNone}
	default:
		return nil, nil
	}
	// genai.FunctionCallingConfig has no single-call limit.
	if ptr.Deref(disableParallel, false) {
		return nil, fmt.Errorf("%w: tool_choice.disable_parallel_tool_use is not supported on GCP Vertex AI", internalapi.ErrInvalidRequestBody)
	}
	return &genai.ToolConfig{FunctionCallingConfig: config}, nil
}

func anthropicReqToGeminiGenerationConfig(body *anthropicschema.MessagesRequest, model internalapi.RequestModel) *genai.GenerationConfig {
	gc := &genai.GenerationConfig{MaxOutputTokens: int32(body.MaxTokens)}
	if body.Temperature != nil {
		f := float32(*body.Temperature)
		gc.Temperature = &f
	}
	if body.TopP != nil {
		f := float32(*body.TopP)
		gc.TopP = &f
	}
	if body.TopK != nil {
		f := float32(*body.TopK)
		gc.TopK = &f
	}
	if len(body.StopSequences) > 0 {
		gc.StopSequences = body.StopSequences
	}
	// Some clients attach thinking to every model alias, and Gemini 2.0 and older
	// reject thinkingConfig with a 400.
	if body.Thinking != nil && geminiModelSupportsThinking(model) {
		// Display "omitted" asks for thinking without thought summaries.
		includeThoughts := !anthropicThinkingDisplayOmitted(body.Thinking)
		switch {
		case body.Thinking.Enabled != nil:
			gc.ThinkingConfig = &genai.ThinkingConfig{
				IncludeThoughts: includeThoughts,
				ThinkingBudget:  ptr.To(int32(body.Thinking.Enabled.BudgetTokens)),
			}
		case body.Thinking.Disabled != nil && geminiModelSupportsDisablingThinking(model):
			gc.ThinkingConfig = &genai.ThinkingConfig{
				IncludeThoughts: false,
				ThinkingBudget:  ptr.To(int32(0)),
			}
		case body.Thinking.Adaptive != nil:
			// -1 lets Gemini choose the budget.
			gc.ThinkingConfig = &genai.ThinkingConfig{
				IncludeThoughts: includeThoughts,
				ThinkingBudget:  ptr.To(int32(-1)),
			}
		}
	}
	return gc
}

// geminiModelSupportsThinking is false only for a parsed pre-2.5 version;
// unversioned aliases such as gemini-flash-latest accept thinkingConfig.
func geminiModelSupportsThinking(model internalapi.RequestModel) bool {
	m := model
	if strings.Contains(m, "thinking") {
		return true // explicit *-thinking variants (e.g. gemini-2.0-flash-thinking-exp)
	}
	_, after, ok := strings.Cut(m, "gemini-")
	if !ok {
		return true
	}
	verSeg, _, _ := strings.Cut(after, "-") // "2.5" from "2.5-flash"
	majStr, minStr, ok := strings.Cut(verSeg, ".")
	if !ok {
		return true // unversioned alias (gemini-flash-latest) -> current model
	}
	major, err1 := strconv.Atoi(majStr)
	minor, err2 := strconv.Atoi(minStr)
	if err1 != nil || err2 != nil {
		return true
	}
	return major > 2 || (major == 2 && minor >= 5)
}

func geminiModelSupportsDisablingThinking(model internalapi.RequestModel) bool {
	return strings.Contains(strings.ToLower(model), "gemini-2.5-flash")
}

func anthropicThinkingDisplayOmitted(thinking *anthropicschema.Thinking) bool {
	return thinking != nil &&
		((thinking.Enabled != nil && thinking.Enabled.Display == "omitted") ||
			(thinking.Adaptive != nil && thinking.Adaptive.Display == "omitted"))
}

// ResponseHeaders implements [AnthropicMessagesTranslator.ResponseHeaders].
func (a *anthropicToGCPVertexAITranslator) ResponseHeaders(_ map[string]string) (
	newHeaders []internalapi.Header, err error,
) {
	if a.stream {
		newHeaders = []internalapi.Header{{contentTypeHeaderName, eventStreamContentType}}
	}
	return
}

// ResponseBody implements [AnthropicMessagesTranslator.ResponseBody].
func (a *anthropicToGCPVertexAITranslator) ResponseBody(_ map[string]string, body io.Reader, endOfStream bool, span tracingapi.MessageSpan) (
	newHeaders []internalapi.Header, newBody []byte, tokenUsage metrics.TokenUsage, responseModel internalapi.ResponseModel, err error,
) {
	if a.stream {
		return a.handleStreamingResponse(body, endOfStream, span)
	}

	var gcpResp *genai.GenerateContentResponse
	if err = json.NewDecoder(body).Decode(&gcpResp); err != nil {
		return nil, nil, metrics.TokenUsage{}, "", fmt.Errorf("error decoding GCP response: %w", err)
	}
	if gcpResp == nil {
		gcpResp = &genai.GenerateContentResponse{}
	}
	if len(gcpResp.Candidates) > 0 && gcpResp.Candidates[0] != nil && geminiFinishFailed(gcpResp.Candidates[0].FinishReason) {
		return nil, nil, metrics.TokenUsage{}, "", fmt.Errorf("generation failed on Vertex AI: %s", gcpResp.Candidates[0].FinishReason)
	}

	// Vertex AI maps models deterministically, so the request model is a safe fallback.
	responseModel = cmp.Or(gcpResp.ModelVersion, a.requestModel)

	anthropicResp := a.geminiResponseToAnthropicMessage(gcpResp, responseModel)
	tokenUsage = geminiUsageToAnthropicTokenUsage(gcpResp.UsageMetadata)

	if span != nil {
		span.RecordResponse(anthropicResp)
	}

	newBody, err = json.Marshal(anthropicResp)
	if err != nil {
		return nil, nil, metrics.TokenUsage{}, "", fmt.Errorf("error marshaling Anthropic response: %w", err)
	}
	newHeaders = []internalapi.Header{{contentLengthHeaderName, strconv.Itoa(len(newBody))}}
	return
}

func (a *anthropicToGCPVertexAITranslator) geminiResponseToAnthropicMessage(gcpResp *genai.GenerateContentResponse, responseModel string) *anthropicschema.MessagesResponse {
	anthropicResp := &anthropicschema.MessagesResponse{
		ID:      cmp.Or(gcpResp.ResponseID, "msg_"+uuid.NewString()),
		Type:    "message",
		Role:    "assistant",
		Model:   responseModel,
		Content: make([]anthropicschema.MessagesContentBlock, 0),
	}

	sawToolUse := false
	var finishReason genai.FinishReason
	if geminiPromptBlocked(gcpResp) {
		finishReason = genai.FinishReasonSafety
	}
	if len(gcpResp.Candidates) > 0 && gcpResp.Candidates[0] != nil {
		candidate := gcpResp.Candidates[0]
		finishReason = candidate.FinishReason
		if candidate.Content != nil {
			for _, part := range candidate.Content.Parts {
				switch {
				case part == nil:
				case part.FunctionCall != nil:
					sawToolUse = true
					args := part.FunctionCall.Args
					if args == nil {
						args = map[string]any{}
					}
					anthropicResp.Content = append(anthropicResp.Content, anthropicschema.MessagesContentBlock{
						Tool: &anthropicschema.ToolUseBlock{
							Type: "tool_use",
							// Gemini function calls carry no call id, so synthesize one.
							ID:    "toolu_" + uuid.NewString(),
							Name:  part.FunctionCall.Name,
							Input: args,
						},
					})
				case part.Thought:
					if !a.omitThoughts && part.Text != "" {
						anthropicResp.Content = append(anthropicResp.Content, anthropicschema.MessagesContentBlock{
							Thinking: &anthropicschema.ThinkingBlock{Type: "thinking", Thinking: part.Text},
						})
					}
				case part.Text != "":
					anthropicResp.Content = append(anthropicResp.Content, anthropicschema.MessagesContentBlock{
						Text: &anthropicschema.TextBlock{Type: "text", Text: part.Text},
					})
				}
			}
		}
	}

	stopReason := geminiFinishReasonToAnthropicStopReason(finishReason, sawToolUse)
	anthropicResp.StopReason = &stopReason

	if usage := gcpResp.UsageMetadata; usage != nil {
		uncached, cached := geminiPromptTokens(usage)
		anthropicResp.Usage = &anthropicschema.Usage{
			InputTokens:  float64(uncached),
			OutputTokens: float64(usage.CandidatesTokenCount + usage.ThoughtsTokenCount),
		}
		if cached > 0 {
			anthropicResp.Usage.CacheReadInputTokens = float64(cached)
		}
	}
	return anthropicResp
}

// geminiPromptTokens splits promptTokenCount, which includes the cached tokens, into the
// uncached input_tokens and cache_read_input_tokens Anthropic reports separately.
func geminiPromptTokens(usage *genai.GenerateContentResponseUsageMetadata) (uncached, cached int32) {
	cached = usage.CachedContentTokenCount
	if cached > usage.PromptTokenCount {
		cached = 0
	}
	return usage.PromptTokenCount - cached, cached
}

// geminiPromptBlocked reports a blocked prompt, which Vertex returns with no candidates.
func geminiPromptBlocked(resp *genai.GenerateContentResponse) bool {
	return resp.PromptFeedback != nil && resp.PromptFeedback.BlockReason != ""
}

// geminiFinishFailed reports finish reasons that end generation without a usable tool call.
func geminiFinishFailed(reason genai.FinishReason) bool {
	return reason == genai.FinishReasonMalformedFunctionCall || reason == genai.FinishReasonUnexpectedToolCall
}

func geminiFinishReasonToAnthropicStopReason(reason genai.FinishReason, sawToolUse bool) anthropicschema.StopReason {
	// A truncated tool call must not look runnable.
	if reason == genai.FinishReasonMaxTokens {
		return anthropicschema.StopReasonMaxTokens
	}
	// A blocked response must look neither completed nor runnable, so safety
	// blocks outrank tool use.
	if reason == genai.FinishReasonSafety || reason == genai.FinishReasonProhibitedContent {
		return anthropicschema.StopReasonRefusal
	}
	if sawToolUse {
		return anthropicschema.StopReasonToolUse
	}
	// Anthropic has no equivalent for RECITATION and the like.
	return anthropicschema.StopReasonEndTurn
}

func geminiUsageToAnthropicTokenUsage(usage *genai.GenerateContentResponseUsageMetadata) (tokenUsage metrics.TokenUsage) {
	if usage == nil {
		return
	}
	// Gemini token counts are non-negative int32s.
	tokenUsage.SetInputTokens(uint32(usage.PromptTokenCount))                                 //nolint:gosec
	tokenUsage.SetOutputTokens(uint32(usage.CandidatesTokenCount + usage.ThoughtsTokenCount)) //nolint:gosec
	tokenUsage.SetTotalTokens(uint32(usage.TotalTokenCount))                                  //nolint:gosec
	tokenUsage.SetCachedInputTokens(uint32(usage.CachedContentTokenCount))                    //nolint:gosec
	tokenUsage.SetReasoningTokens(uint32(usage.ThoughtsTokenCount))                           //nolint:gosec
	return
}

func (a *anthropicToGCPVertexAITranslator) handleStreamingResponse(body io.Reader, endOfStream bool, span tracingapi.MessageSpan) (
	newHeaders []internalapi.Header, newBody []byte, tokenUsage metrics.TokenUsage, responseModel internalapi.ResponseModel, err error,
) {
	chunks, upstreamErr, err := a.parseGeminiStreamingChunks(body, endOfStream)
	if err != nil {
		return nil, nil, metrics.TokenUsage{}, "", fmt.Errorf("error parsing GCP streaming chunks: %w", err)
	}

	// Non-nil so a fully buffered call replaces the Gemini chunk with nothing
	// instead of passing it through.
	newBody = make([]byte, 0)

	for i := range chunks {
		chunk := &chunks[i]
		if chunk.ModelVersion != "" {
			a.responseModel = chunk.ModelVersion
		}
		a.convertGeminiChunkToAnthropicSSE(chunk, &newBody)
		if chunk.UsageMetadata != nil {
			a.streamUsage = chunk.UsageMetadata
			tokenUsage = geminiUsageToAnthropicTokenUsage(chunk.UsageMetadata)
		}
	}

	responseModel = cmp.Or(a.responseModel, a.requestModel)
	switch {
	case upstreamErr != nil:
	case geminiFinishFailed(a.finishReason):
		upstreamErr = &gcpVertexAIErrorDetails{Code: http.StatusBadGateway, Message: "Vertex AI generation failed: " + string(a.finishReason)}
	case endOfStream && a.finishReason == "":
		upstreamErr = &gcpVertexAIErrorDetails{Code: http.StatusBadGateway, Message: "Vertex AI stream ended without a finish reason"}
	}
	if upstreamErr != nil {
		a.writeSSEEvent("error", anthropicschema.ErrorResponse{
			Type: "error",
			Error: anthropicschema.ErrorResponseMessage{
				Type:    a.httpStatusToAnthropicErrorType(strconv.Itoa(upstreamErr.Code)),
				Message: upstreamErr.Message,
			},
		}, &newBody)
		err = &StreamResponseError{Err: fmt.Errorf("error from Vertex AI (%d): %s", upstreamErr.Code, upstreamErr.Message)}
	} else if endOfStream {
		// Gemini streams have no terminal event; clients wait for message_stop.
		a.finalizeAnthropicSSE(&newBody)
	}
	recordAnthropicStreamChunks(span, newBody)
	return
}

func (a *anthropicToGCPVertexAITranslator) parseGeminiStreamingChunks(body io.Reader, endOfStream bool) ([]genai.GenerateContentResponse, *gcpVertexAIErrorDetails, error) {
	data, err := io.ReadAll(io.MultiReader(bytes.NewReader(a.bufferedBody), body))
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read streaming body: %w", err)
	}
	a.bufferedBody = nil
	if a.streamDelimiter == nil {
		a.streamDelimiter = detectSSEDelimiter(data)
	}

	var chunks []genai.GenerateContentResponse
	for len(data) > 0 {
		frame, rest, complete := data, []byte(nil), false
		if a.streamDelimiter != nil {
			frame, rest, complete = bytes.Cut(data, a.streamDelimiter)
		}
		if !complete && !endOfStream {
			a.bufferedBody = data
			break
		}
		data = rest
		frame = bytes.TrimSpace(frame)
		if payload, ok := cutSSEDataPrefix(frame); ok {
			frame = payload
		}
		if len(frame) == 0 || frame[0] == ':' {
			continue
		}
		if value := gjson.GetBytes(frame, "error"); value.IsObject() {
			var upstreamErr gcpVertexAIErrorDetails
			if json.Unmarshal([]byte(value.Raw), &upstreamErr) == nil {
				return chunks, &upstreamErr, nil
			}
		}
		var chunk *genai.GenerateContentResponse
		if json.Unmarshal(frame, &chunk) != nil {
			return chunks, &gcpVertexAIErrorDetails{Code: http.StatusBadGateway, Message: "undecodable Vertex AI stream data"}, nil
		}
		if chunk != nil {
			chunks = append(chunks, *chunk)
		}
	}
	return chunks, nil, nil
}

func (a *anthropicToGCPVertexAITranslator) convertGeminiChunkToAnthropicSSE(chunk *genai.GenerateContentResponse, out *[]byte) {
	if !a.messageStartSent {
		a.responseID = cmp.Or(chunk.ResponseID, "msg_"+uuid.NewString())
		a.emitMessageStart(out)
	}
	if geminiPromptBlocked(chunk) {
		a.finishReason = genai.FinishReasonSafety
	}

	if len(chunk.Candidates) == 0 || chunk.Candidates[0] == nil {
		return
	}
	candidate := chunk.Candidates[0]
	if candidate.FinishReason != "" {
		a.finishReason = candidate.FinishReason
	}
	if candidate.Content == nil {
		return
	}

	for _, part := range candidate.Content.Parts {
		switch {
		case part == nil:
		case part.FunctionCall != nil:
			a.sawToolUse = true
			a.closeBlock(out)
			// Gemini sends a functionCall whole, so the tool_use block opens and closes here.
			a.writeSSEEvent("content_block_start", map[string]any{
				"type":  "content_block_start",
				"index": a.blockIndex,
				"content_block": map[string]any{
					"type": "tool_use",
					// Gemini function calls carry no call id, so synthesize one.
					"id":    "toolu_" + uuid.NewString(),
					"name":  part.FunctionCall.Name,
					"input": map[string]any{},
				},
			}, out)
			if len(part.FunctionCall.Args) > 0 {
				args, err := json.Marshal(part.FunctionCall.Args)
				if err == nil {
					a.writeSSEEvent("content_block_delta", map[string]any{
						"type":  "content_block_delta",
						"index": a.blockIndex,
						"delta": map[string]any{"type": "input_json_delta", "partial_json": string(args)},
					}, out)
				}
			}
			a.writeSSEEvent("content_block_stop", map[string]any{
				"type":  "content_block_stop",
				"index": a.blockIndex,
			}, out)
			a.blockIndex++
		case part.Thought:
			if part.Text == "" || a.omitThoughts {
				continue
			}
			a.ensureBlock("thinking", out)
			a.writeSSEEvent("content_block_delta", map[string]any{
				"type":  "content_block_delta",
				"index": a.blockIndex,
				"delta": map[string]any{"type": "thinking_delta", "thinking": part.Text},
			}, out)
		case part.Text != "":
			a.ensureBlock("text", out)
			a.writeSSEEvent("content_block_delta", map[string]any{
				"type":  "content_block_delta",
				"index": a.blockIndex,
				"delta": map[string]any{"type": "text_delta", "text": part.Text},
			}, out)
		}
	}
}

func (a *anthropicToGCPVertexAITranslator) emitMessageStart(out *[]byte) {
	a.messageStartSent = true
	// Gemini reports usage only at the end of the stream; message_delta carries it.
	msgStart := map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id":            a.responseID,
			"type":          "message",
			"role":          "assistant",
			"content":       []any{},
			"model":         cmp.Or(a.responseModel, a.requestModel),
			"stop_reason":   nil,
			"stop_sequence": nil,
			"usage": map[string]any{
				"input_tokens":  0,
				"output_tokens": 0,
			},
		},
	}
	a.writeSSEEvent("message_start", msgStart, out)
}

func (a *anthropicToGCPVertexAITranslator) ensureBlock(blockType string, out *[]byte) {
	if a.blockOpen && a.blockType == blockType {
		return
	}
	a.closeBlock(out)
	contentBlock := map[string]any{"type": blockType}
	switch blockType {
	case "text":
		contentBlock["text"] = ""
	case "thinking":
		contentBlock["thinking"] = ""
	}
	a.writeSSEEvent("content_block_start", map[string]any{
		"type":          "content_block_start",
		"index":         a.blockIndex,
		"content_block": contentBlock,
	}, out)
	a.blockOpen = true
	a.blockType = blockType
}

func (a *anthropicToGCPVertexAITranslator) closeBlock(out *[]byte) {
	if !a.blockOpen {
		return
	}
	a.writeSSEEvent("content_block_stop", map[string]any{
		"type":  "content_block_stop",
		"index": a.blockIndex,
	}, out)
	a.blockOpen = false
	a.blockIndex++
}

func (a *anthropicToGCPVertexAITranslator) finalizeAnthropicSSE(out *[]byte) {
	if !a.messageStartSent {
		// No chunk parsed; a valid event sequence still keeps clients from hanging.
		a.responseID = "msg_" + uuid.NewString()
		a.emitMessageStart(out)
	}
	a.closeBlock(out)
	stopReason := geminiFinishReasonToAnthropicStopReason(a.finishReason, a.sawToolUse)
	usage := map[string]any{"output_tokens": 0}
	if a.streamUsage != nil {
		usage["output_tokens"] = int(a.streamUsage.CandidatesTokenCount + a.streamUsage.ThoughtsTokenCount)
		// promptTokenCount only arrives in the final chunk.
		uncached, cached := geminiPromptTokens(a.streamUsage)
		usage["input_tokens"] = int(uncached)
		if cached > 0 {
			usage["cache_read_input_tokens"] = int(cached)
		}
	}
	a.writeSSEEvent("message_delta", map[string]any{
		"type": "message_delta",
		"delta": map[string]any{
			"stop_reason":   string(stopReason),
			"stop_sequence": nil,
		},
		"usage": usage,
	}, out)
	a.writeSSEEvent("message_stop", map[string]any{
		"type": "message_stop",
	}, out)
}

func (a *anthropicToGCPVertexAITranslator) writeSSEEvent(eventType string, data any, out *[]byte) {
	jsonData, err := json.Marshal(data)
	if err != nil {
		return
	}
	*out = append(*out, sseEventPrefixSpace...)
	*out = append(*out, eventType...)
	*out = append(*out, '\n')
	*out = append(*out, sseDataPrefixSpace...)
	*out = append(*out, jsonData...)
	*out = append(*out, '\n', '\n')
}

func recordAnthropicStreamChunks(span tracingapi.MessageSpan, body []byte) {
	if span == nil {
		return
	}
	for len(body) > 0 {
		event, rest, _ := bytes.Cut(body, []byte("\n\n"))
		body = rest
		_, data, ok := bytes.Cut(event, sseDataPrefixSpace)
		if !ok {
			continue
		}
		var chunk anthropicschema.MessagesStreamChunk
		if err := json.Unmarshal(data, &chunk); err == nil {
			span.RecordResponseChunk(&chunk)
		}
	}
}

// ResponseError implements [AnthropicMessagesTranslator.ResponseError].
func (a *anthropicToGCPVertexAITranslator) ResponseError(respHeaders map[string]string, body io.Reader) (
	newHeaders []internalapi.Header, mutatedBody []byte, err error,
) {
	buf, err := io.ReadAll(body)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read error body: %w", err)
	}
	statusCode := respHeaders[statusHeaderName]
	errorMessage := string(buf)
	if v, ok := respHeaders[contentTypeHeaderName]; ok && strings.Contains(v, jsonContentType) {
		var gcpError gcpVertexAIError
		if unmarshalErr := json.Unmarshal(buf, &gcpError); unmarshalErr == nil && gcpError.Error.Message != "" {
			errorMessage = gcpError.Error.Message
		}
	}
	anthropicError := anthropicschema.ErrorResponse{
		Type: "error",
		Error: anthropicschema.ErrorResponseMessage{
			Type:    a.httpStatusToAnthropicErrorType(statusCode),
			Message: errorMessage,
		},
	}
	mutatedBody, err = json.Marshal(anthropicError)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to marshal error body: %w", err)
	}
	newHeaders = []internalapi.Header{
		{contentTypeHeaderName, jsonContentType},
		{contentLengthHeaderName, strconv.Itoa(len(mutatedBody))},
	}
	return
}

func (a *anthropicToGCPVertexAITranslator) httpStatusToAnthropicErrorType(statusCode string) string {
	switch statusCode {
	case "400":
		return "invalid_request_error"
	case "401":
		return "authentication_error"
	case "403":
		return "permission_error"
	case "404":
		return "not_found_error"
	case "429":
		return "rate_limit_error"
	case "500":
		return "internal_server_error"
	case "503":
		return "service_unavailable_error"
	default:
		return "internal_server_error"
	}
}
