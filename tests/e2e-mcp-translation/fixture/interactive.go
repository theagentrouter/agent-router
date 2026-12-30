// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package main

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func withInteractive(next, interactive http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/live", interactive)
	mux.Handle("/", next)
	return mux
}

// Keep the two interactive SDK servers separate from the single-round
// fixtures. In particular, the legacy GET must flush directly to Envoy.
type interactiveFixture struct {
	legacy, modern                        http.Handler
	stateful, stateless                   *mcp.Server
	calls, effects, listens, probes, gets atomic.Int32
	activeListens, waiting                atomic.Int32
	downgrade                             atomic.Bool
	pending                               sync.Map // session ID to the active tool call's context.CancelFunc
}

func newInteractive(admissions *atomic.Int32) *interactiveFixture {
	f := &interactiveFixture{stateful: notificationServer("legacy"), stateless: notificationServer("modern")}
	f.addLegacyTool(f.stateful)
	f.addModernTool(f.stateless)
	stateful := statefulHandler(f.stateful, admissions, false)
	f.legacy = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want := "call-legacy-live"
		if r.Method == http.MethodDelete {
			want = "cleanup-legacy-live"
		}
		if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 || r.TLS.PeerCertificates[0].Subject.CommonName != want {
			http.Error(w, "wrong test credential", http.StatusForbidden)
			return
		}
		// The stateful SDK waits for handlers during DELETE. Unblock the
		// outstanding reverse request before asking it to close the session.
		id := r.Header.Get("Mcp-Session-Id")
		if r.Method == http.MethodDelete {
			f.cancelCall(id)
		}
		if r.Method == http.MethodGet {
			f.gets.Add(1)
			defer f.gets.Add(-1)
		}
		stateful.ServeHTTP(w, r)
		// A revoked binding may no longer allow DELETE. This fixture does
		// not resume SSE, so the tool cannot finish after its POST closes.
		// Callback responses are separate POSTs with an empty 202 response.
		if r.Method == http.MethodPost && w.Header().Get("Content-Type") == "text/event-stream" {
			f.cancelCall(id)
		}
	})
	stateless := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return f.stateless }, &mcp.StreamableHTTPOptions{Stateless: true})
	f.modern = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Mcp-Method") {
		case "server/discover":
			f.probes.Add(1)
			if f.downgrade.Load() {
				http.Error(w, "not initialized", http.StatusBadRequest)
				return
			}
		case "subscriptions/listen":
			f.listens.Add(1)
			f.activeListens.Add(1)
			defer f.activeListens.Add(-1)
		}
		stateless.ServeHTTP(w, r)
	})
	return f
}

func (f *interactiveFixture) cancelCall(id string) {
	if cancel, ok := f.pending.Load(id); ok {
		cancel.(context.CancelFunc)()
	}
}

func notificationServer(name string) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: name, Version: "1"}, &mcp.ServerOptions{
		SubscribeHandler: func(_ context.Context, r *mcp.SubscribeRequest) error {
			if r.Params.URI != "ui://page" {
				return fmt.Errorf("unexpected upstream URI %q", r.Params.URI)
			}
			return nil
		},
		UnsubscribeHandler: func(context.Context, *mcp.UnsubscribeRequest) error { return nil },
	})
	addPage(s)
	return s
}

func addPage(s *mcp.Server) {
	s.AddResource(&mcp.Resource{Name: "page", URI: "ui://page"}, func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return nil, fmt.Errorf("unexpected read")
	})
}

