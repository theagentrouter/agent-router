// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package controller

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	stdjson "encoding/json" //nolint: depguard // byte-stable hashing; sonic does not guarantee stable field order.
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v4"
	egv1a1 "github.com/envoyproxy/gateway/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlutil "sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

const (
	oauthWellKnownAuthorizationServerMetadataPath = "/.well-known/oauth-authorization-server"
	oidcWellKnownMetadataPath                     = "/.well-known/openid-configuration"

	oauthProtectedResourceMetadataSuffix = "-oauth-protected-resource-metadata"
	oauthAuthServerMetadataSuffix        = "-oauth-authorization-server-metadata"

	httpClientTimeout   = 5 * time.Second
	maxRetryElapsedTime = 10 * time.Second
	// maxMetadataResponseBytes caps how much of an authorization server metadata response is read.
	// Real documents are a few KiB, and the URL is user-supplied, so we want to cap the read size.
	maxMetadataResponseBytes = 1 << 20 // 1 MiB.
)

// syncMCPRouteSecurityPolicy reconciles MCPRouteSecurityPolicy and creates/updates its associated envoy gateway resources.
// The returned bool reports whether the SecurityPolicy object reflects the spec when the function returns:
// true once the policy has been created, updated or deleted, even if the OAuth metadata resources handled
// after it fail; false when the policy write itself did not happen. The caller republishes the route to the
// MCP proxy whenever Envoy's authentication for the route has changed, so the two cannot drift apart.
func (c *MCPRouteController) syncMCPRouteSecurityPolicy(ctx context.Context, mcpRoute *aigv1b1.MCPRoute, httpRouteName string) (bool, error) {
	securityPolicy := mcpRoute.Spec.SecurityPolicy
	hasOAuth := securityPolicy != nil && securityPolicy.OAuth != nil
	hasAPIKeyAuth := securityPolicy != nil && securityPolicy.APIKeyAuth != nil
	hasExtAuth := securityPolicy != nil && securityPolicy.ExtAuth != nil
	securityPolicyConfigured := hasOAuth || hasAPIKeyAuth || hasExtAuth

	if securityPolicyConfigured {
		// Create and manage SecurityPolicy to enforce client authentication on the MCP proxy rule.
		if secErr := c.ensureSecurityPolicy(ctx, mcpRoute, httpRouteName); secErr != nil {
			return false, fmt.Errorf("failed to ensure SecurityPolicy: %w", secErr)
		}

		// Create OAuth-related resources if OAuth is configured.
		if hasOAuth {
			if err := c.ensureOAuthResources(ctx, mcpRoute, httpRouteName); err != nil {
				return true, fmt.Errorf("failed to ensure OAuth resources: %w", err)
			}
		} else {
			// Clean up any OAuth-specific resources if OAuth is no longer configured.
			if err := c.cleanupOAuthResources(ctx, mcpRoute); err != nil {
				return true, fmt.Errorf("failed to cleanup OAuth resources: %w", err)
			}
		}
	} else {
		// Clean up existing SecurityPolicy resources if no authentication is configured.
		if err := c.cleanupSecurityPolicyResources(ctx, mcpRoute); err != nil {
			return false, fmt.Errorf("failed to cleanup SecurityPolicy resources: %w", err)
		}

		// Clean up any existing OAuth-specific resources if no authentication is configured.
		if err := c.cleanupOAuthResources(ctx, mcpRoute); err != nil {
			return true, fmt.Errorf("failed to cleanup OAuth resources: %w", err)
		}
	}

	return true, nil
}

// mcpRouteSecurityPolicyHashAnnotationKey is stamped on the generated SecurityPolicy with the hash of the MCPRoute
// securityPolicy it was generated from.
const mcpRouteSecurityPolicyHashAnnotationKey = "aigateway.envoyproxy.io/mcp-route-security-policy-hash"

