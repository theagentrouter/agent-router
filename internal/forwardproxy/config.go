// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

// Package forwardproxy parses GatewayConfig settings for reconciliation and xDS translation.
package forwardproxy

import (
	"net/netip"
	"regexp"
	"strings"
)

type Matcher struct {
	BypassAll bool
	networks  []netip.Prefix
	domains   []string
}

var (
	domainName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?([.][a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)
	ipLike     = regexp.MustCompile(`^[0-9]+([.][0-9]+){3,}$`)
)

// ParseNoProxy reports all invalid entries, including those following a wildcard.
func ParseNoProxy(entries []string) (*Matcher, []string) {
	m := &Matcher{}
	var invalid []string
	for _, entry := range entries {
		switch {
		case entry == "*":
			m.BypassAll = true
		case strings.Contains(entry, "/"):
			if network, err := netip.ParsePrefix(entry); err == nil && !network.Addr().Is4In6() {
				m.networks = append(m.networks, network)
			} else {
				invalid = append(invalid, entry)
			}
		default:
			if ip, err := netip.ParseAddr(entry); err == nil && ip.Zone() == "" && !ip.Is4In6() {
				m.networks = append(m.networks, netip.PrefixFrom(ip, ip.BitLen()))
				continue
			}
			domain := strings.TrimPrefix(strings.ToLower(entry), ".")
			if !domainName.MatchString(domain) || ipLike.MatchString(domain) {
				invalid = append(invalid, entry)
				continue
			}
			m.domains = append(m.domains, domain)
		}
	}
	return m, invalid
}

// Matches checks the literal socket address and the upstream hostname independently.
func (m *Matcher) Matches(address, hostname string) bool {
	if m.BypassAll {
		return true
	}
	if ip, err := netip.ParseAddr(address); err == nil {
		for _, network := range m.networks {
			if network.Contains(ip) {
				return true
			}
		}
	}
	hostname = strings.ToLower(hostname)
	for _, domain := range m.domains {
		if hostname == domain || strings.HasSuffix(hostname, "."+domain) {
			return true
		}
	}
	return false
}
