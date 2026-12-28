// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package controller

import (
	"context"
	"errors"
	"slices"
	"testing"

	egv1a1 "github.com/envoyproxy/gateway/api/v1alpha1"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	fakekube "k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	internaltesting "github.com/envoyproxy/ai-gateway/internal/testing"
)

// Helper: fake client configured for MCP tests with status subresource enabled.
func requireNewFakeClientWithIndexesForMCP(t *testing.T) client.Client {
	builder := fake.NewClientBuilder().WithScheme(Scheme).
		WithStatusSubresource(&aigv1b1.MCPRoute{})
	err := ApplyIndexing(t.Context(), func(_ context.Context, obj client.Object, field string, extractValue client.IndexerFunc) error {
		builder = builder.WithIndex(obj, field, extractValue)
		return nil
	})
	require.NoError(t, err)
	return builder.Build()
}

func TestMCPRouteController_Reconcile(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexesForMCP(t)
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	c := NewMCPRouteController(fakeClient, fakekube.NewClientset(), ctrl.Log, eventCh.Ch)

	// Create target Gateway referenced by ParentRefs.
	err := fakeClient.Create(t.Context(), &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "mytarget", Namespace: "default"}})
	require.NoError(t, err)

	// Create MCPRoute with two backends and default path prefix.
	route := &aigv1b1.MCPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "myroute",
			Namespace: "default",
			Labels:    map[string]string{"l1": "v1"},
			Annotations: map[string]string{
				"a1": "v1",
			},
		},
		Spec: aigv1b1.MCPRouteSpec{
			ParentRefs: []gwapiv1.ParentReference{{Name: gwapiv1.ObjectName("mytarget")}},
			Headers:    []gwapiv1.HTTPHeaderMatch{{Name: "x-test-header", Value: "abc"}},
			Hostnames:  []gwapiv1.Hostname{"api.example.com", "*.example.net"},
			BackendRefs: []aigv1b1.MCPRouteBackendRef{
				{
					BackendObjectReference: gwapiv1.BackendObjectReference{
						Name:      "svc-a",
						Namespace: ptr.To(gwapiv1.Namespace("default")),
					},
				},
				{
					BackendObjectReference: gwapiv1.BackendObjectReference{
						Name:      "svc-b",
						Namespace: ptr.To(gwapiv1.Namespace("default")),
					},
				},
			},
		},
	}
	err = fakeClient.Create(t.Context(), route)
	require.NoError(t, err)

	// Reconcile should create/update an HTTPRoute and mark status accepted.
	_, err = c.Reconcile(t.Context(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "myroute"}})
	require.NoError(t, err)

	// Verify finalizer added.
	var current aigv1b1.MCPRoute
	err = fakeClient.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "myroute"}, &current)
	require.NoError(t, err)
	require.Contains(t, current.Finalizers, aiGatewayControllerFinalizer, "Finalizer should be added")

	// Verify generated HTTPRoutes.
	var mainHTTPRoute gwapiv1.HTTPRoute
	err = fakeClient.Get(t.Context(), client.ObjectKey{Name: internalapi.MCPMainHTTPRoutePrefix + "myroute", Namespace: "default"}, &mainHTTPRoute)
	require.NoError(t, err)
	require.Len(t, mainHTTPRoute.Spec.Rules, 1)

	// Verify the mcp-proxy rule.
	require.Equal(t, "/mcp", *mainHTTPRoute.Spec.Rules[0].Matches[0].Path.Value)
	require.Equal(t, route.Spec.Headers, mainHTTPRoute.Spec.Rules[0].Matches[0].Headers)
	require.Len(t, mainHTTPRoute.Spec.Rules[0].BackendRefs, 1)
	require.Equal(t, gwapiv1.ObjectName(internalapi.MCPProxyBackendName), mainHTTPRoute.Spec.Rules[0].BackendRefs[0].Name)

	// Verify the shared Backend exists in the MCPRoute namespace, has no controller owner (it is
	// shared across all MCPRoutes/Gateways in the namespace), and is tagged as managed by us.
	var sharedBackend egv1a1.Backend
	err = fakeClient.Get(t.Context(), client.ObjectKey{Name: internalapi.MCPProxyBackendName, Namespace: "default"}, &sharedBackend)
	require.NoError(t, err)
	require.Nil(t, metav1.GetControllerOf(&sharedBackend))
	require.Equal(t, managedByValue, sharedBackend.Labels[managedByLabel])

	// Since HTTPRouteRule name is experimental in Gateway API, and some vendors (e.g. GKE Gateway) do not
	// support it yet, we currently do not set the sectionName to avoid compatibility issues.
	// The jwt filter will be removed from backend routes in the extension server.
	// TODO: set the rule name and target the SecurityPolicy with jwt authn to the mcp-proxy rule only when the
	// HTTPRouteRule name is in stable channel.
	require.Nil(t, mainHTTPRoute.Spec.Rules[0].Name)

	// Labels/annotations propagated.
	require.Equal(t, "v1", mainHTTPRoute.Labels["l1"])
	require.Equal(t, "v1", mainHTTPRoute.Annotations["a1"])
	// ParentRefs copied to HTTPRoute.
	require.Equal(t, route.Spec.ParentRefs, mainHTTPRoute.Spec.ParentRefs)
	// Hostnames copied to HTTPRoute so the route lands in the per-host vhost.
	require.Equal(t, route.Spec.Hostnames, mainHTTPRoute.Spec.Hostnames)

	// Verify the two per-backend HTTPRoute created.
	for _, refName := range []gwapiv1.ObjectName{"svc-a", "svc-b"} {
		var httpRoute gwapiv1.HTTPRoute
		err = fakeClient.Get(t.Context(), client.ObjectKey{Name: mcpPerBackendRefHTTPRouteName(route.Name, refName), Namespace: "default"}, &httpRoute)
		require.NoError(t, err)
		require.Len(t, httpRoute.Spec.Rules, 1)
		rule := httpRoute.Spec.Rules[0]
		require.Equal(t, "/", *rule.Matches[0].Path.Value)
		require.Len(t, rule.BackendRefs, 1)
		require.Equal(t, refName, rule.BackendRefs[0].Name)
		headers := rule.Matches[0].Headers
		require.Len(t, headers, 2)
		require.Equal(t, internalapi.MCPBackendHeader, string(headers[0].Name))
		require.Equal(t, string(refName), headers[0].Value)
		require.Equal(t, internalapi.MCPRouteHeader, string(headers[1].Name))
		require.Equal(t, "default/myroute", headers[1].Value)
		// Labels/annotations propagated.
		require.Equal(t, "v1", httpRoute.Labels["l1"])
		require.Equal(t, "v1", httpRoute.Annotations["a1"])
		// ParentRefs copied to HTTPRoute.
		require.Equal(t, route.Spec.ParentRefs, httpRoute.Spec.ParentRefs)
		// Hostnames copied to HTTPRoute so the route lands in the per-host vhost.
		require.Equal(t, route.Spec.Hostnames, httpRoute.Spec.Hostnames)
	}

	// Let's update the route to remove one backend and change path.
	current.Spec.BackendRefs = current.Spec.BackendRefs[:1]
	current.Spec.Path = ptr.To("/custom/")
	err = fakeClient.Update(t.Context(), &current)
	require.NoError(t, err)

	_, err = c.Reconcile(t.Context(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "myroute"}})
	require.NoError(t, err)

	// Verify main HTTPRoute updated.
	err = fakeClient.Get(t.Context(), client.ObjectKey{Name: internalapi.MCPMainHTTPRoutePrefix + "myroute", Namespace: "default"}, &mainHTTPRoute)
	require.NoError(t, err)
	require.Len(t, mainHTTPRoute.Spec.Rules, 1)
	require.Equal(t, "/custom/", *mainHTTPRoute.Spec.Rules[0].Matches[0].Path.Value)
	require.Len(t, mainHTTPRoute.Spec.Rules[0].BackendRefs, 1)
	require.Equal(t, gwapiv1.ObjectName(internalapi.MCPProxyBackendName), mainHTTPRoute.Spec.Rules[0].BackendRefs[0].Name)

	// svc-a (still in BackendRefs) per-backend HTTPRoute should still exist.
	var keptRoute gwapiv1.HTTPRoute
	err = fakeClient.Get(t.Context(), client.ObjectKey{Name: mcpPerBackendRefHTTPRouteName(route.Name, "svc-a"), Namespace: "default"}, &keptRoute)
	require.NoError(t, err)

	// svc-b (removed from BackendRefs) per-backend HTTPRoute should have been deleted (orphan cleanup).
	var orphanedRoute gwapiv1.HTTPRoute
	err = fakeClient.Get(t.Context(), client.ObjectKey{Name: mcpPerBackendRefHTTPRouteName(route.Name, "svc-b"), Namespace: "default"}, &orphanedRoute)
	require.True(t, apierrors.IsNotFound(err), "orphaned per-backend HTTPRoute for svc-b should have been deleted")

	// The corresponding HTTPRouteFilter for svc-b should also have been deleted.
	var orphanedFilter egv1a1.HTTPRouteFilter
	filterName := mcpBackendRefFilterName(route, "svc-b")
	err = fakeClient.Get(t.Context(), client.ObjectKey{Name: filterName, Namespace: "default"}, &orphanedFilter)
	require.True(t, apierrors.IsNotFound(err), "orphaned HTTPRouteFilter for svc-b should have been deleted")

	// Delete flow shouldn't error, and deleting the last MCPRoute should clean up the shared Backend.
	err = fakeClient.Delete(t.Context(), &aigv1b1.MCPRoute{ObjectMeta: metav1.ObjectMeta{Name: "myroute", Namespace: "default"}})
	require.NoError(t, err)
	_, err = c.Reconcile(t.Context(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "myroute"}})
	require.NoError(t, err)

	err = fakeClient.Get(t.Context(), client.ObjectKey{Name: internalapi.MCPProxyBackendName, Namespace: "default"}, &sharedBackend)
	require.True(t, apierrors.IsNotFound(err), "shared MCP proxy Backend should be deleted after the last MCPRoute is removed")
}

// TestMCPRouteController_SharedBackendPerNamespace verifies that all MCPRoutes in a namespace —
// including one attached to multiple Gateways — share a single mcp-proxy Backend, and that the
// Backend is removed only once the last MCPRoute in the namespace is gone.
func TestMCPRouteController_SharedBackendPerNamespace(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexesForMCP(t)
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	c := NewMCPRouteController(fakeClient, fakekube.NewClientset(), ctrl.Log, eventCh.Ch)

	// Two Gateways in the same namespace.
	for _, gw := range []string{"gw1", "gw2"} {
		require.NoError(t, fakeClient.Create(t.Context(), &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: gw, Namespace: "default"}}))
	}

	newRoute := func(name string, parents ...gwapiv1.ObjectName) *aigv1b1.MCPRoute {
		refs := make([]gwapiv1.ParentReference, len(parents))
		for i, p := range parents {
			refs[i] = gwapiv1.ParentReference{Name: p}
		}
		return &aigv1b1.MCPRoute{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: aigv1b1.MCPRouteSpec{
				ParentRefs: refs,
				BackendRefs: []aigv1b1.MCPRouteBackendRef{{BackendObjectReference: gwapiv1.BackendObjectReference{
					Name: gwapiv1.ObjectName("svc-" + name), Namespace: ptr.To(gwapiv1.Namespace("default")),
				}}},
			},
		}
	}
	// r1 attaches to both Gateways; r2 attaches to one. Both live in the same namespace.
	r1, r2 := newRoute("r1", "gw1", "gw2"), newRoute("r2", "gw1")
	require.NoError(t, fakeClient.Create(t.Context(), r1))
	require.NoError(t, fakeClient.Create(t.Context(), r2))

	reconcile := func(name string) {
		_, err := c.Reconcile(t.Context(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: name}})
		require.NoError(t, err)
	}
	reconcile("r1")
	reconcile("r2")

	// Exactly one shared Backend for the namespace, owner-less and tagged as managed by us.
	var backends egv1a1.BackendList
	require.NoError(t, fakeClient.List(t.Context(), &backends, client.InNamespace("default")))
	require.Len(t, backends.Items, 1)
	require.Equal(t, internalapi.MCPProxyBackendName, backends.Items[0].Name)
	require.Nil(t, metav1.GetControllerOf(&backends.Items[0]))
	require.Equal(t, managedByValue, backends.Items[0].Labels[managedByLabel])

	// Both main HTTPRoutes reference the shared Backend.
	for _, name := range []string{"r1", "r2"} {
		var hr gwapiv1.HTTPRoute
		require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKey{Name: internalapi.MCPMainHTTPRoutePrefix + name, Namespace: "default"}, &hr))
		require.Equal(t, gwapiv1.ObjectName(internalapi.MCPProxyBackendName), hr.Spec.Rules[0].BackendRefs[0].Name)
	}

	// Deleting r1 must NOT remove the Backend, because r2 still uses it.
	require.NoError(t, fakeClient.Delete(t.Context(), r1))
	reconcile("r1")
	var backend egv1a1.Backend
	require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKey{Name: internalapi.MCPProxyBackendName, Namespace: "default"}, &backend))

	// Deleting r2 (the last MCPRoute) removes the shared Backend.
	require.NoError(t, fakeClient.Delete(t.Context(), r2))
	reconcile("r2")
	err := fakeClient.Get(t.Context(), client.ObjectKey{Name: internalapi.MCPProxyBackendName, Namespace: "default"}, &backend)
	require.True(t, apierrors.IsNotFound(err), "shared Backend should be deleted after the last MCPRoute in the namespace is removed")
}

// TestMCPRouteController_SharedBackend_PreservesUnmanagedBackend verifies that a Backend which
// happens to share the fixed name but was not created by us (no managed-by label) is neither
// modified on ensure nor deleted when the last MCPRoute in the namespace is removed.
func TestMCPRouteController_SharedBackend_PreservesUnmanagedBackend(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexesForMCP(t)
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	c := NewMCPRouteController(fakeClient, fakekube.NewClientset(), ctrl.Log, eventCh.Ch)

	require.NoError(t, fakeClient.Create(t.Context(), &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw1", Namespace: "default"}}))

	// A user-owned Backend with the same fixed name but WITHOUT our managed-by label.
	userBackend := &egv1a1.Backend{
		ObjectMeta: metav1.ObjectMeta{Name: internalapi.MCPProxyBackendName, Namespace: "default", Labels: map[string]string{"owner": "someone-else"}},
		Spec:       egv1a1.BackendSpec{Endpoints: []egv1a1.BackendEndpoint{{IP: &egv1a1.IPEndpoint{Address: "10.0.0.1", Port: 1234}}}},
	}
	require.NoError(t, fakeClient.Create(t.Context(), userBackend))

	route := &aigv1b1.MCPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "default"},
		Spec: aigv1b1.MCPRouteSpec{
			ParentRefs:  []gwapiv1.ParentReference{{Name: "gw1"}},
			BackendRefs: []aigv1b1.MCPRouteBackendRef{{BackendObjectReference: gwapiv1.BackendObjectReference{Name: "svc-a", Namespace: ptr.To(gwapiv1.Namespace("default"))}}},
		},
	}
	require.NoError(t, fakeClient.Create(t.Context(), route))

	reconcile := func(name string) {
		_, err := c.Reconcile(t.Context(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: name}})
		require.NoError(t, err)
	}
	reconcile("r1")

	// ensure must not have stamped our label onto the user's Backend nor changed its endpoint.
	var got egv1a1.Backend
	require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKey{Name: internalapi.MCPProxyBackendName, Namespace: "default"}, &got))
	require.NotEqual(t, managedByValue, got.Labels[managedByLabel])
	require.Equal(t, "10.0.0.1", got.Spec.Endpoints[0].IP.Address)

	// Deleting the last MCPRoute must NOT delete a Backend we do not own.
	require.NoError(t, fakeClient.Delete(t.Context(), route))
	reconcile("r1")
	require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKey{Name: internalapi.MCPProxyBackendName, Namespace: "default"}, &got),
		"user-owned Backend of the same name must be preserved")
}

