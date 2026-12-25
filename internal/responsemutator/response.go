// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

// Package responsemutator compiles response field operations at config load time.
package responsemutator

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"golang.org/x/net/http/httpguts"

	"github.com/envoyproxy/ai-gateway/internal/json"
)

type Config struct {
	Fields
	ToolCallArguments Fields `json:"toolCallArguments,omitzero"`
}

type Fields struct {
	Remove []string `json:"remove,omitempty"`
	Set    []Field  `json:"set,omitempty"`
}

func (c *Config) Empty() bool {
	return c == nil || len(c.Set)+len(c.Remove)+len(c.ToolCallArguments.Set)+len(c.ToolCallArguments.Remove) == 0
}

type Field struct {
	Path      string  `json:"path"`
	Value     *string `json:"value,omitempty"`
	ValueFrom *Source `json:"valueFrom,omitempty"`
}

type Source struct {
	RequestHeader string       `json:"requestHeader,omitempty"`
	HTTP          *HTTPRequest `json:"http,omitempty"`
}

type HTTPRequest struct {
	URL           string `json:"url"`
	Method        string `json:"method,omitempty"`
	ResponseField string `json:"responseField"`
	Timeout       string `json:"timeout,omitempty"`
}

// Plan is immutable and shared across requests for one backend.
type Plan struct {
	Body, ToolCallArguments Operations
}

type Operations struct {
	fields map[string]bool
	remove []string
	set    []assignment
}

type assignment struct {
	path, value, header string
	raw                 bool
	http                *lookup
}

var fieldName = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// Compile validates both targets before a new backend configuration is published.
func Compile(cfg *Config) (*Plan, error) {
	if cfg.Empty() {
		return nil, nil
	}
	body, err := compileFields(cfg.Fields)
	if err != nil {
		return nil, err
	}
	tools, err := compileFields(cfg.ToolCallArguments)
	if err != nil {
		return nil, err
	}
	return &Plan{Body: body, ToolCallArguments: tools}, nil
}

func compileFields(f Fields) (Operations, error) {
	var ops Operations
	if len(f.Set)+len(f.Remove) == 0 {
		return ops, nil
	}
	ops.fields = make(map[string]bool, len(f.Set)+len(f.Remove))
	for _, path := range f.Remove {
		if !fieldName.MatchString(path) {
			return Operations{}, fmt.Errorf("invalid response field %q", path)
		}
		ops.fields[path] = true
		ops.remove = append(ops.remove, path)
	}
	for _, field := range f.Set {
		op, err := compileAssignment(field)
		if err != nil {
			return Operations{}, fmt.Errorf("response field %q: %w", field.Path, err)
		}
		ops.fields[field.Path] = true
		ops.set = append(ops.set, op)
	}
	return ops, nil
}

func compileAssignment(field Field) (assignment, error) {
	op := assignment{path: field.Path}
	src := field.ValueFrom
	if !fieldName.MatchString(field.Path) || (field.Value == nil) == (src == nil) {
		return op, errors.New("invalid path or value source")
	}
	if field.Value != nil {
		op.value = *field.Value
		op.raw = gjson.Valid(op.value)
		return op, nil
	}
	if (src.RequestHeader == "") == (src.HTTP == nil) {
		return op, errors.New("specify exactly one of requestHeader or http")
	}
	if src.HTTP != nil {
		var err error
		op.http, err = compileLookup(*src.HTTP)
		return op, err
	}
	op.header = strings.ToLower(src.RequestHeader)
	if !httpguts.ValidHeaderFieldName(op.header) {
		return op, errors.New("invalid request header name")
	}
	return op, nil
}

// Mutator is scoped to a single response message. The stream state retains
// neither the incoming headers nor the context of a previous message.
type Mutator struct {
	fields map[string]bool
	Apply  func(string) (string, error)
}

func (ops Operations) Bind(ctx context.Context, headers map[string]string) *Mutator {
	if len(ops.fields) == 0 {
		return nil
	}
	return &Mutator{fields: ops.fields, Apply: func(out string) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		var err error
		for _, path := range ops.remove {
			out, err = sjson.Delete(out, path)
			if err != nil {
				return "", err
			}
		}
		for _, op := range ops.set {
			if op.raw {
				out, err = sjson.SetRaw(out, op.path, op.value)
			} else {
				value, resolveErr := op.resolve(ctx, headers)
				if resolveErr != nil {
					return "", fmt.Errorf("resolve response field %q: %w", op.path, resolveErr)
				}
				out, err = sjson.Set(out, op.path, value)
			}
			if err != nil {
				return "", err
			}
		}
		return out, ctx.Err()
	}}
}

func (op assignment) resolve(ctx context.Context, headers map[string]string) (string, error) {
	if op.http != nil {
		return op.http.fetch(ctx)
	}
	if op.header == "" {
		return op.value, nil
	}
	if v, ok := headers[op.header]; ok {
		return v, nil
	}
	for name, v := range headers {
		if strings.EqualFold(name, op.header) {
			return v, nil
		}
	}
	return "", errors.New("missing request header")
}

// Arguments checks the same object shape and unique names as Stream.Feed.
func (m *Mutator) Arguments(raw string) (string, error) {
	if !json.ValidStrict([]byte(raw)) || !gjson.Parse(raw).IsObject() {
		return "", errors.New("expected function arguments to be a JSON object with unique keys")
	}
	return m.Apply(raw)
}
