// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"bytes"
	"encoding/base64"
	"io"
	"strconv"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	anthropicschema "github.com/envoyproxy/ai-gateway/internal/apischema/anthropic"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/metrics"
)

func TestAnthropicToAWSAnthropicTranslator_RequestBody_ModelNameOverride(t *testing.T) {
	tests := []struct {
		name           string
		override       string
		inputModel     string
		expectedModel  string
		expectedInPath string
	}{
		{
			name:           "no override uses original model",
			override:       "",
			inputModel:     "anthropic.claude-3-haiku-20240307-v1:0",
			expectedModel:  "anthropic.claude-3-haiku-20240307-v1:0",
			expectedInPath: "anthropic.claude-3-haiku-20240307-v1:0",
		},
		{
			name:           "override replaces model in body and path",
			override:       "anthropic.claude-3-sonnet-20240229-v1:0",
			inputModel:     "anthropic.claude-3-haiku-20240307-v1:0",
			expectedModel:  "anthropic.claude-3-sonnet-20240229-v1:0",
			expectedInPath: "anthropic.claude-3-sonnet-20240229-v1:0",
		},
		{
			name:           "override with empty input model",
			override:       "anthropic.claude-3-opus-20240229-v1:0",
			inputModel:     "",
			expectedModel:  "anthropic.claude-3-opus-20240229-v1:0",
			expectedInPath: "anthropic.claude-3-opus-20240229-v1:0",
		},
		{
			name:           "model with ARN format",
			override:       "",
			inputModel:     "arn:aws:bedrock:eu-central-1:000000000:application-inference-profile/aaaaaaaaa",
			expectedModel:  "arn:aws:bedrock:eu-central-1:000000000:application-inference-profile/aaaaaaaaa",
			expectedInPath: "arn:aws:bedrock:eu-central-1:000000000:application-inference-profile%2Faaaaaaaaa",
		},
		{
			name:           "global model ID",
			override:       "",
			inputModel:     "global.anthropic.claude-sonnet-4-5-20250929-v1:0",
			expectedModel:  "global.anthropic.claude-sonnet-4-5-20250929-v1:0",
			expectedInPath: "global.anthropic.claude-sonnet-4-5-20250929-v1:0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			translator := NewAnthropicToAWSAnthropicTranslator("bedrock-2023-05-31", tt.override)

			// Create the request using map structure.
			originalReq := &anthropicschema.MessagesRequest{
				Model: tt.inputModel,
				Messages: []anthropicschema.MessageParam{
					{
						Role:    anthropicschema.MessageRoleUser,
						Content: anthropicschema.MessageContent{Text: "Hello"},
					},
				},
			}

			rawBody, err := json.Marshal(originalReq)
			require.NoError(t, err)

			headerMutation, bodyMutation, err := translator.RequestBody(rawBody, originalReq, false)
			require.NoError(t, err)
			require.NotNil(t, headerMutation)
			require.NotNil(t, bodyMutation)

			// Check path header contains expected model (URL encoded).
			// Use the last element as it takes precedence when multiple headers are set.
			pathHeader := headerMutation[len(headerMutation)-2]
			require.Equal(t, pathHeaderName, pathHeader.Key())
			expectedPath := "/model/" + tt.expectedInPath + "/invoke"
			assert.Equal(t, expectedPath, pathHeader.Value())

			// Check that model field is removed from body (since it's in the path).
			var modifiedReq map[string]any
			err = json.Unmarshal(bodyMutation, &modifiedReq)
			require.NoError(t, err)
			_, hasModel := modifiedReq["model"]
			assert.False(t, hasModel, "model field should be removed from request body")

			// Verify anthropic_version field is added (required by AWS Bedrock).
			version, hasVersion := modifiedReq["anthropic_version"]
			assert.True(t, hasVersion, "anthropic_version should be added for AWS Bedrock")
			assert.Equal(t, "bedrock-2023-05-31", version, "anthropic_version should match the configured version")
		})
	}
}

func TestAnthropicToAWSAnthropicTranslator_RequestBody_StreamingPaths(t *testing.T) {
	tests := []struct {
		name               string
		stream             any
		expectedPathSuffix string
	}{
		{
			name:               "non-streaming uses /invoke",
			stream:             false,
			expectedPathSuffix: "/invoke",
		},
		{
			name:               "streaming uses /invoke-with-response-stream",
			stream:             true,
			expectedPathSuffix: "/invoke-with-response-stream",
		},
		{
			name:               "missing stream defaults to /invoke",
			stream:             nil,
			expectedPathSuffix: "/invoke",
		},
		{
			name:               "non-boolean stream defaults to /invoke",
			stream:             "true",
			expectedPathSuffix: "/invoke",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			translator := NewAnthropicToAWSAnthropicTranslator("bedrock-2023-05-31", "")

			parsedReq := &anthropicschema.MessagesRequest{
				Model: "anthropic.claude-3-sonnet-20240229-v1:0",
				Messages: []anthropicschema.MessageParam{
					{
						Role: anthropicschema.MessageRoleUser,
						Content: anthropicschema.MessageContent{
							Array: []anthropicschema.ContentBlockParam{
								{Text: &anthropicschema.TextBlockParam{Text: "Hello"}},
							},
						},
					},
				},
			}
			if tt.stream != nil {
				if streamVal, ok := tt.stream.(bool); ok {
					parsedReq.Stream = streamVal
				}
			}

			rawBody, err := json.Marshal(parsedReq)
			require.NoError(t, err)

			headerMutation, _, err := translator.RequestBody(rawBody, parsedReq, false)
			require.NoError(t, err)
			require.NotNil(t, headerMutation)

			// Check path contains expected suffix.
			// Use the last element as it takes precedence when multiple headers are set.
			pathHeader := headerMutation[len(headerMutation)-2]
			expectedPath := "/model/anthropic.claude-3-sonnet-20240229-v1:0" + tt.expectedPathSuffix
			assert.Equal(t, expectedPath, pathHeader.Value())
		})
	}
}

