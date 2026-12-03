// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package main

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"

	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	internaltesting "github.com/envoyproxy/ai-gateway/internal/testing"
)

// reloadTest is a reloader over a run directory laid out like `aigw run`'s, with the previous configuration's
// resources in place.
type reloadTest struct {
	r              *reloader
	config         atomic.Pointer[string]
	clients        []client.Client
	clientsMu      sync.Mutex
	runDir         string
	stderr         *bytes.Buffer
	previousEGFile []byte
	// initialClient stands for the client of the configuration running before the first reload.
	initialClient client.Client
}

func newReloadTest(t *testing.T) *reloadTest {
	t.Helper()
	internaltesting.ClearTestEnv(t)
	t.Setenv("OPENAI_BASE_URL", "http://localhost:11434/v1")
	t.Setenv("OPENAI_API_KEY", "unused")

	rt := &reloadTest{
		runDir: t.TempDir(), stderr: &bytes.Buffer{}, previousEGFile: []byte("previous resources\n"),
		initialClient: fake.NewClientBuilder().Build(),
	}
	egResourcesPath := filepath.Join(rt.runDir, "envoy-ai-gateway-resources", "config.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(egResourcesPath), 0o750))
	require.NoError(t, os.WriteFile(egResourcesPath, rt.previousEGFile, 0o600))

	config := readFileFromProjectRoot(t, "examples/aigw/ollama.yaml")
	rt.config.Store(&config)
	rt.r = &reloader{
		runCtx: &runCmdContext{
			stderrLogger: slog.New(slog.DiscardHandler),
			stderr:       rt.stderr,
			tmpdir:       rt.runDir,
		},
		readConfig: func() (string, error) {
			return *rt.config.Load(), nil
		},
		setClient: func(c client.Client) {
			rt.clientsMu.Lock()
			defer rt.clientsMu.Unlock()
			rt.clients = append(rt.clients, c)
		},
		egResourcesPath:      egResourcesPath,
		statusPath:           filepath.Join(rt.runDir, reloadStatusFileName),
		systemTrustStorePath: filepath.Join(rt.runDir, "missing-ca-certificates.crt"),
		currentClient:        rt.initialClient,
	}
	return rt
}

func (rt *reloadTest) egResources(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(rt.r.egResourcesPath)
	require.NoError(t, err)
	return string(raw)
}

// extProcConfig returns the external processor configuration bundle's parts, or "" if there is none.
func (rt *reloadTest) extProcConfig(t *testing.T) string {
	t.Helper()
	bundle, err := os.OpenRoot(filepath.Join(rt.runDir, "extproc-config-bundle"))
	if errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	require.NoError(t, err)
	defer bundle.Close()
	var all strings.Builder
	err = fs.WalkDir(bundle.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := bundle.ReadFile(path)
		all.Write(raw)
		return err
	})
	require.NoError(t, err)
	return all.String()
}

func (rt *reloadTest) status(t *testing.T) reloadStatus {
	t.Helper()
	raw, err := os.ReadFile(rt.r.statusPath)
	require.NoError(t, err)
	var status reloadStatus
	require.NoError(t, json.Unmarshal(raw, &status))
	return status
}

// requireUnchanged asserts that a failed reload left the running configuration in place.
func (rt *reloadTest) requireUnchanged(t *testing.T) {
	t.Helper()
	require.Equal(t, string(rt.previousEGFile), rt.egResources(t))
	require.Empty(t, rt.clients)
	require.Empty(t, rt.extProcConfig(t))
}

func TestReloader_reload(t *testing.T) {
	rt := newReloadTest(t)
	require.NoError(t, rt.r.reload(t.Context()))

	resources := rt.egResources(t)
	require.Contains(t, resources, "kind: HTTPRoute")
	require.Contains(t, resources, "120s")
	require.Contains(t, rt.extProcConfig(t), "llm_reasoning_token")
	require.Len(t, rt.clients, 1)
	var route aigv1b1.AIGatewayRoute
	require.NoError(t, rt.clients[0].Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "aigw-run"}, &route))
	status := rt.status(t)
	require.True(t, status.Success)
	require.Empty(t, status.Error)
	require.WithinDuration(t, time.Now(), status.Time, time.Minute)

	t.Run("a changed configuration replaces the previous one", func(t *testing.T) {
		changed := strings.Replace(*rt.config.Load(), "request: 120s", "request: 121s", 1)
		changed = strings.Replace(changed, "metadataKey: llm_reasoning_token", "metadataKey: llm_reload_marker", 1)
		rt.config.Store(&changed)

		require.NoError(t, rt.r.reload(t.Context()))

		require.Contains(t, rt.egResources(t), "121s")
		require.NotContains(t, rt.egResources(t), "120s")
		require.Contains(t, rt.extProcConfig(t), "llm_reload_marker")
		require.NotContains(t, rt.extProcConfig(t), "llm_reasoning_token")
		require.Len(t, rt.clients, 2)
		require.True(t, rt.status(t).Success)
	})

	t.Run("no temporary file is left in the watched directory", func(t *testing.T) {
		entries, err := os.ReadDir(filepath.Dir(rt.r.egResourcesPath))
		require.NoError(t, err)
		require.Len(t, entries, 1)
		require.Equal(t, "config.yaml", entries[0].Name())
	})
}

