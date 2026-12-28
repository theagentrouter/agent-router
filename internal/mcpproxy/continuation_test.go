// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

func (c *continuationCaller) resume(ctx context.Context, state string, call continuationCall, answers map[string]json.RawMessage) (*continuation, error) {
	return c.resolveRetry(ctx, &callbackRequest{state: state, call: call, answers: answers}, false)
}

func continuationAccess(legacyClient bool) sessionAccess {
	a := sessionCaller()
	a.expires = time.Now().Add(time.Hour)
	if legacyClient {
		a.target = sessionTarget{route: "legacy", backend: "modern"}
	}
	return a
}

func continuationConfig(p *upstreamSessionPool, a *sessionAccess) *ProxyConfig {
	target := a.target
	route := &mcpProxyConfigRoute{backends: map[string]filterapi.MCPBackend{target.backend: {Name: target.backend}}}
	if target.domain == "" {
		route.legacyToModern = true
	} else {
		route.legacyTargets = map[string]sessionTarget{target.backend: target}
	}
	return &ProxyConfig{sessions: p, generation: p.generation, mcpProxyConfig: &mcpProxyConfig{
		routes: map[string]*mcpProxyConfigRoute{target.route: route},
	}}
}

func continuationClient(t *testing.T, p *upstreamSessionPool, a *sessionAccess, session string) *continuationCaller {
	t.Helper()
	c, err := continuationConfig(p, a).forRequest().continuationCaller(a, session)
	require.NoError(t, err)
	return c
}

func testCall(t *testing.T, id any) continuationCall {
	t.Helper()
	rpcID, err := json.Marshal(id)
	require.NoError(t, err)
	call, err := newContinuationCall(fmt.Appendf(nil, `{"jsonrpc":"2.0","id":%s,"method":"tools/call","params":{"name":"echo","arguments":{"n":9007199254740993}}}`, rpcID))
	require.NoError(t, err)
	return call
}

func continuationLease(t *testing.T, p *upstreamSessionPool, a *sessionAccess) *upstreamLease {
	t.Helper()
	l := takeSession(t, p, a)
	t.Cleanup(l.release)
	_, _, err := l.prepare(t.Context(), a, []byte(`{}`))
	require.NoError(t, err)
	return l
}

func TestContinuationRetry(t *testing.T) {
	peer := &sessionPeer{}
	p := testPool(t, peer, defaultSessionLimits())
	a := continuationAccess(false)
	c := continuationClient(t, p, &a, "")
	first := testCall(t, float64(1))
	_, err := c.begin(first, nil)
	require.ErrorIs(t, err, errContinuation)
	l := continuationLease(t, p, &a)
	require.Nil(t, p.inputs)
	require.Nil(t, p.operations)
	op, err := c.begin(first, l)
	require.NoError(t, err)
	_, err = c.begin(first, l)
	require.ErrorIs(t, err, errContinuation)
	_, _, err = l.prepareOperation(t.Context(), &a, []byte(`{}`), true)
	require.ErrorIs(t, err, errSessionStale)
	r, err := op.ask([]string{"one", "two"})
	require.NoError(t, err)
	require.NotEmpty(t, r.state)
	require.Empty(t, r.callbacks)
	_, err = op.ask([]string{"three"})
	require.ErrorIs(t, err, errContinuation)
	require.ErrorIs(t, c.answer(t.Context(), r.state, []byte(`{}`), false), errContinuation)
	answers := map[string]json.RawMessage{"one": []byte(`{"roots":[]}`), "two": []byte(`{"action":"decline"}`)}
	retry := testCall(t, "1") // Numeric 1 and string "1" are distinct.
	for _, invalid := range []map[string]json.RawMessage{
		nil,
		{"one": answers["one"]},
		{"one": answers["one"], "other": answers["two"]},
		{"one": answers["one"], "two": nil},
		{"one": answers["one"], "two": make([]byte, maxRoundBytes)},
	} {
		_, err = c.resume(t.Context(), r.state, retry, invalid)
		require.ErrorIs(t, err, errContinuation)
	}
	for _, wrong := range []continuationCall{first, {id: retry.id}} {
		_, err = c.resume(t.Context(), r.state, wrong, answers)
		require.ErrorIs(t, err, errContinuation)
	}
	_, err = c.resume(t.Context(), r.state+"x", retry, answers)
	require.ErrorIs(t, err, errContinuation)
	match, err := c.resume(t.Context(), r.state, retry, answers)
	require.NoError(t, err)
	require.Same(t, op, match)
	answers["one"][0] = '!'
	got, err := r.wait(t.Context())
	require.NoError(t, err)
	require.JSONEq(t, `{"roots":[]}`, string(got["one"]))
	_, err = r.wait(t.Context())
	require.ErrorIs(t, err, errContinuation)
	second, err := op.ask([]string{"one", "two"})
	require.NoError(t, err)
	require.NotEqual(t, r.state, second.state)
	for _, prior := range []continuationCall{first, retry} {
		_, err = c.resume(t.Context(), second.state, prior, got)
		require.ErrorIs(t, err, errContinuation)
	}
	last := testCall(t, "last")
	_, err = c.resume(t.Context(), r.state, last, got)
	require.ErrorIs(t, err, errContinuation)
	_, err = c.resume(t.Context(), second.state, last, got)
	require.NoError(t, err)
	_, err = second.wait(t.Context())
	require.NoError(t, err)
	op.finish(nil)
	op.finish(context.Canceled)
	l.release()
	require.Empty(t, p.inputs)
	require.Empty(t, p.operations)
	other := takeSession(t, p, &a)
	defer other.release()
	require.Same(t, l.entry, other.entry)
	require.EqualValues(t, 1, peer.initialize.Load())
	require.Zero(t, peer.calls.Load())
}

