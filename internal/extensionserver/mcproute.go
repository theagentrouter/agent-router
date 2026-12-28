// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extensionserver

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	egextension "github.com/envoyproxy/gateway/proto/extension"
	accesslogv3 "github.com/envoyproxy/go-control-plane/envoy/config/accesslog/v3"
	clusterv3 "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	endpointv3 "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"
	listenerv3 "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	routev3 "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	htomv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/header_to_metadata/v3"
	routerv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/router/v3"
	httpconnectionmanagerv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"
	"github.com/envoyproxy/go-control-plane/pkg/wellknown"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
)

const (
	mcpBackendListenerName = "aigateway-mcp-backend-listener"
	filterNameJWTAuthn     = "envoy.filters.http.jwt_authn"
	filterNameAPIKeyAuth   = "envoy.filters.http.api_key_auth" // #nosec G101
	filterNameExtAuth      = "envoy.filters.http.ext_authz"
)

// Generate the resources needed to support MCP Gateway functionality.
func (s *Server) maybeGenerateResourcesForMCPGateway(ctx context.Context, req *egextension.PostTranslateModifyRequest) error {
	if len(req.Listeners) == 0 || len(req.Routes) == 0 {
		return nil // Nothing to do, mostly for unit tests.
	}
	// Resolved once per snapshot and shared by every step below that treats a main MCP HTTPRoute
	// differently from any other route.
	mainRoutes := s.resolveMCPMainHTTPRoutes(ctx, req.Routes)

	// Update existing MCP routes to remove JWT authn filter from non-proxy rules.
	// Order matters: do this before moving rules to the backend listener.
	s.maybeUpdateMCPRoutes(req.Routes, mainRoutes)

	// Create routes for the backend listener first to determine if MCP processing is needed
	mcpBackendRoutes := s.createRoutesForBackendListener(req.Routes)

	// Only create the backend listener if there are routes for it
	if mcpBackendRoutes != nil {
		// Extract MCP backend filters from existing listeners and create the backend listener with those filters.
		mcpBackendHTTPFilters, accessLogConfig, err := s.extractMCPBackendFiltersFromMCPProxyListener(req.Listeners)
		if err != nil {
			return fmt.Errorf("failed to extract MCP backend filters from existing listeners: %w", err)
		}
		l, err := s.createBackendListener(mcpBackendHTTPFilters, accessLogConfig)
		if err != nil {
			return fmt.Errorf("failed to create MCP backend listener: %w", err)
		}
		req.Listeners = append(req.Listeners, l)
		req.Routes = append(req.Routes, mcpBackendRoutes)
	}

	// Modify routes with mcp-gateway-generated annotation to use mcpproxy-cluster.
	s.modifyMCPGatewayGeneratedCluster(req.Clusters, mainRoutes)
	// Walks every route, including those moved to the backend listener above.
	s.rejectForeignRoutesOnMergedMCPProxyClusters(req.Clusters, req.Routes, mainRoutes)
	return nil
}

// resolveMCPMainHTTPRoutes returns the main MCP HTTPRoutes of the snapshot: those the MCPRoute
// controller generated, found by the name prefix and confirmed by ownership (see isMCPMainHTTPRoute).
//
// The prefix alone is not enough: an HTTPRoute name is user-chosen, and a route treated as a main
// route reaches the MCP proxy without the SecurityPolicy and trusted headers of the generated one.
// Ownership is not a trust boundary either: the API server does not validate owner references, and
// the MCPRoute UID is readable, so anyone who can create HTTPRoutes in the namespace can copy the
// controller reference. Only the name collision with the generated HTTPRoute keeps such a route out,
// and not while the MCPRoute controller has removed it.
//
// Candidates come from route names, not cluster names: under MergeBackends the main routes have
// no per-rule cluster.
func (s *Server) resolveMCPMainHTTPRoutes(ctx context.Context, routeConfigs []*routev3.RouteConfiguration) sets.Set[client.ObjectKey] {
	candidates := sets.New[client.ObjectKey]()
	for _, rc := range routeConfigs {
		for _, vh := range rc.GetVirtualHosts() {
			for _, route := range vh.GetRoutes() {
				if key, _, ok := parseHTTPRouteRuleFromRouteName(route.GetName()); ok &&
					strings.HasPrefix(key.Name, internalapi.MCPMainHTTPRoutePrefix) {
					candidates.Insert(key)
				}
			}
		}
	}

	mainRoutes := sets.New[client.ObjectKey]()
	streams := make(map[client.ObjectKey]aigv1b1.MCPProtocolTranslation)
	for key := range candidates {
		if route := s.resolveMCPMainHTTPRoute(ctx, key); route != nil {
			mainRoutes.Insert(key)
			policy := route.Spec.SecurityPolicy
			if route.Spec.TranslationSubscriptions && policy != nil && policy.OAuth != nil {
				streams[key] = route.Spec.ProtocolTranslation
			}
		}
	}
	if len(streams) > 0 {
		addSubscriptionRoutes(routeConfigs, streams)
	}
	return mainRoutes
}

