// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	anthropicschema "github.com/envoyproxy/ai-gateway/internal/apischema/anthropic"
	"github.com/envoyproxy/ai-gateway/internal/apischema/openai"
	"github.com/envoyproxy/ai-gateway/internal/apischema/openai/tokenize"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

func TestConverseCacheTTLFollowsResolvedModel(t *testing.T) {
	const messagesReq = `{"model":"client-model","max_tokens":10,
"system":[{"type":"text","text":"policy","cache_control":{"type":"ephemeral","ttl":"1h"}}],
"tools":[{"name":"lookup","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral","ttl":"1h"}}],
"messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral","ttl":"1h"}}]}]}`
	const chatReq = `{"model":"client-model","messages":[
{"role":"system","content":[{"type":"text","text":"policy","cache_control":{"type":"ephemeral","ttl":"1h"}}]},
{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral","ttl":"1h"}}]}]}`

	for _, tc := range []struct {
		model                string
		messagesTTL, chatTTL int
	}{
		{model: "amazon.nova-pro-v1:0"},
		{model: "us.anthropic.claude-sonnet-4-6", messagesTTL: 3, chatTTL: 2},
	} {
		t.Run(tc.model, func(t *testing.T) {
			var messages anthropicschema.MessagesRequest
			require.NoError(t, json.Unmarshal([]byte(messagesReq), &messages))
			_, body, err := NewAnthropicToAWSBedrockTranslator(tc.model).RequestBody(nil, &messages, false)
			require.NoError(t, err)
			require.Equal(t, 3, strings.Count(string(body), `"cachePoint"`))
			require.Equal(t, tc.messagesTTL, strings.Count(string(body), `"ttl":"1h"`), string(body))

			var chat openai.ChatCompletionRequest
			require.NoError(t, json.Unmarshal([]byte(chatReq), &chat))
			_, body, err = NewChatCompletionOpenAIToAWSBedrockTranslator(tc.model).RequestBody(nil, &chat, false)
			require.NoError(t, err)
			require.Equal(t, 2, strings.Count(string(body), `"cachePoint"`))
			require.Equal(t, tc.chatTTL, strings.Count(string(body), `"ttl":"1h"`), string(body))

			var count tokenize.ChatRequest
			require.NoError(t, json.Unmarshal([]byte(chatReq), &count))
			_, body, err = NewTokenizeToAWSBedrockTranslator(tc.model).RequestBody(nil, &tokenize.RequestUnion{ChatRequest: &count}, false)
			require.NoError(t, err)
			require.Equal(t, 2, strings.Count(string(body), `"cachePoint"`))
			require.Equal(t, tc.chatTTL, strings.Count(string(body), `"ttl":"1h"`), string(body))
		})
	}
}
