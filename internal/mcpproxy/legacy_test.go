// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/metrics"
	"github.com/envoyproxy/ai-gateway/internal/testing/testotel"
	"github.com/envoyproxy/ai-gateway/internal/tracing"
)

func TestServeGET_MissingSessionID(t *testing.T) {
	proxy := newTestMCPProxy()
	req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	rr := httptest.NewRecorder()

	proxy.serveGET(rr, req)

	require.Equal(t, http.StatusBadRequest, rr.Code)
	require.Contains(t, rr.Body.String(), "missing session ID")
}

func TestServeGET_InvalidSessionID(t *testing.T) {
	proxy := newTestMCPProxy()
	req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	req.Header.Set(sessionIDHeader, "invalid-session-id")
	rr := httptest.NewRecorder()

	proxy.serveGET(rr, req)

	require.Equal(t, http.StatusBadRequest, rr.Code)
	require.Contains(t, rr.Body.String(), "invalid session ID")
}

func TestServeGET_OK(t *testing.T) {
	proxy := newTestMCPProxy()
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	req := httptest.NewRequest(http.MethodPost, "/mcp", nil).WithContext(ctx)
	sessionID := secureID(t, proxy, "@@backend1:dGVzdC1zZXNzaW9u") // "test-session" base64 encoded.
	req.Header.Set(sessionIDHeader, sessionID)
	rr := httptest.NewRecorder()

	proxy.serveGET(rr, req)
	require.Equal(t, http.StatusAccepted, rr.Code)
}

func TestServerDELETE_MissingSessionID(t *testing.T) {
	proxy := newTestMCPProxy()
	req := httptest.NewRequest(http.MethodDelete, "/mcp", nil)
	rr := httptest.NewRecorder()

	proxy.serverDELETE(rr, req)

	require.Equal(t, http.StatusBadRequest, rr.Code)
	require.Contains(t, rr.Body.String(), "missing session ID")
}

func TestServerDELETE_InvalidSessionID(t *testing.T) {
	proxy := newTestMCPProxy()
	req := httptest.NewRequest(http.MethodDelete, "/mcp", nil)
	req.Header.Set(sessionIDHeader, "invalid-session-id")
	rr := httptest.NewRecorder()

	proxy.serverDELETE(rr, req)

	require.Equal(t, http.StatusBadRequest, rr.Code)
	require.Contains(t, rr.Body.String(), "invalid session ID")
}

func TestServeDELETE_OK(t *testing.T) {
	proxy := newTestMCPProxy()
	req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	sessionID := secureID(t, proxy, "@@backend1:dGVzdC1zZXNzaW9u") // "test-session" base64 encoded.
	req.Header.Set(sessionIDHeader, sessionID)
	rr := httptest.NewRecorder()
	proxy.serverDELETE(rr, req)

	require.Equal(t, http.StatusOK, rr.Code)
}

func TestServePOST_InvalidSessionID(t *testing.T) {
	proxy := newTestMCPProxy()
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","method":"tools/call","params":{"name":"test-tool"},"id":"1"}`))
	req.Header.Set(sessionIDHeader, "invalid-session-id")
	rr := httptest.NewRecorder()
	proxy.servePOST(rr, req)
	require.Equal(t, http.StatusBadRequest, rr.Code)
	require.Contains(t, rr.Body.String(), "invalid session ID")
}

func TestServePOST_MissingSessionID(t *testing.T) {
	proxy := newTestMCPProxy()
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","method":"tools/call","params":{"name":"test-tool"},"id":"1"}`))
	rr := httptest.NewRecorder()
	proxy.servePOST(rr, req)
	require.Equal(t, http.StatusBadRequest, rr.Code)
	require.Contains(t, rr.Body.String(), "missing session ID")
}

func TestServePOST_InitializeRequest(t *testing.T) {
	// Create a test server to simulate the mcp backend listener.
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hasSessionID := r.Header.Get(sessionIDHeader) != ""
		backend := r.Header.Get(internalapi.MCPBackendHeader)

		// simulate an initialize failure for the second backend.
		if backend == "backend2" {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("simulated backend error"))
			return
		}

		if !hasSessionID { // Call to initialize.
			w.Header().Set(sessionIDHeader, "test-session-123")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(validInitializeResponse))
		} else { // Call to notifications/initialized.
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	t.Cleanup(testServer.Close)

	mr := sdkmetric.NewManualReader()
	proxy := newTestMCPProxyWithOTEL(mr, noopTracer)
	proxy.backendListenerAddr = testServer.URL

	// Create initialize request.
	id, err := jsonrpc.MakeID("test-1")
	require.NoError(t, err)
	initReq := &jsonrpc.Request{
		Method: "initialize",
		ID:     id,
		Params: []byte(`{
    "protocolVersion": "2024-11-05",
    "capabilities": {
      "roots": {
        "listChanged": true
      },
      "sampling": {},
      "elicitation": {}
    },
    "clientInfo": {
      "name": "ExampleClient",
      "title": "Example Client Display Name",
      "version": "1.0.0"
    }
  }`),
	}
	body, err := jsonrpc.EncodeMessage(initReq)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	// This header is used to establish MCP session with the backends associated with the route.
	// It is set by the frontend listeners based on the selected route.
	req.Header.Set(internalapi.MCPRouteHeader, "test-route")
	rr := httptest.NewRecorder()

	proxy.servePOST(rr, req)

	if rr.Code != http.StatusOK {
		t.Logf("Response body: %s", rr.Body.String())
	}
	require.Equal(t, http.StatusOK, rr.Code)
	require.Equal(t, "application/json", rr.Header().Get("Content-Type"))
	require.NotEmpty(t, rr.Header().Get(sessionIDHeader))

	decrypted, err := proxy.sessionCrypto.Decrypt(rr.Header().Get(sessionIDHeader))
	require.NoError(t, err)
	perBackendSessions, _, _, err := clientToGatewaySessionID(decrypted).backendSessionIDs()
	require.NoError(t, err)
	require.ElementsMatch(t, []filterapi.MCPBackendName{"backend1"}, slices.Collect(maps.Keys(perBackendSessions)))

	// backend1 is the only backend that successfully initialized.
	count, sum := testotel.GetHistogramValues(t, mr, "mcp.initialization.duration", attribute.NewSet(
		attribute.String("mcp.backend", "backend1"),
	))
	require.Equal(t, 1, int(count)) // nolint: gosec
	require.Greater(t, sum, 0.0)

	capaCount := testotel.GetCounterValue(t, mr, "mcp.capabilities.negotiated", attribute.NewSet(
		attribute.String("mcp.backend", "backend1"),
		attribute.String("capability.type", "tools"),
		attribute.String("capability.side", "server")))
	require.Equal(t, 1, int(capaCount))

	capaCount = testotel.GetCounterValue(t, mr, "mcp.capabilities.negotiated", attribute.NewSet(
		attribute.String("capability.type", "roots"),
		attribute.String("capability.side", "client")))
	require.Equal(t, 1, int(capaCount))
}

// TestServePOST_InitializeRequest_NegotiatesProtocolVersion verifies that the gateway
// returns max(protocolVersion20250618, min(clientVersion, min(backends))) end-to-end.
func TestServePOST_InitializeRequest_NegotiatesProtocolVersion(t *testing.T) {
	tests := []struct {
		name           string
		clientVersion  string
		backendVersion string
		wantVersion    string
	}{
		{
			name:           "backend newer than client returns client version",
			clientVersion:  protocolVersion20250618,
			backendVersion: protocolVersion20260728,
			wantVersion:    protocolVersion20250618,
		},
		{
			name:           "backend older than client returns backend version",
			clientVersion:  protocolVersion20260728,
			backendVersion: protocolVersion20250618,
			wantVersion:    protocolVersion20250618,
		},
		{
			name:           "backend and client same version",
			clientVersion:  "2025-11-05",
			backendVersion: "2025-11-05",
			wantVersion:    "2025-11-05",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			initResponse := fmt.Sprintf(`{
"jsonrpc": "2.0",
"id": 1,
"result": {
"protocolVersion": %q,
"capabilities": {"tools": {"listChanged": true}},
"serverInfo": {"name": "TestServer", "version": "1.0.0"}
}
}`, tc.backendVersion)

			testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get(sessionIDHeader) == "" {
					w.Header().Set(sessionIDHeader, "test-session-456")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(initResponse))
				} else {
					w.WriteHeader(http.StatusAccepted)
				}
			}))
			t.Cleanup(testServer.Close)

			proxy := newTestMCPProxy()
			proxy.backendListenerAddr = testServer.URL

			id, err := jsonrpc.MakeID("test-1")
			require.NoError(t, err)
			initReq := &jsonrpc.Request{
				Method: "initialize",
				ID:     id,
				Params: fmt.Appendf(nil, `{"protocolVersion": %q, "capabilities": {}, "clientInfo": {"name": "Test", "version": "1.0.0"}}`, tc.clientVersion),
			}
			body, err := jsonrpc.EncodeMessage(initReq)
			require.NoError(t, err)

			req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(internalapi.MCPRouteHeader, "test-route")
			rr := httptest.NewRecorder()

			proxy.servePOST(rr, req)

			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

			// Verify the negotiated protocol version appears in the response body.
			responseBody := rr.Body.String()
			require.Contains(t, responseBody, fmt.Sprintf(`"protocolVersion":%q`, tc.wantVersion))
		})
	}
}

// TestServePOST_InitializeRequest_BackendSelectorDenied verifies that a backendSelector denying
// every route backend is treated as an authorization decision (403), not a system failure (500).
func TestServePOST_InitializeRequest_BackendSelectorDenied(t *testing.T) {
	proxy := newTestMCPProxy()
	proxy.routes["test-route"].backendSelector = mustCompileBackendSelector(t, &filterapi.MCPRouteAuthorization{
		DefaultAction: filterapi.AuthorizationActionDeny,
	})

	id, err := jsonrpc.MakeID("test-1")
	require.NoError(t, err)
	initReq := &jsonrpc.Request{Method: "initialize", ID: id, Params: []byte(`{"protocolVersion": "2024-11-05"}`)}
	body, err := jsonrpc.EncodeMessage(initReq)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(internalapi.MCPRouteHeader, "test-route")
	rr := httptest.NewRecorder()

	proxy.servePOST(rr, req)

	require.Equal(t, http.StatusForbidden, rr.Code)
}

// TestServePOST_JSONRPCRequest tests various jsonrpc.Request body, not jsonrpc.Response.