func TestContinuationCallbacks(t *testing.T) {
	p := testPool(t, &sessionPeer{}, defaultSessionLimits())
	a := continuationAccess(true)
	c := continuationClient(t, p, &a, "session")
	first := testCall(t, "call")
	op, err := c.begin(first, nil)
	require.NoError(t, err)
	defer op.finish(nil)
	for _, keys := range [][]string{nil, {""}, {"a", "a"}, {strings.Repeat("x", 257)}, make([]string, maxRoundInputs+1)} {
		_, err = op.ask(keys)
		require.ErrorIs(t, err, errContinuation)
		require.Empty(t, p.inputs)
	}
	var r *inputRound
	for i := range maxContinuationRounds {
		r, err = op.ask([]string{"read", "prompt"})
		require.NoError(t, err)
		require.Empty(t, r.state)
		read, prompt := r.callbacks["read"], r.callbacks["prompt"]
		require.NotEqual(t, read, prompt)
		_, err = c.resume(t.Context(), prompt, first, nil)
		require.ErrorIs(t, err, errContinuation)
		data := []byte(`{"action":"cancel"}`)
		require.NoError(t, c.answer(t.Context(), prompt, data, false))
		data[0] = '!'
		require.ErrorIs(t, c.answer(t.Context(), prompt, data, false), errContinuation)
		require.ErrorIs(t, c.answer(t.Context(), read, make([]byte, maxRoundBytes), false), errContinuation)
		select {
		case <-r.ready:
			t.Fatal("partial round delivered")
		default:
		}
		require.NoError(t, c.answer(t.Context(), read, []byte(`{"roots":[]}`), false))
		got, waitErr := r.wait(t.Context())
		require.NoError(t, waitErr)
		require.JSONEq(t, `{"action":"cancel"}`, string(got["prompt"]))
		require.JSONEq(t, `{"roots":[]}`, string(got["read"]))
		require.ErrorIs(t, c.answer(t.Context(), read, data, false), errContinuation)
		require.Equal(t, i+1, op.rounds)
	}
	_, err = op.ask([]string{"retry"})
	require.ErrorIs(t, err, errContinuation)
}

