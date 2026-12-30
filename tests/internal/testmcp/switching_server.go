// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package testmcp

import (
	"fmt"
	"io"
	"net/http"
	"sync"

	"github.com/envoyproxy/ai-gateway/internal/json"
)

// Change the discovery response without updating a Service or MCPRoute.
// An xDS reload would clear the cache and hide a missed invalidation.
type switchingBackend struct {
	mu                        sync.Mutex
	mode                      string
	probes, calls, unexpected int
}

// NewSwitchingBackend returns separate MCP and test control handlers.
// Bind the control handler only to loopback.
func NewSwitchingBackend() (http.Handler, http.Handler) {
	b := &switchingBackend{mode: "legacy"}
	return b, http.HandlerFunc(b.control)
}

func (b *switchingBackend) control(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch r.Method {
	case http.MethodPost:
		switch mode := r.URL.Query().Get("mode"); mode {
		case "legacy", "legacy-http400", "modern", "denied", "wrong-id", "malformed":
			b.mode = mode
		default:
			http.Error(w, "unknown mode", http.StatusBadRequest)
			return
		}
	case http.MethodGet:
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"probes":%d,"calls":%d,"unexpected":%d}`, b.probes, b.calls, b.unexpected)
}

func (b *switchingBackend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var msg jsonRPCRequest
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<16))
	valid := r.Method == http.MethodPost && err == nil && json.Unmarshal(body, &msg) == nil &&
		len(msg.ID) != 0 && string(msg.ID) != "null" && validModernRequest(r, &msg)
	var params struct {
		Arguments map[string]string `json:"arguments"`
	}
	if valid && msg.Method == "tools/call" {
		valid = r.Header.Get(mcpNameHeader) == "echo" && json.Unmarshal(msg.Params, &params) == nil &&
			len(params.Arguments) == 1 && params.Arguments["text"] == "test"
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !valid {
		b.unexpected++
		http.Error(w, "unexpected request", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch msg.Method {
	case "server/discover":
		b.probes++
		switch b.mode {
		case "modern":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"resultType":"complete","supportedVersions":["2026-07-28"],"capabilities":{"tools":{}},"cacheScope":"public","ttlMs":60000}}`, msg.ID)
		case "denied":
			http.Error(w, "denied", http.StatusForbidden)
		case "malformed":
			fmt.Fprint(w, `{"jsonrpc":`)
		case "wrong-id":
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":"not-this-probe","error":{"code":-32601,"message":"unknown method"}}`)
		case "legacy", "legacy-http400":
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"unknown method"}}`, msg.ID)
		}
	case "tools/call":
		b.calls++
		if b.mode == "legacy-http400" {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32022,"message":"unsupported protocol version","data":{"supported":["2025-11-25"],"requested":"2026-07-28"}}}`, msg.ID)
			return
		}
		if b.mode != "modern" {
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32022,"message":"unsupported protocol version"}}`, msg.ID)
			return
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"resultType":"complete","content":[{"type":"text","text":%q}]}}`, msg.ID, params.Arguments["text"])
	default:
		b.unexpected++
		w.WriteHeader(http.StatusBadRequest)
	}
}
