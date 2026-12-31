// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
)

// Load both directions through the real revision and identity projection.
// There is no public route option for starting a translated subscription.
func subscriptionFixture(t *testing.T, peer *sessionPeer) (*ProxyConfig, *filterapi.Config, sessionAccess, sessionAccess) {
	t.Helper()
	config := legacyToolConfig()
	config.MCPConfig.Routes[0].TranslationCallbacks = true
	config.MCPConfig.Routes = append(config.MCPConfig.Routes, modernCallbackRoute())
	cfg, _ := modernToolGateway(t, config, peer.bind)
	legacy := subscriptionAccess("r")
	legacy.target = cfg.routes["r"].legacyTargets["b"]
	legacy.protocol = protocolVersion20251125
	return cfg, config, legacy, subscriptionAccess("route")
}

func subscriptionAccess(route string) sessionAccess {
	a := sessionCaller()
	a.target = sessionTarget{route: route, backend: "b"}
	a.expires = time.Now().Add(time.Hour)
	a.policy = route
	return a
}

func openTestSubscription(t *testing.T, c *ProxyConfig, a *sessionAccess, id string) *translatedSubscription {
	t.Helper()
	s, err := c.openSubscription(t.Context(), a, id)
	require.NoError(t, err)
	t.Cleanup(s.release)
	return s
}

func TestTranslatedSubscriptionAdmission(t *testing.T) {
	peer := &sessionPeer{}
	cfg, config, legacy, modern := subscriptionFixture(t, peer)
	c := cfg.forRequest()
	require.Nil(t, c.sessions.subscriptions)
	for _, change := range []func(*sessionAccess){
		func(a *sessionAccess) { a.verified = false },
		func(a *sessionAccess) { a.authorized = false },
		func(a *sessionAccess) { a.issuer = "" },
		func(a *sessionAccess) { a.subject = "" },
		func(a *sessionAccess) { a.tenant = "" },
		func(a *sessionAccess) { a.policy = "" },
		func(a *sessionAccess) { a.expires = time.Time{} },
		func(a *sessionAccess) { a.expires = time.Now().Add(-time.Second) },
		func(a *sessionAccess) { a.target.backend = "other" },
		func(a *sessionAccess) { a.target.route = "unknown" },
		func(a *sessionAccess) { a.target.revision = "wrong" },
		func(a *sessionAccess) { a.callbacks.roots = true },
	} {
		a, b := legacy, modern
		change(&a)
		change(&b)
		_, err := c.openSubscription(t.Context(), &a, "")
		require.ErrorIs(t, err, errSessionDenied)
		_, err = c.openSubscription(t.Context(), &b, "session")
		require.ErrorIs(t, err, errSessionDenied)
	}
	_, err := c.openSubscription(t.Context(), &legacy, "foreign")
	require.ErrorIs(t, err, errSessionDenied)
	_, err = c.openSubscription(t.Context(), &modern, "")
	require.ErrorIs(t, err, errSessionDenied)
	stale := legacy
	stale.protocol = protocolVersion20250618
	_, err = c.openSubscription(t.Context(), &stale, "")
	require.ErrorIs(t, err, errSessionUnavailable)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = c.openSubscription(ctx, &legacy, "")
	require.ErrorIs(t, err, context.Canceled)
	for i := range config.MCPConfig.Routes {
		config.MCPConfig.Routes[i].TranslationCallbacks = false
		config.MCPConfig.Routes[i].CallbackRoute = ""
	}
	require.NoError(t, cfg.LoadConfig(t.Context(), config))
	_, err = cfg.forRequest().openSubscription(t.Context(), &modern, "session")
	require.ErrorIs(t, err, errSessionDenied)
	_, err = cfg.forRequest().openSubscription(t.Context(), &legacy, "")
	require.ErrorIs(t, err, errSessionDenied)
	require.Nil(t, c.sessions.subscriptions)
	require.Zero(t, peer.initialize.Load())
}

