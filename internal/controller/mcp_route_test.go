// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	egv1a1 "github.com/envoyproxy/gateway/api/v1alpha1"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	fakekube "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"
	gwapiv1b1 "sigs.k8s.io/gateway-api/apis/v1beta1"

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
				},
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
	_, err := ctrlr.mcpBackendRefToHTTPRouteRule(t.Context(), mcpRoute, backendRef)
	require.NoError(t, err)

	// Verify the credential secret was created.
	credSecretName := mcpCredentialSecretName(mcpRoute, "svc-b")
	credSecret, err := kubeClient.CoreV1().Secrets("default").Get(t.Context(), credSecretName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "Bearer my-secret-key", string(credSecret.Data[egv1a1.InjectedCredentialKey]))

	// Step 2: Remove the security policy from the backend ref and reconcile again.
	backendRef.SecurityPolicy = nil
	_, err = ctrlr.mcpBackendRefToHTTPRouteRule(t.Context(), mcpRoute, backendRef)
	require.NoError(t, err)

	// Verify the stale credential secret was deleted.
	_, err = kubeClient.CoreV1().Secrets("default").Get(t.Context(), credSecretName, metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "expected credential secret to be deleted, but got: %v", err)

	// Step 3: Verify that calling again without a security policy is idempotent (no error on missing secret).
	backendRef.SecurityPolicy = nil
	_, err = ctrlr.mcpBackendRefToHTTPRouteRule(t.Context(), mcpRoute, backendRef)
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

			httpRule, err := ctrlr.mcpBackendRefToHTTPRouteRule(t.Context(), mcpRoute, backendRef)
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
			httpRule, err = ctrlr.mcpBackendRefToHTTPRouteRule(t.Context(), mcpRoute, backendRef)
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
				gotKey, readErr := ctrlr.readAPIKey(t.Context(), &aigv1b1.MCPRoute{ObjectMeta: metav1.ObjectMeta{Name: "route", Namespace: "default"}}, tt.keySpec)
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

// mcpRouteSecretGrant returns a ReferenceGrant in secretNamespace that allows MCPRoute from
// routeNamespace to reference the named Secret (every Secret when name is empty).
func mcpRouteSecretGrant(secretNamespace, routeNamespace, name string) *gwapiv1b1.ReferenceGrant {
	to := gwapiv1b1.ReferenceGrantTo{Group: secretGroup, Kind: secretKind}
	if name != "" {
		to.Name = ptr.To(gwapiv1b1.ObjectName(name))
	}
	return &gwapiv1b1.ReferenceGrant{
		ObjectMeta: metav1.ObjectMeta{Name: "allow-" + routeNamespace, Namespace: secretNamespace},
		Spec: gwapiv1b1.ReferenceGrantSpec{
			From: []gwapiv1b1.ReferenceGrantFrom{{
				Group:     aiServiceBackendGroup,
				Kind:      mcpRouteKind,
				Namespace: gwapiv1b1.Namespace(routeNamespace),
			}},
			To: []gwapiv1b1.ReferenceGrantTo{to},
		},
	}
}

// TestMCPRouteController_apiKeySecretRefNamespace verifies that apiKey.secretRef.namespace selects
// the Secret's namespace and that a Secret in another namespace is read only when a ReferenceGrant
// allows it. A same-named Secret in the route's own namespace must never stand in for it.
func TestMCPRouteController_apiKeySecretRefNamespace(t *testing.T) {
	const routeNS, secretNS = "default", "shared"
	tests := []struct {
		name string
		key  *aigv1b1.MCPBackendAPIKey
		// grant is created in secretNS before the rule is built.
		grant *gwapiv1b1.ReferenceGrant
		// expCredentialValue is the value expected in the managed credential Secret (header path).
		expCredentialValue string
		// expPath is the expected rewrite path (query parameter path).
		expPath string
		// expNotPermitted expects a ReferenceNotPermittedError and no managed credential Secret.
		expNotPermitted bool
		// expErr, when set, is expected in the error, with no managed credential Secret.
		expErr string
	}{
		{
			name: "cross-namespace secret with grant",
			key: &aigv1b1.MCPBackendAPIKey{SecretRef: &gwapiv1.SecretObjectReference{
				Name: "some-secret", Namespace: ptr.To(gwapiv1.Namespace(secretNS)),
			}},
			grant:              mcpRouteSecretGrant(secretNS, routeNS, "some-secret"),
			expCredentialValue: "Bearer shared-value",
		},
		{
			name: "cross-namespace secret with grant for every secret",
			key: &aigv1b1.MCPBackendAPIKey{SecretRef: &gwapiv1.SecretObjectReference{
				Name: "some-secret", Namespace: ptr.To(gwapiv1.Namespace(secretNS)),
			}, Header: ptr.To("X-API-Key")},
			grant:              mcpRouteSecretGrant(secretNS, routeNS, ""),
			expCredentialValue: "shared-value",
		},
		{
			name: "cross-namespace secret with grant on the query parameter path",
			key: &aigv1b1.MCPBackendAPIKey{SecretRef: &gwapiv1.SecretObjectReference{
				Name: "some-secret", Namespace: ptr.To(gwapiv1.Namespace(secretNS)),
			}, QueryParam: ptr.To("api_key")},
			grant:   mcpRouteSecretGrant(secretNS, routeNS, "some-secret"),
			expPath: "/mcp?api_key=shared-value",
		},
		{
			name: "cross-namespace secret without grant",
			key: &aigv1b1.MCPBackendAPIKey{SecretRef: &gwapiv1.SecretObjectReference{
				Name: "some-secret", Namespace: ptr.To(gwapiv1.Namespace(secretNS)),
			}},
			expNotPermitted: true,
		},
		{
			name: "granted cross-namespace secret that exists only in the route namespace",
			key: &aigv1b1.MCPBackendAPIKey{SecretRef: &gwapiv1.SecretObjectReference{
				Name: "route-ns-only", Namespace: ptr.To(gwapiv1.Namespace(secretNS)),
			}},
			grant:  mcpRouteSecretGrant(secretNS, routeNS, ""),
			expErr: `secrets "route-ns-only" not found`,
		},
		{
			name: "explicit same namespace needs no grant",
			key: &aigv1b1.MCPBackendAPIKey{SecretRef: &gwapiv1.SecretObjectReference{
				Name: "some-secret", Namespace: ptr.To(gwapiv1.Namespace(routeNS)),
			}},
			expCredentialValue: "Bearer route-ns-value",
		},
		{
			name: "empty namespace means the route namespace",
			key: &aigv1b1.MCPBackendAPIKey{SecretRef: &gwapiv1.SecretObjectReference{
				Name: "some-secret", Namespace: ptr.To(gwapiv1.Namespace("")),
			}},
			expCredentialValue: "Bearer route-ns-value",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := requireNewFakeClientWithIndexesForMCP(t)
			if tt.grant != nil {
				require.NoError(t, c.Create(t.Context(), tt.grant))
			}
			eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
			kubeClient := fakekube.NewClientset(
				&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "some-secret", Namespace: routeNS}, Data: map[string][]byte{"apiKey": []byte("route-ns-value")}},
				&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "some-secret", Namespace: secretNS}, Data: map[string][]byte{"apiKey": []byte("shared-value")}},
				&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "route-ns-only", Namespace: routeNS}, Data: map[string][]byte{"apiKey": []byte("route-ns-value")}},
			)
			ctrlr := NewMCPRouteController(c, kubeClient, logr.Discard(), eventCh.Ch)
			mcpRoute := &aigv1b1.MCPRoute{ObjectMeta: metav1.ObjectMeta{Name: "route-a", Namespace: routeNS}}
			ref := &aigv1b1.MCPRouteBackendRef{
				BackendObjectReference: gwapiv1.BackendObjectReference{Name: "svc-a", Namespace: ptr.To(gwapiv1.Namespace(routeNS))},
				SecurityPolicy:         &aigv1b1.MCPBackendSecurityPolicy{APIKey: tt.key},
			}
			rule, err := ctrlr.mcpBackendRefToHTTPRouteRule(t.Context(), mcpRoute, ref)
			credName := mcpCredentialSecretName(mcpRoute, "svc-a")
			if tt.expNotPermitted {
				require.Error(t, err)
				var notPermitted *ReferenceNotPermittedError
				require.ErrorAs(t, err, &notPermitted)
				require.Equal(t, mcpRouteKind, notPermitted.FromKind)
				require.Equal(t, secretNS, notPermitted.TargetNamespace)
				require.Equal(t, "some-secret", notPermitted.TargetName)
				_, err = kubeClient.CoreV1().Secrets(routeNS).Get(t.Context(), credName, metav1.GetOptions{})
				require.True(t, apierrors.IsNotFound(err), "no credential Secret must be written for a denied reference")
				return
			}
			if tt.expErr != "" {
				require.ErrorContains(t, err, tt.expErr)
				_, err = kubeClient.CoreV1().Secrets(routeNS).Get(t.Context(), credName, metav1.GetOptions{})
				require.True(t, apierrors.IsNotFound(err), "no credential Secret must be written for a missing Secret")
				return
			}
			require.NoError(t, err)
			if tt.expPath != "" {
				var rewrite *gwapiv1.HTTPURLRewriteFilter
				for _, f := range rule.Filters {
					if f.Type == gwapiv1.HTTPRouteFilterURLRewrite {
						rewrite = f.URLRewrite
					}
				}
				require.NotNil(t, rewrite)
				require.Equal(t, tt.expPath, *rewrite.Path.ReplaceFullPath)
				return
			}
			cred, err := kubeClient.CoreV1().Secrets(routeNS).Get(t.Context(), credName, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, tt.expCredentialValue, string(cred.Data[egv1a1.InjectedCredentialKey]))
		})
	}
}

// countSecretReads records how many Secret reads the controller issues per namespace without changing
// what the fake clientset returns.
func countSecretReads(kube *fakekube.Clientset) map[string]int {
	reads := map[string]int{}
	kube.PrependReactor("get", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
		reads[a.GetNamespace()]++
		return false, nil, nil
	})
	return reads
}

// requireUserSecretExists asserts that a Secret the user owns is still there, reading it through the
// tracker so the read does not count as a controller read.
func requireUserSecretExists(t *testing.T, kube *fakekube.Clientset, namespace, name string) {
	t.Helper()
	_, err := kube.Tracker().Get(corev1.SchemeGroupVersion.WithResource("secrets"), namespace, name)
	require.NoErrorf(t, err, "the user's Secret %s/%s must never be touched", namespace, name)
}

// requirePerBackendResources asserts whether the per-backend HTTPRoute, HTTPRouteFilter and credential
// Secret of backend exist. When present is true, wantCredential is the expected value of the credential
// Secret, and an empty wantCredential means the backend must have no credential Secret (no secretRef
// header injection, for example the query-parameter path).
func requirePerBackendResources(t *testing.T, c client.Client, kube *fakekube.Clientset, route *aigv1b1.MCPRoute, backend gwapiv1.ObjectName, present bool, wantCredential string) {
	t.Helper()
	var httpRoute gwapiv1.HTTPRoute
	routeErr := c.Get(t.Context(), client.ObjectKey{Name: mcpPerBackendRefHTTPRouteName(route.Name, backend), Namespace: route.Namespace}, &httpRoute)
	var filter egv1a1.HTTPRouteFilter
	filterErr := c.Get(t.Context(), client.ObjectKey{Name: mcpBackendRefFilterName(route, backend), Namespace: route.Namespace}, &filter)
	cred, credErr := kube.CoreV1().Secrets(route.Namespace).Get(t.Context(), mcpCredentialSecretName(route, backend), metav1.GetOptions{})
	if !present {
		require.Truef(t, apierrors.IsNotFound(routeErr), "per-backend HTTPRoute of %s must not exist: %v", backend, routeErr)
		require.Truef(t, apierrors.IsNotFound(filterErr), "HTTPRouteFilter of %s must not exist: %v", backend, filterErr)
		require.Truef(t, apierrors.IsNotFound(credErr), "credential Secret of %s must not exist: %v", backend, credErr)
		return
	}
	require.NoErrorf(t, routeErr, "per-backend HTTPRoute of %s", backend)
	require.NoErrorf(t, filterErr, "HTTPRouteFilter of %s", backend)
	if wantCredential == "" {
		require.Truef(t, apierrors.IsNotFound(credErr), "backend %s must have no credential Secret: %v", backend, credErr)
		return
	}
	require.NoErrorf(t, credErr, "credential Secret of %s", backend)
	require.Equal(t, wantCredential, string(cred.Data[egv1a1.InjectedCredentialKey]))
}

// requireMCPRouteCondition asserts the single status condition of route and that its message contains
// every one of substrings.
func requireMCPRouteCondition(t *testing.T, c client.Client, route *aigv1b1.MCPRoute, condType string, substrings ...string) {
	t.Helper()
	var current aigv1b1.MCPRoute
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(route), &current))
	require.Len(t, current.Status.Conditions, 1)
	require.Equal(t, condType, current.Status.Conditions[0].Type)
	for _, s := range substrings {
		require.Contains(t, current.Status.Conditions[0].Message, s)
	}
}

// mcpRouteSecretRefBackend returns a backendRef in the route namespace whose apiKey.secretRef points at
// secretNamespace/secretName; an empty secretNamespace leaves the namespace unset.
func mcpRouteSecretRefBackend(name gwapiv1.ObjectName, routeNamespace, secretNamespace, secretName string) aigv1b1.MCPRouteBackendRef {
	ref := &gwapiv1.SecretObjectReference{Name: gwapiv1.ObjectName(secretName)}
	if secretNamespace != "" {
		ref.Namespace = ptr.To(gwapiv1.Namespace(secretNamespace))
	}
	return aigv1b1.MCPRouteBackendRef{
		BackendObjectReference: gwapiv1.BackendObjectReference{Name: name, Namespace: ptr.To(gwapiv1.Namespace(routeNamespace))},
		SecurityPolicy:         &aigv1b1.MCPBackendSecurityPolicy{APIKey: &aigv1b1.MCPBackendAPIKey{SecretRef: ref}},
	}
}

