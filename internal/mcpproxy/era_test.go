// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/json"
)

// modernMeta builds a params object carrying the per-request _meta block that a
// well-formed modern request must include. Fields left empty are omitted so
// individual tests can construct precisely the malformed shapes they want to
// exercise.
func modernMeta(protocolVersion string, capabilities []byte) []byte {
	meta := map[string]any{}
	if protocolVersion != "" {
		meta[metaProtocolVersion] = protocolVersion
	}
	if capabilities != nil {
		// Wrap in RawMessage so the bytes are embedded as JSON rather than base64-encoded.
		meta[metaClientCapabilities] = json.RawMessage(capabilities)
	}
	params := map[string]any{"_meta": meta}
	raw, err := json.Marshal(params)
	if err != nil {
		panic(err)
	}
	return raw
}

// newRequestMsg builds a JSON-RPC request. A nil id produces a notification
// (invalid ID, so expectsResponse is false); a non-nil id produces a call.
func newRequestMsg(t *testing.T, method string, id any, params []byte) *jsonrpc.Request {
	t.Helper()
	req := &jsonrpc.Request{Method: method, Params: params}
	if id != nil {
		jid, err := jsonrpc.MakeID(id)
		require.NoError(t, err)
		req.ID = jid
	}
	return req
}

// newHTTPRequest builds an *http.Request with the given method and headers.
func newHTTPRequest(t *testing.T, method string, headers map[string]string) *http.Request {
	t.Helper()
	r := httptest.NewRequest(method, "/mcp", nil)
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	return r
}

func TestProtocolError_Error(t *testing.T) {
	err := &protocolError{Code: errCodeInvalidParams, Message: "bad params"}
	require.Equal(t, "mcp protocol error -32602: bad params", err.Error())
}

func TestJSONPresent(t *testing.T) {
	require.False(t, jsonPresent(nil))
	require.False(t, jsonPresent([]byte(``)))
	require.False(t, jsonPresent([]byte(`null`)))
	require.True(t, jsonPresent([]byte(`{}`)))
	require.True(t, jsonPresent([]byte(`{"tools":{}}`)))
	require.True(t, jsonPresent([]byte(`"x"`)))
	require.True(t, jsonPresent([]byte(`0`)))
}

// TestDetectClientEra_NonPOST covers the resolution rule that anything other
// than POST is legacy, since the GET/DELETE endpoints were removed by the
// modern spec.
func TestDetectClientEra_NonPOST(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodDelete, http.MethodPut} {
		t.Run(method, func(t *testing.T) {
			r := newHTTPRequest(t, method, map[string]string{
				// Even a modern version header must not flip a non-POST to modern.
				mcpProtocolVersionHeader: protocolVersion20260728,
			})
			got := detectClientEra(r, nil)
			require.Nil(t, got.err)
			require.Equal(t, eraLegacy, got.era)
		})
	}
}

