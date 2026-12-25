// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extensionserver

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"time"

	clusterv3 "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	http11proxyv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/http_11_proxy/v3"
	"sigs.k8s.io/controller-runtime/pkg/client"

	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
)

const (
	// http11ProxyTransportSocketName is the Envoy transport socket that tunnels an upstream
	// connection through an HTTP/1.1 CONNECT forward proxy.
	http11ProxyTransportSocketName = "envoy.transport_sockets.http_11_proxy"

	// gatewayConfigAnnotationKey mirrors controller.GatewayConfigAnnotationKey. It is redefined
	// here to avoid importing the controller package from the extension server. Keep in sync.
	gatewayConfigAnnotationKey = "aigateway.envoyproxy.io/gateway-config"

	// forwardProxyLookupTimeout bounds the DNS lookup of a forward proxy hostname, so that a slow
	// resolver cannot stall the Envoy Gateway extension hook.
	forwardProxyLookupTimeout = 5 * time.Second
)

// lookupNetIPFunc looks up the IP addresses of a host, as [net.Resolver.LookupNetIP] does.
type lookupNetIPFunc func(ctx context.Context, network, host string) ([]netip.Addr, error)

type forwardProxy struct {
	// addr is the "host:port" of the proxy.
	addr string
	// gateway is the Gateway the proxy is configured for.
	gateway client.ObjectKey
	// gatewayConfig is the GatewayConfig of the gateway, which configures the proxy.
	gatewayConfig client.ObjectKey
}

// maybeWrapClusterInForwardProxy wraps the upstream transport socket(s) of an AI Gateway cluster
// in Envoy's http_11_proxy transport socket when the owning Gateway's GatewayConfig configures a
// forward proxy. This routes upstream egress through an HTTP CONNECT proxy while preserving the
// original (TLS) transport nested inside the wrapper.
//
// It is a no-op when no forward proxy is configured for the route's Gateway(s) in the snapshot.
func (s *Server) maybeWrapClusterInForwardProxy(ctx context.Context, cluster *clusterv3.Cluster, route *aigv1b1.AIGatewayRoute, snapshotGateways []client.ObjectKey, proxyHosts forwardProxyHosts) error {
	proxy, err := s.resolveForwardProxy(ctx, route, snapshotGateways)
	if err != nil {
		return err
	}
	if proxy == nil {
		return nil
	}
	proxyAddress, err := s.forwardProxyAddress(ctx, proxy, proxyHosts)
	if err != nil {
		return err
	}
	return wrapClusterInForwardProxy(cluster, proxyAddress)
}

// resolveForwardProxy returns the forward proxy of a per-rule cluster of the route: the
// one configured by the route's parent Gateways that own the xDS snapshot, or nil if none is configured.
// The route's other parent Gateways are translated into other snapshots, for other Envoys, so their
// proxies do not apply here.
//
// Under mergeGateways a snapshot has several Gateways sharing the route's clusters, so several of
// them can be the route's parents; see forwardProxyForGateways.
func (s *Server) resolveForwardProxy(ctx context.Context, route *aigv1b1.AIGatewayRoute, snapshotGateways []client.ObjectKey) (*forwardProxy, error) {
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
	return s.forwardProxyForGateways(ctx, parents)
}

// forwardProxyForSnapshot returns the forward proxy of the Envoy Gateway MergeBackends
// clusters of the xDS snapshot owned by snapshotGateways: the one configured by its Gateway, or nil if
// none is configured.
//
// MergeBackends cannot be combined with mergeGateways, so the snapshot has a single Gateway, and every
// AIGatewayRoute on its merged clusters has it as a parent: this is the proxy resolveForwardProxy
// gives the routes. Several Gateways are not expected and log an error.
func (s *Server) forwardProxyForSnapshot(ctx context.Context, snapshotGateways []client.ObjectKey) (*forwardProxy, error) {
	// This relies on an Envoy Gateway restriction, so it is logged rather than assumed silently: if
	// Envoy Gateway ever allows both, one Gateway's proxy would apply to the others' routes too.
	if len(snapshotGateways) > 1 {
		s.log.Error(nil, "unexpected xDS snapshot of several Gateways with merged backend clusters",
			"gateways", snapshotGateways)
	}
	return s.forwardProxyForGateways(ctx, snapshotGateways)
}

