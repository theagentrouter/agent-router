// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extensionserver

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	egv1a1 "github.com/envoyproxy/gateway/api/v1alpha1"
	egextension "github.com/envoyproxy/gateway/proto/extension"
	clusterv3 "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	endpointv3 "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"
	listenerv3 "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	routev3 "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	ratelimitfilterv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/ratelimit/v3"
	httpconnectionmanagerv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"
	"github.com/envoyproxy/go-control-plane/pkg/wellknown"
	rlsconfv3 "github.com/envoyproxy/go-control-plane/ratelimit/config/ratelimit/v3"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/structpb"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"
	gwapiv1a2 "sigs.k8s.io/gateway-api/apis/v1alpha2"

	aigv1a1 "github.com/envoyproxy/ai-gateway/api/v1alpha1"
	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/ratelimit/translator"
)

func TestBuildQuotaRateLimitFilter(t *testing.T) {
	srv := &Server{
		quotaRateLimitTimeout:         5,
		quotaRateLimitFailureModeDeny: false,
	}
	domain := "test-domain"
	filter, err := srv.buildQuotaRateLimitFilter(domain)
	require.NoError(t, err)
	require.NotNil(t, filter)
	require.Equal(t, quotaRateLimitFilterName, filter.Name)

	// Unmarshal and verify the filter config.
	cfg := &ratelimitfilterv3.RateLimit{}
	require.NoError(t, filter.GetTypedConfig().UnmarshalTo(cfg))
	require.Equal(t, domain, cfg.Domain)
	require.Equal(t, quotaRateLimitClusterName, cfg.RateLimitService.GrpcService.GetEnvoyGrpc().ClusterName)
	require.Equal(t, corev3.ApiVersion_V3, cfg.RateLimitService.TransportApiVersion)
	require.Equal(t, &durationpb.Duration{Seconds: 5}, cfg.Timeout)
	require.False(t, cfg.FailureModeDeny)
	require.True(t, cfg.DisableXEnvoyRatelimitedHeader)
	require.Equal(t, ratelimitfilterv3.RateLimit_DRAFT_VERSION_03, cfg.EnableXRatelimitHeaders)
	require.False(t, cfg.RateLimitedAsResourceExhausted)
}

func TestBuildQuotaRateLimitCluster(t *testing.T) {
	t.Run("default port", func(t *testing.T) {
		srv := &Server{
			quotaRateLimitServiceHost: "envoy-ai-gateway-ratelimit.envoy-gateway-system",
			quotaRateLimitServicePort: defaultQuotaRateLimitServicePort,
		}
		cluster := srv.buildQuotaRateLimitCluster()
		require.Equal(t, quotaRateLimitClusterName, cluster.Name)
		require.Equal(t, clusterv3.Cluster_STRICT_DNS, cluster.GetType())
		require.Equal(t, &durationpb.Duration{Seconds: 5}, cluster.ConnectTimeout)
		require.NotNil(t, cluster.LoadAssignment)
		require.Len(t, cluster.LoadAssignment.Endpoints, 1)
		require.Len(t, cluster.LoadAssignment.Endpoints[0].LbEndpoints, 1)

		ep := cluster.LoadAssignment.Endpoints[0].LbEndpoints[0].GetEndpoint()
		require.Equal(t, "envoy-ai-gateway-ratelimit.envoy-gateway-system", ep.Address.GetSocketAddress().Address)
		require.Equal(t, uint32(defaultQuotaRateLimitServicePort), ep.Address.GetSocketAddress().GetPortValue())
	})

	t.Run("custom port", func(t *testing.T) {
		srv := &Server{
			quotaRateLimitServiceHost: "custom-ratelimit",
			quotaRateLimitServicePort: 9090,
		}
		cluster := srv.buildQuotaRateLimitCluster()
		ep := cluster.LoadAssignment.Endpoints[0].LbEndpoints[0].GetEndpoint()
		require.Equal(t, "custom-ratelimit", ep.Address.GetSocketAddress().Address)
		require.Equal(t, uint32(9090), ep.Address.GetSocketAddress().GetPortValue())
	})
}

func TestInjectQuotaRateLimitFilterIntoListeners(t *testing.T) {
	srv := &Server{
		quotaRateLimitTimeout:         5,
		quotaRateLimitFailureModeDeny: false,
	}

	buildTestListener := func(t *testing.T, httpFilters []*httpconnectionmanagerv3.HttpFilter) *listenerv3.Listener {
		t.Helper()
		hcm := &httpconnectionmanagerv3.HttpConnectionManager{
			HttpFilters: httpFilters,
		}
		hcmAny := mustToAny(t, hcm)
		return &listenerv3.Listener{
			Name: "test-listener",
			FilterChains: []*listenerv3.FilterChain{
				{
					Filters: []*listenerv3.Filter{
						{
							Name:       wellknown.HTTPConnectionManager,
							ConfigType: &listenerv3.Filter_TypedConfig{TypedConfig: hcmAny},
						},
					},
				},
			},
		}
	}

	getHCMFilters := func(t *testing.T, ln *listenerv3.Listener) []*httpconnectionmanagerv3.HttpFilter {
		t.Helper()
		hcm, _, err := findHCM(ln.FilterChains[0])
		require.NoError(t, err)
		return hcm.HttpFilters
	}

	t.Run("injects filter before router", func(t *testing.T) {
		ln := buildTestListener(t, []*httpconnectionmanagerv3.HttpFilter{
			{Name: "envoy.filters.http.health_check"},
			{Name: wellknown.Router},
		})

		require.NoError(t, srv.injectQuotaRateLimitFilterIntoListener(ln, translator.QuotaDomain))

		filters := getHCMFilters(t, ln)
		require.Len(t, filters, 3)
		require.Equal(t, "envoy.filters.http.health_check", filters[0].Name)
		require.Equal(t, quotaRateLimitFilterName, filters[1].Name)
		require.False(t, filters[1].Disabled)
		require.Equal(t, wellknown.Router, filters[2].Name)

		// Verify the injected filter config.
		rlCfg := &ratelimitfilterv3.RateLimit{}
		require.NoError(t, filters[1].GetTypedConfig().UnmarshalTo(rlCfg))
		require.Equal(t, translator.QuotaDomain, rlCfg.Domain)
		require.Equal(t, quotaRateLimitClusterName, rlCfg.RateLimitService.GrpcService.GetEnvoyGrpc().ClusterName)
		require.Equal(t, corev3.ApiVersion_V3, rlCfg.RateLimitService.TransportApiVersion)
	})

	t.Run("filter already exists is a no-op", func(t *testing.T) {
		existingFilter, err := srv.buildQuotaRateLimitFilter(translator.QuotaDomain)
		require.NoError(t, err)

		ln := buildTestListener(t, []*httpconnectionmanagerv3.HttpFilter{
			existingFilter,
			{Name: wellknown.Router},
		})

		require.NoError(t, srv.injectQuotaRateLimitFilterIntoListener(ln, translator.QuotaDomain))

		filters := getHCMFilters(t, ln)
		require.Len(t, filters, 2)
	})

	t.Run("appends if no router filter found", func(t *testing.T) {
		ln := buildTestListener(t, []*httpconnectionmanagerv3.HttpFilter{
			{Name: "envoy.filters.http.health_check"},
		})

		require.NoError(t, srv.injectQuotaRateLimitFilterIntoListener(ln, translator.QuotaDomain))

		filters := getHCMFilters(t, ln)
		require.Len(t, filters, 2)
		require.Equal(t, quotaRateLimitFilterName, filters[1].Name)
	})

	t.Run("idempotent on repeated calls", func(t *testing.T) {
		ln := buildTestListener(t, []*httpconnectionmanagerv3.HttpFilter{
			{Name: wellknown.Router},
		})

		require.NoError(t, srv.injectQuotaRateLimitFilterIntoListener(ln, translator.QuotaDomain))
		require.Len(t, getHCMFilters(t, ln), 2)

		require.NoError(t, srv.injectQuotaRateLimitFilterIntoListener(ln, translator.QuotaDomain))
		require.Len(t, getHCMFilters(t, ln), 2)
	})

	t.Run("skips listeners without HCM", func(t *testing.T) {
		ln := &listenerv3.Listener{
			Name: "non-hcm",
			FilterChains: []*listenerv3.FilterChain{
				{
					Filters: []*listenerv3.Filter{
						{Name: "envoy.filters.network.tcp_proxy"},
					},
				},
			},
		}
		require.NoError(t, srv.injectQuotaRateLimitFilterIntoListener(ln, translator.QuotaDomain))
	})
}

func TestEnableQuotaRateLimitOnRoute(t *testing.T) {
	testPolicies := []aigv1a1.QuotaPolicy{
		{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
			Spec: aigv1a1.QuotaPolicySpec{
				TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{{Name: "be"}},
				PerModelQuotas: []aigv1a1.PerModelQuota{
					{
						ModelName: ptr.To("gpt-4"),
						Quota: aigv1a1.QuotaDefinition{
							DefaultBucket: aigv1a1.QuotaValue{Limit: 100, Duration: "1m"},
						},
					},
				},
			},
		},
	}

	t.Run("sets per-route rate limit config", func(t *testing.T) {
		route := &routev3.Route{Name: "test-route"}
		require.NoError(t, enableQuotaRateLimitOnRoute(logr.Discard(), route, testPolicies, nil))
		require.NotNil(t, route.TypedPerFilterConfig)
		require.Contains(t, route.TypedPerFilterConfig, quotaRateLimitFilterName)

		perRoute := &ratelimitfilterv3.RateLimitPerRoute{}
		require.NoError(t, route.TypedPerFilterConfig[quotaRateLimitFilterName].UnmarshalTo(perRoute))
		require.Equal(t, translator.QuotaDomain, perRoute.Domain)
		// 1 request-time + 1 stream-done (appended at end for unique model).
		require.Len(t, perRoute.RateLimits, 2)
	})

	t.Run("nil policies returns nil", func(t *testing.T) {
		route := &routev3.Route{Name: "test-route"}
		require.NoError(t, enableQuotaRateLimitOnRoute(logr.Discard(), route, nil, nil))
		require.Nil(t, route.TypedPerFilterConfig)
	})

	t.Run("stream-done entry reads backend_name from metadata", func(t *testing.T) {
		route := &routev3.Route{Name: "test-route"}
		require.NoError(t, enableQuotaRateLimitOnRoute(logr.Discard(), route, testPolicies, nil))

		perRoute := &ratelimitfilterv3.RateLimitPerRoute{}
		require.NoError(t, route.TypedPerFilterConfig[quotaRateLimitFilterName].UnmarshalTo(perRoute))

		// Stream-done entry is at the end (index 1, after the 1 request-time entry).
		backendAction := perRoute.RateLimits[1].Actions[0]
		md := backendAction.GetMetadata()
		require.NotNil(t, md)
		require.Equal(t, translator.BackendNameDescriptorKey, md.DescriptorKey)
		require.Equal(t, aigv1b1.AIGatewayFilterMetadataNamespace, md.MetadataKey.Key)
		require.Equal(t, "ai_service_backend_name", md.MetadataKey.Path[0].GetKey())
		require.Equal(t, routev3.RateLimit_Action_MetaData_DYNAMIC, md.Source)
	})

	t.Run("request-time entry uses GenericKey for backend and model", func(t *testing.T) {
		route := &routev3.Route{Name: "test-route"}
		require.NoError(t, enableQuotaRateLimitOnRoute(logr.Discard(), route, testPolicies, nil))

		perRoute := &ratelimitfilterv3.RateLimitPerRoute{}
		require.NoError(t, route.TypedPerFilterConfig[quotaRateLimitFilterName].UnmarshalTo(perRoute))

		reqTime := perRoute.RateLimits[0]
		require.Equal(t, "default/be", reqTime.Actions[0].GetGenericKey().DescriptorValue)
		require.Equal(t, "gpt-4", reqTime.Actions[1].GetGenericKey().DescriptorValue)
	})

	t.Run("dynamic metadata override is present on request and stream-done entries", func(t *testing.T) {
		namespace := "envoy.filters.http.ext_authz"
		key := "total_limit"
		policy := newTestQuotaPolicyWithMetadata("policy", "policy", "gpt-4", namespace, key, 100)
		policies := []aigv1a1.QuotaPolicy{policy}
		route := &routev3.Route{Name: "test-route"}
		require.NoError(t, enableQuotaRateLimitOnRoute(logr.Discard(), route, policies, nil))

		perRoute := &ratelimitfilterv3.RateLimitPerRoute{}
		require.NoError(t, route.TypedPerFilterConfig[quotaRateLimitFilterName].UnmarshalTo(perRoute))
		require.Len(t, perRoute.RateLimits, 2)
		for _, rateLimit := range perRoute.RateLimits {
			override := rateLimit.Limit.GetDynamicMetadata()
			require.NotNil(t, override)
			require.Equal(t, namespace, override.MetadataKey.Key)
			require.Equal(t, key, override.MetadataKey.Path[0].GetKey())
		}
	})

	t.Run("overlapping policies for the same backend and model charge once", func(t *testing.T) {
		policies := []aigv1a1.QuotaPolicy{
			newTestQuotaPolicyWithMetadata("policy-b", "policy-b", "gpt-4", "envoy.filters.http.ext_authz", "total_limit_b", 200),
			newTestQuotaPolicyWithMetadata("policy-a", "policy-a", "gpt-4", "envoy.filters.http.ext_authz", "total_limit_a", 100),
		}
		route := &routev3.Route{Name: "test-route"}
		require.NoError(t, enableQuotaRateLimitOnRoute(logr.Discard(), route, policies, nil))

		perRoute := &ratelimitfilterv3.RateLimitPerRoute{}
		require.NoError(t, route.TypedPerFilterConfig[quotaRateLimitFilterName].UnmarshalTo(perRoute))
		// Two request-time entries and one stream-done entry. A response must not
		// be charged twice merely because policies use different metadata sources.
		require.Len(t, perRoute.RateLimits, 3)
		require.False(t, perRoute.RateLimits[0].ApplyOnStreamDone)
		require.False(t, perRoute.RateLimits[1].ApplyOnStreamDone)
		done := perRoute.RateLimits[2]
		require.True(t, done.ApplyOnStreamDone)
		require.Equal(t, "total_limit_a", done.Limit.GetDynamicMetadata().MetadataKey.Path[0].GetKey())
	})

	t.Run("same model on different backends uses each policy's metadata namespace", func(t *testing.T) {
		policies := []aigv1a1.QuotaPolicy{
			newTestQuotaPolicyWithMetadata("a", "a", "gpt-4", "auth-a", "limit", 100),
			newTestQuotaPolicyWithMetadata("b", "b", "gpt-4", "auth-b", "limit", 200),
		}
		policies[1].Spec.TargetRefs[0].Namespace = ptr.To(gwapiv1a2.Namespace("other"))
		route := &routev3.Route{}
		require.NoError(t, enableQuotaRateLimitOnRoute(logr.Discard(), route, policies, nil))
		perRoute := &ratelimitfilterv3.RateLimitPerRoute{}
		require.NoError(t, route.TypedPerFilterConfig[quotaRateLimitFilterName].UnmarshalTo(perRoute))
		requireScopedDefaultDebits(t, perRoute, perRoute.RateLimits[0], perRoute.RateLimits[1])
	})

	t.Run("static model ignores a different model's dynamic override", func(t *testing.T) {
		dynamicPolicy := newTestQuotaPolicyWithMetadata("a", "a", "dynamic-model", "auth", "total_limit", 100)
		staticPolicy := newTestQuotaPolicyWithMetadata("b", "b", "static-model", "auth", "total_limit", 200)
		staticPolicy.Spec.PerModelQuotas[0].Quota.DefaultBucket.FromMetadata = nil
		route := &routev3.Route{Name: "test-route"}
		require.NoError(t, enableQuotaRateLimitOnRoute(
			logr.Discard(),
			route,
			[]aigv1a1.QuotaPolicy{dynamicPolicy, staticPolicy},
			nil,
		))

		perRoute := &ratelimitfilterv3.RateLimitPerRoute{}
		require.NoError(t, route.TypedPerFilterConfig[quotaRateLimitFilterName].UnmarshalTo(perRoute))
		require.Equal(t, "dynamic-model", perRoute.RateLimits[0].Actions[1].GetGenericKey().DescriptorValue)
		require.Equal(t, "static-model", perRoute.RateLimits[1].Actions[1].GetGenericKey().DescriptorValue)
		require.Nil(t, perRoute.RateLimits[1].Limit)
		requireScopedDefaultDebits(t, perRoute, perRoute.RateLimits[0], perRoute.RateLimits[1])
	})

	t.Run("overlapping defaults use the alphabetically first policy", func(t *testing.T) {
		buildPolicy := func(name string, dynamic bool, withBucketRule bool) aigv1a1.QuotaPolicy {
			defaultBucket := aigv1a1.QuotaValue{Limit: 100, Duration: "1m"}
			bucketRuleQuota := aigv1a1.QuotaValue{Limit: 50, Duration: "1m"}
			if dynamic {
				override := &aigv1a1.QuotaLimitFromMetadata{
					Namespace: "envoy.filters.http.ext_authz",
					Key:       "total_limit",
				}
				defaultBucket.FromMetadata = override
				bucketRuleQuota.FromMetadata = override
			}

			quota := aigv1a1.QuotaDefinition{DefaultBucket: defaultBucket}
			if withBucketRule {
				quota.BucketRules = []aigv1a1.QuotaRule{{Quota: bucketRuleQuota}}
			}
			return aigv1a1.QuotaPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
				Spec: aigv1a1.QuotaPolicySpec{
					TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{{Name: "be"}},
					PerModelQuotas: []aigv1a1.PerModelQuota{{
						ModelName: ptr.To("gpt-4"),
						Quota:     quota,
					}},
				},
			}
		}

		t.Run("static policy wins even when a dynamic policy is listed first", func(t *testing.T) {
			route := &routev3.Route{}
			policies := []aigv1a1.QuotaPolicy{
				buildPolicy("b-dynamic", true, false),
				buildPolicy("a-static", false, false),
			}
			require.NoError(t, enableQuotaRateLimitOnRoute(logr.Discard(), route, policies, nil))
			perRoute := &ratelimitfilterv3.RateLimitPerRoute{}
			require.NoError(t, route.TypedPerFilterConfig[quotaRateLimitFilterName].UnmarshalTo(perRoute))
			require.Len(t, perRoute.RateLimits, 3)
			require.True(t, perRoute.RateLimits[2].ApplyOnStreamDone)
			require.Nil(t, perRoute.RateLimits[2].Limit)
		})

		t.Run("simple quota", func(t *testing.T) {
			route := &routev3.Route{Name: "test-route"}
			require.NoError(t, enableQuotaRateLimitOnRoute(
				logr.Discard(),
				route,
				[]aigv1a1.QuotaPolicy{
					buildPolicy("static", false, false),
					buildPolicy("dynamic", true, false),
				},
				nil,
			))

			perRoute := &ratelimitfilterv3.RateLimitPerRoute{}
			require.NoError(t, route.TypedPerFilterConfig[quotaRateLimitFilterName].UnmarshalTo(perRoute))
			require.Len(t, perRoute.RateLimits, 3)
			override := perRoute.RateLimits[2].Limit.GetDynamicMetadata()
			require.NotNil(t, override)
			require.Equal(t, "total_limit", override.MetadataKey.Path[0].GetKey())
		})

		t.Run("bucket and default quotas", func(t *testing.T) {
			route := &routev3.Route{Name: "test-route"}
			require.NoError(t, enableQuotaRateLimitOnRoute(
				logr.Discard(),
				route,
				[]aigv1a1.QuotaPolicy{
					buildPolicy("static", false, true),
					buildPolicy("dynamic", true, true),
				},
				nil,
			))

			perRoute := &ratelimitfilterv3.RateLimitPerRoute{}
			require.NoError(t, route.TypedPerFilterConfig[quotaRateLimitFilterName].UnmarshalTo(perRoute))
			var streamDoneCount int
			for _, rateLimit := range perRoute.RateLimits {
				if rateLimit.ApplyOnStreamDone {
					streamDoneCount++
					require.NotNil(t, rateLimit.Limit.GetDynamicMetadata())
				}
			}
			require.Equal(t, 2, streamDoneCount)
		})
	})

	t.Run("preserves existing TypedPerFilterConfig entries", func(t *testing.T) {
		route := &routev3.Route{
			Name: "test-route",
			TypedPerFilterConfig: map[string]*anypb.Any{
				"some-other-filter": {},
			},
		}
		require.NoError(t, enableQuotaRateLimitOnRoute(logr.Discard(), route, testPolicies, nil))
		require.Len(t, route.TypedPerFilterConfig, 2)
		require.Contains(t, route.TypedPerFilterConfig, "some-other-filter")
		require.Contains(t, route.TypedPerFilterConfig, quotaRateLimitFilterName)
	})
}

