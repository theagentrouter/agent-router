---
id: api_references
title: API Reference
toc_min_heading_level: 2
toc_max_heading_level: 4
---

## Versions
* [aigateway.envoyproxy.io/v1alpha1](#aigatewayenvoyproxyiov1alpha1)
* [aigateway.envoyproxy.io/v1beta1](#aigatewayenvoyproxyiov1beta1)


## aigateway.envoyproxy.io/v1alpha1

Package v1alpha1 contains API schema definitions for the aigateway.envoyproxy.io
API group.


## Resource Kinds

### Available Kinds
- [AIGatewayRoute](#github-com-envoyproxy-ai-gateway-api-v1alpha1-aigatewayroute)
- [AIGatewayRouteList](#github-com-envoyproxy-ai-gateway-api-v1alpha1-aigatewayroutelist)
- [AIServiceBackend](#github-com-envoyproxy-ai-gateway-api-v1alpha1-aiservicebackend)
- [AIServiceBackendList](#github-com-envoyproxy-ai-gateway-api-v1alpha1-aiservicebackendlist)
- [BackendSecurityPolicy](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicy)
- [BackendSecurityPolicyList](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicylist)
- [GatewayConfig](#github-com-envoyproxy-ai-gateway-api-v1alpha1-gatewayconfig)
- [GatewayConfigList](#github-com-envoyproxy-ai-gateway-api-v1alpha1-gatewayconfiglist)
- [MCPRoute](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcproute)
- [MCPRouteList](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcproutelist)
- [QuotaPolicy](#github-com-envoyproxy-ai-gateway-api-v1alpha1-quotapolicy)
- [QuotaPolicyList](#github-com-envoyproxy-ai-gateway-api-v1alpha1-quotapolicylist)

### Kind Definitions
#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-aigatewayroute">AIGatewayRoute</a>



**Appears in:**
- [AIGatewayRouteList](#github-com-envoyproxy-ai-gateway-api-v1alpha1-aigatewayroutelist)

AIGatewayRoute combines multiple AIServiceBackends and attaching them to Gateway(s) resources.

This serves as a way to define a "unified" AI API for a Gateway which allows downstream
clients to use a single schema API to interact with multiple AI backends.

Envoy AI Gateway will generate the following k8s resources corresponding to the AIGatewayRoute:

  - HTTPRoute of the Gateway API as a top-level resource to bind all backends.
    The name of the HTTPRoute is the same as the AIGatewayRoute.
  - HTTPRouteFilter of the Envoy Gateway API per namespace for automatic hostname rewrite.
    The name of the HTTPRouteFilter is `ai-eg-host-rewrite-${AIGatewayRoute.Name}`.

All of these resources are created in the same namespace as the AIGatewayRoute. Note that this is the implementation
detail subject to change. If you want to customize the default behavior of the Envoy AI Gateway, you can use these
resources as a reference and create your own resources. Alternatively, you can use EnvoyPatchPolicy API of the Envoy
Gateway to patch the generated resources. For example, you can configure the retry fallback behavior by attaching
BackendTrafficPolicy API of Envoy Gateway to the generated HTTPRoute.

##### Fields

<ApiField
  name="apiVersion"
  type="String"
  required="true"
  description="We are on version <code>aigateway.envoyproxy.io/v1alpha1</code> of the API."
/>

<ApiField
  name="kind"
  type="String"
  required="true"
  description="This is a <code>AIGatewayRoute</code> resource"
/>

<ApiField
  name="metadata"
  type="[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.29/#objectmeta-v1-meta)"
  required="true"
  description="Refer to Kubernetes API documentation for fields of `metadata`."
/><ApiField
  name="spec"
  type="[AIGatewayRouteSpec](#github-com-envoyproxy-ai-gateway-api-v1alpha1-aigatewayroutespec)"
  required="true"
  description="Spec defines the details of the AIGatewayRoute."
/><ApiField
  name="status"
  type="[AIGatewayRouteStatus](#github-com-envoyproxy-ai-gateway-api-v1alpha1-aigatewayroutestatus)"
  required="true"
  description="Status defines the status details of the AIGatewayRoute."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-aigatewayroutelist">AIGatewayRouteList</a>




AIGatewayRouteList contains a list of AIGatewayRoute.

##### Fields

<ApiField
  name="apiVersion"
  type="String"
  required="true"
  description="We are on version <code>aigateway.envoyproxy.io/v1alpha1</code> of the API."
/>

<ApiField
  name="kind"
  type="String"
  required="true"
  description="This is a <code>AIGatewayRouteList</code> resource"
/>

<ApiField
  name="metadata"
  type="[ListMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.29/#listmeta-v1-meta)"
  required="true"
  description="Refer to Kubernetes API documentation for fields of `metadata`."
/><ApiField
  name="items"
  type="[AIGatewayRoute](#github-com-envoyproxy-ai-gateway-api-v1alpha1-aigatewayroute) array"
  required="true"
  description=""
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-aiservicebackend">AIServiceBackend</a>



**Appears in:**
- [AIServiceBackendList](#github-com-envoyproxy-ai-gateway-api-v1alpha1-aiservicebackendlist)

AIServiceBackend is a resource that represents a single backend for AIGatewayRoute.
A backend is a service that handles traffic with a concrete API specification.

A AIServiceBackend is "attached" to a Backend which is either a k8s Service or a Backend resource of the Envoy Gateway.

When a backend with an attached AIServiceBackend is used as a routing target in the AIGatewayRoute (more precisely, the
HTTPRouteSpec defined in the AIGatewayRoute), the ai-gateway will generate the necessary configuration to do
the backend specific logic in the final HTTPRoute.

##### Fields

<ApiField
  name="apiVersion"
  type="String"
  required="true"
  description="We are on version <code>aigateway.envoyproxy.io/v1alpha1</code> of the API."
/>

<ApiField
  name="kind"
  type="String"
  required="true"
  description="This is a <code>AIServiceBackend</code> resource"
/>

<ApiField
  name="metadata"
  type="[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.29/#objectmeta-v1-meta)"
  required="true"
  description="Refer to Kubernetes API documentation for fields of `metadata`."
/><ApiField
  name="spec"
  type="[AIServiceBackendSpec](#github-com-envoyproxy-ai-gateway-api-v1alpha1-aiservicebackendspec)"
  required="true"
  description="Spec defines the details of AIServiceBackend."
/><ApiField
  name="status"
  type="[AIServiceBackendStatus](#github-com-envoyproxy-ai-gateway-api-v1alpha1-aiservicebackendstatus)"
  required="true"
  description="Status defines the status details of the AIServiceBackend."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-aiservicebackendlist">AIServiceBackendList</a>




AIServiceBackendList contains a list of AIServiceBackends.

##### Fields

<ApiField
  name="apiVersion"
  type="String"
  required="true"
  description="We are on version <code>aigateway.envoyproxy.io/v1alpha1</code> of the API."
/>

<ApiField
  name="kind"
  type="String"
  required="true"
  description="This is a <code>AIServiceBackendList</code> resource"
/>

<ApiField
  name="metadata"
  type="[ListMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.29/#listmeta-v1-meta)"
  required="true"
  description="Refer to Kubernetes API documentation for fields of `metadata`."
/><ApiField
  name="items"
  type="[AIServiceBackend](#github-com-envoyproxy-ai-gateway-api-v1alpha1-aiservicebackend) array"
  required="true"
  description=""
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicy">BackendSecurityPolicy</a>



**Appears in:**
- [BackendSecurityPolicyList](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicylist)

BackendSecurityPolicy specifies configuration for authentication and authorization rules on the traffic
exiting the gateway to the backend.

##### Fields

<ApiField
  name="apiVersion"
  type="String"
  required="true"
  description="We are on version <code>aigateway.envoyproxy.io/v1alpha1</code> of the API."
/>

<ApiField
  name="kind"
  type="String"
  required="true"
  description="This is a <code>BackendSecurityPolicy</code> resource"
/>

<ApiField
  name="metadata"
  type="[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.29/#objectmeta-v1-meta)"
  required="true"
  description="Refer to Kubernetes API documentation for fields of `metadata`."
/><ApiField
  name="spec"
  type="[BackendSecurityPolicySpec](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicyspec)"
  required="true"
  description=""
/><ApiField
  name="status"
  type="[BackendSecurityPolicyStatus](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicystatus)"
  required="true"
  description="Status defines the status details of the BackendSecurityPolicy."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicylist">BackendSecurityPolicyList</a>




BackendSecurityPolicyList contains a list of BackendSecurityPolicy

##### Fields

<ApiField
  name="apiVersion"
  type="String"
  required="true"
  description="We are on version <code>aigateway.envoyproxy.io/v1alpha1</code> of the API."
/>

<ApiField
  name="kind"
  type="String"
  required="true"
  description="This is a <code>BackendSecurityPolicyList</code> resource"
/>

<ApiField
  name="metadata"
  type="[ListMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.29/#listmeta-v1-meta)"
  required="true"
  description="Refer to Kubernetes API documentation for fields of `metadata`."
/><ApiField
  name="items"
  type="[BackendSecurityPolicy](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicy) array"
  required="true"
  description=""
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-gatewayconfig">GatewayConfig</a>



**Appears in:**
- [GatewayConfigList](#github-com-envoyproxy-ai-gateway-api-v1alpha1-gatewayconfiglist)

GatewayConfig provides configuration for the AI Gateway external processor
container that is deployed alongside the Gateway.

A GatewayConfig is referenced by a Gateway via the annotation
"aigateway.envoyproxy.io/gateway-config". The GatewayConfig must be in the
same namespace as the Gateway that references it.

This allows gateway-level configuration of the external processor, including
environment variables (e.g., for tracing configuration) and resource requirements.

Multiple Gateways can reference the same GatewayConfig to share configuration.

Environment Variable Precedence:
When merging environment variables, the following precedence applies (highest to lowest):
 1. GatewayConfig.Spec.ExtProc.Kubernetes.Env (this resource)
 2. Global controller flags (extProcExtraEnvVars)

If the same environment variable name exists in both sources, the GatewayConfig
value takes precedence.

##### Fields

<ApiField
  name="apiVersion"
  type="String"
  required="true"
  description="We are on version <code>aigateway.envoyproxy.io/v1alpha1</code> of the API."
/>

<ApiField
  name="kind"
  type="String"
  required="true"
  description="This is a <code>GatewayConfig</code> resource"
/>

<ApiField
  name="metadata"
  type="[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.29/#objectmeta-v1-meta)"
  required="true"
  description="Refer to Kubernetes API documentation for fields of `metadata`."
/><ApiField
  name="spec"
  type="[GatewayConfigSpec](#github-com-envoyproxy-ai-gateway-api-v1alpha1-gatewayconfigspec)"
  required="true"
  description="Spec defines the configuration for the external processor."
/><ApiField
  name="status"
  type="[GatewayConfigStatus](#github-com-envoyproxy-ai-gateway-api-v1alpha1-gatewayconfigstatus)"
  required="true"
  description="Status defines the status of the GatewayConfig."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-gatewayconfiglist">GatewayConfigList</a>




GatewayConfigList contains a list of GatewayConfig.

##### Fields

<ApiField
  name="apiVersion"
  type="String"
  required="true"
  description="We are on version <code>aigateway.envoyproxy.io/v1alpha1</code> of the API."
/>

<ApiField
  name="kind"
  type="String"
  required="true"
  description="This is a <code>GatewayConfigList</code> resource"
/>

<ApiField
  name="metadata"
  type="[ListMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.29/#listmeta-v1-meta)"
  required="true"
  description="Refer to Kubernetes API documentation for fields of `metadata`."
/><ApiField
  name="items"
  type="[GatewayConfig](#github-com-envoyproxy-ai-gateway-api-v1alpha1-gatewayconfig) array"
  required="true"
  description=""
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-mcproute">MCPRoute</a>



**Appears in:**
- [MCPRouteList](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcproutelist)

MCPRoute defines how to route MCP requests to the backend MCP servers.

This serves as a way to define a "unified" AI API for a Gateway which allows downstream
clients to use a single schema API to interact with multiple MCP backends.

##### Fields

<ApiField
  name="apiVersion"
  type="String"
  required="true"
  description="We are on version <code>aigateway.envoyproxy.io/v1alpha1</code> of the API."
/>

<ApiField
  name="kind"
  type="String"
  required="true"
  description="This is a <code>MCPRoute</code> resource"
/>

<ApiField
  name="metadata"
  type="[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.29/#objectmeta-v1-meta)"
  required="true"
  description="Refer to Kubernetes API documentation for fields of `metadata`."
/><ApiField
  name="spec"
  type="[MCPRouteSpec](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcproutespec)"
  required="true"
  description="Spec defines the details of the MCPRoute."
/><ApiField
  name="status"
  type="[MCPRouteStatus](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcproutestatus)"
  required="true"
  description="Status defines the status details of the MCPRoute."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-mcproutelist">MCPRouteList</a>




MCPRouteList contains a list of MCPRoute.

##### Fields

<ApiField
  name="apiVersion"
  type="String"
  required="true"
  description="We are on version <code>aigateway.envoyproxy.io/v1alpha1</code> of the API."
/>

<ApiField
  name="kind"
  type="String"
  required="true"
  description="This is a <code>MCPRouteList</code> resource"
/>

<ApiField
  name="metadata"
  type="[ListMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.29/#listmeta-v1-meta)"
  required="true"
  description="Refer to Kubernetes API documentation for fields of `metadata`."
/><ApiField
  name="items"
  type="[MCPRoute](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcproute) array"
  required="true"
  description=""
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-quotapolicy">QuotaPolicy</a>



**Appears in:**
- [QuotaPolicyList](#github-com-envoyproxy-ai-gateway-api-v1alpha1-quotapolicylist)

QuotaPolicy specifies token quota configuration for inference services.
Generates rate limit configuration and tracks quota usage.
Reject requests with 429 once all related quota to that request has been exceeded.


##### Fields

<ApiField
  name="apiVersion"
  type="String"
  required="true"
  description="We are on version <code>aigateway.envoyproxy.io/v1alpha1</code> of the API."
/>

<ApiField
  name="kind"
  type="String"
  required="true"
  description="This is a <code>QuotaPolicy</code> resource"
/>

<ApiField
  name="metadata"
  type="[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.29/#objectmeta-v1-meta)"
  required="true"
  description="Refer to Kubernetes API documentation for fields of `metadata`."
/><ApiField
  name="spec"
  type="[QuotaPolicySpec](#github-com-envoyproxy-ai-gateway-api-v1alpha1-quotapolicyspec)"
  required="true"
  description=""
/><ApiField
  name="status"
  type="[QuotaPolicyStatus](#github-com-envoyproxy-ai-gateway-api-v1alpha1-quotapolicystatus)"
  required="true"
  description="Status defines the status details of the QuotaPolicy."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-quotapolicylist">QuotaPolicyList</a>




QuotaPolicyList contains a list of QuotaPolicy

##### Fields

<ApiField
  name="apiVersion"
  type="String"
  required="true"
  description="We are on version <code>aigateway.envoyproxy.io/v1alpha1</code> of the API."
/>

<ApiField
  name="kind"
  type="String"
  required="true"
  description="This is a <code>QuotaPolicyList</code> resource"
/>

<ApiField
  name="metadata"
  type="[ListMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.29/#listmeta-v1-meta)"
  required="true"
  description="Refer to Kubernetes API documentation for fields of `metadata`."
/><ApiField
  name="items"
  type="[QuotaPolicy](#github-com-envoyproxy-ai-gateway-api-v1alpha1-quotapolicy) array"
  required="true"
  description=""
/>


## Supporting Types

### Available Types
- [AIGatewayRouteRule](#github-com-envoyproxy-ai-gateway-api-v1alpha1-aigatewayrouterule)
- [AIGatewayRouteRuleBackendRef](#github-com-envoyproxy-ai-gateway-api-v1alpha1-aigatewayrouterulebackendref)
- [AIGatewayRouteRuleMatch](#github-com-envoyproxy-ai-gateway-api-v1alpha1-aigatewayrouterulematch)
- [AIGatewayRouteSpec](#github-com-envoyproxy-ai-gateway-api-v1alpha1-aigatewayroutespec)
- [AIGatewayRouteStatus](#github-com-envoyproxy-ai-gateway-api-v1alpha1-aigatewayroutestatus)
- [AIServiceBackendSpec](#github-com-envoyproxy-ai-gateway-api-v1alpha1-aiservicebackendspec)
- [AIServiceBackendStatus](#github-com-envoyproxy-ai-gateway-api-v1alpha1-aiservicebackendstatus)
- [APISchema](#github-com-envoyproxy-ai-gateway-api-v1alpha1-apischema)
- [AWSCredentialsFile](#github-com-envoyproxy-ai-gateway-api-v1alpha1-awscredentialsfile)
- [AWSOIDCExchangeToken](#github-com-envoyproxy-ai-gateway-api-v1alpha1-awsoidcexchangetoken)
- [AzureOIDCExchangeToken](#github-com-envoyproxy-ai-gateway-api-v1alpha1-azureoidcexchangetoken)
- [BackendSecurityPolicyAPIKey](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicyapikey)
- [BackendSecurityPolicyAWSCredentials](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicyawscredentials)
- [BackendSecurityPolicyAnthropicAPIKey](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicyanthropicapikey)
- [BackendSecurityPolicyAzureAPIKey](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicyazureapikey)
- [BackendSecurityPolicyAzureCredentials](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicyazurecredentials)
- [BackendSecurityPolicyGCPCredentials](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicygcpcredentials)
- [BackendSecurityPolicyOIDC](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicyoidc)
- [BackendSecurityPolicySpec](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicyspec)
- [BackendSecurityPolicyStatus](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicystatus)
- [BackendSecurityPolicyType](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicytype)
- [GCPCredentialsFile](#github-com-envoyproxy-ai-gateway-api-v1alpha1-gcpcredentialsfile)
- [GCPOIDCExchangeToken](#github-com-envoyproxy-ai-gateway-api-v1alpha1-gcpoidcexchangetoken)
- [GCPServiceAccountImpersonationConfig](#github-com-envoyproxy-ai-gateway-api-v1alpha1-gcpserviceaccountimpersonationconfig)
- [GCPWorkloadIdentityFederationConfig](#github-com-envoyproxy-ai-gateway-api-v1alpha1-gcpworkloadidentityfederationconfig)
- [GatewayConfigExtProc](#github-com-envoyproxy-ai-gateway-api-v1alpha1-gatewayconfigextproc)
- [GatewayConfigForwardProxy](#github-com-envoyproxy-ai-gateway-api-v1alpha1-gatewayconfigforwardproxy)
- [GatewayConfigSpec](#github-com-envoyproxy-ai-gateway-api-v1alpha1-gatewayconfigspec)
- [GatewayConfigStatus](#github-com-envoyproxy-ai-gateway-api-v1alpha1-gatewayconfigstatus)
- [HTTPBodyField](#github-com-envoyproxy-ai-gateway-api-v1alpha1-httpbodyfield)
- [HTTPBodyMutation](#github-com-envoyproxy-ai-gateway-api-v1alpha1-httpbodymutation)
- [HTTPHeaderMutation](#github-com-envoyproxy-ai-gateway-api-v1alpha1-httpheadermutation)
- [JWKS](#github-com-envoyproxy-ai-gateway-api-v1alpha1-jwks)
- [JWTSource](#github-com-envoyproxy-ai-gateway-api-v1alpha1-jwtsource)
- [LLMRequestCost](#github-com-envoyproxy-ai-gateway-api-v1alpha1-llmrequestcost)
- [LLMRequestCostType](#github-com-envoyproxy-ai-gateway-api-v1alpha1-llmrequestcosttype)
- [MCPAuthorizationSource](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcpauthorizationsource)
- [MCPAuthorizationTarget](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcpauthorizationtarget)
- [MCPBackendAPIKey](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcpbackendapikey)
- [MCPBackendSecurityPolicy](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcpbackendsecuritypolicy)
- [MCPBackendSelector](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcpbackendselector)
- [MCPBackendSelectorRule](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcpbackendselectorrule)
- [MCPHeaderForward](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcpheaderforward)
- [MCPRouteAuthorization](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcprouteauthorization)
- [MCPRouteAuthorizationRule](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcprouteauthorizationrule)
- [MCPRouteBackendRef](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcproutebackendref)
- [MCPRouteBackendTrafficPolicy](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcproutebackendtrafficpolicy)
- [MCPRouteOAuth](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcprouteoauth)
- [MCPRouteSecurityPolicy](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcproutesecuritypolicy)
- [MCPRouteSpec](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcproutespec)
- [MCPRouteStatus](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcproutestatus)
- [MCPToolFilter](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcptoolfilter)
- [PerModelQuota](#github-com-envoyproxy-ai-gateway-api-v1alpha1-permodelquota)
- [ProtectedResourceMetadata](#github-com-envoyproxy-ai-gateway-api-v1alpha1-protectedresourcemetadata)
- [QuotaBucketMode](#github-com-envoyproxy-ai-gateway-api-v1alpha1-quotabucketmode)
- [QuotaDefinition](#github-com-envoyproxy-ai-gateway-api-v1alpha1-quotadefinition)
- [QuotaLimitFromMetadata](#github-com-envoyproxy-ai-gateway-api-v1alpha1-quotalimitfrommetadata)
- [QuotaPolicySpec](#github-com-envoyproxy-ai-gateway-api-v1alpha1-quotapolicyspec)
- [QuotaPolicyStatus](#github-com-envoyproxy-ai-gateway-api-v1alpha1-quotapolicystatus)
- [QuotaRule](#github-com-envoyproxy-ai-gateway-api-v1alpha1-quotarule)
- [QuotaValue](#github-com-envoyproxy-ai-gateway-api-v1alpha1-quotavalue)
- [ServiceQuotaDefinition](#github-com-envoyproxy-ai-gateway-api-v1alpha1-servicequotadefinition)
- [ToolCall](#github-com-envoyproxy-ai-gateway-api-v1alpha1-toolcall)
- [VersionedAPISchema](#github-com-envoyproxy-ai-gateway-api-v1alpha1-versionedapischema)

### Type Definitions
#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-aigatewayrouterule">AIGatewayRouteRule</a>



**Appears in:**
- [AIGatewayRouteSpec](#github-com-envoyproxy-ai-gateway-api-v1alpha1-aigatewayroutespec)

AIGatewayRouteRule is a rule that defines the routing behavior of the AIGatewayRoute.

##### Fields



<ApiField
  name="name"
  type="[SectionName](#sigs-k8s-io-gateway-api-apis-v1-sectionname)"
  required="false"
  description="Name is the name of the route rule. This name must be unique within the route.<br />When specified, it is copied to the generated HTTPRoute rule name."
/><ApiField
  name="backendRefs"
  type="[AIGatewayRouteRuleBackendRef](#github-com-envoyproxy-ai-gateway-api-v1alpha1-aigatewayrouterulebackendref) array"
  required="false"
  description="BackendRefs is the list of backends that this rule will route the traffic to.<br />Each backend can have a weight that determines the traffic distribution.<br />The namespace of each backend defaults to the same namespace as the AIGatewayRoute when not specified.<br />Cross-namespace references are supported by specifying the namespace field.<br />When a namespace different than the AIGatewayRoute's namespace is specified,<br />a ReferenceGrant object is required in the referent namespace to allow that<br />namespace's owner to accept the reference.<br />BackendRefs can reference either AIServiceBackend resources (default) or InferencePool resources<br />from the Gateway API Inference Extension. When referencing InferencePool resources:<br />- Only one InferencePool backend is allowed per rule<br />- Cannot mix InferencePool with AIServiceBackend references in the same rule<br />- Fallback behavior is handled by the InferencePool's endpoint picker<br />For AIServiceBackend references, you can achieve fallback behavior by configuring multiple backends<br />combined with the BackendTrafficPolicy of Envoy Gateway.<br />Please refer to https://gateway.envoyproxy.io/docs/tasks/traffic/failover/ as well as<br />https://gateway.envoyproxy.io/docs/tasks/traffic/retry/."
/><ApiField
  name="matches"
  type="[AIGatewayRouteRuleMatch](#github-com-envoyproxy-ai-gateway-api-v1alpha1-aigatewayrouterulematch) array"
  required="false"
  description="Matches is the list of AIGatewayRouteMatch that this rule will match the traffic to.<br />This is a subset of the HTTPRouteMatch in the Gateway API. See for the details:<br />https://gateway-api.sigs.k8s.io/reference/spec/#gateway.networking.k8s.io%2fv1.HTTPRouteMatch"
/><ApiField
  name="timeouts"
  type="[HTTPRouteTimeouts](https://gateway-api.sigs.k8s.io/reference/spec/?h=httproutetimeouts#httproutetimeouts)"
  required="false"
  description="Timeouts defines the timeouts that can be configured for an HTTP request.<br />If this field is not set, or the timeout.requestTimeout is nil, Envoy AI Gateway defaults to<br />set 60s for the request timeout as opposed to 15s of the Envoy Gateway's default value.<br />For streaming responses (like chat completions with stream=true), consider setting<br />longer timeouts as the response may take time until the completion. Timeouts.Request<br />acts as the maximum total time the gateway will wait for the entire response,<br />including all streamed chunks."
/><ApiField
  name="streamIdleTimeout"
  type="[Duration](https://gateway-api.sigs.k8s.io/reference/spec/#gateway.networking.k8s.io/v1.Duration)"
  required="false"
  description="StreamIdleTimeout is the maximum time Envoy will wait without receiving any bytes from the upstream.<br />If the timer fires before the first response byte arrives, Envoy resets the upstream stream and a<br />retry policy can fall over to the next backend. If it fires mid-stream after<br />bytes have already arrived, the stream is cut and the client receives a 504.<br />The AI Gateway extension server sets route.retry_policy.per_try_idle_timeout to this value on<br />every xDS route generated from this rule before it is sent to the data plane.<br />Pair this field with Timeouts.Request, which acts as the overall deadline.<br />If this field is not set, no per-try idle timeout is applied."
/><ApiField
  name="modelsOwnedBy"
  type="string"
  required="false"
  defaultValue="Envoy AI Gateway"
  description="ModelsOwnedBy represents the owner of the running models serving by the backends,<br />which will be exported as the field of `OwnedBy` in openai-compatible API `/models`.<br />This is used only when this rule contains `x-ai-eg-model` in its header matching<br />where the header value will be recognized as a `model` in `/models` endpoint.<br />All the matched models will share the same owner.<br />Default to `Envoy AI Gateway` if not set."
/><ApiField
  name="modelsCreatedAt"
  type="[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.29/#time-v1-meta)"
  required="false"
  description="ModelsCreatedAt represents the creation timestamp of the running models serving by the backends,<br />which will be exported as the field of `Created` in openai-compatible API `/models`.<br />It follows the format of RFC 3339, for example `2024-05-21T10:00:00Z`.<br />This is used only when this rule contains `x-ai-eg-model` in its header matching<br />where the header value will be recognized as a `model` in `/models` endpoint.<br />All the matched models will share the same creation time.<br />Default to the creation timestamp of the AIGatewayRoute if not set."
/><ApiField
  name="excludeFromModelsEndpoint"
  type="boolean"
  required="false"
  description="ExcludeFromModelsEndpoint prevents models matched by this rule from being returned by the<br />OpenAI-compatible `/models` endpoint. Requests still match this rule and apply its<br />configured transformations, including model name overrides.<br />This is useful for internal or backwards-compatible aliases, as well as duplicate model<br />definitions with different schemas."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-aigatewayrouterulebackendref">AIGatewayRouteRuleBackendRef</a>



**Appears in:**
- [AIGatewayRouteRule](#github-com-envoyproxy-ai-gateway-api-v1alpha1-aigatewayrouterule)

AIGatewayRouteRuleBackendRef is a reference to a backend with a weight.
It can reference either an AIServiceBackend or an InferencePool resource.

##### Fields



<ApiField
  name="name"
  type="string"
  required="true"
  description="Name is the name of the backend resource.<br />When Group and Kind are not specified, this refers to an AIServiceBackend.<br />When Group and Kind are specified, this refers to the resource of the specified type."
/><ApiField
  name="namespace"
  type="[Namespace](https://gateway-api.sigs.k8s.io/reference/spec/?h=httproutetimeouts#namespace)"
  required="false"
  description="Namespace is the namespace of the backend resource.<br />When unspecified (or empty string), this refers to the local namespace of the AIGatewayRoute.<br />Note that when a namespace different than the local namespace is specified,<br />a ReferenceGrant object is required in the referent namespace to allow that<br />namespace's owner to accept the reference. See the ReferenceGrant<br />documentation for details."
/><ApiField
  name="group"
  type="string"
  required="false"
  description="Group is the group of the backend resource.<br />When not specified, defaults to aigateway.envoyproxy.io (AIServiceBackend).<br />Currently, only `inference.networking.k8s.io` is supported for InferencePool resources."
/><ApiField
  name="kind"
  type="string"
  required="false"
  description="Kind is the kind of the backend resource.<br />When not specified, defaults to AIServiceBackend.<br />Currently, only `InferencePool` is supported when Group is specified."
/><ApiField
  name="modelNameOverride"
  type="string"
  required="false"
  description="Name of the model in the backend. If provided this will override the name provided in the request.<br />This field is ignored when referencing InferencePool resources."
/><ApiField
  name="headerMutation"
  type="[HTTPHeaderMutation](#github-com-envoyproxy-ai-gateway-api-v1alpha1-httpheadermutation)"
  required="false"
  description="HeaderMutation defines the request header mutation to be applied to this backend.<br />When both route-level and backend-level HeaderMutation are defined,<br />route-level takes precedence over backend-level for conflicting operations.<br />This field is ignored when referencing InferencePool resources."
/><ApiField
  name="bodyMutation"
  type="[HTTPBodyMutation](#github-com-envoyproxy-ai-gateway-api-v1alpha1-httpbodymutation)"
  required="false"
  description="BodyMutation defines the request body mutation to be applied to this backend.<br />This allows modification of JSON fields in the request body before sending to the backend.<br />When both route-level and backend-level BodyMutation are defined,<br />route-level takes precedence over backend-level for conflicting operations.<br />This field is ignored when referencing InferencePool resources."
/><ApiField
  name="weight"
  type="integer"
  required="false"
  defaultValue="1"
  description="Weight is the weight of the backend. This is exactly the same as the weight in<br />the BackendRef in the Gateway API. See for the details:<br />https://gateway-api.sigs.k8s.io/reference/spec/#gateway.networking.k8s.io%2fv1.BackendRef<br />Default is 1."
/><ApiField
  name="priority"
  type="integer"
  required="false"
  defaultValue="0"
  description="Priority is the priority of the backend. This sets the priority on the underlying endpoints.<br />See: https://www.envoyproxy.io/docs/envoy/latest/intro/arch_overview/upstream/load_balancing/priority<br />Note: A non-zero value overrides the `fallback` property of the underlying Envoy Gateway Backend.<br />With 0, the priority derived from the `fallback` property applies.<br />This field is ignored when referencing InferencePool resources.<br />Valid range is 0 to 128.<br />Default is 0."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-aigatewayrouterulematch">AIGatewayRouteRuleMatch</a>



**Appears in:**
- [AIGatewayRouteRule](#github-com-envoyproxy-ai-gateway-api-v1alpha1-aigatewayrouterule)



##### Fields



<ApiField
  name="headers"
  type="[HTTPHeaderMatch](https://gateway-api.sigs.k8s.io/reference/spec/?h=httproutetimeouts#httpheadermatch) array"
  required="false"
  description="Headers specifies HTTP request header matchers. See HeaderMatch in the Gateway API for the details:<br />https://gateway-api.sigs.k8s.io/reference/spec/#gateway.networking.k8s.io%2fv1.HTTPHeaderMatch"
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-aigatewayroutespec">AIGatewayRouteSpec</a>



**Appears in:**
- [AIGatewayRoute](#github-com-envoyproxy-ai-gateway-api-v1alpha1-aigatewayroute)

AIGatewayRouteSpec details the AIGatewayRoute configuration.

##### Fields



<ApiField
  name="parentRefs"
  type="[ParentReference](https://gateway-api.sigs.k8s.io/reference/spec/?h=httproutetimeouts#parentreference) array"
  required="false"
  description="ParentRefs are the names of the Gateway resources this AIGatewayRoute is being attached to.<br />Currently, each reference's Kind must be Gateway."
/><ApiField
  name="hostnames"
  type="Hostname array"
  required="false"
  description="Hostnames is a list of hostnames matched against the HTTP Host header to select an AIGatewayRoute<br />used to process the request. This is equivalent to the Hostnames field in the Gateway API HTTPRouteSpec.<br />When specified, the generated HTTPRoute will include these hostnames for hostname-based filtering.<br />See https://gateway-api.sigs.k8s.io/reference/spec/#gateway.networking.k8s.io%2fv1.HTTPRouteSpec<br />for the details of the Hostnames field in the Gateway API."
/><ApiField
  name="rules"
  type="[AIGatewayRouteRule](#github-com-envoyproxy-ai-gateway-api-v1alpha1-aigatewayrouterule) array"
  required="true"
  description="Rules is the list of AIGatewayRouteRule that this AIGatewayRoute will match the traffic to.<br />Each rule is a subset of the HTTPRoute in the Gateway API (https://gateway-api.sigs.k8s.io/api-types/httproute/).<br />AI Gateway controller will generate a HTTPRoute based on the configuration given here with the additional<br />modifications to achieve the necessary jobs, notably inserting the AI Gateway filter responsible for<br />the transformation of the request and response, etc.<br />In the matching conditions in the AIGatewayRouteRule, `x-ai-eg-model` header is available<br />if we want to describe the routing behavior based on the model name. The model name is extracted<br />from the request content before the routing decision.<br />How multiple rules are matched is the same as the Gateway API. See for the details:<br />https://gateway-api.sigs.k8s.io/reference/spec/#gateway.networking.k8s.io%2fv1.HTTPRoute<br />At most 15 rules are allowed per AIGatewayRoute, corresponding to the Gateway API's limit on<br />HTTPRoute.spec.rules (one slot is reserved for a controller-injected catch-all rule). To<br />configure more rules on the same Gateway, split them across multiple AIGatewayRoute resources."
/><ApiField
  name="llmRequestCosts"
  type="[LLMRequestCost](#github-com-envoyproxy-ai-gateway-api-v1alpha1-llmrequestcost) array"
  required="false"
  description="LLMRequestCosts specifies how to capture the cost of the LLM-related request, notably the token usage.<br />The AI Gateway filter will capture each specified number and store it in the Envoy's dynamic<br />metadata per HTTP request. The namespaced key is `io.envoy.ai_gateway`.<br />These route-level costs override any global defaults defined in GatewayConfig.Spec.GlobalLLMRequestCosts<br />for the same metadataKey. If a metadataKey is not defined in either place, no cost is calculated for it.<br />This allows you to define common cost formulas once at the gateway level (e.g., via GatewayConfig)<br />and only override them in specific routes when needed (e.g., premium routes with different pricing).<br />For example, let's say we have the following LLMRequestCosts configuration:<br />```yaml<br />	llmRequestCosts:<br />	- metadataKey: llm_input_token<br />	  type: InputToken<br />	- metadataKey: llm_output_token<br />	  type: OutputToken<br />	- metadataKey: llm_total_token<br />	  type: TotalToken<br />	- metadataKey: llm_cached_input_token<br />	  type: CachedInputToken<br />- metadataKey: llm_cache_creation_input_token<br />   type: CacheCreationInputToken<br />```<br />Then, with the following BackendTrafficPolicy of Envoy Gateway, you can have three<br />rate limit buckets for each unique x-tenant-id header value. One bucket is for the input token,<br />the other is for the output token, and the last one is for the total token.<br />Each bucket will be reduced by the corresponding token usage captured by the AI Gateway filter.<br />```yaml<br />	apiVersion: gateway.envoyproxy.io/v1alpha1<br />	kind: BackendTrafficPolicy<br />	metadata:<br />	  name: some-example-token-rate-limit<br />	  namespace: default<br />	spec:<br />	  targetRefs:<br />	  - group: gateway.networking.k8s.io<br />	     kind: HTTPRoute<br />	     name: usage-rate-limit<br />	  rateLimit:<br />	    type: Global<br />	    global:<br />	      rules:<br />	        - clientSelectors:<br />	            # Do the rate limiting based on the x-tenant-id header.<br />	            - headers:<br />	                - name: x-tenant-id<br />	                  type: Distinct<br />	          limit:<br />	            # Configures the number of `tokens` allowed per hour.<br />	            requests: 10000<br />	            unit: Hour<br />	          cost:<br />	            request:<br />	              from: Number<br />	              # Setting the request cost to zero allows to only check the rate limit budget,<br />	              # and not consume the budget on the request path.<br />	              number: 0<br />	            # This specifies the cost of the response retrieved from the dynamic metadata set by the AI Gateway filter.<br />	            # The extracted value will be used to consume the rate limit budget, and subsequent requests will be rate limited<br />	            # if the budget is exhausted.<br />	            response:<br />	              from: Metadata<br />	              metadata:<br />	                namespace: io.envoy.ai_gateway<br />	                key: llm_input_token<br />	        - clientSelectors:<br />	            - headers:<br />	                - name: x-tenant-id<br />	                  type: Distinct<br />	          limit:<br />	            requests: 10000<br />	            unit: Hour<br />	          cost:<br />	            request:<br />	              from: Number<br />	              number: 0<br />	            response:<br />	              from: Metadata<br />	              metadata:<br />	                namespace: io.envoy.ai_gateway<br />	                key: llm_output_token<br />	        - clientSelectors:<br />	            - headers:<br />	                - name: x-tenant-id<br />	                  type: Distinct<br />	          limit:<br />	            requests: 10000<br />	            unit: Hour<br />	          cost:<br />	            request:<br />	              from: Number<br />	              number: 0<br />	            response:<br />	              from: Metadata<br />	              metadata:<br />	                namespace: io.envoy.ai_gateway<br />	                key: llm_total_token<br />```<br />Note that when multiple AIGatewayRoute resources are attached to the same Gateway, and<br />different costs are configured for the same metadata key, each route's rule is carried in<br />the filter configuration with the route identity; the data plane selects the matching rule<br />per request (by route), so each route can define its own cost for the same metadata key."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-aigatewayroutestatus">AIGatewayRouteStatus</a>



**Appears in:**
- [AIGatewayRoute](#github-com-envoyproxy-ai-gateway-api-v1alpha1-aigatewayroute)

AIGatewayRouteStatus contains the conditions by the reconciliation result.

##### Fields



<ApiField
  name="conditions"
  type="[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.29/#condition-v1-meta) array"
  required="true"
  description="Conditions is the list of conditions by the reconciliation result.<br />Currently, at most one condition is set.<br />Known .status.conditions.type are: `Accepted`, `NotAccepted`."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-aiservicebackendspec">AIServiceBackendSpec</a>



**Appears in:**
- [AIServiceBackend](#github-com-envoyproxy-ai-gateway-api-v1alpha1-aiservicebackend)

AIServiceBackendSpec details the AIServiceBackend configuration.

##### Fields



<ApiField
  name="schema"
  type="[VersionedAPISchema](#github-com-envoyproxy-ai-gateway-api-v1alpha1-versionedapischema)"
  required="true"
  description="APISchema specifies the API schema of the output format of requests from<br />Envoy that this AIServiceBackend can accept as incoming requests.<br />Based on this schema, the ai-gateway will perform the necessary transformation for<br />the pair of AIGatewayRouteSpec.APISchema and AIServiceBackendSpec.APISchema.<br />This is required to be set."
/><ApiField
  name="backendRef"
  type="[BackendObjectReference](https://gateway-api.sigs.k8s.io/references/spec/#gateway.networking.k8s.io/v1.BackendObjectReference)"
  required="true"
  description="BackendRef is the reference to the Backend resource that this AIServiceBackend corresponds to.<br />A backend must be a Backend resource of Envoy Gateway. Note that k8s Service will be supported<br />as a backend in the future. See https://github.com/envoyproxy/ai-gateway/issues/902 for more details.<br />This is required to be set."
/><ApiField
  name="headerMutation"
  type="[HTTPHeaderMutation](#github-com-envoyproxy-ai-gateway-api-v1alpha1-httpheadermutation)"
  required="false"
  description="HeaderMutation defines the mutation of HTTP headers that will be applied to the request<br />before sending it to the backend."
/><ApiField
  name="bodyMutation"
  type="[HTTPBodyMutation](#github-com-envoyproxy-ai-gateway-api-v1alpha1-httpbodymutation)"
  required="false"
  description="BodyMutation defines the mutation of HTTP request body JSON fields that will be applied to the request<br />before sending it to the backend."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-aiservicebackendstatus">AIServiceBackendStatus</a>



**Appears in:**
- [AIServiceBackend](#github-com-envoyproxy-ai-gateway-api-v1alpha1-aiservicebackend)

AIServiceBackendStatus contains the conditions by the reconciliation result.

##### Fields



<ApiField
  name="conditions"
  type="[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.29/#condition-v1-meta) array"
  required="true"
  description="Conditions is the list of conditions by the reconciliation result.<br />Currently, at most one condition is set.<br />Known .status.conditions.type are: `Accepted`, `NotAccepted`."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-apischema">APISchema</a>

**Underlying type:** string

**Appears in:**
- [VersionedAPISchema](#github-com-envoyproxy-ai-gateway-api-v1alpha1-versionedapischema)

APISchema defines the API schema.



##### Possible Values

<ApiField
  name="OpenAI"
  type="enum"
  required="false"
  description="APISchemaOpenAI is the OpenAI schema.<br />https://github.com/openai/openai-openapi<br />"
/><ApiField
  name="Cohere"
  type="enum"
  required="false"
  description="APISchemaCohere is the Cohere schema.<br />https://docs.cohere.com/v2<br />"
/><ApiField
  name="AWSBedrock"
  type="enum"
  required="false"
  description="APISchemaAWSBedrock is the AWS Bedrock schema.<br />https://docs.aws.amazon.com/bedrock/latest/APIReference/API_Operations_Amazon_Bedrock_Runtime.html<br />"
/><ApiField
  name="AzureOpenAI"
  type="enum"
  required="false"
  description="APISchemaAzureOpenAI APISchemaAzure is the Azure OpenAI schema.<br />https://learn.microsoft.com/en-us/azure/ai-services/openai/reference#api-specs<br />"
/><ApiField
  name="GCPVertexAI"
  type="enum"
  required="false"
  description="APISchemaGCPVertexAI is the schema followed by Gemini models hosted on GCP's Vertex AI platform.<br />Note: Using this schema requires a BackendSecurityPolicy to be configured and attached,<br />as the transformation will use the gcp-region and project-name from the BackendSecurityPolicy.<br />https://cloud.google.com/vertex-ai/docs/reference/rest/v1/projects.locations.endpoints/generateContent?hl=en<br />"
/><ApiField
  name="GCPAnthropic"
  type="enum"
  required="false"
  description="APISchemaGCPAnthropic is the schema for Anthropic models hosted on GCP's Vertex AI platform.<br />Returns native Anthropic format responses for seamless integration.<br />https://docs.anthropic.com/en/api/claude-on-vertex-ai<br />"
/><ApiField
  name="Anthropic"
  type="enum"
  required="false"
  description="APISchemaAnthropic is the native Anthropic API schema.<br />https://docs.claude.com/en/home<br />"
/><ApiField
  name="AWSAnthropic"
  type="enum"
  required="false"
  description="APISchemaAWSAnthropic is the schema for Anthropic models hosted on AWS Bedrock.<br />Uses the native Anthropic Messages API format for requests and responses.<br />When used with /v1/chat/completions endpoint, translates OpenAI format to Anthropic.<br />When used with /v1/messages endpoint, passes through native Anthropic format.<br />https://aws.amazon.com/bedrock/anthropic/<br />https://docs.claude.com/en/api/claude-on-amazon-bedrock<br />"
/><ApiField
  name="AWSOpenAI"
  type="enum"
  required="false"
  description="APISchemaAWSOpenAI is the OpenAI-compatible API schema provided by AWS.<br />"
/><ApiField
  name="TypeSafe"
  type="enum"
  required="false"
  description="APISchemaTypeSafe is the native TypeSafe AI schema used by the Jev System One model.<br />Requests to /v1/systemone are passed through unchanged, and the version defaults to v1.<br />https://docs.typesafe.ai/api.md<br />"
/>
#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-awscredentialsfile">AWSCredentialsFile</a>



**Appears in:**
- [BackendSecurityPolicyAWSCredentials](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicyawscredentials)

AWSCredentialsFile specifies the credentials file to use for the AWS provider.
Envoy reads the secret file, and the profile to use is specified by the Profile field.

##### Fields



<ApiField
  name="secretRef"
  type="[SecretObjectReference](https://gateway-api.sigs.k8s.io/references/spec/#gateway.networking.k8s.io/v1.SecretObjectReference)"
  required="true"
  description="SecretRef is the reference to the credential file.<br />The secret should contain the AWS credentials file keyed on `credentials`."
/><ApiField
  name="profile"
  type="string"
  required="true"
  defaultValue="default"
  description="Profile is the profile to use in the credentials file."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-awsoidcexchangetoken">AWSOIDCExchangeToken</a>



**Appears in:**
- [BackendSecurityPolicyAWSCredentials](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicyawscredentials)

AWSOIDCExchangeToken specifies credentials to obtain oidc token from a sso server.
For AWS, the controller will query STS to obtain AWS AccessKeyId, SecretAccessKey, and SessionToken,
and store them in a temporary credentials file.

##### Fields



<ApiField
  name="oidc"
  type="[OIDC](https://gateway.envoyproxy.io/docs/api/extension_types/#oidc)"
  required="true"
  description="OIDC is used to obtain oidc tokens via an SSO server which will be used to exchange for provider credentials."
/><ApiField
  name="grantType"
  type="string"
  required="false"
  description="GrantType is the method application gets access token."
/><ApiField
  name="aud"
  type="string"
  required="false"
  description="Aud defines the audience that this ID Token is intended for."
/><ApiField
  name="awsRoleArn"
  type="string"
  required="true"
  description="AwsRoleArn is the AWS IAM Role with the permission to use specific resources in AWS account<br />which maps to the temporary AWS security credentials exchanged using the authentication token issued by OIDC provider."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-azureoidcexchangetoken">AzureOIDCExchangeToken</a>



**Appears in:**
- [BackendSecurityPolicyAzureCredentials](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicyazurecredentials)

AzureOIDCExchangeToken specifies credentials to obtain oidc token from a sso server.
For Azure, the controller will query Azure Entra ID to get an Azure Access Token,
and store them in a secret.

##### Fields



<ApiField
  name="oidc"
  type="[OIDC](https://gateway.envoyproxy.io/docs/api/extension_types/#oidc)"
  required="true"
  description="OIDC is used to obtain oidc tokens via an SSO server which will be used to exchange for provider credentials."
/><ApiField
  name="grantType"
  type="string"
  required="false"
  description="GrantType is the method application gets access token."
/><ApiField
  name="aud"
  type="string"
  required="false"
  description="Aud defines the audience that this ID Token is intended for."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicyapikey">BackendSecurityPolicyAPIKey</a>



**Appears in:**
- [BackendSecurityPolicySpec](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicyspec)

BackendSecurityPolicyAPIKey specifies the API key.

##### Fields



<ApiField
  name="secretRef"
  type="[SecretObjectReference](https://gateway-api.sigs.k8s.io/references/spec/#gateway.networking.k8s.io/v1.SecretObjectReference)"
  required="true"
  description="SecretRef is the reference to the secret containing the API key.<br />ai-gateway must be given the permission to read this secret.<br />The key of the secret should be `apiKey`."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicyawscredentials">BackendSecurityPolicyAWSCredentials</a>



**Appears in:**
- [BackendSecurityPolicySpec](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicyspec)

BackendSecurityPolicyAWSCredentials contains the supported authentication mechanisms to access AWS.

When neither CredentialsFile nor OIDCExchangeToken is specified, the AWS SDK's default credential chain
will be used. This automatically supports various authentication methods in the following order:
 1. Environment variables (AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY, AWS_SESSION_TOKEN)
 2. EKS Pod Identity - automatically rotates credentials for pods in EKS clusters
 3. IAM Roles for Service Accounts (IRSA) - injects credentials via mounted service account tokens
 4. EC2 instance metadata (IAM instance roles)
 5. ECS task roles

The default credential chain is recommended for Kubernetes deployments as it supports automatic
credential rotation without manual configuration. Credentials are refreshed automatically when
they approach expiration (typically hourly for IRSA and Pod Identity).

##### Fields



<ApiField
  name="region"
  type="string"
  required="true"
  description="Region specifies the AWS region associated with the policy."
/><ApiField
  name="credentialsFile"
  type="[AWSCredentialsFile](#github-com-envoyproxy-ai-gateway-api-v1alpha1-awscredentialsfile)"
  required="false"
  description="CredentialsFile specifies the credentials file to use for the AWS provider.<br />When specified, this takes precedence over the default credential chain."
/><ApiField
  name="oidcExchangeToken"
  type="[AWSOIDCExchangeToken](#github-com-envoyproxy-ai-gateway-api-v1alpha1-awsoidcexchangetoken)"
  required="false"
  description="OIDCExchangeToken specifies the oidc configurations used to obtain an oidc token. The oidc token will be<br />used to obtain temporary credentials to access AWS.<br />When specified, this takes precedence over the default credential chain."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicyanthropicapikey">BackendSecurityPolicyAnthropicAPIKey</a>



**Appears in:**
- [BackendSecurityPolicySpec](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicyspec)

BackendSecurityPolicyAnthropicAPIKey specifies the Anthropic API key.

##### Fields



<ApiField
  name="secretRef"
  type="[SecretObjectReference](https://gateway-api.sigs.k8s.io/references/spec/#gateway.networking.k8s.io/v1.SecretObjectReference)"
  required="true"
  description="SecretRef is the reference to the secret containing the Anthropic API key.<br />ai-gateway must be given the permission to read this secret.<br />The key of the secret should be `apiKey`."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicyazureapikey">BackendSecurityPolicyAzureAPIKey</a>



**Appears in:**
- [BackendSecurityPolicySpec](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicyspec)

BackendSecurityPolicyAzureAPIKey specifies the Azure OpenAI API key.

##### Fields



<ApiField
  name="secretRef"
  type="[SecretObjectReference](https://gateway-api.sigs.k8s.io/references/spec/#gateway.networking.k8s.io/v1.SecretObjectReference)"
  required="true"
  description="SecretRef is the reference to the secret containing the Azure API key.<br />ai-gateway must be given the permission to read this secret.<br />The key of the secret should be `apiKey`."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicyazurecredentials">BackendSecurityPolicyAzureCredentials</a>



**Appears in:**
- [BackendSecurityPolicySpec](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicyspec)

BackendSecurityPolicyAzureCredentials contains the supported authentication mechanisms to access Azure.
Only one of ClientSecretRef or OIDCExchangeToken must be specified. Credentials will not be generated if
neither are set.

##### Fields



<ApiField
  name="clientID"
  type="string"
  required="true"
  description="ClientID is a unique identifier for an application in Azure."
/><ApiField
  name="tenantID"
  type="string"
  required="true"
  description="TenantId is a unique identifier for an Azure Active Directory instance."
/><ApiField
  name="clientSecretRef"
  type="[SecretObjectReference](https://gateway-api.sigs.k8s.io/references/spec/#gateway.networking.k8s.io/v1.SecretObjectReference)"
  required="false"
  description="ClientSecretRef is the reference to the secret containing the Azure client secret.<br />ai-gateway must be given the permission to read this secret.<br />The key of secret should be `client-secret`."
/><ApiField
  name="oidcExchangeToken"
  type="[AzureOIDCExchangeToken](#github-com-envoyproxy-ai-gateway-api-v1alpha1-azureoidcexchangetoken)"
  required="false"
  description="OIDCExchangeToken specifies the oidc configurations used to obtain an oidc token. The oidc token will be<br />used to obtain temporary credentials to access Azure."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicygcpcredentials">BackendSecurityPolicyGCPCredentials</a>



**Appears in:**
- [BackendSecurityPolicySpec](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicyspec)

BackendSecurityPolicyGCPCredentials contains the supported authentication mechanisms to access GCP.

##### Fields



<ApiField
  name="projectName"
  type="string"
  required="true"
  description="ProjectName is the GCP project name."
/><ApiField
  name="region"
  type="string"
  required="true"
  description="Region is the GCP region associated with the policy."
/><ApiField
  name="credentialsFile"
  type="[GCPCredentialsFile](#github-com-envoyproxy-ai-gateway-api-v1alpha1-gcpcredentialsfile)"
  required="false"
  description="CredentialsFile specifies the service account credentials file to use for the GCP provider."
/><ApiField
  name="workloadIdentityFederationConfig"
  type="[GCPWorkloadIdentityFederationConfig](#github-com-envoyproxy-ai-gateway-api-v1alpha1-gcpworkloadidentityfederationconfig)"
  required="false"
  description="WorkloadIdentityFederationConfig is the configuration for the GCP Workload Identity Federation."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicyoidc">BackendSecurityPolicyOIDC</a>



**Appears in:**
- [AWSOIDCExchangeToken](#github-com-envoyproxy-ai-gateway-api-v1alpha1-awsoidcexchangetoken)
- [AzureOIDCExchangeToken](#github-com-envoyproxy-ai-gateway-api-v1alpha1-azureoidcexchangetoken)
- [GCPOIDCExchangeToken](#github-com-envoyproxy-ai-gateway-api-v1alpha1-gcpoidcexchangetoken)

BackendSecurityPolicyOIDC specifies OIDC related fields.

##### Fields



<ApiField
  name="oidc"
  type="[OIDC](https://gateway.envoyproxy.io/docs/api/extension_types/#oidc)"
  required="true"
  description="OIDC is used to obtain oidc tokens via an SSO server which will be used to exchange for provider credentials."
/><ApiField
  name="grantType"
  type="string"
  required="false"
  description="GrantType is the method application gets access token."
/><ApiField
  name="aud"
  type="string"
  required="false"
  description="Aud defines the audience that this ID Token is intended for."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicyspec">BackendSecurityPolicySpec</a>



**Appears in:**
- [BackendSecurityPolicy](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicy)

BackendSecurityPolicySpec specifies authentication rules on access the provider from the Gateway.
Only one mechanism to access a backend(s) can be specified.

Only one type of BackendSecurityPolicy can be defined.

##### Fields



<ApiField
  name="targetRefs"
  type="[LocalPolicyTargetReference](https://gateway-api.sigs.k8s.io/reference/spec/#gateway.networking.k8s.io/v1alpha2.LocalPolicyTargetReference) array"
  required="false"
  description="TargetRefs are the names of the AIServiceBackend or InferencePool resources this BackendSecurityPolicy is being attached to.<br />Attaching multiple BackendSecurityPolicies to the same resource is invalid and will result in an error<br />during the reconciliation of the resource."
/><ApiField
  name="type"
  type="[BackendSecurityPolicyType](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicytype)"
  required="true"
  description="Type specifies the type of the backend security policy."
/><ApiField
  name="apiKey"
  type="[BackendSecurityPolicyAPIKey](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicyapikey)"
  required="false"
  description="APIKey is a mechanism to access a backend(s). The API key will be injected into the Authorization header."
/><ApiField
  name="awsCredentials"
  type="[BackendSecurityPolicyAWSCredentials](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicyawscredentials)"
  required="false"
  description="AWSCredentials is a mechanism to access a backend(s). AWS specific logic will be applied."
/><ApiField
  name="azureAPIKey"
  type="[BackendSecurityPolicyAzureAPIKey](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicyazureapikey)"
  required="false"
  description="AzureAPIKey is a mechanism to access Azure OpenAI backend(s). The API key will be injected into the api-key header."
/><ApiField
  name="azureCredentials"
  type="[BackendSecurityPolicyAzureCredentials](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicyazurecredentials)"
  required="false"
  description="AzureCredentials is a mechanism to access a backend(s). Azure OpenAI specific logic will be applied."
/><ApiField
  name="gcpCredentials"
  type="[BackendSecurityPolicyGCPCredentials](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicygcpcredentials)"
  required="false"
  description="GCPCredentials is a mechanism to access a backend(s). GCP specific logic will be applied."
/><ApiField
  name="anthropicAPIKey"
  type="[BackendSecurityPolicyAnthropicAPIKey](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicyanthropicapikey)"
  required="false"
  description="AnthropicAPIKey is a mechanism to access Anthropic backend(s). The API key will be injected into the `x-api-key` header.<br />https://docs.claude.com/en/api/overview#authentication"
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicystatus">BackendSecurityPolicyStatus</a>



**Appears in:**
- [BackendSecurityPolicy](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicy)

BackendSecurityPolicyStatus contains the conditions by the reconciliation result.

##### Fields



<ApiField
  name="conditions"
  type="[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.29/#condition-v1-meta) array"
  required="true"
  description="Conditions is the list of conditions by the reconciliation result.<br />Currently, at most one condition is set.<br />Known .status.conditions.type are: `Accepted`, `NotAccepted`."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicytype">BackendSecurityPolicyType</a>

**Underlying type:** string

**Appears in:**
- [BackendSecurityPolicySpec](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicyspec)

BackendSecurityPolicyType specifies the type of auth mechanism used to access a backend.



##### Possible Values

<ApiField
  name="APIKey"
  type="enum"
  required="false"
  description=""
/><ApiField
  name="AWSCredentials"
  type="enum"
  required="false"
  description=""
/><ApiField
  name="AzureAPIKey"
  type="enum"
  required="false"
  description=""
/><ApiField
  name="AnthropicAPIKey"
  type="enum"
  required="false"
  description=""
/><ApiField
  name="AzureCredentials"
  type="enum"
  required="false"
  description=""
/><ApiField
  name="GCPCredentials"
  type="enum"
  required="false"
  description=""
/>
#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-gcpcredentialsfile">GCPCredentialsFile</a>



**Appears in:**
- [BackendSecurityPolicyGCPCredentials](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicygcpcredentials)

GCPCredentialsFile specifies the service account key json file to authenticate with GCP provider.

##### Fields



<ApiField
  name="secretRef"
  type="[SecretObjectReference](https://gateway-api.sigs.k8s.io/references/spec/#gateway.networking.k8s.io/v1.SecretObjectReference)"
  required="true"
  description="SecretRef is the reference to the credential file.<br />The secret should contain the GCP service account credentials file keyed on `service_account.json`."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-gcpoidcexchangetoken">GCPOIDCExchangeToken</a>



**Appears in:**
- [GCPWorkloadIdentityFederationConfig](#github-com-envoyproxy-ai-gateway-api-v1alpha1-gcpworkloadidentityfederationconfig)



##### Fields



<ApiField
  name="oidc"
  type="[OIDC](https://gateway.envoyproxy.io/docs/api/extension_types/#oidc)"
  required="true"
  description="OIDC is used to obtain oidc tokens via an SSO server which will be used to exchange for provider credentials."
/><ApiField
  name="grantType"
  type="string"
  required="false"
  description="GrantType is the method application gets access token."
/><ApiField
  name="aud"
  type="string"
  required="false"
  description="Aud defines the audience that this ID Token is intended for."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-gcpserviceaccountimpersonationconfig">GCPServiceAccountImpersonationConfig</a>



**Appears in:**
- [GCPWorkloadIdentityFederationConfig](#github-com-envoyproxy-ai-gateway-api-v1alpha1-gcpworkloadidentityfederationconfig)



##### Fields



<ApiField
  name="serviceAccountName"
  type="string"
  required="true"
  description="ServiceAccountName is the name of the service account to impersonate."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-gcpworkloadidentityfederationconfig">GCPWorkloadIdentityFederationConfig</a>



**Appears in:**
- [BackendSecurityPolicyGCPCredentials](#github-com-envoyproxy-ai-gateway-api-v1alpha1-backendsecuritypolicygcpcredentials)



##### Fields



<ApiField
  name="projectID"
  type="string"
  required="true"
  description="ProjectID is the GCP project ID."
/><ApiField
  name="workloadIdentityProviderName"
  type="string"
  required="true"
  description="WorkloadIdentityProviderName is the name of the external identity provider as registered on Google Cloud Platform."
/><ApiField
  name="oidcExchangeToken"
  type="[GCPOIDCExchangeToken](#github-com-envoyproxy-ai-gateway-api-v1alpha1-gcpoidcexchangetoken)"
  required="true"
  description="OIDCExchangeToken specifies the oidc configurations used to obtain an oidc token. The oidc token will be<br />used to obtain temporary credentials to access GCP."
/><ApiField
  name="workloadIdentityPoolName"
  type="string"
  required="true"
  description="WorkloadIdentityPoolName is the name of the workload identity pool defined in GCP.<br />https://cloud.google.com/iam/docs/workload-identity-federation?hl=en"
/><ApiField
  name="serviceAccountImpersonation"
  type="[GCPServiceAccountImpersonationConfig](#github-com-envoyproxy-ai-gateway-api-v1alpha1-gcpserviceaccountimpersonationconfig)"
  required="false"
  description="ServiceAccountImpersonation is the service account impersonation configuration.<br />This is used to impersonate a service account when getting access token."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-gatewayconfigextproc">GatewayConfigExtProc</a>



**Appears in:**
- [GatewayConfigSpec](#github-com-envoyproxy-ai-gateway-api-v1alpha1-gatewayconfigspec)

GatewayConfigExtProc holds runtime-specific configuration for the external processor.

##### Fields



<ApiField
  name="kubernetes"
  type="[KubernetesContainerSpec](https://gateway.envoyproxy.io/docs/api/extension_types/#kubernetescontainerspec)"
  required="false"
  description="Kubernetes defines the configuration for running the external processor as a Kubernetes container."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-gatewayconfigforwardproxy">GatewayConfigForwardProxy</a>



**Appears in:**
- [GatewayConfigSpec](#github-com-envoyproxy-ai-gateway-api-v1alpha1-gatewayconfigspec)

GatewayConfigForwardProxy configures an HTTP CONNECT forward proxy for upstream egress.

##### Fields



<ApiField
  name="address"
  type="string"
  required="true"
  description="Address is the `host:port` of the HTTP CONNECT proxy. The host may be a hostname or an<br />IP address; the port is required. Upstream connections are tunnelled through this proxy<br />via Envoy's http_11_proxy transport socket, preserving the upstream TLS session."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-gatewayconfigspec">GatewayConfigSpec</a>



**Appears in:**
- [GatewayConfig](#github-com-envoyproxy-ai-gateway-api-v1alpha1-gatewayconfig)

GatewayConfigSpec defines the configuration for the AI Gateway.

##### Fields



<ApiField
  name="extProc"
  type="[GatewayConfigExtProc](#github-com-envoyproxy-ai-gateway-api-v1alpha1-gatewayconfigextproc)"
  required="false"
  description="ExtProc defines the configuration for the external processor container."
/><ApiField
  name="globalLLMRequestCosts"
  type="[LLMRequestCost](#github-com-envoyproxy-ai-gateway-api-v1alpha1-llmrequestcost) array"
  required="false"
  description="GlobalLLMRequestCosts defines default LLM request costs that apply to all<br />routes referencing this GatewayConfig. These costs can be overridden on a<br />per-route basis via AIGatewayRoute.Spec.LLMRequestCosts.<br />When a request matches a route, the cost calculation proceeds as follows:<br /> 1. If the route defines LLMRequestCosts with a matching metadataKey, use that.<br /> 2. Otherwise, fall back to the global cost with that metadataKey (if defined here).<br /> 3. If neither exists, the cost is not calculated for that metadataKey.<br />This allows you to define common cost formulas once at the gateway level<br />(e.g., billing_charges = input_tokens + output_tokens) and only override<br />them in specific routes when needed (e.g., premium routes with different pricing)."
/><ApiField
  name="forwardProxy"
  type="[GatewayConfigForwardProxy](#github-com-envoyproxy-ai-gateway-api-v1alpha1-gatewayconfigforwardproxy)"
  required="false"
  description="ForwardProxy routes all upstream AI/LLM traffic from Gateways referencing this<br />GatewayConfig through an HTTP CONNECT forward proxy. This is intended for data planes<br />in locked-down networks where direct egress to providers is not permitted and all<br />outbound traffic must traverse a proxy."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-gatewayconfigstatus">GatewayConfigStatus</a>



**Appears in:**
- [GatewayConfig](#github-com-envoyproxy-ai-gateway-api-v1alpha1-gatewayconfig)

GatewayConfigStatus defines the observed state of GatewayConfig.

##### Fields



<ApiField
  name="conditions"
  type="[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.29/#condition-v1-meta) array"
  required="false"
  description="Conditions describe the current conditions of the GatewayConfig."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-httpbodyfield">HTTPBodyField</a>



**Appears in:**
- [HTTPBodyMutation](#github-com-envoyproxy-ai-gateway-api-v1alpha1-httpbodymutation)

HTTPBodyField represents a JSON field name and value for body mutation

##### Fields



<ApiField
  name="path"
  type="string"
  required="true"
  description="Path is the top-level field name to set in the request body.<br />Examples: `service_tier`, `max_tokens`, `temperature`"
/><ApiField
  name="value"
  type="string"
  required="true"
  description="Value is the JSON value to set at the specified field. This can be any valid JSON value:<br />string, number, boolean, object, array, or null.<br />The value will be parsed as JSON and inserted at the specified field.<br />Examples:<br />  - `\`scale\`` (string)<br />  - `42` (number)<br />  - `true` (boolean)<br />  - `\{\`key\`: \`value\`\}` (object)<br />  - `[1, 2, 3]` (array)<br />  - `null` (null)"
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-httpbodymutation">HTTPBodyMutation</a>



**Appears in:**
- [AIGatewayRouteRuleBackendRef](#github-com-envoyproxy-ai-gateway-api-v1alpha1-aigatewayrouterulebackendref)
- [AIServiceBackendSpec](#github-com-envoyproxy-ai-gateway-api-v1alpha1-aiservicebackendspec)

HTTPBodyMutation defines the mutation of HTTP request body JSON fields that will be applied to the request

##### Fields



<ApiField
  name="set"
  type="[HTTPBodyField](#github-com-envoyproxy-ai-gateway-api-v1alpha1-httpbodyfield) array"
  required="false"
  description="Set overwrites/adds the request body with the given JSON field (name, value)<br />before sending to the backend. Only top-level fields are currently supported.<br />Input:<br />  \{<br />    `model`: `gpt-4`,<br />    `service_tier`: `default`<br />  \}<br />Config:<br />  set:<br />  - path: `service_tier`<br />    value: `scale`<br />Output:<br />  \{<br />    `model`: `gpt-4`,<br />    `service_tier`: `scale`<br />  \}"
/><ApiField
  name="remove"
  type="string array"
  required="false"
  description="Remove the given JSON field(s) from the HTTP request body before sending to the backend.<br />The value of Remove is a list of top-level field names to remove.<br />Input:<br />  \{<br />    `model`: `gpt-4`,<br />    `service_tier`: `default`,<br />    `internal_flag`: true<br />  \}<br />Config:<br />  remove: [`service_tier`, `internal_flag`]<br />Output:<br />  \{<br />    `model`: `gpt-4`<br />  \}"
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-httpheadermutation">HTTPHeaderMutation</a>



**Appears in:**
- [AIGatewayRouteRuleBackendRef](#github-com-envoyproxy-ai-gateway-api-v1alpha1-aigatewayrouterulebackendref)
- [AIServiceBackendSpec](#github-com-envoyproxy-ai-gateway-api-v1alpha1-aiservicebackendspec)

HTTPHeaderMutation defines the mutation of HTTP headers that will be applied to the request

##### Fields



<ApiField
  name="set"
  type="[HTTPHeader](https://gateway-api.sigs.k8s.io/reference/spec/?h=httproutetimeouts#httpheader) array"
  required="false"
  description="Set overwrites/adds the request with the given header (name, value)<br />before the action.<br />Input:<br />  GET /foo HTTP/1.1<br />  my-header: foo<br />Config:<br />  set:<br />  - name: `my-header`<br />    value: `bar`<br />Output:<br />  GET /foo HTTP/1.1<br />  my-header: bar"
/><ApiField
  name="remove"
  type="string array"
  required="false"
  description="Remove the given header(s) from the HTTP request before the action. The<br />value of Remove is a list of HTTP header names. Note that the header<br />names are case-insensitive (see<br />https://datatracker.ietf.org/doc/html/rfc2616#section-4.2).<br />Input:<br />  GET /foo HTTP/1.1<br />  my-header1: foo<br />  my-header2: bar<br />  my-header3: baz<br />Config:<br />  remove: [`my-header1`, `my-header3`]<br />Output:<br />  GET /foo HTTP/1.1<br />  my-header2: bar"
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-jwks">JWKS</a>



**Appears in:**
- [MCPRouteOAuth](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcprouteoauth)

JWKS defines how to obtain JSON Web Key Sets (JWKS) either from a remote HTTP/HTTPS endpoint or from a local source.

##### Fields



<ApiField
  name="remoteJWKS"
  type="[RemoteJWKS](https://gateway.envoyproxy.io/docs/api/extension_types/#remotejwks)"
  required="false"
  description="RemoteJWKS defines how to fetch and cache JSON Web Key Sets (JWKS) from a remote<br />HTTP/HTTPS endpoint."
/><ApiField
  name="localJWKS"
  type="[LocalJWKS](https://gateway.envoyproxy.io/docs/api/extension_types/#localjwks)"
  required="false"
  description="LocalJWKS defines how to get the JSON Web Key Sets (JWKS) from a local source."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-jwtsource">JWTSource</a>



**Appears in:**
- [MCPAuthorizationSource](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcpauthorizationsource)

JWTSource defines the MCP authorization source for JWT tokens.
At least one of scopes or claims must be provided.
Scopes and claims are AND-ed: when both are specified, both sets must match.

##### Fields



<ApiField
  name="scopes"
  type="JWTScope array"
  required="false"
  description="Scopes defines the list of JWT scopes required for the rule.<br />If multiple scopes are specified, all scopes must be present in the JWT for the rule to match."
/><ApiField
  name="claims"
  type="JWTClaim array"
  required="false"
  description="Claims defines the list of JWT claims required for the rule. Each claim must exist on the token<br />and have at least one of the expected values. Use to enforce tenant or subject-based access."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-llmrequestcost">LLMRequestCost</a>



**Appears in:**
- [AIGatewayRouteSpec](#github-com-envoyproxy-ai-gateway-api-v1alpha1-aigatewayroutespec)
- [GatewayConfigSpec](#github-com-envoyproxy-ai-gateway-api-v1alpha1-gatewayconfigspec)

LLMRequestCost configures each request cost.

##### Fields



<ApiField
  name="metadataKey"
  type="string"
  required="true"
  description="MetadataKey is the key of the metadata to store this cost of the request."
/><ApiField
  name="type"
  type="[LLMRequestCostType](#github-com-envoyproxy-ai-gateway-api-v1alpha1-llmrequestcosttype)"
  required="true"
  description="Type specifies the type of the request cost. The default is `OutputToken`,<br />and it uses `output token` as the cost. The other types are `InputToken`, `TotalToken`,<br />`CachedInputToken`, `CacheCreationInputToken`, `ReasoningToken`, and `CEL`."
/><ApiField
  name="cel"
  type="string"
  required="false"
  description="CEL is the CEL expression to calculate the cost of the request.<br />The CEL expression must return a signed or unsigned integer. If the<br />return value is negative, it will be error.<br />The expression can use the following variables:<br />	* model: the model name extracted from the request content. Type: string.<br />	* backend: the backend name in the form of `name.namespace`. Type: string.<br />	* input_tokens: the number of input tokens. Type: unsigned integer.<br />	* cached_input_tokens: the number of cached read input tokens. Type: unsigned integer.<br />	* cache_creation_input_tokens: the number of cache creation input tokens. Type: unsigned integer.<br />	* output_tokens: the number of output tokens. Type: unsigned integer.<br />	* total_tokens: the total number of tokens. Type: unsigned integer.<br />	* reasoning_tokens: the number of reasoning tokens. Type: unsigned integer.<br />For example, the following expressions are valid:<br />	* `model == 'llama' ?  input_tokens + output_token * 0.5 : total_tokens`<br />	* `backend == 'foo.default' ?  input_tokens + output_tokens : total_tokens`<br />	* `backend == 'bar.default' ?  (input_tokens - cached_input_tokens) + cached_input_tokens * 0.1 + cache_creation_input_tokens * 1.25 + output_tokens : total_tokens`<br />	* `input_tokens + output_tokens + total_tokens`<br />	* `input_tokens * output_tokens`"
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-llmrequestcosttype">LLMRequestCostType</a>

**Underlying type:** string

**Appears in:**
- [LLMRequestCost](#github-com-envoyproxy-ai-gateway-api-v1alpha1-llmrequestcost)

LLMRequestCostType specifies the type of the LLMRequestCost.



##### Possible Values

<ApiField
  name="InputToken"
  type="enum"
  required="false"
  description="LLMRequestCostTypeInputToken is the cost type of the input token.<br />"
/><ApiField
  name="CachedInputToken"
  type="enum"
  required="false"
  description="LLMRequestCostTypeCachedInputToken is the cost type of the cached input token.<br />"
/><ApiField
  name="CacheCreationInputToken"
  type="enum"
  required="false"
  description="LLMRequestCostTypeCacheCreationInputToken is the cost type of the cached input token.<br />"
/><ApiField
  name="OutputToken"
  type="enum"
  required="false"
  description="LLMRequestCostTypeOutputToken is the cost type of the output token.<br />"
/><ApiField
  name="TotalToken"
  type="enum"
  required="false"
  description="LLMRequestCostTypeTotalToken is the cost type of the total token.<br />"
/><ApiField
  name="ReasoningToken"
  type="enum"
  required="false"
  description="LLMRequestCostTypeReasoningToken is the cost type of the reasoning token.<br />"
/><ApiField
  name="CEL"
  type="enum"
  required="false"
  description="LLMRequestCostTypeCEL is for calculating the cost using the CEL expression.<br />"
/>
#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-mcpauthorizationsource">MCPAuthorizationSource</a>



**Appears in:**
- [MCPRouteAuthorizationRule](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcprouteauthorizationrule)

MCPAuthorizationSource defines the source of an authorization rule.

##### Fields



<ApiField
  name="jwt"
  type="[JWTSource](#github-com-envoyproxy-ai-gateway-api-v1alpha1-jwtsource)"
  required="true"
  description="JWT defines the JWT scopes required for this rule to match."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-mcpauthorizationtarget">MCPAuthorizationTarget</a>



**Appears in:**
- [MCPRouteAuthorizationRule](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcprouteauthorizationrule)

MCPAuthorizationTarget defines the target of an authorization rule.

##### Fields



<ApiField
  name="tools"
  type="[ToolCall](#github-com-envoyproxy-ai-gateway-api-v1alpha1-toolcall) array"
  required="true"
  description="Tools defines the list of tools this rule applies to."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-mcpbackendapikey">MCPBackendAPIKey</a>



**Appears in:**
- [MCPBackendSecurityPolicy](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcpbackendsecuritypolicy)

MCPBackendAPIKey defines the configuration for the API Key Authentication to a backend.
When both `header` and `queryParam` are unspecified, the API key will be injected into the "Authorization" header by default.

##### Fields



<ApiField
  name="secretRef"
  type="[SecretObjectReference](https://gateway-api.sigs.k8s.io/references/spec/#gateway.networking.k8s.io/v1.SecretObjectReference)"
  required="false"
  description="secretRef is the Kubernetes secret which contains the API keys.<br />The key of the secret should be `apiKey`."
/><ApiField
  name="inline"
  type="string"
  required="false"
  description="Inline contains the API key as an inline string."
/><ApiField
  name="header"
  type="string"
  required="false"
  description="Header is the HTTP header to inject the API key into. If not specified,<br />defaults to `Authorization`.<br />When the header is `Authorization`, the injected header value will be<br />prefixed with `Bearer `.<br />Either one of Header or QueryParam can be specified to inject the API key."
/><ApiField
  name="queryParam"
  type="string"
  required="false"
  description="QueryParam is the HTTP query parameter to inject the API key into.<br />For example, if QueryParam is set to `api_key`, and the API key is `mysecretkey`, the request URL will be modified to include<br />`?api_key=mysecretkey`.<br />Either one of Header or QueryParam can be specified to inject the API key."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-mcpbackendsecuritypolicy">MCPBackendSecurityPolicy</a>



**Appears in:**
- [MCPRouteBackendRef](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcproutebackendref)

MCPBackendSecurityPolicy defines the security policy for a backend MCP server.

##### Fields



<ApiField
  name="apiKey"
  type="[MCPBackendAPIKey](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcpbackendapikey)"
  required="false"
  description="APIKey is a mechanism to access a backend. The API key will be injected into the request headers."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-mcpbackendselector">MCPBackendSelector</a>



**Appears in:**
- [MCPRouteSpec](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcproutespec)

MCPBackendSelector defines which of a MCPRoute's backends a request may fan out to.

##### Fields



<ApiField
  name="defaultAction"
  type="[AuthorizationAction](#github-com-envoyproxy-gateway-api-v1alpha1-authorizationaction)"
  required="false"
  defaultValue="Deny"
  description="DefaultAction is the action to take when no rules match. If unspecified, defaults to Deny."
/><ApiField
  name="rules"
  type="[MCPBackendSelectorRule](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcpbackendselectorrule) array"
  required="false"
  description="Rules defines a list of backend selection rules.<br />These rules are evaluated in order, the first matching rule will be applied,<br />and the rest will be skipped.<br />If no rules are defined, DefaultAction is applied to every candidate backend<br />(defaults to Deny)."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-mcpbackendselectorrule">MCPBackendSelectorRule</a>



**Appears in:**
- [MCPBackendSelector](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcpbackendselector)

MCPBackendSelectorRule defines a single backend selection rule.

##### Fields



<ApiField
  name="cel"
  type="string"
  required="false"
  description="CEL specifies a Common Expression Language (CEL) expression, evaluated once for<br />each backend already listed in backendRefs. It does not parse a list of backends<br />out of the request. Each evaluation binds request.mcp.backend to the name of the<br />one candidate backend under test, so the expression should answer `is this backend<br />allowed`, not `which backends should be used`. The expression must return a<br />boolean; evaluation errors or non-boolean results are treated as `no match`. A<br />match means the rule applies, and Action below decides whether that's an Allow or<br />a Deny for that backend.<br />Example CEL expressions:<br />	* `request.mcp.backend in request.auth.jwt.claims.mcp_backends`<br />	* `(`,` + request.headers[`x-ai-eg-mcp-backend-subset`] + `,`).contains(`,` + request.mcp.backend + `,`)`<br />Available attributes are the same as documented on MCPRouteAuthorizationRule.CEL,<br />except request.mcp.method, request.mcp.tool, and request.mcp.params are not<br />populated (no MCP method has been selected yet at backend-selection time).<br />Note: The CEL expression support is experimental, and the attributes<br />available to the expression may change in future releases."
/><ApiField
  name="action"
  type="[AuthorizationAction](#github-com-envoyproxy-gateway-api-v1alpha1-authorizationaction)"
  required="false"
  defaultValue="Allow"
  description="Action is the decision for matching backends. If unspecified, defaults to Allow."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-mcpheaderforward">MCPHeaderForward</a>



**Appears in:**
- [MCPRouteBackendRef](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcproutebackendref)

MCPHeaderForward specifies a header to extract from the incoming request and forward to a backend.

##### Fields



<ApiField
  name="name"
  type="string"
  required="true"
  description="Name is the header name to extract from the incoming client request."
/><ApiField
  name="backendHeader"
  type="string"
  required="false"
  description="BackendHeader is the header name to use when forwarding to the backend.<br />If not specified, the original header name is used."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-mcprouteauthorization">MCPRouteAuthorization</a>



**Appears in:**
- [MCPRouteSecurityPolicy](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcproutesecuritypolicy)

MCPRouteAuthorization defines the authorization configuration for a MCPRoute.

##### Fields



<ApiField
  name="defaultAction"
  type="[AuthorizationAction](#github-com-envoyproxy-gateway-api-v1alpha1-authorizationaction)"
  required="false"
  defaultValue="Deny"
  description="DefaultAction is the action to take when no rules match. If unspecified, defaults to Deny."
/><ApiField
  name="rules"
  type="[MCPRouteAuthorizationRule](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcprouteauthorizationrule) array"
  required="false"
  description="Rules defines a list of authorization rules.<br />These rules are evaluated in order, the first matching rule will be applied,<br />and the rest will be skipped.<br />If no rules are defined, the default action will be applied to all requests."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-mcprouteauthorizationrule">MCPRouteAuthorizationRule</a>



**Appears in:**
- [MCPRouteAuthorization](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcprouteauthorization)

MCPRouteAuthorizationRule defines an authorization rule for MCPRoute based on the MCP authorization spec.
Reference: https://modelcontextprotocol.io/specification/draft/basic/authorization#scope-challenge-handling

##### Fields



<ApiField
  name="source"
  type="[MCPAuthorizationSource](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcpauthorizationsource)"
  required="true"
  description="Source defines the authorization source for this rule.<br />If not specified, the rule will match all sources."
/><ApiField
  name="target"
  type="[MCPAuthorizationTarget](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcpauthorizationtarget)"
  required="true"
  description="Target defines the authorization target for this rule.<br />If not specified, the rule will match all targets."
/><ApiField
  name="cel"
  type="string"
  required="false"
  description="CEL specifies a Common Expression Language (CEL) expression evaluated for this rule.<br />The expression must return a boolean; evaluation errors or non-boolean results<br />are treated as `no match`.<br />Example CEL expressions:<br />	* `request.method == `POST``<br />	* `request.headers[`x-custom-header`] == `AllowedValue``<br />	* `request.mcp.tool in [`toolA`, `toolB`]`<br />Available attributes in the CEL expression:<br />	* request.method: HTTP method such as GET or POST. Type: string.<br />	* request.headers: map of headers with lowercased keys, first value only. Type: map[string]string.<br />	* request.headers_all: map of headers with lowercased keys, all values. Type: map[string][]string.<br />	* request.path: request path such as /mcp. Type: string.<br />	* request.auth.jwt.claims: JWT claims when a bearer JWT is present. Type: map[string]any.<br />	* request.auth.jwt.scopes: JWT scopes when a bearer JWT is present. Type: []string.<br />	* request.mcp.method: MCP method such as tools/list or tools/call. Type: string.<br />	* request.mcp.backend: upstream backend name (for example, `kiwi` or `github`). Type: string.<br />	* request.mcp.tool: tool name without backend prefix (for example, `list_issues`). Type: string.<br />	* request.mcp.params: parameters of the MCP method, including keys like `_meta` and `arguments`. Type: object.<br />Note: The CEL expression support is experimental, and the attributes<br />available to the expression may change in future releases."
/><ApiField
  name="action"
  type="[AuthorizationAction](#github-com-envoyproxy-gateway-api-v1alpha1-authorizationaction)"
  required="false"
  defaultValue="Allow"
  description="Action is the authorization decision for matching requests. If unspecified, defaults to Allow."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-mcproutebackendref">MCPRouteBackendRef</a>



**Appears in:**
- [MCPRouteSpec](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcproutespec)

MCPRouteBackendRef wraps a EG's BackendObjectReference to reference an MCP server.

##### Fields



<ApiField
  name="group"
  type="[Group](#sigs-k8s-io-gateway-api-apis-v1-group)"
  required="false"
  description="Group is the group of the referent. For example, `gateway.networking.k8s.io`.<br />When unspecified or empty string, core API group is inferred."
/><ApiField
  name="kind"
  type="[Kind](#sigs-k8s-io-gateway-api-apis-v1-kind)"
  required="false"
  defaultValue="Service"
  description="Kind is the Kubernetes resource kind of the referent. For example<br />`Service`.<br />Defaults to `Service` when not specified.<br />ExternalName services can refer to CNAME DNS records that may live<br />outside of the cluster and as such are difficult to reason about in<br />terms of conformance. They also may not be safe to forward to (see<br />CVE-2021-25740 for more information). Implementations SHOULD NOT<br />support ExternalName Services.<br />Support: Core (Services with a type other than ExternalName)<br />Support: Implementation-specific (Services with type ExternalName)"
/><ApiField
  name="name"
  type="[ObjectName](#sigs-k8s-io-gateway-api-apis-v1-objectname)"
  required="true"
  description="Name is the name of the referent."
/><ApiField
  name="namespace"
  type="[Namespace](https://gateway-api.sigs.k8s.io/reference/spec/?h=httproutetimeouts#namespace)"
  required="false"
  description="Namespace is the namespace of the backend. When unspecified, the local<br />namespace is inferred.<br />Note that when a namespace different than the local namespace is specified,<br />a ReferenceGrant object is required in the referent namespace to allow that<br />namespace's owner to accept the reference. See the ReferenceGrant<br />documentation for details.<br />Support: Core"
/><ApiField
  name="port"
  type="[PortNumber](#sigs-k8s-io-gateway-api-apis-v1-portnumber)"
  required="false"
  description="Port specifies the destination port number to use for this resource.<br />Port is required when the referent is a Kubernetes Service. In this<br />case, the port number is the service port number, not the target port.<br />For other resources, destination port might be derived from the referent<br />resource or this field."
/><ApiField
  name="path"
  type="string"
  required="false"
  defaultValue="/mcp"
  description="Path is the HTTP endpoint path of the backend MCP server.<br />If not specified, the default is `/mcp`."
/><ApiField
  name="toolSelector"
  type="[MCPToolFilter](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcptoolfilter)"
  required="false"
  description="ToolSelector filters the tools exposed by this MCP server.<br />Supports exact matches and RE2-compatible regular expressions for both include and exclude patterns.<br />If not specified, all tools from the MCP server are exposed."
/><ApiField
  name="securityPolicy"
  type="[MCPBackendSecurityPolicy](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcpbackendsecuritypolicy)"
  required="false"
  description="SecurityPolicy is the security policy to apply to this MCP server."
/><ApiField
  name="forwardHeaders"
  type="[MCPHeaderForward](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcpheaderforward) array"
  required="false"
  description="ForwardHeaders specifies HTTP headers to extract from the incoming client request<br />and forward to this backend MCP server.<br />This enables per-user authentication passthrough (e.g., personal access tokens)<br />without requiring OAuth configuration.<br />Each entry specifies a header name to extract and an optional rename for the backend."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-mcproutebackendtrafficpolicy">MCPRouteBackendTrafficPolicy</a>



**Appears in:**
- [MCPRouteSpec](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcproutespec)

MCPRouteBackendTrafficPolicy configures how the Envoy Gateway BackendTrafficPolicy
resources auto-generated for a MCPRoute interact with other BackendTrafficPolicy
resources (e.g. an operator-defined rate limiting policy) targeting the same HTTPRoute.

##### Fields



<ApiField
  name="mergeType"
  type="[MergeType](#github-com-envoyproxy-gateway-api-v1alpha1-mergetype)"
  required="false"
  description="MergeType determines how the auto-generated BackendTrafficPolicy (for example, the<br />OAuth protected resource metadata policy) is merged with other BackendTrafficPolicy<br />configurations targeting the same route or a parent Gateway/Listener.<br />When set, the auto-generated BackendTrafficPolicy will merge with the closest parent<br />BackendTrafficPolicy in the route's attachment hierarchy instead of overriding it<br />entirely, per Envoy Gateway's merge semantics.<br />If unset, no merging occurs, and the auto-generated BackendTrafficPolicy fully<br />overrides any other BackendTrafficPolicy targeting the same route.<br />See: https://gateway.envoyproxy.io/docs/tasks/traffic/backend-traffic-policy/"
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-mcprouteoauth">MCPRouteOAuth</a>



**Appears in:**
- [MCPRouteSecurityPolicy](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcproutesecuritypolicy)

MCPRouteOAuth defines a MCP spec compatible OAuth authentication configuration for a MCPRoute.
Reference: https://modelcontextprotocol.io/specification/2025-06-18/basic/authorization

##### Fields



<ApiField
  name="issuer"
  type="string"
  required="true"
  description="Issuer is the authorization server's issuer identity."
/><ApiField
  name="audiences"
  type="string array"
  required="false"
  description="Audiences is a list of JWT audiences allowed access.<br />It is recommended to set this field for token audience validation, as it is a security best practice to prevent token misuse.<br />Reference: https://modelcontextprotocol.io/specification/2025-06-18/basic/authorization#token-audience-binding-and-validation"
/><ApiField
  name="jwks"
  type="[JWKS](#github-com-envoyproxy-ai-gateway-api-v1alpha1-jwks)"
  required="false"
  description="JWKS defines how a JSON Web Key Sets (JWKS) can be obtained to verify the access tokens presented by the clients.<br />If not specified, the JWKS URI will be discovered from the OAuth 2.0 Authorization Server Metadata<br />as per RFC 8414 by querying the `/.well-known/oauth-authorization-server` endpoint on the Issuer."
/><ApiField
  name="authorizationServerMetadataUrl"
  type="string"
  required="false"
  description="AuthorizationServerMetadataURL is the URL the controller fetches the OAuth 2.0 Authorization<br />Server Metadata document from, as defined in RFC 8414. When set, it replaces the well-known<br />URIs derived from Issuer.<br />Set this when the metadata lives somewhere the issuer does not lead to, for example an issuer<br />of `https://example.com/api/idp/authn` whose document is served only at<br />`https://example.com/api/idp/v4/authn/.well-known/openid-configuration`.<br />Issuer is unaffected by this field. It continues to identify the authorization server in the<br />protected resource metadata the gateway publishes, and to derive the well-known URIs when this<br />field is unset. When JWKS is not set, the JWKS URI is discovered from the document fetched here."
/><ApiField
  name="protectedResourceMetadata"
  type="[ProtectedResourceMetadata](#github-com-envoyproxy-ai-gateway-api-v1alpha1-protectedresourcemetadata)"
  required="true"
  description="ProtectedResourceMetadata defines the OAuth 2.0 Resource Server Metadata as per RFC 8414.<br />This is used to expose the metadata endpoint for mcp clients to discover the authorization servers,<br />supported scopes, and JWKS URI."
/><ApiField
  name="claimToHeaders"
  type="ClaimToHeader array"
  required="false"
  description="ClaimToHeaders specifies JWT claims to extract and forward as HTTP headers to backend MCP servers.<br />This enables backends to access user identity for authorization, auditing, or personalization.<br />Security considerations:<br />- Any client-provided headers matching the configured header names will be stripped to prevent forgery<br />- Only the specified claims are extracted; the full JWT is not forwarded to backends<br />- Consider using a header prefix (e.g., `X-Jwt-Claim-`) to avoid conflicts with other headers"
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-mcproutesecuritypolicy">MCPRouteSecurityPolicy</a>



**Appears in:**
- [MCPRouteSpec](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcproutespec)

MCPRouteSecurityPolicy defines the security policy for a MCPRoute.

##### Fields



<ApiField
  name="oauth"
  type="[MCPRouteOAuth](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcprouteoauth)"
  required="false"
  description="OAuth defines the configuration for the MCP spec compatible OAuth authentication."
/><ApiField
  name="apiKeyAuth"
  type="[APIKeyAuth](https://gateway.envoyproxy.io/docs/api/extension_types/#apikeyauth)"
  required="false"
  description="APIKeyAuth defines the configuration for the API Key Authentication."
/><ApiField
  name="extAuth"
  type="[ExtAuth](#github-com-envoyproxy-gateway-api-v1alpha1-extauth)"
  required="false"
  description="ExtAuth defines the configuration for External Authorization."
/><ApiField
  name="authorization"
  type="[MCPRouteAuthorization](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcprouteauthorization)"
  required="false"
  description="Authorization defines the configuration for the MCP spec compatible authorization."
/><ApiField
  name="mergeType"
  type="[MergeType](#github-com-envoyproxy-gateway-api-v1alpha1-mergetype)"
  required="false"
  description="MergeType determines how the auto-generated SecurityPolicy for this MCPRoute (which<br />enforces OAuth/JWT, API key, or external authorization) is merged with other<br />SecurityPolicy configurations targeting the same route or a parent Gateway/Listener.<br />When set, the auto-generated SecurityPolicy will merge with the closest parent<br />SecurityPolicy in the route's attachment hierarchy (for example, one targeting a<br />Gateway, Gateway listener, ListenerSet, or ListenerSet listener) instead of<br />overriding it entirely, per Envoy Gateway's merge semantics.<br />If unset, no merging occurs, and the auto-generated SecurityPolicy fully overrides<br />any other SecurityPolicy targeting the same route.<br />See: https://gateway.envoyproxy.io/docs/tasks/security/apikey-authn/"
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-mcproutespec">MCPRouteSpec</a>



**Appears in:**
- [MCPRoute](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcproute)

MCPRouteSpec details the MCPRoute configuration.

##### Fields



<ApiField
  name="parentRefs"
  type="[ParentReference](https://gateway-api.sigs.k8s.io/reference/spec/?h=httproutetimeouts#parentreference) array"
  required="true"
  description="ParentRefs are the names of the Gateway resources this MCPRoute is being attached to.<br />Cross namespace references are not supported. In other words, the Gateway resources must be in the<br />same namespace as the MCPRoute. Currently, each reference's Kind must be Gateway."
/><ApiField
  name="path"
  type="string"
  required="false"
  defaultValue="/mcp"
  description="Path is the HTTP endpoint path that serves MCP requests over the Streamable HTTP transport.<br />If not specified, the default is `/mcp`."
/><ApiField
  name="headers"
  type="[HTTPHeaderMatch](https://gateway-api.sigs.k8s.io/reference/spec/?h=httproutetimeouts#httpheadermatch) array"
  required="false"
  description="Headers are HTTP headers that must match for this route to be selected.<br />Multiple match values are ANDed together, meaning, a request must match all the specified headers to select the route."
/><ApiField
  name="hostnames"
  type="Hostname array"
  required="false"
  description="Hostnames is a list of hostnames matched against the HTTP Host header to select this MCPRoute.<br />This is equivalent to the Hostnames field in the Gateway API HTTPRouteSpec. When specified, the<br />generated HTTPRoute includes these hostnames, so the MCP route lands in the per-host virtual host<br />instead of the wildcard vhost (the same scoping AIGatewayRoute.Hostnames provides).<br />See https://gateway-api.sigs.k8s.io/reference/api-types/httproute/#hostnames<br />for the details of the Hostnames field in the Gateway API."
/><ApiField
  name="backendRefs"
  type="[MCPRouteBackendRef](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcproutebackendref) array"
  required="true"
  description="BackendRefs is a list of backend references to the MCP servers.<br />These MCP servers will be aggregated and exposed as a single MCP endpoint to the clients.<br />From the client's perspective, they only need to configure a single MCP server URL, e.g. `https://api.example.com/mcp`,<br />and the Envoy AI Gateway will route the requests to the appropriate MCP server based on the requests.<br />All names must be unique within this list to avoid potential tools, resources, etc. name collisions.<br />Also, cross-namespace references are not supported. In other words, the backend MCP servers must be in the<br />same namespace as the MCPRoute."
/><ApiField
  name="securityPolicy"
  type="[MCPRouteSecurityPolicy](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcproutesecuritypolicy)"
  required="false"
  description="SecurityPolicy defines the security policy for this MCPRoute."
/><ApiField
  name="backendTrafficPolicy"
  type="[MCPRouteBackendTrafficPolicy](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcproutebackendtrafficpolicy)"
  required="false"
  description="BackendTrafficPolicy configures the auto-generated Envoy Gateway BackendTrafficPolicy<br />resources for this MCPRoute, for example the OAuth protected resource metadata policy<br />created when SecurityPolicy.OAuth is configured."
/><ApiField
  name="backendSelector"
  type="[MCPBackendSelector](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcpbackendselector)"
  required="false"
  description="BackendSelector restricts which of this route's backends a given request may fan<br />out to, evaluated once per candidate backend when a client session is initialized.<br />If unspecified, all backends on the route are considered.<br />Security note: a backendSelector rule whose CEL expression reads request.auth.jwt<br />(claims or scopes) only reflects verified JWT data when SecurityPolicy.OAuth is<br />configured for this route; the XValidation below enforces that pairing so that<br />unauthenticated or forged bearer tokens can't influence backend selection."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-mcproutestatus">MCPRouteStatus</a>



**Appears in:**
- [MCPRoute](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcproute)

MCPRouteStatus contains the conditions by the reconciliation result.

##### Fields



<ApiField
  name="conditions"
  type="[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.29/#condition-v1-meta) array"
  required="true"
  description="Conditions is the list of conditions by the reconciliation result.<br />Currently, at most one condition is set.<br />Known .status.conditions.type are: `Accepted`, `NotAccepted`."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-mcptoolfilter">MCPToolFilter</a>



**Appears in:**
- [MCPRouteBackendRef](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcproutebackendref)

MCPToolFilter filters tools using include and exclude patterns with exact matches or regular expressions.
Exclude rules take precedence over include rules (deny-wins). When both include and exclude are specified,
a tool must match an include rule AND not match any exclude rule to be allowed.

##### Fields



<ApiField
  name="include"
  type="string array"
  required="false"
  description="Include is a list of tool names to include. Only the specified tools will be available."
/><ApiField
  name="includeRegex"
  type="string array"
  required="false"
  description="IncludeRegex is a list of RE2-compatible regular expressions that, when matched, include the tool.<br />Only tools matching these patterns will be available."
/><ApiField
  name="exclude"
  type="string array"
  required="false"
  description="Exclude is a list of tool names to exclude. The specified tools will not be available.<br />Exclude rules take precedence over include rules."
/><ApiField
  name="excludeRegex"
  type="string array"
  required="false"
  description="ExcludeRegex is a list of RE2-compatible regular expressions that, when matched, exclude the tool.<br />Tools matching these patterns will not be available. Exclude rules take precedence over include rules."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-permodelquota">PerModelQuota</a>



**Appears in:**
- [QuotaPolicySpec](#github-com-envoyproxy-ai-gateway-api-v1alpha1-quotapolicyspec)



##### Fields



<ApiField
  name="modelName"
  type="string"
  required="true"
  description="Model name for which the quota is specified.<br />This must match the ModelNameOverride set in the AIGatewayRoute's BackendRef<br />for the quota policy to apply to that backend."
/><ApiField
  name="quota"
  type="[QuotaDefinition](#github-com-envoyproxy-ai-gateway-api-v1alpha1-quotadefinition)"
  required="true"
  description="Expression for computing request cost and rules for matching requests to quota buckets."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-protectedresourcemetadata">ProtectedResourceMetadata</a>



**Appears in:**
- [MCPRouteOAuth](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcprouteoauth)

ProtectedResourceMetadata represents the Protected Resource Metadata	of the MCP server as per RFC 9728.

References:
* https://modelcontextprotocol.io/specification/2025-06-18/basic/authorization#authorization-server-location
* https://datatracker.ietf.org/doc/html/rfc9728#name-protected-resource-metadata

##### Fields



<ApiField
  name="resource"
  type="string"
  required="false"
  description="Resource is the identifier of the protected resource.<br />This should match the MCPRoute's URL. For example, if the MCPRoute's URL is<br />`https://api.example.com/mcp`, the Resource should be `https://api.example.com/mcp`.<br />When omitted, the gateway derives the resource identifier per request from the<br />scheme, authority and path the client actually used to reach the MCP endpoint.<br />Leave it unset unless the gateway is fronted by something that rewrites the<br />externally visible URL in a way the forwarded headers do not reflect.<br />The derived identifier names the request's Host. Set Hostnames to restrict which hosts<br />it can name: the metadata endpoint is only reachable on hosts Hostnames matches. Without<br />Hostnames, every authority the Gateway listener accepts is reflected as-is.<br />Audiences need not be the resource URL; it is whatever the authorization server puts in<br />the token's `aud`. Only an authorization server that honours RFC 8707 binds `aud` to the<br />`resource` parameter, which clients set to the advertised identifier. With such a server<br />and a non-empty Audiences, a derived identifier has to agree with Audiences, so list every<br />address the route is reachable on, or set Resource explicitly."
/><ApiField
  name="resourceName"
  type="string"
  required="false"
  description="ResourceName is a human-readable name for the protected resource."
/><ApiField
  name="scopesSupported"
  type="string array"
  required="false"
  description="ScopesSupported defines the minimal set of scopes required for the basic functionality of the MCPRoute.<br />It should avoid broad or overly permissive scopes to prevent clients from requesting tokens with excessive privileges.<br />If an operation requires additional scopes that are not present in the access token, the client will receive a<br />403 Forbidden response that includes the required scopes in the `scope` field of the `WWW-Authenticate` header.<br />This enables incremental privilege elevation through targeted `WWW-Authenticate: scope=`...`` challenges when<br />privileged operations are first attempted."
/><ApiField
  name="resourceSigningAlgValuesSupported"
  type="string array"
  required="false"
  description="ResourceSigningAlgValuesSupported is a list of JWS signing algorithms supported by the resource server.<br />These algorithms are used in the `alg` field of the JOSE header in signed tokens."
/><ApiField
  name="resourceDocumentation"
  type="string"
  required="false"
  description="ResourceDocumentation is a URL that provides human-readable documentation for the resource."
/><ApiField
  name="resourcePolicyUri"
  type="string"
  required="false"
  description="ResourcePolicyURI is a URL that points to the resource server's policy document."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-quotabucketmode">QuotaBucketMode</a>

**Underlying type:** string

**Appears in:**
- [QuotaDefinition](#github-com-envoyproxy-ai-gateway-api-v1alpha1-quotadefinition)

QuotaBucketMode specifies whether the default and per request buckets values are exclusive or inclusive.




##### Possible Values

<ApiField
  name="Shared"
  type="enum"
  required="false"
  description=""
/>
#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-quotadefinition">QuotaDefinition</a>



**Appears in:**
- [PerModelQuota](#github-com-envoyproxy-ai-gateway-api-v1alpha1-permodelquota)

QuotaDefinition specified expression for computing request cost and rules for matching requests to quota buckets.

##### Fields



<ApiField
  name="costExpression"
  type="string"
  required="false"
  description="CostExpression specifies a CEL expression for computing the quota burndown of the LLM-related request.<br />If no expression is specified the `total_tokens` value is used.<br />For example:<br /> `input_tokens + cached_input_tokens + output_tokens`"
/><ApiField
  name="mode"
  type="[QuotaBucketMode](#github-com-envoyproxy-ai-gateway-api-v1alpha1-quotabucketmode)"
  required="false"
  defaultValue="Shared"
  description="The `Mode` determines how quota is charged to the `DefaultBucket` and matching `BucketRules`.<br />In the `shared` mode the quota is charged to all matching `BucketRules` AND the `DefaultBucket`<br />and request is allowed only if the quota is available in at least one matching buckets.<br />Defaults to `Shared`."
/><ApiField
  name="defaultBucket"
  type="[QuotaValue](#github-com-envoyproxy-ai-gateway-api-v1alpha1-quotavalue)"
  required="false"
  description="Quota applicable to all traffic. This value can be overridden for specific classes of requests<br />using the `BucketRules` configuration."
/><ApiField
  name="bucketRules"
  type="[QuotaRule](#github-com-envoyproxy-ai-gateway-api-v1alpha1-quotarule) array"
  required="false"
  description="BucketRules are a list of client selectors and quotas. If a request<br />matches multiple rules, each of their associated quotas get applied, so a<br />single request might burn down the quota for multiple rules.<br />Client selectors that match under the same model / service backend will be<br />combined with the first limit taking precedence."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-quotalimitfrommetadata">QuotaLimitFromMetadata</a>



**Appears in:**
- [QuotaValue](#github-com-envoyproxy-ai-gateway-api-v1alpha1-quotavalue)

QuotaLimitFromMetadata identifies the dynamic metadata value used to
override a QuotaValue for an individual request.

##### Fields



<ApiField
  name="namespace"
  type="string"
  required="true"
  description="Namespace is the dynamic metadata namespace written by the producer<br />filter, for example `envoy.filters.http.ext_authz`."
/><ApiField
  name="key"
  type="string"
  required="true"
  description="Key is the dynamic metadata field key within the namespace that<br />contains the Envoy rate limit override struct (requests_per_unit and unit)."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-quotapolicyspec">QuotaPolicySpec</a>



**Appears in:**
- [QuotaPolicy](#github-com-envoyproxy-ai-gateway-api-v1alpha1-quotapolicy)

QuotaPolicySpec specifies rules for computing token based costs of requests.

##### Fields



<ApiField
  name="targetRefs"
  type="NamespacedPolicyTargetReference array"
  required="false"
  description="TargetRefs are the AIServiceBackend resources this QuotaPolicy is being attached to.<br />The namespace of each target defaults to the QuotaPolicy's namespace when omitted.<br />Cross-namespace references are supported by setting namespace explicitly. When the<br />target namespace differs from the QuotaPolicy's namespace, a ReferenceGrant in the<br />AIServiceBackend's namespace must authorize QuotaPolicy from the policy namespace to<br />reference AIServiceBackend. Same-namespace references do not require a ReferenceGrant."
/><ApiField
  name="serviceQuota"
  type="[ServiceQuotaDefinition](#github-com-envoyproxy-ai-gateway-api-v1alpha1-servicequotadefinition)"
  required="false"
  description="Quota for all models served by AIServiceBackend(s). This value can be overridden for specific models using the `PerModelQuotas`<br />configuration.<br />Currently, the rate limit configuration is properly set up, but the descriptor set is not being set in the Envoy Configuration"
/><ApiField
  name="perModelQuotas"
  type="[PerModelQuota](#github-com-envoyproxy-ai-gateway-api-v1alpha1-permodelquota) array"
  required="false"
  description="PerModelQuotas specifies quota for different models served by the AIServiceBackend(s) where this<br />policy is attached.<br />When multiple QuotaPolicies define the same Model for the same AIServiceBackend,<br />the policy whose namespace/name is alphabetically first takes precedence.<br />Keys are sorted to ensure deterministic snapshot generation."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-quotapolicystatus">QuotaPolicyStatus</a>



**Appears in:**
- [QuotaPolicy](#github-com-envoyproxy-ai-gateway-api-v1alpha1-quotapolicy)

QuotaPolicyStatus contains the conditions by the reconciliation result.

##### Fields



<ApiField
  name="conditions"
  type="[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.29/#condition-v1-meta) array"
  required="true"
  description="Conditions is the list of conditions by the reconciliation result.<br />Currently, at most one condition is set.<br />Known .status.conditions.type are: `Accepted`, `NotAccepted`."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-quotarule">QuotaRule</a>



**Appears in:**
- [QuotaDefinition](#github-com-envoyproxy-ai-gateway-api-v1alpha1-quotadefinition)



##### Fields



<ApiField
  name="clientSelectors"
  type="RateLimitSelectCondition array"
  required="false"
  description="ClientSelectors holds the list of conditions to select<br />specific clients using attributes from the traffic flow.<br />All individual select conditions must hold True for this rule<br />and its limit to be applied.<br />Currently, only header types are honored.<br />If no client selectors are specified, the rule applies to all traffic of<br />the targeted AIServiceBackend."
/><ApiField
  name="quota"
  type="[QuotaValue](#github-com-envoyproxy-ai-gateway-api-v1alpha1-quotavalue)"
  required="true"
  description="Quota value for given client selectors.<br />This quota is applied for traffic flows when the selectors<br />compute to True, causing the request to be counted towards the limit.<br />A response with 429 HTTP status code is sent back to the client when<br />the selected requests have exceeded the quota."
/><ApiField
  name="shadowMode"
  type="boolean"
  required="false"
  description="ShadowMode indicates whether this quota rule runs in shadow mode.<br />When enabled, all quota checks are performed (cache lookups,<br />counter updates, telemetry generation), but the outcome is never enforced.<br />If Quota.FromMetadata is set, it still selects the effective limit and<br />duration; ShadowMode only controls enforcement of that result.<br />The request always succeeds, even if the configured quota is exceeded."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-quotavalue">QuotaValue</a>



**Appears in:**
- [QuotaDefinition](#github-com-envoyproxy-ai-gateway-api-v1alpha1-quotadefinition)
- [QuotaRule](#github-com-envoyproxy-ai-gateway-api-v1alpha1-quotarule)
- [ServiceQuotaDefinition](#github-com-envoyproxy-ai-gateway-api-v1alpha1-servicequotadefinition)

QuotaValue defines the quota limits using sliding window.

##### Fields



<ApiField
  name="limit"
  type="integer"
  required="true"
  description="The limit alloted for a specified time window.<br />This is the static baseline used by the rate limit service when<br />FromMetadata is absent or cannot be resolved."
/><ApiField
  name="duration"
  type="string"
  required="true"
  description="Time window. Must be exactly one of: `1s` (1 second), `1m` (1 minute), `1h` (1 hour), `1d` (1 day), `1w` (1 week), `1mo` (1 month), or `1y` (1 year)."
/><ApiField
  name="fromMetadata"
  type="[QuotaLimitFromMetadata](#github-com-envoyproxy-ai-gateway-api-v1alpha1-quotalimitfrommetadata)"
  required="false"
  description="FromMetadata optionally overrides Limit and Duration for a request using<br />a struct written to Envoy dynamic metadata by an earlier HTTP filter.<br />The value must contain requests_per_unit and unit, where unit is an<br />Envoy rate limit unit such as SECOND, MINUTE, HOUR, or DAY."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-servicequotadefinition">ServiceQuotaDefinition</a>



**Appears in:**
- [QuotaPolicySpec](#github-com-envoyproxy-ai-gateway-api-v1alpha1-quotapolicyspec)



##### Fields



<ApiField
  name="costExpression"
  type="string"
  required="false"
  description="ServiceQuota is not currently enforced by the extension server. This<br />includes FromMetadata on Quota; it is accepted for API consistency with<br />per-model quotas but has no effect until service-quota enforcement lands.<br />CostExpression specifies a CEL expression for computing the quota burndown of the LLM-related request.<br />If no expression is specified the `total_tokens` value is used.<br />For example:<br /> `input_tokens + cached_input_tokens + output_tokens`"
/><ApiField
  name="quota"
  type="[QuotaValue](#github-com-envoyproxy-ai-gateway-api-v1alpha1-quotavalue)"
  required="true"
  description="Quota value applicable to all requests.<br />A response with 429 HTTP status code is sent back to the client when<br />the selected requests have exceeded the quota."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-toolcall">ToolCall</a>



**Appears in:**
- [MCPAuthorizationTarget](#github-com-envoyproxy-ai-gateway-api-v1alpha1-mcpauthorizationtarget)

ToolCall represents a tool call in the MCP authorization target.

##### Fields



<ApiField
  name="backend"
  type="string"
  required="true"
  description="Backend is the name of the backend this tool belongs to."
/><ApiField
  name="tool"
  type="string"
  required="true"
  description="Tool is the name of the tool."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1alpha1-versionedapischema">VersionedAPISchema</a>



**Appears in:**
- [AIServiceBackendSpec](#github-com-envoyproxy-ai-gateway-api-v1alpha1-aiservicebackendspec)

VersionedAPISchema defines the API schema of either AIGatewayRoute (the input) or AIServiceBackend (the output).

This allows the ai-gateway to understand the input and perform the necessary transformation
depending on the API schema pair (input, output).

Note that this is vendor specific, and the stability of the API schema is not guaranteed by
the ai-gateway, but by the vendor via proper versioning.

##### Fields



<ApiField
  name="name"
  type="[APISchema](#github-com-envoyproxy-ai-gateway-api-v1alpha1-apischema)"
  required="true"
  description="Name is the name of the API schema of the AIGatewayRoute or AIServiceBackend."
/><ApiField
  name="version"
  type="string"
  required="false"
  description="Version is the version of the API schema.<br />When the name is set to AzureOpenAI, this version maps to `API Version` in the<br />Azure OpenAI API documentation (https://learn.microsoft.com/en-us/azure/ai-services/openai/reference#rest-api-versioning).<br />This field is ignored for OpenAI, AWSBedrock, GCPVertexAI, and Anthropic.<br />For OpenAI and Anthropic, use prefix to configure custom request paths.<br />See https://aigateway.envoyproxy.io/docs/capabilities/llm-integrations/supported-providers for details."
/><ApiField
  name="prefix"
  type="string"
  required="false"
  description="Prefix is the prefix for the API.<br />When the name is set to `OpenAI`, `chat completions` API endpoint will be `$\{this_field\}/chat/completions`.<br />When the name is set to `Anthropic`, the `messages` API endpoint will be `$\{this_field\}/messages`.<br />It can be with or without a leading slash (`/`).<br />This field is ignored for AWSAnthropic and GCPAnthropic.<br />This is especially useful when routing to a backend that has an OpenAI or Anthropic compatible API but has a different<br />prefix. For example, Gemini OpenAI compatible API (https://ai.google.dev/gemini-api/docs/openai) uses<br />`/v1beta/openai` prefix. Another example is that Cohere AI (https://docs.cohere.com/v2/docs/compatibility-api)<br />uses `/compatibility/v1` prefix. On the other hand, DeepSeek (https://api-docs.deepseek.com/) doesn't<br />use prefix, so you can leave this field unset.<br />See https://aigateway.envoyproxy.io/docs/capabilities/llm-integrations/supported-providers for details."
/><ApiField
  name="responsesTranslation"
  type="string"
  required="false"
  description="ResponsesTranslation selects the backend API for incoming Responses requests on AIServiceBackend.<br />Only OpenAI, AWSOpenAI and AzureOpenAI support this selection, defaulting to Responses.<br />Set ChatCompletions to use their Chat Completions API instead.<br />Leave unset for AWSAnthropic, GCPVertexAI and GCPAnthropic, which always use the bridge."
/>



## aigateway.envoyproxy.io/v1beta1

Package v1beta1 contains API schema definitions for the aigateway.envoyproxy.io
API group. This is the beta version of the API, preferred over v1alpha1 for new resources.


## Resource Kinds

### Available Kinds
- [AIGatewayRoute](#github-com-envoyproxy-ai-gateway-api-v1beta1-aigatewayroute)
- [AIGatewayRouteList](#github-com-envoyproxy-ai-gateway-api-v1beta1-aigatewayroutelist)
- [AIServiceBackend](#github-com-envoyproxy-ai-gateway-api-v1beta1-aiservicebackend)
- [AIServiceBackendList](#github-com-envoyproxy-ai-gateway-api-v1beta1-aiservicebackendlist)
- [BackendSecurityPolicy](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicy)
- [BackendSecurityPolicyList](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicylist)
- [GatewayConfig](#github-com-envoyproxy-ai-gateway-api-v1beta1-gatewayconfig)
- [GatewayConfigList](#github-com-envoyproxy-ai-gateway-api-v1beta1-gatewayconfiglist)
- [MCPRoute](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcproute)
- [MCPRouteList](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcproutelist)

### Kind Definitions
#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-aigatewayroute">AIGatewayRoute</a>



**Appears in:**
- [AIGatewayRouteList](#github-com-envoyproxy-ai-gateway-api-v1beta1-aigatewayroutelist)

AIGatewayRoute combines multiple AIServiceBackends and attaching them to Gateway(s) resources.

This serves as a way to define a "unified" AI API for a Gateway which allows downstream
clients to use a single schema API to interact with multiple AI backends.

Envoy AI Gateway will generate the following k8s resources corresponding to the AIGatewayRoute:

  - HTTPRoute of the Gateway API as a top-level resource to bind all backends.
    The name of the HTTPRoute is the same as the AIGatewayRoute.
  - HTTPRouteFilter of the Envoy Gateway API per namespace for automatic hostname rewrite.
    The name of the HTTPRouteFilter is `ai-eg-host-rewrite-${AIGatewayRoute.Name}`.

All of these resources are created in the same namespace as the AIGatewayRoute. Note that this is the implementation
detail subject to change. If you want to customize the default behavior of the Envoy AI Gateway, you can use these
resources as a reference and create your own resources. Alternatively, you can use EnvoyPatchPolicy API of the Envoy
Gateway to patch the generated resources. For example, you can configure the retry fallback behavior by attaching
BackendTrafficPolicy API of Envoy Gateway to the generated HTTPRoute.

##### Fields

<ApiField
  name="apiVersion"
  type="String"
  required="true"
  description="We are on version <code>aigateway.envoyproxy.io/v1beta1</code> of the API."
/>

<ApiField
  name="kind"
  type="String"
  required="true"
  description="This is a <code>AIGatewayRoute</code> resource"
/>

<ApiField
  name="metadata"
  type="[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.29/#objectmeta-v1-meta)"
  required="true"
  description="Refer to Kubernetes API documentation for fields of `metadata`."
/><ApiField
  name="spec"
  type="[AIGatewayRouteSpec](#github-com-envoyproxy-ai-gateway-api-v1beta1-aigatewayroutespec)"
  required="true"
  description="Spec defines the details of the AIGatewayRoute."
/><ApiField
  name="status"
  type="[AIGatewayRouteStatus](#github-com-envoyproxy-ai-gateway-api-v1beta1-aigatewayroutestatus)"
  required="true"
  description="Status defines the status details of the AIGatewayRoute."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-aigatewayroutelist">AIGatewayRouteList</a>




AIGatewayRouteList contains a list of AIGatewayRoute.

##### Fields

<ApiField
  name="apiVersion"
  type="String"
  required="true"
  description="We are on version <code>aigateway.envoyproxy.io/v1beta1</code> of the API."
/>

<ApiField
  name="kind"
  type="String"
  required="true"
  description="This is a <code>AIGatewayRouteList</code> resource"
/>

<ApiField
  name="metadata"
  type="[ListMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.29/#listmeta-v1-meta)"
  required="true"
  description="Refer to Kubernetes API documentation for fields of `metadata`."
/><ApiField
  name="items"
  type="[AIGatewayRoute](#github-com-envoyproxy-ai-gateway-api-v1beta1-aigatewayroute) array"
  required="true"
  description=""
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-aiservicebackend">AIServiceBackend</a>



**Appears in:**
- [AIServiceBackendList](#github-com-envoyproxy-ai-gateway-api-v1beta1-aiservicebackendlist)

AIServiceBackend is a resource that represents a single backend for AIGatewayRoute.
A backend is a service that handles traffic with a concrete API specification.

A AIServiceBackend is "attached" to a Backend which is either a k8s Service or a Backend resource of the Envoy Gateway.

When a backend with an attached AIServiceBackend is used as a routing target in the AIGatewayRoute (more precisely, the
HTTPRouteSpec defined in the AIGatewayRoute), the ai-gateway will generate the necessary configuration to do
the backend specific logic in the final HTTPRoute.

##### Fields

<ApiField
  name="apiVersion"
  type="String"
  required="true"
  description="We are on version <code>aigateway.envoyproxy.io/v1beta1</code> of the API."
/>

<ApiField
  name="kind"
  type="String"
  required="true"
  description="This is a <code>AIServiceBackend</code> resource"
/>

<ApiField
  name="metadata"
  type="[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.29/#objectmeta-v1-meta)"
  required="true"
  description="Refer to Kubernetes API documentation for fields of `metadata`."
/><ApiField
  name="spec"
  type="[AIServiceBackendSpec](#github-com-envoyproxy-ai-gateway-api-v1beta1-aiservicebackendspec)"
  required="true"
  description="Spec defines the details of AIServiceBackend."
/><ApiField
  name="status"
  type="[AIServiceBackendStatus](#github-com-envoyproxy-ai-gateway-api-v1beta1-aiservicebackendstatus)"
  required="true"
  description="Status defines the status details of the AIServiceBackend."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-aiservicebackendlist">AIServiceBackendList</a>




AIServiceBackendList contains a list of AIServiceBackends.

##### Fields

<ApiField
  name="apiVersion"
  type="String"
  required="true"
  description="We are on version <code>aigateway.envoyproxy.io/v1beta1</code> of the API."
/>

<ApiField
  name="kind"
  type="String"
  required="true"
  description="This is a <code>AIServiceBackendList</code> resource"
/>

<ApiField
  name="metadata"
  type="[ListMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.29/#listmeta-v1-meta)"
  required="true"
  description="Refer to Kubernetes API documentation for fields of `metadata`."
/><ApiField
  name="items"
  type="[AIServiceBackend](#github-com-envoyproxy-ai-gateway-api-v1beta1-aiservicebackend) array"
  required="true"
  description=""
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicy">BackendSecurityPolicy</a>



**Appears in:**
- [BackendSecurityPolicyList](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicylist)

BackendSecurityPolicy specifies configuration for authentication and authorization rules on the traffic
exiting the gateway to the backend.

##### Fields

<ApiField
  name="apiVersion"
  type="String"
  required="true"
  description="We are on version <code>aigateway.envoyproxy.io/v1beta1</code> of the API."
/>

<ApiField
  name="kind"
  type="String"
  required="true"
  description="This is a <code>BackendSecurityPolicy</code> resource"
/>

<ApiField
  name="metadata"
  type="[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.29/#objectmeta-v1-meta)"
  required="true"
  description="Refer to Kubernetes API documentation for fields of `metadata`."
/><ApiField
  name="spec"
  type="[BackendSecurityPolicySpec](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyspec)"
  required="true"
  description=""
/><ApiField
  name="status"
  type="[BackendSecurityPolicyStatus](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicystatus)"
  required="true"
  description="Status defines the status details of the BackendSecurityPolicy."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicylist">BackendSecurityPolicyList</a>




BackendSecurityPolicyList contains a list of BackendSecurityPolicy

##### Fields

<ApiField
  name="apiVersion"
  type="String"
  required="true"
  description="We are on version <code>aigateway.envoyproxy.io/v1beta1</code> of the API."
/>

<ApiField
  name="kind"
  type="String"
  required="true"
  description="This is a <code>BackendSecurityPolicyList</code> resource"
/>

<ApiField
  name="metadata"
  type="[ListMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.29/#listmeta-v1-meta)"
  required="true"
  description="Refer to Kubernetes API documentation for fields of `metadata`."
/><ApiField
  name="items"
  type="[BackendSecurityPolicy](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicy) array"
  required="true"
  description=""
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-gatewayconfig">GatewayConfig</a>



**Appears in:**
- [GatewayConfigList](#github-com-envoyproxy-ai-gateway-api-v1beta1-gatewayconfiglist)

GatewayConfig provides configuration for the AI Gateway external processor
container that is deployed alongside the Gateway.

A GatewayConfig is referenced by a Gateway via the annotation
"aigateway.envoyproxy.io/gateway-config". The GatewayConfig must be in the
same namespace as the Gateway that references it.

This allows gateway-level configuration of the external processor, including
environment variables (e.g., for tracing configuration) and resource requirements.

Multiple Gateways can reference the same GatewayConfig to share configuration.

Environment Variable Precedence:
When merging environment variables, the following precedence applies (highest to lowest):
 1. GatewayConfig.Spec.ExtProc.Kubernetes.Env (this resource)
 2. Global controller flags (extProcExtraEnvVars)

If the same environment variable name exists in both sources, the GatewayConfig
value takes precedence.

##### Fields

<ApiField
  name="apiVersion"
  type="String"
  required="true"
  description="We are on version <code>aigateway.envoyproxy.io/v1beta1</code> of the API."
/>

<ApiField
  name="kind"
  type="String"
  required="true"
  description="This is a <code>GatewayConfig</code> resource"
/>

<ApiField
  name="metadata"
  type="[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.29/#objectmeta-v1-meta)"
  required="true"
  description="Refer to Kubernetes API documentation for fields of `metadata`."
/><ApiField
  name="spec"
  type="[GatewayConfigSpec](#github-com-envoyproxy-ai-gateway-api-v1beta1-gatewayconfigspec)"
  required="true"
  description="Spec defines the configuration for the external processor."
/><ApiField
  name="status"
  type="[GatewayConfigStatus](#github-com-envoyproxy-ai-gateway-api-v1beta1-gatewayconfigstatus)"
  required="true"
  description="Status defines the status of the GatewayConfig."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-gatewayconfiglist">GatewayConfigList</a>




GatewayConfigList contains a list of GatewayConfig.

##### Fields

<ApiField
  name="apiVersion"
  type="String"
  required="true"
  description="We are on version <code>aigateway.envoyproxy.io/v1beta1</code> of the API."
/>

<ApiField
  name="kind"
  type="String"
  required="true"
  description="This is a <code>GatewayConfigList</code> resource"
/>

<ApiField
  name="metadata"
  type="[ListMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.29/#listmeta-v1-meta)"
  required="true"
  description="Refer to Kubernetes API documentation for fields of `metadata`."
/><ApiField
  name="items"
  type="[GatewayConfig](#github-com-envoyproxy-ai-gateway-api-v1beta1-gatewayconfig) array"
  required="true"
  description=""
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-mcproute">MCPRoute</a>



**Appears in:**
- [MCPRouteList](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcproutelist)

MCPRoute defines how to route MCP requests to the backend MCP servers.

This serves as a way to define a "unified" AI API for a Gateway which allows downstream
clients to use a single schema API to interact with multiple MCP backends.

##### Fields

<ApiField
  name="apiVersion"
  type="String"
  required="true"
  description="We are on version <code>aigateway.envoyproxy.io/v1beta1</code> of the API."
/>

<ApiField
  name="kind"
  type="String"
  required="true"
  description="This is a <code>MCPRoute</code> resource"
/>

<ApiField
  name="metadata"
  type="[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.29/#objectmeta-v1-meta)"
  required="true"
  description="Refer to Kubernetes API documentation for fields of `metadata`."
/><ApiField
  name="spec"
  type="[MCPRouteSpec](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcproutespec)"
  required="true"
  description="Spec defines the details of the MCPRoute."
/><ApiField
  name="status"
  type="[MCPRouteStatus](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcproutestatus)"
  required="true"
  description="Status defines the status details of the MCPRoute."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-mcproutelist">MCPRouteList</a>




MCPRouteList contains a list of MCPRoute.

##### Fields

<ApiField
  name="apiVersion"
  type="String"
  required="true"
  description="We are on version <code>aigateway.envoyproxy.io/v1beta1</code> of the API."
/>

<ApiField
  name="kind"
  type="String"
  required="true"
  description="This is a <code>MCPRouteList</code> resource"
/>

<ApiField
  name="metadata"
  type="[ListMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.29/#listmeta-v1-meta)"
  required="true"
  description="Refer to Kubernetes API documentation for fields of `metadata`."
/><ApiField
  name="items"
  type="[MCPRoute](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcproute) array"
  required="true"
  description=""
/>


## Supporting Types

### Available Types
- [AIGatewayRouteRule](#github-com-envoyproxy-ai-gateway-api-v1beta1-aigatewayrouterule)
- [AIGatewayRouteRuleBackendRef](#github-com-envoyproxy-ai-gateway-api-v1beta1-aigatewayrouterulebackendref)
- [AIGatewayRouteRuleMatch](#github-com-envoyproxy-ai-gateway-api-v1beta1-aigatewayrouterulematch)
- [AIGatewayRouteSpec](#github-com-envoyproxy-ai-gateway-api-v1beta1-aigatewayroutespec)
- [AIGatewayRouteStatus](#github-com-envoyproxy-ai-gateway-api-v1beta1-aigatewayroutestatus)
- [AIServiceBackendSpec](#github-com-envoyproxy-ai-gateway-api-v1beta1-aiservicebackendspec)
- [AIServiceBackendStatus](#github-com-envoyproxy-ai-gateway-api-v1beta1-aiservicebackendstatus)
- [APISchema](#github-com-envoyproxy-ai-gateway-api-v1beta1-apischema)
- [AWSCredentialsFile](#github-com-envoyproxy-ai-gateway-api-v1beta1-awscredentialsfile)
- [AWSOIDCExchangeToken](#github-com-envoyproxy-ai-gateway-api-v1beta1-awsoidcexchangetoken)
- [AzureOIDCExchangeToken](#github-com-envoyproxy-ai-gateway-api-v1beta1-azureoidcexchangetoken)
- [BackendSecurityPolicyAPIKey](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyapikey)
- [BackendSecurityPolicyAWSCredentials](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyawscredentials)
- [BackendSecurityPolicyAnthropicAPIKey](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyanthropicapikey)
- [BackendSecurityPolicyAzureAPIKey](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyazureapikey)
- [BackendSecurityPolicyAzureCredentials](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyazurecredentials)
- [BackendSecurityPolicyCredentialOverride](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicycredentialoverride)
- [BackendSecurityPolicyGCPCredentials](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicygcpcredentials)
- [BackendSecurityPolicyOIDC](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyoidc)
- [BackendSecurityPolicyOpenAICredentials](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyopenaicredentials)
- [BackendSecurityPolicySPIFFEJWTSVID](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyspiffejwtsvid)
- [BackendSecurityPolicySpec](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyspec)
- [BackendSecurityPolicyStatus](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicystatus)
- [BackendSecurityPolicyType](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicytype)
- [CredentialOverrideFromDynamicMetadata](#github-com-envoyproxy-ai-gateway-api-v1beta1-credentialoverridefromdynamicmetadata)
- [CredentialOverrideFromRequestHeaders](#github-com-envoyproxy-ai-gateway-api-v1beta1-credentialoverridefromrequestheaders)
- [GCPCredentialsFile](#github-com-envoyproxy-ai-gateway-api-v1beta1-gcpcredentialsfile)
- [GCPOIDCExchangeToken](#github-com-envoyproxy-ai-gateway-api-v1beta1-gcpoidcexchangetoken)
- [GCPServiceAccountImpersonationConfig](#github-com-envoyproxy-ai-gateway-api-v1beta1-gcpserviceaccountimpersonationconfig)
- [GCPWorkloadIdentityFederationConfig](#github-com-envoyproxy-ai-gateway-api-v1beta1-gcpworkloadidentityfederationconfig)
- [GatewayConfigExtProc](#github-com-envoyproxy-ai-gateway-api-v1beta1-gatewayconfigextproc)
- [GatewayConfigForwardProxy](#github-com-envoyproxy-ai-gateway-api-v1beta1-gatewayconfigforwardproxy)
- [GatewayConfigSpec](#github-com-envoyproxy-ai-gateway-api-v1beta1-gatewayconfigspec)
- [GatewayConfigStatus](#github-com-envoyproxy-ai-gateway-api-v1beta1-gatewayconfigstatus)
- [HTTPBodyField](#github-com-envoyproxy-ai-gateway-api-v1beta1-httpbodyfield)
- [HTTPBodyMutation](#github-com-envoyproxy-ai-gateway-api-v1beta1-httpbodymutation)
- [HTTPHeaderMutation](#github-com-envoyproxy-ai-gateway-api-v1beta1-httpheadermutation)
- [HTTPHeaderValueFilter](#github-com-envoyproxy-ai-gateway-api-v1beta1-httpheadervaluefilter)
- [HTTPHeaderValueFilterMode](#github-com-envoyproxy-ai-gateway-api-v1beta1-httpheadervaluefiltermode)
- [JWKS](#github-com-envoyproxy-ai-gateway-api-v1beta1-jwks)
- [JWTSource](#github-com-envoyproxy-ai-gateway-api-v1beta1-jwtsource)
- [LLMRequestCost](#github-com-envoyproxy-ai-gateway-api-v1beta1-llmrequestcost)
- [LLMRequestCostType](#github-com-envoyproxy-ai-gateway-api-v1beta1-llmrequestcosttype)
- [MCPAuthorizationSource](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcpauthorizationsource)
- [MCPAuthorizationTarget](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcpauthorizationtarget)
- [MCPBackendAPIKey](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcpbackendapikey)
- [MCPBackendAPIKeyInjectionPolicy](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcpbackendapikeyinjectionpolicy)
- [MCPBackendSecurityPolicy](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcpbackendsecuritypolicy)
- [MCPBackendSelector](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcpbackendselector)
- [MCPBackendSelectorRule](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcpbackendselectorrule)
- [MCPHeaderForward](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcpheaderforward)
- [MCPPromptFilter](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcppromptfilter)
- [MCPRouteAuthorization](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcprouteauthorization)
- [MCPRouteAuthorizationRule](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcprouteauthorizationrule)
- [MCPRouteBackendRef](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcproutebackendref)
- [MCPRouteBackendTrafficPolicy](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcproutebackendtrafficpolicy)
- [MCPRouteOAuth](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcprouteoauth)
- [MCPRoutePrefixMode](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcprouteprefixmode)
- [MCPRouteSecurityPolicy](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcproutesecuritypolicy)
- [MCPRouteSpec](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcproutespec)
- [MCPRouteStatus](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcproutestatus)
- [MCPToolFilter](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcptoolfilter)
- [OpenAISubjectToken](#github-com-envoyproxy-ai-gateway-api-v1beta1-openaisubjecttoken)
- [OpenAIWorkloadIdentityFederationConfig](#github-com-envoyproxy-ai-gateway-api-v1beta1-openaiworkloadidentityfederationconfig)
- [ProtectedResourceMetadata](#github-com-envoyproxy-ai-gateway-api-v1beta1-protectedresourcemetadata)
- [ToolCall](#github-com-envoyproxy-ai-gateway-api-v1beta1-toolcall)
- [VersionedAPISchema](#github-com-envoyproxy-ai-gateway-api-v1beta1-versionedapischema)

### Type Definitions
#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-aigatewayrouterule">AIGatewayRouteRule</a>



**Appears in:**
- [AIGatewayRouteSpec](#github-com-envoyproxy-ai-gateway-api-v1beta1-aigatewayroutespec)

AIGatewayRouteRule is a rule that defines the routing behavior of the AIGatewayRoute.

##### Fields



<ApiField
  name="name"
  type="[SectionName](#sigs-k8s-io-gateway-api-apis-v1-sectionname)"
  required="false"
  description="Name is the name of the route rule. This name must be unique within the route.<br />When specified, it is copied to the generated HTTPRoute rule name."
/><ApiField
  name="backendRefs"
  type="[AIGatewayRouteRuleBackendRef](#github-com-envoyproxy-ai-gateway-api-v1beta1-aigatewayrouterulebackendref) array"
  required="false"
  description="BackendRefs is the list of backends that this rule will route the traffic to.<br />Each backend can have a weight that determines the traffic distribution.<br />The namespace of each backend defaults to the same namespace as the AIGatewayRoute when not specified.<br />Cross-namespace references are supported by specifying the namespace field.<br />When a namespace different than the AIGatewayRoute's namespace is specified,<br />a ReferenceGrant object is required in the referent namespace to allow that<br />namespace's owner to accept the reference.<br />BackendRefs can reference either AIServiceBackend resources (default) or InferencePool resources<br />from the Gateway API Inference Extension. When referencing InferencePool resources:<br />- Only one InferencePool backend is allowed per rule<br />- Cannot mix InferencePool with AIServiceBackend references in the same rule<br />- Fallback behavior is handled by the InferencePool's endpoint picker<br />For AIServiceBackend references, you can achieve fallback behavior by configuring multiple backends<br />combined with the BackendTrafficPolicy of Envoy Gateway.<br />Please refer to https://gateway.envoyproxy.io/docs/tasks/traffic/failover/ as well as<br />https://gateway.envoyproxy.io/docs/tasks/traffic/retry/."
/><ApiField
  name="matches"
  type="[AIGatewayRouteRuleMatch](#github-com-envoyproxy-ai-gateway-api-v1beta1-aigatewayrouterulematch) array"
  required="false"
  description="Matches is the list of AIGatewayRouteMatch that this rule will match the traffic to.<br />This is a subset of the HTTPRouteMatch in the Gateway API. See for the details:<br />https://gateway-api.sigs.k8s.io/reference/spec/#gateway.networking.k8s.io%2fv1.HTTPRouteMatch"
/><ApiField
  name="timeouts"
  type="[HTTPRouteTimeouts](https://gateway-api.sigs.k8s.io/reference/spec/?h=httproutetimeouts#httproutetimeouts)"
  required="false"
  description="Timeouts defines the timeouts that can be configured for an HTTP request.<br />If this field is not set, or the timeout.requestTimeout is nil, Envoy AI Gateway defaults to<br />set 60s for the request timeout as opposed to 15s of the Envoy Gateway's default value.<br />For streaming responses (like chat completions with stream=true), consider setting<br />longer timeouts as the response may take time until the completion. Timeouts.Request<br />acts as the maximum total time the gateway will wait for the entire response,<br />including all streamed chunks."
/><ApiField
  name="streamIdleTimeout"
  type="[Duration](https://gateway-api.sigs.k8s.io/reference/spec/#gateway.networking.k8s.io/v1.Duration)"
  required="false"
  description="StreamIdleTimeout is the maximum time Envoy will wait without receiving any bytes from the upstream.<br />If the timer fires before the first response byte arrives, Envoy resets the upstream stream and a<br />retry policy can fall over to the next backend. If it fires mid-stream after<br />bytes have already arrived, the stream is cut and the client receives a 504.<br />The AI Gateway extension server sets route.retry_policy.per_try_idle_timeout to this value on<br />every xDS route generated from this rule before it is sent to the data plane.<br />Pair this field with Timeouts.Request, which acts as the overall deadline.<br />If this field is not set, no per-try idle timeout is applied."
/><ApiField
  name="modelsOwnedBy"
  type="string"
  required="false"
  defaultValue="Envoy AI Gateway"
  description="ModelsOwnedBy represents the owner of the running models serving by the backends,<br />which will be exported as the field of `OwnedBy` in openai-compatible API `/models`.<br />This is used only when this rule contains `x-ai-eg-model` in its header matching<br />where the header value will be recognized as a `model` in `/models` endpoint.<br />All the matched models will share the same owner.<br />Default to `Envoy AI Gateway` if not set."
/><ApiField
  name="modelsCreatedAt"
  type="[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.29/#time-v1-meta)"
  required="false"
  description="ModelsCreatedAt represents the creation timestamp of the running models serving by the backends,<br />which will be exported as the field of `Created` in openai-compatible API `/models`.<br />It follows the format of RFC 3339, for example `2024-05-21T10:00:00Z`.<br />This is used only when this rule contains `x-ai-eg-model` in its header matching<br />where the header value will be recognized as a `model` in `/models` endpoint.<br />All the matched models will share the same creation time.<br />Default to the creation timestamp of the AIGatewayRoute if not set."
/><ApiField
  name="excludeFromModelsEndpoint"
  type="boolean"
  required="false"
  description="ExcludeFromModelsEndpoint prevents models matched by this rule from being returned by the<br />OpenAI-compatible `/models` endpoint. Requests still match this rule and apply its<br />configured transformations, including model name overrides.<br />This is useful for internal or backwards-compatible aliases, as well as duplicate model<br />definitions with different schemas."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-aigatewayrouterulebackendref">AIGatewayRouteRuleBackendRef</a>



**Appears in:**
- [AIGatewayRouteRule](#github-com-envoyproxy-ai-gateway-api-v1beta1-aigatewayrouterule)

AIGatewayRouteRuleBackendRef is a reference to a backend with a weight.
It can reference either an AIServiceBackend or an InferencePool resource.

##### Fields



<ApiField
  name="name"
  type="string"
  required="true"
  description="Name is the name of the backend resource.<br />When Group and Kind are not specified, this refers to an AIServiceBackend.<br />When Group and Kind are specified, this refers to the resource of the specified type."
/><ApiField
  name="namespace"
  type="[Namespace](https://gateway-api.sigs.k8s.io/reference/spec/?h=httproutetimeouts#namespace)"
  required="false"
  description="Namespace is the namespace of the backend resource.<br />When unspecified (or empty string), this refers to the local namespace of the AIGatewayRoute.<br />Note that when a namespace different than the local namespace is specified,<br />a ReferenceGrant object is required in the referent namespace to allow that<br />namespace's owner to accept the reference. See the ReferenceGrant<br />documentation for details."
/><ApiField
  name="group"
  type="string"
  required="false"
  description="Group is the group of the backend resource.<br />When not specified, defaults to aigateway.envoyproxy.io (AIServiceBackend).<br />Currently, only `inference.networking.k8s.io` is supported for InferencePool resources."
/><ApiField
  name="kind"
  type="string"
  required="false"
  description="Kind is the kind of the backend resource.<br />When not specified, defaults to AIServiceBackend.<br />Currently, only `InferencePool` is supported when Group is specified."
/><ApiField
  name="modelNameOverride"
  type="string"
  required="false"
  description="Name of the model in the backend. If provided this will override the name provided in the request.<br />This field is ignored when referencing InferencePool resources."
/><ApiField
  name="headerMutation"
  type="[HTTPHeaderMutation](#github-com-envoyproxy-ai-gateway-api-v1beta1-httpheadermutation)"
  required="false"
  description="HeaderMutation defines the request header mutation to be applied to this backend.<br />When both route-level and backend-level HeaderMutation are defined,<br />route-level takes precedence over backend-level for conflicting operations.<br />This field is ignored when referencing InferencePool resources."
/><ApiField
  name="bodyMutation"
  type="[HTTPBodyMutation](#github-com-envoyproxy-ai-gateway-api-v1beta1-httpbodymutation)"
  required="false"
  description="BodyMutation defines the request body mutation to be applied to this backend.<br />This allows modification of JSON fields in the request body before sending to the backend.<br />When both route-level and backend-level BodyMutation are defined,<br />route-level takes precedence over backend-level for conflicting operations.<br />This field is ignored when referencing InferencePool resources."
/><ApiField
  name="weight"
  type="integer"
  required="false"
  defaultValue="1"
  description="Weight is the weight of the backend. This is exactly the same as the weight in<br />the BackendRef in the Gateway API. See for the details:<br />https://gateway-api.sigs.k8s.io/reference/spec/#gateway.networking.k8s.io%2fv1.BackendRef<br />Default is 1."
/><ApiField
  name="priority"
  type="integer"
  required="false"
  defaultValue="0"
  description="Priority is the priority of the backend. This sets the priority on the underlying endpoints.<br />See: https://www.envoyproxy.io/docs/envoy/latest/intro/arch_overview/upstream/load_balancing/priority<br />Note: A non-zero value overrides the `fallback` property of the underlying Envoy Gateway Backend.<br />With 0, the priority derived from the `fallback` property applies.<br />This field is ignored when referencing InferencePool resources.<br />Valid range is 0 to 128.<br />Default is 0."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-aigatewayrouterulematch">AIGatewayRouteRuleMatch</a>



**Appears in:**
- [AIGatewayRouteRule](#github-com-envoyproxy-ai-gateway-api-v1beta1-aigatewayrouterule)



##### Fields



<ApiField
  name="headers"
  type="[HTTPHeaderMatch](https://gateway-api.sigs.k8s.io/reference/spec/?h=httproutetimeouts#httpheadermatch) array"
  required="false"
  description="Headers specifies HTTP request header matchers. See HeaderMatch in the Gateway API for the details:<br />https://gateway-api.sigs.k8s.io/reference/spec/#gateway.networking.k8s.io%2fv1.HTTPHeaderMatch"
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-aigatewayroutespec">AIGatewayRouteSpec</a>



**Appears in:**
- [AIGatewayRoute](#github-com-envoyproxy-ai-gateway-api-v1beta1-aigatewayroute)

AIGatewayRouteSpec details the AIGatewayRoute configuration.

##### Fields



<ApiField
  name="parentRefs"
  type="[ParentReference](https://gateway-api.sigs.k8s.io/reference/spec/?h=httproutetimeouts#parentreference) array"
  required="false"
  description="ParentRefs are the names of the Gateway resources this AIGatewayRoute is being attached to.<br />Currently, each reference's Kind must be Gateway."
/><ApiField
  name="hostnames"
  type="Hostname array"
  required="false"
  description="Hostnames is a list of hostnames matched against the HTTP Host header to select an AIGatewayRoute<br />used to process the request. This is equivalent to the Hostnames field in the Gateway API HTTPRouteSpec.<br />When specified, the generated HTTPRoute will include these hostnames for hostname-based filtering.<br />See https://gateway-api.sigs.k8s.io/reference/spec/#gateway.networking.k8s.io%2fv1.HTTPRouteSpec<br />for the details of the Hostnames field in the Gateway API."
/><ApiField
  name="rules"
  type="[AIGatewayRouteRule](#github-com-envoyproxy-ai-gateway-api-v1beta1-aigatewayrouterule) array"
  required="true"
  description="Rules is the list of AIGatewayRouteRule that this AIGatewayRoute will match the traffic to.<br />Each rule is a subset of the HTTPRoute in the Gateway API (https://gateway-api.sigs.k8s.io/api-types/httproute/).<br />AI Gateway controller will generate a HTTPRoute based on the configuration given here with the additional<br />modifications to achieve the necessary jobs, notably inserting the AI Gateway filter responsible for<br />the transformation of the request and response, etc.<br />In the matching conditions in the AIGatewayRouteRule, `x-ai-eg-model` header is available<br />if we want to describe the routing behavior based on the model name. The model name is extracted<br />from the request content before the routing decision.<br />How multiple rules are matched is the same as the Gateway API. See for the details:<br />https://gateway-api.sigs.k8s.io/reference/spec/#gateway.networking.k8s.io%2fv1.HTTPRoute<br />At most 15 rules are allowed per AIGatewayRoute, corresponding to the Gateway API's limit on<br />HTTPRoute.spec.rules (one slot is reserved for a controller-injected catch-all rule). To<br />configure more rules on the same Gateway, split them across multiple AIGatewayRoute resources."
/><ApiField
  name="llmRequestCosts"
  type="[LLMRequestCost](#github-com-envoyproxy-ai-gateway-api-v1beta1-llmrequestcost) array"
  required="false"
  description="LLMRequestCosts specifies how to capture the cost of the LLM-related request, notably the token usage.<br />The AI Gateway filter will capture each specified number and store it in the Envoy's dynamic<br />metadata per HTTP request. The namespaced key is `io.envoy.ai_gateway`.<br />These route-level costs override any global defaults defined in GatewayConfig.Spec.GlobalLLMRequestCosts<br />for the same metadataKey. If a metadataKey is not defined in either place, no cost is calculated for it.<br />This allows you to define common cost formulas once at the gateway level (e.g., via GatewayConfig)<br />and only override them in specific routes when needed (e.g., premium routes with different pricing).<br />For example, let's say we have the following LLMRequestCosts configuration:<br />```yaml<br />	llmRequestCosts:<br />	- metadataKey: llm_input_token<br />	  type: InputToken<br />	- metadataKey: llm_output_token<br />	  type: OutputToken<br />	- metadataKey: llm_total_token<br />	  type: TotalToken<br />	- metadataKey: llm_cached_input_token<br />	  type: CachedInputToken<br />- metadataKey: llm_cache_creation_input_token<br />   type: CacheCreationInputToken<br />```<br />Then, with the following BackendTrafficPolicy of Envoy Gateway, you can have three<br />rate limit buckets for each unique x-tenant-id header value. One bucket is for the input token,<br />the other is for the output token, and the last one is for the total token.<br />Each bucket will be reduced by the corresponding token usage captured by the AI Gateway filter.<br />```yaml<br />	apiVersion: gateway.envoyproxy.io/v1alpha1<br />	kind: BackendTrafficPolicy<br />	metadata:<br />	  name: some-example-token-rate-limit<br />	  namespace: default<br />	spec:<br />	  targetRefs:<br />	  - group: gateway.networking.k8s.io<br />	     kind: HTTPRoute<br />	     name: usage-rate-limit<br />	  rateLimit:<br />	    type: Global<br />	    global:<br />	      rules:<br />	        - clientSelectors:<br />	            # Do the rate limiting based on the x-tenant-id header.<br />	            - headers:<br />	                - name: x-tenant-id<br />	                  type: Distinct<br />	          limit:<br />	            # Configures the number of `tokens` allowed per hour.<br />	            requests: 10000<br />	            unit: Hour<br />	          cost:<br />	            request:<br />	              from: Number<br />	              # Setting the request cost to zero allows to only check the rate limit budget,<br />	              # and not consume the budget on the request path.<br />	              number: 0<br />	            # This specifies the cost of the response retrieved from the dynamic metadata set by the AI Gateway filter.<br />	            # The extracted value will be used to consume the rate limit budget, and subsequent requests will be rate limited<br />	            # if the budget is exhausted.<br />	            response:<br />	              from: Metadata<br />	              metadata:<br />	                namespace: io.envoy.ai_gateway<br />	                key: llm_input_token<br />	        - clientSelectors:<br />	            - headers:<br />	                - name: x-tenant-id<br />	                  type: Distinct<br />	          limit:<br />	            requests: 10000<br />	            unit: Hour<br />	          cost:<br />	            request:<br />	              from: Number<br />	              number: 0<br />	            response:<br />	              from: Metadata<br />	              metadata:<br />	                namespace: io.envoy.ai_gateway<br />	                key: llm_output_token<br />	        - clientSelectors:<br />	            - headers:<br />	                - name: x-tenant-id<br />	                  type: Distinct<br />	          limit:<br />	            requests: 10000<br />	            unit: Hour<br />	          cost:<br />	            request:<br />	              from: Number<br />	              number: 0<br />	            response:<br />	              from: Metadata<br />	              metadata:<br />	                namespace: io.envoy.ai_gateway<br />	                key: llm_total_token<br />```<br />Note that when multiple AIGatewayRoute resources are attached to the same Gateway, and<br />different costs are configured for the same metadata key, each route's rule is carried in<br />the filter configuration with the route identity; the data plane selects the matching rule<br />per request (by route), so each route can define its own cost for the same metadata key."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-aigatewayroutestatus">AIGatewayRouteStatus</a>



**Appears in:**
- [AIGatewayRoute](#github-com-envoyproxy-ai-gateway-api-v1beta1-aigatewayroute)

AIGatewayRouteStatus contains the conditions by the reconciliation result.

##### Fields



<ApiField
  name="conditions"
  type="[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.29/#condition-v1-meta) array"
  required="true"
  description="Conditions is the list of conditions by the reconciliation result.<br />Currently, at most one condition is set.<br />Known .status.conditions.type are: `Accepted`, `NotAccepted`."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-aiservicebackendspec">AIServiceBackendSpec</a>



**Appears in:**
- [AIServiceBackend](#github-com-envoyproxy-ai-gateway-api-v1beta1-aiservicebackend)

AIServiceBackendSpec details the AIServiceBackend configuration.

##### Fields



<ApiField
  name="schema"
  type="[VersionedAPISchema](#github-com-envoyproxy-ai-gateway-api-v1beta1-versionedapischema)"
  required="true"
  description="APISchema specifies the API schema of the output format of requests from<br />Envoy that this AIServiceBackend can accept as incoming requests.<br />Based on this schema, the ai-gateway will perform the necessary transformation for<br />the pair of AIGatewayRouteSpec.APISchema and AIServiceBackendSpec.APISchema.<br />This is required to be set."
/><ApiField
  name="backendRef"
  type="[BackendObjectReference](https://gateway-api.sigs.k8s.io/references/spec/#gateway.networking.k8s.io/v1.BackendObjectReference)"
  required="true"
  description="BackendRef is the reference to the Backend resource that this AIServiceBackend corresponds to.<br />A backend must be a Backend resource of Envoy Gateway. Note that k8s Service will be supported<br />as a backend in the future. See https://github.com/envoyproxy/ai-gateway/issues/902 for more details.<br />This is required to be set."
/><ApiField
  name="headerMutation"
  type="[HTTPHeaderMutation](#github-com-envoyproxy-ai-gateway-api-v1beta1-httpheadermutation)"
  required="false"
  description="HeaderMutation defines the mutation of HTTP headers that will be applied to the request<br />before sending it to the backend."
/><ApiField
  name="bodyMutation"
  type="[HTTPBodyMutation](#github-com-envoyproxy-ai-gateway-api-v1beta1-httpbodymutation)"
  required="false"
  description="BodyMutation defines the mutation of HTTP request body JSON fields that will be applied to the request<br />before sending it to the backend."
/><ApiField
  name="headerValueFilters"
  type="[HTTPHeaderValueFilter](#github-com-envoyproxy-ai-gateway-api-v1beta1-httpheadervaluefilter) array"
  required="false"
  description="HeaderValueFilters filter individual values out of multi-valued request headers before sending<br />the request to this backend, so that one value an upstream provider does not accept does not<br />fail the whole request. At most one filter per header name.<br />Only GCPAnthropic and AWSAnthropic backends honor this, and today only for the<br />`anthropic-beta` header — a filter naming any other header is accepted but has no effect.<br />Setting it on a backend with any other schema is rejected.<br />On AWSAnthropic backends, filter values are matched after Anthropic-API-only flag names are<br />rewritten to their Bedrock equivalents (e.g. `advanced-tool-use-2025-11-20` becomes<br />`tool-search-tool-2025-10-19`), so filters must name the Bedrock value. When no `anthropic-beta`<br />filter is configured, AWSAnthropic backends fall back to a built-in list of flags known to be<br />accepted by Bedrock. This fallback is deprecated and will be removed in a future release;<br />configure an `anthropic-beta` filter to opt out of it now."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-aiservicebackendstatus">AIServiceBackendStatus</a>



**Appears in:**
- [AIServiceBackend](#github-com-envoyproxy-ai-gateway-api-v1beta1-aiservicebackend)

AIServiceBackendStatus contains the conditions by the reconciliation result.

##### Fields



<ApiField
  name="conditions"
  type="[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.29/#condition-v1-meta) array"
  required="true"
  description="Conditions is the list of conditions by the reconciliation result.<br />Currently, at most one condition is set.<br />Known .status.conditions.type are: `Accepted`, `NotAccepted`."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-apischema">APISchema</a>

**Underlying type:** string

**Appears in:**
- [VersionedAPISchema](#github-com-envoyproxy-ai-gateway-api-v1beta1-versionedapischema)

APISchema defines the API schema.



##### Possible Values

<ApiField
  name="OpenAI"
  type="enum"
  required="false"
  description="APISchemaOpenAI is the OpenAI schema.<br />https://github.com/openai/openai-openapi<br />"
/><ApiField
  name="Cohere"
  type="enum"
  required="false"
  description="APISchemaCohere is the Cohere schema.<br />https://docs.cohere.com/v2<br />"
/><ApiField
  name="AWSBedrock"
  type="enum"
  required="false"
  description="APISchemaAWSBedrock is the AWS Bedrock schema.<br />https://docs.aws.amazon.com/bedrock/latest/APIReference/API_Operations_Amazon_Bedrock_Runtime.html<br />"
/><ApiField
  name="AzureOpenAI"
  type="enum"
  required="false"
  description="APISchemaAzureOpenAI APISchemaAzure is the Azure OpenAI schema.<br />https://learn.microsoft.com/en-us/azure/ai-services/openai/reference#api-specs<br />"
/><ApiField
  name="GCPVertexAI"
  type="enum"
  required="false"
  description="APISchemaGCPVertexAI is the schema followed by Gemini models hosted on GCP's Vertex AI platform.<br />Note: Using this schema requires a BackendSecurityPolicy to be configured and attached,<br />as the transformation will use the gcp-region and project-name from the BackendSecurityPolicy.<br />https://cloud.google.com/vertex-ai/docs/reference/rest/v1/projects.locations.endpoints/generateContent?hl=en<br />"
/><ApiField
  name="GCPAnthropic"
  type="enum"
  required="false"
  description="APISchemaGCPAnthropic is the schema for Anthropic models hosted on GCP's Vertex AI platform.<br />Returns native Anthropic format responses for seamless integration.<br />https://docs.anthropic.com/en/api/claude-on-vertex-ai<br />"
/><ApiField
  name="Anthropic"
  type="enum"
  required="false"
  description="APISchemaAnthropic is the native Anthropic API schema.<br />https://docs.claude.com/en/home<br />"
/><ApiField
  name="AWSAnthropic"
  type="enum"
  required="false"
  description="APISchemaAWSAnthropic is the schema for Anthropic models hosted on AWS Bedrock.<br />Uses the native Anthropic Messages API format for requests and responses.<br />When used with /v1/chat/completions endpoint, translates OpenAI format to Anthropic.<br />When used with /v1/messages endpoint, passes through native Anthropic format.<br />https://aws.amazon.com/bedrock/anthropic/<br />https://docs.claude.com/en/api/claude-on-amazon-bedrock<br />"
/><ApiField
  name="AWSOpenAI"
  type="enum"
  required="false"
  description="APISchemaAWSOpenAI is the OpenAI-compatible API schema provided by AWS.<br />"
/><ApiField
  name="TypeSafe"
  type="enum"
  required="false"
  description="APISchemaTypeSafe is the native TypeSafe AI schema used by the Jev System One model.<br />Requests to /v1/systemone are passed through unchanged, and the version defaults to v1.<br />https://docs.typesafe.ai/api.md<br />"
/>
#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-awscredentialsfile">AWSCredentialsFile</a>



**Appears in:**
- [BackendSecurityPolicyAWSCredentials](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyawscredentials)

AWSCredentialsFile specifies the credentials file to use for the AWS provider.
Envoy reads the secret file, and the profile to use is specified by the Profile field.

##### Fields



<ApiField
  name="secretRef"
  type="[SecretObjectReference](https://gateway-api.sigs.k8s.io/references/spec/#gateway.networking.k8s.io/v1.SecretObjectReference)"
  required="true"
  description="SecretRef is the reference to the credential file.<br />The secret should contain the AWS credentials file keyed on `credentials`."
/><ApiField
  name="profile"
  type="string"
  required="true"
  defaultValue="default"
  description="Profile is the profile to use in the credentials file."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-awsoidcexchangetoken">AWSOIDCExchangeToken</a>



**Appears in:**
- [BackendSecurityPolicyAWSCredentials](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyawscredentials)

AWSOIDCExchangeToken specifies credentials to obtain oidc token from a sso server.
For AWS, the controller will query STS to obtain AWS AccessKeyId, SecretAccessKey, and SessionToken,
and store them in a temporary credentials file.

##### Fields



<ApiField
  name="oidc"
  type="[OIDC](https://gateway.envoyproxy.io/docs/api/extension_types/#oidc)"
  required="true"
  description="OIDC is used to obtain oidc tokens via an SSO server which will be used to exchange for provider credentials."
/><ApiField
  name="grantType"
  type="string"
  required="false"
  description="GrantType is the method application gets access token."
/><ApiField
  name="aud"
  type="string"
  required="false"
  description="Aud defines the audience that this ID Token is intended for."
/><ApiField
  name="awsRoleArn"
  type="string"
  required="true"
  description="AwsRoleArn is the AWS IAM Role with the permission to use specific resources in AWS account<br />which maps to the temporary AWS security credentials exchanged using the authentication token issued by OIDC provider."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-azureoidcexchangetoken">AzureOIDCExchangeToken</a>



**Appears in:**
- [BackendSecurityPolicyAzureCredentials](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyazurecredentials)

AzureOIDCExchangeToken specifies credentials to obtain oidc token from a sso server.
For Azure, the controller will query Azure Entra ID to get an Azure Access Token,
and store them in a secret.

##### Fields



<ApiField
  name="oidc"
  type="[OIDC](https://gateway.envoyproxy.io/docs/api/extension_types/#oidc)"
  required="true"
  description="OIDC is used to obtain oidc tokens via an SSO server which will be used to exchange for provider credentials."
/><ApiField
  name="grantType"
  type="string"
  required="false"
  description="GrantType is the method application gets access token."
/><ApiField
  name="aud"
  type="string"
  required="false"
  description="Aud defines the audience that this ID Token is intended for."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyapikey">BackendSecurityPolicyAPIKey</a>



**Appears in:**
- [BackendSecurityPolicySpec](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyspec)

BackendSecurityPolicyAPIKey specifies the API key.

##### Fields



<ApiField
  name="secretRef"
  type="[SecretObjectReference](https://gateway-api.sigs.k8s.io/references/spec/#gateway.networking.k8s.io/v1.SecretObjectReference)"
  required="true"
  description="SecretRef is the reference to the secret containing the API key.<br />ai-gateway must be given the permission to read this secret.<br />The key of the secret should be `apiKey`."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyawscredentials">BackendSecurityPolicyAWSCredentials</a>



**Appears in:**
- [BackendSecurityPolicySpec](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyspec)

BackendSecurityPolicyAWSCredentials contains the supported authentication mechanisms to access AWS.

When neither CredentialsFile nor OIDCExchangeToken is specified, the AWS SDK's default credential chain
will be used. This automatically supports various authentication methods in the following order:
 1. Environment variables (AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY, AWS_SESSION_TOKEN)
 2. EKS Pod Identity - automatically rotates credentials for pods in EKS clusters
 3. IAM Roles for Service Accounts (IRSA) - injects credentials via mounted service account tokens
 4. EC2 instance metadata (IAM instance roles)
 5. ECS task roles

The default credential chain is recommended for Kubernetes deployments as it supports automatic
credential rotation without manual configuration. Credentials are refreshed automatically when
they approach expiration (typically hourly for IRSA and Pod Identity).

##### Fields



<ApiField
  name="region"
  type="string"
  required="true"
  description="Region specifies the AWS region associated with the policy."
/><ApiField
  name="credentialsFile"
  type="[AWSCredentialsFile](#github-com-envoyproxy-ai-gateway-api-v1beta1-awscredentialsfile)"
  required="false"
  description="CredentialsFile specifies the credentials file to use for the AWS provider.<br />When specified, this takes precedence over the default credential chain."
/><ApiField
  name="oidcExchangeToken"
  type="[AWSOIDCExchangeToken](#github-com-envoyproxy-ai-gateway-api-v1beta1-awsoidcexchangetoken)"
  required="false"
  description="OIDCExchangeToken specifies the oidc configurations used to obtain an oidc token. The oidc token will be<br />used to obtain temporary credentials to access AWS.<br />When specified, this takes precedence over the default credential chain."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyanthropicapikey">BackendSecurityPolicyAnthropicAPIKey</a>



**Appears in:**
- [BackendSecurityPolicySpec](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyspec)

BackendSecurityPolicyAnthropicAPIKey specifies the Anthropic API key.

##### Fields



<ApiField
  name="secretRef"
  type="[SecretObjectReference](https://gateway-api.sigs.k8s.io/references/spec/#gateway.networking.k8s.io/v1.SecretObjectReference)"
  required="true"
  description="SecretRef is the reference to the secret containing the Anthropic API key.<br />ai-gateway must be given the permission to read this secret.<br />The key of the secret should be `apiKey`."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyazureapikey">BackendSecurityPolicyAzureAPIKey</a>



**Appears in:**
- [BackendSecurityPolicySpec](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyspec)

BackendSecurityPolicyAzureAPIKey specifies the Azure OpenAI API key.

##### Fields



<ApiField
  name="secretRef"
  type="[SecretObjectReference](https://gateway-api.sigs.k8s.io/references/spec/#gateway.networking.k8s.io/v1.SecretObjectReference)"
  required="true"
  description="SecretRef is the reference to the secret containing the Azure API key.<br />ai-gateway must be given the permission to read this secret.<br />The key of the secret should be `apiKey`."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyazurecredentials">BackendSecurityPolicyAzureCredentials</a>



**Appears in:**
- [BackendSecurityPolicySpec](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyspec)

BackendSecurityPolicyAzureCredentials contains the supported authentication mechanisms to access Azure.
Only one of ClientSecretRef or OIDCExchangeToken must be specified. Credentials will not be generated if
neither are set.

##### Fields



<ApiField
  name="clientID"
  type="string"
  required="true"
  description="ClientID is a unique identifier for an application in Azure."
/><ApiField
  name="tenantID"
  type="string"
  required="true"
  description="TenantId is a unique identifier for an Azure Active Directory instance."
/><ApiField
  name="clientSecretRef"
  type="[SecretObjectReference](https://gateway-api.sigs.k8s.io/references/spec/#gateway.networking.k8s.io/v1.SecretObjectReference)"
  required="false"
  description="ClientSecretRef is the reference to the secret containing the Azure client secret.<br />ai-gateway must be given the permission to read this secret.<br />The key of secret should be `client-secret`."
/><ApiField
  name="oidcExchangeToken"
  type="[AzureOIDCExchangeToken](#github-com-envoyproxy-ai-gateway-api-v1beta1-azureoidcexchangetoken)"
  required="false"
  description="OIDCExchangeToken specifies the oidc configurations used to obtain an oidc token. The oidc token will be<br />used to obtain temporary credentials to access Azure."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicycredentialoverride">BackendSecurityPolicyCredentialOverride</a>



**Appears in:**
- [BackendSecurityPolicySpec](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyspec)

BackendSecurityPolicyCredentialOverride configures per-request credential sourcing.
A trusted upstream filter (ext_authz or a preceding ext_proc) resolves the caller's
credential and delivers it via one of the two sources below.
Exactly one source must be configured.

##### Fields



<ApiField
  name="fromRequestHeaders"
  type="[CredentialOverrideFromRequestHeaders](#github-com-envoyproxy-ai-gateway-api-v1beta1-credentialoverridefromrequestheaders)"
  required="false"
  description="FromRequestHeaders sources the credential from a request header injected by a trusted<br />ingress filter. The gateway strips the header before forwarding to the upstream backend.<br />Because any client can set request headers, this source is only safe when a trusted filter<br />removes any client-supplied copy and writes the canonical value."
/><ApiField
  name="fromDynamicMetadata"
  type="[CredentialOverrideFromDynamicMetadata](#github-com-envoyproxy-ai-gateway-api-v1beta1-credentialoverridefromdynamicmetadata)"
  required="false"
  description="FromDynamicMetadata sources the credential from Envoy dynamic metadata set by a trusted<br />filter (e.g. ext_authz). Metadata cannot be forged by the client and is the preferred source."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicygcpcredentials">BackendSecurityPolicyGCPCredentials</a>



**Appears in:**
- [BackendSecurityPolicySpec](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyspec)

BackendSecurityPolicyGCPCredentials contains the supported authentication mechanisms to access GCP.

When neither CredentialsFile nor WorkloadIdentityFederationConfig is specified, Application Default
Credentials (ADC) will be used. This supports GKE Workload Identity, environment variables, and
default service account credentials when running on GCP.

##### Fields



<ApiField
  name="projectName"
  type="string"
  required="true"
  description="ProjectName is the GCP project name."
/><ApiField
  name="region"
  type="string"
  required="true"
  description="Region is the GCP region associated with the policy."
/><ApiField
  name="credentialsFile"
  type="[GCPCredentialsFile](#github-com-envoyproxy-ai-gateway-api-v1beta1-gcpcredentialsfile)"
  required="false"
  description="CredentialsFile specifies the service account credentials file to use for the GCP provider."
/><ApiField
  name="workloadIdentityFederationConfig"
  type="[GCPWorkloadIdentityFederationConfig](#github-com-envoyproxy-ai-gateway-api-v1beta1-gcpworkloadidentityfederationconfig)"
  required="false"
  description="WorkloadIdentityFederationConfig is the configuration for the GCP Workload Identity Federation."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyoidc">BackendSecurityPolicyOIDC</a>



**Appears in:**
- [AWSOIDCExchangeToken](#github-com-envoyproxy-ai-gateway-api-v1beta1-awsoidcexchangetoken)
- [AzureOIDCExchangeToken](#github-com-envoyproxy-ai-gateway-api-v1beta1-azureoidcexchangetoken)
- [GCPOIDCExchangeToken](#github-com-envoyproxy-ai-gateway-api-v1beta1-gcpoidcexchangetoken)
- [OpenAISubjectToken](#github-com-envoyproxy-ai-gateway-api-v1beta1-openaisubjecttoken)

BackendSecurityPolicyOIDC specifies OIDC related fields.

##### Fields



<ApiField
  name="oidc"
  type="[OIDC](https://gateway.envoyproxy.io/docs/api/extension_types/#oidc)"
  required="true"
  description="OIDC is used to obtain oidc tokens via an SSO server which will be used to exchange for provider credentials."
/><ApiField
  name="grantType"
  type="string"
  required="false"
  description="GrantType is the method application gets access token."
/><ApiField
  name="aud"
  type="string"
  required="false"
  description="Aud defines the audience that this ID Token is intended for."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyopenaicredentials">BackendSecurityPolicyOpenAICredentials</a>



**Appears in:**
- [BackendSecurityPolicySpec](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyspec)

BackendSecurityPolicyOpenAICredentials contains the supported authentication mechanisms to access OpenAI.

##### Fields



<ApiField
  name="organization"
  type="string"
  required="false"
  description="Organization is the OpenAI organization ID. When set, it is sent in the `OpenAI-Organization` header."
/><ApiField
  name="project"
  type="string"
  required="false"
  description="Project is the OpenAI project ID. When set, it is sent in the `OpenAI-Project` header."
/><ApiField
  name="workloadIdentityFederationConfig"
  type="[OpenAIWorkloadIdentityFederationConfig](#github-com-envoyproxy-ai-gateway-api-v1beta1-openaiworkloadidentityfederationconfig)"
  required="true"
  description="WorkloadIdentityFederationConfig is the configuration for OpenAI Workload Identity Federation."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyspiffejwtsvid">BackendSecurityPolicySPIFFEJWTSVID</a>



**Appears in:**
- [OpenAISubjectToken](#github-com-envoyproxy-ai-gateway-api-v1beta1-openaisubjecttoken)

BackendSecurityPolicySPIFFEJWTSVID specifies how to obtain a JWT-SVID from the SPIFFE Workload API.

##### Fields



<ApiField
  name="audience"
  type="string"
  required="true"
  description="Audience is the audience (`aud` claim) of the requested JWT-SVID. The token exchange endpoint<br />validates it, so it must match the audience that endpoint expects, e.g. the audience configured<br />for the OpenAI Workload Identity Provider."
/><ApiField
  name="socketPath"
  type="string"
  required="false"
  description="SocketPath is the address of the SPIFFE Workload API, e.g. `unix:///run/spire/sockets/agent.sock`.<br />When unset, the SPIFFE_ENDPOINT_SOCKET environment variable of the controller is used."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyspec">BackendSecurityPolicySpec</a>



**Appears in:**
- [BackendSecurityPolicy](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicy)

BackendSecurityPolicySpec specifies authentication rules on access the provider from the Gateway.
Only one mechanism to access a backend(s) can be specified.

Only one type of BackendSecurityPolicy can be defined.

##### Fields



<ApiField
  name="targetRefs"
  type="[LocalPolicyTargetReference](https://gateway-api.sigs.k8s.io/reference/spec/#gateway.networking.k8s.io/v1alpha2.LocalPolicyTargetReference) array"
  required="false"
  description="TargetRefs are the names of the AIServiceBackend or InferencePool resources this BackendSecurityPolicy is being attached to.<br />Attaching multiple BackendSecurityPolicies to the same resource is invalid and will result in an error<br />during the reconciliation of the resource."
/><ApiField
  name="type"
  type="[BackendSecurityPolicyType](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicytype)"
  required="true"
  description="Type specifies the type of the backend security policy."
/><ApiField
  name="apiKey"
  type="[BackendSecurityPolicyAPIKey](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyapikey)"
  required="false"
  description="APIKey is a mechanism to access a backend(s). The API key will be injected into the Authorization header."
/><ApiField
  name="awsCredentials"
  type="[BackendSecurityPolicyAWSCredentials](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyawscredentials)"
  required="false"
  description="AWSCredentials is a mechanism to access a backend(s). AWS specific logic will be applied."
/><ApiField
  name="azureAPIKey"
  type="[BackendSecurityPolicyAzureAPIKey](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyazureapikey)"
  required="false"
  description="AzureAPIKey is a mechanism to access Azure OpenAI backend(s). The API key will be injected into the api-key header."
/><ApiField
  name="azureCredentials"
  type="[BackendSecurityPolicyAzureCredentials](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyazurecredentials)"
  required="false"
  description="AzureCredentials is a mechanism to access a backend(s). Azure OpenAI specific logic will be applied."
/><ApiField
  name="gcpCredentials"
  type="[BackendSecurityPolicyGCPCredentials](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicygcpcredentials)"
  required="false"
  description="GCPCredentials is a mechanism to access a backend(s). GCP specific logic will be applied."
/><ApiField
  name="anthropicAPIKey"
  type="[BackendSecurityPolicyAnthropicAPIKey](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyanthropicapikey)"
  required="false"
  description="AnthropicAPIKey is a mechanism to access Anthropic backend(s). The API key will be injected into the `x-api-key` header.<br />https://docs.claude.com/en/api/overview#authentication"
/><ApiField
  name="openAICredentials"
  type="[BackendSecurityPolicyOpenAICredentials](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyopenaicredentials)"
  required="false"
  description="OpenAICredentials is a mechanism to access OpenAI backend(s) without a static API key. The controller<br />exchanges a subject token for a short-lived access token via OpenAI Workload Identity Federation, which is<br />injected into the Authorization header."
/><ApiField
  name="credentialOverride"
  type="[BackendSecurityPolicyCredentialOverride](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicycredentialoverride)"
  required="false"
  description="CredentialOverride, when set, sources the upstream credential per-request instead of using<br />the static credential configured above.<br />For AWSCredentials the credential is the three-part SigV4 input rather than a single string;<br />see the source types for how each carries it."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicystatus">BackendSecurityPolicyStatus</a>



**Appears in:**
- [BackendSecurityPolicy](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicy)

BackendSecurityPolicyStatus contains the conditions by the reconciliation result.

##### Fields



<ApiField
  name="conditions"
  type="[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.29/#condition-v1-meta) array"
  required="true"
  description="Conditions is the list of conditions by the reconciliation result.<br />Currently, at most one condition is set.<br />Known .status.conditions.type are: `Accepted`, `NotAccepted`."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicytype">BackendSecurityPolicyType</a>

**Underlying type:** string

**Appears in:**
- [BackendSecurityPolicySpec](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyspec)

BackendSecurityPolicyType specifies the type of auth mechanism used to access a backend.



##### Possible Values

<ApiField
  name="APIKey"
  type="enum"
  required="false"
  description=""
/><ApiField
  name="AWSCredentials"
  type="enum"
  required="false"
  description=""
/><ApiField
  name="AzureAPIKey"
  type="enum"
  required="false"
  description=""
/><ApiField
  name="AnthropicAPIKey"
  type="enum"
  required="false"
  description=""
/><ApiField
  name="AzureCredentials"
  type="enum"
  required="false"
  description=""
/><ApiField
  name="GCPCredentials"
  type="enum"
  required="false"
  description=""
/><ApiField
  name="OpenAICredentials"
  type="enum"
  required="false"
  description=""
/>
#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-credentialoverridefromdynamicmetadata">CredentialOverrideFromDynamicMetadata</a>



**Appears in:**
- [BackendSecurityPolicyCredentialOverride](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicycredentialoverride)

CredentialOverrideFromDynamicMetadata sources the per-request credential from Envoy
dynamic metadata produced by a trusted filter running earlier in the filter chain.

##### Fields



<ApiField
  name="namespace"
  type="string"
  required="true"
  description="Namespace is the Envoy metadata namespace written by the trusted filter.<br />Example: `envoy.filters.http.ext_authz`<br />List the namespace in the Gateway's GatewayConfig under<br />extProc.metadataForwardingNamespaces. Envoy forwards only the namespaces listed there,<br />and only untyped metadata is read."
/><ApiField
  name="key"
  type="string"
  required="false"
  description="Key is the metadata key within the namespace. Defaults to the x-aigw-* name for the auth type.<br />For every type except AWSCredentials the value must be a string holding the credential.<br />For AWSCredentials it must be a struct, since SigV4 needs three inputs:<br />  accessKeyId<br />  secretAccessKey<br />  sessionToken     (optional; omit for long-lived credentials)<br />Field names are fixed. accessKeyId without secretAccessKey, or the reverse, fails the<br />request instead of falling back. Defaults to `x-aigw-aws-credentials`."
/><ApiField
  name="fallbackToConfigured"
  type="boolean"
  required="false"
  defaultValue="true"
  description="FallbackToConfigured controls behaviour when the metadata key is absent.<br />true (default) falls back to the static credential configured in the policy.<br />false returns a 401 to the client without forwarding the request."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-credentialoverridefromrequestheaders">CredentialOverrideFromRequestHeaders</a>



**Appears in:**
- [BackendSecurityPolicyCredentialOverride](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicycredentialoverride)

CredentialOverrideFromRequestHeaders sources the per-request credential from a request header.

##### Fields



<ApiField
  name="header"
  type="string"
  required="false"
  description="Header is the name of the request header that carries the credential.<br />Defaults to the x-aigw-* header for the configured auth type:<br />  APIKey          → x-aigw-api-key<br />  AnthropicAPIKey → x-aigw-anthropic-api-key<br />  AzureAPIKey     → x-aigw-azure-api-key<br />  AzureCredentials → x-aigw-azure-access-token<br />  GCPCredentials  → x-aigw-gcp-access-token<br />  OpenAICredentials → x-aigw-openai-access-token<br />For AWSCredentials this is a prefix, not a single header name, since SigV4 needs three<br />inputs. Defaults to `x-aigw-aws-`, yielding:<br />  x-aigw-aws-access-key-id<br />  x-aigw-aws-secret-access-key<br />  x-aigw-aws-session-token     (optional; omit for long-lived credentials)<br />All three are stripped before the backend sees them. An access key ID without a secret<br />access key, or the reverse, fails the request instead of falling back.<br />Prefer FromDynamicMetadata for AWSCredentials. Headers are client-settable, and a secret<br />access key on the wire is a worse leak than an API key."
/><ApiField
  name="fallbackToConfigured"
  type="boolean"
  required="false"
  defaultValue="true"
  description="FallbackToConfigured controls behaviour when the header is absent.<br />true (default) falls back to the static credential configured in the policy.<br />false returns a 401 to the client without forwarding the request."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-gcpcredentialsfile">GCPCredentialsFile</a>



**Appears in:**
- [BackendSecurityPolicyGCPCredentials](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicygcpcredentials)

GCPCredentialsFile specifies the service account key json file to authenticate with GCP provider.

##### Fields



<ApiField
  name="secretRef"
  type="[SecretObjectReference](https://gateway-api.sigs.k8s.io/references/spec/#gateway.networking.k8s.io/v1.SecretObjectReference)"
  required="true"
  description="SecretRef is the reference to the credential file.<br />The secret should contain the GCP service account credentials file keyed on `service_account.json`."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-gcpoidcexchangetoken">GCPOIDCExchangeToken</a>



**Appears in:**
- [GCPWorkloadIdentityFederationConfig](#github-com-envoyproxy-ai-gateway-api-v1beta1-gcpworkloadidentityfederationconfig)



##### Fields



<ApiField
  name="oidc"
  type="[OIDC](https://gateway.envoyproxy.io/docs/api/extension_types/#oidc)"
  required="true"
  description="OIDC is used to obtain oidc tokens via an SSO server which will be used to exchange for provider credentials."
/><ApiField
  name="grantType"
  type="string"
  required="false"
  description="GrantType is the method application gets access token."
/><ApiField
  name="aud"
  type="string"
  required="false"
  description="Aud defines the audience that this ID Token is intended for."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-gcpserviceaccountimpersonationconfig">GCPServiceAccountImpersonationConfig</a>



**Appears in:**
- [GCPWorkloadIdentityFederationConfig](#github-com-envoyproxy-ai-gateway-api-v1beta1-gcpworkloadidentityfederationconfig)



##### Fields



<ApiField
  name="serviceAccountName"
  type="string"
  required="true"
  description="ServiceAccountName is the name of the service account to impersonate."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-gcpworkloadidentityfederationconfig">GCPWorkloadIdentityFederationConfig</a>



**Appears in:**
- [BackendSecurityPolicyGCPCredentials](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicygcpcredentials)



##### Fields



<ApiField
  name="projectID"
  type="string"
  required="true"
  description="ProjectID is the GCP project ID."
/><ApiField
  name="workloadIdentityProviderName"
  type="string"
  required="true"
  description="WorkloadIdentityProviderName is the name of the external identity provider as registered on Google Cloud Platform."
/><ApiField
  name="oidcExchangeToken"
  type="[GCPOIDCExchangeToken](#github-com-envoyproxy-ai-gateway-api-v1beta1-gcpoidcexchangetoken)"
  required="true"
  description="OIDCExchangeToken specifies the oidc configurations used to obtain an oidc token. The oidc token will be<br />used to obtain temporary credentials to access GCP."
/><ApiField
  name="workloadIdentityPoolName"
  type="string"
  required="true"
  description="WorkloadIdentityPoolName is the name of the workload identity pool defined in GCP.<br />https://cloud.google.com/iam/docs/workload-identity-federation?hl=en"
/><ApiField
  name="serviceAccountImpersonation"
  type="[GCPServiceAccountImpersonationConfig](#github-com-envoyproxy-ai-gateway-api-v1beta1-gcpserviceaccountimpersonationconfig)"
  required="false"
  description="ServiceAccountImpersonation is the service account impersonation configuration.<br />This is used to impersonate a service account when getting access token."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-gatewayconfigextproc">GatewayConfigExtProc</a>



**Appears in:**
- [GatewayConfigSpec](#github-com-envoyproxy-ai-gateway-api-v1beta1-gatewayconfigspec)

GatewayConfigExtProc holds configuration for the external processor.

##### Fields



<ApiField
  name="kubernetes"
  type="[KubernetesContainerSpec](https://gateway.envoyproxy.io/docs/api/extension_types/#kubernetescontainerspec)"
  required="false"
  description="Kubernetes defines the configuration for running the external processor as a Kubernetes container."
/><ApiField
  name="metadataForwardingNamespaces"
  type="string array"
  required="false"
  description="MetadataForwardingNamespaces lists the untyped dynamic metadata namespaces Envoy forwards<br />to the external processor for this Gateway's AI traffic. A BackendSecurityPolicy using<br />credentialOverride.fromDynamicMetadata receives metadata only from a namespace listed here.<br />Under Envoy Gateway's mergeGateways, every Gateway in the class shares one Envoy, so a<br />namespace any one of them declares is forwarded for all of their AI traffic."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-gatewayconfigforwardproxy">GatewayConfigForwardProxy</a>



**Appears in:**
- [GatewayConfigSpec](#github-com-envoyproxy-ai-gateway-api-v1beta1-gatewayconfigspec)

GatewayConfigForwardProxy configures an HTTP CONNECT forward proxy for upstream egress.

##### Fields



<ApiField
  name="address"
  type="string"
  required="true"
  description="Address is the `host:port` of the HTTP CONNECT proxy. The host may be a hostname or an<br />IP address; the port is required. Upstream connections are tunnelled through this proxy<br />via Envoy's http_11_proxy transport socket, preserving the upstream TLS session."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-gatewayconfigspec">GatewayConfigSpec</a>



**Appears in:**
- [GatewayConfig](#github-com-envoyproxy-ai-gateway-api-v1beta1-gatewayconfig)

GatewayConfigSpec defines the configuration for the AI Gateway.

##### Fields



<ApiField
  name="extProc"
  type="[GatewayConfigExtProc](#github-com-envoyproxy-ai-gateway-api-v1beta1-gatewayconfigextproc)"
  required="false"
  description="ExtProc defines the configuration for the external processor container."
/><ApiField
  name="globalLLMRequestCosts"
  type="[LLMRequestCost](#github-com-envoyproxy-ai-gateway-api-v1beta1-llmrequestcost) array"
  required="false"
  description="GlobalLLMRequestCosts defines default LLM request costs that apply to all<br />routes referencing this GatewayConfig. These costs can be overridden on a<br />per-route basis via AIGatewayRoute.Spec.LLMRequestCosts.<br />When a request matches a route, the cost calculation proceeds as follows:<br /> 1. If the route defines LLMRequestCosts with a matching metadataKey, use that.<br /> 2. Otherwise, fall back to the global cost with that metadataKey (if defined here).<br /> 3. If neither exists, the cost is not calculated for that metadataKey.<br />This allows you to define common cost formulas once at the gateway level<br />(e.g., billing_charges = input_tokens + output_tokens) and only override<br />them in specific routes when needed (e.g., premium routes with different pricing)."
/><ApiField
  name="forwardProxy"
  type="[GatewayConfigForwardProxy](#github-com-envoyproxy-ai-gateway-api-v1beta1-gatewayconfigforwardproxy)"
  required="false"
  description="ForwardProxy routes all upstream AI/LLM traffic from Gateways referencing this<br />GatewayConfig through an HTTP CONNECT forward proxy. This is intended for data planes<br />in locked-down networks where direct egress to providers is not permitted and all<br />outbound traffic must traverse a proxy."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-gatewayconfigstatus">GatewayConfigStatus</a>



**Appears in:**
- [GatewayConfig](#github-com-envoyproxy-ai-gateway-api-v1beta1-gatewayconfig)

GatewayConfigStatus defines the observed state of GatewayConfig.

##### Fields



<ApiField
  name="conditions"
  type="[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.29/#condition-v1-meta) array"
  required="false"
  description="Conditions describe the current conditions of the GatewayConfig."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-httpbodyfield">HTTPBodyField</a>



**Appears in:**
- [HTTPBodyMutation](#github-com-envoyproxy-ai-gateway-api-v1beta1-httpbodymutation)

HTTPBodyField represents a JSON field name and value for body mutation

##### Fields



<ApiField
  name="path"
  type="string"
  required="true"
  description="Path is the top-level field name to set in the request body.<br />Examples: `service_tier`, `max_tokens`, `temperature`"
/><ApiField
  name="value"
  type="string"
  required="true"
  description="Value is the JSON value to set at the specified field. This can be any valid JSON value:<br />string, number, boolean, object, array, or null.<br />The value will be parsed as JSON and inserted at the specified field.<br />Examples:<br />  - `\`scale\`` (string)<br />  - `42` (number)<br />  - `true` (boolean)<br />  - `\{\`key\`: \`value\`\}` (object)<br />  - `[1, 2, 3]` (array)<br />  - `null` (null)"
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-httpbodymutation">HTTPBodyMutation</a>



**Appears in:**
- [AIGatewayRouteRuleBackendRef](#github-com-envoyproxy-ai-gateway-api-v1beta1-aigatewayrouterulebackendref)
- [AIServiceBackendSpec](#github-com-envoyproxy-ai-gateway-api-v1beta1-aiservicebackendspec)

HTTPBodyMutation defines the mutation of HTTP request body JSON fields that will be applied to the request

##### Fields



<ApiField
  name="set"
  type="[HTTPBodyField](#github-com-envoyproxy-ai-gateway-api-v1beta1-httpbodyfield) array"
  required="false"
  description="Set overwrites/adds the request body with the given JSON field (name, value)<br />before sending to the backend. Only top-level fields are currently supported.<br />Input:<br />  \{<br />    `model`: `gpt-4`,<br />    `service_tier`: `default`<br />  \}<br />Config:<br />  set:<br />  - path: `service_tier`<br />    value: `scale`<br />Output:<br />  \{<br />    `model`: `gpt-4`,<br />    `service_tier`: `scale`<br />  \}"
/><ApiField
  name="remove"
  type="string array"
  required="false"
  description="Remove the given JSON field(s) from the HTTP request body before sending to the backend.<br />The value of Remove is a list of top-level field names to remove.<br />Input:<br />  \{<br />    `model`: `gpt-4`,<br />    `service_tier`: `default`,<br />    `internal_flag`: true<br />  \}<br />Config:<br />  remove: [`service_tier`, `internal_flag`]<br />Output:<br />  \{<br />    `model`: `gpt-4`<br />  \}"
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-httpheadermutation">HTTPHeaderMutation</a>



**Appears in:**
- [AIGatewayRouteRuleBackendRef](#github-com-envoyproxy-ai-gateway-api-v1beta1-aigatewayrouterulebackendref)
- [AIServiceBackendSpec](#github-com-envoyproxy-ai-gateway-api-v1beta1-aiservicebackendspec)

HTTPHeaderMutation defines the mutation of HTTP headers that will be applied to the request

##### Fields



<ApiField
  name="set"
  type="[HTTPHeader](https://gateway-api.sigs.k8s.io/reference/spec/?h=httproutetimeouts#httpheader) array"
  required="false"
  description="Set overwrites/adds the request with the given header (name, value)<br />before the action.<br />Input:<br />  GET /foo HTTP/1.1<br />  my-header: foo<br />Config:<br />  set:<br />  - name: `my-header`<br />    value: `bar`<br />Output:<br />  GET /foo HTTP/1.1<br />  my-header: bar"
/><ApiField
  name="remove"
  type="string array"
  required="false"
  description="Remove the given header(s) from the HTTP request before the action. The<br />value of Remove is a list of HTTP header names. Note that the header<br />names are case-insensitive (see<br />https://datatracker.ietf.org/doc/html/rfc2616#section-4.2).<br />Input:<br />  GET /foo HTTP/1.1<br />  my-header1: foo<br />  my-header2: bar<br />  my-header3: baz<br />Config:<br />  remove: [`my-header1`, `my-header3`]<br />Output:<br />  GET /foo HTTP/1.1<br />  my-header2: bar"
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-httpheadervaluefilter">HTTPHeaderValueFilter</a>



**Appears in:**
- [AIServiceBackendSpec](#github-com-envoyproxy-ai-gateway-api-v1beta1-aiservicebackendspec)

HTTPHeaderValueFilter filters individual values out of a multi-valued request header before the
request is forwarded to this backend.

This drops (or restricts to) specific values from a comma-separated header while forwarding the
rest untouched, so one unsupported value does not fail the whole request.

Only comma-delimited headers are supported. Values are matched exactly, after surrounding
whitespace is trimmed. To remove a header entirely, use HeaderMutation.Remove instead.

##### Fields



<ApiField
  name="name"
  type="[HTTPHeaderName](#sigs-k8s-io-gateway-api-apis-v1-httpheadername)"
  required="true"
  description="Name is the name of the header whose values are filtered. Header names are<br />case-insensitive (see https://datatracker.ietf.org/doc/html/rfc2616#section-4.2)."
/><ApiField
  name="mode"
  type="[HTTPHeaderValueFilterMode](#github-com-envoyproxy-ai-gateway-api-v1beta1-httpheadervaluefiltermode)"
  required="false"
  defaultValue="Denylist"
  description="Mode selects the filtering semantics. Defaults to Denylist."
/><ApiField
  name="values"
  type="string array"
  required="false"
  description="Values is the list of header values to drop (Denylist) or keep (Allowlist).<br />An empty list leaves the header unchanged."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-httpheadervaluefiltermode">HTTPHeaderValueFilterMode</a>

**Underlying type:** string

**Appears in:**
- [HTTPHeaderValueFilter](#github-com-envoyproxy-ai-gateway-api-v1beta1-httpheadervaluefilter)

HTTPHeaderValueFilterMode specifies the filtering semantics of an HTTPHeaderValueFilter.



##### Possible Values

<ApiField
  name="Denylist"
  type="enum"
  required="false"
  description="HTTPHeaderValueFilterModeDenylist drops the values listed in Values, keeping everything else.<br />New values the gateway has not been configured for pass through untouched.<br />"
/><ApiField
  name="Allowlist"
  type="enum"
  required="false"
  description="HTTPHeaderValueFilterModeAllowlist keeps only the values listed in Values, dropping everything<br />else. New values the gateway has not been configured for are dropped.<br />"
/>
#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-jwks">JWKS</a>



**Appears in:**
- [MCPRouteOAuth](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcprouteoauth)

JWKS defines how to obtain JSON Web Key Sets (JWKS) either from a remote HTTP/HTTPS endpoint or from a local source.

##### Fields



<ApiField
  name="remoteJWKS"
  type="[RemoteJWKS](https://gateway.envoyproxy.io/docs/api/extension_types/#remotejwks)"
  required="false"
  description="RemoteJWKS defines how to fetch and cache JSON Web Key Sets (JWKS) from a remote<br />HTTP/HTTPS endpoint."
/><ApiField
  name="localJWKS"
  type="[LocalJWKS](https://gateway.envoyproxy.io/docs/api/extension_types/#localjwks)"
  required="false"
  description="LocalJWKS defines how to get the JSON Web Key Sets (JWKS) from a local source."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-jwtsource">JWTSource</a>



**Appears in:**
- [MCPAuthorizationSource](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcpauthorizationsource)

JWTSource defines the MCP authorization source for JWT tokens.
At least one of scopes or claims must be provided.
Scopes and claims are AND-ed: when both are specified, both sets must match.

##### Fields



<ApiField
  name="scopes"
  type="JWTScope array"
  required="false"
  description="Scopes defines the list of JWT scopes required for the rule.<br />If multiple scopes are specified, all scopes must be present in the JWT for the rule to match."
/><ApiField
  name="claims"
  type="JWTClaim array"
  required="false"
  description="Claims defines the list of JWT claims required for the rule. Each claim must exist on the token<br />and have at least one of the expected values. Use to enforce tenant or subject-based access."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-llmrequestcost">LLMRequestCost</a>



**Appears in:**
- [AIGatewayRouteSpec](#github-com-envoyproxy-ai-gateway-api-v1beta1-aigatewayroutespec)
- [GatewayConfigSpec](#github-com-envoyproxy-ai-gateway-api-v1beta1-gatewayconfigspec)

LLMRequestCost configures each request cost.

##### Fields



<ApiField
  name="metadataKey"
  type="string"
  required="true"
  description="MetadataKey is the key of the metadata to store this cost of the request."
/><ApiField
  name="type"
  type="[LLMRequestCostType](#github-com-envoyproxy-ai-gateway-api-v1beta1-llmrequestcosttype)"
  required="true"
  description="Type specifies the type of the request cost. The default is `OutputToken`,<br />and it uses `output token` as the cost. The other types are `InputToken`, `TotalToken`,<br />`CachedInputToken`, `CacheCreationInputToken`, `ReasoningToken`, and `CEL`."
/><ApiField
  name="cel"
  type="string"
  required="false"
  description="CEL is the CEL expression to calculate the cost of the request.<br />The CEL expression must return a signed or unsigned integer. If the<br />return value is negative, it will be error.<br />The expression can use the following variables:<br />	* model: the model name extracted from the request content. Type: string.<br />	* backend: the backend name in the form of `name.namespace`. Type: string.<br />	* input_tokens: the number of input tokens. Type: unsigned integer.<br />	* cached_input_tokens: the number of cached read input tokens. Type: unsigned integer.<br />	* cache_creation_input_tokens: the number of cache creation input tokens. Type: unsigned integer.<br />	* output_tokens: the number of output tokens. Type: unsigned integer.<br />	* total_tokens: the total number of tokens. Type: unsigned integer.<br />	* reasoning_tokens: the number of reasoning tokens. Type: unsigned integer.<br />For example, the following expressions are valid:<br />	* `model == 'llama' ?  input_tokens + output_token * 0.5 : total_tokens`<br />	* `backend == 'foo.default' ?  input_tokens + output_tokens : total_tokens`<br />	* `backend == 'bar.default' ?  (input_tokens - cached_input_tokens) + cached_input_tokens * 0.1 + cache_creation_input_tokens * 1.25 + output_tokens : total_tokens`<br />	* `input_tokens + output_tokens + total_tokens`<br />	* `input_tokens * output_tokens`"
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-llmrequestcosttype">LLMRequestCostType</a>

**Underlying type:** string

**Appears in:**
- [LLMRequestCost](#github-com-envoyproxy-ai-gateway-api-v1beta1-llmrequestcost)

LLMRequestCostType specifies the type of the LLMRequestCost.



##### Possible Values

<ApiField
  name="InputToken"
  type="enum"
  required="false"
  description="LLMRequestCostTypeInputToken is the cost type of the input token.<br />"
/><ApiField
  name="CachedInputToken"
  type="enum"
  required="false"
  description="LLMRequestCostTypeCachedInputToken is the cost type of the cached input token.<br />"
/><ApiField
  name="CacheCreationInputToken"
  type="enum"
  required="false"
  description="LLMRequestCostTypeCacheCreationInputToken is the cost type of the cached input token.<br />"
/><ApiField
  name="OutputToken"
  type="enum"
  required="false"
  description="LLMRequestCostTypeOutputToken is the cost type of the output token.<br />"
/><ApiField
  name="TotalToken"
  type="enum"
  required="false"
  description="LLMRequestCostTypeTotalToken is the cost type of the total token.<br />"
/><ApiField
  name="ReasoningToken"
  type="enum"
  required="false"
  description="LLMRequestCostTypeReasoningToken is the cost type of the reasoning token.<br />"
/><ApiField
  name="CEL"
  type="enum"
  required="false"
  description="LLMRequestCostTypeCEL is for calculating the cost using the CEL expression.<br />"
/>
#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-mcpauthorizationsource">MCPAuthorizationSource</a>



**Appears in:**
- [MCPRouteAuthorizationRule](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcprouteauthorizationrule)

MCPAuthorizationSource defines the source of an authorization rule.

##### Fields



<ApiField
  name="jwt"
  type="[JWTSource](#github-com-envoyproxy-ai-gateway-api-v1beta1-jwtsource)"
  required="true"
  description="JWT defines the JWT scopes required for this rule to match."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-mcpauthorizationtarget">MCPAuthorizationTarget</a>



**Appears in:**
- [MCPRouteAuthorizationRule](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcprouteauthorizationrule)

MCPAuthorizationTarget defines the target of an authorization rule.

##### Fields



<ApiField
  name="tools"
  type="[ToolCall](#github-com-envoyproxy-ai-gateway-api-v1beta1-toolcall) array"
  required="true"
  description="Tools defines the list of tools this rule applies to."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-mcpbackendapikey">MCPBackendAPIKey</a>



**Appears in:**
- [MCPBackendSecurityPolicy](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcpbackendsecuritypolicy)

MCPBackendAPIKey defines the configuration for the API Key Authentication to a backend.
When both `header` and `queryParam` are unspecified, the API key will be injected into the "Authorization" header by default.

##### Fields



<ApiField
  name="secretRef"
  type="[SecretObjectReference](https://gateway-api.sigs.k8s.io/references/spec/#gateway.networking.k8s.io/v1.SecretObjectReference)"
  required="false"
  description="secretRef is the Kubernetes secret which contains the API keys.<br />The key of the secret should be `apiKey`."
/><ApiField
  name="inline"
  type="string"
  required="false"
  description="Inline contains the API key as an inline string."
/><ApiField
  name="header"
  type="string"
  required="false"
  description="Header is the HTTP header to inject the API key into. If not specified,<br />defaults to `Authorization`.<br />When the header is `Authorization`, the injected header value will be<br />prefixed with `Bearer `.<br />Either one of Header or QueryParam can be specified to inject the API key."
/><ApiField
  name="queryParam"
  type="string"
  required="false"
  description="QueryParam is the HTTP query parameter to inject the API key into.<br />For example, if QueryParam is set to `api_key`, and the API key is `mysecretkey`, the request URL will be modified to include<br />`?api_key=mysecretkey`.<br />Either one of Header or QueryParam can be specified to inject the API key.<br />Note: Embedding credentials in URLs (including query parameters) is generally not recommended because URLs can be exposed in logs<br />and intermediary systems; prefer header-based injection when possible."
/><ApiField
  name="injectionPolicy"
  type="[MCPBackendAPIKeyInjectionPolicy](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcpbackendapikeyinjectionpolicy)"
  required="false"
  defaultValue="Always"
  description="InjectionPolicy controls when the configured API key is written onto the target header.<br />Always (the default) writes the credential, replacing any existing value, including<br />values populated by forwardHeaders.<br />IfNotPresent writes the API key only if the target header is absent, so a<br />caller-supplied token forwarded onto the same header is preserved.<br />InjectionPolicy applies only to header injection. It must not be set to IfNotPresent<br />when queryParam is used, because query-parameter injection always rewrites the backend URL."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-mcpbackendapikeyinjectionpolicy">MCPBackendAPIKeyInjectionPolicy</a>

**Underlying type:** string

**Appears in:**
- [MCPBackendAPIKey](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcpbackendapikey)

MCPBackendAPIKeyInjectionPolicy controls when the configured API key is written onto the request.



##### Possible Values

<ApiField
  name="Always"
  type="enum"
  required="false"
  description="MCPBackendAPIKeyInjectionAlways writes the configured key onto the target header,<br />replacing any existing value. This is the default and preserves existing behavior.<br />"
/><ApiField
  name="IfNotPresent"
  type="enum"
  required="false"
  description="MCPBackendAPIKeyInjectionIfNotPresent writes the configured key only when the target<br />header is absent, so a value already set (for example by forwardHeaders) is preserved.<br />"
/>
#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-mcpbackendsecuritypolicy">MCPBackendSecurityPolicy</a>



**Appears in:**
- [MCPRouteBackendRef](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcproutebackendref)

MCPBackendSecurityPolicy defines the security policy for a backend MCP server.

##### Fields



<ApiField
  name="apiKey"
  type="[MCPBackendAPIKey](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcpbackendapikey)"
  required="false"
  description="APIKey is a mechanism to access a backend. The API key will be injected into the request headers."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-mcpbackendselector">MCPBackendSelector</a>



**Appears in:**
- [MCPRouteSpec](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcproutespec)

MCPBackendSelector defines which of a MCPRoute's backends a request may fan out to.

##### Fields



<ApiField
  name="defaultAction"
  type="[AuthorizationAction](#github-com-envoyproxy-gateway-api-v1alpha1-authorizationaction)"
  required="false"
  defaultValue="Deny"
  description="DefaultAction is the action to take when no rules match. If unspecified, defaults to Deny."
/><ApiField
  name="rules"
  type="[MCPBackendSelectorRule](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcpbackendselectorrule) array"
  required="false"
  description="Rules defines a list of backend selection rules.<br />These rules are evaluated in order, the first matching rule will be applied,<br />and the rest will be skipped.<br />If no rules are defined, DefaultAction is applied to every candidate backend<br />(defaults to Deny)."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-mcpbackendselectorrule">MCPBackendSelectorRule</a>



**Appears in:**
- [MCPBackendSelector](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcpbackendselector)

MCPBackendSelectorRule defines a single backend selection rule.

##### Fields



<ApiField
  name="cel"
  type="string"
  required="false"
  description="CEL specifies a Common Expression Language (CEL) expression, evaluated once for<br />each backend already listed in backendRefs. It does not parse a list of backends<br />out of the request. Each evaluation binds request.mcp.backend to the name of the<br />one candidate backend under test, so the expression should answer `is this backend<br />allowed`, not `which backends should be used`. The expression must return a<br />boolean; evaluation errors or non-boolean results are treated as `no match`. A<br />match means the rule applies, and Action below decides whether that's an Allow or<br />a Deny for that backend.<br />Example CEL expressions:<br />	* `request.mcp.backend in request.auth.jwt.claims.mcp_backends`<br />	* `(`,` + request.headers[`x-ai-eg-mcp-backend-subset`] + `,`).contains(`,` + request.mcp.backend + `,`)`<br />Available attributes are the same as documented on MCPRouteAuthorizationRule.CEL,<br />except request.mcp.method, request.mcp.tool, and request.mcp.params are not<br />populated (no MCP method has been selected yet at backend-selection time).<br />Note: The CEL expression support is experimental, and the attributes<br />available to the expression may change in future releases."
/><ApiField
  name="action"
  type="[AuthorizationAction](#github-com-envoyproxy-gateway-api-v1alpha1-authorizationaction)"
  required="false"
  defaultValue="Allow"
  description="Action is the decision for matching backends. If unspecified, defaults to Allow."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-mcpheaderforward">MCPHeaderForward</a>



**Appears in:**
- [MCPRouteBackendRef](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcproutebackendref)

MCPHeaderForward specifies a header to extract from the incoming request and forward to a backend.

##### Fields



<ApiField
  name="name"
  type="string"
  required="true"
  description="Name is the header name to extract from the incoming client request."
/><ApiField
  name="backendHeader"
  type="string"
  required="false"
  description="BackendHeader is the header name to use when forwarding to the backend.<br />If not specified, the original header name is used."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-mcppromptfilter">MCPPromptFilter</a>



**Appears in:**
- [MCPRouteBackendRef](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcproutebackendref)

MCPPromptFilter filters prompts using include and exclude patterns with exact matches or regular expressions.
Exclude rules take precedence over include rules (deny-wins). When both include and exclude are specified,
a prompt must match an include rule AND not match any exclude rule to be allowed.

##### Fields



<ApiField
  name="include"
  type="string array"
  required="false"
  description="Include is a list of prompt names to include. Only the specified prompts will be available."
/><ApiField
  name="includeRegex"
  type="string array"
  required="false"
  description="IncludeRegex is a list of RE2-compatible regular expressions that, when matched, include the prompt.<br />Only prompts matching these patterns will be available."
/><ApiField
  name="exclude"
  type="string array"
  required="false"
  description="Exclude is a list of prompt names to exclude. The specified prompts will not be available.<br />Exclude rules take precedence over include rules."
/><ApiField
  name="excludeRegex"
  type="string array"
  required="false"
  description="ExcludeRegex is a list of RE2-compatible regular expressions that, when matched, exclude the prompt.<br />Prompts matching these patterns will not be available. Exclude rules take precedence over include rules."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-mcprouteauthorization">MCPRouteAuthorization</a>



**Appears in:**
- [MCPRouteSecurityPolicy](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcproutesecuritypolicy)

MCPRouteAuthorization defines the authorization configuration for a MCPRoute.

##### Fields



<ApiField
  name="defaultAction"
  type="[AuthorizationAction](#github-com-envoyproxy-gateway-api-v1alpha1-authorizationaction)"
  required="false"
  defaultValue="Deny"
  description="DefaultAction is the action to take when no rules match. If unspecified, defaults to Deny."
/><ApiField
  name="rules"
  type="[MCPRouteAuthorizationRule](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcprouteauthorizationrule) array"
  required="false"
  description="Rules defines a list of authorization rules.<br />These rules are evaluated in order, the first matching rule will be applied,<br />and the rest will be skipped.<br />If no rules are defined, the default action will be applied to all requests."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-mcprouteauthorizationrule">MCPRouteAuthorizationRule</a>



**Appears in:**
- [MCPRouteAuthorization](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcprouteauthorization)

MCPRouteAuthorizationRule defines an authorization rule for MCPRoute based on the MCP authorization spec.
Reference: https://modelcontextprotocol.io/specification/draft/basic/authorization#scope-challenge-handling

##### Fields



<ApiField
  name="source"
  type="[MCPAuthorizationSource](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcpauthorizationsource)"
  required="true"
  description="Source defines the authorization source for this rule.<br />If not specified, the rule will match all sources."
/><ApiField
  name="target"
  type="[MCPAuthorizationTarget](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcpauthorizationtarget)"
  required="true"
  description="Target defines the authorization target for this rule.<br />If not specified, the rule will match all targets."
/><ApiField
  name="cel"
  type="string"
  required="false"
  description="CEL specifies a Common Expression Language (CEL) expression evaluated for this rule.<br />The expression must return a boolean; evaluation errors or non-boolean results<br />are treated as `no match`.<br />Example CEL expressions:<br />	* `request.method == `POST``<br />	* `request.headers[`x-custom-header`] == `AllowedValue``<br />	* `request.mcp.tool in [`toolA`, `toolB`]`<br />Available attributes in the CEL expression:<br />	* request.method: HTTP method such as GET or POST. Type: string.<br />	* request.headers: map of headers with lowercased keys, first value only. Type: map[string]string.<br />	* request.headers_all: map of headers with lowercased keys, all values. Type: map[string][]string.<br />	* request.path: request path such as /mcp. Type: string.<br />	* request.auth.jwt.claims: JWT claims when a bearer JWT is present. Type: map[string]any.<br />	* request.auth.jwt.scopes: JWT scopes when a bearer JWT is present. Type: []string.<br />	* request.mcp.method: MCP method such as tools/list or tools/call. Type: string.<br />	* request.mcp.backend: upstream backend name (for example, `kiwi` or `github`). Type: string.<br />	* request.mcp.tool: tool name without backend prefix (for example, `list_issues`). Type: string.<br />	* request.mcp.params: parameters of the MCP method, including keys like `_meta` and `arguments`. Type: object.<br />Note: The CEL expression support is experimental, and the attributes<br />available to the expression may change in future releases."
/><ApiField
  name="action"
  type="[AuthorizationAction](#github-com-envoyproxy-gateway-api-v1alpha1-authorizationaction)"
  required="false"
  defaultValue="Allow"
  description="Action is the authorization decision for matching requests. If unspecified, defaults to Allow."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-mcproutebackendref">MCPRouteBackendRef</a>



**Appears in:**
- [MCPRouteSpec](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcproutespec)

MCPRouteBackendRef wraps a EG's BackendObjectReference to reference an MCP server.

##### Fields



<ApiField
  name="group"
  type="[Group](#sigs-k8s-io-gateway-api-apis-v1-group)"
  required="false"
  description="Group is the group of the referent. For example, `gateway.networking.k8s.io`.<br />When unspecified or empty string, core API group is inferred."
/><ApiField
  name="kind"
  type="[Kind](#sigs-k8s-io-gateway-api-apis-v1-kind)"
  required="false"
  defaultValue="Service"
  description="Kind is the Kubernetes resource kind of the referent. For example<br />`Service`.<br />Defaults to `Service` when not specified.<br />ExternalName services can refer to CNAME DNS records that may live<br />outside of the cluster and as such are difficult to reason about in<br />terms of conformance. They also may not be safe to forward to (see<br />CVE-2021-25740 for more information). Implementations SHOULD NOT<br />support ExternalName Services.<br />Support: Core (Services with a type other than ExternalName)<br />Support: Implementation-specific (Services with type ExternalName)"
/><ApiField
  name="name"
  type="[ObjectName](#sigs-k8s-io-gateway-api-apis-v1-objectname)"
  required="true"
  description="Name is the name of the referent."
/><ApiField
  name="namespace"
  type="[Namespace](https://gateway-api.sigs.k8s.io/reference/spec/?h=httproutetimeouts#namespace)"
  required="false"
  description="Namespace is the namespace of the backend. When unspecified, the local<br />namespace is inferred.<br />Note that when a namespace different than the local namespace is specified,<br />a ReferenceGrant object is required in the referent namespace to allow that<br />namespace's owner to accept the reference. See the ReferenceGrant<br />documentation for details.<br />Support: Core"
/><ApiField
  name="port"
  type="[PortNumber](#sigs-k8s-io-gateway-api-apis-v1-portnumber)"
  required="false"
  description="Port specifies the destination port number to use for this resource.<br />Port is required when the referent is a Kubernetes Service. In this<br />case, the port number is the service port number, not the target port.<br />For other resources, destination port might be derived from the referent<br />resource or this field."
/><ApiField
  name="path"
  type="string"
  required="false"
  defaultValue="/mcp"
  description="Path is the HTTP endpoint path of the backend MCP server.<br />If not specified, the default is `/mcp`."
/><ApiField
  name="toolSelector"
  type="[MCPToolFilter](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcptoolfilter)"
  required="false"
  description="ToolSelector filters the tools exposed by this MCP server.<br />Supports exact matches and RE2-compatible regular expressions for both include and exclude patterns.<br />If not specified, all tools from the MCP server are exposed."
/><ApiField
  name="promptSelector"
  type="[MCPPromptFilter](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcppromptfilter)"
  required="false"
  description="PromptSelector filters the prompts exposed by this MCP server, analogous to ToolSelector.<br />If not specified, all prompts from the MCP server are exposed.<br />This is also used to determine which prompt names can be safely exposed unprefixed when<br />this backend's effective PrefixMode is Never: only prompts named in Include are validated<br />for cross-backend uniqueness and exposed bare. If unset while PrefixMode is Never, this<br />backend's prompts are not exposed bare (they keep the `<backendName>__` prefix) because<br />their names cannot be proven unique at admission time."
/><ApiField
  name="securityPolicy"
  type="[MCPBackendSecurityPolicy](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcpbackendsecuritypolicy)"
  required="false"
  description="SecurityPolicy is the security policy to apply to this MCP server."
/><ApiField
  name="forwardHeaders"
  type="[MCPHeaderForward](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcpheaderforward) array"
  required="false"
  description="ForwardHeaders specifies HTTP headers to extract from the incoming client request<br />and forward to this backend MCP server.<br />This enables per-user authentication passthrough (e.g., personal access tokens)<br />without requiring OAuth configuration.<br />Each entry specifies a header name to extract and an optional rename for the backend."
/><ApiField
  name="prefixMode"
  type="[MCPRoutePrefixMode](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcprouteprefixmode)"
  required="false"
  description="PrefixMode controls how tool and prompt names from this backend are prefixed.<br />Takes precedence over the route-level PrefixMode when set."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-mcproutebackendtrafficpolicy">MCPRouteBackendTrafficPolicy</a>



**Appears in:**
- [MCPRouteSpec](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcproutespec)

MCPRouteBackendTrafficPolicy configures how the Envoy Gateway BackendTrafficPolicy
resources auto-generated for a MCPRoute interact with other BackendTrafficPolicy
resources (e.g. an operator-defined rate limiting policy) targeting the same HTTPRoute.

##### Fields



<ApiField
  name="mergeType"
  type="[MergeType](#github-com-envoyproxy-gateway-api-v1alpha1-mergetype)"
  required="false"
  description="MergeType determines how the auto-generated BackendTrafficPolicy (for example, the<br />OAuth protected resource metadata policy) is merged with other BackendTrafficPolicy<br />configurations targeting the same route or a parent Gateway/Listener.<br />When set, the auto-generated BackendTrafficPolicy will merge with the closest parent<br />BackendTrafficPolicy in the route's attachment hierarchy instead of overriding it<br />entirely, per Envoy Gateway's merge semantics.<br />If unset, no merging occurs, and the auto-generated BackendTrafficPolicy fully<br />overrides any other BackendTrafficPolicy targeting the same route.<br />See: https://gateway.envoyproxy.io/docs/tasks/traffic/backend-traffic-policy/"
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-mcprouteoauth">MCPRouteOAuth</a>



**Appears in:**
- [MCPRouteSecurityPolicy](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcproutesecuritypolicy)

MCPRouteOAuth defines a MCP spec compatible OAuth authentication configuration for a MCPRoute.
Reference: https://modelcontextprotocol.io/specification/2025-06-18/basic/authorization

##### Fields



<ApiField
  name="issuer"
  type="string"
  required="true"
  description="Issuer is the authorization server's issuer identity."
/><ApiField
  name="audiences"
  type="string array"
  required="false"
  description="Audiences is a list of JWT audiences allowed access.<br />It is recommended to set this field for token audience validation, as it is a security best practice to prevent token misuse.<br />Reference: https://modelcontextprotocol.io/specification/2025-06-18/basic/authorization#token-audience-binding-and-validation"
/><ApiField
  name="jwks"
  type="[JWKS](#github-com-envoyproxy-ai-gateway-api-v1beta1-jwks)"
  required="false"
  description="JWKS defines how a JSON Web Key Sets (JWKS) can be obtained to verify the access tokens presented by the clients.<br />If not specified, the JWKS URI will be discovered from the OAuth 2.0 Authorization Server Metadata<br />as per RFC 8414 by querying the `/.well-known/oauth-authorization-server` endpoint on the Issuer."
/><ApiField
  name="authorizationServerMetadataUrl"
  type="string"
  required="false"
  description="AuthorizationServerMetadataURL is the URL the controller fetches the OAuth 2.0 Authorization<br />Server Metadata document from, as defined in RFC 8414. When set, it replaces the well-known<br />URIs derived from Issuer.<br />Set this when the metadata lives somewhere the issuer does not lead to, for example an issuer<br />of `https://example.com/api/idp/authn` whose document is served only at<br />`https://example.com/api/idp/v4/authn/.well-known/openid-configuration`.<br />Issuer is unaffected by this field. It continues to identify the authorization server in the<br />protected resource metadata the gateway publishes, and to derive the well-known URIs when this<br />field is unset. When JWKS is not set, the JWKS URI is discovered from the document fetched here."
/><ApiField
  name="protectedResourceMetadata"
  type="[ProtectedResourceMetadata](#github-com-envoyproxy-ai-gateway-api-v1beta1-protectedresourcemetadata)"
  required="true"
  description="ProtectedResourceMetadata defines the OAuth 2.0 Resource Server Metadata as per RFC 8414.<br />This is used to expose the metadata endpoint for mcp clients to discover the authorization servers,<br />supported scopes, and JWKS URI."
/><ApiField
  name="claimToHeaders"
  type="ClaimToHeader array"
  required="false"
  description="ClaimToHeaders specifies JWT claims to extract and forward as HTTP headers to backend MCP servers.<br />This enables backends to access user identity for authorization, auditing, or personalization.<br />Security considerations:<br />- Any client-provided headers matching the configured header names will be stripped to prevent forgery<br />- Only the specified claims are extracted; the full JWT is not forwarded to backends<br />- Consider using a header prefix (e.g., `X-Jwt-Claim-`) to avoid conflicts with other headers"
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-mcprouteprefixmode">MCPRoutePrefixMode</a>

**Underlying type:** string

**Appears in:**
- [MCPRouteBackendRef](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcproutebackendref)
- [MCPRouteSpec](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcproutespec)

MCPRoutePrefixMode controls how tool and prompt names are prefixed when exposed to clients.

PrefixMode can be set at the route level (MCPRouteSpec) and overridden per backend
(MCPRouteBackendRef); the per-backend value takes precedence when set. A single route can
therefore mix Always and Never backends. This is intentional: it lets an operator keep the
route-level default (Always is recommended for most routes, since it guarantees a collision-free
catalog without any extra configuration) while opting specific, well-known backends into bare
names, e.g. to match tool names an existing client or interactive MCP App already hardcodes.
Per-backend override is meant as a targeted escape hatch, not a replacement for choosing one
naming policy for the route as a whole.



##### Possible Values

<ApiField
  name="Always"
  type="enum"
  required="false"
  description="MCPRoutePrefixModeAlways prefixes tool/prompt names with `<backendName>__`.<br />This is the default and preserves existing behavior.<br />"
/><ApiField
  name="Never"
  type="enum"
  required="false"
  description="MCPRoutePrefixModeNever exposes tool/prompt names unprefixed.<br />Tool names must be unique across all Never-mode backends on the route.<br />"
/>
#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-mcproutesecuritypolicy">MCPRouteSecurityPolicy</a>



**Appears in:**
- [MCPRouteSpec](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcproutespec)

MCPRouteSecurityPolicy defines the security policy for a MCPRoute.

##### Fields



<ApiField
  name="oauth"
  type="[MCPRouteOAuth](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcprouteoauth)"
  required="false"
  description="OAuth defines the configuration for the MCP spec compatible OAuth authentication."
/><ApiField
  name="apiKeyAuth"
  type="[APIKeyAuth](https://gateway.envoyproxy.io/docs/api/extension_types/#apikeyauth)"
  required="false"
  description="APIKeyAuth defines the configuration for the API Key Authentication."
/><ApiField
  name="extAuth"
  type="[ExtAuth](#github-com-envoyproxy-gateway-api-v1alpha1-extauth)"
  required="false"
  description="ExtAuth defines the configuration for External Authorization."
/><ApiField
  name="authorization"
  type="[MCPRouteAuthorization](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcprouteauthorization)"
  required="false"
  description="Authorization defines the configuration for the MCP spec compatible authorization."
/><ApiField
  name="mergeType"
  type="[MergeType](#github-com-envoyproxy-gateway-api-v1alpha1-mergetype)"
  required="false"
  description="MergeType determines how the auto-generated SecurityPolicy for this MCPRoute (which<br />enforces OAuth/JWT, API key, or external authorization) is merged with other<br />SecurityPolicy configurations targeting the same route or a parent Gateway/Listener.<br />When set, the auto-generated SecurityPolicy will merge with the closest parent<br />SecurityPolicy in the route's attachment hierarchy (for example, one targeting a<br />Gateway, Gateway listener, ListenerSet, or ListenerSet listener) instead of<br />overriding it entirely, per Envoy Gateway's merge semantics.<br />If unset, no merging occurs, and the auto-generated SecurityPolicy fully overrides<br />any other SecurityPolicy targeting the same route.<br />See: https://gateway.envoyproxy.io/docs/tasks/security/apikey-authn/"
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-mcproutespec">MCPRouteSpec</a>



**Appears in:**
- [MCPRoute](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcproute)

MCPRouteSpec details the MCPRoute configuration.

##### Fields



<ApiField
  name="parentRefs"
  type="[ParentReference](https://gateway-api.sigs.k8s.io/reference/spec/?h=httproutetimeouts#parentreference) array"
  required="true"
  description="ParentRefs are the names of the Gateway resources this MCPRoute is being attached to.<br />Cross namespace references are not supported. In other words, the Gateway resources must be in the<br />same namespace as the MCPRoute. Currently, each reference's Kind must be Gateway."
/><ApiField
  name="path"
  type="string"
  required="false"
  defaultValue="/mcp"
  description="Path is the HTTP endpoint path that serves MCP requests over the Streamable HTTP transport.<br />If not specified, the default is `/mcp`."
/><ApiField
  name="headers"
  type="[HTTPHeaderMatch](https://gateway-api.sigs.k8s.io/reference/spec/?h=httproutetimeouts#httpheadermatch) array"
  required="false"
  description="Headers are HTTP headers that must match for this route to be selected.<br />Multiple match values are ANDed together, meaning, a request must match all the specified headers to select the route."
/><ApiField
  name="hostnames"
  type="Hostname array"
  required="false"
  description="Hostnames is a list of hostnames matched against the HTTP Host header to select this MCPRoute.<br />This is equivalent to the Hostnames field in the Gateway API HTTPRouteSpec. When specified, the<br />generated HTTPRoute includes these hostnames, so the MCP route lands in the per-host virtual host<br />instead of the wildcard vhost (the same scoping AIGatewayRoute.Hostnames provides).<br />See https://gateway-api.sigs.k8s.io/reference/api-types/httproute/#hostnames<br />for the details of the Hostnames field in the Gateway API."
/><ApiField
  name="backendRefs"
  type="[MCPRouteBackendRef](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcproutebackendref) array"
  required="true"
  description="BackendRefs is a list of backend references to the MCP servers.<br />These MCP servers will be aggregated and exposed as a single MCP endpoint to the clients.<br />From the client's perspective, they only need to configure a single MCP server URL, e.g. `https://api.example.com/mcp`,<br />and the Envoy AI Gateway will route the requests to the appropriate MCP server based on the requests.<br />All names must be unique within this list to avoid potential tools, resources, etc. name collisions.<br />Also, cross-namespace references are not supported. In other words, the backend MCP servers must be in the<br />same namespace as the MCPRoute."
/><ApiField
  name="securityPolicy"
  type="[MCPRouteSecurityPolicy](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcproutesecuritypolicy)"
  required="false"
  description="SecurityPolicy defines the security policy for this MCPRoute."
/><ApiField
  name="backendTrafficPolicy"
  type="[MCPRouteBackendTrafficPolicy](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcproutebackendtrafficpolicy)"
  required="false"
  description="BackendTrafficPolicy configures the auto-generated Envoy Gateway BackendTrafficPolicy<br />resources for this MCPRoute, for example the OAuth protected resource metadata policy<br />created when SecurityPolicy.OAuth is configured."
/><ApiField
  name="backendSelector"
  type="[MCPBackendSelector](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcpbackendselector)"
  required="false"
  description="BackendSelector restricts which of this route's backends a given request may fan<br />out to, evaluated once per candidate backend when a client session is initialized.<br />If unspecified, all backends on the route are considered.<br />Security note: a backendSelector rule whose CEL expression reads request.auth.jwt<br />(claims or scopes) only reflects verified JWT data when SecurityPolicy.OAuth is<br />configured for this route; the XValidation below enforces that pairing so that<br />unauthenticated or forged bearer tokens can't influence backend selection."
/><ApiField
  name="prefixMode"
  type="[MCPRoutePrefixMode](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcprouteprefixmode)"
  required="false"
  description="PrefixMode controls how tool and prompt names from all backends on this route are prefixed."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-mcproutestatus">MCPRouteStatus</a>



**Appears in:**
- [MCPRoute](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcproute)

MCPRouteStatus contains the conditions by the reconciliation result.

##### Fields



<ApiField
  name="conditions"
  type="[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.29/#condition-v1-meta) array"
  required="true"
  description="Conditions is the list of conditions by the reconciliation result.<br />Currently, at most one condition is set.<br />Known .status.conditions.type are: `Accepted`, `NotAccepted`."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-mcptoolfilter">MCPToolFilter</a>



**Appears in:**
- [MCPRouteBackendRef](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcproutebackendref)

MCPToolFilter filters tools using include and exclude patterns with exact matches or regular expressions.
Exclude rules take precedence over include rules (deny-wins). When both include and exclude are specified,
a tool must match an include rule AND not match any exclude rule to be allowed.

##### Fields



<ApiField
  name="include"
  type="string array"
  required="false"
  description="Include is a list of tool names to include. Only the specified tools will be available."
/><ApiField
  name="includeRegex"
  type="string array"
  required="false"
  description="IncludeRegex is a list of RE2-compatible regular expressions that, when matched, include the tool.<br />Only tools matching these patterns will be available."
/><ApiField
  name="exclude"
  type="string array"
  required="false"
  description="Exclude is a list of tool names to exclude. The specified tools will not be available.<br />Exclude rules take precedence over include rules."
/><ApiField
  name="excludeRegex"
  type="string array"
  required="false"
  description="ExcludeRegex is a list of RE2-compatible regular expressions that, when matched, exclude the tool.<br />Tools matching these patterns will not be available. Exclude rules take precedence over include rules."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-openaisubjecttoken">OpenAISubjectToken</a>



**Appears in:**
- [OpenAIWorkloadIdentityFederationConfig](#github-com-envoyproxy-ai-gateway-api-v1beta1-openaiworkloadidentityfederationconfig)

OpenAISubjectToken specifies the source of the subject token exchanged for an OpenAI access token.
Exactly one source must be configured.

##### Fields



<ApiField
  name="oidcExchangeToken"
  type="[BackendSecurityPolicyOIDC](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyoidc)"
  required="false"
  description="OIDCExchangeToken obtains the subject token from an OIDC provider via the client-credentials flow.<br />The OIDC provider must return a JWT access token."
/><ApiField
  name="spiffeJWTSVID"
  type="[BackendSecurityPolicySPIFFEJWTSVID](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyspiffejwtsvid)"
  required="false"
  description="SPIFFEJWTSVID obtains the subject token as a JWT-SVID from the SPIFFE Workload API.<br />The SPIFFE identity is owned by the controller, not by the policy: the JWT-SVID is issued for the<br />controller's SPIFFE ID. This differs from OIDCExchangeToken, where the policy supplies its own<br />credentials. Every policy using this source authenticates as the controller and can obtain access<br />tokens for any OpenAI service account mapped to the controller's SPIFFE ID, so only trusted cluster<br />admins should be allowed to create such policies."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-openaiworkloadidentityfederationconfig">OpenAIWorkloadIdentityFederationConfig</a>



**Appears in:**
- [BackendSecurityPolicyOpenAICredentials](#github-com-envoyproxy-ai-gateway-api-v1beta1-backendsecuritypolicyopenaicredentials)

OpenAIWorkloadIdentityFederationConfig specifies how the controller obtains an OpenAI access token via
OpenAI Workload Identity Federation. The controller obtains a subject token, exchanges it at
https://auth.openai.com/oauth/token for a short-lived OpenAI access token, and stores the access token in a secret, rotating it before it expires.

The identity provider and service account mapping must be configured in the OpenAI organization, with the
issuer and audience of the subject token.

https://developers.openai.com/api/reference/workload-identity-federation

##### Fields



<ApiField
  name="identityProviderID"
  type="string"
  required="true"
  description="IdentityProviderID is the ID of the OpenAI Workload Identity Provider configured for the issuer of the<br />subject token, e.g. `idp_abc123`."
/><ApiField
  name="serviceAccountID"
  type="string"
  required="true"
  description="ServiceAccountID is the ID of the OpenAI service account the access token is issued for. It must match a<br />service account mapping of the identity provider."
/><ApiField
  name="subjectToken"
  type="[OpenAISubjectToken](#github-com-envoyproxy-ai-gateway-api-v1beta1-openaisubjecttoken)"
  required="true"
  description="SubjectToken specifies where the subject token is obtained from. The subject token must be a JWT."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-protectedresourcemetadata">ProtectedResourceMetadata</a>



**Appears in:**
- [MCPRouteOAuth](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcprouteoauth)

ProtectedResourceMetadata represents the Protected Resource Metadata	of the MCP server as per RFC 9728.

References:
* https://modelcontextprotocol.io/specification/2025-06-18/basic/authorization#authorization-server-location
* https://datatracker.ietf.org/doc/html/rfc9728#name-protected-resource-metadata

##### Fields



<ApiField
  name="resource"
  type="string"
  required="false"
  description="Resource is the identifier of the protected resource.<br />This should match the MCPRoute's URL. For example, if the MCPRoute's URL is<br />`https://api.example.com/mcp`, the Resource should be `https://api.example.com/mcp`.<br />When omitted, the gateway derives the resource identifier per request from the<br />scheme, authority and path the client actually used to reach the MCP endpoint.<br />Leave it unset unless the gateway is fronted by something that rewrites the<br />externally visible URL in a way the forwarded headers do not reflect.<br />The derived identifier names the request's Host. Set Hostnames to restrict which hosts<br />it can name: the metadata endpoint is only reachable on hosts Hostnames matches. Without<br />Hostnames, every authority the Gateway listener accepts is reflected as-is.<br />Audiences need not be the resource URL; it is whatever the authorization server puts in<br />the token's `aud`. Only an authorization server that honours RFC 8707 binds `aud` to the<br />`resource` parameter, which clients set to the advertised identifier. With such a server<br />and a non-empty Audiences, a derived identifier has to agree with Audiences, so list every<br />address the route is reachable on, or set Resource explicitly."
/><ApiField
  name="resourceName"
  type="string"
  required="false"
  description="ResourceName is a human-readable name for the protected resource."
/><ApiField
  name="scopesSupported"
  type="string array"
  required="false"
  description="ScopesSupported defines the minimal set of scopes required for the basic functionality of the MCPRoute.<br />It should avoid broad or overly permissive scopes to prevent clients from requesting tokens with excessive privileges.<br />If an operation requires additional scopes that are not present in the access token, the client will receive a<br />403 Forbidden response that includes the required scopes in the `scope` field of the `WWW-Authenticate` header.<br />This enables incremental privilege elevation through targeted `WWW-Authenticate: scope=`...`` challenges when<br />privileged operations are first attempted."
/><ApiField
  name="resourceSigningAlgValuesSupported"
  type="string array"
  required="false"
  description="ResourceSigningAlgValuesSupported is a list of JWS signing algorithms supported by the resource server.<br />These algorithms are used in the `alg` field of the JOSE header in signed tokens."
/><ApiField
  name="resourceDocumentation"
  type="string"
  required="false"
  description="ResourceDocumentation is a URL that provides human-readable documentation for the resource."
/><ApiField
  name="resourcePolicyUri"
  type="string"
  required="false"
  description="ResourcePolicyURI is a URL that points to the resource server's policy document."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-toolcall">ToolCall</a>



**Appears in:**
- [MCPAuthorizationTarget](#github-com-envoyproxy-ai-gateway-api-v1beta1-mcpauthorizationtarget)

ToolCall represents a tool call in the MCP authorization target.

##### Fields



<ApiField
  name="backend"
  type="string"
  required="true"
  description="Backend is the name of the backend this tool belongs to."
/><ApiField
  name="tool"
  type="string"
  required="true"
  description="Tool is the name of the tool."
/>


#### <a id="github-com-envoyproxy-ai-gateway-api-v1beta1-versionedapischema">VersionedAPISchema</a>



**Appears in:**
- [AIServiceBackendSpec](#github-com-envoyproxy-ai-gateway-api-v1beta1-aiservicebackendspec)

VersionedAPISchema defines the API schema of either AIGatewayRoute (the input) or AIServiceBackend (the output).

This allows the ai-gateway to understand the input and perform the necessary transformation
depending on the API schema pair (input, output).

Note that this is vendor specific, and the stability of the API schema is not guaranteed by
the ai-gateway, but by the vendor via proper versioning.

##### Fields



<ApiField
  name="name"
  type="[APISchema](#github-com-envoyproxy-ai-gateway-api-v1beta1-apischema)"
  required="true"
  description="Name is the name of the API schema of the AIGatewayRoute or AIServiceBackend."
/><ApiField
  name="version"
  type="string"
  required="false"
  description="Version is the version of the API schema.<br />When the name is set to AzureOpenAI, this version maps to `API Version` in the<br />Azure OpenAI API documentation (https://learn.microsoft.com/en-us/azure/ai-services/openai/reference#rest-api-versioning).<br />This field is ignored for OpenAI, AWSBedrock, GCPVertexAI, and Anthropic.<br />For OpenAI and Anthropic, use prefix to configure custom request paths.<br />See https://aigateway.envoyproxy.io/docs/capabilities/llm-integrations/supported-providers for details."
/><ApiField
  name="prefix"
  type="string"
  required="false"
  description="Prefix is the prefix for the API.<br />When the name is set to `OpenAI`, `chat completions` API endpoint will be `$\{this_field\}/chat/completions`.<br />When the name is set to `Anthropic`, the `messages` API endpoint will be `$\{this_field\}/messages`.<br />It can be with or without a leading slash (`/`).<br />This field is ignored for AWSAnthropic and GCPAnthropic.<br />This is especially useful when routing to a backend that has an OpenAI or Anthropic compatible API but has a different<br />prefix. For example, Gemini OpenAI compatible API (https://ai.google.dev/gemini-api/docs/openai) uses<br />`/v1beta/openai` prefix. Another example is that Cohere AI (https://docs.cohere.com/v2/docs/compatibility-api)<br />uses `/compatibility/v1` prefix. On the other hand, DeepSeek (https://api-docs.deepseek.com/) doesn't<br />use prefix, so you can leave this field unset.<br />See https://aigateway.envoyproxy.io/docs/capabilities/llm-integrations/supported-providers for details."
/><ApiField
  name="responsesTranslation"
  type="string"
  required="false"
  description="ResponsesTranslation selects the backend API for incoming Responses requests on AIServiceBackend.<br />Only OpenAI, AWSOpenAI and AzureOpenAI support this selection, defaulting to Responses.<br />Set ChatCompletions to use their Chat Completions API instead.<br />Leave unset for AWSAnthropic, GCPVertexAI and GCPAnthropic, which always use the bridge."
/>


