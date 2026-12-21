// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package responsemutator

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"syscall"
	"time"

	"github.com/tidwall/gjson"

	"github.com/envoyproxy/ai-gateway/internal/json"
)

const maxLookupResponse = 64 << 10

// Check the IP selected by the dialer, including addresses returned by DNS.
// Cluster services can have private IPs. Do not reach the local process or
// link-local metadata services, use environment proxies, or follow redirects.
var lookupClient = &http.Client{
	Transport: &http.Transport{
		DialContext:            (&net.Dialer{Control: checkDestination}).DialContext,
		IdleConnTimeout:        90 * time.Second,
		MaxResponseHeaderBytes: maxLookupResponse,
	},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func checkDestination(_, address string, _ syscall.RawConn) error {
	addr, err := netip.ParseAddrPort(address)
	if err != nil || !addr.Addr().Unmap().IsGlobalUnicast() {
		return errors.New("invalid HTTP lookup destination")
	}
	return nil
}

type lookup struct {
	client             *http.Client
	method, url, field string
	timeout            time.Duration
}

func compileLookup(cfg HTTPRequest) (*lookup, error) {
	u, err := url.Parse(cfg.URL)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Fragment != "" {
		return nil, errors.New("expected an absolute HTTP(S) URL without credentials or fragment")
	}
	if cfg.ResponseField == "" {
		return nil, errors.New("missing HTTP response field")
	}
	if cfg.Method == "" {
		cfg.Method = http.MethodPost
	}
	if cfg.Method != http.MethodPost && cfg.Method != http.MethodGet {
		return nil, errors.New("unsupported HTTP lookup method")
	}
	timeout := 3 * time.Second
	if cfg.Timeout != "" {
		timeout, err = time.ParseDuration(cfg.Timeout)
		if err != nil || timeout <= 0 {
			return nil, errors.New("invalid HTTP lookup timeout")
		}
	}
	return &lookup{client: lookupClient, method: cfg.Method, url: cfg.URL, field: cfg.ResponseField, timeout: timeout}, nil
}

func (l *lookup) fetch(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, l.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, l.method, l.url, nil)
	if err != nil {
		return "", errors.New("invalid HTTP lookup request")
	}
	resp, err := l.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		// Transport errors can include the URL or response content.
		return "", errors.New("HTTP lookup failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", errors.New("unsuccessful HTTP lookup status")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxLookupResponse+1))
	if err != nil || len(body) > maxLookupResponse || !json.ValidStrict(body) {
		return "", errors.New("invalid or oversized HTTP lookup response")
	}
	// Match a literal top-level key, including names with dots.
	result := gjson.ParseBytes(body)
	if result.IsObject() {
		var field gjson.Result
		result.ForEach(func(k, v gjson.Result) bool {
			if k.Str != l.field {
				return true
			}
			field = v
			return false
		})
		if field.Type == gjson.String {
			return field.Str, ctx.Err()
		}
	}
	return "", errors.New("expected a string field in the HTTP lookup response")
}