// TestMCPRouteController_DeletesLegacyPerRouteBackend verifies the one-time migration: a legacy
// per-MCPRoute Backend ({ns}-{name}-mcp-proxy) owned by the route is removed on reconcile, and the
// shared per-namespace Backend is created in its place.
func TestMCPRouteController_DeletesLegacyPerRouteBackend(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexesForMCP(t)
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	c := NewMCPRouteController(fakeClient, fakekube.NewClientset(), ctrl.Log, eventCh.Ch)

	require.NoError(t, fakeClient.Create(t.Context(), &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw1", Namespace: "default"}}))

	route := &aigv1b1.MCPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "myroute", Namespace: "default", UID: "myroute-uid"},
		Spec: aigv1b1.MCPRouteSpec{
			ParentRefs:  []gwapiv1.ParentReference{{Name: "gw1"}},
			BackendRefs: []aigv1b1.MCPRouteBackendRef{{BackendObjectReference: gwapiv1.BackendObjectReference{Name: "svc-a", Namespace: ptr.To(gwapiv1.Namespace("default"))}}},
		},
	}
	require.NoError(t, fakeClient.Create(t.Context(), route))
	var created aigv1b1.MCPRoute
	require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKey{Name: "myroute", Namespace: "default"}, &created))

	// Legacy per-route Backend controller-owned by the MCPRoute (the pre-refactor scheme).
	legacyName := "default-myroute-mcp-proxy"
	legacy := &egv1a1.Backend{
		ObjectMeta: metav1.ObjectMeta{
			Name: legacyName, Namespace: "default",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "aigateway.envoyproxy.io/v1beta1", Kind: "MCPRoute",
				Name: "myroute", UID: created.UID, Controller: ptr.To(true),
			}},
		},
		Spec: egv1a1.BackendSpec{Endpoints: []egv1a1.BackendEndpoint{{IP: &egv1a1.IPEndpoint{Address: mcpProxyBackendDummyIP, Port: int32(internalapi.MCPProxyPort)}}}},
	}
	require.NoError(t, fakeClient.Create(t.Context(), legacy))

	_, err := c.Reconcile(t.Context(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "myroute"}})
	require.NoError(t, err)

	// Legacy Backend removed; shared Backend created and labeled.
	var gone egv1a1.Backend
	err = fakeClient.Get(t.Context(), client.ObjectKey{Name: legacyName, Namespace: "default"}, &gone)
	require.True(t, apierrors.IsNotFound(err), "legacy per-route Backend should be deleted on migration")
	var shared egv1a1.Backend
	require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKey{Name: internalapi.MCPProxyBackendName, Namespace: "default"}, &shared))
	require.Equal(t, managedByValue, shared.Labels[managedByLabel])
}

func Test_newHTTPRoute_MCP_PathAndBackendsAndMetadata(t *testing.T) {
	c := requireNewFakeClientWithIndexesForMCP(t)
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	ctrlr := NewMCPRouteController(c, nil, logr.Discard(), eventCh.Ch)

	httpRoute := &gwapiv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Name: "mcp-route", Namespace: "ns"}}
	mcpRoute := &aigv1b1.MCPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "mcp-route",
			Namespace:   "ns",
			Labels:      map[string]string{"k1": "v1"},
			Annotations: map[string]string{"ann1": "v1"},
		},
		Spec: aigv1b1.MCPRouteSpec{
			Path:       ptr.To("/custom/"),
			Headers:    []gwapiv1.HTTPHeaderMatch{{Name: "x-match", Value: "yes"}},
			ParentRefs: []gwapiv1.ParentReference{{Name: gwapiv1.ObjectName("gw")}},
		},
	}

	err := ctrlr.newMainHTTPRoute(httpRoute, mcpRoute, internalapi.MCPProxyBackendName)
	require.NoError(t, err)

	require.Len(t, httpRoute.Spec.Rules, 1)
	require.Equal(t, "/custom/", *httpRoute.Spec.Rules[0].Matches[0].Path.Value)
	require.Len(t, httpRoute.Spec.Rules[0].BackendRefs, 1)
	require.Equal(t, gwapiv1.ObjectName(internalapi.MCPProxyBackendName), httpRoute.Spec.Rules[0].BackendRefs[0].Name)

	// Metadata propagated.
	require.Equal(t, "v1", httpRoute.Labels["k1"])
	require.Equal(t, "v1", httpRoute.Annotations["ann1"])

	// ParentRefs copied over.
	require.Equal(t, mcpRoute.Spec.ParentRefs, httpRoute.Spec.ParentRefs)
}

func Test_newHTTPRoute_MCPOauth(t *testing.T) {
	c := requireNewFakeClientWithIndexesForMCP(t)
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	ctrlr := NewMCPRouteController(c, nil, logr.Discard(), eventCh.Ch)

	httpRoute := &gwapiv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Name: "mcp-route", Namespace: "ns"}}
	mcpRoute := &aigv1b1.MCPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "mcp-route", Namespace: "ns"},
		Spec: aigv1b1.MCPRouteSpec{
			SecurityPolicy: &aigv1b1.MCPRouteSecurityPolicy{OAuth: &aigv1b1.MCPRouteOAuth{}},
			Path:           ptr.To("/mcp"),
			Headers:        []gwapiv1.HTTPHeaderMatch{{Name: "x-match", Value: "yes"}},
			ParentRefs:     []gwapiv1.ParentReference{{Name: gwapiv1.ObjectName("gw")}},
			BackendRefs:    []aigv1b1.MCPRouteBackendRef{{}},
		},
	}

	err := ctrlr.newMainHTTPRoute(httpRoute, mcpRoute, internalapi.MCPProxyBackendName)
	require.NoError(t, err)

	require.Len(t, httpRoute.Spec.Rules, 4) // 3 default routes for oauth which begins from index 1.
	oauthRules := httpRoute.Spec.Rules[1:]
	require.Equal(t, "oauth-protected-resource-metadata", string(ptr.Deref(oauthRules[0].Name, "")))
	require.Equal(t, "oauth-authorization-server-metadata", string(ptr.Deref(oauthRules[1].Name, "")))
	require.Equal(t, "oauth-authorization-server-metadata-oidc", string(ptr.Deref(oauthRules[2].Name, "")))
	require.Equal(t, "/.well-known/oauth-protected-resource/mcp", ptr.Deref(oauthRules[0].Matches[0].Path.Value, ""))
	require.Equal(t, "/.well-known/oauth-authorization-server/mcp", ptr.Deref(oauthRules[1].Matches[0].Path.Value, ""))
	require.Equal(t, "/.well-known/openid-configuration/mcp", ptr.Deref(oauthRules[2].Matches[0].Path.Value, ""))
	for _, rule := range oauthRules {
		require.Equal(t, mcpRoute.Spec.Headers, rule.Matches[0].Headers)
	}

	// The protected resource metadata document is served by the MCP proxy rather than by a
	// static direct response, so that its "resource" identifier can name the scheme, authority
	// and path the client actually used. That means the rule forwards to the shared proxy
	// Backend and carries the route header the proxy resolves the OAuth config from.
	prmRule := oauthRules[0]
	require.Empty(t, prmRule.Filters[0].ExtensionRef)
	require.Len(t, prmRule.BackendRefs, 1)
	require.Equal(t, gwapiv1.ObjectName(internalapi.MCPProxyBackendName), prmRule.BackendRefs[0].Name)
	require.Equal(t, gwapiv1.Kind("Backend"), ptr.Deref(prmRule.BackendRefs[0].Kind, ""))
	require.Equal(t, gwapiv1.PortNumber(internalapi.MCPProxyPort), ptr.Deref(prmRule.BackendRefs[0].Port, 0))
	require.Equal(t, gwapiv1.HTTPRouteFilterRequestHeaderModifier, prmRule.Filters[0].Type)
	require.Equal(t, []gwapiv1.HTTPHeader{{
		Name:  internalapi.MCPRouteHeader,
		Value: mcpRouteHeaderValue(mcpRoute),
	}}, prmRule.Filters[0].RequestHeaderModifier.Set)

	// The authorization server metadata endpoints are issuer-derived, not host-derived, so
	// they keep being answered by a static direct response.
	for _, rule := range oauthRules[1:] {
		require.Empty(t, rule.BackendRefs)
		require.Equal(t, gwapiv1.HTTPRouteFilterExtensionRef, rule.Filters[0].Type)
	}
}

func Test_newHTTPRoute_MCPOauth_CustomPath(t *testing.T) {
	c := requireNewFakeClientWithIndexesForMCP(t)
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	ctrlr := NewMCPRouteController(c, nil, logr.Discard(), eventCh.Ch)

	httpRoute := &gwapiv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Name: "mcp-route", Namespace: "ns"}}
	mcpRoute := &aigv1b1.MCPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "mcp-route", Namespace: "ns"},
		Spec: aigv1b1.MCPRouteSpec{
			SecurityPolicy: &aigv1b1.MCPRouteSecurityPolicy{OAuth: &aigv1b1.MCPRouteOAuth{}},
			Path:           ptr.To("/tenant/mcp"),
			ParentRefs:     []gwapiv1.ParentReference{{Name: gwapiv1.ObjectName("gw")}},
			BackendRefs:    []aigv1b1.MCPRouteBackendRef{{}},
		},
	}
	require.NoError(t, ctrlr.newMainHTTPRoute(httpRoute, mcpRoute, internalapi.MCPProxyBackendName))

	// The well-known path the proxy serves must be the one the derived resource_metadata URL
	// points at, i.e. the well-known prefix followed by the route's serving path.
	require.Equal(t, "/.well-known/oauth-protected-resource/tenant/mcp",
		ptr.Deref(httpRoute.Spec.Rules[1].Matches[0].Path.Value, ""))
}

func Test_newHTTPRoute_MCP_Hostnames(t *testing.T) {
	c := requireNewFakeClientWithIndexesForMCP(t)
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	ctrlr := NewMCPRouteController(c, nil, logr.Discard(), eventCh.Ch)

	t.Run("set", func(t *testing.T) {
		httpRoute := &gwapiv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Name: "mcp-route", Namespace: "ns"}}
		mcpRoute := &aigv1b1.MCPRoute{
			ObjectMeta: metav1.ObjectMeta{Name: "mcp-route", Namespace: "ns"},
			Spec: aigv1b1.MCPRouteSpec{
				Path:       ptr.To("/mcp"),
				ParentRefs: []gwapiv1.ParentReference{{Name: gwapiv1.ObjectName("gw")}},
				Hostnames:  []gwapiv1.Hostname{"api.example.com", "*.example.net", "sub.example.com"},
			},
		}

		err := ctrlr.newMainHTTPRoute(httpRoute, mcpRoute, internalapi.MCPProxyBackendName)
		require.NoError(t, err)
		require.Equal(t, mcpRoute.Spec.Hostnames, httpRoute.Spec.Hostnames)
	})

	t.Run("not set", func(t *testing.T) {
		httpRoute := &gwapiv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Name: "mcp-route", Namespace: "ns"}}
		mcpRoute := &aigv1b1.MCPRoute{
			ObjectMeta: metav1.ObjectMeta{Name: "mcp-route", Namespace: "ns"},
			Spec: aigv1b1.MCPRouteSpec{
				Path:       ptr.To("/mcp"),
				ParentRefs: []gwapiv1.ParentReference{{Name: gwapiv1.ObjectName("gw")}},
			},
		}

		err := ctrlr.newMainHTTPRoute(httpRoute, mcpRoute, internalapi.MCPProxyBackendName)
		require.NoError(t, err)
		require.Empty(t, httpRoute.Spec.Hostnames)
	})
}

func TestMCPRouteController_updateMCPRouteStatus(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexesForMCP(t)
	ctrlr := &MCPRouteController{client: fakeClient, logger: logr.Discard()}

	r := &aigv1b1.MCPRoute{ObjectMeta: metav1.ObjectMeta{Name: "route1", Namespace: "default", Generation: 1}}
	err := fakeClient.Create(t.Context(), r)
	require.NoError(t, err)

	ctrlr.updateMCPRouteStatus(t.Context(), r, aigv1b1.ConditionTypeNotAccepted, "err")
	var updated aigv1b1.MCPRoute
	err = fakeClient.Get(t.Context(), client.ObjectKey{Name: "route1", Namespace: "default"}, &updated)
	require.NoError(t, err)
	require.Len(t, updated.Status.Conditions, 1)
	require.Equal(t, "err", updated.Status.Conditions[0].Message)
	require.Equal(t, aigv1b1.ConditionTypeNotAccepted, updated.Status.Conditions[0].Type)
	require.Equal(t, int64(1), updated.Status.Conditions[0].ObservedGeneration)

	ctrlr.updateMCPRouteStatus(t.Context(), &updated, aigv1b1.ConditionTypeAccepted, "ok")
	err = fakeClient.Get(t.Context(), client.ObjectKey{Name: "route1", Namespace: "default"}, &updated)
	require.NoError(t, err)
	require.Len(t, updated.Status.Conditions, 1)
	require.Equal(t, "ok", updated.Status.Conditions[0].Message)
	require.Equal(t, aigv1b1.ConditionTypeAccepted, updated.Status.Conditions[0].Type)
	require.Equal(t, int64(1), updated.Status.Conditions[0].ObservedGeneration)

	// The reconcile processed generation 1, and the spec is edited to generation 2 before the
	// status is written. The conditions describe generation 1, not the generation the status write
	// re-reads.
	processed := updated.DeepCopy()
	updated.Generation = 2
	require.NoError(t, fakeClient.Update(t.Context(), &updated))
	for _, conditionType := range []string{aigv1b1.ConditionTypeNotAccepted, aigv1b1.ConditionTypeAccepted} {
		ctrlr.updateMCPRouteStatus(t.Context(), processed.DeepCopy(), conditionType, "result")
		var current aigv1b1.MCPRoute
		require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(r), &current))
		require.Len(t, current.Status.Conditions, 1)
		require.Equal(t, conditionType, current.Status.Conditions[0].Type)
		require.Equal(t, int64(1), current.Status.Conditions[0].ObservedGeneration)
	}
}

