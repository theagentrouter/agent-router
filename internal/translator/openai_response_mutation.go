// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/envoyproxy/ai-gateway/internal/apischema/openai"
	"github.com/envoyproxy/ai-gateway/internal/responsemutator"
)

// ResponseMutationSetter lets a translator apply rules to objects it already decodes.
type ResponseMutationSetter interface {
	SetResponseMutations(body, tools *responsemutator.Mutator)
}

func (o *openAIToOpenAITranslatorV1ChatCompletion) SetResponseMutations(body, tools *responsemutator.Mutator) {
	if o.mutation == nil {
		o.mutation = &chatMutation{}
	}
	o.mutation.body, o.mutation.tools = body, tools
}

// Keep per-response state bounded even if a stream never completes a call.
const (
	maxMutationBuffer = 8 << 20
	maxMutationCalls  = 1024
)

type chatMutation struct {
	body, tools       *responsemutator.Mutator
	responseID        string
	started           bool
	scanFrom          int
	calls             map[toolPosition]*streamCall
	pending, buffered int
}

type (
	toolPosition struct{ choice, tool int64 }
	streamCall   struct {
		id, name string
		kind     openai.ChatCompletionMessageToolCallType
		args     responsemutator.Stream
		size     int
		done     bool
	}
)

// Patch only the selected fields in the original bytes. Re-encoding the typed
// response would drop unrecognized provider fields and change number formatting.
func (m *chatMutation) response(data []byte, resp *openai.ChatCompletionResponse) ([]byte, error) {
	if m.tools != nil {
		for ci := range resp.Choices {
			choice := &resp.Choices[ci]
			for ti := range choice.Message.ToolCalls {
				call := &choice.Message.ToolCalls[ti]
				if call.Type != "" && call.Type != openai.ChatCompletionMessageToolCallTypeFunction {
					continue
				}
				args, err := m.tools.Arguments(call.Function.Arguments)
				if err != nil {
					return nil, err
				}
				if args == call.Function.Arguments {
					continue
				}
				path := fmt.Sprintf("choices.%d.message.tool_calls.%d.function.arguments", ci, ti)
				data, err = sjson.SetBytes(data, path, args)
				if err != nil {
					return nil, err
				}
			}
		}
	}
	return m.envelope(data)
}

func (m *chatMutation) envelope(data []byte) ([]byte, error) {
	if m.body == nil {
		return data, nil
	}
	if !gjson.ParseBytes(data).IsObject() {
		return nil, errors.New("expected response object")
	}
	out, err := m.body.Apply(string(data))
	return []byte(out), err
}

// SSE joins the data fields of one event with LF. Keep a single data line
// as a slice of the original buffer and allocate only for multiline events.
func chatEventData(frame []byte) []byte {
	var data []byte
	for line := range bytes.SplitSeq(frame, []byte{'\n'}) {
		field, ok := cutSSEDataPrefix(bytes.TrimSuffix(line, []byte{'\r'}))
		if !ok {
			continue
		}
		if data == nil {
			data = field[:len(field):len(field)]
		} else {
			data = append(data, '\n')
			data = append(data, field...)
		}
	}
	return data
}

// Replacing JSON strings preserves the physical line breaks in the JSON.
// Keep SSE comments, field order, optional spaces and original line endings.
func appendChatEvent(out, frame, data []byte) []byte {
	for raw := range bytes.SplitAfterSeq(frame, []byte{'\n'}) {
		line := bytes.TrimRight(raw, "\r\n")
		field, ok := cutSSEDataPrefix(line)
		if !ok {
			out = append(out, raw...)
			continue
		}
		value, rest, _ := bytes.Cut(data, []byte{'\n'})
		out = append(out, line[:len(line)-len(field)]...)
		out = append(out, value...)
		out = append(out, raw[len(line):]...)
		data = rest
	}
	return out
}

func (m *chatMutation) event(data []byte, event *openai.ChatCompletionResponseChunk) ([]byte, error) {
	if event.ID != "" {
		if m.pending > 0 && m.responseID != "" && m.responseID != event.ID {
			return nil, errors.New("response ID changed during a streamed tool call")
		}
		m.responseID = event.ID
	}
	if m.tools != nil {
		for ci := range event.Choices {
			choice := &event.Choices[ci]
			if choice.Delta == nil {
				continue
			}
			for ti := range choice.Delta.ToolCalls {
				call := &choice.Delta.ToolCalls[ti]
				path := fmt.Sprintf("choices.%d.delta.tool_calls.%d", ci, ti)
				if idx := gjson.GetBytes(data, path+".index"); idx.Type != gjson.Number || call.Index < 0 {
					return nil, errors.New("missing tool call index or invalid index")
				}
				args, err := m.fragment(toolPosition{choice.Index, call.Index}, call)
				if err != nil {
					return nil, err
				}
				if args != call.Function.Arguments {
					data, err = sjson.SetBytes(data, path+".function.arguments", args)
					if err != nil {
						return nil, err
					}
				}
			}
		}
	}
	return m.envelope(data)
}

// Each tool has its own incremental JSON parser. Release business argument
// prefixes now, and hold the closing delimiter until all field lookups succeed.
func (m *chatMutation) fragment(pos toolPosition, call *openai.ChatCompletionChunkChoiceDeltaToolCall) (string, error) {
	if m.calls == nil {
		m.calls = make(map[toolPosition]*streamCall)
	}
	f := m.calls[pos]
	if f == nil {
		if len(m.calls) >= maxMutationCalls {
			return "", errors.New("too many streamed tool calls")
		}
		f = &streamCall{kind: call.Type}
		if f.kind == "" {
			f.kind = openai.ChatCompletionMessageToolCallTypeFunction
		}
		m.calls[pos] = f
		if f.kind == openai.ChatCompletionMessageToolCallTypeFunction {
			m.pending++
		}
	}
	if call.Type != "" && call.Type != f.kind {
		return "", errors.New("streamed tool type changed")
	}
	// The type is normally sent only in the first delta.
	if f.kind != openai.ChatCompletionMessageToolCallTypeFunction {
		return call.Function.Arguments, nil
	}
	if call.ID != nil && *call.ID != "" {
		if f.id != "" && f.id != *call.ID {
			return "", errors.New("streamed tool call ID changed")
		}
		f.id = *call.ID
	}
	if call.Function.Name != "" {
		if f.name != "" && f.name != call.Function.Name {
			return "", errors.New("streamed tool name changed")
		}
		f.name = call.Function.Name
	}
	fragment := call.Function.Arguments
	if fragment == "" {
		return "", nil
	}
	if f.done {
		if strings.Trim(fragment, " \t\r\n") == "" {
			return "", nil
		}
		return "", errors.New("unexpected data after complete tool arguments")
	}
	if len(fragment) > maxMutationBuffer-m.buffered {
		return "", errors.New("streamed tool arguments too large")
	}
	f.size += len(fragment)
	m.buffered += len(fragment)
	out, done, err := f.args.Feed(m.tools, fragment)
	if err != nil {
		return "", err
	}
	if done {
		m.buffered -= f.size
		f.args = responsemutator.Stream{}
		f.done = true
		m.pending--
	}
	return out, nil
}