// resolveMCPMainHTTPRoute returns the verified owner of a generated main HTTPRoute.
//
// A failed lookup leaves that route out rather than failing the whole snapshot, so that a route a tenant
// named cannot block the translation. Envoy Gateway does not retry it, so the error log says so.
func (s *Server) resolveMCPMainHTTPRoute(ctx context.Context, key client.ObjectKey) *aigv1b1.MCPRoute {
	mcpRouteName := strings.TrimPrefix(key.Name, internalapi.MCPMainHTTPRoutePrefix)
	if mcpRouteName == "" {
		return nil
	}
	mcpRouteKey := client.ObjectKey{Namespace: key.Namespace, Name: mcpRouteName}
	var httpRoute gwapiv1.HTTPRoute
	if err := s.getWithAPIReaderFallback(ctx, key, &httpRoute, true); err != nil {
		if !apierrors.IsNotFound(err) {
			s.log.Error(err, "failed to get the HTTPRoute with the main MCP HTTPRoute name prefix; requests to the route do not reach the MCP proxy until Envoy Gateway translates again", "httproute", key)
		}
		return nil
	}
	owner := metav1.GetControllerOf(&httpRoute)
	if !isMCPRouteControllerRef(owner) || owner.Name != mcpRouteName {
		s.log.V(1).Info("HTTPRoute with the main MCP HTTPRoute name prefix has no controller reference to the MCPRoute it is named after; treating it as not managed by the MCPRoute controller",
			"httproute", key, "mcpRoute", mcpRouteName)
		return nil
	}
	var mcpRoute aigv1b1.MCPRoute
	if err := s.getWithAPIReaderFallback(ctx, mcpRouteKey, &mcpRoute, createdRecently(&httpRoute)); err != nil {
		if !apierrors.IsNotFound(err) {
			s.log.Error(err, "failed to get the MCPRoute that the HTTPRoute with the main MCP HTTPRoute name prefix is named after; requests to the route do not reach the MCP proxy until Envoy Gateway translates again", "httproute", key, "mcpRoute", mcpRouteName)
		}
		return nil
	}
	if mcpRoute.UID != owner.UID {
		if createdRecently(&httpRoute, &mcpRoute) {
			// Use the same object for ownership and subscription policy. A
			// recreated route can have a different translation direction.
			if current := s.controlledMCPRouteFromAPIReader(ctx, key, mcpRouteKey); current != nil {
				return current
			}
		}
		s.log.V(1).Info("MCPRoute UID does not match the controller reference of the HTTPRoute with the main MCP HTTPRoute name prefix; treating it as not managed by the MCPRoute controller",
			"httproute", key, "mcpRoute", mcpRouteName, "ownerUID", owner.UID, "mcpRouteUID", mcpRoute.UID)
		return nil
	}
	return &mcpRoute
}

// getWithAPIReaderFallback gets the object from the cache, and if fallback is set, from the API server
// when the cache does not have it: Envoy Gateway can translate a newly generated HTTPRoute before the
// cache sees it, and no later translation is guaranteed to fix a route left out then.
func (s *Server) getWithAPIReaderFallback(ctx context.Context, key client.ObjectKey, obj client.Object, fallback bool) error {
	err := s.k8sClient.Get(ctx, key, obj)
	if apierrors.IsNotFound(err) && fallback && s.apiReader != nil {
		return s.apiReader.Get(ctx, key, obj)
	}
	return err
}

// apiReaderFallbackWindow is how long after creation the API server is read when the cache disagrees about
// the MCPRoute of an HTTPRoute. The cache lags behind only briefly, while a disagreement that lasts, such as
// for an HTTPRoute that a tenant gave a controller reference to a missing MCPRoute, would otherwise cost API
// server reads on every translation.
const apiReaderFallbackWindow = time.Minute

// createdRecently reports whether any of the objects was created within apiReaderFallbackWindow.
func createdRecently(objs ...client.Object) bool {
	for _, obj := range objs {
		if time.Since(obj.GetCreationTimestamp().Time) < apiReaderFallbackWindow {
			return true
		}
	}
	return false
}

