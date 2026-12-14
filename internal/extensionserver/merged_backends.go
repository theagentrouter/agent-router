// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extensionserver

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	egv1a1 "github.com/envoyproxy/gateway/api/v1alpha1"
	clusterv3 "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	routev3 "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	"google.golang.org/protobuf/types/known/structpb"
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

// mergedClusterUsage describes how an Envoy Gateway MergeBackends cluster that AIGatewayRoutes send to
// is used: the Backend it was merged from and whether other routes share it.
type mergedClusterUsage struct {
	// backend is the identifier of the Backend the cluster was merged from. See mergedBackendFromCluster.
	backend string
	// sharedWithForeignRoute is true when a route AI Gateway does not own also reaches the cluster.
	sharedWithForeignRoute bool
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
// It returns the merged clusters that an AIGatewayRoute reaches, keyed by cluster name. Every one of
// them gets the upstream filters, even when no index entry could be written for it, so that such a
// request fails in the external processor instead of reaching the provider without translation or
// credentials. It returns nil when no cluster is merged, so nothing changes when MergeBackends is off.
func (s *Server) resolveMergedBackendClusters(ctx context.Context, clusters []*clusterv3.Cluster, routeConfigs []*routev3.RouteConfiguration) (map[string]*mergedClusterUsage, error) {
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
	used := make(map[string]*mergedClusterUsage)
	foreign := make(map[string]bool)
	for _, rc := range routeConfigs {
		for _, vh := range rc.GetVirtualHosts() {
			for _, route := range vh.GetRoutes() {
				var mergedClusters []string
				for _, c := range routeActionClusters(route.GetRoute()) {
					if _, ok := mergedBackends[c]; ok {
						mergedClusters = append(mergedClusters, c)
					}
				}
				if len(mergedClusters) == 0 {
					continue
				}
				if !s.isRouteGeneratedByAIGateway(route) {
					// A route that AI Gateway does not own carries no index, and the external processor
					// passes its requests through unchanged.
					for _, c := range mergedClusters {
						foreign[c] = true
					}
					continue
				}
				for _, c := range mergedClusters {
					if used[c] == nil {
						used[c] = &mergedClusterUsage{backend: mergedBackends[c]}
					}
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
	for c, usage := range used {
		usage.sharedWithForeignRoute = foreign[c]
	}
	return used, nil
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
// send to. forwardProxyAddr is the forward proxy of the snapshot's Gateway, "" for none; see
// forwardProxyAddrForSnapshot.
//
// Unlike a per-rule cluster, its endpoints get no backend name: they are shared by every route that
// uses the Backend. The upstream external processor resolves the name from the route's index and the
// Backend stamped here. They do get the upstream host, as on a per-rule cluster, since it depends only
// on the endpoint and is the same for every route. The cluster is also wrapped in the forward proxy,
// if any; see maybeWrapMergedClusterInForwardProxy.
func (s *Server) modifyMergedBackendCluster(ctx context.Context, cluster *clusterv3.Cluster, usage *mergedClusterUsage, forwardProxyAddr string, metadataForwardingNamespaces []string, proxyHosts forwardProxyHosts) error {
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
	m.Fields[internalapi.InternalMetadataMergedBackendKey] = structpb.NewStringValue(usage.backend)
	// The AWS backend auth handler signs requests for this host, e.g. a VPC endpoint.
	for _, endpoints := range cluster.GetLoadAssignment().GetEndpoints() {
		for _, endpoint := range endpoints.GetLbEndpoints() {
			stampUpstreamHostMetadata(endpoint)
		}
	}
	if err := s.maybeWrapMergedClusterInForwardProxy(ctx, cluster, usage, forwardProxyAddr, proxyHosts); err != nil {
		return err
	}
	return s.insertUpstreamAIGatewayFilters(cluster, metadataForwardingNamespaces, true)
}

// maybeWrapMergedClusterInForwardProxy wraps an Envoy Gateway MergeBackends cluster in forwardProxyAddr,
// the forward proxy of the snapshot's Gateway, as maybeModifyCluster does for a per-rule cluster.
//
// The proxy comes from the snapshot's Gateway, not from the AIGatewayRoutes on the cluster: an
// AIGatewayRoute attached to several Gateways would otherwise bring in the proxy of another Gateway.
// MergeBackends cannot be combined with mergeGateways, so every route on a merged cluster belongs to
// that one Gateway and the same proxy applies to all of them.
//
// The transport socket belongs to the cluster, so a route AI Gateway does not own that shares the
// cluster is proxied too, unlike on a per-rule cluster. The cluster is wrapped anyway and a warning is
// logged: the forward proxy exists so that AI traffic always goes through it, while sending the other
// route's traffic through it is the lesser problem, since the proxy already allows egress to that
// backend.
func (s *Server) maybeWrapMergedClusterInForwardProxy(ctx context.Context, cluster *clusterv3.Cluster, usage *mergedClusterUsage, forwardProxyAddr string, proxyHosts forwardProxyHosts) error {
	if forwardProxyAddr == "" {
		return nil
	}
	if usage.sharedWithForeignRoute {
		s.log.Info("WARNING: wrapping a merged cluster in the forward proxy also proxies the routes sharing it that AI Gateway does not own",
			"cluster", cluster.Name, "proxy", forwardProxyAddr)
	}
	proxyAddress, err := s.forwardProxyAddress(ctx, forwardProxyAddr, proxyHosts)
	if err != nil {
		return err
	}
	return wrapClusterInForwardProxy(cluster, proxyAddress)
}
