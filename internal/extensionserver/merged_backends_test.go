// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extensionserver

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	egextension "github.com/envoyproxy/gateway/proto/extension"
	clusterv3 "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	endpointv3 "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"
	routev3 "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/ext_proc/v3"
	httpv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/upstreams/http/v3"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
)

// testCluster returns a cluster with the given name and one endpoint.
func testCluster(name string) *clusterv3.Cluster {
	return &clusterv3.Cluster{
		Name: name,
		LoadAssignment: &endpointv3.ClusterLoadAssignment{Endpoints: []*endpointv3.LocalityLbEndpoints{{
			LbEndpoints: []*endpointv3.LbEndpoint{{}},
		}}},
	}
}

// aiRoute returns an Envoy route generated from an AIGatewayRoute rule, sending to the clusters.
func aiRoute(name string, clusters ...string) *routev3.Route {
	r := &routev3.Route{
		Name: name,
		Metadata: &corev3.Metadata{FilterMetadata: map[string]*structpb.Struct{
			envoyGatewayMetadataNamespace: {Fields: map[string]*structpb.Value{
				envoyGatewayMetadataResourcesKey: structpb.NewListValue(&structpb.ListValue{Values: []*structpb.Value{
					structpb.NewStructValue(&structpb.Struct{Fields: map[string]*structpb.Value{
						"annotations": structpb.NewStructValue(&structpb.Struct{Fields: map[string]*structpb.Value{
							internalapi.AIGatewayGeneratedHTTPRouteAnnotation: structpb.NewStringValue("true"),
						}}),
					}}),
				}}),
			}},
		}},
	}
	return withClusters(r, clusters...)
}

// withClusters sets the route action to a single cluster or to weighted clusters.
func withClusters(r *routev3.Route, clusters ...string) *routev3.Route {
	if len(clusters) == 1 {
		r.Action = &routev3.Route_Route{Route: &routev3.RouteAction{
			ClusterSpecifier: &routev3.RouteAction_Cluster{Cluster: clusters[0]},
		}}
		return r
	}
	wc := &routev3.WeightedCluster{}
	for _, c := range clusters {
		wc.Clusters = append(wc.Clusters, &routev3.WeightedCluster_ClusterWeight{Name: c})
	}
	r.Action = &routev3.Route_Route{Route: &routev3.RouteAction{
		ClusterSpecifier: &routev3.RouteAction_WeightedClusters{WeightedClusters: wc},
	}}
	return r
}

func routeConfigOf(routes ...*routev3.Route) []*routev3.RouteConfiguration {
	return []*routev3.RouteConfiguration{{VirtualHosts: []*routev3.VirtualHost{{Routes: routes}}}}
}

func mergedBackendNamesOf(route *routev3.Route) string {
	return route.GetMetadata().GetFilterMetadata()[internalapi.InternalEndpointMetadataNamespace].
		GetFields()[internalapi.InternalMetadataMergedBackendNamesKey].GetStringValue()
}

// newMergedBackendsTestServer creates AIGatewayRoute "A" with backendRefs openai and anthropic and
// "B" with openai, all in namespace "ns", each AIServiceBackend pointing at a Backend of the same name.
func newMergedBackendsTestServer(t *testing.T) *Server {
	c := newFakeClient()
	for _, name := range []string{"openai", "anthropic"} {
		require.NoError(t, c.Create(t.Context(), &aigv1b1.AIServiceBackend{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"},
			Spec: aigv1b1.AIServiceBackendSpec{BackendRef: gwapiv1.BackendObjectReference{
				Name:  gwapiv1.ObjectName(name),
				Group: ptr.To(gwapiv1.Group("gateway.envoyproxy.io")),
				Kind:  ptr.To(gwapiv1.Kind("Backend")),
			}},
		}))
	}
	for name, refs := range map[string][]string{"A": {"openai", "anthropic"}, "B": {"openai"}} {
		var backendRefs []aigv1b1.AIGatewayRouteRuleBackendRef
		for _, r := range refs {
			backendRefs = append(backendRefs, aigv1b1.AIGatewayRouteRuleBackendRef{Name: r})
		}
		require.NoError(t, c.Create(t.Context(), &aigv1b1.AIGatewayRoute{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"},
			Spec:       aigv1b1.AIGatewayRouteSpec{Rules: []aigv1b1.AIGatewayRouteRule{{BackendRefs: backendRefs}}},
		}))
	}
	s, err := New(c, logr.Discard(), udsPath, false, nil, nil, "envoy-ai-gateway-ratelimit.envoy-gateway-system", 5, false)
	require.NoError(t, err)
	return s
}

