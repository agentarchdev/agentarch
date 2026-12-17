{{- define "agentarch.notes" -}}
{{- $env := .Values.environment | default "development" }}
AgentArch chart {{ .Chart.Version }} installed as release {{ .Release.Name }} in namespace {{ .Release.Namespace }}.
Profile: {{ $env }}.
{{- if eq $env "production" }}

Control plane:
  - API Service: http://{{ include "agentarch.controlPlaneName" . }}.{{ .Release.Namespace }}.svc:{{ ((index .Values "control-plane").service | default dict).port | default 80 }}
{{- if .Values.ingress.enabled }}
  - Public Ingress: https://{{ .Values.ingress.host }}{{ if .Values.ingress.tls.enabled }} (TLS Secret {{ (.Values.ingress.tls).secretName }}){{ end }}
  - Webhook paths: /v1/hooks/github and /v1/hooks/github/pull (raw body, X-Hub-Signature-256 and X-GitHub-Delivery preserved; 1 MiB body cap; /metrics is not routed)
{{- else }}
  - No Ingress is enabled. Terminate HTTPS at your edge and forward raw bodies (1 MiB cap) and headers to the two webhook paths and the /v1 API paths; keep the metrics port off the public edge.
{{- end }}

Authentication: OIDC issuer {{ .Values.auth.issuer }} (audience {{ .Values.auth.audience }}). The dev bearer token is not rendered in production.

Secret: pre-created Secret "{{ .Values.existingSecret }}" in namespace {{ .Release.Namespace }}.
  Required keys (values are never printed here):
    databaseUrl, migrationDatabaseUrl, litellmMasterKey, internalToken, claimsPrivateKey
  Optional keys for enabled features:
    githubWebhookSecret, githubPullWebhookSecret
{{- if .Values.tunnel.enabled }}
    {{ .Values.tunnel.tokenKey | default "tunnelToken" }} (read by the chart-managed tunnel Deployment from Secret "{{ .Values.tunnel.existingSecret }}")
{{- end }}
{{- if .Values.temporal.tls.enabled }}
    Temporal TLS/mTLS: {{ (.Values.temporal.tls).caKey | default "temporalTlsCa" }}{{ if (.Values.temporal.tls).mtls }}, {{ (.Values.temporal.tls).certKey | default "temporalTlsCert" }}, {{ (.Values.temporal.tls).keyKey | default "temporalTlsKey" }}{{ end }}
{{- end }}
    temporalApiKey (optional API key for Temporal)
{{- if .Values.caBundle.enabled }}
    {{ (.Values.caBundle).key | default "caBundle" }} in {{ if (.Values.caBundle).configMap }}ConfigMap {{ (.Values.caBundle).configMap }}{{ else }}Secret {{ include "agentarch.caSecretName" . }}{{ end }}
{{- end }}
{{- if (index .Values "control-plane").factory.gitSync.enabled }}
    Private factory Git Secret: {{ ((index .Values "control-plane").factory.gitSync).existingSecret | default "(none: public repository)" }}
{{- end }}

Cloudflare tunnel:
{{- if .Values.tunnel.enabled }}
  - Enabled: Deployment {{ .Release.Name }}-tunnel reads the tunnel token from Secret "{{ .Values.tunnel.existingSecret }}" key "{{ .Values.tunnel.tokenKey | default "tunnelToken" }}" (value never printed). Route the public hostname through the Cloudflare tunnel to http://{{ include "agentarch.controlPlaneName" . }}.{{ .Release.Namespace }}.svc:{{ ((index .Values "control-plane").service | default dict).port | default 80 }}.
{{- else }}
  - Disabled (set tunnel.enabled=true with tunnel.existingSecret and tunnel.tokenKey to manage cloudflared in-cluster).
{{- end }}

External services:
  - Temporal: {{ .Values.temporal.hostPort }} namespace {{ .Values.temporal.namespace }} queue {{ .Values.temporal.taskQueue }} (TLS {{ ternary "on" "off" ((.Values.temporal.tls).enabled | default false) }})
  - LiteLLM management API: {{ .Values.litellm.url }}
  - Model gateway: {{ .Values.gateway.url }} (run pods: {{ include "agentarch.runGatewayURL" . }})
  - OTLP: {{ include "agentarch.telemetryOtlpEndpoint" . }}
  - Egress proxy: {{ include "agentarch.egressProxyURL" . | default "none (runs have no internet path)" }}

Verification:
  helm test {{ .Release.Name }} -n {{ .Release.Namespace }}
  kubectl -n {{ .Release.Namespace }} get pods,jobs,pdb
  Review deploy/README.md for the upgrade, backup/restore, secret rotation, registry mirroring and uninstall runbook.

Migration hook mode: {{ (.Values.database.migrate).hookMode | default "helm" }}. Do not delete the release namespace or external databases during an ordinary upgrade.
{{- else }}

This is the {{ $env }} profile. It is for local development and acceptance; do not use its committed dev credentials for real data.
{{- if (index .Values "control-plane").enabled }}
  - Control-plane Service: http://{{ include "agentarch.controlPlaneName" . }}.{{ .Release.Namespace }}.svc:{{ ((index .Values "control-plane").service | default dict).port | default 80 }}
{{- else }}
  - The in-cluster control-plane workload is disabled; run it on the host with a kubeconfig as documented in docs/dev-environment.md.
{{- end }}
  - Egress proxy: {{ include "agentarch.egressProxyURL" . | default "disabled" }}
{{- if .Values.tunnel.enabled }}
  - Cloudflare tunnel: enabled; token from Secret "{{ .Values.tunnel.existingSecret }}" key "{{ .Values.tunnel.tokenKey | default "tunnelToken" }}"
{{- end }}
  - Verification: helm test {{ .Release.Name }} -n {{ .Release.Namespace }} (after the control plane is running)
{{- end }}
{{- end }}
