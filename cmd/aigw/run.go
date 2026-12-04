// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	egv1a1 "github.com/envoyproxy/gateway/api/v1alpha1"
	"github.com/envoyproxy/gateway/cmd/envoy-gateway/root"
	egextension "github.com/envoyproxy/gateway/proto/extension"
	"github.com/go-logr/logr"
	"github.com/tetratelabs/func-e/api"
	"github.com/tetratelabs/func-e/experimental/admin"
	"github.com/tetratelabs/func-e/experimental/middleware"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health/grpc_health_v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"
	"sigs.k8s.io/yaml"

	"github.com/envoyproxy/ai-gateway/internal/autoconfig"
	"github.com/envoyproxy/ai-gateway/internal/controller"
	"github.com/envoyproxy/ai-gateway/internal/extensionserver"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/xdg"
)

// This is the template for the Envoy Gateway configuration where PLACEHOLDER_TMPDIR will be replaced with the temporary
// directory where the resources are written to.
//
//go:embed envoy-gateway-config.yaml
var envoyGatewayConfigTemplate string

const (
	substitutionEnvAnnotationPrefix  = "substitution.aigw.run/env/"
	substitutionFileAnnotationPrefix = "substitution.aigw.run/file/"
)

// errExtProcRun is returned when the external processor fails to run.
var errExtProcRun = fmt.Errorf("external processor run error")

type runCmdContext struct {
	// isDebug true if the original `agw run` command is run with debug mode. Using this to
	// set the log level of the external process currently. TODO: maybe simply expose the external process log level
	// at the command line, but that's an implementation detail, so I would rather not right now.
	isDebug bool
	// envoyGatewayResourcesOut is the output file for the envoy gateway resources.
	envoyGatewayResourcesOut io.Writer
	// stderrLogger is the logger for stderr.
	stderrLogger *slog.Logger
	// stderr is the writer for stderr output from subprocesses.
	stderr io.Writer
	// tmpdir is the temporary directory for the resources.
	tmpdir string
	// udsPath is the path to the UDS socket used by the AI Gateway extproc.
	udsPath string
	// adminPort is the HTTP port for the admin server.
	adminPort int
	// extProcLauncher is the function used to launch the external processor.
	extProcLauncher func(ctx context.Context, args []string, w io.Writer) error
	// fakeClientSet is the fake client set for the k8s resources. The objects are written to this client set and updated
	// during the translation.
	fakeClientSet *fake.Clientset
	// mcpSessionEncryptionIterations is the number of iterations for MCP session encryption key derivation.
	mcpSessionEncryptionIterations int
	// fileIDEncryptionIterations is the number of iterations for Files/Batch API id encryption key derivation.
	fileIDEncryptionIterations int
	// fileIDEncryptionSeed is the Files/Batch API id encryption seed used when the environment does not set one.
	fileIDEncryptionSeed string
	// mcpSessionEncryptionSeed is the MCP session encryption seed used when the environment does not set one.
	mcpSessionEncryptionSeed string
}