func TestBuildQuotaBackendPolicies_ExplicitNamespace(t *testing.T) {
	policies := []aigv1a1.QuotaPolicy{{
		ObjectMeta: metav1.ObjectMeta{Name: "policy", Namespace: "policy-ns"},
		Spec: aigv1a1.QuotaPolicySpec{TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{{
			Name: "backend", Namespace: ptr.To(gwapiv1a2.Namespace("backend-ns")),
		}}},
	}}
	got := buildQuotaBackendPolicies(policies)
	require.Contains(t, got, "backend-ns/backend")
	require.NotContains(t, got, "policy-ns/backend")
}

func TestBuildQuotaBackendPolicies(t *testing.T) {
	t.Run("empty policies", func(t *testing.T) {
		result := buildQuotaBackendPolicies(nil)
		require.Empty(t, result)
	})

	t.Run("single policy single target", func(t *testing.T) {
		policies := []aigv1a1.QuotaPolicy{
			{
				Spec: aigv1a1.QuotaPolicySpec{
					TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{
						{Name: "backend-a"},
					},
				},
			},
		}
		policies[0].Namespace = "default"
		result := buildQuotaBackendPolicies(policies)
		require.Len(t, result, 1)
		require.Contains(t, result, "default/backend-a")
		require.Len(t, result["default/backend-a"], 1)
	})

	t.Run("multiple policies multiple targets", func(t *testing.T) {
		policies := []aigv1a1.QuotaPolicy{
			{
				Spec: aigv1a1.QuotaPolicySpec{
					TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{
						{Name: "backend-a"},
						{Name: "backend-b"},
					},
				},
			},
			{
				Spec: aigv1a1.QuotaPolicySpec{
					TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{
						{Name: "backend-c"},
					},
				},
			},
		}
		policies[0].Namespace = "ns1"
		policies[1].Namespace = "ns2"
		result := buildQuotaBackendPolicies(policies)
		require.Len(t, result, 3)
		require.Contains(t, result, "ns1/backend-a")
		require.Contains(t, result, "ns1/backend-b")
		require.Contains(t, result, "ns2/backend-c")
	})

	t.Run("same backend collects multiple policies", func(t *testing.T) {
		policies := []aigv1a1.QuotaPolicy{
			{
				Spec: aigv1a1.QuotaPolicySpec{
					TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{
						{Name: "backend-a"},
					},
				},
			},
			{
				Spec: aigv1a1.QuotaPolicySpec{
					TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{
						{Name: "backend-a"},
					},
				},
			},
		}
		policies[0].Namespace = "default"
		policies[1].Namespace = "default"
		result := buildQuotaBackendPolicies(policies)
		require.Len(t, result, 1)
		require.Contains(t, result, "default/backend-a")
		require.Len(t, result["default/backend-a"], 2)
	})

	t.Run("terminating policy is skipped", func(t *testing.T) {
		deleting := metav1.Now()
		policies := []aigv1a1.QuotaPolicy{
			{
				// Terminating policy: must be excluded so no descriptors are produced for it.
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", DeletionTimestamp: &deleting, Finalizers: []string{"keep"}},
				Spec: aigv1a1.QuotaPolicySpec{
					TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{{Name: "backend-a"}},
				},
			},
			{
				// Live policy targeting a different backend: must still be included.
				ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
				Spec: aigv1a1.QuotaPolicySpec{
					TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{{Name: "backend-b"}},
				},
			},
		}
		result := buildQuotaBackendPolicies(policies)
		require.Len(t, result, 1)
		require.NotContains(t, result, "default/backend-a", "terminating policy must not produce descriptors")
		require.Contains(t, result, "default/backend-b")
	})

	t.Run("only terminating policies yields empty map", func(t *testing.T) {
		deleting := metav1.Now()
		policies := []aigv1a1.QuotaPolicy{
			{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", DeletionTimestamp: &deleting, Finalizers: []string{"keep"}},
				Spec: aigv1a1.QuotaPolicySpec{
					TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{{Name: "backend-a"}},
				},
			},
		}
		require.Empty(t, buildQuotaBackendPolicies(policies))
	})
}

// verifyMetadataAction is a helper that asserts a rate limit action is a MetaData action
// with the expected descriptor key, metadata namespace, metadata path key, and source.
func verifyMetadataAction(t *testing.T, action *routev3.RateLimit_Action, descriptorKey, metadataPathKey string) {
	t.Helper()
	md := action.GetMetadata()
	require.NotNil(t, md, "expected Metadata action specifier")
	require.Equal(t, descriptorKey, md.DescriptorKey)
	require.Equal(t, aigv1b1.AIGatewayFilterMetadataNamespace, md.MetadataKey.Key)
	require.Len(t, md.MetadataKey.Path, 1)
	require.Equal(t, metadataPathKey, md.MetadataKey.Path[0].GetKey())
	require.Equal(t, routev3.RateLimit_Action_MetaData_DYNAMIC, md.Source)
}

// Envoy evaluates all stream-done entries. Only the serving pair's backend
// metadata key is present, so a miss must discard the whole descriptor.
func requireScopedDefaultDebits(t *testing.T, config *ratelimitfilterv3.RateLimitPerRoute, requests ...*routev3.RateLimit) {
	t.Helper()
	require.NoError(t, config.ValidateAll())
	want := make(map[string]*routev3.RateLimit_Override)
	for _, req := range requests {
		require.False(t, req.ApplyOnStreamDone)
		require.Len(t, req.Actions, 3)
		backend := req.Actions[0].GetGenericKey().DescriptorValue
		model := req.Actions[1].GetGenericKey().DescriptorValue
		require.True(t, proto.Equal(defaultBucketAction(), req.Actions[2]))
		want[internalapi.QuotaBackendMetadataKey(backend, model)] = req.Limit
	}
	for _, done := range config.RateLimits {
		if !done.ApplyOnStreamDone {
			continue
		}
		require.GreaterOrEqual(t, len(done.Actions), 3)
		if done.Actions[2].GetGenericKey().GetDescriptorKey() != translator.DefaultBucketDescriptorKey {
			continue
		}
		require.Len(t, done.Actions, 3)
		require.True(t, proto.Equal(defaultBucketAction(), done.Actions[2]))
		backend := done.Actions[0].GetMetadata()
		require.Len(t, backend.GetMetadataKey().GetPath(), 1)
		key := backend.MetadataKey.Path[0].GetKey()
		require.Contains(t, want, key)
		verifyMetadataAction(t, done.Actions[0], translator.BackendNameDescriptorKey, key)
		require.False(t, backend.SkipIfAbsent)
		require.Empty(t, backend.DefaultValue)
		verifyMetadataAction(t, done.Actions[1], translator.ModelNameDescriptorKey, "model_name_override")
		require.True(t, proto.Equal(quotaHitsAddend(), done.HitsAddend))
		require.True(t, proto.Equal(want[key], done.Limit), "wrong override for %s", key)
		delete(want, key)
	}
	require.Empty(t, want, "missing stream-done entries")
}

func TestEnableQuotaRateLimitOnRoute_DescriptorChain(t *testing.T) {
	route := &routev3.Route{Name: "test-route"}
	policies := []aigv1a1.QuotaPolicy{
		{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
			Spec: aigv1a1.QuotaPolicySpec{
				TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{
					{Name: "test-backend"},
				},
				PerModelQuotas: []aigv1a1.PerModelQuota{
					{
						ModelName: ptr.To("gpt-4"),
						Quota: aigv1a1.QuotaDefinition{
							DefaultBucket: aigv1a1.QuotaValue{Limit: 100, Duration: "1m"},
						},
					},
				},
			},
		},
	}
	require.NoError(t, enableQuotaRateLimitOnRoute(logr.Discard(), route, policies, nil))

	perRoute := &ratelimitfilterv3.RateLimitPerRoute{}
	require.NoError(t, route.TypedPerFilterConfig[quotaRateLimitFilterName].UnmarshalTo(perRoute))

	// The default bucket has the same three levels even without bucket rules.
	require.Len(t, perRoute.RateLimits, 2)

	reqTime := perRoute.RateLimits[0]
	require.Len(t, reqTime.Actions, 3)
	require.Equal(t, translator.BackendNameDescriptorKey, reqTime.Actions[0].GetGenericKey().DescriptorKey)
	require.Equal(t, "default/test-backend", reqTime.Actions[0].GetGenericKey().DescriptorValue)
	require.Equal(t, translator.ModelNameDescriptorKey, reqTime.Actions[1].GetGenericKey().DescriptorKey)
	require.Equal(t, "gpt-4", reqTime.Actions[1].GetGenericKey().DescriptorValue)
	require.Equal(t, translator.DefaultBucketDescriptorKey, reqTime.Actions[2].GetGenericKey().DescriptorKey)
	require.Equal(t, translator.DefaultBucketDescriptorKey, reqTime.Actions[2].GetGenericKey().DescriptorValue)
	require.NotNil(t, reqTime.HitsAddend)
	require.EqualValues(t, 0, reqTime.HitsAddend.Number.Value)
	require.False(t, reqTime.ApplyOnStreamDone)

	streamDone := perRoute.RateLimits[1]
	require.Len(t, streamDone.Actions, 3)
	verifyMetadataAction(t, streamDone.Actions[0], translator.BackendNameDescriptorKey, "ai_service_backend_name")
	verifyMetadataAction(t, streamDone.Actions[1], translator.ModelNameDescriptorKey, "model_name_override")
	require.True(t, proto.Equal(reqTime.Actions[2], streamDone.Actions[2]))
	require.True(t, streamDone.ApplyOnStreamDone)
	require.True(t, proto.Equal(quotaHitsAddend(), streamDone.HitsAddend))
}

func TestDefaultBucketStableAcrossRuleChanges(t *testing.T) {
	backend := &aigv1b1.AIServiceBackend{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "be"}}
	policy := aigv1a1.QuotaPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns"},
		Spec: aigv1a1.QuotaPolicySpec{
			TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{{Name: "be"}},
			PerModelQuotas: []aigv1a1.PerModelQuota{{
				ModelName: ptr.To("gpt-4"),
				Quota: aigv1a1.QuotaDefinition{
					DefaultBucket: aigv1a1.QuotaValue{Limit: 200, Duration: "1mo"},
				},
			}},
		},
	}

	// Rebuild both configs on restart and each edit, retaining only the RLS counters.
	counters := map[string]uint32{}
	var initialPath string
	var initialRequest, initialDone *routev3.RateLimit
	for step, headers := range [][]string{nil, nil, {"x-a"}, {"x-b"}, {"x-b", "x-c"}, {"x-b"}, nil} {
		quota := &policy.Spec.PerModelQuotas[0].Quota
		quota.BucketRules = nil
		for _, name := range headers {
			quota.BucketRules = append(quota.BucketRules, aigv1a1.QuotaRule{
				ClientSelectors: []egv1a1.RateLimitSelectCondition{{Headers: []egv1a1.HeaderMatch{{
					Name: name, Type: ptr.To(egv1a1.HeaderMatchExact), Value: ptr.To("unused"),
				}}}},
				Quota: aigv1a1.QuotaValue{Limit: 10, Duration: "1mo"},
			})
		}
		configs, err := translator.BuildRateLimitConfigs(&policy, []*aigv1b1.AIServiceBackend{backend})
		require.NoError(t, err)
		route := &routev3.Route{}
		require.NoError(t, enableQuotaRateLimitOnRoute(logr.Discard(), route, []aigv1a1.QuotaPolicy{policy}, nil))
		perRoute := &ratelimitfilterv3.RateLimitPerRoute{}
		require.NoError(t, route.TypedPerFilterConfig[quotaRateLimitFilterName].UnmarshalTo(perRoute))

		// No selector headers are sent. The default is last in each phase.
		require.Len(t, perRoute.RateLimits, 2*(len(headers)+1))
		request := perRoute.RateLimits[len(headers)]
		done := perRoute.RateLimits[len(perRoute.RateLimits)-1]
		require.Len(t, done.Actions, len(request.Actions))
		verifyMetadataAction(t, done.Actions[0], translator.BackendNameDescriptorKey, "ai_service_backend_name")
		verifyMetadataAction(t, done.Actions[1], translator.ModelNameDescriptorKey, "model_name_override")

		// Match the request against the actual RLS tree and charge the same path at stream end.
		var path string
		var leaf *rlsconfv3.RateLimitDescriptor
		children := configs[0].Descriptors
		for i, action := range request.Actions {
			key := action.GetGenericKey()
			require.NotNil(t, key)
			if i >= 2 {
				require.True(t, proto.Equal(action, done.Actions[i]))
			}
			index := slices.IndexFunc(children, func(d *rlsconfv3.RateLimitDescriptor) bool {
				return d.Key == key.DescriptorKey && d.Value == key.DescriptorValue
			})
			require.NotEqual(t, -1, index, "unmatched descriptor %v", key)
			leaf = children[index]
			path += "/" + leaf.Key + "=" + leaf.Value
			children = leaf.Descriptors
		}
		require.Equal(t, uint32(200), leaf.GetRateLimit().GetRequestsPerUnit())
		require.Equal(t, rlsconfv3.RateLimitUnit_MONTH, leaf.RateLimit.Unit)
		want := [3]int{429, 429, 429}
		if step == 0 {
			initialPath, initialRequest, initialDone = path, request, done
			want = [3]int{200, 200, 429}
		}
		var got [3]int
		for i := range got {
			got[i] = 429
			if counters[path] < leaf.RateLimit.RequestsPerUnit {
				got[i] = 200
				counters[path] += 112
			}
		}
		requestChanged, doneChanged := !proto.Equal(initialRequest, request), !proto.Equal(initialDone, done)
		if path != initialPath || requestChanged || doneChanged || got != want {
			t.Errorf("step %d: path=%s requestChanged=%t streamDoneChanged=%t got %v, want %v",
				step+1, path, requestChanged, doneChanged, got, want)
		}
	}
	if len(counters) != 1 || counters[initialPath] != 224 {
		t.Errorf("expected one counter at 224, got %v", counters)
	}
}

func TestQuotaHitsAddend(t *testing.T) {
	ha := quotaHitsAddend()
	require.NotNil(t, ha)
	expectedFormat := fmt.Sprintf("%%DYNAMIC_METADATA(%s:quota_cost)%%", aigv1b1.AIGatewayFilterMetadataNamespace)
	require.Equal(t, expectedFormat, ha.Format)
}

func TestZeroQuotaHitsAddend(t *testing.T) {
	ha := zeroQuotaHitsAddend()
	require.NotNil(t, ha)
	require.EqualValues(t, 0, ha.Number.Value)
	require.Empty(t, ha.Format)
}

func TestEnableQuotaRateLimitOnRoute_HitsAddend(t *testing.T) {
	t.Run("nil policies returns nil without patching route", func(t *testing.T) {
		route := &routev3.Route{Name: "test-route"}
		require.NoError(t, enableQuotaRateLimitOnRoute(logr.Discard(), route, nil, nil))
		require.Nil(t, route.TypedPerFilterConfig)
	})

	t.Run("bucket rule entries have request-time followed by stream-done at end", func(t *testing.T) {
		route := &routev3.Route{Name: "test-route"}
		policies := []aigv1a1.QuotaPolicy{
			{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
				Spec: aigv1a1.QuotaPolicySpec{
					TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{
						{Name: "test-backend"},
					},
					PerModelQuotas: []aigv1a1.PerModelQuota{
						{
							ModelName: ptr.To("gpt-4"),
							Quota: aigv1a1.QuotaDefinition{
								BucketRules: []aigv1a1.QuotaRule{
									{Quota: aigv1a1.QuotaValue{Limit: 100, Duration: "1m"}},
								},
								DefaultBucket: aigv1a1.QuotaValue{Limit: 10, Duration: "1m"},
							},
						},
					},
				},
			},
		}

		require.NoError(t, enableQuotaRateLimitOnRoute(logr.Discard(), route, policies, nil))

		perRoute := &ratelimitfilterv3.RateLimitPerRoute{}
		require.NoError(t, route.TypedPerFilterConfig[quotaRateLimitFilterName].UnmarshalTo(perRoute))

		// 1 bucket req-time + 1 default req-time + 2 stream-done at end = 4 entries.
		require.Len(t, perRoute.RateLimits, 4)
		// First 2 entries are request-time entries with an explicit zero
		// HitsAddend so the rate-limit service does not charge the default hit.
		for i := 0; i < 2; i++ {
			rl := perRoute.RateLimits[i]
			require.NotNil(t, rl.HitsAddend, "RateLimit entry %d should have HitsAddend", i)
			require.EqualValues(t, 0, rl.HitsAddend.Number.Value, "RateLimit entry %d should have zero HitsAddend", i)
			require.False(t, rl.ApplyOnStreamDone, "RateLimit entry %d should not have ApplyOnStreamDone", i)
		}
		// Last 2 entries are stream-done with HitsAddend.
		for i := 2; i < 4; i++ {
			rl := perRoute.RateLimits[i]
			require.NotNil(t, rl.HitsAddend, "RateLimit entry %d should have HitsAddend", i)
			require.NotEmpty(t, rl.HitsAddend.Format, "RateLimit entry %d should have HitsAddend format", i)
			require.True(t, rl.ApplyOnStreamDone, "RateLimit entry %d should have ApplyOnStreamDone", i)
		}
	})
}