// TestMCPRouteController_Reconcile_SecretRefGrantRevoked verifies that a backend whose cross-namespace
// apiKey.secretRef loses its ReferenceGrant converges to the never-granted state: its per-backend
// HTTPRoute, HTTPRouteFilter and credential Secret are deleted, the route's other backends and its main
// HTTPRoute keep being synced, the route is NotAccepted, no Secret is read in the denied namespace, and a
// grant that comes back restores the backend with the referenced value.
func TestMCPRouteController_Reconcile_SecretRefGrantRevoked(t *testing.T) {
	const routeNS, secretNS = "default", "shared"
	secretRef := &gwapiv1.SecretObjectReference{Name: "some-secret", Namespace: ptr.To(gwapiv1.Namespace(secretNS))}
	tests := []struct {
		name   string
		apiKey *aigv1b1.MCPBackendAPIKey
		// wantCredential is the credential Secret value while granted; empty on the query-parameter path.
		wantCredential string
		// wantRewrite is the per-backend HTTPRoute's full-path rewrite while granted (query-parameter path).
		wantRewrite string
	}{
		{name: "authorization header", apiKey: &aigv1b1.MCPBackendAPIKey{SecretRef: secretRef}, wantCredential: "Bearer shared-value"},
		{name: "custom header", apiKey: &aigv1b1.MCPBackendAPIKey{SecretRef: secretRef, Header: ptr.To("X-API-Key")}, wantCredential: "shared-value"},
		{name: "query parameter", apiKey: &aigv1b1.MCPBackendAPIKey{SecretRef: secretRef, QueryParam: ptr.To("api_key")}, wantRewrite: "/mcp?api_key=shared-value"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := requireNewFakeClientWithIndexesForMCP(t)
			kubeClient := fakekube.NewClientset(
				&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "some-secret", Namespace: routeNS}, Data: map[string][]byte{"apiKey": []byte("route-ns-value")}},
				&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "some-secret", Namespace: secretNS}, Data: map[string][]byte{"apiKey": []byte("shared-value")}},
			)
			secretReads := countSecretReads(kubeClient)
			eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
			c := NewMCPRouteController(fakeClient, kubeClient, logr.Discard(), eventCh.Ch)
			require.NoError(t, fakeClient.Create(t.Context(), &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: routeNS}}))

			route := &aigv1b1.MCPRoute{
				ObjectMeta: metav1.ObjectMeta{Name: "route-a", Namespace: routeNS, UID: "uid-route-a"},
				Spec: aigv1b1.MCPRouteSpec{
					ParentRefs: []gwapiv1.ParentReference{{Name: "gw"}},
					BackendRefs: []aigv1b1.MCPRouteBackendRef{
						{
							BackendObjectReference: gwapiv1.BackendObjectReference{Name: "svc-granted", Namespace: ptr.To(gwapiv1.Namespace(routeNS))},
							SecurityPolicy:         &aigv1b1.MCPBackendSecurityPolicy{APIKey: tt.apiKey},
						},
						{BackendObjectReference: gwapiv1.BackendObjectReference{Name: "svc-plain", Namespace: ptr.To(gwapiv1.Namespace(routeNS))}},
						{
							BackendObjectReference: gwapiv1.BackendObjectReference{Name: "svc-inline", Namespace: ptr.To(gwapiv1.Namespace(routeNS))},
							SecurityPolicy: &aigv1b1.MCPBackendSecurityPolicy{APIKey: &aigv1b1.MCPBackendAPIKey{
								Inline: ptr.To("inline-key"), InjectionPolicy: ptr.To(aigv1b1.MCPBackendAPIKeyInjectionIfNotPresent),
							}},
						},
					},
				},
			}
			require.NoError(t, fakeClient.Create(t.Context(), route))
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(route)}
			const notPermitted = "backend svc-granted: cross-namespace reference from MCPRoute in namespace default to Secret some-secret in namespace shared is not permitted"

			// requireConverged asserts the never-granted state: nothing for svc-granted, everything else in place.
			requireConverged := func() {
				t.Helper()
				requireMCPRouteCondition(t, fakeClient, route, aigv1b1.ConditionTypeNotAccepted, notPermitted,
					"must allow MCPRoute from namespace default to reference Secret in namespace shared")
				requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-granted", false, "")
				requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-plain", true, "")
				requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-inline", true, "Bearer inline-key")
				var mainRoute gwapiv1.HTTPRoute
				require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKey{Name: internalapi.MCPMainHTTPRoutePrefix + route.Name, Namespace: routeNS}, &mainRoute))
				requireUserSecretExists(t, kubeClient, routeNS, "some-secret")
				requireUserSecretExists(t, kubeClient, secretNS, "some-secret")
				var routes gwapiv1.HTTPRouteList
				require.NoError(t, fakeClient.List(t.Context(), &routes, client.InNamespace(routeNS)))
				for i := range routes.Items {
					for _, rule := range routes.Items[i].Spec.Rules {
						for _, f := range rule.Filters {
							if f.URLRewrite != nil && f.URLRewrite.Path != nil && f.URLRewrite.Path.ReplaceFullPath != nil {
								require.NotContains(t, *f.URLRewrite.Path.ReplaceFullPath, "shared-value", "the key must not remain in any HTTPRoute")
							}
						}
					}
				}
			}
			// requireGranted asserts the granted state of svc-granted.
			requireGranted := func() {
				t.Helper()
				requireMCPRouteCondition(t, fakeClient, route, aigv1b1.ConditionTypeAccepted)
				requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-granted", true, tt.wantCredential)
				if tt.wantRewrite == "" {
					return
				}
				var httpRoute gwapiv1.HTTPRoute
				require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKey{Name: mcpPerBackendRefHTTPRouteName(route.Name, "svc-granted"), Namespace: routeNS}, &httpRoute))
				require.Len(t, httpRoute.Spec.Rules, 1)
				var rewrite string
				for _, f := range httpRoute.Spec.Rules[0].Filters {
					if f.Type == gwapiv1.HTTPRouteFilterURLRewrite {
						rewrite = *f.URLRewrite.Path.ReplaceFullPath
					}
				}
				require.Equal(t, tt.wantRewrite, rewrite)
			}

			// Never granted: the other backends are synced, the denied one has nothing.
			_, err := c.Reconcile(t.Context(), req)
			require.ErrorContains(t, err, notPermitted)
			requireConverged()
			require.Zero(t, secretReads[secretNS], "no Secret may be read in the denied namespace")

			// Granted.
			grant := mcpRouteSecretGrant(secretNS, routeNS, "some-secret")
			require.NoError(t, fakeClient.Create(t.Context(), grant))
			_, err = c.Reconcile(t.Context(), req)
			require.NoError(t, err)
			requireGranted()
			require.Positive(t, secretReads[secretNS])

			// Revoked: the generated objects go and the rest of the route is still synced (a Gateway event is sent).
			require.NoError(t, fakeClient.Delete(t.Context(), grant))
			readsWhileGranted := secretReads[secretNS]
			eventsBefore := len(eventCh.Ch)
			_, err = c.Reconcile(t.Context(), req)
			require.ErrorContains(t, err, notPermitted)
			requireConverged()
			require.Equal(t, readsWhileGranted, secretReads[secretNS], "no Secret may be read while denied")
			require.Greater(t, len(eventCh.Ch), eventsBefore, "the Gateway must still be synced")

			// A restart (a fresh controller on the same state) keeps the converged state and recreates nothing.
			_, err = NewMCPRouteController(fakeClient, kubeClient, logr.Discard(), eventCh.Ch).Reconcile(t.Context(), req)
			require.ErrorContains(t, err, notPermitted)
			requireConverged()
			require.Equal(t, readsWhileGranted, secretReads[secretNS])

			// Objects left behind by a controller that stopped before the revocation go on the first reconcile.
			// The credential Secret carries the controller reference it was created with: a Secret under
			// that name that the route does not control is never deleted.
			require.NoError(t, fakeClient.Create(t.Context(), &gwapiv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Name: mcpPerBackendRefHTTPRouteName(route.Name, "svc-granted"), Namespace: routeNS}}))
			require.NoError(t, fakeClient.Create(t.Context(), &egv1a1.HTTPRouteFilter{ObjectMeta: metav1.ObjectMeta{Name: mcpBackendRefFilterName(route, "svc-granted"), Namespace: routeNS}}))
			_, err = kubeClient.CoreV1().Secrets(routeNS).Create(t.Context(), &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name: mcpCredentialSecretName(route, "svc-granted"), Namespace: routeNS,
					OwnerReferences: []metav1.OwnerReference{{APIVersion: aigv1b1.SchemeGroupVersion.String(), Kind: "MCPRoute", Name: route.Name, UID: route.UID, Controller: ptr.To(true)}},
				},
				Data: map[string][]byte{egv1a1.InjectedCredentialKey: []byte("stale")},
			}, metav1.CreateOptions{})
			require.NoError(t, err)
			_, err = c.Reconcile(t.Context(), req)
			require.ErrorContains(t, err, notPermitted)
			requireConverged()

			// A Secret under that name that the route does not control stays: one without a controller
			// reference, and one that an earlier MCPRoute of the same name controlled.
			earlier := []metav1.OwnerReference{{APIVersion: aigv1b1.SchemeGroupVersion.String(), Kind: "MCPRoute", Name: route.Name, UID: "uid-earlier-route-a", Controller: ptr.To(true)}}
			for _, owners := range [][]metav1.OwnerReference{nil, earlier} {
				secrets := kubeClient.CoreV1().Secrets(routeNS)
				_, err = secrets.Create(t.Context(), &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: mcpCredentialSecretName(route, "svc-granted"), Namespace: routeNS, OwnerReferences: owners},
					Data:       map[string][]byte{egv1a1.InjectedCredentialKey: []byte("not-the-routes")},
				}, metav1.CreateOptions{})
				require.NoError(t, err)
				_, err = c.Reconcile(t.Context(), req)
				require.ErrorContains(t, err, notPermitted)
				kept, getErr := secrets.Get(t.Context(), mcpCredentialSecretName(route, "svc-granted"), metav1.GetOptions{})
				require.NoError(t, getErr)
				require.Equal(t, "not-the-routes", string(kept.Data[egv1a1.InjectedCredentialKey]))
				require.NoError(t, secrets.Delete(t.Context(), kept.Name, metav1.DeleteOptions{}))
			}
			requireConverged()

			// Granted again, narrowed to another Secret name, restored.
			grant = mcpRouteSecretGrant(secretNS, routeNS, "some-secret")
			require.NoError(t, fakeClient.Create(t.Context(), grant))
			_, err = c.Reconcile(t.Context(), req)
			require.NoError(t, err)
			requireGranted()

			updateGrant := func(mutate func(*gwapiv1b1.ReferenceGrant)) {
				t.Helper()
				var current gwapiv1b1.ReferenceGrant
				require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(grant), &current))
				mutate(&current)
				require.NoError(t, fakeClient.Update(t.Context(), &current))
			}
			updateGrant(func(g *gwapiv1b1.ReferenceGrant) { g.Spec.To[0].Name = ptr.To(gwapiv1b1.ObjectName("another-secret")) })
			_, err = c.Reconcile(t.Context(), req)
			require.ErrorContains(t, err, notPermitted)
			requireConverged()
			updateGrant(func(g *gwapiv1b1.ReferenceGrant) { g.Spec.To[0].Name = ptr.To(gwapiv1b1.ObjectName("some-secret")) })
			_, err = c.Reconcile(t.Context(), req)
			require.NoError(t, err)
			requireGranted()
		})
	}
}

// TestMCPRouteController_Reconcile_SecretRefGrantRevokedAfterFailingBackend verifies that a revoked
// backend converges even when a backend earlier in the spec has an unrelated persistent error that stops
// the per-backend loop, that the failing backend keeps its last good objects, and that the status
// reports the denial next to that error.
func TestMCPRouteController_Reconcile_SecretRefGrantRevokedAfterFailingBackend(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexesForMCP(t)
	kubeClient := fakekube.NewClientset(
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "broken-secret", Namespace: "default"}, Data: map[string][]byte{"apiKey": []byte("broken-value")}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "some-secret", Namespace: "shared"}, Data: map[string][]byte{"apiKey": []byte("shared-value")}},
	)
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	c := NewMCPRouteController(fakeClient, kubeClient, logr.Discard(), eventCh.Ch)
	require.NoError(t, fakeClient.Create(t.Context(), &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "default"}}))
	route := &aigv1b1.MCPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "route-a", Namespace: "default"},
		Spec: aigv1b1.MCPRouteSpec{
			ParentRefs: []gwapiv1.ParentReference{{Name: "gw"}},
			BackendRefs: []aigv1b1.MCPRouteBackendRef{
				mcpRouteSecretRefBackend("svc-broken", "default", "", "broken-secret"),
				mcpRouteSecretRefBackend("svc-revoked", "default", "shared", "some-secret"),
			},
		},
	}
	require.NoError(t, fakeClient.Create(t.Context(), route))
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(route)}
	grant := mcpRouteSecretGrant("shared", "default", "some-secret")
	require.NoError(t, fakeClient.Create(t.Context(), grant))
	_, err := c.Reconcile(t.Context(), req)
	require.NoError(t, err)
	requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-broken", true, "Bearer broken-value")
	requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-revoked", true, "Bearer shared-value")

	// The same-namespace Secret of the first backend disappears and the grant of the second is revoked.
	require.NoError(t, kubeClient.CoreV1().Secrets("default").Delete(t.Context(), "broken-secret", metav1.DeleteOptions{}))
	require.NoError(t, fakeClient.Delete(t.Context(), grant))
	_, err = c.Reconcile(t.Context(), req)
	require.ErrorContains(t, err, `failed to get secret for API key: secrets "broken-secret" not found`)
	require.ErrorContains(t, err, notPermittedMessage("svc-revoked", "default", "some-secret", "shared"))
	var notPermitted *ReferenceNotPermittedError
	require.ErrorAs(t, err, &notPermitted, "the joined error must still unwrap to the denial")
	requireMCPRouteCondition(t, fakeClient, route, aigv1b1.ConditionTypeNotAccepted, `secrets "broken-secret" not found`, notPermittedMessage("svc-revoked", "default", "some-secret", "shared"))
	requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-revoked", false, "")
	requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-broken", true, "Bearer broken-value")
}

// TestMCPRouteController_Reconcile_NonGrantErrorsKeepResources verifies the stated non-goal: every error
// other than a denied ReferenceGrant keeps the objects of the last successful reconcile, and a failed
// cleanup of a denied backend is retried by the next reconcile.
func TestMCPRouteController_Reconcile_NonGrantErrorsKeepResources(t *testing.T) {
	type fixture struct {
		fakeClient client.Client
		kubeClient *fakekube.Clientset
		c          *MCPRouteController
		route      *aigv1b1.MCPRoute
		req        reconcile.Request
		grant      *gwapiv1b1.ReferenceGrant
	}
	// newGrantedFixture reconciles a route with a granted cross-namespace backend and a same-namespace
	// backend to the Accepted state.
	newGrantedFixture := func(t *testing.T) fixture {
		t.Helper()
		f := fixture{
			fakeClient: requireNewFakeClientWithIndexesForMCP(t),
			kubeClient: fakekube.NewClientset(
				&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "some-secret", Namespace: "shared"}, Data: map[string][]byte{"apiKey": []byte("shared-value")}},
				&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "local-secret", Namespace: "default"}, Data: map[string][]byte{"apiKey": []byte("local-value")}},
			),
		}
		eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
		f.c = NewMCPRouteController(f.fakeClient, f.kubeClient, logr.Discard(), eventCh.Ch)
		require.NoError(t, f.fakeClient.Create(t.Context(), &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "default"}}))
		f.route = &aigv1b1.MCPRoute{
			ObjectMeta: metav1.ObjectMeta{Name: "route-a", Namespace: "default"},
			Spec: aigv1b1.MCPRouteSpec{
				ParentRefs: []gwapiv1.ParentReference{{Name: "gw"}},
				BackendRefs: []aigv1b1.MCPRouteBackendRef{
					mcpRouteSecretRefBackend("svc-a", "default", "shared", "some-secret"),
					mcpRouteSecretRefBackend("svc-local", "default", "", "local-secret"),
				},
			},
		}
		require.NoError(t, f.fakeClient.Create(t.Context(), f.route))
		f.req = reconcile.Request{NamespacedName: client.ObjectKeyFromObject(f.route)}
		f.grant = mcpRouteSecretGrant("shared", "default", "some-secret")
		require.NoError(t, f.fakeClient.Create(t.Context(), f.grant))
		_, err := f.c.Reconcile(t.Context(), f.req)
		require.NoError(t, err)
		requirePerBackendResources(t, f.fakeClient, f.kubeClient, f.route, "svc-a", true, "Bearer shared-value")
		requirePerBackendResources(t, f.fakeClient, f.kubeClient, f.route, "svc-local", true, "Bearer local-value")
		return f
	}

	t.Run("transient error reading the referenced Secret", func(t *testing.T) {
		f := newGrantedFixture(t)
		failing := true
		f.kubeClient.PrependReactor("get", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
			if failing && a.GetNamespace() == "shared" {
				return true, nil, apierrors.NewInternalError(errors.New("apiserver unavailable"))
			}
			return false, nil, nil
		})
		_, err := f.c.Reconcile(t.Context(), f.req)
		require.ErrorContains(t, err, "failed to get secret for API key")
		require.ErrorContains(t, err, "apiserver unavailable")
		requireMCPRouteCondition(t, f.fakeClient, f.route, aigv1b1.ConditionTypeNotAccepted, "apiserver unavailable")
		requirePerBackendResources(t, f.fakeClient, f.kubeClient, f.route, "svc-a", true, "Bearer shared-value")
		requirePerBackendResources(t, f.fakeClient, f.kubeClient, f.route, "svc-local", true, "Bearer local-value")
		failing = false
		_, err = f.c.Reconcile(t.Context(), f.req)
		require.NoError(t, err)
		requireMCPRouteCondition(t, f.fakeClient, f.route, aigv1b1.ConditionTypeAccepted)
	})

	t.Run("referenced Secret deleted while granted", func(t *testing.T) {
		f := newGrantedFixture(t)
		require.NoError(t, f.kubeClient.CoreV1().Secrets("shared").Delete(t.Context(), "some-secret", metav1.DeleteOptions{}))
		_, err := f.c.Reconcile(t.Context(), f.req)
		require.ErrorContains(t, err, `secrets "some-secret" not found`)
		requireMCPRouteCondition(t, f.fakeClient, f.route, aigv1b1.ConditionTypeNotAccepted, `secrets "some-secret" not found`)
		requirePerBackendResources(t, f.fakeClient, f.kubeClient, f.route, "svc-a", true, "Bearer shared-value")
	})

	t.Run("transient error listing ReferenceGrants", func(t *testing.T) {
		f := newGrantedFixture(t)
		inner, ok := f.fakeClient.(client.WithWatch)
		require.True(t, ok)
		failing := true
		listErr := errors.New("cache unavailable")
		c := NewMCPRouteController(interceptor.NewClient(inner, interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, isGrants := list.(*gwapiv1b1.ReferenceGrantList); isGrants && failing {
					return listErr
				}
				return cl.List(ctx, list, opts...)
			},
		}), f.kubeClient, logr.Discard(), internaltesting.NewControllerEventChan[*gwapiv1.Gateway]().Ch)
		_, err := c.Reconcile(t.Context(), f.req)
		require.ErrorContains(t, err, "failed to validate the Secret reference of backend svc-a")
		require.ErrorIs(t, err, listErr)
		requireMCPRouteCondition(t, f.fakeClient, f.route, aigv1b1.ConditionTypeNotAccepted, "cache unavailable")
		requirePerBackendResources(t, f.fakeClient, f.kubeClient, f.route, "svc-a", true, "Bearer shared-value")
		requirePerBackendResources(t, f.fakeClient, f.kubeClient, f.route, "svc-local", true, "Bearer local-value")
		failing = false
		_, err = c.Reconcile(t.Context(), f.req)
		require.NoError(t, err)
		requireMCPRouteCondition(t, f.fakeClient, f.route, aigv1b1.ConditionTypeAccepted)
	})

	t.Run("failed cleanup of a denied backend is retried", func(t *testing.T) {
		f := newGrantedFixture(t)
		credName := mcpCredentialSecretName(f.route, "svc-a")
		failing := true
		f.kubeClient.PrependReactor("delete", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
			if del, ok := a.(k8stesting.DeleteAction); ok && failing && del.GetName() == credName {
				return true, nil, apierrors.NewInternalError(errors.New("apiserver unavailable"))
			}
			return false, nil, nil
		})
		require.NoError(t, f.fakeClient.Delete(t.Context(), f.grant))
		_, err := f.c.Reconcile(t.Context(), f.req)
		require.ErrorContains(t, err, "failed to delete the resources of backend svc-a")
		require.ErrorContains(t, err, "failed to delete credential secret "+credName)
		var httpRoute gwapiv1.HTTPRoute
		require.True(t, apierrors.IsNotFound(f.fakeClient.Get(t.Context(), client.ObjectKey{Name: mcpPerBackendRefHTTPRouteName(f.route.Name, "svc-a"), Namespace: "default"}, &httpRoute)))
		_, err = f.kubeClient.CoreV1().Secrets("default").Get(t.Context(), credName, metav1.GetOptions{})
		require.NoError(t, err, "the credential Secret could not be deleted yet")
		// The next reconcile finishes the cleanup and reports the denial.
		failing = false
		_, err = f.c.Reconcile(t.Context(), f.req)
		require.ErrorContains(t, err, "backend svc-a: cross-namespace reference from MCPRoute in namespace default to Secret some-secret in namespace shared is not permitted")
		requirePerBackendResources(t, f.fakeClient, f.kubeClient, f.route, "svc-a", false, "")
		requirePerBackendResources(t, f.fakeClient, f.kubeClient, f.route, "svc-local", true, "Bearer local-value")
	})
}