func TestServePOST_JSONRPCRequest(t *testing.T) {
	tests := []struct {
		name             string
		method           string
		upstreamResponse string
		// expected HTTP status code from the proxy.
		expStatusCode int
		// expected body substring on non-200 status code, i.e. when expStatusCode != 200.
		expBodyOnNonOKStatus string
		params               any
		validate             func(*testing.T, []byte)
		// noRouteHeader omits both the route header and the session ID, modelling a request that
		// did not go through the Gateway's frontend HTTPRoute.
		noRouteHeader bool
	}{
		{
			method:               "unknown-method",
			params:               &mcp.ListToolsParams{},
			expStatusCode:        400,
			expBodyOnNonOKStatus: `unsupported method: unknown-method`,
		},
		{
			method:        "notifications/cancelled",
			params:        &mcp.ListToolsParams{},
			expStatusCode: 202,
		},
		{
			name:          "initialize invalid param",
			method:        "initialize",
			params:        "invalid-param",
			expStatusCode: 400,
		},
		{
			name:          "initialize without route header",
			method:        "initialize",
			params:        &mcp.InitializeParams{},
			expStatusCode: 500,
			noRouteHeader: true,
		},
		{
			method:           "tools/list",
			upstreamResponse: `{"jsonrpc":"2.0","id":"1","result":{"tools":[{"name":"my-tool"},{"name":"test-tool"}]}}`,
			params:           &mcp.ListToolsParams{},
			expStatusCode:    200,
			validate: func(t *testing.T, raw []byte) {
				var result mcp.ListToolsResult
				require.NoError(t, json.Unmarshal(raw, &result))
				require.Len(t, result.Tools, 1)
				require.Equal(t, "backend1__test-tool", result.Tools[0].Name)
			},
		},
		{
			method:           "notifications/roots/list_changed",
			upstreamResponse: `{"jsonrpc":"2.0","id":"1","result":{}}`,
			params:           &mcp.RootsListChangedParams{},
			expStatusCode:    202,
		},
		{
			name:          "notifications/roots/list_changed invalid param",
			method:        "notifications/roots/list_changed",
			params:        "invalid-param",
			expStatusCode: 400,
		},
		{
			method:           "prompts/list",
			upstreamResponse: `{"jsonrpc":"2.0","id":"1","result":{"prompts":[{"name":"my-prompt"}]}}`,
			params:           &mcp.ListPromptsParams{},
			expStatusCode:    200,
			validate: func(t *testing.T, raw []byte) {
				var result mcp.ListPromptsResult
				require.NoError(t, json.Unmarshal(raw, &result))
				require.Len(t, result.Prompts, 1)
				require.Equal(t, "backend1__my-prompt", result.Prompts[0].Name)
			},
		},
		{
			name:          "prompts/list invalid param type",
			method:        "prompts/list",
			params:        "invalid",
			expStatusCode: 400,
		},
		{
			method:           "resources/list",
			upstreamResponse: `{"jsonrpc":"2.0","id":"1","result":{"resources":[{"name":"my-resource"}]}}`,
			params:           &mcp.ListResourcesParams{},
			expStatusCode:    200,
			validate: func(t *testing.T, raw []byte) {
				var result mcp.ListResourcesResult
				require.NoError(t, json.Unmarshal(raw, &result))
				require.Len(t, result.Resources, 1)
				require.Equal(t, "backend1__my-resource", result.Resources[0].Name)
			},
		},
		{
			method:           "resources/templates/list",
			upstreamResponse: `{"jsonrpc":"2.0","id":"1","result":{"resourceTemplates":[{"name":"my-template"}]}}`,
			params:           &mcp.ListResourceTemplatesParams{},
			expStatusCode:    200,
			validate: func(t *testing.T, raw []byte) {
				var result mcp.ListResourceTemplatesResult
				require.NoError(t, json.Unmarshal(raw, &result))
				require.Len(t, result.ResourceTemplates, 1)
				require.Equal(t, "backend1__my-template", result.ResourceTemplates[0].Name)
			},
		},
		{
			method:           "completion/complete",
			upstreamResponse: `{"jsonrpc":"2.0","id":"1","result":{"completion": {"values":["completed text"]}}}`,
			expStatusCode:    200,
			params: &mcp.CompleteParams{
				Ref: &mcp.CompleteReference{Name: "backend1__my-completion", Type: "ref/prompt"},
			},
			validate: func(t *testing.T, raw []byte) {
				var result mcp.CompleteResult
				require.NoError(t, json.Unmarshal(raw, &result))
				fmt.Printf("Completion result: %+v\n", result)
				require.Len(t, result.Completion.Values, 1)
				require.Equal(t, "completed text", result.Completion.Values[0])
			},
		},
		{
			name:          "completion/complete invalid param type",
			method:        "completion/complete",
			expStatusCode: 400,
			// Invalid mismatched type.
			params:               "aaaaaaaaaaaa",
			expBodyOnNonOKStatus: `invalid params`,
		},
		{
			method:           "notifications/progress",
			upstreamResponse: `{"jsonrpc":"2.0","id":"1","result":{"completion": {"values":["completed text"]}}}`,
			expStatusCode:    200,
			params:           &mcp.ProgressNotificationParams{ProgressToken: "1234__i__backend1"},
		},
		{
			name:                 "notifications/progress invalid param",
			method:               "notifications/progress",
			expStatusCode:        400,
			params:               "aaaaaaaa",
			expBodyOnNonOKStatus: `invalid params`,
		},
		{
			name:                 "notifications/progress invalid token",
			method:               "notifications/progress",
			expStatusCode:        400,
			params:               &mcp.ProgressNotificationParams{ProgressToken: "invalid-token"},
			expBodyOnNonOKStatus: `invalid progressToken invalid-token`,
		},
		{
			method:        "notifications/initialized",
			expStatusCode: 202,
			params:        &mcp.InitializeParams{},
		},
		{
			method:        "logging/setLevel",
			expStatusCode: 200,
			params:        &mcp.SetLoggingLevelParams{Level: "debug"},
		},
		{
			name:                 "logging/setLevel invalid param",
			method:               "logging/setLevel",
			expStatusCode:        400,
			params:               "invalid-param",
			expBodyOnNonOKStatus: `invalid set logging level params`,
		},
		{
			method:           "resources/subscribe",
			expStatusCode:    200,
			upstreamResponse: `{"jsonrpc":"2.0","id":"1","result":{"subscriptionId":"sub-1234"}}`,
			params:           &mcp.SubscribeParams{URI: "backend1+file://my-resource"},
		},
		{
			name:                 "resources/subscribe invalid param",
			method:               "resources/subscribe",
			expStatusCode:        400,
			params:               &mcp.SubscribeParams{URI: "file://my-resource"},
			expBodyOnNonOKStatus: `invalid resource URI: file://my-resource`,
		},
		{
			method:           "resources/unsubscribe",
			expStatusCode:    200,
			upstreamResponse: `{"jsonrpc":"2.0","id":"1","result":{"subscriptionId":"sub-1234"}}`,
			params:           &mcp.UnsubscribeParams{URI: "backend1+file://my-resource"},
		},
		{
			name:                 "resources/unsubscribe invalid param",
			method:               "resources/unsubscribe",
			expStatusCode:        400,
			params:               &mcp.UnsubscribeParams{URI: "file://my-resource"},
			expBodyOnNonOKStatus: `invalid resource URI: file://my-resource`,
		},
		{
			method:           "resources/read",
			params:           &mcp.ReadResourceParams{URI: "backend1+file://my-resource"},
			upstreamResponse: `{"jsonrpc":"2.0","id":"1","result":{"contents":[{"uri":"file://my-resource"}]}}`,
			expStatusCode:    200,
			validate: func(t *testing.T, raw []byte) {
				var result mcp.ReadResourceResult
				require.NoError(t, json.Unmarshal(raw, &result))
				require.Len(t, result.Contents, 1)
				require.Equal(t, "backend1+file://my-resource", result.Contents[0].URI)
			},
		},
		{
			name:                 "resources/read invalid param",
			method:               "resources/read",
			expStatusCode:        400,
			params:               &mcp.ReadResourceParams{URI: "file://my-resource"},
			expBodyOnNonOKStatus: `invalid resource URI: file://my-resource`,
		},
	}

	for _, tt := range tests {
		t.Run(cmp.Or(tt.name, tt.method), func(t *testing.T) {
			// Mock backend server.
			backendServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(tt.upstreamResponse))
			}))
			t.Cleanup(backendServer.Close)

			proxy := newTestMCPProxy()
			proxy.backendListenerAddr = backendServer.URL

			// Create a session with the test tool route.
			sessionID := secureID(t, proxy, "test-route@@backend1:dGVzdC1zZXNzaW9u") // "test-session" base64 encoded.

			// Create tools/call request.
			id, err := jsonrpc.MakeID("1")
			require.NoError(t, err)
			paramsData, err := json.Marshal(tt.params)
			require.NoError(t, err)
			toolReq := &jsonrpc.Request{
				Method: tt.method,
				ID:     id,
				Params: paramsData,
			}
			body, err := jsonrpc.EncodeMessage(toolReq)
			require.NoError(t, err)

			req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			if !tt.noRouteHeader {
				req.Header.Set(internalapi.MCPRouteHeader, "test-route")
				req.Header.Set(sessionIDHeader, sessionID)
			}
			rr := httptest.NewRecorder()

			proxy.servePOST(rr, req)
			require.NoError(t, err)
			require.Equal(t, tt.expStatusCode, rr.Code, rr.Body.String())
			if tt.expStatusCode != 200 {
				require.Contains(t, rr.Body.String(), tt.expBodyOnNonOKStatus)
				return
			}

			var resp *jsonrpc.Response
			if rr.Header().Get("content-type") != "text/event-stream" {
				// Regular JSON response.
				var msg jsonrpc.Message
				msg, err = jsonrpc.DecodeMessage(rr.Body.Bytes())
				require.NoError(t, err)
				var ok bool
				resp, ok = msg.(*jsonrpc.Response)
				require.True(t, ok)
			} else {
				p := newSSEEventParser(rr.Body, "backend1")
				var event *sseEvent
				event, err = p.next()
				require.NoError(t, err)
				require.Len(t, event.messages, 1)
				var ok bool
				resp, ok = event.messages[0].(*jsonrpc.Response)
				require.True(t, ok)
			}
			if tt.validate != nil {
				tt.validate(t, resp.Result)
			}
		})
	}
}

// TestServePOST_ToolsCallRequest_CrossRouteSessionReuse verifies that a session created on an
// OAuth-protected route cannot be resumed through another route on the same Gateway. Otherwise the
// protected route's per-tool JWT rules would be evaluated against a bearer token that was never
// verified by Envoy (the other route has no securityPolicy.oauth), so a caller could forge claims.
func TestServePOST_ToolsCallRequest_CrossRouteSessionReuse(t *testing.T) {
	// Claims carrying the elevated scope, as the gateway would render them for a token verified on
	// the protected route. The proxy only trusts the claims header on routes with VerifiedJWT.
	claims := verifiedJWTClaims(jwt.MapClaims{"sub": "alice", "scope": "admin"})

	compiledAuth, err := compileAuthorization(&filterapi.MCPRouteAuthorization{
		DefaultAction: filterapi.AuthorizationActionDeny,
		// The protected route has securityPolicy.oauth configured.
		VerifiedJWT: true,
		Rules: []filterapi.MCPRouteAuthorizationRule{{
			Action: filterapi.AuthorizationActionAllow,
			Source: &filterapi.MCPAuthorizationSource{JWT: filterapi.JWTSource{Scopes: []string{"admin"}}},
			Target: &filterapi.MCPAuthorizationTarget{Tools: []filterapi.ToolCall{{Backend: "backend1", Tool: "admin-tool"}}},
		}},
	})
	require.NoError(t, err)

	tests := []struct {
		name       string
		route      string
		wantStatus int
	}{
		// The advisory's PoC: resume the protected session through the unprotected route.
		{name: "through other route", route: "open-route", wantStatus: http.StatusBadRequest},
		// Control: the same request through the protected route reaches the backend. In a real
		// deployment the claims header is only ever set by the gateway from a verified token.
		{name: "through original route", route: "protected-route", wantStatus: http.StatusOK},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var backendCalled bool
			backendServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				backendCalled = true
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"1","result":"success"}`))
			}))
			t.Cleanup(backendServer.Close)

			proxy := newTestMCPProxy()
			proxy.backendListenerAddr = backendServer.URL
			proxy.routes = map[filterapi.MCPRouteName]*mcpProxyConfigRoute{
				"protected-route": {
					backends:      map[filterapi.MCPBackendName]filterapi.MCPBackend{"backend1": {Name: "backend1"}},
					authorization: compiledAuth,
				},
				"open-route": {
					backends: map[filterapi.MCPBackendName]filterapi.MCPBackend{"backend1": {Name: "backend1"}},
				},
			}

			// Session legitimately created by "alice" on the protected route.
			sessionID := secureID(t, proxy, "protected-route@alice@backend1:dGVzdC1zZXNzaW9u") // "test-session" base64 encoded.

			id, err := jsonrpc.MakeID("1")
			require.NoError(t, err)
			paramsData, err := json.Marshal(&mcp.CallToolParams{Name: "backend1__admin-tool"})
			require.NoError(t, err)
			body, err := jsonrpc.EncodeMessage(&jsonrpc.Request{Method: "tools/call", ID: id, Params: paramsData})
			require.NoError(t, err)

			req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(internalapi.MCPRouteHeader, tt.route)
			req.Header.Set(internalapi.MCPSubjectHeader, "alice")
			req.Header.Set(internalapi.MCPJWTClaimsHeader, claims)
			req.Header.Set(sessionIDHeader, sessionID)
			rr := httptest.NewRecorder()

			proxy.servePOST(rr, req)

			require.Equal(t, tt.wantStatus, rr.Code, rr.Body.String())
			require.Equal(t, tt.wantStatus == http.StatusOK, backendCalled)
			if tt.wantStatus != http.StatusOK {
				require.Contains(t, rr.Body.String(), errSessionRouteMismatch.Error())
			}
		})
	}
}

func TestServePOST_ToolsCallRequest(t *testing.T) {
	tests := []struct {
		name        string
		route       string
		tool        string
		wantBackend string
		wantStatus  int
	}{
		{name: "backend1", route: "test-route", tool: "backend1__test-tool", wantBackend: "backend1", wantStatus: http.StatusOK},
		{name: "backend2", route: "test-route", tool: "backend2__test-tool", wantBackend: "backend2", wantStatus: http.StatusOK},
		{name: "backend3", route: "test-route-another", tool: "backend3__test-tool", wantBackend: "backend3", wantStatus: http.StatusOK},
		{name: "test-route-another", route: "test-route-another", tool: "unknown__test-tool", wantBackend: "unknown", wantStatus: http.StatusNotFound},
		{name: "backend1-not-whitelisted", route: "test-route", tool: "backend1__custom-tool", wantBackend: "backend1", wantStatus: http.StatusBadRequest},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Mock backend server.
			backendServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// Validate that all metadata headers are set.
				require.Equal(t, tt.wantBackend, r.Header.Get(internalapi.MCPBackendHeader))
				require.Equal(t, "tools/call", r.Header.Get(internalapi.MCPMetadataHeaderMethod))
				require.Equal(t, tt.tool, r.Header.Get(internalapi.MCPMetadataHeaderRequestID))
				// The headers a tools/call populates. Resource-scoped headers are asserted in the
				// resources/read and resources/subscribe tests instead, since a tools/call leaves them unset.
				for _, h := range []string{
					internalapi.MCPBackendHeader,
					internalapi.MCPRouteHeader,
					sessionIDHeader,
					internalapi.MCPMetadataHeaderMethod,
					internalapi.MCPMetadataHeaderRequestID,
					internalapi.MCPMetadataHeaderToolName,
				} {
					require.NotEmpty(t, r.Header.Get(h))
				}

				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"1","result":"success"}`))
			}))
			t.Cleanup(backendServer.Close)

			mr := sdkmetric.NewManualReader()
			proxy := newTestMCPProxyWithOTEL(mr, noopTracer)
			proxy.backendListenerAddr = backendServer.URL

			// Create a session with the test tool route.
			sessionID := secureID(t, proxy, tt.route+"@@"+tt.wantBackend+":dGVzdC1zZXNzaW9u") // "test-session" base64 encoded.

			// Create tools/call request.
			id, err := jsonrpc.MakeID(tt.tool)
			require.NoError(t, err)
			params := &mcp.CallToolParams{Name: tt.tool}
			paramsData, err := json.Marshal(params)
			require.NoError(t, err)
			toolReq := &jsonrpc.Request{
				Method: "tools/call",
				ID:     id,
				Params: paramsData,
			}
			body, err := jsonrpc.EncodeMessage(toolReq)
			require.NoError(t, err)

			req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			// This header is used to establish MCP session with the backends associated with the route.
			// It is set by the frontend listeners based on the selected route.
			req.Header.Set(internalapi.MCPRouteHeader, tt.route)
			req.Header.Set(sessionIDHeader, sessionID)
			rr := httptest.NewRecorder()

			proxy.servePOST(rr, req)

			require.Equal(t, tt.wantStatus, rr.Code)

			var countAttrs, durationAttrs attribute.Set
			if tt.wantStatus == http.StatusOK {
				countAttrs = attribute.NewSet(
					attribute.String("mcp.backend", tt.wantBackend),
					attribute.String("mcp.method.name", "tools/call"),
					attribute.String("status", "success"),
				)
				durationAttrs = attribute.NewSet(
					attribute.String("mcp.backend", tt.wantBackend),
				)
			} else {
				countAttrs = attribute.NewSet(
					attribute.String("mcp.backend", tt.wantBackend),
					attribute.String("mcp.method.name", "tools/call"),
					attribute.String("status", "error"),
				)
				durationAttrs = attribute.NewSet(
					attribute.String("mcp.backend", tt.wantBackend),
					attribute.String("error.type", string(metrics.MCPErrorInvalidParam)),
				)
			}

			methodCount := testotel.GetCounterValue(t, mr, "mcp.method.count", countAttrs)
			require.Equal(t, 1, int(methodCount))

			count, sum := testotel.GetHistogramValues(t, mr, "mcp.request.duration", durationAttrs)
			require.Equal(t, 1, int(count)) // nolint: gosec
			require.Greater(t, sum, 0.0)
		})
	}
}