func TestReloader_reload_keepsRunningConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name       string
		readConfig func() (string, error)
		config     string
		wantErr    string
	}{
		{
			name:       "the configuration cannot be read",
			readConfig: func() (string, error) { return "", errors.New("no such file") },
			wantErr:    "failed to read the configuration: no such file",
		},
		{
			name:    "the translation fails",
			config:  gatewayNoListenersConfig,
			wantErr: "failed to translate the configuration: gateway aigw-run has no listeners configured",
		},
		{
			name:    "the YAML is invalid",
			config:  "kind: [",
			wantErr: "failed to translate the configuration: error collecting: error decoding YAML",
		},
		{
			name: "a backend needs the missing system trust store",
			config: readFileFromProjectRoot(t, "examples/aigw/ollama.yaml") + `
---
apiVersion: gateway.envoyproxy.io/v1alpha1
kind: Backend
metadata:
  name: telemetry
  namespace: default
spec:
  endpoints:
    - fqdn:
        hostname: otel.example.com
        port: 443
  tls:
    wellKnownCACertificates: System
`,
			wantErr: "Backend default/telemetry use the system trust store (wellKnownCACertificates: System)",
		},
		{
			// The translation panics when a resource does not match its schema.
			name: "the translation panics",
			config: `apiVersion: aigateway.envoyproxy.io/v1beta1
kind: AIGatewayRoute
metadata:
  name: broken
  namespace: default
spec: "not an object"
`,
			wantErr: "failed to translate the configuration: ",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := newReloadTest(t)
			if tc.readConfig != nil {
				rt.r.readConfig = tc.readConfig
			} else {
				rt.config.Store(&tc.config)
			}

			err := rt.r.reload(t.Context())

			require.ErrorContains(t, err, tc.wantErr)
			rt.requireUnchanged(t)
			status := rt.status(t)
			require.False(t, status.Success)
			require.Equal(t, err.Error(), status.Error)
		})
	}
}

func TestReloader_reload_cancelledWhileSettling(t *testing.T) {
	rt := newReloadTest(t)
	rt.r.settleTime = time.Hour
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(100*time.Millisecond, cancel)

	require.ErrorIs(t, rt.r.reload(ctx), context.Canceled)

	require.Equal(t, string(rt.previousEGFile), rt.egResources(t))
	require.Empty(t, rt.clients)
	require.False(t, rt.status(t).Success)
}

func TestReloader_reload_waitsForTheExtProcBeforeSwitchingEnvoy(t *testing.T) {
	rt := newReloadTest(t)
	rt.r.settleTime = 300 * time.Millisecond
	start := time.Now()
	var swappedAfter time.Duration
	var egResourcesAtSwap, extProcConfigAtSwap string
	rt.r.setClient = func(client.Client) {
		swappedAfter = time.Since(start)
		egResourcesAtSwap = rt.egResources(t)
		extProcConfigAtSwap = rt.extProcConfig(t)
	}

	require.NoError(t, rt.r.reload(t.Context()))

	require.Equal(t, string(rt.previousEGFile), egResourcesAtSwap, "Envoy Gateway resources replaced before the client")
	require.Contains(t, extProcConfigAtSwap, "llm_reasoning_token", "client swapped before the extproc config was written")

	require.GreaterOrEqual(t, swappedAfter, rt.r.settleTime)
	require.Contains(t, rt.egResources(t), "kind: HTTPRoute")
}

