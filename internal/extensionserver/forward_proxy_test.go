// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extensionserver

import (
	"context"
	"errors"
	"testing"

	egextension "github.com/envoyproxy/gateway/proto/extension"
	clusterv3 "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	endpointv3 "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"
	routev3 "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	http11proxyv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/http_11_proxy/v3"
	tlsv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/tls/v3"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
	"github.com/envoyproxy/ai-gateway/internal/controller"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
)

const tlsTransportSocketName = "envoy.transport_sockets.tls"

// tlsTransportSocket builds a TLS transport socket carrying the given SNI, as Envoy Gateway would
// attach to an AI Gateway upstream cluster.
func tlsTransportSocket(t *testing.T, sni string) *corev3.TransportSocket {
	return &corev3.TransportSocket{
		Name:       tlsTransportSocketName,
		ConfigType: &corev3.TransportSocket_TypedConfig{TypedConfig: mustToAny(t, &tlsv3.UpstreamTlsContext{Sni: sni})},
	}
}

// unwrapHTTP11Proxy asserts ts is an http_11_proxy transport socket and returns its config.
func unwrapHTTP11Proxy(t *testing.T, ts *corev3.TransportSocket) *http11proxyv3.Http11ProxyUpstreamTransport {
	t.Helper()
	require.NotNil(t, ts)
	require.Equal(t, http11ProxyTransportSocketName, ts.Name)
	h := &http11proxyv3.Http11ProxyUpstreamTransport{}
	require.NoError(t, ts.GetTypedConfig().UnmarshalTo(h))
	return h
}

// requireProxyAddress asserts the wrapper's default proxy address matches host and port.
func requireProxyAddress(t *testing.T, h *http11proxyv3.Http11ProxyUpstreamTransport, host string, port uint32) {
	t.Helper()
	sa := h.GetDefaultProxyAddress().GetSocketAddress()
	require.NotNil(t, sa)
	require.Equal(t, host, sa.GetAddress())
	require.Equal(t, port, sa.GetPortValue())
}

// newServerWithForwardProxy seeds a fake client with an AIGatewayRoute whose parent Gateway
// references a GatewayConfig. The GatewayConfig configures forwardProxy only when proxyAddr != "".
func newServerWithForwardProxy(t *testing.T, proxyAddr string) *Server {
	t.Helper()
	c := newFakeClient()
	require.NoError(t, c.Create(t.Context(), &aigv1b1.AIGatewayRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "myroute", Namespace: "default"},
		Spec: aigv1b1.AIGatewayRouteSpec{
			// Namespace omitted on purpose: it must default to the route's namespace.
			ParentRefs: []gwapiv1.ParentReference{{Name: "eg-gateway"}},
			Rules: []aigv1b1.AIGatewayRouteRule{
				{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "backend-a"}}},
			},
		},
	}))
	require.NoError(t, c.Create(t.Context(), &gwapiv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "eg-gateway",
			Namespace:   "default",
			Annotations: map[string]string{gatewayConfigAnnotationKey: "gwconfig"},
		},
		Spec: gwapiv1.GatewaySpec{GatewayClassName: "eg"},
	}))
	gc := &aigv1b1.GatewayConfig{ObjectMeta: metav1.ObjectMeta{Name: "gwconfig", Namespace: "default"}}
	if proxyAddr != "" {
		gc.Spec.ForwardProxy = &aigv1b1.GatewayConfigForwardProxy{Address: proxyAddr}
	}
	require.NoError(t, c.Create(t.Context(), gc))
	s, err := New(c, nil, logr.Discard(), udsPath, false, nil, nil, "envoy-ai-gateway-ratelimit.envoy-gateway-system", 5, false)
	require.NoError(t, err)
	return s
}

// gatewayConfigHashAnnotationKey is the controller's annotation set while a GatewayConfig exists; the
// extension server does not read it, so a Gateway stamped with it must behave like any other.
const gatewayConfigHashAnnotationKey = "aigateway.envoyproxy.io/gateway-config-hash"

// egGatewaySnapshot is the Gateways of an xDS snapshot of the Gateway newServerWithForwardProxy creates.
var egGatewaySnapshot = []client.ObjectKey{{Namespace: "default", Name: "eg-gateway"}}

// gatewayConfigsOf resolves the GatewayConfigs of a snapshot of the gateways, as PostTranslateModify does.
func gatewayConfigsOf(t *testing.T, s *Server, gateways []client.ObjectKey) snapshotGatewayConfigs {
	t.Helper()
	configs, err := s.resolveSnapshotGatewayConfigs(t.Context(), gateways)
	require.NoError(t, err)
	return configs
}

