// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package controller

import (
	"context"
	"fmt"
	"testing"

	egv1a1 "github.com/envoyproxy/gateway/api/v1alpha1"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	fake2 "k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	ctrlutil "sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"
	gwapiv1a2 "sigs.k8s.io/gateway-api/apis/v1alpha2"
	gwapiv1b1 "sigs.k8s.io/gateway-api/apis/v1beta1"

	aigv1a1 "github.com/envoyproxy/ai-gateway/api/v1alpha1"
	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
	internaltesting "github.com/envoyproxy/ai-gateway/internal/testing"
)

func TestAIGatewayRouteController_Reconcile(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexes(t)
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	c := NewAIGatewayRouteController(fakeClient, fake2.NewClientset(), ctrl.Log, eventCh.Ch, "/v1")

	err := fakeClient.Create(t.Context(), &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "mytarget", Namespace: "default"}})
	require.NoError(t, err)
	err = fakeClient.Create(t.Context(), &aigv1b1.AIGatewayRoute{ObjectMeta: metav1.ObjectMeta{Name: "myroute", Namespace: "default"}})
	require.NoError(t, err)
	_, err = c.Reconcile(t.Context(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "myroute"}})
	require.NoError(t, err)

	// Do it for the second time with a slightly different configuration.
	var current aigv1b1.AIGatewayRoute
	err = fakeClient.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "myroute"}, &current)
	// Make sure the finalizer is added.
	require.NoError(t, err)
	require.Contains(t, current.Finalizers, aiGatewayControllerFinalizer, "Finalizer should be added")
	current.Spec.ParentRefs = []gwapiv1a2.ParentReference{{Name: "mytarget"}}
	err = fakeClient.Update(t.Context(), &current)
	require.NoError(t, err)
	_, err = c.Reconcile(t.Context(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "myroute"}})
	require.NoError(t, err)

	var updated aigv1b1.AIGatewayRoute
	err = fakeClient.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "myroute"}, &updated)
	require.NoError(t, err)

	require.Equal(t, "myroute", updated.Name)
	require.Equal(t, "default", updated.Namespace)
	require.Len(t, updated.Spec.ParentRefs, 1)
	require.Equal(t, "mytarget", string(updated.Spec.ParentRefs[0].Name))

	// Test the case where the AIGatewayRoute is being deleted.
	err = fakeClient.Delete(t.Context(), &aigv1b1.AIGatewayRoute{ObjectMeta: metav1.ObjectMeta{Name: "myroute", Namespace: "default"}})
	require.NoError(t, err)
	_, err = c.Reconcile(t.Context(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "myroute"}})
	require.NoError(t, err)
}

func TestAIGatewayRouteController_Reconcile_SyncError(t *testing.T) {
	// Test error path where syncAIGatewayRoute fails.
	fakeClient := requireNewFakeClientWithIndexes(t)
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	c := NewAIGatewayRouteController(fakeClient, fake2.NewClientset(), ctrl.Log, eventCh.Ch, "/v1")

	// Create a route without creating the filter to cause sync error.
	route := &aigv1b1.AIGatewayRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "errorroute", Namespace: "default"},
		Spec: aigv1b1.AIGatewayRouteSpec{
			Rules: []aigv1b1.AIGatewayRouteRule{
				{
					BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{
						{Name: "nonexistent", Weight: ptr.To[int32](1)},
					},
				},
			},
		},
	}
	err := fakeClient.Create(t.Context(), route)
	require.NoError(t, err)

	// This should fail during sync because backend doesn't exist.
	_, err = c.Reconcile(t.Context(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "errorroute"}})
	require.Error(t, err)

	// Check that status was updated to NotAccepted.
	var updatedRoute aigv1b1.AIGatewayRoute
	err = fakeClient.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "errorroute"}, &updatedRoute)
	require.NoError(t, err)
	require.Len(t, updatedRoute.Status.Conditions, 1)
	require.Equal(t, aigv1b1.ConditionTypeNotAccepted, updatedRoute.Status.Conditions[0].Type)
}

func requireNewFakeClientWithIndexes(t *testing.T) client.Client {
	builder := fake.NewClientBuilder().WithScheme(Scheme).
		WithStatusSubresource(&aigv1b1.AIGatewayRoute{}).
		WithStatusSubresource(&aigv1b1.AIServiceBackend{}).
		WithStatusSubresource(&aigv1b1.BackendSecurityPolicy{})
	err := ApplyIndexing(t.Context(), func(_ context.Context, obj client.Object, field string, extractValue client.IndexerFunc) error {
		builder = builder.WithIndex(obj, field, extractValue)
		return nil
	})
	require.NoError(t, err)
	return builder.Build()
}

func TestAIGatewayRouterController_syncAIGatewayRoute(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexes(t)
	kube := fake2.NewClientset()
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	s := NewAIGatewayRouteController(fakeClient, kube, logr.Discard(), eventCh.Ch, "/")
	require.NotNil(t, s)

	for _, backend := range []*aigv1b1.AIServiceBackend{
		{ObjectMeta: metav1.ObjectMeta{Name: "apple", Namespace: "ns1"}, Spec: aigv1b1.AIServiceBackendSpec{
			BackendRef: gwapiv1.BackendObjectReference{Name: "some-backend1", Namespace: ptr.To[gwapiv1.Namespace]("ns1")},
		}},
		{ObjectMeta: metav1.ObjectMeta{Name: "orange", Namespace: "ns1"}, Spec: aigv1b1.AIServiceBackendSpec{
			BackendRef: gwapiv1.BackendObjectReference{Name: "some-backend2", Namespace: ptr.To[gwapiv1.Namespace]("ns1")},
		}},
	} {
		err := fakeClient.Create(t.Context(), backend, &client.CreateOptions{})
		require.NoError(t, err)
	}

	t.Run("existing", func(t *testing.T) {
		route := &aigv1b1.AIGatewayRoute{
			ObjectMeta: metav1.ObjectMeta{Name: "myroute", Namespace: "ns1"},
			Spec: aigv1b1.AIGatewayRouteSpec{
				Rules: []aigv1b1.AIGatewayRouteRule{
					{
						BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "apple", Weight: ptr.To[int32](1)}, {Name: "orange", Weight: ptr.To[int32](1)}},
					},
				},
			},
		}
		err := fakeClient.Create(t.Context(), route, &client.CreateOptions{})
		require.NoError(t, err)
		httpRoute := &gwapiv1.HTTPRoute{
			ObjectMeta: metav1.ObjectMeta{Name: "myroute", Namespace: "ns1", Labels: map[string]string{managedByLabel: "envoy-ai-gateway"}},
			Spec:       gwapiv1.HTTPRouteSpec{},
		}
		err = fakeClient.Create(t.Context(), httpRoute, &client.CreateOptions{})
		require.NoError(t, err)

		// Then sync, which should update the HTTPRoute.
		require.NoError(t, s.syncAIGatewayRoute(t.Context(), route))
		var updatedHTTPRoute gwapiv1.HTTPRoute
		err = fakeClient.Get(t.Context(), client.ObjectKey{Name: "myroute", Namespace: "ns1"}, &updatedHTTPRoute)
		require.NoError(t, err)
		require.Len(t, updatedHTTPRoute.Spec.Rules, 2) // 1 rule + 1 for the default rule.
		require.Len(t, updatedHTTPRoute.Spec.Rules[0].BackendRefs, 2)
		require.Equal(t, "some-backend1", string(updatedHTTPRoute.Spec.Rules[0].BackendRefs[0].Name))
		require.Equal(t, "some-backend2", string(updatedHTTPRoute.Spec.Rules[0].BackendRefs[1].Name))
		// Defaulting to the empty path, which shouldn't reach in practice.
		require.Empty(t, updatedHTTPRoute.Spec.Rules[1].BackendRefs)
		require.Equal(t, "/", *updatedHTTPRoute.Spec.Rules[1].Matches[0].Path.Value)

		// Check per AIGatewayRoute has the default host rewrite filter.
		var f egv1a1.HTTPRouteFilter
		hostRewriteName := fmt.Sprintf("%s-%s", hostRewriteHTTPFilterName, route.Name)
		err = s.client.Get(t.Context(), client.ObjectKey{Name: hostRewriteName, Namespace: "ns1"}, &f)
		require.NoError(t, err)
		require.Equal(t, hostRewriteName, f.Name)
		ok, _ := ctrlutil.HasOwnerReference(f.OwnerReferences, route, fakeClient.Scheme())
		require.True(t, ok, "expected hostRewriteFilter to have owner reference to AIGatewayRoute")

		// Also check per AIGatewayRoute has default route not found response filter.
		var notFoundFilter egv1a1.HTTPRouteFilter
		notFoundName := fmt.Sprintf("%s-%s", routeNotFoundResponseHTTPFilterName, route.Name)
		err = s.client.Get(t.Context(), client.ObjectKey{Name: notFoundName, Namespace: "ns1"}, &notFoundFilter)
		require.NoError(t, err)
		require.Equal(t, notFoundName, notFoundFilter.Name)
		ok, _ = ctrlutil.HasOwnerReference(notFoundFilter.OwnerReferences, route, fakeClient.Scheme())
		require.True(t, ok, "expected notFoundFilter to have owner reference to AIGatewayRoute")
	})
}

func Test_newHTTPRoute(t *testing.T) {
	for _, ns := range []string{"", "ns1"} {
		t.Run(fmt.Sprintf("namespace-%s", ns), func(t *testing.T) {
			var refNs *gwapiv1.Namespace
			if ns != "" {
				refNs = ptr.To(gwapiv1.Namespace(ns))
			}

			var (
				timeout1       gwapiv1.Duration = "30s"
				timeout2       gwapiv1.Duration = "60s"
				defaultTimeout gwapiv1.Duration = "60s"
			)
			fakeClient := requireNewFakeClientWithIndexes(t)
			eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
			s := NewAIGatewayRouteController(fakeClient, nil, logr.Discard(), eventCh.Ch, "/")
			httpRoute := &gwapiv1.HTTPRoute{
				ObjectMeta: metav1.ObjectMeta{Name: "myroute", Namespace: ns},
				Spec:       gwapiv1.HTTPRouteSpec{},
			}
			aiGatewayRoute := &aigv1b1.AIGatewayRoute{
				ObjectMeta: metav1.ObjectMeta{Name: "myroute", Namespace: ns},
				Spec: aigv1b1.AIGatewayRouteSpec{
					ParentRefs: []gwapiv1a2.ParentReference{
						{
							Name:  "gtw",
							Kind:  ptr.To(gwapiv1a2.Kind("Gateway")),
							Group: ptr.To(gwapiv1a2.Group("gateway.networking.k8s.io")),
						},
					},
					Rules: []aigv1b1.AIGatewayRouteRule{
						{
							BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "apple", Weight: ptr.To[int32](100)}},
							Matches: []aigv1b1.AIGatewayRouteRuleMatch{
								{Headers: []gwapiv1.HTTPHeaderMatch{
									{Name: "x-test", Value: "rule-0"},
								}},
							},
						},
						{
							Name: ptr.To[gwapiv1.SectionName]("weighted-backends"),
							BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{
								{Name: "orange", Weight: ptr.To[int32](100), Priority: ptr.To[uint32](0)},
								{Name: "apple", Weight: ptr.To[int32](100), Priority: ptr.To[uint32](1)},
								{Name: "pineapple", Weight: ptr.To[int32](100), Priority: ptr.To[uint32](2)},
							},
							Matches: []aigv1b1.AIGatewayRouteRuleMatch{
								{Headers: []gwapiv1.HTTPHeaderMatch{
									{Name: "x-test", Value: "rule-1"},
								}},
							},
						},
						{
							BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "foo", Weight: ptr.To[int32](1)}},
							Timeouts:    &gwapiv1.HTTPRouteTimeouts{Request: &timeout1, BackendRequest: &timeout2},
							Matches: []aigv1b1.AIGatewayRouteRuleMatch{
								{Headers: []gwapiv1.HTTPHeaderMatch{
									{Name: "x-test", Value: "rule-2"},
								}},
							},
						},
					},
				},
			}

			for _, backend := range []*aigv1b1.AIServiceBackend{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "apple", Namespace: ns},
					Spec: aigv1b1.AIServiceBackendSpec{
						BackendRef: gwapiv1.BackendObjectReference{Name: "some-backend1", Namespace: refNs},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "orange", Namespace: ns},
					Spec: aigv1b1.AIServiceBackendSpec{
						BackendRef: gwapiv1.BackendObjectReference{Name: "some-backend2", Namespace: refNs},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pineapple", Namespace: ns},
					Spec: aigv1b1.AIServiceBackendSpec{
						BackendRef: gwapiv1.BackendObjectReference{Name: "some-backend3", Namespace: refNs},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: ns},
					Spec: aigv1b1.AIServiceBackendSpec{
						BackendRef: gwapiv1.BackendObjectReference{Name: "some-backend4", Namespace: refNs},
					},
				},
			} {
				err := s.client.Create(t.Context(), backend, &client.CreateOptions{})
				require.NoError(t, err)
			}
			err := s.newHTTPRoute(t.Context(), httpRoute, aiGatewayRoute)
			require.NoError(t, err)

			rewriteFilters := []gwapiv1.HTTPRouteFilter{{
				Type: gwapiv1.HTTPRouteFilterExtensionRef,
				ExtensionRef: &gwapiv1.LocalObjectReference{
					Group: "gateway.envoyproxy.io",
					Kind:  "HTTPRouteFilter",
					Name:  gwapiv1.ObjectName(getHostRewriteFilterName("myroute")),
				},
			}}
			expPath := &gwapiv1.HTTPPathMatch{Value: ptr.To("/")}
			expRules := []gwapiv1.HTTPRouteRule{
				{
					Matches: []gwapiv1.HTTPRouteMatch{
						{Headers: []gwapiv1.HTTPHeaderMatch{{Name: "x-test", Value: "rule-0"}}, Path: expPath},
					},
					BackendRefs: []gwapiv1.HTTPBackendRef{{BackendRef: gwapiv1.BackendRef{BackendObjectReference: gwapiv1.BackendObjectReference{Name: "some-backend1", Namespace: refNs}, Weight: ptr.To[int32](100)}}},
					Timeouts:    &gwapiv1.HTTPRouteTimeouts{Request: &defaultTimeout},
					Filters:     rewriteFilters,
				},
				{
					Name: ptr.To[gwapiv1.SectionName]("weighted-backends"),
					Matches: []gwapiv1.HTTPRouteMatch{
						{Headers: []gwapiv1.HTTPHeaderMatch{{Name: "x-test", Value: "rule-1"}}, Path: expPath},
					},
					BackendRefs: []gwapiv1.HTTPBackendRef{
						{BackendRef: gwapiv1.BackendRef{BackendObjectReference: gwapiv1.BackendObjectReference{Name: "some-backend2", Namespace: refNs}, Weight: ptr.To[int32](100)}},
						{
							BackendRef: gwapiv1.BackendRef{BackendObjectReference: gwapiv1.BackendObjectReference{Name: "some-backend1", Namespace: refNs}, Weight: ptr.To[int32](100)},
							Filters:    []gwapiv1.HTTPRouteFilter{backendPriorityFilterRef(1)},
						},
						{
							BackendRef: gwapiv1.BackendRef{BackendObjectReference: gwapiv1.BackendObjectReference{Name: "some-backend3", Namespace: refNs}, Weight: ptr.To[int32](100)},
							Filters:    []gwapiv1.HTTPRouteFilter{backendPriorityFilterRef(2)},
						},
					},
					Timeouts: &gwapiv1.HTTPRouteTimeouts{Request: &defaultTimeout},
					Filters:  rewriteFilters,
				},
				{
					Matches: []gwapiv1.HTTPRouteMatch{
						{Headers: []gwapiv1.HTTPHeaderMatch{{Name: "x-test", Value: "rule-2"}}, Path: expPath},
					},
					BackendRefs: []gwapiv1.HTTPBackendRef{{BackendRef: gwapiv1.BackendRef{BackendObjectReference: gwapiv1.BackendObjectReference{Name: "some-backend4", Namespace: refNs}, Weight: ptr.To[int32](1)}}},
					Timeouts:    &gwapiv1.HTTPRouteTimeouts{Request: &timeout1, BackendRequest: &timeout2},
					Filters:     rewriteFilters,
				},
				{
					// The default rule.
					Name:    ptr.To[gwapiv1.SectionName]("route-not-found"),
					Matches: []gwapiv1.HTTPRouteMatch{{Path: &gwapiv1.HTTPPathMatch{Value: ptr.To("/")}}},
					Filters: []gwapiv1.HTTPRouteFilter{
						{
							Type: gwapiv1.HTTPRouteFilterExtensionRef,
							ExtensionRef: &gwapiv1.LocalObjectReference{
								Group: "gateway.envoyproxy.io",
								Kind:  "HTTPRouteFilter",
								Name:  gwapiv1.ObjectName(getRouteNotFoundFilterName("myroute")),
							},
						},
					},
				},
			}
			require.Equal(t, expRules, httpRoute.Spec.Rules)
		})
	}
}