func TestAnthropicToAWSAnthropicTranslator_URLEncoding(t *testing.T) {
	tests := []struct {
		name         string
		modelID      string
		expectedPath string
	}{
		{
			name:         "simple model ID with colon",
			modelID:      "anthropic.claude-3-sonnet-20240229-v1:0",
			expectedPath: "/model/anthropic.claude-3-sonnet-20240229-v1:0/invoke",
		},
		{
			name:         "full ARN with multiple special characters",
			modelID:      "arn:aws:bedrock:us-east-1:123456789012:foundation-model/anthropic.claude-3-sonnet-20240229-v1:0",
			expectedPath: "/model/arn:aws:bedrock:us-east-1:123456789012:foundation-model%2Fanthropic.claude-3-sonnet-20240229-v1:0/invoke",
		},
		{
			name:         "global model prefix",
			modelID:      "global.anthropic.claude-sonnet-4-5-20250929-v1:0",
			expectedPath: "/model/global.anthropic.claude-sonnet-4-5-20250929-v1:0/invoke",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			translator := NewAnthropicToAWSAnthropicTranslator("bedrock-2023-05-31", "")

			originalReq := &anthropicschema.MessagesRequest{
				Model: tt.modelID,
				Messages: []anthropicschema.MessageParam{
					{
						Role: anthropicschema.MessageRoleUser,
						Content: anthropicschema.MessageContent{
							Array: []anthropicschema.ContentBlockParam{
								{Text: &anthropicschema.TextBlockParam{Text: "Hello"}},
							},
						},
					},
				},
			}

			rawBody, err := json.Marshal(originalReq)
			require.NoError(t, err)

			headerMutation, _, err := translator.RequestBody(rawBody, originalReq, false)
			require.NoError(t, err)
			require.NotNil(t, headerMutation)

			// Use the last element as it takes precedence when multiple headers are set.
			pathHeader := headerMutation[len(headerMutation)-2]
			assert.Equal(t, pathHeaderName, pathHeader.Key())
			assert.Equal(t, tt.expectedPath, pathHeader.Value())
		})
	}
}

func TestAnthropicToAWSAnthropicTranslator_RequestBody_AnthropicBetaHeader(t *testing.T) {
	tests := []struct {
		name     string
		headers  map[string]string
		expected []string
	}{
		{
			name:     "single beta header",
			headers:  map[string]string{"anthropic-beta": "context-1m-2025-08-07"},
			expected: []string{"context-1m-2025-08-07"},
		},
		{
			name:     "multiple beta header values",
			headers:  map[string]string{"anthropic-beta": "interleaved-thinking-2025-05-14,context-1m-2025-08-07"},
			expected: []string{"interleaved-thinking-2025-05-14", "context-1m-2025-08-07"},
		},
		{
			name:     "trims whitespace",
			headers:  map[string]string{"anthropic-beta": " interleaved-thinking-2025-05-14 , context-1m-2025-08-07 "},
			expected: []string{"interleaved-thinking-2025-05-14", "context-1m-2025-08-07"},
		},
		{
			name:     "all five confirmed Bedrock flags",
			headers:  map[string]string{"anthropic-beta": "context-1m-2025-08-07,interleaved-thinking-2025-05-14,fine-grained-tool-streaming-2025-05-14,token-efficient-tools-2025-02-19,tool-search-tool-2025-10-19"},
			expected: []string{"context-1m-2025-08-07", "interleaved-thinking-2025-05-14", "fine-grained-tool-streaming-2025-05-14", "token-efficient-tools-2025-02-19", "tool-search-tool-2025-10-19"},
		},
		{
			name:     "afk mode flag is forwarded",
			headers:  map[string]string{"anthropic-beta": "afk-mode-2026-01-31"},
			expected: []string{"afk-mode-2026-01-31"},
		},
		{
			name:     "dangerous tool use flag is forwarded",
			headers:  map[string]string{"anthropic-beta": "dangerous-tool-use-2026-09-03"},
			expected: []string{"dangerous-tool-use-2026-09-03"},
		},
		{
			name:     "thinking binding controls flag is forwarded",
			headers:  map[string]string{"anthropic-beta": "thinking-binding-controls-2026-08-01"},
			expected: []string{"thinking-binding-controls-2026-08-01"},
		},
		{
			name:     "thinking token count flag is forwarded",
			headers:  map[string]string{"anthropic-beta": "thinking-token-count-2026-05-13"},
			expected: []string{"thinking-token-count-2026-05-13"},
		},
		{
			name:     "newer flags combined with other supported flags",
			headers:  map[string]string{"anthropic-beta": "interleaved-thinking-2025-05-14,afk-mode-2026-01-31,dangerous-tool-use-2026-09-03,thinking-binding-controls-2026-08-01,thinking-token-count-2026-05-13"},
			expected: []string{"interleaved-thinking-2025-05-14", "afk-mode-2026-01-31", "dangerous-tool-use-2026-09-03", "thinking-binding-controls-2026-08-01", "thinking-token-count-2026-05-13"},
		},
		{
			name:     "unsupported flags are dropped",
			headers:  map[string]string{"anthropic-beta": "interleaved-thinking-2025-05-14,prompt-caching-2024-07-31,tool-search-tool-2025-10-19"},
			expected: []string{"interleaved-thinking-2025-05-14", "tool-search-tool-2025-10-19"},
		},
		{
			name:     "Anthropic API umbrella flag is rewritten to the Bedrock tool search flag",
			headers:  map[string]string{"anthropic-beta": "advanced-tool-use-2025-11-20"},
			expected: []string{"tool-search-tool-2025-10-19"},
		},
		{
			name:     "umbrella flag deduplicated with the explicitly sent Bedrock flag",
			headers:  map[string]string{"anthropic-beta": "advanced-tool-use-2025-11-20,tool-search-tool-2025-10-19"},
			expected: []string{"tool-search-tool-2025-10-19"},
		},
		{
			name:     "umbrella flag combined with other supported flags",
			headers:  map[string]string{"anthropic-beta": "interleaved-thinking-2025-05-14,advanced-tool-use-2025-11-20"},
			expected: []string{"interleaved-thinking-2025-05-14", "tool-search-tool-2025-10-19"},
		},
		{
			name:     "umbrella flag with unsupported siblings only forwards the mapped flag",
			headers:  map[string]string{"anthropic-beta": "advanced-tool-use-2025-11-20,code-execution-2025-08-25,files-api-2025-04-14"},
			expected: []string{"tool-search-tool-2025-10-19"},
		},
		{
			name:    "only unsupported flags results in no anthropic_beta",
			headers: map[string]string{"anthropic-beta": "prompt-caching-2024-07-31,memory-2025-08-18"},
		},
		{
			name:    "no beta header",
			headers: map[string]string{},
		},
		{
			name:    "empty beta header",
			headers: map[string]string{"anthropic-beta": ""},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			translator := NewAnthropicToAWSAnthropicTranslator("bedrock-2023-05-31", "")
			headerSetter, ok := translator.(RequestHeadersSetter)
			require.True(t, ok)
			headerSetter.SetRequestHeaders(tt.headers)

			originalReq := &anthropicschema.MessagesRequest{
				Model: "anthropic.claude-3-sonnet-20240229-v1:0",
				Messages: []anthropicschema.MessageParam{
					{
						Role: anthropicschema.MessageRoleUser,
						Content: anthropicschema.MessageContent{
							Array: []anthropicschema.ContentBlockParam{
								{Text: &anthropicschema.TextBlockParam{Text: "Hello"}},
							},
						},
					},
				},
			}

			rawBody, err := json.Marshal(originalReq)
			require.NoError(t, err)

			_, bodyMutation, err := translator.RequestBody(rawBody, originalReq, false)
			require.NoError(t, err)

			var modifiedReq map[string]any
			err = json.Unmarshal(bodyMutation, &modifiedReq)
			require.NoError(t, err)

			betaRaw, hasBeta := modifiedReq["anthropic_beta"]
			if len(tt.expected) == 0 {
				require.False(t, hasBeta)
				return
			}

			require.True(t, hasBeta)
			betaValues, ok := betaRaw.([]any)
			require.True(t, ok)
			require.Len(t, betaValues, len(tt.expected))
			for i, expected := range tt.expected {
				require.Equal(t, expected, betaValues[i])
			}
		})
	}
}

