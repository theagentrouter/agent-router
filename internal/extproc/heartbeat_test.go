// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extproc

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extprocv3http "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/ext_proc/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
)

const (
	testHeartbeat = time.Second
	ping          = ": ping\n\n"
)

// heartbeatStream drives [Server.Process] like Envoy does, inside a synctest bubble.
type heartbeatStream struct {
	extprocv3.ExternalProcessor_ProcessServer

	t          *testing.T
	ctx        context.Context
	translator *mockTranslator
	requests   chan *extprocv3.ProcessingRequest
	processErr error
	returned   bool

	mu   sync.Mutex
	sent []*extprocv3.ProcessingResponse
}

func (s *heartbeatStream) Context() context.Context { return s.ctx }

func (s *heartbeatStream) Recv() (*extprocv3.ProcessingRequest, error) {
	select {
	case req, ok := <-s.requests:
		if !ok {
			return nil, io.EOF
		}
		return req, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

func (s *heartbeatStream) Send(resp *extprocv3.ProcessingResponse) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	require.False(s.t, s.returned, "Send after Process returned")
	s.sent = append(s.sent, resp)
	return nil
}

// take returns the responses sent since the last call.
func (s *heartbeatStream) take() []*extprocv3.ProcessingResponse {
	synctest.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	sent := s.sent
	s.sent = nil
	return sent
}

func (s *heartbeatStream) roundTrip(req *extprocv3.ProcessingRequest) *extprocv3.ProcessingResponse {
	s.requests <- req
	sent := s.take()
	require.Len(s.t, sent, 1)
	return sent[0]
}

// chunk has the processor see body and answer with mutation, then returns what was sent.
func (s *heartbeatStream) chunk(body string, mutation []byte, endOfStream bool) *extprocv3.ProcessingResponse {
	s.translator.retBodyMutation = mutation
	return s.roundTrip(&extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_ResponseBody{
		ResponseBody: &extprocv3.HttpBody{Body: []byte(body), EndOfStream: endOfStream},
	}})
}

// quiet lets the stream idle for d and returns the bytes of the frames sent meanwhile.
func (s *heartbeatStream) quiet(d time.Duration) (frames []string) {
	time.Sleep(d)
	for _, resp := range s.take() {
		frame := resp.GetResponseBody().GetResponse().GetBodyMutation().GetStreamedResponse()
		require.False(s.t, frame.GetEndOfStream())
		frames = append(frames, string(frame.GetBody()))
	}
	return
}

type testResponse struct {
	interval  time.Duration
	nonStream bool
	headers   map[string]string
}

// run starts Process with the real chat completion processors and sends the response headers.
func (r testResponse) run(t *testing.T, test func(s *heartbeatStream, headers *extprocv3.ProcessingResponse)) {
	synctest.Test(t, func(t *testing.T) {
		headers := map[string]string{":status": "200", "content-type": "text/event-stream; charset=utf-8"}
		for k, v := range r.headers {
			headers[k] = v
		}
		logger := slog.New(slog.DiscardHandler)
		parent := &chatCompletionProcessorRouterFilter{config: &filterapi.RuntimeConfig{}, logger: logger, stream: !r.nonStream}
		mt := &mockTranslator{t: t, expHeaders: headers}
		parent.upstreamFilter = &chatCompletionProcessorUpstreamFilter{
			parent: parent, translator: mt, metrics: &mockMetrics{}, logger: logger,
		}

		server, err := NewServer(logger, false)
		require.NoError(t, err)
		server.SetSSEHeartbeat(r.interval)
		server.config.Store(&filterapi.RuntimeConfig{})
		server.Register("/", func(*filterapi.RuntimeConfig, map[string]string, *slog.Logger, bool, bool) (Processor, error) {
			return parent, nil
		})

		ctx, cancel := context.WithCancel(t.Context())
		s := &heartbeatStream{t: t, ctx: ctx, translator: mt, requests: make(chan *extprocv3.ProcessingRequest)}
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.processErr = server.Process(s)
			s.mu.Lock()
			defer s.mu.Unlock()
			s.returned = true
		}()
		defer func() {
			cancel()
			<-done
			time.Sleep(10 * testHeartbeat) // A frame sent now fails in Send.
		}()

		s.roundTrip(&extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_RequestHeaders{
			RequestHeaders: &extprocv3.HttpHeaders{Headers: headerMap(map[string]string{":path": "/"})},
		}})
		test(s, s.roundTrip(&extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_ResponseHeaders{
			ResponseHeaders: &extprocv3.HttpHeaders{Headers: headerMap(headers)},
		}}))
	})
}

