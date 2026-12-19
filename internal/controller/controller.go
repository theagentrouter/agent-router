// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package controller

import (
	"context"
	"fmt"
	"strconv"
	"time"

	egv1a1 "github.com/envoyproxy/gateway/api/v1alpha1"
	"github.com/go-logr/logr"
	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsclientset "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/version"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlutil "sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/source"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
	gwaiev1 "sigs.k8s.io/gateway-api-inference-extension/api/v1"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"
	gwapiv1a3 "sigs.k8s.io/gateway-api/apis/v1alpha3"
	gwapiv1b1 "sigs.k8s.io/gateway-api/apis/v1beta1"

	aigv1a1 "github.com/envoyproxy/ai-gateway/api/v1alpha1"
	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
	"github.com/envoyproxy/ai-gateway/internal/ratelimit/runner"
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(Scheme))
	utilruntime.Must(aigv1a1.AddToScheme(Scheme))
	utilruntime.Must(aigv1b1.AddToScheme(Scheme))
	utilruntime.Must(apiextensionsv1.AddToScheme(Scheme))
	utilruntime.Must(egv1a1.AddToScheme(Scheme))
	utilruntime.Must(gwapiv1.Install(Scheme))
	utilruntime.Must(gwapiv1a3.Install(Scheme))
	utilruntime.Must(gwapiv1b1.Install(Scheme))
	utilruntime.Must(gwaiev1.Install(Scheme))
}

// Scheme contains the necessary schemes for the AI Gateway.
//
// This is exported for testing purposes.
var Scheme = runtime.NewScheme()

// Options defines the program configurable options that may be passed on the command line.
type Options struct {
	// ExtProcLogLevel is the log level for the external processor, e.g., debug, info, warn, or error.
	ExtProcLogLevel string
	// ExtProcLogFormat is the log output format for the external processor, "text" or "json".
	// Empty means the extproc default, which is text.
	ExtProcLogFormat string
	// ExtProcEnableRedaction enables redaction of sensitive information in debug logs for the external processor.
	ExtProcEnableRedaction bool
	// ExtProcImage is the image for the external processor set on Deployment.
	ExtProcImage string
	// ExtProcImagePullPolicy is the image pull policy for the external processor set on Deployment.
	ExtProcImagePullPolicy corev1.PullPolicy
	// EnableLeaderElection enables leader election for the controller manager.
	// Enabling this ensures there is only one active controller manager.
	EnableLeaderElection bool
	// UDSPath is the path to the UDS socket for the external processor.
	UDSPath string
	// DisableMutatingWebhook disables the mutating webhook for the Gateway for testing purposes.
	DisableMutatingWebhook bool
	// RequestHeaderAttributes is the comma-separated key-value pairs for mapping HTTP request headers to Otel attributes shared across metrics, spans, and access logs.
	RequestHeaderAttributes *string
	// TracingRequestHeaderAttributes is the comma-separated key-value pairs for mapping HTTP request headers to otel span attributes.
	TracingRequestHeaderAttributes *string
	// MetricsRequestHeaderAttributes is the comma-separated key-value pairs for mapping HTTP request headers to Otel metric attributes.
	MetricsRequestHeaderAttributes *string
	// LogRequestHeaderAttributes is the comma-separated key-value pairs for mapping HTTP request headers to access log attributes.
	LogRequestHeaderAttributes *string
	// RootPrefix is the root prefix for all the routes handled by the AI Gateway.
	RootPrefix string
	// ExtProcExtraEnvVars is the semicolon-separated key=value pairs for extra environment variables in extProc container.
	ExtProcExtraEnvVars string
	// ExtProcImagePullSecrets is the semicolon-separated list of image pull secret names for extProc container.
	ExtProcImagePullSecrets string
	// ExtProcMaxRecvMsgSize is the maximum message size in bytes that the gRPC server can receive for extProc.
	ExtProcMaxRecvMsgSize int
	// FilterConfigBundleMaxSlots is the number of part Secrets the filter config bundle may be split into, and the
	// number of optional part slots the webhook projects into every gateway pod.
	// A change rolls the gateway pods, since a pod's slots are fixed at creation. A lowered value takes effect
	// only once the filter config fits in it: until then the config is not written and the pods keep their
	// previous config.
	FilterConfigBundleMaxSlots int
	// MCPSessionEncryptionSeed is the seed used to derive the encryption key for MCP session encryption.
	MCPSessionEncryptionSeed string
	// MCPSessionEncryptionIterations is the number of iterations to use for PBKDF2 key derivation for MCP session encryption.
	MCPSessionEncryptionIterations int
	// MCPFallbackSessionEncryptionSeed is the optional fallback seed used for MCP session key rotation.
	MCPFallbackSessionEncryptionSeed string
	// MCPFallbackSessionEncryptionIterations is the number of iterations used in the fallback PBKDF2 key derivation for MCP session encryption.
	MCPFallbackSessionEncryptionIterations int
	// FileIDEncryptionSeed is the seed used to derive the encryption key for Files/Batch API ids.
	FileIDEncryptionSeed string
	// FileIDEncryptionIterations is the number of PBKDF2 iterations for Files/Batch API id encryption.
	FileIDEncryptionIterations int
	// FileIDFallbackEncryptionSeed is the optional fallback seed used for Files/Batch API id key rotation.
	FileIDFallbackEncryptionSeed string
	// FileIDFallbackEncryptionIterations is the number of PBKDF2 iterations for the fallback seed.
	FileIDFallbackEncryptionIterations int
	// EndpointPrefixes is the comma-separated key-value pairs for endpoint prefixes.
	EndpointPrefixes string
	// RateLimitRunner is the xDS runner that serves rate limit configs to the rate limit service.
	RateLimitRunner *runner.Runner
	// EnvoyGatewayNamespace is the namespace where Envoy Gateway is deployed.
	EnvoyGatewayNamespace string
	// CredentialPreRotationWindow is how long before expiry the BackendSecurityPolicy controller rotates
	// short-lived credentials (AWS OIDC, Azure, GCP).
	CredentialPreRotationWindow time.Duration
}

