// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package vcr

import (
	"bufio"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/tests/internal/dataplaneenv"
	"github.com/envoyproxy/ai-gateway/tests/internal/testopenai"
)

type accessLogLine struct {
	SessionID         string `json:"session.id"`
	BackendName       string `json:"backend_name"`
	ModelNameOverride string `json:"model_name_override"`
}

func findAccessLogLine(t *testing.T, env *dataplaneenv.TestEnvironment, sessionID string) accessLogLine {
	var found accessLogLine
	require.Eventually(t, func() bool {
		scanner := bufio.NewScanner(strings.NewReader(env.EnvoyStdout()))
		for scanner.Scan() {
			var line accessLogLine
			if err := json.Unmarshal(scanner.Bytes(), &line); err != nil {
				continue
			}
			if line.SessionID == sessionID {
				found = line
				return true
			}
		}
		return false
	}, 15*time.Second, 500*time.Millisecond)
	return found
}

func TestAccessLogSessionID(t *testing.T) {
	env := dataplaneenv.StartTestEnvironment(t,
		requireUpstream, map[string]int{"upstream": 11434}, nil,
		extprocConfig, nil, envoyConfig, true, false, 120*time.Second,
	)
	listenerPort := env.EnvoyListenerPort()

	req, err := testopenai.NewRequest(t.Context(), fmt.Sprintf("http://localhost:%d", listenerPort), testopenai.CassetteChatBasic)
	require.NoError(t, err)
	req.Header.Set("agent-session-id", "session-123")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	findAccessLogLine(t, env, "session-123")
}

func TestAccessLogBackendIdentity(t *testing.T) {
	env := dataplaneenv.StartTestEnvironment(t,
		requireUpstream, map[string]int{"upstream": 11434},
		extprocConfig, nil, envoyConfig, true, false, 120*time.Second,
	)
	listenerPort := env.EnvoyListenerPort()

	req, err := testopenai.NewRequest(t.Context(), fmt.Sprintf("http://localhost:%d", listenerPort), testopenai.CassetteChatBadRequest)
	require.NoError(t, err)
	// envoy.yaml routes this to the openai-chat-override backend, which overrides the model to gpt-5-nano.
	req.Header.Set("x-test-backend", "openai-chat-override")
	replaceRequestModel(t, req, "gpt-5")
	req.Header.Set("agent-session-id", "backend-identity")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)

	line := findAccessLogLine(t, env, "backend-identity")
	require.Equal(t, "openai-chat-override", line.BackendName)
	require.Equal(t, "gpt-5-nano", line.ModelNameOverride)
}
