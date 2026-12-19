// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package filterapi

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/stretchr/testify/require"
)

type publicationReceiver func(*Config)

func (receive publicationReceiver) LoadConfig(_ context.Context, cfg *Config) error {
	receive(cfg)
	return nil
}

func TestPublicationDuringRequestReload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		publish := func(name string) {
			t.Helper()
			raw := []byte("version: dev\nbackends:\n- name: " + name + "\n")
			index, err := MarshalConfigBundleIndex(&ConfigBundleIndex{
				Checksum: ConfigBundleChecksum(raw),
				Parts:    []ConfigBundlePart{{Name: "part", Path: "part"}},
			})
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "part"), raw, 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(dir, ConfigBundleIndexFileName), index, 0o600))
		}
		var received []string
		hold := make(chan struct{})
		release := sync.OnceFunc(func() { close(hold) })
		defer release()
		rcv := publicationReceiver(func(cfg *Config) {
			name := cfg.Backends[0].Name
			received = append(received, name)
			if name == "old" {
				<-hold
			}
		})
		cw := &bundleConfigWatcher{ctx: t.Context(), tick: time.Hour, path: dir, rcv: rcv, l: slog.Default(), versionStr: "dev"}
		publish("old")
		done := make(chan error, 1)
		go func() { done <- cw.reload(t.Context()) }()
		synctest.Wait()
		require.Equal(t, []string{"old"}, received)

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		require.ErrorIs(t, cw.reload(ctx), context.Canceled)

		publish("new")
		events := make(chan fsnotify.Event)
		go cw.watch(t.Context(), cw.tick, bundleDirectoryWatch{events: events})
		events <- fsnotify.Event{Name: ConfigBundleIndexFileName, Op: fsnotify.Create}
		synctest.Wait()
		require.Equal(t, []string{"old"}, received, "the file event must wait for the request's load")

		release()
		require.NoError(t, <-done)
		synctest.Wait()
		require.Equal(t, []string{"old", "new"}, received, "the event must pick up the new publication before the next tick")
	})
}

func TestBundleWatchErrors(t *testing.T) {
	dir := t.TempDir()
	logger, buf := newTestLoggerWithBuffer()
	err := StartConfigBundleWatcher(t.Context(), dir, &mockReceiver{}, logger, time.Hour)
	require.ErrorIs(t, err, fs.ErrNotExist)
	err = StartConfigBundleWatcher(t.Context(), filepath.Join(dir, "missing"), &mockReceiver{}, logger, time.Hour)
	require.ErrorIs(t, err, fs.ErrNotExist)
	require.Contains(t, buf.String(), "using polling")

	synctest.Test(t, func(t *testing.T) {
		cw := &bundleConfigWatcher{ctx: t.Context(), tick: time.Hour, path: dir, l: logger}
		events, errs := make(chan fsnotify.Event), make(chan error)
		go cw.watch(t.Context(), cw.tick, bundleDirectoryWatch{events: events, errors: errs})
		errs <- errors.New("overflow")
		close(events)
		close(errs)
		synctest.Wait()
		require.Contains(t, buf.String(), "overflow")
		require.Contains(t, buf.String(), "failed to update bundled config")
	})
}

// requestReloadReceiver captures the callback installed during watcher startup.
type requestReloadReceiver struct {
	mockReceiver
	reload func(context.Context) error
}

func (r *requestReloadReceiver) SetConfigReloader(reload func(context.Context) error) {
	r.reload = reload
}

func TestRequestReloadAfterIncompletePublication(t *testing.T) {
	dir := t.TempDir()
	raw := []byte("version: dev\nbackends:\n- name: ready\n")
	index, err := MarshalConfigBundleIndex(&ConfigBundleIndex{
		Checksum: ConfigBundleChecksum(raw),
		Parts:    []ConfigBundlePart{{Name: "part", Path: "part"}},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, ConfigBundleIndexFileName), index, 0o600))
	rcv := &requestReloadReceiver{}
	require.NoError(t, StartConfigBundleWatcher(t.Context(), dir, rcv, slog.Default(), time.Hour))
	require.Nil(t, rcv.getConfig())
	require.NotNil(t, rcv.reload)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "part"), raw, 0o600))
	require.NoError(t, rcv.reload(t.Context()))
	require.Equal(t, "ready", rcv.getConfig().Backends[0].Name)
}