// forwardProxyForGateways returns the forward proxy configured by the GatewayConfigs of
// the Gateways sharing a cluster, or nil if none is configured.
//
// If they configure different proxies, there is no right one for the cluster: the first one found, in
// the order of gateways, is used and the conflict is logged.
func (s *Server) forwardProxyForGateways(ctx context.Context, gateways []client.ObjectKey) (*forwardProxy, error) {
	var resolved *forwardProxy
	for _, gateway := range gateways {
		proxy, err := s.forwardProxyForGateway(ctx, gateway)
		if err != nil {
			return nil, err
		}
		if proxy == nil {
			continue
		}
		if resolved == nil {
			resolved = proxy
		} else if resolved.addr != proxy.addr {
			s.log.Info("Gateways sharing a cluster configure different forward proxies; using the first",
				"gateways", gateways, "using", resolved.addr, "ignored", proxy.addr)
		}
	}
	return resolved, nil
}

// forwardProxyForGateway returns the forward proxy configured by the GatewayConfig referenced
// by the given Gateway's "aigateway.envoyproxy.io/gateway-config" annotation. It returns nil when
// the Gateway, its annotation, the GatewayConfig, or the forwardProxy address are absent.
func (s *Server) forwardProxyForGateway(ctx context.Context, gateway client.ObjectKey) (*forwardProxy, error) {
	gatewayConfig, err := s.gatewayConfigForGateway(ctx, gateway.Name, gateway.Namespace)
	if err != nil {
		return nil, err
	}
	if gatewayConfig == nil || gatewayConfig.Spec.ForwardProxy == nil || gatewayConfig.Spec.ForwardProxy.Address == "" {
		return nil, nil
	}
	return &forwardProxy{
		addr:          gatewayConfig.Spec.ForwardProxy.Address,
		gateway:       gateway,
		gatewayConfig: client.ObjectKeyFromObject(gatewayConfig),
	}, nil
}

// forwardProxyAddress returns the Envoy Address of a forward proxy, with a hostname
// resolved to an IP address.
//
// Envoy's http_11_proxy transport socket takes its proxy address as an IP literal: it does not
// resolve a hostname and rejects the whole cluster with "malformed IP address". The hostname is
// therefore resolved here, once per translation (see forwardProxyHosts). Envoy keeps the
// address until the next translation, so it does not follow a DNS change in between. An IP
// address is used as is.
//
// TODO: once Envoy resolves a hostname in the http_11_proxy proxy address
// (https://github.com/envoyproxy/envoy/issues/49027), stop resolving it here and pass the
// hostname to Envoy as is.
func (s *Server) forwardProxyAddress(ctx context.Context, proxy *forwardProxy, proxyHosts forwardProxyHosts) (_ *corev3.Address, err error) {
	defer func() {
		if err != nil {
			s.log.Error(err, "cannot use the configured forward proxy; failing the translation of the xDS snapshot",
				"gateway", proxy.gateway.String(), "gatewayConfig", proxy.gatewayConfig.String())
		}
	}()
	address, err := parseForwardProxyAddress(proxy.addr)
	if err != nil {
		return nil, fmt.Errorf("invalid forward proxy address %q: %w", proxy.addr, err)
	}
	socketAddress := address.GetSocketAddress()
	host := socketAddress.Address
	if net.ParseIP(host) != nil {
		return address, nil
	}
	ip, err := proxyHosts.resolve(ctx, s.lookupNetIP, host)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve forward proxy host %q: %w", host, err)
	}
	s.log.V(1).Info("resolved forward proxy host", "host", host, "address", ip)
	socketAddress.Address = ip
	return address, nil
}

// forwardProxyHosts holds the forward proxy hostnames resolved in one translation, with their
// address or the error resolving them, so that each is resolved once.
//
// The clusters of a translation are modified one by one, and many can share a proxy. Resolving its
// hostname for each would grow the translation time and the DNS queries with the cluster count, as the
// Go resolver does not cache, and could give the clusters different addresses if the DNS records change
// meanwhile. A forwardProxyHosts is created for each translation, so a DNS change still takes effect at
// the next one.
type forwardProxyHosts map[string]forwardProxyHost

