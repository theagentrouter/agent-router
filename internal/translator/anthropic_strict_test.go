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

func TestStrictToolDroppedForUnsupportedKeywords(t *testing.T) {
	tests := []struct {
		name       string
		params     string
		wantStrict bool
	}{
		{"plain schema keeps strict", `{"type":"object","properties":{"a":{"type":"string"}},"required":["a"],"additionalProperties":false}`, true},
		{"minimum drops strict", `{"type":"object","properties":{"s":{"type":"integer","minimum":1,"maximum":5}},"required":["s"]}`, false},
		{"nested in items drops strict", `{"type":"object","properties":{"l":{"type":"array","items":{"type":"string","maxLength":3}}}}`, false},
		{"nested in anyOf drops strict", `{"type":"object","properties":{"l":{"anyOf":[{"type":"number","multipleOf":2},{"type":"null"}]}}}`, false},
		{"property named minimum keeps strict", `{"type":"object","properties":{"minimum":{"type":"integer"}},"additionalProperties":false}`, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var req openai.ChatCompletionRequest
			body := `{"model":"claude-sonnet-4-5","max_tokens":10,"messages":[{"role":"user","content":"hi"}],` +
				`"tools":[{"type":"function","function":{"name":"f","strict":true,"parameters":` + tc.params + `}}]}`
			require.NoError(t, json.Unmarshal([]byte(body), &req))
			for _, s := range []filterapi.APISchemaName{filterapi.APISchemaAWSAnthropic, filterapi.APISchemaGCPAnthropic} {
				p, err := buildAnthropicParams(&req, s, "")
				require.NoError(t, err)
				require.Len(t, p.Tools, 1)
				require.Equal(t, tc.wantStrict, p.Tools[0].OfTool.Strict.Valid() && p.Tools[0].OfTool.Strict.Value)
			}
		})
	}
}
