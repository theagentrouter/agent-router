// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

// Only offer capabilities that this particular caller can fulfill. The
// exact profile is part of the pool key. Never enable subscriptions, URL
// elicitation, context sharing or sampling tools through this adapter.
type callbackCapabilities struct{ roots, form, sampling bool }

func (c callbackCapabilities) fields(version string) string {
	var fields []string
	if c.roots {
		fields = append(fields, `"roots":{}`)
	}
	if c.form {
		form := `"elicitation":{"form":{}}`
		if version == protocolVersion20250618 {
			form = `"elicitation":{}`
		}
		fields = append(fields, form)
	}
	if c.sampling {
		fields = append(fields, `"sampling":{}`)
	}
	return "{" + strings.Join(fields, ",") + "}"
}

func (c callbackCapabilities) profile(version string) string {
	base := legacyClientProfile
	if version == protocolVersion20250618 {
		base = strings.Replace(base, protocolVersion20251125, version, 1)
	}
	return strings.Replace(base, `"capabilities":{}`, `"capabilities":`+c.fields(version), 1)
}

// Carry the exact request ID through existing error writers as well as
// success responses. SDK-decoded int64 IDs can already be rounded.
type callbackWriter struct {
	http.ResponseWriter
	id   json.RawMessage
	call continuationCall
}

func responseID(w http.ResponseWriter, id jsonrpc.ID) any {
	if cw, ok := w.(*callbackWriter); ok {
		return cw.id
	}
	return id.Raw()
}

func parseCallbackCapabilities(raw json.RawMessage) (callbackCapabilities, error) {
	var caps struct {
		Roots       *mcp.RootCapabilities        `json:"roots"`
		Elicitation *mcp.ElicitationCapabilities `json:"elicitation"`
		Sampling    *mcp.SamplingCapabilities    `json:"sampling"`
	}
	if json.Unmarshal(raw, &caps) != nil {
		return callbackCapabilities{}, errContinuation
	}
	return callbackCapabilities{
		roots:    caps.Roots != nil,
		form:     caps.Elicitation != nil && (caps.Elicitation.Form != nil || caps.Elicitation.URL == nil),
		sampling: caps.Sampling != nil,
	}, nil
}

// A retry can outlive its route or arrive at a different replica. Reserve
// a namespace so a gateway-issued input response can never be forwarded
// as a native modern operation, even when its registry entry has expired.
const translationStatePrefix = "agent-router:mcp:callback:v1:"

func hasTranslationState(params []byte) bool {
	if !bytes.Contains(params, []byte(translationStatePrefix)) && !bytes.Contains(params, []byte(`\u`)) {
		return false
	}
	var fields struct {
		State string `json:"requestState"`
	}
	return json.Unmarshal(params, &fields) == nil && strings.HasPrefix(fields.State, translationStatePrefix)
}

type callbackRequest struct {
	call    continuationCall
	caps    callbackCapabilities
	state   string
	answers map[string]json.RawMessage
}

// Capture the ID before protocol validation, which can itself produce an
// error. Subscriptions also need the exact ID on every notification.
func (m *mcpRequestContext) translatedEnvelope(r *http.Request, msg jsonrpc.Message, body []byte) *continuationEnvelope {
	req, ok := msg.(*jsonrpc.Request)
	if !ok || !req.IsCall() || r.Header.Get(mcpProtocolVersionHeader) != protocolVersion20260728 || m.mcpProxyConfig == nil {
		return nil
	}
	route := m.routes[r.Header.Get(internalapi.MCPRouteHeader)]
	switch req.Method {
	case "tools/call", "resources/read", "prompts/get":
		// Even a withdrawn binding or disabled route must echo the exact
		// ID when rejecting a gateway-issued retry.
		if (route == nil || !route.legacyCallbacks || route.legacyTargets == nil) && !hasTranslationState(req.Params) {
			return nil
		}
	case "subscriptions/listen":
		// Capture before Auto resolves the direction. Withdrawal can
		// remove every binding while the client is still reconnecting.
		if route == nil || (!route.legacyListen && !route.autoTranslation) {
			return nil
		}
	default:
		return nil
	}
	var wire continuationEnvelope
	if json.Unmarshal(body, &wire) != nil {
		return &continuationEnvelope{}
	}
	return &wire
}

// Only the retry envelope is local to the gateway. Reauthorize the
// original operation through the existing modern handler on every POST.
func (wire *continuationEnvelope) callbackRequest(req *jsonrpc.Request) (*callbackRequest, error) {
	call, err := wire.fingerprint()
	if err != nil || wire.Method != req.Method {
		return nil, errContinuation
	}
	meta, err := parseModernMeta(json.RawMessage(req.Params))
	if err != nil {
		return nil, errContinuation
	}
	caps, err := parseCallbackCapabilities(meta.ClientCapabilities)
	if err != nil {
		return nil, err
	}
	c := &callbackRequest{call: call, caps: caps}
	state, answers := wire.Params["requestState"], wire.Params["inputResponses"]
	if state == nil && answers == nil {
		if c.caps == (callbackCapabilities{}) {
			return nil, nil
		}
		return c, nil
	}
	if json.Unmarshal(state, &c.state) != nil || !strings.HasPrefix(c.state, translationStatePrefix) || len(c.state) > 256 ||
		json.Unmarshal(answers, &c.answers) != nil || len(c.answers) != 1 {
		return nil, errContinuation
	}
	delete(wire.Params, "requestState")
	delete(wire.Params, "inputResponses")
	req.Params, err = json.Marshal(wire.Params)
	return c, err
}

