// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package controller

import (
	"encoding/base64"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

func TestMCPSessionProfileRejection(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, gwapiv1.AddToScheme(scheme))
	require.NoError(t, aigv1b1.AddToScheme(scheme))
	gw := &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "ns", UID: "gw", Generation: 1}}
	key := client.ObjectKeyFromObject(gw)
	route := &aigv1b1.MCPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "route", Namespace: "ns", UID: "route", Generation: 1},
		Spec:       aigv1b1.MCPRouteSpec{ParentRefs: []gwapiv1.ParentReference{{Name: "gw"}}, BackendRefs: []aigv1b1.MCPRouteBackendRef{{BackendObjectReference: gwapiv1.BackendObjectReference{Name: "b", Port: ptr.To(int32(443))}}}},
	}
	service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: "ns", UID: "b", ResourceVersion: "7"}, Spec: corev1.ServiceSpec{ClusterIP: "10.0.0.1", Ports: []corev1.ServicePort{{Protocol: corev1.ProtocolTCP, Port: 443}}}}
	ref := MCPSessionRef{Name: "profile", UID: types.UID(uuid.NewString())}
	disabled, err := MCPSessionSources(nil).Resolve(t.Context(), nil, key)
	require.NoError(t, err)
	require.Empty(t, disabled)
	for _, tc := range []struct {
		name, reason string
		change       func(*MCPSessionContract, *corev1.Secret)
	}{
		{"recreated secret", "untrusted", func(_ *MCPSessionContract, s *corev1.Secret) { s.UID = types.UID(uuid.NewString()) }},
		{"mutable credentials", "untrusted", func(_ *MCPSessionContract, s *corev1.Secret) { s.Immutable = nil }},
		{"foreign owner", "untrusted", func(_ *MCPSessionContract, s *corev1.Secret) { s.OwnerReferences[0].UID = "other" }},
		{"no affinity", "guarantees", func(c *MCPSessionContract, _ *corev1.Secret) { c.SharedStore = false }},
		{"no aggregate quota", "guarantees", func(c *MCPSessionContract, _ *corev1.Secret) { c.EnforcedQuota = 0 }},
		{"untrusted listener", "guarantees", func(c *MCPSessionContract, _ *corev1.Secret) { c.TrustedLoopback = false }},
		{"missing expiry", "guarantees", func(c *MCPSessionContract, _ *corev1.Secret) { c.RemoteTTLMillis = 0 }},
		{"rotated route", "stale MCP session route", func(c *MCPSessionContract, _ *corev1.Secret) { c.RouteGeneration++ }},
		{"recreated backend", "stale MCP session service", func(c *MCPSessionContract, _ *corev1.Secret) { c.ServiceUID = "other" }},
		{"service changed", "stale MCP session service", func(c *MCPSessionContract, _ *corev1.Secret) { c.ServiceVersion = "8" }},
		{"missing server identity", "identity", func(c *MCPSessionContract, _ *corev1.Secret) { c.ServerSPKI = "" }},
		{"missing credentials", "independent TLS", func(*MCPSessionContract, *corev1.Secret) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
				Name: ref.Name, Namespace: "ns", UID: ref.UID,
				OwnerReferences: []metav1.OwnerReference{{APIVersion: "gateway.networking.k8s.io/v1", Kind: "Gateway", UID: gw.UID, Name: gw.Name, Controller: ptr.To(true)}},
			}, Immutable: ptr.To(true)}
			c := MCPSessionContract{
				GatewayUID: gw.UID, GatewayGeneration: 1, Route: route.Name, RouteUID: route.UID, RouteGeneration: 1,
				Service: "b", ServiceUID: service.UID, ServiceVersion: "7", SharedStore: true, EnforcedQuota: 16, Domain: "d", RemoteTTLMillis: 60000,
				TrustedLoopback: true, ServerSPKI: base64.StdEncoding.EncodeToString(make([]byte, 32)),
			}
			tc.change(&c, secret)
			wire, marshalErr := json.Marshal(c)
			require.NoError(t, marshalErr)
			secret.Data = map[string][]byte{"binding.json": wire}
			kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(gw, route, service, secret).Build()
			_, resolveErr := resolveSessionRefs(t.Context(), kube, gw, []MCPSessionRef{ref})
			require.ErrorContains(t, resolveErr, tc.reason)
		})
	}
}

func TestCompleteSessionDestinations(t *testing.T) {
	a := MCPSessionDestination{Route: "team/r", routeUID: "r", routeGeneration: 1, Backend: "a", requiredBackends: 2}
	b := a
	b.Backend = "b"
	healthy := MCPSessionDestination{Route: "team/healthy", Backend: "a", requiredBackends: 1}
	native := MCPSessionDestination{Route: "team/native", Backend: "b"}
	for _, tc := range []struct {
		name     string
		in, want []MCPSessionDestination
	}{
		{"complete", []MCPSessionDestination{a, healthy, b, native}, []MCPSessionDestination{a, healthy, b, native}},
		{"partial", []MCPSessionDestination{a, healthy, native}, []MCPSessionDestination{healthy, native}},
		{"last withdrawn", []MCPSessionDestination{b}, []MCPSessionDestination{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := completeSessionDestinations(tc.in)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
			require.Equal(t, revisionStamp(tc.want), revisionStamp(got))
		})
	}
	b.routeGeneration++
	_, err := completeSessionDestinations([]MCPSessionDestination{a, b})
	require.ErrorContains(t, err, "route changed")
	b.routeGeneration = a.routeGeneration
	b.routeUID = "replacement"
	_, err = completeSessionDestinations([]MCPSessionDestination{a, b})
	require.ErrorContains(t, err, "route changed")
}
