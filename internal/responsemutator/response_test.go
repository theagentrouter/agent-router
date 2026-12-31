// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package responsemutator

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	"github.com/envoyproxy/ai-gateway/internal/json"
)

func TestCompile(t *testing.T) {
	for _, cfg := range []*Config{nil, {}, {ToolCallArguments: Fields{Set: []Field{}}}} {
		p, err := Compile(cfg)
		require.NoError(t, err)
		require.Nil(t, p)
	}
	for _, f := range []Field{
		{Path: "x.y", Value: ptr.To("1")},
		{Path: "id"},
		{Path: "id", Value: ptr.To("1"), ValueFrom: &Source{RequestHeader: "request"}},
		{Path: "id", ValueFrom: &Source{}},
		{Path: "id", ValueFrom: &Source{HTTP: &HTTPRequest{}, RequestHeader: "request"}},
		{Path: "id", ValueFrom: &Source{RequestHeader: "bad name"}},
	} {
		_, err := Compile(&Config{ToolCallArguments: Fields{Set: []Field{f}}})
		require.Error(t, err)
	}
	_, err := Compile(&Config{Fields: Fields{Remove: []string{"nested.path"}}})
	require.Error(t, err)
}

func testFields() Fields {
	return Fields{Remove: []string{"drop", "ticket"}, Set: []Field{
		{Path: "flag", Value: ptr.To("false")},
		{Path: "empty", Value: ptr.To("")},
		{Path: "meta", Value: ptr.To(`{"id":9007199254740993}`)},
		{Path: "ticket", ValueFrom: &Source{RequestHeader: "X-Id"}},
	}}
}

func TestStreamEverySplit(t *testing.T) {
	plan, err := Compile(&Config{ToolCallArguments: testFields()})
	require.NoError(t, err)
	require.Nil(t, plan.Body.Bind(t.Context(), nil))
	m := plan.ToolCallArguments.Bind(t.Context(), map[string]string{"x-id": "true"})
	for _, raw := range []string{
		`{}`, ` { "ticket" : "old", "a": 9007199254740993, "drop": 42 } `,
		`{"array":[true,false,null,-1.7e+100,{"ticket":"keep"}],"ticket":[{"k":"old"}]}`,
		`{"\u0074icket":null,"n":"\\\"}],{","v":"\ud83d\ude03","":1}`,
		`{"drop":{"nested":["old"]},"key":"value","flag":true,"x":{}}`,
	} {
		want, err := m.Arguments(raw)
		require.NoError(t, err)
		require.Contains(t, want, `"ticket":"true"`)
		require.Contains(t, want, `"meta":{"id":9007199254740993}`)
		require.Contains(t, want, `"empty":""`)
		require.Contains(t, want, `"flag":false`)
		for i := 0; i <= len(strings.TrimRight(raw, " ")); i++ {
			var s Stream
			first, done, err := s.Feed(m, raw[:i])
			require.NoError(t, err)
			require.NotContains(t, first, "old")
			if !done {
				last, complete, err := s.Feed(m, raw[i:])
				require.NoError(t, err, "split %d", i)
				require.True(t, complete)
				first += last
			}
			require.True(t, json.ValidStrict([]byte(first)), first)
			require.JSONEq(t, want, first, "split %d", i)
		}
	}
}

func TestArgumentPrefixes(t *testing.T) {
	plan, err := Compile(&Config{ToolCallArguments: Fields{Remove: []string{"drop"}}})
	require.NoError(t, err)
	m := plan.ToolCallArguments.Bind(t.Context(), nil)
	var s Stream
	for _, tc := range []struct{ part, want string }{
		{`{"ci`, "{"},
		{`ty":"上`, `"city":"上`},
		{`海","options":{"n":`, `海","options":{"n":`},
		{`1.25e`, `1.25e`},
		{`+6,"drop":"keep"}`, `+6,"drop":"keep"}`},
		{`,"\u0064ro`, ""},
		{`p":{"hidden":[1,2,`, ""},
		{`{"x":"secret"}]},`, ""},
		{`"q":"value`, `,"q":"value`},
		{`"}`, `"}`},
	} {
		out, _, err := s.Feed(m, tc.part)
		require.NoError(t, err)
		require.Equal(t, tc.want, out)
	}
}

func TestFailedArguments(t *testing.T) {
	p, err := Compile(&Config{ToolCallArguments: testFields()})
	require.NoError(t, err)
	m := p.ToolCallArguments.Bind(t.Context(), nil)
	for _, raw := range []string{`[]`, `{"a":1,}`, `{"a":1,"a":2}`, `{"ticket":1,"\u0074icket":2}`, `{"a":{"v":2,"v":1}}`, `{"q":"\ud800"}`, `{"x":-01}`, `{} extra`, `{}{}`} {
		var s Stream
		_, _, err = s.Feed(m, raw)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "missing request header")
		_, err = m.Arguments(raw)
		require.ErrorContains(t, err, "expected function arguments")
	}
	var s Stream
	got, done, err := s.Feed(m, `{"n":1`)
	require.NoError(t, err)
	require.False(t, done)
	require.Equal(t, `{"n":1`, got)
	got, done, err = s.Feed(m, "}")
	require.ErrorContains(t, err, "missing request header")
	require.False(t, done)
	require.Empty(t, got)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = p.ToolCallArguments.Bind(ctx, nil).Apply("{}")
	require.ErrorIs(t, err, context.Canceled)
}

func BenchmarkStreamArguments(b *testing.B) {
	p, err := Compile(&Config{ToolCallArguments: testFields()})
	require.NoError(b, err)
	m := p.ToolCallArguments.Bind(b.Context(), map[string]string{"x-id": "request"})
	raw := `{"text":"` + strings.Repeat("x", 64<<10) + `","list":[` + strings.Repeat(`{"id":1},`, 512) + `{}]}`
	for name, size := range map[string]int{"one": len(raw), "1KiB": 1024, "byte": 1} {
		b.Run(name, func(b *testing.B) {
			b.SetBytes(int64(len(raw)))
			b.ReportAllocs()
			for b.Loop() {
				var s Stream
				for i := 0; i < len(raw); i += size {
					if _, _, err := s.Feed(m, raw[i:min(i+size, len(raw))]); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}
