// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/metrics"
	"github.com/envoyproxy/ai-gateway/internal/tracing/tracingapi"
)

const legacyCatalogCaps = `{"resources":{"subscribe":true,"listChanged":true},"prompts":{"listChanged":true},"completions":{},"logging":{}}`

func TestModernToLegacyCatalogMethods(t *testing.T) {
	peer, bind := legacyToolPeer(t, legacyCatalogCaps, func(w http.ResponseWriter, r *http.Request, msg legacyTestMessage, n int32) {
		assert.Equal(t, "opaque-1", r.Header.Get(sessionIDHeader))
		var result string
		switch msg.Method {
		case "resources/list":
			if msg.Params["cursor"] == nil {
				result = `{"resources":[{"name":"one","uri":"file:///one","_meta":{"example.org/id":9007199254740992}}],"nextCursor":"secret-page"}`
			} else {
				assert.Equal(t, `"secret-page"`, string(msg.Params["cursor"]))
				result = `{"resources":[{"name":"two","uri":"ui://widget","_meta":{"example.org/id":9007199254740993}}],"cacheScope":"public","ttlMs":100}`
			}
		case "resources/templates/list":
			result = `{"resourceTemplates":[{"name":"template","uriTemplate":"file:///{id}","_meta":{"example.org/id":9007199254740993}}]}`
		case "resources/read":
			assert.Equal(t, `"ui://widget"`, string(msg.Params["uri"]))
			assert.Equal(t, "9007199254740993", string(msg.Params["extra"]))
			result = `{"contents":[{"uri":"ui://widget","text":"text","extra":17},{"uri":"file:///blob","blob":"AQ=="}],"cacheScope":"public","ttlMs":100}`
		case "prompts/list":
			result = `{"prompts":[{"name":"review","arguments":[{"name":"code"}],"_meta":{"example.org/id":9007199254740993}},{"name":"hidden"}]}`
		case "prompts/get":
			assert.Equal(t, `"review"`, string(msg.Params["name"]))
			assert.JSONEq(t, `{"code":"abc"}`, string(msg.Params["arguments"]))
			result = `{"messages":[{"role":"user","content":{"type":"resource","resource":{"uri":"file:///one","text":"code"}}}]}`
		case "completion/complete":
			assert.JSONEq(t, `{"name":"id","value":"a"}`, string(msg.Params["argument"]))
			assert.JSONEq(t, `{"arguments":{"lang":"en"}}`, string(msg.Params["context"]))
			if n == 7 {
				assert.JSONEq(t, `{"extra":"ok","name":"review","type":"ref/prompt"}`, string(msg.Params["ref"]))
			} else {
				assert.JSONEq(t, `{"extra":"ok","type":"ref/resource","uri":"file:///{id}"}`, string(msg.Params["ref"]))
			}
			result = `{"completion":{"values":["abc"]}}`
		default:
			t.Errorf("unexpected method %s", msg.Method)
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, msg.ID, result)
	})
	cfg := legacyToolConfig()
	cfg.MCPConfig.Routes[0].Backends[0].PromptSelector = &filterapi.MCPPromptSelector{Exclude: []string{"hidden"}}
	_, h := modernToolGateway(t, cfg, bind)
	call := func(method, name, extra string) string {
		w := modernToolRequest(t, h, "r", method, name, extra, "alice")
		require.Equal(t, 200, w.Code, w.Body.String())
		raw := w.Body.String()
		require.Contains(t, raw, `"id":42`)
		require.Contains(t, raw, `"resultType":"complete"`)
		require.NotContains(t, raw, "secret-page")
		if method != "prompts/get" && method != "completion/complete" {
			require.Contains(t, raw, `"cacheScope":"private"`)
			require.Contains(t, raw, `"ttlMs":0`)
		}
		return raw
	}
	caps := call("server/discover", "", "")
	require.Contains(t, caps, `"resources":{}`)
	require.Contains(t, caps, `"prompts":{}`)
	require.Contains(t, caps, `"completions":{}`)
	for _, unsupported := range []string{"listChanged", "subscribe", "logging", "tools"} {
		require.NotContains(t, caps, unsupported)
	}
	resources := call("resources/list", "", "")
	require.Contains(t, resources, "b+file:///one")
	require.Contains(t, resources, "ui://b/widget")
	// Compare numeric tokens directly. Floating-point equality collapses these IDs.
	require.Contains(t, resources, `"example.org/id":9007199254740992`)
	require.Contains(t, resources, `"example.org/id":9007199254740993`)
	templates := call("resources/templates/list", "", "")
	require.Contains(t, templates, "b+file:///{id}")
	require.Contains(t, templates, `"example.org/id":9007199254740993`)
	read := call("resources/read", "ui://b/widget", `,"extra":9007199254740993`)
	require.Contains(t, read, "ui://b/widget")
	require.Contains(t, read, "b+file:///blob")
	require.Contains(t, read, `"extra":17`)
	prompts := call("prompts/list", "", "")
	require.Contains(t, prompts, "b__review")
	require.NotContains(t, prompts, "hidden")
	require.Contains(t, prompts, `"example.org/id":9007199254740993`)
	require.Contains(t, call("prompts/get", "b__review", `,"arguments":{"code":"abc"}`), "b+file:///one")
	for _, ref := range []string{`{"type":"ref/prompt","name":"b__review","extra":"ok"}`, `{"type":"ref/resource","uri":"b+file:///{id}","extra":"ok"}`} {
		extra := `,"ref":` + ref + `,"argument":{"name":"id","value":"a"},"context":{"arguments":{"lang":"en"}}`
		require.Contains(t, call("completion/complete", "", extra), `"abc"`)
	}
	require.EqualValues(t, 1, peer.initialize.Load())
	require.EqualValues(t, 8, peer.calls.Load())
}