// StartControllers starts the controllers for the AI Gateway.
// This blocks until the manager is stopped.
//
// Note: this is tested with envtest, hence the test exists outside of this package. See /tests/controller_test.go.
func StartControllers(ctx context.Context, mgr manager.Manager, config *rest.Config, logger logr.Logger, options *Options) (err error) {
	c := mgr.GetClient()
	indexer := mgr.GetFieldIndexer()
	if err = ApplyIndexing(ctx, indexer.IndexField); err != nil {
		return fmt.Errorf("failed to apply indexing: %w", err)
	}
	var versionInfo *version.Info
	kube := kubernetes.NewForConfigOrDie(config)
	versionInfo, err = kube.Discovery().ServerVersion()
	if err != nil {
		return fmt.Errorf("failed to get server version: %w", err)
	}

	gatewayEventChan := make(chan event.GenericEvent, 100)
	// The extproc builder is shared by the mutating webhook and the gateway
	// reconciler. The webhook uses this builder instance to inject the container;
	// the reconciler builds an identical one from the same options to write the
	// desired config hash to workload pod templates.
	extProcBuilder := newExtProcBuilder(options, isKubernetes133OrLater(versionInfo, logger), logger)
	gatewayC := NewGatewayController(c, kubernetes.NewForConfigOrDie(config),
		logger.WithName("gateway"), options.EnvoyGatewayNamespace,
		false, uuid.NewString, options, isKubernetes133OrLater(versionInfo, logger),
		mgr.GetEventRecorder("envoy-ai-gateway-controller"))
	if err = TypedControllerBuilderForCRD(mgr, &gwapiv1.Gateway{}).
		WatchesRawSource(source.Channel(
			gatewayEventChan,
			&handler.EnqueueRequestForObject{},
		)).
		Complete(gatewayC); err != nil {
		return fmt.Errorf("failed to create controller for Gateway: %w", err)
	}

	aiGatewayRouteEventChan := make(chan event.GenericEvent, 100)
	routeC := NewAIGatewayRouteController(c, kubernetes.NewForConfigOrDie(config), logger.WithName("ai-gateway-route"),
		gatewayEventChan, options.RootPrefix,
	)
	if err = TypedControllerBuilderForCRD(mgr, &aigv1b1.AIGatewayRoute{}).
		Owns(&gwapiv1.HTTPRoute{}).
		Owns(&egv1a1.HTTPRouteFilter{}).
		// The shared backendPriority HTTPRouteFilters are not owned by any AIGatewayRoute, so Owns does not
		// cover them. Recreate or restore one when it is deleted or edited while AIGatewayRoutes still use its
		// priority.
		Watches(&egv1a1.HTTPRouteFilter{},
			handler.EnqueueRequestsFromMapFunc(routeC.backendPriorityFilterToAIGatewayRoutes),
			builder.WithPredicates(backendPriorityFilterChangedPredicate()),
		).
		// Whether a rule kept out of MergeBackends gets the priority 0 filter depends on the Backends'
		// spec.fallback (see keepRuleOutOfMergeBackends), so redo it when that changes.
		Watches(&egv1a1.Backend{},
			handler.EnqueueRequestsFromMapFunc(routeC.backendToAIGatewayRoutes),
			builder.WithPredicates(backendFallbackChangedPredicate()),
		).
		WatchesRawSource(source.Channel(
			aiGatewayRouteEventChan,
			&handler.EnqueueRequestForObject{},
		)).
		Complete(routeC); err != nil {
		return fmt.Errorf("failed to create controller for AIGatewayRoute: %w", err)
	}

	aiServiceBackendEventChan := make(chan event.GenericEvent, 100)
	backendC := NewAIServiceBackendController(c, kubernetes.NewForConfigOrDie(config), logger.
		WithName("ai-service-backend"), aiGatewayRouteEventChan)
	if err = TypedControllerBuilderForCRD(mgr, &aigv1b1.AIServiceBackend{}).
		WatchesRawSource(source.Channel(
			aiServiceBackendEventChan,
			&handler.EnqueueRequestForObject{},
		)).
		Complete(backendC); err != nil {
		return fmt.Errorf("failed to create controller for AIServiceBackend: %w", err)
	}

	backendSecurityPolicyEventChan := make(chan event.GenericEvent, 100)
	inferencePoolEventChan := make(chan event.GenericEvent, 100)
	backendSecurityPolicyC := NewBackendSecurityPolicyController(c, kubernetes.NewForConfigOrDie(config), logger.
		WithName("backend-security-policy"), aiServiceBackendEventChan, inferencePoolEventChan, options.CredentialPreRotationWindow)
	if err = TypedControllerBuilderForCRD(mgr, &aigv1b1.BackendSecurityPolicy{}).
		WatchesRawSource(source.Channel(
			backendSecurityPolicyEventChan,
			&handler.EnqueueRequestForObject{},
		)).
		Owns(&corev1.Secret{}).
		Complete(backendSecurityPolicyC); err != nil {
		return fmt.Errorf("failed to create controller for BackendSecurityPolicy: %w", err)
	}

	// Check if InferencePool CRD exists before creating the controller.
	crdClient, err := apiextensionsclientset.NewForConfig(config)
	if err != nil {
		return fmt.Errorf("failed to create CRD client for inference extension: %w", err)
	}
	const inferencePoolCRD = "inferencepools.inference.networking.k8s.io"
	if _, crdErr := crdClient.ApiextensionsV1().CustomResourceDefinitions().Get(ctx, inferencePoolCRD, metav1.GetOptions{}); crdErr != nil {
		if apierrors.IsNotFound(crdErr) {
			logger.Info("InferencePool CRD not found, skipping InferencePool controller. " +
				"If you need it, please install the Gateway API Inference Extension CRDs.")
		} else {
			return fmt.Errorf("failed to query InferencePool CRD: %w", crdErr)
		}
	} else {
		// CRD exists, create the controller.
		inferencePoolC := NewInferencePoolController(c, kubernetes.NewForConfigOrDie(config), logger.
			WithName("inference-pool"), inferencePoolEventChan, gatewayEventChan)
		if err = TypedControllerBuilderForCRD(mgr, &gwaiev1.InferencePool{}).
			Watches(&gwapiv1.Gateway{}, handler.EnqueueRequestsFromMapFunc(inferencePoolC.gatewayEventHandler)).
			Watches(&aigv1b1.AIGatewayRoute{}, handler.EnqueueRequestsFromMapFunc(inferencePoolC.aiGatewayRouteEventHandler)).
			Watches(&gwapiv1.HTTPRoute{}, handler.EnqueueRequestsFromMapFunc(inferencePoolC.httpRouteEventHandler)).
			WatchesRawSource(source.Channel(
				inferencePoolEventChan,
				&handler.EnqueueRequestForObject{},
			)).
			Complete(inferencePoolC); err != nil {
			return fmt.Errorf("failed to create controller for InferencePool: %w", err)
		}
	}
	mcpRouteEventChan := make(chan event.GenericEvent, 100)
	secretC := NewSecretController(c, kubernetes.NewForConfigOrDie(config), logger.
		WithName("secret"), backendSecurityPolicyEventChan, mcpRouteEventChan)
	// Do not use TypedControllerBuilderForCRD for secret, as changing a secret content doesn't change the generation.
	if err = ctrl.NewControllerManagedBy(mgr).
		For(&corev1.Secret{}).
		Complete(secretC); err != nil {
		return fmt.Errorf("failed to create controller for Secret: %w", err)
	}

	mcpRouteC := NewMCPRouteController(c, kubernetes.NewForConfigOrDie(config), logger.WithName("ai-gateway-mcp-route"),
		gatewayEventChan,
	)
	if err = TypedControllerBuilderForCRD(mgr, &aigv1b1.MCPRoute{}).
		Owns(&gwapiv1.HTTPRoute{}).
		// The SecurityPolicy enforces the route's client authentication; if it disappears, the route must
		// not stay reachable without it until an unrelated event reconciles the route.
		Owns(&egv1a1.SecurityPolicy{}).
		WatchesRawSource(source.Channel(
			mcpRouteEventChan,
			&handler.EnqueueRequestForObject{},
		)).
		Complete(mcpRouteC); err != nil {
		return fmt.Errorf("failed to create controller for MCPRoute: %w", err)
	}

	// GatewayConfig controller for gateway-scoped configuration.
	gatewayConfigC := NewGatewayConfigController(c, logger.WithName("gateway-config"), gatewayEventChan)
	if err = TypedControllerBuilderForCRD(mgr, &aigv1b1.GatewayConfig{}).
		Complete(gatewayConfigC); err != nil {
		return fmt.Errorf("failed to create controller for GatewayConfig: %w", err)
	}

	var quotaPolicyEventChan chan event.GenericEvent
	// QuotaPolicy controller for backend quota rate limiting.
	if options.RateLimitRunner != nil {
		quotaPolicyEventChan = make(chan event.GenericEvent, 100)
		quotaPolicyC := NewQuotaPolicyController(c, kube, logger.WithName("quota-policy"), options.RateLimitRunner, aiGatewayRouteEventChan)
		if err = TypedControllerBuilderForCRD(mgr, &aigv1a1.QuotaPolicy{}).
			Watches(&aigv1b1.AIServiceBackend{}, handler.EnqueueRequestsFromMapFunc(quotaPolicyC.BackendToQuotaPolicy)).
			WatchesRawSource(source.Channel(
				quotaPolicyEventChan,
				&handler.EnqueueRequestForObject{},
			)).
			Complete(quotaPolicyC); err != nil {
			return fmt.Errorf("failed to create controller for QuotaPolicy: %w", err)
		}
	}

	guardrailPolicyC := NewGuardrailPolicyController(c, kube, logger.WithName("guardrail-policy"), aiGatewayRouteEventChan)
	if err = TypedControllerBuilderForCRD(mgr, &aigv1b1.GuardrailPolicy{}).
		Watches(&aigv1b1.AIServiceBackend{}, handler.EnqueueRequestsFromMapFunc(guardrailPolicyC.BackendToGuardrailPolicy)).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(guardrailPolicyC.SecretToGuardrailPolicy)).
		Complete(guardrailPolicyC); err != nil {
		return fmt.Errorf("failed to create controller for GuardrailPolicy: %w", err)
	}

	// ReferenceGrant changes can authorize or revoke AIGatewayRoute,
	// BackendSecurityPolicy, and QuotaPolicy references.
	referenceGrantC := NewReferenceGrantController(c, logger.WithName("reference-grant"), aiGatewayRouteEventChan, backendSecurityPolicyEventChan, quotaPolicyEventChan)
	if err = TypedControllerBuilderForCRD(mgr, &gwapiv1b1.ReferenceGrant{}).
		Complete(referenceGrantC); err != nil {
		return fmt.Errorf("failed to create controller for ReferenceGrant: %w", err)
	}

	if !options.DisableMutatingWebhook {
		h := admission.WithCustomDefaulter(Scheme, &corev1.Pod{}, newGatewayMutator(c, mgr.GetAPIReader(), kube,
			logger.WithName("gateway-mutator"),
			extProcBuilder,
		))
		mgr.GetWebhookServer().Register("/mutate", &webhook.Admission{Handler: h})
	}

	if err = mgr.Start(ctx); err != nil { // This blocks until the manager is stopped.
		return fmt.Errorf("failed to start controller manager: %w", err)
	}
	return nil
}

