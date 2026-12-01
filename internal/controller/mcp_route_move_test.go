// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package controller

import (
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	fakekube "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
)

func TestEnqueueRemovedMCPRouteParents_QueuesOnlyRemovedGateway(t *testing.T) {
	west := gwapiv1.Namespace("west")
	localShared := gwapiv1.ParentReference{Name: "shared"}
	westShared := gwapiv1.ParentReference{Name: "shared", Namespace: &west}
	sameNameParents := []gwapiv1.ParentReference{localShared, westShared}

	for _, tc := range []struct {
		name           string
		routeNamespace string
		oldParents     []gwapiv1.ParentReference
		retainedParent gwapiv1.ParentReference
		wantQueued     client.ObjectKey
	}{
		{
			name:           "remove a and retain b",
			routeNamespace: "routes",
			oldParents:     []gwapiv1.ParentReference{{Name: "a"}, {Name: "b"}},
			retainedParent: gwapiv1.ParentReference{Name: "b"},
			wantQueued:     client.ObjectKey{Namespace: "routes", Name: "a"},
		},
		{
			name:           "remove east/shared and retain west/shared",
			routeNamespace: "east",
			oldParents:     sameNameParents,
			retainedParent: westShared,
			wantQueued:     client.ObjectKey{Namespace: "east", Name: "shared"},
		},
		{
			name:           "remove west/shared and retain east/shared",
			routeNamespace: "east",
			oldParents:     sameNameParents,
			retainedParent: localShared,
			wantQueued:     client.ObjectKey{Namespace: "west", Name: "shared"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldRoute := &aigv1b1.MCPRoute{
				ObjectMeta: metav1.ObjectMeta{Namespace: tc.routeNamespace, Name: "tools"},
				Spec:       aigv1b1.MCPRouteSpec{ParentRefs: tc.oldParents},
			}
			newRoute := oldRoute.DeepCopy()
			newRoute.Spec.ParentRefs = []gwapiv1.ParentReference{tc.retainedParent}
			queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[ctrl.Request]())
			t.Cleanup(queue.ShutDown)

			enqueueRemovedMCPRouteParents(t.Context(), event.UpdateEvent{ObjectOld: oldRoute, ObjectNew: newRoute}, queue)

			require.Equal(t, 1, queue.Len())
			req, shuttingDown := queue.Get()
			require.False(t, shuttingDown)
			defer queue.Done(req)
			require.Equal(t, tc.wantQueued, req.NamespacedName)
		})
	}
}

func TestMCPRouteController_MoveBetweenGateways(t *testing.T) {
	t.Run("generated HTTPRoute present", func(t *testing.T) { testMCPRouteMove(t, false) })
	t.Run("generated HTTPRoute deleted", func(t *testing.T) { testMCPRouteMove(t, true) })
}

