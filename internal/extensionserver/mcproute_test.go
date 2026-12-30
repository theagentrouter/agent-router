// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extensionserver

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	egextension "github.com/envoyproxy/gateway/proto/extension"
	accesslogv3 "github.com/envoyproxy/go-control-plane/envoy/config/accesslog/v3"
	clusterv3 "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	endpointv3 "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"
	listenerv3 "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	routev3 "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	htomv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/header_to_metadata/v3"
	httpconnectionmanagerv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"
	"github.com/envoyproxy/go-control-plane/pkg/wellknown"
	"github.com/go-logr/logr/testr"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
	"github.com/envoyproxy/ai-gateway/internal/controller"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
)

// createMCPMainHTTPRoute creates the MCPRoute and the main HTTPRoute the MCPRoute controller generates
// for it, controlled by the MCPRoute, and returns the HTTPRoute's key.
//
// The fake client does not assign UIDs, so one is set here: the ownership check compares them.
func createMCPMainHTTPRoute(t *testing.T, c client.Client, namespace, mcpRouteName string) client.ObjectKey {
	t.Helper()
	mcpRoute := &aigv1b1.MCPRoute{ObjectMeta: metav1.ObjectMeta{
		Name: mcpRouteName, Namespace: namespace, UID: types.UID("uid-" + namespace + "-" + mcpRouteName),
	}}
	require.NoError(t, c.Create(t.Context(), mcpRoute))
	httpRoute := &gwapiv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{
		Name: internalapi.MCPMainHTTPRoutePrefix + mcpRouteName, Namespace: namespace,
		OwnerReferences: []metav1.OwnerReference{mcpRouteControllerRef(mcpRoute)},
	}}
	require.NoError(t, c.Create(t.Context(), httpRoute))
	return client.ObjectKeyFromObject(httpRoute)
}

// mcpRouteControllerRef is the controller owner reference the MCPRoute controller sets on the
// HTTPRoutes it generates.
func mcpRouteControllerRef(mcpRoute *aigv1b1.MCPRoute) metav1.OwnerReference {
	return *metav1.NewControllerRef(mcpRoute, aigv1b1.SchemeGroupVersion.WithKind("MCPRoute"))
}

func TestServer_createBackendListener(t *testing.T) {
	tests := []struct {
		name             string
		mcpHTTPFilters   []*httpconnectionmanagerv3.HttpFilter
		accessLogConfig  []*accesslogv3.AccessLog
		expectedListener *listenerv3.Listener
	}{
		{
			name:           "no filters",
			mcpHTTPFilters: nil,
			expectedListener: &listenerv3.Listener{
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
			},
		},
		{
			name:           "no filters with access logs",
			mcpHTTPFilters: nil,
			accessLogConfig: []*accesslogv3.AccessLog{
				{Name: "accesslog1"},
				{Name: "accesslog2"},
			},
			expectedListener: &listenerv3.Listener{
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
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Server{log: testr.New(t)}
			listener, err := s.createBackendListener(tt.mcpHTTPFilters, tt.accessLogConfig)
			require.NoError(t, err)

			require.Equal(t, tt.expectedListener.Name, listener.Name)
			require.Equal(t, tt.expectedListener.Address.GetSocketAddress().Address, listener.Address.GetSocketAddress().Address)
			require.Equal(t, tt.expectedListener.Address.GetSocketAddress().GetPortValue(), listener.Address.GetSocketAddress().GetPortValue())
			require.Equal(t, tt.expectedListener.Address.GetSocketAddress().Protocol, listener.Address.GetSocketAddress().Protocol)

			hcm, _, err := findHCM(listener.FilterChains[0])
			require.NoError(t, err)
			require.True(t, hcm.GetSchemeHeaderTransformation().GetMatchUpstream(), "SchemeHeaderTransformation.MatchUpstream should be true")
			require.Len(t, hcm.AccessLog, len(tt.accessLogConfig))
			for i := range tt.accessLogConfig {
				require.Equal(t, tt.accessLogConfig[i].Name, hcm.AccessLog[i].Name)
			}
		})
	}
}

