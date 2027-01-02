// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package controller

import (
	"bytes"
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	egv1a1 "github.com/envoyproxy/gateway/api/v1alpha1"
	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	fake2 "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"
	gwapiv1a2 "sigs.k8s.io/gateway-api/apis/v1alpha2"
	gwapiv1b1 "sigs.k8s.io/gateway-api/apis/v1beta1"

	aigv1a1 "github.com/envoyproxy/ai-gateway/api/v1alpha1"
	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
	"github.com/envoyproxy/ai-gateway/internal/controller/rotators"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/llmcostcel"
)

// requireLLMRequestCostsEqual asserts two LLMRequestCost slices are equal, printing a go-cmp diff on failure.
func requireLLMRequestCostsEqual(t *testing.T, want, got []filterapi.LLMRequestCost) {
	t.Helper()
	// Compare as sets (order-agnostic) since map iteration order is non-deterministic.
	less := func(a, b filterapi.LLMRequestCost) bool {
		if a.RouteName != b.RouteName {
			return a.RouteName < b.RouteName
		}
		return a.MetadataKey < b.MetadataKey
	}
	if diff := cmp.Diff(want, got, cmpopts.SortSlices(less)); diff != "" {
		t.Fatalf("LLMRequestCosts not equal (-want +got):\n%s", diff)
	}
}

func TestInjectQuotaPolicyCostExpressions(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexesForQuotaPolicy(t)
	controller := &GatewayController{
		client:                  fakeClient,
		logger:                  ctrl.Log,
		referenceGrantValidator: newReferenceGrantValidator(fakeClient),
	}
	model := "model-a"
	expression := "input_tokens + output_tokens"
	policy := &aigv1a1.QuotaPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "policy", Namespace: "route-ns"},
		Spec: aigv1a1.QuotaPolicySpec{
			TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{{
				Group: aiServiceBackendGroup, Kind: aiServiceBackendKind, Name: "backend",
			}},
			PerModelQuotas: []aigv1a1.PerModelQuota{{
				ModelName: &model,
				Quota:     aigv1a1.QuotaDefinition{CostExpression: &expression},
			}},
		},
	}
	require.NoError(t, fakeClient.Create(t.Context(), policy))
	unrelatedModel := "unrelated-model"
	unrelatedPolicy := &aigv1a1.QuotaPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "unrelated-policy", Namespace: "other-ns"},
		Spec: aigv1a1.QuotaPolicySpec{
			TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{{
				Group: aiServiceBackendGroup, Kind: aiServiceBackendKind, Name: "other-backend",
			}},
			PerModelQuotas: []aigv1a1.PerModelQuota{{
				ModelName: &unrelatedModel,
				Quota:     aigv1a1.QuotaDefinition{CostExpression: &expression},
			}},
		},
	}
	require.NoError(t, fakeClient.Create(t.Context(), unrelatedPolicy))
	var policies aigv1a1.QuotaPolicyList
	require.NoError(t, fakeClient.List(t.Context(), &policies))
	require.Len(t, policies.Items, 2)
	require.Equal(t, string(aiServiceBackendGroup), string(policies.Items[0].Spec.TargetRefs[0].Group))
	require.Equal(t, string(aiServiceBackendKind), string(policies.Items[0].Spec.TargetRefs[0].Kind))
	require.Len(t, policies.Items[0].Spec.PerModelQuotas, 1)

	config := &filterapi.Config{
		Backends: []filterapi.Backend{{AIServiceBackendName: "route-ns/backend"}},
	}
	injected := make(map[string]struct{})
	controller.injectQuotaPolicyCostExpressions(t.Context(), config, injected, "route")
	require.Len(t, config.LLMRequestCosts, 1)
	require.Equal(t, expression, config.LLMRequestCosts[0].CEL)
	require.Equal(t, "route-ns/backend", config.LLMRequestCosts[0].Backend)
	require.Equal(t, model, config.LLMRequestCosts[0].Model)

	controller.injectQuotaPolicyCostExpressions(t.Context(), config, injected, "route")
	require.Len(t, config.LLMRequestCosts, 1)
}

// newTestGatewayController builds a GatewayController for tests, deriving the
// extproc builder from the given image/logLevel/sidecar via the same
// newExtProcBuilder NewGatewayController uses. It mirrors the pre-refactor
// NewGatewayController signature so existing tests read cleanly.
func newTestGatewayController(c client.Client, kube kubernetes.Interface, logger logr.Logger, ns, extProcImage, extProcLogLevel string, standAlone bool, uuidFn func() string, extProcAsSideCar bool) *GatewayController {
	opts := &Options{
		ExtProcImage:                           extProcImage,
		ExtProcLogLevel:                        extProcLogLevel,
		UDSPath:                                "/tmp/extproc.sock",
		RootPrefix:                             "/",
		ExtProcMaxRecvMsgSize:                  512 * 1024 * 1024,
		MCPSessionEncryptionSeed:               "seed",
		MCPSessionEncryptionIterations:         100,
		MCPFallbackSessionEncryptionSeed:       "fallback",
		MCPFallbackSessionEncryptionIterations: 200,
		FileIDEncryptionSeed:                   "file-seed",
		FileIDEncryptionIterations:             100,
	}
	return NewGatewayController(c, kube, logger, ns, standAlone, uuidFn, opts, extProcAsSideCar, nil)
}

func requireFilterConfigFromBundle(t *testing.T, kube kubernetes.Interface, namespace, gatewayName, gatewayNamespace string) filterapi.Config {
	t.Helper()

	configName := FilterConfigBundleIndexSecretName(gatewayName, gatewayNamespace)
	secret, err := kube.CoreV1().Secrets(namespace).Get(t.Context(), configName, metav1.GetOptions{})
	require.NoError(t, err)
	indexRaw := ""
	ok := false
	if b, exists := secret.Data[FilterConfigBundleIndexKey]; exists {
		indexRaw = string(b)
		ok = true
	} else if s, exists := secret.StringData[FilterConfigBundleIndexKey]; exists {
		indexRaw = s
		ok = true
	}
	require.True(t, ok)
	index, err := filterapi.UnmarshalConfigBundleIndex([]byte(indexRaw))
	require.NoError(t, err)

	cfg, err := filterapi.ReassembleBundleConfig(index, func(part filterapi.ConfigBundlePart) ([]byte, error) {
		partSecret, getErr := kube.CoreV1().Secrets(namespace).Get(t.Context(), part.Name, metav1.GetOptions{})
		if getErr != nil {
			return nil, getErr
		}
		if b, exists := partSecret.Data[FilterConfigBundlePartKey]; exists {
			return b, nil
		}
		if b, exists := partSecret.StringData[FilterConfigBundlePartKey]; exists {
			return []byte(b), nil
		}
		return nil, fmt.Errorf("missing key %q in part secret %s", FilterConfigBundlePartKey, part.Name)
	})
	require.NoError(t, err)
	return *cfg
}

func TestGatewayController_Reconcile(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexes(t)
	fakeKube := fake2.NewClientset()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zap.Options{Development: true, Level: zapcore.DebugLevel})))
	c := newTestGatewayController(fakeClient, fakeKube, ctrl.Log, "envoy-gateway-system",
		"docker.io/envoyproxy/ai-gateway-extproc:latest", "info", false, nil, true)

	const namespace = "ns"
	t.Run("not found must be non error", func(t *testing.T) {
		res, err := c.Reconcile(t.Context(), ctrl.Request{})
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{}, res)
	})
	// Create a Gateway with attached AIGatewayRoutes.
	const okGwName = "ok-gw"
	err := fakeClient.Create(t.Context(), &gwapiv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: okGwName, Namespace: namespace},
		Spec:       gwapiv1.GatewaySpec{},
	})
	require.NoError(t, err)
	targets := []gwapiv1a2.ParentReference{
		{
			Name:  okGwName,
			Kind:  ptr.To(gwapiv1a2.Kind("Gateway")),
			Group: ptr.To(gwapiv1a2.Group("gateway.networking.k8s.io")),
		},
	}
	for _, aigwRoute := range []*aigv1b1.AIGatewayRoute{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "route1", Namespace: namespace},
			Spec: aigv1b1.AIGatewayRouteSpec{
				ParentRefs: targets,
				Rules: []aigv1b1.AIGatewayRouteRule{
					{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "apple"}}},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "route2", Namespace: namespace},
			Spec: aigv1b1.AIGatewayRouteSpec{
				ParentRefs: targets,
				Rules: []aigv1b1.AIGatewayRouteRule{
					{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "orange"}}},
				},
			},
		},
	} {
		err = fakeClient.Create(t.Context(), aigwRoute)
		require.NoError(t, err)
	}
	// We also need to create corresponding AIServiceBackends.
	for _, aigwRoute := range []*aigv1b1.AIServiceBackend{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "apple", Namespace: namespace},
			Spec: aigv1b1.AIServiceBackendSpec{
				BackendRef: gwapiv1.BackendObjectReference{Name: "some-backend1", Namespace: ptr.To[gwapiv1.Namespace](namespace)},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "orange", Namespace: namespace},
			Spec: aigv1b1.AIServiceBackendSpec{
				BackendRef: gwapiv1.BackendObjectReference{Name: "some-backend1", Namespace: ptr.To[gwapiv1.Namespace](namespace)},
			},
		},
	} {
		err = fakeClient.Create(t.Context(), aigwRoute)
		require.NoError(t, err)
	}

	// At this point, no Gateway Pods are created, so this should be requeued.
	res, err := c.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Name: okGwName, Namespace: namespace}})
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{RequeueAfter: 5 * time.Second}, res)

	// Create a Gateway Pod and deployment.
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "gw-pod",
			Namespace: namespace,
			Labels: map[string]string{
				egOwningGatewayNameLabel:      okGwName,
				egOwningGatewayNamespaceLabel: namespace,
			},
		},
		Spec: corev1.PodSpec{},
	}
	_, err = fakeKube.CoreV1().Pods(namespace).Create(t.Context(), pod, metav1.CreateOptions{})
	require.NoError(t, err)

	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "gw-deployment",
			Namespace: namespace,
			Labels: map[string]string{
				egOwningGatewayNameLabel:      okGwName,
				egOwningGatewayNamespaceLabel: namespace,
			},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(int32(1)),
			Template: corev1.PodTemplateSpec{},
		},
		Status: appsv1.DeploymentStatus{
			ObservedGeneration: 1,
			UpdatedReplicas:    1,
			ReadyReplicas:      1,
			AvailableReplicas:  1,
		},
	}
	_, err = fakeKube.AppsV1().Deployments(namespace).Create(t.Context(), deployment, metav1.CreateOptions{})
	require.NoError(t, err)

	// Now, the reconcile should succeed and create the filter config secret.
	res, err = c.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Name: okGwName, Namespace: namespace}})
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, res)
	secret, err := fakeKube.CoreV1().Secrets(namespace).
		Get(t.Context(), FilterConfigBundleIndexSecretName(okGwName, namespace), metav1.GetOptions{})
	require.NoError(t, err)
	require.NotNil(t, secret)
}

func TestGatewayController_Reconcile_GatewayConfigImageOverrideNoWorkloadPatch(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexes(t)
	fakeKube := fake2.NewClientset()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zap.Options{Development: true, Level: zapcore.DebugLevel})))

	const (
		gwName      = "gc-image-gw"
		namespace   = "ns"
		egNamespace = "envoy-gateway-system"
		globalImage = "docker.io/envoyproxy/ai-gateway-extproc:latest"
	)
	opts := newTestExtProcOptions(globalImage, "info")
	c := NewGatewayController(fakeClient, fakeKube, ctrl.Log, egNamespace, false, func() string { return "uuid" }, opts, true, nil)

	gatewayConfig := testGatewayConfig.DeepCopy()
	gatewayConfig.Namespace = namespace
	require.NoError(t, fakeClient.Create(t.Context(), gatewayConfig))

	require.NoError(t, fakeClient.Create(t.Context(), &gwapiv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{
			Name:      gwName,
			Namespace: namespace,
			Annotations: map[string]string{
				GatewayConfigAnnotationKey: gatewayConfig.Name,
			},
		},
	}))

	parentRefs := []gwapiv1a2.ParentReference{{Name: gwName}}
	require.NoError(t, fakeClient.Create(t.Context(), &aigv1b1.AIGatewayRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "route", Namespace: namespace},
		Spec: aigv1b1.AIGatewayRouteSpec{
			ParentRefs: parentRefs,
			Rules: []aigv1b1.AIGatewayRouteRule{
				{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "backend"}}},
			},
		},
	}))
	require.NoError(t, fakeClient.Create(t.Context(), &aigv1b1.AIServiceBackend{
		ObjectMeta: metav1.ObjectMeta{Name: "backend", Namespace: namespace},
		Spec: aigv1b1.AIServiceBackendSpec{
			BackendRef: gwapiv1.BackendObjectReference{Name: "service", Namespace: ptr.To[gwapiv1.Namespace](namespace)},
		},
	}))

	input := extProcContainerInput{gatewayConfig: gatewayConfig}
	desiredImage := c.extProcImage(input)
	desiredHash := c.extProcContainerHash(input)
	labels := map[string]string{
		egOwningGatewayNameLabel:      gwName,
		egOwningGatewayNamespaceLabel: namespace,
	}
	_, err := fakeKube.CoreV1().Pods(egNamespace).Create(t.Context(), &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "gw-pod", Namespace: egNamespace, Labels: labels},
		Spec: corev1.PodSpec{InitContainers: []corev1.Container{
			{Name: extProcContainerName, Image: desiredImage, Args: []string{"-logLevel", "info"}},
		}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = fakeKube.AppsV1().Deployments(egNamespace).Create(t.Context(), &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "gw-deployment", Namespace: egNamespace, Labels: labels},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(int32(1)),
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{extProcConfigHashAnnotationKey: desiredHash},
			}},
		},
		Status: appsv1.DeploymentStatus{
			ObservedGeneration: 1,
			Replicas:           1,
			UpdatedReplicas:    1,
			ReadyReplicas:      1,
			AvailableReplicas:  1,
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	beforeActions := len(fakeKube.Actions())
	res, err := c.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Name: gwName, Namespace: namespace}})
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, res)

	for _, action := range fakeKube.Actions()[beforeActions:] {
		require.Falsef(t, action.GetVerb() == "patch" && action.GetResource().Resource == "deployments",
			"reconcile should not patch workload when GatewayConfig image and template hash are current: %#v", action)
	}
	deployment, err := fakeKube.AppsV1().Deployments(egNamespace).Get(t.Context(), "gw-deployment", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, desiredHash, deployment.Spec.Template.Annotations[extProcConfigHashAnnotationKey])
	_, exists := deployment.Spec.Template.Annotations[aigatewayUUIDAnnotationKey]
	require.False(t, exists)
}

func TestGatewayController_reconcileFilterConfigSecret(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexes(t)
	kube := fake2.NewClientset()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zap.Options{Development: true, Level: zapcore.DebugLevel})))
	c := newTestGatewayController(fakeClient, kube, ctrl.Log, "envoy-gateway-system",
		"docker.io/envoyproxy/ai-gateway-extproc:latest", "info", false, nil, true)

	const gwNamespace = "ns"
	routes := []aigv1b1.AIGatewayRoute{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "route1", Namespace: gwNamespace},
			Spec: aigv1b1.AIGatewayRouteSpec{
				Rules: []aigv1b1.AIGatewayRouteRule{
					{
						BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{
							{Name: "apple"},
							{Name: "invalid-bsp-backend"},  // This should be ignored as the BSP is invalid.
							{Name: "non-existent-backend"}, // This should be ignored as the backend does not exist.
						},
						Matches: []aigv1b1.AIGatewayRouteRuleMatch{
							{
								Headers: []gwapiv1.HTTPHeaderMatch{
									{
										Name:  internalapi.ModelNameHeaderKeyDefault,
										Value: "mymodel",
									},
								},
							},
						},
					},
				},
				LLMRequestCosts: []aigv1b1.LLMRequestCost{
					{MetadataKey: "foo", Type: aigv1b1.LLMRequestCostTypeInputToken},
					{MetadataKey: "bar", Type: aigv1b1.LLMRequestCostTypeOutputToken},
					{MetadataKey: "baz", Type: aigv1b1.LLMRequestCostTypeTotalToken},
					{MetadataKey: "qux", Type: aigv1b1.LLMRequestCostTypeCachedInputToken},
					{MetadataKey: "zoo", Type: aigv1b1.LLMRequestCostTypeCacheCreationInputToken},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "route2", Namespace: gwNamespace},
			Spec: aigv1b1.AIGatewayRouteSpec{
				Rules: []aigv1b1.AIGatewayRouteRule{
					{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "orange"}}},
				},
				LLMRequestCosts: []aigv1b1.LLMRequestCost{
					{MetadataKey: "foo", Type: aigv1b1.LLMRequestCostTypeInputToken}, // Same metadataKey as route1; scoped to this route in filter config.
					{MetadataKey: "cat", Type: aigv1b1.LLMRequestCostTypeCEL, CEL: ptr.To(`backend == 'foo.default' ?  input_tokens + output_tokens : total_tokens`)},
				},
			},
		},
	}
	// We also need to create corresponding AIServiceBackends.
	for _, aigwRoute := range []*aigv1b1.AIServiceBackend{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "apple", Namespace: gwNamespace},
			Spec: aigv1b1.AIServiceBackendSpec{
				BackendRef: gwapiv1.BackendObjectReference{Name: "some-backend1", Namespace: ptr.To[gwapiv1.Namespace](gwNamespace)},
				HeaderMutation: &aigv1b1.HTTPHeaderMutation{Set: []gwapiv1.HTTPHeader{
					// Header name should be normalized to lowercase in the filter config.
					{Name: "X-Foo", Value: "foo"},
				}, Remove: []string{"x-Bar"}},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "orange", Namespace: gwNamespace},
			Spec: aigv1b1.AIServiceBackendSpec{
				BackendRef: gwapiv1.BackendObjectReference{Name: "some-backend1", Namespace: ptr.To[gwapiv1.Namespace](gwNamespace)},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "invalid-bsp-backend", Namespace: gwNamespace},
			Spec: aigv1b1.AIServiceBackendSpec{
				BackendRef: gwapiv1.BackendObjectReference{Name: "some-backend1", Namespace: ptr.To[gwapiv1.Namespace](gwNamespace)},
			},
		},
	} {
		err := fakeClient.Create(t.Context(), aigwRoute)
		require.NoError(t, err)
	}

	// Create a BackendSecurityPolicy that is invalid (missing secret ref).
	err := fakeClient.Create(t.Context(), &aigv1b1.BackendSecurityPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "invalid-bsp", Namespace: gwNamespace},
		Spec: aigv1b1.BackendSecurityPolicySpec{
			Type: aigv1b1.BackendSecurityPolicyTypeAPIKey,
			APIKey: &aigv1b1.BackendSecurityPolicyAPIKey{
				SecretRef: &gwapiv1.SecretObjectReference{Name: "non-existent-secret"},
			},
			TargetRefs: []gwapiv1a2.LocalPolicyTargetReference{
				{
					Kind:  "AIServiceBackend",
					Group: "aigateway.envoyproxy.io",
					Name:  "invalid-bsp-backend",
				},
			},
		},
	})
	require.NoError(t, err)

	for range 2 { // Reconcile twice to make sure the secret update path is working.
		const someNamespace = "some-namespace"
		configName := FilterConfigBundleIndexSecretName("gw", gwNamespace)
		effective, err := c.reconcileFilterConfigSecret(t.Context(), "gw", gwNamespace, someNamespace, routes, nil, "foouuid", nil, nil)
		require.NoError(t, err)
		require.True(t, effective, "expected filter config to be effective")

		secret, err := kube.CoreV1().Secrets(someNamespace).Get(t.Context(), configName, metav1.GetOptions{})
		require.NoError(t, err)
		indexRaw := ""
		ok := false
		if b, exists := secret.Data[FilterConfigBundleIndexKey]; exists {
			indexRaw = string(b)
			ok = true
		} else if s, exists := secret.StringData[FilterConfigBundleIndexKey]; exists {
			indexRaw = s
			ok = true
		}
		require.True(t, ok)
		index, err := filterapi.UnmarshalConfigBundleIndex([]byte(indexRaw))
		require.NoError(t, err)
		cfg, err := filterapi.ReassembleBundleConfig(index, func(part filterapi.ConfigBundlePart) ([]byte, error) {
			partSecret, getErr := kube.CoreV1().Secrets(someNamespace).Get(t.Context(), part.Name, metav1.GetOptions{})
			if getErr != nil {
				return nil, getErr
			}
			if b, exists := partSecret.Data[FilterConfigBundlePartKey]; exists {
				return b, nil
			}
			if b, exists := partSecret.StringData[FilterConfigBundlePartKey]; exists {
				return []byte(b), nil
			}
			return nil, fmt.Errorf("missing key %q in part secret %s", FilterConfigBundlePartKey, part.Name)
		})
		require.NoError(t, err)
		fc := *cfg
		require.Equal(t, "dev", fc.Version)
		wantLLMRequestCosts := []filterapi.LLMRequestCost{
			{MetadataKey: "foo", RouteName: "ns/route1", Type: filterapi.LLMRequestCostTypeInputToken},
			{MetadataKey: "bar", RouteName: "ns/route1", Type: filterapi.LLMRequestCostTypeOutputToken},
			{MetadataKey: "baz", RouteName: "ns/route1", Type: filterapi.LLMRequestCostTypeTotalToken},
			{MetadataKey: "qux", RouteName: "ns/route1", Type: filterapi.LLMRequestCostTypeCachedInputToken},
			{MetadataKey: "zoo", RouteName: "ns/route1", Type: filterapi.LLMRequestCostTypeCacheCreationInputToken},
			{MetadataKey: "foo", RouteName: "ns/route2", Type: filterapi.LLMRequestCostTypeInputToken},
			{
				MetadataKey: "cat",
				RouteName:   "ns/route2",
				Type:        filterapi.LLMRequestCostTypeCEL,
				CEL:         `backend == 'foo.default' ?  input_tokens + output_tokens : total_tokens`,
			},
		}
		requireLLMRequestCostsEqual(t, wantLLMRequestCosts, fc.LLMRequestCosts)

		catProg, err := llmcostcel.NewProgram(wantLLMRequestCosts[6].CEL)
		require.NoError(t, err)
		catVal, err := llmcostcel.EvaluateProgram(catProg, "model", "foo.default", "ns/route2", 3, 0, 0, 4, 7, 0)
		require.NoError(t, err)
		require.Equal(t, uint64(7), catVal)

		require.Len(t, fc.Models, 1)
		require.Equal(t, "mymodel", fc.Models[0].Name)

		require.Len(t, fc.Backends[0].HeaderMutation.Set, 1)
		require.Len(t, fc.Backends[0].HeaderMutation.Remove, 1)
		require.Equal(t, "x-foo", fc.Backends[0].HeaderMutation.Set[0].Name)
		require.Equal(t, "foo", fc.Backends[0].HeaderMutation.Set[0].Value)
		require.Equal(t, "x-bar", fc.Backends[0].HeaderMutation.Remove[0])
	}
}

// GatewayController must not include a cross-namespace AIServiceBackend/InferencePool
// (and its BackendSecurityPolicy credentials) in the extproc filter config unless a ReferenceGrant permits it.
func TestGatewayController_reconcileFilterConfigSecret_CrossNamespaceReferenceGrant(t *testing.T) {
	const (
		routeNamespace   = "tenant-a"
		backendNamespace = "tenant-b"
	)

	newRoute := func(kind, name string) []aigv1b1.AIGatewayRoute {
		group := aiServiceBackendGroup
		if kind == "InferencePool" {
			group = inferencePoolGroup
		}
		return []aigv1b1.AIGatewayRoute{
			{
				ObjectMeta: metav1.ObjectMeta{Name: "route1", Namespace: routeNamespace},
				Spec: aigv1b1.AIGatewayRouteSpec{
					Rules: []aigv1b1.AIGatewayRouteRule{
						{
							BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{
								{
									Name:      name,
									Namespace: ptr.To(gwapiv1.Namespace(backendNamespace)),
									Group:     ptr.To(group),
									Kind:      ptr.To(kind),
								},
							},
						},
					},
				},
			},
		}
	}

	referenceGrant := func(fromGroup, fromKind, toGroup, toKind string) *gwapiv1b1.ReferenceGrant {
		return &gwapiv1b1.ReferenceGrant{
			ObjectMeta: metav1.ObjectMeta{Name: "allow", Namespace: backendNamespace},
			Spec: gwapiv1b1.ReferenceGrantSpec{
				From: []gwapiv1b1.ReferenceGrantFrom{{Group: gwapiv1b1.Group(fromGroup), Kind: gwapiv1b1.Kind(fromKind), Namespace: routeNamespace}},
				To:   []gwapiv1b1.ReferenceGrantTo{{Group: gwapiv1b1.Group(toGroup), Kind: gwapiv1b1.Kind(toKind)}},
			},
		}
	}

	setup := func(t *testing.T, grant *gwapiv1b1.ReferenceGrant) (*GatewayController, kubernetes.Interface) {
		t.Helper()
		fakeClient := requireNewFakeClientWithIndexes(t)
		kube := fake2.NewClientset()
		c := newTestGatewayController(fakeClient, kube, ctrl.Log, "envoy-gateway-system",
			"docker.io/envoyproxy/ai-gateway-extproc:latest", "info", false, nil, true)

		require.NoError(t, fakeClient.Create(t.Context(), &aigv1b1.AIServiceBackend{
			ObjectMeta: metav1.ObjectMeta{Name: "backend1", Namespace: backendNamespace},
			Spec: aigv1b1.AIServiceBackendSpec{
				BackendRef: gwapiv1.BackendObjectReference{Name: "some-backend", Namespace: ptr.To[gwapiv1.Namespace](backendNamespace)},
			},
		}))
		require.NoError(t, fakeClient.Create(t.Context(), &aigv1b1.BackendSecurityPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "bsp", Namespace: backendNamespace},
			Spec: aigv1b1.BackendSecurityPolicySpec{
				Type: aigv1b1.BackendSecurityPolicyTypeAPIKey,
				APIKey: &aigv1b1.BackendSecurityPolicyAPIKey{
					SecretRef: &gwapiv1.SecretObjectReference{Name: "api-key-secret"},
				},
				TargetRefs: []gwapiv1a2.LocalPolicyTargetReference{
					{Kind: "AIServiceBackend", Group: "aigateway.envoyproxy.io", Name: "backend1"},
				},
			},
		}))
		_, err := kube.CoreV1().Secrets(backendNamespace).Create(t.Context(), &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "api-key-secret", Namespace: backendNamespace},
			Data:       map[string][]byte{apiKeyInSecret: []byte("supersecret")},
		}, metav1.CreateOptions{})
		require.NoError(t, err)

		if grant != nil {
			require.NoError(t, fakeClient.Create(t.Context(), grant))
		}
		return c, kube
	}

	t.Run("AIServiceBackend cross-namespace without ReferenceGrant is rejected", func(t *testing.T) {
		c, kube := setup(t, nil)
		const someNamespace = "some-namespace"
		_, err := c.reconcileFilterConfigSecret(t.Context(), "gw", routeNamespace, someNamespace,
			newRoute("AIServiceBackend", "backend1"), nil, "uuid", nil, nil)
		require.NoError(t, err)

		fc := requireFilterConfigFromBundle(t, kube, someNamespace, "gw", routeNamespace)
		require.Empty(t, fc.Backends, "cross-namespace backend without a ReferenceGrant must not be wired into the filter config")
	})

	t.Run("AIServiceBackend cross-namespace with ReferenceGrant is allowed", func(t *testing.T) {
		grant := referenceGrant(aiServiceBackendGroup, aiGatewayRouteKind, aiServiceBackendGroup, aiServiceBackendKind)
		c, kube := setup(t, grant)
		const someNamespace = "some-namespace"
		_, err := c.reconcileFilterConfigSecret(t.Context(), "gw", routeNamespace, someNamespace,
			newRoute("AIServiceBackend", "backend1"), nil, "uuid", nil, nil)
		require.NoError(t, err)

		fc := requireFilterConfigFromBundle(t, kube, someNamespace, "gw", routeNamespace)
		require.Len(t, fc.Backends, 1)
		require.NotNil(t, fc.Backends[0].Auth)
		require.NotNil(t, fc.Backends[0].Auth.APIKey)
		require.Equal(t, "supersecret", fc.Backends[0].Auth.APIKey.Key)
	})

	t.Run("BackendSecurityPolicy Secret in another namespace without ReferenceGrant is left out", func(t *testing.T) {
		grant := referenceGrant(aiServiceBackendGroup, aiGatewayRouteKind, aiServiceBackendGroup, aiServiceBackendKind)
		c, kube := setup(t, grant)

		// Point the BSP at a Secret in a third namespace that no ReferenceGrant allows. The same-named
		// Secret in the BSP's own namespace must not be used instead.
		const secretNamespace = "secret-ns"
		var bsp aigv1b1.BackendSecurityPolicy
		require.NoError(t, c.client.Get(t.Context(), client.ObjectKey{Namespace: backendNamespace, Name: "bsp"}, &bsp))
		bsp.Spec.APIKey.SecretRef.Namespace = ptr.To[gwapiv1.Namespace](secretNamespace)
		require.NoError(t, c.client.Update(t.Context(), &bsp))
		_, err := kube.CoreV1().Secrets(secretNamespace).Create(t.Context(), &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "api-key-secret", Namespace: secretNamespace},
			Data:       map[string][]byte{apiKeyInSecret: []byte("othersecret")},
		}, metav1.CreateOptions{})
		require.NoError(t, err)

		const someNamespace = "some-namespace"
		_, err = c.reconcileFilterConfigSecret(t.Context(), "gw", routeNamespace, someNamespace,
			newRoute("AIServiceBackend", "backend1"), nil, "uuid", nil, nil)
		require.NoError(t, err)

		fc := requireFilterConfigFromBundle(t, kube, someNamespace, "gw", routeNamespace)
		require.Empty(t, fc.Backends, "a backend whose credential Secret is not permitted must be left out, not published without auth")
	})

	t.Run("InferencePool cross-namespace without ReferenceGrant is rejected", func(t *testing.T) {
		c, kube := setup(t, nil)
		const someNamespace = "some-namespace"
		_, err := c.reconcileFilterConfigSecret(t.Context(), "gw", routeNamespace, someNamespace,
			newRoute("InferencePool", "pool1"), nil, "uuid", nil, nil)
		require.NoError(t, err)

		fc := requireFilterConfigFromBundle(t, kube, someNamespace, "gw", routeNamespace)
		require.Empty(t, fc.Backends, "cross-namespace inference pool without a ReferenceGrant must not be wired into the filter config")
	})

	t.Run("InferencePool cross-namespace with ReferenceGrant is allowed", func(t *testing.T) {
		grant := referenceGrant(aiServiceBackendGroup, aiGatewayRouteKind, inferencePoolGroup, inferencePoolKind)
		c, kube := setup(t, grant)

		// Re-target the existing BSP at the InferencePool instead of the AIServiceBackend.
		var bsp aigv1b1.BackendSecurityPolicy
		require.NoError(t, c.client.Get(t.Context(), client.ObjectKey{Namespace: backendNamespace, Name: "bsp"}, &bsp))
		bsp.Spec.TargetRefs = []gwapiv1a2.LocalPolicyTargetReference{
			{Kind: "InferencePool", Group: "inference.networking.k8s.io", Name: "pool1"},
		}
		require.NoError(t, c.client.Update(t.Context(), &bsp))

		const someNamespace = "some-namespace"
		_, err := c.reconcileFilterConfigSecret(t.Context(), "gw", routeNamespace, someNamespace,
			newRoute("InferencePool", "pool1"), nil, "uuid", nil, nil)
		require.NoError(t, err)

		fc := requireFilterConfigFromBundle(t, kube, someNamespace, "gw", routeNamespace)
		require.Len(t, fc.Backends, 1)
		require.NotNil(t, fc.Backends[0].Auth)
		require.NotNil(t, fc.Backends[0].Auth.APIKey)
		require.Equal(t, "supersecret", fc.Backends[0].Auth.APIKey.Key)
	})
}

