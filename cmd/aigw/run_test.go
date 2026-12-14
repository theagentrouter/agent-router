// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package main

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	egv1a1 "github.com/envoyproxy/gateway/api/v1alpha1"
	"github.com/stretchr/testify/require"
	"github.com/tetratelabs/func-e/api"
	"github.com/tetratelabs/func-e/experimental/admin"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"
	"sigs.k8s.io/yaml"

	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	internaltesting "github.com/envoyproxy/ai-gateway/internal/testing"
	"github.com/envoyproxy/ai-gateway/internal/version"
)

// TestRun verifies that the main run function starts up correctly without making any actual requests.
//
// The real e2e tests are in tests/e2e-aigw.
func TestRun(t *testing.T) {
	internaltesting.ClearTestEnv(t)
	// Note: we do not make any real requests here!
	t.Setenv("OPENAI_BASE_URL", "https://api.openai.com/v1")
	t.Setenv("OPENAI_API_KEY", "unused")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	opts := testRunOpts(t, func(context.Context, []string, io.Writer) error { return nil })
	require.NoError(t, run(ctx, &cmdRun{Debug: true}, opts, os.Stdout, os.Stderr))
}

func TestRunExtprocStartFailure(t *testing.T) {
	internaltesting.ClearTestEnv(t)
	t.Setenv("OPENAI_BASE_URL", "http://localhost:11434/v1")
	t.Setenv("OPENAI_API_KEY", "unused")

	ctx := t.Context()
	errChan := make(chan error)
	mockErr := errors.New("mock extproc error")
	go func() {
		opts := testRunOpts(t, func(context.Context, []string, io.Writer) error { return mockErr })
		errChan <- run(ctx, &cmdRun{}, opts, os.Stdout, io.Discard)
	}()

	// run returns only after Envoy Gateway shuts down, which waits for its initial load of the
	// resources even when the context is already canceled. That is slow under -race, and this
	// timeout only needs to catch run hanging after the extproc fails.
	select {
	case <-time.After(60 * time.Second):
		t.Fatal("expected extproc start to fail promptly")
	case err := <-errChan:
		require.ErrorIs(t, err, errExtProcRun)
		require.ErrorIs(t, err, mockErr)
	}
}

func TestRunCmdContext_writeEnvoyResourcesAndRunExtProc(t *testing.T) {
	internaltesting.ClearTestEnv(t)
	t.Setenv("OPENAI_BASE_URL", "http://localhost:11434/v1")
	t.Setenv("OPENAI_API_KEY", "unused")

	runCtx := &runCmdContext{
		envoyGatewayResourcesOut: &bytes.Buffer{},
		stderrLogger:             slog.New(slog.DiscardHandler),
		stderr:                   io.Discard,
		tmpdir:                   t.TempDir(),
		extProcLauncher: func(ctx context.Context, _ []string, _ io.Writer) error {
			<-ctx.Done()
			return nil
		},
	}
	config := readFileFromProjectRoot(t, "examples/aigw/ollama.yaml")
	ctx, cancel := context.WithCancel(t.Context())
	_, done, _, err := runCtx.writeEnvoyResourcesAndRunExtProc(ctx, config)
	require.NoError(t, err)
	cancel()
	// Wait for the external processor to stop.
	require.NoError(t, <-done)
}

//go:embed testdata/gateway_no_listeners.yaml
var gatewayNoListenersConfig string

func TestRunCmdContext_writeEnvoyResourcesAndRunExtProc_noListeners(t *testing.T) {
	runCtx := &runCmdContext{
		envoyGatewayResourcesOut: &bytes.Buffer{},
		stderrLogger:             slog.New(slog.DiscardHandler),
		stderr:                   io.Discard,
		tmpdir:                   t.TempDir(),
		udsPath:                  filepath.Join("/tmp", "run-test.sock"),
	}

	_, _, _, err := runCtx.writeEnvoyResourcesAndRunExtProc(t.Context(), gatewayNoListenersConfig)
	require.EqualError(t, err, "gateway aigw-run has no listeners configured")
}

