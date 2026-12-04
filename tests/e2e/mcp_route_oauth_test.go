// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package e2e

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/tests/internal/e2elib"
	"github.com/envoyproxy/ai-gateway/tests/internal/testmcp"
)

// mcpAuthTransport is an http.RoundTripper that adds Authorization header to requests
// for testing OAuth protected MCP endpoint.
type mcpAuthTransport struct {
	token string
	base  http.RoundTripper
}

const validMCPRouteOAuthToken = "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCIsImtpZCI6ImI1MjBiM2MyYzRiZDc1YTEwZTljZWJjOTU3NjkzM2RjIn0.eyJzdWIiOiIxMjM0NTY3ODkwIiwibmFtZSI6IkpvaG4gRG9lIiwiYWRtaW4iOnRydWUsImlhdCI6MTUxNjIzOTAyMiwiaXNzIjoiaHR0cHM6Ly9hdXRoLXNlcnZlci5leGFtcGxlLmNvbSJ9.Ri7Dglgpp_BJV-T6pCwvp6aj6JE-vd0sk_6teVp5SkayZalI1FwM3xNcCAhuKd5AswynXC0tTvqBHdo3G7l3P-__KSua0YcwzOe3VRh0cVKaV0NDC8hVivDOf9GET_YT5IyxT1HQDzc9M9s77nStTSva_u4QDHr_jjlulVVisy77aQIkbG4GP_K4OJYr3fnZVOOTOPgA55-xm-VPRn2MlkT1Y9z6pFvyeZTl-xj2OY4E-d5EMETRUWFQMUs5AQpzTZtqnzfrdmRZ2haSjkwLej7iZ2uirXMaFnc0qMCVYhROHRKMny6akP6u77cZ9QdFwatltL0sQceMCqAXZbFyLBlKXI3uEOLOFCnnUMWnVqsQjLO4vODnw2ih4TeTArEi2maLadGk5zZTCsw3wKEdLdO89dtfVXeWvyd3xYDgDoPNhyJDGl5gU5dU4hUg5_4uCb8Sg-pW4xYF64K_Oa0iNS3z1-zYtyZ1B4Ftu2pbxmsHLkxp3SxoOzueFft8m0q3" //nolint:gosec // Test JWT token

// RoundTrip implements [http.RoundTripper.RoundTrip].
func (t *mcpAuthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req.Header.Set("Authorization", "Bearer "+t.token)
	return t.base.RoundTrip(req)
}