// TypedControllerBuilderForCRD returns a new controller builder for the given CRD object type.
//
// This is to share the common logic for setting up a controller for a given object type.
//
// Exported for testing purposes in tests/controller_test.go.
func TypedControllerBuilderForCRD(mgr ctrl.Manager, obj client.Object) *ctrl.Builder {
	return ctrl.NewControllerManagedBy(mgr).
		For(obj).
		// We do not need to watch for changes in the status subresource.
		WithEventFilter(predicate.GenerationChangedPredicate{})
}

const (
	// Indexes for AI Gateway
	//
	// k8sClientIndexAIGatewayRouteToAttachedGateway is the index name that maps from a Gateway to the
	// AIGatewayRoute that attaches to it.
	k8sClientIndexAIGatewayRouteToAttachedGateway = "GWAPIGatewayToReferencingAIGatewayRoute"
	// k8sClientIndexSecretToReferencingBackendSecurityPolicy is the index name that maps
	// from a Secret to the BackendSecurityPolicy that references it.
	k8sClientIndexSecretToReferencingBackendSecurityPolicy = "SecretToReferencingBackendSecurityPolicy"
	// k8sClientIndexSecretToReferencingMCPRoute is the index name that maps
	// from a Secret to the MCPRoute that references it.
	k8sClientIndexSecretToReferencingMCPRoute = "SecretToReferencingMCPRoute"
	// k8sClientIndexBackendToReferencingAIGatewayRoute is the index name that maps from a Backend to the
	// AIGatewayRoute that references it.
	k8sClientIndexBackendToReferencingAIGatewayRoute = "BackendToReferencingAIGatewayRoute"
	// k8sClientIndexAIServiceBackendToTargetingBackendSecurityPolicy is the index name that maps from an AIServiceBackend
	// to the BackendSecurityPolicy whose targetRefs contains the AIServiceBackend.
	k8sClientIndexAIServiceBackendToTargetingBackendSecurityPolicy = "AIServiceBackendToTargetingBackendSecurityPolicy"
	// k8sClientIndexAIServiceBackendToTargetingQuotaPolicy is the index name that maps from an AIServiceBackend
	// to the QuotaPolicy whose targetRefs contains the AIServiceBackend.
	k8sClientIndexAIServiceBackendToTargetingQuotaPolicy = "AIServiceBackendToTargetingQuotaPolicy"
	// k8sClientIndexAIServiceBackendToTargetingGuardrailPolicy is the index name that maps from an AIServiceBackend
	// to the GuardrailPolicy whose targetRefs contains the AIServiceBackend.
	k8sClientIndexAIServiceBackendToTargetingGuardrailPolicy = "AIServiceBackendToTargetingGuardrailPolicy"
	// k8sClientIndexSecretToReferencingGuardrailPolicy maps a Secret to GuardrailPolicies using it.
	k8sClientIndexSecretToReferencingGuardrailPolicy = "SecretToReferencingGuardrailPolicy"
	// k8sClientIndexQuotaPolicyTargetNamespace maps a target namespace to
	// QuotaPolicies that contain a targetRef resolved to that namespace.
	k8sClientIndexQuotaPolicyTargetNamespace = "QuotaPolicyTargetNamespace"
	// k8sClientIndexGatewayToGatewayConfig maps from a GatewayConfig name to Gateways referencing it.
	k8sClientIndexGatewayToGatewayConfig = "GatewayToGatewayConfig"

	// k8sClientIndexReferenceGrantToTargetKind is the index name that maps from namespace/kind to ReferenceGrants, enabling efficient lookup of grants
	// allowing access to specific resource types in specific namespaces.
	k8sClientIndexReferenceGrantToTargetKind = "ReferenceGrantToTargetKind"

	// Indexes for MCP Gateway
	//
	// k8sClientIndexMCPRouteToAttachedGateway is the index name that maps from a Gateway to the
	// MCPRoute that attaches to it.
	k8sClientIndexMCPRouteToAttachedGateway = "GWAPIGatewayToReferencingMCPRoute"

	// Indexes for MCPRoute
	//
	// k8sClientIndexMCPRouteToOwnedHTTPRoute is the index name that maps from an MCPRoute to the
	// HTTPRoutes it owns, enabling efficient lookup of child HTTPRoutes for orphan cleanup.
	k8sClientIndexMCPRouteToOwnedHTTPRoute = "MCPRouteToOwnedHTTPRoute"
	// k8sClientIndexAIGatewayRouteToBackendPriority is the index name that maps from a backendRef priority
	// value to the AIGatewayRoutes whose rules have a backendRef with that priority. It is used to decide
	// whether a shared backendPriority HTTPRouteFilter is still in use in a namespace.
	k8sClientIndexAIGatewayRouteToBackendPriority = "AIGatewayRouteToBackendPriority"
	// k8sClientIndexEnvoyGatewayBackendToReferencingAIServiceBackend is the index name that maps from an
	// Envoy Gateway Backend to the AIServiceBackends that reference it.
	k8sClientIndexEnvoyGatewayBackendToReferencingAIServiceBackend = "EnvoyGatewayBackendToReferencingAIServiceBackend"
)

