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
	listenerv3 "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	routev3 "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
)

type mcpSnapshotReader struct {
	client.Client
	key   client.ObjectKey
	reads int
	fail  bool
}

func (r *mcpSnapshotReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*gwapiv1.HTTPRoute); ok && key == r.key {
		r.reads++
		if r.fail {
			return errors.New("simulated HTTPRoute read error")
		}
	}
	return r.Client.Get(ctx, key, obj, opts...)
}

// Envoy Gateway can translate a snapshot that still contains a rule after the
// HTTPRoute is gone. Only a confirmed missing child should suppress EDS.
func TestPostTranslateModify_DeletedMCPHTTPRoute(t *testing.T) {
	const ns, name = "default", "mixed"
	owner := &aigv1b1.MCPRoute{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: ns, UID: "owner", CreationTimestamp: metav1.Now(),
	}}
	child := &gwapiv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{
		Name: internalapi.MCPMainHTTPRoutePrefix + name, Namespace: ns, UID: "generated",
		OwnerReferences: []metav1.OwnerReference{mcpRouteControllerRef(owner)}, CreationTimestamp: metav1.Now(),
	}}
	foreign := child.DeepCopy()
	foreign.OwnerReferences = nil
	foreign.UID = "foreign"
	replacement := owner.DeepCopy()
	replacement.UID = "replacement"

	type view struct {
		parent *aigv1b1.MCPRoute
		route  *gwapiv1.HTTPRoute
		fail   bool
	}
	attached := view{parent: owner, route: child}
	parentOnly := view{parent: owner}
	childOnly := view{route: child}
	unowned := view{parent: owner, route: foreign}
	recreated := view{parent: replacement, route: child}
	newReader := func(t *testing.T, v view) *mcpSnapshotReader {
		t.Helper()
		c := &mcpSnapshotReader{Client: newFakeClient(), key: client.ObjectKeyFromObject(child), fail: v.fail}
		createMCPMainHTTPRoute(t, c, ns, "resident")
		if v.parent != nil {
			require.NoError(t, c.Create(t.Context(), v.parent.DeepCopy()))
		}
		if v.route != nil {
			require.NoError(t, c.Create(t.Context(), v.route.DeepCopy()))
		}
		return c
	}

	for _, tc := range []struct {
		name             string
		cache, api       view
		noAPI, withdrawn bool
		modify           func(*routev3.Route, *clusterv3.Cluster)
		want             string
		directReads      int
	}{
		{name: "attached", cache: attached, api: attached, want: "proxy"},
		{name: "new child visible only via API", cache: parentOnly, api: attached, want: "proxy", directReads: 1},
		{name: "new owner visible only via API", cache: childOnly, api: attached, want: "proxy"},
		{name: "child gone owner still present", cache: parentOnly, api: parentOnly, want: "empty", directReads: 1},
		{name: "both gone", want: "empty", directReads: 1},
		{name: "owner gone child still present", cache: childOnly, api: childOnly, want: "EDS"},
		{name: "unowned live HTTPRoute", cache: unowned, api: unowned, want: "EDS"},
		{name: "name reused by foreign HTTPRoute", cache: parentOnly, api: unowned, want: "EDS", directReads: 1},
		{name: "wrong owner UID", cache: recreated, api: recreated, want: "EDS", directReads: 1},
		{name: "cache miss without API reader", cache: parentOnly, noAPI: true, want: "EDS"},
		{name: "cache error", cache: view{fail: true}, api: attached, want: "EDS"},
		{name: "direct API error", cache: parentOnly, api: view{fail: true}, want: "EDS", directReads: 1},
		{name: "absent without route header", want: "EDS", directReads: 1, modify: func(r *routev3.Route, _ *clusterv3.Cluster) {
			r.RequestHeadersToAdd = nil
		}},
		{name: "absent with different header", want: "EDS", directReads: 1, modify: func(r *routev3.Route, _ *clusterv3.Cluster) {
			r.RequestHeadersToAdd[0].Header.Value = "default/other"
		}},
		{name: "absent with shared target", want: "EDS", directReads: 1, modify: func(r *routev3.Route, c *clusterv3.Cluster) {
			c.Name = "backend/default/another/80/http"
			c.EdsClusterConfig.ServiceName = c.Name
			withClusters(r, c.Name)
		}},
		{name: "absent with different EDS service", want: "EDS", directReads: 1, modify: func(_ *routev3.Route, c *clusterv3.Cluster) {
			c.EdsClusterConfig.ServiceName = "another-endpoint-set"
		}},
		{name: "untouched unrelated EDS cluster", cache: attached, api: attached, want: "EDS", modify: func(r *routev3.Route, _ *clusterv3.Cluster) {
			r.Name = "httproute/default/another/rule/0/match/0/*"
		}},
		{name: "withdrawn from snapshot", withdrawn: true, want: "absent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache, api := newReader(t, tc.cache), newReader(t, tc.api)
			var reader client.Reader = api
			if tc.noAPI {
				reader = nil
			}
			s, err := New(cache, reader, testr.New(t), udsPath, false, nil, nil, "ratelimit", 20, false)
			require.NoError(t, err)
			// Keep a live, owned route in the same snapshot throughout deletion.
			keep, valid := mcpSnapshotRule(ns, "resident")
			main, route := mcpSnapshotRule(ns, name)
			if tc.modify != nil {
				tc.modify(route, main)
			}
			before := len(route.GetRequestHeadersToAdd())
			req := &egextension.PostTranslateModifyRequest{
				Listeners: []*listenerv3.Listener{{Name: "listener"}},
				Clusters:  []*clusterv3.Cluster{keep},
				Routes:    routeConfigOf(valid),
			}
			if !tc.withdrawn {
				req.Clusters = append(req.Clusters, main)
				req.Routes = routeConfigOf(valid, route)
			}
			resp, err := s.PostTranslateModify(t.Context(), req)
			require.NoError(t, err)
			require.Equal(t, tc.directReads, api.reads)
			clusters := map[string]*clusterv3.Cluster{}
			for _, c := range resp.GetClusters() {
				clusters[c.GetName()] = c
			}
			require.Equal(t, "proxy", mcpSnapshotClusterState(t, clusters[keep.Name]))
			require.Len(t, valid.RequestHeadersToAdd, 3)
			require.Equal(t, tc.want, mcpSnapshotClusterState(t, clusters[main.Name]))
			if tc.want == "proxy" {
				require.Len(t, route.RequestHeadersToAdd, before+2)
			} else {
				require.Len(t, route.RequestHeadersToAdd, before)
			}
		})
	}
}