// TestGatewayController_reconcileFilterConfigSecret_HostnameScopedModels verifies that mixing routes
// with and without Spec.Hostnames produces a filter config where:
//   - each per-host list contains the host's own models AND every unscoped model (so the unscoped
//     route's models remain visible on host-matched /v1/models requests), and
//   - UnscopedModels is populated separately so unmatched hosts can fall back to it without leaking
//     host-scoped models.
func TestGatewayController_reconcileFilterConfigSecret_HostnameScopedModels(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexes(t)
	kube := fake2.NewClientset()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zap.Options{Development: true, Level: zapcore.DebugLevel})))
	c := newTestGatewayController(fakeClient, kube, ctrl.Log, "envoy-gateway-system",
		"docker.io/envoyproxy/ai-gateway-extproc:latest", "info", false, nil, true)

	const gwNamespace = "ns"
	routes := []aigv1b1.AIGatewayRoute{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "scoped-route", Namespace: gwNamespace},
			Spec: aigv1b1.AIGatewayRouteSpec{
				Hostnames: []gwapiv1.Hostname{"api.example.com"},
				Rules: []aigv1b1.AIGatewayRouteRule{
					{
						BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "apple"}},
						Matches: []aigv1b1.AIGatewayRouteRuleMatch{
							{Headers: []gwapiv1.HTTPHeaderMatch{
								{Name: internalapi.ModelNameHeaderKeyDefault, Value: "scoped-model"},
							}},
						},
					},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "unscoped-route", Namespace: gwNamespace},
			Spec: aigv1b1.AIGatewayRouteSpec{
				// No Hostnames -> "unscoped": its models apply to every host.
				Rules: []aigv1b1.AIGatewayRouteRule{
					{
						BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "orange"}},
						Matches: []aigv1b1.AIGatewayRouteRuleMatch{
							{Headers: []gwapiv1.HTTPHeaderMatch{
								{Name: internalapi.ModelNameHeaderKeyDefault, Value: "unscoped-model"},
							}},
						},
					},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "hidden-alias-route", Namespace: gwNamespace},
			Spec: aigv1b1.AIGatewayRouteSpec{
				Hostnames: []gwapiv1.Hostname{"api.example.com"},
				Rules: []aigv1b1.AIGatewayRouteRule{
					{
						BackendRefs:               []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "apple"}},
						ExcludeFromModelsEndpoint: true,
						Matches: []aigv1b1.AIGatewayRouteRuleMatch{
							{Headers: []gwapiv1.HTTPHeaderMatch{
								{Name: internalapi.ModelNameHeaderKeyDefault, Value: "hidden-alias"},
							}},
						},
					},
				},
			},
		},
	}
	for _, b := range []*aigv1b1.AIServiceBackend{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "apple", Namespace: gwNamespace},
			Spec: aigv1b1.AIServiceBackendSpec{
				BackendRef: gwapiv1.BackendObjectReference{Name: "some-backend1", Namespace: ptr.To[gwapiv1.Namespace](gwNamespace)},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "orange", Namespace: gwNamespace},
			Spec: aigv1b1.AIServiceBackendSpec{
				BackendRef: gwapiv1.BackendObjectReference{Name: "some-backend1", Namespace: ptr.To[gwapiv1.Namespace](gwNamespace)},
			},
		},
	} {
		require.NoError(t, fakeClient.Create(t.Context(), b))
	}

	const someNamespace = "some-namespace"
	effective, err := c.reconcileFilterConfigSecret(t.Context(), "gw-hostname", gwNamespace, someNamespace, routes, nil, "foouuid", nil, nil)
	require.NoError(t, err)
	require.True(t, effective, "expected filter config to be effective")

	fc := requireFilterConfigFromBundle(t, kube, someNamespace, "gw-hostname", gwNamespace)

	// Global Models list still contains every model (used as fallback when no ModelsByHost is configured).
	require.ElementsMatch(t,
		[]string{"scoped-model", "unscoped-model"},
		[]string{fc.Models[0].Name, fc.Models[1].Name},
	)

	// UnscopedModels only holds the route-without-hostnames contribution.
	require.Len(t, fc.UnscopedModels, 1)
	require.Equal(t, "unscoped-model", fc.UnscopedModels[0].Name)

	// ModelsByHost["api.example.com"] should have BOTH the scoped model and the merged-in unscoped
	// model — otherwise the unscoped route's models would silently disappear on host-matched requests.
	require.Contains(t, fc.ModelsByHost, "api.example.com")
	gotHostModels := make([]string, 0, len(fc.ModelsByHost["api.example.com"]))
	for _, m := range fc.ModelsByHost["api.example.com"] {
		gotHostModels = append(gotHostModels, m.Name)
	}
	require.ElementsMatch(t, []string{"scoped-model", "unscoped-model"}, gotHostModels)

	// The hidden alias must keep its backend config so requests can still be routed.
	hiddenAliasBackendName := internalapi.PerRouteRuleRefBackendName(gwNamespace, "apple", "hidden-alias-route", 0, 0)
	backendNames := make([]string, 0, len(fc.Backends))
	for _, backend := range fc.Backends {
		backendNames = append(backendNames, backend.Name)
	}
	require.Contains(t, backendNames, hiddenAliasBackendName)
}

func TestGatewayController_reconcileFilterConfigSecret_ModelDisplayNames(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexes(t)
	kube := fake2.NewClientset()
	c := newTestGatewayController(fakeClient, kube, ctrl.Log, "envoy-gateway-system",
		"docker.io/envoyproxy/ai-gateway-extproc:latest", "info", false, nil, true)

	const (
		namespace  = "ns"
		publicID   = "gpt-6.3-astra"
		opaqueID   = "Provider/Model:V2"
		backendID  = "deployment-8f29ab"
		firstHost  = "api.example.com"
		secondHost = "other.example.com"
	)
	require.NoError(t, fakeClient.Create(t.Context(), &aigv1b1.AIServiceBackend{
		ObjectMeta: metav1.ObjectMeta{Name: "openai-backend", Namespace: namespace},
	}))
	matchModel := func(id, label string, typ *gwapiv1.HeaderMatchType) aigv1b1.AIGatewayRouteRuleMatch {
		return aigv1b1.AIGatewayRouteRuleMatch{
			Headers:          []gwapiv1.HTTPHeaderMatch{{Name: internalapi.ModelNameHeaderKeyDefault, Value: id, Type: typ}},
			ModelDisplayName: label,
		}
	}
	// A separate match for the same ID must not inherit the first match's label.
	duplicate := matchModel(publicID, "", nil)
	duplicate.Headers = append(duplicate.Headers, gwapiv1.HTTPHeaderMatch{Name: "x-tier", Value: "premium"})
	routes := []aigv1b1.AIGatewayRoute{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "astra", Namespace: namespace},
			Spec: aigv1b1.AIGatewayRouteSpec{
				Hostnames: []gwapiv1.Hostname{firstHost},
				Rules: []aigv1b1.AIGatewayRouteRule{
					{
						Matches: []aigv1b1.AIGatewayRouteRuleMatch{
							matchModel(publicID, "  GPT-6.3 Astra  ", ptr.To(gwapiv1.HeaderMatchExact)),
							matchModel(opaqueID, "Provider V2", nil),
							matchModel("empty-label", " \t\n ", nil),
							matchModel("regex-.*", "Regex", ptr.To(gwapiv1.HeaderMatchRegularExpression)),
							{
								Headers:          []gwapiv1.HTTPHeaderMatch{{Name: "x-tier", Value: "standard"}},
								ModelDisplayName: "No model header",
							},
						},
						BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{
							{Name: "openai-backend", ModelNameOverride: backendID},
						},
					},
					{ExcludeFromModelsEndpoint: true, Matches: []aigv1b1.AIGatewayRouteRuleMatch{matchModel("excluded-model", "Excluded", nil)}},
					{Matches: []aigv1b1.AIGatewayRouteRuleMatch{duplicate}},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: namespace},
			Spec: aigv1b1.AIGatewayRouteSpec{
				Hostnames: []gwapiv1.Hostname{secondHost},
				Rules:     []aigv1b1.AIGatewayRouteRule{{Matches: []aigv1b1.AIGatewayRouteRuleMatch{matchModel(publicID, "Other App", nil)}}},
			},
		},
	}
	reconcile := func() filterapi.Config {
		t.Helper()
		effective, err := c.reconcileFilterConfigSecret(t.Context(), "gw", namespace, namespace, routes, nil, "foouuid", nil, nil)
		require.NoError(t, err)
		require.True(t, effective)
		return requireFilterConfigFromBundle(t, kube, namespace, "gw", namespace)
	}
	fc := reconcile()
	astra := filterapi.Model{Name: publicID, DisplayName: "GPT-6.3 Astra", OwnedBy: defaultOwnedBy}
	opaque := filterapi.Model{Name: opaqueID, DisplayName: "Provider V2", OwnedBy: defaultOwnedBy}
	blank := filterapi.Model{Name: "empty-label", OwnedBy: defaultOwnedBy}
	unlabeled := filterapi.Model{Name: publicID, OwnedBy: defaultOwnedBy}
	other := filterapi.Model{Name: publicID, DisplayName: "Other App", OwnedBy: defaultOwnedBy}
	require.Equal(t, []filterapi.Model{astra, opaque, blank, unlabeled, other}, fc.Models)
	require.Equal(t, map[string][]filterapi.Model{firstHost: {astra, opaque, blank, unlabeled}, secondHost: {other}}, fc.ModelsByHost)
	require.Empty(t, fc.UnscopedModels)
	require.Len(t, fc.Backends, 1)
	require.Equal(t, backendID, fc.Backends[0].ModelNameOverride)
	require.Equal(t, "ns/openai-backend", fc.Backends[0].AIServiceBackendName)

	// A label-only edit can update and remove labels in the same filter configuration bundle.
	routes[0].Spec.Rules[0].Matches[0].ModelDisplayName = ""
	routes[0].Spec.Rules[0].Matches[1].ModelDisplayName = "Updated Provider V2"
	updated := reconcile()
	astra.DisplayName = ""
	opaque.DisplayName = "Updated Provider V2"
	require.Equal(t, []filterapi.Model{astra, opaque, blank, unlabeled}, updated.ModelsByHost[firstHost])
	require.Equal(t, fc.ModelsByHost[secondHost], updated.ModelsByHost[secondHost])
	require.Equal(t, fc.Backends, updated.Backends)
}

// TestGatewayController_reconcileFilterConfigSecret_AllUnscopedRoutesLeaveUnscopedModelsEmpty
// regression-locks the gate added to avoid duplicating Models into UnscopedModels when no route is
// hostname-scoped. Without the gate, every existing golden YAML that didn't expect an
// `unscopedModels:` field would break (as Test_translate did when this gate was missing).
func TestGatewayController_reconcileFilterConfigSecret_AllUnscopedRoutesLeaveUnscopedModelsEmpty(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexes(t)
	kube := fake2.NewClientset()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zap.Options{Development: true, Level: zapcore.DebugLevel})))
	c := newTestGatewayController(fakeClient, kube, ctrl.Log, "envoy-gateway-system",
		"docker.io/envoyproxy/ai-gateway-extproc:latest", "info", false, nil, true)

	const gwNamespace = "ns"
	routes := []aigv1b1.AIGatewayRoute{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "route-only-unscoped", Namespace: gwNamespace},
			Spec: aigv1b1.AIGatewayRouteSpec{
				// No Hostnames — and no other route adds Hostnames either.
				Rules: []aigv1b1.AIGatewayRouteRule{
					{
						BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "apple"}},
						Matches: []aigv1b1.AIGatewayRouteRuleMatch{
							{Headers: []gwapiv1.HTTPHeaderMatch{
								{Name: internalapi.ModelNameHeaderKeyDefault, Value: "lone-model"},
							}},
						},
					},
				},
			},
		},
	}
	require.NoError(t, fakeClient.Create(t.Context(), &aigv1b1.AIServiceBackend{
		ObjectMeta: metav1.ObjectMeta{Name: "apple", Namespace: gwNamespace},
		Spec: aigv1b1.AIServiceBackendSpec{
			BackendRef: gwapiv1.BackendObjectReference{Name: "some-backend1", Namespace: ptr.To[gwapiv1.Namespace](gwNamespace)},
		},
	}))

	const someNamespace = "some-namespace"
	effective, err := c.reconcileFilterConfigSecret(t.Context(), "gw-unscoped-only", gwNamespace, someNamespace, routes, nil, "foouuid", nil, nil)
	require.NoError(t, err)
	require.True(t, effective)

	fc := requireFilterConfigFromBundle(t, kube, someNamespace, "gw-unscoped-only", gwNamespace)

	require.Len(t, fc.Models, 1)
	require.Equal(t, "lone-model", fc.Models[0].Name)
	// Critical: with no scoped routes, ModelsByHost must be empty AND UnscopedModels must stay nil
	// so it's omitted from the marshalled YAML (omitempty).
	require.Empty(t, fc.ModelsByHost)
	require.Nil(t, fc.UnscopedModels)
}

// TestGatewayController_reconcileFilterConfigSecret_RouteLevelLLMRequestCostAggregation verifies that
// routes sharing the same metadataKey each get their own filter-config row (scoped by routeName).
func TestGatewayController_reconcileFilterConfigSecret_RouteLevelLLMRequestCostAggregation(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexes(t)
	kube := fake2.NewClientset()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zap.Options{Development: true, Level: zapcore.DebugLevel})))
	c := newTestGatewayController(fakeClient, kube, ctrl.Log, "envoy-gateway-system",
		"docker.io/envoyproxy/ai-gateway-extproc:latest", "info", false, nil, true)

	const gwNamespace = "ns"
	// Create two routes with DIFFERENT CEL expressions for the SAME metadataKey.
	// This is the core scenario of Issue #1688.
	routes := []aigv1b1.AIGatewayRoute{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "free-model-route", Namespace: gwNamespace},
			Spec: aigv1b1.AIGatewayRouteSpec{
				Rules: []aigv1b1.AIGatewayRouteRule{
					{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "free-backend"}}},
				},
				LLMRequestCosts: []aigv1b1.LLMRequestCost{
					// Free model: cost is always 0
					{MetadataKey: "billing_charges", Type: aigv1b1.LLMRequestCostTypeCEL, CEL: ptr.To("0")},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "paid-model-route", Namespace: gwNamespace},
			Spec: aigv1b1.AIGatewayRouteSpec{
				Rules: []aigv1b1.AIGatewayRouteRule{
					{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "paid-backend"}}},
				},
				LLMRequestCosts: []aigv1b1.LLMRequestCost{
					// Paid model: cost calculation based on tokens
					{MetadataKey: "billing_charges", Type: aigv1b1.LLMRequestCostTypeCEL, CEL: ptr.To("input_tokens + output_tokens")},
				},
			},
		},
	}

	// Create corresponding AIServiceBackends.
	for _, backend := range []*aigv1b1.AIServiceBackend{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "free-backend", Namespace: gwNamespace},
			Spec: aigv1b1.AIServiceBackendSpec{
				BackendRef: gwapiv1.BackendObjectReference{Name: "some-backend", Namespace: ptr.To[gwapiv1.Namespace](gwNamespace)},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "paid-backend", Namespace: gwNamespace},
			Spec: aigv1b1.AIServiceBackendSpec{
				BackendRef: gwapiv1.BackendObjectReference{Name: "some-backend", Namespace: ptr.To[gwapiv1.Namespace](gwNamespace)},
			},
		},
	} {
		err := fakeClient.Create(t.Context(), backend)
		require.NoError(t, err)
	}

	const someNamespace = "some-namespace"

	effective, err := c.reconcileFilterConfigSecret(t.Context(), "gw", gwNamespace, someNamespace, routes, nil, "foouuid", nil, nil)
	require.NoError(t, err)
	require.True(t, effective, "expected filter config to be effective")
	fc := requireFilterConfigFromBundle(t, kube, someNamespace, "gw", gwNamespace)

	// Verify we have two backends and one filter-config row per route (same metadataKey).
	require.Len(t, fc.Backends, 2, "expected 2 backends")
	wantLLMRequestCosts := []filterapi.LLMRequestCost{
		{
			MetadataKey: "billing_charges",
			RouteName:   "ns/free-model-route",
			Type:        filterapi.LLMRequestCostTypeCEL,
			CEL:         "0",
		},
		{
			MetadataKey: "billing_charges",
			RouteName:   "ns/paid-model-route",
			Type:        filterapi.LLMRequestCostTypeCEL,
			CEL:         "input_tokens + output_tokens",
		},
	}
	requireLLMRequestCostsEqual(t, wantLLMRequestCosts, fc.LLMRequestCosts)

	freeProg, err := llmcostcel.NewProgram(wantLLMRequestCosts[0].CEL)
	require.NoError(t, err)
	val, err := llmcostcel.EvaluateProgram(freeProg, "model", "free-backend", "ns/free-model-route", 10, 0, 0, 5, 15, 0)
	require.NoError(t, err)
	require.Equal(t, uint64(0), val)
	paidProg, err := llmcostcel.NewProgram(wantLLMRequestCosts[1].CEL)
	require.NoError(t, err)
	val, err = llmcostcel.EvaluateProgram(paidProg, "model", "paid-backend", "ns/paid-model-route", 10, 0, 0, 5, 15, 0)
	require.NoError(t, err)
	require.Equal(t, uint64(15), val)
}

// TestGatewayController_reconcileFilterConfigSecret_RouteLevelLLMRequestCostAggregation_DuplicateMetadataKey
// verifies that duplicate metadata keys keep "last definition wins" semantics.
func TestGatewayController_reconcileFilterConfigSecret_RouteLevelLLMRequestCostAggregation_DuplicateMetadataKey(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexes(t)
	kube := fake2.NewClientset()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zap.Options{Development: true, Level: zapcore.DebugLevel})))
	c := newTestGatewayController(fakeClient, kube, ctrl.Log, "envoy-gateway-system",
		"docker.io/envoyproxy/ai-gateway-extproc:latest", "info", false, nil, true)

	const gwNamespace = "ns"
	routes := []aigv1b1.AIGatewayRoute{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "route-with-duplicate-metadata", Namespace: gwNamespace},
			Spec: aigv1b1.AIGatewayRouteSpec{
				Rules: []aigv1b1.AIGatewayRouteRule{
					{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "test-backend"}}},
				},
				LLMRequestCosts: []aigv1b1.LLMRequestCost{
					{MetadataKey: "billing_charges", Type: aigv1b1.LLMRequestCostTypeInputToken},
					{MetadataKey: "billing_charges", Type: aigv1b1.LLMRequestCostTypeOutputToken},
				},
			},
		},
	}

	err := fakeClient.Create(t.Context(), &aigv1b1.AIServiceBackend{
		ObjectMeta: metav1.ObjectMeta{Name: "test-backend", Namespace: gwNamespace},
		Spec: aigv1b1.AIServiceBackendSpec{
			BackendRef: gwapiv1.BackendObjectReference{Name: "some-backend", Namespace: ptr.To[gwapiv1.Namespace](gwNamespace)},
		},
	})
	require.NoError(t, err)

	const someNamespace = "some-namespace"
	effective, err := c.reconcileFilterConfigSecret(t.Context(), "gw", gwNamespace, someNamespace, routes, nil, "foouuid", nil, nil)
	require.NoError(t, err)
	require.True(t, effective, "expected filter config to be effective")

	fc := requireFilterConfigFromBundle(t, kube, someNamespace, "gw", gwNamespace)
	// Controller deduplicates same (metadataKey, routeName): last definition wins.
	wantLLMRequestCosts := []filterapi.LLMRequestCost{
		{
			MetadataKey: "billing_charges",
			RouteName:   "ns/route-with-duplicate-metadata",
			Type:        filterapi.LLMRequestCostTypeOutputToken,
		},
	}
	requireLLMRequestCostsEqual(t, wantLLMRequestCosts, fc.LLMRequestCosts)
}

// TestGatewayController_reconcileFilterConfigSecret_InvalidCELExpression tests that invalid CEL
// expressions in LLMRequestCosts cause an error during reconciliation.
func TestGatewayController_reconcileFilterConfigSecret_InvalidCELExpression(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexes(t)
	kube := fake2.NewClientset()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zap.Options{Development: true, Level: zapcore.DebugLevel})))
	c := newTestGatewayController(fakeClient, kube, ctrl.Log, "envoy-gateway-system",
		"docker.io/envoyproxy/ai-gateway-extproc:latest", "info", false, nil, true)

	const gwNamespace = "ns"
	routes := []aigv1b1.AIGatewayRoute{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "route-with-invalid-cel", Namespace: gwNamespace},
			Spec: aigv1b1.AIGatewayRouteSpec{
				Rules: []aigv1b1.AIGatewayRouteRule{
					{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "test-backend"}}},
				},
				LLMRequestCosts: []aigv1b1.LLMRequestCost{
					// Invalid CEL expression - syntax error
					{MetadataKey: "cost", Type: aigv1b1.LLMRequestCostTypeCEL, CEL: ptr.To("invalid syntax (((")},
				},
			},
		},
	}

	// Create the backend
	err := fakeClient.Create(t.Context(), &aigv1b1.AIServiceBackend{
		ObjectMeta: metav1.ObjectMeta{Name: "test-backend", Namespace: gwNamespace},
		Spec: aigv1b1.AIServiceBackendSpec{
			BackendRef: gwapiv1.BackendObjectReference{Name: "some-backend", Namespace: ptr.To[gwapiv1.Namespace](gwNamespace)},
		},
	})
	require.NoError(t, err)

	const someNamespace = "some-namespace"
	_, err = c.reconcileFilterConfigSecret(t.Context(), "gw", gwNamespace, someNamespace, routes, nil, "foouuid", nil, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid CEL expression")
}

func TestGatewayController_reconcileFilterConfigSecret_SkipsDeletedRoutes(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexes(t)
	kube := fake2.NewClientset()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zap.Options{Development: true, Level: zapcore.DebugLevel})))
	c := newTestGatewayController(fakeClient, kube, ctrl.Log, "envoy-gateway-system",
		"docker.io/envoyproxy/ai-gateway-extproc:latest", "info", false, nil, true)

	const gwNamespace = "ns"
	now := metav1.Now()

	// Create routes: one active, one being deleted.
	routes := []aigv1b1.AIGatewayRoute{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "active-route",
				Namespace:         gwNamespace,
				DeletionTimestamp: nil, // Active route.
			},
			Spec: aigv1b1.AIGatewayRouteSpec{
				Rules: []aigv1b1.AIGatewayRouteRule{
					{
						BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{
							{Name: "apple"},
						},
						Matches: []aigv1b1.AIGatewayRouteRuleMatch{
							{
								Headers: []gwapiv1.HTTPHeaderMatch{
									{
										Name:  internalapi.ModelNameHeaderKeyDefault,
										Value: "mymodel",
									},
								},
							},
						},
					},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "deleting-route",
				Namespace:         gwNamespace,
				DeletionTimestamp: &now, // Route being deleted.
			},
			Spec: aigv1b1.AIGatewayRouteSpec{
				Rules: []aigv1b1.AIGatewayRouteRule{
					{
						BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{
							{Name: "orange"},
						},
						Matches: []aigv1b1.AIGatewayRouteRuleMatch{
							{
								Headers: []gwapiv1.HTTPHeaderMatch{
									{
										Name:  internalapi.ModelNameHeaderKeyDefault,
										Value: "deletedmodel",
									},
								},
							},
						},
					},
				},
			},
		},
	}

	// Create AIServiceBackends for both routes.
	for _, backend := range []*aigv1b1.AIServiceBackend{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "apple", Namespace: gwNamespace},
			Spec: aigv1b1.AIServiceBackendSpec{
				BackendRef: gwapiv1.BackendObjectReference{Name: "some-backend1", Namespace: ptr.To[gwapiv1.Namespace](gwNamespace)},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "orange", Namespace: gwNamespace},
			Spec: aigv1b1.AIServiceBackendSpec{
				BackendRef: gwapiv1.BackendObjectReference{Name: "some-backend2", Namespace: ptr.To[gwapiv1.Namespace](gwNamespace)},
			},
		},
	} {
		err := fakeClient.Create(t.Context(), backend)
		require.NoError(t, err)
	}

	const someNamespace = "some-namespace"
	configName := FilterConfigBundleIndexSecretName("gw", gwNamespace)

	// Reconcile filter config secret.
	effective, err := c.reconcileFilterConfigSecret(t.Context(), "gw", gwNamespace, someNamespace, routes, nil, "foouuid", nil, nil)
	require.NoError(t, err)
	require.True(t, effective, "expected filter config to be effective")

	// Verify the secret was created and only contains data from the active route.
	secret, err := kube.CoreV1().Secrets(someNamespace).Get(t.Context(), configName, metav1.GetOptions{})
	require.NoError(t, err)
	indexRaw := ""
	ok := false
	if b, exists := secret.Data[FilterConfigBundleIndexKey]; exists {
		indexRaw = string(b)
		ok = true
	} else if s, exists := secret.StringData[FilterConfigBundleIndexKey]; exists {
		indexRaw = s
		ok = true
	}
	require.True(t, ok)
	index, err := filterapi.UnmarshalConfigBundleIndex([]byte(indexRaw))
	require.NoError(t, err)
	cfg, err := filterapi.ReassembleBundleConfig(index, func(part filterapi.ConfigBundlePart) ([]byte, error) {
		partSecret, getErr := kube.CoreV1().Secrets(someNamespace).Get(t.Context(), part.Name, metav1.GetOptions{})
		if getErr != nil {
			return nil, getErr
		}
		if b, exists := partSecret.Data[FilterConfigBundlePartKey]; exists {
			return b, nil
		}
		if b, exists := partSecret.StringData[FilterConfigBundlePartKey]; exists {
			return []byte(b), nil
		}
		return nil, fmt.Errorf("missing key %q in part secret %s", FilterConfigBundlePartKey, part.Name)
	})
	require.NoError(t, err)
	fc := *cfg

	// Should only have one model (from the active route), not two (deleted route should be skipped).
	require.Len(t, fc.Models, 1)
	require.Equal(t, "mymodel", fc.Models[0].Name)

	// Should only have one backend (from the active route).
	require.Len(t, fc.Backends, 1)
	require.Contains(t, fc.Backends[0].Name, "apple")
}