// TestMCPRouteController_Reconcile_DeniedRouteDeleted verifies that deleting an MCPRoute with a denied
// backend still runs the finalizer path only: no error, the route and the shared Backend are gone.
func TestMCPRouteController_Reconcile_DeniedRouteDeleted(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexesForMCP(t)
	kubeClient := fakekube.NewClientset()
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	c := NewMCPRouteController(fakeClient, kubeClient, logr.Discard(), eventCh.Ch)
	require.NoError(t, fakeClient.Create(t.Context(), &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "default"}}))
	route := &aigv1b1.MCPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "route-a", Namespace: "default"},
		Spec: aigv1b1.MCPRouteSpec{
			ParentRefs:  []gwapiv1.ParentReference{{Name: "gw"}},
			BackendRefs: []aigv1b1.MCPRouteBackendRef{mcpRouteSecretRefBackend("svc-a", "default", "shared", "some-secret")},
		},
	}
	require.NoError(t, fakeClient.Create(t.Context(), route))
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(route)}
	_, err := c.Reconcile(t.Context(), req)
	require.ErrorContains(t, err, "is not permitted")
	var current aigv1b1.MCPRoute
	require.NoError(t, fakeClient.Get(t.Context(), req.NamespacedName, &current))
	require.Contains(t, current.Finalizers, aiGatewayControllerFinalizer)

	require.NoError(t, fakeClient.Delete(t.Context(), &current))
	_, err = c.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.True(t, apierrors.IsNotFound(fakeClient.Get(t.Context(), req.NamespacedName, &current)))
	var sharedBackend egv1a1.Backend
	require.True(t, apierrors.IsNotFound(fakeClient.Get(t.Context(), client.ObjectKey{Name: internalapi.MCPProxyBackendName, Namespace: "default"}, &sharedBackend)))
}

// notPermittedMessage is the error and status text for a backend whose cross-namespace secretRef has
// no ReferenceGrant: "backend <name>: " followed by the ReferenceNotPermittedError.
func notPermittedMessage(backend, routeNamespace, secretName, secretNamespace string) string {
	return fmt.Sprintf("backend %s: %s", backend, (&ReferenceNotPermittedError{
		FromGroup: string(aiServiceBackendGroup), FromKind: mcpRouteKind, FromNamespace: routeNamespace,
		TargetGroup: string(secretGroup), TargetKind: secretKind, TargetName: secretName, TargetNamespace: secretNamespace,
	}).Error())
}

// TestMCPRouteController_Reconcile_CollidingBackendLeavesTheOtherRouteAlone verifies that a backend
// whose derived object names collide with another MCPRoute's backend never deletes or rewrites that
// route's objects: route "github-mcp" with backend "prod" and route "github" with backend "mcp-prod"
// both derive "<prefix>github-mcp-prod". The colliding backend fails with its denial or with an error
// that names the collision, and the first route keeps its HTTPRoute, its HTTPRouteFilter with the
// credential injection, and its credential value on every retry.
func TestMCPRouteController_Reconcile_CollidingBackendLeavesTheOtherRouteAlone(t *testing.T) {
	tests := []struct {
		name      string
		colliding aigv1b1.MCPRouteBackendRef
		expError  string
	}{
		{
			name:      "denied cross-namespace secretRef",
			colliding: mcpRouteSecretRefBackend("mcp-prod", "default", "shared", "token-b"),
			expError:  notPermittedMessage("mcp-prod", "default", "token-b", "shared"),
		},
		{
			name:      "readable secretRef",
			colliding: mcpRouteSecretRefBackend("mcp-prod", "default", "", "token-b"),
			expError:  "credential secret ai-eg-mcp-cred-github-mcp-prod is controlled by another MCPRoute",
		},
		{
			name: "inline key with the default injection policy",
			colliding: aigv1b1.MCPRouteBackendRef{
				BackendObjectReference: gwapiv1.BackendObjectReference{Name: "mcp-prod", Namespace: ptr.To(gwapiv1.Namespace("default"))},
				SecurityPolicy:         &aigv1b1.MCPBackendSecurityPolicy{APIKey: &aigv1b1.MCPBackendAPIKey{Inline: ptr.To("b-value")}},
			},
			expError: "HTTPRouteFilter ai-eg-mcp-brf-github-mcp-prod is controlled by another MCPRoute",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := requireNewFakeClientWithIndexesForMCP(t)
			kubeClient := fakekube.NewClientset(
				&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "token-a", Namespace: "default"}, Data: map[string][]byte{"apiKey": []byte("a-value")}},
				&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "token-b", Namespace: "default"}, Data: map[string][]byte{"apiKey": []byte("b-value")}},
				&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "token-b", Namespace: "shared"}, Data: map[string][]byte{"apiKey": []byte("shared-b-value")}},
			)
			eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
			c := NewMCPRouteController(fakeClient, kubeClient, logr.Discard(), eventCh.Ch)
			require.NoError(t, fakeClient.Create(t.Context(), &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "default"}}))
			newRoute := func(name string, backend aigv1b1.MCPRouteBackendRef) *aigv1b1.MCPRoute {
				return &aigv1b1.MCPRoute{
					ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID("uid-" + name)},
					Spec:       aigv1b1.MCPRouteSpec{ParentRefs: []gwapiv1.ParentReference{{Name: "gw"}}, BackendRefs: []aigv1b1.MCPRouteBackendRef{backend}},
				}
			}
			first := newRoute("github-mcp", mcpRouteSecretRefBackend("prod", "default", "", "token-a"))
			second := newRoute("github", tt.colliding)
			require.Equal(t, mcpPerBackendRefHTTPRouteName(first.Name, "prod"), mcpPerBackendRefHTTPRouteName(second.Name, "mcp-prod"))
			require.NoError(t, fakeClient.Create(t.Context(), first))
			require.NoError(t, fakeClient.Create(t.Context(), second))

			_, err := c.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(first)})
			require.NoError(t, err)
			requireFirstIntact := func() {
				t.Helper()
				requirePerBackendResources(t, fakeClient, kubeClient, first, "prod", true, "Bearer a-value")
				var filter egv1a1.HTTPRouteFilter
				require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKey{Name: mcpBackendRefFilterName(first, "prod"), Namespace: "default"}, &filter))
				require.NotNil(t, filter.Spec.CredentialInjection, "the first route's filter must keep its credential injection")
				require.Equal(t, mcpCredentialSecretName(first, "prod"), string(filter.Spec.CredentialInjection.Credential.ValueRef.Name))
			}
			requireFirstIntact()

			// The second route fails on every reconcile and every reconcile must leave the first route alone.
			for range 2 {
				_, err = c.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(second)})
				require.ErrorContains(t, err, tt.expError)
				requireFirstIntact()
			}
			requireMCPRouteCondition(t, fakeClient, second, aigv1b1.ConditionTypeNotAccepted, tt.expError)
		})
	}
}

// TestMCPRouteController_ensureCredentialSecret_NotControlledByTheRoute verifies that a key copied from a
// Secret in another namespace is written only into a credential Secret shaped like the ones the controller
// creates: controlled by the MCPRoute, with no other owner and no finalizer. Any other Secret under the
// managed name is left as it is and the write fails. A key from the route's own namespace and an inline key
// are written into a Secret with no controller reference.
func TestMCPRouteController_ensureCredentialSecret_NotControlledByTheRoute(t *testing.T) {
	const routeNS, secretNS, name = "default", "shared", "managed"
	route := &aigv1b1.MCPRoute{ObjectMeta: metav1.ObjectMeta{Name: "route-a", Namespace: routeNS, UID: "uid-route-a"}}
	controlledBy := func(name string, uid types.UID) []metav1.OwnerReference {
		return []metav1.OwnerReference{{APIVersion: aigv1b1.SchemeGroupVersion.String(), Kind: "MCPRoute", Name: name, UID: uid, Controller: ptr.To(true)}}
	}
	crossNamespace := &aigv1b1.MCPBackendAPIKey{SecretRef: &gwapiv1.SecretObjectReference{Name: "some-secret", Namespace: ptr.To(gwapiv1.Namespace(secretNS))}}
	const notControlled = "credential secret managed must be controlled by this MCPRoute, with no other owner and no finalizers, before the key copied from shared/some-secret is written into it"
	tests := []struct {
		name       string
		owners     []metav1.OwnerReference
		finalizers []string
		// existing, labels and annotations make up the Secret before the call; existing defaults to "existing".
		existing    string
		labels      map[string]string
		annotations map[string]string
		apiKey      *aigv1b1.MCPBackendAPIKey
		// wantCredential is the value the Secret holds after the call.
		wantCredential string
		wantErr        string
		// wantLabels and wantAnnotations, when set, are the Secret's labels and annotations after a write.
		wantLabels      map[string]string
		wantAnnotations map[string]string
	}{
		{
			name:           "cross-namespace key, no controller reference",
			apiKey:         crossNamespace,
			wantCredential: "existing",
			wantErr:        notControlled,
		},
		{
			name:           "cross-namespace key, owners that are not controllers",
			owners:         []metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: "cm", UID: "uid-cm"}},
			apiKey:         crossNamespace,
			wantCredential: "existing",
			wantErr:        notControlled,
		},
		{
			name:           "cross-namespace key, owned by the route without being its controller",
			owners:         []metav1.OwnerReference{{APIVersion: aigv1b1.SchemeGroupVersion.String(), Kind: "MCPRoute", Name: "route-a", UID: "uid-route-a"}},
			apiKey:         crossNamespace,
			wantCredential: "existing",
			wantErr:        notControlled,
		},
		{
			name:           "cross-namespace key, controlled by an earlier MCPRoute of the same name",
			owners:         controlledBy("route-a", "uid-earlier-route-a"),
			apiKey:         crossNamespace,
			wantCredential: "existing",
			wantErr:        notControlled,
		},
		{
			name:           "cross-namespace key, controlled by an earlier MCPRoute of the same name, already holding the copy and its record",
			owners:         controlledBy("route-a", "uid-earlier-route-a"),
			existing:       "Bearer shared-value",
			labels:         map[string]string{mcpAPIKeyCopyLabelKey: "true"},
			annotations:    map[string]string{mcpAPIKeySecretAnnotationKey: "shared/some-secret"},
			apiKey:         crossNamespace,
			wantCredential: "Bearer shared-value",
			wantErr:        notControlled,
		},
		{
			name:           "cross-namespace key, controlled by another MCPRoute",
			owners:         controlledBy("route-b", "uid-route-b"),
			apiKey:         crossNamespace,
			wantCredential: "existing",
			wantErr:        "credential secret managed is controlled by another MCPRoute",
		},
		{
			name:           "cross-namespace key, controlled by the route and owned by another object as well",
			owners:         append(controlledBy("route-a", "uid-route-a"), metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "cm", UID: "uid-cm"}),
			apiKey:         crossNamespace,
			wantCredential: "existing",
			wantErr:        notControlled,
		},
		{
			name:           "cross-namespace key, controlled by the route, with a finalizer",
			owners:         controlledBy("route-a", "uid-route-a"),
			finalizers:     []string{"example.com/hold"},
			apiKey:         crossNamespace,
			wantCredential: "existing",
			wantErr:        notControlled,
		},
		{
			name:            "cross-namespace key, controlled by the route",
			owners:          controlledBy("route-a", "uid-route-a"),
			apiKey:          crossNamespace,
			wantCredential:  "Bearer shared-value",
			wantLabels:      map[string]string{mcpAPIKeyCopyLabelKey: "true"},
			wantAnnotations: map[string]string{mcpAPIKeySecretAnnotationKey: "shared/some-secret"},
		},
		{
			name:            "cross-namespace key, controlled by the route, with labels and annotations of its own, replaced on the write",
			owners:          controlledBy("route-a", "uid-route-a"),
			labels:          map[string]string{"example.com/team": "team-a"},
			annotations:     map[string]string{"example.com/note": "added by hand"},
			apiKey:          crossNamespace,
			wantCredential:  "Bearer shared-value",
			wantLabels:      map[string]string{mcpAPIKeyCopyLabelKey: "true"},
			wantAnnotations: map[string]string{mcpAPIKeySecretAnnotationKey: "shared/some-secret"},
		},
		{
			name:           "same-namespace key, no controller reference",
			apiKey:         &aigv1b1.MCPBackendAPIKey{SecretRef: &gwapiv1.SecretObjectReference{Name: "some-secret"}},
			wantCredential: "Bearer route-ns-value",
		},
		{
			name:            "same-namespace key, no controller reference, with labels and annotations of its own",
			labels:          map[string]string{"example.com/team": "team-a"},
			annotations:     map[string]string{"example.com/note": "added by hand"},
			apiKey:          &aigv1b1.MCPBackendAPIKey{SecretRef: &gwapiv1.SecretObjectReference{Name: "some-secret"}},
			wantCredential:  "Bearer route-ns-value",
			wantLabels:      map[string]string{"example.com/team": "team-a"},
			wantAnnotations: map[string]string{"example.com/note": "added by hand"},
		},
		{
			name: "key from the route's own namespace named explicitly, no controller reference",
			apiKey: &aigv1b1.MCPBackendAPIKey{SecretRef: &gwapiv1.SecretObjectReference{
				Name: "some-secret", Namespace: ptr.To(gwapiv1.Namespace(routeNS)),
			}},
			wantCredential: "Bearer route-ns-value",
		},
		{
			name: "inline key with injection policy IfNotPresent, no controller reference",
			apiKey: &aigv1b1.MCPBackendAPIKey{
				Inline: ptr.To("inline-key"), InjectionPolicy: ptr.To(aigv1b1.MCPBackendAPIKeyInjectionIfNotPresent),
			},
			wantCredential: "Bearer inline-key",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := requireNewFakeClientWithIndexesForMCP(t)
			require.NoError(t, c.Create(t.Context(), mcpRouteSecretGrant(secretNS, routeNS, "some-secret")))
			kubeClient := fakekube.NewClientset(
				&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "some-secret", Namespace: routeNS}, Data: map[string][]byte{"apiKey": []byte("route-ns-value")}},
				&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "some-secret", Namespace: secretNS}, Data: map[string][]byte{"apiKey": []byte("shared-value")}},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name: name, Namespace: routeNS, OwnerReferences: tt.owners, Finalizers: tt.finalizers,
						Labels: tt.labels, Annotations: tt.annotations,
					},
					Data: map[string][]byte{egv1a1.InjectedCredentialKey: []byte(cmp.Or(tt.existing, "existing"))},
				},
			)
			ctrlr := NewMCPRouteController(c, kubeClient, logr.Discard(), internaltesting.NewControllerEventChan[*gwapiv1.Gateway]().Ch)

			err := ctrlr.ensureCredentialSecret(t.Context(), name, route, tt.apiKey)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			secret, err := kubeClient.CoreV1().Secrets(routeNS).Get(t.Context(), name, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, tt.wantCredential, string(secret.Data[egv1a1.InjectedCredentialKey]))
			require.Equal(t, tt.owners, secret.OwnerReferences, "the owners must not change")
			require.Equal(t, tt.finalizers, secret.Finalizers, "the finalizers must not change")
			if tt.wantErr != "" {
				require.Equal(t, tt.labels, secret.Labels, "a refused write must leave the Secret as it was")
				require.Equal(t, tt.annotations, secret.Annotations, "a refused write must leave the Secret as it was")
			}
			if tt.wantLabels != nil {
				require.Equal(t, tt.wantLabels, secret.Labels)
				require.Equal(t, tt.wantAnnotations, secret.Annotations)
			}
		})
	}
}

