// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package controller

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	egv1a1 "github.com/envoyproxy/gateway/api/v1alpha1"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	internaltesting "github.com/envoyproxy/ai-gateway/internal/testing"
)

func setupOAuthTestServer() *httptest.Server {
	mux := http.NewServeMux()

	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		metadata := map[string]interface{}{
			"issuer":                 r.URL.Scheme + "://" + r.Host,
			"authorization_endpoint": r.URL.Scheme + "://" + r.Host + "/auth",
			"token_endpoint":         r.URL.Scheme + "://" + r.Host + "/token",
			// Use HTTP to force the backend TLS Policy discovery.
			"jwks_uri": "https://" + r.Host + "/.well-known/jwks.json",
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(metadata)
	})

	return httptest.NewServer(mux)
}

func TestMCPRouteController_syncMCPRouteSecurityPolicy(t *testing.T) {
	server := setupOAuthTestServer()
	defer server.Close()

	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)

	tests := []struct {
		name           string
		mcpRoute       *aigv1b1.MCPRoute
		extraObjs      []client.Object
		wantSecPol     bool
		wantJWT        bool
		wantAPIKeyAuth *egv1a1.APIKeyAuth
		wantExtAuth    *egv1a1.ExtAuth
		wantBTP        bool
		wantFilter     bool
		wantJWKS       *egv1a1.RemoteJWKS
		wantMergeType  *egv1a1.MergeType
		wantBTPMerge   *egv1a1.MergeType
		wantErr        bool
	}{
		{
			name: "no authentication configured",
			mcpRoute: &aigv1b1.MCPRoute{
				ObjectMeta: metav1.ObjectMeta{Name: "test-route", Namespace: "default"},
				Spec: aigv1b1.MCPRouteSpec{
					SecurityPolicy: &aigv1b1.MCPRouteSecurityPolicy{},
				},
			},
			wantSecPol: false,
			wantJWT:    false,
			wantBTP:    false,
			wantFilter: false,
			wantErr:    false,
		},
		{
			name: "authentication configured",
			mcpRoute: &aigv1b1.MCPRoute{
				ObjectMeta: metav1.ObjectMeta{Name: "test-route", Namespace: "default"},
				Spec: aigv1b1.MCPRouteSpec{
					SecurityPolicy: &aigv1b1.MCPRouteSecurityPolicy{
						OAuth: &aigv1b1.MCPRouteOAuth{
							Issuer:    server.URL,
							Audiences: []string{"test-audience"},
							JWKS: &aigv1b1.JWKS{
								RemoteJWKS: &egv1a1.RemoteJWKS{
									URI: server.URL + "/.well-known/jwks.json",
								},
							},
							ProtectedResourceMetadata: aigv1b1.ProtectedResourceMetadata{
								Resource:                          "https://api.example.com/mcp",
								ScopesSupported:                   []string{"read", "write"},
								ResourceName:                      ptr.To("my cool mcp tools"),
								ResourceSigningAlgValuesSupported: []string{"RS256", "ES256"},
								ResourceDocumentation:             ptr.To("https://api.example.com/docs"),
								ResourcePolicyURI:                 ptr.To("https://api.example.com/policy"),
							},
						},
					},
				},
			},
			wantSecPol: true,
			wantJWT:    true,
			wantBTP:    true,
			wantFilter: true,
			// For HTTP JWKS we don't need a cluster with TLS config.
			wantJWKS: &egv1a1.RemoteJWKS{URI: server.URL + "/.well-known/jwks.json"},
			wantErr:  false,
		},
		{
			name: "authentication configured without jwks - auto discovery",
			mcpRoute: &aigv1b1.MCPRoute{
				ObjectMeta: metav1.ObjectMeta{Name: "test-route", Namespace: "default"},
				Spec: aigv1b1.MCPRouteSpec{
					SecurityPolicy: &aigv1b1.MCPRouteSecurityPolicy{
						OAuth: &aigv1b1.MCPRouteOAuth{
							Issuer:    server.URL,
							Audiences: []string{"test-audience"},
							ProtectedResourceMetadata: aigv1b1.ProtectedResourceMetadata{
								Resource:        "https://api.example.com/mcp",
								ScopesSupported: []string{"read", "write"},
							},
						},
					},
				},
			},
			extraObjs: []client.Object{
				&gwapiv1.BackendTLSPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "non-matching-backend-tls", Namespace: "default"},
					Spec: gwapiv1.BackendTLSPolicySpec{
						Validation: gwapiv1.BackendTLSPolicyValidation{Hostname: gwapiv1.PreciseHostname("example.com")},
						TargetRefs: []gwapiv1.LocalPolicyTargetReferenceWithSectionName{
							{
								LocalPolicyTargetReference: gwapiv1.LocalPolicyTargetReference{
									Group: "gateway.envoyproxy.io/v1alpha1",
									Kind:  "Backend",
									Name:  "non-matching-backend",
								},
							},
						},
					},
				},
				&gwapiv1.BackendTLSPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "jwks-backend-tls", Namespace: "default"},
					Spec: gwapiv1.BackendTLSPolicySpec{
						Validation: gwapiv1.BackendTLSPolicyValidation{Hostname: gwapiv1.PreciseHostname(serverURL.Hostname())},
						TargetRefs: []gwapiv1.LocalPolicyTargetReferenceWithSectionName{
							{
								LocalPolicyTargetReference: gwapiv1.LocalPolicyTargetReference{
									Group: "gateway.envoyproxy.io/v1alpha1",
									Kind:  "Backend",
									Name:  "jwks-backend",
								},
							},
						},
					},
				},
			},
			wantSecPol: true, // JWKS discovery should work with test server.
			wantJWT:    true,
			wantBTP:    true,
			wantFilter: true,
			// For HTTPS JWKS we need a cluster with TLS config.
			wantJWKS: &egv1a1.RemoteJWKS{
				URI: fmt.Sprintf("https://%s/.well-known/jwks.json", serverURL.Host),
				BackendCluster: egv1a1.BackendCluster{
					BackendRefs: []egv1a1.BackendRef{
						{
							BackendObjectReference: gwapiv1.BackendObjectReference{
								Group: ptr.To(gwapiv1.Group("gateway.envoyproxy.io/v1alpha1")),
								Kind:  ptr.To(gwapiv1.Kind("Backend")),
								Name:  "jwks-backend",
							},
						},
					},
				},
			},
			wantErr: false,
		},
		{
			name: "api key authentication configured",
			mcpRoute: &aigv1b1.MCPRoute{
				ObjectMeta: metav1.ObjectMeta{Name: "test-route", Namespace: "default"},
				Spec: aigv1b1.MCPRouteSpec{
					SecurityPolicy: &aigv1b1.MCPRouteSecurityPolicy{
						APIKeyAuth: &egv1a1.APIKeyAuth{
							CredentialRefs: []gwapiv1.SecretObjectReference{
								{Name: "client-keys"},
							},
							ExtractFrom: []*egv1a1.ExtractFrom{
								{Headers: []string{"x-api-key"}},
							},
							ForwardClientIDHeader: ptr.To("x-client-id"),
							Sanitize:              ptr.To(true),
						},
					},
				},
			},
			wantSecPol: true,
			wantJWT:    false,
			wantAPIKeyAuth: &egv1a1.APIKeyAuth{ // expected spec
				CredentialRefs: []gwapiv1.SecretObjectReference{
					{Name: "client-keys"},
				},
				ExtractFrom: []*egv1a1.ExtractFrom{
					{Headers: []string{"x-api-key"}},
				},
				ForwardClientIDHeader: ptr.To("x-client-id"),
				Sanitize:              ptr.To(true),
			},
			wantBTP:    false,
			wantFilter: false,
			wantJWKS:   nil,
			wantErr:    false,
		},
		{
			name: "ext auth configured",
			mcpRoute: &aigv1b1.MCPRoute{
				ObjectMeta: metav1.ObjectMeta{Name: "test-route", Namespace: "default"},
				Spec: aigv1b1.MCPRouteSpec{
					SecurityPolicy: &aigv1b1.MCPRouteSecurityPolicy{
						ExtAuth: &aigv1b1.RouteExtAuth{ExtAuth: egv1a1.ExtAuth{
							GRPC: &egv1a1.GRPCExtAuthService{
								BackendCluster: egv1a1.BackendCluster{
									BackendRefs: []egv1a1.BackendRef{
										{
											BackendObjectReference: gwapiv1.BackendObjectReference{
												Name: "grpc-service",
												Port: ptr.To(gwapiv1.PortNumber(1073)),
											},
										},
									},
								},
							},
						}},
					},
				},
			},
			wantSecPol: true,
			wantJWT:    false,
			wantExtAuth: &egv1a1.ExtAuth{
				GRPC: &egv1a1.GRPCExtAuthService{
					BackendCluster: egv1a1.BackendCluster{
						BackendRefs: []egv1a1.BackendRef{
							{
								BackendObjectReference: gwapiv1.BackendObjectReference{
									Name: "grpc-service",
									Port: ptr.To(gwapiv1.PortNumber(1073)),
								},
							},
						},
					},
				},
			},
			wantBTP:    false,
			wantFilter: false,
			wantJWKS:   nil,
			wantErr:    false,
		},
		{
			name: "api key authentication and ext auth configured",
			mcpRoute: &aigv1b1.MCPRoute{
				ObjectMeta: metav1.ObjectMeta{Name: "test-route", Namespace: "default"},
				Spec: aigv1b1.MCPRouteSpec{
					SecurityPolicy: &aigv1b1.MCPRouteSecurityPolicy{
						APIKeyAuth: &egv1a1.APIKeyAuth{
							CredentialRefs: []gwapiv1.SecretObjectReference{
								{Name: "client-keys"},
							},
							ExtractFrom: []*egv1a1.ExtractFrom{
								{Headers: []string{"x-api-key"}},
							},
							ForwardClientIDHeader: ptr.To("x-client-id"),
							Sanitize:              ptr.To(true),
						},
						ExtAuth: &aigv1b1.RouteExtAuth{ExtAuth: egv1a1.ExtAuth{
							GRPC: &egv1a1.GRPCExtAuthService{
								BackendCluster: egv1a1.BackendCluster{
									BackendRefs: []egv1a1.BackendRef{
										{
											BackendObjectReference: gwapiv1.BackendObjectReference{
												Name: "grpc-service",
												Port: ptr.To(gwapiv1.PortNumber(1073)),
											},
										},
									},
								},
							},
						}},
					},
				},
			},
			wantSecPol: true,
			wantJWT:    false,
			wantAPIKeyAuth: &egv1a1.APIKeyAuth{ // expected spec
				CredentialRefs: []gwapiv1.SecretObjectReference{
					{Name: "client-keys"},
				},
				ExtractFrom: []*egv1a1.ExtractFrom{
					{Headers: []string{"x-api-key"}},
				},
				ForwardClientIDHeader: ptr.To("x-client-id"),
				Sanitize:              ptr.To(true),
			},
			wantExtAuth: &egv1a1.ExtAuth{
				GRPC: &egv1a1.GRPCExtAuthService{
					BackendCluster: egv1a1.BackendCluster{
						BackendRefs: []egv1a1.BackendRef{
							{
								BackendObjectReference: gwapiv1.BackendObjectReference{
									Name: "grpc-service",
									Port: ptr.To(gwapiv1.PortNumber(1073)),
								},
							},
						},
					},
				},
			},
			wantBTP:    false,
			wantFilter: false,
			wantJWKS:   nil,
			wantErr:    false,
		},
		{
			name: "oauth configured with mergeType on SecurityPolicy and BackendTrafficPolicy",
			mcpRoute: &aigv1b1.MCPRoute{
				ObjectMeta: metav1.ObjectMeta{Name: "test-route", Namespace: "default"},
				Spec: aigv1b1.MCPRouteSpec{
					SecurityPolicy: &aigv1b1.MCPRouteSecurityPolicy{
						MergeType: ptr.To(egv1a1.StrategicMerge),
						OAuth: &aigv1b1.MCPRouteOAuth{
							Issuer:    server.URL,
							Audiences: []string{"test-audience"},
							JWKS: &aigv1b1.JWKS{
								RemoteJWKS: &egv1a1.RemoteJWKS{
									URI: server.URL + "/.well-known/jwks.json",
								},
							},
							ProtectedResourceMetadata: aigv1b1.ProtectedResourceMetadata{
								Resource:        "https://api.example.com/mcp",
								ScopesSupported: []string{"read", "write"},
							},
						},
					},
					BackendTrafficPolicy: &aigv1b1.MCPRouteBackendTrafficPolicy{
						MergeType: ptr.To(egv1a1.StrategicMerge),
					},
				},
			},
			wantSecPol:    true,
			wantJWT:       true,
			wantBTP:       true,
			wantFilter:    true,
			wantJWKS:      &egv1a1.RemoteJWKS{URI: server.URL + "/.well-known/jwks.json"},
			wantMergeType: ptr.To(egv1a1.StrategicMerge),
			wantBTPMerge:  ptr.To(egv1a1.StrategicMerge),
			wantErr:       false,
		},
		{
			name: "api key authentication configured with mergeType on SecurityPolicy only",
			mcpRoute: &aigv1b1.MCPRoute{
				ObjectMeta: metav1.ObjectMeta{Name: "test-route", Namespace: "default"},
				Spec: aigv1b1.MCPRouteSpec{
					SecurityPolicy: &aigv1b1.MCPRouteSecurityPolicy{
						MergeType: ptr.To(egv1a1.StrategicMerge),
						APIKeyAuth: &egv1a1.APIKeyAuth{
							CredentialRefs: []gwapiv1.SecretObjectReference{
								{Name: "client-keys"},
							},
							ExtractFrom: []*egv1a1.ExtractFrom{
								{Headers: []string{"x-api-key"}},
							},
						},
					},
				},
			},
			wantSecPol: true,
			wantJWT:    false,
			wantAPIKeyAuth: &egv1a1.APIKeyAuth{
				CredentialRefs: []gwapiv1.SecretObjectReference{
					{Name: "client-keys"},
				},
				ExtractFrom: []*egv1a1.ExtractFrom{
					{Headers: []string{"x-api-key"}},
				},
			},
			wantBTP:       false,
			wantFilter:    false,
			wantMergeType: ptr.To(egv1a1.StrategicMerge),
			wantErr:       false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := requireNewFakeClientWithIndexesForMCP(t)
			eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
			c := NewMCPRouteController(fakeClient, nil, logr.Discard(), eventCh.Ch)

			err := fakeClient.Create(t.Context(), tt.mcpRoute)
			require.NoError(t, err)
			for _, obj := range tt.extraObjs {
				err = fakeClient.Create(t.Context(), obj)
				require.NoError(t, err)
			}

			httpRouteName := "test-http-route"
			_, err = c.syncMCPRouteSecurityPolicy(t.Context(), tt.mcpRoute, httpRouteName)

			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)

			securityPolicyName := internalapi.MCPGeneratedResourceCommonPrefix + tt.mcpRoute.Name
			var securityPolicy egv1a1.SecurityPolicy
			secPolErr := fakeClient.Get(t.Context(), client.ObjectKey{Name: securityPolicyName, Namespace: tt.mcpRoute.Namespace}, &securityPolicy)

			if tt.wantSecPol {
				require.NoError(t, secPolErr, "SecurityPolicy should exist")
				if tt.wantJWT {
					require.NotNil(t, securityPolicy.Spec.JWT)
					require.NotEmpty(t, securityPolicy.Spec.JWT.Providers)
					if tt.wantJWKS != nil {
						require.Equal(t, tt.wantJWKS, securityPolicy.Spec.JWT.Providers[0].RemoteJWKS)
					}
				} else {
					require.Nil(t, securityPolicy.Spec.JWT)
				}

				if tt.wantAPIKeyAuth != nil {
					require.NotNil(t, securityPolicy.Spec.APIKeyAuth)
					require.Equal(t, tt.wantAPIKeyAuth, securityPolicy.Spec.APIKeyAuth)
				} else {
					require.Nil(t, securityPolicy.Spec.APIKeyAuth)
				}

				if tt.wantExtAuth != nil {
					require.NotNil(t, securityPolicy.Spec.ExtAuth)
					require.Equal(t, tt.wantExtAuth, securityPolicy.Spec.ExtAuth)
				} else {
					require.Nil(t, securityPolicy.Spec.ExtAuth)
				}

				// The SecurityPolicy should only apply to the HTTPRoute MCP proxy rule.
				// However, since HTTPRouteRule name is experimental in Gateway API, and some vendors (e.g. GKE Gateway) do not
				// support it yet, we currently do not set the sectionName to avoid compatibility issues.
				// The authn filters will be removed from backend routes in the extension server.
				// TODO: use sectionName to target the MCP proxy rule only when the HTTPRouteRule name is in stable channel.
				require.Nil(t, securityPolicy.Spec.TargetRefs[0].SectionName)

				require.Equal(t, tt.wantMergeType, securityPolicy.Spec.MergeType)

			} else {
				require.Error(t, secPolErr, "SecurityPolicy should not exist")
			}

			backendTrafficPolicyName := internalapi.MCPGeneratedResourceCommonPrefix + tt.mcpRoute.Name + oauthProtectedResourceMetadataSuffix
			var backendTrafficPolicy egv1a1.BackendTrafficPolicy
			btpErr := fakeClient.Get(t.Context(), client.ObjectKey{Name: backendTrafficPolicyName, Namespace: tt.mcpRoute.Namespace}, &backendTrafficPolicy)

			if tt.wantBTP {
				require.NoError(t, btpErr, "BackendTrafficPolicy should exist")
				require.Equal(t, tt.wantBTPMerge, backendTrafficPolicy.Spec.MergeType)
			} else {
				require.Error(t, btpErr, "BackendTrafficPolicy should not exist")
			}

			httpRouteFilterName := internalapi.MCPGeneratedResourceCommonPrefix + tt.mcpRoute.Name + oauthAuthServerMetadataSuffix
			var httpRouteFilter egv1a1.HTTPRouteFilter
			filterErr := fakeClient.Get(t.Context(), client.ObjectKey{Name: httpRouteFilterName, Namespace: tt.mcpRoute.Namespace}, &httpRouteFilter)

			if tt.wantFilter {
				require.NoError(t, filterErr, "authorization server HTTPRouteFilter should exist")
			} else {
				require.Error(t, filterErr, "authorization server HTTPRouteFilter should not exist")
			}
		})
	}
}

