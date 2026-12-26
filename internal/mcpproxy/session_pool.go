// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
)

var (
	errSessionUnavailable = errors.New("upstream session binding unavailable")
	errSessionDenied      = errors.New("upstream session access denied")
	errSessionOverload    = errors.New("upstream session capacity exhausted")
	errSessionBudget      = errors.New("gateway session budget elapsed")
	errSessionStale       = errors.New("upstream session is no longer current")
	errSessionHandshake   = errors.New("legacy upstream handshake failed")
)

// The quota domain must be stable across revisions. remoteTTL includes the
// backend's maximum refresh interval, in-flight delivery and clock margin.
type sessionTarget struct {
	route            filterapi.MCPRouteName
	backend          filterapi.MCPBackendName
	domain, revision string
	remoteTTL        time.Duration
}

// This is a deployment prerequisite, not a name-based fallback. A binding
// must attest to affinity and aggregate quotas, and enforce the exact
// revision at RoundTrip, even if routing changes after resolution. Cleanup
// requires a separately authorized transport for that same revision.
// A transport may return errSessionUnavailable only when it knows that
// nothing was sent. Any ambiguous failure retains the remote reservation.
// Tests may substitute a binding. The default uses the validated control
// plane snapshot and the isolated session listener.
type sessionBinding func(ctx context.Context, target sessionTarget, cleanup bool) (endpoint string, transport http.RoundTripper)

// Supplied only after backend selection and authorization. Never retain
// this request, its headers or the caller's context in an idle session.
type sessionAccess struct {
	callbacks                               callbackCapabilities
	protocol                                string
	target                                  sessionTarget
	authorized, verified                    bool
	issuer, tenant, subject, policy, claims string
	expires                                 time.Time
	headers                                 http.Header
}

type sessionKey struct {
	sessionTarget
	generation        uint64
	principal, access [sha256.Size]byte
}

func (a *sessionAccess) reusable() bool {
	return a.verified && a.issuer != "" && a.tenant != "" && a.subject != "" && a.policy != ""
}

func (a *sessionAccess) valid(now time.Time) bool {
	return a.authorized && (a.expires.IsZero() || now.Before(a.expires))
}

func (p *upstreamSessionPool) partition(generation uint64, a *sessionAccess) (sessionKey, error) {
	t := a.target
	if !a.valid(time.Now()) {
		return sessionKey{}, errSessionDenied
	}
	if t.route == "" || t.backend == "" || t.domain == "" || t.revision == "" || t.remoteTTL <= 0 ||
		len(t.route)+len(t.backend)+len(t.domain)+len(t.revision) > 2048 {
		return sessionKey{}, errSessionUnavailable
	}
	return p.callerKey(generation, a)
}

// Share the caller partition with continuations in either direction.
// Modern upstreams have no legacy session binding to validate.
func (p *upstreamSessionPool) callerKey(generation uint64, a *sessionAccess) (sessionKey, error) {
	// Charge for framing too. Empty keys and repeated empty header values
	// must not bypass the size limit or alias adjacent fields.
	size := len(a.issuer) + len(a.tenant) + len(a.subject) + len(a.policy) + len(a.claims)
	for k, vv := range a.headers {
		size += 8 + len(k)
		for _, v := range vv {
			size += 8 + len(v)
			if size > 32768 {
				return sessionKey{}, errSessionDenied
			}
		}
		if size > 32768 {
			return sessionKey{}, errSessionDenied
		}
	}
	if size > 32768 {
		return sessionKey{}, errSessionDenied
	}
	h := hmac.New(sha256.New, p.secret[:])
	field := func(v string) {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(v)))
		h.Write(n[:])
		h.Write([]byte(v))
	}
	key := sessionKey{generation: generation, sessionTarget: a.target}
	field(a.issuer)
	field(a.tenant)
	field(a.subject)
	if a.reusable() {
		h.Sum(key.principal[:0])
	}
	field(a.policy)
	field(a.claims)
	// An unconstrained handshake and a November-only handshake can send
	// the same profile but accept different negotiated versions.
	field(a.protocol)
	field(a.clientProfile())
	for _, k := range slices.Sorted(maps.Keys(a.headers)) {
		field(k)
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(a.headers[k])))
		h.Write(n[:])
		for _, v := range a.headers[k] {
			field(v)
		}
	}
	h.Sum(key.access[:0])
	return key, nil
}

