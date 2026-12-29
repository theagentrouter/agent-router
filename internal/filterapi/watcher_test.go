// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package filterapi

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	internaltesting "github.com/envoyproxy/ai-gateway/internal/testing"
)

// mockReceiver is a mock implementation of Receiver.
type mockReceiver struct {
	cfg *Config
	mux sync.Mutex
}

// LoadConfig implements ConfigReceiver.
func (m *mockReceiver) LoadConfig(_ context.Context, cfg *Config) error {
	m.mux.Lock()
	defer m.mux.Unlock()
	m.cfg = cfg
	return nil
}

func (m *mockReceiver) getConfig() *Config {
	m.mux.Lock()
	defer m.mux.Unlock()
	return m.cfg
}

// newTestLoggerWithBuffer creates a new logger with a buffer for testing and asserting the output.
func newTestLoggerWithBuffer() (*slog.Logger, internaltesting.OutBuffer) {
	buf := internaltesting.CaptureOutput("test")[0]
	logger := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{
		Level: slog.LevelDebug,
	}))
	return logger, buf
}

func TestStartConfigBundleWatcher(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tmpdir := t.TempDir()
		bundleDir := filepath.Join(tmpdir, "bundle")
		require.NoError(t, os.MkdirAll(filepath.Join(bundleDir, "parts"), 0o700))
		rcv := &mockReceiver{}
		const tickInterval = time.Millisecond

		writeBundle := func(cfg string) {
			raw := []byte(cfg)
			requireAtomicWriteFile(t, tickInterval, filepath.Join(bundleDir, "parts/000"), raw, 0o600)
			idx := &ConfigBundleIndex{
				Checksum: ConfigBundleChecksum(raw),
				Parts: []ConfigBundlePart{
					{Name: "part-000", Path: "parts/000"},
				},
			}
			idxRaw, err := MarshalConfigBundleIndex(idx)
			require.NoError(t, err)
			requireAtomicWriteFile(t, tickInterval, filepath.Join(bundleDir, ConfigBundleIndexFileName), idxRaw, 0o600)
		}

		writeBundle("version: dev\nbackends:\n- name: first\n")
		logger, buf := newTestLoggerWithBuffer()
		err := StartConfigBundleWatcher(t.Context(), bundleDir, rcv, logger, tickInterval, &recordingLoadMetrics{})
		require.NoError(t, err)

		require.Eventually(t, func() bool {
			cfg := rcv.getConfig()
			return cfg != nil && len(cfg.Backends) == 1 && cfg.Backends[0].Name == "first"
		}, time.Second, tickInterval)

		writeBundle("version: dev\nbackends:\n- name: second\n")
		require.Eventually(t, func() bool {
			cfg := rcv.getConfig()
			return cfg != nil && len(cfg.Backends) == 1 && cfg.Backends[0].Name == "second"
		}, time.Second, tickInterval)
		secondCfg := rcv.getConfig()

		writeBundle("version: some-new-version\nbackends:\n- name: rejected\n")
		time.Sleep(2 * tickInterval)
		require.Equal(t, secondCfg, rcv.getConfig(), "config should not change after a version mismatch")
		require.Eventually(t, func() bool {
			return strings.Contains(buf.String(), "failed to update bundled config")
		}, time.Second, tickInterval, buf.String())
	})
}

// recordingLoadMetrics is a [ConfigLoadMetrics] that keeps the result of every recorded load.
type recordingLoadMetrics struct {
	results []bool
	mux     sync.Mutex
}

// RecordConfigLoad implements [ConfigLoadMetrics.RecordConfigLoad].
func (r *recordingLoadMetrics) RecordConfigLoad(_ context.Context, success bool) {
	r.mux.Lock()
	defer r.mux.Unlock()
	r.results = append(r.results, success)
}

func (r *recordingLoadMetrics) getResults() []bool {
	r.mux.Lock()
	defer r.mux.Unlock()
	return slices.Clone(r.results)
}

// failingReceiver is a [ConfigReceiver] that rejects every config after the first one.
type failingReceiver struct{ loaded bool }