func TestServer_createRoutesForBackendListener(t *testing.T) {
	tests := []struct {
		name          string
		routes        []*routev3.RouteConfiguration
		expectedRoute *routev3.RouteConfiguration
	}{
		{
			name:          "empty",
			routes:        []*routev3.RouteConfiguration{},
			expectedRoute: nil,
		},
		{
			name: "no MCP routes",
			routes: []*routev3.RouteConfiguration{
				{
					VirtualHosts: []*routev3.VirtualHost{
						{
							Name:   "test-vh",
							Routes: []*routev3.Route{{Name: "normal"}},
						},
					},
				},
			},
			expectedRoute: nil,
		},
		{
			name: "with MCP routes",
			routes: []*routev3.RouteConfiguration{
				{
					VirtualHosts: []*routev3.VirtualHost{
						{
							Name:   "test-vh",
							Routes: []*routev3.Route{{Name: "normal"}},
						},
					},
				},
				{
					VirtualHosts: []*routev3.VirtualHost{
						{
							Name:    "mcp-vh",
							Domains: []string{"*"},
							Routes: []*routev3.Route{
								{
									Name: internalapi.MCPPerBackendRefHTTPRoutePrefix + "foo/rule/0",
									Action: &routev3.Route_Route{
										Route: &routev3.RouteAction{ClusterSpecifier: &routev3.RouteAction_Cluster{}},
									},
								},
								{
									Name: internalapi.MCPPerBackendRefHTTPRoutePrefix + "bar/rule/1",
									Action: &routev3.Route_Route{
										Route: &routev3.RouteAction{ClusterSpecifier: &routev3.RouteAction_Cluster{}},
									},
								},
							},
						},
					},
				},
			},
			expectedRoute: &routev3.RouteConfiguration{
				Name: "aigateway-mcp-backend-listener-route-config",
				VirtualHosts: []*routev3.VirtualHost{
					{
						Domains: []string{"*"},
						Name:    "aigateway-mcp-backend-listener-wildcard",
						Routes: []*routev3.Route{
							{Name: internalapi.MCPPerBackendRefHTTPRoutePrefix + "foo/rule/0", Action: &routev3.Route_Route{
								Route: &routev3.RouteAction{ClusterSpecifier: &routev3.RouteAction_Cluster{}},
							}},
							{Name: internalapi.MCPPerBackendRefHTTPRoutePrefix + "bar/rule/1", Action: &routev3.Route_Route{
								Route: &routev3.RouteAction{ClusterSpecifier: &routev3.RouteAction_Cluster{}},
							}},
						},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Server{log: testr.New(t)}
			route := s.createRoutesForBackendListener(tt.routes)
			if tt.expectedRoute == nil {
				require.Nil(t, route)
			} else {
				require.Empty(t, cmp.Diff(tt.expectedRoute, route, protocmp.Transform()))
			}
		})
	}
}

func TestServer_modifyMCPGatewayGeneratedCluster(t *testing.T) {
	// Envoy Gateway translates the MCP proxy Backend into an EDS cluster, so these carry no
	// inline LoadAssignment — the name is all the rewrite has to go on.
	rewritten := func(name string) *clusterv3.Cluster {
		return &clusterv3.Cluster{
			Name:                 name,
			ClusterDiscoveryType: &clusterv3.Cluster_Type{Type: clusterv3.Cluster_STATIC},
			ConnectTimeout:       &durationpb.Duration{Seconds: 10},
			LoadAssignment: &endpointv3.ClusterLoadAssignment{
				ClusterName: name,
				Endpoints: []*endpointv3.LocalityLbEndpoints{{
					LbEndpoints: []*endpointv3.LbEndpoint{{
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
					}},
				}},
			},
		}
	}

	// Envoy Gateway names clusters <routeType>/<namespace>/<name>/rule/<N>, so spell the names
	// out in full here: a bare "<name>/rule/0" would not exercise the segment the match relies on.
	const (
		mcpRule0    = "httproute/default/" + internalapi.MCPMainHTTPRoutePrefix + "foo-bar/rule/0"
		mcpRule1    = "httproute/default/" + internalapi.MCPMainHTTPRoutePrefix + "foo-bar/rule/1"
		mcpRule2    = "httproute/default/" + internalapi.MCPMainHTTPRoutePrefix + "foo-bar/rule/2"
		perBackend0 = "httproute/default/" + internalapi.MCPPerBackendRefHTTPRoutePrefix + "foo-bar/rule/0"
		impostor0   = "httproute/default/" + internalapi.MCPMainHTTPRoutePrefix + "impostor/rule/0"
	)
	mainRoutes := sets.New(client.ObjectKey{Namespace: "default", Name: internalapi.MCPMainHTTPRoutePrefix + "foo-bar"})

	tests := []struct {
		name             string
		clusters         []*clusterv3.Cluster
		expectedClusters []*clusterv3.Cluster
	}{
		{
			name:             "rewrites the MCP traffic rule",
			clusters:         []*clusterv3.Cluster{{Name: "normal-cluster"}, {Name: mcpRule0}},
			expectedClusters: []*clusterv3.Cluster{{Name: "normal-cluster"}, rewritten(mcpRule0)},
		},
		{
			// The OAuth protected resource metadata rule also forwards to the proxy, so it gets
			// its own cluster.
			name:             "rewrites the well-known rule",
			clusters:         []*clusterv3.Cluster{{Name: mcpRule1}},
			expectedClusters: []*clusterv3.Cluster{rewritten(mcpRule1)},
		},
		{
			// A rule added after the two that exist today must be rewritten as well: every rule
			// on the main route that forwards at all forwards to the proxy.
			name:             "rewrites every forwarding rule on the main route",
			clusters:         []*clusterv3.Cluster{{Name: mcpRule0}, {Name: mcpRule1}, {Name: mcpRule2}},
			expectedClusters: []*clusterv3.Cluster{rewritten(mcpRule0), rewritten(mcpRule1), rewritten(mcpRule2)},
		},
		{
			// Per-backend routes reach the real MCP servers and must keep their own endpoints.
			name:             "leaves per-backend clusters alone",
			clusters:         []*clusterv3.Cluster{{Name: perBackend0}},
			expectedClusters: []*clusterv3.Cluster{{Name: perBackend0}},
		},
		{
			// A name with the prefix does not make a main route: only the resolved main routes,
			// which their MCPRoute controls, are pointed at the proxy.
			name:             "leaves a route only named like a main route alone",
			clusters:         []*clusterv3.Cluster{{Name: impostor0}},
			expectedClusters: []*clusterv3.Cluster{{Name: impostor0}},
		},
		{
			// The prefix has to start the name segment. A user-named HTTPRoute that merely
			// contains it is someone else's route and must keep its endpoints.
			name:             "leaves a route whose name only contains the prefix alone",
			clusters:         []*clusterv3.Cluster{{Name: "httproute/default/not-" + internalapi.MCPMainHTTPRoutePrefix + "mine/rule/0"}},
			expectedClusters: []*clusterv3.Cluster{{Name: "httproute/default/not-" + internalapi.MCPMainHTTPRoutePrefix + "mine/rule/0"}},
		},
		{
			// A namespace is a DNS-1123 label, so it can start with the prefix too. Only the
			// name segment counts: an unrelated route here must not be pulled into the proxy.
			name:             "leaves unrelated routes in a namespace named like the prefix alone",
			clusters:         []*clusterv3.Cluster{{Name: "httproute/" + internalapi.MCPMainHTTPRoutePrefix + "team/some-route/rule/0"}},
			expectedClusters: []*clusterv3.Cluster{{Name: "httproute/" + internalapi.MCPMainHTTPRoutePrefix + "team/some-route/rule/0"}},
		},
		{
			// Under MergeBackends, the main HTTPRoutes share one cluster merged from the proxy Backend.
			name: "rewrites the merged MCP proxy cluster",
			clusters: []*clusterv3.Cluster{
				{Name: "backend/default/" + internalapi.MCPProxyBackendName + "/9856/http"},
				{Name: "backend/default/" + internalapi.MCPProxyBackendName + "/9856"},
			},
			expectedClusters: []*clusterv3.Cluster{
				rewritten("backend/default/" + internalapi.MCPProxyBackendName + "/9856/http"),
				rewritten("backend/default/" + internalapi.MCPProxyBackendName + "/9856"),
			},
		},
		{
			// A merged cluster of any other Backend, such as a real MCP server of a per-backend route,
			// keeps its endpoints, even if its name starts with the main route prefix.
			name: "leaves other merged clusters alone",
			clusters: []*clusterv3.Cluster{
				{Name: "backend/default/mcp-server/443/http"},
				{Name: "backend/default/" + internalapi.MCPMainHTTPRoutePrefix + "x/443/http"},
				{Name: "backend/" + internalapi.MCPProxyBackendName + "/other/443/http"},
			},
			expectedClusters: []*clusterv3.Cluster{
				{Name: "backend/default/mcp-server/443/http"},
				{Name: "backend/default/" + internalapi.MCPMainHTTPRoutePrefix + "x/443/http"},
				{Name: "backend/" + internalapi.MCPProxyBackendName + "/other/443/http"},
			},
		},
		{
			// The prefix is looked for in the name segment specifically, so a name missing the
			// leading <routeType>/<namespace> is not matched.
			name:             "leaves names without the route type and namespace segments alone",
			clusters:         []*clusterv3.Cluster{{Name: internalapi.MCPMainHTTPRoutePrefix + "foo-bar/rule/0"}},
			expectedClusters: []*clusterv3.Cluster{{Name: internalapi.MCPMainHTTPRoutePrefix + "foo-bar/rule/0"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Server{log: testr.New(t)}
			s.modifyMCPGatewayGeneratedCluster(tt.clusters, mainRoutes)

			require.Len(t, tt.clusters, len(tt.expectedClusters))
			for i, expectedCluster := range tt.expectedClusters {
				require.Empty(t, cmp.Diff(expectedCluster, tt.clusters[i], protocmp.Transform()))
			}
		})
	}
}

func TestServer_isMCPBackendHTTPFilter(t *testing.T) {
	tests := []struct {
		name     string
		filter   *httpconnectionmanagerv3.HttpFilter
		expected bool
	}{
		{
			name:     "MCP backend filter",
			filter:   &httpconnectionmanagerv3.HttpFilter{Name: internalapi.MCPPerBackendHTTPRouteFilterPrefix + "test"},
			expected: true,
		},
		{
			name:     "regular filter",
			filter:   &httpconnectionmanagerv3.HttpFilter{Name: "envoy.filters.http.router"},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Server{log: testr.New(t)}
			result := s.isMCPBackendHTTPFilter(tt.filter)
			require.Equal(t, tt.expected, result)
		})
	}
}

func TestServer_maybeUpdateMCPRoutes(t *testing.T) {
	emptyConfig := &anypb.Any{TypeUrl: "type.googleapis.com/google.protobuf.Empty"}
	const (
		mainRule0 = "httproute/default/" + internalapi.MCPMainHTTPRoutePrefix + "foo/rule/0/match/0/*"
		mainRule1 = "httproute/default/" + internalapi.MCPMainHTTPRoutePrefix + "foo/rule/1/match/0/*"
		// Named like a main route, but not one of the resolved main routes.
		impostorRule0 = "httproute/default/" + internalapi.MCPMainHTTPRoutePrefix + "impostor/rule/0/match/0/*"
		impostorRule1 = "httproute/default/" + internalapi.MCPMainHTTPRoutePrefix + "impostor/rule/1/match/0/*"
		// Only contains the prefix.
		containsRule1 = "httproute/default/x-" + internalapi.MCPMainHTTPRoutePrefix + "foo/rule/1/match/0/*"
	)
	mainRoutes := sets.New(client.ObjectKey{Namespace: "default", Name: internalapi.MCPMainHTTPRoutePrefix + "foo"})
	allAuthn := func() map[string]*anypb.Any {
		return map[string]*anypb.Any{
			filterNameJWTAuthn:   emptyConfig,
			filterNameAPIKeyAuth: emptyConfig,
			filterNameExtAuth:    emptyConfig,
		}
	}

	tests := []struct {
		name           string
		routes         []*routev3.RouteConfiguration
		expectedRoutes []*routev3.RouteConfiguration
	}{
		{
			name: "removes JWT from backend routes",
			routes: []*routev3.RouteConfiguration{
				{
					VirtualHosts: []*routev3.VirtualHost{
						{
							Name: "vh",
							Routes: []*routev3.Route{
								{
									Name: mainRule0,
									TypedPerFilterConfig: map[string]*anypb.Any{
										filterNameJWTAuthn:   emptyConfig,
										filterNameAPIKeyAuth: emptyConfig,
										filterNameExtAuth:    emptyConfig,
									},
								},
								{
									Name: mainRule1,
									TypedPerFilterConfig: map[string]*anypb.Any{
										filterNameJWTAuthn:   emptyConfig,
										filterNameAPIKeyAuth: emptyConfig,
										filterNameExtAuth:    emptyConfig,
										"other-filter":       emptyConfig,
									},
								},
							},
						},
					},
				},
			},
			expectedRoutes: []*routev3.RouteConfiguration{
				{
					VirtualHosts: []*routev3.VirtualHost{
						{
							Name: "vh",
							Routes: []*routev3.Route{
								{
									Name: mainRule0,
									TypedPerFilterConfig: map[string]*anypb.Any{
										filterNameJWTAuthn:   emptyConfig,
										filterNameAPIKeyAuth: emptyConfig,
										filterNameExtAuth:    emptyConfig,
									},
									// rule/0 (frontend MCP proxy route) gets the dynamic-metadata -> header
									// injection so the HTTP MCP proxy can read the backend subset and the verified JWT payload; authn is
									// preserved.
									RequestHeadersToAdd: []*corev3.HeaderValueOption{
										{
											AppendAction:   corev3.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
											KeepEmptyValue: true,
											Header: &corev3.HeaderValue{
												Key:   internalapi.MCPBackendSubsetHeader,
												Value: `%DYNAMIC_METADATA(aigateway.envoy.io:mcp_backend_subset)%`,
											},
										},
										{
											AppendAction:   corev3.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
											KeepEmptyValue: true,
											Header: &corev3.HeaderValue{
												Key:   internalapi.MCPJWTClaimsHeader,
												Value: `%DYNAMIC_METADATA(envoy.filters.http.jwt_authn:mcp-jwt-provider)%`,
											},
										},
									},
								},
								{
									Name: mainRule1,
									TypedPerFilterConfig: map[string]*anypb.Any{
										"other-filter": emptyConfig,
									},
								},
							},
						},
					},
				},
			},
		},
		{
			// A route a tenant named like a main route keeps its authn filters and gets no trusted
			// headers.
			name: "leaves routes that are not main routes alone",
			routes: routeConfigOf(
				&routev3.Route{Name: impostorRule0, TypedPerFilterConfig: allAuthn()},
				&routev3.Route{Name: impostorRule1, TypedPerFilterConfig: allAuthn()},
				&routev3.Route{Name: containsRule1, TypedPerFilterConfig: allAuthn()},
			),
			expectedRoutes: routeConfigOf(
				&routev3.Route{Name: impostorRule0, TypedPerFilterConfig: allAuthn()},
				&routev3.Route{Name: impostorRule1, TypedPerFilterConfig: allAuthn()},
				&routev3.Route{Name: containsRule1, TypedPerFilterConfig: allAuthn()},
			),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Server{log: testr.New(t)}
			s.maybeUpdateMCPRoutes(tt.routes, mainRoutes)
			require.Empty(t, cmp.Diff(tt.expectedRoutes, tt.routes, protocmp.Transform()))
		})
	}
}

func TestServer_extractMCPBackendFiltersFromMCPProxyListener(t *testing.T) {
	tests := []struct {
		name               string
		listeners          []*listenerv3.Listener
		expectedFilters    []*httpconnectionmanagerv3.HttpFilter
		expectedAccessLogs []*accesslogv3.AccessLog
	}{
		{
			name:               "no listeners",
			listeners:          []*listenerv3.Listener{},
			expectedFilters:    nil,
			expectedAccessLogs: nil,
		},
		{
			name: "listener with MCP backend filter without access logs",
			listeners: []*listenerv3.Listener{
				{
					Name: "test-listener",
					FilterChains: []*listenerv3.FilterChain{
						{
							Filters: []*listenerv3.Filter{
								{
									Name: wellknown.HTTPConnectionManager,
									ConfigType: &listenerv3.Filter_TypedConfig{
										TypedConfig: mustToAny(t, &httpconnectionmanagerv3.HttpConnectionManager{
											StatPrefix: "http",
											HttpFilters: []*httpconnectionmanagerv3.HttpFilter{
												{Name: internalapi.MCPPerBackendHTTPRouteFilterPrefix + "test-filter"},
												{Name: "envoy.filters.http.router"},
											},
										}),
									},
								},
							},
						},
					},
				},
			},
			expectedFilters: []*httpconnectionmanagerv3.HttpFilter{
				{Name: internalapi.MCPPerBackendHTTPRouteFilterPrefix + "test-filter"},
			},
		},
		{
			name: "listener with MCP backend filter with access logs",
			listeners: []*listenerv3.Listener{
				{
					Name: "test-listener1",
					FilterChains: []*listenerv3.FilterChain{
						{
							Filters: []*listenerv3.Filter{
								{
									Name: wellknown.HTTPConnectionManager,
									ConfigType: &listenerv3.Filter_TypedConfig{
										TypedConfig: mustToAny(t, &httpconnectionmanagerv3.HttpConnectionManager{
											StatPrefix: "http",
											HttpFilters: []*httpconnectionmanagerv3.HttpFilter{
												{Name: internalapi.MCPPerBackendHTTPRouteFilterPrefix + "test-filter"},
												{Name: "envoy.filters.http.router"},
											},
										}),
									},
								},
							},
						},
					},
				},
				{
					Name: "test-listener2",
					FilterChains: []*listenerv3.FilterChain{
						{
							Filters: []*listenerv3.Filter{
								{
									Name: wellknown.HTTPConnectionManager,
									ConfigType: &listenerv3.Filter_TypedConfig{
										TypedConfig: mustToAny(t, &httpconnectionmanagerv3.HttpConnectionManager{
											StatPrefix: "http",
											HttpFilters: []*httpconnectionmanagerv3.HttpFilter{
												{Name: internalapi.MCPPerBackendHTTPRouteFilterPrefix + "test-filter2"},
												{Name: "envoy.filters.http.router"},
											},
											AccessLog: []*accesslogv3.AccessLog{
												{Name: "listener2-accesslog1"},
												{Name: "listener2-accesslog2"},
											},
										}),
									},
								},
							},
						},
					},
				},
				{
					Name: "test-listener3",
					FilterChains: []*listenerv3.FilterChain{
						{
							Filters: []*listenerv3.Filter{
								{
									Name: wellknown.HTTPConnectionManager,
									ConfigType: &listenerv3.Filter_TypedConfig{
										TypedConfig: mustToAny(t, &httpconnectionmanagerv3.HttpConnectionManager{
											StatPrefix: "http",
											HttpFilters: []*httpconnectionmanagerv3.HttpFilter{
												{Name: internalapi.MCPPerBackendHTTPRouteFilterPrefix + "test-filter3"},
												{Name: "envoy.filters.http.router"},
											},
											AccessLog: []*accesslogv3.AccessLog{
												{Name: "listener3-accesslog1"},
												{Name: "listener3-accesslog2"},
											},
										}),
									},
								},
							},
						},
					},
				},
			},
			expectedFilters: []*httpconnectionmanagerv3.HttpFilter{
				{Name: internalapi.MCPPerBackendHTTPRouteFilterPrefix + "test-filter"},
				{Name: internalapi.MCPPerBackendHTTPRouteFilterPrefix + "test-filter2"},
				{Name: internalapi.MCPPerBackendHTTPRouteFilterPrefix + "test-filter3"},
			},
			expectedAccessLogs: []*accesslogv3.AccessLog{
				{Name: "listener3-accesslog1"},
				{Name: "listener3-accesslog2"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Server{log: testr.New(t)}
			filters, accessLogConfigs, err := s.extractMCPBackendFiltersFromMCPProxyListener(tt.listeners)
			require.NoError(t, err)
			require.Empty(t, cmp.Diff(tt.expectedFilters, filters, protocmp.Transform()))
			require.Empty(t, cmp.Diff(tt.expectedAccessLogs, accessLogConfigs, protocmp.Transform()))
		})
	}
}

func TestServer_maybeGenerateResourcesForMCPGateway(t *testing.T) {
	tests := []struct {
		name          string
		req           *egextension.PostTranslateModifyRequest
		check         func(t *testing.T, req *egextension.PostTranslateModifyRequest)
		expectedError bool
	}{
		{
			name: "no listeners or routes",
			req: &egextension.PostTranslateModifyRequest{
				Listeners: []*listenerv3.Listener{},
				Routes:    []*routev3.RouteConfiguration{},
			},
			check: func(t *testing.T, req *egextension.PostTranslateModifyRequest) {
				require.Empty(t, req.Listeners)
				require.Empty(t, req.Routes)
			},
		},
		{
			name: "with MCP routes and listeners",
			req: &egextension.PostTranslateModifyRequest{
				Listeners: []*listenerv3.Listener{
					{
						Name: "test-listener",
						FilterChains: []*listenerv3.FilterChain{
							{
								Filters: []*listenerv3.Filter{
									{
										Name: wellknown.HTTPConnectionManager,
										ConfigType: &listenerv3.Filter_TypedConfig{
											TypedConfig: mustToAny(t, &httpconnectionmanagerv3.HttpConnectionManager{
												StatPrefix: "http",
												HttpFilters: []*httpconnectionmanagerv3.HttpFilter{
													{Name: internalapi.MCPPerBackendHTTPRouteFilterPrefix + "test-filter"},
													{Name: "envoy.filters.http.router"},
												},
											}),
										},
									},
								},
							},
						},
					},
				},
				Routes: []*routev3.RouteConfiguration{
					{
						VirtualHosts: []*routev3.VirtualHost{
							{
								Name:    "mcp-vh",
								Domains: []string{"*"},
								Routes: []*routev3.Route{
									{
										Name: internalapi.MCPPerBackendRefHTTPRoutePrefix + "foo/rule/0",
										Action: &routev3.Route_Route{
											Route: &routev3.RouteAction{ClusterSpecifier: &routev3.RouteAction_Cluster{}},
										},
									},
									// The main route sending to the per-rule cluster below.
									withClusters(&routev3.Route{
										Name: "httproute/default/" + internalapi.MCPMainHTTPRoutePrefix + "foo-bar/rule/0/match/0/*",
									}, "httproute/default/"+internalapi.MCPMainHTTPRoutePrefix+"foo-bar/rule/0"),
								},
							},
						},
					},
				},
				Clusters: []*clusterv3.Cluster{
					{Name: "httproute/default/" + internalapi.MCPMainHTTPRoutePrefix + "foo-bar/rule/0"},
				},
			},
			check: func(t *testing.T, req *egextension.PostTranslateModifyRequest) {
				require.Len(t, req.Listeners, 2)
				require.Equal(t, mcpBackendListenerName, req.Listeners[1].Name)

				require.Len(t, req.Routes, 2)
				require.Equal(t, "aigateway-mcp-backend-listener-route-config", req.Routes[1].Name)

				require.Len(t, req.Clusters, 1)
				require.Equal(t, "httproute/default/"+internalapi.MCPMainHTTPRoutePrefix+"foo-bar/rule/0", req.Clusters[0].Name)
				// Asserted before the type assertion: an unrewritten cluster leaves this nil, and
				// a panic here says a lot less than a failure does.
				require.NotNil(t, req.Clusters[0].GetClusterDiscoveryType())
				require.Equal(t, clusterv3.Cluster_STATIC, req.Clusters[0].GetClusterDiscoveryType().(*clusterv3.Cluster_Type).Type)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newFakeClient()
			createMCPMainHTTPRoute(t, c, "default", "foo-bar")
			s := &Server{log: testr.New(t), k8sClient: c}
			err := s.maybeGenerateResourcesForMCPGateway(t.Context(), tt.req)
			if tt.expectedError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				tt.check(t, tt.req)
			}
		})
	}
}

func TestServer_rejectForeignRoutesOnMergedMCPProxyClusters(t *testing.T) {
	const (
		proxyCluster = "backend/default/" + internalapi.MCPProxyBackendName + "/9856/http"
		otherMerged  = "backend/default/openai/443"
		perRule      = "httproute/default/" + internalapi.MCPMainHTTPRoutePrefix + "foo/rule/0"
	)
	mainRule0 := withClusters(&routev3.Route{Name: "httproute/default/" + internalapi.MCPMainHTTPRoutePrefix + "foo/rule/0/match/0/*"}, proxyCluster)
	// The OAuth protected resource metadata rule also forwards to the proxy.
	mainRule1 := withClusters(&routev3.Route{Name: "httproute/default/" + internalapi.MCPMainHTTPRoutePrefix + "foo/rule/1/match/0/*"}, proxyCluster)
	foreign := withClusters(&routev3.Route{Name: "httproute/default/evil/rule/0/match/0/*"}, proxyCluster)
	foreignWeighted := withClusters(&routev3.Route{Name: "httproute/default/evil-weighted/rule/0/match/0/*"}, otherMerged, proxyCluster)
	foreignOtherMerged := withClusters(&routev3.Route{Name: "httproute/default/ai/rule/0/match/0/*"}, otherMerged)
	foreignPerRule := withClusters(&routev3.Route{Name: "httproute/default/evil-per-rule/rule/0/match/0/*"}, perRule)
	// The prefix is only looked for in the HTTPRoute name, not in the namespace.
	prefixedNamespace := withClusters(&routev3.Route{Name: "httproute/" + internalapi.MCPMainHTTPRoutePrefix + "ns/evil/rule/0/match/0/*"}, proxyCluster)
	// Not a route name generated from an HTTPRoute rule.
	malformed := withClusters(&routev3.Route{Name: internalapi.MCPMainHTTPRoutePrefix + "foo"}, proxyCluster)
	// Named like a main route, but not one of the resolved main routes.
	impostor := withClusters(&routev3.Route{Name: "httproute/default/" + internalapi.MCPMainHTTPRoutePrefix + "impostor/rule/0/match/0/*"}, proxyCluster)
	direct := &routev3.Route{Name: "httproute/default/redirect/rule/0/match/0/*", Action: &routev3.Route_DirectResponse{
		DirectResponse: &routev3.DirectResponseAction{Status: http.StatusOK},
	}}

	s := &Server{log: testr.New(t)}
	s.rejectForeignRoutesOnMergedMCPProxyClusters(
		[]*clusterv3.Cluster{{Name: proxyCluster}, {Name: otherMerged}, {Name: perRule}},
		routeConfigOf(mainRule0, mainRule1, foreign, foreignWeighted, foreignOtherMerged, foreignPerRule,
			prefixedNamespace, malformed, impostor, direct),
		sets.New(client.ObjectKey{Namespace: "default", Name: internalapi.MCPMainHTTPRoutePrefix + "foo"}),
	)

	rejected := func(r *routev3.Route) bool {
		return r.GetDirectResponse().GetStatus() == http.StatusInternalServerError && r.GetRoute() == nil
	}
	require.False(t, rejected(mainRule0))
	require.Equal(t, proxyCluster, mainRule0.GetRoute().GetCluster())
	require.False(t, rejected(mainRule1))
	require.True(t, rejected(foreign))
	require.True(t, rejected(foreignWeighted), "one weighted cluster on the proxy is enough")
	require.False(t, rejected(foreignOtherMerged))
	// Per-rule clusters are only reached by their own route; they are not checked.
	require.False(t, rejected(foreignPerRule))
	require.True(t, rejected(prefixedNamespace))
	require.True(t, rejected(malformed))
	require.True(t, rejected(impostor), "a name with the prefix does not make a main route")
	require.Equal(t, uint32(http.StatusOK), direct.GetDirectResponse().GetStatus())
}

func TestServer_resolveMCPMainHTTPRoutes(t *testing.T) {
	const ns = "ns"
	mainName := func(mcpRouteName string) string { return internalapi.MCPMainHTTPRoutePrefix + mcpRouteName }
	ruleName := func(name string) string { return "httproute/" + ns + "/" + name + "/rule/0/match/0/*" }

	c := newFakeClient()
	owned := createMCPMainHTTPRoute(t, c, ns, "owned")
	// Named in no route of the snapshot.
	createMCPMainHTTPRoute(t, c, ns, "not-in-snapshot")

	other := &aigv1b1.MCPRoute{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: ns, UID: "uid-other"}}
	require.NoError(t, c.Create(t.Context(), other))
	stale := &aigv1b1.MCPRoute{ObjectMeta: metav1.ObjectMeta{Name: "stale", Namespace: ns, UID: "uid-stale-current"}}
	require.NoError(t, c.Create(t.Context(), stale))
	staleRef := mcpRouteControllerRef(stale)
	staleRef.UID = "uid-stale-previous"
	notControllerRef := mcpRouteControllerRef(other)
	notControllerRef.Controller = nil
	notControllerRef.Name = "not-controller"
	require.NoError(t, c.Create(t.Context(), &aigv1b1.MCPRoute{ObjectMeta: metav1.ObjectMeta{Name: "not-controller", Namespace: ns, UID: "uid-other"}}))
	missingRef := mcpRouteControllerRef(other)
	missingRef.Name = "missing"
	otherGroup := &aigv1b1.MCPRoute{ObjectMeta: metav1.ObjectMeta{Name: "other-group", Namespace: ns, UID: "uid-other-group"}}
	require.NoError(t, c.Create(t.Context(), otherGroup))
	otherGroupRef := mcpRouteControllerRef(otherGroup)
	otherGroupRef.APIVersion = "example.com/v1"

	for name, owners := range map[string][]metav1.OwnerReference{
		// Created by a tenant, with no owner.
		mainName("unowned"): nil,
		// Controlled by an MCPRoute other than the one it is named after.
		mainName("named-after-another"): {mcpRouteControllerRef(other)},
		// Controlled by an MCPRoute that was deleted and recreated under the same name.
		mainName("stale"): {staleRef},
		// Owned, but not controlled, by its MCPRoute.
		mainName("not-controller"): {notControllerRef},
		// Controlled by an MCPRoute that does not exist.
		mainName("missing"): {missingRef},
		// Controlled by an MCPRoute kind of another API group.
		mainName("other-group"): {otherGroupRef},
	} {
		require.NoError(t, c.Create(t.Context(), &gwapiv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: ns, OwnerReferences: owners,
		}}))
	}

	s := &Server{log: testr.New(t), k8sClient: c}
	got := s.resolveMCPMainHTTPRoutes(t.Context(),
		routeConfigOf(
			&routev3.Route{Name: ruleName(owned.Name)},
			&routev3.Route{Name: ruleName(mainName("unowned"))},
			&routev3.Route{Name: ruleName(mainName("named-after-another"))},
			&routev3.Route{Name: ruleName(mainName("stale"))},
			&routev3.Route{Name: ruleName(mainName("not-controller"))},
			&routev3.Route{Name: ruleName(mainName("missing"))},
			&routev3.Route{Name: ruleName(mainName("other-group"))},
			// No HTTPRoute of this name exists.
			&routev3.Route{Name: ruleName(mainName("absent"))},
			// The prefix alone names no MCPRoute.
			&routev3.Route{Name: ruleName(internalapi.MCPMainHTTPRoutePrefix)},
		),
	)
	require.Equal(t, sets.New(owned), got)
}