func TestGatewayController_bspToFilterAPIBackendAuth(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexes(t)
	kube := fake2.NewClientset()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zap.Options{Development: true, Level: zapcore.DebugLevel})))
	c := newTestGatewayController(fakeClient, kube, ctrl.Log, "envoy-gateway-system",
		"docker.io/envoyproxy/ai-gateway-extproc:latest", "info", false, nil, true)

	const namespace = "ns"
	for _, bsp := range []*aigv1b1.BackendSecurityPolicy{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "bsp-apikey", Namespace: namespace},
			Spec: aigv1b1.BackendSecurityPolicySpec{
				Type: aigv1b1.BackendSecurityPolicyTypeAPIKey,
				APIKey: &aigv1b1.BackendSecurityPolicyAPIKey{
					SecretRef: &gwapiv1.SecretObjectReference{Name: "api-key-secret"},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "aws-credentials-file", Namespace: namespace},
			Spec: aigv1b1.BackendSecurityPolicySpec{
				Type: aigv1b1.BackendSecurityPolicyTypeAWSCredentials,
				AWSCredentials: &aigv1b1.BackendSecurityPolicyAWSCredentials{
					CredentialsFile: &aigv1b1.AWSCredentialsFile{
						SecretRef: &gwapiv1.SecretObjectReference{Name: "aws-credentials-file-secret"},
					},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "aws-oidc", Namespace: namespace},
			Spec: aigv1b1.BackendSecurityPolicySpec{
				Type: aigv1b1.BackendSecurityPolicyTypeAWSCredentials,
				AWSCredentials: &aigv1b1.BackendSecurityPolicyAWSCredentials{
					OIDCExchangeToken: &aigv1b1.AWSOIDCExchangeToken{},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "aws-default-chain", Namespace: namespace},
			Spec: aigv1b1.BackendSecurityPolicySpec{
				Type: aigv1b1.BackendSecurityPolicyTypeAWSCredentials,
				AWSCredentials: &aigv1b1.BackendSecurityPolicyAWSCredentials{
					Region: "us-west-2",
					// No CredentialsFile or OIDCExchangeToken - uses default credential chain
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "azure-oidc", Namespace: namespace},
			Spec: aigv1b1.BackendSecurityPolicySpec{
				Type:             aigv1b1.BackendSecurityPolicyTypeAzureCredentials,
				AzureCredentials: &aigv1b1.BackendSecurityPolicyAzureCredentials{},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "gcp-sa-key-file", Namespace: namespace},
			Spec: aigv1b1.BackendSecurityPolicySpec{
				Type: aigv1b1.BackendSecurityPolicyTypeGCPCredentials,
				GCPCredentials: &aigv1b1.BackendSecurityPolicyGCPCredentials{
					CredentialsFile: &aigv1b1.GCPCredentialsFile{
						SecretRef: &gwapiv1.SecretObjectReference{Name: "gcp-sa-key-file"},
					},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "gcp-wif", Namespace: namespace},
			Spec: aigv1b1.BackendSecurityPolicySpec{
				Type: aigv1b1.BackendSecurityPolicyTypeGCPCredentials,
				GCPCredentials: &aigv1b1.BackendSecurityPolicyGCPCredentials{
					WorkloadIdentityFederationConfig: &aigv1b1.GCPWorkloadIdentityFederationConfig{
						OIDCExchangeToken: aigv1b1.GCPOIDCExchangeToken{},
					},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "gcp-adc", Namespace: namespace},
			Spec: aigv1b1.BackendSecurityPolicySpec{
				Type: aigv1b1.BackendSecurityPolicyTypeGCPCredentials,
				GCPCredentials: &aigv1b1.BackendSecurityPolicyGCPCredentials{
					ProjectName: "test-project",
					Region:      "us-central1",
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "bsp-anthropic-apikey", Namespace: namespace},
			Spec: aigv1b1.BackendSecurityPolicySpec{
				Type: aigv1b1.BackendSecurityPolicyTypeAnthropicAPIKey,
				AnthropicAPIKey: &aigv1b1.BackendSecurityPolicyAnthropicAPIKey{
					SecretRef: &gwapiv1.SecretObjectReference{Name: "api-key-secret"},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "openai-credentials", Namespace: namespace},
			Spec: aigv1b1.BackendSecurityPolicySpec{
				Type: aigv1b1.BackendSecurityPolicyTypeOpenAICredentials,
				OpenAICredentials: &aigv1b1.BackendSecurityPolicyOpenAICredentials{
					Organization: "org-123",
					Project:      "proj_456",
				},
			},
		},
	} {
		require.NoError(t, fakeClient.Create(t.Context(), bsp))
	}
	for _, s := range []*corev1.Secret{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "api-key-secret", Namespace: namespace},
			StringData: map[string]string{apiKeyInSecret: "thisisapikey"},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "aws-credentials-file-secret", Namespace: namespace},
			StringData: map[string]string{rotators.AwsCredentialsKey: "thisisawscredentials"},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: rotators.GetBSPSecretName("aws-oidc"), Namespace: namespace},
			StringData: map[string]string{rotators.AwsCredentialsKey: "thisisawscredentials"},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: rotators.GetBSPSecretName("azure-oidc"), Namespace: namespace},
			StringData: map[string]string{rotators.AzureAccessTokenKey: "thisisazurecredentials"},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "gcp-sa-key-file", Namespace: namespace},
			StringData: map[string]string{rotators.GCPServiceAccountJSON: "{}"},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: rotators.GetBSPSecretName("gcp-wif"), Namespace: namespace},
			StringData: map[string]string{rotators.GCPAccessTokenKey: "thisisgcpcredentials"},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: rotators.GetBSPSecretName("openai-credentials"), Namespace: namespace},
			StringData: map[string]string{rotators.OpenAIAccessTokenKey: "thisisopenaicredentials"},
		},
	} {
		_, err := kube.CoreV1().Secrets(namespace).Create(t.Context(), s, metav1.CreateOptions{})
		require.NoError(t, err)
	}

	for _, tc := range []struct {
		bspName string
		exp     *filterapi.BackendAuth
	}{
		{
			bspName: "bsp-apikey",
			exp:     &filterapi.BackendAuth{APIKey: &filterapi.APIKeyAuth{Key: "thisisapikey"}},
		},
		{
			bspName: "aws-credentials-file",
			exp: &filterapi.BackendAuth{
				AWSAuth: &filterapi.AWSAuth{
					CredentialFileLiteral: "thisisawscredentials",
				},
			},
		},
		{
			bspName: "aws-oidc",
			exp: &filterapi.BackendAuth{
				AWSAuth: &filterapi.AWSAuth{CredentialFileLiteral: "thisisawscredentials"},
			},
		},
		{
			bspName: "aws-default-chain",
			exp: &filterapi.BackendAuth{
				AWSAuth: &filterapi.AWSAuth{
					Region: "us-west-2",
					// CredentialFileLiteral is empty - uses default credential chain (IRSA/Pod Identity)
				},
			},
		},
		{
			bspName: "azure-oidc",
			exp: &filterapi.BackendAuth{
				AzureAuth: &filterapi.AzureAuth{AccessToken: "thisisazurecredentials"},
			},
		},
		{
			bspName: "gcp-wif",
			exp: &filterapi.BackendAuth{
				GCPAuth: &filterapi.GCPAuth{AccessToken: "thisisgcpcredentials"},
			},
		},
		{
			bspName: "gcp-adc",
			exp: &filterapi.BackendAuth{
				GCPAuth: &filterapi.GCPAuth{
					Region:      "us-central1",
					ProjectName: "test-project",
				},
			},
		},
		{
			bspName: "bsp-anthropic-apikey",
			exp: &filterapi.BackendAuth{
				AnthropicAPIKey: &filterapi.AnthropicAPIKeyAuth{Key: "thisisapikey"},
			},
		},
		{
			bspName: "openai-credentials",
			exp: &filterapi.BackendAuth{
				OpenAIAuth: &filterapi.OpenAIAuth{
					AccessToken:  "thisisopenaicredentials",
					Organization: "org-123",
					Project:      "proj_456",
				},
			},
		},
	} {
		t.Run(tc.bspName, func(t *testing.T) {
			bsp := &aigv1b1.BackendSecurityPolicy{}
			err := fakeClient.Get(t.Context(), client.ObjectKey{
				Name:      tc.bspName,
				Namespace: namespace,
			}, bsp)
			require.NoError(t, err)
			auth, err := c.bspToFilterAPIBackendAuth(t.Context(), bsp)
			require.NoError(t, err)
			require.Equal(t, tc.exp, auth)
		})
	}
}

func TestGatewayController_bspToFilterAPIBackendAuth_ErrorCases(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexes(t)
	kube := fake2.NewClientset()
	c := newTestGatewayController(fakeClient, kube, ctrl.Log, "envoy-gateway-system",
		"docker.io/envoyproxy/ai-gateway-extproc:latest", "info", false, nil, true)

	ctx := context.Background()
	namespace := "test-namespace"
	_, err := kube.CoreV1().Secrets(namespace).Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "wrong-key-secret", Namespace: namespace},
		Data:       map[string][]byte{"not-" + apiKeyInSecret: []byte("value")},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	tests := []struct {
		name          string
		bspName       string
		bsp           *aigv1b1.BackendSecurityPolicy
		expectedError string
	}{
		{
			name:    "api key type with missing secret",
			bspName: "api-key-bsp",
			bsp: &aigv1b1.BackendSecurityPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "api-key-bsp", Namespace: namespace},
				Spec: aigv1b1.BackendSecurityPolicySpec{
					Type: aigv1b1.BackendSecurityPolicyTypeAPIKey,
					APIKey: &aigv1b1.BackendSecurityPolicyAPIKey{
						SecretRef: &gwapiv1.SecretObjectReference{
							Name: "missing-secret",
						},
					},
				},
			},
			expectedError: "failed to get secret test-namespace/missing-secret",
		},
		{
			name:    "api key type with secret missing the key",
			bspName: "api-key-wrong-key-bsp",
			bsp: &aigv1b1.BackendSecurityPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "api-key-wrong-key-bsp", Namespace: namespace},
				Spec: aigv1b1.BackendSecurityPolicySpec{
					Type: aigv1b1.BackendSecurityPolicyTypeAPIKey,
					APIKey: &aigv1b1.BackendSecurityPolicyAPIKey{
						SecretRef: &gwapiv1.SecretObjectReference{
							Name: "wrong-key-secret",
						},
					},
				},
			},
			expectedError: "secret test-namespace/wrong-key-secret does not contain key apiKey",
		},
		{
			name:    "api key type with nil secretRef",
			bspName: "api-key-nil-ref-bsp",
			bsp: &aigv1b1.BackendSecurityPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "api-key-nil-ref-bsp", Namespace: namespace},
				Spec: aigv1b1.BackendSecurityPolicySpec{
					Type:   aigv1b1.BackendSecurityPolicyTypeAPIKey,
					APIKey: &aigv1b1.BackendSecurityPolicyAPIKey{},
				},
			},
			expectedError: "secretRef is not set for policy test-namespace/api-key-nil-ref-bsp",
		},
		{
			name:    "aws credentials with credentials file missing secret",
			bspName: "aws-creds-file-bsp",
			bsp: &aigv1b1.BackendSecurityPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "aws-creds-file-bsp", Namespace: namespace},
				Spec: aigv1b1.BackendSecurityPolicySpec{
					Type: aigv1b1.BackendSecurityPolicyTypeAWSCredentials,
					AWSCredentials: &aigv1b1.BackendSecurityPolicyAWSCredentials{
						Region: "us-west-2",
						CredentialsFile: &aigv1b1.AWSCredentialsFile{
							SecretRef: &gwapiv1.SecretObjectReference{
								Name: "missing-aws-secret",
							},
						},
					},
				},
			},
			expectedError: "failed to get secret test-namespace/missing-aws-secret",
		},
		{
			name:    "openai credentials with missing generated secret",
			bspName: "openai-bsp",
			bsp: &aigv1b1.BackendSecurityPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "openai-bsp", Namespace: namespace},
				Spec: aigv1b1.BackendSecurityPolicySpec{
					Type:              aigv1b1.BackendSecurityPolicyTypeOpenAICredentials,
					OpenAICredentials: &aigv1b1.BackendSecurityPolicyOpenAICredentials{},
				},
			},
			expectedError: "failed to get secret test-namespace/ai-eg-bsp-openai-bsp",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := c.bspToFilterAPIBackendAuth(ctx, tt.bsp)
			require.Error(t, err)
			require.Contains(t, err.Error(), tt.expectedError)
			require.Nil(t, result)
		})
	}
}

// TestGatewayController_bspToFilterAPIBackendAuth_CrossNamespaceSecret verifies that the static
// credential types read the Secret from secretRef.namespace, and only when a ReferenceGrant allows a
// cross-namespace reference. A same-named Secret with a different value always exists in the
// policy's namespace, so falling back to it would show up as the wrong credential.
func TestGatewayController_bspToFilterAPIBackendAuth_CrossNamespaceSecret(t *testing.T) {
	const (
		bspNamespace    = "app"
		secretNamespace = "shared-secrets"
		secretName      = "creds"
	)

	staticTypes := []struct {
		name    string
		dataKey string
		spec    func(ref *gwapiv1.SecretObjectReference) aigv1b1.BackendSecurityPolicySpec
		cred    func(auth *filterapi.BackendAuth) string
	}{
		{
			name:    "APIKey",
			dataKey: apiKeyInSecret,
			spec: func(ref *gwapiv1.SecretObjectReference) aigv1b1.BackendSecurityPolicySpec {
				return aigv1b1.BackendSecurityPolicySpec{
					Type:   aigv1b1.BackendSecurityPolicyTypeAPIKey,
					APIKey: &aigv1b1.BackendSecurityPolicyAPIKey{SecretRef: ref},
				}
			},
			cred: func(auth *filterapi.BackendAuth) string { return auth.APIKey.Key },
		},
		{
			name:    "AzureAPIKey",
			dataKey: apiKeyInSecret,
			spec: func(ref *gwapiv1.SecretObjectReference) aigv1b1.BackendSecurityPolicySpec {
				return aigv1b1.BackendSecurityPolicySpec{
					Type:        aigv1b1.BackendSecurityPolicyTypeAzureAPIKey,
					AzureAPIKey: &aigv1b1.BackendSecurityPolicyAzureAPIKey{SecretRef: ref},
				}
			},
			cred: func(auth *filterapi.BackendAuth) string { return auth.AzureAPIKey.Key },
		},
		{
			name:    "AnthropicAPIKey",
			dataKey: apiKeyInSecret,
			spec: func(ref *gwapiv1.SecretObjectReference) aigv1b1.BackendSecurityPolicySpec {
				return aigv1b1.BackendSecurityPolicySpec{
					Type:            aigv1b1.BackendSecurityPolicyTypeAnthropicAPIKey,
					AnthropicAPIKey: &aigv1b1.BackendSecurityPolicyAnthropicAPIKey{SecretRef: ref},
				}
			},
			cred: func(auth *filterapi.BackendAuth) string { return auth.AnthropicAPIKey.Key },
		},
		{
			name:    "AWSCredentialsFile",
			dataKey: rotators.AwsCredentialsKey,
			spec: func(ref *gwapiv1.SecretObjectReference) aigv1b1.BackendSecurityPolicySpec {
				return aigv1b1.BackendSecurityPolicySpec{
					Type: aigv1b1.BackendSecurityPolicyTypeAWSCredentials,
					AWSCredentials: &aigv1b1.BackendSecurityPolicyAWSCredentials{
						Region:          "us-east-1",
						CredentialsFile: &aigv1b1.AWSCredentialsFile{SecretRef: ref},
					},
				}
			},
			cred: func(auth *filterapi.BackendAuth) string { return auth.AWSAuth.CredentialFileLiteral },
		},
	}

	grant := func(fromKind, fromNamespace string) *gwapiv1b1.ReferenceGrant {
		return &gwapiv1b1.ReferenceGrant{
			ObjectMeta: metav1.ObjectMeta{Name: "allow", Namespace: secretNamespace},
			Spec: gwapiv1b1.ReferenceGrantSpec{
				From: []gwapiv1b1.ReferenceGrantFrom{{Group: aiServiceBackendGroup, Kind: gwapiv1b1.Kind(fromKind), Namespace: gwapiv1b1.Namespace(fromNamespace)}},
				To:   []gwapiv1b1.ReferenceGrantTo{{Group: secretGroup, Kind: secretKind}},
			},
		}
	}

	cases := []struct {
		name      string
		namespace *gwapiv1.Namespace
		grant     *gwapiv1b1.ReferenceGrant
		expCred   string // Empty means the reference must be rejected.
	}{
		{name: "namespace unset", expCred: "from-app"},
		{name: "same namespace set explicitly", namespace: ptr.To[gwapiv1.Namespace](bspNamespace), expCred: "from-app"},
		{name: "cross-namespace without ReferenceGrant", namespace: ptr.To[gwapiv1.Namespace](secretNamespace)},
		{name: "cross-namespace with ReferenceGrant", namespace: ptr.To[gwapiv1.Namespace](secretNamespace), grant: grant(backendSecurityPolicyKind, bspNamespace), expCred: "from-shared"},
		{name: "ReferenceGrant for another kind", namespace: ptr.To[gwapiv1.Namespace](secretNamespace), grant: grant(aiGatewayRouteKind, bspNamespace)},
		{name: "ReferenceGrant from another namespace", namespace: ptr.To[gwapiv1.Namespace](secretNamespace), grant: grant(backendSecurityPolicyKind, "other")},
	}

	for _, st := range staticTypes {
		t.Run(st.name, func(t *testing.T) {
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					fakeClient := requireNewFakeClientWithIndexes(t)
					kube := fake2.NewClientset()
					c := newTestGatewayController(fakeClient, kube, ctrl.Log, "envoy-gateway-system",
						"docker.io/envoyproxy/ai-gateway-extproc:latest", "info", false, nil, true)

					for ns, value := range map[string]string{bspNamespace: "from-app", secretNamespace: "from-shared"} {
						_, err := kube.CoreV1().Secrets(ns).Create(t.Context(), &corev1.Secret{
							ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: ns},
							StringData: map[string]string{st.dataKey: value},
						}, metav1.CreateOptions{})
						require.NoError(t, err)
					}
					if tc.grant != nil {
						require.NoError(t, fakeClient.Create(t.Context(), tc.grant.DeepCopy()))
					}
					kube.ClearActions()

					bsp := &aigv1b1.BackendSecurityPolicy{
						ObjectMeta: metav1.ObjectMeta{Name: "bsp", Namespace: bspNamespace},
						Spec:       st.spec(&gwapiv1.SecretObjectReference{Name: secretName, Namespace: tc.namespace}),
					}
					auth, err := c.bspToFilterAPIBackendAuth(t.Context(), bsp)
					if tc.expCred == "" {
						require.ErrorContains(t, err, "is not permitted")
						require.Nil(t, auth)
						require.Empty(t, kube.Actions(), "no Secret may be read before the ReferenceGrant check passes")
						return
					}
					require.NoError(t, err)
					require.Equal(t, tc.expCred, st.cred(auth))
				})
			}
		})
	}
}

func TestResolveCredentialOverride(t *testing.T) {
	truePtr := ptr.To(true)
	falsePtr := ptr.To(false)

	t.Run("nil override returns nil", func(t *testing.T) {
		result, err := resolveCredentialOverride(aigv1b1.BackendSecurityPolicyTypeAPIKey, nil, true)
		require.NoError(t, err)
		require.Nil(t, result)
	})

	t.Run("fromRequestHeaders default header for APIKey", func(t *testing.T) {
		result, err := resolveCredentialOverride(
			aigv1b1.BackendSecurityPolicyTypeAPIKey,
			&aigv1b1.BackendSecurityPolicyCredentialOverride{
				FromRequestHeaders: &aigv1b1.CredentialOverrideFromRequestHeaders{},
			},
			true,
		)
		require.NoError(t, err)
		require.Equal(t, "x-aigw-api-key", result.HeaderName)
		require.Equal(t, []string{"x-aigw-api-key"}, result.InputHeadersToRemove)
		require.True(t, result.FallbackToConfigured)
	})

	t.Run("fromRequestHeaders custom header name", func(t *testing.T) {
		result, err := resolveCredentialOverride(
			aigv1b1.BackendSecurityPolicyTypeAPIKey,
			&aigv1b1.BackendSecurityPolicyCredentialOverride{
				FromRequestHeaders: &aigv1b1.CredentialOverrideFromRequestHeaders{
					Header:               "X-My-Key",
					FallbackToConfigured: falsePtr,
				},
			},
			true,
		)
		require.NoError(t, err)
		require.Equal(t, "x-my-key", result.HeaderName, "header name should be lowercased")
		require.False(t, result.FallbackToConfigured)
	})

	t.Run("fromRequestHeaders default header for AnthropicAPIKey", func(t *testing.T) {
		result, err := resolveCredentialOverride(
			aigv1b1.BackendSecurityPolicyTypeAnthropicAPIKey,
			&aigv1b1.BackendSecurityPolicyCredentialOverride{
				FromRequestHeaders: &aigv1b1.CredentialOverrideFromRequestHeaders{},
			},
			true,
		)
		require.NoError(t, err)
		require.Equal(t, "x-aigw-anthropic-api-key", result.HeaderName)
	})

	t.Run("fromDynamicMetadata", func(t *testing.T) {
		result, err := resolveCredentialOverride(
			aigv1b1.BackendSecurityPolicyTypeAPIKey,
			&aigv1b1.BackendSecurityPolicyCredentialOverride{
				FromDynamicMetadata: &aigv1b1.CredentialOverrideFromDynamicMetadata{
					Namespace:            "envoy.filters.http.ext_authz",
					Key:                  "upstream_key",
					FallbackToConfigured: truePtr,
				},
			},
			true,
		)
		require.NoError(t, err)
		require.Equal(t, "envoy.filters.http.ext_authz", result.DynamicMetadataNamespace)
		require.Equal(t, "upstream_key", result.DynamicMetadataKey)
		require.True(t, result.FallbackToConfigured)
		require.Empty(t, result.InputHeadersToRemove, "dynamic metadata source has no strip header")
	})

	t.Run("fromDynamicMetadata default key for GCPCredentials", func(t *testing.T) {
		result, err := resolveCredentialOverride(
			aigv1b1.BackendSecurityPolicyTypeGCPCredentials,
			&aigv1b1.BackendSecurityPolicyCredentialOverride{
				FromDynamicMetadata: &aigv1b1.CredentialOverrideFromDynamicMetadata{
					Namespace: "my.filter",
				},
			},
			true,
		)
		require.NoError(t, err)
		require.Equal(t, "x-aigw-gcp-access-token", result.DynamicMetadataKey)
	})

	t.Run("fromRequestHeaders default header for OpenAICredentials", func(t *testing.T) {
		result, err := resolveCredentialOverride(
			aigv1b1.BackendSecurityPolicyTypeOpenAICredentials,
			&aigv1b1.BackendSecurityPolicyCredentialOverride{
				FromRequestHeaders: &aigv1b1.CredentialOverrideFromRequestHeaders{},
			},
			true,
		)
		require.NoError(t, err)
		require.Equal(t, "x-aigw-openai-access-token", result.HeaderName)
		require.Equal(t, []string{"x-aigw-openai-access-token"}, result.InputHeadersToRemove)
	})

	t.Run("fromRequestHeaders for AWSCredentials derives three headers from a prefix", func(t *testing.T) {
		result, err := resolveCredentialOverride(
			aigv1b1.BackendSecurityPolicyTypeAWSCredentials,
			&aigv1b1.BackendSecurityPolicyCredentialOverride{
				FromRequestHeaders: &aigv1b1.CredentialOverrideFromRequestHeaders{},
			},
			true,
		)
		require.NoError(t, err)
		// HeaderName is the prefix; backendauth derives the same three names.
		require.Equal(t, "x-aigw-aws-", result.HeaderName)
		require.Equal(t, []string{
			"x-aigw-aws-access-key-id",
			"x-aigw-aws-secret-access-key",
			"x-aigw-aws-session-token",
		}, result.InputHeadersToRemove)
	})

	t.Run("fromRequestHeaders for AWSCredentials honours a custom prefix", func(t *testing.T) {
		result, err := resolveCredentialOverride(
			aigv1b1.BackendSecurityPolicyTypeAWSCredentials,
			&aigv1b1.BackendSecurityPolicyCredentialOverride{
				FromRequestHeaders: &aigv1b1.CredentialOverrideFromRequestHeaders{Header: "X-Tenant-AWS-"},
			},
			true,
		)
		require.NoError(t, err)
		require.Equal(t, "x-tenant-aws-", result.HeaderName, "prefix is lowercased like any header name")
		require.Equal(t, []string{
			"x-tenant-aws-access-key-id",
			"x-tenant-aws-secret-access-key",
			"x-tenant-aws-session-token",
		}, result.InputHeadersToRemove)
	})

	t.Run("fromDynamicMetadata default key for AWSCredentials is not the header prefix", func(t *testing.T) {
		result, err := resolveCredentialOverride(
			aigv1b1.BackendSecurityPolicyTypeAWSCredentials,
			&aigv1b1.BackendSecurityPolicyCredentialOverride{
				FromDynamicMetadata: &aigv1b1.CredentialOverrideFromDynamicMetadata{Namespace: "my.filter"},
			},
			true,
		)
		require.NoError(t, err)
		// The metadata value is one struct holding all three inputs, so it is a key, not a prefix.
		require.Equal(t, "x-aigw-aws-credentials", result.DynamicMetadataKey)
		require.Empty(t, result.InputHeadersToRemove)
	})

	t.Run("fallbackToConfigured=true with no static credential returns error", func(t *testing.T) {
		_, err := resolveCredentialOverride(
			aigv1b1.BackendSecurityPolicyTypeAPIKey,
			&aigv1b1.BackendSecurityPolicyCredentialOverride{
				FromRequestHeaders: &aigv1b1.CredentialOverrideFromRequestHeaders{
					FallbackToConfigured: truePtr,
				},
			},
			false, // no static credential
		)
		require.Error(t, err)
		require.Contains(t, err.Error(), "fallbackToConfigured=true requires a static credential")
	})

	t.Run("fallbackToConfigured=false with no static credential is valid", func(t *testing.T) {
		result, err := resolveCredentialOverride(
			aigv1b1.BackendSecurityPolicyTypeAPIKey,
			&aigv1b1.BackendSecurityPolicyCredentialOverride{
				FromRequestHeaders: &aigv1b1.CredentialOverrideFromRequestHeaders{
					FallbackToConfigured: falsePtr,
				},
			},
			false,
		)
		require.NoError(t, err)
		require.NotNil(t, result)
		require.False(t, result.FallbackToConfigured)
	})
}

func TestGatewayController_bspToFilterAPIBackendAuth_WithOverride(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexes(t)
	kube := fake2.NewClientset()
	c := newTestGatewayController(fakeClient, kube, ctrl.Log, "envoy-gateway-system",
		"docker.io/envoyproxy/ai-gateway-extproc:latest", "info", false, nil, true)

	const namespace = "ns"

	require.NoError(t, fakeClient.Create(t.Context(), &aigv1b1.BackendSecurityPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "bsp-with-override", Namespace: namespace},
		Spec: aigv1b1.BackendSecurityPolicySpec{
			Type: aigv1b1.BackendSecurityPolicyTypeAPIKey,
			APIKey: &aigv1b1.BackendSecurityPolicyAPIKey{
				SecretRef: &gwapiv1.SecretObjectReference{Name: "api-key-secret"},
			},
			CredentialOverride: &aigv1b1.BackendSecurityPolicyCredentialOverride{
				FromRequestHeaders: &aigv1b1.CredentialOverrideFromRequestHeaders{},
			},
		},
	}))
	_, err := kube.CoreV1().Secrets(namespace).Create(t.Context(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "api-key-secret", Namespace: namespace},
		StringData: map[string]string{apiKeyInSecret: "thisisapikey"},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	bsp := &aigv1b1.BackendSecurityPolicy{}
	require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKey{Name: "bsp-with-override", Namespace: namespace}, bsp))

	auth, err := c.bspToFilterAPIBackendAuth(t.Context(), bsp)
	require.NoError(t, err)
	require.NotNil(t, auth.APIKey)
	require.Equal(t, "thisisapikey", auth.APIKey.Key)
	require.NotNil(t, auth.CredentialOverride)
	require.Equal(t, "x-aigw-api-key", auth.CredentialOverride.HeaderName)
	require.Equal(t, []string{"x-aigw-api-key"}, auth.CredentialOverride.InputHeadersToRemove)
	require.True(t, auth.CredentialOverride.FallbackToConfigured)
}

func TestStripCredentialOverrideInputHeaders(t *testing.T) {
	awsOverride := func() *filterapi.BackendAuth {
		return &filterapi.BackendAuth{
			AWSAuth: &filterapi.AWSAuth{Region: "us-east-1"},
			CredentialOverride: &filterapi.CredentialOverride{
				HeaderName: "x-aigw-aws-",
				InputHeadersToRemove: []string{
					"x-aigw-aws-access-key-id",
					"x-aigw-aws-secret-access-key",
					"x-aigw-aws-session-token",
				},
			},
		}
	}

	t.Run("AWS strips all three credential headers", func(t *testing.T) {
		b := &filterapi.Backend{Auth: awsOverride()}
		stripCredentialOverrideInputHeaders(b)
		require.NotNil(t, b.HeaderMutation)
		require.Equal(t, []string{
			"x-aigw-aws-access-key-id",
			"x-aigw-aws-secret-access-key",
			"x-aigw-aws-session-token",
		}, b.HeaderMutation.Remove)
	})

	t.Run("appends to an existing remove list rather than replacing it", func(t *testing.T) {
		b := &filterapi.Backend{
			Auth:           awsOverride(),
			HeaderMutation: &filterapi.HTTPHeaderMutation{Remove: []string{"x-user-supplied"}},
		}
		stripCredentialOverrideInputHeaders(b)
		require.Equal(t, []string{
			"x-user-supplied",
			"x-aigw-aws-access-key-id",
			"x-aigw-aws-secret-access-key",
			"x-aigw-aws-session-token",
		}, b.HeaderMutation.Remove)
	})

	t.Run("single-valued for non-AWS types", func(t *testing.T) {
		b := &filterapi.Backend{Auth: &filterapi.BackendAuth{
			APIKey: &filterapi.APIKeyAuth{Key: "static"},
			CredentialOverride: &filterapi.CredentialOverride{
				HeaderName:           "x-aigw-api-key",
				InputHeadersToRemove: []string{"x-aigw-api-key"},
			},
		}}
		stripCredentialOverrideInputHeaders(b)
		require.Equal(t, []string{"x-aigw-api-key"}, b.HeaderMutation.Remove)
	})

	t.Run("metadata source strips nothing", func(t *testing.T) {
		// Out-of-band credential: no header to remove, no HeaderMutation to materialize.
		b := &filterapi.Backend{Auth: &filterapi.BackendAuth{
			AWSAuth: &filterapi.AWSAuth{Region: "us-east-1"},
			CredentialOverride: &filterapi.CredentialOverride{
				DynamicMetadataNamespace: "envoy.filters.http.ext_authz",
				DynamicMetadataKey:       "x-aigw-aws-credentials",
			},
		}}
		stripCredentialOverrideInputHeaders(b)
		require.Nil(t, b.HeaderMutation)
	})

	t.Run("no auth and no override are no-ops", func(t *testing.T) {
		b := &filterapi.Backend{}
		stripCredentialOverrideInputHeaders(b)
		require.Nil(t, b.HeaderMutation)

		b = &filterapi.Backend{Auth: &filterapi.BackendAuth{APIKey: &filterapi.APIKeyAuth{Key: "static"}}}
		stripCredentialOverrideInputHeaders(b)
		require.Nil(t, b.HeaderMutation)
	})
}