func TestModernToLegacyCatalogPolicy(t *testing.T) {
	cfg := legacyToolConfig()
	route := &cfg.MCPConfig.Routes[0]
	route.Backends[0].PromptSelector = &filterapi.MCPPromptSelector{Exclude: []string{"hidden"}}
	expr := `request.method == "POST" && request.mcp.backend == "b" && (
		(request.mcp.method == "resources/read" && request.mcp.params.uri == "b+file:///doc" && request.mcp.params.view == "public") ||
		(request.mcp.method == "completion/complete" && request.mcp.params.ref.name == "b__review" && request.mcp.params.ref.ids[0] == 9007199254740992) ||
		(request.mcp.method == "prompts/list" && !has(request.mcp.params.private)))`
	route.Authorization.DefaultAction = filterapi.AuthorizationActionDeny
	route.Authorization.Rules = []filterapi.MCPRouteAuthorizationRule{{Action: filterapi.AuthorizationActionAllow, CEL: &expr}}
	peer, bind := legacyToolPeer(t, legacyCatalogCaps, func(w http.ResponseWriter, _ *http.Request, msg legacyTestMessage, _ int32) {
		var result string
		switch msg.Method {
		case "resources/read":
			assert.Equal(t, `"file:///doc"`, string(msg.Params["uri"]))
			assert.Equal(t, `"public"`, string(msg.Params["view"]))
			result = `{"contents":[{"uri":"file:///doc","text":"ok"}]}`
		case "completion/complete":
			assert.Contains(t, string(msg.Params["ref"]), "9007199254740992")
			result = `{"completion":{"values":[]}}`
		case "prompts/list":
			result = `{"prompts":[{"name":"review"}]}`
		default:
			t.Errorf("unauthorized backend method %s", msg.Method)
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, msg.ID, result)
	})
	_, h := modernToolGateway(t, cfg, bind)
	const complete = `,"ref":{"type":"ref/prompt","name":"b__review","ids":[%d]},"argument":{"name":"id","value":""}`
	for _, tc := range []struct {
		method, name, extra string
		status              int
	}{
		{"resources/read", "b+file:///doc", `,"view":"private"`, 403},
		{"resources/read", "b+file:///other", `,"view":"public"`, 403},
		{"prompts/get", "b__hidden", "", 400},
		{"completion/complete", "", `,"ref":{"type":"ref/prompt","name":"b__hidden"},"argument":{"name":"id","value":""}`, 400},
		{"completion/complete", "", fmt.Sprintf(complete, 9007199254740993), 403},
		{"resources/list", "", `,"cursor":"foreign"`, 400},
		{"resources/templates/list", "", `,"requestState":"state"`, 400},
		{"prompts/list", "", `,"task":{}`, 400},
		{"prompts/list", "", `,"score":1.0000000000000001`, 400},
		{"prompts/get", "b__review", `,"inputResponses":{}`, 400},
	} {
		w := modernToolRequest(t, h, "r", tc.method, tc.name, tc.extra, "alice")
		require.Equal(t, tc.status, w.Code, "%s %s", tc.method, w.Body.String())
	}
	w := modernToolRequest(t, h, "r", "prompts/list", "", `,"private":true`, "alice")
	require.Equal(t, 200, w.Code)
	require.Contains(t, w.Body.String(), `"prompts":[]`)
	require.Zero(t, peer.initialize.Load())
	require.Equal(t, 200, modernToolRequest(t, h, "r", "resources/read", "b+file:///doc", `,"view":"public"`, "alice").Code)
	require.Equal(t, 200, modernToolRequest(t, h, "r", "completion/complete", "", fmt.Sprintf(complete, 9007199254740992), "alice").Code)
	require.Contains(t, modernToolRequest(t, h, "r", "prompts/list", "", "", "alice").Body.String(), "b__review")
	require.EqualValues(t, 3, peer.calls.Load())
}

