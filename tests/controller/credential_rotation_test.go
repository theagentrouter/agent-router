// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package controller

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"
	gwapiv1a2 "sigs.k8s.io/gateway-api/apis/v1alpha2"

	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
	"github.com/envoyproxy/ai-gateway/internal/controller"
	"github.com/envoyproxy/ai-gateway/internal/controller/rotators"
	"github.com/envoyproxy/ai-gateway/internal/controller/tokenprovider"
	testsinternal "github.com/envoyproxy/ai-gateway/tests/internal"
)

// startCredentialRotationEnv runs all the controllers with a Gateway that routes to a backend whose credential is obtained
// from a fake OpenAI token exchange endpoint. The endpoint issues "token-1", "token-2" and so on, each valid for the
// given lifetime. It returns the client and the number of tokens issued so far.
func startCredentialRotationEnv(t *testing.T, lifetime time.Duration) (client.Client, *atomic.Int64) {
	c, cfg, _ := testsinternal.NewEnvTest(t)
	ctx := t.Context()
	const ns = "default"

	issued := &atomic.Int64{}
	exchangeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"access_token":"token-%d","token_type":"Bearer","expires_in":%d,"expires_at":%d}`,
			issued.Add(1), int(lifetime.Seconds()), time.Now().Add(lifetime).Unix())
	}))
	t.Cleanup(exchangeServer.Close)
	origTokenURL := tokenprovider.OpenAITokenExchangeURL
	tokenprovider.OpenAITokenExchangeURL = exchangeServer.URL
	t.Cleanup(func() { tokenprovider.OpenAITokenExchangeURL = origTokenURL })
	socketAddr := startFakeWorkloadAPI(t, &fakeWorkloadAPI{t: t})

	labels := map[string]string{"app": "envoy"}
	for _, obj := range []client.Object{
		&aigv1b1.AIServiceBackend{
			ObjectMeta: metav1.ObjectMeta{Name: "backend", Namespace: ns},
			Spec: aigv1b1.AIServiceBackendSpec{
				APISchema: defaultSchema,
				BackendRef: gwapiv1.BackendObjectReference{
					Name:  "backend",
					Kind:  ptr.To(gwapiv1.Kind("Backend")),
					Group: ptr.To(gwapiv1.Group("gateway.envoyproxy.io")),
				},
			},
		},
		&gwapiv1.Gateway{
			ObjectMeta: metav1.ObjectMeta{Name: "gtw", Namespace: ns},
			Spec: gwapiv1.GatewaySpec{
				GatewayClassName: "gwclass",
				Listeners:        []gwapiv1.Listener{{Name: "listener1", Port: 8080, Protocol: "HTTP"}},
			},
		},
		// Stands in for the workload created by Envoy Gateway, which the filter config is written for. Unlike a Deployment,
		// a DaemonSet without a status is not taken for one being rolled out, for which the Gateway would be reconciled
		// periodically and pick up the new token without being notified.
		&appsv1.DaemonSet{
			ObjectMeta: metav1.ObjectMeta{Name: "envoy", Namespace: ns, Labels: map[string]string{
				"gateway.envoyproxy.io/owning-gateway-name":      "gtw",
				"gateway.envoyproxy.io/owning-gateway-namespace": ns,
			}},
			Spec: appsv1.DaemonSetSpec{
				Selector: &metav1.LabelSelector{MatchLabels: labels},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: labels},
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "envoy", Image: "envoy"}}},
				},
			},
		},
		&aigv1b1.AIGatewayRoute{
			ObjectMeta: metav1.ObjectMeta{Name: "route", Namespace: ns},
			Spec: aigv1b1.AIGatewayRouteSpec{
				ParentRefs: []gwapiv1a2.ParentReference{{Name: "gtw"}},
				Rules:      []aigv1b1.AIGatewayRouteRule{{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "backend"}}}},
			},
		},
		&aigv1b1.BackendSecurityPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "bsp", Namespace: ns},
			Spec: aigv1b1.BackendSecurityPolicySpec{
				Type: aigv1b1.BackendSecurityPolicyTypeOpenAICredentials,
				TargetRefs: []gwapiv1a2.LocalPolicyTargetReference{{
					Group: "aigateway.envoyproxy.io", Kind: "AIServiceBackend", Name: "backend",
				}},
				OpenAICredentials: &aigv1b1.BackendSecurityPolicyOpenAICredentials{
					WorkloadIdentityFederationConfig: aigv1b1.OpenAIWorkloadIdentityFederationConfig{
						IdentityProviderID: "idp_123",
						ServiceAccountID:   "sa_456",
						SubjectToken: aigv1b1.OpenAISubjectToken{SPIFFEJWTSVID: &aigv1b1.BackendSecurityPolicySPIFFEJWTSVID{
							Audience:   "https://api.openai.com",
							SocketPath: socketAddr,
						}},
					},
				},
			},
		},
	} {
		require.NoError(t, c.Create(ctx, obj))
	}

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:         controller.Scheme,
		LeaderElection: false,
		Controller:     config.Controller{SkipNameValidation: ptr.To(true)},
	})
	require.NoError(t, err)
	go func() {
		require.NoError(t, controller.StartControllers(ctx, mgr, cfg, defaultLogger(), &controller.Options{
			ExtProcImage:                "envoyproxy/ai-gateway-extproc:foo",
			EnvoyGatewayNamespace:       "envoy-gateway-system",
			DisableMutatingWebhook:      true,
			RootPrefix:                  "/",
			CredentialPreRotationWindow: controller.DefaultPreRotationWindow,
		}))
	}()
	return c, issued
}

// requireTokenInFilterConfig waits until the filter config has the token held by the generated secret, and until that
// token is not the given previous one. It returns the token.
func requireTokenInFilterConfig(t *testing.T, c client.Client, previous string) (token string) {
	require.Eventually(t, func() bool {
		var generated corev1.Secret
		if err := c.Get(t.Context(), client.ObjectKey{Name: rotators.GetBSPSecretName("bsp"), Namespace: "default"}, &generated); err != nil {
			return false
		}
		token = string(generated.Data[rotators.OpenAIAccessTokenKey])
		if token == "" || token == previous {
			return false
		}
		var secrets corev1.SecretList
		require.NoError(t, c.List(t.Context(), &secrets, client.InNamespace("default")))
		for i := range secrets.Items {
			if strings.Contains(string(secrets.Items[i].Data[controller.FilterConfigBundlePartKey]), token+"\n") {
				return true
			}
		}
		return false
	}, 30*time.Second, 100*time.Millisecond, "the filter config does not have the latest token")
	return token
}

// TestCredentialRotation_FilterConfig checks that the filter config follows the credential each time it is issued.
func TestCredentialRotation_FilterConfig(t *testing.T) {
	// Each token is due for rotation a few seconds after it is issued.
	c, _ := startCredentialRotationEnv(t, controller.DefaultPreRotationWindow+4*time.Second)

	token := requireTokenInFilterConfig(t, c, "")
	for range 2 {
		token = requireTokenInFilterConfig(t, c, token)
	}
}

// TestCredentialRotation_LifetimeWithinPreRotationWindow checks that a credential that is always due for rotation is only
// reissued with the backoff of the controller, rather than each time the generated secret changes.
func TestCredentialRotation_LifetimeWithinPreRotationWindow(t *testing.T) {
	c, issued := startCredentialRotationEnv(t, controller.DefaultPreRotationWindow/2)
	requireTokenInFilterConfig(t, c, "")

	// Check that the reconcile does not loop infinitely, with each rotation triggering the next one.
	// With the backoff, only about ten tokens are issued in this period.
	require.Never(t, func() bool { return issued.Load() > 100 }, 5*time.Second, 100*time.Millisecond,
		"the credential is rotated in a loop")
}
