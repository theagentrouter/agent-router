// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	anthropicschema "github.com/envoyproxy/ai-gateway/internal/apischema/anthropic"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/metrics"
	"github.com/envoyproxy/ai-gateway/internal/redaction"
)

func TestAnthropicToAnthropic_RequestBody(t *testing.T) {
	for _, tc := range []struct {
		name              string
		original          []byte
		body              anthropicschema.MessagesRequest
		forceBodyMutation bool
		modelNameOverride string
		prefix            string
		originalPath      string

		expRequestModel internalapi.RequestModel
		expNewBody      []byte
		expPath         string
	}{
		{
			name:              "no mutation",
			original:          []byte(`{"model":"claude-2","messages":[{"role":"user","content":"Hello!"}]}`),
			body:              anthropicschema.MessagesRequest{Stream: false, Model: "claude-2"},
			forceBodyMutation: false,
			modelNameOverride: "",
			prefix:            "v1",
			expRequestModel:   "claude-2",
			expNewBody:        nil,
			expPath:           "/v1/messages",
		},
		{
			name:              "model override",
			original:          []byte(`{"model":"claude-2","messages":[{"role":"user","content":"Hello!"}], Stream: true}`),
			body:              anthropicschema.MessagesRequest{Stream: true, Model: "claude-2"},
			forceBodyMutation: false,
			modelNameOverride: "claude-100.1",
			prefix:            "v1",
			expRequestModel:   "claude-100.1",
			expNewBody:        []byte(`{"model":"claude-100.1","messages":[{"role":"user","content":"Hello!"}], Stream: true}`),
			expPath:           "/v1/messages",
		},
		{
			name:              "force mutation",
			original:          []byte(`{"model":"claude-2","messages":[{"role":"user","content":"Hello!"}]}`),
			body:              anthropicschema.MessagesRequest{Stream: false, Model: "claude-2"},
			forceBodyMutation: true,
			modelNameOverride: "",
			prefix:            "v1",
			expRequestModel:   "claude-2",
			expNewBody:        []byte(`{"model":"claude-2","messages":[{"role":"user","content":"Hello!"}]}`),
			expPath:           "/v1/messages",
		},
		{
			name:              "empty prefix yields /messages",
			original:          []byte(`{"model":"claude-2","messages":[{"role":"user","content":"Hello!"}]}`),
			body:              anthropicschema.MessagesRequest{Stream: false, Model: "claude-2"},
			forceBodyMutation: false,
			modelNameOverride: "",
			prefix:            "",
			expRequestModel:   "claude-2",
			expNewBody:        nil,
			expPath:           "/messages",
		},
		{
			name:              "custom prefix",
			original:          []byte(`{"model":"claude-2","messages":[{"role":"user","content":"Hello!"}]}`),
			body:              anthropicschema.MessagesRequest{Stream: false, Model: "claude-2"},
			forceBodyMutation: false,
			modelNameOverride: "",
			prefix:            "gateway/v1",
			expRequestModel:   "claude-2",
			expNewBody:        nil,
			expPath:           "/gateway/v1/messages",
		},
		{
			name:              "custom prefix with leading slash",
			original:          []byte(`{"model":"claude-2","messages":[{"role":"user","content":"Hello!"}]}`),
			body:              anthropicschema.MessagesRequest{Stream: false, Model: "claude-2"},
			forceBodyMutation: false,
			modelNameOverride: "",
			prefix:            "/custom",
			expRequestModel:   "claude-2",
			expNewBody:        nil,
			expPath:           "/custom/messages",
		},
		{
			name:            "query string preserved",
			original:        []byte(`{"model":"claude-2","messages":[{"role":"user","content":"Hello!"}]}`),
			body:            anthropicschema.MessagesRequest{Stream: false, Model: "claude-2"},
			prefix:          "v1",
			originalPath:    "/anthropic/v1/messages?beta=true",
			expRequestModel: "claude-2",
			expNewBody:      nil,
			expPath:         "/v1/messages?beta=true",
		},
		{
			name:              "query string preserved with model override",
			original:          []byte(`{"model":"claude-2","messages":[{"role":"user","content":"Hello!"}]}`),
			body:              anthropicschema.MessagesRequest{Stream: false, Model: "claude-2"},
			modelNameOverride: "claude-100.1",
			prefix:            "v1",
			originalPath:      "/anthropic/v1/messages?beta=true&foo=bar",
			expRequestModel:   "claude-100.1",
			expNewBody:        []byte(`{"model":"claude-100.1","messages":[{"role":"user","content":"Hello!"}]}`),
			expPath:           "/v1/messages?beta=true&foo=bar",
		},
		{
			name:            "original path without query",
			original:        []byte(`{"model":"claude-2","messages":[{"role":"user","content":"Hello!"}]}`),
			body:            anthropicschema.MessagesRequest{Stream: false, Model: "claude-2"},
			prefix:          "v1",
			originalPath:    "/anthropic/v1/messages",
			expRequestModel: "claude-2",
			expNewBody:      nil,
			expPath:         "/v1/messages",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			translator := NewAnthropicToAnthropicTranslator(tc.prefix, tc.modelNameOverride)
			require.NotNil(t, translator)
			if tc.originalPath != "" {
				translator.(RequestHeadersSetter).SetRequestHeaders(map[string]string{
					internalapi.OriginalPathHeader: tc.originalPath,
				})
			}

			headerMutation, bodyMutation, err := translator.RequestBody(tc.original, &tc.body, tc.forceBodyMutation)
			require.NoError(t, err)
			expHeaders := []internalapi.Header{
				{pathHeaderName, tc.expPath},
			}
			if bodyMutation != nil {
				expHeaders = append(expHeaders, internalapi.Header{contentLengthHeaderName, strconv.Itoa(len(bodyMutation))})
			}
			require.Equal(t, expHeaders, headerMutation)
			require.Equal(t, tc.expNewBody, bodyMutation)

			require.Equal(t, tc.expRequestModel, translator.(*anthropicToAnthropicTranslator).requestModel)
			require.Equal(t, tc.body.Stream, translator.(*anthropicToAnthropicTranslator).stream)
		})
	}
}