func TestServePOST_UnsupportedMethod(t *testing.T) {
	mr := sdkmetric.NewManualReader()
	proxy := newTestMCPProxyWithOTEL(mr, noopTracer)
	t.Cleanup(func() {
		if err := mr.Shutdown(t.Context()); err != nil {
			t.Logf("failed to shutdown manual reader: %v", err)
		}
	})

	// Create request with unsupported method.
	id, err := jsonrpc.MakeID("test-1")
	require.NoError(t, err)
	req := &jsonrpc.Request{
		Method: "unsupported/method",
		ID:     id,
	}
	body, err := jsonrpc.EncodeMessage(req)
	require.NoError(t, err)

	httpReq := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
	httpReq.Header.Set(internalapi.MCPRouteHeader, "test-route")
	httpReq.Header.Set(sessionIDHeader, secureID(t, proxy, "test-route@@backend1:dGVzdC1zZXNzaW9u")) // "test-session" base64 encoded.
	rr := httptest.NewRecorder()

	proxy.servePOST(rr, httpReq)

	require.Equal(t, http.StatusBadRequest, rr.Code)
	require.Contains(t, rr.Body.String(), "unsupported method")

	methodCount := testotel.GetCounterValue(t, mr, "mcp.method.count", attribute.NewSet(
		attribute.String("mcp.method.name", "unsupported/method"),
		attribute.String("status", "error")))
	require.Equal(t, 1, int(methodCount))

	count, sum := testotel.GetHistogramValues(t, mr, "mcp.request.duration", attribute.NewSet(
		attribute.String("error.type", "unsupported_method")))
	require.Equal(t, 1, int(count)) // nolint: gosec
	require.Greater(t, sum, 0.0)
}

func TestHandleToolCallRequest_UnknownBackend(t *testing.T) {
	proxy := newTestMCPProxy()
	s := &session{
		reqCtx:             proxy,
		perBackendSessions: map[filterapi.MCPBackendName]*compositeSessionEntry{},
	}

	params := &mcp.CallToolParams{Name: "unknown-backend__unknown-tool"}
	httpReq := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	rr := httptest.NewRecorder()

	_, err := proxy.handleToolCallRequest(t.Context(), s, rr, &jsonrpc.Request{}, params, nil, httpReq)
	require.Error(t, err)

	require.Equal(t, http.StatusNotFound, rr.Code)
	require.Contains(t, rr.Body.String(), "unknown backend unknown-backend")
}

// TestHandleToolCallRequest_NoSession covers a backend that is configured on the route
// (getBackendForRoute succeeds) but has no session in this particular session (e.g.
// excluded by backendSelector). This should be 403 instead of 400 or other error codes.

func TestHandleToolCallRequest_NoSession(t *testing.T) {
	proxy := newTestMCPProxy()
	s := &session{
		reqCtx:             proxy,
		perBackendSessions: map[filterapi.MCPBackendName]*compositeSessionEntry{"backend1": {sessionID: "test-session"}},
		route:              "test-route",
	}

	params := &mcp.CallToolParams{Name: "backend2__some-tool"}
	httpReq := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	rr := httptest.NewRecorder()

	_, err := proxy.handleToolCallRequest(t.Context(), s, rr, &jsonrpc.Request{}, params, nil, httpReq)
	require.ErrorIs(t, err, errSessionNotFound)

	require.Equal(t, http.StatusForbidden, rr.Code)
	require.Contains(t, rr.Body.String(), "no MCP session found for backend backend2")
}

func TestHandleToolCallRequest_InsufficientScope(t *testing.T) {
	makeToken := func(scopes ...string) string {
		token := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{"scope": scopes})
		signed, err := token.SignedString(jwt.UnsafeAllowNoneSignatureType)
		require.NoError(t, err)
		return signed
	}

	auth, err := compileAuthorization(&filterapi.MCPRouteAuthorization{
		DefaultAction: "Deny",
		Rules: []filterapi.MCPRouteAuthorizationRule{{
			Action: "Allow",
			Source: &filterapi.MCPAuthorizationSource{
				JWT: filterapi.JWTSource{Scopes: []string{"read", "write"}},
			},
			Target: &filterapi.MCPAuthorizationTarget{
				Tools: []filterapi.ToolCall{{Backend: "backend1", Tool: "test-tool"}},
			},
		}},
	})
	require.NoError(t, err)

	newDeniedCall := func(prm *filterapi.MCPRouteOAuthProtectedResourceMetadata) (*httptest.ResponseRecorder, error) {
		proxy := newTestMCPProxy()
		route := proxy.routes["test-route"]
		route.authorization = auth
		route.prm = prm
		s := &session{
			reqCtx: proxy,
			perBackendSessions: map[filterapi.MCPBackendName]*compositeSessionEntry{
				"backend1": {sessionID: "test-session"},
			},
			route: "test-route",
		}
		httpReq := httptest.NewRequest(http.MethodPost, "http://api.example.com:8443/mcp", nil)
		httpReq.Host = "api.example.com:8443"
		httpReq.Header.Set("x-forwarded-proto", "https")
		httpReq.Header.Set("Authorization", "Bearer "+makeToken("read"))
		rr := httptest.NewRecorder()
		_, callErr := proxy.handleToolCallRequest(t.Context(), s, rr, &jsonrpc.Request{Method: "tools/call"},
			&mcp.CallToolParams{Name: "backend1__test-tool"}, nil, httpReq)
		return rr, callErr
	}

	t.Run("derived resource metadata is included when OAuth is configured", func(t *testing.T) {
		rr, err := newDeniedCall(&filterapi.MCPRouteOAuthProtectedResourceMetadata{Issuer: "https://auth.example.com"})
		require.ErrorContains(t, err, "authorization failed")
		require.Equal(t, http.StatusForbidden, rr.Code)
		require.Equal(t,
			`Bearer error="insufficient_scope", scope="read write", resource_metadata="https://api.example.com:8443/.well-known/oauth-protected-resource/mcp", error_description="The token is missing required scopes"`,
			rr.Header().Get("WWW-Authenticate"),
		)
	})

	t.Run("resource metadata is omitted when OAuth is not configured", func(t *testing.T) {
		rr, err := newDeniedCall(nil)
		require.ErrorContains(t, err, "authorization failed")
		require.Equal(t, http.StatusForbidden, rr.Code)
		require.Equal(t,
			`Bearer error="insufficient_scope", scope="read write", error_description="The token is missing required scopes"`,
			rr.Header().Get("WWW-Authenticate"),
		)
	})
}

func TestHandleToolCallRequest_BackendError(t *testing.T) {
	// Mock backend server that returns error.
	backendServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("backend error"))
	}))
	t.Cleanup(backendServer.Close)

	proxy := newTestMCPProxy()
	proxy.backendListenerAddr = backendServer.URL
	s := &session{
		reqCtx: proxy,
		perBackendSessions: map[filterapi.MCPBackendName]*compositeSessionEntry{
			"backend1": {
				sessionID: "test-session",
			},
		},
		route: "test-route",
	}

	params := &mcp.CallToolParams{Name: "backend1__test-tool"}
	httpReq := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	rr := httptest.NewRecorder()

	_, err := proxy.handleToolCallRequest(t.Context(), s, rr, &jsonrpc.Request{}, params, nil, httpReq)
	require.Error(t, err)

	require.Equal(t, http.StatusInternalServerError, rr.Code)
	require.Contains(t, rr.Body.String(), "call to backend1 failed with status code 500, body=backend error")
}

func TestHandleToolCallRequest_InvalidToolName(t *testing.T) {
	// Mock backend server that returns a JSON-RPC error saying the tool doesn't exist
	backendServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Read the request to extract the ID
		body, _ := io.ReadAll(r.Body)
		req, _ := jsonrpc.DecodeMessage(body)
		reqMsg := req.(*jsonrpc.Request)

		// Return a JSON-RPC error response indicating tool not found
		resp := &jsonrpc.Response{
			ID: reqMsg.ID,
			Error: &jsonrpc.Error{
				Code:    jsonrpc.CodeMethodNotFound,
				Message: "unknown tool \"unknown_tool\"",
			},
		}
		respBody, _ := jsonrpc.EncodeMessage(resp)

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(respBody)
	}))
	t.Cleanup(backendServer.Close)

	reqCtx := newTestMCPProxy()
	reqCtx.backendListenerAddr = backendServer.URL

	// Add "unknown_tool" to the allowed list for backend1
	// This simulates a tool being in the config but not actually on the MCP server
	reqCtx.routes["test-route"].toolSelectors["backend1"].include["unknown_tool"] = struct{}{}

	s := &session{
		reqCtx: reqCtx,
		perBackendSessions: map[filterapi.MCPBackendName]*compositeSessionEntry{
			"backend1": {
				sessionID: "test-session",
			},
		},
		route: "test-route",
	}

	// Use a tool that is in the allowed list (unknown_tool is in backend1's selector)
	// but doesn't actually exist on the MCP server
	params := &mcp.CallToolParams{Name: "backend1__unknown_tool"}
	httpReq := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	rr := httptest.NewRecorder()

	id := mustJSONRPCRequestID()
	req := &jsonrpc.Request{ID: id, Method: "tools/call"}

	_, err := reqCtx.handleToolCallRequest(t.Context(), s, rr, req, params, nil, httpReq)
	// JSON-RPC errors are application-level errors that should be returned for proper metrics tracking,
	// but they're not treated as span exceptions since the protocol worked correctly.
	require.Error(t, err)

	// Verify it's a JSON-RPC error
	var jsonrpcErr *jsonrpc.Error
	require.ErrorAs(t, err, &jsonrpcErr)
	require.Contains(t, err.Error(), "unknown tool")

	// Response should be written with the JSON-RPC error
	require.Equal(t, http.StatusOK, rr.Code)
	require.Contains(t, rr.Body.String(), "unknown tool")
}

func TestHandleToolCallRequest_ToolResultWithIsError(t *testing.T) {
	// Mock backend server that returns a successful JSON-RPC response, but the tool result has isError: true.
	backendServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Read the request to extract the ID
		body, _ := io.ReadAll(r.Body)
		req, _ := jsonrpc.DecodeMessage(body)
		reqMsg := req.(*jsonrpc.Request)

		// Create a CallToolResult with IsError: true
		toolResult := mcp.CallToolResult{
			IsError: true,
			Content: []mcp.Content{
				&mcp.TextContent{Text: "missing required parameter: owner"},
			},
		}
		resultJSON, _ := json.Marshal(toolResult)

		// Return a successful JSON-RPC response with the error tool result
		resp := &jsonrpc.Response{
			ID:     reqMsg.ID,
			Result: resultJSON,
		}
		respBody, _ := jsonrpc.EncodeMessage(resp)

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(respBody)
	}))
	t.Cleanup(backendServer.Close)

	proxy := newTestMCPProxy()
	proxy.backendListenerAddr = backendServer.URL
	s := &session{
		reqCtx: proxy,
		perBackendSessions: map[filterapi.MCPBackendName]*compositeSessionEntry{
			"backend1": {
				sessionID: "test-session",
			},
		},
		route: "test-route",
	}

	params := &mcp.CallToolParams{Name: "backend1__test-tool"}
	httpReq := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	rr := httptest.NewRecorder()

	id := mustJSONRPCRequestID()
	req := &jsonrpc.Request{ID: id, Method: "tools/call"}

	_, err := proxy.handleToolCallRequest(t.Context(), s, rr, req, params, nil, httpReq)
	// isError: true means the tool executed successfully but returned an error result.
	// An error is returned for proper metrics tracking, but it's treated as an application-level
	// error (not a span exception) since the protocol worked correctly and the LLM needs to see these errors.
	require.Error(t, err)

	// Verify it's a structured errToolCall with the expected details
	var toolErr *errToolCall
	require.ErrorAs(t, err, &toolErr)
	require.Equal(t, "test-tool", toolErr.toolName)
	require.Equal(t, "backend1", toolErr.backend)
	require.Contains(t, err.Error(), "missing required parameter: owner")

	// The response should be written to the client (HTTP 200)
	require.Equal(t, http.StatusOK, rr.Code)

	// Verify the response contains the error message
	require.Contains(t, rr.Body.String(), "missing required parameter: owner")
}

func TestProxyResponseBody_JSONResponse(t *testing.T) {
	proxy := newTestMCPProxy()

	id := mustJSONRPCRequestID()
	resp := &jsonrpc.Response{ID: id, Result: []byte(`{"test": "data"}`)}
	body, err := jsonrpc.EncodeMessage(resp)
	require.NoError(t, err)

	httpResp := &http.Response{
		Header:     http.Header{"Content-Type": []string{"application/json; charset=utf-8"}},
		Body:       io.NopCloser(bytes.NewReader(body)),
		StatusCode: http.StatusOK,
	}

	rr := httptest.NewRecorder()

	proxy.proxyResponseBody(t.Context(), nil, rr, httpResp, &jsonrpc.Request{ID: id}, filterapi.MCPBackend{Name: "mybackend"}, nil) //nolint:errcheck

	require.Contains(t, rr.Body.String(), "test")
	require.Contains(t, rr.Body.String(), "data")
	// Verify that the response ID matches the request ID.
	require.Contains(t, rr.Body.String(), id.Raw())
}

func TestProxyResponseBody_JSONResponseWithBOM(t *testing.T) {
	proxy := newTestMCPProxy()

	id := mustJSONRPCRequestID()
	resp := &jsonrpc.Response{ID: id, Result: []byte(`{"test": "bom"}`)}
	body, err := jsonrpc.EncodeMessage(resp)
	require.NoError(t, err)

	bomBody := append([]byte{0xEF, 0xBB, 0xBF}, body...)
	httpResp := &http.Response{
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(bomBody)),
		StatusCode: http.StatusOK,
	}

	rr := httptest.NewRecorder()

	proxy.proxyResponseBody(t.Context(), nil, rr, httpResp, &jsonrpc.Request{ID: id}, filterapi.MCPBackend{Name: "mybackend"}, nil) //nolint:errcheck

	require.Contains(t, rr.Body.String(), "bom")
	require.Contains(t, rr.Body.String(), id.Raw())
}

func TestProxyResponseBody_SSEResponse(t *testing.T) {
	proxy := newTestMCPProxy()

	// Create SSE response.
	id := mustJSONRPCRequestID()
	res := &jsonrpc.Response{ID: id}
	msg, err := jsonrpc.EncodeMessage(res)
	require.NoError(t, err)

	invalidSeverToClientReq := &jsonrpc.Request{Method: "roots/list", ID: id, Params: []byte(`{"invalid": "json"}`)}
	invalidReqBody, err := jsonrpc.EncodeMessage(invalidSeverToClientReq)
	require.NoError(t, err)

	sseBody := fmt.Sprintf(`
event: test
data: %s

event: test
data: %s

`, invalidReqBody, msg)

	httpResp := &http.Response{
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(sseBody)),
		StatusCode: http.StatusOK,
	}

	rr := httptest.NewRecorder()
	sessionID := secureID(t, proxy, "@@backend1:"+base64.StdEncoding.EncodeToString([]byte("test-session")))
	eventID := secureID(t, proxy, "@@backend1:"+base64.StdEncoding.EncodeToString([]byte("_1")))
	s, err := proxy.sessionFromID(secureClientToGatewaySessionID(sessionID), secureClientToGatewayEventID(eventID), "", "")
	require.NoError(t, err)

	proxy.proxyResponseBody(t.Context(), s, rr, httpResp, &jsonrpc.Request{Method: "test", ID: id}, filterapi.MCPBackend{Name: "mybackend"}, nil) //nolint:errcheck

	require.Contains(t, rr.Body.String(), "event: test")
	require.Contains(t, rr.Body.String(), "data:")

	// Verify that the response ID matches the request ID.
	require.Contains(t, rr.Body.String(), id.Raw())
}

