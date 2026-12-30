// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package e2e

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/tests/internal/e2elib"
	"github.com/envoyproxy/ai-gateway/tests/internal/testupstreamlib"
)

// getBackendModelQuotaUsage retrieves the current quota counter value from Redis
// for an exact (backendName, modelName) pair.
// The key pattern is: ai-gateway-quota_backend_name_{backend}_model_name_override_{model}_{timestamp}
func getBackendModelQuotaUsage(t *testing.T, backendName, modelName string) (int, bool) {
	t.Helper()
	pattern := fmt.Sprintf("ai-gateway-quota_backend_name_%s_model_name_override_%s_*", backendName, modelName)
	keys := redisExec(t, "KEYS", pattern)
	if keys == "" {
		return 0, false
	}
	key := strings.TrimSpace(strings.Split(keys, "\n")[0])
	val := redisExec(t, "GET", key)
	if val == "" {
		return 0, false
	}
	n, err := strconv.Atoi(val)
	require.NoError(t, err, "failed to parse quota counter value for %s/%s: %q", backendName, modelName, val)
	return n, true
}

// requireBackendModelQuotaUsage polls Redis until the quota counter for the exact
// (backendName, modelName) pair reaches expected.
func requireBackendModelQuotaUsage(t *testing.T, backendName, modelName string, expected int) {
	t.Helper()
	require.Eventually(t, func() bool {
		usage, ok := getBackendModelQuotaUsage(t, backendName, modelName)
		return ok && usage == expected
	}, 30*time.Second, 500*time.Millisecond,
		"quota counter for backend %q model %q did not reach expected value %d", backendName, modelName, expected)
}

// requireBackendModelQuotaZero asserts that the quota counter for the exact
// (backendName, modelName) pair is absent or zero.
func requireBackendModelQuotaZero(t *testing.T, backendName, modelName string) {
	t.Helper()
	usage, ok := getBackendModelQuotaUsage(t, backendName, modelName)
	require.True(t, !ok || usage == 0,
		"expected zero/absent quota counter for backend %q model %q, got %d", backendName, modelName, usage)
}