// resolveForwardProxyAddrInSnapshot resolves the forward proxy of the route in a snapshot of the
// gateways, as PostTranslateModify does.
func resolveForwardProxyAddrInSnapshot(t *testing.T, s *Server, route *aigv1b1.AIGatewayRoute, gateways []client.ObjectKey) (string, error) {
	t.Helper()
	configs, err := s.resolveSnapshotGatewayConfigs(t.Context(), gateways)
	if err != nil {
		return "", err
	}
	return s.resolveForwardProxyAddr(route, configs), nil
}

// clusterWithTLSMatch builds a 5-part AI Gateway cluster with a single TLS transport-socket match
// and a matching load assignment (one endpoint per backendRef).
func clusterWithTLSMatch(t *testing.T, sni string) *clusterv3.Cluster {
	return &clusterv3.Cluster{
		Name:     "httproute/default/myroute/rule/0",
		Metadata: &corev3.Metadata{},
		TransportSocketMatches: []*clusterv3.Cluster_TransportSocketMatch{
			{Name: "httproute/default/myroute/rule/0/tls/0", TransportSocket: tlsTransportSocket(t, sni)},
		},
		LoadAssignment: &endpointv3.ClusterLoadAssignment{
			Endpoints: []*endpointv3.LocalityLbEndpoints{{LbEndpoints: []*endpointv3.LbEndpoint{{}}}},
		},
	}
}

func TestMaybeModifyCluster_forwardProxy(t *testing.T) {
	t.Run("wraps TLS transport-socket match, preserving inner TLS", func(t *testing.T) {
		s := newServerWithForwardProxy(t, "proxy.corp:3128")
		cluster := clusterWithTLSMatch(t, "api.openai.com")

		require.NoError(t, s.maybeModifyCluster(t.Context(), cluster, gatewayConfigsOf(t, s, egGatewaySnapshot), nil))

		wrapper := unwrapHTTP11Proxy(t, cluster.TransportSocketMatches[0].TransportSocket)
		requireProxyAddress(t, wrapper, "proxy.corp", 3128)
		// Inner TLS socket preserved with its SNI intact.
		require.Equal(t, tlsTransportSocketName, wrapper.GetTransportSocket().GetName())
		inner := &tlsv3.UpstreamTlsContext{}
		require.NoError(t, wrapper.GetTransportSocket().GetTypedConfig().UnmarshalTo(inner))
		require.Equal(t, "api.openai.com", inner.GetSni())
	})

	t.Run("wraps the singular transport socket", func(t *testing.T) {
		s := newServerWithForwardProxy(t, "10.0.0.9:8080")
		cluster := clusterWithTLSMatch(t, "api.openai.com")
		// Move TLS onto the singular socket and drop the match.
		cluster.TransportSocket = tlsTransportSocket(t, "api.openai.com")
		cluster.TransportSocketMatches = nil

		require.NoError(t, s.maybeModifyCluster(t.Context(), cluster, gatewayConfigsOf(t, s, egGatewaySnapshot), nil))

		wrapper := unwrapHTTP11Proxy(t, cluster.TransportSocket)
		requireProxyAddress(t, wrapper, "10.0.0.9", 8080)
		require.Equal(t, tlsTransportSocketName, wrapper.GetTransportSocket().GetName())
	})

	t.Run("no forwardProxy leaves the socket unchanged", func(t *testing.T) {
		s := newServerWithForwardProxy(t, "") // GatewayConfig without forwardProxy.
		cluster := clusterWithTLSMatch(t, "api.openai.com")

		require.NoError(t, s.maybeModifyCluster(t.Context(), cluster, gatewayConfigsOf(t, s, egGatewaySnapshot), nil))

		require.Equal(t, tlsTransportSocketName, cluster.TransportSocketMatches[0].TransportSocket.Name)
	})

	t.Run("another Gateway's snapshot leaves the socket unchanged", func(t *testing.T) {
		s := newServerWithForwardProxy(t, "proxy.corp:3128")
		cluster := clusterWithTLSMatch(t, "api.openai.com")

		require.NoError(t, s.maybeModifyCluster(t.Context(), cluster,
			gatewayConfigsOf(t, s, []client.ObjectKey{{Namespace: "default", Name: "other"}}), nil))

		require.Equal(t, tlsTransportSocketName, cluster.TransportSocketMatches[0].TransportSocket.Name)
	})

	t.Run("a snapshot whose Gateway cannot be told leaves the socket unchanged", func(t *testing.T) {
		s := newServerWithForwardProxy(t, "proxy.corp:3128")
		cluster := clusterWithTLSMatch(t, "api.openai.com")

		require.NoError(t, s.maybeModifyCluster(t.Context(), cluster, nil, nil))

		require.Equal(t, tlsTransportSocketName, cluster.TransportSocketMatches[0].TransportSocket.Name)
	})
}