type sessionLimits struct {
	live, perRoute, perPrincipal, opening, waiters, perKey int
	remote, perDomain, opensPerSecond, cleanupWorkers      int
	handshake, cleanup, idle, lifetime, sweep              time.Duration
}

// Internal ceilings for exercising the dormant adapter. Deployment limits
// must be chosen together with a backend binding before enabling traffic.
func defaultSessionLimits() *sessionLimits {
	return &sessionLimits{
		live: 256, perRoute: 64, perPrincipal: 8, opening: 16, waiters: 256, perKey: 16,
		remote: 512, perDomain: 128, opensPerSecond: 32, cleanupWorkers: 4,
		handshake: 5 * time.Second, cleanup: time.Second, idle: time.Minute, lifetime: 15 * time.Minute, sweep: 5 * time.Second,
	}
}

type upstreamSessionPool struct {
	targets   map[sessionTarget]struct{}      // Protected by mu, published with generation.
	withdrawn map[filterapi.MCPRouteName]bool // Revocations within this generation.
	limits    sessionLimits
	bind      sessionBinding
	secret    [32]byte

	mu                         sync.Mutex
	generation                 uint64
	enabled, stopped, sweeping bool
	operations                 map[*continuation]struct{}
	subscriptions              map[*translatedSubscription]*pooledSession
	legacyCalls                map[legacyCallID]*pendingListen
	inputs                     map[string]pendingInput
	live                       map[*pooledSession]struct{}
	shared                     map[sessionKey]*pooledSession
	waitingByKey               map[sessionKey]int
	debt                       []remoteAllocation
	opens                      []time.Time
	stats                      sessionStats
	cleanupSlots               chan struct{}
	stop, drained              chan struct{}
	work                       context.Context
	cancel                     context.CancelFunc
}

// Only aggregate counters and durations, never backend or caller labels.
func (p *upstreamSessionPool) snapshot() sessionStats {
	p.mu.Lock()
	defer p.mu.Unlock()
	stats := p.stats
	stats.live = len(p.live)
	stats.debt = len(p.debt)
	return stats
}

type sessionStats struct {
	live, debt                                                        int
	opening, leased, waiting, closing                                 int
	opened, failed, reused, overloaded, expired, evicted, invalidated int
	terminated, skipped, unconfirmed, unfinished                      int
	waitTime                                                          time.Duration
}

type remoteAllocation struct {
	domain string
	until  time.Time
}

type pooledSession struct {
	key               sessionKey
	session           legacySession
	deadline, lastUse time.Time
	waiters           []chan struct{}
	opening           context.CancelFunc
	owner             *upstreamLease
	failure           error
	retired, closing  bool
}

// The caller defers release immediately. Only the current lease can retire
// its entry or commit one operation. No business RPC is replayed here.
type upstreamLease struct {
	pool       *upstreamSessionPool
	entry      *pooledSession
	dispatched bool
	// Track the active exchange without retaining HTTP context values.
	exchangeDone     <-chan struct{}
	exchangeDeadline time.Time
	continuation     *continuation
	subscription     *translatedSubscription
	finish           func()
}

func newUpstreamSessionPool(limits *sessionLimits, bind sessionBinding) *upstreamSessionPool {
	ctx, cancel := context.WithCancel(context.Background())
	p := &upstreamSessionPool{
		limits: *limits, bind: bind, live: make(map[*pooledSession]struct{}), shared: make(map[sessionKey]*pooledSession),
		waitingByKey: make(map[sessionKey]int),
		cleanupSlots: make(chan struct{}, limits.cleanupWorkers),
		stop:         make(chan struct{}), drained: make(chan struct{}), work: ctx, cancel: cancel,
	}
	rand.Read(p.secret[:])
	return p
}

