// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package e2elib

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGatewayPodsReady(t *testing.T) {
	const ready = "envoy-a\t\tTrue\tai-gateway-extproc envoy shutdown-manager\n"
	const withoutSidecar = "envoy-b\t\tTrue\t envoy shutdown-manager\n"
	const readyTerminating = "envoy-c\t2026-11-12T02:53:59Z\tTrue\tai-gateway-extproc envoy shutdown-manager\n"
	const lookalike = "envoy-d\t\tTrue\t not-ai-gateway-extproc envoy shutdown-manager\n"
	const starting = "envoy-e\t\tFalse\tai-gateway-extproc envoy shutdown-manager\n"
	const noReadyCondition = "envoy-f\t\t\tai-gateway-extproc envoy shutdown-manager\n"

	for _, tc := range []struct {
		name   string
		output string
		errMsg string
	}{
		{name: "one ready pod", output: ready},
		{name: "two ready pods", output: ready + "envoy-g\t\tTrue\tai-gateway-extproc envoy\n"},
		{name: "no pods", output: "", errMsg: "no gateway pod found"},
		{name: "pod has no sidecar", output: withoutSidecar, errMsg: "pod envoy-b has no ai-gateway-extproc container"},
		{name: "old pod still serving during rollout", output: ready + withoutSidecar, errMsg: "pod envoy-b has no"},
		{name: "ready pod terminating during rollout", output: readyTerminating + ready, errMsg: "pod envoy-c is terminating"},
		{name: "pod not ready yet", output: starting, errMsg: "pod envoy-e is not Ready"},
		{name: "pod without a Ready condition", output: noReadyCondition, errMsg: "pod envoy-f is not Ready"},
		{name: "container name is a superstring", output: lookalike, errMsg: "pod envoy-d has no"},
		{name: "malformed listing", output: "garbage\n", errMsg: "unexpected pod listing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := gatewayPodsReady(tc.output)
			if tc.errMsg == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.errMsg)
		})
	}
}