func TestParseForwardProxyAddress(t *testing.T) {
	for _, tc := range []struct {
		name     string
		addr     string
		wantErr  bool
		wantHost string
		wantPort uint32
	}{
		{name: "hostname", addr: "proxy.corp:3128", wantHost: "proxy.corp", wantPort: 3128},
		{name: "ipv4", addr: "10.0.0.9:8080", wantHost: "10.0.0.9", wantPort: 8080},
		{name: "ipv6", addr: "[::1]:3128", wantHost: "::1", wantPort: 3128},
		{name: "missing port", addr: "proxy.corp", wantErr: true},
		{name: "empty host", addr: ":3128", wantErr: true},
		{name: "zero port", addr: "proxy.corp:0", wantErr: true},
		{name: "non-numeric port", addr: "proxy.corp:http", wantErr: true},
		{name: "out-of-range port", addr: "proxy.corp:70000", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseForwardProxyAddress(tc.addr)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			sa := got.GetSocketAddress()
			require.Equal(t, tc.wantHost, sa.GetAddress())
			require.Equal(t, tc.wantPort, sa.GetPortValue())
		})
	}
}

func TestWrapClusterInForwardProxy(t *testing.T) {
	proxy, err := parseForwardProxyAddress("proxy.corp:3128")
	require.NoError(t, err)

	t.Run("idempotent: wrapping twice does not double-wrap", func(t *testing.T) {
		cluster := clusterWithTLSMatch(t, "api.openai.com")
		require.NoError(t, wrapClusterInForwardProxy(cluster, proxy))
		require.NoError(t, wrapClusterInForwardProxy(cluster, proxy))

		wrapper := unwrapHTTP11Proxy(t, cluster.TransportSocketMatches[0].TransportSocket)
		// The nested socket must be the original TLS socket, not another http_11_proxy wrapper.
		require.Equal(t, tlsTransportSocketName, wrapper.GetTransportSocket().GetName())
	})

	t.Run("no transport socket creates a plaintext-tunnel wrapper", func(t *testing.T) {
		cluster := &clusterv3.Cluster{Name: "httproute/default/myroute/rule/0"}
		require.NoError(t, wrapClusterInForwardProxy(cluster, proxy))

		wrapper := unwrapHTTP11Proxy(t, cluster.TransportSocket)
		requireProxyAddress(t, wrapper, "proxy.corp", 3128)
		require.Nil(t, wrapper.GetTransportSocket()) // nil inner => raw_buffer.
	})

	t.Run("skips transport-socket matches with no socket", func(t *testing.T) {
		cluster := &clusterv3.Cluster{
			Name: "httproute/default/myroute/rule/0",
			TransportSocketMatches: []*clusterv3.Cluster_TransportSocketMatch{
				{Name: "no-socket"}, // nil TransportSocket: skipped.
				{Name: "tls", TransportSocket: tlsTransportSocket(t, "api.openai.com")},
			},
		}
		require.NoError(t, wrapClusterInForwardProxy(cluster, proxy))

		require.Nil(t, cluster.TransportSocketMatches[0].TransportSocket)
		unwrapHTTP11Proxy(t, cluster.TransportSocketMatches[1].TransportSocket)
	})
}

// serverWithObjects builds a Server backed by a fake client seeded with the given objects.
func serverWithObjects(t *testing.T, objs ...client.Object) *Server {
	t.Helper()
	b := fake.NewClientBuilder().WithScheme(controller.Scheme)
	if len(objs) > 0 {
		b = b.WithObjects(objs...)
	}
	s, err := New(b.Build(), nil, logr.Discard(), udsPath, false, nil, nil, "envoy-ai-gateway-ratelimit.envoy-gateway-system", 5, false)
	require.NoError(t, err)
	return s
}

func gwGateway(name, configName string) *gwapiv1.Gateway {
	g := &gwapiv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       gwapiv1.GatewaySpec{GatewayClassName: "eg"},
	}
	if configName != "" {
		g.Annotations = map[string]string{gatewayConfigAnnotationKey: configName}
	}
	return g
}

func gwConfig(name, address string) *aigv1b1.GatewayConfig {
	gc := &aigv1b1.GatewayConfig{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}}
	if address != "" {
		gc.Spec.ForwardProxy = &aigv1b1.GatewayConfigForwardProxy{Address: address}
	}
	return gc
}

func routeWithParents(parents ...gwapiv1.ParentReference) *aigv1b1.AIGatewayRoute {
	return &aigv1b1.AIGatewayRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "myroute", Namespace: "default"},
		Spec:       aigv1b1.AIGatewayRouteSpec{ParentRefs: parents},
	}
}

