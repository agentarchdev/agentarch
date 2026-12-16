{{/*
Chart-wide helpers.

Every Kubernetes object name is derived from .Release.Name and/or
.Release.Namespace. There is no global.namespace override: Helm installs into
the namespace you pass with -n/--create-namespace, and the subcharts use the
same release namespace. For release "agentarch" in namespace "control-plane"
the derived names stay agentarch-control-plane, agentarch-egress-proxy,
agentarch-agent-run, agentarch-egress-proxy (NetworkPolicy), and
agentarch-run-runtime, so the local acceptance and egress checks keep working.
*/}}

{{- define "agentarch.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "agentarch.labels" -}}
helm.sh/chart: {{ include "agentarch.chart" . | quote }}
app.kubernetes.io/part-of: agentarch
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{- define "agentarch.controlPlaneName" -}}
{{- $cp := (index .Values "control-plane") | default dict -}}
{{- if $cp.nameOverride -}}
{{- $cp.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- else if $cp.fullnameOverride -}}
{{- $cp.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-control-plane" .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end }}

{{- define "agentarch.controlPlaneSelectorLabels" -}}
app.kubernetes.io/name: control-plane
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{- define "agentarch.controlPlaneLabels" -}}
{{ include "agentarch.labels" . }}
app.kubernetes.io/name: control-plane
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/component: api
{{- end }}

{{- define "agentarch.workerLabels" -}}
{{ include "agentarch.labels" . }}
app.kubernetes.io/name: control-plane
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/component: worker
{{- end }}

{{- define "agentarch.controlPlaneServiceAccountName" -}}
{{- $cp := (index .Values "control-plane") | default dict -}}
{{- $sa := $cp.serviceAccount | default dict -}}
{{- if $sa.create -}}
{{- default (include "agentarch.controlPlaneName" .) $sa.name -}}
{{- else -}}
{{- default "default" $sa.name -}}
{{- end -}}
{{- end }}

{{- define "agentarch.secretName" -}}
{{- if .Values.existingSecret -}}
{{- .Values.existingSecret -}}
{{- else -}}
{{- include "agentarch.controlPlaneName" . -}}
{{- end -}}
{{- end }}

{{/*
Image reference helper. Input is a dict with root and image ({repository,
tag, digest}), or reproduce the platform image helper directly in a template.
A digest takes precedence over a tag. images.registry replaces the leading
registry host (or prepends one when the repository has none), and
images.prefix is inserted after the registry.
*/}}
{{- define "agentarch.image.repository" -}}
{{- $root := .root -}}
{{- $repository := .repository -}}
{{- $images := $root.Values.images | default dict -}}
{{- $registry := $images.registry | default "" -}}
{{- $prefix := $images.prefix | default "" -}}
{{- if $registry -}}
{{- $parts := splitList "/" $repository -}}
{{- $first := index $parts 0 -}}
{{- if or (contains "." $first) (contains ":" $first) (eq $first "localhost") -}}
{{- $rest := join "/" (rest $parts) -}}
{{- $repository = printf "%s/%s" $registry $rest -}}
{{- else -}}
{{- $repository = printf "%s/%s" $registry $repository -}}
{{- end -}}
{{- end -}}
{{- if $prefix -}}
{{- $parts := splitList "/" $repository -}}
{{- $first := index $parts 0 -}}
{{- if or (contains "." $first) (contains ":" $first) (eq $first "localhost") -}}
{{- $rest := join "/" (rest $parts) -}}
{{- if not (hasPrefix (printf "%s/" $prefix) $rest) -}}
{{- $repository = printf "%s/%s/%s" $first $prefix $rest -}}
{{- end -}}
{{- else -}}
{{- if not (hasPrefix (printf "%s/" $prefix) $repository) -}}
{{- $repository = printf "%s/%s" $prefix $repository -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- $repository -}}
{{- end }}

{{- define "agentarch.image" -}}
{{- $repository := include "agentarch.image.repository" (dict "root" .root "repository" .image.repository) -}}
{{- if .image.digest -}}
{{- printf "%s@%s" $repository .image.digest -}}
{{- else if .image.tag -}}
{{- printf "%s:%s" $repository (toString .image.tag) -}}
{{- else -}}
{{- printf "%s" $repository -}}
{{- end -}}
{{- end }}

{{- define "agentarch.image.ref" -}}
{{- $root := .root -}}
{{- $ref := .ref -}}
{{- $parts := splitList "@" $ref -}}
{{- $base := index $parts 0 -}}
{{- $suffix := "" -}}
{{- if gt (len $parts) 1 -}}
{{- $suffix = printf "@%s" (index $parts 1) -}}
{{- end -}}
{{- $images := $root.Values.images | default dict -}}
{{- $registry := $images.registry | default "" -}}
{{- $prefix := $images.prefix | default "" -}}
{{- if $registry -}}
{{- $pathParts := splitList "/" $base -}}
{{- $first := index $pathParts 0 -}}
{{- if or (contains "." $first) (contains ":" $first) (eq $first "localhost") -}}
{{- $rest := join "/" (rest $pathParts) -}}
{{- $base = printf "%s/%s" $registry $rest -}}
{{- else -}}
{{- $base = printf "%s/%s" $registry $base -}}
{{- end -}}
{{- end -}}
{{- if $prefix -}}
{{- $pathParts := splitList "/" $base -}}
{{- $first := index $pathParts 0 -}}
{{- if or (contains "." $first) (contains ":" $first) (eq $first "localhost") -}}
{{- $rest := join "/" (rest $pathParts) -}}
{{- if not (hasPrefix (printf "%s/" $prefix) $rest) -}}
{{- $base = printf "%s/%s/%s" $first $prefix $rest -}}
{{- end -}}
{{- else -}}
{{- if not (hasPrefix (printf "%s/" $prefix) $base) -}}
{{- $base = printf "%s/%s" $prefix $base -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- printf "%s%s" $base $suffix -}}
{{- end }}

{{- define "agentarch.imagePullSecrets" -}}
{{- $secrets := (.Values.images | default dict).pullSecrets | default list -}}
{{- range $secret := $secrets -}}
{{- if kindIs "map" $secret }}
- name: {{ required "images.pullSecrets entries must be strings or {name: ...}" $secret.name | quote }}
{{- else }}
- name: {{ $secret | quote }}
{{- end }}
{{- end }}
{{- end }}

{{- define "agentarch.hasPullSecrets" -}}
{{- if (.Values.images | default dict).pullSecrets -}}true{{- end -}}
{{- end }}

{{/*
Subchart-derived Service names. Keep these in sync with the upstream fullname
helpers so a Service name can change only through the subchart's own override
values, never through a second hidden name.
*/}}
{{- define "agentarch.fullnameFor" -}}
{{- $chartName := .chartName -}}
{{- $values := .values | default dict -}}
{{- if $values.fullnameOverride -}}
{{- $values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- $name := default $chartName $values.nameOverride -}}
{{- if contains $name .root.Release.Name -}}
{{- .root.Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .root.Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end }}

{{- define "agentarch.litellmServiceName" -}}
{{- $litellm := .Values.litellm | default dict -}}
{{- include "agentarch.fullnameFor" (dict "root" . "chartName" "litellm-helm" "values" $litellm) -}}
{{- end }}

{{- define "agentarch.tempoServiceName" -}}
{{- $tempo := .Values.tempo | default dict -}}
{{- include "agentarch.fullnameFor" (dict "root" . "chartName" "tempo" "values" $tempo) -}}
{{- end }}

{{- define "agentarch.collectorServiceName" -}}
{{- $collector := .Values.telemetry.collector | default dict -}}
{{- if $collector.serviceName -}}
{{- $collector.serviceName -}}
{{- else -}}
{{- $otel := index .Values "opentelemetry-collector" | default dict -}}
{{- include "agentarch.fullnameFor" (dict "root" . "chartName" "opentelemetry-collector" "values" $otel) -}}
{{- end -}}
{{- end }}

{{- define "agentarch.collectorEnabled" -}}
{{- if (index .Values "opentelemetry-collector").enabled -}}true{{- end -}}
{{- end }}

{{- define "agentarch.telemetryOtlpEndpoint" -}}
{{- $telemetry := .Values.telemetry | default dict -}}
{{- $collector := $telemetry.collector | default dict -}}
{{- if $telemetry.otlpEndpoint -}}
{{- $telemetry.otlpEndpoint -}}
{{- else if (index .Values "opentelemetry-collector").enabled -}}
{{- printf "http://%s.%s.svc:%d" (include "agentarch.collectorServiceName" .) .Release.Namespace ($collector.port | default 4317 | int) -}}
{{- end -}}
{{- end }}

{{- define "agentarch.agentOtlpEndpoint" -}}
{{- $telemetry := .Values.telemetry | default dict -}}
{{- $collector := $telemetry.collector | default dict -}}
{{- if $telemetry.agentOtlpEndpoint -}}
{{- $telemetry.agentOtlpEndpoint -}}
{{- else if (index .Values "opentelemetry-collector").enabled -}}
{{- printf "http://%s.%s.svc:%d" (include "agentarch.collectorServiceName" .) .Release.Namespace ($collector.httpPort | default 4318 | int) -}}
{{- else -}}
{{- $telemetry.otlpEndpoint | default "" -}}
{{- end -}}
{{- end }}

{{- define "agentarch.tempoOtlpEndpoint" -}}
{{- $telemetry := .Values.telemetry | default dict -}}
{{- $tempo := $telemetry.tempo | default dict -}}
{{- if $tempo.otlpEndpoint -}}
{{- $tempo.otlpEndpoint -}}
{{- else -}}
{{- printf "http://%s.%s.svc:4318" (include "agentarch.tempoServiceName" .) .Release.Namespace -}}
{{- end -}}
{{- end }}

{{- define "agentarch.egressProxyURL" -}}
{{- $proxy := .Values.egressProxy | default dict -}}
{{- $external := $proxy.external | default dict -}}
{{- $port := dig "service" "port" 8080 $proxy -}}
{{- if $external.enabled -}}
{{- $external.url | default $proxy.url | default "" -}}
{{- else if $proxy.enabled -}}
{{- if $proxy.url -}}
{{- $proxy.url -}}
{{- else -}}
{{- printf "http://%s-egress-proxy.%s.svc:%d" .Release.Name .Release.Namespace ($port | int) -}}
{{- end -}}
{{- else -}}
{{- $proxy.url | default "" -}}
{{- end -}}
{{- end }}

{{- define "agentarch.temporalServerName" -}}
{{- $temporal := .Values.temporal | default dict -}}
{{- $tls := $temporal.tls | default dict -}}
{{- if $tls.serverName -}}
{{- $tls.serverName -}}
{{- else -}}
{{- $parts := splitList ":" ($temporal.hostPort | default "") -}}
{{- index $parts 0 -}}
{{- end -}}
{{- end }}

{{- define "agentarch.sandboxInitImage" -}}
{{- $sandbox := .Values.sandbox | default dict -}}
{{- if $sandbox.initImage -}}
{{- include "agentarch.image.ref" (dict "root" . "ref" $sandbox.initImage) -}}
{{- else -}}
busybox:1.36
{{- end -}}
{{- end }}

{{- define "agentarch.sandboxRunnerImage" -}}
{{- $sandbox := .Values.sandbox | default dict -}}
{{- $image := $sandbox.image | default dict -}}
{{- include "agentarch.image" (dict "root" . "image" $image) -}}
{{- end }}

{{- define "agentarch.egressProxyImage" -}}
{{- $proxy := .Values.egressProxy | default dict -}}
{{- include "agentarch.image" (dict "root" . "image" ($proxy.image | default dict)) -}}
{{- end }}

{{- define "agentarch.migrateImage" -}}
{{- $db := .Values.database | default dict -}}
{{- $migrate := $db.migrate | default dict -}}
{{- include "agentarch.image" (dict "root" . "image" ($migrate.image | default dict)) -}}
{{- end }}

{{- define "agentarch.factoryctlImage" -}}
{{- $cp := (index .Values "control-plane") | default dict -}}
{{- $factory := $cp.factory | default dict -}}
{{- $syncJob := $factory.syncJob | default dict -}}
{{- include "agentarch.image" (dict "root" . "image" ($syncJob.image | default dict)) -}}
{{- end }}

{{- define "agentarch.controlPlaneImage" -}}
{{- $cp := (index .Values "control-plane") | default dict -}}
{{- include "agentarch.image" (dict "root" . "image" ($cp.image | default dict)) -}}
{{- end }}

{{- define "agentarch.gitSyncImage" -}}
{{- $cp := (index .Values "control-plane") | default dict -}}
{{- $factory := $cp.factory | default dict -}}
{{- $gitSync := $factory.gitSync | default dict -}}
{{- include "agentarch.image" (dict "root" . "image" ($gitSync.image | default dict)) -}}
{{- end }}

{{- define "agentarch.testsImage" -}}
{{- include "agentarch.image" (dict "root" . "image" ((.Values.tests | default dict).image | default dict)) -}}
{{- end }}

{{/*
NetworkPolicy port rendering. Ports may be integers or {protocol, port}
objects. Defaults to TCP when the protocol is omitted.
*/}}
{{- define "agentarch.npPorts" -}}
{{- range $port := .ports }}
{{- if kindIs "map" $port }}
- protocol: {{ $port.protocol | default "TCP" }}
  port: {{ $port.port }}
{{- else }}
- protocol: TCP
  port: {{ $port }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Build the peer list for an external NetworkPolicy destination. Accepts a dict
with cidrs, namespaceSelector, podSelector. Emits YAML *without* the leading
"to:" so the caller can combine peers in one rule.
*/}}
{{- define "agentarch.npExternalRule" -}}
{{- $config := .config | default dict -}}
{{- $ports := $config.ports | default .fallback | default list -}}
- to:
    {{- range $cidr := ($config.cidrs | default list) }}
    - ipBlock:
        cidr: {{ $cidr | quote }}
    {{- end }}
    {{- $nsSelector := $config.namespaceSelector | default dict }}
    {{- $podSelector := $config.podSelector | default dict }}
    {{- if $nsSelector }}
    - namespaceSelector:
        {{- toYaml $nsSelector | nindent 8 }}
      {{- if $podSelector }}
      podSelector:
        {{- toYaml $podSelector | nindent 8 }}
      {{- end }}
    {{- else if $podSelector }}
    - podSelector:
        {{- toYaml $podSelector | nindent 8 }}
    {{- end }}
  ports:
    {{- range $port := $ports }}
    - protocol: {{ if kindIs "map" $port }}{{ $port.protocol | default "TCP" }}{{ else }}TCP{{ end }}
      port: {{ if kindIs "map" $port }}{{ $port.port }}{{ else }}{{ $port }}{{ end }}
    {{- end }}
{{- end }}

{{/*
True when an external NetworkPolicy destination has at least one selector or
CIDR. Used by validation and by the run policy template.
*/}}
{{- define "agentarch.hasDestination" -}}
{{- $c := . | default dict -}}
{{- if or $c.cidrs $c.namespaceSelector $c.podSelector -}}true{{- end -}}
{{- end }}

{{/*
Port list for an external NetworkPolicy destination, falling back to the
component's platform default when ports is omitted.
*/}}
{{- define "agentarch.externalPorts" -}}
{{- $config := .config | default dict -}}
{{- if $config.ports -}}
{{- $config.ports -}}
{{- else -}}
{{- .fallback -}}
{{- end -}}
{{- end }}

{{/*
Whether any pod-scoped resource should read the OIDC/CA/claims wiring. Kept
explicit here so templates do not repeat environment comparisons.
*/}}
{{- define "agentarch.isProduction" -}}
{{- if eq (.Values.environment | default "") "production" -}}true{{- end -}}
{{- end }}

{{- define "agentarch.isDevAuth" -}}
{{- if and (ne (.Values.environment | default "") "production") (eq (.Values.auth.mode | default "oidc") "dev") -}}true{{- end -}}
{{- end }}

{{- define "agentarch.caSecretName" -}}
{{- $ca := .Values.caBundle | default dict -}}
{{- if $ca.existingSecret -}}
{{- $ca.existingSecret -}}
{{- else -}}
{{- include "agentarch.secretName" . -}}
{{- end -}}
{{- end }}

{{- define "agentarch.temporalSecretName" -}}
{{- $temporal := .Values.temporal | default dict -}}
{{- $tls := $temporal.tls | default dict -}}
{{- if $tls.existingSecret -}}
{{- $tls.existingSecret -}}
{{- else -}}
{{- include "agentarch.secretName" . -}}
{{- end -}}
{{- end }}

{{- define "agentarch.temporalApiKeySecretName" -}}
{{- $temporal := .Values.temporal | default dict -}}
{{- $apiKey := $temporal.apiKey | default dict -}}
{{- if $apiKey.existingSecret -}}
{{- $apiKey.existingSecret -}}
{{- else -}}
{{- include "agentarch.secretName" . -}}
{{- end -}}
{{- end }}

{{- define "agentarch.runGatewayURL" -}}
{{- $gateway := .Values.gateway | default dict -}}
{{- $gateway.runURL | default $gateway.url | default "" -}}
{{- end }}

{{- define "agentarch.factorySourceDir" -}}
{{- $cp := (index .Values "control-plane") | default dict -}}
{{- $factory := $cp.factory | default dict -}}
{{- $gitSync := $factory.gitSync | default dict -}}
{{- $syncJob := $factory.syncJob | default dict -}}
{{- $source := $factory.sourceDir | default "" -}}
{{- if or $gitSync.enabled $syncJob.enabled -}}
{{- $source = $source | default "/factory/source" -}}
{{- end -}}
{{- $source -}}
{{- end }}

{{- define "agentarch.workflowWorkerApi" -}}
{{- $cp := (index .Values "control-plane") | default dict -}}
{{- $worker := $cp.worker | default dict -}}
{{- if $worker.enabled -}}
false
{{- else if $cp.workflowWorker -}}
true
{{- else -}}
false
{{- end -}}
{{- end }}

{{/*
PDB and topology-spread boilerplate. topologySpread accepts the values block
enabled/maxSkew/topologyKey/whenUnsatisfiable plus selector labels and emits a
list. Explicit topologySpreadConstraints on the control plane take precedence
when present.
*/}}
{{- define "agentarch.topologySpread" -}}
{{- $ts := .ts | default dict -}}
{{- if $ts.enabled }}
- maxSkew: {{ $ts.maxSkew | default 1 }}
  topologyKey: {{ $ts.topologyKey | default "kubernetes.io/hostname" }}
  whenUnsatisfiable: {{ $ts.whenUnsatisfiable | default "ScheduleAnyway" }}
  labelSelector:
    matchLabels:
      {{- toYaml .labels | nindent 6 }}
{{- end }}
{{- end }}