func TestInjectQuotaRateLimitFilterIntoListeners_FullHCMChain(t *testing.T) {
	srv := &Server{
		quotaRateLimitTimeout:         5,
		quotaRateLimitFailureModeDeny: false,
	}

	// Simulate the typical HCM filter chain: health_check, header_to_metadata, router.
	// After injection, the ratelimit filter should be inserted before the router.
	hcm := &httpconnectionmanagerv3.HttpConnectionManager{
		HttpFilters: []*httpconnectionmanagerv3.HttpFilter{
			{Name: "envoy.filters.http.health_check"},
			{Name: "envoy.filters.http.header_to_metadata"},
			{Name: wellknown.Router},
		},
	}
	hcmAny := mustToAny(t, hcm)
	ln := &listenerv3.Listener{
		Name: "test-listener",
		FilterChains: []*listenerv3.FilterChain{
			{
				Filters: []*listenerv3.Filter{
					{
						Name:       wellknown.HTTPConnectionManager,
						ConfigType: &listenerv3.Filter_TypedConfig{TypedConfig: hcmAny},
					},
				},
			},
		},
	}

	require.NoError(t, srv.injectQuotaRateLimitFilterIntoListener(ln, translator.QuotaDomain))

	updatedHCM, _, err := findHCM(ln.FilterChains[0])
	require.NoError(t, err)
	require.Len(t, updatedHCM.HttpFilters, 4)

	// Verify ordering: health_check, header_to_metadata, ratelimit, router.
	require.Equal(t, "envoy.filters.http.health_check", updatedHCM.HttpFilters[0].Name)
	require.Equal(t, "envoy.filters.http.header_to_metadata", updatedHCM.HttpFilters[1].Name)
	require.Equal(t, quotaRateLimitFilterName, updatedHCM.HttpFilters[2].Name)
	require.False(t, updatedHCM.HttpFilters[2].Disabled)
	require.Equal(t, wellknown.Router, updatedHCM.HttpFilters[3].Name)

	// Verify the ratelimit filter's internal configuration.
	rlCfg := &ratelimitfilterv3.RateLimit{}
	require.NoError(t, updatedHCM.HttpFilters[2].GetTypedConfig().UnmarshalTo(rlCfg))
	require.Equal(t, translator.QuotaDomain, rlCfg.Domain)
	require.Equal(t, quotaRateLimitClusterName, rlCfg.RateLimitService.GrpcService.GetEnvoyGrpc().ClusterName)
	require.Equal(t, corev3.ApiVersion_V3, rlCfg.RateLimitService.TransportApiVersion)
	require.False(t, rlCfg.FailureModeDeny)
	require.True(t, rlCfg.DisableXEnvoyRatelimitedHeader)
	require.Equal(t, ratelimitfilterv3.RateLimit_DRAFT_VERSION_03, rlCfg.EnableXRatelimitHeaders)
}

func TestEnableQuotaRateLimitOnRoute_WithBucketRules(t *testing.T) {
	t.Run("exact header match generates HeaderValueMatch action", func(t *testing.T) {
		route := &routev3.Route{Name: "test-route"}
		policies := []aigv1a1.QuotaPolicy{
			{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
				Spec: aigv1a1.QuotaPolicySpec{
					TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{{Name: "test-backend"}},
					PerModelQuotas: []aigv1a1.PerModelQuota{
						{
							ModelName: ptr.To("gpt-4"),
							Quota: aigv1a1.QuotaDefinition{
								BucketRules: []aigv1a1.QuotaRule{
									{
										ClientSelectors: []egv1a1.RateLimitSelectCondition{
											{
												Headers: []egv1a1.HeaderMatch{
													{
														Name:  "x-api-key",
														Type:  ptr.To(egv1a1.HeaderMatchExact),
														Value: ptr.To("premium"),
													},
												},
											},
										},
										Quota: aigv1a1.QuotaValue{Limit: 100, Duration: "1m"},
									},
								},
								DefaultBucket: aigv1a1.QuotaValue{Limit: 10, Duration: "1m"},
							},
						},
					},
				},
			},
		}

		require.NoError(t, enableQuotaRateLimitOnRoute(logr.Discard(), route, policies, nil))

		perRoute := &ratelimitfilterv3.RateLimitPerRoute{}
		require.NoError(t, route.TypedPerFilterConfig[quotaRateLimitFilterName].UnmarshalTo(perRoute))

		// 1 bucket req-time + 1 default req-time + 2 stream-done (rule + default) = 4 RateLimit entries.
		require.Len(t, perRoute.RateLimits, 4)

		// Bucket rule request-time entry (index 0): backend_name + model_name + HeaderValueMatch = 3 actions.
		ruleEntry := perRoute.RateLimits[0]
		require.Len(t, ruleEntry.Actions, 3)

		hvm := ruleEntry.Actions[2].GetHeaderValueMatch()
		require.NotNil(t, hvm)
		expectedKey := translator.BucketRuleDescriptorKey(0, 0, "x-api-key", "premium")
		require.Equal(t, expectedKey, hvm.DescriptorKey)
		require.Equal(t, expectedKey, hvm.DescriptorValue)
		require.True(t, hvm.ExpectMatch.Value)
		require.Len(t, hvm.Headers, 1)
		require.Equal(t, "x-api-key", hvm.Headers[0].Name)
		require.Equal(t, "premium", hvm.Headers[0].GetStringMatch().GetExact())

		// Default bucket request-time entry (index 1): backend_name + model_name + GenericKey = 3 actions.
		defaultEntry := perRoute.RateLimits[1]
		require.Len(t, defaultEntry.Actions, 3)
		gk := defaultEntry.Actions[2].GetGenericKey()
		require.NotNil(t, gk)
		require.Equal(t, translator.DefaultBucketDescriptorKey, gk.DescriptorKey)
	})

	t.Run("distinct header generates RequestHeaders action", func(t *testing.T) {
		route := &routev3.Route{Name: "test-route"}
		policies := []aigv1a1.QuotaPolicy{
			{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
				Spec: aigv1a1.QuotaPolicySpec{
					TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{{Name: "test-backend"}},
					PerModelQuotas: []aigv1a1.PerModelQuota{
						{
							ModelName: ptr.To("gpt-4"),
							Quota: aigv1a1.QuotaDefinition{
								BucketRules: []aigv1a1.QuotaRule{
									{
										ClientSelectors: []egv1a1.RateLimitSelectCondition{
											{
												Headers: []egv1a1.HeaderMatch{
													{
														Name: "x-user-id",
														Type: ptr.To(egv1a1.HeaderMatchDistinct),
													},
												},
											},
										},
										Quota: aigv1a1.QuotaValue{Limit: 50, Duration: "1h"},
									},
								},
							},
						},
					},
				},
			},
		}

		require.NoError(t, enableQuotaRateLimitOnRoute(logr.Discard(), route, policies, nil))

		perRoute := &ratelimitfilterv3.RateLimitPerRoute{}
		require.NoError(t, route.TypedPerFilterConfig[quotaRateLimitFilterName].UnmarshalTo(perRoute))

		// 1 bucket req-time + 1 stream-done at end = 2 entries (no default bucket).
		require.Len(t, perRoute.RateLimits, 2)

		// Request-time bucket rule entry (index 0).
		ruleEntry := perRoute.RateLimits[0]
		require.Len(t, ruleEntry.Actions, 3)

		rh := ruleEntry.Actions[2].GetRequestHeaders()
		require.NotNil(t, rh)
		require.Equal(t, "x-user-id", rh.HeaderName)
		require.Equal(t, translator.BucketRuleDescriptorKey(0, 0, "x-user-id", ""), rh.DescriptorKey)
	})

	t.Run("regex header with invert", func(t *testing.T) {
		route := &routev3.Route{Name: "test-route"}
		policies := []aigv1a1.QuotaPolicy{
			{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
				Spec: aigv1a1.QuotaPolicySpec{
					TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{{Name: "test-backend"}},
					PerModelQuotas: []aigv1a1.PerModelQuota{
						{
							ModelName: ptr.To("claude"),
							Quota: aigv1a1.QuotaDefinition{
								BucketRules: []aigv1a1.QuotaRule{
									{
										ClientSelectors: []egv1a1.RateLimitSelectCondition{
											{
												Headers: []egv1a1.HeaderMatch{
													{
														Name:   "x-tier",
														Type:   ptr.To(egv1a1.HeaderMatchRegularExpression),
														Value:  ptr.To("premium|enterprise"),
														Invert: ptr.To(true),
													},
												},
											},
										},
										Quota: aigv1a1.QuotaValue{Limit: 5, Duration: "1m"},
									},
								},
							},
						},
					},
				},
			},
		}

		require.NoError(t, enableQuotaRateLimitOnRoute(logr.Discard(), route, policies, nil))

		perRoute := &ratelimitfilterv3.RateLimitPerRoute{}
		require.NoError(t, route.TypedPerFilterConfig[quotaRateLimitFilterName].UnmarshalTo(perRoute))

		// Request-time bucket rule entry (index 0).
		ruleEntry := perRoute.RateLimits[0]
		hvm := ruleEntry.Actions[2].GetHeaderValueMatch()
		require.NotNil(t, hvm)
		require.False(t, hvm.ExpectMatch.Value)
		require.Equal(t, "premium|enterprise", hvm.Headers[0].GetStringMatch().GetSafeRegex().Regex)
	})

	t.Run("empty client selectors uses GenericKey", func(t *testing.T) {
		route := &routev3.Route{Name: "test-route"}
		policies := []aigv1a1.QuotaPolicy{
			{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
				Spec: aigv1a1.QuotaPolicySpec{
					TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{{Name: "test-backend"}},
					PerModelQuotas: []aigv1a1.PerModelQuota{
						{
							ModelName: ptr.To("gpt-4"),
							Quota: aigv1a1.QuotaDefinition{
								BucketRules: []aigv1a1.QuotaRule{
									{
										Quota: aigv1a1.QuotaValue{Limit: 100, Duration: "1m"},
									},
								},
							},
						},
					},
				},
			},
		}

		require.NoError(t, enableQuotaRateLimitOnRoute(logr.Discard(), route, policies, nil))

		perRoute := &ratelimitfilterv3.RateLimitPerRoute{}
		require.NoError(t, route.TypedPerFilterConfig[quotaRateLimitFilterName].UnmarshalTo(perRoute))

		// Request-time bucket rule entry (index 0).
		ruleEntry := perRoute.RateLimits[0]
		gk := ruleEntry.Actions[2].GetGenericKey()
		require.NotNil(t, gk)
		require.Equal(t, translator.BucketRuleDescriptorKey(0, 0, "", ""), gk.DescriptorKey)
	})

	t.Run("multiple headers across selectors are flattened", func(t *testing.T) {
		route := &routev3.Route{Name: "test-route"}
		policies := []aigv1a1.QuotaPolicy{
			{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
				Spec: aigv1a1.QuotaPolicySpec{
					TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{{Name: "test-backend"}},
					PerModelQuotas: []aigv1a1.PerModelQuota{
						{
							ModelName: ptr.To("gpt-4"),
							Quota: aigv1a1.QuotaDefinition{
								BucketRules: []aigv1a1.QuotaRule{
									{
										ClientSelectors: []egv1a1.RateLimitSelectCondition{
											{
												Headers: []egv1a1.HeaderMatch{
													{Name: "x-api-key", Type: ptr.To(egv1a1.HeaderMatchExact), Value: ptr.To("premium")},
												},
											},
											{
												Headers: []egv1a1.HeaderMatch{
													{Name: "x-org", Type: ptr.To(egv1a1.HeaderMatchExact), Value: ptr.To("acme")},
												},
											},
										},
										Quota: aigv1a1.QuotaValue{Limit: 200, Duration: "1h"},
									},
								},
							},
						},
					},
				},
			},
		}

		require.NoError(t, enableQuotaRateLimitOnRoute(logr.Discard(), route, policies, nil))

		perRoute := &ratelimitfilterv3.RateLimitPerRoute{}
		require.NoError(t, route.TypedPerFilterConfig[quotaRateLimitFilterName].UnmarshalTo(perRoute))

		// Request-time bucket rule entry (index 0): backend_name + model_name + 2 header actions = 4 actions.
		ruleEntry := perRoute.RateLimits[0]
		require.Len(t, ruleEntry.Actions, 4)

		hvm0 := ruleEntry.Actions[2].GetHeaderValueMatch()
		require.NotNil(t, hvm0)
		require.Equal(t, translator.BucketRuleDescriptorKey(0, 0, "x-api-key", "premium"), hvm0.DescriptorKey)
		require.Equal(t, "x-api-key", hvm0.Headers[0].Name)

		hvm1 := ruleEntry.Actions[3].GetHeaderValueMatch()
		require.NotNil(t, hvm1)
		require.Equal(t, translator.BucketRuleDescriptorKey(0, 1, "x-org", "acme"), hvm1.DescriptorKey)
		require.Equal(t, "x-org", hvm1.Headers[0].Name)
	})

	t.Run("models without bucket rules do not add extra entries", func(t *testing.T) {
		route := &routev3.Route{Name: "test-route"}
		policies := []aigv1a1.QuotaPolicy{
			{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
				Spec: aigv1a1.QuotaPolicySpec{
					TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{{Name: "test-backend"}},
					PerModelQuotas: []aigv1a1.PerModelQuota{
						{
							ModelName: ptr.To("gpt-4"),
							Quota: aigv1a1.QuotaDefinition{
								DefaultBucket: aigv1a1.QuotaValue{Limit: 100, Duration: "1m"},
							},
						},
					},
				},
			},
		}

		require.NoError(t, enableQuotaRateLimitOnRoute(logr.Discard(), route, policies, nil))

		perRoute := &ratelimitfilterv3.RateLimitPerRoute{}
		require.NoError(t, route.TypedPerFilterConfig[quotaRateLimitFilterName].UnmarshalTo(perRoute))

		// 1 request-time + 1 stream-done at end for default bucket only (no bucket rules).
		require.Len(t, perRoute.RateLimits, 2)
	})

	t.Run("multiple policies with bucket rules aggregate entries", func(t *testing.T) {
		route := &routev3.Route{Name: "test-route"}
		policies := []aigv1a1.QuotaPolicy{
			{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
				Spec: aigv1a1.QuotaPolicySpec{
					TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{{Name: "test-backend"}},
					PerModelQuotas: []aigv1a1.PerModelQuota{
						{
							ModelName: ptr.To("gpt-4"),
							Quota: aigv1a1.QuotaDefinition{
								BucketRules: []aigv1a1.QuotaRule{
									{
										Quota: aigv1a1.QuotaValue{Limit: 100, Duration: "1m"},
									},
								},
								DefaultBucket: aigv1a1.QuotaValue{Limit: 10, Duration: "1m"},
							},
						},
					},
				},
			},
			{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
				Spec: aigv1a1.QuotaPolicySpec{
					TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{{Name: "test-backend"}},
					PerModelQuotas: []aigv1a1.PerModelQuota{
						{
							ModelName: ptr.To("claude"),
							Quota: aigv1a1.QuotaDefinition{
								BucketRules: []aigv1a1.QuotaRule{
									{
										Quota: aigv1a1.QuotaValue{Limit: 50, Duration: "1h"},
									},
								},
							},
						},
					},
				},
			},
		}

		require.NoError(t, enableQuotaRateLimitOnRoute(logr.Discard(), route, policies, nil))

		perRoute := &ratelimitfilterv3.RateLimitPerRoute{}
		require.NoError(t, route.TypedPerFilterConfig[quotaRateLimitFilterName].UnmarshalTo(perRoute))

		// gpt-4: 1 bucket req + 1 default req = 2; claude: 1 bucket req = 1;
		// + 2 stream-done (rule-0 deduped across models, gpt-4 default) = 5
		require.Len(t, perRoute.RateLimits, 5)
	})

	t.Run("nil model name in per-model quota is skipped", func(t *testing.T) {
		route := &routev3.Route{Name: "test-route"}
		policies := []aigv1a1.QuotaPolicy{
			{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
				Spec: aigv1a1.QuotaPolicySpec{
					TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{{Name: "test-backend"}},
					PerModelQuotas: []aigv1a1.PerModelQuota{
						{
							ModelName: nil,
							Quota:     aigv1a1.QuotaDefinition{},
						},
					},
				},
			},
		}

		require.NoError(t, enableQuotaRateLimitOnRoute(logr.Discard(), route, policies, nil))

		// No entries since nil model name with no bucket rules is skipped; returns nil early.
		require.Nil(t, route.TypedPerFilterConfig)
	})

	t.Run("multiple bucket rules for same model", func(t *testing.T) {
		route := &routev3.Route{Name: "test-route"}
		policies := []aigv1a1.QuotaPolicy{
			{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
				Spec: aigv1a1.QuotaPolicySpec{
					TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{{Name: "test-backend"}},
					PerModelQuotas: []aigv1a1.PerModelQuota{
						{
							ModelName: ptr.To("gpt-4"),
							Quota: aigv1a1.QuotaDefinition{
								BucketRules: []aigv1a1.QuotaRule{
									{
										ClientSelectors: []egv1a1.RateLimitSelectCondition{
											{Headers: []egv1a1.HeaderMatch{
												{Name: "x-api-key", Type: ptr.To(egv1a1.HeaderMatchExact), Value: ptr.To("premium")},
											}},
										},
										Quota: aigv1a1.QuotaValue{Limit: 200, Duration: "1m"},
									},
									{
										ClientSelectors: []egv1a1.RateLimitSelectCondition{
											{Headers: []egv1a1.HeaderMatch{
												{Name: "x-tier", Type: ptr.To(egv1a1.HeaderMatchExact), Value: ptr.To("free")},
											}},
										},
										Quota: aigv1a1.QuotaValue{Limit: 10, Duration: "1m"},
									},
								},
								DefaultBucket: aigv1a1.QuotaValue{Limit: 50, Duration: "1m"},
							},
						},
					},
				},
			},
		}

		require.NoError(t, enableQuotaRateLimitOnRoute(logr.Discard(), route, policies, nil))

		perRoute := &ratelimitfilterv3.RateLimitPerRoute{}
		require.NoError(t, route.TypedPerFilterConfig[quotaRateLimitFilterName].UnmarshalTo(perRoute))

		// 2 bucket req-time + 1 default req-time + 3 stream-done (rule 0, rule 1, default) = 6
		require.Len(t, perRoute.RateLimits, 6)

		// Verify bucket rule 0 (request-time entry at index 0)
		r0 := perRoute.RateLimits[0]
		require.Len(t, r0.Actions, 3) // backend_name + model_name + 1 header
		hvm0 := r0.Actions[2].GetHeaderValueMatch()
		require.NotNil(t, hvm0)
		require.Equal(t, translator.BucketRuleDescriptorKey(0, 0, "x-api-key", "premium"), hvm0.DescriptorKey)
		require.Equal(t, "x-api-key", hvm0.Headers[0].Name)

		// Verify bucket rule 1 (request-time entry at index 1)
		r1 := perRoute.RateLimits[1]
		require.Len(t, r1.Actions, 3)
		hvm1 := r1.Actions[2].GetHeaderValueMatch()
		require.NotNil(t, hvm1)
		require.Equal(t, translator.BucketRuleDescriptorKey(1, 0, "x-tier", "free"), hvm1.DescriptorKey)
		require.Equal(t, "x-tier", hvm1.Headers[0].Name)

		// Verify default bucket (request-time entry at index 2)
		dfl := perRoute.RateLimits[2]
		require.Len(t, dfl.Actions, 3)
		gk := dfl.Actions[2].GetGenericKey()
		require.NotNil(t, gk)
		require.Equal(t, translator.DefaultBucketDescriptorKey, gk.DescriptorKey)

		// Verify stream-done entry for rule 0 (index 3): base actions + HeaderValueMatch(expect_match=true)
		sd0 := perRoute.RateLimits[3]
		require.True(t, sd0.ApplyOnStreamDone)
		require.Len(t, sd0.Actions, 3)
		sdHvm0 := sd0.Actions[2].GetHeaderValueMatch()
		require.NotNil(t, sdHvm0)
		require.Equal(t, translator.BucketRuleDescriptorKey(0, 0, "x-api-key", "premium"), sdHvm0.DescriptorKey)
		require.True(t, sdHvm0.ExpectMatch.Value)
		require.Equal(t, "x-api-key", sdHvm0.Headers[0].Name)

		// Verify stream-done entry for rule 1 (index 4): base actions + HeaderValueMatch(expect_match=true)
		sd1 := perRoute.RateLimits[4]
		require.True(t, sd1.ApplyOnStreamDone)
		require.Len(t, sd1.Actions, 3)
		sdHvm1 := sd1.Actions[2].GetHeaderValueMatch()
		require.NotNil(t, sdHvm1)
		require.Equal(t, translator.BucketRuleDescriptorKey(1, 0, "x-tier", "free"), sdHvm1.DescriptorKey)
		require.True(t, sdHvm1.ExpectMatch.Value)
		require.Equal(t, "x-tier", sdHvm1.Headers[0].Name)

		// Verify stream-done entry for default bucket (index 5): base actions + GenericKey (always fires)
		sdDfl := perRoute.RateLimits[5]
		require.True(t, sdDfl.ApplyOnStreamDone)
		require.Len(t, sdDfl.Actions, 3)
		sdDflGk := sdDfl.Actions[2].GetGenericKey()
		require.NotNil(t, sdDflGk)
		require.Equal(t, translator.DefaultBucketDescriptorKey, sdDflGk.DescriptorKey)
	})

	t.Run("multiple policies same model different backends different selectors", func(t *testing.T) {
		route := &routev3.Route{Name: "test-route"}
		policies := []aigv1a1.QuotaPolicy{
			{
				ObjectMeta: metav1.ObjectMeta{Namespace: "gateway", UID: "uid-1"},
				Spec: aigv1a1.QuotaPolicySpec{
					TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{{Name: "backend-a"}},
					PerModelQuotas: []aigv1a1.PerModelQuota{
						{
							ModelName: ptr.To("gpt-4"),
							Quota: aigv1a1.QuotaDefinition{
								BucketRules: []aigv1a1.QuotaRule{
									{
										ClientSelectors: []egv1a1.RateLimitSelectCondition{
											{Headers: []egv1a1.HeaderMatch{
												{Name: "foo", Type: ptr.To(egv1a1.HeaderMatchExact), Value: ptr.To("bar")},
											}},
										},
										Quota: aigv1a1.QuotaValue{Limit: 200, Duration: "1m"},
									},
								},
								DefaultBucket: aigv1a1.QuotaValue{Limit: 100, Duration: "1m"},
							},
						},
					},
				},
			},
			{
				ObjectMeta: metav1.ObjectMeta{Namespace: "gateway", UID: "uid-2"},
				Spec: aigv1a1.QuotaPolicySpec{
					TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{{Name: "backend-b"}},
					PerModelQuotas: []aigv1a1.PerModelQuota{
						{
							ModelName: ptr.To("gpt-4"),
							Quota: aigv1a1.QuotaDefinition{
								BucketRules: []aigv1a1.QuotaRule{
									{
										ClientSelectors: []egv1a1.RateLimitSelectCondition{
											{Headers: []egv1a1.HeaderMatch{
												{Name: "foo2", Type: ptr.To(egv1a1.HeaderMatchExact), Value: ptr.To("bar")},
											}},
										},
										Quota: aigv1a1.QuotaValue{Limit: 300, Duration: "1m"},
									},
								},
								DefaultBucket: aigv1a1.QuotaValue{Limit: 50, Duration: "1m"},
							},
						},
					},
				},
			},
		}

		require.NoError(t, enableQuotaRateLimitOnRoute(logr.Discard(), route, policies, nil))

		perRoute := &ratelimitfilterv3.RateLimitPerRoute{}
		require.NoError(t, route.TypedPerFilterConfig[quotaRateLimitFilterName].UnmarshalTo(perRoute))

		// Policy 1: 1 bucket req + 1 default req = 2
		// Policy 2: 1 bucket req + 1 default req = 2
		// Stream-done: 2 bucket rule (different selectors) + 1 default (deduped) = 3
		// Total: 4 req-time + 3 stream-done = 7
		require.Len(t, perRoute.RateLimits, 7)

		// Verify stream-done entries: indices 4, 5, 6 are stream-done.
		// Order: bucket foo=bar, default (both from policy 1 loop), then bucket foo2=bar (policy 2 loop).

		// Stream-done for bucket rule with foo=bar (from policy 1).
		sd0 := perRoute.RateLimits[4]
		require.True(t, sd0.ApplyOnStreamDone)
		sdHvm0 := sd0.Actions[2].GetHeaderValueMatch()
		require.NotNil(t, sdHvm0)
		require.Equal(t, "foo", sdHvm0.Headers[0].Name)

		// Stream-done for default bucket (deduped across both policies, added during policy 1 loop).
		sdDfl := perRoute.RateLimits[5]
		require.True(t, sdDfl.ApplyOnStreamDone)
		sdDflGk := sdDfl.Actions[2].GetGenericKey()
		require.NotNil(t, sdDflGk)

		// Stream-done for bucket rule with foo2=bar (from policy 2) — must NOT be deduped.
		sd1 := perRoute.RateLimits[6]
		require.True(t, sd1.ApplyOnStreamDone)
		sdHvm1 := sd1.Actions[2].GetHeaderValueMatch()
		require.NotNil(t, sdHvm1)
		require.Equal(t, "foo2", sdHvm1.Headers[0].Name)
	})

	t.Run("multiple policies same model same selectors are deduped", func(t *testing.T) {
		route := &routev3.Route{Name: "test-route"}
		policies := []aigv1a1.QuotaPolicy{
			{
				ObjectMeta: metav1.ObjectMeta{Namespace: "gateway", UID: "uid-1"},
				Spec: aigv1a1.QuotaPolicySpec{
					TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{{Name: "backend-a"}},
					PerModelQuotas: []aigv1a1.PerModelQuota{
						{
							ModelName: ptr.To("gpt-4"),
							Quota: aigv1a1.QuotaDefinition{
								BucketRules: []aigv1a1.QuotaRule{
									{
										ClientSelectors: []egv1a1.RateLimitSelectCondition{
											{Headers: []egv1a1.HeaderMatch{
												{Name: "foo", Type: ptr.To(egv1a1.HeaderMatchExact), Value: ptr.To("bar")},
											}},
										},
										Quota: aigv1a1.QuotaValue{Limit: 200, Duration: "1m"},
									},
								},
								DefaultBucket: aigv1a1.QuotaValue{Limit: 100, Duration: "1m"},
							},
						},
					},
				},
			},
			{
				ObjectMeta: metav1.ObjectMeta{Namespace: "gateway", UID: "uid-2"},
				Spec: aigv1a1.QuotaPolicySpec{
					TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{{Name: "backend-b"}},
					PerModelQuotas: []aigv1a1.PerModelQuota{
						{
							ModelName: ptr.To("gpt-4"),
							Quota: aigv1a1.QuotaDefinition{
								BucketRules: []aigv1a1.QuotaRule{
									{
										ClientSelectors: []egv1a1.RateLimitSelectCondition{
											{Headers: []egv1a1.HeaderMatch{
												{Name: "foo", Type: ptr.To(egv1a1.HeaderMatchExact), Value: ptr.To("bar")},
											}},
										},
										Quota: aigv1a1.QuotaValue{Limit: 100, Duration: "1m"},
									},
								},
								DefaultBucket: aigv1a1.QuotaValue{Limit: 50, Duration: "1m"},
							},
						},
					},
				},
			},
		}

		require.NoError(t, enableQuotaRateLimitOnRoute(logr.Discard(), route, policies, nil))

		perRoute := &ratelimitfilterv3.RateLimitPerRoute{}
		require.NoError(t, route.TypedPerFilterConfig[quotaRateLimitFilterName].UnmarshalTo(perRoute))

		// Policy 1: 1 bucket req + 1 default req = 2
		// Policy 2: 1 bucket req + 1 default req = 2
		// Stream-done: 1 bucket rule (same model+headers deduped across backends) + 1 default = 2
		// Total: 4 req-time + 2 stream-done = 6
		require.Len(t, perRoute.RateLimits, 6)
	})

	t.Run("nil policies list", func(t *testing.T) {
		route := &routev3.Route{Name: "test-route"}
		require.NoError(t, enableQuotaRateLimitOnRoute(logr.Discard(), route, nil, nil))
		require.Nil(t, route.TypedPerFilterConfig)
	})

	t.Run("empty policies list", func(t *testing.T) {
		route := &routev3.Route{Name: "test-route"}
		require.NoError(t, enableQuotaRateLimitOnRoute(logr.Discard(), route, []aigv1a1.QuotaPolicy{}, nil))
		require.Nil(t, route.TypedPerFilterConfig)
	})
}

