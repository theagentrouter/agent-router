// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package json // nolint: revive

import (
	"bytes"
	"encoding/json/jsontext" //nolint:depguard // Streaming strict token validation belongs in internal/json.
	"errors"
	"io"
	"strings"
)

// TokenStream feeds a strict JSON decoder across arbitrary text fragments.
// Its zero value is ready to use. It must not be copied after the first Feed.
type TokenStream struct {
	*jsontext.Decoder
	input                   bytes.Buffer
	offset                  int64
	quoted, escaped, scalar bool
}

// Feed visits each complete JSON token once. end is the exclusive byte offset
// in this fragment, even for a token started in an earlier fragment. Wait for a
// lexical boundary before ReadToken so a split number cannot be truncated and
// a long, unfinished string is not repeatedly scanned by the decoder.
func (s *TokenStream) Feed(fragment string, visit func(end int, tok Token) error) error {
	if s.Decoder == nil {
		// Hide bytes.Buffer's zero-copy optimization: input is refilled on every call.
		s.Decoder = jsontext.NewDecoder(struct{ io.Reader }{&s.input})
	}
	s.input.WriteString(fragment)
	read := func(end int) error {
		tok, err := s.ReadToken()
		if err != nil || s.InputOffset() != s.offset+int64(end) {
			// Decoder diagnostics can contain raw argument values.
			return errors.New("invalid JSON token or duplicate object key")
		}
		return visit(end, tok)
	}
	for i := 0; i < len(fragment); i++ {
		c := fragment[i]
		if s.quoted {
			switch {
			case s.escaped:
				s.escaped = false
			case c == '\\':
				s.escaped = true
			case c == '"':
				s.quoted = false
				if err := read(i + 1); err != nil {
					return err
				}
			}
			continue
		}
		if s.scalar {
			if !strings.ContainsRune(" \t\r\n,]}", rune(c)) {
				continue
			}
			s.scalar = false
			if err := read(i); err != nil {
				return err
			}
		}
		switch c {
		case ' ', '\t', '\r', '\n', ':', ',':
			// The decoder validates delimiters on the next token.
		case '"':
			s.quoted = true
		case '{', '[', '}', ']':
			if err := read(i + 1); err != nil {
				return err
			}
		default:
			s.scalar = true
		}
	}
	s.offset += int64(len(fragment))
	return nil
}
