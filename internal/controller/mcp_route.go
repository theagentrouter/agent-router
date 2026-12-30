// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package controller

import (
	"context"
	"crypto/sha256"
	stdjson "encoding/json" //nolint:depguard // Stable route hashes across controller and filter config generation.
	"errors"
	"fmt"
	"slices"
	"strings"

	egv1a1 "github.com/envoyproxy/gateway/api/v1alpha1"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlutil "sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
)

const (
	// mcpProxyBackendDummyIP is the placeholder address of the generated MCP proxy Backend.
	//
	// A Backend can only point at a real address, so there is no way to say "forward to a port
	// in my own pod". It names an address from the RFC 5737 TEST-NET-1 documentation range
	// instead, which routes nowhere. Envoy Gateway turns it into a cluster and the extension
	// server rewrites that cluster to reach the in-process proxy on localhost. A cluster that
	// escapes the rewrite would hang until the request timed out; see
	// clusterTargetsMCPProxyBackend in internal/extensionserver.
	mcpProxyBackendDummyIP = "192.0.2.42"
	defaultMCPPath         = "/mcp"
)

// MCPRouteController implements [reconcile.TypedReconciler].
//
// This handles the MCPRoute resource and creates the necessary resources for the external process.
//
// Exported for testing purposes.
type MCPRouteController struct {
	client client.Client
	kube   kubernetes.Interface
	logger logr.Logger
	// gatewayEventChan is a channel to send events to the gateway controller.
	gatewayEventChan chan event.GenericEvent
}

// NewMCPRouteController creates a new reconcile.TypedReconciler[reconcile.Request] for the MCPRoute resource.
func NewMCPRouteController(
	client client.Client, kube kubernetes.Interface, logger logr.Logger,
	gatewayEventChan chan event.GenericEvent,
) *MCPRouteController {
	return &MCPRouteController{
		client:           client,
		kube:             kube,
		logger:           logger,
		gatewayEventChan: gatewayEventChan,
	}
}

// Reconcile implements [reconcile.TypedReconciler].
func (c *MCPRouteController) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	c.logger.Info("Reconciling MCPRoute", "namespace", req.Namespace, "name", req.Name)

	var MCPRoute aigv1b1.MCPRoute
	if err := c.client.Get(ctx, req.NamespacedName, &MCPRoute); err != nil {
		if client.IgnoreNotFound(err) == nil {
			c.logger.Info("Deleting MCPRoute",
				"namespace", req.Namespace, "name", req.Name)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	if err := c.syncMCPRoute(ctx, &MCPRoute); err != nil {
		c.logger.Error(err, "failed to sync MCPRoute")
		c.updateMCPRouteStatus(ctx, &MCPRoute, aigv1b1.ConditionTypeNotAccepted, err.Error())
		return ctrl.Result{}, err
	}
	c.updateMCPRouteStatus(ctx, &MCPRoute, aigv1b1.ConditionTypeAccepted, "MCP Gateway Route reconciled successfully")
	return reconcile.Result{}, nil
}

// syncMCPRoute is the main logic for reconciling the MCPRoute resource.
// This is decoupled from the Reconcile method to centralize the error handling and status updates.
func (c *MCPRouteController) syncMCPRoute(ctx context.Context, mcpRoute *aigv1b1.MCPRoute) (err error) {
	mainHTTPRouteName := internalapi.MCPMainHTTPRoutePrefix + mcpRoute.Name

	// policyApplied becomes true once the SecurityPolicy reflects the spec (see below). On any failing exit before
	// that, including the validation and setup steps that precede the policy step, a route that declares client
	// authentication must not keep a live HTTPRoute without a policy enforcing it: the Gateway's other reconcilers
	// publish the spec-derived view of the route to the MCP proxy regardless of this failure (VerifiedJWT and the
	// authorization rules in particular), so the route would be served trusting claims nothing verified. A route
	// whose existing policy already enforces the current spec keeps it and its HTTPRoute.
	var policyApplied bool
	defer func() {
		if err == nil || policyApplied || !mcpRoute.DeletionTimestamp.IsZero() {
			return
		}
		if removeErr := c.removeUnprotectedMainHTTPRoute(ctx, mcpRoute, mainHTTPRouteName); removeErr != nil {
			err = errors.Join(err, removeErr)
		}
	}()

	// On deletion, propagate to the referenced Gateways and clean up the shared Backend if this
	// is the last MCPRoute in the namespace.
	onDelete, err := handleFinalizer(ctx, c.client, c.logger, mcpRoute, c.onMCPRouteDeleted)
	if err != nil {
		return err
	}
	if onDelete {
		return nil
	}

	// Validate prefixMode=Never (whether set per-backend or inherited from the route-level
	// default): each effectively-Never backend must declare toolSelector.include, and tool
	// names must be unique across all effectively-Never backends on the route.
	if err = validatePerBackendPrefixMode(mcpRoute); err != nil {
		return err
	}

	// Ensure the shared per-namespace MCP proxy Backend exists before creating/updating the HTTPRoute.
	sharedBackendName, err := c.ensureMCPProxyBackend(ctx, mcpRoute.Namespace)
	if err != nil {
		return fmt.Errorf("failed to ensure MCP proxy Backend: %w", err)
	}

	// Clean up the old per-MCPRoute Backend left from before the shared-Backend refactor.
	c.deleteOldMCPRouteBackend(ctx, mcpRoute)

	c.logger.Info("Syncing MCPRoute", "namespace", mcpRoute.Namespace, "name", mcpRoute.Name)

	// The client authentication the route declares (securityPolicy.oauth, apiKeyAuth or extAuth) is
	// enforced by an Envoy Gateway SecurityPolicy that targets the main HTTPRoute by name, so it can be
	// written before that HTTPRoute exists. Writing it first keeps a route from being reachable without
	// its authentication filter: not while a later step of this reconcile fails, not between the two
	// writes, and not on an edit that adds authentication. The data plane trusts the bearer token's
	// claims on the strength of this policy (see MCPRouteAuthorization.VerifiedJWT), so an HTTPRoute
	// that is live without it is an authentication bypass, not a degraded route.
	// The policy is written (or deleted) before the OAuth metadata resources that follow it inside this
	// step, so policyApplied is true as soon as Envoy's authentication for the route reflects the spec,
	// even when that later part of the step fails.
	policyApplied, err = c.syncMCPRouteSecurityPolicy(ctx, mcpRoute, mainHTTPRouteName)
	if policyApplied {
		// From here on the SecurityPolicy reflects the spec, and what the MCP proxy is told about the route
		// is derived from the spec as well (see mcpConfig, VerifiedJWT in particular). The two must not
		// drift apart when a later step fails: after an edit that changes the policy, the proxy would
		// otherwise keep the previous spec's view of the route (its VerifiedJWT flag and authorization
		// rules) while Envoy already enforces the new one. So the Gateways are synced on every exit from
		// this point, not only on success.
		defer func() {
			if gwErr := c.syncGateways(ctx, mcpRoute); gwErr != nil {
				err = errors.Join(err, fmt.Errorf("failed to sync gw pods: %w", gwErr))
			}
		}()
	}
	if err != nil {
		// When the policy was not written, the deferred removeUnprotectedMainHTTPRoute above takes the route down
		// unless its existing policy already enforces the current spec.
		return fmt.Errorf("failed to sync MCP route security policy: %w", err)
	}

	// Create or update the main HTTPRoute that routes to the MCP proxy.
	// The main HTTPRoutes will not be "moved" into the MCP Backend listener in the extension server.
	mainHTTPRoute, existing, err := c.getOrNewHTTPRouteRoute(ctx, mcpRoute, mainHTTPRouteName)
	if err != nil {
		return fmt.Errorf("failed to get or create HTTPRoute: %w", err)
	}
	if err = c.newMainHTTPRoute(mainHTTPRoute, mcpRoute, sharedBackendName); err != nil {
		return fmt.Errorf("failed to construct a new HTTPRoute: %w", err)
	}

	// Create or Update the main HTTPRoute.
	if err = c.createOrUpdateHTTPRoute(ctx, mainHTTPRoute, existing); err != nil {
		return fmt.Errorf("failed to create or update HTTPRoute: %w", err)
	}

	existingPerBackendRoutes, err := c.listExistingPerBackendHTTPRoutes(ctx, mcpRoute)
	if err != nil {
		return fmt.Errorf("failed to list existing per-backend HTTPRoutes: %w", err)
	}

	// Build HTTPRoute for each backend in the MCPRoute to avoid the hard limit of 16 Rules per HTTPRoute.
	// The route here will be moved to the backend listener in the extension server behind the MCP Proxy.
	//
	// Each backend will have its own rule that matches the internalapi.MCPBackendHeader set by the MCP proxy.
	// This allows the MCP proxy to route requests to the correct backend based on the header.
	headers := mcpBackendHeaders(mcpRoute)
	for i := range mcpRoute.Spec.BackendRefs {
		ref := &mcpRoute.Spec.BackendRefs[i]
		name := mcpPerBackendRefHTTPRouteName(mcpRoute.Name, ref.Name)
		httpRoute, existing := existingPerBackendRoutes[name]
		if !existing {
			httpRoute, err = c.newHTTPRoute(mcpRoute, name)
			if err != nil {
				return fmt.Errorf("failed to construct a new HTTPRoute for backend %s: %w", ref.Name, err)
			}
		}
		if err = c.newPerBackendRefHTTPRoute(ctx, httpRoute, mcpRoute, ref, headers); err != nil {
			return fmt.Errorf("failed to construct a new HTTPRoute for backend %s: %w", ref.Name, err)
		}
		if err = c.createOrUpdateHTTPRoute(ctx, httpRoute, existing); err != nil {
			return fmt.Errorf("failed to create or update HTTPRoute for backend %s: %w", ref.Name, err)
		}
		delete(existingPerBackendRoutes, name)
	}

	if err = c.deleteOrphanedPerBackendResources(ctx, mcpRoute, existingPerBackendRoutes); err != nil {
		return fmt.Errorf("failed to delete orphaned per-backend resources: %w", err)
	}
	return nil
}

func mcpPerBackendRefHTTPRouteName(mcpRouteName string, backendName gwapiv1.ObjectName) string {
	return fmt.Sprintf("%s%s-%s", internalapi.MCPPerBackendRefHTTPRoutePrefix, mcpRouteName, backendName)
}

func (c *MCPRouteController) createOrUpdateHTTPRoute(ctx context.Context, httpRoute *gwapiv1.HTTPRoute, update bool) error {
	if update {
		c.logger.Info("Updating HTTPRoute", "namespace", httpRoute.Namespace, "name", httpRoute.Name)
		if err := c.client.Update(ctx, httpRoute); err != nil {
			return fmt.Errorf("failed to update HTTPRoute: %w", err)
		}
	} else {
		c.logger.Info("Creating HTTPRoute", "namespace", httpRoute.Namespace, "name", httpRoute.Name)
		if err := c.client.Create(ctx, httpRoute); err != nil {
			return fmt.Errorf("failed to create HTTPRoute: %w", err)
		}
	}
	return nil
}

func (c *MCPRouteController) getOrNewHTTPRouteRoute(ctx context.Context, mcpRoute *aigv1b1.MCPRoute, routeName string) (*gwapiv1.HTTPRoute, bool, error) {
	httpRoute := &gwapiv1.HTTPRoute{}
	err := c.client.Get(ctx, client.ObjectKey{Name: routeName, Namespace: mcpRoute.Namespace}, httpRoute)
	existing := err == nil
	if apierrors.IsNotFound(err) {
		// This means that this MCPRoute is a new one.
		httpRoute, err = c.newHTTPRoute(mcpRoute, routeName)
		if err != nil {
			return nil, false, err
		}
	} else if err != nil {
		return nil, false, fmt.Errorf("failed to get HTTPRoute: %w", err)
	}
	return httpRoute, existing, nil
}

func (c *MCPRouteController) newHTTPRoute(mcpRoute *aigv1b1.MCPRoute, routeName string) (*gwapiv1.HTTPRoute, error) {
	httpRoute := &gwapiv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:        routeName,
			Namespace:   mcpRoute.Namespace,
			Labels:      make(map[string]string),
			Annotations: make(map[string]string),
		},
		Spec: gwapiv1.HTTPRouteSpec{},
	}
	// Copy labels from MCPRoute to HTTPRoute.
	for k, v := range mcpRoute.Labels {
		httpRoute.Labels[k] = v
	}
	// Copy non-controller annotations from MCPRoute to HTTPRoute.
	for k, v := range mcpRoute.Annotations {
		httpRoute.Annotations[k] = v
	}
	if err := ctrlutil.SetControllerReference(mcpRoute, httpRoute, c.client.Scheme()); err != nil {
		return nil, fmt.Errorf("failed to set controller reference for HTTPRoute: %w", err)
	}
	return httpRoute, nil
}