// TestServer_resolveMCPMainHTTPRoutes_getError checks that a failed lookup leaves the route out
// without failing the snapshot.
func TestServer_resolveMCPMainHTTPRoutes_getError(t *testing.T) {
	base := newFakeClient()
	owned := createMCPMainHTTPRoute(t, base, "ns", "owned")
	broken := createMCPMainHTTPRoute(t, base, "broken", "owned")
	c := fake.NewClientBuilder().WithScheme(controller.Scheme).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, _ client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if key.Namespace == broken.Namespace {
				return errors.New("unknown namespace for the cache")
			}
			return base.Get(ctx, key, obj, opts...)
		},
	}).Build()

	s := &Server{log: testr.New(t), k8sClient: c}
	got := s.resolveMCPMainHTTPRoutes(t.Context(), routeConfigOf(
		&routev3.Route{Name: "httproute/ns/" + owned.Name + "/rule/0/match/0/*"},
		&routev3.Route{Name: "httproute/broken/" + broken.Name + "/rule/0/match/0/*"},
	))
	require.Equal(t, sets.New(owned), got)
}

// TestServer_resolveMCPMainHTTPRoutes_apiReaderFallback checks that a route the cache is behind on is
// confirmed from the API server instead of being left out.
func TestServer_resolveMCPMainHTTPRoutes_apiReaderFallback(t *testing.T) {
	const ns = "ns"
	cache, apiServer := newFakeClient(), newFakeClient()

	// Generated just now: the API server has the HTTPRoute, the cache does not yet.
	newHTTPRoute := createMCPMainHTTPRoute(t, apiServer, ns, "new-httproute")
	require.NoError(t, cache.Create(t.Context(), &aigv1b1.MCPRoute{ObjectMeta: metav1.ObjectMeta{
		Name: "new-httproute", Namespace: ns, UID: "uid-ns-new-httproute",
	}}))

	// The MCPRoute was just recreated: the cache still has the previous one.
	recreated := createMCPMainHTTPRoute(t, apiServer, ns, "recreated")
	var current aigv1b1.MCPRoute
	require.NoError(t, apiServer.Get(t.Context(), client.ObjectKey{Namespace: ns, Name: "recreated"}, &current))
	current.Spec.ProtocolTranslation = aigv1b1.MCPProtocolTranslationLegacyToModern
	current.Spec.SecurityPolicy = &aigv1b1.MCPRouteSecurityPolicy{OAuth: &aigv1b1.MCPRouteOAuth{Issuer: "https://id.example.org"}}
	current.Spec.TranslationSubscriptions = true
	require.NoError(t, apiServer.Update(t.Context(), &current))
	require.NoError(t, cache.Create(t.Context(), &aigv1b1.MCPRoute{ObjectMeta: metav1.ObjectMeta{
		Name: "recreated", Namespace: ns, UID: "uid-previous",
	}}))
	require.NoError(t, cache.Create(t.Context(), &gwapiv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{
		Name: recreated.Name, Namespace: ns, CreationTimestamp: metav1.Now(),
		OwnerReferences: []metav1.OwnerReference{mcpRouteControllerRef(&current)},
	}}))

	// Controlled by an MCPRoute that the API server does not have either.
	missing := client.ObjectKey{Namespace: ns, Name: internalapi.MCPMainHTTPRoutePrefix + "missing"}
	for _, c := range []client.Client{cache, apiServer} {
		require.NoError(t, c.Create(t.Context(), &gwapiv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{
			Name: missing.Name, Namespace: ns, OwnerReferences: []metav1.OwnerReference{mcpRouteControllerRef(&aigv1b1.MCPRoute{
				ObjectMeta: metav1.ObjectMeta{Name: "missing", Namespace: ns, UID: "uid-missing"},
			})},
		}}))
	}

	routes := routeConfigOf(
		&routev3.Route{Name: "httproute/" + ns + "/" + newHTTPRoute.Name + "/rule/0/match/0/*"},
		&routev3.Route{
			Name:   "httproute/" + ns + "/" + recreated.Name + "/rule/0/match/0/*",
			Match:  &routev3.RouteMatch{},
			Action: &routev3.Route_Route{Route: &routev3.RouteAction{Timeout: durationpb.New(time.Minute)}},
		},
		&routev3.Route{Name: "httproute/" + ns + "/" + missing.Name + "/rule/0/match/0/*"},
	)

	s := &Server{log: testr.New(t), k8sClient: cache, apiReader: apiServer}
	require.Equal(t, sets.New(newHTTPRoute, recreated), s.resolveMCPMainHTTPRoutes(t.Context(), routes))
	rules := routes[0].VirtualHosts[0].Routes
	require.Len(t, rules, 4)
	require.Equal(t, http.MethodGet, rules[1].Match.Headers[0].GetStringMatch().GetExact())
	require.NotNil(t, rules[1].GetRoute().Timeout)
	require.Zero(t, rules[1].GetRoute().Timeout.AsDuration())
	require.Equal(t, time.Minute, rules[2].GetRoute().Timeout.AsDuration())

	// Without an apiReader, only the cache is read.
	s = &Server{log: testr.New(t), k8sClient: cache}
	require.Empty(t, s.resolveMCPMainHTTPRoutes(t.Context(), routes))
}

