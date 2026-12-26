// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mainlib

import (
	"context"
	"log/slog"
	"net/http"
	"time"
)

type processorLifecycle struct {
	serve              func() error
	gracefulStop, stop func()
	servers            []*http.Server
	sessions           interface {
		BeginSessionShutdown()
		ShutdownSessions(context.Context) error
	}
	closeHealth      func() error
	tracing, metrics func(context.Context) error
}

// Own shutdown on both cancellation and unexpected Serve exits. In
// particular, Serve can return before GracefulStop finishes draining.
func runProcessor(ctx context.Context, l *slog.Logger, p *processorLifecycle) error {
	served := make(chan error, 1)
	go func() { served <- p.serve() }()
	var serveErr error
	select {
	case serveErr = <-served:
		served = nil
	case <-ctx.Done():
	}

	end := time.Now().Add(5 * time.Second)
	total, cancel := context.WithDeadline(context.Background(), end)
	defer cancel()
	drain, stopDrain := context.WithDeadline(total, end.Add(-2*time.Second))
	defer stopDrain()
	p.sessions.BeginSessionShutdown()
	drained := make(chan struct{}, len(p.servers)+2)
	go func() { p.gracefulStop(); drained <- struct{}{} }()
	go func() {
		if err := p.closeHealth(); err != nil {
			l.Error("Failed to close health check client", "error", err)
		}
		drained <- struct{}{}
	}()
	for _, srv := range p.servers {
		go func() {
			if err := srv.Shutdown(drain); err != nil {
				_ = srv.Close()
			}
			drained <- struct{}{}
		}()
	}
	if !waitForShutdown(drain, drained, len(p.servers)+2) {
		go p.stop()
		for _, srv := range p.servers {
			go func() { _ = srv.Close() }()
		}
	}
	// Reserve the last second for exporters. Session shutdown cancels
	// remaining operations and waits only until this earlier deadline.
	cleanup, stopCleanup := context.WithDeadline(total, end.Add(-time.Second))
	defer stopCleanup()
	if err := p.sessions.ShutdownSessions(cleanup); err != nil {
		l.Warn("MCP session cleanup incomplete", "error", err)
	}
	flushed := make(chan struct{}, 2)
	for name, shutdown := range map[string]func(context.Context) error{"tracing": p.tracing, "metrics": p.metrics} {
		go func() {
			if err := shutdown(total); err != nil {
				l.Warn("Telemetry shutdown failed", "component", name, "error", err)
			}
			flushed <- struct{}{}
		}()
	}
	if !waitForShutdown(total, flushed, 2) {
		l.Warn("Telemetry shutdown timed out")
	}
	if served != nil {
		select {
		case serveErr = <-served:
		case <-total.Done():
			select {
			case serveErr = <-served:
			default:
				return total.Err()
			}
		}
	}
	return serveErr
}

func waitForShutdown(ctx context.Context, done <-chan struct{}, count int) bool {
	for range count {
		select {
		case <-ctx.Done():
			return false
		case <-done:
		}
	}
	return true
}