func TestGatewayController_bspToFilterAPIBackendAuth_AWSWithOverride(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexes(t)
	kube := fake2.NewClientset()
	c := newTestGatewayController(fakeClient, kube, ctrl.Log, "envoy-gateway-system",
		"docker.io/envoyproxy/ai-gateway-extproc:latest", "info", false, nil, true)

	const namespace = "ns"

	// No credentialsFile and no OIDC: the extproc uses the default credential chain. This is the
	// IRSA shape, with no Secret for the controller to read, so it also covers fallbackToConfigured
	// defaulting to true without one.
	require.NoError(t, fakeClient.Create(t.Context(), &aigv1b1.BackendSecurityPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "aws-irsa-with-override", Namespace: namespace},
		Spec: aigv1b1.BackendSecurityPolicySpec{
			Type:           aigv1b1.BackendSecurityPolicyTypeAWSCredentials,
			AWSCredentials: &aigv1b1.BackendSecurityPolicyAWSCredentials{Region: "us-east-1"},
			CredentialOverride: &aigv1b1.BackendSecurityPolicyCredentialOverride{
				FromDynamicMetadata: &aigv1b1.CredentialOverrideFromDynamicMetadata{
					Namespace: "envoy.filters.http.ext_authz",
				},
			},
		},
	}))

	bsp := &aigv1b1.BackendSecurityPolicy{}
	require.NoError(t, fakeClient.Get(t.Context(),
		client.ObjectKey{Name: "aws-irsa-with-override", Namespace: namespace}, bsp))

	auth, err := c.bspToFilterAPIBackendAuth(t.Context(), bsp)
	require.NoError(t, err)
	require.NotNil(t, auth.AWSAuth)
	require.Equal(t, "us-east-1", auth.AWSAuth.Region)
	require.Empty(t, auth.AWSAuth.CredentialFileLiteral)
	// The AWS branch used to return before the override was projected.
	require.NotNil(t, auth.CredentialOverride)
	require.Equal(t, "envoy.filters.http.ext_authz", auth.CredentialOverride.DynamicMetadataNamespace)
	require.Equal(t, "x-aigw-aws-credentials", auth.CredentialOverride.DynamicMetadataKey)
	require.True(t, auth.CredentialOverride.FallbackToConfigured)
}

func TestGatewayController_GetSecretData_ErrorCases(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexes(t)
	c := newTestGatewayController(fakeClient, fake2.NewClientset(), ctrl.Log, "envoy-gateway-system",
		"docker.io/envoyproxy/ai-gateway-extproc:latest", "info", false, nil, true)

	ctx := context.Background()
	namespace := "test-namespace"

	// Test missing secret.
	result, err := c.getSecretData(ctx, namespace, "missing-secret", "test-key")
	require.Error(t, err)
	require.Contains(t, err.Error(), "secrets \"missing-secret\" not found")
	require.Empty(t, result)
}

// TestGatewayController_reconcileFilterConfigSecret_BailsOnContextCanceled pins that a cancelled
// context aborts the reconcile instead of publishing a filter config in which the backend has no
// credentials. Skipping the backend, as an unresolvable policy does, would look identical on the wire
// but silently strip auth from live traffic until something triggers another reconcile.
func TestGatewayController_reconcileFilterConfigSecret_BailsOnContextCanceled(t *testing.T) {
	const gwNamespace, configNamespace = "ns", "some-namespace"
	fakeClient := requireNewFakeClientWithIndexes(t)
	kube := fake2.NewClientset()
	// Fail only the credential read. Failing every Secret Get would also break the config-bundle
	// write and the reconcile would error regardless, which would make this test pass vacuously.
	kube.PrependReactor("get", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if get, ok := a.(k8stesting.GetAction); ok && get.GetName() == "api-key" {
			return true, nil, context.Canceled
		}
		return false, nil, nil
	})
	c := newTestGatewayController(fakeClient, kube, ctrl.Log, "envoy-gateway-system",
		"docker.io/envoyproxy/ai-gateway-extproc:latest", "info", false, nil, true)

	require.NoError(t, fakeClient.Create(t.Context(), &aigv1b1.AIServiceBackend{
		ObjectMeta: metav1.ObjectMeta{Name: "apple", Namespace: gwNamespace},
		Spec: aigv1b1.AIServiceBackendSpec{
			BackendRef: gwapiv1.BackendObjectReference{Name: "some-backend1", Namespace: ptr.To[gwapiv1.Namespace](gwNamespace)},
		},
	}))
	require.NoError(t, fakeClient.Create(t.Context(), &aigv1b1.BackendSecurityPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "bsp", Namespace: gwNamespace},
		Spec: aigv1b1.BackendSecurityPolicySpec{
			Type:   aigv1b1.BackendSecurityPolicyTypeAPIKey,
			APIKey: &aigv1b1.BackendSecurityPolicyAPIKey{SecretRef: &gwapiv1.SecretObjectReference{Name: "api-key"}},
			TargetRefs: []gwapiv1a2.LocalPolicyTargetReference{
				{Kind: "AIServiceBackend", Group: "aigateway.envoyproxy.io", Name: "apple"},
			},
		},
	}))

	routes := []aigv1b1.AIGatewayRoute{{
		ObjectMeta: metav1.ObjectMeta{Name: "route1", Namespace: gwNamespace},
		Spec: aigv1b1.AIGatewayRouteSpec{Rules: []aigv1b1.AIGatewayRouteRule{
			{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "apple"}}},
		}},
	}}

	_, err := c.reconcileFilterConfigSecret(t.Context(), "gw", gwNamespace, configNamespace, routes, nil, "uuid", nil, nil)
	require.ErrorIs(t, err, context.Canceled)

	_, getErr := kube.CoreV1().Secrets(configNamespace).Get(t.Context(),
		FilterConfigBundleIndexSecretName("gw", gwNamespace), metav1.GetOptions{})
	require.Error(t, getErr, "no filter config may be published when the credential could not be read")
}

// TestGatewayController_reconcileFilterConfigSecret_BailsOnContextDeadlineReadingBackend is the same
// invariant one step earlier: an interrupted read of the AIServiceBackend must not publish a config
// with that backend silently missing. Reads of AIServiceBackend go through the cached client, so this
// is the rare unsynced-informer case rather than a network call, hence the interceptor.
func TestGatewayController_reconcileFilterConfigSecret_BailsOnContextDeadlineReadingBackend(t *testing.T) {
	const gwNamespace, configNamespace = "ns", "some-namespace"
	inner, ok := requireNewFakeClientWithIndexes(t).(client.WithWatch)
	require.True(t, ok)
	fakeClient := interceptor.NewClient(inner, interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, isBackend := obj.(*aigv1b1.AIServiceBackend); isBackend {
				return context.DeadlineExceeded
			}
			return cl.Get(ctx, key, obj, opts...)
		},
	})
	kube := fake2.NewClientset()
	c := newTestGatewayController(fakeClient, kube, ctrl.Log, "envoy-gateway-system",
		"docker.io/envoyproxy/ai-gateway-extproc:latest", "info", false, nil, true)

	require.NoError(t, inner.Create(t.Context(), &aigv1b1.AIServiceBackend{
		ObjectMeta: metav1.ObjectMeta{Name: "apple", Namespace: gwNamespace},
		Spec: aigv1b1.AIServiceBackendSpec{
			BackendRef: gwapiv1.BackendObjectReference{Name: "some-backend1", Namespace: ptr.To[gwapiv1.Namespace](gwNamespace)},
		},
	}))

	routes := []aigv1b1.AIGatewayRoute{{
		ObjectMeta: metav1.ObjectMeta{Name: "route1", Namespace: gwNamespace},
		Spec: aigv1b1.AIGatewayRouteSpec{Rules: []aigv1b1.AIGatewayRouteRule{
			{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "apple"}}},
		}},
	}}

	_, err := c.reconcileFilterConfigSecret(t.Context(), "gw", gwNamespace, configNamespace, routes, nil, "uuid", nil, nil)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	_, getErr := kube.CoreV1().Secrets(configNamespace).Get(t.Context(),
		FilterConfigBundleIndexSecretName("gw", gwNamespace), metav1.GetOptions{})
	require.Error(t, getErr, "no filter config may be published when the backend could not be read")
}

// TestGatewayController_reconcileFilterConfigSecret_BailsOnContextCanceledListingReferenceGrants is
// the same invariant for the ReferenceGrant lookup that guards a cross-namespace credential Secret.
func TestGatewayController_reconcileFilterConfigSecret_BailsOnContextCanceledListingReferenceGrants(t *testing.T) {
	const gwNamespace, configNamespace = "ns", "some-namespace"
	inner, ok := requireNewFakeClientWithIndexes(t).(client.WithWatch)
	require.True(t, ok)
	fakeClient := interceptor.NewClient(inner, interceptor.Funcs{
		List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, isGrantList := list.(*gwapiv1b1.ReferenceGrantList); isGrantList {
				return context.Canceled
			}
			return cl.List(ctx, list, opts...)
		},
	})
	kube := fake2.NewClientset()
	c := newTestGatewayController(fakeClient, kube, ctrl.Log, "envoy-gateway-system",
		"docker.io/envoyproxy/ai-gateway-extproc:latest", "info", false, nil, true)

	require.NoError(t, inner.Create(t.Context(), &aigv1b1.AIServiceBackend{
		ObjectMeta: metav1.ObjectMeta{Name: "apple", Namespace: gwNamespace},
		Spec: aigv1b1.AIServiceBackendSpec{
			BackendRef: gwapiv1.BackendObjectReference{Name: "some-backend1", Namespace: ptr.To[gwapiv1.Namespace](gwNamespace)},
		},
	}))
	require.NoError(t, inner.Create(t.Context(), &aigv1b1.BackendSecurityPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "bsp", Namespace: gwNamespace},
		Spec: aigv1b1.BackendSecurityPolicySpec{
			Type: aigv1b1.BackendSecurityPolicyTypeAPIKey,
			APIKey: &aigv1b1.BackendSecurityPolicyAPIKey{SecretRef: &gwapiv1.SecretObjectReference{
				Name: "api-key", Namespace: ptr.To[gwapiv1.Namespace]("secret-ns"),
			}},
			TargetRefs: []gwapiv1a2.LocalPolicyTargetReference{
				{Kind: "AIServiceBackend", Group: "aigateway.envoyproxy.io", Name: "apple"},
			},
		},
	}))

	routes := []aigv1b1.AIGatewayRoute{{
		ObjectMeta: metav1.ObjectMeta{Name: "route1", Namespace: gwNamespace},
		Spec: aigv1b1.AIGatewayRouteSpec{Rules: []aigv1b1.AIGatewayRouteRule{
			{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "apple"}}},
		}},
	}}

	_, err := c.reconcileFilterConfigSecret(t.Context(), "gw", gwNamespace, configNamespace, routes, nil, "uuid", nil, nil)
	require.ErrorIs(t, err, context.Canceled)

	_, getErr := kube.CoreV1().Secrets(configNamespace).Get(t.Context(),
		FilterConfigBundleIndexSecretName("gw", gwNamespace), metav1.GetOptions{})
	require.Error(t, getErr, "no filter config may be published when the ReferenceGrant check was interrupted")
}

func TestGatewayController_annotateGatewayPods(t *testing.T) {
	egNamespace := "envoy-gateway-system"
	gwName, gwNamepsace := "gw", "ns"
	labels := map[string]string{
		egOwningGatewayNameLabel:      gwName,
		egOwningGatewayNamespaceLabel: gwNamepsace,
	}

	fakeClient := requireNewFakeClientWithIndexes(t)
	kube := fake2.NewClientset()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zap.Options{Development: true, Level: zapcore.DebugLevel})))
	const v2Container = "ai-gateway-extproc:v2"
	const logLevel = "info"
	c := newTestGatewayController(fakeClient, kube, ctrl.Log, "envoy-gateway-system",
		v2Container, logLevel, false, nil, true)
	t.Run("pod with extproc", func(t *testing.T) {
		pod, err := kube.CoreV1().Pods(egNamespace).Create(t.Context(), &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod1",
				Namespace: egNamespace,
				Labels:    labels,
			},
			Spec: corev1.PodSpec{InitContainers: []corev1.Container{
				{Name: extProcContainerName, Image: c.image},
			}},
		}, metav1.CreateOptions{})
		require.NoError(t, err)
		hasEffectiveRoute := true
		result, err := c.annotateGatewayPods(t.Context(), []corev1.Pod{*pod}, nil, nil, "some-uuid", hasEffectiveRoute, false, c.image, "")
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{}, result)

		annotated, err := kube.CoreV1().Pods(egNamespace).Get(t.Context(), "pod1", metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, "some-uuid", annotated.Annotations[aigatewayUUIDAnnotationKey])

		// We also need to create a parent deployment for the pod.
		deployment, err := kube.AppsV1().Deployments(egNamespace).Create(t.Context(), &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "foo-dep",
				Namespace: egNamespace,
				Labels:    labels,
			},
			Spec: appsv1.DeploymentSpec{
				Replicas: ptr.To(int32(1)),
				Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{}},
			},
			Status: appsv1.DeploymentStatus{
				ObservedGeneration: 1,
				UpdatedReplicas:    1,
				ReadyReplicas:      1,
				AvailableReplicas:  1,
			},
		}, metav1.CreateOptions{})
		require.NoError(t, err)

		// Since it has already a sidecar container, passing the hasEffectiveRoute=false should result in adding an annotation to the deployment.
		hasEffectiveRoute = false
		result, err = c.annotateGatewayPods(t.Context(), []corev1.Pod{*pod}, []appsv1.Deployment{*deployment}, nil, "another-uuid", hasEffectiveRoute, false, c.image, "")
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{}, result)

		// Check the deployment's pod template has the annotation.
		deployment, err = kube.AppsV1().Deployments(egNamespace).Get(t.Context(), "foo-dep", metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, "another-uuid", deployment.Spec.Template.Annotations[aigatewayUUIDAnnotationKey])
	})

	t.Run("pod without extproc", func(t *testing.T) {
		pod, err := kube.CoreV1().Pods(egNamespace).Create(t.Context(), &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod2",
				Namespace: egNamespace,
				Labels:    labels,
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "foo"}}},
		}, metav1.CreateOptions{})
		require.NoError(t, err)

		// We also need to create a parent deployment for the pod.
		deployment, err := kube.AppsV1().Deployments(egNamespace).Create(t.Context(), &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "deployment1",
				Namespace: egNamespace,
				Labels:    labels,
			},
			Spec: appsv1.DeploymentSpec{
				Replicas: ptr.To(int32(1)),
				Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{}},
			},
			Status: appsv1.DeploymentStatus{
				ObservedGeneration: 1,
				UpdatedReplicas:    1,
				ReadyReplicas:      1,
				AvailableReplicas:  1,
			},
		}, metav1.CreateOptions{})
		require.NoError(t, err)

		// When there's no effective route, this should not add the annotation to the deployment.
		hasEffectiveRoute := false
		result, err := c.annotateGatewayPods(t.Context(), []corev1.Pod{*pod}, []appsv1.Deployment{*deployment}, nil, "some-uuid", hasEffectiveRoute, false, c.image, "")
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{}, result)
		deployment, err = kube.AppsV1().Deployments(egNamespace).Get(t.Context(), "deployment1", metav1.GetOptions{})
		require.NoError(t, err)
		_, exists := deployment.Spec.Template.Annotations[aigatewayUUIDAnnotationKey]
		require.False(t, exists)

		// When there's an effective route, this should add the annotation to the deployment.
		hasEffectiveRoute = true
		result, err = c.annotateGatewayPods(t.Context(), []corev1.Pod{*pod}, []appsv1.Deployment{*deployment}, nil, "some-uuid", hasEffectiveRoute, false, c.image, "")
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{}, result)

		// Check the deployment's pod template has the annotation.
		deployment, err = kube.AppsV1().Deployments(egNamespace).Get(t.Context(), "deployment1", metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, "some-uuid", deployment.Spec.Template.Annotations[aigatewayUUIDAnnotationKey])
	})

	t.Run("pod with extproc but old version", func(t *testing.T) {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod3",
				Namespace: egNamespace,
				Labels:    labels,
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{
				// The old v1 container image is used here to simulate the pod without extproc.
				{Name: extProcContainerName, Image: "ai-gateway-extproc:v1"},
			}},
		}
		_, err := kube.CoreV1().Pods(egNamespace).Create(t.Context(), pod, metav1.CreateOptions{})
		require.NoError(t, err)

		// We also need to create a parent deployment for the pod.
		deployment, err := kube.AppsV1().Deployments(egNamespace).Create(t.Context(), &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "deployment2",
				Namespace: egNamespace,
				Labels:    labels,
			},
			Spec: appsv1.DeploymentSpec{
				Replicas: ptr.To(int32(1)),
				Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{}},
			},
			Status: appsv1.DeploymentStatus{
				ObservedGeneration: 1,
				UpdatedReplicas:    1,
				ReadyReplicas:      1,
				AvailableReplicas:  1,
			},
		}, metav1.CreateOptions{})
		require.NoError(t, err)

		result, err := c.annotateGatewayPods(t.Context(), []corev1.Pod{*pod}, []appsv1.Deployment{*deployment}, nil, "some-uuid", true, false, c.image, "")
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{}, result)

		// Check the deployment's pod template has the annotation.
		deployment, err = kube.AppsV1().Deployments(egNamespace).Get(t.Context(), "deployment2", metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, "some-uuid", deployment.Spec.Template.Annotations[aigatewayUUIDAnnotationKey])

		// Simulate the pod's container image is updated to the new version.
		pod.Spec.Containers[0].Image = v2Container
		pod, err = kube.CoreV1().Pods(egNamespace).Update(t.Context(), pod, metav1.UpdateOptions{})
		require.NoError(t, err)

		// Call annotateGatewayPods again but the deployment's pod template should not be updated again.
		result, err = c.annotateGatewayPods(t.Context(), []corev1.Pod{*pod}, []appsv1.Deployment{*deployment}, nil, "some-uuid", true, false, c.image, "")
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{}, result)

		deployment, err = kube.AppsV1().Deployments(egNamespace).Get(t.Context(), "deployment2", metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, "some-uuid", deployment.Spec.Template.Annotations[aigatewayUUIDAnnotationKey])
	})

	t.Run("pod with extproc but different log level", func(t *testing.T) {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod4",
				Namespace: egNamespace,
				Labels:    labels,
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{
				// The old v1 container image is used here to simulate the pod without extproc.
				{Name: extProcContainerName, Image: v2Container, Args: []string{"-log-level", "debug"}},
			}},
		}
		_, err := kube.CoreV1().Pods(egNamespace).Create(t.Context(), pod, metav1.CreateOptions{})
		require.NoError(t, err)

		// We also need to create a parent deployment for the pod.
		deployment, err := kube.AppsV1().Deployments(egNamespace).Create(t.Context(), &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "deployment3",
				Namespace: egNamespace,
				Labels:    labels,
			},
			Spec: appsv1.DeploymentSpec{
				Replicas: ptr.To(int32(1)),
				Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{}},
			},
			Status: appsv1.DeploymentStatus{
				ObservedGeneration: 1,
				UpdatedReplicas:    1,
				ReadyReplicas:      1,
				AvailableReplicas:  1,
			},
		}, metav1.CreateOptions{})
		require.NoError(t, err)

		result, err := c.annotateGatewayPods(t.Context(), []corev1.Pod{*pod}, []appsv1.Deployment{*deployment}, nil, "some-uuid", true, false, c.image, "")
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{}, result)

		// Check the deployment's pod template has the annotation.
		deployment, err = kube.AppsV1().Deployments(egNamespace).Get(t.Context(), "deployment3", metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, "some-uuid", deployment.Spec.Template.Annotations[aigatewayUUIDAnnotationKey])

		// Simulate the pod's container args is updated to the new log level.
		pod.Spec.Containers[0].Args = []string{"-log-level", logLevel}
		pod, err = kube.CoreV1().Pods(egNamespace).Update(t.Context(), pod, metav1.UpdateOptions{})
		require.NoError(t, err)

		// Call annotateGatewayPods again but the deployment's pod template should not be updated again.
		result, err = c.annotateGatewayPods(t.Context(), []corev1.Pod{*pod}, []appsv1.Deployment{*deployment}, nil, "some-uuid", true, false, c.image, "")
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{}, result)

		deployment, err = kube.AppsV1().Deployments(egNamespace).Get(t.Context(), "deployment3", metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, "some-uuid", deployment.Spec.Template.Annotations[aigatewayUUIDAnnotationKey])
	})

	t.Run("pod with extproc but missing mcpAddr", func(t *testing.T) {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod5",
				Namespace: egNamespace,
				Labels:    labels,
			},
			Spec: corev1.PodSpec{InitContainers: []corev1.Container{
				{Name: extProcContainerName, Image: v2Container, Args: []string{"-logLevel", logLevel, "-adminPort", "1064"}},
			}},
		}
		_, err := kube.CoreV1().Pods(egNamespace).Create(t.Context(), pod, metav1.CreateOptions{})
		require.NoError(t, err)

		deployment, err := kube.AppsV1().Deployments(egNamespace).Create(t.Context(), &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "deployment4",
				Namespace: egNamespace,
				Labels:    labels,
			},
			Spec: appsv1.DeploymentSpec{
				Replicas: ptr.To(int32(1)),
				Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{}},
			},
			Status: appsv1.DeploymentStatus{
				ObservedGeneration: 1,
				UpdatedReplicas:    1,
				ReadyReplicas:      1,
				AvailableReplicas:  1,
			},
		}, metav1.CreateOptions{})
		require.NoError(t, err)

		// Call with needMCP=true - should trigger rollout due to missing -mcpAddr
		result, err := c.annotateGatewayPods(t.Context(), []corev1.Pod{*pod}, []appsv1.Deployment{*deployment}, nil, "some-uuid", true, true, c.image, "")
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{}, result)

		// Check the deployment's pod template has the annotation (rollout triggered).
		deployment, err = kube.AppsV1().Deployments(egNamespace).Get(t.Context(), "deployment4", metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, "some-uuid", deployment.Spec.Template.Annotations[aigatewayUUIDAnnotationKey])

		// Simulate new pod created after rollout with -mcpAddr present
		pod.Spec.InitContainers[0].Args = []string{"-logLevel", logLevel, "-mcpAddr", internalapi.MCPProxyAddr, "-adminPort", "1064"}
		pod, err = kube.CoreV1().Pods(egNamespace).Update(t.Context(), pod, metav1.UpdateOptions{})
		require.NoError(t, err)

		// Call annotateGatewayPods again - should NOT trigger another rollout
		result, err = c.annotateGatewayPods(t.Context(), []corev1.Pod{*pod}, []appsv1.Deployment{*deployment}, nil, "another-uuid", true, true, c.image, "")
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{}, result)

		// Deployment annotation should remain unchanged (no new rollout)
		deployment, err = kube.AppsV1().Deployments(egNamespace).Get(t.Context(), "deployment4", metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, "some-uuid", deployment.Spec.Template.Annotations[aigatewayUUIDAnnotationKey])
	})

	t.Run("deployment rollout in progress should requeue", func(t *testing.T) {
		// Create pod with sidecar
		podWithSidecar := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod-with-sidecar",
				Namespace: egNamespace,
				Labels:    labels,
			},
			Spec: corev1.PodSpec{InitContainers: []corev1.Container{
				{Name: extProcContainerName, Image: v2Container, Args: []string{"-logLevel", logLevel}},
			}},
		}
		_, err := kube.CoreV1().Pods(egNamespace).Create(t.Context(), podWithSidecar, metav1.CreateOptions{})
		require.NoError(t, err)

		// Create pod without sidecar
		podWithoutSidecar := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod-without-sidecar",
				Namespace: egNamespace,
				Labels:    labels,
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "envoy"}}},
		}
		_, err = kube.CoreV1().Pods(egNamespace).Create(t.Context(), podWithoutSidecar, metav1.CreateOptions{})
		require.NoError(t, err)

		deployment, err := kube.AppsV1().Deployments(egNamespace).Create(t.Context(), &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "deployment-inconsistent",
				Namespace: egNamespace,
				Labels:    labels,
			},
			Spec: appsv1.DeploymentSpec{
				Replicas: ptr.To(int32(1)),
				Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{}},
			},
			Status: appsv1.DeploymentStatus{
				ObservedGeneration: 1,
				UpdatedReplicas:    1,
				ReadyReplicas:      1,
				AvailableReplicas:  1,
			},
		}, metav1.CreateOptions{})
		require.NoError(t, err)
		// Simulate rollout in progress.
		deployment.Generation = 2
		deployment.Status.ObservedGeneration = 1

		// Call with rollout in progress - should requeue.
		result, err := c.annotateGatewayPods(t.Context(),
			[]corev1.Pod{*podWithSidecar, *podWithoutSidecar},
			[]appsv1.Deployment{*deployment},
			nil,
			"some-uuid",
			true,
			false,
			c.image, "")
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{RequeueAfter: 5 * time.Second}, result)

		// Deployment should NOT be updated during inconsistent state
		deployment, err = kube.AppsV1().Deployments(egNamespace).Get(t.Context(), "deployment-inconsistent", metav1.GetOptions{})
		require.NoError(t, err)
		_, exists := deployment.Spec.Template.Annotations[aigatewayUUIDAnnotationKey]
		require.False(t, exists, "deployment should not be updated when pods are inconsistent")
	})

	t.Run("inconsistent pods without rollout should force rollout", func(t *testing.T) {
		podWithSidecar := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod-with-sidecar-force",
				Namespace: egNamespace,
				Labels:    labels,
			},
			Spec: corev1.PodSpec{InitContainers: []corev1.Container{
				{Name: extProcContainerName, Image: v2Container, Args: []string{"-logLevel", logLevel}},
			}},
		}
		_, err := kube.CoreV1().Pods(egNamespace).Create(t.Context(), podWithSidecar, metav1.CreateOptions{})
		require.NoError(t, err)

		podWithoutSidecar := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod-without-sidecar-force",
				Namespace: egNamespace,
				Labels:    labels,
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "envoy"}}},
		}
		_, err = kube.CoreV1().Pods(egNamespace).Create(t.Context(), podWithoutSidecar, metav1.CreateOptions{})
		require.NoError(t, err)

		deployment, err := kube.AppsV1().Deployments(egNamespace).Create(t.Context(), &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "deployment-force-rollout",
				Namespace: egNamespace,
				Labels:    labels,
			},
			Spec: appsv1.DeploymentSpec{
				Replicas: ptr.To(int32(1)),
				Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{}},
			},
			Status: appsv1.DeploymentStatus{
				ObservedGeneration: 1,
				UpdatedReplicas:    1,
				ReadyReplicas:      1,
				AvailableReplicas:  1,
			},
		}, metav1.CreateOptions{})
		require.NoError(t, err)

		result, err := c.annotateGatewayPods(t.Context(),
			[]corev1.Pod{*podWithSidecar, *podWithoutSidecar},
			[]appsv1.Deployment{*deployment},
			nil,
			"force-rollout-uuid",
			true,
			false,
			c.image, "")
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{}, result)

		deployment, err = kube.AppsV1().Deployments(egNamespace).Get(t.Context(), "deployment-force-rollout", metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, "force-rollout-uuid", deployment.Spec.Template.Annotations[aigatewayUUIDAnnotationKey])
	})

	t.Run("terminating pods are ignored for consistency and annotation", func(t *testing.T) {
		now := metav1.Now()
		terminatingPodWithSidecar := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "pod-terminating-sidecar",
				Namespace:         egNamespace,
				Labels:            labels,
				DeletionTimestamp: &now,
			},
			Spec: corev1.PodSpec{InitContainers: []corev1.Container{
				{Name: extProcContainerName, Image: v2Container, Args: []string{"-logLevel", logLevel}},
			}},
		}
		_, err := kube.CoreV1().Pods(egNamespace).Create(t.Context(), terminatingPodWithSidecar, metav1.CreateOptions{})
		require.NoError(t, err)

		activePodWithoutSidecar := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod-active-without-sidecar",
				Namespace: egNamespace,
				Labels:    labels,
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "envoy"}}},
		}
		_, err = kube.CoreV1().Pods(egNamespace).Create(t.Context(), activePodWithoutSidecar, metav1.CreateOptions{})
		require.NoError(t, err)

		deployment, err := kube.AppsV1().Deployments(egNamespace).Create(t.Context(), &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "deployment-ignore-terminating",
				Namespace: egNamespace,
				Labels:    labels,
			},
			Spec: appsv1.DeploymentSpec{
				Replicas: ptr.To(int32(1)),
				Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{}},
			},
			Status: appsv1.DeploymentStatus{
				ObservedGeneration: 1,
				UpdatedReplicas:    1,
				ReadyReplicas:      1,
				AvailableReplicas:  1,
			},
		}, metav1.CreateOptions{})
		require.NoError(t, err)

		// Since terminating pod is ignored, active pods are consistent (without sidecar),
		// so no forced rollout should happen when there are no effective routes.
		result, err := c.annotateGatewayPods(t.Context(),
			[]corev1.Pod{*terminatingPodWithSidecar, *activePodWithoutSidecar},
			[]appsv1.Deployment{*deployment},
			nil,
			"ignore-terminating-uuid",
			false,
			false,
			c.image, "")
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{}, result)

		// Terminating pod should not be patched.
		terminatingPodWithSidecar, err = kube.CoreV1().Pods(egNamespace).Get(t.Context(), "pod-terminating-sidecar", metav1.GetOptions{})
		require.NoError(t, err)
		_, exists := terminatingPodWithSidecar.Annotations[aigatewayUUIDAnnotationKey]
		require.False(t, exists)

		// Deployment should not roll out in this case.
		deployment, err = kube.AppsV1().Deployments(egNamespace).Get(t.Context(), "deployment-ignore-terminating", metav1.GetOptions{})
		require.NoError(t, err)
		_, exists = deployment.Spec.Template.Annotations[aigatewayUUIDAnnotationKey]
		require.False(t, exists)
	})

	t.Run("rollout in progress checks deployment status", func(t *testing.T) {
		tests := []struct {
			name        string
			deployments []appsv1.Deployment
			expected    bool
		}{
			{
				name: "observed generation behind generation requeues",
				deployments: []appsv1.Deployment{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "dep", Generation: 2},
						Spec:       appsv1.DeploymentSpec{Replicas: ptr.To(int32(1))},
						Status: appsv1.DeploymentStatus{
							ObservedGeneration: 1,
							UpdatedReplicas:    1,
							ReadyReplicas:      1,
							AvailableReplicas:  1,
						},
					},
				},
				expected: true,
			},
			{
				name: "old-template pods still present requeues",
				deployments: []appsv1.Deployment{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "dep", Generation: 1},
						Spec:       appsv1.DeploymentSpec{Replicas: ptr.To(int32(2))},
						Status: appsv1.DeploymentStatus{
							ObservedGeneration: 1,
							Replicas:           3,
							UpdatedReplicas:    2,
							ReadyReplicas:      3,
							AvailableReplicas:  3,
						},
					},
				},
				expected: true,
			},
			{
				name: "fully ready deployment does not requeue",
				deployments: []appsv1.Deployment{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "dep", Generation: 1},
						Spec:       appsv1.DeploymentSpec{Replicas: ptr.To(int32(2))},
						Status: appsv1.DeploymentStatus{
							ObservedGeneration: 1,
							UpdatedReplicas:    2,
							ReadyReplicas:      2,
							AvailableReplicas:  2,
						},
					},
				},
				expected: false,
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				got := isRolloutInProgress(tt.deployments, nil)
				require.Equal(t, tt.expected, got)
			})
		}
	})
}