// ApplyIndexing applies indexing to the given indexer. This is exported for testing purposes.
func ApplyIndexing(ctx context.Context, indexer func(ctx context.Context, obj client.Object, field string, extractValue client.IndexerFunc) error) error {
	err := indexer(ctx, &aigv1b1.AIGatewayRoute{},
		k8sClientIndexBackendToReferencingAIGatewayRoute, aiGatewayRouteIndexFunc)
	if err != nil {
		return fmt.Errorf("failed to create index from Backends to AIGatewayRoute: %w", err)
	}
	err = indexer(ctx, &aigv1b1.AIGatewayRoute{},
		k8sClientIndexAIGatewayRouteToAttachedGateway, aiGatewayRouteToAttachedGatewayIndexFunc)
	if err != nil {
		return fmt.Errorf("failed to create index from Gateway to AIGatewayRoute: %w", err)
	}
	err = indexer(ctx, &aigv1b1.AIGatewayRoute{},
		k8sClientIndexAIGatewayRouteToBackendPriority, aiGatewayRouteToBackendPriorityIndexFunc)
	if err != nil {
		return fmt.Errorf("failed to create index from backend priority to AIGatewayRoute: %w", err)
	}
	err = indexer(ctx, &aigv1b1.AIServiceBackend{},
		k8sClientIndexEnvoyGatewayBackendToReferencingAIServiceBackend, aiServiceBackendToEnvoyGatewayBackendIndexFunc)
	if err != nil {
		return fmt.Errorf("failed to create index from Envoy Gateway Backend to AIServiceBackend: %w", err)
	}
	err = indexer(ctx, &aigv1b1.BackendSecurityPolicy{},
		k8sClientIndexSecretToReferencingBackendSecurityPolicy, backendSecurityPolicyIndexFunc)
	if err != nil {
		return fmt.Errorf("failed to create index from Secret to BackendSecurityPolicy: %w", err)
	}
	err = indexer(ctx, &aigv1b1.BackendSecurityPolicy{},
		k8sClientIndexAIServiceBackendToTargetingBackendSecurityPolicy, backendSecurityPolicyTargetRefsIndexFunc)
	if err != nil {
		return fmt.Errorf("failed to index field for BackendSecurityPolicy targetRefs: %w", err)
	}

	err = indexer(ctx, &aigv1a1.QuotaPolicy{},
		k8sClientIndexAIServiceBackendToTargetingQuotaPolicy, quotaPolicyTargetRefsIndexFunc)
	if err != nil {
		return fmt.Errorf("failed to index field for QuotaPolicy targetRefs: %w", err)
	}
	err = indexer(ctx, &aigv1a1.QuotaPolicy{},
		k8sClientIndexQuotaPolicyTargetNamespace, quotaPolicyTargetNamespaceIndexFunc)
	if err != nil {
		return fmt.Errorf("failed to index QuotaPolicy target namespaces: %w", err)
	}

	err = indexer(ctx, &aigv1b1.GuardrailPolicy{},
		k8sClientIndexAIServiceBackendToTargetingGuardrailPolicy, guardrailPolicyTargetRefsIndexFunc)
	if err != nil {
		return fmt.Errorf("failed to index field for GuardrailPolicy targetRefs: %w", err)
	}
	err = indexer(ctx, &aigv1b1.GuardrailPolicy{},
		k8sClientIndexSecretToReferencingGuardrailPolicy, guardrailPolicySecretRefsIndexFunc)
	if err != nil {
		return fmt.Errorf("failed to index field for GuardrailPolicy secretRefs: %w", err)
	}

	err = indexer(ctx, &gwapiv1.Gateway{},
		k8sClientIndexGatewayToGatewayConfig, gatewayToGatewayConfigIndexFunc)
	if err != nil {
		return fmt.Errorf("failed to create index from GatewayConfig to Gateway: %w", err)
	}

	err = indexer(ctx, &gwapiv1b1.ReferenceGrant{},
		k8sClientIndexReferenceGrantToTargetKind, referenceGrantToTargetKindIndexFunc)
	if err != nil {
		return fmt.Errorf("failed to create index from target kind to ReferenceGrant: %w", err)
	}

	err = indexer(ctx, &aigv1b1.MCPRoute{},
		k8sClientIndexMCPRouteToAttachedGateway, mcpRouteToAttachedGatewayIndexFunc)
	if err != nil {
		return fmt.Errorf("failed to create index from Gateway to MCPRoute: %w", err)
	}
	err = indexer(ctx, &aigv1b1.MCPRoute{},
		k8sClientIndexSecretToReferencingMCPRoute, mcpRouteToReferencedSecret)
	if err != nil {
		return fmt.Errorf("failed to create index from Gateway to MCPRoute: %w", err)
	}
	err = indexer(ctx, &gwapiv1.HTTPRoute{},
		k8sClientIndexMCPRouteToOwnedHTTPRoute, httpRouteToOwnerMCPRouteIndexFunc)
	if err != nil {
		return fmt.Errorf("failed to create index from MCPRoute to owned HTTPRoutes: %w", err)
	}
	return nil
}