func TestAnthropicToAWSAnthropicTranslator_RequestBody_HeaderValueFilter(t *testing.T) {
	tests := []struct {
		name             string
		requestHeaders   map[string]string
		filterHeader     string
		filterMode       string
		filterValues     []string
		wantBody         []string
		wantBetaHeader   string
		wantHeaderChange bool
	}{
		// NOTE: a configured anthropic-beta filter replaces the deprecated
		// awsBedrockSupportedAnthropicBetas fallback, so values outside that set reach the filter.
		{
			// The fallback only filters the body, so the forwarded header is left untouched.
			name:           "no filter configured applies the built-in fallback",
			requestHeaders: map[string]string{"anthropic-beta": "interleaved-thinking-2025-05-14,prompt-caching-2024-07-31,context-1m-2025-08-07"},
			wantBody:       []string{"interleaved-thinking-2025-05-14", "context-1m-2025-08-07"},
		},
		{
			// Bedrock reads anthropic_beta from the body, so the filtered set has to land there —
			// filtering only the header would leave the rejected value in the request.
			name:             "denylist drops the configured value from body and header",
			requestHeaders:   map[string]string{"anthropic-beta": "interleaved-thinking-2025-05-14,context-1m-2025-08-07"},
			filterHeader:     "anthropic-beta",
			filterMode:       "Denylist",
			filterValues:     []string{"context-1m-2025-08-07"},
			wantBody:         []string{"interleaved-thinking-2025-05-14"},
			wantBetaHeader:   "interleaved-thinking-2025-05-14",
			wantHeaderChange: true,
		},
		{
			name:             "allowlist keeps only the sanctioned value",
			requestHeaders:   map[string]string{"anthropic-beta": "interleaved-thinking-2025-05-14,context-1m-2025-08-07"},
			filterHeader:     "anthropic-beta",
			filterMode:       "Allowlist",
			filterValues:     []string{"interleaved-thinking-2025-05-14"},
			wantBody:         []string{"interleaved-thinking-2025-05-14"},
			wantBetaHeader:   "interleaved-thinking-2025-05-14",
			wantHeaderChange: true,
		},
		{
			// The setter is called for every configured filter, so a filter on an unrelated header
			// must not reach the body's anthropic_beta field, nor disable the built-in fallback.
			name:           "filter on a different header is ignored",
			requestHeaders: map[string]string{"anthropic-beta": "interleaved-thinking-2025-05-14,context-1m-2025-08-07,prompt-caching-2024-07-31"},
			filterHeader:   "x-some-other-header",
			filterMode:     "Denylist",
			filterValues:   []string{"context-1m-2025-08-07"},
			wantBody:       []string{"interleaved-thinking-2025-05-14", "context-1m-2025-08-07"},
		},
		{
			name:             "filter header name matching is case-insensitive",
			requestHeaders:   map[string]string{"anthropic-beta": "interleaved-thinking-2025-05-14,context-1m-2025-08-07"},
			filterHeader:     "Anthropic-Beta",
			filterMode:       "Denylist",
			filterValues:     []string{"context-1m-2025-08-07"},
			wantBody:         []string{"interleaved-thinking-2025-05-14"},
			wantBetaHeader:   "interleaved-thinking-2025-05-14",
			wantHeaderChange: true,
		},
		{
			// With a filter configured the built-in fallback is not applied, so a flag Bedrock
			// rejects has to be dropped by the operator's denylist.
			name:             "denylist drops a flag outside the built-in fallback",
			requestHeaders:   map[string]string{"anthropic-beta": "interleaved-thinking-2025-05-14,prompt-caching-2024-07-31"},
			filterHeader:     "anthropic-beta",
			filterMode:       "Denylist",
			filterValues:     []string{"prompt-caching-2024-07-31"},
			wantBody:         []string{"interleaved-thinking-2025-05-14"},
			wantBetaHeader:   "interleaved-thinking-2025-05-14",
			wantHeaderChange: true,
		},
		{
			// A configured filter fully replaces the built-in fallback: values the fallback would
			// have stripped are forwarded unless the filter lists them.
			name:           "configured filter replaces the built-in fallback",
			requestHeaders: map[string]string{"anthropic-beta": "interleaved-thinking-2025-05-14,prompt-caching-2024-07-31,files-api-2025-04-14"},
			filterHeader:   "anthropic-beta",
			filterMode:     "Denylist",
			filterValues:   []string{"memory-2025-08-18"},
			wantBody:       []string{"interleaved-thinking-2025-05-14", "prompt-caching-2024-07-31", "files-api-2025-04-14"},
		},
		{
			// An allowlist is the config-driven equivalent of the built-in fallback.
			name:             "allowlist can name flags outside the built-in fallback",
			requestHeaders:   map[string]string{"anthropic-beta": "advanced-tool-use-2025-11-20,code-execution-2025-08-25,files-api-2025-04-14"},
			filterHeader:     "anthropic-beta",
			filterMode:       "Allowlist",
			filterValues:     []string{"tool-search-tool-2025-10-19", "files-api-2025-04-14"},
			wantBody:         []string{"tool-search-tool-2025-10-19", "files-api-2025-04-14"},
			wantBetaHeader:   "tool-search-tool-2025-10-19,files-api-2025-04-14",
			wantHeaderChange: true,
		},
		{
			// advanced-tool-use-2025-11-20 is aliased to tool-search-tool-2025-10-19 before the
			// filter runs, so an operator filter has to name the Bedrock-side value.
			name:             "filter matches the post-alias Bedrock value",
			requestHeaders:   map[string]string{"anthropic-beta": "advanced-tool-use-2025-11-20,context-1m-2025-08-07"},
			filterHeader:     "anthropic-beta",
			filterMode:       "Denylist",
			filterValues:     []string{"tool-search-tool-2025-10-19"},
			wantBody:         []string{"context-1m-2025-08-07"},
			wantBetaHeader:   "context-1m-2025-08-07",
			wantHeaderChange: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			translator := NewAnthropicToAWSAnthropicTranslator("bedrock-2023-05-31", "")
			translator.(RequestHeadersSetter).SetRequestHeaders(tt.requestHeaders)
			if tt.filterHeader != "" {
				translator.(HeaderValueFilterSetter).SetHeaderValueFilter(tt.filterHeader, tt.filterMode, tt.filterValues)
			}

			originalReq := &anthropicschema.MessagesRequest{
				Model: "anthropic.claude-3-sonnet-20240229-v1:0",
				Messages: []anthropicschema.MessageParam{
					{
						Role: anthropicschema.MessageRoleUser,
						Content: anthropicschema.MessageContent{
							Array: []anthropicschema.ContentBlockParam{
								{Text: &anthropicschema.TextBlockParam{Text: "Hello"}},
							},
						},
					},
				},
			}
			rawBody, err := json.Marshal(originalReq)
			require.NoError(t, err)

			headerMutation, bodyMutation, err := translator.RequestBody(rawBody, originalReq, false)
			require.NoError(t, err)

			var modifiedReq map[string]any
			require.NoError(t, json.Unmarshal(bodyMutation, &modifiedReq))
			betaValues, ok := modifiedReq["anthropic_beta"].([]any)
			require.True(t, ok)
			require.Len(t, betaValues, len(tt.wantBody))
			for i, expected := range tt.wantBody {
				require.Equal(t, expected, betaValues[i])
			}

			var betaHeader *internalapi.Header
			for i := range headerMutation {
				if headerMutation[i].Key() == anthropicBetaHeaderName {
					betaHeader = &headerMutation[i]
				}
			}
			if tt.wantHeaderChange {
				require.NotNil(t, betaHeader, "expected anthropic-beta header to be overwritten")
				assert.Equal(t, tt.wantBetaHeader, betaHeader.Value())
			} else {
				require.Nil(t, betaHeader, "anthropic-beta header should not be overwritten")
			}
		})
	}
}