// mcpRouteSecurityPolicyHash hashes the fields of the MCPRoute securityPolicy that the generated SecurityPolicy is
// built from. Authorization is enforced by the MCP proxy, not by the SecurityPolicy, so it is left out.
func mcpRouteSecurityPolicyHash(sp *aigv1b1.MCPRouteSecurityPolicy) string {
	in := sp.DeepCopy()
	if in != nil {
		in.Authorization = nil
	}
	data, _ := stdjson.Marshal(in) // Marshaling an API struct cannot fail.
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// ensureSecurityPolicy ensures that the SecurityPolicy resource exists with the configured authentication methods.
func (c *MCPRouteController) ensureSecurityPolicy(ctx context.Context, mcpRoute *aigv1b1.MCPRoute, httpRouteName string) error {
	var securityPolicy egv1a1.SecurityPolicy
	securityPolicyName := internalapi.MCPGeneratedResourceCommonPrefix + mcpRoute.Name
	err := c.client.Get(ctx, client.ObjectKey{Name: securityPolicyName, Namespace: mcpRoute.Namespace}, &securityPolicy)
	existingPolicy := err == nil

	if apierrors.IsNotFound(err) {
		// SecurityPolicy doesn't exist, create it.
		securityPolicy = egv1a1.SecurityPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:      securityPolicyName,
				Namespace: mcpRoute.Namespace,
			},
		}
		// Set owner reference to mcpRoute for garbage collection.
		if err = ctrlutil.SetControllerReference(mcpRoute, &securityPolicy, c.client.Scheme()); err != nil {
			return fmt.Errorf("failed to set controller reference for SecurityPolicy: %w", err)
		}
	} else if err != nil {
		return fmt.Errorf("failed to get SecurityPolicy: %w", err)
	}

	securityPolicySpec := egv1a1.SecurityPolicySpec{}

	// Configure JWT authentication to validate access tokens if OAuth is enabled.
	if oauth := mcpRoute.Spec.SecurityPolicy.OAuth; oauth != nil {
		c.logger.Info("Configuring OAuth in SecurityPolicy")

		jwtProvider := egv1a1.JWTProvider{
			Name:      internalapi.MCPJWTProviderName,
			Issuer:    oauth.Issuer,
			Audiences: oauth.Audiences,
			// Only accept the token from the Authorization header with the Bearer scheme, as required
			// by the MCP authorization spec ("Access tokens MUST NOT be included in the URI query
			// string"). Without this, Envoy Gateway also extracts the token from the access_token query
			// parameter, so the verified token may differ from the one in the Authorization header.
			ExtractFrom: &egv1a1.JWTExtractor{
				Headers: []egv1a1.JWTHeaderExtractor{{Name: "Authorization", ValuePrefix: ptr.To("Bearer ")}},
			},
		}

		// Configure JWKS source: use explicit config if provided, otherwise auto-discover from authorization server metadata.
		if oauth.JWKS != nil {
			jwtProvider.RemoteJWKS = oauth.JWKS.RemoteJWKS
			jwtProvider.LocalJWKS = oauth.JWKS.LocalJWKS
		} else {
			// Auto-discover JWKS URI from authorization server metadata.
			c.logger.Info("Auto-discovering JWKS URI from authorization server metadata", "issuer", oauth.Issuer)
			jwksURI, discoveryErr := c.discoverJWKSURI(oauth)
			if discoveryErr != nil {
				return fmt.Errorf("failed to auto-discover JWKS URI: %w", discoveryErr)
			}
			c.logger.Info("Found JWKS URI from authorization server metadata", "issuer", oauth.Issuer, "jwks_uri", jwksURI)

			jwtProvider.RemoteJWKS = &egv1a1.RemoteJWKS{
				URI: jwksURI,
			}

			// If the JWKS URI is an HTTPS backend, try to discover the backend service for Envoy to fetch JWKS.
			if strings.HasPrefix(jwksURI, "https://") {
				c.logger.Info("Auto-discovering backends with TLS config to fetch JWKS URI", "jwks_uri", jwksURI)
				jwtProvider.RemoteJWKS.BackendRefs, err = c.tryGetBackendsForJWKS(ctx, jwksURI)
				if err != nil {
					// log the error but continue, hoping the JWKS can be fetched without explicitly setting the backend cluster.
					c.logger.Error(err, "could not find a backend with TLS config to fetch the remote JWKS", "jwks_uri", jwksURI)
				}
			}
		}

		// Project the verified "sub" claim into a trusted, gateway-set header so the MCP proxy can
		// read the authenticated subject without re-parsing the client-controlled bearer token.
		// Envoy's JWT filter overwrites this header from the verified token, so any client-supplied
		// value is discarded here.
		jwtProvider.ClaimToHeaders = append(jwtProvider.ClaimToHeaders, egv1a1.ClaimToHeader{
			Claim:  "sub",
			Header: internalapi.MCPSubjectHeader,
		})

		// Add ClaimToHeaders to extract JWT claims and set them as HTTP headers.
		// Envoy's JWT filter will extract these claims and add them to the request headers,
		// which can then be forwarded to backend MCP servers.
		jwtProvider.ClaimToHeaders = append(jwtProvider.ClaimToHeaders, oauth.ClaimToHeaders...)

		securityPolicySpec.JWT = &egv1a1.JWT{
			Providers: []egv1a1.JWTProvider{jwtProvider},
		}
	}

	// Configure API Key authentication if enabled.
	if apiKeyAuth := mcpRoute.Spec.SecurityPolicy.APIKeyAuth; apiKeyAuth != nil {
		c.logger.Info("Configuring API Key in SecurityPolicy")
		securityPolicySpec.APIKeyAuth = apiKeyAuth.DeepCopy()
	}
	// Configure External Auth if set up.
	if extAuth := mcpRoute.Spec.SecurityPolicy.ExtAuth; extAuth != nil {
		c.logger.Info("Configuring Ext Auth in SecurityPolicy")
		securityPolicySpec.ExtAuth = extAuth.ExtAuth.DeepCopy()
		if extAuth.Matches != nil {
			securityPolicySpec.ExtAuth, err = internalapi.MarkRouteExtAuth(mcpRoute.Namespace, httpRouteName, extAuth)
			if err != nil {
				return err
			}
		}
	}

	// Propagate MergeType so the auto-generated SecurityPolicy can merge with (instead of
	// overriding) a parent Gateway/Listener-level SecurityPolicy, e.g. an IP allowlist.
	securityPolicySpec.MergeType = mcpRoute.Spec.SecurityPolicy.MergeType

	// The SecurityPolicy should only apply to the HTTPRoute MCP proxy rule.
	// However, since HTTPRouteRule name is experimental in Gateway API, and some vendors (e.g. GKE Gateway) do not
	// support it yet, we currently do not set the sectionName to avoid compatibility issues.
	// The jwt and API key auth filter will be removed from backend routes in the extension server.
	// TODO: use sectionName to target the MCP proxy rule only when the HTTPRouteRule name is in stable channel.
	securityPolicySpec.TargetRefs = []gwapiv1.LocalPolicyTargetReferenceWithSectionName{
		{
			LocalPolicyTargetReference: gwapiv1.LocalPolicyTargetReference{
				Group: "gateway.networking.k8s.io",
				Kind:  "HTTPRoute",
				Name:  gwapiv1.ObjectName(httpRouteName),
			},
		},
	}

	securityPolicy.Spec = securityPolicySpec
	// Record which spec the policy enforces, so that a later failed rewrite can tell whether the policy left in
	// place still matches the spec the MCP proxy follows (see securityPolicyEnforces).
	if securityPolicy.Annotations == nil {
		securityPolicy.Annotations = map[string]string{}
	}
	securityPolicy.Annotations[mcpRouteSecurityPolicyHashAnnotationKey] = mcpRouteSecurityPolicyHash(mcpRoute.Spec.SecurityPolicy)

	if existingPolicy {
		c.logger.Info("Updating SecurityPolicy", "namespace", securityPolicy.Namespace, "name", securityPolicy.Name)
		if err = c.client.Update(ctx, &securityPolicy); err != nil {
			return fmt.Errorf("failed to update SecurityPolicy: %w", err)
		}
	} else {
		c.logger.Info("Creating SecurityPolicy", "namespace", securityPolicy.Namespace, "name", securityPolicy.Name)
		if err = c.client.Create(ctx, &securityPolicy); err != nil {
			return fmt.Errorf("failed to create SecurityPolicy: %w", err)
		}
	}

	return nil
}

