// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extensionserver

import (
	"context"
	"fmt"
	"time"

	egextension "github.com/envoyproxy/gateway/proto/extension"
	clusterv3 "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	endpointv3 "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"
	leastrequestv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/load_balancing_policies/least_request/v3"
	overridehostv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/load_balancing_policies/override_host/v3"
	metadatav3 "github.com/envoyproxy/go-control-plane/envoy/type/metadata/v3"
	"google.golang.org/protobuf/types/known/durationpb"
	gwaiev1 "sigs.k8s.io/gateway-api-inference-extension/api/v1"

	"github.com/envoyproxy/ai-gateway/internal/inferencepool"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
)

// clusterRefInferencePool generates a unique reference for an InferencePool cluster.
func clusterRefInferencePool(namespace, name, serviceName string, servicePort uint32, bodyMode, allowModeOverride, appProtocol string) string {
	return fmt.Sprintf("%s/%s/%s/%d/%s/%s/%s", namespace, name, serviceName, servicePort, bodyMode, allowModeOverride, appProtocol)
}

// PostClusterModify is called by Envoy Gateway to allow extensions to modify clusters after they are generated.
// This method specifically handles InferencePool backend references by configuring clusters with ORIGINAL_DST
// type and header-based load balancing for endpoint picker integration.
//
// The method processes BackendExtensionResources to find InferencePool resources and configures
// the corresponding clusters to work with the Gateway API Inference Extension's endpoint picker pattern.
func (s *Server) PostClusterModify(_ context.Context, req *egextension.PostClusterModifyRequest) (*egextension.PostClusterModifyResponse, error) {
	if req.Cluster == nil {
		return nil, nil
	}

	// Check if we have backend extension resources (InferencePool resources).
	// If no extension resources are present, this is a regular AIServiceBackend cluster.
	if req.PostClusterContext == nil || len(req.PostClusterContext.BackendExtensionResources) == 0 {
		// No backend extension resources, skip modification and return cluster as-is.
		return &egextension.PostClusterModifyResponse{Cluster: req.Cluster}, nil
	}

	// Parse InferencePools resources from BackendExtensionResources.
	// BackendExtensionResources contains unstructured Kubernetes resources that were
	// referenced in the AIGatewayRoute's BackendRefs with non-empty Group and Kind fields.
	// If we found an InferencePool, configure the cluster for ORIGINAL_DST.
	// Envoy Gateway v1.11+ builds one cluster per InferencePool backendRef and passes only that
	// cluster's own pool here, even when the rule references several pools.
	if inferencePools := s.constructInferencePoolsFrom(req.PostClusterContext.BackendExtensionResources); inferencePools != nil {
		if len(inferencePools) > 1 {
			// Envoy Gateway before v1.11 (envoyproxy/gateway#10328) builds a single cluster for a
			// rule with several InferencePools. Fail only that rule rather than the whole
			// translation: PostRouteModify rejects its route, and the marked cluster gets no EPP config.
			s.log.Error(nil, "cluster references several InferencePools; Envoy Gateway v1.11+ is required",
				"cluster", req.Cluster.Name, "count", len(inferencePools))
			markClusterWithoutEndpointPicker(req.Cluster)
			return &egextension.PostClusterModifyResponse{Cluster: req.Cluster}, nil
		}
		pool := inferencePools[0]
		// Routing to an InferencePool without an endpoint picker isn't supported: don't wire up EPP
		// config that would panic on the nil reference, but mark the cluster so PostTranslateModify
		// fails its share of the traffic (failInferencePoolClustersWithoutEndpointPicker).
		// PostRouteModify leaves the pool out of the route metadata, so no endpoint picker runs for it.
		if pool.Spec.EndpointPickerRef == nil {
			markClusterWithoutEndpointPicker(req.Cluster)
			return &egextension.PostClusterModifyResponse{Cluster: req.Cluster}, nil
		}
		if err := s.handleInferencePoolCluster(req.Cluster, pool); err != nil {
			return nil, err
		}
	}

	return &egextension.PostClusterModifyResponse{Cluster: req.Cluster}, nil
}

// handleInferencePoolCluster modifies clusters that have InferencePool backends to work with the
// Gateway API Inference Extension's endpoint picker pattern.
//
// This function configures the cluster with ORIGINAL_DST type and header-based load balancing,
// which allows the endpoint picker service to dynamically determine the destination endpoint
// for each request by setting the x-gateway-destination-endpoint header.
//
// The ORIGINAL_DST cluster type tells Envoy to route requests to the destination specified
// in the x-gateway-destination-endpoint header, enabling dynamic endpoint selection by the EPP.
func (s *Server) handleInferencePoolCluster(cluster *clusterv3.Cluster, inferencePool *gwaiev1.InferencePool) error {
	// Configure cluster for ORIGINAL_DST with header-based load balancing.
	// ORIGINAL_DST type allows Envoy to route to destinations specified in HTTP headers.
	cluster.ClusterDiscoveryType = &clusterv3.Cluster_Type{Type: clusterv3.Cluster_ORIGINAL_DST}

	// CLUSTER_PROVIDED load balancing policy is required for ORIGINAL_DST clusters.
	cluster.LbPolicy = clusterv3.Cluster_CLUSTER_PROVIDED

	// Set a reasonable connection timeout. This is quite long to accommodate AI workloads.
	cluster.ConnectTimeout = durationpb.New(10 * time.Second)

	// Configure original destination load balancer to use the x-gateway-destination-endpoint HTTP header.
	// The endpoint picker service will set this header to specify the target backend endpoint.
	cluster.LbConfig = &clusterv3.Cluster_OriginalDstLbConfig_{
		OriginalDstLbConfig: &clusterv3.Cluster_OriginalDstLbConfig{
			UseHttpHeader:  true,
			HttpHeaderName: internalapi.EndpointPickerHeaderKey,
		},
	}

	// Clear load balancing policy since we're using ORIGINAL_DST.
	cluster.LoadBalancingPolicy = nil

	// Remove EDS (Endpoint Discovery Service) config since we are using ORIGINAL_DST.
	// With ORIGINAL_DST, endpoints are determined dynamically via headers, not EDS.
	cluster.EdsClusterConfig = nil

	// ORIGINAL_DST can't serve a request the endpoint picker didn't answer.
	if inferencepool.FailsOpen(inferencePool) {
		if err := configureFailOpenCluster(cluster, inferencePool); err != nil {
			return err
		}
	}

	// Configure the upstream HTTP protocol (HTTP/1.1 vs. cleartext HTTP/2) to match the
	// InferencePool's spec.appProtocol. This cluster's backend is a Pod, not a Kubernetes
	// Service, so Envoy Gateway has no appProtocol hint to translate on its own; without this,
	// Envoy always defaults to HTTP/1.1 and requests to h2c-only backends fail.
	if err := mergeHTTPProtocolOptionsForInferencePoolBackend(cluster, inferencePool); err != nil {
		s.log.Error(err, "failed to merge InferencePool HTTP protocol options", "cluster_name", cluster.Name)
		return err
	}

	// Add InferencePool metadata to the cluster for reference by other components.
	buildEPPMetadataForCluster(cluster, []*gwaiev1.InferencePool{inferencePool})
	return nil
}

