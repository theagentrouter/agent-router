// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"fmt"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/shared/constant"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"k8s.io/utils/ptr"

	"github.com/envoyproxy/ai-gateway/internal/apischema/openai"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/metrics"
)

// mockErrorReader is a helper for testing io.Reader failures.
type mockErrorReader struct{}

func (r *mockErrorReader) Read(_ []byte) (n int, err error) {
	return 0, fmt.Errorf("mock reader error")
}

// New test function for helper coverage.
func TestHelperFunctions(t *testing.T) {
	t.Run("anthropicToOpenAIFinishReason invalid reason", func(t *testing.T) {
		_, err := anthropicToOpenAIFinishReason("unknown_reason")
		require.Error(t, err)
		require.Contains(t, err.Error(), "received invalid stop reason")
	})

	t.Run("anthropicRoleToOpenAIRole invalid role", func(t *testing.T) {
		_, err := anthropicRoleToOpenAIRole("unknown_role")
		require.Error(t, err)
		require.Contains(t, err.Error(), "invalid anthropic role")
	})
}

func TestBuildAnthropicParams_MaxTokens(t *testing.T) {
	for _, tc := range []struct {
		name               string
		completion, legacy *int64
		want               int64
	}{
		{"default", nil, nil, defaultAnthropicMaxTokens},
		{"completion", ptr.To(int64(123)), nil, 123},
		{"legacy", nil, ptr.To(int64(456)), 456},
		{"precedence", ptr.To(int64(123)), ptr.To(int64(456)), 123},
		{"explicit zero", ptr.To(int64(0)), nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &openai.ChatCompletionRequest{MaxCompletionTokens: tc.completion, MaxTokens: tc.legacy}
			params, err := buildAnthropicParams(req, filterapi.APISchemaAWSAnthropic, "")
			require.NoError(t, err)
			require.Equal(t, tc.want, params.MaxTokens)
			require.Equal(t, tc.completion, req.MaxCompletionTokens)
			require.Equal(t, tc.legacy, req.MaxTokens)
		})
	}
}

func TestTranslateOpenAItoAnthropicTools(t *testing.T) {
	anthropicTestTool := []anthropic.ToolUnionParam{
		{OfTool: &anthropic.ToolParam{Name: "get_weather", Description: anthropic.String("")}},
	}
	openaiTestTool := []openai.Tool{
		{Type: "function", Function: &openai.FunctionDefinition{Name: "get_weather"}},
	}
	tests := []struct {
		name               string
		openAIReq          *openai.ChatCompletionRequest
		expectedTools      []anthropic.ToolUnionParam
		expectedToolChoice anthropic.ToolChoiceUnionParam
		expectErr          bool
	}{
		{
			name: "auto tool choice",
			openAIReq: &openai.ChatCompletionRequest{
				ToolChoice: &openai.ChatCompletionToolChoiceUnion{Value: "auto"},
				Tools:      openaiTestTool,
			},
			expectedTools: anthropicTestTool,
			expectedToolChoice: anthropic.ToolChoiceUnionParam{
				OfAuto: &anthropic.ToolChoiceAutoParam{
					DisableParallelToolUse: anthropic.Bool(false),
				},
			},
		},
		{
			name: "any tool choice",
			openAIReq: &openai.ChatCompletionRequest{
				ToolChoice: &openai.ChatCompletionToolChoiceUnion{Value: "any"},
				Tools:      openaiTestTool,
			},
			expectedTools: anthropicTestTool,
			expectedToolChoice: anthropic.ToolChoiceUnionParam{
				OfAny: &anthropic.ToolChoiceAnyParam{},
			},
		},
		{
			name: "specific tool choice by name",
			openAIReq: &openai.ChatCompletionRequest{
				ToolChoice: &openai.ChatCompletionToolChoiceUnion{Value: openai.ChatCompletionNamedToolChoice{Type: "function", Function: openai.ChatCompletionNamedToolChoiceFunction{Name: "my_func"}}},
				Tools:      openaiTestTool,
			},
			expectedTools: anthropicTestTool,
			expectedToolChoice: anthropic.ToolChoiceUnionParam{
				OfTool: &anthropic.ToolChoiceToolParam{Type: "tool", Name: "my_func"},
			},
		},
		{
			name: "tool definition",
			openAIReq: &openai.ChatCompletionRequest{
				Tools: []openai.Tool{
					{
						Type: "function",
						Function: &openai.FunctionDefinition{
							Name:        "get_weather",
							Description: "Get the weather",
							Parameters: map[string]any{
								"type": "object",
								"properties": map[string]any{
									"location": map[string]any{"type": "string"},
								},
							},
						},
					},
				},
			},
			expectedTools: []anthropic.ToolUnionParam{
				{
					OfTool: &anthropic.ToolParam{
						Name:        "get_weather",
						Description: anthropic.String("Get the weather"),
						InputSchema: anthropic.ToolInputSchemaParam{
							Type: "object",
							Properties: map[string]any{
								"location": map[string]any{"type": "string"},
							},
						},
					},
				},
			},
		},
		{
			name: "eager_input_streaming true is forwarded",
			openAIReq: &openai.ChatCompletionRequest{
				Tools: []openai.Tool{
					{
						Type: "function",
						Function: &openai.FunctionDefinition{
							Name:                "get_weather",
							EagerInputStreaming: ptr.To(true),
						},
					},
				},
			},
			expectedTools: []anthropic.ToolUnionParam{
				{
					OfTool: &anthropic.ToolParam{
						Name:                "get_weather",
						Description:         anthropic.String(""),
						EagerInputStreaming: anthropic.Bool(true),
					},
				},
			},
		},
		{
			// An explicit false must survive as false rather than collapse into unset, since
			// Anthropic reads it as "keep buffering" even when the legacy beta header is on.
			name: "eager_input_streaming false is forwarded, not dropped",
			openAIReq: &openai.ChatCompletionRequest{
				Tools: []openai.Tool{
					{
						Type: "function",
						Function: &openai.FunctionDefinition{
							Name:                "get_weather",
							EagerInputStreaming: ptr.To(false),
						},
					},
				},
			},
			expectedTools: []anthropic.ToolUnionParam{
				{
					OfTool: &anthropic.ToolParam{
						Name:                "get_weather",
						Description:         anthropic.String(""),
						EagerInputStreaming: anthropic.Bool(false),
					},
				},
			},
		},
		{
			name: "eager_input_streaming omitted stays unset",
			openAIReq: &openai.ChatCompletionRequest{
				Tools: openaiTestTool,
			},
			expectedTools: anthropicTestTool,
		},
		{
			name: "tool_definition_with_required_field",
			openAIReq: &openai.ChatCompletionRequest{
				Tools: []openai.Tool{
					{
						Type: "function",
						Function: &openai.FunctionDefinition{
							Name:        "get_weather",
							Description: "Get the weather with a required location",
							Parameters: map[string]any{
								"type": "object",
								"properties": map[string]any{
									"location": map[string]any{"type": "string"},
									"unit":     map[string]any{"type": "string"},
								},
								"required": []any{"location"},
							},
						},
					},
				},
			},
			expectedTools: []anthropic.ToolUnionParam{
				{
					OfTool: &anthropic.ToolParam{
						Name:        "get_weather",
						Description: anthropic.String("Get the weather with a required location"),
						InputSchema: anthropic.ToolInputSchemaParam{
							Type: "object",
							Properties: map[string]any{
								"location": map[string]any{"type": "string"},
								"unit":     map[string]any{"type": "string"},
							},
							Required: []string{"location"},
						},
					},
				},
			},
		},
		{
			name: "tool definition with no parameters",
			openAIReq: &openai.ChatCompletionRequest{
				Tools: []openai.Tool{
					{
						Type: "function",
						Function: &openai.FunctionDefinition{
							Name:        "get_time",
							Description: "Get the current time",
						},
					},
				},
			},
			expectedTools: []anthropic.ToolUnionParam{
				{
					OfTool: &anthropic.ToolParam{
						Name:        "get_time",
						Description: anthropic.String("Get the current time"),
					},
				},
			},
		},
		{
			name: "disable parallel tool calls",
			openAIReq: &openai.ChatCompletionRequest{
				ToolChoice:        &openai.ChatCompletionToolChoiceUnion{Value: "auto"},
				Tools:             openaiTestTool,
				ParallelToolCalls: ptr.To(false),
			},
			expectedTools: anthropicTestTool,
			expectedToolChoice: anthropic.ToolChoiceUnionParam{
				OfAuto: &anthropic.ToolChoiceAutoParam{
					DisableParallelToolUse: anthropic.Bool(true),
				},
			},
		},
		{
			name: "explicitly enable parallel tool calls",
			openAIReq: &openai.ChatCompletionRequest{
				Tools:             openaiTestTool,
				ToolChoice:        &openai.ChatCompletionToolChoiceUnion{Value: "auto"},
				ParallelToolCalls: ptr.To(true),
			},
			expectedTools: anthropicTestTool,
			expectedToolChoice: anthropic.ToolChoiceUnionParam{
				OfAuto: &anthropic.ToolChoiceAutoParam{DisableParallelToolUse: anthropic.Bool(false)},
			},
		},
		{
			name: "default disable parallel tool calls to false (nil)",
			openAIReq: &openai.ChatCompletionRequest{
				Tools:      openaiTestTool,
				ToolChoice: &openai.ChatCompletionToolChoiceUnion{Value: "auto"},
			},
			expectedTools: anthropicTestTool,
			expectedToolChoice: anthropic.ToolChoiceUnionParam{
				OfAuto: &anthropic.ToolChoiceAutoParam{DisableParallelToolUse: anthropic.Bool(false)},
			},
		},
		{
			name: "none tool choice",
			openAIReq: &openai.ChatCompletionRequest{
				Tools:      openaiTestTool,
				ToolChoice: &openai.ChatCompletionToolChoiceUnion{Value: "none"},
			},
			expectedTools: anthropicTestTool,
			expectedToolChoice: anthropic.ToolChoiceUnionParam{
				OfNone: &anthropic.ToolChoiceNoneParam{},
			},
		},
		{
			name: "function tool choice",
			openAIReq: &openai.ChatCompletionRequest{
				Tools:      openaiTestTool,
				ToolChoice: &openai.ChatCompletionToolChoiceUnion{Value: "function"},
			},
			expectedTools: anthropicTestTool,
			expectedToolChoice: anthropic.ToolChoiceUnionParam{
				OfTool: &anthropic.ToolChoiceToolParam{Name: "function"},
			},
		},
		{
			name: "invalid tool choice string",
			openAIReq: &openai.ChatCompletionRequest{
				Tools:      openaiTestTool,
				ToolChoice: &openai.ChatCompletionToolChoiceUnion{Value: "invalid_choice"},
			},
			expectErr: true,
		},
		{
			name: "rejects function tool with nil function definition",
			openAIReq: &openai.ChatCompletionRequest{
				Tools: []openai.Tool{
					{
						Type:     "function",
						Function: nil,
					},
				},
			},
			expectErr: true,
		},
		{
			name: "rejects non-function tools",
			openAIReq: &openai.ChatCompletionRequest{
				Tools: []openai.Tool{
					{
						Type: "retrieval",
					},
				},
			},
			expectErr: true,
		},
		{
			name: "maps Anthropic web search tool",
			openAIReq: &openai.ChatCompletionRequest{
				Tools: []openai.Tool{{
					Type: openai.ToolTypeAnthropicWebSearch,
					Name: "web_search",
				}},
			},
			expectedTools: []anthropic.ToolUnionParam{{
				OfWebSearchTool20260209: &anthropic.WebSearchTool20260209Param{
					Name: constant.WebSearch("web_search"),
					Type: constant.WebSearch20260209("web_search_20260209"),
				},
			}},
		},
		{
			name: "tool definition without type field",
			openAIReq: &openai.ChatCompletionRequest{
				Tools: []openai.Tool{
					{
						Type: "function",
						Function: &openai.FunctionDefinition{
							Name:        "get_weather",
							Description: "Get the weather without type",
							Parameters: map[string]any{
								"properties": map[string]any{
									"location": map[string]any{"type": "string"},
								},
								"required": []any{"location"},
							},
						},
					},
				},
			},
			expectedTools: []anthropic.ToolUnionParam{
				{
					OfTool: &anthropic.ToolParam{
						Name:        "get_weather",
						Description: anthropic.String("Get the weather without type"),
						InputSchema: anthropic.ToolInputSchemaParam{
							Type: "",
							Properties: map[string]any{
								"location": map[string]any{"type": "string"},
							},
							Required: []string{"location"},
						},
					},
				},
			},
		},
		{
			name: "tool definition without properties field",
			openAIReq: &openai.ChatCompletionRequest{
				Tools: []openai.Tool{
					{
						Type: "function",
						Function: &openai.FunctionDefinition{
							Name:        "get_weather",
							Description: "Get the weather without properties",
							Parameters: map[string]any{
								"type":     "object",
								"required": []any{"location"},
							},
						},
					},
				},
			},
			expectedTools: []anthropic.ToolUnionParam{
				{
					OfTool: &anthropic.ToolParam{
						Name:        "get_weather",
						Description: anthropic.String("Get the weather without properties"),
						InputSchema: anthropic.ToolInputSchemaParam{
							Type:     "object",
							Required: []string{"location"},
						},
					},
				},
			},
		},
		{
			name: "unsupported tool_choice type",
			openAIReq: &openai.ChatCompletionRequest{
				Tools:      openaiTestTool,
				ToolChoice: &openai.ChatCompletionToolChoiceUnion{Value: 123}, // Use an integer to trigger the default case.
			},
			expectErr: true,
		},
		{
			name: "nested schema in tool's defintions",
			openAIReq: &openai.ChatCompletionRequest{
				Tools: []openai.Tool{
					{
						Type: "function",
						Function: &openai.FunctionDefinition{
							Name:        "get_weather",
							Description: "Get the weather without type",
							Parameters: map[string]any{
								"properties": map[string]any{
									"location": map[string]any{"type": "string"},
								},
								"required": []any{"location"},
								"$defs": map[string]any{
									"ReferencePassage": map[string]any{
										"properties": map[string]any{
											"url": map[string]any{
												"title": "Url",
												"type":  "string",
											},
											"passage_id": map[string]any{
												"title": "Passage Id",
												"type":  "string",
											},
										},
										"required": []string{"url", "passage_id"},
										"title":    "ReferencePassage",
										"type":     "object",
									},
								},
							},
						},
					},
				},
			},
			expectedTools: []anthropic.ToolUnionParam{
				{
					OfTool: &anthropic.ToolParam{
						Name:        "get_weather",
						Description: anthropic.String("Get the weather without type"),
						InputSchema: anthropic.ToolInputSchemaParam{
							Type: "",
							Properties: map[string]any{
								"location": map[string]any{"type": "string"},
							},
							Required: []string{"location"},
							ExtraFields: map[string]any{
								"$defs": map[string]any{
									"ReferencePassage": map[string]any{
										"properties": map[string]any{
											"url": map[string]any{
												"title": "Url",
												"type":  "string",
											},
											"passage_id": map[string]any{
												"title": "Passage Id",
												"type":  "string",
											},
										},
										"required": []string{"url", "passage_id"},
										"title":    "ReferencePassage",
										"type":     "object",
									},
								},
							},
						},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tools, toolChoice, err := translateOpenAItoAnthropicTools(tt.openAIReq.Tools, tt.openAIReq.ToolChoice, tt.openAIReq.ParallelToolCalls)
			if tt.expectErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				if tt.openAIReq.ToolChoice != nil {
					require.NotNil(t, toolChoice)
					require.Equal(t, *tt.expectedToolChoice.GetType(), *toolChoice.GetType())
					if tt.expectedToolChoice.GetName() != nil {
						require.Equal(t, *tt.expectedToolChoice.GetName(), *toolChoice.GetName())
					}
					if tt.expectedToolChoice.OfTool != nil {
						require.Equal(t, tt.expectedToolChoice.OfTool.Name, toolChoice.OfTool.Name)
					}
					if tt.expectedToolChoice.OfAuto != nil {
						require.Equal(t, tt.expectedToolChoice.OfAuto.DisableParallelToolUse, toolChoice.OfAuto.DisableParallelToolUse)
					}
				}
				if tt.openAIReq.Tools != nil {
					require.NotNil(t, tools)
					require.Len(t, tools, len(tt.expectedTools))
					require.Equal(t, tt.expectedTools[0].GetName(), tools[0].GetName())
					require.Equal(t, tt.expectedTools[0].GetType(), tools[0].GetType())
					require.Equal(t, tt.expectedTools[0].GetDescription(), tools[0].GetDescription())
					if inputSchema := tt.expectedTools[0].GetInputSchema(); inputSchema != nil && inputSchema.Properties != nil {
						require.Equal(t, inputSchema.Properties, tools[0].GetInputSchema().Properties)
					}
					if inputSchema := tt.expectedTools[0].GetInputSchema(); inputSchema != nil && inputSchema.ExtraFields != nil {
						require.Equal(t, inputSchema.ExtraFields, tools[0].GetInputSchema().ExtraFields)
					}
				}
			}
		})
	}
}

// TestFinishReasonTranslation covers specific cases for the anthropicToOpenAIFinishReason function.
func TestFinishReasonTranslation(t *testing.T) {
	tests := []struct {
		name                 string
		input                anthropic.StopReason
		expectedFinishReason openai.ChatCompletionChoicesFinishReason
		expectErr            bool
	}{
		{
			name:                 "max tokens stop reason",
			input:                anthropic.StopReasonMaxTokens,
			expectedFinishReason: openai.ChatCompletionChoicesFinishReasonLength,
		},
		{
			name:                 "pause turn stop reason",
			input:                anthropic.StopReasonPauseTurn,
			expectedFinishReason: openai.ChatCompletionChoicesFinishReasonPauseTurn,
		},
		{
			name:                 "context window stop reason",
			input:                anthropic.StopReasonModelContextWindowExceeded,
			expectedFinishReason: openai.ChatCompletionChoicesFinishReasonContextWindowExceeded,
		},
		{
			name:                 "refusal stop reason",
			input:                anthropic.StopReasonRefusal,
			expectedFinishReason: openai.ChatCompletionChoicesFinishReasonContentFilter,
		},
		{
			name:                 "model context window exceeded stop reason",
			input:                "model_context_window_exceeded",
			expectedFinishReason: openai.ChatCompletionChoicesFinishReasonContextWindowExceeded,
		},
		{
			name:      "unknown stop reason",
			input:     "unknown_reason",
			expectErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reason, err := anthropicToOpenAIFinishReason(tt.input)
			if tt.expectErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, tt.expectedFinishReason, reason)
			}
		})
	}
}

