// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package controller

import (
	"context"
	"crypto/sha256"
	"fmt"

	egv1a1 "github.com/envoyproxy/gateway/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
)

func syncRouteAuthorization(ctx context.Context, c client.Client, owner *aigv1b1.AIGatewayRoute, route *gwapiv1.HTTPRoute) error {
	digest := sha256.Sum256([]byte(owner.Name))
	policy := &egv1a1.SecurityPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: owner.Namespace, Name: fmt.Sprintf("ai-eg-model-auth-%x", digest[:16])}}
	if owner.Spec.SecurityPolicy == nil || owner.Spec.SecurityPolicy.ExtAuth == nil {
		if err := c.Get(ctx, client.ObjectKeyFromObject(policy), policy); err != nil {
			return client.IgnoreNotFound(err)
		}
		if !metav1.IsControlledBy(policy, owner) {
			return nil
		}
		return client.IgnoreNotFound(c.Delete(ctx, policy, client.Preconditions{UID: &policy.UID, ResourceVersion: &policy.ResourceVersion}))
	}
	if !metav1.IsControlledBy(route, owner) {
		return fmt.Errorf("HTTPRoute %s is not controlled by this AIGatewayRoute", route.Name)
	}
	check, err := internalapi.MarkRouteExtAuth(route.Namespace, route.Name, owner.Spec.SecurityPolicy.ExtAuth)
	if err != nil {
		return err
	}
	_, err = controllerutil.CreateOrUpdate(ctx, c, policy, func() error {
		if policy.ResourceVersion != "" && !metav1.IsControlledBy(policy, owner) {
			return fmt.Errorf("SecurityPolicy %s is owned by another resource", policy.Name)
		}
		if ownerErr := controllerutil.SetControllerReference(owner, policy, c.Scheme()); ownerErr != nil {
			return ownerErr
		}
		policy.Spec = egv1a1.SecurityPolicySpec{ExtAuth: check, MergeType: ptr.To(egv1a1.StrategicMerge)}
		policy.Spec.TargetRefs = []gwapiv1.LocalPolicyTargetReferenceWithSectionName{{
			LocalPolicyTargetReference: gwapiv1.LocalPolicyTargetReference{
				Group: gwapiv1.GroupName, Kind: "HTTPRoute", Name: gwapiv1.ObjectName(route.Name),
			},
		}}
		return nil
	})
	return err
}