func TestResolveForwardProxyAddr(t *testing.T) {
	gwParent := gwapiv1.ParentReference{Name: "eg-gateway"}
	egSnapshot := []client.ObjectKey{{Namespace: "default", Name: "eg-gateway"}}
	gatewaysOf := func(names ...string) []client.ObjectKey {
		var gateways []client.ObjectKey
		for _, name := range names {
			gateways = append(gateways, client.ObjectKey{Namespace: "default", Name: name})
		}
		return gateways
	}
	// gw-a and gw-b configure different proxies; gw-n configures none.
	gatewaysWithProxies := []client.Object{
		gwGateway("gw-a", "gc-a"), gwConfig("gc-a", "proxy-a:3128"),
		gwGateway("gw-b", "gc-b"), gwConfig("gc-b", "proxy-b:3128"),
		gwGateway("gw-n", "gc-n"), gwConfig("gc-n", ""),
	}
	for _, tc := range []struct {
		name     string
		objs     []client.Object
		route    *aigv1b1.AIGatewayRoute
		gateways []client.ObjectKey
		want     string
	}{
		{
			name:     "no parent refs",
			route:    routeWithParents(),
			gateways: egSnapshot,
			want:     "",
		},
		{
			name:     "gateway not found",
			route:    routeWithParents(gwParent),
			gateways: egSnapshot,
			want:     "",
		},
		{
			name:     "annotation to missing gatewayconfig",
			objs:     []client.Object{gwGateway("eg-gateway", "gwconfig")},
			route:    routeWithParents(gwParent),
			gateways: egSnapshot,
			want:     "",
		},
		{
			name:     "gateway without annotation",
			objs:     []client.Object{gwGateway("eg-gateway", "")},
			route:    routeWithParents(gwParent),
			gateways: egSnapshot,
			want:     "",
		},
		{
			name:     "gatewayconfig without forwardProxy",
			objs:     []client.Object{gwGateway("eg-gateway", "gwconfig"), gwConfig("gwconfig", "")},
			route:    routeWithParents(gwParent),
			gateways: egSnapshot,
			want:     "",
		},
		{
			name:     "configured",
			objs:     []client.Object{gwGateway("eg-gateway", "gwconfig"), gwConfig("gwconfig", "proxy.corp:3128")},
			route:    routeWithParents(gwParent),
			gateways: egSnapshot,
			want:     "proxy.corp:3128",
		},
		{
			name:     "non-Gateway parent kind is skipped",
			objs:     []client.Object{gwGateway("eg-gateway", "gwconfig"), gwConfig("gwconfig", "proxy.corp:3128")},
			route:    routeWithParents(gwapiv1.ParentReference{Name: "eg-gateway", Kind: ptr.To[gwapiv1.Kind]("Service")}),
			gateways: egSnapshot,
			want:     "",
		},
		{
			name:     "the snapshot's Gateway cannot be told",
			objs:     []client.Object{gwGateway("eg-gateway", "gwconfig"), gwConfig("gwconfig", "proxy.corp:3128")},
			route:    routeWithParents(gwParent),
			gateways: nil,
			want:     "",
		},
		{
			name:     "a parent of the same name in another namespace is not the snapshot's",
			objs:     []client.Object{gwGateway("eg-gateway", "gwconfig"), gwConfig("gwconfig", "proxy.corp:3128")},
			route:    routeWithParents(gwapiv1.ParentReference{Name: "eg-gateway", Namespace: ptr.To[gwapiv1.Namespace]("other")}),
			gateways: egSnapshot,
			want:     "",
		},
		{
			name:     "another parent's proxy does not apply to a snapshot's Gateway without one",
			objs:     gatewaysWithProxies,
			route:    routeWithParents(gwapiv1.ParentReference{Name: "gw-a"}, gwapiv1.ParentReference{Name: "gw-n"}),
			gateways: gatewaysOf("gw-n"),
			want:     "",
		},
		{
			name:     "the snapshot's Gateway's proxy wins over an earlier parent's",
			objs:     gatewaysWithProxies,
			route:    routeWithParents(gwapiv1.ParentReference{Name: "gw-a"}, gwapiv1.ParentReference{Name: "gw-b"}),
			gateways: gatewaysOf("gw-b"),
			want:     "proxy-b:3128",
		},
		{
			name:     "a snapshot's Gateway that is not a parent does not apply",
			objs:     gatewaysWithProxies,
			route:    routeWithParents(gwapiv1.ParentReference{Name: "gw-n"}),
			gateways: gatewaysOf("gw-a", "gw-n"),
			want:     "",
		},
		{
			name:     "merged Gateways with conflicting proxies: the first parent wins",
			objs:     gatewaysWithProxies,
			route:    routeWithParents(gwapiv1.ParentReference{Name: "gw-a"}, gwapiv1.ParentReference{Name: "gw-b"}),
			gateways: gatewaysOf("gw-b", "gw-a"),
			want:     "proxy-a:3128",
		},
		{
			name:     "merged Gateways where only one configures a proxy",
			objs:     gatewaysWithProxies,
			route:    routeWithParents(gwapiv1.ParentReference{Name: "gw-n"}, gwapiv1.ParentReference{Name: "gw-b"}),
			gateways: gatewaysOf("gw-n", "gw-b"),
			want:     "proxy-b:3128",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := serverWithObjects(t, tc.objs...)
			got, err := resolveForwardProxyAddrInSnapshot(t, s, tc.route, tc.gateways)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestResolveForwardProxyAddr_getError(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(controller.Scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return errors.New("boom")
			},
		}).Build()
	s, err := New(c, nil, logr.Discard(), udsPath, false, nil, nil, "envoy-ai-gateway-ratelimit.envoy-gateway-system", 5, false)
	require.NoError(t, err)

	_, err = resolveForwardProxyAddrInSnapshot(t, s, routeWithParents(gwapiv1.ParentReference{Name: "eg-gateway"}),
		[]client.ObjectKey{{Namespace: "default", Name: "eg-gateway"}})
	require.ErrorContains(t, err, "boom")
}

// TestResolveForwardProxyAddr_apiReaderFallback checks that a Gateway or GatewayConfig the cache is
// behind on is read from the API server, so its forward proxy is not left out.
func TestResolveForwardProxyAddr_apiReaderFallback(t *testing.T) {
	gwParent := gwapiv1.ParentReference{Name: "eg-gateway"}
	egSnapshot := []client.ObjectKey{{Namespace: "default", Name: "eg-gateway"}}
	newClient := func(objs ...client.Object) client.Client {
		return fake.NewClientBuilder().WithScheme(controller.Scheme).WithObjects(objs...).Build()
	}
	stampedGateway := func() *gwapiv1.Gateway {
		g := gwGateway("eg-gateway", "gwconfig")
		g.Annotations[gatewayConfigHashAnnotationKey] = "0123456789abcdef"
		return g
	}
	for _, tc := range []struct {
		name      string
		cache     []client.Object
		apiServer []client.Object
		want      string
	}{
		{
			name:      "Gateway not in the cache yet",
			cache:     []client.Object{gwConfig("gwconfig", "proxy.corp:3128")},
			apiServer: []client.Object{gwGateway("eg-gateway", "gwconfig"), gwConfig("gwconfig", "proxy.corp:3128")},
			want:      "proxy.corp:3128",
		},
		{
			name:      "GatewayConfig not in the cache yet",
			cache:     []client.Object{gwGateway("eg-gateway", "gwconfig")},
			apiServer: []client.Object{gwGateway("eg-gateway", "gwconfig"), gwConfig("gwconfig", "proxy.corp:3128")},
			want:      "proxy.corp:3128",
		},
		{
			name:      "stamped GatewayConfig missing from the API server too",
			cache:     []client.Object{stampedGateway()},
			apiServer: []client.Object{stampedGateway()},
			want:      "",
		},
		{
			name:      "GatewayConfig never applied",
			cache:     []client.Object{gwGateway("eg-gateway", "gwconfig")},
			apiServer: []client.Object{gwGateway("eg-gateway", "gwconfig")},
			want:      "",
		},
		{
			name:      "Gateway missing from the API server too",
			apiServer: []client.Object{gwConfig("gwconfig", "proxy.corp:3128")},
			want:      "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := serverWithObjects(t, tc.cache...)
			s.apiReader = newClient(tc.apiServer...)
			got, err := resolveForwardProxyAddrInSnapshot(t, s, routeWithParents(gwParent), egSnapshot)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}

	t.Run("an API server error fails the lookup", func(t *testing.T) {
		s := serverWithObjects(t, gwGateway("eg-gateway", "gwconfig"))
		s.apiReader = fake.NewClientBuilder().WithScheme(controller.Scheme).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return errors.New("boom")
			},
		}).Build()
		_, err := resolveForwardProxyAddrInSnapshot(t, s, routeWithParents(gwParent), egSnapshot)
		require.ErrorContains(t, err, "boom")
	})
}

