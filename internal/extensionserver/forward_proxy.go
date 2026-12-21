// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extensionserver

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strconv"

	clusterv3 "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	endpointv3 "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"
	http11proxyv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/http_11_proxy/v3"
	"google.golang.org/protobuf/types/known/anypb"
	"sigs.k8s.io/controller-runtime/pkg/client"

	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
	"github.com/envoyproxy/ai-gateway/internal/forwardproxy"
)

const (
	// http11ProxyTransportSocketName is the Envoy transport socket that tunnels an upstream
	// connection through an HTTP/1.1 CONNECT forward proxy.
	http11ProxyTransportSocketName = "envoy.transport_sockets.http_11_proxy"

	// http11ProxyAddressMetadataKey is the typed filter metadata key Envoy's http_11_proxy
	// transport socket reads the per-endpoint proxy address from. An endpoint carrying the key
	// connects through that proxy; without it, and without a default proxy address on the
	// wrapper, the endpoint connects directly.
	http11ProxyAddressMetadataKey = "envoy.http11_proxy_transport_socket.proxy_address"

	// gatewayConfigAnnotationKey mirrors controller.GatewayConfigAnnotationKey. It is redefined
	// here to avoid importing the controller package from the extension server. Keep in sync.
	gatewayConfigAnnotationKey = "aigateway.envoyproxy.io/gateway-config"
)

// maybeWrapClusterInForwardProxy wraps the upstream transport socket(s) of an AI Gateway cluster
// in Envoy's http_11_proxy transport socket when the owning Gateway's GatewayConfig configures a
// forward proxy. This routes upstream egress through an HTTP CONNECT proxy while preserving the
// original (TLS) transport nested inside the wrapper. Endpoints matching the forwardProxy.noProxy
// list are left to connect directly.
//
// It is a no-op when no forward proxy is configured for the route's Gateway(s) in the snapshot.
func (s *Server) maybeWrapClusterInForwardProxy(ctx context.Context, cluster *clusterv3.Cluster, route *aigv1b1.AIGatewayRoute, snapshotGateways []client.ObjectKey) error {
	forwardProxy, err := s.resolveForwardProxyConfig(ctx, route, snapshotGateways)
	if err != nil || forwardProxy == nil {
		return err
	}
	return s.applyForwardProxy(cluster, forwardProxy)
}

func (s *Server) applyForwardProxy(cluster *clusterv3.Cluster, forwardProxy *aigv1b1.GatewayConfigForwardProxy) error {
	proxyAddress, err := parseForwardProxyAddress(forwardProxy.Address)
	if err != nil {
		return fmt.Errorf("invalid forward proxy address %q for cluster %s: %w", forwardProxy.Address, cluster.Name, err)
	}
	var noProxy *forwardproxy.Matcher
	if len(forwardProxy.NoProxy) > 0 {
		var invalid []string
		noProxy, invalid = forwardproxy.ParseNoProxy(forwardProxy.NoProxy)
		if len(invalid) > 0 {
			s.log.V(1).Info("ignoring invalid forwardProxy.noProxy entries",
				"cluster", cluster.Name, "entries", invalid)
		}
	}
	return wrapClusterInForwardProxy(cluster, proxyAddress, noProxy)
}

// resolveForwardProxyConfig returns the forward proxy configuration of a per-rule cluster of the route: the
// one configured by the route's parent Gateways that own the xDS snapshot, or nil if none is configured.
// The route's other parent Gateways are translated into other snapshots, for other Envoys, so their
// proxies do not apply here.
//
// Under mergeGateways a snapshot has several Gateways sharing the route's clusters, so several of
// them can be the route's parents; see forwardProxyConfigForGateways.
func (s *Server) resolveForwardProxyConfig(ctx context.Context, route *aigv1b1.AIGatewayRoute, snapshotGateways []client.ObjectKey) (*aigv1b1.GatewayConfigForwardProxy, error) {
	var parents []client.ObjectKey
	for i := range route.Spec.ParentRefs {
		parentRef := &route.Spec.ParentRefs[i]
		// AIGatewayRoute parent refs are Gateways; skip anything explicitly typed otherwise.
		if parentRef.Kind != nil && *parentRef.Kind != "Gateway" {
			continue
		}
		gateway := client.ObjectKey{Namespace: route.Namespace, Name: string(parentRef.Name)}
		if parentRef.Namespace != nil {
			gateway.Namespace = string(*parentRef.Namespace)
		}
		if slices.Contains(snapshotGateways, gateway) {
			parents = append(parents, gateway)
		}
	}
	return s.forwardProxyConfigForGateways(ctx, parents)
}

