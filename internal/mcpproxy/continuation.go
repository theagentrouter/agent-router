// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/envoyproxy/ai-gateway/internal/json"
)

// Internal ceilings for interactive translation in either direction.
// Allocate the registries only on routes with callbacks enabled.
const (
	maxContinuations       = 128
	maxCallerContinuations = 4
	maxRouteContinuations  = 32
	maxContinuationRounds  = 10
	maxRoundInputs         = 8
	maxRoundBytes          = 64 << 10
	// Room for a compact roots, elicitation or sampling result. Only
	// outstanding callbacks need this allowance, not completed ones.
	callbackReserveBytes = 128
	continuationLifetime = 2 * time.Minute
)

var errContinuation = errors.New("invalid or expired MCP continuation")

// Construct this from a request snapshot after selection and authorization,
// again for every retry or callback. A state handle alone grants no access.
type translationOwner struct {
	pool          *upstreamSessionPool
	key           sessionKey
	clientSession [sha256.Size]byte
	expires       time.Time
}

type continuationCaller struct {
	translationOwner
	policy         *callbackPolicy
	legacyProtocol string
}

func (c *ProxyConfig) continuationCaller(a *sessionAccess, legacyID string) (*continuationCaller, error) {
	owner, err := c.translationOwner(a, legacyID)
	if err != nil {
		return nil, err
	}
	return &continuationCaller{translationOwner: *owner, legacyProtocol: a.protocol}, nil
}

func (c *ProxyConfig) translationOwner(a *sessionAccess, legacyID string) (*translationOwner, error) {
	if c.sessions == nil || c.mcpProxyConfig == nil || a == nil || !a.reusable() || !a.valid(time.Now()) || a.expires.IsZero() {
		return nil, errSessionDenied
	}
	t := a.target
	route := c.routes[t.route]
	if route == nil || t.route == "" || t.backend == "" || len(t.route)+len(t.backend) > 2048 {
		return nil, errSessionDenied
	}
	if _, ok := route.backends[t.backend]; !ok {
		return nil, errSessionDenied
	}

	caller := &translationOwner{pool: c.sessions, expires: a.expires}
	var err error
	// Auto can serve both directions on one route. Only a translated
	// legacy session carries a downstream ID and uses a stateless target.
	if route.legacyToModern || (route.autoTranslation && (route.modernCallbacks || route.modernListen) && legacyID != "") {
		// Use the authenticated legacy session, never the modern backend's
		// opaque requestState. The generation pins this stateless target.
		if legacyID == "" || t != (sessionTarget{route: t.route, backend: t.backend}) {
			return nil, errSessionDenied
		}
		caller.clientSession = sha256.Sum256([]byte(legacyID))
		caller.key, err = c.sessions.callerKey(c.generation, a)
	} else {
		if legacyID != "" || route.legacyTargets[t.backend] != t || route.modernToLegacyUnavailable {
			return nil, errSessionDenied
		}
		caller.key, err = c.sessions.partition(c.generation, a)
	}
	if err != nil {
		return nil, err
	}
	return caller, nil
}

// Hash validated parameters before the gateway adds per-hop metadata.
// Ignore only the retry envelope. Frame the sorted top-level keys and raw
// values so extensions and large numbers participate without float conversion.
// Re-encoding a nested value differently fails closed.
type continuationCall struct {
	operation, id [sha256.Size]byte
}

type continuationEnvelope struct {
	Version string                     `json:"jsonrpc"`
	ID      json.RawMessage            `json:"id"`
	Method  string                     `json:"method"`
	Params  map[string]json.RawMessage `json:"params"`
}

// Use the original envelope: the SDK decodes numeric IDs via float64.
// Re-encoding an SDK request here would collapse distinct integer IDs.
func newContinuationCall(body []byte) (continuationCall, error) {
	var req continuationEnvelope
	if json.Unmarshal(body, &req) != nil {
		return continuationCall{}, errContinuation
	}
	return req.fingerprint()
}

