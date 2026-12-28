// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

//go:build test_mcp_session_envtest

package controller

import (
	"context"
	"encoding/base64"
	"os"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/cert"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/event"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	aigv1a1 "github.com/envoyproxy/ai-gateway/api/v1alpha1"
	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

// Run against local API server and etcd binaries. No existing cluster is used.
func TestMCPSessionSourceLifecycle(t *testing.T) {
	require.NotEmpty(t, os.Getenv("GATEWAY_CRD_PATH"))
	env := &envtest.Environment{
		UseExistingCluster:    ptr.To(false),
		ErrorIfCRDPathMissing: true,
		CRDDirectoryPaths: []string{
			os.Getenv("GATEWAY_CRD_PATH"),
			"../../manifests/charts/ai-gateway-crds-helm/templates/aigateway.envoyproxy.io_mcproutes.yaml",
		},
	}
	// CRD admission can fail after the local API server and etcd start.
	t.Cleanup(func() { require.NoError(t, env.Stop()) })
	cfg, err := env.Start()
	require.NoError(t, err)
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{Scheme: Scheme, Metrics: metricsserver.Options{BindAddress: "0"}})
	require.NoError(t, err)
	c, err := client.New(cfg, client.Options{Scheme: Scheme})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	meta := func(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Name: name, Namespace: "default"} }
	gw := &gwapiv1.Gateway{ObjectMeta: meta("gw"), Spec: gwapiv1.GatewaySpec{
		GatewayClassName: "test",
		Listeners:        []gwapiv1.Listener{{Name: "http", Port: 80, Protocol: gwapiv1.HTTPProtocolType}},
	}}
	route := &aigv1b1.MCPRoute{ObjectMeta: meta("r"), Spec: aigv1b1.MCPRouteSpec{
		ProtocolTranslation: aigv1b1.MCPProtocolTranslationModernToLegacy,
		ParentRefs:          []gwapiv1.ParentReference{{Name: "gw"}}, BackendRefs: []aigv1b1.MCPRouteBackendRef{{
			ProtocolVersion:        "2025-11-25",
			BackendObjectReference: gwapiv1.BackendObjectReference{Name: "b", Port: ptr.To(int32(443))},
		}},
	}}
	svc := &corev1.Service{ObjectMeta: meta("b"), Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 443}}}}
	for _, obj := range []client.Object{gw, route, svc} {
		require.NoError(t, c.Create(ctx, obj))
	}
	t.Run("protocol translation admission and conversion", func(t *testing.T) {
		checkMCPTranslationAPI(t, c, route)
	})
	key := client.ObjectKeyFromObject(gw)
	contract := MCPSessionContract{
		ServerSPKI: base64.StdEncoding.EncodeToString(make([]byte, 32)),
		GatewayUID: gw.UID, GatewayGeneration: gw.Generation, Route: route.Name, RouteUID: route.UID, RouteGeneration: route.Generation,
		Service: svc.Name, ServiceUID: svc.UID, ServiceVersion: svc.ResourceVersion, SharedStore: true, TrustedLoopback: true,
		Domain: "test", EnforcedQuota: 4, RemoteTTLMillis: 60000,
	}
	makeRevision := func(name string) *corev1.Secret {
		data := map[string][]byte{}
		for _, purpose := range []string{"tls", "cleanup"} {
			crt, pem, genErr := cert.GenerateSelfSignedCertKey("localhost", nil, nil)
			require.NoError(t, genErr)
			data[purpose+".crt"], data[purpose+".key"] = crt, pem
		}
		data["ca.crt"] = data["tls.crt"]
		data["binding.json"], err = json.Marshal(contract)
		require.NoError(t, err)
		s := &corev1.Secret{ObjectMeta: meta(name), Immutable: ptr.To(true), Data: data}
		s.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(gw, gwapiv1.SchemeGroupVersion.WithKind("Gateway"))}
		require.NoError(t, c.Create(ctx, s))
		return s
	}
	one, two := makeRevision("first"), makeRevision("second")
	ref := func(s *corev1.Secret) []byte { return []byte(s.Name + "@" + string(s.UID)) }
	approval := &corev1.Secret{
		ObjectMeta: meta("approval"), Type: approvalType,
		Data: map[string][]byte{"gateway": []byte(key.String()), "revisions": ref(one)},
	}
	require.NoError(t, c.Create(ctx, approval))
	sources, err := ParseMCPSessionSources([]string{"default/gw=default/approval@" + string(approval.UID)}, nil)
	require.NoError(t, err)
	before, err := sources.Resolve(ctx, c, key)
	require.NoError(t, err)
	require.Empty(t, before)
	events := make(chan event.GenericEvent, 8)
	require.NoError(t, registerMCPSessionRefresh(mgr, sources, events, logr.Discard(), 250*time.Millisecond))
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	t.Cleanup(func() { cancel(); require.NoError(t, <-done) })

	kube := kubernetes.NewForConfigOrDie(cfg)
	gateway := newTestGatewayController(c, kube, logr.Discard(), "default", "img", "info", false, nil, true)
	gateway.sessionProfiles, gateway.sessionReader = sources, mgr.GetAPIReader()
	check := func(label, want string) {
		t.Helper()
		select {
		case e := <-events:
			require.Equal(t, key, client.ObjectKeyFromObject(e.Object))
			require.Equal(t, gw.Generation, e.Object.GetGeneration())
		case <-time.After(10 * time.Second):
			t.Fatalf("missing Gateway refresh at %s", label)
		}
		_, writeErr := gateway.reconcileFilterConfigSecret(ctx, "gw", "default", "default", nil,
			[]aigv1b1.MCPRoute{*route}, label, nil, nil)
		require.NoError(t, writeErr)
		out := requireFilterConfigFromBundle(t, kube, "default", "gw", "default")
		require.Len(t, out.MCPConfig.Routes, 1)
		got := out.MCPConfig.Routes[0]
		require.False(t, got.LegacyToModern)
		require.Equal(t, want != "", got.ModernToLegacy)
		require.Equal(t, want == "", got.ModernToLegacyUnavailable)
		require.Equal(t, "2025-11-25", got.DiscoveryProtocols["b"])
		require.Equal(t, want, got.SessionBindings["b"].Revision)
		wire, marshalErr := json.Marshal(out)
		require.NoError(t, marshalErr)
		require.NotContains(t, string(wire), "PRIVATE KEY")
		t.Logf("%s: gateway refresh and filter bundle verified", label)
	}
	check("initial", string(one.UID))
	approval.Data["revisions"] = ref(two)
	require.NoError(t, c.Update(ctx, approval))
	// The leader already approved the revision. Fail only the filter's
	// read, then let the normal poll drive repair without another edit.
	gateway.sessionReader = &failApprovalOnce{Reader: mgr.GetAPIReader()}
	check("filter-timeout", "")
	gateway.sessionReader = mgr.GetAPIReader()
	check("rotated", string(two.UID))

	// A different replica handles the extension call. Its retry must be
	// visible to EG without changing the approval or enqueuing the bundle.
	standby, err := ParseMCPSessionSources([]string{"default/gw=default/approval@" + string(approval.UID)}, nil)
	require.NoError(t, err)
	var snapshot gwapiv1.Gateway
	require.NoError(t, c.Get(ctx, key, &snapshot))
	stamp, previous := snapshot.Annotations[sessionStamp], snapshot.Annotations[sessionRetry]
	_, err = standby.ResolveForTranslation(ctx, &failApprovalOnce{Reader: c}, key)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	retries := &sessionTranslationRetries{standby, c, c, profileRefresh, logr.Discard()}
	require.False(t, retries.NeedLeaderElection())
	retries.retry(ctx)
	require.NoError(t, c.Get(ctx, key, &snapshot))
	require.Equal(t, stamp, snapshot.Annotations[sessionStamp])
	require.NotEqual(t, previous, snapshot.Annotations[sessionRetry])
	resolved, err := standby.ResolveForTranslation(ctx, c, key)
	require.NoError(t, err)
	require.Len(t, resolved, 1)
	require.Equal(t, string(two.UID), resolved[0].Binding.Revision)
	version := snapshot.ResourceVersion
	retries.retry(ctx)
	require.NoError(t, c.Get(ctx, key, &snapshot))
	require.Equal(t, version, snapshot.ResourceVersion)
	require.Empty(t, events)
	t.Log("standby retranslation recovered, stable state performed no write")
	require.NoError(t, c.Delete(ctx, two))
	recreated := makeRevision("second")
	require.NotEqual(t, two.UID, recreated.UID)
	check("recreated", "")
	approval.Data["revisions"] = ref(recreated)
	require.NoError(t, c.Update(ctx, approval))
	check("reapproved", string(recreated.UID))
	_, err = standby.ResolveForTranslation(ctx, &failApprovalOnce{Reader: c}, key)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	approval.Data["revisions"] = []byte{}
	require.NoError(t, c.Update(ctx, approval))
	check("withdrawn", "")
	retries.retry(ctx)
	require.NoError(t, c.Get(ctx, key, &snapshot))
	require.Equal(t, sessionWithdrawn, snapshot.Annotations[sessionStamp])
	require.NotContains(t, snapshot.Annotations, sessionRetry)
	resolved, err = standby.ResolveForTranslation(ctx, c, key)
	require.NoError(t, err)
	require.Empty(t, resolved)

	third := makeRevision("third")
	approval.Data["revisions"] = ref(third)
	require.NoError(t, c.Update(ctx, approval))
	check("resumed", string(third.UID))
	svc.Annotations = map[string]string{"test": "new-version"}
	require.NoError(t, c.Update(ctx, svc))
	check("stale-service", "")
	contract.ServiceVersion = svc.ResourceVersion
	fourth := makeRevision("fourth")
	approval.Data["revisions"] = ref(fourth)
	require.NoError(t, c.Update(ctx, approval))
	check("new-service-revision", string(fourth.UID))
	// An additional, partially approved route must not contribute a
	// destination or invalidate the stamp for the fully approved route.
	for _, name := range []string{"partial", "partial-auto"} {
		partial := route.DeepCopy()
		partial.ObjectMeta = meta(name)
		if name == "partial-auto" {
			partial.Spec.ProtocolTranslation = aigv1b1.MCPProtocolTranslationAuto
			partial.Spec.BackendRefs[0].ProtocolVersion = ""
		}
		second := partial.Spec.BackendRefs[0]
		second.Name = "missing"
		partial.Spec.BackendRefs = append(partial.Spec.BackendRefs, second)
		require.NoError(t, c.Create(ctx, partial))
		contract.Route, contract.RouteUID, contract.RouteGeneration = partial.Name, partial.UID, partial.Generation
		firstOnly := makeRevision(name + "-first")
		approval.Data["revisions"] = append(append(ref(fourth), '\n'), ref(firstOnly)...)
		require.NoError(t, c.Update(ctx, approval))
		for _, resolve := range []func(context.Context, client.Reader, client.ObjectKey) ([]MCPSessionDestination, error){
			sources.Resolve, standby.ResolveForTranslation,
		} {
			resolved, err = resolve(ctx, c, key)
			require.NoError(t, err)
			require.Len(t, resolved, 1)
			require.Equal(t, string(fourth.UID), resolved[0].Binding.Revision)
		}
		t.Log(name, "partial approvals suppressed in both projections, unrelated binding preserved")
	}
	// Grant GET only for the approved generation, including Auto. The
	// existing approval must stop working as soon as the setting changes.
	auto := route.DeepCopy()
	auto.ObjectMeta = meta("listen-auto")
	auto.Spec.ProtocolTranslation = aigv1b1.MCPProtocolTranslationAuto
	auto.Spec.BackendRefs[0].ProtocolVersion = ""
	auto.Spec.TranslationSubscriptions = true
	auto.Spec.SecurityPolicy = &aigv1b1.MCPRouteSecurityPolicy{OAuth: &aigv1b1.MCPRouteOAuth{Issuer: "https://id.example.org"}}
	require.NoError(t, c.Create(ctx, auto))
	contract.Route, contract.RouteUID, contract.RouteGeneration = auto.Name, auto.UID, auto.Generation
	resolveRevision := func(secret *corev1.Secret) (*MCPSessionDestination, error) {
		return resolveSessionDestination(ctx, c, gw, MCPSessionRef{Name: secret.Name, UID: secret.UID})
	}
	listen := makeRevision("listen")
	dest, err := resolveRevision(listen)
	require.NoError(t, err)
	require.True(t, dest.AllowListen)
	auto.Spec.TranslationSubscriptions = false
	require.NoError(t, c.Update(ctx, auto))
	_, err = resolveRevision(listen)
	require.ErrorContains(t, err, "stale MCP session route")
	contract.RouteGeneration = auto.Generation
	dest, err = resolveRevision(makeRevision("calls-only"))
	require.NoError(t, err)
	require.False(t, dest.AllowListen)

	require.NoError(t, c.Delete(ctx, approval))
	replacement := &corev1.Secret{ObjectMeta: meta("approval"), Type: approvalType, Data: approval.Data}
	require.NoError(t, c.Create(ctx, replacement))
	require.NotEqual(t, approval.UID, replacement.UID)
	check("replaced-approval", "")
}