// TestMCPRouteController_Reconcile_CrossNamespaceKeyNeedsAControlledSecret verifies that a Secret under the
// managed name that the route does not control never receives the key copied from another namespace, so
// nothing of the key is left in it when the grant is revoked. Once that Secret is gone, the backend is set up
// with a Secret the route controls, and that copy is deleted when the grant is deleted.
func TestMCPRouteController_Reconcile_CrossNamespaceKeyNeedsAControlledSecret(t *testing.T) {
	const routeNS, secretNS = "default", "shared"
	fakeClient := requireNewFakeClientWithIndexesForMCP(t)
	kubeClient := fakekube.NewClientset(
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "some-secret", Namespace: secretNS}, Data: map[string][]byte{"apiKey": []byte("shared-value")}},
	)
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	c := NewMCPRouteController(fakeClient, kubeClient, logr.Discard(), eventCh.Ch)
	require.NoError(t, fakeClient.Create(t.Context(), &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: routeNS}}))
	route := &aigv1b1.MCPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "route-a", Namespace: routeNS, UID: "uid-route-a"},
		Spec: aigv1b1.MCPRouteSpec{
			ParentRefs:  []gwapiv1.ParentReference{{Name: "gw"}},
			BackendRefs: []aigv1b1.MCPRouteBackendRef{mcpRouteSecretRefBackend("svc-a", routeNS, secretNS, "some-secret")},
		},
	}
	require.NoError(t, fakeClient.Create(t.Context(), route))
	grant := mcpRouteSecretGrant(secretNS, routeNS, "some-secret")
	require.NoError(t, fakeClient.Create(t.Context(), grant))
	secrets := kubeClient.CoreV1().Secrets(routeNS)
	credName := mcpCredentialSecretName(route, "svc-a")
	_, err := secrets.Create(t.Context(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: credName, Namespace: routeNS},
		Data:       map[string][]byte{egv1a1.InjectedCredentialKey: []byte("existing")},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(route)}
	requireUntouched := func() {
		t.Helper()
		secret, getErr := secrets.Get(t.Context(), credName, metav1.GetOptions{})
		require.NoError(t, getErr)
		require.Equal(t, "existing", string(secret.Data[egv1a1.InjectedCredentialKey]))
		require.Empty(t, secret.OwnerReferences)
	}

	_, err = c.Reconcile(t.Context(), req)
	const notControlled = "credential secret ai-eg-mcp-cred-route-a-svc-a must be controlled by this MCPRoute, with no other owner and no finalizers"
	require.ErrorContains(t, err, notControlled)
	requireMCPRouteCondition(t, fakeClient, route, aigv1b1.ConditionTypeNotAccepted, notControlled)
	requireUntouched()

	// Revoked: nothing was copied, and the Secret the route does not control is kept as it is.
	require.NoError(t, fakeClient.Delete(t.Context(), grant))
	_, err = c.Reconcile(t.Context(), req)
	require.ErrorContains(t, err, "is not permitted")
	requireUntouched()

	// Granted again once that Secret is gone: the copy is in a Secret the route controls, and it is deleted
	// when the grant is deleted.
	require.NoError(t, secrets.Delete(t.Context(), credName, metav1.DeleteOptions{}))
	grant = mcpRouteSecretGrant(secretNS, routeNS, "some-secret")
	require.NoError(t, fakeClient.Create(t.Context(), grant))
	_, err = c.Reconcile(t.Context(), req)
	require.NoError(t, err)
	requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-a", true, "Bearer shared-value")
	require.NoError(t, fakeClient.Delete(t.Context(), grant))
	_, err = c.Reconcile(t.Context(), req)
	require.ErrorContains(t, err, "is not permitted")
	requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-a", false, "")
}

// TestMCPRouteController_deletePerBackendResources verifies which objects the per-backend cleanup
// removes. The HTTPRoute and the HTTPRouteFilter go when the MCPRoute controls them by name or when
// they have no controller reference, never when another object controls them, whether that is another
// MCPRoute, a same-named MCPRoute of another API group or another kind. The credential Secret goes
// only when this very MCPRoute (by UID) controls it.
func TestMCPRouteController_deletePerBackendResources(t *testing.T) {
	route := &aigv1b1.MCPRoute{ObjectMeta: metav1.ObjectMeta{Name: "route-a", Namespace: "default", UID: "uid-a"}}
	controller := func(apiVersion, kind, name string) *metav1.OwnerReference {
		return &metav1.OwnerReference{APIVersion: apiVersion, Kind: kind, Name: name, UID: types.UID("uid-" + name), Controller: ptr.To(true)}
	}
	tests := []struct {
		name string
		// owner becomes the controller reference of the three objects; nil leaves them without one.
		owner *metav1.OwnerReference
		// expDeleted is about the HTTPRoute and the HTTPRouteFilter, expSecretDeleted about the Secret.
		expDeleted, expSecretDeleted bool
	}{
		{name: "controlled by the route", owner: &metav1.OwnerReference{APIVersion: aigv1b1.SchemeGroupVersion.String(), Kind: "MCPRoute", Name: "route-a", UID: "uid-a", Controller: ptr.To(true)}, expDeleted: true, expSecretDeleted: true},
		{name: "controlled by an earlier MCPRoute of the same name", owner: &metav1.OwnerReference{APIVersion: aigv1b1.SchemeGroupVersion.String(), Kind: "MCPRoute", Name: "route-a", UID: "uid-previous", Controller: ptr.To(true)}, expDeleted: true},
		{name: "no controller reference", expDeleted: true},
		{name: "controlled by another route", owner: controller(aigv1b1.SchemeGroupVersion.String(), "MCPRoute", "route-b")},
		{name: "controlled by a same-named MCPRoute of another API group", owner: controller("other.example.com/v1", "MCPRoute", "route-a")},
		{name: "controlled by another kind", owner: controller("apps/v1", "Deployment", "route-a")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := requireNewFakeClientWithIndexesForMCP(t)
			kubeClient := fakekube.NewClientset()
			c := NewMCPRouteController(fakeClient, kubeClient, logr.Discard(), internaltesting.NewControllerEventChan[*gwapiv1.Gateway]().Ch)
			meta := func(name string) metav1.ObjectMeta {
				m := metav1.ObjectMeta{Name: name, Namespace: route.Namespace}
				if tt.owner != nil {
					m.OwnerReferences = []metav1.OwnerReference{*tt.owner}
				}
				return m
			}
			httpRouteName := mcpPerBackendRefHTTPRouteName(route.Name, "svc")
			require.NoError(t, fakeClient.Create(t.Context(), &gwapiv1.HTTPRoute{ObjectMeta: meta(httpRouteName)}))
			require.NoError(t, fakeClient.Create(t.Context(), &egv1a1.HTTPRouteFilter{ObjectMeta: meta(mcpBackendRefFilterName(route, "svc"))}))
			_, err := kubeClient.CoreV1().Secrets(route.Namespace).Create(t.Context(), &corev1.Secret{
				ObjectMeta: meta(mcpCredentialSecretName(route, "svc")),
				Data:       map[string][]byte{egv1a1.InjectedCredentialKey: []byte("kept")},
			}, metav1.CreateOptions{})
			require.NoError(t, err)

			requireState := func() {
				t.Helper()
				for name, obj := range map[string]client.Object{httpRouteName: &gwapiv1.HTTPRoute{}, mcpBackendRefFilterName(route, "svc"): &egv1a1.HTTPRouteFilter{}} {
					err := fakeClient.Get(t.Context(), client.ObjectKey{Name: name, Namespace: route.Namespace}, obj)
					require.Equalf(t, tt.expDeleted, apierrors.IsNotFound(err), "%T %s: %v", obj, name, err)
				}
				secret, err := kubeClient.CoreV1().Secrets(route.Namespace).Get(t.Context(), mcpCredentialSecretName(route, "svc"), metav1.GetOptions{})
				if tt.expSecretDeleted {
					require.Truef(t, apierrors.IsNotFound(err), "credential Secret: %v", err)
					return
				}
				require.NoError(t, err)
				require.Equal(t, "kept", string(secret.Data[egv1a1.InjectedCredentialKey]))
			}
			require.NoError(t, c.deletePerBackendResources(t.Context(), route, httpRouteName))
			requireState()
			// Repeating the call changes nothing.
			require.NoError(t, c.deletePerBackendResources(t.Context(), route, httpRouteName))
			requireState()
		})
	}
}

// TestMCPRouteController_deletePerBackendResources_KeepsReplacedObjects verifies the UID precondition:
// when the object the cleanup read has been replaced since (the read came from a cache, or another
// MCPRoute re-created the object in between), the API server answers Conflict and the replacement
// survives. The interceptors play the cache (stale UID on reads) and the API server (precondition
// check on deletes).
func TestMCPRouteController_deletePerBackendResources_KeepsReplacedObjects(t *testing.T) {
	route := &aigv1b1.MCPRoute{ObjectMeta: metav1.ObjectMeta{Name: "route-a", Namespace: "default", UID: "uid-a"}}
	inner, ok := requireNewFakeClientWithIndexesForMCP(t).(client.WithWatch)
	require.True(t, ok)
	conflict := func(name string) error {
		return apierrors.NewConflict(schema.GroupResource{Resource: "objects"}, name, errors.New("the UID in the precondition does not match the UID in record"))
	}
	fakeClient := interceptor.NewClient(inner, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			obj.SetUID("stale-" + obj.GetUID())
			return nil
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			live := obj.DeepCopyObject().(client.Object)
			if err := c.Get(ctx, client.ObjectKeyFromObject(obj), live); err != nil {
				return err
			}
			do := &client.DeleteOptions{}
			do.ApplyOptions(opts)
			if do.Preconditions != nil && do.Preconditions.UID != nil && *do.Preconditions.UID != live.GetUID() {
				return conflict(obj.GetName())
			}
			return c.Delete(ctx, obj, opts...)
		},
	})
	kubeClient := fakekube.NewClientset()
	secretsGVR := corev1.SchemeGroupVersion.WithResource("secrets")
	kubeClient.PrependReactor("get", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
		get := a.(k8stesting.GetAction)
		obj, err := kubeClient.Tracker().Get(secretsGVR, get.GetNamespace(), get.GetName())
		if err != nil {
			return true, nil, err
		}
		stale := obj.DeepCopyObject().(*corev1.Secret)
		stale.UID = "stale-" + stale.UID
		return true, stale, nil
	})
	kubeClient.PrependReactor("delete", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
		del := a.(k8stesting.DeleteActionImpl)
		obj, err := kubeClient.Tracker().Get(secretsGVR, del.GetNamespace(), del.GetName())
		if err != nil {
			return true, nil, err
		}
		if p := del.DeleteOptions.Preconditions; p != nil && p.UID != nil && *p.UID != obj.(*corev1.Secret).UID {
			return true, nil, conflict(del.GetName())
		}
		return false, nil, nil
	})
	c := NewMCPRouteController(fakeClient, kubeClient, logr.Discard(), internaltesting.NewControllerEventChan[*gwapiv1.Gateway]().Ch)
	owned := func(name string, uid types.UID) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: name, Namespace: route.Namespace, UID: uid, OwnerReferences: []metav1.OwnerReference{{
			APIVersion: aigv1b1.SchemeGroupVersion.String(), Kind: "MCPRoute", Name: route.Name, UID: route.UID, Controller: ptr.To(true),
		}}}
	}
	httpRouteName := mcpPerBackendRefHTTPRouteName(route.Name, "svc")
	require.NoError(t, fakeClient.Create(t.Context(), &gwapiv1.HTTPRoute{ObjectMeta: owned(httpRouteName, "uid-route")}))
	require.NoError(t, fakeClient.Create(t.Context(), &egv1a1.HTTPRouteFilter{ObjectMeta: owned(mcpBackendRefFilterName(route, "svc"), "uid-filter")}))
	_, err := kubeClient.CoreV1().Secrets(route.Namespace).Create(t.Context(), &corev1.Secret{
		ObjectMeta: owned(mcpCredentialSecretName(route, "svc"), "uid-secret"),
		Data:       map[string][]byte{egv1a1.InjectedCredentialKey: []byte("kept")},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	// Every delete is answered with Conflict, which the cleanup treats as "replaced, judged next time".
	require.NoError(t, c.deletePerBackendResources(t.Context(), route, httpRouteName))
	requirePerBackendResources(t, inner, kubeClient, route, "svc", true, "kept")
}

// TestMCPRouteController_deletePerBackendResources_Errors verifies that a failed read or delete of a
// per-backend object is returned, so that the reconcile is retried instead of reporting the backend
// as cleaned up, that the orphan cleanup passes the error on, and that the other two objects are
// deleted all the same.
func TestMCPRouteController_deletePerBackendResources_Errors(t *testing.T) {
	route := &aigv1b1.MCPRoute{ObjectMeta: metav1.ObjectMeta{Name: "route-a", Namespace: "default", UID: "uid-a"}}
	httpRouteName := mcpPerBackendRefHTTPRouteName(route.Name, "svc")
	filterName := mcpBackendRefFilterName(route, "svc")
	secretName := mcpCredentialSecretName(route, "svc")
	errInjected := errors.New("injected")
	tests := []struct {
		name string
		// failGet and failDelete name the object whose Get or Delete fails; "secret" is the credential Secret.
		failGet, failDelete string
		// expAlsoErr is the second error of a case in which two objects fail.
		expErr, expAlsoErr string
	}{
		{name: "HTTPRoute read", failGet: httpRouteName, expErr: "failed to get HTTPRoute " + httpRouteName},
		{name: "HTTPRoute delete", failDelete: httpRouteName, expErr: "failed to delete HTTPRoute " + httpRouteName},
		{name: "HTTPRouteFilter read", failGet: filterName, expErr: "failed to get HTTPRouteFilter " + filterName},
		{name: "HTTPRouteFilter delete", failDelete: filterName, expErr: "failed to delete HTTPRouteFilter " + filterName},
		{name: "credential Secret read", failGet: "secret", expErr: "failed to delete credential secret " + secretName},
		{name: "credential Secret delete", failDelete: "secret", expErr: "failed to delete credential secret " + secretName},
		{
			name: "HTTPRoute read and credential Secret delete", failGet: httpRouteName, failDelete: "secret",
			expErr: "failed to get HTTPRoute " + httpRouteName, expAlsoErr: "failed to delete credential secret " + secretName,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inner, ok := requireNewFakeClientWithIndexesForMCP(t).(client.WithWatch)
			require.True(t, ok)
			fakeClient := interceptor.NewClient(inner, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if key.Name == tt.failGet {
						return errInjected
					}
					return c.Get(ctx, key, obj, opts...)
				},
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if obj.GetName() == tt.failDelete {
						return errInjected
					}
					return c.Delete(ctx, obj, opts...)
				},
			})
			kubeClient := fakekube.NewClientset()
			for verb, fail := range map[string]string{"get": tt.failGet, "delete": tt.failDelete} {
				if fail == "secret" {
					kubeClient.PrependReactor(verb, "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
						return true, nil, errInjected
					})
				}
			}
			c := NewMCPRouteController(fakeClient, kubeClient, logr.Discard(), internaltesting.NewControllerEventChan[*gwapiv1.Gateway]().Ch)
			meta := func(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Name: name, Namespace: route.Namespace} }
			require.NoError(t, inner.Create(t.Context(), &gwapiv1.HTTPRoute{ObjectMeta: meta(httpRouteName)}))
			require.NoError(t, inner.Create(t.Context(), &egv1a1.HTTPRouteFilter{ObjectMeta: meta(filterName)}))
			secretMeta := meta(secretName)
			secretMeta.OwnerReferences = []metav1.OwnerReference{{APIVersion: aigv1b1.SchemeGroupVersion.String(), Kind: "MCPRoute", Name: route.Name, UID: route.UID, Controller: ptr.To(true)}}
			require.NoError(t, kubeClient.Tracker().Add(&corev1.Secret{ObjectMeta: secretMeta}))

			err := c.deleteOrphanedPerBackendResources(t.Context(), route, map[string]*gwapiv1.HTTPRoute{httpRouteName: {}})
			require.ErrorIs(t, err, errInjected)
			require.ErrorContains(t, err, tt.expErr)
			require.ErrorContains(t, err, tt.expAlsoErr)

			// Only the object whose read or delete failed is left.
			for name, obj := range map[string]client.Object{httpRouteName: &gwapiv1.HTTPRoute{}, filterName: &egv1a1.HTTPRouteFilter{}} {
				err = inner.Get(t.Context(), client.ObjectKey{Name: name, Namespace: route.Namespace}, obj)
				if name == tt.failGet || name == tt.failDelete {
					require.NoErrorf(t, err, "%s could not be deleted", name)
				} else {
					require.Truef(t, apierrors.IsNotFound(err), "%s must be deleted: %v", name, err)
				}
			}
			_, err = kubeClient.Tracker().Get(corev1.SchemeGroupVersion.WithResource("secrets"), route.Namespace, secretName)
			if tt.failGet == "secret" || tt.failDelete == "secret" {
				require.NoError(t, err, "the credential Secret could not be deleted")
			} else {
				require.Truef(t, apierrors.IsNotFound(err), "the credential Secret must be deleted: %v", err)
			}
		})
	}
}

func TestPerBackendObjectKind(t *testing.T) {
	require.Equal(t, "HTTPRoute", perBackendObjectKind(&gwapiv1.HTTPRoute{}))
	require.Equal(t, "HTTPRouteFilter", perBackendObjectKind(&egv1a1.HTTPRouteFilter{}))
	require.Equal(t, "*v1.Secret", perBackendObjectKind(&corev1.Secret{}))
}