func TestTranslatedSubscriptionOwnsDedicatedSession(t *testing.T) {
	for _, noID := range []bool{false, true} {
		t.Run(fmt.Sprintf("noID=%t", noID), func(t *testing.T) {
			peer := &sessionPeer{}
			cfg, _, a, _ := subscriptionFixture(t, peer)
			c := cfg.forRequest()
			rpc, err := c.acquireUpstream(t.Context(), &a)
			require.NoError(t, err)
			id := rpc.entry.session.id
			rpc.release()
			peer.noID = noID
			first := openTestSubscription(t, c, &a, "")
			second := openTestSubscription(t, c, &a, "")
			require.NotSame(t, first.lease.entry, second.lease.entry)
			require.NotEqual(t, id, first.lease.entry.session.id)
			reused, err := c.acquireUpstream(t.Context(), &a)
			require.NoError(t, err)
			defer reused.release()
			require.Equal(t, id, reused.entry.session.id)
			require.EqualValues(t, 3, peer.initialize.Load())
			first.release()
			first.release()
			require.NoError(t, second.check())
			second.release()
			reused.release()
			require.NoError(t, c.ShutdownSessions(t.Context()))
			closed := int32(3)
			if noID {
				closed = 1
			}
			require.Equal(t, closed, peer.closed.Load())
			require.Zero(t, c.sessions.snapshot().live)
		})
	}
}

func TestTranslatedSubscriptionIsolation(t *testing.T) {
	peer := &sessionPeer{}
	cfg, config, _, a := subscriptionFixture(t, peer)
	route := &config.MCPConfig.Routes[1]
	route.Backends = append(route.Backends, filterapi.MCPBackend{Name: "second"})
	route.DiscoveryProtocols["second"] = protocolVersion20260728
	require.NoError(t, cfg.LoadConfig(t.Context(), config))
	c := cfg.forRequest()
	first := openTestSubscription(t, c, &a, "one")
	second := openTestSubscription(t, c, &a, "two")
	b := a
	b.target.backend = "second"
	sibling := openTestSubscription(t, c, &b, "one")
	require.NoError(t, sibling.enqueue([]byte("sibling")))
	require.Nil(t, first.lease)
	require.Equal(t, "route@revision-a", first.owner.key.revision)
	require.Zero(t, peer.initialize.Load())
	require.NoError(t, first.enqueue([]byte("private")))
	for _, change := range []func(*sessionAccess){
		func(a *sessionAccess) { a.issuer += "/other" },
		func(a *sessionAccess) { a.tenant = "other" },
		func(a *sessionAccess) { a.subject = "other" },
		func(a *sessionAccess) { a.policy = "other" },
		func(a *sessionAccess) { a.claims = "other" },
		func(a *sessionAccess) { a.headers = http.Header{"Authorization": {"other"}} },
		func(a *sessionAccess) { a.target.backend = "other" },
	} {
		other := a
		change(&other)
		c.cancelSessionSubscriptions(&other, "one")
		require.NoError(t, first.check())
	}
	c.cancelSessionSubscriptions(&a, "")
	c.cancelSessionSubscriptions(&a, "unknown")
	require.NoError(t, first.check())
	c.cancelSessionSubscriptions(&a, "one")
	event, err := first.next()
	require.Nil(t, event)
	require.ErrorIs(t, err, context.Canceled)
	event, err = sibling.next()
	require.NoError(t, err)
	require.Equal(t, "sibling", string(event))
	c.cancelSessionSubscriptions(&b, "one")
	require.ErrorIs(t, sibling.check(), context.Canceled)
	require.NoError(t, second.enqueue([]byte("public")))
	event, err = second.next()
	require.NoError(t, err)
	require.Equal(t, "public", string(event))
}

