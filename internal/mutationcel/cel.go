// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

// Package mutationcel provides functions to create and evaluate CEL programs for the
// conditional header/body mutations on AIGatewayRoute backendRefs.
//
// This exists as a separate package to be used both in the controller to validate the
// expressions and in the external processor to evaluate the expressions per attempt,
// like llmcostcel for the LLMRequestCost expressions.
package mutationcel

import (
	"fmt"
	"strings"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
)

const (
	celUpstreamAttemptKey = "upstream.attempt"
	celRequestHeadersKey  = "request.headers"
	celRequestModelKey    = "request.model"
)

var env *cel.Env

func init() {
	var err error
	env, err = cel.NewEnv(
		cel.Variable(celUpstreamAttemptKey, cel.IntType),
		cel.Variable(celRequestHeadersKey, cel.MapType(cel.StringType, cel.StringType)),
		cel.Variable(celRequestModelKey, cel.StringType),
	)
	if err != nil {
		panic(fmt.Sprintf("cannot create CEL environment: %v", err))
	}
}

// NewProgram creates a new CEL program from the given conditional mutation expression.
func NewProgram(expr string) (prog cel.Program, err error) {
	ast, issues := env.Compile(expr)
	if issues != nil && issues.Err() != nil {
		err = issues.Err()
		return nil, fmt.Errorf("cannot compile CEL expression: %w", err)
	}
	prog, err = env.Program(ast)
	if err != nil {
		return nil, fmt.Errorf("cannot create CEL program: %w", err)
	}
	return prog, nil
}

// EvaluateProgram evaluates the given CEL program with the current attempt context.
//
// The header names in headers are lower-cased here so that the expressions can refer to
// the headers the same way Envoy does internally, like the MCP authorization expressions.
// The returned bool reports whether the condition holds. An evaluation error or a
// non-boolean result is returned as an error, and the caller decides how to treat it;
// for the conditional mutations, both are treated as "the condition does not hold".
func EvaluateProgram(prog cel.Program, attempt int, headers map[string]string, model string) (bool, error) {
	normalizedHeaders := make(map[string]string, len(headers))
	for k, v := range headers {
		normalizedHeaders[strings.ToLower(k)] = v
	}
	out, _, err := prog.Eval(map[string]any{
		celUpstreamAttemptKey: attempt,
		celRequestHeadersKey:  normalizedHeaders,
		celRequestModelKey:    model,
	})
	if err != nil {
		return false, err
	}
	switch v := out.Value().(type) {
	case bool:
		return v, nil
	case types.Bool:
		return bool(v), nil
	default:
		return false, fmt.Errorf("conditional mutation CEL did not return a boolean, got %T", out.Value())
	}
}
