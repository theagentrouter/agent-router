// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"cmp"
	"encoding/base64"
	"fmt"
	"maps"
	"mime"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/google/uuid"
	"google.golang.org/genai"

	"github.com/envoyproxy/ai-gateway/internal/apischema/openai"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

const (
	gcpModelPublisherGoogle        = "google"
	gcpModelPublisherAnthropic     = "anthropic"
	gcpMethodGenerateContent       = "generateContent"
	gcpMethodStreamGenerateContent = "streamGenerateContent"
	gcpMethodCountTokens           = "countTokens"
	gcpMethodRawPredict            = "rawPredict"

	// gcpEndpointResourcePrefix marks a model as a Vertex AI endpoint resource, such as a tuned model deployed to an endpoint.
	gcpEndpointResourcePrefix = "endpoints/"
	// gcpEndpointFeatureModel is the model name used to decide which request features to enable for an endpoint
	// resource, since an endpoint ID does not say which model it serves.
	gcpEndpointFeatureModel = "gemini-3-flash"
)

// dummyThoughtSignature is Google's documented compatibility escape for clients that cannot echo
// back a thought_signature on function-call parts in multi-turn requests, see
// https://ai.google.dev/gemini-api/docs/thought-signatures.
var dummyThoughtSignature = []byte("skip_thought_signature_validator")

// geminiResponseMode represents the type of response mode for Gemini requests
type geminiResponseMode string

const (
	responseModeNone  geminiResponseMode = "NONE"
	responseModeText  geminiResponseMode = "TEXT"
	responseModeJSON  geminiResponseMode = "JSON"
	responseModeEnum  geminiResponseMode = "ENUM"
	responseModeRegex geminiResponseMode = "REGEX"
)

// -------------------------------------------------------------
// Request Conversion Helper for OpenAI to GCP Gemini Translator
// -------------------------------------------------------------.

// openAIMessagesToGeminiContents converts OpenAI messages to Gemini Contents and SystemInstruction.
func openAIMessagesToGeminiContents(messages []openai.ChatCompletionMessageParamUnion, requestModel internalapi.RequestModel) ([]genai.Content, *genai.Content, error) {
	var gcpContents []genai.Content
	var systemInstruction *genai.Content
	knownToolCalls := make(map[string]string)
	var gcpParts []*genai.Part
	// hasToolResult is true when gcpParts holds at least one functionResponse part.
	hasToolResult := false
	flushUserParts := func() {
		if len(gcpParts) > 0 {
			gcpContents = append(gcpContents, genai.Content{Role: genai.RoleUser, Parts: gcpParts})
			gcpParts = nil
		}
		hasToolResult = false
	}

	for _, msgUnion := range messages {
		switch {
		case msgUnion.OfDeveloper != nil:
			msg := msgUnion.OfDeveloper
			inst, err := developerMsgToGeminiParts(*msg)
			if err != nil {
				return nil, nil, fmt.Errorf("invalid developer message: %w", err)
			}
			if len(inst) != 0 {
				if systemInstruction == nil {
					systemInstruction = &genai.Content{}
				}
				systemInstruction.Parts = append(systemInstruction.Parts, inst...)
			}
		case msgUnion.OfSystem != nil:
			msg := msgUnion.OfSystem
			devMsg := systemMsgToDeveloperMsg(*msg)
			inst, err := developerMsgToGeminiParts(devMsg)
			if err != nil {
				return nil, nil, fmt.Errorf("invalid system message: %w", err)
			}
			if len(inst) != 0 {
				if systemInstruction == nil {
					systemInstruction = &genai.Content{}
				}
				systemInstruction.Parts = append(systemInstruction.Parts, inst...)
			}
		case msgUnion.OfUser != nil:
			msg := msgUnion.OfUser
			parts, err := userMsgToGeminiParts(*msg, requestModel)
			if err != nil {
				return nil, nil, fmt.Errorf("invalid user message: %w", err)
			}
			// Gemini rejects a user turn in which a functionResponse part is followed by other
			// parts ("Requests ending with a model turn are not supported."), so tool results
			// followed by a user message are sent as two consecutive user turns, keeping message order.
			if hasToolResult && len(parts) > 0 {
				flushUserParts()
			}
			gcpParts = append(gcpParts, parts...)
		case msgUnion.OfTool != nil:
			msg := msgUnion.OfTool
			part, err := toolMsgToGeminiParts(*msg, knownToolCalls)
			if err != nil {
				return nil, nil, fmt.Errorf("invalid tool message: %w", err)
			}
			gcpParts = append(gcpParts, part)
			hasToolResult = true
		case msgUnion.OfAssistant != nil:
			// Flush any accumulated user/tool parts before assistant.
			flushUserParts()
			msg := msgUnion.OfAssistant
			assistantParts, toolCalls, err := assistantMsgToGeminiParts(msg)
			if err != nil {
				return nil, nil, fmt.Errorf("invalid assistant message: %w", err)
			}
			maps.Copy(knownToolCalls, toolCalls)
			gcpContents = append(gcpContents, genai.Content{Role: genai.RoleModel, Parts: assistantParts})
		default:
			return nil, nil, fmt.Errorf("%w: invalid role in message", internalapi.ErrInvalidRequestBody)
		}
	}

	// If there are any remaining parts after processing all messages, add them as user content.
	flushUserParts()
	return gcpContents, systemInstruction, nil
}

// mapDetailMediaResolution converts OpenAI image detail levels to Gemini media resolution levels.
// Returns MediaResolutionUnspecified for "auto" detail level, which indicates the caller should not
// set any specific resolution and let Gemini use its default behavior.
func mapDetailMediaResolution(detail openai.ChatCompletionContentPartImageImageURLDetail) (genai.PartMediaResolutionLevel, error) {
	switch detail {
	case openai.ChatCompletionContentPartImageImageURLDetailLow:
		return genai.PartMediaResolutionLevelMediaResolutionLow, nil
	case openai.ChatCompletionContentPartImageImageURLDetailMedium:
		return genai.PartMediaResolutionLevelMediaResolutionMedium, nil
	case openai.ChatCompletionContentPartImageImageURLDetailHigh:
		return genai.PartMediaResolutionLevelMediaResolutionHigh, nil
	case openai.ChatCompletionContentPartImageImageURLDetailAuto:
		// Return unspecified to indicate no specific resolution should be set
		return genai.PartMediaResolutionLevelMediaResolutionUnspecified, nil
	default:
		return "", fmt.Errorf("%w: unsupported detail level: %q (supported: low, medium, high, auto)", internalapi.ErrInvalidRequestBody, detail)
	}
}