func TestTranslatedSubscriptionQueue(t *testing.T) {
	cfg, _, _, a := subscriptionFixture(t, &sessionPeer{})
	c := cfg.forRequest()
	for _, tc := range []struct {
		name  string
		size  int
		cause error
	}{
		{"empty", 0, errSubscriptionEvent},
		{"large", maxStreamEventBytes + 1, errSubscriptionEvent},
		{"full", 1, errSessionOverload},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openTestSubscription(t, c, &a, "session")
			for range maxStreamEvents {
				require.NoError(t, s.enqueue([]byte("buffered")))
			}
			require.ErrorIs(t, s.enqueue(make([]byte, tc.size)), tc.cause)
			event, err := s.next()
			require.ErrorIs(t, err, tc.cause)
			require.Nil(t, event)
			s.release()
			require.Empty(t, s.events)
		})
	}
	s := openTestSubscription(t, c, &a, "session")
	buf := make([]byte, maxStreamEventBytes)
	for i := range maxStreamEvents {
		buf[0] = byte(i)
		require.NoError(t, s.enqueue(buf))
	}
	s.finish()
	s.finish()
	require.ErrorIs(t, s.enqueue(buf), io.EOF)
	for i := range maxStreamEvents {
		event, err := s.next()
		require.NoError(t, err)
		require.Len(t, event, maxStreamEventBytes)
		require.Equal(t, byte(i), event[0])
	}
	_, err := s.next()
	require.ErrorIs(t, err, io.EOF)
}

func TestTranslatedSubscriptionExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg, _, legacy, modern := subscriptionFixture(t, &sessionPeer{})
		c := cfg.forRequest()
		modern.expires = time.Now().Add(time.Second)
		one := openTestSubscription(t, c, &modern, "session")
		two := openTestSubscription(t, c, &legacy, "")
		require.NoError(t, one.enqueue([]byte("queued")))
		require.NoError(t, two.enqueue([]byte("queued")))
		one.finish()
		time.Sleep(time.Second)
		event, err := one.next()
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Nil(t, event)
		require.NoError(t, two.check())
		time.Sleep(legacy.target.remoteTTL - time.Second)
		event, err = two.next()
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Nil(t, event)
		two.release()
		one.release()
	})
}

func TestTranslatedSubscriptionLimits(t *testing.T) {
	cfg, config, _, _ := subscriptionFixture(t, &sessionPeer{})
	config.MCPConfig.Routes = nil
	for i := 0; i <= maxTranslatedStreams/maxRouteStreams; i++ {
		r := modernCallbackRoute()
		r.Name = fmt.Sprintf("route-%d", i)
		r.CallbackRoute = r.Name + "@one"
		config.MCPConfig.Routes = append(config.MCPConfig.Routes, r)
	}
	require.NoError(t, cfg.LoadConfig(t.Context(), config))
	c := cfg.forRequest()
	var first *translatedSubscription
	for i := range maxTranslatedStreams {
		a := subscriptionAccess(fmt.Sprintf("route-%d", i/maxRouteStreams))
		a.subject = fmt.Sprintf("user-%d", i/maxPrincipalStreams)
		s := openTestSubscription(t, c, &a, fmt.Sprintf("session-%d", i))
		if i == 0 {
			first = s
		}
		if i == maxPrincipalStreams-1 {
			a.target.route = "route-1"
			a.claims = "other"
			_, err := c.openSubscription(t.Context(), &a, "another")
			require.ErrorIs(t, err, errSessionOverload)
		}
		if i == maxRouteStreams-1 {
			a.subject = "another"
			_, err := c.openSubscription(t.Context(), &a, "another")
			require.ErrorIs(t, err, errSessionOverload)
		}
	}
	a := subscriptionAccess(fmt.Sprintf("route-%d", maxTranslatedStreams/maxRouteStreams))
	first.cancel(context.Canceled)
	_, err := c.openSubscription(t.Context(), &a, "new")
	require.ErrorIs(t, err, errSessionOverload)
	first.release()
	openTestSubscription(t, c, &a, "new")
}

func TestTranslatedSubscriptionShutdown(t *testing.T) {
	cfg, _, legacy, a := subscriptionFixture(t, &sessionPeer{})
	c := cfg.forRequest()
	dedicated := openTestSubscription(t, c, &legacy, "")
	s := openTestSubscription(t, c, &a, "session")
	got := make(chan error, 1)
	go func() { _, err := s.next(); got <- err }()
	cfg.BeginSessionShutdown()
	drain, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	select {
	case err := <-got:
		require.ErrorIs(t, err, errSessionStale)
	case <-drain.Done():
		t.Fatal("shutdown did not wake reader")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, cfg.ShutdownSessions(ctx), context.Canceled)
	require.Equal(t, 2, c.sessions.snapshot().unfinished)
	_, err := c.openSubscription(t.Context(), &a, "another")
	require.ErrorIs(t, err, errSessionStale)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(s.release)
	}
	wg.Wait()
	require.ErrorIs(t, cfg.ShutdownSessions(ctx), context.Canceled)
	require.Equal(t, 1, c.sessions.snapshot().unfinished)
	dedicated.release()
	require.NoError(t, cfg.ShutdownSessions(drain))
}

