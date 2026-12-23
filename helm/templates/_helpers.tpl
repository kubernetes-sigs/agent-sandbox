{{/*
Expand the name of the chart.
*/}}
{{- define "agent-sandbox.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
The namespace to deploy into.
*/}}
{{- define "agent-sandbox.namespace" -}}
{{- default .Release.Namespace .Values.namespace.name }}
{{- end }}

{{/*
The controller Service name.
*/}}
{{- define "agent-sandbox.serviceName" -}}
{{- default "agent-sandbox-controller" .Values.service.name }}
{{- end }}

{{/*
Common labels.
*/}}
{{- define "agent-sandbox.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | quote }}
app.kubernetes.io/name: {{ include "agent-sandbox.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- $version := .Values.image.tag | default .Chart.AppVersion }}
{{- if $version }}
app.kubernetes.io/version: {{ $version | quote }}
{{- end }}
{{- end }}

{{/*
Selector labels used by Deployment and Service.
*/}}
{{- define "agent-sandbox.selectorLabels" -}}
app.kubernetes.io/name: {{ include "agent-sandbox.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
The controller image reference.
*/}}
{{- define "agent-sandbox.image" -}}
{{- $tag := required "image.tag is required" (.Values.image.tag | default .Chart.AppVersion) }}
{{- printf "%s:%s" .Values.image.repository $tag }}
{{- end }}

{{/*
The normalized, deduplicated list of watched namespaces as JSON.
*/}}
{{- define "agent-sandbox.watchNamespaces" -}}
{{- $watchNamespaces := list -}}
{{- range splitList "," (default "" .Values.controller.watchNamespace) -}}
{{- $namespace := trim . -}}
{{- if and $namespace (not (has $namespace $watchNamespaces)) -}}
{{- $watchNamespaces = append $watchNamespaces $namespace -}}
{{- end -}}
{{- end -}}
{{- toJson $watchNamespaces -}}
{{- end }}

{{/*
The effective leader-election namespace for an in-cluster Helm deployment.
*/}}
{{- define "agent-sandbox.leaderElectionNamespace" -}}
{{- default (include "agent-sandbox.namespace" .) .Values.controller.leaderElectionNamespace -}}
{{- end }}