// TestMCPRouteController_Reconcile_ManyDenialsFitTheStatus revokes the grant of routes whose backends
// all read the same foreign Secret. The CRD caps a condition message at 32768 characters, so the status
// lists the denials up to a limit and counts the rest; it must still turn NotAccepted. A route with one
// denial more than the limit lists them all. The fake client rejects longer messages the way the API
// server does.
func TestMCPRouteController_Reconcile_ManyDenialsFitTheStatus(t *testing.T) {
	const conditionMessageLimit = 32768
	for _, backends := range []int{maxReportedDenials + 1, 150} {
		t.Run(fmt.Sprintf("%d denied backends", backends), func(t *testing.T) {
			inner, ok := requireNewFakeClientWithIndexesForMCP(t).(client.WithWatch)
			require.True(t, ok)
			fakeClient := interceptor.NewClient(inner, interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					if route, ok := obj.(*aigv1b1.MCPRoute); ok {
						for i, cond := range route.Status.Conditions {
							if len(cond.Message) > conditionMessageLimit {
								return fmt.Errorf("status.conditions[%d].message: Too long: may not be more than %d bytes", i, conditionMessageLimit)
							}
						}
					}
					return c.SubResource(sub).Update(ctx, obj, opts...)
				},
			})
			kubeClient := fakekube.NewClientset(
				&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "some-secret", Namespace: "shared"}, Data: map[string][]byte{"apiKey": []byte("shared-value")}},
			)
			eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
			c := NewMCPRouteController(fakeClient, kubeClient, logr.Discard(), eventCh.Ch)
			require.NoError(t, fakeClient.Create(t.Context(), &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "default"}}))
			grant := mcpRouteSecretGrant("shared", "default", "")
			require.NoError(t, fakeClient.Create(t.Context(), grant))

			route := &aigv1b1.MCPRoute{
				ObjectMeta: metav1.ObjectMeta{Name: "route-a", Namespace: "default"},
				Spec:       aigv1b1.MCPRouteSpec{ParentRefs: []gwapiv1.ParentReference{{Name: "gw"}}},
			}
			for i := range backends {
				route.Spec.BackendRefs = append(route.Spec.BackendRefs,
					mcpRouteSecretRefBackend(gwapiv1.ObjectName(fmt.Sprintf("svc-%03d", i)), "default", "shared", "some-secret"))
			}
			require.NoError(t, fakeClient.Create(t.Context(), route))
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(route)}
			_, err := c.Reconcile(t.Context(), req)
			require.NoError(t, err)
			requireMCPRouteCondition(t, fakeClient, route, aigv1b1.ConditionTypeAccepted)

			require.NoError(t, fakeClient.Delete(t.Context(), grant))
			_, err = c.Reconcile(t.Context(), req)
			require.Error(t, err)
			var current aigv1b1.MCPRoute
			require.NoError(t, fakeClient.Get(t.Context(), req.NamespacedName, &current))
			require.Len(t, current.Status.Conditions, 1)
			cond := current.Status.Conditions[0]
			require.Equal(t, aigv1b1.ConditionTypeNotAccepted, cond.Type)
			require.LessOrEqual(t, len(cond.Message), conditionMessageLimit)
			if backends > maxReportedDenials+1 {
				require.Contains(t, cond.Message, fmt.Sprintf("backend svc-%03d: ", maxReportedDenials-1))
				require.NotContains(t, cond.Message, fmt.Sprintf("backend svc-%03d: ", maxReportedDenials))
				require.Contains(t, cond.Message, fmt.Sprintf("%d more backends have a Secret reference that is not permitted", backends-maxReportedDenials))
			} else {
				for i := range backends {
					require.Contains(t, cond.Message, fmt.Sprintf("backend svc-%03d: ", i))
				}
				require.NotContains(t, cond.Message, "more backends")
			}
			requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-000", false, "")
			requirePerBackendResources(t, fakeClient, kubeClient, route, gwapiv1.ObjectName(fmt.Sprintf("svc-%03d", backends-1)), false, "")
		})
	}
}

// TestMCPRouteController_Reconcile_SweepErrorKeepsEarlierDenials verifies that when the revocation
// sweep fails on a later backend, the denials it already acted on stay in the error and the status:
// their objects are gone, so the status must say why.
func TestMCPRouteController_Reconcile_SweepErrorKeepsEarlierDenials(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexesForMCP(t)
	kubeClient := fakekube.NewClientset(
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "some-secret", Namespace: "shared"}, Data: map[string][]byte{"apiKey": []byte("shared-value")}},
	)
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	c := NewMCPRouteController(fakeClient, kubeClient, logr.Discard(), eventCh.Ch)
	require.NoError(t, fakeClient.Create(t.Context(), &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "default"}}))
	route := &aigv1b1.MCPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "route-a", Namespace: "default"},
		Spec: aigv1b1.MCPRouteSpec{
			ParentRefs: []gwapiv1.ParentReference{{Name: "gw"}},
			BackendRefs: []aigv1b1.MCPRouteBackendRef{
				mcpRouteSecretRefBackend("svc-a", "default", "shared", "some-secret"),
				mcpRouteSecretRefBackend("svc-b", "default", "shared", "some-secret"),
			},
		},
	}
	require.NoError(t, fakeClient.Create(t.Context(), route))
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(route)}
	grant := mcpRouteSecretGrant("shared", "default", "")
	require.NoError(t, fakeClient.Create(t.Context(), grant))
	_, err := c.Reconcile(t.Context(), req)
	require.NoError(t, err)

	// The grant goes and svc-b's credential Secret cannot be deleted for a while.
	failing := true
	credB := mcpCredentialSecretName(route, "svc-b")
	kubeClient.PrependReactor("delete", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if del, ok := a.(k8stesting.DeleteAction); ok && failing && del.GetName() == credB {
			return true, nil, apierrors.NewInternalError(errors.New("apiserver unavailable"))
		}
		return false, nil, nil
	})
	require.NoError(t, fakeClient.Delete(t.Context(), grant))
	_, err = c.Reconcile(t.Context(), req)
	deniedA := notPermittedMessage("svc-a", "default", "some-secret", "shared")
	require.ErrorContains(t, err, "failed to delete the resources of backend svc-b")
	require.ErrorContains(t, err, deniedA)
	requireMCPRouteCondition(t, fakeClient, route, aigv1b1.ConditionTypeNotAccepted, "failed to delete the resources of backend svc-b", deniedA)
	requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-a", false, "")

	failing = false
	_, err = c.Reconcile(t.Context(), req)
	require.ErrorContains(t, err, deniedA)
	require.ErrorContains(t, err, notPermittedMessage("svc-b", "default", "some-secret", "shared"))
	requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-b", false, "")
}

// TestMCPRouteController_Reconcile_SweepErrorKeepsSweeping verifies that an error of the revocation
// sweep on one backend, a grant lookup or a cleanup that fails, does not keep the backends after it from
// being checked: a later backend that lost its grant converges, and the error is reported next to its
// denial.
func TestMCPRouteController_Reconcile_SweepErrorKeepsSweeping(t *testing.T) {
	t.Run("grant lookup fails for an earlier backend", func(t *testing.T) {
		inner, ok := requireNewFakeClientWithIndexesForMCP(t).(client.WithWatch)
		require.True(t, ok)
		// Listing the ReferenceGrants of namespace "unwatched" fails the way it does for a namespace the
		// cache does not watch: on every reconcile.
		failing := false
		listErr := errors.New("unknown namespace for the cache")
		fakeClient := interceptor.NewClient(inner, interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				listOpts := &client.ListOptions{}
				listOpts.ApplyOptions(opts)
				if _, isGrants := list.(*gwapiv1b1.ReferenceGrantList); isGrants && failing && listOpts.Namespace == "unwatched" {
					return listErr
				}
				return cl.List(ctx, list, opts...)
			},
		})
		kubeClient := fakekube.NewClientset(
			&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "some-secret", Namespace: "shared"}, Data: map[string][]byte{"apiKey": []byte("shared-value")}},
		)
		c := NewMCPRouteController(fakeClient, kubeClient, logr.Discard(), internaltesting.NewControllerEventChan[*gwapiv1.Gateway]().Ch)
		require.NoError(t, fakeClient.Create(t.Context(), &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "default"}}))
		route := &aigv1b1.MCPRoute{
			ObjectMeta: metav1.ObjectMeta{Name: "route-a", Namespace: "default"},
			Spec: aigv1b1.MCPRouteSpec{
				ParentRefs: []gwapiv1.ParentReference{{Name: "gw"}},
				BackendRefs: []aigv1b1.MCPRouteBackendRef{
					mcpRouteSecretRefBackend("svc-unwatched", "default", "unwatched", "some-secret"),
					mcpRouteSecretRefBackend("svc-revoked", "default", "shared", "some-secret"),
				},
			},
		}
		require.NoError(t, fakeClient.Create(t.Context(), route))
		req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(route)}
		grant := mcpRouteSecretGrant("shared", "default", "some-secret")
		require.NoError(t, fakeClient.Create(t.Context(), grant))
		_, err := c.Reconcile(t.Context(), req)
		require.ErrorContains(t, err, notPermittedMessage("svc-unwatched", "default", "some-secret", "unwatched"))
		requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-revoked", true, "Bearer shared-value")

		// The lookup for the first backend starts failing and the grant of the second is revoked.
		failing = true
		require.NoError(t, fakeClient.Delete(t.Context(), grant))
		deniedRevoked := notPermittedMessage("svc-revoked", "default", "some-secret", "shared")
		for range 2 {
			_, err = c.Reconcile(t.Context(), req)
			require.ErrorIs(t, err, listErr)
			require.ErrorContains(t, err, "failed to validate the Secret reference of backend svc-unwatched")
			require.ErrorContains(t, err, deniedRevoked)
			requireMCPRouteCondition(t, fakeClient, route, aigv1b1.ConditionTypeNotAccepted, "failed to validate the Secret reference of backend svc-unwatched", deniedRevoked)
			requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-revoked", false, "")
		}
	})

	t.Run("cleanup fails for denied backends", func(t *testing.T) {
		fakeClient := requireNewFakeClientWithIndexesForMCP(t)
		kubeClient := fakekube.NewClientset(
			&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "some-secret", Namespace: "shared"}, Data: map[string][]byte{"apiKey": []byte("shared-value")}},
		)
		c := NewMCPRouteController(fakeClient, kubeClient, logr.Discard(), internaltesting.NewControllerEventChan[*gwapiv1.Gateway]().Ch)
		require.NoError(t, fakeClient.Create(t.Context(), &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "default"}}))
		route := &aigv1b1.MCPRoute{
			ObjectMeta: metav1.ObjectMeta{Name: "route-a", Namespace: "default"},
			Spec: aigv1b1.MCPRouteSpec{
				ParentRefs: []gwapiv1.ParentReference{{Name: "gw"}},
				BackendRefs: []aigv1b1.MCPRouteBackendRef{
					mcpRouteSecretRefBackend("svc-a", "default", "shared", "some-secret"),
					mcpRouteSecretRefBackend("svc-b", "default", "shared", "some-secret"),
					mcpRouteSecretRefBackend("svc-c", "default", "shared", "some-secret"),
				},
			},
		}
		require.NoError(t, fakeClient.Create(t.Context(), route))
		req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(route)}
		grant := mcpRouteSecretGrant("shared", "default", "")
		require.NoError(t, fakeClient.Create(t.Context(), grant))
		_, err := c.Reconcile(t.Context(), req)
		require.NoError(t, err)

		// The grant goes, and the credential Secrets of svc-a and svc-c cannot be deleted for a while.
		failing := true
		credA, credC := mcpCredentialSecretName(route, "svc-a"), mcpCredentialSecretName(route, "svc-c")
		kubeClient.PrependReactor("delete", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
			if del, ok := a.(k8stesting.DeleteAction); ok && failing && (del.GetName() == credA || del.GetName() == credC) {
				return true, nil, apierrors.NewInternalError(errors.New("apiserver unavailable"))
			}
			return false, nil, nil
		})
		require.NoError(t, fakeClient.Delete(t.Context(), grant))
		_, err = c.Reconcile(t.Context(), req)
		deniedA := notPermittedMessage("svc-a", "default", "some-secret", "shared")
		deniedB := notPermittedMessage("svc-b", "default", "some-secret", "shared")
		// The first error is returned, with the denial of the backend that was cleaned up. A backend
		// whose cleanup failed is not reported as denied yet.
		require.ErrorContains(t, err, "failed to delete the resources of backend svc-a")
		require.NotContains(t, err.Error(), "failed to delete the resources of backend svc-c")
		require.ErrorContains(t, err, deniedB)
		require.NotContains(t, err.Error(), deniedA)
		requireMCPRouteCondition(t, fakeClient, route, aigv1b1.ConditionTypeNotAccepted, "failed to delete the resources of backend svc-a", deniedB)
		requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-b", false, "")
		_, err = kubeClient.CoreV1().Secrets("default").Get(t.Context(), credA, metav1.GetOptions{})
		require.NoError(t, err, "svc-a's credential Secret could not be deleted")

		failing = false
		_, err = c.Reconcile(t.Context(), req)
		require.ErrorContains(t, err, deniedA)
		require.ErrorContains(t, err, deniedB)
		for _, backend := range []gwapiv1.ObjectName{"svc-a", "svc-b", "svc-c"} {
			requirePerBackendResources(t, fakeClient, kubeClient, route, backend, false, "")
		}
	})
}

// newReplacedSecretRefEnv returns a controller and its clients with a Gateway, a Secret some-secret in
// namespace "shared", a Secret new-secret in namespace "other", a Secret local-secret in the route's
// namespace, and ReferenceGrants that allow MCPRoutes of namespace "default" to reference the Secrets of
// "shared", "other" and "empty". funcs intercepts the controller-runtime client.
//
// The fake client accepts every dry-run delete. The API server checks its resourceVersion precondition
// first, and so does the client returned here.
func newReplacedSecretRefEnv(t *testing.T, funcs *interceptor.Funcs) (*MCPRouteController, client.Client, *fakekube.Clientset) {
	inner, ok := requireNewFakeClientWithIndexesForMCP(t).(client.WithWatch)
	require.True(t, ok)
	likeAPIServer := interceptor.NewClient(inner, interceptor.Funcs{
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			deleteOpts := &client.DeleteOptions{}
			deleteOpts.ApplyOptions(opts)
			if len(deleteOpts.DryRun) == 0 || deleteOpts.Preconditions == nil {
				return cl.Delete(ctx, obj, opts...)
			}
			stored := &gwapiv1.HTTPRoute{}
			if err := cl.Get(ctx, client.ObjectKeyFromObject(obj), stored); err != nil {
				return err
			}
			if stored.ResourceVersion != ptr.Deref(deleteOpts.Preconditions.ResourceVersion, "") {
				return apierrors.NewConflict(schema.GroupResource{Group: gwapiv1.GroupName, Resource: "httproutes"},
					obj.GetName(), errors.New("the resourceVersion in the precondition does not match"))
			}
			return nil
		},
	})
	fakeClient := interceptor.NewClient(likeAPIServer, *funcs)
	kubeClient := fakekube.NewClientset(
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "some-secret", Namespace: "shared"}, Data: map[string][]byte{"apiKey": []byte("shared-value")}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "new-secret", Namespace: "other"}, Data: map[string][]byte{"apiKey": []byte("new-value")}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "local-secret", Namespace: "default"}, Data: map[string][]byte{"apiKey": []byte("local-value")}},
	)
	c := NewMCPRouteController(fakeClient, kubeClient, logr.Discard(), internaltesting.NewControllerEventChan[*gwapiv1.Gateway]().Ch)
	require.NoError(t, fakeClient.Create(t.Context(), &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "default"}}))
	for _, namespace := range []string{"shared", "other", "empty"} {
		require.NoError(t, fakeClient.Create(t.Context(), mcpRouteSecretGrant(namespace, "default", "")))
	}
	return c, fakeClient, kubeClient
}

// requireSyncedMCPRoute creates route-a in namespace "default" with the given backends and reconciles it
// without an error.
func requireSyncedMCPRoute(t *testing.T, c *MCPRouteController, fakeClient client.Client, backends ...aigv1b1.MCPRouteBackendRef) (*aigv1b1.MCPRoute, reconcile.Request) {
	route := &aigv1b1.MCPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "route-a", Namespace: "default"},
		Spec:       aigv1b1.MCPRouteSpec{ParentRefs: []gwapiv1.ParentReference{{Name: "gw"}}, BackendRefs: backends},
	}
	require.NoError(t, fakeClient.Create(t.Context(), route))
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(route)}
	_, err := c.Reconcile(t.Context(), req)
	require.NoError(t, err)
	return route, req
}

// requireMCPRouteBackends sets the backends of route.
func requireMCPRouteBackends(t *testing.T, fakeClient client.Client, route *aigv1b1.MCPRoute, backends ...aigv1b1.MCPRouteBackendRef) {
	require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(route), route))
	route.Spec.BackendRefs = backends
	require.NoError(t, fakeClient.Update(t.Context(), route))
}

// requireRecordedAPIKeySecret asserts the Secret that the per-backend HTTPRoute of backend records as
// the source of its API key; "" means no record.
func requireRecordedAPIKeySecret(t *testing.T, fakeClient client.Client, route *aigv1b1.MCPRoute, backend gwapiv1.ObjectName, want string) {
	var httpRoute gwapiv1.HTTPRoute
	key := client.ObjectKey{Name: mcpPerBackendRefHTTPRouteName(route.Name, backend), Namespace: route.Namespace}
	require.NoError(t, fakeClient.Get(t.Context(), key, &httpRoute))
	require.Equal(t, want, httpRoute.Annotations[mcpAPIKeySecretAnnotationKey])
}

