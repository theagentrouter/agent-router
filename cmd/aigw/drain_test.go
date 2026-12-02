// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// fakeEnvoyAdmin serves the parts of the Envoy admin API that draining uses.
type fakeEnvoyAdmin struct {
	server        *httptest.Server
	drained       atomic.Bool
	drainStatus   int
	active        atomic.Int32
	adminActive   int
	statsRequests atomic.Int32
	statsBody     string
	statsDelay    time.Duration
	// configDumpBody is served for the dynamic listeners config dump.
	configDumpBody string
}

func newFakeEnvoyAdmin(t *testing.T) *fakeEnvoyAdmin {
	t.Helper()
	f := &fakeEnvoyAdmin{drainStatus: http.StatusOK, adminActive: 1}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/drain_listeners" && r.Method == http.MethodPost && r.URL.Query().Has("graceful"):
			f.drained.Store(true)
			w.WriteHeader(f.drainStatus)
		case r.URL.Path == "/config_dump" && r.URL.Query().Get("resource") == "dynamic_listeners":
			_, _ = io.WriteString(w, f.configDumpBody)
		case r.URL.Path == "/stats" && r.URL.Query().Get("format") == "json":
			f.statsRequests.Add(1)
			select {
			case <-time.After(f.statsDelay):
			case <-r.Context().Done():
				return
			}
			if f.statsBody != "" {
				_, _ = io.WriteString(w, f.statsBody)
				return
			}
			_, _ = fmt.Fprintf(w, `{"stats":[{"name":"http.admin.downstream_rq_active","value":%d},`+
				`{"name":"http.http-8888.downstream_rq_active","value":%d},`+
				`{"name":"http.eg-ready-http.downstream_rq_active","value":0},`+
				`{"name":"listener.0.0.0.0_8888.downstream_rq_active"}]}`, f.adminActive, f.active.Load())
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeEnvoyAdmin) Port() int {
	_, port, _ := net.SplitHostPort(f.server.Listener.Addr().String())
	p, _ := strconv.Atoi(port)
	return p
}

func (f *fakeEnvoyAdmin) Do(req *http.Request) (*http.Response, error) {
	return f.server.Client().Do(req)
}

func (f *fakeEnvoyAdmin) Get(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.server.URL+path, nil)
	if err != nil {
		return nil, err
	}
	resp, err := f.server.Client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

func Test_drainEnvoy(t *testing.T) {
	t.Run("no requests in flight", func(t *testing.T) {
		f := newFakeEnvoyAdmin(t)
		require.NoError(t, drainEnvoy(t.Context(), f, time.Millisecond))
		require.True(t, f.drained.Load())
		require.Equal(t, int32(1), f.statsRequests.Load(), "the admin API's own request must not count")
	})

	t.Run("waits for requests in flight", func(t *testing.T) {
		f := newFakeEnvoyAdmin(t)
		f.active.Store(2)
		time.AfterFunc(100*time.Millisecond, func() { f.active.Store(0) })

		start := time.Now()
		require.NoError(t, drainEnvoy(t.Context(), f, 10*time.Millisecond))
		require.GreaterOrEqual(t, time.Since(start), 100*time.Millisecond)
		require.Greater(t, f.statsRequests.Load(), int32(1))
	})

	t.Run("gives up when ctx is done", func(t *testing.T) {
		f := newFakeEnvoyAdmin(t)
		f.active.Store(3)
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		require.EqualError(t, drainEnvoy(ctx, f, 10*time.Millisecond), "context deadline exceeded with 3 requests in flight")
	})

	t.Run("drain request rejected", func(t *testing.T) {
		f := newFakeEnvoyAdmin(t)
		f.drainStatus = http.StatusMethodNotAllowed
		require.EqualError(t, drainEnvoy(t.Context(), f, time.Millisecond), "failed to drain the Envoy listeners: 405 Method Not Allowed")
	})

	t.Run("ctx done before the stats could be read", func(t *testing.T) {
		f := newFakeEnvoyAdmin(t)
		f.statsDelay = time.Second
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		require.EqualError(t, drainEnvoy(ctx, f, 10*time.Millisecond), "context deadline exceeded before the active requests could be read")
	})

	t.Run("unreadable stats until ctx is done", func(t *testing.T) {
		f := newFakeEnvoyAdmin(t)
		f.statsBody = "not json"
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		require.ErrorContains(t, drainEnvoy(ctx, f, 10*time.Millisecond), "context deadline exceeded; last error reading the active requests: failed to parse the Envoy stats")
	})
}

func Test_untilDrained(t *testing.T) {
	t.Run("no drain timeout returns the signal context", func(t *testing.T) {
		signalCtx, cancel := context.WithCancel(t.Context())
		defer cancel()
		serveCtx, stop := untilDrained(signalCtx, 0, &envoyAdminRef{}, io.Discard, slog.New(slog.DiscardHandler))
		defer stop()
		require.Equal(t, signalCtx, serveCtx)
	})

	t.Run("serving continues until the drain ends", func(t *testing.T) {
		f := newFakeEnvoyAdmin(t)
		f.active.Store(1)
		admin := &envoyAdminRef{}
		admin.set(f)
		var stderr bytes.Buffer
		signalCtx, signal := context.WithCancel(t.Context())
		serveCtx, stop := untilDrained(signalCtx, time.Minute, admin, &stderr, slog.New(slog.DiscardHandler))
		defer stop()

		signal()
		require.Eventually(t, f.drained.Load, time.Second, time.Millisecond)
		require.NoError(t, serveCtx.Err(), "stopped serving with a request in flight")

		f.active.Store(0)
		select {
		case <-serveCtx.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("serving did not stop after the drain")
		}
		require.Equal(t, "draining Envoy for up to 1m0s\n", stderr.String())
	})

	t.Run("serving stops at the drain timeout", func(t *testing.T) {
		f := newFakeEnvoyAdmin(t)
		f.active.Store(1)
		admin := &envoyAdminRef{}
		admin.set(f)
		var logs bytes.Buffer
		signalCtx, signal := context.WithCancel(t.Context())
		serveCtx, stop := untilDrained(signalCtx, 100*time.Millisecond, admin, io.Discard, slog.New(slog.NewTextHandler(&logs, nil)))
		defer stop()

		start := time.Now()
		signal()
		<-serveCtx.Done()
		require.GreaterOrEqual(t, time.Since(start), 100*time.Millisecond)
		require.Contains(t, logs.String(), "Stopping before Envoy drained")
	})

	t.Run("Envoy never became ready", func(t *testing.T) {
		signalCtx, signal := context.WithCancel(t.Context())
		serveCtx, stop := untilDrained(signalCtx, time.Minute, &envoyAdminRef{}, io.Discard, slog.New(slog.DiscardHandler))
		defer stop()
		signal()
		select {
		case <-serveCtx.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("serving did not stop")
		}
	})

	t.Run("stopping before a signal", func(t *testing.T) {
		serveCtx, stop := untilDrained(t.Context(), time.Minute, &envoyAdminRef{}, io.Discard, slog.New(slog.DiscardHandler))
		stop()
		<-serveCtx.Done()
	})
}