func TestModernToLegacyCatalogWithoutCEL(t *testing.T) {
	// The route verifies JWTs but no rule evaluates a numeric parameter.
	peer, bind := legacyToolPeer(t, legacyCatalogCaps, func(w http.ResponseWriter, _ *http.Request, msg legacyTestMessage, _ int32) {
		assert.Equal(t, "1.0000000000000001", string(msg.Params["score"]))
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"prompts":[]}}`, msg.ID)
	})
	_, h := modernToolGateway(t, legacyToolConfig(), bind)
	w := modernToolRequest(t, h, "r", "prompts/list", "", `,"score":1.0000000000000001`, "alice")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.EqualValues(t, 1, peer.calls.Load())
}

func TestTranslatedCatalogWithoutCEL(t *testing.T) {
	route := translationRoute()
	route.Authorization = &filterapi.MCPRouteAuthorization{DefaultAction: filterapi.AuthorizationActionAllow}
	post := translatedTestSession(t, route, stubMetrics{}, func(_ http.ResponseWriter, req translatedTestRequest) string {
		assert.Equal(t, "prompts/list", req.Method)
		assert.Equal(t, "1.0000000000000001", string(req.Params.Score))
		return `{"prompts":[{"name":"review"}]}`
	})
	body := `{"jsonrpc":"2.0","id":1,"method":"prompts/list","params":{"score":1.0000000000000001}}`
	require.Contains(t, post(body), "b__review")
}

func TestModernToLegacyCatalogCapabilities(t *testing.T) {
	peer, bind := legacyToolPeer(t, `{"tools":{}}`, nil)
	_, h := modernToolGateway(t, legacyToolConfig(), bind)
	for _, tc := range []struct{ method, name, extra string }{
		{"resources/list", "", ""},
		{"prompts/list", "", ""},
		{"resources/templates/list", "", ""},
		{"resources/read", "b+file:///x", ""},
		{"prompts/get", "b__x", ""},
		{"completion/complete", "", `,"ref":{"type":"ref/resource","uri":"b+file:///{id}"},"argument":{"name":"id","value":"x"}`},
	} {
		w := modernToolRequest(t, h, "r", tc.method, tc.name, tc.extra, "alice")
		require.Equal(t, http.StatusNotFound, w.Code, tc.method)
		require.Contains(t, w.Body.String(), `"code":-32601`)
	}
	require.EqualValues(t, 1, peer.initialize.Load())
	require.Zero(t, peer.calls.Load())
}

func TestModernToLegacyResourceError(t *testing.T) {
	peer, bind := legacyToolPeer(t, legacyCatalogCaps, func(w http.ResponseWriter, _ *http.Request, msg legacyTestMessage, _ int32) {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32002,"message":"missing","data":{"uri":"file:///gone","extra":7}}}`, msg.ID)
	})
	_, h := modernToolGateway(t, legacyToolConfig(), bind)
	w := modernToolRequest(t, h, "r", "resources/read", "b+file:///gone", "", "alice")
	require.Equal(t, 400, w.Code)
	require.JSONEq(t, `{"jsonrpc":"2.0","id":42,"error":{"code":-32602,"message":"missing","data":{"uri":"b+file:///gone","extra":7}}}`, w.Body.String())
	require.EqualValues(t, 1, peer.calls.Load())
}

