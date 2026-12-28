// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

const (
	discoveryAuto       = "auto"
	maxDiscoveryEntries = 256
	maxDiscoveryProbes  = 32
	maxDiscoveryWaiters = 64
	maxCachedDiscovery  = 64 << 10
	maxDiscoveryTTL     = time.Minute
	maxDiscoveryBody    = 1 << 20
)

var (
	errDiscoveryFailed = errors.New("backend discovery failed")
	errDiscoveryModern = errors.New("modern backend rejected discovery")
)

// One cache per accepted configuration, shared by its request snapshots.
// A late response from a previous configuration cannot populate the new one.
type discoveryCache struct {
	mu        sync.Mutex
	protocols map[string]map[string]string // Immutable after configuration load.
	secret    [32]byte
	entries   map[discoveryKey]*discoveryEntry
	// Active and queued probes are both bounded, including private
	// retries and invalidated probes that are still winding down.
	admitted chan struct{}
	active   chan struct{}
}

type discoveryKey struct {
	route, backend string
	partition      [sha256.Size]byte
}

type discoveryEntry struct {
	// Non-nil while probing. Only the probing goroutine closes this channel.
	ready   chan struct{}
	waiters int
	raw     []byte
	expires time.Time
}

func newDiscoveryCache() *discoveryCache {
	c := &discoveryCache{
		entries: make(map[discoveryKey]*discoveryEntry), protocols: make(map[string]map[string]string),
		admitted: make(chan struct{}, maxDiscoveryEntries), active: make(chan struct{}, maxDiscoveryProbes),
	}
	rand.Read(c.secret[:])
	return c
}

func (c *discoveryCache) protocol(route, backend string) string {
	if c == nil {
		return ""
	}
	return c.protocols[route][backend]
}

// Include path, effective forwarding and log-header mappings. Exclude the
// gateway-generated request ID, which is different for every probe. Retain
// neither the caller's headers nor a reusable credential fingerprint.
func (c *discoveryCache) key(route, backend string, req *http.Request) discoveryKey {
	k := discoveryKey{route: route, backend: backend}
	h := hmac.New(sha256.New, c.secret[:])
	field := func(s string) {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(s)))
		h.Write(n[:])
		h.Write([]byte(s))
	}
	field(req.URL.String())
	for _, name := range slices.Sorted(maps.Keys(req.Header)) {
		if strings.EqualFold(name, internalapi.MCPMetadataHeaderRequestID) {
			continue
		}
		for _, value := range req.Header[name] {
			field(name)
			field(value)
		}
	}
	h.Sum(k.partition[:0])
	return k
}

// An inconclusive probe, including a legacy-shaped rejection, is never a
// reusable success. Only the caller's live probe can suggest a handshake.
func (m *mcpRequestContext) probeBackend(ctx context.Context, route string, backend filterapi.MCPBackend, protocol string) (*mcp.DiscoverResult, error) {
	rpc := &jsonrpc.Request{ID: mustJSONRPCRequestID(), Method: "server/discover", Params: discoverParams()}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := m.newModernBackendRequest(ctx, rpc, route, backend)
	if err != nil {
		return nil, errDiscoveryFailed
	}
	// Never forward a downstream session or resume an event stream.
	req.Header.Del(sessionIDHeader)
	req.Header.Del(lastEventIDHeader)
	req.Header.Del(mcpNameHeader)
	for name := range req.Header {
		if strings.HasPrefix(http.CanonicalHeaderKey(name), mcpParamHeaderPrefix) {
			delete(req.Header, name)
		}
	}
	setMCPMetadataHeader(req, internalapi.MCPMetadataHeaderRequestID, fmt.Sprint(rpc.ID.Raw()))
	req.GetBody = nil
	load := func() (*mcp.DiscoverResult, bool, error) {
		if cfg := m.routes[route]; cfg != nil && cfg.autoTranslation && !m.autoRouteCurrent(route) {
			return nil, false, errSessionStale
		}
		return fetchDiscovery(m.client, req, rpc, protocol)
	}
	c := m.discovery
	if c == nil || m.client.Jar != nil {
		return nil, errDiscoveryFailed
	}
	// Reconfirm the protocol before a new Auto stream or a callback
	// answer, including the revision-specific target of a legacy client.
	cfg := m.routes[route]
	fresh := m.freshDiscovery || (m.callbackRoute != "" && cfg != nil && cfg.autoTranslation)
	return c.probe(ctx, c.key(route, backend.Name, req), fresh, load)
}

