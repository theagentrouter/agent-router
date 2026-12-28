// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"context"
	"crypto/sha256"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/tracing/tracingapi"
)

type (
	// ProxyConfig holds the main MCP proxy configuration.
	// This implements [filterapi.ConfigReceiver] to gets the up-to-date configuration.
	ProxyConfig struct {
		*mcpProxyConfig
		// Publish complete configuration snapshots to HTTP requests. Do not
		// hold this lock across a backend operation or an SSE stream.
		configMu           sync.RWMutex
		sessions           *upstreamSessionPool
		generation         uint64
		toolChangeSignaler changeSignaler // signals tool changes to active sessions.
		l                  *slog.Logger
		// sessionCrypto is the session crypto configured at startup (from command line flags). It is
		// only used when the loaded filter config does not carry its own session encryption config.
		sessionCrypto              SessionCrypto
		tracer                     tracingapi.MCPTracer
		client                     http.Client
		logRequestHeaderAttributes map[string]string
		maxRequestBodySize         int64 // maximum allowed POST body size in bytes
	}

	mcpProxyConfig struct {
		discovery           *discoveryCache
		backendListenerAddr string
		routes              map[filterapi.MCPRouteName]*mcpProxyConfigRoute // route name -> backends of that route.
		// sessionCrypto is built from the session encryption config delivered in the filter config.
		// It is nil when the filter config does not carry one.
		sessionCrypto  SessionCrypto
		sessionTargets map[sessionTarget]struct{}
	}

	mcpProxyConfigRoute struct {
		// Digest of the approved route, independent of map order and
		// any later changes to the caller's configuration.
		callbackDigest    [sha256.Size]byte
		callbackRoute     string
		subscriptionRoute string
		// Callbacks and subscriptions require separate opt-ins.
		legacyListen              bool
		modernListen              bool
		legacyCallbacks           bool
		modernCallbacks           bool
		autoTranslation           bool
		legacyToModern            bool
		modernToLegacyUnavailable bool
		legacyTargets             map[filterapi.MCPBackendName]sessionTarget
		backends                  map[filterapi.MCPBackendName]filterapi.MCPBackend
		toolSelectors             map[filterapi.MCPBackendName]*toolSelector
		promptSelectors           map[filterapi.MCPBackendName]*toolSelector
		authorization             *compiledAuthorization
		// backendSelector reuses the same compiledAuthorization machinery as authorization
		// above, but is evaluated once per candidate backend in newSession() instead of
		// per JSON-RPC method call.
		backendSelector *compiledAuthorization
		// prm is the OAuth protected resource metadata served for this route, if any.
		// The resource identifier is derived per request rather than stored here; see
		// resourceIdentifier in oauth.go.
		// Deliberately not compared by sameTools (it isn't a tool change); LoadConfig builds new route
		// objects and swaps in the new config every time.
		prm            *filterapi.MCPRouteOAuthProtectedResourceMetadata
		forwardHeaders []string
		// routePrefixMode is the route-level fallback when a backend has no per-backend PrefixMode set.
		routePrefixMode filterapi.PrefixMode

		// neverModeToolIndex maps a bare tool name to the backend that owns it, for every backend
		// whose effective PrefixMode is Never. It is computed once here, at config load, from each
		// such backend's declared toolSelector.include (admission-time validation requires this to
		// be set and unique across backends for Never-mode backends — see validatePerBackendPrefixMode
		// in internal/controller/mcp_route.go). Because it lives on the route config rather than on
		// a per-client session, tool-call routing can resolve bare names directly from here without
		// depending on session state that doesn't survive across the separate HTTP requests a real
		// MCP session is made of.
		neverModeToolIndex map[string]string

		// neverModePromptIndex is the prompt equivalent of neverModeToolIndex, populated only for
		// backends that opt in by declaring promptSelector.include. Never-mode backends that don't
		// declare a promptSelector keep their prompts prefixed (see mergePromptsList) since there is
		// no admission-validated, unique set of names to expose bare for them.
		neverModePromptIndex map[string]string
	}

	// toolSelector filters tools using include and exclude patterns with exact matches or regular expressions.
	// Exclude rules take precedence over include rules (deny-wins).
	toolSelector struct {
		include        map[string]struct{}
		includeRegexps []*regexp.Regexp
		exclude        map[string]struct{}
		excludeRegexps []*regexp.Regexp
	}

	// changeSignaler is an interface for signaling configuration changes to multiple
	// watchers.
	changeSignaler interface {
		// Watch returns a channel that is closed then the configuration changes.
		// The channel should be obtained by calling this method every time when used in a loop,
		// because it will be closed and recreated after each signal is sent.
		Watch() <-chan struct{}
		// Signal all watchers that the configuration has changed.
		Signal()
	}

	multiWatcherSignaler struct {
		mu     sync.Mutex
		notify chan struct{}
	}
)