func TestAIGatewayRouteController_updateAIGatewayRouteStatus(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexes(t)
	kube := fake2.NewClientset()
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	s := NewAIGatewayRouteController(fakeClient, kube, logr.Discard(), eventCh.Ch, "/v1")

	r := &aigv1b1.AIGatewayRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "route1",
			Namespace:  "default",
			Generation: 1,
		},
	}
	err := s.client.Create(t.Context(), r, &client.CreateOptions{})
	require.NoError(t, err)

	s.updateAIGatewayRouteStatus(t.Context(), r, aigv1b1.ConditionTypeNotAccepted, "err")

	var updatedRoute aigv1b1.AIGatewayRoute
	err = s.client.Get(t.Context(), client.ObjectKey{Name: "route1", Namespace: "default"}, &updatedRoute)
	require.NoError(t, err)
	require.Len(t, updatedRoute.Status.Conditions, 1)
	require.Equal(t, "err", updatedRoute.Status.Conditions[0].Message)
	require.Equal(t, aigv1b1.ConditionTypeNotAccepted, updatedRoute.Status.Conditions[0].Type)
	require.Equal(t, int64(1), updatedRoute.Status.Conditions[0].ObservedGeneration)

	s.updateAIGatewayRouteStatus(t.Context(), &updatedRoute, aigv1b1.ConditionTypeAccepted, "ok")
	err = s.client.Get(t.Context(), client.ObjectKey{Name: "route1", Namespace: "default"}, &updatedRoute)
	require.NoError(t, err)
	require.Len(t, updatedRoute.Status.Conditions, 1)
	require.Equal(t, "ok", updatedRoute.Status.Conditions[0].Message)
	require.Equal(t, aigv1b1.ConditionTypeAccepted, updatedRoute.Status.Conditions[0].Type)
	require.Equal(t, int64(1), updatedRoute.Status.Conditions[0].ObservedGeneration)

	// The reconcile processed generation 1, and the spec is edited to generation 2 before the
	// status is written. The conditions describe generation 1, not the generation the status write
	// re-reads.
	processed := updatedRoute.DeepCopy()
	updatedRoute.Generation = 2
	require.NoError(t, s.client.Update(t.Context(), &updatedRoute))
	for _, conditionType := range []string{aigv1b1.ConditionTypeNotAccepted, aigv1b1.ConditionTypeAccepted} {
		s.updateAIGatewayRouteStatus(t.Context(), processed.DeepCopy(), conditionType, "result")
		var current aigv1b1.AIGatewayRoute
		require.NoError(t, s.client.Get(t.Context(), client.ObjectKeyFromObject(r), &current))
		require.Len(t, current.Status.Conditions, 1)
		require.Equal(t, conditionType, current.Status.Conditions[0].Type)
		require.Equal(t, int64(1), current.Status.Conditions[0].ObservedGeneration)
	}
}

func TestValidateAndGetAIServiceBackend(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexes(t)
	for _, ns := range []string{"default", "other"} {
		require.NoError(t, fakeClient.Create(t.Context(), &aigv1b1.AIServiceBackend{
			ObjectMeta: metav1.ObjectMeta{Name: "test-backend", Namespace: ns},
			Spec:       aigv1b1.AIServiceBackendSpec{BackendRef: gwapiv1.BackendObjectReference{Name: "backend1"}},
		}))
	}
	other := ptr.To(gwapiv1.Namespace("other"))

	result, err := ValidateAndGetAIServiceBackend(t.Context(), fakeClient, "default", &aigv1b1.AIGatewayRouteRuleBackendRef{Name: "test-backend"})
	require.NoError(t, err)
	require.Equal(t, "default", result.Namespace)

	_, err = ValidateAndGetAIServiceBackend(t.Context(), fakeClient, "default", &aigv1b1.AIGatewayRouteRuleBackendRef{Name: "nonexistent"})
	require.Error(t, err)

	// A cross-namespace reference needs a ReferenceGrant.
	crossNamespace := &aigv1b1.AIGatewayRouteRuleBackendRef{Name: "test-backend", Namespace: other}
	_, err = ValidateAndGetAIServiceBackend(t.Context(), fakeClient, "default", crossNamespace)
	require.Error(t, err)

	require.NoError(t, fakeClient.Create(t.Context(), &gwapiv1b1.ReferenceGrant{
		ObjectMeta: metav1.ObjectMeta{Name: "allow-routes", Namespace: "other"},
		Spec: gwapiv1b1.ReferenceGrantSpec{
			From: []gwapiv1b1.ReferenceGrantFrom{{Group: "aigateway.envoyproxy.io", Kind: "AIGatewayRoute", Namespace: "default"}},
			To:   []gwapiv1b1.ReferenceGrantTo{{Group: "aigateway.envoyproxy.io", Kind: "AIServiceBackend"}},
		},
	}))
	result, err = ValidateAndGetAIServiceBackend(t.Context(), fakeClient, "default", crossNamespace)
	require.NoError(t, err)
	require.Equal(t, "other", result.Namespace)
}

func TestAIGatewayRouterController_syncGateway_notFound(t *testing.T) { // This is mostly for coverage.
	fakeClient := requireNewFakeClientWithIndexes(t)
	kube := fake2.NewClientset()
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	s := NewAIGatewayRouteController(fakeClient, kube, logr.Discard(), eventCh.Ch, "/v1")
	err := s.syncGateway(context.Background(), "ns", "non-exist")
	require.Error(t, err)
	require.Contains(t, err.Error(), "not found")
}

func TestAIGatewayRouteController_Reconcile_GatewayNotFound(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexes(t)
	kube := fake2.NewClientset()
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	c := NewAIGatewayRouteController(fakeClient, kube, ctrl.Log, eventCh.Ch, "/v1")

	// Create AIGatewayRoute referencing a non-existent gateway.
	route := &aigv1b1.AIGatewayRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "broken-route",
			Namespace: "default",
		},
		Spec: aigv1b1.AIGatewayRouteSpec{
			ParentRefs: []gwapiv1.ParentReference{{Name: gwapiv1.ObjectName("non-existent")}},
		},
	}
	err := fakeClient.Create(t.Context(), route)
	require.NoError(t, err)

	// Reconcile should fail and mark status as NotAccepted.
	_, err = c.Reconcile(t.Context(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "broken-route"}})
	require.Error(t, err)
	require.Contains(t, err.Error(), "non-existent")

	// Verify the AIGatewayRoute status is NotAccepted.
	var current aigv1b1.AIGatewayRoute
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

	// Verify the AIGatewayRoute status is Accepted.
	err = fakeClient.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "broken-route"}, &current)
	require.NoError(t, err)
	require.Len(t, current.Status.Conditions, 1)
	require.Equal(t, aigv1b1.ConditionTypeAccepted, current.Status.Conditions[0].Type)
	require.Contains(t, current.Status.Conditions[0].Message, "reconciled successfully")
}

func TestAIGatewayRouteController_syncGateway_DeletionWithMissingGateway(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexes(t)
	kube := fake2.NewClientset()
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	c := NewAIGatewayRouteController(fakeClient, kube, ctrl.Log, eventCh.Ch, "/v1")

	// Create the gateway first so that the initial reconcile succeeds.
	err := fakeClient.Create(t.Context(), &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "temp-gw", Namespace: "default"}})
	require.NoError(t, err)

	route := &aigv1b1.AIGatewayRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "route-to-delete",
			Namespace: "default",
		},
		Spec: aigv1b1.AIGatewayRouteSpec{
			ParentRefs: []gwapiv1.ParentReference{{Name: gwapiv1.ObjectName("temp-gw")}},
		},
	}
	err = fakeClient.Create(t.Context(), route)
	require.NoError(t, err)

	// Initial reconcile to add the finalizer.
	_, err = c.Reconcile(t.Context(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "route-to-delete"}})
	require.NoError(t, err)

	// Verify finalizer is present.
	var current aigv1b1.AIGatewayRoute
	err = fakeClient.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "route-to-delete"}, &current)
	require.NoError(t, err)
	require.Contains(t, current.Finalizers, aiGatewayControllerFinalizer)

	// Now delete the gateway (simulating it being removed before the AIGatewayRoute).
	err = fakeClient.Delete(t.Context(), &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "temp-gw", Namespace: "default"}})
	require.NoError(t, err)

	// Delete the AIGatewayRoute.
	err = fakeClient.Delete(t.Context(), &current)
	require.NoError(t, err)

	// Reconcile the deletion — should succeed even though the gateway is gone.
	_, err = c.Reconcile(t.Context(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "route-to-delete"}})
	require.NoError(t, err)

	// Verify the AIGatewayRoute finalizer has been removed (object should be gone or have no finalizer).
	err = fakeClient.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "route-to-delete"}, &current)
	if err == nil {
		require.NotContains(t, current.Finalizers, aiGatewayControllerFinalizer)
	} else {
		require.True(t, apierrors.IsNotFound(err))
	}
}

func Test_newHTTPRoute_InferencePool(t *testing.T) {
	c := requireNewFakeClientWithIndexes(t)

	// Create an AIGatewayRoute with InferencePool backend.
	aiGatewayRoute := &aigv1b1.AIGatewayRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "inference-route",
			Namespace: "test-ns",
		},
		Spec: aigv1b1.AIGatewayRouteSpec{
			Rules: []aigv1b1.AIGatewayRouteRule{
				{
					BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{
						{
							Name:   "test-inference-pool",
							Group:  ptr.To("inference.networking.k8s.io"),
							Kind:   ptr.To("InferencePool"),
							Weight: ptr.To(int32(100)),
						},
					},
				},
			},
		},
	}

	controller := &AIGatewayRouteController{client: c}
	httpRoute := &gwapiv1.HTTPRoute{}

	err := controller.newHTTPRoute(context.Background(), httpRoute, aiGatewayRoute)
	require.NoError(t, err)

	// Verify HTTPRoute has correct backend reference for InferencePool.
	// Note: newHTTPRoute always adds a default "unreachable" rule, so we expect 2 rules total.
	require.Len(t, httpRoute.Spec.Rules, 2)
	require.Len(t, httpRoute.Spec.Rules[0].BackendRefs, 1)

	// Check the first rule (our InferencePool rule).
	backendRef := httpRoute.Spec.Rules[0].BackendRefs[0]
	require.Equal(t, "inference.networking.k8s.io", string(*backendRef.Group))
	require.Equal(t, "InferencePool", string(*backendRef.Kind))
	require.Equal(t, "test-inference-pool", string(backendRef.Name))
	require.Equal(t, "test-ns", string(*backendRef.Namespace))
	require.Equal(t, int32(100), *backendRef.Weight)

	// Check the second rule is the default "route-not-found" rule.
	require.Equal(t, "route-not-found", string(*httpRoute.Spec.Rules[1].Name))
	require.Empty(t, httpRoute.Spec.Rules[1].BackendRefs) // No backend refs for default rule.
}