func TestRecordResponse(t *testing.T) {
	t.Run("response", func(t *testing.T) {
		msg := jsonrpc.Response{Result: []byte(`{"test": "data"}`)}
		proxy := newTestMCPProxy()
		proxy.recordResponse(t.Context(), &msg)
	})
	t.Run("request", func(t *testing.T) {
		for _, tc := range []struct {
			method string
		}{
			{method: "notifications/prompts/list_changed"},
			{method: "notifications/resources/list_changed"},
			{method: "notifications/resources/updated"},
			{method: "notifications/progress"},
			{method: "roots/list"},
			{method: "notifications/message"},
			{method: "sampling/createMessage"},
			{method: "elicitation/create"},
			{method: "notifications/tools/list_changed"},
		} {
			msg := jsonrpc.Request{Method: tc.method}
			proxy := newTestMCPProxy()
			proxy.recordResponse(t.Context(), &msg)
		}
	})

	t.Run("unsupported method", func(t *testing.T) {
		proxy := newTestMCPProxy()

		id, err := jsonrpc.MakeID("test")
		require.NoError(t, err)
		req := &jsonrpc.Request{Method: "unsupported/server/method", ID: id}
		proxy.recordResponse(t.Context(), req)
	})
	t.Run("unsupported message type", func(t *testing.T) {
		proxy := newTestMCPProxy()
		proxy.recordResponse(t.Context(), nil)
	})
}

func TestServePOST_NotificationsInitialized(t *testing.T) {
	proxy := newTestMCPProxy()

	// Create notifications/initialized request.
	req := &jsonrpc.Request{
		Method: "notifications/initialized",
		Params: []byte(`{}`),
	}
	body, err := jsonrpc.EncodeMessage(req)
	require.NoError(t, err)

	httpReq := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
	httpReq.Header.Set(internalapi.MCPRouteHeader, "test-route")
	httpReq.Header.Set(sessionIDHeader, secureID(t, proxy, "test-route@@backend1:dGVzdC1zZXNzaW9u")) // "test-session" base64 encoded.
	rr := httptest.NewRecorder()

	proxy.servePOST(rr, httpReq)

	require.Equal(t, http.StatusAccepted, rr.Code)
}

func TestServePOST_PromptsGet(t *testing.T) {
	tracer := &fakeTracer{}
	proxy := newTestMCPProxyWithTracer(tracer)

	// Create a valid session.
	sessionID := secureID(t, proxy, "@@default-backend:"+base64.StdEncoding.EncodeToString([]byte("test-session")))

	// Create prompts/get request.
	params := &mcp.GetPromptParams{Name: "somebackend__test-prompt"}
	paramsData, err := json.Marshal(params)
	require.NoError(t, err)
	req := &jsonrpc.Request{
		Method: "prompts/get",
		Params: paramsData,
	}
	body, err := jsonrpc.EncodeMessage(req)
	require.NoError(t, err)

	httpReq := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
	httpReq.Header.Set(sessionIDHeader, sessionID)
	rr := httptest.NewRecorder()

	proxy.servePOST(rr, httpReq)

	// Should try to route but fail since no backend server.
	require.Equal(t, http.StatusNotFound, rr.Code)
	require.Contains(t, rr.Body.String(), "unknown backend somebackend")

	// EndSpanOnError called.
	require.NotNil(t, tracer.span)
}

// TestHandlePromptGetRequest_NoSession covers a backend that is configured on the route
// (getBackendForRoute succeeds) but has no session here, e.g. excluded by backendSelector.
// This should be 403 instead of 400 or other error codes.

func TestHandlePromptGetRequest_NoSession(t *testing.T) {
	proxy := newTestMCPProxy()
	rr := httptest.NewRecorder()
	s := &session{
		reqCtx:             proxy,
		perBackendSessions: map[filterapi.MCPBackendName]*compositeSessionEntry{"backend1": {sessionID: "test-session"}},
		route:              "test-route",
	}
	_, err := proxy.handlePromptGetRequest(t.Context(), s, rr, &jsonrpc.Request{}, &mcp.GetPromptParams{Name: "backend2__test-prompt"})
	require.ErrorIs(t, err, errSessionNotFound)
	require.Equal(t, http.StatusForbidden, rr.Code)
	require.Contains(t, rr.Body.String(), "no MCP session found for backend backend2")
}

// TestServePOST_RecordsClientSession pins that the span carries the
// client-facing session, i.e. the one the MCP client sees in the session header,
// rather than a gateway-to-backend session. Broadcast methods route to several
// backends, each with its own upstream session, so recording a per-backend one
// on the span would be last-writer-wins.

func TestServePOST_RecordsClientSession(t *testing.T) {
	tracer := &fakeTracer{}
	proxy := newTestMCPProxyWithTracer(tracer)

	sessionID := secureID(t, proxy, "@@default-backend:"+base64.StdEncoding.EncodeToString([]byte("test-session")))

	params := &mcp.GetPromptParams{Name: "somebackend__test-prompt"}
	paramsData, err := json.Marshal(params)
	require.NoError(t, err)
	req := &jsonrpc.Request{Method: "prompts/get", Params: paramsData}
	body, err := jsonrpc.EncodeMessage(req)
	require.NoError(t, err)

	httpReq := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
	httpReq.Header.Set(sessionIDHeader, sessionID)
	proxy.servePOST(httptest.NewRecorder(), httpReq)

	require.NotNil(t, tracer.span)
	require.Equal(t, sessionID, tracer.span.clientSessionID)
}

func TestServePOST_InvalidToolCallParams(t *testing.T) {
	tracer := &fakeTracer{}
	proxy := newTestMCPProxyWithTracer(tracer)

	// Create tools/call request where the params is an array instead of object.
	// This should fail when trying to unmarshal into CallToolParams struct.
	req := &jsonrpc.Request{
		Method: "tools/call",
		Params: []byte(`["invalid", "array", "params"]`), // array instead of object.
	}
	body, err := jsonrpc.EncodeMessage(req)
	require.NoError(t, err)

	httpReq := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
	httpReq.Header.Set("Content-Type", "application/json")
	// Need to provide a session ID for tools/call requests.
	sessionID := secureID(t, proxy, "@@backend1:"+base64.StdEncoding.EncodeToString([]byte("test-session")))
	httpReq.Header.Set(sessionIDHeader, sessionID)
	rr := httptest.NewRecorder()

	proxy.servePOST(rr, httpReq)

	require.Equal(t, http.StatusBadRequest, rr.Code)
	require.Contains(t, rr.Body.String(), "invalid params")

	require.Nil(t, tracer.span)
}

func TestServePOST_InvalidPromptsGetParams(t *testing.T) {
	proxy := newTestMCPProxy()

	// Create prompts/get request where the params is an array instead of object.
	// This should fail when trying to unmarshal into GetPromptParams struct.
	req := &jsonrpc.Request{
		Method: "prompts/get",
		Params: []byte(`["invalid", "array", "params"]`), // array instead of object.
	}
	body, err := jsonrpc.EncodeMessage(req)
	require.NoError(t, err)

	httpReq := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
	httpReq.Header.Set(internalapi.MCPRouteHeader, "test-route")
	httpReq.Header.Set(sessionIDHeader, secureID(t, proxy, "test-route@@backend1:dGVzdC1zZXNzaW9u")) // "test-session" base64 encoded.
	rr := httptest.NewRecorder()

	proxy.servePOST(rr, httpReq)

	require.Equal(t, http.StatusBadRequest, rr.Code)
	require.Contains(t, rr.Body.String(), "invalid params")
}

func Test_maybeResponseModify(t *testing.T) {
	ctx := t.Context()
	m := newTestMCPProxy()
	backend := filterapi.MCPBackendName("backend1")

	t.Run("rewrites _meta.ui.resourceUri", func(t *testing.T) {
		raw, err := json.Marshal(&mcp.CallToolResult{
			Meta: mcp.Meta{"ui": map[string]any{"resourceUri": "ui://prefab/renderer.html"}},
		})
		require.NoError(t, err)
		msg := &jsonrpc.Response{Result: raw}
		require.NoError(t, m.maybeResponseModify(ctx, nil, &jsonrpc.Request{Method: "tools/call"}, msg, backend))
		var got mcp.CallToolResult
		require.NoError(t, json.Unmarshal(msg.Result, &got))
		require.Equal(t, "ui://backend1/prefab/renderer.html", got.Meta["ui"].(map[string]any)["resourceUri"])
	})

	t.Run("rewrites ResourceLink in Content", func(t *testing.T) {
		raw, err := json.Marshal(&mcp.CallToolResult{
			Content: []mcp.Content{&mcp.ResourceLink{URI: "ui://prefab/link.html"}},
		})
		require.NoError(t, err)
		msg := &jsonrpc.Response{Result: raw}
		require.NoError(t, m.maybeResponseModify(ctx, nil, &jsonrpc.Request{Method: "tools/call"}, msg, backend))
		var got mcp.CallToolResult
		require.NoError(t, json.Unmarshal(msg.Result, &got))
		require.Equal(t, "ui://backend1/prefab/link.html", got.Content[0].(*mcp.ResourceLink).URI)
	})

	t.Run("no resource URIs leaves result bytes unchanged", func(t *testing.T) {
		raw, err := json.Marshal(&mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "hi"}}})
		require.NoError(t, err)
		before := append([]byte(nil), raw...)
		msg := &jsonrpc.Response{Result: raw}
		require.NoError(t, m.maybeResponseModify(ctx, nil, &jsonrpc.Request{Method: "tools/call"}, msg, backend))
		require.Equal(t, before, []byte(msg.Result))
	})

	t.Run("non-standard result shape passes through", func(t *testing.T) {
		raw := []byte(`{"content":"not-an-array"}`)
		msg := &jsonrpc.Response{Result: raw}
		require.NoError(t, m.maybeResponseModify(ctx, nil, &jsonrpc.Request{Method: "tools/call"}, msg, backend))
		require.Equal(t, raw, []byte(msg.Result))
	})

	t.Run("resources/read rewrites ui Contents URIs keeping the scheme", func(t *testing.T) {
		msg := &jsonrpc.Response{Result: []byte(`{"contents":[{"uri":"ui://prefab/renderer.html"}]}`)}
		require.NoError(t, m.maybeResponseModify(ctx, nil, &jsonrpc.Request{Method: "resources/read"}, msg, backend))
		var got mcp.ReadResourceResult
		require.NoError(t, json.Unmarshal(msg.Result, &got))
		require.Equal(t, "ui://backend1/prefab/renderer.html", got.Contents[0].URI)
	})

	t.Run("resources/read defaults caching hints omitted by the backend", func(t *testing.T) {
		msg := &jsonrpc.Response{Result: []byte(`{"contents":[{"uri":"file:///notes.txt","mimeType":"text/plain","text":"hello"}]}`)}
		require.NoError(t, m.maybeResponseModify(ctx, nil, &jsonrpc.Request{Method: "resources/read"}, msg, backend))
		require.NotContains(t, string(msg.Result), `"cacheScope":""`)
		require.Contains(t, string(msg.Result), `"ttlMs":0`)
		require.Contains(t, string(msg.Result), `"cacheScope":"private"`)
		require.Contains(t, string(msg.Result), `"uri":"backend1+file:///notes.txt"`)
	})

	t.Run("resources/read replaces an empty cacheScope sent by the backend", func(t *testing.T) {
		msg := &jsonrpc.Response{Result: []byte(`{"ttlMs":0,"cacheScope":"","contents":[{"uri":"file:///notes.txt","text":"hello"}]}`)}
		require.NoError(t, m.maybeResponseModify(ctx, nil, &jsonrpc.Request{Method: "resources/read"}, msg, backend))
		require.Contains(t, string(msg.Result), `"cacheScope":"private"`)
	})

	t.Run("resources/read preserves backend caching hints", func(t *testing.T) {
		msg := &jsonrpc.Response{Result: []byte(`{"ttlMs":5000,"cacheScope":"public","contents":[{"uri":"file:///notes.txt","text":"hello"}]}`)}
		require.NoError(t, m.maybeResponseModify(ctx, nil, &jsonrpc.Request{Method: "resources/read"}, msg, backend))
		require.Contains(t, string(msg.Result), `"ttlMs":5000`)
		require.Contains(t, string(msg.Result), `"cacheScope":"public"`)
	})

	t.Run("prompts/get rewrites resource link and embedded resource URIs", func(t *testing.T) {
		msg := &jsonrpc.Response{Result: []byte(`{"messages":[{"role":"user","content":{"type":"resource_link","uri":"file:///data"}},{"role":"assistant","content":{"type":"resource","resource":{"uri":"ui://prefab/embed.html"}}}],"_meta":{"ui":{"resourceUri":"ui://app/view"}}}`)}
		require.NoError(t, m.maybeResponseModify(ctx, nil, &jsonrpc.Request{Method: "prompts/get"}, msg, backend))
		body := string(msg.Result)
		require.Contains(t, body, `"uri":"backend1+file:///data"`)
		require.Contains(t, body, `"uri":"ui://backend1/prefab/embed.html"`)
		require.Contains(t, body, `"resourceUri":"ui://backend1/app/view"`)
	})
}

func TestExtractSubject(t *testing.T) {
	// extractSubject reads the subject from the trusted, gateway-set header that Envoy's JWT filter
	// populates from the verified token. It must NOT parse the client-controlled Authorization header.
	tests := []struct {
		name    string
		subject string
		want    string
	}{
		{
			name:    "subject header set",
			subject: "mcp",
			want:    "mcp",
		},
		{
			name:    "subject with surrounding whitespace is trimmed",
			subject: "  mcp-user  ",
			want:    "mcp-user",
		},
		{
			name:    "empty subject header",
			subject: "",
			want:    "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, err := http.NewRequest("GET", "/mcp", nil)
			require.NoError(t, err)
			if tt.subject != "" {
				req.Header.Set(internalapi.MCPSubjectHeader, tt.subject)
			}

			require.Equal(t, tt.want, extractSubject(req))
		})
	}

	t.Run("no subject header", func(t *testing.T) {
		req, err := http.NewRequest("GET", "/mcp", nil)
		require.NoError(t, err)
		require.Empty(t, extractSubject(req))
	})

	t.Run("authorization header is ignored", func(t *testing.T) {
		// A client-controlled bearer token must never be trusted as the subject.
		req, err := http.NewRequest("GET", "/mcp", nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer eyJhbGciOiJub25lIiwidHlwIjoiSldUIn0.eyJzdWIiOiJtY3AifQ.")
		require.Empty(t, extractSubject(req))
	})
}

