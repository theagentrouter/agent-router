// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package e2eupgrade

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/envoyproxy/ai-gateway/tests/internal/testupstreamlib"
)

func TestReplacementServed(t *testing.T) {
	const first, second, third = "10.0.0.1", "10.0.0.2", "10.0.0.3"
	pod := func(uid types.UID, ip, tag, marker string) corev1.Pod {
		var p corev1.Pod
		p.UID, p.Status.PodIP = uid, ip
		if marker != "" {
			p.Annotations = map[string]string{"upgrade-timestamp": marker}
		}
		if tag != "" {
			p.Spec.Containers = []corev1.Container{{Name: "ai-gateway-extproc", Image: extProcImagePrefix + tag}}
		}
		return p
	}
	old := pod("a", first, upgradeFromVersion, "")
	current := pod("a", first, "latest", "")
	next := pod("b", second, "latest", "roll")
	other := pod("c", third, "latest", "stale")
	native := next.DeepCopy()
	native.Spec.InitContainers, native.Spec.Containers = native.Spec.Containers, nil
	always := corev1.ContainerRestartPolicyAlways
	sidecar := native.DeepCopy()
	sidecar.Spec.InitContainers[0].RestartPolicy = &always
	one := map[string]bool{first: true}
	two := map[string]bool{second: true}
	both := map[string]bool{first: true, second: true}
	release := []corev1.Pod{old}
	local := []corev1.Pod{current}
	end := []corev1.Pod{next}
	for _, tc := range []struct {
		name, rollout   string
		before, after   []corev1.Pod
		initial, served map[string]bool
		wantErr         string
	}{
		{"release to regular", "", release, end, one, two, ""},
		{"native sidecar", "", release, []corev1.Pod{*sidecar}, one, two, ""},
		{"one shot init container", "", release, []corev1.Pod{*native}, one, two, "no new Gateway"},
		{"already upgraded", "", local, local, one, one, "invalid controller upgrade fixture"},
		{"mixed starting revisions", "", []corev1.Pod{old, other}, end, one, two, "invalid controller upgrade fixture"},
		{"wrong target image", "", release, []corev1.Pod{pod("b", second, "wrong", "")}, one, two, "no new Gateway"},
		{"no extproc", "", release, []corev1.Pod{pod("b", second, "", "")}, one, two, "no new Gateway"},
		{"missing starting inventory", "", nil, end, one, two, "no Gateway pods"},
		{"stale mock", "", release, end, nil, nil, "missing testupstream peer headers"},
		{"headers lost after upgrade", "", release, end, one, nil, "missing testupstream peer headers"},
		{"translated source", "", release, end, two, two, "no pre-upgrade peer matched"},
		{"duplicate source IP", "roll", []corev1.Pod{current, pod("x", first, "latest", "")}, end, one, two, "no pre-upgrade peer matched"},
		{"unknown original UID", "roll", []corev1.Pod{pod("", first, "latest", "")}, end, one, two, "missing Gateway pod UID"},
		{"served pod disappeared", "", release, nil, one, two, "no new Gateway"},
		{"same UID", "", release, []corev1.Pod{pod("a", second, "latest", "")}, one, two, "no new Gateway"},
		{"missing UID", "", release, []corev1.Pod{pod("", second, "latest", "")}, one, two, "no new Gateway"},
		{"recycled IP", "", release, []corev1.Pod{pod("b", first, "latest", "")}, one, one, "ambiguous"},
		{"unobserved original replica", "", []corev1.Pod{old, pod("d", second, upgradeFromVersion, "")}, end, one, two, "ambiguous"},
		{"pre-upgrade peer missing from snapshot", "", release, end, both, two, "ambiguous"},
		{"rolling overlap", "roll", local, []corev1.Pod{current, next}, one, both, ""},
		{"rolling hold", "roll", local, local, one, one, "no new Gateway"},
		{"missing marker", "roll", local, []corev1.Pod{pod("b", second, "latest", "")}, one, two, "no new Gateway"},
		{"old marker", "roll", local, []corev1.Pod{other}, one, map[string]bool{third: true}, "no new Gateway"},
		{"marker and service on different pods", "roll", local, []corev1.Pod{other, next}, one, map[string]bool{third: true}, "no successful inference"},
		{"eligible but unused", "roll", local, []corev1.Pod{current, next}, one, one, "no successful inference"},
		{"shared final IP", "roll", local, []corev1.Pod{next, pod("x", second, "latest", "stale")}, one, two, "ambiguous"},
		{"shared IP and valid replica", "roll", local, []corev1.Pod{next, pod("x", second, "latest", "stale"), pod("y", third, "latest", "roll")}, one, map[string]bool{second: true, third: true}, ""},
		{"recycled IP and valid replica", "roll", local, []corev1.Pod{pod("x", first, "latest", "roll"), next}, one, both, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkReplacement(tc.rollout, tc.before, tc.after, tc.initial, tc.served)
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
		})
	}
}

func TestReplacementPeerHeaderExcludedFromOneOffRequests(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Values(testupstreamlib.PeerIPHeader) != nil {
			http.Error(w, "unexpected peer opt-in", http.StatusBadRequest)
		}
	}))
	defer s.Close()
	addr := s.Listener.Addr().String()
	require.NoError(t, makeRequest(t, addr, "before upgrade"))
	require.NoError(t, makeRequest(t, addr, "after upgrade"))
}

func TestReplacementInFlight(t *testing.T) {
	started, finish := make(chan struct{}), make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/before" {
			close(started)
			<-finish
		}
		if r.Header.Get(testupstreamlib.PeerIPHeader) == "true" {
			w.Header().Set(testupstreamlib.PeerIPHeader, "10.0.0.2")
		}
	}))
	defer s.Close()
	release := sync.OnceFunc(func() { close(finish) })
	defer release()
	var p phase
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, s.URL+"/before", nil)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- p.send(req) }()
	select {
	case <-started:
	case err = <-done:
		t.Fatalf("request returned before release: %v", err)
	}
	p.currentPhase.Store(int32(duringUpgrade))
	release()
	require.NoError(t, <-done)
	require.True(t, p.initial.ips["10.0.0.2"])
	require.Empty(t, p.served.ips)
	req, err = http.NewRequestWithContext(t.Context(), http.MethodPost, s.URL+"/during", nil)
	require.NoError(t, err)
	require.NoError(t, p.send(req))
	require.True(t, p.served.ips["10.0.0.2"])
}

func TestReplacementStream(t *testing.T) {
	for _, tc := range []struct {
		name      string
		code      int
		truncated bool
	}{
		{"complete", http.StatusOK, false},
		{"server error", http.StatusInternalServerError, false},
		{"short body", http.StatusOK, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get(testupstreamlib.PeerIPHeader) == "true" {
					w.Header().Set(testupstreamlib.PeerIPHeader, "10.0.0.2")
				}
				if tc.truncated {
					w.Header().Set("Content-Length", "10")
				}
				w.WriteHeader(tc.code)
				_, _ = w.Write([]byte("ok"))
			}))
			defer s.Close()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, s.URL, nil)
			require.NoError(t, err)
			var peers peerSet
			err = sendInferenceRequest(req, "during upgrade", &peers)
			seen := peers.ips["10.0.0.2"]
			if tc.truncated || tc.code != http.StatusOK {
				require.Error(t, err)
				require.False(t, seen)
			} else {
				require.NoError(t, err)
				require.True(t, seen)
			}
		})
	}
}
