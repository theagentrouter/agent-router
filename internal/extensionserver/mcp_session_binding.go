// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extensionserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	egextension "github.com/envoyproxy/gateway/proto/extension"
	clusterv3 "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	endpointv3 "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"
	listenerv3 "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	routev3 "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	luav3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/lua/v3"
	routerv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/router/v3"
	httpconnectionmanagerv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"
	tlsv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/tls/v3"
	matcherv3 "github.com/envoyproxy/go-control-plane/envoy/type/matcher/v3"
	"github.com/envoyproxy/go-control-plane/pkg/wellknown"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/envoyproxy/ai-gateway/internal/controller"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
)

const sessionListener = "aigateway-mcp-bound-session"

func (s *Server) addMCPSessionResources(ctx context.Context, req *egextension.PostTranslateModifyRequest) error {
	if s.MCPSessionProfiles == nil {
		return nil
	}
	// Reserve the socket even while withdrawing the last profile. An older
	// proxy snapshot can still dispatch to this port during that transition.
	for _, l := range req.Listeners {
		if l.GetName() == sessionListener || l.GetAddress().GetSocketAddress().GetPortValue() == internalapi.MCPSessionListenerPort {
			return errors.New("MCP session listener conflict")
		}
		for _, addr := range l.GetAdditionalAddresses() {
			if addr.GetAddress().GetSocketAddress().GetPortValue() == internalapi.MCPSessionListenerPort {
				return errors.New("MCP session additional listener address conflict")
			}
		}
	}
	keys := gatewaysInSnapshot(req.Routes)
	// Never export another Gateway's credentials into a shared snapshot.
	if len(keys) != 1 {
		return nil
	}
	destinations, err := s.MCPSessionProfiles.ResolveForTranslation(ctx, s.apiReader, keys[0])
	if err != nil {
		// Withdraw the listener, rather than NACKing a revocation and
		// continuing to serve the last accepted credential revision.
		s.log.Error(err, "Withdrawing unavailable MCP session listener")
		return nil
	}
	if len(destinations) == 0 {
		return nil
	}
	for _, c := range req.Clusters {
		if strings.HasPrefix(c.Name, sessionListener+"-") {
			return errors.New("MCP session cluster conflict")
		}
	}
	if !sessionClustersIsolated(req.Routes) || !inlineSessionClustersIsolated(req.Listeners) {
		return errors.New("another route can select an MCP session cluster")
	}
	var routes []*routev3.Route
	var clusters []*clusterv3.Cluster
	for i := range destinations {
		d := &destinations[i]
		for _, cleanup := range []bool{false, true} {
			purpose := internalapi.MCPSessionCall
			if cleanup {
				purpose = internalapi.MCPSessionCleanup
			}
			name := sessionListener + "-" + d.Binding.Revision + "-" + purpose
			c, buildErr := newSessionCluster(d, name, cleanup)
			if buildErr != nil {
				return buildErr
			}
			clusters = append(clusters, c)
			routes = append(routes, boundSessionRoutes(d, name, cleanup)...)
		}
	}
	routes = append(routes, &routev3.Route{
		Match:  &routev3.RouteMatch{PathSpecifier: &routev3.RouteMatch_Prefix{Prefix: "/"}},
		Action: &routev3.Route_DirectResponse{DirectResponse: &routev3.DirectResponseAction{Status: http.StatusServiceUnavailable}},
	})
	l, err := newSessionListener(routes)
	if err != nil {
		return err
	}
	req.Listeners = append(req.Listeners, l)
	req.Clusters = append(req.Clusters, clusters...)
	return nil
}

// Inspect inline HCM routes as well as RDS. The filter name may be an
// alias, so identify the extension by its type too.
func inlineSessionClustersIsolated(listeners []*listenerv3.Listener) bool {
	safe := func(chain *listenerv3.FilterChain) bool {
		for _, f := range chain.GetFilters() {
			var hcm httpconnectionmanagerv3.HttpConnectionManager
			cfg := f.GetTypedConfig()
			if !cfg.MessageIs(&hcm) && f.GetName() != wellknown.HTTPConnectionManager {
				continue
			}
			if cfg == nil || cfg.UnmarshalTo(&hcm) != nil || hcm.GetScopedRoutes() != nil {
				return false
			}
			if inline := hcm.GetRouteConfig(); inline != nil && !sessionClustersIsolated([]*routev3.RouteConfiguration{inline}) {
				return false
			}
		}
		return true
	}
	for _, l := range listeners {
		if !safe(l.GetDefaultFilterChain()) {
			return false
		}
		for _, chain := range l.GetFilterChains() {
			if !safe(chain) {
				return false
			}
		}
	}
	return true
}

