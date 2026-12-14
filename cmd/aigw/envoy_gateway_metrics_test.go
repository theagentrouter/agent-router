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
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func Test_readEnvoyGatewayUpdates(t *testing.T) {
	const header = "# HELP watchable_subscribe_total Total number of subscribed watchable queue.\n" +
		"# TYPE watchable_subscribe_total counter\n"
	for _, tc := range []struct {
		name, body string
		status     int
		want       envoyGatewayUpdates
		wantErr    string
	}{
		{
			name: "successes only",
			body: header + `watchable_subscribe_total{message="xds-ir",runner="xds",status="success"} 2
watchable_subscribe_total{message="provider-resources",runner="gateway-api",status="success"} 3
`,
			want: envoyGatewayUpdates{xds: 2},
		},
		{name: "metric not exposed yet", body: "# TYPE other_total counter\nother_total 1\n"},
		{
			name: "failures across runners",
			body: header + `watchable_subscribe_total{message="xds-ir",runner="xds",status="success"} 4
watchable_subscribe_total{message="xds-ir",reason="error",runner="xds",status="failure"} 1
watchable_subscribe_total{message="provider-resources",reason="error",runner="gateway-api",status="failure"} 2
`,
			want: envoyGatewayUpdates{xds: 4, failed: 3},
		},
		{name: "not found", body: "404", status: http.StatusNotFound, wantErr: "reading the Envoy Gateway metrics: 404 Not Found"},
		{name: "garbage", body: "watchable_subscribe_total{ 1\n", wantErr: "parsing the Envoy Gateway metrics: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "/metrics", r.URL.Path)
				if tc.status != 0 {
					w.WriteHeader(tc.status)
				}
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()

			got, err := readEnvoyGatewayUpdates(t.Context(), server.URL+"/metrics")
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}

	t.Run("hanging", func(t *testing.T) {
		release := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer server.Close()
		defer close(release)
		timeout := envoyGatewayMetricsTimeout
		envoyGatewayMetricsTimeout = 100 * time.Millisecond
		defer func() { envoyGatewayMetricsTimeout = timeout }()

		start := time.Now()
		_, err := readEnvoyGatewayUpdates(t.Context(), server.URL+"/metrics")
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Less(t, time.Since(start), 5*time.Second)
	})

	t.Run("unreachable", func(t *testing.T) {
		server := httptest.NewServer(http.NotFoundHandler())
		url := server.URL + "/metrics"
		server.Close()
		_, err := readEnvoyGatewayUpdates(t.Context(), url)
		require.ErrorContains(t, err, "reading the Envoy Gateway metrics: ")
	})
}

// fakeEnvoyGatewayMetrics serves the Envoy Gateway update counters, which tests move.
type fakeEnvoyGatewayMetrics struct {
	xds, failed atomic.Int32
	down        atomic.Bool
	// failNext makes the next requests fail.
	failNext atomic.Int32
	url      string
}

func newFakeEnvoyGatewayMetrics(t *testing.T) *fakeEnvoyGatewayMetrics {
	f := &fakeEnvoyGatewayMetrics{}
	f.xds.Store(1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if f.down.Load() || f.failNext.Add(-1) >= 0 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = fmt.Fprintf(w, "# TYPE watchable_subscribe_total counter\n"+
			`watchable_subscribe_total{message="xds-ir",runner="xds",status="success"} %d`+"\n"+
			`watchable_subscribe_total{message="xds-ir",reason="error",runner="xds",status="failure"} %d`+"\n",
			f.xds.Load(), f.failed.Load())
	}))
	t.Cleanup(server.Close)
	f.url = server.URL + "/metrics"
	return f
}