//go:embed testdata/cross_namespace_secret.yaml
var crossNamespaceSecretConfig string

//go:embed testdata/cross_namespace_secret_grant.yaml
var crossNamespaceSecretGrant string

func TestRunCmdContext_writeEnvoyResourcesAndRunExtProc_crossNamespaceSecret(t *testing.T) {
	t.Run("allowed by ReferenceGrant", func(t *testing.T) {
		envoyGatewayResources := &bytes.Buffer{}
		var capturedArgs []string
		runCtx := &runCmdContext{
			envoyGatewayResourcesOut: envoyGatewayResources,
			stderrLogger:             slog.New(slog.DiscardHandler),
			stderr:                   io.Discard,
			tmpdir:                   t.TempDir(),
			extProcLauncher: func(ctx context.Context, args []string, _ io.Writer) error {
				capturedArgs = args
				<-ctx.Done()
				return nil
			},
		}
		ctx, cancel := context.WithCancel(t.Context())
		_, done, _, err := runCtx.writeEnvoyResourcesAndRunExtProc(ctx, crossNamespaceSecretConfig+"\n---\n"+crossNamespaceSecretGrant)
		require.NoError(t, err)
		cancel()
		require.NoError(t, <-done)

		cfg := requireExtProcConfigBundle(t, findFlagValue(capturedArgs, "--configBundlePath"))
		require.Len(t, cfg.Backends, 1)
		require.NotNil(t, cfg.Backends[0].Auth)
		require.NotNil(t, cfg.Backends[0].Auth.APIKey)
		require.Equal(t, "shared-api-key", cfg.Backends[0].Auth.APIKey.Key)
		require.Contains(t, envoyGatewayResources.String(), "kind: ReferenceGrant",
			"Envoy Gateway needs the ReferenceGrant too")
	})

	t.Run("without ReferenceGrant", func(t *testing.T) {
		runCtx := &runCmdContext{
			envoyGatewayResourcesOut: &bytes.Buffer{},
			stderrLogger:             slog.New(slog.DiscardHandler),
			stderr:                   io.Discard,
			tmpdir:                   t.TempDir(),
		}
		// Reconcile errors panic in aigw, so the missing grant stops it instead of the backend being
		// silently left out.
		var recovered any
		func() {
			defer func() { recovered = recover() }()
			_, _, _, _ = runCtx.writeEnvoyResourcesAndRunExtProc(t.Context(), crossNamespaceSecretConfig)
		}()
		err, ok := recovered.(error)
		require.True(t, ok, "expected a panic with an error, got %v", recovered)
		require.ErrorContains(t, err, "is not permitted")
	})
}

func Test_mustStartExtProc(t *testing.T) {
	mockErr := errors.New("mock extproc error")
	var capturedArgs []string
	runCtx := &runCmdContext{
		stderrLogger: slog.New(slog.DiscardHandler),
		stderr:       io.Discard,
		tmpdir:       t.TempDir(),
		adminPort:    1064,
		extProcLauncher: func(_ context.Context, args []string, _ io.Writer) error {
			capturedArgs = args
			return mockErr
		},
	}
	done := runCtx.mustStartExtProc(t.Context(), &filterapi.Config{Version: version.Parse()})
	require.ErrorIs(t, <-done, mockErr)

	cfg := requireExtProcConfigBundle(t, findFlagValue(capturedArgs, "--configBundlePath"))
	require.Equal(t, version.Parse(), cfg.Version)
}

func Test_mustStartExtProc_defaultHeaderAttributes(t *testing.T) {
	var capturedArgs []string
	runCtx := &runCmdContext{
		stderrLogger: slog.New(slog.DiscardHandler),
		stderr:       io.Discard,
		tmpdir:       t.TempDir(),
		adminPort:    1064,
		extProcLauncher: func(_ context.Context, args []string, _ io.Writer) error {
			capturedArgs = args
			return errors.New("mock error")
		},
	}

	<-runCtx.mustStartExtProc(t.Context(), &filterapi.Config{Version: version.Parse()})

	require.NotContains(t, capturedArgs, "-requestHeaderAttributes")
	require.NotContains(t, capturedArgs, "-metricsRequestHeaderAttributes")
	require.NotContains(t, capturedArgs, "-spanRequestHeaderAttributes")
	require.NotContains(t, capturedArgs, "-logRequestHeaderAttributes")
}