func TestContinuationIsolation(t *testing.T) {
	p := testPool(t, &sessionPeer{}, defaultSessionLimits())
	a := continuationAccess(true)
	cfg := continuationConfig(p, &a)
	for _, change := range []func(*sessionAccess){
		func(a *sessionAccess) { a.authorized = false },
		func(a *sessionAccess) { a.verified = false },
		func(a *sessionAccess) { a.subject = "" },
		func(a *sessionAccess) { a.expires = time.Time{} },
		func(a *sessionAccess) { a.expires = time.Now() },
		func(a *sessionAccess) { a.target.backend = "missing" },
	} {
		bad := a
		change(&bad)
		_, err := cfg.continuationCaller(&bad, "session")
		require.ErrorIs(t, err, errSessionDenied)
	}
	_, err := cfg.continuationCaller(&a, "")
	require.ErrorIs(t, err, errSessionDenied)
	c := continuationClient(t, p, &a, "session")
	op, err := c.begin(testCall(t, "call"), nil)
	require.NoError(t, err)
	defer op.finish(nil)
	r, err := op.ask([]string{"input"})
	require.NoError(t, err)
	id := r.callbacks["input"]
	reply := []byte(`{"action":"decline"}`)
	for _, change := range []func(*sessionAccess){
		func(a *sessionAccess) { a.issuer += "x" },
		func(a *sessionAccess) { a.tenant += "x" },
		func(a *sessionAccess) { a.subject += "x" },
		func(a *sessionAccess) { a.policy += "x" },
		func(a *sessionAccess) { a.claims += "x" },
		func(a *sessionAccess) { a.headers.Set("Authorization", "different") },
		func(a *sessionAccess) { a.target.route += "x" },
		func(a *sessionAccess) { a.target.backend += "x" },
	} {
		other := a
		other.headers = a.headers.Clone()
		change(&other)
		require.ErrorIs(t, continuationClient(t, p, &other, "session").answer(t.Context(), id, reply, false), errContinuation)
	}
	require.ErrorIs(t, continuationClient(t, p, &a, "other").answer(t.Context(), id, reply, false), errContinuation)
	replica := testPool(t, &sessionPeer{}, defaultSessionLimits())
	require.ErrorIs(t, continuationClient(t, replica, &a, "session").answer(t.Context(), id, reply, false), errContinuation)
	require.NoError(t, continuationClient(t, p, &a, "session").answer(t.Context(), id, reply, false))
	_, err = r.wait(t.Context())
	require.NoError(t, err)
}

func TestContinuationSingleUse(t *testing.T) {
	p := testPool(t, &sessionPeer{}, defaultSessionLimits())
	a := continuationAccess(false)
	c := continuationClient(t, p, &a, "")
	op, err := c.begin(testCall(t, "one"), continuationLease(t, p, &a))
	require.NoError(t, err)
	defer op.finish(nil)
	r, err := op.ask([]string{"key"})
	require.NoError(t, err)
	answers := map[string]json.RawMessage{"key": []byte(`{"roots":[]}`)}
	retry := testCall(t, "two")
	for _, change := range []func(*sessionAccess){
		func(a *sessionAccess) { a.target.revision = "v2" },
		func(a *sessionAccess) { a.target.domain = "elsewhere" },
		func(a *sessionAccess) { a.subject = "another" },
	} {
		other := a
		change(&other)
		_, err = continuationClient(t, p, &other, "").resume(t.Context(), r.state, retry, answers)
		require.ErrorIs(t, err, errContinuation)
	}
	const attempts = 32
	accepted := make(chan error, attempts)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range attempts {
		// Distinct IDs exercise state consumption separately from ID replay.
		attempt := testCall(t, fmt.Sprintf("retry-%d", i))
		wg.Go(func() {
			<-start
			_, resumeErr := c.resume(t.Context(), r.state, attempt, answers)
			accepted <- resumeErr
		})
	}
	close(start)
	wg.Wait()
	close(accepted)
	var successes int
	for err := range accepted {
		if err == nil {
			successes++
		} else {
			require.ErrorIs(t, err, errContinuation)
		}
	}
	require.Equal(t, 1, successes)
	require.NotContains(t, p.inputs, r.state)
	_, err = c.resume(t.Context(), r.state, retry, answers)
	require.ErrorIs(t, err, errContinuation)
	got, err := r.wait(t.Context())
	require.NoError(t, err)
	require.Equal(t, answers, got)
}

