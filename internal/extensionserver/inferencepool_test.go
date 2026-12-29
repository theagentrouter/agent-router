// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extensionserver

import (
	"testing"
	"time"

	clusterv3 "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/ext_proc/v3"
	overridehostv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/load_balancing_policies/override_host/v3"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	gwaiev1 "sigs.k8s.io/gateway-api-inference-extension/api/v1"

	"github.com/envoyproxy/ai-gateway/internal/inferencepool"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
)

// TestPortForInferencePool_EdgeCases covers edge cases for port selection
// in portForInferencePool, such as invalid or out-of-range ports.
func TestPortForInferencePool_EdgeCases(t *testing.T) {
	pool := &gwaiev1.InferencePool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-pool",
			Namespace: "my-ns",
		},
		Spec: gwaiev1.InferencePoolSpec{
			EndpointPickerRef: &gwaiev1.EndpointPickerRef{
				Name: "my-picker",
				Port: ptr.To(gwaiev1.Port{Number: 8080}),
			},
		},
	}

	// Test invalid port (should fallback to default)
	poolInvalidPort := pool.DeepCopy()
	poolInvalidPort.Spec.EndpointPickerRef.Port = &gwaiev1.Port{Number: 70000} // > 65535
	assert.Equal(t, uint32(defaultEndpointPickerPort), portForInferencePool(poolInvalidPort))

	poolNegativePort := pool.DeepCopy()
	poolNegativePort.Spec.EndpointPickerRef.Port = &gwaiev1.Port{Number: -1} // < 0 (though type is usually uint, check logic)
	// Note: gwaiev1.PortNumber is int32, so negative is possible in struct but logic handles it
	assert.Equal(t, uint32(defaultEndpointPickerPort), portForInferencePool(poolNegativePort))
}

// TestBuildAndParseMetadata_RoundTrip ensures the metadata encoding/decoding remains consistent.
// This serves as an integration check between buildEPPMetadata and getInferencePoolsByMetadata.
func TestBuildAndParseMetadata_RoundTrip(t *testing.T) {
	pool := &gwaiev1.InferencePool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pool",
			Namespace: "test-ns",
			Annotations: map[string]string{
				processingBodyModeAnnotation: "buffered",
				allowModeOverrideAnnotation:  "true",
			},
		},
		Spec: gwaiev1.InferencePoolSpec{
			EndpointPickerRef: &gwaiev1.EndpointPickerRef{
				Name: "test-picker",
				Port: ptr.To(gwaiev1.Port{Number: 9090}),
			},
		},
	}

	// 1. Build Metadata
	metadata := &corev3.Metadata{}
	buildEPPMetadata(metadata, []*gwaiev1.InferencePool{pool})

	// Verify metadata structure
	filterMeta, ok := metadata.FilterMetadata[internalapi.InternalEndpointMetadataNamespace]
	assert.True(t, ok)
	assert.NotNil(t, filterMeta)

	val, ok := filterMeta.Fields[internalMetadataInferencePoolKey]
	assert.True(t, ok)
	require.Len(t, val.GetListValue().GetValues(), 1)
	encodedStr := val.GetListValue().GetValues()[0].GetStringValue()

	// Check encoded format: ns/name/svc/port/mode/override/appProtocol
	assert.Equal(t, "test-ns/test-pool/test-picker/9090/buffered/true/", encodedStr)

	// 2. Parse Metadata back to Pool
	parsedPools := getInferencePoolsByMetadata(metadata)
	require.Len(t, parsedPools, 1)
	parsedPool := parsedPools[0]

	// Verify restored properties
	assert.Equal(t, "test-pool", parsedPool.Name)
	assert.Equal(t, "test-ns", parsedPool.Namespace)
	assert.Equal(t, "test-picker", string(parsedPool.Spec.EndpointPickerRef.Name))
	assert.Equal(t, gwaiev1.PortNumber(9090), parsedPool.Spec.EndpointPickerRef.Port.Number)

	// Verify restored annotations
	extractedMode := parsedPool.Annotations[processingBodyModeAnnotation]
	extractedOverride := parsedPool.Annotations[allowModeOverrideAnnotation]
	assert.Equal(t, "buffered", extractedMode)
	assert.Equal(t, "true", extractedOverride)
	assert.Empty(t, parsedPool.Spec.AppProtocol)
}