// Called under configMu. Publication, acquisition and dispatch use the
// same generation fence. A rejected configuration never reaches this point.
func (p *upstreamSessionPool) publish(enabled bool, targets map[sessionTarget]struct{}) uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.generation++
	p.cancelContinuationsLocked(nil)
	p.cancelSubscriptionsLocked(nil)
	p.withdrawn = nil
	p.enabled = enabled
	p.targets = targets
	for e := range p.live {
		p.retire(e)
	}
	return p.generation
}

// Called under configMu with a subset of the last accepted targets.
// Fence old requests on affected routes without retiring healthy sessions.
// Only a successful publication can clear a withdrawal.
func (p *upstreamSessionPool) withdraw(remaining map[sessionTarget]struct{}, routes ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.withdrawn == nil {
		p.withdrawn = make(map[filterapi.MCPRouteName]bool)
	}
	for _, route := range routes {
		p.withdrawn[route] = true
	}
	for t := range p.targets {
		if _, ok := remaining[t]; !ok {
			p.withdrawn[t.route] = true
		}
	}
	p.targets = remaining
	p.cancelContinuationsLocked(p.withdrawn)
	p.cancelSubscriptionsLocked(p.withdrawn)
	for e := range p.live {
		if p.withdrawn[e.key.route] {
			p.retire(e)
		}
	}
}

func (p *upstreamSessionPool) current(key *sessionKey) bool {
	return p.currentRoute(key.generation, key.route)
}

func (p *upstreamSessionPool) currentRoute(generation uint64, route filterapi.MCPRouteName) bool {
	return p.enabled && !p.stopped && generation == p.generation && !p.withdrawn[route]
}

// acquireUpstream uses the request snapshot. The caller must first apply
// backend selection and method authorization to that same snapshot.
func (c *ProxyConfig) acquireUpstream(ctx context.Context, a *sessionAccess) (*upstreamLease, error) {
	if c.mcpProxyConfig == nil || c.sessions == nil {
		return nil, errSessionStale
	}
	route := c.routes[a.target.route]
	if route == nil {
		return nil, errSessionDenied
	}
	if _, ok := route.backends[a.target.backend]; !ok {
		return nil, errSessionDenied
	}
	if route.legacyTargets != nil {
		return c.sessions.acquireWithBackoff(ctx, c.generation, a, 5*time.Millisecond)
	}
	return c.sessions.acquire(ctx, c.generation, a)
}

func (p *upstreamSessionPool) acquire(ctx context.Context, generation uint64, a *sessionAccess) (*upstreamLease, error) {
	return p.acquireWithBackoff(ctx, generation, a, 0)
}

// Only a local refusal to open can benefit from retrying after asynchronous
// cleanup or a rate-limit window. Never replay a handshake or an operation.
func (p *upstreamSessionPool) acquireWithBackoff(ctx context.Context, generation uint64, a *sessionAccess, delay time.Duration) (*upstreamLease, error) {
	key, err := p.partition(generation, a)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		if _, ok := p.targets[key.sessionTarget]; p.bind == nil && !ok {
			return nil, errSessionUnavailable
		}
		now := time.Now()
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		if !p.current(&key) {
			return nil, errSessionStale
		}
		if !a.valid(now) {
			return nil, errSessionDenied
		}
		e := p.shared[key]
		if e != nil && p.expired(e, now) {
			p.stats.expired++
			p.retire(e)
			e = nil
		}
		if e == nil {
			if p.admit(&key, now) {
				return p.open(ctx, &key, a, now, nil)
			}
			if delay == 0 {
				p.stats.overloaded++
				return nil, errSessionOverload
			}
		} else if e.opening == nil && e.owner == nil && len(e.waiters) == 0 {
			p.stats.reused++
			return p.lease(e), nil
		}
		l, waitErr := p.wait(ctx, a, &key, e, delay)
		if l != nil || waitErr != nil {
			return l, waitErr
		}
		if e == nil {
			delay = min(100*time.Millisecond, delay*2)
		}
	}
}