func TestTranslatedSubscriptionHandshake(t *testing.T) {
	entered := make(chan struct{})
	resume := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	defer unblock()
	peer := &sessionPeer{before: func(r *http.Request, method string, _ int32) error {
		if method == "initialize" {
			close(entered)
			<-r.Context().Done()
			<-resume
			return r.Context().Err()
		}
		return nil
	}}
	cfg, _, a, _ := subscriptionFixture(t, peer)
	c := cfg.forRequest()
	result := make(chan error, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	go func() {
		s, err := c.openSubscription(ctx, &a, "")
		if s != nil {
			s.release()
		}
		result <- err
	}()
	select {
	case <-entered:
	case err := <-result:
		t.Fatalf("subscription returned before initialize: %v", err)
	case <-ctx.Done():
		t.Fatal("initialize did not start")
	}
	// Keep initialize in flight while sampling shutdown. The opening
	// session and its stream represent one outstanding operation.
	expired, expire := context.WithCancel(t.Context())
	expire()
	require.ErrorIs(t, cfg.ShutdownSessions(expired), context.Canceled)
	require.Equal(t, 1, c.sessions.snapshot().unfinished)
	unblock()
	drain, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	select {
	case err := <-result:
		require.ErrorIs(t, err, errSessionStale)
	case <-drain.Done():
		t.Fatal("shutdown did not interrupt initialize")
	}
	require.NoError(t, cfg.ShutdownSessions(drain))
	require.Empty(t, c.sessions.subscriptions)
	require.Zero(t, c.sessions.snapshot().leased)
	require.Zero(t, peer.notify.Load())
}

func TestTranslatedSubscriptionRevocation(t *testing.T) {
	cfg, config, legacy, modern := subscriptionFixture(t, &sessionPeer{})
	c := cfg.forRequest()
	one := openTestSubscription(t, c, &legacy, "")
	two := openTestSubscription(t, c, &modern, "session")
	config.MCPConfig.Routes = append(config.MCPConfig.Routes, filterapi.MCPRoute{Name: "bad", TranslationCallbacks: true})
	require.Error(t, cfg.LoadConfig(t.Context(), config))
	for _, s := range []*translatedSubscription{one, two} {
		require.NoError(t, s.enqueue([]byte("one")))
		_, err := s.next()
		require.NoError(t, err)
		require.NoError(t, s.enqueue([]byte("two")))
	}
	config.MCPConfig.Routes[1].CallbackRoute = "route@revision-b"
	require.Error(t, cfg.LoadConfig(t.Context(), config))
	_, err := c.openSubscription(t.Context(), &modern, "session")
	require.ErrorIs(t, err, errSessionStale)
	event, err := two.next()
	require.Nil(t, event)
	require.ErrorIs(t, err, errSessionStale)
	event, err = one.next()
	require.NoError(t, err)
	require.Equal(t, "two", string(event))
	config.MCPConfig.Routes[0].SessionBindings = nil
	require.Error(t, cfg.LoadConfig(t.Context(), config))
	require.ErrorIs(t, one.check(), errSessionStale)
	config.MCPConfig.Routes = config.MCPConfig.Routes[1:2]
	require.NoError(t, cfg.LoadConfig(t.Context(), config))
	next := openTestSubscription(t, cfg.forRequest(), &modern, "session")
	require.Equal(t, "route@revision-b", next.owner.key.revision)
	require.ErrorIs(t, two.enqueue([]byte("old")), errSessionStale)
	require.NoError(t, cfg.LoadConfig(t.Context(), config))
	require.ErrorIs(t, next.check(), errSessionStale)
}

func TestTranslatedSubscriptionDisconnect(t *testing.T) {
	cfg, _, _, a := subscriptionFixture(t, &sessionPeer{})
	for range 10 {
		ctx, cancel := context.WithCancel(t.Context())
		s, err := cfg.forRequest().openSubscription(ctx, &a, "session")
		require.NoError(t, err)
		var wg sync.WaitGroup
		wg.Go(func() {
			for range maxStreamEvents {
				if s.enqueue([]byte("next")) != nil {
					return
				}
			}
		})
		wg.Go(s.finish)
		wg.Go(cancel)
		wg.Wait()
		event, err := s.next()
		require.Nil(t, event)
		require.ErrorIs(t, err, context.Canceled)
		s.release()
	}
}

func TestTranslatedSubscriptionOpeningQuota(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		peer := &sessionPeer{before: func(r *http.Request, method string, _ int32) error {
			if method == "initialize" {
				<-r.Context().Done()
				return r.Context().Err()
			}
			return nil
		}}
		cfg, _, a, b := subscriptionFixture(t, peer)
		c := cfg.forRequest()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, maxPrincipalStreams)
		for range maxPrincipalStreams {
			go func() {
				_, err := c.openSubscription(ctx, &a, "")
				done <- err
			}()
		}
		synctest.Wait()
		require.EqualValues(t, maxPrincipalStreams, peer.initialize.Load())
		// A different route, forwarding policy and direction still count
		// toward the same principal's ceiling.
		_, err := c.openSubscription(t.Context(), &b, "another")
		require.ErrorIs(t, err, errSessionOverload)
		cancel()
		for range maxPrincipalStreams {
			require.ErrorIs(t, <-done, context.Canceled)
		}
		require.Empty(t, c.sessions.subscriptions)
		require.Zero(t, c.sessions.snapshot().opening)
		openTestSubscription(t, c, &b, "after")
	})
}

