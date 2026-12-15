{{- define "standalone-atg.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "standalone-atg.controllerServiceAccount" -}}
{{- default (printf "%s-control" (include "standalone-atg.fullname" . | trunc 54 | trimSuffix "-")) .Values.serviceAccount.name | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "standalone-atg.inputsServiceAccount" -}}
{{- default (printf "%s-inputs" (include "standalone-atg.fullname" . | trunc 55 | trimSuffix "-")) .Values.workers.inputsServiceAccount | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "standalone-atg.preparationServiceAccount" -}}
{{- default (printf "%s-prepare" (include "standalone-atg.fullname" . | trunc 53 | trimSuffix "-")) .Values.workers.preparationServiceAccount | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "standalone-atg.executionServiceAccount" -}}
{{- default (printf "%s-maven" (include "standalone-atg.fullname" . | trunc 56 | trimSuffix "-")) .Values.workers.executionServiceAccount | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "standalone-atg.reportServiceAccount" -}}
{{- default (printf "%s-reader" (include "standalone-atg.fullname" . | trunc 55 | trimSuffix "-")) .Values.workers.reportServiceAccount | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "standalone-atg.controllerRole" -}}
{{- printf "%s-controller" (include "standalone-atg.fullname" . | trunc 52 | trimSuffix "-") -}}
{{- end -}}

{{- define "standalone-atg.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- $name := default .Chart.Name .Values.nameOverride -}}
{{- if contains $name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- define "standalone-atg.labels" -}}
app.kubernetes.io/name: {{ include "standalone-atg.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}
