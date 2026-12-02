// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/apischema/openai"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

const promptEmbedsChatBody = `{"model":"m","messages":[{"role":"user","content":[` +
	`{"type":"prompt_embeds","prompt_embeds":"UEsDBAAACAgAAAAAAAAAAAAAAAAAAAAAAAAQ"},` +
	`{"type":"text","text":"hi"}]}]}`

func promptEmbedsUserMessage(t *testing.T) (*openai.ChatCompletionRequest, *openai.ChatCompletionUserMessageParam) {
	t.Helper()
	var req openai.ChatCompletionRequest
	require.NoError(t, json.Unmarshal([]byte(promptEmbedsChatBody), &req))
	require.NotNil(t, req.Messages[0].OfUser)
	return &req, req.Messages[0].OfUser
}

func TestPromptEmbeds_OpenAIToOpenAIForwardsBody(t *testing.T) {
	req, _ := promptEmbedsUserMessage(t)
	original := []byte(promptEmbedsChatBody)

	t.Run("no override", func(t *testing.T) {
		o := NewChatCompletionOpenAIToOpenAITranslator("v1", "").(*openAIToOpenAITranslatorV1ChatCompletion)
		_, body, err := o.RequestBody(original, req, true)
		require.NoError(t, err)
		// Byte-for-byte: the vLLM backend must receive the part exactly as sent.
		require.Equal(t, original, body)
	})

	t.Run("model override", func(t *testing.T) {
		o := NewChatCompletionOpenAIToOpenAITranslator("v1", "other").(*openAIToOpenAITranslatorV1ChatCompletion)
		_, body, err := o.RequestBody(original, req, false)
		require.NoError(t, err)
		var got, want map[string]any
		require.NoError(t, json.Unmarshal(body, &got))
		require.NoError(t, json.Unmarshal(original, &want))
		require.Equal(t, "other", got["model"])
		require.Equal(t, want["messages"], got["messages"])
	})
}

func TestPromptEmbeds_RejectedByNonOpenAIBackends(t *testing.T) {
	_, user := promptEmbedsUserMessage(t)

	t.Run("anthropic", func(t *testing.T) {
		parts := user.Content.Value.([]openai.ChatCompletionContentPartUserUnionParam)
		_, err := convertContentPartsToAnthropic(parts)
		require.ErrorIs(t, err, internalapi.ErrInvalidRequestBody)
		require.ErrorContains(t, err, "prompt_embeds")
	})
	t.Run("gemini", func(t *testing.T) {
		_, err := userMsgToGeminiParts(*user, "gemini-2.5-flash")
		require.ErrorIs(t, err, internalapi.ErrInvalidRequestBody)
		require.ErrorContains(t, err, "prompt_embeds")
	})
	t.Run("bedrock", func(t *testing.T) {
		_, err := openAIMessageToBedrockMessageRoleUser(user, "user")
		require.ErrorIs(t, err, internalapi.ErrInvalidRequestBody)
		require.ErrorContains(t, err, "prompt_embeds")
	})
}
