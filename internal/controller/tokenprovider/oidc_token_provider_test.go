// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package tokenprovider

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	oidcv3 "github.com/coreos/go-oidc/v3/oidc"
	egv1a1 "github.com/envoyproxy/gateway/api/v1alpha1"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

func TestOidcTokenProvider_GetToken(t *testing.T) {
	scheme := runtime.NewScheme()
	scheme.AddKnownTypes(corev1.SchemeGroupVersion, &corev1.Secret{})
	client := fake.NewClientBuilder().WithScheme(scheme).Build()
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "clientSecret",
			Namespace: "default",
		},
		Data: map[string][]byte{
			"client-secret": []byte("some-client-secret"),
		},
	}
	secretErr := client.Create(context.Background(), secret)
	require.NoError(t, secretErr)

	testCases := []struct {
		testName  string
		expErr    bool
		expErrMsg string
		oidcStr   string
	}{
		{
			"invalid oidc config",
			true,
			"failed to create oidc config",
			`{"issuer": "issuer", "token_endpoint": "token_endpoint", }`,
		},

		{
			"invalid issuer",
			true,
			"issuer is required in oidc provider config",
			`{"issuer": "", "token_endpoint": "token_endpoint", "authorization_endpoint": "authorization_endpoint", "jwks_uri": "jwks_uri", "scopes_supported": ["scope1", "scope2"]}`,
		},

		{
			"invalid claim scope",
			true,
			"failed to get scopes_supported field in claim",
			`{"issuer": "issuer", "token_endpoint": "token_endpoint", "authorization_endpoint": "authorization_endpoint", "jwks_uri": "jwks_uri", "scopes_supported": ""}`,
		},

		{
			"invalid token endpoint",
			true,
			"token_endpoint is required in oidc provider config",
			`{"issuer": "issuer", "token_endpoint": "", "authorization_endpoint": "authorization_endpoint", "jwks_uri": "jwks_uri", "scopes_supported": ["scope1", "scope2"]}`,
		},

		{
			"valid claim scope endpoint",
			false,
			"",
			`{"issuer": "issuer", "token_endpoint": "token_endpoint", "authorization_endpoint": "authorization_endpoint", "jwks_uri": "jwks_uri", "scopes_supported": ["scope3"]}`,
		},
	}

	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Add("Content-Type", "application/json")
		b, err := json.Marshal(oauth2.Token{AccessToken: "some-access-token", TokenType: "Bearer", Expiry: time.Now().Add(5 * time.Minute)})
		require.NoError(t, err)
		_, err = w.Write(b)
		require.NoError(t, err)
	}))
	defer tokenServer.Close()

	for _, tc := range testCases {
		t.Run(tc.testName, func(t *testing.T) {
			discoveryServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, err := w.Write([]byte(tc.oidcStr))
				require.NoError(t, err)
			}))
			defer discoveryServer.Close()

			ctx := oidcv3.InsecureIssuerURLContext(t.Context(), discoveryServer.URL)

			oidcConfig := &aigv1b1.BackendSecurityPolicyOIDC{
				OIDC: egv1a1.OIDC{
					ClientID: ptr.To("clientID"),
					ClientSecret: gwapiv1.SecretObjectReference{
						Name:      "clientSecret",
						Namespace: ptr.To[gwapiv1.Namespace]("default"),
					},
					Provider: egv1a1.OIDCProvider{
						Issuer:        discoveryServer.URL,
						TokenEndpoint: &tokenServer.URL,
					},
					Scopes: []string{"scope1", "scope2"},
				},
			}
			provider, err := NewOidcTokenProvider(ctx, client, oidcConfig, "default", nil)
			if tc.expErr {
				require.Error(t, err)
				require.Contains(t, err.Error(), tc.expErrMsg)
			} else {
				require.NoError(t, err)
				require.NotNil(t, provider)
			}
		})
	}
}