func TestAnthropicToAnthropic_ResponseHeaders(t *testing.T) {
	translator := NewAnthropicToAnthropicTranslator("", "")
	require.NotNil(t, translator)

	headerMutation, err := translator.ResponseHeaders(nil)
	require.NoError(t, err)
	require.Nil(t, headerMutation)
}

func TestAnthropicToAnthropic_ResponseBody_non_streaming(t *testing.T) {
	translator := NewAnthropicToAnthropicTranslator("", "")
	require.NotNil(t, translator)
	const responseBody = `{"model":"claude-sonnet-4-5-20250929","id":"msg_01J5gW6Sffiem6avXSAooZZw","type":"message","role":"assistant","content":[{"type":"text","text":"Hi! 👋 How can I help you today?"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":9,"cache_creation_input_tokens":7,"cache_read_input_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":5,"ephemeral_1h_input_tokens":2},"output_tokens":16,"service_tier":"standard"}}`

	headerMutation, bodyMutation, tokenUsage, responseModel, err := translator.ResponseBody(nil, strings.NewReader(responseBody), true, nil)
	require.NoError(t, err)
	require.Nil(t, headerMutation)
	require.Nil(t, bodyMutation)
	expected := tokenUsageFrom(16, 0, 7, 16, 32, -1)
	expected.SetCacheCreation5mInputTokens(5)
	expected.SetCacheCreation1hInputTokens(2)
	require.Equal(t, expected, tokenUsage)
	require.Equal(t, "claude-sonnet-4-5-20250929", responseModel)
}

func TestAnthropicToAnthropic_ResponseBody_non_streamingCacheCreationTTL(t *testing.T) {
	t.Run("complete split is preserved when it differs from aggregate", func(t *testing.T) {
		translator := NewAnthropicToAnthropicTranslator("", "")
		const responseBody = `{"model":"claude-sonnet-4-5-20250929","id":"msg_01","type":"message","role":"assistant","content":[],"stop_reason":"end_turn","usage":{"input_tokens":9,"cache_creation_input_tokens":8,"cache_read_input_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":5,"ephemeral_1h_input_tokens":2},"output_tokens":1}}`

		_, _, tokenUsage, _, err := translator.ResponseBody(nil, strings.NewReader(responseBody), true, nil)
		require.NoError(t, err)
		requireTokenUsageValue(t, 8, tokenUsage.CacheCreationInputTokens)
		requireTokenUsageValue(t, 5, tokenUsage.CacheCreation5mInputTokens)
		requireTokenUsageValue(t, 2, tokenUsage.CacheCreation1hInputTokens)
	})

	t.Run("partial split remains unknown", func(t *testing.T) {
		translator := NewAnthropicToAnthropicTranslator("", "")
		const responseBody = `{"model":"claude-sonnet-4-5-20250929","id":"msg_01","type":"message","role":"assistant","content":[],"stop_reason":"end_turn","usage":{"input_tokens":9,"cache_creation_input_tokens":8,"cache_read_input_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":5},"output_tokens":1}}`

		_, _, tokenUsage, _, err := translator.ResponseBody(nil, strings.NewReader(responseBody), true, nil)
		require.NoError(t, err)
		requireTokenUsageValue(t, 8, tokenUsage.CacheCreationInputTokens)
		requireTokenUsageUnset(t, tokenUsage.CacheCreation5mInputTokens)
		requireTokenUsageUnset(t, tokenUsage.CacheCreation1hInputTokens)
	})
}