func TestTranslatedSubscriptionLeaseLoss(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(*upstreamLease)
	}{
		{"invalidate", (*upstreamLease).invalidate},
		{"release", (*upstreamLease).release},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg, _, a, _ := subscriptionFixture(t, &sessionPeer{})
				c := cfg.forRequest()
				queued := openTestSubscription(t, c, &a, "")
				require.NoError(t, queued.enqueue([]byte("queued")))
				queued.finish()
				waiting := openTestSubscription(t, c, &a, "")
				result := make(chan error, 1)
				go func() { _, err := waiting.next(); result <- err }()
				synctest.Wait()

				tc.stop(queued.lease)
				event, err := queued.next()
				require.Nil(t, event)
				require.ErrorIs(t, err, errSessionStale)
				require.NoError(t, waiting.check())
				tc.stop(waiting.lease)
				synctest.Wait()
				select {
				case err = <-result:
					require.ErrorIs(t, err, errSessionStale)
				default:
					t.Fatal("reader still blocked after lease loss")
				}
				require.ErrorIs(t, waiting.enqueue([]byte("late")), errSessionStale)
			})
		})
	}
}

func TestTranslatedSubscriptionRemoteTTL(t *testing.T) {
	for _, dispatch := range []bool{false, true} {
		t.Run(fmt.Sprintf("dispatch=%t", dispatch), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				peer := &sessionPeer{unsupported: true}
				cfg, _, a, _ := subscriptionFixture(t, peer)
				s := openTestSubscription(t, cfg.forRequest(), &a, "")
				require.False(t, s.lease.dispatched)
				var want int
				if dispatch {
					// A lost response can still mean the server refreshed the session.
					req, rt, err := s.lease.prepare(s.ctx, &a, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
					require.NoError(t, err)
					resp, err := rt.RoundTrip(req)
					if resp != nil {
						resp.Body.Close()
					}
					require.ErrorIs(t, err, io.ErrUnexpectedEOF)
					want = 1
				}
				time.Sleep(a.target.remoteTTL + time.Second)
				s.release()
				synctest.Wait()
				require.EqualValues(t, want, peer.calls.Load())
				require.EqualValues(t, want, peer.closed.Load())
				require.Equal(t, want, cfg.sessions.snapshot().debt)
			})
		})
	}
}