// Test_Examples_BackendQuotaFailoverDynamicMetadata verifies that multi-backend
// quota-aware failover works with QuotaPolicy fromMetadata dynamic limits
// (envoyproxy/ratelimit#1295) and that a zero dynamic limit suspends traffic
// (envoyproxy/ratelimit#1340).
func Test_Examples_BackendQuotaFailoverDynamicMetadata(t *testing.T) {
	if e2elib.EnvoyGatewayVersion() != e2elib.EnvoyGatewayLatestVersion || !e2elib.EnvoyGatewaySupportsLimitFromMetadata() {
		t.Skipf("dynamic quota failover needs latest Envoy Gateway (%s) with fromMetadata support, have %s",
			e2elib.EnvoyGatewayLatestVersion, e2elib.EnvoyGatewayVersion())
	}

	const (
		redisManifest     = "../../examples/token_ratelimit/redis.yaml"
		ratelimitManifest = "testdata/ai_gateway_ratelimit.yaml"
		manifest          = "testdata/backend_quota_failover_dynamic_metadata.yaml"
		routeModel        = "quota-dyn-failover-model"
		backendA          = "default/backend-dyn-failover-a"
		backendB          = "default/backend-dyn-failover-b"
		modelA            = "quota-dyn-failover-a"
		modelB            = "quota-dyn-failover-b"
		egSelector        = "gateway.envoyproxy.io/owning-gateway-name=envoy-ai-gateway-quota-dyn-failover"
	)

	require.NoError(t, e2elib.KubectlApplyManifest(t.Context(), redisManifest))
	t.Cleanup(func() {
		_ = e2elib.KubectlDeleteManifest(context.Background(), redisManifest)
	})
	e2elib.RequireWaitForPodReady(t, "redis-system", "app=redis")

	require.NoError(t, e2elib.KubectlApplyManifest(t.Context(), ratelimitManifest))
	t.Cleanup(func() {
		_ = e2elib.KubectlDeleteManifest(context.Background(), ratelimitManifest)
	})
	require.NoError(t, e2elib.KubectlRestartDeployment(t.Context(), e2elib.EnvoyGatewayNamespace, "envoy-ai-gateway-ratelimit"))
	require.NoError(t, e2elib.Kubectl(t.Context(), "rollout", "status",
		"deployment/envoy-ai-gateway-ratelimit", "-n", e2elib.EnvoyGatewayNamespace, "--timeout=2m").Run())

	require.NoError(t, e2elib.KubectlApplyManifest(t.Context(), manifest))
	t.Cleanup(func() {
		_ = e2elib.KubectlDeleteManifest(context.Background(), manifest)
	})

	e2elib.RequireWaitForGatewayPodReady(t, egSelector)
	e2elib.RequireWaitForPodReady(t, "default", "app=ext-auth-server-dyn-failover")
	e2elib.RequireWaitForPodReady(t, "default", "app=backend-dyn-failover-a")
	e2elib.RequireWaitForPodReady(t, "default", "app=backend-dyn-failover-b")

	flushQuotaKeys(t)

	doRequest := func(tier string, totalTokens int) (int, string, error) {
		fwd := e2elib.RequireNewHTTPPortForwarder(t, e2elib.EnvoyGatewayNamespace, egSelector, e2elib.EnvoyGatewayDefaultServicePort)
		defer fwd.Kill()

		requestBody := fmt.Sprintf(`{"messages":[{"role":"user","content":"Say this is a test"}],"model":"%s"}`, routeModel)
		fakeResponseBody := fmt.Sprintf(
			`{"choices":[{"message":{"content":"This is a test.","role":"assistant"}}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":%d}}`,
			totalTokens,
		)
		req, err := http.NewRequest(http.MethodPut, fwd.Address()+"/v1/chat/completions", strings.NewReader(requestBody))
		if err != nil {
			return 0, "", err
		}
		req.Header.Set(testupstreamlib.ResponseBodyHeaderKey, base64.StdEncoding.EncodeToString([]byte(fakeResponseBody)))
		req.Header.Set(testupstreamlib.ExpectedPathHeaderKey, base64.StdEncoding.EncodeToString([]byte("/v1/chat/completions")))
		req.Header.Set("x-tenant-tier", tier)
		req.Header.Set("Host", "openai.com")

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, "", err
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return resp.StatusCode, "", err
		}
		backendID := resp.Header.Get("testupstream-id")
		t.Logf("dynamic failover request tier=%q total_tokens=%d status=%d backend=%q body=%s",
			tier, totalTokens, resp.StatusCode, backendID, strings.TrimSpace(string(body)))
		return resp.StatusCode, backendID, nil
	}

	// 1. First request (dynamic limit=5, charges 7) lands on priority-0 backend-a
	//    and exhausts its dynamic quota.
	t.Run("primary backend serves until its dynamic limit is exhausted", func(t *testing.T) {
		status, backend, err := doRequest("dynamic", 7)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, "backend-dyn-failover-a", backend)
		requireBackendModelQuotaUsage(t, backendA, modelA, 7)
		requireBackendModelQuotaZero(t, backendB, modelB)
	})

	// 2. With backend-a exhausted under fromMetadata, the very next request must
	//    preserve quota mode, receive passedBackends=[backend-b], and fail over
	//    immediately to priority-1 backend-b without a premature 429.
	t.Run("fails over to secondary backend under fromMetadata when primary is exhausted", func(t *testing.T) {
		status, backend, err := doRequest("dynamic", 9)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, "backend-dyn-failover-b", backend)
		requireBackendModelQuotaUsage(t, backendA, modelA, 7)
		requireBackendModelQuotaUsage(t, backendB, modelB, 9)
	})

	// 3. With both quota groups exhausted, the very next request must return 429
	//    and leave both backend/model counters unchanged.
	t.Run("returns 429 once all dynamic quota backends are exhausted", func(t *testing.T) {
		status, _, err := doRequest("dynamic", 7)
		require.NoError(t, err)
		require.Equal(t, http.StatusTooManyRequests, status)
		requireBackendModelQuotaUsage(t, backendA, modelA, 7)
		requireBackendModelQuotaUsage(t, backendB, modelB, 9)
	})

	// 4. Zero-limit control (envoyproxy/ratelimit#1340): with fresh Redis counters,
	//    the very first request with requests_per_unit=0 must return 429 and record
	//    zero usage on both backends rather than falling back to the 2000 baseline.
	t.Run("zero-limit dynamic override denies traffic", func(t *testing.T) {
		flushQuotaKeys(t)
		status, _, err := doRequest("suspended", 1)
		require.NoError(t, err)
		require.Equal(t, http.StatusTooManyRequests, status)
		require.Never(t, func() bool {
			usageA, okA := getBackendModelQuotaUsage(t, backendA, modelA)
			usageB, okB := getBackendModelQuotaUsage(t, backendB, modelB)
			return (okA && usageA > 0) || (okB && usageB > 0)
		}, 3*time.Second, 500*time.Millisecond,
			"expected zero quota usage on both backends after zero-limit dynamic override")
	})
}