// developerMsgToGeminiParts converts OpenAI developer message to Gemini Content.
func developerMsgToGeminiParts(msg openai.ChatCompletionDeveloperMessageParam) ([]*genai.Part, error) {
	var parts []*genai.Part

	switch contentValue := msg.Content.Value.(type) {
	case string:
		if contentValue != "" {
			parts = append(parts, genai.NewPartFromText(contentValue))
		}
	case []openai.ChatCompletionContentPartTextParam:
		if len(contentValue) > 0 {
			for _, textParam := range contentValue {
				if textParam.Text != "" {
					parts = append(parts, genai.NewPartFromText(textParam.Text))
				}
			}
		}
	default:
		return nil, fmt.Errorf("%w: message 'content' must be a string or an array", internalapi.ErrInvalidRequestBody)

	}
	return parts, nil
}

// userMsgToGeminiParts converts OpenAI user message to Gemini Parts.
func userMsgToGeminiParts(msg openai.ChatCompletionUserMessageParam, requestModel internalapi.RequestModel) ([]*genai.Part, error) {
	var parts []*genai.Part
	switch contentValue := msg.Content.Value.(type) {
	case string:
		if contentValue != "" {
			parts = append(parts, genai.NewPartFromText(contentValue))
		}
	case []openai.ChatCompletionContentPartUserUnionParam:
		for _, content := range contentValue {
			switch {
			case content.OfText != nil:
				parts = append(parts, genai.NewPartFromText(content.OfText.Text))
			case content.OfImageURL != nil:
				imgURL := content.OfImageURL.ImageURL.URL
				if imgURL == "" {
					// If image URL is empty, we skip it.
					continue
				}

				parsedURL, err := url.Parse(imgURL)
				if err != nil {
					return nil, fmt.Errorf("%w: invalid image URL", internalapi.ErrInvalidRequestBody)
				}

				var p *genai.Part
				if parsedURL.Scheme == "data" {
					mimeType, imgBytes, parseErr := parseDataURI(imgURL)
					if parseErr != nil {
						return nil, fmt.Errorf("%w: invalid image data URI", internalapi.ErrInvalidRequestBody)
					}
					p = genai.NewPartFromBytes(imgBytes, mimeType)
				} else {
					// Identify mimeType based in image url.
					mimeType := mimeTypeImageJPEG // Default to jpeg if unknown.
					if mt := mime.TypeByExtension(path.Ext(imgURL)); mt != "" {
						mimeType = mt
					}
					p = genai.NewPartFromURI(imgURL, mimeType)
				}

				// Handle media resolution for both data URI and regular URL cases
				if content.OfImageURL.ImageURL.Detail != "" && mediaResolutionAvailable(requestModel) {
					mediaResolution, err := mapDetailMediaResolution(content.OfImageURL.ImageURL.Detail)
					if err != nil {
						return nil, fmt.Errorf("%w: invalid detail", internalapi.ErrInvalidRequestBody)
					}
					// Always set MediaResolution when Detail is specified
					p.MediaResolution = &genai.PartMediaResolution{
						Level: mediaResolution,
					}
				}
				parts = append(parts, p)
			case content.OfInputAudio != nil:
				audio := content.OfInputAudio.InputAudio
				if audio.Data == "" {
					return nil, fmt.Errorf("%w: audio content must provide data", internalapi.ErrInvalidRequestBody)
				}
				var mimeType string
				switch audio.Format {
				case openai.ChatCompletionContentPartInputAudioInputAudioFormatWAV:
					mimeType = mimeTypeAudioWAV
				case openai.ChatCompletionContentPartInputAudioInputAudioFormatMP3:
					mimeType = mimeTypeAudioMP3
				default:
					return nil, fmt.Errorf("%w: unsupported audio format: %q", internalapi.ErrInvalidRequestBody, audio.Format)
				}
				audioBytes, err := base64.StdEncoding.DecodeString(audio.Data)
				if err != nil {
					return nil, fmt.Errorf("%w: invalid audio data encoding: %w", internalapi.ErrInvalidRequestBody, err)
				}
				parts = append(parts, genai.NewPartFromBytes(audioBytes, mimeType))
			case content.OfFile != nil:
				file := content.OfFile.File
				if file.FileID != "" {
					return nil, fmt.Errorf("%w: file_id is not supported yet", internalapi.ErrInvalidRequestBody)
				}
				if file.FileData == "" {
					return nil, fmt.Errorf("%w: file content must provide file_data", internalapi.ErrInvalidRequestBody)
				}
				mimeType, fileBytes, err := parseDataURI(file.FileData)
				if err != nil {
					return nil, fmt.Errorf("%w: invalid file data URI: %w", internalapi.ErrInvalidRequestBody, err)
				}
				if mimeType == "" {
					return nil, fmt.Errorf("%w: file data URI must specify a MIME type", internalapi.ErrInvalidRequestBody)
				}
				parts = append(parts, genai.NewPartFromBytes(fileBytes, mimeType))
			}
		}
	default:
		return nil, fmt.Errorf("%w: message 'content' must be a string or an array", internalapi.ErrInvalidRequestBody)
	}
	return parts, nil
}

// toolMsgToGeminiParts converts OpenAI tool message to Gemini Parts.
func toolMsgToGeminiParts(msg openai.ChatCompletionToolMessageParam, knownToolCalls map[string]string) (*genai.Part, error) {
	var part *genai.Part
	name := knownToolCalls[msg.ToolCallID]
	funcResponse := ""
	switch contentValue := msg.Content.Value.(type) {
	case string:
		funcResponse = contentValue
	case []openai.ChatCompletionContentPartTextParam:
		for _, textParam := range contentValue {
			if textParam.Text != "" {
				funcResponse += textParam.Text
			}
		}
	default:
		return nil, fmt.Errorf("%w: message 'content' must be a string or an array", internalapi.ErrInvalidRequestBody)
	}

	part = genai.NewPartFromFunctionResponse(name, map[string]any{"output": funcResponse})
	return part, nil
}