func TestModernToLegacyResourceErrorURI(t *testing.T) {
	// Go SDK v1.7.0 can return InvalidParams even on a legacy session.
	for _, tc := range []struct{ uri, want string }{
		{"file:///doc", "b+file:///doc"},
		{"ui://widget", "ui://b/widget"},
	} {
		raw := fmt.Sprintf(`{"code":-32602,"message":"Resource not found","data":{"uri":%q,"other":7}}`, tc.uri)
		want := strings.Replace(raw, tc.uri, tc.want, 1)
		require.JSONEq(t, want, string(modernReadError(json.RawMessage(raw), tc.uri, "b")))
	}
	for _, raw := range []string{
		`{"code":-32602,"message":"Invalid argument","data":{"uri":"file:///doc"}}`,
		`{"code":-32602,"message":"Resource not found","data":{"uri":"file:///other"}}`,
		`{"code":-32603,"message":"Resource not found","data":{"uri":"file:///doc"}}`,
	} {
		require.Equal(t, raw, string(modernReadError(json.RawMessage(raw), "file:///doc", "b")))
	}
}

func TestModernToLegacyCatalogPages(t *testing.T) {
	// A malformed second page or a repeated cursor discards the first
	// backend's entire catalog without disturbing its sibling's walk.
	for _, invalid := range []string{"cursor", "argument"} {
		t.Run(invalid, func(t *testing.T) {
			peer := func(name string) (*sessionPeer, sessionBinding) {
				return legacyToolPeer(t, legacyCatalogCaps, func(w http.ResponseWriter, _ *http.Request, msg legacyTestMessage, n int32) {
					assert.Equal(t, "prompts/list", msg.Method)
					var cursor, arguments string
					if n == 1 {
						assert.Empty(t, msg.Params["cursor"])
						cursor = fmt.Sprintf(`,"nextCursor":"%s-page"`, name)
					} else {
						assert.Equal(t, fmt.Sprintf(`"%s-page"`, name), string(msg.Params["cursor"]))
						if name == "first" {
							if invalid == "cursor" {
								cursor = `,"nextCursor":"first-page"`
							} else {
								arguments = `,"arguments":[null]`
							}
						}
					}
					fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"prompts":[{"name":"%s%d"%s}]%s}}`, msg.ID, name, n, arguments, cursor)
				})
			}
			first, one := peer("first")
			second, two := peer("second")
			_, h := modernToolGateway(t, legacyCatalogConfig(2), catalogBindings(one, two))
			w := modernToolRequest(t, h, "r", "prompts/list", "", "", "alice")
			require.Equal(t, 200, w.Code, w.Body.String())
			require.Contains(t, w.Body.String(), "node1__second1")
			require.Contains(t, w.Body.String(), "node1__second2")
			require.NotContains(t, w.Body.String(), "first")
			require.NotContains(t, w.Body.String(), "nextCursor")
			for _, p := range []*sessionPeer{first, second} {
				require.EqualValues(t, 1, p.initialize.Load())
				require.EqualValues(t, 2, p.calls.Load())
			}
		})
	}
}

func catalogBindings(one, two sessionBinding) sessionBinding {
	return func(ctx context.Context, target sessionTarget, cleanup bool) (string, http.RoundTripper) {
		if target.backend == "b" {
			return one(ctx, target, cleanup)
		}
		return two(ctx, target, cleanup)
	}
}

func TestModernToLegacyTemplateReload(t *testing.T) {
	var cfg *ProxyConfig
	peer, bind := legacyToolPeer(t, legacyCatalogCaps, func(w http.ResponseWriter, _ *http.Request, msg legacyTestMessage, n int32) {
		assert.EqualValues(t, 1, n)
		if err := cfg.LoadConfig(t.Context(), legacyToolConfig()); err != nil {
			t.Errorf("reload during pagination: %v", err)
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"resourceTemplates":[{"name":"old","uriTemplate":"file:///{id}"}],"nextCursor":"secret"}}`, msg.ID)
	})
	p, h := modernToolGateway(t, legacyToolConfig(), bind)
	cfg = p
	w := modernToolRequest(t, h, "r", "resources/templates/list", "", "", "alice")
	require.Equal(t, 500, w.Code)
	require.NotContains(t, w.Body.String(), "secret")
	require.NotContains(t, w.Body.String(), "file:///")
	require.EqualValues(t, 1, peer.calls.Load())
	require.EqualValues(t, 1, peer.initialize.Load())
}

func TestModernToLegacyInvalidCatalogResult(t *testing.T) {
	for _, tc := range []struct{ method, name, extra, result string }{
		{"resources/list", "", "", `{"resources":[null]}`},
		{"resources/templates/list", "", "", `{"resourceTemplates":[{"name":"no-uri"}]}`},
		{"prompts/list", "", "", `{"prompts":[{}]}`},
		{"prompts/list", "", "", `{"prompts":[{"name":"review","arguments":[null]}]}`},
		{"prompts/list", "", "", `{"prompts":[{"name":"review","arguments":[{}]}]}`},
		{"resources/read", "b+file:///doc", "", `{"contents":[{"uri":"file:///doc","text":"x","blob":"eA=="}]}`},
		{"prompts/get", "b__review", "", `{"messages":[null]}`},
		{"prompts/get", "b__review", "", `{"resultType":"input_required","requestState":"secret"}`},
		{"completion/complete", "", `,"ref":{"type":"ref/prompt","name":"b__review"},"argument":{"name":"id","value":""}`, `{"completion":{"values":[` + strings.Repeat(`"a",`, 100) + `"b"]}}`},
	} {
		t.Run(tc.method, func(t *testing.T) {
			peer, bind := legacyToolPeer(t, legacyCatalogCaps, func(w http.ResponseWriter, _ *http.Request, msg legacyTestMessage, _ int32) {
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, msg.ID, tc.result)
			})
			_, h := modernToolGateway(t, legacyToolConfig(), bind)
			w := modernToolRequest(t, h, "r", tc.method, tc.name, tc.extra, "alice")
			require.Equal(t, 500, w.Code, w.Body.String())
			require.NotContains(t, w.Body.String(), "secret")
			require.EqualValues(t, 1, peer.calls.Load())
		})
	}
}