func Test_newHTTPRoute_InferencePool_CrossNamespace(t *testing.T) {
	newRoute := func(poolNamespace string) *aigv1b1.AIGatewayRoute {
		return &aigv1b1.AIGatewayRoute{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "inference-route",
				Namespace: "gw",
			},
			Spec: aigv1b1.AIGatewayRouteSpec{
				Rules: []aigv1b1.AIGatewayRouteRule{
					{
						BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{
							{
								Name:      "my-pool",
								Namespace: ptr.To(gwapiv1.Namespace(poolNamespace)),
								Group:     ptr.To("inference.networking.k8s.io"),
								Kind:      ptr.To("InferencePool"),
								Weight:    ptr.To(int32(100)),
							},
						},
					},
				},
			},
		}
	}

	referenceGrant := &gwapiv1b1.ReferenceGrant{
		ObjectMeta: metav1.ObjectMeta{Name: "allow-gw", Namespace: "default"},
		Spec: gwapiv1b1.ReferenceGrantSpec{
			From: []gwapiv1b1.ReferenceGrantFrom{{
				Group:     aiServiceBackendGroup,
				Kind:      aiGatewayRouteKind,
				Namespace: "gw",
			}},
			To: []gwapiv1b1.ReferenceGrantTo{{
				Group: inferencePoolGroup,
				Kind:  inferencePoolKind,
			}},
		},
	}

	t.Run("cross-namespace with ReferenceGrant honors the pool namespace", func(t *testing.T) {
		c := requireNewFakeClientWithIndexes(t)
		require.NoError(t, c.Create(t.Context(), referenceGrant))

		controller := &AIGatewayRouteController{client: c, referenceGrantValidator: newReferenceGrantValidator(c)}
		httpRoute := &gwapiv1.HTTPRoute{}
		require.NoError(t, controller.newHTTPRoute(t.Context(), httpRoute, newRoute("default")))

		require.Len(t, httpRoute.Spec.Rules, 2)
		require.Len(t, httpRoute.Spec.Rules[0].BackendRefs, 1)
		backendRef := httpRoute.Spec.Rules[0].BackendRefs[0]
		require.Equal(t, "InferencePool", string(*backendRef.Kind))
		require.Equal(t, "my-pool", string(backendRef.Name))
		// The generated HTTPRoute backendRef must carry the pool's namespace, not the route's.
		require.NotNil(t, backendRef.Namespace)
		require.Equal(t, "default", string(*backendRef.Namespace))
	})

	t.Run("cross-namespace without ReferenceGrant is rejected", func(t *testing.T) {
		c := requireNewFakeClientWithIndexes(t)

		controller := &AIGatewayRouteController{client: c, referenceGrantValidator: newReferenceGrantValidator(c)}
		httpRoute := &gwapiv1.HTTPRoute{}
		err := controller.newHTTPRoute(t.Context(), httpRoute, newRoute("default"))
		require.Error(t, err)
		require.Contains(t, err.Error(), "cross-namespace reference from AIGatewayRoute in namespace gw "+
			"to InferencePool my-pool in namespace default is not permitted")
	})

	t.Run("same-namespace reference needs no ReferenceGrant", func(t *testing.T) {
		c := requireNewFakeClientWithIndexes(t)

		controller := &AIGatewayRouteController{client: c, referenceGrantValidator: newReferenceGrantValidator(c)}
		httpRoute := &gwapiv1.HTTPRoute{}
		require.NoError(t, controller.newHTTPRoute(t.Context(), httpRoute, newRoute("gw")))

		backendRef := httpRoute.Spec.Rules[0].BackendRefs[0]
		require.NotNil(t, backendRef.Namespace)
		require.Equal(t, "gw", string(*backendRef.Namespace))
	})
}

func Test_newHTTPRoute_LabelAndAnnotationPropagation(t *testing.T) {
	c := requireNewFakeClientWithIndexes(t)

	// Create test backends.
	backend := &aigv1b1.AIServiceBackend{
		ObjectMeta: metav1.ObjectMeta{Name: "test-backend", Namespace: "test-ns"},
		Spec: aigv1b1.AIServiceBackendSpec{
			BackendRef: gwapiv1.BackendObjectReference{Name: "some-backend", Namespace: ptr.To(gwapiv1.Namespace("test-ns"))},
		},
	}
	require.NoError(t, c.Create(context.Background(), backend))

	// Create an AIGatewayRoute with custom labels and annotations.
	aiGatewayRoute := &aigv1b1.AIGatewayRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-route",
			Namespace: "test-ns",
			Labels: map[string]string{
				"custom-label-1": "value-1",
				"custom-label-2": "value-2",
			},
			Annotations: map[string]string{
				"custom-annotation-1": "ann-value-1",
				"custom-annotation-2": "ann-value-2",
			},
		},
		Spec: aigv1b1.AIGatewayRouteSpec{
			Rules: []aigv1b1.AIGatewayRouteRule{
				{
					BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{
						{Name: "test-backend", Weight: ptr.To[int32](100)},
					},
				},
			},
		},
	}

	controller := &AIGatewayRouteController{client: c}

	// Test initial HTTPRoute creation with labels and annotations.
	httpRoute := &gwapiv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-route",
			Namespace: "test-ns",
		},
	}

	err := controller.newHTTPRoute(context.Background(), httpRoute, aiGatewayRoute)
	require.NoError(t, err)

	// Verify that all labels from AIGatewayRoute are copied to HTTPRoute.
	require.NotNil(t, httpRoute.Labels)
	require.Equal(t, "value-1", httpRoute.Labels["custom-label-1"])
	require.Equal(t, "value-2", httpRoute.Labels["custom-label-2"])

	// Verify that all annotations from AIGatewayRoute are copied to HTTPRoute.
	require.NotNil(t, httpRoute.Annotations)
	require.Equal(t, "ann-value-1", httpRoute.Annotations["custom-annotation-1"])
	require.Equal(t, "ann-value-2", httpRoute.Annotations["custom-annotation-2"])

	// Verify that controller-specific annotations are also present.
	require.Equal(t, "true", httpRoute.Annotations[httpRouteAnnotationForAIGatewayGeneratedIndication])

	// Test updating existing HTTPRoute with new labels and annotations.
	aiGatewayRoute.Labels["new-label"] = "new-value"
	aiGatewayRoute.Labels["custom-label-1"] = "new-value-1"
	aiGatewayRoute.Annotations["new-annotation"] = "new-ann-value"
	aiGatewayRoute.Annotations["custom-annotation-1"] = "new-ann-value-1"

	err = controller.newHTTPRoute(context.Background(), httpRoute, aiGatewayRoute)
	require.NoError(t, err)

	// Verify new labels and annotations are propagated.
	require.Equal(t, "new-value", httpRoute.Labels["new-label"])
	require.Equal(t, "new-ann-value", httpRoute.Annotations["new-annotation"])
	require.Equal(t, "new-value-1", httpRoute.Labels["custom-label-1"])
	require.Equal(t, "new-ann-value-1", httpRoute.Annotations["custom-annotation-1"])

	// Verify old labels and annotations are still present.
	require.Equal(t, "value-2", httpRoute.Labels["custom-label-2"])
	require.Equal(t, "ann-value-2", httpRoute.Annotations["custom-annotation-2"])
}

func Test_newHTTPRoute_Hostnames_NotSet(t *testing.T) {
	c := requireNewFakeClientWithIndexes(t)

	backend := &aigv1b1.AIServiceBackend{
		ObjectMeta: metav1.ObjectMeta{Name: "test-backend", Namespace: "test-ns"},
		Spec: aigv1b1.AIServiceBackendSpec{
			BackendRef: gwapiv1.BackendObjectReference{Name: "some-backend", Namespace: ptr.To(gwapiv1.Namespace("test-ns"))},
		},
	}
	require.NoError(t, c.Create(context.Background(), backend))

	aiGatewayRoute := &aigv1b1.AIGatewayRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-route",
			Namespace: "test-ns",
		},
		Spec: aigv1b1.AIGatewayRouteSpec{
			Rules: []aigv1b1.AIGatewayRouteRule{
				{
					BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{
						{Name: "test-backend", Weight: ptr.To[int32](100)},
					},
				},
			},
		},
	}

	controller := &AIGatewayRouteController{client: c}
	httpRoute := &gwapiv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-route",
			Namespace: "test-ns",
		},
	}

	err := controller.newHTTPRoute(context.Background(), httpRoute, aiGatewayRoute)
	require.NoError(t, err)

	require.Empty(t, httpRoute.Spec.Hostnames)
}

func Test_newHTTPRoute_Hostnames_Set(t *testing.T) {
	c := requireNewFakeClientWithIndexes(t)

	backend := &aigv1b1.AIServiceBackend{
		ObjectMeta: metav1.ObjectMeta{Name: "test-backend", Namespace: "test-ns"},
		Spec: aigv1b1.AIServiceBackendSpec{
			BackendRef: gwapiv1.BackendObjectReference{Name: "some-backend", Namespace: ptr.To(gwapiv1.Namespace("test-ns"))},
		},
	}
	require.NoError(t, c.Create(context.Background(), backend))

	aiGatewayRoute := &aigv1b1.AIGatewayRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-route",
			Namespace: "test-ns",
		},
		Spec: aigv1b1.AIGatewayRouteSpec{
			Hostnames: []gwapiv1.Hostname{"api.example.com", "*.example.net", "sub.example.com"},
			Rules: []aigv1b1.AIGatewayRouteRule{
				{
					BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{
						{Name: "test-backend", Weight: ptr.To[int32](100)},
					},
				},
			},
		},
	}

	controller := &AIGatewayRouteController{client: c, logger: logr.Discard()}
	httpRoute := &gwapiv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-route",
			Namespace: "test-ns",
		},
	}

	err := controller.newHTTPRoute(context.Background(), httpRoute, aiGatewayRoute)
	require.NoError(t, err)

	expected := []gwapiv1.Hostname{"api.example.com", "*.example.net", "sub.example.com"}
	require.Equal(t, expected, httpRoute.Spec.Hostnames)
}

func TestAIGatewayRouteController_syncGateways_NamespaceDetermination(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexes(t)
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()

	// Create test gateways in different namespaces.
	gateway1 := &gwapiv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "gateway1", Namespace: "default"},
	}
	gateway2 := &gwapiv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "gateway2", Namespace: "other-ns"},
	}

	err := fakeClient.Create(t.Context(), gateway1)
	require.NoError(t, err)
	err = fakeClient.Create(t.Context(), gateway2)
	require.NoError(t, err)

	// Create controller.
	c := NewAIGatewayRouteController(fakeClient, nil, logr.Discard(), eventCh.Ch, "/v1")

	// Test AIGatewayRoute with parent references having different namespace configurations.
	aiGatewayRoute := &aigv1b1.AIGatewayRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-route",
			Namespace: "default", // Route's namespace.
		},
		Spec: aigv1b1.AIGatewayRouteSpec{
			ParentRefs: []gwapiv1a2.ParentReference{
				{
					Name: "gateway1",
					// No namespace specified - should use route's namespace ("default").
				},
				{
					Name:      "gateway2",
					Namespace: ptr.To[gwapiv1a2.Namespace]("other-ns"), // Explicit namespace.
				},
			},
		},
	}

	// Call syncGateways.
	err = c.syncGateways(t.Context(), aiGatewayRoute)
	require.NoError(t, err)

	// Verify that events were sent for both gateways.
	// We should receive 2 events (one for each parent reference).
	gateways := eventCh.RequireItemsEventually(t, 2)
	require.Len(t, gateways, 2)

	// Extract the gateway names and namespaces from the events.
	gw1 := gateways[0]
	gw2 := gateways[1]

	// Verify first gateway: gateway1 in default namespace (inherited from route).
	require.Equal(t, "gateway1", gw1.Name)
	require.Equal(t, "default", gw1.Namespace)

	// Verify second gateway: gateway2 in other-ns (explicitly specified).
	require.Equal(t, "gateway2", gw2.Name)
	require.Equal(t, "other-ns", gw2.Namespace)
}

func TestAIGatewayRouteController_CrossNamespaceBackend_WithReferenceGrant(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexes(t)
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	c := NewAIGatewayRouteController(fakeClient, fake2.NewClientset(), ctrl.Log, eventCh.Ch, "/v1")

	// Create backend in backend-ns namespace
	backend := &aigv1b1.AIServiceBackend{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cross-ns-backend",
			Namespace: "backend-ns",
		},
		Spec: aigv1b1.AIServiceBackendSpec{
			APISchema: aigv1b1.VersionedAPISchema{
				Name:    aigv1b1.APISchemaOpenAI,
				Version: ptr.To("v1"),
			},
			BackendRef: gwapiv1.BackendObjectReference{
				Group: ptr.To(gwapiv1.Group("gateway.envoyproxy.io")),
				Kind:  ptr.To(gwapiv1.Kind("Backend")),
				Name:  "my-backend",
			},
		},
	}
	err := fakeClient.Create(t.Context(), backend)
	require.NoError(t, err)

	// Create ReferenceGrant allowing cross-namespace access
	grant := &gwapiv1b1.ReferenceGrant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "allow-from-route-ns",
			Namespace: "backend-ns",
		},
		Spec: gwapiv1b1.ReferenceGrantSpec{
			From: []gwapiv1b1.ReferenceGrantFrom{
				{
					Group:     "aigateway.envoyproxy.io",
					Kind:      "AIGatewayRoute",
					Namespace: "route-ns",
				},
			},
			To: []gwapiv1b1.ReferenceGrantTo{
				{
					Group: "aigateway.envoyproxy.io",
					Kind:  "AIServiceBackend",
				},
			},
		},
	}
	err = fakeClient.Create(t.Context(), grant)
	require.NoError(t, err)

	// Create AIGatewayRoute in route-ns that references backend in backend-ns
	route := &aigv1b1.AIGatewayRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cross-ns-route",
			Namespace: "route-ns",
		},
		Spec: aigv1b1.AIGatewayRouteSpec{
			Rules: []aigv1b1.AIGatewayRouteRule{
				{
					BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{
						{
							Name:      "cross-ns-backend",
							Namespace: ptr.To(gwapiv1.Namespace("backend-ns")),
							Weight:    ptr.To[int32](1),
						},
					},
				},
			},
		},
	}
	err = fakeClient.Create(t.Context(), route)
	require.NoError(t, err)

	// Reconcile should succeed with ReferenceGrant
	_, err = c.Reconcile(t.Context(), reconcile.Request{
		NamespacedName: types.NamespacedName{Namespace: "route-ns", Name: "cross-ns-route"},
	})
	require.NoError(t, err)

	// Verify that HTTPRoute was created
	var httpRoute gwapiv1.HTTPRoute
	err = fakeClient.Get(t.Context(), types.NamespacedName{
		Namespace: "route-ns",
		Name:      "cross-ns-route",
	}, &httpRoute)
	require.NoError(t, err)

	// Verify the status is Accepted
	var updatedRoute aigv1b1.AIGatewayRoute
	err = fakeClient.Get(t.Context(), types.NamespacedName{
		Namespace: "route-ns",
		Name:      "cross-ns-route",
	}, &updatedRoute)
	require.NoError(t, err)
	require.Len(t, updatedRoute.Status.Conditions, 1)
	require.Equal(t, aigv1b1.ConditionTypeAccepted, updatedRoute.Status.Conditions[0].Type)
}

func TestHashQuotaPolicies(t *testing.T) {
	policyA := &aigv1a1.QuotaPolicy{ObjectMeta: metav1.ObjectMeta{
		Name: "policy-a", Namespace: "namespace-a",
	}}
	policyB := &aigv1a1.QuotaPolicy{ObjectMeta: metav1.ObjectMeta{
		Name: "policy-b", Namespace: "namespace-b",
	}}

	hash, err := hashQuotaPolicies([]*aigv1a1.QuotaPolicy{policyB, policyA})
	require.NoError(t, err)
	require.Len(t, hash, 16)

	reversedHash, err := hashQuotaPolicies([]*aigv1a1.QuotaPolicy{policyA, policyB})
	require.NoError(t, err)
	require.Equal(t, hash, reversedHash)
	require.Empty(t, policyA.Spec.TargetRefs)
	require.Empty(t, policyB.Spec.TargetRefs)
}