func (m *mcpProxyConfig) sameTools(other *mcpProxyConfig) bool {
	if m == nil || other == nil {
		return m == other
	}
	return maps.EqualFunc(m.routes, other.routes, func(a, b *mcpProxyConfigRoute) bool {
		return a.sameTools(b)
	})
}

// effectivePrefixMode returns the effective PrefixMode for the given backend.
// Per-backend PrefixMode takes precedence; falls back to route-level PrefixMode.
// An empty string (zero value) for either field is treated as Always (the default).
func (m *mcpProxyConfigRoute) effectivePrefixMode(backendName filterapi.MCPBackendName) filterapi.PrefixMode {
	if backend, ok := m.backends[backendName]; ok && backend.PrefixMode != "" {
		return backend.PrefixMode
	}
	return m.routePrefixMode
}

func (m *mcpProxyConfigRoute) sameTools(other *mcpProxyConfigRoute) bool {
	if m == nil || other == nil {
		return m == other
	}
	if !equalKeys(m.backends, other.backends) {
		return false
	}
	if !m.authorization.same(other.authorization) {
		return false
	}
	// neverModeToolIndex/neverModePromptIndex catch PrefixMode and include-list changes that
	// don't touch toolSelectors/promptSelectors directly, so reload correctly signals
	// notifications/tools(prompts)/list_changed for those too.
	if !maps.Equal(m.neverModeToolIndex, other.neverModeToolIndex) {
		return false
	}
	if !maps.Equal(m.neverModePromptIndex, other.neverModePromptIndex) {
		return false
	}
	if !maps.EqualFunc(m.promptSelectors, other.promptSelectors, func(a, b *toolSelector) bool {
		return a.sameTools(b)
	}) {
		return false
	}
	return maps.EqualFunc(m.toolSelectors, other.toolSelectors, func(a, b *toolSelector) bool {
		return a.sameTools(b)
	})
}

var sortRegexpAsString = func(a, b *regexp.Regexp) int { return strings.Compare(a.String(), b.String()) }

func equalKeys[K comparable, V any](m1, m2 map[K]V) bool {
	return maps.EqualFunc(m1, m2, func(_, _ V) bool { return true })
}

// buildSelector compiles a toolSelector from raw include/exclude patterns shared by
// MCPToolSelector and MCPPromptSelector. includeKind/excludeKind are used only to make compile
// errors legible (e.g. "include", "prompt exclude").
func buildSelector(include, includeRegex, exclude, excludeRegex []string, includeKind, excludeKind string, backendName filterapi.MCPBackendName, routeName filterapi.MCPRouteName) (*toolSelector, error) {
	ts := &toolSelector{
		include: make(map[string]struct{}, len(include)),
		exclude: make(map[string]struct{}, len(exclude)),
	}
	for _, name := range include {
		ts.include[name] = struct{}{}
	}
	includeRegexps, err := compileRegexps(includeRegex, includeKind, backendName, routeName)
	if err != nil {
		return nil, err
	}
	ts.includeRegexps = includeRegexps
	for _, name := range exclude {
		ts.exclude[name] = struct{}{}
	}
	excludeRegexps, err := compileRegexps(excludeRegex, excludeKind, backendName, routeName)
	if err != nil {
		return nil, err
	}
	ts.excludeRegexps = excludeRegexps
	return ts, nil
}