// TestGatewayController_checkPodHasSideCar exercises both the init-container
// (extProcAsSideCar=true) and the regular-container (extProcAsSideCar=false)
// branches of checkPodHasSideCar, plus the logLevel mismatch, missing -mcpAddr,
// and GatewayConfig-resolved image signals.
func TestGatewayController_checkPodHasSideCar(t *testing.T) {
	egNamespace := "envoy-gateway-system"
	fakeClient := requireNewFakeClientWithIndexes(t)
	kube := fake2.NewClientset()

	const image = "docker.io/envoyproxy/ai-gateway-extproc:latest"
	const logLevel = "info"

	extProcContainer := func(args ...string) corev1.Container {
		return corev1.Container{Name: extProcContainerName, Image: image, Args: args}
	}

	t.Run("sidecar mode: matches", func(t *testing.T) {
		c := newTestGatewayController(fakeClient, kube, ctrl.Log, egNamespace, image, logLevel, false, nil, true)
		pod := &corev1.Pod{
			Spec: corev1.PodSpec{InitContainers: []corev1.Container{extProcContainer("-logLevel", logLevel)}},
		}
		hasSideCar := c.checkPodHasSideCar(pod, false, c.image)
		require.True(t, hasSideCar)
	})

	t.Run("sidecar mode: logLevel mismatch triggers rollout", func(t *testing.T) {
		c := newTestGatewayController(fakeClient, kube, ctrl.Log, egNamespace, image, logLevel, false, nil, true)
		pod := &corev1.Pod{Spec: corev1.PodSpec{InitContainers: []corev1.Container{extProcContainer("-logLevel", "debug")}}}
		hasSideCar := c.checkPodHasSideCar(pod, false, c.image)
		require.False(t, hasSideCar, "logLevel mismatch must clear hasSideCar")
	})

	t.Run("sidecar mode: uses GatewayConfig resolved image", func(t *testing.T) {
		c := newTestGatewayController(fakeClient, kube, ctrl.Log, egNamespace, image, logLevel, false, nil, true)
		input := extProcContainerInput{gatewayConfig: testGatewayConfig}
		desiredImage := c.extProcImage(input)
		pod := &corev1.Pod{Spec: corev1.PodSpec{InitContainers: []corev1.Container{
			{Name: extProcContainerName, Image: desiredImage, Args: []string{"-logLevel", logLevel}},
		}}}
		hasSideCar := c.checkPodHasSideCar(pod, false, desiredImage)
		require.True(t, hasSideCar)

		hasSideCar = c.checkPodHasSideCar(pod, false, image)
		require.False(t, hasSideCar, "global image must not be used when GatewayConfig resolves a different image")
	})

	t.Run("container mode: matches", func(t *testing.T) {
		c := newTestGatewayController(fakeClient, kube, ctrl.Log, egNamespace, image, logLevel, false, nil, false)
		pod := &corev1.Pod{
			Spec: corev1.PodSpec{Containers: []corev1.Container{extProcContainer("-logLevel", logLevel)}},
		}
		hasSideCar := c.checkPodHasSideCar(pod, false, c.image)
		require.True(t, hasSideCar)
	})

	t.Run("container mode: needMCP without -mcpAddr triggers rollout", func(t *testing.T) {
		c := newTestGatewayController(fakeClient, kube, ctrl.Log, egNamespace, image, logLevel, false, nil, false)
		pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{extProcContainer("-logLevel", logLevel)}}}
		hasSideCar := c.checkPodHasSideCar(pod, true, c.image)
		require.False(t, hasSideCar, "missing -mcpAddr when MCP is needed must trigger rollout")
	})

	t.Run("container mode: needMCP with -mcpAddr keeps sidecar", func(t *testing.T) {
		c := newTestGatewayController(fakeClient, kube, ctrl.Log, egNamespace, image, logLevel, false, nil, false)
		pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{
			extProcContainer("-logLevel", logLevel, "-mcpAddr", internalapi.MCPProxyAddr),
		}}}
		hasSideCar := c.checkPodHasSideCar(pod, true, c.image)
		require.True(t, hasSideCar, "with the desired -mcpAddr the sidecar is up to date")
	})

	// Pods created before the MCP proxy was bound to loopback listen on every interface. They must
	// be rolled, otherwise the proxy stays reachable from other pods until something else restarts them.
	t.Run("container mode: needMCP with all-interfaces -mcpAddr triggers rollout", func(t *testing.T) {
		c := newTestGatewayController(fakeClient, kube, ctrl.Log, egNamespace, image, logLevel, false, nil, false)
		pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{
			extProcContainer("-logLevel", logLevel, "-mcpAddr", ":9856"),
		}}}
		hasSideCar := c.checkPodHasSideCar(pod, true, c.image)
		require.False(t, hasSideCar, "a non-loopback -mcpAddr must trigger rollout")
	})

	t.Run("sidecar mode: needMCP with all-interfaces -mcpAddr triggers rollout", func(t *testing.T) {
		c := newTestGatewayController(fakeClient, kube, ctrl.Log, egNamespace, image, logLevel, false, nil, true)
		pod := &corev1.Pod{Spec: corev1.PodSpec{InitContainers: []corev1.Container{
			extProcContainer("-logLevel", logLevel, "-mcpAddr", ":9856"),
		}}}
		hasSideCar := c.checkPodHasSideCar(pod, true, c.image)
		require.False(t, hasSideCar, "a non-loopback -mcpAddr must trigger rollout")

		pod.Spec.InitContainers[0].Args = []string{"-logLevel", logLevel, "-mcpAddr", internalapi.MCPProxyAddr}
		hasSideCar = c.checkPodHasSideCar(pod, true, c.image)
		require.True(t, hasSideCar, "with the desired -mcpAddr the sidecar is up to date")
	})

	t.Run("container mode: logLevel mismatch triggers rollout", func(t *testing.T) {
		c := newTestGatewayController(fakeClient, kube, ctrl.Log, egNamespace, image, logLevel, false, nil, false)
		pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{extProcContainer("-logLevel", "debug")}}}
		hasSideCar := c.checkPodHasSideCar(pod, false, c.image)
		require.False(t, hasSideCar, "logLevel mismatch must clear hasSideCar")
	})
}

func TestGatewayController_checkPodHasBundleSlots(t *testing.T) {
	const image = "docker.io/envoyproxy/ai-gateway-extproc:latest"
	for _, tc := range []struct {
		name               string
		maxSlots           int
		podSlots           int // -1 omits the bundle volume.
		wantHasBundleSlots bool
	}{
		{name: "fewer slots than configured", maxSlots: 16, podSlots: 12, wantHasBundleSlots: false},
		{name: "configured slots", maxSlots: 16, podSlots: 16, wantHasBundleSlots: true},
		{name: "more slots than configured", maxSlots: 8, podSlots: 12, wantHasBundleSlots: true},
		{name: "no bundle volume", maxSlots: 16, podSlots: -1, wantHasBundleSlots: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestGatewayController(requireNewFakeClientWithIndexes(t), fake2.NewClientset(), ctrl.Log,
				"envoy-gateway-system", image, "info", false, nil, false)
			c.bundleMaxSlots = tc.maxSlots
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{
				egOwningGatewayNameLabel: "gw", egOwningGatewayNamespaceLabel: "ns",
			}}}
			if tc.podSlots >= 0 {
				pod.Spec.Volumes = []corev1.Volume{testBundleVolume("gw", "ns", tc.podSlots)}
			}
			require.Equal(t, tc.wantHasBundleSlots, c.checkPodHasBundleSlots(pod))
		})
	}
}

// testBundleVolume returns the filter config bundle volume the webhook projects with the given slots.
func testBundleVolume(gwName, gwNamespace string, slots int) corev1.Volume {
	sources := []corev1.VolumeProjection{{Secret: &corev1.SecretProjection{
		LocalObjectReference: corev1.LocalObjectReference{Name: FilterConfigBundleIndexSecretName(gwName, gwNamespace)},
		Items:                []corev1.KeyToPath{{Key: FilterConfigBundleIndexKey, Path: filterapi.ConfigBundleIndexFileName}},
	}}}
	for i := range slots {
		sources = append(sources, corev1.VolumeProjection{Secret: &corev1.SecretProjection{
			LocalObjectReference: corev1.LocalObjectReference{Name: filterConfigBundlePartSecretName(gwName, gwNamespace, i)},
			Optional:             ptr.To(true),
			Items:                []corev1.KeyToPath{{Key: FilterConfigBundlePartKey, Path: filterapi.ConfigBundlePartPath(i)}},
		}})
	}
	return corev1.Volume{
		Name:         filterConfigBundleVolumeName(gwName, gwNamespace),
		VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: sources}},
	}
}

// TestGatewayController_annotateGatewayPods_FewerBundleSlots covers raising the slot count back to
// the value the template hash already records: the hash matches, but pods created while the slot
// count was lower project too few slots and must still be rolled.
func TestGatewayController_annotateGatewayPods_FewerBundleSlots(t *testing.T) {
	egNamespace := "envoy-gateway-system"
	labels := map[string]string{egOwningGatewayNameLabel: "gw", egOwningGatewayNamespaceLabel: "ns"}
	const image = "docker.io/envoyproxy/ai-gateway-extproc:latest"

	for _, tc := range []struct {
		name     string
		podSlots int
		wantRoll bool
	}{
		{name: "pod with fewer slots is rolled", podSlots: 12, wantRoll: true},
		{name: "pod with configured slots is not rolled", podSlots: 16, wantRoll: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kube := fake2.NewClientset()
			c := newTestGatewayController(requireNewFakeClientWithIndexes(t), kube, ctrl.Log, egNamespace, image, "info", false, nil, false)
			c.bundleMaxSlots = 16
			desiredHash := c.extProcContainerHash(extProcContainerInput{})

			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: egNamespace, Labels: labels},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: extProcContainerName, Image: image, Args: []string{"-logLevel", "info"}}},
					Volumes:    []corev1.Volume{testBundleVolume("gw", "ns", tc.podSlots)},
				},
			}
			_, err := kube.CoreV1().Pods(egNamespace).Create(t.Context(), pod, metav1.CreateOptions{})
			require.NoError(t, err)
			deployment := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: "dep", Namespace: egNamespace, Labels: labels},
				Spec: appsv1.DeploymentSpec{
					Replicas: ptr.To(int32(1)),
					Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{extProcConfigHashAnnotationKey: desiredHash},
					}},
				},
				Status: appsv1.DeploymentStatus{ObservedGeneration: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1, Replicas: 1},
			}
			_, err = kube.AppsV1().Deployments(egNamespace).Create(t.Context(), deployment, metav1.CreateOptions{})
			require.NoError(t, err)

			result, err := c.annotateGatewayPods(t.Context(), []corev1.Pod{*pod}, []appsv1.Deployment{*deployment}, nil, "uuid-1", true, false, c.image, desiredHash)
			require.NoError(t, err)
			dep, err := kube.AppsV1().Deployments(egNamespace).Get(t.Context(), "dep", metav1.GetOptions{})
			require.NoError(t, err)
			_, rolled := dep.Spec.Template.Annotations[aigatewayUUIDAnnotationKey]
			require.Equal(t, tc.wantRoll, rolled)
			// A roll requeues so the replacement pods are checked again: an old controller replica can
			// admit them with too few slots, and nothing else triggers a reconcile.
			if tc.wantRoll {
				require.Equal(t, ctrl.Result{RequeueAfter: 5 * time.Second}, result)
			} else {
				require.Equal(t, ctrl.Result{}, result)
			}
		})
	}
}

func TestGatewayController_annotateGatewayPods_ConfigHashDrift(t *testing.T) {
	egNamespace := "envoy-gateway-system"
	gwName, gwNamespace := "gw", "ns"
	labels := map[string]string{
		egOwningGatewayNameLabel:      gwName,
		egOwningGatewayNamespaceLabel: gwNamespace,
	}

	fakeClient := requireNewFakeClientWithIndexes(t)
	kube := fake2.NewClientset()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zap.Options{Development: true, Level: zapcore.DebugLevel})))

	const image = "docker.io/envoyproxy/ai-gateway-extproc:latest"
	opts := newTestExtProcOptions(image, "info")
	baseBuilder := newExtProcBuilder(opts, true, ctrl.Log)
	c := NewGatewayController(fakeClient, kube, ctrl.Log, egNamespace, false, func() string { return "test-uuid" }, opts, true, nil)
	baseHash := baseBuilder.extProcContainerHash(extProcContainerInput{})

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pod-current", Namespace: egNamespace, Labels: labels,
		},
		Spec: corev1.PodSpec{InitContainers: []corev1.Container{
			{Name: extProcContainerName, Image: image, Args: []string{"-logLevel", "info"}},
		}},
	}
	_, err := kube.CoreV1().Pods(egNamespace).Create(t.Context(), pod, metav1.CreateOptions{})
	require.NoError(t, err)

	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "dep-current", Namespace: egNamespace, Labels: labels},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(int32(1)),
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{}},
		},
		Status: appsv1.DeploymentStatus{ObservedGeneration: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1, Replicas: 1},
	}
	_, err = kube.AppsV1().Deployments(egNamespace).Create(t.Context(), deployment, metav1.CreateOptions{})
	require.NoError(t, err)

	// The reconciler writes the desired hash to the pod template so Kubernetes
	// rolls the workload when injected extproc config changes.
	result, err := c.annotateGatewayPods(t.Context(), []corev1.Pod{*pod}, []appsv1.Deployment{*deployment}, nil, "uuid-1", true, false, c.image, baseHash)
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, result)
	dep, err := kube.AppsV1().Deployments(egNamespace).Get(t.Context(), "dep-current", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, baseHash, dep.Spec.Template.Annotations[extProcConfigHashAnnotationKey])
	_, rolled := dep.Spec.Template.Annotations[aigatewayUUIDAnnotationKey]
	require.False(t, rolled, "hash-only rollout should not update the UUID rollout trigger")

	// A current template hash should not trigger another template update.
	result, err = c.annotateGatewayPods(t.Context(), []corev1.Pod{*pod}, []appsv1.Deployment{*dep}, nil, "uuid-2", true, false, c.image, baseHash)
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, result)
	dep, err = kube.AppsV1().Deployments(egNamespace).Get(t.Context(), "dep-current", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, baseHash, dep.Spec.Template.Annotations[extProcConfigHashAnnotationKey])
	_, rolled = dep.Spec.Template.Annotations[aigatewayUUIDAnnotationKey]
	require.False(t, rolled, "current template hash must not trigger UUID rollout")

	// Simulate a controller restart with a changed flag: the desired hash now
	// differs from the workload template hash.
	changedOpts := newTestExtProcOptions(image, "info")
	changedOpts.ExtProcExtraEnvVars = "OTEL_SERVICE_NAME=ai-gateway"
	changedBuilder := newExtProcBuilder(changedOpts, true, ctrl.Log)
	desiredHash := changedBuilder.extProcContainerHash(extProcContainerInput{})
	require.NotEqual(t, baseHash, desiredHash)

	result, err = c.annotateGatewayPods(t.Context(), []corev1.Pod{*pod}, []appsv1.Deployment{*dep}, nil, "uuid-3", true, false, c.image, desiredHash)
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, result)
	dep, err = kube.AppsV1().Deployments(egNamespace).Get(t.Context(), "dep-current", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, desiredHash, dep.Spec.Template.Annotations[extProcConfigHashAnnotationKey],
		"hash drift must update the template hash so Kubernetes rolls the workload")
	_, rolled = dep.Spec.Template.Annotations[aigatewayUUIDAnnotationKey]
	require.False(t, rolled, "hash drift is handled by the template hash, not the UUID rollout trigger")

	podWithoutSidecar := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pod-no-sidecar", Namespace: egNamespace, Labels: labels},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "envoy", Image: "envoyproxy/envoy"}}},
	}
	_, err = kube.CoreV1().Pods(egNamespace).Create(t.Context(), podWithoutSidecar, metav1.CreateOptions{})
	require.NoError(t, err)
	deployment3 := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "dep-mixed-drift", Namespace: egNamespace, Labels: labels},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(int32(1)),
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{extProcConfigHashAnnotationKey: baseHash},
			}},
		},
		Status: appsv1.DeploymentStatus{ObservedGeneration: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1, Replicas: 1},
	}
	_, err = kube.AppsV1().Deployments(egNamespace).Create(t.Context(), deployment3, metav1.CreateOptions{})
	require.NoError(t, err)

	result, err = c.annotateGatewayPods(t.Context(),
		[]corev1.Pod{*podWithoutSidecar, *pod},
		[]appsv1.Deployment{*deployment3},
		nil,
		"uuid-4",
		true,
		false,
		c.image,
		desiredHash,
	)
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, result)
	dep3, err := kube.AppsV1().Deployments(egNamespace).Get(t.Context(), "dep-mixed-drift", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "uuid-4", dep3.Spec.Template.Annotations[aigatewayUUIDAnnotationKey],
		"mixed pod state must keep using the UUID rollout trigger")
	require.Equal(t, desiredHash, dep3.Spec.Template.Annotations[extProcConfigHashAnnotationKey],
		"mixed pod state plus hash drift should update both template rollout annotations")
}

// newTestExtProcOptions returns the Options the gateway controller tests use to
// build a GatewayController. Keeping one Options source makes the controller's
// internal hash and the test's desired hash identical.
func newTestExtProcOptions(image, logLevel string) *Options {
	return &Options{
		ExtProcImage:                           image,
		ExtProcLogLevel:                        logLevel,
		UDSPath:                                "/tmp/extproc.sock",
		RootPrefix:                             "/",
		ExtProcMaxRecvMsgSize:                  512 * 1024 * 1024,
		MCPSessionEncryptionSeed:               "seed",
		MCPSessionEncryptionIterations:         100,
		MCPFallbackSessionEncryptionSeed:       "fallback",
		MCPFallbackSessionEncryptionIterations: 200,
	}
}

func TestGatewayController_annotateDaemonSetGatewayPods(t *testing.T) {
	egNamespace := "envoy-gateway-system"
	gwName, gwNamepsace := "gw", "ns"
	labels := map[string]string{
		egOwningGatewayNameLabel:      gwName,
		egOwningGatewayNamespaceLabel: gwNamepsace,
	}

	fakeClient := requireNewFakeClientWithIndexes(t)
	kube := fake2.NewClientset()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zap.Options{Development: true, Level: zapcore.DebugLevel})))
	const v2Container = "ai-gateway-extproc:v2"
	const logLevel = "info"
	c := newTestGatewayController(fakeClient, kube, ctrl.Log, "envoy-gateway-system",
		v2Container, logLevel, false, nil, true)

	t.Run("pod without extproc", func(t *testing.T) {
		pod, err := kube.CoreV1().Pods(egNamespace).Create(t.Context(), &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod2",
				Namespace: egNamespace,
				Labels:    labels,
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "foo"}}},
		}, metav1.CreateOptions{})
		require.NoError(t, err)

		// We also need to create a parent deployment for the pod.
		dss, err := kube.AppsV1().DaemonSets(egNamespace).Create(t.Context(), &appsv1.DaemonSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "deployment1",
				Namespace: egNamespace,
				Labels:    labels,
			},
			Spec: appsv1.DaemonSetSpec{Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{}}},
		}, metav1.CreateOptions{})
		require.NoError(t, err)

		result, err := c.annotateGatewayPods(t.Context(), []corev1.Pod{*pod}, nil, []appsv1.DaemonSet{*dss}, "some-uuid", true, false, c.image, "")
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{}, result)

		// Check the deployment's pod template has the annotation.
		deployment, err := kube.AppsV1().DaemonSets(egNamespace).Get(t.Context(), "deployment1", metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, "some-uuid", deployment.Spec.Template.Annotations[aigatewayUUIDAnnotationKey])
	})

	t.Run("current sidecar with desired hash patches daemonset template hash only", func(t *testing.T) {
		pod, err := kube.CoreV1().Pods(egNamespace).Create(t.Context(), &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod-ds-current-hash",
				Namespace: egNamespace,
				Labels:    labels,
			},
			Spec: corev1.PodSpec{InitContainers: []corev1.Container{
				{Name: extProcContainerName, Image: c.image, Args: []string{"-logLevel", logLevel}},
			}},
		}, metav1.CreateOptions{})
		require.NoError(t, err)

		dss, err := kube.AppsV1().DaemonSets(egNamespace).Create(t.Context(), &appsv1.DaemonSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "daemonset-current-hash",
				Namespace: egNamespace,
				Labels:    labels,
			},
			Spec: appsv1.DaemonSetSpec{Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{}}},
			Status: appsv1.DaemonSetStatus{
				ObservedGeneration:     1,
				CurrentNumberScheduled: 1,
				UpdatedNumberScheduled: 1,
			},
		}, metav1.CreateOptions{})
		require.NoError(t, err)

		const desiredHash = "daemonset-desired-hash"
		result, err := c.annotateGatewayPods(t.Context(), []corev1.Pod{*pod}, nil, []appsv1.DaemonSet{*dss}, "uuid-hash", true, false, c.image, desiredHash)
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{}, result)

		dss, err = kube.AppsV1().DaemonSets(egNamespace).Get(t.Context(), "daemonset-current-hash", metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, desiredHash, dss.Spec.Template.Annotations[extProcConfigHashAnnotationKey])
		_, exists := dss.Spec.Template.Annotations[aigatewayUUIDAnnotationKey]
		require.False(t, exists)
	})

	t.Run("pod with extproc but old version", func(t *testing.T) {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod3",
				Namespace: egNamespace,
				Labels:    labels,
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{
				// The old v1 container image is used here to simulate the pod without extproc.
				{Name: extProcContainerName, Image: "ai-gateway-extproc:v1"},
			}},
		}
		_, err := kube.CoreV1().Pods(egNamespace).Create(t.Context(), pod, metav1.CreateOptions{})
		require.NoError(t, err)

		// We also need to create a parent DaemonSet for the pod.
		dss, err := kube.AppsV1().DaemonSets(egNamespace).Create(t.Context(), &appsv1.DaemonSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "deployment2",
				Namespace: egNamespace,
				Labels:    labels,
			},
			Spec: appsv1.DaemonSetSpec{Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{}}},
		}, metav1.CreateOptions{})
		require.NoError(t, err)

		result, err := c.annotateGatewayPods(t.Context(), []corev1.Pod{*pod}, nil, []appsv1.DaemonSet{*dss}, "some-uuid", true, false, c.image, "")
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{}, result)

		// Check the deployment's pod template has the annotation.
		deployment, err := kube.AppsV1().DaemonSets(egNamespace).Get(t.Context(), "deployment2", metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, "some-uuid", deployment.Spec.Template.Annotations[aigatewayUUIDAnnotationKey])

		// Simulate the pod's container image is updated to the new version.
		pod.Spec.Containers[0].Image = v2Container
		pod, err = kube.CoreV1().Pods(egNamespace).Update(t.Context(), pod, metav1.UpdateOptions{})
		require.NoError(t, err)

		// Call annotateGatewayPods again, but the deployment's pod template should not be updated again.
		result, err = c.annotateGatewayPods(t.Context(), []corev1.Pod{*pod}, nil, []appsv1.DaemonSet{*dss}, "some-uuid", true, false, c.image, "")
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{}, result)

		deployment, err = kube.AppsV1().DaemonSets(egNamespace).Get(t.Context(), "deployment2", metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, "some-uuid", deployment.Spec.Template.Annotations[aigatewayUUIDAnnotationKey])
	})

	t.Run("pod with extproc but different log level", func(t *testing.T) {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod4",
				Namespace: egNamespace,
				Labels:    labels,
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{
				// The old v1 container image is used here to simulate the pod without extproc.
				{Name: extProcContainerName, Image: v2Container, Args: []string{"-log-level", "debug"}},
			}},
		}
		_, err := kube.CoreV1().Pods(egNamespace).Create(t.Context(), pod, metav1.CreateOptions{})
		require.NoError(t, err)

		// We also need to create a parent DaemonSet for the pod.
		dss, err := kube.AppsV1().DaemonSets(egNamespace).Create(t.Context(), &appsv1.DaemonSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "deployment3",
				Namespace: egNamespace,
				Labels:    labels,
			},
			Spec: appsv1.DaemonSetSpec{Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{}}},
		}, metav1.CreateOptions{})
		require.NoError(t, err)

		result, err := c.annotateGatewayPods(t.Context(), []corev1.Pod{*pod}, nil, []appsv1.DaemonSet{*dss}, "some-uuid", true, false, c.image, "")
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{}, result)

		// Check the deployment's pod template has the annotation.
		deployment, err := kube.AppsV1().DaemonSets(egNamespace).Get(t.Context(), "deployment3", metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, "some-uuid", deployment.Spec.Template.Annotations[aigatewayUUIDAnnotationKey])

		// Simulate the pod's container log level is updated to the new version.
		pod.Spec.Containers[0].Args = []string{"-log-level", logLevel}
		pod, err = kube.CoreV1().Pods(egNamespace).Update(t.Context(), pod, metav1.UpdateOptions{})
		require.NoError(t, err)

		// Call annotateGatewayPods again, but the deployment's pod template should not be updated again.
		result, err = c.annotateGatewayPods(t.Context(), []corev1.Pod{*pod}, nil, []appsv1.DaemonSet{*dss}, "some-uuid", true, false, c.image, "")
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{}, result)

		deployment, err = kube.AppsV1().DaemonSets(egNamespace).Get(t.Context(), "deployment3", metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, "some-uuid", deployment.Spec.Template.Annotations[aigatewayUUIDAnnotationKey])
	})

	t.Run("daemonset rollout in progress should requeue", func(t *testing.T) {
		podWithSidecar := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod-ds-sidecar-requeue",
				Namespace: egNamespace,
				Labels:    labels,
			},
			Spec: corev1.PodSpec{InitContainers: []corev1.Container{
				{Name: extProcContainerName, Image: v2Container, Args: []string{"-logLevel", logLevel}},
			}},
		}
		_, err := kube.CoreV1().Pods(egNamespace).Create(t.Context(), podWithSidecar, metav1.CreateOptions{})
		require.NoError(t, err)

		podWithoutSidecar := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod-ds-no-sidecar-requeue",
				Namespace: egNamespace,
				Labels:    labels,
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "envoy"}}},
		}
		_, err = kube.CoreV1().Pods(egNamespace).Create(t.Context(), podWithoutSidecar, metav1.CreateOptions{})
		require.NoError(t, err)

		dss, err := kube.AppsV1().DaemonSets(egNamespace).Create(t.Context(), &appsv1.DaemonSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "ds-inconsistent-requeue",
				Namespace:  egNamespace,
				Labels:     labels,
				Generation: 2,
			},
			Spec: appsv1.DaemonSetSpec{Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{}}},
			Status: appsv1.DaemonSetStatus{
				ObservedGeneration: 1,
			},
		}, metav1.CreateOptions{})
		require.NoError(t, err)

		result, err := c.annotateGatewayPods(t.Context(),
			[]corev1.Pod{*podWithSidecar, *podWithoutSidecar},
			nil,
			[]appsv1.DaemonSet{*dss},
			"uuid-requeue",
			true,
			false,
			c.image, "")
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{RequeueAfter: 5 * time.Second}, result)
	})

	t.Run("inconsistent pods without rollout should force rollout daemonset", func(t *testing.T) {
		podWithSidecar := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod-ds-sidecar-force",
				Namespace: egNamespace,
				Labels:    labels,
			},
			Spec: corev1.PodSpec{InitContainers: []corev1.Container{
				{Name: extProcContainerName, Image: v2Container, Args: []string{"-logLevel", logLevel}},
			}},
		}
		_, err := kube.CoreV1().Pods(egNamespace).Create(t.Context(), podWithSidecar, metav1.CreateOptions{})
		require.NoError(t, err)

		podWithoutSidecar := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod-ds-no-sidecar-force",
				Namespace: egNamespace,
				Labels:    labels,
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "envoy"}}},
		}
		_, err = kube.CoreV1().Pods(egNamespace).Create(t.Context(), podWithoutSidecar, metav1.CreateOptions{})
		require.NoError(t, err)

		dss, err := kube.AppsV1().DaemonSets(egNamespace).Create(t.Context(), &appsv1.DaemonSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "ds-force-rollout",
				Namespace: egNamespace,
				Labels:    labels,
			},
			Spec: appsv1.DaemonSetSpec{Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{}}},
		}, metav1.CreateOptions{})
		require.NoError(t, err)

		result, err := c.annotateGatewayPods(t.Context(),
			[]corev1.Pod{*podWithSidecar, *podWithoutSidecar},
			nil,
			[]appsv1.DaemonSet{*dss},
			"uuid-force",
			true,
			false,
			c.image, "")
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{}, result)

		dss, err = kube.AppsV1().DaemonSets(egNamespace).Get(t.Context(), "ds-force-rollout", metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, "uuid-force", dss.Spec.Template.Annotations[aigatewayUUIDAnnotationKey])
	})

	t.Run("terminating pods are ignored for consistency and annotation daemonset", func(t *testing.T) {
		now := metav1.Now()
		terminatingPodWithSidecar := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "pod-ds-terminating-sidecar",
				Namespace:         egNamespace,
				Labels:            labels,
				DeletionTimestamp: &now,
			},
			Spec: corev1.PodSpec{InitContainers: []corev1.Container{
				{Name: extProcContainerName, Image: v2Container, Args: []string{"-logLevel", logLevel}},
			}},
		}
		_, err := kube.CoreV1().Pods(egNamespace).Create(t.Context(), terminatingPodWithSidecar, metav1.CreateOptions{})
		require.NoError(t, err)

		activePodWithoutSidecar := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod-ds-active-no-sidecar",
				Namespace: egNamespace,
				Labels:    labels,
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "envoy"}}},
		}
		_, err = kube.CoreV1().Pods(egNamespace).Create(t.Context(), activePodWithoutSidecar, metav1.CreateOptions{})
		require.NoError(t, err)

		dss, err := kube.AppsV1().DaemonSets(egNamespace).Create(t.Context(), &appsv1.DaemonSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "ds-ignore-terminating",
				Namespace: egNamespace,
				Labels:    labels,
			},
			Spec: appsv1.DaemonSetSpec{Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{}}},
		}, metav1.CreateOptions{})
		require.NoError(t, err)

		result, err := c.annotateGatewayPods(t.Context(),
			[]corev1.Pod{*terminatingPodWithSidecar, *activePodWithoutSidecar},
			nil,
			[]appsv1.DaemonSet{*dss},
			"uuid-ignore-terminating",
			false,
			false,
			c.image, "")
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{}, result)

		terminatingPodWithSidecar, err = kube.CoreV1().Pods(egNamespace).Get(t.Context(), "pod-ds-terminating-sidecar", metav1.GetOptions{})
		require.NoError(t, err)
		_, exists := terminatingPodWithSidecar.Annotations[aigatewayUUIDAnnotationKey]
		require.False(t, exists)

		dss, err = kube.AppsV1().DaemonSets(egNamespace).Get(t.Context(), "ds-ignore-terminating", metav1.GetOptions{})
		require.NoError(t, err)
		_, exists = dss.Spec.Template.Annotations[aigatewayUUIDAnnotationKey]
		require.False(t, exists)
	})

	t.Run("rollout in progress checks daemonset status", func(t *testing.T) {
		tests := []struct {
			name       string
			daemonSets []appsv1.DaemonSet
			expected   bool
		}{
			{
				name: "observed generation zero is ignored",
				daemonSets: []appsv1.DaemonSet{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "ds", Generation: 2},
						Status: appsv1.DaemonSetStatus{
							ObservedGeneration:     0,
							DesiredNumberScheduled: 1,
							UpdatedNumberScheduled: 0,
							NumberReady:            0,
							NumberAvailable:        0,
						},
					},
				},
				expected: false,
			},
			{
				name: "observed generation behind generation requeues",
				daemonSets: []appsv1.DaemonSet{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "ds", Generation: 2},
						Status: appsv1.DaemonSetStatus{
							ObservedGeneration:     1,
							DesiredNumberScheduled: 1,
							UpdatedNumberScheduled: 1,
							NumberReady:            1,
							NumberAvailable:        1,
						},
					},
				},
				expected: true,
			},
			{
				name: "old-template daemonset pods still present requeues",
				daemonSets: []appsv1.DaemonSet{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "ds", Generation: 1},
						Status: appsv1.DaemonSetStatus{
							ObservedGeneration:     1,
							DesiredNumberScheduled: 2,
							CurrentNumberScheduled: 3,
							UpdatedNumberScheduled: 2,
							NumberReady:            3,
							NumberAvailable:        3,
						},
					},
				},
				expected: true,
			},
			{
				name: "fully ready daemonset does not requeue",
				daemonSets: []appsv1.DaemonSet{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "ds", Generation: 1},
						Status: appsv1.DaemonSetStatus{
							ObservedGeneration:     1,
							DesiredNumberScheduled: 2,
							UpdatedNumberScheduled: 2,
							NumberReady:            2,
							NumberAvailable:        2,
						},
					},
				},
				expected: false,
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				got := isRolloutInProgress(nil, tt.daemonSets)
				require.Equal(t, tt.expected, got)
			})
		}
	})
}

