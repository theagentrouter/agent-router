// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package main

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func Test_findIgnoredResources(t *testing.T) {
	const (
		patchPolicy = `apiVersion: gateway.envoyproxy.io/v1alpha1
kind: EnvoyPatchPolicy
metadata:
  name: move-filter
  namespace: default
spec:
  type: JSONPatch
`
		gatewayWithTLS = `apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: aigw-run
  namespace: default
spec:
  listeners:
    - name: https
      protocol: HTTPS
      port: 8443
      tls:
        certificateRefs:
          - name: listener-cert
`
		backendTLSPolicyWithSecretCA = `apiVersion: gateway.networking.k8s.io/v1
kind: BackendTLSPolicy
metadata:
  name: internal-tls
  namespace: default
spec:
  validation:
    caCertificateRefs:
      - name: internal-ca
        group: ""
        kind: Secret
      - name: internal-ca-configmap
        group: ""
        kind: ConfigMap
`
		securityPolicyCrossNamespace = `apiVersion: gateway.envoyproxy.io/v1alpha1
kind: SecurityPolicy
metadata:
  name: auth
  namespace: default
spec:
  oidc:
    clientSecret:
      name: oidc-secret
      namespace: auth
`
		backendSecurityPolicy = `apiVersion: aigateway.envoyproxy.io/v1beta1
kind: BackendSecurityPolicy
metadata:
  name: openai-apikey
  namespace: default
spec:
  type: APIKey
  apiKey:
    secretRef:
      name: openai-apikey
`
	)
	secret := func(namespace, name string) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
	}
	for _, tc := range []struct {
		name    string
		config  string
		secrets []*corev1.Secret
		want    []string
	}{
		{name: "empty"},
		{
			name:   "EnvoyPatchPolicy",
			config: patchPolicy,
			want:   []string{"EnvoyPatchPolicy default/move-filter: aigw run does not enable the EnvoyPatchPolicy API of Envoy Gateway"},
		},
		{
			name:    "Secret used by a BackendSecurityPolicy only",
			config:  backendSecurityPolicy,
			secrets: []*corev1.Secret{secret("default", "openai-apikey")},
		},
		{
			name:    "listener certificate",
			config:  gatewayWithTLS + "---\n" + backendSecurityPolicy,
			secrets: []*corev1.Secret{secret("default", "listener-cert"), secret("default", "openai-apikey")},
			want: []string{"Secret default/listener-cert: referenced by Gateway default/aigw-run, " +
				"but aigw run passes Secrets to the AI Gateway only, not to Envoy Gateway"},
		},
		{
			name:    "BackendTLSPolicy CA of kind Secret, not ConfigMap",
			config:  backendTLSPolicyWithSecretCA,
			secrets: []*corev1.Secret{secret("default", "internal-ca"), secret("default", "internal-ca-configmap")},
			want: []string{"Secret default/internal-ca: referenced by BackendTLSPolicy default/internal-tls, " +
				"but aigw run passes Secrets to the AI Gateway only, not to Envoy Gateway"},
		},
		{
			name:    "cross-namespace reference",
			config:  securityPolicyCrossNamespace,
			secrets: []*corev1.Secret{secret("default", "oidc-secret"), secret("auth", "oidc-secret")},
			want: []string{"Secret auth/oidc-secret: referenced by SecurityPolicy default/auth, " +
				"but aigw run passes Secrets to the AI Gateway only, not to Envoy Gateway"},
		},
		{
			name:   "referenced Secret not in the configuration",
			config: gatewayWithTLS,
		},
		{
			name:    "several",
			config:  patchPolicy + "---\n" + gatewayWithTLS + "---\n" + securityPolicyCrossNamespace,
			secrets: []*corev1.Secret{secret("default", "listener-cert"), secret("auth", "oidc-secret")},
			want: []string{
				"EnvoyPatchPolicy default/move-filter: aigw run does not enable the EnvoyPatchPolicy API of Envoy Gateway",
				"Secret default/listener-cert: referenced by Gateway default/aigw-run, but aigw run passes Secrets to the AI Gateway only, not to Envoy Gateway",
				"Secret auth/oidc-secret: referenced by SecurityPolicy default/auth, but aigw run passes Secrets to the AI Gateway only, not to Envoy Gateway",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ignored, err := findIgnoredResources([]byte(tc.config), tc.secrets)
			require.NoError(t, err)
			var got []string
			for _, r := range ignored {
				got = append(got, r.String())
			}
			require.Equal(t, tc.want, got)
		})
	}

	t.Run("invalid YAML", func(t *testing.T) {
		_, err := findIgnoredResources([]byte("kind: ["), nil)
		require.ErrorContains(t, err, "error decoding the configuration")
	})
}

func TestRunCmdContext_warnIgnoredResources(t *testing.T) {
	var logs bytes.Buffer
	runCtx := &runCmdContext{stderrLogger: slog.New(slog.NewTextHandler(&logs, nil))}

	runCtx.warnIgnoredResources(`apiVersion: gateway.envoyproxy.io/v1alpha1
kind: EnvoyPatchPolicy
metadata:
  name: move-filter
  namespace: default
`, nil)

	require.Contains(t, logs.String(), "level=WARN msg=\"Ignoring resource\" kind=EnvoyPatchPolicy namespace=default name=move-filter")
	require.Equal(t, 1, strings.Count(logs.String(), "\n"))
}