func TestBuildStringMatcher(t *testing.T) {
	t.Run("exact match", func(t *testing.T) {
		header := egv1a1.HeaderMatch{
			Name:  "x-api-key",
			Type:  ptr.To(egv1a1.HeaderMatchExact),
			Value: ptr.To("premium"),
		}
		sm := buildStringMatcher(header)
		require.Equal(t, "premium", sm.GetExact())
	})

	t.Run("regex match", func(t *testing.T) {
		header := egv1a1.HeaderMatch{
			Name:  "x-tier",
			Type:  ptr.To(egv1a1.HeaderMatchRegularExpression),
			Value: ptr.To("premium|enterprise"),
		}
		sm := buildStringMatcher(header)
		require.Equal(t, "premium|enterprise", sm.GetSafeRegex().Regex)
	})

	t.Run("nil type defaults to exact", func(t *testing.T) {
		header := egv1a1.HeaderMatch{
			Name:  "x-key",
			Type:  nil,
			Value: ptr.To("value"),
		}
		sm := buildStringMatcher(header)
		require.Equal(t, "value", sm.GetExact())
	})

	t.Run("nil value with exact type returns empty exact", func(t *testing.T) {
		header := egv1a1.HeaderMatch{
			Name:  "x-key",
			Type:  ptr.To(egv1a1.HeaderMatchExact),
			Value: nil,
		}
		sm := buildStringMatcher(header)
		require.Empty(t, sm.GetExact())
	})

	t.Run("nil value with regex type returns empty exact fallback", func(t *testing.T) {
		header := egv1a1.HeaderMatch{
			Name:  "x-key",
			Type:  ptr.To(egv1a1.HeaderMatchRegularExpression),
			Value: nil,
		}
		sm := buildStringMatcher(header)
		require.Empty(t, sm.GetExact())
	})

	t.Run("nil value and nil type returns empty exact", func(t *testing.T) {
		header := egv1a1.HeaderMatch{
			Name: "x-key",
		}
		sm := buildStringMatcher(header)
		require.Empty(t, sm.GetExact())
	})
}

func TestBuildBucketRuleLimitEntries(t *testing.T) {
	oneTarget := []gwapiv1a2.NamespacedPolicyTargetReference{
		{Name: "test-backend"},
	}

	t.Run("no bucket rules or default returns nil", func(t *testing.T) {
		quota := &aigv1a1.QuotaDefinition{}
		entries := buildBucketRuleLimitEntries("gpt-4", "default", quota, oneTarget, nil)
		require.Nil(t, entries)
	})

	t.Run("single bucket rule with no default", func(t *testing.T) {
		quota := &aigv1a1.QuotaDefinition{
			BucketRules: []aigv1a1.QuotaRule{
				{
					Quota: aigv1a1.QuotaValue{Limit: 100, Duration: "1m"},
				},
			},
		}
		entries := buildBucketRuleLimitEntries("gpt-4", "default", quota, oneTarget, nil)
		require.Len(t, entries, 1) // 1 request-time only (stream-done added by enableQuotaRateLimitOnRoute)
		// Request-time entry: backend_name + model_name + GenericKey = 3 actions
		require.Len(t, entries[0].Actions, 3)
		gk := entries[0].Actions[2].GetGenericKey()
		require.NotNil(t, gk)
		require.NotNil(t, entries[0].HitsAddend)
		require.EqualValues(t, 0, entries[0].HitsAddend.Number.Value)
		require.False(t, entries[0].ApplyOnStreamDone)
	})

	t.Run("single bucket rule with default", func(t *testing.T) {
		quota := &aigv1a1.QuotaDefinition{
			BucketRules: []aigv1a1.QuotaRule{
				{Quota: aigv1a1.QuotaValue{Limit: 100, Duration: "1m"}},
			},
			DefaultBucket: aigv1a1.QuotaValue{Limit: 10, Duration: "1m"},
		}
		entries := buildBucketRuleLimitEntries("gpt-4", "default", quota, oneTarget, nil)
		require.Len(t, entries, 2) // 1 bucket req-time + 1 default req-time (no stream-done)

		// Default bucket request-time entry (index 1)
		defaultEntry := entries[1]
		require.Len(t, defaultEntry.Actions, 3)
		gk := defaultEntry.Actions[2].GetGenericKey()
		require.NotNil(t, gk)
		require.Equal(t, translator.DefaultBucketDescriptorKey, gk.DescriptorKey)
		require.Equal(t, translator.DefaultBucketDescriptorKey, gk.DescriptorValue)
		require.NotNil(t, defaultEntry.HitsAddend)
		require.EqualValues(t, 0, defaultEntry.HitsAddend.Number.Value)
		require.False(t, defaultEntry.ApplyOnStreamDone)
	})

	t.Run("zero limit default bucket is not added", func(t *testing.T) {
		quota := &aigv1a1.QuotaDefinition{
			BucketRules: []aigv1a1.QuotaRule{
				{Quota: aigv1a1.QuotaValue{Limit: 100, Duration: "1m"}},
			},
			DefaultBucket: aigv1a1.QuotaValue{Limit: 0},
		}
		entries := buildBucketRuleLimitEntries("gpt-4", "default", quota, oneTarget, nil)
		require.Len(t, entries, 1) // 1 request-time only (no default, no stream-done)
	})

	t.Run("bucket rule with client selectors", func(t *testing.T) {
		quota := &aigv1a1.QuotaDefinition{
			BucketRules: []aigv1a1.QuotaRule{
				{
					ClientSelectors: []egv1a1.RateLimitSelectCondition{
						{
							Headers: []egv1a1.HeaderMatch{
								{Name: "x-api-key", Type: ptr.To(egv1a1.HeaderMatchExact), Value: ptr.To("premium")},
							},
						},
					},
					Quota: aigv1a1.QuotaValue{Limit: 100, Duration: "1m"},
				},
			},
		}
		entries := buildBucketRuleLimitEntries("gpt-4", "default", quota, oneTarget, nil)
		require.Len(t, entries, 1) // 1 request-time only (stream-done added by enableQuotaRateLimitOnRoute)
		// Request-time entry: backend_name + model_name + 1 header match = 3 actions
		require.Len(t, entries[0].Actions, 3)
		hvm := entries[0].Actions[2].GetHeaderValueMatch()
		require.NotNil(t, hvm)
		require.NotNil(t, entries[0].HitsAddend)
		require.EqualValues(t, 0, entries[0].HitsAddend.Number.Value)
	})

	t.Run("request-time entries use GenericKey", func(t *testing.T) {
		quota := &aigv1a1.QuotaDefinition{
			BucketRules: []aigv1a1.QuotaRule{
				{Quota: aigv1a1.QuotaValue{Limit: 100, Duration: "1m"}},
			},
		}
		entries := buildBucketRuleLimitEntries("gpt-4", "default", quota, oneTarget, nil)
		require.Len(t, entries, 1) // request-time only (stream-done added by enableQuotaRateLimitOnRoute)

		// Request-time entry: GenericKey actions for backend_name and model_name.
		reqTime := entries[0]
		require.Equal(t, translator.BackendNameDescriptorKey, reqTime.Actions[0].GetGenericKey().DescriptorKey)
		require.Equal(t, "default/test-backend", reqTime.Actions[0].GetGenericKey().DescriptorValue)
		require.Equal(t, translator.ModelNameDescriptorKey, reqTime.Actions[1].GetGenericKey().DescriptorKey)
		require.Equal(t, "gpt-4", reqTime.Actions[1].GetGenericKey().DescriptorValue)
		require.NotNil(t, reqTime.HitsAddend)
		require.EqualValues(t, 0, reqTime.HitsAddend.Number.Value)
	})
}

