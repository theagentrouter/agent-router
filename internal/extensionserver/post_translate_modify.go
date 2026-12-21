// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extensionserver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	egv1a1 "github.com/envoyproxy/gateway/api/v1alpha1"
	egextension "github.com/envoyproxy/gateway/proto/extension"
	clusterv3 "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	mutation_rulesv3 "github.com/envoyproxy/go-control-plane/envoy/config/common/mutation_rules/v3"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	endpointv3 "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"
	listenerv3 "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	routev3 "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/ext_proc/v3"
	header_mutationv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/header_mutation/v3"
	upstream_codecv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/upstream_codec/v3"
	httpconnectionmanagerv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"
	httpv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/upstreams/http/v3"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/wrapperspb"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
	"github.com/envoyproxy/ai-gateway/internal/controller"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
)

const (
	extProcUDSClusterName = "ai-gateway-extproc-uds"
	aiGatewayExtProcName  = "envoy.filters.http.ext_proc/aigateway"
	// aiGatewayHeaderMutationName is matched by the filter strip in maybeModifyCluster.
	aiGatewayHeaderMutationName = "envoy.filters.http.header_mutation"
	noBackendRefIndex           = -1

	// Metadata Envoy Gateway stamps on the resources it builds, naming the objects each came from.
	envoyGatewayMetadataNamespace    = "envoy-gateway"
	envoyGatewayMetadataResourcesKey = "resources"
)

type aiGatewayClusterName struct {
	namespace       string
	routeName       string
	ruleIndex       int
	backendRefIndex int
}

// parseAIGatewayClusterName parses the cluster names generated for AIGatewayRoute rules.
// Envoy Gateway uses a route-level cluster name unless it creates a cluster for each backend.
func parseAIGatewayClusterName(name string) (aiGatewayClusterName, error) {
	parts := strings.Split(name, "/")
	if (len(parts) != 5 && len(parts) != 7) || parts[0] != "httproute" || parts[3] != "rule" {
		return aiGatewayClusterName{}, fmt.Errorf("invalid AIGatewayRoute cluster name %q", name)
	}

	ruleIndex, err := strconv.Atoi(parts[4])
	if err != nil || ruleIndex < 0 {
		return aiGatewayClusterName{}, fmt.Errorf("invalid HTTPRoute rule index %q", parts[4])
	}

	clusterName := aiGatewayClusterName{
		namespace:       parts[1],
		routeName:       parts[2],
		ruleIndex:       ruleIndex,
		backendRefIndex: noBackendRefIndex,
	}
	if len(parts) == 5 {
		return clusterName, nil
	}
	if parts[5] != "backend" {
		return aiGatewayClusterName{}, fmt.Errorf("invalid AIGatewayRoute backend cluster name %q", name)
	}

	backendRefIndex, err := strconv.Atoi(parts[6])
	if err != nil || backendRefIndex < 0 {
		return aiGatewayClusterName{}, fmt.Errorf("invalid HTTPRoute backend index %q", parts[6])
	}
	clusterName.backendRefIndex = backendRefIndex
	return clusterName, nil
}

// hasAIGatewayClusterName reports whether a cluster name has the shape maybeModifyCluster accepts.
// Plain HTTPRoutes share it, so this is a short-circuit, not a filter.
func hasAIGatewayClusterName(cluster *clusterv3.Cluster) bool {
	_, err := parseAIGatewayClusterName(cluster.GetName())
	return err == nil
}

// PostTranslateModify allows an extension to modify the clusters and secrets in the xDS config
// after the initial translation is complete. This method is responsible for:
//
// 1. Modifying existing clusters (e.g., adding metadata, adjusting configurations)
// 2. Adding additional clusters needed for InferencePool support (EPP clusters)
// 3. Ensuring the AI Gateway external processor UDS cluster exists
//
// For InferencePool support, this method creates additional STRICT_DNS clusters that
// connect to the endpoint picker services specified in InferencePool resources.
func (s *Server) PostTranslateModify(ctx context.Context, req *egextension.PostTranslateModifyRequest) (*egextension.PostTranslateModifyResponse, error) {
	var extProcUDSExist bool

	// Find the Envoy Gateway MergeBackends clusters that AIGatewayRoutes send to, and write the index
	// their routes need, before the clusters are modified. Empty unless MergeBackends is enabled.
	mergedClusters, err := s.resolveMergedBackendClusters(ctx, req.Clusters, req.Routes)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve merged backend clusters: %w", err)
	}

	// The Gateways owning the snapshot and their GatewayConfigs, resolved once: the metadata forwarding
	// namespaces and the forward proxy are the Gateways', not the AIGatewayRoutes'. Empty when there is
	// no AI cluster to modify.
	var snapshotGateways []client.ObjectKey
	if len(mergedClusters) > 0 || slices.ContainsFunc(req.Clusters, hasAIGatewayClusterName) {
		snapshotGateways = s.gatewaysOfAISnapshot(req.Routes)
	}
	gatewayConfigs, err := s.resolveSnapshotGatewayConfigs(ctx, snapshotGateways)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve the GatewayConfigs of the snapshot: %w", err)
	}
	metadataForwardingNamespaces := gatewayConfigs.metadataForwardingNamespaces()

	// Resolved once per snapshot from its Gateway, not from the AIGatewayRoutes on each merged cluster.
	var mergedClusterForwardProxyAddr string
	if len(mergedClusters) > 0 {
		if mergedClusterForwardProxyAddr, err = s.forwardProxyAddrForSnapshot(snapshotGateways, gatewayConfigs); err != nil {
			return nil, fmt.Errorf("failed to resolve the forward proxy for merged backend clusters: %w", err)
		}
	}

	// Process existing clusters - may add metadata or modify configurations.
	for _, cluster := range req.Clusters {
		if usage, ok := mergedClusters[cluster.Name]; ok {
			if err = s.modifyMergedBackendCluster(cluster, usage, mergedClusterForwardProxyAddr, metadataForwardingNamespaces); err != nil {
				return nil, fmt.Errorf("failed to modify merged backend cluster %s: %w", cluster.Name, err)
			}
		} else if err = s.maybeModifyCluster(ctx, cluster, gatewayConfigs, metadataForwardingNamespaces); err != nil {
			return nil, fmt.Errorf("failed to modify cluster %s: %w", cluster.Name, err)
		}
		extProcUDSExist = extProcUDSExist || cluster.Name == extProcUDSClusterName
	}

	// A rule weighted across several backendRefs, at least one of them an InferencePool, becomes a
	// WeightedClusters route whose metadata names every pool of the rule. Make sure only the picked
	// cluster's own endpoint picker runs. See setInferencePoolClusterWeightFilters.
	// The share of an InferencePool without an endpoint picker fails as an invalid backendRef's.
	failInferencePoolClustersWithoutEndpointPicker(req.Routes, req.Clusters)
	setInferencePoolClusterWeightFilters(req.Routes, req.Clusters)

	// Add external processor clusters for InferencePool backends.
	// These clusters connect to the endpoint picker services (EPP) specified in InferencePool resources.
	cs, err := buildClustersForInferencePoolEndpointPickers(req.Clusters)
	if err != nil {
		return nil, fmt.Errorf("failed to build clusters for InferencePool endpoint pickers: %w", err)
	}
	req.Clusters = append(req.Clusters, cs...)

	// Modify listeners and routes to support InferencePool backends.
	if err = s.maybeModifyListenerAndRoutes(req.Listeners, req.Routes); err != nil {
		return nil, fmt.Errorf("failed to modify listeners and routes for InferencePool support: %w", err)
	}

	// Apply the per-rule stream idle timeout to the generated routes.
	if err = s.applyStreamIdleTimeouts(ctx, req.Routes); err != nil {
		return nil, fmt.Errorf("failed to apply stream idle timeouts: %w", err)
	}

	// Ensure the AI Gateway external processor UDS cluster exists.
	// This cluster is used for communication with the AI Gateway's main external processor.
	if !extProcUDSExist {
		po := &httpv3.HttpProtocolOptions{}
		po.UpstreamProtocolOptions = &httpv3.HttpProtocolOptions_ExplicitHttpConfig_{ExplicitHttpConfig: &httpv3.HttpProtocolOptions_ExplicitHttpConfig{
			ProtocolConfig: &httpv3.HttpProtocolOptions_ExplicitHttpConfig_Http2ProtocolOptions{
				Http2ProtocolOptions: &corev3.Http2ProtocolOptions{
					// https://github.com/envoyproxy/gateway/blob/932b8b155fa562ae917da19b497a4370733478f1/internal/xds/translator/listener.go#L50-L53
					InitialConnectionWindowSize: wrapperspb.UInt32(1048576),
					InitialStreamWindowSize:     wrapperspb.UInt32(65536),
				},
			},
		}}
		var poAny *anypb.Any
		poAny, err = toAny(po)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal HttpProtocolOptions to Any: %w", err)
		}
		req.Clusters = append(req.Clusters, &clusterv3.Cluster{
			Name:                 extProcUDSClusterName,
			ClusterDiscoveryType: &clusterv3.Cluster_Type{Type: clusterv3.Cluster_STATIC},
			// https://github.com/envoyproxy/gateway/blob/932b8b155fa562ae917da19b497a4370733478f1/api/v1alpha1/timeout_types.go#L25
			ConnectTimeout: &durationpb.Duration{Seconds: 10},
			TypedExtensionProtocolOptions: map[string]*anypb.Any{
				httpProtocolOptionsKey: poAny,
			},
			// Default is 32768 bytes == 32 KiB which seems small:
			// https://github.com/envoyproxy/gateway/blob/932b8b155fa562ae917da19b497a4370733478f1/internal/xds/translator/cluster.go#L49
			//
			// So, we set it to 50MBi.
			PerConnectionBufferLimitBytes: wrapperspb.UInt32(52428800),
			LoadAssignment: &endpointv3.ClusterLoadAssignment{
				ClusterName: extProcUDSClusterName,
				Endpoints: []*endpointv3.LocalityLbEndpoints{
					{
						LbEndpoints: []*endpointv3.LbEndpoint{
							{
								HostIdentifier: &endpointv3.LbEndpoint_Endpoint{
									Endpoint: &endpointv3.Endpoint{
										Address: &corev3.Address{
											Address: &corev3.Address_Pipe{
												Pipe: &corev3.Pipe{
													Path: s.udsPath,
												},
											},
										},
									},
								},
							},
						},
					},
				},
			},
		})
		s.log.Info("Added extproc-uds cluster to the list of clusters")
	}

	// Restrict the aigw run Gateway listeners to the local machine. Done before the MCP backend
	// listener is added; that one is internal and already bound to loopback.
	if err = s.hardenStandaloneListeners(req.Listeners); err != nil {
		return nil, fmt.Errorf("failed to restrict the stand-alone listeners: %w", err)
	}

	// Generate the resources needed to support MCP Gateway functionality.
	if err = s.maybeGenerateResourcesForMCPGateway(ctx, req); err != nil {
		return nil, fmt.Errorf("failed to generate resources for MCP Gateway: %w", err)
	}
	if err = s.insertRequestHeaderToMetadataFilters(req.Listeners); err != nil {
		return nil, fmt.Errorf("failed to insert request header metadata filter: %w", err)
	}

	// Inject rate limit filter into listener HCM filter chains, add rate limit service cluster,
	// and patch routes with rate limit actions for QuotaPolicy enforcement.
	req.Clusters, err = s.maybeInjectQuotaRateLimiting(ctx, req.Clusters, req.Listeners, req.Routes)
	if err != nil {
		return nil, fmt.Errorf("failed to inject quota rate limiting: %w", err)
	}

	response := &egextension.PostTranslateModifyResponse{Clusters: req.Clusters, Secrets: req.Secrets, Listeners: req.Listeners, Routes: req.Routes}
	return response, nil
}