// A route outside the private listener must not be able to borrow
// either mTLS identity via cluster_header, mirroring or a literal name.
func sessionClustersIsolated(configs []*routev3.RouteConfiguration) bool {
	reserved := func(name string) bool { return strings.HasPrefix(name, sessionListener+"-") }
	for _, cfg := range configs {
		for _, vh := range cfg.GetVirtualHosts() {
			for _, mirror := range vh.GetRequestMirrorPolicies() {
				if mirror.GetClusterHeader() != "" || reserved(mirror.GetCluster()) {
					return false
				}
			}
			for _, route := range vh.GetRoutes() {
				action := route.GetRoute()
				if action == nil {
					continue
				}
				switch c := action.GetClusterSpecifier().(type) {
				case *routev3.RouteAction_Cluster:
					if reserved(c.Cluster) {
						return false
					}
				case *routev3.RouteAction_WeightedClusters:
					for _, w := range c.WeightedClusters.GetClusters() {
						if w.GetClusterHeader() != "" || reserved(w.GetName()) {
							return false
						}
					}
				default:
					return false
				}
				for _, mirror := range action.GetRequestMirrorPolicies() {
					if mirror.GetClusterHeader() != "" || reserved(mirror.GetCluster()) {
						return false
					}
				}
			}
		}
	}
	return true
}

func sessionSocket(addr string, port uint32) *corev3.Address {
	return &corev3.Address{Address: &corev3.Address_SocketAddress{SocketAddress: &corev3.SocketAddress{
		Address: addr, PortSpecifier: &corev3.SocketAddress_PortValue{PortValue: port},
	}}}
}

func sessionExact(value string) *matcherv3.StringMatcher {
	return &matcherv3.StringMatcher{MatchPattern: &matcherv3.StringMatcher_Exact{Exact: value}}
}

// Use a dedicated STATIC cluster per revision and purpose. No EDS alias,
// credential lookup, dynamic cluster header or name-only fallback is used.
func newSessionCluster(d *controller.MCPSessionDestination, name string, cleanup bool) (*clusterv3.Cluster, error) {
	inline := func(v []byte) *corev3.DataSource {
		return &corev3.DataSource{Specifier: &corev3.DataSource_InlineBytes{InlineBytes: v}}
	}
	ca, cert, key := d.TLSMaterial(cleanup)
	tls, err := toAny(&tlsv3.UpstreamTlsContext{
		Sni: d.ServerName,
		CommonTlsContext: &tlsv3.CommonTlsContext{
			TlsCertificates: []*tlsv3.TlsCertificate{{CertificateChain: inline(cert), PrivateKey: inline(key)}},
			ValidationContextType: &tlsv3.CommonTlsContext_ValidationContext{ValidationContext: &tlsv3.CertificateValidationContext{
				TrustedCa: inline(ca), VerifyCertificateSpki: []string{d.ServerSPKI}, MatchTypedSubjectAltNames: []*tlsv3.SubjectAltNameMatcher{{
					SanType: tlsv3.SubjectAltNameMatcher_DNS, Matcher: sessionExact(d.ServerName),
				}},
			}},
		},
	})
	if err != nil {
		return nil, err
	}
	addr := sessionSocket(d.Endpoint.Addr().String(), uint32(d.Endpoint.Port()))
	ep := &endpointv3.LbEndpoint{HostIdentifier: &endpointv3.LbEndpoint_Endpoint{Endpoint: &endpointv3.Endpoint{Address: addr}}}
	return &clusterv3.Cluster{
		Name: name, ConnectTimeout: durationpb.New(2 * time.Second),
		ClusterDiscoveryType: &clusterv3.Cluster_Type{Type: clusterv3.Cluster_STATIC},
		TransportSocket:      &corev3.TransportSocket{Name: "envoy.transport_sockets.tls", ConfigType: &corev3.TransportSocket_TypedConfig{TypedConfig: tls}},
		LoadAssignment:       &endpointv3.ClusterLoadAssignment{ClusterName: name, Endpoints: []*endpointv3.LocalityLbEndpoints{{LbEndpoints: []*endpointv3.LbEndpoint{ep}}}},
	}, nil
}

// A stream uses the call cluster and its TLS identity, never the cleanup
// credentials. The proxy enforces the lease deadline on the open GET.
func boundSessionRoutes(d *controller.MCPSessionDestination, cluster string, cleanup bool) []*routev3.Route {
	if cleanup {
		return []*routev3.Route{boundSessionRoute(d, cluster, internalapi.MCPSessionCleanup, http.MethodDelete)}
	}
	call := boundSessionRoute(d, cluster, internalapi.MCPSessionCall, http.MethodPost)
	if !d.AllowListen {
		return []*routev3.Route{call}
	}
	r := boundSessionRoute(d, cluster, internalapi.MCPSessionListen, http.MethodGet)
	r.Name = sessionListener + "-" + d.Binding.Revision + "-" + internalapi.MCPSessionListen
	r.GetRoute().Timeout = durationpb.New(0)
	r.GetRoute().IdleTimeout = durationpb.New(0)
	return []*routev3.Route{call, r}
}

