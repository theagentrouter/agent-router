// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/json"
)

func TestTranslatedHeaders(t *testing.T) {
	const args = `{"n":9007199254740991,"yes":true,"label":"\r\nunsafe"}`
	const schemaJSON = `{"properties":{"n":{"type":"integer","x-mcp-header":"num"},"yes":{"type":"boolean","x-mcp-header":"Flag"},"label":{"type":"string","x-mcp-header":"Label"},"other":{"type":["string","null"]}}}`
	var schema any
	require.NoError(t, json.Unmarshal([]byte(schemaJSON), &schema))
	bindings, err := toolHeaderBindings(schema)
	require.NoError(t, err)
	generated, err := mirrorTranslatedArguments(bindings, json.RawMessage(args))
	require.NoError(t, err)
	h := make(http.Header)
	h.Set(mcpNameHeader, "你好")
	h.Set(mcpMethodHeader, "tools/call")
	h.Set("Mcp-Param-Forged", "spoof")
	h.Set(sessionIDHeader, "session")
	h.Set(lastEventIDHeader, "old")
	applyTranslatedHeaders(h, generated)
	require.Equal(t, "9007199254740991", h.Get("Mcp-Param-Num"))
	require.Equal(t, "true", h.Get("Mcp-Param-Flag"))
	require.Equal(t, "=?base64?5L2g5aW9?=", h.Get(mcpNameHeader))
	require.Equal(t, "=?base64?DQp1bnNhZmU=?=", h.Get("Mcp-Param-Label"))
	require.Empty(t, h.Values(sessionIDHeader))
	require.Empty(t, h.Values(lastEventIDHeader))
	require.Empty(t, h.Values("Mcp-Param-Forged"))
	require.NotEqual(t, "=?base64?Zm9v?=", encodeTranslatedHeader("=?base64?Zm9v?="))
	for _, raw := range []string{
		`{"properties":{"label":{"type":"string","x-mcp-header":"Bad Name"}}}`,
		`{"properties":{"label":{"type":"string","x-mcp-header":"foo"},"yes":{"type":"boolean","x-mcp-header":"FoO"}}}`,
		`{"properties":{"label":{"type":"number","x-mcp-header":"size"}}}`,
		`{"properties":{"label":{"type":"string","x-mcp-header":null}}}`,
		`{"properties":{"label":{"type":"string","x-mcp-header":""}}}`,
		`{"type":"string","x-mcp-header":"root"}`,
		`{"items":{"type":"string","x-mcp-header":"item"}}`,
		`{"oneOf":[{"properties":{"label":{"type":"string","x-mcp-header":"label"}}}]}`,
		`{"$defs":{"thing":{"type":"string","x-mcp-header":"ref"}}}`,
	} {
		var invalid any
		require.NoError(t, json.Unmarshal([]byte(raw), &invalid))
		_, err = toolHeaderBindings(invalid)
		require.Error(t, err, raw)
	}
}

func TestTranslatedInteger(t *testing.T) {
	for raw, want := range map[string]string{
		"9007199254740991": "9007199254740991", "-9007199254740991": "-9007199254740991",
		"1.0": "1", "-1e2": "-100", "0.10E+2": "10", "123000e-3": "123", "-0": "0",
	} {
		got, ok := translatedInteger(raw)
		require.True(t, ok, raw)
		require.Equal(t, want, got, raw)
	}
	for _, raw := range []string{"9007199254740992", "-9007199254740992", "1.1", "9007199254740990.9", "1e-10000", "1e10000"} {
		_, ok := translatedInteger(raw)
		require.False(t, ok, raw)
	}
}

func TestTranslatedOptionalHeaderPaths(t *testing.T) {
	var schema any
	require.NoError(t, json.Unmarshal([]byte(`{
		"properties":{
			"any":true,
			"obj":{"type":["string","object"],"properties":{"n":{"type":"integer","x-mcp-header":"N"}}},
			"x-mcp-header":{"type":"string","default":{"x-mcp-header":"data"}}
		}
	}`), &schema))
	bindings, err := toolHeaderBindings(schema)
	require.NoError(t, err)
	require.Len(t, bindings, 1)
	for _, args := range []string{`{}`, `{"any":"x","obj":"text"}`, `{"obj":{}}`} {
		h, mirrorErr := mirrorTranslatedArguments(bindings, json.RawMessage(args))
		require.NoError(t, mirrorErr)
		require.Empty(t, h)
	}
	for _, args := range []string{`{"obj":{"n":"42"}}`, `{"obj":{"n":null}}`, `{"obj":{"n":42.5}}`} {
		_, err = mirrorTranslatedArguments(bindings, json.RawMessage(args))
		require.Error(t, err)
	}
	h, err := mirrorTranslatedArguments(bindings, json.RawMessage(`{"obj":{"n":4.2e1}}`))
	require.NoError(t, err)
	require.Equal(t, "42", h.Get("Mcp-Param-N"))
}
