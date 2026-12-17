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

func TestRedactPromptEmbedsPart(t *testing.T) {
	for _, tc := range []struct {
		name    string
		part    string
		secrets []string
	}{
		{
			name:    "base64 string",
			part:    `{"type":"prompt_embeds","prompt_embeds":"c2VjcmV0LWJhc2U2NA=="}`,
			secrets: []string{"c2VjcmV0LWJhc2U2NA=="},
		},
		{
			name:    "numeric array",
			part:    `{"type":"prompt_embeds","prompt_embeds":[[0.123456,0.654321]]}`,
			secrets: []string{"0.123456", "0.654321"},
		},
		{
			name:    "nested object with type",
			part:    `{"type":"prompt_embeds","prompt_embeds":"abc","extra":{"type":"secret-value","n":42424242}}`,
			secrets: []string{"secret-value", "42424242"},
		},
		{
			name:    "number and bool fields",
			part:    `{"type":"prompt_embeds","prompt_embeds":"abc","dim":98765,"flag":true}`,
			secrets: []string{"98765", "true"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"model":"m","messages":[{"role":"user","content":[` + tc.part + `]}]}`)
			spec := ChatCompletionsEndpointSpec{}
			_, req, _, _, err := spec.ParseBody(body, false)
			require.NoError(t, err)

			redacted, err := spec.RedactSensitiveInfoFromRequest(req)
			require.NoError(t, err)
			parts := redacted.Messages[0].OfUser.Content.Value.([]openai.ChatCompletionContentPartUserUnionParam)
			raw := string(parts[0].OfPromptEmbeds.Raw)
			require.Contains(t, raw, `"type":"prompt_embeds"`)
			require.Contains(t, raw, "[REDACTED")
			for _, s := range tc.secrets {
				require.NotContains(t, raw, s)
			}
		})
	}
}
