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
{{- $ref := toString .ref -}}
{{- $digestParts := splitList "@" $ref -}}
{{- $base := index $digestParts 0 -}}
{{- $digest := "" -}}
{{- if gt (len $digestParts) 1 -}}
{{- $digest = index $digestParts 1 -}}
{{- end -}}
{{- /* A tag is only present in the last path segment, so a registry port
(registry.example.com:5000/name) is not mistaken for a tag. */ -}}
{{- $segments := splitList "/" $base -}}
{{- $lastSegment := index $segments (sub (len $segments) 1) -}}
{{- $repository := $base -}}
{{- $tag := "" -}}
{{- if contains ":" $lastSegment -}}
{{- $tagParts := splitList ":" $lastSegment -}}
{{- $tag = join ":" (rest $tagParts) -}}
{{- $repository = trimSuffix (printf ":%s" $tag) $base -}}
{{- end -}}
{{- $rewritten := include "agentarch.image.repository" (dict "root" $root "repository" $repository) -}}
{{- /* A digest takes precedence over a tag, matching agentarch.image. */ -}}
{{- if $digest -}}
{{- printf "%s@%s" $rewritten $digest -}}
{{- else if $tag -}}
{{- printf "%s:%s" $rewritten $tag -}}
{{- else -}}
{{- $rewritten -}}
{{- end -}}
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
Runtime registry configuration. The canonical control-plane.runtimeRegistries
block and the legacy aliases (factory.allowedImageRegistries,
runtimeBuilder.registry / imagePrefix) resolve to one effective value for the
ConfigMap and chart validation. Shipped values.yaml leaves both raw sides empty
and the built-in defaults live here (Rule F1).
*/}}
{{- define "agentarch.runtimeImageRegistry" -}}
{{- $cp := (index .Values "control-plane") | default dict -}}
{{- $rr := $cp.runtimeRegistries | default dict -}}
{{- $builder := $cp.runtimeBuilder | default dict -}}
{{- $canonical := trim (toString ($rr.defaultRegistry | default "")) -}}
{{- $legacy := trim (toString ($builder.registry | default "")) -}}
{{- if and $canonical $legacy (ne $canonical $legacy) -}}
{{- fail "control-plane.runtimeRegistries.defaultRegistry and control-plane.runtimeBuilder.registry are both set and differ; configure one" -}}
{{- end -}}
{{- if $canonical }}{{ $canonical }}{{ else if $legacy }}{{ $legacy }}{{ else }}ghcr.io{{ end -}}
{{- end }}

{{- define "agentarch.runtimeImagePrefix" -}}
{{- $cp := (index .Values "control-plane") | default dict -}}
{{- $rr := $cp.runtimeRegistries | default dict -}}
{{- $builder := $cp.runtimeBuilder | default dict -}}
{{- $canonical := trim (toString ($rr.defaultImagePrefix | default "")) -}}
{{- $legacy := trim (toString ($builder.imagePrefix | default "")) -}}
{{- if and $canonical $legacy (ne $canonical $legacy) -}}
{{- fail "control-plane.runtimeRegistries.defaultImagePrefix and control-plane.runtimeBuilder.imagePrefix are both set and differ; configure one" -}}
{{- end -}}
{{- if $canonical }}{{ $canonical }}{{ else if $legacy }}{{ $legacy }}{{ else }}agentarchdev/agentarch/runtimes{{ end -}}
{{- end }}

{{/* Returns the effective allowedHosts list comma-joined. */}}
{{- define "agentarch.runtimeAllowedHosts" -}}
{{- $cp := (index .Values "control-plane") | default dict -}}
{{- $rr := $cp.runtimeRegistries | default dict -}}
{{- $factory := $cp.factory | default dict -}}
{{- $canonical := list -}}
{{- range $entry := ($rr.allowedHosts | default (list)) -}}
{{- $canonical = append $canonical (trim (toString $entry)) -}}
{{- end -}}
{{- $legacy := list -}}
{{- range $entry := ($factory.allowedImageRegistries | default (list)) -}}
{{- $legacy = append $legacy (trim (toString $entry)) -}}
{{- end -}}
{{- if and $canonical $legacy -}}
{{- $canonicalSet := list -}}
{{- range $entry := $canonical -}}{{- $canonicalSet = append $canonicalSet (lower $entry) -}}{{- end -}}
{{- $legacySet := list -}}
{{- range $entry := $legacy -}}{{- $legacySet = append $legacySet (lower $entry) -}}{{- end -}}
{{- if ne (join "," (sortAlpha (uniq $canonicalSet))) (join "," (sortAlpha (uniq $legacySet))) -}}
{{- fail "control-plane.runtimeRegistries.allowedHosts and control-plane.factory.allowedImageRegistries are both set and differ; configure one" -}}
{{- end -}}
{{- end -}}
{{- if $canonical -}}
{{- join "," $canonical -}}
{{- else -}}
{{- join "," $legacy -}}
{{- end -}}
{{- end }}