// Bedrock sends ping events while a large tool call is still being generated.
// They must reach the client, otherwise the stream is silent for minutes.
func TestAnthropicToAWSAnthropicTranslator_ResponseBody_Ping(t *testing.T) {
	const sse = `event: message_start
data: {"type":"message_start","message":{"model":"claude-opus-5-5","id":"msg_bdrk_01","type":"message","role":"assistant","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_bdrk_01","name":"write_file","input":{}}}

event: ping
data: {"type":"ping"}

event: ping
data: {"type":"ping"}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\"/tmp/a\"}"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":15}}

event: message_stop
data: {"type":"message_stop"}

`
	stream, err := wrapAnthropicSSEInEventStream(sse)
	require.NoError(t, err)

	translator := NewAnthropicToAWSAnthropicTranslator("bedrock-2023-05-31", "")
	translator.(*anthropicToAWSAnthropicTranslator).stream = true

	var got []byte
	var tokenUsage metrics.TokenUsage
	for i := range stream {
		var body []byte
		_, body, tokenUsage, _, err = translator.ResponseBody(nil, bytes.NewReader(stream[i:i+1]), i == len(stream)-1, nil)
		require.NoError(t, err)
		got = append(got, body...)
	}

	require.Equal(t, sse, string(got))
	inputTokens, ok := tokenUsage.InputTokens()
	require.True(t, ok)
	require.Equal(t, uint32(10), inputTokens)
	outputTokens, ok := tokenUsage.OutputTokens()
	require.True(t, ok)
	require.Equal(t, uint32(15), outputTokens)
}