func TestMCPProxy_handleCompletionComplete(t *testing.T) {
	reqID, _ := jsonrpc.MakeID("id")

	proxy := newTestMCPProxy()
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		reqRaw, err := jsonrpc.DecodeMessage(body)
		require.NoError(t, err)
		req, ok := reqRaw.(*jsonrpc.Request)
		require.True(t, ok)

		// Verify method and params.
		require.Equal(t, "completion/complete", req.Method)
		var params mcp.CompleteParams
		require.NoError(t, json.Unmarshal(req.Params, &params))
		require.NotNil(t, params.Ref)
		if params.Ref.Name != "" {
			require.Equal(t, "my-prompt", params.Ref.Name)
		} else {
			require.Equal(t, "file://my-uri", params.Ref.URI)
		}
		// Respond with a valid completion response.
		resp := &jsonrpc.Response{ID: reqID}
		resp.Result, _ = json.Marshal(&mcp.CompleteResult{})
		respBody, err := jsonrpc.EncodeMessage(resp)
		require.NoError(t, err)

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(respBody)
	}))
	t.Cleanup(testServer.Close)

	proxy.backendListenerAddr = testServer.URL

	for _, tc := range []struct {
		param  *mcp.CompleteParams
		errMsg string
	}{
		{
			param: &mcp.CompleteParams{Ref: &mcp.CompleteReference{
				Type: "ref/prompt",
				Name: "backend1__my-prompt",
			}},
		},
		{
			param: &mcp.CompleteParams{
				Ref: &mcp.CompleteReference{
					Type: "ref/resource",
					URI:  "backend1+file://my-uri",
				},
			},
		},
	} {
		rr := httptest.NewRecorder()
		_, err := proxy.handleCompletionComplete(t.Context(), &session{
			reqCtx: proxy,
			perBackendSessions: map[filterapi.MCPBackendName]*compositeSessionEntry{
				"backend1": {sessionID: "test-session"},
			},
			route: "test-route",
		}, rr, &jsonrpc.Request{ID: reqID, Method: "completion/complete"}, &mcp.CompleteParams{Ref: tc.param.Ref}, nil)
		require.NoError(t, err)

		require.Equal(t, http.StatusOK, rr.Code)
		require.JSONEq(t, `{"jsonrpc":"2.0","id":"id","result":{"completion":{"values":null}}}`, rr.Body.String())
	}
}

// TestMCPProxy_handleCompletionComplete_NoSession covers a backend that is configured on
// the route (getBackendForRoute succeeds) but has no session in this particular session
// (e.g. excluded by backendSelector). Passing a non-nil span reproduces the case that used
// to panic on a nil *compositeSessionEntry before the session was ever checked for nil.

func TestMCPProxy_handleCompletionComplete_NoSession(t *testing.T) {
	reqID, _ := jsonrpc.MakeID("id")
	proxy := newTestMCPProxy()

	rr := httptest.NewRecorder()
	span := &fakeSpan{}
	var err error
	require.NotPanics(t, func() {
		_, err = proxy.handleCompletionComplete(t.Context(), &session{
			reqCtx: proxy,
			perBackendSessions: map[filterapi.MCPBackendName]*compositeSessionEntry{
				"backend1": {sessionID: "test-session"},
			},
			route: "test-route",
		}, rr, &jsonrpc.Request{ID: reqID, Method: "completion/complete"}, &mcp.CompleteParams{
			Ref: &mcp.CompleteReference{Type: "ref/prompt", Name: "backend2__my-prompt"},
		}, span)
	})
	require.ErrorIs(t, err, errSessionNotFound)
	require.Equal(t, http.StatusForbidden, rr.Code)
	require.Contains(t, rr.Body.String(), "no MCP session found for backend backend2")
	require.Empty(t, span.backends, "must not record a route-to-backend span for a backend with no session")
}

func TestMCPProxy_handlePing(t *testing.T) {
	reqID, _ := jsonrpc.MakeID("id")

	proxy := newTestMCPProxy()
	rr := httptest.NewRecorder()
	err := proxy.handlePing(t.Context(), rr, &jsonrpc.Request{ID: reqID, Method: "ping"})
	require.NoError(t, err)

	require.Equal(t, http.StatusOK, rr.Code)
	require.JSONEq(t, `{"jsonrpc":"2.0","id":"id","result":{}}`, rr.Body.String())
}

func TestMCPPRoxy_handleSetLoggingLevel(t *testing.T) {
	t.Run("backend with logging capability", func(t *testing.T) {
		var callCount atomic.Int32
		testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			callCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"id","result":{}}`))
		}))
		t.Cleanup(testServer.Close)

		reqID, _ := jsonrpc.MakeID("id")

		proxy := newTestMCPProxy()
		proxy.backendListenerAddr = testServer.URL
		rr := httptest.NewRecorder()
		s := &session{
			reqCtx: proxy,
			route:  "test-route",
			perBackendSessions: map[filterapi.MCPBackendName]*compositeSessionEntry{
				"backend1": {
					sessionID:    "test-session",
					capabilities: &mcp.ServerCapabilities{Logging: &mcp.LoggingCapabilities{}},
				},
			},
		}
		err := proxy.handleSetLoggingLevel(t.Context(), s, rr, &jsonrpc.Request{ID: reqID, Method: "logging/setLevel"}, &mcp.SetLoggingLevelParams{}, nil)
		require.NoError(t, err)

		require.Equal(t, http.StatusOK, rr.Code)
		require.Contains(t, rr.Body.String(), `data: {"jsonrpc":"2.0","id":"id","result":{}}`)
		require.Equal(t, int32(1), callCount.Load(), "backend with logging capability should be called")
	})

	t.Run("backend without logging capability is not called", func(t *testing.T) {
		testServer := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			t.Fatal("backend without logging capability should not be called")
		}))
		t.Cleanup(testServer.Close)

		reqID, _ := jsonrpc.MakeID("id")

		proxy := newTestMCPProxy()
		proxy.backendListenerAddr = testServer.URL
		rr := httptest.NewRecorder()
		s := &session{
			reqCtx: proxy,
			route:  "test-route",
			perBackendSessions: map[filterapi.MCPBackendName]*compositeSessionEntry{
				"backend1": {
					sessionID: "test-session-1",
					capabilities: &mcp.ServerCapabilities{
						Tools: &mcp.ToolCapabilities{ListChanged: true},
					},
				},
			},
		}
		err := proxy.handleSetLoggingLevel(t.Context(), s, rr, &jsonrpc.Request{ID: reqID, Method: "logging/setLevel"}, &mcp.SetLoggingLevelParams{}, nil)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, rr.Code)
	})
}

func TestMCPPRoxy_handleResourceReadRequest(t *testing.T) {
	t.Run("invalid resource name", func(t *testing.T) {
		proxy := newTestMCPProxy()
		rr := httptest.NewRecorder()
		_, err := proxy.handleResourceReadRequest(t.Context(), nil, rr,
			&jsonrpc.Request{Method: "resources/subscribe"}, &mcp.ReadResourceParams{
				URI: "invalid-form",
			},
		)
		require.ErrorContains(t, err, "invalid resource URI: invalid-form")
	})

	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "backend1", r.Header.Get(internalapi.MCPBackendHeader))
		// The URI has already been rewritten from the client-facing composite form to the upstream one
		// by this point, so that is what the metadata header carries. Same as mcp_tool_name, which
		// records the tool name after the backend prefix is stripped.
		require.Equal(t, "file://foo-resource", r.Header.Get(internalapi.MCPMetadataHeaderResourceURI))
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.Contains(t, string(body), `"uri":"file://foo-resource"`)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"id","result":{}}`))
	}))

	t.Cleanup(testServer.Close)

	reqID, _ := jsonrpc.MakeID("id")
	proxy := newTestMCPProxy()
	proxy.backendListenerAddr = testServer.URL
	rr := httptest.NewRecorder()
	s := &session{
		reqCtx:             proxy,
		perBackendSessions: map[filterapi.MCPBackendName]*compositeSessionEntry{"backend1": {sessionID: "test-session"}},
		route:              "test-route",
	}
	_, err := proxy.handleResourceReadRequest(t.Context(), s, rr, &jsonrpc.Request{ID: reqID, Method: "resources/read"}, &mcp.ReadResourceParams{
		URI: downstreamResourceURI("file://foo-resource", "backend1"),
	})
	require.NoError(t, err)

	require.Equal(t, http.StatusOK, rr.Code)
	var response struct {
		Result struct {
			Contents []*mcp.ResourceContents `json:"contents"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &response))
	require.Empty(t, response.Result.Contents)

	t.Run("no session for known backend", func(t *testing.T) {
		// backend2 is configured on test-route (getBackendForRoute succeeds) but has no
		// session here, e.g. excluded by backendSelector. This should be 403 instead of
		// 400 or other error codes.
		rr := httptest.NewRecorder()
		s := &session{
			reqCtx:             proxy,
			perBackendSessions: map[filterapi.MCPBackendName]*compositeSessionEntry{"backend1": {sessionID: "test-session"}},
			route:              "test-route",
		}
		_, err := proxy.handleResourceReadRequest(t.Context(), s, rr, &jsonrpc.Request{ID: reqID, Method: "resources/read"}, &mcp.ReadResourceParams{
			URI: downstreamResourceURI("file://foo-resource", "backend2"),
		})
		require.ErrorIs(t, err, errSessionNotFound)
		require.Equal(t, http.StatusForbidden, rr.Code)
		require.Contains(t, rr.Body.String(), "no MCP session found for backend backend2")
	})
}

func TestMCPProxy_maybeUpdateProgressTokenMetadata(t *testing.T) {
	proxy := newTestMCPProxy()
	metadata := mcp.Meta{}
	require.False(t, proxy.maybeUpdateProgressTokenMetadata(t.Context(), metadata, "backend"))
	metadata[progressTokenMetadataKey] = struct{}{}
	require.False(t, proxy.maybeUpdateProgressTokenMetadata(t.Context(), metadata, "backend"))
	metadata[progressTokenMetadataKey] = nil
	require.False(t, proxy.maybeUpdateProgressTokenMetadata(t.Context(), metadata, "backend"))

	metadata[progressTokenMetadataKey] = "abcd"
	require.True(t, proxy.maybeUpdateProgressTokenMetadata(t.Context(), metadata, "backend"))
	// Base64 encoded "abcd" is "YWJjZA==".
	require.Equal(t, "YWJjZA==__s__backend", metadata[progressTokenMetadataKey])

	metadata[progressTokenMetadataKey] = 1.1
	require.True(t, proxy.maybeUpdateProgressTokenMetadata(t.Context(), metadata, "backend"))
	require.Equal(t, "9a9999999999f13f__f__backend", metadata[progressTokenMetadataKey])

	metadata[progressTokenMetadataKey] = int64(1)
	require.True(t, proxy.maybeUpdateProgressTokenMetadata(t.Context(), metadata, "backend"))
	require.Equal(t, "1__i__backend", metadata[progressTokenMetadataKey])
}

func TestMCPProxy_handleClientToServerNotificationsProgress(t *testing.T) {
	for _, tc := range []struct {
		name                              string
		inputProgressToken                any
		expResponseBody, expUpstreamToken string
	}{
		{
			name:               "invalid type",
			inputProgressToken: struct{}{},
			expResponseBody:    `invalid progressToken type struct {}`,
		},
		{
			name:               "invalid format",
			inputProgressToken: "@@@@@@@@@@@@@@",
			expResponseBody:    `invalid progressToken @@@@@@@@@@@@@@`,
		},
		{
			name:               "string type",
			inputProgressToken: "YWJjZA==__s__backend1", // base64 encoded "abcd".
			expUpstreamToken:   `"progressToken":"abcd"`,
		},
		{
			name:               "float64 type",
			inputProgressToken: "9a9999999999f13f__f__backend1",
			expUpstreamToken:   `"progressToken":1.1`,
		},
		{
			name:               "int64 type",
			inputProgressToken: "12345__i__backend1",
			expUpstreamToken:   `"progressToken":12345`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy := newTestMCPProxy()
			testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				require.Contains(t, string(body), tc.expUpstreamToken)

				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"id","result":{}}`))
			}))
			t.Cleanup(testServer.Close)
			proxy.backendListenerAddr = testServer.URL

			rr := httptest.NewRecorder()
			s := &session{
				reqCtx:             proxy,
				perBackendSessions: map[filterapi.MCPBackendName]*compositeSessionEntry{"backend1": {sessionID: "test-session"}},
				route:              "test-route",
			}
			params := &mcp.ProgressNotificationParams{ProgressToken: tc.inputProgressToken}
			_, err := proxy.handleClientToServerNotificationsProgress(t.Context(), s, rr,
				&jsonrpc.Request{Method: "notifications/progress"}, params, nil)
			if rr.Code != http.StatusOK {
				require.Error(t, err)
				require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
				t.Logf("Response body: %s", rr.Body.String())
				require.Contains(t, rr.Body.String(), tc.expResponseBody)
				return
			}
			require.NoError(t, err)
			require.Contains(t, rr.Body.String(), tc.expResponseBody)
		})
	}
}

// TestMCPProxy_handleClientToServerNotificationsProgress_NoSession covers a backend that is
// configured on the route (getBackendForRoute succeeds) but has no session in this particular
// session (e.g. excluded by backendSelector). Passing a non-nil span reproduces the case that
// used to panic on a nil *compositeSessionEntry before the session was ever checked for nil.

func TestMCPProxy_handleClientToServerNotificationsProgress_NoSession(t *testing.T) {
	proxy := newTestMCPProxy()
	rr := httptest.NewRecorder()
	s := &session{
		reqCtx:             proxy,
		perBackendSessions: map[filterapi.MCPBackendName]*compositeSessionEntry{"backend1": {sessionID: "test-session"}},
		route:              "test-route",
	}
	params := &mcp.ProgressNotificationParams{ProgressToken: "YWJjZA==__s__backend2"}
	span := &fakeSpan{}
	var err error
	require.NotPanics(t, func() {
		_, err = proxy.handleClientToServerNotificationsProgress(t.Context(), s, rr,
			&jsonrpc.Request{Method: "notifications/progress"}, params, span)
	})
	require.ErrorIs(t, err, errSessionNotFound)
	require.Equal(t, http.StatusForbidden, rr.Code)
	require.Contains(t, rr.Body.String(), "no MCP session found for backend backend2")
	require.Empty(t, span.backends, "must not record a route-to-backend span for a backend with no session")
}