// controlledMCPRouteFromAPIReader reads the HTTPRoute and the MCPRoute from the API server and returns
// the verified owner. A UID mismatch in the cache can be the cache lagging
// behind on either object, such as right after the MCPRoute was recreated.
func (s *Server) controlledMCPRouteFromAPIReader(ctx context.Context, httpRouteKey, mcpRouteKey client.ObjectKey) *aigv1b1.MCPRoute {
	if s.apiReader == nil {
		return nil
	}
	var httpRoute gwapiv1.HTTPRoute
	if err := s.apiReader.Get(ctx, httpRouteKey, &httpRoute); err != nil {
		if !apierrors.IsNotFound(err) {
			s.log.Error(err, "failed to get the HTTPRoute with the main MCP HTTPRoute name prefix from the API server; requests to the route do not reach the MCP proxy until Envoy Gateway translates again", "httproute", httpRouteKey)
		}
		return nil
	}
	var mcpRoute aigv1b1.MCPRoute
	if err := s.apiReader.Get(ctx, mcpRouteKey, &mcpRoute); err != nil {
		if !apierrors.IsNotFound(err) {
			s.log.Error(err, "failed to get the MCPRoute from the API server; requests to the route do not reach the MCP proxy until Envoy Gateway translates again", "httproute", httpRouteKey, "mcpRoute", mcpRouteKey.Name)
		}
		return nil
	}
	owner := metav1.GetControllerOf(&httpRoute)
	if !isMCPRouteControllerRef(owner) || owner.Name != mcpRouteKey.Name || owner.UID != mcpRoute.UID {
		return nil
	}
	return &mcpRoute
}

func isMCPRouteControllerRef(owner *metav1.OwnerReference) bool {
	if owner == nil || owner.Kind != "MCPRoute" {
		return false
	}
	gv, err := schema.ParseGroupVersion(owner.APIVersion)
	return err == nil && gv.Group == aigv1b1.GroupName
}

// isMCPMainHTTPRouteRule reports whether the Envoy route or per-rule cluster name was generated from
// a rule of one of the main MCP HTTPRoutes, and returns the rule index.
func isMCPMainHTTPRouteRule(name string, mainRoutes sets.Set[client.ObjectKey]) (ruleIndex int, ok bool) {
	key, ruleIndex, ok := parseHTTPRouteRuleFromRouteName(name)
	if !ok || !mainRoutes.Has(key) {
		return 0, false
	}
	return ruleIndex, true
}