func TestMergedBackendFromCluster(t *testing.T) {
	for _, tc := range []struct {
		name, cluster, exp string
		expOK              bool
	}{
		{name: "merged Backend", cluster: "backend/ns/openai/0", exp: "ns/openai/0", expOK: true},
		{name: "merged Backend with port and protocol", cluster: "backend/ns/openai/8443/h2", exp: "ns/openai/8443", expOK: true},
		{name: "per-rule cluster", cluster: "httproute/ns/A/rule/0"},
		{name: "per-backendRef cluster", cluster: "httproute/ns/A/rule/0/backend/1"},
		{name: "merged Service", cluster: "service/ns/svc/80"},
		{name: "missing name", cluster: "backend/ns//443"},
		{name: "missing namespace", cluster: "backend//openai/443"},
		{name: "non-numeric port", cluster: "backend/ns/openai/x"},
		{name: "too few segments", cluster: "backend/ns/openai"},
		{name: "too many segments", cluster: "backend/ns/openai/443/h2/x"},
		{name: "other cluster", cluster: "ai-gateway-extproc-uds"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend, ok := mergedBackendFromCluster(&clusterv3.Cluster{Name: tc.cluster})
			require.Equal(t, tc.expOK, ok)
			require.Equal(t, tc.exp, backend)
		})
	}
}

func TestResolveMergedBackendClusters(t *testing.T) {
	const (
		openai    = "backend/ns/openai/0"
		anthropic = "backend/ns/anthropic/0"
	)
	newClusters := func() []*clusterv3.Cluster {
		return []*clusterv3.Cluster{
			testCluster(openai),
			testCluster(anthropic),
			testCluster("httproute/ns/other/rule/0"),
		}
	}

	t.Run("routes sharing a merged cluster get their own index", func(t *testing.T) {
		s := newMergedBackendsTestServer(t)
		routeA := aiRoute("httproute/ns/A/rule/0/match/0/*", openai, anthropic)
		routeB := aiRoute("httproute/ns/B/rule/0/match/0/*", openai)
		used, err := s.resolveMergedBackendClusters(t.Context(), newClusters(), routeConfigOf(routeA, routeB))
		require.NoError(t, err)
		require.Equal(t, map[string]string{openai: "ns/openai/0", anthropic: "ns/anthropic/0"}, used)
		require.Equal(t, "ns/anthropic/0=ns/anthropic/route/A/rule/0/ref/1;ns/openai/0=ns/openai/route/A/rule/0/ref/0", mergedBackendNamesOf(routeA))
		require.Equal(t, "ns/openai/0=ns/openai/route/B/rule/0/ref/0", mergedBackendNamesOf(routeB))
	})

	t.Run("no merged cluster is a no-op", func(t *testing.T) {
		s := newMergedBackendsTestServer(t)
		route := aiRoute("httproute/ns/A/rule/0/match/0/*", "httproute/ns/A/rule/0")
		used, err := s.resolveMergedBackendClusters(t.Context(),
			[]*clusterv3.Cluster{testCluster("httproute/ns/A/rule/0")}, routeConfigOf(route))
		require.NoError(t, err)
		require.Nil(t, used)
		require.Empty(t, mergedBackendNamesOf(route))
	})

	t.Run("route not owned by AI Gateway gets no index and claims no cluster", func(t *testing.T) {
		s := newMergedBackendsTestServer(t)
		plain := withClusters(&routev3.Route{Name: "httproute/ns/plain/rule/0/match/0/*"}, openai)
		used, err := s.resolveMergedBackendClusters(t.Context(), newClusters(), routeConfigOf(plain))
		require.NoError(t, err)
		require.Empty(t, used)
		require.Empty(t, mergedBackendNamesOf(plain))
	})

	t.Run("merged cluster without a matching backendRef is claimed but left out of the index", func(t *testing.T) {
		s := newMergedBackendsTestServer(t)
		// Route B's rule only references openai, e.g. the HTTPRoute Envoy Gateway translated is a
		// revision behind.
		routeB := aiRoute("httproute/ns/B/rule/0/match/0/*", openai, anthropic)
		used, err := s.resolveMergedBackendClusters(t.Context(), newClusters(), routeConfigOf(routeB))
		require.NoError(t, err)
		require.Contains(t, used, anthropic)
		require.Equal(t, "ns/openai/0=ns/openai/route/B/rule/0/ref/0", mergedBackendNamesOf(routeB))
	})

	t.Run("two backendRefs on the same merged backend are left out of the index", func(t *testing.T) {
		s := newMergedBackendsTestServer(t)
		require.NoError(t, s.kubeClient().Create(t.Context(), &aigv1b1.AIGatewayRoute{
			ObjectMeta: metav1.ObjectMeta{Name: "dup", Namespace: "ns"},
			Spec: aigv1b1.AIGatewayRouteSpec{Rules: []aigv1b1.AIGatewayRouteRule{{
				BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "openai"}, {Name: "openai"}},
			}}},
		}))
		route := aiRoute("httproute/ns/dup/rule/0/match/0/*", openai, openai)
		used, err := s.resolveMergedBackendClusters(t.Context(), newClusters(), routeConfigOf(route))
		require.NoError(t, err)
		require.Contains(t, used, openai)
		require.Empty(t, mergedBackendNamesOf(route))
	})

	t.Run("the same backend on two ports gets an entry per port", func(t *testing.T) {
		s := newMergedBackendsTestServer(t)
		for name, port := range map[string]gwapiv1.PortNumber{"openai-443": 443, "openai-8443": 8443} {
			require.NoError(t, s.kubeClient().Create(t.Context(), &aigv1b1.AIServiceBackend{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"},
				Spec: aigv1b1.AIServiceBackendSpec{BackendRef: gwapiv1.BackendObjectReference{
					Name:  "openai",
					Group: ptr.To(gwapiv1.Group("gateway.envoyproxy.io")),
					Kind:  ptr.To(gwapiv1.Kind("Backend")),
					Port:  ptr.To(port),
				}},
			}))
		}
		require.NoError(t, s.kubeClient().Create(t.Context(), &aigv1b1.AIGatewayRoute{
			ObjectMeta: metav1.ObjectMeta{Name: "ports", Namespace: "ns"},
			Spec: aigv1b1.AIGatewayRouteSpec{Rules: []aigv1b1.AIGatewayRouteRule{{
				BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "openai-443"}, {Name: "openai-8443"}},
			}}},
		}))
		const c443, c8443 = "backend/ns/openai/443", "backend/ns/openai/8443"
		clusters := []*clusterv3.Cluster{
			testCluster(c443),
			testCluster(c8443),
		}
		route := aiRoute("httproute/ns/ports/rule/0/match/0/*", c443, c8443)
		used, err := s.resolveMergedBackendClusters(t.Context(), clusters, routeConfigOf(route))
		require.NoError(t, err)
		require.Equal(t, map[string]string{c443: "ns/openai/443", c8443: "ns/openai/8443"}, used)
		require.Equal(t, "ns/openai/443=ns/openai-443/route/ports/rule/0/ref/0;ns/openai/8443=ns/openai-8443/route/ports/rule/0/ref/1",
			mergedBackendNamesOf(route))
	})

	t.Run("deleted AIGatewayRoute and stale rule index write nothing", func(t *testing.T) {
		s := newMergedBackendsTestServer(t)
		gone := aiRoute("httproute/ns/gone/rule/0/match/0/*", openai)
		stale := aiRoute("httproute/ns/A/rule/5/match/0/*", openai)
		used, err := s.resolveMergedBackendClusters(t.Context(), newClusters(), routeConfigOf(gone, stale))
		require.NoError(t, err)
		require.Contains(t, used, openai)
		require.Empty(t, mergedBackendNamesOf(gone))
		require.Empty(t, mergedBackendNamesOf(stale))
	})
}