func TestAnthropicToAnthropic_ResponseBody_streaming(t *testing.T) {
	translator := NewAnthropicToAnthropicTranslator("", "")
	require.NotNil(t, translator)
	translator.(*anthropicToAnthropicTranslator).stream = true

	// We split the response into two parts to simulate streaming where each part can end in the
	// middle of an event.
	const responseHead = `event: message_start
data: {"type":"message_start","message":{"model":"claude-sonnet-4-5-20250929","id":"msg_01BfvfMsg2gBzwsk6PZRLtDg","type":"message","role":"assistant","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":9,"cache_creation_input_tokens":7,"cache_read_input_tokens":1,"cache_creation":{"ephemeral_5m_input_tokens":5,"ephemeral_1h_input_tokens":2},"output_tokens":0,"service_tier":"standard"}}    }

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}      }

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hi"}           }

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"! 👋 How"}      }

`

	const responseTail = `
event: ping
data: {"type": "ping"}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" can I help you today?"}   }

event: content_block_stop
data: {"type":"content_block_stop","index":0             }

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":16}               }

event: message_stop
data: {"type":"message_stop"       }`

	headerMutation, bodyMutation, tokenUsage, responseModel, err := translator.ResponseBody(nil, strings.NewReader(responseHead), false, nil)
	require.NoError(t, err)
	require.Nil(t, headerMutation)
	require.Nil(t, bodyMutation)
	expected := tokenUsageFrom(17, 1, 7, 0, 17, -1)
	expected.SetCacheCreation5mInputTokens(5)
	expected.SetCacheCreation1hInputTokens(2)
	require.Equal(t, expected, tokenUsage)
	require.Equal(t, "claude-sonnet-4-5-20250929", responseModel)

	headerMutation, bodyMutation, tokenUsage, responseModel, err = translator.ResponseBody(nil, strings.NewReader(responseTail), false, nil)
	require.NoError(t, err)
	require.Nil(t, headerMutation)
	require.Nil(t, bodyMutation)
	expected = tokenUsageFrom(17, 1, 7, 16, 33, -1)
	expected.SetCacheCreation5mInputTokens(5)
	expected.SetCacheCreation1hInputTokens(2)
	require.Equal(t, expected, tokenUsage)
	require.Equal(t, "claude-sonnet-4-5-20250929", responseModel)
}

func requireTokenUsageValue(t *testing.T, expected uint32, getter func() (uint32, bool)) {
	t.Helper()
	value, set := getter()
	require.True(t, set)
	require.Equal(t, expected, value)
}

func requireTokenUsageUnset(t *testing.T, getter func() (uint32, bool)) {
	t.Helper()
	value, set := getter()
	require.False(t, set)
	require.Zero(t, value)
}