func TestDetectClientEra_DeclaredVersion(t *testing.T) {
	t.Run("modern version routes to modern validation", func(t *testing.T) {
		r := newHTTPRequest(t, http.MethodPost, map[string]string{
			mcpProtocolVersionHeader: protocolVersion20260728,
			mcpMethodHeader:          "tools/list",
		})
		msg := newRequestMsg(t, "tools/list", "id", modernMeta(protocolVersion20260728, []byte(`{"tools":{}}`)))
		got := detectClientEra(r, msg)
		require.Nil(t, got.err)
		require.Equal(t, eraModern, got.era)
		require.Equal(t, protocolVersion20260728, got.version)
	})

	for _, v := range []string{"2025-11-25", "2025-06-18", "2025-03-26"} {
		t.Run("legacy version "+v+" routes to legacy validation", func(t *testing.T) {
			r := newHTTPRequest(t, http.MethodPost, map[string]string{
				mcpProtocolVersionHeader: v,
				sessionIDHeader:          "sess",
			})
			msg := newRequestMsg(t, "tools/call", "id", nil)
			got := detectClientEra(r, msg)
			require.Nil(t, got.err)
			require.Equal(t, eraLegacy, got.era)
			require.Equal(t, v, got.version)
		})
	}

	t.Run("modern _meta without version header is a header mismatch", func(t *testing.T) {
		r := newHTTPRequest(t, http.MethodPost, nil)
		msg := newRequestMsg(t, "tools/list", "id", modernMeta(protocolVersion20260728, []byte(`{}`)))
		got := detectClientEra(r, msg)
		require.NotNil(t, got.err)
		require.Equal(t, errCodeHeaderMismatch, got.err.Code)
		require.Equal(t, http.StatusBadRequest, got.err.HTTPStatus)
		require.Contains(t, got.err.Message, "is required")
	})

	t.Run("modern _meta with legacy version header is a header mismatch", func(t *testing.T) {
		r := newHTTPRequest(t, http.MethodPost, map[string]string{
			mcpProtocolVersionHeader: "2025-06-18",
			sessionIDHeader:          "sess",
		})
		msg := newRequestMsg(t, "tools/list", "id", modernMeta(protocolVersion20260728, []byte(`{}`)))
		got := detectClientEra(r, msg)
		require.NotNil(t, got.err)
		require.Equal(t, errCodeHeaderMismatch, got.err.Code)
		require.Contains(t, got.err.Message, "does not match")
	})

	t.Run("notification with modern _meta and no header is a header mismatch", func(t *testing.T) {
		r := newHTTPRequest(t, http.MethodPost, nil)
		msg := newRequestMsg(t, "notifications/progress", nil, modernMeta(protocolVersion20260728, nil))
		got := detectClientEra(r, msg)
		require.NotNil(t, got.err)
		require.Equal(t, errCodeHeaderMismatch, got.err.Code)
	})

	for _, v := range []string{"1999-01-01", "2024-11-05", "2025-99-99", "2026-01-01"} {
		t.Run("unknown pre-modern date "+v+" is rejected with unsupported protocol version", func(t *testing.T) {
			r := newHTTPRequest(t, http.MethodPost, map[string]string{
				mcpProtocolVersionHeader: v,
				sessionIDHeader:          "sess",
			})
			msg := newRequestMsg(t, "tools/call", "id", nil)
			got := detectClientEra(r, msg)
			require.NotNil(t, got.err)
			require.Equal(t, errCodeUnsupportedProtocolVersion, got.err.Code)
			require.Equal(t, http.StatusBadRequest, got.err.HTTPStatus)
			require.Equal(t, &mcp.UnsupportedProtocolVersionData{
				Supported: []string{"2026-07-28", "2025-11-25", "2025-06-18", "2025-03-26"},
				Requested: v,
			}, got.err.Data)
		})
	}

	t.Run("future version is rejected with unsupported protocol version", func(t *testing.T) {
		r := newHTTPRequest(t, http.MethodPost, map[string]string{
			mcpProtocolVersionHeader: "2027-01-01",
		})
		msg := newRequestMsg(t, "tools/call", "id", nil)
		got := detectClientEra(r, msg)
		require.NotNil(t, got.err)
		require.Equal(t, errCodeUnsupportedProtocolVersion, got.err.Code)
		require.Equal(t, http.StatusBadRequest, got.err.HTTPStatus)
	})

	t.Run("malformed version is rejected with unsupported protocol version", func(t *testing.T) {
		r := newHTTPRequest(t, http.MethodPost, map[string]string{
			mcpProtocolVersionHeader: "not-a-version",
		})
		msg := newRequestMsg(t, "tools/call", "id", nil)
		got := detectClientEra(r, msg)
		require.NotNil(t, got.err)
		require.Equal(t, errCodeUnsupportedProtocolVersion, got.err.Code)
		require.Equal(t, http.StatusBadRequest, got.err.HTTPStatus)
	})
}

