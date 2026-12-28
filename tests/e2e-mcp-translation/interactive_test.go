// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translation_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/json"
)

// Only publish the public key in the disposable cluster. Keep the two
// test identities local, with identical issuer and subject but different tenants.
func TestLiveCredentials(t *testing.T) {
	dir := os.Getenv("MCP_TEST_LIVE")
	if dir == "" {
		t.Skip("requires the disposable cluster runner")
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	encode := base64.RawURLEncoding.EncodeToString
	jwks := fmt.Sprintf(`{"keys":[{"kid":"test","use":"sig","alg":"RS256","kty":"RSA","n":%q,"e":%q}]}`, encode(key.N.Bytes()), encode(big.NewInt(int64(key.E)).Bytes()))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "jwks"), []byte(jwks), 0o600))
	for _, tenant := range []string{"owner", "other"} {
		token := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
			"iss": "https://auth-server.example.com", "aud": "interactive", "sub": "test", "tid": tenant,
			"exp": time.Now().Add(30 * time.Minute).Unix(),
		})
		token.Header["kid"] = "test"
		raw, signErr := token.SignedString(key)
		require.NoError(t, signErr)
		require.NoError(t, os.WriteFile(filepath.Join(dir, tenant), []byte(raw), 0o600))
	}
}

type liveAuth string

func (a liveAuth) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(a))
	return http.DefaultTransport.RoundTrip(r)
}

func liveClient(t *testing.T, tenant string) *http.Client {
	t.Helper()
	token, err := os.ReadFile(filepath.Join(os.Getenv("MCP_TEST_LIVE"), tenant))
	require.NoError(t, err)
	return &http.Client{Transport: liveAuth(token), CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func liveEndpoints(t *testing.T) []string {
	t.Helper()
	if os.Getenv("MCP_TEST_LIVE") == "" {
		t.Skip("requires the interactive cluster routes")
	}
	ep := strings.Fields(os.Getenv("MCP_TEST_ENDPOINTS"))
	require.Len(t, ep, 2)
	require.NotEqual(t, ep[0], ep[1])
	for _, addr := range append(ep, os.Getenv("MCP_TEST_CONTROL")) {
		require.Regexp(t, `^http://127\.0\.0\.1:[0-9]+$`, addr)
	}
	return ep
}

type counters struct {
	Calls   int `json:"calls"`
	Effects int `json:"effects"`
	Listens int `json:"listens"`
	Probes  int `json:"probes"`
	Gets    int `json:"gets"`
}

func control(t *testing.T, action string) counters {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	method := http.MethodGet
	if action != "" {
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, os.Getenv("MCP_TEST_CONTROL")+"/live?action="+action, nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var c counters
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&c))
	return c
}

// The SDK can start the stream asynchronously. Emit only the test
// stimulus until the event arrives. Never retry a tool invocation.
func waitForEvent(t *testing.T, events <-chan string, want string) {
	t.Helper()
	deadline := time.After(8 * time.Second)
	for {
		action := "update"
		if want == "list" {
			action = "list"
		}
		control(t, action)
		select {
		case got := <-events:
			require.Equal(t, want, got)
			return
		case <-deadline:
			t.Fatalf("missing event %q", want)
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func TestLiveSDK(t *testing.T) { runLiveSDK(t, true, true) }

func TestLiveCallbacksOnly(t *testing.T) { runLiveSDK(t, true, false) }

func TestLiveSubscriptionsOnly(t *testing.T) { runLiveSDK(t, false, true) }

func runLiveSDK(t *testing.T, callbacks, subscriptions bool) {
	t.Helper()
	for i, ep := range liveEndpoints(t) {
		t.Run(fmt.Sprintf("replica%d", i), func(t *testing.T) {
			version := os.Getenv("MCP_TEST_VERSION")
			require.Contains(t, []string{legacy, modern}, version)
			target := "modern"
			wantCalls := 4 // Initial request plus roots, elicitation and sampling responses.
			if version == modern {
				target = "legacy"
				wantCalls = 1
			}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			changes, updates := make(chan string, 1), make(chan string, 1)
			c := mcp.NewClient(&mcp.Implementation{Name: "interactive", Version: "1"}, &mcp.ClientOptions{
				ResourceListChangedHandler: func(context.Context, *mcp.ResourceListChangedRequest) {
					select {
					case changes <- "list":
					default:
					}
				},
				ResourceUpdatedHandler: func(_ context.Context, r *mcp.ResourceUpdatedNotificationRequest) {
					select {
					case updates <- r.Params.URI:
					default:
					}
				},
				ElicitationHandler: func(_ context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
					if req.Params.Message != "Continue?" {
						return nil, fmt.Errorf("unexpected form")
					}
					return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
				},
				CreateMessageHandler: func(_ context.Context, req *mcp.CreateMessageRequest) (*mcp.CreateMessageResult, error) {
					if req.Params.MaxTokens != 16 {
						return nil, fmt.Errorf("unexpected sampling parameters")
					}
					return &mcp.CreateMessageResult{Role: "assistant", Model: "fixture", Content: &mcp.TextContent{Text: "sampled"}}, nil
				},
			})
			c.AddRoots(&mcp.Root{URI: "file:///fixture"})
			session, err := c.Connect(ctx, &mcp.StreamableClientTransport{
				Endpoint: ep + "/live-" + target, HTTPClient: liveClient(t, "owner"), DisableStandaloneSSE: version == modern, MaxRetries: -1,
			}, nil)
			require.NoError(t, err)
			defer func() { require.NoError(t, session.Close()) }()
			init := session.InitializeResult()
			require.Equal(t, version, init.ProtocolVersion)
			require.NotNil(t, init.Capabilities.Resources)
			require.Equal(t, subscriptions, init.Capabilities.Resources.Subscribe)
			require.Equal(t, subscriptions, init.Capabilities.Resources.ListChanged)
			uri := "ui://" + target + "/page"
			if subscriptions {
				waitForEvent(t, changes, "list")
				require.NoError(t, session.Subscribe(ctx, &mcp.SubscribeParams{URI: uri}))
			}
			if callbacks {
				before := control(t, "")
				result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: target + "__check", Arguments: map[string]any{}})
				require.NoError(t, err)
				require.False(t, result.IsError)
				require.Len(t, result.Content, 1)
				require.IsType(t, &mcp.TextContent{}, result.Content[0])
				require.Equal(t, "sampled", result.Content[0].(*mcp.TextContent).Text)
				after := control(t, "")
				require.Equal(t, wantCalls, after.Calls-before.Calls)
				require.Equal(t, 1, after.Effects-before.Effects)
				t.Logf("%s to %s: roots, form, sampling, %d tool POSTs and one effect", version, target, wantCalls)
			}
			if subscriptions {
				waitForEvent(t, updates, uri)
				require.NoError(t, session.Unsubscribe(ctx, &mcp.UnsubscribeParams{URI: uri}))
				t.Logf("%s to %s: list change, %s update and unsubscribe", version, target, uri)
			}
		})
	}
}
