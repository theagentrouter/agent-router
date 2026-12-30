// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"bytes"
	"fmt"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"
	"google.golang.org/genai"
	"k8s.io/utils/ptr"

	"github.com/envoyproxy/ai-gateway/internal/apischema/awsbedrock"
	"github.com/envoyproxy/ai-gateway/internal/apischema/openai"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/redaction"
	"github.com/envoyproxy/ai-gateway/internal/testing/testotel"
	"github.com/envoyproxy/ai-gateway/internal/tracing/tracingapi"
)

func TestRedactResponseRefusal(t *testing.T) {
	for _, redact := range []func(*openai.ChatCompletionResponseChoiceMessage) openai.ChatCompletionResponseChoiceMessage{
		redactResponseMessage, redactGCPResponseMessage, redactGCPAnthropicResponseMessage, redactAWSBedrockResponseMessage,
	} {
		for _, refusal := range []*string{nil, ptr.To(""), ptr.To("sensitive refusal text")} {
			original := openai.ChatCompletionResponseChoiceMessage{Refusal: refusal}
			result := redact(&original)
			if refusal == nil {
				require.Nil(t, result.Refusal)
			} else {
				expected := *refusal
				require.Equal(t, redaction.RedactString(expected), *result.Refusal)
				require.Equal(t, expected, *original.Refusal)
				require.NotSame(t, original.Refusal, result.Refusal)
			}
		}
	}
}

// TestResponseModel_OpenAIStreaming tests that OpenAI streaming returns the actual model version
// OpenAI supports automatic routing where generic models may resolve to specific versions
func TestResponseModel_OpenAIStreaming(t *testing.T) {
	translator := NewChatCompletionOpenAIToOpenAITranslator("v1", "").(*openAIToOpenAITranslatorV1ChatCompletion)

	// Initialize as streaming
	req := &openai.ChatCompletionRequest{
		Model:  "gpt-4o",
		Stream: true,
	}
	_, _, err := translator.RequestBody(nil, req, false)
	require.NoError(t, err)
	require.True(t, translator.stream)

	// Simulate SSE stream chunks with model in response
	sseChunks := `data: {"id":"chatcmpl-123","object":"chat.completion.chunk","created":1234567890,"model":"gpt-4o-2024-11-20","choices":[{"index":0,"delta":{"role":"assistant","content":"Hello"},"finish_reason":null}]}

data: {"id":"chatcmpl-123","object":"chat.completion.chunk","created":1234567890,"model":"gpt-4o-2024-11-20","choices":[{"index":0,"delta":{"content":" world"},"finish_reason":null}]}

data: {"id":"chatcmpl-123","object":"chat.completion.chunk","created":1234567890,"model":"gpt-4o-2024-11-20","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}

data: [DONE]

`

	_, _, tokenUsage, responseModel, err := translator.ResponseBody(nil, bytes.NewReader([]byte(sseChunks)), true, nil)
	require.NoError(t, err)
	require.Equal(t, "gpt-4o-2024-11-20", responseModel) // Returns actual versioned model
	require.Equal(t, tokenUsageFrom(10, -1, -1, 5, 15, -1), tokenUsage)
}

// TestResponseModel_EmptyFallback tests the fallback to request model when response model is empty
// This is a safeguard for test or non-compliant OpenAI backends that don't fill in the model field
func TestResponseModel_EmptyFallback(t *testing.T) {
	t.Run("non-streaming", func(t *testing.T) {
		translator := NewChatCompletionOpenAIToOpenAITranslator("v1", "").(*openAIToOpenAITranslatorV1ChatCompletion)

		// Set request model
		req := &openai.ChatCompletionRequest{
			Model:  "gpt-4o",
			Stream: false,
		}
		_, _, err := translator.RequestBody(nil, req, false)
		require.NoError(t, err)
		require.False(t, translator.stream)

		// Response without model field (empty model)
		responseJSON := `{
			"id": "chatcmpl-123",
			"object": "chat.completion",
			"created": 1234567890,
			"choices": [{
				"index": 0,
				"message": {"role": "assistant", "content": "Hello world"},
				"finish_reason": "stop"
			}],
			"usage": {"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}
		}`

		_, _, tokenUsage, responseModel, err := translator.ResponseBody(nil, bytes.NewReader([]byte(responseJSON)), false, nil)
		require.NoError(t, err)
		require.Equal(t, "gpt-4o", responseModel) // Falls back to request model
		require.Equal(t, tokenUsageFrom(10, -1, -1, 5, 15, -1), tokenUsage)
	})

	t.Run("streaming", func(t *testing.T) {
		translator := NewChatCompletionOpenAIToOpenAITranslator("v1", "").(*openAIToOpenAITranslatorV1ChatCompletion)

		// Set request model
		req := &openai.ChatCompletionRequest{
			Model:  "gpt-4o-mini",
			Stream: true,
		}
		_, _, err := translator.RequestBody(nil, req, false)
		require.NoError(t, err)
		require.True(t, translator.stream)

		// SSE chunks without model field
		sseChunks := `data: {"id":"chatcmpl-123","object":"chat.completion.chunk","created":1234567890,"choices":[{"index":0,"delta":{"role":"assistant","content":"Hello"},"finish_reason":null}]}

data: {"id":"chatcmpl-123","object":"chat.completion.chunk","created":1234567890,"choices":[{"index":0,"delta":{"content":" world"},"finish_reason":null}]}

data: {"id":"chatcmpl-123","object":"chat.completion.chunk","created":1234567890,"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}

data: [DONE]

`

		_, _, tokenUsage, responseModel, err := translator.ResponseBody(nil, bytes.NewReader([]byte(sseChunks)), true, nil)
		require.NoError(t, err)
		require.Equal(t, "gpt-4o-mini", responseModel) // Falls back to request model
		require.Equal(t, tokenUsageFrom(10, -1, -1, 5, 15, -1), tokenUsage)
	})

	t.Run("with model override", func(t *testing.T) {
		translator := &openAIToOpenAITranslatorV1ChatCompletion{
			modelNameOverride: "gpt-4o-2024-11-20",
			path:              "/v1/chat/completions",
		}

		// Set request model (will be overridden)
		req := &openai.ChatCompletionRequest{
			Model:  "gpt-4o",
			Stream: false,
		}
		original := []byte(`{"model":"gpt-4o"}`)
		_, _, err := translator.RequestBody(original, req, false)
		require.NoError(t, err)
		require.Equal(t, "gpt-4o-2024-11-20", translator.requestModel) // Override is stored

		// Response without model field
		responseJSON := `{
			"id": "chatcmpl-123",
			"object": "chat.completion",
			"created": 1234567890,
			"model": "",
			"choices": [{
				"index": 0,
				"message": {"role": "assistant", "content": "Hello world"},
				"finish_reason": "stop"
			}],
			"usage": {"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}
		}`

		_, _, tokenUsage, responseModel, err := translator.ResponseBody(nil, bytes.NewReader([]byte(responseJSON)), false, nil)
		require.NoError(t, err)
		require.Equal(t, "gpt-4o-2024-11-20", responseModel) // Falls back to overridden model
		require.Equal(t, tokenUsageFrom(10, -1, -1, 5, 15, -1), tokenUsage)
	})
}

func TestOpenAIToOpenAITranslatorV1ChatCompletionRequestBody(t *testing.T) {
	t.Run("valid body", func(t *testing.T) {
		for _, stream := range []bool{true, false} {
			t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
				originalReq := &openai.ChatCompletionRequest{Model: "foo-bar-ai", Stream: stream}

				o := NewChatCompletionOpenAIToOpenAITranslator("foo/v1", "").(*openAIToOpenAITranslatorV1ChatCompletion)
				hm, bm, err := o.RequestBody(nil, originalReq, false)
				require.Nil(t, bm)
				require.NoError(t, err)
				require.Equal(t, stream, o.stream)
				require.NotNil(t, hm)
				require.Len(t, hm, 1)
				require.Equal(t, pathHeaderName, hm[0].Key())
				require.Equal(t, "/foo/v1/chat/completions", hm[0].Value())
			})
		}
	})
	t.Run("model name override", func(t *testing.T) {
		for _, forcedMutation := range []bool{true, false} {
			originalReq := &openai.ChatCompletionRequest{Model: "gpt-4o-mini", Stream: false}
			rawReq, err := json.Marshal(originalReq)
			require.NoError(t, err)
			modelName := "gpt-4o-mini-2024-07-18" // Example model name override.
			o := &openAIToOpenAITranslatorV1ChatCompletion{modelNameOverride: modelName, path: "/v1/chat/completions"}
			hm, body, err := o.RequestBody(rawReq, originalReq, forcedMutation)
			require.NoError(t, err)
			require.NotNil(t, body)
			var newReq openai.ChatCompletionRequest
			err = json.Unmarshal(body, &newReq)
			require.NoError(t, err)
			require.Equal(t, modelName, newReq.Model)
			require.NotNil(t, hm)
			require.Len(t, hm, 2)
			require.Equal(t, pathHeaderName, hm[0].Key())
			require.Equal(t, o.path, hm[0].Value())
			require.Equal(t, contentLengthHeaderName, hm[1].Key())
			require.Equal(t, strconv.Itoa(len(body)), hm[1].Value())
		}
	})
	t.Run("forced mutation", func(t *testing.T) {
		originalReq := &openai.ChatCompletionRequest{Model: "foo-bar-ai", Stream: true}
		original := []byte("whatever")
		o := NewChatCompletionOpenAIToOpenAITranslator("foo/v1", "").(*openAIToOpenAITranslatorV1ChatCompletion)
		hm, body, err := o.RequestBody(original, originalReq, true)
		require.NoError(t, err)
		require.True(t, o.stream)
		require.NotNil(t, body)
		require.NotNil(t, hm)
		require.Len(t, hm, 2)
		require.Equal(t, pathHeaderName, hm[0].Key())
		require.Equal(t, o.path, hm[0].Value())
		require.Equal(t, contentLengthHeaderName, hm[1].Key())
		require.Equal(t, strconv.Itoa(len(body)), hm[1].Value())
	})
}