// TestBuildAndParseMetadata_AppProtocol ensures appProtocol round-trips, including values that
// contain "/".
func TestBuildAndParseMetadata_AppProtocol(t *testing.T) {
	pool := &gwaiev1.InferencePool{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pool", Namespace: "test-ns"},
		Spec: gwaiev1.InferencePoolSpec{
			AppProtocol:       gwaiev1.AppProtocolH2C,
			EndpointPickerRef: &gwaiev1.EndpointPickerRef{Name: "test-picker"},
		},
	}
	metadata := &corev3.Metadata{}
	buildEPPMetadata(metadata, []*gwaiev1.InferencePool{pool})
	parsedPools := getInferencePoolsByMetadata(metadata)
	require.Len(t, parsedPools, 1)
	assert.Equal(t, "test-pool", parsedPools[0].Name)
	assert.Equal(t, gwaiev1.AppProtocolH2C, parsedPools[0].Spec.AppProtocol)
}

// TestBuildAndParseMetadata_AnnotationWithSlash ensures a "/" in an annotation value can't shift
// the encoded fields: the values are normalized before they are encoded.
func TestBuildAndParseMetadata_AnnotationWithSlash(t *testing.T) {
	pool := &gwaiev1.InferencePool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pool",
			Namespace: "test-ns",
			Annotations: map[string]string{
				processingBodyModeAnnotation: "buffered/x",
				allowModeOverrideAnnotation:  "true/x",
			},
		},
		Spec: gwaiev1.InferencePoolSpec{
			AppProtocol:       gwaiev1.AppProtocolH2C,
			EndpointPickerRef: &gwaiev1.EndpointPickerRef{Name: "test-picker"},
		},
	}
	metadata := &corev3.Metadata{}
	buildEPPMetadata(metadata, []*gwaiev1.InferencePool{pool})
	parsedPools := getInferencePoolsByMetadata(metadata)
	require.Len(t, parsedPools, 1)
	assert.Equal(t, "test-pool", parsedPools[0].Name)
	assert.Equal(t, gwaiev1.AppProtocolH2C, parsedPools[0].Spec.AppProtocol)
	assert.Equal(t, "duplex", parsedPools[0].Annotations[processingBodyModeAnnotation])
	assert.Equal(t, "false", parsedPools[0].Annotations[allowModeOverrideAnnotation])
}

// TestBuildAndParseMetadata_MultiPool verifies that metadata carrying multiple InferencePools
// round-trips all of them, in the order they were given.
func TestBuildAndParseMetadata_MultiPool(t *testing.T) {
	poolA := &gwaiev1.InferencePool{
		ObjectMeta: metav1.ObjectMeta{Name: "pool-a", Namespace: "ns"},
		Spec: gwaiev1.InferencePoolSpec{
			EndpointPickerRef: &gwaiev1.EndpointPickerRef{Name: "epp-a", Port: ptr.To(gwaiev1.Port{Number: 9002})},
		},
	}
	poolB := &gwaiev1.InferencePool{
		ObjectMeta: metav1.ObjectMeta{Name: "pool-b", Namespace: "ns"},
		Spec: gwaiev1.InferencePoolSpec{
			EndpointPickerRef: &gwaiev1.EndpointPickerRef{Name: "epp-b", Port: ptr.To(gwaiev1.Port{Number: 9002})},
		},
	}

	metadata := &corev3.Metadata{}
	buildEPPMetadata(metadata, []*gwaiev1.InferencePool{poolA, poolB})

	parsedPools := getInferencePoolsByMetadata(metadata)
	require.Len(t, parsedPools, 2)
	assert.Equal(t, "pool-a", parsedPools[0].Name)
	assert.Equal(t, "pool-b", parsedPools[1].Name)
}

// TestGetInferencePoolsByMetadata_Malformed tests parsing of invalid metadata.
func TestGetInferencePoolsByMetadata_Malformed(t *testing.T) {
	// Test nil metadata
	assert.Nil(t, getInferencePoolsByMetadata(nil))

	// Test missing namespace
	md := &corev3.Metadata{FilterMetadata: map[string]*structpb.Struct{}}
	assert.Nil(t, getInferencePoolsByMetadata(md))

	// Test invalid format string (not enough parts): the malformed entry is skipped, yielding no pools.
	md = &corev3.Metadata{
		FilterMetadata: map[string]*structpb.Struct{
			internalapi.InternalEndpointMetadataNamespace: {
				Fields: map[string]*structpb.Value{
					internalMetadataInferencePoolKey: structpb.NewListValue(&structpb.ListValue{
						Values: []*structpb.Value{structpb.NewStringValue("invalid/format/string")},
					}),
				},
			},
		},
	}
	assert.Empty(t, getInferencePoolsByMetadata(md))

	// Test invalid port component
	md = &corev3.Metadata{
		FilterMetadata: map[string]*structpb.Struct{
			internalapi.InternalEndpointMetadataNamespace: {
				Fields: map[string]*structpb.Value{
					internalMetadataInferencePoolKey: structpb.NewListValue(&structpb.ListValue{
						Values: []*structpb.Value{structpb.NewStringValue("ns/name/svc/not-a-port/duplex/false/")},
					}),
				},
			},
		},
	}
	assert.Empty(t, getInferencePoolsByMetadata(md))
}