// forwardProxyConfigForSnapshot returns the forward proxy configuration of the Envoy Gateway MergeBackends
// clusters of the xDS snapshot owned by snapshotGateways: the one configured by its Gateway, or nil if
// none is configured.
//
// MergeBackends cannot be combined with mergeGateways, so the snapshot has a single Gateway, and every
// AIGatewayRoute on its merged clusters has it as a parent: this is the proxy resolveForwardProxyConfig
// gives the routes. Several Gateways are not expected and log an error.
func (s *Server) forwardProxyConfigForSnapshot(ctx context.Context, snapshotGateways []client.ObjectKey) (*aigv1b1.GatewayConfigForwardProxy, error) {
	// This relies on an Envoy Gateway restriction, so it is logged rather than assumed silently: if
	// Envoy Gateway ever allows both, one Gateway's proxy would apply to the others' routes too.
	if len(snapshotGateways) > 1 {
		s.log.Error(nil, "unexpected xDS snapshot of several Gateways with merged backend clusters",
			"gateways", snapshotGateways)
	}
	return s.forwardProxyConfigForGateways(ctx, snapshotGateways)
}

// forwardProxyConfigForGateways returns the forward proxy configuration from the GatewayConfigs of
// the Gateways sharing a cluster, or nil if none is configured.
//
// If they configure different proxies, there is no right one for the cluster: the first one found, in
// the order of gateways, is used and the conflict is logged.
func (s *Server) forwardProxyConfigForGateways(ctx context.Context, gateways []client.ObjectKey) (*aigv1b1.GatewayConfigForwardProxy, error) {
	var resolved *aigv1b1.GatewayConfigForwardProxy
	for _, gateway := range gateways {
		forwardProxy, err := s.forwardProxyConfigForGateway(ctx, gateway.Name, gateway.Namespace)
		if err != nil {
			return nil, err
		}
		if forwardProxy == nil {
			continue
		}
		if resolved == nil {
			resolved = forwardProxy
		} else if resolved.Address != forwardProxy.Address || !slices.Equal(canonicalList(resolved.NoProxy), canonicalList(forwardProxy.NoProxy)) {
			s.log.Info("Gateways sharing a cluster configure different forward proxies; using the first",
				"gateways", gateways,
				"using", resolved.Address, "usingNoProxy", resolved.NoProxy,
				"ignored", forwardProxy.Address, "ignoredNoProxy", forwardProxy.NoProxy)
		}
	}
	return resolved, nil
}

// canonicalList returns a sorted copy of entries so semantically equal, differently ordered
// lists compare equal. noProxy entries match independently of order.
func canonicalList(entries []string) []string {
	sorted := slices.Clone(entries)
	slices.Sort(sorted)
	return sorted
}

// forwardProxyConfigForGateway returns the forward proxy configuration from the GatewayConfig
// referenced by the given Gateway's "aigateway.envoyproxy.io/gateway-config" annotation. It
// returns nil when the Gateway, its annotation, the GatewayConfig, or the forwardProxy field
// are absent.
//
// The returned configuration aliases the fetched GatewayConfig and must be treated as read-only.
func (s *Server) forwardProxyConfigForGateway(ctx context.Context, gatewayName, gatewayNamespace string) (*aigv1b1.GatewayConfigForwardProxy, error) {
	gatewayConfig, err := s.gatewayConfigForGateway(ctx, gatewayName, gatewayNamespace)
	if err != nil || gatewayConfig == nil {
		return nil, err
	}
	return gatewayConfig.Spec.ForwardProxy, nil
}

// parseForwardProxyAddress parses a "host:port" proxy address into an Envoy Address. Unlike
// parseHostPort, the port is mandatory: a forward proxy has no meaningful default port.
func parseForwardProxyAddress(addr string) (*corev3.Address, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("expected host:port: %w", err)
	}
	if host == "" {
		return nil, fmt.Errorf("host must not be empty")
	}
	// Parse as uint16 so out-of-range ports (> 65535) are rejected here rather than by Envoy.
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil {
		return nil, fmt.Errorf("invalid port %q: %w", portStr, err)
	}
	if port == 0 {
		return nil, fmt.Errorf("port must be non-zero")
	}
	return &corev3.Address{
		Address: &corev3.Address_SocketAddress{
			SocketAddress: &corev3.SocketAddress{
				Address:       host,
				Protocol:      corev3.SocketAddress_TCP,
				PortSpecifier: &corev3.SocketAddress_PortValue{PortValue: uint32(port)},
			},
		},
	}, nil
}

func bypassesEndpoint(m *forwardproxy.Matcher, ep *endpointv3.LbEndpoint) bool {
	return m.Matches(ep.GetEndpoint().GetAddress().GetSocketAddress().GetAddress(), endpointUpstreamHost(ep))
}

// Only mixed clusters need per-endpoint proxy metadata. Without a default proxy address,
// Envoy connects directly to endpoints without that metadata.
func wrapClusterInForwardProxy(cluster *clusterv3.Cluster, proxyAddress *corev3.Address, noProxy *forwardproxy.Matcher) error {
	if noProxy == nil {
		return wrapClusterTransportSockets(cluster, proxyAddress)
	}
	if noProxy.BypassAll {
		// "*" bypasses everything: leave the cluster's egress untouched.
		return nil
	}
	endpoints := clusterEndpoints(cluster)
	if len(endpoints) == 0 {
		// EDS-managed clusters deliver endpoints out of band, and a cluster with no endpoints
		// yet has nothing to match: proxy everything, so the exclusions fail closed.
		return wrapClusterTransportSockets(cluster, proxyAddress)
	}
	var proxied []*endpointv3.LbEndpoint
	for _, ep := range endpoints {
		if !bypassesEndpoint(noProxy, ep) {
			proxied = append(proxied, ep)
		}
	}
	if len(proxied) == len(endpoints) {
		return wrapClusterTransportSockets(cluster, proxyAddress)
	}
	if len(proxied) == 0 {
		return nil
	}
	// Envoy dials the backend directly if it cannot parse the proxy in endpoint metadata.
	// Keep unresolved hostnames on the existing default-address path (see #3253).
	if net.ParseIP(proxyAddress.GetSocketAddress().GetAddress()) == nil {
		return wrapClusterTransportSockets(cluster, proxyAddress)
	}
	for _, ep := range proxied {
		if err := stampEndpointProxyAddress(ep, proxyAddress); err != nil {
			return err
		}
	}
	return wrapClusterTransportSockets(cluster, nil)
}