// ensureOAuthProtectedResourceMetadataBTP ensures that the BackendTrafficPolicy resource exists with response override for WWW-Authenticate header.
func (c *MCPRouteController) ensureOAuthProtectedResourceMetadataBTP(ctx context.Context, mcpRoute *aigv1b1.MCPRoute, httpRouteName string) error {
	var backendTrafficPolicy egv1a1.BackendTrafficPolicy
	backendTrafficPolicyName := oauthProtectedResourceMetadataName(mcpRoute.Name)
	err := c.client.Get(ctx, client.ObjectKey{Name: backendTrafficPolicyName, Namespace: mcpRoute.Namespace}, &backendTrafficPolicy)
	existingPolicy := err == nil

	if apierrors.IsNotFound(err) {
		// BackendTrafficPolicy doesn't exist, create it.
		backendTrafficPolicy = egv1a1.BackendTrafficPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:      backendTrafficPolicyName,
				Namespace: mcpRoute.Namespace,
			},
		}
		// Set owner reference to mcpRoute for garbage collection.
		if err = ctrlutil.SetControllerReference(mcpRoute, &backendTrafficPolicy, c.client.Scheme()); err != nil {
			return fmt.Errorf("failed to set controller reference for BackendTrafficPolicy: %w", err)
		}
	} else if err != nil {
		return fmt.Errorf("failed to get BackendTrafficPolicy: %w", err)
	}

	// Build WWW-Authenticate header value based on RFC 9728 and MCP spec.
	auth := mcpRoute.Spec.SecurityPolicy.OAuth
	wwwAuthenticateValue := buildWWWAuthenticateHeaderValue(&auth.ProtectedResourceMetadata,
		ptr.Deref(mcpRoute.Spec.Path, defaultMCPPath))

	// Configure response override for 401 responses.
	backendTrafficPolicy.Spec = egv1a1.BackendTrafficPolicySpec{
		ResponseOverride: []*egv1a1.ResponseOverride{
			{
				Match: egv1a1.CustomResponseMatch{
					StatusCodes: []egv1a1.StatusCodeMatch{
						{
							Type:  ptr.To(egv1a1.StatusCodeValueTypeValue),
							Value: ptr.To(http.StatusUnauthorized),
						},
					},
				},
				Response: &egv1a1.CustomResponse{
					StatusCode: ptr.To(http.StatusUnauthorized),
					Header: &gwapiv1.HTTPHeaderFilter{
						Set: []gwapiv1.HTTPHeader{
							{
								Name:  "WWW-Authenticate",
								Value: wwwAuthenticateValue,
							},
						},
					},
				},
			},
		},
	}

	ensureCORSHeaders(backendTrafficPolicy.Spec.ResponseOverride[0].Response.Header)

	// Propagate MergeType so the auto-generated OAuth BackendTrafficPolicy can merge with
	// (instead of overriding) an operator-defined BackendTrafficPolicy targeting the same
	// route, e.g. one configuring rate limiting.
	if btp := mcpRoute.Spec.BackendTrafficPolicy; btp != nil {
		backendTrafficPolicy.Spec.MergeType = btp.MergeType
	}

	// Target the HTTPRoute MCP proxy rule only.
	backendTrafficPolicy.Spec.TargetRefs = []gwapiv1.LocalPolicyTargetReferenceWithSectionName{
		{
			LocalPolicyTargetReference: gwapiv1.LocalPolicyTargetReference{
				Group: "gateway.networking.k8s.io",
				Kind:  "HTTPRoute",
				Name:  gwapiv1.ObjectName(httpRouteName),
			},
			// TODO: this filter should be applied to the MCP proxy rule only, enable sectionName when supported in Envoy Gateway.
			// SectionName: ptr.To(gwapiv1a2.SectionName(mcpProxyRuleName)).
		},
	}

	if existingPolicy {
		c.logger.Info("Updating BackendTrafficPolicy", "namespace", backendTrafficPolicy.Namespace, "name", backendTrafficPolicy.Name)
		if err = c.client.Update(ctx, &backendTrafficPolicy); err != nil {
			return fmt.Errorf("failed to update BackendTrafficPolicy: %w", err)
		}
	} else {
		c.logger.Info("Creating BackendTrafficPolicy", "namespace", backendTrafficPolicy.Namespace, "name", backendTrafficPolicy.Name)
		if err = c.client.Create(ctx, &backendTrafficPolicy); err != nil {
			return fmt.Errorf("failed to create BackendTrafficPolicy: %w", err)
		}
	}

	return nil
}

// envoyDerivedResourceMetadataURL is an Envoy substitution format string that resolves, at
// response time, to the Protected Resource Metadata URL for the host the client actually used.
//
// The 401 challenge is produced by Envoy's JWT filter before the request ever reaches the MCP
// proxy, so unlike every other place the resource identifier appears it cannot be computed in
// Go. Envoy Gateway funnels a ResponseOverride's header values into the local response policy's
// response_headers_to_add, where command operators are expanded.
//
// An absent header renders as "-", which would leave unauthenticated clients with an unusable
// "-://host/..." URL, so the scheme falls back to the :scheme pseudo-header when
// X-Forwarded-Proto is missing.
//
// The serving path is appended as data. It may contain percent-encoded octets (the MCP proxy
// advertises those via URL.EscapedPath), and a single "%" that does not begin a valid operator
// is rejected by Envoy's substitution parser, which fails the listener update carrying this
// header. Any value containing % is parsed with the substitution formatter, whose command regex is %([A-Z0-9_]+)(...)%
// Doubling each "%" makes Envoy emit it literally, while the %REQ operators above stay
// single so they still expand.
//
// Reference: https://www.envoyproxy.io/docs/envoy/latest/configuration/observability/access_log/usage#command-operators
func envoyDerivedResourceMetadataURL(servingPath string) string {
	return fmt.Sprintf("%%REQ(X-FORWARDED-PROTO?:SCHEME)%%://%%REQ(:AUTHORITY)%%%s%s",
		internalapi.OAuthProtectedResourceMetadataPath,
		escapeEnvoySubstitutionLiteral(strings.TrimSuffix(servingPath, "/")))
}