type callbackReply struct {
	result json.RawMessage
	err    error
	more   bool
}

func (m *mcpRequestContext) handleCallbackCall(ctx context.Context, w http.ResponseWriter, req *jsonrpc.Request, backend filterapi.MCPBackend, target mcp.Params, result handlerResult, a *sessionAccess, params map[string]json.RawMessage) (handlerResult, error) {
	c := m.callback
	a.callbacks = c.caps
	upgraded := m.auto != nil && m.auto.modern
	if upgraded {
		// Modern discovery no longer supplies the original version
		// constraint. Recover just that field for the caller key. The
		// binding, claims and forwarded headers come from this request.
		p := m.sessions
		p.mu.Lock()
		if slot, ok := p.inputs[c.state]; ok {
			a.protocol = slot.round.op.owner.legacyProtocol
		}
		p.mu.Unlock()
	}
	caller, err := m.continuationCaller(a, "")
	var op *continuation
	if err == nil {
		if c.state != "" {
			op, err = c.resume(ctx, caller, upgraded)
		} else {
			op, err = m.startCallbackCall(ctx, caller, c.call, a, req.Method, params)
		}
	} else {
		err = errContinuation
	}
	if err == nil {
		w.Header().Set("Cache-Control", "no-store")
		reply := op.awaitCallback(ctx)
		err = reply.err
		if err == nil {
			encoded, encodeErr := encodeJSONRPCResultWithID(responseID(w, req.ID), ensureResultType(reply.result))
			if encodeErr != nil {
				op.finish(encodeErr)
				return result, encodeErr
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			if _, err = w.Write(encoded); err != nil {
				op.finish(err)
				return result, err
			}
			if reply.more {
				return result, nil
			}
			return m.finishModernCallResult(req, backend, result, reply.result)
		}
	}
	switch {
	case errors.Is(err, errContinuation):
		onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, "invalid or expired MCP continuation", req.ID)
		return result, err
	case errors.Is(err, errLegacyUnsupported):
		onRequestError(w, http.StatusNotFound, errCodeMethodNotFound, "method unavailable", req.ID)
		return result, err
	case errors.Is(err, errSessionOverload), errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return rejectLegacySession(w, req.ID, err)
	}
	var rpcErr *backendJSONRPCError
	if read, ok := target.(*mcp.ReadResourceParams); ok && errors.As(err, &rpcErr) {
		rpcErr.raw = modernReadError(rpcErr.raw, read.URI, backend.Name)
	}
	return m.writeModernCallError(w, req, backend, result, err)
}

func (c *callbackRequest) resume(ctx context.Context, caller *continuationCaller, upgraded bool) (*continuation, error) {
	// A malformed response must not burn a valid state. The existing resume
	// path rechecks ownership, cancellation and single use after validation.
	p := caller.pool
	p.mu.Lock()
	slot, err := caller.lookupLocked(c.state)
	p.mu.Unlock()
	if err != nil || slot.key != "" || slot.round.checkAnswer == nil {
		return nil, errContinuation
	}
	answer := c.answers[callbackKey]
	if len(answer) == 0 || len(answer) > maxRoundBytes || !slot.round.checkAnswer(answer) {
		return nil, errContinuation
	}
	return caller.resolveRetry(ctx, c, upgraded)
}

func (m *mcpRequestContext) startCallbackCall(ctx context.Context, caller *continuationCaller, call continuationCall, a *sessionAccess, method string, params map[string]json.RawMessage) (*continuation, error) {
	l, err := m.acquireLegacySession(ctx, a)
	if err != nil {
		return nil, err
	}
	if !supportsTranslatedMethod(l.capabilities(), method) {
		l.release()
		return nil, errLegacyUnsupported
	}
	raw, err := json.Marshal(params)
	if err != nil {
		l.release()
		return nil, errLegacyOperation
	}
	msg := &jsonrpc.Request{ID: mustJSONRPCRequestID(), Method: method, Params: raw}
	body, err := jsonrpc.EncodeMessage(msg)
	if err != nil {
		l.release()
		return nil, errLegacyOperation
	}
	// Only the method and ID are needed to match the final response.
	// Do not pin a second copy of the arguments while waiting for input.
	msg.Params = nil
	// The client POST ends after input_required. Keep only the pool lifetime
	// and the authorized snapshot, never the incoming request context.
	r, rt, err := l.prepare(l.pool.work, a, body)
	if err != nil {
		l.release()
		return nil, err
	}
	op, err := caller.begin(call, l)
	if err != nil {
		l.release()
		return nil, err
	}
	op.replies = make(chan callbackReply)
	if err = ctx.Err(); err != nil {
		op.finish(err)
		l.release()
		return nil, err
	}
	go op.runCallbacks(r, rt, a, msg)
	return op, nil
}

