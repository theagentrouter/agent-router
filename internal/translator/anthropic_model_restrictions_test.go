// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/apischema/openai"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

func TestAnthropicModelRestrictions(t *testing.T) {
	tests := []struct {
		model        string
		wantSampling bool
		wantForced   bool
	}{
		{"claude-sonnet-4-6", true, true},
		{"claude-haiku-4-5", true, true},
		{"claude-opus-4-7", false, true},
		{"claude-opus-4-8", false, true},
		{"claude-opus-5", false, true},
		{"claude-sonnet-5", false, true},
		{"claude-haiku-5-5", false, true},
		{"claude-opus-5-5", false, false},
		{"claude-sonnet-5-5", false, false},
	}
	for _, tc := range tests {
		t.Run(tc.model, func(t *testing.T) {
			var req openai.ChatCompletionRequest
			body := `{"model":"` + tc.model + `","max_tokens":10,"temperature":0.5,"top_p":0.9,` +
				`"messages":[{"role":"user","content":"hi"}],"parallel_tool_calls":false,"tool_choice":"required",` +
				`"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}]}`
			require.NoError(t, json.Unmarshal([]byte(body), &req))
			for _, s := range []filterapi.APISchemaName{filterapi.APISchemaAWSAnthropic, filterapi.APISchemaGCPAnthropic} {
				p, err := buildAnthropicParams(&req, s, "")
				require.NoError(t, err)
				require.Equal(t, tc.wantSampling, p.Temperature.Valid())
				require.Equal(t, tc.wantSampling, p.TopP.Valid())
				if tc.wantForced {
					require.NotNil(t, p.ToolChoice.OfAny)
				} else {
					require.Nil(t, p.ToolChoice.OfAny)
					require.NotNil(t, p.ToolChoice.OfAuto)
					// parallel_tool_calls=false must survive the downgrade.
					require.True(t, p.ToolChoice.OfAuto.DisableParallelToolUse.Value)
				}
			}
		})
	}
}