func TestOidcTokenProvider_GetToken_Success(t *testing.T) {
	scheme := runtime.NewScheme()
	scheme.AddKnownTypes(corev1.SchemeGroupVersion, &corev1.Secret{})
	client := fake.NewClientBuilder().WithScheme(scheme).Build()

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "clientSecret",
			Namespace: "default",
		},
		Data: map[string][]byte{
			"client-secret": []byte("some-client-secret"),
		},
	}
	secretErr := client.Create(context.Background(), secret)
	require.NoError(t, secretErr)

	discoveryServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, err := w.Write([]byte(`{"issuer": "issuer", "token_endpoint": "token_endpoint", "authorization_endpoint": "authorization_endpoint", "jwks_uri": "jwks_uri", "scopes_supported": []}`))
		require.NoError(t, err)
	}))
	defer discoveryServer.Close()

	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Add("Content-Type", "application/json")
		b, err := json.Marshal(oauth2.Token{AccessToken: "some-access-token", ExpiresIn: 60})
		require.NoError(t, err)
		_, err = w.Write(b)
		require.NoError(t, err)
	}))

	t.Run("successfully get token", func(t *testing.T) {
		ctx := oidcv3.InsecureIssuerURLContext(t.Context(), discoveryServer.URL)

		oidcConfig := &aigv1b1.BackendSecurityPolicyOIDC{
			OIDC: egv1a1.OIDC{
				ClientID: ptr.To("clientID"),
				ClientSecret: gwapiv1.SecretObjectReference{
					Name:      "clientSecret",
					Namespace: ptr.To[gwapiv1.Namespace]("default"),
				},
				Provider: egv1a1.OIDCProvider{
					Issuer:        discoveryServer.URL,
					TokenEndpoint: &tokenServer.URL,
				},
				Scopes: []string{"scope1", "scope2"},
			},
		}

		provider, err := NewOidcTokenProvider(ctx, client, oidcConfig, "default", nil)
		require.NoError(t, err)
		require.NotNil(t, provider)
		token, err := provider.GetToken(ctx)
		require.NoError(t, err)
		require.NotNil(t, token)
		require.Equal(t, "some-access-token", token.Token)
		require.WithinRange(t, token.ExpiresAt, time.Now().Add(-1*time.Minute), time.Now().Add(time.Minute))
	})
}

// Verifies GetToken authorizes a cross-namespace OIDC ClientSecret reference via
// SecretReferenceValidator before reading the Secret, defaulting to deny when no validator is
// configured.
func TestOidcTokenProvider_GetToken_CrossNamespace(t *testing.T) {
	const ownerNamespace, secretNamespace, secretName = "tenant-a", "tenant-b", "clientSecret"

	scheme := runtime.NewScheme()
	scheme.AddKnownTypes(corev1.SchemeGroupVersion, &corev1.Secret{})
	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: secretNamespace},
		Data:       map[string][]byte{"client-secret": []byte("some-client-secret")},
	}).Build()

	discoveryServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, err := w.Write([]byte(`{"issuer": "issuer", "token_endpoint": "token_endpoint", "authorization_endpoint": "authorization_endpoint", "jwks_uri": "jwks_uri", "scopes_supported": []}`))
		require.NoError(t, err)
	}))
	defer discoveryServer.Close()

	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Add("Content-Type", "application/json")
		b, err := json.Marshal(oauth2.Token{AccessToken: "some-access-token", ExpiresIn: 60})
		require.NoError(t, err)
		_, err = w.Write(b)
		require.NoError(t, err)
	}))
	defer tokenServer.Close()

	newProvider := func(t *testing.T, ctx context.Context, validator SecretReferenceValidator) TokenProvider {
		oidcConfig := &aigv1b1.BackendSecurityPolicyOIDC{
			OIDC: egv1a1.OIDC{
				ClientID: ptr.To("clientID"),
				ClientSecret: gwapiv1.SecretObjectReference{
					Name:      secretName,
					Namespace: ptr.To[gwapiv1.Namespace](secretNamespace),
				},
				Provider: egv1a1.OIDCProvider{
					Issuer:        discoveryServer.URL,
					TokenEndpoint: &tokenServer.URL,
				},
				Scopes: []string{"scope1"},
			},
		}
		provider, err := NewOidcTokenProvider(ctx, client, oidcConfig, ownerNamespace, validator)
		require.NoError(t, err)
		require.NotNil(t, provider)
		return provider
	}

	t.Run("nil validator denies cross-namespace reference", func(t *testing.T) {
		ctx := oidcv3.InsecureIssuerURLContext(t.Context(), discoveryServer.URL)
		provider := newProvider(t, ctx, nil)
		_, err := provider.GetToken(ctx)
		require.Error(t, err)
		require.Contains(t, err.Error(), "is not permitted")
	})

	t.Run("validator rejection denies cross-namespace reference", func(t *testing.T) {
		ctx := oidcv3.InsecureIssuerURLContext(t.Context(), discoveryServer.URL)
		provider := newProvider(t, ctx, func(context.Context, string, string, string) error {
			return fmt.Errorf("no ReferenceGrant permits this reference")
		})
		_, err := provider.GetToken(ctx)
		require.Error(t, err)
		require.Contains(t, err.Error(), "no ReferenceGrant permits this reference")
	})

	t.Run("validator approval allows cross-namespace reference", func(t *testing.T) {
		ctx := oidcv3.InsecureIssuerURLContext(t.Context(), discoveryServer.URL)
		var gotFrom, gotTo, gotName string
		provider := newProvider(t, ctx, func(_ context.Context, from, to, name string) error {
			gotFrom, gotTo, gotName = from, to, name
			return nil
		})
		token, err := provider.GetToken(ctx)
		require.NoError(t, err)
		require.Equal(t, "some-access-token", token.Token)
		require.Equal(t, ownerNamespace, gotFrom)
		require.Equal(t, secretNamespace, gotTo)
		require.Equal(t, secretName, gotName)
	})
}

