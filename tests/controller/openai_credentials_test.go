// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package controller

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/spiffe/go-spiffe/v2/proto/spiffe/workload"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	gwaiev1 "sigs.k8s.io/gateway-api-inference-extension/api/v1"
	"sigs.k8s.io/yaml"

	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
	"github.com/envoyproxy/ai-gateway/internal/controller"
	"github.com/envoyproxy/ai-gateway/internal/controller/rotators"
	"github.com/envoyproxy/ai-gateway/internal/controller/tokenprovider"
	"github.com/envoyproxy/ai-gateway/internal/json"
	internaltesting "github.com/envoyproxy/ai-gateway/internal/testing"
	testsinternal "github.com/envoyproxy/ai-gateway/tests/internal"
)

const testControllerSPIFFEID = "spiffe://example.org/ns/envoy-ai-gateway-system/sa/ai-gateway-controller"

// TestBackendSecurityPolicyController_OpenAICredentialsSPIFFE runs the BackendSecurityPolicy controller
// against a fake SPIFFE Workload API and a fake OpenAI token exchange endpoint, and checks that the exchanged
// access token ends up in the generated secret.
func TestBackendSecurityPolicyController_OpenAICredentialsSPIFFE(t *testing.T) {
	c, cfg, k := testsinternal.NewEnvTest(t)

	workloadAPI := &fakeWorkloadAPI{t: t}
	socketAddr := startFakeWorkloadAPI(t, workloadAPI)

	var (
		mu      sync.Mutex
		gotBody map[string]string
	)
	exchangeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		gotBody = body
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"access_token":"openai-access-token","token_type":"Bearer","expires_in":3600,"expires_at":%d}`, time.Now().Add(time.Hour).Unix())
	}))
	t.Cleanup(exchangeServer.Close)
	origTokenURL := tokenprovider.OpenAITokenExchangeURL
	tokenprovider.OpenAITokenExchangeURL = exchangeServer.URL
	t.Cleanup(func() { tokenprovider.OpenAITokenExchangeURL = origTokenURL })

	eventCh := internaltesting.NewControllerEventChan[*aigv1b1.AIServiceBackend]()
	eventChPool := internaltesting.NewControllerEventChan[*gwaiev1.InferencePool]()
	opt := ctrl.Options{Scheme: c.Scheme(), LeaderElection: false, Controller: config.Controller{SkipNameValidation: ptr.To(true)}}
	mgr, err := ctrl.NewManager(cfg, opt)
	require.NoError(t, err)
	require.NoError(t, controller.ApplyIndexing(t.Context(), mgr.GetFieldIndexer().IndexField))
	pc := controller.NewBackendSecurityPolicyController(mgr.GetClient(), k, defaultLogger(), eventCh.Ch, eventChPool.Ch, controller.DefaultPreRotationWindow)
	require.NoError(t, controller.TypedControllerBuilderForCRD(mgr, &aigv1b1.BackendSecurityPolicy{}).Complete(pc))
	go func() { require.NoError(t, mgr.Start(t.Context())) }()
	require.True(t, mgr.GetCache().WaitForCacheSync(t.Context()))

	const bspName, bspNamespace = "openai-spiffe", "default"
	require.NoError(t, c.Create(t.Context(), &aigv1b1.BackendSecurityPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: bspName, Namespace: bspNamespace},
		Spec: aigv1b1.BackendSecurityPolicySpec{
			Type: aigv1b1.BackendSecurityPolicyTypeOpenAICredentials,
			OpenAICredentials: &aigv1b1.BackendSecurityPolicyOpenAICredentials{
				Organization: "org-123",
				WorkloadIdentityFederationConfig: aigv1b1.OpenAIWorkloadIdentityFederationConfig{
					IdentityProviderID: "idp_123",
					ServiceAccountID:   "sa_456",
					SubjectToken: aigv1b1.OpenAISubjectToken{
						SPIFFEJWTSVID: &aigv1b1.BackendSecurityPolicySPIFFEJWTSVID{
							Audience:   "https://api.openai.com",
							SocketPath: socketAddr,
						},
					},
				},
			},
		},
	}))

	var secret corev1.Secret
	require.Eventually(t, func() bool {
		return c.Get(t.Context(), client.ObjectKey{Name: rotators.GetBSPSecretName(bspName), Namespace: bspNamespace}, &secret) == nil
	}, 30*time.Second, 200*time.Millisecond)
	require.Equal(t, "openai-access-token", string(secret.Data[rotators.OpenAIAccessTokenKey]))
	expiresAt, err := rotators.GetExpirationSecretAnnotation(&secret)
	require.NoError(t, err)
	require.WithinDuration(t, time.Now().Add(time.Hour), expiresAt, time.Minute)

	require.Eventually(t, func() bool {
		var bsp aigv1b1.BackendSecurityPolicy
		require.NoError(t, c.Get(t.Context(), client.ObjectKey{Name: bspName, Namespace: bspNamespace}, &bsp))
		return len(bsp.Status.Conditions) == 1 && bsp.Status.Conditions[0].Type == aigv1b1.ConditionTypeAccepted
	}, 30*time.Second, 200*time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, "urn:ietf:params:oauth:token-type:jwt", gotBody["subject_token_type"])
	require.Equal(t, "idp_123", gotBody["identity_provider_id"])
	require.Equal(t, "sa_456", gotBody["service_account_id"])
	claims := jwt.RegisteredClaims{}
	_, err = jwt.ParseWithClaims(gotBody["subject_token"], &claims, func(*jwt.Token) (any, error) { return &workloadAPI.key().PublicKey, nil })
	require.NoError(t, err)
	require.Equal(t, testControllerSPIFFEID, claims.Subject)
	require.Equal(t, jwt.ClaimStrings{"https://api.openai.com"}, claims.Audience)
}

// TestBackendSecurityPolicyController_OpenAICredentialsServiceAccountToken runs the BackendSecurityPolicy controller
// against the TokenRequest API of the envtest API server and a fake OpenAI token exchange endpoint, and checks that
// the exchanged subject token is a ServiceAccount token of the policy's namespace.
func TestBackendSecurityPolicyController_OpenAICredentialsServiceAccountToken(t *testing.T) {
	c, cfg, k := testsinternal.NewEnvTest(t)

	var (
		mu      sync.Mutex
		gotBody map[string]string
	)
	exchangeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		gotBody = body
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"access_token":"openai-access-token","expires_at":%d}`, time.Now().Add(time.Hour).Unix())
	}))
	t.Cleanup(exchangeServer.Close)
	origTokenURL := tokenprovider.OpenAITokenExchangeURL
	tokenprovider.OpenAITokenExchangeURL = exchangeServer.URL
	t.Cleanup(func() { tokenprovider.OpenAITokenExchangeURL = origTokenURL })

	eventCh := internaltesting.NewControllerEventChan[*aigv1b1.AIServiceBackend]()
	eventChPool := internaltesting.NewControllerEventChan[*gwaiev1.InferencePool]()
	opt := ctrl.Options{Scheme: c.Scheme(), LeaderElection: false, Controller: config.Controller{SkipNameValidation: ptr.To(true)}}
	mgr, err := ctrl.NewManager(cfg, opt)
	require.NoError(t, err)
	require.NoError(t, controller.ApplyIndexing(t.Context(), mgr.GetFieldIndexer().IndexField))
	pc := controller.NewBackendSecurityPolicyController(mgr.GetClient(), k, defaultLogger(), eventCh.Ch, eventChPool.Ch, controller.DefaultPreRotationWindow)
	require.NoError(t, controller.TypedControllerBuilderForCRD(mgr, &aigv1b1.BackendSecurityPolicy{}).Complete(pc))
	go func() { require.NoError(t, mgr.Start(t.Context())) }()
	require.True(t, mgr.GetCache().WaitForCacheSync(t.Context()))

	const bspName, bspNamespace, saName = "openai-sa-token", "default", "openai-federation"
	require.NoError(t, c.Create(t.Context(), &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: saName, Namespace: bspNamespace}}))
	require.NoError(t, c.Create(t.Context(), &aigv1b1.BackendSecurityPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: bspName, Namespace: bspNamespace},
		Spec: aigv1b1.BackendSecurityPolicySpec{
			Type: aigv1b1.BackendSecurityPolicyTypeOpenAICredentials,
			OpenAICredentials: &aigv1b1.BackendSecurityPolicyOpenAICredentials{
				WorkloadIdentityFederationConfig: aigv1b1.OpenAIWorkloadIdentityFederationConfig{
					IdentityProviderID: "idp_123",
					ServiceAccountID:   "sa_456",
					SubjectToken: aigv1b1.OpenAISubjectToken{
						ServiceAccountToken: &aigv1b1.BackendSecurityPolicyServiceAccountToken{
							ServiceAccountName: saName,
							Audience:           "https://api.openai.com/v1",
						},
					},
				},
			},
		},
	}))

	var secret corev1.Secret
	require.Eventually(t, func() bool {
		return c.Get(t.Context(), client.ObjectKey{Name: rotators.GetBSPSecretName(bspName), Namespace: bspNamespace}, &secret) == nil
	}, 30*time.Second, 200*time.Millisecond)
	require.Equal(t, "openai-access-token", string(secret.Data[rotators.OpenAIAccessTokenKey]))

	require.Eventually(t, func() bool {
		var bsp aigv1b1.BackendSecurityPolicy
		require.NoError(t, c.Get(t.Context(), client.ObjectKey{Name: bspName, Namespace: bspNamespace}, &bsp))
		return len(bsp.Status.Conditions) == 1 && bsp.Status.Conditions[0].Type == aigv1b1.ConditionTypeAccepted
	}, 30*time.Second, 200*time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, "urn:ietf:params:oauth:token-type:jwt", gotBody["subject_token_type"])
	require.Equal(t, "idp_123", gotBody["identity_provider_id"])
	require.Equal(t, "sa_456", gotBody["service_account_id"])
	claims := jwt.RegisteredClaims{}
	_, _, err = jwt.NewParser().ParseUnverified(gotBody["subject_token"], &claims)
	require.NoError(t, err)
	require.Equal(t, "system:serviceaccount:"+bspNamespace+":"+saName, claims.Subject)
	require.Equal(t, jwt.ClaimStrings{"https://api.openai.com/v1"}, claims.Audience)
	require.NotEmpty(t, claims.ID)
}