func TestPostTranslateModify_MergedBackendClusters(t *testing.T) {
	s := newMergedBackendsTestServer(t)
	merged := testCluster("backend/ns/openai/0")
	merged.LoadAssignment.Endpoints[0].LbEndpoints[0].HostIdentifier = &endpointv3.LbEndpoint_Endpoint{
		Endpoint: &endpointv3.Endpoint{Hostname: "bedrock.vpce.example.com"},
	}
	foreignOnly := testCluster("backend/ns/other/0")
	routeB := aiRoute("httproute/ns/B/rule/0/match/0/*", merged.Name)
	plain := withClusters(&routev3.Route{Name: "httproute/ns/plain/rule/0/match/0/*"}, foreignOnly.Name)

	_, err := s.PostTranslateModify(t.Context(), &egextension.PostTranslateModifyRequest{
		Clusters: []*clusterv3.Cluster{merged, foreignOnly},
		Routes:   routeConfigOf(routeB, plain),
	})
	require.NoError(t, err)

	// The merged cluster an AIGatewayRoute reaches gets the Backend identifier and the upstream filters
	// requesting the index. Its shared endpoints get the upstream host, which is the same for every
	// route, but no backend name.
	require.Equal(t, "ns/openai/0", merged.GetMetadata().GetFilterMetadata()[internalapi.InternalEndpointMetadataNamespace].
		GetFields()[internalapi.InternalMetadataMergedBackendKey].GetStringValue())
	endpointMetadata := merged.LoadAssignment.Endpoints[0].LbEndpoints[0].GetMetadata().GetFilterMetadata()[internalapi.InternalEndpointMetadataNamespace]
	require.Equal(t, "bedrock.vpce.example.com", endpointMetadata.GetFields()[internalapi.InternalMetadataUpstreamHostKey].GetStringValue())
	require.NotContains(t, endpointMetadata.GetFields(), internalapi.InternalMetadataBackendNameKey)
	attrs := upstreamExtProcRequestAttributes(t, merged)
	require.Contains(t, attrs, internalapi.XDSClusterMetadataMergedBackendPath)
	require.Contains(t, attrs, internalapi.XDSRouteMetadataMergedBackendNamesPath)
	require.Equal(t, "ns/openai/0=ns/openai/route/B/rule/0/ref/0", mergedBackendNamesOf(routeB))

	// A merged cluster only a foreign route reaches is left untouched.
	require.Empty(t, foreignOnly.TypedExtensionProtocolOptions)
	require.Nil(t, foreignOnly.GetMetadata().GetFilterMetadata()[internalapi.InternalEndpointMetadataNamespace])
}