func TestContinuationCapacity(t *testing.T) {
	p := testPool(t, &sessionPeer{}, defaultSessionLimits())
	call := testCall(t, "start")
	begin := func(i int, route string) (*continuation, error) {
		a := continuationAccess(true)
		a.subject = fmt.Sprint(i)
		a.target.route = route
		return continuationClient(t, p, &a, "session").begin(call, nil)
	}
	var first *continuation
	for i := range maxContinuations {
		op, err := begin(i/maxCallerContinuations, fmt.Sprint(i/maxRouteContinuations))
		require.NoError(t, err)
		if i == 0 {
			first = op
		}
		if i+1 == maxCallerContinuations {
			_, err = begin(0, "other")
			require.ErrorIs(t, err, errSessionOverload)
		}
		if i+1 == maxRouteContinuations {
			_, err = begin(-1, "0")
			require.ErrorIs(t, err, errSessionOverload)
		}
	}
	_, err := begin(-1, "extra")
	require.ErrorIs(t, err, errSessionOverload)
	first.finish(nil)
	_, err = begin(-1, "extra")
	require.NoError(t, err)
	(&ProxyConfig{sessions: p}).BeginSessionShutdown()
	require.Empty(t, p.operations)
}

func TestContinuationExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := testPool(t, &sessionPeer{}, defaultSessionLimits())
		a := continuationAccess(true)
		a.expires = time.Now().Add(time.Second)
		c := continuationClient(t, p, &a, "session")
		op, err := c.begin(testCall(t, "one"), nil)
		require.NoError(t, err)
		r, err := op.ask([]string{"one"})
		require.NoError(t, err)
		time.Sleep(time.Second)
		synctest.Wait()
		require.ErrorIs(t, context.Cause(op.ctx), context.DeadlineExceeded)
		require.ErrorIs(t, c.answer(t.Context(), r.callbacks["one"], []byte(`{}`), false), errContinuation)
		require.Empty(t, p.operations)
		require.Empty(t, p.inputs)
		_, err = c.begin(testCall(t, "two"), nil)
		require.ErrorIs(t, err, errContinuation)

		a.expires = time.Now().Add(time.Hour)
		c = continuationClient(t, p, &a, "session")
		op, err = c.begin(testCall(t, "next"), nil)
		require.NoError(t, err)
		r, err = op.ask([]string{"late"})
		require.NoError(t, err)
		time.Sleep(continuationLifetime - time.Second)
		require.NoError(t, c.answer(t.Context(), r.callbacks["late"], []byte(`{}`), false))
		_, err = r.wait(t.Context())
		require.NoError(t, err)
		r, err = op.ask([]string{"last"})
		require.NoError(t, err)
		_, err = r.wait(t.Context())
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Empty(t, p.inputs)
	})
}