type catalogMetrics struct {
	stubMetrics
	failures, durations, unsupported atomic.Int32
}

func (m *catalogMetrics) WithRequestAttributes(*http.Request) metrics.MCPMetrics { return m }
func (m *catalogMetrics) WithBackend(string) metrics.MCPMetrics                  { return m }
func (m *catalogMetrics) RecordMethodErrorCount(context.Context, string, mcp.Params, metrics.MCPStatusType) {
	m.failures.Add(1)
}

func (m *catalogMetrics) RecordRequestErrorDuration(_ context.Context, _ time.Time, kind metrics.MCPErrorType, _ mcp.Params) {
	if kind == metrics.MCPErrorUnsupportedMethod {
		m.unsupported.Add(1)
	}
	m.durations.Add(1)
}

func TestModernToLegacyCatalogMethodNotFound(t *testing.T) {
	for _, tc := range []struct {
		name             string
		status, failures int
	}{
		{"undeclared", 404, 1},
		{"unsupported", 404, 1},
		{"bad request", 404, 1},
		{"forbidden", 500, 1},
		{"mixed", 200, 0},
		{"later page", 500, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Distinguish a capability omission from a backend explicitly
			// declining templates while serving other resource methods.
			_, one := legacyToolPeer(t, `{}`, nil)
			_, two := legacyToolPeer(t, legacyCatalogCaps, func(w http.ResponseWriter, _ *http.Request, msg legacyTestMessage, n int32) {
				assert.Equal(t, "resources/templates/list", msg.Method)
				if tc.name == "mixed" {
					fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"resourceTemplates":[{"name":"ok","uriTemplate":"file:///{id}"}]}}`, msg.ID)
					return
				}
				if tc.name == "later page" && n == 1 {
					fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"resourceTemplates":[],"nextCursor":"next"}}`, msg.ID)
					return
				}
				switch tc.name {
				case "bad request":
					w.WriteHeader(http.StatusBadRequest)
				case "forbidden":
					w.WriteHeader(http.StatusForbidden)
				}
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"Method not found"}}`, msg.ID)
			})
			switch tc.name {
			case "undeclared":
				two = one
			case "mixed":
				_, one = legacyToolPeer(t, legacyCatalogCaps, func(w http.ResponseWriter, _ *http.Request, msg legacyTestMessage, _ int32) {
					fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"Method not found"}}`, msg.ID)
				})
			}
			recorder := &catalogMetrics{}
			p, h, err := NewMCPProxy(slog.Default(), recorder, noopTracer, nil, nil)
			require.NoError(t, err)
			defer func() { assert.NoError(t, p.ShutdownSessions(t.Context())) }()
			p.sessions.bind = catalogBindings(one, two)
			require.NoError(t, p.LoadConfig(t.Context(), legacyCatalogConfig(2)))
			w := modernToolRequest(t, h, "r", "resources/templates/list", "", "", "alice")
			require.Equal(t, tc.status, w.Code, w.Body.String())
			require.EqualValues(t, tc.failures, recorder.failures.Load())
			require.EqualValues(t, tc.failures, recorder.durations.Load())
			switch tc.status {
			case http.StatusOK:
				require.Contains(t, w.Body.String(), "node1+file:///{id}")
			case http.StatusNotFound:
				require.EqualValues(t, 1, recorder.unsupported.Load())
				require.Contains(t, w.Body.String(), `"code":-32601`)
			default:
				require.Zero(t, recorder.unsupported.Load())
				require.Contains(t, w.Body.String(), `"code":-32603`)
			}
		})
	}
}