// TestMCPRouteController_tryGetBackendsForJWKS_order checks that the backend refs copied into the generated
// SecurityPolicy do not depend on the order the cache lists the BackendTLSPolicies in: the policy is rewritten on
// every reconcile and the controller owns it, so an order that changed between reconciles would re-enqueue the route.
func TestMCPRouteController_tryGetBackendsForJWKS_order(t *testing.T) {
	policy := func(name, backend string) *gwapiv1.BackendTLSPolicy {
		return &gwapiv1.BackendTLSPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: gwapiv1.BackendTLSPolicySpec{
				Validation: gwapiv1.BackendTLSPolicyValidation{Hostname: "jwks.example.com"},
				TargetRefs: []gwapiv1.LocalPolicyTargetReferenceWithSectionName{{
					LocalPolicyTargetReference: gwapiv1.LocalPolicyTargetReference{Group: "gateway.envoyproxy.io", Kind: "Backend", Name: gwapiv1.ObjectName(backend)},
				}},
			},
		}
	}
	// The policy names sort opposite to their backend names, so a cache that lists the policies by name (the fake
	// client does) yields backend-c, backend-b, backend-a; only the sort in tryGetBackendsForJWKS gives spec order.
	fakeClient := fake.NewClientBuilder().WithScheme(Scheme).
		WithObjects(policy("tls-1", "backend-c"), policy("tls-2", "backend-b"), policy("tls-3", "backend-a")).Build()
	c := NewMCPRouteController(fakeClient, nil, logr.Discard(), nil)
	refs, err := c.tryGetBackendsForJWKS(t.Context(), "https://jwks.example.com/.well-known/jwks.json")
	require.NoError(t, err)
	names := make([]string, 0, len(refs))
	for _, ref := range refs {
		names = append(names, string(ref.Name))
	}
	require.Equal(t, []string{"backend-a", "backend-b", "backend-c"}, names)
}