func TestOidcTokenProvider_AudAndGrantType(t *testing.T) {
	scheme := runtime.NewScheme()
	scheme.AddKnownTypes(corev1.SchemeGroupVersion, &corev1.Secret{})
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "clientSecret", Namespace: "default"},
		Data:       map[string][]byte{"client-secret": []byte("some-client-secret")},
	}).Build()

	var (
		mu            sync.Mutex
		discoveryHits int
		gotForm       url.Values
	)
	resetState := func() {
		mu.Lock()
		defer mu.Unlock()
		discoveryHits = 0
		gotForm = nil
	}
	readState := func() (url.Values, int) {
		mu.Lock()
		defer mu.Unlock()
		return gotForm, discoveryHits
	}

	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		cloned := make(url.Values, len(r.PostForm))
		for k, v := range r.PostForm {
			cloned[k] = append([]string(nil), v...)
		}
		mu.Lock()
		gotForm = cloned
		mu.Unlock()
		w.Header().Add("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token": "some-access-token", "token_type": "Bearer", "expires_in": 60}`))
	}))
	defer tokenServer.Close()

	discoveryServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		discoveryHits++
		mu.Unlock()
		_, _ = fmt.Fprintf(w, `{"issuer": "issuer", "token_endpoint": %q, "authorization_endpoint": "authorization_endpoint", "jwks_uri": "jwks_uri", "scopes_supported": ["openid"]}`, tokenServer.URL)
	}))
	defer discoveryServer.Close()

	baseConfig := func(aud, grantType string) *aigv1b1.BackendSecurityPolicyOIDC {
		return &aigv1b1.BackendSecurityPolicyOIDC{
			OIDC: egv1a1.OIDC{
				ClientID: ptr.To("clientID"),
				ClientSecret: gwapiv1.SecretObjectReference{
					Name:      "clientSecret",
					Namespace: ptr.To[gwapiv1.Namespace]("default"),
				},
				Provider: egv1a1.OIDCProvider{
					Issuer: discoveryServer.URL,
				},
			},
			Aud:       aud,
			GrantType: grantType,
		}
	}

	t.Run("nil config returns error", func(t *testing.T) {
		_, err := NewOidcTokenProvider(t.Context(), cl, nil, "default", nil)
		require.ErrorContains(t, err, "provided oidc config is nil")
	})

	t.Run("aud set sends audience form param", func(t *testing.T) {
		resetState()
		ctx := oidcv3.InsecureIssuerURLContext(t.Context(), discoveryServer.URL)
		cfg := baseConfig("https://api.example.com/", "")
		provider, err := NewOidcTokenProvider(ctx, cl, cfg, "default", nil)
		require.NoError(t, err)
		// Input config must not be mutated by discovery.
		require.Nil(t, cfg.OIDC.Provider.TokenEndpoint)
		require.Empty(t, cfg.OIDC.Scopes)

		tok, err := provider.GetToken(ctx)
		require.NoError(t, err)
		require.Equal(t, "some-access-token", tok.Token)
		form, _ := readState()
		require.Equal(t, "client_credentials", form.Get("grant_type"))
		require.Equal(t, "https://api.example.com/", form.Get("audience"))
		require.Equal(t, "openid", form.Get("scope"))
	})

	t.Run("empty aud omits audience form param", func(t *testing.T) {
		resetState()
		ctx := oidcv3.InsecureIssuerURLContext(t.Context(), discoveryServer.URL)
		provider, err := NewOidcTokenProvider(ctx, cl, baseConfig("", "client_credentials"), "default", nil)
		require.NoError(t, err)
		tok, err := provider.GetToken(ctx)
		require.NoError(t, err)
		require.Equal(t, "some-access-token", tok.Token)
		form, _ := readState()
		require.Equal(t, "client_credentials", form.Get("grant_type"))
		require.False(t, form.Has("audience"))
	})

	for _, badGrant := range []string{"password", "authorization_code", "refresh_token"} {
		t.Run("rejects unsupported grantType "+badGrant, func(t *testing.T) {
			resetState()
			ctx := oidcv3.InsecureIssuerURLContext(t.Context(), discoveryServer.URL)
			_, err := NewOidcTokenProvider(ctx, cl, baseConfig("https://api.example.com/", badGrant), "default", nil)
			require.ErrorContains(t, err, fmt.Sprintf("unsupported oidc grantType %q", badGrant))
			_, hits := readState()
			require.Zero(t, hits)
		})
	}
}