func TestMCPProxy_maybeServerToClientRequestModify(t *testing.T) {
	strID, err := jsonrpc.MakeID("id")
	require.NoError(t, err)
	f64ID, err := jsonrpc.MakeID(float64(1))
	require.NoError(t, err)
	for _, tc := range []struct {
		name   string
		msg    *jsonrpc.Request
		expErr string
		verify func(t *testing.T, modified *jsonrpc.Request)
	}{
		{
			name:   "not server-to-client request",
			msg:    &jsonrpc.Request{Method: "ping"},
			verify: func(t *testing.T, modified *jsonrpc.Request) { require.Equal(t, "ping", modified.Method) },
		},
		{
			name:   "roots/list invalid param",
			msg:    &jsonrpc.Request{Method: "roots/list", Params: []byte(`fewfwaf`)},
			expErr: `failed to unmarshal roots/list params:`,
		},
		{
			name:   "roots/list no id",
			msg:    &jsonrpc.Request{Method: "roots/list", Params: []byte(`{"_meta": {"progressToken": 1345}}`)},
			expErr: `missing id in the server->client request`,
		},
		{
			name: "roots/list",
			msg:  &jsonrpc.Request{ID: strID, Method: "roots/list", Params: []byte(`{"_meta": {"progressToken": 1345}}`)},
			verify: func(t *testing.T, modified *jsonrpc.Request) {
				params := &mcp.ListRootsParams{}
				require.NoError(t, json.Unmarshal(modified.Params, params))
				// Check the progress token is updated.
				require.Equal(t, "0000000000049540__f__backend", params.Meta[progressTokenMetadataKey])
				// Then check the ID: aWQ= is the base64 encoded "id".
				require.Equal(t, "aWQ=__s__backend", modified.ID.Raw().(string))
			},
		},
		{
			name: "sampling/createMessage",
			msg:  &jsonrpc.Request{ID: f64ID, Method: "sampling/createMessage", Params: []byte(`{"_meta": {"progressToken": "pt"}}`)},
			verify: func(t *testing.T, modified *jsonrpc.Request) {
				params := &mcp.CreateMessageParams{}
				require.NoError(t, json.Unmarshal(modified.Params, params))
				// Check the progress token is updated: cHQ= is the base64 encoded "pt".
				require.Equal(t, "cHQ=__s__backend", params.Meta[progressTokenMetadataKey])
				// Then check the ID: 1 is encoded as 1__i__backend because of the roundtrip issue of the jsonrpc library in MCP SDK.
				// https://github.com/modelcontextprotocol/go-sdk/blob/5d64d61974982512270b554afd45d053c6dc2fb7/internal/jsonrpc2/messages.go#L32
				require.Equal(t, "1__i__backend", modified.ID.Raw().(string))
			},
		},
		{
			name: "elicitation/create",
			msg:  &jsonrpc.Request{ID: f64ID, Method: "elicitation/create", Params: []byte(`{"_meta": {"progressToken": "pt"}}`)},
			verify: func(t *testing.T, modified *jsonrpc.Request) {
				params := &mcp.CreateMessageParams{}
				require.NoError(t, json.Unmarshal(modified.Params, params))
				// Check the progress token is updated: cHQ= is the base64 encoded "pt".
				require.Equal(t, "cHQ=__s__backend", params.Meta[progressTokenMetadataKey])
				// Then check the ID: 1 is encoded as 1__i__backend because of the roundtrip issue of the jsonrpc library in MCP SDK.
				// https://github.com/modelcontextprotocol/go-sdk/blob/5d64d61974982512270b554afd45d053c6dc2fb7/internal/jsonrpc2/messages.go#L32
				require.Equal(t, "1__i__backend", modified.ID.Raw().(string))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy := newTestMCPProxy()
			err := proxy.maybeServerToClientRequestModify(t.Context(), tc.msg, "backend")
			if tc.expErr != "" {
				require.ErrorContains(t, err, tc.expErr)
			} else {
				require.NoError(t, err)
				tc.verify(t, tc.msg)
			}
		})
	}
}

func TestMCPProxy_handleClientToServerResponse(t *testing.T) {
	t.Run("invalid IDs", func(t *testing.T) {
		proxy := newTestMCPProxy()
		rr := httptest.NewRecorder()
		_, err := proxy.handleClientToServerResponse(t.Context(), nil, rr, &jsonrpc.Response{})
		require.Error(t, err)
		require.Equal(t, http.StatusBadRequest, rr.Code)
		require.Contains(t, rr.Body.String(), "invalid response ID type: <nil>")

		invalidID, err := jsonrpc.MakeID("invalidformatid")
		require.NoError(t, err)
		rr = httptest.NewRecorder()
		_, err = proxy.handleClientToServerResponse(t.Context(), nil, rr, &jsonrpc.Response{ID: invalidID})
		require.Error(t, err)
		require.Equal(t, http.StatusBadRequest, rr.Code)
		require.Contains(t, rr.Body.String(), "invalid response ID format: invalidformatid")

		invalidID2, err := jsonrpc.MakeID("__foo__")
		require.NoError(t, err)
		rr = httptest.NewRecorder()
		_, err = proxy.handleClientToServerResponse(t.Context(), nil, rr, &jsonrpc.Response{ID: invalidID2})
		require.ErrorContains(t, err, `invalid response ID type identifier: foo`)
		require.Equal(t, http.StatusBadRequest, rr.Code)
		require.Contains(t, rr.Body.String(), `invalid response ID type identifier`)

		invalidFloatID, err := jsonrpc.MakeID("00__f__backend1")
		require.NoError(t, err)
		rr = httptest.NewRecorder()
		require.NotPanics(t, func() {
			_, err = proxy.handleClientToServerResponse(t.Context(), nil, rr, &jsonrpc.Response{ID: invalidFloatID})
		})
		require.ErrorContains(t, err, "float64 ID requires 8 bytes, got 1")
		require.Equal(t, http.StatusBadRequest, rr.Code)
		require.Contains(t, rr.Body.String(), "invalid response ID format")
	})

	unknownBackendID, err := jsonrpc.MakeID("aWQ=__s__unknownbackend") // aWQK is the base64 encoded "id".
	require.NoError(t, err)
	excludedBackendID, err := jsonrpc.MakeID("aWQ=__s__backend2") // backend2 is configured on test-route but has no session here.
	require.NoError(t, err)
	intID, err := jsonrpc.MakeID("1__i__backend1")
	require.NoError(t, err)
	strID, err := jsonrpc.MakeID("aWQ=__s__backend1") // aWQK is the base64 encoded "id".
	require.NoError(t, err)
	f64ID, err := jsonrpc.MakeID("9a9999999999f13f__f__backend1")
	require.NoError(t, err)
	for _, tc := range []struct {
		name    string
		msg     *jsonrpc.Response
		expErr  string
		expCode int
		verify  func(t *testing.T, modified *jsonrpc.Response)
	}{
		{
			// Backend not configured on the route at all: unknown backend, 404.
			name:    "unknown backend",
			msg:     &jsonrpc.Response{ID: unknownBackendID},
			expErr:  `unknown backend unknownbackend`,
			expCode: http.StatusNotFound,
		},
		{
			// Backend configured on the route but excluded by backendSelector (no session):
			// authorization decision, 403.
			name:    "no session for known backend",
			msg:     &jsonrpc.Response{ID: excludedBackendID},
			expErr:  `no MCP session found for backend backend2`,
			expCode: http.StatusForbidden,
		},
		{
			name: "str id",
			msg:  &jsonrpc.Response{ID: strID},
			verify: func(t *testing.T, modified *jsonrpc.Response) {
				// Check the ID is decoded properly.
				require.Equal(t, "id", modified.ID.Raw().(string))
			},
		},
		{
			name: "int id",
			msg:  &jsonrpc.Response{ID: intID},
			verify: func(t *testing.T, modified *jsonrpc.Response) {
				// Check the ID is decoded properly.
				require.Equal(t, int64(1), modified.ID.Raw().(int64))
			},
		},
		{
			name: "float id",
			msg:  &jsonrpc.Response{ID: f64ID},
			verify: func(t *testing.T, modified *jsonrpc.Response) {
				// MCP SDK ignores the fraction part and converts to int64 during the roundtrip.
				// https://github.com/modelcontextprotocol/go-sdk/blob/5d64d61974982512270b554afd45d053c6dc2fb7/internal/jsonrpc2/messages.go#L32
				require.Equal(t, int64(1), modified.ID.Raw().(int64))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				// Parse the body as the jsonrpc message.
				reqRaw, err := jsonrpc.DecodeMessage(body)
				require.NoError(t, err)
				req, ok := reqRaw.(*jsonrpc.Response)
				require.True(t, ok)
				tc.verify(t, req)

				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"id","result":{}}`))
			}))
			t.Cleanup(testServer.Close)
			proxy := newTestMCPProxy()
			proxy.backendListenerAddr = testServer.URL

			rr := httptest.NewRecorder()
			_, err := proxy.handleClientToServerResponse(t.Context(), &session{
				reqCtx:             proxy,
				perBackendSessions: map[filterapi.MCPBackendName]*compositeSessionEntry{"backend1": {sessionID: "test-session"}},
				route:              "test-route",
			}, rr, tc.msg)
			if tc.expErr != "" {
				require.ErrorContains(t, err, tc.expErr)
				require.Equal(t, tc.expCode, rr.Code)
				require.Contains(t, rr.Body.String(), tc.expErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, rr.Code)
			require.Contains(t, rr.Body.String(), `{"jsonrpc":"2.0","id":"id","result":{}}`)
		})
	}
}

func TestMCPServer_handleNotificationsRootsListChanged(t *testing.T) {
	reqID, err := jsonrpc.MakeID("id")
	require.NoError(t, err)

	proxy := newTestMCPProxy()
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(testServer.Close)

	proxy.backendListenerAddr = testServer.URL
	proxy.routes = map[filterapi.MCPRouteName]*mcpProxyConfigRoute{
		"some-route": {
			backends: map[filterapi.MCPBackendName]filterapi.MCPBackend{
				"test-backend": {Name: "test-backend"},
			},
		},
	}

	req := &jsonrpc.Request{ID: reqID, Method: "notifications/roots/list_changed", Params: emptyJSONRPCMessage}
	rr := httptest.NewRecorder()
	err = proxy.handleNotificationsRootsListChanged(t.Context(), &session{
		reqCtx:             proxy,
		perBackendSessions: map[filterapi.MCPBackendName]*compositeSessionEntry{"test-backend": {sessionID: ""}},
	}, rr, req, nil, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusAccepted, rr.Code)
}

func TestMCPServer_handleResourcesSubscriptionRequest(t *testing.T) {
	reqID, err := jsonrpc.MakeID("id")
	require.NoError(t, err)

	for _, tc := range []struct {
		p    any
		name string
	}{
		{p: &mcp.SubscribeParams{URI: "backend1+file://foo"}, name: "resources/subscribe"},
		{p: &mcp.UnsubscribeParams{URI: "backend1+file://bar"}, name: "resources/unsubscribe"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy := newTestMCPProxy()
			testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body []byte
				body, err = io.ReadAll(r.Body)
				require.NoError(t, err)
				var decoded jsonrpc.Message
				decoded, err = jsonrpc.DecodeMessage(body)
				require.NoError(t, err)
				req, ok := decoded.(*jsonrpc.Request)
				require.True(t, ok)
				require.Equal(t, tc.name, req.Method)
				switch tc.p.(type) {
				case *mcp.SubscribeParams:
					var params mcp.SubscribeParams
					require.NoError(t, json.Unmarshal(req.Params, &params))
					require.Equal(t, "file://foo", params.URI)
					require.Equal(t, "file://foo", r.Header.Get(internalapi.MCPMetadataHeaderResourceURI))
				case *mcp.UnsubscribeParams:
					var params mcp.UnsubscribeParams
					require.NoError(t, json.Unmarshal(req.Params, &params))
					require.Equal(t, "file://bar", params.URI)
					require.Equal(t, "file://bar", r.Header.Get(internalapi.MCPMetadataHeaderResourceURI))
				default:
					t.Fatalf("unexpected params type: %T", tc.p)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"id","result":{}}`))
			}))
			t.Cleanup(testServer.Close)

			proxy.backendListenerAddr = testServer.URL

			req := &jsonrpc.Request{ID: reqID, Method: tc.name, Params: emptyJSONRPCMessage}
			rr := httptest.NewRecorder()
			s := &session{
				reqCtx:             proxy,
				perBackendSessions: map[filterapi.MCPBackendName]*compositeSessionEntry{"backend1": {sessionID: "a"}},
				route:              "test-route",
			}
			switch pp := tc.p.(type) {
			case *mcp.SubscribeParams:
				_, err = proxy.handleResourcesSubscribeRequest(t.Context(), s, rr, req, pp, nil)
			case *mcp.UnsubscribeParams:
				_, err = proxy.handleResourcesUnsubscribeRequest(t.Context(), s, rr, req, pp, nil)
			}
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, rr.Code)
		})
	}

	t.Run("no session for known backend", func(t *testing.T) {
		// backend2 is configured on test-route (getBackendForRoute succeeds) but has no
		// session here, e.g. excluded by backendSelector. This should be 403 instead of
		// 400 or other error codes.
		proxy := newTestMCPProxy()
		rr := httptest.NewRecorder()
		s := &session{
			reqCtx:             proxy,
			perBackendSessions: map[filterapi.MCPBackendName]*compositeSessionEntry{"backend1": {sessionID: "a"}},
			route:              "test-route",
		}
		_, err := proxy.handleResourcesSubscribeRequest(t.Context(), s, rr,
			&jsonrpc.Request{ID: reqID, Method: "resources/subscribe"}, &mcp.SubscribeParams{URI: "backend2+file://foo"}, nil)
		require.ErrorIs(t, err, errSessionNotFound)
		require.Equal(t, http.StatusForbidden, rr.Code)
		require.Contains(t, rr.Body.String(), "no MCP session found for backend backend2")
	})
}