// listExistingPerBackendHTTPRoutes returns a map of name -> HTTPRoute for all per-backend
// HTTPRoutes currently owned by this MCPRoute.
func (c *MCPRouteController) listExistingPerBackendHTTPRoutes(ctx context.Context, mcpRoute *aigv1b1.MCPRoute) (map[string]*gwapiv1.HTTPRoute, error) {
	var ownedRoutes gwapiv1.HTTPRouteList
	if err := c.client.List(ctx, &ownedRoutes,
		client.InNamespace(mcpRoute.Namespace),
		client.MatchingFields{k8sClientIndexMCPRouteToOwnedHTTPRoute: namespacedNameIndexKey(mcpRoute.Name, mcpRoute.Namespace)},
	); err != nil {
		return nil, fmt.Errorf("failed to list owned HTTPRoutes: %w", err)
	}
	existing := make(map[string]*gwapiv1.HTTPRoute, len(ownedRoutes.Items))
	for i := range ownedRoutes.Items {
		r := &ownedRoutes.Items[i]
		if strings.HasPrefix(r.Name, internalapi.MCPPerBackendRefHTTPRoutePrefix) {
			existing[r.Name] = r
		}
	}
	return existing, nil
}

// deleteOrphanedPerBackendResources deletes per-backend HTTPRoutes and their corresponding
// HTTPRouteFilters and credential Secrets that are no longer referenced by any backendRef in the MCPRoute spec.
func (c *MCPRouteController) deleteOrphanedPerBackendResources(ctx context.Context, mcpRoute *aigv1b1.MCPRoute, orphaned map[string]*gwapiv1.HTTPRoute) error {
	for name, route := range orphaned {
		c.logger.Info("Deleting orphaned per-backend HTTPRoute", "namespace", route.Namespace, "name", name)
		if err := c.client.Delete(ctx, route); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to delete orphaned HTTPRoute %s: %w", name, err)
		}

		filterName := strings.Replace(name, internalapi.MCPPerBackendRefHTTPRoutePrefix, internalapi.MCPPerBackendHTTPRouteFilterPrefix, 1)
		c.logger.Info("Deleting orphaned per-backend HTTPRouteFilter", "namespace", mcpRoute.Namespace, "name", filterName)
		filter := &egv1a1.HTTPRouteFilter{ObjectMeta: metav1.ObjectMeta{Name: filterName, Namespace: mcpRoute.Namespace}}
		if err := c.client.Delete(ctx, filter); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to delete orphaned HTTPRouteFilter %s: %w", filterName, err)
		}

		// Credential secrets are only created for backends with secretRef-based API keys. Only
		// delete the Secret if it is controlled by this MCPRoute.
		credSecretName := internalapi.MCPPerBackendCredentialSecretPrefix + strings.TrimPrefix(name, internalapi.MCPPerBackendRefHTTPRoutePrefix)
		if err := c.deleteOwnedCredentialSecret(ctx, mcpRoute, credSecretName); err != nil {
			return fmt.Errorf("failed to delete orphaned credential secret %s: %w", credSecretName, err)
		}
	}
	return nil
}

