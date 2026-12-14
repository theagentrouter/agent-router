// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import "github.com/envoyproxy/ai-gateway/internal/metrics"

type streamUsage[T any] struct {
	usage  T
	seen   bool
	frames []func(T) []byte
}

func mergeTokenUsage(current, next metrics.TokenUsage) metrics.TokenUsage {
	current.Override(next)
	return current
}

func (s *streamUsage[T]) Observe(next T, merge func(T, T) T) {
	if s.seen {
		s.usage = merge(s.usage, next)
	} else {
		s.usage = next
		s.seen = true
	}
}

func (s *streamUsage[T]) Usage() (T, bool) {
	return s.usage, s.seen
}

func (s *streamUsage[T]) Defer(frame func(T) []byte) {
	s.frames = append(s.frames, frame)
}

func (s *streamUsage[T]) Flush(endOfStream bool) [][]byte {
	if len(s.frames) == 0 || (!s.seen && !endOfStream) {
		return nil
	}
	frames := make([][]byte, 0, len(s.frames))
	for _, frame := range s.frames {
		frames = append(frames, frame(s.usage))
	}
	s.frames = nil
	return frames
}