// TestMCPRouteController_Reconcile_ReplacedSecretRefRevoked verifies that a credential copied from a
// granted Secret in another namespace does not stay in place for a backend that no longer references
// that Secret when the sync fails before it replaces or removes the copy: the backend was edited to a
// reference that cannot be resolved, or was edited or left the spec behind a backend that keeps failing.
// The grant of the earlier reference exists throughout, so nothing else removes the copy.
func TestMCPRouteController_Reconcile_ReplacedSecretRefRevoked(t *testing.T) {
	for _, tc := range []struct {
		name string
		// queryParam makes svc-x's key a query parameter, whose copy is in the per-backend HTTPRoute.
		queryParam bool
		// edit returns the route's backends after the change that makes the sync fail.
		edit   func() []aigv1b1.MCPRouteBackendRef
		expErr string
	}{
		{
			name: "edited to a granted Secret in another namespace that is missing",
			edit: func() []aigv1b1.MCPRouteBackendRef {
				return []aigv1b1.MCPRouteBackendRef{mcpRouteSecretRefBackend("svc-x", "default", "empty", "new-secret")}
			},
			expErr: `secrets "new-secret" not found`,
		},
		{
			name:       "query parameter key edited to a granted Secret that is missing",
			queryParam: true,
			edit: func() []aigv1b1.MCPRouteBackendRef {
				ref := mcpRouteSecretRefBackend("svc-x", "default", "empty", "new-secret")
				ref.SecurityPolicy.APIKey.QueryParam = ptr.To("api_key")
				return []aigv1b1.MCPRouteBackendRef{ref}
			},
			expErr: `secrets "new-secret" not found`,
		},
		{
			name: "edited to another Secret of the same namespace that is missing",
			edit: func() []aigv1b1.MCPRouteBackendRef {
				return []aigv1b1.MCPRouteBackendRef{mcpRouteSecretRefBackend("svc-x", "default", "shared", "new-secret")}
			},
			expErr: `secrets "new-secret" not found`,
		},
		{
			name: "edited to a Secret of the route's namespace that is missing",
			edit: func() []aigv1b1.MCPRouteBackendRef {
				return []aigv1b1.MCPRouteBackendRef{mcpRouteSecretRefBackend("svc-x", "default", "", "new-secret")}
			},
			expErr: `secrets "new-secret" not found`,
		},
		{
			name: "edited to a namespace whose grants cannot be listed",
			edit: func() []aigv1b1.MCPRouteBackendRef {
				return []aigv1b1.MCPRouteBackendRef{mcpRouteSecretRefBackend("svc-x", "default", "unwatched", "new-secret")}
			},
			expErr: "failed to validate the Secret reference of backend svc-x",
		},
		{
			name: "removed from the spec behind a backend whose Secret is missing",
			edit: func() []aigv1b1.MCPRouteBackendRef {
				return []aigv1b1.MCPRouteBackendRef{mcpRouteSecretRefBackend("svc-first", "default", "", "missing-secret")}
			},
			expErr: `secrets "missing-secret" not found`,
		},
		{
			name: "edited to a granted Secret that exists, behind a backend whose Secret is missing",
			edit: func() []aigv1b1.MCPRouteBackendRef {
				return []aigv1b1.MCPRouteBackendRef{
					mcpRouteSecretRefBackend("svc-first", "default", "", "missing-secret"),
					mcpRouteSecretRefBackend("svc-x", "default", "other", "new-secret"),
				}
			},
			expErr: `secrets "missing-secret" not found`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, fakeClient, kubeClient := newReplacedSecretRefEnv(t, &interceptor.Funcs{
				List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					listOpts := &client.ListOptions{}
					listOpts.ApplyOptions(opts)
					if _, isGrants := list.(*gwapiv1b1.ReferenceGrantList); isGrants && listOpts.Namespace == "unwatched" {
						return errors.New("unknown namespace for the cache")
					}
					return cl.List(ctx, list, opts...)
				},
			})
			svcX := mcpRouteSecretRefBackend("svc-x", "default", "shared", "some-secret")
			wantCredential := "Bearer shared-value"
			if tc.queryParam {
				svcX.SecurityPolicy.APIKey.QueryParam = ptr.To("api_key")
				wantCredential = "" // No credential Secret: the copy is in the HTTPRoute's rewrite path.
			}
			route, req := requireSyncedMCPRoute(t, c, fakeClient, svcX)
			requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-x", true, wantCredential)
			requireRecordedAPIKeySecret(t, fakeClient, route, "svc-x", "shared/some-secret")

			// svc-x stops referencing shared/some-secret and the sync starts failing: the copy goes, and
			// the retries leave it that way.
			requireMCPRouteBackends(t, fakeClient, route, tc.edit()...)
			for range 2 {
				_, err := c.Reconcile(t.Context(), req)
				require.ErrorContains(t, err, tc.expErr)
				requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-x", false, "")
			}
		})
	}

	// deletes counts the per-backend objects and credential Secrets a controller deletes.
	countDeletes := func(deletes *int) (*interceptor.Funcs, func(*fakekube.Clientset)) {
		return &interceptor.Funcs{
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				*deletes++
				return cl.Delete(ctx, obj, opts...)
			},
		}, func(kubeClient *fakekube.Clientset) {
			kubeClient.PrependReactor("delete", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
				*deletes++
				return false, nil, nil
			})
		}
	}

	t.Run("an edit that syncs replaces the copy in place", func(t *testing.T) {
		var deletes, httpRouteLists int
		funcs, countSecretDeletes := countDeletes(&deletes)
		funcs.List = func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, isHTTPRoutes := list.(*gwapiv1.HTTPRouteList); isHTTPRoutes {
				httpRouteLists++
			}
			return cl.List(ctx, list, opts...)
		}
		c, fakeClient, kubeClient := newReplacedSecretRefEnv(t, funcs)
		countSecretDeletes(kubeClient)
		route, req := requireSyncedMCPRoute(t, c, fakeClient, mcpRouteSecretRefBackend("svc-x", "default", "shared", "some-secret"))

		// The sync that succeeds lists the HTTPRoutes once and deletes nothing: there is nothing to revoke.
		httpRouteLists = 0
		requireMCPRouteBackends(t, fakeClient, route, mcpRouteSecretRefBackend("svc-x", "default", "other", "new-secret"))
		_, err := c.Reconcile(t.Context(), req)
		require.NoError(t, err)
		requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-x", true, "Bearer new-value")
		requireRecordedAPIKeySecret(t, fakeClient, route, "svc-x", "other/new-secret")
		require.Zero(t, deletes)
		require.Equal(t, 1, httpRouteLists)

		// An inline key reads no Secret, so the record goes.
		inline := mcpRouteSecretRefBackend("svc-x", "default", "other", "new-secret")
		inline.SecurityPolicy.APIKey.Inline = ptr.To("inline-key")
		requireMCPRouteBackends(t, fakeClient, route, inline)
		_, err = c.Reconcile(t.Context(), req)
		require.NoError(t, err)
		requireRecordedAPIKeySecret(t, fakeClient, route, "svc-x", "")
	})

	t.Run("a backend that keeps its reference is left alone", func(t *testing.T) {
		var deletes int
		funcs, countSecretDeletes := countDeletes(&deletes)
		c, fakeClient, kubeClient := newReplacedSecretRefEnv(t, funcs)
		countSecretDeletes(kubeClient)
		route, req := requireSyncedMCPRoute(t, c, fakeClient,
			mcpRouteSecretRefBackend("svc-local", "default", "", "local-secret"),
			mcpRouteSecretRefBackend("svc-x", "default", "shared", "some-secret"))
		requireRecordedAPIKeySecret(t, fakeClient, route, "svc-local", "")

		// svc-local changes to a granted Secret in another namespace that is missing. Its copy was made
		// from the route's own namespace, and svc-x still references shared/some-secret: both stay.
		requireMCPRouteBackends(t, fakeClient, route,
			mcpRouteSecretRefBackend("svc-local", "default", "empty", "new-secret"),
			mcpRouteSecretRefBackend("svc-x", "default", "shared", "some-secret"))
		_, err := c.Reconcile(t.Context(), req)
		require.ErrorContains(t, err, `secrets "new-secret" not found`)
		requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-local", true, "Bearer local-value")
		requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-x", true, "Bearer shared-value")
		require.Zero(t, deletes)
	})

	t.Run("the cache is behind the writes of a failed sync", func(t *testing.T) {
		// stale, when set, is what the cache still returns for the HTTPRoutes.
		var stale *gwapiv1.HTTPRouteList
		c, fakeClient, kubeClient := newReplacedSecretRefEnv(t, &interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if httpRoutes, ok := list.(*gwapiv1.HTTPRouteList); ok && stale != nil {
					stale.DeepCopyInto(httpRoutes)
					return nil
				}
				return cl.List(ctx, list, opts...)
			},
		})
		route, req := requireSyncedMCPRoute(t, c, fakeClient,
			mcpRouteSecretRefBackend("svc-x", "default", "shared", "some-secret"),
			mcpRouteSecretRefBackend("svc-last", "default", "", "local-secret"))
		var beforeEdit gwapiv1.HTTPRouteList
		require.NoError(t, fakeClient.List(t.Context(), &beforeEdit, client.InNamespace("default")))
		stale = &beforeEdit

		// svc-x changes to other/new-secret, which syncs, and svc-last after it starts failing. The
		// HTTPRoute of svc-x is written, but the cache still shows it with the record of shared/some-secret.
		requireMCPRouteBackends(t, fakeClient, route,
			mcpRouteSecretRefBackend("svc-x", "default", "other", "new-secret"),
			mcpRouteSecretRefBackend("svc-last", "default", "", "missing-secret"))
		_, err := c.Reconcile(t.Context(), req)
		require.ErrorContains(t, err, `secrets "missing-secret" not found`)
		requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-x", true, "Bearer new-value")

		// The retry updates svc-x from the stale object and gets a conflict: nothing is judged by it.
		_, err = c.Reconcile(t.Context(), req)
		require.True(t, apierrors.IsConflict(err), "want a conflict, got: %v", err)
		requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-x", true, "Bearer new-value")

		stale = nil
		_, err = c.Reconcile(t.Context(), req)
		require.ErrorContains(t, err, `secrets "missing-secret" not found`)
		requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-x", true, "Bearer new-value")
		requireRecordedAPIKeySecret(t, fakeClient, route, "svc-x", "other/new-secret")
	})

	t.Run("the cache is behind the writes of an earlier sync", func(t *testing.T) {
		var stale *gwapiv1.HTTPRouteList
		c, fakeClient, kubeClient := newReplacedSecretRefEnv(t, &interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if httpRoutes, ok := list.(*gwapiv1.HTTPRouteList); ok && stale != nil {
					stale.DeepCopyInto(httpRoutes)
					return nil
				}
				return cl.List(ctx, list, opts...)
			},
		})
		route, req := requireSyncedMCPRoute(t, c, fakeClient,
			mcpRouteSecretRefBackend("svc-first", "default", "", "local-secret"),
			mcpRouteSecretRefBackend("svc-x", "default", "shared", "some-secret"))
		var beforeEdit gwapiv1.HTTPRouteList
		require.NoError(t, fakeClient.List(t.Context(), &beforeEdit, client.InNamespace("default")))

		// svc-x changes to other/new-secret and the route syncs.
		requireMCPRouteBackends(t, fakeClient, route,
			mcpRouteSecretRefBackend("svc-first", "default", "", "local-secret"),
			mcpRouteSecretRefBackend("svc-x", "default", "other", "new-secret"))
		_, err := c.Reconcile(t.Context(), req)
		require.NoError(t, err)

		// svc-first, which comes before svc-x, starts failing while the cache still shows svc-x's
		// HTTPRoute with the record of shared/some-secret: svc-x is not judged by that.
		stale = &beforeEdit
		requireMCPRouteBackends(t, fakeClient, route,
			mcpRouteSecretRefBackend("svc-first", "default", "", "missing-secret"),
			mcpRouteSecretRefBackend("svc-x", "default", "other", "new-secret"))
		_, err = c.Reconcile(t.Context(), req)
		require.ErrorContains(t, err, `secrets "missing-secret" not found`)
		require.NotContains(t, err.Error(), "failed to delete the credential copied")
		requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-x", true, "Bearer new-value")
	})

	t.Run("the cache still lists an HTTPRoute that is gone", func(t *testing.T) {
		var stale *gwapiv1.HTTPRouteList
		c, fakeClient, kubeClient := newReplacedSecretRefEnv(t, &interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if httpRoutes, ok := list.(*gwapiv1.HTTPRouteList); ok && stale != nil {
					stale.DeepCopyInto(httpRoutes)
					return nil
				}
				return cl.List(ctx, list, opts...)
			},
		})
		route, req := requireSyncedMCPRoute(t, c, fakeClient, mcpRouteSecretRefBackend("svc-x", "default", "shared", "some-secret"))
		var beforeEdit gwapiv1.HTTPRouteList
		require.NoError(t, fakeClient.List(t.Context(), &beforeEdit, client.InNamespace("default")))
		stale = &beforeEdit

		// svc-x changes to a Secret that no grant allows, so its objects are deleted as denied. The cache
		// still shows its HTTPRoute with the record of shared/some-secret: nothing is left to delete.
		requireMCPRouteBackends(t, fakeClient, route, mcpRouteSecretRefBackend("svc-x", "default", "nogrant", "some-secret"))
		_, err := c.Reconcile(t.Context(), req)
		require.ErrorContains(t, err, "is not permitted")
		require.NotContains(t, err.Error(), "failed to delete the credential copied")
		requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-x", false, "")
	})

	t.Run("an edited backend whose HTTPRoute cannot be updated", func(t *testing.T) {
		rejected := errors.New("update rejected")
		rejecting := true
		c, fakeClient, kubeClient := newReplacedSecretRefEnv(t, &interceptor.Funcs{
			Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				// Only the HTTPRoute built from the new reference is rejected.
				if rejecting && obj.GetAnnotations()[mcpAPIKeySecretAnnotationKey] == "other/new-secret" {
					return rejected
				}
				return cl.Update(ctx, obj, opts...)
			},
		})
		svcX := mcpRouteSecretRefBackend("svc-x", "default", "shared", "some-secret")
		svcX.SecurityPolicy.APIKey.QueryParam = ptr.To("api_key")
		route, req := requireSyncedMCPRoute(t, c, fakeClient, svcX)

		// The new Secret resolves, but the HTTPRoute that holds the key of shared/some-secret cannot be
		// replaced: it goes.
		edited := mcpRouteSecretRefBackend("svc-x", "default", "other", "new-secret")
		edited.SecurityPolicy.APIKey.QueryParam = ptr.To("api_key")
		requireMCPRouteBackends(t, fakeClient, route, edited)
		_, err := c.Reconcile(t.Context(), req)
		require.ErrorIs(t, err, rejected)
		requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-x", false, "")

		rejecting = false
		_, err = c.Reconcile(t.Context(), req)
		require.NoError(t, err)
		requireRecordedAPIKeySecret(t, fakeClient, route, "svc-x", "other/new-secret")
	})

	t.Run("an annotation on the MCPRoute is not the record", func(t *testing.T) {
		c, fakeClient, _ := newReplacedSecretRefEnv(t, &interceptor.Funcs{})
		route := &aigv1b1.MCPRoute{
			ObjectMeta: metav1.ObjectMeta{
				Name: "route-a", Namespace: "default",
				Annotations: map[string]string{mcpAPIKeySecretAnnotationKey: "empty/new-secret"},
			},
			Spec: aigv1b1.MCPRouteSpec{
				ParentRefs: []gwapiv1.ParentReference{{Name: "gw"}},
				BackendRefs: []aigv1b1.MCPRouteBackendRef{
					mcpRouteSecretRefBackend("svc-local", "default", "", "local-secret"),
					mcpRouteSecretRefBackend("svc-x", "default", "shared", "some-secret"),
				},
			},
		}
		require.NoError(t, fakeClient.Create(t.Context(), route))
		_, err := c.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(route)})
		require.NoError(t, err)
		requireRecordedAPIKeySecret(t, fakeClient, route, "svc-local", "")
		requireRecordedAPIKeySecret(t, fakeClient, route, "svc-x", "shared/some-secret")
	})
}