// removeUnprotectedMainHTTPRoute deletes the main HTTPRoute of an MCPRoute that declares client authentication when
// no SecurityPolicy enforcing that authentication exists for it, so that a failed policy write never leaves the route
// reachable without the authentication it declares. It does nothing for a route without client authentication, for a
// route whose existing SecurityPolicy already enforces every authentication method the spec declares (the previous
// authentication still holds until the policy can be rewritten), and when the HTTPRoute is already gone.
//
// An existing policy that does not cover the spec is not enough: the MCP proxy's view of the route is derived from the
// spec (see MCPRouteAuthorization.VerifiedJWT), so a route that gains oauth in an edit whose policy write fails would
// otherwise be served with an apiKeyAuth- or extAuth-only policy while the proxy trusts unverified bearer token claims.
// When the policy cannot be read, the route is not served either, since it cannot be shown to be protected.
func (c *MCPRouteController) removeUnprotectedMainHTTPRoute(ctx context.Context, mcpRoute *aigv1b1.MCPRoute, mainHTTPRouteName string) error {
	sp := mcpRoute.Spec.SecurityPolicy
	if sp == nil || (sp.OAuth == nil && sp.APIKeyAuth == nil && sp.ExtAuth == nil) {
		return nil
	}
	var policy egv1a1.SecurityPolicy
	err := c.client.Get(ctx, client.ObjectKey{Name: internalapi.MCPGeneratedResourceCommonPrefix + mcpRoute.Name, Namespace: mcpRoute.Namespace}, &policy)
	if err == nil && securityPolicyEnforces(&policy, sp, mainHTTPRouteName) {
		return nil
	}
	if err != nil && !apierrors.IsNotFound(err) {
		c.logger.Error(err, "failed to get SecurityPolicy, not serving the MCPRoute until it can be verified",
			"namespace", mcpRoute.Namespace, "name", mcpRoute.Name)
	}
	route := &gwapiv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Name: mainHTTPRouteName, Namespace: mcpRoute.Namespace}}
	if err := c.client.Delete(ctx, route); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to delete the main HTTPRoute %s: %w", mainHTTPRouteName, err)
	}
	c.logger.Info("Deleted the main HTTPRoute of an MCPRoute whose SecurityPolicy could not be written", "namespace", mcpRoute.Namespace, "name", mainHTTPRouteName)
	return nil
}

// securityPolicyEnforces reports whether the generated SecurityPolicy targets the main HTTPRoute, is not being deleted,
// and configures every client authentication method the MCPRoute spec declares.
func securityPolicyEnforces(policy *egv1a1.SecurityPolicy, declared *aigv1b1.MCPRouteSecurityPolicy, mainHTTPRouteName string) bool {
	if !policy.DeletionTimestamp.IsZero() {
		return false
	}
	if !slices.ContainsFunc(policy.Spec.TargetRefs, func(ref gwapiv1.LocalPolicyTargetReferenceWithSectionName) bool {
		return ref.Kind == "HTTPRoute" && string(ref.Name) == mainHTTPRouteName
	}) {
		return false
	}
	if declared.OAuth != nil && (policy.Spec.JWT == nil || len(policy.Spec.JWT.Providers) == 0) {
		return false
	}
	if declared.APIKeyAuth != nil && policy.Spec.APIKeyAuth == nil {
		return false
	}
	if declared.ExtAuth != nil && policy.Spec.ExtAuth == nil {
		return false
	}
	// Each method being present is not enough: an edit that changes how one is enforced (oauth.claimToHeaders,
	// issuer, audiences, API key credentials, the ext auth service...) and whose policy write failed leaves a policy
	// enforcing the previous spec while the MCP proxy follows the new one. For example, a header newly mapped from
	// a verified claim and forwarded to a backend would be taken from the client as is. The policy carries a hash of
	// the spec it was generated from; when it differs, the policy does not enforce the current spec. Policies
	// written by a controller version that did not stamp the hash fall back to the checks above until rewritten.
	if hash, ok := policy.Annotations[mcpRouteSecurityPolicyHashAnnotationKey]; ok && hash != mcpRouteSecurityPolicyHash(declared) {
		return false
	}
	return true
}