func Test_sendToAllBackendsAndAggregateResponsesImpl(t *testing.T) {
	reqID, err := jsonrpc.MakeID("id")
	require.NoError(t, err)
	proxy := newTestMCPProxy()
	s := &session{perBackendSessions: map[filterapi.MCPBackendName]*compositeSessionEntry{"a": {sessionID: "session-a"}}}

	type testData struct {
		Value string `json:"value"`
	}
	events := make(chan *backendEvent)
	go func() {
		for _, msg := range []jsonrpc.Message{
			&jsonrpc.Response{ID: reqID, Result: []byte(`{"value": "foo"}`)},
			&jsonrpc.Request{Method: "notifications/roots/list_changed"},
			// Empty result should be ignored.
			&jsonrpc.Response{ID: reqID},
			&jsonrpc.Response{ID: reqID, Result: []byte(`{"value": "bar"}`)},
			// Invalid result should be logged and ignored, not blocking the response.
			&jsonrpc.Response{ID: reqID, Result: []byte(`invalidddddddddddddddddd`)},
			// Error should be logged and ignored, not blocking the response.
			&jsonrpc.Response{ID: reqID, Error: errors.New("some error")},
		} {
			events <- &backendEvent{sseEvent: &sseEvent{backend: "a", messages: []jsonrpc.Message{msg}}}
		}
		close(events)
	}()

	rr := httptest.NewRecorder()
	var testParams *mcp.ListToolsParams
	err = sendToAllBackendsAndAggregateResponsesImpl(t.Context(), events, proxy, rr, s, &jsonrpc.Request{ID: reqID, Method: "test"},
		testParams,
		func(_ *session, res []broadCastResponse[testData]) testData {
			var combined testData
			for _, r := range res {
				combined.Value += r.res.Value
			}
			return combined
		},
		nil,
	)
	require.ErrorIs(t, err, errBackendResponseError)
	require.Equal(t, http.StatusOK, rr.Code)
	// The response is the SSE stream containing the aggregated result.
	require.Equal(t, "text/event-stream", rr.Header().Get("Content-Type"))
	require.Contains(t, rr.Body.String(), `{"jsonrpc":"2.0","id":"id","result":{"value":"foobar"}}`)
}

func Test_sendToAllBackendsAndAggregateResponsesImpl_RecordsSpan(t *testing.T) {
	reqID, err := jsonrpc.MakeID("id")
	require.NoError(t, err)
	proxy := newTestMCPProxy()
	s := &session{perBackendSessions: map[filterapi.MCPBackendName]*compositeSessionEntry{"a": {sessionID: "session-a"}}}

	type testData struct {
		Value string `json:"value"`
	}
	events := make(chan *backendEvent)
	go func() {
		events <- &backendEvent{sseEvent: &sseEvent{backend: "a", messages: []jsonrpc.Message{
			&jsonrpc.Response{ID: reqID, Result: []byte(`{"value": "foo"}`)},
		}}}
		close(events)
	}()

	span := &fakeSpan{}
	rr := httptest.NewRecorder()
	var testParams *mcp.ListToolsParams
	err = sendToAllBackendsAndAggregateResponsesImpl(t.Context(), events, proxy, rr, s, &jsonrpc.Request{ID: reqID, Method: "tools/list"},
		testParams,
		func(_ *session, res []broadCastResponse[testData]) testData {
			var combined testData
			for _, r := range res {
				combined.Value += r.res.Value
			}
			return combined
		},
		span,
	)
	require.NoError(t, err)
	// The aggregation is bracketed with begin/end events for the span timeline.
	require.Equal(t, []string{"tools/list aggregation begin", "tools/list aggregation end"}, span.events)
	// The merged result is handed to the span exactly once.
	require.Len(t, span.listResults, 1)
	require.Equal(t, testData{Value: "foo"}, span.listResults[0])
}

func Test_recordToolCallResult(t *testing.T) {
	result := []byte(`{"content":[]}`)

	t.Run("records for tools/call with result", func(t *testing.T) {
		span := &fakeSpan{}
		recordToolCallResult(span, &jsonrpc.Request{Method: "tools/call"}, &jsonrpc.Response{Result: result})
		require.Equal(t, result, span.toolCallResult)
	})

	t.Run("skips non tools/call method", func(t *testing.T) {
		span := &fakeSpan{}
		recordToolCallResult(span, &jsonrpc.Request{Method: "prompts/get"}, &jsonrpc.Response{Result: result})
		require.Nil(t, span.toolCallResult)
	})

	t.Run("skips nil result", func(t *testing.T) {
		span := &fakeSpan{}
		recordToolCallResult(span, &jsonrpc.Request{Method: "tools/call"}, &jsonrpc.Response{})
		require.Nil(t, span.toolCallResult)
	})

	t.Run("no panic on nil span or nil request", func(t *testing.T) {
		require.NotPanics(t, func() {
			recordToolCallResult(nil, &jsonrpc.Request{Method: "tools/call"}, &jsonrpc.Response{Result: result})
			recordToolCallResult(&fakeSpan{}, nil, &jsonrpc.Response{Result: result})
		})
	})
}

func Test_parseParamsAndMaybeStartSpan(t *testing.T) {
	params := &mcp.GetPromptParams{Name: "somebackend__test-prompt"}
	paramsData, err := json.Marshal(params)
	require.NoError(t, err)
	req := &jsonrpc.Request{
		Method: "prompts/get",
		Params: paramsData,
	}
	p := &mcp.GetPromptParams{}
	m := newTestMCPProxy()
	t.Setenv("OTEL_TRACES_EXPORTER", "console")
	trace, err := tracing.NewTracingFromEnv(t.Context(), t.Output(), nil)
	require.NoError(t, err)
	m.tracer = trace.MCPTracer()
	s, err := parseParamsAndMaybeStartSpan(t.Context(), m, req, p, nil)
	require.NoError(t, err)
	require.NotNil(t, s)
	// Make sure that traceparent is not empty, that's span started.
	require.NotEmpty(t, p.GetMeta()["traceparent"])
	// Injected _meta must be written back onto req.Params so modern handlers
	// that re-marshal from the request forward the gateway's trace context.
	require.Contains(t, string(req.Params), "traceparent")
}

func Test_parseParamsAndMaybeStartSpan_NilParam(t *testing.T) {
	req := &jsonrpc.Request{
		Method: "prompts/get",
	}
	p := &mcp.GetPromptParams{}
	m := newTestMCPProxy()
	s, err := parseParamsAndMaybeStartSpan(t.Context(), m, req, p, nil)
	require.NoError(t, err)
	require.Nil(t, s)
}

func Test_errorType(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		expected metrics.MCPErrorType
	}{
		{
			name:     "nil error",
			err:      nil,
			expected: "",
		},
		{
			name:     "jsonrpc invalid params error",
			err:      &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "invalid params"},
			expected: metrics.MCPErrorInvalidParam,
		},
		{
			name:     "jsonrpc method not found error",
			err:      &jsonrpc.Error{Code: jsonrpc.CodeMethodNotFound, Message: "method not found"},
			expected: metrics.MCPErrorUnsupportedMethod,
		},
		{
			name:     "jsonrpc invalid request error",
			err:      &jsonrpc.Error{Code: jsonrpc.CodeInvalidRequest, Message: "invalid request"},
			expected: metrics.MCPErrorInvalidJSONRPC,
		},
		{
			name:     "jsonrpc parse error",
			err:      &jsonrpc.Error{Code: jsonrpc.CodeParseError, Message: "parse error"},
			expected: metrics.MCPErrorInvalidJSONRPC,
		},
		{
			name:     "jsonrpc internal error",
			err:      &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: "internal error"},
			expected: metrics.MCPErrorInternal,
		},
		{
			name:     "jsonrpc unknown error code",
			err:      &jsonrpc.Error{Code: -32000, Message: "custom error"},
			expected: metrics.MCPErrorInternal,
		},
		{
			name:     "backend not found error",
			err:      errBackendNotFound,
			expected: metrics.MCPErrorInvalidParam,
		},
		{
			name:     "session not found error",
			err:      errSessionNotFound,
			expected: metrics.MCPErrorInvalidParam,
		},
		{
			name:     "invalid tool name error",
			err:      errInvalidToolName,
			expected: metrics.MCPErrorInvalidParam,
		},
		{
			name:     "invalid prompt name error",
			err:      errInvalidPromptName,
			expected: metrics.MCPErrorInvalidParam,
		},
		{
			name:     "invalid resource URI error",
			err:      errInvalidResourceURI,
			expected: metrics.MCPErrorInvalidParam,
		},
		{
			name:     "wrapped backend not found error",
			err:      fmt.Errorf("failed to call backend: %w", errBackendNotFound),
			expected: metrics.MCPErrorInvalidParam,
		},
		{
			name:     "generic error",
			err:      errors.New("some generic error"),
			expected: metrics.MCPErrorInternal,
		},
		{
			name: "joined errors with non-internal error",
			err: errors.Join(
				errors.New("error 1"),
				errBackendNotFound,
				errors.New("error 3"),
			),
			expected: metrics.MCPErrorInvalidParam,
		},
		{
			name: "joined errors all internal",
			err: errors.Join(
				errors.New("error 1"),
				errors.New("error 2"),
			),
			expected: metrics.MCPErrorInternal,
		},
		{
			name: "joined errors with jsonrpc error",
			err: errors.Join(
				errors.New("error 1"),
				&jsonrpc.Error{Code: jsonrpc.CodeMethodNotFound, Message: "method not found"},
			),
			expected: metrics.MCPErrorUnsupportedMethod,
		},
		{
			name:     "tool call error",
			err:      &errToolCall{toolName: "test-tool", backend: "backend1", err: errors.New("tool failed")},
			expected: metrics.MCPErrorInternal,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := errorType(tt.err)
			require.Equal(t, tt.expected, result)
		})
	}
}

func Test_checkToolCallError(t *testing.T) {
	tests := []struct {
		name        string
		req         *jsonrpc.Request
		msg         *jsonrpc.Response
		backendName string
		wantErr     bool
		errContains string
	}{
		{
			name:        "nil request",
			req:         nil,
			msg:         &jsonrpc.Response{Result: []byte(`{"isError": true}`)},
			backendName: "backend1",
			wantErr:     false,
		},
		{
			name:        "not a tools/call request",
			req:         &jsonrpc.Request{Method: "prompts/list"},
			msg:         &jsonrpc.Response{Result: []byte(`{"isError": true}`)},
			backendName: "backend1",
			wantErr:     false,
		},
		{
			name:        "nil result",
			req:         &jsonrpc.Request{Method: "tools/call"},
			msg:         &jsonrpc.Response{Result: nil},
			backendName: "backend1",
			wantErr:     false,
		},
		{
			name:        "isError is false",
			req:         &jsonrpc.Request{Method: "tools/call"},
			msg:         &jsonrpc.Response{Result: []byte(`{"isError": false, "content": []}`)},
			backendName: "backend1",
			wantErr:     false,
		},
		{
			name:        "isError true with no content",
			req:         &jsonrpc.Request{Method: "tools/call", Params: []byte(`{"name": "test-tool"}`)},
			msg:         &jsonrpc.Response{Result: []byte(`{"isError": true, "content": []}`)},
			backendName: "backend1",
			wantErr:     true,
			errContains: "tool returned isError=true",
		},
		{
			name:        "isError true with text content",
			req:         &jsonrpc.Request{Method: "tools/call", Params: []byte(`{"name": "test-tool"}`)},
			msg:         &jsonrpc.Response{Result: []byte(`{"isError": true, "content": [{"type": "text", "text": "missing required parameter: owner"}]}`)},
			backendName: "backend1",
			wantErr:     true,
			errContains: "missing required parameter: owner",
		},
		{
			name:        "isError true with multiple text contents",
			req:         &jsonrpc.Request{Method: "tools/call", Params: []byte(`{"name": "test-tool"}`)},
			msg:         &jsonrpc.Response{Result: []byte(`{"isError": true, "content": [{"type": "text", "text": "error 1"}, {"type": "text", "text": "error 2"}]}`)},
			backendName: "backend1",
			wantErr:     true,
			errContains: "error 1; error 2",
		},
		{
			name:        "isError true with mixed content types",
			req:         &jsonrpc.Request{Method: "tools/call", Params: []byte(`{"name": "test-tool"}`)},
			msg:         &jsonrpc.Response{Result: []byte(`{"isError": true, "content": [{"type": "text", "text": "Error occurred"}, {"type": "text", "text": "Additional info"}]}`)},
			backendName: "backend1",
			wantErr:     true,
			errContains: "Error occurred; Additional info",
		},
		{
			name:        "isError true without tool name in params",
			req:         &jsonrpc.Request{Method: "tools/call", Params: []byte(`{}`)},
			msg:         &jsonrpc.Response{Result: []byte(`{"isError": true, "content": [{"type": "text", "text": "tool error"}]}`)},
			backendName: "backend1",
			wantErr:     true,
			errContains: "tool error",
		},
		{
			name:        "isError true with invalid params",
			req:         &jsonrpc.Request{Method: "tools/call", Params: []byte(`invalid json`)},
			msg:         &jsonrpc.Response{Result: []byte(`{"isError": true, "content": [{"type": "text", "text": "tool error"}]}`)},
			backendName: "backend1",
			wantErr:     true,
			errContains: "tool error",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			toolErr := checkToolCallError(tt.req, tt.msg, tt.backendName)
			if tt.wantErr {
				require.NotNil(t, toolErr)
				require.Contains(t, toolErr.Error(), tt.errContains)
				require.Equal(t, tt.backendName, toolErr.backend)
			} else {
				require.Nil(t, toolErr)
			}
		})
	}
}

func TestServePOST_InitializeRequest_ForwardsExtensions(t *testing.T) {
	const initializeWithExtensions = `{
"jsonrpc": "2.0",
"id": 1,
"result": {
"protocolVersion": "2025-06-18",
"capabilities": {
"tools": {"listChanged": true},
"extensions": {"io.modelcontextprotocol/ui": {}}
},
"serverInfo": {"name": "ui-backend", "version": "1.0.0"}
}
}`

	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(sessionIDHeader) == "" {
			w.Header().Set(sessionIDHeader, "test-session-123")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(initializeWithExtensions))
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(testServer.Close)

	proxy := newTestMCPProxy()
	proxy.backendListenerAddr = testServer.URL

	id, err := jsonrpc.MakeID("test-1")
	require.NoError(t, err)
	initReq := &jsonrpc.Request{Method: "initialize", ID: id, Params: []byte(`{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"c","version":"1"}}`)}
	body, err := jsonrpc.EncodeMessage(initReq)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(internalapi.MCPRouteHeader, "test-route")
	rr := httptest.NewRecorder()

	proxy.servePOST(rr, req)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	var resp struct {
		Result struct {
			Capabilities struct {
				Extensions map[string]any `json:"extensions"`
			} `json:"capabilities"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	require.Contains(t, resp.Result.Capabilities.Extensions, "io.modelcontextprotocol/ui")
}

// TestHandleToolCallRequest_PerBackendPrefixMode verifies that tools/call routes correctly
// for both Never-mode (bare name via index) and Always-mode (prefixed name via parsing).
func TestHandleToolCallRequest_PerBackendPrefixMode(t *testing.T) {
	tests := []struct {
		name        string
		toolName    string // as sent by the client
		wantBackend string
		wantTool    string // as forwarded to upstream
		wantStatus  int
	}{
		{
			name:        "bare name routed via route.neverModeToolIndex (Never mode backend)",
			toolName:    "search",
			wantBackend: "backend1",
			wantTool:    "search",
			wantStatus:  http.StatusOK,
		},
		{
			name:        "prefixed name routed via parsing (Always mode backend)",
			toolName:    "backend2__list",
			wantBackend: "backend2",
			wantTool:    "list",
			wantStatus:  http.StatusOK,
		},
		{
			name:       "unknown name — not in index, not parseable",
			toolName:   "unknown-tool",
			wantStatus: http.StatusBadRequest,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backendServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[]}}`))
			}))
			defer backendServer.Close()

			proxy := newTestMCPProxy()
			proxy.backendListenerAddr = backendServer.URL
			proxy.routes["test-route"].backends = map[filterapi.MCPBackendName]filterapi.MCPBackend{
				"backend1": {Name: "backend1", PrefixMode: filterapi.PrefixModeNever},
				"backend2": {Name: "backend2", PrefixMode: filterapi.PrefixModeAlways},
			}
			proxy.routes["test-route"].toolSelectors = nil
			// Simulate what LoadConfig would have computed for the Never-mode backend from its
			// declared toolSelector.include.
			proxy.routes["test-route"].neverModeToolIndex = map[string]string{"search": "backend1"}

			s := &session{
				route:  "test-route",
				reqCtx: proxy,
				perBackendSessions: map[filterapi.MCPBackendName]*compositeSessionEntry{
					"backend1": {backendName: "backend1"},
					"backend2": {backendName: "backend2"},
				},
			}

			w := httptest.NewRecorder()
			params := &mcp.CallToolParams{Name: tt.toolName}
			paramBytes, _ := json.Marshal(params)
			req := &jsonrpc.Request{Method: "tools/call", Params: paramBytes}

			_, _ = proxy.handleToolCallRequest(context.Background(), s, w, req, params, nil, &http.Request{})
			require.Equal(t, tt.wantStatus, w.Code)
		})
	}
}