func testMCPRouteMove(t *testing.T, deleteHTTPRoute bool) {
	const ns = "default"
	ctx := t.Context()
	c := requireNewFakeClientWithIndexesForMCP(t)
	kube := fakekube.NewClientset()
	events := make(chan event.GenericEvent, 10)
	gatewayQueue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[ctrl.Request]())
	t.Cleanup(gatewayQueue.ShutDown)
	routes := NewMCPRouteController(c, kube, ctrl.Log, events)
	gateways := newTestGatewayController(c, kube, ctrl.Log, ns, "extproc:test", "info", false, uuid.NewString, true)
	mutator := newGatewayMutator(c, c, kube, ctrl.Log, gateways.extProcBuilder)
	parents := []gwapiv1.ParentReference{{Name: "a"}, {Name: "b"}}
	// Both gateways keep an AI route and its extproc when the MCPRoute moves.
	require.NoError(t, c.Create(ctx, &aigv1b1.AIGatewayRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "chat"},
		Spec:       aigv1b1.AIGatewayRouteSpec{ParentRefs: parents},
	}))
	deployments := kube.AppsV1().Deployments(ns)
	pods := kube.CoreV1().Pods(ns)
	for _, parent := range parents {
		name := string(parent.Name)
		require.NoError(t, c.Create(ctx, &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}))
		labels := map[string]string{egOwningGatewayNameLabel: name, egOwningGatewayNamespaceLabel: ns}
		_, err := deployments.Create(ctx, &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
			Spec: appsv1.DeploymentSpec{
				Selector: &metav1.LabelSelector{MatchLabels: labels},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: labels},
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "envoy", Image: "envoy:test"}}},
				},
			},
		}, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	route := &aigv1b1.MCPRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "tools"},
		Spec: aigv1b1.MCPRouteSpec{
			ParentRefs: parents[:1],
			BackendRefs: []aigv1b1.MCPRouteBackendRef{{
				BackendObjectReference: gwapiv1.BackendObjectReference{Name: "weather"},
			}},
		},
	}
	require.NoError(t, c.Create(ctx, route))
	routeRequest := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(route)}

	// Reproduce Deployment replacement in the fake API only for templates the
	// gateway reconciler actually patches. Admit each new pod with the real mutator.
	reconcileGateway := func(name string) int {
		t.Helper()
		kube.ClearActions()
		_, err := gateways.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Namespace: ns, Name: name}})
		require.NoError(t, err)
		patches := 0
		for _, action := range kube.Actions() {
			if action.Matches("patch", "deployments") {
				require.Equal(t, name, action.(k8stesting.PatchAction).GetName())
				patches++
			}
		}
		if patches > 0 {
			dep, err := deployments.Get(ctx, name, metav1.GetOptions{})
			require.NoError(t, err)
			pod := &corev1.Pod{ObjectMeta: *dep.Spec.Template.ObjectMeta.DeepCopy(), Spec: *dep.Spec.Template.Spec.DeepCopy()}
			pod.Name, pod.Namespace = name, ns
			require.NoError(t, mutator.Default(ctx, pod))
			require.NoError(t, client.IgnoreNotFound(pods.Delete(ctx, name, metav1.DeleteOptions{})))
			_, err = pods.Create(ctx, pod, metav1.CreateOptions{})
			require.NoError(t, err)
		}
		return patches
	}
	reconcileRoute := func() map[string]int {
		t.Helper()
		_, err := routes.Reconcile(ctx, routeRequest)
		require.NoError(t, err)
		for len(events) != 0 {
			gatewayQueue.Add(ctrl.Request{NamespacedName: client.ObjectKeyFromObject((<-events).Object)})
		}
		patches := map[string]int{}
		for gatewayQueue.Len() > 0 {
			req, _ := gatewayQueue.Get()
			patches[req.Name] += reconcileGateway(req.Name)
			gatewayQueue.Done(req)
		}
		return patches
	}
	checkGateway := func(name string, wantMCP bool) {
		t.Helper()
		pod, err := pods.Get(ctx, name, metav1.GetOptions{})
		require.NoError(t, err)
		require.Len(t, pod.Spec.InitContainers, 1)
		args := pod.Spec.InitContainers[0].Args
		index := slices.Index(args, "-mcpAddr")
		assert.Equal(t, wantMCP, index >= 0, "gateway %s listener", name)
		if index >= 0 {
			require.Less(t, index+1, len(args))
			assert.Equal(t, internalapi.MCPProxyAddr, args[index+1])
		}
		config := requireFilterConfigFromBundle(t, kube, ns, name, ns)
		var published []string
		if config.MCPConfig != nil {
			for _, r := range config.MCPConfig.Routes {
				published = append(published, r.Name)
			}
		}
		if wantMCP {
			assert.Equal(t, []string{ns + "/tools"}, published, "gateway %s published routes", name)
		} else {
			assert.Empty(t, published, "gateway %s published routes", name)
		}
	}
	reconcileGateway("b")
	reconcileRoute()
	checkGateway("a", true)
	checkGateway("b", false)

	child := &gwapiv1.HTTPRoute{}
	childKey := client.ObjectKey{Namespace: ns, Name: internalapi.MCPMainHTTPRoutePrefix + route.Name}
	require.NoError(t, c.Get(ctx, childKey, child))
	if deleteHTTPRoute {
		require.NoError(t, c.Delete(ctx, child))
		require.True(t, apierrors.IsNotFound(c.Get(ctx, childKey, child)))
	}
	require.NoError(t, c.Get(ctx, routeRequest.NamespacedName, route))
	oldRoute := route.DeepCopy()
	route.Spec.ParentRefs = parents[1:]
	require.NoError(t, c.Update(ctx, route))
	enqueueRemovedMCPRouteParents(ctx, event.UpdateEvent{ObjectOld: oldRoute, ObjectNew: route}, gatewayQueue)
	// Only the gateway notifications from the move can roll either Deployment.
	patches := reconcileRoute()
	require.NoError(t, c.Get(ctx, childKey, child))
	require.Equal(t, parents[1:], child.Spec.ParentRefs)
	checkGateway("a", false)
	checkGateway("b", true)
	assert.Equal(t, map[string]int{"a": 1, "b": 1}, patches)
}