// TestBuildHTTPFilterForInferencePool_Defaults verifies default behavior separate from annotation parsing.
func TestBuildHTTPFilterForInferencePool_Defaults(t *testing.T) {
	pool := &gwaiev1.InferencePool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "defaults-pool",
			Namespace: "default",
		},
		Spec: gwaiev1.InferencePoolSpec{
			EndpointPickerRef: &gwaiev1.EndpointPickerRef{Name: "default-picker"},
		},
	}

	filter := buildHTTPFilterForInferencePool(pool)
	assert.NotNil(t, filter)
	// Expect duplex by default
	assert.Equal(t, extprocv3.ProcessingMode_FULL_DUPLEX_STREAMED, filter.ProcessingMode.RequestBodyMode)
	assert.Equal(t, extprocv3.ProcessingMode_FULL_DUPLEX_STREAMED, filter.ProcessingMode.ResponseBodyMode)
	assert.False(t, filter.AllowModeOverride)
}

// failureModeTestPool returns an InferencePool whose endpoint picker has the given failureMode.
func failureModeTestPool(failureMode gwaiev1.EndpointPickerFailureMode) *gwaiev1.InferencePool {
	return &gwaiev1.InferencePool{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pool", Namespace: "test-ns"},
		Spec: gwaiev1.InferencePoolSpec{
			TargetPorts:       []gwaiev1.Port{{Number: 8000}, {Number: 8001}},
			EndpointPickerRef: &gwaiev1.EndpointPickerRef{Name: "test-picker", FailureMode: failureMode},
		},
	}
}

// TestBuildAndParseMetadata_FailureMode ensures the failureMode round-trips, and that the metadata
// of a pool that doesn't fail open is encoded as it was before the failureMode was.
func TestBuildAndParseMetadata_FailureMode(t *testing.T) {
	const prefix = "test-ns/test-pool/test-picker/9002/duplex/false/"
	for _, tc := range []struct {
		failureMode gwaiev1.EndpointPickerFailureMode
		appProtocol gwaiev1.AppProtocol
		want        string
	}{
		{"", "", prefix},
		{gwaiev1.EndpointPickerFailClose, gwaiev1.AppProtocolH2C, prefix + "kubernetes.io/h2c"},
		{gwaiev1.EndpointPickerFailOpen, "", prefix + "FailOpen/"},
		{gwaiev1.EndpointPickerFailOpen, gwaiev1.AppProtocolH2C, prefix + "FailOpen/kubernetes.io/h2c"},
	} {
		pool := failureModeTestPool(tc.failureMode)
		pool.Spec.AppProtocol = tc.appProtocol
		metadata := &corev3.Metadata{}
		buildEPPMetadata(metadata, []*gwaiev1.InferencePool{pool})
		encoded := metadata.FilterMetadata[internalapi.InternalEndpointMetadataNamespace].
			Fields[internalMetadataInferencePoolKey].GetListValue().GetValues()
		require.Len(t, encoded, 1)
		assert.Equal(t, tc.want, encoded[0].GetStringValue())

		parsed := getInferencePoolsByMetadata(metadata)
		require.Len(t, parsed, 1)
		assert.Equal(t, tc.failureMode == gwaiev1.EndpointPickerFailOpen, inferencepool.FailsOpen(parsed[0]), tc.want)
		assert.Equal(t, tc.appProtocol, parsed[0].Spec.AppProtocol, tc.want)
	}
	// Only the exact prefix makes a pool fail open.
	assert.False(t, inferencepool.FailsOpen(parseInferencePoolMetadataString(prefix+"FailOpen")))
}