func TestInsertUpstreamAIGatewayFilters_RequestAttributes(t *testing.T) {
	s, err := New(newFakeClient(), logr.Discard(), udsPath, false, nil, nil, "envoy-ai-gateway-ratelimit.envoy-gateway-system", 5, false)
	require.NoError(t, err)

	perRule := &clusterv3.Cluster{Name: "httproute/ns/A/rule/0"}
	require.NoError(t, s.insertUpstreamAIGatewayFilters(perRule, nil, false))
	attrs := upstreamExtProcRequestAttributes(t, perRule)
	require.NotContains(t, attrs, internalapi.XDSClusterMetadataMergedBackendPath)
	require.NotContains(t, attrs, internalapi.XDSRouteMetadataMergedBackendNamesPath)

	merged := &clusterv3.Cluster{Name: "backend/ns/openai/0"}
	require.NoError(t, s.insertUpstreamAIGatewayFilters(merged, nil, true))
	attrs = upstreamExtProcRequestAttributes(t, merged)
	require.Contains(t, attrs, internalapi.XDSClusterMetadataMergedBackendPath)
	require.Contains(t, attrs, internalapi.XDSRouteMetadataMergedBackendNamesPath)
}

// upstreamExtProcRequestAttributes returns the request attributes of the AI Gateway upstream external
// processor on the cluster.
func upstreamExtProcRequestAttributes(t *testing.T, cluster *clusterv3.Cluster) []string {
	t.Helper()
	raw, ok := cluster.TypedExtensionProtocolOptions[httpProtocolOptionsKey]
	require.True(t, ok, "cluster %s has no HttpProtocolOptions", cluster.Name)
	po := &httpv3.HttpProtocolOptions{}
	require.NoError(t, raw.UnmarshalTo(po))
	for _, f := range po.HttpFilters {
		if f.GetName() != aiGatewayExtProcName {
			continue
		}
		ep := &extprocv3.ExternalProcessor{}
		require.NoError(t, f.GetTypedConfig().UnmarshalTo(ep))
		return ep.RequestAttributes
	}
	t.Fatalf("cluster %s has no upstream external processor", cluster.Name)
	return nil
}

func TestResolveMergedBackendClusters_logsForwardProxyNotApplied(t *testing.T) {
	const merged = "backend/default/backend-a/0"
	for _, tc := range []struct {
		name, proxyAddr string
		clusters        []string
		wantLog         bool
	}{
		{name: "forward proxy on a merged cluster", proxyAddr: "proxy.example.com:3128", clusters: []string{merged}, wantLog: true},
		{name: "no forward proxy", clusters: []string{merged}},
		{name: "forward proxy on a per-rule cluster only", proxyAddr: "proxy.example.com:3128", clusters: []string{"httproute/default/myroute/rule/0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newServerWithForwardProxy(t, tc.proxyAddr)
			var buf bytes.Buffer
			s.log = logr.FromSlogHandler(slog.NewTextHandler(&buf, nil))
			// Two Envoy routes of the same AIGatewayRoute, logged once.
			routes := routeConfigOf(
				aiRoute("httproute/default/myroute/rule/0/match/0/*", tc.clusters...),
				aiRoute("httproute/default/myroute/rule/0/match/1/*", tc.clusters...),
			)
			_, err := s.resolveMergedBackendClusters(t.Context(),
				[]*clusterv3.Cluster{testCluster(merged), testCluster("httproute/default/myroute/rule/0")}, routes)
			require.NoError(t, err)
			if !tc.wantLog {
				require.NotContains(t, buf.String(), "forward proxy not supported")
				return
			}
			require.Equal(t, 1, strings.Count(buf.String(), "forward proxy not supported"), buf.String())
			require.Contains(t, buf.String(), "route=default/myroute")
			require.Contains(t, buf.String(), "forward_proxy=proxy.example.com:3128")
			require.Contains(t, buf.String(), merged)
		})
	}
}