func TestMaybeModifyCluster_forwardProxyInvalidAddress(t *testing.T) {
	s := newServerWithForwardProxy(t, "missing-port") // not host:port.
	err := s.maybeModifyCluster(t.Context(), clusterWithTLSMatch(t, "api.openai.com"), gatewayConfigsOf(t, s, egGatewaySnapshot), nil)
	require.ErrorContains(t, err, "forward proxy")
}

// mergedForwardProxyCluster returns an Envoy Gateway MergeBackends cluster of the Backend ns/openai,
// with upstream TLS.
func mergedForwardProxyCluster(t *testing.T) *clusterv3.Cluster {
	c := clusterWithTLSMatch(t, "api.openai.com")
	c.Name = "backend/ns/openai/0"
	return c
}

func requireWrappedInForwardProxy(t *testing.T, c *clusterv3.Cluster, host string, port uint32) {
	t.Helper()
	wrapper := unwrapHTTP11Proxy(t, c.TransportSocketMatches[0].TransportSocket)
	requireProxyAddress(t, wrapper, host, port)
	require.Equal(t, tlsTransportSocketName, wrapper.GetTransportSocket().GetName())
}

func requireNotWrappedInForwardProxy(t *testing.T, c *clusterv3.Cluster) {
	t.Helper()
	require.Equal(t, tlsTransportSocketName, c.TransportSocketMatches[0].TransportSocket.Name)
}