type forwardProxyHost struct {
	ip  string
	err error
}

func (h forwardProxyHosts) resolve(ctx context.Context, lookup lookupNetIPFunc, host string) (string, error) {
	if resolved, ok := h[host]; ok {
		return resolved.ip, resolved.err
	}
	ip, err := resolveForwardProxyHost(ctx, lookup, host)
	// A nil map is valid but caches nothing; a translation must pass a non-nil one.
	if h != nil {
		h[host] = forwardProxyHost{ip: ip, err: err}
	}
	return ip, err
}

// resolveForwardProxyHost resolves a forward proxy hostname to one IP address.
func resolveForwardProxyHost(ctx context.Context, lookup lookupNetIPFunc, host string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, forwardProxyLookupTimeout)
	defer cancel()
	addrs, err := lookup(ctx, "ip", host)
	if err != nil {
		return "", err
	}
	if len(addrs) == 0 {
		return "", fmt.Errorf("no IP addresses found")
	}
	return pickForwardProxyAddr(addrs).String(), nil
}

// pickForwardProxyAddr picks the address Envoy is given for a proxy hostname.
//
// http_11_proxy takes a single proxy address, so one is picked. It must be the same one on every
// translation: a resolver commonly rotates the order of the addresses, and picking the first would
// change the clusters on each translation, making Envoy update them for no reason.
//
// addrs must not be empty.
func pickForwardProxyAddr(addrs []netip.Addr) netip.Addr {
	return slices.MinFunc(addrs, func(a, b netip.Addr) int {
		return a.Unmap().Compare(b.Unmap())
	}).Unmap()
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

// wrapClusterInForwardProxy wraps every transport socket on the cluster (both the singular
// TransportSocket and each TransportSocketMatches entry) in an http_11_proxy transport socket
// pointing at proxyAddress. The operation is idempotent: sockets already wrapped are left as-is.
//
// Envoy Gateway attaches upstream TLS to AI Gateway clusters via TransportSocketMatches (one per
// backend), and only uses the singular TransportSocket for the proxy-protocol / dynamic-resolver
// cases, so both must be handled. If the cluster has no transport socket at all, a wrapper with a
// nil inner socket (plaintext) is set so egress still tunnels through the proxy.
func wrapClusterInForwardProxy(cluster *clusterv3.Cluster, proxyAddress *corev3.Address) error {
	wrapped := false
	if cluster.TransportSocket != nil {
		ts, err := wrapTransportSocket(cluster.TransportSocket, proxyAddress)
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
		ts, err := wrapTransportSocket(match.TransportSocket, proxyAddress)
		if err != nil {
			return err
		}
		match.TransportSocket = ts
		wrapped = true
	}
	if !wrapped {
		// No existing transport socket: wrap a nil (plaintext) inner so egress still tunnels.
		ts, err := wrapTransportSocket(nil, proxyAddress)
		if err != nil {
			return err
		}
		cluster.TransportSocket = ts
	}
	return nil
}

// wrapTransportSocket nests inner inside an http_11_proxy transport socket. If inner is already an
// http_11_proxy socket it is returned unchanged (idempotent). A nil inner defaults to raw_buffer.
func wrapTransportSocket(inner *corev3.TransportSocket, proxyAddress *corev3.Address) (*corev3.TransportSocket, error) {
	if inner != nil && inner.Name == http11ProxyTransportSocketName {
		return inner, nil
	}
	anyProxy, err := toAny(&http11proxyv3.Http11ProxyUpstreamTransport{
		TransportSocket:     inner,
		DefaultProxyAddress: proxyAddress,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to marshal http_11_proxy transport socket: %w", err)
	}
	return &corev3.TransportSocket{
		Name:       http11ProxyTransportSocketName,
		ConfigType: &corev3.TransportSocket_TypedConfig{TypedConfig: anyProxy},
	}, nil
}
