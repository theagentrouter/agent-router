// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extensionserver

import (
	"testing"

	egextension "github.com/envoyproxy/gateway/proto/extension"
	listenerv3 "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	routev3 "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	httpconnectionmanagerv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"
	"github.com/envoyproxy/go-control-plane/pkg/wellknown"
	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/controller"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
)

func TestSessionClustersIsolated(t *testing.T) {
	bound := sessionListener + "-revision-cleanup"
	a := &routev3.RouteAction{ClusterSpecifier: &routev3.RouteAction_Cluster{Cluster: "ordinary"}}
	v := &routev3.VirtualHost{Routes: []*routev3.Route{{Action: &routev3.Route_Route{Route: a}}}}
	configs := []*routev3.RouteConfiguration{{VirtualHosts: []*routev3.VirtualHost{v}}}
	require.True(t, sessionClustersIsolated(configs))
	a.ClusterSpecifier = &routev3.RouteAction_Cluster{Cluster: bound}
	require.False(t, sessionClustersIsolated(configs))
	a.ClusterSpecifier = &routev3.RouteAction_ClusterHeader{ClusterHeader: "x-service"}
	require.False(t, sessionClustersIsolated(configs))
	weighted := &routev3.WeightedCluster{Clusters: []*routev3.WeightedCluster_ClusterWeight{{Name: bound}}}
	a.ClusterSpecifier = &routev3.RouteAction_WeightedClusters{WeightedClusters: weighted}
	require.False(t, sessionClustersIsolated(configs))
	weighted.Clusters[0].Name = "ordinary"
	require.True(t, sessionClustersIsolated(configs))
	a.RequestMirrorPolicies = []*routev3.RouteAction_RequestMirrorPolicy{{Cluster: bound}}
	require.False(t, sessionClustersIsolated(configs))
	a.RequestMirrorPolicies = nil
	v.RequestMirrorPolicies = []*routev3.RouteAction_RequestMirrorPolicy{{ClusterHeader: "mirror"}}
	require.False(t, sessionClustersIsolated(configs))
}

func TestSessionListenerReservation(t *testing.T) {
	s := &Server{}
	l := &listenerv3.Listener{Name: "ordinary", Address: sessionSocket("0.0.0.0", internalapi.MCPSessionListenerPort)}
	req := &egextension.PostTranslateModifyRequest{Listeners: []*listenerv3.Listener{l}}
	require.NoError(t, s.addMCPSessionResources(t.Context(), req))
	s.MCPSessionProfiles = controller.MCPSessionSources{}
	require.ErrorContains(t, s.addMCPSessionResources(t.Context(), req), "conflict")
	l.Address = sessionSocket("127.0.0.1", 8080)
	l.AdditionalAddresses = []*listenerv3.AdditionalAddress{{Address: sessionSocket("::", internalapi.MCPSessionListenerPort)}}
	require.ErrorContains(t, s.addMCPSessionResources(t.Context(), req), "conflict")
	l.AdditionalAddresses = nil
	require.NoError(t, s.addMCPSessionResources(t.Context(), req))
}

func TestInlineSessionClustersIsolated(t *testing.T) {
	a := &routev3.RouteAction{ClusterSpecifier: &routev3.RouteAction_ClusterHeader{ClusterHeader: "x-service"}}
	v := &routev3.VirtualHost{Routes: []*routev3.Route{{Action: &routev3.Route_Route{Route: a}}}}
	manager := &httpconnectionmanagerv3.HttpConnectionManager{RouteSpecifier: &httpconnectionmanagerv3.HttpConnectionManager_RouteConfig{RouteConfig: &routev3.RouteConfiguration{VirtualHosts: []*routev3.VirtualHost{v}}}}
	cfg, err := toAny(manager)
	require.NoError(t, err)
	filter := &listenerv3.Filter{Name: "alias", ConfigType: &listenerv3.Filter_TypedConfig{TypedConfig: cfg}}
	chain := &listenerv3.FilterChain{Filters: []*listenerv3.Filter{filter}}
	l := &listenerv3.Listener{FilterChains: []*listenerv3.FilterChain{nil, chain}}
	listeners := []*listenerv3.Listener{l}
	require.False(t, inlineSessionClustersIsolated(listeners))
	l.FilterChains, l.DefaultFilterChain = nil, chain
	require.False(t, inlineSessionClustersIsolated(listeners))
	a.ClusterSpecifier = &routev3.RouteAction_Cluster{Cluster: "ordinary"}
	require.NoError(t, cfg.MarshalFrom(manager))
	require.True(t, inlineSessionClustersIsolated(listeners))
	filter.Name, filter.ConfigType = wellknown.HTTPConnectionManager, nil
	require.False(t, inlineSessionClustersIsolated(listeners))
}

func TestBoundListenRoute(t *testing.T) {
	d := &controller.MCPSessionDestination{Route: "team/route", Backend: "backend", Path: "/mcp", ServerName: "example.org"}
	d.Binding.Revision = "revision"
	d.AllowListen = false
	require.Len(t, boundSessionRoutes(d, "call-cluster", false), 1)
	d.AllowListen = true
	cleanup := boundSessionRoutes(d, "cleanup-cluster", true)
	require.Len(t, cleanup, 1)
	require.Equal(t, "DELETE", cleanup[0].GetMatch().GetHeaders()[0].GetStringMatch().GetExact())
	require.Nil(t, cleanup[0].GetRoute().GetIdleTimeout())
	routes := boundSessionRoutes(d, "call-cluster", false)
	require.Len(t, routes, 2)
	require.Equal(t, "POST", routes[0].GetMatch().GetHeaders()[0].GetStringMatch().GetExact())
	require.Nil(t, routes[0].GetRoute().GetTimeout())
	require.Nil(t, routes[0].GetRoute().GetIdleTimeout())
	r := routes[1]
	require.NotNil(t, r.GetRoute().GetIdleTimeout())
	require.Zero(t, r.GetRoute().GetIdleTimeout().AsDuration())
	require.Equal(t, "call-cluster", r.GetRoute().GetCluster())
	require.Equal(t, "/mcp", r.GetRoute().GetPrefixRewrite())
	require.Nil(t, r.GetRoute().GetRetryPolicy())
	require.NotNil(t, r.GetRoute().GetTimeout())
	require.Zero(t, r.GetRoute().GetTimeout().AsDuration())
	headers := map[string]string{}
	for _, h := range r.GetMatch().GetHeaders() {
		headers[h.Name] = h.GetStringMatch().GetExact()
	}
	require.Equal(t, map[string]string{
		":method": "GET", ":path": "/", internalapi.MCPRouteHeader: d.Route, internalapi.MCPBackendHeader: d.Backend,
		internalapi.MCPSessionRevisionHeader: d.Binding.Revision, internalapi.MCPSessionPurposeHeader: internalapi.MCPSessionListen,
	}, headers)
	require.Contains(t, r.RequestHeadersToRemove, internalapi.MCPSessionPurposeHeader)
	require.NotContains(t, r.RequestHeadersToRemove, "authorization")
}