// Exactly one handler is waiting for the next result. The unbuffered handoff
// means a terminal response cannot get ahead of the retry that supplied input.
func (op *continuation) awaitCallback(ctx context.Context) callbackReply {
	var reply callbackReply
	select {
	case reply = <-op.replies:
	case <-op.ctx.Done():
	case <-ctx.Done():
	}
	p := op.owner.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	if !op.activeLocked() {
		return callbackReply{err: context.Cause(op.ctx)}
	}
	if err := ctx.Err(); err != nil {
		op.stopLocked(err)
		return callbackReply{err: err}
	}
	if !reply.more {
		if retireAfterExchange(reply.err) {
			op.stopLocked(reply.err)
		} else {
			op.stopLocked(nil)
		}
	}
	return reply
}

func (op *continuation) runCallbacks(r *http.Request, rt http.RoundTripper, a *sessionAccess, msg *jsonrpc.Request) {
	l := op.lease
	defer l.release()
	budget := int64(maxLegacyResponse)
	exchange := legacyCallbackStream{op: op, access: a, seen: make(map[string]bool)}
	reply, err := l.runLegacyExchange(r, rt, a, msg, &budget, exchange.handle)
	if exchange.questions != nil {
		close(exchange.questions)
		// A broken stream cannot complete a pending round. Cancel its
		// worker and join it before releasing the exclusive lease.
		if retireAfterExchange(err) {
			op.finish(err)
		}
		<-exchange.done
	}
	if err == nil {
		reply, err = modernizeLegacyResult(msg.Method, reply, a.target.backend)
	}
	select {
	case op.replies <- callbackReply{result: reply, err: err}:
		// awaitCallback classifies the result and commits it under the lock.
		<-op.ctx.Done()
	case <-op.ctx.Done():
	}
}

// Each SSE event yields at most one question. Keep the typed legacy ID
// private and use a fresh opaque requestState even for repeated methods.
const callbackKey = "input"

type legacyCallbackStream struct {
	op        *continuation
	access    *sessionAccess
	seen      map[string]bool
	questions chan legacyQuestion
	done      chan struct{}
	count     int
}

type legacyQuestion struct {
	id     json.RawMessage
	method string
	params json.RawMessage
	check  func(json.RawMessage) bool
}

func (s *legacyCallbackStream) handle(req *jsonrpc.Request, event []byte) error {
	var wire struct {
		ID     json.RawMessage `json:"id"`
		Params json.RawMessage `json:"params"`
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	// The SSE parser reuses its data buffer after handle returns.
	if len(event) > maxRoundBytes {
		return errLegacyOperation
	}
	if json.Unmarshal(bytes.Clone(event), &wire) != nil || wire.Result != nil || wire.Error != nil {
		return errLegacyOperation
	}
	id, err := exactRPCID(wire.ID)
	if err != nil || s.seen[string(id)] {
		return errLegacyOperation
	}
	s.seen[string(id)] = true
	if req.Method == "ping" {
		return s.post(wire.ID, json.RawMessage(emptyJSONRPCMessage))
	}
	if s.count >= maxContinuationRounds {
		return errLegacyOperation
	}
	params, check, err := s.access.callbacks.question(req.Method, wire.Params)
	if err != nil {
		return err
	}
	if s.questions == nil {
		s.questions = make(chan legacyQuestion, maxContinuationRounds)
		s.done = make(chan struct{})
		go s.answerQuestions()
	}
	// No more than maxContinuationRounds can enter this queue in total.
	// Keep reading pings and EOF while the client considers a question.
	s.count++
	s.questions <- legacyQuestion{id: wire.ID, method: req.Method, params: params, check: check}
	return nil
}

func (s *legacyCallbackStream) answerQuestions() {
	defer close(s.done)
	for q := range s.questions {
		if err := s.ask(q); err != nil {
			s.op.finish(errLegacyOperation)
			return
		}
	}
}

func (s *legacyCallbackStream) ask(q legacyQuestion) error {
	op := s.op
	round, err := op.askChecked([]string{callbackKey}, q.check)
	if err != nil {
		return err
	}
	result, err := json.Marshal(map[string]any{
		"resultType": "input_required", "requestState": round.state,
		"inputRequests": map[string]any{callbackKey: map[string]any{"method": q.method, "params": q.params}},
	})
	if err != nil {
		return errLegacyOperation
	}
	select {
	case op.replies <- callbackReply{result: result, more: true}:
	case <-op.ctx.Done():
		return context.Cause(op.ctx)
	}
	answers, err := round.wait(op.ctx)
	if err != nil {
		return err
	}
	return s.post(q.id, answers[callbackKey])
}

func (s *legacyCallbackStream) post(id, answer json.RawMessage) error {
	op := s.op
	raw, err := encodeJSONRPCResultWithID(id, answer)
	if err != nil {
		return errLegacyOperation
	}
	l := op.lease
	session := l.entry.session
	ack, err := l.pool.sessionPost(op.ctx, &l.entry.key, s.access, &session, raw)
	if err != nil {
		return err
	}
	return checkSessionAck(ack)
}
