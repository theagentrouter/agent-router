// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	gwapiv1a2 "sigs.k8s.io/gateway-api/apis/v1alpha2"

	aigv1a1 "github.com/envoyproxy/ai-gateway/api/v1alpha1"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
)

// Two QuotaPolicies define the same model on the same AIServiceBackend (b2).
// The rate limit service config keeps a-policy's limit (alphabetically first,
// getMergedConfigsLocked + MergeDescriptors), and the docs say a-policy takes
// precedence. The cost expression injected for (model, b2) must therefore be
// a-policy's, every time.
func TestQuotaCostExpressionFollowsPolicyPrecedence(t *testing.T) {
	model := "m"
	aExpr := "input_tokens"       // a-policy: charge input tokens only
	zExpr := "output_tokens * 6u" // z-policy: charge output tokens 6x
	ref := func(n string) gwapiv1a2.NamespacedPolicyTargetReference {
		return gwapiv1a2.NamespacedPolicyTargetReference{Group: aiServiceBackendGroup, Kind: aiServiceBackendKind, Name: gwapiv1a2.ObjectName(n)}
	}
	counts := map[string]int{}
	const runs = 200
	for i := 0; i < runs; i++ {
		fakeClient := requireNewFakeClientWithIndexesForQuotaPolicy(t)
		c := &GatewayController{client: fakeClient, logger: ctrl.Log, referenceGrantValidator: newReferenceGrantValidator(fakeClient)}
		require.NoError(t, fakeClient.Create(t.Context(), &aigv1a1.QuotaPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "a-policy", Namespace: "ns"},
			Spec: aigv1a1.QuotaPolicySpec{
				TargetRefs:     []gwapiv1a2.NamespacedPolicyTargetReference{ref("b2")},
				PerModelQuotas: []aigv1a1.PerModelQuota{{ModelName: &model, Quota: aigv1a1.QuotaDefinition{CostExpression: &aExpr, DefaultBucket: aigv1a1.QuotaValue{Limit: 1000, Duration: "1h"}}}},
			},
		}))
		require.NoError(t, fakeClient.Create(t.Context(), &aigv1a1.QuotaPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "z-policy", Namespace: "ns"},
			Spec: aigv1a1.QuotaPolicySpec{
				TargetRefs:     []gwapiv1a2.NamespacedPolicyTargetReference{ref("b1"), ref("b2")},
				PerModelQuotas: []aigv1a1.PerModelQuota{{ModelName: &model, Quota: aigv1a1.QuotaDefinition{CostExpression: &zExpr, DefaultBucket: aigv1a1.QuotaValue{Limit: 5000, Duration: "1h"}}}},
			},
		}))
		cfg := &filterapi.Config{Backends: []filterapi.Backend{
			{AIServiceBackendName: "ns/b1", ModelNameOverride: model},
			{AIServiceBackendName: "ns/b2", ModelNameOverride: model},
		}}
		c.injectQuotaPolicyCostExpressions(t.Context(), cfg, map[string]struct{}{}, "ns/route")
		for _, rc := range cfg.LLMRequestCosts {
			if rc.Backend == "ns/b2" {
				counts[rc.CEL]++
			}
		}
	}
	t.Logf("cost expression injected for (m, ns/b2) over %d reconciles: %v", runs, counts)
	require.Equal(t, runs, counts[aExpr], "b2 should always be charged with a-policy's expression")
}