func TestMCPRouteController_syncGateway_notFound(t *testing.T) { // coverage for not-found branch.
	fakeClient := requireNewFakeClientWithIndexesForMCP(t)
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	s := NewMCPRouteController(fakeClient, fakekube.NewClientset(), logr.Discard(), eventCh.Ch)
	err := s.syncGateway(context.Background(), "ns", "non-exist")
	require.Error(t, err)
	require.Contains(t, err.Error(), "not found")
}

func TestMCPRouteController_mcpRuleWithAPIKeyBackendSecurity(t *testing.T) {
	c := requireNewFakeClientWithIndexesForMCP(t)
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	kubeClient := fakekube.NewClientset(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "some-secret", Namespace: "default"},
		Data:       map[string][]byte{"apiKey": []byte("secretvalue")},
	})
	ctrlr := NewMCPRouteController(c, kubeClient, logr.Discard(), eventCh.Ch)

	tests := []struct {
		name string
		key  *aigv1b1.MCPBackendAPIKey
		// expCredentialValue is the expected value stored in the credential secret's InjectedCredentialKey key.
		// When set, the HTTPRouteFilter is expected to have credentialInjection configured
		// (secretRef, or inline with injectionPolicy IfNotPresent).
		expCredentialValue string
		// expCredentialHeader is the expected header for the credential injection filter (secretRef path).
		expCredentialHeader *string
		// expOverwrite is the expected HTTPCredentialInjectionFilter.overwrite value.
		// When nil and expCredentialValue is set, overwrite is expected to be true.
		expOverwrite *bool
		// expInlineHeader is the expected RequestHeaderModifier header/value (inline path).
		expInlineHeader *internalapi.Header
		// expFilterCount is the expected number of filters on the HTTPRouteRule.
		expFilterCount int
		refPath        *string
		expPath        string
	}{
		{
			name:            "inline API key default header",
			key:             &aigv1b1.MCPBackendAPIKey{Inline: ptr.To("inline-key")},
			expInlineHeader: &internalapi.Header{"Authorization", "Bearer inline-key"},
			expFilterCount:  3,
			expPath:         "/mcp",
		},
		{
			name:            "inline API key custom header",
			key:             &aigv1b1.MCPBackendAPIKey{Inline: ptr.To("inline-key"), Header: ptr.To("X-API-KEY")},
			expInlineHeader: &internalapi.Header{"X-API-KEY", "inline-key"},
			expFilterCount:  3,
			expPath:         "/mcp",
		},
		{
			name:            "inline API key injectionPolicy Always keeps RequestHeaderModifier",
			key:             &aigv1b1.MCPBackendAPIKey{Inline: ptr.To("inline-key"), InjectionPolicy: ptr.To(aigv1b1.MCPBackendAPIKeyInjectionAlways)},
			expInlineHeader: &internalapi.Header{"Authorization", "Bearer inline-key"},
			expFilterCount:  3,
			expPath:         "/mcp",
		},
		{
			name:            "inline API key injectionPolicy Always custom header",
			key:             &aigv1b1.MCPBackendAPIKey{Inline: ptr.To("inline-key"), Header: ptr.To("X-Api-Key"), InjectionPolicy: ptr.To(aigv1b1.MCPBackendAPIKeyInjectionAlways)},
			expInlineHeader: &internalapi.Header{"X-Api-Key", "inline-key"},
			expFilterCount:  3,
			expPath:         "/mcp",
		},
		{
			name:               "inline API key injectionPolicy IfNotPresent uses credentialInjection",
			key:                &aigv1b1.MCPBackendAPIKey{Inline: ptr.To("inline-key"), InjectionPolicy: ptr.To(aigv1b1.MCPBackendAPIKeyInjectionIfNotPresent)},
			expCredentialValue: "Bearer inline-key",
			expOverwrite:       ptr.To(false),
			expFilterCount:     2,
			expPath:            "/mcp",
		},
		{
			name:                "inline API key injectionPolicy IfNotPresent custom header",
			key:                 &aigv1b1.MCPBackendAPIKey{Inline: ptr.To("inline-key"), Header: ptr.To("X-API-KEY"), InjectionPolicy: ptr.To(aigv1b1.MCPBackendAPIKeyInjectionIfNotPresent)},
			expCredentialValue:  "inline-key",
			expCredentialHeader: ptr.To("X-API-KEY"),
			expOverwrite:        ptr.To(false),
			expFilterCount:      2,
			expPath:             "/mcp",
		},
		{
			name:               "secret ref API key default header",
			key:                &aigv1b1.MCPBackendAPIKey{SecretRef: &gwapiv1.SecretObjectReference{Name: "some-secret"}},
			expCredentialValue: "Bearer secretvalue",
			expFilterCount:     2,
			refPath:            ptr.To("/some/path"),
			expPath:            "/some/path",
		},
		{
			name:                "secret ref API key custom header",
			key:                 &aigv1b1.MCPBackendAPIKey{SecretRef: &gwapiv1.SecretObjectReference{Name: "some-secret"}, Header: ptr.To("X-Api-Key")},
			expCredentialValue:  "secretvalue",
			expCredentialHeader: ptr.To("X-Api-Key"),
			expFilterCount:      2,
			expPath:             "/mcp",
		},
		{
			name:                "secret ref API key injectionPolicy Always custom header",
			key:                 &aigv1b1.MCPBackendAPIKey{SecretRef: &gwapiv1.SecretObjectReference{Name: "some-secret"}, Header: ptr.To("X-GitHub-Token"), InjectionPolicy: ptr.To(aigv1b1.MCPBackendAPIKeyInjectionAlways)},
			expCredentialValue:  "secretvalue",
			expCredentialHeader: ptr.To("X-GitHub-Token"),
			expOverwrite:        ptr.To(true),
			expFilterCount:      2,
			expPath:             "/mcp",
		},
		{
			name:               "secret ref API key injectionPolicy IfNotPresent",
			key:                &aigv1b1.MCPBackendAPIKey{SecretRef: &gwapiv1.SecretObjectReference{Name: "some-secret"}, InjectionPolicy: ptr.To(aigv1b1.MCPBackendAPIKeyInjectionIfNotPresent)},
			expCredentialValue: "Bearer secretvalue",
			expOverwrite:       ptr.To(false),
			expFilterCount:     2,
			expPath:            "/mcp",
		},
		{
			name:                "secret ref API key injectionPolicy IfNotPresent custom header",
			key:                 &aigv1b1.MCPBackendAPIKey{SecretRef: &gwapiv1.SecretObjectReference{Name: "some-secret"}, Header: ptr.To("X-API-KEY"), InjectionPolicy: ptr.To(aigv1b1.MCPBackendAPIKeyInjectionIfNotPresent)},
			expCredentialValue:  "secretvalue",
			expCredentialHeader: ptr.To("X-API-KEY"),
			expOverwrite:        ptr.To(false),
			expFilterCount:      2,
			expPath:             "/mcp",
		},
		{
			name:           "query param API key",
			key:            &aigv1b1.MCPBackendAPIKey{Inline: ptr.To("inline-key"), QueryParam: ptr.To("api_key")},
			expFilterCount: 2,
			expPath:        "/mcp?api_key=inline-key",
		},
		{
			name:           "query param API key ignores injectionPolicy Always",
			key:            &aigv1b1.MCPBackendAPIKey{Inline: ptr.To("inline-key"), QueryParam: ptr.To("api_key"), InjectionPolicy: ptr.To(aigv1b1.MCPBackendAPIKeyInjectionAlways)},
			expFilterCount: 2,
			expPath:        "/mcp?api_key=inline-key",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mcpRoute := &aigv1b1.MCPRoute{ObjectMeta: metav1.ObjectMeta{Name: "route-a", Namespace: "default"}}
			httpRule, err := ctrlr.mcpBackendRefToHTTPRouteRule(t.Context(),
				mcpRoute,
				&aigv1b1.MCPRouteBackendRef{
					BackendObjectReference: gwapiv1.BackendObjectReference{
						Name:      "svc-a",
						Namespace: ptr.To(gwapiv1.Namespace("default")),
					},
					SecurityPolicy: &aigv1b1.MCPBackendSecurityPolicy{APIKey: tt.key},
					Path:           tt.refPath,
				}, mcpBackendHeaders(mcpRoute),
			)
			require.NoError(t, err)
			require.Len(t, httpRule.Matches, 1)
			require.Equal(t, "/", *httpRule.Matches[0].Path.Value)
			headers := httpRule.Matches[0].Headers
			require.Len(t, headers, 2)
			require.Equal(t, internalapi.MCPBackendHeader, string(headers[0].Name))
			require.Equal(t, "svc-a", headers[0].Value)
			require.Equal(t, internalapi.MCPRouteHeader, string(headers[1].Name))
			require.Contains(t, headers[1].Value, "route-a")

			require.Len(t, httpRule.Filters, tt.expFilterCount)

			// The first filter is always the EG extension ref filter for URL host rewrite.
			egFilter := httpRule.Filters[0]
			require.Equal(t, gwapiv1.HTTPRouteFilterExtensionRef, egFilter.Type)
			require.NotNil(t, egFilter.ExtensionRef)
			require.Equal(t, gwapiv1.Group("gateway.envoyproxy.io"), egFilter.ExtensionRef.Group)
			require.Equal(t, gwapiv1.Kind("HTTPRouteFilter"), egFilter.ExtensionRef.Kind)
			require.Contains(t, string(egFilter.ExtensionRef.Name), internalapi.MCPPerBackendHTTPRouteFilterPrefix)
			var httpFilter egv1a1.HTTPRouteFilter
			err = c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: string(egFilter.ExtensionRef.Name)}, &httpFilter)
			require.NoError(t, err)
			require.NotNil(t, httpFilter.Spec.URLRewrite)
			require.NotNil(t, httpFilter.Spec.URLRewrite.Hostname)
			require.Equal(t, egv1a1.BackendHTTPHostnameModifier, httpFilter.Spec.URLRewrite.Hostname.Type)

			switch {
			case tt.expCredentialValue != "":
				// SecretRef path: credentialInjection on HTTPRouteFilter, no RequestHeaderModifier.
				require.NotNil(t, httpFilter.Spec.CredentialInjection, "expected credentialInjection on the HTTPRouteFilter")
				credSecretName := string(httpFilter.Spec.CredentialInjection.Credential.ValueRef.Name)
				require.Equal(t, mcpCredentialSecretName(mcpRoute, "svc-a"), credSecretName)
				require.Equal(t, tt.expCredentialHeader, httpFilter.Spec.CredentialInjection.Header)
				require.Equal(t, ptr.Deref(tt.expOverwrite, true), *httpFilter.Spec.CredentialInjection.Overwrite)

				credSecret, getSecretErr := kubeClient.CoreV1().Secrets("default").Get(t.Context(), credSecretName, metav1.GetOptions{})
				require.NoError(t, getSecretErr)
				require.Equal(t, tt.expCredentialValue, string(credSecret.Data[egv1a1.InjectedCredentialKey]))

				// No plaintext should appear in any RequestHeaderModifier filter.
				for _, f := range httpRule.Filters {
					require.Nil(t, f.RequestHeaderModifier, "credentialInjection path must not use RequestHeaderModifier")
				}
			case tt.expInlineHeader != nil:
				// Inline path: RequestHeaderModifier, no credentialInjection, no credential Secret.
				require.Nil(t, httpFilter.Spec.CredentialInjection, "inline key should not use credentialInjection")

				reqHeaderFilter := httpRule.Filters[1]
				require.Equal(t, gwapiv1.HTTPRouteFilterRequestHeaderModifier, reqHeaderFilter.Type)
				require.NotNil(t, reqHeaderFilter.RequestHeaderModifier)
				found := false
				for _, set := range reqHeaderFilter.RequestHeaderModifier.Set {
					if set.Name == gwapiv1.HTTPHeaderName(tt.expInlineHeader.Key()) &&
						set.Value == tt.expInlineHeader.Value() {
						found = true
						break
					}
				}
				require.Truef(t, found, "expected header %v in %v", tt.expInlineHeader, reqHeaderFilter.RequestHeaderModifier.Set)

				// No credential Secret should be created for inline keys.
				credSecretName := mcpCredentialSecretName(mcpRoute, "svc-a")
				_, err = kubeClient.CoreV1().Secrets("default").Get(t.Context(), credSecretName, metav1.GetOptions{})
				require.True(t, apierrors.IsNotFound(err), "no credential secret should exist for inline API key")
			default:
				// Query param path: no credentialInjection, no RequestHeaderModifier.
				require.Nil(t, httpFilter.Spec.CredentialInjection, "expected no credentialInjection for query param case")
			}

			// The last filter is always the path rewrite filter.
			pathRewriteFilter := httpRule.Filters[len(httpRule.Filters)-1]
			require.Equal(t, gwapiv1.HTTPRouteFilterURLRewrite, pathRewriteFilter.Type)
			require.NotNil(t, pathRewriteFilter.URLRewrite)
			require.NotNil(t, pathRewriteFilter.URLRewrite.Path)
			require.Equal(t, gwapiv1.FullPathHTTPPathModifier, pathRewriteFilter.URLRewrite.Path.Type)
			require.Equal(t, tt.expPath, *pathRewriteFilter.URLRewrite.Path.ReplaceFullPath)
		})
	}
}

func TestMCPRouteController_staleCredentialSecretCleanup(t *testing.T) {
	c := requireNewFakeClientWithIndexesForMCP(t)
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	kubeClient := fakekube.NewClientset(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "api-secret", Namespace: "default"},
		Data:       map[string][]byte{"apiKey": []byte("my-secret-key")},
	})
	ctrlr := NewMCPRouteController(c, kubeClient, logr.Discard(), eventCh.Ch)

	mcpRoute := &aigv1b1.MCPRoute{ObjectMeta: metav1.ObjectMeta{Name: "route-cleanup", Namespace: "default"}}
	backendRef := &aigv1b1.MCPRouteBackendRef{
		BackendObjectReference: gwapiv1.BackendObjectReference{
			Name:      "svc-b",
			Namespace: ptr.To(gwapiv1.Namespace("default")),
		},
		SecurityPolicy: &aigv1b1.MCPBackendSecurityPolicy{
			APIKey: &aigv1b1.MCPBackendAPIKey{SecretRef: &gwapiv1.SecretObjectReference{Name: "api-secret"}},
		},
	}

	// Step 1: Create an HTTPRouteRule with secretRef-based credential injection.
	_, err := ctrlr.mcpBackendRefToHTTPRouteRule(t.Context(), mcpRoute, backendRef, mcpBackendHeaders(mcpRoute))
	require.NoError(t, err)

	// Verify the credential secret was created.
	credSecretName := mcpCredentialSecretName(mcpRoute, "svc-b")
	credSecret, err := kubeClient.CoreV1().Secrets("default").Get(t.Context(), credSecretName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "Bearer my-secret-key", string(credSecret.Data[egv1a1.InjectedCredentialKey]))

	// Step 2: Remove the security policy from the backend ref and reconcile again.
	backendRef.SecurityPolicy = nil
	_, err = ctrlr.mcpBackendRefToHTTPRouteRule(t.Context(), mcpRoute, backendRef, mcpBackendHeaders(mcpRoute))
	require.NoError(t, err)

	// Verify the stale credential secret was deleted.
	_, err = kubeClient.CoreV1().Secrets("default").Get(t.Context(), credSecretName, metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "expected credential secret to be deleted, but got: %v", err)

	// Step 3: Verify that calling again without a security policy is idempotent (no error on missing secret).
	backendRef.SecurityPolicy = nil
	_, err = ctrlr.mcpBackendRefToHTTPRouteRule(t.Context(), mcpRoute, backendRef, mcpBackendHeaders(mcpRoute))
	require.NoError(t, err)
}