func compileRegexps(exprs []string, kind string, backendName filterapi.MCPBackendName, routeName filterapi.MCPRouteName) ([]*regexp.Regexp, error) {
	var regexps []*regexp.Regexp
	for _, expr := range exprs {
		re, err := regexp.Compile(expr)
		if err != nil {
			return nil, fmt.Errorf("failed to compile %s regex %q for backend %q in route %q: %w", kind, expr, backendName, routeName, err)
		}
		regexps = append(regexps, re)
	}
	return regexps, nil
}

func (t *toolSelector) sameTools(other *toolSelector) bool {
	if t == nil || other == nil {
		return t == other
	}
	if !equalKeys(t.include, other.include) {
		return false
	}
	if !equalKeys(t.exclude, other.exclude) {
		return false
	}
	tIncludeRegexps := slices.Clone(t.includeRegexps)
	otherIncludeRegexps := slices.Clone(other.includeRegexps)
	slices.SortFunc(tIncludeRegexps, sortRegexpAsString)
	slices.SortFunc(otherIncludeRegexps, sortRegexpAsString)
	if !slices.EqualFunc(tIncludeRegexps, otherIncludeRegexps,
		func(a, b *regexp.Regexp) bool {
			return a.String() == b.String()
		}) {
		return false
	}
	tExcludeRegexps := slices.Clone(t.excludeRegexps)
	otherExcludeRegexps := slices.Clone(other.excludeRegexps)
	slices.SortFunc(tExcludeRegexps, sortRegexpAsString)
	slices.SortFunc(otherExcludeRegexps, sortRegexpAsString)
	return slices.EqualFunc(tExcludeRegexps, otherExcludeRegexps,
		func(a, b *regexp.Regexp) bool {
			return a.String() == b.String()
		})
}

func (t *toolSelector) allows(tool string) bool {
	// Check exclude filters first (deny-wins).
	if len(t.exclude) > 0 {
		if _, ok := t.exclude[tool]; ok {
			return false
		}
	}
	if len(t.excludeRegexps) > 0 {
		for _, re := range t.excludeRegexps {
			if re.MatchString(tool) {
				return false
			}
		}
	}

	// Check include filters - if no filter, allow all; if filter exists, allow only matches.
	if len(t.include) > 0 {
		_, ok := t.include[tool]
		return ok
	}
	if len(t.includeRegexps) > 0 {
		for _, re := range t.includeRegexps {
			if re.MatchString(tool) {
				return true
			}
		}
		return false
	}
	// No include filters, allow all (that passed exclude checks).
	return true
}