// configureFailOpenCluster replaces the ORIGINAL_DST settings of a FailOpen InferencePool's cluster.
// ORIGINAL_DST only knows the address in the x-gateway-destination-endpoint header: without the
// endpoint picker there is none, or one a client chose.
//
// The cluster instead resolves the pool's Pods from the headless Service the controller creates
// (inferencepool.FallbackServiceName) and picks among them with override_host: the Pod the endpoint
// picker named in its dynamic metadata, which a client can't set, or else the least loaded one.
// A choice that isn't one of the resolved Pods, such as a Pod that just became ready, is not followed.
func configureFailOpenCluster(cluster *clusterv3.Cluster, pool *gwaiev1.InferencePool) error {
	leastRequest, err := toAny(&leastrequestv3.LeastRequest{})
	if err != nil {
		return err
	}
	overrideHost, err := toAny(&overridehostv3.OverrideHost{
		OverrideHostSources: []*overridehostv3.OverrideHost_OverrideHostSource{{Metadata: &metadatav3.MetadataKey{
			Key:  internalapi.EndpointPickerMetadataNamespace,
			Path: []*metadatav3.MetadataKey_PathSegment{{Segment: &metadatav3.MetadataKey_PathSegment_Key{Key: internalapi.EndpointPickerHeaderKey}}},
		}}},
		// Tell the endpoint picker which Pod served the request, as the endpoint picker protocol
		// requires. It differs from the picker's choice when Envoy fell back to least-request.
		SelectedHostKey: &metadatav3.MetadataKey{
			Key:  internalapi.EndpointPickerMetadataNamespace,
			Path: []*metadatav3.MetadataKey_PathSegment{{Segment: &metadatav3.MetadataKey_PathSegment_Key{Key: internalapi.EndpointPickerServedKey}}},
		},
		FallbackPolicy: &clusterv3.LoadBalancingPolicy{Policies: []*clusterv3.LoadBalancingPolicy_Policy{{
			TypedExtensionConfig: &corev3.TypedExtensionConfig{Name: leastRequestPolicyName, TypedConfig: leastRequest},
		}}},
	})
	if err != nil {
		return err
	}

	cluster.ClusterDiscoveryType = &clusterv3.Cluster_Type{Type: clusterv3.Cluster_STRICT_DNS}
	// Drop what only ORIGINAL_DST uses. LoadBalancingPolicy supersedes LbPolicy.
	cluster.LbPolicy = clusterv3.Cluster_ROUND_ROBIN
	cluster.LbConfig = nil
	cluster.LoadBalancingPolicy = &clusterv3.LoadBalancingPolicy{Policies: []*clusterv3.LoadBalancingPolicy_Policy{{
		TypedExtensionConfig: &corev3.TypedExtensionConfig{Name: "envoy.load_balancing_policies.override_host", TypedConfig: overrideHost},
	}}}
	// The default is 5s, which is how long the pool would have no Pods if Envoy resolves the
	// Service before the controller has created it.
	cluster.DnsRefreshRate = durationpb.New(time.Second)

	// One endpoint per target port: the Service resolves to every ready Pod, which serves them all.
	endpoints := &endpointv3.LocalityLbEndpoints{}
	for _, targetPort := range pool.Spec.TargetPorts {
		endpoints.LbEndpoints = append(endpoints.LbEndpoints, &endpointv3.LbEndpoint{HostIdentifier: &endpointv3.LbEndpoint_Endpoint{
			Endpoint: &endpointv3.Endpoint{Address: &corev3.Address{Address: &corev3.Address_SocketAddress{SocketAddress: &corev3.SocketAddress{
				Address:       fmt.Sprintf("%s.%s.svc", inferencepool.FallbackServiceName(pool.Name), pool.Namespace),
				PortSpecifier: &corev3.SocketAddress_PortValue{PortValue: uint32(targetPort.Number)}, // #nosec G115 -- the CRD restricts it to [1, 65535].
			}}}},
		}})
	}
	cluster.LoadAssignment = &endpointv3.ClusterLoadAssignment{ClusterName: cluster.Name, Endpoints: []*endpointv3.LocalityLbEndpoints{endpoints}}
	return nil
}