func TestMCPRouteControllerCleanupSecurityPolicyResources(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexesForMCP(t)
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	c := NewMCPRouteController(fakeClient, nil, logr.Discard(), eventCh.Ch)

	mcpRoute := &aigv1b1.MCPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "test-route", Namespace: "default"},
		Spec: aigv1b1.MCPRouteSpec{
			SecurityPolicy: &aigv1b1.MCPRouteSecurityPolicy{
				OAuth: &aigv1b1.MCPRouteOAuth{
					Issuer:    "https://auth.example.com",
					Audiences: []string{"test-audience"},
					JWKS: &aigv1b1.JWKS{
						RemoteJWKS: &egv1a1.RemoteJWKS{
							URI: "https://auth.example.com/.well-known/jwks.json",
						},
					},
					ProtectedResourceMetadata: aigv1b1.ProtectedResourceMetadata{
						Resource:        "https://api.example.com/mcp",
						ScopesSupported: []string{"read", "write"},
					},
				},
			},
		},
	}

	err := fakeClient.Create(t.Context(), mcpRoute)
	require.NoError(t, err)

	httpRouteName := "test-http-route"

	_, err = c.syncMCPRouteSecurityPolicy(t.Context(), mcpRoute, httpRouteName)
	require.NoError(t, err)

	securityPolicyName := internalapi.MCPGeneratedResourceCommonPrefix + mcpRoute.Name
	backendTrafficPolicyName := internalapi.MCPGeneratedResourceCommonPrefix + mcpRoute.Name + oauthProtectedResourceMetadataSuffix
	authServerMetadataFilterName := internalapi.MCPGeneratedResourceCommonPrefix + mcpRoute.Name + oauthAuthServerMetadataSuffix

	var securityPolicy egv1a1.SecurityPolicy
	err = fakeClient.Get(t.Context(), client.ObjectKey{Name: securityPolicyName, Namespace: mcpRoute.Namespace}, &securityPolicy)
	require.NoError(t, err, "SecurityPolicy should exist before cleanup")

	var backendTrafficPolicy egv1a1.BackendTrafficPolicy
	err = fakeClient.Get(t.Context(), client.ObjectKey{Name: backendTrafficPolicyName, Namespace: mcpRoute.Namespace}, &backendTrafficPolicy)
	require.NoError(t, err, "BackendTrafficPolicy should exist before cleanup")

	var authServerMetadataFilter egv1a1.HTTPRouteFilter
	err = fakeClient.Get(t.Context(), client.ObjectKey{Name: authServerMetadataFilterName, Namespace: mcpRoute.Namespace}, &authServerMetadataFilter)
	require.NoError(t, err, "Authorization Server Metadata HTTPRouteFilter should exist before cleanup")

	mcpRouteWithoutSecurityPolicy := mcpRoute.DeepCopy()
	mcpRouteWithoutSecurityPolicy.Spec.SecurityPolicy = nil

	_, err = c.syncMCPRouteSecurityPolicy(t.Context(), mcpRouteWithoutSecurityPolicy, httpRouteName)
	require.NoError(t, err)

	err = fakeClient.Get(t.Context(), client.ObjectKey{Name: securityPolicyName, Namespace: mcpRoute.Namespace}, &securityPolicy)
	require.Error(t, err, "SecurityPolicy should be deleted after cleanup")
	require.True(t, apierrors.IsNotFound(err), "SecurityPolicy should not be found after cleanup")

	err = fakeClient.Get(t.Context(), client.ObjectKey{Name: backendTrafficPolicyName, Namespace: mcpRoute.Namespace}, &backendTrafficPolicy)
	require.Error(t, err, "BackendTrafficPolicy should be deleted after cleanup")
	require.True(t, apierrors.IsNotFound(err), "BackendTrafficPolicy should not be found after cleanup")

	err = fakeClient.Get(t.Context(), client.ObjectKey{Name: authServerMetadataFilterName, Namespace: mcpRoute.Namespace}, &authServerMetadataFilter)
	require.Error(t, err, "Authorization Server Metadata HTTPRouteFilter should be deleted after cleanup")
	require.True(t, apierrors.IsNotFound(err), "Authorization Server Metadata HTTPRouteFilter should not be found after cleanup")
}

