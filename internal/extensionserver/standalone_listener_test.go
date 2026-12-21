// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extensionserver

import (
	"regexp"
	"testing"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	listenerv3 "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	rbacconfigv3 "github.com/envoyproxy/go-control-plane/envoy/config/rbac/v3"
	rbacv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/rbac/v3"
	routerv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/router/v3"
	httpconnectionmanagerv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"
	"github.com/envoyproxy/go-control-plane/pkg/wellknown"
	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
)

func newTestHTTPListener(t *testing.T, name, address string) *listenerv3.Listener {
	t.Helper()
	router, err := toAny(&routerv3.Router{})
	require.NoError(t, err)
	hcm, err := toAny(&httpconnectionmanagerv3.HttpConnectionManager{
		StatPrefix: name,
		HttpFilters: []*httpconnectionmanagerv3.HttpFilter{
			{Name: aiGatewayExtProcName},
			{Name: wellknown.Router, ConfigType: &httpconnectionmanagerv3.HttpFilter_TypedConfig{TypedConfig: router}},
		},
	})
	require.NoError(t, err)
	return &listenerv3.Listener{
		Name: name,
		Address: &corev3.Address{Address: &corev3.Address_SocketAddress{SocketAddress: &corev3.SocketAddress{
			Address:       address,
			PortSpecifier: &corev3.SocketAddress_PortValue{PortValue: 1975},
			Ipv4Compat:    address == "::",
		}}},
		DefaultFilterChain: &listenerv3.FilterChain{Filters: []*listenerv3.Filter{{
			Name:       wellknown.HTTPConnectionManager,
			ConfigType: &listenerv3.Filter_TypedConfig{TypedConfig: hcm},
		}}},
	}
}

func listenerHTTPFilters(t *testing.T, l *listenerv3.Listener) []*httpconnectionmanagerv3.HttpFilter {
	t.Helper()
	hcm, _, err := findHCM(l.DefaultFilterChain)
	require.NoError(t, err)
	return hcm.HttpFilters
}

func localOriginRBAC(t *testing.T, f *httpconnectionmanagerv3.HttpFilter) *rbacconfigv3.RBAC {
	t.Helper()
	cfg := &rbacv3.RBAC{}
	require.NoError(t, f.GetTypedConfig().UnmarshalTo(cfg))
	return cfg.Rules
}