func Test_mustStartExtProc_withHeaderAttributes(t *testing.T) {
	internaltesting.ClearTestEnv(t)
	t.Setenv("OTEL_AIGW_REQUEST_HEADER_ATTRIBUTES", "x-tenant-id:tenant.id")
	t.Setenv("OTEL_AIGW_SPAN_REQUEST_HEADER_ATTRIBUTES", "x-forwarded-proto:url.scheme")
	t.Setenv("OTEL_AIGW_METRICS_REQUEST_HEADER_ATTRIBUTES", "x-tenant-id:tenant.id")
	t.Setenv("OTEL_AIGW_LOG_REQUEST_HEADER_ATTRIBUTES", "x-forwarded-proto:url.scheme")

	var capturedArgs []string
	runCtx := &runCmdContext{
		stderrLogger: slog.New(slog.DiscardHandler),
		stderr:       io.Discard,
		tmpdir:       t.TempDir(),
		adminPort:    1064,
		extProcLauncher: func(_ context.Context, args []string, _ io.Writer) error {
			capturedArgs = args
			return errors.New("mock error") // Return error to stop execution
		},
	}

	done := runCtx.mustStartExtProc(t.Context(), &filterapi.Config{Version: version.Parse()})
	<-done // Wait for completion

	require.Contains(t, capturedArgs, "-requestHeaderAttributes")
	baseValue := findFlagValue(capturedArgs, "-requestHeaderAttributes")
	require.Equal(t, "x-tenant-id:tenant.id", baseValue)
	require.Contains(t, capturedArgs, "-spanRequestHeaderAttributes")
	spanValue := findFlagValue(capturedArgs, "-spanRequestHeaderAttributes")
	require.Equal(t, "x-forwarded-proto:url.scheme", spanValue)
	require.Contains(t, capturedArgs, "-metricsRequestHeaderAttributes")
	metricsValue := findFlagValue(capturedArgs, "-metricsRequestHeaderAttributes")
	require.Equal(t, "x-tenant-id:tenant.id", metricsValue)
	require.Contains(t, capturedArgs, "-logRequestHeaderAttributes")
	logValue := findFlagValue(capturedArgs, "-logRequestHeaderAttributes")
	require.Equal(t, "x-forwarded-proto:url.scheme", logValue)
}

func Test_mustStartExtProc_emptyHeaderAttributesClearsDefaults(t *testing.T) {
	internaltesting.ClearTestEnv(t)
	t.Setenv("OTEL_AIGW_REQUEST_HEADER_ATTRIBUTES", "x-tenant-id:tenant.id")
	t.Setenv("OTEL_AIGW_SPAN_REQUEST_HEADER_ATTRIBUTES", "")
	t.Setenv("OTEL_AIGW_METRICS_REQUEST_HEADER_ATTRIBUTES", "x-tenant-id:tenant.id")
	t.Setenv("OTEL_AIGW_LOG_REQUEST_HEADER_ATTRIBUTES", "")

	var capturedArgs []string
	runCtx := &runCmdContext{
		stderrLogger: slog.New(slog.DiscardHandler),
		stderr:       io.Discard,
		tmpdir:       t.TempDir(),
		adminPort:    1064,
		extProcLauncher: func(_ context.Context, args []string, _ io.Writer) error {
			capturedArgs = args
			return errors.New("mock error")
		},
	}

	<-runCtx.mustStartExtProc(t.Context(), &filterapi.Config{Version: version.Parse()})

	require.Contains(t, capturedArgs, "-requestHeaderAttributes")
	baseValue := findFlagValue(capturedArgs, "-requestHeaderAttributes")
	require.Equal(t, "x-tenant-id:tenant.id", baseValue)
	require.Contains(t, capturedArgs, "-spanRequestHeaderAttributes")
	spanValue := findFlagValue(capturedArgs, "-spanRequestHeaderAttributes")
	require.Empty(t, spanValue)
	require.Contains(t, capturedArgs, "-metricsRequestHeaderAttributes")
	metricsValue := findFlagValue(capturedArgs, "-metricsRequestHeaderAttributes")
	require.Equal(t, "x-tenant-id:tenant.id", metricsValue)
	require.Contains(t, capturedArgs, "-logRequestHeaderAttributes")
	logValue := findFlagValue(capturedArgs, "-logRequestHeaderAttributes")
	require.Empty(t, logValue)
}

