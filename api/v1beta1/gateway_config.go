// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package v1beta1

import (
	egv1a1 "github.com/envoyproxy/gateway/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// GatewayConfig provides configuration for the AI Gateway external processor
// container that is deployed alongside the Gateway.
//
// A GatewayConfig is referenced by a Gateway via the annotation
// "aigateway.envoyproxy.io/gateway-config". The GatewayConfig must be in the
// same namespace as the Gateway that references it.
//
// This allows gateway-level configuration of the external processor, including
// environment variables (e.g., for tracing configuration) and resource requirements.
//
// Multiple Gateways can reference the same GatewayConfig to share configuration.
//
// Environment Variable Precedence:
// When merging environment variables, the following precedence applies (highest to lowest):
//  1. GatewayConfig.Spec.ExtProc.Kubernetes.Env (this resource)
//  2. Global controller flags (extProcExtraEnvVars)
//
// If the same environment variable name exists in both sources, the GatewayConfig
// value takes precedence.
//
// +genclient
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=gwconfig
// +kubebuilder:printcolumn:name="Status",type=string,JSONPath=`.status.conditions[-1:].type`
// +kubebuilder:storageversion
type GatewayConfig struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	// Spec defines the configuration for the external processor.
	Spec GatewayConfigSpec `json:"spec,omitempty"`
	// Status defines the status of the GatewayConfig.
	Status GatewayConfigStatus `json:"status,omitempty"`
}

// GatewayConfigList contains a list of GatewayConfig.
//
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
type GatewayConfigList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []GatewayConfig `json:"items"`
}

// GatewayConfigSpec defines the configuration for the AI Gateway.
type GatewayConfigSpec struct {
	// ExtProc defines the configuration for the external processor container.
	//
	// +optional
	ExtProc *GatewayConfigExtProc `json:"extProc,omitempty"`

	// GlobalLLMRequestCosts defines default LLM request costs that apply to all
	// routes referencing this GatewayConfig. These costs can be overridden on a
	// per-route basis via AIGatewayRoute.Spec.LLMRequestCosts.
	//
	// When a request matches a route, the cost calculation proceeds as follows:
	//  1. If the route defines LLMRequestCosts with a matching metadataKey, use that.
	//  2. Otherwise, fall back to the global cost with that metadataKey (if defined here).
	//  3. If neither exists, the cost is not calculated for that metadataKey.
	//
	// This allows you to define common cost formulas once at the gateway level
	// (e.g., billing_charges = input_tokens + output_tokens) and only override
	// them in specific routes when needed (e.g., premium routes with different pricing).
	//
	// +optional
	// +listType=map
	// +listMapKey=metadataKey
	GlobalLLMRequestCosts []LLMRequestCost `json:"globalLLMRequestCosts,omitempty"`

	// ForwardProxy routes all upstream AI/LLM traffic from Gateways referencing this
	// GatewayConfig through an HTTP CONNECT forward proxy. This is intended for data planes
	// in locked-down networks where direct egress to providers is not permitted and all
	// outbound traffic must traverse a proxy.
	//
	// +optional
	ForwardProxy *GatewayConfigForwardProxy `json:"forwardProxy,omitempty"`
}

// GatewayConfigExtProc holds configuration for the external processor.
type GatewayConfigExtProc struct {
	// Kubernetes defines the configuration for running the external processor as a Kubernetes container.
	//
	// +optional
	Kubernetes *egv1a1.KubernetesContainerSpec `json:"kubernetes,omitempty"`

	// MetadataForwardingNamespaces lists the untyped dynamic metadata namespaces Envoy forwards
	// to the external processor for this Gateway's AI traffic. A BackendSecurityPolicy using
	// credentialOverride.fromDynamicMetadata receives metadata only from a namespace listed here.
	//
	// Under Envoy Gateway's mergeGateways, every Gateway in the class shares one Envoy, so a
	// namespace any one of them declares is forwarded for all of their AI traffic.
	//
	// +optional
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=256
	// +kubebuilder:validation:XValidation:rule="self.all(n, n.matches('^[A-Za-z0-9._/-]+$'))",message="metadata namespaces may only contain letters, digits, '.', '_', '/' and '-'"
	MetadataForwardingNamespaces []string `json:"metadataForwardingNamespaces,omitempty"`
}

// GatewayConfigForwardProxy configures an HTTP CONNECT forward proxy for upstream egress.
type GatewayConfigForwardProxy struct {
	// Address is the "host:port" of the HTTP CONNECT proxy. The host may be a hostname or an
	// IP address; the port is required. Upstream connections are tunnelled through this proxy
	// via Envoy's http_11_proxy transport socket, preserving the upstream TLS session.
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Address string `json:"address"`

	// NoProxy lists direct egress exceptions. EDS endpoints require "*" to bypass the proxy.
	// An endpoint can match both its IP and its hostname. Bare IPs never match domains.
	//
	// Each entry is one of:
	//
	//   - "*": all upstream traffic bypasses the proxy.
	//   - An IP address or CIDR range, e.g. "10.1.2.3", "10.0.0.0/8", "fd00::/8": matches
	//     endpoints whose upstream address is a literal IP inside the range.
	//   - A domain name, e.g. "example.com", with an optional leading dot (".example.com"):
	//     matches endpoints whose hostname is the domain or any subdomain of it; a leading
	//     dot is equivalent to no dot.
	//
	// IP entries match only literal-IP endpoints known at translation time: EDS-managed
	// endpoints (including Backend "ip" and Service endpoints) cannot be inspected here and
	// their clusters are always proxied, unless "*" is configured. IP literals used by
	// Backend "fqdn" destinations can match. Domains do not match a bare IP address, but an
	// endpoint carrying both an IP address and the Backend's optional hostname matches either
	// type. The gateway does not resolve DNS to evaluate the entries. Ports play no role in
	// matching. Invalid entries in existing configurations are ignored and reported in status.
	//
	// +optional
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self.all(n, n == '*' || isIP(n) || isCIDR(n) || (n.matches('^[.]?[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?([.][a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?)*$') && !n.matches('^[.]?[0-9]+([.][0-9]+){3,}$')))",message="each noProxy entry must be '*', a domain name, or an IP address or CIDR range"
	NoProxy []string `json:"noProxy,omitempty"`
}

// GatewayConfigStatus defines the observed state of GatewayConfig.
type GatewayConfigStatus struct {
	// Conditions describe the current conditions of the GatewayConfig.
	//
	// +optional
	// +listType=map
	// +listMapKey=type
	// +kubebuilder:validation:MaxItems=8
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}