// TestServer_resolveMCPMainHTTPRoutes_apiReaderFallbackWindow checks that the API server is not read when
// the cache disagrees about the MCPRoute of an HTTPRoute that is not recent, since that would repeat on
// every translation.
func TestServer_resolveMCPMainHTTPRoutes_apiReaderFallbackWindow(t *testing.T) {
	const ns = "ns"
	created := metav1.NewTime(time.Now().Add(-time.Hour))
	cache, apiServer := newFakeClient(), newFakeClient()
	var apiServerReads int
	apiReader := fake.NewClientBuilder().WithScheme(controller.Scheme).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, _ client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			apiServerReads++
			return apiServer.Get(ctx, key, obj, opts...)
		},
	}).Build()

	// An HTTPRoute with a controller reference to an MCPRoute that does not exist: the cache does not have
	// the MCPRoute. The API server has it, so that reading it would make the route a main route.
	missing := createMCPMainHTTPRoute(t, apiServer, ns, "missing")
	var missingRoute gwapiv1.HTTPRoute
	require.NoError(t, apiServer.Get(t.Context(), missing, &missingRoute))
	require.NoError(t, cache.Create(t.Context(), &gwapiv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{
		Name: missing.Name, Namespace: ns, CreationTimestamp: created, OwnerReferences: missingRoute.OwnerReferences,
	}}))

	// The cache has another MCPRoute UID than the API server.
	mismatched := createMCPMainHTTPRoute(t, apiServer, ns, "mismatched")
	var mismatchedRoute gwapiv1.HTTPRoute
	require.NoError(t, apiServer.Get(t.Context(), mismatched, &mismatchedRoute))
	require.NoError(t, cache.Create(t.Context(), &aigv1b1.MCPRoute{ObjectMeta: metav1.ObjectMeta{
		Name: "mismatched", Namespace: ns, UID: "uid-other", CreationTimestamp: created,
	}}))
	require.NoError(t, cache.Create(t.Context(), &gwapiv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{
		Name: mismatched.Name, Namespace: ns, CreationTimestamp: created, OwnerReferences: mismatchedRoute.OwnerReferences,
	}}))

	s := &Server{log: testr.New(t), k8sClient: cache, apiReader: apiReader}
	require.Empty(t, s.resolveMCPMainHTTPRoutes(t.Context(), routeConfigOf(
		&routev3.Route{Name: "httproute/" + ns + "/" + missing.Name + "/rule/0/match/0/*"},
		&routev3.Route{Name: "httproute/" + ns + "/" + mismatched.Name + "/rule/0/match/0/*"},
	)))
	require.Zero(t, apiServerReads)
}