func TestHardenStandaloneListeners(t *testing.T) {
	t.Run("not stand-alone", func(t *testing.T) {
		s := &Server{log: testr.New(t), standaloneListenerAddress: "127.0.0.1"}
		l := newTestHTTPListener(t, "default/aigw-run/http", "0.0.0.0")
		require.NoError(t, s.hardenStandaloneListeners([]*listenerv3.Listener{l}))
		require.Equal(t, "0.0.0.0", l.Address.GetSocketAddress().Address)
		require.Len(t, listenerHTTPFilters(t, l), 2)
	})

	t.Run("loopback", func(t *testing.T) {
		s := &Server{log: testr.New(t), isStandAloneMode: true, standaloneListenerAddress: "127.0.0.1"}
		gw := newTestHTTPListener(t, "default/aigw-run/http", "::")
		ready := newTestHTTPListener(t, "envoy-gateway-proxy-ready-0.0.0.0-19003", "0.0.0.0")
		backend := newTestHTTPListener(t, mcpBackendListenerName, "127.0.0.1")
		listeners := []*listenerv3.Listener{gw, ready, backend}

		require.NoError(t, s.hardenStandaloneListeners(listeners))

		require.Equal(t, "127.0.0.1", gw.Address.GetSocketAddress().Address)
		require.False(t, gw.Address.GetSocketAddress().Ipv4Compat)
		filters := listenerHTTPFilters(t, gw)
		require.Len(t, filters, 3)
		require.Equal(t, standaloneLocalOriginFilterName, filters[0].Name, "must run before the extproc that injects credentials")
		rules := localOriginRBAC(t, filters[0])
		require.NoError(t, rules.ValidateAll())
		require.NotContains(t, protojson.Format(rules), "ignoreCase", "Envoy rejects ignore_case on safe_regex matchers")
		require.Equal(t, rbacconfigv3.RBAC_DENY, rules.Action)
		require.Contains(t, rules.Policies, "non-local-origin")
		require.Contains(t, rules.Policies, "non-local-host")

		// The readiness and internal MCP backend listeners are untouched.
		require.Equal(t, "0.0.0.0", ready.Address.GetSocketAddress().Address)
		require.Len(t, listenerHTTPFilters(t, ready), 2)
		require.Len(t, listenerHTTPFilters(t, backend), 2)

		// Idempotent across translations.
		require.NoError(t, s.hardenStandaloneListeners(listeners))
		require.Len(t, listenerHTTPFilters(t, gw), 3)
	})

	t.Run("other loopback address", func(t *testing.T) {
		s := &Server{log: testr.New(t), isStandAloneMode: true, standaloneListenerAddress: "127.0.0.2"}
		gw := newTestHTTPListener(t, "default/aigw-run/http", "0.0.0.0")
		require.NoError(t, s.hardenStandaloneListeners([]*listenerv3.Listener{gw}))
		require.Equal(t, "127.0.0.2", gw.Address.GetSocketAddress().Address)
		rules := localOriginRBAC(t, listenerHTTPFilters(t, gw)[0])
		require.NoError(t, rules.ValidateAll())
		hostRegex := rules.Policies["non-local-host"].Principals[0].GetNotId().GetHeader().GetStringMatch().GetSafeRegex().GetRegex()
		require.Regexp(t, hostRegex, "127.0.0.2:1975")
	})

	t.Run("all interfaces", func(t *testing.T) {
		s := &Server{log: testr.New(t), isStandAloneMode: true, standaloneListenerAddress: "0.0.0.0"}
		gw := newTestHTTPListener(t, "default/aigw-run/http", "0.0.0.0")
		require.NoError(t, s.hardenStandaloneListeners([]*listenerv3.Listener{gw}))
		require.Equal(t, "0.0.0.0", gw.Address.GetSocketAddress().Address)
		filters := listenerHTTPFilters(t, gw)
		require.Equal(t, standaloneLocalOriginFilterName, filters[0].Name)
		rules := localOriginRBAC(t, filters[0])
		// The Origin check still protects against web pages; the Host check would reject remote clients.
		require.Contains(t, rules.Policies, "non-local-origin")
		require.NotContains(t, rules.Policies, "non-local-host")
	})

	t.Run("no address keeps the Envoy Gateway one", func(t *testing.T) {
		s := &Server{log: testr.New(t), isStandAloneMode: true}
		gw := newTestHTTPListener(t, "default/aigw-run/http", "0.0.0.0")
		require.NoError(t, s.hardenStandaloneListeners([]*listenerv3.Listener{gw}))
		require.Equal(t, "0.0.0.0", gw.Address.GetSocketAddress().Address)
		require.Equal(t, standaloneLocalOriginFilterName, listenerHTTPFilters(t, gw)[0].Name)
	})

	t.Run("listener without HCM", func(t *testing.T) {
		s := &Server{log: testr.New(t), isStandAloneMode: true, standaloneListenerAddress: "127.0.0.1"}
		tcp := &listenerv3.Listener{
			Name: "default/aigw-run/tcp",
			Address: &corev3.Address{Address: &corev3.Address_SocketAddress{SocketAddress: &corev3.SocketAddress{
				Address: "0.0.0.0", PortSpecifier: &corev3.SocketAddress_PortValue{PortValue: 1976},
			}}},
			FilterChains: []*listenerv3.FilterChain{{Filters: []*listenerv3.Filter{{Name: wellknown.TCPProxy}}}},
		}
		require.NoError(t, s.hardenStandaloneListeners([]*listenerv3.Listener{tcp}))
		require.Equal(t, "127.0.0.1", tcp.Address.GetSocketAddress().Address)
		require.Len(t, tcp.FilterChains[0].Filters, 1)
	})

	t.Run("invalid HCM fails closed", func(t *testing.T) {
		s := &Server{log: testr.New(t), isStandAloneMode: true, standaloneListenerAddress: "127.0.0.1"}
		gw := newTestHTTPListener(t, "default/aigw-run/http", "0.0.0.0")
		// An HCM whose typed config is not an HttpConnectionManager cannot be read.
		bogus, err := toAny(&routerv3.Router{})
		require.NoError(t, err)
		gw.DefaultFilterChain.Filters[0].ConfigType = &listenerv3.Filter_TypedConfig{TypedConfig: bogus}
		require.ErrorContains(t, s.hardenStandaloneListeners([]*listenerv3.Listener{gw}),
			"failed to read the HTTP connection manager of listener default/aigw-run/http")
	})
}