func mcpRouteToAttachedGatewayIndexFunc(o client.Object) []string {
	mcpRoute := o.(*aigv1b1.MCPRoute)
	var ret []string
	for _, ref := range mcpRoute.Spec.ParentRefs {
		// Use the namespace from parentRef if specified, otherwise use the route's namespace.
		namespace := mcpRoute.Namespace
		if ref.Namespace != nil && *ref.Namespace != "" {
			namespace = string(*ref.Namespace)
		}
		ret = append(ret, namespacedNameIndexKey(string(ref.Name), namespace))
	}
	return ret
}

func mcpRouteToReferencedSecret(o client.Object) []string {
	mcpRoute := o.(*aigv1b1.MCPRoute)
	var ret []string
	for _, ref := range mcpRoute.Spec.BackendRefs {
		if ref.SecurityPolicy == nil || ref.SecurityPolicy.APIKey == nil || ref.SecurityPolicy.APIKey.SecretRef == nil {
			continue
		}
		apiKeyRef := ref.SecurityPolicy.APIKey.SecretRef
		// Use the namespace from parentRef if specified, otherwise use the route's namespace.
		namespace := mcpRoute.Namespace
		if apiKeyRef.Namespace != nil && *apiKeyRef.Namespace != "" {
			namespace = string(*apiKeyRef.Namespace)
		}
		ret = append(ret, namespacedNameIndexKey(string(apiKeyRef.Name), namespace))
	}
	return ret
}

