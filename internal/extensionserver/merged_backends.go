// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extensionserver

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	egv1a1 "github.com/envoyproxy/gateway/api/v1alpha1"
	clusterv3 "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	routev3 "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	"google.golang.org/protobuf/types/known/structpb"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
)

// mergedBackendFromCluster reports the identifier ("namespace/name/port") of the Envoy Gateway Backend
// that an Envoy Gateway MergeBackends cluster was merged from, and whether the cluster is one at all.
//
// It parses the cluster name, as parseAIGatewayClusterName does for per-rule clusters. Envoy Gateway
// names a merged cluster "<kind>/<namespace>/<name>/<port>[/<protocol>]" with the kind in lower case,
// so a Backend's starts with "backend/". AIServiceBackend can only reference a Backend, so only those
// are clusters AI Gateway has to handle, and none exists when MergeBackends is off. The port is the
// backendRef port, 0 when unset, which Envoy Gateway merges on, so a Backend referenced on two ports
// gets two clusters that the port tells apart.
func mergedBackendFromCluster(cluster *clusterv3.Cluster) (string, bool) {
	return mergedBackendFromClusterName(cluster.GetName())
}

// parseMergedBackendClusterName parses the name of an Envoy Gateway MergeBackends cluster merged from
// a Backend, "backend/<namespace>/<name>/<port>[/<protocol>]".
func parseMergedBackendClusterName(clusterName string) (namespace, name, port string, ok bool) {
	parts := strings.Split(clusterName, "/")
	if (len(parts) != 4 && len(parts) != 5) || parts[0] != "backend" || parts[1] == "" || parts[2] == "" {
		return "", "", "", false
	}
	if _, err := strconv.ParseUint(parts[3], 10, 16); err != nil {
		return "", "", "", false
	}
	return parts[1], parts[2], parts[3], true
}

// mergedBackendFromClusterName is mergedBackendFromCluster for a cluster known by name, such as one a
// route sends to.
func mergedBackendFromClusterName(name string) (string, bool) {
	namespace, backend, port, ok := parseMergedBackendClusterName(name)
	if !ok {
		return "", false
	}
	return mergedBackendIdentifier(namespace+"/"+backend, port), true
}

// mergedBackendIdentifier returns the identifier of the Backend ("namespace/name") on the port.
func mergedBackendIdentifier(backend, port string) string {
	return backend + "/" + port
}

// routeActionClusters returns every cluster the route action can send a request to.
func routeActionClusters(action *routev3.RouteAction) []string {
	if c := action.GetCluster(); c != "" {
		return []string{c}
	}
	var clusters []string
	for _, wc := range action.GetWeightedClusters().GetClusters() {
		if wc.GetName() != "" {
			clusters = append(clusters, wc.GetName())
		}
	}
	return clusters
}

// resolveMergedBackendClusters finds the Envoy Gateway MergeBackends clusters that AIGatewayRoutes
// send to, and writes the index each of those routes needs to resolve its backend on them.
//
// A merged cluster is shared by every route that uses the Backend, so it cannot carry the
// route-scoped backend name that a per-rule cluster carries in its endpoint metadata. Envoy routes
// are not shared, though: Envoy Gateway still creates one per HTTPRoute rule. So each AI route gets
// an index from merged Backend to backend name (InternalMetadataMergedBackendNamesKey), and the
// upstream external processor picks the entry for the Backend of the cluster that was selected.
//
// It returns the merged clusters that an AIGatewayRoute reaches, keyed by cluster name, with the
// Backend each was merged from. Every one of them gets the upstream filters, even when no index
// entry could be written for it, so that such a request fails in the external processor instead of
// reaching the provider without translation or credentials. It returns nil when no cluster is
// merged, so nothing changes when MergeBackends is off.
func (s *Server) resolveMergedBackendClusters(ctx context.Context, clusters []*clusterv3.Cluster, routeConfigs []*routev3.RouteConfiguration) (map[string]string, error) {
	mergedBackends := make(map[string]string)
	for _, c := range clusters {
		if backend, ok := mergedBackendFromCluster(c); ok {
			mergedBackends[c.GetName()] = backend
		}
	}
	if len(mergedBackends) == 0 {
		return nil, nil
	}

	routeCache := make(map[client.ObjectKey]*aigv1b1.AIGatewayRoute)
	backendCache := make(map[client.ObjectKey]*aigv1b1.AIServiceBackend)
	used := make(map[string]string)
	// AIGatewayRoute -> the merged clusters its rules send to.
	clustersOfRoute := make(map[client.ObjectKey]sets.Set[string])
	for _, rc := range routeConfigs {
		for _, vh := range rc.GetVirtualHosts() {
			for _, route := range vh.GetRoutes() {
				var mergedClusters []string
				for _, c := range routeActionClusters(route.GetRoute()) {
					if _, ok := mergedBackends[c]; ok {
						mergedClusters = append(mergedClusters, c)
					}
				}
				if len(mergedClusters) == 0 || !s.isRouteGeneratedByAIGateway(route) {
					// A route that AI Gateway does not own carries no index, and the external processor
					// passes its requests through unchanged.
					continue
				}
				for _, c := range mergedClusters {
					used[c] = mergedBackends[c]
				}
				if key, _, ok := parseHTTPRouteRuleFromRouteName(route.GetName()); ok {
					if clustersOfRoute[key] == nil {
						clustersOfRoute[key] = sets.New[string]()
					}
					clustersOfRoute[key].Insert(mergedClusters...)
				}
				index, err := s.mergedBackendIndexForRoute(ctx, route, mergedClusters, mergedBackends, routeCache, backendCache)
				if err != nil {
					return nil, err
				}
				if len(index) > 0 {
					ensureRouteInternalMetadata(route).Fields[internalapi.InternalMetadataMergedBackendNamesKey] = structpb.NewStringValue(
						internalapi.EncodeMergedBackendNames(index))
				}
			}
		}
	}
	s.logForwardProxyNotAppliedOnMergedClusters(ctx, routeCache, clustersOfRoute)
	return used, nil
}