func Test_schemaToFilterAPI(t *testing.T) {
	for i, tc := range []struct {
		in       aigv1b1.VersionedAPISchema
		expected filterapi.VersionedAPISchema
	}{
		{
			in:       aigv1b1.VersionedAPISchema{Name: aigv1b1.APISchemaOpenAI, ResponsesTranslation: "ChatCompletions"},
			expected: filterapi.VersionedAPISchema{Name: filterapi.APISchemaOpenAI, Prefix: "v1", ResponsesTranslation: "ChatCompletions"},
		},
		{
			in:       aigv1b1.VersionedAPISchema{Name: aigv1b1.APISchemaOpenAI},
			expected: filterapi.VersionedAPISchema{Name: filterapi.APISchemaOpenAI, Prefix: "v1"},
		},
		{
			in:       aigv1b1.VersionedAPISchema{Name: aigv1b1.APISchemaOpenAI, Prefix: ptr.To("v1/foo")},
			expected: filterapi.VersionedAPISchema{Name: filterapi.APISchemaOpenAI, Prefix: "v1/foo"},
		},
		{
			in:       aigv1b1.VersionedAPISchema{Name: aigv1b1.APISchemaAWSBedrock},
			expected: filterapi.VersionedAPISchema{Name: filterapi.APISchemaAWSBedrock},
		},
		{
			in:       aigv1b1.VersionedAPISchema{Name: aigv1b1.APISchemaAWSOpenAI},
			expected: filterapi.VersionedAPISchema{Name: filterapi.APISchemaAWSOpenAI, Prefix: "openai/v1"},
		},
		{
			in:       aigv1b1.VersionedAPISchema{Name: aigv1b1.APISchemaTypeSafe},
			expected: filterapi.VersionedAPISchema{Name: filterapi.APISchemaTypeSafe, Version: "v1"},
		},
		{
			in:       aigv1b1.VersionedAPISchema{Name: aigv1b1.APISchemaTypeSafe, Version: ptr.To("v2")},
			expected: filterapi.VersionedAPISchema{Name: filterapi.APISchemaTypeSafe, Version: "v2"},
		},
		{
			in: aigv1b1.VersionedAPISchema{
				Name:   aigv1b1.APISchemaAWSOpenAI,
				Prefix: ptr.To("custom/v1"),
			},
			expected: filterapi.VersionedAPISchema{Name: filterapi.APISchemaAWSOpenAI, Prefix: "custom/v1"},
		},
		{
			in:       aigv1b1.VersionedAPISchema{Name: aigv1b1.APISchemaAnthropic},
			expected: filterapi.VersionedAPISchema{Name: filterapi.APISchemaAnthropic, Prefix: "v1"},
		},
		{
			in:       aigv1b1.VersionedAPISchema{Name: aigv1b1.APISchemaAnthropic, Prefix: ptr.To("gateway/v1")},
			expected: filterapi.VersionedAPISchema{Name: filterapi.APISchemaAnthropic, Prefix: "gateway/v1"},
		},
	} {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			require.Equal(t, tc.expected, schemaToFilterAPI(tc.in))
		})
	}
}

func Test_headerValueFiltersToFilterAPI(t *testing.T) {
	for i, tc := range []struct {
		name     string
		in       []aigv1b1.HTTPHeaderValueFilter
		expected []filterapi.HTTPHeaderValueFilter
	}{
		{
			name:     "nil",
			in:       nil,
			expected: nil,
		},
		{
			name:     "empty",
			in:       []aigv1b1.HTTPHeaderValueFilter{},
			expected: nil,
		},
		{
			name: "denylist",
			in: []aigv1b1.HTTPHeaderValueFilter{{
				Name:   "anthropic-beta",
				Mode:   aigv1b1.HTTPHeaderValueFilterModeDenylist,
				Values: []string{"thinking-token-count-2026-05-13"},
			}},
			expected: []filterapi.HTTPHeaderValueFilter{{
				Name:   "anthropic-beta",
				Mode:   "Denylist",
				Values: []string{"thinking-token-count-2026-05-13"},
			}},
		},
		{
			name: "allowlist",
			in: []aigv1b1.HTTPHeaderValueFilter{{
				Name:   "anthropic-beta",
				Mode:   aigv1b1.HTTPHeaderValueFilterModeAllowlist,
				Values: []string{"advanced-tool-use-2025-11-20"},
			}},
			expected: []filterapi.HTTPHeaderValueFilter{{
				Name:   "anthropic-beta",
				Mode:   "Allowlist",
				Values: []string{"advanced-tool-use-2025-11-20"},
			}},
		},
		{
			// Header names are case-insensitive; the data plane matches on the lower-cased form.
			name: "header name is lower-cased",
			in: []aigv1b1.HTTPHeaderValueFilter{{
				Name:   "Anthropic-Beta",
				Mode:   aigv1b1.HTTPHeaderValueFilterModeDenylist,
				Values: []string{"a"},
			}},
			expected: []filterapi.HTTPHeaderValueFilter{{
				Name:   "anthropic-beta",
				Mode:   "Denylist",
				Values: []string{"a"},
			}},
		},
		{
			// The CRD defaults Mode, but an object persisted without it must not silently disable
			// the filter.
			name: "empty mode defaults to Denylist",
			in: []aigv1b1.HTTPHeaderValueFilter{{
				Name:   "anthropic-beta",
				Values: []string{"a"},
			}},
			expected: []filterapi.HTTPHeaderValueFilter{{
				Name:   "anthropic-beta",
				Mode:   "Denylist",
				Values: []string{"a"},
			}},
		},
		{
			name: "multiple headers",
			in: []aigv1b1.HTTPHeaderValueFilter{
				{Name: "anthropic-beta", Mode: aigv1b1.HTTPHeaderValueFilterModeDenylist, Values: []string{"a"}},
				{Name: "x-custom", Mode: aigv1b1.HTTPHeaderValueFilterModeAllowlist, Values: []string{"b"}},
			},
			expected: []filterapi.HTTPHeaderValueFilter{
				{Name: "anthropic-beta", Mode: "Denylist", Values: []string{"a"}},
				{Name: "x-custom", Mode: "Allowlist", Values: []string{"b"}},
			},
		},
	} {
		t.Run(strconv.Itoa(i)+"/"+tc.name, func(t *testing.T) {
			require.Equal(t, tc.expected, headerValueFiltersToFilterAPI(tc.in))
		})
	}
}

func TestGatewayController_backendWithMaybeBSP(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexes(t)
	kube := fake2.NewClientset()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zap.Options{Development: true, Level: zapcore.DebugLevel})))
	const v2Container = "ai-gateway-extproc:v2"
	const logLevel = "info"
	c := newTestGatewayController(fakeClient, kube, ctrl.Log, "envoy-gateway-system", v2Container, logLevel, false, nil, true)

	_, _, err := c.backendWithMaybeBSP(t.Context(), "foo", "bar")
	require.ErrorContains(t, err, `aiservicebackends.aigateway.envoyproxy.io "bar" not found`)

	// Create AIServiceBackend without BSP.
	backend := &aigv1b1.AIServiceBackend{
		ObjectMeta: metav1.ObjectMeta{Name: "bar", Namespace: "foo"},
		Spec:       aigv1b1.AIServiceBackendSpec{},
	}
	require.NoError(t, fakeClient.Create(t.Context(), backend))

	backend, bsp, err := c.backendWithMaybeBSP(t.Context(), backend.Namespace, backend.Name)
	require.NoError(t, err, "should not error when backend exists without BSP")
	require.NotNil(t, backend)
	require.Nil(t, bsp, "should not return BSP when backend exists without BSP")

	// Create a new BSP for the existing backend, referencing the backend by name.
	const bspName = "bsp-bar"
	bspObj := &aigv1b1.BackendSecurityPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: bspName, Namespace: backend.Namespace},
		Spec: aigv1b1.BackendSecurityPolicySpec{
			TargetRefs: []gwapiv1a2.LocalPolicyTargetReference{
				{Name: gwapiv1.ObjectName(backend.Name), Kind: aiServiceBackendKind, Group: aiServiceBackendGroup},
			},
		},
	}
	require.NoError(t, fakeClient.Create(t.Context(), bspObj))
	require.NoError(t, fakeClient.Update(t.Context(), backend))

	// Check that we can retrieve the backend and BSP.
	backend, bsp, err = c.backendWithMaybeBSP(t.Context(), backend.Namespace, backend.Name)
	require.NoError(t, err, "should not error when backend exists with BSP")
	require.NotNil(t, backend, "should return backend when it exists")
	require.NotNil(t, bsp, "should return BSP when backend exists with BSP")
	require.Equal(t, bspName, bsp.Name, "should return the correct BSP name")

	// Create a new BSP that has the same target ref, and one that does not exist.
	bspWithTargetRefs := &aigv1b1.BackendSecurityPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "bsp-bar-target-refs", Namespace: backend.Namespace},
		Spec: aigv1b1.BackendSecurityPolicySpec{
			TargetRefs: []gwapiv1a2.LocalPolicyTargetReference{
				{Name: gwapiv1.ObjectName(backend.Name), Kind: aiServiceBackendKind, Group: aiServiceBackendGroup},
				{Name: gwapiv1.ObjectName("non-existent-backend"), Kind: aiServiceBackendKind, Group: aiServiceBackendGroup},
			},
		},
	}
	require.NoError(t, fakeClient.Create(t.Context(), bspWithTargetRefs))

	// Then it should result in the error due to multiple BSPs found.
	_, _, err = c.backendWithMaybeBSP(t.Context(), backend.Namespace, backend.Name)
	require.ErrorContains(t, err, "multiple BackendSecurityPolicies found for backend bar")
}

// Ensure MCP-only routes produce a correct MCPConfig in the filter Secret.
func TestGatewayController_reconcileFilterMCPConfigSecret(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexes(t)
	kube := fake2.NewClientset()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zap.Options{Development: true, Level: zapcore.DebugLevel})))
	c := newTestGatewayController(fakeClient, kube, ctrl.Log, "envoy-gateway-system",
		"docker.io/envoyproxy/ai-gateway-extproc:latest", "info", false, nil, true)

	const gwNamespace = "ns"
	// Two routes with different CreationTimestamp for deterministic order.
	mcpRoutes := []aigv1b1.MCPRoute{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "mcp-route-old", Namespace: gwNamespace, CreationTimestamp: metav1.NewTime(time.Now().Add(-2 * time.Hour))},
			Spec: aigv1b1.MCPRouteSpec{
				BackendRefs: []aigv1b1.MCPRouteBackendRef{{
					BackendObjectReference: gwapiv1.BackendObjectReference{
						Name: gwapiv1.ObjectName("backendA"),
					},
					ToolSelector: &aigv1b1.MCPToolFilter{
						Include: []string{"toolA"},
					},
				}},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "mcp-route-new", Namespace: gwNamespace, CreationTimestamp: metav1.NewTime(time.Now().Add(-1 * time.Hour))},
			Spec: aigv1b1.MCPRouteSpec{
				BackendRefs: []aigv1b1.MCPRouteBackendRef{{
					BackendObjectReference: gwapiv1.BackendObjectReference{
						Name: gwapiv1.ObjectName("backendB"),
					},
					ToolSelector: &aigv1b1.MCPToolFilter{
						Include: []string{"toolB"},
					},
				}},
			},
		},
	}

	// Reconcile to produce the Secret with only MCP routes.
	const someNamespace = "some-namespace"
	configName := FilterConfigBundleIndexSecretName("gw", gwNamespace)

	effective, err := c.reconcileFilterConfigSecret(t.Context(), "gw", gwNamespace, someNamespace, nil, nil, "mcp-uuid", nil, nil)
	require.NoError(t, err)
	require.False(t, effective) // No MCP routes, so not effective.
	effective, err = c.reconcileFilterConfigSecret(t.Context(), "gw", gwNamespace, someNamespace, nil, mcpRoutes, "mcp-uuid", nil, nil)
	require.NoError(t, err)
	require.True(t, effective)

	// Read back and verify MCPConfig fields from the bundle.
	secret, err := kube.CoreV1().Secrets(someNamespace).Get(t.Context(), configName, metav1.GetOptions{})
	require.NoError(t, err)
	indexRaw := ""
	ok := false
	if b, exists := secret.Data[FilterConfigBundleIndexKey]; exists {
		indexRaw = string(b)
		ok = true
	} else if s, exists := secret.StringData[FilterConfigBundleIndexKey]; exists {
		indexRaw = s
		ok = true
	}
	require.True(t, ok)
	index, err := filterapi.UnmarshalConfigBundleIndex([]byte(indexRaw))
	require.NoError(t, err)
	cfg, err := filterapi.ReassembleBundleConfig(index, func(part filterapi.ConfigBundlePart) ([]byte, error) {
		partSecret, getErr := kube.CoreV1().Secrets(someNamespace).Get(t.Context(), part.Name, metav1.GetOptions{})
		if getErr != nil {
			return nil, getErr
		}
		if b, exists := partSecret.Data[FilterConfigBundlePartKey]; exists {
			return b, nil
		}
		if b, exists := partSecret.StringData[FilterConfigBundlePartKey]; exists {
			return []byte(b), nil
		}
		return nil, fmt.Errorf("missing key %q in part secret %s", FilterConfigBundlePartKey, part.Name)
	})
	require.NoError(t, err)

	require.Equal(t, "mcp-uuid", cfg.UUID)
	require.NotNil(t, cfg.MCPConfig)
	require.Equal(t, "http://127.0.0.1:"+strconv.Itoa(internalapi.MCPBackendListenerPort), cfg.MCPConfig.BackendListenerAddr)
	// The MCP session encryption config is delivered through the filter config Secrets.
	require.Equal(t, &filterapi.MCPSessionEncryption{
		Seed:               "seed",
		Iterations:         100,
		FallbackSeed:       "fallback",
		FallbackIterations: 200,
	}, cfg.MCPConfig.SessionEncryption)
	// The file id encryption config is delivered through the filter config Secrets as well.
	require.Equal(t, &filterapi.FileIDEncryption{Seed: "file-seed", Iterations: 100}, cfg.FileIDEncryption)
}

func TestGatewayController_writeFilterConfigBundleShards(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexes(t)
	kube := fake2.NewClientset()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zap.Options{Development: true, Level: zapcore.DebugLevel})))
	c := newTestGatewayController(fakeClient, kube, ctrl.Log, "envoy-gateway-system",
		"docker.io/envoyproxy/ai-gateway-extproc:latest", "info", false, nil, true)

	namespace := "ns"
	gatewayName := "cfg-gw"
	gatewayNamespace := "cfg-ns"
	payload := append([]byte(strings.Repeat("x", filterConfigBundlePartSizeBytes*2+10)), []byte("中文字符")...)
	err := c.writeFilterConfigBundle(t.Context(), gatewayName, gatewayNamespace, namespace, payload, "uuid-1")
	require.NoError(t, err)

	indexSecretName := FilterConfigBundleIndexSecretName(gatewayName, gatewayNamespace)
	indexSecret, err := kube.CoreV1().Secrets(namespace).Get(t.Context(), indexSecretName, metav1.GetOptions{})
	require.NoError(t, err)
	indexRaw, ok := indexSecret.StringData[FilterConfigBundleIndexKey]
	if !ok {
		if b, exists := indexSecret.Data[FilterConfigBundleIndexKey]; exists {
			indexRaw = string(b)
			ok = true
		}
	}
	require.True(t, ok)
	index, err := filterapi.UnmarshalConfigBundleIndex([]byte(indexRaw))
	require.NoError(t, err)
	require.Len(t, index.Parts, 3)

	var reassembled bytes.Buffer
	for _, part := range index.Parts {
		s, getErr := kube.CoreV1().Secrets(namespace).Get(t.Context(), part.Name, metav1.GetOptions{})
		require.NoError(t, getErr)
		chunk, partOK := s.Data[FilterConfigBundlePartKey]
		require.True(t, partOK)
		_, stringDataOK := s.StringData[FilterConfigBundlePartKey]
		require.False(t, stringDataOK)
		reassembled.Write(chunk)
	}
	require.Equal(t, payload, reassembled.Bytes())
	_, err = kube.CoreV1().Secrets(namespace).Get(t.Context(),
		filterConfigBundlePartSecretName(gatewayName, gatewayNamespace, DefaultFilterConfigBundleMaxSlots-1), metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err))
}

func TestGatewayController_writeFilterConfigBundleShards_Overflow(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexes(t)
	kube := fake2.NewClientset()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zap.Options{Development: true, Level: zapcore.DebugLevel})))
	c := newTestGatewayController(fakeClient, kube, ctrl.Log, "envoy-gateway-system",
		"docker.io/envoyproxy/ai-gateway-extproc:latest", "info", false, nil, true)

	payload := []byte(strings.Repeat("x", filterConfigBundlePartSizeBytes*(DefaultFilterConfigBundleMaxSlots+1)))
	err := c.writeFilterConfigBundle(t.Context(), "cfg-gw", "cfg-ns", "ns", payload, "uuid-1")
	require.ErrorContains(t, err, fmt.Sprintf("filter config requires %d shards, exceeds max supported slots %d",
		DefaultFilterConfigBundleMaxSlots+1, DefaultFilterConfigBundleMaxSlots))
	require.ErrorContains(t, err, "raise --filterConfigBundleMaxSlots (Helm: controller.filterConfigBundleMaxSlots)")
}

func TestGatewayController_recordFilterConfigWriteError(t *testing.T) {
	gw := &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "ns"}}
	tooLarge := &filterConfigBundleTooLargeError{parts: 12, maxSlots: 8}

	t.Run("bundle too large", func(t *testing.T) {
		recorder := events.NewFakeRecorder(10)
		c := &GatewayController{eventRecorder: recorder}
		c.recordFilterConfigWriteError(gw, fmt.Errorf("failed to write: %w", tooLarge))
		require.Len(t, recorder.Events, 1)
		require.Equal(t, "Warning FilterConfigBundleTooLarge "+tooLarge.Error()+
			"; the extproc keeps its previous config until then", <-recorder.Events)
	})
	t.Run("other error", func(t *testing.T) {
		recorder := events.NewFakeRecorder(10)
		c := &GatewayController{eventRecorder: recorder}
		c.recordFilterConfigWriteError(gw, fmt.Errorf("failed to get secret"))
		require.Empty(t, recorder.Events)
	})
	t.Run("no recorder", func(t *testing.T) {
		c := &GatewayController{}
		require.NotPanics(t, func() { c.recordFilterConfigWriteError(gw, tooLarge) })
	})
}

func TestGatewayController_writeFilterConfigBundleShards_ConfiguredMaxSlots(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexes(t)
	kube := fake2.NewClientset()
	c := newTestGatewayController(fakeClient, kube, ctrl.Log, "envoy-gateway-system",
		"docker.io/envoyproxy/ai-gateway-extproc:latest", "info", false, nil, true)
	c.bundleMaxSlots = DefaultFilterConfigBundleMaxSlots + 4

	// One part more than the default allows fits under the raised limit.
	parts := DefaultFilterConfigBundleMaxSlots + 1
	payload := []byte(strings.Repeat("x", filterConfigBundlePartSizeBytes*parts))
	require.NoError(t, c.writeFilterConfigBundle(t.Context(), "cfg-gw", "cfg-ns", "ns", payload, "uuid-1"))
	_, err := kube.CoreV1().Secrets("ns").Get(t.Context(),
		filterConfigBundlePartSecretName("cfg-gw", "cfg-ns", parts-1), metav1.GetOptions{})
	require.NoError(t, err)

	// Past the raised limit it still refuses rather than writing a partial bundle.
	payload = []byte(strings.Repeat("x", filterConfigBundlePartSizeBytes*(c.bundleMaxSlots+1)))
	err = c.writeFilterConfigBundle(t.Context(), "cfg-gw", "cfg-ns", "ns", payload, "uuid-2")
	require.ErrorContains(t, err, fmt.Sprintf("exceeds max supported slots %d", c.bundleMaxSlots))
}

func TestGatewayController_writeFilterConfigBundleShards_LoweredMaxSlots(t *testing.T) {
	const gwName, gwNamespace, ns = "cfg-gw", "cfg-ns", "ns"
	payloadOf := func(parts int) []byte {
		return []byte(strings.Repeat("x", filterConfigBundlePartSizeBytes*parts))
	}
	partExists := func(t *testing.T, kube kubernetes.Interface, i int) bool {
		_, err := kube.CoreV1().Secrets(ns).Get(t.Context(), filterConfigBundlePartSecretName(gwName, gwNamespace, i), metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return false
		}
		require.NoError(t, err)
		return true
	}
	readIndex := func(t *testing.T, kube kubernetes.Interface) *filterapi.ConfigBundleIndex {
		secret, err := kube.CoreV1().Secrets(ns).Get(t.Context(), FilterConfigBundleIndexSecretName(gwName, gwNamespace), metav1.GetOptions{})
		require.NoError(t, err)
		index, err := filterConfigBundleIndexFromSecret(secret)
		require.NoError(t, err)
		return index
	}
	// newLoweredController writes a 12-part bundle with 16 slots, then lowers the slots to 8.
	newLoweredController := func(t *testing.T) (*GatewayController, *fake2.Clientset) {
		kube := fake2.NewClientset()
		c := newTestGatewayController(requireNewFakeClientWithIndexes(t), kube, ctrl.Log, "envoy-gateway-system",
			"docker.io/envoyproxy/ai-gateway-extproc:latest", "info", false, nil, true)
		c.bundleMaxSlots = 16
		require.NoError(t, c.writeFilterConfigBundle(t.Context(), gwName, gwNamespace, ns, payloadOf(12), "uuid-16"))
		c.bundleMaxSlots = DefaultFilterConfigBundleMaxSlots
		return c, kube
	}

	t.Run("refused write keeps the previous bundle", func(t *testing.T) {
		c, kube := newLoweredController(t)
		err := c.writeFilterConfigBundle(t.Context(), gwName, gwNamespace, ns, payloadOf(12), "uuid-8")
		require.ErrorContains(t, err, "exceeds max supported slots 8")
		index := readIndex(t, kube)
		require.Equal(t, "uuid-16", index.UUID)
		require.Len(t, index.Parts, 12)
		for i := range 12 {
			require.True(t, partExists(t, kube, i), "part %d must stay while the index lists it", i)
		}
	})

	t.Run("smaller write deletes parts past the lowered slots", func(t *testing.T) {
		c, kube := newLoweredController(t)
		require.NoError(t, c.writeFilterConfigBundle(t.Context(), gwName, gwNamespace, ns, payloadOf(5), "uuid-8"))
		require.Len(t, readIndex(t, kube).Parts, 5)
		for i := range 12 {
			require.Equal(t, i < 5, partExists(t, kube, i), "part %d", i)
		}
	})

	t.Run("failed delete keeps the previous index", func(t *testing.T) {
		c, kube := newLoweredController(t)
		kube.PrependReactor("delete", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, fmt.Errorf("delete failed")
		})
		err := c.writeFilterConfigBundle(t.Context(), gwName, gwNamespace, ns, payloadOf(5), "uuid-8")
		require.ErrorContains(t, err, "delete failed")
		// The index still lists all 12 parts, so the next write retries their cleanup.
		index := readIndex(t, kube)
		require.Equal(t, "uuid-16", index.UUID)
		require.Len(t, index.Parts, 12)
	})

	t.Run("unparsable index falls back to the slot count", func(t *testing.T) {
		c, kube := newLoweredController(t)
		indexName := FilterConfigBundleIndexSecretName(gwName, gwNamespace)
		secret, err := kube.CoreV1().Secrets(ns).Get(t.Context(), indexName, metav1.GetOptions{})
		require.NoError(t, err)
		secret.StringData = map[string]string{FilterConfigBundleIndexKey: "not an index"}
		_, err = kube.CoreV1().Secrets(ns).Update(t.Context(), secret, metav1.UpdateOptions{})
		require.NoError(t, err)

		require.NoError(t, c.writeFilterConfigBundle(t.Context(), gwName, gwNamespace, ns, payloadOf(5), "uuid-8"))
		require.Len(t, readIndex(t, kube).Parts, 5)
		for i := 5; i < DefaultFilterConfigBundleMaxSlots; i++ {
			require.False(t, partExists(t, kube, i), "part %d", i)
		}
	})
}