// TestDetectClientEra_NoVersionHeader covers the simplified resolution rule:
// a missing Mcp-Protocol-Version is treated as legacy (map zero-value), matching
// the Streamable HTTP MAY that servers supporting pre-2025-06-18 clients may
// treat an omitted header as 2025-03-26.
func TestDetectClientEra_NoVersionHeader(t *testing.T) {
	t.Run("modern-only method without version header is rejected as method not found", func(t *testing.T) {
		for method := range modernOnlyMethods {
			r := newHTTPRequest(t, http.MethodPost, nil)
			msg := newRequestMsg(t, method, "id", nil)
			got := detectClientEra(r, msg)
			require.NotNil(t, got.err, "method %q should be rejected", method)
			// Missing version → legacy path → modern-only methods are unknown.
			require.Equal(t, errCodeMethodNotFound, got.err.Code)
			require.Equal(t, http.StatusOK, got.err.HTTPStatus)
		}
	})

	t.Run("session ID implies legacy", func(t *testing.T) {
		r := newHTTPRequest(t, http.MethodPost, map[string]string{sessionIDHeader: "sess"})
		msg := newRequestMsg(t, "tools/call", "id", nil)
		got := detectClientEra(r, msg)
		require.Nil(t, got.err)
		require.Equal(t, eraLegacy, got.era)
		require.Empty(t, got.version)
	})

	t.Run("legacy-only method without session implies legacy", func(t *testing.T) {
		for method := range legacyOnlyMethods {
			r := newHTTPRequest(t, http.MethodPost, nil)
			msg := newRequestMsg(t, method, "id", nil)
			got := detectClientEra(r, msg)
			require.Nil(t, got.err, "method %q should be legacy, got %+v", method, got.err)
			require.Equal(t, eraLegacy, got.era)
		}
	})

	t.Run("Mcp-Method without version header is rejected", func(t *testing.T) {
		// Mcp-Method alone without a version header is ambiguous: the client
		// looks modern but didn't declare a version, so the gateway rejects
		// rather than silently trusting the mirrored header on the legacy path.
		r := newHTTPRequest(t, http.MethodPost, map[string]string{mcpMethodHeader: "tools/call"})
		msg := newRequestMsg(t, "tools/call", "id", nil)
		got := detectClientEra(r, msg)
		require.NotNil(t, got.err)
		require.Equal(t, errCodeHeaderMismatch, got.err.Code)
		require.Equal(t, http.StatusBadRequest, got.err.HTTPStatus)
	})

	t.Run("Mcp-Method with session ID but no version header is rejected", func(t *testing.T) {
		r := newHTTPRequest(t, http.MethodPost, map[string]string{
			mcpMethodHeader: "tools/call",
			sessionIDHeader: "sess",
		})
		msg := newRequestMsg(t, "tools/call", "id", nil)
		got := detectClientEra(r, msg)
		require.NotNil(t, got.err)
		require.Equal(t, errCodeHeaderMismatch, got.err.Code)
		require.Equal(t, http.StatusBadRequest, got.err.HTTPStatus)
	})

	t.Run("legacy initialize fallback with matching Mcp-Method is accepted", func(t *testing.T) {
		// A 2026-07-28 client that got -32022 from server/discover falls back
		// to initialize. It mirrors Mcp-Method as it does on every request, and
		// sends no version header because none has been negotiated yet.
		r := newHTTPRequest(t, http.MethodPost, map[string]string{mcpMethodHeader: "initialize"})
		msg := newRequestMsg(t, "initialize", "id", []byte(`{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"c","version":"1"}}`))
		got := detectClientEra(r, msg)
		require.Nil(t, got.err, "got %+v", got.err)
		require.Equal(t, eraLegacy, got.era)
		require.Empty(t, got.version)
	})

	t.Run("Mcp-Method initialize over a different body method is rejected", func(t *testing.T) {
		r := newHTTPRequest(t, http.MethodPost, map[string]string{mcpMethodHeader: "initialize"})
		msg := newRequestMsg(t, "tools/call", "id", nil)
		got := detectClientEra(r, msg)
		require.NotNil(t, got.err)
		require.Equal(t, errCodeHeaderMismatch, got.err.Code)
		require.Equal(t, http.StatusBadRequest, got.err.HTTPStatus)
	})

	t.Run("initialize body with a different Mcp-Method is rejected", func(t *testing.T) {
		r := newHTTPRequest(t, http.MethodPost, map[string]string{mcpMethodHeader: "tools/call"})
		msg := newRequestMsg(t, "initialize", "id", nil)
		got := detectClientEra(r, msg)
		require.NotNil(t, got.err)
		require.Equal(t, errCodeHeaderMismatch, got.err.Code)
		require.Equal(t, http.StatusBadRequest, got.err.HTTPStatus)
	})

	t.Run("initialize with Mcp-Method and a 2026-07-28 body version is rejected", func(t *testing.T) {
		// The exemption does not bypass the body-declared version check.
		r := newHTTPRequest(t, http.MethodPost, map[string]string{mcpMethodHeader: "initialize"})
		msg := newRequestMsg(t, "initialize", "id", []byte(`{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}`))
		got := detectClientEra(r, msg)
		require.NotNil(t, got.err)
		require.Equal(t, errCodeHeaderMismatch, got.err.Code)
		require.Equal(t, http.StatusBadRequest, got.err.HTTPStatus)
	})

	t.Run("plain request with nothing declared defaults to legacy", func(t *testing.T) {
		r := newHTTPRequest(t, http.MethodPost, nil)
		msg := newRequestMsg(t, "tools/list", "id", nil)
		got := detectClientEra(r, msg)
		require.Nil(t, got.err)
		require.Equal(t, eraLegacy, got.era)
	})
}

