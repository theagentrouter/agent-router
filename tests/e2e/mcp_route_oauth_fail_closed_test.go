// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package e2e

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/tests/internal/e2elib"
)

// TestMCPRouteOAuthFailsClosed verifies that an MCPRoute with OAuth is never served without JWT
// validation. While one of its backends keeps the reconcile from completing (its API key Secret is
// missing) the route is NotAccepted, yet requests without a token and with a forged alg=none token
// are rejected with 401 and a signed token is served. Once the Secret exists the route is Accepted and
// the same holds. The route's authorization rule allows the scope the forged token carries, so the
// forged token is rejected only because Envoy validates the signature before the MCP proxy reads the
// claims; without the SecurityPolicy the proxy would authorize it.
func TestMCPRouteOAuthFailsClosed(t *testing.T) {
	const (
		manifest  = "testdata/mcp_route_oauth_fail_closed.yaml"
		routeName = "mcp-route-oauth-fc"
		secret    = "oauth-fc-missing-secret"
	)
	require.NoError(t, e2elib.KubectlApplyManifest(t.Context(), manifest))
	t.Cleanup(func() {
		_ = e2elib.Kubectl(context.Background(), "delete", "secret", secret, "-n", "default", "--ignore-not-found").Run()
		_ = e2elib.KubectlDeleteManifest(context.Background(), manifest)
	})

	const egSelector = "gateway.envoyproxy.io/owning-gateway-name=mcp-gateway-oauth-fc"
	e2elib.RequireWaitForGatewayPodReady(t, egSelector)
	e2elib.RequireWaitForPodReady(t, "default", "app=testmcpserver-oauth-fc")
	fwd := e2elib.RequireNewHTTPPortForwarder(t, e2elib.EnvoyGatewayNamespace, egSelector, e2elib.EnvoyGatewayDefaultServicePort)
	defer fwd.Kill()
	endpoint := fwd.Address() + "/mcp-oauth-fc"

	forged := makeForgedNoneJWT(t, "echo")
	signed := makeSignedJWT(t, "echo")

	// requireRejected keeps connecting with the given token until the gateway answers Unauthorized, and
	// fails at once if a session is ever established.
	requireRejected := func(t *testing.T, token, what string) {
		t.Helper()
		deadline := time.Now().Add(60 * time.Second)
		for {
			ok, detail := tryConnectMCP(t, endpoint, token)
			require.Falsef(t, ok, "%s must not open an MCP session on an OAuth route", what)
			if strings.Contains(detail, "Unauthorized") {
				t.Logf("%s rejected: %s", what, detail)
				return
			}
			require.Less(t, time.Now(), deadline, "%s: expected Unauthorized, last error: %s", what, detail)
			time.Sleep(500 * time.Millisecond)
		}
	}
	requireServed := func(t *testing.T, token string) {
		t.Helper()
		require.Eventually(t, func() bool {
			ok, detail := tryConnectMCP(t, endpoint, token)
			if !ok {
				t.Logf("signed token not served yet: %s", detail)
			}
			return ok
		}, 60*time.Second, 500*time.Millisecond)
	}

	t.Run("not accepted while a backend is broken", func(t *testing.T) {
		waitMCPRouteCondition(t, routeName, aigv1b1.ConditionTypeNotAccepted, `secrets "`+secret+`" not found`)
	})
	t.Run("no token is rejected while not accepted", func(t *testing.T) { requireRejected(t, "", "a request without a token") })
	t.Run("forged token is rejected while not accepted", func(t *testing.T) { requireRejected(t, forged, "a forged alg=none token") })
	t.Run("signed token is served while not accepted", func(t *testing.T) { requireServed(t, signed) })
	t.Run("accepted once the secret exists", func(t *testing.T) {
		require.NoError(t, e2elib.KubectlApplyManifestStdin(t.Context(), `
apiVersion: v1
kind: Secret
metadata:
  name: `+secret+`
  namespace: default
stringData:
  apiKey: dummy-value
`))
		waitMCPRouteCondition(t, routeName, aigv1b1.ConditionTypeAccepted, "")
		requireRejected(t, forged, "a forged alg=none token")
		requireServed(t, signed)
	})
}

// makeForgedNoneJWT mints an unsigned (alg=none) JWT with the given scopes: what a caller without any
// credential can produce.
func makeForgedNoneJWT(t *testing.T, scopes ...string) string {
	t.Helper()
	claims := jwt.MapClaims{
		"iss": "https://auth-server.example.com",
		"sub": "anonymous",
		"exp": time.Now().Add(30 * time.Minute).Unix(),
	}
	if len(scopes) > 0 {
		claims["scope"] = strings.Join(scopes, " ")
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodNone, claims).SignedString(jwt.UnsafeAllowNoneSignatureType)
	require.NoError(t, err)
	return token
}

// tryConnectMCP attempts one MCP connection to endpoint with the given bearer token (none when empty)
// and reports whether a session was established.
func tryConnectMCP(t *testing.T, endpoint, token string) (ok bool, detail string) {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "fail-closed-client", Version: "0.1.0"}, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	transport := &mcp.StreamableClientTransport{Endpoint: endpoint}
	if token != "" {
		transport.HTTPClient = &http.Client{Timeout: 15 * time.Second, Transport: &bearerTokenTransport{token: token}}
	}
	sess, err := client.Connect(ctx, transport, nil)
	if err != nil {
		return false, err.Error()
	}
	defer func() { _ = sess.Close() }()
	return true, "connected"
}

// waitMCPRouteCondition waits until the MCPRoute carries a condition of the given type whose message
// contains messageSubstring.
func waitMCPRouteCondition(t *testing.T, name, condType, messageSubstring string) {
	t.Helper()
	require.Eventually(t, func() bool {
		cmd := e2elib.Kubectl(t.Context(), "get", "mcproute", name, "-n", "default", "-o", "json")
		cmd.Stdout = nil
		out, err := cmd.Output()
		if err != nil {
			return false
		}
		var route aigv1b1.MCPRoute
		if err := json.Unmarshal(out, &route); err != nil {
			return false
		}
		for _, cond := range route.Status.Conditions {
			if cond.Type == condType && strings.Contains(cond.Message, messageSubstring) {
				return true
			}
		}
		t.Logf("conditions of mcproute %s: %+v", name, route.Status.Conditions)
		return false
	}, 90*time.Second, 500*time.Millisecond, "mcproute %s should be %s", name, condType)
}