{{/* Returns the effective builder provider: none | github. */}}
{{- define "agentarch.runtimeBuilderProvider" -}}
{{- $cp := (index .Values "control-plane") | default dict -}}
{{- $builder := $cp.runtimeBuilder | default dict -}}
{{- $enabled := $builder.enabled | default false -}}
{{- $provider := lower (trim (toString ($builder.provider | default ""))) -}}
{{- if not $provider -}}
{{- if $enabled -}}{{- $provider = "github" -}}{{- else -}}{{- $provider = "none" -}}{{- end -}}
{{- end -}}
{{- if not (has $provider (list "none" "github")) -}}
{{- fail (printf "control-plane.runtimeBuilder.provider must be \"\", \"none\", or \"github\" (got %q)" $provider) -}}
{{- end -}}
{{- if and $enabled (eq $provider "none") -}}
{{- fail "control-plane.runtimeBuilder.enabled=true requires provider=github; set enabled=false or provider=github" -}}
{{- end -}}
{{- $provider -}}
{{- end }}

{{/*
Merged pull-secret names for the runtime SandboxTemplate: images.pullSecrets
plus control-plane.runtimeRegistries.pullSecrets, deduplicated, comma-joined.
Names only; the chart never creates or renders Secret values.
*/}}
{{- define "agentarch.runtimePullSecretNames" -}}
{{- $cp := (index .Values "control-plane") | default dict -}}
{{- $rr := $cp.runtimeRegistries | default dict -}}
{{- $names := list -}}
{{- range $list := list ((.Values.images | default dict).pullSecrets | default list) ($rr.pullSecrets | default list) -}}
{{- range $secret := $list -}}
{{- $name := "" -}}
{{- if kindIs "map" $secret -}}{{- $name = toString ($secret.name | default "") -}}{{- else -}}{{- $name = toString $secret -}}{{- end -}}
{{- if and $name (not (has $name $names)) -}}{{- $names = append $names $name -}}{{- end -}}
{{- end -}}
{{- end -}}
{{- join "," $names -}}
{{- end }}

{{/* Validation helpers shared by _validate.tpl and registry/harness rules. */}}
{{- define "agentarch.validateRegistryHost" -}}
{{- $host := lower (toString .host) -}}
{{- $name := .name | default "registry host" -}}
{{- if not $host -}}
{{- fail (printf "%s must not be empty" $name) -}}
{{- end -}}
{{- if contains "://" $host -}}
{{- fail (printf "%s must be a registry host without a scheme (got %q)" $name $host) -}}
{{- end -}}
{{- $hostname := $host -}}
{{- if contains ":" $host -}}
{{- $parts := splitList ":" $host -}}
{{- if ne (len $parts) 2 -}}
{{- fail (printf "%s has a malformed port (got %q)" $name $host) -}}
{{- end -}}
{{- $port := index $parts 1 -}}
{{- if not (regexMatch "^[0-9]+$" $port) -}}
{{- fail (printf "%s port must be an integer between 1 and 65535 (got %q)" $name $host) -}}
{{- end -}}
{{- $number := int $port -}}
{{- if or (lt $number 1) (gt $number 65535) -}}
{{- fail (printf "%s port must be an integer between 1 and 65535 (got %q)" $name $host) -}}
{{- end -}}
{{- $hostname = index $parts 0 -}}
{{- end -}}
{{- if not (regexMatch "^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$" $hostname) -}}
{{- fail (printf "%s is not a valid registry host (got %q)" $name $host) -}}
{{- end -}}
{{- end }}

{{- define "agentarch.validateRepositoryPath" -}}
{{- $path := lower (toString .path) -}}
{{- $name := .name | default "repository path" -}}
{{- if not $path -}}
{{- fail (printf "%s must not be empty" $name) -}}
{{- end -}}
{{- if or (hasPrefix "/" $path) (hasSuffix "/" $path) (contains "//" $path) -}}
{{- fail (printf "%s must not contain empty components or a trailing slash (got %q)" $name $path) -}}
{{- end -}}
{{- if not (regexMatch "^[a-z0-9]+([._-][a-z0-9]+)*(/[a-z0-9]+([._-][a-z0-9]+)*)*$" $path) -}}
{{- fail (printf "%s must match [a-z0-9]+([._-][a-z0-9]+)*(/...)* (got %q)" $name $path) -}}
{{- end -}}
{{- end }}