func TestMCPRouteController_syncMCPRouteSecurityPolicy_DisableOAuthKeepsAPIKey(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexesForMCP(t)
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	c := NewMCPRouteController(fakeClient, nil, logr.Discard(), eventCh.Ch)

	securityPolicy := &aigv1b1.MCPRouteSecurityPolicy{
		OAuth: &aigv1b1.MCPRouteOAuth{
			Issuer: "https://auth.example.com",
			JWKS: &aigv1b1.JWKS{
				RemoteJWKS: &egv1a1.RemoteJWKS{
					URI: "https://auth.example.com/.well-known/jwks.json",
				},
			},
			ProtectedResourceMetadata: aigv1b1.ProtectedResourceMetadata{Resource: "https://api.example.com/mcp"},
		},
		APIKeyAuth: &egv1a1.APIKeyAuth{
			CredentialRefs: []gwapiv1.SecretObjectReference{{Name: "client-keys"}},
			ExtractFrom:    []*egv1a1.ExtractFrom{{Headers: []string{"x-api-key"}}},
		},
	}

	mcpRoute := &aigv1b1.MCPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "test-route", Namespace: "default"},
		Spec:       aigv1b1.MCPRouteSpec{SecurityPolicy: securityPolicy.DeepCopy()},
	}

	require.NoError(t, fakeClient.Create(t.Context(), mcpRoute))

	httpRouteName := "test-http-route"
	requireSyncedSecurityPolicy(t, c, mcpRoute, httpRouteName)

	securityPolicyName := internalapi.MCPGeneratedResourceCommonPrefix + mcpRoute.Name
	backendTrafficPolicyName := oauthProtectedResourceMetadataName(mcpRoute.Name)
	authServerMetadataFilterName := oauthAuthServerMetadataFilterName(mcpRoute.Name)

	// Ensure OAuth resources exist after initial reconciliation.
	var sp egv1a1.SecurityPolicy
	require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKey{Name: securityPolicyName, Namespace: mcpRoute.Namespace}, &sp))
	require.NotNil(t, sp.Spec.JWT)
	require.NotNil(t, sp.Spec.APIKeyAuth)

	require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKey{Name: backendTrafficPolicyName, Namespace: mcpRoute.Namespace}, &egv1a1.BackendTrafficPolicy{}))
	require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKey{Name: authServerMetadataFilterName, Namespace: mcpRoute.Namespace}, &egv1a1.HTTPRouteFilter{}))

	// Remove OAuth configuration and reconcile again.
	mcpRoute.Spec.SecurityPolicy.OAuth = nil
	require.NoError(t, fakeClient.Update(t.Context(), mcpRoute))
	requireSyncedSecurityPolicy(t, c, mcpRoute, httpRouteName)

	// SecurityPolicy should remain with API key config only.
	require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKey{Name: securityPolicyName, Namespace: mcpRoute.Namespace}, &sp))
	require.Nil(t, sp.Spec.JWT)
	require.NotNil(t, sp.Spec.APIKeyAuth)

	// OAuth-specific resources should be removed.
	err := fakeClient.Get(t.Context(), client.ObjectKey{Name: backendTrafficPolicyName, Namespace: mcpRoute.Namespace}, &egv1a1.BackendTrafficPolicy{})
	require.Error(t, err)
	require.True(t, apierrors.IsNotFound(err))

	err = fakeClient.Get(t.Context(), client.ObjectKey{Name: authServerMetadataFilterName, Namespace: mcpRoute.Namespace}, &egv1a1.HTTPRouteFilter{})
	require.Error(t, err)
	require.True(t, apierrors.IsNotFound(err))
}