func TestMCPRouteController_inlineAPIKeyIfNotPresentTransition(t *testing.T) {
	tests := []struct {
		name          string
		header        *string
		backendName   gwapiv1.ObjectName
		wantSecretVal string
		wantSetHeader gwapiv1.HTTPHeader
	}{
		{
			name:          "default Authorization header prefixes Bearer",
			backendName:   "svc-c",
			wantSecretVal: "Bearer inline-key",
			wantSetHeader: gwapiv1.HTTPHeader{Name: "Authorization", Value: "Bearer inline-key"},
		},
		{
			name:          "custom header injects the key verbatim",
			header:        ptr.To("X-Api-Key"),
			backendName:   "svc-d",
			wantSecretVal: "inline-key",
			wantSetHeader: gwapiv1.HTTPHeader{Name: "X-Api-Key", Value: "inline-key"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := requireNewFakeClientWithIndexesForMCP(t)
			eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
			kubeClient := fakekube.NewClientset()
			ctrlr := NewMCPRouteController(c, kubeClient, logr.Discard(), eventCh.Ch)

			mcpRoute := &aigv1b1.MCPRoute{ObjectMeta: metav1.ObjectMeta{Name: "route-inline-if-not-present", Namespace: "default"}}
			backendRef := &aigv1b1.MCPRouteBackendRef{
				BackendObjectReference: gwapiv1.BackendObjectReference{
					Name:      tt.backendName,
					Namespace: ptr.To(gwapiv1.Namespace("default")),
				},
				SecurityPolicy: &aigv1b1.MCPBackendSecurityPolicy{
					APIKey: &aigv1b1.MCPBackendAPIKey{Inline: ptr.To("inline-key"), Header: tt.header, InjectionPolicy: ptr.To(aigv1b1.MCPBackendAPIKeyInjectionIfNotPresent)},
				},
			}

			httpRule, err := ctrlr.mcpBackendRefToHTTPRouteRule(t.Context(), mcpRoute, backendRef, mcpBackendHeaders(mcpRoute))
			require.NoError(t, err)

			credSecretName := mcpCredentialSecretName(mcpRoute, tt.backendName)
			credSecret, err := kubeClient.CoreV1().Secrets("default").Get(t.Context(), credSecretName, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, tt.wantSecretVal, string(credSecret.Data[egv1a1.InjectedCredentialKey]))
			for _, f := range httpRule.Filters {
				require.Nil(t, f.RequestHeaderModifier, "injectionPolicy IfNotPresent inline keys must not use RequestHeaderModifier")
			}

			var httpFilter egv1a1.HTTPRouteFilter
			err = c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: mcpBackendRefFilterName(mcpRoute, tt.backendName)}, &httpFilter)
			require.NoError(t, err)
			require.NotNil(t, httpFilter.Spec.CredentialInjection)
			require.False(t, *httpFilter.Spec.CredentialInjection.Overwrite)
			require.Equal(t, tt.header, httpFilter.Spec.CredentialInjection.Header)

			backendRef.SecurityPolicy.APIKey.InjectionPolicy = ptr.To(aigv1b1.MCPBackendAPIKeyInjectionAlways)
			httpRule, err = ctrlr.mcpBackendRefToHTTPRouteRule(t.Context(), mcpRoute, backendRef, mcpBackendHeaders(mcpRoute))
			require.NoError(t, err)

			_, err = kubeClient.CoreV1().Secrets("default").Get(t.Context(), credSecretName, metav1.GetOptions{})
			require.True(t, apierrors.IsNotFound(err), "expected credential secret to be deleted after switching to injectionPolicy Always")

			found := false
			for _, f := range httpRule.Filters {
				if f.RequestHeaderModifier == nil {
					continue
				}
				for _, h := range f.RequestHeaderModifier.Set {
					if h.Name == tt.wantSetHeader.Name && h.Value == tt.wantSetHeader.Value {
						found = true
					}
				}
			}
			require.Truef(t, found, "injectionPolicy Always inline keys should use RequestHeaderModifier %v", tt.wantSetHeader)
		})
	}
}

func TestMCPRouteController_ensureMCPBackendRefHTTPFilter(t *testing.T) {
	c := requireNewFakeClientWithIndexesForMCP(t)
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	kubeClient := fakekube.NewClientset(
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "test-secret", Namespace: "default"},
			Data:       map[string][]byte{"apiKey": []byte("test-api-key")},
		},
	)
	ctrlr := NewMCPRouteController(c, kubeClient, logr.Discard(), eventCh.Ch)

	mcpRoute := &aigv1b1.MCPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "test-route", Namespace: "default", UID: "test-route-uid"},
	}
	err := c.Create(t.Context(), mcpRoute)
	require.NoError(t, err)

	filterName := mcpBackendRefFilterName(mcpRoute, "some-name")

	// ownedSecret returns a Secret controlled by the given MCPRoute.
	ownedSecret := func(name string, owner *aigv1b1.MCPRoute) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: "default",
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: aigv1b1.SchemeGroupVersion.String(), Kind: "MCPRoute",
					Name: owner.Name, UID: owner.UID, Controller: ptr.To(true),
				}},
			},
			Data: map[string][]byte{egv1a1.InjectedCredentialKey: []byte("managed")},
		}
	}

	t.Run("without credential injection", func(t *testing.T) {
		err = ctrlr.ensureMCPBackendRefHTTPFilter(t.Context(), filterName, mcpRoute, "", nil, true)
		require.NoError(t, err)

		var httpFilter egv1a1.HTTPRouteFilter
		err = c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: filterName}, &httpFilter)
		require.NoError(t, err)
		require.NotNil(t, httpFilter.Spec.URLRewrite)
		require.Nil(t, httpFilter.Spec.CredentialInjection)
	})

	t.Run("with credential injection", func(t *testing.T) {
		customHeader := "X-Custom-Key"
		err = ctrlr.ensureMCPBackendRefHTTPFilter(t.Context(), filterName, mcpRoute, "managed-ref-primary", &customHeader, true)
		require.NoError(t, err)

		var httpFilter egv1a1.HTTPRouteFilter
		err = c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: filterName}, &httpFilter)
		require.NoError(t, err)
		require.NotNil(t, httpFilter.Spec.URLRewrite)
		require.NotNil(t, httpFilter.Spec.CredentialInjection)
		require.Equal(t, &customHeader, httpFilter.Spec.CredentialInjection.Header)
		require.True(t, *httpFilter.Spec.CredentialInjection.Overwrite)
		require.Equal(t, gwapiv1.ObjectName("managed-ref-primary"), httpFilter.Spec.CredentialInjection.Credential.ValueRef.Name)
	})

	t.Run("with credential injection overwrite false", func(t *testing.T) {
		customHeader := "Authorization"
		err = ctrlr.ensureMCPBackendRefHTTPFilter(t.Context(), filterName, mcpRoute, "managed-ref-no-overwrite", &customHeader, false)
		require.NoError(t, err)

		var httpFilter egv1a1.HTTPRouteFilter
		err = c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: filterName}, &httpFilter)
		require.NoError(t, err)
		require.NotNil(t, httpFilter.Spec.CredentialInjection)
		require.Equal(t, &customHeader, httpFilter.Spec.CredentialInjection.Header)
		require.False(t, *httpFilter.Spec.CredentialInjection.Overwrite)
		require.Equal(t, gwapiv1.ObjectName("managed-ref-no-overwrite"), httpFilter.Spec.CredentialInjection.Credential.ValueRef.Name)
	})

	t.Run("with credential injection overwrite false custom header", func(t *testing.T) {
		customHeader := "X-Api-Key"
		err = ctrlr.ensureMCPBackendRefHTTPFilter(t.Context(), filterName, mcpRoute, "managed-ref-no-overwrite-custom", &customHeader, false)
		require.NoError(t, err)

		var httpFilter egv1a1.HTTPRouteFilter
		err = c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: filterName}, &httpFilter)
		require.NoError(t, err)
		require.NotNil(t, httpFilter.Spec.CredentialInjection)
		require.Equal(t, &customHeader, httpFilter.Spec.CredentialInjection.Header)
		require.False(t, *httpFilter.Spec.CredentialInjection.Overwrite)
		require.Equal(t, gwapiv1.ObjectName("managed-ref-no-overwrite-custom"), httpFilter.Spec.CredentialInjection.Credential.ValueRef.Name)
	})

	t.Run("deletes stale secret when transitioning away from credential injection", func(t *testing.T) {
		staleRefName := "stale-managed-ref"
		_, createErr := kubeClient.CoreV1().Secrets("default").Create(t.Context(), ownedSecret(staleRefName, mcpRoute), metav1.CreateOptions{})
		require.NoError(t, createErr)

		authorizationHeader := "Authorization"
		err = ctrlr.ensureMCPBackendRefHTTPFilter(t.Context(), filterName, mcpRoute, staleRefName, &authorizationHeader, true)
		require.NoError(t, err)

		err = ctrlr.ensureMCPBackendRefHTTPFilter(t.Context(), filterName, mcpRoute, "", nil, true)
		require.NoError(t, err)

		_, getErr := kubeClient.CoreV1().Secrets("default").Get(t.Context(), staleRefName, metav1.GetOptions{})
		require.True(t, apierrors.IsNotFound(getErr), "expected stale credential secret to be deleted")
	})

	t.Run("deletes old secret when rotating credential injection secret", func(t *testing.T) {
		oldRefName := "old-managed-ref"
		newRefName := "new-managed-ref"
		_, createErr := kubeClient.CoreV1().Secrets("default").Create(t.Context(), ownedSecret(oldRefName, mcpRoute), metav1.CreateOptions{})
		require.NoError(t, createErr)

		customHeader := "X-Custom-Key"
		err = ctrlr.ensureMCPBackendRefHTTPFilter(t.Context(), filterName, mcpRoute, oldRefName, &customHeader, true)
		require.NoError(t, err)

		err = ctrlr.ensureMCPBackendRefHTTPFilter(t.Context(), filterName, mcpRoute, newRefName, &customHeader, true)
		require.NoError(t, err)

		_, getErr := kubeClient.CoreV1().Secrets("default").Get(t.Context(), oldRefName, metav1.GetOptions{})
		require.True(t, apierrors.IsNotFound(getErr), "expected old credential secret to be deleted")
	})

	// The secret name in the existing filter is user-editable, so the controller must
	// never delete a Secret it does not control.
	t.Run("does not delete secrets not controlled by the MCPRoute", func(t *testing.T) {
		otherRoute := &aigv1b1.MCPRoute{ObjectMeta: metav1.ObjectMeta{Name: "other-route", Namespace: "default", UID: "other-route-uid"}}
		for _, tc := range []struct {
			name   string
			secret *corev1.Secret
		}{
			{
				name: "unowned secret",
				secret: &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "victim-unowned", Namespace: "default"},
					Data:       map[string][]byte{"tls.key": []byte("do-not-delete")},
				},
			},
			{name: "secret controlled by another MCPRoute", secret: ownedSecret("victim-other-route", otherRoute)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, createErr := kubeClient.CoreV1().Secrets("default").Create(t.Context(), tc.secret, metav1.CreateOptions{})
				require.NoError(t, createErr)

				for _, desired := range []string{"", "managed-ref-desired"} {
					// Simulate a user editing the controller-owned filter to point at the victim Secret.
					var httpFilter egv1a1.HTTPRouteFilter
					require.NoError(t, c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: filterName}, &httpFilter))
					httpFilter.Spec.CredentialInjection = &egv1a1.HTTPCredentialInjectionFilter{
						Credential: egv1a1.InjectedCredential{
							ValueRef: gwapiv1.SecretObjectReference{Name: gwapiv1.ObjectName(tc.secret.Name)},
						},
					}
					require.NoError(t, c.Update(t.Context(), &httpFilter))

					header := "Authorization"
					require.NoError(t, ctrlr.ensureMCPBackendRefHTTPFilter(t.Context(), filterName, mcpRoute, desired, &header, true))

					_, getErr := kubeClient.CoreV1().Secrets("default").Get(t.Context(), tc.secret.Name, metav1.GetOptions{})
					require.NoError(t, getErr, "secret not controlled by the MCPRoute must not be deleted")

					// The filter is still reconciled back to the desired state.
					require.NoError(t, c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: filterName}, &httpFilter))
					if desired == "" {
						require.Nil(t, httpFilter.Spec.CredentialInjection)
					} else {
						require.Equal(t, gwapiv1.ObjectName(desired), httpFilter.Spec.CredentialInjection.Credential.ValueRef.Name)
					}
				}
			})
		}
	})
}

func TestMCPRouteController_deleteOwnedCredentialSecret(t *testing.T) {
	mcpRoute := &aigv1b1.MCPRoute{ObjectMeta: metav1.ObjectMeta{Name: "route", Namespace: "default", UID: "route-uid"}}
	ownerRef := func(uid types.UID) []metav1.OwnerReference {
		return []metav1.OwnerReference{{
			APIVersion: aigv1b1.SchemeGroupVersion.String(), Kind: "MCPRoute",
			Name: "route", UID: uid, Controller: ptr.To(true),
		}}
	}
	tests := []struct {
		name        string
		secret      *corev1.Secret
		wantDeleted bool
	}{
		{name: "missing secret", secret: nil},
		{
			name:        "controlled by the MCPRoute",
			secret:      &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "s", Namespace: "default", OwnerReferences: ownerRef("route-uid")}},
			wantDeleted: true,
		},
		{
			name:   "no owner",
			secret: &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "s", Namespace: "default"}},
		},
		{
			name:   "same name different UID",
			secret: &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "s", Namespace: "default", OwnerReferences: ownerRef("stale-uid")}},
		},
		{
			name: "non-controller owner reference",
			secret: &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "s", Namespace: "default", OwnerReferences: []metav1.OwnerReference{{
				APIVersion: aigv1b1.SchemeGroupVersion.String(), Kind: "MCPRoute", Name: "route", UID: "route-uid",
			}}}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			kubeClient := fakekube.NewClientset()
			if tc.secret != nil {
				_, err := kubeClient.CoreV1().Secrets("default").Create(t.Context(), tc.secret, metav1.CreateOptions{})
				require.NoError(t, err)
			}
			ctrlr := NewMCPRouteController(requireNewFakeClientWithIndexesForMCP(t), kubeClient, logr.Discard(),
				internaltesting.NewControllerEventChan[*gwapiv1.Gateway]().Ch)
			require.NoError(t, ctrlr.deleteOwnedCredentialSecret(t.Context(), mcpRoute, "s"))

			_, err := kubeClient.CoreV1().Secrets("default").Get(t.Context(), "s", metav1.GetOptions{})
			switch {
			case tc.secret == nil, tc.wantDeleted:
				require.True(t, apierrors.IsNotFound(err), "expected secret to be absent, got: %v", err)
			default:
				require.NoError(t, err, "expected secret to be preserved")
			}
		})
	}
}