// TestInferencePoolFailureMode_EndpointPicker verifies that only a FailOpen pool's endpoint picker
// filter and cluster let requests continue without it, and that they differ in nothing else.
func TestInferencePoolFailureMode_EndpointPicker(t *testing.T) {
	unset, failClose, failOpen := failureModeTestPool(""), failureModeTestPool(gwaiev1.EndpointPickerFailClose), failureModeTestPool(gwaiev1.EndpointPickerFailOpen)

	filter := buildHTTPFilterForInferencePool(failOpen)
	require.True(t, filter.FailureModeAllow)
	// Without this, Envoy drops the endpoint picker's choice and the pool's cluster ignores it.
	require.Equal(t, []string{"envoy.lb"}, filter.MetadataOptions.GetReceivingNamespaces().GetUntyped())
	// Without this, the endpoint picker never learns which Pod served the request.
	require.Equal(t, []string{"envoy.lb"}, filter.MetadataOptions.GetForwardingNamespaces().GetUntyped())
	filter.FailureModeAllow, filter.MetadataOptions = false, nil
	require.True(t, proto.Equal(buildHTTPFilterForInferencePool(failClose), filter))
	require.True(t, proto.Equal(buildHTTPFilterForInferencePool(failClose), buildHTTPFilterForInferencePool(unset)))

	cluster, err := buildExtProcClusterForInferencePoolEndpointPicker(failOpen)
	require.NoError(t, err)
	require.Len(t, cluster.HealthChecks, 1)
	require.NotNil(t, cluster.HealthChecks[0].GetTcpHealthCheck())
	require.Equal(t, time.Second, cluster.HealthChecks[0].Interval.AsDuration())
	// Panic mode must be off, or Envoy uses the unreachable endpoint picker anyway.
	require.NotNil(t, cluster.CommonLbConfig.GetHealthyPanicThreshold())
	require.Zero(t, cluster.CommonLbConfig.GetHealthyPanicThreshold().GetValue())
	cluster.HealthChecks, cluster.CommonLbConfig = nil, nil
	for _, pool := range []*gwaiev1.InferencePool{failClose, unset} {
		var want *clusterv3.Cluster
		want, err = buildExtProcClusterForInferencePoolEndpointPicker(pool)
		require.NoError(t, err)
		require.Empty(t, want.HealthChecks)
		require.True(t, proto.Equal(want, cluster))
	}
}

// TestHandleInferencePoolCluster_FailureMode verifies an InferencePool's cluster for each failureMode.
func TestHandleInferencePoolCluster_FailureMode(t *testing.T) {
	s, err := New(newFakeClient(), nil, logr.Discard(), udsPath, false, nil, nil, "envoy-ai-gateway-ratelimit.envoy-gateway-system", 5, false)
	require.NoError(t, err)
	newCluster := func(failureMode gwaiev1.EndpointPickerFailureMode) *clusterv3.Cluster {
		cluster := &clusterv3.Cluster{Name: "test-cluster"}
		require.NoError(t, s.handleInferencePoolCluster(cluster, failureModeTestPool(failureMode)))
		return cluster
	}

	// FailClose and an unset failureMode keep the ORIGINAL_DST cluster.
	unset := newCluster("")
	require.Equal(t, clusterv3.Cluster_ORIGINAL_DST, unset.GetType())
	require.Equal(t, internalapi.EndpointPickerHeaderKey, unset.GetOriginalDstLbConfig().GetHttpHeaderName())
	require.Nil(t, unset.LoadAssignment)
	require.True(t, proto.Equal(unset, newCluster(gwaiev1.EndpointPickerFailClose)))

	failOpen := newCluster(gwaiev1.EndpointPickerFailOpen)
	require.Equal(t, clusterv3.Cluster_STRICT_DNS, failOpen.GetType())
	// Nothing reads the destination from the header anymore, so a client can't choose it: the
	// endpoint picker's choice comes from dynamic metadata only.
	require.Nil(t, failOpen.LbConfig)
	require.Len(t, failOpen.LoadBalancingPolicy.GetPolicies(), 1)
	overrideHost := &overridehostv3.OverrideHost{}
	require.NoError(t, failOpen.LoadBalancingPolicy.GetPolicies()[0].TypedExtensionConfig.TypedConfig.UnmarshalTo(overrideHost))
	require.Len(t, overrideHost.OverrideHostSources, 1)
	require.Empty(t, overrideHost.OverrideHostSources[0].Header)
	require.Equal(t, "envoy.lb", overrideHost.OverrideHostSources[0].Metadata.GetKey())
	require.Len(t, overrideHost.FallbackPolicy.GetPolicies(), 1)
	// The Pod that served the request is reported to the endpoint picker under the protocol's key.
	require.Equal(t, "envoy.lb", overrideHost.SelectedHostKey.GetKey())
	require.Len(t, overrideHost.SelectedHostKey.GetPath(), 1)
	require.Equal(t, "x-gateway-destination-endpoint-served", overrideHost.SelectedHostKey.GetPath()[0].GetKey())

	// One endpoint per target port, on the fallback Service the controller creates.
	require.Len(t, failOpen.LoadAssignment.GetEndpoints(), 1)
	lbEndpoints := failOpen.LoadAssignment.GetEndpoints()[0].LbEndpoints
	require.Len(t, lbEndpoints, 2)
	address := lbEndpoints[1].GetEndpoint().GetAddress().GetSocketAddress()
	require.Equal(t, "test-pool-epp-fallback.test-ns.svc", address.GetAddress())
	require.Equal(t, uint32(8001), address.GetPortValue())

	// The failureMode reaches the endpoint picker's cluster and filter through the metadata.
	pools := getInferencePoolsByMetadata(failOpen.Metadata)
	require.Len(t, pools, 1)
	require.True(t, inferencepool.FailsOpen(pools[0]))
}