func TestOpenAIToOpenAITranslator_ResponseError(t *testing.T) {
	tests := []struct {
		name            string
		responseHeaders map[string]string
		input           io.Reader
		contentType     string
		output          openai.Error
	}{
		{
			name:        "test unhealthy upstream",
			contentType: "text/plain",
			responseHeaders: map[string]string{
				":status":      "503",
				"content-type": "text/plain",
			},
			input: bytes.NewBuffer([]byte("service not available")),
			output: openai.Error{
				Type: "error",
				Error: openai.ErrorType{
					Type:    openAIBackendError,
					Code:    ptr.To("503"),
					Message: "service not available",
				},
			},
		},
		{
			name: "test OpenAI missing required field error",
			responseHeaders: map[string]string{
				":status":      "400",
				"content-type": "application/json",
			},
			contentType: "application/json",
			input:       bytes.NewBuffer([]byte(`{"error": {"message": "missing required field", "type": "BadRequestError", "code": "400"}}`)),
			output: openai.Error{
				Error: openai.ErrorType{
					Type:    "BadRequestError",
					Code:    ptr.To("400"),
					Message: "missing required field",
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := &openAIToOpenAITranslatorV1ChatCompletion{}
			hm, newBody, err := o.ResponseError(tt.responseHeaders, tt.input)
			require.NoError(t, err)
			if tt.contentType == jsonContentType {
				require.Nil(t, hm)
				require.Nil(t, newBody)
				var openAIError openai.Error
				require.NoError(t, json.Unmarshal(tt.input.(*bytes.Buffer).Bytes(), &openAIError))
				if !cmp.Equal(openAIError, tt.output) {
					t.Errorf("ConvertOpenAIErrorResp(), diff(got, expected) = %s\n", cmp.Diff(openAIError, tt.output))
				}
				return
			}

			require.NotNil(t, hm)
			require.Len(t, hm, 2)
			require.Equal(t, contentTypeHeaderName, hm[0].Key())
			require.Equal(t, jsonContentType, hm[0].Value()) //nolint:testifylint
			require.Equal(t, contentLengthHeaderName, hm[1].Key())
			require.Equal(t, strconv.Itoa(len(newBody)), hm[1].Value())

			var openAIError openai.Error
			require.NoError(t, json.Unmarshal(newBody, &openAIError))
			if !cmp.Equal(openAIError, tt.output) {
				t.Errorf("ConvertOpenAIErrorResp(), diff(got, expected) = %s\n", cmp.Diff(openAIError, tt.output))
			}
		})
	}
}

func TestOpenAIToOpenAITranslatorV1ChatCompletionResponseBody(t *testing.T) {
	t.Run("streaming", func(t *testing.T) {
		// This is the real event stream from OpenAI.
		wholeBody := []byte(`
data: {"id":"chatcmpl-foo","object":"chat.completion.chunk","created":1731618222,"model":"gpt-4o-mini-2024-07-18","system_fingerprint":"fp_0ba0d124f1","choices":[{"index":0,"delta":{"role":"assistant","content":"","refusal":null},"logprobs":null,"finish_reason":null}],"usage":null}

data: {"id":"chatcmpl-foo","object":"chat.completion.chunk","created":1731618222,"model":"gpt-4o-mini-2024-07-18","system_fingerprint":"fp_0ba0d124f1","choices":[{"index":0,"delta":{"content":"This"},"logprobs":null,"finish_reason":null}],"usage":null}

data: {"id":"chatcmpl-foo","object":"chat.completion.chunk","created":1731618222,"model":"gpt-4o-mini-2024-07-18","system_fingerprint":"fp_0ba0d124f1","choices":[{"index":0,"delta":{"content":" is"},"logprobs":null,"finish_reason":null}],"usage":null}

data: {"id":"chatcmpl-foo","object":"chat.completion.chunk","created":1731618222,"model":"gpt-4o-mini-2024-07-18","system_fingerprint":"fp_0ba0d124f1","choices":[{"index":0,"delta":{"content":" a"},"logprobs":null,"finish_reason":null}],"usage":null}

data: {"id":"chatcmpl-foo","object":"chat.completion.chunk","created":1731618222,"model":"gpt-4o-mini-2024-07-18","system_fingerprint":"fp_0ba0d124f1","choices":[{"index":0,"delta":{"content":" test"},"logprobs":null,"finish_reason":null}],"usage":null}

data: {"id":"chatcmpl-foo","object":"chat.completion.chunk","created":1731618222,"model":"gpt-4o-mini-2024-07-18","system_fingerprint":"fp_0ba0d124f1","choices":[{"index":0,"delta":{"content":"!"},"logprobs":null,"finish_reason":null}],"usage":null}

data: {"id":"chatcmpl-foo","object":"chat.completion.chunk","created":1731618222,"model":"gpt-4o-mini-2024-07-18","system_fingerprint":"fp_0ba0d124f1","choices":[{"index":0,"delta":{"content":" How"},"logprobs":null,"finish_reason":null}],"usage":null}

data: {"id":"chatcmpl-foo","object":"chat.completion.chunk","created":1731618222,"model":"gpt-4o-mini-2024-07-18","system_fingerprint":"fp_0ba0d124f1","choices":[{"index":0,"delta":{"content":" can"},"logprobs":null,"finish_reason":null}],"usage":null}

data: {"id":"chatcmpl-foo","object":"chat.completion.chunk","created":1731618222,"model":"gpt-4o-mini-2024-07-18","system_fingerprint":"fp_0ba0d124f1","choices":[{"index":0,"delta":{"content":" I"},"logprobs":null,"finish_reason":null}],"usage":null}

data: {"id":"chatcmpl-foo","object":"chat.completion.chunk","created":1731618222,"model":"gpt-4o-mini-2024-07-18","system_fingerprint":"fp_0ba0d124f1","choices":[{"index":0,"delta":{"content":" assist"},"logprobs":null,"finish_reason":null}],"usage":null}

data: {"id":"chatcmpl-foo","object":"chat.completion.chunk","created":1731618222,"model":"gpt-4o-mini-2024-07-18","system_fingerprint":"fp_0ba0d124f1","choices":[{"index":0,"delta":{"content":" you"},"logprobs":null,"finish_reason":null}],"usage":null}

data: {"id":"chatcmpl-foo","object":"chat.completion.chunk","created":1731618222,"model":"gpt-4o-mini-2024-07-18","system_fingerprint":"fp_0ba0d124f1","choices":[{"index":0,"delta":{"content":" today"},"logprobs":null,"finish_reason":null}],"usage":null}

data: {"id":"chatcmpl-foo","object":"chat.completion.chunk","created":1731618222,"model":"gpt-4o-mini-2024-07-18","system_fingerprint":"fp_0ba0d124f1","choices":[{"index":0,"delta":{"content":"?"},"logprobs":null,"finish_reason":null}],"usage":null}

data: {"id":"chatcmpl-foo","object":"chat.completion.chunk","created":1731618222,"model":"gpt-4o-mini-2024-07-18","system_fingerprint":"fp_0ba0d124f1","choices":[{"index":0,"delta":{},"logprobs":null,"finish_reason":"stop"}],"usage":null}

data: {"id":"chatcmpl-foo","object":"chat.completion.chunk","created":1731618222,"model":"gpt-4o-mini-2024-07-18","system_fingerprint":"fp_0ba0d124f1","choices":[],"usage":{"prompt_tokens":13,"completion_tokens":12,"total_tokens":25,"prompt_tokens_details":{"cached_tokens":0,"audio_tokens":0},"completion_tokens_details":{"reasoning_tokens":0,"audio_tokens":0,"accepted_prediction_tokens":0,"rejected_prediction_tokens":0}}}

data: [DONE]

`)

		o := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		for i := range wholeBody {
			hm, bm, tokenUsage, _, err := o.ResponseBody(nil, bytes.NewReader(wholeBody[i:i+1]), false, nil)
			require.NoError(t, err)
			require.Nil(t, hm)
			require.Nil(t, bm)
			if outputTokens, ok := tokenUsage.OutputTokens(); ok && outputTokens > 0 {
				require.Equal(t, uint32(12), outputTokens)
			}
		}
	})

	t.Run("streaming read error", func(t *testing.T) {
		o := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		pr, pw := io.Pipe()
		// Close the writer immediately with an error so reads fail.
		_ = pw.CloseWithError(fmt.Errorf("error reading body"))
		_, _, _, _, err := o.ResponseBody(nil, pr, false, nil)
		require.Error(t, err)
		require.Contains(t, err.Error(), "failed to read body")
	})

	t.Run("non-streaming", func(t *testing.T) {
		t.Run("invalid body", func(t *testing.T) {
			o := &openAIToOpenAITranslatorV1ChatCompletion{}
			_, _, _, _, err := o.ResponseBody(nil, bytes.NewBuffer([]byte("invalid")), false, nil)
			require.Error(t, err)
		})
		t.Run("null body", func(t *testing.T) {
			// A literal JSON `null` decodes to a nil response without an error;
			// it must not panic and should report zero usage.
			s := &testotel.MockSpan{}
			o := &openAIToOpenAITranslatorV1ChatCompletion{requestModel: "gpt-4o-mini"}
			_, _, usedToken, responseModel, err := o.ResponseBody(nil, bytes.NewBuffer([]byte("null")), false, s)
			require.NoError(t, err)
			require.Equal(t, tokenUsageFrom(0, -1, -1, 0, 0, -1), usedToken)
			require.Equal(t, "gpt-4o-mini", responseModel)
		})
		t.Run("valid body", func(t *testing.T) {
			s := &testotel.MockSpan{}
			var resp openai.ChatCompletionResponse
			resp.Usage.TotalTokens = 42
			body, err := json.Marshal(resp)
			require.NoError(t, err)
			o := &openAIToOpenAITranslatorV1ChatCompletion{}
			_, _, usedToken, _, err := o.ResponseBody(nil, bytes.NewBuffer(body), false, s)
			require.NoError(t, err)
			require.Equal(t, tokenUsageFrom(0, -1, -1, 0, 42, -1), usedToken)
			require.Equal(t, &resp, s.Resp)
		})
		t.Run("valid body with different response model", func(t *testing.T) {
			s := &testotel.MockSpan{}
			var resp openai.ChatCompletionResponse
			resp.Model = "gpt-4o-mini-2024-07-18"
			resp.Usage.PromptTokens = 10
			resp.Usage.CompletionTokens = 20
			resp.Usage.TotalTokens = 30
			body, err := json.Marshal(resp)
			require.NoError(t, err)
			o := &openAIToOpenAITranslatorV1ChatCompletion{}
			_, _, usedToken, _, err := o.ResponseBody(nil, bytes.NewBuffer(body), false, s)
			require.NoError(t, err)
			require.Equal(t, tokenUsageFrom(10, -1, -1, 20, 30, -1), usedToken)
			require.Equal(t, &resp, s.Resp)
		})
	})
	t.Run("valid body with reasoning tokens", func(t *testing.T) {
		s := &testotel.MockSpan{}
		var resp openai.ChatCompletionResponse
		resp.Usage.PromptTokens = 10
		resp.Usage.CompletionTokens = 20
		resp.Usage.TotalTokens = 30
		resp.Usage.CompletionTokensDetails = &openai.CompletionTokensDetails{
			ReasoningTokens: 8,
		}
		body, err := json.Marshal(resp)
		require.NoError(t, err)
		o := &openAIToOpenAITranslatorV1ChatCompletion{}
		_, _, usedToken, _, err := o.ResponseBody(nil, bytes.NewBuffer(body), false, s)
		require.NoError(t, err)
		require.Equal(t, tokenUsageFrom(10, -1, -1, 20, 30, 8), usedToken)
		require.Equal(t, &resp, s.Resp)
	})
	t.Run("response reasoning content", func(t *testing.T) {
		t.Run("valid body", func(t *testing.T) {
			s := &testotel.MockSpan{}
			var resp openai.ChatCompletionResponse
			resp.Usage.TotalTokens = 42
			resp.Choices = []openai.ChatCompletionResponseChoice{
				{
					Message: openai.ChatCompletionResponseChoiceMessage{
						Content: ptr.To("plain content"),
						ReasoningContent: &openai.ReasoningContentUnion{
							Value: "reasoning content",
						},
					},
				},
			}
			body, err := json.Marshal(resp)
			require.NoError(t, err)
			o := &openAIToOpenAITranslatorV1ChatCompletion{}
			_, _, usedToken, _, err := o.ResponseBody(nil, bytes.NewBuffer(body), false, s)
			require.NoError(t, err)
			require.Equal(t, tokenUsageFrom(0, -1, -1, 0, 42, -1), usedToken)
			require.Equal(t, &resp, s.Resp)
		})
	})
}

func TestExtractUsageFromBufferEvent(t *testing.T) {
	t.Run("valid usage data", func(t *testing.T) {
		s := &testotel.MockSpan{}
		o := &openAIToOpenAITranslatorV1ChatCompletion{}
		o.buffered = []byte("data: {\"usage\": {\"total_tokens\": 42}}\n")
		usedToken := o.extractUsageFromBufferEvent(s)
		require.Equal(t, tokenUsageFrom(0, -1, -1, 0, 42, -1), usedToken)
		require.Empty(t, o.buffered)
		require.Len(t, s.RespChunks, 1)
	})

	t.Run("valid usage data after invalid", func(t *testing.T) {
		o := &openAIToOpenAITranslatorV1ChatCompletion{}
		o.buffered = []byte("data: invalid\ndata: {\"usage\": {\"total_tokens\": 42}}\n")
		usedToken := o.extractUsageFromBufferEvent(nil)
		require.Equal(t, tokenUsageFrom(0, -1, -1, 0, 42, -1), usedToken)
		require.Empty(t, o.buffered)
	})

	t.Run("no usage data and then become valid", func(t *testing.T) {
		o := &openAIToOpenAITranslatorV1ChatCompletion{}
		o.buffered = []byte("data: {}\n\ndata: ")
		usedToken := o.extractUsageFromBufferEvent(nil)
		require.Equal(t, tokenUsageFrom(-1, -1, -1, -1, -1, -1), usedToken)
		require.GreaterOrEqual(t, len(o.buffered), 1)

		o.buffered = append(o.buffered, []byte("{\"usage\": {\"total_tokens\": 42}}\n")...)
		usedToken = o.extractUsageFromBufferEvent(nil)
		require.Equal(t, tokenUsageFrom(0, -1, -1, 0, 42, -1), usedToken)
		require.Empty(t, o.buffered)
	})

	t.Run("valid usage data with cached tokens", func(t *testing.T) {
		o := &openAIToOpenAITranslatorV1ChatCompletion{}
		o.buffered = []byte("data: {\"usage\": {\"prompt_tokens\": 5, \"completion_tokens\": 3, \"total_tokens\": 8, \"prompt_tokens_details\": {\"cached_tokens\": 2, \"cache_write_tokens\": 1}}}\n")
		usedToken := o.extractUsageFromBufferEvent(nil)
		require.Equal(t, tokenUsageFrom(5, 2, 1, 3, 8, -1), usedToken)
		require.Empty(t, o.buffered)
	})

	t.Run("valid usage data with reasoning tokens", func(t *testing.T) {
		o := &openAIToOpenAITranslatorV1ChatCompletion{}
		o.buffered = []byte("data: {\"usage\": {\"prompt_tokens\": 10, \"completion_tokens\": 20, \"total_tokens\": 30, \"completion_tokens_details\": {\"reasoning_tokens\": 8}}}\n")
		usedToken := o.extractUsageFromBufferEvent(nil)
		require.Equal(t, tokenUsageFrom(10, -1, -1, 20, 30, 8), usedToken)
		require.Empty(t, o.buffered)
	})

	t.Run("invalid JSON", func(t *testing.T) {
		o := &openAIToOpenAITranslatorV1ChatCompletion{}
		o.buffered = []byte("data: invalid\n")
		usedToken := o.extractUsageFromBufferEvent(nil)
		require.Equal(t, tokenUsageFrom(-1, -1, -1, -1, -1, -1), usedToken)
		require.Empty(t, o.buffered)
	})
}

// TestResponseModel_OpenAI tests that OpenAI returns the actual model version in response
func TestResponseModel_OpenAI(t *testing.T) {
	translator := NewChatCompletionOpenAIToOpenAITranslator("v1", "")

	// Create a response like OpenAI would return - with the actual model version
	var resp openai.ChatCompletionResponse
	resp.Model = "gpt-4o-2024-08-06" // OpenAI returns actual version, not the alias
	resp.Usage.TotalTokens = 15
	resp.Usage.PromptTokens = 10
	resp.Usage.CompletionTokens = 5

	body, err := json.Marshal(resp)
	require.NoError(t, err)

	_, _, tokenUsage, responseModel, err := translator.ResponseBody(nil, bytes.NewBuffer(body), true, nil)
	require.NoError(t, err)
	require.Equal(t, "gpt-4o-2024-08-06", responseModel)
	require.Equal(t, tokenUsageFrom(10, -1, -1, 5, 15, -1), tokenUsage)
}

// TestResponseModel_OpenAIEmbeddings tests OpenAI embeddings (not virtualized but has response field)
func TestResponseModel_OpenAIEmbeddings(t *testing.T) {
	translator := NewEmbeddingOpenAIToOpenAITranslator("v1", "")

	// OpenAI embeddings response includes model field even though no virtualization
	var resp openai.EmbeddingResponse
	resp.Model = "text-embedding-ada-002" // Returns exactly what was requested
	resp.Usage.PromptTokens = 10
	resp.Usage.TotalTokens = 10

	body, err := json.Marshal(resp)
	require.NoError(t, err)

	_, _, tokenUsage, responseModel, err := translator.ResponseBody(nil, bytes.NewReader(body), true, nil)
	require.NoError(t, err)
	require.Equal(t, "text-embedding-ada-002", responseModel) // Uses response field as authoritative
	require.Equal(t, tokenUsageFrom(10, -1, -1, -1, 10, -1), tokenUsage)
}

func TestRedactBody(t *testing.T) {
	t.Run("redacts message content", func(t *testing.T) {
		translator := &openAIToOpenAITranslatorV1ChatCompletion{}

		originalContent := "This is sensitive AI-generated content"
		resp := &openai.ChatCompletionResponse{
			ID:      "chatcmpl-123",
			Model:   "gpt-4o",
			Object:  "chat.completion",
			Created: openai.JSONUNIXTime(time.Unix(1234567890, 0)),
			Choices: []openai.ChatCompletionResponseChoice{
				{
					Index: 0,
					Message: openai.ChatCompletionResponseChoiceMessage{
						Role:    "assistant",
						Content: &originalContent,
					},
					FinishReason: "stop",
				},
			},
			Usage: openai.Usage{
				PromptTokens:     10,
				CompletionTokens: 5,
				TotalTokens:      15,
			},
		}

		redacted := translator.RedactBody(resp)

		// Verify original is not modified
		require.Equal(t, "This is sensitive AI-generated content", *resp.Choices[0].Message.Content)

		// Verify redacted copy has redacted content
		require.NotNil(t, redacted.Choices[0].Message.Content)
		require.Contains(t, *redacted.Choices[0].Message.Content, "[REDACTED LENGTH=")
		require.Contains(t, *redacted.Choices[0].Message.Content, "HASH=")
		require.NotContains(t, *redacted.Choices[0].Message.Content, "sensitive")

		// Verify non-sensitive fields are preserved
		require.Equal(t, "chatcmpl-123", redacted.ID)
		require.Equal(t, "gpt-4o", redacted.Model)
		require.Equal(t, time.Time(resp.Created).Unix(), time.Time(redacted.Created).Unix())
		require.Equal(t, 10, redacted.Usage.PromptTokens)
		require.Equal(t, 5, redacted.Usage.CompletionTokens)
	})

	t.Run("redacts tool calls", func(t *testing.T) {
		translator := &openAIToOpenAITranslatorV1ChatCompletion{}

		resp := &openai.ChatCompletionResponse{
			ID:    "chatcmpl-456",
			Model: "gpt-4o",
			Choices: []openai.ChatCompletionResponseChoice{
				{
					Index: 0,
					Message: openai.ChatCompletionResponseChoiceMessage{
						Role: "assistant",
						ToolCalls: []openai.ChatCompletionMessageToolCallParam{
							{
								ID:   ptr.To("call_123"),
								Type: "function",
								Function: openai.ChatCompletionMessageToolCallFunctionParam{
									Name:      "get_weather",
									Arguments: `{"location": "San Francisco", "unit": "celsius"}`,
								},
							},
						},
					},
				},
			},
		}

		redacted := translator.RedactBody(resp)

		// Verify original is not modified
		require.Equal(t, "get_weather", resp.Choices[0].Message.ToolCalls[0].Function.Name)
		require.Contains(t, resp.Choices[0].Message.ToolCalls[0].Function.Arguments, "San Francisco")

		// Verify redacted copy: name kept, arguments redacted
		require.Len(t, redacted.Choices[0].Message.ToolCalls, 1)
		require.Equal(t, "get_weather", redacted.Choices[0].Message.ToolCalls[0].Function.Name)
		require.Contains(t, redacted.Choices[0].Message.ToolCalls[0].Function.Arguments, "[REDACTED")
		require.NotContains(t, redacted.Choices[0].Message.ToolCalls[0].Function.Arguments, "San Francisco")
	})

	t.Run("redacts audio data", func(t *testing.T) {
		translator := &openAIToOpenAITranslatorV1ChatCompletion{}

		resp := &openai.ChatCompletionResponse{
			ID:    "chatcmpl-789",
			Model: "gpt-4o-audio",
			Choices: []openai.ChatCompletionResponseChoice{
				{
					Index: 0,
					Message: openai.ChatCompletionResponseChoiceMessage{
						Role: "assistant",
						Audio: &openai.ChatCompletionResponseChoiceMessageAudio{
							ID:         "audio_123",
							Data:       "base64encodedaudiodata",
							Transcript: "This is the audio transcript",
							ExpiresAt:  1234567890,
						},
					},
				},
			},
		}

		redacted := translator.RedactBody(resp)

		// Verify original is not modified
		require.Equal(t, "base64encodedaudiodata", resp.Choices[0].Message.Audio.Data)
		require.Equal(t, "This is the audio transcript", resp.Choices[0].Message.Audio.Transcript)

		// Verify redacted copy has redacted audio
		require.NotNil(t, redacted.Choices[0].Message.Audio)
		require.Contains(t, redacted.Choices[0].Message.Audio.Data, "[REDACTED")
		require.Contains(t, redacted.Choices[0].Message.Audio.Transcript, "[REDACTED")
		require.NotContains(t, redacted.Choices[0].Message.Audio.Data, "base64encodedaudiodata")
		require.NotContains(t, redacted.Choices[0].Message.Audio.Transcript, "audio transcript")
	})

	t.Run("handles nil response", func(t *testing.T) {
		translator := &openAIToOpenAITranslatorV1ChatCompletion{}

		redacted := translator.RedactBody(nil)

		require.Nil(t, redacted)
	})

	t.Run("handles empty choices", func(t *testing.T) {
		translator := &openAIToOpenAITranslatorV1ChatCompletion{}

		resp := &openai.ChatCompletionResponse{
			ID:      "chatcmpl-empty",
			Model:   "gpt-4o",
			Choices: []openai.ChatCompletionResponseChoice{},
		}

		redacted := translator.RedactBody(resp)

		require.NotNil(t, redacted)
		require.Empty(t, redacted.Choices)
	})

	t.Run("does not modify original response", func(t *testing.T) {
		translator := &openAIToOpenAITranslatorV1ChatCompletion{}

		originalContent := "Original content"
		resp := &openai.ChatCompletionResponse{
			ID:    "chatcmpl-999",
			Model: "gpt-4o",
			Choices: []openai.ChatCompletionResponseChoice{
				{
					Index: 0,
					Message: openai.ChatCompletionResponseChoiceMessage{
						Role:    "assistant",
						Content: &originalContent,
					},
				},
			},
		}

		// Create a copy of the original for comparison
		originalContentCopy := *resp.Choices[0].Message.Content

		// Redact the response
		_ = translator.RedactBody(resp)

		// Verify original is completely unchanged
		require.Equal(t, originalContentCopy, *resp.Choices[0].Message.Content)
		require.NotContains(t, *resp.Choices[0].Message.Content, "[REDACTED")
	})
}

func TestRedactBody_ThinkingBlocks(t *testing.T) {
	const thinking = "reasoning-marker"
	const signature = "signature-marker"
	const data = "data-marker"
	for _, tc := range []struct {
		name       string
		translator interface {
			RedactBody(*openai.ChatCompletionResponse) *openai.ChatCompletionResponse
		}
	}{
		{name: "openai", translator: &openAIToOpenAITranslatorV1ChatCompletion{}},
		{name: "aws bedrock", translator: &openAIToAWSBedrockTranslatorV1ChatCompletion{}},
		{name: "gcp vertex ai", translator: &openAIToGCPVertexAITranslatorV1ChatCompletion{}},
		{name: "gcp anthropic", translator: &openAIToGCPAnthropicTranslatorV1ChatCompletion{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := &openai.ChatCompletionResponse{
				Choices: []openai.ChatCompletionResponseChoice{{
					Message: openai.ChatCompletionResponseChoiceMessage{
						Role: "assistant",
						ThinkingBlocks: []openai.ThinkingBlock{
							{Type: "thinking", Thinking: thinking, Signature: signature},
							{Type: "redacted_thinking", Data: data},
						},
					},
				}},
			}

			redacted := tc.translator.RedactBody(resp)

			require.Equal(t, []openai.ThinkingBlock{
				{Type: "thinking", Thinking: redaction.RedactString(thinking), Signature: redaction.RedactString(signature)},
				{Type: "redacted_thinking", Data: redaction.RedactString(data)},
			}, redacted.Choices[0].Message.ThinkingBlocks)
			require.Equal(t, thinking, resp.Choices[0].Message.ThinkingBlocks[0].Thinking, "original must not be mutated")
		})
	}
}

func TestRedactBody_RefusalAndSources(t *testing.T) {
	const refusal = "refusal-marker"
	const url = "https://example.com/url-marker"
	const title = "title-marker"
	const query = "query-marker"
	for _, tc := range []struct {
		name       string
		translator interface {
			RedactBody(*openai.ChatCompletionResponse) *openai.ChatCompletionResponse
		}
	}{
		{name: "openai", translator: &openAIToOpenAITranslatorV1ChatCompletion{}},
		{name: "aws bedrock", translator: &openAIToAWSBedrockTranslatorV1ChatCompletion{}},
		{name: "gcp vertex ai", translator: &openAIToGCPVertexAITranslatorV1ChatCompletion{}},
		{name: "gcp anthropic", translator: &openAIToGCPAnthropicTranslatorV1ChatCompletion{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := &openai.ChatCompletionResponse{
				Choices: []openai.ChatCompletionResponseChoice{{
					Message: openai.ChatCompletionResponseChoiceMessage{
						Role:    "assistant",
						Refusal: ptr.To(refusal),
						Annotations: &[]openai.Annotation{{
							Type:        "url_citation",
							URLCitation: &openai.URLCitation{StartIndex: 1, EndIndex: 5, URL: url, Title: title},
						}},
						GroundingMetadata: &genai.GroundingMetadata{
							WebSearchQueries: []string{query},
							GroundingChunks:  []*genai.GroundingChunk{{Web: &genai.GroundingChunkWeb{URI: url, Title: title}}},
							GroundingSupports: []*genai.GroundingSupport{{
								ConfidenceScores:      []float32{0.5},
								GroundingChunkIndices: []int32{0},
							}},
						},
					},
				}},
			}

			msg := tc.translator.RedactBody(resp).Choices[0].Message

			require.Equal(t, redaction.RedactString(refusal), *msg.Refusal)
			require.Equal(t, []openai.Annotation{{
				Type:        "url_citation",
				URLCitation: &openai.URLCitation{StartIndex: 1, EndIndex: 5, URL: redaction.RedactString(url), Title: redaction.RedactString(title)},
			}}, *msg.Annotations)
			require.Equal(t, &genai.GroundingMetadata{
				WebSearchQueries: []string{redaction.RedactString(query)},
				GroundingChunks:  []*genai.GroundingChunk{{Web: &genai.GroundingChunkWeb{URI: redaction.RedactString(url), Title: redaction.RedactString(title)}}},
				GroundingSupports: []*genai.GroundingSupport{{
					ConfidenceScores:      []float32{0.5},
					GroundingChunkIndices: []int32{0},
				}},
			}, msg.GroundingMetadata, "strings are redacted; scores and indices are kept")

			orig := resp.Choices[0].Message
			require.Equal(t, refusal, *orig.Refusal, "original must not be mutated")
			require.Equal(t, url, (*orig.Annotations)[0].URLCitation.URL, "original must not be mutated")
			require.Equal(t, query, orig.GroundingMetadata.WebSearchQueries[0], "original must not be mutated")
		})
	}
}

func TestRedactGroundingMetadata_UndecodableFallsBackToNil(t *testing.T) {
	// SDKBlob is []byte, so its redacted placeholder is not valid base64 and the tree cannot decode back.
	gm := &genai.GroundingMetadata{
		WebSearchQueries: []string{"query-marker"},
		SearchEntryPoint: &genai.SearchEntryPoint{SDKBlob: []byte("blob-marker")},
	}
	require.Nil(t, redactGroundingMetadata(gm))
}

func TestRedactReasoningContent_SignatureAndRedactedContent(t *testing.T) {
	t.Run("reasoning text and signature", func(t *testing.T) {
		rc := &openai.ReasoningContentUnion{Value: &openai.ReasoningContent{ReasoningContent: &awsbedrock.ReasoningContentBlock{
			ReasoningText: &awsbedrock.ReasoningTextBlock{Text: "reasoning-marker", Signature: "signature-marker"},
		}}}
		redacted := redactReasoningContent(rc).Value.(*openai.ReasoningContent).ReasoningContent
		require.Equal(t, redaction.RedactString("reasoning-marker"), redacted.ReasoningText.Text)
		require.Equal(t, redaction.RedactString("signature-marker"), redacted.ReasoningText.Signature)
		require.Equal(t, "signature-marker", rc.Value.(*openai.ReasoningContent).ReasoningContent.ReasoningText.Signature, "original must not be mutated")
	})
	t.Run("redacted content only", func(t *testing.T) {
		rc := &openai.ReasoningContentUnion{Value: &openai.ReasoningContent{ReasoningContent: &awsbedrock.ReasoningContentBlock{
			RedactedContent: []byte("encrypted-marker"),
		}}}
		redacted := redactReasoningContent(rc).Value.(*openai.ReasoningContent).ReasoningContent
		require.Equal(t, []byte(redaction.RedactString("encrypted-marker")), redacted.RedactedContent)
		require.Nil(t, redacted.ReasoningText)
	})
}

// The space after "data:" is optional per the SSE specification, and some
// OpenAI-compatible backends omit it. The stream must still yield usage.
func TestOpenAIToOpenAI_ResponseBody_streaming_noSpaceAfterColon(t *testing.T) {
	translator := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}

	const response = `data:{"id":"chatcmpl-1","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"hi"}}]}

data:{"id":"chatcmpl-1","object":"chat.completion.chunk","model":"gpt-4o","choices":[],"usage":{"prompt_tokens":9,"completion_tokens":16,"total_tokens":25}}

data:[DONE]

`

	_, _, tokenUsage, responseModel, err := translator.ResponseBody(nil, strings.NewReader(response), true, nil)
	require.NoError(t, err)
	require.Equal(t, "gpt-4o", responseModel)

	input, ok := tokenUsage.InputTokens()
	require.True(t, ok)
	require.Equal(t, uint32(9), input)
	output, ok := tokenUsage.OutputTokens()
	require.True(t, ok)
	require.Equal(t, uint32(16), output)
	total, ok := tokenUsage.TotalTokens()
	require.True(t, ok)
	require.Equal(t, uint32(25), total)
}