func TestMaybeWrapMergedClusterInForwardProxy(t *testing.T) {
	s := newServerWithForwardProxy(t, "")

	t.Run("a proxy wraps the cluster", func(t *testing.T) {
		c := mergedForwardProxyCluster(t)
		require.NoError(t, s.maybeWrapMergedClusterInForwardProxy(c, &mergedClusterUsage{}, "proxy.corp:3128"))
		requireWrappedInForwardProxy(t, c, "proxy.corp", 3128)
	})
	t.Run("a route AI Gateway does not own does not stop the wrapping", func(t *testing.T) {
		c := mergedForwardProxyCluster(t)
		require.NoError(t, s.maybeWrapMergedClusterInForwardProxy(c, &mergedClusterUsage{sharedWithForeignRoute: true}, "proxy.corp:3128"))
		requireWrappedInForwardProxy(t, c, "proxy.corp", 3128)
	})
	t.Run("no proxy leaves the cluster unwrapped", func(t *testing.T) {
		c := mergedForwardProxyCluster(t)
		require.NoError(t, s.maybeWrapMergedClusterInForwardProxy(c, &mergedClusterUsage{sharedWithForeignRoute: true}, ""))
		requireNotWrappedInForwardProxy(t, c)
	})
	t.Run("invalid address fails", func(t *testing.T) {
		c := mergedForwardProxyCluster(t)
		require.ErrorContains(t, s.maybeWrapMergedClusterInForwardProxy(c, &mergedClusterUsage{}, "proxy.corp"),
			`invalid forward proxy address "proxy.corp"`)
	})
}

// newSnapshotForwardProxyServer creates, in namespace "ns", the Gateways
//   - "gw-a", whose GatewayConfig configures the forward proxy "proxy-a.corp:3128",
//   - "gw-b", whose GatewayConfig configures none,
//   - "gw-c", whose GatewayConfig configures "proxy-c.corp:3128",
//
// and the AIGatewayRoutes "x" attached to gw-a, gw-b and gw-c, "y" attached to gw-b and "z" attached
// to gw-c, all sending to the AIServiceBackend "openai" of the Backend "openai".
func newSnapshotForwardProxyServer(t *testing.T) *Server {
	t.Helper()
	c := newFakeClient()
	for gw, addr := range map[string]string{
		"gw-a": "proxy-a.corp:3128", "gw-b": "", "gw-c": "proxy-c.corp:3128",
	} {
		require.NoError(t, c.Create(t.Context(), &gwapiv1.Gateway{
			ObjectMeta: metav1.ObjectMeta{Name: gw, Namespace: "ns", Annotations: map[string]string{gatewayConfigAnnotationKey: gw}},
			Spec:       gwapiv1.GatewaySpec{GatewayClassName: "eg"},
		}))
		gc := &aigv1b1.GatewayConfig{ObjectMeta: metav1.ObjectMeta{Name: gw, Namespace: "ns"}}
		if addr != "" {
			gc.Spec.ForwardProxy = &aigv1b1.GatewayConfigForwardProxy{Address: addr}
		}
		require.NoError(t, c.Create(t.Context(), gc))
	}
	require.NoError(t, c.Create(t.Context(), &aigv1b1.AIServiceBackend{
		ObjectMeta: metav1.ObjectMeta{Name: "openai", Namespace: "ns"},
		Spec: aigv1b1.AIServiceBackendSpec{BackendRef: gwapiv1.BackendObjectReference{
			Name: "openai", Group: ptr.To(gwapiv1.Group("gateway.envoyproxy.io")), Kind: ptr.To(gwapiv1.Kind("Backend")),
		}},
	}))
	for route, gateways := range map[string][]string{"x": {"gw-a", "gw-b", "gw-c"}, "y": {"gw-b"}, "z": {"gw-c"}} {
		r := &aigv1b1.AIGatewayRoute{
			ObjectMeta: metav1.ObjectMeta{Name: route, Namespace: "ns"},
			Spec: aigv1b1.AIGatewayRouteSpec{Rules: []aigv1b1.AIGatewayRouteRule{
				{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "openai"}}},
			}},
		}
		for _, gw := range gateways {
			r.Spec.ParentRefs = append(r.Spec.ParentRefs, gwapiv1.ParentReference{Name: gwapiv1.ObjectName(gw)})
		}
		require.NoError(t, c.Create(t.Context(), r))
	}
	s, err := New(c, nil, logr.Discard(), udsPath, false, nil, nil, "envoy-ai-gateway-ratelimit.envoy-gateway-system", 5, false)
	require.NoError(t, err)
	return s
}