func TestTryFindEnvoyListenerPort(t *testing.T) {
	gwWithListener := func(port gwapiv1.PortNumber) *gwapiv1.Gateway {
		return &gwapiv1.Gateway{
			Spec: gwapiv1.GatewaySpec{
				Listeners: []gwapiv1.Listener{
					{Port: port},
				},
			},
		}
	}

	tests := []struct {
		name     string
		gw       *gwapiv1.Gateway
		expected int
	}{
		{
			name:     "gateway with no listeners",
			gw:       &gwapiv1.Gateway{},
			expected: 0,
		},
		{
			name:     "gateway with listener on port 1975",
			gw:       gwWithListener(1975),
			expected: 1975,
		},
	}

	runCtx := &runCmdContext{
		stderrLogger: slog.New(slog.DiscardHandler),
		tmpdir:       t.TempDir(),
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			port := runCtx.tryFindEnvoyListenerPort(tt.gw)
			require.Equal(t, tt.expected, port)
		})
	}
}

func Test_newEnvoyMiddleware(t *testing.T) {
	tests := []struct {
		name         string
		inputOptions []api.RunOption
	}{
		{
			name: "no input options",
		},
		{
			name:         "options appended",
			inputOptions: []api.RunOption{api.EnvoyVersion("1.2.3")},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			start := time.Now()
			listenerPort := 1975

			dirs := newTempDirectories(t)
			middleware := newEnvoyRunMiddleware(dirs, "test-run", start, "localhost", listenerPort, &stdout, &stderr, func(admin.AdminClient) {})
			require.NotNil(t, middleware)

			err := middleware(func(ctx context.Context, args []string, options ...api.RunOption) error {
				require.Equal(t, t.Context(), ctx)
				require.Equal(t, []string{"test"}, args)

				// 8 = EnvoyOut, EnvoyErr, ConfigHome, DataHome, StateHome, RuntimeDir, RunID, StartupHook
				require.Len(t, options, 8+len(tt.inputOptions))
				return nil
			})(t.Context(), []string{"test"}, tt.inputOptions...)
			require.NoError(t, err)
		})
	}
}

func Test_newRunnerErrorHandler(t *testing.T) {
	tests := []struct {
		name           string
		runner         string
		expectCancel   bool
		expectInStderr bool
	}{
		{
			name:           "provider runner triggers graceful shutdown",
			runner:         "provider",
			expectCancel:   true,
			expectInStderr: true,
		},
		{
			name:           "infrastructure runner triggers graceful shutdown",
			runner:         "infrastructure",
			expectCancel:   true,
			expectInStderr: true,
		},
		{
			name:         "gateway-api runner does not trigger shutdown",
			runner:       "gateway-api",
			expectCancel: false,
		},
		{
			name:         "xds-translator runner does not trigger shutdown",
			runner:       "xds-translator",
			expectCancel: false,
		},
		{
			name:         "unknown runner does not trigger shutdown",
			runner:       "unknown",
			expectCancel: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			var stderr bytes.Buffer
			handler := newRunnerErrorHandler(&stderr, cancel)

			mockErr := errors.New("something went wrong")
			handler(tt.runner, mockErr)

			if tt.expectCancel {
				require.Error(t, ctx.Err(), "context should be cancelled")
			} else {
				require.NoError(t, ctx.Err(), "context should not be cancelled")
			}
			if tt.expectInStderr {
				require.Contains(t, stderr.String(), tt.runner)
				require.Contains(t, stderr.String(), "something went wrong")
			} else {
				require.Empty(t, stderr.String())
			}
		})
	}
}