// run starts the AI Gateway locally for a given configuration.
//
// All files are written to XDG Base Directory locations:
//  1. State: $AIGW_STATE_HOME/runs/{runID}/ - configs, resources, logs
//  2. Runtime: $AIGW_RUNTIME_DIR/{runID}/ - ephemeral sockets
func run(ctx context.Context, c *cmdRun, o *runOpts, stdout, stderr io.Writer) error {
	start := time.Now()

	// First, we need to create the self-signed certificates used for communication between the EG and Envoy.
	// Certificates will be placed at ~/.config/envoy-gateway/certs, which is the default location used by Envoy Gateway.
	certGenOut := &bytes.Buffer{}
	certGen := root.GetRootCommand(nil)
	certGen.SetOut(certGenOut)
	certGen.SetErr(certGenOut)
	certGen.SetArgs([]string{"certgen", "--local"})
	if err := certGen.ExecuteContext(ctx); err != nil {
		return fmt.Errorf("failed to execute certgen: %w: %s", err, certGenOut.String())
	}

	// Create aigw log file in run directory
	aigwLogFile, err := os.Create(o.logPath)
	if err != nil {
		return fmt.Errorf("failed to create aigw log file %s: %w", o.logPath, err)
	}
	defer aigwLogFile.Close()

	// Envoy Gateway's logger writes to the command's out. Outside debug mode, stdout is discarded until
	// GW logs are reasonable, and Envoy Gateway logs at --controller-log-level to stderr instead.
	// See https://github.com/envoyproxy/gateway/issues/6596.
	envoyGatewayOut, envoyGatewayErr := stdout, stderr
	if !c.Debug {
		stdout = io.Discard
		envoyGatewayOut, envoyGatewayErr = io.Discard, io.Discard
		if c.ControllerLogLevel != "" {
			envoyGatewayOut, envoyGatewayErr = stderr, stderr
		}
	}
	controllerLogLevel := parseControllerLogLevel(c.ControllerLogLevel)

	logHandler := newControllerLogHandler(aigwLogFile, stderr, c.Debug, controllerLogLevel)
	ctrl.SetLogger(logr.FromSlogHandler(logHandler))
	debugLogger := slog.New(logHandler)

	envoyAdmin := &envoyAdminRef{}
	ctx, stopServing := untilDrained(ctx, c.DrainTimeout, envoyAdmin, stderr, debugLogger)
	defer stopServing()

	// Write the Envoy Gateway config which points to the resourcesDir to tell Envoy Gateway where to find the resources.
	resourcesDir := filepath.Dir(o.egResourcesPath)
	debugLogger.Info("Writing Envoy Gateway config", "path", o.egConfigPath)
	err = os.WriteFile(o.egConfigPath, []byte(renderEnvoyGatewayConfig(resourcesDir, c.ControllerLogLevel)), 0o600)
	if err != nil {
		return fmt.Errorf("failed to write file %s: %w", o.egConfigPath, err)
	}

	// Write the Envoy Gateway resources into a file under resourcesDir.
	debugLogger.Info("Creating Envoy Gateway resource file", "path", o.egResourcesPath)

	// Do the translation of the given AI Gateway resources Yaml into Envoy Gateway resources and write them to the file.
	resourcesBuf := &bytes.Buffer{}
	runCtx := &runCmdContext{
		isDebug:                        c.Debug,
		envoyGatewayResourcesOut:       resourcesBuf,
		stderrLogger:                   debugLogger,
		stderr:                         stderr,
		tmpdir:                         filepath.Dir(o.logPath), // runDir
		udsPath:                        o.extprocUDSPath,
		adminPort:                      c.AdminPort,
		extProcLauncher:                o.extProcLauncher,
		mcpSessionEncryptionIterations: c.MCPSessionEncryptionIterations,
		fileIDEncryptionIterations:     c.FileIDEncryptionIterations,
	}
	// If any of the configured MCP servers is using stdio, set up the streamable HTTP proxies for them
	if err = proxyStdioMCPServers(ctx, debugLogger, c.mcpConfig); err != nil {
		return fmt.Errorf("failed to proxy stdio for MCP servers: %w", err)
	}
	setup := &interactiveSetup{}
	setup.prompt = func(data *autoconfig.ConfigData) error {
		restore, ok, rawErr := makeRaw(os.Stdin)
		if rawErr != nil {
			return rawErr
		}
		defer restore()
		if !ok {
			return errNoConfig
		}
		savePath := filepath.Join(o.ConfigHome, "config.yaml")
		ui := &terminalUI{in: os.Stdin, out: stderr, styled: os.Getenv("NO_COLOR") == ""}
		save, env, setupErr := runInteractiveSetup(ui, data, savePath)
		if save {
			setup.savePath = savePath
		}
		// The configuration references the API keys as environment variables: set them for
		// this run, so they are substituted when the configuration is rendered.
		for k, v := range env {
			if setErr := os.Setenv(k, v); setErr != nil {
				return fmt.Errorf("failed to set %s: %w", k, setErr)
			}
		}
		return setupErr
	}
	aiGatewayResourcesYaml, err := readConfig(o.configPath, c.mcpConfig, c.Debug, setup)
	if err != nil {
		return err
	}
	// Unless the environment sets one, use a random Files/Batch API id encryption seed instead of the
	// insecure default. It is saved in the config home, so ids stay valid across runs.
	if os.Getenv(fileIDEncryptionSeedEnvVar) == "" {
		runCtx.fileIDEncryptionSeed = fileIDSeedForRun(filepath.Join(o.ConfigHome, fileIDEncryptionSeedFile), stderr)
	}
	// Likewise for the MCP session encryption seed: the extproc default is a well-known public value
	// that lets anyone decrypt and forge MCP session ids.
	if os.Getenv(mcpSessionEncryptionSeedEnvVar) == "" {
		runCtx.mcpSessionEncryptionSeed = mcpSessionSeedForRun(filepath.Join(o.ConfigHome, mcpSessionEncryptionSeedFile), stderr)
	}
	fakeClient, extProxDone, listenerPort, err := runCtx.writeEnvoyResourcesAndRunExtProc(ctx, aiGatewayResourcesYaml)
	if err != nil {
		return fmt.Errorf("failed to write envoy resources and run extproc: %w", err)
	}
	if err = checkSystemTrustStore(resourcesBuf.Bytes(), systemTrustStorePath()); err != nil {
		return err
	}
	err = os.WriteFile(o.egResourcesPath, resourcesBuf.Bytes(), 0o600)
	if err != nil {
		return fmt.Errorf("failed to write file %s: %w", o.egResourcesPath, err)
	}

	// Set up middleware with XDG directories and startup hook now that we know listenerPort
	redirectEnvoyStdio := newEnvoyRunMiddleware(&o.Directories, o.runID, start, listenerHost(c.ListenAddress), listenerPort, stdout, stderr,
		func(client admin.AdminClient) { envoyAdmin.set(client) })
	ctx = middleware.WithRunMiddleware(ctx, redirectEnvoyStdio)

	lis, err := net.Listen("tcp", "localhost:1061")
	if err != nil {
		return fmt.Errorf("failed to listen: %w", err)
	}
	s := grpc.NewServer()
	requestHeaderAttributes := envOptional("OTEL_AIGW_REQUEST_HEADER_ATTRIBUTES")
	logRequestHeaderAttributes := envOptional("OTEL_AIGW_LOG_REQUEST_HEADER_ATTRIBUTES")
	quotaRateLimitServiceAddr := "envoy-ai-gateway-ratelimit.envoy-gateway-system"
	const quotaRateLimitTimeout = 5
	const quotaRateLimitFailureModeDeny = false
	extSrv, err := extensionserver.New(fakeClient, ctrl.Log, o.extprocUDSPath, true, requestHeaderAttributes, logRequestHeaderAttributes, quotaRateLimitServiceAddr, quotaRateLimitTimeout, quotaRateLimitFailureModeDeny)
	if err != nil {
		return err
	}
	extSrv.SetStandaloneListenerAddress(c.ListenAddress)
	egextension.RegisterEnvoyGatewayExtensionServer(s, extSrv)
	grpc_health_v1.RegisterHealthServer(s, extSrv)

	if c.ReloadOnSIGHUP {
		r := &reloader{
			runCtx: runCtx,
			readConfig: func() (string, error) {
				return readConfig(o.configPath, c.mcpConfig, c.Debug, nil)
			},
			setClient:             extSrv.SetK8sClient,
			currentClient:         fakeClient,
			egResourcesPath:       o.egResourcesPath,
			statusPath:            filepath.Join(runCtx.tmpdir, reloadStatusFileName),
			settleTime:            extProcConfigSettleTime,
			systemTrustStorePath:  systemTrustStorePath(),
			validateExtProcConfig: validateExtProcConfig,
			watchEnvoy:            newEnvoyWatch(envoyGatewayMetricsURL, envoyAdmin, defaultEnvoyWatchTiming, debugLogger),
		}
		hangups := make(chan os.Signal, 1)
		signal.Notify(hangups, syscall.SIGHUP)
		defer signal.Stop(hangups)
		go r.reloadOnSignal(ctx, hangups)
	}

	serverCtx, serverCancel := context.WithCancel(ctx)

	var extProcErr error
	go func() {
		select {
		case <-ctx.Done():
		case extProcErr = <-extProxDone:
		}
		s.GracefulStop()
		serverCancel()
	}()
	go func() {
		if err := s.Serve(lis); err != nil {
			debugLogger.Error("Failed to run extension server", "error", err)
		}
	}()

	// At this point, we have two things prepared:
	//  1. The Envoy Gateway config in egConfigPath.
	//  2. The Envoy Gateway resources in resourceYamlPath pointed by the config at egConfigPath.
	//
	// Now running the `envoy-gateway` CLI alternative below by passing `--config-path` to `egConfigPath`.
	// Then the agent will read the resources from the file pointed inside the config and start the Envoy process.
	runnerErrorHandler := newRunnerErrorHandler(os.Stderr, serverCancel)
	server := root.GetRootCommand(runnerErrorHandler)

	server.SetOut(envoyGatewayOut)
	server.SetErr(envoyGatewayErr)
	server.SetArgs([]string{"server", "--config-path", o.egConfigPath})

	// Start the gateway server. This will block until the server is stopped.
	// The startup hook (configured via middleware) will print the status message when Envoy is ready.
	if err := server.ExecuteContext(serverCtx); err != nil {
		return fmt.Errorf("failed to execute server: %w", err)
	}
	return extProcErr
}

