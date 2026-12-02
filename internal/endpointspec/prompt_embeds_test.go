// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package endpointspec

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/apischema/openai"
)

func TestChatCompletionsEndpointSpec_PromptEmbeds(t *testing.T) {
	const secret = "UEsDBAAACAgAAAAAAAAAAAAAAAAAAAAAAAAQ"
	body := []byte(`{"model":"vllm-model","messages":[{"role":"user","content":[` +
		`{"type":"prompt_embeds","prompt_embeds":"` + secret + `"}]}]}`)
	spec := ChatCompletionsEndpointSpec{}

	model, req, _, mutated, err := spec.ParseBody(body, false)
	require.NoError(t, err)
	require.Equal(t, "vllm-model", model)
	require.Nil(t, mutated)
	parts := req.Messages[0].OfUser.Content.Value.([]openai.ChatCompletionContentPartUserUnionParam)
	require.NotNil(t, parts[0].OfPromptEmbeds)

	redacted, err := spec.RedactSensitiveInfoFromRequest(req)
	require.NoError(t, err)
	redactedParts := redacted.Messages[0].OfUser.Content.Value.([]openai.ChatCompletionContentPartUserUnionParam)
	require.NotNil(t, redactedParts[0].OfPromptEmbeds)
	raw := string(redactedParts[0].OfPromptEmbeds.Raw)
	require.NotContains(t, raw, secret)
	require.Contains(t, raw, `"type":"prompt_embeds"`)
	require.Contains(t, raw, "[REDACTED")
	// The original request is left untouched.
	require.Contains(t, string(parts[0].OfPromptEmbeds.Raw), secret)
}