func headerMap(headers map[string]string) *corev3.HeaderMap {
	m := &corev3.HeaderMap{}
	for k, v := range headers {
		m.Headers = append(m.Headers, &corev3.HeaderValue{Key: k, RawValue: []byte(v)})
	}
	return m
}

func requireStreamed(t *testing.T, resp *extprocv3.ProcessingResponse, body string, endOfStream bool) {
	t.Helper()
	streamed := resp.GetResponseBody().GetResponse().GetBodyMutation().GetStreamedResponse()
	require.NotNil(t, streamed)
	require.Equal(t, body, string(streamed.Body))
	require.Equal(t, endOfStream, streamed.EndOfStream)
}

func TestHeartbeat_quietStream(t *testing.T) {
	testResponse{interval: testHeartbeat}.run(t, func(s *heartbeatStream, headers *extprocv3.ProcessingResponse) {
		require.Equal(t, extprocv3http.ProcessingMode_FULL_DUPLEX_STREAMED, headers.ModeOverride.ResponseBodyMode)
		require.Equal(t, extprocv3http.ProcessingMode_SEND, headers.ModeOverride.ResponseTrailerMode)

		require.Empty(t, s.quiet(testHeartbeat-time.Millisecond))
		require.Equal(t, []string{ping}, s.quiet(time.Millisecond), "before the first byte")
		require.Equal(t, []string{ping}, s.quiet(testHeartbeat), "repeats")

		requireStreamed(t, s.chunk("data: a\n\n", nil, false), "data: a\n\n", false)
		require.Empty(t, s.quiet(testHeartbeat-time.Millisecond), "bytes restart the quiet period")
		require.Equal(t, []string{ping}, s.quiet(time.Millisecond))

		requireStreamed(t, s.chunk("data: [DONE]\n\n", nil, true), "data: [DONE]\n\n", true)
		require.Empty(t, s.quiet(10*testHeartbeat), "after the end")

		close(s.requests)
		synctest.Wait()
		require.NoError(t, s.processErr)
	})
}

func TestHeartbeat_eventBoundary(t *testing.T) {
	for _, tc := range []struct {
		name   string
		chunks []string
		quiet  bool
	}{
		{name: "mid line", chunks: []string{"data: a"}, quiet: true},
		{name: "after one line", chunks: []string{"data: a\n"}, quiet: true},
		{name: "after one CRLF line", chunks: []string{"data: a\r\n"}, quiet: true},
		{name: "blank line", chunks: []string{"data: a\n\n"}},
		{name: "CRLF blank line", chunks: []string{"data: a\r\n\r\n"}},
		{name: "CR blank line", chunks: []string{"data: a\r\r"}},
		{name: "blank line split across chunks", chunks: []string{"data: a\n", "\n"}},
		{name: "CRLF split across chunks", chunks: []string{"data: a\r", "\n\r", "\n"}},
		{name: "next event started", chunks: []string{"data: a\n\n", "d"}, quiet: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testResponse{interval: testHeartbeat}.run(t, func(s *heartbeatStream, _ *extprocv3.ProcessingResponse) {
				for _, c := range tc.chunks {
					s.chunk(c, nil, false)
				}
				if tc.quiet {
					require.Empty(t, s.quiet(10*testHeartbeat))
					s.chunk("\n\n", nil, false)
				}
				require.Equal(t, []string{ping}, s.quiet(testHeartbeat))
			})
		})
	}
}

func TestHeartbeat_bodyMutations(t *testing.T) {
	testResponse{interval: testHeartbeat}.run(t, func(s *heartbeatStream, _ *extprocv3.ProcessingResponse) {
		requireStreamed(t, s.chunk("upstream", []byte("data: translated\n\n"), false), "data: translated\n\n", false)

		require.Empty(t, s.quiet(testHeartbeat/2))
		// The processor holds these bytes back, so the client has still heard nothing.
		requireStreamed(t, s.chunk("data: partial", []byte{}, false), "", false)
		require.Equal(t, []string{ping}, s.quiet(testHeartbeat/2))

		requireStreamed(t, s.chunk("data: partial", []byte{}, true), "", true)
	})
}