func TestValidateLegacyRequest(t *testing.T) {
	t.Run("modern-only method is rejected even on legacy", func(t *testing.T) {
		for method := range modernOnlyMethods {
			got := validateLegacyRequest(&requestDetails{isRequest: true, method: method})
			require.NotNil(t, got.err, "method %q", method)
			require.Equal(t, errCodeMethodNotFound, got.err.Code)
			// Legacy carries JSON-RPC failures inside a 200 body.
			require.Equal(t, http.StatusOK, got.err.HTTPStatus)
		}
	})

	t.Run("ordinary legacy request passes and preserves version", func(t *testing.T) {
		got := validateLegacyRequest(&requestDetails{
			isRequest:     true,
			method:        "tools/list",
			headerVersion: protocolVersion20250618,
		})
		require.Nil(t, got.err)
		require.Equal(t, eraLegacy, got.era)
		require.Equal(t, protocolVersion20250618, got.version)
	})
}

func TestValidateModernRequest(t *testing.T) {
	caps := []byte(`{"tools":{}}`)

	t.Run("JSON-RPC response is rejected", func(t *testing.T) {
		// isRequestOrNotification=false means the body is a response, not a request/notification.
		// The modern stateless POST path carries no server-initiated requests, so a
		// response has nothing to answer and must be rejected.
		got := validateModernRequest(&requestDetails{
			headerVersion: protocolVersion20260728,
			isRequest:     false,
		})
		require.NotNil(t, got.err)
		require.Equal(t, errCodeInvalidRequest, got.err.Code)
		require.Equal(t, http.StatusBadRequest, got.err.HTTPStatus)
		require.Contains(t, got.err.Message, "responses are not valid")
	})

	t.Run("well-formed call passes", func(t *testing.T) {
		got := validateModernRequest(&requestDetails{
			headerVersion:   protocolVersion20260728,
			headerMethod:    "tools/list",
			method:          "tools/list",
			isRequest:       true,
			expectsResponse: true,
			params:          modernMeta(protocolVersion20260728, caps),
		})
		require.Nil(t, got.err)
		require.Equal(t, eraModern, got.era)
		require.Equal(t, protocolVersion20260728, got.version)
	})

	t.Run("missing Mcp-Method header", func(t *testing.T) {
		got := validateModernRequest(&requestDetails{
			headerVersion:   protocolVersion20260728,
			method:          "tools/call",
			isRequest:       true,
			expectsResponse: true,
			params:          modernMeta(protocolVersion20260728, caps),
		})
		require.NotNil(t, got.err)
		require.Equal(t, errCodeHeaderMismatch, got.err.Code)
		require.Equal(t, http.StatusBadRequest, got.err.HTTPStatus)
		require.Contains(t, got.err.Message, mcpMethodHeader)
	})

	t.Run("Mcp-Method header disagrees with body", func(t *testing.T) {
		got := validateModernRequest(&requestDetails{
			headerVersion:   protocolVersion20260728,
			headerMethod:    "tools/list",
			method:          "tools/call",
			isRequest:       true,
			expectsResponse: true,
			params:          modernMeta(protocolVersion20260728, caps),
		})
		require.NotNil(t, got.err)
		require.Equal(t, errCodeHeaderMismatch, got.err.Code)
		require.Contains(t, got.err.Message, "does not match body value")
	})

	t.Run("Mcp-Name", func(t *testing.T) {
		withName := func(params string) []byte {
			return []byte(`{` + params + `,"_meta":{"` + metaProtocolVersion + `":"` + protocolVersion20260728 + `","` + metaClientCapabilities + `":{}}}`)
		}
		tests := []struct {
			name       string
			method     string
			headerName string
			params     []byte
			wantErr    string
		}{
			{name: "tools/call matching", method: "tools/call", headerName: "b__sum", params: withName(`"name":"b__sum"`)},
			{name: "prompts/get matching", method: "prompts/get", headerName: "b__greet", params: withName(`"name":"b__greet"`)},
			{name: "resources/read matching", method: "resources/read", headerName: "file:///x", params: withName(`"uri":"file:///x"`)},
			{name: "tools/call missing header", method: "tools/call", params: withName(`"name":"b__sum"`), wantErr: "is required"},
			{name: "resources/read missing header", method: "resources/read", params: withName(`"uri":"file:///x"`), wantErr: "is required"},
			{name: "tools/call mismatched header", method: "tools/call", headerName: "b__other", params: withName(`"name":"b__sum"`), wantErr: "does not match body value"},
			{name: "prompts/get mismatched header", method: "prompts/get", headerName: "b__other", params: withName(`"name":"b__greet"`), wantErr: "does not match body value"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				got := validateModernRequest(&requestDetails{
					headerVersion:   protocolVersion20260728,
					headerMethod:    tt.method,
					headerName:      tt.headerName,
					method:          tt.method,
					isRequest:       true,
					expectsResponse: true,
					params:          tt.params,
				})
				if tt.wantErr == "" {
					require.Nil(t, got.err)
					return
				}
				require.NotNil(t, got.err)
				require.Equal(t, errCodeHeaderMismatch, got.err.Code)
				require.Equal(t, http.StatusBadRequest, got.err.HTTPStatus)
				require.Contains(t, got.err.Message, mcpNameHeader)
				require.Contains(t, got.err.Message, tt.wantErr)
			})
		}
	})

	t.Run("session ID is not allowed under modern", func(t *testing.T) {
		got := validateModernRequest(&requestDetails{
			headerVersion:   protocolVersion20260728,
			headerMethod:    "tools/list",
			method:          "tools/list",
			sessionID:       "sess",
			isRequest:       true,
			expectsResponse: true,
			params:          modernMeta(protocolVersion20260728, caps),
		})
		require.NotNil(t, got.err)
		require.Equal(t, errCodeHeaderMismatch, got.err.Code)
		require.Contains(t, got.err.Message, sessionIDHeader)
	})

	t.Run("legacy-only method is not found under modern", func(t *testing.T) {
		for method := range legacyOnlyMethods {
			got := validateModernRequest(&requestDetails{
				headerVersion:   protocolVersion20260728,
				headerMethod:    method,
				method:          method,
				isRequest:       true,
				expectsResponse: true,
				params:          modernMeta(protocolVersion20260728, caps),
			})
			require.NotNil(t, got.err, "method %q", method)
			require.Equal(t, errCodeMethodNotFound, got.err.Code)
			require.Equal(t, http.StatusNotFound, got.err.HTTPStatus)
		}
	})

	t.Run("undecodable _meta is invalid params", func(t *testing.T) {
		got := validateModernRequest(&requestDetails{
			headerVersion:   protocolVersion20260728,
			headerMethod:    "tools/list",
			method:          "tools/list",
			isRequest:       true,
			expectsResponse: true,
			params:          []byte(`{"_meta":123}`),
		})
		require.NotNil(t, got.err)
		require.Equal(t, errCodeInvalidParams, got.err.Code)
		require.Equal(t, http.StatusBadRequest, got.err.HTTPStatus)
	})

	t.Run("missing protocolVersion in _meta", func(t *testing.T) {
		got := validateModernRequest(&requestDetails{
			headerVersion:   protocolVersion20260728,
			headerMethod:    "tools/list",
			method:          "tools/list",
			isRequest:       true,
			expectsResponse: true,
			params:          modernMeta("", caps),
		})
		require.NotNil(t, got.err)
		require.Equal(t, errCodeInvalidParams, got.err.Code)
		require.Contains(t, got.err.Message, metaProtocolVersion)
	})

	t.Run("protocolVersion in _meta disagrees with header", func(t *testing.T) {
		got := validateModernRequest(&requestDetails{
			headerVersion:   protocolVersion20260728,
			headerMethod:    "tools/list",
			method:          "tools/list",
			isRequest:       true,
			expectsResponse: true,
			params:          modernMeta("2025-11-25", caps),
		})
		require.NotNil(t, got.err)
		require.Equal(t, errCodeHeaderMismatch, got.err.Code)
		require.Contains(t, got.err.Message, metaProtocolVersion)
	})

	t.Run("call without client capabilities is rejected", func(t *testing.T) {
		got := validateModernRequest(&requestDetails{
			headerVersion:   protocolVersion20260728,
			headerMethod:    "tools/list",
			method:          "tools/list",
			isRequest:       true,
			expectsResponse: true,
			params:          modernMeta(protocolVersion20260728, nil),
		})
		require.NotNil(t, got.err)
		require.Equal(t, errCodeMissingRequiredCapability, got.err.Code)
		require.Equal(t, map[string]any{"requiredCapabilities": []string{metaClientCapabilities}}, got.err.Data)
		require.Contains(t, got.err.Message, metaClientCapabilities)
	})

	t.Run("explicit null client capabilities is rejected", func(t *testing.T) {
		params := []byte(`{"_meta":{"` + metaProtocolVersion + `":"` + protocolVersion20260728 + `","` + metaClientCapabilities + `":null}}`)
		got := validateModernRequest(&requestDetails{
			headerVersion:   protocolVersion20260728,
			headerMethod:    "tools/list",
			method:          "tools/list",
			isRequest:       true,
			expectsResponse: true,
			params:          params,
		})
		require.NotNil(t, got.err)
		require.Equal(t, errCodeMissingRequiredCapability, got.err.Code)
		require.Equal(t, map[string]any{"requiredCapabilities": []string{metaClientCapabilities}}, got.err.Data)
		require.Contains(t, got.err.Message, metaClientCapabilities)
	})

	t.Run("notification does not require client capabilities", func(t *testing.T) {
		got := validateModernRequest(&requestDetails{
			headerVersion:   protocolVersion20260728,
			headerMethod:    "notifications/progress",
			method:          "notifications/progress",
			isRequest:       true,
			expectsResponse: false,
			params:          modernMeta(protocolVersion20260728, nil),
		})
		require.Nil(t, got.err)
		require.Equal(t, eraModern, got.era)
	})

	t.Run("id-less subscriptions/listen is rejected", func(t *testing.T) {
		got := validateModernRequest(&requestDetails{
			headerVersion:   protocolVersion20260728,
			headerMethod:    "subscriptions/listen",
			method:          "subscriptions/listen",
			isRequest:       true,
			expectsResponse: false,
			params:          modernMeta(protocolVersion20260728, nil),
		})
		require.NotNil(t, got.err)
		require.Equal(t, errCodeInvalidRequest, got.err.Code)
		require.Contains(t, got.err.Message, "subscriptions/listen requires a request id")
	})
}