func TestMCPRouteController_credentialHelpers(t *testing.T) {
	c := requireNewFakeClientWithIndexesForMCP(t)
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	kubeClient := fakekube.NewClientset(
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "api-secret", Namespace: "default"},
			Data:       map[string][]byte{"apiKey": []byte("initial-key")},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "missing-api-key", Namespace: "default"},
			Data:       map[string][]byte{"other": []byte("value")},
		},
	)
	ctrlr := NewMCPRouteController(c, kubeClient, logr.Discard(), eventCh.Ch)

	mcpRoute := &aigv1b1.MCPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "test-route", Namespace: "default"},
	}
	err := c.Create(t.Context(), mcpRoute)
	require.NoError(t, err)

	t.Run("ensureCredentialSecret", func(t *testing.T) {
		secretRefKey := &aigv1b1.MCPBackendAPIKey{
			SecretRef: &gwapiv1.SecretObjectReference{Name: "api-secret"},
		}

		err = ctrlr.ensureCredentialSecret(t.Context(), "managed-ref-secret", mcpRoute, secretRefKey)
		require.NoError(t, err)

		credSecret, getErr := kubeClient.CoreV1().Secrets("default").Get(t.Context(), "managed-ref-secret", metav1.GetOptions{})
		require.NoError(t, getErr)
		require.Equal(t, "Bearer initial-key", string(credSecret.Data[egv1a1.InjectedCredentialKey]))

		_, updateErr := kubeClient.CoreV1().Secrets("default").Update(t.Context(), &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "api-secret", Namespace: "default"},
			Data:       map[string][]byte{"apiKey": []byte("rotated-key")},
		}, metav1.UpdateOptions{})
		require.NoError(t, updateErr)

		err = ctrlr.ensureCredentialSecret(t.Context(), "managed-ref-secret", mcpRoute, secretRefKey)
		require.NoError(t, err)

		credSecret, getErr = kubeClient.CoreV1().Secrets("default").Get(t.Context(), "managed-ref-secret", metav1.GetOptions{})
		require.NoError(t, getErr)
		require.Equal(t, "Bearer rotated-key", string(credSecret.Data[egv1a1.InjectedCredentialKey]))

		header := "X-API-Key"
		inlineKey := &aigv1b1.MCPBackendAPIKey{
			Inline: ptr.To("inline-key"),
			Header: &header,
		}
		err = ctrlr.ensureCredentialSecret(t.Context(), "managed-ref-inline", mcpRoute, inlineKey)
		require.NoError(t, err)

		credSecret, getErr = kubeClient.CoreV1().Secrets("default").Get(t.Context(), "managed-ref-inline", metav1.GetOptions{})
		require.NoError(t, getErr)
		require.Equal(t, "inline-key", string(credSecret.Data[egv1a1.InjectedCredentialKey]))

		customHeader := "X-GitHub-Token"
		secretRefCustomHeader := &aigv1b1.MCPBackendAPIKey{
			SecretRef: &gwapiv1.SecretObjectReference{Name: "api-secret"},
			Header:    &customHeader,
		}
		err = ctrlr.ensureCredentialSecret(t.Context(), "managed-ref-custom-header", mcpRoute, secretRefCustomHeader)
		require.NoError(t, err)

		credSecret, getErr = kubeClient.CoreV1().Secrets("default").Get(t.Context(), "managed-ref-custom-header", metav1.GetOptions{})
		require.NoError(t, getErr)
		require.Equal(t, "rotated-key", string(credSecret.Data[egv1a1.InjectedCredentialKey]))
	})

	t.Run("readAPIKey", func(t *testing.T) {
		tests := []struct {
			name      string
			keySpec   *aigv1b1.MCPBackendAPIKey
			wantKey   string
			wantError string
		}{
			{
				name:    "inline key",
				keySpec: &aigv1b1.MCPBackendAPIKey{Inline: ptr.To("inline-value")},
				wantKey: "inline-value",
			},
			{
				name:    "secretRef key",
				keySpec: &aigv1b1.MCPBackendAPIKey{SecretRef: &gwapiv1.SecretObjectReference{Name: "api-secret"}},
				wantKey: "rotated-key",
			},
			{
				name:      "missing apiKey in secret",
				keySpec:   &aigv1b1.MCPBackendAPIKey{SecretRef: &gwapiv1.SecretObjectReference{Name: "missing-api-key"}},
				wantError: "does not contain 'apiKey' key",
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				gotKey, readErr := ctrlr.readAPIKey(t.Context(), "default", tt.keySpec)
				if tt.wantError != "" {
					require.Error(t, readErr)
					require.Contains(t, readErr.Error(), tt.wantError)
					return
				}

				require.NoError(t, readErr)
				require.Equal(t, tt.wantKey, gotKey)
			})
		}
	})
}

func TestMCPRouteController_syncGateways_NamespaceCrossReference(t *testing.T) {
	c := requireNewFakeClientWithIndexesForMCP(t)
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()

	gateway1 := &gwapiv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "gateway1", Namespace: "default"},
	}
	gateway2 := &gwapiv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "gateway2", Namespace: "other-ns"},
	}

	err := c.Create(t.Context(), gateway1)
	require.NoError(t, err)
	err = c.Create(t.Context(), gateway2)
	require.NoError(t, err)

	ctrlr := NewMCPRouteController(c, fakekube.NewClientset(), logr.Discard(), eventCh.Ch)

	mcpRoute := &aigv1b1.MCPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "test-route", Namespace: "default"},
		Spec: aigv1b1.MCPRouteSpec{
			ParentRefs: []gwapiv1.ParentReference{
				{Name: gwapiv1.ObjectName("gateway1"), Namespace: ptr.To(gwapiv1.Namespace("default"))},
				{Name: gwapiv1.ObjectName("gateway2"), Namespace: ptr.To(gwapiv1.Namespace("other-ns"))},
			},
		},
	}
	err = ctrlr.syncGateways(t.Context(), mcpRoute)
	require.NoError(t, err)

	// Verify that events were sent for both gateways.
	// We should receive 2 events (one for each parent reference).
	gateways := eventCh.RequireItemsEventually(t, 2)
	require.Len(t, gateways, 2)

	require.Equal(t, "gateway1", gateways[0].Name)
	require.Equal(t, "default", gateways[0].Namespace)
	require.Equal(t, "gateway2", gateways[1].Name)
	require.Equal(t, "other-ns", gateways[1].Namespace)
}

func TestMCPRouteController_Reconcile_GatewayNotFound(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexesForMCP(t)
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	c := NewMCPRouteController(fakeClient, fakekube.NewClientset(), ctrl.Log, eventCh.Ch)

	// Create MCPRoute referencing a non-existent gateway.
	route := &aigv1b1.MCPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "broken-route",
			Namespace: "default",
		},
		Spec: aigv1b1.MCPRouteSpec{
			ParentRefs: []gwapiv1.ParentReference{{Name: gwapiv1.ObjectName("non-existent")}},
			BackendRefs: []aigv1b1.MCPRouteBackendRef{
				{
					BackendObjectReference: gwapiv1.BackendObjectReference{
						Name:      "svc-a",
						Namespace: ptr.To(gwapiv1.Namespace("default")),
					},
				},
			},
		},
	}
	err := fakeClient.Create(t.Context(), route)
	require.NoError(t, err)

	// Reconcile should fail and mark status as NotAccepted.
	_, err = c.Reconcile(t.Context(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "broken-route"}})
	require.Error(t, err)
	require.Contains(t, err.Error(), "non-existent")

	// Verify the MCPRoute status is NotAccepted.
	var current aigv1b1.MCPRoute
	err = fakeClient.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "broken-route"}, &current)
	require.NoError(t, err)
	require.Len(t, current.Status.Conditions, 1)
	require.Equal(t, aigv1b1.ConditionTypeNotAccepted, current.Status.Conditions[0].Type)
	require.Contains(t, current.Status.Conditions[0].Message, "not found")

	// create the gateway now so that the reconcile succeeds.
	err = fakeClient.Create(t.Context(), &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "non-existent", Namespace: "default"}})
	require.NoError(t, err)

	// Reconcile should succeed.
	_, err = c.Reconcile(t.Context(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "broken-route"}})
	require.NoError(t, err)

	// Verify the MCPRoute status is Accepted.
	err = fakeClient.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "broken-route"}, &current)
	require.NoError(t, err)
	require.Len(t, current.Status.Conditions, 1)
	require.Equal(t, aigv1b1.ConditionTypeAccepted, current.Status.Conditions[0].Type)
	require.Contains(t, current.Status.Conditions[0].Message, "reconciled successfully")
}

func TestMCPRouteController_Reconcile_DeletionWithMissingGateway(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexesForMCP(t)
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	c := NewMCPRouteController(fakeClient, fakekube.NewClientset(), ctrl.Log, eventCh.Ch)

	// Create the gateway first so that the initial reconcile succeeds.
	err := fakeClient.Create(t.Context(), &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "temp-gw", Namespace: "default"}})
	require.NoError(t, err)

	route := &aigv1b1.MCPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "route-to-delete",
			Namespace: "default",
		},
		Spec: aigv1b1.MCPRouteSpec{
			ParentRefs: []gwapiv1.ParentReference{{Name: gwapiv1.ObjectName("temp-gw")}},
			BackendRefs: []aigv1b1.MCPRouteBackendRef{
				{
					BackendObjectReference: gwapiv1.BackendObjectReference{
						Name:      "svc-a",
						Namespace: ptr.To(gwapiv1.Namespace("default")),
					},
				},
			},
		},
	}
	err = fakeClient.Create(t.Context(), route)
	require.NoError(t, err)

	// Initial reconcile to add the finalizer.
	_, err = c.Reconcile(t.Context(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "route-to-delete"}})
	require.NoError(t, err)

	// Verify finalizer is present.
	var current aigv1b1.MCPRoute
	err = fakeClient.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "route-to-delete"}, &current)
	require.NoError(t, err)
	require.Contains(t, current.Finalizers, aiGatewayControllerFinalizer)

	// Now delete the gateway (simulating it being removed before the MCPRoute).
	err = fakeClient.Delete(t.Context(), &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "temp-gw", Namespace: "default"}})
	require.NoError(t, err)

	// Delete the MCPRoute.
	err = fakeClient.Delete(t.Context(), &current)
	require.NoError(t, err)

	// Reconcile the deletion — should succeed even though the gateway is gone.
	_, err = c.Reconcile(t.Context(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "route-to-delete"}})
	require.NoError(t, err)

	// Verify the MCPRoute finalizer has been removed (object should be gone or have no finalizer).
	err = fakeClient.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "route-to-delete"}, &current)
	if err == nil {
		require.NotContains(t, current.Finalizers, aiGatewayControllerFinalizer)
	} else {
		require.True(t, apierrors.IsNotFound(err))
	}
}

func TestValidatePerBackendPrefixMode(t *testing.T) {
	always := aigv1b1.MCPRoutePrefixModeAlways
	never := aigv1b1.MCPRoutePrefixModeNever

	backendRef := func(name string, prefixMode *aigv1b1.MCPRoutePrefixMode, include ...string) aigv1b1.MCPRouteBackendRef {
		ref := aigv1b1.MCPRouteBackendRef{
			BackendObjectReference: gwapiv1.BackendObjectReference{Name: gwapiv1.ObjectName(name)},
			PrefixMode:             prefixMode,
		}
		if len(include) > 0 {
			ref.ToolSelector = &aigv1b1.MCPToolFilter{Include: include}
		}
		return ref
	}

	backendRefWithPrompts := func(name string, prefixMode *aigv1b1.MCPRoutePrefixMode, toolInclude, promptInclude []string) aigv1b1.MCPRouteBackendRef {
		ref := backendRef(name, prefixMode, toolInclude...)
		ref.PromptSelector = &aigv1b1.MCPPromptFilter{Include: promptInclude}
		return ref
	}

	tests := []struct {
		name        string
		routeMode   *aigv1b1.MCPRoutePrefixMode
		backendRefs []aigv1b1.MCPRouteBackendRef
		wantErr     string // empty means no error expected
	}{
		{
			name:        "no prefixMode anywhere defaults to Always: no validation required",
			routeMode:   nil,
			backendRefs: []aigv1b1.MCPRouteBackendRef{backendRef("a", nil), backendRef("b", nil)},
		},
		{
			name:        "per-backend Never without toolSelector.include: rejected",
			routeMode:   nil,
			backendRefs: []aigv1b1.MCPRouteBackendRef{backendRef("a", &never)},
			wantErr:     `prefixMode Never requires backend "a" to explicitly enumerate its tools via toolSelector.include`,
		},
		{
			name:      "per-backend Never with unique tools: accepted",
			routeMode: nil,
			backendRefs: []aigv1b1.MCPRouteBackendRef{
				backendRef("a", &never, "search"),
				backendRef("b", &never, "list"),
			},
		},
		{
			name:      "per-backend Never with colliding tools: rejected",
			routeMode: nil,
			backendRefs: []aigv1b1.MCPRouteBackendRef{
				backendRef("a", &never, "search"),
				backendRef("b", &never, "search"),
			},
			wantErr: `prefixMode Never requires tool names to be unique across backends, but "search" is declared by both "a" and "b"`,
		},
		{
			// Route-level PrefixMode=Never must fall back onto backends that don't set their
			// own PrefixMode, mirroring effectivePrefixMode's runtime resolution. Without this,
			// a route-level Never route with no per-backend override would bypass validation
			// entirely, even though every backend behaves as Never at request time.
			name:        "route-level Never inherited by backend without own PrefixMode: still requires toolSelector.include",
			routeMode:   &never,
			backendRefs: []aigv1b1.MCPRouteBackendRef{backendRef("a", nil)},
			wantErr:     `prefixMode Never requires backend "a" to explicitly enumerate its tools via toolSelector.include`,
		},
		{
			name:      "route-level Never inherited by two backends with colliding tools: rejected",
			routeMode: &never,
			backendRefs: []aigv1b1.MCPRouteBackendRef{
				backendRef("a", nil, "search"),
				backendRef("b", nil, "search"),
			},
			wantErr: `prefixMode Never requires tool names to be unique across backends, but "search" is declared by both "a" and "b"`,
		},
		{
			name:      "route-level Never inherited by backends with unique tools: accepted",
			routeMode: &never,
			backendRefs: []aigv1b1.MCPRouteBackendRef{
				backendRef("a", nil, "search"),
				backendRef("b", nil, "list"),
			},
		},
		{
			// Per-backend PrefixMode takes precedence over the route-level default, so a
			// backend explicitly opting back into Always is exempt from the Never validation
			// even though the route default is Never.
			name:      "per-backend Always overrides route-level Never: exempt from validation",
			routeMode: &never,
			backendRefs: []aigv1b1.MCPRouteBackendRef{
				backendRef("a", &always), // no toolSelector.include, would fail if treated as Never.
			},
		},
		{
			name:      "route-level Always (explicit) with no per-backend override: no validation required",
			routeMode: &always,
			backendRefs: []aigv1b1.MCPRouteBackendRef{
				backendRef("a", nil),
			},
		},
		{
			// promptSelector is opt-in: a Never-mode backend that only declares toolSelector
			// (no promptSelector) is still accepted, because it just means the backend's
			// prompts stay prefixed (see mcpproxy.mergePromptsList) rather than being rejected.
			name:      "per-backend Never with tools but no promptSelector: accepted",
			routeMode: nil,
			backendRefs: []aigv1b1.MCPRouteBackendRef{
				backendRef("a", &never, "search"),
			},
		},
		{
			name:      "per-backend Never with unique promptSelector.include across backends: accepted",
			routeMode: nil,
			backendRefs: []aigv1b1.MCPRouteBackendRef{
				backendRefWithPrompts("a", &never, []string{"search"}, []string{"greeting"}),
				backendRefWithPrompts("b", &never, []string{"list"}, []string{"farewell"}),
			},
		},
		{
			name:      "per-backend Never with colliding promptSelector.include: rejected",
			routeMode: nil,
			backendRefs: []aigv1b1.MCPRouteBackendRef{
				backendRefWithPrompts("a", &never, []string{"search"}, []string{"greeting"}),
				backendRefWithPrompts("b", &never, []string{"list"}, []string{"greeting"}),
			},
			wantErr: `prefixMode Never requires prompt names to be unique across backends, but "greeting" is declared by both "a" and "b"`,
		},
		{
			// Tool and prompt names live in separate namespaces (tools/call vs prompts/get), so
			// the same literal name declared as a tool by one backend and a prompt by another
			// must not be treated as a collision.
			name:      "per-backend Never with same name as tool on one backend and prompt on another: accepted",
			routeMode: nil,
			backendRefs: []aigv1b1.MCPRouteBackendRef{
				backendRef("a", &never, "shared-name"),
				backendRefWithPrompts("b", &never, []string{"list"}, []string{"shared-name"}),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			route := &aigv1b1.MCPRoute{
				Spec: aigv1b1.MCPRouteSpec{
					PrefixMode:  tt.routeMode,
					BackendRefs: tt.backendRefs,
				},
			}
			err := validatePerBackendPrefixMode(route)
			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.wantErr)
			}
		})
	}
}