func TestHeartbeat_trailers(t *testing.T) {
	testResponse{interval: testHeartbeat}.run(t, func(s *heartbeatStream, _ *extprocv3.ProcessingResponse) {
		requireStreamed(t, s.chunk("data: a\n\n", nil, false), "data: a\n\n", false)
		resp := s.roundTrip(&extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_ResponseTrailers{
			ResponseTrailers: &extprocv3.HttpTrailers{},
		}})
		require.IsType(t, &extprocv3.ProcessingResponse_ResponseTrailers{}, resp.Response)
		require.Empty(t, s.quiet(10*testHeartbeat))
	})
}

func TestHeartbeat_streamBroken(t *testing.T) {
	testResponse{interval: testHeartbeat}.run(t, func(s *heartbeatStream, _ *extprocv3.ProcessingResponse) {
		s.requests <- &extprocv3.ProcessingRequest{} // Unknown request type: Process fails.
		synctest.Wait()
		require.Error(t, s.processErr)
		require.Empty(t, s.quiet(10*testHeartbeat))
	})
}

func TestHeartbeat_notEligible(t *testing.T) {
	for _, tc := range []struct {
		name     string
		response testResponse
	}{
		{name: "non-streaming request", response: testResponse{interval: testHeartbeat, nonStream: true}},
		{name: "error status", response: testResponse{interval: testHeartbeat, headers: map[string]string{":status": "500"}}},
		{name: "not SSE", response: testResponse{interval: testHeartbeat, headers: map[string]string{"content-type": "application/vnd.amazon.eventstream"}}},
		{name: "compressed", response: testResponse{interval: testHeartbeat, headers: map[string]string{"content-encoding": "gzip"}}},
		{name: "disabled", response: testResponse{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.response.run(t, func(s *heartbeatStream, headers *extprocv3.ProcessingResponse) {
				require.NotEqual(t, extprocv3http.ProcessingMode_FULL_DUPLEX_STREAMED, headers.ModeOverride.GetResponseBodyMode())
				require.Equal(t, extprocv3http.ProcessingMode_DEFAULT, headers.ModeOverride.GetResponseTrailerMode())
				require.Empty(t, s.quiet(10*testHeartbeat))
			})
		})
	}
}

func TestHeartbeat_disabledLeavesBodyResponsesAlone(t *testing.T) {
	testResponse{}.run(t, func(s *heartbeatStream, headers *extprocv3.ProcessingResponse) {
		require.Equal(t, extprocv3http.ProcessingMode_STREAMED, headers.ModeOverride.ResponseBodyMode)
		require.Nil(t, s.chunk("data: a\n\n", nil, false).GetResponseBody().GetResponse().GetBodyMutation())
		mutation := s.chunk("data: a\n\n", []byte("data: b\n\n"), true).GetResponseBody().GetResponse().GetBodyMutation()
		require.Equal(t, &extprocv3.BodyMutation_Body{Body: []byte("data: b\n\n")}, mutation.Mutation)
	})
}

func TestHeartbeat_sendError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream := &failingStream{}
		h := &heartbeat{stream: stream, interval: testHeartbeat}
		defer h.stop()
		require.NoError(t, h.send(
			&extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_ResponseHeaders{
				ResponseHeaders: &extprocv3.HttpHeaders{Headers: headerMap(map[string]string{"content-type": "text/event-stream"})},
			}},
			&extprocv3.ProcessingResponse{ModeOverride: &extprocv3http.ProcessingMode{ResponseBodyMode: extprocv3http.ProcessingMode_STREAMED}},
		))
		stream.broken.Store(true)
		time.Sleep(10 * testHeartbeat)
		synctest.Wait()
		require.EqualValues(t, 2, stream.sends.Load(), "one failed frame, then nothing")
	})
}

type failingStream struct {
	extprocv3.ExternalProcessor_ProcessServer

	sends  atomic.Int32
	broken atomic.Bool
}

func (s *failingStream) Send(*extprocv3.ProcessingResponse) error {
	s.sends.Add(1)
	if s.broken.Load() {
		return errors.New("broken")
	}
	return nil
}