// createBackendListener creates the backend listener for MCP Gateway.
func (s *Server) createBackendListener(mcpHTTPFilters []*httpconnectionmanagerv3.HttpFilter, accessLogConfig []*accesslogv3.AccessLog) (*listenerv3.Listener, error) {
	httpConManager := &httpconnectionmanagerv3.HttpConnectionManager{
		StatPrefix: fmt.Sprintf("%s-http", mcpBackendListenerName),
		AccessLog:  accessLogConfig,
		// Match the :scheme pseudo-header to the upstream transport protocol.
		SchemeHeaderTransformation: &corev3.SchemeHeaderTransformation{
			MatchUpstream: true,
		},
		RouteSpecifier: &httpconnectionmanagerv3.HttpConnectionManager_Rds{
			Rds: &httpconnectionmanagerv3.Rds{
				RouteConfigName: fmt.Sprintf("%s-route-config", mcpBackendListenerName),
				ConfigSource: &corev3.ConfigSource{
					ConfigSourceSpecifier: &corev3.ConfigSource_Ads{
						Ads: &corev3.AggregatedConfigSource{},
					},
					ResourceApiVersion: corev3.ApiVersion_V3,
				},
			},
		},
	}

	// Add MCP HTTP filters (like credential injection filters) to the backend listener.
	for _, filter := range mcpHTTPFilters {
		s.log.Info("Adding MCP HTTP filter to backend listener", "filterName", filter.Name)
		httpConManager.HttpFilters = append(httpConManager.HttpFilters, filter)
	}

	// Add the header-to-metadata filter to populate MCP metadata so that it can be accessed in the access logs.
	// The MCP Proxy will add these headers to the request (because it does not have direct access to the filter metadata).
	// Here we configure the header-to-metadata filter to extract those headers, populate the filter metadata, and clean
	// the headers up from the request before sending it upstream.
	headersToMetadata := &htomv3.Config{}
	// Sorted, because ranging a map emits the rules in a different order every time. That changes the
	// serialized listener, which bumps the xDS version and makes Envoy replace and drain this listener
	// on every translation, even when no MCP config changed. buildHeaderToMetadataFilter sorts for the
	// same reason.
	for _, h := range slices.Sorted(maps.Keys(internalapi.MCPInternalHeadersToMetadata)) {
		headersToMetadata.RequestRules = append(headersToMetadata.RequestRules,
			&htomv3.Config_Rule{
				Header: h,
				OnHeaderPresent: &htomv3.Config_KeyValuePair{
					MetadataNamespace: aigv1b1.AIGatewayFilterMetadataNamespace,
					Key:               internalapi.MCPInternalHeadersToMetadata[h],
					Type:              htomv3.Config_STRING,
				},
				// If the header was an internal MCP header, we remove it before sending the request upstream.
				Remove: strings.HasPrefix(h, internalapi.MCPMetadataHeaderPrefix),
			},
		)
	}
	a, err := toAny(headersToMetadata)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal header to metadata filter config: %w", err)
	}
	httpConManager.HttpFilters = append(httpConManager.HttpFilters, &httpconnectionmanagerv3.HttpFilter{
		Name:       "envoy.filters.http.header_to_metadata",
		ConfigType: &httpconnectionmanagerv3.HttpFilter_TypedConfig{TypedConfig: a},
	})

	// Add Router filter as the terminal HTTP filter.
	a, err = toAny(&routerv3.Router{})
	if err != nil {
		return nil, fmt.Errorf("failed to marshal router filter config: %w", err)
	}
	httpConManager.HttpFilters = append(httpConManager.HttpFilters, &httpconnectionmanagerv3.HttpFilter{
		Name:       wellknown.Router,
		ConfigType: &httpconnectionmanagerv3.HttpFilter_TypedConfig{TypedConfig: a},
	})

	a, err = toAny(httpConManager)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal HTTP Connection Manager for backend listener: %w", err)
	}
	return &listenerv3.Listener{
		Name: mcpBackendListenerName,
		Address: &corev3.Address{
			Address: &corev3.Address_SocketAddress{
				SocketAddress: &corev3.SocketAddress{
					Protocol: corev3.SocketAddress_TCP,
					Address:  "127.0.0.1",
					PortSpecifier: &corev3.SocketAddress_PortValue{
						PortValue: internalapi.MCPBackendListenerPort,
					},
				},
			},
		},
		FilterChains: []*listenerv3.FilterChain{
			{
				Filters: []*listenerv3.Filter{
					{
						Name:       wellknown.HTTPConnectionManager,
						ConfigType: &listenerv3.Filter_TypedConfig{TypedConfig: a},
					},
				},
			},
		},
	}, nil
}

// maybeUpdateMCPRoutes updates the mcp routes with necessary changes for MCP Gateway.
func (s *Server) maybeUpdateMCPRoutes(routes []*routev3.RouteConfiguration, mainRoutes sets.Set[client.ObjectKey]) {
	for _, routeConfig := range routes {
		for _, vh := range routeConfig.VirtualHosts {
			for _, route := range vh.Routes {
				if ruleIndex, ok := isMCPMainHTTPRouteRule(route.Name, mainRoutes); ok {
					// Unlike the cluster rewrite above, the rule index is the right test here:
					// this branch is not "the rule that reaches the proxy" but "the rule that
					// carries MCP traffic". Every other rule, the well-known endpoints included,
					// must fall through to the authn-filter removal below, which is what keeps
					// OAuth discovery reachable without a token. Widening this condition to match
					// any rule forwarding to the proxy would re-apply JWT auth to the metadata
					// endpoint and break discovery.
					//
					// The frontend mcp proxy route(rule/0) forwards to the in-process HTTP MCP proxy.
					if ruleIndex == 0 {
						// The MCP proxy can only read HTTP headers, so render the trusted shim's
						// dynamic metadata into headers here. See mcpProxyDynamicMetadataHeaders.
						route.RequestHeadersToAdd = append(route.RequestHeadersToAdd, mcpProxyDynamicMetadataHeaders()...)
						continue
					}
					// Remove the authn filters from the well-known and backend routes.
					// TODO: remove this step once the SecurityPolicy can target the MCP proxy route rule only.
					for _, filterName := range []string{filterNameJWTAuthn, filterNameAPIKeyAuth, filterNameExtAuth} {
						if _, ok := route.TypedPerFilterConfig[filterName]; ok {
							s.log.Info("removing authn filter from well-known and backend routes", "route", route.Name, "filter", filterName)
							delete(route.TypedPerFilterConfig, filterName)
						}
					}
				}
			}
		}
	}
}