func TestAnthropicToAnthropic_ResponseBody_streaming_usageOnMessageDelta(t *testing.T) {
	// Some Anthropic-compatible streaming backends report the final input/cache usage only on the
	// message_delta event rather than message_start. The translator must merge those fields instead
	// of dropping everything but output_tokens. See https://github.com/envoyproxy/ai-gateway/issues/2290.
	t.Run("cache creation tokens", func(t *testing.T) {
		translator := NewAnthropicToAnthropicTranslator("", "")
		require.NotNil(t, translator)
		translator.(*anthropicToAnthropicTranslator).stream = true

		const responseBody = `event: message_start
data: {"type":"message_start","message":{"model":"claude-sonnet-4-5-20250929","id":"msg_x","type":"message","role":"assistant","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":0}}}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"input_tokens":4522,"output_tokens":5,"cache_creation_input_tokens":4511}}

event: message_stop
data: {"type":"message_stop"}`

		_, _, tokenUsage, _, err := translator.ResponseBody(nil, strings.NewReader(responseBody), false, nil)
		require.NoError(t, err)
		// Total input = input_tokens(4522) + cache_creation_input_tokens(4511) = 9033; total = 9033 + 5 = 9038.
		expected := tokenUsageFrom(9033, 0, 4511, 5, 9038, -1)
		require.Equal(t, expected, tokenUsage)
		requireTokenUsageUnset(t, tokenUsage.CacheCreation5mInputTokens)
		requireTokenUsageUnset(t, tokenUsage.CacheCreation1hInputTokens)
	})

	t.Run("cache read tokens", func(t *testing.T) {
		translator := NewAnthropicToAnthropicTranslator("", "")
		require.NotNil(t, translator)
		translator.(*anthropicToAnthropicTranslator).stream = true

		const responseBody = `event: message_start
data: {"type":"message_start","message":{"model":"claude-sonnet-4-5-20250929","id":"msg_x","type":"message","role":"assistant","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":0}}}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"input_tokens":4522,"output_tokens":5,"cache_read_input_tokens":4511}}

event: message_stop
data: {"type":"message_stop"}`

		_, _, tokenUsage, _, err := translator.ResponseBody(nil, strings.NewReader(responseBody), false, nil)
		require.NoError(t, err)
		// Total input = input_tokens(4522) + cache_read_input_tokens(4511) = 9033; total = 9033 + 5 = 9038.
		require.Equal(t, tokenUsageFrom(9033, 4511, 0, 5, 9038, -1), tokenUsage)
	})

	t.Run("partial fields on message_delta do not clobber message_start", func(t *testing.T) {
		// A backend may set input_tokens on message_start and only report the final cache_read on
		// message_delta. Merging must be per field: the delta omits input_tokens (reported as 0),
		// which must not zero out the value already recorded from message_start.
		translator := NewAnthropicToAnthropicTranslator("", "")
		require.NotNil(t, translator)
		translator.(*anthropicToAnthropicTranslator).stream = true

		const responseBody = `event: message_start
data: {"type":"message_start","message":{"model":"claude-sonnet-4-5-20250929","id":"msg_x","type":"message","role":"assistant","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":1000,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":0}}}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":10,"cache_read_input_tokens":500}}

event: message_stop
data: {"type":"message_stop"}`

		_, _, tokenUsage, _, err := translator.ResponseBody(nil, strings.NewReader(responseBody), false, nil)
		require.NoError(t, err)
		// message_start raw input(1000) is preserved; delta adds cache_read(500).
		// Total input = 1000 + 500 = 1500; total = 1500 + 10 = 1510.
		require.Equal(t, tokenUsageFrom(1500, 500, 0, 10, 1510, -1), tokenUsage)
	})

	t.Run("zero TTL delta does not clobber message_start split", func(t *testing.T) {
		translator := NewAnthropicToAnthropicTranslator("", "")
		require.NotNil(t, translator)
		translator.(*anthropicToAnthropicTranslator).stream = true

		const responseBody = `event: message_start
data: {"type":"message_start","message":{"model":"claude-sonnet-4-5-20250929","id":"msg_x","type":"message","role":"assistant","content":[],"usage":{"input_tokens":9,"cache_creation_input_tokens":7,"cache_read_input_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":5,"ephemeral_1h_input_tokens":2},"output_tokens":0}}}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":10,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":0}}}

event: message_stop
data: {"type":"message_stop"}`

		_, _, tokenUsage, _, err := translator.ResponseBody(nil, strings.NewReader(responseBody), false, nil)
		require.NoError(t, err)
		requireTokenUsageValue(t, 5, tokenUsage.CacheCreation5mInputTokens)
		requireTokenUsageValue(t, 2, tokenUsage.CacheCreation1hInputTokens)
	})

	t.Run("TTL split on message_delta is ignored", func(t *testing.T) {
		translator := NewAnthropicToAnthropicTranslator("", "")
		require.NotNil(t, translator)
		translator.(*anthropicToAnthropicTranslator).stream = true

		const responseBody = `event: message_start
data: {"type":"message_start","message":{"model":"claude-sonnet-4-5-20250929","id":"msg_x","type":"message","role":"assistant","content":[],"usage":{"input_tokens":9,"cache_creation_input_tokens":7,"cache_read_input_tokens":0,"output_tokens":0}}}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":10,"cache_creation_input_tokens":7,"cache_creation":{"ephemeral_5m_input_tokens":5,"ephemeral_1h_input_tokens":2}}}

event: message_stop
data: {"type":"message_stop"}`

		_, _, tokenUsage, _, err := translator.ResponseBody(nil, strings.NewReader(responseBody), false, nil)
		require.NoError(t, err)
		requireTokenUsageValue(t, 7, tokenUsage.CacheCreationInputTokens)
		requireTokenUsageUnset(t, tokenUsage.CacheCreation5mInputTokens)
		requireTokenUsageUnset(t, tokenUsage.CacheCreation1hInputTokens)
	})

	t.Run("partial TTL split on message_delta is ignored", func(t *testing.T) {
		translator := NewAnthropicToAnthropicTranslator("", "")
		require.NotNil(t, translator)
		translator.(*anthropicToAnthropicTranslator).stream = true

		const responseBody = `event: message_start
data: {"type":"message_start","message":{"model":"claude-sonnet-4-5-20250929","id":"msg_x","type":"message","role":"assistant","content":[],"usage":{"input_tokens":9,"cache_creation_input_tokens":7,"cache_read_input_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":5,"ephemeral_1h_input_tokens":2},"output_tokens":0}}}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":10,"cache_creation_input_tokens":8,"cache_creation":{"ephemeral_1h_input_tokens":3}}}

event: message_stop
data: {"type":"message_stop"}`

		_, _, tokenUsage, _, err := translator.ResponseBody(nil, strings.NewReader(responseBody), false, nil)
		require.NoError(t, err)
		requireTokenUsageValue(t, 8, tokenUsage.CacheCreationInputTokens)
		requireTokenUsageValue(t, 5, tokenUsage.CacheCreation5mInputTokens)
		requireTokenUsageValue(t, 2, tokenUsage.CacheCreation1hInputTokens)
	})

	t.Run("combined cache delta preserves message_start split", func(t *testing.T) {
		translator := NewAnthropicToAnthropicTranslator("", "")
		require.NotNil(t, translator)
		translator.(*anthropicToAnthropicTranslator).stream = true

		const responseBody = `event: message_start
data: {"type":"message_start","message":{"model":"claude-sonnet-4-5-20250929","id":"msg_x","type":"message","role":"assistant","content":[],"usage":{"input_tokens":9,"cache_creation_input_tokens":7,"cache_read_input_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":5,"ephemeral_1h_input_tokens":2},"output_tokens":0}}}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":10,"cache_creation_input_tokens":8}}

event: message_stop
data: {"type":"message_stop"}`

		_, _, tokenUsage, _, err := translator.ResponseBody(nil, strings.NewReader(responseBody), false, nil)
		require.NoError(t, err)
		requireTokenUsageValue(t, 8, tokenUsage.CacheCreationInputTokens)
		requireTokenUsageValue(t, 5, tokenUsage.CacheCreation5mInputTokens)
		requireTokenUsageValue(t, 2, tokenUsage.CacheCreation1hInputTokens)
	})
}

