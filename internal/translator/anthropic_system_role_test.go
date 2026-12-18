// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/envoyproxy/ai-gateway/internal/apischema/anthropic"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
)

func TestHoistSystemRoleMessages(t *testing.T) {
	tests := []struct {
		name         string
		body         string
		wantSystem   string
		wantMessages string
	}{
		{
			name:         "string content with existing string system",
			body:         `{"system":"base","messages":[{"role":"user","content":"hi"},{"role":"system","content":"extra"}]}`,
			wantSystem:   `[{"type":"text","text":"base"},{"type":"text","text":"extra"}]`,
			wantMessages: `[{"role":"user","content":"hi"}]`,
		},
		{
			name:         "block content keeps cache_control",
			body:         `{"messages":[{"role":"system","content":[{"type":"text","text":"a","cache_control":{"type":"ephemeral"}}]},{"role":"user","content":"hi"}]}`,
			wantSystem:   `[{"type":"text","text":"a","cache_control":{"type":"ephemeral"}}]`,
			wantMessages: `[{"role":"user","content":"hi"}]`,
		},
		{
			name:         "text-less system message is removed and leaves no system field",
			body:         `{"messages":[{"role":"system","content":[{"type":"image","source":{}}]},{"role":"user","content":"hi"}]}`,
			wantSystem:   ``,
			wantMessages: `[{"role":"user","content":"hi"}]`,
		},
		{
			name:         "order follows the messages array",
			body:         `{"system":[{"type":"text","text":"s"}],"messages":[{"role":"system","content":"one"},{"role":"user","content":"hi"},{"role":"system","content":"two"}]}`,
			wantSystem:   `[{"type":"text","text":"s"},{"type":"text","text":"one"},{"type":"text","text":"two"}]`,
			wantMessages: `[{"role":"user","content":"hi"}]`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := hoistSystemRoleMessages([]byte(tt.body))
			require.NoError(t, err)
			if tt.wantSystem == "" {
				require.False(t, gjson.GetBytes(out, "system").Exists())
			} else {
				require.JSONEq(t, tt.wantSystem, gjson.GetBytes(out, "system").Raw)
			}
			require.JSONEq(t, tt.wantMessages, gjson.GetBytes(out, "messages").Raw)
		})
	}

	t.Run("body without a system-role message is returned untouched", func(t *testing.T) {
		body := []byte(`{"system":"s",  "messages":[{"role":"user","content":"hi"}]}`)
		out, err := hoistSystemRoleMessages(body)
		require.NoError(t, err)
		require.Equal(t, body, out)
	})
}

const systemRoleBody = `{"model":"claude","max_tokens":10,"system":"base","messages":[{"role":"user","content":"hi"},{"role":"system","content":"extra"}]}`

func TestAnthropicTranslators_SystemRole(t *testing.T) {
	var req anthropic.MessagesRequest
	req.Model = "claude"

	t.Run("direct /v1/messages forwards the body as sent", func(t *testing.T) {
		tr := NewAnthropicToAnthropicTranslator("v1", "")
		_, body, err := tr.RequestBody([]byte(systemRoleBody), &req, false)
		require.NoError(t, err)
		require.Empty(t, body)
	})

	t.Run("direct /v1/messages with a model override keeps the system-role message", func(t *testing.T) {
		tr := NewAnthropicToAnthropicTranslator("v1", "override")
		_, body, err := tr.RequestBody([]byte(systemRoleBody), &req, false)
		require.NoError(t, err)
		require.Equal(t, "system", gjson.GetBytes(body, "messages.1.role").String())
		require.Equal(t, "override", gjson.GetBytes(body, "model").String())
	})

	t.Run("custom prefix hoists, with and without a model override", func(t *testing.T) {
		for _, override := range []string{"", "override"} {
			tr := NewAnthropicToAnthropicTranslator("api/anthropic/v1", internalapi.ModelNameOverride(override))
			_, body, err := tr.RequestBody([]byte(systemRoleBody), &req, false)
			require.NoError(t, err)
			require.Len(t, gjson.GetBytes(body, "messages").Array(), 1)
			require.Len(t, gjson.GetBytes(body, "system").Array(), 2)
			if override != "" {
				require.Equal(t, override, gjson.GetBytes(body, "model").String())
			}
		}
	})

	t.Run("GCP Anthropic hoists", func(t *testing.T) {
		tr := NewAnthropicToGCPAnthropicTranslator("vertex-2023-10-16", "")
		_, body, err := tr.RequestBody([]byte(systemRoleBody), &req, false)
		require.NoError(t, err)
		require.Len(t, gjson.GetBytes(body, "messages").Array(), 1)
		require.Len(t, gjson.GetBytes(body, "system").Array(), 2)
	})

	t.Run("AWS Anthropic hoists", func(t *testing.T) {
		tr := NewAnthropicToAWSAnthropicTranslator("bedrock-2023-05-31", "")
		_, body, err := tr.RequestBody([]byte(systemRoleBody), &req, false)
		require.NoError(t, err)
		require.Len(t, gjson.GetBytes(body, "messages").Array(), 1)
		require.Len(t, gjson.GetBytes(body, "system").Array(), 2)
	})
}