func httpRouteToOwnerMCPRouteIndexFunc(o client.Object) []string {
	owner := metav1.GetControllerOf(o)
	if owner == nil || owner.Kind != "MCPRoute" {
		return nil
	}
	return []string{namespacedNameIndexKey(owner.Name, o.GetNamespace())}
}

func gatewayToGatewayConfigIndexFunc(o client.Object) []string {
	gateway := o.(*gwapiv1.Gateway)

	configName, ok := gateway.Annotations[GatewayConfigAnnotationKey]
	if !ok || configName == "" {
		return nil
	}
	return []string{configName}
}

func aiGatewayRouteToAttachedGatewayIndexFunc(o client.Object) []string {
	aiGatewayRoute := o.(*aigv1b1.AIGatewayRoute)
	var ret []string
	for _, ref := range aiGatewayRoute.Spec.ParentRefs {
		// Use the namespace from parentRef if specified, otherwise use the route's namespace.
		namespace := aiGatewayRoute.Namespace
		if ref.Namespace != nil && *ref.Namespace != "" {
			namespace = string(*ref.Namespace)
		}
		ret = append(ret, namespacedNameIndexKey(string(ref.Name), namespace))
	}
	return ret
}

// namespacedNameIndexKey returns the "name.namespace" key used by the controller's field indexes.
// Both the index producers (the IndexFunc implementations) and the consumers (List calls with
// MatchingFields) must build the key identically, so they all go through this helper.
func namespacedNameIndexKey(name, namespace string) string {
	return fmt.Sprintf("%s.%s", name, namespace)
}

// NamespacedNameKey returns the "namespace/name" key used for namespaced
// resource identities.
func NamespacedNameKey(namespace, name string) string {
	return fmt.Sprintf("%s/%s", namespace, name)
}

func aiGatewayRouteIndexFunc(o client.Object) []string {
	aiGatewayRoute := o.(*aigv1b1.AIGatewayRoute)
	var ret []string
	for _, rule := range aiGatewayRoute.Spec.Rules {
		for _, backend := range rule.BackendRefs {
			// Use the namespace from the backend reference, or default to the route's namespace
			backendNamespace := backend.GetNamespace(aiGatewayRoute.Namespace)
			key := namespacedNameIndexKey(backend.Name, backendNamespace)
			ret = append(ret, key)
		}
	}
	return ret
}

// aiGatewayRouteToBackendPriorityIndexFunc returns the distinct priorities whose backendPriority
// HTTPRouteFilter the AIGatewayRoute may reference, so that the filter is not garbage collected while it is
// in use. InferencePool backendRefs are skipped since their priority is ignored.
func aiGatewayRouteToBackendPriorityIndexFunc(o client.Object) []string {
	aiGatewayRoute := o.(*aigv1b1.AIGatewayRoute)
	priorities := sets.New[string]()
	for _, rule := range aiGatewayRoute.Spec.Rules {
		var backendRefs int
		for i := range rule.BackendRefs {
			br := &rule.BackendRefs[i]
			if br.IsInferencePool() {
				continue
			}
			backendRefs++
			if p := ptr.Deref(br.Priority, 0); p != 0 {
				priorities.Insert(strconv.FormatUint(uint64(p), 10))
			}
		}
		// The controller also attaches the priority 0 filter, without any priority set, to a rule whose
		// backendRefs reference the same backend twice or a backend targeted by a QuotaPolicy, to keep it
		// out of MergeBackends (see keepRuleOutOfMergeBackends). Whether they do depends on the
		// AIServiceBackends and QuotaPolicies, which an index function cannot read, and an index is only
		// recomputed when the AIGatewayRoute changes, so it could not follow a change to them either. So 0
		// is kept for every rule with more than one backendRef. At worst an unused priority 0 filter stays
		// in the namespace, which no HTTPRoute references and so changes nothing.
		if backendRefs > 1 {
			priorities.Insert("0")
		}
	}
	return sets.List(priorities)
}

// aiServiceBackendToEnvoyGatewayBackendIndexFunc returns the Envoy Gateway Backend the AIServiceBackend
// references.
func aiServiceBackendToEnvoyGatewayBackendIndexFunc(o client.Object) []string {
	aiServiceBackend := o.(*aigv1b1.AIServiceBackend)
	ref := &aiServiceBackend.Spec.BackendRef
	if !isEnvoyGatewayBackendRef(ref) {
		return nil
	}
	namespace := string(ptr.Deref(ref.Namespace, gwapiv1.Namespace(aiServiceBackend.Namespace)))
	return []string{namespacedNameIndexKey(string(ref.Name), namespace)}
}

