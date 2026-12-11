// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extensionserver

import (
	"context"
	"fmt"
	"slices"
	"strings"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	listenerv3 "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	routev3 "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	authz "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/ext_authz/v3"
	httpconnectionmanagerv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"
	matcher "github.com/envoyproxy/go-control-plane/envoy/type/matcher/v3"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

type authorizationFilter struct {
	model       bool
	conditional bool
}

// The controller reference, rather than the generated HTTPRoute name, identifies
// the policy owner when user-created and generated route names overlap.
type publicRouteAuthorization struct {
	protocol string
	config   *aigv1b1.RouteExtAuth
}

func (s *Server) publicRouteAuthorization(ctx context.Context, key client.ObjectKey) (publicRouteAuthorization, error) {
	var result publicRouteAuthorization
	var route gwapiv1.HTTPRoute
	if err := s.k8sClient.Get(ctx, key, &route); err != nil {
		return result, client.IgnoreNotFound(err)
	}
	owner := metav1.GetControllerOf(&route)
	if owner == nil || !strings.HasPrefix(owner.APIVersion, aigv1b1.GroupName+"/") {
		return result, nil
	}
	ownerKey := client.ObjectKey{Namespace: key.Namespace, Name: owner.Name}
	switch owner.Kind {
	case "AIGatewayRoute":
		if key.Name != owner.Name {
			return result, nil
		}
		var model aigv1b1.AIGatewayRoute
		if err := s.k8sClient.Get(ctx, ownerKey, &model); err != nil {
			return result, client.IgnoreNotFound(err)
		}
		if model.UID == owner.UID && model.Spec.SecurityPolicy != nil {
			return publicRouteAuthorization{"model", model.Spec.SecurityPolicy.ExtAuth}, nil
		}
	case "MCPRoute":
		if key.Name != internalapi.MCPMainHTTPRoutePrefix+owner.Name {
			return result, nil
		}
		var mcp aigv1b1.MCPRoute
		if err := s.k8sClient.Get(ctx, ownerKey, &mcp); err != nil {
			return result, client.IgnoreNotFound(err)
		}
		if mcp.UID == owner.UID && mcp.Spec.SecurityPolicy != nil {
			a := mcp.Spec.SecurityPolicy.ExtAuth
			if a != nil && a.Matches != nil {
				return publicRouteAuthorization{"mcp", a}, nil
			}
		}
	}
	return result, nil
}

func (s *Server) applyRouteAuthorization(ctx context.Context, listeners []*listenerv3.Listener, routes []*routev3.RouteConfiguration) error {
	policies := map[client.ObjectKey]publicRouteAuthorization{}
	for _, rc := range routes {
		filters := map[string]authorizationFilter{}
		for _, vh := range rc.VirtualHosts {
			var err error
			var expanded []*routev3.Route
			last := 0
			for i, r := range vh.Routes {
				key, idx, ok := parseHTTPRouteRuleFromRouteName(r.Name)
				if !ok {
					continue
				}
				policy, cached := policies[key]
				if !cached {
					policy, err = s.publicRouteAuthorization(ctx, key)
					if err != nil {
						return err
					}
					policies[key] = policy
				}
				a, protocol := policy.config, policy.protocol
				if a == nil || protocol == "mcp" && idx != 0 {
					continue
				}
				catalog, err := bindRouteAuthorization(r, key, policy, filters)
				if err != nil {
					return err
				}
				if catalog != nil {
					expanded = append(expanded, vh.Routes[last:i]...)
					expanded = append(expanded, catalog)
					last = i
				}
			}
			if expanded != nil {
				vh.Routes = append(expanded, vh.Routes[last:]...)
			}
		}
		if len(filters) == 0 {
			continue
		}
		// Envoy builds its decoder chain before ext_proc can clear the route cache.
		// Keep these filters in that chain and let ext_authz consult the final route at decode time.
		disabled, err := toAny(&authz.ExtAuthzPerRoute{Override: &authz.ExtAuthzPerRoute_Disabled{Disabled: true}})
		if err != nil {
			return err
		}
		for _, vh := range rc.VirtualHosts {
			if vh.TypedPerFilterConfig == nil {
				vh.TypedPerFilterConfig = map[string]*anypb.Any{}
			}
			for name, f := range filters {
				if f.model {
					vh.TypedPerFilterConfig[name+"/catalog"] = disabled
				}
				vh.TypedPerFilterConfig[name+"/selected"] = disabled
				if f.conditional {
					vh.TypedPerFilterConfig[name+"/selector"] = disabled
				}
			}
		}
		installed := false
		for _, l := range listeners {
			chains := slices.Clone(l.FilterChains)
			if l.DefaultFilterChain != nil {
				chains = append(chains, l.DefaultFilterChain)
			}
			for _, chain := range chains {
				for _, nf := range chain.Filters {
					cm := &httpconnectionmanagerv3.HttpConnectionManager{}
					if !nf.GetTypedConfig().MessageIs(cm) {
						continue
					}
					if err := nf.GetTypedConfig().UnmarshalTo(cm); err != nil {
						return err
					}
					if cm.GetRds().GetRouteConfigName() != rc.Name {
						continue
					}
					if err := installAuthorizationFilters(cm, filters); err != nil {
						return err
					}
					installed = true
					cfg, err := toAny(cm)
					if err != nil {
						return err
					}
					nf.ConfigType = &listenerv3.Filter_TypedConfig{TypedConfig: cfg}
				}
			}
		}
		if !installed {
			return fmt.Errorf("missing listener for external authorization on %s", rc.Name)
		}
	}
	return nil
}

func bindRouteAuthorization(r *routev3.Route, key client.ObjectKey, policy publicRouteAuthorization, filters map[string]authorizationFilter) (*routev3.Route, error) {
	a, protocol := policy.config, policy.protocol
	revision, revisionErr := internalapi.RouteAuthorizationRevision(key.Namespace, key.Name, a)
	if revisionErr != nil {
		return nil, revisionErr
	}

	for name, v := range r.TypedPerFilterConfig {
		settings := &authz.ExtAuthzPerRoute{}
		if !v.MessageIs(settings) {
			continue
		}
		if err := v.UnmarshalTo(settings); err != nil {
			return nil, err
		}
		extensions := settings.GetCheckSettings().GetContextExtensions()
		if extensions[internalapi.RouteAuthorizationContext] != revision {
			continue
		}
		delete(extensions, internalapi.RouteAuthorizationContext)
		f := authorizationFilter{model: protocol == "model", conditional: a.Matches != nil}
		if prev, ok := filters[name]; ok && prev != f {
			return nil, fmt.Errorf("inconsistent external authorization filter %s", name)
		}
		filters[name] = f
		native, err := toAny(settings)
		if err != nil {
			return nil, err
		}
		// Envoy Gateway creates the native filter disabled by default. Enable only its
		// route-specific copy, after the gateway has finalized model routing.
		var catalog *routev3.Route
		if f.model {
			// The router processor serves the model catalog locally before it selects a
			// model. Preserve all route conditions and run its check before that processor.
			catalog = proto.CloneOf(r)
			catalog.Name += "/model-catalog"
			if catalog.Match == nil {
				catalog.Match = &routev3.RouteMatch{}
			}
			catalog.Match.Headers = append(catalog.Match.Headers, &routev3.HeaderMatcher{
				Name: ":path", HeaderMatchSpecifier: &routev3.HeaderMatcher_StringMatch{StringMatch: &matcher.StringMatcher{
					MatchPattern: &matcher.StringMatcher_SafeRegex{SafeRegex: &matcher.RegexMatcher{Regex: `[^?]*/v1/models(\?.*)?`}},
				}},
			})
			catalog.TypedPerFilterConfig[name+"/catalog"] = native
			delete(catalog.TypedPerFilterConfig, name)
		}
		delete(r.TypedPerFilterConfig, name)
		r.TypedPerFilterConfig[name+"/selected"] = native
		if f.conditional {
			raw, err := json.Marshal(a.Matches)
			if err != nil {
				return nil, err
			}
			contextExtensions := map[string]string{
				internalapi.RouteAuthorizationContext: name, "protocol": protocol, "matches": string(raw),
			}
			probe, err := toAny(&authz.ExtAuthzPerRoute{Override: &authz.ExtAuthzPerRoute_CheckSettings{
				CheckSettings: &authz.CheckSettings{ContextExtensions: contextExtensions},
			}})
			if err != nil {
				return nil, err
			}
			r.TypedPerFilterConfig[name+"/selector"] = probe
		}
		return catalog, nil
	}
	// The HTTPRoute and its SecurityPolicy reconcile independently.
	r.Action = &routev3.Route_DirectResponse{DirectResponse: &routev3.DirectResponseAction{Status: 403}}
	if r.TypedPerFilterConfig == nil {
		r.TypedPerFilterConfig = map[string]*anypb.Any{}
	}
	disabled, err := toAny(&routev3.FilterConfig{Disabled: true})
	if err != nil {
		return nil, err
	}
	r.TypedPerFilterConfig[aiGatewayExtProcName] = disabled
	return nil, nil
}

// installAuthorizationFilters leaves every other route's native filter intact.
// Run model checks after ext_proc has parsed the public model and cleared the route cache.
func installAuthorizationFilters(cm *httpconnectionmanagerv3.HttpConnectionManager, configs map[string]authorizationFilter) error {
	var checks, catalogChecks []*httpconnectionmanagerv3.HttpFilter
	for _, filter := range cm.HttpFilters {
		f, ok := configs[filter.Name]
		if !ok {
			continue
		}
		native := &authz.ExtAuthz{}
		if !filter.Disabled {
			return fmt.Errorf("expected route-scoped external authorization filter %s", filter.Name)
		}
		if err := filter.GetTypedConfig().UnmarshalTo(native); err != nil {
			return err
		}
		if f.model {
			catalogChecks = append(catalogChecks, &httpconnectionmanagerv3.HttpFilter{
				Name: filter.Name + "/catalog", ConfigType: &httpconnectionmanagerv3.HttpFilter_TypedConfig{TypedConfig: filter.GetTypedConfig()},
			})
		}
		if f.conditional {
			probe := &authz.ExtAuthz{
				TransportApiVersion: corev3.ApiVersion_V3,
				Services: &authz.ExtAuthz_GrpcService{GrpcService: &corev3.GrpcService{
					TargetSpecifier: &corev3.GrpcService_EnvoyGrpc_{EnvoyGrpc: &corev3.GrpcService_EnvoyGrpc{ClusterName: extProcUDSClusterName}},
				}},
				AllowedHeaders: &matcher.ListStringMatcher{Patterns: []*matcher.StringMatcher{{MatchPattern: &matcher.StringMatcher_Exact{Exact: "content-encoding"}}}},
			}
			if f.model {
				probe.MetadataContextNamespaces = []string{internalapi.AIGatewayFilterMetadataNamespace}
			} else {
				probe.WithRequestBody = &authz.BufferSettings{MaxRequestBytes: internalapi.ExtAuthSelectorBodyLimit, AllowPartialMessage: true, PackAsBytes: true}
			}
			packed, err := toAny(probe)
			if err != nil {
				return err
			}
			checks = append(checks, &httpconnectionmanagerv3.HttpFilter{Name: filter.Name + "/selector", ConfigType: &httpconnectionmanagerv3.HttpFilter_TypedConfig{TypedConfig: packed}})
			native.FilterEnabledMetadata = &matcher.MetadataMatcher{
				Filter: "envoy.filters.http.ext_authz",
				Path:   []*matcher.MetadataMatcher_PathSegment{{Segment: &matcher.MetadataMatcher_PathSegment_Key{Key: filter.Name}}},
				Value:  &matcher.ValueMatcher{MatchPattern: &matcher.ValueMatcher_BoolMatch{BoolMatch: true}},
				Invert: true,
			}
		}
		packed, err := toAny(native)
		if err != nil {
			return err
		}
		checks = append(checks, &httpconnectionmanagerv3.HttpFilter{Name: filter.Name + "/selected", ConfigType: &httpconnectionmanagerv3.HttpFilter_TypedConfig{TypedConfig: packed}})
	}
	for name := range configs {
		if !slices.ContainsFunc(checks, func(f *httpconnectionmanagerv3.HttpFilter) bool { return f.Name == name+"/selected" }) {
			return fmt.Errorf("missing native external authorization filter %s", name)
		}
	}
	last := len(cm.HttpFilters) - 1
	early := slices.IndexFunc(cm.HttpFilters, func(f *httpconnectionmanagerv3.HttpFilter) bool { return f.Name == aiGatewayExtProcName })
	if early < 0 {
		early = last
	}
	cm.HttpFilters = slices.Insert(cm.HttpFilters, last, checks...)
	cm.HttpFilters = slices.Insert(cm.HttpFilters, early, catalogChecks...)
	return nil
}