func TestReloader_reload_serialized(t *testing.T) {
	rt := newReloadTest(t)
	var inFlight, maxInFlight atomic.Int32
	config := *rt.config.Load()
	rt.r.readConfig = func() (string, error) {
		n := inFlight.Add(1)
		for {
			m := maxInFlight.Load()
			if n <= m || maxInFlight.CompareAndSwap(m, n) {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
		inFlight.Add(-1)
		return config, nil
	}

	var wg sync.WaitGroup
	errs := make(chan error, 3)
	for range 3 {
		wg.Go(func() {
			errs <- rt.r.reload(t.Context())
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	require.Equal(t, int32(1), maxInFlight.Load())
	require.Len(t, rt.clients, 3)
}

func TestReloader_reloadOnSignal(t *testing.T) {
	rt := newReloadTest(t)
	signals := make(chan os.Signal, 1)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		rt.r.reloadOnSignal(ctx, signals)
		close(done)
	}()

	signals <- syscall.SIGHUP
	require.Eventually(t, func() bool {
		rt.clientsMu.Lock()
		defer rt.clientsMu.Unlock()
		return len(rt.clients) == 1
	}, 10*time.Second, 10*time.Millisecond)

	broken := "kind: ["
	rt.config.Store(&broken)
	signals <- syscall.SIGHUP
	require.Eventually(t, func() bool {
		_, err := os.Stat(rt.r.statusPath)
		return err == nil && !rt.status(t).Success
	}, 10*time.Second, 10*time.Millisecond)

	cancel()
	<-done
	require.Contains(t, rt.stderr.String(), "configuration reloaded\n")
	require.Contains(t, rt.stderr.String(), "configuration reload failed, keeping the running configuration: ")
}

func Test_writeFileAtomically(t *testing.T) {
	dir := t.TempDir()
	watched := filepath.Join(dir, "watched")
	require.NoError(t, os.Mkdir(watched, 0o750))
	path := filepath.Join(watched, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("old"), 0o600))

	require.NoError(t, writeFileAtomically(path, []byte("new"), dir))

	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "new", string(raw))
	for _, d := range []string{dir, watched} {
		entries, err := os.ReadDir(d)
		require.NoError(t, err)
		for _, e := range entries {
			require.False(t, strings.HasPrefix(e.Name(), ".aigw-"), "temporary file %s left in %s", e.Name(), d)
		}
	}

	t.Run("missing temporary directory", func(t *testing.T) {
		require.Error(t, writeFileAtomically(path, []byte("newer"), filepath.Join(dir, "missing")))
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, "new", string(raw))
	})
}

// A reload that fails after the external processor configuration was written, or after the extension server was
// pointed at the new resources, puts both back, so they keep matching Envoy's configuration.
func TestReloader_reload_restoresRunningConfigurationOnLateFailure(t *testing.T) {
	changeConfig := func(rt *reloadTest) {
		changed := strings.Replace(*rt.config.Load(), "metadataKey: llm_reasoning_token", "metadataKey: llm_reload_marker", 1)
		rt.config.Store(&changed)
	}
	for _, tc := range []struct {
		name    string
		breakIt func(t *testing.T, rt *reloadTest) context.Context
		wantErr string
		// statusUnwritable is set when the run directory, which holds the status file, is read-only.
		statusUnwritable bool
	}{
		{
			name: "the resources file cannot be replaced",
			breakIt: func(t *testing.T, rt *reloadTest) context.Context {
				require.NoError(t, os.Remove(rt.r.egResourcesPath))
				require.NoError(t, os.MkdirAll(filepath.Join(rt.r.egResourcesPath, "blocker"), 0o750))
				return t.Context()
			},
			wantErr: "failed to write the Envoy Gateway resources: ",
		},
		{
			name: "the resources cannot be staged",
			breakIt: func(t *testing.T, rt *reloadTest) context.Context {
				require.NoError(t, os.Chmod(rt.runDir, 0o500))
				t.Cleanup(func() { _ = os.Chmod(rt.runDir, 0o750) })
				return t.Context()
			},
			wantErr:          "failed to write the Envoy Gateway resources: ",
			statusUnwritable: true,
		},
		{
			name: "the reload is cancelled while settling",
			breakIt: func(t *testing.T, rt *reloadTest) context.Context {
				rt.r.settleTime = time.Hour
				ctx, cancel := context.WithCancel(t.Context())
				time.AfterFunc(100*time.Millisecond, cancel)
				return ctx
			},
			wantErr: context.Canceled.Error(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := newReloadTest(t)
			require.NoError(t, rt.r.reload(t.Context()))
			running := rt.clients[0]
			require.Contains(t, rt.extProcConfig(t), "llm_reasoning_token")

			changeConfig(rt)
			ctx := tc.breakIt(t, rt)
			err := rt.r.reload(ctx)

			require.ErrorContains(t, err, tc.wantErr)
			require.Contains(t, rt.extProcConfig(t), "llm_reasoning_token", "the external processor configuration was not restored")
			require.NotContains(t, rt.extProcConfig(t), "llm_reload_marker")
			require.Equal(t, running, rt.clients[len(rt.clients)-1], "the extension server is not pointed at the running resources")
			require.Equal(t, running, rt.r.currentClient)
			if !tc.statusUnwritable {
				require.False(t, rt.status(t).Success)
			}
		})
	}
}

// Envoy can reject the xDS of a configuration that translated fine, e.g. a listener with an invalid
// JWKS URI, and keep serving its previous version. A reload then reports the rejection.
func TestReloader_reload_reportsListenersEnvoyRejects(t *testing.T) {
	t.Run("rejected", func(t *testing.T) {
		rt := newReloadTest(t)
		var resourcesWhenWatched, resourcesWhenChecked string
		rt.r.watchEnvoy = func(context.Context) func(context.Context) error {
			resourcesWhenWatched = rt.egResources(t)
			return func(context.Context) error {
				resourcesWhenChecked = rt.egResources(t)
				return errors.New("envoy rejected listeners: default/aigw-run/http: invalid jwks uri")
			}
		}

		err := rt.r.reload(t.Context())

		require.EqualError(t, err, "the configuration was applied to the AI Gateway, but Envoy did not take all of it "+
			"and keeps serving the previous version of the rest: envoy rejected listeners: default/aigw-run/http: invalid jwks uri")
		require.Equal(t, string(rt.previousEGFile), resourcesWhenWatched, "Envoy was watched after the resources were replaced")
		require.Contains(t, resourcesWhenChecked, "kind: HTTPRoute", "Envoy was checked before the resources were replaced")
		// The resources stay replaced: Envoy Gateway keeps them and Envoy accepts the parts it can.
		require.Contains(t, rt.egResources(t), "kind: HTTPRoute")
		require.Len(t, rt.clients, 1)
		require.Equal(t, rt.clients[0], rt.r.currentClient)
		status := rt.status(t)
		require.False(t, status.Success)
		require.Equal(t, err.Error(), status.Error)
	})

	t.Run("accepted", func(t *testing.T) {
		rt := newReloadTest(t)
		checked := false
		rt.r.watchEnvoy = func(context.Context) func(context.Context) error {
			return func(context.Context) error {
				checked = true
				return nil
			}
		}
		require.NoError(t, rt.r.reload(t.Context()))
		require.True(t, checked)
		require.True(t, rt.status(t).Success)
	})

	t.Run("a check cut short by a shutdown is not reported", func(t *testing.T) {
		rt := newReloadTest(t)
		ctx, cancel := context.WithCancel(t.Context())
		rt.r.watchEnvoy = func(context.Context) func(context.Context) error {
			return func(ctx context.Context) error {
				cancel()
				<-ctx.Done()
				return ctx.Err()
			}
		}

		require.NoError(t, rt.r.reload(ctx))
		require.Contains(t, rt.egResources(t), "kind: HTTPRoute")
		require.True(t, rt.status(t).Success)
	})
}

func TestReloader_reloadOnSignal_reportsEnvoyRejection(t *testing.T) {
	rt := newReloadTest(t)
	rt.r.watchEnvoy = func(context.Context) func(context.Context) error {
		return func(context.Context) error { return errors.New("envoy rejected listeners: l: bad") }
	}
	signals := make(chan os.Signal, 1)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		rt.r.reloadOnSignal(ctx, signals)
		close(done)
	}()

	signals <- syscall.SIGHUP
	require.Eventually(t, func() bool {
		_, err := os.Stat(rt.r.statusPath)
		return err == nil
	}, 10*time.Second, 10*time.Millisecond)
	cancel()
	<-done

	require.Contains(t, rt.stderr.String(), "configuration reload incomplete: the configuration was applied to the AI Gateway, but Envoy did not take all of it")
	require.NotContains(t, rt.stderr.String(), "keeping the running configuration")
}

