// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package e2elib

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGatewaySnapshot(t *testing.T) {
	const old = "old-uid\t2026-12-16T10:00:00Z\tpod=old phase=Running ready=False init=[] containers=[envoy shutdown-manager]\n"
	const current = "new-uid\t\tpod=new phase=Running ready=True init=[ai-gateway-extproc] containers=[envoy shutdown-manager]\n"
	const hook = "spec.containers{shutdown-manager}"
	const selector = "app=gateway"
	unavailable := errors.New("private error text")
	for _, tc := range []struct {
		name, pods, events string
		podErr, eventErr   error
		want               string
		eventCalls         int
	}{
		{name: "no matches", want: "no matching pods"},
		{name: "unavailable", pods: "private", podErr: unavailable, want: "pod list unavailable"},
		{name: "malformed", pods: "private", want: "malformed pod row"},
		{name: "native sidecar", pods: current, want: "init=[ai-gateway-extproc]"},
		{name: "overlap", pods: old + current, events: hook + " private", want: "FailedPreStopHook=" + hook + "\nuid=new-uid pod=new", eventCalls: 1},
		{name: "missing events", pods: old, events: "private", eventErr: unavailable, want: "deleteBy=2026-12-16T10:00:00Z hookEvents=unavailable", eventCalls: 1},
		{name: "bounded", pods: strings.Repeat(old, 100), events: strings.Repeat(hook+" ", 100), want: "additional pods omitted", eventCalls: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var lists, events int
			got := gatewaySnapshot(selector, func(resource, filter, format string) (string, error) {
				if resource == "pods" {
					lists++
					require.Equal(t, "--selector="+selector, filter)
					require.Equal(t, gatewayPodDetails, format)
					return tc.pods, tc.podErr
				}
				events++
				require.Equal(t, "events", resource)
				require.Equal(t, "--field-selector=involvedObject.uid=old-uid,reason=FailedPreStopHook", filter)
				return tc.events, tc.eventErr
			})
			require.Equal(t, 1, lists)
			require.Equal(t, tc.eventCalls, events)
			require.Contains(t, got, tc.want)
			require.NotContains(t, got, "private")
			require.Less(t, len(got), 4096)
		})
	}
}

func TestGatewaySnapshotDeletingPods(t *testing.T) {
	const deadline = "2026-12-16T10:00:00Z"
	const first = "pod=old phase=Running ready=False init=[] containers=[envoy shutdown-manager]"
	const second = "pod=other phase=Pending ready=False init=[shutdown-manager] containers=[envoy]"
	const rows = "old-uid\t" + deadline + "\t" + first + "\nother-uid\t" + deadline + "\t" + second + "\n"
	got := gatewaySnapshot("app=gateway", func(resource, filter, _ string) (string, error) {
		if resource == "pods" {
			return rows, nil
		}
		require.Equal(t, "events", resource)
		if filter == "--field-selector=involvedObject.uid=old-uid,reason=FailedPreStopHook" {
			return "spec.containers{envoy} spec.containers{unrelated}", nil
		}
		require.Equal(t, "--field-selector=involvedObject.uid=other-uid,reason=FailedPreStopHook", filter)
		return "spec.initContainers{shutdown-manager}", nil
	})
	require.Equal(t, "uid=old-uid "+first+" deleteBy="+deadline+" FailedPreStopHook=spec.containers{envoy}\n"+
		"uid=other-uid "+second+" deleteBy="+deadline+" FailedPreStopHook=spec.initContainers{shutdown-manager}", got)
}

func TestGatewaySnapshotLongRow(t *testing.T) {
	details := "pod=long containers=[" + strings.Repeat("sidecar ", 80) + "tail]"
	got := gatewaySnapshot("app=gateway", func(resource, _, _ string) (string, error) {
		require.Equal(t, "pods", resource)
		return "uid1\t\t" + details + "\nuid2\t\tpod=next\n", nil
	})
	require.Equal(t, "uid=uid1 "+details[:512]+"...\nuid=uid2 pod=next", got)
}