// TestMCPRouteController_Reconcile_ReplacedSecretRefRevoked_Errors verifies that a failure while the
// copy of a replaced Secret reference is deleted is returned next to the sync's error, only the first one
// when several backends fail, does not stop the other backends' cleanup, and is retried on the next
// reconcile.
func TestMCPRouteController_Reconcile_ReplacedSecretRefRevoked_Errors(t *testing.T) {
	injected := errors.New("injected error")
	const revokeErr = "failed to delete the credential copied from shared/some-secret for " + internalapi.MCPPerBackendRefHTTPRoutePrefix + "route-a-"
	missing := func(name gwapiv1.ObjectName) aigv1b1.MCPRouteBackendRef {
		return mcpRouteSecretRefBackend(name, "default", "empty", "new-secret")
	}

	t.Run("listing the per-backend HTTPRoutes fails", func(t *testing.T) {
		failing := false
		c, fakeClient, kubeClient := newReplacedSecretRefEnv(t, &interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, isHTTPRoutes := list.(*gwapiv1.HTTPRouteList); isHTTPRoutes && failing {
					return injected
				}
				return cl.List(ctx, list, opts...)
			},
		})
		route, req := requireSyncedMCPRoute(t, c, fakeClient, mcpRouteSecretRefBackend("svc-x", "default", "shared", "some-secret"))
		requireMCPRouteBackends(t, fakeClient, route, missing("svc-x"))

		failing = true
		_, err := c.Reconcile(t.Context(), req)
		require.ErrorIs(t, err, injected)
		require.ErrorContains(t, err, "failed to list existing per-backend HTTPRoutes")
		require.ErrorContains(t, err, "failed to find the credentials copied from replaced Secret references")
		// The copy records its own source, so it goes although the HTTPRoutes cannot be listed. The backend's
		// HTTPRoute, which records the same source, is judged on the next reconcile.
		requireCredentialSecret(t, kubeClient, route, "svc-x", false)
		requireRecordedAPIKeySecret(t, fakeClient, route, "svc-x", "shared/some-secret")

		failing = false
		_, err = c.Reconcile(t.Context(), req)
		require.NotErrorIs(t, err, injected)
		requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-x", false, "")
	})

	t.Run("the credential Secrets cannot be deleted", func(t *testing.T) {
		c, fakeClient, kubeClient := newReplacedSecretRefEnv(t, &interceptor.Funcs{})
		failing := true
		var attempted []string
		kubeClient.PrependReactor("delete", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if failing {
				attempted = append(attempted, action.(k8stesting.DeleteAction).GetName())
				return true, nil, apierrors.NewInternalError(injected)
			}
			return false, nil, nil
		})
		route, req := requireSyncedMCPRoute(t, c, fakeClient,
			mcpRouteSecretRefBackend("svc-x", "default", "shared", "some-secret"),
			mcpRouteSecretRefBackend("svc-y", "default", "shared", "some-secret"))
		requireMCPRouteBackends(t, fakeClient, route, missing("svc-x"), missing("svc-y"))

		// Both backends are attempted, and each keeps the HTTPRoute that records the copy until the
		// copy is gone. Each cleanup returns only its first failure.
		_, err := c.Reconcile(t.Context(), req)
		require.ErrorContains(t, err, `secrets "new-secret" not found`)
		require.ErrorContains(t, err, revokeErr+"svc-x")
		require.NotContains(t, err.Error(), revokeErr+"svc-y")
		// Each copy is attempted by its own record and by the HTTPRoute's.
		require.ElementsMatch(t, []string{
			mcpCredentialSecretName(route, "svc-x"), mcpCredentialSecretName(route, "svc-y"),
			mcpCredentialSecretName(route, "svc-x"), mcpCredentialSecretName(route, "svc-y"),
		}, attempted)
		requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-x", true, "Bearer shared-value")
		requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-y", true, "Bearer shared-value")

		failing = false
		_, err = c.Reconcile(t.Context(), req)
		require.NotContains(t, err.Error(), revokeErr)
		requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-x", false, "")
		requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-y", false, "")
	})

	t.Run("the HTTPRoute that holds a query parameter key cannot be deleted", func(t *testing.T) {
		failing := true
		c, fakeClient, kubeClient := newReplacedSecretRefEnv(t, &interceptor.Funcs{
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				// The dry run that checks the record passes; the delete itself fails.
				deleteOpts := (&client.DeleteOptions{}).ApplyOptions(opts)
				if _, isHTTPRoute := obj.(*gwapiv1.HTTPRoute); isHTTPRoute && failing && len(deleteOpts.DryRun) == 0 {
					return injected
				}
				return cl.Delete(ctx, obj, opts...)
			},
		})
		svcX := mcpRouteSecretRefBackend("svc-x", "default", "shared", "some-secret")
		svcX.SecurityPolicy.APIKey.QueryParam = ptr.To("api_key")
		route, req := requireSyncedMCPRoute(t, c, fakeClient, svcX)
		requireMCPRouteBackends(t, fakeClient, route, missing("svc-x"))

		_, err := c.Reconcile(t.Context(), req)
		require.ErrorIs(t, err, injected)
		require.ErrorContains(t, err, `secrets "new-secret" not found`)
		require.ErrorContains(t, err, revokeErr+"svc-x")
		requireRecordedAPIKeySecret(t, fakeClient, route, "svc-x", "shared/some-secret")

		failing = false
		_, err = c.Reconcile(t.Context(), req)
		require.NotContains(t, err.Error(), revokeErr)
		requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-x", false, "")
	})

	t.Run("the API server cannot be asked about the HTTPRoute", func(t *testing.T) {
		failing := true
		c, fakeClient, kubeClient := newReplacedSecretRefEnv(t, &interceptor.Funcs{
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				deleteOpts := &client.DeleteOptions{}
				deleteOpts.ApplyOptions(opts)
				if len(deleteOpts.DryRun) > 0 && failing {
					return injected
				}
				return cl.Delete(ctx, obj, opts...)
			},
		})
		// A query parameter key: its copy and the record of its source are in the HTTPRoute only.
		svcX := mcpRouteSecretRefBackend("svc-x", "default", "shared", "some-secret")
		svcX.SecurityPolicy.APIKey.QueryParam = ptr.To("api_key")
		route, req := requireSyncedMCPRoute(t, c, fakeClient, svcX)
		requireMCPRouteBackends(t, fakeClient, route, missing("svc-x"))

		// Without the answer the record cannot be told from a stale one, so nothing is deleted yet.
		_, err := c.Reconcile(t.Context(), req)
		require.ErrorIs(t, err, injected)
		require.ErrorContains(t, err, `secrets "new-secret" not found`)
		require.ErrorContains(t, err, revokeErr+"svc-x")
		requireRecordedAPIKeySecret(t, fakeClient, route, "svc-x", "shared/some-secret")

		failing = false
		_, err = c.Reconcile(t.Context(), req)
		require.NotErrorIs(t, err, injected)
		requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-x", false, "")
	})
}

// requireCredentialCopyRecord asserts the record on the credential Secret of backend: want is the Secret
// in another namespace that its value was copied from, and "" means the Secret carries no record.
func requireCredentialCopyRecord(t *testing.T, kube *fakekube.Clientset, route *aigv1b1.MCPRoute, backend gwapiv1.ObjectName, want string) {
	t.Helper()
	cred, err := kube.CoreV1().Secrets(route.Namespace).Get(t.Context(), mcpCredentialSecretName(route, backend), metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, want, cred.Annotations[mcpAPIKeySecretAnnotationKey])
	wantLabel := ""
	if want != "" {
		wantLabel = "true"
	}
	require.Equal(t, wantLabel, cred.Labels[mcpAPIKeyCopyLabelKey])
}

// requireCredentialSecret asserts whether the credential Secret of backend exists.
func requireCredentialSecret(t *testing.T, kube *fakekube.Clientset, route *aigv1b1.MCPRoute, backend gwapiv1.ObjectName, exists bool) {
	t.Helper()
	_, err := kube.CoreV1().Secrets(route.Namespace).Get(t.Context(), mcpCredentialSecretName(route, backend), metav1.GetOptions{})
	if exists {
		require.NoErrorf(t, err, "credential Secret of %s", backend)
		return
	}
	require.Truef(t, apierrors.IsNotFound(err), "credential Secret of %s must not exist: %v", backend, err)
}

// requireFirstWriteCarriesRecord asserts that the first create or update of Secret name that holds value
// since the last ClearActions carries record ("" for none): the value and its record go in one request.
func requireFirstWriteCarriesRecord(t *testing.T, kube *fakekube.Clientset, name, value, record string) {
	t.Helper()
	for _, a := range kube.Actions() {
		w, ok := a.(interface{ GetObject() runtime.Object })
		if !ok || (a.GetVerb() != "create" && a.GetVerb() != "update") {
			continue
		}
		secret, ok := w.GetObject().(*corev1.Secret)
		if !ok || secret.Name != name || string(secret.Data[egv1a1.InjectedCredentialKey]) != value {
			continue
		}
		require.Equal(t, record, secret.Annotations[mcpAPIKeySecretAnnotationKey])
		wantLabel := ""
		if record != "" {
			wantLabel = "true"
		}
		require.Equal(t, wantLabel, secret.Labels[mcpAPIKeyCopyLabelKey])
		return
	}
	require.Failf(t, "no write", "no create or update of Secret %s with the expected value", name)
}

// mcpRouteInlineBackend returns a backendRef in namespace "default" with an inline API key.
func mcpRouteInlineBackend(name gwapiv1.ObjectName, key string) aigv1b1.MCPRouteBackendRef {
	return aigv1b1.MCPRouteBackendRef{
		BackendObjectReference: gwapiv1.BackendObjectReference{Name: name, Namespace: ptr.To(gwapiv1.Namespace("default"))},
		SecurityPolicy:         &aigv1b1.MCPBackendSecurityPolicy{APIKey: &aigv1b1.MCPBackendAPIKey{Inline: ptr.To(key)}},
	}
}

// newMCPRouteWithUID returns an MCPRoute named name in namespace "default", with the Gateway "gw" as its
// parent, the UID "uid-<name>" and the given backends.
func newMCPRouteWithUID(name string, backends ...aigv1b1.MCPRouteBackendRef) *aigv1b1.MCPRoute {
	return &aigv1b1.MCPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID("uid-" + name)},
		Spec:       aigv1b1.MCPRouteSpec{ParentRefs: []gwapiv1.ParentReference{{Name: "gw"}}, BackendRefs: backends},
	}
}

// TestMCPRouteController_Reconcile_ReplacedSecretCopyRevoked verifies that a credential copied from a
// granted Secret in another namespace is deleted once the backend no longer references that Secret, also
// when the sync that wrote the copy failed before the per-backend HTTPRoute was created or updated. A
// backend that left the spec loses its HTTPRouteFilter and HTTPRoute with it; one still in the spec keeps
// them for the sync that sets it up. The grant exists throughout, so nothing else removes the copy.
func TestMCPRouteController_Reconcile_ReplacedSecretCopyRevoked(t *testing.T) {
	injected := errors.New("injected error")
	svc0 := mcpRouteSecretRefBackend("svc-0", "default", "", "local-secret")
	svcX := mcpRouteSecretRefBackend("svc-x", "default", "shared", "some-secret")
	httpRouteName := mcpPerBackendRefHTTPRouteName("route-a", "svc-x")
	filterName := internalapi.MCPPerBackendHTTPRouteFilterPrefix + "route-a-svc-x"
	// failCreate fails the create of the named object while *failing is true.
	failCreate := func(failing *bool, name string) *interceptor.Funcs {
		return &interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if *failing && obj.GetName() == name {
					return injected
				}
				return cl.Create(ctx, obj, opts...)
			},
		}
	}

	for _, tc := range []struct {
		name string
		// funcs makes the first sync fail after the credential Secret of svc-x is written, while *failing.
		funcs func(failing *bool) *interceptor.Funcs
		// prepare creates what makes the first sync fail, for the cases without funcs.
		prepare func(t *testing.T, c *MCPRouteController, fakeClient client.Client)
		// backends is the spec of route-a once the first sync has failed.
		backends []aigv1b1.MCPRouteBackendRef
		// otherRoute is set when the HTTPRoute and the HTTPRouteFilter under svc-x's names belong to another
		// MCPRoute, which keeps them.
		otherRoute bool
	}{
		{
			name:     "the HTTPRoute cannot be created, then the backend is removed",
			funcs:    func(failing *bool) *interceptor.Funcs { return failCreate(failing, httpRouteName) },
			backends: []aigv1b1.MCPRouteBackendRef{svc0},
		},
		{
			name:     "the HTTPRoute cannot be created, then the backend is renamed",
			funcs:    func(failing *bool) *interceptor.Funcs { return failCreate(failing, httpRouteName) },
			backends: []aigv1b1.MCPRouteBackendRef{svc0, mcpRouteSecretRefBackend("svc-y", "default", "shared", "some-secret")},
		},
		{
			name:     "the HTTPRouteFilter cannot be created, then the backend is removed",
			funcs:    func(failing *bool) *interceptor.Funcs { return failCreate(failing, filterName) },
			backends: []aigv1b1.MCPRouteBackendRef{svc0},
		},
		{
			name: "another MCPRoute holds the derived names, then the backend is removed",
			prepare: func(t *testing.T, c *MCPRouteController, fakeClient client.Client) {
				// Route "route" with backend "a-svc-x" derives the same names as route-a with svc-x.
				other := newMCPRouteWithUID("route", aigv1b1.MCPRouteBackendRef{
					BackendObjectReference: gwapiv1.BackendObjectReference{Name: "a-svc-x", Namespace: ptr.To(gwapiv1.Namespace("default"))},
				})
				require.Equal(t, httpRouteName, mcpPerBackendRefHTTPRouteName(other.Name, "a-svc-x"))
				require.NoError(t, fakeClient.Create(t.Context(), other))
				_, err := c.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(other)})
				require.NoError(t, err)
			},
			backends:   []aigv1b1.MCPRouteBackendRef{svc0},
			otherRoute: true,
		},
		{
			name: "an HTTPRoute without a controller has the name, then the backend is removed",
			prepare: func(t *testing.T, _ *MCPRouteController, fakeClient client.Client) {
				require.NoError(t, fakeClient.Create(t.Context(), &gwapiv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Name: httpRouteName, Namespace: "default"}}))
			},
			backends: []aigv1b1.MCPRouteBackendRef{svc0},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failing := true
			funcs := &interceptor.Funcs{}
			if tc.funcs != nil {
				funcs = tc.funcs(&failing)
			}
			c, fakeClient, kubeClient := newReplacedSecretRefEnv(t, funcs)
			if tc.prepare != nil {
				tc.prepare(t, c, fakeClient)
			}
			route := newMCPRouteWithUID("route-a", svc0, svcX)
			require.NoError(t, fakeClient.Create(t.Context(), route))
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(route)}

			// The first sync writes the credential Secret of svc-x, with its record, and then fails.
			_, err := c.Reconcile(t.Context(), req)
			require.Error(t, err)
			requireFirstWriteCarriesRecord(t, kubeClient, mcpCredentialSecretName(route, "svc-x"), "Bearer shared-value", "shared/some-secret")

			failing = false
			requireMCPRouteBackends(t, fakeClient, route, tc.backends...)
			_, err = c.Reconcile(t.Context(), req)
			require.NoError(t, err)
			requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-0", true, "Bearer local-value")
			if !tc.otherRoute {
				requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-x", false, "")
			} else {
				requireCredentialSecret(t, kubeClient, route, "svc-x", false)
				require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKey{Name: httpRouteName, Namespace: "default"}, &gwapiv1.HTTPRoute{}))
				require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKey{Name: filterName, Namespace: "default"}, &egv1a1.HTTPRouteFilter{}))
			}
			if len(tc.backends) > 1 {
				requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-y", true, "Bearer shared-value")
			}
		})
	}

	t.Run("the HTTPRoute cannot be updated, then the reference moves to the route's namespace", func(t *testing.T) {
		failing := false
		c, fakeClient, kubeClient := newReplacedSecretRefEnv(t, &interceptor.Funcs{
			Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if failing && obj.GetName() == httpRouteName {
					return injected
				}
				return cl.Update(ctx, obj, opts...)
			},
		})
		route, req := requireSyncedMCPRoute(t, c, fakeClient, svc0, mcpRouteSecretRefBackend("svc-x", "default", "", "local-secret"))

		// svc-x moves to the Secret in another namespace: its credential Secret is rewritten, and every
		// update of its HTTPRoute fails from now on.
		failing = true
		requireMCPRouteBackends(t, fakeClient, route, svc0, svcX)
		_, err := c.Reconcile(t.Context(), req)
		require.ErrorIs(t, err, injected)
		requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-x", true, "Bearer shared-value")

		// svc-x moves on to a Secret of the route's namespace that is missing: the copy goes, and the backend's
		// HTTPRoute waits for the sync that sets the backend up from that Secret.
		requireMCPRouteBackends(t, fakeClient, route, svc0, mcpRouteSecretRefBackend("svc-x", "default", "", "missing-secret"))
		_, err = c.Reconcile(t.Context(), req)
		require.ErrorContains(t, err, `secrets "missing-secret" not found`)
		requireCredentialSecret(t, kubeClient, route, "svc-x", false)
		require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKey{Name: httpRouteName, Namespace: "default"}, &gwapiv1.HTTPRoute{}))

		failing = false
		_, err = kubeClient.CoreV1().Secrets("default").Create(t.Context(), &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "missing-secret", Namespace: "default"}, Data: map[string][]byte{"apiKey": []byte("late-value")},
		}, metav1.CreateOptions{})
		require.NoError(t, err)
		_, err = c.Reconcile(t.Context(), req)
		require.NoError(t, err)
		requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-x", true, "Bearer late-value")
	})

	t.Run("the HTTPRouteFilter cannot be created, then the backend moves to an inline key", func(t *testing.T) {
		failing := true
		c, fakeClient, kubeClient := newReplacedSecretRefEnv(t, failCreate(&failing, filterName))
		route := newMCPRouteWithUID("route-a", svc0, svcX)
		require.NoError(t, fakeClient.Create(t.Context(), route))
		req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(route)}
		_, err := c.Reconcile(t.Context(), req)
		require.ErrorIs(t, err, injected)
		requireCredentialSecret(t, kubeClient, route, "svc-x", true)

		// The sync that sets svc-x up with the inline key deletes the copy and keeps what it wrote for svc-x.
		failing = false
		requireMCPRouteBackends(t, fakeClient, route, svc0, mcpRouteInlineBackend("svc-x", "inline-key"))
		_, err = c.Reconcile(t.Context(), req)
		require.NoError(t, err)
		requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-x", true, "")
	})

	t.Run("current copies, other routes' copies and other Secrets are left alone", func(t *testing.T) {
		c, fakeClient, kubeClient := newReplacedSecretRefEnv(t, &interceptor.Funcs{})
		// The credential Secret of route-a-x's backend "svc" has the name prefix of route-a's.
		other := newMCPRouteWithUID("route-a-x", mcpRouteSecretRefBackend("svc", "default", "shared", "some-secret"))
		route := newMCPRouteWithUID("route-a", svcX)
		for _, r := range []*aigv1b1.MCPRoute{other, route} {
			require.NoError(t, fakeClient.Create(t.Context(), r))
			_, err := c.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(r)})
			require.NoError(t, err)
		}
		// A Secret with the label and the record of a copy, controlled by route-a, under a name that is
		// not a credential Secret's.
		_, err := kubeClient.CoreV1().Secrets("default").Create(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Name: "user-secret", Namespace: "default",
			Labels:          map[string]string{mcpAPIKeyCopyLabelKey: "true"},
			Annotations:     map[string]string{mcpAPIKeySecretAnnotationKey: "shared/some-secret"},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(route, aigv1b1.SchemeGroupVersion.WithKind("MCPRoute"))},
		}}, metav1.CreateOptions{})
		require.NoError(t, err)

		// route-a's sync fails on a new backend before svc-x, which keeps its reference.
		requireMCPRouteBackends(t, fakeClient, route, mcpRouteSecretRefBackend("svc-first", "default", "", "missing-secret"), svcX)
		_, err = c.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(route)})
		require.ErrorContains(t, err, `secrets "missing-secret" not found`)
		requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-x", true, "Bearer shared-value")
		requirePerBackendResources(t, fakeClient, kubeClient, other, "svc", true, "Bearer shared-value")
		requireUserSecretExists(t, kubeClient, "default", "user-secret")
	})
}