// applyStreamIdleTimeouts walks the generated route configurations and sets the per-try idle
// timeout on every AIGatewayRoute route whose rule configures StreamIdleTimeout.
// Lookups are cached to avoid hitting the API server more than once per route.
func (s *Server) applyStreamIdleTimeouts(ctx context.Context, routeConfigs []*routev3.RouteConfiguration) error {
	cache := make(map[client.ObjectKey]*aigv1b1.AIGatewayRoute)
	for _, rc := range routeConfigs {
		for _, vh := range rc.VirtualHosts {
			for _, route := range vh.Routes {
				if err := s.maybeSetStreamIdleTimeout(ctx, route, cache); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// maybeSetStreamIdleTimeout sets route.retry_policy.per_try_idle_timeout from the rule's
// StreamIdleTimeout. Envoy resets the upstream stream when no bytes arrive within that
// duration, so a retry policy covering `reset` falls over to the next backend before any
// response reaches the downstream client.
func (s *Server) maybeSetStreamIdleTimeout(ctx context.Context, route *routev3.Route, cache map[client.ObjectKey]*aigv1b1.AIGatewayRoute) error {
	action := route.GetRoute()
	if action == nil {
		// Not a forwarding route (e.g. DirectResponse, Redirect).
		return nil
	}

	key, ruleIndex, ok := parseHTTPRouteRuleFromRouteName(route.Name)
	if !ok {
		return nil
	}

	aigwRoute, err := retrieveAndCache(ctx, s.k8sClient, cache, "AIGatewayRoute", key)
	if err != nil {
		return err
	}
	if aigwRoute == nil {
		// Not an AIGatewayRoute-owned route, or it was deleted during translation.
		return nil
	}

	// The list of rules in the AIGatewayRoute may have changed since this route was generated,
	// so we check the rule index is still valid before applying the timeout.
	if ruleIndex >= len(aigwRoute.Spec.Rules) {
		return nil
	}

	timeout := aigwRoute.Spec.Rules[ruleIndex].GetStreamIdleTimeout()
	if timeout <= 0 {
		return nil
	}

	if action.RetryPolicy == nil {
		action.RetryPolicy = &routev3.RetryPolicy{}
	}
	action.RetryPolicy.PerTryIdleTimeout = durationpb.New(timeout)
	return nil
}

// retrieveAndCache returns the object for the key and saves the result in cache. An object that
// is not found is cached as nil, so one translation pass hits the API server at most once per
// object. kind only names the object in errors.
func retrieveAndCache[T any, PT interface {
	*T
	client.Object
}](ctx context.Context, c client.Reader, cache map[client.ObjectKey]PT, kind string, key client.ObjectKey) (PT, error) {
	if cached, ok := cache[key]; ok {
		return cached, nil
	}
	obj := PT(new(T))
	if err := c.Get(ctx, key, obj); err != nil {
		if apierrors.IsNotFound(err) {
			cache[key] = nil
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get %s %s/%s: %w", kind, key.Namespace, key.Name, err)
	}
	cache[key] = obj
	return obj, nil
}

// applyLegacyBackendRefPriority sets the AIGatewayRoute backendRef priority on the translated endpoints.
//
// Deprecated: the controller now expresses the priority as an Envoy Gateway backendPriority HTTPRouteFilter
// on the generated HTTPRoute, so Envoy Gateway already sets the same value during translation and this is a
// no-op for an up-to-date HTTPRoute. It is kept for one release only as an upgrade safety net: until the new
// controller has re-reconciled every AIGatewayRoute (or while the previous controller still holds the
// leader lease during a rolling upgrade), HTTPRoutes generated by the previous version carry no priority
// filter, and without this their priorities would silently fall back to 0, breaking failover.
//
// TODO: remove one release after the backendPriority HTTPRouteFilter migration ships, e.g. keep it in v1.4
// (which introduces the migration) and remove it in v1.5. By then every HTTPRoute has been regenerated with
// the priority filters.
func (s *Server) applyLegacyBackendRefPriority(endpoints *endpointv3.LocalityLbEndpoints, priority *uint32, clusterName, backendName string) {
	if priority == nil || *priority == 0 || endpoints.Priority == *priority {
		return
	}
	s.log.Info("legacy backendRef priority rewrite changed the priority set by Envoy Gateway; "+
		"the HTTPRoute likely predates the backendPriority HTTPRouteFilter migration",
		"cluster_name", clusterName, "backend", backendName,
		"envoy_gateway_priority", endpoints.Priority, "priority", *priority)
	endpoints.Priority = *priority
}

// insertUpstreamAIGatewayFilters inserts the AI Gateway upstream external processor and the header
// mutation filter into the cluster's upstream HTTP filter chain. merged is true for an Envoy Gateway
// MergeBackends cluster, whose external processor also requests the merged backend index.
func (s *Server) insertUpstreamAIGatewayFilters(cluster *clusterv3.Cluster, metadataForwardingNamespaces []string, merged bool) error {
	var err error
	if cluster.TypedExtensionProtocolOptions == nil {
		cluster.TypedExtensionProtocolOptions = make(map[string]*anypb.Any)
	}
	var po *httpv3.HttpProtocolOptions
	if raw, ok := cluster.TypedExtensionProtocolOptions[httpProtocolOptionsKey]; ok {
		po = &httpv3.HttpProtocolOptions{}
		if err = raw.UnmarshalTo(po); err != nil {
			s.log.Error(err, "failed to unmarshal HttpProtocolOptions", "cluster_name", cluster.Name)
			return fmt.Errorf("failed to unmarshal HttpProtocolOptions: %w", err)
		}
	} else {
		po = &httpv3.HttpProtocolOptions{}
		po.UpstreamProtocolOptions = &httpv3.HttpProtocolOptions_ExplicitHttpConfig_{ExplicitHttpConfig: &httpv3.HttpProtocolOptions_ExplicitHttpConfig{
			ProtocolConfig: &httpv3.HttpProtocolOptions_ExplicitHttpConfig_HttpProtocolOptions{},
		}}
	}

	// Envoy Gateway rebuilds HttpProtocolOptions from the IR every translation, so a cluster is
	// not expected to arrive carrying our filters. Drop them if one does, so the rebuild wins.
	po.HttpFilters = slices.DeleteFunc(po.HttpFilters, func(f *httpconnectionmanagerv3.HttpFilter) bool {
		return f.GetName() == aiGatewayExtProcName || f.GetName() == aiGatewayHeaderMutationName
	})

	extProcConfig := &extprocv3.ExternalProcessor{}
	extProcConfig.MetadataOptions = &extprocv3.MetadataOptions{
		ReceivingNamespaces: &extprocv3.MetadataOptions_MetadataNamespaces{
			Untyped: []string{aigv1b1.AIGatewayFilterMetadataNamespace},
		},
	}
	if len(metadataForwardingNamespaces) > 0 {
		extProcConfig.MetadataOptions.ForwardingNamespaces = &extprocv3.MetadataOptions_MetadataNamespaces{
			Untyped: metadataForwardingNamespaces,
		}
	}
	extProcConfig.AllowModeOverride = true
	extProcConfig.RequestAttributes = []string{
		internalapi.XDSUpstreamHostMetadataBackendNamePath,
		internalapi.XDSClusterMetadataBackendNamePath,
		internalapi.XDSUpstreamHostMetadataUpstreamHostPath,
		internalapi.XDSRouteMetadataRouteNamePath,
	}
	if merged {
		// A merged cluster is shared across routes, so the backend name comes from the route's index,
		// selected by the Backend the cluster was merged from. See resolveMergedBackendClusters.
		extProcConfig.RequestAttributes = append(extProcConfig.RequestAttributes,
			internalapi.XDSClusterMetadataMergedBackendPath,
			internalapi.XDSRouteMetadataMergedBackendNamesPath,
		)
	}
	extProcConfig.ProcessingMode = &extprocv3.ProcessingMode{
		RequestHeaderMode: extprocv3.ProcessingMode_SEND,
		// At the upstream filter, it can access the original body in its memory, so it can perform the translation
		// as well as the authentication at the request headers. Hence, there's no need to send the request body to the extproc.
		RequestBodyMode: extprocv3.ProcessingMode_NONE,
		// Response will be handled at the router filter level so that we could avoid the shenanigans around the retry+the upstream filter.
		ResponseHeaderMode: extprocv3.ProcessingMode_SKIP,
		ResponseBodyMode:   extprocv3.ProcessingMode_NONE,
	}
	extProcConfig.MessageTimeout = durationpb.New(10 * time.Second)
	extProcConfig.GrpcService = &corev3.GrpcService{
		TargetSpecifier: &corev3.GrpcService_EnvoyGrpc_{
			EnvoyGrpc: &corev3.GrpcService_EnvoyGrpc{
				ClusterName: extProcUDSClusterName,
			},
		},
		Timeout: durationpb.New(30 * time.Second),
	}
	ecAny, err := toAny(extProcConfig)
	if err != nil {
		s.log.Error(err, "failed to marshal ExternalProcessor to Any", "cluster_name", cluster.Name)
		return fmt.Errorf("failed to marshal ExternalProcessor to Any: %w", err)
	}
	extProcFilter := &httpconnectionmanagerv3.HttpFilter{
		Name:       aiGatewayExtProcName,
		ConfigType: &httpconnectionmanagerv3.HttpFilter_TypedConfig{TypedConfig: ecAny},
	}

	hmAny, err := toAny(&header_mutationv3.HeaderMutation{
		Mutations: &header_mutationv3.Mutations{
			RequestMutations: []*mutation_rulesv3.HeaderMutation{
				{
					Action: &mutation_rulesv3.HeaderMutation_Append{
						Append: &corev3.HeaderValueOption{
							AppendAction: corev3.HeaderValueOption_ADD_IF_ABSENT,
							Header: &corev3.HeaderValue{
								Key:   "content-length",
								Value: `%DYNAMIC_METADATA(` + aigv1b1.AIGatewayFilterMetadataNamespace + `:content_length)%`,
							},
						},
					},
				},
			},
		},
	})
	if err != nil {
		s.log.Error(err, "failed to marshal HeaderMutation to Any", "cluster_name", cluster.Name)
		return fmt.Errorf("failed to marshal HeaderMutation to Any: %w", err)
	}
	headerMutFilter := &httpconnectionmanagerv3.HttpFilter{
		Name:       aiGatewayHeaderMutationName,
		ConfigType: &httpconnectionmanagerv3.HttpFilter_TypedConfig{TypedConfig: hmAny},
	}

	if len(po.HttpFilters) > 0 {
		// Insert the ext_proc filter before the last filter since the last one is always the upstream codec filter.
		last := po.HttpFilters[len(po.HttpFilters)-1]
		po.HttpFilters = po.HttpFilters[:len(po.HttpFilters)-1]
		po.HttpFilters = append(po.HttpFilters, extProcFilter, headerMutFilter, last)
	} else {
		po.HttpFilters = append(po.HttpFilters, extProcFilter, headerMutFilter)
		// We always need the upstream_code filter as a last filter.
		upstreamCodec := &httpconnectionmanagerv3.HttpFilter{}
		upstreamCodec.Name = "envoy.filters.http.upstream_codec"
		var ucAny *anypb.Any
		ucAny, err = toAny(&upstream_codecv3.UpstreamCodec{})
		if err != nil {
			s.log.Error(err, "failed to marshal UpstreamCodec to Any", "cluster_name", cluster.Name)
			return fmt.Errorf("failed to marshal UpstreamCodec to Any: %w", err)
		}
		upstreamCodec.ConfigType = &httpconnectionmanagerv3.HttpFilter_TypedConfig{
			TypedConfig: ucAny,
		}
		po.HttpFilters = append(po.HttpFilters, upstreamCodec)
	}
	poAny, err := toAny(po)
	if err != nil {
		s.log.Error(err, "failed to marshal HttpProtocolOptions to Any", "cluster_name", cluster.Name)
		return fmt.Errorf("failed to marshal HttpProtocolOptions to Any: %w", err)
	}
	cluster.TypedExtensionProtocolOptions[httpProtocolOptionsKey] = poAny
	return nil
}

// maybeModifyCluster modifies clusters generated from AIGatewayRoute resources to add
// necessary configurations for AI Gateway functionality. This function performs several key tasks:
//
//  1. Populates cluster endpoint metadata per backend - This is a workaround until
//     https://github.com/envoyproxy/gateway/issues/5523 is resolved and endpoint-level metadata
//     is supported in external processors.
//
//  2. Inserts the upstream external processor filter for request/response processing.
//     See: https://github.com/envoyproxy/gateway/issues/5881
//
// 3. Inserts the header mutation filter for dynamic header modifications.
//
// 4. Configures special handling for InferencePool clusters (ORIGINAL_DST type).
//
// The resulting configuration is similar to the envoy.yaml files in tests/data-plane/.
// Only clusters with names matching the AIGatewayRoute pattern are modified.
func (s *Server) maybeModifyCluster(ctx context.Context, cluster *clusterv3.Cluster, gatewayConfigs snapshotGatewayConfigs, metadataForwardingNamespaces []string) error {
	clusterName, err := parseAIGatewayClusterName(cluster.Name)
	if err != nil {
		s.log.Info("non-ai-gateway cluster name", "cluster_name", cluster.Name, "error", err)
		return nil
	}
	httpRouteNamespace := clusterName.namespace
	httpRouteName := clusterName.routeName
	httpRouteRuleIndex := clusterName.ruleIndex

	// Get the HTTPRoute object from the cluster name.
	var aigwRoute aigv1b1.AIGatewayRoute
	err = s.k8sClient.Get(ctx, client.ObjectKey{Namespace: httpRouteNamespace, Name: httpRouteName}, &aigwRoute)
	if err != nil {
		if apierrors.IsNotFound(err) {
			s.log.Info("Skipping non-AIGatewayRoute HTTPRoute cluster modification",
				"namespace", httpRouteNamespace, "name", httpRouteName)
			return nil
		}
		s.log.Error(err, "failed to get AIGatewayRoute object",
			"namespace", httpRouteNamespace, "name", httpRouteName)
		return err
	}

	// Get the backend from the HTTPRoute object.
	if httpRouteRuleIndex >= len(aigwRoute.Spec.Rules) {
		s.log.Info("HTTPRoute rule index out of range",
			"cluster_name", cluster.Name, "rule_index", httpRouteRuleIndex)
		return nil
	}
	httpRouteRule := &aigwRoute.Spec.Rules[httpRouteRuleIndex]
	if clusterName.backendRefIndex != noBackendRefIndex && clusterName.backendRefIndex >= len(httpRouteRule.BackendRefs) {
		s.log.Info("HTTPRoute backend index out of range",
			"cluster_name", cluster.Name, "backend_index", clusterName.backendRefIndex)
		return nil
	}

	// Only process LoadAssignment for non-InferencePool backends.
	// Check if this rule has InferencePool backends.
	pools := getInferencePoolsByMetadata(cluster.Metadata)
	if len(pools) == 0 {
		if cluster.LoadAssignment == nil {
			// LoadAssignment is nil when the cluster's endpoints are EDS-managed: Envoy Gateway turns
			// static endpoints (Backend `ip` and `unix` endpoints) into an EDS cluster and
			// delivers the ClusterLoadAssignment as a separate resource. The per-backend endpoint
			// metadata is stamped on that resource by PostEndpointsModify; here there is no LbEndpoint.
			// PostEndpointsModify only runs when the Envoy Gateway "Endpoints" xDS translator hook is
			// registered: always in aigw run (standalone mode), but on Kubernetes only when users enable
			// it explicitly in their Envoy Gateway Helm values (it is off by default for its cost).
			//
			// Cluster-level metadata applies to every endpoint in the cluster, and the upstream ext_proc
			// filter falls back to it when an endpoint carries no backend name. It is therefore only safe
			// when the cluster maps to exactly one backendRef. When it can contain several backends,
			// stamping one of them would make the ext_proc apply that backend's configuration, including
			// its credentials, to requests sent to every other backend in the rule. Leave it unset so
			// such requests fail closed (the upstream ext_proc finds no backend name) unless
			// PostEndpointsModify stamped the endpoints.
			//
			// TODO(aws-signing): without the Endpoints hook there is no LbEndpoint to stamp, so an AWS
			// backend on an EDS cluster falls back to the region-based default signing host and a VPCE
			// host is lost. See ai-gateway#902 / #950.
			var backendRefIndex int
			var ok bool
			backendRefIndex, ok, err = s.singleClusterBackendRefIndex(ctx, &aigwRoute, httpRouteRuleIndex, clusterName.backendRefIndex)
			if err != nil {
				return err
			}
			if ok {
				s.log.Info("LoadAssignment is nil, setting cluster-level metadata", "cluster_name", cluster.Name)
				backendRef := httpRouteRule.BackendRefs[backendRefIndex]
				setClusterMetadataBackendName(cluster, aigwRoute.Namespace, backendRef.Name, aigwRoute.Name, httpRouteRuleIndex, backendRefIndex)
			} else if len(httpRouteRule.BackendRefs) > 0 {
				s.log.Info("LoadAssignment is nil and the cluster has several backends; not setting cluster-level metadata. "+
					"Requests to this rule fail unless the Envoy Gateway \"Endpoints\" xDS translator hook is enabled "+
					"(always in standalone mode, opt-in in the Envoy Gateway Helm values) or the Backends use fqdn endpoints",
					"cluster_name", cluster.Name)
			}
		} else {
			if err = s.stampLoadAssignment(ctx, cluster.Name, cluster.LoadAssignment, &aigwRoute, httpRouteRuleIndex, clusterName.backendRefIndex); err != nil {
				return err
			}
		}
	} else {
		// we can only specify one backend in a rule for InferencePool.
		backendRefIndex := 0
		if clusterName.backendRefIndex != noBackendRefIndex {
			backendRefIndex = clusterName.backendRefIndex
		}
		backendRef := httpRouteRule.BackendRefs[backendRefIndex]
		setClusterMetadataBackendName(cluster, aigwRoute.Namespace, backendRef.Name, aigwRoute.Name, httpRouteRuleIndex, backendRefIndex)
	}

	// Route upstream egress through a forward proxy when the GatewayConfig of the snapshot's Gateway
	// configures one. InferencePool clusters use in-cluster ORIGINAL_DST endpoints, so they are
	// excluded.
	if len(pools) == 0 {
		if err = s.maybeWrapClusterInForwardProxy(cluster, &aigwRoute, gatewayConfigs); err != nil {
			return fmt.Errorf("failed to configure forward proxy for cluster %s: %w", cluster.Name, err)
		}
	}

	return s.insertUpstreamAIGatewayFilters(cluster, metadataForwardingNamespaces, false)
}

// singleClusterBackendRefIndex returns the index of the only backendRef whose endpoints a cluster
// of the given rule holds, and false when it holds the endpoints of several backendRefs, or when
// that cannot be told.
//
// The generated HTTPRoute is what Envoy Gateway translated, so it is used to tell which backendRefs
// the cluster holds: the controller leaves out backendRefs that fail validation (e.g. a missing
// AIServiceBackend or ReferenceGrant), which the AIGatewayRoute still lists. When the HTTPRoute is
// not available, the backendRefs the controller would keep are assumed (see ruleBackendRefs).
func (s *Server) singleClusterBackendRefIndex(ctx context.Context, aigwRoute *aigv1b1.AIGatewayRoute, ruleIndex, backendRefIndex int) (int, bool, error) {
	if backendRefIndex != noBackendRefIndex {
		i, _, ok, err := s.perBackendClusterRefIndex(ctx, aigwRoute, ruleIndex, backendRefIndex)
		return i, ok, err
	}
	refs, err := s.ruleBackendRefs(ctx, aigwRoute, ruleIndex)
	if err != nil {
		return 0, false, err
	}
	index := -1
	for _, i := range refs.byHTTPRouteIndex {
		switch {
		case i == zeroWeightBackendRef:
			continue
		case i < 0 || index != -1:
			return 0, false, nil
		}
		index = i
	}
	return index, index != -1, nil
}

const (
	// ambiguousBackendRef marks an HTTPRoute backendRef whose AIGatewayRoute backendRef cannot be told.
	ambiguousBackendRef = -1
	// zeroWeightBackendRef marks a zero-weight HTTPRoute backendRef, which Envoy Gateway leaves out of
	// clusters.
	zeroWeightBackendRef = -2
)

// ruleBackendRefs maps the endpoints Envoy Gateway translates for a rule back to the rule's
// AIGatewayRoute backendRefs.
type ruleBackendRefs struct {
	// byHTTPRouteIndex holds, for each backendRef of the generated HTTPRoute rule, the index of the
	// AIGatewayRoute backendRef it was generated from, ambiguousBackendRef or zeroWeightBackendRef.
	byHTTPRouteIndex []int
	// byBackend maps each Envoy Gateway Backend to the indices of the non-zero-weight backendRefs that
	// Envoy Gateway translated for it (ambiguousBackendRef when one cannot be told).
	byBackend map[client.ObjectKey][]int
	// backends, weights and priorities hold, for each backendRef of the generated HTTPRoute rule, the
	// Backend it references (zero when it is not a Backend), and the weight and priority Envoy Gateway
	// sets on its locality.
	backends   []client.ObjectKey
	weights    []int32
	priorities []uint32
}

// backendRefKey identifies the object a backendRef points to, as it appears in the HTTPRoute.
type backendRefKey struct {
	kind string
	key  client.ObjectKey
}

// ruleBackendRefs resolves the backendRefs of the given rule (through their AIServiceBackends) and
// matches them to those of the generated HTTPRoute.
//
// The controller generates the HTTPRoute backendRefs from the AIGatewayRoute ones, in order, but
// leaves out those that fail validation (a missing AIServiceBackend or ReferenceGrant), so they cannot
// be matched by position. The same validation is applied here, so that a rejected backendRef sharing
// a Backend with a kept one does not make the kept one ambiguous. Each HTTPRoute backendRef is matched to the AIGatewayRoute
// backendRef that resolves to the same object; when several could have produced it (one of two
// backendRefs to the same Backend was left out), it is marked ambiguous. When the HTTPRoute is not
// available, the backendRefs whose AIServiceBackend exists are assumed to be the ones translated.
func (s *Server) ruleBackendRefs(ctx context.Context, aigwRoute *aigv1b1.AIGatewayRoute, ruleIndex int) (*ruleBackendRefs, error) {
	rule := &aigwRoute.Spec.Rules[ruleIndex]
	// The object each AIGatewayRoute backendRef resolves to; nil when it cannot be in the HTTPRoute.
	resolved := make([]*backendRefKey, len(rule.BackendRefs))
	for i := range rule.BackendRefs {
		ref := &rule.BackendRefs[i]
		namespace := ref.GetNamespace(aigwRoute.Namespace)
		if err := controller.ValidateAIGatewayRouteBackendReference(ctx, s.k8sClient, aigwRoute.Namespace, namespace, ref.Name, ref.IsInferencePool()); err != nil {
			var notPermitted *controller.ReferenceNotPermittedError
			if errors.As(err, &notPermitted) {
				continue
			}
			return nil, fmt.Errorf("failed to validate backendRef %s/%s: %w", namespace, ref.Name, err)
		}
		if ref.IsInferencePool() {
			resolved[i] = &backendRefKey{kind: ptr.Deref(ref.Kind, ""), key: client.ObjectKey{Namespace: namespace, Name: ref.Name}}
			continue
		}
		var backend aigv1b1.AIServiceBackend
		key := client.ObjectKey{Namespace: namespace, Name: ref.Name}
		if err := s.k8sClient.Get(ctx, key, &backend); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return nil, fmt.Errorf("failed to get AIServiceBackend %s: %w", key, err)
		}
		resolved[i] = &backendRefKey{
			kind: string(ptr.Deref(backend.Spec.BackendRef.Kind, "Service")),
			key: client.ObjectKey{
				Namespace: string(ptr.Deref(backend.Spec.BackendRef.Namespace, gwapiv1.Namespace(backend.Namespace))),
				Name:      string(backend.Spec.BackendRef.Name),
			},
		}
	}

	var emitted []backendRefKey
	var weights []int32
	var priorities []uint32
	var fromHTTPRoute bool
	var httpRoute gwapiv1.HTTPRoute
	if err := s.k8sClient.Get(ctx, client.ObjectKeyFromObject(aigwRoute), &httpRoute); err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("failed to get HTTPRoute %s/%s: %w", aigwRoute.Namespace, aigwRoute.Name, err)
		}
	} else if ruleIndex < len(httpRoute.Spec.Rules) {
		fromHTTPRoute = true
		for j := range httpRoute.Spec.Rules[ruleIndex].BackendRefs {
			ref := &httpRoute.Spec.Rules[ruleIndex].BackendRefs[j]
			emitted = append(emitted, backendRefKey{
				kind: string(ptr.Deref(ref.Kind, "Service")),
				key: client.ObjectKey{
					Namespace: string(ptr.Deref(ref.Namespace, gwapiv1.Namespace(httpRoute.Namespace))),
					Name:      string(ref.Name),
				},
			})
			weights = append(weights, ptr.Deref(ref.Weight, 1))
			priorities = append(priorities, controller.HTTPBackendRefPriority(ref))
		}
	}
	if !fromHTTPRoute {
		// The backendRefs the controller would keep.
		for i, r := range resolved {
			if r != nil {
				emitted = append(emitted, *r)
				weights = append(weights, ptr.Deref(rule.BackendRefs[i].Weight, 1))
				priorities = append(priorities, ptr.Deref(rule.BackendRefs[i].Priority, 0))
			}
		}
	}

	refs := &ruleBackendRefs{
		byHTTPRouteIndex: matchBackendRefs(resolved, emitted),
		byBackend:        make(map[client.ObjectKey][]int),
		backends:         make([]client.ObjectKey, len(emitted)),
		weights:          weights,
		priorities:       priorities,
	}
	fallback := make(map[client.ObjectKey]bool)
	for m, i := range refs.byHTTPRouteIndex {
		if weights[m] == 0 {
			refs.byHTTPRouteIndex[m] = zeroWeightBackendRef
			continue
		}
		if emitted[m].kind != "Backend" {
			continue
		}
		refs.backends[m] = emitted[m].key
		refs.byBackend[emitted[m].key] = append(refs.byBackend[emitted[m].key], i)
		// Without a backendPriority (priority 0 gets no filter), Envoy Gateway derives the priority
		// from the Backend's fallback setting.
		if priorities[m] == 0 {
			isFallback, ok := fallback[emitted[m].key]
			if !ok {
				var err error
				if isFallback, err = s.isFallbackBackend(ctx, emitted[m].key); err != nil {
					return nil, err
				}
				fallback[emitted[m].key] = isFallback
			}
			if isFallback {
				refs.priorities[m] = 1
			}
		}
	}
	return refs, nil
}

// isFallbackBackend reports whether the given Envoy Gateway Backend has its fallback setting, which
// makes Envoy Gateway give its endpoints priority 1 unless a backendPriority overrides it.
func (s *Server) isFallbackBackend(ctx context.Context, key client.ObjectKey) (bool, error) {
	var backend egv1a1.Backend
	if err := s.k8sClient.Get(ctx, key, &backend); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed to get Backend %s: %w", key, err)
	}
	return ptr.Deref(backend.Spec.Fallback, false), nil
}

// perBackendClusterRefIndex returns the index of the AIGatewayRoute backendRef of a per-backend
// cluster ("httproute/<ns>/<name>/rule/<N>/backend/<M>"). M is the index of the backendRef in the
// generated HTTPRoute, which differs from the AIGatewayRoute one when the controller left backendRefs
// out of it, so it is mapped through ruleBackendRefs.
func (s *Server) perBackendClusterRefIndex(ctx context.Context, aigwRoute *aigv1b1.AIGatewayRoute, ruleIndex, httpRouteIndex int) (int, *ruleBackendRefs, bool, error) {
	refs, err := s.ruleBackendRefs(ctx, aigwRoute, ruleIndex)
	if err != nil {
		return 0, nil, false, err
	}
	if httpRouteIndex >= len(refs.byHTTPRouteIndex) || refs.byHTTPRouteIndex[httpRouteIndex] < 0 {
		return 0, nil, false, nil
	}
	return refs.byHTTPRouteIndex[httpRouteIndex], refs, true, nil
}

// matchBackendRefs returns, for each emitted backendRef, the index of the resolved backendRef it
// was generated from, or ambiguousBackendRef. emitted is an order-preserving subsequence of
// resolved (nil entries are never emitted): an emitted backendRef was generated from a given
// resolved one when every way of embedding emitted in resolved agrees on it, i.e. when its leftmost
// and rightmost embeddings agree. When emitted is not a subsequence of resolved (the HTTPRoute and
// the AIGatewayRoute are a revision apart), every backendRef is ambiguous.
func matchBackendRefs(resolved []*backendRefKey, emitted []backendRefKey) []int {
	matches := func(i, m int) bool { return resolved[i] != nil && *resolved[i] == emitted[m] }
	result := make([]int, len(emitted))
	leftmost := make([]int, len(emitted))
	i := 0
	for m := range emitted {
		for i < len(resolved) && !matches(i, m) {
			i++
		}
		if i == len(resolved) {
			for m := range result {
				result[m] = ambiguousBackendRef
			}
			return result
		}
		leftmost[m] = i
		i++
	}
	i = len(resolved) - 1
	for m := len(emitted) - 1; m >= 0; m-- {
		for !matches(i, m) {
			i--
		}
		if leftmost[m] == i {
			result[m] = i
		} else {
			result[m] = ambiguousBackendRef
		}
		i--
	}
	return result
}

// localityBackend returns the Envoy Gateway Backend a locality was built from. Envoy Gateway
// (v1.8+) records it in the locality's metadata, on every locality built from the backend,
// including the per-zone localities of preferLocal and weightedZones.
func localityBackend(locality *endpointv3.LocalityLbEndpoints) (client.ObjectKey, bool) {
	eg, ok := locality.GetMetadata().GetFilterMetadata()[envoyGatewayMetadataNamespace]
	if !ok {
		return client.ObjectKey{}, false
	}
	for _, resource := range eg.GetFields()[envoyGatewayMetadataResourcesKey].GetListValue().GetValues() {
		fields := resource.GetStructValue().GetFields()
		if fields["kind"].GetStringValue() != "Backend" {
			continue
		}
		return client.ObjectKey{Namespace: fields["namespace"].GetStringValue(), Name: fields["name"].GetStringValue()}, true
	}
	return client.ObjectKey{}, false
}

// localityHTTPRouteBackendIndex returns the index of the HTTPRoute backendRef a locality was built
// from. Envoy Gateway names non-zonal localities after it in Locality.Region
// ("httproute/<ns>/<name>/rule/<N>/backend/<M>"); per-zone localities (preferLocal, weightedZones)
// only carry a Zone.
func localityHTTPRouteBackendIndex(locality *endpointv3.LocalityLbEndpoints) (int, bool) {
	region := locality.GetLocality().GetRegion()
	pos := strings.LastIndex(region, "/backend/")
	if pos < 0 {
		return 0, false
	}
	index, err := strconv.Atoi(region[pos+len("/backend/"):])
	return index, err == nil && index >= 0
}

// localityBackendRefIndex returns the index of the AIGatewayRoute backendRef the given locality,
// built from the given Backend, belongs to.
func (r *ruleBackendRefs) localityBackendRefIndex(locality *endpointv3.LocalityLbEndpoints, backend client.ObjectKey) (int, bool) {
	if m, ok := localityHTTPRouteBackendIndex(locality); ok && m < len(r.byHTTPRouteIndex) {
		// Region names the backendRef of the HTTPRoute revision Envoy Gateway translated, which may
		// not be the one read here (e.g. backendRefs sharing a Backend were reordered or removed while
		// a translation was in flight). Only trust it when the locality matches that backendRef on
		// everything Envoy Gateway translates from it: its Backend, weight and priority. Backend
		// endpoints are the same for every backendRef to the Backend, so when they all match, the
		// locality is what the backendRef read here would translate to, whichever revision built it.
		i := r.byHTTPRouteIndex[m]
		if i >= 0 && slices.Contains(r.byBackend[backend], i) &&
			int64(locality.GetLoadBalancingWeight().GetValue()) == int64(r.weights[m]) &&
			locality.GetPriority() == r.priorities[m] {
			return i, true
		}
	}
	if indices := r.byBackend[backend]; len(indices) == 1 && indices[0] >= 0 {
		return indices[0], true
	}
	if locality.GetLocality().GetRegion() != "" {
		return 0, false
	}
	// Per-zone localities (preferLocal, weightedZones) name no backendRef, and their weight is the
	// zone's, not the backendRef's, but they carry its priority. Among backendRefs sharing the Backend,
	// the one with the locality's priority owns it, when it is the only one: e.g. a scale tier failing
	// over to the default tier of the same upstream. As above, a locality that matches a backendRef on
	// Backend and priority translates the same whichever revision built it.
	owner := -1
	for m, i := range r.byHTTPRouteIndex {
		if i == zeroWeightBackendRef || r.backends[m] != backend || r.priorities[m] != locality.GetPriority() {
			continue
		}
		if owner != -1 || i < 0 {
			return 0, false
		}
		owner = i
	}
	return owner, owner != -1
}

// stampLoadAssignment stamps the backend name, upstream host and priority of the owning backendRef
// on the endpoints of each locality of the given ClusterLoadAssignment. It is used both for clusters
// with an inline LoadAssignment and for EDS ClusterLoadAssignments (PostEndpointsModify, which only
// runs when the Envoy Gateway "Endpoints" hook is enabled: always in standalone mode, opt-in on
// Kubernetes).
//
// The owning backendRef of each locality is not identified from the locality's position: a backend
// can span several localities (one per zone with preferLocal or weightedZones), and backendRefs that
// the controller left out of the HTTPRoute have no locality. Instead, it is identified from the
// HTTPRoute backendRef that Envoy Gateway names in the locality Region, matched to the AIGatewayRoute
// backendRef it was generated from (see ruleBackendRefs), or, for per-zone localities, from the
// Backend that Envoy Gateway records in the locality metadata when a single backendRef was
// translated for it. A locality whose backendRef cannot be told is left unstamped, so requests to it
// fail rather than use another backend's configuration.
func (s *Server) stampLoadAssignment(ctx context.Context, clusterName string, cla *endpointv3.ClusterLoadAssignment, aigwRoute *aigv1b1.AIGatewayRoute, ruleIndex, backendRefIndex int) error {
	rule := &aigwRoute.Spec.Rules[ruleIndex]
	stamp := func(endpoints *endpointv3.LocalityLbEndpoints, i int) {
		backendRef := rule.BackendRefs[i]
		s.applyLegacyBackendRefPriority(endpoints, backendRef.Priority, clusterName, backendRef.Name)
		for _, endpoint := range endpoints.LbEndpoints {
			setEndpointMetadataBackendName(endpoint, aigwRoute.Namespace, backendRef.Name, aigwRoute.Name, ruleIndex, i)
			stampUpstreamHostMetadata(endpoint)
		}
	}
	if backendRefIndex != noBackendRefIndex {
		// backendRefIndex is the HTTPRoute backendRef index from the cluster name. The cluster was
		// translated from an HTTPRoute revision that may not be the one read here (e.g. backendRefs
		// were reordered while a translation was in flight), so, as for shared clusters, only stamp
		// localities that match the backendRef on its Backend and priority.
		i, refs, ok, err := s.perBackendClusterRefIndex(ctx, aigwRoute, ruleIndex, backendRefIndex)
		if err != nil {
			return err
		}
		if !ok {
			s.log.Info("cannot tell which backendRef a per-backend cluster belongs to; not setting its backend metadata",
				"cluster_name", clusterName, "backend_index", backendRefIndex)
			return nil
		}
		for _, endpoints := range cla.Endpoints {
			backend, hasBackend := localityBackend(endpoints)
			if (hasBackend && backend != refs.backends[backendRefIndex]) || endpoints.GetPriority() != refs.priorities[backendRefIndex] {
				s.log.Info("cluster locality does not match the backendRef of its per-backend cluster; not setting its backend metadata",
					"cluster_name", clusterName, "backend", backend.String(), "priority", endpoints.GetPriority())
				continue
			}
			stamp(endpoints, i)
		}
		return nil
	}

	hasBackendMetadata := slices.ContainsFunc(cla.Endpoints, func(l *endpointv3.LocalityLbEndpoints) bool {
		_, ok := localityBackend(l)
		return ok
	})
	if hasBackendMetadata {
		refs, err := s.ruleBackendRefs(ctx, aigwRoute, ruleIndex)
		if err != nil {
			return err
		}
		for _, endpoints := range cla.Endpoints {
			backend, _ := localityBackend(endpoints)
			if i, ok := refs.localityBackendRefIndex(endpoints, backend); ok {
				stamp(endpoints, i)
				continue
			}
			s.log.Info("cannot tell which backendRef a cluster locality belongs to; not setting its backend metadata",
				"cluster_name", clusterName, "backend", backend.String(), "matching_backend_refs", len(refs.byBackend[backend]))
		}
		return nil
	}

	// Envoy Gateway before v1.8 records no Backend on localities. Fall back to its one locality
	// per non-zero-weight backendRef, in order.
	var lbEndpointIndex int
	for i, backendRef := range rule.BackendRefs {
		// The weight of 0 means this backend is disabled and is not included in the LoadAssignment by EG,
		// so we skip it here.
		if backendRef.Weight != nil && *backendRef.Weight == 0 {
			continue
		}
		// rule.BackendRefs comes from a fresh s.k8sClient.Get(&aigwRoute); the LoadAssignment is
		// whatever Envoy Gateway translated for this cluster. The two can be a revision apart, so the
		// rule can carry more non-zero-weight BackendRefs than the cluster has endpoint groups (e.g. an
		// AIGatewayRoute gained a BackendRef whose AIServiceBackend does not resolve yet, so the
		// generated HTTPRoute - and the cluster - stay a revision behind). lbEndpointIndex only
		// increases, so once it is out of range every remaining backendRef is too; stop rather than
		// index out of bounds. The unmatched backend(s) get their endpoint metadata stamped on a later
		// reconcile once the counts agree.
		if lbEndpointIndex >= len(cla.Endpoints) {
			s.log.Info("cluster LoadAssignment has fewer endpoint groups than non-zero-weight backendRefs",
				"cluster_name", clusterName, "backend_index", i,
				"load_assignment_endpoints", len(cla.Endpoints))
			break
		}
		stamp(cla.Endpoints[lbEndpointIndex], i)
		lbEndpointIndex++
	}
	return nil
}

// gatewaysOfAISnapshot returns the Gateways owning a snapshot with AI Gateway clusters.
// When they cannot be told, it logs what the snapshot's AI traffic goes without.
func (s *Server) gatewaysOfAISnapshot(routes []*routev3.RouteConfiguration) []client.ObjectKey {
	gateways := gatewaysInSnapshot(routes)
	if len(gateways) == 0 {
		routeConfigs := make([]string, 0, len(routes))
		for _, r := range routes {
			routeConfigs = append(routeConfigs, r.GetName())
		}
		s.log.Error(nil, "cannot tell which Gateway this xDS snapshot belongs to; forwarding no dynamic metadata, so credentialOverride.fromDynamicMetadata falls back to the configured credential, and applying no forward proxy",
			"route_configs", routeConfigs)
	}
	return gateways
}

// snapshotGatewayConfigs holds the GatewayConfig of each Gateway owning an xDS snapshot. It is looked
// up once per translation because every AI cluster of the snapshot needs it, and a GatewayConfig
// missing from the cache costs an API server read per lookup.
type snapshotGatewayConfigs map[client.ObjectKey]gatewayConfigLookup

// gatewayConfigLookup is the result of gatewayConfigForGateway for one Gateway.
type gatewayConfigLookup struct {
	config *aigv1b1.GatewayConfig
	// err is the NotFound error of a GatewayConfig the Gateway was stamped with but that is gone. It
	// fails only the forward proxy of the Gateway's AI clusters.
	err error
}

// resolveSnapshotGatewayConfigs looks up the GatewayConfig of each of the gateways. A failed read fails
// the translation.
func (s *Server) resolveSnapshotGatewayConfigs(ctx context.Context, gateways []client.ObjectKey) (snapshotGatewayConfigs, error) {
	configs := make(snapshotGatewayConfigs, len(gateways))
	for _, key := range gateways {
		config, err := s.gatewayConfigForGateway(ctx, key.Name, key.Namespace)
		if err != nil && !apierrors.IsNotFound(err) {
			return nil, err
		}
		configs[key] = gatewayConfigLookup{config: config, err: err}
	}
	return configs, nil
}

// metadataForwardingNamespaces returns the untyped dynamic metadata namespaces Envoy forwards to the
// external processor on the AI traffic of the snapshot. The declaration is the Gateway's, not the
// routes'; under mergeGateways theirs combine.
//
// This covers every Gateway of a snapshot, plain HTTPRoute ones included, so a missing GatewayConfig
// forwards nothing here; only the forward proxy of an AIGatewayRoute fails closed.
func (c snapshotGatewayConfigs) metadataForwardingNamespaces() []string {
	var namespaces []string
	for _, lookup := range c {
		if lookup.config == nil || lookup.config.Spec.ExtProc == nil {
			continue
		}
		namespaces = append(namespaces, lookup.config.Spec.ExtProc.MetadataForwardingNamespaces...)
	}
	slices.Sort(namespaces)
	return slices.Compact(namespaces)
}

// gatewaysInSnapshot returns the Gateways owning a snapshot, without duplicates. Envoy Gateway
// records the owning Gateway on virtual hosts only; Listener and RouteConfiguration carry none.
func gatewaysInSnapshot(routes []*routev3.RouteConfiguration) []client.ObjectKey {
	var gateways []client.ObjectKey
	for _, r := range routes {
		for _, vh := range r.GetVirtualHosts() {
			eg, ok := vh.GetMetadata().GetFilterMetadata()[envoyGatewayMetadataNamespace]
			if !ok {
				continue
			}
			resources, ok := eg.GetFields()[envoyGatewayMetadataResourcesKey]
			if !ok {
				continue
			}
			for _, resource := range resources.GetListValue().GetValues() {
				fields := resource.GetStructValue().GetFields()
				if fields["kind"].GetStringValue() != "Gateway" {
					continue
				}
				key := client.ObjectKey{
					Namespace: fields["namespace"].GetStringValue(),
					Name:      fields["name"].GetStringValue(),
				}
				if key.Namespace == "" || key.Name == "" || slices.Contains(gateways, key) {
					continue
				}
				gateways = append(gateways, key)
			}
		}
	}
	return gateways
}

// gatewayConfigForGateway returns the GatewayConfig named by the Gateway's
// "aigateway.envoyproxy.io/gateway-config" annotation. It returns nil when the Gateway, the
// annotation, or a GatewayConfig that was never applied is absent.
//
// A Gateway or GatewayConfig missing from the cache is read from the API server: Envoy Gateway can
// translate a Gateway before the cache sees it or its GatewayConfig, and reading that as "no
// GatewayConfig" would leave out its forward proxy, so the provider would be dialed directly. For the
// same reason a missing GatewayConfig the controller has already stamped on the Gateway fails the
// translation. Without the stamp it was never applied, and the controller uses the defaults too.
func (s *Server) gatewayConfigForGateway(ctx context.Context, gatewayName, gatewayNamespace string) (*aigv1b1.GatewayConfig, error) {
	var gateway gwapiv1.Gateway
	if err := s.getWithAPIReaderFallback(ctx, client.ObjectKey{Name: gatewayName, Namespace: gatewayNamespace}, &gateway, true); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get Gateway %s/%s: %w", gatewayNamespace, gatewayName, err)
	}
	configName, ok := gateway.Annotations[gatewayConfigAnnotationKey]
	if !ok || configName == "" {
		return nil, nil
	}
	// The GatewayConfig must be in the same namespace as the Gateway.
	var gatewayConfig aigv1b1.GatewayConfig
	if err := s.getWithAPIReaderFallback(ctx, client.ObjectKey{Name: configName, Namespace: gatewayNamespace}, &gatewayConfig, true); err != nil {
		if apierrors.IsNotFound(err) && gateway.Annotations[gatewayConfigHashAnnotationKey] == "" {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get GatewayConfig %s/%s: %w", gatewayNamespace, configName, err)
	}
	return &gatewayConfig, nil
}

// parseHTTPRouteRuleFromRouteName extracts the owning HTTPRoute and rule index from a route name
// generated by Envoy Gateway, formatted as "httproute/<namespace>/<name>/rule/<index>/match/<...>".
func parseHTTPRouteRuleFromRouteName(name string) (key client.ObjectKey, ruleIndex int, ok bool) {
	parts := strings.Split(name, "/")
	if len(parts) < 5 || parts[0] != "httproute" || parts[3] != "rule" || parts[1] == "" || parts[2] == "" {
		return client.ObjectKey{}, 0, false
	}
	ruleIndex, err := strconv.Atoi(parts[4])
	if err != nil || ruleIndex < 0 {
		return client.ObjectKey{}, 0, false
	}
	return client.ObjectKey{Namespace: parts[1], Name: parts[2]}, ruleIndex, true
}

// enableRouterLevelAIGatewayExtProcOnRoute checks if the extproc filter should be enabled for routes
// that are generated by AIGateway. It modifies the route configuration to enable the extproc filter
// for those routes. It returns true if any route was modified.
func (s *Server) enableRouterLevelAIGatewayExtProcOnRoute(routeConfig *routev3.RouteConfiguration) (bool, error) {
	enabled := false
	fcAny, err := toAny(&routev3.FilterConfig{
		Config: &anypb.Any{},
	})
	if err != nil {
		return false, fmt.Errorf("failed to marshal FilterConfig to Any: %w", err)
	}

	for _, vh := range routeConfig.VirtualHosts {
		for _, route := range vh.Routes {
			aiGatewayGenerated := s.isRouteGeneratedByAIGateway(route)
			if aiGatewayGenerated {
				enabled = true
				if route.TypedPerFilterConfig == nil {
					route.TypedPerFilterConfig = make(map[string]*anypb.Any)
				}
				// Enable the extproc filter for this route.
				route.TypedPerFilterConfig[aiGatewayExtProcName] = fcAny

				routeName := routeNameFromEnvoyGatewayMetadata(route)
				if routeName == "" {
					routeName = routeNameFromRouteConfigName(routeConfig.Name)
				}
				if routeName == "" {
					routeName = route.Name
				}
				ensureRouteInternalMetadata(route).Fields[internalapi.InternalMetadataRouteNameKey] = structpb.NewStringValue(routeName)
			}
		}
	}
	return enabled, nil
}

// insertRouterLevelAIGatewayExtProcExtProc inserts the AI Gateway external processor filter into the listener's filter chains.
func (s *Server) insertRouterLevelAIGatewayExtProc(listener *listenerv3.Listener) error {
	// First, get the filter chains from the listener.
	filterChains := listener.GetFilterChains()
	defaultFC := listener.DefaultFilterChain
	if defaultFC != nil {
		filterChains = append(filterChains, defaultFC)
	}
	// Go over all of the chains, and add the endpoint picker external processor filters.
	for _, currChain := range filterChains {
		httpConManager, hcmIndex, err := findHCM(currChain)
		if hcmIndex == -1 {
			// Chains without an HCM (e.g. TCP/UDP routes) cannot host the ext_proc filter.
			s.log.Error(err, "skipping filter chain without an HTTP connection manager", "listener", listener.Name)
			continue
		}
		// Check if the extproc filter is already present.
		if !shouldAIGatewayExtProcBeInserted(httpConManager.HttpFilters) {
			return nil // The filter is already present, nothing to do.
		}
		epAny, err := toAny(&extprocv3.ExternalProcessor{
			GrpcService: &corev3.GrpcService{
				TargetSpecifier: &corev3.GrpcService_EnvoyGrpc_{
					EnvoyGrpc: &corev3.GrpcService_EnvoyGrpc{
						ClusterName: extProcUDSClusterName,
					},
				},
			},
			MetadataOptions: &extprocv3.MetadataOptions{
				ReceivingNamespaces: &extprocv3.MetadataOptions_MetadataNamespaces{
					Untyped: []string{aigv1b1.AIGatewayFilterMetadataNamespace},
				},
			},
			ProcessingMode: &extprocv3.ProcessingMode{
				RequestHeaderMode:   extprocv3.ProcessingMode_SEND,
				RequestBodyMode:     extprocv3.ProcessingMode_BUFFERED,
				RequestTrailerMode:  extprocv3.ProcessingMode_SKIP,
				ResponseHeaderMode:  extprocv3.ProcessingMode_SEND,
				ResponseBodyMode:    extprocv3.ProcessingMode_BUFFERED,
				ResponseTrailerMode: extprocv3.ProcessingMode_SKIP,
			},
			MessageTimeout:    durationpb.New(10 * time.Second),
			FailureModeAllow:  false,
			AllowModeOverride: true,
		})
		if err != nil {
			return fmt.Errorf("failed to marshal ExternalProcessor to Any: %w", err)
		}

		extProcFilter := &httpconnectionmanagerv3.HttpFilter{
			Name:       aiGatewayExtProcName,
			Disabled:   true, // Disable the filter by default, it will be enabled per route where the route is generated by AIGateway.
			ConfigType: &httpconnectionmanagerv3.HttpFilter_TypedConfig{TypedConfig: epAny},
		}

		// Insert the AI Gateway extproc filter as the first extproc filter.
		if err = insertAIGatewayExtProcFilter(httpConManager, extProcFilter); err != nil {
			return fmt.Errorf("failed to insert AI Gateway extproc filter: %w", err)
		}
		// Match the :scheme pseudo-header to the upstream transport protocol.
		httpConManager.SchemeHeaderTransformation = &corev3.SchemeHeaderTransformation{
			MatchUpstream: true,
		}
		hcAny, err := toAny(httpConManager)
		if err != nil {
			return fmt.Errorf("failed to marshal updated HCM to Any: %w", err)
		}
		// Write the updated HCM back to the filter chain.
		currChain.Filters[hcmIndex].ConfigType = &listenerv3.Filter_TypedConfig{TypedConfig: hcAny}
	}
	return nil
}

func (s *Server) isRouteGeneratedByAIGateway(route *routev3.Route) bool {
	// The route metadata should look like this:
	//
	//	filterMetadata:
	//	 envoy-gateway:
	//	   resources:
	//	   - annotations:
	//	       ai-gateway-generated: true
	//      ....
	//
	// where "ai-gateway-generated" is the annotation that indicates that the route was generated by AIGateway.
	// The below is to find it and enable the extproc filter for that route if it is found.
	if route.Metadata == nil || route.Metadata.FilterMetadata == nil {
		s.log.Info("no metadata found in the route, skipping", "route", route.Name)
		return false
	}

	eg, ok := route.Metadata.FilterMetadata["envoy-gateway"]
	if !ok {
		s.log.Info("no envoy-gateway metadata found in the route, skipping", "route", route.Name)
		return false
	}
	resources, ok := eg.Fields["resources"]
	if !ok {
		s.log.Info("no resources found in the envoy-gateway metadata, skipping", "route", route.Name)
		return false
	}
	if resources.GetListValue() == nil || len(resources.GetListValue().Values) == 0 {
		s.log.Info("no resources found in the envoy-gateway metadata, skipping", "route", route.Name)
		return false
	}

	if s.isStandAloneMode {
		// In stand-alone mode, we don't have annotations to check, so instead use the name prefix.
		for _, resource := range resources.GetListValue().Values {
			// Skips all the MCP-related resources.
			if name, ok := resource.GetStructValue().Fields["name"]; ok {
				if strings.HasPrefix(name.GetStringValue(), internalapi.MCPGeneratedResourceCommonPrefix) {
					return false
				}
			}
		}
		return true
	}

	// Walk through the resources to find the AIGateway-generated HTTPRoute annotation.
	for _, resource := range resources.GetListValue().Values {
		if resource.GetStructValue() == nil {
			s.log.Info("resource is not a struct, skipping", "route", route.Name, "resource", resource)
			continue
		}
		annotations, ok := resource.GetStructValue().Fields["annotations"]
		if !ok {
			s.log.Info("no annotations found in the resource, skipping", "route", route.Name, "resource", resource)
			continue
		}
		if annotations.GetStructValue() == nil {
			s.log.Info("annotations is not a struct, skipping", "route", route.Name, "resource", resource)
			continue
		}
		_, ok = annotations.GetStructValue().Fields[internalapi.AIGatewayGeneratedHTTPRouteAnnotation]
		if ok {
			return true
		}
	}
	return false
}

func routeNameFromRouteConfigName(routeConfigName string) string {
	// Envoy Gateway generated route config names follow:
	// httproute/<namespace>/<route_name>/rule/<index>.
	// We rely on this format for the fallback route name extraction when
	// resource metadata does not carry the route name explicitly.
	parts := strings.Split(routeConfigName, "/")
	if len(parts) >= 3 && parts[0] == "httproute" {
		return fmt.Sprintf("%s/%s", parts[1], parts[2])
	}
	return ""
}

func routeNameFromEnvoyGatewayMetadata(route *routev3.Route) string {
	if route.Metadata == nil || route.Metadata.FilterMetadata == nil {
		return ""
	}
	eg, ok := route.Metadata.FilterMetadata["envoy-gateway"]
	if !ok || eg == nil || eg.Fields == nil {
		return ""
	}
	resources, ok := eg.Fields["resources"]
	if !ok || resources.GetListValue() == nil {
		return ""
	}
	for _, resource := range resources.GetListValue().Values {
		resourceStruct := resource.GetStructValue()
		if resourceStruct == nil || resourceStruct.Fields == nil {
			continue
		}
		namespace, ok := resourceStruct.Fields["namespace"]
		if ok && namespace.GetStringValue() != "" {
			name, nameOK := resourceStruct.Fields["name"]
			if nameOK && name.GetStringValue() != "" {
				return fmt.Sprintf("%s/%s", namespace.GetStringValue(), name.GetStringValue())
			}
		}
		name, ok := resourceStruct.Fields["name"]
		if ok && name.GetStringValue() != "" {
			return name.GetStringValue()
		}
	}
	return ""
}

// endpointUpstreamHost returns the DNS hostname of the given endpoint, or "" if it has none.
//
// Envoy Gateway translates a Backend `fqdn` endpoint so that the FQDN lands in
// Endpoint.Address.SocketAddress.Address, while Endpoint.Hostname is populated only from the Backend's
// optional top-level `hostname` field (EG NewDestEndpoint takes the FQDN as `host` and bep.Hostname as
// `hostname`). So for a normal Bedrock/VPCE backend Endpoint.Hostname is empty and the resolvable name is
// the socket address. We therefore resolve in order: Endpoint.Hostname if set, otherwise the socket
// address when it is a DNS name. An IP-literal socket address is rejected — signing over an IP matches no
// AWS endpoint — so such an endpoint yields no stamp and the signer falls back to the region default.
func endpointUpstreamHost(lbEndpoint *endpointv3.LbEndpoint) string {
	endpoint := lbEndpoint.GetEndpoint()
	if endpoint == nil {
		return ""
	}
	if hostname := endpoint.GetHostname(); hostname != "" {
		return hostname
	}
	// An IP-literal socket address is rejected
	if addr := endpoint.GetAddress().GetSocketAddress().GetAddress(); addr != "" && net.ParseIP(addr) == nil {
		return addr
	}
	return ""
}

// stampUpstreamHostMetadata stamps the resolved upstream host on the endpoint's metadata at
// config-translation time, so the data plane (e.g. the AWS backend auth handler, for SigV4 signing)
// uses the real upstream endpoint instead of re-deriving it at request time. It stamps every endpoint
// with a resolvable hostname regardless of provider: unused by non-AWS backends, but harmless — unlike
// gating on an AWS-Bedrock hostname pattern, it doesn't silently drop custom/VPCE hosts that don't match
// a known AWS naming convention (e.g. bedrock.corp.internal, bedrock-runtime-fips.<region>.amazonaws.com).
func stampUpstreamHostMetadata(endpoint *endpointv3.LbEndpoint) {
	if host := endpointUpstreamHost(endpoint); host != "" {
		setEndpointMetadataUpstreamHost(endpoint, host)
	}
}

func ensureRouteInternalMetadata(route *routev3.Route) *structpb.Struct {
	if route.Metadata == nil {
		route.Metadata = &corev3.Metadata{}
	}
	if route.Metadata.FilterMetadata == nil {
		route.Metadata.FilterMetadata = make(map[string]*structpb.Struct)
	}
	m, ok := route.Metadata.FilterMetadata[internalapi.InternalEndpointMetadataNamespace]
	if !ok || m == nil {
		m = &structpb.Struct{}
		route.Metadata.FilterMetadata[internalapi.InternalEndpointMetadataNamespace] = m
	}
	if m.Fields == nil {
		m.Fields = make(map[string]*structpb.Value)
	}
	return m
}

// setClusterMetadataBackendName sets the backend name on cluster-level metadata.
// This is used when endpoint-level metadata is unavailable (e.g. LoadAssignment is nil)
// or for AIGatewayRoute InferencePool backends where cluster-level metadata is preferred.
func setClusterMetadataBackendName(cluster *clusterv3.Cluster, namespace, name, routeName string, routeRuleIndex, refIndex int) {
	if cluster.Metadata == nil {
		cluster.Metadata = &corev3.Metadata{}
	}
	if cluster.Metadata.FilterMetadata == nil {
		cluster.Metadata.FilterMetadata = make(map[string]*structpb.Struct)
	}
	m, ok := cluster.Metadata.FilterMetadata[internalapi.InternalEndpointMetadataNamespace]
	if !ok {
		m = &structpb.Struct{}
		cluster.Metadata.FilterMetadata[internalapi.InternalEndpointMetadataNamespace] = m
	}
	if m.Fields == nil {
		m.Fields = make(map[string]*structpb.Value)
	}
	m.Fields[internalapi.InternalMetadataBackendNameKey] = structpb.NewStringValue(
		internalapi.PerRouteRuleRefBackendName(namespace, name, routeName, routeRuleIndex, refIndex),
	)
}

// ensureEndpointAIGatewayMetadata returns the AI Gateway filter-metadata struct for the endpoint,
// creating the metadata containers as needed.
func ensureEndpointAIGatewayMetadata(endpoint *endpointv3.LbEndpoint) *structpb.Struct {
	if endpoint.Metadata == nil {
		endpoint.Metadata = &corev3.Metadata{}
	}
	if endpoint.Metadata.FilterMetadata == nil {
		endpoint.Metadata.FilterMetadata = make(map[string]*structpb.Struct)
	}
	m, ok := endpoint.Metadata.FilterMetadata[internalapi.InternalEndpointMetadataNamespace]
	if !ok {
		m = &structpb.Struct{}
		endpoint.Metadata.FilterMetadata[internalapi.InternalEndpointMetadataNamespace] = m
	}
	if m.Fields == nil {
		m.Fields = make(map[string]*structpb.Value)
	}
	return m
}

func setEndpointMetadataBackendName(endpoint *endpointv3.LbEndpoint, namespace, name, routeName string, routeRuleIndex, refIndex int) {
	ensureEndpointAIGatewayMetadata(endpoint).Fields[internalapi.InternalMetadataBackendNameKey] = structpb.NewStringValue(
		internalapi.PerRouteRuleRefBackendName(namespace, name, routeName, routeRuleIndex, refIndex),
	)
}

// setEndpointMetadataUpstreamHost stores the resolved upstream host on endpoint-level metadata so the
// upstream ext_proc filter can forward it to backend auth handlers that need it (e.g. AWS SigV4 signing).
func setEndpointMetadataUpstreamHost(endpoint *endpointv3.LbEndpoint, host string) {
	ensureEndpointAIGatewayMetadata(endpoint).Fields[internalapi.InternalMetadataUpstreamHostKey] = structpb.NewStringValue(host)
}

func shouldAIGatewayExtProcBeInserted(filters []*httpconnectionmanagerv3.HttpFilter) bool {
	for _, f := range filters {
		if f.Name == aiGatewayExtProcName {
			return false
		}
	}
	return true
}

// insertAIGatewayExtProcFilter inserts the AI Gateway extproc filter into the HTTP connection manager.
//
// The order is mostly simple: make sure that the AI Gateway extproc filter is the first extproc filter in the
// standard Envoy Gateway order. See:
// https://github.com/envoyproxy/gateway/blob/f1e6dab770fabc70d175237380eedfc1f9b1a9e5/internal/xds/translator/httpfilters.go#L93
//
// There is one exception: the HTTP buffer filter (envoy.filters.http.buffer). In Envoy Gateway's canonical
// filter order the buffer filter is placed *before* the ext_proc filters, so a user who raises the request
// buffer limit via the buffer filter (e.g. through an EnvoyPatchPolicy) expects that limit to apply to the AI
// Gateway extproc as well. The AI Gateway extproc runs with RequestBodyMode: BUFFERED, so inserting it ahead of
// the buffer filter would make it buffer the request body against the (smaller) default per-connection buffer
// limit and reject large request bodies with a 413 before the buffer filter's larger limit can take effect. To
// avoid this, when a buffer filter sits at or after the chosen insertion point we insert the AI Gateway extproc
// immediately after the last buffer filter instead. The AI Gateway extproc is then the first ext_proc filter to
// run after the buffer filter (not necessarily the first ext_proc filter overall), so a user-supplied ext_proc
// placed ahead of the buffer filter, e.g. api-key auth, still runs before it.
func insertAIGatewayExtProcFilter(mgr *httpconnectionmanagerv3.HttpConnectionManager, filter *httpconnectionmanagerv3.HttpFilter) error {
	insertIndex := -1
outer:
	for i, existingFilter := range mgr.HttpFilters { // TODO: Maybe searching backwards is faster, but not sure if it's worth the complexity.
		for _, prefix := range afterExtProcFilterPrefixes {
			if strings.HasPrefix(existingFilter.Name, prefix) {
				insertIndex = i
				break outer
			}
		}
	}
	if insertIndex == -1 {
		return errors.New("failed to find insertion point for AI Gateway extproc filter")
	}

	// Find the last buffer filter so we can insert the AI Gateway extproc after it (see the buffer-filter
	// exception in the function doc above).
	lastBufferIndex := -1
	for i, existingFilter := range mgr.HttpFilters {
		if strings.HasPrefix(existingFilter.Name, egv1a1.EnvoyFilterBuffer.String()) {
			lastBufferIndex = i
		}
	}
	// When the buffer filter sits at or after the ext_proc insertion point, insert the AI Gateway extproc
	// immediately after it instead. Behavior is unchanged when no buffer filter exists (lastBufferIndex == -1).
	if lastBufferIndex >= insertIndex {
		insertIndex = lastBufferIndex + 1
	}

	mgr.HttpFilters = append(mgr.HttpFilters, filter)
	copy(mgr.HttpFilters[insertIndex+1:], mgr.HttpFilters[insertIndex:])
	mgr.HttpFilters[insertIndex] = filter
	return nil
}

var afterExtProcFilterPrefixes = []string{
	egv1a1.EnvoyFilterExtProc.String(),
	egv1a1.EnvoyFilterWasm.String(),
	egv1a1.EnvoyFilterLua.String(),
	egv1a1.EnvoyFilterRBAC.String(),
	egv1a1.EnvoyFilterLocalRateLimit.String(),
	egv1a1.EnvoyFilterRateLimit.String(),
	egv1a1.EnvoyFilterCustomResponse.String(),
	egv1a1.EnvoyFilterCredentialInjector.String(),
	egv1a1.EnvoyFilterCompressor.String(),
	egv1a1.EnvoyFilterRouter.String(),
}

// findListenerRouteConfigs extracts route configuration names from the listener's filter chains.
func findListenerRouteConfigs(listener *listenerv3.Listener) []string {
	var names []string
	// First, get the filter chains from the listener.
	for _, filterChain := range listener.FilterChains {
		httpConManager, _, err := findHCM(filterChain)
		if err != nil {
			continue // Skip this filter chain if it doesn't have an HTTP connection manager.
		}
		rds := httpConManager.GetRds()
		if rds == nil {
			continue // Skip if no route discovery service is configured.
		}
		if rds.RouteConfigName != "" {
			names = append(names, rds.RouteConfigName)
		}
	}
	httpConManager, _, err := findHCM(listener.DefaultFilterChain)
	if err != nil {
		return names // Return names collected so far, even if default filter chain has no HCM.
	}
	rds := httpConManager.GetRds()
	if rds == nil {
		return names // Return names collected so far, even if no RDS in default filter chain.
	}
	return append(names, rds.RouteConfigName) // Add default filter chain's route config name.
}