func TestEnableQuotaRateLimitOnRoute_MultiplePerModelQuotas(t *testing.T) {
	route := &routev3.Route{Name: "test-route"}
	policies := []aigv1a1.QuotaPolicy{
		{
			ObjectMeta: metav1.ObjectMeta{Namespace: "gateway"},
			Spec: aigv1a1.QuotaPolicySpec{
				TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{
					{Name: "bedrock-backend"},
				},
				PerModelQuotas: []aigv1a1.PerModelQuota{
					{
						ModelName: ptr.To("claude-sonnet-4-6"),
						Quota: aigv1a1.QuotaDefinition{
							DefaultBucket: aigv1a1.QuotaValue{Limit: 200, Duration: "1m"},
						},
					},
					{
						ModelName: ptr.To("claude-haiku-4-5"),
						Quota: aigv1a1.QuotaDefinition{
							DefaultBucket: aigv1a1.QuotaValue{Limit: 500, Duration: "1m"},
						},
					},
				},
			},
		},
	}

	t.Run("filters by backend override, only matching model included", func(t *testing.T) {
		modelInfo := &routeModelInfo{
			backendModels: map[string][]string{"gateway/bedrock-backend": {"claude-sonnet-4-6"}},
		}
		require.NoError(t, enableQuotaRateLimitOnRoute(logr.Discard(), route, policies, modelInfo))

		perRoute := &ratelimitfilterv3.RateLimitPerRoute{}
		require.NoError(t, route.TypedPerFilterConfig[quotaRateLimitFilterName].UnmarshalTo(perRoute))

		// Only claude-sonnet-4-6 included (simple case: 1 req-time + 1 stream-done at end).
		require.Len(t, perRoute.RateLimits, 2)
		require.Equal(t, "claude-sonnet-4-6", perRoute.RateLimits[0].Actions[1].GetGenericKey().DescriptorValue)
	})

	t.Run("nil modelInfo includes all models", func(t *testing.T) {
		route2 := &routev3.Route{Name: "test-route-2"}
		require.NoError(t, enableQuotaRateLimitOnRoute(logr.Discard(), route2, policies, nil))

		perRoute := &ratelimitfilterv3.RateLimitPerRoute{}
		require.NoError(t, route2.TypedPerFilterConfig[quotaRateLimitFilterName].UnmarshalTo(perRoute))

		// Both models included: 2 req-time + 1 stream-done (simple deduped across models) = 3.
		require.Len(t, perRoute.RateLimits, 3)
	})

	t.Run("default bucket matches an explicitly namespaced target", func(t *testing.T) {
		route4 := &routev3.Route{Name: "test-route-4"}
		crossNamespacePolicy := []aigv1a1.QuotaPolicy{{
			ObjectMeta: metav1.ObjectMeta{Namespace: "policy-ns"},
			Spec: aigv1a1.QuotaPolicySpec{
				TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{{
					Name:      "bedrock-backend",
					Namespace: ptr.To(gwapiv1a2.Namespace("backend-ns")),
				}},
				PerModelQuotas: []aigv1a1.PerModelQuota{{
					ModelName: ptr.To("claude-sonnet-4-6"),
					Quota: aigv1a1.QuotaDefinition{
						DefaultBucket: aigv1a1.QuotaValue{Limit: 200, Duration: "1m"},
					},
				}},
			},
		}}
		modelInfo := &routeModelInfo{
			backendModels: map[string][]string{
				"backend-ns/bedrock-backend": {"claude-sonnet-4-6"},
			},
		}
		require.NoError(t, enableQuotaRateLimitOnRoute(logr.Discard(), route4, crossNamespacePolicy, modelInfo))

		perRoute := &ratelimitfilterv3.RateLimitPerRoute{}
		require.NoError(t, route4.TypedPerFilterConfig[quotaRateLimitFilterName].UnmarshalTo(perRoute))
		require.Len(t, perRoute.RateLimits, 2)
		require.Equal(t, "backend-ns/bedrock-backend",
			perRoute.RateLimits[0].Actions[0].GetGenericKey().DescriptorValue)
	})

	t.Run("rules-only model cannot inherit another model's dynamic default", func(t *testing.T) {
		policy := policies[0].DeepCopy()
		quotas := policy.Spec.PerModelQuotas
		quotas[0].Quota.DefaultBucket.FromMetadata = &aigv1a1.QuotaLimitFromMetadata{Namespace: "auth", Key: "a"}
		quotas[1].Quota = aigv1a1.QuotaDefinition{
			BucketRules: []aigv1a1.QuotaRule{{Quota: aigv1a1.QuotaValue{Limit: 50, Duration: "1m"}}},
		}
		modelInfo := &routeModelInfo{
			backendModels: map[string][]string{"gateway/bedrock-backend": {"claude-sonnet-4-6", "claude-haiku-4-5"}},
		}
		r := &routev3.Route{}
		require.NoError(t, enableQuotaRateLimitOnRoute(logr.Discard(), r, []aigv1a1.QuotaPolicy{*policy}, modelInfo))
		perRoute := &ratelimitfilterv3.RateLimitPerRoute{}
		require.NoError(t, r.TypedPerFilterConfig[quotaRateLimitFilterName].UnmarshalTo(perRoute))
		require.Len(t, perRoute.RateLimits, 4)
		require.Equal(t, "a", perRoute.RateLimits[0].Limit.GetDynamicMetadata().MetadataKey.Path[0].GetKey())
		requireScopedDefaultDebits(t, perRoute, perRoute.RateLimits[0])
	})

	mixedModelRateLimits := func(t *testing.T, sonnet, haiku *aigv1a1.QuotaLimitFromMetadata) *ratelimitfilterv3.RateLimitPerRoute {
		t.Helper()
		route3 := &routev3.Route{Name: "test-route-3"}
		mixedPolicies := []aigv1a1.QuotaPolicy{
			{
				ObjectMeta: metav1.ObjectMeta{Namespace: "gateway"},
				Spec: aigv1a1.QuotaPolicySpec{
					TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{
						{Name: "bedrock-backend"},
						{Name: "bedrock-backend-haiku"},
					},
					PerModelQuotas: []aigv1a1.PerModelQuota{
						{
							ModelName: ptr.To("claude-sonnet-4-6"),
							Quota: aigv1a1.QuotaDefinition{
								BucketRules: []aigv1a1.QuotaRule{
									{
										ClientSelectors: []egv1a1.RateLimitSelectCondition{
											{Headers: []egv1a1.HeaderMatch{
												{Name: "x-tier", Type: ptr.To(egv1a1.HeaderMatchExact), Value: ptr.To("premium")},
											}},
										},
										Quota: aigv1a1.QuotaValue{Limit: 1000, Duration: "1m"},
									},
								},
								DefaultBucket: aigv1a1.QuotaValue{Limit: 100, Duration: "1m", FromMetadata: sonnet},
							},
						},
						{
							ModelName: ptr.To("claude-haiku-4-5"),
							Quota: aigv1a1.QuotaDefinition{
								DefaultBucket: aigv1a1.QuotaValue{Limit: 500, Duration: "1m", FromMetadata: haiku},
							},
						},
					},
				},
			},
		}
		modelInfo := &routeModelInfo{
			backendModels: map[string][]string{
				"gateway/bedrock-backend":       {"claude-sonnet-4-6"},
				"gateway/bedrock-backend-haiku": {"claude-haiku-4-5"},
			},
		}
		require.NoError(t, enableQuotaRateLimitOnRoute(logr.Discard(), route3, mixedPolicies, modelInfo))

		perRoute := &ratelimitfilterv3.RateLimitPerRoute{}
		require.NoError(t, route3.TypedPerFilterConfig[quotaRateLimitFilterName].UnmarshalTo(perRoute))
		return perRoute
	}

	t.Run("model with bucket rules and model without are handled correctly", func(t *testing.T) {
		perRoute := mixedModelRateLimits(t, nil, nil)

		// Six request-time entries across two targets, plus one rule and one shared default at stream end.
		require.Len(t, perRoute.RateLimits, 8)
		for _, limit := range perRoute.RateLimits[:6] {
			require.False(t, limit.ApplyOnStreamDone)
		}

		// Verify sonnet bucket rule uses policy model name (not ModelNameOverride).
		sonnetBucketReqTime := perRoute.RateLimits[0]
		require.Equal(t, translator.BucketRuleDescriptorKey(0, 0, "x-tier", "premium"),
			sonnetBucketReqTime.Actions[2].GetHeaderValueMatch().DescriptorKey)

		// Stream-done entries use policy model name consistently with request-time.
		sonnetRuleSD := perRoute.RateLimits[6]
		require.True(t, sonnetRuleSD.ApplyOnStreamDone)
		sdHvm := sonnetRuleSD.Actions[2].GetHeaderValueMatch()
		require.NotNil(t, sdHvm)
		require.Equal(t, translator.BucketRuleDescriptorKey(0, 0, "x-tier", "premium"), sdHvm.DescriptorKey)

		defaultSD := perRoute.RateLimits[7]
		require.True(t, defaultSD.ApplyOnStreamDone)
		require.Nil(t, defaultSD.Limit)
		sdGk := defaultSD.Actions[2].GetGenericKey()
		require.NotNil(t, sdGk)
		require.Equal(t, translator.DefaultBucketDescriptorKey, sdGk.DescriptorKey)
	})

	t.Run("models with and without rules share equal dynamic overrides", func(t *testing.T) {
		perRoute := mixedModelRateLimits(t, &aigv1a1.QuotaLimitFromMetadata{Namespace: "auth", Key: "total_limit"},
			&aigv1a1.QuotaLimitFromMetadata{Namespace: "auth", Key: "total_limit"})
		require.Len(t, perRoute.RateLimits, 8)
		override := perRoute.RateLimits[5].Limit
		require.Equal(t, "total_limit", override.GetDynamicMetadata().MetadataKey.Path[0].GetKey())

		defaultSD := perRoute.RateLimits[7]
		require.True(t, defaultSD.ApplyOnStreamDone)
		require.True(t, proto.Equal(override, defaultSD.Limit))
		verifyMetadataAction(t, defaultSD.Actions[0], translator.BackendNameDescriptorKey, "ai_service_backend_name")
		require.Equal(t, translator.DefaultBucketDescriptorKey, defaultSD.Actions[2].GetGenericKey().DescriptorKey)
	})

	t.Run("static default stays static when the other model has metadata", func(t *testing.T) {
		perRoute := mixedModelRateLimits(t, nil, &aigv1a1.QuotaLimitFromMetadata{Namespace: "auth", Key: "total_limit"})
		require.Nil(t, perRoute.RateLimits[1].Limit)
		requireScopedDefaultDebits(t, perRoute, perRoute.RateLimits[1], perRoute.RateLimits[5])
	})

	t.Run("models with and without rules retain distinct dynamic overrides", func(t *testing.T) {
		perRoute := mixedModelRateLimits(t, &aigv1a1.QuotaLimitFromMetadata{Namespace: "auth", Key: "a"},
			&aigv1a1.QuotaLimitFromMetadata{Namespace: "auth", Key: "b"})
		require.Equal(t, "a", perRoute.RateLimits[1].Limit.GetDynamicMetadata().MetadataKey.Path[0].GetKey())
		require.Equal(t, "b", perRoute.RateLimits[5].Limit.GetDynamicMetadata().MetadataKey.Path[0].GetKey())
		requireScopedDefaultDebits(t, perRoute, perRoute.RateLimits[1], perRoute.RateLimits[5])
	})
}

func TestBuildClientSelectorActions(t *testing.T) {
	t.Run("empty selectors returns GenericKey", func(t *testing.T) {
		actions := buildClientSelectorActions(0, nil)
		require.Len(t, actions, 1)
		gk := actions[0].GetGenericKey()
		require.NotNil(t, gk)
		require.Equal(t, translator.BucketRuleDescriptorKey(0, 0, "", ""), gk.DescriptorKey)
	})

	t.Run("selectors with no headers returns GenericKey", func(t *testing.T) {
		selectors := []egv1a1.RateLimitSelectCondition{
			{}, // no headers
		}
		actions := buildClientSelectorActions(0, selectors)
		require.Len(t, actions, 1)
		gk := actions[0].GetGenericKey()
		require.NotNil(t, gk)
	})

	t.Run("single header exact match", func(t *testing.T) {
		selectors := []egv1a1.RateLimitSelectCondition{
			{
				Headers: []egv1a1.HeaderMatch{
					{Name: "x-api-key", Type: ptr.To(egv1a1.HeaderMatchExact), Value: ptr.To("premium")},
				},
			},
		}
		actions := buildClientSelectorActions(0, selectors)
		require.Len(t, actions, 1)
		hvm := actions[0].GetHeaderValueMatch()
		require.NotNil(t, hvm)
		require.Equal(t, translator.BucketRuleDescriptorKey(0, 0, "x-api-key", "premium"), hvm.DescriptorKey)
	})

	t.Run("single header distinct match", func(t *testing.T) {
		selectors := []egv1a1.RateLimitSelectCondition{
			{
				Headers: []egv1a1.HeaderMatch{
					{Name: "x-user-id", Type: ptr.To(egv1a1.HeaderMatchDistinct)},
				},
			},
		}
		actions := buildClientSelectorActions(0, selectors)
		require.Len(t, actions, 1)
		rh := actions[0].GetRequestHeaders()
		require.NotNil(t, rh)
		require.Equal(t, "x-user-id", rh.HeaderName)
		require.Equal(t, translator.BucketRuleDescriptorKey(0, 0, "x-user-id", ""), rh.DescriptorKey)
	})

	t.Run("multiple headers across selectors flattened", func(t *testing.T) {
		selectors := []egv1a1.RateLimitSelectCondition{
			{
				Headers: []egv1a1.HeaderMatch{
					{Name: "h1", Type: ptr.To(egv1a1.HeaderMatchExact), Value: ptr.To("v1")},
				},
			},
			{
				Headers: []egv1a1.HeaderMatch{
					{Name: "h2", Type: ptr.To(egv1a1.HeaderMatchExact), Value: ptr.To("v2")},
					{Name: "h3", Type: ptr.To(egv1a1.HeaderMatchDistinct)},
				},
			},
		}
		actions := buildClientSelectorActions(1, selectors)
		require.Len(t, actions, 3) // 3 headers total

		// h1: HeaderValueMatch
		require.NotNil(t, actions[0].GetHeaderValueMatch())
		require.Equal(t, translator.BucketRuleDescriptorKey(1, 0, "h1", "v1"), actions[0].GetHeaderValueMatch().DescriptorKey)

		// h2: HeaderValueMatch
		require.NotNil(t, actions[1].GetHeaderValueMatch())
		require.Equal(t, translator.BucketRuleDescriptorKey(1, 1, "h2", "v2"), actions[1].GetHeaderValueMatch().DescriptorKey)

		// h3: RequestHeaders (Distinct)
		require.NotNil(t, actions[2].GetRequestHeaders())
		require.Equal(t, translator.BucketRuleDescriptorKey(1, 2, "h3", ""), actions[2].GetRequestHeaders().DescriptorKey)
	})
}

func TestBuildHeaderMatchAction(t *testing.T) {
	t.Run("exact match creates HeaderValueMatch with ExpectMatch true", func(t *testing.T) {
		header := egv1a1.HeaderMatch{
			Name:  "x-api-key",
			Type:  ptr.To(egv1a1.HeaderMatchExact),
			Value: ptr.To("premium"),
		}
		action := buildHeaderMatchAction(0, 0, header)
		hvm := action.GetHeaderValueMatch()
		require.NotNil(t, hvm)
		require.Equal(t, translator.BucketRuleDescriptorKey(0, 0, "x-api-key", "premium"), hvm.DescriptorKey)
		require.Equal(t, translator.BucketRuleDescriptorKey(0, 0, "x-api-key", "premium"), hvm.DescriptorValue)
		require.True(t, hvm.ExpectMatch.Value)
		require.Len(t, hvm.Headers, 1)
		require.Equal(t, "x-api-key", hvm.Headers[0].Name)
		require.Equal(t, "premium", hvm.Headers[0].GetStringMatch().GetExact())
	})

	t.Run("regex match creates HeaderValueMatch with regex", func(t *testing.T) {
		header := egv1a1.HeaderMatch{
			Name:  "x-tier",
			Type:  ptr.To(egv1a1.HeaderMatchRegularExpression),
			Value: ptr.To("premium|enterprise"),
		}
		action := buildHeaderMatchAction(0, 0, header)
		hvm := action.GetHeaderValueMatch()
		require.NotNil(t, hvm)
		require.True(t, hvm.ExpectMatch.Value)
		require.Equal(t, "premium|enterprise", hvm.Headers[0].GetStringMatch().GetSafeRegex().Regex)
	})

	t.Run("distinct match creates RequestHeaders action", func(t *testing.T) {
		header := egv1a1.HeaderMatch{
			Name: "x-user-id",
			Type: ptr.To(egv1a1.HeaderMatchDistinct),
		}
		action := buildHeaderMatchAction(0, 0, header)
		rh := action.GetRequestHeaders()
		require.NotNil(t, rh)
		require.Equal(t, "x-user-id", rh.HeaderName)
		require.Equal(t, translator.BucketRuleDescriptorKey(0, 0, "x-user-id", ""), rh.DescriptorKey)
	})

	t.Run("invert true sets ExpectMatch false", func(t *testing.T) {
		header := egv1a1.HeaderMatch{
			Name:   "x-tier",
			Type:   ptr.To(egv1a1.HeaderMatchExact),
			Value:  ptr.To("internal"),
			Invert: ptr.To(true),
		}
		action := buildHeaderMatchAction(0, 0, header)
		hvm := action.GetHeaderValueMatch()
		require.NotNil(t, hvm)
		require.False(t, hvm.ExpectMatch.Value)
	})

	t.Run("invert false sets ExpectMatch true", func(t *testing.T) {
		header := egv1a1.HeaderMatch{
			Name:   "x-tier",
			Type:   ptr.To(egv1a1.HeaderMatchExact),
			Value:  ptr.To("external"),
			Invert: ptr.To(false),
		}
		action := buildHeaderMatchAction(0, 0, header)
		hvm := action.GetHeaderValueMatch()
		require.NotNil(t, hvm)
		require.True(t, hvm.ExpectMatch.Value)
	})

	t.Run("nil invert defaults to ExpectMatch true", func(t *testing.T) {
		header := egv1a1.HeaderMatch{
			Name:  "x-tier",
			Type:  ptr.To(egv1a1.HeaderMatchExact),
			Value: ptr.To("standard"),
		}
		action := buildHeaderMatchAction(0, 0, header)
		hvm := action.GetHeaderValueMatch()
		require.NotNil(t, hvm)
		require.True(t, hvm.ExpectMatch.Value)
	})

	t.Run("descriptor key encodes model, rule, and match index", func(t *testing.T) {
		header := egv1a1.HeaderMatch{
			Name:  "h1",
			Type:  ptr.To(egv1a1.HeaderMatchExact),
			Value: ptr.To("v"),
		}
		action := buildHeaderMatchAction(3, 2, header)
		hvm := action.GetHeaderValueMatch()
		require.Equal(t, "rule-3-h1|v-match-2", hvm.DescriptorKey)
		require.Equal(t, "rule-3-h1|v-match-2", hvm.DescriptorValue)
	})
}

func TestBuildStreamDoneHeaderMatchAction(t *testing.T) {
	t.Run("distinct match reads the header value so each tenant keeps its own bucket", func(t *testing.T) {
		header := egv1a1.HeaderMatch{Name: "x-tenant-id", Type: ptr.To(egv1a1.HeaderMatchDistinct)}

		action := buildStreamDoneHeaderMatchAction(0, 0, header)

		rh := action.GetRequestHeaders()
		require.NotNil(t, rh, "a GenericKey here pools every tenant's cost into one bucket")
		require.Equal(t, "x-tenant-id", rh.HeaderName)
		require.Equal(t, translator.BucketRuleDescriptorKey(0, 0, "x-tenant-id", ""), rh.DescriptorKey)
	})

	t.Run("exact match keeps HeaderValueMatch with ExpectMatch true", func(t *testing.T) {
		header := egv1a1.HeaderMatch{
			Name:   "x-api-key",
			Type:   ptr.To(egv1a1.HeaderMatchExact),
			Value:  ptr.To("premium"),
			Invert: ptr.To(true),
		}

		action := buildStreamDoneHeaderMatchAction(0, 0, header)

		hvm := action.GetHeaderValueMatch()
		require.NotNil(t, hvm)
		require.True(t, hvm.ExpectMatch.Value, "an inverted match must still report the cost it incurred")
		require.Equal(t, translator.BucketRuleDescriptorKey(0, 0, "x-api-key", "premium"), hvm.DescriptorKey)
	})
}

// A stream-done descriptor that doesn't match its request-time counterpart
// settles the real token cost against a different bucket than the one the
// pre-flight check reserved against.
func TestStreamDoneDescriptorsMatchRequestTime(t *testing.T) {
	headers := []egv1a1.HeaderMatch{
		{Name: "x-tenant-id", Type: ptr.To(egv1a1.HeaderMatchDistinct)},
		{Name: "x-tier", Type: ptr.To(egv1a1.HeaderMatchExact), Value: ptr.To("free")},
	}
	for _, h := range headers {
		t.Run(h.Name, func(t *testing.T) {
			reqTime := buildHeaderMatchAction(1, 2, h)
			streamDone := buildStreamDoneHeaderMatchAction(1, 2, h)

			reqKind, reqKey := descriptorOf(t, reqTime)
			doneKind, doneKey := descriptorOf(t, streamDone)
			require.Equal(t, reqKind, doneKind, "both phases must derive the bucket the same way")
			require.Equal(t, reqKey, doneKey)
		})
	}
}

// descriptorOf returns how an action derives its descriptor and the key it
// contributes. The kind matters as much as the key: a GenericKey emits a
// constant where RequestHeaders emits the caller's own header value, so two
// actions sharing a key can still resolve to different buckets.
func descriptorOf(t *testing.T, action *routev3.RateLimit_Action) (kind, key string) {
	t.Helper()
	switch {
	case action.GetRequestHeaders() != nil:
		return "RequestHeaders", action.GetRequestHeaders().DescriptorKey
	case action.GetHeaderValueMatch() != nil:
		return "HeaderValueMatch", action.GetHeaderValueMatch().DescriptorKey
	case action.GetGenericKey() != nil:
		return "GenericKey", action.GetGenericKey().DescriptorKey
	default:
		t.Fatalf("action carries no recognized descriptor: %v", action)
		return "", ""
	}
}

