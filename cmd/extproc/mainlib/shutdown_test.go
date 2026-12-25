// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mainlib

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

type sessionDrain struct {
	started, finished atomic.Bool
	block             bool
}

func (d *sessionDrain) BeginSessionShutdown() { d.started.Store(true) }
func (d *sessionDrain) ShutdownSessions(ctx context.Context) error {
	defer d.finished.Store(true)
	if d.block {
		<-ctx.Done()
		return ctx.Err()
	}
	time.Sleep(100 * time.Millisecond)
	return nil
}

func TestProcessorShutdown(t *testing.T) {
	for _, mode := range []string{"quick return", "listener error", "blocked stream", "blocked cleanup and exporter"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				start := time.Now()
				sessions := &sessionDrain{block: mode == "blocked cleanup and exporter"}
				var outOfOrder, forced atomic.Bool
				stopped, unblock := make(chan struct{}), make(chan struct{})
				var flushes atomic.Int32
				fault := errors.New("listener failed")
				flush := func(context.Context) error {
					if !sessions.finished.Load() {
						outOfOrder.Store(true)
					}
					flushes.Add(1)
					if sessions.block {
						<-unblock
					}
					return nil
				}
				p := &processorLifecycle{
					sessions: sessions,
					serve: func() error {
						if mode == "listener error" {
							return fault
						}
						<-stopped
						return nil
					},
					gracefulStop: func() {
						if !sessions.started.Load() {
							outOfOrder.Store(true)
						}
						if mode == "blocked stream" {
							<-stopped
							return
						}
						close(stopped)
						time.Sleep(100 * time.Millisecond)
					},
					stop:        func() { forced.Store(true); close(stopped) },
					closeHealth: func() error { return nil },
					tracing:     flush, metrics: flush,
				}
				if mode != "listener error" {
					cancel()
				}
				err := runProcessor(ctx, slog.Default(), p)
				close(unblock)
				if mode == "listener error" {
					require.ErrorIs(t, err, fault)
				} else {
					require.NoError(t, err)
				}
				require.False(t, outOfOrder.Load())
				require.Equal(t, mode == "blocked stream", forced.Load())
				require.Equal(t, int32(2), flushes.Load())
				elapsed := time.Since(start)
				switch mode {
				case "blocked stream":
					require.Equal(t, 3100*time.Millisecond, elapsed)
				case "blocked cleanup and exporter":
					require.Equal(t, 5*time.Second, elapsed)
				default:
					require.Equal(t, 200*time.Millisecond, elapsed)
				}
			})
		})
	}
}
