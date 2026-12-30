// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package internalapi

import (
	"crypto/sha256"
	stdjson "encoding/json" //nolint:depguard // The revision must use deterministic map ordering.
	"fmt"

	egv1a1 "github.com/envoyproxy/gateway/api/v1alpha1"

	ai "github.com/envoyproxy/ai-gateway/api/v1beta1"
)

const RouteAuthorizationContext = "ai-gateway.envoyproxy.io/ext-auth-revision"

const (
	ExtAuthSelectorBodyLimit = 64 << 10
	ExtAuthPublicModel       = "ext_auth_public_model"
)

func RouteAuthorizationRevision(namespace, route string, auth *ai.RouteExtAuth) (string, error) {
	raw, err := stdjson.Marshal(auth)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s/%s/%x", namespace, route, sha256.Sum256(raw)), nil
}

// MarkRouteExtAuth binds the gateway-resolved service to the exact desired route policy.
func MarkRouteExtAuth(namespace, route string, auth *ai.RouteExtAuth) (*egv1a1.ExtAuth, error) {
	revision, err := RouteAuthorizationRevision(namespace, route, auth)
	if err != nil {
		return nil, err
	}
	out := auth.ExtAuth.DeepCopy()
	for _, v := range out.ContextExtensions {
		if v != nil && v.Name == RouteAuthorizationContext {
			return nil, fmt.Errorf("reserved external authorization context extension %q", v.Name)
		}
	}
	out.ContextExtensions = append(out.ContextExtensions, &egv1a1.ContextExtension{Name: RouteAuthorizationContext, Type: egv1a1.ContextExtensionValueTypeValue, Value: &revision})
	return out, nil
}