// escapeEnvoySubstitutionLiteral doubles every "%" so Envoy's substitution parser emits it as a
// literal percent instead of treating it as the start of a command operator.
func escapeEnvoySubstitutionLiteral(value string) string {
	return strings.ReplaceAll(value, "%", "%%")
}

// buildWWWAuthenticateHeaderValue constructs the WWW-Authenticate header value according to RFC 9728.
// References:
// * https://modelcontextprotocol.io/specification/2025-11-25/basic/authorization#protected-resource-metadata-discovery-requirements
// * https://datatracker.ietf.org/doc/html/rfc9728#name-www-authenticate-response
func buildWWWAuthenticateHeaderValue(metadata *aigv1b1.ProtectedResourceMetadata, servingPath string) string {
	var resourceMetadataURL string
	if metadata.Resource != "" {
		// A pinned resource is a concrete URL, so unlike the derived form it contains no %REQ
		// operators. Every "%" in it is percent-encoding and must be doubled or Envoy rejects
		// the listener update. See escapeEnvoySubstitutionLiteral.
		resourceMetadataURL = escapeEnvoySubstitutionLiteral(internalapi.OAuthProtectedResourceMetadataURL(metadata.Resource))
	} else {
		resourceMetadataURL = envoyDerivedResourceMetadataURL(servingPath)
	}
	headerValue := `Bearer error="invalid_token", error_description="The access token is missing or invalid"`

	// Add resource_metadata as per RFC 9728 Section 5.1.
	headerValue = fmt.Sprintf(`%s, resource_metadata="%s"`, headerValue, resourceMetadataURL)

	if len(metadata.ScopesSupported) > 0 {
		// Add scope as per RFC 6750 Section 3. Scope tokens are data in the same substitution
		// format string, so a "%" in one is escaped the same way.
		headerValue = fmt.Sprintf(`%s, scope="%s"`, headerValue, escapeEnvoySubstitutionLiteral(strings.Join(metadata.ScopesSupported, " ")))
	}

	return headerValue
}

// mcpRouteOAuth converts the MCPRoute OAuth configuration into the filter config the MCP proxy
// consumes to serve the Protected Resource Metadata document.
func mcpRouteOAuth(auth *aigv1b1.MCPRouteOAuth) *filterapi.MCPRouteOAuthProtectedResourceMetadata {
	metadata := &auth.ProtectedResourceMetadata
	return &filterapi.MCPRouteOAuthProtectedResourceMetadata{
		Issuer:                            auth.Issuer,
		Resource:                          metadata.Resource,
		ResourceName:                      ptr.Deref(metadata.ResourceName, ""),
		ScopesSupported:                   metadata.ScopesSupported,
		ResourceSigningAlgValuesSupported: metadata.ResourceSigningAlgValuesSupported,
		ResourceDocumentation:             ptr.Deref(metadata.ResourceDocumentation, ""),
		ResourcePolicyURI:                 ptr.Deref(metadata.ResourcePolicyURI, ""),
	}
}

// ensureCORSHeaders ensures that the HTTPHeaderFilter resource exists with CORS headers.
// This is required by the MCP inspector, which is running in the browser on a different origin.
func ensureCORSHeaders(httpHeaderFilter *gwapiv1.HTTPHeaderFilter) {
	// Add CORS headers.
	httpHeaderFilter.Set = append(httpHeaderFilter.Set, gwapiv1.HTTPHeader{
		Name:  "Access-Control-Allow-Origin",
		Value: "*",
	}, gwapiv1.HTTPHeader{
		Name:  "Access-Control-Allow-Methods",
		Value: "GET",
	}, gwapiv1.HTTPHeader{
		Name:  "Access-Control-Allow-Headers",
		Value: "mcp-protocol-version",
	})
}

// ensureOAuthAuthServerMetadataHRF ensures that the HTTPRouteFilter resource exists with direct response for OAuth authorization server metadata.
func (c *MCPRouteController) ensureOAuthAuthServerMetadataHRF(ctx context.Context, mcpRoute *aigv1b1.MCPRoute) error {
	var httpRouteFilter egv1a1.HTTPRouteFilter
	authServerFilterName := oauthAuthServerMetadataFilterName(mcpRoute.Name)
	err := c.client.Get(ctx, client.ObjectKey{Name: authServerFilterName, Namespace: mcpRoute.Namespace}, &httpRouteFilter)
	existingFilter := err == nil

	if apierrors.IsNotFound(err) {
		// HTTPRouteFilter doesn't exist, create it.
		httpRouteFilter = egv1a1.HTTPRouteFilter{
			ObjectMeta: metav1.ObjectMeta{
				Name:      authServerFilterName,
				Namespace: mcpRoute.Namespace,
			},
		}
		// Set owner reference to mcpRoute for garbage collection.
		if err = ctrlutil.SetControllerReference(mcpRoute, &httpRouteFilter, c.client.Scheme()); err != nil {
			return fmt.Errorf("failed to set controller reference for HTTPRouteFilter: %w", err)
		}
	} else if err != nil {
		return fmt.Errorf("failed to get HTTPRouteFilter: %w", err)
	}

	// Build OAuth authorization server metadata JSON response.
	metadataJSON, err := c.buildOAuthAuthServerMetadataJSON(mcpRoute.Spec.SecurityPolicy.OAuth)
	if err != nil {
		return err
	}

	// Configure direct response with OAuth authorization server metadata.
	httpRouteFilter.Spec = egv1a1.HTTPRouteFilterSpec{
		DirectResponse: &egv1a1.HTTPDirectResponseFilter{
			ContentType: ptr.To("application/json"),
			StatusCode:  ptr.To(http.StatusOK),
			Body: &egv1a1.CustomResponseBody{
				Type:   ptr.To(egv1a1.ResponseValueTypeInline),
				Inline: ptr.To(metadataJSON),
			},
			Header: &gwapiv1.HTTPHeaderFilter{},
		},
	}
	ensureCORSHeaders(httpRouteFilter.Spec.DirectResponse.Header)

	if existingFilter {
		c.logger.Info("Updating AuthServer HTTPRouteFilter", "namespace", httpRouteFilter.Namespace, "name", httpRouteFilter.Name)
		if err = c.client.Update(ctx, &httpRouteFilter); err != nil {
			return fmt.Errorf("failed to update HTTPRouteFilter: %w", err)
		}
	} else {
		c.logger.Info("Creating AuthServer HTTPRouteFilter", "namespace", httpRouteFilter.Namespace, "name", httpRouteFilter.Name)
		if err = c.client.Create(ctx, &httpRouteFilter); err != nil {
			return fmt.Errorf("failed to create HTTPRouteFilter: %w", err)
		}
	}

	return nil
}