// requireExtProcConfigBundle reads back the filter config that mustStartExtProc wrote to bundlePath.
func requireExtProcConfigBundle(t *testing.T, bundlePath string) *filterapi.Config {
	t.Helper()
	require.NotEmpty(t, bundlePath)
	indexRaw, err := os.ReadFile(filepath.Join(bundlePath, filterapi.ConfigBundleIndexFileName))
	require.NoError(t, err)
	index, err := filterapi.UnmarshalConfigBundleIndex(indexRaw)
	require.NoError(t, err)
	cfg, err := filterapi.ReassembleBundleConfig(index, func(part filterapi.ConfigBundlePart) ([]byte, error) {
		return os.ReadFile(filepath.Join(bundlePath, filepath.FromSlash(part.Path)))
	})
	require.NoError(t, err)
	return cfg
}

func findFlagValue(args []string, flag string) string {
	for i, arg := range args {
		if arg == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

func readFileFromProjectRoot(t *testing.T, file string) string {
	t.Helper()
	_, filename, _, _ := runtime.Caller(0)
	b, err := os.ReadFile(filepath.Join(filepath.Dir(filename), "..", "..", file))
	require.NoError(t, err)
	return string(b)
}

// testRunOpts creates runOpts for testing.
// This ensures test isolation by using t.TempDir() for all XDG directories.
func testRunOpts(t *testing.T, extProcLauncher func(context.Context, []string, io.Writer) error) *runOpts {
	t.Helper()
	dirs := newTempDirectories(t)
	opts, err := newRunOpts(dirs, "test-run", "", extProcLauncher)
	require.NoError(t, err)
	return opts
}

func Test_setEncryptionSeeds(t *testing.T) {
	runCtx := &runCmdContext{mcpSessionEncryptionIterations: 1234, fileIDEncryptionIterations: 5678}

	t.Run("unset", func(t *testing.T) {
		t.Setenv(fileIDEncryptionSeedEnvVar, "")
		t.Setenv(mcpSessionEncryptionSeedEnvVar, "")
		cfg := &filterapi.Config{MCPConfig: &filterapi.MCPConfig{}}
		runCtx.setEncryptionSeeds(cfg)
		require.Nil(t, cfg.FileIDEncryption)
		require.Nil(t, cfg.MCPConfig.SessionEncryption)
	})
	t.Run("set", func(t *testing.T) {
		t.Setenv(fileIDEncryptionSeedEnvVar, "file-seed")
		t.Setenv(mcpSessionEncryptionSeedEnvVar, "mcp-seed")
		cfg := &filterapi.Config{MCPConfig: &filterapi.MCPConfig{}}
		runCtx.setEncryptionSeeds(cfg)
		require.Equal(t, &filterapi.FileIDEncryption{Seed: "file-seed", Iterations: 5678}, cfg.FileIDEncryption)
		require.Equal(t, &filterapi.MCPSessionEncryption{Seed: "mcp-seed", Iterations: 1234}, cfg.MCPConfig.SessionEncryption)
	})
	t.Run("fallback file id seed", func(t *testing.T) {
		t.Setenv(fileIDEncryptionSeedEnvVar, "")
		seedCtx := &runCmdContext{fileIDEncryptionIterations: 5678, fileIDEncryptionSeed: "saved-seed"}
		cfg := &filterapi.Config{}
		seedCtx.setEncryptionSeeds(cfg)
		require.Equal(t, &filterapi.FileIDEncryption{Seed: "saved-seed", Iterations: 5678}, cfg.FileIDEncryption)

		// The environment takes precedence.
		t.Setenv(fileIDEncryptionSeedEnvVar, "env-seed")
		seedCtx.setEncryptionSeeds(cfg)
		require.Equal(t, "env-seed", cfg.FileIDEncryption.Seed)
	})
	t.Run("fallback MCP session seed", func(t *testing.T) {
		t.Setenv(mcpSessionEncryptionSeedEnvVar, "")
		seedCtx := &runCmdContext{mcpSessionEncryptionIterations: 1234, mcpSessionEncryptionSeed: "saved-mcp-seed"}
		cfg := &filterapi.Config{MCPConfig: &filterapi.MCPConfig{}}
		seedCtx.setEncryptionSeeds(cfg)
		require.Equal(t, &filterapi.MCPSessionEncryption{Seed: "saved-mcp-seed", Iterations: 1234}, cfg.MCPConfig.SessionEncryption)

		// The environment takes precedence.
		t.Setenv(mcpSessionEncryptionSeedEnvVar, "env-mcp-seed")
		seedCtx.setEncryptionSeeds(cfg)
		require.Equal(t, "env-mcp-seed", cfg.MCPConfig.SessionEncryption.Seed)
	})
	t.Run("no MCP config", func(t *testing.T) {
		t.Setenv(mcpSessionEncryptionSeedEnvVar, "mcp-seed")
		cfg := &filterapi.Config{}
		runCtx.setEncryptionSeeds(cfg)
		require.Nil(t, cfg.MCPConfig)
	})
}

func Test_mustStartExtProc_seedNotOnCommandLine(t *testing.T) {
	t.Setenv(fileIDEncryptionSeedEnvVar, "file-seed")
	var capturedArgs []string
	runCtx := &runCmdContext{
		stderrLogger: slog.New(slog.DiscardHandler),
		stderr:       io.Discard,
		tmpdir:       t.TempDir(),
		adminPort:    1064,
		extProcLauncher: func(_ context.Context, args []string, _ io.Writer) error {
			capturedArgs = args
			return errors.New("mock error")
		},
	}
	<-runCtx.mustStartExtProc(t.Context(), &filterapi.Config{Version: version.Parse()})
	require.NotContains(t, strings.Join(capturedArgs, " "), "file-seed")
	cfg := requireExtProcConfigBundle(t, findFlagValue(capturedArgs, "--configBundlePath"))
	require.Equal(t, "file-seed", cfg.FileIDEncryption.Seed)
}

func Test_mcpSessionSeedForRun(t *testing.T) {
	t.Run("generated and saved when missing, then reused", func(t *testing.T) {
		seedPath := filepath.Join(t.TempDir(), "aigw", mcpSessionEncryptionSeedFile)
		var stderr bytes.Buffer
		seed := mcpSessionSeedForRun(seedPath, &stderr)
		require.NotEmpty(t, seed)
		require.NotEqual(t, "default-insecure-seed", seed)
		require.Empty(t, stderr.String())
		raw, err := os.ReadFile(seedPath)
		require.NoError(t, err)
		require.Equal(t, seed, strings.TrimSpace(string(raw)))
		info, err := os.Stat(seedPath)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

		require.Equal(t, seed, mcpSessionSeedForRun(seedPath, &stderr), "later runs reuse the saved seed")
		require.Empty(t, stderr.String())
	})

	t.Run("unwritable location still returns a random seed", func(t *testing.T) {
		// The parent of the seed path is a regular file, so neither the directory nor the seed can be created.
		parent := filepath.Join(t.TempDir(), "file")
		require.NoError(t, os.WriteFile(parent, nil, 0o600))
		seedPath := filepath.Join(parent, mcpSessionEncryptionSeedFile)
		var stderr bytes.Buffer
		seed := mcpSessionSeedForRun(seedPath, &stderr)
		require.NotEmpty(t, seed)
		require.NotEqual(t, "default-insecure-seed", seed)
		require.Contains(t, stderr.String(), "failed to save the MCP session encryption seed")
		require.Contains(t, stderr.String(), mcpSessionEncryptionSeedEnvVar)
		require.NoFileExists(t, seedPath)
	})
}

func Test_fileIDSeedForRun(t *testing.T) {
	t.Run("generated and saved when missing, then reused", func(t *testing.T) {
		// The config home does not exist yet: it is created.
		seedPath := filepath.Join(t.TempDir(), "aigw", fileIDEncryptionSeedFile)
		var stderr bytes.Buffer
		seed := fileIDSeedForRun(seedPath, &stderr)
		require.NotEmpty(t, seed)
		require.Empty(t, stderr.String())
		raw, err := os.ReadFile(seedPath)
		require.NoError(t, err)
		require.Equal(t, seed, strings.TrimSpace(string(raw)))
		info, err := os.Stat(seedPath)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

		require.Equal(t, seed, fileIDSeedForRun(seedPath, &stderr), "later runs reuse the saved seed")
		require.Empty(t, stderr.String())
	})

	t.Run("empty file is regenerated", func(t *testing.T) {
		seedPath := filepath.Join(t.TempDir(), fileIDEncryptionSeedFile)
		require.NoError(t, os.WriteFile(seedPath, []byte(" \n"), 0o600))
		seed := fileIDSeedForRun(seedPath, io.Discard)
		require.NotEmpty(t, seed)
		raw, err := os.ReadFile(seedPath)
		require.NoError(t, err)
		require.Equal(t, seed, strings.TrimSpace(string(raw)))
	})

	t.Run("concurrent runs agree on a single seed", func(t *testing.T) {
		seedPath := filepath.Join(t.TempDir(), "aigw", fileIDEncryptionSeedFile)
		const runs = 20
		seeds := make([]string, runs)
		var wg sync.WaitGroup
		for i := range runs {
			wg.Go(func() { seeds[i] = fileIDSeedForRun(seedPath, io.Discard) })
		}
		wg.Wait()
		raw, err := os.ReadFile(seedPath)
		require.NoError(t, err)
		for _, seed := range seeds {
			require.Equal(t, strings.TrimSpace(string(raw)), seed)
		}
		entries, err := os.ReadDir(filepath.Dir(seedPath))
		require.NoError(t, err)
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		require.ElementsMatch(t, []string{fileIDEncryptionSeedFile, fileIDEncryptionSeedFile + ".lock"}, names,
			"temporary files are removed")
	})

	t.Run("concurrent runs agree on a single seed replacing an empty file", func(t *testing.T) {
		seedPath := filepath.Join(t.TempDir(), fileIDEncryptionSeedFile)
		require.NoError(t, os.WriteFile(seedPath, nil, 0o600))
		const runs = 20
		seeds := make([]string, runs)
		var wg sync.WaitGroup
		for i := range runs {
			wg.Go(func() { seeds[i] = fileIDSeedForRun(seedPath, io.Discard) })
		}
		wg.Wait()
		raw, err := os.ReadFile(seedPath)
		require.NoError(t, err)
		for _, seed := range seeds {
			require.Equal(t, strings.TrimSpace(string(raw)), seed)
		}
	})

	t.Run("unwritable location still returns a seed", func(t *testing.T) {
		// The parent of the seed path is a regular file, so neither the directory nor the seed can be created.
		parent := filepath.Join(t.TempDir(), "file")
		require.NoError(t, os.WriteFile(parent, nil, 0o600))
		seedPath := filepath.Join(parent, fileIDEncryptionSeedFile)
		var stderr bytes.Buffer
		seed := fileIDSeedForRun(seedPath, &stderr)
		require.NotEmpty(t, seed)
		require.Contains(t, stderr.String(), "failed to save the Files/Batch API id encryption seed")
		require.NoFileExists(t, seedPath)
	})
}

func TestListenerHost(t *testing.T) {
	for address, expected := range map[string]string{
		"127.0.0.1":   "localhost",
		"::1":         "localhost",
		"0.0.0.0":     "localhost",
		"::":          "localhost",
		"192.168.1.5": "192.168.1.5",
		"fd00::1":     "fd00::1",
	} {
		require.Equal(t, expected, listenerHost(address), address)
	}
}

func TestRunCmdContext_writeEnvoyResourcesAndRunExtProc_gatewayConfig(t *testing.T) {
	internaltesting.ClearTestEnv(t)
	t.Setenv("OPENAI_BASE_URL", "http://localhost:11434/v1")
	t.Setenv("OPENAI_API_KEY", "unused")

	out := &bytes.Buffer{}
	runCtx := &runCmdContext{
		envoyGatewayResourcesOut: out,
		stderrLogger:             slog.New(slog.DiscardHandler),
		stderr:                   io.Discard,
		tmpdir:                   t.TempDir(),
		extProcLauncher: func(ctx context.Context, _ []string, _ io.Writer) error {
			<-ctx.Done()
			return nil
		},
	}
	config := readFileFromProjectRoot(t, "examples/aigw/ollama.yaml") + `
---
apiVersion: aigateway.envoyproxy.io/v1beta1
kind: GatewayConfig
metadata:
  name: aigw-run
  namespace: default
spec:
  globalLLMRequestCosts:
    - metadataKey: global_test_cost
      type: InputToken
`
	ctx, cancel := context.WithCancel(t.Context())
	fakeClient, done, _, err := runCtx.writeEnvoyResourcesAndRunExtProc(ctx, config)
	require.NoError(t, err)
	cancel()
	require.NoError(t, <-done)

	// Envoy Gateway's file provider fails on kinds it does not know, so GatewayConfig must not reach it.
	require.NotContains(t, out.String(), "kind: GatewayConfig")
	var gatewayConfig aigv1b1.GatewayConfig
	require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "aigw-run"}, &gatewayConfig))
}

