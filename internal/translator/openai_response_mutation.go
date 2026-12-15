// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"errors"
	"fmt"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"k8s.io/utils/ptr"

	"github.com/envoyproxy/ai-gateway/internal/apischema/openai"
	"github.com/envoyproxy/ai-gateway/internal/responsemutator"
)

// ResponseMutationSetter lets a translator apply rules to objects it already decodes.
type ResponseMutationSetter interface {
	SetResponseMutations(body, tools responsemutator.Apply)
}

func (o *openAIToOpenAITranslatorV1ChatCompletion) SetResponseMutations(body, tools responsemutator.Apply) {
	o.mutation = &chatMutation{body: body, tools: tools}
}

// Keep per-response state bounded even if a stream never completes a call.
const (
	maxMutationBuffer = 8 << 20
	maxMutationCalls  = 1024
)

type chatMutation struct {
	body, tools       responsemutator.Apply
	responseID        string
	calls             map[toolPosition]*streamCall
	pending, buffered int
}

type (
	toolPosition struct{ choice, tool int64 }
	streamCall   struct {
		id, name string
		args     strings.Builder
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
				args, err := m.arguments(resp.ID, toolPosition{choice.Index, int64(ti)}, ptr.Deref(call.ID, ""), call.Function.Name, call.Function.Arguments)
				if err != nil {
					return nil, err
				}
				path := fmt.Sprintf("choices.%d.message.tool_calls.%d.function.arguments", ci, ti)
				data, err = sjson.SetBytes(data, path, args)
				if err != nil {
					return nil, err
				}
			}
		}
	}
	return m.envelope(data, resp.ID)
}

func (m *chatMutation) envelope(data []byte, id string) ([]byte, error) {
	if m.body == nil {
		return data, nil
	}
	if !gjson.ParseBytes(data).IsObject() {
		return nil, errors.New("expected response object")
	}
	out, err := m.body(responsemutator.Input{Target: responsemutator.Body, ResponseID: id, JSON: string(data)})
	return []byte(out), err
}

func (m *chatMutation) arguments(responseID string, pos toolPosition, id, name, raw string) (string, error) {
	if !gjson.Valid(raw) || !gjson.Parse(raw).IsObject() {
		return "", errors.New("expected function arguments to be a JSON object")
	}
	return m.tools(responsemutator.Input{
		Target: responsemutator.ToolCallArguments, ResponseID: responseID,
		CallID: id, Name: name, ChoiceIndex: pos.choice, ToolIndex: pos.tool, JSON: raw,
	})
}

func (m *chatMutation) event(data []byte, event *openai.ChatCompletionResponseChunk) ([]byte, error) {
	if event.ID != "" {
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
				if call.Type != "" && call.Type != openai.ChatCompletionMessageToolCallTypeFunction {
					continue
				}
				path := fmt.Sprintf("choices.%d.delta.tool_calls.%d", ci, ti)
				if !gjson.GetBytes(data, path+".index").Exists() {
					return nil, errors.New("missing tool call index")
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
	return m.envelope(data, m.responseID)
}

// Suppress partial arguments while forwarding tool IDs, names and sibling text.
// The completing delta carries the entire modified argument object.
func (m *chatMutation) fragment(pos toolPosition, call *openai.ChatCompletionChunkChoiceDeltaToolCall) (string, error) {
	if m.calls == nil {
		m.calls = make(map[toolPosition]*streamCall)
	}
	f := m.calls[pos]
	if f == nil {
		if len(m.calls) >= maxMutationCalls {
			return "", errors.New("too many streamed tool calls")
		}
		f = &streamCall{}
		m.calls[pos] = f
		m.pending++
	}
	if call.ID != nil && *call.ID != "" {
		f.id = *call.ID
	}
	if call.Function.Name != "" {
		f.name = call.Function.Name
	}
	fragment := call.Function.Arguments
	if fragment == "" {
		return "", nil
	}
	if f.done {
		if strings.TrimSpace(fragment) == "" {
			return "", nil
		}
		return "", errors.New("unexpected data after complete tool arguments")
	}
	if len(fragment) > maxMutationBuffer-m.buffered {
		return "", errors.New("streamed tool arguments too large")
	}
	f.args.WriteString(fragment)
	m.buffered += len(fragment)
	if !strings.HasSuffix(strings.TrimSpace(fragment), "}") || !gjson.Valid(f.args.String()) {
		return "", nil
	}
	out, err := m.arguments(m.responseID, pos, f.id, f.name, f.args.String())
	if err != nil {
		return "", err
	}
	m.buffered -= f.args.Len()
	f.args.Reset()
	f.done = true
	m.pending--
	return out, nil
}