func TestContinuationCallIdentity(t *testing.T) {
	initial := testCall(t, "a")
	const params = `{"inputResponses":{"k":{}},"arguments":{"n":9007199254740993},"requestState":"opaque","name":"echo"}`
	parse := func(id, method, fields string) (continuationCall, error) {
		return newContinuationCall(fmt.Appendf(nil, `{"jsonrpc":"2.0","id":%s,"method":%q,"params":%s}`, id, method, fields))
	}
	retry, err := parse(`"b"`, "tools/call", params)
	require.NoError(t, err)
	require.Equal(t, initial.operation, retry.operation)
	require.NotEqual(t, initial.id, retry.id)
	for _, param := range []string{
		`{"name":"echo","arguments":{"n":9007199254740992}}`,
		`{"name":"echo","arguments":{"n":9007199254740993},"extra":true}`,
		`{"name":"other","arguments":{"n":9007199254740993}}`,
	} {
		changed, changeErr := parse(`"b"`, "tools/call", param)
		require.NoError(t, changeErr)
		require.NotEqual(t, initial.operation, changed.operation)
	}
	for _, method := range []string{"resources/read", "prompts/get"} {
		other, changeErr := parse(`"b"`, method, params)
		require.NoError(t, changeErr)
		require.NotEqual(t, initial.operation, other.operation)
	}
	for _, bad := range []string{"null", "false", "1.1", "1e2", "9223372036854775808", "{}", "[]"} {
		_, err = parse(bad, "tools/call", params)
		require.ErrorIs(t, err, errContinuation)
	}
	for _, bad := range []string{"", `{"jsonrpc":"2.0","method":"tools/call","params":{}}`, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":null}`} {
		_, err = newContinuationCall([]byte(bad))
		require.ErrorIs(t, err, errContinuation)
	}
	escaped, err := parse(`"\u0062"`, "tools/call", params)
	require.NoError(t, err)
	require.Equal(t, retry.id, escaped.id)
	zero, err := parse("-0", "tools/call", params)
	require.NoError(t, err)
	require.Equal(t, testCall(t, 0).id, zero.id)
}

func TestContinuationIntegerIDs(t *testing.T) {
	p := testPool(t, &sessionPeer{}, defaultSessionLimits())
	a := continuationAccess(false)
	c := continuationClient(t, p, &a, "")
	const first = int64(9007199254740992)
	op, err := c.begin(testCall(t, first), continuationLease(t, p, &a))
	require.NoError(t, err)
	defer op.finish(nil)
	r, err := op.ask([]string{"roots"})
	require.NoError(t, err)
	answers := map[string]json.RawMessage{"roots": []byte(`{"roots":[]}`)}
	_, err = c.resume(t.Context(), r.state, testCall(t, first), answers)
	require.ErrorIs(t, err, errContinuation)
	_, err = c.resume(t.Context(), r.state, testCall(t, first+1), answers)
	require.NoError(t, err)
	_, err = r.wait(t.Context())
	require.NoError(t, err)
}

func TestContinuationStops(t *testing.T) {
	for _, action := range []string{"reload", "withdraw", "shutdown", "release", "invalidate", "cancel", "wait canceled", "timeout"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := testPool(t, &sessionPeer{}, defaultSessionLimits())
				a := continuationAccess(false)
				p.publish(true, map[sessionTarget]struct{}{a.target: {}})
				c := continuationClient(t, p, &a, "")
				l := takeSession(t, p, &a)
				defer l.release()
				req, _, err := l.prepare(t.Context(), &a, []byte(`{}`))
				require.NoError(t, err)
				op, err := c.begin(testCall(t, "first"), l)
				require.NoError(t, err)
				r, err := op.ask([]string{"answer"})
				require.NoError(t, err)
				waitCtx, cancel := context.WithCancel(t.Context())
				defer cancel()
				want := errSessionStale
				switch action {
				case "reload":
					p.publish(true, nil)
				case "withdraw":
					p.withdraw(nil)
				case "shutdown":
					(&ProxyConfig{sessions: p}).BeginSessionShutdown()
				case "release":
					l.release()
				case "invalidate":
					l.invalidate()
				case "cancel":
					op.finish(context.Canceled)
					want = context.Canceled
				case "wait canceled":
					cancel()
					want = context.Canceled
				case "timeout":
					require.Equal(t, l.entry.deadline, op.deadline)
					time.Sleep(time.Until(op.deadline))
					synctest.Wait()
					want = context.DeadlineExceeded
				}
				_, err = r.wait(waitCtx)
				require.ErrorIs(t, err, want)
				require.Error(t, req.Context().Err())
				require.True(t, l.entry.retired)
				_, err = c.resume(t.Context(), r.state, testCall(t, "late"), map[string]json.RawMessage{"answer": []byte(`{}`)})
				require.ErrorIs(t, err, errContinuation)
				require.Empty(t, p.operations)
				require.Empty(t, p.inputs)
			})
		})
	}
}