// TestContentTranslationCoverage adds specific coverage for the openAIToAnthropicContent helper.
func TestContentTranslationCoverage(t *testing.T) {
	tests := []struct {
		name            string
		inputContent    any
		expectedContent []anthropic.ContentBlockParamUnion
		expectErr       bool
	}{
		{
			name:         "nil content",
			inputContent: nil,
		},
		{
			name:         "empty string content",
			inputContent: "",
		},
		{
			name: "pdf data uri",
			inputContent: []openai.ChatCompletionContentPartUserUnionParam{
				{OfImageURL: &openai.ChatCompletionContentPartImageParam{ImageURL: openai.ChatCompletionContentPartImageImageURLParam{URL: "data:application/pdf;base64,dGVzdA=="}}},
			},
			expectedContent: []anthropic.ContentBlockParamUnion{
				{
					OfDocument: &anthropic.DocumentBlockParam{
						Source: anthropic.DocumentBlockParamSourceUnion{
							OfBase64: &anthropic.Base64PDFSourceParam{
								Type:      constant.ValueOf[constant.Base64](),
								MediaType: constant.ValueOf[constant.ApplicationPDF](),
								Data:      "dGVzdA==",
							},
						},
					},
				},
			},
		},
		{
			name: "pdf url",
			inputContent: []openai.ChatCompletionContentPartUserUnionParam{
				{OfImageURL: &openai.ChatCompletionContentPartImageParam{ImageURL: openai.ChatCompletionContentPartImageImageURLParam{URL: "https://example.com/doc.pdf"}}},
			},
			expectedContent: []anthropic.ContentBlockParamUnion{
				{
					OfDocument: &anthropic.DocumentBlockParam{
						Source: anthropic.DocumentBlockParamSourceUnion{
							OfURL: &anthropic.URLPDFSourceParam{
								Type: constant.ValueOf[constant.URL](),
								URL:  "https://example.com/doc.pdf",
							},
						},
					},
				},
			},
		},
		{
			name: "image url",
			inputContent: []openai.ChatCompletionContentPartUserUnionParam{
				{OfImageURL: &openai.ChatCompletionContentPartImageParam{ImageURL: openai.ChatCompletionContentPartImageImageURLParam{URL: "https://example.com/image.png"}}},
			},
			expectedContent: []anthropic.ContentBlockParamUnion{
				{
					OfImage: &anthropic.ImageBlockParam{
						Source: anthropic.ImageBlockParamSourceUnion{
							OfURL: &anthropic.URLImageSourceParam{
								Type: constant.ValueOf[constant.URL](),
								URL:  "https://example.com/image.png",
							},
						},
					},
				},
			},
		},
		{
			name:         "audio content error",
			inputContent: []openai.ChatCompletionContentPartUserUnionParam{{OfInputAudio: &openai.ChatCompletionContentPartInputAudioParam{}}},
			expectErr:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			content, err := openAIToAnthropicContent(tt.inputContent)
			if tt.expectErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)

			// Use direct assertions instead of cmp.Diff to avoid panics on unexported fields.
			require.Len(t, content, len(tt.expectedContent), "Number of content blocks should match")

			// Use direct assertions instead of cmp.Diff to avoid panics on unexported fields.
			require.Len(t, content, len(tt.expectedContent), "Number of content blocks should match")
			for i, expectedBlock := range tt.expectedContent {
				actualBlock := content[i]
				require.Equal(t, expectedBlock.GetType(), actualBlock.GetType(), "Content block types should match")
				if expectedBlock.OfDocument != nil {
					require.NotNil(t, actualBlock.OfDocument, "Expected a document block, but got nil")
					require.NotNil(t, actualBlock.OfDocument.Source, "Document source should not be nil")

					if expectedBlock.OfDocument.Source.OfBase64 != nil {
						require.NotNil(t, actualBlock.OfDocument.Source.OfBase64, "Expected a base64 source")
						require.Equal(t, expectedBlock.OfDocument.Source.OfBase64.Data, actualBlock.OfDocument.Source.OfBase64.Data)
					}
					if expectedBlock.OfDocument.Source.OfURL != nil {
						require.NotNil(t, actualBlock.OfDocument.Source.OfURL, "Expected a URL source")
						require.Equal(t, expectedBlock.OfDocument.Source.OfURL.URL, actualBlock.OfDocument.Source.OfURL.URL)
					}
				}
				if expectedBlock.OfImage != nil {
					require.NotNil(t, actualBlock.OfImage, "Expected an image block, but got nil")
					require.NotNil(t, actualBlock.OfImage.Source, "Image source should not be nil")

					if expectedBlock.OfImage.Source.OfURL != nil {
						require.NotNil(t, actualBlock.OfImage.Source.OfURL, "Expected a URL image source")
						require.Equal(t, expectedBlock.OfImage.Source.OfURL.URL, actualBlock.OfImage.Source.OfURL.URL)
					}
				}
			}

			for i, expectedBlock := range tt.expectedContent {
				actualBlock := content[i]
				if expectedBlock.OfDocument != nil {
					require.NotNil(t, actualBlock.OfDocument, "Expected a document block, but got nil")
					require.NotNil(t, actualBlock.OfDocument.Source, "Document source should not be nil")

					if expectedBlock.OfDocument.Source.OfBase64 != nil {
						require.NotNil(t, actualBlock.OfDocument.Source.OfBase64, "Expected a base64 source")
						require.Equal(t, expectedBlock.OfDocument.Source.OfBase64.Data, actualBlock.OfDocument.Source.OfBase64.Data)
					}
					if expectedBlock.OfDocument.Source.OfURL != nil {
						require.NotNil(t, actualBlock.OfDocument.Source.OfURL, "Expected a URL source")
						require.Equal(t, expectedBlock.OfDocument.Source.OfURL.URL, actualBlock.OfDocument.Source.OfURL.URL)
					}
				}
				if expectedBlock.OfImage != nil {
					require.NotNil(t, actualBlock.OfImage, "Expected an image block, but got nil")
					require.NotNil(t, actualBlock.OfImage.Source, "Image source should not be nil")

					if expectedBlock.OfImage.Source.OfURL != nil {
						require.NotNil(t, actualBlock.OfImage.Source.OfURL, "Expected a URL image source")
						require.Equal(t, expectedBlock.OfImage.Source.OfURL.URL, actualBlock.OfImage.Source.OfURL.URL)
					}
				}
			}
		})
	}
}