// buildOAuthAuthServerMetadataJSON constructs the OAuth authorization server metadata JSON response.
// It fetches the metadata from the URL configured in AuthorizationServerMetadataURL, or, when that is
// unset, from the well-known endpoints derived from the issuer. A failure to fetch a configured URL is
// returned as an error; a failure to discover from the issuer falls back to hardcoded values.
// References:
// * https://modelcontextprotocol.io/specification/2025-03-26/basic/authorization#authorization-server-location
// * https://datatracker.ietf.org/doc/html/rfc8414#section-3.2
func (c *MCPRouteController) buildOAuthAuthServerMetadataJSON(oauth *aigv1b1.MCPRouteOAuth) (string, error) {
	// For 2025-03-26 compatibility, we return the authorization server metadata.

	// The authorization server's issuer identifier, which is a URL that uses the "https" scheme and has no query or
	// fragment components.  Authorization server metadata is published at a location that is ".well-known" according
	// to RFC 5785 derived from this issuer identifier, as described in Section 3.
	// https://datatracker.ietf.org/doc/html/rfc8414#section-2
	authServer := strings.TrimSuffix(oauth.Issuer, "/")

	metadataURL := ptr.Deref(oauth.AuthorizationServerMetadataURL, "")

	// Try to fetch the metadata document before falling back to hardcoded values.
	if authServer != "" || metadataURL != "" {
		fetchedMetadata, err := fetchOAuthAuthServerMetadata(authServer, metadataURL, maxRetryElapsedTime)
		if err == nil && fetchedMetadata != nil {
			// Convert to JSON string and return.
			jsonBytes, _ := json.Marshal(fetchedMetadata)
			return string(jsonBytes), nil
		}
		// If there was an error fetching metadata, log it.
		if err != nil {
			// An operator who configured an explicit URL asked for that document specifically.
			// Substituting defaults would hide the misconfiguration behind endpoints that do not
			// exist, so surface it instead.
			if metadataURL != "" {
				return "", fmt.Errorf("failed to fetch OAuth authorization server metadata from %s: %w", metadataURL, err)
			}
			c.logger.Error(err, "failed to fetch OAuth authorization server metadata from well-known endpoint", "authServer", authServer)
		}
	}

	c.logger.Info("Falling back to hardcoded OAuth authorization server metadata", "authServer", authServer)

	// Fallback to hardcoded values if fetching fails or authServer is empty
	// These fields are currently hardcoded for keycloak compatibility.
	// We don't fail the reconciliation if fetching metadata fails,
	// as the authorization server metadata is just for back-compatibility with the MCP spec 2025-03-26.
	response := map[string]interface{}{
		"issuer":                                authServer,
		"authorization_endpoint":                authServer + "/protocol/openid-connect/auth",
		"token_endpoint":                        authServer + "/protocol/openid-connect/token",
		"jwks_uri":                              authServer + "/protocol/openid-connect/certs",
		"scopes_supported":                      oauth.ProtectedResourceMetadata.ScopesSupported,
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code"},
		"token_endpoint_auth_methods_supported": []string{"client_secret_basic", "client_secret_post"},
		"code_challenge_methods_supported":      []string{"S256"},
	}

	// Convert to JSON string.
	jsonBytes, _ := json.Marshal(response)
	return string(jsonBytes), nil
}

// cleanupSecurityPolicyResources deletes existing SecurityPolicy-related resources when SecurityPolicy is nil.
func (c *MCPRouteController) cleanupSecurityPolicyResources(ctx context.Context, mcpRoute *aigv1b1.MCPRoute) error {
	// Delete SecurityPolicy.
	securityPolicyName := internalapi.MCPGeneratedResourceCommonPrefix + mcpRoute.Name
	var securityPolicy egv1a1.SecurityPolicy
	err := c.client.Get(ctx, client.ObjectKey{Name: securityPolicyName, Namespace: mcpRoute.Namespace}, &securityPolicy)
	if err == nil {
		c.logger.Info("Deleting SecurityPolicy", "namespace", securityPolicy.Namespace, "name", securityPolicy.Name)
		if err = c.client.Delete(ctx, &securityPolicy); err != nil {
			return fmt.Errorf("failed to delete SecurityPolicy: %w", err)
		}
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to get SecurityPolicy for deletion: %w", err)
	}
	return nil
}

