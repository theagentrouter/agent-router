// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mutationcel

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNewProgram_EvaluateProgram(t *testing.T) {
	tests := []struct {
		name     string
		expr     string
		attempt  int
		headers  map[string]string
		model    string
		expected bool
		wantErr  bool
	}{
		{
			name:     "attempt less than or equal",
			expr:     "upstream.attempt <= 2",
			attempt:  2,
			expected: true,
		},
		{
			name:     "attempt greater than",
			expr:     "upstream.attempt <= 2",
			attempt:  3,
			expected: false,
		},
		{
			name:     "first attempt",
			expr:     "upstream.attempt == 1",
			attempt:  1,
			expected: true,
		},
		{
			name:     "header match with lowercased key",
			expr:     `request.headers['x-foo'] == 'bar'`,
			attempt:  1,
			headers:  map[string]string{"x-foo": "bar"},
			expected: true,
		},
		{
			name:     "header match normalizes the expression key too",
			expr:     `request.headers['x-foo'] == 'bar'`,
			attempt:  1,
			headers:  map[string]string{"X-Foo": "bar"},
			expected: true,
		},
		{
			name:     "missing header via membership test",
			expr:     `!('x-missing' in request.headers)`,
			attempt:  1,
			headers:  map[string]string{"x-foo": "bar"},
			expected: true,
		},
		{
			name:     "model match",
			expr:     `request.model == 'gpt-4'`,
			attempt:  1,
			model:    "gpt-4",
			expected: true,
		},
		{
			name:     "model mismatch",
			expr:     `request.model == 'gpt-4'`,
			attempt:  1,
			model:    "claude-3",
			expected: false,
		},
		{
			name:     "combined conditions",
			expr:     `upstream.attempt <= 2 && request.model.startsWith('gpt')`,
			attempt:  2,
			model:    "gpt-4o",
			expected: true,
		},
		{
			name:    "evaluation error on missing key index",
			expr:    `request.headers['x-missing'] == 'x'`,
			attempt: 1,
			headers: map[string]string{"x-foo": "bar"},
			wantErr: true,
		},
		{
			name:    "non-boolean result",
			expr:    `upstream.attempt`,
			attempt: 1,
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prog, err := NewProgram(tt.expr)
			require.NoError(t, err)
			got, err := EvaluateProgram(prog, tt.attempt, tt.headers, tt.model)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, tt.expected, got)
			}
		})
	}
}

func TestNewProgram_CompileError(t *testing.T) {
	tests := []struct {
		name string
		expr string
	}{
		{name: "empty", expr: ""},
		{name: "syntax error", expr: "upstream.attempt <="},
		{name: "unknown variable", expr: "response.code == 500"},
		{name: "unknown attribute", expr: "upstream.priority == 0"},
		{name: "wrong type usage", expr: "upstream.attempt.headers == 1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewProgram(tt.expr)
			require.Error(t, err)
		})
	}
}