// TestSystemPromptExtractionCoverage adds specific coverage for the extractSystemPromptFromDeveloperMsg helper.
func TestSystemPromptExtractionCoverage(t *testing.T) {
	ephemeral := anthropic.CacheControlEphemeralParam{Type: constant.ValueOf[constant.Ephemeral]()}
	tests := []struct {
		name           string
		inputMsg       openai.ChatCompletionDeveloperMessageParam
		expectedBlocks []anthropic.TextBlockParam
	}{
		{
			name: "developer message with multiple content parts produces separate blocks",
			inputMsg: openai.ChatCompletionDeveloperMessageParam{
				Content: openai.ContentUnion{Value: []openai.ChatCompletionContentPartTextParam{
					{Type: "text", Text: "part 1"},
					{Type: "text", Text: "part 2"},
				}},
			},
			expectedBlocks: []anthropic.TextBlockParam{
				{Text: "part 1"},
				{Text: "part 2"},
			},
		},
		{
			name:           "developer message with nil content returns nil",
			inputMsg:       openai.ChatCompletionDeveloperMessageParam{Content: openai.ContentUnion{Value: nil}},
			expectedBlocks: nil,
		},
		{
			name: "developer message with empty string returns nil",
			inputMsg: openai.ChatCompletionDeveloperMessageParam{
				Content: openai.ContentUnion{Value: ""},
			},
			expectedBlocks: nil,
		},
		{
			name: "developer message with string content returns single block",
			inputMsg: openai.ChatCompletionDeveloperMessageParam{
				Content: openai.ContentUnion{Value: "simple string"},
			},
			expectedBlocks: []anthropic.TextBlockParam{{Text: "simple string"}},
		},
		{
			name: "developer message with single text part returns single block",
			inputMsg: openai.ChatCompletionDeveloperMessageParam{
				Content: openai.ContentUnion{Value: []openai.ChatCompletionContentPartTextParam{
					{Type: "text", Text: "text part"},
				}},
			},
			expectedBlocks: []anthropic.TextBlockParam{{Text: "text part"}},
		},
		{
			name: "per-block cache_control preserved: first block cached, second not",
			inputMsg: openai.ChatCompletionDeveloperMessageParam{
				Content: openai.ContentUnion{Value: []openai.ChatCompletionContentPartTextParam{
					{
						Type: "text",
						Text: "static prompt",
						AnthropicContentFields: &openai.AnthropicContentFields{
							CacheControl: ephemeral,
						},
					},
					{Type: "text", Text: "dynamic context"},
				}},
			},
			expectedBlocks: []anthropic.TextBlockParam{
				{Text: "static prompt", CacheControl: ephemeral},
				{Text: "dynamic context"},
			},
		},
		{
			name: "array with single empty text part returns nil",
			inputMsg: openai.ChatCompletionDeveloperMessageParam{
				Content: openai.ContentUnion{Value: []openai.ChatCompletionContentPartTextParam{
					{Type: "text", Text: ""},
				}},
			},
			expectedBlocks: nil,
		},
		{
			name: "array with mixed empty and non-empty parts filters empties",
			inputMsg: openai.ChatCompletionDeveloperMessageParam{
				Content: openai.ContentUnion{Value: []openai.ChatCompletionContentPartTextParam{
					{Type: "text", Text: ""},
					{Type: "text", Text: "non-empty"},
					{Type: "text", Text: ""},
				}},
			},
			expectedBlocks: []anthropic.TextBlockParam{{Text: "non-empty"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			blocks := extractSystemPromptFromDeveloperMsg(tt.inputMsg)
			require.Equal(t, tt.expectedBlocks, blocks)
		})
	}
}

func TestOutputConfigAvailable(t *testing.T) {
	tests := []struct {
		name      string
		apiSchema filterapi.APISchemaName
		model     string
		expected  bool
	}{
		// Models supported on both AWS Bedrock (InvokeModel) and GCP Vertex AI.
		{
			name:      "claude-sonnet-4-5 supported on AWS",
			apiSchema: filterapi.APISchemaAWSAnthropic,
			model:     "claude-sonnet-4-5-20250514",
			expected:  true,
		},
		{
			name:      "claude-sonnet-4-5 supported on GCP",
			apiSchema: filterapi.APISchemaGCPAnthropic,
			model:     "claude-sonnet-4-5@20250514",
			expected:  true,
		},
		{
			name:      "claude-opus-4-6 supported on AWS",
			apiSchema: filterapi.APISchemaAWSAnthropic,
			model:     "claude-opus-4-6-20250514",
			expected:  true,
		},
		{
			name:      "claude-sonnet-4-6 supported on GCP",
			apiSchema: filterapi.APISchemaGCPAnthropic,
			model:     "claude-sonnet-4-6",
			expected:  true,
		},
		// Newer models: supported on GCP Vertex AI, not on AWS Bedrock (InvokeModel).
		{
			name:      "claude-opus-4-7 supported on GCP",
			apiSchema: filterapi.APISchemaGCPAnthropic,
			model:     "claude-opus-4-7",
			expected:  true,
		},
		{
			name:      "claude-opus-4-7 not supported on AWS",
			apiSchema: filterapi.APISchemaAWSAnthropic,
			model:     "claude-opus-4-7",
			expected:  false,
		},
		{
			name:      "claude-opus-4-8 supported on GCP",
			apiSchema: filterapi.APISchemaGCPAnthropic,
			model:     "claude-opus-4-8",
			expected:  true,
		},
		{
			name:      "claude-opus-4-8 not supported on AWS",
			apiSchema: filterapi.APISchemaAWSAnthropic,
			model:     "claude-opus-4-8",
			expected:  false,
		},
		{
			name:      "claude-fable-5 supported on GCP",
			apiSchema: filterapi.APISchemaGCPAnthropic,
			model:     "claude-fable-5",
			expected:  true,
		},
		{
			name:      "claude-fable-5 not supported on AWS",
			apiSchema: filterapi.APISchemaAWSAnthropic,
			model:     "claude-fable-5",
			expected:  false,
		},
		{
			name:      "claude-opus-5 supported on GCP",
			apiSchema: filterapi.APISchemaGCPAnthropic,
			model:     "claude-opus-5",
			expected:  true,
		},
		{
			name:      "claude-opus-5 not supported on AWS",
			apiSchema: filterapi.APISchemaAWSAnthropic,
			model:     "claude-opus-5",
			expected:  false,
		},
		{
			name:      "claude-opus-5-5 supported on GCP",
			apiSchema: filterapi.APISchemaGCPAnthropic,
			model:     "claude-opus-5-5",
			expected:  true,
		},
		{
			name:      "claude-opus-5-5 not supported on AWS",
			apiSchema: filterapi.APISchemaAWSAnthropic,
			model:     "claude-opus-5-5",
			expected:  false,
		},
		{
			name:      "claude-sonnet-5-5 supported on GCP",
			apiSchema: filterapi.APISchemaGCPAnthropic,
			model:     "claude-sonnet-5-5",
			expected:  true,
		},
		{
			name:      "claude-sonnet-5-5 not supported on AWS",
			apiSchema: filterapi.APISchemaAWSAnthropic,
			model:     "claude-sonnet-5-5",
			expected:  false,
		},
		{
			name:      "claude-haiku-5-5 supported on GCP",
			apiSchema: filterapi.APISchemaGCPAnthropic,
			model:     "claude-haiku-5-5",
			expected:  true,
		},
		{
			name:      "claude-haiku-5-5 not supported on AWS",
			apiSchema: filterapi.APISchemaAWSAnthropic,
			model:     "claude-haiku-5-5",
			expected:  false,
		},
		// Unsupported models on either backend.
		{
			name:      "claude-3-sonnet not supported on GCP",
			apiSchema: filterapi.APISchemaGCPAnthropic,
			model:     "claude-3-sonnet",
			expected:  false,
		},
		{
			name:      "claude-3.5-sonnet not supported on AWS",
			apiSchema: filterapi.APISchemaAWSAnthropic,
			model:     "claude-3.5-sonnet",
			expected:  false,
		},
		{
			name:      "gpt-4 not supported on GCP",
			apiSchema: filterapi.APISchemaGCPAnthropic,
			model:     "gpt-4",
			expected:  false,
		},
		{
			name:      "empty model not supported on AWS",
			apiSchema: filterapi.APISchemaAWSAnthropic,
			model:     "",
			expected:  false,
		},
		// Schemas not wired up to buildAnthropicParams fail closed rather than
		// falling back to AWS's model list.
		{
			name:      "unrecognized schema fails closed",
			apiSchema: filterapi.APISchemaAnthropic,
			model:     "claude-sonnet-4-5-20250514",
			expected:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := outputConfigAvailable(tt.apiSchema, tt.model)
			require.Equal(t, tt.expected, result)
		})
	}
}

func TestAnthropicStreamParserTokenUsage_NoDoubleCounting(t *testing.T) {
	// This test verifies that cache tokens are not double-counted when
	// both message_start and message_delta report cache token usage.
	// The Anthropic API reports cumulative totals in message_delta, not
	// incremental deltas, so we must use Set (override) not Add (accumulate)
	// for cache tokens from message_delta.
	tests := []struct {
		name                       string
		messageStartInputTokens    int64
		messageStartCacheRead      int64
		messageStartCacheCreation  int64
		messageDeltaInputTokens    *int64
		messageDeltaCacheRead      *int64
		messageDeltaCacheCreation  *int64
		messageDeltaOutputTokens   int64
		expectedInputTokens        uint32
		expectedCachedTokens       uint32
		expectedCacheCreationToken uint32
		expectedOutputTokens       uint32
	}{
		{
			name:                       "cache tokens in both message_start and message_delta should not double count",
			messageStartInputTokens:    9,
			messageStartCacheRead:      1,
			messageStartCacheCreation:  0,
			messageDeltaInputTokens:    ptr.To[int64](9),
			messageDeltaCacheRead:      ptr.To[int64](1),
			messageDeltaCacheCreation:  ptr.To[int64](0),
			messageDeltaOutputTokens:   16,
			expectedInputTokens:        10, // 9 base + 1 cache_read, NOT 11 (9+1+1 double counted)
			expectedCachedTokens:       1,  // NOT 2 (1+1 double counted)
			expectedCacheCreationToken: 0,
			expectedOutputTokens:       16,
		},
		{
			name:                       "cache creation tokens in both message_start and message_delta should not double count",
			messageStartInputTokens:    5,
			messageStartCacheRead:      0,
			messageStartCacheCreation:  3,
			messageDeltaInputTokens:    ptr.To[int64](5),
			messageDeltaCacheRead:      ptr.To[int64](0),
			messageDeltaCacheCreation:  ptr.To[int64](3),
			messageDeltaOutputTokens:   10,
			expectedInputTokens:        8, // 5 base + 3 cache_creation, NOT 11
			expectedCachedTokens:       0,
			expectedCacheCreationToken: 3, // NOT 6
			expectedOutputTokens:       10,
		},
		{
			name:                       "both cache_read and cache_creation in both events should not double count",
			messageStartInputTokens:    9,
			messageStartCacheRead:      2,
			messageStartCacheCreation:  3,
			messageDeltaInputTokens:    ptr.To[int64](9),
			messageDeltaCacheRead:      ptr.To[int64](2),
			messageDeltaCacheCreation:  ptr.To[int64](3),
			messageDeltaOutputTokens:   20,
			expectedInputTokens:        14, // 9 + 2 + 3, NOT 19 (9+2+3+2+3)
			expectedCachedTokens:       2,  // NOT 4
			expectedCacheCreationToken: 3,  // NOT 6
			expectedOutputTokens:       20,
		},
		{
			name:                       "no cache tokens - baseline correctness",
			messageStartInputTokens:    9,
			messageStartCacheRead:      0,
			messageStartCacheCreation:  0,
			messageDeltaOutputTokens:   16,
			expectedInputTokens:        9,
			expectedCachedTokens:       0,
			expectedCacheCreationToken: 0,
			expectedOutputTokens:       16,
		},
		{
			name:                       "cache only in message_start, not in message_delta",
			messageStartInputTokens:    9,
			messageStartCacheRead:      5,
			messageStartCacheCreation:  2,
			messageDeltaOutputTokens:   16,
			expectedInputTokens:        16, // 9 + 5 + 2
			expectedCachedTokens:       5,
			expectedCacheCreationToken: 2,
			expectedOutputTokens:       16,
		},
		{
			name:                       "cache tokens only in message_delta are applied",
			messageStartInputTokens:    9,
			messageStartCacheRead:      0,
			messageStartCacheCreation:  0,
			messageDeltaInputTokens:    ptr.To[int64](9),
			messageDeltaCacheRead:      ptr.To[int64](5),
			messageDeltaCacheCreation:  ptr.To[int64](2),
			messageDeltaOutputTokens:   16,
			expectedInputTokens:        16, // 9 + 5 + 2 from message_delta
			expectedCachedTokens:       5,
			expectedCacheCreationToken: 2,
			expectedOutputTokens:       16,
		},
		{
			name:                       "corrected cache tokens in message_delta override message_start",
			messageStartInputTokens:    9,
			messageStartCacheRead:      5,
			messageStartCacheCreation:  2,
			messageDeltaInputTokens:    ptr.To[int64](9),
			messageDeltaCacheRead:      ptr.To[int64](1),
			messageDeltaCacheCreation:  ptr.To[int64](0),
			messageDeltaOutputTokens:   16,
			expectedInputTokens:        10, // corrected 9 + 1 + 0, NOT stale 9 + 5 + 2
			expectedCachedTokens:       1,
			expectedCacheCreationToken: 0,
			expectedOutputTokens:       16,
		},
		{
			name:                       "message_delta with only cache_read, no input_tokens field",
			messageStartInputTokens:    10,
			messageStartCacheRead:      0,
			messageStartCacheCreation:  0,
			messageDeltaInputTokens:    nil,              // not present in message_delta
			messageDeltaCacheRead:      ptr.To[int64](3), // only cache_read in delta
			messageDeltaCacheCreation:  nil,
			messageDeltaOutputTokens:   20,
			expectedInputTokens:        13, // 10 base + 3 cache_read
			expectedCachedTokens:       3,
			expectedCacheCreationToken: 0,
			expectedOutputTokens:       20,
		},
		{
			name:                       "message_delta with only cache_creation, no input_tokens field",
			messageStartInputTokens:    8,
			messageStartCacheRead:      0,
			messageStartCacheCreation:  0,
			messageDeltaInputTokens:    nil, // not present in message_delta
			messageDeltaCacheRead:      nil,
			messageDeltaCacheCreation:  ptr.To[int64](4), // only cache_creation in delta
			messageDeltaOutputTokens:   15,
			expectedInputTokens:        12, // 8 base + 4 cache_creation
			expectedCachedTokens:       0,
			expectedCacheCreationToken: 4,
			expectedOutputTokens:       15,
		},
		{
			name:                       "message_delta with both cache fields but no input_tokens field",
			messageStartInputTokens:    7,
			messageStartCacheRead:      0,
			messageStartCacheCreation:  0,
			messageDeltaInputTokens:    nil, // not present in message_delta
			messageDeltaCacheRead:      ptr.To[int64](2),
			messageDeltaCacheCreation:  ptr.To[int64](3),
			messageDeltaOutputTokens:   12,
			expectedInputTokens:        12, // 7 base + 2 cache_read + 3 cache_creation
			expectedCachedTokens:       2,
			expectedCacheCreationToken: 3,
			expectedOutputTokens:       12,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parser := newAnthropicStreamParser("test-model")

			messageDeltaUsageFields := []string{fmt.Sprintf(`"output_tokens":%d`, tt.messageDeltaOutputTokens)}
			if tt.messageDeltaInputTokens != nil {
				messageDeltaUsageFields = append(messageDeltaUsageFields, fmt.Sprintf(`"input_tokens":%d`, *tt.messageDeltaInputTokens))
			}
			if tt.messageDeltaCacheRead != nil {
				messageDeltaUsageFields = append(messageDeltaUsageFields, fmt.Sprintf(`"cache_read_input_tokens":%d`, *tt.messageDeltaCacheRead))
			}
			if tt.messageDeltaCacheCreation != nil {
				messageDeltaUsageFields = append(messageDeltaUsageFields, fmt.Sprintf(`"cache_creation_input_tokens":%d`, *tt.messageDeltaCacheCreation))
			}

			// Build the SSE stream with message_start and message_delta events.
			sseStream := fmt.Sprintf(`event: message_start
data: {"type":"message_start","message":{"id":"msg_test","type":"message","role":"assistant","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":%d,"cache_read_input_tokens":%d,"cache_creation_input_tokens":%d,"output_tokens":0}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{%s}}

event: message_stop
data: {"type":"message_stop"}
`,
				tt.messageStartInputTokens,
				tt.messageStartCacheRead,
				tt.messageStartCacheCreation,
				strings.Join(messageDeltaUsageFields, ","),
			)

			_, _, tokenUsage, _, err := parser.Process(strings.NewReader(sseStream), true, nil)
			require.NoError(t, err)

			inputTokens, inputSet := tokenUsage.InputTokens()
			cachedTokens, cachedSet := tokenUsage.CachedInputTokens()
			cacheCreationTokens, cacheCreationSet := tokenUsage.CacheCreationInputTokens()
			outputTokens, outputSet := tokenUsage.OutputTokens()

			assert.True(t, inputSet, "input tokens should be set")
			assert.Equal(t, tt.expectedInputTokens, inputTokens, "input tokens mismatch")
			assert.True(t, cachedSet, "cached tokens should be set")
			assert.Equal(t, tt.expectedCachedTokens, cachedTokens, "cached tokens mismatch")
			assert.True(t, cacheCreationSet, "cache creation tokens should be set")
			assert.Equal(t, tt.expectedCacheCreationToken, cacheCreationTokens, "cache creation tokens mismatch")
			assert.True(t, outputSet, "output tokens should be set")
			assert.Equal(t, tt.expectedOutputTokens, outputTokens, "output tokens mismatch")
		})
	}
}