// TestServiceAccountTokenExampleRole checks, against the RBAC of the envtest API server, that the Role in
// examples/basic/openai-serviceaccount-token.yaml lets the controller request tokens for the ServiceAccount it
// names and for no other.
func TestServiceAccountTokenExampleRole(t *testing.T) {
	c, cfg, _ := testsinternal.NewEnvTest(t)

	example, err := os.ReadFile(filepath.Join("..", "..", "examples", "basic", "openai-serviceaccount-token.yaml"))
	require.NoError(t, err)
	var created int
	for _, doc := range strings.Split(string(example), "\n---\n") {
		var obj unstructured.Unstructured
		require.NoError(t, yaml.Unmarshal([]byte(doc), &obj.Object))
		switch obj.GetKind() {
		case "ServiceAccount", "Role", "RoleBinding":
			require.NoError(t, c.Create(t.Context(), &obj))
			created++
		}
	}
	require.Equal(t, 3, created)

	const namespace, allowed, other = "default", "envoy-ai-gateway-basic-openai-federation", "other"
	require.NoError(t, c.Create(t.Context(), &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: other, Namespace: namespace}}))

	controllerCfg := rest.CopyConfig(cfg)
	controllerCfg.Impersonate = rest.ImpersonationConfig{UserName: "system:serviceaccount:envoy-ai-gateway-system:ai-gateway-controller"}
	kube := kubernetes.NewForConfigOrDie(controllerCfg)

	provider, err := tokenprovider.NewServiceAccountTokenProvider(kube, namespace, allowed, "https://api.openai.com/v1")
	require.NoError(t, err)
	// The API server's authorizer observes the new RoleBinding asynchronously.
	require.Eventually(t, func() bool {
		_, err = provider.GetToken(t.Context())
		return err == nil
	}, 30*time.Second, 200*time.Millisecond)

	provider, err = tokenprovider.NewServiceAccountTokenProvider(kube, namespace, other, "https://api.openai.com/v1")
	require.NoError(t, err)
	_, err = provider.GetToken(t.Context())
	require.True(t, apierrors.IsForbidden(err), "unexpected error: %v", err)
}

