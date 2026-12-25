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
		ParentRefs: []gwapiv1.ParentReference{{Name: "gw"}}, BackendRefs: []aigv1b1.MCPRouteBackendRef{{
			BackendObjectReference: gwapiv1.BackendObjectReference{Name: "b", Port: ptr.To(int32(443))},
		}},
	}}
	svc := &corev1.Service{ObjectMeta: meta("b"), Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 443}}}}
	for _, obj := range []client.Object{gw, route, svc} {
		require.NoError(t, c.Create(ctx, obj))
	}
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
		require.False(t, got.ModernToLegacy || got.LegacyToModern)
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
