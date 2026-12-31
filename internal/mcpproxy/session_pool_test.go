// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
)

type poolTransport func(*http.Request) (*http.Response, error)

func (f poolTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type sessionPeer struct {
	initialize, notify, closed, calls              atomic.Int32
	before                                         func(*http.Request, string, int32) error
	rejectAck, lost, noID, skipDelete, unsupported bool
	revision                                       atomic.Value
}

func (b *sessionPeer) bind(_ context.Context, target sessionTarget, cleanup bool) (string, http.RoundTripper) {
	if cleanup && b.skipDelete {
		return "", nil
	}
	return "http://local/mcp", poolTransport(func(r *http.Request) (*http.Response, error) {
		if active := b.revision.Load(); active != nil && target.revision != active {
			return nil, errSessionUnavailable
		}
		h := http.Header{"Content-Type": {"application/json"}}
		status, body := 200, ""
		var method string
		var id any
		if cleanup {
			method = http.MethodDelete
		} else {
			data, _ := io.ReadAll(r.Body)
			msg, err := jsonrpc.DecodeMessage(data)
			if err != nil {
				return nil, err
			}
			rpc := msg.(*jsonrpc.Request)
			method, id = rpc.Method, rpc.ID.Raw()
		}
		var n int32
		switch method {
		case "initialize":
			n = b.initialize.Add(1)
			if b.lost {
				return nil, errors.New("lost secret response")
			}
			if !b.noID {
				h.Set(sessionIDHeader, fmt.Sprintf("opaque-%d", n))
			}
			body = fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"result":{"protocolVersion":"2025-11-25","serverInfo":{"name":"svc","version":"1"},"capabilities":{"tools":{}}}}`, id)
		case "notifications/initialized":
			n = b.notify.Add(1)
			status = 202
			if b.rejectAck {
				status = 400
			}
		case http.MethodDelete:
			n = b.closed.Add(1)
			if b.unsupported {
				status = 405
			}
		default:
			b.calls.Add(1)
			return nil, io.ErrUnexpectedEOF
		}
		if b.before != nil {
			if err := b.before(r, method, n); err != nil {
				return nil, err
			}
		}
		return &http.Response{Header: h, StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
}

func sessionCaller() sessionAccess {
	return sessionAccess{
		target:     sessionTarget{route: "r", backend: "b", domain: "stable", revision: "v1", remoteTTL: time.Minute},
		authorized: true, verified: true, issuer: "issuer", tenant: "tenant", subject: "user", policy: "p", claims: "scope",
		headers: http.Header{"Authorization": {"Bearer private"}},
	}
}

func testPool(t *testing.T, peer *sessionPeer, limits *sessionLimits) *upstreamSessionPool {
	t.Helper()
	p := newUpstreamSessionPool(limits, peer.bind)
	p.publish(true, nil)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		require.NoError(t, (&ProxyConfig{sessions: p}).ShutdownSessions(ctx))
	})
	return p
}

func takeSession(t *testing.T, p *upstreamSessionPool, a *sessionAccess) *upstreamLease {
	t.Helper()
	l, err := p.acquire(t.Context(), p.generation, a)
	require.NoError(t, err)
	return l
}

type leaseResult struct {
	lease *upstreamLease
	err   error
}

func takeAsync(ctx context.Context, p *upstreamSessionPool, a *sessionAccess) <-chan leaseResult {
	done := make(chan leaseResult, 1)
	generation := p.generation
	go func() {
		l, err := p.acquire(ctx, generation, a)
		done <- leaseResult{l, err}
	}()
	return done
}

func TestUpstreamSessionExclusive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		barrier := make(chan struct{})
		peer := &sessionPeer{before: func(_ *http.Request, method string, n int32) error {
			if method == "initialize" && n == 1 {
				<-barrier
			}
			return nil
		}}
		limits := defaultSessionLimits()
		limits.perKey = 5
		p := testPool(t, peer, limits)
		a := sessionCaller()
		owner := takeAsync(t.Context(), p, &a)
		synctest.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		waiter := takeAsync(ctx, p, &a)
		more := make(chan leaseResult, 4)
		for range 4 {
			go func() { more <- <-takeAsync(t.Context(), p, &a) }()
		}
		synctest.Wait()
		require.Equal(t, 5, p.snapshot().waiting)
		_, err := p.acquire(t.Context(), 1, &a)
		require.ErrorIs(t, err, errSessionOverload)
		cancel()
		require.ErrorIs(t, (<-waiter).err, context.Canceled)
		other := a
		other.subject = "unrelated"
		takeSession(t, p, &other).release()
		close(barrier)
		first := <-owner
		require.NoError(t, first.err)
		synctest.Wait()
		require.Empty(t, more)
		first.lease.release()
		for range 4 {
			got := <-more
			require.NoError(t, got.err)
			require.Same(t, first.lease.entry, got.lease.entry)
			first.lease.invalidate()
			first.lease.release()
			synctest.Wait()
			require.Empty(t, more)
			got.lease.release()
		}
		require.Equal(t, int32(2), peer.initialize.Load())
		require.Equal(t, 4, p.snapshot().reused)
	})
}

func TestUpstreamSessionOpener(t *testing.T) {
	for _, mode := range []string{"cancel", "reject", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				barrier := make(chan struct{})
				peer := &sessionPeer{rejectAck: mode == "reject", before: func(r *http.Request, m string, n int32) error {
					if m == "notifications/initialized" && n == 1 {
						select {
						case <-barrier:
						case <-r.Context().Done():
							return r.Context().Err()
						}
					}
					return nil
				}}
				p := testPool(t, peer, defaultSessionLimits())
				a := sessionCaller()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				leader := takeAsync(ctx, p, &a)
				synctest.Wait()
				waiting := takeAsync(t.Context(), p, &a)
				synctest.Wait()
				switch mode {
				case "cancel":
					cancel()
					require.ErrorIs(t, (<-leader).err, context.Canceled)
					next := <-waiting
					require.NoError(t, next.err)
					next.lease.release()
					require.Equal(t, int32(2), peer.initialize.Load())
				case "reject":
					close(barrier)
					require.ErrorIs(t, (<-leader).err, errSessionHandshake)
					require.ErrorIs(t, (<-waiting).err, errSessionHandshake)
					require.Equal(t, int32(1), peer.initialize.Load())
				case "timeout":
					time.Sleep(p.limits.handshake)
					require.ErrorIs(t, (<-leader).err, context.DeadlineExceeded)
					require.ErrorIs(t, (<-waiting).err, context.DeadlineExceeded)
				}
				synctest.Wait()
				require.Equal(t, int32(1), peer.closed.Load())
				require.Zero(t, p.snapshot().opening+p.snapshot().waiting)
				require.Zero(t, p.snapshot().debt)
			})
		})
	}
}

func TestUpstreamSessionPartition(t *testing.T) {
	peer := &sessionPeer{}
	limits := defaultSessionLimits()
	limits.perPrincipal = 32
	p := testPool(t, peer, limits)
	a := sessionCaller()
	original := takeSession(t, p, &a)
	original.capabilities().Tools = nil
	original.release()
	hit := takeSession(t, p, &a)
	require.NotNil(t, hit.capabilities().Tools)
	require.Same(t, original.entry, hit.entry)
	hit.release()
	for _, change := range []func(*sessionAccess){
		func(x *sessionAccess) { x.issuer += "2" },
		func(x *sessionAccess) { x.tenant += "2" },
		func(x *sessionAccess) { x.subject += "2" },
		func(x *sessionAccess) { x.claims += "2" },
		func(x *sessionAccess) { x.policy += "2" },
		func(x *sessionAccess) { x.target.route += "2" },
		func(x *sessionAccess) { x.target.backend += "2" },
		func(x *sessionAccess) { x.target.revision += "2" },
		func(x *sessionAccess) { x.target.domain += "2" },
		func(x *sessionAccess) { x.headers.Set("Authorization", "rotated") },
		func(x *sessionAccess) { x.headers.Add("Cookie", "fresh") },
	} {
		other := sessionCaller()
		change(&other)
		l := takeSession(t, p, &other)
		require.NotSame(t, original.entry, l.entry)
		l.release()
	}
	count := peer.initialize.Load()
	for _, change := range []func(*sessionAccess){
		func(x *sessionAccess) { x.authorized = false },
		func(x *sessionAccess) { x.expires = time.Now() },
		func(x *sessionAccess) { x.target.revision = "" },
		func(x *sessionAccess) { x.target.remoteTTL = 0 },
		func(x *sessionAccess) { x.claims = strings.Repeat("s", 33000) },
	} {
		other := sessionCaller()
		change(&other)
		_, err := p.acquire(t.Context(), 1, &other)
		require.Error(t, err)
	}
	require.Equal(t, count, peer.initialize.Load())
	a.verified = false
	for range 2 {
		takeSession(t, p, &a).release()
	}
	require.Equal(t, count+2, peer.initialize.Load())
	require.NotContains(t, fmt.Sprint(original.entry.key), "private")
	second := testPool(t, peer, limits)
	other := sessionCaller()
	lease := takeSession(t, second, &other)
	require.NotEqual(t, original.entry.key, lease.entry.key)
	require.NotEqual(t, original.entry.session.id, lease.entry.session.id)
	lease.release()
}

func TestUpstreamSessionRemoteBudget(t *testing.T) {
	for _, mode := range []string{"405", "lost", "failed notification", "no cleanup identity"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				peer := &sessionPeer{unsupported: true, lost: mode == "lost", rejectAck: mode == "failed notification", skipDelete: mode == "no cleanup identity"}
				limits := defaultSessionLimits()
				limits.live = 1
				limits.perDomain = 4
				p := testPool(t, peer, limits)
				a := sessionCaller()
				a.verified = false
				for i := range 100 {
					a.target.revision = fmt.Sprint(i)
					p.publish(true, nil)
					l, err := p.acquire(t.Context(), p.generation, &a)
					switch {
					case i >= 4:
						require.ErrorIs(t, err, errSessionOverload)
					case peer.lost || peer.rejectAck:
						require.ErrorIs(t, err, errSessionHandshake)
					default:
						require.NoError(t, err)
						l.release()
					}
					synctest.Wait()
					require.Zero(t, p.snapshot().live)
				}
				require.Equal(t, 4, p.snapshot().debt)
				require.Equal(t, int32(4), peer.initialize.Load())
				if peer.lost || peer.skipDelete {
					require.Zero(t, peer.closed.Load())
				} else {
					require.Equal(t, int32(4), peer.closed.Load())
				}
				time.Sleep(time.Minute)
				l, _ := p.acquire(t.Context(), p.generation, &a)
				if l != nil {
					l.release()
				}
				require.Equal(t, int32(5), peer.initialize.Load())
			})
		})
	}
}

func TestUpstreamSessionReload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		proxy, _, err := NewMCPProxy(slog.Default(), stubMetrics{}, noopTracer, nil, nil)
		require.NoError(t, err)
		ctx := t.Context()
		a := sessionCaller()
		p := proxy.sessions
		_, err = p.acquire(ctx, 0, &a)
		require.ErrorIs(t, err, errSessionUnavailable)
		require.False(t, p.sweeping)
		barrier := make(chan struct{})
		peer := &sessionPeer{before: func(_ *http.Request, m string, n int32) error {
			if m == "initialize" && n == 3 {
				<-barrier
			}
			return nil
		}}
		peer.revision.Store("v1")
		p.bind = peer.bind
		active := &filterapi.Config{MCPConfig: &filterapi.MCPConfig{Routes: []filterapi.MCPRoute{{Name: "r", Backends: []filterapi.MCPBackend{{Name: "b"}}}}}}
		require.NoError(t, proxy.LoadConfig(ctx, active))
		old := proxy.forRequest()
		excluded := a
		excluded.target.backend = "excluded"
		_, err = old.acquireUpstream(ctx, &excluded)
		require.ErrorIs(t, err, errSessionDenied)
		held, err := old.acquireUpstream(ctx, &a)
		require.NoError(t, err)
		b, c := a, a
		b.subject = "idle"
		c.subject = "late"
		takeSession(t, p, &b).release()
		bad := &filterapi.Config{MCPConfig: &filterapi.MCPConfig{Routes: []filterapi.MCPRoute{{Name: "r", Backends: []filterapi.MCPBackend{{Name: "b", ToolSelector: &filterapi.MCPToolSelector{IncludeRegex: []string{"["}}}}}}}}
		require.Error(t, proxy.LoadConfig(ctx, bad))
		require.Equal(t, old.generation, proxy.forRequest().generation)
		takeSession(t, p, &b).release()
		pending := takeAsync(ctx, p, &c)
		synctest.Wait()
		waiter := takeAsync(ctx, p, &c)
		synctest.Wait()
		require.NoError(t, proxy.LoadConfig(ctx, &filterapi.Config{}))
		require.ErrorIs(t, (<-waiter).err, errSessionStale)
		_, err = old.acquireUpstream(ctx, &a)
		require.ErrorIs(t, err, errSessionStale)
		_, _, err = held.prepare(ctx, &a, nil)
		require.ErrorIs(t, err, errSessionStale)
		synctest.Wait()
		require.Equal(t, int32(1), peer.closed.Load())
		require.NoError(t, proxy.LoadConfig(ctx, active))
		peer.revision.Store("v2")
		fresh := sessionCaller()
		fresh.subject = "late"
		fresh.target.revision = "v2"
		replacement := takeSession(t, p, &fresh)
		close(barrier)
		require.ErrorIs(t, (<-pending).err, errSessionStale)
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(held.release)
			wg.Go(held.invalidate)
		}
		wg.Wait()
		replacement.release()
		synctest.Wait()
		require.Equal(t, int32(1), peer.closed.Load())
		require.Equal(t, int32(3), peer.notify.Load())
		require.Equal(t, 2, p.snapshot().debt)
		hit := takeSession(t, p, &fresh)
		require.Same(t, replacement.entry, hit.entry)
		hit.release()
		require.NoError(t, proxy.LoadConfig(ctx, &filterapi.Config{MCPConfig: &filterapi.MCPConfig{}}))
		_, err = p.acquire(ctx, p.generation, &fresh)
		require.ErrorIs(t, err, errSessionStale)
		require.NoError(t, proxy.ShutdownSessions(ctx))
		require.Equal(t, int32(2), peer.closed.Load())
	})
}

func TestUpstreamSessionExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		peer := &sessionPeer{}
		limits := defaultSessionLimits()
		limits.idle = 2 * time.Second
		limits.lifetime = 4 * time.Second
		limits.sweep = time.Second
		p := testPool(t, peer, limits)
		a := sessionCaller()
		owner := takeSession(t, p, &a)
		time.Sleep(5 * time.Second)
		synctest.Wait()
		require.Zero(t, peer.closed.Load())
		next := takeSession(t, p, &a)
		require.NotSame(t, owner.entry, next.entry)
		owner.release()
		next.release()
		time.Sleep(3 * time.Second)
		synctest.Wait()
		require.Zero(t, p.snapshot().live)
		require.Equal(t, int32(2), peer.closed.Load())
		a.expires = time.Now().Add(100 * time.Millisecond)
		short := takeSession(t, p, &a)
		short.release()
		time.Sleep(200 * time.Millisecond)
		a.expires = time.Time{}
		fresh := takeSession(t, p, &a)
		require.NotSame(t, short.entry, fresh.entry)
		b := a
		b.expires = time.Now().Add(100 * time.Millisecond)
		waiter := takeAsync(t.Context(), p, &b)
		synctest.Wait()
		time.Sleep(200 * time.Millisecond)
		fresh.release()
		require.ErrorIs(t, (<-waiter).err, errSessionDenied)
	})
}

func TestUpstreamSessionLimits(t *testing.T) {
	for _, mode := range []string{"live", "principal", "route", "rate", "remote", "opening", "waiting"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				peer := &sessionPeer{}
				limits := defaultSessionLimits()
				block := make(chan struct{})
				switch mode {
				case "live":
					limits.live = 1
				case "principal":
					limits.perPrincipal = 1
				case "route":
					limits.perRoute = 1
				case "rate":
					limits.opensPerSecond = 1
				case "remote":
					limits.remote = 1
				case "opening":
					limits.opening = 1
					peer.before = func(_ *http.Request, m string, n int32) error {
						if m == "initialize" && n == 1 {
							<-block
						}
						return nil
					}
				case "waiting":
					limits.waiters = 1
				}
				p := testPool(t, peer, limits)
				a, b := sessionCaller(), sessionCaller()
				b.target.domain = "another"
				first := takeAsync(t.Context(), p, &a)
				synctest.Wait()
				if mode == "waiting" {
					more := takeAsync(t.Context(), p, &a)
					second := takeSession(t, p, &b)
					synctest.Wait()
					_, err := p.acquire(t.Context(), 1, &b)
					require.ErrorIs(t, err, errSessionOverload)
					second.release()
					(<-first).lease.release()
					(<-more).lease.release()
					return
				}
				_, err := p.acquire(t.Context(), 1, &b)
				require.ErrorIs(t, err, errSessionOverload)
				require.Equal(t, int32(1), peer.initialize.Load())
				close(block)
				got := <-first
				require.NoError(t, got.err)
				got.lease.release()
				if mode == "live" {
					_, err = p.acquire(t.Context(), 1, &b)
					require.ErrorIs(t, err, errSessionOverload)
					synctest.Wait()
					require.Equal(t, 1, p.snapshot().evicted)
					takeSession(t, p, &b).release()
				}
			})
		})
	}
}

func TestUpstreamSessionDispatch(t *testing.T) {
	peer := &sessionPeer{}
	p := testPool(t, peer, defaultSessionLimits())
	a := sessionCaller()
	l := takeSession(t, p, &a)
	b := sessionCaller()
	b.headers.Set("Authorization", "different")
	_, _, err := l.prepare(t.Context(), &b, nil)
	require.ErrorIs(t, err, errSessionDenied)
	call := []byte(`{"jsonrpc":"2.0","id":"1","method":"tools/call"}`)
	req, rt, err := l.prepare(t.Context(), &a, call)
	require.NoError(t, err)
	require.Equal(t, l.entry.session.id, req.Header.Get(sessionIDHeader))
	resp, err := rt.RoundTrip(req)
	if resp != nil {
		resp.Body.Close()
	}
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	_, _, err = l.prepare(t.Context(), &a, call)
	require.ErrorIs(t, err, errSessionStale)
	l.invalidate()
	l.release()
	_, _, err = l.prepare(t.Context(), &a, call)
	require.ErrorIs(t, err, errSessionStale)
	next := takeSession(t, p, &a)
	require.NotSame(t, l.entry, next.entry)
	next.release()
	require.Equal(t, int32(1), peer.calls.Load())
}

func TestUpstreamSessionBoundedShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := sessionCaller()
		limits := defaultSessionLimits()
		limits.cleanupWorkers = 1
		peer := &sessionPeer{before: func(r *http.Request, m string, _ int32) error {
			if m == http.MethodDelete {
				<-r.Context().Done()
				return r.Context().Err()
			}
			return nil
		}}
		p := testPool(t, peer, limits)
		owner := &ProxyConfig{sessions: p}
		l := takeSession(t, p, &a)
		req, _, err := l.prepare(t.Context(), &a, []byte("call"))
		require.NoError(t, err)
		go func() { <-req.Context().Done(); l.release() }()
		b := a
		b.subject = "two"
		takeSession(t, p, &b).release()
		waiter := takeAsync(t.Context(), p, &a)
		synctest.Wait()
		owner.BeginSessionShutdown()
		require.ErrorIs(t, (<-waiter).err, errSessionStale)
		require.NoError(t, req.Context().Err())
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		require.ErrorIs(t, owner.ShutdownSessions(ctx), context.DeadlineExceeded)
		synctest.Wait()
		require.Equal(t, 2, p.snapshot().unfinished)
		require.Equal(t, int32(1), peer.closed.Load())
		require.Equal(t, 2, p.snapshot().debt)
		require.Zero(t, p.snapshot().live)
		_, err = p.acquire(t.Context(), p.publish(true, nil), &a)
		require.ErrorIs(t, err, errSessionStale)
	})
}

// The binding oracle enforces a revision on the final hop. Neither
// rollout order may route an old notification, call or DELETE to v2.
func TestUpstreamSessionBindingSkew(t *testing.T) {
	for _, order := range []string{"proxy first", "route first"} {
		t.Run(order, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				peer := &sessionPeer{}
				peer.revision.Store("v1")
				barrier := make(chan struct{})
				peer.before = func(_ *http.Request, method string, n int32) error {
					if method == "initialize" && n == 2 {
						<-barrier
					}
					return nil
				}
				p := testPool(t, peer, defaultSessionLimits())
				a, b := sessionCaller(), sessionCaller()
				b.subject = "opening"
				active := takeSession(t, p, &a)
				req, rt, err := active.prepare(t.Context(), &a, []byte(`{"jsonrpc":"2.0","id":"c","method":"tools/list"}`))
				require.NoError(t, err)
				pending := takeAsync(t.Context(), p, &b)
				synctest.Wait()
				next := sessionCaller()
				next.target.revision = "v2"
				if order == "route first" {
					peer.revision.Store("v2")
					close(barrier)
					require.ErrorIs(t, (<-pending).err, errSessionUnavailable)
					p.publish(true, nil)
				} else {
					p.publish(true, nil)
					_, err = p.acquire(t.Context(), p.generation, &next)
					require.ErrorIs(t, err, errSessionUnavailable)
					peer.revision.Store("v2")
					close(barrier)
					require.ErrorIs(t, (<-pending).err, errSessionStale)
				}
				resp, err := rt.RoundTrip(req)
				if resp != nil {
					resp.Body.Close()
				}
				require.ErrorIs(t, err, errSessionUnavailable)
				active.release()
				synctest.Wait()
				require.Zero(t, peer.calls.Load())
				require.Zero(t, peer.closed.Load())
				require.Equal(t, int32(1), peer.notify.Load())
				require.Equal(t, int32(2), peer.initialize.Load())
				takeSession(t, p, &next).release()
				require.Equal(t, int32(3), peer.initialize.Load())
			})
		})
	}
}

func TestUpstreamSessionBindingRecovery(t *testing.T) {
	limits := defaultSessionLimits()
	limits.perDomain = 1
	peer := &sessionPeer{}
	peer.revision.Store("v1")
	p := testPool(t, peer, limits)
	a := sessionCaller()
	a.target.revision = "v2"
	_, err := p.acquire(t.Context(), 1, &a)
	require.ErrorIs(t, err, errSessionUnavailable)
	require.Zero(t, peer.initialize.Load())
	require.Zero(t, p.snapshot().debt)
	peer.revision.Store("v2")
	takeSession(t, p, &a).release()
	require.Equal(t, int32(1), peer.initialize.Load())
}

func TestUpstreamSessionHandshakeExpiry(t *testing.T) {
	for _, limit := range []string{"remote", "credential", "local"} {
		t.Run(limit, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				peer := &sessionPeer{}
				a := sessionCaller()
				limits := defaultSessionLimits()
				start := time.Now()
				switch limit {
				case "remote":
					a.target.remoteTTL = time.Second
				case "credential":
					a.expires = start.Add(time.Second)
				case "local":
					limits.lifetime = time.Second
				}
				p := testPool(t, peer, limits)
				p.bind = func(ctx context.Context, target sessionTarget, cleanup bool) (string, http.RoundTripper) {
					// The server already assigned an ID. Resolving the next
					// POST would take longer than the remaining session life.
					if !cleanup && peer.initialize.Load() != 0 {
						select {
						case <-ctx.Done():
							return "", nil
						case <-time.After(2 * time.Second):
						}
					}
					return peer.bind(ctx, target, cleanup)
				}
				lease, err := p.acquire(t.Context(), 1, &a)
				require.Error(t, err)
				require.Nil(t, lease)
				synctest.Wait()
				require.Equal(t, int32(1), peer.initialize.Load())
				require.Zero(t, peer.notify.Load())
				require.Equal(t, time.Second, time.Since(start))
				if limit == "remote" {
					require.Zero(t, peer.closed.Load())
				} else {
					// An independent cleanup identity can still close a live ID.
					require.Equal(t, int32(1), peer.closed.Load())
				}
				require.Zero(t, p.snapshot().debt)
			})
		})
	}
}

func TestUpstreamSessionCleanupBudget(t *testing.T) {
	for _, mode := range []string{"local refusal", "lost response"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				peer := &sessionPeer{before: func(_ *http.Request, method string, _ int32) error {
					if method == http.MethodDelete {
						return io.ErrUnexpectedEOF
					}
					return nil
				}}
				limits := defaultSessionLimits()
				limits.perDomain = 1
				p := testPool(t, peer, limits)
				a := sessionCaller()
				a.target.remoteTTL = 10 * time.Second
				takeSession(t, p, &a).release()
				time.Sleep(9 * time.Second)
				a.target.revision = "v2"
				if mode == "local refusal" {
					peer.revision.Store(a.target.revision)
				}
				gen := p.publish(true, nil)
				synctest.Wait()
				stats := p.snapshot()
				require.Equal(t, 1, stats.debt)
				_, err := p.acquire(t.Context(), gen, &a)
				require.ErrorIs(t, err, errSessionOverload)
				time.Sleep(2 * time.Second)
				if mode == "local refusal" {
					require.Zero(t, peer.closed.Load())
					require.Equal(t, 1, stats.skipped)
					require.Zero(t, stats.unconfirmed)
				} else {
					require.Equal(t, int32(1), peer.closed.Load())
					require.Equal(t, 1, stats.unconfirmed)
					_, err = p.acquire(t.Context(), gen, &a)
					require.ErrorIs(t, err, errSessionOverload)
					time.Sleep(8 * time.Second)
				}
				takeSession(t, p, &a).release()
				require.Equal(t, int32(2), peer.initialize.Load())
			})
		})
	}
}

func TestUpstreamSessionRemoteExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		peer := &sessionPeer{}
		limits := defaultSessionLimits()
		limits.perDomain = 1
		p := testPool(t, peer, limits)
		a := sessionCaller()
		a.target.remoteTTL = 2 * time.Second
		first := takeSession(t, p, &a)
		first.release()
		time.Sleep(time.Second)
		// A local lookup without dispatch must not extend upstream life.
		borrowed := takeSession(t, p, &a)
		require.Same(t, first.entry, borrowed.entry)
		borrowed.release()
		time.Sleep(2 * time.Second)
		next := takeSession(t, p, &a)
		defer next.release()
		require.NotSame(t, first.entry, next.entry)
		require.Equal(t, int32(2), peer.initialize.Load())
		require.Zero(t, peer.closed.Load())
		require.Zero(t, p.snapshot().debt)
	})
}

func TestUpstreamSessionHandoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limits := defaultSessionLimits()
		limits.live = 1
		peer := &sessionPeer{}
		p := testPool(t, peer, limits)
		a, b := sessionCaller(), sessionCaller()
		b.subject = "other"
		first := takeSession(t, p, &a)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		head := takeAsync(ctx, p, &a)
		synctest.Wait()
		next := takeAsync(t.Context(), p, &a)
		synctest.Wait()
		last := takeAsync(t.Context(), p, &a)
		synctest.Wait()
		require.Equal(t, 3, p.snapshot().waiting)
		cancel()
		first.release()
		// A new key must not evict the only slot while it is being handed off.
		_, err := p.acquire(t.Context(), 1, &b)
		require.ErrorIs(t, err, errSessionOverload)
		synctest.Wait()
		require.ErrorIs(t, (<-head).err, context.Canceled)
		require.Empty(t, last)
		second := <-next
		require.NoError(t, second.err)
		require.Same(t, first.entry, second.lease.entry)
		second.lease.release()
		third := <-last
		require.NoError(t, third.err)
		require.Same(t, first.entry, third.lease.entry)
		third.lease.release()
		require.Equal(t, int32(1), peer.initialize.Load())
		require.Zero(t, p.snapshot().evicted)
		require.Zero(t, p.snapshot().waiting)
	})
}

func TestUpstreamSessionExpiryDuringCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limits := defaultSessionLimits()
		limits.cleanupWorkers = 1
		peer := &sessionPeer{before: func(r *http.Request, m string, _ int32) error {
			if m == http.MethodDelete {
				<-r.Context().Done()
				return r.Context().Err()
			}
			return nil
		}}
		p := testPool(t, peer, limits)
		a := sessionCaller()
		a.verified = false
		takeSession(t, p, &a).release()
		synctest.Wait()
		require.Equal(t, int32(1), peer.closed.Load())
		a.target.remoteTTL = 100 * time.Millisecond
		takeSession(t, p, &a).release()
		synctest.Wait()
		require.Equal(t, 2, p.snapshot().closing)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		require.Equal(t, int32(1), peer.closed.Load())
		require.Zero(t, p.snapshot().live)
		require.Equal(t, 1, p.snapshot().debt)
	})
}