func (c *MCPRouteController) ensureOAuthResources(ctx context.Context, mcpRoute *aigv1b1.MCPRoute, httpRouteName string) error {
	// Create BackendTrafficPolicy for WWW-Authenticate header with OAuth resource metadata in 401 responses.
	if btpErr := c.ensureOAuthProtectedResourceMetadataBTP(ctx, mcpRoute, httpRouteName); btpErr != nil {
		return fmt.Errorf("failed to ensure BackendTrafficPolicy: %w", btpErr)
	}

	// The OAuth protected resource metadata document used to be served by an HTTPRouteFilter
	// direct response. It is now served by the MCP proxy, which can derive the resource
	// identifier from the request, so delete the filter left behind by an older version.
	if delErr := c.deleteOAuthProtectedResourceMetadataHRF(ctx, mcpRoute); delErr != nil {
		return fmt.Errorf("failed to delete legacy HTTPRouteFilter: %w", delErr)
	}

	// Create HTTPRouteFilter for OAuth authorization server metadata endpoint.
	if hrfErr := c.ensureOAuthAuthServerMetadataHRF(ctx, mcpRoute); hrfErr != nil {
		return fmt.Errorf("failed to ensure AuthServer HTTPRouteFilter: %w", hrfErr)
	}
	return nil
}

// deleteOAuthProtectedResourceMetadataHRF removes the HTTPRouteFilter that previously served
// the protected resource metadata as a static direct response. It is a no-op once no such
// filter exists, so it costs a single cached Get per reconcile after an upgrade.
//
// TODO: Remove this, along with its call sites and tests, after the v2.0 release.
func (c *MCPRouteController) deleteOAuthProtectedResourceMetadataHRF(ctx context.Context, mcpRoute *aigv1b1.MCPRoute) error {
	var httpRouteFilter egv1a1.HTTPRouteFilter
	name := oauthProtectedResourceMetadataName(mcpRoute.Name)
	err := c.client.Get(ctx, client.ObjectKey{Name: name, Namespace: mcpRoute.Namespace}, &httpRouteFilter)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to get HTTPRouteFilter: %w", err)
	}
	c.logger.Info("Deleting superseded OAuth protected resource metadata HTTPRouteFilter",
		"namespace", httpRouteFilter.Namespace, "name", httpRouteFilter.Name)
	if err = c.client.Delete(ctx, &httpRouteFilter); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete HTTPRouteFilter: %w", err)
	}
	return nil
}

func (c *MCPRouteController) cleanupOAuthResources(ctx context.Context, mcpRoute *aigv1b1.MCPRoute) error {
	// Delete BackendTrafficPolicy.
	backendTrafficPolicyName := oauthProtectedResourceMetadataName(mcpRoute.Name)
	var backendTrafficPolicy egv1a1.BackendTrafficPolicy
	err := c.client.Get(ctx, client.ObjectKey{Name: backendTrafficPolicyName, Namespace: mcpRoute.Namespace}, &backendTrafficPolicy)
	if err == nil {
		c.logger.Info("Deleting BackendTrafficPolicy", "namespace", backendTrafficPolicy.Namespace, "name", backendTrafficPolicy.Name)
		if err = c.client.Delete(ctx, &backendTrafficPolicy); err != nil {
			return fmt.Errorf("failed to delete BackendTrafficPolicy: %w", err)
		}
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to get BackendTrafficPolicy for deletion: %w", err)
	}

	// TODO: Remove after the v2.0 release, together with deleteOAuthProtectedResourceMetadataHRF.
	// If OAuth is disabled on an MCPRoute before the upgraded controller first reconciles it,
	// ensureOAuthResources never runs, so the legacy HTTPRouteFilter has to be deleted here too.
	if err = c.deleteOAuthProtectedResourceMetadataHRF(ctx, mcpRoute); err != nil {
		return fmt.Errorf("failed to delete legacy HTTPRouteFilter: %w", err)
	}

	// Delete OAuth authorization server HTTPRouteFilter.
	authServerFilterName := oauthAuthServerMetadataFilterName(mcpRoute.Name)
	var authServerFilter egv1a1.HTTPRouteFilter
	err = c.client.Get(ctx, client.ObjectKey{Name: authServerFilterName, Namespace: mcpRoute.Namespace}, &authServerFilter)
	if err == nil {
		c.logger.Info("Deleting AuthServer HTTPRouteFilter", "namespace", authServerFilter.Namespace, "name", authServerFilter.Name)
		if err = c.client.Delete(ctx, &authServerFilter); err != nil {
			return fmt.Errorf("failed to delete AuthServer HTTPRouteFilter: %w", err)
		}
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to get AuthServer HTTPRouteFilter for deletion: %w", err)
	}

	return nil
}

// OAuthAuthServerMetadata represents the OAuth authorization server metadata response
// from the /.well-known/oauth-authorization-server endpoint as defined in RFC 8414.
// https://datatracker.ietf.org/doc/html/rfc8414#section-2
type OAuthAuthServerMetadata struct {
	Issuer                                             string   `json:"issuer"`
	AuthorizationEndpoint                              string   `json:"authorization_endpoint"`
	TokenEndpoint                                      string   `json:"token_endpoint"`
	JwksURI                                            string   `json:"jwks_uri"`
	RegistrationEndpoint                               string   `json:"registration_endpoint,omitempty"`
	ScopesSupported                                    []string `json:"scopes_supported,omitempty"`
	ResponseTypesSupported                             []string `json:"response_types_supported,omitempty"`
	ResponseModesSupported                             []string `json:"response_modes_supported,omitempty"`
	GrantTypesSupported                                []string `json:"grant_types_supported,omitempty"`
	TokenEndpointAuthMethodsSupported                  []string `json:"token_endpoint_auth_methods_supported,omitempty"`
	TokenEndpointAuthSigningAlgValuesSupported         []string `json:"token_endpoint_auth_signing_alg_values_supported,omitempty"`
	ServiceDocumentation                               string   `json:"service_documentation,omitempty"`
	UILocalesSupported                                 []string `json:"ui_locales_supported,omitempty"`
	OPPolicyURI                                        string   `json:"op_policy_uri,omitempty"`
	OPTosURI                                           string   `json:"op_tos_uri,omitempty"`
	RevocationEndpoint                                 string   `json:"revocation_endpoint,omitempty"`
	RevocationEndpointAuthMethodsSupported             []string `json:"revocation_endpoint_auth_methods_supported,omitempty"`
	RevocationEndpointAuthSigningAlgValuesSupported    []string `json:"revocation_endpoint_auth_signing_alg_values_supported,omitempty"`
	IntrospectionEndpoint                              string   `json:"introspection_endpoint,omitempty"`
	IntrospectionEndpointAuthMethodsSupported          []string `json:"introspection_endpoint_auth_methods_supported,omitempty"`
	IntrospectionEndpointAuthSigningAlgValuesSupported []string `json:"introspection_endpoint_auth_signing_alg_values_supported,omitempty"`
	CodeChallengeMethodsSupported                      []string `json:"code_challenge_methods_supported,omitempty"`
}