// newMainHTTPRoute updates the main HTTPRoute with the MCPRoute.
func (c *MCPRouteController) newMainHTTPRoute(dst *gwapiv1.HTTPRoute, mcpRoute *aigv1b1.MCPRoute, backendName string) error {
	// This routes incoming MCP client requests to the MCP proxy in the ext proc.
	servingPath := ptr.Deref(mcpRoute.Spec.Path, defaultMCPPath)
	rules := []gwapiv1.HTTPRouteRule{{
		Matches: []gwapiv1.HTTPRouteMatch{
			{
				Path: &gwapiv1.HTTPPathMatch{
					Type:  ptr.To(gwapiv1.PathMatchExact),
					Value: ptr.To(servingPath),
				},
				Headers: mcpRoute.Spec.Headers,
			},
		},
		BackendRefs: []gwapiv1.HTTPBackendRef{
			{
				BackendRef: gwapiv1.BackendRef{
					BackendObjectReference: gwapiv1.BackendObjectReference{
						Group:     ptr.To(gwapiv1.Group("gateway.envoyproxy.io")),
						Kind:      ptr.To(gwapiv1.Kind("Backend")),
						Name:      gwapiv1.ObjectName(backendName),
						Namespace: ptr.To(gwapiv1.Namespace(mcpRoute.Namespace)),
						Port:      ptr.To(gwapiv1.PortNumber(internalapi.MCPProxyPort)),
					},
				},
			},
		},
		Timeouts: &gwapiv1.HTTPRouteTimeouts{
			// TODO: make it configurable via MCPRoute.Spec?
			Request:        ptr.To(gwapiv1.Duration("30m")),
			BackendRequest: ptr.To(gwapiv1.Duration("30m")),
		},

		// Set the MCP route header to indicate which MCPRoute this request is for.
		// The MCP proxy uses this to initialize sessions with the backend MCP servers
		// attached to this MCPRoute.
		Filters: []gwapiv1.HTTPRouteFilter{
			{
				Type: gwapiv1.HTTPRouteFilterRequestHeaderModifier,
				RequestHeaderModifier: &gwapiv1.HTTPHeaderFilter{
					Set: []gwapiv1.HTTPHeader{
						{
							Name:  internalapi.MCPRouteHeader,
							Value: mcpRouteHeaderValue(mcpRoute),
						},
					},
				},
			},
		},
	}}

	// Add OAuth metadata endpoints if authentication is configured.
	if mcpRoute.Spec.SecurityPolicy != nil && mcpRoute.Spec.SecurityPolicy.OAuth != nil {
		// OAuth 2.0 Protected Resource Metadata (RFC 9728).
		//
		// Served by the MCP proxy rather than by a static direct response. When
		// protectedResourceMetadata.resource is omitted, the identifier is derived from the
		// request, which a direct response body cannot do. A pinned resource is served the
		// same way. The well-known path includes this route's serving path, so MCPRoutes on
		// one listener can each configure OAuth as long as those paths differ.
		//
		// Suffix path: /.well-known/oauth-protected-resource{pathPrefix} (if pathPrefix exists).
		protectedResourceSuffixPath := fmt.Sprintf("%s%s", internalapi.OAuthProtectedResourceMetadataPath, strings.TrimSuffix(servingPath, "/"))
		protectedResourceSuffixRule := gwapiv1.HTTPRouteRule{
			Name: ptr.To(gwapiv1.SectionName("oauth-protected-resource-metadata")),
			Matches: []gwapiv1.HTTPRouteMatch{
				{
					Path: &gwapiv1.HTTPPathMatch{
						Type:  ptr.To(gwapiv1.PathMatchExact),
						Value: ptr.To(protectedResourceSuffixPath),
					},
					Headers: mcpRoute.Spec.Headers,
				},
			},
			BackendRefs: []gwapiv1.HTTPBackendRef{
				{
					BackendRef: gwapiv1.BackendRef{
						BackendObjectReference: gwapiv1.BackendObjectReference{
							Group:     ptr.To(gwapiv1.Group("gateway.envoyproxy.io")),
							Kind:      ptr.To(gwapiv1.Kind("Backend")),
							Name:      gwapiv1.ObjectName(backendName),
							Namespace: ptr.To(gwapiv1.Namespace(mcpRoute.Namespace)),
							Port:      ptr.To(gwapiv1.PortNumber(internalapi.MCPProxyPort)),
						},
					},
				},
			},
			// The MCP proxy resolves which MCPRoute's OAuth configuration to serve from this
			// header, exactly as it does for MCP traffic on the main rule.
			Filters: []gwapiv1.HTTPRouteFilter{
				{
					Type: gwapiv1.HTTPRouteFilterRequestHeaderModifier,
					RequestHeaderModifier: &gwapiv1.HTTPHeaderFilter{
						Set: []gwapiv1.HTTPHeader{
							{
								Name:  internalapi.MCPRouteHeader,
								Value: mcpRouteHeaderValue(mcpRoute),
							},
						},
					},
				},
			},
		}
		rules = append(rules, protectedResourceSuffixRule)

		// Extract path component for RFC 8414 compliant well-known URI construction
		// RFC 8414: https://datatracker.ietf.org/doc/html/rfc8414#section-3.1
		// Pattern: "/.well-known/oauth-authorization-server" + issuer_path_component.
		authServerMeataFilterName := oauthAuthServerMetadataFilterName(mcpRoute.Name)

		// Suffix path: /.well-known/oauth-authorization-server{pathPrefix} (if pathPrefix exists).
		authServerSuffixPath := fmt.Sprintf("%s%s", oauthWellKnownAuthorizationServerMetadataPath, strings.TrimSuffix(servingPath, "/"))
		authServerSuffixRule := gwapiv1.HTTPRouteRule{
			Name: ptr.To(gwapiv1.SectionName("oauth-authorization-server-metadata")),
			Matches: []gwapiv1.HTTPRouteMatch{
				{
					Path: &gwapiv1.HTTPPathMatch{
						Type:  ptr.To(gwapiv1.PathMatchExact),
						Value: ptr.To(authServerSuffixPath),
					},
					Headers: mcpRoute.Spec.Headers,
				},
			},
			Filters: []gwapiv1.HTTPRouteFilter{
				{
					Type: gwapiv1.HTTPRouteFilterExtensionRef,
					ExtensionRef: &gwapiv1.LocalObjectReference{
						Group: gwapiv1.Group("gateway.envoyproxy.io"),
						Kind:  gwapiv1.Kind("HTTPRouteFilter"),
						Name:  gwapiv1.ObjectName(authServerMeataFilterName),
					},
				},
			},
		}
		// Suffix path: /.well-known/openid-configuration{pathPrefix} (if pathPrefix exists).
		authServerSuffixPathOIDC := fmt.Sprintf("%s%s", oidcWellKnownMetadataPath, servingPath)
		authServerSuffixRuleOIDC := gwapiv1.HTTPRouteRule{
			Name: ptr.To(gwapiv1.SectionName("oauth-authorization-server-metadata-oidc")),
			Matches: []gwapiv1.HTTPRouteMatch{
				{
					Path: &gwapiv1.HTTPPathMatch{
						Type:  ptr.To(gwapiv1.PathMatchExact),
						Value: ptr.To(authServerSuffixPathOIDC),
					},
					Headers: mcpRoute.Spec.Headers,
				},
			},
			Filters: []gwapiv1.HTTPRouteFilter{
				{
					Type: gwapiv1.HTTPRouteFilterExtensionRef,
					ExtensionRef: &gwapiv1.LocalObjectReference{
						Group: gwapiv1.Group("gateway.envoyproxy.io"),
						Kind:  gwapiv1.Kind("HTTPRouteFilter"),
						Name:  gwapiv1.ObjectName(authServerMeataFilterName),
					},
				},
			},
		}
		rules = append(rules, authServerSuffixRule, authServerSuffixRuleOIDC)
	}
	dst.Spec.Rules = rules

	copyMCPRouteMetadataToHTTPRoute(dst, mcpRoute)
	return nil
}

// copyMCPRouteMetadataToHTTPRoute copies the MCPRoute's labels, annotations, parent references, and hostnames
// onto the generated HTTPRoute. It is shared by newMainHTTPRoute and newPerBackendRefHTTPRoute.
func copyMCPRouteMetadataToHTTPRoute(dst *gwapiv1.HTTPRoute, mcpRoute *aigv1b1.MCPRoute) {
	// Initialize labels and annotations maps if they don't exist.
	if dst.Labels == nil {
		dst.Labels = make(map[string]string)
	}
	if dst.Annotations == nil {
		dst.Annotations = make(map[string]string)
	}

	// Copy labels from MCPRoute to HTTPRoute.
	for k, v := range mcpRoute.Labels {
		dst.Labels[k] = v
	}

	// Copy non-controller annotations from MCPRoute to HTTPRoute.
	for k, v := range mcpRoute.Annotations {
		dst.Annotations[k] = v
	}

	// Mark this HTTPRoute as generated by the MCP Gateway controller so that
	// this will invoke an extension server update.
	dst.Spec.ParentRefs = mcpRoute.Spec.ParentRefs
	// Carry the MCPRoute's hostnames onto the HTTPRoute so the route lands in the per-host
	// virtual host (mirrors AIGatewayRoute). Without this the MCP route is host-less and
	// stranded in the wildcard vhost, shadowed by host-scoped inference routes -> /mcp 404s.
	dst.Spec.Hostnames = mcpRoute.Spec.Hostnames
}

// newPerBackendRefHTTPRoute creates an HTTPRoute for each backend reference in the MCPRoute.
func (c *MCPRouteController) newPerBackendRefHTTPRoute(ctx context.Context, dst *gwapiv1.HTTPRoute, mcpRoute *aigv1b1.MCPRoute, ref *aigv1b1.MCPRouteBackendRef, headers mcpBackendRouteHeaders) error {
	if ns := ref.Namespace; ns != nil && *ns != gwapiv1.Namespace(mcpRoute.Namespace) {
		// TODO: do this in a CEL or webhook validation or start supporting cross-namespace references with ReferenceGrant.
		return fmt.Errorf("cross-namespace backend reference is not supported: backend %s/%s in MCPRoute %s/%s",
			*ns, ref.Name, mcpRoute.Namespace, mcpRoute.Name)
	}
	mcpBackendToHTTPRouteRule, err := c.mcpBackendRefToHTTPRouteRule(ctx, mcpRoute, ref, headers)
	if err != nil {
		return fmt.Errorf("failed to convert MCPRouteRule to HTTPRouteRule: %w", err)
	}
	dst.Spec.Rules = []gwapiv1.HTTPRouteRule{mcpBackendToHTTPRouteRule}

	copyMCPRouteMetadataToHTTPRoute(dst, mcpRoute)
	return nil
}

