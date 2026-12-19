// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

// Package responsemutator compiles response field operations at config load time.
package responsemutator

import (
	"context"
	"fmt"
	"regexp"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	Body              = "Body"
	ToolCallArguments = "ToolCallArguments"
)

// Config is the response section of the filter's body mutation configuration.
type Config struct {
	Enabled bool   `json:"enabled"`
	Rules   []Rule `json:"rules,omitempty"`
}

type Rule struct {
	Name   string   `json:"name"`
	Target string   `json:"target"`
	Remove []string `json:"remove,omitempty"`
	Set    []Field  `json:"set,omitempty"`
}

type Field struct {
	Path      string  `json:"path"`
	Value     *string `json:"value,omitempty"`
	ValueFrom *Source `json:"valueFrom,omitempty"`
}

type Source struct {
	Provider string `json:"provider"`
}

// Input identifies one target. JSON is the original object before any operations
// on this target. Tool-specific fields are populated only for function calls.
type Input struct {
	Target, Path, ResponseID string
	CallID, Name             string
	ChoiceIndex, ToolIndex   int64
	JSON                     string
}

// Provider returns a string for one field. Implementations must be safe for concurrent requests.
type Provider func(context.Context, Input) (string, error)

// Plan is immutable and shared across requests for one backend.
type Plan struct {
	Body, ToolCallArguments Operations
}

type Operations []operation

type operation struct {
	path     string
	remove   bool
	value    string
	raw      bool
	provider Provider
}

var fieldName = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// Compile resolves providers and groups operations by target without retaining configuration pointers.
func Compile(cfg *Config, providers map[string]Provider) (*Plan, error) {
	if cfg == nil || !cfg.Enabled {
		return nil, nil
	}
	if len(cfg.Rules) == 0 {
		return nil, fmt.Errorf("enabled response mutation requires rules")
	}
	p := &Plan{}
	names := make(map[string]bool)
	for _, rule := range cfg.Rules {
		if rule.Name == "" || names[rule.Name] || len(rule.Remove)+len(rule.Set) == 0 {
			return nil, fmt.Errorf("empty or duplicate response rule %q", rule.Name)
		}
		names[rule.Name] = true
		var ops *Operations
		switch rule.Target {
		case Body:
			ops = &p.Body
		case ToolCallArguments:
			ops = &p.ToolCallArguments
		default:
			return nil, fmt.Errorf("unknown response target %q", rule.Target)
		}
		for _, path := range rule.Remove {
			if !fieldName.MatchString(path) {
				return nil, fmt.Errorf("invalid response field %q", path)
			}
			*ops = append(*ops, operation{path: path, remove: true})
		}
		for _, field := range rule.Set {
			if !fieldName.MatchString(field.Path) || (field.Value == nil) == (field.ValueFrom == nil) {
				return nil, fmt.Errorf("invalid response field or value source for %q", field.Path)
			}
			op := operation{path: field.Path}
			if field.Value != nil {
				op.value = *field.Value
				op.raw = gjson.Valid(op.value)
			} else {
				op.provider = providers[field.ValueFrom.Provider]
				if field.ValueFrom.Provider == "" || op.provider == nil {
					return nil, fmt.Errorf("unknown response value provider %q", field.ValueFrom.Provider)
				}
			}
			*ops = append(*ops, op)
		}
	}
	return p, nil
}

// Apply rewrites one JSON object while preserving fields unknown to the API schema.
type Apply func(Input) (string, error)

// Bind scopes provider calls to one request. An absent target needs no callback.
func (ops Operations) Bind(ctx context.Context) Apply {
	if len(ops) == 0 {
		return nil
	}
	return func(in Input) (string, error) {
		out := in.JSON
		var err error
		for _, op := range ops {
			switch {
			case op.remove:
				out, err = sjson.Delete(out, op.path)
			case op.provider != nil:
				in.Path = op.path
				value, providerErr := op.provider(ctx, in)
				if providerErr != nil {
					return "", fmt.Errorf("resolve response field %q: %w", op.path, providerErr)
				}
				out, err = sjson.Set(out, op.path, value)
			case op.raw:
				out, err = sjson.SetRaw(out, op.path, op.value)
			default:
				out, err = sjson.Set(out, op.path, op.value)
			}
			if err != nil {
				return "", err
			}
		}
		return out, nil
	}
}