// gatewaySnapshotOf returns the routes of an xDS snapshot owned by the Gateway ns/<gateway>, with a
// route of rule 0 of each AIGatewayRoute sending to the cluster.
func gatewaySnapshotOf(gateway, cluster string, aiGatewayRoutes ...string) []*routev3.RouteConfiguration {
	var routes []*routev3.Route
	for _, r := range aiGatewayRoutes {
		routes = append(routes, aiRoute("httproute/ns/"+r+"/rule/0/match/0/*", cluster))
	}
	return []*routev3.RouteConfiguration{{VirtualHosts: []*routev3.VirtualHost{{
		Metadata: resourceMetadata(map[string]string{"kind": "Gateway", "namespace": "ns", "name": gateway}),
		Routes:   routes,
	}}}}
}

func TestForwardProxyAddrForSnapshot(t *testing.T) {
	s := newSnapshotForwardProxyServer(t)
	gatewaysOf := func(names ...string) []client.ObjectKey {
		var gateways []client.ObjectKey
		for _, name := range names {
			gateways = append(gateways, client.ObjectKey{Namespace: "ns", Name: name})
		}
		return gateways
	}
	for _, tc := range []struct {
		name     string
		gateways []client.ObjectKey
		want     string
	}{
		{name: "the snapshot's Gateway configures a proxy", gateways: gatewaysOf("gw-a"), want: "proxy-a.corp:3128"},
		{name: "the snapshot's Gateway configures none", gateways: gatewaysOf("gw-b")},
		{name: "the snapshot's Gateway does not exist", gateways: gatewaysOf("gw-missing")},
		{name: "the snapshot's Gateway cannot be told", gateways: nil},
		// Not expected, since MergeBackends cannot be combined with mergeGateways.
		{name: "several Gateways use the first proxy", gateways: gatewaysOf("gw-c", "gw-a"), want: "proxy-c.corp:3128"},
		{name: "several Gateways use the first proxy, skipping a Gateway without one", gateways: gatewaysOf("gw-b", "gw-a"), want: "proxy-a.corp:3128"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := s.forwardProxyAddrForSnapshot(tc.gateways, gatewayConfigsOf(t, s, tc.gateways))
			require.Equal(t, tc.want, got)
		})
	}
}

// The forward proxy of a merged cluster is the one of the snapshot's Gateway, whichever other Gateways
// the AIGatewayRoutes on the cluster are attached to.
func TestPostTranslateModify_mergedClusterForwardProxy(t *testing.T) {
	for _, tc := range []struct {
		name            string
		gateway         string
		aiGatewayRoutes []string
		wantHost        string // "" for not wrapped.
	}{
		{name: "the Gateway configuring a proxy wraps", gateway: "gw-a", aiGatewayRoutes: []string{"x"}, wantHost: "proxy-a.corp"},
		// x is also attached to gw-a, whose proxy must not be applied in gw-b's snapshot, to x or to y.
		{name: "a route also attached to a Gateway with a proxy does not bring it in", gateway: "gw-b", aiGatewayRoutes: []string{"x", "y"}},
		// x is also attached to gw-a, whose proxy must not keep gw-c's from applying.
		{name: "a route also attached to a Gateway with another proxy does not override it", gateway: "gw-c", aiGatewayRoutes: []string{"x", "z"}, wantHost: "proxy-c.corp"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSnapshotForwardProxyServer(t)
			merged := mergedForwardProxyCluster(t)
			_, err := s.PostTranslateModify(t.Context(), &egextension.PostTranslateModifyRequest{
				Clusters: []*clusterv3.Cluster{merged},
				Routes:   gatewaySnapshotOf(tc.gateway, merged.Name, tc.aiGatewayRoutes...),
			})
			require.NoError(t, err)
			// The upstream filters of the merged cluster are inserted whether or not it is wrapped.
			require.Contains(t, upstreamExtProcRequestAttributes(t, merged), internalapi.XDSRouteMetadataMergedBackendNamesPath)
			if tc.wantHost == "" {
				requireNotWrappedInForwardProxy(t, merged)
				return
			}
			requireWrappedInForwardProxy(t, merged, tc.wantHost, 3128)
		})
	}
}