// renderEnvoyGatewayConfig returns the Envoy Gateway configuration reading the resources from
// resourcesDir and logging at logLevel, or at error when logLevel is empty.
func renderEnvoyGatewayConfig(resourcesDir, logLevel string) string {
	if logLevel == "" {
		logLevel = "error"
	}
	return strings.NewReplacer(
		"PLACEHOLDER_TMPDIR", resourcesDir,
		"PLACEHOLDER_LOG_LEVEL", logLevel,
	).Replace(envoyGatewayConfigTemplate)
}

// parseControllerLogLevel returns the slog level for a --controller-log-level value, which Kong
// restricts to debug, info, warn and error. An empty value means nothing is written to stderr.
func parseControllerLogLevel(level string) slog.Level {
	switch level {
	case "debug":
		return slog.LevelDebug
	case "info":
		return slog.LevelInfo
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelError + 1
	}
}

// newControllerLogHandler returns the handler for the AI Gateway controller logs. Records at info or
// above go to the run's log file. Records at stderrLevel or above also go to stderr, and in debug mode
// so do all records at info or above.
func newControllerLogHandler(logFile, stderr io.Writer, debug bool, stderrLevel slog.Level) slog.Handler {
	if debug {
		stderrLevel = min(stderrLevel, slog.LevelInfo)
	}
	return slog.NewMultiHandler(
		slog.NewTextHandler(logFile, &slog.HandlerOptions{}),
		slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: stderrLevel}),
	)
}

