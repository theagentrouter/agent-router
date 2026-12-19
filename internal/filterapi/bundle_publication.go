// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package filterapi

import (
	"log/slog"
	"path/filepath"

	"github.com/fsnotify/fsnotify"
)

type bundleDirectoryWatch struct {
	watcher *fsnotify.Watcher
	events  <-chan fsnotify.Event
	errors  <-chan error
}

// Register before the initial read so a publication during startup can wake the watcher.
func watchBundleDirectory(path string, l *slog.Logger) bundleDirectoryWatch {
	w, err := fsnotify.NewWatcher()
	if err == nil {
		if err = w.Add(path); err == nil {
			return bundleDirectoryWatch{watcher: w, events: w.Events, errors: w.Errors}
		}
		_ = w.Close()
	}
	l.Warn("cannot watch config bundle directory; using polling", "path", path, "error", err)
	return bundleDirectoryWatch{}
}

func (w bundleDirectoryWatch) close() {
	if w.watcher != nil {
		_ = w.watcher.Close()
	}
}

func isBundlePublication(e fsnotify.Event) bool {
	name := filepath.Base(e.Name)
	return (name == ConfigBundleIndexFileName || name == "..data") && e.Op&(fsnotify.Create|fsnotify.Write|fsnotify.Rename) != 0
}

func (cw *bundleConfigWatcher) checkPublication() {
	_, err, shared := cw.loads.Do(bundleLoadKey, cw.load)
	if shared {
		// A request may already have read the previous generation when the event arrived.
		// Check again after the shared load finishes so the publication is not lost.
		_, err, _ = cw.loads.Do(bundleLoadKey, cw.load)
	}
	if err != nil {
		cw.l.Error("failed to update bundled config", slog.String("error", err.Error()))
	}
}
