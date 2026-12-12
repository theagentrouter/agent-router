// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package v1beta1

import egv1a1 "github.com/envoyproxy/gateway/api/v1alpha1"

// ModelRouteSecurityPolicy configures access to a model route.
type ModelRouteSecurityPolicy struct {
	// ExtAuth checks requests on this route.
	// +optional
	// +kubebuilder:validation:XValidation:rule="!has(self.recomputeRoute) || !self.recomputeRoute",message="model authorization requires a stable final route"
	// +kubebuilder:validation:XValidation:rule="!has(self.matches) || self.matches.all(r, has(r.models))",message="model matches require models"
	ExtAuth *RouteExtAuth `json:"extAuth,omitempty"`
}

// RouteExtAuth selects requests for the native external authorization service.
// +kubebuilder:validation:XValidation:rule="has(self.grpc) != has(self.http)",message="specify exactly one of grpc or http"
// +kubebuilder:validation:XValidation:rule="!has(self.bodyToExtAuth) || !has(self.bodyToExtAuth.packAsBytes) || !self.bodyToExtAuth.packAsBytes || has(self.grpc)",message="packAsBytes requires grpc"
// +kubebuilder:validation:XValidation:rule="!has(self.matches) || has(self.http)",message="matches require HTTP external authorization"
// +kubebuilder:validation:XValidation:rule="!has(self.matches) || !has(self.recomputeRoute) || !self.recomputeRoute",message="request matches require a stable final route"
type RouteExtAuth struct {
	egv1a1.ExtAuth `json:",inline"`
	// Matches selects requests to check. Any rule may match. Omit to check every request.
	// The gateway always checks requests whose identity it cannot determine. For MCP,
	// this includes encoded, incomplete or ambiguous JSON-RPC bodies and bodies of 64 KiB or more.
	// +optional
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	Matches []AuthorizationMatch `json:"matches,omitempty"`
}

// AuthorizationMatch selects public model names or MCP methods. Tools further restrict tools/call.
// +kubebuilder:validation:XValidation:rule="has(self.methods) != has(self.models)",message="set either methods or models"
// +kubebuilder:validation:XValidation:rule="!has(self.tools) || (has(self.methods) && self.methods == ['tools/call'])",message="tools requires only tools/call"
type AuthorizationMatch struct {
	// Models matches exact public model names before backend overrides.
	// +optional
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=256
	Models []string `json:"models,omitempty"`
	// Methods matches exact JSON-RPC method names.
	// +optional
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=256
	Methods []string `json:"methods,omitempty"`
	// Tools matches complete public tool names. * matches zero or more characters and ? matches one.
	// +optional
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=256
	Tools []string `json:"tools,omitempty"`
}