func backendSecurityPolicyIndexFunc(o client.Object) []string {
	backendSecurityPolicy := o.(*aigv1b1.BackendSecurityPolicy)
	var key string
	if name, namespace, ok := backendSecurityPolicySecretRef(backendSecurityPolicy); ok {
		key = namespacedNameIndexKey(name, namespace)
	} else {
		switch backendSecurityPolicy.Spec.Type {
		case aigv1b1.BackendSecurityPolicyTypeAWSCredentials:
			if backendSecurityPolicy.Spec.AWSCredentials.OIDCExchangeToken != nil {
				key = backendSecurityPolicyKey(backendSecurityPolicy.Namespace, backendSecurityPolicy.Name)
			}
		case aigv1b1.BackendSecurityPolicyTypeAzureCredentials:
			if backendSecurityPolicy.Spec.AzureCredentials.OIDCExchangeToken != nil {
				key = backendSecurityPolicyKey(backendSecurityPolicy.Namespace, backendSecurityPolicy.Name)
			}
		}
	}
	return []string{key}
}

// backendSecurityPolicySecretRef returns the name and namespace of the Secret directly referenced by a
// BackendSecurityPolicy's static credential fields, and whether one is set. OIDC-based credential types
// don't have a fixed target Secret here (see backendSecurityPolicyIndexFunc, which keys those by the
// BackendSecurityPolicy itself instead) and are excluded.
func backendSecurityPolicySecretRef(bsp *aigv1b1.BackendSecurityPolicy) (name, namespace string, ok bool) {
	var secretRef *gwapiv1.SecretObjectReference
	switch bsp.Spec.Type {
	case aigv1b1.BackendSecurityPolicyTypeAPIKey:
		secretRef = bsp.Spec.APIKey.SecretRef
	case aigv1b1.BackendSecurityPolicyTypeAWSCredentials:
		if bsp.Spec.AWSCredentials.CredentialsFile != nil {
			secretRef = bsp.Spec.AWSCredentials.CredentialsFile.SecretRef
		}
	case aigv1b1.BackendSecurityPolicyTypeGCPCredentials:
		if bsp.Spec.GCPCredentials.CredentialsFile != nil {
			secretRef = bsp.Spec.GCPCredentials.CredentialsFile.SecretRef
		}
	case aigv1b1.BackendSecurityPolicyTypeAzureAPIKey:
		secretRef = bsp.Spec.AzureAPIKey.SecretRef
	case aigv1b1.BackendSecurityPolicyTypeAnthropicAPIKey:
		secretRef = bsp.Spec.AnthropicAPIKey.SecretRef
	case aigv1b1.BackendSecurityPolicyTypeAzureCredentials:
		if bsp.Spec.AzureCredentials.ClientSecretRef != nil {
			secretRef = bsp.Spec.AzureCredentials.ClientSecretRef
		}
	}
	if secretRef == nil {
		return "", "", false
	}
	namespace = bsp.Namespace
	if secretRef.Namespace != nil {
		namespace = string(*secretRef.Namespace)
	}
	return string(secretRef.Name), namespace, true
}

func backendSecurityPolicyTargetRefsIndexFunc(o client.Object) []string {
	backendSecurityPolicy := o.(*aigv1b1.BackendSecurityPolicy)
	var ret []string
	for _, targetRef := range backendSecurityPolicy.Spec.TargetRefs {
		ret = append(ret, namespacedNameIndexKey(string(targetRef.Name), backendSecurityPolicy.Namespace))
	}
	return ret
}

func quotaPolicyTargetRefsIndexFunc(o client.Object) []string {
	quotaPolicy := o.(*aigv1a1.QuotaPolicy)
	var ret []string
	for _, targetRef := range quotaPolicy.Spec.TargetRefs {
		ret = append(ret, namespacedNameIndexKey(string(targetRef.Name), TargetNamespace(targetRef, quotaPolicy.Namespace)))
	}
	return ret
}

func guardrailPolicyTargetRefsIndexFunc(o client.Object) []string {
	guardrailPolicy := o.(*aigv1b1.GuardrailPolicy)
	var ret []string
	for _, targetRef := range guardrailPolicy.Spec.TargetRefs {
		ret = append(ret, fmt.Sprintf("%s.%s", targetRef.Name, guardrailPolicy.Namespace))
	}
	return ret
}

func guardrailPolicySecretRefsIndexFunc(o client.Object) []string {
	policy := o.(*aigv1b1.GuardrailPolicy)
	var keys []string
	for i := range policy.Spec.Rules {
		provider := &policy.Spec.Rules[i].Provider
		var ref *gwapiv1.SecretObjectReference
		switch provider.Type {
		case aigv1b1.GuardrailProviderTypePresidio:
			if provider.Presidio != nil {
				ref = provider.Presidio.APIKeySecretRef
			}
		case aigv1b1.GuardrailProviderTypeBedrockGuardrails:
			if provider.Bedrock != nil {
				ref = provider.Bedrock.CredentialsSecretRef
			}
		case aigv1b1.GuardrailProviderTypeAzureContentSafety:
			if provider.AzureContentSafety != nil {
				ref = provider.AzureContentSafety.APIKeySecretRef
			}
		case aigv1b1.GuardrailProviderTypeHTTP:
			if provider.HTTP != nil {
				ref = provider.HTTP.APIKeySecretRef
			}
		case aigv1b1.GuardrailProviderTypeModelArmor:
			if provider.ModelArmor != nil {
				ref = provider.ModelArmor.CredentialsSecretRef
			}
		}
		if ref != nil {
			namespace := policy.Namespace
			if ref.Namespace != nil {
				namespace = string(*ref.Namespace)
			}
			keys = append(keys, fmt.Sprintf("%s.%s", ref.Name, namespace))
		}
	}
	return keys
}

