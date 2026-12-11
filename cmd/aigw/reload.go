// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/envoyproxy/ai-gateway/internal/extproc"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/mcpproxy"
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
// to read, translate or load in the external processor leaves the running one in place, and so does a reload that
// fails later: it puts back the
// external processor configuration and the extension server's resources. Envoy Gateway or Envoy can still reject
// a configuration that translated fine, e.g. a JWKS URI with an invalid port; a reload checks for that once they had
// time to apply it, and reports it. Changes to the Gateway listeners or the EnvoyProxy may still make Envoy
// Gateway restart Envoy.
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
	// validateExtProcConfig, if set, returns the error the external processor would return loading the
	// configuration. The external processor only logs such an error and keeps its previous configuration.
	validateExtProcConfig func(context.Context, *filterapi.Config) error
	// watchEnvoy, if set, is called right before the Envoy Gateway resources are replaced. The function it returns is
	// called right after, waits for Envoy Gateway and Envoy to apply them, and returns an error when they did not take
	// the new configuration.
	watchEnvoy func(context.Context) func(context.Context) error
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
	if r.validateExtProcConfig != nil {
		// The seeds are part of what the external processor loads, so they are set before validating.
		next.setEncryptionSeeds(filterConfig)
		if err = r.validateExtProcConfig(ctx, filterConfig); err != nil {
			return fmt.Errorf("the external processor would not load the configuration: %w", err)
		}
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
		// The external processor may have loaded the new configuration already; it loads the running one again
		// only on its next watch tick.
		select {
		case <-time.After(r.settleTime):
		case <-ctx.Done():
		}
		return cause
	}
	// Until Envoy switches to the new resources, it routes to the backends of the running configuration, so the
	// external processor keeps those that the new one removes or renames until then.
	transitionConfig := filterConfig
	if runningExtProcConfig != nil {
		if transitionConfig, err = withRetiredBackends(filterConfig, runningExtProcConfig); err != nil {
			return fmt.Errorf("failed to read the running external processor configuration: %w", err)
		}
	}
	if _, err = next.writeExtProcConfig(transitionConfig); err != nil {
		return restore(err)
	}
	select {
	case <-time.After(r.settleTime):
	case <-ctx.Done():
		return restore(ctx.Err())
	}
	r.setClient(fakeClient)
	clientSwapped = true
	var checkEnvoy func(context.Context) error
	if r.watchEnvoy != nil {
		checkEnvoy = r.watchEnvoy(ctx)
	}
	if err = os.Rename(staged, r.egResourcesPath); err != nil {
		return restore(fmt.Errorf("failed to write the Envoy Gateway resources: %w", err))
	}
	r.currentClient = fakeClient
	dropRetiredBackends := func() error {
		if transitionConfig == filterConfig {
			return nil
		}
		if _, writeErr := next.writeExtProcConfig(filterConfig); writeErr != nil {
			return fmt.Errorf("failed to drop the retired backends from the external processor configuration: %w", writeErr)
		}
		return nil
	}
	if checkEnvoy == nil {
		return dropRetiredBackends()
	}
	err = checkEnvoy(ctx)
	switch {
	case ctx.Err() != nil:
		// A check cut short by a shutdown says nothing about the configuration.
		return nil
	case err != nil:
		// Envoy may still route to the retired backends, so the external processor keeps them.
		return fmt.Errorf("%w: %w", errEnvoyRejected, err)
	default:
		return dropRetiredBackends()
	}
}

// withRetiredBackends returns config with the backends of the running external processor configuration that config
// no longer has, for the time Envoy still routes to them. running is the configuration as writeExtProcConfigBundle
// wrote it. It returns config itself when nothing is retired.
func withRetiredBackends(config *filterapi.Config, running []byte) (*filterapi.Config, error) {
	var runningConfig filterapi.Config
	if err := yaml.Unmarshal(running, &runningConfig); err != nil {
		return nil, err
	}
	var retired []filterapi.Backend
	for i := range runningConfig.Backends {
		name := runningConfig.Backends[i].Name
		if !slices.ContainsFunc(config.Backends, func(n filterapi.Backend) bool { return n.Name == name }) {
			retired = append(retired, runningConfig.Backends[i])
		}
	}
	if len(retired) == 0 {
		return config, nil
	}
	transition := *config
	transition.Backends = append(slices.Clip(config.Backends), retired...)
	return &transition, nil
}

// validateExtProcConfig loads the configuration the way the external processor and its MCP proxy do, without
// keeping it, and returns the error they would return.
func validateExtProcConfig(ctx context.Context, config *filterapi.Config) error {
	server, err := extproc.NewServer(slog.New(slog.DiscardHandler), false)
	if err != nil {
		return err
	}
	if err = server.LoadConfig(ctx, config); err != nil {
		return err
	}
	return mcpproxy.ValidateConfig(config)
}

// errEnvoyRejected is returned by a reload that Envoy did not fully take. Unlike other reload errors, the new
// configuration is in place for the AI Gateway: the extension server and the external processor use it, and Envoy
// Gateway keeps the resources, while Envoy keeps serving the parts it did not take in their previous version.
var errEnvoyRejected = errors.New("the configuration was applied to the AI Gateway, but Envoy did not take all of it " +
	"and keeps serving the previous version of the rest")