// LoadConfig implements [extproc.ConfigReceiver.LoadConfig] which will be called
// when the configuration is updated on the file system.
func (p *ProxyConfig) LoadConfig(_ context.Context, config *filterapi.Config) (loadErr error) {
	newConfig := &mcpProxyConfig{}
	mcpConfig := config.MCPConfig
	if mcpConfig == nil {
		p.publishConfig(nil)
		return nil
	}

	defer func() {
		if loadErr != nil {
			p.withdrawChangedTranslations(mcpConfig.Routes)
		}
	}()

	// Talk to the backend MCP listener on the local Envoy instance.
	targets, err := compileSessionTargets(mcpConfig.Routes)
	if err != nil {
		return err
	}
	newConfig.sessionTargets = targets
	newConfig.backendListenerAddr = mcpConfig.BackendListenerAddr
	newConfig.sessionCrypto = sessionCryptoFromConfig(mcpConfig.SessionEncryption)

	// Build a map of routes to backends.
	// Each route has its own set of backends. For a given downstream request,
	// the MCP proxy initializes sessions only with the backends tied to that route.
	newConfig.routes = make(map[filterapi.MCPRouteName]*mcpProxyConfigRoute, len(mcpConfig.Routes))

	for i := range mcpConfig.Routes {
		route := &mcpConfig.Routes[i]
		compiledAuth, err := compileAuthorization(route.Authorization)
		if err != nil {
			return fmt.Errorf("failed to compile authorization rules for route %s: %w", route.Name, err)
		}
		compiledBackendSel, err := compileAuthorization(route.BackendSelector)
		if err != nil {
			return fmt.Errorf("failed to compile backend selector rules for route %s: %w", route.Name, err)
		}

		r := &mcpProxyConfigRoute{
			autoTranslation:           route.AutoTranslation,
			legacyToModern:            route.LegacyToModern,
			modernToLegacyUnavailable: route.ModernToLegacyUnavailable,
			backends:                  make(map[filterapi.MCPBackendName]filterapi.MCPBackend, len(route.Backends)),
			toolSelectors:             make(map[filterapi.MCPBackendName]*toolSelector, len(route.Backends)),
			promptSelectors:           make(map[filterapi.MCPBackendName]*toolSelector, len(route.Backends)),
			authorization:             compiledAuth,
			backendSelector:           compiledBackendSel,
			prm:                       route.ProtectedResourceMetadata,
			forwardHeaders:            route.ForwardHeaders,
			routePrefixMode:           route.PrefixMode,
		}
		for _, backend := range route.Backends {
			r.backends[backend.Name] = backend
			if s := backend.ToolSelector; s != nil {
				ts, err := buildSelector(s.Include, s.IncludeRegex, s.Exclude, s.ExcludeRegex, "include", "exclude", backend.Name, route.Name)
				if err != nil {
					return err
				}
				r.toolSelectors[backend.Name] = ts
			}
			if s := backend.PromptSelector; s != nil {
				ps, err := buildSelector(s.Include, s.IncludeRegex, s.Exclude, s.ExcludeRegex, "prompt include", "prompt exclude", backend.Name, route.Name)
				if err != nil {
					return err
				}
				r.promptSelectors[backend.Name] = ps
			}
		}

		if route.TranslationCallbacks || route.TranslationSubscriptions {
			if route.Authorization == nil || !route.Authorization.VerifiedJWT ||
				(!route.LegacyToModern && !route.ModernToLegacy && !route.ModernToLegacyUnavailable && !route.AutoTranslation) || len(route.Backends) == 0 {
				return fmt.Errorf("interactive translation requires a translation direction and verified JWT on route %s", route.Name)
			}
			if route.LegacyToModern {
				for name := range r.backends {
					if route.DiscoveryProtocols[name] != protocolVersion20260728 {
						return fmt.Errorf("interactive translation requires a modern backend version for %s on %s", name, route.Name)
					}
				}
			}
			if route.LegacyToModern || route.AutoTranslation {
				if route.TranslationCallbacks {
					if revision, ok := strings.CutPrefix(route.CallbackRoute, route.Name+"@"); !ok || revision == "" || strings.HasPrefix(revision, "listen-") {
						return fmt.Errorf("translationCallbacks requires a revision-specific callback route for %s", route.Name)
					}
					r.callbackRoute = route.CallbackRoute
				}
				if route.TranslationSubscriptions {
					if revision, ok := strings.CutPrefix(route.SubscriptionRoute, route.Name+"@listen-"); !ok || revision == "" {
						return fmt.Errorf("translationSubscriptions requires a revision-specific subscription route for %s", route.Name)
					}
					r.subscriptionRoute = route.SubscriptionRoute
				}
			}
			legacyTarget := route.ModernToLegacy || (route.AutoTranslation && len(route.SessionBindings) > 0)
			modernTarget := route.LegacyToModern || route.AutoTranslation
			r.legacyCallbacks = route.TranslationCallbacks && legacyTarget
			r.modernCallbacks = route.TranslationCallbacks && modernTarget
			r.legacyListen = route.TranslationSubscriptions && legacyTarget
			r.modernListen = route.TranslationSubscriptions && modernTarget
			if r.legacyCallbacks || r.modernCallbacks || r.legacyListen || r.modernListen {
				digest, digestErr := callbackRouteDigest(route)
				if digestErr != nil {
					return digestErr
				}
				r.callbackDigest = digest
			}
		}
		if route.ModernToLegacyUnavailable && (route.ModernToLegacy || route.LegacyToModern || len(route.SessionBindings) != 0) {
			return fmt.Errorf("invalid unavailable translation on route %s", route.Name)
		}
		if route.AutoTranslation {
			if route.LegacyToModern || route.ModernToLegacy || route.ModernToLegacyUnavailable ||
				len(r.backends) == 0 || len(r.backends) != len(route.Backends) {
				return fmt.Errorf("invalid autoTranslation on route %s", route.Name)
			}
			for name := range r.backends {
				if name == "" || route.DiscoveryProtocols[name] != discoveryAuto {
					return fmt.Errorf("autoTranslation requires automatic discovery on every backend of %s", route.Name)
				}
			}
		}
		if route.ModernToLegacy || (route.AutoTranslation && len(route.SessionBindings) != 0) {
			if route.LegacyToModern || len(route.Backends) == 0 {
				return fmt.Errorf("invalid modernToLegacy route %s", route.Name)
			}
			r.legacyTargets = make(map[filterapi.MCPBackendName]sessionTarget, len(route.Backends))
			for target := range targets {
				if target.route == route.Name {
					r.legacyTargets[target.backend] = target
				}
			}
			for name := range r.backends {
				version := route.DiscoveryProtocols[name]
				if _, ok := r.legacyTargets[name]; !ok || (!route.AutoTranslation && version != protocolVersion20250618 && version != protocolVersion20251125) {
					return fmt.Errorf("translation needs a session binding and compatible protocol for %s on %s", name, route.Name)
				}
			}
		}
		if len(route.DiscoveryProtocols) > 0 {
			for name, mode := range route.DiscoveryProtocols {
				if _, ok := r.backends[name]; !ok {
					return fmt.Errorf("discoveryProtocols references unknown backend %s on route %s", name, route.Name)
				}
				switch mode {
				case "", discoveryAuto, protocolVersion20250618, protocolVersion20251125, protocolVersion20260728:
				default:
					return fmt.Errorf("invalid discovery protocol for route %s backend %s", route.Name, name)
				}
			}
			if newConfig.discovery == nil {
				newConfig.discovery = newDiscoveryCache()
			}
			newConfig.discovery.protocols[route.Name] = maps.Clone(route.DiscoveryProtocols)
		}

		// Build the static Never-mode indexes now that backends/routePrefixMode are populated,
		// since effectivePrefixMode needs both. Collisions are already rejected at admission time
		// (validatePerBackendPrefixMode), so a collision here indicates the running config diverged
		// from what was validated; log and keep the first claim rather than failing config load.
		r.neverModeToolIndex = make(map[string]string)
		r.neverModePromptIndex = make(map[string]string)
		for _, backend := range route.Backends {
			if r.effectivePrefixMode(backend.Name) != filterapi.PrefixModeNever {
				continue
			}
			if ts := r.toolSelectors[backend.Name]; ts != nil {
				for name := range ts.include {
					if !ts.allows(name) {
						continue
					}
					if existing, collision := r.neverModeToolIndex[name]; collision {
						p.l.Warn("BUG: prefixMode=Never tool name collision survived admission validation, keeping first claim",
							slog.String("tool", name), slog.String("backend1", existing), slog.String("backend2", backend.Name))
						continue
					}
					r.neverModeToolIndex[name] = backend.Name
				}
			}
			if ps := r.promptSelectors[backend.Name]; ps != nil {
				for name := range ps.include {
					if !ps.allows(name) {
						continue
					}
					if existing, collision := r.neverModePromptIndex[name]; collision {
						p.l.Warn("BUG: prefixMode=Never prompt name collision survived admission validation, keeping first claim",
							slog.String("prompt", name), slog.String("backend1", existing), slog.String("backend2", backend.Name))
						continue
					}
					r.neverModePromptIndex[name] = backend.Name
				}
			}
		}

		newConfig.routes[route.Name] = r
	}

	p.publishConfig(newConfig)
	return nil
}