// assistantMsgToGeminiParts converts OpenAI assistant message to Gemini Parts and known tool calls.
func assistantMsgToGeminiParts(msg *openai.ChatCompletionAssistantMessageParam) ([]*genai.Part, map[string]string, error) {
	var parts []*genai.Part
	var thoughtSignature []byte // Collect signature from thinking content

	// First pass: scan content to find thinking signature
	if v, ok := msg.Content.Value.([]openai.ChatCompletionAssistantMessageParamContent); ok {
		for _, contPart := range v {
			if contPart.Type == openai.ChatCompletionAssistantMessageParamContentTypeThinking {
				if contPart.Signature != nil && *contPart.Signature != "" {
					// Decode base64 signature
					sigBytes, err := base64.StdEncoding.DecodeString(*contPart.Signature)
					if err != nil {
						return nil, nil, fmt.Errorf("failed to decode thought signature: %w", err)
					}
					thoughtSignature = sigBytes
					break // Only use first signature
				}
			}
		}
	}

	// Fall back to the first non-empty signature echoed back via thinking_blocks (see
	// https://docs.litellm.ai/docs/reasoning_content) when no content-part signature was found.
	if thoughtSignature == nil {
		for _, block := range msg.ThinkingBlocks {
			if block.Signature != "" {
				sigBytes, err := base64.StdEncoding.DecodeString(block.Signature)
				if err != nil {
					return nil, nil, fmt.Errorf("failed to decode thought signature: %w", err)
				}
				thoughtSignature = sigBytes
				break // Only use first signature.
			}
		}
	}

	// Handle tool calls in the assistant message.
	knownToolCalls := make(map[string]string)
	for i, toolCall := range msg.ToolCalls {
		if toolCall.ID == nil {
			return nil, nil, fmt.Errorf("%w: tool_call at index %d is missing required field 'id'", internalapi.ErrInvalidRequestBody, i)
		}
		knownToolCalls[*toolCall.ID] = toolCall.Function.Name
		var parsedArgs map[string]any
		if err := json.Unmarshal([]byte(toolCall.Function.Arguments), &parsedArgs); err != nil {
			return nil, nil, fmt.Errorf("%w: function arguments must be valid JSON", internalapi.ErrInvalidRequestBody)
		}

		funcCallPart := genai.NewPartFromFunctionCall(toolCall.Function.Name, parsedArgs)

		// According to https://ai.google.dev/gemini-api/docs/thought-signatures, if the model generates parallel function calls in a response, the thought_signature is attached only to the first functionCall part. Subsequent  functionCall parts in the same response will not contain a signature.
		if i == 0 {
			if thoughtSignature != nil {
				funcCallPart.ThoughtSignature = thoughtSignature
			} else {
				// No signature was echoed back by the client at all (e.g. an OpenAI-schema client
				// that doesn't round-trip thinking_blocks). Gemini 3.x rejects function calls in
				// multi-turn requests that are missing a thought_signature, so fall back to
				// Google's documented compatibility escape.
				funcCallPart.ThoughtSignature = dummyThoughtSignature
			}
		}

		parts = append(parts, funcCallPart)
	}

	// Handle content in the assistant message.
	switch v := msg.Content.Value.(type) {
	case string:
		if v != "" {
			parts = append(parts, genai.NewPartFromText(v))
		}
	case []openai.ChatCompletionAssistantMessageParamContent:
		for _, contPart := range v {
			switch contPart.Type {
			case openai.ChatCompletionAssistantMessageParamContentTypeText:
				if contPart.Text != nil && *contPart.Text != "" {
					parts = append(parts, genai.NewPartFromText(*contPart.Text))
				}
			case openai.ChatCompletionAssistantMessageParamContentTypeThinking:
				if contPart.Text != nil && *contPart.Text != "" {
					thoughtPart := genai.NewPartFromText(*contPart.Text)
					thoughtPart.Thought = true

					// Only attach signature to thought part if there are NO tool calls
					if len(msg.ToolCalls) == 0 && contPart.Signature != nil && *contPart.Signature != "" {
						sigBytes, err := base64.StdEncoding.DecodeString(*contPart.Signature)
						if err != nil {
							return nil, nil, fmt.Errorf("failed to decode thought signature: %w", err)
						}
						thoughtPart.ThoughtSignature = sigBytes
					}

					parts = append(parts, thoughtPart)
				}
			case openai.ChatCompletionAssistantMessageParamContentTypeRefusal:
				// Refusal messages are currently ignored in this implementation.
			default:
				return nil, nil, fmt.Errorf("%w: unsupported content type in assistant message: %s", internalapi.ErrInvalidRequestBody, contPart.Type)
			}
		}
	case nil:
		// No content provided, this is valid.
	default:
		return nil, nil, fmt.Errorf("%w: message 'content' must be a string or an array", internalapi.ErrInvalidRequestBody)
	}

	return parts, knownToolCalls, nil
}

// openAIToolsToGeminiTools converts OpenAI tools to Gemini tools.
// This function combines all the openai tools into a single Gemini Tool as distinct function declarations.
// This is mainly done because some Gemini models do not support multiple tools in a single request.
// This behavior might need to change in future based on model capabilities.
// Example Input
// [
//
//	{
//	  "type": "function",
//	  "function": {
//	    "name": "add",
//	    "description": "Add two numbers",
//	    "parameters": {
//	      "properties": {
//	        "a": {
//	          "type": "integer"
//	        },
//	        "b": {
//	          "type": "integer"
//	        }
//	      },
//	      "required": [
//	        "a",
//	        "b"
//	      ],
//	      "type": "object"
//	    }
//	  }
//	}
//
// ]
//
// Example Output
// [
//
//	{
//	  "functionDeclarations": [
//	    {
//	      "description": "Add two numbers",
//	      "name": "add",
//	      "parametersJsonSchema": {
//	        "properties": {
//	          "a": {
//	            "type": "integer"
//	          },
//	          "b": {
//	            "type": "integer"
//	          }
//	        },
//	        "required": [
//	          "a",
//	          "b"
//	        ],
//	        "type": "object"
//	      }
//	    }
//	  ]
//	}
//
// ].
func openAIToolsToGeminiTools(openaiTools []openai.Tool) ([]genai.Tool, error) {
	if len(openaiTools) == 0 {
		return nil, nil
	}

	var genaiTools []genai.Tool

	var functionDecls []*genai.FunctionDeclaration

	for _, tool := range openaiTools {
		switch tool.Type {
		case openai.ToolTypeFunction:
			if tool.Function != nil {

				functionDecl := &genai.FunctionDeclaration{
					Name:        tool.Function.Name,
					Description: tool.Function.Description,
				}

				functionDecl.ParametersJsonSchema = tool.Function.Parameters
				functionDecls = append(functionDecls, functionDecl)
			}
		case openai.ToolTypeImageGeneration:
			return nil, fmt.Errorf("%w: tool-type image generation not supported yet", internalapi.ErrInvalidRequestBody)
		case openai.ToolTypeEnterpriseWebSearch:
			genaiTools = append(genaiTools, genai.Tool{
				EnterpriseWebSearch: &genai.EnterpriseWebSearch{},
			})
		case openai.ToolTypeGoogleSearch:
			gs := &genai.GoogleSearch{}
			if tool.GoogleSearch != nil {
				gs.ExcludeDomains = tool.GoogleSearch.ExcludeDomains
				if tool.GoogleSearch.BlockingConfidence != "" {
					gs.BlockingConfidence = genai.PhishBlockThreshold(tool.GoogleSearch.BlockingConfidence)
				}
				if tool.GoogleSearch.TimeRangeFilter != nil {
					gs.TimeRangeFilter = openAITimeRangeFilterToGemini(tool.GoogleSearch.TimeRangeFilter)
				}
			}
			genaiTools = append(genaiTools, genai.Tool{
				GoogleSearch: gs,
			})
		default:
			return nil, fmt.Errorf("%w: unsupported tool type: %s", internalapi.ErrInvalidRequestBody, tool.Type)
		}
	}
	// Only return nil if there are no tools at all (neither function declarations nor other tools)
	if len(functionDecls) == 0 && len(genaiTools) == 0 {
		return nil, nil
	}

	// Only append function declarations if there are any
	if len(functionDecls) > 0 {
		genaiTools = append(genaiTools, genai.Tool{
			FunctionDeclarations: functionDecls,
		})
	}

	return genaiTools, nil
}

