// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"maps"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

// Preserve only the negotiated subset in the encrypted legacy session.
// Pre-callback sessions carry the original marker and stay single-round.
type callbackProfile struct {
	callbackCapabilities
	june bool
}

func clientCallbackProfile(raw []byte) callbackProfile {
	var init struct {
		Version string          `json:"protocolVersion"`
		Caps    json.RawMessage `json:"capabilities"`
	}
	if json.Unmarshal(raw, &init) != nil || (init.Version != protocolVersion20250618 && init.Version != protocolVersion20251125) {
		return callbackProfile{}
	}
	caps, err := parseCallbackCapabilities(init.Caps)
	if err != nil || caps == (callbackCapabilities{}) {
		return callbackProfile{}
	}
	return callbackProfile{caps, init.Version == protocolVersion20250618}
}

func (p callbackProfile) marker() string {
	if p.callbackCapabilities == (callbackCapabilities{}) {
		return modernBackendMarker
	}
	flags := "+"
	if p.roots {
		flags += "r"
	}
	if p.form {
		flags += "f"
	}
	if p.sampling {
		flags += "s"
	}
	if p.june {
		flags += "j"
	}
	return modernBackendMarker + flags
}

func decodeCallbackProfile(flags string) callbackProfile {
	return callbackProfile{callbackCapabilities{
		roots:    strings.Contains(flags, "r"),
		form:     strings.Contains(flags, "f"),
		sampling: strings.Contains(flags, "s"),
	}, strings.Contains(flags, "j")}
}

func prepareCallbackWriter(w http.ResponseWriter, req *jsonrpc.Request, body []byte) (http.ResponseWriter, error) {
	switch req.Method {
	case "tools/call", "prompts/get", "resources/read":
		var wire continuationEnvelope
		if json.Unmarshal(body, &wire) == nil && wire.Method == req.Method {
			if call, err := wire.fingerprint(); err == nil {
				return &callbackWriter{ResponseWriter: w, id: bytes.Clone(wire.ID), call: call}, nil
			}
		}
		// SDK ID coercion must not let an unrepresentable ID bypass an
		// existing reservation and dispatch the same call a second time.
		return w, errContinuation
	}
	return w, nil
}

func acceptsCallbacks(headers http.Header) bool {
	for _, line := range headers.Values("Accept") {
		for part := range strings.SplitSeq(line, ",") {
			media, params, err := mime.ParseMediaType(part)
			if err != nil || media != "text/event-stream" {
				continue
			}
			if q, ok := params["q"]; ok {
				weight, err := strconv.ParseFloat(q, 64)
				return err == nil && weight > 0 && weight <= 1
			}
			return true
		}
	}
	return false
}

// Only keep the method's policy inputs while its original POST is live.
// Callback POSTs have their own headers, HTTP path and verified claims.
type callbackPolicy struct {
	method, tool string
	params       map[string]any
}

func (m *mcpRequestContext) translatedBackendAccess(s *session, name string) (*sessionAccess, error) {
	backend, err := m.getBackendForRoute(s.route, name)
	if err != nil {
		return nil, err
	}
	cfg := m.routes[s.route]
	if cfg.backendSelector != nil {
		allowed, _ := m.authorizeRequest(cfg.backendSelector, &authorizationRequest{Headers: m.requestHeaders, Backend: backend.Name})
		if !allowed {
			return nil, errContinuation
		}
	}
	return m.translationAccess(sessionTarget{route: s.route, backend: backend.Name}, backend)
}

func (m *mcpRequestContext) callbackCaller(s *session, backend filterapi.MCPBackend) (*continuationCaller, error) {
	a, err := m.translatedBackendAccess(s, backend.Name)
	if err != nil {
		return nil, err
	}
	return m.continuationCaller(a, string(s.id))
}

// Hold the legacy ID across catalog lookup, callbacks and the final write.
// A second POST with a different Accept header or missing claims must not
// bypass this reservation by falling back to the single-round path.
type legacyCallID struct {
	session, id [sha256.Size]byte
}

func (p *upstreamSessionPool) reserveLegacyCall(session secureClientToGatewaySessionID, call continuationCall) (func(), error) {
	return p.reserveLegacyID(legacyCallID{sha256.Sum256([]byte(session)), call.id}, nil)
}

func (p *upstreamSessionPool) reserveLegacyID(key legacyCallID, pending *pendingListen) (func(), error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.legacyCalls[key]; ok || len(p.legacyCalls) >= maxContinuations {
		return nil, errContinuation
	}
	if p.legacyCalls == nil {
		p.legacyCalls = make(map[legacyCallID]*pendingListen)
	}
	p.legacyCalls[key] = pending
	return func() {
		p.mu.Lock()
		delete(p.legacyCalls, key)
		p.mu.Unlock()
	}, nil
}