// The frame is a ping captured from a live Bedrock InvokeModelWithResponseStream response.
func TestAnthropicToAWSAnthropicTranslator_ResponseBody_PingRealFrame(t *testing.T) {
	frame, err := base64.StdEncoding.DecodeString("AAAAjwAAAEu3mmAyCzpldmVudC10eXBlBwAFY2h1bmsNOmNvbnRlbnQtdHlwZQcAEGFwcGxpY2F0aW9uL2pzb24NOm1lc3NhZ2UtdHlwZQcABWV2ZW50eyJieXRlcyI6ImV5SjBlWEJsSWpvaWNHbHVaeUo5IiwicCI6ImFiY2RlZmdoaWprbG0ifSWey0A=")
	require.NoError(t, err)

	translator := NewAnthropicToAWSAnthropicTranslator("bedrock-2023-05-31", "")
	translator.(*anthropicToAWSAnthropicTranslator).stream = true
	_, body, _, _, err := translator.ResponseBody(nil, bytes.NewReader(frame), false, nil)
	require.NoError(t, err)
	require.Equal(t, "event: ping\ndata: {\"type\":\"ping\"}\n\n", string(body))
}

func TestAnthropicToAWSAnthropicTranslator_ResponseBody_StreamException(t *testing.T) {
	for _, tc := range []struct {
		exceptionType string
		payload       string
		expErrorType  string
		expMessage    string
	}{
		{exceptionType: "throttlingException", payload: `{"message":"Too many tokens, please wait before trying again."}`, expErrorType: "rate_limit_error", expMessage: "Too many tokens, please wait before trying again."},
		{exceptionType: "serviceUnavailableException", payload: `{"message":"Service unavailable"}`, expErrorType: "service_unavailable_error", expMessage: "Service unavailable"},
		{exceptionType: "validationException", payload: `{"message":"Input is too long"}`, expErrorType: "invalid_request_error", expMessage: "Input is too long"},
		{exceptionType: "modelStreamErrorException", payload: `{"message":"Model \"stopped\" mid-stream"}`, expErrorType: "internal_server_error", expMessage: `Model \"stopped\" mid-stream`},
		{exceptionType: "internalServerException", payload: `{}`, expErrorType: "internal_server_error", expMessage: "internalServerException"},
	} {
		t.Run(tc.exceptionType, func(t *testing.T) {
			buf := bytes.NewBuffer(nil)
			encoder := eventstream.NewEncoder()
			require.NoError(t, encoder.Encode(buf, eventstream.Message{
				Headers: eventstream.Headers{
					{Name: ":event-type", Value: eventstream.StringValue("chunk")},
					{Name: ":message-type", Value: eventstream.StringValue("event")},
				},
				Payload: []byte(`{"bytes":"` + base64.StdEncoding.EncodeToString([]byte(`{"type":"ping"}`)) + `"}`),
			}))
			require.NoError(t, encoder.Encode(buf, eventstream.Message{
				Headers: eventstream.Headers{
					{Name: ":message-type", Value: eventstream.StringValue("exception")},
					{Name: ":exception-type", Value: eventstream.StringValue(tc.exceptionType)},
					{Name: ":content-type", Value: eventstream.StringValue("application/json")},
				},
				Payload: []byte(tc.payload),
			}))

			translator := NewAnthropicToAWSAnthropicTranslator("bedrock-2023-05-31", "")
			translator.(*anthropicToAWSAnthropicTranslator).stream = true
			_, body, _, _, err := translator.ResponseBody(nil, buf, true, nil)
			require.NoError(t, err)
			require.Equal(t, "event: ping\ndata: {\"type\":\"ping\"}\n\n"+
				"event: error\ndata: {\"error\":{\"message\":\""+tc.expMessage+"\",\"type\":\""+tc.expErrorType+"\"},\"request_id\":\"\",\"type\":\"error\"}\n\n",
				string(body))
		})
	}
}

func TestAnthropicToAWSAnthropicTranslator_ResponseBody_StreamError(t *testing.T) {
	for _, tc := range []struct {
		name         string
		errorCode    string
		errorMessage string
		expMessage   string
	}{
		{name: "with message", errorCode: "InternalFailure", errorMessage: "The request processing has failed.", expMessage: "The request processing has failed."},
		{name: "without message", errorCode: "InternalFailure", expMessage: "InternalFailure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers := eventstream.Headers{
				{Name: ":message-type", Value: eventstream.StringValue("error")},
				{Name: ":error-code", Value: eventstream.StringValue(tc.errorCode)},
			}
			if tc.errorMessage != "" {
				headers = append(headers, eventstream.Header{Name: ":error-message", Value: eventstream.StringValue(tc.errorMessage)})
			}
			buf := bytes.NewBuffer(nil)
			require.NoError(t, eventstream.NewEncoder().Encode(buf, eventstream.Message{Headers: headers}))

			translator := NewAnthropicToAWSAnthropicTranslator("bedrock-2023-05-31", "")
			translator.(*anthropicToAWSAnthropicTranslator).stream = true
			_, body, _, _, err := translator.ResponseBody(nil, buf, true, nil)
			require.NoError(t, err)
			require.Equal(t, "event: error\ndata: {\"error\":{\"message\":\""+tc.expMessage+"\",\"type\":\"internal_server_error\"},\"request_id\":\"\",\"type\":\"error\"}\n\n",
				string(body))
		})
	}
}