func (c *discoveryCache) probe(ctx context.Context, key discoveryKey, fresh bool, load discoveryLoader) (*mcp.DiscoverResult, error) {
	if fresh {
		result, _, _, probeErr := c.runProbe(ctx, load)
		if errors.Is(probeErr, errBackendNotModern) || errors.Is(probeErr, errDiscoveryModern) {
			// Only modern successes are cached. Forget both the bound
			// and native observations when live discovery contradicts them.
			c.invalidate(key.route, key.backend)
		}
		return result, probeErr
	}
	return c.lookup(ctx, key, load)
}

type discoveryLoader func() (*mcp.DiscoverResult, bool, error)

func (c *discoveryCache) lookup(ctx context.Context, key discoveryKey, load discoveryLoader) (*mcp.DiscoverResult, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		c.mu.Lock()
		entry := c.entries[key]
		if entry != nil {
			if done := entry.ready; done != nil {
				if entry.waiters >= maxDiscoveryWaiters {
					c.mu.Unlock()
					return nil, errDiscoveryFailed
				}
				entry.waiters++
				c.mu.Unlock()
				select {
				case <-ctx.Done():
				case <-done:
				}
				c.mu.Lock()
				entry.waiters--
				if err := ctx.Err(); err != nil {
					c.mu.Unlock()
					return nil, err
				}
				if entry.raw != nil {
					c.mu.Unlock()
					continue
				}
				// Never share private results or errors. After a non-cacheable
				// probe, give waiters independent bounded requests instead of
				// serializing the whole queue behind one request at a time.
				c.mu.Unlock()
				result, _, _, err := c.runProbe(ctx, load)
				return result, err
			}
			if time.Now().Before(entry.expires) {
				c.mu.Unlock()
				var result mcp.DiscoverResult
				if json.Unmarshal(entry.raw, &result) != nil {
					return nil, errDiscoveryFailed
				}
				remaining := time.Until(entry.expires)
				if remaining <= 0 {
					continue
				}
				result.TTLMs = int(remaining.Milliseconds())
				return &result, nil
			}
			delete(c.entries, key)
		}
		if len(c.entries) >= maxDiscoveryEntries && !c.evict() {
			c.mu.Unlock()
			return nil, errDiscoveryFailed
		}
		entry = &discoveryEntry{ready: make(chan struct{})}
		c.entries[key] = entry
		c.mu.Unlock()
		return c.populate(ctx, key, entry, load)
	}
}

// Queue distinct misses outside the mutex, after registering their shared
// entry. The caller's deadline covers waiting and the HTTP exchange.
func (c *discoveryCache) runProbe(ctx context.Context, load discoveryLoader) (*mcp.DiscoverResult, bool, time.Time, error) {
	select {
	case c.admitted <- struct{}{}:
		defer func() { <-c.admitted }()
	default:
		return nil, false, time.Time{}, errDiscoveryFailed
	}
	select {
	case c.active <- struct{}{}:
		defer func() { <-c.active }()
	case <-ctx.Done():
		return nil, false, time.Time{}, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return nil, false, time.Time{}, err
	}
	start := time.Now()
	result, share, err := load()
	return result, share, start, err
}

// Called under mu, only at capacity. Never evict a running probe.
func (c *discoveryCache) evict() bool {
	var victim discoveryKey
	var earliest time.Time
	for key, e := range c.entries {
		if e.ready == nil && (earliest.IsZero() || e.expires.Before(earliest)) {
			earliest = e.expires
			victim = key
		}
	}
	if earliest.IsZero() {
		return false
	}
	delete(c.entries, victim)
	return true
}