func Test_renderEnvoyGatewayConfig(t *testing.T) {
	for _, tc := range []struct {
		level, want string
	}{
		{level: "", want: "error"},
		{level: "debug", want: "debug"},
		{level: "warn", want: "warn"},
	} {
		t.Run(tc.level, func(t *testing.T) {
			var cfg egv1a1.EnvoyGateway
			require.NoError(t, yaml.UnmarshalStrict([]byte(renderEnvoyGatewayConfig("/resources", tc.level)), &cfg))
			require.Equal(t, []string{"/resources"}, cfg.Provider.Custom.Resource.File.Paths)
			require.Equal(t, egv1a1.LogLevel(tc.want), cfg.Logging.Level[egv1a1.LogComponentGatewayDefault])
		})
	}
}

func Test_newControllerLogHandler(t *testing.T) {
	logAll := func(h slog.Handler) {
		l := slog.New(h)
		l.Debug("debug-record")
		l.Info("info-record")
		l.Warn("warn-record")
		l.Error("error-record")
	}
	all := []string{"debug-record", "info-record", "warn-record", "error-record"}
	for _, tc := range []struct {
		name       string
		level      string
		debug      bool
		wantStderr []string
	}{
		{name: "warn", level: "warn", wantStderr: []string{"warn-record", "error-record"}},
		{name: "error", level: "error", wantStderr: []string{"error-record"}},
		{name: "debug", level: "debug", wantStderr: all},
		{name: "unset writes nothing to stderr", level: ""},
		{name: "--debug shows info and above", level: "warn", debug: true, wantStderr: []string{"info-record", "warn-record", "error-record"}},
		{name: "--debug with an unset level", level: "", debug: true, wantStderr: []string{"info-record", "warn-record", "error-record"}},
		{name: "--debug with debug level", level: "debug", debug: true, wantStderr: all},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logFile, stderr bytes.Buffer
			logAll(newControllerLogHandler(&logFile, &stderr, tc.debug, parseControllerLogLevel(tc.level)))

			for _, record := range all {
				require.Equal(t, record != "debug-record", strings.Contains(logFile.String(), record), "log file: %s", record)
				require.Equal(t, slices.Contains(tc.wantStderr, record), strings.Contains(stderr.String(), record), "stderr: %s", record)
			}
		})
	}
}