func boundSessionRoute(d *controller.MCPSessionDestination, cluster, purpose, method string) *routev3.Route {
	match := func(k, v string) *routev3.HeaderMatcher {
		return &routev3.HeaderMatcher{Name: k, HeaderMatchSpecifier: &routev3.HeaderMatcher_StringMatch{StringMatch: sessionExact(v)}}
	}
	remove := []string{
		internalapi.MCPRouteHeader, internalapi.MCPBackendHeader, internalapi.MCPSessionRevisionHeader, internalapi.MCPSessionPurposeHeader,
		"x-envoy-retry-on", "x-envoy-retry-grpc-on", "x-envoy-max-retries", "x-envoy-hedge-on-per-try-timeout",
	}
	if method == http.MethodDelete {
		remove = append(remove, "authorization", "cookie", "proxy-authorization")
	}
	return &routev3.Route{
		Name: cluster,
		Match: &routev3.RouteMatch{
			PathSpecifier: &routev3.RouteMatch_Path{Path: "/"},
			Headers: []*routev3.HeaderMatcher{
				match(":method", method), match(":path", "/"),
				match(internalapi.MCPRouteHeader, d.Route), match(internalapi.MCPBackendHeader, d.Backend),
				match(internalapi.MCPSessionRevisionHeader, d.Binding.Revision), match(internalapi.MCPSessionPurposeHeader, purpose),
			},
		},
		Action: &routev3.Route_Route{Route: &routev3.RouteAction{
			ClusterSpecifier:     &routev3.RouteAction_Cluster{Cluster: cluster},
			HostRewriteSpecifier: &routev3.RouteAction_HostRewriteLiteral{HostRewriteLiteral: d.ServerName},
			PrefixRewrite:        d.Path, RetryPolicy: nil,
		}},
		RequestHeadersToRemove: remove,
	}
}

func newSessionListener(routes []*routev3.Route) (*listenerv3.Listener, error) {
	// HeaderMatcher can accept the first of several matching values. Reject
	// ambiguous requests on this private listener before the router runs.
	code := fmt.Sprintf(`function envoy_on_request(handle)
  local headers = handle:headers()
  for _, key in ipairs({%q, %q, %q, %q}) do
    if headers:getNumValues(key) ~= 1 then
      handle:respond({[":status"] = "503"}, "")
      return
    end
  end
end`, internalapi.MCPRouteHeader, internalapi.MCPBackendHeader, internalapi.MCPSessionRevisionHeader, internalapi.MCPSessionPurposeHeader)
	guard, err := toAny(&luav3.Lua{DefaultSourceCode: &corev3.DataSource{Specifier: &corev3.DataSource_InlineString{InlineString: code}}})
	if err != nil {
		return nil, err
	}
	router, err := toAny(&routerv3.Router{SuppressEnvoyHeaders: true})
	if err != nil {
		return nil, err
	}
	manager, err := toAny(&httpconnectionmanagerv3.HttpConnectionManager{
		StatPrefix: sessionListener,
		RouteSpecifier: &httpconnectionmanagerv3.HttpConnectionManager_RouteConfig{RouteConfig: &routev3.RouteConfiguration{
			Name: sessionListener, VirtualHosts: []*routev3.VirtualHost{{Name: sessionListener, Domains: []string{"*"}, Routes: routes}},
		}},
		HttpFilters: []*httpconnectionmanagerv3.HttpFilter{
			{Name: wellknown.Lua, ConfigType: &httpconnectionmanagerv3.HttpFilter_TypedConfig{TypedConfig: guard}},
			{Name: wellknown.Router, ConfigType: &httpconnectionmanagerv3.HttpFilter_TypedConfig{TypedConfig: router}},
		},
	})
	if err != nil {
		return nil, err
	}
	return &listenerv3.Listener{
		Name:    sessionListener,
		Address: sessionSocket("127.0.0.1", internalapi.MCPSessionListenerPort),
		FilterChains: []*listenerv3.FilterChain{{Filters: []*listenerv3.Filter{{
			Name: wellknown.HTTPConnectionManager, ConfigType: &listenerv3.Filter_TypedConfig{TypedConfig: manager},
		}}}},
	}, nil
}