// A configuration that translates but that the external processor would not load leaves the running one in place:
// the external processor only logs such a configuration and keeps its previous one.
func TestReloader_reload_rejectsConfigTheExtProcWouldNotLoad(t *testing.T) {
	rt := newReloadTest(t)
	var validated *filterapi.Config
	rt.r.validateExtProcConfig = func(_ context.Context, cfg *filterapi.Config) error {
		validated = cfg
		return errors.New("failed to compile include regex")
	}

	err := rt.r.reload(t.Context())

	require.EqualError(t, err, "the external processor would not load the configuration: failed to compile include regex")
	require.NotNil(t, validated)
	require.NotEmpty(t, validated.Backends)
	rt.requireUnchanged(t)
	require.False(t, rt.status(t).Success)
}

func Test_validateExtProcConfig(t *testing.T) {
	newConfig := func() *filterapi.Config {
		return &filterapi.Config{Backends: []filterapi.Backend{{
			Name:   "default/openai/route/aigw-run/rule/0/ref/0",
			Schema: filterapi.VersionedAPISchema{Name: filterapi.APISchemaOpenAI, Prefix: "v1"},
			Auth:   &filterapi.BackendAuth{APIKey: &filterapi.APIKeyAuth{Key: "unused"}},
		}}}
	}
	require.NoError(t, validateExtProcConfig(t.Context(), newConfig()))

	t.Run("rejected by the MCP proxy", func(t *testing.T) {
		cfg := newConfig()
		cfg.MCPConfig = &filterapi.MCPConfig{
			BackendListenerAddr: "http://127.0.0.1:10088",
			Routes: []filterapi.MCPRoute{{Name: "route1", Backends: []filterapi.MCPBackend{{
				Name: "backend1", ToolSelector: &filterapi.MCPToolSelector{IncludeRegex: []string{"[invalid"}},
			}}}},
		}
		require.ErrorContains(t, validateExtProcConfig(t.Context(), cfg), "failed to compile include regex")
	})

	t.Run("rejected by the external processor", func(t *testing.T) {
		cfg := newConfig()
		cfg.LLMRequestCosts = []filterapi.LLMRequestCost{{
			MetadataKey: "cost", RouteName: "default/aigw-run", Type: filterapi.LLMRequestCostTypeCEL, CEL: "input_tokens +",
		}}
		require.ErrorContains(t, validateExtProcConfig(t.Context(), cfg), "cannot create runtime filter config")
	})
}