// syncGateways synchronizes the gateways referenced by the MCPRoute by sending events to the gateway controller.
func (c *MCPRouteController) syncGateways(ctx context.Context, mcpRoute *aigv1b1.MCPRoute) error {
	for _, p := range mcpRoute.Spec.ParentRefs {
		gwNamespace := mcpRoute.Namespace
		if p.Namespace != nil {
			gwNamespace = string(*p.Namespace)
		}
		if err := c.syncGateway(ctx, gwNamespace, string(p.Name)); err != nil {
			if mcpRoute.DeletionTimestamp != nil && apierrors.IsNotFound(err) {
				continue
			}
			return err
		}
	}
	return nil
}

// syncGateway is a helper function for syncGateways that sends one GenericEvent to the gateway controller.
func (c *MCPRouteController) syncGateway(ctx context.Context, namespace, name string) error {
	var gw gwapiv1.Gateway
	if err := c.client.Get(ctx, client.ObjectKey{Name: name, Namespace: namespace}, &gw); err != nil {
		if apierrors.IsNotFound(err) {
			c.logger.Info("Gateway not found", "namespace", namespace, "name", name)
			return fmt.Errorf("gateway %s/%s not found: %w", namespace, name, err)
		}
		c.logger.Error(err, "failed to get Gateway", "namespace", namespace, "name", name)
		return fmt.Errorf("failed to get Gateway %s/%s: %w", namespace, name, err)
	}
	c.logger.Info("Syncing Gateway", "namespace", gw.Namespace, "name", gw.Name)
	c.gatewayEventChan <- event.GenericEvent{Object: &gw}
	return nil
}

// updateMCPRouteStatus updates the status of the MCPRoute.
func (c *MCPRouteController) updateMCPRouteStatus(ctx context.Context, route *aigv1b1.MCPRoute, conditionType string, message string) {
	// The retry re-reads the object, so record the generation that this reconcile processed
	// before it, not one edited in the meantime.
	observedGeneration := route.Generation
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := c.client.Get(ctx, client.ObjectKey{Name: route.Name, Namespace: route.Namespace}, route); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}

		route.Status.Conditions = newConditions(observedGeneration, conditionType, message)
		return c.client.Status().Update(ctx, route)
	})
	if err != nil {
		c.logger.Error(err, "failed to update MCPRoute status")
	}
}

// ensureMCPProxyBackend ensures that the shared MCP proxy Backend exists in the given namespace.
// It is referenced by every main HTTPRoute in the namespace and lives in the same namespace as
// those HTTPRoutes, so the reference is valid for any number of parent Gateways (including
// cross-namespace ones). It is intentionally not owned by an MCPRoute or Gateway — a single
// MCPRoute/Gateway is not a correct owner when the Backend is shared; instead it is tagged with the
// managed-by label so cleanupSharedMCPProxyBackend can tell it apart from a user-provided Backend.
//
// Because the Backend has no owner reference it is not watched (the controller builder no longer
// Owns Backends); this call runs on every MCPRoute reconcile, so an out-of-band deletion self-heals
// on the next reconcile of any MCPRoute in the namespace. Returns the Backend's name.
func (c *MCPRouteController) ensureMCPProxyBackend(ctx context.Context, namespace string) (string, error) {
	name := internalapi.MCPProxyBackendName
	var backend egv1a1.Backend
	err := c.client.Get(ctx, client.ObjectKey{Name: name, Namespace: namespace}, &backend)
	if err != nil && !apierrors.IsNotFound(err) {
		return "", fmt.Errorf("failed to get MCP proxy Backend: %w", err)
	}

	if apierrors.IsNotFound(err) {
		// Backend doesn't exist, create it.
		backend = egv1a1.Backend{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
				Labels:    map[string]string{managedByLabel: managedByValue},
			},
			Spec: egv1a1.BackendSpec{
				Endpoints: []egv1a1.BackendEndpoint{
					{
						IP: &egv1a1.IPEndpoint{
							Address: mcpProxyBackendDummyIP,
							Port:    int32(internalapi.MCPProxyPort),
						},
					},
				},
			},
		}
		c.logger.Info("Creating shared MCP proxy Backend", "namespace", namespace, "name", name)
		if err = c.client.Create(ctx, &backend); err != nil && !apierrors.IsAlreadyExists(err) {
			// AlreadyExists: a concurrent MCPRoute reconcile in the same namespace created it; fine.
			return "", fmt.Errorf("failed to create MCP proxy Backend: %w", err)
		}
	}

	return name, nil
}

// onMCPRouteDeleted runs from the finalizer when an MCPRoute is being deleted: it propagates the
// deletion to the referenced Gateways and, if this was the last live MCPRoute in the namespace,
// removes the shared MCP proxy Backend.
func (c *MCPRouteController) onMCPRouteDeleted(ctx context.Context, mcpRoute *aigv1b1.MCPRoute) error {
	// Run the shared-Backend cleanup even if propagating to Gateways fails. handleFinalizer removes
	// the finalizer regardless of the returned error, so this is the only chance to avoid leaking
	// the Backend; skipping it on a transient syncGateways error would orphan it for good.
	syncErr := c.syncGateways(ctx, mcpRoute)
	c.cleanupSharedMCPProxyBackend(ctx, mcpRoute)
	return syncErr
}

// cleanupSharedMCPProxyBackend deletes the shared MCP proxy Backend once the MCPRoute being
// deleted is the last live one in its namespace. Best-effort: if a concurrent delete leaves the
// Backend behind it is harmless — it is a single placeholder and the next MCPRoute in the
// namespace reuses it via ensureMCPProxyBackend.
func (c *MCPRouteController) cleanupSharedMCPProxyBackend(ctx context.Context, mcpRoute *aigv1b1.MCPRoute) {
	var routes aigv1b1.MCPRouteList
	if err := c.client.List(ctx, &routes, client.InNamespace(mcpRoute.Namespace)); err != nil {
		c.logger.Error(err, "failed to list MCPRoutes for shared Backend cleanup", "namespace", mcpRoute.Namespace)
		return
	}
	for i := range routes.Items {
		r := &routes.Items[i]
		// Keep the Backend if any other MCPRoute in the namespace is still live (not being deleted).
		// The list is namespace-scoped, so name uniquely identifies the route being deleted.
		if r.Name != mcpRoute.Name && r.GetDeletionTimestamp().IsZero() {
			return
		}
	}
	// Fetch first and only delete a Backend we created: a user may own a Backend that happens to
	// share the fixed name, and it lacks our managed-by label. Deleting it would not be ours to do.
	var backend egv1a1.Backend
	if err := c.client.Get(ctx, client.ObjectKey{Name: internalapi.MCPProxyBackendName, Namespace: mcpRoute.Namespace}, &backend); err != nil {
		if !apierrors.IsNotFound(err) {
			c.logger.Error(err, "failed to get shared MCP proxy Backend for cleanup", "name", internalapi.MCPProxyBackendName)
		}
		return
	}
	if backend.Labels[managedByLabel] != managedByValue {
		return // Not created by us — leave it alone.
	}
	// The owned main HTTPRoute that references this Backend is garbage-collected asynchronously after
	// the MCPRoute is gone, so there is a brief window where it dangles; harmless, as the whole route
	// is being torn down.
	c.logger.Info("Deleting shared MCP proxy Backend (last MCPRoute in namespace removed)",
		"namespace", mcpRoute.Namespace, "name", internalapi.MCPProxyBackendName)
	if err := c.client.Delete(ctx, &backend); err != nil && !apierrors.IsNotFound(err) {
		c.logger.Error(err, "failed to delete shared MCP proxy Backend", "name", internalapi.MCPProxyBackendName)
	}
}