// newEnvoyRunMiddleware sets options for running Envoy and returns a middleware
// that configures Envoy I/O, XDG directories, and sets up a startup hook to print the ready message.
func newEnvoyRunMiddleware(dirs *xdg.Directories, runID string, start time.Time, host string, listenerPort int, stdout, stderr io.Writer,
	onAdminReady func(admin.AdminClient),
) func(next api.RunFunc) api.RunFunc {
	// Define startup hook that will be called when Envoy admin is ready
	startupHook := func(_ context.Context, adminClient admin.AdminClient, _ string) error {
		onAdminReady(adminClient)
		// Print a status message without any timestamp formatting
		startDuration := time.Since(start).Round(100 * time.Millisecond)
		_, _ = fmt.Fprintf(stderr, "Envoy AI Gateway listening on http://%s (admin http://localhost:%d) after %v\n",
			net.JoinHostPort(host, strconv.Itoa(listenerPort)), adminClient.Port(), startDuration)
		return nil
	}

	// Override func-e XDG paths to use aigw's directories and add startup hook
	overrides := []api.RunOption{
		api.EnvoyOut(stdout),
		api.EnvoyErr(stderr),
		// func-e will use these paths instead of its defaults
		api.ConfigHome(dirs.ConfigHome),
		api.DataHome(dirs.DataHome),
		api.StateHome(dirs.StateHome),
		api.RuntimeDir(dirs.RuntimeDir),
		api.RunID(runID),
		admin.WithStartupHook(startupHook),
	}
	return func(next api.RunFunc) api.RunFunc {
		return func(ctx context.Context, args []string, options ...api.RunOption) error {
			return next(ctx, args, append(options, overrides...)...)
		}
	}
}

// recreateDir removes the directory at the given path and creates a new one.
func recreateDir(path string) error {
	err := os.RemoveAll(path)
	if err != nil {
		return fmt.Errorf("failed to remove directory %s: %w", path, err)
	}
	err = os.MkdirAll(path, 0o755)
	if err != nil {
		return fmt.Errorf("failed to create directory %s: %w", path, err)
	}
	return nil
}

// writeEnvoyResourcesAndRunExtProc reads all resources from the given string, writes them to the output file, and runs
// external processes for EnvoyExtensionPolicy resources.
func (runCtx *runCmdContext) writeEnvoyResourcesAndRunExtProc(ctx context.Context, original string) (client.Client, <-chan error, int, error) {
	fakeClient, fc, listenerPort, err := runCtx.writeEnvoyResources(ctx, original)
	if err != nil {
		return nil, nil, 0, err
	}
	runCtx.stderrLogger.Info("Running external process", "config", *fc)
	done := runCtx.mustStartExtProc(ctx, fc)
	return fakeClient, done, listenerPort, nil
}

