{{/*
Expand the name of the chart.
*/}}
{{- define "shared-device-group.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create chart name and version as used by the chart label.
*/}}
{{- define "shared-device-group.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "shared-device-group.labels" -}}
helm.sh/chart: {{ include "shared-device-group.chart" . }}
{{ include "shared-device-group.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/*
Selector labels
*/}}
{{- define "shared-device-group.selectorLabels" -}}
app.kubernetes.io/name: {{ include "shared-device-group.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}