func TestBaseDescriptorActions(t *testing.T) {
	actions := baseDescriptorActions(aiServiceBackendNameMetadataKey)
	require.Len(t, actions, 2)

	verifyMetadataAction(t, actions[0], translator.BackendNameDescriptorKey, "ai_service_backend_name")
	verifyMetadataAction(t, actions[1], translator.ModelNameDescriptorKey, "model_name_override")
}

// aiGatewayRouteMetadata returns route metadata that makes isRouteGeneratedByAIGateway return true.
func aiGatewayRouteMetadata(t *testing.T) *corev3.Metadata {
	t.Helper()
	s, err := structpb.NewStruct(map[string]any{
		"resources": []any{
			map[string]any{
				"annotations": map[string]any{
					internalapi.AIGatewayGeneratedHTTPRouteAnnotation: "true",
				},
			},
		},
	})
	require.NoError(t, err)
	return &corev3.Metadata{
		FilterMetadata: map[string]*structpb.Struct{
			"envoy-gateway": s,
		},
	}
}

// newTestServerWithRoute creates a Server backed by a fake k8s client that contains
// the given AIGatewayRoute and QuotaPolicy objects, and the AIServiceBackends that the
// AIGatewayRoute references.
func newTestServerWithRoute(t *testing.T, route *aigv1b1.AIGatewayRoute, policies ...aigv1a1.QuotaPolicy) *Server {
	t.Helper()
	c := newFakeClient()
	if route != nil {
		require.NoError(t, c.Create(t.Context(), route))
		createReferencedAIServiceBackends(t, c, route)
	}
	for i := range policies {
		require.NoError(t, c.Create(t.Context(), &policies[i]))
	}
	s, err := New(c, nil, logr.Discard(), udsPath, false, nil, nil, "envoy-ai-gateway-ratelimit.envoy-gateway-system", 5, false)
	require.NoError(t, err)
	return s
}

// createReferencedAIServiceBackends creates the AIServiceBackends that the AIGatewayRoute references.
func createReferencedAIServiceBackends(t *testing.T, c client.Client, route *aigv1b1.AIGatewayRoute) {
	t.Helper()
	created := map[string]bool{}
	for _, rule := range route.Spec.Rules {
		for i := range rule.BackendRefs {
			br := &rule.BackendRefs[i]
			key := br.GetNamespace(route.Namespace) + "/" + br.Name
			if br.IsInferencePool() || created[key] {
				continue
			}
			created[key] = true
			require.NoError(t, c.Create(t.Context(), &aigv1b1.AIServiceBackend{
				ObjectMeta: metav1.ObjectMeta{Name: br.Name, Namespace: br.GetNamespace(route.Namespace)},
			}))
		}
	}
}

func TestResolveRouteRule(t *testing.T) {
	aigwRoute := &aigv1b1.AIGatewayRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "myroute", Namespace: "default"},
		Spec: aigv1b1.AIGatewayRouteSpec{
			Rules: []aigv1b1.AIGatewayRouteRule{
				{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "backend-a"}, {Name: "backend-b"}}},
				{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "backend-c"}}},
				// No ReferenceGrant allows the reference to the AIServiceBackend in the other namespace, so the
				// controller leaves it out of the HTTPRoute.
				{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{
					{Name: "backend-x", Namespace: ptr.To(gwapiv1.Namespace("other"))},
					{Name: "backend-a"},
				}},
			},
		},
	}
	s := newTestServerWithRoute(t, aigwRoute)

	for _, tc := range []struct {
		name      string
		routeName string
		expected  []string
	}{
		{name: "first rule", routeName: "httproute/default/myroute/rule/0/match/0/*", expected: []string{"backend-a", "backend-b"}},
		{name: "second rule", routeName: "httproute/default/myroute/rule/1/match/0/*", expected: []string{"backend-c"}},
		{name: "a backendRef not allowed by a ReferenceGrant is left out", routeName: "httproute/default/myroute/rule/2/match/0/*", expected: []string{"backend-a"}},
		{name: "not an HTTPRoute route", routeName: "tcproute/default/myroute/rule/0/match/0/*"},
		{name: "non-numeric rule index", routeName: "httproute/default/myroute/rule/abc/match/0/*"},
		{name: "route not found", routeName: "httproute/default/nonexistent/rule/0/match/0/*"},
		{name: "rule index out of bounds", routeName: "httproute/default/myroute/rule/99/match/0/*"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rule := s.resolveRouteRule(t.Context(), &routev3.Route{Name: tc.routeName})
			if tc.expected == nil {
				require.Nil(t, rule)
				return
			}
			require.NotNil(t, rule)
			require.Equal(t, "default", rule.namespace)
			var names []string
			for _, br := range rule.rule.BackendRefs {
				names = append(names, br.Name)
			}
			require.Equal(t, tc.expected, names)
		})
	}
}

func TestResolveClusterRule(t *testing.T) {
	aigwRoute := &aigv1b1.AIGatewayRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "myroute", Namespace: "default"},
		Spec: aigv1b1.AIGatewayRouteSpec{
			Rules: []aigv1b1.AIGatewayRouteRule{
				{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "backend-a"}}},
			},
		},
	}
	s := newTestServerWithRoute(t, aigwRoute)

	rule := s.resolveClusterRule(t.Context(), "httproute/default/myroute/rule/0")
	require.NotNil(t, rule)
	require.Equal(t, "backend-a", rule.rule.BackendRefs[0].Name)

	for _, clusterName := range []string{
		"too/few/parts",
		"tcproute/default/myroute/rule/0",
		"httproute/default/myroute/notrule/0",
		"httproute/default/myroute/rule/abc",
		"httproute/default/myroute/rule/-1",
		"httproute/default/nonexistent/rule/0",
		"httproute/default/myroute/rule/99",
		// A cluster merged by Envoy Gateway MergeBackends does not belong to a rule.
		"backend/default/backend-a/0",
		"backend/default/backend-a/0/http",
	} {
		t.Run(clusterName, func(t *testing.T) {
			require.Nil(t, s.resolveClusterRule(t.Context(), clusterName))
		})
	}
}

func TestRuleHasQuotaBackend(t *testing.T) {
	rule := &aiGatewayRouteRule{namespace: "default", rule: &aigv1b1.AIGatewayRouteRule{
		BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{
			{Name: "backend-a"},
			{Name: "backend-b", Namespace: ptr.To(gwapiv1.Namespace("other"))},
		},
	}}

	require.True(t, ruleHasQuotaBackend(rule, map[string][]aigv1a1.QuotaPolicy{"default/backend-a": {{}}}))
	require.True(t, ruleHasQuotaBackend(rule, map[string][]aigv1a1.QuotaPolicy{"other/backend-b": {{}}}))
	require.False(t, ruleHasQuotaBackend(rule, map[string][]aigv1a1.QuotaPolicy{"default/backend-b": {{}}}))
	require.False(t, ruleHasQuotaBackend(rule, map[string][]aigv1a1.QuotaPolicy{"default/backend-x": {{}}}))

	// An InferencePool with the name of an AIServiceBackend that has a QuotaPolicy is not that backend.
	pool := &aiGatewayRouteRule{namespace: "default", rule: &aigv1b1.AIGatewayRouteRule{
		BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{
			{Name: "backend-a", Group: ptr.To("inference.networking.k8s.io"), Kind: ptr.To("InferencePool")},
		},
	}}
	require.False(t, ruleHasQuotaBackend(pool, map[string][]aigv1a1.QuotaPolicy{"default/backend-a": {{}}}))
}

func TestPoliciesForRule(t *testing.T) {
	policyA := aigv1a1.QuotaPolicy{
		ObjectMeta: metav1.ObjectMeta{UID: types.UID("uid-a"), Namespace: "default"},
		Spec: aigv1a1.QuotaPolicySpec{TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{
			{Name: "backend-a"},
		}},
	}
	policyB := aigv1a1.QuotaPolicy{
		ObjectMeta: metav1.ObjectMeta{UID: types.UID("uid-b"), Namespace: "default"},
		Spec: aigv1a1.QuotaPolicySpec{TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{
			{Name: "backend-b"},
		}},
	}
	// policyShared targets backend-a, backend-b and backend-x, which no rule below references.
	policyShared := aigv1a1.QuotaPolicy{
		ObjectMeta: metav1.ObjectMeta{UID: types.UID("uid-shared"), Namespace: "default"},
		Spec: aigv1a1.QuotaPolicySpec{TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{
			{Name: "backend-a"}, {Name: "backend-x"}, {Name: "backend-b"},
		}},
	}
	ruleOf := func(backends ...string) *aiGatewayRouteRule {
		r := &aigv1b1.AIGatewayRouteRule{}
		for _, b := range backends {
			r.BackendRefs = append(r.BackendRefs, aigv1b1.AIGatewayRouteRuleBackendRef{Name: b})
		}
		return &aiGatewayRouteRule{namespace: "default", rule: r}
	}
	targetNames := func(p aigv1a1.QuotaPolicy) []string {
		var names []string
		for _, target := range p.Spec.TargetRefs {
			names = append(names, string(target.Name))
		}
		return names
	}

	t.Run("collects the policies of every backendRef", func(t *testing.T) {
		result := policiesForRule(ruleOf("backend-a", "backend-b"), map[string][]aigv1a1.QuotaPolicy{
			"default/backend-a": {policyA},
			"default/backend-b": {policyB},
		})
		require.Len(t, result, 2)
		require.Equal(t, types.UID("uid-a"), result[0].UID)
		require.Equal(t, types.UID("uid-b"), result[1].UID)
	})

	t.Run("deduplicates policies with same UID", func(t *testing.T) {
		result := policiesForRule(ruleOf("backend-a", "backend-b"), map[string][]aigv1a1.QuotaPolicy{
			"default/backend-a": {policyShared},
			"default/backend-b": {policyShared},
		})
		require.Len(t, result, 1)
		require.Equal(t, []string{"backend-a", "backend-b"}, targetNames(result[0]))
	})

	t.Run("keeps only the targets the rule references", func(t *testing.T) {
		quotaBackendPolicies := map[string][]aigv1a1.QuotaPolicy{
			"default/backend-a": {policyShared},
			"default/backend-b": {policyShared},
			"default/backend-x": {policyShared},
		}
		result := policiesForRule(ruleOf("backend-a"), quotaBackendPolicies)
		require.Len(t, result, 1)
		require.Equal(t, []string{"backend-a"}, targetNames(result[0]))
		// The policy in the map is left as is, for the other routes.
		require.Len(t, quotaBackendPolicies["default/backend-a"][0].Spec.TargetRefs, 3)
	})

	t.Run("no matching policies returns empty", func(t *testing.T) {
		require.Empty(t, policiesForRule(ruleOf("backend-c"), map[string][]aigv1a1.QuotaPolicy{
			"default/backend-a": {policyA},
		}))
	})

	t.Run("an InferencePool with the name of a targeted backend gets no policy", func(t *testing.T) {
		rule := &aiGatewayRouteRule{namespace: "default", rule: &aigv1b1.AIGatewayRouteRule{
			BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{
				{Name: "backend-a", Group: ptr.To("inference.networking.k8s.io"), Kind: ptr.To("InferencePool")},
			},
		}}
		require.Empty(t, policiesForRule(rule, map[string][]aigv1a1.QuotaPolicy{
			"default/backend-a": {policyA},
		}))
	})
}

func TestRouteModelInfoForRule(t *testing.T) {
	require.Nil(t, routeModelInfoForRule(&aiGatewayRouteRule{namespace: "default", rule: &aigv1b1.AIGatewayRouteRule{
		BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "backend-a"}},
	}}))

	info := routeModelInfoForRule(&aiGatewayRouteRule{namespace: "default", rule: &aigv1b1.AIGatewayRouteRule{
		BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{
			{Name: "backend-a", ModelNameOverride: "m1"},
			{Name: "backend-a", ModelNameOverride: "m2"},
			{Name: "backend-a", ModelNameOverride: "m1"},
			{Name: "backend-b"},
			{Name: "backend-c", Namespace: ptr.To(gwapiv1.Namespace("other")), ModelNameOverride: "m3"},
			// An InferencePool with the name of an AIServiceBackend is not that backend.
			{Name: "backend-b", Group: ptr.To("inference.networking.k8s.io"), Kind: ptr.To("InferencePool"), ModelNameOverride: "m4"},
		},
	}})
	require.Equal(t, map[string][]string{
		"default/backend-a": {"m1", "m2"},
		"other/backend-c":   {"m3"},
	}, info.backendModels)
}

func TestPatchRoutesWithQuotaRateLimits(t *testing.T) {
	aigwRoute := &aigv1b1.AIGatewayRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "gpt-4", Namespace: "default"},
		Spec: aigv1b1.AIGatewayRouteSpec{
			Rules: []aigv1b1.AIGatewayRouteRule{
				{
					BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{
						{Name: "backend-a", ModelNameOverride: "gpt-4-turbo"},
					},
				},
			},
		},
	}
	s := newTestServerWithRoute(t, aigwRoute)

	quotaBackendPolicies := map[string][]aigv1a1.QuotaPolicy{
		"default/backend-a": {
			{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
				Spec: aigv1a1.QuotaPolicySpec{
					TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{{Name: "backend-a"}},
					PerModelQuotas: []aigv1a1.PerModelQuota{
						{
							ModelName: ptr.To("gpt-4-turbo"),
							Quota: aigv1a1.QuotaDefinition{
								BucketRules: []aigv1a1.QuotaRule{
									{Quota: aigv1a1.QuotaValue{Limit: 100, Duration: "1m"}},
								},
							},
						},
					},
				},
			},
		},
	}

	t.Run("patches route with quota backend and AI gateway annotation", func(t *testing.T) {
		routeConfig := &routev3.RouteConfiguration{
			VirtualHosts: []*routev3.VirtualHost{
				{
					Routes: []*routev3.Route{
						{
							Name:     "httproute/default/gpt-4/rule/0/match/0/*",
							Metadata: aiGatewayRouteMetadata(t),
							Action: &routev3.Route_Route{
								Route: &routev3.RouteAction{
									ClusterSpecifier: &routev3.RouteAction_Cluster{
										Cluster: "httproute/default/gpt-4/rule/0",
									},
								},
							},
						},
					},
				},
			},
		}

		s.patchRoutesWithQuotaRateLimits(context.Background(), routeConfig, quotaBackendPolicies)

		route := routeConfig.VirtualHosts[0].Routes[0]
		require.NotNil(t, route.TypedPerFilterConfig)
		require.Contains(t, route.TypedPerFilterConfig, quotaRateLimitFilterName)
	})

	t.Run("skips route without AI gateway annotation", func(t *testing.T) {
		routeConfig := &routev3.RouteConfiguration{
			VirtualHosts: []*routev3.VirtualHost{
				{
					Routes: []*routev3.Route{
						{
							Name: "httproute/default/gpt-4/rule/0/match/0/*",
							Action: &routev3.Route_Route{
								Route: &routev3.RouteAction{
									ClusterSpecifier: &routev3.RouteAction_Cluster{
										Cluster: "httproute/default/gpt-4/rule/0",
									},
								},
							},
						},
					},
				},
			},
		}

		s.patchRoutesWithQuotaRateLimits(context.Background(), routeConfig, quotaBackendPolicies)

		route := routeConfig.VirtualHosts[0].Routes[0]
		require.Nil(t, route.TypedPerFilterConfig)
	})

	t.Run("skips route with nil route action", func(t *testing.T) {
		routeConfig := &routev3.RouteConfiguration{
			VirtualHosts: []*routev3.VirtualHost{
				{
					Routes: []*routev3.Route{
						{
							Name:     "redirect-route",
							Metadata: aiGatewayRouteMetadata(t),
							Action: &routev3.Route_Redirect{
								Redirect: &routev3.RedirectAction{},
							},
						},
					},
				},
			},
		}

		s.patchRoutesWithQuotaRateLimits(context.Background(), routeConfig, quotaBackendPolicies)

		route := routeConfig.VirtualHosts[0].Routes[0]
		require.Nil(t, route.TypedPerFilterConfig)
	})

	t.Run("skips route without quota backend", func(t *testing.T) {
		routeConfig := &routev3.RouteConfiguration{
			VirtualHosts: []*routev3.VirtualHost{
				{
					Routes: []*routev3.Route{
						{
							Name:     "httproute/default/nonexistent/rule/0/match/0/*",
							Metadata: aiGatewayRouteMetadata(t),
							Action: &routev3.Route_Route{
								Route: &routev3.RouteAction{
									ClusterSpecifier: &routev3.RouteAction_Cluster{
										Cluster: "httproute/default/nonexistent/rule/0",
									},
								},
							},
						},
					},
				},
			},
		}

		s.patchRoutesWithQuotaRateLimits(context.Background(), routeConfig, quotaBackendPolicies)

		route := routeConfig.VirtualHosts[0].Routes[0]
		require.Nil(t, route.TypedPerFilterConfig)
	})

	t.Run("patches multiple routes across virtual hosts", func(t *testing.T) {
		routeConfig := &routev3.RouteConfiguration{
			VirtualHosts: []*routev3.VirtualHost{
				{
					Routes: []*routev3.Route{
						{
							Name:     "httproute/default/gpt-4/rule/0/match/0/*",
							Metadata: aiGatewayRouteMetadata(t),
							Action: &routev3.Route_Route{
								Route: &routev3.RouteAction{
									ClusterSpecifier: &routev3.RouteAction_Cluster{
										Cluster: "httproute/default/gpt-4/rule/0",
									},
								},
							},
						},
					},
				},
				{
					Routes: []*routev3.Route{
						{
							Name:     "httproute/default/gpt-4/rule/0/match/1/*",
							Metadata: aiGatewayRouteMetadata(t),
							Action: &routev3.Route_Route{
								Route: &routev3.RouteAction{
									ClusterSpecifier: &routev3.RouteAction_Cluster{
										Cluster: "httproute/default/gpt-4/rule/0",
									},
								},
							},
						},
					},
				},
			},
		}

		s.patchRoutesWithQuotaRateLimits(context.Background(), routeConfig, quotaBackendPolicies)

		require.Contains(t, routeConfig.VirtualHosts[0].Routes[0].TypedPerFilterConfig, quotaRateLimitFilterName)
		require.Contains(t, routeConfig.VirtualHosts[1].Routes[0].TypedPerFilterConfig, quotaRateLimitFilterName)
	})
}