// TestMCPRouteController_Reconcile_CredentialCopyRecord verifies the record on a credential Secret: the
// Secret in another namespace its value was copied from, written with the value, updated when only the
// source changes or the label went missing, and removed when the value no longer comes from another
// namespace.
func TestMCPRouteController_Reconcile_CredentialCopyRecord(t *testing.T) {
	c, fakeClient, kubeClient := newReplacedSecretRefEnv(t, &interceptor.Funcs{})
	// A Secret in another granted namespace with the value of shared/some-secret.
	_, err := kubeClient.CoreV1().Secrets("other").Create(t.Context(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "same-value", Namespace: "other"}, Data: map[string][]byte{"apiKey": []byte("shared-value")},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	route, req := requireSyncedMCPRoute(t, c, fakeClient, mcpRouteSecretRefBackend("svc-x", "default", "", "local-secret"))
	requireCredentialCopyRecord(t, kubeClient, route, "svc-x", "")

	for _, step := range []struct {
		backend    aigv1b1.MCPRouteBackendRef
		credential string
		record     string
	}{
		{backend: mcpRouteSecretRefBackend("svc-x", "default", "shared", "some-secret"), credential: "Bearer shared-value", record: "shared/some-secret"},
		{backend: mcpRouteSecretRefBackend("svc-x", "default", "other", "same-value"), credential: "Bearer shared-value", record: "other/same-value"},
		{backend: mcpRouteSecretRefBackend("svc-x", "default", "", "local-secret"), credential: "Bearer local-value", record: ""},
	} {
		requireMCPRouteBackends(t, fakeClient, route, step.backend)
		kubeClient.ClearActions()
		// The second reconcile finds the credential Secret the way the first one left it.
		for range 2 {
			_, err = c.Reconcile(t.Context(), req)
			require.NoError(t, err)
			requireFirstWriteCarriesRecord(t, kubeClient, mcpCredentialSecretName(route, "svc-x"), step.credential, step.record)
			requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-x", true, step.credential)
			requireCredentialCopyRecord(t, kubeClient, route, "svc-x", step.record)
		}
	}

	// A copy whose label went missing gets it back, so that it can still be listed.
	requireMCPRouteBackends(t, fakeClient, route, mcpRouteSecretRefBackend("svc-x", "default", "shared", "some-secret"))
	_, err = c.Reconcile(t.Context(), req)
	require.NoError(t, err)
	cred, err := kubeClient.CoreV1().Secrets("default").Get(t.Context(), mcpCredentialSecretName(route, "svc-x"), metav1.GetOptions{})
	require.NoError(t, err)
	delete(cred.Labels, mcpAPIKeyCopyLabelKey)
	_, err = kubeClient.CoreV1().Secrets("default").Update(t.Context(), cred, metav1.UpdateOptions{})
	require.NoError(t, err)
	_, err = c.Reconcile(t.Context(), req)
	require.NoError(t, err)
	requireCredentialCopyRecord(t, kubeClient, route, "svc-x", "shared/some-secret")
}

// TestMCPRouteController_Reconcile_ReplacedSecretCopyRevoked_Errors verifies that a failure to list or
// delete the credential copies is returned, only one of them when several copies fail, does not keep the
// other copies from being attempted, and is retried on the next reconcile; that a copy that changed since
// it was listed is reported for the retry, and one that is gone is not an error; and that each copy is
// listed by its label and deleted with the UID and resourceVersion it was listed with.
func TestMCPRouteController_Reconcile_ReplacedSecretCopyRevoked_Errors(t *testing.T) {
	injected := errors.New("injected error")
	const deleteErr = "failed to delete the credential copied from shared/some-secret into " + internalapi.MCPPerBackendCredentialSecretPrefix + "route-a-"
	secrets := corev1.SchemeGroupVersion.WithResource("secrets")
	svc0 := mcpRouteSecretRefBackend("svc-0", "default", "", "local-secret")
	// requireCopiesWithoutHTTPRoutes syncs route-a with svc-0 and the given backends, each referencing
	// shared/some-secret, deletes the per-backend HTTPRoutes of the given backends, so that only their
	// credential Secrets record where the values came from, and removes the backends from the spec.
	requireCopiesWithoutHTTPRoutes := func(t *testing.T, c *MCPRouteController, fakeClient client.Client, backends ...gwapiv1.ObjectName) (*aigv1b1.MCPRoute, reconcile.Request) {
		refs := []aigv1b1.MCPRouteBackendRef{svc0}
		for _, b := range backends {
			refs = append(refs, mcpRouteSecretRefBackend(b, "default", "shared", "some-secret"))
		}
		route, req := requireSyncedMCPRoute(t, c, fakeClient, refs...)
		for _, b := range backends {
			require.NoError(t, fakeClient.Delete(t.Context(), &gwapiv1.HTTPRoute{
				ObjectMeta: metav1.ObjectMeta{Name: mcpPerBackendRefHTTPRouteName(route.Name, b), Namespace: route.Namespace},
			}))
		}
		requireMCPRouteBackends(t, fakeClient, route, svc0)
		return route, req
	}

	t.Run("listing the copies fails", func(t *testing.T) {
		c, fakeClient, kubeClient := newReplacedSecretRefEnv(t, &interceptor.Funcs{})
		route, req := requireCopiesWithoutHTTPRoutes(t, c, fakeClient, "svc-x")
		failing := true
		kubeClient.PrependReactor("list", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
			if failing {
				return true, nil, injected
			}
			return false, nil, nil
		})

		_, err := c.Reconcile(t.Context(), req)
		require.ErrorIs(t, err, injected)
		require.ErrorContains(t, err, "failed to list the credentials copied from Secrets in other namespaces")
		requireCredentialSecret(t, kubeClient, route, "svc-x", true)

		failing = false
		_, err = c.Reconcile(t.Context(), req)
		require.NoError(t, err)
		requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-x", false, "")
	})

	t.Run("the copies cannot be deleted", func(t *testing.T) {
		c, fakeClient, kubeClient := newReplacedSecretRefEnv(t, &interceptor.Funcs{})
		route, req := requireCopiesWithoutHTTPRoutes(t, c, fakeClient, "svc-x", "svc-y")
		failing := true
		var attempted []string
		kubeClient.PrependReactor("delete", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if failing {
				attempted = append(attempted, action.(k8stesting.DeleteAction).GetName())
				return true, nil, apierrors.NewInternalError(injected)
			}
			return false, nil, nil
		})

		// Both copies are attempted, and one failure is returned.
		_, err := c.Reconcile(t.Context(), req)
		require.ErrorContains(t, err, deleteErr)
		require.Equal(t, 1, strings.Count(err.Error(), deleteErr))
		require.ElementsMatch(t, []string{mcpCredentialSecretName(route, "svc-x"), mcpCredentialSecretName(route, "svc-y")}, attempted)
		requireCredentialSecret(t, kubeClient, route, "svc-x", true)
		requireCredentialSecret(t, kubeClient, route, "svc-y", true)

		failing = false
		_, err = c.Reconcile(t.Context(), req)
		require.NoError(t, err)
		requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-x", false, "")
		requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-y", false, "")
	})

	t.Run("a copy changed or gone since it was listed", func(t *testing.T) {
		c, fakeClient, kubeClient := newReplacedSecretRefEnv(t, &interceptor.Funcs{})
		route, req := requireCopiesWithoutHTTPRoutes(t, c, fakeClient, "svc-x", "svc-y")
		answering := true
		kubeClient.PrependReactor("delete", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
			name := action.(k8stesting.DeleteAction).GetName()
			switch {
			case !answering:
				return false, nil, nil
			case name == mcpCredentialSecretName(route, "svc-x"):
				// The copy of svc-x was rewritten after it was listed.
				return true, nil, apierrors.NewConflict(secrets.GroupResource(), name, errors.New("the object has been modified"))
			default:
				// The copy of svc-y was deleted after it was listed.
				require.NoError(t, kubeClient.Tracker().Delete(secrets, "default", name))
				return true, nil, apierrors.NewNotFound(secrets.GroupResource(), name)
			}
		})

		// The changed copy is reported and kept for the retry, with its backend's filter. The objects of the
		// copy that is gone are deleted all the same.
		_, err := c.Reconcile(t.Context(), req)
		require.True(t, apierrors.IsConflict(err), "want a conflict, got: %v", err)
		require.ErrorContains(t, err, deleteErr+"svc-x")
		requireCredentialSecret(t, kubeClient, route, "svc-x", true)
		require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKey{Name: mcpBackendRefFilterName(route, "svc-x"), Namespace: "default"}, &egv1a1.HTTPRouteFilter{}))
		requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-y", false, "")

		answering = false
		_, err = c.Reconcile(t.Context(), req)
		require.NoError(t, err)
		requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-x", false, "")
	})

	t.Run("each copy is deleted with the UID and resourceVersion it was listed with", func(t *testing.T) {
		c, fakeClient, kubeClient := newReplacedSecretRefEnv(t, &interceptor.Funcs{})
		route, req := requireCopiesWithoutHTTPRoutes(t, c, fakeClient, "svc-x")
		name := mcpCredentialSecretName(route, "svc-x")
		obj, err := kubeClient.Tracker().Get(secrets, "default", name)
		require.NoError(t, err)
		stored, ok := obj.(*corev1.Secret)
		require.True(t, ok)
		stored.UID, stored.ResourceVersion = "uid-copy", "42"
		require.NoError(t, kubeClient.Tracker().Update(secrets, stored, "default"))
		// The copy changes right after it is listed: the delete must carry what was listed.
		var selector string
		var listed *corev1.Secret
		kubeClient.PrependReactor("list", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if listed != nil {
				return false, nil, nil
			}
			selector = action.(k8stesting.ListAction).GetListRestrictions().Labels.String()
			list, listErr := kubeClient.Tracker().List(secrets, corev1.SchemeGroupVersion.WithKind("Secret"), "default")
			require.NoError(t, listErr)
			snapshot, ok := list.DeepCopyObject().(*corev1.SecretList)
			require.True(t, ok)
			for i := range snapshot.Items {
				if snapshot.Items[i].Name == name {
					listed = &snapshot.Items[i]
				}
			}
			require.NotNil(t, listed)
			changed := listed.DeepCopy()
			changed.ResourceVersion = "43"
			require.NoError(t, kubeClient.Tracker().Update(secrets, changed, "default"))
			return true, snapshot, nil
		})
		var preconditions *metav1.Preconditions
		kubeClient.PrependReactor("delete", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if del := action.(k8stesting.DeleteAction); del.GetName() == name {
				preconditions = del.GetDeleteOptions().Preconditions
			}
			return false, nil, nil
		})

		_, err = c.Reconcile(t.Context(), req)
		require.NoError(t, err)
		require.Equal(t, mcpAPIKeyCopyLabelKey+"=true", selector)
		require.NotNil(t, preconditions)
		require.Equal(t, ptr.To(types.UID("uid-copy")), preconditions.UID)
		require.Equal(t, ptr.To("42"), preconditions.ResourceVersion)
		requireCredentialSecret(t, kubeClient, route, "svc-x", false)
	})

	t.Run("the copy of a backend still in the spec is gone since it was listed", func(t *testing.T) {
		failing := true
		filterName := internalapi.MCPPerBackendHTTPRouteFilterPrefix + "route-a-svc-x"
		c, fakeClient, kubeClient := newReplacedSecretRefEnv(t, &interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if failing && obj.GetName() == filterName {
					return injected
				}
				return cl.Create(ctx, obj, opts...)
			},
		})
		route := newMCPRouteWithUID("route-a", svc0, mcpRouteSecretRefBackend("svc-x", "default", "shared", "some-secret"))
		require.NoError(t, fakeClient.Create(t.Context(), route))
		req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(route)}
		_, err := c.Reconcile(t.Context(), req)
		require.ErrorIs(t, err, injected)

		failing = false
		name := mcpCredentialSecretName(route, "svc-x")
		kubeClient.PrependReactor("delete", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if action.(k8stesting.DeleteAction).GetName() != name {
				return false, nil, nil
			}
			require.NoError(t, kubeClient.Tracker().Delete(secrets, "default", name))
			return true, nil, apierrors.NewNotFound(secrets.GroupResource(), name)
		})
		requireMCPRouteBackends(t, fakeClient, route, svc0, mcpRouteInlineBackend("svc-x", "inline-key"))
		_, err = c.Reconcile(t.Context(), req)
		require.NoError(t, err)
		requirePerBackendResources(t, fakeClient, kubeClient, route, "svc-x", true, "")
	})

	t.Run("the other objects of the backend cannot be deleted", func(t *testing.T) {
		c, fakeClient, kubeClient := newReplacedSecretRefEnv(t, &interceptor.Funcs{
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if _, isFilter := obj.(*egv1a1.HTTPRouteFilter); isFilter {
					return injected
				}
				return cl.Delete(ctx, obj, opts...)
			},
		})
		route, req := requireCopiesWithoutHTTPRoutes(t, c, fakeClient, "svc-x")

		// The copy goes whatever happens to the backend's other objects.
		_, err := c.Reconcile(t.Context(), req)
		require.ErrorIs(t, err, injected)
		require.ErrorContains(t, err, "failed to delete the objects of backend svc-x, whose credential copied from shared/some-secret is gone")
		requireCredentialSecret(t, kubeClient, route, "svc-x", false)
	})
}

// TestMCPRouteController_Reconcile_EmptyInlineKey verifies that an empty inline key, which the CRD
// admits, is reported as an error on the paths that would otherwise read a Secret (injectionPolicy
// IfNotPresent and queryParam) instead of dereferencing the missing secretRef.
func TestMCPRouteController_Reconcile_EmptyInlineKey(t *testing.T) {
	for name, apiKey := range map[string]*aigv1b1.MCPBackendAPIKey{
		"injectionPolicy IfNotPresent": {Inline: ptr.To(""), InjectionPolicy: ptr.To(aigv1b1.MCPBackendAPIKeyInjectionIfNotPresent)},
		"queryParam":                   {Inline: ptr.To(""), QueryParam: ptr.To("api_key")},
	} {
		t.Run(name, func(t *testing.T) {
			fakeClient := requireNewFakeClientWithIndexesForMCP(t)
			c := NewMCPRouteController(fakeClient, fakekube.NewClientset(), logr.Discard(), internaltesting.NewControllerEventChan[*gwapiv1.Gateway]().Ch)
			require.NoError(t, fakeClient.Create(t.Context(), &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "default"}}))
			route := &aigv1b1.MCPRoute{
				ObjectMeta: metav1.ObjectMeta{Name: "route-a", Namespace: "default"},
				Spec: aigv1b1.MCPRouteSpec{
					ParentRefs: []gwapiv1.ParentReference{{Name: "gw"}},
					BackendRefs: []aigv1b1.MCPRouteBackendRef{{
						BackendObjectReference: gwapiv1.BackendObjectReference{Name: "svc-a", Namespace: ptr.To(gwapiv1.Namespace("default"))},
						SecurityPolicy:         &aigv1b1.MCPBackendSecurityPolicy{APIKey: apiKey},
					}},
				},
			}
			require.NoError(t, fakeClient.Create(t.Context(), route))
			_, err := c.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(route)})
			require.ErrorContains(t, err, "apiKey has neither a non-empty inline value nor a secretRef")
			requireMCPRouteCondition(t, fakeClient, route, aigv1b1.ConditionTypeNotAccepted, "neither a non-empty inline value nor a secretRef")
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