// LoadConfig implements [ConfigReceiver.LoadConfig].
func (f *failingReceiver) LoadConfig(context.Context, *Config) error {
	if f.loaded {
		return errors.New("rejected")
	}
	f.loaded = true
	return nil
}

func TestStartConfigBundleWatcher_loadMetrics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const tickInterval = time.Second
		bundleDir := t.TempDir()
		partPath, indexPath := filepath.Join(bundleDir, "part"), filepath.Join(bundleDir, ConfigBundleIndexFileName)
		writeBundle := func(cfg string) {
			idx, err := MarshalConfigBundleIndex(&ConfigBundleIndex{
				Checksum: ConfigBundleChecksum([]byte(cfg)),
				Parts:    []ConfigBundlePart{{Name: "part", Path: "part"}},
			})
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(partPath, []byte(cfg), 0o600))
			require.NoError(t, os.WriteFile(indexPath, idx, 0o600))
			for _, f := range []string{partPath, indexPath} {
				require.NoError(t, os.Chtimes(f, time.Now(), time.Now()))
			}
		}
		// The clock is the fake one of the synctest bubble, so this does not wait and runs exactly one tick.
		nextTick := func() {
			time.Sleep(tickInterval)
			synctest.Wait()
		}

		writeBundle("version: dev\n")
		logger, _ := newTestLoggerWithBuffer()
		m, failing := &recordingLoadMetrics{}, &recordingLoadMetrics{}
		require.NoError(t, StartConfigBundleWatcher(t.Context(), bundleDir, &mockReceiver{}, logger, tickInterval, m))
		require.NoError(t, StartConfigBundleWatcher(t.Context(), bundleDir, &failingReceiver{}, logger, tickInterval, failing))
		require.Equal(t, []bool{true}, m.getResults(), "the first load")

		nextTick()
		require.Equal(t, []bool{true}, m.getResults(), "an unchanged config must not be counted")

		writeBundle("version: some-new-version\n")
		nextTick()
		require.Equal(t, []bool{true, false}, m.getResults(), "a version mismatch")
		nextTick()
		require.Equal(t, []bool{true, false, false}, m.getResults(), "the same failure counts on every tick")

		require.NoError(t, os.Remove(indexPath))
		nextTick()
		require.Equal(t, []bool{true, false, false, false}, m.getResults(), "an unreadable bundle")

		writeBundle("version: dev\n")
		nextTick()
		require.Equal(t, []bool{true, false, false, false, true}, m.getResults(), "the recovery")
		nextTick()
		require.Equal(t, []bool{true, false, false, false, true}, m.getResults(), "unchanged after the recovery")

		// The other receiver rejects the config that the first one accepts, and keeps failing.
		require.Equal(t, []bool{true, false, false, false, false, false}, failing.getResults())
	})
}

// requireAtomicWriteFile creates a temporary file, writes the data to it, and then renames it to the final filename.
// This is an alternative to os.WriteFile but in a way that ensures the write is atomic.
func requireAtomicWriteFile(t *testing.T, tickInterval time.Duration, filename string, data []byte, perm os.FileMode) {
	// Advance the test clock so each published file gets a later modification time.
	time.Sleep(2 * tickInterval)

	tempFile, err := os.CreateTemp(t.TempDir(), filepath.Base(filename)+".tmp.*")
	require.NoError(t, err, "failed to create temporary file for atomic write")
	tempName := tempFile.Name()
	_, err = tempFile.Write(data)
	require.NoError(t, err, "failed to write data to temporary file")
	err = tempFile.Chmod(perm)
	require.NoError(t, err, "failed to set permissions on temporary file")
	err = tempFile.Close()
	require.NoError(t, err, "failed to close temporary file")
	// The filesystem uses the real clock. Stamp the file with the test clock before publishing it.
	modTime := time.Now()
	require.NoError(t, os.Chtimes(tempName, modTime, modTime))
	err = os.Rename(tempName, filename)
	require.NoError(t, err, "failed to rename temporary file to final destination")
}