// clusterTargetsMCPProxyBackend reports whether a generated cluster was produced from the MCP
// proxy Backend, and so needs its endpoint rewritten to the in-process proxy.
//
// Envoy Gateway emits one cluster per HTTPRoute rule, and more than one rule on the main MCP
// HTTPRoute now forwards to the proxy: the MCP traffic rule and the OAuth protected resource
// metadata rule.
//
// The name is the only usable signal here. The endpoint cannot be inspected: a Backend with
// static IP endpoints becomes an EDS cluster (buildXdsCluster's EndpointTypeStatic case sets
// Cluster_EDS with an EdsClusterConfig), so endpoints arrive as a separate resource and
// GetLoadAssignment() is nil on every cluster this sees.
//
// Not matching the rule index is what makes this robust to rules being added or reordered.
// Only rules with a backendRef produce a cluster; the well-known authorization server rules are
// direct responses and produce none; and every rule on this HTTPRoute that does forward,
// forwards to the proxy. Per-backend routes to the real MCP servers carry
// MCPPerBackendRefHTTPRoutePrefix, so they are not matched.
//
// The cluster name only says which HTTPRoute it was generated from, and that HTTPRoute must be
// one of the main MCP HTTPRoutes, resolved by ownership rather than by the name prefix: a cluster
// wrongly claimed here would send someone else's traffic to the MCP proxy.
//
// Under Envoy Gateway MergeBackends, the main HTTPRoutes of a namespace share one cluster merged
// from the MCP proxy Backend, named after the Backend instead of a route. It is matched on the
// Backend name. Any other route referencing that Backend would be merged into the same cluster
// and reach the proxy without the main route's authentication and trusted headers, so such routes
// are rejected; see rejectForeignRoutesOnMergedMCPProxyClusters.
func clusterTargetsMCPProxyBackend(c *clusterv3.Cluster, mainRoutes sets.Set[client.ObjectKey]) bool {
	if _, name, _, ok := parseMergedBackendClusterName(c.GetName()); ok {
		return name == internalapi.MCPProxyBackendName
	}
	// httproute/<namespace>/<name>/rule/<N>, per Envoy Gateway's irRoutePrefix.
	_, ok := isMCPMainHTTPRouteRule(c.GetName(), mainRoutes)
	return ok
}

// rejectForeignRoutesOnMergedMCPProxyClusters makes every route that sends to a merged MCP proxy
// cluster, other than a route of a main MCP HTTPRoute, answer every request with a 500.
//
// Under MergeBackends, the cluster merged from the MCP proxy Backend is shared by every route that
// references that Backend, not only by the main MCP HTTPRoutes, and it is pointed at the in-process
// proxy. The proxy relies on what only the main routes provide: the client authentication
// SecurityPolicy, the MCP route header, and the overwrite of the trusted metadata headers (see
// maybeUpdateMCPRoutes and mcpProxyDynamicMetadataHeaders). Any other route would reach the proxy
// without them, so it fails closed instead. Without MergeBackends such a route gets its own
// per-rule cluster, which is not rewritten, so this only applies to merged clusters.
func (s *Server) rejectForeignRoutesOnMergedMCPProxyClusters(clusters []*clusterv3.Cluster, routeConfigs []*routev3.RouteConfiguration, mainRoutes sets.Set[client.ObjectKey]) {
	proxyClusters := sets.New[string]()
	for _, c := range clusters {
		if _, name, _, ok := parseMergedBackendClusterName(c.GetName()); ok && name == internalapi.MCPProxyBackendName {
			proxyClusters.Insert(c.GetName())
		}
	}
	if len(proxyClusters) == 0 {
		return
	}
	for _, rc := range routeConfigs {
		for _, vh := range rc.GetVirtualHosts() {
			for _, route := range vh.GetRoutes() {
				if _, ok := isMCPMainHTTPRouteRule(route.GetName(), mainRoutes); ok {
					continue
				}
				for _, c := range routeActionClusters(route.GetRoute()) {
					if !proxyClusters.Has(c) {
						continue
					}
					s.log.Error(errors.New("route sends to the merged MCP proxy cluster"),
						"only main MCP HTTPRoutes may reference the MCP proxy Backend; rejecting the route",
						"route", route.GetName(), "cluster", c)
					route.Action = &routev3.Route_DirectResponse{DirectResponse: &routev3.DirectResponseAction{Status: http.StatusInternalServerError}}
					break
				}
			}
		}
	}
}

