// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package responsemutator

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLookupValidation(t *testing.T) {
	for _, cfg := range []HTTPRequest{
		{URL: "file:///etc", ResponseField: "key"},
		{URL: "//example", ResponseField: "key"},
		{URL: "https://user:pass@example", ResponseField: "key"},
		{URL: "https://example", Method: "DELETE", ResponseField: "key"},
		{URL: "https://example", ResponseField: "key", Timeout: "-1s"},
		{URL: "https://example", Timeout: "1s"},
	} {
		_, err := compileLookup(cfg)
		require.Error(t, err)
	}
	for _, addr := range []string{"127.0.0.1:80", "[::1]:8080", "[::ffff:169.254.169.254]:80", "[fe80::1]:443", "0.0.0.0:80"} {
		require.Error(t, checkDestination("tcp", addr, nil))
	}
	require.NoError(t, checkDestination("tcp", "10.0.0.1:8080", nil))
	q, err := compileLookup(HTTPRequest{URL: "http://127.0.0.1:8080", ResponseField: "value"})
	require.NoError(t, err)
	_, err = q.fetch(t.Context())
	require.ErrorContains(t, err, "HTTP lookup failed")
}

// Keep tests on the local test server, while using the production redirect policy.
func testLookup(t *testing.T, url string, method string) *lookup {
	t.Helper()
	q, err := compileLookup(HTTPRequest{URL: url, ResponseField: "token", Method: method})
	require.NoError(t, err)
	q.client = &http.Client{CheckRedirect: lookupClient.CheckRedirect}
	return q
}

func TestHTTPPerCall(t *testing.T) {
	var count atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Body != http.NoBody || r.Header.Get("X-Id") != "" || r.Header.Get("Authorization") != "" {
			t.Error("unexpected HTTP request")
		}
		if n := count.Add(1); n < 3 {
			_, _ = fmt.Fprintf(w, `{"token":"fresh-%d"}`, n)
		} else {
			http.Error(w, "private error", http.StatusForbidden)
		}
	}))
	defer server.Close()
	p, err := Compile(&Config{ToolCallArguments: Fields{Set: []Field{
		{Path: "token", ValueFrom: &Source{HTTP: &HTTPRequest{URL: server.URL, ResponseField: "token"}}},
	}}})
	require.NoError(t, err)
	op := p.ToolCallArguments.set[0].http
	require.Equal(t, 3*time.Second, op.timeout)
	op.client = server.Client()
	m := p.ToolCallArguments.Bind(t.Context(), map[string]string{"x-id": "id", "authorization": "private"})
	raw, err := m.Arguments(`{"q":1}`)
	require.NoError(t, err)
	require.JSONEq(t, `{"q":1,"token":"fresh-1"}`, raw)
	for i := 1; i <= 2; i++ {
		var stream Stream
		out, done, err := stream.Feed(m, `{"q":1,"token":"untrusted"`)
		require.NoError(t, err)
		require.Equal(t, `{"q":1`, out)
		require.False(t, done)
		require.Equal(t, int32(i), count.Load())
		tail, done, err := stream.Feed(m, "}")
		if i == 1 {
			require.NoError(t, err)
			require.True(t, done)
			require.Equal(t, `,"token":"fresh-2"}`, tail)
		} else {
			require.ErrorContains(t, err, "status")
			require.NotContains(t, err.Error(), "private")
			require.False(t, done)
			require.Empty(t, tail)
		}
	}
	require.Equal(t, int32(3), count.Load())
}

func TestHTTPResponse(t *testing.T) {
	for _, body := range []string{`[]`, `{"other":"secret"}`, `{"token":123}`, `{"token":false}`, `{"token":"secret","token":"y"}`, `{"token":`, `{"token":"` + strings.Repeat("s", maxLookupResponse) + `"}`} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				t.Error("expected GET")
			}
			_, _ = io.WriteString(w, body)
		}))
		q := testLookup(t, server.URL, http.MethodGet)
		_, err := q.fetch(t.Context())
		server.Close()
		require.Error(t, err)
		require.NotContains(t, err.Error(), "secret")
	}
}

func TestHTTPRedirectAndTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "/unexpected", http.StatusFound)
		case "/wait":
			<-r.Context().Done()
		default:
			t.Error("unexpected redirect")
		}
	}))
	defer srv.Close()
	_, err := testLookup(t, srv.URL+"/redirect", "").fetch(t.Context())
	require.ErrorContains(t, err, "status")
	q := testLookup(t, srv.URL+"/wait", "")
	q.timeout = 50 * time.Millisecond
	_, err = q.fetch(t.Context())
	require.ErrorIs(t, err, context.DeadlineExceeded)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = q.fetch(ctx)
	require.ErrorIs(t, err, context.Canceled)
}
