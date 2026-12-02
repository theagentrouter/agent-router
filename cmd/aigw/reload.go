// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

// extProcConfigSettleTime is how long a reload waits after writing the external processor's configuration before
// it hands the new resources to Envoy Gateway. The external processor checks its configuration every 5 seconds, so
// the new backends are known before Envoy routes requests to them.
const extProcConfigSettleTime = 6 * time.Second

// reloadStatusFileName is the file in the run directory where the outcome of the last reload is written.
const reloadStatusFileName = "reload-status.json"

// reloadStatus is the content of the reload status file.
type reloadStatus struct {
	// Time is when the reload finished.
	Time time.Time `json:"time"`
	// Success is true if the new configuration was applied.
	Success bool `json:"success"`
	// Error says why the reload failed. The previous configuration stays in use.
	Error string `json:"error,omitempty"`
}

// reloader applies a changed configuration file to a running `aigw run` without restarting it.
//
// A reload translates the configuration again, writes the new external processor configuration, waits for the
// external processor to load it, points the extension server at the new resources, and finally replaces the Envoy
// Gateway resources file. Envoy Gateway watches that file and updates Envoy through xDS. A configuration that fails
// to read or translate leaves the running one in place, and so does a reload that fails later: it puts back the
// external processor configuration and the extension server's resources. Changes to the Gateway listeners or the EnvoyProxy may still
// make Envoy Gateway restart Envoy.
type reloader struct {
	runCtx *runCmdContext
	// readConfig returns the AI Gateway configuration to apply.
	readConfig func() (string, error)
	// setClient points the extension server at the translated resources.
	setClient func(client.Client)
	// currentClient holds the resources the extension server reads from, which match Envoy's configuration.
	currentClient client.Client
	// egResourcesPath is the Envoy Gateway resources file.
	egResourcesPath string
	// statusPath is where the outcome of each reload is written.
	statusPath string
	// settleTime is how long to wait for the external processor to load its new configuration.
	settleTime time.Duration
	// systemTrustStorePath is where Envoy reads the system trust store; see checkSystemTrustStore.
	systemTrustStorePath string
	// mu serializes reloads.
	mu sync.Mutex
}

// reload applies the current configuration and records the outcome in the status file.
func (r *reloader) reload(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	err := r.apply(ctx)
	status := reloadStatus{Time: time.Now().UTC(), Success: err == nil}
	if err != nil {
		status.Error = err.Error()
	}
	if statusErr := writeReloadStatus(r.statusPath, status); statusErr != nil {
		r.runCtx.stderrLogger.Error("Failed to write reload status", "path", r.statusPath, "error", statusErr)
	}
	return err
}

func (r *reloader) apply(ctx context.Context) error {
	original, err := r.readConfig()
	if err != nil {
		return fmt.Errorf("failed to read the configuration: %w", err)
	}
	next, resources, fakeClient, filterConfig, err := r.translate(ctx, original)
	if err != nil {
		return err
	}
	// Staged first: past this point the only step that can fail before Envoy's resources are replaced is the
	// rename, and a failure from here on puts back the external processor configuration and the client.
	staged, err := stageFile(filepath.Dir(filepath.Dir(r.egResourcesPath)), resources)
	if err != nil {
		return fmt.Errorf("failed to write the Envoy Gateway resources: %w", err)
	}
	defer os.Remove(staged) //nolint:errcheck // gone after a successful rename.

	bundlePath := r.runCtx.extProcConfigBundlePath()
	runningExtProcConfig, err := readExtProcConfigBundle(bundlePath)
	if err != nil {
		return fmt.Errorf("failed to read the running external processor configuration: %w", err)
	}
	clientSwapped := false
	restore := func(cause error) error {
		if clientSwapped {
			r.setClient(r.currentClient)
		}
		var restoreErr error
		if runningExtProcConfig == nil {
			restoreErr = os.RemoveAll(bundlePath)
		} else {
			restoreErr = writeExtProcConfigBundle(bundlePath, runningExtProcConfig)
		}
		if restoreErr != nil {
			return fmt.Errorf("%w; restoring the running external processor configuration also failed: %w", cause, restoreErr)
		}
		return cause
	}
	if _, err = next.writeExtProcConfig(filterConfig); err != nil {
		return restore(err)
	}
	select {
	case <-time.After(r.settleTime):
	case <-ctx.Done():
		return restore(ctx.Err())
	}
	r.setClient(fakeClient)
	clientSwapped = true
	if err = os.Rename(staged, r.egResourcesPath); err != nil {
		return restore(fmt.Errorf("failed to write the Envoy Gateway resources: %w", err))
	}
	r.currentClient = fakeClient
	return nil
}

// translate translates the configuration. It returns the run context to write the result with, the Envoy Gateway
// resources, the client holding the translated AI Gateway resources and the external processor configuration. The
// translation panics on some invalid configurations; that is returned as an error so the running configuration stays
// in place.
func (r *reloader) translate(ctx context.Context, original string) (next *runCmdContext, resources []byte, fakeClient client.Client, filterConfig *filterapi.Config, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("failed to translate the configuration: %v", p)
		}
	}()
	var out bytes.Buffer
	nextCtx := *r.runCtx
	nextCtx.envoyGatewayResourcesOut = &out
	fakeClient, filterConfig, _, err = nextCtx.writeEnvoyResources(ctx, original)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("failed to translate the configuration: %w", err)
	}
	if err = checkSystemTrustStore(out.Bytes(), r.systemTrustStorePath); err != nil {
		return nil, nil, nil, nil, err
	}
	return &nextCtx, out.Bytes(), fakeClient, filterConfig, nil
}

// reloadOnSignal reloads the configuration on every signal received from signals until ctx is done.
func (r *reloader) reloadOnSignal(ctx context.Context, signals <-chan os.Signal) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-signals:
			r.runCtx.stderrLogger.Info("Reloading the configuration")
			if err := r.reload(ctx); err != nil {
				_, _ = fmt.Fprintf(r.runCtx.stderr, "configuration reload failed, keeping the running configuration: %v\n", err)
				continue
			}
			_, _ = fmt.Fprintln(r.runCtx.stderr, "configuration reloaded")
		}
	}
}

func writeReloadStatus(path string, status reloadStatus) error {
	raw, err := json.Marshal(status)
	if err != nil {
		return err
	}
	return writeFileAtomically(path, append(raw, '\n'), filepath.Dir(path))
}

// writeFileAtomically replaces path with data. The data is written to a temporary file in tmpDir, which must be on
// the same file system, and renamed into place, so readers never see a partially written file. tmpDir must not be
// a directory that a reader loads every file from.
func writeFileAtomically(path string, data []byte, tmpDir string) error {
	staged, err := stageFile(tmpDir, data)
	if err != nil {
		return err
	}
	defer os.Remove(staged) //nolint:errcheck // gone after a successful rename.
	return os.Rename(staged, path)
}

// stageFile writes data to a new temporary file in dir and returns its path, for renaming into place.
func stageFile(dir string, data []byte) (string, error) {
	tmp, err := os.CreateTemp(dir, ".aigw-*")
	if err != nil {
		return "", err
	}
	_, err = tmp.Write(data)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return "", err
	}
	return tmp.Name(), nil
}