func TestContinuationQueuedAnswer(t *testing.T) {
	p := testPool(t, &sessionPeer{}, defaultSessionLimits())
	a := continuationAccess(true)
	c := continuationClient(t, p, &a, "legacy-id")
	op, err := c.begin(testCall(t, "client"), nil)
	require.NoError(t, err)
	r, err := op.ask([]string{"roots"})
	require.NoError(t, err)
	require.NoError(t, c.answer(t.Context(), r.callbacks["roots"], []byte(`{"roots":[]}`), false))
	// Revocation must also discard an answer already queued for delivery.
	p.publish(true, nil)
	data, err := r.wait(t.Context())
	require.ErrorIs(t, err, errSessionStale)
	require.Nil(t, data)
	require.Nil(t, r.answers)
	_, err = c.begin(testCall(t, "stale"), nil)
	require.ErrorIs(t, err, errContinuation)
}

func TestContinuationDormant(t *testing.T) {
	peer, bind := legacyToolPeer(t, `{"tools":{}}`, nil)
	cfg, h := modernToolGateway(t, legacyToolConfig(), bind)
	res := modernToolRequest(t, h, "r", "tools/call", "b__run", `,"requestState":"unknown","inputResponses":{"a":{"roots":[]}}`, "alice")
	require.Equal(t, http.StatusBadRequest, res.Code)
	require.Zero(t, peer.initialize.Load())
	require.Zero(t, peer.calls.Load())
	require.Nil(t, cfg.sessions.inputs)
	require.Nil(t, cfg.sessions.operations)
}

func TestContinuationSelectiveWithdrawal(t *testing.T) {
	p := testPool(t, &sessionPeer{}, defaultSessionLimits())
	a, b := continuationAccess(false), continuationAccess(false)
	b.target.route = "healthy"
	p.publish(true, map[sessionTarget]struct{}{a.target: {}, b.target: {}})
	start := func(a *sessionAccess) (*continuationCaller, *inputRound) {
		c := continuationClient(t, p, a, "")
		op, err := c.begin(testCall(t, "first"), continuationLease(t, p, a))
		require.NoError(t, err)
		r, err := op.ask([]string{"roots"})
		require.NoError(t, err)
		return c, r
	}
	old, withdrawn := start(&a)
	current, kept := start(&b)
	p.withdraw(map[sessionTarget]struct{}{b.target: {}})
	retry := testCall(t, "next")
	answers := map[string]json.RawMessage{"roots": []byte(`{"roots":[]}`)}
	_, err := old.resume(t.Context(), withdrawn.state, retry, answers)
	require.ErrorIs(t, err, errContinuation)
	_, err = withdrawn.wait(t.Context())
	require.ErrorIs(t, err, errSessionStale)
	active, err := current.resume(t.Context(), kept.state, retry, answers)
	require.NoError(t, err)
	got, err := kept.wait(t.Context())
	require.NoError(t, err)
	require.Equal(t, answers, got)
	active.finish(nil)
	require.Empty(t, p.operations)
}

func TestContinuationConcurrentCallbacks(t *testing.T) {
	p := testPool(t, &sessionPeer{}, defaultSessionLimits())
	a := continuationAccess(true)
	c := continuationClient(t, p, &a, "session")
	op, err := c.begin(testCall(t, "call"), nil)
	require.NoError(t, err)
	defer op.finish(nil)
	keys := make([]string, maxRoundInputs)
	for i := range keys {
		keys[i] = fmt.Sprint(i)
	}
	r, err := op.ask(keys)
	require.NoError(t, err)
	var wg sync.WaitGroup
	replies := make(chan error, 2*len(keys))
	for _, id := range r.callbacks {
		for range 2 {
			wg.Go(func() { replies <- c.answer(t.Context(), id, []byte(`{"roots":[]}`), false) })
		}
	}
	waitCtx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	got, err := r.wait(waitCtx)
	wg.Wait()
	close(replies)
	require.NoError(t, err)
	require.Len(t, got, len(keys))
	var accepted int
	for reply := range replies {
		if reply == nil {
			accepted++
		} else {
			require.ErrorIs(t, reply, errContinuation)
		}
	}
	require.Equal(t, len(keys), accepted)
	require.Empty(t, p.inputs)
}

