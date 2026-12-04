// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package inferencepool

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"
	gwaiev1 "sigs.k8s.io/gateway-api-inference-extension/api/v1"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func TestIsBackendRef(t *testing.T) {
	for _, tc := range []struct {
		name  string
		group *gwapiv1.Group
		kind  *gwapiv1.Kind
		want  bool
	}{
		{name: "InferencePool", group: ptr.To(gwapiv1.Group("inference.networking.k8s.io")), kind: ptr.To(gwapiv1.Kind("InferencePool")), want: true},
		{name: "Service", want: false},
		{name: "other group", group: ptr.To(gwapiv1.Group("inference.networking.x-k8s.io")), kind: ptr.To(gwapiv1.Kind("InferencePool")), want: false},
		{name: "other kind", group: ptr.To(gwapiv1.Group("inference.networking.k8s.io")), kind: ptr.To(gwapiv1.Kind("Backend")), want: false},
		{name: "group only", group: ptr.To(gwapiv1.Group("inference.networking.k8s.io")), want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref := &gwapiv1.BackendRef{BackendObjectReference: gwapiv1.BackendObjectReference{Group: tc.group, Kind: tc.kind, Name: "pool"}}
			require.Equal(t, tc.want, IsBackendRef(ref))
		})
	}
}

func TestFailsOpen(t *testing.T) {
	pool := &gwaiev1.InferencePool{}
	require.False(t, FailsOpen(pool)) // No endpoint picker.
	pool.Spec.EndpointPickerRef = &gwaiev1.EndpointPickerRef{Name: "epp"}
	require.False(t, FailsOpen(pool)) // An unset failureMode is FailClose.
	pool.Spec.EndpointPickerRef.FailureMode = gwaiev1.EndpointPickerFailClose
	require.False(t, FailsOpen(pool))
	pool.Spec.EndpointPickerRef.FailureMode = gwaiev1.EndpointPickerFailOpen
	require.True(t, FailsOpen(pool))
}

func TestFallbackServiceName(t *testing.T) {
	require.Equal(t, "vllm-pool-epp-fallback", FallbackServiceName("vllm-pool"))
	// Pool names that don't make a valid Service name are replaced by a hash.
	for _, poolName := range []string{strings.Repeat("a", 60), "pool.v1"} {
		require.Regexp(t, `^epp-fallback-[0-9a-f]{16}$`, FallbackServiceName(poolName))
	}
	require.NotEqual(t, FallbackServiceName("pool.a"), FallbackServiceName("pool.b"))
}