func TestAnthropicToAWSAnthropicTranslator_ResponseBody(t *testing.T) {
	t.Run("non-streaming response", func(t *testing.T) {
		// This is mostly for the coverage as it's the same as AnthropicToAnthropicTranslator.ResponseBody.
		translator := NewAnthropicToAWSAnthropicTranslator("bedrock-2023-05-31", "")
		_, _, _, _, err := translator.ResponseBody(nil, strings.NewReader(``), false, nil)
		require.ErrorIs(t, err, io.EOF)
	})

	// Base64 encoded AWS Bedrock Anthropic event stream chunks extracted from a real streaming response.
	awsBase64Chunks := []string{
		"AAACiAAAAEtIch0pCzpldmVudC10eXBlBwAFY2h1bmsNOmNvbnRlbnQtdHlwZQcAEGFwcGxpY2F0aW9uL2pzb24NOm1lc3NhZ2UtdHlwZQcABWV2ZW50eyJieXRlcyI6ImV5SjBlWEJsSWpvaWJXVnpjMkZuWlY5emRHRnlkQ0lzSW0xbGMzTmhaMlVpT25zaWJXOWtaV3dpT2lKamJHRjFaR1V0YzI5dWJtVjBMVFF0TlMweU1ESTFNRGt5T1NJc0ltbGtJam9pYlhOblgySmtjbXRmTURFeVIwSlFlbkJqYjAxRFRGQXhZakp3WTBwelUwaHJJaXdpZEhsd1pTSTZJbTFsYzNOaFoyVWlMQ0p5YjJ4bElqb2lZWE56YVhOMFlXNTBJaXdpWTI5dWRHVnVkQ0k2VzEwc0luTjBiM0JmY21WaGMyOXVJanB1ZFd4c0xDSnpkRzl3WDNObGNYVmxibU5sSWpwdWRXeHNMQ0oxYzJGblpTSTZleUpwYm5CMWRGOTBiMnRsYm5NaU9qRXdMQ0pqWVdOb1pWOWpjbVZoZEdsdmJsOXBibkIxZEY5MGIydGxibk1pT2pBc0ltTmhZMmhsWDNKbFlXUmZhVzV3ZFhSZmRHOXJaVzV6SWpvd0xDSmpZV05vWlY5amNtVmhkR2x2YmlJNmV5SmxjR2hsYldWeVlXeGZOVzFmYVc1d2RYUmZkRzlyWlc1eklqb3dMQ0psY0dobGJXVnlZV3hmTVdoZmFXNXdkWFJmZEc5clpXNXpJam93ZlN3aWIzVjBjSFYwWDNSdmEyVnVjeUk2TVgxOWZRPT0iLCJwIjoiYWJjZGVmZ2hpamtsbW5vcHFyIn1MDhroAAAA9wAAAEt+OMs8CzpldmVudC10eXBlBwAFY2h1bmsNOmNvbnRlbnQtdHlwZQcAEGFwcGxpY2F0aW9uL2pzb24NOm1lc3NhZ2UtdHlwZQcABWV2ZW50eyJieXRlcyI6ImV5SjBlWEJsSWpvaVkyOXVkR1Z1ZEY5aWJHOWphMTl6ZEdGeWRDSXNJbWx1WkdWNElqb3dMQ0pqYjI1MFpXNTBYMkpzYjJOcklqcDdJblI1Y0dVaU9pSjBaWGgwSWl3aWRHVjRkQ0k2SWlKOWZRPT0iLCJwIjoiYWJjZGVmZ2hpamtsbW5vcHFyc3R1dnd4eSJ9dAbelAAAAP4AAABLcyipTQs6ZXZlbnQtdHlwZQcABWNodW5rDTpjb250ZW50LXR5cGUHABBhcHBsaWNhdGlvbi9qc29uDTptZXNzYWdlLXR5cGUHAAVldmVudHsiYnl0ZXMiOiJleUowZVhCbElqb2lZMjl1ZEdWdWRGOWliRzlqYTE5a1pXeDBZU0lzSW1sdVpHVjRJam93TENKa1pXeDBZU0k2ZXlKMGVYQmxJam9pZEdWNGRGOWtaV3gwWVNJc0luUmxlSFFpT2lKSWFTSjlmUT09IiwicCI6ImFiY2RlZmdoaWprbG1ub3BxcnN0dXZ3eHl6QUJDREVGIn2TCmMkAAAA9gAAAEtDWOKMCzpldmVudC10eXBlBwAFY2h1bmsNOmNvbnRlbnQtdHlwZQcAEGFwcGxpY2F0aW9uL2pzb24NOm1lc3NhZ2UtdHlwZQcABWV2ZW50eyJieXRlcyI6ImV5SjBlWEJsSWpvaVkyOXVkR1Z1ZEY5aWJHOWphMTlrWld4MFlTSXNJbWx1WkdWNElqb3dMQ0prWld4MFlTSTZleUowZVhCbElqb2lkR1Y0ZEY5a1pXeDBZU0lzSW5SbGVIUWlPaUloSW4xOSIsInAiOiJhYmNkZWZnaGlqa2xtbm9wcXJzdHV2d3h5ekFCIn3Koa0d",
		"AAAA/wAAAEtOSID9CzpldmVudC10eXBlBwAFY2h1bmsNOmNvbnRlbnQtdHlwZQcAEGFwcGxpY2F0aW9uL2pzb24NOm1lc3NhZ2UtdHlwZQcABWV2ZW50eyJieXRlcyI6ImV5SjBlWEJsSWpvaVkyOXVkR1Z1ZEY5aWJHOWphMTlrWld4MFlTSXNJbWx1WkdWNElqb3dMQ0prWld4MFlTSTZleUowZVhCbElqb2lkR1Y0ZEY5a1pXeDBZU0lzSW5SbGVIUWlPaUlnSW4xOSIsInAiOiJhYmNkZWZnaGlqa2xtbm9wcXJzdHV2d3h5ekFCQ0RFRkdISUpLIn1jPsG/",
		"AAABBwAAAEv9UEjECzpldmVudC10eXBlBwAFY2h1bmsNOmNvbnRlbnQtdHlwZQcAEGFwcGxpY2F0aW9uL2pzb24NOm1lc3NhZ2UtdHlwZQcABWV2ZW50eyJieXRlcyI6ImV5SjBlWEJsSWpvaVkyOXVkR1Z1ZEY5aWJHOWphMTlrWld4MFlTSXNJbWx1WkdWNElqb3dMQ0prWld4MFlTSTZleUowZVhCbElqb2lkR1Y0ZEY5a1pXeDBZU0lzSW5SbGVIUWlPaUx3bjVHTElFaHZkeUo5ZlE9PSIsInAiOiJhYmNkZWZnaGlqa2xtbm9wcXJzdHV2d3h5ekFCQ0RFRkcifVMy/k4=",
		"AAABLwAAAEsM4SwBCzpldmVudC10eXBlBwAFY2h1bmsNOmNvbnRlbnQtdHlwZQcAEGFwcGxpY2F0aW9uL2pzb24NOm1lc3NhZ2UtdHlwZQcABWV2ZW50eyJieXRlcyI6ImV5SjBlWEJsSWpvaVkyOXVkR1Z1ZEY5aWJHOWphMTlrWld4MFlTSXNJbWx1WkdWNElqb3dMQ0prWld4MFlTSTZleUowZVhCbElqb2lkR1Y0ZEY5a1pXeDBZU0lzSW5SbGVIUWlPaUlnWVhKbElIbHZkU0JrYjJsdVp5QjBiMlJoZVQ4aWZYMD0iLCJwIjoiYWJjZGVmZ2hpamtsbW5vcHFyc3R1dnd4eXpBQkNERUZHSElKS0xNTk9QUVJTVFVWV1hZWjAxMjM0In0vsjpT",
		"AAAAvAAAAEtRG6JkCzpldmVudC10eXBlBwAFY2h1bmsNOmNvbnRlbnQtdHlwZQcAEGFwcGxpY2F0aW9uL2pzb24NOm1lc3NhZ2UtdHlwZQcABWV2ZW50eyJieXRlcyI6ImV5SjBlWEJsSWpvaVkyOXVkR1Z1ZEY5aWJHOWphMTl6ZEc5d0lpd2lhVzVrWlhnaU9qQjkiLCJwIjoiYWJjZGVmZ2hpamtsbW5vcHFyc3R1dnd4eXoifQSu+6I=",
		"AAABFwAAAEudsN9GCzpldmVudC10eXBlBwAFY2h1bmsNOmNvbnRlbnQtdHlwZQcAEGFwcGxpY2F0aW9uL2pzb24NOm1lc3NhZ2UtdHlwZQcABWV2ZW50eyJieXRlcyI6ImV5SjBlWEJsSWpvaWJXVnpjMkZuWlY5a1pXeDBZU0lzSW1SbGJIUmhJanA3SW5OMGIzQmZjbVZoYzI5dUlqb2laVzVrWDNSMWNtNGlMQ0p6ZEc5d1gzTmxjWFZsYm1ObElqcHVkV3hzZlN3aWRYTmhaMlVpT25zaWIzVjBjSFYwWDNSdmEyVnVjeUk2TVRWOWZRPT0iLCJwIjoiYWJjZGVmZ2hpamtsbW5vcHFyc3R1In1ijQxK",
		"AAABPAAAAEsrocFTCzpldmVudC10eXBlBwAFY2h1bmsNOmNvbnRlbnQtdHlwZQcAEGFwcGxpY2F0aW9uL2pzb24NOm1lc3NhZ2UtdHlwZQcABWV2ZW50eyJieXRlcyI6ImV5SjBlWEJsSWpvaWJXVnpjMkZuWlY5emRHOXdJaXdpWVcxaGVtOXVMV0psWkhKdlkyc3RhVzUyYjJOaGRHbHZiazFsZEhKcFkzTWlPbnNpYVc1d2RYUlViMnRsYmtOdmRXNTBJam94TUN3aWIzVjBjSFYwVkc5clpXNURiM1Z1ZENJNk1UVXNJbWx1ZG05allYUnBiMjVNWVhSbGJtTjVJam94TnprNExDSm1hWEp6ZEVKNWRHVk1ZWFJsYm1ONUlqb3hOVEEzZlgwPSIsInAiOiJhYiJ9OOM6wQ==",
	}

	var chunkBytes []byte
	for _, b64Chunk := range awsBase64Chunks {
		chunk, err := base64.StdEncoding.DecodeString(b64Chunk)
		require.NoError(t, err)
		chunkBytes = append(chunkBytes, chunk...)
	}

	translator := NewAnthropicToAWSAnthropicTranslator("bedrock-2023-05-31", "")
	translator.(*anthropicToAWSAnthropicTranslator).stream = true
	var results []byte
	var tokenUsage metrics.TokenUsage
	for i := range chunkBytes {
		var hm []internalapi.Header
		var newBody []byte
		var err error
		hm, newBody, tokenUsage, _, err = translator.ResponseBody(nil, bytes.NewBuffer([]byte{chunkBytes[i]}), i == len(chunkBytes)-1, nil)
		require.NoError(t, err)
		require.Nil(t, hm)
		if len(newBody) > 0 {
			results = append(results, newBody...)
		}
	}
	inputToken, ok := tokenUsage.InputTokens()
	require.True(t, ok)
	outputToken, ok := tokenUsage.OutputTokens()
	require.True(t, ok)
	assert.Equal(t, uint32(10), inputToken)
	assert.Equal(t, uint32(15), outputToken)
	require.Equal(t, `event: message_start
data: {"type":"message_start","message":{"model":"claude-sonnet-4-5-20250929","id":"msg_bdrk_012GBPzpcoMCLP1b2pcJsSHk","type":"message","role":"assistant","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":0},"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hi"}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"!"}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" "}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"👋 How"}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" are you doing today?"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":15}}

event: message_stop
data: {"type":"message_stop","amazon-bedrock-invocationMetrics":{"inputTokenCount":10,"outputTokenCount":15,"invocationLatency":1798,"firstByteLatency":1507}}

`, string(results))
}