func TestFetchEffectiveQuotaPoliciesForRoute(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexes(t)
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	c := NewAIGatewayRouteController(fakeClient, fake2.NewClientset(), ctrl.Log, eventCh.Ch, "/v1")

	policy := &aigv1a1.QuotaPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "policy", Namespace: "route-ns"},
		Spec: aigv1a1.QuotaPolicySpec{
			TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{
				{Group: aiServiceBackendGroup, Kind: aiServiceBackendKind, Name: "backend"},
				{Group: aiServiceBackendGroup, Kind: aiServiceBackendKind, Name: "remote", Namespace: ptr.To(gwapiv1a2.Namespace("backend-ns"))},
			},
		},
	}
	require.NoError(t, fakeClient.Create(t.Context(), policy))

	grant := &gwapiv1b1.ReferenceGrant{
		ObjectMeta: metav1.ObjectMeta{Name: "allow-route-ns", Namespace: "backend-ns"},
		Spec: gwapiv1b1.ReferenceGrantSpec{
			From: []gwapiv1b1.ReferenceGrantFrom{{
				Group: "aigateway.envoyproxy.io", Kind: "QuotaPolicy", Namespace: "route-ns",
			}},
			To: []gwapiv1b1.ReferenceGrantTo{{
				Group: aiServiceBackendGroup, Kind: aiServiceBackendKind, Name: ptr.To(gwapiv1b1.ObjectName("remote")),
			}},
		},
	}
	require.NoError(t, fakeClient.Create(t.Context(), grant))

	route := &aigv1b1.AIGatewayRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "route", Namespace: "route-ns"},
		Spec: aigv1b1.AIGatewayRouteSpec{Rules: []aigv1b1.AIGatewayRouteRule{
			{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{
				{Name: "backend"},
				{Name: "backend"},
				{Name: "remote", Namespace: ptr.To(gwapiv1.Namespace("backend-ns"))},
				{Name: "pool", Group: ptr.To("inference.networking.k8s.io"), Kind: ptr.To("InferencePool")},
			}},
		}},
	}

	policies, err := c.fetchEffectiveQuotaPoliciesForRoute(t.Context(), route)
	require.NoError(t, err)
	require.Len(t, policies, 1)
	require.Equal(t, "route-ns/policy", policies[0].Namespace+"/"+policies[0].Name)
	require.Len(t, policies[0].Spec.TargetRefs, 2)
	require.Equal(t, "backend", string(policies[0].Spec.TargetRefs[0].Name))
	require.Equal(t, "remote", string(policies[0].Spec.TargetRefs[1].Name))

	// Removing a target must be reflected on the next lookup; deduplication
	// must not retain the previously effective target set.
	policy.Spec.TargetRefs = []gwapiv1a2.NamespacedPolicyTargetReference{{
		Group: aiServiceBackendGroup, Kind: aiServiceBackendKind, Name: "backend",
	}}
	require.NoError(t, fakeClient.Update(t.Context(), policy))
	policies, err = c.fetchEffectiveQuotaPoliciesForRoute(t.Context(), route)
	require.NoError(t, err)
	require.Len(t, policies, 1)
	require.Len(t, policies[0].Spec.TargetRefs, 1)
	require.Equal(t, "backend", string(policies[0].Spec.TargetRefs[0].Name))

	// Deleting the policy must remove it from the effective result entirely.
	require.NoError(t, fakeClient.Delete(t.Context(), policy))
	policies, err = c.fetchEffectiveQuotaPoliciesForRoute(t.Context(), route)
	require.NoError(t, err)
	require.Empty(t, policies)
}

func TestAIGatewayRouteController_CrossNamespaceBackend_WithoutReferenceGrant(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexes(t)
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	c := NewAIGatewayRouteController(fakeClient, fake2.NewClientset(), ctrl.Log, eventCh.Ch, "/v1")

	// Create backend in backend-ns namespace
	backend := &aigv1b1.AIServiceBackend{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cross-ns-backend",
			Namespace: "backend-ns",
		},
		Spec: aigv1b1.AIServiceBackendSpec{
			APISchema: aigv1b1.VersionedAPISchema{
				Name:    aigv1b1.APISchemaOpenAI,
				Version: ptr.To("v1"),
			},
			BackendRef: gwapiv1.BackendObjectReference{
				Group: ptr.To(gwapiv1.Group("gateway.envoyproxy.io")),
				Kind:  ptr.To(gwapiv1.Kind("Backend")),
				Name:  "my-backend",
			},
		},
	}
	err := fakeClient.Create(t.Context(), backend)
	require.NoError(t, err)

	// Create AIGatewayRoute in route-ns that references backend in backend-ns
	// WITHOUT creating a ReferenceGrant
	route := &aigv1b1.AIGatewayRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cross-ns-route",
			Namespace: "route-ns",
		},
		Spec: aigv1b1.AIGatewayRouteSpec{
			Rules: []aigv1b1.AIGatewayRouteRule{
				{
					BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{
						{
							Name:      "cross-ns-backend",
							Namespace: ptr.To(gwapiv1.Namespace("backend-ns")),
							Weight:    ptr.To[int32](1),
						},
					},
				},
			},
		},
	}
	err = fakeClient.Create(t.Context(), route)
	require.NoError(t, err)

	// Reconcile should fail without ReferenceGrant
	_, err = c.Reconcile(t.Context(), reconcile.Request{
		NamespacedName: types.NamespacedName{Namespace: "route-ns", Name: "cross-ns-route"},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "is not permitted")
	require.Contains(t, err.Error(), "no valid ReferenceGrant found")

	// Verify the status is NotAccepted
	var updatedRoute aigv1b1.AIGatewayRoute
	err = fakeClient.Get(t.Context(), types.NamespacedName{
		Namespace: "route-ns",
		Name:      "cross-ns-route",
	}, &updatedRoute)
	require.NoError(t, err)
	require.Len(t, updatedRoute.Status.Conditions, 1)
	require.Equal(t, aigv1b1.ConditionTypeNotAccepted, updatedRoute.Status.Conditions[0].Type)
}

// TestAIGatewayRouteController_CrossNamespaceBackend_ReferenceGrantRevoked verifies that once a
// ReferenceGrant that used to authorize a cross-namespace backend is removed, the HTTPRoute and the
// parent Gateways are still synced to drop the now-unauthorized backend, instead of staying frozen at
// their last-good state while only the AIGatewayRoute's own status flips to NotAccepted.
func TestAIGatewayRouteController_CrossNamespaceBackend_ReferenceGrantRevoked(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexes(t)
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	c := NewAIGatewayRouteController(fakeClient, fake2.NewClientset(), ctrl.Log, eventCh.Ch, "/v1")

	err := fakeClient.Create(t.Context(), &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "mygateway", Namespace: "route-ns"}})
	require.NoError(t, err)

	backend := &aigv1b1.AIServiceBackend{
		ObjectMeta: metav1.ObjectMeta{Name: "cross-ns-backend", Namespace: "backend-ns"},
		Spec: aigv1b1.AIServiceBackendSpec{
			APISchema: aigv1b1.VersionedAPISchema{Name: aigv1b1.APISchemaOpenAI, Version: ptr.To("v1")},
			BackendRef: gwapiv1.BackendObjectReference{
				Group: ptr.To(gwapiv1.Group("gateway.envoyproxy.io")),
				Kind:  ptr.To(gwapiv1.Kind("Backend")),
				Name:  "my-backend",
			},
		},
	}
	err = fakeClient.Create(t.Context(), backend)
	require.NoError(t, err)

	grant := &gwapiv1b1.ReferenceGrant{
		ObjectMeta: metav1.ObjectMeta{Name: "allow-from-route-ns", Namespace: "backend-ns"},
		Spec: gwapiv1b1.ReferenceGrantSpec{
			From: []gwapiv1b1.ReferenceGrantFrom{{Group: "aigateway.envoyproxy.io", Kind: "AIGatewayRoute", Namespace: "route-ns"}},
			To:   []gwapiv1b1.ReferenceGrantTo{{Group: "aigateway.envoyproxy.io", Kind: "AIServiceBackend"}},
		},
	}
	err = fakeClient.Create(t.Context(), grant)
	require.NoError(t, err)

	route := &aigv1b1.AIGatewayRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "cross-ns-route", Namespace: "route-ns"},
		Spec: aigv1b1.AIGatewayRouteSpec{
			ParentRefs: []gwapiv1a2.ParentReference{{Name: "mygateway"}},
			Rules: []aigv1b1.AIGatewayRouteRule{
				{
					BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{
						{Name: "cross-ns-backend", Namespace: ptr.To(gwapiv1.Namespace("backend-ns")), Weight: ptr.To[int32](1)},
					},
				},
			},
		},
	}
	err = fakeClient.Create(t.Context(), route)
	require.NoError(t, err)

	// First reconcile succeeds with the grant in place: the HTTPRoute has the backend and the parent
	// Gateway is notified.
	_, err = c.Reconcile(t.Context(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "route-ns", Name: "cross-ns-route"}})
	require.NoError(t, err)
	eventCh.RequireItemsEventually(t, 1)

	var httpRoute gwapiv1.HTTPRoute
	err = fakeClient.Get(t.Context(), types.NamespacedName{Namespace: "route-ns", Name: "cross-ns-route"}, &httpRoute)
	require.NoError(t, err)
	require.Len(t, httpRoute.Spec.Rules[0].BackendRefs, 1)

	// Revoke the grant.
	err = fakeClient.Delete(t.Context(), grant)
	require.NoError(t, err)

	// Second reconcile: the AIGatewayRoute is NotAccepted, but the HTTPRoute must still be updated to
	// drop the now-unauthorized backend, and the parent Gateway must still be notified so the
	// filter-config Secret gets rebuilt without the stale credentials.
	_, err = c.Reconcile(t.Context(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "route-ns", Name: "cross-ns-route"}})
	require.Error(t, err)
	require.Contains(t, err.Error(), "no valid ReferenceGrant found")
	eventCh.RequireItemsEventually(t, 1)

	err = fakeClient.Get(t.Context(), types.NamespacedName{Namespace: "route-ns", Name: "cross-ns-route"}, &httpRoute)
	require.NoError(t, err)
	require.Empty(t, httpRoute.Spec.Rules[0].BackendRefs)

	var updatedRoute aigv1b1.AIGatewayRoute
	err = fakeClient.Get(t.Context(), types.NamespacedName{Namespace: "route-ns", Name: "cross-ns-route"}, &updatedRoute)
	require.NoError(t, err)
	require.Len(t, updatedRoute.Status.Conditions, 1)
	require.Equal(t, aigv1b1.ConditionTypeNotAccepted, updatedRoute.Status.Conditions[0].Type)
}

func TestAIGatewayRouteController_SameNamespaceBackend_NoReferenceGrantNeeded(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexes(t)
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	c := NewAIGatewayRouteController(fakeClient, fake2.NewClientset(), ctrl.Log, eventCh.Ch, "/v1")

	// Create backend in same namespace as route
	backend := &aigv1b1.AIServiceBackend{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "same-ns-backend",
			Namespace: "default",
		},
		Spec: aigv1b1.AIServiceBackendSpec{
			APISchema: aigv1b1.VersionedAPISchema{
				Name:    aigv1b1.APISchemaOpenAI,
				Version: ptr.To("v1"),
			},
			BackendRef: gwapiv1.BackendObjectReference{
				Group: ptr.To(gwapiv1.Group("gateway.envoyproxy.io")),
				Kind:  ptr.To(gwapiv1.Kind("Backend")),
				Name:  "my-backend",
			},
		},
	}
	err := fakeClient.Create(t.Context(), backend)
	require.NoError(t, err)

	// Create AIGatewayRoute in same namespace
	route := &aigv1b1.AIGatewayRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "same-ns-route",
			Namespace: "default",
		},
		Spec: aigv1b1.AIGatewayRouteSpec{
			Rules: []aigv1b1.AIGatewayRouteRule{
				{
					BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{
						{
							Name:   "same-ns-backend",
							Weight: ptr.To[int32](1),
							// No namespace specified, should use route's namespace
						},
					},
				},
			},
		},
	}
	err = fakeClient.Create(t.Context(), route)
	require.NoError(t, err)

	// Reconcile should succeed without ReferenceGrant for same-namespace reference
	_, err = c.Reconcile(t.Context(), reconcile.Request{
		NamespacedName: types.NamespacedName{Namespace: "default", Name: "same-ns-route"},
	})
	require.NoError(t, err)

	// Verify the status is Accepted
	var updatedRoute aigv1b1.AIGatewayRoute
	err = fakeClient.Get(t.Context(), types.NamespacedName{
		Namespace: "default",
		Name:      "same-ns-route",
	}, &updatedRoute)
	require.NoError(t, err)
	require.Len(t, updatedRoute.Status.Conditions, 1)
	require.Equal(t, aigv1b1.ConditionTypeAccepted, updatedRoute.Status.Conditions[0].Type)
}

// newQuotaPolicy is a small helper to build a QuotaPolicy targeting the given AIServiceBackends.
func newQuotaPolicy(name, namespace string, limit uint, targets ...string) *aigv1a1.QuotaPolicy {
	refs := make([]gwapiv1a2.NamespacedPolicyTargetReference, 0, len(targets))
	for _, tName := range targets {
		refs = append(refs, gwapiv1a2.NamespacedPolicyTargetReference{
			Group: "aigateway.envoyproxy.io",
			Kind:  "AIServiceBackend",
			Name:  gwapiv1.ObjectName(tName),
		})
	}
	return &aigv1a1.QuotaPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: aigv1a1.QuotaPolicySpec{
			TargetRefs: refs,
			ServiceQuota: aigv1a1.ServiceQuotaDefinition{
				Quota: aigv1a1.QuotaValue{Limit: limit, Duration: "1m"},
			},
		},
	}
}