func TestContinuationExchangeCancellation(t *testing.T) {
	for _, phase := range []string{"before admission", "pending", "waiting", "queued", "short deadline"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := testPool(t, &sessionPeer{}, defaultSessionLimits())
				a := continuationAccess(false)
				c := continuationClient(t, p, &a, "")
				l := takeSession(t, p, &a)
				defer l.release()
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				req, _, err := l.prepare(ctx, &a, []byte(`{}`))
				require.NoError(t, err)
				if phase == "before admission" {
					cancel()
				}
				op, err := c.begin(testCall(t, "first"), l)
				if phase == "before admission" {
					require.ErrorIs(t, err, context.Canceled)
					require.True(t, l.entry.retired)
					require.Empty(t, p.operations)
					return
				}
				require.NoError(t, err)
				r, err := op.ask([]string{"key"})
				require.NoError(t, err)
				answers := map[string]json.RawMessage{"key": []byte(`{"roots":[]}`)}
				if phase == "queued" {
					_, err = c.resume(t.Context(), r.state, testCall(t, "second"), answers)
					require.NoError(t, err)
				}
				want := context.Canceled
				if phase == "short deadline" {
					want = context.DeadlineExceeded
					time.Sleep(time.Second)
				} else {
					cancel()
				}
				if phase == "short deadline" || phase == "waiting" {
					// No new client activity is needed to wake an idle owner.
					synctest.Wait()
					require.ErrorIs(t, context.Cause(op.ctx), want)
				}
				require.ErrorIs(t, ctx.Err(), want)
				// The operation timer can cancel the child request before
				// the parent deadline fires at the same instant.
				require.Error(t, req.Context().Err())
				if phase == "pending" {
					_, err = c.resume(t.Context(), r.state, testCall(t, "second"), answers)
					require.ErrorIs(t, err, errContinuation)
				}
				got, err := r.wait(op.ctx)
				require.ErrorIs(t, err, want)
				require.Nil(t, got)
				require.True(t, l.entry.retired)
				require.Empty(t, p.inputs)
				require.Empty(t, p.operations)
			})
		})
	}
}

func TestContinuationRoundBudget(t *testing.T) {
	p := testPool(t, &sessionPeer{}, defaultSessionLimits())
	a := continuationAccess(true)
	c := continuationClient(t, p, &a, "session")
	op, err := c.begin(testCall(t, "first"), nil)
	require.NoError(t, err)
	defer op.finish(nil)
	r, err := op.ask([]string{"a", "b", "c"})
	require.NoError(t, err)
	answer := func(n int) []byte {
		const prefix = `{"action":"accept","content":{"value":"`
		const suffix = `"}}`
		return []byte(prefix + strings.Repeat("a", n-len(prefix)-len(suffix)) + suffix)
	}
	for _, size := range []int{maxRoundBytes, maxRoundBytes - 1, maxRoundBytes - 4, maxRoundBytes - 2*callbackReserveBytes + 1} {
		require.ErrorIs(t, c.answer(t.Context(), r.callbacks["a"], answer(size), false), errContinuation)
	}
	require.Zero(t, r.size)
	require.Len(t, p.inputs, 3)
	roots := []byte(`{"roots":[]}`)
	require.NoError(t, c.answer(t.Context(), r.callbacks["b"], roots, false))
	available := maxRoundBytes - len(roots) - callbackReserveBytes
	require.ErrorIs(t, c.answer(t.Context(), r.callbacks["a"], answer(available+1), false), errContinuation)
	require.NoError(t, c.answer(t.Context(), r.callbacks["a"], answer(available), false))
	require.NoError(t, c.answer(t.Context(), r.callbacks["c"], answer(callbackReserveBytes), false))
	got, err := r.wait(t.Context())
	require.NoError(t, err)
	require.Len(t, got, 3)
	require.Equal(t, maxRoundBytes, len(got["a"])+len(got["b"])+len(got["c"]))
}