func openAITimeRangeFilterToGemini(filter *openai.GCPTimeRangeFilter) *genai.Interval {
	if filter == nil {
		return nil
	}
	interval := &genai.Interval{}
	if filter.StartTime != "" {
		if t, err := time.Parse(time.RFC3339, filter.StartTime); err == nil {
			interval.StartTime = t
		}
	}
	if filter.EndTime != "" {
		if t, err := time.Parse(time.RFC3339, filter.EndTime); err == nil {
			interval.EndTime = t
		}
	}
	return interval
}

// openAIToolChoiceToGeminiToolConfig converts OpenAI tool_choice to Gemini ToolConfig.
// Example Input
//
//	{
//	 "type": "function",
//	 "function": {
//	   "name": "myfunc"
//	 }
//	}
//
// Example Output
//
//	{
//	 "functionCallingConfig": {
//	   "mode": "ANY",
//	   "allowedFunctionNames": [
//	     "myfunc"
//	   ]
//	 }
//	}
func openAIToolChoiceToGeminiToolConfig(toolChoice *openai.ChatCompletionToolChoiceUnion) (*genai.ToolConfig, error) {
	if toolChoice == nil {
		return nil, nil
	}
	switch tc := toolChoice.Value.(type) {
	case string:
		switch tc {
		case "auto":
			return &genai.ToolConfig{FunctionCallingConfig: &genai.FunctionCallingConfig{Mode: genai.FunctionCallingConfigModeAuto}}, nil
		case "none":
			return &genai.ToolConfig{FunctionCallingConfig: &genai.FunctionCallingConfig{Mode: genai.FunctionCallingConfigModeNone}}, nil
		case "required":
			return &genai.ToolConfig{FunctionCallingConfig: &genai.FunctionCallingConfig{Mode: genai.FunctionCallingConfigModeAny}}, nil
		default:
			return nil, fmt.Errorf("%w: unsupported tool_choice value '%s'", internalapi.ErrInvalidRequestBody, tc)
		}
	case openai.ChatCompletionNamedToolChoice:
		return &genai.ToolConfig{
			FunctionCallingConfig: &genai.FunctionCallingConfig{
				Mode:                 genai.FunctionCallingConfigModeAny,
				AllowedFunctionNames: []string{tc.Function.Name},
			},
			RetrievalConfig: nil,
		}, nil
	default:
		return nil, fmt.Errorf("%w: tool_choice type not supported", internalapi.ErrInvalidRequestBody)
	}
}

// ------------------------------------------------------------
// Gemini Version-Specific Feature Availability Functions
// ------------------------------------------------------------
//
// These functions implement version-specific feature gating for Gemini models
// to prevent potential breaking existing codes when using newer features with older model versions.
//
// Check and Update these functions when new Gemini model versions are released
// and their feature support changes.

// geminiVersionPattern captures the major version that follows "gemini-" in a model name,
// e.g. 3 in "gemini-3.1-pro-preview" and 4 in "publishers/google/models/gemini-4-neon".
var geminiVersionPattern = regexp.MustCompile(`gemini-(\d+)`)

// geminiMajorVersion returns the major version of a Gemini model name, or 0 when the name has no
// "gemini-<number>" part (e.g. "gemini-pro", "gemini-embedding-001").
func geminiMajorVersion(requestModel internalapi.RequestModel) int {
	m := geminiVersionPattern.FindStringSubmatch(strings.ToLower(requestModel))
	if m == nil {
		return 0
	}
	v, err := strconv.Atoi(m[1])
	if err != nil {
		return 0
	}
	return v
}

// mediaResolutionAvailable checks if the model supports media resolution settings.
// Gemini 3 and later models support this feature for controlling image/video quality.
// https://ai.google.dev/gemini-api/docs/media-resolution
func mediaResolutionAvailable(requestModel internalapi.RequestModel) bool {
	return geminiMajorVersion(requestModel) >= 3
}

// reasoningEffortAvailable checks if the model supports reasoning effort.
// Gemini 3 and later models support this feature (as thinking_level) for controlling reasoning depth.
// https://ai.google.dev/gemini-api/docs/thinking#thinking-levels
func reasoningEffortAvailable(requestModel internalapi.RequestModel) bool {
	return geminiMajorVersion(requestModel) >= 3
}

// isGeminiFlashModel checks if the model is a Gemini Flash model.
func isGeminiFlashModel(model internalapi.RequestModel) bool {
	return strings.Contains(strings.ToLower(model), "flash")
}

// supportsMediumThinkingLevel reports whether the model accepts the "medium" thinking level.
// Gemini 3 Pro only lists "low" and "high", and Gemini 3.1 Flash-Lite Image only "minimal" and "high";
// Flash and Gemini 3.1 Pro also list "medium".
// https://ai.google.dev/gemini-api/docs/thinking#thinking-levels
func supportsMediumThinkingLevel(model internalapi.RequestModel) bool {
	m := strings.ToLower(model)
	return !strings.Contains(m, "gemini-3-pro") && !strings.Contains(m, "flash-lite-image")
}