// TestPostTranslateModify_MergedMCPProxyCluster covers a snapshot with both an AIGatewayRoute and a
// main MCP HTTPRoute on merged clusters. The merged MCP proxy cluster is not taken for an AI cluster:
// it gets no upstream AI Gateway filters and ends up pointed at the in-process proxy. A route that
// AI Gateway did not generate for MCP and that shares the proxy cluster is rejected.
func TestPostTranslateModify_MergedMCPProxyCluster(t *testing.T) {
	s := newMergedBackendsTestServer(t)
	createMCPMainHTTPRoute(t, s.k8sClient, "ns", "foo")
	// An HTTPRoute a tenant named like the main route of an MCPRoute that does not exist.
	require.NoError(t, s.k8sClient.Create(t.Context(), &gwapiv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{
		Name: internalapi.MCPMainHTTPRoutePrefix + "impostor", Namespace: "ns",
	}}))
	aiMerged := testCluster("backend/ns/openai/0")
	proxy := testCluster("backend/ns/" + internalapi.MCPProxyBackendName + "/9856/http")
	routeB := aiRoute("httproute/ns/B/rule/0/match/0/*", aiMerged.Name)
	mcpMain := withClusters(&routev3.Route{Name: "httproute/ns/" + internalapi.MCPMainHTTPRoutePrefix + "foo/rule/0/match/0/*"}, proxy.Name)
	foreign := withClusters(&routev3.Route{Name: "httproute/ns/evil/rule/0/match/0/*"}, proxy.Name)
	impostor := withClusters(&routev3.Route{Name: "httproute/ns/" + internalapi.MCPMainHTTPRoutePrefix + "impostor/rule/0/match/0/*"}, proxy.Name)

	req := &egextension.PostTranslateModifyRequest{
		Listeners: []*listenerv3.Listener{{Name: "listener"}},
		Clusters:  []*clusterv3.Cluster{aiMerged, proxy},
		Routes:    routeConfigOf(routeB, mcpMain, foreign, impostor),
	}
	resp, err := s.PostTranslateModify(t.Context(), req)
	require.NoError(t, err)

	clusters := make(map[string]*clusterv3.Cluster)
	for _, c := range resp.Clusters {
		clusters[c.Name] = c
	}

	// The AI merged cluster is handled as in TestPostTranslateModify_MergedBackendClusters.
	require.Contains(t, upstreamExtProcRequestAttributes(t, clusters[aiMerged.Name]), internalapi.XDSClusterMetadataMergedBackendPath)
	require.Equal(t, "ns/openai/0=ns/openai/route/B/rule/0/ref/0", mergedBackendNamesOf(routeB))

	// The MCP proxy cluster is a plain STATIC cluster on the in-process proxy, without AI filters.
	got := clusters[proxy.Name]
	require.NotNil(t, got)
	require.Empty(t, got.TypedExtensionProtocolOptions)
	require.Nil(t, got.GetMetadata())
	require.Equal(t, clusterv3.Cluster_STATIC, got.GetType())
	addr := got.GetLoadAssignment().GetEndpoints()[0].GetLbEndpoints()[0].GetEndpoint().GetAddress().GetSocketAddress()
	require.Equal(t, "127.0.0.1", addr.GetAddress())
	require.Equal(t, uint32(internalapi.MCPProxyPort), addr.GetPortValue())

	// The main MCP route still forwards to it; the foreign route is rejected.
	require.Equal(t, proxy.Name, mcpMain.GetRoute().GetCluster())
	require.Nil(t, foreign.GetRoute())
	require.Equal(t, uint32(http.StatusInternalServerError), foreign.GetDirectResponse().GetStatus())
	require.Nil(t, impostor.GetRoute())
	require.Equal(t, uint32(http.StatusInternalServerError), impostor.GetDirectResponse().GetStatus())
}