// deleteOldMCPRouteBackend deletes the legacy per-MCPRoute Backend if it still exists and is
// owned by this MCPRoute. This is a one-time migration cleanup from the old naming scheme
// ({ns}-{routeName}-mcp-proxy) to the shared per-namespace Backend (ai-eg-mcp-proxy).
func (c *MCPRouteController) deleteOldMCPRouteBackend(ctx context.Context, mcpRoute *aigv1b1.MCPRoute) {
	oldName := fmt.Sprintf("%s-%s-mcp-proxy", mcpRoute.Namespace, mcpRoute.Name)
	if oldName == internalapi.MCPProxyBackendName {
		return // Degenerate name collision (e.g. ns "ai"/route "eg"); never touch the shared Backend here.
	}
	var backend egv1a1.Backend
	if err := c.client.Get(ctx, client.ObjectKey{Name: oldName, Namespace: mcpRoute.Namespace}, &backend); err != nil {
		return // Already gone or unreadable — nothing to do.
	}
	// Only delete if this MCPRoute is the controller owner; skip the shared (owner-less) Backend.
	owner := metav1.GetControllerOf(&backend)
	if owner == nil || owner.UID != mcpRoute.UID {
		return
	}
	c.logger.Info("Deleting legacy per-MCPRoute mcp-proxy Backend", "namespace", mcpRoute.Namespace, "name", oldName)
	if err := c.client.Delete(ctx, &backend); err != nil && !apierrors.IsNotFound(err) {
		c.logger.Error(err, "failed to delete legacy mcp-proxy Backend", "name", oldName)
	}
}

func mcpBackendRefFilterName(mcpRoute *aigv1b1.MCPRoute, backendName gwapiv1.ObjectName) string {
	return fmt.Sprintf("%s%s-%s", internalapi.MCPPerBackendHTTPRouteFilterPrefix, mcpRoute.Name, backendName)
}

func mcpCredentialSecretName(mcpRoute *aigv1b1.MCPRoute, backendName gwapiv1.ObjectName) string {
	return fmt.Sprintf("%s%s-%s", internalapi.MCPPerBackendCredentialSecretPrefix, mcpRoute.Name, backendName)
}

// mcpBackendRefToHTTPRouteRule creates a HTTPRouteRule for the given MCPRouteBackendRef.
// The rule routes requests to the specified backend using internalapi.MCPBackendHeader,
// which is set by the MCP proxy based on its routing logic.
// This route rule will eventually be moved to the backend listener in the extension server.
func (c *MCPRouteController) mcpBackendRefToHTTPRouteRule(ctx context.Context, mcpRoute *aigv1b1.MCPRoute, ref *aigv1b1.MCPRouteBackendRef, headers mcpBackendRouteHeaders) (gwapiv1.HTTPRouteRule, error) {
	egFilterName := mcpBackendRefFilterName(mcpRoute, ref.Name)

	// Determine credential handling from the backend's security policy.
	// - inline API keys with injectionPolicy Always (default): use RequestHeaderModifier (no security
	//   benefit from a Secret since the plaintext is already in the MCPRoute CRD manifest).
	// - secretRef API keys, and inline keys with injectionPolicy IfNotPresent: use credentialInjection
	//   via a managed Secret. RequestHeaderModifier Set always replaces, so IfNotPresent needs
	//   HTTPCredentialInjectionFilter.overwrite=false to inject only when the header is absent.
	// - query param API keys: embed in the URL rewrite path (There is no route filter support for query params).
	var credentialSecretName string
	var credentialHeader *string
	credentialOverwrite := true
	var inlineHeaderFilter *gwapiv1.HTTPRouteFilter
	fullPathPtr := ptr.Deref(ref.Path, defaultMCPPath)

	if ref.SecurityPolicy != nil && ref.SecurityPolicy.APIKey != nil {
		apiKey := ref.SecurityPolicy.APIKey
		overwrite := ptr.Deref(apiKey.InjectionPolicy, aigv1b1.MCPBackendAPIKeyInjectionAlways) != aigv1b1.MCPBackendAPIKeyInjectionIfNotPresent

		switch {
		case apiKey.QueryParam != nil:
			// Query parameter injection cannot use Envoy Gateway's credentialInjection filter;
			// embed directly in the URL rewrite path. injectionPolicy does not apply here.
			// TODO: evaluate alternatives to avoid embedding the secret in the HTTPRoute manifest.
			apiKeyLiteral, err := c.readAPIKey(ctx, mcpRoute.Namespace, apiKey)
			if err != nil {
				return gwapiv1.HTTPRouteRule{}, fmt.Errorf("failed to read API key for backend %s: %w", ref.Name, err)
			}
			fullPathPtr = fmt.Sprintf("%s?%s=%s", fullPathPtr, *apiKey.QueryParam, apiKeyLiteral)
		case apiKey.Inline != nil && overwrite:
			// Inline API key: inject via RequestHeaderModifier directly. The value is already
			// visible in the MCPRoute manifest, so a separate Secret adds no security benefit.
			header := ptr.Deref(apiKey.Header, "Authorization")
			value := *apiKey.Inline
			if header == "Authorization" {
				value = "Bearer " + value
			}
			inlineHeaderFilter = &gwapiv1.HTTPRouteFilter{
				Type: gwapiv1.HTTPRouteFilterRequestHeaderModifier,
				RequestHeaderModifier: &gwapiv1.HTTPHeaderFilter{
					Set: []gwapiv1.HTTPHeader{
						{Name: gwapiv1.HTTPHeaderName(header), Value: value},
					},
				},
			}
		case apiKey.SecretRef != nil || apiKey.Inline != nil:
			// Header injection that must honor injectionPolicy: create a managed credential Secret
			// and use HTTPRouteFilter credentialInjection. Inline IfNotPresent shares this
			// path because RequestHeaderModifier Set always replaces the header.
			credSecretName := mcpCredentialSecretName(mcpRoute, ref.Name)
			if err := c.ensureCredentialSecret(ctx, credSecretName, mcpRoute, apiKey); err != nil {
				return gwapiv1.HTTPRouteRule{}, fmt.Errorf("failed to ensure credential secret for backend %s: %w", ref.Name, err)
			}
			credentialSecretName = credSecretName
			credentialHeader = apiKey.Header
			credentialOverwrite = overwrite
		}
	}

	// Ensure the HTTPRouteFilter for this backend with URL rewrite and optional credential injection.
	if err := c.ensureMCPBackendRefHTTPFilter(ctx, egFilterName, mcpRoute, credentialSecretName, credentialHeader, credentialOverwrite); err != nil {
		return gwapiv1.HTTPRouteRule{}, fmt.Errorf("failed to ensure MCP backend HTTP filter: %w", err)
	}

	filters := []gwapiv1.HTTPRouteFilter{
		{
			Type: gwapiv1.HTTPRouteFilterExtensionRef,
			ExtensionRef: &gwapiv1.LocalObjectReference{
				Group: "gateway.envoyproxy.io",
				Kind:  "HTTPRouteFilter",
				Name:  gwapiv1.ObjectName(egFilterName),
			},
		},
	}
	if inlineHeaderFilter != nil {
		filters = append(filters, *inlineHeaderFilter)
	}
	filters = append(filters, gwapiv1.HTTPRouteFilter{
		Type: gwapiv1.HTTPRouteFilterURLRewrite,
		URLRewrite: &gwapiv1.HTTPURLRewriteFilter{
			Path: &gwapiv1.HTTPPathModifier{
				Type:            gwapiv1.FullPathHTTPPathModifier,
				ReplaceFullPath: ptr.To(fullPathPtr),
			},
		},
	})

	match := func(route string) gwapiv1.HTTPRouteMatch {
		return gwapiv1.HTTPRouteMatch{
			Path: &gwapiv1.HTTPPathMatch{Type: ptr.To(gwapiv1.PathMatchPathPrefix), Value: ptr.To("/")},
			Headers: []gwapiv1.HTTPHeaderMatch{
				{Name: internalapi.MCPBackendHeader, Value: string(ref.Name)},
				{Name: internalapi.MCPRouteHeader, Value: route},
			},
		}
	}
	matches := []gwapiv1.HTTPRouteMatch{match(mcpRouteHeaderValue(mcpRoute))}
	if headers.callback != "" {
		matches = append(matches, match(headers.callback))
	}
	if headers.subscription != "" {
		addPOST := func(method string) {
			subscription := match(headers.subscription)
			subscription.Method = ptr.To(gwapiv1.HTTPMethodPost)
			subscription.Headers = append(subscription.Headers, gwapiv1.HTTPHeaderMatch{Name: "Mcp-Method", Value: method})
			matches = append(matches, subscription)
		}
		addPOST("subscriptions/listen")
		if mcpRoute.Spec.ProtocolTranslation == aigv1b1.MCPProtocolTranslationAuto {
			// Confirm the same target before opening each new stream.
			addPOST("server/discover")
		}
	}
	return gwapiv1.HTTPRouteRule{
		Matches: matches,
		Filters: filters,
		BackendRefs: []gwapiv1.HTTPBackendRef{{
			BackendRef: gwapiv1.BackendRef{
				BackendObjectReference: gwapiv1.BackendObjectReference{
					Group:     ref.Group,
					Kind:      ref.Kind,
					Name:      ref.Name,
					Namespace: ref.Namespace,
					Port:      ref.Port,
				},
			},
		}},
		Timeouts: &gwapiv1.HTTPRouteTimeouts{
			Request:        ptr.To(gwapiv1.Duration("30m")),
			BackendRequest: ptr.To(gwapiv1.Duration("30m")),
		},
	}, nil
}