func (p *ProxyConfig) publishConfig(next *mcpProxyConfig) {
	p.configMu.Lock()
	changed := !p.sameTools(next)
	if p.sessions != nil {
		var targets map[sessionTarget]struct{}
		if next != nil {
			targets = next.sessionTargets
		}
		p.generation = p.sessions.publish(next != nil && len(next.routes) > 0, targets)
	}
	p.mcpProxyConfig = next
	p.configMu.Unlock()
	if changed {
		p.toolChangeSignaler.Signal()
	}
}

func callbackRouteDigest(route *filterapi.MCPRoute) ([sha256.Size]byte, error) {
	data, err := json.MarshalSorted(route)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	return sha256.Sum256(data), nil
}

// A rejected update cannot grant access, but it can withdraw approval.
// Keep the last good snapshot for native traffic and unchanged routes.
// Publish only on a transition so retries cannot keep retiring sessions.
func (p *ProxyConfig) withdrawChangedTranslations(routes []filterapi.MCPRoute) {
	// Prepare digests without blocking requests on configMu. A duplicate
	// or unencodable candidate cannot preserve the existing approval.
	candidates := make(map[string]*filterapi.MCPRoute, len(routes))
	digests := make(map[string][sha256.Size]byte)
	for i := range routes {
		r := &routes[i]
		if _, duplicate := candidates[r.Name]; duplicate {
			candidates[r.Name] = nil
			continue
		}
		candidates[r.Name] = r
		if r.TranslationCallbacks || r.TranslationSubscriptions {
			digest, err := callbackRouteDigest(r)
			if err != nil {
				candidates[r.Name] = nil
				continue
			}
			digests[r.Name] = digest
		}
	}

	p.configMu.Lock()
	defer p.configMu.Unlock()
	if p.mcpProxyConfig == nil {
		return
	}

	var next *mcpProxyConfig
	var withdrawn []string
	for name, active := range p.routes {
		candidate := candidates[name]
		digest, ok := digests[name]
		changed := (active.modernCallbacks || active.legacyCallbacks || active.modernListen || active.legacyListen) && (candidate == nil || !ok || digest != active.callbackDigest)
		if !changed && (active.legacyTargets == nil || p.sameTranslation(candidate, active.legacyTargets)) {
			continue
		}
		if next == nil {
			snapshot := *p.mcpProxyConfig
			snapshot.routes = maps.Clone(p.routes)
			snapshot.sessionTargets = maps.Clone(p.sessionTargets)
			next = &snapshot
		}
		for _, target := range active.legacyTargets {
			delete(next.sessionTargets, target)
		}
		blocked := *active
		// Modern backends have no session targets to remove. Fence
		// their in-flight exchanges by route as well.
		withdrawn = append(withdrawn, name)
		blocked.legacyCallbacks, blocked.modernCallbacks = false, false
		blocked.legacyListen, blocked.modernListen = false, false
		blocked.callbackRoute, blocked.subscriptionRoute = "", ""
		blocked.legacyTargets = nil
		blocked.modernToLegacyUnavailable = active.legacyTargets != nil
		next.routes[name] = &blocked
	}
	if next != nil {
		if p.sessions != nil {
			p.sessions.withdraw(next.sessionTargets, withdrawn...)
		}
		p.mcpProxyConfig = next
	}
}