func (req *continuationEnvelope) fingerprint() (continuationCall, error) {
	if req.Version != "2.0" || len(req.ID) == 0 || req.Params == nil {
		return continuationCall{}, errContinuation
	}
	switch req.Method {
	case "tools/call", "prompts/get", "resources/read":
	default:
		return continuationCall{}, errContinuation
	}
	params := req.Params
	h := sha256.New()
	field := func(data []byte) {
		var size [8]byte
		binary.BigEndian.PutUint64(size[:], uint64(len(data)))
		h.Write(size[:])
		h.Write(data)
	}
	field([]byte(req.Method))
	for _, key := range slices.Sorted(maps.Keys(params)) {
		if key == "requestState" || key == "inputResponses" {
			continue
		}
		field([]byte(key))
		field(params[key])
	}
	id, err := exactRPCID(req.ID)
	if err != nil {
		return continuationCall{}, err
	}
	call := continuationCall{id: sha256.Sum256(id)}
	h.Sum(call.operation[:0])
	return call, nil
}

// Preserve the type, but normalize string escapes and negative zero.
func exactRPCID(raw json.RawMessage) ([]byte, error) {
	if len(raw) == 0 {
		return nil, errContinuation
	}
	var id []byte
	if raw[0] == '"' {
		var text string
		if json.Unmarshal(raw, &text) != nil {
			return nil, errContinuation
		}
		id = strconv.AppendQuote(nil, text)
	} else {
		n, err := strconv.ParseInt(string(raw), 10, 64)
		if err != nil {
			return nil, errContinuation
		}
		id = strconv.AppendInt(nil, n, 10)
	}
	return id, nil
}

// One operation may span multiple HTTP requests. Its owner keeps the
// upstream exchange and releases its lease. The registry stores neither
// HTTP contexts nor the upstream's requestState. All transitions use pool.mu.
type continuation struct {
	replies      chan callbackReply
	owner        continuationCaller
	call         continuationCall
	lease        *upstreamLease
	seen         map[[sha256.Size]byte]bool
	ctx          context.Context
	cancel       context.CancelCauseFunc
	deadline     time.Time
	exchangeDone <-chan struct{}
	rounds       int
	pending      *inputRound
}

func (c *continuationCaller) begin(call continuationCall, lease *upstreamLease) (*continuation, error) {
	return c.beginExchange(call, lease, nil)
}

func (c *continuationCaller) beginExchange(call continuationCall, lease *upstreamLease, exchangeDone <-chan struct{}) (*continuation, error) {
	p := c.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if call == (continuationCall{}) || !p.current(&c.key) || !now.Before(c.expires) {
		return nil, errContinuation
	}
	deadline := now.Add(continuationLifetime)
	if c.expires.Before(deadline) {
		deadline = c.expires
	}
	if c.clientSession == ([sha256.Size]byte{}) {
		if lease == nil || lease.pool != p || lease.entry.owner != lease || lease.entry.key != c.key ||
			!lease.dispatched || lease.entry.retired || lease.continuation != nil || !now.Before(lease.entry.deadline) {
			return nil, errContinuation
		}
		// The upstream exchange can end before the lease expires. A dead
		// exchange must neither admit a new round nor return to the pool.
		exchangeDone = lease.exchangeDone
		if lease.exchangeDeadline.Before(deadline) {
			deadline = lease.exchangeDeadline
		}
		if err := exchangeError(exchangeDone, deadline); err != nil {
			p.retire(lease.entry)
			return nil, err
		}
	} else if lease != nil {
		return nil, errContinuation
	}
	var principal, route int
	for op := range p.operations {
		if op.owner.key.principal == c.key.principal {
			principal++
		}
		if op.owner.key.route == c.key.route {
			route++
		}
	}
	if len(p.operations) >= maxContinuations || route >= maxRouteContinuations || principal >= maxCallerContinuations {
		return nil, errSessionOverload
	}
	if p.operations == nil {
		p.operations = make(map[*continuation]struct{})
		p.inputs = make(map[string]pendingInput)
	}
	op := &continuation{owner: *c, call: call, lease: lease, deadline: deadline, seen: map[[sha256.Size]byte]bool{call.id: true}}
	op.ctx, op.cancel = context.WithCancelCause(p.work)
	p.operations[op] = struct{}{}
	if lease != nil {
		lease.continuation = op
	}
	op.exchangeDone = exchangeDone
	go op.watch()
	return op, nil
}