// mcpProxyDynamicMetadataHeaders returns the request header mutations applied on the
// route into the in-process MCP proxy. The MCP proxy is a plain HTTP server and can
// only read headers, so trusted (unforgeable) dynamic metadata is rendered into headers here:
//
//   - the backend subset set by the trusted shim.
//   - the payload of the JWT verified by Envoy's jwt_authn filter, which the MCP proxy uses for
//     JWT scope/claim based authorization. The proxy must never re-parse the client-controlled
//     Authorization header for that, since it is not necessarily the token Envoy verified.
//
// When a metadata value is empty/absent, Envoy overwrites the header with an empty value so a
// client-supplied value can never reach the proxy.
//
// The %DYNAMIC_METADATA(namespace:key)% formatter renders string values as is and structured
// values (such as the JWT payload Struct) as JSON. The legacy JSON-array form
// %DYNAMIC_METADATA(["namespace", "key"])% is obsolete in Envoy and must not be used.
func mcpProxyDynamicMetadataHeaders() []*corev3.HeaderValueOption {
	return []*corev3.HeaderValueOption{
		dynamicMetadataHeader(internalapi.MCPBackendSubsetHeader,
			fmt.Sprintf(`%%DYNAMIC_METADATA(%s:%s)%%`, internalapi.InternalEndpointMetadataNamespace, internalapi.MCPBackendSubsetMetadataKey)),
		dynamicMetadataHeader(internalapi.MCPJWTClaimsHeader,
			fmt.Sprintf(`%%DYNAMIC_METADATA(%s:%s)%%`, internalapi.EnvoyJWTAuthnFilterMetadataNamespace, internalapi.MCPJWTProviderName)),
	}
}

// dynamicMetadataHeader builds a request header whose value is the given %DYNAMIC_METADATA%
// command operator. OVERWRITE and KeepEmptyValue ensure any client-supplied copy is replaced
// even when trusted metadata is empty or absent.
func dynamicMetadataHeader(header, value string) *corev3.HeaderValueOption {
	return &corev3.HeaderValueOption{
		AppendAction:   corev3.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
		KeepEmptyValue: true,
		Header: &corev3.HeaderValue{
			Key:   header,
			Value: value,
		},
	}
}

// createRoutesForBackendListener creates routes for the backend listener.
// The HCM of the backend listener will have all the per-backendRef HTTP routes.
//
// Returns nil if no MCP routes are found.
func (s *Server) createRoutesForBackendListener(routes []*routev3.RouteConfiguration) *routev3.RouteConfiguration {
	var backendListenerRoutes []*routev3.Route
	for _, routeConfig := range routes {
		for _, vh := range routeConfig.VirtualHosts {
			var originalRoutes []*routev3.Route
			for _, route := range vh.Routes {
				if strings.Contains(route.Name, internalapi.MCPPerBackendRefHTTPRoutePrefix) {
					s.log.Info("found MCP route, processing for backend listener", "route", route.Name)
					// Copy the route and modify it to use the backend header and mcpproxy-cluster.
					marshaled, err := proto.Marshal(route)
					if err != nil {
						s.log.Error(err, "failed to marshal route for backend MCP listener", "route", route)
						continue
					}
					copiedRoute := &routev3.Route{}
					if err := proto.Unmarshal(marshaled, copiedRoute); err != nil {
						s.log.Error(err, "failed to unmarshal route for backend MCP listener", "route", route)
						continue
					}
					if routeAction := route.GetRoute(); routeAction != nil {
						if _, ok := routeAction.ClusterSpecifier.(*routev3.RouteAction_Cluster); ok {
							if isModernSubscriptionRoute(copiedRoute.GetMatch()) {
								action := copiedRoute.GetRoute()
								action.Timeout = durationpb.New(0)
								action.IdleTimeout = durationpb.New(0)
								action.RetryPolicy = nil
							}
							backendListenerRoutes = append(backendListenerRoutes, copiedRoute)
							continue
						}
					}
				}
				originalRoutes = append(originalRoutes, route)
			}
			vh.Routes = originalRoutes
		}
	}
	if len(backendListenerRoutes) == 0 {
		return nil
	}

	s.log.Info("created routes for MCP backend listener", "numRoutes", len(backendListenerRoutes))
	mcpRouteConfig := &routev3.RouteConfiguration{
		Name: fmt.Sprintf("%s-route-config", mcpBackendListenerName),
		VirtualHosts: []*routev3.VirtualHost{
			{
				Name:    fmt.Sprintf("%s-wildcard", mcpBackendListenerName),
				Domains: []string{"*"},
				Routes:  backendListenerRoutes,
			},
		},
	}
	return mcpRouteConfig
}