// logForwardProxyNotAppliedOnMergedClusters logs an error for each AIGatewayRoute that sends to an Envoy
// Gateway MergeBackends cluster while its Gateway's GatewayConfig configures a forward proxy. The forward
// proxy is only applied to per-rule clusters, so its requests on those clusters bypass the proxy.
//
// TODO: remove once the forward proxy is applied to merged clusters.
func (s *Server) logForwardProxyNotAppliedOnMergedClusters(
	ctx context.Context,
	routeCache map[client.ObjectKey]*aigv1b1.AIGatewayRoute,
	clustersOfRoute map[client.ObjectKey]sets.Set[string],
) {
	for key, clusters := range clustersOfRoute {
		aigwRoute := routeCache[key]
		if aigwRoute == nil {
			continue
		}
		addr, err := s.resolveForwardProxyAddr(ctx, aigwRoute)
		if err != nil {
			s.log.Error(err, "failed to resolve the forward proxy of an AIGatewayRoute on merged backend clusters",
				"route", key.String())
			continue
		}
		if addr == "" {
			continue
		}
		s.log.Error(errors.New("forward proxy not supported on Envoy Gateway MergeBackends clusters"),
			"requests of the AIGatewayRoute on these clusters do not go through the GatewayConfig forward proxy; "+
				"disable MergeBackends for its Gateway",
			"route", key.String(), "forward_proxy", addr, "clusters", sets.List(clusters))
	}
}

// mergedBackendIndexForRoute maps each merged Backend that the route can send to the route-scoped
// backend name of the backendRef that references it.
//
// A merged Backend that no backendRef of the rule references, or that more than one does, is left
// out, so its requests fail closed. The first happens when the cached AIGatewayRoute is a revision
// ahead of the HTTPRoute Envoy Gateway translated. The second cannot be told apart from the cluster,
// since both backendRefs share it; the controller keeps such rules out of merging.
func (s *Server) mergedBackendIndexForRoute(
	ctx context.Context,
	route *routev3.Route,
	mergedClusters []string,
	mergedBackends map[string]string,
	routeCache map[client.ObjectKey]*aigv1b1.AIGatewayRoute,
	backendCache map[client.ObjectKey]*aigv1b1.AIServiceBackend,
) (map[string]string, error) {
	key, ruleIndex, ok := parseHTTPRouteRuleFromRouteName(route.GetName())
	if !ok {
		return nil, nil
	}
	aigwRoute, err := retrieveAndCache(ctx, s.k8sClient, routeCache, "AIGatewayRoute", key)
	if err != nil {
		return nil, err
	}
	if aigwRoute == nil || ruleIndex >= len(aigwRoute.Spec.Rules) {
		return nil, nil
	}

	// Merged Backend identifier -> backend names of the backendRefs of the rule that reference it.
	names := make(map[string][]string)
	for j := range aigwRoute.Spec.Rules[ruleIndex].BackendRefs {
		br := &aigwRoute.Spec.Rules[ruleIndex].BackendRefs[j]
		if br.IsInferencePool() {
			continue // An InferencePool is an extension backend, which Envoy Gateway never merges.
		}
		backend, err := s.backendOfBackendRef(ctx, aigwRoute.Namespace, br, backendCache)
		if err != nil {
			return nil, err
		}
		if backend == "" {
			continue
		}
		names[backend] = append(names[backend],
			internalapi.PerRouteRuleRefBackendName(aigwRoute.Namespace, br.Name, aigwRoute.Name, ruleIndex, j))
	}

	index := make(map[string]string)
	for _, c := range mergedClusters {
		backend := mergedBackends[c]
		switch candidates := names[backend]; len(candidates) {
		case 1:
			index[backend] = candidates[0]
		case 0:
			s.log.Info("no backendRef of the rule references the merged backend; its requests will be rejected",
				"route", route.GetName(), "cluster", c, "backend", backend)
		default:
			s.log.Error(fmt.Errorf("%d backendRefs reference the same merged backend", len(candidates)),
				"cannot tell the backendRefs apart on the shared cluster; their requests will be rejected",
				"route", route.GetName(), "cluster", c, "backend", backend)
		}
	}
	return index, nil
}