// httpError represents an HTTP error with status code and status message.
type httpError struct {
	statusCode int
	status     string
}

func (h *httpError) Error() string { return fmt.Sprintf("HTTP %d %s", h.statusCode, h.status) }

// invalidMetadataError represents a well-known endpoint that answered with a document we cannot use.
// Some authorization servers return 200 with an empty JSON object at a well-known path they do not
// actually implement, which must be treated as a miss rather than a successful discovery.
type invalidMetadataError struct {
	url string
	err error
}

func (e *invalidMetadataError) Error() string {
	return fmt.Sprintf("unusable authorization server metadata at %s: %v", e.url, e.err)
}

func (e *invalidMetadataError) Unwrap() error { return e.err }

// fetchOAuthAuthServerMetadata fetches OAuth authorization server metadata from the well-known endpoint
// with exponential backoff retry logic. It returns the fetched metadata or an error if all attempts fail.
func fetchOAuthAuthServerMetadata(authServer, metadataURL string, maxRetryElapsedTime time.Duration) (*OAuthAuthServerMetadata, error) {
	// An explicitly configured metadata URL is used verbatim: the whole point of the field is that
	// the document lives somewhere the issuer does not lead to, so there is nothing to derive.
	if metadataURL != "" {
		metadata, err := fetchFirstUsableMetadata([]string{metadataURL}, maxRetryElapsedTime)
		if err != nil {
			return nil, fmt.Errorf("failed to fetch authorization server metadata from %q: %w", metadataURL, err)
		}
		return metadata, nil
	}

	authServerURL, err := url.Parse(authServer)
	if err != nil {
		return nil, fmt.Errorf("invalid authorization server URL: %w", err)
	}

	// Build the well-known URL according to the spec: https://datatracker.ietf.org/doc/html/rfc8414#section-3
	// Some providers like Descope do not honor the spec and put the well-known endpoint
	// after the issuer path, so we try a set of variants to maximize compatibility.
	// See: https://modelcontextprotocol.io/specification/draft/basic/authorization#authorization-server-metadata-discovery
	wellKnownURLVariants := []string{
		fmt.Sprintf("%s://%s%s%s",
			authServerURL.Scheme,
			authServerURL.Host,
			oauthWellKnownAuthorizationServerMetadataPath,
			strings.TrimSuffix(authServerURL.Path, "/"),
		),
		fmt.Sprintf("%s://%s%s%s",
			authServerURL.Scheme,
			authServerURL.Host,
			oidcWellKnownMetadataPath,
			strings.TrimSuffix(authServerURL.Path, "/"),
		),
		fmt.Sprintf("%s://%s%s%s",
			authServerURL.Scheme,
			authServerURL.Host,
			strings.TrimSuffix(authServerURL.Path, "/"),
			oauthWellKnownAuthorizationServerMetadataPath,
		),
		fmt.Sprintf("%s://%s%s%s",
			authServerURL.Scheme,
			authServerURL.Host,
			strings.TrimSuffix(authServerURL.Path, "/"),
			oidcWellKnownMetadataPath,
		),
	}

	metadata, err := fetchFirstUsableMetadata(wellKnownURLVariants, maxRetryElapsedTime)
	if err != nil {
		return nil, fmt.Errorf("failed to discover authorization server metadata for issuer %q: %w", authServer, err)
	}
	return metadata, nil
}