func TestAnthropicStreamParserTokenUsage_MessageDeltaNoUsagePreservesPrior(t *testing.T) {
	// A later message_delta that omits usage must NOT clobber output/reasoning
	// tokens set by an earlier message_delta. The SDK's MessageDeltaUsage uses
	// non-pointer int64 fields that default to 0 when absent, so the parser must
	// use presence (Valid()) rather than a bare value check — otherwise the
	// zero default would overwrite a previously set non-zero count.
	parser := newAnthropicStreamParser("test-model")

	sseStream := `event: message_start
data: {"type":"message_start","message":{"id":"msg_test","type":"message","role":"assistant","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"output_tokens":0}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":16,"output_tokens_details":{"thinking_tokens":4}}}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null}}

event: message_stop
data: {"type":"message_stop"}
`

	_, _, tokenUsage, _, err := parser.Process(strings.NewReader(sseStream), true, nil)
	require.NoError(t, err)

	inputTokens, inputSet := tokenUsage.InputTokens()
	outputTokens, outputSet := tokenUsage.OutputTokens()
	reasoningTokens, reasoningSet := tokenUsage.ReasoningTokens()

	assert.True(t, inputSet, "input tokens should be set")
	assert.Equal(t, uint32(10), inputTokens, "input tokens should be from message_start")
	// The first message_delta sets output_tokens=16; the second message_delta has
	// no usage field and must not zero it out.
	assert.True(t, outputSet, "output tokens should be set from the first message_delta")
	assert.Equal(t, uint32(16), outputTokens, "later no-usage message_delta must not zero out output tokens")
	assert.True(t, reasoningSet, "reasoning tokens should be set from the first message_delta")
	assert.Equal(t, uint32(4), reasoningTokens, "later no-usage message_delta must not zero out reasoning tokens")
}

func TestAnthropicStreamParserTokenUsage_MessageDeltaCacheWhenInputAlreadyHasCache(t *testing.T) {
	// Test the case where message_start has cache tokens and input_tokens,
	// and message_delta provides cache tokens but NOT input_tokens.
	// The code must subtract the existing cache tokens from the base input_tokens
	// before adding the new cache tokens from message_delta.
	parser := newAnthropicStreamParser("test-model")

	sseStream := `event: message_start
data: {"type":"message_start","message":{"id":"msg_test","type":"message","role":"assistant","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":20,"cache_read_input_tokens":5,"cache_creation_input_tokens":3,"output_tokens":0}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"cache_read_input_tokens":7,"cache_creation_input_tokens":2}}

event: message_stop
data: {"type":"message_stop"}
`

	_, _, tokenUsage, _, err := parser.Process(strings.NewReader(sseStream), true, nil)
	require.NoError(t, err)

	inputTokens, inputSet := tokenUsage.InputTokens()
	cachedTokens, cachedSet := tokenUsage.CachedInputTokens()
	cacheCreationTokens, cacheCreationSet := tokenUsage.CacheCreationInputTokens()

	assert.True(t, inputSet, "input tokens should be set")
	// message_start: inputTokens is set to 20+5+3=28 (total)
	// message_delta without input_tokens field:
	//   - baseInputTokens = 28 (total) - 5 (old cache_read) - 3 (old cache_creation) = 20 (base)
	//   - Then add new cache: 20 + 7 (new cache_read) + 2 (new cache_creation) = 29
	assert.Equal(t, uint32(29), inputTokens, "input tokens should be 29 (20 base + 7 cache_read + 2 cache_creation)")
	assert.True(t, cachedSet, "cached tokens should be set")
	assert.Equal(t, uint32(7), cachedTokens, "cached tokens should be from message_delta (7)")
	assert.True(t, cacheCreationSet, "cache creation tokens should be set")
	assert.Equal(t, uint32(2), cacheCreationTokens, "cache creation tokens should be from message_delta (2)")
}

func TestAnthropicStreamParserTokenUsage_MessageDeltaInvalidJSON(t *testing.T) {
	// Test that message_delta with invalid JSON in usage fields returns an error
	parser := newAnthropicStreamParser("test-model")

	sseStream := `event: message_start
data: {"type":"message_start","message":{"id":"msg_test","type":"message","role":"assistant","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":0}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"input_tokens":"invalid"}}

event: message_stop
data: {"type":"message_stop"}
`

	_, _, _, _, err := parser.Process(strings.NewReader(sseStream), true, nil)
	// Should return error due to invalid JSON in usage field
	require.Error(t, err, "should return error for invalid JSON in message_delta usage")
	assert.Contains(t, err.Error(), "unmarshal message_delta usage fields", "error message should mention message_delta usage unmarshal")
}

func TestEffortAvailable(t *testing.T) {
	tests := []struct {
		name     string
		model    string
		expected bool
	}{
		{
			name:     "claude-opus-4-6-20250514 supported",
			model:    "claude-opus-4-6-20250514",
			expected: true,
		},
		{
			name:     "claude-sonnet-4-6-20250514 supported",
			model:    "claude-sonnet-4-6-20250514",
			expected: true,
		},
		{
			name:     "claude-opus-4-5-20250514 supported",
			model:    "claude-opus-4-5-20250514",
			expected: true,
		},
		{
			name:     "claude-opus-4-7 supported",
			model:    "claude-opus-4-7",
			expected: true,
		},
		{
			name:     "claude-mythos-preview supported",
			model:    "claude-mythos-preview",
			expected: true,
		},
		{
			name:     "claude-opus-5 supported",
			model:    "claude-opus-5",
			expected: true,
		},
		{
			name:     "claude-opus-5-5 supported",
			model:    "claude-opus-5-5",
			expected: true,
		},
		{
			name:     "claude-sonnet-5-5 supported",
			model:    "claude-sonnet-5-5",
			expected: true,
		},
		{
			name:     "claude-haiku-5-5 supported",
			model:    "claude-haiku-5-5",
			expected: true,
		},
		{
			name:     "claude-sonnet-4-5-20250514 not supported",
			model:    "claude-sonnet-4-5-20250514",
			expected: false,
		},
		{
			name:     "claude-haiku-4-5-20250514 not supported",
			model:    "claude-haiku-4-5-20250514",
			expected: false,
		},
		{
			name:     "claude-3-sonnet not supported",
			model:    "claude-3-sonnet",
			expected: false,
		},
		{
			name:     "empty model not supported",
			model:    "",
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := effortAvailable(tt.model)
			require.Equal(t, tt.expected, result)
		})
	}
}

func TestBuildAnthropicParamsWithStructuredOutput(t *testing.T) {
	tests := []struct {
		name           string
		apiSchema      filterapi.APISchemaName
		request        *openai.ChatCompletionRequest
		expectSchema   bool
		expectedSchema map[string]any
		expectErr      bool
	}{
		{
			name:      "structured output with json_schema on supported model",
			apiSchema: filterapi.APISchemaAWSAnthropic,
			request: &openai.ChatCompletionRequest{
				Model:               "claude-sonnet-4-5-20250514",
				MaxCompletionTokens: ptr.To(int64(1024)),
				Messages: []openai.ChatCompletionMessageParamUnion{
					{OfUser: &openai.ChatCompletionUserMessageParam{
						Role:    "user",
						Content: openai.StringOrUserRoleContentUnion{Value: "test"},
					}},
				},
				ResponseFormat: &openai.ChatCompletionResponseFormatUnion{
					OfJSONSchema: &openai.ChatCompletionResponseFormatJSONSchema{
						Type: "json_schema",
						JSONSchema: openai.ChatCompletionResponseFormatJSONSchemaJSONSchema{
							Name:   "test_schema",
							Schema: []byte(`{"type":"object","properties":{"name":{"type":"string"}}}`),
						},
					},
				},
			},
			expectSchema: true,
			expectedSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{
						"type": "string",
					},
				},
			},
		},
		{
			name:      "structured output rejected on unsupported model",
			apiSchema: filterapi.APISchemaAWSAnthropic,
			request: &openai.ChatCompletionRequest{
				Model:               "claude-3-sonnet",
				MaxCompletionTokens: ptr.To(int64(1024)),
				Messages: []openai.ChatCompletionMessageParamUnion{
					{OfUser: &openai.ChatCompletionUserMessageParam{
						Role:    "user",
						Content: openai.StringOrUserRoleContentUnion{Value: "test"},
					}},
				},
				ResponseFormat: &openai.ChatCompletionResponseFormatUnion{
					OfJSONSchema: &openai.ChatCompletionResponseFormatJSONSchema{
						Type: "json_schema",
						JSONSchema: openai.ChatCompletionResponseFormatJSONSchemaJSONSchema{
							Name:   "test_schema",
							Schema: []byte(`{"type":"object"}`),
						},
					},
				},
			},
			expectErr: true,
		},
		{
			name:      "no response format",
			apiSchema: filterapi.APISchemaAWSAnthropic,
			request: &openai.ChatCompletionRequest{
				Model:               "claude-sonnet-4-5-20250514",
				MaxCompletionTokens: ptr.To(int64(1024)),
				Messages: []openai.ChatCompletionMessageParamUnion{
					{OfUser: &openai.ChatCompletionUserMessageParam{
						Role:    "user",
						Content: openai.StringOrUserRoleContentUnion{Value: "test"},
					}},
				},
			},
			expectSchema: false,
		},
		{
			name:      "invalid json schema returns error",
			apiSchema: filterapi.APISchemaAWSAnthropic,
			request: &openai.ChatCompletionRequest{
				Model:               "claude-sonnet-4-5-20250514",
				MaxCompletionTokens: ptr.To(int64(1024)),
				Messages: []openai.ChatCompletionMessageParamUnion{
					{OfUser: &openai.ChatCompletionUserMessageParam{
						Role:    "user",
						Content: openai.StringOrUserRoleContentUnion{Value: "test"},
					}},
				},
				ResponseFormat: &openai.ChatCompletionResponseFormatUnion{
					OfJSONSchema: &openai.ChatCompletionResponseFormatJSONSchema{
						Type: "json_schema",
						JSONSchema: openai.ChatCompletionResponseFormatJSONSchemaJSONSchema{
							Name:   "invalid_schema",
							Schema: []byte(`{invalid json`),
						},
					},
				},
			},
			expectErr: true,
		},
		{
			name:      "structured output enabled on GCP for supported model",
			apiSchema: filterapi.APISchemaGCPAnthropic,
			request: &openai.ChatCompletionRequest{
				Model:               "claude-sonnet-4-6",
				MaxCompletionTokens: ptr.To(int64(1024)),
				Messages: []openai.ChatCompletionMessageParamUnion{
					{OfUser: &openai.ChatCompletionUserMessageParam{
						Role:    "user",
						Content: openai.StringOrUserRoleContentUnion{Value: "test"},
					}},
				},
				ResponseFormat: &openai.ChatCompletionResponseFormatUnion{
					OfJSONSchema: &openai.ChatCompletionResponseFormatJSONSchema{
						Type: "json_schema",
						JSONSchema: openai.ChatCompletionResponseFormatJSONSchemaJSONSchema{
							Name:   "test_schema",
							Schema: []byte(`{"type":"object","properties":{"name":{"type":"string"}}}`),
						},
					},
				},
			},
			expectSchema: true,
			expectedSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{
						"type": "string",
					},
				},
			},
		},
		{
			// claude-opus-4-8 is supported on GCP Vertex AI but not on AWS Bedrock
			// (InvokeModel), so structured output must be enabled here.
			name:      "structured output enabled on GCP for GCP-only model",
			apiSchema: filterapi.APISchemaGCPAnthropic,
			request: &openai.ChatCompletionRequest{
				Model:               "claude-opus-4-8",
				MaxCompletionTokens: ptr.To(int64(1024)),
				Messages: []openai.ChatCompletionMessageParamUnion{
					{OfUser: &openai.ChatCompletionUserMessageParam{
						Role:    "user",
						Content: openai.StringOrUserRoleContentUnion{Value: "test"},
					}},
				},
				ResponseFormat: &openai.ChatCompletionResponseFormatUnion{
					OfJSONSchema: &openai.ChatCompletionResponseFormatJSONSchema{
						Type: "json_schema",
						JSONSchema: openai.ChatCompletionResponseFormatJSONSchemaJSONSchema{
							Name:   "test_schema",
							Schema: []byte(`{"type":"object"}`),
						},
					},
				},
			},
			expectSchema: true,
			expectedSchema: map[string]any{
				"type": "object",
			},
		},
		{
			// Mirror of the case above: the same GCP-only model must NOT enable
			// structured output on the AWS Bedrock (InvokeModel) path.
			name:      "structured output rejected on AWS for GCP-only model",
			apiSchema: filterapi.APISchemaAWSAnthropic,
			request: &openai.ChatCompletionRequest{
				Model:               "claude-opus-4-8",
				MaxCompletionTokens: ptr.To(int64(1024)),
				Messages: []openai.ChatCompletionMessageParamUnion{
					{OfUser: &openai.ChatCompletionUserMessageParam{
						Role:    "user",
						Content: openai.StringOrUserRoleContentUnion{Value: "test"},
					}},
				},
				ResponseFormat: &openai.ChatCompletionResponseFormatUnion{
					OfJSONSchema: &openai.ChatCompletionResponseFormatJSONSchema{
						Type: "json_schema",
						JSONSchema: openai.ChatCompletionResponseFormatJSONSchemaJSONSchema{
							Name:   "test_schema",
							Schema: []byte(`{"type":"object"}`),
						},
					},
				},
			},
			expectErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			params, err := buildAnthropicParams(tt.request, tt.apiSchema, "")

			if tt.expectErr {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)
			require.NotNil(t, params)

			if tt.expectSchema {
				require.NotNil(t, params.OutputConfig.Format.Schema)
				require.Equal(t, constant.JSONSchema("json_schema"), params.OutputConfig.Format.Type)
				require.Equal(t, tt.expectedSchema, params.OutputConfig.Format.Schema)
			} else {
				require.Nil(t, params.OutputConfig.Format.Schema)
			}
		})
	}

	t.Run("structured output enabled via modelNameOverride when request model is custom", func(t *testing.T) {
		request := &openai.ChatCompletionRequest{
			Model:               "my-custom-model", // User-defined name that doesn't match any supported model identifier.
			MaxCompletionTokens: ptr.To(int64(1024)),
			Messages: []openai.ChatCompletionMessageParamUnion{
				{OfUser: &openai.ChatCompletionUserMessageParam{
					Role:    "user",
					Content: openai.StringOrUserRoleContentUnion{Value: "test"},
				}},
			},
			ResponseFormat: &openai.ChatCompletionResponseFormatUnion{
				OfJSONSchema: &openai.ChatCompletionResponseFormatJSONSchema{
					Type: "json_schema",
					JSONSchema: openai.ChatCompletionResponseFormatJSONSchemaJSONSchema{
						Name:   "test_schema",
						Schema: []byte(`{"type": "object", "properties": {"name": {"type": "string"}}}`),
					},
				},
			},
		}
		// The modelNameOverride contains a recognized model identifier.
		params, err := buildAnthropicParams(request, filterapi.APISchemaAWSAnthropic, "us.anthropic.claude-sonnet-4-5-20250514-v1:0")
		require.NoError(t, err)
		require.NotNil(t, params)
		require.NotNil(t, params.OutputConfig.Format.Schema)
		require.Equal(t, constant.JSONSchema("json_schema"), params.OutputConfig.Format.Type)
	})
}

