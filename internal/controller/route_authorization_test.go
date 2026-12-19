// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package controller

import (
	"testing"

	egv1a1 "github.com/envoyproxy/gateway/api/v1alpha1"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	ai "github.com/envoyproxy/ai-gateway/api/v1beta1"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
)

func TestReconcileModelRouteExtAuth(t *testing.T) {
	ctx := t.Context()
	c := fake.NewClientBuilder().WithScheme(Scheme).Build()
	a := &ai.RouteExtAuth{ExtAuth: egv1a1.ExtAuth{HTTP: &egv1a1.HTTPExtAuthService{}}, Matches: []ai.AuthorizationMatch{{Models: []string{"model-a"}}}}
	owner := &ai.AIGatewayRoute{ObjectMeta: metav1.ObjectMeta{Name: "models", Namespace: "default", UID: "owner"}, Spec: ai.AIGatewayRouteSpec{SecurityPolicy: &ai.ModelRouteSecurityPolicy{ExtAuth: a}}}
	route := &gwapiv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Name: owner.Name, Namespace: owner.Namespace}}
	require.ErrorContains(t, syncRouteAuthorization(ctx, c, owner, route), "not controlled")
	require.NoError(t, controllerutil.SetControllerReference(owner, route, Scheme))
	sync := func() { t.Helper(); require.NoError(t, syncRouteAuthorization(ctx, c, owner, route)) }
	sync()
	var policies egv1a1.SecurityPolicyList
	require.NoError(t, c.List(ctx, &policies))
	require.Len(t, policies.Items, 1)
	policy := &policies.Items[0]
	require.True(t, metav1.IsControlledBy(policy, owner))
	require.Equal(t, egv1a1.StrategicMerge, *policy.Spec.MergeType)
	require.EqualValues(t, route.Name, policy.Spec.TargetRefs[0].Name)
	require.Equal(t, internalapi.RouteAuthorizationContext, policy.Spec.ExtAuth.ContextExtensions[0].Name)
	revision := *policy.Spec.ExtAuth.ContextExtensions[0].Value
	key := client.ObjectKeyFromObject(policy)
	version := policy.ResourceVersion
	sync()
	require.NoError(t, c.Get(ctx, key, policy))
	require.Equal(t, version, policy.ResourceVersion)
	a.Matches[0].Models = []string{"model-b"}
	sync()
	require.NoError(t, c.Get(ctx, key, policy))
	require.NotEqual(t, revision, *policy.Spec.ExtAuth.ContextExtensions[0].Value)
	owner.Spec.SecurityPolicy = nil
	sync()
	require.True(t, apierrors.IsNotFound(c.Get(ctx, key, policy)))
	sync()
}