func TestMCPRouteController_syncMCPRouteSecurityPolicy_ClaimToHeaders(t *testing.T) {
	// Test that ClaimToHeaders from MCPRoute OAuth config are correctly configured
	// in the SecurityPolicy's JWTProvider.
	fakeClient := requireNewFakeClientWithIndexesForMCP(t)
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	c := NewMCPRouteController(fakeClient, nil, logr.Discard(), eventCh.Ch)

	mcpRoute := &aigv1b1.MCPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "test-route", Namespace: "default"},
		Spec: aigv1b1.MCPRouteSpec{
			SecurityPolicy: &aigv1b1.MCPRouteSecurityPolicy{
				OAuth: &aigv1b1.MCPRouteOAuth{
					Issuer:    "https://auth.example.com",
					Audiences: []string{"test-audience"},
					JWKS: &aigv1b1.JWKS{
						RemoteJWKS: &egv1a1.RemoteJWKS{
							URI: "https://auth.example.com/.well-known/jwks.json",
						},
					},
					ProtectedResourceMetadata: aigv1b1.ProtectedResourceMetadata{
						Resource: "https://api.example.com/mcp",
					},
					ClaimToHeaders: []egv1a1.ClaimToHeader{
						{Claim: "sub", Header: "X-User-Id"},
						{Claim: "email", Header: "X-User-Email"},
						{Claim: "realm_access.roles", Header: "X-User-Roles"},
					},
				},
			},
		},
	}

	require.NoError(t, fakeClient.Create(t.Context(), mcpRoute))

	httpRouteName := "test-http-route"
	requireSyncedSecurityPolicy(t, c, mcpRoute, httpRouteName)

	// Verify SecurityPolicy was created with ClaimToHeaders.
	securityPolicyName := internalapi.MCPGeneratedResourceCommonPrefix + mcpRoute.Name
	var sp egv1a1.SecurityPolicy
	require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKey{Name: securityPolicyName, Namespace: mcpRoute.Namespace}, &sp))

	require.NotNil(t, sp.Spec.JWT)
	require.Len(t, sp.Spec.JWT.Providers, 1)

	provider := sp.Spec.JWT.Providers[0]
	require.Len(t, provider.ClaimToHeaders, 4)
	// The gateway always projects the verified "sub" claim into the trusted subject header first,
	// so the MCP proxy can read the subject without re-parsing the client-controlled token.
	require.Equal(t, egv1a1.ClaimToHeader{Claim: "sub", Header: internalapi.MCPSubjectHeader}, provider.ClaimToHeaders[0])
	require.Equal(t, egv1a1.ClaimToHeader{Claim: "sub", Header: "X-User-Id"}, provider.ClaimToHeaders[1])
	require.Equal(t, egv1a1.ClaimToHeader{Claim: "email", Header: "X-User-Email"}, provider.ClaimToHeaders[2])
	require.Equal(t, egv1a1.ClaimToHeader{Claim: "realm_access.roles", Header: "X-User-Roles"}, provider.ClaimToHeaders[3])

	// The provider name keys the verified payload in the jwt_authn dynamic metadata, which the
	// extension server renders into internalapi.MCPJWTClaimsHeader for the MCP proxy.
	require.Equal(t, internalapi.MCPJWTProviderName, provider.Name)
	// The token must only be extracted from the Authorization Bearer header, never from the
	// access_token query parameter.
	require.Equal(t, &egv1a1.JWTExtractor{
		Headers: []egv1a1.JWTHeaderExtractor{{Name: "Authorization", ValuePrefix: ptr.To("Bearer ")}},
	}, provider.ExtractFrom)
}

