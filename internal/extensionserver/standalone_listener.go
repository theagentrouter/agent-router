// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extensionserver

import (
	"fmt"
	"net"
	"regexp"
	"slices"
	"strings"

	listenerv3 "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	rbacconfigv3 "github.com/envoyproxy/go-control-plane/envoy/config/rbac/v3"
	routev3 "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	rbacv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/rbac/v3"
	httpconnectionmanagerv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"
	matcherv3 "github.com/envoyproxy/go-control-plane/envoy/type/matcher/v3"
	"github.com/envoyproxy/go-control-plane/pkg/wellknown"
)

const (
	// standaloneLocalOriginFilterName is the name of the RBAC filter that aigw run adds in front
	// of every Gateway listener to reject requests from web pages that are not served from the
	// local machine. See hardenStandaloneListeners.
	standaloneLocalOriginFilterName = "aigateway.standalone.local-origin"
	// envoyGatewayReadyListenerPrefix is the name prefix of the readiness listener Envoy Gateway
	// adds to every proxy. It is not a Gateway listener and is left untouched.
	envoyGatewayReadyListenerPrefix = "envoy-gateway-proxy-ready"

	// defaultLocalHostsRegex matches the names of the local machine that are always accepted.
	defaultLocalHostsRegex = `localhost|127\.0\.0\.1|\[::1\]`
)

// localHostsRegex returns the alternatives matching a host name of the local machine: the default
// ones, plus listenAddress when it is another loopback address (e.g. 127.0.0.2), so that clients
// using the address the gateway listens on are accepted.
func localHostsRegex(listenAddress string) string {
	ip := net.ParseIP(listenAddress)
	if ip == nil || !ip.IsLoopback() {
		return defaultLocalHostsRegex
	}
	host := "[" + ip.String() + "]"
	if v4 := ip.To4(); v4 != nil {
		host = v4.String()
	}
	if host == "127.0.0.1" || host == "[::1]" {
		return defaultLocalHostsRegex
	}
	return defaultLocalHostsRegex + "|" + regexp.QuoteMeta(host)
}

// localOriginRegex matches an Origin header of a page served from the local machine.
// Case-insensitive through the RE2 flag: Envoy rejects ignore_case on safe_regex matchers.
func localOriginRegex(listenAddress string) string {
	return `(?i)^https?://(` + localHostsRegex(listenAddress) + `)(:[0-9]+)?$`
}

// localHostRegex matches a Host (:authority) header naming the local machine.
func localHostRegex(listenAddress string) string {
	return `(?i)^(` + localHostsRegex(listenAddress) + `)(:[0-9]+)?$`
}

// SetStandaloneListenerAddress sets the IP address the Gateway listeners bind to in stand-alone
// mode (aigw run). Envoy Gateway always binds Gateway listeners to all interfaces, which would
// expose the gateway, and the credentials it injects upstream, to the whole network.
//
// When the address is a loopback address, requests whose Host header does not name the local
// machine are also rejected, so that web pages cannot reach the gateway through DNS rebinding.
func (s *Server) SetStandaloneListenerAddress(address string) {
	s.standaloneListenerAddress = address
}

// hardenStandaloneListeners protects the Gateway listeners of aigw run, which serve the user's
// LLM providers and MCP servers with the user's own credentials and have no client authentication:
//
//   - The listeners bind to standaloneListenerAddress (loopback by default) instead of all interfaces.
//   - An RBAC filter rejects requests with an Origin header that is not a local origin, so a web page
//     open in the user's browser cannot use the gateway (directly, or through DNS rebinding). Browsers
//     send Origin on every non-GET request, and every MCP or LLM call starts with a POST.
//   - When bound to loopback, the RBAC filter also rejects requests whose Host does not name the local
//     machine, as the MCP specification requires for local servers to prevent DNS rebinding.
//
// It is a no-op outside stand-alone mode.
func (s *Server) hardenStandaloneListeners(listeners []*listenerv3.Listener) error {
	if !s.isStandAloneMode {
		return nil
	}
	filter, err := buildStandaloneLocalOriginFilter(s.standaloneListenerAddress)
	if err != nil {
		return err
	}
	for _, l := range listeners {
		if l.Name == mcpBackendListenerName || strings.HasPrefix(l.Name, envoyGatewayReadyListenerPrefix) {
			continue
		}
		if s.standaloneListenerAddress != "" {
			if sa := l.GetAddress().GetSocketAddress(); sa != nil {
				sa.Address = s.standaloneListenerAddress
				// The IPv4-compat flag only applies to the IPv6 wildcard address.
				sa.Ipv4Compat = false
			}
		}
		filterChains := l.GetFilterChains()
		if l.DefaultFilterChain != nil {
			filterChains = append(filterChains, l.DefaultFilterChain)
		}
		for _, chain := range filterChains {
			if !slices.ContainsFunc(chain.Filters, func(f *listenerv3.Filter) bool { return f.Name == wellknown.HTTPConnectionManager }) {
				continue // e.g. TCP routes: there are no HTTP requests to check.
			}
			// Fail closed: a listener serving HTTP must not be left without the filter.
			hcm, hcmIndex, findErr := findHCM(chain)
			if findErr != nil {
				return fmt.Errorf("failed to read the HTTP connection manager of listener %s: %w", l.Name, findErr)
			}
			if hasHTTPFilter(hcm.HttpFilters, standaloneLocalOriginFilterName) {
				continue
			}
			// First, so that it runs before any filter that calls out or injects credentials.
			hcm.HttpFilters = append([]*httpconnectionmanagerv3.HttpFilter{filter}, hcm.HttpFilters...)
			hcmAny, anyErr := toAny(hcm)
			if anyErr != nil {
				return anyErr
			}
			chain.Filters[hcmIndex].ConfigType = &listenerv3.Filter_TypedConfig{TypedConfig: hcmAny}
		}
	}
	return nil
}