// TestHandlePromptGetRequest_NeverModeBareName verifies that a bare prompt name resolves via
// route.neverModePromptIndex — a static, per-route config field — even for a session object
// that never went through a prompts/list fan-out (mergePromptsList). This is what makes
// PrefixMode=Never routing independent of any particular session's in-memory state: it works
// identically on the very first request as on the hundredth, and across separate sessions.
func TestHandlePromptGetRequest_NeverModeBareName(t *testing.T) {
	backendServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"messages":[]}}`))
	}))
	t.Cleanup(backendServer.Close)

	proxy := newTestMCPProxy()
	proxy.backendListenerAddr = backendServer.URL
	proxy.routes["test-route"].neverModePromptIndex = map[string]string{"greeting": "backend1"}

	// A brand new session that has never called prompts/list.
	s := &session{
		route:  "test-route",
		reqCtx: proxy,
		perBackendSessions: map[filterapi.MCPBackendName]*compositeSessionEntry{
			"backend1": {backendName: "backend1"},
		},
	}

	rr := httptest.NewRecorder()
	_, err := proxy.handlePromptGetRequest(t.Context(), s, rr, &jsonrpc.Request{}, &mcp.GetPromptParams{Name: "greeting"})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rr.Code)
}

// TestSingleBackendNeverMode_BareToolAndPromptRouting verifies that a single-backend route with
// PrefixMode=Never routes bare tool and prompt names (including names containing "__") directly
// to the sole backend without requiring toolSelector.include or promptSelector.include, while
// still enforcing exclude filters.
func TestSingleBackendNeverMode_BareToolAndPromptRouting(t *testing.T) {
	t.Run("tools/call routes bare name and name with double underscore", func(t *testing.T) {
		for _, toolName := range []string{"search", "ns__search"} {
			t.Run(toolName, func(t *testing.T) {
				var gotBackend, gotTool string
				backendServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					gotBackend = r.Header.Get(internalapi.MCPBackendHeader)
					body, _ := io.ReadAll(r.Body)
					var req struct {
						Params struct {
							Name string `json:"name"`
						} `json:"params"`
					}
					_ = json.Unmarshal(body, &req)
					gotTool = req.Params.Name
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[]}}`))
				}))
				t.Cleanup(backendServer.Close)

				proxy := newTestMCPProxy()
				proxy.backendListenerAddr = backendServer.URL
				proxy.routes["test-route"] = &mcpProxyConfigRoute{
					routePrefixMode: filterapi.PrefixModeNever,
					backends: map[filterapi.MCPBackendName]filterapi.MCPBackend{
						"solo": {Name: "solo"},
					},
					toolSelectors: map[filterapi.MCPBackendName]*toolSelector{
						"solo": {exclude: map[string]struct{}{"blocked": {}}},
					},
				}

				s := &session{
					route:  "test-route",
					reqCtx: proxy,
					perBackendSessions: map[filterapi.MCPBackendName]*compositeSessionEntry{
						"solo": {backendName: "solo", sessionID: "sess-1"},
					},
				}

				params := &mcp.CallToolParams{Name: toolName}
				paramBytes, err := json.Marshal(params)
				require.NoError(t, err)
				w := httptest.NewRecorder()
				_, callErr := proxy.handleToolCallRequest(t.Context(), s, w, &jsonrpc.Request{Method: "tools/call", Params: paramBytes}, params, nil, &http.Request{})
				require.NoError(t, callErr)
				require.Equal(t, http.StatusOK, w.Code)
				require.Equal(t, "solo", gotBackend)
				require.Equal(t, toolName, gotTool)

				// Excluded tool is still rejected.
				blockedParams := &mcp.CallToolParams{Name: "blocked"}
				blockedBytes, err := json.Marshal(blockedParams)
				require.NoError(t, err)
				wBlocked := httptest.NewRecorder()
				_, blockedErr := proxy.handleToolCallRequest(t.Context(), s, wBlocked, &jsonrpc.Request{Method: "tools/call", Params: blockedBytes}, blockedParams, nil, &http.Request{})
				require.ErrorIs(t, blockedErr, errInvalidToolName)
				require.Equal(t, http.StatusBadRequest, wBlocked.Code)
			})
		}
	})

	t.Run("prompts/get and completion/complete route bare prompt name", func(t *testing.T) {
		var gotPrompts []string
		backendServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			var req struct {
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			_ = json.Unmarshal(body, &req)
			if req.Method == "completion/complete" {
				var p mcp.CompleteParams
				_ = json.Unmarshal(req.Params, &p)
				gotPrompts = append(gotPrompts, p.Ref.Name)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"1","result":{"completion":{"values":[]}}}`))
				return
			}
			var p mcp.GetPromptParams
			_ = json.Unmarshal(req.Params, &p)
			gotPrompts = append(gotPrompts, p.Name)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"messages":[]}}`))
		}))
		t.Cleanup(backendServer.Close)

		proxy := newTestMCPProxy()
		proxy.backendListenerAddr = backendServer.URL
		proxy.routes["test-route"] = &mcpProxyConfigRoute{
			routePrefixMode: filterapi.PrefixModeNever,
			backends: map[filterapi.MCPBackendName]filterapi.MCPBackend{
				"solo": {Name: "solo"},
			},
			promptSelectors: map[filterapi.MCPBackendName]*toolSelector{
				"solo": {exclude: map[string]struct{}{"secret": {}}},
			},
		}

		s := &session{
			route:  "test-route",
			reqCtx: proxy,
			perBackendSessions: map[filterapi.MCPBackendName]*compositeSessionEntry{
				"solo": {backendName: "solo", sessionID: "sess-1"},
			},
		}

		rr := httptest.NewRecorder()
		_, err := proxy.handlePromptGetRequest(t.Context(), s, rr, &jsonrpc.Request{Method: "prompts/get"}, &mcp.GetPromptParams{Name: "ns__greeting"})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, rr.Code)

		reqID, _ := jsonrpc.MakeID("1")
		rrComp := httptest.NewRecorder()
		_, err = proxy.handleCompletionComplete(t.Context(), s, rrComp, &jsonrpc.Request{ID: reqID, Method: "completion/complete"}, &mcp.CompleteParams{
			Ref: &mcp.CompleteReference{Type: "ref/prompt", Name: "ns__greeting"},
		}, nil)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, rrComp.Code)

		require.Equal(t, []string{"ns__greeting", "ns__greeting"}, gotPrompts)

		// Excluded prompt is still rejected.
		rrBlocked := httptest.NewRecorder()
		_, err = proxy.handlePromptGetRequest(t.Context(), s, rrBlocked, &jsonrpc.Request{Method: "prompts/get"}, &mcp.GetPromptParams{Name: "secret"})
		require.ErrorIs(t, err, errInvalidPromptName)
		require.Equal(t, http.StatusBadRequest, rrBlocked.Code)
	})
}

// TestMCPProxy_handleCompletionComplete_NeverModeBareName verifies that "ref/prompt" completion
// requests resolve a bare prompt name via route.neverModePromptIndex, the same static index
// handlePromptGetRequest consults, instead of requiring the "<backend>__" prefix. This closes
// the gap where completion/complete previously always assumed a prefixed name even when the
// referenced prompt was declared bare under PrefixMode=Never.
func TestMCPProxy_handleCompletionComplete_NeverModeBareName(t *testing.T) {
	reqID, _ := jsonrpc.MakeID("id")

	proxy := newTestMCPProxy()
	proxy.routes["test-route"].neverModePromptIndex = map[string]string{"my-prompt": "backend1"}

	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		reqRaw, err := jsonrpc.DecodeMessage(body)
		require.NoError(t, err)
		req, ok := reqRaw.(*jsonrpc.Request)
		require.True(t, ok)

		var params mcp.CompleteParams
		require.NoError(t, json.Unmarshal(req.Params, &params))
		require.NotNil(t, params.Ref)
		// The bare name must be forwarded to the backend unprefixed.
		require.Equal(t, "my-prompt", params.Ref.Name)

		resp := &jsonrpc.Response{ID: reqID}
		resp.Result, _ = json.Marshal(&mcp.CompleteResult{})
		respBody, err := jsonrpc.EncodeMessage(resp)
		require.NoError(t, err)

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(respBody)
	}))
	t.Cleanup(testServer.Close)
	proxy.backendListenerAddr = testServer.URL

	rr := httptest.NewRecorder()
	_, err := proxy.handleCompletionComplete(t.Context(), &session{
		reqCtx: proxy,
		perBackendSessions: map[filterapi.MCPBackendName]*compositeSessionEntry{
			"backend1": {sessionID: "test-session"},
		},
		route: "test-route",
	}, rr, &jsonrpc.Request{ID: reqID, Method: "completion/complete"}, &mcp.CompleteParams{
		Ref: &mcp.CompleteReference{Type: "ref/prompt", Name: "my-prompt"},
	}, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rr.Code)
}

// TestHandlePromptGetRequest_PromptSelector verifies that prompts filtered out by the backend's
// promptSelector cannot be fetched directly via prompts/get, even though the client knows the
// name. Allowed prompts on the same backend must still be routed.
func TestHandlePromptGetRequest_PromptSelector(t *testing.T) {
	var hits atomic.Int32
	backendServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"messages":[]}}`))
	}))
	t.Cleanup(backendServer.Close)

	proxy := newTestMCPProxy()
	proxy.backendListenerAddr = backendServer.URL
	proxy.routes["test-route"].promptSelectors = map[filterapi.MCPBackendName]*toolSelector{
		"backend1": {
			exclude:        map[string]struct{}{"private_prompt": {}},
			excludeRegexps: []*regexp.Regexp{regexp.MustCompile("^secret_.*")},
		},
	}
	s := &session{
		route:  "test-route",
		reqCtx: proxy,
		perBackendSessions: map[filterapi.MCPBackendName]*compositeSessionEntry{
			"backend1": {backendName: "backend1"},
		},
	}

	for _, name := range []string{"backend1__private_prompt", "backend1__secret_stuff"} {
		t.Run(name, func(t *testing.T) {
			rr := httptest.NewRecorder()
			_, err := proxy.handlePromptGetRequest(t.Context(), s, rr, &jsonrpc.Request{}, &mcp.GetPromptParams{Name: name})
			require.ErrorIs(t, err, errInvalidPromptName)
			require.Equal(t, http.StatusBadRequest, rr.Code)
			require.Equal(t, "text/plain; charset=utf-8", rr.Header().Get("Content-Type"))
			require.Contains(t, rr.Body.String(), "invalid prompt name")
			require.NotContains(t, rr.Body.String(), "jsonrpc")
		})
	}
	require.Zero(t, hits.Load(), "excluded prompts must not be forwarded to the backend")

	rr := httptest.NewRecorder()
	_, err := proxy.handlePromptGetRequest(t.Context(), s, rr, &jsonrpc.Request{}, &mcp.GetPromptParams{Name: "backend1__public_prompt"})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rr.Code)
	require.Equal(t, int32(1), hits.Load())
}

// TestMCPProxy_handleCompletionComplete_PromptSelector verifies that "ref/prompt" completion
// requests honor the backend's promptSelector the same way prompts/get does.
func TestMCPProxy_handleCompletionComplete_PromptSelector(t *testing.T) {
	reqID, _ := jsonrpc.MakeID("id")
	var hits atomic.Int32
	backendServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		resp := &jsonrpc.Response{ID: reqID}
		resp.Result, _ = json.Marshal(&mcp.CompleteResult{})
		respBody, _ := jsonrpc.EncodeMessage(resp)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(respBody)
	}))
	t.Cleanup(backendServer.Close)

	proxy := newTestMCPProxy()
	proxy.backendListenerAddr = backendServer.URL
	proxy.routes["test-route"].promptSelectors = map[filterapi.MCPBackendName]*toolSelector{
		"backend1": {include: map[string]struct{}{"public_prompt": {}}},
	}
	s := &session{
		reqCtx: proxy,
		perBackendSessions: map[filterapi.MCPBackendName]*compositeSessionEntry{
			"backend1": {sessionID: "test-session"},
		},
		route: "test-route",
	}

	rr := httptest.NewRecorder()
	_, err := proxy.handleCompletionComplete(t.Context(), s, rr, &jsonrpc.Request{ID: reqID, Method: "completion/complete"}, &mcp.CompleteParams{
		Ref: &mcp.CompleteReference{Type: "ref/prompt", Name: "backend1__private_prompt"},
	}, nil)
	require.ErrorIs(t, err, errInvalidPromptName)
	require.Equal(t, http.StatusBadRequest, rr.Code)
	require.Equal(t, "text/plain; charset=utf-8", rr.Header().Get("Content-Type"))
	require.Contains(t, rr.Body.String(), "invalid prompt name")
	require.NotContains(t, rr.Body.String(), "jsonrpc")
	require.Zero(t, hits.Load(), "excluded prompts must not be forwarded to the backend")

	rr = httptest.NewRecorder()
	_, err = proxy.handleCompletionComplete(t.Context(), s, rr, &jsonrpc.Request{ID: reqID, Method: "completion/complete"}, &mcp.CompleteParams{
		Ref: &mcp.CompleteReference{Type: "ref/prompt", Name: "backend1__public_prompt"},
	}, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rr.Code)
	require.Equal(t, int32(1), hits.Load())
}