// mapReasoningEffortToThinkingLevel converts OpenAI reasoning effort levels to Gemini thinking levels.
// The mapping depends on the model type:
// - "none" or "minimal" → ThinkingLevelMinimal (Gemini Flash only)
// - "low" → ThinkingLevelLow
// - "medium" → ThinkingLevelMedium, except ThinkingLevelHigh for Gemini 3 Pro and 3.1 Flash-Lite Image, which have no medium level
// - "high" → ThinkingLevelHigh (every Gemini 3 model; it is the Pro default)
// - "xhigh" → ThinkingLevelXhigh (documented for Gemini 4 Neon and Hydrogen)
// https://docs.cloud.google.com/vertex-ai/generative-ai/docs/start/get-started-with-gemini-3#openai-example
func mapReasoningEffortToThinkingLevel(reasonEffort openai.ReasoningEffort, model internalapi.RequestModel) (genai.ThinkingLevel, error) {
	isFlash := isGeminiFlashModel(model)

	switch reasonEffort {
	case openai.ReasoningEffortNone, openai.ReasoningEffortMinimal:
		if !isFlash {
			return "", fmt.Errorf("%w: reasoning effort '%s' is only supported for Gemini Flash models", internalapi.ErrInvalidRequestBody, reasonEffort)
		}
		return genai.ThinkingLevelMinimal, nil
	case openai.ReasoningEffortLow:
		return genai.ThinkingLevelLow, nil
	case openai.ReasoningEffortMedium:
		if supportsMediumThinkingLevel(model) {
			return genai.ThinkingLevelMedium, nil
		}
		return genai.ThinkingLevelHigh, nil
	case openai.ReasoningEffortHigh:
		return genai.ThinkingLevelHigh, nil
	case openai.ReasoningEffortXhigh:
		return genai.ThinkingLevelXhigh, nil
	default:
		return "", fmt.Errorf("%w: unsupported reasoning effort level: %q (supported: none, minimal, low, medium, high, xhigh)", internalapi.ErrInvalidRequestBody, reasonEffort)
	}
}

// openAIReqToGeminiGenerationConfig converts OpenAI request to Gemini GenerationConfig.
func openAIReqToGeminiGenerationConfig(openAIReq *openai.ChatCompletionRequest, requestModel internalapi.RequestModel) (*genai.GenerationConfig, geminiResponseMode, error) {
	responseMode := responseModeNone
	gc := &genai.GenerationConfig{}
	if openAIReq.Temperature != nil {
		f := float32(*openAIReq.Temperature)
		gc.Temperature = &f
	}
	if openAIReq.TopP != nil {
		f := float32(*openAIReq.TopP)
		gc.TopP = &f
	}

	if openAIReq.Seed != nil {
		seed := int32(*openAIReq.Seed) // nolint:gosec
		gc.Seed = &seed
	}

	if openAIReq.TopLogProbs != nil {
		logProbs := int32(*openAIReq.TopLogProbs) // nolint:gosec
		gc.Logprobs = &logProbs
	}

	if openAIReq.LogProbs != nil {
		gc.ResponseLogprobs = *openAIReq.LogProbs
	}

	formatSpecifiedCount := 0

	if openAIReq.ResponseFormat != nil {
		formatSpecifiedCount++
		switch {
		case openAIReq.ResponseFormat.OfText != nil:
			responseMode = responseModeText
			gc.ResponseMIMEType = mimeTypeTextPlain
		case openAIReq.ResponseFormat.OfJSONObject != nil:
			responseMode = responseModeJSON
			gc.ResponseMIMEType = mimeTypeApplicationJSON
		case openAIReq.ResponseFormat.OfJSONSchema != nil:
			gc.ResponseMIMEType = mimeTypeApplicationJSON
			var schemaMap map[string]any
			if err := json.Unmarshal([]byte(openAIReq.ResponseFormat.OfJSONSchema.JSONSchema.Schema), &schemaMap); err != nil {
				return nil, responseMode, fmt.Errorf("%w: invalid json schema", internalapi.ErrInvalidRequestBody)
			}

			responseMode = responseModeJSON

			gc.ResponseJsonSchema = schemaMap
		}
	}

	// structured_outputs (vLLM v0.12.0+) supersedes the deprecated top-level guided_* fields.
	// Resolve the effective values, preferring structured_outputs when present. Reject the
	// sub-fields that have no Gemini equivalent.
	guidedChoice, guidedRegex, guidedJSON := openAIReq.GuidedChoice, openAIReq.GuidedRegex, openAIReq.GuidedJSON
	if so := openAIReq.StructuredOutputs; so != nil {
		if so.Grammar != "" || len(so.StructuralTag) > 0 || so.WhitespacePattern != "" {
			return nil, responseMode, fmt.Errorf("%w: structured_outputs grammar/structural_tag/whitespace_pattern are not supported on GCP/Gemini", internalapi.ErrInvalidRequestBody)
		}
		if so.Choice != nil {
			guidedChoice = so.Choice
		}
		if so.Regex != "" {
			guidedRegex = so.Regex
		}
		if len(so.JSON) > 0 {
			guidedJSON = so.JSON
		}
	}

	if guidedChoice != nil {
		formatSpecifiedCount++
		if existSchema := gc.ResponseSchema != nil || gc.ResponseJsonSchema != nil; existSchema {
			return nil, responseMode, fmt.Errorf("%w: duplicate json schema specifications", internalapi.ErrInvalidRequestBody)
		}

		responseMode = responseModeEnum
		gc.ResponseMIMEType = mimeTypeApplicationEnum
		gc.ResponseSchema = &genai.Schema{Type: "STRING", Enum: guidedChoice}
	}
	if guidedRegex != "" {
		formatSpecifiedCount++
		if existSchema := gc.ResponseSchema != nil || gc.ResponseJsonSchema != nil; existSchema {
			return nil, responseMode, fmt.Errorf("%w: duplicate json schema specifications", internalapi.ErrInvalidRequestBody)
		}
		responseMode = responseModeRegex
		gc.ResponseMIMEType = mimeTypeApplicationJSON
		gc.ResponseSchema = &genai.Schema{Type: "STRING", Pattern: guidedRegex}
	}
	if guidedJSON != nil {
		formatSpecifiedCount++
		if existSchema := gc.ResponseSchema != nil || gc.ResponseJsonSchema != nil; existSchema {
			return nil, responseMode, fmt.Errorf("%w: duplicate json schema specifications", internalapi.ErrInvalidRequestBody)
		}
		responseMode = responseModeJSON

		gc.ResponseMIMEType = mimeTypeApplicationJSON
		gc.ResponseJsonSchema = guidedJSON
	}
	if openAIReq.ReasoningEffort != "" && reasoningEffortAvailable(requestModel) {
		thinkLevel, err := mapReasoningEffortToThinkingLevel(openAIReq.ReasoningEffort, requestModel)
		if err != nil {
			return nil, responseMode, fmt.Errorf("invalid reasoning effort: %w", err)
		}
		gc.ThinkingConfig = &genai.ThinkingConfig{
			ThinkingLevel: thinkLevel,
		}
	}

	// ResponseFormat and guidedJSON/guidedChoice/guidedRegex are mutually exclusive.
	// Verify only one is specified.
	if formatSpecifiedCount > 1 {
		return nil, responseMode, fmt.Errorf("%w: only one of responseFormat, guidedChoice, guidedRegex, guidedJSON can be specified", internalapi.ErrInvalidRequestBody)
	}

	if openAIReq.N != nil {
		gc.CandidateCount = int32(*openAIReq.N) // nolint:gosec
	}

	maxTokens := cmp.Or(openAIReq.MaxCompletionTokens, openAIReq.MaxTokens)
	if maxTokens != nil {
		gc.MaxOutputTokens = int32(*maxTokens) // nolint:gosec
	}

	if openAIReq.PresencePenalty != nil {
		gc.PresencePenalty = openAIReq.PresencePenalty
	}
	if openAIReq.FrequencyPenalty != nil {
		gc.FrequencyPenalty = openAIReq.FrequencyPenalty
	}
	if openAIReq.Stop.OfString.Valid() {
		gc.StopSequences = []string{openAIReq.Stop.OfString.String()}
	} else if openAIReq.Stop.OfStringArray != nil {
		gc.StopSequences = openAIReq.Stop.OfStringArray
	}
	return gc, responseMode, nil
}