func TestMCPRouteOAuth(t *testing.T) {
	e2elib.SkipIfMergeBackends(t)
	const manifest = "testdata/mcp_route_oauth.yaml"
	require.NoError(t, e2elib.KubectlApplyManifest(t.Context(), manifest))
	t.Cleanup(func() {
		_ = e2elib.KubectlDeleteManifest(context.Background(), manifest)
	})

	const egSelector = "gateway.envoyproxy.io/owning-gateway-name=mcp-gateway-oauth"
	e2elib.RequireWaitForGatewayPodReady(t, egSelector)

	fwd := e2elib.RequireNewHTTPPortForwarder(t, e2elib.EnvoyGatewayNamespace, egSelector, e2elib.EnvoyGatewayDefaultServicePort)
	defer fwd.Kill()

	// Use plain HTTP client to test WWW-Authenticate header.
	httpClient := &http.Client{
		Timeout: 10 * time.Second,
	}

	t.Run("with valid token using MCP client", func(t *testing.T) {
		// Create HTTP client with Authorization header.
		authHTTPClient := &http.Client{
			Timeout: 10 * time.Second,
			Transport: &mcpAuthTransport{
				token: validMCPRouteOAuthToken,
				base:  http.DefaultTransport,
			},
		}

		// Create an MCP client and connect to the server over Streamable HTTP.
		client := mcp.NewClient(&mcp.Implementation{Name: "demo-http-client", Version: "0.1.0"}, nil)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		t.Cleanup(cancel)

		var sess *mcp.ClientSession
		require.Eventually(t, func() bool {
			var err error
			sess, err = client.Connect(
				ctx,
				&mcp.StreamableClientTransport{
					Endpoint: fmt.Sprintf("%s/mcp", fwd.Address()),
					// Use HTTP client that adds Authorization header.
					HTTPClient: authHTTPClient,
				}, nil)
			if err != nil {
				t.Logf("failed to connect to MCP server: %v", err)
				return false
			}
			return true
		}, 30*time.Second, 100*time.Millisecond, "failed to connect to MCP server")
		t.Cleanup(func() { _ = sess.Close() })

		// List tools to verify authenticated connection works.
		tools, err := sess.ListTools(ctx, &mcp.ListToolsParams{})
		require.NoError(t, err)
		require.NotEmpty(t, tools.Tools, "Should have tools available with authenticated connection")

		t.Logf("Successfully connected with valid token and retrieved %d tools", len(tools.Tools))
	})

	t.Run("claim headers forwarded to backend", func(t *testing.T) {
		// This test validates that JWT claims configured via claimToHeaders are extracted
		// and forwarded to the backend MCP server. The backend has TEST_EXPECTED_CLAIM_HEADERS
		// set, so its middleware will reject any request missing the expected claim headers.
		authHTTPClient := &http.Client{
			Timeout: 10 * time.Second,
			Transport: &mcpAuthTransport{
				token: validMCPRouteOAuthToken,
				base:  http.DefaultTransport,
			},
		}

		client := mcp.NewClient(&mcp.Implementation{Name: "demo-http-client", Version: "0.1.0"}, nil)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		t.Cleanup(cancel)

		var sess *mcp.ClientSession
		require.Eventually(t, func() bool {
			var err error
			sess, err = client.Connect(
				ctx,
				&mcp.StreamableClientTransport{
					Endpoint:   fmt.Sprintf("%s/mcp", fwd.Address()),
					HTTPClient: authHTTPClient,
				}, nil)
			if err != nil {
				t.Logf("failed to connect to MCP server: %v", err)
				return false
			}
			return true
		}, 30*time.Second, 100*time.Millisecond, "failed to connect to MCP server")
		t.Cleanup(func() { _ = sess.Close() })

		// Discover the full prefixed tool name from the server.
		tools, err := sess.ListTools(ctx, &mcp.ListToolsParams{})
		require.NoError(t, err)
		var echoTool string
		for _, tool := range tools.Tools {
			if strings.HasSuffix(tool.Name, "__echo") {
				echoTool = tool.Name
				break
			}
		}
		require.NotEmpty(t, echoTool, "echo tool not found")

		// Call the echo tool — if claim headers are missing or wrong, the backend
		// middleware will reject the request and this call will fail.
		const hello = "claim-header-test"
		result, err := sess.CallTool(ctx, &mcp.CallToolParams{
			Name:      echoTool,
			Arguments: testmcp.ToolEchoArgs{Text: hello},
		})
		require.NoError(t, err)
		require.False(t, result.IsError, "echo tool should succeed when claim headers are forwarded")
		t.Logf("echo tool result: %+v", result)
	})

	t.Run("without token using MCP client", func(t *testing.T) {
		// Create an MCP client and connect to the server over Streamable HTTP.
		client := mcp.NewClient(&mcp.Implementation{Name: "demo-http-client", Version: "0.1.0"}, nil)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		t.Cleanup(cancel)

		var sess *mcp.ClientSession
		require.Eventually(t, func() bool {
			var err error
			sess, err = client.Connect(
				ctx,
				&mcp.StreamableClientTransport{
					Endpoint: fmt.Sprintf("%s/mcp", fwd.Address()),
				}, nil)
			if err != nil {
				if strings.Contains(err.Error(), "Unauthorized") {
					t.Logf("got expected Unauthorized error: %v", err)
					return true
				}
				t.Logf("failed to connect to MCP server: %v", err)
				return false
			}
			return false
		}, 30*time.Second, 100*time.Millisecond, "failed to connect to MCP server")
		t.Cleanup(func() {
			if sess != nil {
				_ = sess.Close()
			}
		})
	})

	t.Run("WWW-Authenticate header on unauthorized access", func(t *testing.T) {
		// Make request to MCP endpoint without authentication.
		mcpURL := fmt.Sprintf("%s/mcp", fwd.Address())

		req, err := http.NewRequestWithContext(t.Context(), "GET", mcpURL, nil)
		require.NoError(t, err)

		resp, err := httpClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()

		// Should get 401 Unauthorized.
		require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
		t.Logf("Received expected 401 Unauthorized response: %v", *resp)

		// Validate WWW-Authenticate header is present.
		wwwAuthHeader := resp.Header.Get("WWW-Authenticate")
		require.NotEmpty(t, wwwAuthHeader, "WWW-Authenticate header should be present on 401 response")

		// Validate WWW-Authenticate header contains Bearer scheme.
		require.Contains(t, wwwAuthHeader, "Bearer", "WWW-Authenticate header should contain Bearer scheme")

		// Validate WWW-Authenticate header contains resource_metadata parameter.
		require.Contains(t, wwwAuthHeader, `resource_metadata="https://foo.bar.com/.well-known/oauth-protected-resource/mcp"`,
			"WWW-Authenticate header should contain resource_metadata parameter")
		t.Logf("WWW-Authenticate header: %s", wwwAuthHeader)

		// Validate WWW-Authenticate header contains scope parameter.
		require.Contains(t, wwwAuthHeader, `scope="echo sum countdown"`, "WWW-Authenticate header should contain scope parameter")
		t.Logf("WWW-Authenticate header: %s", wwwAuthHeader)
	})

	// mcp-route-oauth-derived omits protectedResourceMetadata.resource, so the identifier names
	// the address this test actually reached: a port-forward on a port picked at run time, which
	// no statically configured value could ever have matched. The 401 challenge is the only
	// surface where Envoy performs the substitution, since its JWT filter rejects the request
	// before the MCP proxy sees it, so this is the only place that expansion is proven to work.
	t.Run("resource identifier derived from the request", func(t *testing.T) {
		t.Run("metadata document", func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), "GET",
				fmt.Sprintf("%s/.well-known/oauth-protected-resource/mcp-derived", fwd.Address()), nil)
			require.NoError(t, err)

			resp, err := httpClient.Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()

			require.Equal(t, http.StatusOK, resp.StatusCode)
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)

			var metadata map[string]interface{}
			require.NoError(t, json.Unmarshal(body, &metadata))
			require.Equal(t, fwd.Address()+"/mcp-derived", metadata["resource"],
				"Resource should be derived from the request")
			require.Equal(t, "example-resource-derived", metadata["resource_name"])

			// The document names this request's host. A cache that stores the path alone
			// must not keep it.
			require.Equal(t, "no-store", resp.Header.Get("Cache-Control"))
			requireMetadataCORSHeaders(t, resp)
		})

		// One MCPRoute must advertise the correct identifier on every address it is reachable
		// on. That rests on Envoy forwarding the downstream authority to the MCP proxy
		// unchanged, which only an end-to-end request can show: a host rewrite on the
		// generated Backend route would silently pin every response to one authority, and the
		// unit tests drive the proxy directly so they would not notice.
		for _, host := range []string{"api.example.com", "tenant-b.example.com:8443"} {
			t.Run("identifier tracks the request authority "+host, func(t *testing.T) {
				req, err := http.NewRequestWithContext(t.Context(), "GET",
					fmt.Sprintf("%s/.well-known/oauth-protected-resource/mcp-derived", fwd.Address()), nil)
				require.NoError(t, err)
				req.Host = host

				resp, err := httpClient.Do(req)
				require.NoError(t, err)
				defer resp.Body.Close()

				require.Equal(t, http.StatusOK, resp.StatusCode)
				body, err := io.ReadAll(resp.Body)
				require.NoError(t, err)

				var metadata map[string]interface{}
				require.NoError(t, json.Unmarshal(body, &metadata))
				// The port-forward speaks plain HTTP, so Envoy sets x-forwarded-proto: http.
				require.Equal(t, "http://"+host+"/mcp-derived", metadata["resource"],
					"Resource should name the authority this request used")
			})
		}

		t.Run("401 challenge", func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), "GET", fmt.Sprintf("%s/mcp-derived", fwd.Address()), nil)
			require.NoError(t, err)

			resp, err := httpClient.Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()

			require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
			wwwAuthHeader := resp.Header.Get("WWW-Authenticate")
			require.Contains(t, wwwAuthHeader,
				fmt.Sprintf(`resource_metadata="%s/.well-known/oauth-protected-resource/mcp-derived"`, fwd.Address()),
				"Envoy should expand the substitution format string into the request authority")
			t.Logf("WWW-Authenticate header: %s", wwwAuthHeader)
		})
	})

	// The proxy interpolates the request Host into the identifier without checking it against
	// the MCPRoute's hostnames. That is safe only because Envoy enforces them first: the
	// well-known rule is on the hostname-scoped HTTPRoute, so a foreign Host must not reach the
	// proxy at all. A host rewrite or a host-less generated route would break that silently.
	t.Run("derived identifier is limited to the route hostnames", func(t *testing.T) {
		metadataURL := fmt.Sprintf("%s/.well-known/oauth-protected-resource/mcp-hostnames", fwd.Address())
		get := func(host string) (int, map[string]interface{}) {
			req, err := http.NewRequestWithContext(t.Context(), "GET", metadataURL, nil)
			require.NoError(t, err)
			req.Host = host
			resp, err := httpClient.Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			var metadata map[string]interface{}
			if resp.StatusCode == http.StatusOK {
				require.NoError(t, json.Unmarshal(body, &metadata))
			}
			return resp.StatusCode, metadata
		}

		require.Eventually(t, func() bool {
			status, metadata := get("mcp.example.com")
			if status != http.StatusOK {
				t.Logf("waiting for hostname-scoped metadata route: status %d", status)
				return false
			}
			require.Equal(t, "http://mcp.example.com/mcp-hostnames", metadata["resource"])
			require.Equal(t, "example-resource-hostnames", metadata["resource_name"])
			return true
		}, 30*time.Second, 200*time.Millisecond)

		for _, host := range []string{"attacker.example.com", strings.TrimPrefix(fwd.Address(), "http://")} {
			status, metadata := get(host)
			require.Equal(t, http.StatusNotFound, status,
				"Host %q is outside the route's hostnames and must not be served a document naming it", host)
			require.Nil(t, metadata)
		}
	})

	// A derived identifier is interpolated, unescaped, in three places. The 401 challenge uses
	// an Envoy substitution format string. The metadata document and the 403 insufficient_scope
	// challenge are both built in the MCP proxy from the same request authority. All three rest
	// on Envoy rejecting an authority that could break out of the surrounding syntax. Pin that
	// assumption rather than trust it: if it ever stops holding, a client-supplied Host could
	// inject an auth-param into a challenge, or a JSON key such as authorization_servers into
	// the document, which would point clients at an attacker-chosen authorization server. The
	// cases below are the two that can be reached without a session. A pinned resource never
	// interpolates the authority.
	t.Run("a Host that could break out of the advertised syntax is rejected", func(t *testing.T) {
		// A quote is the character that matters: it terminates the quoted auth-param in
		// WWW-Authenticate and the JSON string literal in the metadata document.
		const craftedHost = `evil"injected`

		for _, tc := range []struct {
			name string
			path string
		}{
			{"metadata document", "/.well-known/oauth-protected-resource/mcp-derived"},
			{"401 challenge", "/mcp-derived"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				status, raw := rawRequestWithHost(t, fwd.Address(), tc.path, craftedHost)
				t.Logf("status=%d response=%q", status, raw)

				if status >= 400 && status < 500 {
					// Expected: Envoy refused the authority before anything interpolated it.
					return
				}

				// Anything else means the crafted authority reached the response. Fail with
				// what came back, since the remedy differs depending on where it surfaced.
				require.NotContains(t, raw, craftedHost,
					"gateway accepted an authority containing a quote and reflected it; "+
						"the advertised resource identifier is injectable and must be escaped "+
						"rather than interpolated")
				require.Failf(t, "unexpected status",
					"expected the gateway to reject Host %q with 4xx, got %d", craftedHost, status)
			})
		}
	})

	t.Run("OAuth protected resource metadata endpoint", func(t *testing.T) {
		// Test the OAuth protected resource metadata endpoint (2025-06-18 spec).
		metadataURLWithSuffix := fmt.Sprintf("%s/.well-known/oauth-protected-resource/mcp", fwd.Address())

		req, err := http.NewRequestWithContext(t.Context(), "GET", metadataURLWithSuffix, nil)
		require.NoError(t, err)

		resp, err := httpClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()

		// Should get 200 OK (metadata endpoint should be publicly accessible).
		require.Equal(t, http.StatusOK, resp.StatusCode)

		// Should return JSON content.
		contentType := resp.Header.Get("Content-Type")
		require.Contains(t, contentType, "application/json", "Metadata endpoint should return JSON")

		// Parse and validate the JSON response structure.
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)

		var metadata map[string]interface{}
		err = json.Unmarshal(body, &metadata)
		require.NoError(t, err)

		// Validate required fields are present.
		require.Contains(t, metadata, "resource", "Metadata should contain resource field")
		require.Contains(t, metadata, "authorization_servers", "Metadata should contain authorization_servers field")
		require.Contains(t, metadata, "bearer_methods_supported", "Metadata should contain bearer_methods_supported field")
		require.Contains(t, metadata, "scopes_supported", "Metadata should contain scopes_supported field")

		// Validate field values match expected configuration.
		require.Equal(t, "https://foo.bar.com/mcp", metadata["resource"], "Resource should match configured value")

		// A pinned resource makes the response request-independent, exactly as the static
		// direct response this replaced was, so it must not acquire a Cache-Control header.
		require.Empty(t, resp.Header.Get("Cache-Control"))
		requireMetadataCORSHeaders(t, resp)

		authServers, ok := metadata["authorization_servers"].([]interface{})
		require.True(t, ok, "authorization_servers should be an array")
		require.Len(t, authServers, 1, "Should have one authorization server")
		require.Equal(t, "https://auth-server.example.com", authServers[0], "Authorization server should match configured value")

		bearerMethods, ok := metadata["bearer_methods_supported"].([]interface{})
		require.True(t, ok, "bearer_methods_supported should be an array")
		require.Contains(t, bearerMethods, "header", "Should support header bearer method")

		scopes, ok := metadata["scopes_supported"].([]interface{})
		require.True(t, ok, "scopes_supported should be an array")
		expectedScopes := []string{"echo", "sum", "countdown"}
		for _, expectedScope := range expectedScopes {
			require.Contains(t, scopes, expectedScope, "Should contain expected scope: %s", expectedScope)
		}

		// The configured value wins over anything derivable from the request, which is the
		// whole point of pinning it: a deployment fronted by something that rewrites the
		// externally visible URL keeps advertising the identifier the operator chose.
		req, err = http.NewRequestWithContext(t.Context(), "GET", metadataURLWithSuffix, nil)
		require.NoError(t, err)
		req.Host = "api.example.com"

		resp, err = httpClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()

		require.Equal(t, http.StatusOK, resp.StatusCode)
		body, err = io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(body, &metadata))
		require.Equal(t, "https://foo.bar.com/mcp", metadata["resource"],
			"A pinned resource must not follow the request authority")

		metadataURLWithoutSuffix := fmt.Sprintf("%s/.well-known/oauth-protected-resource", fwd.Address())
		req, err = http.NewRequestWithContext(t.Context(), "GET", metadataURLWithoutSuffix, nil)
		require.NoError(t, err)

		resp, err = httpClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()

		// We can't expose these resource at the root, because there may be multiple MCP routes with different OAuth settings, so we need
		// to rely on clients properly implementing the spec and using this value returned in the header.
		// We validate that we are not exposing this route.
		require.Equal(t, http.StatusNotFound, resp.StatusCode)
	})

	t.Run("OAuth authorization server metadata endpoints", func(t *testing.T) {
		// Test the rest of endpoints
		// We can't expose these resource at the root, because there may be multiple MCP routes with different OAuth settings, so we need
		// to rely on clients properly implementing the spec and using this value returned in the header.
		// We validate that each endpoint is properly exposed
		for wellknownEndpoint, wantStatusCode := range map[string]int{
			fmt.Sprintf("%s/.well-known/oauth-authorization-server/mcp", fwd.Address()): http.StatusOK,
			fmt.Sprintf("%s/.well-known/oauth-authorization-server", fwd.Address()):     http.StatusNotFound,
			fmt.Sprintf("%s/.well-known/openid-configuration/mcp", fwd.Address()):       http.StatusOK,
			fmt.Sprintf("%s/.well-known/openid-configuration", fwd.Address()):           http.StatusNotFound,
		} {
			t.Run(wellknownEndpoint, func(t *testing.T) {
				req, err := http.NewRequestWithContext(t.Context(), "GET", wellknownEndpoint, nil)
				require.NoError(t, err)

				resp, err := httpClient.Do(req)
				require.NoError(t, err)
				t.Cleanup(func() { _ = resp.Body.Close() })

				// Verify that the status code is the desired one
				require.Equal(t, wantStatusCode, resp.StatusCode)
				if wantStatusCode != http.StatusOK {
					return
				}

				// Should return JSON content.
				contentType := resp.Header.Get("Content-Type")
				require.Contains(t, contentType, "application/json", "Auth server metadata endpoint should return JSON")

				// Parse and validate the JSON response structure.
				body, err := io.ReadAll(resp.Body)
				require.NoError(t, err)

				var authServerMetadata map[string]interface{}
				err = json.Unmarshal(body, &authServerMetadata)
				require.NoError(t, err)

				// Validate required fields are present according to RFC 8414.
				require.Contains(t, authServerMetadata, "issuer", "Metadata should contain issuer field")
				require.Contains(t, authServerMetadata, "authorization_endpoint", "Metadata should contain authorization_endpoint field")
				require.Contains(t, authServerMetadata, "token_endpoint", "Metadata should contain token_endpoint field")
				require.Contains(t, authServerMetadata, "jwks_uri", "Metadata should contain jwks_uri field")
				require.Contains(t, authServerMetadata, "scopes_supported", "Metadata should contain scopes_supported field")
				require.Contains(t, authServerMetadata, "response_types_supported", "Metadata should contain response_types_supported field")
				require.Contains(t, authServerMetadata, "grant_types_supported", "Metadata should contain grant_types_supported field")
				require.Contains(t, authServerMetadata, "code_challenge_methods_supported", "Metadata should contain code_challenge_methods_supported field")

				// Validate field values match expected configuration.
				require.Equal(t, "https://auth-server.example.com", authServerMetadata["issuer"], "Issuer should match configured authorization server")
				require.Contains(t, authServerMetadata["authorization_endpoint"], "https://auth-server.example.com", "Authorization endpoint should be correctly constructed")
				require.Contains(t, authServerMetadata["token_endpoint"], "https://auth-server.example.com", "Token endpoint should be correctly constructed")
				require.Contains(t, authServerMetadata["jwks_uri"], "https://auth-server.example.com", "JWKS URI should be correctly constructed")

				// Validate supported features for OAuth 2.1/PKCE.
				responseTypes, ok := authServerMetadata["response_types_supported"].([]interface{})
				require.True(t, ok, "response_types_supported should be an array")
				require.Contains(t, responseTypes, "code", "Should support authorization code flow")

				grantTypes, ok := authServerMetadata["grant_types_supported"].([]interface{})
				require.True(t, ok, "grant_types_supported should be an array")
				require.Contains(t, grantTypes, "authorization_code", "Should support authorization_code grant type")

				codeChallengeMethods, ok := authServerMetadata["code_challenge_methods_supported"].([]interface{})
				require.True(t, ok, "code_challenge_methods_supported should be an array")
				require.Contains(t, codeChallengeMethods, "S256", "Should support S256 PKCE method")

				scopes, ok := authServerMetadata["scopes_supported"].([]interface{})
				require.True(t, ok, "scopes_supported should be an array")
				expectedScopes := []string{"echo", "sum", "countdown"}
				for _, expectedScope := range expectedScopes {
					require.Contains(t, scopes, expectedScope, "Should contain expected scope: %s", expectedScope)
				}
			})
		}
	})

	t.Run("Invalid token should return WWW-Authenticate", func(t *testing.T) {
		// Test with invalid/malformed token.
		mcpURL := fmt.Sprintf("%s/mcp", fwd.Address())

		req, err := http.NewRequestWithContext(t.Context(), "GET", mcpURL, nil)
		require.NoError(t, err)

		// Add invalid bearer token.
		req.Header.Set("Authorization", "Bearer invalid-token")

		resp, err := httpClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()

		// Should still get 401 Unauthorized.
		require.Equal(t, http.StatusUnauthorized, resp.StatusCode)

		// Validate WWW-Authenticate header is present.
		wwwAuthHeader := resp.Header.Get("WWW-Authenticate")
		require.NotEmpty(t, wwwAuthHeader, "WWW-Authenticate header should be present on 401 response")

		// Validate WWW-Authenticate header contains Bearer scheme.
		require.Contains(t, wwwAuthHeader, "Bearer", "WWW-Authenticate header should contain Bearer scheme")

		// Validate WWW-Authenticate header contains resource_metadata parameter.
		require.Contains(t, wwwAuthHeader, `resource_metadata="https://foo.bar.com/.well-known/oauth-protected-resource/mcp"`,
			"WWW-Authenticate header should contain resource_metadata parameter")
		t.Logf("WWW-Authenticate header: %s", wwwAuthHeader)

		// Validate WWW-Authenticate header contains scope parameter.
		require.Contains(t, wwwAuthHeader, `scope="echo sum countdown"`, "WWW-Authenticate header should contain scope parameter")
		t.Logf("WWW-Authenticate header: %s", wwwAuthHeader)
	})
}