func Test_newHTTPRoute_quotaPolicyHash(t *testing.T) {
	const ns = "default"
	newController := func(client client.Client) *AIGatewayRouteController {
		require.NoError(t, client.Create(t.Context(), &aigv1b1.AIServiceBackend{
			ObjectMeta: metav1.ObjectMeta{Name: "apple", Namespace: ns},
			Spec:       aigv1b1.AIServiceBackendSpec{BackendRef: gwapiv1.BackendObjectReference{Name: "some-backend"}},
		}))
		eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
		return NewAIGatewayRouteController(client, fake2.NewClientset(), logr.Discard(), eventCh.Ch, "/")
	}
	// quotaPolicyHash returns the QuotaPolicy hash annotation that newHTTPRoute stamps on the HTTPRoute.
	quotaPolicyHash := func(c *AIGatewayRouteController, route *aigv1b1.AIGatewayRoute) (string, error) {
		var httpRoute gwapiv1.HTTPRoute
		err := c.newHTTPRoute(t.Context(), &httpRoute, route)
		return httpRoute.Annotations[httpRouteQuotaPolicyHashAnnotationKey], err
	}
	newRoute := func() *aigv1b1.AIGatewayRoute {
		return &aigv1b1.AIGatewayRoute{
			ObjectMeta: metav1.ObjectMeta{Name: "myroute", Namespace: ns},
			Spec: aigv1b1.AIGatewayRouteSpec{
				Rules: []aigv1b1.AIGatewayRouteRule{
					{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "apple", Weight: ptr.To[int32](1)}}},
				},
			},
		}
	}

	t.Run("no policy returns empty hash", func(t *testing.T) {
		fakeClient := requireNewFakeClientWithIndexes(t)
		c := newController(fakeClient)
		hash, err := quotaPolicyHash(c, newRoute())
		require.NoError(t, err)
		require.Empty(t, hash)
	})

	t.Run("policy produces stable non-empty hash", func(t *testing.T) {
		fakeClient := requireNewFakeClientWithIndexes(t)
		c := newController(fakeClient)
		require.NoError(t, fakeClient.Create(t.Context(), newQuotaPolicy("qp", ns, 100, "apple")))

		hash1, err := quotaPolicyHash(c, newRoute())
		require.NoError(t, err)
		require.NotEmpty(t, hash1)

		// Deterministic: computing again yields the same hash.
		hash2, err := quotaPolicyHash(c, newRoute())
		require.NoError(t, err)
		require.Equal(t, hash1, hash2)
	})

	t.Run("value change produces different hash", func(t *testing.T) {
		fakeClient := requireNewFakeClientWithIndexes(t)
		c := newController(fakeClient)
		qp := newQuotaPolicy("qp", ns, 100, "apple")
		require.NoError(t, fakeClient.Create(t.Context(), qp))
		before, err := quotaPolicyHash(c, newRoute())
		require.NoError(t, err)

		// Bump only the limit value (no structural change).
		require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(qp), qp))
		qp.Spec.ServiceQuota.Quota.Limit = 200
		require.NoError(t, fakeClient.Update(t.Context(), qp))

		after, err := quotaPolicyHash(c, newRoute())
		require.NoError(t, err)
		require.NotEqual(t, before, after, "a limit-value change must change the hash")
	})

	t.Run("structural change produces different hash", func(t *testing.T) {
		fakeClient := requireNewFakeClientWithIndexes(t)
		c := newController(fakeClient)
		qp := newQuotaPolicy("qp", ns, 100, "apple")
		require.NoError(t, fakeClient.Create(t.Context(), qp))
		before, err := quotaPolicyHash(c, newRoute())
		require.NoError(t, err)

		// Add a per-model quota (structural change).
		require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(qp), qp))
		qp.Spec.PerModelQuotas = []aigv1a1.PerModelQuota{{
			ModelName: ptr.To("gpt-4"),
			Quota:     aigv1a1.QuotaDefinition{DefaultBucket: aigv1a1.QuotaValue{Limit: 10, Duration: "1m"}},
		}}
		require.NoError(t, fakeClient.Update(t.Context(), qp))

		after, err := quotaPolicyHash(c, newRoute())
		require.NoError(t, err)
		require.NotEqual(t, before, after, "a structural change must change the hash")
	})

	t.Run("fromMetadata-only change produces different hash", func(t *testing.T) {
		fakeClient := requireNewFakeClientWithIndexes(t)
		c := newController(fakeClient)
		qp := newQuotaPolicy("qp", ns, 100, "apple")
		qp.Spec.PerModelQuotas = []aigv1a1.PerModelQuota{{
			ModelName: ptr.To("gpt-4"),
			Quota: aigv1a1.QuotaDefinition{
				DefaultBucket: aigv1a1.QuotaValue{
					Limit: 10, Duration: "1m",
					FromMetadata: &aigv1a1.QuotaLimitFromMetadata{
						Namespace: "envoy.filters.http.ext_authz",
						Key:       "total_limit",
					},
				},
			},
		}}
		require.NoError(t, fakeClient.Create(t.Context(), qp))
		before, err := quotaPolicyHash(c, newRoute())
		require.NoError(t, err)

		require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(qp), qp))
		qp.Spec.PerModelQuotas[0].Quota.DefaultBucket.FromMetadata.Key = "other_limit"
		require.NoError(t, fakeClient.Update(t.Context(), qp))

		after, err := quotaPolicyHash(c, newRoute())
		require.NoError(t, err)
		require.NotEqual(t, before, after, "changing only fromMetadata.key must change the hash")
	})

	t.Run("terminating policy is ignored", func(t *testing.T) {
		fakeClient := requireNewFakeClientWithIndexes(t)
		c := newController(fakeClient)
		qp := newQuotaPolicy("qp", ns, 100, "apple")
		// A finalizer makes the fake client keep the object (terminating) after Delete instead of
		// removing it, mimicking the window during deletion when the policy is still listable.
		qp.Finalizers = []string{aiGatewayControllerFinalizer}
		require.NoError(t, fakeClient.Create(t.Context(), qp))

		// While live, the policy contributes to a non-empty hash.
		live, err := quotaPolicyHash(c, newRoute())
		require.NoError(t, err)
		require.NotEmpty(t, live)

		// Mark the policy for deletion; it remains listable because of the finalizer.
		require.NoError(t, fakeClient.Delete(t.Context(), qp))
		var terminating aigv1a1.QuotaPolicy
		require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(qp), &terminating))
		require.False(t, terminating.DeletionTimestamp.IsZero(), "policy should be terminating, not removed")

		// A terminating policy must be treated as already-absent, yielding an empty hash.
		got, err := quotaPolicyHash(c, newRoute())
		require.NoError(t, err)
		require.Empty(t, got, "a terminating QuotaPolicy must be excluded from the hash")
	})

	t.Run("hash is independent of policy discovery order", func(t *testing.T) {
		fakeClient := requireNewFakeClientWithIndexes(t)
		c := newController(fakeClient)
		// Two policies target the same backend; the hash must be stable regardless of listing order.
		require.NoError(t, fakeClient.Create(t.Context(), newQuotaPolicy("qp-b", ns, 200, "apple")))
		require.NoError(t, fakeClient.Create(t.Context(), newQuotaPolicy("qp-a", ns, 100, "apple")))
		hash1, err := quotaPolicyHash(c, newRoute())
		require.NoError(t, err)
		hash2, err := quotaPolicyHash(c, newRoute())
		require.NoError(t, err)
		require.Equal(t, hash1, hash2)
		require.NotEmpty(t, hash1)
	})

	t.Run("InferencePool backends are ignored", func(t *testing.T) {
		fakeClient := requireNewFakeClientWithIndexes(t)
		c := newController(fakeClient)
		route := &aigv1b1.AIGatewayRoute{
			ObjectMeta: metav1.ObjectMeta{Name: "poolroute", Namespace: ns},
			Spec: aigv1b1.AIGatewayRouteSpec{
				Rules: []aigv1b1.AIGatewayRouteRule{
					{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{
						Name:  "mypool",
						Group: ptr.To("inference.networking.k8s.io"),
						Kind:  ptr.To("InferencePool"),
					}}},
				},
			},
		}
		hash, err := quotaPolicyHash(c, route)
		require.NoError(t, err)
		require.Empty(t, hash)
	})
}

// Test_newHTTPRoute_QuotaPolicyHashAnnotation verifies that the HTTPRoute generated for an
// AIGatewayRoute carries the QuotaPolicy hash annotation and that it changes when the QuotaPolicy
// changes. This is the mechanism that forces Envoy Gateway to re-translate (and re-run the
// extension server's PostTranslateModify) when a QuotaPolicy is updated.
func Test_newHTTPRoute_QuotaPolicyHashAnnotation(t *testing.T) {
	const ns = "default"
	fakeClient := requireNewFakeClientWithIndexes(t)
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	c := NewAIGatewayRouteController(fakeClient, fake2.NewClientset(), logr.Discard(), eventCh.Ch, "/")

	backend := &aigv1b1.AIServiceBackend{
		ObjectMeta: metav1.ObjectMeta{Name: "apple", Namespace: ns},
		Spec:       aigv1b1.AIServiceBackendSpec{BackendRef: gwapiv1.BackendObjectReference{Name: "some-backend"}},
	}
	require.NoError(t, fakeClient.Create(t.Context(), backend))

	aiGatewayRoute := &aigv1b1.AIGatewayRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "myroute", Namespace: ns},
		Spec: aigv1b1.AIGatewayRouteSpec{
			Rules: []aigv1b1.AIGatewayRouteRule{
				{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "apple", Weight: ptr.To[int32](1)}}},
			},
		},
	}

	// No QuotaPolicy yet: the annotation must be absent.
	httpRoute := &gwapiv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Name: "myroute", Namespace: ns}}
	require.NoError(t, c.newHTTPRoute(t.Context(), httpRoute, aiGatewayRoute))
	_, ok := httpRoute.Annotations[httpRouteQuotaPolicyHashAnnotationKey]
	require.False(t, ok, "annotation should be absent when no QuotaPolicy applies")

	// Attach a QuotaPolicy: the annotation must now be present.
	qp := newQuotaPolicy("qp", ns, 100, "apple")
	require.NoError(t, fakeClient.Create(t.Context(), qp))
	require.NoError(t, c.newHTTPRoute(t.Context(), httpRoute, aiGatewayRoute))
	hashWith := httpRoute.Annotations[httpRouteQuotaPolicyHashAnnotationKey]
	require.NotEmpty(t, hashWith, "annotation should be set when a QuotaPolicy applies")

	// Update the QuotaPolicy: the annotation value must change so the HTTPRoute is a real (non-no-op) update.
	require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(qp), qp))
	qp.Spec.ServiceQuota.Quota.Limit = 999
	require.NoError(t, fakeClient.Update(t.Context(), qp))
	require.NoError(t, c.newHTTPRoute(t.Context(), httpRoute, aiGatewayRoute))
	hashUpdated := httpRoute.Annotations[httpRouteQuotaPolicyHashAnnotationKey]
	require.NotEmpty(t, hashUpdated)
	require.NotEqual(t, hashWith, hashUpdated, "annotation must change when the QuotaPolicy changes")

	// Delete the QuotaPolicy: the annotation must be removed again.
	require.NoError(t, fakeClient.Delete(t.Context(), qp))
	require.NoError(t, c.newHTTPRoute(t.Context(), httpRoute, aiGatewayRoute))
	_, ok = httpRoute.Annotations[httpRouteQuotaPolicyHashAnnotationKey]
	require.False(t, ok, "annotation should be removed when the QuotaPolicy is deleted")
}

func newBackendPriorityTestController(t *testing.T) (*AIGatewayRouteController, client.Client) {
	fakeClient := requireNewFakeClientWithIndexes(t)
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	return NewAIGatewayRouteController(fakeClient, fake2.NewClientset(), logr.Discard(), eventCh.Ch, "/"), fakeClient
}

func createAIServiceBackends(t *testing.T, c client.Client, ns string, names ...string) {
	for _, name := range names {
		require.NoError(t, c.Create(t.Context(), &aigv1b1.AIServiceBackend{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: aigv1b1.AIServiceBackendSpec{BackendRef: gwapiv1.BackendObjectReference{
				Name:  gwapiv1.ObjectName(name + "-backend"),
				Group: ptr.To(gwapiv1.Group(egv1a1.GroupVersion.Group)),
				Kind:  ptr.To(gwapiv1.Kind(egv1a1.KindBackend)),
			}},
		}))
	}
}

func requireFilterNotFound(t *testing.T, c client.Client, ns string, priority int32) {
	t.Helper()
	var f egv1a1.HTTPRouteFilter
	err := c.Get(t.Context(), client.ObjectKey{Name: getBackendPriorityFilterName(priority), Namespace: ns}, &f)
	require.True(t, apierrors.IsNotFound(err), "expected HTTPRouteFilter for priority %d to be deleted, got %v", priority, err)
}

func TestAIGatewayRouteController_syncAIGatewayRoute_backendPriority(t *testing.T) {
	const ns = "ns1"
	s, fakeClient := newBackendPriorityTestController(t)
	createAIServiceBackends(t, fakeClient, ns, "primary", "secondary", "tertiary")

	newRoute := func(name string, priorities ...uint32) *aigv1b1.AIGatewayRoute {
		var refs []aigv1b1.AIGatewayRouteRuleBackendRef
		for i, p := range priorities {
			refs = append(refs, aigv1b1.AIGatewayRouteRuleBackendRef{
				Name:     []string{"primary", "secondary", "tertiary"}[i],
				Priority: ptr.To(p),
			})
		}
		return &aigv1b1.AIGatewayRoute{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       aigv1b1.AIGatewayRouteSpec{Rules: []aigv1b1.AIGatewayRouteRule{{BackendRefs: refs}}},
		}
	}
	getHTTPRoute := func(name string) *gwapiv1.HTTPRoute {
		var hr gwapiv1.HTTPRoute
		require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKey{Name: name, Namespace: ns}, &hr))
		return &hr
	}
	getFilter := func(priority int32) *egv1a1.HTTPRouteFilter {
		var f egv1a1.HTTPRouteFilter
		require.NoError(t, fakeClient.Get(t.Context(),
			client.ObjectKey{Name: getBackendPriorityFilterName(priority), Namespace: ns}, &f))
		return &f
	}

	// An HTTPRoute generated by a previous version, carrying the legacy annotation.
	route := newRoute("route1", 0, 1)
	require.NoError(t, fakeClient.Create(t.Context(), route))
	require.NoError(t, fakeClient.Create(t.Context(), &gwapiv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name: "route1", Namespace: ns,
			Annotations: map[string]string{legacyHTTPRouteBackendRefPriorityAnnotationKey: "0:primary:0,0:secondary:1"},
		},
	}))

	require.NoError(t, s.syncAIGatewayRoute(t.Context(), route))
	hr := getHTTPRoute("route1")
	require.NotContains(t, hr.Annotations, legacyHTTPRouteBackendRefPriorityAnnotationKey)
	backendRefs := hr.Spec.Rules[0].BackendRefs
	require.Len(t, backendRefs, 2)
	require.Empty(t, backendRefs[0].Filters, "priority 0 is the default and needs no filter")
	require.Equal(t, []gwapiv1.HTTPRouteFilter{backendPriorityFilterRef(1)}, backendRefs[1].Filters)
	require.Equal(t, []int32{1}, referencedBackendPriorities(hr))

	f := getFilter(1)
	require.Equal(t, ptr.To[int32](1), f.Spec.BackendPriority)
	require.Equal(t, "1", f.Labels[backendPriorityHTTPFilterLabelKey])
	require.Equal(t, managedByValue, f.Labels[managedByLabel])
	require.Empty(t, f.OwnerReferences, "the filter is shared across AIGatewayRoutes and must not be owned by one")

	// A second route in the same namespace shares the existing filter and gets its own new one.
	route2 := newRoute("route2", 0, 1, 2)
	require.NoError(t, fakeClient.Create(t.Context(), route2))
	require.NoError(t, s.syncAIGatewayRoute(t.Context(), route2))
	require.Equal(t, []int32{1, 2}, referencedBackendPriorities(getHTTPRoute("route2")))
	require.Equal(t, ptr.To[int32](2), getFilter(2).Spec.BackendPriority)

	// A priority-only change changes the generated HTTPRoute, so Envoy Gateway re-translates it.
	before := getHTTPRoute("route1").Spec
	route.Spec.Rules[0].BackendRefs[1].Priority = ptr.To[uint32](3)
	require.NoError(t, fakeClient.Update(t.Context(), route))
	require.NoError(t, s.syncAIGatewayRoute(t.Context(), route))
	after := getHTTPRoute("route1").Spec
	require.NotEqual(t, before, after)
	require.Equal(t, []int32{3}, referencedBackendPriorities(getHTTPRoute("route1")))
	require.Equal(t, ptr.To[int32](3), getFilter(3).Spec.BackendPriority)
	// The filter for 1 is no longer referenced by route1 but is still used by route2, so it is kept.
	getFilter(1)

	// Once route2 stops using 1 and 2 as well, both filters are deleted, while 3 is still used by route1.
	route2.Spec.Rules[0].BackendRefs = route2.Spec.Rules[0].BackendRefs[:1]
	require.NoError(t, fakeClient.Update(t.Context(), route2))
	require.NoError(t, s.syncAIGatewayRoute(t.Context(), route2))
	require.Empty(t, referencedBackendPriorities(getHTTPRoute("route2")))
	requireFilterNotFound(t, fakeClient, ns, 1)
	requireFilterNotFound(t, fakeClient, ns, 2)
	getFilter(3)

	// Deleting route1, the last user of 3, deletes that filter.
	require.NoError(t, fakeClient.Delete(t.Context(), route))
	var deleting aigv1b1.AIGatewayRoute
	require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(route), &deleting))
	require.False(t, deleting.DeletionTimestamp.IsZero())
	require.NoError(t, s.syncAIGatewayRoute(t.Context(), &deleting))
	requireFilterNotFound(t, fakeClient, ns, 3)
}