// TestLocalOriginRegexes checks the regular expressions the RBAC filter uses, with Go's RE2, which is
// the engine Envoy uses for safe_regex. Envoy matches the whole header value.
func TestLocalOriginRegexes(t *testing.T) {
	origin := regexp.MustCompile(localOriginRegex("127.0.0.1"))
	for _, o := range []string{"http://localhost", "http://localhost:6274", "https://127.0.0.1:1975", "http://[::1]:1975", "HTTP://LOCALHOST:3000"} {
		require.True(t, origin.MatchString(o), o)
	}
	for _, o := range []string{
		"http://evil.example:1975",
		"http://evil.example",
		"http://localhost.evil.example",
		"http://127.0.0.1.nip.io:1975",
		"http://localhost:1975@evil.example",
		"null",
		"file://",
		"chrome-extension://abcdef",
	} {
		require.False(t, origin.MatchString(o), o)
	}

	host := regexp.MustCompile(localHostRegex("127.0.0.1"))
	for _, h := range []string{"localhost", "localhost:1975", "127.0.0.1:1975", "[::1]:1975", "LOCALHOST:1975"} {
		require.True(t, host.MatchString(h), h)
	}
	for _, h := range []string{"evil.example:1975", "localhost.evil.example:1975", "127.0.0.1.nip.io:1975", "192.168.1.5:1975", "aigw:1975"} {
		require.False(t, host.MatchString(h), h)
	}
}

func TestLocalRegexesListenAddress(t *testing.T) {
	// Other loopback addresses the gateway listens on are accepted, and only those.
	host := regexp.MustCompile(localHostRegex("127.0.0.2"))
	for _, h := range []string{"127.0.0.2:1975", "127.0.0.2", "localhost:1975", "127.0.0.1:1975", "[::1]:1975"} {
		require.True(t, host.MatchString(h), h)
	}
	for _, h := range []string{"127.0.0.3:1975", "127x0x0x2:1975", "127.0.0.2.evil.example:1975"} {
		require.False(t, host.MatchString(h), h)
	}
	require.True(t, regexp.MustCompile(localOriginRegex("127.0.0.2")).MatchString("http://127.0.0.2:3000"))
	require.False(t, regexp.MustCompile(localOriginRegex("127.0.0.2")).MatchString("http://127.0.0.3:3000"))

	// Addresses already covered, and non-loopback addresses, add nothing.
	for _, a := range []string{"127.0.0.1", "::1", "0.0.0.0", "192.168.1.5", "::", ""} {
		require.Equal(t, defaultLocalHostsRegex, localHostsRegex(a), a)
	}
	// An IPv4-mapped loopback address is matched in its dotted form.
	require.Equal(t, defaultLocalHostsRegex+`|127\.0\.0\.2`, localHostsRegex("::ffff:127.0.0.2"))
}

func TestIsLoopbackAddress(t *testing.T) {
	require.True(t, isLoopbackAddress("127.0.0.1"))
	require.True(t, isLoopbackAddress("::1"))
	require.False(t, isLoopbackAddress("0.0.0.0"))
	require.False(t, isLoopbackAddress("::"))
	require.False(t, isLoopbackAddress("192.168.1.5"))
	require.False(t, isLoopbackAddress(""))
}