// The validation and missing messages bodies are what Bedrock returned for those requests on 2026-11-06.
func TestAnthropicToAWSAnthropicTranslator_ResponseError(t *testing.T) {
	for _, tc := range []struct {
		name, status, contentType, body string
		wantType, wantMessage           string
	}{
		{
			name: "validation", status: "400", contentType: "application/json",
			body:     `{"message":"temperature: range: 0..1"}`,
			wantType: "invalid_request_error", wantMessage: "temperature: range: 0..1",
		},
		{
			name: "missing messages", status: "400", contentType: "application/json",
			body:     `{"message":"'messages' must not be empty"}`,
			wantType: "invalid_request_error", wantMessage: "'messages' must not be empty",
		},
		{
			name: "throttled", status: "429", contentType: "application/json",
			body:     `{"message":"Too many requests, please wait before trying again."}`,
			wantType: "rate_limit_error", wantMessage: "Too many requests, please wait before trying again.",
		},
		{
			name: "too large", status: "413", contentType: "application/json",
			body:     `{"message":"Input is too long for requested model."}`,
			wantType: "request_too_large", wantMessage: "Input is too long for requested model.",
		},
		{
			name: "overloaded", status: "529", contentType: "application/json",
			body:     `{"message":"Service is overloaded."}`,
			wantType: "overloaded_error", wantMessage: "Service is overloaded.",
		},
		{
			name: "malformed JSON", status: "400", contentType: "application/json",
			body:     `{"message":`,
			wantType: "invalid_request_error", wantMessage: `{"message":`,
		},
		{
			name: "empty JSON", status: "502", contentType: "application/json",
			body:     `{}`,
			wantType: "internal_server_error", wantMessage: `{}`,
		},
		{
			name: "non-JSON", status: "503", contentType: "text/plain",
			body:     "Service Unavailable",
			wantType: "service_unavailable_error", wantMessage: "Service Unavailable",
		},
		{
			name: "non-JSON too large", status: "413", contentType: "text/plain",
			body:     "Request Entity Too Large",
			wantType: "request_too_large", wantMessage: "Request Entity Too Large",
		},
		{
			name: "non-JSON overloaded", status: "529", contentType: "text/plain",
			body:     "Overloaded",
			wantType: "overloaded_error", wantMessage: "Overloaded",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			translator := NewAnthropicToAWSAnthropicTranslator("bedrock-2023-05-31", "")
			headers, body, err := translator.ResponseError(
				map[string]string{statusHeaderName: tc.status, contentTypeHeaderName: tc.contentType},
				strings.NewReader(tc.body),
			)
			require.NoError(t, err)

			var errResp anthropicschema.ErrorResponse
			require.NoError(t, json.Unmarshal(body, &errResp))
			assert.Equal(t, "error", errResp.Type)
			assert.Equal(t, tc.wantType, errResp.Error.Type)
			assert.Equal(t, tc.wantMessage, errResp.Error.Message)
			assert.Contains(t, headers, internalapi.Header{contentTypeHeaderName, "application/json"})
			assert.Contains(t, headers, internalapi.Header{contentLengthHeaderName, strconv.Itoa(len(body))})
		})
	}

	for name, body := range map[string]string{
		"anthropic error envelope passes through":                `{"type":"error","error":{"type":"invalid_request_error","message":"Invalid request format"}}`,
		"anthropic error envelope without a type passes through": `{"type":"error","error":{"message":"Invalid request format"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			translator := NewAnthropicToAWSAnthropicTranslator("bedrock-2023-05-31", "")
			headers, mutated, err := translator.ResponseError(
				map[string]string{statusHeaderName: "400", contentTypeHeaderName: "application/json"},
				strings.NewReader(body),
			)
			require.NoError(t, err)
			assert.Nil(t, headers)
			assert.Nil(t, mutated)
		})
	}

	t.Run("read error", func(t *testing.T) {
		translator := NewAnthropicToAWSAnthropicTranslator("bedrock-2023-05-31", "")
		_, _, err := translator.ResponseError(
			map[string]string{statusHeaderName: "400", contentTypeHeaderName: "application/json"},
			alwaysErrReader{},
		)
		require.ErrorContains(t, err, "failed to read error body")
	})
}
