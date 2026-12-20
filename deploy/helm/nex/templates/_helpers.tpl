{{/* Resource name prefix. */}}
{{- define "nex.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- $name := default .Chart.Name .Values.nameOverride -}}
{{- if eq .Release.Name $name -}}
{{- $name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- define "nex.server.name" -}}{{ include "nex.fullname" . | trunc 56 | trimSuffix "-" }}-server{{- end -}}
{{- define "nex.agent.name" -}}{{ include "nex.fullname" . | trunc 57 | trimSuffix "-" }}-agent{{- end -}}

{{/* Common labels; workloads add their selector labels (name, instance). */}}
{{- define "nex.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/part-of: nex
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end -}}

{{- define "nex.server.selector" -}}
app.kubernetes.io/name: nex-server
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "nex.agent.selector" -}}
app.kubernetes.io/name: nex-agent
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "nex.server.secret" -}}{{ default (include "nex.server.name" .) .Values.server.existingSecret }}{{- end -}}
{{- define "nex.agent.secret" -}}{{ default (printf "%s-token" (include "nex.agent.name" .)) .Values.agent.existingSecret }}{{- end -}}
{{- define "nex.leaseName" -}}{{ include "nex.agent.name" . }}-events{{- end -}}