func TestBuildAnthropicParamsPreservesStructuredOutputPropertyOrder(t *testing.T) {
	rawSchema := json.RawMessage(`{"type":"object","properties":{"zeta":{"type":"string"},"alpha":{"type":"integer"},"middle":{"type":"boolean"}},"required":["zeta","alpha","middle"]}`)
	request := &openai.ChatCompletionRequest{
		Model:               "claude-sonnet-4-6",
		MaxCompletionTokens: ptr.To(int64(1024)),
		Messages: []openai.ChatCompletionMessageParamUnion{
			{OfUser: &openai.ChatCompletionUserMessageParam{
				Role:    "user",
				Content: openai.StringOrUserRoleContentUnion{Value: "test"},
			}},
		},
		ResponseFormat: &openai.ChatCompletionResponseFormatUnion{
			OfJSONSchema: &openai.ChatCompletionResponseFormatJSONSchema{
				Type: "json_schema",
				JSONSchema: openai.ChatCompletionResponseFormatJSONSchemaJSONSchema{
					Name:   "ordered_schema",
					Schema: rawSchema,
				},
			},
		},
	}

	params, err := buildAnthropicParams(request, filterapi.APISchemaAWSAnthropic, "")
	require.NoError(t, err)

	body, err := json.Marshal(params)
	require.NoError(t, err)
	require.Contains(t, string(body), `"schema":`+string(rawSchema))
}

func TestBuildAnthropicParamsWithReasoningEffort(t *testing.T) {
	tests := []struct {
		name           string
		request        *openai.ChatCompletionRequest
		expectedEffort anthropic.OutputConfigEffort
	}{
		{
			name: "reasoning_effort low on supported model",
			request: &openai.ChatCompletionRequest{
				Model:               "claude-opus-4-5-20250514",
				MaxCompletionTokens: ptr.To(int64(1024)),
				ReasoningEffort:     openai.ReasoningEffortLow,
				Messages: []openai.ChatCompletionMessageParamUnion{
					{OfUser: &openai.ChatCompletionUserMessageParam{
						Role:    "user",
						Content: openai.StringOrUserRoleContentUnion{Value: "test"},
					}},
				},
			},
			expectedEffort: anthropic.OutputConfigEffortLow,
		},
		{
			name: "reasoning_effort medium on supported model",
			request: &openai.ChatCompletionRequest{
				Model:               "claude-opus-4-5-20250514",
				MaxCompletionTokens: ptr.To(int64(1024)),
				ReasoningEffort:     openai.ReasoningEffortMedium,
				Messages: []openai.ChatCompletionMessageParamUnion{
					{OfUser: &openai.ChatCompletionUserMessageParam{
						Role:    "user",
						Content: openai.StringOrUserRoleContentUnion{Value: "test"},
					}},
				},
			},
			expectedEffort: anthropic.OutputConfigEffortMedium,
		},
		{
			name: "reasoning_effort high on supported model",
			request: &openai.ChatCompletionRequest{
				Model:               "claude-opus-4-5-20250514",
				MaxCompletionTokens: ptr.To(int64(1024)),
				ReasoningEffort:     openai.ReasoningEffortHigh,
				Messages: []openai.ChatCompletionMessageParamUnion{
					{OfUser: &openai.ChatCompletionUserMessageParam{
						Role:    "user",
						Content: openai.StringOrUserRoleContentUnion{Value: "test"},
					}},
				},
			},
			expectedEffort: anthropic.OutputConfigEffortHigh,
		},
		{
			name: "reasoning_effort xhigh on supported model",
			request: &openai.ChatCompletionRequest{
				Model:               "claude-opus-4-7",
				MaxCompletionTokens: ptr.To(int64(1024)),
				ReasoningEffort:     openai.ReasoningEffortXhigh,
				Messages: []openai.ChatCompletionMessageParamUnion{
					{OfUser: &openai.ChatCompletionUserMessageParam{
						Role:    "user",
						Content: openai.StringOrUserRoleContentUnion{Value: "test"},
					}},
				},
			},
			expectedEffort: anthropic.OutputConfigEffort(openai.ReasoningEffortXhigh),
		},
		{
			name: "reasoning_effort max on supported model",
			request: &openai.ChatCompletionRequest{
				Model:               "claude-opus-4-6",
				MaxCompletionTokens: ptr.To(int64(1024)),
				ReasoningEffort:     openai.ReasoningEffortMax,
				Messages: []openai.ChatCompletionMessageParamUnion{
					{OfUser: &openai.ChatCompletionUserMessageParam{
						Role:    "user",
						Content: openai.StringOrUserRoleContentUnion{Value: "test"},
					}},
				},
			},
			expectedEffort: anthropic.OutputConfigEffortMax,
		},
		{
			name: "reasoning_effort skipped on unsupported model claude-3-sonnet",
			request: &openai.ChatCompletionRequest{
				Model:               "claude-3-sonnet",
				MaxCompletionTokens: ptr.To(int64(1024)),
				ReasoningEffort:     openai.ReasoningEffortHigh,
				Messages: []openai.ChatCompletionMessageParamUnion{
					{OfUser: &openai.ChatCompletionUserMessageParam{
						Role:    "user",
						Content: openai.StringOrUserRoleContentUnion{Value: "test"},
					}},
				},
			},
			expectedEffort: "",
		},
		{
			name: "reasoning_effort skipped on unsupported model claude-sonnet-4-5",
			request: &openai.ChatCompletionRequest{
				Model:               "claude-sonnet-4-5-20250514",
				MaxCompletionTokens: ptr.To(int64(1024)),
				ReasoningEffort:     openai.ReasoningEffortHigh,
				Messages: []openai.ChatCompletionMessageParamUnion{
					{OfUser: &openai.ChatCompletionUserMessageParam{
						Role:    "user",
						Content: openai.StringOrUserRoleContentUnion{Value: "test"},
					}},
				},
			},
			expectedEffort: "",
		},
		{
			name: "no reasoning_effort set",
			request: &openai.ChatCompletionRequest{
				Model:               "claude-opus-4-5-20250514",
				MaxCompletionTokens: ptr.To(int64(1024)),
				Messages: []openai.ChatCompletionMessageParamUnion{
					{OfUser: &openai.ChatCompletionUserMessageParam{
						Role:    "user",
						Content: openai.StringOrUserRoleContentUnion{Value: "test"},
					}},
				},
			},
			expectedEffort: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			params, err := buildAnthropicParams(tt.request, filterapi.APISchemaAWSAnthropic, "")
			require.NoError(t, err)
			require.NotNil(t, params)
			require.Equal(t, tt.expectedEffort, params.OutputConfig.Effort)
		})
	}

	t.Run("unsupported reasoning_effort returns error", func(t *testing.T) {
		request := &openai.ChatCompletionRequest{
			Model:               "claude-opus-4-5-20250514",
			MaxCompletionTokens: ptr.To(int64(1024)),
			ReasoningEffort:     "invalid",
			Messages: []openai.ChatCompletionMessageParamUnion{
				{OfUser: &openai.ChatCompletionUserMessageParam{
					Role:    "user",
					Content: openai.StringOrUserRoleContentUnion{Value: "test"},
				}},
			},
		}
		_, err := buildAnthropicParams(request, filterapi.APISchemaAWSAnthropic, "")
		require.Error(t, err)
		require.ErrorIs(t, err, internalapi.ErrInvalidRequestBody)
		require.Contains(t, err.Error(), "unsupported reasoning effort level")
	})

	t.Run("reasoning_effort enabled via modelNameOverride when request model is custom", func(t *testing.T) {
		request := &openai.ChatCompletionRequest{
			Model:               "my-custom-model", // User-defined name that doesn't match effort models.
			MaxCompletionTokens: ptr.To(int64(1024)),
			ReasoningEffort:     openai.ReasoningEffortHigh,
			Messages: []openai.ChatCompletionMessageParamUnion{
				{OfUser: &openai.ChatCompletionUserMessageParam{
					Role:    "user",
					Content: openai.StringOrUserRoleContentUnion{Value: "test"},
				}},
			},
		}
		// The modelNameOverride contains a recognized model identifier.
		params, err := buildAnthropicParams(request, filterapi.APISchemaAWSAnthropic, "us.anthropic.claude-opus-4-5-20250514-v1:0")
		require.NoError(t, err)
		require.NotNil(t, params)
		require.Equal(t, anthropic.OutputConfigEffortHigh, params.OutputConfig.Effort)
	})

	t.Run("reasoning_effort skipped when modelNameOverride is unsupported model", func(t *testing.T) {
		request := &openai.ChatCompletionRequest{
			Model:               "claude-opus-4-5-20250514", // Request model matches, but override doesn't.
			MaxCompletionTokens: ptr.To(int64(1024)),
			ReasoningEffort:     openai.ReasoningEffortHigh,
			Messages: []openai.ChatCompletionMessageParamUnion{
				{OfUser: &openai.ChatCompletionUserMessageParam{
					Role:    "user",
					Content: openai.StringOrUserRoleContentUnion{Value: "test"},
				}},
			},
		}
		// The modelNameOverride points to an unsupported model.
		params, err := buildAnthropicParams(request, filterapi.APISchemaAWSAnthropic, "us.anthropic.claude-3-sonnet-20240229-v1:0")
		require.NoError(t, err)
		require.NotNil(t, params)
		require.Equal(t, anthropic.OutputConfigEffort(""), params.OutputConfig.Effort)
	})
}

