// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

// Package inferencepool holds helpers shared by the controller and the extension server for
// Gateway API Inference Extension InferencePool backends.
package inferencepool

import (
	"crypto/sha256"
	"encoding/hex"

	"k8s.io/apimachinery/pkg/util/validation"
	gwaiev1 "sigs.k8s.io/gateway-api-inference-extension/api/v1"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"
)

const (
	// Group is the API group of InferencePool resources.
	Group = gwaiev1.GroupName
	// Kind is the kind of InferencePool resources.
	Kind = "InferencePool"
)

// IsBackendRef reports whether ref targets an InferencePool.
func IsBackendRef(ref *gwapiv1.BackendRef) bool {
	return ref.Group != nil && string(*ref.Group) == Group &&
		ref.Kind != nil && string(*ref.Kind) == Kind
}

// FailsOpen reports whether pool must still be served when its endpoint picker is unavailable.
// An unset failureMode means FailClose, the API default.
func FailsOpen(pool *gwaiev1.InferencePool) bool {
	ref := pool.Spec.EndpointPickerRef
	return ref != nil && ref.FailureMode == gwaiev1.EndpointPickerFailOpen
}

// FallbackServiceName returns the name of the headless Service that gives Envoy the Pods of the
// FailOpen InferencePool named poolName. The controller creates the Service and the extension
// server points Envoy at it, so both derive the name here. A pool name that doesn't make a valid
// Service name (too long, or with dots) is replaced by a hash of it.
func FallbackServiceName(poolName string) string {
	if name := poolName + "-epp-fallback"; len(validation.IsDNS1035Label(name)) == 0 {
		return name
	}
	sum := sha256.Sum256([]byte(poolName))
	return "epp-fallback-" + hex.EncodeToString(sum[:8])
}