// Charge both admission backoff and exclusive lease waiters to the same
// limits, even before the first session for this key exists. A full queue
// is final. Hold mu across registration and return with it held.
func (p *upstreamSessionPool) wait(ctx context.Context, a *sessionAccess, key *sessionKey, e *pooledSession, delay time.Duration) (*upstreamLease, error) {
	if p.waitingByKey[*key] >= p.limits.perKey || p.stats.waiting >= p.limits.waiters {
		p.stats.overloaded++
		return nil, errSessionOverload
	}
	var ready chan struct{}
	var retry <-chan time.Time
	if e == nil {
		p.stats.overloaded++
		retry = time.After(delay)
	} else {
		ready = make(chan struct{}, 1)
		e.waiters = append(e.waiters, ready)
	}
	p.waitingByKey[*key]++
	p.stats.waiting++
	start := time.Now()
	p.mu.Unlock()
	select {
	case <-ctx.Done():
	case <-p.stop:
	case <-retry:
	case <-ready:
	}
	p.mu.Lock()
	p.waitingByKey[*key]--
	if p.waitingByKey[*key] == 0 {
		delete(p.waitingByKey, *key)
	}
	p.stats.waiting--
	p.stats.waitTime += time.Since(start)
	err := ctx.Err()
	// Only a gateway deadline spent waiting for capacity is overload.
	// Preserve caller cancellation and shorter client deadlines.
	if errors.Is(context.Cause(ctx), errSessionBudget) {
		err = errSessionOverload
	}
	if e == nil {
		return nil, err
	}
	if p.shared[e.key] != e {
		// The opening was cancelled, failed or produced a one-use lease.
		// Recheck the generation on the next acquire iteration.
		if err != nil {
			return nil, err
		}
		return nil, e.failure
	}
	i := slices.Index(e.waiters, ready)
	e.waiters = slices.Delete(e.waiters, i, i+1)
	now := time.Now()
	if err == nil && !a.valid(now) {
		err = errSessionDenied
	}
	if err != nil {
		if i == 0 && e.owner == nil && e.opening == nil {
			e.wakeNext()
		}
		return nil, err
	}
	if p.expired(e, now) {
		p.stats.expired++
		p.retire(e)
		return nil, nil
	}
	p.stats.reused++
	return p.lease(e), nil
}

// Called with mu held. A dedicated stream still counts against all pool
// limits but cannot share its session with a second stream or a normal RPC.
func (p *upstreamSessionPool) open(ctx context.Context, key *sessionKey, a *sessionAccess, now time.Time, stream *translatedSubscription) (*upstreamLease, error) {
	// Preparing or releasing a lease does not prove an upstream refresh.
	deadline := now.Add(min(p.limits.lifetime, key.remoteTTL))
	if !a.expires.IsZero() && a.expires.Before(deadline) {
		deadline = a.expires
	}
	// The first response can issue an ID before the handshake completes.
	// Stop follow-up requests at the same cutoff used for lease admission.
	handshakeDeadline := now.Add(p.limits.handshake)
	if deadline.Before(handshakeDeadline) {
		handshakeDeadline = deadline
	}
	handshake, cancel := context.WithDeadline(ctx, handshakeDeadline)
	e := &pooledSession{key: *key, opening: cancel, deadline: deadline}
	p.live[e] = struct{}{}
	if stream != nil {
		// Count the stream and its dedicated session once, even while
		// initialize runs without the pool lock.
		p.subscriptions[stream] = e
	} else if a.reusable() {
		p.shared[*key] = e
	}
	p.stats.opening++
	p.opens = append(p.opens, now)
	if !p.sweeping {
		p.sweeping = true
		go p.sweep()
	}
	p.mu.Unlock()
	session, err := p.initialize(handshake, key, a)
	p.mu.Lock()
	defer cancel()
	e.opening = nil
	e.session = session
	p.stats.opening--
	switch {
	case !p.current(key) || e.retired:
		err = errSessionStale
	case ctx.Err() != nil:
		err = ctx.Err()
	case handshake.Err() != nil:
		err = handshake.Err()
	case !time.Now().Before(e.deadline):
		err = errSessionStale
	}
	if err != nil {
		p.stats.failed++
		if ctx.Err() == nil {
			e.failure = err
		}
		p.retire(e)
		return nil, err
	}
	p.stats.opened++
	if session.id == "" && p.shared[*key] == e {
		delete(p.shared, *key)
		e.wakeAll()
	}
	l := p.lease(e)
	l.subscription = stream
	return l, nil
}