func TestBuildAnthropicParamsReasoningEffortThinking(t *testing.T) {
	adaptiveSummarized := `{"type":"adaptive","display":"summarized"}`
	userMessages := []openai.ChatCompletionMessageParamUnion{
		{OfUser: &openai.ChatCompletionUserMessageParam{
			Role:    "user",
			Content: openai.StringOrUserRoleContentUnion{Value: "test"},
		}},
	}
	// Sampling values held in variables so the comparisons run on float64 values, not constants.
	temperatureLow, temperatureOne := 0.2, 1.0
	topPLow, topPAtMin, topPBelowMin := 0.5, 0.95, 0.1*9.4
	tests := []struct {
		name              string
		model             string
		modelNameOverride internalapi.ModelNameOverride
		effort            openai.ReasoningEffort
		thinking          *openai.ThinkingUnion
		temperature       *float64
		topP              *float64
		// expectedEffort is the output_config.effort sent; "" means not sent.
		expectedEffort anthropic.OutputConfigEffort
		// expectedThinking is the JSON of the thinking config sent; "" means not sent.
		expectedThinking string
	}{
		{name: "sonnet-4-6 medium adds adaptive thinking", model: "claude-sonnet-4-6", effort: openai.ReasoningEffortMedium, expectedEffort: anthropic.OutputConfigEffortMedium, expectedThinking: adaptiveSummarized},
		{name: "opus-4-6 high adds adaptive thinking", model: "claude-opus-4-6", effort: openai.ReasoningEffortHigh, expectedEffort: anthropic.OutputConfigEffortHigh, expectedThinking: adaptiveSummarized},
		{name: "opus-4-7 xhigh adds adaptive thinking", model: "claude-opus-4-7", effort: openai.ReasoningEffortXhigh, expectedEffort: anthropic.OutputConfigEffortXhigh, expectedThinking: adaptiveSummarized},
		{name: "opus-4-8 low adds adaptive thinking", model: "claude-opus-4-8", effort: openai.ReasoningEffortLow, expectedEffort: anthropic.OutputConfigEffortLow, expectedThinking: adaptiveSummarized},
		{name: "Bedrock model ID via override adds adaptive thinking", model: "my-alias", modelNameOverride: "us.anthropic.claude-sonnet-4-6", effort: openai.ReasoningEffortHigh, expectedEffort: anthropic.OutputConfigEffortHigh, expectedThinking: adaptiveSummarized},
		{name: "sonnet-5 thinks by default, so only effort is sent", model: "claude-sonnet-5", effort: openai.ReasoningEffortHigh, expectedEffort: anthropic.OutputConfigEffortHigh},
		{name: "opus-5-5 thinks by default, so only effort is sent", model: "claude-opus-5-5", effort: openai.ReasoningEffortMedium, expectedEffort: anthropic.OutputConfigEffortMedium},
		{name: "opus-4-5 has no adaptive thinking, so only effort is sent", model: "claude-opus-4-5", effort: openai.ReasoningEffortHigh, expectedEffort: anthropic.OutputConfigEffortHigh},
		{name: "no reasoning_effort sends neither", model: "claude-sonnet-4-6"},
		{
			name: "caller thinking config is kept", model: "claude-sonnet-4-6", effort: openai.ReasoningEffortHigh,
			thinking:       &openai.ThinkingUnion{OfEnabled: &openai.ThinkingEnabled{Type: "enabled", BudgetTokens: 2048}},
			expectedEffort: anthropic.OutputConfigEffortHigh, expectedThinking: `{"budget_tokens":2048,"type":"enabled"}`,
		},
		{
			name: "caller disabled thinking is kept", model: "claude-opus-4-7", effort: openai.ReasoningEffortLow,
			thinking:       &openai.ThinkingUnion{OfDisabled: &openai.ThinkingDisabled{Type: "disabled"}},
			expectedEffort: anthropic.OutputConfigEffortLow, expectedThinking: `{"type":"disabled"}`,
		},
		{name: "temperature other than 1 keeps effort only", model: "claude-sonnet-4-6", effort: openai.ReasoningEffortHigh, temperature: &temperatureLow, expectedEffort: anthropic.OutputConfigEffortHigh},
		{name: "temperature 1 adds adaptive thinking", model: "claude-sonnet-4-6", effort: openai.ReasoningEffortHigh, temperature: &temperatureOne, expectedEffort: anthropic.OutputConfigEffortHigh, expectedThinking: adaptiveSummarized},
		{name: "top_p below 0.95 keeps effort only", model: "claude-sonnet-4-6", effort: openai.ReasoningEffortHigh, topP: &topPLow, expectedEffort: anthropic.OutputConfigEffortHigh},
		{name: "top_p just below 0.95 keeps effort only", model: "claude-sonnet-4-6", effort: openai.ReasoningEffortHigh, topP: &topPBelowMin, expectedEffort: anthropic.OutputConfigEffortHigh},
		{name: "top_p 0.95 adds adaptive thinking", model: "claude-sonnet-4-6", effort: openai.ReasoningEffortHigh, topP: &topPAtMin, expectedEffort: anthropic.OutputConfigEffortHigh, expectedThinking: adaptiveSummarized},
		{name: "none on sonnet-4-6 sends neither", model: "claude-sonnet-4-6", effort: openai.ReasoningEffortNone},
		{
			name: "none with caller thinking keeps the caller config only", model: "claude-opus-4-6", effort: openai.ReasoningEffortNone,
			thinking:         &openai.ThinkingUnion{OfAdaptive: &openai.ThinkingAdaptive{Type: "adaptive"}},
			expectedThinking: `{"type":"adaptive"}`,
		},
	}
	for _, tt := range tests {
		for _, schema := range []filterapi.APISchemaName{filterapi.APISchemaAWSAnthropic, filterapi.APISchemaGCPAnthropic} {
			t.Run(tt.name+"/"+string(schema), func(t *testing.T) {
				req := &openai.ChatCompletionRequest{
					Model:           tt.model,
					ReasoningEffort: tt.effort,
					Thinking:        tt.thinking,
					Temperature:     tt.temperature,
					TopP:            tt.topP,
					Messages:        userMessages,
				}
				params, err := buildAnthropicParams(req, schema, tt.modelNameOverride)
				require.NoError(t, err)
				require.Equal(t, tt.expectedEffort, params.OutputConfig.Effort)
				body, err := json.Marshal(params)
				require.NoError(t, err)
				thinking := gjson.GetBytes(body, "thinking")
				if tt.expectedThinking == "" {
					require.False(t, thinking.Exists(), "thinking: %s", thinking.Raw)
				} else {
					require.JSONEq(t, tt.expectedThinking, thinking.Raw)
				}
			})
		}
	}

	t.Run("translated request bodies carry effort and adaptive thinking", func(t *testing.T) {
		translators := map[string]OpenAIChatCompletionTranslator{
			"GCPAnthropic": NewChatCompletionOpenAIToGCPAnthropicTranslator("", ""),
			"AWSAnthropic": NewChatCompletionOpenAIToAWSAnthropicTranslator("", ""),
		}
		for name, translator := range translators {
			req := &openai.ChatCompletionRequest{Model: "claude-sonnet-4-6", ReasoningEffort: openai.ReasoningEffortMedium, Messages: userMessages}
			_, body, err := translator.RequestBody(nil, req, false)
			require.NoError(t, err, name)
			require.Equal(t, "medium", gjson.GetBytes(body, "output_config.effort").String(), name)
			require.JSONEq(t, adaptiveSummarized, gjson.GetBytes(body, "thinking").Raw, name)
		}
	})
	t.Run("none still errors on models that think by default", func(t *testing.T) {
		req := &openai.ChatCompletionRequest{Model: "claude-opus-5", ReasoningEffort: openai.ReasoningEffortNone, Messages: userMessages}
		_, err := buildAnthropicParams(req, filterapi.APISchemaGCPAnthropic, "")
		require.ErrorIs(t, err, internalapi.ErrInvalidRequestBody)
	})
	t.Run("minimal still errors on sonnet-4-6", func(t *testing.T) {
		req := &openai.ChatCompletionRequest{Model: "claude-sonnet-4-6", ReasoningEffort: openai.ReasoningEffortMinimal, Messages: userMessages}
		_, err := buildAnthropicParams(req, filterapi.APISchemaGCPAnthropic, "")
		require.ErrorIs(t, err, internalapi.ErrInvalidRequestBody)
	})
}

func TestAnthropicStreamParser_StreamingTokenUsage(t *testing.T) {
	tests := []struct {
		name                        string
		events                      string
		expectedInputTokens         uint32
		expectedOutputTokens        uint32
		expectedTotalTokens         uint32
		expectedCachedTokens        uint32
		expectedCacheCreationTokens uint32
	}{
		{
			name: "with cache tokens",
			events: `event: message_start
data: {"type": "message_start", "message": {"id": "msg_abc123", "type": "message", "role": "assistant", "content": [], "model": "claude-sonnet-4-6", "usage": {"input_tokens": 678, "cache_read_input_tokens": 13363, "cache_creation_input_tokens": 0, "output_tokens": 1}}}

event: content_block_start
data: {"type": "content_block_start", "index": 0, "content_block": {"type": "text", "text": ""}}

event: content_block_delta
data: {"type": "content_block_delta", "index": 0, "delta": {"type": "text_delta", "text": "Hi"}}

event: content_block_stop
data: {"type": "content_block_stop", "index": 0}

event: message_delta
data: {"type": "message_delta", "delta": {"stop_reason": "end_turn"}, "usage": {"input_tokens": 678, "cache_read_input_tokens": 13363, "cache_creation_input_tokens": 0, "output_tokens": 5}}

event: message_stop
data: {"type": "message_stop"}

`,
			expectedInputTokens:         14041, // 678 + 13363 + 0
			expectedOutputTokens:        5,
			expectedTotalTokens:         14046, // 14041 + 5
			expectedCachedTokens:        13363,
			expectedCacheCreationTokens: 0,
		},
		{
			name: "without cache tokens",
			events: `event: message_start
data: {"type": "message_start", "message": {"id": "msg_abc456", "type": "message", "role": "assistant", "content": [], "model": "claude-sonnet-4-6", "usage": {"input_tokens": 100, "cache_read_input_tokens": 0, "cache_creation_input_tokens": 0, "output_tokens": 1}}}

event: content_block_start
data: {"type": "content_block_start", "index": 0, "content_block": {"type": "text", "text": ""}}

event: content_block_delta
data: {"type": "content_block_delta", "index": 0, "delta": {"type": "text_delta", "text": "Hello"}}

event: content_block_stop
data: {"type": "content_block_stop", "index": 0}

event: message_delta
data: {"type": "message_delta", "delta": {"stop_reason": "end_turn"}, "usage": {"input_tokens": 100, "cache_read_input_tokens": 0, "cache_creation_input_tokens": 0, "output_tokens": 10}}

event: message_stop
data: {"type": "message_stop"}

`,
			expectedInputTokens:         100,
			expectedOutputTokens:        10,
			expectedTotalTokens:         110,
			expectedCachedTokens:        0,
			expectedCacheCreationTokens: 0,
		},
		{
			name: "with cache creation tokens",
			events: `event: message_start
data: {"type": "message_start", "message": {"id": "msg_abc789", "type": "message", "role": "assistant", "content": [], "model": "claude-sonnet-4-6", "usage": {"input_tokens": 200, "cache_read_input_tokens": 0, "cache_creation_input_tokens": 5000, "output_tokens": 1}}}

event: content_block_start
data: {"type": "content_block_start", "index": 0, "content_block": {"type": "text", "text": ""}}

event: content_block_delta
data: {"type": "content_block_delta", "index": 0, "delta": {"type": "text_delta", "text": "Response"}}

event: content_block_stop
data: {"type": "content_block_stop", "index": 0}

event: message_delta
data: {"type": "message_delta", "delta": {"stop_reason": "end_turn"}, "usage": {"input_tokens": 200, "cache_read_input_tokens": 0, "cache_creation_input_tokens": 5000, "output_tokens": 8}}

event: message_stop
data: {"type": "message_stop"}

`,
			expectedInputTokens:         5200, // 200 + 5000 + 0
			expectedOutputTokens:        8,
			expectedTotalTokens:         5208, // 5200 + 8
			expectedCachedTokens:        0,
			expectedCacheCreationTokens: 5000,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parser := newAnthropicStreamParser("claude-sonnet-4-6")

			// Feed each event block separately (simulating chunked SSE delivery),
			// with the last chunk marked as endOfStream.
			chunks := splitSSEEvents(tt.events)
			var tokenUsage metrics.TokenUsage
			for i, chunk := range chunks {
				endOfStream := i == len(chunks)-1
				_, _, usage, _, err := parser.Process(strings.NewReader(chunk), endOfStream, nil)
				require.NoError(t, err)
				if endOfStream {
					tokenUsage = usage
				}
			}

			inputTokens, inputSet := tokenUsage.InputTokens()
			assert.True(t, inputSet, "InputTokens should be set")
			assert.Equal(t, tt.expectedInputTokens, inputTokens, "InputTokens mismatch")

			outputTokens, outputSet := tokenUsage.OutputTokens()
			assert.True(t, outputSet, "OutputTokens should be set")
			assert.Equal(t, tt.expectedOutputTokens, outputTokens, "OutputTokens mismatch")

			totalTokens, totalSet := tokenUsage.TotalTokens()
			assert.True(t, totalSet, "TotalTokens should be set")
			assert.Equal(t, tt.expectedTotalTokens, totalTokens, "TotalTokens mismatch")

			cachedTokens, cachedSet := tokenUsage.CachedInputTokens()
			assert.True(t, cachedSet, "CachedInputTokens should be set")
			assert.Equal(t, tt.expectedCachedTokens, cachedTokens, "CachedInputTokens mismatch")

			cacheCreation, cacheCreationSet := tokenUsage.CacheCreationInputTokens()
			assert.True(t, cacheCreationSet, "CacheCreationInputTokens should be set")
			assert.Equal(t, tt.expectedCacheCreationTokens, cacheCreation, "CacheCreationInputTokens mismatch")
		})
	}
}

func splitSSEEvents(data string) []string {
	parts := strings.Split(data, "\n\n")
	var events []string
	for _, p := range parts {
		trimmed := strings.TrimSpace(p)
		if trimmed != "" {
			events = append(events, p+"\n\n")
		}
	}
	return events
}