func TestOpenAIToOpenAI_ResponseBody_streaming_DoneSentinel(t *testing.T) {
	const (
		toolCallDelta = `data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{}"}}]}}]}` + "\n\n"
		toolCallStop  = `data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n"
		usageOnly     = `data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"gpt-4o","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}` + "\n\n"
	)

	t.Run("synthesizes DONE on clean EndOfStream after tool_calls finish_reason", func(t *testing.T) {
		tr := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		_, nb1, _, _, err := tr.ResponseBody(nil, strings.NewReader(toolCallDelta), false, nil)
		require.NoError(t, err)
		require.Nil(t, nb1)

		_, nb2, _, _, err := tr.ResponseBody(nil, strings.NewReader(toolCallStop), true, nil)
		require.NoError(t, err)
		require.Equal(t, toolCallStop+"data: [DONE]\n\n", string(nb2))
	})

	t.Run("synthesizes DONE on empty trailing EndOfStream chunk", func(t *testing.T) {
		tr := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		_, nb1, _, _, err := tr.ResponseBody(nil, strings.NewReader(toolCallDelta+toolCallStop), false, nil)
		require.NoError(t, err)
		require.Nil(t, nb1)

		_, nb2, _, _, err := tr.ResponseBody(nil, strings.NewReader(""), true, nil)
		require.NoError(t, err)
		require.Equal(t, "data: [DONE]\n\n", string(nb2))
	})

	t.Run("synthesizes DONE after trailing usage-only chunk", func(t *testing.T) {
		tr := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		_, nb1, _, _, err := tr.ResponseBody(nil, strings.NewReader(toolCallDelta+toolCallStop), false, nil)
		require.NoError(t, err)
		require.Nil(t, nb1)

		_, nb2, usage, _, err := tr.ResponseBody(nil, strings.NewReader(usageOnly), true, nil)
		require.NoError(t, err)
		require.Equal(t, usageOnly+"data: [DONE]\n\n", string(nb2))
		total, ok := usage.TotalTokens()
		require.True(t, ok)
		require.Equal(t, uint32(15), total)
	})

	t.Run("single-batch empty data heartbeat does not suppress DONE synthesis", func(t *testing.T) {
		tr := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		singleBatch := "data: \n\n" + toolCallStop
		_, nb, _, _, err := tr.ResponseBody(nil, strings.NewReader(singleBatch), true, nil)
		require.NoError(t, err)
		require.Equal(t, singleBatch+"data: [DONE]\n\n", string(nb))
	})

	t.Run("unterminated truncated non-data prefix at EOF suppresses DONE synthesis", func(t *testing.T) {
		tr := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		_, nb1, _, _, err := tr.ResponseBody(nil, strings.NewReader(toolCallStop), false, nil)
		require.NoError(t, err)
		require.Nil(t, nb1)

		_, nb2, _, _, err := tr.ResponseBody(nil, strings.NewReader("da"), true, nil)
		require.NoError(t, err)
		require.Nil(t, nb2)
	})

	t.Run("preserves existing DONE without duplication (space, no-space, trailing space, CRLF)", func(t *testing.T) {
		for _, doneFrame := range []string{"data: [DONE]\n\n", "data:[DONE]\n\n", "data: [DONE] \n\n", "data:  [DONE]\n\n", "data: [DONE]\r\n\r\n"} {
			tr := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
			_, nb1, _, _, err := tr.ResponseBody(nil, strings.NewReader(toolCallStop+doneFrame), false, nil)
			require.NoError(t, err)
			require.Nil(t, nb1)
			_, nb2, _, _, err := tr.ResponseBody(nil, strings.NewReader(""), true, nil)
			require.NoError(t, err)
			require.Nil(t, nb2)
		}
	})

	t.Run("completes unterminated DONE frame missing SSE blank line at EOF", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			input    string
			expected string
		}{
			{
				name:     "LF without blank line",
				input:    toolCallStop + "data: [DONE]\n",
				expected: toolCallStop + "data: [DONE]\n\n",
			},
			{
				name:     "no trailing newline",
				input:    toolCallStop + "data: [DONE]",
				expected: toolCallStop + "data: [DONE]\n\n",
			},
			{
				name:     "CRLF without blank line",
				input:    "data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\r\n\r\ndata: [DONE]\r\n",
				expected: "data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\r\n\r\ndata: [DONE]\r\n\r\n",
			},
			{
				name:     "DONE followed by id field without blank line at EOF",
				input:    toolCallStop + "data: [DONE]\nid: 42\n",
				expected: toolCallStop + "data: [DONE]\nid: 42\n\n",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tr := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
				_, nb, _, _, err := tr.ResponseBody(nil, strings.NewReader(tc.input), true, nil)
				require.NoError(t, err)
				require.Equal(t, tc.expected, string(nb))
			})
		}
	})

	t.Run("preserves DONE when followed by SSE id and retry fields before blank line", func(t *testing.T) {
		tr := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		input := toolCallStop + "data: [DONE]\nid: 42\nretry: 1000\n\n"
		_, nb, _, _, err := tr.ResponseBody(nil, strings.NewReader(input), true, nil)
		require.NoError(t, err)
		require.Nil(t, nb)
	})

	t.Run("does not treat multi-line non-JSON data event starting with DONE as clean completion", func(t *testing.T) {
		tr := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		input := toolCallStop + "data: [DONE]\ndata: extra\n\n"
		_, nb, _, _, err := tr.ResponseBody(nil, strings.NewReader(input), true, nil)
		require.NoError(t, err)
		require.Nil(t, nb)
	})

	t.Run("does not treat custom SSE event carrying DONE as default DONE sentinel", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			input    string
			expected string
		}{
			{
				name:     "event before data",
				input:    toolCallStop + "event: custom\ndata: [DONE]\n\n",
				expected: toolCallStop + "event: custom\ndata: [DONE]\n\ndata: [DONE]\n\n",
			},
			{
				name:     "event after data",
				input:    toolCallStop + "data: [DONE]\nevent: custom\n\n",
				expected: toolCallStop + "data: [DONE]\nevent: custom\n\ndata: [DONE]\n\n",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tr := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
				_, nb, _, _, err := tr.ResponseBody(nil, strings.NewReader(tc.input), true, nil)
				require.NoError(t, err)
				require.Equal(t, tc.expected, string(nb))
			})
		}

		// A subsequent default event carrying [DONE] after a custom event is still recognized.
		tr := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		input := toolCallStop + "event: custom\ndata: ignore\n\ndata: [DONE]\n\n"
		_, nb, _, _, err := tr.ResponseBody(nil, strings.NewReader(input), true, nil)
		require.NoError(t, err)
		require.Nil(t, nb)

		// Explicit "event: message" before data: [DONE] is recognized as the default event type.
		trMsg := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		inputMsg := toolCallStop + "event: custom\nevent: message\ndata: [DONE]\n\n"
		_, nb, _, _, err = trMsg.ResponseBody(nil, strings.NewReader(inputMsg), true, nil)
		require.NoError(t, err)
		require.Nil(t, nb)
	})

	t.Run("does not treat literal [DONE] inside JSON content as control sentinel", func(t *testing.T) {
		tr := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		chunkWithLiteralDone := `data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"literal [DONE] text"},"finish_reason":"stop"}]}` + "\n\n"
		_, nb, _, _, err := tr.ResponseBody(nil, strings.NewReader(chunkWithLiteralDone), true, nil)
		require.NoError(t, err)
		require.Equal(t, chunkWithLiteralDone+"data: [DONE]\n\n", string(nb))
	})

	t.Run("preserves CRLF EOL style and handles no-space data prefix across split chunks", func(t *testing.T) {
		tr := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		full := "data:{\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\r\n"
		mid := len(full) / 2
		_, nb1, _, _, err := tr.ResponseBody(nil, strings.NewReader(full[:mid]), false, nil)
		require.NoError(t, err)
		require.Nil(t, nb1)

		_, nb2, _, _, err := tr.ResponseBody(nil, strings.NewReader(full[mid:]), true, nil)
		require.NoError(t, err)
		require.Equal(t, full[mid:]+"\r\ndata: [DONE]\r\n\r\n", string(nb2))
	})

	t.Run("does not synthesize DONE on mid-stream truncation without finish_reason", func(t *testing.T) {
		tr := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		_, nb, _, _, err := tr.ResponseBody(nil, strings.NewReader(toolCallDelta), true, nil)
		require.NoError(t, err)
		require.Nil(t, nb)
	})

	t.Run("multi-choice requires every seen and requested choice to finish", func(t *testing.T) {
		c0Finish := `data: {"id":"chatcmpl-1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n"
		c1Open := `data: {"id":"chatcmpl-1","choices":[{"index":1,"delta":{"content":"partial"}}]}` + "\n\n"
		c1Finish := `data: {"id":"chatcmpl-1","choices":[{"index":1,"delta":{},"finish_reason":"stop"}]}` + "\n\n"

		trMissingSecond := NewChatCompletionOpenAIToOpenAITranslator("v1", "").(*openAIToOpenAITranslatorV1ChatCompletion)
		_, _, err := trMissingSecond.RequestBody(nil, &openai.ChatCompletionRequest{Model: "gpt-4o", Stream: true, N: ptr.To(2)}, false)
		require.NoError(t, err)
		_, nb, _, _, err := trMissingSecond.ResponseBody(nil, strings.NewReader(c0Finish), true, nil)
		require.NoError(t, err)
		require.Nil(t, nb)

		trIncomplete := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		_, nb, _, _, err = trIncomplete.ResponseBody(nil, strings.NewReader(c0Finish+c1Open), true, nil)
		require.NoError(t, err)
		require.Nil(t, nb)

		trComplete := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		_, nb, _, _, err = trComplete.ResponseBody(nil, strings.NewReader(c0Finish+c1Open+c1Finish), true, nil)
		require.NoError(t, err)
		require.Equal(t, c0Finish+c1Open+c1Finish+"data: [DONE]\n\n", string(nb))
	})

	t.Run("does not synthesize DONE on stream error event or error+usage payload", func(t *testing.T) {
		for _, tc := range []struct {
			frame string
			total uint32
		}{
			{frame: "event: error\ndata: {\"error\":{\"message\":\"upstream failed\"}}\n\n"},
			{frame: "data: {\"error\":{\"message\":\"upstream timeout\"},\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n", total: 15},
			{frame: "data: {\"error\":{\"message\":\"upstream failed\"},\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n", total: 15},
			{frame: "data: {\"error\":{\"message\":\"upstream failed\"},\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"error\"}]}\n\n"},
		} {
			tr := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
			_, nb, usage, _, err := tr.ResponseBody(nil, strings.NewReader(toolCallStop+tc.frame), true, nil)
			require.NoError(t, err)
			require.Nil(t, nb)
			total, hasTotal := usage.TotalTokens()
			require.Equal(t, tc.total != 0, hasTotal)
			require.Equal(t, tc.total, total)
		}
	})

	t.Run("honors named SSE payload errors without treating custom choices as default", func(t *testing.T) {
		for _, frame := range []string{
			"event: provider_error\ndata: {\"error\":{\"message\":\"upstream failed\"}}\n\n",
			"data: {\"error\":{\"message\":\"upstream failed\"}}\nevent: provider_error\n\n",
			"event: provider_error\ndata: {\"error\":\ndata: {\"message\":\"upstream failed\"}}\n\n",
		} {
			tr := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
			_, nb, _, _, err := tr.ResponseBody(nil, strings.NewReader(toolCallStop+frame), true, nil)
			require.NoError(t, err)
			require.Nil(t, nb)
		}
	})

	t.Run("bare event resets the name and additional spaces remain part of the name", func(t *testing.T) {
		tr := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		input := toolCallStop + "event: metrics\nevent\ndata: [DONE]\n\n"
		_, nb, _, _, err := tr.ResponseBody(nil, strings.NewReader(input), true, nil)
		require.NoError(t, err)
		require.Nil(t, nb)

		tr = &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		input = toolCallStop + "event:  message\ndata: [DONE]\n\n"
		_, nb, _, _, err = tr.ResponseBody(nil, strings.NewReader(input), true, nil)
		require.NoError(t, err)
		require.Equal(t, input+"data: [DONE]\n\n", string(nb))
	})

	t.Run("requested choice indices must finish", func(t *testing.T) {
		tr := NewChatCompletionOpenAIToOpenAITranslator("v1", "").(*openAIToOpenAITranslatorV1ChatCompletion)
		_, _, err := tr.RequestBody(nil, &openai.ChatCompletionRequest{Model: "gpt-4o", Stream: true, N: ptr.To(2)}, false)
		require.NoError(t, err)
		_, nb, _, _, err := tr.ResponseBody(nil, strings.NewReader(toolCallStop+strings.Replace(toolCallStop, `"index":0`, `"index":2`, 1)), true, nil)
		require.NoError(t, err)
		require.Nil(t, nb)
	})

	t.Run("does not mutate compressed or non-SSE responses (case-insensitive headers)", func(t *testing.T) {
		for _, hdrs := range []map[string]string{
			{"content-encoding": "gzip"},
			{"Content-Encoding": "gzip"},
			{"content-type": "application/json"},
			{"Content-Type": "text/plain; charset=utf-8"},
		} {
			tr := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
			_, nb, _, _, err := tr.ResponseBody(hdrs, strings.NewReader(toolCallDelta+toolCallStop), true, nil)
			require.NoError(t, err)
			require.Nil(t, nb)
		}
	})

	t.Run("Azure OpenAI translator enforces N > 1 choice guard", func(t *testing.T) {
		c0Finish := `data: {"id":"chatcmpl-1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n"
		tr := NewChatCompletionOpenAIToAzureOpenAITranslator("2024-02-01", "")
		_, _, err := tr.RequestBody(nil, &openai.ChatCompletionRequest{Model: "gpt-4o", Stream: true, N: ptr.To(2)}, false)
		require.NoError(t, err)
		_, nb, _, _, err := tr.ResponseBody(nil, strings.NewReader(c0Finish), true, nil)
		require.NoError(t, err)
		require.Nil(t, nb)
	})

	t.Run("supports multiline SSE data JSON and ignores custom event finish_reason", func(t *testing.T) {
		tr := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		multiline := "data: {\"id\":\"chatcmpl-1\",\"model\":\"gpt-4o\",\"choices\":[\ndata: {\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n"
		_, nb, _, model, err := tr.ResponseBody(nil, strings.NewReader(multiline), true, nil)
		require.NoError(t, err)
		require.Equal(t, "gpt-4o", model)
		require.Equal(t, multiline+"data: [DONE]\n\n", string(nb))

		// Custom event before or after data must not pollute choice completion state.
		for _, customFrame := range []string{
			"event: custom\n" + toolCallStop,
			strings.TrimSuffix(toolCallStop, "\n") + "event: custom\n\n",
		} {
			trCustom := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
			_, nbCustom, _, _, customErr := trCustom.ResponseBody(nil, strings.NewReader(customFrame), true, nil)
			require.NoError(t, customErr)
			require.Nil(t, nbCustom)
		}

		// Same-event overwrite back to message preserves [DONE] detection without duplicating.
		trOverwrite := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		inputOverwrite := toolCallStop + "data: [DONE]\nevent: custom\nevent: message\n\n"
		_, nbOverwrite, _, _, err := trOverwrite.ResponseBody(nil, strings.NewReader(inputOverwrite), true, nil)
		require.NoError(t, err)
		require.Nil(t, nbOverwrite)
	})

	t.Run("handles cross-chunk CRLF, dangling CR, pure CR, and split UTF-8 BOM", func(t *testing.T) {
		// Cross-chunk CRLF split: chunk1 ends with \r, chunk2 starts with \n.
		trSplitCRLF := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		chunk1 := strings.TrimSuffix(toolCallStop, "\n\n") + "\r"
		_, nb1, _, _, err := trSplitCRLF.ResponseBody(nil, strings.NewReader(chunk1), false, nil)
		require.NoError(t, err)
		require.Nil(t, nb1)
		_, nb2, _, _, err := trSplitCRLF.ResponseBody(nil, strings.NewReader("\n"), true, nil)
		require.NoError(t, err)
		require.Equal(t, "\n\r\ndata: [DONE]\r\n\r\n", string(nb2))

		// Trailing lone \r in CRLF stream completes the CRLF cleanly without malformed \r\r\n.
		trDanglingCR := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		dangling := strings.TrimSuffix(toolCallStop, "\n\n") + "\r\n\r"
		_, nbDangling, _, _, err := trDanglingCR.ResponseBody(nil, strings.NewReader(dangling), true, nil)
		require.NoError(t, err)
		require.Equal(t, dangling+"\ndata: [DONE]\r\n\r\n", string(nbDangling))

		// Pure CR line endings.
		trCR := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		pureCR := strings.TrimSuffix(toolCallStop, "\n\n") + "\r\r"
		_, nbCR, _, _, err := trCR.ResponseBody(nil, strings.NewReader(pureCR), true, nil)
		require.NoError(t, err)
		require.Equal(t, pureCR+"data: [DONE]\r\r", string(nbCR))

		// Leading UTF-8 BOM split across first two chunks.
		trBOM := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		_, nbBOM1, _, _, err := trBOM.ResponseBody(nil, strings.NewReader("\xef\xbb"), false, nil)
		require.NoError(t, err)
		require.Nil(t, nbBOM1)
		_, nbBOM2, _, _, err := trBOM.ResponseBody(nil, strings.NewReader("\xbf"+toolCallStop), true, nil)
		require.NoError(t, err)
		require.Equal(t, "\xbf"+toolCallStop+"data: [DONE]\n\n", string(nbBOM2))
	})

	t.Run("suppresses DONE on finish_reason error, malformed trailing data, and truncated JSON, but allows null error", func(t *testing.T) {
		// finish_reason: "error" suppresses DONE.
		trFinishErr := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		finishErrChunk := `data: {"id":"chatcmpl-1","choices":[{"index":0,"delta":{},"finish_reason":"error"}]}` + "\n\n"
		_, nb, _, _, err := trFinishErr.ResponseBody(nil, strings.NewReader(finishErrChunk), true, nil)
		require.NoError(t, err)
		require.Nil(t, nb)

		// Malformed data line with newline after finish_reason suppresses DONE.
		trMalformed := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		_, nb, _, _, err = trMalformed.ResponseBody(nil, strings.NewReader(toolCallStop+"data: upstream reset\n"), true, nil)
		require.NoError(t, err)
		require.Nil(t, nb)

		// Truncated JSON at EOF suppresses DONE.
		trTruncJSON := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		_, nb, _, _, err = trTruncJSON.ResponseBody(nil, strings.NewReader(toolCallStop+`data: {"choices":`), true, nil)
		require.NoError(t, err)
		require.Nil(t, nb)

		// Explicit "error": null does not suppress DONE.
		trNullErr := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		nullErrChunk := `data: {"id":"chatcmpl-1","choices":[],"error":null}` + "\n\n"
		_, nb, _, _, err = trNullErr.ResponseBody(nil, strings.NewReader(toolCallStop+nullErrChunk), true, nil)
		require.NoError(t, err)
		require.Equal(t, toolCallStop+nullErrChunk+"data: [DONE]\n\n", string(nb))

		// Literal "error" text inside delta.content does not trigger top-level error suppression.
		trNestedErrText := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		nestedErrChunk := `data: {"id":"chatcmpl-1","choices":[{"index":0,"delta":{"content":"check \"error\" field"},"finish_reason":"stop"}]}` + "\n\n"
		_, nb, _, _, err = trNestedErrText.ResponseBody(nil, strings.NewReader(nestedErrChunk), true, nil)
		require.NoError(t, err)
		require.Equal(t, nestedErrChunk+"data: [DONE]\n\n", string(nb))
	})

	t.Run("handles multiline JSON with standalone empty object, SSE comments, identity encoding, and CRLF single dangling CR", func(t *testing.T) {
		// Multiline pretty-printed JSON containing a standalone "{}" line.
		trPretty := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		prettyJSON := "data: {\n" +
			"data:   \"id\": \"chatcmpl-1\",\n" +
			"data:   \"model\": \"gpt-4o\",\n" +
			"data:   \"choices\": [{\n" +
			"data:     \"index\": 0,\n" +
			"data:     \"finish_reason\": \"tool_calls\",\n" +
			"data:     \"delta\":\n" +
			"data:     {}\n" +
			"data:   }]\n" +
			"data: }\n\n"
		_, nbPretty, _, model, err := trPretty.ResponseBody(nil, strings.NewReader(prettyJSON), true, nil)
		require.NoError(t, err)
		require.Equal(t, "gpt-4o", model)
		require.Equal(t, prettyJSON+"data: [DONE]\n\n", string(nbPretty))

		// SSE comment heartbeat and Content-Encoding: Identity allow DONE synthesis.
		trComment := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		hdrs := map[string]string{"Content-Encoding": "Identity", "Content-Type": "text/event-stream"}
		withComment := ": keep-alive\n\n" + toolCallStop
		_, nbComment, _, _, err := trComment.ResponseBody(hdrs, strings.NewReader(withComment), true, nil)
		require.NoError(t, err)
		require.Equal(t, withComment+"data: [DONE]\n\n", string(nbComment))

		// CRLF stream whose final chunk ends with a single dangling CR (trailingEOLCount == 1).
		trSingleCR := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		firstCRLF := strings.ReplaceAll(toolCallDelta, "\n", "\r\n")
		lastSingleCR := strings.TrimSuffix(toolCallStop, "\n\n") + "\r"
		_, nbFirst, _, _, err := trSingleCR.ResponseBody(nil, strings.NewReader(firstCRLF), false, nil)
		require.NoError(t, err)
		require.Nil(t, nbFirst)
		_, nbLast, _, _, err := trSingleCR.ResponseBody(nil, strings.NewReader(lastSingleCR), true, nil)
		require.NoError(t, err)
		require.Equal(t, lastSingleCR+"\n\r\ndata: [DONE]\r\n\r\n", string(nbLast))
	})

	t.Run("suppresses DONE on mixed valid+malformed data block and EOF unterminated control or bare data prefixes", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			input string
		}{
			{
				name:  "mixed valid and malformed data lines in same event block",
				input: strings.TrimSuffix(toolCallStop, "\n") + "data: truncated\n\n",
			},
			{
				name:  "unterminated bare data prefix at EOF",
				input: toolCallStop + "data: ",
			},
			{
				name:  "unterminated event field at EOF",
				input: toolCallStop + "event: foo",
			},
			{
				name:  "unterminated id field at EOF",
				input: toolCallStop + "id: 42",
			},
			{
				name:  "unterminated retry field at EOF",
				input: toolCallStop + "retry: 1000",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tr := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
				_, nb, _, _, err := tr.ResponseBody(nil, strings.NewReader(tc.input), true, nil)
				require.NoError(t, err)
				require.Nil(t, nb)
			})
		}
	})

	t.Run("bounds SSE event buffer memory on oversized events while allowing large valid single-line JSON chunks", func(t *testing.T) {
		// Oversized unparseable event block (exceeds maxSSEEventBufferBytes) drops buffer and suppresses DONE.
		trByteCap := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		oversizedLine := "data: " + strings.Repeat("x", maxSSEEventBufferBytes+16) + "\n\n"
		_, nbByteCap, _, _, err := trByteCap.ResponseBody(nil, strings.NewReader(toolCallStop+oversizedLine), true, nil)
		require.NoError(t, err)
		require.Nil(t, nbByteCap)
		require.Empty(t, trByteCap.streamEventDataLines)
		require.Zero(t, trByteCap.streamEventDataBytes)

		// Oversized line count (exceeds maxSSEEventDataLines even with empty data: lines) drops buffer and suppresses DONE.
		trLineCap := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		manyEmptyLines := strings.Repeat("data:\n", maxSSEEventDataLines+2) + "\n"
		_, nbLineCap, _, _, err := trLineCap.ResponseBody(nil, strings.NewReader(toolCallStop+manyEmptyLines), true, nil)
		require.NoError(t, err)
		require.Nil(t, nbLineCap)
		require.Empty(t, trLineCap.streamEventDataLines)

		// Large valid single-line JSON chunk (> maxSSEEventBufferBytes) does not overflow and still synthesizes DONE.
		trLargeValid := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		largeArg := strings.Repeat("a", maxSSEEventBufferBytes+32)
		largeChunk := `data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"` + largeArg + `"},"finish_reason":"tool_calls"}]}` + "\n\n"
		_, nbLarge, _, model, err := trLargeValid.ResponseBody(nil, strings.NewReader(largeChunk), true, nil)
		require.NoError(t, err)
		require.Equal(t, "gpt-4o", model)
		require.Equal(t, largeChunk+"data: [DONE]\n\n", string(nbLarge))
		require.Empty(t, trLargeValid.streamEventDataLines)
	})

	t.Run("large single-line JSON followed by any second data line in same block overflows and fails closed", func(t *testing.T) {
		largeArg := strings.Repeat("a", maxSSEEventBufferBytes+32)
		largeLine := `data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"` + largeArg + `"},"finish_reason":"tool_calls"}]}` + "\n"

		for _, tc := range []struct {
			name   string
			second string
		}{
			{name: "followed by [DONE]", second: "data: [DONE]\n\n"},
			{name: "followed by empty object", second: "data: {}\n\n"},
			{name: "followed by null", second: "data: null\n\n"},
			{name: "followed by second large JSON", second: largeLine + "\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tr := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
				_, nb, _, _, err := tr.ResponseBody(nil, strings.NewReader(toolCallStop+largeLine+tc.second), true, nil)
				require.NoError(t, err)
				require.Nil(t, nb)
				require.Empty(t, tr.streamEventDataLines)
				require.Empty(t, tr.streamEventParsedChunks)
			})
		}
	})

	t.Run("overflow short-circuits remaining block lines, resets on blank line, handles oversized event name, and covers multiline nested object fallback", func(t *testing.T) {
		// Overflowed block short-circuits a subsequent valid JSON line in the same block (no usage/model update)
		// and resets per-event overflow flag after the blank line while keeping DONE suppressed.
		trOverflow := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		oversizedBlock := "data: " + strings.Repeat("x", maxSSEEventBufferBytes+16) + "\n" +
			`data: {"id":"ignored","model":"should-not-record","usage":{"total_tokens":99}}` + "\n\n" +
			toolCallStop
		_, nbOverflow, usageOverflow, modelOverflow, err := trOverflow.ResponseBody(nil, strings.NewReader(oversizedBlock), true, nil)
		require.NoError(t, err)
		require.Nil(t, nbOverflow)
		require.Equal(t, "gpt-4o", modelOverflow)
		require.Equal(t, tokenUsageFrom(-1, -1, -1, -1, -1, -1), usageOverflow)

		// Oversized custom event name (with newline) uses O(1) enum and does not break subsequent clean completion.
		trBigEvent := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		bigEvent := "event: " + strings.Repeat("e", maxSSEEventBufferBytes+16) + "\n\n" + toolCallStop
		_, nbBigEvent, _, _, err := trBigEvent.ResponseBody(nil, strings.NewReader(bigEvent), true, nil)
		require.NoError(t, err)
		require.Equal(t, bigEvent+"data: [DONE]\n\n", string(nbBigEvent))

		// Unterminated oversized event name at EOF suppresses DONE.
		trBigEventEOF := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		bigEventEOF := toolCallStop + "event: " + strings.Repeat("e", 1024)
		_, nbBigEventEOF, _, _, err := trBigEventEOF.ResponseBody(nil, strings.NewReader(bigEventEOF), true, nil)
		require.NoError(t, err)
		require.Nil(t, nbBigEventEOF)

		// Multiline pretty-printed JSON containing a standalone non-empty JSON object line (len > 2)
		// exercises the joined-payload fallback in dispatchSSEEvent.
		trNested := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		nestedJSON := "data: {\n" +
			"data:   \"id\": \"chatcmpl-1\",\n" +
			"data:   \"model\": \"gpt-4o\",\n" +
			"data:   \"choices\": [{\n" +
			"data:     \"index\": 0,\n" +
			"data:     \"finish_reason\": \"tool_calls\",\n" +
			"data:     \"delta\":\n" +
			"data:     {\"content\":\"hi\"}\n" +
			"data:   }]\n" +
			"data: }\n\n"
		_, nbNested, _, modelNested, err := trNested.ResponseBody(nil, strings.NewReader(nestedJSON), true, nil)
		require.NoError(t, err)
		require.Equal(t, "gpt-4o", modelNested)
		require.Equal(t, nestedJSON+"data: [DONE]\n\n", string(nbNested))
	})

	t.Run("preserves usage, model, and span telemetry for named SSE error events regardless of field order", func(t *testing.T) {
		const errPayload = `{"error":{"message":"upstream failed"},"model":"gpt-4o-err","usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`
		multilineErr := "event: error\n" +
			"data: {\n" +
			"data:   \"error\": {\"message\": \"upstream failed\"},\n" +
			"data:   \"model\": \"gpt-4o-err\",\n" +
			"data:   \"usage\": {\"prompt_tokens\": 10, \"completion_tokens\": 5, \"total_tokens\": 15}\n" +
			"data: }\n\n"

		for _, tc := range []struct {
			name  string
			frame string
		}{
			{name: "event: error before single-line data", frame: "event: error\ndata: " + errPayload + "\n\n"},
			{name: "event: error after single-line data", frame: "data: " + errPayload + "\nevent: error\n\n"},
			{name: "event: error before multiline pretty-printed data", frame: multilineErr},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s := &testotel.MockSpan{}
				tr := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
				_, nb, usage, model, err := tr.ResponseBody(nil, strings.NewReader(toolCallStop+tc.frame), true, s)
				require.NoError(t, err)
				require.Nil(t, nb)
				require.Equal(t, "gpt-4o-err", model)
				require.Equal(t, tokenUsageFrom(10, -1, -1, 5, 15, -1), usage)
				require.Len(t, s.RespChunks, 2)
			})
		}
	})

	t.Run("does not synthesize DONE when missing blank line joins two valid JSON data lines into one SSE event", func(t *testing.T) {
		contentChunk := `data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"hello"}}]}` + "\n"
		terminalChunk := `data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}` + "\n\n"

		s := &testotel.MockSpan{}
		tr := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		_, nb, usage, model, err := tr.ResponseBody(nil, strings.NewReader(contentChunk+terminalChunk), true, s)
		require.NoError(t, err)
		require.Nil(t, nb)
		// Per-line telemetry is still preserved even though the joined SSE payload is malformed.
		require.Equal(t, "gpt-4o", model)
		require.Equal(t, tokenUsageFrom(7, -1, -1, 3, 10, -1), usage)
		require.Len(t, s.RespChunks, 2)

		// Also verify an error line joined with another JSON line in the same block sets streamSeenError.
		trErr := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		errLine := `data: {"error":{"message":"boom"}}` + "\n"
		_, nbErr, _, _, err := trErr.ResponseBody(nil, strings.NewReader(contentChunk+errLine+"\n"), true, nil)
		require.NoError(t, err)
		require.Nil(t, nbErr)
		require.True(t, trErr.streamSeenError)
	})

	t.Run("ObserveMutatedRequestBody reconciles effective n and fails closed on invalid mutation", func(t *testing.T) {
		c0Finish := `data: {"id":"chatcmpl-1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n"
		c1Finish := `data: {"id":"chatcmpl-1","choices":[{"index":1,"delta":{},"finish_reason":"stop"}]}` + "\n\n"

		// Raising n from omitted (1) to 2 via backend body mutation suppresses DONE until both choices finish.
		trRaise := &openAIToOpenAITranslatorV1ChatCompletion{}
		_, _, err := trRaise.RequestBody(nil, &openai.ChatCompletionRequest{Model: "gpt-4o", Stream: true}, false)
		require.NoError(t, err)
		trRaise.ObserveMutatedRequestBody([]byte(`{"model":"gpt-4o","stream":true,"n":2}`))
		_, nbPartial, _, _, err := trRaise.ResponseBody(nil, strings.NewReader(c0Finish), true, nil)
		require.NoError(t, err)
		require.Nil(t, nbPartial)

		_, err = trRaise.ResponseHeaders(nil)
		require.NoError(t, err)
		_, nbBoth, _, _, err := trRaise.ResponseBody(nil, strings.NewReader(c0Finish+c1Finish), true, nil)
		require.NoError(t, err)
		require.Equal(t, c0Finish+c1Finish+"data: [DONE]\n\n", string(nbBoth))

		// Lowering/removing n from 2 back to 1 allows single-choice completion to synthesize DONE.
		trLower := &openAIToOpenAITranslatorV1ChatCompletion{}
		_, _, err = trLower.RequestBody(nil, &openai.ChatCompletionRequest{Model: "gpt-4o", Stream: true, N: ptr.To(2)}, false)
		require.NoError(t, err)
		trLower.ObserveMutatedRequestBody([]byte(`{"model":"gpt-4o","stream":true}`))
		_, nbSingle, _, _, err := trLower.ResponseBody(nil, strings.NewReader(c0Finish), true, nil)
		require.NoError(t, err)
		require.Equal(t, c0Finish+"data: [DONE]\n\n", string(nbSingle))

		// Non-integer n or stream:false in mutated body fails closed and suppresses DONE; retry RequestBody clears it.
		for _, badBody := range []string{
			`{"model":"gpt-4o","stream":true,"n":"2"}`,
			`{"model":"gpt-4o","stream":false}`,
		} {
			trBad := &openAIToOpenAITranslatorV1ChatCompletion{}
			_, _, err = trBad.RequestBody(nil, &openai.ChatCompletionRequest{Model: "gpt-4o", Stream: true}, false)
			require.NoError(t, err)
			trBad.ObserveMutatedRequestBody([]byte(badBody))
			_, nbBad, _, _, err := trBad.ResponseBody(nil, strings.NewReader(c0Finish), true, nil)
			require.NoError(t, err)
			require.Nil(t, nbBad)
		}

		// Non-streaming translator ignores ObserveMutatedRequestBody.
		trNonStream := &openAIToOpenAITranslatorV1ChatCompletion{}
		trNonStream.ObserveMutatedRequestBody([]byte(`{"stream":true,"n":2}`))
		require.False(t, trNonStream.stream)
		require.Zero(t, trNonStream.streamExpectedChoices)
	})

	t.Run("ResponseHeaders resets streaming state across retries", func(t *testing.T) {
		tr := &openAIToOpenAITranslatorV1ChatCompletion{stream: true}
		// First attempt ends with an error event (must suppress DONE).
		_, nbErr, _, _, err := tr.ResponseBody(nil, strings.NewReader(toolCallStop+"event: error\ndata: {\"error\":{\"message\":\"boom\"}}\n\n"), true, nil)
		require.NoError(t, err)
		require.Nil(t, nbErr)

		// Retry 1: ResponseHeaders resets error state so clean completion synthesizes DONE.
		hdrs := map[string]string{"content-type": "text/event-stream; charset=utf-8"}
		_, err = tr.ResponseHeaders(hdrs)
		require.NoError(t, err)
		_, nb1, _, _, err := tr.ResponseBody(hdrs, strings.NewReader(toolCallStop), true, nil)
		require.NoError(t, err)
		require.Equal(t, toolCallStop+"data: [DONE]\n\n", string(nb1))

		// Retry 2: after a stream that saw [DONE], ResponseHeaders resets seenDone state.
		_, err = tr.ResponseHeaders(hdrs)
		require.NoError(t, err)
		_, nbSeenDone, _, _, err := tr.ResponseBody(hdrs, strings.NewReader(toolCallStop+"data: [DONE]\n\n"), true, nil)
		require.NoError(t, err)
		require.Nil(t, nbSeenDone)

		_, err = tr.ResponseHeaders(hdrs)
		require.NoError(t, err)
		_, nb2, _, _, err := tr.ResponseBody(hdrs, strings.NewReader(toolCallStop), true, nil)
		require.NoError(t, err)
		require.Equal(t, toolCallStop+"data: [DONE]\n\n", string(nb2))
	})
}

// Exercise the response entry point at every byte boundary with and without tracing.
func TestOpenAIToOpenAI_ResponseBody_streaming_DoneSentinelReview(t *testing.T) {
	const (
		stop            = `data: {"choices":[{"index":0,"finish_reason":"stop"}]}` + "\n\n"
		stopOne         = `data: {"choices":[{"index":1,"finish_reason":"stop"}]}` + "\n\n"
		badCreatedError = `{"error":{"message":"failed"},"created":null}`
		escapedError    = `{"\u0065rror":{"message":"failed"}}`
	)
	for _, tc := range []struct {
		name     string
		input    string
		n        int
		wantDone bool
	}{
		{name: "named error despite invalid chat chunk", input: stop + "event: provider_error\ndata: " + badCreatedError + "\n\n"},
		{name: "named error despite invalid chat chunk reversed", input: stop + "data: " + badCreatedError + "\nevent: provider_error\n\n"},
		{name: "named multiline invalid chat chunk with error", input: stop + "event: provider_error\ndata: {\ndata: \"error\":{\"message\":\"failed\"},\ndata: \"created\":null}\n\n"},
		{name: "named escaped error key", input: stop + "event: provider_error\ndata: " + escapedError + "\n\n"},
		{name: "default escaped error key", input: stop + "data: " + escapedError + "\n\n"},
		{name: "named null error with invalid chat chunk ignored", input: stop + "event: provider_metrics\ndata: {\"error\":null,\"created\":null}\n\n", wantDone: true},
		{name: "named nested error ignored", input: stop + "event: provider_metrics\ndata: {\"extra\":{\"error\":true},\"created\":null}\n\n", wantDone: true},
		{name: "last event message controls block", input: "event: error\nevent: message\n" + stop, wantDone: true},
		{name: "bare event resets error", input: "event: error\nevent\n" + stop, wantDone: true},
		{name: "last event message after data controls block", input: "event: error\n" + strings.TrimSuffix(stop, "\n") + "event: message\n\n", wantDone: true},
		{name: "last event error controls block", input: "event: message\nevent: error\n" + stop},
		{name: "prior dispatched error is sticky", input: "event: error\ndata: {}\n\n" + stop},
		{name: "error name without data does not dispatch", input: stop + "event: error\nid: 5\n\n", wantDone: true},
		{name: "error name with only comment does not dispatch", input: "event: error\n: comment\n\n" + stop, wantDone: true},
		{name: "bare data dispatches empty error event", input: stop + "event: error\ndata\n\n"},
		{name: "empty data dispatches error event", input: stop + "event: error\ndata:\n\n"},
		{name: "bare data default heartbeat is ignored for completion", input: stop + "data\n\n", wantDone: true},
		{name: "missing index cannot finish zero", input: `data: {"choices":[{"finish_reason":"stop"}]}` + "\n\n" + stopOne, n: 2},
		{name: "null index cannot finish zero", input: `data: {"choices":[{"index":null,"finish_reason":"stop"}]}` + "\n\n" + stopOne, n: 2},
		{name: "valid explicit zero and one", input: stop + stopOne, n: 2, wantDone: true},
		{name: "single-choice index omission stays compatible", input: `data: {"choices":[{"finish_reason":"stop"}]}` + "\n\n", wantDone: true},
		{name: "default invalid chat chunk does not complete", input: stop + "data: {\"created\":null,\"choices\":[{\"index\":0,\"delta\":{}}]}\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, tracing := range []bool{false, true} {
				for i := 0; i <= len(tc.input); i++ {
					var span tracingapi.ChatCompletionSpan
					if tracing {
						span = &testotel.MockSpan{}
					}
					tr := &openAIToOpenAITranslatorV1ChatCompletion{stream: true, streamExpectedChoices: tc.n}
					_, first, _, _, err := tr.ResponseBody(nil, strings.NewReader(tc.input[:i]), false, span)
					require.NoError(t, err)
					require.Nil(t, first)
					_, last, _, _, err := tr.ResponseBody(nil, strings.NewReader(tc.input[i:]), true, span)
					require.NoError(t, err)
					if tc.wantDone {
						require.Equal(t, tc.input[i:]+"data: [DONE]\n\n", string(last), "split=%d tracing=%v", i, tracing)
					} else {
						require.Nil(t, last, "split=%d tracing=%v", i, tracing)
					}
				}
			}
		})
	}
}