// requireMetadataCORSHeaders asserts the CORS headers the MCP proxy puts on the protected
// resource metadata document. Browser-based MCP clients, the MCP inspector among them, fetch
// it cross-origin and send mcp-protocol-version, so narrowing these would break them. The
// HTTPRouteFilter direct response this replaced set exactly these three.
func requireMetadataCORSHeaders(t *testing.T, resp *http.Response) {
	t.Helper()
	require.Equal(t, "*", resp.Header.Get("Access-Control-Allow-Origin"))
	require.Equal(t, "GET", resp.Header.Get("Access-Control-Allow-Methods"))
	require.Equal(t, "mcp-protocol-version", resp.Header.Get("Access-Control-Allow-Headers"))
}

// rawRequestWithHost writes a request over a plain TCP connection so that the Host header is
// sent exactly as given. net/http validates outbound Host values, which would reject the
// crafted authority client-side and mask what the gateway does with it — and the gateway's
// behaviour is the whole point of the check.
func rawRequestWithHost(t *testing.T, address, path, host string) (int, string) {
	t.Helper()

	u, err := url.Parse(address)
	require.NoError(t, err)

	conn, err := net.DialTimeout("tcp", u.Host, 15*time.Second)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	require.NoError(t, conn.SetDeadline(time.Now().Add(30*time.Second)))

	_, err = fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", path, host)
	require.NoError(t, err)

	// Read the whole exchange first so the raw bytes are available for the assertion message
	// even when the response is not parseable as HTTP.
	rawBytes, err := io.ReadAll(conn)
	var timedOut bool
	if err != nil && !errors.Is(err, io.EOF) {
		var netErr net.Error
		timedOut = errors.As(err, &netErr) && netErr.Timeout()
		// A reset after an error response is normal; report what arrived before it.
		t.Logf("read error after %d bytes: %v", len(rawBytes), err)
	}
	raw := string(rawBytes)
	if raw == "" {
		// Distinguish a refusal from a hang. Closing the connection without replying is a
		// rejection and counts as a pass, but timing out proves nothing either way and must
		// not be mistaken for one.
		require.Falsef(t, timedOut,
			"gateway neither replied nor closed the connection for Host %q; result is inconclusive", host)
		return http.StatusBadRequest, raw
	}

	resp, err := http.ReadResponse(bufio.NewReader(strings.NewReader(raw)), nil)
	if err != nil {
		t.Logf("response was not parseable as HTTP: %v", err)
		return 0, raw
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode, raw
}
