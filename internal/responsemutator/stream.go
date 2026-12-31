// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package responsemutator

import (
	"errors"
	"strings"

	"github.com/envoyproxy/ai-gateway/internal/json"
)

// Stream holds the state of one function call across argument deltas.
type Stream struct {
	tokens         json.TokenStream
	emit, hasField bool
}

// Feed releases untouched members as soon as their keys are known. It withholds
// the closing brace until the object is valid and all operations have succeeded.
func (s *Stream) Feed(m *Mutator, fragment string) (string, bool, error) {
	var out strings.Builder
	start := 0
	done := false
	err := s.tokens.Feed(fragment, func(end int, tok json.Token) error {
		raw := fragment[start:end]
		start = end
		depth := s.tokens.StackDepth()
		if depth == 0 {
			if tok.Kind() != '}' || strings.Trim(fragment[end:], " \t\r\n") != "" {
				return errors.New("expected a single tool argument object")
			}
			done = true
			return nil
		}
		if depth == 1 {
			switch tok.Kind() {
			case '[':
				return errors.New("expected tool arguments to be an object")
			case '{':
				out.WriteByte('{')
				return nil
			}
			_, count := s.tokens.StackIndex(depth)
			if count%2 == 1 {
				// Delay the comma and the entire key, including any escapes,
				// until we can decide whether to suppress this member.
				key := tok.String()
				s.emit = !m.fields[key]
				if s.emit {
					if s.hasField {
						out.WriteByte(',')
					}
					encoded, err := json.Marshal(key)
					if err != nil {
						return err
					}
					out.Write(encoded)
					s.hasField = true
				}
				return nil
			}
		}
		if s.emit {
			out.WriteString(raw)
			if depth == 1 {
				s.emit = false
			}
		}
		return nil
	})
	if err != nil {
		return "", false, err
	}
	if !done {
		if s.emit {
			// A fragment inside a long string or scalar often needs no copy.
			if out.Len() == 0 {
				return fragment[start:], false, nil
			}
			out.WriteString(fragment[start:])
		}
		return out.String(), false, nil
	}
	fields, err := m.Apply("{}")
	if err != nil {
		return "", false, err
	}
	if len(fields) > 2 {
		if s.hasField {
			out.WriteByte(',')
		}
		out.WriteString(fields[1 : len(fields)-1])
	}
	out.WriteByte('}')
	return out.String(), true, nil
}