type failApprovalOnce struct {
	client.Reader
	failed bool
}

func (r *failApprovalOnce) Get(ctx context.Context, key client.ObjectKey, obj client.Object, options ...client.GetOption) error {
	if key.Name == "approval" && !r.failed {
		r.failed = true
		return context.DeadlineExceeded
	}
	return r.Reader.Get(ctx, key, obj, options...)
}

func checkMCPTranslationAPI(t *testing.T, c client.Client, route *aigv1b1.MCPRoute) {
	ctx := t.Context()
	key := client.ObjectKeyFromObject(route)
	var alpha aigv1a1.MCPRoute
	require.NoError(t, c.Get(ctx, key, &alpha))
	require.Equal(t, aigv1a1.MCPProtocolTranslationModernToLegacy, alpha.Spec.ProtocolTranslation)
	require.Equal(t, "2025-11-25", alpha.Spec.BackendRefs[0].ProtocolVersion)
	alpha.ObjectMeta = metav1.ObjectMeta{Namespace: key.Namespace, Name: "other"}
	autoAlpha := alpha.DeepCopy()
	autoAlpha.Name = "automatic"
	autoAlpha.Spec.ProtocolTranslation = aigv1a1.MCPProtocolTranslationAuto
	autoAlpha.Spec.BackendRefs[0].ProtocolVersion = ""
	autoAlpha.Spec.TranslationCallbacks = true
	require.True(t, apierrors.IsInvalid(c.Create(ctx, autoAlpha, client.DryRunAll)))
	autoAlpha.Spec.TranslationCallbacks, autoAlpha.Spec.TranslationSubscriptions = false, true
	require.True(t, apierrors.IsInvalid(c.Create(ctx, autoAlpha, client.DryRunAll)))
	autoAlpha.Spec.TranslationCallbacks = true
	autoAlpha.Spec.SecurityPolicy = &aigv1a1.MCPRouteSecurityPolicy{OAuth: &aigv1a1.MCPRouteOAuth{Issuer: "https://id.example.org"}}
	require.NoError(t, c.Create(ctx, autoAlpha))
	var autoBeta aigv1b1.MCPRoute
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(autoAlpha), &autoBeta))
	require.Equal(t, aigv1b1.MCPProtocolTranslationAuto, autoBeta.Spec.ProtocolTranslation)
	require.Empty(t, autoBeta.Spec.BackendRefs[0].ProtocolVersion)
	require.True(t, autoBeta.Spec.TranslationCallbacks)
	require.True(t, autoBeta.Spec.TranslationSubscriptions)
	alpha.Spec.ProtocolTranslation = aigv1a1.MCPProtocolTranslationLegacyToModern
	require.True(t, apierrors.IsInvalid(c.Create(ctx, &alpha)))
	alpha.Spec.BackendRefs[0].ProtocolVersion = "2026-07-28"
	alpha.Spec.TranslationCallbacks = true
	require.True(t, apierrors.IsInvalid(c.Create(ctx, &alpha)))
	alpha.Spec.TranslationCallbacks = false
	alpha.Spec.TranslationSubscriptions = true
	require.True(t, apierrors.IsInvalid(c.Create(ctx, &alpha)))
	alpha.Spec.TranslationCallbacks = true
	alpha.Spec.SecurityPolicy = &aigv1a1.MCPRouteSecurityPolicy{OAuth: &aigv1a1.MCPRouteOAuth{Issuer: "https://id.example.org"}}
	require.NoError(t, c.Create(ctx, &alpha))
	var beta aigv1b1.MCPRoute
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(&alpha), &beta))
	require.Equal(t, aigv1b1.MCPProtocolTranslationLegacyToModern, beta.Spec.ProtocolTranslation)
	require.Equal(t, "2026-07-28", beta.Spec.BackendRefs[0].ProtocolVersion)
	require.True(t, beta.Spec.TranslationCallbacks)
	require.True(t, beta.Spec.TranslationSubscriptions)
	auto := beta.DeepCopy()
	auto.Spec.ProtocolTranslation = aigv1b1.MCPProtocolTranslationAuto
	auto.Spec.BackendRefs[0].ProtocolVersion = ""
	auto.Spec.TranslationSubscriptions = false
	require.NoError(t, c.Update(ctx, auto, client.DryRunAll))
	missingOAuth := auto.DeepCopy()
	missingOAuth.Spec.SecurityPolicy = nil
	require.True(t, apierrors.IsInvalid(c.Update(ctx, missingOAuth, client.DryRunAll)))
	auto.Spec.TranslationSubscriptions = true
	require.NoError(t, c.Update(ctx, auto, client.DryRunAll))
	auto.Spec.TranslationCallbacks = false
	require.NoError(t, c.Update(ctx, auto, client.DryRunAll))
	missingOAuth.Spec.TranslationCallbacks, missingOAuth.Spec.TranslationSubscriptions = false, true
	require.True(t, apierrors.IsInvalid(c.Update(ctx, missingOAuth, client.DryRunAll)))
	pinned := auto.DeepCopy()
	pinned.Spec.BackendRefs[0].ProtocolVersion = "2025-11-25"
	require.True(t, apierrors.IsInvalid(c.Update(ctx, pinned, client.DryRunAll)))
	auto.Spec.TranslationSubscriptions = false
	require.NoError(t, c.Update(ctx, auto, client.DryRunAll))
	auto.Spec.BackendRefs[0].Port = nil
	require.True(t, apierrors.IsInvalid(c.Update(ctx, auto, client.DryRunAll)))
	noDirection := beta.DeepCopy()
	noDirection.Spec.ProtocolTranslation = ""
	noDirection.Spec.BackendRefs[0].ProtocolVersion = ""
	require.True(t, apierrors.IsInvalid(c.Update(ctx, noDirection, client.DryRunAll)))
	beta.Spec.TranslationCallbacks = false
	beta.Spec.TranslationSubscriptions = false
	beta.Spec.SecurityPolicy = nil

	for _, tc := range []struct {
		direction aigv1b1.MCPProtocolTranslation
		version   string
		valid     bool
	}{
		{"", "", true},
		{"", "2025-06-18", false},
		{"Auto", "", true},
		{"Auto", "2025-11-25", false},
		{"Auto", "2026-07-28", false},
		{"Unknown", "", false},
		{"ModernToLegacy", "", false},
		{"ModernToLegacy", "2024-11-05", false},
		{"ModernToLegacy", "2026-07-28", false},
		{"ModernToLegacy", "2025-06-18", true},
		{"LegacyToModern", "2025-06-18", false},
		{"LegacyToModern", "", false},
	} {
		r := beta.DeepCopy()
		r.Spec.ProtocolTranslation = tc.direction
		r.Spec.BackendRefs[0].ProtocolVersion = tc.version
		err := c.Update(ctx, r, client.DryRunAll)
		if tc.valid {
			require.NoError(t, err)
		} else {
			require.True(t, apierrors.IsInvalid(err), "%+v: %v", tc, err)
		}
	}
	for _, mutate := range []func(*aigv1b1.MCPRouteBackendRef){
		func(b *aigv1b1.MCPRouteBackendRef) { b.Port = nil },
		func(b *aigv1b1.MCPRouteBackendRef) { b.Kind = ptr.To(gwapiv1.Kind("Backend")) },
		func(b *aigv1b1.MCPRouteBackendRef) { b.Group = ptr.To(gwapiv1.Group("example.org")) },
	} {
		r := route.DeepCopy()
		mutate(&r.Spec.BackendRefs[0])
		require.True(t, apierrors.IsInvalid(c.Update(ctx, r, client.DryRunAll)))
	}
	other := beta.Spec.BackendRefs[0]
	other.Name, other.ProtocolVersion = "legacy", "2025-11-25"
	beta.Spec.BackendRefs = append(beta.Spec.BackendRefs, other)
	require.True(t, apierrors.IsInvalid(c.Update(ctx, &beta, client.DryRunAll)))
	beta.Spec.ProtocolTranslation = aigv1b1.MCPProtocolTranslationModernToLegacy
	beta.Spec.BackendRefs[0].ProtocolVersion = "2025-06-18"
	require.NoError(t, c.Update(ctx, &beta, client.DryRunAll))
}