func quotaPolicyTargetNamespaceIndexFunc(o client.Object) []string {
	quotaPolicy := o.(*aigv1a1.QuotaPolicy)
	namespaces := make([]string, 0, len(quotaPolicy.Spec.TargetRefs))
	seen := make(map[string]struct{}, len(quotaPolicy.Spec.TargetRefs))
	for _, targetRef := range quotaPolicy.Spec.TargetRefs {
		namespace := TargetNamespace(targetRef, quotaPolicy.Namespace)
		if _, ok := seen[namespace]; ok {
			continue
		}
		seen[namespace] = struct{}{}
		namespaces = append(namespaces, namespace)
	}
	return namespaces
}

func getReferenceGrantIndexKey(namespace, kind string) string {
	return fmt.Sprintf("%s.%s", namespace, kind)
}

func referenceGrantToTargetKindIndexFunc(o client.Object) []string {
	referenceGrant := o.(*gwapiv1b1.ReferenceGrant)
	var keys []string
	for _, to := range referenceGrant.Spec.To {
		key := getReferenceGrantIndexKey(referenceGrant.Namespace, string(to.Kind))
		keys = append(keys, key)
	}
	return keys
}

// newConditions creates a new condition with the given type and message, observed at the given
// generation of the object.
//
// Currently, we only set one condition at a time either "Accepted" or "NotAccepted".
// In the future, if we can have multiple conditions like multiple errors, we can make changes here.
func newConditions(generation int64, conditionType, message string) []metav1.Condition {
	condition := metav1.Condition{Message: message, LastTransitionTime: metav1.Now(), ObservedGeneration: generation}
	// Note: we use the fixed reason for now since the message is enough to describe the error and
	// reason doesn't fit the entire message.
	switch conditionType {
	case aigv1b1.ConditionTypeAccepted:
		condition.Type = aigv1b1.ConditionTypeAccepted
		condition.Status = metav1.ConditionTrue
		condition.Reason = "ReconciliationSucceeded"
	case aigv1b1.ConditionTypeNotAccepted:
		condition.Type = aigv1b1.ConditionTypeNotAccepted
		condition.Status = metav1.ConditionFalse
		condition.Reason = "ReconciliationFailed"
	}
	return []metav1.Condition{condition}
}

// aiGatewayControllerFinalizer is the name of the finalizer added to various AI Gateway resources.
const aiGatewayControllerFinalizer = "aigateway.envoyproxy.io/finalizer"

// handleFinalizer checks if the object has a deletion timestamp. If it does, it removes the finalizer and
// calls the onDeletionFn if provided. Otherwise, it adds the finalizer to the object and updates it
// so that the finalizer is persisted.
//
// onDeletionFn can be nil, in which case it will not be called. The function can return an error but should not
// be a recoverable error. For example, onDeletionFn only propagates the deletion of the object to other resources.
// See the call sites of this function for examples.
//
// The returned error is non-nil only when removing the finalizer fails. Callers must return it from Reconcile so that
// the removal is retried: the object stays Terminating until it is reconciled again.
func handleFinalizer[objType client.Object](
	ctx context.Context, c client.Client,
	logger logr.Logger,
	o objType,
	onDeletionFn func(ctx context.Context, o objType) error,
) (onDelete bool, err error) {
	if o.GetDeletionTimestamp().IsZero() {
		if !ctrlutil.ContainsFinalizer(o, aiGatewayControllerFinalizer) {
			base := o.DeepCopyObject().(objType)
			ctrlutil.AddFinalizer(o, aiGatewayControllerFinalizer)
			if err := c.Patch(ctx, o, client.MergeFrom(base)); err != nil {
				return false, fmt.Errorf("failed to add finalizer to %s/%s: %w", o.GetNamespace(), o.GetName(), err)
			}
		}
		return false, nil
	}
	if ctrlutil.ContainsFinalizer(o, aiGatewayControllerFinalizer) {
		base := o.DeepCopyObject().(objType)
		ctrlutil.RemoveFinalizer(o, aiGatewayControllerFinalizer)
		if onDeletionFn != nil {
			if err := onDeletionFn(ctx, o); err != nil {
				// onDeletionFn can return an error, but it should not be a recoverable error.
				logger.Error(err, "Failed to handle finalizer deletion",
					"namespace", o.GetNamespace(), "name", o.GetName())
			}
		}
		if err := c.Patch(ctx, o, client.MergeFrom(base)); err != nil {
			return true, fmt.Errorf("failed to remove finalizer from %s/%s: %w", o.GetNamespace(), o.GetName(), err)
		}
	}
	return true, nil
}

// isKubernetes133OrLater returns true if the Kubernetes version is 1.33 or later.
func isKubernetes133OrLater(versionInfo *version.Info, logger logr.Logger) bool {
	major, minor := versionInfo.Major, versionInfo.Minor
	majorInt, err := strconv.Atoi(major)
	if err != nil {
		logger.Error(err, "failed to parse major version", "major", major)
		return false
	}
	minorInt, err := strconv.Atoi(minor)
	if err != nil {
		logger.Error(err, "failed to parse minor version", "minor", minor)
		return false
	}
	return majorInt >= 1 && minorInt >= 33
}