func Test_newEnvoyWatch(t *testing.T) {
	const (
		activeListener   = `{"configs":[{"name":"default/aigw-run/http","active_state":{"version_info":"1"}}]}`
		rejectedListener = `{"configs":[{"name":"default/aigw-run/http","active_state":{"version_info":"1"},` +
			`"error_state":{"details":"invalid jwks uri"}}]}`
		egFailure        = "envoy gateway failed to process the update and did not send it to Envoy; its log on stderr says why"
		listenerRejected = "envoy rejected listeners: default/aigw-run/http: invalid jwks uri"
	)
	timing := envoyWatchTiming{envoyGatewayTimeout: time.Second, envoyApplyTime: 50 * time.Millisecond, pollInterval: 10 * time.Millisecond}
	sent := func(m *fakeEnvoyGatewayMetrics) { m.xds.Add(1) }
	for _, tc := range []struct {
		name string
		// update moves the Envoy Gateway counters after the resources were replaced.
		update            func(m *fakeEnvoyGatewayMetrics)
		configDump        string
		noAdmin           bool
		metricsDown       bool
		wantErr           string
		wantLoggedWarning bool
	}{
		{name: "sent to Envoy and accepted", update: sent, configDump: activeListener},
		{name: "sent to Envoy, listener rejected", update: sent, configDump: rejectedListener, wantErr: listenerRejected},
		{
			// Envoy Gateway counts a failed xDS update both as processed and as failed.
			name:       "Envoy Gateway failed",
			update:     func(m *fakeEnvoyGatewayMetrics) { m.xds.Add(1); m.failed.Add(1) },
			configDump: rejectedListener, wantErr: egFailure,
		},
		{
			// Nothing to send, e.g. only the external processor configuration changed: a listener rejected
			// earlier was not rejected because of this reload.
			name: "nothing sent to Envoy", configDump: rejectedListener,
		},
		{name: "Envoy not ready yet", update: sent, noAdmin: true},
		{
			// Without the counts from before the update, whether Envoy Gateway applied it is unknown.
			name: "metrics unavailable", metricsDown: true, configDump: activeListener, wantLoggedWarning: true,
			wantErr: "could not verify that Envoy Gateway applied the update: reading the Envoy Gateway metrics: 503 Service Unavailable",
		},
		{
			name: "metrics unavailable, listener rejected", metricsDown: true, configDump: rejectedListener, wantLoggedWarning: true,
			wantErr: "could not verify that Envoy Gateway applied the update: reading the Envoy Gateway metrics: 503 Service Unavailable\n" +
				listenerRejected,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			metrics := newFakeEnvoyGatewayMetrics(t)
			metrics.down.Store(tc.metricsDown)
			admin := &envoyAdminRef{}
			if !tc.noAdmin {
				f := newFakeEnvoyAdmin(t)
				f.configDumpBody = tc.configDump
				admin.set(f)
			}
			var logs bytes.Buffer

			check := newEnvoyWatch(metrics.url, admin, timing, slog.New(slog.NewTextHandler(&logs, nil)))(t.Context())
			if tc.update != nil {
				time.AfterFunc(30*time.Millisecond, func() { tc.update(metrics) })
			}
			err := check(t.Context())

			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.wantErr)
			}
			require.Equal(t, tc.wantLoggedWarning, strings.Contains(logs.String(), "level=WARN"), logs.String())
		})
	}

	// The metrics answered for the baseline but not afterwards: the update cannot be confirmed, so it is reported
	// as unverified, and the listeners are still checked.
	t.Run("metrics unavailable after the reload", func(t *testing.T) {
		for _, tc := range []struct {
			name, configDump, wantErr string
		}{
			{name: "listeners fine", configDump: activeListener, wantErr: "could not verify that Envoy Gateway applied the update: " +
				"reading the Envoy Gateway metrics: 503 Service Unavailable"},
			{name: "listener rejected", configDump: rejectedListener, wantErr: "could not verify that Envoy Gateway applied the update: " +
				"reading the Envoy Gateway metrics: 503 Service Unavailable\n" + listenerRejected},
		} {
			t.Run(tc.name, func(t *testing.T) {
				metrics := newFakeEnvoyGatewayMetrics(t)
				f := newFakeEnvoyAdmin(t)
				f.configDumpBody = tc.configDump
				admin := &envoyAdminRef{}
				admin.set(f)

				check := newEnvoyWatch(metrics.url, admin, timing, slog.New(slog.DiscardHandler))(t.Context())
				metrics.down.Store(true)

				require.EqualError(t, check(t.Context()), tc.wantErr)
			})
		}
	})

	t.Run("a transient failure reading the counts before the update is retried", func(t *testing.T) {
		metrics := newFakeEnvoyGatewayMetrics(t)
		metrics.failNext.Store(2)
		var logs bytes.Buffer
		check := newEnvoyWatch(metrics.url, &envoyAdminRef{}, timing, slog.New(slog.NewTextHandler(&logs, nil)))(t.Context())
		time.AfterFunc(30*time.Millisecond, func() { metrics.xds.Add(1); metrics.failed.Add(1) })

		require.EqualError(t, check(t.Context()), egFailure)
		require.Empty(t, logs.String())
	})

	t.Run("waits for Envoy Gateway", func(t *testing.T) {
		metrics := newFakeEnvoyGatewayMetrics(t)
		slow := timing
		slow.envoyGatewayTimeout = 5 * time.Second
		check := newEnvoyWatch(metrics.url, &envoyAdminRef{}, slow, slog.New(slog.DiscardHandler))(t.Context())
		start := time.Now()
		time.AfterFunc(300*time.Millisecond, func() { metrics.xds.Add(1); metrics.failed.Add(1) })

		require.EqualError(t, check(t.Context()), egFailure)
		require.GreaterOrEqual(t, time.Since(start), 300*time.Millisecond)
		require.Less(t, time.Since(start), 5*time.Second)
	})

	t.Run("cancelled", func(t *testing.T) {
		metrics := newFakeEnvoyGatewayMetrics(t)
		slow := timing
		slow.envoyGatewayTimeout = time.Hour
		check := newEnvoyWatch(metrics.url, &envoyAdminRef{}, slow, slog.New(slog.DiscardHandler))(t.Context())
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		require.ErrorIs(t, check(ctx), context.DeadlineExceeded)
	})
}