// TestMCPRouteController_Reconcile_SecurityPolicyBeforeHTTPRoute pins the order in which the controller
// writes the objects of an MCPRoute with client authentication: the SecurityPolicy that enforces it,
// and the OAuth metadata filters the main HTTPRoute references, before the main HTTPRoute. The data
// plane trusts bearer tokens on the strength of that policy, so a route must never be reachable
// without it: not when a later step of the reconcile fails, and not at all when the policy itself
// cannot be written.
func TestMCPRouteController_Reconcile_SecurityPolicyBeforeHTTPRoute(t *testing.T) {
	server := setupOAuthTestServer()
	defer server.Close()
	oauth := func(issuer string, jwks *aigv1b1.JWKS) *aigv1b1.MCPRouteSecurityPolicy {
		return &aigv1b1.MCPRouteSecurityPolicy{OAuth: &aigv1b1.MCPRouteOAuth{
			Issuer:    issuer,
			Audiences: []string{"test-audience"},
			JWKS:      jwks,
			ProtectedResourceMetadata: aigv1b1.ProtectedResourceMetadata{
				Resource:        "https://api.example.com/mcp",
				ScopesSupported: []string{"admin"},
			},
		}}
	}
	remoteJWKS := &aigv1b1.JWKS{RemoteJWKS: &egv1a1.RemoteJWKS{URI: server.URL + "/.well-known/jwks.json"}}
	backend := func(name string, secretName string) aigv1b1.MCPRouteBackendRef {
		ref := aigv1b1.MCPRouteBackendRef{BackendObjectReference: gwapiv1.BackendObjectReference{Name: gwapiv1.ObjectName(name), Namespace: ptr.To(gwapiv1.Namespace("default"))}}
		if secretName != "" {
			ref.SecurityPolicy = &aigv1b1.MCPBackendSecurityPolicy{APIKey: &aigv1b1.MCPBackendAPIKey{SecretRef: &gwapiv1.SecretObjectReference{Name: gwapiv1.ObjectName(secretName)}}}
		}
		return ref
	}
	newRoute := func(policy *aigv1b1.MCPRouteSecurityPolicy, backends ...aigv1b1.MCPRouteBackendRef) *aigv1b1.MCPRoute {
		return &aigv1b1.MCPRoute{
			ObjectMeta: metav1.ObjectMeta{Name: "route-a", Namespace: "default"},
			Spec:       aigv1b1.MCPRouteSpec{ParentRefs: []gwapiv1.ParentReference{{Name: "gw"}}, BackendRefs: backends, SecurityPolicy: policy},
		}
	}
	const (
		securityPolicyName = internalapi.MCPGeneratedResourceCommonPrefix + "route-a"
		mainHTTPRouteName  = internalapi.MCPMainHTTPRoutePrefix + "route-a"
	)
	// reconcileOnce reconciles route once and returns the number of Gateway sync events sent and the error.
	reconcileOnce := func(t *testing.T, c client.Client, route *aigv1b1.MCPRoute) (int, error) {
		t.Helper()
		require.NoError(t, c.Create(t.Context(), &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "default"}}))
		require.NoError(t, c.Create(t.Context(), route))
		eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
		ctrlr := NewMCPRouteController(c, fakekube.NewClientset(), logr.Discard(), eventCh.Ch)
		_, err := ctrlr.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(route)})
		return len(eventCh.Ch), err
	}
	requireExists := func(t *testing.T, c client.Client, obj client.Object, name string, exists bool) {
		t.Helper()
		err := c.Get(t.Context(), client.ObjectKey{Name: name, Namespace: "default"}, obj)
		if exists {
			require.NoErrorf(t, err, "%T %s must exist", obj, name)
		} else {
			require.Truef(t, apierrors.IsNotFound(err), "%T %s must not exist: %v", obj, name, err)
		}
	}

	t.Run("policy and OAuth filters are created before the main HTTPRoute", func(t *testing.T) {
		var created []string
		builder := fake.NewClientBuilder().WithScheme(Scheme).
			WithStatusSubresource(&aigv1b1.MCPRoute{}).
			WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					switch obj.(type) {
					case *egv1a1.SecurityPolicy:
						created = append(created, "SecurityPolicy/"+obj.GetName())
					case *egv1a1.HTTPRouteFilter:
						created = append(created, "HTTPRouteFilter/"+obj.GetName())
					case *egv1a1.BackendTrafficPolicy:
						created = append(created, "BackendTrafficPolicy/"+obj.GetName())
					case *gwapiv1.HTTPRoute:
						created = append(created, "HTTPRoute/"+obj.GetName())
					}
					return c.Create(ctx, obj, opts...)
				},
			})
		require.NoError(t, ApplyIndexing(t.Context(), func(_ context.Context, obj client.Object, field string, extractValue client.IndexerFunc) error {
			builder = builder.WithIndex(obj, field, extractValue)
			return nil
		}))
		c := builder.Build()
		gatewaySyncs, err := reconcileOnce(t, c, newRoute(oauth(server.URL, remoteJWKS), backend("svc-ok", "")))
		require.NoError(t, err)
		require.Equal(t, 1, gatewaySyncs)

		mainRoute := slices.Index(created, "HTTPRoute/"+mainHTTPRouteName)
		require.GreaterOrEqual(t, mainRoute, 0, "created: %v", created)
		for _, before := range []string{
			"SecurityPolicy/" + securityPolicyName,
			"BackendTrafficPolicy/" + oauthProtectedResourceMetadataName("route-a"),
			"HTTPRouteFilter/" + oauthAuthServerMetadataFilterName("route-a"),
		} {
			i := slices.Index(created, before)
			require.GreaterOrEqual(t, i, 0, "%s was not created; created: %v", before, created)
			require.Less(t, i, mainRoute, "%s must be created before the main HTTPRoute; created: %v", before, created)
		}
	})

	t.Run("apiKeyAuth and extAuth policies are created before the main HTTPRoute", func(t *testing.T) {
		// The SecurityPolicy carries every kind of client authentication the route declares, not only OAuth, so
		// the order must hold for apiKeyAuth and extAuth as well, and a failing backend must leave those routes
		// protected too.
		for name, policy := range map[string]*aigv1b1.MCPRouteSecurityPolicy{
			"apiKeyAuth": {APIKeyAuth: &egv1a1.APIKeyAuth{
				CredentialRefs: []gwapiv1.SecretObjectReference{{Name: "client-keys"}},
				ExtractFrom:    []*egv1a1.ExtractFrom{{Headers: []string{"x-api-key"}}},
			}},
			"extAuth": {ExtAuth: &egv1a1.ExtAuth{GRPC: &egv1a1.GRPCExtAuthService{BackendCluster: egv1a1.BackendCluster{
				BackendRefs: []egv1a1.BackendRef{{BackendObjectReference: gwapiv1.BackendObjectReference{Name: "authz", Port: ptr.To(gwapiv1.PortNumber(1073))}}},
			}}}},
		} {
			t.Run(name, func(t *testing.T) {
				var created []string
				builder := fake.NewClientBuilder().WithScheme(Scheme).
					WithStatusSubresource(&aigv1b1.MCPRoute{}).
					WithInterceptorFuncs(interceptor.Funcs{
						Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
							switch obj.(type) {
							case *egv1a1.SecurityPolicy:
								created = append(created, "SecurityPolicy/"+obj.GetName())
							case *gwapiv1.HTTPRoute:
								created = append(created, "HTTPRoute/"+obj.GetName())
							}
							return c.Create(ctx, obj, opts...)
						},
					})
				require.NoError(t, ApplyIndexing(t.Context(), func(_ context.Context, obj client.Object, field string, extractValue client.IndexerFunc) error {
					builder = builder.WithIndex(obj, field, extractValue)
					return nil
				}))
				c := builder.Build()
				// The second backend's Secret is missing, so the reconcile fails in the per-backend step.
				_, err := reconcileOnce(t, c, newRoute(policy, backend("svc-ok", ""), backend("svc-broken", "missing")))
				require.ErrorContains(t, err, `secrets "missing" not found`)
				requireExists(t, c, &egv1a1.SecurityPolicy{}, securityPolicyName, true)
				policyIdx := slices.Index(created, "SecurityPolicy/"+securityPolicyName)
				mainRoute := slices.Index(created, "HTTPRoute/"+mainHTTPRouteName)
				require.GreaterOrEqual(t, policyIdx, 0, "created: %v", created)
				require.GreaterOrEqual(t, mainRoute, 0, "created: %v", created)
				require.Less(t, policyIdx, mainRoute, "the SecurityPolicy must be created before the main HTTPRoute; created: %v", created)
			})
		}
	})

	t.Run("removed policy is published even when a later step fails", func(t *testing.T) {
		// An edit drops the route's authentication and, in the same edit, adds a backend that fails: the
		// SecurityPolicy is deleted first, so the Gateways must be synced although the per-backend step
		// fails, or the proxy would keep the old VerifiedJWT=true view of the route.
		c := requireNewFakeClientWithIndexesForMCP(t)
		route := newRoute(oauth(server.URL, remoteJWKS), backend("svc-ok", ""))
		require.NoError(t, c.Create(t.Context(), &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "default"}}))
		require.NoError(t, c.Create(t.Context(), route))
		eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
		ctrlr := NewMCPRouteController(c, fakekube.NewClientset(), logr.Discard(), eventCh.Ch)
		req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(route)}
		_, err := ctrlr.Reconcile(t.Context(), req)
		require.NoError(t, err)
		var policy egv1a1.SecurityPolicy
		require.NoError(t, c.Get(t.Context(), client.ObjectKey{Name: securityPolicyName, Namespace: "default"}, &policy))
		for len(eventCh.Ch) > 0 {
			<-eventCh.Ch
		}

		require.NoError(t, c.Get(t.Context(), req.NamespacedName, route))
		route.Spec.SecurityPolicy = nil
		route.Spec.BackendRefs = append(route.Spec.BackendRefs, backend("svc-broken", "missing-secret"))
		require.NoError(t, c.Update(t.Context(), route))
		_, err = ctrlr.Reconcile(t.Context(), req)
		require.ErrorContains(t, err, `secrets "missing-secret" not found`)
		require.True(t, apierrors.IsNotFound(c.Get(t.Context(), client.ObjectKey{Name: securityPolicyName, Namespace: "default"}, &policy)), "the policy is gone")
		require.Len(t, eventCh.Ch, 1, "the Gateways must be synced so the proxy stops trusting JWT claims")
	})

	t.Run("failing backend leaves the route protected", func(t *testing.T) {
		c := requireNewFakeClientWithIndexesForMCP(t)
		gatewaySyncs, err := reconcileOnce(t, c, newRoute(oauth(server.URL, remoteJWKS), backend("svc-ok", ""), backend("svc-broken", "missing-secret")))
		require.ErrorContains(t, err, `secrets "missing-secret" not found`)
		// The policy reflects the spec, so what the proxy is told about the route must follow it too.
		require.Equal(t, 1, gatewaySyncs, "the Gateways must be synced although a later step failed")
		requireExists(t, c, &egv1a1.SecurityPolicy{}, securityPolicyName, true)
		requireExists(t, c, &gwapiv1.HTTPRoute{}, mainHTTPRouteName, true)
		requireExists(t, c, &gwapiv1.HTTPRoute{}, mcpPerBackendRefHTTPRouteName("route-a", "svc-ok"), true)
		requireExists(t, c, &gwapiv1.HTTPRoute{}, mcpPerBackendRefHTTPRouteName("route-a", "svc-broken"), false)
	})

	t.Run("failing JWKS discovery leaves the route unreachable", func(t *testing.T) {
		c := requireNewFakeClientWithIndexesForMCP(t)
		// No jwks: the controller discovers it from the issuer's metadata, which nothing serves here.
		gatewaySyncs, err := reconcileOnce(t, c, newRoute(oauth("http://127.0.0.1:1", nil), backend("svc-ok", "")))
		require.ErrorContains(t, err, "failed to auto-discover JWKS URI")
		require.Zero(t, gatewaySyncs, "nothing changed for the proxy: the policy was not written")
		requireExists(t, c, &egv1a1.SecurityPolicy{}, securityPolicyName, false)
		requireExists(t, c, &gwapiv1.HTTPRoute{}, mainHTTPRouteName, false)
		var current aigv1b1.MCPRoute
		require.NoError(t, c.Get(t.Context(), client.ObjectKey{Name: "route-a", Namespace: "default"}, &current))
		require.Len(t, current.Status.Conditions, 1)
		require.Equal(t, aigv1b1.ConditionTypeNotAccepted, current.Status.Conditions[0].Type)
	})

	t.Run("an open route that gains authentication with a failing policy write loses its HTTPRoute", func(t *testing.T) {
		c := requireNewFakeClientWithIndexesForMCP(t)
		require.NoError(t, c.Create(t.Context(), &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "default"}}))
		route := newRoute(nil, backend("svc-ok", ""))
		require.NoError(t, c.Create(t.Context(), route))
		eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
		ctrlr := NewMCPRouteController(c, fakekube.NewClientset(), logr.Discard(), eventCh.Ch)
		req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(route)}
		_, err := ctrlr.Reconcile(t.Context(), req)
		require.NoError(t, err)
		requireExists(t, c, &gwapiv1.HTTPRoute{}, mainHTTPRouteName, true)
		require.Len(t, eventCh.Ch, 1)

		// The edit adds oauth without jwks; discovery from the unreachable issuer fails before the policy is written.
		var current aigv1b1.MCPRoute
		require.NoError(t, c.Get(t.Context(), req.NamespacedName, &current))
		current.Spec.SecurityPolicy = oauth("http://127.0.0.1:1", nil)
		require.NoError(t, c.Update(t.Context(), &current))
		_, err = ctrlr.Reconcile(t.Context(), req)
		require.ErrorContains(t, err, "failed to auto-discover JWKS URI")
		requireExists(t, c, &egv1a1.SecurityPolicy{}, securityPolicyName, false)
		requireExists(t, c, &gwapiv1.HTTPRoute{}, mainHTTPRouteName, false)
		require.Len(t, eventCh.Ch, 1, "nothing changed for the proxy: the policy was not written")
	})

	t.Run("a route whose unchanged policy cannot be rewritten keeps it and its HTTPRoute", func(t *testing.T) {
		// JWKS discovery fails transiently while the spec is unchanged: the existing policy still enforces exactly
		// what the spec declares, so the route keeps serving instead of going down with the authorization server.
		discovery := setupOAuthTestServer()
		c := requireNewFakeClientWithIndexesForMCP(t)
		require.NoError(t, c.Create(t.Context(), &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "default"}}))
		route := newRoute(oauth(discovery.URL, nil), backend("svc-ok", ""))
		require.NoError(t, c.Create(t.Context(), route))
		ctrlr := NewMCPRouteController(c, fakekube.NewClientset(), logr.Discard(), internaltesting.NewControllerEventChan[*gwapiv1.Gateway]().Ch)
		req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(route)}
		_, err := ctrlr.Reconcile(t.Context(), req)
		require.NoError(t, err)
		requireExists(t, c, &gwapiv1.HTTPRoute{}, mainHTTPRouteName, true)

		discovery.Close()
		_, err = ctrlr.Reconcile(t.Context(), req)
		require.ErrorContains(t, err, "failed to auto-discover JWKS URI")
		requireExists(t, c, &egv1a1.SecurityPolicy{}, securityPolicyName, true)
		requireExists(t, c, &gwapiv1.HTTPRoute{}, mainHTTPRouteName, true)

		// An edit the failing rewrite cannot apply leaves the policy enforcing the previous spec. Here a header newly
		// mapped from a verified claim would be taken from the client as is, so the route must not keep serving.
		var current aigv1b1.MCPRoute
		require.NoError(t, c.Get(t.Context(), req.NamespacedName, &current))
		current.Spec.SecurityPolicy.OAuth.ClaimToHeaders = []egv1a1.ClaimToHeader{{Claim: "tenant", Header: "x-tenant"}}
		require.NoError(t, c.Update(t.Context(), &current))
		_, err = ctrlr.Reconcile(t.Context(), req)
		require.ErrorContains(t, err, "failed to auto-discover JWKS URI")
		requireExists(t, c, &egv1a1.SecurityPolicy{}, securityPolicyName, true)
		requireExists(t, c, &gwapiv1.HTTPRoute{}, mainHTTPRouteName, false)
	})

	t.Run("an open route that gains oauth in an edit failing validation loses its HTTPRoute", func(t *testing.T) {
		// Validation runs before the policy step, so no policy is written; the Gateway would still publish the
		// edited spec (VerifiedJWT and the new rules) to the MCP proxy, which would then trust a forged token.
		c := requireNewFakeClientWithIndexesForMCP(t)
		require.NoError(t, c.Create(t.Context(), &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "default"}}))
		route := newRoute(nil, backend("svc-ok", ""))
		require.NoError(t, c.Create(t.Context(), route))
		ctrlr := NewMCPRouteController(c, fakekube.NewClientset(), logr.Discard(), internaltesting.NewControllerEventChan[*gwapiv1.Gateway]().Ch)
		req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(route)}
		_, err := ctrlr.Reconcile(t.Context(), req)
		require.NoError(t, err)
		requireExists(t, c, &gwapiv1.HTTPRoute{}, mainHTTPRouteName, true)

		var current aigv1b1.MCPRoute
		require.NoError(t, c.Get(t.Context(), req.NamespacedName, &current))
		current.Spec.SecurityPolicy = oauth(server.URL, remoteJWKS)
		current.Spec.SecurityPolicy.Authorization = &aigv1b1.MCPRouteAuthorization{DefaultAction: ptr.To(egv1a1.AuthorizationActionDeny)}
		// prefixMode Never without toolSelector.include fails validatePerBackendPrefixMode.
		current.Spec.BackendRefs[0].PrefixMode = ptr.To(aigv1b1.MCPRoutePrefixModeNever)
		require.NoError(t, c.Update(t.Context(), &current))
		_, err = ctrlr.Reconcile(t.Context(), req)
		require.ErrorContains(t, err, "prefixMode Never")
		requireExists(t, c, &egv1a1.SecurityPolicy{}, securityPolicyName, false)
		requireExists(t, c, &gwapiv1.HTTPRoute{}, mainHTTPRouteName, false)
	})

	// denyingClient fails the creation of the objects deny selects, the way an admission policy would.
	denyingClient := func(t *testing.T, deny func(obj client.Object) bool, msg string) client.Client {
		t.Helper()
		builder := fake.NewClientBuilder().WithScheme(Scheme).
			WithStatusSubresource(&aigv1b1.MCPRoute{}).
			WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if deny(obj) {
						return errors.New(msg)
					}
					return c.Create(ctx, obj, opts...)
				},
			})
		require.NoError(t, ApplyIndexing(t.Context(), func(_ context.Context, obj client.Object, field string, extractValue client.IndexerFunc) error {
			builder = builder.WithIndex(obj, field, extractValue)
			return nil
		}))
		return builder.Build()
	}

	t.Run("failing OAuth metadata step after the policy write still syncs the Gateways", func(t *testing.T) {
		// The SecurityPolicy is written before the OAuth metadata resources of the same step. When one of
		// those fails, Envoy already enforces the new policy, so the proxy's view of the route must follow.
		c := denyingClient(t, func(obj client.Object) bool {
			_, isFilter := obj.(*egv1a1.HTTPRouteFilter)
			return isFilter && obj.GetName() == oauthAuthServerMetadataFilterName("route-a")
		}, "admission denied the metadata filter")
		gatewaySyncs, err := reconcileOnce(t, c, newRoute(oauth(server.URL, remoteJWKS), backend("svc-ok", "")))
		require.ErrorContains(t, err, "admission denied the metadata filter")
		require.Equal(t, 1, gatewaySyncs, "the policy was written, so the Gateways must be synced")
		requireExists(t, c, &egv1a1.SecurityPolicy{}, securityPolicyName, true)
		requireExists(t, c, &gwapiv1.HTTPRoute{}, mainHTTPRouteName, false)
	})

	t.Run("failing policy write syncs nothing", func(t *testing.T) {
		c := denyingClient(t, func(obj client.Object) bool {
			_, isPolicy := obj.(*egv1a1.SecurityPolicy)
			return isPolicy
		}, "admission denied the policy")
		gatewaySyncs, err := reconcileOnce(t, c, newRoute(oauth(server.URL, remoteJWKS), backend("svc-ok", "")))
		require.ErrorContains(t, err, "admission denied the policy")
		require.Zero(t, gatewaySyncs, "Envoy's authentication for the route did not change")
		requireExists(t, c, &egv1a1.SecurityPolicy{}, securityPolicyName, false)
		requireExists(t, c, &gwapiv1.HTTPRoute{}, mainHTTPRouteName, false)
	})
	t.Run("a route that gains oauth over an apiKeyAuth-only policy that cannot be rewritten loses its HTTPRoute", func(t *testing.T) {
		// The existing policy enforces the API key but has no JWT provider, so it does not enforce what the spec now
		// declares. The proxy is told VerifiedJWT=true from the spec by any Gateway reconcile, so serving the route
		// with the old policy would let an API key holder forge the JWT claims the authorization rules check.
		apiKeyAuth := &egv1a1.APIKeyAuth{
			CredentialRefs: []gwapiv1.SecretObjectReference{{Name: "client-keys"}},
			ExtractFrom:    []*egv1a1.ExtractFrom{{Headers: []string{"x-api-key"}}},
		}
		c := requireNewFakeClientWithIndexesForMCP(t)
		require.NoError(t, c.Create(t.Context(), &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "default"}}))
		route := newRoute(&aigv1b1.MCPRouteSecurityPolicy{APIKeyAuth: apiKeyAuth}, backend("svc-ok", ""))
		require.NoError(t, c.Create(t.Context(), route))
		ctrlr := NewMCPRouteController(c, fakekube.NewClientset(), logr.Discard(), internaltesting.NewControllerEventChan[*gwapiv1.Gateway]().Ch)
		req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(route)}
		_, err := ctrlr.Reconcile(t.Context(), req)
		require.NoError(t, err)
		requireExists(t, c, &gwapiv1.HTTPRoute{}, mainHTTPRouteName, true)

		var current aigv1b1.MCPRoute
		require.NoError(t, c.Get(t.Context(), req.NamespacedName, &current))
		current.Spec.SecurityPolicy = oauth("http://127.0.0.1:1", nil)
		current.Spec.SecurityPolicy.APIKeyAuth = apiKeyAuth
		current.Spec.SecurityPolicy.Authorization = &aigv1b1.MCPRouteAuthorization{DefaultAction: ptr.To(egv1a1.AuthorizationActionDeny)}
		require.NoError(t, c.Update(t.Context(), &current))
		_, err = ctrlr.Reconcile(t.Context(), req)
		require.ErrorContains(t, err, "failed to auto-discover JWKS URI")
		requireExists(t, c, &egv1a1.SecurityPolicy{}, securityPolicyName, true)
		requireExists(t, c, &gwapiv1.HTTPRoute{}, mainHTTPRouteName, false)
	})
}

