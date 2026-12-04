// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func Test_checkSystemTrustStore(t *testing.T) {
	const (
		backendUsingSystem = `apiVersion: gateway.envoyproxy.io/v1alpha1
kind: Backend
metadata:
  name: telemetry
  namespace: default
spec:
  tls:
    wellKnownCACertificates: System
`
		policyUsingSystem = `apiVersion: gateway.networking.k8s.io/v1
kind: BackendTLSPolicy
metadata:
  name: openai-tls
  namespace: default
spec:
  validation:
    wellKnownCACertificates: "System"
    hostname: api.openai.com
`
		policyUsingCACertificateRefs = `apiVersion: gateway.networking.k8s.io/v1
kind: BackendTLSPolicy
metadata:
  name: internal-tls
  namespace: default
spec:
  validation:
    caCertificateRefs:
      - name: internal-ca
        group: ""
        kind: ConfigMap
    hostname: internal.example.com
`
		unrelated = `apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: route
  namespace: default
spec:
  tls:
    wellKnownCACertificates: System
`
	)
	present := filepath.Join(t.TempDir(), "ca-bundle.crt")
	require.NoError(t, os.WriteFile(present, []byte("certs"), 0o600))
	missing := filepath.Join(t.TempDir(), "ca-certificates.crt")

	for _, tc := range []struct {
		name, resources, trustStore, wantErr string
	}{
		{name: "no TLS", resources: unrelated, trustStore: missing},
		{name: "caCertificateRefs only", resources: policyUsingCACertificateRefs, trustStore: missing},
		{name: "empty", resources: "", trustStore: missing},
		{name: "Backend with the trust store present", resources: backendUsingSystem, trustStore: present},
		{name: "BackendTLSPolicy with the trust store present", resources: policyUsingSystem, trustStore: present},
		{
			name:       "Backend with the trust store missing",
			resources:  backendUsingSystem,
			trustStore: missing,
			wantErr:    "Backend default/telemetry use the system trust store (wellKnownCACertificates: System), but Envoy reads it from " + missing,
		},
		{
			name:       "several users with the trust store missing",
			resources:  "---\n" + policyUsingSystem + "---\n" + unrelated + "---\n" + backendUsingSystem,
			trustStore: missing,
			wantErr:    "BackendTLSPolicy default/openai-tls, Backend default/telemetry use the system trust store",
		},
		{name: "invalid YAML", resources: "kind: [", trustStore: present, wantErr: "error decoding the Envoy Gateway resources"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkSystemTrustStore([]byte(tc.resources), tc.trustStore)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func Test_systemTrustStorePath(t *testing.T) {
	require.NotEmpty(t, systemTrustStorePath())
	require.True(t, filepath.IsAbs(systemTrustStorePath()))
}