// writeEnvoyResources translates all resources from the given string and writes the Envoy Gateway resources to the
// output. It returns the client holding the translated resources, the external processor's filter configuration, and
// the port of the Gateway's first listener.
func (runCtx *runCmdContext) writeEnvoyResources(ctx context.Context, original string) (client.Client, *filterapi.Config, int, error) {
	aigwRoutes, mcpRoutes, aigwBackends, backendSecurityPolicies, backendTLSPolicies, referenceGrants, gateways, secrets, _, gatewayConfigs, err := collectObjects(original, runCtx.envoyGatewayResourcesOut, runCtx.stderrLogger)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("error collecting: %w", err)
	}
	if len(gateways) > 1 {
		return nil, nil, 0, fmt.Errorf("multiple gateways are not supported: %s", gateways[0].Name)
	}
	runCtx.warnIgnoredResources(original, secrets)
	for _, bsp := range backendSecurityPolicies {
		spec := bsp.Spec
		if spec.AWSCredentials != nil && spec.AWSCredentials.OIDCExchangeToken != nil {
			// TODO: We can make it work by generalizing the rotation logic.
			return nil, nil, 0, fmt.Errorf("OIDC exchange token is not supported: %s", bsp.Name)
		}
	}

	// Do the substitution for the secrets.
	for _, s := range secrets {
		if err = runCtx.rewriteSecretWithAnnotatedLocation(s); err != nil {
			return nil, nil, 0, fmt.Errorf("failed to rewrite secret %s: %w", s.Name, err)
		}
	}

	var secretList *corev1.SecretList
	fakeClient, _fakeClientSet, httpRoutes, eps, httpRouteFilters, backends, secretList, backendTrafficPolicies, securityPolicies, err := translateCustomResourceObjects(ctx, aigwRoutes, mcpRoutes, aigwBackends, backendSecurityPolicies, backendTLSPolicies, referenceGrants, gateways, gatewayConfigs, secrets, runCtx.stderrLogger)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("error translating: %w", err)
	}
	runCtx.fakeClientSet = _fakeClientSet

	for i := range httpRouteFilters.Items {
		hrf := &httpRouteFilters.Items[i]
		runCtx.mustClearSetOwnerReferencesAndStatusAndWriteObj(&hrf.TypeMeta, hrf)
	}
	for i := range httpRoutes.Items {
		hr := &httpRoutes.Items[i]
		runCtx.mustClearSetOwnerReferencesAndStatusAndWriteObj(&hr.TypeMeta, hr)
	}
	for i := range backends.Items {
		b := &backends.Items[i]
		runCtx.mustClearSetOwnerReferencesAndStatusAndWriteObj(&b.TypeMeta, b)
	}
	for i := range secretList.Items {
		s := &secretList.Items[i]
		runCtx.mustClearSetOwnerReferencesAndStatusAndWriteObj(&s.TypeMeta, s)
	}
	for i := range backendTrafficPolicies.Items {
		btp := &backendTrafficPolicies.Items[i]
		runCtx.mustClearSetOwnerReferencesAndStatusAndWriteObj(&btp.TypeMeta, btp)
	}
	for i := range securityPolicies.Items {
		sp := &securityPolicies.Items[i]
		runCtx.mustClearSetOwnerReferencesAndStatusAndWriteObj(&sp.TypeMeta, sp)
	}
	gw := gateways[0]
	if len(gw.Spec.Listeners) == 0 {
		return nil, nil, 0, fmt.Errorf("gateway %s has no listeners configured", gw.Name)
	}
	runCtx.mustClearSetOwnerReferencesAndStatusAndWriteObj(&gw.TypeMeta, gw)
	for i := range eps.Items {
		ep := &eps.Items[i]
		runCtx.mustClearSetOwnerReferencesAndStatusAndWriteObj(&ep.TypeMeta, ep)
	}

	// Get the filter config from the sharded config secrets.
	filterConfigIndexSecret, err := runCtx.fakeClientSet.CoreV1().
		Secrets("").Get(ctx,
		controller.FilterConfigBundleIndexSecretName(gw.Name, gw.Namespace), metav1.GetOptions{})
	if err != nil {
		return nil, nil, 0, fmt.Errorf("failed to get filter config secret: %w", err)
	}

	filterConfigIndexRaw, ok := filterConfigIndexSecret.StringData[controller.FilterConfigBundleIndexKey]
	if !ok {
		return nil, nil, 0, fmt.Errorf("failed to get filter config index from secret %s", filterConfigIndexSecret.Name)
	}

	filterConfigIndex, err := filterapi.UnmarshalConfigBundleIndex([]byte(filterConfigIndexRaw))
	if err != nil {
		return nil, nil, 0, fmt.Errorf("failed to parse filter config index: %w", err)
	}

	fc, err := filterapi.ReassembleBundleConfig(filterConfigIndex, func(part filterapi.ConfigBundlePart) ([]byte, error) {
		partSecret, getErr := runCtx.fakeClientSet.CoreV1().Secrets("").Get(ctx, part.Name, metav1.GetOptions{})
		if getErr != nil {
			return nil, getErr
		}
		if b, exists := partSecret.Data[controller.FilterConfigBundlePartKey]; exists {
			return b, nil
		}
		return nil, fmt.Errorf("missing key %q in part secret %s", controller.FilterConfigBundlePartKey, part.Name)
	})
	if err != nil {
		return nil, nil, 0, fmt.Errorf("failed to reassemble filter config bundle: %w", err)
	}

	return fakeClient, fc, runCtx.tryFindEnvoyListenerPort(gw), nil
}

