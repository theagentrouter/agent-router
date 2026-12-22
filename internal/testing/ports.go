// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package internaltesting

import (
	"context"
	"crypto/rand"
	"fmt"
	"math/big"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
)

// minTestPort and maxTestPort bound the ports RequireListeners returns. They sit below the
// ephemeral port ranges (32768+ on Linux, 49152+ on macOS), so the OS never assigns them to
// outgoing connections or other sockets that bind port 0.
const (
	minTestPort = 10000
	maxTestPort = 32767
)

// RequireListeners binds count TCP ports and holds them open until the test ends.
func RequireListeners(t testing.TB, count int) []net.Listener {
	t.Helper()
	return requireListenersInRange(t, count, minTestPort, maxTestPort)
}

// RequireListener binds one TCP port on all interfaces and registers cleanup.
// Unlike RequireListeners, it uses OS-assigned ephemeral ports (port 0).
func RequireListener(t testing.TB) net.Listener {
	t.Helper()
	lis, err := net.Listen("tcp", ":0") //nolint:gosec // G102: tests bind all interfaces for Docker.
	require.NoError(t, err)
	t.Cleanup(func() { lis.Close() })
	return lis
}

// ListenerPort returns the port lis is bound to.
func ListenerPort(lis net.Listener) int {
	return lis.Addr().(*net.TCPAddr).Port
}

func requireListenersInRange(t testing.TB, count, first, last int) []net.Listener {
	t.Helper()

	size := last - first + 1
	offset, err := rand.Int(rand.Reader, big.NewInt(int64(size)))
	require.NoError(t, err)

	listeners := make([]net.Listener, 0, count)
	for i := 0; i < size && len(listeners) < count; i++ {
		port := first + (int(offset.Int64())+i)%size
		lc := net.ListenConfig{}
		lis, err := lc.Listen(context.Background(), "tcp", fmt.Sprintf(":%d", port))
		if err != nil {
			continue // In use.
		}
		t.Cleanup(func() { lis.Close() })
		listeners = append(listeners, lis)
	}
	require.Len(t, listeners, count, "not enough free ports in [%d, %d]", first, last)
	return listeners
}