func TestAnthropicToAnthropic_ResponseError(t *testing.T) {
	t.Run("json error", func(t *testing.T) {
		translator := NewAnthropicToAnthropicTranslator("", "")
		require.NotNil(t, translator)
		hdrs, body, err := translator.ResponseError(map[string]string{
			"content-type": "application/json",
		}, strings.NewReader(`{"error":{"code":"invalid_request_error","message":"The model 'claude-unknown' does not exist."}}`))
		require.Nil(t, hdrs)
		require.Nil(t, body)
		require.NoError(t, err)
	})
	for _, tc := range []struct {
		statusCode int
		expType    string
	}{
		{400, "invalid_request_error"},
		{401, "authentication_error"},
		{403, "permission_error"},
		{404, "not_found_error"},
		{429, "rate_limit_error"},
		{500, "internal_server_error"},
		{503, "service_unavailable_error"},
	} {
		t.Run("non-json error "+strconv.Itoa(tc.statusCode), func(t *testing.T) {
			translator := NewAnthropicToAnthropicTranslator("", "")
			require.NotNil(t, translator)
			hdrs, body, err := translator.ResponseError(map[string]string{
				"content-type": "text/plain",
				":status":      strconv.Itoa(tc.statusCode),
			}, strings.NewReader("Some error occurred"))
			require.NoError(t, err)
			require.Len(t, hdrs, 2)
			require.Equal(t, "application/json", hdrs[0].Value())
			require.Equal(t, strconv.Itoa(len(body)), hdrs[1].Value())
			var resp anthropicschema.ErrorResponse
			err = json.Unmarshal(body, &resp)
			require.NoError(t, err)
			require.Equal(t, "error", resp.Type)
			require.Equal(t, tc.expType, resp.Error.Type)
			require.Equal(t, "Some error occurred", resp.Error.Message)
		})
	}
}