func (p *upstreamSessionPool) lease(e *pooledSession) *upstreamLease {
	e.owner = &upstreamLease{pool: p, entry: e}
	p.stats.leased++
	return e.owner
}

func (l *upstreamLease) invalidate() {
	p, e := l.pool, l.entry
	p.mu.Lock()
	defer p.mu.Unlock()
	if e.owner == l && !e.retired {
		p.stats.invalidated++
		p.retire(e)
	}
}

// Invalidate readers before dropping ownership. They still hold their
// admission slots until the handler finishes unwinding and calls release.
func (l *upstreamLease) stopDependentsLocked() {
	if l.continuation != nil {
		l.continuation.stopLocked(errSessionStale)
	}
	if s := l.subscription; s != nil {
		if s.check() == nil {
			s.cancel(errSessionStale)
		}
		l.subscription = nil
	}
}

func (l *upstreamLease) release() {
	p, e := l.pool, l.entry
	p.mu.Lock()
	defer p.mu.Unlock()
	if e.owner != l {
		return
	}
	l.stopDependentsLocked()
	if l.finish != nil {
		l.finish()
		l.finish = nil
	}
	e.owner = nil
	p.stats.leased--
	e.lastUse = time.Now()
	if l.dispatched && e.session.id != "" {
		// The RPC may have refreshed the server's allocation, even when
		// the caller lost its response. Do not extend the reuse deadline.
		e.session.remoteUntil = e.lastUse.Add(e.key.remoteTTL)
	}
	if e.retired || p.shared[e.key] != e || !e.lastUse.Before(e.deadline) {
		p.retire(e)
		return
	}
	e.wakeNext()
}

func (e *pooledSession) wakeNext() {
	if len(e.waiters) > 0 {
		e.waiters[0] <- struct{}{}
	}
}

func (e *pooledSession) wakeAll() {
	for _, ready := range e.waiters {
		close(ready)
	}
	e.waiters = nil
}

// Local occupancy lasts through cleanup. Remote occupancy outlives local
// eviction if the upstream may still have a session. A small bounded scan
// avoids separate, unbounded indexes for principals or retired revisions.
func (p *upstreamSessionPool) admit(key *sessionKey, now time.Time) bool {
	limits := p.limits
	p.opens = slices.DeleteFunc(p.opens, func(t time.Time) bool { return now.Sub(t) >= time.Second })
	if p.stats.opening >= limits.opening || len(p.opens) >= limits.opensPerSecond {
		return false
	}
	p.prune(now)
	remote, domain, route, principal := len(p.debt), 0, 0, 0
	for _, d := range p.debt {
		if d.domain == key.domain {
			domain++
		}
	}
	for e := range p.live {
		if e.key.route == key.route {
			route++
		}
		if e.key.principal == key.principal {
			principal++
		}
		if e.opening != nil || !e.session.remoteUntil.IsZero() {
			remote++
			if e.key.domain == key.domain {
				domain++
			}
		}
	}
	if remote >= limits.remote || domain >= limits.perDomain {
		return false
	}
	if len(p.live) < limits.live && route < limits.perRoute && principal < limits.perPrincipal {
		return true
	}
	// Only retire an idle entry that can relieve the saturated quota.
	// A DELETE is asynchronous, so this attempt still fails closed.
	var victim *pooledSession
	for e := range p.live {
		if (route >= limits.perRoute && e.key.route != key.route) ||
			(principal >= limits.perPrincipal && e.key.principal != key.principal) {
			continue
		}
		if e.closing {
			return false
		}
		if e.opening == nil && e.owner == nil && len(e.waiters) == 0 && (victim == nil || e.lastUse.Before(victim.lastUse)) {
			victim = e
		}
	}
	if victim != nil {
		p.stats.evicted++
		p.retire(victim)
	}
	return false
}

func (p *upstreamSessionPool) expired(e *pooledSession, now time.Time) bool {
	return !now.Before(e.deadline) || (e.opening == nil && e.owner == nil && now.Sub(e.lastUse) >= p.limits.idle)
}