func TestAIGatewayRouteController_ensureBackendPriorityHTTPRouteFilters_conflict(t *testing.T) {
	s, fakeClient := newBackendPriorityTestController(t)
	// A user-managed filter that happens to have the same name but does not set the priority.
	require.NoError(t, fakeClient.Create(t.Context(), &egv1a1.HTTPRouteFilter{
		ObjectMeta: metav1.ObjectMeta{Name: getBackendPriorityFilterName(1), Namespace: "ns"},
	}))
	hr := &gwapiv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: "ns"},
		Spec: gwapiv1.HTTPRouteSpec{Rules: []gwapiv1.HTTPRouteRule{{BackendRefs: []gwapiv1.HTTPBackendRef{
			{Filters: []gwapiv1.HTTPRouteFilter{backendPriorityFilterRef(1)}},
		}}}},
	}
	require.ErrorContains(t, s.ensureBackendPriorityHTTPRouteFilters(t.Context(), hr), "is not managed by the AI Gateway controller")

	// The same goes for one that sets the expected priority but lacks the managed labels: the controller only
	// relies on filters it manages, since only those are watched for deletion.
	matching := generateBackendPriorityHTTPRouteFilter("ns", 2)
	matching.Labels = nil
	require.NoError(t, fakeClient.Create(t.Context(), matching))
	hr.Spec.Rules[0].BackendRefs[0].Filters = []gwapiv1.HTTPRouteFilter{backendPriorityFilterRef(2)}
	require.ErrorContains(t, s.ensureBackendPriorityHTTPRouteFilters(t.Context(), hr), "is not managed by the AI Gateway controller")
}

func TestAIGatewayRouteController_ensureBackendPriorityHTTPRouteFilters_restoresEditedFilter(t *testing.T) {
	s, fakeClient := newBackendPriorityTestController(t)
	// A managed filter whose spec and priority label were edited out of band.
	edited := generateBackendPriorityHTTPRouteFilter("ns", 3)
	edited.Spec.BackendPriority = ptr.To[int32](4)
	edited.Labels[backendPriorityHTTPFilterLabelKey] = "4"
	require.NoError(t, fakeClient.Create(t.Context(), edited))
	hr := &gwapiv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: "ns"},
		Spec: gwapiv1.HTTPRouteSpec{Rules: []gwapiv1.HTTPRouteRule{{BackendRefs: []gwapiv1.HTTPBackendRef{
			{Filters: []gwapiv1.HTTPRouteFilter{backendPriorityFilterRef(3)}},
		}}}},
	}
	require.NoError(t, s.ensureBackendPriorityHTTPRouteFilters(t.Context(), hr))

	var f egv1a1.HTTPRouteFilter
	require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKey{Name: getBackendPriorityFilterName(3), Namespace: "ns"}, &f))
	expected := generateBackendPriorityHTTPRouteFilter("ns", 3)
	require.Equal(t, expected.Spec, f.Spec)
	require.Equal(t, expected.Labels, f.Labels)
}

func TestAIGatewayRouteController_deleteUnusedBackendPriorityHTTPRouteFilters(t *testing.T) {
	const ns = "ns1"
	s, fakeClient := newBackendPriorityTestController(t)
	// 1 is still used, 2 is used only by a route being deleted, and 3 was left behind by an earlier run that
	// failed, e.g. after the HTTPRoute stopped referencing it.
	for _, p := range []int32{1, 2, 3} {
		require.NoError(t, fakeClient.Create(t.Context(), generateBackendPriorityHTTPRouteFilter(ns, p)))
	}
	// A user-provided filter with the same name but without the managed labels.
	userFilter := generateBackendPriorityHTTPRouteFilter(ns, 4)
	userFilter.Labels = nil
	require.NoError(t, fakeClient.Create(t.Context(), userFilter))
	// A managed filter in another namespace that no route there uses.
	require.NoError(t, fakeClient.Create(t.Context(), generateBackendPriorityHTTPRouteFilter("other", 1)))

	newRoute := func(name string, priorities ...uint32) *aigv1b1.AIGatewayRoute {
		r := &aigv1b1.AIGatewayRoute{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
		var refs []aigv1b1.AIGatewayRouteRuleBackendRef
		for _, p := range priorities {
			refs = append(refs, aigv1b1.AIGatewayRouteRuleBackendRef{Name: "b", Priority: ptr.To(p)})
		}
		r.Spec.Rules = []aigv1b1.AIGatewayRouteRule{{BackendRefs: refs}}
		require.NoError(t, fakeClient.Create(t.Context(), r))
		return r
	}
	newRoute("user-of-1", 0, 1)
	// A route being deleted does not keep a filter alive.
	deleting := newRoute("deleting", 2)
	deleting.Finalizers = []string{aiGatewayControllerFinalizer}
	require.NoError(t, fakeClient.Update(t.Context(), deleting))
	require.NoError(t, fakeClient.Delete(t.Context(), deleting))

	require.NoError(t, s.deleteUnusedBackendPriorityHTTPRouteFilters(t.Context(), ns))
	var f egv1a1.HTTPRouteFilter
	require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKey{Name: getBackendPriorityFilterName(1), Namespace: ns}, &f))
	requireFilterNotFound(t, fakeClient, ns, 2)
	requireFilterNotFound(t, fakeClient, ns, 3)
	require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKey{Name: getBackendPriorityFilterName(4), Namespace: ns}, &f))
	require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKey{Name: getBackendPriorityFilterName(1), Namespace: "other"}, &f))

	// Running it again is a no-op.
	require.NoError(t, s.deleteUnusedBackendPriorityHTTPRouteFilters(t.Context(), ns))
	require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKey{Name: getBackendPriorityFilterName(1), Namespace: ns}, &f))
}

func Test_backendPriorityFromFilterName(t *testing.T) {
	for _, tc := range []struct {
		name  string
		exp   int32
		expOK bool
	}{
		{name: getBackendPriorityFilterName(0), exp: 0, expOK: true},
		{name: getBackendPriorityFilterName(128), exp: 128, expOK: true},
		{name: backendPriorityHTTPFilterNamePrefix + "x"},
		{name: "ai-eg-host-rewrite-foo"},
	} {
		p, ok := backendPriorityFromFilterName(tc.name)
		require.Equal(t, tc.expOK, ok, tc.name)
		require.Equal(t, tc.exp, p, tc.name)
	}
}

func Test_referencedBackendPriorities(t *testing.T) {
	otherRef := gwapiv1.HTTPRouteFilter{
		Type: gwapiv1.HTTPRouteFilterExtensionRef,
		ExtensionRef: &gwapiv1.LocalObjectReference{
			Group: gwapiv1.Group(egv1a1.GroupVersion.Group), Kind: egv1a1.KindHTTPRouteFilter, Name: "other",
		},
	}
	malformed := backendPriorityFilterRef(0)
	malformed.ExtensionRef.Name = backendPriorityHTTPFilterNamePrefix + "x"
	hr := &gwapiv1.HTTPRoute{Spec: gwapiv1.HTTPRouteSpec{Rules: []gwapiv1.HTTPRouteRule{
		{BackendRefs: []gwapiv1.HTTPBackendRef{
			{Filters: []gwapiv1.HTTPRouteFilter{backendPriorityFilterRef(2)}},
			{Filters: []gwapiv1.HTTPRouteFilter{otherRef, malformed}},
		}},
		{BackendRefs: []gwapiv1.HTTPBackendRef{
			{Filters: []gwapiv1.HTTPRouteFilter{backendPriorityFilterRef(0)}},
			{Filters: []gwapiv1.HTTPRouteFilter{backendPriorityFilterRef(2)}},
			{Filters: []gwapiv1.HTTPRouteFilter{{Type: gwapiv1.HTTPRouteFilterRequestHeaderModifier}}},
		}},
	}}}
	require.Equal(t, []int32{0, 2}, referencedBackendPriorities(hr))
	require.Empty(t, referencedBackendPriorities(&gwapiv1.HTTPRoute{}))
}

func Test_aiGatewayRouteToBackendPriorityIndexFunc(t *testing.T) {
	pool := aigv1b1.AIGatewayRouteRuleBackendRef{
		Name:     "pool",
		Group:    ptr.To("inference.networking.k8s.io"),
		Kind:     ptr.To("InferencePool"),
		Priority: ptr.To[uint32](7), // Ignored for InferencePool.
	}
	for _, tc := range []struct {
		name  string
		rules []aigv1b1.AIGatewayRouteRule
		exp   []string
	}{
		{
			name: "non-zero priorities, deduplicated, and 0 for a rule with several backendRefs",
			rules: []aigv1b1.AIGatewayRouteRule{
				{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "a"}, {Name: "b", Priority: ptr.To[uint32](2)}}},
				{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "c", Priority: ptr.To[uint32](2)}, pool}},
			},
			exp: []string{"0", "2"},
		},
		{
			name: "a single backendRef per rule gets no 0",
			rules: []aigv1b1.AIGatewayRouteRule{
				{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "a"}}},
				{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "b", Priority: ptr.To[uint32](0)}, pool}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := &aigv1b1.AIGatewayRoute{Spec: aigv1b1.AIGatewayRouteSpec{Rules: tc.rules}}
			actual := aiGatewayRouteToBackendPriorityIndexFunc(route)
			if len(tc.exp) == 0 {
				require.Empty(t, actual)
				return
			}
			require.Equal(t, tc.exp, actual)
		})
	}
}