const (
	// fileIDEncryptionSeedEnvVar sets the Files/Batch API id encryption seed for `aigw run`.
	fileIDEncryptionSeedEnvVar = "AIGW_FILE_ID_ENCRYPTION_SEED"
	// fileIDEncryptionSeedFile is where `aigw run` saves the random Files/Batch API id encryption
	// seed it uses when the environment does not set one, in the config home.
	fileIDEncryptionSeedFile = "file-id-encryption-seed"
	// mcpSessionEncryptionSeedEnvVar sets the MCP session encryption seed for `aigw run`.
	mcpSessionEncryptionSeedEnvVar = "AIGW_MCP_SESSION_ENCRYPTION_SEED"
	// mcpSessionEncryptionSeedFile is where `aigw run` saves the random MCP session encryption seed
	// it uses when the environment does not set one, in the config home.
	mcpSessionEncryptionSeedFile = "mcp-session-encryption-seed"
)

// fileIDSeedForRun returns the Files/Batch API id encryption seed to use when the environment does
// not set one. It is read from seedPath; when missing or empty, a random seed is generated and saved
// there, so ids issued by one run stay valid after a restart. If the seed cannot be saved, a warning
// is written to stderr and the generated seed is used for this run only.
func fileIDSeedForRun(seedPath string, stderr io.Writer) string {
	seed, err := loadOrCreateSeed(seedPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "warning: failed to save the Files/Batch API id encryption seed (%v): "+
			"file and batch ids will not be valid after a restart. Set %s to use a fixed seed.\n", err, fileIDEncryptionSeedEnvVar)
	}
	return seed
}

// mcpSessionSeedForRun returns the MCP session encryption seed to use when the environment does not
// set one. It is read from seedPath; when missing or empty, a random seed is generated and saved
// there, so session ids issued by one run can still be decrypted after a restart (the backend
// sessions they refer to only survive if the backends keep them; stdio MCP servers do not). If the
// seed cannot be saved, a warning is written to stderr and the generated seed is used for this run
// only.
func mcpSessionSeedForRun(seedPath string, stderr io.Writer) string {
	seed, err := loadOrCreateSeed(seedPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "warning: failed to save the MCP session encryption seed (%v): "+
			"MCP session ids will not be valid after a restart. Set %s to use a fixed seed.\n", err, mcpSessionEncryptionSeedEnvVar)
	}
	return seed
}

// loadOrCreateSeed returns the seed saved at path, creating it with a random value if there is
// none or it is empty. Creation holds an exclusive lock on a file next to it, so concurrent runs
// agree on a single seed: a run that waits for the lock reads the seed saved by the other.
// On error, it returns a random seed that is not saved.
func loadOrCreateSeed(path string) (string, error) {
	seed := rand.Text()
	if stored := readSeed(path); stored != "" {
		return stored, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return seed, err
	}
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return seed, err
	}
	defer lock.Close()                                                    // Closing the file releases the lock.
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil { //nolint:gosec // a file descriptor always fits in an int.
		return seed, err
	}
	// Another run may have saved a seed while this one waited for the lock.
	if stored := readSeed(path); stored != "" {
		return stored, nil
	}
	// Write the seed to a temporary file and rename it in place, so readers that don't take
	// the lock never see a partially written seed.
	tmp, err := os.CreateTemp(filepath.Dir(path), ".seed-*")
	if err != nil {
		return seed, err
	}
	defer os.Remove(tmp.Name()) //nolint:errcheck // gone after a successful rename.
	_, err = tmp.WriteString(seed + "\n")
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	return seed, err
}