// backendOfBackendRef returns the identifier ("namespace/name/port") of the Envoy Gateway Backend that the
// AIServiceBackend referenced by br points at, or "" when it cannot be resolved. It matches the one
// mergedBackendFromCluster reads from a cluster merged from it.
func (s *Server) backendOfBackendRef(
	ctx context.Context,
	routeNamespace string,
	br *aigv1b1.AIGatewayRouteRuleBackendRef,
	cache map[client.ObjectKey]*aigv1b1.AIServiceBackend,
) (string, error) {
	asb, err := retrieveAndCache(ctx, s.k8sClient, cache, "AIServiceBackend",
		client.ObjectKey{Namespace: br.GetNamespace(routeNamespace), Name: br.Name})
	if err != nil || asb == nil {
		return "", err
	}
	ref := asb.Spec.BackendRef
	if string(ptr.Deref(ref.Group, "")) != egv1a1.GroupName || string(ptr.Deref(ref.Kind, "")) != egv1a1.KindBackend {
		return "", nil
	}
	namespace := asb.Namespace
	if ref.Namespace != nil {
		namespace = string(*ref.Namespace)
	}
	return mergedBackendIdentifier(namespace+"/"+string(ref.Name), strconv.Itoa(int(ptr.Deref(ref.Port, 0)))), nil
}

// modifyMergedBackendCluster prepares an Envoy Gateway MergeBackends cluster that AIGatewayRoutes
// send to. backend is the identifier of the Backend the cluster was merged from (see
// mergedBackendFromCluster).
//
// Unlike a per-rule cluster, its endpoints get no backend name: they are shared by every route that
// uses the Backend. The upstream external processor resolves the name from the route's index and the
// Backend stamped here. They do get the upstream host, as on a per-rule cluster, since it depends only
// on the endpoint and is the same for every route.
//
// The GatewayConfig forward proxy is not applied yet; see logForwardProxyNotAppliedOnMergedClusters.
func (s *Server) modifyMergedBackendCluster(cluster *clusterv3.Cluster, backend string, metadataForwardingNamespaces []string) error {
	if cluster.Metadata == nil {
		cluster.Metadata = &corev3.Metadata{}
	}
	if cluster.Metadata.FilterMetadata == nil {
		cluster.Metadata.FilterMetadata = make(map[string]*structpb.Struct)
	}
	m := cluster.Metadata.FilterMetadata[internalapi.InternalEndpointMetadataNamespace]
	if m == nil {
		m = &structpb.Struct{}
		cluster.Metadata.FilterMetadata[internalapi.InternalEndpointMetadataNamespace] = m
	}
	if m.Fields == nil {
		m.Fields = make(map[string]*structpb.Value)
	}
	m.Fields[internalapi.InternalMetadataMergedBackendKey] = structpb.NewStringValue(backend)
	// The AWS backend auth handler signs requests for this host, e.g. a VPC endpoint.
	for _, endpoints := range cluster.GetLoadAssignment().GetEndpoints() {
		for _, endpoint := range endpoints.GetLbEndpoints() {
			stampUpstreamHostMetadata(endpoint)
		}
	}
	return s.insertUpstreamAIGatewayFilters(cluster, metadataForwardingNamespaces, true)
}
