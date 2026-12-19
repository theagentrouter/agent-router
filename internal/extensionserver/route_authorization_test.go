// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extensionserver

import (
	"slices"
	"testing"

	egv1a1 "github.com/envoyproxy/gateway/api/v1alpha1"
	listenerv3 "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	routev3 "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	authz "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/ext_authz/v3"
	httpconnectionmanagerv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/anypb"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	ai "github.com/envoyproxy/ai-gateway/api/v1beta1"
	"github.com/envoyproxy/ai-gateway/internal/controller"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
)

func TestRouteExternalAuthorization(t *testing.T) {
	for _, tc := range []struct {
		name         string
		model, stale bool
		rules        []ai.AuthorizationMatch
	}{
		{"model", true, false, []ai.AuthorizationMatch{{Models: []string{"public"}}}},
		{"model without matches", true, false, nil},
		{"MCP", false, false, []ai.AuthorizationMatch{{Methods: []string{"tools/list"}}, {Methods: []string{"tools/call"}, Tools: []string{"catalog__writ?"}}}},
		{"stale service", true, true, []ai.AuthorizationMatch{{Models: []string{"public"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const filter = "envoy.filters.http.ext_authz/service"
			config := &ai.RouteExtAuth{ExtAuth: egv1a1.ExtAuth{HTTP: &egv1a1.HTTPExtAuthService{}}, Matches: tc.rules}
			meta := metav1.ObjectMeta{Name: "catalog", Namespace: "default", UID: "owner"}
			routeName := meta.Name
			var owner client.Object = &ai.AIGatewayRoute{ObjectMeta: meta, Spec: ai.AIGatewayRouteSpec{SecurityPolicy: &ai.ModelRouteSecurityPolicy{ExtAuth: config}}}
			if !tc.model {
				owner = &ai.MCPRoute{ObjectMeta: meta, Spec: ai.MCPRouteSpec{SecurityPolicy: &ai.MCPRouteSecurityPolicy{ExtAuth: config}}}
				routeName = internalapi.MCPMainHTTPRoutePrefix + meta.Name
			}
			hr := &gwapiv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Name: routeName, Namespace: meta.Namespace}}
			require.NoError(t, controllerutil.SetControllerReference(owner, hr, controller.Scheme))
			srv := &Server{k8sClient: fake.NewClientBuilder().WithScheme(controller.Scheme).WithObjects(owner, hr).Build()}
			revision, err := internalapi.RouteAuthorizationRevision(meta.Namespace, routeName, config)
			require.NoError(t, err)
			if tc.stale {
				revision = "previous-revision"
			}
			perRoute, err := toAny(&authz.ExtAuthzPerRoute{Override: &authz.ExtAuthzPerRoute_CheckSettings{CheckSettings: &authz.CheckSettings{ContextExtensions: map[string]string{internalapi.RouteAuthorizationContext: revision}}}})
			require.NoError(t, err)
			r := &routev3.Route{Name: "httproute/default/" + routeName + "/rule/0", Action: &routev3.Route_Route{Route: &routev3.RouteAction{}}, TypedPerFilterConfig: map[string]*anypb.Any{filter: perRoute}}
			unrelated := &routev3.Route{Name: "httproute/default/other/rule/0", Action: &routev3.Route_Route{Route: &routev3.RouteAction{}}}
			vh := &routev3.VirtualHost{Routes: []*routev3.Route{r, unrelated}}
			if tc.model {
				fallback := &routev3.Route{Name: "httproute/default/" + routeName + "/rule/1", Action: &routev3.Route_DirectResponse{DirectResponse: &routev3.DirectResponseAction{Status: 404}}, TypedPerFilterConfig: map[string]*anypb.Any{filter: perRoute}}
				vh.Routes = []*routev3.Route{r, fallback, unrelated}
			}
			rc := &routev3.RouteConfiguration{Name: "public", VirtualHosts: []*routev3.VirtualHost{vh}}
			native, err := toAny(&authz.ExtAuthz{})
			require.NoError(t, err)
			cm := &httpconnectionmanagerv3.HttpConnectionManager{RouteSpecifier: &httpconnectionmanagerv3.HttpConnectionManager_Rds{Rds: &httpconnectionmanagerv3.Rds{RouteConfigName: rc.Name}}, HttpFilters: []*httpconnectionmanagerv3.HttpFilter{{Name: filter, Disabled: true, ConfigType: &httpconnectionmanagerv3.HttpFilter_TypedConfig{TypedConfig: native}}, {Name: "router"}}}
			if tc.model {
				cm.HttpFilters = slices.Insert(cm.HttpFilters, 1, &httpconnectionmanagerv3.HttpFilter{Name: aiGatewayExtProcName})
			}
			cmAny, err := toAny(cm)
			require.NoError(t, err)
			nf := &listenerv3.Filter{ConfigType: &listenerv3.Filter_TypedConfig{TypedConfig: cmAny}}
			listener := &listenerv3.Listener{DefaultFilterChain: &listenerv3.FilterChain{Filters: []*listenerv3.Filter{nf}}}
			require.NoError(t, srv.applyRouteAuthorization(t.Context(), []*listenerv3.Listener{listener}, []*routev3.RouteConfiguration{rc}))
			require.Empty(t, unrelated.TypedPerFilterConfig)
			if tc.stale {
				require.Contains(t, r.TypedPerFilterConfig, aiGatewayExtProcName)
				require.EqualValues(t, 403, r.GetDirectResponse().GetStatus())
				require.EqualValues(t, 403, vh.Routes[1].GetDirectResponse().GetStatus())
				return
			}
			require.NoError(t, nf.GetTypedConfig().UnmarshalTo(cm))
			require.Equal(t, "router", cm.HttpFilters[len(cm.HttpFilters)-1].Name)
			if tc.model {
				require.Len(t, vh.Routes, 5)
				require.Contains(t, vh.Routes[2].TypedPerFilterConfig, filter+"/catalog")
				require.NotContains(t, vh.Routes[3].TypedPerFilterConfig, filter)
				catalog := vh.Routes[0]
				require.Contains(t, catalog.TypedPerFilterConfig, filter+"/catalog")
				require.NotContains(t, catalog.TypedPerFilterConfig, filter+"/selected")
				require.Contains(t, catalog.Match.Headers[0].GetStringMatch().GetSafeRegex().Regex, "/v1/models")
			}
			require.Contains(t, r.TypedPerFilterConfig, filter+"/selected")
			require.NotContains(t, r.TypedPerFilterConfig, filter)
			defaultSettings := &authz.ExtAuthzPerRoute{}
			require.NoError(t, vh.TypedPerFilterConfig[filter+"/selected"].UnmarshalTo(defaultSettings))
			require.True(t, defaultSettings.GetDisabled())
			if tc.rules == nil {
				require.NotContains(t, r.TypedPerFilterConfig, filter+"/selector")
				return
			}
			probe := &authz.ExtAuthz{}
			require.NoError(t, cm.HttpFilters[len(cm.HttpFilters)-3].GetTypedConfig().UnmarshalTo(probe))
			require.Equal(t, extProcUDSClusterName, probe.GetGrpcService().GetEnvoyGrpc().GetClusterName())
			require.Equal(t, !tc.model, probe.WithRequestBody != nil)
			require.Contains(t, r.TypedPerFilterConfig, filter+"/selector")
		})
	}
}