func Test_mcpConfig_ToolSelectorExclude(t *testing.T) {
	mcpRoutes := []aigv1b1.MCPRoute{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "route", Namespace: "ns"},
			Spec: aigv1b1.MCPRouteSpec{
				BackendRefs: []aigv1b1.MCPRouteBackendRef{{
					BackendObjectReference: gwapiv1.BackendObjectReference{
						Name: gwapiv1.ObjectName("backend"),
					},
					ToolSelector: &aigv1b1.MCPToolFilter{
						Include:      []string{"toolA"},
						Exclude:      []string{"toolB"},
						ExcludeRegex: []string{"^secret.*"},
					},
				}},
			},
		},
	}

	mc, effective := mcpConfig(mcpRoutes)
	require.True(t, effective)
	require.NotNil(t, mc)
	require.Len(t, mc.Routes, 1)
	require.Len(t, mc.Routes[0].Backends, 1)
	ts := mc.Routes[0].Backends[0].ToolSelector
	require.NotNil(t, ts)
	require.Equal(t, []string{"toolA"}, ts.Include)
	require.Equal(t, []string{"toolB"}, ts.Exclude)
	require.Equal(t, []string{"^secret.*"}, ts.ExcludeRegex)
}

func Test_mcpConfig_PromptSelector(t *testing.T) {
	mcpRoutes := []aigv1b1.MCPRoute{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "route", Namespace: "ns"},
			Spec: aigv1b1.MCPRouteSpec{
				BackendRefs: []aigv1b1.MCPRouteBackendRef{{
					BackendObjectReference: gwapiv1.BackendObjectReference{
						Name: gwapiv1.ObjectName("backend"),
					},
					PromptSelector: &aigv1b1.MCPPromptFilter{
						Include:      []string{"greeting"},
						Exclude:      []string{"farewell"},
						ExcludeRegex: []string{"^secret.*"},
					},
				}},
			},
		},
	}

	mc, effective := mcpConfig(mcpRoutes)
	require.True(t, effective)
	require.NotNil(t, mc)
	require.Len(t, mc.Routes, 1)
	require.Len(t, mc.Routes[0].Backends, 1)
	ps := mc.Routes[0].Backends[0].PromptSelector
	require.NotNil(t, ps)
	require.Equal(t, []string{"greeting"}, ps.Include)
	require.Equal(t, []string{"farewell"}, ps.Exclude)
	require.Equal(t, []string{"^secret.*"}, ps.ExcludeRegex)
}

func Test_mcpConfig_ForwardHeaders(t *testing.T) {
	renamed := "X-Backend-Auth"
	mcpRoutes := []aigv1b1.MCPRoute{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "route", Namespace: "ns"},
			Spec: aigv1b1.MCPRouteSpec{
				BackendRefs: []aigv1b1.MCPRouteBackendRef{
					{
						BackendObjectReference: gwapiv1.BackendObjectReference{
							Name: gwapiv1.ObjectName("backendA"),
						},
						ForwardHeaders: []aigv1b1.MCPHeaderForward{
							{Name: "X-Api-Key"},
							{Name: "Authorization", BackendHeader: &renamed},
						},
					},
					{
						BackendObjectReference: gwapiv1.BackendObjectReference{
							Name: gwapiv1.ObjectName("backendB"),
						},
					},
				},
			},
		},
	}

	mc, effective := mcpConfig(mcpRoutes)
	require.True(t, effective)
	require.NotNil(t, mc)
	require.Len(t, mc.Routes, 1)
	require.Len(t, mc.Routes[0].Backends, 2)

	backendA := mc.Routes[0].Backends[0]
	require.Equal(t, "backendA", backendA.Name)
	require.Len(t, backendA.ForwardHeaders, 2)
	require.Equal(t, filterapi.MCPHeaderForward{Name: "X-Api-Key"}, backendA.ForwardHeaders[0])
	require.Equal(t, filterapi.MCPHeaderForward{Name: "Authorization", BackendHeader: "X-Backend-Auth"}, backendA.ForwardHeaders[1])

	backendB := mc.Routes[0].Backends[1]
	require.Equal(t, "backendB", backendB.Name)
	require.Empty(t, backendB.ForwardHeaders)
}

// The CRD's XValidation rule only requires oauth when a rule's source.jwt is set; a CEL expression
// referencing request.auth.jwt.claims/scopes is accepted without oauth configured. mcpConfig must still
// mark the resulting filterapi.MCPRouteAuthorization as VerifiedJWT: false in that case, so
// the mcpproxy never trusts an attacker-forged bearer JWT for such a rule.
func Test_mcpConfig_Authorization_VerifiedJWT(t *testing.T) {
	newRoutes := func(oauth *aigv1b1.MCPRouteOAuth) []aigv1b1.MCPRoute {
		return []aigv1b1.MCPRoute{
			{
				ObjectMeta: metav1.ObjectMeta{Name: "route", Namespace: "ns"},
				Spec: aigv1b1.MCPRouteSpec{
					BackendRefs: []aigv1b1.MCPRouteBackendRef{{
						BackendObjectReference: gwapiv1.BackendObjectReference{Name: gwapiv1.ObjectName("backend")},
					}},
					SecurityPolicy: &aigv1b1.MCPRouteSecurityPolicy{
						OAuth: oauth,
						Authorization: &aigv1b1.MCPRouteAuthorization{
							DefaultAction: ptr.To(egv1a1.AuthorizationActionDeny),
							Rules: []aigv1b1.MCPRouteAuthorizationRule{
								{CEL: ptr.To(`request.auth.jwt.claims["role"] == "admin"`)},
							},
						},
					},
				},
			},
		}
	}

	t.Run("VerifiedJWT is false when oauth is not configured (the vulnerable configuration)", func(t *testing.T) {
		mc, effective := mcpConfig(newRoutes(nil))
		require.True(t, effective)
		auth := mc.Routes[0].Authorization
		require.NotNil(t, auth)
		require.False(t, auth.VerifiedJWT, "VerifiedJWT must be false when securityPolicy.oauth is not configured")
	})

	t.Run("VerifiedJWT is true when oauth is configured", func(t *testing.T) {
		mc, effective := mcpConfig(newRoutes(&aigv1b1.MCPRouteOAuth{
			Issuer: "https://issuer.example.com",
			ProtectedResourceMetadata: aigv1b1.ProtectedResourceMetadata{
				Resource: "https://api.example.com/mcp",
			},
		}))
		require.True(t, effective)
		auth := mc.Routes[0].Authorization
		require.NotNil(t, auth)
		require.True(t, auth.VerifiedJWT, "VerifiedJWT must be true when securityPolicy.oauth is configured")
	})
}

func Test_mcpConfig_BackendSelector(t *testing.T) {
	t.Run("unset means no selector", func(t *testing.T) {
		mcpRoutes := []aigv1b1.MCPRoute{
			{
				ObjectMeta: metav1.ObjectMeta{Name: "route", Namespace: "ns"},
				Spec: aigv1b1.MCPRouteSpec{
					BackendRefs: []aigv1b1.MCPRouteBackendRef{{
						BackendObjectReference: gwapiv1.BackendObjectReference{Name: gwapiv1.ObjectName("backend")},
					}},
				},
			},
		}

		mc, effective := mcpConfig(mcpRoutes)
		require.True(t, effective)
		require.Nil(t, mc.Routes[0].BackendSelector)
	})

	t.Run("rules and default action are translated", func(t *testing.T) {
		mcpRoutes := []aigv1b1.MCPRoute{
			{
				ObjectMeta: metav1.ObjectMeta{Name: "route", Namespace: "ns"},
				Spec: aigv1b1.MCPRouteSpec{
					BackendRefs: []aigv1b1.MCPRouteBackendRef{{
						BackendObjectReference: gwapiv1.BackendObjectReference{Name: gwapiv1.ObjectName("backend")},
					}},
					BackendSelector: &aigv1b1.MCPBackendSelector{
						DefaultAction: ptr.To(egv1a1.AuthorizationActionDeny),
						Rules: []aigv1b1.MCPBackendSelectorRule{
							{CEL: ptr.To(`request.mcp.backend in request.auth.jwt.claims.mcp_backends`)},
						},
					},
				},
			},
		}

		mc, effective := mcpConfig(mcpRoutes)
		require.True(t, effective)
		sel := mc.Routes[0].BackendSelector
		require.NotNil(t, sel)
		require.Equal(t, filterapi.AuthorizationActionDeny, sel.DefaultAction)
		require.Len(t, sel.Rules, 1)
		require.Equal(t, filterapi.AuthorizationActionAllow, sel.Rules[0].Action) // Action defaults to Allow.
		require.Equal(t, `request.mcp.backend in request.auth.jwt.claims.mcp_backends`, *sel.Rules[0].CEL)
		// A CEL rule referencing request.auth.jwt.claims must never be treated as verified when
		// securityPolicy.oauth is absent, even though the CRD accepts this configuration without error.
		require.False(t, sel.VerifiedJWT, "VerifiedJWT must be false when securityPolicy.oauth is not configured")
	})

	t.Run("VerifiedJWT is true when oauth is configured", func(t *testing.T) {
		mcpRoutes := []aigv1b1.MCPRoute{
			{
				ObjectMeta: metav1.ObjectMeta{Name: "route", Namespace: "ns"},
				Spec: aigv1b1.MCPRouteSpec{
					BackendRefs: []aigv1b1.MCPRouteBackendRef{{
						BackendObjectReference: gwapiv1.BackendObjectReference{Name: gwapiv1.ObjectName("backend")},
					}},
					SecurityPolicy: &aigv1b1.MCPRouteSecurityPolicy{
						OAuth: &aigv1b1.MCPRouteOAuth{
							Issuer: "https://issuer.example.com",
							ProtectedResourceMetadata: aigv1b1.ProtectedResourceMetadata{
								Resource: "https://api.example.com/mcp",
							},
						},
					},
					BackendSelector: &aigv1b1.MCPBackendSelector{
						DefaultAction: ptr.To(egv1a1.AuthorizationActionDeny),
						Rules: []aigv1b1.MCPBackendSelectorRule{
							{CEL: ptr.To(`request.mcp.backend in request.auth.jwt.claims.mcp_backends`)},
						},
					},
				},
			},
		}

		mc, effective := mcpConfig(mcpRoutes)
		require.True(t, effective)
		sel := mc.Routes[0].BackendSelector
		require.NotNil(t, sel)
		require.True(t, sel.VerifiedJWT, "VerifiedJWT must be true when securityPolicy.oauth is configured")
	})

	t.Run("defaultAction defaults to deny when unset", func(t *testing.T) {
		mcpRoutes := []aigv1b1.MCPRoute{
			{
				ObjectMeta: metav1.ObjectMeta{Name: "route", Namespace: "ns"},
				Spec: aigv1b1.MCPRouteSpec{
					BackendRefs: []aigv1b1.MCPRouteBackendRef{{
						BackendObjectReference: gwapiv1.BackendObjectReference{Name: gwapiv1.ObjectName("backend")},
					}},
					BackendSelector: &aigv1b1.MCPBackendSelector{},
				},
			},
		}

		mc, _ := mcpConfig(mcpRoutes)
		require.Equal(t, filterapi.AuthorizationActionDeny, mc.Routes[0].BackendSelector.DefaultAction)
		require.Empty(t, mc.Routes[0].BackendSelector.Rules)
	})
}

func Test_mcpConfig_APIKeyForwardClientIDHeader(t *testing.T) {
	newRoute := func(sp *aigv1b1.MCPRouteSecurityPolicy) []aigv1b1.MCPRoute {
		return []aigv1b1.MCPRoute{
			{
				ObjectMeta: metav1.ObjectMeta{Name: "route", Namespace: "ns"},
				Spec: aigv1b1.MCPRouteSpec{
					SecurityPolicy: sp,
					BackendRefs: []aigv1b1.MCPRouteBackendRef{
						{BackendObjectReference: gwapiv1.BackendObjectReference{Name: gwapiv1.ObjectName("backendA")}},
					},
				},
			},
		}
	}

	t.Run("forwards the api-key client-id header to backends", func(t *testing.T) {
		mc, effective := mcpConfig(newRoute(&aigv1b1.MCPRouteSecurityPolicy{
			APIKeyAuth: &egv1a1.APIKeyAuth{ForwardClientIDHeader: ptr.To("x-mcp-client-id")},
		}))
		require.True(t, effective)
		require.Len(t, mc.Routes, 1)
		// Mirrors the OAuth claim-to-header bridge: the injected caller id must be
		// forwarded to backends so it reaches the MCP request-attribute plumbing.
		require.Equal(t, []string{"x-mcp-client-id"}, mc.Routes[0].ForwardHeaders)
	})

	t.Run("no client-id header configured", func(t *testing.T) {
		mc, effective := mcpConfig(newRoute(&aigv1b1.MCPRouteSecurityPolicy{
			APIKeyAuth: &egv1a1.APIKeyAuth{},
		}))
		require.True(t, effective)
		require.Len(t, mc.Routes, 1)
		require.Empty(t, mc.Routes[0].ForwardHeaders)
	})

	t.Run("empty client-id header is ignored", func(t *testing.T) {
		mc, effective := mcpConfig(newRoute(&aigv1b1.MCPRouteSecurityPolicy{
			APIKeyAuth: &egv1a1.APIKeyAuth{ForwardClientIDHeader: ptr.To("")},
		}))
		require.True(t, effective)
		require.Len(t, mc.Routes, 1)
		require.Empty(t, mc.Routes[0].ForwardHeaders)
	})

	t.Run("no security policy", func(t *testing.T) {
		mc, effective := mcpConfig(newRoute(nil))
		require.True(t, effective)
		require.Len(t, mc.Routes, 1)
		require.Empty(t, mc.Routes[0].ForwardHeaders)
	})

	t.Run("oauth and api-key both configured with the same header are not duplicated", func(t *testing.T) {
		mc, effective := mcpConfig(newRoute(&aigv1b1.MCPRouteSecurityPolicy{
			OAuth: &aigv1b1.MCPRouteOAuth{
				ClaimToHeaders: []egv1a1.ClaimToHeader{
					{Claim: "sub", Header: "x-mcp-client-id"},
				},
			},
			APIKeyAuth: &egv1a1.APIKeyAuth{ForwardClientIDHeader: ptr.To("x-mcp-client-id")},
		}))
		require.True(t, effective)
		require.Len(t, mc.Routes, 1)
		require.Equal(t, []string{"x-mcp-client-id"}, mc.Routes[0].ForwardHeaders)
	})
}

func Test_mcpConfig_OAuth(t *testing.T) {
	newRoute := func(sp *aigv1b1.MCPRouteSecurityPolicy) []aigv1b1.MCPRoute {
		return []aigv1b1.MCPRoute{{
			ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: "ns"},
			Spec: aigv1b1.MCPRouteSpec{
				BackendRefs:    []aigv1b1.MCPRouteBackendRef{{BackendObjectReference: gwapiv1.BackendObjectReference{Name: "b"}}},
				SecurityPolicy: sp,
			},
		}}
	}

	t.Run("full metadata is propagated to the proxy", func(t *testing.T) {
		mc, effective := mcpConfig(newRoute(&aigv1b1.MCPRouteSecurityPolicy{
			OAuth: &aigv1b1.MCPRouteOAuth{
				Issuer: "https://auth.example.com",
				ProtectedResourceMetadata: aigv1b1.ProtectedResourceMetadata{
					ResourceName:                      ptr.To("My MCP Tools"),
					ScopesSupported:                   []string{"read", "write"},
					ResourceSigningAlgValuesSupported: []string{"RS256"},
					ResourceDocumentation:             ptr.To("https://docs.example.com"),
					ResourcePolicyURI:                 ptr.To("https://policy.example.com"),
				},
			},
		}))
		require.True(t, effective)
		require.Equal(t, &filterapi.MCPRouteOAuthProtectedResourceMetadata{
			Issuer:                            "https://auth.example.com",
			ResourceName:                      "My MCP Tools",
			ScopesSupported:                   []string{"read", "write"},
			ResourceSigningAlgValuesSupported: []string{"RS256"},
			ResourceDocumentation:             "https://docs.example.com",
			ResourcePolicyURI:                 "https://policy.example.com",
		}, mc.Routes[0].ProtectedResourceMetadata)
		// Resource is left empty so the proxy derives it per request.
		require.Empty(t, mc.Routes[0].ProtectedResourceMetadata.Resource)
	})

	t.Run("an explicitly configured resource is carried through as an override", func(t *testing.T) {
		mc, _ := mcpConfig(newRoute(&aigv1b1.MCPRouteSecurityPolicy{
			OAuth: &aigv1b1.MCPRouteOAuth{
				Issuer: "https://auth.example.com",
				ProtectedResourceMetadata: aigv1b1.ProtectedResourceMetadata{
					Resource: "https://api.example.com/mcp",
				},
			},
		}))
		require.Equal(t, "https://api.example.com/mcp", mc.Routes[0].ProtectedResourceMetadata.Resource)
	})

	t.Run("OAuth without authorization rules still serves metadata", func(t *testing.T) {
		// The metadata document must be served whenever OAuth is configured, independently of
		// whether the route also defines authorization rules.
		mc, _ := mcpConfig(newRoute(&aigv1b1.MCPRouteSecurityPolicy{
			OAuth: &aigv1b1.MCPRouteOAuth{Issuer: "https://auth.example.com"},
		}))
		require.Nil(t, mc.Routes[0].Authorization)
		require.NotNil(t, mc.Routes[0].ProtectedResourceMetadata)
		require.Equal(t, "https://auth.example.com", mc.Routes[0].ProtectedResourceMetadata.Issuer)
	})

	t.Run("no OAuth configured", func(t *testing.T) {
		mc, _ := mcpConfig(newRoute(nil))
		require.Nil(t, mc.Routes[0].ProtectedResourceMetadata)
	})
}

func Test_mergeHeaderMutations(t *testing.T) {
	tests := []struct {
		name         string
		routeLevel   *aigv1b1.HTTPHeaderMutation
		backendLevel *aigv1b1.HTTPHeaderMutation
		expected     *aigv1b1.HTTPHeaderMutation
	}{
		{
			name:         "both nil",
			routeLevel:   nil,
			backendLevel: nil,
			expected:     nil,
		},
		{
			name:       "route nil, backend has values",
			routeLevel: nil,
			backendLevel: &aigv1b1.HTTPHeaderMutation{
				Set:    []gwapiv1.HTTPHeader{{Name: "Backend-Header", Value: "backend-value"}},
				Remove: []string{"Backend-Remove"},
			},
			expected: &aigv1b1.HTTPHeaderMutation{
				Set:    []gwapiv1.HTTPHeader{{Name: "Backend-Header", Value: "backend-value"}},
				Remove: []string{"Backend-Remove"},
			},
		},
		{
			name: "route has values, backend nil",
			routeLevel: &aigv1b1.HTTPHeaderMutation{
				Set:    []gwapiv1.HTTPHeader{{Name: "Route-Header", Value: "route-value"}},
				Remove: []string{"Route-Remove"},
			},
			backendLevel: nil,
			expected: &aigv1b1.HTTPHeaderMutation{
				Set:    []gwapiv1.HTTPHeader{{Name: "Route-Header", Value: "route-value"}},
				Remove: []string{"Route-Remove"},
			},
		},
		{
			name: "no conflicts - different headers",
			routeLevel: &aigv1b1.HTTPHeaderMutation{
				Set:    []gwapiv1.HTTPHeader{{Name: "Route-Header", Value: "route-value"}},
				Remove: []string{"Route-Remove"},
			},
			backendLevel: &aigv1b1.HTTPHeaderMutation{
				Set:    []gwapiv1.HTTPHeader{{Name: "Backend-Header", Value: "backend-value"}},
				Remove: []string{"Backend-Remove"},
			},
			expected: &aigv1b1.HTTPHeaderMutation{
				Set: []gwapiv1.HTTPHeader{
					{Name: "Backend-Header", Value: "backend-value"},
					{Name: "Route-Header", Value: "route-value"},
				},
				Remove: []string{"backend-remove", "route-remove"},
			},
		},
		{
			name: "route overrides backend for same header name",
			routeLevel: &aigv1b1.HTTPHeaderMutation{
				Set: []gwapiv1.HTTPHeader{{Name: "X-Custom", Value: "route-value"}},
			},
			backendLevel: &aigv1b1.HTTPHeaderMutation{
				Set: []gwapiv1.HTTPHeader{{Name: "X-Custom", Value: "backend-value"}},
			},
			expected: &aigv1b1.HTTPHeaderMutation{
				Set: []gwapiv1.HTTPHeader{{Name: "X-Custom", Value: "route-value"}},
			},
		},
		{
			name: "case insensitive header name conflicts",
			routeLevel: &aigv1b1.HTTPHeaderMutation{
				Set: []gwapiv1.HTTPHeader{{Name: "x-custom", Value: "route-value"}},
			},
			backendLevel: &aigv1b1.HTTPHeaderMutation{
				Set: []gwapiv1.HTTPHeader{{Name: "X-CUSTOM", Value: "backend-value"}},
			},
			expected: &aigv1b1.HTTPHeaderMutation{
				Set: []gwapiv1.HTTPHeader{{Name: "x-custom", Value: "route-value"}},
			},
		},
		{
			name: "remove operations are combined and deduplicated",
			routeLevel: &aigv1b1.HTTPHeaderMutation{
				Remove: []string{"X-Remove", "x-shared"},
			},
			backendLevel: &aigv1b1.HTTPHeaderMutation{
				Remove: []string{"X-Backend-Remove", "X-SHARED"},
			},
			expected: &aigv1b1.HTTPHeaderMutation{
				Remove: []string{"x-backend-remove", "x-remove", "x-shared"},
			},
		},
		{
			name: "complex merge scenario",
			routeLevel: &aigv1b1.HTTPHeaderMutation{
				Set: []gwapiv1.HTTPHeader{
					{Name: "X-Route-Only", Value: "route-only"},
					{Name: "X-Override", Value: "route-wins"},
				},
				Remove: []string{"X-Route-Remove", "x-shared-remove"},
			},
			backendLevel: &aigv1b1.HTTPHeaderMutation{
				Set: []gwapiv1.HTTPHeader{
					{Name: "X-Backend-Only", Value: "backend-only"},
					{Name: "x-override", Value: "backend-loses"},
				},
				Remove: []string{"X-Backend-Remove", "X-SHARED-REMOVE"},
			},
			expected: &aigv1b1.HTTPHeaderMutation{
				Set: []gwapiv1.HTTPHeader{
					{Name: "X-Backend-Only", Value: "backend-only"},
					{Name: "X-Override", Value: "route-wins"},
					{Name: "X-Route-Only", Value: "route-only"},
				},
				Remove: []string{"x-backend-remove", "x-route-remove", "x-shared-remove"},
			},
		},
		{
			name: "empty mutations",
			routeLevel: &aigv1b1.HTTPHeaderMutation{
				Set:    []gwapiv1.HTTPHeader{},
				Remove: []string{},
			},
			backendLevel: &aigv1b1.HTTPHeaderMutation{
				Set:    []gwapiv1.HTTPHeader{},
				Remove: []string{},
			},
			expected: &aigv1b1.HTTPHeaderMutation{
				Set:    nil,
				Remove: nil,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := mergeHeaderMutations(tt.routeLevel, tt.backendLevel)

			if tt.expected == nil {
				require.Nil(t, result)
				return
			}

			require.NotNil(t, result)

			if d := cmp.Diff(tt.expected, result, cmpopts.SortSlices(func(a, b gwapiv1.HTTPHeader) bool {
				return a.Name < b.Name
			}), cmpopts.SortSlices(func(a, b string) bool {
				return a < b
			})); d != "" {
				t.Errorf("mergeHeaderMutations() mismatch (-expected +got):\n%s", d)
			}
		})
	}
}

func Test_bodyMutationToFilterAPI(t *testing.T) {
	tests := []struct {
		name     string
		input    *aigv1b1.HTTPBodyMutation
		expected *filterapi.HTTPBodyMutation
	}{
		{
			name:     "nil input",
			input:    nil,
			expected: nil,
		},
		{
			name: "empty mutation",
			input: &aigv1b1.HTTPBodyMutation{
				Set:    []aigv1b1.HTTPBodyField{},
				Remove: []string{},
			},
			expected: &filterapi.HTTPBodyMutation{
				Set:    nil,
				Remove: []string{},
			},
		},
		{
			name: "only set operations",
			input: &aigv1b1.HTTPBodyMutation{
				Set: []aigv1b1.HTTPBodyField{
					{Path: "model", Value: "\"gpt-4\""},
					{Path: "temperature", Value: "0.7"},
					{Path: "max_tokens", Value: "100"},
				},
			},
			expected: &filterapi.HTTPBodyMutation{
				Set: []filterapi.HTTPBodyField{
					{Path: "model", Value: "\"gpt-4\""},
					{Path: "temperature", Value: "0.7"},
					{Path: "max_tokens", Value: "100"},
				},
				Remove: []string{},
			},
		},
		{
			name: "only remove operations",
			input: &aigv1b1.HTTPBodyMutation{
				Remove: []string{"internal_flag", "debug_mode", "temp_field"},
			},
			expected: &filterapi.HTTPBodyMutation{
				Set:    nil,
				Remove: []string{"internal_flag", "debug_mode", "temp_field"},
			},
		},
		{
			name: "both set and remove operations",
			input: &aigv1b1.HTTPBodyMutation{
				Set: []aigv1b1.HTTPBodyField{
					{Path: "service_tier", Value: "\"scale\""},
					{Path: "stream", Value: "true"},
					{Path: "metadata", Value: "{\"key\": \"value\"}"},
				},
				Remove: []string{"internal_flag", "debug"},
			},
			expected: &filterapi.HTTPBodyMutation{
				Set: []filterapi.HTTPBodyField{
					{Path: "service_tier", Value: "\"scale\""},
					{Path: "stream", Value: "true"},
					{Path: "metadata", Value: "{\"key\": \"value\"}"},
				},
				Remove: []string{"internal_flag", "debug"},
			},
		},
		{
			name: "complex json values",
			input: &aigv1b1.HTTPBodyMutation{
				Set: []aigv1b1.HTTPBodyField{
					{Path: "array_field", Value: "[1, 2, 3]"},
					{Path: "null_field", Value: "null"},
					{Path: "bool_field", Value: "false"},
					{Path: "nested_object", Value: "{\"nested\": {\"key\": \"value\"}}"},
				},
			},
			expected: &filterapi.HTTPBodyMutation{
				Set: []filterapi.HTTPBodyField{
					{Path: "array_field", Value: "[1, 2, 3]"},
					{Path: "null_field", Value: "null"},
					{Path: "bool_field", Value: "false"},
					{Path: "nested_object", Value: "{\"nested\": {\"key\": \"value\"}}"},
				},
				Remove: []string{},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := bodyMutationToFilterAPI(tt.input)
			if tt.expected == nil {
				require.Nil(t, result)
				return
			}
			require.NotNil(t, result)
			if d := cmp.Diff(tt.expected, result); d != "" {
				t.Errorf("bodyMutationToFilterAPI() mismatch (-expected +got):\n%s", d)
			}
		})
	}
}