// clusterEndpoints returns the cluster's inlined load assignment endpoints, or nil when the
// cluster's endpoints are not inlined (e.g. EDS-managed clusters).
func clusterEndpoints(cluster *clusterv3.Cluster) []*endpointv3.LbEndpoint {
	var endpoints []*endpointv3.LbEndpoint
	for _, locality := range cluster.GetLoadAssignment().GetEndpoints() {
		endpoints = append(endpoints, locality.GetLbEndpoints()...)
	}
	return endpoints
}

// stampEndpointProxyAddress records the proxy address in the endpoint's typed filter metadata,
// where Envoy's http_11_proxy transport socket picks it up when connecting through the proxy.
func stampEndpointProxyAddress(lbEndpoint *endpointv3.LbEndpoint, proxyAddress *corev3.Address) error {
	anyAddress, err := toAny(proxyAddress)
	if err != nil {
		return fmt.Errorf("failed to marshal proxy address metadata: %w", err)
	}
	if lbEndpoint.Metadata == nil {
		lbEndpoint.Metadata = &corev3.Metadata{}
	}
	if lbEndpoint.Metadata.TypedFilterMetadata == nil {
		lbEndpoint.Metadata.TypedFilterMetadata = make(map[string]*anypb.Any)
	}
	lbEndpoint.Metadata.TypedFilterMetadata[http11ProxyAddressMetadataKey] = anyAddress
	return nil
}

// wrapClusterTransportSockets wraps every transport socket on the cluster (both the singular
// TransportSocket and each TransportSocketMatches entry) in an http_11_proxy transport socket
// with the given default proxy address, which may be nil when per-endpoint metadata carries the
// proxy address instead. The operation is idempotent: sockets already wrapped are left as-is.
//
// Envoy Gateway attaches upstream TLS to AI Gateway clusters via TransportSocketMatches (one per
// backend), and only uses the singular TransportSocket for the proxy-protocol / dynamic-resolver
// cases, so both must be handled. If the cluster has no transport socket at all, a wrapper with a
// nil inner socket (plaintext) is set so egress still tunnels through the proxy.
func wrapClusterTransportSockets(cluster *clusterv3.Cluster, defaultProxyAddress *corev3.Address) error {
	wrapped := false
	if cluster.TransportSocket != nil {
		ts, err := wrapTransportSocket(cluster.TransportSocket, defaultProxyAddress)
		if err != nil {
			return err
		}
		cluster.TransportSocket = ts
		wrapped = true
	}
	for i := range cluster.TransportSocketMatches {
		match := cluster.TransportSocketMatches[i]
		if match.TransportSocket == nil {
			continue
		}
		ts, err := wrapTransportSocket(match.TransportSocket, defaultProxyAddress)
		if err != nil {
			return err
		}
		match.TransportSocket = ts
		wrapped = true
	}
	if !wrapped {
		// No existing transport socket: wrap a nil (plaintext) inner so egress still tunnels.
		ts, err := wrapTransportSocket(nil, defaultProxyAddress)
		if err != nil {
			return err
		}
		cluster.TransportSocket = ts
	}
	return nil
}

// wrapTransportSocket nests inner inside an http_11_proxy transport socket. If inner is already an
// http_11_proxy socket it is returned unchanged (idempotent). A nil inner defaults to raw_buffer.
//
// Envoy Gateway rebuilds clusters from its IR on every translation, so a cluster is expected to
// arrive here unwrapped; the idempotency guard only keeps an accidental re-wrap from nesting
// wrappers, and it does not rewrite an existing wrapper's default proxy address.
func wrapTransportSocket(inner *corev3.TransportSocket, defaultProxyAddress *corev3.Address) (*corev3.TransportSocket, error) {
	if inner != nil && inner.Name == http11ProxyTransportSocketName {
		return inner, nil
	}
	anyProxy, err := toAny(&http11proxyv3.Http11ProxyUpstreamTransport{
		TransportSocket:     inner,
		DefaultProxyAddress: defaultProxyAddress,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to marshal http_11_proxy transport socket: %w", err)
	}
	return &corev3.TransportSocket{
		Name:       http11ProxyTransportSocketName,
		ConfigType: &corev3.TransportSocket_TypedConfig{TypedConfig: anyProxy},
	}, nil
}