func (p *upstreamSessionPool) prune(now time.Time) {
	p.debt = slices.DeleteFunc(p.debt, func(d remoteAllocation) bool { return !now.Before(d.until) })
	for e := range p.live {
		if !e.retired && p.expired(e, now) {
			p.stats.expired++
			p.retire(e)
		}
	}
}

func (p *upstreamSessionPool) sweep() {
	ticker := time.NewTicker(p.limits.sweep)
	defer ticker.Stop()
	for {
		select {
		case <-p.stop:
			return
		case <-ticker.C:
			p.mu.Lock()
			p.prune(time.Now())
			p.mu.Unlock()
		}
	}
}

func (p *upstreamSessionPool) retire(e *pooledSession) {
	if !e.retired {
		e.retired = true
		if e.owner != nil {
			e.owner.stopDependentsLocked()
		}
		if p.shared[e.key] == e {
			delete(p.shared, e.key)
		}
		e.wakeAll()
	}
	if e.opening != nil {
		e.opening()
		return
	}
	if e.owner != nil || e.closing {
		return
	}
	e.closing = true
	p.stats.closing++
	if e.session.id == "" || !time.Now().Before(e.session.remoteUntil) {
		p.dispose(e)
		return
	}
	// At most limits.live tasks may queue. Only cleanupWorkers issue I/O.
	go p.cleanup(e)
}

func (p *upstreamSessionPool) cleanup(e *pooledSession) {
	var attempted, confirmed bool
	select {
	case p.cleanupSlots <- struct{}{}:
		// Queued cleanup can outlive the upstream session. Do not
		// deliver its ID after the last possible allocation has expired.
		ctx, cancel := context.WithTimeout(p.work, min(p.limits.cleanup, time.Until(e.session.remoteUntil)))
		attempted, confirmed = p.terminate(ctx, &e.key, &e.session)
		cancel()
		<-p.cleanupSlots
	case <-p.work.Done():
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case confirmed:
		e.session.remoteUntil = time.Time{}
		p.stats.terminated++
	case attempted:
		// A failed round trip might have reached the backend.
		e.session.remoteUntil = time.Now().Add(e.key.remoteTTL)
		p.stats.unconfirmed++
	default:
		p.stats.skipped++
	}
	p.dispose(e)
}

func (p *upstreamSessionPool) dispose(e *pooledSession) {
	if time.Now().Before(e.session.remoteUntil) {
		p.debt = append(p.debt, remoteAllocation{domain: e.key.domain, until: e.session.remoteUntil})
	}
	delete(p.live, e)
	p.stats.closing--
	p.checkDrainedLocked()
}

// A modern backend stream has no pooled session. Its handler must also
// finish before shutdown reports that the pool has drained.
func (p *upstreamSessionPool) checkDrainedLocked() {
	if p.stopped && len(p.live) == 0 && len(p.subscriptions) == 0 {
		close(p.drained)
	}
}

// BeginSessionShutdown stops admission synchronously before the HTTP and
// gRPC drains. Already dispatched operations can finish until the cutoff.
func (c *ProxyConfig) BeginSessionShutdown() {
	if c == nil || c.sessions == nil {
		return
	}
	p := c.sessions
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped {
		return
	}
	p.stopped = true
	p.cancelContinuationsLocked(nil)
	p.cancelSubscriptionsLocked(nil)
	close(p.stop)
	p.checkDrainedLocked()
	for e := range p.live {
		p.retire(e)
	}
}

// ShutdownSessions waits for cleanup within the caller's remaining budget.
func (c *ProxyConfig) ShutdownSessions(ctx context.Context) error {
	if c == nil || c.sessions == nil {
		return nil
	}
	c.BeginSessionShutdown()
	p := c.sessions
	defer p.cancel()
	p.mu.Lock()
	for e := range p.live {
		if l := e.owner; l != nil && l.finish != nil {
			l.finish()
			l.finish = nil
		}
	}
	p.mu.Unlock()
	select {
	case <-p.drained:
		return nil
	case <-ctx.Done():
		p.mu.Lock()
		p.stats.unfinished = len(p.live)
		for _, e := range p.subscriptions {
			if _, live := p.live[e]; !live {
				p.stats.unfinished++
			}
		}
		p.mu.Unlock()
		return ctx.Err()
	}
}