func TestMCPRouteController_removeUnprotectedMainHTTPRoute(t *testing.T) {
	const (
		routeName         = "route-a"
		mainHTTPRouteName = internalapi.MCPMainHTTPRoutePrefix + routeName
		policyName        = internalapi.MCPGeneratedResourceCommonPrefix + routeName
	)
	apiKeyAuth := &egv1a1.APIKeyAuth{ExtractFrom: []*egv1a1.ExtractFrom{{Headers: []string{"x-api-key"}}}}
	route := &aigv1b1.MCPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: routeName, Namespace: "default"},
		Spec:       aigv1b1.MCPRouteSpec{SecurityPolicy: &aigv1b1.MCPRouteSecurityPolicy{APIKeyAuth: apiKeyAuth}},
	}
	policy := &egv1a1.SecurityPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: policyName, Namespace: "default"},
		Spec: egv1a1.SecurityPolicySpec{
			PolicyTargetReferences: egv1a1.PolicyTargetReferences{TargetRefs: []gwapiv1.LocalPolicyTargetReferenceWithSectionName{{
				LocalPolicyTargetReference: gwapiv1.LocalPolicyTargetReference{Group: "gateway.networking.k8s.io", Kind: "HTTPRoute", Name: mainHTTPRouteName},
			}}},
			APIKeyAuth: apiKeyAuth,
		},
	}
	mainRouteExists := func(t *testing.T, c client.Client) bool {
		err := c.Get(t.Context(), client.ObjectKey{Name: mainHTTPRouteName, Namespace: "default"}, &gwapiv1.HTTPRoute{})
		if apierrors.IsNotFound(err) {
			return false
		}
		require.NoError(t, err)
		return true
	}

	for _, tc := range []struct {
		name      string
		declared  *aigv1b1.MCPRouteSecurityPolicy
		policy    *egv1a1.SecurityPolicy
		getErr    error
		wantRoute bool
	}{
		{name: "no client authentication declared", declared: nil, wantRoute: true},
		{name: "no policy", declared: route.Spec.SecurityPolicy, wantRoute: false},
		{name: "policy enforcing the spec", declared: route.Spec.SecurityPolicy, policy: policy, wantRoute: true},
		{
			name:     "policy missing a newly declared method",
			declared: &aigv1b1.MCPRouteSecurityPolicy{APIKeyAuth: apiKeyAuth, OAuth: &aigv1b1.MCPRouteOAuth{Issuer: "https://idp.example.com"}},
			policy:   policy, wantRoute: false,
		},
		{name: "policy cannot be read", declared: route.Spec.SecurityPolicy, policy: policy, getErr: errors.New("simulated get failure"), wantRoute: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objs := []client.Object{&gwapiv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Name: mainHTTPRouteName, Namespace: "default"}}}
			if tc.policy != nil {
				objs = append(objs, tc.policy.DeepCopy())
			}
			c := fake.NewClientBuilder().WithScheme(Scheme).WithObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*egv1a1.SecurityPolicy); ok && tc.getErr != nil {
						return tc.getErr
					}
					return cl.Get(ctx, key, obj, opts...)
				},
			}).Build()
			ctrlr := NewMCPRouteController(c, nil, logr.Discard(), nil)
			r := route.DeepCopy()
			r.Spec.SecurityPolicy = tc.declared
			require.NoError(t, ctrlr.removeUnprotectedMainHTTPRoute(t.Context(), r, mainHTTPRouteName))
			require.Equal(t, tc.wantRoute, mainRouteExists(t, c))
			// Running it again once the route is gone is not an error.
			require.NoError(t, ctrlr.removeUnprotectedMainHTTPRoute(t.Context(), r, mainHTTPRouteName))
		})
	}
}