// The external processor reloads its configuration only on its next watch tick, so a reload that puts the running
// configuration back waits for that before Envoy and the extension server go on with the running configuration.
func TestReloader_reload_waitsForTheExtProcAfterRestoring(t *testing.T) {
	rt := newReloadTest(t)
	require.NoError(t, rt.r.reload(t.Context()))
	changed := strings.Replace(*rt.config.Load(), "metadataKey: llm_reasoning_token", "metadataKey: llm_reload_marker", 1)
	rt.config.Store(&changed)
	rt.r.settleTime = 200 * time.Millisecond
	require.NoError(t, os.Remove(rt.r.egResourcesPath))
	require.NoError(t, os.MkdirAll(filepath.Join(rt.r.egResourcesPath, "blocker"), 0o750))

	var restoredAt time.Time
	rt.r.setClient = func(client.Client) { restoredAt = time.Now() }
	err := rt.r.reload(t.Context())
	returnedAt := time.Now()

	require.ErrorContains(t, err, "failed to write the Envoy Gateway resources: ")
	require.NotContains(t, rt.extProcConfig(t), "llm_reload_marker")
	require.GreaterOrEqual(t, returnedAt.Sub(restoredAt), rt.r.settleTime, "returned before the external processor could reload")
}

// renameAIServiceBackend renames the example's AIServiceBackend, which renames the external processor's backend.
func renameAIServiceBackend(t *testing.T, config string) string {
	t.Helper()
	for _, r := range []struct{ old, new string }{
		{"        - name: openai\n          namespace: default", "        - name: openai-renamed\n          namespace: default"},
		{"kind: AIServiceBackend\nmetadata:\n  name: openai\n", "kind: AIServiceBackend\nmetadata:\n  name: openai-renamed\n"},
		{"      kind: AIServiceBackend\n      name: openai\n", "      kind: AIServiceBackend\n      name: openai-renamed\n"},
	} {
		require.Equal(t, 1, strings.Count(config, r.old), "example changed: %q", r.old)
		config = strings.Replace(config, r.old, r.new, 1)
	}
	return config
}