// fakeWorkloadAPI issues JWT-SVIDs for testControllerSPIFFEID.
type fakeWorkloadAPI struct {
	workload.UnimplementedSpiffeWorkloadAPIServer
	t       *testing.T
	once    sync.Once
	signKey *ecdsa.PrivateKey
}

func (f *fakeWorkloadAPI) key() *ecdsa.PrivateKey {
	f.once.Do(func() {
		var err error
		f.signKey, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(f.t, err)
	})
	return f.signKey
}

func (f *fakeWorkloadAPI) FetchJWTSVID(_ context.Context, req *workload.JWTSVIDRequest) (*workload.JWTSVIDResponse, error) {
	token := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.RegisteredClaims{
		Subject:   testControllerSPIFFEID,
		Audience:  req.Audience,
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(5 * time.Minute)),
	})
	signed, err := token.SignedString(f.key())
	if err != nil {
		return nil, err
	}
	return &workload.JWTSVIDResponse{Svids: []*workload.JWTSVID{{SpiffeId: testControllerSPIFFEID, Svid: signed}}}, nil
}

// startFakeWorkloadAPI serves the given server on a unix socket and returns its address.
func startFakeWorkloadAPI(t *testing.T, server workload.SpiffeWorkloadAPIServer) string {
	t.Helper()
	// Use a short directory since unix socket paths are limited to ~104 bytes on macOS.
	dir, err := os.MkdirTemp("", "spiffe")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socketPath := filepath.Join(dir, "agent.sock")

	lis, err := net.Listen("unix", socketPath)
	require.NoError(t, err)
	s := grpc.NewServer()
	workload.RegisterSpiffeWorkloadAPIServer(s, server)
	go func() { _ = s.Serve(lis) }()
	t.Cleanup(s.Stop)
	return "unix://" + socketPath
}