func Test_buildWWWAuthenticateHeaderValue(t *testing.T) {
	tests := []struct {
		name     string
		metadata *aigv1b1.ProtectedResourceMetadata
		expected string
	}{
		{
			name: "https URL with path",
			metadata: &aigv1b1.ProtectedResourceMetadata{
				Resource: "https://api.example.com/mcp/v1",
			},
			expected: `Bearer error="invalid_token", error_description="The access token is missing or invalid", resource_metadata="https://api.example.com/.well-known/oauth-protected-resource/mcp/v1"`,
		},
		{
			name: "https URL without path",
			metadata: &aigv1b1.ProtectedResourceMetadata{
				Resource: "https://api.example.com",
			},
			expected: `Bearer error="invalid_token", error_description="The access token is missing or invalid", resource_metadata="https://api.example.com/.well-known/oauth-protected-resource"`,
		},
		{
			name: "https URL with trailing slash",
			metadata: &aigv1b1.ProtectedResourceMetadata{
				Resource: "https://api.example.com/mcp/",
			},
			expected: `Bearer error="invalid_token", error_description="The access token is missing or invalid", resource_metadata="https://api.example.com/.well-known/oauth-protected-resource/mcp"`,
		},
		{
			name: "http URL with path",
			metadata: &aigv1b1.ProtectedResourceMetadata{
				Resource: "http://api.example.com/mcp/v1",
			},
			expected: `Bearer error="invalid_token", error_description="The access token is missing or invalid", resource_metadata="http://api.example.com/.well-known/oauth-protected-resource/mcp/v1"`,
		},
		{
			name: "http URL without path",
			metadata: &aigv1b1.ProtectedResourceMetadata{
				Resource: "http://api.example.com",
			},
			expected: `Bearer error="invalid_token", error_description="The access token is missing or invalid", resource_metadata="http://api.example.com/.well-known/oauth-protected-resource"`,
		},
		{
			name: "http URL with trailing slash",
			metadata: &aigv1b1.ProtectedResourceMetadata{
				Resource: "http://api.example.com/mcp/",
			},
			expected: `Bearer error="invalid_token", error_description="The access token is missing or invalid", resource_metadata="http://api.example.com/.well-known/oauth-protected-resource/mcp"`,
		},
		{
			name: "URL with port number https",
			metadata: &aigv1b1.ProtectedResourceMetadata{
				Resource: "https://api.example.com:8080/mcp",
			},
			expected: `Bearer error="invalid_token", error_description="The access token is missing or invalid", resource_metadata="https://api.example.com:8080/.well-known/oauth-protected-resource/mcp"`,
		},
		{
			name: "URL with port number http",
			metadata: &aigv1b1.ProtectedResourceMetadata{
				Resource: "http://api.example.com:8080/mcp",
			},
			expected: `Bearer error="invalid_token", error_description="The access token is missing or invalid", resource_metadata="http://api.example.com:8080/.well-known/oauth-protected-resource/mcp"`,
		},
		{
			name: "complex path with multiple segments",
			metadata: &aigv1b1.ProtectedResourceMetadata{
				Resource: "https://api.example.com/v1/mcp/endpoint",
			},
			expected: `Bearer error="invalid_token", error_description="The access token is missing or invalid", resource_metadata="https://api.example.com/.well-known/oauth-protected-resource/v1/mcp/endpoint"`,
		},
		{
			name: "with empty scopes supported",
			metadata: &aigv1b1.ProtectedResourceMetadata{
				Resource:        "https://api.example.com/mcp",
				ScopesSupported: []string{},
			},
			expected: `Bearer error="invalid_token", error_description="The access token is missing or invalid", resource_metadata="https://api.example.com/.well-known/oauth-protected-resource/mcp"`,
		},
		{
			name: "with single scope supported",
			metadata: &aigv1b1.ProtectedResourceMetadata{
				Resource:        "https://api.example.com/mcp",
				ScopesSupported: []string{"read"},
			},
			expected: `Bearer error="invalid_token", error_description="The access token is missing or invalid", resource_metadata="https://api.example.com/.well-known/oauth-protected-resource/mcp", scope="read"`,
		},
		{
			name: "with multiple scopes supported",
			metadata: &aigv1b1.ProtectedResourceMetadata{
				Resource:        "https://api.example.com/mcp",
				ScopesSupported: []string{"read", "write"},
			},
			expected: `Bearer error="invalid_token", error_description="The access token is missing or invalid", resource_metadata="https://api.example.com/.well-known/oauth-protected-resource/mcp", scope="read write"`,
		},
		{
			name: "pinned resource with a percent-encoded path",
			metadata: &aigv1b1.ProtectedResourceMetadata{
				Resource: "https://api.example.com/my%20mcp",
			},
			expected: `Bearer error="invalid_token", error_description="The access token is missing or invalid", resource_metadata="https://api.example.com/.well-known/oauth-protected-resource/my%%20mcp"`,
		},
		{
			name: "scope containing a percent sign",
			metadata: &aigv1b1.ProtectedResourceMetadata{
				Resource:        "https://api.example.com/mcp",
				ScopesSupported: []string{"read%write"},
			},
			expected: `Bearer error="invalid_token", error_description="The access token is missing or invalid", resource_metadata="https://api.example.com/.well-known/oauth-protected-resource/mcp", scope="read%%write"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := buildWWWAuthenticateHeaderValue(tt.metadata, "/mcp")
			require.Equal(t, tt.expected, result)
		})
	}

	// When resource is omitted the URL is left for Envoy to expand per response, since the 401
	// is produced by the JWT filter before the request reaches the MCP proxy.
	t.Run("resource omitted defers to Envoy substitution", func(t *testing.T) {
		require.Equal(t,
			`Bearer error="invalid_token", error_description="The access token is missing or invalid", `+
				`resource_metadata="%REQ(X-FORWARDED-PROTO?:SCHEME)%://%REQ(:AUTHORITY)%/.well-known/oauth-protected-resource/mcp"`,
			buildWWWAuthenticateHeaderValue(&aigv1b1.ProtectedResourceMetadata{}, "/mcp"))
	})

	t.Run("resource omitted with custom path", func(t *testing.T) {
		require.Equal(t,
			`Bearer error="invalid_token", error_description="The access token is missing or invalid", `+
				`resource_metadata="%REQ(X-FORWARDED-PROTO?:SCHEME)%://%REQ(:AUTHORITY)%/.well-known/oauth-protected-resource/tenant/mcp", scope="read"`,
			buildWWWAuthenticateHeaderValue(&aigv1b1.ProtectedResourceMetadata{
				ScopesSupported: []string{"read"},
			}, "/tenant/mcp"))
	})

	// A percent-encoded serving path must survive as data. Envoy treats a single "%" as the
	// start of a command operator, so the path's "%" is doubled and the %REQ operators are not.
	t.Run("resource omitted with a percent-encoded path", func(t *testing.T) {
		require.Equal(t,
			`Bearer error="invalid_token", error_description="The access token is missing or invalid", `+
				`resource_metadata="%REQ(X-FORWARDED-PROTO?:SCHEME)%://%REQ(:AUTHORITY)%/.well-known/oauth-protected-resource/my%%20mcp"`,
			buildWWWAuthenticateHeaderValue(&aigv1b1.ProtectedResourceMetadata{}, "/my%20mcp/"))
	})
}

func Test_fetchOAuthServerMetadata(t *testing.T) {
	tests := []struct {
		name           string
		issuerPath     string
		authSeverURL   string
		forcedFailures int
		wantStatusCode int
	}{
		{
			name:           "root path empty",
			issuerPath:     "",
			authSeverURL:   "/.well-known/oauth-authorization-server",
			forcedFailures: 0,
			wantStatusCode: http.StatusOK,
		},
		{
			name:           "root path trailing slash",
			issuerPath:     "/",
			authSeverURL:   "/.well-known/oauth-authorization-server",
			forcedFailures: 0,
			wantStatusCode: http.StatusOK,
		},
		{
			name:           "well-known at the end",
			issuerPath:     "/some/path",
			authSeverURL:   "/some/path/.well-known/oauth-authorization-server",
			forcedFailures: 0,
			wantStatusCode: http.StatusOK,
		},
		{
			name:           "well-known after issuer",
			issuerPath:     "/some/path",
			authSeverURL:   "/.well-known/oauth-authorization-server/some/path",
			forcedFailures: 0,
			wantStatusCode: http.StatusOK,
		},
		{
			name:           "oidc well-known at the end",
			issuerPath:     "/some/path",
			authSeverURL:   "/some/path/.well-known/openid-configuration",
			forcedFailures: 0,
			wantStatusCode: http.StatusOK,
		},
		{
			name:           "oidc well-known after issuer",
			issuerPath:     "/some/path",
			authSeverURL:   "/.well-known/openid-configuration/some/path",
			forcedFailures: 0,
			wantStatusCode: http.StatusOK,
		},
		{
			name:           "unknown failure",
			issuerPath:     "/",
			authSeverURL:   "/.well-known/oauth-authorization-server",
			forcedFailures: 1, // Allow to self-heal before the backoff retries are exhausted.
			wantStatusCode: http.StatusOK,
		},
		{
			name:           "unknown failure",
			issuerPath:     "/",
			authSeverURL:   "/.well-known/oauth-authorization-server",
			forcedFailures: 20, // Do not allow to self-heal before the backoff retries are exhausted.
			wantStatusCode: http.StatusInternalServerError,
		},
		{
			name:           "no valid URL found",
			issuerPath:     "/",
			authSeverURL:   "/not-a-well-known",
			forcedFailures: 0,
			wantStatusCode: http.StatusNotFound,
		},
	}

	handler := func(failCount int) http.HandlerFunc {
		failures := 0
		return func(w http.ResponseWriter, r *http.Request) {
			if failures < failCount {
				w.WriteHeader(http.StatusInternalServerError)
				failures++
				return
			}
			w.WriteHeader(http.StatusOK)
			w.Header().Set("Content-Type", "application/json")
			metadata := map[string]interface{}{
				"issuer":                 "http://" + r.Host,
				"authorization_endpoint": "http://" + r.Host + "/auth",
				"token_endpoint":         "http://" + r.Host + "/token",
				// Use HTTP to force the backend TLS Policy discovery.
				"jwks_uri": "https://" + r.Host + "/.well-known/jwks.json",
			}
			_ = json.NewEncoder(w).Encode(metadata)
		}
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc(tt.authSeverURL, handler(tt.forcedFailures))

			server := httptest.NewServer(mux)
			t.Cleanup(server.Close)
			addr := server.Listener.Addr().String()

			// Use a small backoff timeout that allows the test to configure a number of attempts
			// to force failures or self-healing.
			metadata, err := fetchOAuthAuthServerMetadata(server.URL+tt.issuerPath, "", 1*time.Second)

			if tt.wantStatusCode != http.StatusOK {
				var httpError *httpError
				require.ErrorAs(t, err, &httpError)
				require.Equal(t, tt.wantStatusCode, httpError.statusCode)
				require.Nil(t, metadata)
			} else {
				require.NoError(t, err)
				require.Equal(t, "http://"+addr, metadata.Issuer)
				require.Equal(t, "http://"+addr+"/auth", metadata.AuthorizationEndpoint)
				require.Equal(t, "http://"+addr+"/token", metadata.TokenEndpoint)
				require.Equal(t, "https://"+addr+"/.well-known/jwks.json", metadata.JwksURI)
			}
		})
	}
}

// Test_fetchOAuthServerMetadata_unusableDocument covers authorization servers that answer 200 at a
// well-known path they do not actually implement, returning an empty or incomplete document.
// Those must count as a miss so that the remaining URL variants are still tried.
func Test_fetchOAuthServerMetadata_unusableDocument(t *testing.T) {
	const issuerPath = "/some/path"

	// The URL variants are tried in this order.
	var (
		firstVariant = "/.well-known/oauth-authorization-server" + issuerPath
		lastVariant  = issuerPath + "/.well-known/openid-configuration"
	)

	writeJSON := func(body map[string]interface{}) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(body)
		}
	}

	completeDocument := func(w http.ResponseWriter, r *http.Request) {
		writeJSON(map[string]interface{}{
			"issuer":                 "http://" + r.Host + issuerPath,
			"authorization_endpoint": "http://" + r.Host + "/auth",
			"token_endpoint":         "http://" + r.Host + "/token",
		})(w, r)
	}

	t.Run("falls through an empty document to a later variant", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc(firstVariant, writeJSON(map[string]interface{}{}))
		mux.HandleFunc(lastVariant, completeDocument)

		server := httptest.NewServer(mux)
		t.Cleanup(server.Close)
		addr := server.Listener.Addr().String()

		metadata, err := fetchOAuthAuthServerMetadata(server.URL+issuerPath, "", 1*time.Second)
		require.NoError(t, err)
		require.Equal(t, "http://"+addr+issuerPath, metadata.Issuer)
		require.Equal(t, "http://"+addr+"/auth", metadata.AuthorizationEndpoint)
		require.Equal(t, "http://"+addr+"/token", metadata.TokenEndpoint)
	})

	t.Run("does not leak fields from an incomplete document", func(t *testing.T) {
		mux := http.NewServeMux()
		// Valid JSON, but without the members needed to drive an authorization flow.
		mux.HandleFunc(firstVariant, writeJSON(map[string]interface{}{
			"jwks_uri": "https://leaked.example.com/keys",
		}))
		mux.HandleFunc(lastVariant, completeDocument)

		server := httptest.NewServer(mux)
		t.Cleanup(server.Close)

		metadata, err := fetchOAuthAuthServerMetadata(server.URL+issuerPath, "", 1*time.Second)
		require.NoError(t, err)
		require.Empty(t, metadata.JwksURI, "jwks_uri from a rejected variant must not survive")
	})

	t.Run("fails when no variant yields a usable document", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc(lastVariant, writeJSON(map[string]interface{}{}))

		server := httptest.NewServer(mux)
		t.Cleanup(server.Close)

		metadata, err := fetchOAuthAuthServerMetadata(server.URL+issuerPath, "", 1*time.Second)
		require.Nil(t, metadata)
		var invalidErr *invalidMetadataError
		require.ErrorAs(t, err, &invalidErr)
		require.ErrorContains(t, err, "missing issuer")
	})

	// discoverJWKSURI only needs jwks_uri, so a document without the authorization flow endpoints
	// must still reach that caller rather than being rejected by the fetcher.
	t.Run("accepts a document without the authorization flow endpoints", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc(firstVariant, writeJSON(map[string]interface{}{}))
		mux.HandleFunc(lastVariant, writeJSON(map[string]interface{}{
			"issuer":   "https://idp.example.com",
			"jwks_uri": "https://idp.example.com/keys",
		}))

		server := httptest.NewServer(mux)
		t.Cleanup(server.Close)

		metadata, err := fetchOAuthAuthServerMetadata(server.URL+issuerPath, "", 1*time.Second)
		require.NoError(t, err)
		require.Equal(t, "https://idp.example.com/keys", metadata.JwksURI)
	})

	t.Run("falls through a non-JSON body to a later variant", func(t *testing.T) {
		mux := http.NewServeMux()
		// A catch-all route that serves HTML with a 200 for every unknown path.
		mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("<html><body>not found</body></html>"))
		})
		mux.HandleFunc(lastVariant, completeDocument)

		server := httptest.NewServer(mux)
		t.Cleanup(server.Close)
		addr := server.Listener.Addr().String()

		metadata, err := fetchOAuthAuthServerMetadata(server.URL+issuerPath, "", 1*time.Second)
		require.NoError(t, err)
		require.Equal(t, "http://"+addr+issuerPath, metadata.Issuer)
	})

	// Valid metadata padded with an unknown field, so only the size makes it unusable.
	oversizedDocument := func(w http.ResponseWriter, r *http.Request) {
		writeJSON(map[string]interface{}{
			"issuer":  "http://" + r.Host + issuerPath,
			"padding": strings.Repeat("a", maxMetadataResponseBytes),
		})(w, r)
	}

	t.Run("falls through an oversized document to a later variant", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc(firstVariant, oversizedDocument)
		mux.HandleFunc(lastVariant, completeDocument)

		server := httptest.NewServer(mux)
		t.Cleanup(server.Close)
		addr := server.Listener.Addr().String()

		metadata, err := fetchOAuthAuthServerMetadata(server.URL+issuerPath, "", 1*time.Second)
		require.NoError(t, err)
		require.Equal(t, "http://"+addr+issuerPath, metadata.Issuer)
	})

	t.Run("rejects an oversized document at an explicit URL", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(oversizedDocument))
		t.Cleanup(server.Close)

		metadata, err := fetchOAuthAuthServerMetadata("", server.URL+"/metadata", 1*time.Second)
		require.Nil(t, metadata)
		var invalidErr *invalidMetadataError
		require.ErrorAs(t, err, &invalidErr)
		require.ErrorContains(t, err, "response exceeds")
	})
}

func Test_fetchOAuthServerMetadata_explicitURL(t *testing.T) {
	const (
		issuerPath = "/api/idp/authn"
		// The document lives at a versioned path that cannot be derived from the issuer.
		versionedPath = "/api/idp/v4/authn/.well-known/openid-configuration"
	)

	newServer := func(t *testing.T, register func(*http.ServeMux)) *httptest.Server {
		mux := http.NewServeMux()
		register(mux)
		server := httptest.NewServer(mux)
		t.Cleanup(server.Close)
		return server
	}

	completeDocument := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"issuer":                 "http://" + r.Host + issuerPath,
			"authorization_endpoint": "http://" + r.Host + "/authn/v1/oidc/auth",
			"token_endpoint":         "http://" + r.Host + "/v4/authn/oidc/token",
			"jwks_uri":               "http://" + r.Host + "/v4/authn/oidc/keys",
		})
	}

	t.Run("fetches from the configured URL", func(t *testing.T) {
		server := newServer(t, func(mux *http.ServeMux) {
			mux.HandleFunc(versionedPath, completeDocument)
		})
		addr := server.Listener.Addr().String()

		metadata, err := fetchOAuthAuthServerMetadata(server.URL+issuerPath, server.URL+versionedPath, 1*time.Second)
		require.NoError(t, err)
		require.Equal(t, "http://"+addr+issuerPath, metadata.Issuer)
		require.Equal(t, "http://"+addr+"/authn/v1/oidc/auth", metadata.AuthorizationEndpoint)
		require.Equal(t, "http://"+addr+"/v4/authn/oidc/token", metadata.TokenEndpoint)
	})

	t.Run("does not probe the URL variants derived from the issuer", func(t *testing.T) {
		var derivedHits int
		server := newServer(t, func(mux *http.ServeMux) {
			mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
				derivedHits++
				w.WriteHeader(http.StatusNotFound)
			})
			mux.HandleFunc(versionedPath, completeDocument)
		})

		_, err := fetchOAuthAuthServerMetadata(server.URL+issuerPath, server.URL+versionedPath, 1*time.Second)
		require.NoError(t, err)
		require.Zero(t, derivedHits, "the derived well-known URLs must not be probed")
	})

	t.Run("fails when the configured URL serves an unusable document", func(t *testing.T) {
		server := newServer(t, func(mux *http.ServeMux) {
			// The legacy issuer path serves a usable document, but it is not what was configured.
			mux.HandleFunc(issuerPath+"/.well-known/openid-configuration", completeDocument)
			mux.HandleFunc(versionedPath, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("{}"))
			})
		})

		metadata, err := fetchOAuthAuthServerMetadata(server.URL+issuerPath, server.URL+versionedPath, 1*time.Second)
		require.Nil(t, metadata)
		var invalidErr *invalidMetadataError
		require.ErrorAs(t, err, &invalidErr)
	})
}

func Test_buildOAuthAuthServerMetadataJSON_explicitURL(t *testing.T) {
	c := &MCPRouteController{logger: logr.Discard()}

	t.Run("serves the document from the configured URL", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/versioned/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"issuer":                 "http://" + r.Host + "/legacy",
				"authorization_endpoint": "http://" + r.Host + "/oidc/auth",
				"token_endpoint":         "http://" + r.Host + "/oidc/token",
			})
		})
		server := httptest.NewServer(mux)
		t.Cleanup(server.Close)

		metadataJSON, err := c.buildOAuthAuthServerMetadataJSON(&aigv1b1.MCPRouteOAuth{
			Issuer:                         server.URL + "/legacy",
			AuthorizationServerMetadataURL: ptr.To(server.URL + "/versioned/.well-known/openid-configuration"),
		})
		require.NoError(t, err)
		require.Contains(t, metadataJSON, `"authorization_endpoint":"`+server.URL+`/oidc/auth"`)
		// The Keycloak-shaped defaults must not appear.
		require.NotContains(t, metadataJSON, "/protocol/openid-connect/")
	})

	t.Run("fails rather than substituting defaults", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/versioned/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		})
		server := httptest.NewServer(mux)
		t.Cleanup(server.Close)

		_, err := c.buildOAuthAuthServerMetadataJSON(&aigv1b1.MCPRouteOAuth{
			Issuer:                         server.URL + "/legacy",
			AuthorizationServerMetadataURL: ptr.To(server.URL + "/versioned/.well-known/openid-configuration"),
		})
		require.ErrorContains(t, err, "failed to fetch OAuth authorization server metadata")
	})
}

// TestMCPRouteController_deletesSupersededProtectedResourceMetadataHRF covers the upgrade path:
// a cluster reconciled by an older controller has an HTTPRouteFilter serving the protected
// resource metadata as a static direct response. The document is now served by the MCP proxy, so
// the stale filter must be removed rather than left dangling behind a route rule that no longer
// references it.
//
// TODO: Remove after the v2.0 release, together with deleteOAuthProtectedResourceMetadataHRF.
func TestMCPRouteController_deletesSupersededProtectedResourceMetadataHRF(t *testing.T) {
	fakeClient := requireNewFakeClientWithIndexesForMCP(t)
	eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
	c := NewMCPRouteController(fakeClient, nil, logr.Discard(), eventCh.Ch)

	mcpRoute := &aigv1b1.MCPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "test-route", Namespace: "default"},
		Spec: aigv1b1.MCPRouteSpec{
			SecurityPolicy: &aigv1b1.MCPRouteSecurityPolicy{
				OAuth: &aigv1b1.MCPRouteOAuth{
					Issuer: "https://auth.example.com",
					JWKS: &aigv1b1.JWKS{
						RemoteJWKS: &egv1a1.RemoteJWKS{URI: "https://auth.example.com/.well-known/jwks.json"},
					},
				},
			},
		},
	}
	require.NoError(t, fakeClient.Create(t.Context(), mcpRoute))

	// Simulate what an older controller version left behind.
	staleName := oauthProtectedResourceMetadataName(mcpRoute.Name)
	require.NoError(t, fakeClient.Create(t.Context(), &egv1a1.HTTPRouteFilter{
		ObjectMeta: metav1.ObjectMeta{Name: staleName, Namespace: mcpRoute.Namespace},
	}))

	requireSyncedSecurityPolicy(t, c, mcpRoute, "httproute-test-route")

	err := fakeClient.Get(t.Context(), client.ObjectKey{Name: staleName, Namespace: mcpRoute.Namespace}, &egv1a1.HTTPRouteFilter{})
	require.True(t, apierrors.IsNotFound(err), "superseded HTTPRouteFilter should be deleted, got %v", err)

	// Reconciling again when nothing is left behind is a no-op.
	requireSyncedSecurityPolicy(t, c, mcpRoute, "httproute-test-route")
}

// TODO: Remove after the v2.0 release, together with deleteOAuthProtectedResourceMetadataHRF.
func TestMCPRouteController_deleteOAuthProtectedResourceMetadataHRF_errors(t *testing.T) {
	mcpRoute := &aigv1b1.MCPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "test-route", Namespace: "default"},
		Spec: aigv1b1.MCPRouteSpec{
			SecurityPolicy: &aigv1b1.MCPRouteSecurityPolicy{
				OAuth: &aigv1b1.MCPRouteOAuth{
					Issuer: "https://auth.example.com",
					JWKS: &aigv1b1.JWKS{
						RemoteJWKS: &egv1a1.RemoteJWKS{URI: "https://auth.example.com/.well-known/jwks.json"},
					},
				},
			},
		},
	}
	staleName := oauthProtectedResourceMetadataName(mcpRoute.Name)

	t.Run("get error", func(t *testing.T) {
		inner, ok := requireNewFakeClientWithIndexesForMCP(t).(client.WithWatch)
		require.True(t, ok)
		require.NoError(t, inner.Create(t.Context(), mcpRoute.DeepCopy()))
		fakeClient := interceptor.NewClient(inner, interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, isFilter := obj.(*egv1a1.HTTPRouteFilter); isFilter && key.Name == staleName {
					return fmt.Errorf("simulated get failure")
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		})
		eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
		c := NewMCPRouteController(fakeClient, nil, logr.Discard(), eventCh.Ch)
		_, err := c.syncMCPRouteSecurityPolicy(t.Context(), mcpRoute, "httproute-test-route")
		require.ErrorContains(t, err, "failed to delete legacy HTTPRouteFilter")
		require.ErrorContains(t, err, "failed to get HTTPRouteFilter")
	})

	t.Run("delete error", func(t *testing.T) {
		inner, ok := requireNewFakeClientWithIndexesForMCP(t).(client.WithWatch)
		require.True(t, ok)
		require.NoError(t, inner.Create(t.Context(), mcpRoute.DeepCopy()))
		require.NoError(t, inner.Create(t.Context(), &egv1a1.HTTPRouteFilter{
			ObjectMeta: metav1.ObjectMeta{Name: staleName, Namespace: mcpRoute.Namespace},
		}))
		fakeClient := interceptor.NewClient(inner, interceptor.Funcs{
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if filter, isFilter := obj.(*egv1a1.HTTPRouteFilter); isFilter && filter.Name == staleName {
					return fmt.Errorf("simulated delete failure")
				}
				return cl.Delete(ctx, obj, opts...)
			},
		})
		eventCh := internaltesting.NewControllerEventChan[*gwapiv1.Gateway]()
		c := NewMCPRouteController(fakeClient, nil, logr.Discard(), eventCh.Ch)
		_, err := c.syncMCPRouteSecurityPolicy(t.Context(), mcpRoute, "httproute-test-route")
		require.ErrorContains(t, err, "failed to delete legacy HTTPRouteFilter")
		require.ErrorContains(t, err, "failed to delete HTTPRouteFilter")
	})
}

// requireSyncedSecurityPolicy runs syncMCPRouteSecurityPolicy and requires it to succeed with the policy applied.
func requireSyncedSecurityPolicy(t *testing.T, c *MCPRouteController, mcpRoute *aigv1b1.MCPRoute, httpRouteName string) {
	t.Helper()
	applied, err := c.syncMCPRouteSecurityPolicy(t.Context(), mcpRoute, httpRouteName)
	require.NoError(t, err)
	require.True(t, applied)
}