func TestAIGatewayRouteController_keepRuleOutOfMergeBackends(t *testing.T) {
	backendRef := func(name string, port int32, ns *string) gwapiv1.HTTPBackendRef {
		ref := gwapiv1.HTTPBackendRef{BackendRef: gwapiv1.BackendRef{BackendObjectReference: gwapiv1.BackendObjectReference{
			Group: ptr.To(gwapiv1.Group("gateway.envoyproxy.io")),
			Kind:  ptr.To(gwapiv1.Kind("Backend")),
			Name:  gwapiv1.ObjectName(name),
		}}}
		if port != 0 {
			ref.Port = ptr.To(port)
		}
		if ns != nil {
			ref.Namespace = ptr.To(gwapiv1.Namespace(*ns))
		}
		return ref
	}
	zero := []gwapiv1.HTTPRouteFilter{backendPriorityFilterRef(0)}
	s, fakeClient := newBackendPriorityTestController(t)
	require.NoError(t, fakeClient.Create(t.Context(), &egv1a1.Backend{
		ObjectMeta: metav1.ObjectMeta{Name: "openai", Namespace: "ns"},
	}))
	require.NoError(t, fakeClient.Create(t.Context(), &egv1a1.Backend{
		ObjectMeta: metav1.ObjectMeta{Name: "standby", Namespace: "ns"},
		Spec:       egv1a1.BackendSpec{Fallback: ptr.To(true)},
	}))

	t.Run("repeated backend gets the priority 0 filter on every backendRef", func(t *testing.T) {
		refs := []gwapiv1.HTTPBackendRef{backendRef("openai", 0, nil), backendRef("anthropic", 0, nil), backendRef("openai", 0, ptr.To("ns"))}
		refs[1].Filters = []gwapiv1.HTTPRouteFilter{backendPriorityFilterRef(3)}
		require.NoError(t, s.keepRuleOutOfMergeBackends(t.Context(), refs, "ns", false))
		require.Equal(t, zero, refs[0].Filters)
		require.Equal(t, []gwapiv1.HTTPRouteFilter{backendPriorityFilterRef(3)}, refs[1].Filters, "an existing priority filter is kept")
		require.Equal(t, zero, refs[2].Filters)
	})
	t.Run("distinct backends are left alone", func(t *testing.T) {
		refs := []gwapiv1.HTTPBackendRef{backendRef("openai", 0, nil), backendRef("anthropic", 0, nil)}
		require.NoError(t, s.keepRuleOutOfMergeBackends(t.Context(), refs, "ns", false))
		require.Empty(t, refs[0].Filters)
		require.Empty(t, refs[1].Filters)
	})
	t.Run("same backend on different ports or namespaces is not a repeat", func(t *testing.T) {
		refs := []gwapiv1.HTTPBackendRef{backendRef("openai", 443, nil), backendRef("openai", 8443, nil), backendRef("openai", 443, ptr.To("other"))}
		require.NoError(t, s.keepRuleOutOfMergeBackends(t.Context(), refs, "ns", false))
		for _, r := range refs {
			require.Empty(t, r.Filters)
		}
	})
	t.Run("only Envoy Gateway Backend refs are considered", func(t *testing.T) {
		pool := gwapiv1.HTTPBackendRef{BackendRef: gwapiv1.BackendRef{BackendObjectReference: gwapiv1.BackendObjectReference{
			Group: ptr.To(gwapiv1.Group("inference.networking.k8s.io")),
			Kind:  ptr.To(gwapiv1.Kind("InferencePool")),
			Name:  "pool",
		}}}
		service := gwapiv1.HTTPBackendRef{BackendRef: gwapiv1.BackendRef{BackendObjectReference: gwapiv1.BackendObjectReference{
			Name: "svc", Port: ptr.To(gwapiv1.PortNumber(80)),
		}}}

		// A repeated InferencePool or Service is not a repeated Backend, and gets no filter: the priority
		// index does not count it, so the filter would be garbage collected while in use.
		for name, refs := range map[string][]gwapiv1.HTTPBackendRef{
			"repeated InferencePool": {pool, pool, backendRef("openai", 0, nil)},
			"repeated Service":       {service, service},
		} {
			require.NoError(t, s.keepRuleOutOfMergeBackends(t.Context(), refs, "ns", false), name)
			for _, r := range refs {
				require.Empty(t, r.Filters, name)
			}
		}

		// A repeated Backend next to an InferencePool: only the Backend refs get the filter.
		refs := []gwapiv1.HTTPBackendRef{backendRef("openai", 0, nil), pool, backendRef("openai", 0, nil)}
		require.NoError(t, s.keepRuleOutOfMergeBackends(t.Context(), refs, "ns", false))
		require.Equal(t, zero, refs[0].Filters)
		require.Empty(t, refs[1].Filters)
		require.Equal(t, zero, refs[2].Filters)
	})
	t.Run("a rule with a fallback backend is left alone", func(t *testing.T) {
		for name, refs := range map[string][]gwapiv1.HTTPBackendRef{
			"the repeated backend is the fallback": {backendRef("standby", 0, nil), backendRef("standby", 0, nil), backendRef("openai", 0, nil)},
			"another backend is the fallback":      {backendRef("openai", 0, nil), backendRef("openai", 0, nil), backendRef("standby", 0, nil)},
		} {
			require.NoError(t, s.keepRuleOutOfMergeBackends(t.Context(), refs, "ns", false), name)
			for _, r := range refs {
				require.Empty(t, r.Filters, name)
			}
		}
	})
	t.Run("a rule with a quota backend and another backendRef gets the priority 0 filter", func(t *testing.T) {
		refs := []gwapiv1.HTTPBackendRef{backendRef("openai", 0, nil), backendRef("anthropic", 0, nil)}
		require.NoError(t, s.keepRuleOutOfMergeBackends(t.Context(), refs, "ns", true))
		require.Equal(t, zero, refs[0].Filters)
		require.Equal(t, zero, refs[1].Filters)
	})
	t.Run("a rule with a quota backend and nowhere to fail over to is left alone", func(t *testing.T) {
		refs := []gwapiv1.HTTPBackendRef{backendRef("openai", 0, nil)}
		require.NoError(t, s.keepRuleOutOfMergeBackends(t.Context(), refs, "ns", true))
		require.Empty(t, refs[0].Filters)
	})
	t.Run("a rule with a quota backend and a fallback backend is left alone", func(t *testing.T) {
		refs := []gwapiv1.HTTPBackendRef{backendRef("openai", 0, nil), backendRef("standby", 0, nil)}
		require.NoError(t, s.keepRuleOutOfMergeBackends(t.Context(), refs, "ns", true))
		for _, r := range refs {
			require.Empty(t, r.Filters)
		}
	})
}

// TestAIGatewayRouteController_syncAIGatewayRoute_quotaBackend covers rules that reference an
// AIServiceBackend targeted by a QuotaPolicy: one that can fail over to another backendRef is kept out of
// MergeBackends, and is let back in when the QuotaPolicy is deleted.
func TestAIGatewayRouteController_syncAIGatewayRoute_quotaBackend(t *testing.T) {
	const ns, backendNS = "ns1", "backend-ns"
	s, fakeClient := newBackendPriorityTestController(t)
	createAIServiceBackends(t, fakeClient, ns, "quota", "other", "third")
	createAIServiceBackends(t, fakeClient, backendNS, "other")
	require.NoError(t, fakeClient.Create(t.Context(), &gwapiv1b1.ReferenceGrant{
		ObjectMeta: metav1.ObjectMeta{Name: "allow-routes", Namespace: backendNS},
		Spec: gwapiv1b1.ReferenceGrantSpec{
			From: []gwapiv1b1.ReferenceGrantFrom{{Group: "aigateway.envoyproxy.io", Kind: "AIGatewayRoute", Namespace: ns}},
			To:   []gwapiv1b1.ReferenceGrantTo{{Group: "aigateway.envoyproxy.io", Kind: "AIServiceBackend"}},
		},
	}))
	route := &aigv1b1.AIGatewayRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "route", Namespace: ns},
		Spec: aigv1b1.AIGatewayRouteSpec{Rules: []aigv1b1.AIGatewayRouteRule{
			{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "quota"}, {Name: "other"}}},
			// Neither backend is targeted: the targeted "other" is in another namespace.
			{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "other"}, {Name: "third"}}},
			{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{
				{Name: "other", Namespace: ptr.To(gwapiv1.Namespace(backendNS))}, {Name: "third"},
			}},
		}},
	}
	require.NoError(t, fakeClient.Create(t.Context(), route))
	qp := newQuotaPolicy("qp", ns, 100, "quota")
	require.NoError(t, fakeClient.Create(t.Context(), qp))
	remoteQP := newQuotaPolicy("qp", backendNS, 100, "other")
	require.NoError(t, fakeClient.Create(t.Context(), remoteQP))

	requireFilters := func(t *testing.T, want ...[]gwapiv1.HTTPRouteFilter) {
		t.Helper()
		require.NoError(t, s.syncAIGatewayRoute(t.Context(), route))
		var hr gwapiv1.HTTPRoute
		require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKey{Name: "route", Namespace: ns}, &hr))
		for i, w := range want {
			for _, br := range hr.Spec.Rules[i].BackendRefs {
				require.Equal(t, w, br.Filters, "rule %d backendRef %s", i, br.Name)
			}
		}
	}
	zero := []gwapiv1.HTTPRouteFilter{backendPriorityFilterRef(0)}
	requireFilters(t, zero, nil, zero)
	var f egv1a1.HTTPRouteFilter
	require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKey{Name: getBackendPriorityFilterName(0), Namespace: ns}, &f))

	// Without the QuotaPolicies, the rules can be merged again.
	require.NoError(t, fakeClient.Delete(t.Context(), qp))
	require.NoError(t, fakeClient.Delete(t.Context(), remoteQP))
	requireFilters(t, nil, nil, nil)
}

// TestAIGatewayRouteController_syncAIGatewayRoute_quotaBackendFallbackChange covers a Backend that becomes a
// fallback after a rule with a quota backend got the priority 0 filter: the reconcile the Backend watch
// triggers takes the filter off, and puts it back when the Backend stops being a fallback.
func TestAIGatewayRouteController_syncAIGatewayRoute_quotaBackendFallbackChange(t *testing.T) {
	const ns = "ns1"
	s, fakeClient := newBackendPriorityTestController(t)
	createAIServiceBackends(t, fakeClient, ns, "quota", "standby")
	require.NoError(t, fakeClient.Create(t.Context(), newQuotaPolicy("qp", ns, 100, "quota")))
	// The standby Backend does not exist yet when the route is first reconciled.
	route := &aigv1b1.AIGatewayRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "route", Namespace: ns},
		Spec: aigv1b1.AIGatewayRouteSpec{Rules: []aigv1b1.AIGatewayRouteRule{{
			BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "quota"}, {Name: "standby"}},
		}}},
	}
	require.NoError(t, fakeClient.Create(t.Context(), route))

	requireFilters := func(t *testing.T, want []gwapiv1.HTTPRouteFilter) {
		t.Helper()
		var hr gwapiv1.HTTPRoute
		require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKey{Name: "route", Namespace: ns}, &hr))
		for _, br := range hr.Spec.Rules[0].BackendRefs {
			require.Equal(t, want, br.Filters, br.Name)
		}
	}
	reconcileOnBackendEvent := func(t *testing.T, backend *egv1a1.Backend) {
		t.Helper()
		reqs := s.backendToAIGatewayRoutes(t.Context(), backend)
		require.Equal(t, []reconcile.Request{{NamespacedName: client.ObjectKey{Namespace: ns, Name: "route"}}}, reqs)
		require.NoError(t, fakeClient.Get(t.Context(), reqs[0].NamespacedName, route))
		require.NoError(t, s.syncAIGatewayRoute(t.Context(), route))
	}

	require.NoError(t, s.syncAIGatewayRoute(t.Context(), route))
	requireFilters(t, []gwapiv1.HTTPRouteFilter{backendPriorityFilterRef(0)})

	standby := &egv1a1.Backend{
		ObjectMeta: metav1.ObjectMeta{Name: "standby-backend", Namespace: ns},
		Spec:       egv1a1.BackendSpec{Fallback: ptr.To(true)},
	}
	require.NoError(t, fakeClient.Create(t.Context(), standby))
	reconcileOnBackendEvent(t, standby)
	requireFilters(t, nil)

	standby.Spec.Fallback = nil
	require.NoError(t, fakeClient.Update(t.Context(), standby))
	reconcileOnBackendEvent(t, standby)
	requireFilters(t, []gwapiv1.HTTPRouteFilter{backendPriorityFilterRef(0)})
}

func TestAIGatewayRouteController_syncAIGatewayRoute_repeatedBackend(t *testing.T) {
	const ns = "ns1"
	s, fakeClient := newBackendPriorityTestController(t)
	// Two AIServiceBackends with, say, different credentials, pointing at the same Backend.
	for _, name := range []string{"key-a", "key-b"} {
		require.NoError(t, fakeClient.Create(t.Context(), &aigv1b1.AIServiceBackend{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: aigv1b1.AIServiceBackendSpec{BackendRef: gwapiv1.BackendObjectReference{
				Name:  "openai",
				Group: ptr.To(gwapiv1.Group(egv1a1.GroupVersion.Group)),
				Kind:  ptr.To(gwapiv1.Kind(egv1a1.KindBackend)),
			}},
		}))
	}
	route := &aigv1b1.AIGatewayRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "route", Namespace: ns},
		Spec: aigv1b1.AIGatewayRouteSpec{Rules: []aigv1b1.AIGatewayRouteRule{{
			BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "key-a"}, {Name: "key-b"}},
		}}},
	}
	require.NoError(t, fakeClient.Create(t.Context(), route))
	require.NoError(t, s.syncAIGatewayRoute(t.Context(), route))

	var hr gwapiv1.HTTPRoute
	require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKey{Name: "route", Namespace: ns}, &hr))
	for _, br := range hr.Spec.Rules[0].BackendRefs {
		require.Equal(t, []gwapiv1.HTTPRouteFilter{backendPriorityFilterRef(0)}, br.Filters)
	}
	// The shared priority 0 filter is created and survives the garbage collection that runs in the
	// same reconcile.
	var f egv1a1.HTTPRouteFilter
	require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKey{Name: getBackendPriorityFilterName(0), Namespace: ns}, &f))
	require.Equal(t, ptr.To[int32](0), f.Spec.BackendPriority)
}

// TestAIGatewayRouteController_syncAIGatewayRoute_repeatedBackendFallbackChange covers a Backend that
// becomes a fallback after a rule repeating a Backend got the priority 0 filter: the filter would override
// the fallback's lower priority, so the reconcile the Backend watch triggers takes it off, and puts it back
// when the Backend stops being a fallback.
func TestAIGatewayRouteController_syncAIGatewayRoute_repeatedBackendFallbackChange(t *testing.T) {
	const ns = "ns1"
	s, fakeClient := newBackendPriorityTestController(t)
	egBackendRef := func(name string) gwapiv1.BackendObjectReference {
		return gwapiv1.BackendObjectReference{
			Name:  gwapiv1.ObjectName(name),
			Group: ptr.To(gwapiv1.Group(egv1a1.GroupVersion.Group)),
			Kind:  ptr.To(gwapiv1.Kind(egv1a1.KindBackend)),
		}
	}
	for name, backend := range map[string]string{"key-a": "openai", "key-b": "openai", "standby": "standby"} {
		require.NoError(t, fakeClient.Create(t.Context(), &aigv1b1.AIServiceBackend{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       aigv1b1.AIServiceBackendSpec{BackendRef: egBackendRef(backend)},
		}))
	}
	// The standby Backend does not exist yet when the route is first reconciled.
	route := &aigv1b1.AIGatewayRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "route", Namespace: ns},
		Spec: aigv1b1.AIGatewayRouteSpec{Rules: []aigv1b1.AIGatewayRouteRule{{
			BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "key-a"}, {Name: "key-b"}, {Name: "standby"}},
		}}},
	}
	require.NoError(t, fakeClient.Create(t.Context(), route))

	requireFilters := func(t *testing.T, want []gwapiv1.HTTPRouteFilter) {
		t.Helper()
		var hr gwapiv1.HTTPRoute
		require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKey{Name: "route", Namespace: ns}, &hr))
		for _, br := range hr.Spec.Rules[0].BackendRefs {
			require.Equal(t, want, br.Filters, br.Name)
		}
	}
	reconcileOnBackendEvent := func(t *testing.T, backend *egv1a1.Backend) {
		t.Helper()
		reqs := s.backendToAIGatewayRoutes(t.Context(), backend)
		require.Equal(t, []reconcile.Request{{NamespacedName: client.ObjectKey{Namespace: ns, Name: "route"}}}, reqs)
		require.NoError(t, fakeClient.Get(t.Context(), reqs[0].NamespacedName, route))
		require.NoError(t, s.syncAIGatewayRoute(t.Context(), route))
	}

	require.NoError(t, s.syncAIGatewayRoute(t.Context(), route))
	requireFilters(t, []gwapiv1.HTTPRouteFilter{backendPriorityFilterRef(0)})

	standby := &egv1a1.Backend{
		ObjectMeta: metav1.ObjectMeta{Name: "standby", Namespace: ns},
		Spec:       egv1a1.BackendSpec{Fallback: ptr.To(true)},
	}
	require.NoError(t, fakeClient.Create(t.Context(), standby))
	reconcileOnBackendEvent(t, standby)
	requireFilters(t, nil)

	standby.Spec.Fallback = nil
	require.NoError(t, fakeClient.Update(t.Context(), standby))
	reconcileOnBackendEvent(t, standby)
	requireFilters(t, []gwapiv1.HTTPRouteFilter{backendPriorityFilterRef(0)})
}