func mcpSnapshotRule(namespace, name string) (*clusterv3.Cluster, *routev3.Route) {
	key := "httproute/" + namespace + "/" + internalapi.MCPMainHTTPRoutePrefix + name + "/rule/0"
	cluster := &clusterv3.Cluster{
		Name:                 key,
		ClusterDiscoveryType: &clusterv3.Cluster_Type{Type: clusterv3.Cluster_EDS},
		EdsClusterConfig:     &clusterv3.Cluster_EdsClusterConfig{ServiceName: key},
	}
	route := &routev3.Route{
		Name: key + "/match/0/*",
		RequestHeadersToAdd: []*corev3.HeaderValueOption{{Header: &corev3.HeaderValue{
			Key: internalapi.MCPRouteHeader, Value: namespace + "/" + name,
		}}},
	}
	return cluster, withClusters(route, key)
}

func mcpSnapshotClusterState(t *testing.T, c *clusterv3.Cluster) string {
	t.Helper()
	if c == nil {
		return "absent"
	}
	if c.GetType() == clusterv3.Cluster_EDS {
		require.NotNil(t, c.GetEdsClusterConfig())
		require.Nil(t, c.GetLoadAssignment())
		return "EDS"
	}
	require.Equal(t, clusterv3.Cluster_STATIC, c.GetType())
	require.Nil(t, c.GetEdsClusterConfig())
	require.Equal(t, c.Name, c.GetLoadAssignment().GetClusterName())
	endpoints := c.GetLoadAssignment().GetEndpoints()
	if len(endpoints) == 0 {
		return "empty"
	}
	require.Len(t, endpoints, 1)
	require.Len(t, endpoints[0].GetLbEndpoints(), 1)
	addr := endpoints[0].GetLbEndpoints()[0].GetEndpoint().GetAddress().GetSocketAddress()
	require.Equal(t, "127.0.0.1", addr.GetAddress())
	require.Equal(t, uint32(internalapi.MCPProxyPort), addr.GetPortValue())
	return "proxy"
}
