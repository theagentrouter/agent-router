// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"mime"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

// Explicitly offer no callbacks. The SDK's deprecated zero-value Roots
// field would advertise a capability the adapter cannot answer.
const legacyClientProfile = `{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"agent-router","version":"1"}}`

func (a *sessionAccess) clientProfile() string {
	if a.callbacks != (callbackCapabilities{}) {
		return a.callbacks.profile(a.protocol)
	}
	if a.protocol == protocolVersion20250618 {
		return strings.Replace(legacyClientProfile, protocolVersion20251125, protocolVersion20250618, 1)
	}
	return legacyClientProfile
}

type legacySession struct {
	id, version, flags string
	// The latest possible allocation expiry, independent of the cutoff
	// for reuse. Zero means that no remote reservation is needed.
	remoteUntil time.Time
}

func (p *upstreamSessionPool) request(ctx context.Context, key *sessionKey, a *sessionAccess, session *legacySession, body []byte) (*http.Request, http.RoundTripper, error) {
	cleanup := a == nil
	method := http.MethodPost
	if cleanup {
		method = http.MethodDelete
	}
	var endpoint string
	var transport http.RoundTripper
	if p.bind != nil {
		endpoint, transport = p.bind(ctx, key.sessionTarget, cleanup)
	} else {
		endpoint, transport = p.boundSessionTransport(key, cleanup)
	}
	if transport == nil || endpoint == "" {
		return nil, nil, errSessionUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil || ctx.Err() != nil {
		return nil, nil, errSessionUnavailable
	}
	// Use a single bound RoundTrip, never a redirecting client or a
	// replayable request. These headers are the authorized forwarding set.
	req.GetBody = nil
	if !cleanup {
		// Match the partition's deterministic order even if callers provided
		// multiple spellings of the same HTTP field.
		for _, name := range slices.Sorted(maps.Keys(a.headers)) {
			lower := strings.ToLower(name)
			if strings.HasPrefix(lower, "mcp-") || strings.HasPrefix(lower, internalapi.EnvoyAIGatewayHeaderPrefix) {
				continue
			}
			switch lower {
			case "last-event-id", "idempotency-key", "x-idempotency-key", "host", "connection", "transfer-encoding", "content-length", "upgrade", "trailer", "te", "proxy-authorization", "proxy-connection", "keep-alive":
				continue
			}
			for _, v := range a.headers[name] {
				req.Header.Add(name, v)
			}
		}
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(internalapi.MCPRouteHeader, key.route)
	req.Header.Set(internalapi.MCPBackendHeader, key.backend)
	// The server can issue an ID and ping before it selects a version.
	if session.version != "" {
		req.Header.Set(protocolVersionHeader, session.version)
	}
	if session.id != "" {
		req.Header.Set(sessionIDHeader, session.id)
	}
	return req, transport, nil
}

func (p *upstreamSessionPool) handshakePost(ctx context.Context, key *sessionKey, a *sessionAccess, s *legacySession, msg jsonrpc.Message) (*http.Response, error) {
	body, err := jsonrpc.EncodeMessage(msg)
	if err != nil {
		return nil, errSessionHandshake
	}
	return p.sessionPost(ctx, key, a, s, body)
}

func (p *upstreamSessionPool) sessionPost(ctx context.Context, key *sessionKey, a *sessionAccess, s *legacySession, body []byte) (*http.Response, error) {
	req, rt, err := p.request(ctx, key, a, s, body)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	current := p.current(key)
	p.mu.Unlock()
	if !current || ctx.Err() != nil {
		return nil, errSessionStale
	}
	now := time.Now()
	if deadline, ok := ctx.Deadline(); ok && !now.Before(deadline) {
		return nil, context.DeadlineExceeded
	}
	if !a.valid(now) {
		return nil, errSessionDenied
	}
	resp, err := rt.RoundTrip(req)
	if errors.Is(err, errSessionUnavailable) {
		return nil, errSessionUnavailable
	}
	// A lost response may hide a new or refreshed session. Waiting for
	// the next event or resolving a binding cannot refresh it.
	s.remoteUntil = time.Now().Add(key.remoteTTL)
	if err != nil {
		return nil, errSessionHandshake
	}
	return resp, nil
}

func (p *upstreamSessionPool) initialize(ctx context.Context, key *sessionKey, a *sessionAccess) (legacySession, error) {
	var s legacySession
	id := mustJSONRPCRequestID()
	resp, err := p.handshakePost(ctx, key, a, &s, &jsonrpc.Request{Method: "initialize", Params: []byte(a.clientProfile()), ID: id})
	if err != nil {
		return s, err
	}
	if err = p.readLegacySession(ctx, resp, key, a, &s, id); err != nil {
		return s, err
	}
	msg := &jsonrpc.Request{Method: "notifications/initialized", Params: emptyJSONRPCMessage}
	err = p.postAccepted(ctx, key, a, &s, msg)
	if s.id == "" {
		// A valid initialize result without an ID confirms stateless operation.
		s.remoteUntil = time.Time{}
	}
	return s, err
}

// A client response (including a ping reply) and a notification both
// require an HTTP 202. They share the original deadline and binding.
func (p *upstreamSessionPool) postAccepted(ctx context.Context, key *sessionKey, a *sessionAccess, s *legacySession, msg jsonrpc.Message) error {
	ack, err := p.handshakePost(ctx, key, a, s, msg)
	if err != nil {
		return err
	}
	return checkSessionAck(ack)
}

func checkSessionAck(ack *http.Response) error {
	defer ack.Body.Close()
	switch ack.StatusCode {
	case http.StatusAccepted:
		return nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return errSessionDenied
	default:
		return errSessionHandshake
	}
}

func validLegacySessionID(id string) bool {
	if len(id) == 0 || len(id) > 1024 {
		return false
	}
	for _, c := range id {
		if c < 0x21 || c > 0x7e {
			return false
		}
	}
	return true
}

func (p *upstreamSessionPool) readLegacySession(ctx context.Context, resp *http.Response, key *sessionKey, a *sessionAccess, s *legacySession, id jsonrpc.ID) error {
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return errSessionDenied
	}
	if resp.StatusCode != http.StatusOK {
		return errSessionHandshake
	}
	if ids := resp.Header.Values(sessionIDHeader); len(ids) > 0 {
		if len(ids) != 1 || !validLegacySessionID(ids[0]) {
			return errSessionHandshake
		}
		s.id = strings.Clone(ids[0])
	}
	const maxBody = 256 << 10
	body := &io.LimitedReader{R: resp.Body, N: maxBody + 1}
	var msg jsonrpc.Message
	media, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	switch media {
	case "text/event-stream":
		var err error
		msg, err = readHandshakeSSE(body, func(ping jsonrpc.ID) error {
			return p.postAccepted(ctx, key, a, s, &jsonrpc.Response{ID: ping, Result: emptyJSONRPCMessage})
		})
		if err != nil {
			return err
		}
	case "application/json":
		raw, err := io.ReadAll(body)
		if err == nil {
			msg, _ = tryDecodeJSONRPCMessage(raw)
		}
	}
	r, ok := msg.(*jsonrpc.Response)
	if !ok || r == nil || body.N == 0 || r.ID != id || r.Error != nil {
		return errSessionHandshake
	}
	var result mcp.InitializeResult
	if json.Unmarshal(r.Result, &result) != nil || result.Capabilities == nil || result.ServerInfo == nil ||
		result.ServerInfo.Name == "" || result.ServerInfo.Version == "" {
		return errSessionHandshake
	}
	switch result.ProtocolVersion {
	case protocolVersion20251125:
		s.version = protocolVersion20251125
	case protocolVersion20250618:
		s.version = protocolVersion20250618
	default:
		return errSessionHandshake
	}
	if a.protocol != "" && a.protocol != s.version {
		return errSessionHandshake
	}
	s.flags = encodeCapabilityFlags(result.Capabilities)
	return nil
}

// An initialize response is one complete SSE event, possibly spanning
// several data fields. EOF does not dispatch a partial event. Read from
// the byte-limited body and stop at the response without waiting for EOF.
func readHandshakeSSE(body io.Reader, pong func(jsonrpc.ID) error) (jsonrpc.Message, error) {
	return readSessionSSE(body, false, func(req *jsonrpc.Request, _ []byte) error {
		if req.Method != "ping" {
			return errSessionHandshake
		}
		return pong(req.ID)
	})
}

// Handle requests before reusing the event buffer. Callbacks need the wire
// ID because the SDK rounds numeric IDs through float64.
func readSessionSSE(body io.Reader, includeNotifications bool, handle func(*jsonrpc.Request, []byte) error) (jsonrpc.Message, error) {
	const maxEvents = 64
	r := newSessionEvents(body)
	for range maxEvents {
		event, err := r.next(maxLegacyResponse)
		if err != nil {
			return nil, errSessionHandshake
		}
		if len(event) == 0 {
			continue
		}
		msg, ok := tryDecodeJSONRPCMessage(event)
		if !ok {
			return nil, errSessionHandshake
		}
		switch m := msg.(type) {
		case *jsonrpc.Response:
			return m, nil
		case *jsonrpc.Request:
			if !m.IsCall() && !includeNotifications {
				continue
			}
			if err := handle(m, event); err != nil {
				return nil, err
			}
		}
	}
	return nil, errSessionHandshake
}

// sessionEvents reads a single SSE frame at a time. Keep the CRLF state
// across calls: an isolated CR dispatches immediately, even on an idle GET.
// The returned bytes are valid only until the next call.
type sessionEvents struct {
	r              *bufio.Reader
	line, data     []byte
	first, afterCR bool
}

func newSessionEvents(body io.Reader) *sessionEvents {
	return &sessionEvents{r: bufio.NewReader(body), first: true}
}

func (r *sessionEvents) next(limit int) ([]byte, error) {
	r.data = r.data[:0]
	for {
		c, err := r.r.ReadByte()
		if err != nil {
			if err == io.EOF && (len(r.line) > 0 || len(r.data) > 0) {
				return nil, io.ErrUnexpectedEOF
			}
			return nil, err
		}
		if r.afterCR && c == '\n' {
			r.afterCR = false
			continue
		}
		limit--
		if limit < 0 {
			return nil, errSubscriptionEvent
		}
		r.afterCR = c == '\r'
		if !r.afterCR && c != '\n' {
			r.line = append(r.line, c)
			continue
		}
		line := r.line
		r.line = r.line[:0]
		if r.first {
			line = bytes.TrimPrefix(line, utf8BOM)
			r.first = false
		}
		if len(line) == 0 {
			return bytes.TrimSpace(r.data), nil
		}
		if field, ok := bytes.CutPrefix(line, sseDataPrefix); ok {
			r.data = append(r.data, bytes.TrimPrefix(field, []byte(" "))...)
			r.data = append(r.data, '\n')
		}
	}
}

// prepare commits the lease to one operation. The caller owns one RoundTrip
// and the response body, then invalidates on session loss and releases.
// Do not hand the request to an http.Client that may follow redirects.
func (l *upstreamLease) prepare(ctx context.Context, a *sessionAccess, body []byte) (*http.Request, http.RoundTripper, error) {
	return l.prepareOperation(ctx, a, body, false)
}

// Only a serial list cursor walk can continue a dispatched lease.
// Every page rechecks the original identity, generation, owner and expiry.
func (l *upstreamLease) prepareOperation(ctx context.Context, a *sessionAccess, body []byte, nextPage bool) (*http.Request, http.RoundTripper, error) {
	p, e := l.pool, l.entry
	key, err := p.partition(e.key.generation, a)
	if err != nil {
		return nil, nil, err
	}
	if key != e.key {
		return nil, nil, errSessionDenied
	}
	deadline := e.deadline
	if !a.expires.IsZero() && a.expires.Before(deadline) {
		deadline = a.expires
	}
	op, cancel := context.WithDeadline(ctx, deadline)
	req, rt, err := p.request(op, &key, a, &e.session, body)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if !p.current(&key) || e.owner != l || l.dispatched != nextPage || l.continuation != nil || e.retired || ctx.Err() != nil || !a.valid(now) || p.expired(e, now) {
		cancel()
		return nil, nil, errSessionStale
	}
	if l.finish != nil {
		l.finish()
	}
	stop := context.AfterFunc(p.work, cancel)
	l.finish = func() { stop(); cancel() }
	l.exchangeDone = op.Done()
	l.exchangeDeadline, _ = op.Deadline()
	l.dispatched = true
	return req, rt, nil
}

func (l *upstreamLease) capabilities() *mcp.ServerCapabilities {
	return decodeCapabilityFlags(l.entry.session.flags)
}

// A 405, ambiguous 404, timeout or missing cleanup identity must leave
// the allocation charged. Never borrow the next caller's credentials.
func (p *upstreamSessionPool) terminate(ctx context.Context, key *sessionKey, s *legacySession) (attempted, confirmed bool) {
	if ctx.Err() != nil {
		return false, false
	}
	req, rt, err := p.request(ctx, key, nil, s, nil)
	if err != nil || !time.Now().Before(s.remoteUntil) {
		return false, false
	}
	resp, err := rt.RoundTrip(req)
	if err != nil {
		// A proven local refusal cannot extend the existing reservation.
		return !errors.Is(err, errSessionUnavailable), false
	}
	defer resp.Body.Close()
	return true, resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNoContent
}
