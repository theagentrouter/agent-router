// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package main

import (
	"bytes"
	_ "embed"
	"fmt"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"
)

const errStandaloneUnsupported = " is not supported by aigw run: Envoy Gateway cannot load it in standalone mode, " +
	"so remove it or run Agent Router on Kubernetes"

//go:embed testdata/consistent_hash_btp.yaml
var consistentHashBTPConfig string

func TestRunCmdContext_writeEnvoyResourcesAndRunExtProc_consistentHash(t *testing.T) {
	runCtx := &runCmdContext{
		envoyGatewayResourcesOut: &bytes.Buffer{},
		stderrLogger:             slog.New(slog.DiscardHandler),
		stderr:                   io.Discard,
		tmpdir:                   t.TempDir(),
	}
	_, _, _, err := runCtx.writeEnvoyResourcesAndRunExtProc(t.Context(), consistentHashBTPConfig)
	require.EqualError(t, err, "BackendTrafficPolicy default/repro: spec.loadBalancer.consistentHash"+errStandaloneUnsupported)
}

// envoyGatewayYAML returns an Envoy Gateway resource of the given kind named ns/name with the given spec.
func envoyGatewayYAML(kind, spec string) string {
	return fmt.Sprintf("apiVersion: gateway.envoyproxy.io/v1alpha1\nkind: %s\nmetadata:\n  name: name\n  namespace: ns\nspec:\n%s", kind, spec)
}

func TestCheckStandaloneSupported(t *testing.T) {
	for _, tc := range []struct {
		name    string
		input   string
		expPath string
	}{
		{
			name: "consistent hash without tableSize",
			input: envoyGatewayYAML("BackendTrafficPolicy", `
  loadBalancer:
    type: ConsistentHash
    consistentHash:
      type: SourceIP
`),
			expPath: "BackendTrafficPolicy ns/name: spec.loadBalancer.consistentHash",
		},
		{
			name: "rate limit cost number",
			input: envoyGatewayYAML("BackendTrafficPolicy", `
  rateLimit:
    type: Global
    global:
      rules:
      - limit:
          requests: 10
          unit: Minute
      - limit:
          requests: 10
          unit: Minute
        cost:
          request:
            from: Number
            number: 2
`),
			expPath: "BackendTrafficPolicy ns/name: spec.rateLimit.global.rules[1].cost.request.number",
		},
		{
			name: "consistent hash in ext auth backend settings",
			input: envoyGatewayYAML("SecurityPolicy", `
  extAuth:
    grpc:
      backendRefs:
      - name: auth
        port: 9000
      backendSettings:
        loadBalancer:
          type: ConsistentHash
          consistentHash:
            type: SourceIP
`),
			expPath: "SecurityPolicy ns/name: spec.extAuth.grpc.backendSettings.loadBalancer.consistentHash",
		},
		{
			name: "supported load balancer and retry",
			input: envoyGatewayYAML("BackendTrafficPolicy", `
  loadBalancer:
    type: RoundRobin
  retry:
    numRetries: 3
`),
		},
		{
			name: "resource quantities",
			input: envoyGatewayYAML("EnvoyProxy", `
  provider:
    type: Kubernetes
    kubernetes:
      envoyDeployment:
        container:
          resources:
            limits:
              memory: 1Gi
`),
		},
		{
			name:  "unknown kind",
			input: "apiVersion: example.com/v1\nkind: Unknown\nmetadata:\n  name: u\nspec:\n  number: 1\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkStandaloneSupported([]byte(tc.input))
			if tc.expPath == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.expPath+errStandaloneUnsupported)
			}
		})
	}
}