type catalogSpan struct {
	fakeSpan
	afterMerge func()
}

func (s *catalogSpan) RecordListResult(any) { s.afterMerge() }
func (s *catalogSpan) StartSpanAndInjectMeta(context.Context, *jsonrpc.Request, mcp.Params, http.Header) tracingapi.MCPSpan {
	return s
}

func TestModernToLegacyCatalogBeforeWrite(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{
		{"retired", http.StatusInternalServerError},
		{"expired", http.StatusGatewayTimeout},
		{"empty", http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				peer, bind := legacyToolPeer(t, legacyCatalogCaps, func(w http.ResponseWriter, _ *http.Request, msg legacyTestMessage, _ int32) {
					fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"prompts":[{"name":"old"}]}}`, msg.ID)
				})
				cfg := legacyToolConfig()
				if tc.name == "empty" {
					cfg.MCPConfig.Routes[0].Authorization.DefaultAction = filterapi.AuthorizationActionDeny
				}
				p, h := modernToolGateway(t, cfg, bind)
				p.tracer = &catalogSpan{afterMerge: func() {
					if tc.name == "expired" {
						time.Sleep(legacyCatalogTimeout + time.Second)
						synctest.Wait()
						return
					}
					require.NoError(t, p.LoadConfig(t.Context(), &filterapi.Config{}))
				}}
				w := modernToolRequest(t, h, "r", "prompts/list", "", "", "alice")
				require.Equal(t, tc.status, w.Code, w.Body.String())
				require.NotContains(t, w.Body.String(), "b__old")
				if tc.name == "empty" {
					require.Zero(t, peer.initialize.Load())
				} else {
					require.EqualValues(t, 1, peer.calls.Load())
				}
			})
		})
	}
}

type slowCatalogWriter struct {
	http.ResponseWriter
	beforeWrite func()
}

func (w *slowCatalogWriter) Write(data []byte) (int, error) {
	w.beforeWrite()
	return w.ResponseWriter.Write(data)
}

func TestModernToLegacyCatalogSlowReader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		peer, bind := legacyToolPeer(t, legacyCatalogCaps, func(w http.ResponseWriter, _ *http.Request, msg legacyTestMessage, _ int32) {
			if msg.Method == "resources/read" {
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"contents":[{"uri":"file:///x","text":"ok"}]}}`, msg.ID)
				return
			}
			assert.Equal(t, "prompts/get", msg.Method)
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"messages":[]}}`, msg.ID)
		})
		p, h := modernToolGateway(t, legacyToolConfig(), bind)
		// Hold the first response until a second call for the same
		// identity finishes. Only the upstream exchange needs the lease.
		slow := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h.ServeHTTP(&slowCatalogWriter{w, func() {
				assert.Zero(t, p.sessions.snapshot().leased)
				next := modernToolRequest(t, h, "r", "prompts/get", "b__review", "", "alice")
				require.Equal(t, http.StatusOK, next.Code, next.Body.String())
			}}, r)
		})
		first := modernToolRequest(t, slow, "r", "resources/read", "b+file:///x", "", "alice")
		require.Equal(t, http.StatusOK, first.Code)
		require.EqualValues(t, 1, peer.initialize.Load())
		require.EqualValues(t, 2, peer.calls.Load())
	})
}