// The proxy config and backend listener update independently. Derive the
// exact matches once per route, even when it has many backend references.
type mcpBackendRouteHeaders struct {
	callback, subscription string
}

func mcpBackendHeaders(route *aigv1b1.MCPRoute) mcpBackendRouteHeaders {
	return mcpBackendRouteHeaders{
		callback:     mcpCallbackRouteHeaderValue(route),
		subscription: mcpSubscriptionRouteHeaderValue(route),
	}
}

func hasModernTranslationWithOAuth(route *aigv1b1.MCPRoute) bool {
	return (route.Spec.ProtocolTranslation == aigv1b1.MCPProtocolTranslationLegacyToModern ||
		route.Spec.ProtocolTranslation == aigv1b1.MCPProtocolTranslationAuto) &&
		route.Spec.SecurityPolicy != nil && route.Spec.SecurityPolicy.OAuth != nil
}

// A callback can carry a user's answer across requests. Bind it to the
// precise generation in which the interaction started.
func mcpCallbackRouteHeaderValue(route *aigv1b1.MCPRoute) string {
	if !route.Spec.TranslationCallbacks || !hasModernTranslationWithOAuth(route) {
		return ""
	}
	h := sha256.New()
	fmt.Fprintf(h, "%q %d", route.UID, route.Generation)
	// Locally translated manifests may have no UID or generation.
	for i := range route.Spec.BackendRefs {
		b := &route.Spec.BackendRefs[i]
		fmt.Fprintf(h, " %q %q %q %q %d %q", ptr.Deref(b.Group, ""), ptr.Deref(b.Kind, "Service"),
			ptr.Deref(b.Namespace, gwapiv1.Namespace(route.Namespace)), b.Name, ptr.Deref(b.Port, 0), ptr.Deref(b.Path, defaultMCPPath))
	}
	return fmt.Sprintf("%s@%x", mcpRouteHeaderValue(route), h.Sum(nil))
}

// Toggling callbacks bumps generation without changing the destination or
// permissions of subscriptions/listen. Keep its match usable in both update
// orders. Bind every other spec field and the UID to prevent cross-route reuse.
func mcpSubscriptionRouteHeaderValue(route *aigv1b1.MCPRoute) string {
	if !route.Spec.TranslationSubscriptions || !hasModernTranslationWithOAuth(route) {
		return ""
	}
	spec := route.Spec
	spec.TranslationCallbacks = false
	data, err := stdjson.Marshal(&spec)
	if err != nil {
		// Omit the listener match. The proxy rejects an enabled subscription
		// without a revision, so it cannot fall through to the native route.
		return ""
	}
	h := sha256.New()
	fmt.Fprintf(h, "%q ", route.UID)
	h.Write(data)
	return fmt.Sprintf("%s@listen-%x", mcpRouteHeaderValue(route), h.Sum(nil))
}

func mcpRouteHeaderValue(mcpRoute *aigv1b1.MCPRoute) string {
	return fmt.Sprintf("%s/%s", mcpRoute.Namespace, mcpRoute.Name)
}

// ensureMCPBackendRefHTTPFilter ensures that an HTTPRouteFilter exists for the given backend reference in the MCPRoute.
// When credentialSecretName is non-empty, the filter is configured with credential injection referencing
// the given secret (which must store the credential under the InjectedCredentialKey key). overwrite is
// forwarded to HTTPCredentialInjectionFilter so the API key is only injected when the header is
// missing if overwrite is false (injectionPolicy IfNotPresent). When credentialSecretName is empty,
// only URL hostname rewrite is configured.
func (c *MCPRouteController) ensureMCPBackendRefHTTPFilter(ctx context.Context, filterName string, mcpRoute *aigv1b1.MCPRoute,
	credentialSecretName string, credentialHeader *string, overwrite bool,
) error {
	filter := &egv1a1.HTTPRouteFilter{
		ObjectMeta: metav1.ObjectMeta{
			Name:      filterName,
			Namespace: mcpRoute.Namespace,
		},
		Spec: egv1a1.HTTPRouteFilterSpec{
			// Rewrite the hostname to the backend service name.
			// This allows Envoy to route to public MCP services with SNI matching the service name.
			URLRewrite: &egv1a1.HTTPURLRewriteFilter{
				Hostname: &egv1a1.HTTPHostnameModifier{
					Type: egv1a1.BackendHTTPHostnameModifier,
				},
			},
		},
	}

	if credentialSecretName != "" {
		filter.Spec.CredentialInjection = &egv1a1.HTTPCredentialInjectionFilter{
			Overwrite: ptr.To(overwrite),
			Header:    credentialHeader,
			Credential: egv1a1.InjectedCredential{
				ValueRef: gwapiv1.SecretObjectReference{
					Name: gwapiv1.ObjectName(credentialSecretName),
				},
			},
		}
	}

	if err := ctrlutil.SetControllerReference(mcpRoute, filter, c.client.Scheme()); err != nil {
		return fmt.Errorf("failed to set controller reference for HTTPRouteFilter: %w", err)
	}
	// Create or Update the HTTPRouteFilter.
	var existingFilter egv1a1.HTTPRouteFilter
	err := c.client.Get(ctx, client.ObjectKey{Name: filterName, Namespace: mcpRoute.Namespace}, &existingFilter)
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to get HTTPRouteFilter: %w", err)
	}

	if apierrors.IsNotFound(err) {
		c.logger.Info("Creating HTTPRouteFilter", "namespace", filter.Namespace, "name", filter.Name)
		if err = c.client.Create(ctx, filter); err != nil {
			return fmt.Errorf("failed to create HTTPRouteFilter: %w", err)
		}
	} else {
		previousCredentialSecretName := ""
		if existingFilter.Spec.CredentialInjection != nil {
			previousCredentialSecretName = string(existingFilter.Spec.CredentialInjection.Credential.ValueRef.Name)
		}
		// Delete only on credential-injection transitions to avoid per-reconcile Delete calls.
		if previousCredentialSecretName != "" && previousCredentialSecretName != credentialSecretName {
			// The name comes from the existing filter's spec, which is user-editable. Only delete the
			// Secret if it is controlled by this MCPRoute, so that the controller cannot be used to delete
			// arbitrary Secrets in the namespace.
			if err = c.deleteOwnedCredentialSecret(ctx, mcpRoute, previousCredentialSecretName); err != nil {
				return fmt.Errorf("failed to delete stale credential secret %s: %w", previousCredentialSecretName, err)
			}
		}

		// Update existing filter unconditionally to ensure it matches the desired state.
		existingFilter.Spec = filter.Spec
		c.logger.Info("Updating HTTPRouteFilter", "namespace", existingFilter.Namespace, "name", existingFilter.Name)
		if err = c.client.Update(ctx, &existingFilter); err != nil {
			return fmt.Errorf("failed to update HTTPRouteFilter: %w", err)
		}
	}
	return nil
}

