// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extproc

import (
	"bytes"
	"mime"
	"slices"
	"sync"
	"time"

	extprocv3http "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/ext_proc/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
)

// sseKeepAlive is an SSE comment, which every SSE parser ignores.
// https://html.spec.whatwg.org/multipage/server-sent-events.html#event-stream-interpretation
var sseKeepAlive = []byte(": ping\n\n")

// heartbeat sends a frame on an SSE response that has been quiet for the interval. In STREAMED body
// mode Envoy expects one response per chunk, so the processor cannot speak first;
// FULL_DUPLEX_STREAMED lets it send body responses at any time.
// https://www.envoyproxy.io/docs/envoy/latest/api-v3/extensions/filters/http/ext_proc/v3/processing_mode.proto
type heartbeat struct {
	stream   extprocv3.ExternalProcessor_ProcessServer
	interval time.Duration // zero disables.

	mu    sync.Mutex  // serializes Send, which gRPC does not allow concurrently, and guards the fields below.
	timer *time.Timer // non-nil once the response body is in full duplex mode.
	tail  []byte      // last bytes sent to the client, enough to recognize an SSE event boundary.
	done  bool
}

// send sends the response to req, rewriting it as full duplex mode requires.
func (h *heartbeat) send(req *extprocv3.ProcessingRequest, resp *extprocv3.ProcessingResponse) error {
	if h.interval <= 0 {
		return h.stream.Send(resp)
	}
	h.mu.Lock()
	defer h.mu.Unlock()

	var start bool
	var sent []byte
	switch r := req.Request.(type) {
	case *extprocv3.ProcessingRequest_ResponseHeaders:
		if h.timer == nil && isPlainSSE(r.ResponseHeaders, resp) {
			resp.ModeOverride.ResponseBodyMode = extprocv3http.ProcessingMode_FULL_DUPLEX_STREAMED
			resp.ModeOverride.ResponseTrailerMode = extprocv3http.ProcessingMode_SEND
			start = true
		}
	case *extprocv3.ProcessingRequest_ResponseBody:
		if h.timer != nil {
			if rb, ok := resp.Response.(*extprocv3.ProcessingResponse_ResponseBody); ok {
				sent = toStreamedResponse(rb, r.ResponseBody)
				h.done = r.ResponseBody.EndOfStream
			} else {
				h.done = true // An immediate response replaces the stream.
			}
		}
	case *extprocv3.ProcessingRequest_ResponseTrailers:
		h.done = true
	}

	if err := h.stream.Send(resp); err != nil {
		return err
	}
	switch {
	case start:
		h.timer = time.AfterFunc(h.interval, h.ping)
	case len(sent) > 0: // Only bytes reaching the client end a quiet period.
		h.record(sent)
		h.timer.Reset(h.interval)
	}
	return nil
}

// ping runs on the timer goroutine once the stream has been quiet for the interval. When the frame
// would be invalid it does not re-arm: the next bytes sent to the client do.
func (h *heartbeat) ping() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.done || !h.atEventBoundary() {
		return
	}
	if h.stream.Send(&extprocv3.ProcessingResponse{Response: &extprocv3.ProcessingResponse_ResponseBody{
		ResponseBody: &extprocv3.BodyResponse{Response: &extprocv3.CommonResponse{
			BodyMutation: streamedBody(sseKeepAlive, false),
		}},
	}}) != nil {
		return // The receive loop observes the broken stream.
	}
	h.record(sseKeepAlive)
	h.timer.Reset(h.interval)
}

// stop guarantees that nothing is sent after it returns.
func (h *heartbeat) stop() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.done = true
	if h.timer != nil {
		h.timer.Stop()
	}
}

func (h *heartbeat) record(sent []byte) {
	const keep = 3 // len("\n\r\n")
	h.tail = append(h.tail, sent[max(0, len(sent)-keep):]...)
	h.tail = slices.Delete(h.tail, 0, max(0, len(h.tail)-keep))
}

// atEventBoundary reports whether nothing was sent yet or the last line sent is blank.
func (h *heartbeat) atEventBoundary() bool {
	return len(h.tail) == 0 ||
		bytes.HasSuffix(h.tail, []byte("\n\n")) ||
		bytes.HasSuffix(h.tail, []byte("\n\r\n")) ||
		bytes.HasSuffix(h.tail, []byte("\r\r"))
}

// isPlainSSE reports whether resp starts streaming a body that the client reads as uncompressed
// server-sent events, judged by the upstream headers with the processor's mutations applied.
func isPlainSSE(upstream *extprocv3.HttpHeaders, resp *extprocv3.ProcessingResponse) bool {
	if upstream.GetEndOfStream() || resp.GetModeOverride().GetResponseBodyMode() != extprocv3http.ProcessingMode_STREAMED {
		return false
	}
	headers := headersToMap(upstream.GetHeaders())
	for _, h := range resp.GetResponseHeaders().GetResponse().GetHeaderMutation().GetSetHeaders() {
		headers[h.Header.Key] = string(h.Header.RawValue)
	}
	mediaType, _, err := mime.ParseMediaType(headers["content-type"])
	encoding := headers["content-encoding"]
	return err == nil && mediaType == "text/event-stream" && (encoding == "" || encoding == "identity")
}

// toStreamedResponse converts the response to the chunk in into the only body mutation that full
// duplex mode accepts, and returns the bytes it forwards. Without a mutation the chunk is forwarded
// as received; an empty mutation forwards nothing.
func toStreamedResponse(rb *extprocv3.ProcessingResponse_ResponseBody, in *extprocv3.HttpBody) []byte {
	if rb.ResponseBody == nil {
		rb.ResponseBody = &extprocv3.BodyResponse{}
	}
	if rb.ResponseBody.Response == nil {
		rb.ResponseBody.Response = &extprocv3.CommonResponse{}
	}
	body := in.Body
	switch m := rb.ResponseBody.Response.BodyMutation.GetMutation().(type) {
	case *extprocv3.BodyMutation_Body:
		body = m.Body
	case *extprocv3.BodyMutation_ClearBody:
		if m.ClearBody {
			body = nil
		}
	}
	rb.ResponseBody.Response.BodyMutation = streamedBody(body, in.EndOfStream)
	return body
}

func streamedBody(body []byte, endOfStream bool) *extprocv3.BodyMutation {
	return &extprocv3.BodyMutation{Mutation: &extprocv3.BodyMutation_StreamedResponse{
		StreamedResponse: &extprocv3.StreamedBodyResponse{Body: body, EndOfStream: endOfStream},
	}}
}
