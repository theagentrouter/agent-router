{*
 Copyright Envoy AI Gateway Authors
 SPDX-License-Identifier: Apache-2.0
 The full text of the Apache license is available in the LICENSE file at
 the root of the repo.
*}

{{/*
Expand the name of the chart.
*/}}
{{- define "ai-gateway-helm.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
We truncate at 63 chars because some Kubernetes name fields are limited to this (by the DNS naming spec).
If release name contains chart name it will be used as a full name.
*/}}
{{- define "ai-gateway-helm.controller.fullname" -}}
{{- if .Values.controller.fullnameOverride }}
{{- .Values.controller.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.controller.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Reserve 14 characters for the xDS suffix. Hash the full controller name when
shortening it so names sharing a prefix get distinct Services.
*/}}
{{- define "ai-gateway-helm.controller.rateLimitXDSServiceName" -}}
{{- $name := include "ai-gateway-helm.controller.fullname" . -}}
{{- if gt (len $name) 49 -}}
{{- $name = printf "%s-%s" (trunc 40 $name | trimSuffix "-") (sha256sum $name | trunc 8) -}}
{{- end -}}
{{- printf "%s-ratelimit-xds" $name -}}
{{- end }}

{{/*
Name of the Secret that holds the MCP session encryption seed.
*/}}
{{- define "ai-gateway-helm.controller.mcpSessionEncryptionSecretName" -}}
{{- if .Values.controller.mcp.sessionEncryption.existingSecret }}
{{- .Values.controller.mcp.sessionEncryption.existingSecret }}
{{- else }}
{{- printf "%s-mcp-session-encryption" (include "ai-gateway-helm.controller.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}

{{/*
Name of the Secret that holds the Files/Batch API id encryption seed.
*/}}
{{- define "ai-gateway-helm.controller.fileIDEncryptionSecretName" -}}
{{- if .Values.controller.fileIDEncryption.existingSecret }}
{{- .Values.controller.fileIDEncryption.existingSecret }}
{{- else }}
{{- printf "%s-file-id-encryption" (include "ai-gateway-helm.controller.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}

{{/*
Name of the Secret that holds the MCP session encryption fallback seed.
Uses fallback.existingSecret when set.
The fullname is truncated first so the suffix is always kept; otherwise a long fullname would truncate this
to the same name as the primary seed Secret.
*/}}
{{- define "ai-gateway-helm.controller.mcpFallbackSessionEncryptionSecretName" -}}
{{- if .Values.controller.mcp.sessionEncryption.fallback.existingSecret }}
{{- .Values.controller.mcp.sessionEncryption.fallback.existingSecret }}
{{- else }}
{{- printf "%s-mcp-session-encryption-fallback" (include "ai-gateway-helm.controller.fullname" . | trunc 31 | trimSuffix "-") }}
{{- end }}
{{- end }}

{{/*
Whether a fallback seed is configured, either inline or through an existing Secret.
*/}}
{{- define "ai-gateway-helm.controller.mcpFallbackSessionEncryptionEnabled" -}}
{{- if or .Values.controller.mcp.sessionEncryption.fallback.seed .Values.controller.mcp.sessionEncryption.fallback.existingSecret }}true{{- end }}
{{- end }}

{{/*
Name of the Secret that holds the Files/Batch API id encryption fallback seed.
The fullname is truncated first so the suffix is always kept; otherwise a long fullname would truncate this
to the same name as the primary seed Secret.
*/}}
{{- define "ai-gateway-helm.controller.fileIDFallbackEncryptionSecretName" -}}
{{- printf "%s-file-id-encryption-fallback" (include "ai-gateway-helm.controller.fullname" . | trunc 34 | trimSuffix "-") }}
{{- end }}

{{/*
Create chart name and version as used by the chart label.
*/}}
{{- define "ai-gateway-helm.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "ai-gateway-helm.labels" -}}
helm.sh/chart: {{ include "ai-gateway-helm.chart" . }}
{{ include "ai-gateway-helm.controller.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/*
Selector labels
*/}}
{{- define "ai-gateway-helm.controller.selectorLabels" -}}
app.kubernetes.io/name: {{ include "ai-gateway-helm.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Create the name of the service account to use
*/}}
{{- define "ai-gateway-helm.controller.serviceAccountName" -}}
{{- if .Values.controller.serviceAccount.create }}
{{- default (include "ai-gateway-helm.controller.fullname" .) .Values.controller.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.controller.serviceAccount.name }}
{{- end }}
{{- end }}

{{/*
Create the name of the cluster role to use
*/}}
{{- define "ai-gateway-helm.controller.clusterRoleName" -}}
{{- $existing := lookup "rbac.authorization.k8s.io/v1" "ClusterRole" "" (include "ai-gateway-helm.controller.serviceAccountName" .) }}
{{- if $existing }}
{{- (include "ai-gateway-helm.controller.serviceAccountName" .) }}
{{- else }}
{{- printf "%s:%s" (include "ai-gateway-helm.controller.serviceAccountName" .) (default "default" .Release.Namespace) }}
{{- end }}
{{- end }}

{{- define "ai-gateway-helm.inference-pool.clusterRoleName" -}}
{{- $existing := lookup "rbac.authorization.k8s.io/v1" "ClusterRole" "" "envoy-ai-gateway-inference-pool-reader" }}
{{- if $existing }}
{{- "envoy-ai-gateway-inference-pool-reader" }}
{{- else }}
{{- printf "%s:%s" "envoy-ai-gateway-inference-pool-reader" (default "default" .Release.Namespace)}}
{{- end}}
{{- end -}}

{{- define "ai-gateway-helm.inference-pool.clusterRoleBindingName" -}}
{{- $existing := lookup "rbac.authorization.k8s.io/v1" "ClusterRoleBinding" "" "envoy-ai-gateway-inference-pool-reader-binding" }}
{{- if $existing }}
{{- "envoy-ai-gateway-inference-pool-reader-binding" }}
{{- else }}
{{- printf "%s:%s" "envoy-ai-gateway-inference-pool-reader-binding" (default "default" .Release.Namespace)}}
{{- end}}
{{- end -}}

{{/*
Convert extraEnvVars array to semicolon-separated string for extProc
*/}}
{{- define "ai-gateway-helm.extProc.envVarsString" -}}
{{- $envVars := list -}}
{{- range .Values.extProc.extraEnvVars -}}
  {{- $envVars = append $envVars (printf "%s=%s" .name .value) -}}
{{- end -}}
{{- join ";" $envVars -}}
{{- end }}

{{/*
Convert imagePullSecrets array to semicolon-separated string for extProc
*/}}
{{- define "ai-gateway-helm.extProc.imagePullSecretsString" -}}
{{- $src := default .Values.global.imagePullSecrets .Values.extProc.imagePullSecrets -}}
{{- $secrets := list -}}
{{- range $src -}}
  {{- $secrets = append $secrets .name -}}
{{- end -}}
{{- join ";" $secrets -}}
{{- end }}

{{/*
Returns controller imagePullSecrets if defined, otherwise falls back to global.imagePullSecrets.
This returns YAML (not an object), intended to be used with `with (include ...)` in templates.
*/}}
{{- define "ai-gateway-helm.controller.imagePullSecrets" -}}
{{- $src := default .Values.global.imagePullSecrets .Values.controller.imagePullSecrets -}}
{{- if $src -}}
{{- toYaml $src -}}
{{- end -}}
{{- end -}}