// modifyMCPGatewayGeneratedCluster points every cluster generated from the MCP proxy Backend at
// the in-process proxy on localhost. The clusters are identified by name, not by the placeholder
// address they were built from; see clusterTargetsMCPProxyBackend.
func (s *Server) modifyMCPGatewayGeneratedCluster(clusters []*clusterv3.Cluster, mainRoutes sets.Set[client.ObjectKey]) {
	for _, c := range clusters {
		if clusterTargetsMCPProxyBackend(c, mainRoutes) {
			name := c.Name
			*c = clusterv3.Cluster{
				Name:                 name,
				ClusterDiscoveryType: &clusterv3.Cluster_Type{Type: clusterv3.Cluster_STATIC},
				ConnectTimeout:       &durationpb.Duration{Seconds: 10},
				LoadAssignment: &endpointv3.ClusterLoadAssignment{
					ClusterName: name,
					Endpoints: []*endpointv3.LocalityLbEndpoints{
						{
							LbEndpoints: []*endpointv3.LbEndpoint{
								{
									HostIdentifier: &endpointv3.LbEndpoint_Endpoint{
										Endpoint: &endpointv3.Endpoint{
											Address: &corev3.Address{
												Address: &corev3.Address_SocketAddress{
													SocketAddress: &corev3.SocketAddress{
														Address: "127.0.0.1",
														PortSpecifier: &corev3.SocketAddress_PortValue{
															PortValue: internalapi.MCPProxyPort,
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
				},
			}
		}
	}
}

// extractMCPBackendFiltersFromMCPProxyListener scans through MCP proxy listeners to find HTTP filters
// that correspond to MCP backend processing (those with MCPBackendFilterPrefix in their names)
// and extracts them from the proxy listeners so they can be moved to the backend listener.
//
// This method also returns the access log configuration to use in the MCP backend listener. We want to use the same
// access log configuration that has been configured in the Gateway.
// The challenge is that the MCP backend listener will have a single HCM, and here we have N listeners, each with its own
// HCM, so we need to decide how to properly configure the access logs in the backend listener based on multiple input
// access log configurations.
//
// The Envoy Gateway extension server works, it will call the main `PostTranslateModify` individually for each gateway. This means
// that this method will receive ONLY listeners for the same gateway.
// Since the access logs are configured in the EnvoyProxy resource, and the Gateway object targets the EnvoyProxy resource via the
// "infrastructure" setting, it is guaranteed that all listeners here will have the same access log configuration, so it is safe to
// just pick the first one.
//
// When using the envoy Gateway `mergeGateways` feature, this method will receive all the listeners attached to the GatewayClass instead.
// This is still safe because in the end all Gateway objects will be attached to the same "infrastructure", so it is still safe to assume
// that all received listeners will have the same access log configuration
func (s *Server) extractMCPBackendFiltersFromMCPProxyListener(listeners []*listenerv3.Listener) ([]*httpconnectionmanagerv3.HttpFilter, []*accesslogv3.AccessLog, error) {
	var (
		mcpHTTPFilters  []*httpconnectionmanagerv3.HttpFilter
		accessLogConfig []*accesslogv3.AccessLog
	)

	for _, listener := range listeners {
		// Skip the backend MCP listener if it already exists.
		if listener.Name == mcpBackendListenerName {
			continue
		}

		// Get filter chains from the listener.
		filterChains := listener.GetFilterChains()
		defaultFC := listener.DefaultFilterChain
		if defaultFC != nil {
			filterChains = append(filterChains, defaultFC)
		}

		// Go through all filter chains to find HTTP Connection Managers.
		for _, chain := range filterChains {
			httpConManager, hcmIndex, err := findHCM(chain)
			if err != nil {
				continue // Skip chains without HCM.
			}

			// All listeners will have the same access log configuration, as they all belong to the same gateway
			// and share the infrastructure. We can just return any not-empty access log config and use that
			// to configure the MCP backend listener with the same settings.
			accessLogConfig = httpConManager.AccessLog

			// Look for MCP HTTP filters in this HCM and extract them.
			var remainingFilters []*httpconnectionmanagerv3.HttpFilter
			for _, filter := range httpConManager.HttpFilters {
				if s.isMCPBackendHTTPFilter(filter) {
					s.log.Info("Found MCP HTTP filter, extracting from original listener", "filterName", filter.Name, "listener", listener.Name)
					mcpHTTPFilters = append(mcpHTTPFilters, filter)
				} else {
					remainingFilters = append(remainingFilters, filter)
				}
			}

			// Update the HCM with remaining filters (MCP filters removed).
			if len(remainingFilters) != len(httpConManager.HttpFilters) {
				httpConManager.HttpFilters = remainingFilters

				// Write the updated HCM back to the filter chain.
				tc := &listenerv3.Filter_TypedConfig{}
				tc.TypedConfig, err = toAny(httpConManager)
				chain.Filters[hcmIndex].ConfigType = tc
				if err != nil {
					return nil, nil, fmt.Errorf("failed to marshal updated HCM for listener %s: %w", listener.Name, err)
				}
			}
		}
	}

	if len(mcpHTTPFilters) > 0 {
		s.log.Info("Extracted MCP HTTP filters", "count", len(mcpHTTPFilters))
	}
	return mcpHTTPFilters, accessLogConfig, nil
}

// isMCPBackendHTTPFilter checks if an HTTP filter is used for MCP backend processing.
func (s *Server) isMCPBackendHTTPFilter(filter *httpconnectionmanagerv3.HttpFilter) bool {
	// Check if the filter name contains the MCP prefix
	// MCP HTTPRouteFilters are typically named with the MCPPerBackendHTTPRouteFilterPrefix.
	if strings.Contains(filter.Name, internalapi.MCPPerBackendHTTPRouteFilterPrefix) {
		return true
	}

	return false
}

// Keep the authenticated rule-0 identity, filters and match predicates. Only
// the stream gets a longer request lifetime. Retain the downstream idle
// timeout: the proxy sends keep-alives after the bounded handshake.
func addSubscriptionRoutes(configs []*routev3.RouteConfiguration, streams map[client.ObjectKey]aigv1b1.MCPProtocolTranslation) {
	match := func(name, value string) *routev3.HeaderMatcher {
		return &routev3.HeaderMatcher{Name: name, HeaderMatchSpecifier: &routev3.HeaderMatcher_StringMatch{StringMatch: sessionExact(value)}}
	}
	for _, cfg := range configs {
		for _, vh := range cfg.GetVirtualHosts() {
			var routes []*routev3.Route
			for _, route := range vh.GetRoutes() {
				key, index, ok := parseHTTPRouteRuleFromRouteName(route.GetName())
				if ok && index == 0 && route.GetRoute() != nil && route.GetMatch() != nil {
					addStream := func(headers ...*routev3.HeaderMatcher) {
						stream := proto.CloneOf(route)
						stream.Match.Headers = append(stream.Match.Headers, headers...)
						stream.GetRoute().Timeout = durationpb.New(0)
						stream.GetRoute().RetryPolicy = nil
						routes = append(routes, stream)
					}
					direction := streams[key]
					if direction == aigv1b1.MCPProtocolTranslationLegacyToModern || direction == aigv1b1.MCPProtocolTranslationAuto {
						addStream(match(":method", http.MethodGet))
					}
					if direction == aigv1b1.MCPProtocolTranslationModernToLegacy || direction == aigv1b1.MCPProtocolTranslationAuto {
						// Only modern clients must mirror the JSON-RPC method
						// accurately. Keep ordinary legacy POST timeouts intact.
						addStream(match(":method", http.MethodPost), match("mcp-method", "subscriptions/listen"),
							match("mcp-protocol-version", "2026-07-28"))
					}
				}
				routes = append(routes, route)
			}
			vh.Routes = routes
		}
	}
}

// The controller generates a dedicated POST match for a modern upstream.
// Never remove timeouts from ordinary calls or the callback revision.
func isModernSubscriptionRoute(match *routev3.RouteMatch) bool {
	var revision, method, post bool
	for _, h := range match.GetHeaders() {
		if h.GetInvertMatch() {
			continue
		}
		value := h.GetStringMatch().GetExact()
		switch {
		case strings.EqualFold(h.Name, internalapi.MCPRouteHeader):
			prefix, digest, ok := strings.Cut(value, "@listen-")
			revision = ok && prefix != "" && len(digest) == 64
		case strings.EqualFold(h.Name, "mcp-method"):
			method = value == "subscriptions/listen"
		case h.Name == ":method":
			post = value == http.MethodPost
		}
	}
	return revision && method && post
}
