// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package testmcp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStrictModernRequests(t *testing.T) {
	handler := newModernFullHandler(true)
	const body = `{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"file:///dummy.txt","_meta":{
        "io.modelcontextprotocol/protocolVersion":"2026-07-28",
        "io.modelcontextprotocol/clientInfo":{"name":"test","version":"1"},
        "io.modelcontextprotocol/clientCapabilities":{}}}}`
	for _, tc := range []struct{ name, header, value, replace string }{
		{"valid", "", "", ""},
		{"old session", "Mcp-Session-Id", "should-not-arrive", ""},
		{"missing version", mcpProtocolVerHeader, "", ""},
		{"wrong method", mcpMethodHeader, "tools/list", ""},
		{"wrong name", mcpNameHeader, "file:///other.txt", ""},
		{"missing metadata", "", "", "_meta"},
		{"wrong metadata version", "", "", "2026-07-28"},
		{"missing client info", "", "", "clientInfo"},
		{"missing client capabilities", "", "", "clientCapabilities"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := body
			if tc.replace != "" {
				payload = strings.Replace(body, tc.replace, "invalid", 1)
			}
			r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(payload))
			r.Header.Set(mcpMethodHeader, "resources/read")
			r.Header.Set(mcpProtocolVerHeader, modernProtocolVersion)
			r.Header.Set(mcpNameHeader, "file:///dummy.txt")
			if tc.header != "" {
				r.Header.Set(tc.header, tc.value)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, r)
			if tc.name == "valid" {
				require.Equal(t, http.StatusOK, rec.Code)
				require.Contains(t, rec.Body.String(), "contents")
			} else {
				require.Equal(t, http.StatusBadRequest, rec.Code)
			}
		})
	}
}
