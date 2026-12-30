// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"
)

// Count backend streams, including handshakes and readers still unwinding.
// Leave room in the upstream session pool for ordinary calls.
const (
	maxTranslatedStreams = 64
	maxRouteStreams      = 16
	maxPrincipalStreams  = 4
	maxStreamEvents      = 8
	maxStreamEventBytes  = 64 << 10
)

var errSubscriptionEvent = errors.New("invalid translated subscription event size")

// One handle belongs to exactly one backend and one downstream connection.
// The adapter owns wire IDs, filtering, acknowledgement and fan-in. It must
// bind upstream I/O to ctx and defer release until its readers have exited.
type translatedSubscription struct {
	parked    bool       // idle GET registration, guarded by owner.pool.mu
	get       *modernGET // legacy GET owning this stream, guarded by owner.pool.mu
	owner     translationOwner
	lease     *upstreamLease
	ctx       context.Context
	cancel    context.CancelCauseFunc
	stopTimer context.CancelFunc
	deadline  time.Time

	mu       sync.Mutex
	events   chan []byte
	complete bool
}

// Only use a request snapshot after backend selection and authorization.
// Both directions need the same revision and withdrawal fences as callbacks.
// A revision alone does not enable subscriptions on either HTTP path.
func (c *ProxyConfig) subscriptionOwner(a *sessionAccess, legacyID string) (*translationOwner, error) {
	owner, err := c.translationOwner(a, legacyID)
	if err != nil {
		return nil, err
	}
	r := c.routes[owner.key.route]
	if r.callbackDigest == ([sha256.Size]byte{}) || a.callbacks != (callbackCapabilities{}) {
		return nil, errSessionDenied
	}
	if legacyID != "" {
		if !r.modernListen || r.subscriptionRoute == "" {
			return nil, errSessionUnavailable
		}
		// Preserve the exact listener match for this stream. Never resolve
		// a backend by name again after a route change.
		owner.key.revision = r.subscriptionRoute
		return owner, nil
	}
	if !r.legacyListen {
		return nil, errSessionDenied
	}
	mode := c.discovery.protocol(a.target.route, a.target.backend)
	if r.autoTranslation {
		// Live discovery can require a specific legacy version or leave
		// both versions available for the dedicated session's handshake.
		if mode != discoveryAuto || (a.protocol != "" && a.protocol != protocolVersion20250618 && a.protocol != protocolVersion20251125) {
			return nil, errSessionUnavailable
		}
	} else if a.protocol == "" || a.protocol != mode {
		return nil, errSessionUnavailable
	}
	return owner, nil
}

func (c *ProxyConfig) openSubscription(ctx context.Context, a *sessionAccess, legacyID string) (*translatedSubscription, error) {
	return c.reserveSubscription(ctx, a, legacyID, false)
}

// Keep a separate, equally bounded allowance for authenticated legacy GET
// registrations with no upstream stream. They still expire and drain on
// shutdown, but leave all stream slots available to subsequent URI POSTs.
func (p *upstreamSessionPool) subscriptionCapacity(key *sessionKey, parked bool) bool {
	var total, route, principal int
	for s := range p.subscriptions {
		if s.parked != parked {
			continue
		}
		total++
		if s.owner.key.route == key.route {
			route++
		}
		if s.owner.key.principal == key.principal {
			principal++
		}
	}
	return total < maxTranslatedStreams && route < maxRouteStreams && principal < maxPrincipalStreams
}

func (s *translatedSubscription) park() error {
	p := s.owner.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	if !s.parked && !p.subscriptionCapacity(&s.owner.key, true) {
		return errSessionOverload
	}
	s.parked = true
	return s.check()
}

func (c *ProxyConfig) reserveSubscription(ctx context.Context, a *sessionAccess, legacyID string, parked bool) (*translatedSubscription, error) {
	if parked && legacyID == "" {
		return nil, errSessionDenied
	}
	owner, err := c.subscriptionOwner(a, legacyID)
	if err != nil {
		return nil, err
	}
	p := owner.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	var now time.Time
	for delay := 5 * time.Millisecond; ; delay *= 2 {
		now = time.Now()
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		if !p.current(&owner.key) || !now.Before(owner.expires) {
			return nil, errSessionStale
		}
		if !p.subscriptionCapacity(&owner.key, parked) {
			return nil, errSessionOverload
		}
		if legacyID != "" {
			break
		}
		if _, ok := p.targets[owner.key.sessionTarget]; !ok {
			return nil, errSessionUnavailable
		}
		if p.admit(&owner.key, now) {
			break
		}
		// A wide catalog may have filled the pool with idle sessions.
		// Let asynchronous eviction finish, using the bounded waiter
		// queue. Only retry local admission, never initialize or GET.
		if delay > 100*time.Millisecond {
			return nil, errSessionOverload
		}
		if _, err = p.wait(ctx, a, &owner.key, nil, delay); err != nil {
			return nil, err
		}
	}
	deadline := owner.expires
	if legacyID == "" {
		if cutoff := now.Add(min(p.limits.lifetime, owner.key.remoteTTL)); cutoff.Before(deadline) {
			deadline = cutoff
		}
	}

	// Reserve the slot before open drops mu for the handshake. A rejected
	// update or shutdown can then cancel the in-flight network request.
	s := &translatedSubscription{parked: parked, owner: *owner, events: make(chan []byte, maxStreamEvents)}
	stream, cancel := context.WithDeadline(ctx, deadline)
	s.stopTimer = cancel
	s.ctx, s.cancel = context.WithCancelCause(stream)
	s.deadline, _ = s.ctx.Deadline()
	if p.subscriptions == nil {
		p.subscriptions = make(map[*translatedSubscription]*pooledSession)
	}
	p.subscriptions[s] = nil
	if legacyID == "" {
		s.lease, err = p.open(s.ctx, &owner.key, a, now, s)
		if err != nil {
			s.removeLocked()
			return nil, err
		}
	}
	return s, nil
}