// The owner can be waiting on the operation alone. Wake it on cancellation
// of the actual upstream exchange, independent of the client's HTTP retry.
func (op *continuation) watch() {
	timer := time.NewTimer(time.Until(op.deadline))
	defer timer.Stop()
	select {
	case <-op.ctx.Done():
	case <-op.exchangeDone:
		op.finish(context.Canceled)
	case <-timer.C:
		op.finish(context.DeadlineExceeded)
	}
}

func exchangeError(done <-chan struct{}, deadline time.Time) error {
	if !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	select {
	case <-done:
		return context.Canceled
	default:
		return nil
	}
}

func (op *continuation) finish(err error) {
	p := op.owner.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	op.stopLocked(err)
}

func (op *continuation) stopLocked(err error) {
	p := op.owner.pool
	if _, ok := p.operations[op]; !ok {
		return
	}
	// The pool sweep and the operation timer can fire at the same instant.
	// Classify by the absolute deadline, independent of lock acquisition order.
	if cause := exchangeError(op.exchangeDone, op.deadline); cause != nil {
		err = cause
	}
	delete(p.operations, op)
	if op.pending != nil {
		op.pending.discardLocked()
		if err == nil {
			err = context.Canceled
		}
	}
	op.cancel(err)
	// A partially completed exchange must not return to the idle pool.
	if l := op.lease; err != nil && l != nil {
		if l.finish != nil {
			l.finish()
			l.finish = nil
		}
		if !l.entry.retired {
			p.retire(l.entry)
		}
	}
}

func (p *upstreamSessionPool) cancelContinuationsLocked(routes map[string]bool) {
	for op := range p.operations {
		if routes == nil || routes[op.owner.key.route] {
			op.stopLocked(errSessionStale)
		}
	}
}

// A delayed watcher must not allow a late response through.
func (op *continuation) activeLocked() bool {
	if op.ctx.Err() != nil {
		return false
	}
	if err := exchangeError(op.exchangeDone, op.deadline); err != nil {
		op.stopLocked(err)
		return false
	}
	return true
}

type pendingInput struct {
	round *inputRound
	key   string // Empty for a modern retry supplying a complete input map.
	check func(json.RawMessage) bool
}

type inputRound struct {
	// Immutable once registered. Validate outside the shared pool lock.
	checkAnswer func(json.RawMessage) bool
	op          *continuation
	state       string
	callbacks   map[string]string // upstream input key to legacy JSON-RPC ID
	answers     map[string]json.RawMessage
	size        int
	ready       chan struct{}
}

// Modern callers get one requestState per round. Legacy callers get one
// independent JSON-RPC ID per callback and may reply in any order.
func (op *continuation) ask(keys []string) (*inputRound, error) {
	return op.askChecked(keys, nil)
}

func (op *continuation) askChecked(keys []string, check func(json.RawMessage) bool) (*inputRound, error) {
	return op.registerRound(keys, check, nil)
}

func (op *continuation) registerRound(keys []string, check func(json.RawMessage) bool, checks map[string]func(json.RawMessage) bool) (*inputRound, error) {
	p := op.owner.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	if !op.activeLocked() || op.pending != nil || len(keys) == 0 || len(keys) > maxRoundInputs || op.rounds >= maxContinuationRounds {
		return nil, errContinuation
	}
	r := &inputRound{op: op, checkAnswer: check, answers: make(map[string]json.RawMessage, len(keys)), ready: make(chan struct{})}
	for _, key := range keys {
		if _, exists := r.answers[key]; exists || len(key) == 0 || len(key) > 256 {
			return nil, errContinuation
		}
		r.answers[strings.Clone(key)] = nil
	}
	if op.lease != nil {
		r.state = translationStatePrefix + rand.Text()
		p.inputs[r.state] = pendingInput{round: r}
	} else {
		r.callbacks = make(map[string]string, len(keys))
		for key := range r.answers {
			id := rand.Text()
			r.callbacks[key] = id
			p.inputs[id] = pendingInput{round: r, key: key, check: checks[key]}
		}
	}
	op.rounds++
	op.pending = r
	return r, nil
}