// readSeed returns the seed saved at path, or an empty string if there is none.
func readSeed(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// setEncryptionSeeds puts the encryption seeds from the environment into the filter config. They are
// delivered through the config bundle rather than as extproc arguments, so they never appear on a
// process command line. When neither the environment nor the saved seeds set them, the extproc falls
// back to its default seeds.
func (runCtx *runCmdContext) setEncryptionSeeds(filterCfg *filterapi.Config) {
	seed := os.Getenv(fileIDEncryptionSeedEnvVar)
	if seed == "" {
		seed = runCtx.fileIDEncryptionSeed
	}
	if seed != "" {
		filterCfg.FileIDEncryption = &filterapi.FileIDEncryption{Seed: seed, Iterations: runCtx.fileIDEncryptionIterations}
	}
	mcpSeed := os.Getenv(mcpSessionEncryptionSeedEnvVar)
	if mcpSeed == "" {
		mcpSeed = runCtx.mcpSessionEncryptionSeed
	}
	if mcpSeed != "" && filterCfg.MCPConfig != nil {
		filterCfg.MCPConfig.SessionEncryption = &filterapi.MCPSessionEncryption{
			Seed:       mcpSeed,
			Iterations: runCtx.mcpSessionEncryptionIterations,
		}
	}
}

// mustStartExtProc starts the external process with the given working directory, port, and filter configuration.
func (runCtx *runCmdContext) mustStartExtProc(
	ctx context.Context,
	filterCfg *filterapi.Config,
) <-chan error {
	configBundlePath, err := runCtx.writeExtProcConfig(filterCfg)
	if err != nil {
		panic(fmt.Sprintf("BUG: %v", err))
	}
	args := []string{
		"--configBundlePath", configBundlePath,
		"--extProcAddr", fmt.Sprintf("unix://%s", runCtx.udsPath),
		"--adminPort", fmt.Sprintf("%d", runCtx.adminPort),
		"--mcpAddr", internalapi.MCPProxyAddr,
		"--mcpSessionEncryptionIterations", strconv.Itoa(runCtx.mcpSessionEncryptionIterations),
	}
	if runCtx.isDebug {
		args = append(args, "--logLevel", "debug")
	} else {
		args = append(args, "--logLevel", "warn")
	}

	if value, ok := os.LookupEnv("OTEL_AIGW_REQUEST_HEADER_ATTRIBUTES"); ok {
		args = append(args, "-requestHeaderAttributes", value)
	}
	if value, ok := os.LookupEnv("OTEL_AIGW_SPAN_REQUEST_HEADER_ATTRIBUTES"); ok {
		args = append(args, "-spanRequestHeaderAttributes", value)
	}
	if value, ok := os.LookupEnv("OTEL_AIGW_METRICS_REQUEST_HEADER_ATTRIBUTES"); ok {
		args = append(args, "-metricsRequestHeaderAttributes", value)
	}
	if value, ok := os.LookupEnv("OTEL_AIGW_LOG_REQUEST_HEADER_ATTRIBUTES"); ok {
		args = append(args, "-logRequestHeaderAttributes", value)
	}

	done := make(chan error)
	go func() {
		if err := runCtx.extProcLauncher(ctx, args, runCtx.stderr); err != nil {
			runCtx.stderrLogger.Error("Failed to run external processor", "error", err)
			done <- fmt.Errorf("%w: %w", errExtProcRun, err)
		}
		close(done)
	}()
	return done
}

// writeExtProcConfig writes the filter configuration to the external processor's config bundle and returns the
// bundle's path. The external processor watches the bundle, so a running one picks up a rewritten configuration.
func (runCtx *runCmdContext) writeExtProcConfig(filterCfg *filterapi.Config) (string, error) {
	runCtx.setEncryptionSeeds(filterCfg)
	marshaled, err := yaml.Marshal(filterCfg)
	if err != nil {
		return "", fmt.Errorf("failed to marshal filter config: %w", err)
	}
	configBundlePath := runCtx.extProcConfigBundlePath()
	if err = writeExtProcConfigBundle(configBundlePath, marshaled); err != nil {
		return "", fmt.Errorf("failed to write extension proc config bundle: %w", err)
	}
	return configBundlePath, nil
}

// extProcConfigBundlePath is the directory of the external processor's config bundle.
func (runCtx *runCmdContext) extProcConfigBundlePath() string {
	return filepath.Join(runCtx.tmpdir, "extproc-config-bundle")
}

// readExtProcConfigBundle returns the configuration in the bundle that writeExtProcConfigBundle wrote, or nil if
// there is none.
func readExtProcConfigBundle(bundlePath string) ([]byte, error) {
	raw, err := os.ReadFile(filepath.Join(bundlePath, filepath.FromSlash(filterapi.ConfigBundlePartPath(0))))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return raw, err
}

func writeExtProcConfigBundle(bundlePath string, raw []byte) error {
	part := filterapi.ConfigBundlePart{
		Name:      "extproc-config",
		Path:      filterapi.ConfigBundlePartPath(0),
		SizeBytes: len(raw),
	}
	partPath := filepath.Join(bundlePath, filepath.FromSlash(part.Path))
	if err := os.MkdirAll(filepath.Dir(partPath), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(partPath, raw, 0o600); err != nil {
		return err
	}
	indexRaw, err := filterapi.MarshalConfigBundleIndex(&filterapi.ConfigBundleIndex{
		Checksum: filterapi.ConfigBundleChecksum(raw),
		Parts:    []filterapi.ConfigBundlePart{part},
	})
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(bundlePath, filterapi.ConfigBundleIndexFileName), indexRaw, 0o600)
}

func envOptional(name string) *string {
	if value, ok := os.LookupEnv(name); ok {
		return &value
	}
	return nil
}

// mustClearSetOwnerReferencesAndStatusAndWriteObj clears the owner references and status of the given object, marshals it
// to YAML, and writes it to the output file.
//
// The resources must not have these fields set to be run by the Envoy Gateway agent.
//
// All operation here are done in a panic if an error occurs since the error should not happen in practice.
func (runCtx *runCmdContext) mustClearSetOwnerReferencesAndStatusAndWriteObj(typedMeta *metav1.TypeMeta, obj client.Object) {
	obj.SetOwnerReferences(nil)
	mustSetGroupVersionKind(typedMeta, obj)
	marshaled, err := yaml.Marshal(obj)
	if err != nil {
		panic(err)
	}
	var raw map[string]any
	err = yaml.Unmarshal(marshaled, &raw)
	if err != nil {
		panic(err)
	}
	delete(raw, "status")
	marshaled, err = yaml.Marshal(raw)
	if err != nil {
		panic(err)
	}
	_, err = runCtx.envoyGatewayResourcesOut.Write(append([]byte("---\n"), marshaled...))
	if err != nil {
		panic(err)
	}
}

func (runCtx *runCmdContext) rewriteSecretWithAnnotatedLocation(s *corev1.Secret) (err error) {
	allData := s.Data
	if allData == nil {
		allData = make(map[string][]byte)
	}
	for k, v := range s.StringData {
		allData[k] = []byte(v)
	}
	for k, v := range allData {
		envSubKeyAnnotation := substitutionEnvAnnotationPrefix + k
		fileSubKeyAnnotation := substitutionFileAnnotationPrefix + k
		if envSubKey, ok := s.Annotations[envSubKeyAnnotation]; ok {
			// If this is an environment variable, substitute it.
			envVal := os.Getenv(envSubKey)
			if envVal == "" {
				runCtx.stderrLogger.Warn("Missing environment variable, skipping substitution",
					"annotation_key", envSubKey, "env_key", k, "env_substitution_key", envSubKey)
				continue
			}
			runCtx.stderrLogger.Info("Substituting environment variable", "key", k, "value", envSubKey)
			v = []byte(envVal)
		} else if fileSubKey, ok := s.Annotations[fileSubKeyAnnotation]; ok {
			fileSubPath := maybeResolveHome(fileSubKey)
			// Check the target file exists.
			v, err = os.ReadFile(fileSubPath)
			if err != nil {
				runCtx.stderrLogger.Error("Failed to read substitution file. Skipping substitution", "path", fileSubPath, "error", err)
				continue
			}
			runCtx.stderrLogger.Info("Substituting file", "key", k, "value", fileSubKey)
		}
		allData[k] = v
	}
	s.Data = allData
	s.StringData = nil
	return nil
}

// tryFindEnvoyListenerPort tries to find the port where Envoy is listening for Gateway traffic.
// This returns the first listener's port from the Gateway spec, or 0 if no listeners are configured.
func (runCtx *runCmdContext) tryFindEnvoyListenerPort(gw *gwapiv1.Gateway) int {
	if len(gw.Spec.Listeners) == 0 {
		return 0
	}
	return int(gw.Spec.Listeners[0].Port)
}

// newRunnerErrorHandler returns a callback that triggers a graceful shutdown
// (via cancelFunc) when a critical Envoy Gateway runner fails.
func newRunnerErrorHandler(stderr io.Writer, cancelFunc context.CancelFunc) func(string, error) {
	return func(runner string, err error) {
		if runner == string(egv1a1.LogComponentProviderRunner) ||
			runner == string(egv1a1.LogComponentInfrastructureRunner) {
			_, _ = fmt.Fprintf(stderr, "exiting on %s runner error: %v\n", runner, err)
			cancelFunc()
		}
	}
}

func maybeResolveHome(p string) string {
	if strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return p
		}
		return filepath.Join(home, p[2:])
	}
	return p
}

// listenerHost is the host to print in the gateway URL for the given listen address:
// localhost for loopback and unspecified (all interfaces) addresses, the address itself otherwise.
func listenerHost(listenAddress string) string {
	ip := net.ParseIP(listenAddress)
	if ip == nil || ip.IsLoopback() || ip.IsUnspecified() {
		return "localhost"
	}
	return listenAddress
}