func TestSecurityPolicyEnforces(t *testing.T) {
	const hr = "httproute"
	full := &egv1a1.SecurityPolicy{Spec: egv1a1.SecurityPolicySpec{
		PolicyTargetReferences: egv1a1.PolicyTargetReferences{TargetRefs: []gwapiv1.LocalPolicyTargetReferenceWithSectionName{{
			LocalPolicyTargetReference: gwapiv1.LocalPolicyTargetReference{Kind: "HTTPRoute", Name: hr},
		}}},
		JWT:        &egv1a1.JWT{Providers: []egv1a1.JWTProvider{{Name: "p"}}},
		APIKeyAuth: &egv1a1.APIKeyAuth{},
		ExtAuth:    &egv1a1.ExtAuth{},
	}}
	all := &aigv1b1.MCPRouteSecurityPolicy{OAuth: &aigv1b1.MCPRouteOAuth{}, APIKeyAuth: &egv1a1.APIKeyAuth{}, ExtAuth: &egv1a1.ExtAuth{}}
	require.True(t, securityPolicyEnforces(full, all, hr))
	require.False(t, securityPolicyEnforces(full, all, "other-route"))

	noJWT := full.DeepCopy()
	noJWT.Spec.JWT = nil
	require.False(t, securityPolicyEnforces(noJWT, all, hr))
	require.True(t, securityPolicyEnforces(noJWT, &aigv1b1.MCPRouteSecurityPolicy{APIKeyAuth: &egv1a1.APIKeyAuth{}}, hr))
	emptyJWT := full.DeepCopy()
	emptyJWT.Spec.JWT = &egv1a1.JWT{}
	require.False(t, securityPolicyEnforces(emptyJWT, all, hr))

	noAPIKey := full.DeepCopy()
	noAPIKey.Spec.APIKeyAuth = nil
	require.False(t, securityPolicyEnforces(noAPIKey, all, hr))

	noExtAuth := full.DeepCopy()
	noExtAuth.Spec.ExtAuth = nil
	require.False(t, securityPolicyEnforces(noExtAuth, all, hr))

	deleting := full.DeepCopy()
	deleting.DeletionTimestamp = ptr.To(metav1.Now())
	require.False(t, securityPolicyEnforces(deleting, all, hr))

	// A policy stamped with the hash of the spec it was generated from enforces only that spec.
	stamped := full.DeepCopy()
	stamped.Annotations = map[string]string{mcpRouteSecurityPolicyHashAnnotationKey: mcpRouteSecurityPolicyHash(all)}
	require.True(t, securityPolicyEnforces(stamped, all, hr))
	withAuthz := all.DeepCopy()
	withAuthz.Authorization = &aigv1b1.MCPRouteAuthorization{DefaultAction: ptr.To(egv1a1.AuthorizationActionDeny)}
	require.True(t, securityPolicyEnforces(stamped, withAuthz, hr), "authorization is enforced by the proxy, not the policy")
	edited := all.DeepCopy()
	edited.OAuth.ClaimToHeaders = []egv1a1.ClaimToHeader{{Claim: "tenant", Header: "x-tenant"}}
	require.False(t, securityPolicyEnforces(stamped, edited, hr))
}

func TestTranslationCallbacksBackendMatch(t *testing.T) {
	c := NewMCPRouteController(requireNewFakeClientWithIndexesForMCP(t), fakekube.NewClientset(), ctrl.Log, internaltesting.NewControllerEventChan[*gwapiv1.Gateway]().Ch)
	route := aigv1b1.MCPRoute{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "modern"}}
	route.Spec.ProtocolTranslation = aigv1b1.MCPProtocolTranslationLegacyToModern
	route.Spec.SecurityPolicy = &aigv1b1.MCPRouteSecurityPolicy{OAuth: &aigv1b1.MCPRouteOAuth{Issuer: "https://id.example.org"}}
	route.Spec.BackendRefs = []aigv1b1.MCPRouteBackendRef{{
		BackendObjectReference: gwapiv1.BackendObjectReference{Name: "svc", Port: ptr.To(gwapiv1.PortNumber(8081))},
		ProtocolVersion:        "2026-07-28",
	}}
	project := func() string {
		cfg, ok := mcpConfig([]aigv1b1.MCPRoute{route})
		require.True(t, ok)
		name := cfg.Routes[0].CallbackRoute
		rule, err := c.mcpBackendRefToHTTPRouteRule(t.Context(), &route, &route.Spec.BackendRefs[0], mcpBackendHeaders(&route))
		require.NoError(t, err)
		var matches []string
		for _, match := range rule.Matches {
			require.Len(t, match.Headers, 2)
			require.Equal(t, gwapiv1.HTTPHeaderMatch{Name: internalapi.MCPBackendHeader, Value: "svc"}, match.Headers[0])
			require.Equal(t, internalapi.MCPRouteHeader, string(match.Headers[1].Name))
			require.Nil(t, match.Headers[1].Type) // Exact by default.
			matches = append(matches, match.Headers[1].Value)
		}
		if route.Spec.TranslationCallbacks {
			require.NotEmpty(t, name)
			require.Equal(t, []string{"default/modern", name}, matches)
		} else {
			require.Empty(t, name)
			require.Equal(t, []string{"default/modern"}, matches)
		}
		return name
	}
	project()
	route.Spec.TranslationCallbacks = true
	first := project()
	require.Equal(t, first, project())
	route.Spec.BackendRefs[0].Port = ptr.To(gwapiv1.PortNumber(8082))
	second := project()
	require.NotEqual(t, first, second)
	route.Spec.BackendRefs[0].Path = ptr.To("/other")
	third := project()
	require.NotEqual(t, second, third)
	route.Generation++
	fourth := project()
	require.NotEqual(t, third, fourth)
	route.UID = "replacement"
	require.NotEqual(t, fourth, project())
	route.Spec.ProtocolTranslation = aigv1b1.MCPProtocolTranslationAuto
	route.Spec.BackendRefs[0].ProtocolVersion = ""
	auto := project()
	route.Spec.BackendRefs[0].Path = ptr.To("/new")
	require.NotEqual(t, auto, project())
	route.Spec.TranslationCallbacks = false
	project()
}

func TestTranslationSubscriptionsProjection(t *testing.T) {
	c := NewMCPRouteController(requireNewFakeClientWithIndexesForMCP(t), fakekube.NewClientset(), ctrl.Log, internaltesting.NewControllerEventChan[*gwapiv1.Gateway]().Ch)
	r := aigv1b1.MCPRoute{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "listen", UID: "original", Generation: 1}}
	r.Spec.ProtocolTranslation = aigv1b1.MCPProtocolTranslationLegacyToModern
	r.Spec.TranslationSubscriptions = true
	r.Spec.BackendRefs = []aigv1b1.MCPRouteBackendRef{{BackendObjectReference: gwapiv1.BackendObjectReference{Name: "svc", Port: ptr.To(gwapiv1.PortNumber(8081))}, ProtocolVersion: "2026-07-28"}}
	project := func() string {
		cfg, ok := mcpConfig([]aigv1b1.MCPRoute{r})
		require.True(t, ok)
		active := &cfg.Routes[0]
		rule, err := c.mcpBackendRefToHTTPRouteRule(t.Context(), &r, &r.Spec.BackendRefs[0], mcpBackendHeaders(&r))
		require.NoError(t, err)
		want := 1
		if r.Spec.TranslationCallbacks {
			want++
			require.NotEmpty(t, active.CallbackRoute)
		}
		if r.Spec.SecurityPolicy == nil || !r.Spec.TranslationSubscriptions {
			require.False(t, active.TranslationSubscriptions)
			require.Empty(t, active.SubscriptionRoute)
			require.Len(t, rule.Matches, want)
			return ""
		}
		require.True(t, active.Authorization.VerifiedJWT)
		require.True(t, active.TranslationSubscriptions)
		require.Equal(t, r.Spec.TranslationCallbacks, active.TranslationCallbacks)
		require.NotEqual(t, active.CallbackRoute, active.SubscriptionRoute)
		if active.AutoTranslation {
			require.Len(t, rule.Matches, want+2)
			probe := rule.Matches[want+1]
			require.Equal(t, gwapiv1.HTTPMethodPost, *probe.Method)
			require.Equal(t, active.SubscriptionRoute, probe.Headers[1].Value)
			require.Equal(t, gwapiv1.HTTPHeaderMatch{Name: "Mcp-Method", Value: "server/discover"}, probe.Headers[2])
		} else {
			require.Len(t, rule.Matches, want+1)
		}
		listen := rule.Matches[want]
		require.Equal(t, gwapiv1.HTTPMethodPost, *listen.Method)
		require.Equal(t, active.SubscriptionRoute, listen.Headers[1].Value)
		require.Equal(t, gwapiv1.HTTPHeaderMatch{Name: "Mcp-Method", Value: "subscriptions/listen"}, listen.Headers[2])
		return active.SubscriptionRoute
	}
	project()
	r.Spec.SecurityPolicy = &aigv1b1.MCPRouteSecurityPolicy{OAuth: &aigv1b1.MCPRouteOAuth{Issuer: "https://id.example.org"}}
	first := project()
	require.Regexp(t, `^default/listen@listen-[0-9a-f]{64}$`, first)
	// The filter and backend listener can observe the two snapshots in
	// either order. Kubernetes bumps generation even for a callback toggle.
	for _, enabled := range []bool{true, false} {
		r.Spec.TranslationCallbacks = enabled
		r.Generation++
		require.Equal(t, first, project())
		require.Equal(t, enabled, r.Spec.TranslationCallbacks)
	}
	r.Spec.ProtocolTranslation = aigv1b1.MCPProtocolTranslationAuto
	r.Spec.BackendRefs[0].ProtocolVersion = ""
	auto := project()
	require.NotEmpty(t, auto)
	require.NotEqual(t, first, auto)
	r.Spec.TranslationCallbacks = true
	r.Generation++
	require.Equal(t, auto, project())
	r.Spec.BackendRefs[0].Path = ptr.To("/replacement")
	require.NotEqual(t, auto, project())
	r.Spec.TranslationSubscriptions = false
	project()
}

func TestSubscriptionRouteIsolation(t *testing.T) {
	route := &aigv1b1.MCPRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "listen", UID: "original"},
		Spec: aigv1b1.MCPRouteSpec{
			ProtocolTranslation:      aigv1b1.MCPProtocolTranslationLegacyToModern,
			TranslationSubscriptions: true,
			SecurityPolicy:           &aigv1b1.MCPRouteSecurityPolicy{OAuth: &aigv1b1.MCPRouteOAuth{Issuer: "https://id.example.org"}},
			BackendRefs: []aigv1b1.MCPRouteBackendRef{{
				BackendObjectReference: gwapiv1.BackendObjectReference{Name: "svc", Port: ptr.To(gwapiv1.PortNumber(8081))},
				ProtocolVersion:        "2026-07-28",
			}},
		},
	}
	// Local manifests may have no generation. A policy or target edit
	// must still rotate the match, including during a callback toggle.
	first := mcpSubscriptionRouteHeaderValue(route)
	require.NotEmpty(t, first)
	for name, edit := range map[string]func(*aigv1b1.MCPRoute){
		"recreated":     func(r *aigv1b1.MCPRoute) { r.UID = "replacement" },
		"port":          func(r *aigv1b1.MCPRoute) { r.Spec.BackendRefs[0].Port = ptr.To(gwapiv1.PortNumber(8082)) },
		"issuer":        func(r *aigv1b1.MCPRoute) { r.Spec.SecurityPolicy.OAuth.Issuer = "https://other.example.org" },
		"authorization": func(r *aigv1b1.MCPRoute) { r.Spec.SecurityPolicy.Authorization = &aigv1b1.MCPRouteAuthorization{} },
		"forward headers": func(r *aigv1b1.MCPRoute) {
			r.Spec.BackendRefs[0].ForwardHeaders = []aigv1b1.MCPHeaderForward{{Name: "x-tenant"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			next := route.DeepCopy()
			next.Spec.TranslationCallbacks = true
			edit(next)
			got := mcpBackendHeaders(next).subscription
			require.NotEmpty(t, got)
			require.NotEqual(t, first, got)
		})
	}
}

func TestTranslationSubscriptionApproval(t *testing.T) {
	r := aigv1b1.MCPRoute{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "listen", UID: "route", Generation: 3}}
	r.Spec.ProtocolTranslation = aigv1b1.MCPProtocolTranslationModernToLegacy
	r.Spec.TranslationSubscriptions = true
	r.Spec.SecurityPolicy = &aigv1b1.MCPRouteSecurityPolicy{OAuth: &aigv1b1.MCPRouteOAuth{Issuer: "https://id.example.org"}}
	r.Spec.BackendRefs = []aigv1b1.MCPRouteBackendRef{{BackendObjectReference: gwapiv1.BackendObjectReference{Name: "svc", Port: ptr.To(gwapiv1.PortNumber(8443))}, ProtocolVersion: "2025-11-25"}}
	routes := []aigv1b1.MCPRoute{r}
	cfg, ok := mcpConfig(routes)
	require.True(t, ok)
	active := &cfg.Routes[0]
	require.True(t, active.TranslationSubscriptions)
	require.True(t, active.ModernToLegacyUnavailable)
	require.False(t, active.TranslationCallbacks)
	require.Empty(t, active.SubscriptionRoute)
	dest := []MCPSessionDestination{{Route: active.Name, Backend: "svc", routeUID: r.UID, routeGeneration: r.Generation}}
	require.ErrorContains(t, ApplySessionDestinations(cfg, routes, dest), "missing MCP subscription approval")
	enableBoundTranslations(cfg)
	require.False(t, active.ModernToLegacy)
	require.Empty(t, active.SessionBindings)
	auto := r.DeepCopy()
	auto.Spec.ProtocolTranslation = aigv1b1.MCPProtocolTranslationAuto
	auto.Spec.BackendRefs[0].ProtocolVersion = ""
	autoRoutes := []aigv1b1.MCPRoute{*auto}
	autoConfig, ok := mcpConfig(autoRoutes)
	require.True(t, ok)
	require.ErrorContains(t, ApplySessionDestinations(autoConfig, autoRoutes, dest), "missing MCP subscription approval")
	dest[0].AllowListen = true
	require.NoError(t, ApplySessionDestinations(autoConfig, autoRoutes, dest))
	enableBoundTranslations(autoConfig)
	require.True(t, autoConfig.Routes[0].AutoTranslation)
	require.False(t, autoConfig.Routes[0].ModernToLegacy)
	require.Contains(t, autoConfig.Routes[0].SessionBindings, "svc")
	// A current binding on a reverse translation needs no legacy GET.
	// Rejecting it would withdraw all bindings on this gateway.
	reverse := r.DeepCopy()
	reverse.Name, reverse.UID = "modern", "other"
	reverse.Spec.ProtocolTranslation = aigv1b1.MCPProtocolTranslationLegacyToModern
	reverse.Spec.BackendRefs[0].ProtocolVersion = "2026-07-28"
	routes = append(routes, *reverse)
	cfg, ok = mcpConfig(routes)
	require.True(t, ok)
	active = &cfg.Routes[0]
	dest[0].AllowListen = true
	dest = append(dest, MCPSessionDestination{Route: cfg.Routes[1].Name, Backend: "svc", routeUID: reverse.UID, routeGeneration: reverse.Generation})
	require.NoError(t, ApplySessionDestinations(cfg, routes, dest))
	enableBoundTranslations(cfg)
	require.True(t, active.ModernToLegacy)
	require.False(t, active.ModernToLegacyUnavailable)
}