// Envoy keeps routing with its previous configuration until it receives the new one, so the external processor
// keeps the backends a reload removes or renames until Envoy switched, and drops them only then.
func TestReloader_reload_keepsRetiredBackendsUntilEnvoySwitched(t *testing.T) {
	const (
		oldBackend = "default/openai/route/aigw-run/rule/0/ref/0"
		newBackend = "default/openai-renamed/route/aigw-run/rule/0/ref/0"
	)
	// reloadedRenamed returns a reloadTest that applied the example once and is about to apply it with the
	// AIServiceBackend renamed.
	reloadedRenamed := func(t *testing.T) *reloadTest {
		rt := newReloadTest(t)
		require.NoError(t, rt.r.reload(t.Context()))
		require.Contains(t, rt.extProcConfig(t), oldBackend)
		renamed := renameAIServiceBackend(t, *rt.config.Load())
		rt.config.Store(&renamed)
		return rt
	}

	t.Run("Envoy switched", func(t *testing.T) {
		rt := reloadedRenamed(t)
		var whenSwitching, whenChecking string
		rt.r.setClient = func(client.Client) { whenSwitching = rt.extProcConfig(t) }
		rt.r.watchEnvoy = func(context.Context) func(context.Context) error {
			return func(context.Context) error {
				whenChecking = rt.extProcConfig(t)
				return nil
			}
		}

		require.NoError(t, rt.r.reload(t.Context()))

		for name, cfg := range map[string]string{"when switching": whenSwitching, "when checking Envoy": whenChecking} {
			require.Contains(t, cfg, oldBackend, name)
			require.Contains(t, cfg, newBackend, name)
		}
		require.Contains(t, rt.extProcConfig(t), newBackend)
		require.NotContains(t, rt.extProcConfig(t), oldBackend, "the retired backend was not dropped")
	})

	t.Run("Envoy did not take the configuration", func(t *testing.T) {
		rt := reloadedRenamed(t)
		rt.r.watchEnvoy = func(context.Context) func(context.Context) error {
			return func(context.Context) error { return errors.New("envoy gateway failed to process the update") }
		}

		require.ErrorIs(t, rt.r.reload(t.Context()), errEnvoyRejected)

		// Envoy may still route to the retired backend, so the external processor keeps it.
		require.Contains(t, rt.extProcConfig(t), oldBackend)
		require.Contains(t, rt.extProcConfig(t), newBackend)
	})

	t.Run("without an Envoy check", func(t *testing.T) {
		rt := reloadedRenamed(t)
		var whenSwitching string
		rt.r.setClient = func(client.Client) { whenSwitching = rt.extProcConfig(t) }

		require.NoError(t, rt.r.reload(t.Context()))

		require.Contains(t, whenSwitching, oldBackend)
		require.NotContains(t, rt.extProcConfig(t), oldBackend)
		require.Contains(t, rt.extProcConfig(t), newBackend)
	})
}

func Test_withRetiredBackends(t *testing.T) {
	backend := func(name string) filterapi.Backend { return filterapi.Backend{Name: name} }
	runningOf := func(t *testing.T, names ...string) []byte {
		cfg := &filterapi.Config{}
		for _, n := range names {
			cfg.Backends = append(cfg.Backends, backend(n))
		}
		raw, err := yaml.Marshal(cfg)
		require.NoError(t, err)
		return raw
	}
	names := func(cfg *filterapi.Config) []string {
		var out []string
		for _, b := range cfg.Backends {
			out = append(out, b.Name)
		}
		return out
	}

	t.Run("nothing retired", func(t *testing.T) {
		config := &filterapi.Config{Backends: []filterapi.Backend{backend("a"), backend("b")}}
		got, err := withRetiredBackends(config, runningOf(t, "a"))
		require.NoError(t, err)
		require.Same(t, config, got)
	})

	t.Run("retired backends are added after the new ones", func(t *testing.T) {
		config := &filterapi.Config{Backends: []filterapi.Backend{backend("b"), backend("c")}}
		got, err := withRetiredBackends(config, runningOf(t, "a", "b", "d"))
		require.NoError(t, err)
		require.Equal(t, []string{"b", "c", "a", "d"}, names(got))
		require.Equal(t, []string{"b", "c"}, names(config), "the new configuration must not change")
	})

	t.Run("unreadable running configuration", func(t *testing.T) {
		_, err := withRetiredBackends(&filterapi.Config{}, []byte("backends: ["))
		require.Error(t, err)
	})
}