// buildStandaloneLocalOriginFilter builds the RBAC filter that denies requests from non-local web
// origins and, when listenAddress is a loopback address, requests whose Host does not name the
// local machine.
func buildStandaloneLocalOriginFilter(listenAddress string) (*httpconnectionmanagerv3.HttpFilter, error) {
	policies := map[string]*rbacconfigv3.Policy{
		"non-local-origin": {
			Permissions: []*rbacconfigv3.Permission{{Rule: &rbacconfigv3.Permission_Any{Any: true}}},
			Principals: []*rbacconfigv3.Principal{andPrincipals(
				headerPrincipal(&routev3.HeaderMatcher{
					Name:                 "origin",
					HeaderMatchSpecifier: &routev3.HeaderMatcher_PresentMatch{PresentMatch: true},
				}),
				notPrincipal(headerPrincipal(regexHeaderMatcher("origin", localOriginRegex(listenAddress)))),
			)},
		},
	}
	if isLoopbackAddress(listenAddress) {
		policies["non-local-host"] = &rbacconfigv3.Policy{
			Permissions: []*rbacconfigv3.Permission{{Rule: &rbacconfigv3.Permission_Any{Any: true}}},
			Principals: []*rbacconfigv3.Principal{
				notPrincipal(headerPrincipal(regexHeaderMatcher(":authority", localHostRegex(listenAddress)))),
			},
		}
	}
	cfg := &rbacv3.RBAC{
		Rules: &rbacconfigv3.RBAC{
			Action:   rbacconfigv3.RBAC_DENY,
			Policies: policies,
		},
	}
	cfgAny, err := toAny(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal the local origin RBAC filter: %w", err)
	}
	return &httpconnectionmanagerv3.HttpFilter{
		Name:       standaloneLocalOriginFilterName,
		ConfigType: &httpconnectionmanagerv3.HttpFilter_TypedConfig{TypedConfig: cfgAny},
	}, nil
}

func regexHeaderMatcher(name, regex string) *routev3.HeaderMatcher {
	return &routev3.HeaderMatcher{
		Name: name,
		HeaderMatchSpecifier: &routev3.HeaderMatcher_StringMatch{StringMatch: &matcherv3.StringMatcher{
			MatchPattern: &matcherv3.StringMatcher_SafeRegex{SafeRegex: &matcherv3.RegexMatcher{Regex: regex}},
		}},
	}
}

func headerPrincipal(m *routev3.HeaderMatcher) *rbacconfigv3.Principal {
	return &rbacconfigv3.Principal{Identifier: &rbacconfigv3.Principal_Header{Header: m}}
}

func notPrincipal(p *rbacconfigv3.Principal) *rbacconfigv3.Principal {
	return &rbacconfigv3.Principal{Identifier: &rbacconfigv3.Principal_NotId{NotId: p}}
}

func andPrincipals(ps ...*rbacconfigv3.Principal) *rbacconfigv3.Principal {
	return &rbacconfigv3.Principal{Identifier: &rbacconfigv3.Principal_AndIds{AndIds: &rbacconfigv3.Principal_Set{Ids: ps}}}
}

func hasHTTPFilter(filters []*httpconnectionmanagerv3.HttpFilter, name string) bool {
	for _, f := range filters {
		if f.Name == name {
			return true
		}
	}
	return false
}

// isLoopbackAddress reports whether address is a loopback IP address.
func isLoopbackAddress(address string) bool {
	ip := net.ParseIP(address)
	return ip != nil && ip.IsLoopback()
}