// The space after "data:" is optional per the SSE specification, and some
// Anthropic-compatible backends omit it. The stream must still yield usage.
func TestAnthropicToAnthropic_ResponseBody_streaming_noSpaceAfterColon(t *testing.T) {
	translator := NewAnthropicToAnthropicTranslator("", "")
	require.NotNil(t, translator)
	translator.(*anthropicToAnthropicTranslator).stream = true

	const response = `event: message_start
data:{"type":"message_start","message":{"model":"claude-sonnet-4-5-20250929","id":"msg_01","type":"message","role":"assistant","content":[],"usage":{"input_tokens":9,"cache_creation_input_tokens":0,"cache_read_input_tokens":1,"output_tokens":0}}}

event: message_delta
data:{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":16}}

event: message_stop
data:{"type":"message_stop"}`

	_, _, tokenUsage, responseModel, err := translator.ResponseBody(nil, strings.NewReader(response), true, nil)
	require.NoError(t, err)
	require.Equal(t, tokenUsageFrom(10, 1, 0, 16, 26, -1), tokenUsage)
	require.Equal(t, "claude-sonnet-4-5-20250929", responseModel)
}

func TestAnthropicMessagesTranslators_ResponseBody_non_streaming_withoutUsage(t *testing.T) {
	// The AWS and GCP Anthropic translators reuse the Anthropic ResponseBody for non-streaming responses.
	for _, tr := range []struct {
		name          string
		newTranslator func() AnthropicMessagesTranslator
	}{
		{name: "Anthropic", newTranslator: func() AnthropicMessagesTranslator { return NewAnthropicToAnthropicTranslator("", "") }},
		{name: "AWSAnthropic", newTranslator: func() AnthropicMessagesTranslator {
			return NewAnthropicToAWSAnthropicTranslator("bedrock-2023-05-31", "")
		}},
		{name: "GCPAnthropic", newTranslator: func() AnthropicMessagesTranslator {
			return NewAnthropicToGCPAnthropicTranslator("vertex-2023-10-16", "")
		}},
	} {
		for _, tc := range []struct {
			name     string
			body     string
			expModel string
		}{
			{name: "no usage", body: `{"model":"claude-from-response","type":"message","role":"assistant","content":[],"stop_reason":"end_turn"}`, expModel: "claude-from-response"},
			{name: "null usage", body: `{"model":"claude-from-response","type":"message","role":"assistant","content":[],"usage":null}`, expModel: "claude-from-response"},
			{name: "empty object", body: `{}`},
			{name: "null body", body: `null`},
		} {
			t.Run(tr.name+"/"+tc.name, func(t *testing.T) {
				translator := tr.newTranslator()
				reqBody := []byte(`{"model":"claude-from-request","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
				var req anthropicschema.MessagesRequest
				require.NoError(t, json.Unmarshal(reqBody, &req))
				_, _, err := translator.RequestBody(reqBody, &req, false)
				require.NoError(t, err)

				var tokenUsage metrics.TokenUsage
				var responseModel internalapi.ResponseModel
				require.NotPanics(t, func() {
					_, _, tokenUsage, responseModel, err = translator.ResponseBody(nil, strings.NewReader(tc.body), true, nil)
				})
				require.NoError(t, err)
				require.True(t, tokenUsage.IsZero())
				if tc.expModel != "" {
					require.Equal(t, tc.expModel, responseModel)
				}
			})
		}
	}
}

func TestRedactAnthropicBody_CitationsAndWebSearch(t *testing.T) {
	// Every *-marker value is caller content or derived from it and must not be logged; every *-kept value is metadata.
	const body = `{"id":"msg-kept","type":"message","role":"assistant","model":"model-kept","content":[` +
		`{"type":"server_tool_use","id":"srvtool-kept","name":"web_search","input":{"query":"query-marker"}},` +
		`{"type":"web_search_tool_result","tool_use_id":"srvtool-kept","content":[{"type":"web_search_result","title":"result-title-marker","url":"https://result-url-marker.example","encrypted_content":"encrypted-content-marker","page_age":"page-age-kept"}]},` +
		`{"type":"web_search_tool_result","tool_use_id":"srvtool-kept","content":{"type":"web_search_tool_result_error","error_code":"max_uses_exceeded"}},` +
		`{"type":"text","text":"text-marker","citations":[` +
		`{"type":"char_location","cited_text":"char-cited-marker","document_index":0,"document_title":"char-title-marker","start_char_index":0,"end_char_index":5},` +
		`{"type":"page_location","cited_text":"page-cited-marker","document_index":0,"document_title":"page-title-marker","start_page_number":1,"end_page_number":2},` +
		`{"type":"content_block_location","cited_text":"block-cited-marker","document_index":0,"start_block_index":0,"end_block_index":1},` +
		`{"type":"web_search_result_location","cited_text":"web-cited-marker","encrypted_index":"encrypted-index-kept","title":"web-title-marker","url":"https://web-url-marker.example"},` +
		`{"type":"search_result_location","cited_text":"search-cited-marker","title":"search-title-marker","source":"search-source-marker","start_block_index":0,"end_block_index":1,"search_result_index":0}` +
		`]}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
	for _, tc := range []struct {
		name       string
		translator interface {
			RedactAnthropicBody(*anthropicschema.MessagesResponse) *anthropicschema.MessagesResponse
		}
	}{
		{name: "anthropic to anthropic", translator: &anthropicToAnthropicTranslator{}},
		{name: "anthropic to openai", translator: &anthropicToOpenAIV1ChatCompletionTranslator{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var resp anthropicschema.MessagesResponse
			require.NoError(t, json.Unmarshal([]byte(body), &resp))

			out, err := json.Marshal(tc.translator.RedactAnthropicBody(&resp))
			require.NoError(t, err)

			require.NotContains(t, string(out), "-marker")
			for _, kept := range []string{"msg-kept", "srvtool-kept", "web_search", "page-age-kept", "max_uses_exceeded", "encrypted-index-kept"} {
				require.Contains(t, string(out), kept)
			}
			require.Contains(t, string(out), redaction.RedactString("char-cited-marker"))
			require.Contains(t, string(out), redaction.RedactString("https://web-url-marker.example"))
			original, err := json.Marshal(&resp)
			require.NoError(t, err)
			require.Contains(t, string(original), "char-cited-marker", "original must not be mutated")
			require.Contains(t, string(original), "result-title-marker", "original must not be mutated")
		})
	}
}

func TestRedactAnthropicBody_RefusalStopDetails(t *testing.T) {
	const explanation = "explanation-marker"
	for _, tc := range []struct {
		name       string
		translator interface {
			RedactAnthropicBody(*anthropicschema.MessagesResponse) *anthropicschema.MessagesResponse
		}
	}{
		{name: "anthropic to anthropic", translator: &anthropicToAnthropicTranslator{}},
		{name: "anthropic to openai", translator: &anthropicToOpenAIV1ChatCompletionTranslator{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := &anthropicschema.MessagesResponse{
				StopReason: ptr.To(anthropicschema.StopReasonRefusal),
				StopDetails: &anthropicschema.RefusalStopDetails{
					Type:        "refusal",
					Category:    ptr.To("category-kept"),
					Explanation: ptr.To(explanation),
				},
			}

			redacted := tc.translator.RedactAnthropicBody(resp)

			require.Equal(t, &anthropicschema.RefusalStopDetails{
				Type:        "refusal",
				Category:    ptr.To("category-kept"),
				Explanation: ptr.To(redaction.RedactString(explanation)),
			}, redacted.StopDetails)
			require.Equal(t, explanation, *resp.StopDetails.Explanation, "original must not be mutated")
			require.Nil(t, tc.translator.RedactAnthropicBody(&anthropicschema.MessagesResponse{}).StopDetails)
		})
	}
}
