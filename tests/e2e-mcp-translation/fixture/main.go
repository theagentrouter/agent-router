// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

// The two approved Services share one legacy session store. The plaintext
// legacy control and the stateless server have their own listeners.
package main

import (
	"crypto/tls"
	"crypto/x509"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/tests/internal/testmcp"
)

// Only the gateway's discovery probe should fail. A direct tools/list
// on a stale, non-Auto route bypasses this rejection.
func rejectMarkedDiscovery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Test-Deny-Discovery") == "1" && r.Header.Get("Mcp-Method") == "server/discover" {
			http.Error(w, "discovery denied", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// The approved backend domain has one admission budget across both TLS
// paths. Count every new SDK session over the lifetime of this test Pod.
const maxAdmissions = 1024

func statefulHandler(s *mcp.Server, admissions *atomic.Int32, jsonResponse bool) http.Handler {
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		if admissions.Add(1) > maxAdmissions {
			return nil
		}
		return s
	}, &mcp.StreamableHTTPOptions{JSONResponse: jsonResponse, SessionTimeout: time.Minute})
}

func main() {
	_, s := testmcp.NewServer(&testmcp.Options{
		Port: 8080, ForceJSONResponse: true, DisableLog: true, WriteTimeout: time.Minute,
		AllowStatefulDiscovery: true, WrapHTTP: rejectMarkedDiscovery,
	})
	var admissions atomic.Int32
	live := newInteractive(&admissions)
	testmcp.NewModernServer(&testmcp.ModernOptions{
		Port: 8081, WriteTimeout: time.Minute, Strict: true,
		WrapHTTP: func(next http.Handler) http.Handler {
			return withInteractive(rejectMarkedDiscovery(next), live.modern)
		},
	})
	switching, control := testmcp.NewSwitchingBackend()
	for addr, handler := range map[string]http.Handler{
		":8082":          switching,
		"127.0.0.1:9090": withInteractive(control, http.HandlerFunc(live.control)),
	} {
		srv := &http.Server{Addr: addr, Handler: handler, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second}
		go func() { log.Fatal(srv.ListenAndServe()) }()
	}
	ca, err := os.ReadFile("/certs/ca.crt")
	if err != nil {
		log.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		log.Fatal("invalid client CA")
	}

	legacy := statefulHandler(s, &admissions, true)
	server := &http.Server{
		Addr: ":8443", ReadHeaderTimeout: 5 * time.Second, WriteTimeout: time.Minute,
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool},
		Handler:   withInteractive(trackSessions(legacy, log.Default()), live.legacy),
	}
	log.Fatal(server.ListenAndServeTLS("/certs/tls.crt", "/certs/tls.key"))
}

type legacySession struct {
	credential string
	posts      atomic.Int32
}

var probeMarker = regexp.MustCompile(`^probe-[0-9]+$`)

// Record the credential used on the actual echo and the result of each
// cleanup. Keep opaque session IDs inside the fixture, including on errors.
func trackSessions(next http.Handler, logger *log.Logger) http.Handler {
	var sessions sync.Map
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		identity := r.TLS.PeerCertificates[0].Subject.CommonName
		service := strings.TrimSuffix(r.TLS.ServerName, ".default.svc")
		prefix := "call-"
		if r.Method == http.MethodDelete {
			prefix = "cleanup-"
		} else {
			logger.Print("upstream-request")
		}
		credential, ok := strings.CutPrefix(identity, prefix)
		// Auto can discover the stateful SDK with the approved call
		// credential. Preserve the strict legacy-only control otherwise.
		method := r.Header.Get("Mcp-Method")
		probe := method == "server/discover" && r.Method == http.MethodPost &&
			r.Header.Get("Mcp-Protocol-Version") == "2026-07-28" &&
			r.Header.Get("Mcp-Session-Id") == "" && credential == service+"-auto"
		if !ok || !strings.HasPrefix(credential, service+"-") || (method != "" && !probe) {
			logger.Print("session-error credential or protocol")
			http.Error(w, "unexpected credential or protocol", http.StatusForbidden)
			return
		}
		if probe {
			logger.Printf("discovery credential=%s", identity)
			next.ServeHTTP(w, r)
			return
		}
		id := r.Header.Get("Mcp-Session-Id")
		if id != "" || r.Method == http.MethodDelete {
			entry, found := sessions.Load(id)
			if !found || entry.(*legacySession).credential != credential {
				logger.Print("session-error unknown session or wrong credential")
				http.Error(w, "session mismatch", http.StatusForbidden)
				return
			}
			// One initialized notification and one operation per anonymous caller.
			if r.Method == http.MethodPost && entry.(*legacySession).posts.Add(1) > 2 {
				logger.Print("session-error reused anonymous session")
				http.Error(w, "anonymous session reused", http.StatusForbidden)
				return
			}
		}

		// The SDK fixture returns single-round JSON. Record its response
		// before the client can send the next request for this session.
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, r)
		switch {
		case r.Method == http.MethodDelete:
			if rec.Code == http.StatusOK || rec.Code == http.StatusNoContent {
				sessions.Delete(id)
				logger.Printf("session-cleaned credential=%s status=%d", identity, rec.Code)
			} else {
				logger.Printf("session-error DELETE status=%d", rec.Code)
			}
		case id == "" && rec.Code == http.StatusOK:
			key := rec.Header().Get("Mcp-Session-Id")
			if key == "" {
				logger.Print("session-error missing session ID")
			} else {
				sessions.Store(key, &legacySession{credential: credential})
				logger.Printf("session-opened credential=%s", identity)
			}
		case rec.Code == http.StatusOK:
			var reply struct {
				Result struct {
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
				} `json:"result"`
			}
			if json.Unmarshal(rec.Body.Bytes(), &reply) == nil && len(reply.Result.Content) == 1 {
				if marker := reply.Result.Content[0].Text; probeMarker.MatchString(marker) {
					logger.Printf("echo=%s credential=%s", marker, identity)
				}
			}
		}
		for key, values := range rec.Header() {
			w.Header()[key] = values
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	})
}