// envoyWatchTiming bounds how long a reload waits for Envoy Gateway and Envoy to apply new resources.
type envoyWatchTiming struct {
	// envoyGatewayTimeout is how long to wait for Envoy Gateway to process the replaced resources. Envoy Gateway sends
	// nothing to Envoy when the xDS does not change, e.g. when only the external processor configuration did.
	envoyGatewayTimeout time.Duration
	// envoyApplyTime is how long Envoy takes to apply an update Envoy Gateway sent.
	envoyApplyTime time.Duration
	// pollInterval is how often the Envoy Gateway metrics are read while waiting.
	pollInterval time.Duration
}

// defaultEnvoyWatchTiming leaves room for Envoy Gateway to notice the replaced file and batch the change.
var defaultEnvoyWatchTiming = envoyWatchTiming{envoyGatewayTimeout: 20 * time.Second, envoyApplyTime: 2 * time.Second, pollInterval: 250 * time.Millisecond}

// newEnvoyWatch returns a watchEnvoy for a reloader. Its check waits until Envoy Gateway processed the replaced
// resources, read from the Envoy Gateway metrics at metricsURL, and reports an update Envoy Gateway failed to process,
// e.g. an xDS snapshot that failed validation and was never sent to Envoy. Once Envoy Gateway sent the update, it
// gives Envoy timing.envoyApplyTime and reports the listeners Envoy rejected, read from Envoy's admin API. If the
// metrics cannot be read before or after the update, the update is reported as unverified and the listeners are
// checked as well.
func newEnvoyWatch(metricsURL string, envoyAdmin *envoyAdminRef, timing envoyWatchTiming, logger *slog.Logger) func(context.Context) func(context.Context) error {
	return func(ctx context.Context) func(context.Context) error {
		before, beforeErr := readEnvoyGatewayUpdatesWithRetries(ctx, metricsURL, timing)
		if beforeErr != nil {
			logger.Warn("Cannot check whether Envoy Gateway applies the reload", "error", beforeErr)
		}
		return func(ctx context.Context) error {
			sentToEnvoy := false
			var envoyGatewayErr error
			if beforeErr != nil {
				// Without the counts from before, a failed update cannot be told apart from one that was applied.
				envoyGatewayErr = fmt.Errorf("%w: %w", errEnvoyGatewayUnverified, beforeErr)
			} else {
				sentToEnvoy, envoyGatewayErr = waitForEnvoyGateway(ctx, metricsURL, before, timing)
				// Unless Envoy Gateway's outcome is unknown, there is nothing more to learn from Envoy.
				if envoyGatewayErr != nil && !errors.Is(envoyGatewayErr, errEnvoyGatewayUnverified) {
					return envoyGatewayErr
				}
			}
			if !sentToEnvoy && envoyGatewayErr == nil {
				return nil
			}
			select {
			case <-time.After(timing.envoyApplyTime):
			case <-ctx.Done():
				return ctx.Err()
			}
			var listenersErr error
			if admin := envoyAdmin.get(); admin != nil {
				listenersErr = checkListeners(ctx, admin)
			}
			return errors.Join(envoyGatewayErr, listenersErr)
		}
	}
}

// readEnvoyGatewayUpdatesWithRetries retries readEnvoyGatewayUpdates before giving up, since a reload has a single
// chance to read the counts from before the update.
func readEnvoyGatewayUpdatesWithRetries(ctx context.Context, metricsURL string, timing envoyWatchTiming) (envoyGatewayUpdates, error) {
	const attempts = 3
	for attempt := 1; ; attempt++ {
		updates, err := readEnvoyGatewayUpdates(ctx, metricsURL)
		if err == nil || attempt == attempts {
			return updates, err
		}
		select {
		case <-time.After(timing.pollInterval):
		case <-ctx.Done():
			return envoyGatewayUpdates{}, ctx.Err()
		}
	}
}

// errEnvoyGatewayUnverified is returned when the Envoy Gateway metrics could not be read after the update, so whether
// Envoy Gateway applied it is unknown.
var errEnvoyGatewayUnverified = errors.New("could not verify that Envoy Gateway applied the update")

// waitForEnvoyGateway waits until Envoy Gateway processed an update since before. It returns whether Envoy Gateway
// sent an xDS update to Envoy, and an error if Envoy Gateway failed to process the update or the metrics could not be
// read at all while waiting.
func waitForEnvoyGateway(ctx context.Context, metricsURL string, before envoyGatewayUpdates, timing envoyWatchTiming) (bool, error) {
	ticker := time.NewTicker(timing.pollInterval)
	defer ticker.Stop()
	timeout := time.After(timing.envoyGatewayTimeout)
	var lastErr error
	read := false
	for {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-timeout:
			if !read && lastErr != nil {
				return false, fmt.Errorf("%w: %w", errEnvoyGatewayUnverified, lastErr)
			}
			return false, nil
		case <-ticker.C:
		}
		now, err := readEnvoyGatewayUpdates(ctx, metricsURL)
		if err != nil {
			lastErr = err
			continue
		}
		read = true
		switch {
		case now.failed > before.failed:
			return false, errors.New("envoy gateway failed to process the update and did not send it to Envoy; its log on stderr says why")
		case now.xds > before.xds:
			return true, nil
		}
	}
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
			if err := r.reload(ctx); errors.Is(err, errEnvoyRejected) {
				_, _ = fmt.Fprintf(r.runCtx.stderr, "configuration reload incomplete: %v\n", err)
				continue
			} else if err != nil {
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
