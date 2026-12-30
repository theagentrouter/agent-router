// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"io"
	"mime"
	"net/http"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/envoyproxy/ai-gateway/internal/json"
)

// Each HTTP POST carries an immutable filter and a gateway-generated ID.
// No downstream session, request ID or resume cursor crosses this hop.
type modernListener struct {
	stream *translatedSubscription
	filter mcp.NotificationSubscriptions
	id     string
	events *sessionEvents
}

func (b *modernListener) request(m *mcpRequestContext) (*http.Response, error) {
	s := b.stream
	target := s.owner.key
	backend, err := m.getBackendForRoute(target.route, target.backend)
	if err != nil || s.check() != nil || m.callbackRoute != target.revision || m.translatedHeaders == nil {
		return nil, errSessionStale
	}
	if m.routes[target.route].autoTranslation {
		// A GET can outlive a backend upgrade. Check the revision before
		// opening the list stream and before disclosing each new URI.
		result, probeErr := m.probeBackend(s.ctx, target.route, backend, protocolVersion20260728)
		if probeErr != nil || result.Capabilities == nil || !b.supported(result.Capabilities) {
			m.discovery.invalidate(target.route, target.backend)
			return nil, errSessionUnavailable
		}
		if s.check() != nil || !m.autoRouteCurrent(target.route) {
			return nil, errSessionStale
		}
	}
	params := &mcp.SubscriptionsListenParams{Notifications: &b.filter}
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	req, err := modernizeLegacyRequest(&jsonrpc.Request{Method: "subscriptions/listen", ID: mustJSONRPCRequestID(), Params: raw}, params, callbackCapabilities{})
	if err != nil {
		return nil, err
	}
	b.id, _ = req.ID.Raw().(string) // mustJSONRPCRequestID generates a UUID.
	return m.sendModernHTTP(s.ctx, req, target.route, backend)
}

func (b *modernListener) supported(caps *mcp.ServerCapabilities) bool {
	f := b.filter
	narrowLegacyNotifications(&f, caps)
	return f.ToolsListChanged == b.filter.ToolsListChanged && f.PromptsListChanged == b.filter.PromptsListChanged &&
		f.ResourcesListChanged == b.filter.ResourcesListChanged && slices.Equal(f.ResourceSubscriptions, b.filter.ResourceSubscriptions)
}

func (b *modernListener) acknowledge(resp *http.Response) error {
	media, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || media != "text/event-stream" || resp.StatusCode != http.StatusOK ||
		len(resp.Header.Values("Content-Type")) != 1 || len(resp.Header.Values(sessionIDHeader)) != 0 {
		return errSubscriptionEvent
	}
	b.events = newSessionEvents(resp.Body)
	msg, err := b.next()
	if err != nil || msg.Method != "notifications/subscriptions/acknowledged" || msg.Params.Notifications == nil {
		return errSubscriptionEvent
	}
	agreed, want := msg.Params.Notifications, &b.filter
	// A list subscription may be narrowed. A single-URI POST must acknowledge
	// that exact URI before the original resources/subscribe can succeed.
	if agreed.ToolsListChanged && !want.ToolsListChanged || agreed.PromptsListChanged && !want.PromptsListChanged ||
		agreed.ResourcesListChanged && !want.ResourcesListChanged || !slices.Equal(agreed.ResourceSubscriptions, want.ResourceSubscriptions) {
		return errSubscriptionEvent
	}
	b.filter = *agreed
	return b.stream.check()
}

type modernListenParams struct {
	Meta          map[string]json.RawMessage     `json:"_meta"`
	Notifications *mcp.NotificationSubscriptions `json:"notifications"`
	URI           string                         `json:"uri"`
}

type modernListenMessage struct {
	Version string              `json:"jsonrpc"`
	ID      json.RawMessage     `json:"id"`
	Method  string              `json:"method"`
	Params  *modernListenParams `json:"params"`
	Result  *struct {
		Type string                     `json:"resultType"`
		Meta map[string]json.RawMessage `json:"_meta"`
	} `json:"result"`
	Error json.RawMessage `json:"error"`
}

func (b *modernListener) matches(raw json.RawMessage) bool {
	var id string
	return json.Unmarshal(raw, &id) == nil && id == b.id
}

// Consume the modern envelope locally. Only a matching terminal response
// counts as graceful closure. A bare HTTP EOF is a lost subscription.
func (b *modernListener) next() (*modernListenMessage, error) {
	for {
		if err := b.stream.check(); err != nil {
			return nil, err
		}
		data, err := b.events.next(maxStreamEventBytes)
		if err != nil {
			return nil, errSubscriptionEvent
		}
		if len(data) == 0 {
			continue
		}
		var msg modernListenMessage
		if json.Unmarshal(data, &msg) != nil || msg.Version != "2.0" || msg.Error != nil {
			return nil, errSubscriptionEvent
		}
		if msg.ID != nil || msg.Result != nil {
			if msg.Method == "" && msg.Params == nil && b.matches(msg.ID) && msg.Result != nil && msg.Result.Type == "complete" &&
				b.matches(msg.Result.Meta[mcp.MetaKeySubscriptionID]) {
				return nil, io.EOF
			}
			return nil, errSubscriptionEvent
		}
		if msg.Params == nil || msg.Method == "" || !b.matches(msg.Params.Meta[mcp.MetaKeySubscriptionID]) {
			return nil, errSubscriptionEvent
		}
		return &msg, nil
	}
}

// Rebuild legacy notifications from the acknowledged filter. Never relay
// modern metadata, extensions, server requests or other backends' URIs.
func (b *modernListener) notification(msg *modernListenMessage, discovery *discoveryCache) ([]byte, error) {
	target := b.stream.owner.key
	params := map[string]string{}
	var allowed bool
	switch msg.Method {
	case "notifications/tools/list_changed":
		allowed = b.filter.ToolsListChanged
	case "notifications/prompts/list_changed":
		allowed = b.filter.PromptsListChanged
	case "notifications/resources/list_changed":
		allowed = b.filter.ResourcesListChanged
	case "notifications/resources/updated":
		allowed = slices.Contains(b.filter.ResourceSubscriptions, msg.Params.URI)
		params["uri"] = downstreamResourceURI(msg.Params.URI, target.backend)
	case "notifications/subscriptions/acknowledged":
		return nil, errSubscriptionEvent
	default:
		return nil, nil
	}
	if !allowed {
		return nil, nil
	}
	if len(params) == 0 && discovery != nil {
		discovery.invalidate(target.route, target.backend)
	}
	event, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": msg.Method, "params": params})
	if err != nil || len(event) > maxStreamEventBytes {
		return nil, errSubscriptionEvent
	}
	return event, nil
}