// fetchFirstUsableMetadata tries each candidate URL in order, with exponential backoff per URL,
// and returns the first usable document. A URL that answers with a 4xx or with a document we
// cannot use is a miss, and the next URL is tried. Any other failure is returned immediately.
func fetchFirstUsableMetadata(candidateURLs []string, maxRetryElapsedTime time.Duration) (*OAuthAuthServerMetadata, error) {
	httpClient := &http.Client{Timeout: httpClientTimeout}

	fetchOnce := func(wellKnownURL string, metadata *OAuthAuthServerMetadata) error {
		resp, err := httpClient.Get(wellKnownURL)
		if err != nil {
			urlError, dnsError := &url.Error{}, &net.DNSError{}
			if errors.As(err, &urlError) || errors.As(err, &dnsError) {
				// These errors are highly likely configuration issues, don't retry.
				//
				// ***NOTE***: Do not delete this handling, otherwise all the test case that hitting this
				// will keep retrying until timeout, which slows the tests significantly.
				return backoff.Permanent(fmt.Errorf("failed to fetch OAuth authorization server metadata: %w", err))
			}
			return err
		}
		defer resp.Body.Close()

		// Check for successful response.
		if resp.StatusCode != http.StatusOK {
			// Retry on 5xx server errors, but not on 4xx client errors.
			if resp.StatusCode >= 500 && resp.StatusCode < 600 {
				return &httpError{statusCode: resp.StatusCode, status: resp.Status}
			}
			// 4xx errors are permanent, don't retry.
			return backoff.Permanent(&httpError{statusCode: resp.StatusCode, status: resp.Status})
		}

		// Read and parse the response body, reading one byte past the limit to detect oversized documents.
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxMetadataResponseBytes+1))
		if err != nil {
			// I/O errors during reading might be transient.
			return err
		}
		if len(body) > maxMetadataResponseBytes {
			// Retrying will not make the document smaller, so move to the next variant.
			return backoff.Permanent(&invalidMetadataError{url: wellKnownURL, err: fmt.Errorf("response exceeds %d bytes", maxMetadataResponseBytes)})
		}

		var fetched OAuthAuthServerMetadata
		if err := json.Unmarshal(body, &fetched); err != nil {
			// A body that is not a metadata document at all, such as the HTML a catch-all route
			// serves. Retrying this URL will not change the response, so move to the next variant.
			return backoff.Permanent(&invalidMetadataError{url: wellKnownURL, err: fmt.Errorf("failed to parse JSON: %w", err)})
		}
		// RFC 8414 Section 2 makes issuer REQUIRED, so a document without one is not a metadata
		// document, however well-formed. This is the case for authorization servers that answer 200
		// with an empty JSON object at a well-known path they do not actually implement.
		// Anything beyond this is caller-specific: discoverJWKSURI requires jwks_uri, while the
		// served metadata passes the fetched document through as-is.
		// https://datatracker.ietf.org/doc/html/rfc8414#section-2
		if fetched.Issuer == "" {
			return backoff.Permanent(&invalidMetadataError{url: wellKnownURL, err: errors.New("missing issuer")})
		}
		*metadata = fetched
		return nil
	}

	var lastErr error
	for _, wellKnownURL := range candidateURLs {
		var metadata OAuthAuthServerMetadata
		b := backoff.NewExponentialBackOff()
		b.MaxElapsedTime = maxRetryElapsedTime
		err := backoff.Retry(func() error {
			return fetchOnce(wellKnownURL, &metadata)
		}, b)
		if err == nil { // Success.
			return &metadata, nil
		}
		lastErr = err

		var httpErr *httpError
		var invalidErr *invalidMetadataError
		switch {
		case errors.As(err, &httpErr) && httpErr.statusCode >= 400 && httpErr.statusCode < 500:
			// If it is a 4xx error, try the next URL variant instead of retrying or failing
			continue
		case errors.As(err, &invalidErr):
			// The endpoint answered but the document is unusable, try the next URL variant.
			continue
		default:
			// Other errors, return immediately as the backoff time is exhausted.
			return nil, err
		}
	}

	// We can only get here if every URL was a 4xx or returned an unusable document.
	// Return the last failure.
	return nil, fmt.Errorf("no usable metadata at any candidate URL: %w", lastErr)
}

func oauthProtectedResourceMetadataName(mcpRouteName string) string {
	return fmt.Sprintf("%s%s%s", internalapi.MCPGeneratedResourceCommonPrefix, mcpRouteName, oauthProtectedResourceMetadataSuffix)
}

func oauthAuthServerMetadataFilterName(mcpRouteName string) string {
	return fmt.Sprintf("%s%s%s", internalapi.MCPGeneratedResourceCommonPrefix, mcpRouteName, oauthAuthServerMetadataSuffix)
}

// discoverJWKSURI attempts to discover the JWKS URI from the OAuth authorization server metadata.
// It fetches the well-known metadata endpoint and extracts the jwks_uri field.
func (c *MCPRouteController) discoverJWKSURI(oauth *aigv1b1.MCPRouteOAuth) (string, error) {
	// Fetch OAuth authorization server metadata.
	metadata, err := fetchOAuthAuthServerMetadata(oauth.Issuer, ptr.Deref(oauth.AuthorizationServerMetadataURL, ""), maxRetryElapsedTime)
	switch {
	case err != nil:
		return "", fmt.Errorf("failed to fetch authorization server metadata: %w", err)
	case metadata.JwksURI == "":
		return "", fmt.Errorf("jwks_uri not found in authorization server metadata")
	default:
		return metadata.JwksURI, nil
	}
}

// tryGetBackendsForJWKS attempts to find a BackendCluster that can reach the given JWKS URL.
func (c *MCPRouteController) tryGetBackendsForJWKS(ctx context.Context, jwksURL string) ([]egv1a1.BackendRef, error) {
	var backendTLSPolicies gwapiv1.BackendTLSPolicyList
	if err := c.client.List(ctx, &backendTLSPolicies); err != nil {
		return nil, fmt.Errorf("failed to list BackendTLSPolicy: %w", err)
	}

	u, err := url.Parse(jwksURL)
	if err != nil {
		return nil, fmt.Errorf("failed to parse JWKS URL: %w", err)
	}
	hostname := u.Hostname()

	var backendRefs []egv1a1.BackendRef
	for i := range backendTLSPolicies.Items {
		btp := &backendTLSPolicies.Items[i]
		if string(btp.Spec.Validation.Hostname) == hostname {
			for _, ref := range btp.Spec.TargetRefs {
				backendRefs = append(backendRefs, egv1a1.BackendRef{
					BackendObjectReference: gwapiv1.BackendObjectReference{
						Group: &ref.Group,
						Kind:  &ref.Kind,
						Name:  ref.Name,
					},
				})
			}
		}
	}
	// The cache lists the policies in no particular order and ensureSecurityPolicy rewrites the whole spec on every
	// reconcile. The controller owns the SecurityPolicy, so a reorder would bump its generation and re-enqueue the
	// route, which would rewrite it again until the order happened to repeat. Sort the refs so that the generated spec
	// depends only on the policies that exist.
	slices.SortFunc(backendRefs, func(a, b egv1a1.BackendRef) int {
		return cmp.Or(
			cmp.Compare(string(ptr.Deref(a.Group, "")), string(ptr.Deref(b.Group, ""))),
			cmp.Compare(string(ptr.Deref(a.Kind, "")), string(ptr.Deref(b.Kind, ""))),
			cmp.Compare(string(a.Name), string(b.Name)),
		)
	})

	return backendRefs, nil
}