// DELETE is scoped to a verified legacy session and a newly authorized
// backend. A different tenant, forwarding context or revision cannot close it.
func (c *ProxyConfig) cancelSessionSubscriptions(a *sessionAccess, legacyID string) {
	if legacyID == "" {
		return
	}
	owner, err := c.subscriptionOwner(a, legacyID)
	if err != nil {
		return
	}
	p := owner.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	for s := range p.subscriptions {
		if s.owner.clientSession == owner.clientSession && s.owner.key == owner.key {
			s.cancel(context.Canceled)
		}
	}
}

func (p *upstreamSessionPool) cancelSubscriptionsLocked(routes map[string]bool) {
	for s := range p.subscriptions {
		if routes == nil || routes[s.owner.key.route] {
			s.cancel(errSessionStale)
		}
	}
}

func (s *translatedSubscription) removeLocked() {
	s.cancel(context.Canceled)
	s.stopTimer()
	p := s.owner.pool
	delete(p.subscriptions, s)
	p.checkDrainedLocked()
}

func (s *translatedSubscription) release() {
	s.cancel(context.Canceled)
	s.finish()
	for range s.events {
		// Discard any events still buffered after cancellation.
	}
	p := s.owner.pool
	p.mu.Lock()
	if _, ok := p.subscriptions[s]; !ok {
		p.mu.Unlock()
		return
	}
	s.removeLocked()
	p.mu.Unlock()
	if s.lease != nil {
		s.lease.release()
	}
}

// Check absolute expiry as well as the timer, including after a receive
// where cancellation and an already-buffered event can both be ready.
func (s *translatedSubscription) check() error {
	if err := context.Cause(s.ctx); err != nil {
		return err
	}
	if !time.Now().Before(s.deadline) {
		s.cancel(context.DeadlineExceeded)
		return context.Cause(s.ctx)
	}
	return nil
}

// The parser can reuse its buffer on return. A slow reader loses only
// its own stream. Never silently skip individual notifications.
func (s *translatedSubscription) enqueue(event []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(); err != nil {
		return err
	}
	if s.complete {
		return io.EOF
	}
	switch {
	case len(event) == 0 || len(event) > maxStreamEventBytes:
		s.cancel(errSubscriptionEvent)
	case len(s.events) == cap(s.events):
		s.cancel(errSessionOverload)
	default:
		s.events <- bytes.Clone(event)
		return nil
	}
	return context.Cause(s.ctx)
}

// A clean upstream EOF allows the single consumer to drain earlier events.
// Cancellation, revocation and expiry take precedence over graceful EOF.
func (s *translatedSubscription) finish() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.complete {
		s.complete = true
		close(s.events)
	}
}

func (s *translatedSubscription) next() ([]byte, error) {
	select {
	case <-s.ctx.Done():
		return nil, context.Cause(s.ctx)
	case event, ok := <-s.events:
		if err := s.check(); err != nil {
			return nil, err
		}
		if !ok {
			return nil, io.EOF
		}
		return event, nil
	}
}

func writeListenEvent(ctx context.Context, w http.ResponseWriter, event []byte) error {
	ctrl := http.NewResponseController(w)

	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	// An HTTP/2 write deadline also resets an idle stream. Scope the
	// timer to one write and flush, not the wait for the next event.
	_ = ctrl.SetWriteDeadline(time.Now().Add(listenIOTimeout))
	defer func() { _ = ctrl.SetWriteDeadline(time.Time{}) }()
	frame := []byte(": keep-alive\n\n")
	if event != nil {
		frame = append([]byte("event: message\ndata: "), event...)
		frame = append(frame, '\n', '\n')
	}
	if _, writeErr := w.Write(frame); writeErr != nil {
		return writeErr
	}
	return ctrl.Flush()
}