// TestServer_createBackendListener_headerToMetadataRules pins the header_to_metadata rules the MCP
// backend listener is built with: a stable order, and Remove set only for the internal metadata
// headers that must not reach the upstream MCP server.
func TestServer_createBackendListener_headerToMetadataRules(t *testing.T) {
	s := &Server{log: testr.New(t)}

	type rule struct {
		header string
		key    string
		remove bool
	}
	rulesOf := func(t *testing.T) []rule {
		t.Helper()
		listener, err := s.createBackendListener(nil, nil)
		require.NoError(t, err)
		hcm, _, err := findHCM(listener.FilterChains[0])
		require.NoError(t, err)
		i, filter := findHeaderToMetadataFilter(hcm.HttpFilters)
		require.NotEqual(t, -1, i)
		cfg := &htomv3.Config{}
		require.NoError(t, filter.GetTypedConfig().UnmarshalTo(cfg))
		rules := make([]rule, 0, len(cfg.RequestRules))
		for _, r := range cfg.RequestRules {
			rules = append(rules, rule{r.GetHeader(), r.GetOnHeaderPresent().GetKey(), r.GetRemove()})
		}
		return rules
	}

	got := rulesOf(t)
	require.Equal(t, []rule{
		{"x-ai-eg-mcp-backend", "mcp_backend", false},
		{"x-ai-eg-mcp-metadata-method", "mcp_method", true},
		{"x-ai-eg-mcp-metadata-request-id", "mcp_request_id", true},
		{"x-ai-eg-mcp-metadata-resource-uri", "mcp_resource_uri", true},
		{"x-ai-eg-mcp-metadata-tool-name", "mcp_tool_name", true},
	}, got)

	// Ranging a map is randomized per-iteration, so an unsorted build would differ across calls. An
	// unstable order changes the serialized listener and makes Envoy drain it on every translation.
	for range 20 {
		require.Equal(t, got, rulesOf(t))
	}
}

