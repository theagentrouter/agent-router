// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync/atomic"

	"github.com/tidwall/gjson"
)

// One allowance per translated list, shared across all pages and backends.
// Charge even discarded pages and SSE progress. Per-backend limits alone
// leave the retained results proportional to the number of backends.
const (
	maxCatalogBytes = 16 << 20
	maxCatalogItems = 16 << 10
)

var errCatalogLimit = errors.New("translated catalog limit exceeded")

type catalogBudget struct {
	bytes  atomic.Int64
	items  atomic.Int64
	cancel context.CancelCauseFunc
}

func newCatalogBudget(ctx context.Context) (context.Context, *catalogBudget) {
	ctx, cancel := context.WithCancelCause(ctx)
	b := &catalogBudget{cancel: cancel}
	b.bytes.Store(maxCatalogBytes)
	b.items.Store(maxCatalogItems)
	return ctx, b
}

type catalogBody struct {
	io.ReadCloser
	budget *catalogBudget
}

func (r catalogBody) Read(p []byte) (int, error) {
	left := r.budget.bytes.Load()
	if left < 0 {
		return 0, errCatalogLimit
	}
	// Probe for EOF at the exact boundary. Concurrent reads may finish
	// together, but no over-budget chunk reaches a decoder.
	n, err := r.ReadCloser.Read(p[:min(int64(len(p)), left+1)])
	if r.budget.bytes.Add(-int64(n)) < 0 {
		r.budget.cancel(errCatalogLimit)
		return 0, errCatalogLimit
	}
	return n, err
}

// Count before allocating SDK objects. Check the decoded length too, so
// a disagreement between parsers can never add uncharged items.
func (b *catalogBudget) count(raw []byte) (int, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '[' {
		return 0, errors.New("expected a catalog array")
	}
	n := gjson.GetBytes(raw, "#").Int()
	if b.items.Add(-n) < 0 {
		b.cancel(errCatalogLimit)
		return 0, errCatalogLimit
	}
	return int(n), nil
}
