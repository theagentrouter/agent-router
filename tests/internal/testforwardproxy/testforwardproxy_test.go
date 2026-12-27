// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package testforwardproxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

// startProxy starts a Proxy forwarding to target and returns its address.
func startProxy(t *testing.T, target string) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	go func() { _ = (&Proxy{Target: target}).Serve(l) }()
	return l.Addr().String()
}

// startTarget starts an HTTP server answering with the request's method and URL path.
func startTarget(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_, _ = fmt.Fprintf(w, "%s %s %s", r.Method, r.URL.Path, body)
	}))
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String()
}

// unreachableURL is a URL the client asks for that must not be dialed: the proxy forwards to its
// target instead. 192.0.2.1 is reserved for documentation (RFC 5737).
const unreachableURL = "http://192.0.2.1:8080/v1/chat/completions"

func requireResponse(t *testing.T, client *http.Client, want string) {
	t.Helper()
	resp, err := client.Post(unreachableURL, "application/json", http.NoBody)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, want, string(body))
}

// Envoy sends a request for a plaintext upstream to the proxy in origin form.
func TestProxy_originForm(t *testing.T) {
	proxyAddr := startProxy(t, startTarget(t))
	// Dialing the proxy directly makes the client send the request in origin form.
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, proxyAddr)
		},
	}}
	// Twice, so the second request goes over the kept-alive connection.
	requireResponse(t, client, "POST /v1/chat/completions ")
	requireResponse(t, client, "POST /v1/chat/completions ")
}

// A proxy-aware client sends a request for a plaintext upstream in absolute form.
func TestProxy_absoluteForm(t *testing.T) {
	proxyURL, err := url.Parse("http://" + startProxy(t, startTarget(t)))
	require.NoError(t, err)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	requireResponse(t, client, "POST /v1/chat/completions ")
}

// Envoy opens a CONNECT tunnel for a TLS upstream.
func TestProxy_connect(t *testing.T) {
	conn, err := net.Dial("tcp", startProxy(t, startTarget(t)))
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	br := bufio.NewReader(conn)

	_, err = conn.Write([]byte("CONNECT 192.0.2.1:443 HTTP/1.1\r\nHost: 192.0.2.1:443\r\n\r\n"))
	require.NoError(t, err)
	resp, err := http.ReadResponse(br, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	// The tunnel reaches the target.
	_, err = conn.Write([]byte("POST /v1/chat/completions HTTP/1.1\r\nHost: 192.0.2.1\r\nContent-Length: 2\r\n\r\nhi"))
	require.NoError(t, err)
	resp, err = http.ReadResponse(br, nil)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, "POST /v1/chat/completions hi", string(body))
}

func TestProxy_unreachableTarget(t *testing.T) {
	// A listener closed right away gives an address nothing listens on.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	target := l.Addr().String()
	require.NoError(t, l.Close())

	proxyURL, err := url.Parse("http://" + startProxy(t, target))
	require.NoError(t, err)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	resp, err := client.Post(unreachableURL, "application/json", http.NoBody)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusBadGateway, resp.StatusCode)
}