// TestPatchRoutesWithQuotaRateLimits_MarshalErrorContinues covers the continue
// after enableQuotaRateLimitOnRoute fails. That function's only error is
// anypb.New rejecting a RateLimitPerRoute, which happens when a descriptor
// string is invalid UTF-8. The loop must skip that route and still patch later
// routes.
func TestPatchRoutesWithQuotaRateLimits_MarshalErrorContinues(t *testing.T) {
	aigwRoute := &aigv1b1.AIGatewayRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "gpt-4", Namespace: "default"},
		Spec: aigv1b1.AIGatewayRouteSpec{
			Rules: []aigv1b1.AIGatewayRouteRule{
				{
					BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{
						{Name: "backend-bad"},
					},
				},
				{
					BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{
						{Name: "backend-ok"},
					},
				},
			},
		},
	}
	s := newTestServerWithRoute(t, aigwRoute)

	// No ModelNameOverride, so route model info is empty and the policy model
	// name is copied into the request-time descriptor value.
	invalidModel := "bad\xff"
	quotaBackendPolicies := map[string][]aigv1a1.QuotaPolicy{
		"default/backend-bad": {{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
			Spec: aigv1a1.QuotaPolicySpec{
				TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{{Name: "backend-bad"}},
				PerModelQuotas: []aigv1a1.PerModelQuota{{
					ModelName: &invalidModel,
					Quota: aigv1a1.QuotaDefinition{
						DefaultBucket: aigv1a1.QuotaValue{Limit: 100, Duration: "1m"},
					},
				}},
			},
		}},
		"default/backend-ok": {{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
			Spec: aigv1a1.QuotaPolicySpec{
				TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{{Name: "backend-ok"}},
				PerModelQuotas: []aigv1a1.PerModelQuota{{
					ModelName: ptr.To("gpt-4"),
					Quota: aigv1a1.QuotaDefinition{
						DefaultBucket: aigv1a1.QuotaValue{Limit: 100, Duration: "1m"},
					},
				}},
			},
		}},
	}

	route := func(name, cluster string) *routev3.Route {
		return &routev3.Route{
			Name:     name,
			Metadata: aiGatewayRouteMetadata(t),
			Action: &routev3.Route_Route{
				Route: &routev3.RouteAction{
					ClusterSpecifier: &routev3.RouteAction_Cluster{Cluster: cluster},
				},
			},
		}
	}
	routeConfig := &routev3.RouteConfiguration{
		VirtualHosts: []*routev3.VirtualHost{{
			Routes: []*routev3.Route{
				route("httproute/default/gpt-4/rule/0/match/0/*", "httproute/default/gpt-4/rule/0"),
				route("httproute/default/gpt-4/rule/1/match/0/*", "httproute/default/gpt-4/rule/1"),
			},
		}},
	}

	patched := s.patchRoutesWithQuotaRateLimits(context.Background(), routeConfig, quotaBackendPolicies)
	require.True(t, patched)
	require.Nil(t, routeConfig.VirtualHosts[0].Routes[0].TypedPerFilterConfig)
	require.Contains(t, routeConfig.VirtualHosts[0].Routes[1].TypedPerFilterConfig, quotaRateLimitFilterName)
}

func TestMaybeInjectQuotaRateLimiting(t *testing.T) {
	// buildTestListenerWithRDS creates a listener whose HCM references the given
	// route config name via RDS, so findListenerRouteConfigs can resolve it.
	buildTestListenerWithRDS := func(t *testing.T, routeConfigName string) *listenerv3.Listener {
		t.Helper()
		hcm := &httpconnectionmanagerv3.HttpConnectionManager{
			RouteSpecifier: &httpconnectionmanagerv3.HttpConnectionManager_Rds{
				Rds: &httpconnectionmanagerv3.Rds{
					RouteConfigName: routeConfigName,
				},
			},
			HttpFilters: []*httpconnectionmanagerv3.HttpFilter{
				{Name: wellknown.Router},
			},
		}
		hcmAny := mustToAny(t, hcm)
		return &listenerv3.Listener{
			Name: "test-listener",
			FilterChains: []*listenerv3.FilterChain{
				{
					Filters: []*listenerv3.Filter{
						{
							Name:       wellknown.HTTPConnectionManager,
							ConfigType: &listenerv3.Filter_TypedConfig{TypedConfig: hcmAny},
						},
					},
				},
			},
		}
	}

	t.Run("no quota policies returns clusters unchanged", func(t *testing.T) {
		s := newTestServerWithRoute(t, nil)
		clusters := []*clusterv3.Cluster{{Name: "existing"}}
		routes := []*routev3.RouteConfiguration{}

		result, err := s.maybeInjectQuotaRateLimiting(t.Context(), clusters, nil, routes)
		require.NoError(t, err)
		require.Len(t, result, 1)
		require.Equal(t, "existing", result[0].Name)
	})

	t.Run("quota policies without matching targets returns clusters unchanged", func(t *testing.T) {
		qp := aigv1a1.QuotaPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "qp1", Namespace: "default"},
			Spec:       aigv1a1.QuotaPolicySpec{
				// No targetRefs -> buildQuotaBackendPolicies returns empty map.
			},
		}
		s := newTestServerWithRoute(t, nil, qp)
		clusters := []*clusterv3.Cluster{{Name: "existing"}}

		result, err := s.maybeInjectQuotaRateLimiting(t.Context(), clusters, nil, nil)
		require.NoError(t, err)
		require.Len(t, result, 1)
	})

	t.Run("adds rate limit cluster and injects filter into listener", func(t *testing.T) {
		aigwRoute := &aigv1b1.AIGatewayRoute{
			ObjectMeta: metav1.ObjectMeta{Name: "gpt-4", Namespace: "default"},
			Spec: aigv1b1.AIGatewayRouteSpec{
				Rules: []aigv1b1.AIGatewayRouteRule{
					{
						BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{
							{Name: "backend-a", ModelNameOverride: "gpt-4-turbo"},
						},
					},
				},
			},
		}
		qp := aigv1a1.QuotaPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "qp1", Namespace: "default"},
			Spec: aigv1a1.QuotaPolicySpec{
				TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{
					{Name: "backend-a"},
				},
				PerModelQuotas: []aigv1a1.PerModelQuota{
					{
						ModelName: ptr.To("gpt-4-turbo"),
						Quota: aigv1a1.QuotaDefinition{
							DefaultBucket: aigv1a1.QuotaValue{Limit: 100, Duration: "1m"},
						},
					},
				},
			},
		}
		s := newTestServerWithRoute(t, aigwRoute, qp)

		cluster := &clusterv3.Cluster{
			Name: "httproute/default/gpt-4/rule/0",
		}
		clusters := []*clusterv3.Cluster{cluster}

		routeConfig := &routev3.RouteConfiguration{
			Name: "test-route-config",
			VirtualHosts: []*routev3.VirtualHost{
				{
					Routes: []*routev3.Route{
						{
							Name:     "httproute/default/gpt-4/rule/0/match/0/*",
							Metadata: aiGatewayRouteMetadata(t),
							Action: &routev3.Route_Route{
								Route: &routev3.RouteAction{
									ClusterSpecifier: &routev3.RouteAction_Cluster{
										Cluster: "httproute/default/gpt-4/rule/0",
									},
								},
							},
						},
					},
				},
			},
		}
		routes := []*routev3.RouteConfiguration{routeConfig}

		ln := buildTestListenerWithRDS(t, "test-route-config")
		listeners := []*listenerv3.Listener{ln}

		result, err := s.maybeInjectQuotaRateLimiting(t.Context(), clusters, listeners, routes)
		require.NoError(t, err)

		// Should have original cluster + rate limit cluster.
		require.Len(t, result, 2)
		require.Equal(t, quotaRateLimitClusterName, result[1].Name)

		// Verify filter was injected into the listener HCM.
		updatedHCM, _, err := findHCM(ln.FilterChains[0])
		require.NoError(t, err)
		require.Len(t, updatedHCM.HttpFilters, 2)
		require.Equal(t, quotaRateLimitFilterName, updatedHCM.HttpFilters[0].Name)
		require.False(t, updatedHCM.HttpFilters[0].Disabled)

		// Verify route was patched.
		patchedRoute := routeConfig.VirtualHosts[0].Routes[0]
		require.Contains(t, patchedRoute.TypedPerFilterConfig, quotaRateLimitFilterName)
	})

	t.Run("does not inject filter into listener without quota routes", func(t *testing.T) {
		aigwRoute := &aigv1b1.AIGatewayRoute{
			ObjectMeta: metav1.ObjectMeta{Name: "myroute", Namespace: "default"},
			Spec: aigv1b1.AIGatewayRouteSpec{
				Rules: []aigv1b1.AIGatewayRouteRule{
					{
						BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{
							{Name: "backend-a"},
						},
					},
				},
			},
		}
		qp := aigv1a1.QuotaPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "qp1", Namespace: "default"},
			Spec: aigv1a1.QuotaPolicySpec{
				TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{
					{Name: "backend-a"},
				},
			},
		}
		s := newTestServerWithRoute(t, aigwRoute, qp)

		// Listener references a route config that has no quota backends.
		ln := buildTestListenerWithRDS(t, "unrelated-route-config")
		routeConfig := &routev3.RouteConfiguration{
			Name: "unrelated-route-config",
			VirtualHosts: []*routev3.VirtualHost{
				{
					Routes: []*routev3.Route{
						{
							Name: "httproute/other/otherroute/rule/0/match/0/*",
							Action: &routev3.Route_Route{
								Route: &routev3.RouteAction{
									ClusterSpecifier: &routev3.RouteAction_Cluster{
										Cluster: "httproute/other/otherroute/rule/0",
									},
								},
							},
						},
					},
				},
			},
		}

		_, err := s.maybeInjectQuotaRateLimiting(t.Context(), nil, []*listenerv3.Listener{ln}, []*routev3.RouteConfiguration{routeConfig})
		require.NoError(t, err)

		// Verify filter was NOT injected into the listener.
		updatedHCM, _, err := findHCM(ln.FilterChains[0])
		require.NoError(t, err)
		require.Len(t, updatedHCM.HttpFilters, 1)
		require.Equal(t, wellknown.Router, updatedHCM.HttpFilters[0].Name)
	})

	t.Run("does not duplicate rate limit cluster", func(t *testing.T) {
		aigwRoute := &aigv1b1.AIGatewayRoute{
			ObjectMeta: metav1.ObjectMeta{Name: "myroute", Namespace: "default"},
			Spec: aigv1b1.AIGatewayRouteSpec{
				Rules: []aigv1b1.AIGatewayRouteRule{
					{
						BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{
							{Name: "backend-a"},
						},
					},
				},
			},
		}
		qp := aigv1a1.QuotaPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "qp1", Namespace: "default"},
			Spec: aigv1a1.QuotaPolicySpec{
				TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{
					{Name: "backend-a"},
				},
			},
		}
		s := newTestServerWithRoute(t, aigwRoute, qp)

		existingRLCluster := s.buildQuotaRateLimitCluster()
		clusters := []*clusterv3.Cluster{existingRLCluster}

		result, err := s.maybeInjectQuotaRateLimiting(t.Context(), clusters, nil, nil)
		require.NoError(t, err)
		// Should not add another rate limit cluster.
		rlCount := 0
		for _, c := range result {
			if c.Name == quotaRateLimitClusterName {
				rlCount++
			}
		}
		require.Equal(t, 1, rlCount)
	})
}

func TestListQuotaPolicies(t *testing.T) {
	t.Run("returns empty list when no policies exist", func(t *testing.T) {
		s := newTestServerWithRoute(t, nil)
		policies, err := s.listQuotaPolicies(t.Context())
		require.NoError(t, err)
		require.Empty(t, policies)
	})

	t.Run("returns all policies across namespaces", func(t *testing.T) {
		qp1 := aigv1a1.QuotaPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "qp1", Namespace: "ns1"},
			Spec: aigv1a1.QuotaPolicySpec{
				TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{
					{Name: "backend-a"},
				},
			},
		}
		qp2 := aigv1a1.QuotaPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "qp2", Namespace: "ns2"},
			Spec: aigv1a1.QuotaPolicySpec{
				TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{
					{Name: "backend-b"},
				},
			},
		}
		s := newTestServerWithRoute(t, nil, qp1, qp2)

		policies, err := s.listQuotaPolicies(t.Context())
		require.NoError(t, err)
		require.Len(t, policies, 2)
	})
}

func newTestQuotaPolicyWithMetadata(name, uid, model, namespace, key string, limit uint) aigv1a1.QuotaPolicy {
	return aigv1a1.QuotaPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			UID:       types.UID(uid),
		},
		Spec: aigv1a1.QuotaPolicySpec{
			TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{{Name: "be"}},
			PerModelQuotas: []aigv1a1.PerModelQuota{{
				ModelName: ptr.To(model),
				Quota: aigv1a1.QuotaDefinition{
					DefaultBucket: aigv1a1.QuotaValue{
						Limit:    limit,
						Duration: "1h",
						FromMetadata: &aigv1a1.QuotaLimitFromMetadata{
							Namespace: namespace,
							Key:       key,
						},
					},
				},
			}},
		},
	}
}

// --- host_allowlist stamping + wrapping tests ---

// endpointQuotaMeta reads the host_allowlist routing metadata (backend_name,
// model_name_override) an endpoint was stamped with, if any.
func endpointQuotaMeta(ep *endpointv3.LbEndpoint) (backend, model string, stamped bool) {
	if ep.Metadata == nil {
		return "", "", false
	}
	m, ok := ep.Metadata.FilterMetadata[internalapi.InternalEndpointMetadataNamespace]
	if !ok || m == nil {
		return "", "", false
	}
	b, ok := m.Fields[internalapi.InternalMetadataShortBackendNameKey]
	if !ok {
		return "", "", false
	}
	return b.GetStringValue(),
		m.Fields[internalapi.InternalMetadataModelNameOverrideKey].GetStringValue(),
		true
}

// clusterWrappedInHostAllowlist reports whether the cluster's LB policy is the host_allowlist policy.
func clusterWrappedInHostAllowlist(c *clusterv3.Cluster) bool {
	lb := c.GetLoadBalancingPolicy()
	if lb == nil {
		return false
	}
	for _, p := range lb.GetPolicies() {
		if p.GetTypedExtensionConfig().GetName() == hostAllowlistPolicyName {
			return true
		}
	}
	return false
}

// lbEndpointGroup builds one LocalityLbEndpoints group with a single endpoint. The region encodes the
// backend index for parity with Envoy Gateway output; endpoint groups are mapped to BackendRefs
// positionally.
func lbEndpointGroup(route string, backendIdx int) *endpointv3.LocalityLbEndpoints {
	return &endpointv3.LocalityLbEndpoints{
		Locality:    &corev3.Locality{Region: fmt.Sprintf("%s/backend/%d", route, backendIdx)},
		LbEndpoints: []*endpointv3.LbEndpoint{{}},
	}
}

func TestBackendRefHasQuotaForModel(t *testing.T) {
	policies := map[string][]aigv1a1.QuotaPolicy{
		"default/be": {{
			Spec: aigv1a1.QuotaPolicySpec{
				PerModelQuotas: []aigv1a1.PerModelQuota{
					{ModelName: ptr.To("with-default"), Quota: aigv1a1.QuotaDefinition{
						DefaultBucket: aigv1a1.QuotaValue{Limit: 100, Duration: "1m"},
					}},
					{ModelName: ptr.To("with-rules"), Quota: aigv1a1.QuotaDefinition{
						BucketRules: []aigv1a1.QuotaRule{{Quota: aigv1a1.QuotaValue{Limit: 5, Duration: "1m"}}},
					}},
					{ModelName: ptr.To("no-limit"), Quota: aigv1a1.QuotaDefinition{
						DefaultBucket: aigv1a1.QuotaValue{Limit: 0},
					}},
					{ModelName: nil, Quota: aigv1a1.QuotaDefinition{
						DefaultBucket: aigv1a1.QuotaValue{Limit: 100, Duration: "1m"},
					}},
				},
			},
		}},
	}
	ref := func(name, model string) *aigv1b1.AIGatewayRouteRuleBackendRef {
		return &aigv1b1.AIGatewayRouteRuleBackendRef{Name: name, ModelNameOverride: model}
	}

	t.Run("backend not in map", func(t *testing.T) {
		require.False(t, backendRefHasQuotaForModel(ref("other", "with-default"), "default", policies))
	})
	t.Run("model with positive default bucket", func(t *testing.T) {
		require.True(t, backendRefHasQuotaForModel(ref("be", "with-default"), "default", policies))
	})
	t.Run("model with bucket rules", func(t *testing.T) {
		require.True(t, backendRefHasQuotaForModel(ref("be", "with-rules"), "default", policies))
	})
	t.Run("model present but no enforceable quota", func(t *testing.T) {
		require.False(t, backendRefHasQuotaForModel(ref("be", "no-limit"), "default", policies))
	})
	t.Run("model mismatch", func(t *testing.T) {
		require.False(t, backendRefHasQuotaForModel(ref("be", "unknown-model"), "default", policies))
	})
	t.Run("nil PerModelQuota model name never matches", func(t *testing.T) {
		require.False(t, backendRefHasQuotaForModel(ref("be", ""), "default", policies))
	})
}

