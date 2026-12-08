// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package vcr

import (
	_ "embed"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/tests/internal/dataplaneenv"
	"github.com/envoyproxy/ai-gateway/tests/internal/testopenai"
)

//go:embed envoy.yaml
var envoyConfig string

//go:embed extproc.yaml
var extprocConfig string

func startTestEnvironment(t *testing.T, extprocEnv []string) *dataplaneenv.TestEnvironment {
	return dataplaneenv.StartTestEnvironment(t,
		requireUpstream, map[string]int{"upstream": 11434}, nil,
		extprocConfig, extprocEnv, envoyConfig, true, false, 120*time.Second,
	)
}

func requireUpstream(t testing.TB, out io.Writer, listeners map[string]net.Listener) {
	openAIServer, err := testopenai.NewServer(out, listeners["upstream"])
	require.NoError(t, err, "failed to create test OpenAI server")
	t.Cleanup(openAIServer.Close)
}

// TestMain sets up the test environment once for all tests.
func TestMain(m *testing.M) {
	// Run tests.
	os.Exit(m.Run())
}