func TestOpenAIToAnthropicMessages_ToolResultCacheControl(t *testing.T) {
	ephemeral := anthropic.CacheControlEphemeralParam{Type: constant.ValueOf[constant.Ephemeral]()}

	t.Run("string content with message-level cache_control", func(t *testing.T) {
		msgs, system, err := openAIToAnthropicMessages([]openai.ChatCompletionMessageParamUnion{
			{OfTool: &openai.ChatCompletionToolMessageParam{
				Role:       openai.ChatMessageRoleTool,
				ToolCallID: "toolu_1",
				Content:    openai.ContentUnion{Value: "search results"},
				AnthropicContentFields: &openai.AnthropicContentFields{
					CacheControl: ephemeral,
				},
			}},
		})
		require.NoError(t, err)
		require.Empty(t, system)
		require.Len(t, msgs, 1)
		require.Len(t, msgs[0].Content, 1)
		require.NotNil(t, msgs[0].Content[0].OfToolResult)
		require.Equal(t, "toolu_1", msgs[0].Content[0].OfToolResult.ToolUseID)
		require.Equal(t, ephemeral, msgs[0].Content[0].OfToolResult.CacheControl)
	})

	t.Run("multipart content with message-level cache_control", func(t *testing.T) {
		msgs, _, err := openAIToAnthropicMessages([]openai.ChatCompletionMessageParamUnion{
			{OfTool: &openai.ChatCompletionToolMessageParam{
				Role:       openai.ChatMessageRoleTool,
				ToolCallID: "toolu_2",
				Content: openai.ContentUnion{Value: []openai.ChatCompletionContentPartTextParam{
					{Type: "text", Text: "part one"},
					{Type: "text", Text: "part two"},
				}},
				AnthropicContentFields: &openai.AnthropicContentFields{
					CacheControl: ephemeral,
				},
			}},
		})
		require.NoError(t, err)
		require.Len(t, msgs, 1)
		require.NotNil(t, msgs[0].Content[0].OfToolResult)
		require.Equal(t, ephemeral, msgs[0].Content[0].OfToolResult.CacheControl)
		require.Len(t, msgs[0].Content[0].OfToolResult.Content, 2)
	})

	t.Run("consecutive tool results preserve per-message cache markers", func(t *testing.T) {
		msgs, _, err := openAIToAnthropicMessages([]openai.ChatCompletionMessageParamUnion{
			{OfTool: &openai.ChatCompletionToolMessageParam{
				Role:       openai.ChatMessageRoleTool,
				ToolCallID: "toolu_a",
				Content:    openai.ContentUnion{Value: "first"},
			}},
			{OfTool: &openai.ChatCompletionToolMessageParam{
				Role:       openai.ChatMessageRoleTool,
				ToolCallID: "toolu_b",
				Content:    openai.ContentUnion{Value: "second"},
				AnthropicContentFields: &openai.AnthropicContentFields{
					CacheControl: ephemeral,
				},
			}},
		})
		require.NoError(t, err)
		require.Len(t, msgs, 1)
		require.Len(t, msgs[0].Content, 2)
		require.Equal(t, anthropic.CacheControlEphemeralParam{}, msgs[0].Content[0].OfToolResult.CacheControl)
		require.Equal(t, ephemeral, msgs[0].Content[1].OfToolResult.CacheControl)
	})

	t.Run("unmarked tool result has no cache_control", func(t *testing.T) {
		msgs, _, err := openAIToAnthropicMessages([]openai.ChatCompletionMessageParamUnion{
			{OfTool: &openai.ChatCompletionToolMessageParam{
				Role:       openai.ChatMessageRoleTool,
				ToolCallID: "toolu_plain",
				Content:    openai.ContentUnion{Value: "plain result"},
			}},
		})
		require.NoError(t, err)
		require.Equal(t, anthropic.CacheControlEphemeralParam{}, msgs[0].Content[0].OfToolResult.CacheControl)
	})

	t.Run("content-part cache_control still applies when message-level is absent", func(t *testing.T) {
		msgs, _, err := openAIToAnthropicMessages([]openai.ChatCompletionMessageParamUnion{
			{OfTool: &openai.ChatCompletionToolMessageParam{
				Role:       openai.ChatMessageRoleTool,
				ToolCallID: "toolu_part",
				Content: openai.ContentUnion{Value: []openai.ChatCompletionContentPartTextParam{
					{
						Type: "text",
						Text: "cached via content part",
						AnthropicContentFields: &openai.AnthropicContentFields{
							CacheControl: ephemeral,
						},
					},
				}},
			}},
		})
		require.NoError(t, err)
		require.Equal(t, ephemeral, msgs[0].Content[0].OfToolResult.CacheControl)
	})
}

// The space after the SSE field colon is optional per the specification, and some
// Anthropic-compatible backends omit it on both "event:" and "data:" lines. The
// parser must still recognize the events and yield usage.
func TestAnthropicStreamParser_NoSpaceAfterColon(t *testing.T) {
	p := newAnthropicStreamParser("claude-sonnet-4-5")

	const stream = `event:message_start
data:{"type":"message_start","message":{"id":"msg_01","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[],"usage":{"input_tokens":9,"cache_read_input_tokens":1,"cache_creation_input_tokens":0,"output_tokens":0}}}

event:message_delta
data:{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":16}}

event:message_stop
data:{"type":"message_stop"}

`

	_, _, tokenUsage, _, err := p.Process(strings.NewReader(stream), true, nil)
	require.NoError(t, err)

	input, ok := tokenUsage.InputTokens()
	require.True(t, ok, "input tokens were not extracted")
	require.Equal(t, uint32(10), input)
	output, ok := tokenUsage.OutputTokens()
	require.True(t, ok, "output tokens were not extracted")
	require.Equal(t, uint32(16), output)
}

// TestAnthropicStreamParser_Thinking asserts that extended thinking is kept out of
// the answer: thinking_delta text reaches delta.reasoning_content, the signature from
// signature_delta and the data of a redacted_thinking block reach delta.thinking_blocks,
// and only text_delta reaches delta.content. The first chunk carries the assistant role
// even though it is a reasoning chunk. See issue #3135.
func TestAnthropicStreamParser_Thinking(t *testing.T) {
	const (
		messageStart = `event: message_start
data: {"type":"message_start","message":{"id":"msg_01","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[],"usage":{"input_tokens":9,"output_tokens":0}}}

`
		answer = `event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"4"}}

event: content_block_stop
data: {"type":"content_block_stop","index":1}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":16}}

event: message_stop
data: {"type":"message_stop"}

`
	)
	tests := []struct {
		name               string
		thinking           string
		wantReasoning      []string
		wantThinkingBlocks []openai.ThinkingBlock
	}{
		{
			name: "thinking with signature",
			thinking: `event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Let me work through it. "}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Two plus two is four."}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"c2ln"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

`,
			wantReasoning:      []string{"Let me work through it. ", "Two plus two is four."},
			wantThinkingBlocks: []openai.ThinkingBlock{{Type: "thinking", Signature: "c2ln"}},
		},
		{
			name: "redacted thinking",
			thinking: `event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"redacted_thinking","data":"ZW5jcnlwdGVk"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

`,
			wantThinkingBlocks: []openai.ThinkingBlock{{Type: "redacted_thinking", Data: "ZW5jcnlwdGVk"}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := newAnthropicStreamParser("claude-sonnet-4-5")
			_, body, _, _, err := p.Process(strings.NewReader(messageStart+tc.thinking+answer), true, nil)
			require.NoError(t, err)

			require.Equal(t, []string{"4"}, streamedContent(t, body), "thinking must not leak into content")
			require.Equal(t, tc.wantReasoning, streamedReasoning(t, body))
			require.Equal(t, tc.wantThinkingBlocks, streamedThinkingBlocks(t, body))

			deltas := streamedDeltas(t, body)
			require.NotEmpty(t, deltas)
			require.Equal(t, openai.ChatMessageRoleAssistant, deltas[0].Role, "first chunk carries the role")
			for _, d := range deltas[1:] {
				require.Empty(t, d.Role, "only the first chunk carries the role")
			}
		})
	}
}