// TestDetectClientEra_ModernEndToEnd exercises the full detectClientEra path
// for a representative modern call, asserting header and body are validated
// together.
func TestDetectClientEra_ModernEndToEnd(t *testing.T) {
	caps, err := json.Marshal(mcp.ClientCapabilities{})
	require.NoError(t, err)

	t.Run("valid modern server/discover call", func(t *testing.T) {
		r := newHTTPRequest(t, http.MethodPost, map[string]string{
			mcpProtocolVersionHeader: protocolVersion20260728,
			mcpMethodHeader:          "server/discover",
		})
		msg := newRequestMsg(t, "server/discover", "id", modernMeta(protocolVersion20260728, caps))
		got := detectClientEra(r, msg)
		require.Nil(t, got.err)
		require.Equal(t, eraModern, got.era)
	})

	t.Run("modern header but legacy-only method is rejected", func(t *testing.T) {
		r := newHTTPRequest(t, http.MethodPost, map[string]string{
			mcpProtocolVersionHeader: protocolVersion20260728,
			mcpMethodHeader:          "initialize",
		})
		msg := newRequestMsg(t, "initialize", "id", modernMeta(protocolVersion20260728, caps))
		got := detectClientEra(r, msg)
		require.NotNil(t, got.err)
		require.Equal(t, errCodeMethodNotFound, got.err.Code)
		require.Equal(t, http.StatusNotFound, got.err.HTTPStatus)
	})
}

// TestMethodTablesDisjoint guards against a method being simultaneously legacy-
// only and modern-only, which would make era detection self-contradictory.
func TestMethodTablesDisjoint(t *testing.T) {
	for m := range legacyOnlyMethods {
		_, both := modernOnlyMethods[m]
		require.False(t, both, "method %q cannot be both legacy-only and modern-only", m)
	}
}