func (c *discoveryCache) populate(ctx context.Context, key discoveryKey, entry *discoveryEntry, load discoveryLoader) (*mcp.DiscoverResult, error) {
	result, share, start, err := c.runProbe(ctx, load)
	var raw []byte
	var expires time.Time
	if err == nil && share && result.CacheScope == "public" && result.TTLMs > 0 {
		ttl := time.Duration(min(result.TTLMs, int(maxDiscoveryTTL.Milliseconds()))) * time.Millisecond
		expires = start.Add(ttl)
		result.TTLMs = max(0, int(time.Until(expires).Milliseconds()))
		// Caller metadata is not part of the aggregated capabilities.
		cached := *result
		cached.Meta = nil
		if encoded, encodeErr := json.Marshal(&cached); encodeErr == nil && len(encoded) <= maxCachedDiscovery {
			raw = encoded
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	close(entry.ready)
	entry.ready = nil
	if c.entries[key] == entry {
		if ctx.Err() != nil || len(raw) == 0 || !time.Now().Before(expires) {
			delete(c.entries, key)
		} else {
			entry.raw = raw
			entry.expires = expires
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return result, err
}

func (c *discoveryCache) invalidate(route, backend string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.entries {
		if k.route == route && k.backend == backend {
			delete(c.entries, k)
		}
	}
}

// Discovery is the only probe. It cannot allocate a legacy session or
// trigger a business request. Do not follow redirects with forwarded headers.
func fetchDiscovery(client http.Client, req *http.Request, rpc *jsonrpc.Request, protocol string) (*mcp.DiscoverResult, bool, error) {
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, false, errDiscoveryFailed
	}
	defer resp.Body.Close()
	body := &io.LimitedReader{R: resp.Body, N: maxDiscoveryBody + 1}
	if resp.StatusCode == http.StatusOK && strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		// Do not wait for the server to close a stream after the result.
		msg, readErr := readHandshakeSSE(body, func(jsonrpc.ID) error { return errDiscoveryFailed })
		if readErr != nil || body.N == 0 {
			return nil, false, errDiscoveryFailed
		}
		return decodeDiscovery(msg, rpc, protocol, resp.Header)
	}
	raw, err := io.ReadAll(body)
	if err != nil || len(raw) > maxDiscoveryBody {
		return nil, false, errDiscoveryFailed
	}
	if resp.StatusCode != http.StatusOK {
		// Plain HTTP rejections and pre-initialization errors with a
		// null ID are common on legacy servers. A structured response
		// with a different ID cannot authorize a fallback.
		raw = bytes.TrimSpace(raw)
		if len(raw) > 0 && (raw[0] == '{' || raw[0] == '[') {
			var reply struct {
				Version json.RawMessage `json:"jsonrpc"`
				ID      json.RawMessage `json:"id"`
				Result  json.RawMessage `json:"result"`
				Error   json.RawMessage `json:"error"`
			}
			if json.Unmarshal(raw, &reply) != nil || len(reply.Error) == 0 || len(reply.Result) != 0 ||
				(len(reply.Version) > 0 && (string(reply.Version) != `"2.0"` || len(reply.ID) == 0)) {
				return nil, false, errDiscoveryFailed
			}
			if len(reply.ID) > 0 && string(reply.ID) != "null" {
				var id string
				if json.Unmarshal(reply.ID, &id) != nil || id != rpc.ID.Raw() {
					return nil, false, errDiscoveryFailed
				}
			}
			e := &backendJSONRPCError{status: resp.StatusCode, raw: reply.Error}
			return nil, false, discoveryFailure(protocol, e)
		}
		return nil, false, discoveryFailure(protocol, &backendStatusError{status: resp.StatusCode})
	}
	msg, err := jsonrpc.DecodeMessage(raw)
	if err != nil {
		return nil, false, errDiscoveryFailed
	}
	return decodeDiscovery(msg, rpc, protocol, resp.Header)
}

func decodeDiscovery(msg jsonrpc.Message, rpc *jsonrpc.Request, protocol string, headers http.Header) (*mcp.DiscoverResult, bool, error) {
	r, ok := msg.(*jsonrpc.Response)
	if !ok || r.ID != rpc.ID {
		return nil, false, errDiscoveryFailed
	}
	data, err := modernResultFromResponse(rpc, r)
	if err != nil {
		return nil, false, discoveryFailure(protocol, err)
	}
	var result mcp.DiscoverResult
	if json.Unmarshal(data, &result) != nil || result.Capabilities == nil || len(result.SupportedVersions) == 0 ||
		(result.ResultType != "" && result.ResultType != "complete") {
		return nil, false, errDiscoveryFailed
	}
	if !slices.Contains(result.SupportedVersions, protocolVersion20260728) {
		if protocol == discoveryAuto && result.ResultType == "complete" {
			return nil, false, legacyDiscoveryError(result.SupportedVersions)
		}
		return nil, false, errDiscoveryModern
	}
	share := len(headers.Values("Cache-Control")) == 0 && len(headers.Values("Set-Cookie")) == 0 &&
		len(headers.Values("Vary")) == 0 && len(headers.Values(sessionIDHeader)) == 0
	result.TTLMs = max(0, min(result.TTLMs, int(maxDiscoveryTTL.Milliseconds())))
	if !share || result.CacheScope != "public" {
		result.CacheScope = "private"
		result.TTLMs = 0
	}
	return &result, share, nil
}

func discoveryFailure(protocol string, err error) error {
	switch classifyDiscoveryFailure(err) {
	case discoveryModernError:
		return errDiscoveryModern
	case discoveryLegacyRejection:
		// Keep method-not-found and legacy "not initialized" rejections.
		// An internal error cannot justify a fallback.
		var rpcErr *backendJSONRPCError
		if errors.As(err, &rpcErr) {
			code := jsonRPCErrorCode(rpcErr.raw)
			if code != errCodeMethodNotFound && (rpcErr.status != http.StatusBadRequest || code != -32000) {
				return errDiscoveryFailed
			}
		}
		if protocol == discoveryAuto {
			return errBackendNotModern
		}
	}
	return errDiscoveryFailed
}
