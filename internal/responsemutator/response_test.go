// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package responsemutator

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"
)

func TestCompile(t *testing.T) {
	for _, cfg := range []*Config{nil, {}, {Rules: []Rule{{Name: "unused"}}}} {
		p, err := Compile(cfg, nil)
		require.NoError(t, err)
		require.Nil(t, p)
	}
	valid := Rule{Name: "a", Target: Body, Remove: []string{"field"}}
	for name, rules := range map[string][]Rule{
		"missing rules":      nil,
		"empty name":         {{Target: Body, Remove: []string{"field"}}},
		"duplicate names":    {valid, valid},
		"empty operations":   {{Name: "a", Target: Body}},
		"unknown target":     {{Name: "a", Target: "Missing", Remove: []string{"field"}}},
		"nested path":        {{Name: "a", Target: Body, Remove: []string{"a.b"}}},
		"empty path":         {{Name: "a", Target: Body, Set: []Field{{Value: ptr.To("")}}}},
		"unspecified source": {{Name: "a", Target: Body, Set: []Field{{Path: "field"}}}},
		"two sources":        {{Name: "a", Target: Body, Set: []Field{{Path: "field", Value: ptr.To(""), ValueFrom: &Source{Provider: "x"}}}}},
		"missing provider":   {{Name: "a", Target: Body, Set: []Field{{Path: "field", ValueFrom: &Source{Provider: "unknown"}}}}},
	} {
		t.Run(name, func(t *testing.T) {
			p, err := Compile(&Config{Enabled: true, Rules: rules}, nil)
			require.Error(t, err)
			require.Nil(t, p)
		})
	}
}

func TestOperations(t *testing.T) {
	cfg := &Config{Enabled: true, Rules: []Rule{
		{Name: "clean", Target: ToolCallArguments, Remove: []string{"drop", "replace"}, Set: []Field{
			{Path: "replace", Value: ptr.To("first")}, {Path: "empty", Value: ptr.To("")}, {Path: "meta", Value: ptr.To(`{"id":9007199254740993}`)},
		}},
		{Name: "override", Target: ToolCallArguments, Set: []Field{
			{Path: "replace", Value: ptr.To("false")}, {Path: "__code__", ValueFrom: &Source{Provider: "issue"}},
		}},
	}}
	ctx := t.Context()
	in := Input{Target: ToolCallArguments, JSON: `{"drop":1,"replace":42,"keep":"x"}`}
	p, err := Compile(cfg, map[string]Provider{"issue": func(got context.Context, input Input) (string, error) {
		require.Equal(t, ctx, got)
		require.Equal(t, in.JSON, input.JSON)
		require.Equal(t, "__code__", input.Path)
		return "true", nil
	}})
	require.NoError(t, err)
	require.Nil(t, p.Body.Bind(ctx))
	got, err := p.ToolCallArguments.Bind(ctx)(in)
	require.NoError(t, err)
	require.JSONEq(t, `{"keep":"x","replace":false,"empty":"","meta":{"id":9007199254740993},"__code__":"true"}`, got)
}