func (m *mcpProxyConfig) sameTranslation(r *filterapi.MCPRoute, active map[string]sessionTarget) bool {
	if r == nil || r.AutoTranslation == r.ModernToLegacy || r.LegacyToModern || r.ModernToLegacyUnavailable ||
		r.AutoTranslation != m.routes[r.Name].autoTranslation ||
		len(r.Backends) != len(active) || len(r.SessionBindings) != len(active) {
		return false
	}
	seen := make(map[string]bool, len(active))
	for i := range r.Backends {
		name := r.Backends[i].Name
		target, ok := active[name]
		if !ok || seen[name] || r.DiscoveryProtocols[name] != m.discovery.protocol(r.Name, name) {
			return false
		}
		seen[name] = true
		b := r.SessionBindings[name]
		if b.Version != 1 || b.Revision != target.revision || b.Domain != target.domain || b.RemoteTTLMillis != target.remoteTTL.Milliseconds() {
			return false
		}
	}
	return true
}

// forRequest pins the routing table, listener and encryption settings to
// the same load. A nil snapshot makes the existing readiness check fail.
func (p *ProxyConfig) forRequest() *ProxyConfig {
	p.configMu.RLock()
	defer p.configMu.RUnlock()
	return &ProxyConfig{
		mcpProxyConfig:             p.mcpProxyConfig,
		sessions:                   p.sessions,
		generation:                 p.generation,
		toolChangeSignaler:         p.toolChangeSignaler,
		l:                          p.l,
		sessionCrypto:              p.sessionCrypto,
		tracer:                     p.tracer,
		client:                     p.client,
		logRequestHeaderAttributes: p.logRequestHeaderAttributes,
		maxRequestBodySize:         p.maxRequestBodySize,
	}
}