// TestAnthropicStreamParser_Refusal asserts that an Anthropic refusal maps to finish_reason content_filter and that the stop_details explanation and category reach the final OpenAI chunk only when present, so callers can tell refusal types apart without parsing the free-text explanation.
func TestAnthropicStreamParser_Refusal(t *testing.T) {
	tests := []struct {
		name             string
		stopDetails      string
		expectedRefusal  *string
		expectedCategory *string
	}{
		{
			name:             "with category and explanation",
			stopDetails:      `{"type":"refusal","category":"cyber","explanation":"This request was declined."}`,
			expectedRefusal:  ptr.To("This request was declined."),
			expectedCategory: ptr.To("cyber"),
		},
		{
			name:        "null category and explanation",
			stopDetails: `{"type":"refusal","category":null,"explanation":null}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := newAnthropicStreamParser("claude-sonnet-4-5")

			stream := `event: message_start
data: {"type":"message_start","message":{"id":"msg_01","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[],"usage":{"input_tokens":9,"output_tokens":0}}}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"refusal","stop_details":` + tt.stopDetails + `},"usage":{"output_tokens":3}}

event: message_stop
data: {"type":"message_stop"}

`

			_, body, _, _, err := p.Process(strings.NewReader(stream), true, nil)
			require.NoError(t, err)

			var final *openai.ChatCompletionResponseChunkChoice
			for line := range strings.SplitSeq(string(body), "\n") {
				payload, ok := strings.CutPrefix(line, "data: ")
				if !ok || payload == "[DONE]" {
					continue
				}
				var chunk openai.ChatCompletionResponseChunk
				require.NoError(t, json.Unmarshal([]byte(payload), &chunk), "payload: %s", payload)
				for i := range chunk.Choices {
					if chunk.Choices[i].FinishReason != "" {
						final = &chunk.Choices[i]
					}
				}
			}
			require.NotNil(t, final, "no chunk carried a finish_reason")
			require.Equal(t, openai.ChatCompletionChoicesFinishReasonContentFilter, final.FinishReason)
			require.NotNil(t, final.Delta)
			require.Equal(t, tt.expectedRefusal, final.Delta.Refusal)
			require.Equal(t, tt.expectedCategory, final.Delta.RefusalCategory)
		})
	}
}

func TestMessageToChatCompletion_RefusalKeepsStopDetails(t *testing.T) {
	var msg anthropic.Message
	require.NoError(t, json.Unmarshal([]byte(`{"id":"msg_01","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[{"type":"text","text":"Partial answer"}],"stop_reason":"refusal","stop_details":{"type":"refusal","category":"cyber","explanation":"This request was declined."},"usage":{"input_tokens":9,"output_tokens":3}}`), &msg))
	resp, _, err := messageToChatCompletion(&msg, "claude-sonnet-4-5")
	require.NoError(t, err)
	require.Len(t, resp.Choices, 1)
	require.Equal(t, ptr.To("This request was declined."), resp.Choices[0].Message.Refusal)
	require.Equal(t, ptr.To("cyber"), resp.Choices[0].Message.RefusalCategory)
	require.Equal(t, ptr.To("Partial answer"), resp.Choices[0].Message.Content)
}

func TestMessageToChatCompletion_Refusal(t *testing.T) {
	var msg anthropic.Message
	require.NoError(t, json.Unmarshal([]byte(`{"id":"msg_01","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[],"stop_reason":"refusal","stop_details":{"type":"refusal","category":"cyber","explanation":"This request was declined."},"usage":{"input_tokens":9,"output_tokens":3}}`), &msg))

	resp, _, err := messageToChatCompletion(&msg, "claude-sonnet-4-5")
	require.NoError(t, err)
	require.Len(t, resp.Choices, 1)
	require.Equal(t, openai.ChatCompletionChoicesFinishReasonContentFilter, resp.Choices[0].FinishReason)
	require.Equal(t, ptr.To("This request was declined."), resp.Choices[0].Message.Refusal)
	require.Equal(t, ptr.To("cyber"), resp.Choices[0].Message.RefusalCategory)
}

// TestMessageToChatCompletion_RefusalWithoutCategory covers a refusal that does not map to a named category, where Anthropic returns null category and explanation: neither refusal nor refusal_category is emitted, and content_filter still signals it.
func TestMessageToChatCompletion_RefusalWithoutCategory(t *testing.T) {
	var msg anthropic.Message
	require.NoError(t, json.Unmarshal([]byte(`{"id":"msg_01","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[],"stop_reason":"refusal","stop_details":{"type":"refusal","category":null,"explanation":null},"usage":{"input_tokens":9,"output_tokens":0}}`), &msg))

	resp, _, err := messageToChatCompletion(&msg, "claude-sonnet-4-5")
	require.NoError(t, err)
	require.Len(t, resp.Choices, 1)
	require.Equal(t, openai.ChatCompletionChoicesFinishReasonContentFilter, resp.Choices[0].FinishReason)
	require.Nil(t, resp.Choices[0].Message.Refusal)
	require.Nil(t, resp.Choices[0].Message.RefusalCategory)
}

// streamedDeltas returns the deltas of every choice in an OpenAI SSE stream that
// carry assistant output, in order. Keep-alive chunks with empty deltas are skipped.
func streamedDeltas(t *testing.T, body []byte) []*openai.ChatCompletionResponseChunkChoiceDelta {
	t.Helper()
	var out []*openai.ChatCompletionResponseChunkChoiceDelta
	for line := range strings.SplitSeq(string(body), "\n") {
		payload, ok := strings.CutPrefix(line, "data: ")
		if !ok || payload == "[DONE]" {
			continue
		}
		var chunk openai.ChatCompletionResponseChunk
		require.NoError(t, json.Unmarshal([]byte(payload), &chunk), "payload: %s", payload)
		for _, c := range chunk.Choices {
			if c.Delta != nil && hasMessagePayload(c.Delta) {
				out = append(out, c.Delta)
			}
		}
	}
	return out
}

// streamedContent collects the non-empty delta.content values from an
// OpenAI SSE stream, in order.
func streamedContent(t *testing.T, body []byte) []string {
	t.Helper()
	var out []string
	for _, d := range streamedDeltas(t, body) {
		if d.Content != nil && *d.Content != "" {
			out = append(out, *d.Content)
		}
	}
	return out
}

// streamedReasoning collects the non-empty delta.reasoning_content values from an
// OpenAI SSE stream, in order.
func streamedReasoning(t *testing.T, body []byte) []string {
	t.Helper()
	var out []string
	for _, d := range streamedDeltas(t, body) {
		if d.ReasoningContent != nil && d.ReasoningContent.Text != "" {
			out = append(out, d.ReasoningContent.Text)
		}
	}
	return out
}

// streamedThinkingBlocks collects the delta.thinking_blocks from an OpenAI SSE
// stream, in order.
func streamedThinkingBlocks(t *testing.T, body []byte) []openai.ThinkingBlock {
	t.Helper()
	var out []openai.ThinkingBlock
	for _, d := range streamedDeltas(t, body) {
		out = append(out, d.ThinkingBlocks...)
	}
	return out
}

func TestAnthropicStreamParser_ErrorEvent(t *testing.T) {
	const wantErrorEvent = "data: {\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n"
	tests := []struct {
		name   string
		stream string
	}{
		{
			name: "error only",
			stream: `event: error
data: {"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}

`,
		},
		{
			name: "message start followed by error",
			stream: `event: message_start
data: {"type":"message_start","message":{"id":"msg_01","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[],"usage":{"input_tokens":9,"output_tokens":0}}}

event: error
data: {"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}

`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := newAnthropicStreamParser("claude-sonnet-4-5")
			_, body, _, _, err := p.Process(strings.NewReader(tt.stream), false, nil)

			var streamErr *StreamOverloadedError
			require.ErrorAs(t, err, &streamErr)
			var anthropicErr *anthropicStreamError
			require.ErrorAs(t, err, &anthropicErr)
			require.Equal(t, "overloaded_error", anthropicErr.Type)
			require.Equal(t, "Overloaded", anthropicErr.Message)
			require.Equal(t, wantErrorEvent, string(body))
		})
	}

	t.Run("after translated content", func(t *testing.T) {
		p := newAnthropicStreamParser("claude-sonnet-4-5")
		const content = `event: message_start
data: {"type":"message_start","message":{"id":"msg_01","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[],"usage":{"input_tokens":9,"output_tokens":0}}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial"}}

`
		_, body, _, _, err := p.Process(strings.NewReader(content), false, nil)
		require.NoError(t, err)
		require.Contains(t, string(body), `"content":"partial"`)

		const overload = `event: error
data: {"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}

`
		_, body, _, _, err = p.Process(strings.NewReader(overload), false, nil)
		var streamErr *StreamOverloadedError
		require.ErrorAs(t, err, &streamErr)
		require.Equal(t, wantErrorEvent, string(body))
	})

	t.Run("after translated content in the same callback", func(t *testing.T) {
		p := newAnthropicStreamParser("claude-sonnet-4-5")
		const stream = `event: message_start
data: {"type":"message_start","message":{"id":"msg_01","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[],"usage":{"input_tokens":9,"output_tokens":0}}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial"}}

event: error
data: {"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}

`
		_, body, _, _, err := p.Process(strings.NewReader(stream), false, nil)
		var streamErr *StreamOverloadedError
		require.ErrorAs(t, err, &streamErr)
		require.Contains(t, string(body), `"content":"partial"`)
		require.True(t, strings.HasSuffix(string(body), wantErrorEvent))
		require.NotContains(t, string(body), "[DONE]")
	})

	t.Run("non-overload error is serialized", func(t *testing.T) {
		p := newAnthropicStreamParser("claude-sonnet-4-5")
		const stream = `event: error
data: {"type":"error","error":{"type":"api_error","message":"Upstream error"}}

`
		_, body, _, _, err := p.Process(strings.NewReader(stream), false, nil)
		var streamErr *StreamOverloadedError
		require.NotErrorAs(t, err, &streamErr)
		var responseErr *StreamResponseError
		require.ErrorAs(t, err, &responseErr)
		var anthropicErr *anthropicStreamError
		require.ErrorAs(t, err, &anthropicErr)
		require.Equal(t, "api_error", anthropicErr.Type)
		require.Equal(t, "data: {\"error\":{\"type\":\"api_error\",\"message\":\"Upstream error\"}}\n\n", string(body))
	})
}

func TestAnthropicStreamParser_SSELineEndings(t *testing.T) {
	events := []string{
		"event: message_start\n" +
			`data: {"type":"message_start","message":{"id":"msg_crlf","type":"message","role":"assistant","content":[],"usage":{"input_tokens":10,"output_tokens":0}}}`,
		"event: content_block_start\n" +
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		"event: content_block_delta\n" +
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello"}}`,
		"event: content_block_stop\n" +
			`data: {"type":"content_block_stop","index":0}`,
		"event: message_delta\n" +
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":16}}`,
		"event: message_stop\n" +
			`data: {"type":"message_stop"}`,
	}
	lf := func(e string) string { return e + "\n\n" }
	crlf := func(e string) string { return strings.ReplaceAll(e, "\n", "\r\n") + "\r\n\r\n" }

	var lfStream, crlfStream, mixedStream strings.Builder
	for i, e := range events {
		lfStream.WriteString(lf(e))
		crlfStream.WriteString(crlf(e))
		if i%2 == 0 {
			mixedStream.WriteString(lf(e))
		} else {
			mixedStream.WriteString(crlf(e))
		}
	}

	for _, tc := range []struct {
		name   string
		stream string
	}{
		{name: "LF", stream: lfStream.String()},
		{name: "CRLF", stream: crlfStream.String()},
		{name: "mixed LF and CRLF", stream: mixedStream.String()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Deliver the whole stream before end of stream: every event must be
			// translated as it arrives, not deferred to the final call.
			t.Run("single chunk", func(t *testing.T) {
				parser := newAnthropicStreamParser("test-model")
				_, body, _, _, err := parser.Process(strings.NewReader(tc.stream), false, nil)
				require.NoError(t, err)
				require.Contains(t, string(body), `"content":"Hello"`)

				_, _, tokenUsage, _, err := parser.Process(strings.NewReader(""), true, nil)
				require.NoError(t, err)
				assertLineEndingTestTokens(t, tokenUsage)
			})

			// Deliver one byte at a time so event separators are split across reads.
			t.Run("byte by byte", func(t *testing.T) {
				parser := newAnthropicStreamParser("test-model")
				var body []byte
				for i := 0; i < len(tc.stream); i++ {
					_, out, _, _, err := parser.Process(strings.NewReader(tc.stream[i:i+1]), false, nil)
					require.NoError(t, err)
					body = append(body, out...)
				}
				require.Contains(t, string(body), `"content":"Hello"`)

				_, _, tokenUsage, _, err := parser.Process(strings.NewReader(""), true, nil)
				require.NoError(t, err)
				assertLineEndingTestTokens(t, tokenUsage)
			})
		})
	}
}

func assertLineEndingTestTokens(t *testing.T, tokenUsage metrics.TokenUsage) {
	t.Helper()
	inputTokens, inputSet := tokenUsage.InputTokens()
	require.True(t, inputSet)
	require.Equal(t, uint32(10), inputTokens)
	outputTokens, outputSet := tokenUsage.OutputTokens()
	require.True(t, outputSet)
	require.Equal(t, uint32(16), outputTokens)
}

func TestMessageToChatCompletion_Thinking(t *testing.T) {
	type wireMessage struct {
		Content          *string                `json:"content"`
		ReasoningContent json.RawMessage        `json:"reasoning_content"`
		ThinkingBlocks   []openai.ThinkingBlock `json:"thinking_blocks"`
	}

	tests := []struct {
		name          string
		content       string
		wantReasoning string
		wantBlocks    []openai.ThinkingBlock
	}{
		{
			name:          "display summarized",
			content:       `{"type":"thinking","thinking":"THINK","signature":"SIG"},{"type":"tool_use","id":"t1","name":"f","input":{}}`,
			wantReasoning: `"THINK"`,
			wantBlocks:    []openai.ThinkingBlock{{Type: "thinking", Thinking: "THINK", Signature: "SIG"}},
		},
		{
			name:       "display omitted",
			content:    `{"type":"thinking","thinking":"","signature":"SIG"},{"type":"tool_use","id":"t1","name":"f","input":{}}`,
			wantBlocks: []openai.ThinkingBlock{{Type: "thinking", Signature: "SIG"}},
		},
		{
			name:          "thinking and redacted_thinking",
			content:       `{"type":"thinking","thinking":"THINK","signature":"SIG"},{"type":"redacted_thinking","data":"DATA"},{"type":"text","text":"ANSWER"}`,
			wantReasoning: `"THINK"`,
			wantBlocks: []openai.ThinkingBlock{
				{Type: "thinking", Thinking: "THINK", Signature: "SIG"},
				{Type: "redacted_thinking", Data: "DATA"},
			},
		},
		{
			name:          "multiple thinking blocks concatenate reasoning_content",
			content:       `{"type":"thinking","thinking":"PART1 ","signature":"SIG1"},{"type":"thinking","thinking":"PART2","signature":"SIG2"},{"type":"text","text":"ANSWER"}`,
			wantReasoning: `"PART1 PART2"`,
			wantBlocks: []openai.ThinkingBlock{
				{Type: "thinking", Thinking: "PART1 ", Signature: "SIG1"},
				{Type: "thinking", Thinking: "PART2", Signature: "SIG2"},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var msg anthropic.Message
			require.NoError(t, json.Unmarshal([]byte(`{"id":"m","type":"message","role":"assistant","model":"x","content":[`+tc.content+`],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":5}}`), &msg))

			resp, _, err := messageToChatCompletion(&msg, "x")
			require.NoError(t, err)
			out, err := json.Marshal(resp.Choices[0].Message)
			require.NoError(t, err)

			var got wireMessage
			require.NoError(t, json.Unmarshal(out, &got))
			require.Equal(t, tc.wantReasoning, string(got.ReasoningContent))
			require.Equal(t, tc.wantBlocks, got.ThinkingBlocks)
		})
	}
}

func TestOpenAIMessageToAnthropicMessageRoleAssistant_ThinkingBlocks(t *testing.T) {
	tests := []struct {
		name       string
		reqJSON    string
		wantBlocks []string
	}{
		{
			name: "thinking_blocks forwarded ahead of tool_use",
			reqJSON: `{"model":"claude-sonnet-5-5","max_tokens":100,"messages":[
				{"role":"user","content":"hi"},
				{"role":"assistant","content":"","reasoning_content":"THINK",
				 "thinking_blocks":[{"type":"thinking","thinking":"THINK","signature":"SIG"}],
				 "tool_calls":[{"id":"t1","type":"function","function":{"name":"f","arguments":"{}"}}]},
				{"role":"tool","tool_call_id":"t1","content":"ok"}]}`,
			wantBlocks: []string{"thinking:THINK:SIG", "tool_use"},
		},
		{
			name: "streamed signature-only thinking_block pairs with reasoning_content",
			reqJSON: `{"model":"claude-sonnet-5-5","max_tokens":100,"messages":[
				{"role":"user","content":"hi"},
				{"role":"assistant","content":"ANSWER","reasoning_content":"STREAMED",
				 "thinking_blocks":[{"type":"thinking","signature":"SIG"}]}]}`,
			wantBlocks: []string{"thinking:STREAMED:SIG", "text:ANSWER"},
		},
		{
			name: "display omitted empty thinking with signature preserved",
			reqJSON: `{"model":"claude-sonnet-5-5","max_tokens":100,"messages":[
				{"role":"user","content":"hi"},
				{"role":"assistant","content":null,
				 "thinking_blocks":[{"type":"thinking","thinking":"","signature":"SIG"}],
				 "tool_calls":[{"id":"t1","type":"function","function":{"name":"f","arguments":"{}"}}]}]}`,
			wantBlocks: []string{"thinking::SIG", "tool_use"},
		},
		{
			name: "thinking and redacted_thinking both forwarded in order",
			reqJSON: `{"model":"claude-sonnet-5-5","max_tokens":100,"messages":[
				{"role":"user","content":"hi"},
				{"role":"assistant","content":"","reasoning_content":"STREAMED",
				 "thinking_blocks":[{"type":"thinking","signature":"SIG"},{"type":"redacted_thinking","data":"OPAQUE"}],
				 "tool_calls":[{"id":"t1","type":"function","function":{"name":"f","arguments":"{}"}}]}]}`,
			wantBlocks: []string{"thinking:STREAMED:SIG", "redacted_thinking:OPAQUE", "tool_use"},
		},
		{
			name: "unsigned thinking block is skipped",
			reqJSON: `{"model":"claude-sonnet-5-5","max_tokens":100,"messages":[
				{"role":"user","content":"hi"},
				{"role":"assistant","content":"ANSWER",
				 "thinking_blocks":[{"type":"thinking","thinking":"NO_SIG"}]}]}`,
			wantBlocks: []string{"text:ANSWER"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var req openai.ChatCompletionRequest
			require.NoError(t, json.Unmarshal([]byte(tc.reqJSON), &req))

			params, err := buildAnthropicParams(&req, filterapi.APISchemaGCPAnthropic, "")
			require.NoError(t, err)
			require.Len(t, params.Messages, len(req.Messages))

			var got []string
			for _, b := range params.Messages[1].Content {
				switch {
				case b.OfThinking != nil:
					got = append(got, "thinking:"+b.OfThinking.Thinking+":"+b.OfThinking.Signature)
				case b.OfRedactedThinking != nil:
					got = append(got, "redacted_thinking:"+b.OfRedactedThinking.Data)
				case b.OfText != nil:
					got = append(got, "text:"+b.OfText.Text)
				case b.OfToolUse != nil:
					got = append(got, "tool_use")
				default:
					got = append(got, "other")
				}
			}
			require.Equal(t, tc.wantBlocks, got)
		})
	}
}