// DELETE cancels all live calls for the authenticated session. A cancelled
// notification targets just one original, typed JSON-RPC request ID.
func (m *mcpRequestContext) cancelCallbacks(s *session, id []byte) {
	p := m.sessions
	sessionID, callID := sha256.Sum256([]byte(s.id)), sha256.Sum256(id)
	p.mu.Lock()
	var matches []*continuation
	for op := range p.operations {
		if op.owner.clientSession == sessionID && (id == nil || op.call.id == callID) {
			matches = append(matches, op)
		}
	}
	p.mu.Unlock()
	for _, op := range matches {
		backend, err := m.getBackendForRoute(s.route, op.owner.key.backend)
		if err != nil {
			continue
		}
		if caller, err := m.callbackCaller(s, backend); err == nil && caller.key == op.owner.key {
			op.finish(context.Canceled)
		}
	}
}

func (m *mcpRequestContext) acceptCallback(ctx context.Context, s *session, msg *jsonrpc.Response, body []byte) bool {
	id, ok := msg.ID.Raw().(string)
	p := m.sessions
	if !ok || p == nil || len(body) > maxRoundBytes+1024 {
		return false
	}
	p.mu.Lock()
	slot, ok := p.inputs[id]
	p.mu.Unlock()
	if !ok || slot.check == nil {
		return false
	}
	owner := slot.round.op.owner
	if owner.key.route != s.route || owner.clientSession != sha256.Sum256([]byte(s.id)) || owner.policy == nil ||
		s.getCompositeSessionEntry(owner.key.backend) == nil {
		return false
	}
	backend, err := m.getBackendForRoute(s.route, owner.key.backend)
	if err != nil {
		return false
	}
	caller, err := m.callbackCaller(s, backend)
	if err != nil || caller.key != owner.key {
		return false
	}
	if auth := m.routes[s.route].authorization; auth != nil {
		req := m.newMethodAuthorizationRequest(owner.policy.method, backend.Name, nil)
		req.Tool, req.clientParams = owner.policy.tool, owner.policy.params
		if allowed, _ := m.authorizeRequest(auth, req); !allowed {
			return false
		}
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil || (fields["result"] == nil) == (fields["error"] == nil) {
		return false
	}
	if msg.Error != nil {
		var rpc struct {
			Code    *int64  `json:"code"`
			Message *string `json:"message"`
		}
		if json.Unmarshal(fields["error"], &rpc) != nil || rpc.Code == nil || rpc.Message == nil {
			return false
		}
		return caller.answer(ctx, id, nil, true) == nil
	}
	var result map[string]json.RawMessage
	if len(msg.Result) > maxRoundBytes || json.Unmarshal(msg.Result, &result) != nil || result == nil {
		return false
	}
	// SDKs select an input response type by its discriminating field.
	// Never allow an answer to be interpreted as another callback type.
	kinds := 0
	for _, key := range []string{"roots", "role", "action"} {
		if result[key] != nil {
			kinds++
		}
	}
	if kinds != 1 {
		return false
	}
	delete(result, "_meta")
	answer, err := json.Marshal(result)
	return err == nil && slot.check(answer) && caller.answer(ctx, id, answer, false) == nil
}

// Keep the initial HTTP request open. Only an explicit input_required with
// a complete, validated set of answers permits another upstream dispatch.
func (m *mcpRequestContext) runModernCallbacks(ctx context.Context, w *callbackWriter, s *session, backend filterapi.MCPBackend, req *jsonrpc.Request, op *continuation, profile callbackProfile) (json.RawMessage, error) {
	var err error
	var params map[string]json.RawMessage
	if json.Unmarshal(req.Params, &params) != nil {
		return nil, errContinuation
	}
	for {
		req.ID = mustJSONRPCRequestID()
		if err = op.checkDispatch(ctx); err != nil {
			return nil, err
		}
		result, sendErr := m.sendModernRequest(ctx, req, s.route, backend)
		// The original parameters are already held in params. Drop the
		// re-encoded retry and the previous round before waiting again.
		req.Params = nil
		delete(params, "inputResponses")
		delete(params, "requestState")
		if err = op.checkDispatch(ctx); err != nil {
			return nil, err
		}
		if sendErr != nil {
			return nil, sendErr
		}
		var round modernRound
		if json.Unmarshal(result, &round) != nil {
			return nil, errContinuation
		}
		if round.Kind != "input_required" {
			return result, nil
		}
		// Raw messages alias the whole backing buffer. Bound the entire
		// intermediate result (including metadata), then detach the fields
		// that survive the wait from the upstream JSON-RPC envelope.
		if len(result) > maxRoundBytes || !round.valid() {
			return nil, errContinuation
		}
		round = modernRound{State: bytes.Clone(round.State), Requests: bytes.Clone(round.Requests)}
		answers, roundErr := round.collect(ctx, op, w, s, profile)
		if roundErr != nil {
			return nil, roundErr
		}
		if m.routes[s.route].autoTranslation {
			// The backend may have changed era while the caller was
			// answering. Probe only this revision, without any answers.
			if err = op.checkDispatch(ctx); err != nil {
				return nil, err
			}
			discovered, probeErr := m.probeBackend(ctx, s.route, backend, protocolVersion20260728)
			if probeErr != nil || !supportsTranslatedMethod(discovered.Capabilities, req.Method) {
				m.discovery.invalidate(s.route, backend.Name)
				return nil, errContinuation
			}
		}
		if round.State != nil {
			params["requestState"] = round.State
		}
		params["inputResponses"], err = json.Marshal(answers)
		if err != nil {
			return nil, err
		}
		req.Params, err = json.Marshal(params)
		if err != nil {
			return nil, err
		}
	}
}

func (op *continuation) checkDispatch(ctx context.Context) error {
	p := op.owner.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	if !op.activeLocked() {
		return errContinuation
	}
	return ctx.Err()
}

type modernRound struct {
	Kind       string          `json:"resultType"`
	State      json.RawMessage `json:"requestState"`
	Requests   json.RawMessage `json:"inputRequests"`
	Content    json.RawMessage `json:"content"`
	Contents   json.RawMessage `json:"contents"`
	Messages   json.RawMessage `json:"messages"`
	Structured json.RawMessage `json:"structuredContent"`
	IsError    json.RawMessage `json:"isError"`
}

// Some SDKs emit null or an empty content array on an intermediate
// response. Never replay a call that also returned a terminal payload.
func (r *modernRound) valid() bool {
	if r.State != nil && (len(r.State) == 0 || r.State[0] != '"') {
		return false
	}
	if r.Structured != nil && string(r.Structured) != "null" || r.IsError != nil && string(r.IsError) != "false" {
		return false
	}
	for _, raw := range []json.RawMessage{r.Content, r.Contents, r.Messages} {
		if raw != nil {
			var empty []json.RawMessage
			if json.Unmarshal(raw, &empty) != nil || len(empty) != 0 {
				return false
			}
		}
	}
	return true
}

type modernQuestion struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

func (r *modernRound) collect(ctx context.Context, op *continuation, w *callbackWriter, s *session, profile callbackProfile) (map[string]json.RawMessage, error) {
	var requests map[string]modernQuestion
	if json.Unmarshal(r.Requests, &requests) != nil || len(requests) == 0 || len(requests) > maxRoundInputs {
		return nil, errContinuation
	}
	keys := slices.Sorted(maps.Keys(requests))
	checks := make(map[string]func(json.RawMessage) bool, len(keys))
	for _, key := range keys {
		q := requests[key]
		params, check, err := profile.question(q.Method, q.Params)
		if err != nil {
			return nil, err
		}
		if q.Method == "elicitation/create" && profile.june {
			var form map[string]json.RawMessage
			if err = json.Unmarshal(params, &form); err != nil {
				return nil, err
			}
			delete(form, "mode")
			if params, err = json.Marshal(form); err != nil {
				return nil, err
			}
		}
		q.Params = params
		requests[key], checks[key] = q, check
	}
	round, err := op.registerRound(keys, nil, checks)
	if err != nil {
		return nil, err
	}
	// Commit to SSE only after validating the entire round. All subsequent
	// results and errors must use the original stream and legacy request ID.
	stream, started := w.ResponseWriter.(*callbackStream)
	if !started {
		stream = &callbackStream{writer: w.ResponseWriter, deadline: op.deadline}
		header := stream.writer.Header()
		header.Set("Content-Type", "text/event-stream")
		header.Set("Cache-Control", "no-store")
		header.Set(sessionIDHeader, string(s.id))
		w.ResponseWriter = stream
	}
	for _, key := range keys {
		q := requests[key]
		event, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": round.callbacks[key], "method": q.Method, "params": q.Params})
		if err != nil {
			return nil, err
		}
		if err = op.checkDispatch(ctx); err != nil {
			return nil, err
		}
		if _, err = stream.Write(event); err != nil {
			return nil, err
		}
	}
	return round.wait(ctx)
}

// Existing translated result and error writers emit one JSON object per
// Write. Once streaming, ignore their JSON-only HTTP headers.
type callbackStream struct {
	writer   http.ResponseWriter
	deadline time.Time
}

func (*callbackStream) Header() http.Header { return make(http.Header) }
func (*callbackStream) WriteHeader(int)     {}
func (s *callbackStream) Write(payload []byte) (int, error) {
	controller := http.NewResponseController(s.writer)
	deadline := time.Now().Add(5 * time.Second)
	if s.deadline.Before(deadline) && time.Now().Before(s.deadline) {
		deadline = s.deadline
	}
	_ = controller.SetWriteDeadline(deadline)
	defer func() { _ = controller.SetWriteDeadline(time.Time{}) }()
	frame := []byte("event: message\ndata: ")
	// Raw JSON values may contain CR and LF between tokens. Neither may
	// terminate an SSE data line or inject an event.
	if bytes.ContainsAny(payload, "\r\n") {
		payload = bytes.Clone(payload)
		for i, c := range payload {
			if c == '\r' || c == '\n' {
				payload[i] = ' '
			}
		}
	}
	frame = append(frame, payload...)
	frame = append(frame, '\n', '\n')
	if _, err := s.writer.Write(frame); err != nil {
		return 0, err
	}
	return len(payload), controller.Flush()
}
