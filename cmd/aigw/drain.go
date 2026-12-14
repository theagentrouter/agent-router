// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/envoyproxy/ai-gateway/internal/json"
)

// drainPollInterval is how often a drain checks whether Envoy still has requests in flight.
const drainPollInterval = 500 * time.Millisecond

// envoyAdmin is the part of the Envoy admin API client that draining needs.
type envoyAdmin interface {
	Port() int
	Do(req *http.Request) (*http.Response, error)
	Get(ctx context.Context, path string) ([]byte, error)
}

// envoyAdminRef holds the Envoy admin API client once Envoy is ready.
type envoyAdminRef struct {
	client atomic.Pointer[envoyAdmin]
}

func (r *envoyAdminRef) set(client envoyAdmin) { r.client.Store(&client) }

func (r *envoyAdminRef) get() envoyAdmin {
	if c := r.client.Load(); c != nil {
		return *c
	}
	return nil
}

// untilDrained returns a context for serving that outlives signalCtx: when signalCtx is done, Envoy is drained for
// up to drainTimeout, and only then is the returned context canceled. With a zero drainTimeout, aigw run stops at
// once, and signalCtx is returned as is.
func untilDrained(signalCtx context.Context, drainTimeout time.Duration, admin *envoyAdminRef, stderr io.Writer, logger *slog.Logger) (context.Context, context.CancelFunc) {
	if drainTimeout <= 0 {
		return signalCtx, func() {}
	}
	serveCtx, stop := context.WithCancel(context.WithoutCancel(signalCtx))
	go func() {
		select {
		case <-serveCtx.Done():
			return
		case <-signalCtx.Done():
		}
		if client := admin.get(); client != nil {
			_, _ = fmt.Fprintf(stderr, "draining Envoy for up to %v\n", drainTimeout)
			drainCtx, cancel := context.WithTimeout(serveCtx, drainTimeout)
			if err := drainEnvoy(drainCtx, client, drainPollInterval); err != nil {
				logger.Warn("Stopping before Envoy drained", "error", err)
			}
			cancel()
		}
		stop()
	}()
	return serveCtx, stop
}

// drainEnvoy makes Envoy stop accepting new connections gracefully and waits until it has no downstream requests in
// flight, or ctx is done.
func drainEnvoy(ctx context.Context, admin envoyAdmin, pollInterval time.Duration) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		fmt.Sprintf("http://127.0.0.1:%d/drain_listeners?graceful", admin.Port()), nil)
	if err != nil {
		return err
	}
	resp, err := admin.Do(req)
	if err != nil {
		return fmt.Errorf("failed to drain the Envoy listeners: %w", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("failed to drain the Envoy listeners: %s", resp.Status)
	}

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	var (
		active  int
		readErr error
		read    bool
	)
	for {
		n, err := activeDownstreamRequests(ctx, admin)
		// A read that fails because ctx is done says nothing about Envoy, so it doesn't replace the last one.
		if ctx.Err() == nil {
			active, readErr, read = n, err, true
			if err == nil && n == 0 {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			switch {
			case !read:
				return fmt.Errorf("%w before the active requests could be read", ctx.Err())
			case readErr != nil:
				return fmt.Errorf("%w; last error reading the active requests: %w", ctx.Err(), readErr)
			default:
				return fmt.Errorf("%w with %d requests in flight", ctx.Err(), active)
			}
		case <-ticker.C:
		}
	}
}

// activeDownstreamRequests returns the number of downstream HTTP requests in flight on Envoy's listeners, not
// counting the admin API's own.
func activeDownstreamRequests(ctx context.Context, admin envoyAdmin) (int, error) {
	raw, err := admin.Get(ctx, "/stats?format=json&filter=downstream_rq_active$")
	if err != nil {
		return 0, err
	}
	var stats struct {
		Stats []struct {
			Name  string `json:"name"`
			Value *int   `json:"value"`
		} `json:"stats"`
	}
	if err = json.Unmarshal(raw, &stats); err != nil {
		return 0, fmt.Errorf("failed to parse the Envoy stats: %w", err)
	}
	active := 0
	for _, s := range stats.Stats {
		if s.Value == nil || !strings.HasPrefix(s.Name, "http.") || strings.HasPrefix(s.Name, "http.admin.") {
			continue
		}
		active += *s.Value
	}
	return active, nil
}