func TestMCPSubscriptionTimeouts(t *testing.T) {
	for _, direction := range []aigv1b1.MCPProtocolTranslation{aigv1b1.MCPProtocolTranslationLegacyToModern, aigv1b1.MCPProtocolTranslationModernToLegacy, aigv1b1.MCPProtocolTranslationAuto} {
		t.Run(string(direction), func(t *testing.T) {
			c := newFakeClient()
			key := createMCPMainHTTPRoute(t, c, "ns", "stream")
			s := &Server{log: testr.New(t), k8sClient: c}
			var owner aigv1b1.MCPRoute
			require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: key.Namespace, Name: "stream"}, &owner))
			owner.Spec.ProtocolTranslation = direction
			owner.Spec.SecurityPolicy = &aigv1b1.MCPRouteSecurityPolicy{OAuth: &aigv1b1.MCPRouteOAuth{Issuer: "https://id.example.org"}}
			owner.Spec.TranslationSubscriptions = true
			require.NoError(t, c.Update(t.Context(), &owner))
			route := func(name string) *routev3.Route {
				return &routev3.Route{Name: "httproute/ns/" + name + "/rule/0/match/0/*", Match: &routev3.RouteMatch{Headers: []*routev3.HeaderMatcher{{Name: "x-tenant"}}}, Action: &routev3.Route_Route{Route: &routev3.RouteAction{ClusterSpecifier: &routev3.RouteAction_Cluster{Cluster: "backend"}, Timeout: durationpb.New(time.Minute), RetryPolicy: &routev3.RetryPolicy{RetryOn: "5xx"}}}}
			}
			native := route(key.Name)
			other := route(internalapi.MCPMainHTTPRoutePrefix + "foreign")
			configs := routeConfigOf(native, other)
			main := s.resolveMCPMainHTTPRoutes(t.Context(), configs)
			s.maybeUpdateMCPRoutes(configs, main)
			rules := configs[0].VirtualHosts[0].Routes
			streams := 1
			if direction == aigv1b1.MCPProtocolTranslationAuto {
				streams = 2
			}
			require.Len(t, rules, streams+2)
			require.Same(t, native, rules[streams])
			require.Same(t, other, rules[streams+1])
			require.Equal(t, time.Minute, native.GetRoute().Timeout.AsDuration())
			require.NotNil(t, native.GetRoute().RetryPolicy)
			require.NotEmpty(t, native.RequestHeadersToAdd)
			for i, rule := range rules[:streams] {
				require.Equal(t, native.RequestHeadersToAdd, rule.RequestHeadersToAdd)
				require.NotNil(t, rule.GetRoute().Timeout)
				require.Zero(t, rule.GetRoute().Timeout.AsDuration())
				require.Nil(t, rule.GetRoute().RetryPolicy)
				headers := rule.Match.Headers
				require.Equal(t, "x-tenant", headers[0].Name)
				require.Equal(t, ":method", headers[1].Name)
				if i == 0 && direction != aigv1b1.MCPProtocolTranslationModernToLegacy {
					require.Len(t, headers, 2)
					require.Equal(t, http.MethodGet, headers[1].GetStringMatch().GetExact())
				} else {
					require.Len(t, headers, 4)
					require.Equal(t, http.MethodPost, headers[1].GetStringMatch().GetExact())
					require.Equal(t, "mcp-method", headers[2].Name)
					require.Equal(t, "subscriptions/listen", headers[2].GetStringMatch().GetExact())
					require.Equal(t, "mcp-protocol-version", headers[3].Name)
					require.Equal(t, "2026-07-28", headers[3].GetStringMatch().GetExact())
					require.False(t, headers[3].GetInvertMatch())
				}
			}
			backend := route(internalapi.MCPPerBackendRefHTTPRoutePrefix + "stream")
			backend.Match.Headers = nil
			for _, kv := range [][2]string{{internalapi.MCPRouteHeader, "ns/stream@listen-" + strings.Repeat("a", 64)}, {":method", "POST"}, {"mcp-method", "subscriptions/listen"}} {
				backend.Match.Headers = append(backend.Match.Headers, &routev3.HeaderMatcher{Name: kv[0], HeaderMatchSpecifier: &routev3.HeaderMatcher_StringMatch{StringMatch: sessionExact(kv[1])}})
			}
			ordinary := route(internalapi.MCPPerBackendRefHTTPRoutePrefix + "ordinary")
			result := s.createRoutesForBackendListener(routeConfigOf(backend, ordinary))
			upstream := result.VirtualHosts[0].Routes
			require.Len(t, upstream, 2)
			require.NotNil(t, upstream[0].GetRoute().IdleTimeout)
			require.Zero(t, upstream[0].GetRoute().IdleTimeout.AsDuration())
			require.Zero(t, upstream[0].GetRoute().Timeout.AsDuration())
			require.Nil(t, upstream[0].GetRoute().RetryPolicy)
			require.Nil(t, upstream[1].GetRoute().IdleTimeout)
			require.Equal(t, time.Minute, upstream[1].GetRoute().Timeout.AsDuration())
		})
	}
}