// --------------------------------------------------------------
// Response Conversion Helper for GCP Gemini to OpenAI Translator
// --------------------------------------------------------------.

// geminiCandidatesToOpenAIChoices converts Gemini candidates to OpenAI choices.
func geminiCandidatesToOpenAIChoices(candidates []*genai.Candidate, responseMode geminiResponseMode) ([]openai.ChatCompletionResponseChoice, error) {
	choices := make([]openai.ChatCompletionResponseChoice, 0, len(candidates))

	for idx, candidate := range candidates {
		if candidate == nil {
			continue
		}

		// Create the choice.
		choice := openai.ChatCompletionResponseChoice{
			Index: int64(idx),
		}

		toolCalls := []openai.ChatCompletionMessageToolCallParam{}
		var err error

		if candidate.Content != nil {
			message := openai.ChatCompletionResponseChoiceMessage{
				Role: openai.ChatMessageRoleAssistant,
			}
			// Extract thought summary and text from parts.
			thoughtSummary, content, signature := extractTextAndThoughtSummaryFromGeminiParts(candidate.Content.Parts, responseMode)
			if responseMode == responseModeRegex && content != "" {
				content = decodeGeminiRegexText(content)
			}
			if thoughtSummary != "" {
				message.ReasoningContent = &openai.ReasoningContentUnion{Value: thoughtSummary}
			}
			if signature != "" {
				message.ThinkingBlocks = append(message.ThinkingBlocks, openai.ThinkingBlock{
					Type: "thinking", Thinking: thoughtSummary, Signature: signature,
				})
			}

			if content != "" {
				message.Content = &content
			}

			// Extract tool calls if any.
			var toolCallSignature string
			toolCalls, toolCallSignature, err = extractToolCallsFromGeminiParts(toolCalls, candidate.Content.Parts, json.Marshal)
			if err != nil {
				return nil, fmt.Errorf("error extracting tool calls: %w", err)
			}
			message.ToolCalls = toolCalls

			if toolCallSignature != "" && len(message.ThinkingBlocks) == 0 {
				message.ThinkingBlocks = append(message.ThinkingBlocks, openai.ThinkingBlock{
					Type: "thinking", Signature: toolCallSignature,
				})
			} else if toolCallSignature != "" && len(message.ThinkingBlocks) > 0 {
				message.ThinkingBlocks[0].Signature = toolCallSignature
			}

			// If there's no content but there are tool calls, set content to nil.
			if content == "" && len(toolCalls) > 0 {
				message.Content = nil
			}

			choice.Message = message

		}

		if candidate.SafetyRatings != nil {
			if choice.Message.Role == "" {
				choice.Message.Role = openai.ChatMessageRoleAssistant
			}

			choice.Message.SafetyRatings = candidate.SafetyRatings
		}

		if candidate.GroundingMetadata != nil {
			if choice.Message.Role == "" {
				choice.Message.Role = openai.ChatMessageRoleAssistant
			}

			choice.Message.GroundingMetadata = candidate.GroundingMetadata
		}

		// Handle logprobs if available.
		if candidate.LogprobsResult != nil {
			choice.Logprobs = geminiLogprobsToOpenAILogprobs(*candidate.LogprobsResult)
		}

		choice.FinishReason = geminiFinishReasonToOpenAI(candidate.FinishReason, toolCalls)

		choices = append(choices, choice)
	}

	return choices, nil
}

// Define a type constraint that includes both stream and non-stream tool call slice types.
type toolCallSlice interface {
	[]openai.ChatCompletionMessageToolCallParam | []openai.ChatCompletionChunkChoiceDeltaToolCall
}

// geminiFinishReasonToOpenAI converts Gemini finish reason to OpenAI finish reason.
func geminiFinishReasonToOpenAI[T toolCallSlice](reason genai.FinishReason, toolCalls T) openai.ChatCompletionChoicesFinishReason {
	switch reason {
	case genai.FinishReasonStop:
		if len(toolCalls) > 0 {
			return openai.ChatCompletionChoicesFinishReasonToolCalls
		}
		return openai.ChatCompletionChoicesFinishReasonStop
	case genai.FinishReasonMaxTokens:
		return openai.ChatCompletionChoicesFinishReasonLength
	case genai.FinishReasonSafety, genai.FinishReasonBlocklist, genai.FinishReasonProhibitedContent,
		genai.FinishReasonSPII, genai.FinishReasonImageSafety, genai.FinishReasonImageProhibitedContent:
		return openai.ChatCompletionChoicesFinishReasonContentFilter
	case genai.FinishReasonRecitation, genai.FinishReasonImageRecitation:
		return openai.ChatCompletionChoicesFinishReasonRecitation
	case genai.FinishReasonMalformedFunctionCall:
		return openai.ChatCompletionChoicesFinishReasonMalformedFunctionCall
	case genai.FinishReasonUnexpectedToolCall:
		return openai.ChatCompletionChoicesFinishReasonUnexpectedToolCall
	case genai.FinishReasonLanguage:
		return openai.ChatCompletionChoicesFinishReasonLanguage
	case genai.FinishReasonNoImage:
		return openai.ChatCompletionChoicesFinishReasonNoImage
	case "":
		// For intermediate chunks in a streaming response, the finish reason is an empty string.
		// This is normal behavior and should not be treated as an error.
		return ""
	default:
		return openai.ChatCompletionChoicesFinishReasonError
	}
}