// TestGatewayController_reconcileFilterConfigSecret_GlobalDefaults tests that
// global LLM request costs from GatewayConfig are properly included in the filter config
// when no routes override them.
func TestGatewayController_reconcileFilterConfigSecret_GlobalDefaults(t *testing.T) {
	tests := []struct {
		name                     string
		globalCosts              []aigv1b1.LLMRequestCost
		routes                   []aigv1b1.AIGatewayRoute
		expectedGlobalCosts      []filterapi.GlobalLLMRequestCost
		expectedRouteScopedCosts []filterapi.LLMRequestCost
	}{
		{
			name: "global defaults only, no routes",
			globalCosts: []aigv1b1.LLMRequestCost{
				{MetadataKey: "billing_charges", Type: aigv1b1.LLMRequestCostTypeInputToken},
			},
			routes: []aigv1b1.AIGatewayRoute{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "route1", Namespace: "ns"},
					Spec: aigv1b1.AIGatewayRouteSpec{
						Rules: []aigv1b1.AIGatewayRouteRule{
							{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "backend1"}}},
						},
					},
				},
			},
			expectedGlobalCosts: []filterapi.GlobalLLMRequestCost{
				{MetadataKey: "billing_charges", Type: filterapi.LLMRequestCostTypeInputToken},
			},
			expectedRouteScopedCosts: nil, // No route-scoped costs
		},
		{
			name: "global defaults with route override",
			globalCosts: []aigv1b1.LLMRequestCost{
				{MetadataKey: "billing_charges", Type: aigv1b1.LLMRequestCostTypeInputToken},
				{MetadataKey: "total_tokens", Type: aigv1b1.LLMRequestCostTypeTotalToken},
			},
			routes: []aigv1b1.AIGatewayRoute{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "premium-route", Namespace: "ns"},
					Spec: aigv1b1.AIGatewayRouteSpec{
						Rules: []aigv1b1.AIGatewayRouteRule{
							{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "backend1"}}},
						},
						LLMRequestCosts: []aigv1b1.LLMRequestCost{
							{MetadataKey: "billing_charges", Type: aigv1b1.LLMRequestCostTypeOutputToken}, // Override global
						},
					},
				},
			},
			expectedGlobalCosts: []filterapi.GlobalLLMRequestCost{
				{MetadataKey: "billing_charges", Type: filterapi.LLMRequestCostTypeInputToken},
				{MetadataKey: "total_tokens", Type: filterapi.LLMRequestCostTypeTotalToken},
			},
			expectedRouteScopedCosts: []filterapi.LLMRequestCost{
				{MetadataKey: "billing_charges", RouteName: "ns/premium-route", Type: filterapi.LLMRequestCostTypeOutputToken},
			},
		},
		{
			name: "multiple routes with different overrides",
			globalCosts: []aigv1b1.LLMRequestCost{
				{MetadataKey: "billing_charges", Type: aigv1b1.LLMRequestCostTypeInputToken},
			},
			routes: []aigv1b1.AIGatewayRoute{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "free-route", Namespace: "ns"},
					Spec: aigv1b1.AIGatewayRouteSpec{
						Rules: []aigv1b1.AIGatewayRouteRule{
							{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "backend1"}}},
						},
						LLMRequestCosts: []aigv1b1.LLMRequestCost{
							{MetadataKey: "billing_charges", Type: aigv1b1.LLMRequestCostTypeCEL, CEL: ptr.To("0")}, // Free
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "standard-route", Namespace: "ns"},
					Spec: aigv1b1.AIGatewayRouteSpec{
						Rules: []aigv1b1.AIGatewayRouteRule{
							{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "backend1"}}},
						},
						// No override - will use global default
					},
				},
			},
			expectedGlobalCosts: []filterapi.GlobalLLMRequestCost{
				{MetadataKey: "billing_charges", Type: filterapi.LLMRequestCostTypeInputToken},
			},
			expectedRouteScopedCosts: []filterapi.LLMRequestCost{
				{MetadataKey: "billing_charges", RouteName: "ns/free-route", Type: filterapi.LLMRequestCostTypeCEL, CEL: "0"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := requireNewFakeClientWithIndexes(t)
			kube := fake2.NewClientset()
			ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zap.Options{Development: true, Level: zapcore.DebugLevel})))
			c := newTestGatewayController(fakeClient, kube, ctrl.Log, "envoy-gateway-system",
				"docker.io/envoyproxy/ai-gateway-extproc:latest", "info", false, nil, true)

			const gwNamespace = "ns"

			// Create AIServiceBackend
			backend := &aigv1b1.AIServiceBackend{
				ObjectMeta: metav1.ObjectMeta{Name: "backend1", Namespace: gwNamespace},
				Spec: aigv1b1.AIServiceBackendSpec{
					BackendRef: gwapiv1.BackendObjectReference{Name: "some-backend", Namespace: ptr.To[gwapiv1.Namespace](gwNamespace)},
				},
			}
			err := fakeClient.Create(t.Context(), backend)
			require.NoError(t, err)

			const someNamespace = "some-namespace"
			effective, err := c.reconcileFilterConfigSecret(t.Context(), "gw", gwNamespace, someNamespace, tt.routes, nil, "test-uuid", tt.globalCosts, nil)
			require.NoError(t, err)
			require.True(t, effective)

			fc := requireFilterConfigFromBundle(t, kube, someNamespace, "gw", gwNamespace)

			// Compare global costs (order-agnostic)
			if diff := cmp.Diff(tt.expectedGlobalCosts, fc.GlobalLLMRequestCosts,
				cmpopts.SortSlices(func(a, b filterapi.GlobalLLMRequestCost) bool {
					return a.MetadataKey < b.MetadataKey
				})); diff != "" {
				t.Errorf("GlobalLLMRequestCosts mismatch (-want +got):\n%s", diff)
			}

			// Compare route-scoped costs (order-agnostic)
			requireLLMRequestCostsEqual(t, tt.expectedRouteScopedCosts, fc.LLMRequestCosts)
		})
	}
}

func Test_mergeBodyMutations(t *testing.T) {
	tests := []struct {
		name         string
		routeLevel   *aigv1b1.HTTPBodyMutation
		backendLevel *aigv1b1.HTTPBodyMutation
		expected     *aigv1b1.HTTPBodyMutation
	}{
		{
			name:         "both nil",
			routeLevel:   nil,
			backendLevel: nil,
			expected:     nil,
		},
		{
			name:       "route nil, backend has values",
			routeLevel: nil,
			backendLevel: &aigv1b1.HTTPBodyMutation{
				Set:    []aigv1b1.HTTPBodyField{{Path: "backend_field", Value: "\"backend-value\""}},
				Remove: []string{"backend_remove"},
			},
			expected: &aigv1b1.HTTPBodyMutation{
				Set:    []aigv1b1.HTTPBodyField{{Path: "backend_field", Value: "\"backend-value\""}},
				Remove: []string{"backend_remove"},
			},
		},
		{
			name: "route has values, backend nil",
			routeLevel: &aigv1b1.HTTPBodyMutation{
				Set:    []aigv1b1.HTTPBodyField{{Path: "route_field", Value: "\"route-value\""}},
				Remove: []string{"route_remove"},
			},
			backendLevel: nil,
			expected: &aigv1b1.HTTPBodyMutation{
				Set:    []aigv1b1.HTTPBodyField{{Path: "route_field", Value: "\"route-value\""}},
				Remove: []string{"route_remove"},
			},
		},
		{
			name: "no conflicts - different fields",
			routeLevel: &aigv1b1.HTTPBodyMutation{
				Set:    []aigv1b1.HTTPBodyField{{Path: "route_field", Value: "\"route-value\""}},
				Remove: []string{"route_remove"},
			},
			backendLevel: &aigv1b1.HTTPBodyMutation{
				Set:    []aigv1b1.HTTPBodyField{{Path: "backend_field", Value: "\"backend-value\""}},
				Remove: []string{"backend_remove"},
			},
			expected: &aigv1b1.HTTPBodyMutation{
				Set: []aigv1b1.HTTPBodyField{
					{Path: "backend_field", Value: "\"backend-value\""},
					{Path: "route_field", Value: "\"route-value\""},
				},
				Remove: []string{"backend_remove", "route_remove"},
			},
		},
		{
			name: "route overrides backend for same field path",
			routeLevel: &aigv1b1.HTTPBodyMutation{
				Set: []aigv1b1.HTTPBodyField{{Path: "service_tier", Value: "\"route-value\""}},
			},
			backendLevel: &aigv1b1.HTTPBodyMutation{
				Set: []aigv1b1.HTTPBodyField{{Path: "service_tier", Value: "\"backend-value\""}},
			},
			expected: &aigv1b1.HTTPBodyMutation{
				Set: []aigv1b1.HTTPBodyField{{Path: "service_tier", Value: "\"route-value\""}},
			},
		},
		{
			name: "remove operations are combined and deduplicated",
			routeLevel: &aigv1b1.HTTPBodyMutation{
				Remove: []string{"field1", "shared_field"},
			},
			backendLevel: &aigv1b1.HTTPBodyMutation{
				Remove: []string{"field2", "shared_field"},
			},
			expected: &aigv1b1.HTTPBodyMutation{
				Remove: []string{"field1", "field2", "shared_field"},
			},
		},
		{
			name: "complex merge scenario",
			routeLevel: &aigv1b1.HTTPBodyMutation{
				Set: []aigv1b1.HTTPBodyField{
					{Path: "route_only", Value: "\"route-only\""},
					{Path: "override_field", Value: "\"route-wins\""},
					{Path: "temperature", Value: "0.8"},
				},
				Remove: []string{"route_remove", "shared_remove"},
			},
			backendLevel: &aigv1b1.HTTPBodyMutation{
				Set: []aigv1b1.HTTPBodyField{
					{Path: "backend_only", Value: "\"backend-only\""},
					{Path: "override_field", Value: "\"backend-loses\""},
					{Path: "max_tokens", Value: "100"},
				},
				Remove: []string{"backend_remove", "shared_remove"},
			},
			expected: &aigv1b1.HTTPBodyMutation{
				Set: []aigv1b1.HTTPBodyField{
					{Path: "backend_only", Value: "\"backend-only\""},
					{Path: "max_tokens", Value: "100"},
					{Path: "override_field", Value: "\"route-wins\""},
					{Path: "route_only", Value: "\"route-only\""},
					{Path: "temperature", Value: "0.8"},
				},
				Remove: []string{"backend_remove", "route_remove", "shared_remove"},
			},
		},
		{
			name: "empty mutations",
			routeLevel: &aigv1b1.HTTPBodyMutation{
				Set:    []aigv1b1.HTTPBodyField{},
				Remove: []string{},
			},
			backendLevel: &aigv1b1.HTTPBodyMutation{
				Set:    []aigv1b1.HTTPBodyField{},
				Remove: []string{},
			},
			expected: &aigv1b1.HTTPBodyMutation{
				Set:    nil,
				Remove: nil,
			},
		},
		{
			name: "different json value types",
			routeLevel: &aigv1b1.HTTPBodyMutation{
				Set: []aigv1b1.HTTPBodyField{
					{Path: "string_field", Value: "\"string-value\""},
					{Path: "number_field", Value: "42"},
				},
			},
			backendLevel: &aigv1b1.HTTPBodyMutation{
				Set: []aigv1b1.HTTPBodyField{
					{Path: "bool_field", Value: "true"},
					{Path: "object_field", Value: "{\"key\": \"value\"}"},
					{Path: "array_field", Value: "[1, 2, 3]"},
					{Path: "null_field", Value: "null"},
				},
			},
			expected: &aigv1b1.HTTPBodyMutation{
				Set: []aigv1b1.HTTPBodyField{
					{Path: "array_field", Value: "[1, 2, 3]"},
					{Path: "bool_field", Value: "true"},
					{Path: "null_field", Value: "null"},
					{Path: "number_field", Value: "42"},
					{Path: "object_field", Value: "{\"key\": \"value\"}"},
					{Path: "string_field", Value: "\"string-value\""},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := mergeBodyMutations(tt.routeLevel, tt.backendLevel)
			if tt.expected == nil {
				require.Nil(t, result)
				return
			}
			require.NotNil(t, result)
			if d := cmp.Diff(tt.expected, result, cmpopts.SortSlices(func(a, b aigv1b1.HTTPBodyField) bool {
				return a.Path < b.Path
			}), cmpopts.SortSlices(func(a, b string) bool {
				return a < b
			})); d != "" {
				t.Errorf("mergeBodyMutations() mismatch (-expected +got):\n%s", d)
			}
		})
	}
}

func TestGatewayController_getObjectsForGatewayNamespaceInconsistency(t *testing.T) {
	const gwName, gwNamespace, egNamespace = "gw", "ns", "envoy-gateway-system"
	labels := map[string]string{
		egOwningGatewayNameLabel:      gwName,
		egOwningGatewayNamespaceLabel: gwNamespace,
	}
	gw := &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: gwName, Namespace: gwNamespace}}

	kube := fake2.NewClientset()
	c := newTestGatewayController(requireNewFakeClientWithIndexes(t), kube, ctrl.Log, egNamespace,
		"docker.io/envoyproxy/ai-gateway-extproc:latest", "info", false, nil, true)

	// Place a pod in the gateway namespace and a pod in the envoy-gateway namespace so that
	// objects are found in two distinct namespaces, which should trigger the error.
	for _, ns := range []string{gwNamespace, egNamespace} {
		_, err := kube.CoreV1().Pods(ns).Create(t.Context(), &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pod-" + ns, Namespace: ns, Labels: labels},
		}, metav1.CreateOptions{})
		require.NoError(t, err)
	}

	_, _, _, _, err := c.getObjectsForGateway(t.Context(), gw)
	require.Error(t, err)
	require.Contains(t, err.Error(), "found gateway-labeled objects in multiple namespaces")
}

func TestGatewayController_getObjectsForGatewaySameNamespace(t *testing.T) {
	const gwName, ns = "gw", "shared"
	labels := map[string]string{
		egOwningGatewayNameLabel:      gwName,
		egOwningGatewayNamespaceLabel: ns,
	}
	gw := &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: gwName, Namespace: ns}}

	kube := fake2.NewClientset()
	c := newTestGatewayController(requireNewFakeClientWithIndexes(t), kube, ctrl.Log, ns,
		"docker.io/envoyproxy/ai-gateway-extproc:latest", "info", false, nil, true)

	_, err := kube.CoreV1().Pods(ns).Create(t.Context(), &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pod-1", Namespace: ns, Labels: labels},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = kube.AppsV1().Deployments(ns).Create(t.Context(), &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "dep-1", Namespace: ns, Labels: labels},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	namespace, pods, deployments, _, err := c.getObjectsForGateway(t.Context(), gw)
	require.NoError(t, err)
	require.Equal(t, ns, namespace)
	require.Len(t, pods, 1)
	require.Len(t, deployments, 1)
}

func TestGatewayController_stampGatewayConfigHash(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexes(t)
	c := newTestGatewayController(fakeClient, fake2.NewClientset(), logr.Discard(), "ns", "img", "info", false, nil, true)
	gw := &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "ns"}}
	require.NoError(t, fakeClient.Create(t.Context(), gw))

	gwConfig := &aigv1b1.GatewayConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "gwconfig", Namespace: "ns"},
		Spec: aigv1b1.GatewayConfigSpec{
			ExtProc: &aigv1b1.GatewayConfigExtProc{
				MetadataForwardingNamespaces: []string{"envoy.filters.http.ext_authz"},
			},
		},
	}
	require.NoError(t, c.stampGatewayConfigHash(t.Context(), gw, gwConfig))
	var stored gwapiv1.Gateway
	require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(gw), &stored))
	first := stored.Annotations[gatewayConfigHashAnnotationKey]
	require.Len(t, first, 16)

	// Same spec: no change.
	require.NoError(t, c.stampGatewayConfigHash(t.Context(), &stored, gwConfig))
	var again gwapiv1.Gateway
	require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(gw), &again))
	require.Equal(t, first, again.Annotations[gatewayConfigHashAnnotationKey])

	// Spec change: hash changes, so Envoy Gateway sees a Gateway update and re-translates.
	gwConfig.Spec.ExtProc.MetadataForwardingNamespaces = []string{"other.ns"}
	require.NoError(t, c.stampGatewayConfigHash(t.Context(), &again, gwConfig))
	var changed gwapiv1.Gateway
	require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(gw), &changed))
	require.NotEqual(t, first, changed.Annotations[gatewayConfigHashAnnotationKey])

	// Config no longer referenced: annotation removed.
	require.NoError(t, c.stampGatewayConfigHash(t.Context(), &changed, nil))
	var cleared gwapiv1.Gateway
	require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(gw), &cleared))
	require.NotContains(t, cleared.Annotations, gatewayConfigHashAnnotationKey)
}

func TestGatewayController_warnUndeclaredMetadataNamespaces(t *testing.T) {
	var logged []string
	logger := funcr.New(func(_, args string) { logged = append(logged, args) }, funcr.Options{})
	c := newTestGatewayController(requireNewFakeClientWithIndexes(t), fake2.NewClientset(), logger, "ns", "img", "info", false, nil, true)
	ec := &filterapi.Config{Backends: []filterapi.Backend{
		{Name: "no-auth"},
		{Name: "declared", Auth: &filterapi.BackendAuth{CredentialOverride: &filterapi.CredentialOverride{DynamicMetadataNamespace: "declared.ns"}}},
		{Name: "undeclared-a", Auth: &filterapi.BackendAuth{CredentialOverride: &filterapi.CredentialOverride{DynamicMetadataNamespace: "missing.ns"}}},
		// Same namespace again: one line, naming both backends.
		{Name: "undeclared-b", Auth: &filterapi.BackendAuth{CredentialOverride: &filterapi.CredentialOverride{DynamicMetadataNamespace: "missing.ns"}}},
		{Name: "undeclared-c", Auth: &filterapi.BackendAuth{CredentialOverride: &filterapi.CredentialOverride{DynamicMetadataNamespace: "other-missing.ns"}}},
		// A header-sourced override has no namespace to declare.
		{Name: "header", Auth: &filterapi.BackendAuth{CredentialOverride: &filterapi.CredentialOverride{HeaderName: "x-tenant-key"}}},
	}}

	c.warnUndeclaredMetadataNamespaces(ec, []string{"declared.ns"}, "gw", "ns")
	require.Len(t, logged, 2)
	require.Contains(t, logged[0], `"namespace"="missing.ns"`)
	// Every backend reading the namespace is named, not just the first.
	require.Contains(t, logged[0], "undeclared-a")
	require.Contains(t, logged[0], "undeclared-b")
	require.Contains(t, logged[1], `"namespace"="other-missing.ns"`)
	require.Contains(t, logged[1], "undeclared-c")

	// Everything declared: silent.
	logged = nil
	c.warnUndeclaredMetadataNamespaces(ec, []string{"declared.ns", "missing.ns", "other-missing.ns"}, "gw", "ns")
	require.Empty(t, logged)
}

func TestGatewayController_annotateGatewayPods_StaleSideCarDuringRollout(t *testing.T) {
	const (
		egNamespace = "envoy-gateway-system"
		oldImage    = "ai-gateway-extproc:v1"
		newImage    = "ai-gateway-extproc:v2"
		logLevel    = "info"
	)
	labels := map[string]string{
		egOwningGatewayNameLabel:      "gw",
		egOwningGatewayNamespaceLabel: "ns",
	}
	ready := corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}
	notReady := corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}}
	// The extproc of a pod the old controller injected exits on the new filter config and restarts.
	crashLooping := corev1.PodStatus{
		Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}},
		InitContainerStatuses: []corev1.ContainerStatus{{
			Name:                 extProcContainerName,
			RestartCount:         3,
			State:                corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
			LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}},
		}},
	}
	// Exited once and not restarted yet.
	firstExit := corev1.PodStatus{
		Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}},
		InitContainerStatuses: []corev1.ContainerStatus{{
			Name:  extProcContainerName,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}},
		}},
	}
	newPod := func(name, image string, status corev1.PodStatus) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: egNamespace, Labels: labels, UID: k8stypes.UID(name)},
			Spec: corev1.PodSpec{InitContainers: []corev1.Container{
				{Name: extProcContainerName, Image: image, Args: []string{"-logLevel", logLevel}},
			}},
			Status: status,
		}
	}
	// A replica started before the cluster reached Kubernetes 1.33 injects extproc
	// as a regular container, while this controller runs in sidecar mode.
	crashLoopingAsContainer := corev1.PodStatus{
		Conditions: crashLooping.Conditions,
		ContainerStatuses: []corev1.ContainerStatus{
			{Name: "envoy", Ready: true},
			crashLooping.InitContainerStatuses[0],
		},
	}
	newPodWithContainer := func(name, image string, status corev1.PodStatus) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: egNamespace, Labels: labels, UID: k8stypes.UID(name)},
			Spec: corev1.PodSpec{Containers: []corev1.Container{
				{Name: "envoy"},
				{Name: extProcContainerName, Image: image, Args: []string{"-logLevel", logLevel}},
			}},
			Status: status,
		}
	}
	// The Envoy deployment is mid-rollout: three pods, one of them updated.
	rollingDeployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "envoy", Namespace: egNamespace, Labels: labels, Generation: 2},
		Spec:       appsv1.DeploymentSpec{Replicas: ptr.To(int32(2))},
		Status:     appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 3, UpdatedReplicas: 1, ReadyReplicas: 2},
	}

	// deletedPods returns the names of the pods the controller asked the clientset to delete.
	deletedPods := func(kube *fake2.Clientset) []string {
		var names []string
		for _, a := range kube.Actions() {
			if del, ok := a.(k8stesting.DeleteAction); ok && a.Matches("delete", "pods") {
				names = append(names, del.GetName())
			}
		}
		return names
	}

	for _, tc := range []struct {
		name        string
		pod         *corev1.Pod
		wantDeleted bool
	}{
		{name: "crash-looping with the old image is deleted", pod: newPod("stale", oldImage, crashLooping), wantDeleted: true},
		{name: "exited once with the old image is deleted", pod: newPod("exited", oldImage, firstExit), wantDeleted: true},
		{name: "starting with the old image is kept", pod: newPod("starting-old", oldImage, notReady)},
		{name: "ready with the old image is left to the rollout", pod: newPod("serving", oldImage, ready)},
		{name: "crash-looping with the current image is kept", pod: newPod("crashing-new", newImage, crashLooping)},
		{name: "not ready with the current image is kept", pod: newPod("starting", newImage, notReady)},
		{name: "crash-looping old image as a regular container is deleted", pod: newPodWithContainer("stale-container", oldImage, crashLoopingAsContainer), wantDeleted: true},
		{name: "crash-looping current image as a regular container is kept", pod: newPodWithContainer("crashing-new-container", newImage, crashLoopingAsContainer)},
		{name: "without an extproc container is kept", pod: &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "plain", Namespace: egNamespace, Labels: labels, UID: "plain"},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "envoy"}}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kube := fake2.NewClientset()
			c := newTestGatewayController(requireNewFakeClientWithIndexes(t), kube, ctrl.Log, egNamespace,
				newImage, logLevel, false, nil, true)
			_, err := kube.CoreV1().Pods(egNamespace).Create(t.Context(), tc.pod, metav1.CreateOptions{})
			require.NoError(t, err)

			result, err := c.annotateGatewayPods(t.Context(), []corev1.Pod{*tc.pod},
				[]appsv1.Deployment{*rollingDeployment}, nil, "some-uuid", true, false, newImage, "")
			require.NoError(t, err)
			// A deleted pod requeues from the stale-pod branch, a kept pod from the rollout branch.
			require.Equal(t, ctrl.Result{RequeueAfter: 5 * time.Second}, result)

			if tc.wantDeleted {
				require.Equal(t, []string{tc.pod.Name}, deletedPods(kube))
			} else {
				require.Empty(t, deletedPods(kube))
			}
		})
	}

	t.Run("pod already gone is not an error", func(t *testing.T) {
		kube := fake2.NewClientset()
		c := newTestGatewayController(requireNewFakeClientWithIndexes(t), kube, ctrl.Log, egNamespace,
			newImage, logLevel, false, nil, true)
		result, err := c.annotateGatewayPods(t.Context(), []corev1.Pod{*newPod("gone", oldImage, crashLooping)},
			[]appsv1.Deployment{*rollingDeployment}, nil, "some-uuid", true, false, newImage, "")
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{RequeueAfter: 5 * time.Second}, result)

		require.Equal(t, []string{"gone"}, deletedPods(kube))
	})
}

func TestGatewayController_reconcileFilterConfigSecret_ConditionalMutations(t *testing.T) {
	const gwNamespace = "ns"
	const someNamespace = "some-namespace"

	// parseFilterConfig reconciles the filter config and parses the resulting secret bundle
	// into a filterapi.Config for assertions.
	parseFilterConfig := func(t *testing.T, c *GatewayController, kube kubernetes.Interface, routes []aigv1b1.AIGatewayRoute) *filterapi.Config {
		t.Helper()
		configName := FilterConfigBundleIndexSecretName("gw", gwNamespace)
		effective, err := c.reconcileFilterConfigSecret(t.Context(), "gw", gwNamespace, someNamespace, routes, nil, "foouuid", nil, nil)
		require.NoError(t, err)
		require.True(t, effective)
		secret, err := kube.CoreV1().Secrets(someNamespace).Get(t.Context(), configName, metav1.GetOptions{})
		require.NoError(t, err)
		indexRaw := ""
		if b, exists := secret.Data[FilterConfigBundleIndexKey]; exists {
			indexRaw = string(b)
		} else if s, exists := secret.StringData[FilterConfigBundleIndexKey]; exists {
			indexRaw = s
		}
		require.NotEmpty(t, indexRaw)
		index, err := filterapi.UnmarshalConfigBundleIndex([]byte(indexRaw))
		require.NoError(t, err)
		cfg, err := filterapi.ReassembleBundleConfig(index, func(part filterapi.ConfigBundlePart) ([]byte, error) {
			partSecret, getErr := kube.CoreV1().Secrets(someNamespace).Get(t.Context(), part.Name, metav1.GetOptions{})
			if getErr != nil {
				return nil, getErr
			}
			if b, exists := partSecret.Data[FilterConfigBundlePartKey]; exists {
				return b, nil
			}
			if b, exists := partSecret.StringData[FilterConfigBundlePartKey]; exists {
				return []byte(b), nil
			}
			return nil, fmt.Errorf("missing key %q in part secret %s", FilterConfigBundlePartKey, part.Name)
		})
		require.NoError(t, err)
		return cfg
	}

	t.Run("ok", func(t *testing.T) {
		fakeClient := requireNewFakeClientWithIndexes(t)
		kube := fake2.NewClientset()
		ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zap.Options{Development: true, Level: zapcore.DebugLevel})))
		c := newTestGatewayController(fakeClient, kube, ctrl.Log, "envoy-gateway-system",
			"docker.io/envoyproxy/ai-gateway-extproc:latest", "info", false, nil, true)

		err := fakeClient.Create(t.Context(), &aigv1b1.AIServiceBackend{
			ObjectMeta: metav1.ObjectMeta{Name: "test-backend", Namespace: gwNamespace},
			Spec: aigv1b1.AIServiceBackendSpec{
				BackendRef: gwapiv1.BackendObjectReference{Name: "some-backend", Namespace: ptr.To[gwapiv1.Namespace](gwNamespace)},
			},
		})
		require.NoError(t, err)

		routes := []aigv1b1.AIGatewayRoute{
			{
				ObjectMeta: metav1.ObjectMeta{Name: "route-with-conditional-mutations", Namespace: gwNamespace},
				Spec: aigv1b1.AIGatewayRouteSpec{
					Rules: []aigv1b1.AIGatewayRouteRule{
						{
							BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{
								Name:         "test-backend",
								BodyMutation: &aigv1b1.HTTPBodyMutation{Remove: []string{"serviceTier"}},
								ConditionalMutations: []aigv1b1.ConditionalMutation{{
									Name:           "flex",
									When:           "upstream.attempt <= 2",
									HeaderMutation: &aigv1b1.HTTPHeaderMutation{Set: []gwapiv1.HTTPHeader{{Name: "X-Service-Tier", Value: "flex"}}},
									BodyMutation:   &aigv1b1.HTTPBodyMutation{Set: []aigv1b1.HTTPBodyField{{Path: "serviceTier", Value: `{"type":"flex"}`}}},
								}},
							}},
						},
					},
				},
			},
		}

		fc := parseFilterConfig(t, c, kube, routes)
		require.Len(t, fc.Backends, 1)
		b := fc.Backends[0]
		// The regular body mutation is on the backend as usual.
		require.Equal(t, []string{"serviceTier"}, b.BodyMutation.Remove)
		// The conditional mutation keeps its order and its header names are lower-cased.
		require.Len(t, b.ConditionalMutations, 1)
		cm := b.ConditionalMutations[0]
		require.Equal(t, "flex", cm.Name)
		require.Equal(t, "upstream.attempt <= 2", cm.When)
		require.Equal(t, "x-service-tier", cm.HeaderMutation.Set[0].Name)
		require.Equal(t, "flex", cm.HeaderMutation.Set[0].Value)
		require.Equal(t, "serviceTier", cm.BodyMutation.Set[0].Path)
		require.JSONEq(t, `{"type":"flex"}`, cm.BodyMutation.Set[0].Value)
	})

	t.Run("invalid CEL expression in conditionalMutations fails the reconcile", func(t *testing.T) {
		fakeClient := requireNewFakeClientWithIndexes(t)
		kube := fake2.NewClientset()
		ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zap.Options{Development: true, Level: zapcore.DebugLevel})))
		c := newTestGatewayController(fakeClient, kube, ctrl.Log, "envoy-gateway-system",
			"docker.io/envoyproxy/ai-gateway-extproc:latest", "info", false, nil, true)

		err := fakeClient.Create(t.Context(), &aigv1b1.AIServiceBackend{
			ObjectMeta: metav1.ObjectMeta{Name: "test-backend", Namespace: gwNamespace},
			Spec: aigv1b1.AIServiceBackendSpec{
				BackendRef: gwapiv1.BackendObjectReference{Name: "some-backend", Namespace: ptr.To[gwapiv1.Namespace](gwNamespace)},
			},
		})
		require.NoError(t, err)

		routes := []aigv1b1.AIGatewayRoute{
			{
				ObjectMeta: metav1.ObjectMeta{Name: "route-with-invalid-conditional-cel", Namespace: gwNamespace},
				Spec: aigv1b1.AIGatewayRouteSpec{
					Rules: []aigv1b1.AIGatewayRouteRule{
						{
							BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{
								Name: "test-backend",
								ConditionalMutations: []aigv1b1.ConditionalMutation{{
									Name: "typo",
									When: "upstream.priority == 0",
								}},
							}},
						},
					},
				},
			},
		}

		_, err = c.reconcileFilterConfigSecret(t.Context(), "gw", gwNamespace, someNamespace, routes, nil, "foouuid", nil, nil)
		require.Error(t, err)
		require.Contains(t, err.Error(), `invalid CEL expression in conditionalMutations[typo]`)
	})
}
