// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

// Package testforwardproxy implements the HTTP forward proxy the e2e tests route upstream egress through.
//
// The proxy sends every request to one fixed target, whatever destination the client asks for.
// The tests point their backend at an address nothing answers on, so a request can only succeed
// through the proxy: a successful response proves the proxy was used, with no need to inspect its
// logs. The fixed target also keeps the proxy independent of how Envoy talks to it: Envoy's
// http_11_proxy transport socket sends a CONNECT for a TLS upstream but the plain request, in
// origin form, for a plaintext one (https://github.com/envoyproxy/envoy/issues/47687).
package testforwardproxy

import (
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"time"
)

const (
	// TargetEnvVar names the environment variable holding the "host:port" every request is
	// forwarded to.
	TargetEnvVar = "FORWARD_PROXY_TARGET"

	// dialTimeout bounds the connection to the target of a CONNECT tunnel.
	dialTimeout = 10 * time.Second
)

// Proxy is a forward proxy that sends every request to Target.
type Proxy struct {
	// Target is the "host:port" every request is forwarded to.
	Target string
	// Logger logs each request, to help debug a failing test. Nil discards the logs.
	Logger *log.Logger
}

// Requests other than CONNECT, in origin or absolute form alike, go through the standard library's
// reverse proxy: the target is fixed, so forwarding them is what a reverse proxy does.
func (p *Proxy) Serve(l net.Listener) error {
	logger := p.Logger
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	reverseProxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(&url.URL{Scheme: "http", Host: p.Target})
		},
		ErrorLog: logger,
	}
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			logger.Printf("from=%s request=%q target=%s", r.RemoteAddr, r.Method+" "+r.RequestURI, p.Target)
			if r.Method == http.MethodConnect {
				p.tunnel(logger, w, r)
				return
			}
			reverseProxy.ServeHTTP(w, r)
		}),
		ReadHeaderTimeout: 10 * time.Second,
		ErrorLog:          logger,
	}
	if err := server.Serve(l); !errors.Is(err, net.ErrClosed) {
		return err
	}
	return nil
}

// tunnel answers a CONNECT with 200 and then relays the connection to the target. The connection is
// taken over from the HTTP server, since it no longer carries HTTP once the tunnel is open.
func (p *Proxy) tunnel(logger *log.Logger, w http.ResponseWriter, r *http.Request) {
	upstream, err := net.DialTimeout("tcp", p.Target, dialTimeout)
	if err != nil {
		logger.Printf("from=%s dial %s: %v", r.RemoteAddr, p.Target, err)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer func() { _ = upstream.Close() }()

	client, buffered, err := http.NewResponseController(w).Hijack()
	if err != nil {
		logger.Printf("from=%s hijack: %v", r.RemoteAddr, err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer func() { _ = client.Close() }()
	if _, err = client.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n")); err != nil {
		return
	}

	done := make(chan struct{}, 2)
	go func() {
		// buffered, not client: the server may have read the client's first bytes already.
		_, _ = io.Copy(upstream, buffered)
		closeWrite(upstream)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(client, upstream)
		closeWrite(client)
		done <- struct{}{}
	}()
	<-done
	<-done
}

// closeWrite half-closes conn, so the peer sees the end of the stream while the other direction
// can still finish.
func closeWrite(conn net.Conn) {
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.CloseWrite()
		return
	}
	_ = conn.Close()
}