// extractTextAndThoughtSummaryFromGeminiParts extracts thought summary and text from Gemini parts.
func extractTextAndThoughtSummaryFromGeminiParts(parts []*genai.Part, responseMode geminiResponseMode) (string, string, string) {
	var textBuilder strings.Builder
	var thoughtBuilder strings.Builder
	var signatureBuilder strings.Builder

	for _, part := range parts {
		if part != nil && part.Text != "" {
			if part.Thought {
				thoughtBuilder.WriteString(part.Text)
			} else {
				if responseMode == responseModeEnum {
					// GCP's ENUM response mode is expected to return  exactly one of the provided enum values.
					//  However, sometimes, gemini models can emit surrounding whitespace (e.g. ` negative`
					// instead of `negative`), which breaks exact-match consumers. Trim it so the
					// output matches the requested choices verbatim.
					part.Text = strings.TrimSpace(part.Text)
				}
				// ThoughtSignature is only appended with Thought as False
				if part.ThoughtSignature != nil {
					signatureBuilder.WriteString(base64.StdEncoding.EncodeToString(part.ThoughtSignature))
				}
				textBuilder.WriteString(part.Text)
			}
		}
	}
	return thoughtBuilder.String(), textBuilder.String(), signatureBuilder.String()
}

// GCP has no REGEX response mode, so guided_regex is sent as a STRING schema with a pattern and the
// application/json MIME type. Gemini then returns the match as a JSON string literal, e.g. the match
// `He said "hi"` arrives as `"He said \"hi\""`. The functions below turn that literal back into the
// matched text.

// decodeGeminiRegexText decodes the complete text of a non-streaming REGEX response. Text that is not
// a JSON string literal only has one wrapping double-quote removed from each end.
func decodeGeminiRegexText(text string) string {
	var decoded string
	if err := json.Unmarshal([]byte(text), &decoded); err == nil {
		return decoded
	}
	return strings.TrimSuffix(strings.TrimPrefix(text, "\""), "\"")
}

type geminiRegexTextState int

const (
	// geminiRegexTextBeforeString: only whitespace has been seen so far.
	geminiRegexTextBeforeString geminiRegexTextState = iota
	// geminiRegexTextInString: the opening quote has been seen; text is decoded until the closing quote.
	geminiRegexTextInString
	// geminiRegexTextAfterString: the closing quote has been seen; whitespace is dropped, other text is kept as is.
	geminiRegexTextAfterString
	// geminiRegexTextVerbatim: the text did not start with a quote, so it is not a JSON string and is kept as is.
	geminiRegexTextVerbatim
)

// geminiRegexTextDecoder decodes the JSON string literal of a streaming REGEX response chunk by chunk.
// A chunk boundary can fall anywhere, including inside an escape sequence, so an incomplete escape is
// held back until the next chunk completes it. Use one decoder per candidate.
type geminiRegexTextDecoder struct {
	state geminiRegexTextState
	// leadingSpace holds whitespace seen before the first other character; it is emitted only when the
	// text turns out not to be a JSON string.
	leadingSpace strings.Builder
	// escape holds an escape sequence that starts with '\' and is not complete yet.
	escape []byte
}

// decode returns the decoded text of chunk that can be emitted now.
func (d *geminiRegexTextDecoder) decode(chunk string) string {
	var out strings.Builder
	for i := 0; i < len(chunk); i++ {
		c := chunk[i]
		switch d.state {
		case geminiRegexTextBeforeString:
			switch {
			case c == '"':
				d.state = geminiRegexTextInString
			case isJSONWhitespace(c):
				d.leadingSpace.WriteByte(c)
			default:
				d.state = geminiRegexTextVerbatim
				out.WriteString(d.leadingSpace.String())
				out.WriteString(chunk[i:])
				return out.String()
			}
		case geminiRegexTextInString:
			if len(d.escape) > 0 || c == '\\' {
				d.escape = append(d.escape, c)
				d.drainEscape(&out)
				continue
			}
			if c == '"' {
				d.state = geminiRegexTextAfterString
				continue
			}
			out.WriteByte(c)
		case geminiRegexTextAfterString:
			if !isJSONWhitespace(c) {
				out.WriteString(chunk[i:])
				return out.String()
			}
		case geminiRegexTextVerbatim:
			out.WriteString(chunk[i:])
			return out.String()
		}
	}
	return out.String()
}

// flush returns the text held back at the end of the stream: an escape sequence that never completed.
func (d *geminiRegexTextDecoder) flush() string {
	if len(d.escape) == 0 {
		return ""
	}
	text := decodeJSONEscape(d.escape)
	d.escape = nil
	return text
}

// drainEscape writes every complete escape sequence held in d.escape to out.
func (d *geminiRegexTextDecoder) drainEscape(out *strings.Builder) {
	for len(d.escape) > 0 {
		n := jsonEscapeLen(d.escape)
		if n == 0 {
			return
		}
		out.WriteString(decodeJSONEscape(d.escape[:n]))
		rest := d.escape[n:]
		d.escape = nil
		if len(rest) == 0 {
			return
		}
		// jsonEscapeLen stops early only when a high surrogate is not followed by `\u`. What follows
		// is either a new escape sequence starting with '\' or one ordinary byte.
		if rest[0] == '\\' {
			d.escape = append([]byte(nil), rest...)
			continue
		}
		if rest[0] == '"' {
			d.state = geminiRegexTextAfterString
		} else {
			out.WriteByte(rest[0])
		}
		return
	}
}

// jsonEscapeLen returns the length of the complete escape sequence at the start of esc (which starts
// with '\'), or 0 when more bytes are needed. A `\uXXXX` high surrogate waits for the `\uXXXX` low
// surrogate that should follow it, so the pair decodes to one character.
func jsonEscapeLen(esc []byte) int {
	switch {
	case len(esc) < 2:
		return 0
	case esc[1] != 'u':
		return 2
	case len(esc) < 6:
		return 0
	}
	codeUnit, err := strconv.ParseUint(string(esc[2:6]), 16, 16)
	if err != nil || !utf16.IsSurrogate(rune(codeUnit)) || codeUnit >= 0xDC00 {
		return 6
	}
	switch {
	case len(esc) == 6:
		return 0
	case esc[6] != '\\':
		return 6
	case len(esc) == 7:
		return 0
	case esc[7] != 'u':
		return 6
	case len(esc) < 12:
		return 0
	}
	return 12
}

// decodeJSONEscape decodes one JSON escape sequence (or surrogate pair). An invalid sequence is kept as is.
func decodeJSONEscape(esc []byte) string {
	var decoded string
	if err := json.Unmarshal([]byte(`"`+string(esc)+`"`), &decoded); err != nil {
		return string(esc)
	}
	return decoded
}

func isJSONWhitespace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