// newMultiWatcherSignaler creates a new multi-watcher signaler.
// sessionCryptoFromConfig builds the SessionCrypto for the given session encryption config,
// or returns nil if the config is nil.
func sessionCryptoFromConfig(c *filterapi.MCPSessionEncryption) SessionCrypto {
	if c == nil {
		return nil
	}
	sessionCrypto := NewPBKDF2AesGcmSessionCrypto(c.Seed, c.Iterations)
	if c.FallbackSeed != "" {
		sessionCrypto = &FallbackEnabledSessionCrypto{
			Primary:  sessionCrypto,
			Fallback: NewPBKDF2AesGcmSessionCrypto(c.FallbackSeed, c.FallbackIterations),
		}
	}
	return sessionCrypto
}

// currentSessionCrypto returns the SessionCrypto from the latest loaded filter config if it has one,
// or the one configured at startup otherwise.
func (p *ProxyConfig) currentSessionCrypto() SessionCrypto {
	if p == nil {
		return nil
	}
	p.configMu.RLock()
	defer p.configMu.RUnlock()
	if c := p.mcpProxyConfig; c != nil && c.sessionCrypto != nil {
		return c.sessionCrypto
	}
	return p.sessionCrypto
}

func newMultiWatcherSignaler() *multiWatcherSignaler {
	return &multiWatcherSignaler{
		notify: make(chan struct{}),
	}
}

// Watch returns a channel that is closed then the configuration changes.
// The channel should be obtained by calling this method every time when used in a loop,
// because it will be closed and recreated after each signal is sent.
func (m *multiWatcherSignaler) Watch() <-chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.notify
}

// Signal notifies all watchers of a configuration change.
func (m *multiWatcherSignaler) Signal() {
	m.mu.Lock()
	defer m.mu.Unlock()
	close(m.notify)                // Wake everyone
	m.notify = make(chan struct{}) // Create a new channel for future updates
}