func TestAIGatewayRouteController_backendToAIGatewayRoutes(t *testing.T) {
	s, fakeClient := newBackendPriorityTestController(t)
	egBackendRef := func(name string, ns *string) gwapiv1.BackendObjectReference {
		ref := gwapiv1.BackendObjectReference{
			Name:  gwapiv1.ObjectName(name),
			Group: ptr.To(gwapiv1.Group(egv1a1.GroupVersion.Group)),
			Kind:  ptr.To(gwapiv1.Kind(egv1a1.KindBackend)),
		}
		if ns != nil {
			ref.Namespace = ptr.To(gwapiv1.Namespace(*ns))
		}
		return ref
	}
	for _, asb := range []*aigv1b1.AIServiceBackend{
		{ObjectMeta: metav1.ObjectMeta{Name: "openai", Namespace: "ns1"}, Spec: aigv1b1.AIServiceBackendSpec{BackendRef: egBackendRef("openai", nil)}},
		{ObjectMeta: metav1.ObjectMeta{Name: "openai-other-key", Namespace: "ns2"}, Spec: aigv1b1.AIServiceBackendSpec{BackendRef: egBackendRef("openai", ptr.To("ns1"))}},
		{ObjectMeta: metav1.ObjectMeta{Name: "anthropic", Namespace: "ns1"}, Spec: aigv1b1.AIServiceBackendSpec{BackendRef: egBackendRef("anthropic", nil)}},
	} {
		require.NoError(t, fakeClient.Create(t.Context(), asb))
	}
	for _, r := range []*aigv1b1.AIGatewayRoute{
		// References the Backend twice in one rule.
		{ObjectMeta: metav1.ObjectMeta{Name: "several", Namespace: "ns1"}, Spec: aigv1b1.AIGatewayRouteSpec{Rules: []aigv1b1.AIGatewayRouteRule{{
			BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "openai"}, {Name: "openai-other-key", Namespace: ptr.To(gwapiv1.Namespace("ns2"))}},
		}}}},
		// References the Backend through two AIServiceBackends, listed once.
		{ObjectMeta: metav1.ObjectMeta{Name: "several-in-ns2", Namespace: "ns2"}, Spec: aigv1b1.AIGatewayRouteSpec{Rules: []aigv1b1.AIGatewayRouteRule{{
			BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "openai-other-key"}, {Name: "anthropic", Namespace: ptr.To(gwapiv1.Namespace("ns1"))}},
		}}}},
		// One backendRef per rule: the Backend cannot repeat, so it is not reconciled.
		{ObjectMeta: metav1.ObjectMeta{Name: "single", Namespace: "ns1"}, Spec: aigv1b1.AIGatewayRouteSpec{Rules: []aigv1b1.AIGatewayRouteRule{
			{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "openai"}}},
			{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "anthropic"}}},
		}}},
		// Does not reference the Backend.
		{ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: "ns1"}, Spec: aigv1b1.AIGatewayRouteSpec{Rules: []aigv1b1.AIGatewayRouteRule{{
			BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "anthropic"}, {Name: "anthropic"}},
		}}}},
	} {
		require.NoError(t, fakeClient.Create(t.Context(), r))
	}

	reqs := s.backendToAIGatewayRoutes(t.Context(), &egv1a1.Backend{ObjectMeta: metav1.ObjectMeta{Name: "openai", Namespace: "ns1"}})
	require.ElementsMatch(t, []reconcile.Request{
		{NamespacedName: client.ObjectKey{Namespace: "ns1", Name: "several"}},
		{NamespacedName: client.ObjectKey{Namespace: "ns2", Name: "several-in-ns2"}},
	}, reqs)
	require.Empty(t, s.backendToAIGatewayRoutes(t.Context(), &egv1a1.Backend{ObjectMeta: metav1.ObjectMeta{Name: "openai", Namespace: "ns2"}}))
}

func Test_backendFallbackChangedPredicate(t *testing.T) {
	p := backendFallbackChangedPredicate()
	primary := &egv1a1.Backend{ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: "ns"}}
	fallback := primary.DeepCopy()
	fallback.Spec.Fallback = ptr.To(true)
	notFallback := primary.DeepCopy()
	notFallback.Spec.Fallback = ptr.To(false)
	otherChange := primary.DeepCopy()
	otherChange.Spec.Endpoints = []egv1a1.BackendEndpoint{{FQDN: &egv1a1.FQDNEndpoint{Hostname: "example.com", Port: 443}}}

	require.True(t, p.Create(event.CreateEvent{Object: primary}))
	require.True(t, p.Delete(event.DeleteEvent{Object: primary}))
	require.True(t, p.Update(event.UpdateEvent{ObjectOld: primary, ObjectNew: fallback}))
	require.True(t, p.Update(event.UpdateEvent{ObjectOld: fallback, ObjectNew: notFallback}))
	require.False(t, p.Update(event.UpdateEvent{ObjectOld: primary, ObjectNew: notFallback}), "unset and false are the same")
	require.False(t, p.Update(event.UpdateEvent{ObjectOld: primary, ObjectNew: otherChange}))
	require.False(t, p.Generic(event.GenericEvent{Object: primary}))
}

func TestAIGatewayRouteController_backendPriorityFilterToAIGatewayRoutes(t *testing.T) {
	const ns = "ns1"
	s, fakeClient := newBackendPriorityTestController(t)
	for _, r := range []struct {
		name, ns string
		priority uint32
	}{
		{name: "uses-1", ns: ns, priority: 1},
		{name: "uses-2", ns: ns, priority: 2},
		{name: "other-ns-uses-1", ns: "other", priority: 1},
	} {
		require.NoError(t, fakeClient.Create(t.Context(), &aigv1b1.AIGatewayRoute{
			ObjectMeta: metav1.ObjectMeta{Name: r.name, Namespace: r.ns},
			Spec: aigv1b1.AIGatewayRouteSpec{Rules: []aigv1b1.AIGatewayRouteRule{{
				BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "b", Priority: ptr.To(r.priority)}},
			}}},
		}))
	}

	reqs := s.backendPriorityFilterToAIGatewayRoutes(t.Context(), generateBackendPriorityHTTPRouteFilter(ns, 1))
	require.Equal(t, []reconcile.Request{{NamespacedName: client.ObjectKey{Namespace: ns, Name: "uses-1"}}}, reqs)
	require.Empty(t, s.backendPriorityFilterToAIGatewayRoutes(t.Context(), generateBackendPriorityHTTPRouteFilter(ns, 3)))

	// The priority comes from the name, so an edited label does not redirect the reconcile.
	edited := generateBackendPriorityHTTPRouteFilter(ns, 1)
	edited.Labels[backendPriorityHTTPFilterLabelKey] = "2"
	require.Equal(t, reqs, s.backendPriorityFilterToAIGatewayRoutes(t.Context(), edited))
	require.Empty(t, s.backendPriorityFilterToAIGatewayRoutes(t.Context(),
		&egv1a1.HTTPRouteFilter{ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: ns}}))
}

func Test_backendPriorityFilterChangedPredicate(t *testing.T) {
	p := backendPriorityFilterChangedPredicate()
	shared := generateBackendPriorityHTTPRouteFilter("ns", 1)
	edited := generateBackendPriorityHTTPRouteFilter("ns", 1)
	edited.Spec.BackendPriority = ptr.To[int32](5)
	unlabeled := generateBackendPriorityHTTPRouteFilter("ns", 1)
	unlabeled.Labels = nil
	userFilter := generateBackendPriorityHTTPRouteFilter("ns", 1)
	userFilter.Labels = map[string]string{backendPriorityHTTPFilterLabelKey: "1"} // No managed-by label.
	other := &egv1a1.HTTPRouteFilter{ObjectMeta: metav1.ObjectMeta{Name: "x", Namespace: "ns"}}

	require.True(t, p.Delete(event.DeleteEvent{Object: shared}))
	require.False(t, p.Delete(event.DeleteEvent{Object: userFilter}))
	require.False(t, p.Delete(event.DeleteEvent{Object: other}))

	require.True(t, p.Update(event.UpdateEvent{ObjectOld: shared, ObjectNew: edited}))
	// An update that dropped the managed labels passes, so that the reconcile reports the filter.
	require.True(t, p.Update(event.UpdateEvent{ObjectOld: shared, ObjectNew: unlabeled}))
	require.False(t, p.Update(event.UpdateEvent{ObjectOld: other, ObjectNew: other}))

	require.False(t, p.Create(event.CreateEvent{Object: shared}))
	require.False(t, p.Generic(event.GenericEvent{Object: shared}))
}

func TestAIGatewayRouteController_syncAIGatewayRoute_deletionKeepsFinalizerOnFilterGCError(t *testing.T) {
	const ns = "ns1"
	var failDelete bool
	base := requireNewFakeClientWithIndexes(t)
	fakeClient := interceptor.NewClient(base.(client.WithWatch), interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if _, ok := obj.(*egv1a1.HTTPRouteFilter); ok && failDelete {
				return fmt.Errorf("delete failed")
			}
			return c.Delete(ctx, obj, opts...)
		},
	})
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	s := NewAIGatewayRouteController(fakeClient, fake2.NewClientset(), logr.Discard(), eventCh.Ch, "/")

	route := &aigv1b1.AIGatewayRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "route", Namespace: ns, Finalizers: []string{aiGatewayControllerFinalizer}},
		Spec: aigv1b1.AIGatewayRouteSpec{Rules: []aigv1b1.AIGatewayRouteRule{{
			BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "b", Priority: ptr.To[uint32](1)}},
		}}},
	}
	require.NoError(t, fakeClient.Create(t.Context(), route))
	require.NoError(t, fakeClient.Create(t.Context(), generateBackendPriorityHTTPRouteFilter(ns, 1)))
	require.NoError(t, fakeClient.Delete(t.Context(), route))
	getDeleting := func() *aigv1b1.AIGatewayRoute {
		var r aigv1b1.AIGatewayRoute
		require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(route), &r))
		return &r
	}

	// The filter deletion fails, so the error is returned and the finalizer is kept for a retry.
	failDelete = true
	require.ErrorContains(t, s.syncAIGatewayRoute(t.Context(), getDeleting()), "delete failed")
	require.Contains(t, getDeleting().Finalizers, aiGatewayControllerFinalizer)

	// The retry deletes the filter and removes the finalizer.
	failDelete = false
	require.NoError(t, s.syncAIGatewayRoute(t.Context(), getDeleting()))
	requireFilterNotFound(t, fakeClient, ns, 1)
	var r aigv1b1.AIGatewayRoute
	require.True(t, apierrors.IsNotFound(fakeClient.Get(t.Context(), client.ObjectKeyFromObject(route), &r)))
}

func TestAIGatewayRouteController_Reconcile_InvalidCostCEL(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexes(t)
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	c := NewAIGatewayRouteController(fakeClient, fake2.NewClientset(), ctrl.Log, eventCh.Ch, "/v1")
	require.NoError(t, fakeClient.Create(t.Context(), &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "default"}}))
	expr := "input_tokens +"
	require.NoError(t, fakeClient.Create(t.Context(), &aigv1b1.AIGatewayRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "badcost", Namespace: "default"},
		Spec: aigv1b1.AIGatewayRouteSpec{
			ParentRefs:      []gwapiv1a2.ParentReference{{Name: "gw"}},
			LLMRequestCosts: []aigv1b1.LLMRequestCost{{MetadataKey: "cost", Type: aigv1b1.LLMRequestCostTypeCEL, CEL: &expr}},
		},
	}))
	_, err := c.Reconcile(t.Context(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "badcost"}})
	require.ErrorContains(t, err, "invalid CEL expression")

	var updated aigv1b1.AIGatewayRoute
	require.NoError(t, fakeClient.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "badcost"}, &updated))
	require.Len(t, updated.Status.Conditions, 1)
	require.Equal(t, aigv1b1.ConditionTypeNotAccepted, updated.Status.Conditions[0].Type)
}

func TestAIGatewayRouteController_Reconcile_InvalidCostCEL_DeleteAndRecover(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexes(t)
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	c := NewAIGatewayRouteController(fakeClient, fake2.NewClientset(), ctrl.Log, eventCh.Ch, "/v1")
	require.NoError(t, fakeClient.Create(t.Context(), &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "default"}}))
	key := types.NamespacedName{Namespace: "default", Name: "cost"}
	valid, invalid := "input_tokens + output_tokens", "input_tokens +"
	route := &aigv1b1.AIGatewayRoute{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
		Spec: aigv1b1.AIGatewayRouteSpec{
			ParentRefs:      []gwapiv1a2.ParentReference{{Name: "gw"}},
			LLMRequestCosts: []aigv1b1.LLMRequestCost{{MetadataKey: "cost", Type: aigv1b1.LLMRequestCostTypeCEL, CEL: &valid}},
		},
	}
	require.NoError(t, fakeClient.Create(t.Context(), route))
	setCEL := func(expr *string) {
		var cur aigv1b1.AIGatewayRoute
		require.NoError(t, fakeClient.Get(t.Context(), key, &cur))
		cur.Spec.LLMRequestCosts[0].CEL = expr
		require.NoError(t, fakeClient.Update(t.Context(), &cur))
	}
	condition := func() aigv1b1.AIGatewayRouteStatus {
		var cur aigv1b1.AIGatewayRoute
		require.NoError(t, fakeClient.Get(t.Context(), key, &cur))
		return cur.Status
	}

	// Valid: Accepted, finalizer added.
	_, err := c.Reconcile(t.Context(), reconcile.Request{NamespacedName: key})
	require.NoError(t, err)
	require.Equal(t, aigv1b1.ConditionTypeAccepted, condition().Conditions[0].Type)

	// Invalid: NotAccepted.
	setCEL(&invalid)
	_, err = c.Reconcile(t.Context(), reconcile.Request{NamespacedName: key})
	require.ErrorContains(t, err, "invalid CEL expression")
	require.Equal(t, aigv1b1.ConditionTypeNotAccepted, condition().Conditions[0].Type)

	// Corrected: Accepted again.
	setCEL(&valid)
	_, err = c.Reconcile(t.Context(), reconcile.Request{NamespacedName: key})
	require.NoError(t, err)
	require.Equal(t, aigv1b1.ConditionTypeAccepted, condition().Conditions[0].Type)

	// Invalid, then deleted: finalization must not be blocked by the invalid expression.
	setCEL(&invalid)
	_, err = c.Reconcile(t.Context(), reconcile.Request{NamespacedName: key})
	require.Error(t, err)
	var cur aigv1b1.AIGatewayRoute
	require.NoError(t, fakeClient.Get(t.Context(), key, &cur))
	require.NoError(t, fakeClient.Delete(t.Context(), &cur))
	_, err = c.Reconcile(t.Context(), reconcile.Request{NamespacedName: key})
	require.NoError(t, err)
	err = fakeClient.Get(t.Context(), key, &cur)
	require.True(t, apierrors.IsNotFound(err), "route should be gone after finalization, got %v", err)
}