// The forward proxy of a per-rule cluster is the one of the route's parent Gateways owning the
// snapshot, not of its other parent Gateways.
func TestPostTranslateModify_perRuleClusterForwardProxy(t *testing.T) {
	// perRuleForwardProxyCluster returns the per-rule cluster of rule 0 of the AIGatewayRoute ns/<route>,
	// with upstream TLS.
	perRuleForwardProxyCluster := func(t *testing.T, route string) *clusterv3.Cluster {
		c := clusterWithTLSMatch(t, "api.openai.com")
		c.Name = "httproute/ns/" + route + "/rule/0"
		c.TransportSocketMatches[0].Name = c.Name + "/tls/0"
		return c
	}
	for _, tc := range []struct {
		name     string
		route    string
		routes   []*routev3.RouteConfiguration
		wantHost string // "" for not wrapped.
	}{
		{name: "the Gateway configuring a proxy wraps", route: "x", routes: snapshotOf("gw-a"), wantHost: "proxy-a.corp"},
		// x is also attached to gw-a, whose proxy must not be applied in gw-b's snapshot.
		{name: "another parent's proxy is not brought in", route: "x", routes: snapshotOf("gw-b")},
		// x is also attached to gw-a, whose proxy must not keep gw-c's from applying.
		{name: "another parent's proxy does not override the snapshot's", route: "x", routes: snapshotOf("gw-c"), wantHost: "proxy-c.corp"},
		// Under mergeGateways, x's parents in the snapshot are gw-b and gw-c; only gw-c configures a proxy.
		{name: "merged Gateways use the proxy of the route's parent among them", route: "x", routes: snapshotOf("gw-b", "gw-c"), wantHost: "proxy-c.corp"},
		// Under mergeGateways, y is attached to gw-b only, so gw-c's proxy is not its.
		{name: "merged Gateways do not bring in the proxy of a Gateway that is not a parent", route: "y", routes: snapshotOf("gw-b", "gw-c")},
		{name: "a snapshot whose Gateway cannot be told is not wrapped", route: "x", routes: []*routev3.RouteConfiguration{{VirtualHosts: []*routev3.VirtualHost{{Name: "example_com"}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSnapshotForwardProxyServer(t)
			cluster := perRuleForwardProxyCluster(t, tc.route)
			_, err := s.PostTranslateModify(t.Context(), &egextension.PostTranslateModifyRequest{
				Clusters: []*clusterv3.Cluster{cluster},
				Routes:   tc.routes,
			})
			require.NoError(t, err)
			if tc.wantHost == "" {
				requireNotWrappedInForwardProxy(t, cluster)
				return
			}
			requireWrappedInForwardProxy(t, cluster, tc.wantHost, 3128)
		})
	}
}

// A GatewayConfig the cache is behind on is read from the API server once per translation, not once per
// AI cluster: a snapshot can have many.
func TestPostTranslateModify_readsAMissingGatewayConfigOncePerTranslation(t *testing.T) {
	s := newSnapshotForwardProxyServer(t)
	gatewayConfig := &aigv1b1.GatewayConfig{}
	require.NoError(t, s.k8sClient.Get(t.Context(), client.ObjectKey{Namespace: "ns", Name: "gw-a"}, gatewayConfig))
	require.NoError(t, s.k8sClient.Delete(t.Context(), gatewayConfig))
	gatewayConfig.ResourceVersion = ""
	apiReads := 0
	s.apiReader = fake.NewClientBuilder().WithScheme(controller.Scheme).WithObjects(gatewayConfig).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				apiReads++
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()

	var clusters []*clusterv3.Cluster
	for range 3 {
		c := clusterWithTLSMatch(t, "api.openai.com")
		c.Name = "httproute/ns/x/rule/0"
		c.TransportSocketMatches[0].Name = c.Name + "/tls/0"
		clusters = append(clusters, c)
	}
	_, err := s.PostTranslateModify(t.Context(), &egextension.PostTranslateModifyRequest{
		Clusters: clusters,
		Routes:   snapshotOf("gw-a"),
	})
	require.NoError(t, err)
	for _, c := range clusters {
		requireWrappedInForwardProxy(t, c, "proxy-a.corp", 3128)
	}
	require.Equal(t, 1, apiReads)
}