func TestApplyHostAllowlistToQuotaCluster(t *testing.T) {
	const routePrefix = "httproute/default/myroute/rule/0"
	const clusterName = routePrefix

	route := &aigv1b1.AIGatewayRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "myroute", Namespace: "default"},
		Spec: aigv1b1.AIGatewayRouteSpec{
			Rules: []aigv1b1.AIGatewayRouteRule{{
				BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{
					{Name: "be-a", ModelNameOverride: "gpt-4"},
					{Name: "be-b", ModelNameOverride: "gpt-5"},
					{Name: "be-c", ModelNameOverride: "claude"},
				},
			}},
		},
	}
	// Only (be-a, gpt-4) has an enforceable quota.
	quotaOnA := map[string][]aigv1a1.QuotaPolicy{
		"default/be-a": {{Spec: aigv1a1.QuotaPolicySpec{
			PerModelQuotas: []aigv1a1.PerModelQuota{{
				ModelName: ptr.To("gpt-4"),
				Quota:     aigv1a1.QuotaDefinition{DefaultBucket: aigv1a1.QuotaValue{Limit: 100, Duration: "1m"}},
			}},
		}}},
	}

	s := newTestServerWithRoute(t, route)

	t.Run("stamps only the quota (backend, model) and wraps", func(t *testing.T) {
		c := &clusterv3.Cluster{
			Name: clusterName,
			LoadAssignment: &endpointv3.ClusterLoadAssignment{Endpoints: []*endpointv3.LocalityLbEndpoints{
				lbEndpointGroup(routePrefix, 0),
				lbEndpointGroup(routePrefix, 1),
				lbEndpointGroup(routePrefix, 2),
			}},
		}
		s.applyHostAllowlistToQuotaCluster(context.Background(), c, quotaOnA)

		b, m, stamped := endpointQuotaMeta(c.LoadAssignment.Endpoints[0].LbEndpoints[0])
		require.True(t, stamped)
		require.Equal(t, "default/be-a", b)
		require.Equal(t, "gpt-4", m)

		_, _, s1 := endpointQuotaMeta(c.LoadAssignment.Endpoints[1].LbEndpoints[0])
		_, _, s2 := endpointQuotaMeta(c.LoadAssignment.Endpoints[2].LbEndpoints[0])
		require.False(t, s1, "non-quota backend must stay unstamped")
		require.False(t, s2, "non-quota backend must stay unstamped")

		require.True(t, clusterWrappedInHostAllowlist(c))
	})

	t.Run("skips the rate limit service cluster", func(t *testing.T) {
		c := &clusterv3.Cluster{Name: quotaRateLimitClusterName}
		s.applyHostAllowlistToQuotaCluster(context.Background(), c, quotaOnA)
		require.False(t, clusterWrappedInHostAllowlist(c))
	})

	t.Run("unresolvable cluster name is a no-op", func(t *testing.T) {
		c := &clusterv3.Cluster{Name: "not-a-route-cluster"}
		s.applyHostAllowlistToQuotaCluster(context.Background(), c, quotaOnA)
		require.False(t, clusterWrappedInHostAllowlist(c))
	})

	t.Run("no quota backend is not wrapped", func(t *testing.T) {
		c := &clusterv3.Cluster{
			Name: clusterName,
			LoadAssignment: &endpointv3.ClusterLoadAssignment{Endpoints: []*endpointv3.LocalityLbEndpoints{
				lbEndpointGroup(routePrefix, 0),
			}},
		}
		s.applyHostAllowlistToQuotaCluster(context.Background(), c, map[string][]aigv1a1.QuotaPolicy{})
		_, _, stamped := endpointQuotaMeta(c.LoadAssignment.Endpoints[0].LbEndpoints[0])
		require.False(t, stamped)
		require.False(t, clusterWrappedInHostAllowlist(c))
	})

	t.Run("EDS cluster with nil LoadAssignment is not wrapped", func(t *testing.T) {
		c := &clusterv3.Cluster{Name: clusterName} // quota backend exists, but no inline endpoints.
		s.applyHostAllowlistToQuotaCluster(context.Background(), c, quotaOnA)
		require.False(t, clusterWrappedInHostAllowlist(c))
	})

	t.Run("maps the endpoints past a backendRef left out of the HTTPRoute", func(t *testing.T) {
		// No ReferenceGrant allows the reference to be-x in the other namespace, so the HTTPRoute, and so the
		// cluster, only has be-a.
		srv := newTestServerWithRoute(t, &aigv1b1.AIGatewayRoute{
			ObjectMeta: metav1.ObjectMeta{Name: "myroute", Namespace: "default"},
			Spec: aigv1b1.AIGatewayRouteSpec{
				Rules: []aigv1b1.AIGatewayRouteRule{{
					BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{
						{Name: "be-x", Namespace: ptr.To(gwapiv1.Namespace("other")), ModelNameOverride: "gpt-5"},
						{Name: "be-a", ModelNameOverride: "gpt-4"},
					},
				}},
			},
		})
		c := &clusterv3.Cluster{
			Name:           clusterName,
			LoadAssignment: &endpointv3.ClusterLoadAssignment{Endpoints: []*endpointv3.LocalityLbEndpoints{lbEndpointGroup(routePrefix, 0)}},
		}
		srv.applyHostAllowlistToQuotaCluster(context.Background(), c, quotaOnA)

		b, m, stamped := endpointQuotaMeta(c.LoadAssignment.Endpoints[0].LbEndpoints[0])
		require.True(t, stamped)
		require.Equal(t, "default/be-a", b)
		require.Equal(t, "gpt-4", m)
		require.True(t, clusterWrappedInHostAllowlist(c))
	})

	t.Run("maps non-first backend positionally", func(t *testing.T) {
		// Quota is on be-c, the third (index 2) BackendRef.
		quotaOnC := map[string][]aigv1a1.QuotaPolicy{
			"default/be-c": {{Spec: aigv1a1.QuotaPolicySpec{
				PerModelQuotas: []aigv1a1.PerModelQuota{{
					ModelName: ptr.To("claude"),
					Quota:     aigv1a1.QuotaDefinition{DefaultBucket: aigv1a1.QuotaValue{Limit: 100, Duration: "1m"}},
				}},
			}}},
		}
		c := &clusterv3.Cluster{
			Name: clusterName,
			LoadAssignment: &endpointv3.ClusterLoadAssignment{Endpoints: []*endpointv3.LocalityLbEndpoints{
				lbEndpointGroup(routePrefix, 0),
				lbEndpointGroup(routePrefix, 1),
				lbEndpointGroup(routePrefix, 2),
			}},
		}
		s.applyHostAllowlistToQuotaCluster(context.Background(), c, quotaOnC)

		_, _, s0 := endpointQuotaMeta(c.LoadAssignment.Endpoints[0].LbEndpoints[0])
		_, _, s1 := endpointQuotaMeta(c.LoadAssignment.Endpoints[1].LbEndpoints[0])
		require.False(t, s0)
		require.False(t, s1)
		b, m, s2 := endpointQuotaMeta(c.LoadAssignment.Endpoints[2].LbEndpoints[0])
		require.True(t, s2)
		require.Equal(t, "default/be-c", b)
		require.Equal(t, "claude", m)
		require.True(t, clusterWrappedInHostAllowlist(c))
	})

	t.Run("stamps every endpoint within a quota group", func(t *testing.T) {
		group := lbEndpointGroup(routePrefix, 0)
		group.LbEndpoints = append(group.LbEndpoints, &endpointv3.LbEndpoint{})
		c := &clusterv3.Cluster{
			Name: clusterName,
			LoadAssignment: &endpointv3.ClusterLoadAssignment{Endpoints: []*endpointv3.LocalityLbEndpoints{
				group,
			}},
		}
		s.applyHostAllowlistToQuotaCluster(context.Background(), c, quotaOnA)
		for _, ep := range c.LoadAssignment.Endpoints[0].LbEndpoints {
			b, m, stamped := endpointQuotaMeta(ep)
			require.True(t, stamped)
			require.Equal(t, "default/be-a", b)
			require.Equal(t, "gpt-4", m)
		}
		require.True(t, clusterWrappedInHostAllowlist(c))
	})

	t.Run("quota group with no endpoints is not wrapped", func(t *testing.T) {
		emptyGroup := lbEndpointGroup(routePrefix, 0)
		emptyGroup.LbEndpoints = nil
		c := &clusterv3.Cluster{
			Name: clusterName,
			LoadAssignment: &endpointv3.ClusterLoadAssignment{Endpoints: []*endpointv3.LocalityLbEndpoints{
				emptyGroup,
			}},
		}
		s.applyHostAllowlistToQuotaCluster(context.Background(), c, quotaOnA)
		require.False(t, clusterWrappedInHostAllowlist(c))
	})

	t.Run("zero-weight quota backend is skipped", func(t *testing.T) {
		zeroWeightRoute := &aigv1b1.AIGatewayRoute{
			ObjectMeta: metav1.ObjectMeta{Name: "zwroute", Namespace: "default"},
			Spec: aigv1b1.AIGatewayRouteSpec{
				Rules: []aigv1b1.AIGatewayRouteRule{{
					BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{
						{Name: "be-a", ModelNameOverride: "gpt-4", Weight: ptr.To(int32(0))},
					},
				}},
			},
		}
		zeroWeightServer := newTestServerWithRoute(t, zeroWeightRoute)
		c := &clusterv3.Cluster{
			Name: "httproute/default/zwroute/rule/0",
			LoadAssignment: &endpointv3.ClusterLoadAssignment{Endpoints: []*endpointv3.LocalityLbEndpoints{
				lbEndpointGroup("httproute/default/zwroute/rule/0", 0),
			}},
		}
		zeroWeightServer.applyHostAllowlistToQuotaCluster(context.Background(), c, quotaOnA)
		require.False(t, clusterWrappedInHostAllowlist(c))
	})

	t.Run("logs and skips host_allowlist marshal error", func(t *testing.T) {
		originalMarshalAny := marshalAny
		t.Cleanup(func() {
			marshalAny = originalMarshalAny
		})
		marshalAny = func(proto.Message) (*anypb.Any, error) {
			return nil, errors.New("forced marshal error")
		}

		c := &clusterv3.Cluster{
			Name: clusterName,
			LoadAssignment: &endpointv3.ClusterLoadAssignment{Endpoints: []*endpointv3.LocalityLbEndpoints{
				lbEndpointGroup(routePrefix, 0),
			}},
			LoadBalancingPolicy: &clusterv3.LoadBalancingPolicy{
				Policies: []*clusterv3.LoadBalancingPolicy_Policy{{
					TypedExtensionConfig: &corev3.TypedExtensionConfig{Name: "existing-picker"},
				}},
			},
		}
		s.applyHostAllowlistToQuotaCluster(context.Background(), c, quotaOnA)
		require.False(t, clusterWrappedInHostAllowlist(c))
	})
}

// TestMaybeInjectQuotaRateLimiting_MergedClusters covers routes that send to clusters merged by Envoy
// Gateway MergeBackends: quota is resolved from the route, and only per-rule clusters are wrapped in
// host_allowlist.
func TestMaybeInjectQuotaRateLimiting_MergedClusters(t *testing.T) {
	const (
		mergedA    = "backend/default/backend-a/0"
		mergedC    = "backend/default/backend-c/0/http"
		perRule1   = "httproute/default/gpt-4/rule/1"
		rcName     = "test-route-config"
		routeRule0 = "httproute/default/gpt-4/rule/0/match/0/*"
		routeRule1 = "httproute/default/gpt-4/rule/1/match/0/*"
		routeRule2 = "httproute/default/gpt-4/rule/2/match/0/*"
	)
	aigwRoute := &aigv1b1.AIGatewayRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "gpt-4", Namespace: "default"},
		Spec: aigv1b1.AIGatewayRouteSpec{Rules: []aigv1b1.AIGatewayRouteRule{
			// A single backendRef with a quota, merged.
			{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "backend-a", ModelNameOverride: "m-a"}}},
			// A failover rule, kept out of merging by the controller.
			{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{
				{Name: "backend-a", ModelNameOverride: "m-a"},
				{Name: "backend-b", ModelNameOverride: "m-b"},
			}},
			// No quota, merged.
			{BackendRefs: []aigv1b1.AIGatewayRouteRuleBackendRef{{Name: "backend-c"}}},
		}},
	}
	// The policy also targets backend-x, which no rule references.
	qp := aigv1a1.QuotaPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "qp", Namespace: "default", UID: "uid-qp"},
		Spec: aigv1a1.QuotaPolicySpec{
			TargetRefs: []gwapiv1a2.NamespacedPolicyTargetReference{{Name: "backend-a"}, {Name: "backend-x"}},
			PerModelQuotas: []aigv1a1.PerModelQuota{{
				ModelName: ptr.To("m-a"),
				Quota:     aigv1a1.QuotaDefinition{DefaultBucket: aigv1a1.QuotaValue{Limit: 100, Duration: "1m"}},
			}},
		},
	}
	s := newTestServerWithRoute(t, aigwRoute, qp)

	clusters := []*clusterv3.Cluster{
		testCluster(mergedA),
		{Name: perRule1, LoadAssignment: &endpointv3.ClusterLoadAssignment{Endpoints: []*endpointv3.LocalityLbEndpoints{
			lbEndpointGroup(perRule1, 0), lbEndpointGroup(perRule1, 1),
		}}},
		testCluster(mergedC),
	}
	routeConfigs := routeConfigOf(
		aiRoute(routeRule0, mergedA),
		aiRoute(routeRule1, perRule1),
		aiRoute(routeRule2, mergedC),
		// A route AI Gateway does not own, sharing the merged cluster.
		withClusters(&routev3.Route{Name: "httproute/default/plain/rule/0/match/0/*"}, mergedA),
	)
	routeConfigs[0].Name = rcName
	hcm := &httpconnectionmanagerv3.HttpConnectionManager{
		RouteSpecifier: &httpconnectionmanagerv3.HttpConnectionManager_Rds{
			Rds: &httpconnectionmanagerv3.Rds{RouteConfigName: rcName},
		},
		HttpFilters: []*httpconnectionmanagerv3.HttpFilter{{Name: wellknown.Router}},
	}
	ln := &listenerv3.Listener{Name: "listener", FilterChains: []*listenerv3.FilterChain{{
		Filters: []*listenerv3.Filter{{
			Name:       wellknown.HTTPConnectionManager,
			ConfigType: &listenerv3.Filter_TypedConfig{TypedConfig: mustToAny(t, hcm)},
		}},
	}}}

	clusters, err := s.maybeInjectQuotaRateLimiting(t.Context(), clusters, []*listenerv3.Listener{ln}, routeConfigs)
	require.NoError(t, err)

	routes := routeConfigs[0].VirtualHosts[0].Routes
	// The route on the merged cluster is limited, and only for the backend its rule references.
	require.Equal(t, []string{"default/backend-a m-a"}, requestTimeDescriptors(t, routes[0]))
	require.Equal(t, []string{"default/backend-a m-a"}, requestTimeDescriptors(t, routes[1]))
	require.NotContains(t, routes[2].TypedPerFilterConfig, quotaRateLimitFilterName)
	require.NotContains(t, routes[3].TypedPerFilterConfig, quotaRateLimitFilterName)

	updatedHCM, _, err := findHCM(ln.FilterChains[0])
	require.NoError(t, err)
	require.Equal(t, quotaRateLimitFilterName, updatedHCM.HttpFilters[0].Name)

	// Only the per-rule cluster is wrapped in host_allowlist. The endpoints of the merged clusters are shared
	// across routes, so they are left as they are.
	byName := make(map[string]*clusterv3.Cluster)
	for _, c := range clusters {
		byName[c.Name] = c
	}
	require.Contains(t, byName, quotaRateLimitClusterName)
	require.True(t, clusterWrappedInHostAllowlist(byName[perRule1]))
	for _, name := range []string{mergedA, mergedC} {
		require.False(t, clusterWrappedInHostAllowlist(byName[name]), name)
		require.Nil(t, byName[name].LoadAssignment.Endpoints[0].LbEndpoints[0].Metadata, name)
	}
}

// requestTimeDescriptors returns the "backend model" values of the request-time quota rate limits of the
// route.
func requestTimeDescriptors(t *testing.T, route *routev3.Route) []string {
	t.Helper()
	require.Contains(t, route.TypedPerFilterConfig, quotaRateLimitFilterName)
	perRoute := &ratelimitfilterv3.RateLimitPerRoute{}
	require.NoError(t, route.TypedPerFilterConfig[quotaRateLimitFilterName].UnmarshalTo(perRoute))
	var descriptors []string
	for _, rl := range perRoute.RateLimits {
		if !rl.ApplyOnStreamDone {
			descriptors = append(descriptors,
				rl.Actions[0].GetGenericKey().GetDescriptorValue()+" "+rl.Actions[1].GetGenericKey().GetDescriptorValue())
		}
	}
	return descriptors
}

// TestPostTranslateModify_QuotaOnMergedClusters runs the whole PostTranslateModify, so that the quota rate
// limiting is checked together with the handling of the merged clusters it runs after.
func TestPostTranslateModify_QuotaOnMergedClusters(t *testing.T) {
	const (
		ns     = "ns"
		merged = "backend/ns/openai/0"
		rcName = "route-config"
	)
	c := newFakeClient()
	// key-a and key-b are two AIServiceBackends, say with different credentials, for the same Backend.
	for _, name := range []string{"key-a", "key-b"} {
		require.NoError(t, c.Create(t.Context(), &aigv1b1.AIServiceBackend{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: aigv1b1.AIServiceBackendSpec{BackendRef: gwapiv1.BackendObjectReference{
				Name:  "openai",
				Group: ptr.To(gwapiv1.Group("gateway.envoyproxy.io")),
				Kind:  ptr.To(gwapiv1.Kind("Backend")),
			}},
		}))
	}
	for name, refs := range map[string][]aigv1b1.AIGatewayRouteRuleBackendRef{
		// r1 and r2 send to the same merged cluster through different AIServiceBackends.
		"r1": {{Name: "key-a", ModelNameOverride: "m1"}},
		"r2": {{Name: "key-b", ModelNameOverride: "m2"}},
	} {
		require.NoError(t, c.Create(t.Context(), &aigv1b1.AIGatewayRoute{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       aigv1b1.AIGatewayRouteSpec{Rules: []aigv1b1.AIGatewayRouteRule{{BackendRefs: refs}}},
		}))
	}
	quotaPolicy := func(name, target, model string, extraTargets ...string) *aigv1a1.QuotaPolicy {
		targets := []gwapiv1a2.NamespacedPolicyTargetReference{{Name: gwapiv1.ObjectName(target)}}
		for _, t := range extraTargets {
			targets = append(targets, gwapiv1a2.NamespacedPolicyTargetReference{Name: gwapiv1.ObjectName(t)})
		}
		return &aigv1a1.QuotaPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, UID: types.UID("uid-" + name)},
			Spec: aigv1a1.QuotaPolicySpec{
				TargetRefs: targets,
				PerModelQuotas: []aigv1a1.PerModelQuota{{
					ModelName: ptr.To(model),
					Quota:     aigv1a1.QuotaDefinition{DefaultBucket: aigv1a1.QuotaValue{Limit: 100, Duration: "1m"}},
				}},
			},
		}
	}
	// qp-a also targets backend-x, which no route references.
	require.NoError(t, c.Create(t.Context(), quotaPolicy("qp-a", "key-a", "m1", "backend-x")))
	require.NoError(t, c.Create(t.Context(), quotaPolicy("qp-b", "key-b", "m2")))
	s, err := New(c, nil, logr.Discard(), udsPath, false, nil, nil, "envoy-ai-gateway-ratelimit.envoy-gateway-system", 5, false)
	require.NoError(t, err)

	mergedCluster := testCluster(merged)
	r1 := aiRoute("httproute/ns/r1/rule/0/match/0/*", merged)
	r2 := aiRoute("httproute/ns/r2/rule/0/match/0/*", merged)
	// A route AI Gateway does not own, sharing the merged cluster.
	plain := withClusters(&routev3.Route{Name: "httproute/ns/plain/rule/0/match/0/*"}, merged)
	routeConfigs := routeConfigOf(r1, r2, plain)
	routeConfigs[0].Name = rcName
	hcm := &httpconnectionmanagerv3.HttpConnectionManager{
		RouteSpecifier: &httpconnectionmanagerv3.HttpConnectionManager_Rds{
			Rds: &httpconnectionmanagerv3.Rds{RouteConfigName: rcName},
		},
		HttpFilters: []*httpconnectionmanagerv3.HttpFilter{{Name: wellknown.Router}},
	}
	ln := &listenerv3.Listener{Name: "listener", FilterChains: []*listenerv3.FilterChain{{
		Filters: []*listenerv3.Filter{{
			Name:       wellknown.HTTPConnectionManager,
			ConfigType: &listenerv3.Filter_TypedConfig{TypedConfig: mustToAny(t, hcm)},
		}},
	}}}

	_, err = s.PostTranslateModify(t.Context(), &egextension.PostTranslateModifyRequest{
		Clusters:  []*clusterv3.Cluster{mergedCluster},
		Listeners: []*listenerv3.Listener{ln},
		Routes:    routeConfigs,
	})
	require.NoError(t, err)

	// Each route sharing the merged cluster is limited for its own backend and model only, and keeps the
	// index the external processor resolves its backend from.
	require.Equal(t, []string{"ns/key-a m1"}, requestTimeDescriptors(t, r1))
	require.Equal(t, "ns/openai/0=ns/key-a/route/r1/rule/0/ref/0", mergedBackendNamesOf(r1))
	require.Equal(t, []string{"ns/key-b m2"}, requestTimeDescriptors(t, r2))
	require.Equal(t, "ns/openai/0=ns/key-b/route/r2/rule/0/ref/0", mergedBackendNamesOf(r2))
	require.NotContains(t, plain.TypedPerFilterConfig, quotaRateLimitFilterName)

	updatedHCM, _, err := findHCM(ln.FilterChains[0])
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(updatedHCM.HttpFilters, func(f *httpconnectionmanagerv3.HttpFilter) bool {
		return f.Name == quotaRateLimitFilterName
	}))

	// The merged cluster keeps the upstream filters, and is not wrapped in host_allowlist: its shared
	// endpoints carry no backend for it to match.
	require.NotEmpty(t, upstreamExtProcRequestAttributes(t, mergedCluster))
	require.False(t, clusterWrappedInHostAllowlist(mergedCluster))
	endpointMetadata := mergedCluster.LoadAssignment.Endpoints[0].LbEndpoints[0].GetMetadata().
		GetFilterMetadata()[internalapi.InternalEndpointMetadataNamespace]
	require.NotContains(t, endpointMetadata.GetFields(), internalapi.InternalMetadataShortBackendNameKey)
}