// Only the Pod's loopback port exposes this test control. Changes do not
// update MCPRoute or Service, so an xDS reload cannot mask a stale decision.
func (f *interactiveFixture) control(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		switch r.URL.Query().Get("action") {
		case "list", "update":
			for _, s := range []*mcp.Server{f.stateful, f.stateless} {
				if r.URL.Query().Get("action") == "list" {
					addPage(s)
					continue
				}
				if err := s.ResourceUpdated(r.Context(), &mcp.ResourceUpdatedNotificationParams{URI: "ui://page"}); err != nil {
					http.Error(w, "cannot emit update", http.StatusInternalServerError)
					return
				}
			}
		case "downgrade", "restore":
			f.downgrade.Store(r.URL.Query().Get("action") == "downgrade")
		default:
			http.Error(w, "unknown test action", http.StatusBadRequest)
			return
		}
	} else if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"calls":%d,"effects":%d,"listens":%d,"probes":%d,"gets":%d,"activeListens":%d,"waiting":%d}`, f.calls.Load(), f.effects.Load(), f.listens.Load(), f.probes.Load(), f.gets.Load(), f.activeListens.Load(), f.waiting.Load())
}

func (f *interactiveFixture) addLegacyTool(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{Name: "check"}, func(ctx context.Context, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		f.calls.Add(1)
		ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		id := req.Session.ID()
		if _, busy := f.pending.LoadOrStore(id, cancel); busy {
			return nil, nil, fmt.Errorf("concurrent calls on one leased session")
		}
		defer f.pending.Delete(id)
		f.waiting.Add(1)
		roots, err := req.Session.ListRoots(ctx, &mcp.ListRootsParams{})
		f.waiting.Add(-1)
		if err != nil {
			return nil, nil, err
		}
		if len(roots.Roots) != 1 || roots.Roots[0].URI != "file:///fixture" {
			return nil, nil, fmt.Errorf("unexpected roots")
		}
		form, err := req.Session.Elicit(ctx, &mcp.ElicitParams{Message: "Continue?", RequestedSchema: map[string]any{
			"type": "object", "properties": map[string]any{"confirm": map[string]any{"type": "boolean"}}, "required": []string{"confirm"},
		}})
		if err != nil {
			return nil, nil, err
		}
		if form.Action != "accept" || form.Content["confirm"] != true {
			return nil, nil, fmt.Errorf("unexpected form")
		}
		sample, err := req.Session.CreateMessage(ctx, &mcp.CreateMessageParams{MaxTokens: 16, Messages: []*mcp.SamplingMessage{
			{Role: "user", Content: &mcp.TextContent{Text: "sample"}},
		}})
		if err != nil {
			return nil, nil, err
		}
		f.effects.Add(1)
		return &mcp.CallToolResult{Content: []mcp.Content{sample.Content}}, nil, nil
	})
}

func (f *interactiveFixture) addModernTool(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{Name: "check"}, func(_ context.Context, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		f.calls.Add(1)
		inputs := req.Params.InputResponses
		switch req.Params.RequestState {
		case "":
			if len(inputs) != 0 {
				return nil, nil, fmt.Errorf("unexpected inputs")
			}
			return &mcp.CallToolResult{InputRequests: mcp.InputRequestMap{"where": &mcp.ListRootsParams{}}, RequestState: "roots"}, nil, nil
		case "roots":
			roots, ok := inputs["where"].(*mcp.ListRootsResult)
			if len(inputs) != 1 || !ok || len(roots.Roots) != 1 || roots.Roots[0].URI != "file:///fixture" {
				return nil, nil, fmt.Errorf("unexpected roots")
			}
			return &mcp.CallToolResult{InputRequests: mcp.InputRequestMap{"ask": &mcp.ElicitParams{Message: "Continue?", RequestedSchema: map[string]any{
				"type": "object", "properties": map[string]any{"confirm": map[string]any{"type": "boolean"}}, "required": []string{"confirm"},
			}}}, RequestState: "form"}, nil, nil
		case "form":
			form, ok := inputs["ask"].(*mcp.ElicitResult)
			if len(inputs) != 1 || !ok || form.Action != "accept" || form.Content["confirm"] != true {
				return nil, nil, fmt.Errorf("unexpected form")
			}
			return &mcp.CallToolResult{InputRequests: mcp.InputRequestMap{"generate": &mcp.CreateMessageParams{MaxTokens: 16, Messages: []*mcp.SamplingMessage{{Role: "user", Content: &mcp.TextContent{Text: "sample"}}}}}, RequestState: "sample"}, nil, nil
		case "sample":
			sample, ok := inputs["generate"].(*mcp.CreateMessageWithToolsResult)
			if len(inputs) != 1 || !ok || sample.Model != "fixture" {
				return nil, nil, fmt.Errorf("unexpected sample")
			}
			f.effects.Add(1)
			return &mcp.CallToolResult{Content: sample.Content}, nil, nil
		default:
			return nil, nil, fmt.Errorf("unknown state")
		}
	})
}
