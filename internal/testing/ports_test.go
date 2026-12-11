// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package internaltesting

import (
	"net"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRequireListeners(t *testing.T) {
	listeners := RequireListeners(t, 6)
	require.Len(t, listeners, 6)

	seen := make(map[string]bool, len(listeners))
	for _, lis := range listeners {
		addr := lis.Addr().String()
		require.False(t, seen[addr], "address %s returned twice", addr)
		seen[addr] = true
		port := ListenerPort(lis)
		require.GreaterOrEqual(t, port, minTestPort)
		require.LessOrEqual(t, port, maxTestPort)
		conn, err := net.Dial("tcp", addr)
		require.NoError(t, err)
		conn.Close()
	}
}

func TestRequireListenersInRange_skipsPortInUse(t *testing.T) {
	busy := RequireListeners(t, 1)[0]
	busyPort := ListenerPort(busy)

	got := requireListenersInRange(t, 1, busyPort, busyPort+1)
	require.Equal(t, busyPort+1, ListenerPort(got[0]))
}

func TestRequireListener(t *testing.T) {
	lis := RequireListener(t)
	conn, err := net.Dial("tcp", lis.Addr().String())
	require.NoError(t, err)
	conn.Close()
}

func TestListenerPort(t *testing.T) {
	lis := RequireListeners(t, 1)[0]
	_, portStr, err := net.SplitHostPort(lis.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)
	require.Equal(t, port, ListenerPort(lis))
}