// deleteOwnedCredentialSecret deletes the named Secret in the MCPRoute's namespace only if it is
// controlled by the given MCPRoute. Secrets that do not exist or that are not controlled by the
// MCPRoute are left untouched. The delete uses a UID precondition so that a Secret that is replaced
// between the read and the delete is never removed.
func (c *MCPRouteController) deleteOwnedCredentialSecret(ctx context.Context, mcpRoute *aigv1b1.MCPRoute, name string) error {
	secret, err := c.kube.CoreV1().Secrets(mcpRoute.Namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if !metav1.IsControlledBy(secret, mcpRoute) {
		c.logger.Info("Skipping deletion of credential secret not controlled by the MCPRoute",
			"namespace", mcpRoute.Namespace, "name", name, "mcpRoute", mcpRoute.Name)
		return nil
	}
	err = c.kube.CoreV1().Secrets(mcpRoute.Namespace).Delete(ctx, name, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &secret.UID},
	})
	if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
		return err
	}
	if err == nil {
		c.logger.Info("Deleted credential secret", "namespace", mcpRoute.Namespace, "name", name)
	}
	return nil
}

// ensureCredentialSecret creates or updates a Kubernetes Secret that holds the formatted credential
// value under the InjectedCredentialKey key. This secret is referenced by the HTTPRouteFilter's credentialInjection,
// keeping the plaintext API key out of the HTTPRoute manifest.
func (c *MCPRouteController) ensureCredentialSecret(ctx context.Context, secretName string, mcpRoute *aigv1b1.MCPRoute, apiKey *aigv1b1.MCPBackendAPIKey) error {
	apiKeyLiteral, err := c.readAPIKey(ctx, mcpRoute.Namespace, apiKey)
	if err != nil {
		return fmt.Errorf("failed to read API key: %w", err)
	}

	// Format the credential value. The credentialInjection filter injects
	// this verbatim into the target header.
	credentialValue := apiKeyLiteral
	header := ptr.Deref(apiKey.Header, "Authorization")
	if header == "Authorization" {
		credentialValue = "Bearer " + apiKeyLiteral
	}

	desired := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: mcpRoute.Namespace,
		},
		Data: map[string][]byte{
			egv1a1.InjectedCredentialKey: []byte(credentialValue),
		},
	}
	setRefErr := ctrlutil.SetControllerReference(mcpRoute, desired, c.client.Scheme())
	if setRefErr != nil {
		return fmt.Errorf("failed to set controller reference for credential secret: %w", setRefErr)
	}

	existing, err := c.kube.CoreV1().Secrets(mcpRoute.Namespace).Get(ctx, secretName, metav1.GetOptions{})
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to get credential secret: %w", err)
		}
		c.logger.Info("Creating credential secret", "namespace", mcpRoute.Namespace, "name", secretName)
		if _, err = c.kube.CoreV1().Secrets(mcpRoute.Namespace).Create(ctx, desired, metav1.CreateOptions{}); err != nil {
			return fmt.Errorf("failed to create credential secret: %w", err)
		}
		return nil
	}

	// Update if the credential value changed.
	if string(existing.Data[egv1a1.InjectedCredentialKey]) != credentialValue {
		existing.Data = desired.Data
		c.logger.Info("Updating credential secret", "namespace", mcpRoute.Namespace, "name", secretName)
		if _, err = c.kube.CoreV1().Secrets(mcpRoute.Namespace).Update(ctx, existing, metav1.UpdateOptions{}); err != nil {
			return fmt.Errorf("failed to update credential secret: %w", err)
		}
	}
	return nil
}

func (c *MCPRouteController) readAPIKey(ctx context.Context, namespace string, apiKey *aigv1b1.MCPBackendAPIKey) (string, error) {
	key := ptr.Deref(apiKey.Inline, "")
	if key == "" {
		secretRef := apiKey.SecretRef
		secret, err := c.kube.CoreV1().Secrets(namespace).Get(ctx, string(secretRef.Name), metav1.GetOptions{})
		if err != nil {
			return "", fmt.Errorf("failed to get secret for API key: %w", err)
		}
		if k, ok := secret.Data["apiKey"]; ok {
			key = string(k)
		} else if key, ok = secret.StringData["apiKey"]; !ok {
			return "", fmt.Errorf("secret %s/%s does not contain 'apiKey' key", namespace, secretRef.Name)
		}
	}
	return key, nil
}

// validatePerBackendPrefixMode checks that prefixMode=Never is used correctly, whether it is
// set on a specific backend or inherited from the route-level default: every backend whose
// *effective* PrefixMode is Never must declare toolSelector.include, and the declared tool
// names must be unique across all Never-mode backends on the route. Prompt names are validated
// the same way, but only for backends that opt in by declaring promptSelector.include — a
// Never-mode backend that leaves promptSelector unset simply keeps its prompts prefixed (see
// mcpproxy.mergePromptsList), so no declaration is required for backends without prompts.
//
// The effective-mode resolution here (per-backend override falling back to the route-level
// default, itself defaulting to Always) must stay in sync with effectivePrefixMode in
// internal/mcpproxy/config.go, which performs the same resolution at request time.
//
// The exact-list requirement (as opposed to allowing an unfiltered or regex toolSelector/
// promptSelector for Never mode) is intentional: it is what lets uniqueness of bare names be
// proven here, at admission time, before the route is ever accepted, rather than discovered as
// a runtime ambiguity between live backend catalogs that can change independently of this
// resource. Always-mode backends don't need this restriction because their prefixed names
// ("<backendName>__<tool>") can't collide with each other as long as backend names are unique,
// which is already enforced elsewhere.
func validatePerBackendPrefixMode(mcpRoute *aigv1b1.MCPRoute) error {
	routeMode := aigv1b1.MCPRoutePrefixModeAlways
	if mcpRoute.Spec.PrefixMode != nil {
		routeMode = *mcpRoute.Spec.PrefixMode
	}

	seenTools := make(map[string]string)   // tool name → first backend name that claimed it
	seenPrompts := make(map[string]string) // prompt name → first backend name that claimed it
	for i := range mcpRoute.Spec.BackendRefs {
		ref := &mcpRoute.Spec.BackendRefs[i]
		effectiveMode := routeMode
		if ref.PrefixMode != nil {
			effectiveMode = *ref.PrefixMode
		}
		if effectiveMode != aigv1b1.MCPRoutePrefixModeNever {
			continue
		}
		backendName := string(ref.Name)
		if ref.ToolSelector == nil || len(ref.ToolSelector.Include) == 0 {
			return fmt.Errorf("prefixMode Never requires backend %q to explicitly enumerate its tools via toolSelector.include so names can be validated for uniqueness", backendName)
		}
		for _, tool := range ref.ToolSelector.Include {
			if first, collision := seenTools[tool]; collision {
				return fmt.Errorf("prefixMode Never requires tool names to be unique across backends, but %q is declared by both %q and %q", tool, first, backendName)
			}
			seenTools[tool] = backendName
		}
		if ref.PromptSelector == nil {
			continue // Opt-in: this backend's prompts stay prefixed under Never mode.
		}
		for _, prompt := range ref.PromptSelector.Include {
			if first, collision := seenPrompts[prompt]; collision {
				return fmt.Errorf("prefixMode Never requires prompt names to be unique across backends, but %q is declared by both %q and %q", prompt, first, backendName)
			}
			seenPrompts[prompt] = backendName
		}
	}
	return nil
}