// Check the binding before touching the round. An invalid or misdirected
// answer must not consume the real caller's opportunity to reply.
func (c *continuationCaller) lookupLocked(token string) (pendingInput, error) {
	slot, ok := c.pool.inputs[token]
	if !ok {
		return pendingInput{}, errContinuation
	}
	op := slot.round.op
	if op.owner.key != c.key || op.owner.clientSession != c.clientSession || !time.Now().Before(c.expires) || !op.activeLocked() {
		return pendingInput{}, errContinuation
	}
	return slot, nil
}

// The adapter validates each answer against its negotiated callback type
// before handoff. Validate the whole batch before consuming the state.
func (c *continuationCaller) resolveRetry(ctx context.Context, retry *callbackRequest, upgraded bool) (*continuation, error) {
	state, call, answers := retry.state, retry.call, retry.answers
	p := c.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	slot, err := c.lookupLocked(state)
	if err != nil || slot.key != "" {
		return nil, errContinuation
	}
	r := slot.round
	op := r.op
	if op.call.operation != call.operation || op.seen[call.id] || len(answers) != len(r.answers) {
		return nil, errContinuation
	}
	total := 0
	for key := range r.answers {
		answer := answers[key]
		if len(answer) == 0 || len(answer) > maxRoundBytes-total {
			return nil, errContinuation
		}
		total += len(answer)
	}
	// A canceled HTTP retry must not consume another request's chance
	// to resume. Check at the commit point while holding the pool lock.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Retire only the validated, still-pending round. A concurrent
	// answer, cancellation or new round must win before this point.
	if upgraded {
		op.stopLocked(errContinuation)
		return nil, errContinuation
	}
	for key := range r.answers {
		r.answers[key] = bytes.Clone(answers[key])
	}
	op.seen[call.id] = true
	delete(p.inputs, state)
	close(r.ready)
	return op, nil
}

func (c *continuationCaller) answer(ctx context.Context, id string, answer json.RawMessage, failed bool) error {
	p := c.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	slot, err := c.lookupLocked(id)
	if err != nil || slot.key == "" {
		return errContinuation
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	r := slot.round
	if failed {
		r.op.stopLocked(errContinuation)
		return nil
	}
	// Do not strand later callbacks with too little room for a result.
	// Reject before consuming the ID so a smaller answer can still arrive.
	remaining := 0
	for key, data := range r.answers {
		if key != slot.key && data == nil {
			remaining++
		}
	}
	if len(answer) == 0 || len(answer) > maxRoundBytes-r.size-remaining*callbackReserveBytes {
		return errContinuation
	}
	r.answers[slot.key] = bytes.Clone(answer)
	r.size += len(answer)
	delete(p.inputs, id)
	if remaining == 0 {
		close(r.ready)
	}
	return nil
}

func (r *inputRound) discardLocked() {
	p := r.op.owner.pool
	delete(p.inputs, r.state)
	for _, id := range r.callbacks {
		delete(p.inputs, id)
	}
	r.answers = nil
	r.op.pending = nil
}

// The operation owner consumes a completed round at most once. Cancellation
// and configuration withdrawal also fence answers queued before the wakeup.
func (r *inputRound) wait(ctx context.Context) (map[string]json.RawMessage, error) {
	op := r.op
	select {
	case <-ctx.Done():
	case <-op.ctx.Done():
	case <-r.ready:
	}
	p := op.owner.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	if !op.activeLocked() {
		return nil, context.Cause(op.ctx)
	}
	if op.pending != r {
		return nil, errContinuation
	}
	if err := ctx.Err(); err != nil {
		op.stopLocked(err)
		return nil, err
	}
	answers := r.answers
	r.discardLocked()
	return answers, nil
}
