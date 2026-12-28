// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package filterapi

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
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

func TestConfigBundlePublication(t *testing.T) {
	for _, projected := range []bool{false, true} {
		name := "index rename"
		if projected {
			name = "projected volume swap"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			publish := func(generation string) {
				t.Helper()
				target := dir
				if projected {
					target = filepath.Join(dir, ".."+generation)
					require.NoError(t, os.Mkdir(target, 0o700))
				}
				raw := []byte("version: dev\nmcpConfig:\n  routes:\n  - backends:\n    - name: " + generation + "\n")
				index, err := MarshalConfigBundleIndex(&ConfigBundleIndex{
					Checksum: ConfigBundleChecksum(raw),
					Parts:    []ConfigBundlePart{{Name: "part", Path: "part"}},
				})
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(filepath.Join(target, "part"), raw, 0o600))
				require.NoError(t, os.WriteFile(filepath.Join(target, "index.tmp"), index, 0o600))
				// A different generation can have the same filesystem timestamps.
				stamp := time.Unix(1, 0)
				for _, file := range []string{"index.tmp", "part"} {
					require.NoError(t, os.Chtimes(filepath.Join(target, file), stamp, stamp))
				}
				require.NoError(t, os.Rename(filepath.Join(target, "index.tmp"), filepath.Join(target, ConfigBundleIndexFileName)))
				if projected {
					tmp := filepath.Join(dir, "..data_tmp")
					require.NoError(t, os.Symlink(filepath.Base(target), tmp))
					require.NoError(t, os.Rename(tmp, filepath.Join(dir, "..data")))
				}
			}
			if projected {
				for _, file := range []string{"part", ConfigBundleIndexFileName} {
					require.NoError(t, os.Symlink(filepath.Join("..data", file), filepath.Join(dir, file)))
				}
			}
			publish("first")
			rcv := &mockReceiver{}
			require.NoError(t, StartConfigBundleWatcher(t.Context(), dir, rcv, slog.Default(), 30*time.Second))
			require.Equal(t, "first", rcv.getConfig().MCPConfig.Routes[0].Backends[0].Name)
			publish("second")
			require.Eventually(t, func() bool {
				return rcv.getConfig().MCPConfig.Routes[0].Backends[0].Name == "second"
			}, 2*time.Second, 5*time.Millisecond)
		})
	}
}

func TestBundleConfigWatcherRejectsMismatchedPart(t *testing.T) {
	dir := t.TempDir()
	var received []string
	rcv := publicationReceiver(func(cfg *Config) {
		received = append(received, cfg.UUID)
	})
	cw := bundleConfigWatcher{path: dir, rcv: rcv, l: slog.Default(), versionStr: "dev"}

	write := func(name string, raw []byte, stamp time.Time) {
		t.Helper()
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, raw, 0o600))
		require.NoError(t, os.Chtimes(path, stamp, stamp))
	}
	writeIndex := func(part []byte, stamp time.Time) {
		t.Helper()
		index, err := MarshalConfigBundleIndex(&ConfigBundleIndex{
			Checksum: ConfigBundleChecksum(part),
			Parts:    []ConfigBundlePart{{Name: "part", Path: "part"}},
		})
		require.NoError(t, err)
		write(ConfigBundleIndexFileName, index, stamp)
	}

	first := []byte("version: dev\nuuid: first\n")
	next := []byte("version: dev\nuuid: next\n")
	t1 := time.Unix(1, 0)
	t2 := t1.Add(time.Second)
	write("part", first, t1)
	writeIndex(first, t1)
	require.NoError(t, cw.loadConfig(t.Context()))
	require.Equal(t, []string{"first"}, received)

	// The new part is valid, but the old index still describes the first bundle.
	write("part", next, t2)
	require.ErrorIs(t, cw.loadConfig(t.Context()), ErrBundleChecksumMismatch)
	require.Equal(t, []string{"first"}, received)

	// Publishing the matching index need not advance the bundle's latest mtime.
	writeIndex(next, t2)
	require.NoError(t, cw.loadConfig(t.Context()))
	require.Equal(t, []string{"first", "next"}, received)
}

func TestConfigBundlePollingFallback(t *testing.T) {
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
		cw := &bundleConfigWatcher{ctx: t.Context(), tick: tickInterval, path: bundleDir, rcv: rcv, l: logger, versionStr: "dev"}
		require.NoError(t, cw.loadConfig(t.Context()))
		go cw.watch(t.Context(), tickInterval, bundleDirectoryWatch{})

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