// extractToolCallsFromGeminiParts extracts tool calls and thought signature from Gemini parts.
// Returns: (toolCalls, signature, error)
func extractToolCallsFromGeminiParts(toolCalls []openai.ChatCompletionMessageToolCallParam, parts []*genai.Part, argsMarshaler json.Marshaler,
) ([]openai.ChatCompletionMessageToolCallParam, string, error) {
	var signatureBuilder strings.Builder

	for _, part := range parts {
		if part == nil || part.FunctionCall == nil {
			continue
		}

		// Convert function call arguments to JSON string.
		args, err := argsMarshaler(part.FunctionCall.Args)
		if err != nil {
			return nil, "", fmt.Errorf("failed to marshal function arguments: %w", err)
		}

		// Generate a random ID for the tool call.
		toolCallID := uuid.New().String()

		toolCall := openai.ChatCompletionMessageToolCallParam{
			ID:   &toolCallID,
			Type: openai.ChatCompletionMessageToolCallTypeFunction,
			Function: openai.ChatCompletionMessageToolCallFunctionParam{
				Name:      part.FunctionCall.Name,
				Arguments: string(args),
			},
		}

		toolCalls = append(toolCalls, toolCall)

		// Extract ThoughtSignature if present (only the first one)
		if part.ThoughtSignature != nil && signatureBuilder.Len() == 0 {
			signatureBuilder.WriteString(base64.StdEncoding.EncodeToString(part.ThoughtSignature))
		}
	}

	if len(toolCalls) == 0 {
		return nil, "", nil
	}

	return toolCalls, signatureBuilder.String(), nil
}

// geminiUsageToOpenAIUsage converts Gemini usage metadata to OpenAI usage.
func geminiUsageToOpenAIUsage(metadata *genai.GenerateContentResponseUsageMetadata) openai.Usage {
	if metadata == nil {
		return openai.Usage{}
	}

	return openai.Usage{
		CompletionTokens: int(metadata.CandidatesTokenCount) + int(metadata.ThoughtsTokenCount),
		PromptTokens:     int(metadata.PromptTokenCount),
		TotalTokens:      int(metadata.TotalTokenCount),
		PromptTokensDetails: &openai.PromptTokensDetails{
			CachedTokens: int(metadata.CachedContentTokenCount),
		},
		CompletionTokensDetails: &openai.CompletionTokensDetails{
			ReasoningTokens: int(metadata.ThoughtsTokenCount),
		},
	}
}

// geminiLogprobsToOpenAILogprobs converts Gemini logprobs to OpenAI logprobs.
func geminiLogprobsToOpenAILogprobs(logprobsResult genai.LogprobsResult) openai.ChatCompletionChoicesLogprobs {
	if len(logprobsResult.ChosenCandidates) == 0 {
		return openai.ChatCompletionChoicesLogprobs{}
	}

	content := make([]openai.ChatCompletionTokenLogprob, 0, len(logprobsResult.ChosenCandidates))

	for i := 0; i < len(logprobsResult.ChosenCandidates); i++ {
		chosen := logprobsResult.ChosenCandidates[i]

		var topLogprobs []openai.ChatCompletionTokenLogprobTopLogprob

		// Process top candidates if available.
		if i < len(logprobsResult.TopCandidates) && logprobsResult.TopCandidates[i] != nil {
			topCandidates := logprobsResult.TopCandidates[i].Candidates
			if len(topCandidates) > 0 {
				topLogprobs = make([]openai.ChatCompletionTokenLogprobTopLogprob, 0, len(topCandidates))
				for _, tc := range topCandidates {
					topLogprobs = append(topLogprobs, openai.ChatCompletionTokenLogprobTopLogprob{
						Token:   tc.Token,
						Logprob: float64(tc.LogProbability),
					})
				}
			}
		}

		// Create token logprob.
		tokenLogprob := openai.ChatCompletionTokenLogprob{
			Token:       chosen.Token,
			Logprob:     float64(chosen.LogProbability),
			TopLogprobs: topLogprobs,
		}

		content = append(content, tokenLogprob)
	}

	// Return the logprobs.
	return openai.ChatCompletionChoicesLogprobs{
		Content: content,
	}
}

// buildGCPModelPathSuffix constructs a path Suffix with an optional queryParams where each string is in the form of "%s=%s".
func buildGCPModelPathSuffix(publisher, model, gcpMethod string, queryParams ...string) (string, error) {
	publisherSegment, err := gcpPathSegment(publisher)
	if err != nil {
		return "", err
	}
	modelSegment, err := gcpPathSegment(model)
	if err != nil {
		return "", err
	}
	return withGCPQueryParams(fmt.Sprintf("publishers/%s/models/%s:%s", publisherSegment, modelSegment, gcpMethod), queryParams), nil
}

// buildGCPGeminiPathSuffix constructs the path suffix for a Gemini request model: the publisher path for a model name,
// or the endpoint path for an endpoint resource ("endpoints/<id>"). queryParams have the same format as buildGCPModelPathSuffix.
func buildGCPGeminiPathSuffix(model internalapi.RequestModel, gcpMethod string, queryParams ...string) (string, error) {
	if !isGCPEndpointResource(model) {
		return buildGCPModelPathSuffix(gcpModelPublisherGoogle, model, gcpMethod, queryParams...)
	}
	endpointID := strings.TrimPrefix(model, gcpEndpointResourcePrefix)
	if endpointID == "" {
		return "", fmt.Errorf("%w: missing endpoint ID in model %q", internalapi.ErrInvalidRequestBody, model)
	}
	// The endpoint ID is escaped as one path segment, like the publisher and the model of a publisher path.
	endpointSegment, err := gcpPathSegment(endpointID)
	if err != nil {
		return "", err
	}
	return withGCPQueryParams(fmt.Sprintf("%s%s:%s", gcpEndpointResourcePrefix, endpointSegment, gcpMethod), queryParams), nil
}

func withGCPQueryParams(pathSuffix string, queryParams []string) string {
	if len(queryParams) > 0 {
		pathSuffix += "?" + strings.Join(queryParams, "&")
	}
	return pathSuffix
}

// gcpPathSegment escapes s as one path segment, with ':' escaped too so only the gateway's method follows a ':'.
func gcpPathSegment(s string) (string, error) {
	segment, err := modelPathSegment(s)
	if err != nil {
		return "", err
	}
	return strings.ReplaceAll(segment, ":", "%3A"), nil
}

func isGCPEndpointResource(model internalapi.RequestModel) bool {
	return strings.HasPrefix(model, gcpEndpointResourcePrefix)
}

// gcpFeatureModel returns the model name that decides which request features are enabled.
func gcpFeatureModel(model internalapi.RequestModel) internalapi.RequestModel {
	if isGCPEndpointResource(model) {
		return gcpEndpointFeatureModel
	}
	return model
}
