// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package tokenprovider

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
)

const clientCredentialsGrantType = "client_credentials" // #nosec G101

// ValidateOIDCGrantType checks that grantType is supported by the OIDC token provider.
// An empty grantType defaults to "client_credentials".
func ValidateOIDCGrantType(grantType string) error {
	if grantType != "" && grantType != clientCredentialsGrantType {
		return fmt.Errorf("unsupported oidc grantType %q: only %q is supported", grantType, clientCredentialsGrantType)
	}
	return nil
}

// SecretReferenceValidator authorizes a cross-namespace Secret reference, e.g. via a Gateway API
// ReferenceGrant. It returns a non-nil error when the resource in fromNamespace is not permitted
// to reference the Secret named secretName in toNamespace.
type SecretReferenceValidator func(ctx context.Context, fromNamespace, toNamespace, secretName string) error

// oidcTokenProvider is a provider implements TokenProvider interface for OIDC tokens.
type oidcTokenProvider struct {
	oidcConfig *aigv1b1.BackendSecurityPolicyOIDC
	client     client.Client
	// ownerNamespace is the namespace of the resource (e.g. BackendSecurityPolicy) that configured
	// this OIDC client secret reference. It is used to authorize cross-namespace secret reads.
	ownerNamespace string
	// validateSecretRef authorizes a cross-namespace read of oidcConfig.OIDC.ClientSecret. When nil, any
	// reference where oidcConfig.OIDC.ClientSecret.Namespace differs from ownerNamespace is rejected.
	validateSecretRef SecretReferenceValidator
}

// NewOidcTokenProvider creates a new TokenProvider with the given OIDC configuration.
//
// ownerNamespace is the namespace of the resource that owns this OIDC configuration (e.g. the
// BackendSecurityPolicy). validateSecretRef, when non-nil, is consulted to authorize a
// cross-namespace read of oidcConfig.OIDC.ClientSecret (e.g. via a Gateway API ReferenceGrant); when
// nil, a cross-namespace reference is always rejected.
func NewOidcTokenProvider(ctx context.Context, client client.Client, oidcConfig *aigv1b1.BackendSecurityPolicyOIDC, ownerNamespace string, validateSecretRef SecretReferenceValidator) (TokenProvider, error) {
	if oidcConfig == nil {
		return nil, fmt.Errorf("provided oidc config is nil")
	}
	if err := ValidateOIDCGrantType(oidcConfig.GrantType); err != nil {
		return nil, err
	}

	cfgCopy := oidcConfig.DeepCopy()
	issuerURL := cfgCopy.OIDC.Provider.Issuer
	oidcProvider, err := oidc.NewProvider(ctx, issuerURL)
	if err != nil {
		return nil, fmt.Errorf("failed to create oidc config: %q, %w", issuerURL, err)
	}
	var config oidc.ProviderConfig
	if err = oidcProvider.Claims(&config); err != nil {
		return nil, fmt.Errorf("failed to decode oidc config claims: %q, %w", issuerURL, err)
	}
	// Unmarshal supported scopes.
	var claims struct {
		SupportedScopes []string `json:"scopes_supported"`
	}
	if err = oidcProvider.Claims(&claims); err != nil {
		return nil, fmt.Errorf("failed to get scopes_supported field in claim: %w", err)
	}
	// Validate required fields.
	if config.IssuerURL == "" {
		return nil, fmt.Errorf("issuer is required in oidc provider config")
	}
	if config.TokenURL == "" {
		return nil, fmt.Errorf("token_endpoint is required in oidc provider config")
	}

	// Use discovered token endpoint if not explicitly provided.
	if cfgCopy.OIDC.Provider.TokenEndpoint == nil {
		cfgCopy.OIDC.Provider.TokenEndpoint = &config.TokenURL
	}
	// Add discovered scopes if available.
	if len(claims.SupportedScopes) > 0 {
		requestedScopes := make(map[string]bool, len(cfgCopy.OIDC.Scopes))
		for _, scope := range cfgCopy.OIDC.Scopes {
			requestedScopes[scope] = true
		}

		// Add supported scopes that aren't already requested.
		for _, scope := range claims.SupportedScopes {
			if !requestedScopes[scope] {
				cfgCopy.OIDC.Scopes = append(cfgCopy.OIDC.Scopes, scope)
			}
		}
	}
	// Now OidcTokenProvider has all fields configured and is ready for caller to use by calling GetToken(ctx).
	return &oidcTokenProvider{cfgCopy, client, ownerNamespace, validateSecretRef}, nil
}

// GetToken implements TokenProvider.GetToken method to retrieve an OIDC token and its expiration time.
func (o *oidcTokenProvider) GetToken(ctx context.Context) (TokenExpiry, error) {
	if o.oidcConfig.OIDC.ClientSecret.Namespace == nil {
		return TokenExpiry{}, fmt.Errorf("oidc client secret namespace is nil")
	}
	secretNamespace := string(*o.oidcConfig.OIDC.ClientSecret.Namespace)
	if secretNamespace != o.ownerNamespace {
		if o.validateSecretRef == nil {
			return TokenExpiry{}, fmt.Errorf(
				"cross-namespace oidc client secret reference from namespace %s to namespace %s is not permitted",
				o.ownerNamespace, secretNamespace)
		}
		if err := o.validateSecretRef(ctx, o.ownerNamespace, secretNamespace, string(o.oidcConfig.OIDC.ClientSecret.Name)); err != nil {
			return TokenExpiry{}, err
		}
	}
	clientSecret, err := GetClientSecret(ctx, o.client, &corev1.SecretReference{
		Name:      string(o.oidcConfig.OIDC.ClientSecret.Name),
		Namespace: secretNamespace,
	})
	if err != nil {
		return TokenExpiry{}, err
	}
	oauth2Config := clientcredentials.Config{
		ClientSecret: clientSecret,
		ClientID:     *o.oidcConfig.OIDC.ClientID,
		Scopes:       o.oidcConfig.OIDC.Scopes,
	}
	if o.oidcConfig.Aud != "" {
		oauth2Config.EndpointParams = url.Values{"audience": {o.oidcConfig.Aud}}
	}

	if o.oidcConfig.OIDC.Provider.TokenEndpoint != nil {
		oauth2Config.TokenURL = *o.oidcConfig.OIDC.Provider.TokenEndpoint
	}

	// Underlying token call will apply http client timeout.
	ctx = context.WithValue(ctx, oauth2.HTTPClient, &http.Client{Timeout: time.Minute})

	token, err := oauth2Config.Token(ctx)
	if err != nil {
		return TokenExpiry{}, fmt.Errorf("failed to get oauth2 token: %w", err)
	}
	if token.ExpiresIn > 0 {
		token.Expiry = time.Now().Add(time.Duration(token.ExpiresIn) * time.Second)
	}
	return TokenExpiry{Token: token.AccessToken, ExpiresAt: token.Expiry}, nil
}