{{/* Validates one registry allow-list entry under the shared §1.3 contract. */}}
{{- define "agentarch.validateRegistryEntry" -}}
{{- $raw := toString .entry -}}
{{- $entry := trim $raw -}}
{{- $source := .source | default "registry allow-list entry" -}}
{{- if not $entry -}}
{{- fail (printf "%s must not be empty" $source) -}}
{{- end -}}
{{- if regexMatch "[[:space:]]" $entry -}}
{{- fail (printf "%s %q must not contain whitespace" $source $entry) -}}
{{- end -}}
{{- if contains "://" $entry -}}
{{- fail (printf "%s %q must be a registry host or host/path prefix, not a URL" $source $entry) -}}
{{- end -}}
{{- if or (hasPrefix "/" $entry) (hasSuffix "/" $entry) (contains "//" $entry) -}}
{{- fail (printf "%s %q must not contain empty path components or a trailing slash" $source $entry) -}}
{{- end -}}
{{- $lower := lower $entry -}}
{{- if contains "/" $lower -}}
{{- $parts := splitList "/" $lower -}}
{{- include "agentarch.validateRegistryHost" (dict "host" (index $parts 0) "name" (printf "%s %q host" $source $entry)) -}}
{{- include "agentarch.validateRepositoryPath" (dict "path" (join "/" (rest $parts)) "name" (printf "%s %q path" $source $entry)) -}}
{{- else -}}
{{- include "agentarch.validateRegistryHost" (dict "host" $lower "name" (printf "%s %q host" $source $entry)) -}}
{{- end -}}
{{- end }}

{{- define "agentarch.validateHarnessBase" -}}
{{- $value := toString .value -}}
{{- $name := .name -}}
{{- if regexMatch "^[^@]+@sha256:(0{64}|f{64})$" $value -}}
{{- fail (printf "%s must not be an all-zero/all-f placeholder digest" $name) -}}
{{- end -}}
{{- if not (regexMatch "^[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:[0-9]+)?/[a-z0-9]+([._-][a-z0-9]+)*(/[a-z0-9]+([._-][a-z0-9]+)*)*@sha256:[a-f0-9]{64}$" $value) -}}
{{- fail (printf "%s must be a digest-pinned repository reference <registry>[:port]/<path>@sha256:<64 lowercase hex> (got %q)" $name $value) -}}
{{- end -}}
{{- $repo := index (splitList "@" $value) 0 -}}
{{- $parts := splitList "/" $repo -}}
{{- include "agentarch.validateRegistryHost" (dict "host" (index $parts 0) "name" (printf "%s registry host" $name)) -}}
{{- end }}

{{/*
Shared §1.3 matcher used by chart validation: a bare entry matches the registry
host exactly; a host/path entry matches the host and full repository at a
boundary. Returns "true" when allowed, otherwise empty.
*/}}
{{- define "agentarch.runtimeRegistryAllowed" -}}
{{- $registry := lower (trim (toString .registry)) -}}
{{- $repository := lower (trim (toString .repository)) -}}
{{- $allowed := false -}}
{{- range $raw := .allowed -}}
{{- $entry := trimSuffix "/" (lower (trim (toString $raw))) -}}
{{- if and $entry (not $allowed) -}}
{{- if contains "/" $entry -}}
{{- $parts := splitList "/" $entry -}}
{{- $entryHost := index $parts 0 -}}
{{- if and (eq $entryHost $registry) (or (eq $repository $entry) (hasPrefix (printf "%s/" $entry) $repository)) -}}
{{- $allowed = true -}}
{{- end -}}
{{- else if eq $entry $registry -}}
{{- $allowed = true -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if $allowed -}}true{{- end -}}
{{- end }}

{{- define "agentarch.validatePullSecrets" -}}
{{- $source := .source -}}
{{- range $secret := (.list | default (list)) -}}
{{- $name := "" -}}
{{- if kindIs "map" $secret -}}
{{- $name = toString ($secret.name | default "") -}}
{{- else -}}
{{- $name = toString $secret -}}
{{- end -}}
{{- if or (not $name) (gt (len $name) 253) (not (regexMatch "^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$" $name)) -}}
{{- fail (printf "%s entries must be Kubernetes Secret names (got %q)" $source $name) -}}
{{- end -}}
{{- end -}}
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
{{- include "agentarch.fullnameFor" (dict "root" . "chartName" "litellm" "values" $litellm) -}}
{{- end }}

{{/*
Checksum of the rendered control-plane ConfigMap. Pod templates carry it as
an annotation so chart-rendered non-secret setting changes roll every
consumer (API, worker, factory-sync). External Secret values are never read
or hashed here; rotating an existing Secret remains a manual rollout.
*/}}
{{- define "agentarch.controlPlaneConfigMapChecksum" -}}
{{- $cm := include (print $.Template.BasePath "/control-plane-configmap.yaml") . | fromYaml -}}
{{- toJson $cm.data | sha256sum -}}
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

{{- define "agentarch.tunnelImage" -}}
{{- $tunnel := .Values.tunnel | default dict -}}
{{- include "agentarch.image" (dict "root" . "image" ($tunnel.image | default dict)) -}}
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

{{- /*
The legacy in-process watcher source directory. Factory git sync no longer
sets this implicitly on API/worker pods: it runs in the dedicated
single-replica factory-sync Deployment so only one process publishes snapshots.
*/ -}}
{{- define "agentarch.factorySourceDir" -}}
{{- $cp := (index .Values "control-plane") | default dict -}}
{{- $factory := $cp.factory | default dict -}}
{{- $factory.sourceDir | default "" -}}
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
