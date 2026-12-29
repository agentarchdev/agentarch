{{/*
Fail-fast validation for the platform chart.

values.schema.json catches structural and enum errors. These checks cover the
cross-field rules that JSON Schema cannot express cleanly: production profile
requirements, mutually exclusive bundled/external modes, digest pins, Secret
references, endpoint URLs, NetworkPolicy destinations, TLS file requirements,
and the dev-only Secret/credentials guard. Validation runs before any resource
in the release is rendered (000-validate.yaml calls this template).
*/}}

{{- define "agentarch.validate" -}}
{{- $env := .Values.environment | default "" -}}
{{- $isProd := eq $env "production" -}}
{{- if not (has $env (list "production" "development" "local" "dev")) -}}
{{- fail (printf "environment must be production, development, local, or dev (got %q)" $env) -}}
{{- end -}}

{{- $existingSecret := .Values.existingSecret | default "" -}}
{{- $devSecrets := .Values.devSecrets | default dict -}}
{{- if $isProd -}}
{{- if $devSecrets -}}
{{- fail "devSecrets is dev-only and must be empty when environment=production; use existingSecret with a pre-created Secret or External Secrets" -}}
{{- end -}}
{{- if not $existingSecret -}}
{{- fail "existingSecret is required when environment=production" -}}
{{- end -}}
{{- else -}}
{{- if and $existingSecret $devSecrets -}}
{{- fail "set either existingSecret or devSecrets, not both" -}}
{{- end -}}
{{- if and ((index .Values "control-plane").enabled) (not $existingSecret) (not $devSecrets) -}}
{{- fail "control-plane.enabled requires existingSecret or devSecrets outside the production profile" -}}
{{- end -}}
{{- end -}}

{{- $images := .Values.images | default dict -}}
{{- if $images.registry -}}
{{- if or (contains "://" $images.registry) (contains "/" $images.registry) -}}
{{- fail "images.registry must be a bare registry host, for example registry.example.com" -}}
{{- end -}}
{{- end -}}
{{- if $images.prefix -}}
{{- if or (hasPrefix "/" $images.prefix) (hasSuffix "/" $images.prefix) -}}
{{- fail "images.prefix must not start or end with /" -}}
{{- end -}}
{{- end -}}

{{- $auth := .Values.auth | default dict -}}
{{- $authMode := $auth.mode | default "oidc" -}}
{{- if and (ne $authMode "oidc") (or $auth.writeScopes $auth.writeRoles) -}}
{{- fail "auth.writeScopes and auth.writeRoles require auth.mode=oidc" -}}
{{- end -}}
{{- if not (has $authMode (list "oidc" "dev")) -}}
{{- fail (printf "auth.mode must be oidc or dev (got %q)" $authMode) -}}
{{- end -}}
{{- if $isProd -}}
{{- if ne $authMode "oidc" -}}
{{- fail "auth.mode must be oidc when environment=production; the dev bearer token is refused in production" -}}
{{- end -}}
{{- if not $auth.issuer -}}
{{- fail "auth.issuer is required when environment=production" -}}
{{- end -}}
{{- if not $auth.audience -}}
{{- fail "auth.audience is required when environment=production" -}}
{{- end -}}
{{- end -}}
{{- if eq $authMode "oidc" -}}
{{- if not $auth.issuer -}}
{{- fail "auth.issuer is required when auth.mode=oidc" -}}
{{- end -}}
{{- if not $auth.audience -}}
{{- fail "auth.audience is required when auth.mode=oidc" -}}
{{- end -}}
{{- end -}}
{{- if $auth.issuer -}}
{{- if not (regexMatch "^https?://[^/]+" (toString $auth.issuer)) -}}
{{- fail (printf "auth.issuer must be an absolute http or https URL (got %q)" (toString $auth.issuer)) -}}
{{- end -}}
{{- end -}}
{{- if $auth.jwksURL -}}
{{- if not (regexMatch "^https?://[^/]+" (toString $auth.jwksURL)) -}}
{{- fail (printf "auth.jwksURL must be an absolute http or https URL (got %q)" (toString $auth.jwksURL)) -}}
{{- end -}}
{{- end -}}

{{- $cp := (index .Values "control-plane") | default dict -}}
{{- $imageRefPattern := "^([a-zA-Z0-9]([a-zA-Z0-9.-]*[a-zA-Z0-9])?(:[0-9]+)?/)?[a-z0-9]+([._-][a-z0-9]+)*(/[a-z0-9]+([._-][a-z0-9]+)*)*(:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?(@sha256:[a-f0-9]{64})?$" -}}
{{- $tunnel := .Values.tunnel | default dict -}}
{{- $sandbox := .Values.sandbox | default dict -}}
{{- $temporal := .Values.temporal | default dict -}}
{{- $litellm := .Values.litellm | default dict -}}
{{- $gateway := .Values.gateway | default dict -}}
{{- $telemetry := .Values.telemetry | default dict -}}
{{- $egress := .Values.egressProxy | default dict -}}
{{- $np := .Values.networkPolicy | default dict -}}
{{- $ingress := .Values.ingress | default dict -}}
{{- $ca := .Values.caBundle | default dict -}}
{{- $db := .Values.database | default dict -}}
{{- $migrate := $db.migrate | default dict -}}
{{- $migrateEnabled := true -}}
{{- if hasKey $migrate "enabled" -}}
{{- $migrateEnabled = $migrate.enabled -}}
{{- end -}}
{{- $runtime := .Values.runtime | default dict -}}
{{- $otel := index .Values "opentelemetry-collector" | default dict -}}
{{- $otelEnabled := $otel.enabled | default false -}}

{{- if not (has ($runtime.mode | default "sandbox") (list "sandbox" "kagent")) -}}
{{- fail (printf "runtime.mode must be sandbox or kagent (got %q)" (toString ($runtime.mode | default ""))) -}}
{{- end -}}
{{- if eq ($runtime.mode | default "sandbox") "kagent" -}}
{{- fail "runtime.mode=kagent is not implemented; use sandbox" -}}
{{- end -}}

{{- if $isProd -}}
{{- if not ($cp.enabled | default false) -}}
{{- fail "control-plane.enabled must be true when environment=production" -}}
{{- end -}}
{{- end -}}

{{- $agentSandbox := index .Values "agent-sandbox" | default dict -}}
{{- if $agentSandbox.enabled -}}
{{- $asImage := $agentSandbox.image | default dict -}}
{{- if not $asImage.repository -}}
{{- fail "agent-sandbox.image.repository is required when agent-sandbox.enabled=true" -}}
{{- end -}}
{{- if $isProd -}}
{{- if not (regexMatch "^sha256:[a-f0-9]{64}$" (toString ($asImage.digest | default ""))) -}}
{{- fail "agent-sandbox.image.digest must be a sha256 digest when environment=production" -}}
{{- end -}}
{{- else if and (not $asImage.digest) (not $asImage.tag) -}}
{{- fail "agent-sandbox.image needs a tag or digest when agent-sandbox.enabled=true" -}}
{{- end -}}
{{- end -}}

{{- if $cp.enabled -}}
{{- $cpImage := $cp.image | default dict -}}
{{- $probes := $cp.probes | default dict -}}
{{- $readiness := $probes.readiness | default dict -}}
{{- $liveness := $probes.liveness | default dict -}}
{{- if and $readiness.path (ne (toString $readiness.path) "/readyz") -}}
{{- fail "control-plane.probes.readiness.path must stay /readyz; the control plane's dependency readiness endpoint is fixed" -}}
{{- end -}}
{{- if and $liveness.path (ne (toString $liveness.path) "/healthz") -}}
{{- fail "control-plane.probes.liveness.path must stay /healthz; liveness is the local process check" -}}
{{- end -}}
{{- if not $cpImage.repository -}}
{{- fail "control-plane.image.repository is required when control-plane.enabled=true" -}}
{{- end -}}
{{- if $isProd -}}
{{- if not (regexMatch "^sha256:[a-f0-9]{64}$" (toString ($cpImage.digest | default ""))) -}}
{{- fail "control-plane.image.digest must be a sha256 digest when environment=production" -}}
{{- end -}}
{{- else if and (not $cpImage.digest) (not $cpImage.tag) -}}
{{- fail "control-plane.image needs a tag or digest when control-plane.enabled=true" -}}
{{- end -}}
{{- if lt (int ($cp.replicaCount | default 1)) 1 -}}
{{- fail "control-plane.replicaCount must be at least 1" -}}
{{- end -}}
{{- $worker := $cp.worker | default dict -}}
{{- if $worker.enabled -}}
{{- if lt (int ($worker.replicaCount | default 1)) 1 -}}
{{- fail "control-plane.worker.replicaCount must be at least 1 when the worker Deployment is enabled" -}}
{{- end -}}
{{- end -}}
{{- $migrateImage := $migrate.image | default dict -}}
{{- if $migrateEnabled -}}
{{- if not $migrateImage.repository -}}
{{- fail "database.migrate.image.repository is required when database.migrate.enabled=true" -}}
{{- end -}}
{{- if $isProd -}}
{{- if not (regexMatch "^sha256:[a-f0-9]{64}$" (toString ($migrateImage.digest | default ""))) -}}
{{- fail "database.migrate.image.digest must be a sha256 digest when environment=production" -}}
{{- end -}}
{{- else if and (not $migrateImage.digest) (not $migrateImage.tag) -}}
{{- fail "database.migrate.image needs a tag or digest when migrate is enabled" -}}
{{- end -}}
{{- if not ($migrate.command | default (list "/migrate")) -}}
{{- fail "database.migrate.command must not be empty" -}}
{{- end -}}
{{- end -}}
{{- $hookMode := $migrate.hookMode | default "helm" -}}
{{- if not (has $hookMode (list "helm" "argocd" "flux")) -}}
{{- fail (printf "database.migrate.hookMode must be helm, argocd, or flux (got %q)" $hookMode) -}}
{{- end -}}
{{- if and $migrateEnabled (not $existingSecret) -}}
{{- fail "database.migrate.enabled requires existingSecret pointing to a pre-created Secret with migrationDatabaseUrl: the chart-managed devSecrets Secret has no database URLs, and helm/argocd migration hooks run before chart-created resources exist. Set existingSecret to a pre-created Secret or set database.migrate.enabled=false" -}}
{{- end -}}
{{- end -}}

{{- $dbRole := $db.runtimeRole | default "agentarch_runtime" -}}
{{- if not $dbRole -}}
{{- fail "database.runtimeRole must not be empty" -}}
{{- end -}}
{{- $localPostgres := .Values.localPostgres | default dict -}}
{{- $localPlatformPg := $localPostgres.platform | default dict -}}
{{- $localTemporalPg := $localPostgres.temporal | default dict -}}
{{- if $isProd -}}
{{- if or $localPostgres.enabled $localPlatformPg.enabled $localTemporalPg.enabled -}}
{{- fail "localPostgres is dev-only and must be disabled when environment=production; use an external PostgreSQL service" -}}
{{- end -}}
{{- else if and (not $localPostgres.enabled) (or $localPlatformPg.enabled $localTemporalPg.enabled) -}}
{{- fail "localPostgres.enabled must be true when localPostgres.platform.enabled or localPostgres.temporal.enabled is true" -}}
{{- end -}}

{{- if not $temporal.namespace -}}
{{- fail "temporal.namespace is required" -}}
{{- end -}}
{{- if not $temporal.taskQueue -}}
{{- fail "temporal.taskQueue is required" -}}
{{- end -}}
{{- if $isProd -}}
{{- if ne ($temporal.mode | default "") "external" -}}
{{- fail "temporal.mode must be external when environment=production" -}}
{{- end -}}
{{- if $temporal.enabled -}}
{{- fail "temporal.enabled must be false when environment=production; bundled Temporal is a dev/add-on profile only" -}}
{{- end -}}
{{- if not $temporal.hostPort -}}
{{- fail "temporal.hostPort is required when environment=production" -}}
{{- end -}}
{{- end -}}
{{- if $temporal.hostPort -}}
{{- if not (contains ":" (toString $temporal.hostPort)) -}}
{{- fail (printf "temporal.hostPort must be host:port (got %q)" (toString $temporal.hostPort)) -}}
{{- end -}}
{{- end -}}
{{- $tls := $temporal.tls | default dict -}}
{{- if $tls.enabled -}}
{{- if not ($tls.mtls | default false) -}}
{{- if and (not $tls.systemRoots) (not $tls.caKey) -}}
{{- fail "temporal.tls.caKey is required when Temporal TLS is enabled without tls.systemRoots=true (set systemRoots=true to use the OS CA bundle)" -}}
{{- end -}}
{{- end -}}
{{- if $tls.mtls -}}
{{- if or (not $tls.certKey) (not $tls.keyKey) -}}
{{- fail "temporal.tls.certKey and temporal.tls.keyKey are both required when temporal.tls.mtls=true" -}}
{{- end -}}
{{- if and (not $tls.caKey) (not $tls.systemRoots) -}}
{{- fail "temporal.tls.caKey is required for mTLS unless tls.systemRoots=true" -}}
{{- end -}}
{{- end -}}
{{- if and $tls.existingSecret (not $existingSecret) -}}
{{- fail "temporal.tls.existingSecret needs an existing control-plane Secret or a dedicated named Secret" -}}
{{- end -}}
{{- end -}}

{{- if $isProd -}}
{{- if ne ($litellm.mode | default "") "external" -}}
{{- fail "litellm.mode must be external when environment=production" -}}
{{- end -}}
{{- if $litellm.enabled -}}
{{- fail "litellm.enabled must be false when environment=production; bundled LiteLLM is a dev/add-on profile only" -}}
{{- end -}}
{{- if not $litellm.url -}}
{{- fail "litellm.url is required when environment=production" -}}
{{- end -}}
{{- if not (regexMatch "^https?://[^/]+" (toString $litellm.url)) -}}
{{- fail (printf "litellm.url must be an absolute http or https URL (got %q)" (toString $litellm.url)) -}}
{{- end -}}
{{- end -}}

{{- if not $gateway.url -}}
{{- if $isProd -}}
{{- fail "gateway.url is required when environment=production" -}}
{{- end -}}
{{- end -}}
{{- if $gateway.url -}}
{{- if not (regexMatch "^https?://[^/]+" (toString $gateway.url)) -}}
{{- fail (printf "gateway.url must be an absolute http or https URL (got %q)" (toString $gateway.url)) -}}
{{- end -}}
{{- end -}}
{{- if $gateway.runURL -}}
{{- if not (regexMatch "^https?://[^/]+" (toString $gateway.runURL)) -}}
{{- fail (printf "gateway.runURL must be an absolute http or https URL (got %q)" (toString $gateway.runURL)) -}}
{{- end -}}
{{- end -}}
{{- if $gateway.lessonURL -}}
{{- if not (regexMatch "^https?://[^/]+" (toString $gateway.lessonURL)) -}}
{{- fail (printf "gateway.lessonURL must be an absolute http or https URL (got %q)" (toString $gateway.lessonURL)) -}}
{{- end -}}
{{- end -}}
{{- if $isProd -}}
{{- if not $gateway.lessonModel -}}
{{- fail "gateway.lessonModel is required when environment=production" -}}
{{- end -}}
{{- if .Values.agentgateway.enabled -}}
{{- fail "agentgateway.enabled must be false when environment=production; bundled Gateway API/agentgateway is an add-on, not a production prerequisite" -}}
{{- end -}}
{{- if (index .Values "agentgateway-crds").enabled -}}
{{- fail "agentgateway-crds.enabled must be false when environment=production" -}}
{{- end -}}
{{- end -}}

{{- if .Values.gateway.tracing.enabled -}}
{{- if and .Values.agentgateway.enabled (not $otelEnabled) -}}
{{- fail "gateway.tracing.enabled requires the bundled Collector (opentelemetry-collector.enabled=true) when agentgateway is enabled" -}}
{{- end -}}
{{- end -}}

{{- if $telemetry.allowUnscrubbed -}}
{{- if $isProd -}}
{{- fail "telemetry.allowUnscrubbed must be false when environment=production" -}}
{{- end -}}
{{- end -}}
{{- $collector := $telemetry.collector | default dict -}}
{{- $externalExporter := $collector.externalExporter | default dict -}}
{{- $tempoTelemetry := $telemetry.tempo | default dict -}}
{{- if $tempoTelemetry.enabled -}}
{{- if not .Values.tempo.enabled -}}
{{- fail "telemetry.tempo.enabled requires tempo.enabled=true (Tempo is a bundled dev/add-on dependency)" -}}
{{- end -}}
{{- end -}}
{{- if $isProd -}}
{{- if .Values.tempo.enabled -}}
{{- fail "tempo.enabled must be false when environment=production; Tempo is part of the separate observability add-on" -}}
{{- end -}}
{{- if $tempoTelemetry.enabled -}}
{{- fail "telemetry.tempo.enabled must be false when environment=production" -}}
{{- end -}}
{{- end -}}
{{- if $otelEnabled -}}
{{- if not $externalExporter.endpoint -}}
{{- if and (not $tempoTelemetry.enabled) (not $telemetry.debugExporter) -}}
{{- fail "telemetry.collector.externalExporter.endpoint is required when the bundled Collector is enabled without Tempo/debug exporter" -}}
{{- end -}}
{{- if $isProd -}}
{{- fail "telemetry.collector.externalExporter.endpoint is required when the bundled Collector is enabled in production" -}}
{{- end -}}
{{- end -}}
{{- if $externalExporter.endpoint -}}
{{- if not (regexMatch "^https?://[^/]+" (toString $externalExporter.endpoint)) -}}
{{- fail (printf "telemetry.collector.externalExporter.endpoint must be an absolute URL (got %q)" (toString $externalExporter.endpoint)) -}}
{{- end -}}
{{- end -}}
{{- $protocol := $externalExporter.protocol | default "http" -}}
{{- if not (has $protocol (list "http" "grpc")) -}}
{{- fail (printf "telemetry.collector.externalExporter.protocol must be http or grpc (got %q)" $protocol) -}}
{{- end -}}
{{- end -}}
{{- $otlpEndpoint := include "agentarch.telemetryOtlpEndpoint" . -}}
{{- if $isProd -}}
{{- if not $otlpEndpoint -}}
{{- fail "telemetry.otlpEndpoint is required when environment=production and the bundled Collector is disabled" -}}
{{- end -}}
{{- end -}}
{{- if $otlpEndpoint -}}
{{- if not (regexMatch "^https?://[^/]+" (toString $otlpEndpoint)) -}}
{{- fail (printf "telemetry.otlpEndpoint must be an absolute http or https URL (got %q)" (toString $otlpEndpoint)) -}}
{{- end -}}
{{- end -}}
{{- $agentOtlp := include "agentarch.agentOtlpEndpoint" . -}}
{{- if $isProd -}}
{{- if not $agentOtlp -}}
{{- fail "telemetry.agentOtlpEndpoint or telemetry.otlpEndpoint is required when environment=production" -}}
{{- end -}}
{{- end -}}
{{- if $agentOtlp -}}
{{- if not (regexMatch "^https?://[^/]+" (toString $agentOtlp)) -}}
{{- fail (printf "telemetry.agentOtlpEndpoint must be an absolute http or https URL (got %q)" (toString $agentOtlp)) -}}
{{- end -}}
{{- end -}}

{{- $caEnabled := $ca.enabled | default false -}}
{{- if $caEnabled -}}
{{- if not $ca.key -}}
{{- fail "caBundle.key is required when caBundle.enabled=true" -}}
{{- end -}}
{{- if and $ca.existingSecret $ca.configMap -}}
{{- fail "set at most one of caBundle.existingSecret and caBundle.configMap" -}}
{{- end -}}
{{- if and (not $ca.existingSecret) (not $ca.configMap) (not $existingSecret) -}}
{{- fail "caBundle.enabled needs caBundle.existingSecret, caBundle.configMap, or existingSecret" -}}
{{- end -}}
{{- end -}}

{{- $egressEnabled := $egress.enabled | default false -}}
{{- $egressExternal := $egress.external | default dict -}}
{{- if and $egressEnabled $egressExternal.enabled -}}
{{- fail "egressProxy.enabled (bundled proxy) and egressProxy.external.enabled are mutually exclusive" -}}
{{- end -}}
{{- if $egressExternal.enabled -}}
{{- if not (or $egressExternal.url $egress.url) -}}
{{- fail "egressProxy.external.url (or egressProxy.url) is required when egressProxy.external.enabled=true" -}}
{{- end -}}
{{- else if include "agentarch.hasDestination" $egressExternal -}}
{{- fail "egressProxy.external.cidrs/namespaceSelector/podSelector require egressProxy.external.enabled=true" -}}
{{- end -}}
{{- $externalProxyPorts := $egressExternal.ports | default list -}}
{{- range $port := $externalProxyPorts -}}
{{- if kindIs "map" $port -}}
{{- if or (not (hasKey $port "port")) (and (hasKey $port "protocol") (not (has $port.protocol (list "TCP" "UDP" "SCTP")))) -}}
{{- fail "egressProxy.external.ports entries must be integers or {protocol: TCP|UDP|SCTP, port: N}" -}}
{{- end -}}
{{- else if not (regexMatch "^[0-9]+$" (toString $port)) -}}
{{- fail (printf "egressProxy.external.ports entry %q must be a port number" (toString $port)) -}}
{{- end -}}
{{- end -}}
{{- if $egress.url -}}
{{- if not (regexMatch "^https?://[^/]+" (toString $egress.url)) -}}
{{- fail (printf "egressProxy.url must be an absolute http or https URL (got %q)" (toString $egress.url)) -}}
{{- end -}}
{{- end -}}
{{- if $egressExternal.url -}}
{{- if not (regexMatch "^https?://[^/]+" (toString $egressExternal.url)) -}}
{{- fail (printf "egressProxy.external.url must be an absolute http or https URL (got %q)" (toString $egressExternal.url)) -}}
{{- end -}}
{{- end -}}
{{- if $egressEnabled -}}
{{- if not $egress.hosts -}}
{{- fail "egressProxy.hosts must name at least one host when the bundled egress proxy is enabled" -}}
{{- end -}}
{{- if gt (len $egress.hosts) 32 -}}
{{- fail "egressProxy.hosts has more than 32 entries; that is too broad to be an allow-list" -}}
{{- end -}}
{{- range $host := $egress.hosts -}}
{{- if or (empty $host) (contains "*" (toString $host)) (contains "/" (toString $host)) (contains ":" (toString $host)) (contains " " (toString $host)) -}}
{{- fail (printf "egressProxy.hosts entry %q must be a bare hostname" (toString $host)) -}}
{{- end -}}
{{- end -}}
{{- $proxyImage := $egress.image | default dict -}}
{{- if not (regexMatch "^sha256:[a-f0-9]{64}$" (toString ($proxyImage.digest | default ""))) -}}
{{- fail "egressProxy.image.digest must be a pinned sha256 digest when the bundled proxy is enabled" -}}
{{- end -}}
{{- if lt (int ($egress.replicas | default 2)) 1 -}}
{{- fail "egressProxy.replicas must be at least 1" -}}
{{- end -}}
{{- if not (contains ".svc" (toString ($egress.noProxy | default ""))) -}}
{{- fail "egressProxy.noProxy must include .svc so in-cluster calls bypass the proxy" -}}
{{- end -}}
{{- end -}}

{{- if $np.enabled -}}
{{- $external := $np.external | default dict -}}
{{- $extGateway := $external.gateway | default dict -}}
{{- $extCollector := $external.collector | default dict -}}
{{- $extProxy := $external.proxy | default dict -}}
{{- if and $np.gatewayNamespace (include "agentarch.hasDestination" $extGateway) -}}
{{- fail "set either networkPolicy.gatewayNamespace or networkPolicy.external.gateway, not both" -}}
{{- end -}}
{{- if and $otelEnabled (include "agentarch.hasDestination" $extCollector) -}}
{{- fail "networkPolicy.external.collector cannot be combined with the bundled Collector; it already uses the release-namespace rule" -}}
{{- end -}}
{{- if and $egressEnabled (include "agentarch.hasDestination" $extProxy) -}}
{{- fail "networkPolicy.external.proxy cannot be combined with the bundled egress proxy; it already uses the pod-selector rule" -}}
{{- end -}}
{{- if and (include "agentarch.hasDestination" $egressExternal) (include "agentarch.hasDestination" $extProxy) -}}
{{- fail "set external proxy NetworkPolicy peers only under egressProxy.external (clear networkPolicy.external.proxy)" -}}
{{- end -}}
{{- range $name := list "gateway" "collector" "proxy" -}}
{{- $rule := index $external $name | default dict -}}
{{- $ports := index $rule "ports" | default list -}}
{{- if $ports -}}
{{- range $port := $ports -}}
{{- if kindIs "map" $port -}}
{{- if or (not (hasKey $port "port")) (and (hasKey $port "protocol") (not (has $port.protocol (list "TCP" "UDP" "SCTP")))) -}}
{{- fail (printf "networkPolicy.external.%s.ports entries must be integers or {protocol: TCP|UDP|SCTP, port: N}" $name) -}}
{{- end -}}
{{- else if not (regexMatch "^[0-9]+$" (toString $port)) -}}
{{- fail (printf "networkPolicy.external.%s.ports entry %q must be a port number" $name (toString $port)) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if $isProd -}}
{{- if and (not $np.gatewayNamespace) (not (include "agentarch.hasDestination" $extGateway)) -}}
{{- fail "networkPolicy needs a gateway destination in production: set networkPolicy.gatewayNamespace (in-cluster gateway) or networkPolicy.external.gateway (CIDRs/namespaceSelector/podSelector plus ports)" -}}
{{- end -}}
{{- if and (not $otelEnabled) (not (include "agentarch.hasDestination" $extCollector)) -}}
{{- fail "networkPolicy needs a telemetry destination in production: enable the bundled Collector or set networkPolicy.external.collector" -}}
{{- end -}}
{{- if $egressExternal.enabled -}}
{{- if not (or (include "agentarch.hasDestination" $egressExternal) (include "agentarch.hasDestination" $extProxy)) -}}
{{- fail "egressProxy.external.cidrs/namespaceSelector/podSelector (or legacy networkPolicy.external.proxy) is required when egressProxy.external.enabled=true and networkPolicy.enabled=true" -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- if $ingress.enabled -}}
{{- if not ($cp.enabled | default false) -}}
{{- fail "ingress.enabled requires control-plane.enabled=true" -}}
{{- end -}}
{{- if not $ingress.host -}}
{{- fail "ingress.host is required when ingress.enabled=true" -}}
{{- end -}}
{{- $tls := $ingress.tls | default dict -}}
{{- if $tls.enabled -}}
{{- if not $tls.secretName -}}
{{- fail "ingress.tls.secretName is required when ingress.tls.enabled=true" -}}
{{- end -}}
{{- end -}}
{{- $svcPort := $ingress.servicePort | default "http" -}}
{{- if or (eq (toString $svcPort) "metrics") (and (kindIs "float64" $svcPort) (eq (int $svcPort) (int ($cp.metricsPort | default 9090)))) -}}
{{- fail "ingress must route to the HTTP API Service port, never the metrics port" -}}
{{- end -}}
{{- if kindIs "string" $svcPort -}}
{{- if ne $svcPort "http" -}}
{{- fail "ingress.servicePort must be the API Service port name http or the numeric API Service port" -}}
{{- end -}}
{{- else if ne (int $svcPort) (int (((index .Values "control-plane").service | default dict).port | default 80)) -}}
{{- fail "ingress.servicePort numeric value must match control-plane.service.port (the API Service port)" -}}
{{- end -}}
{{- if not ($ingress.paths | default list) -}}
{{- fail "ingress.paths must not be empty when ingress.enabled=true" -}}
{{- end -}}
{{- end -}}

{{- if $tunnel.enabled -}}
{{- if not $tunnel.existingSecret -}}
{{- fail "tunnel.existingSecret is required when tunnel.enabled=true: the chart never creates the tunnel Secret; create a Secret with the cloudflared tunnel token or use External Secrets" -}}
{{- end -}}
{{- if not $tunnel.tokenKey -}}
{{- fail "tunnel.tokenKey is required when tunnel.enabled=true" -}}
{{- end -}}
{{- $tunnelImage := $tunnel.image | default dict -}}
{{- if not $tunnelImage.repository -}}
{{- fail "tunnel.image.repository is required when tunnel.enabled=true" -}}
{{- end -}}
{{- if $isProd -}}
{{- if not (regexMatch "^sha256:[a-f0-9]{64}$" (toString ($tunnelImage.digest | default ""))) -}}
{{- fail "tunnel.image.digest must be a sha256 digest when environment=production" -}}
{{- end -}}
{{- else if and (not $tunnelImage.digest) (not $tunnelImage.tag) -}}
{{- fail "tunnel.image needs a tag or digest when tunnel.enabled=true" -}}
{{- end -}}
{{- if lt (int ($tunnel.replicas | default 1)) 1 -}}
{{- fail "tunnel.replicas must be at least 1" -}}
{{- end -}}
{{- $tunnelPort := int ($tunnel.metricsPort | default 2000) -}}
{{- if or (lt $tunnelPort 1) (gt $tunnelPort 65535) -}}
{{- fail "tunnel.metricsPort must be between 1 and 65535" -}}
{{- end -}}
{{- end -}}

{{- if $sandbox.enabled | default true -}}
{{- if not $sandbox.templateName -}}
{{- fail "sandbox.templateName must not be empty" -}}
{{- end -}}
{{- $runner := $sandbox.image | default dict -}}
{{- if not $runner.repository -}}
{{- fail "sandbox.image.repository is required when sandbox.enabled=true" -}}
{{- end -}}
{{- $sandboxInitImage := toString ($sandbox.initImage | default "") -}}
{{- if $sandboxInitImage -}}
{{- if not (regexMatch $imageRefPattern $sandboxInitImage) -}}
{{- fail (printf "sandbox.initImage %q is not a valid image reference (expected [registry/]repository[:tag][@sha256:<64 hex>])" $sandboxInitImage) -}}
{{- end -}}
{{- end -}}
{{- $sandboxInitRendered := include "agentarch.sandboxInitImage" . -}}
{{- if not (regexMatch $imageRefPattern $sandboxInitRendered) -}}
{{- fail (printf "sandbox.initImage renders to invalid image reference %q with the current images.registry/images.prefix; check that the repository is not dropped" $sandboxInitRendered) -}}
{{- end -}}
{{- if $isProd -}}
{{- if not (regexMatch "^sha256:[a-f0-9]{64}$" (toString ($runner.digest | default ""))) -}}
{{- fail "sandbox.image.digest must be a sha256 digest when environment=production" -}}
{{- end -}}
{{- if not (regexMatch "@sha256:[a-f0-9]{64}$" $sandboxInitRendered) -}}
{{- fail "sandbox.initImage must be a digest-pinned image reference (@sha256:...) when environment=production; SANDBOX_INIT_IMAGE is passed to the run init container" -}}
{{- end -}}
{{- else if and (not $runner.digest) (not $runner.tag) -}}
{{- fail "sandbox.image needs a tag or digest" -}}
{{- end -}}
{{- if eq ($sandbox.networkPolicyManagement | default "Unmanaged") "Managed" -}}
{{- fail "sandbox.networkPolicyManagement must stay Unmanaged; Managed lets the controller add a permissive policy beside the chart's" -}}
{{- end -}}
{{- end -}}

{{- if $isProd -}}
{{- $testsImage := (.Values.tests | default dict).image | default dict -}}
{{- if not $testsImage.repository -}}
{{- fail "tests.image.repository is required when environment=production" -}}
{{- end -}}
{{- if not (regexMatch "^sha256:[a-f0-9]{64}$" (toString ($testsImage.digest | default ""))) -}}
{{- fail "tests.image.digest must be a sha256 digest when environment=production" -}}
{{- end -}}
{{- end -}}

{{- $cpFactory := $cp.factory | default dict -}}
{{- $gitSync := $cpFactory.gitSync | default dict -}}
{{- $syncJob := $cpFactory.syncJob | default dict -}}
{{- if and $gitSync.enabled $syncJob.enabled -}}
{{- fail "control-plane.factory.gitSync.enabled and control-plane.factory.syncJob.enabled are mutually exclusive; configure one single writer" -}}
{{- end -}}
{{- $factorySourceDir := $cpFactory.sourceDir | default "" -}}
{{- if $factorySourceDir -}}
{{- if $gitSync.enabled -}}
{{- fail "control-plane.factory.sourceDir must be empty when gitSync.enabled=true; the dedicated factory-sync Deployment sets FACTORY_SOURCE_DIR" -}}
{{- end -}}
{{- if $syncJob.enabled -}}
{{- fail "control-plane.factory.sourceDir must be empty when syncJob.enabled=true; factoryctl sync runs in the Job" -}}
{{- end -}}
{{- $apiReplicas := int ($cp.replicaCount | default 1) -}}
{{- $workerFactory := $cp.worker | default dict -}}
{{- if gt $apiReplicas 1 -}}
{{- fail "control-plane.factory.sourceDir starts the in-process watcher in every API replica; leave sourceDir empty and use control-plane.factory.gitSync (single-replica factory-sync Deployment) or syncJob" -}}
{{- end -}}
{{- if $workerFactory.enabled -}}
{{- fail "control-plane.factory.sourceDir starts the in-process watcher in API and worker pods; leave sourceDir empty and use control-plane.factory.gitSync (single-replica factory-sync Deployment) or syncJob" -}}
{{- end -}}
{{- end -}}
{{- if $gitSync.enabled -}}
{{- if not $gitSync.repository -}}
{{- fail "control-plane.factory.gitSync.repository is required when gitSync is enabled" -}}
{{- end -}}
{{- if not $gitSync.revision -}}
{{- fail "control-plane.factory.gitSync.revision is required when gitSync is enabled" -}}
{{- end -}}
{{- if not (regexMatch "^sha256:[a-f0-9]{64}$" (toString ((($gitSync.image | default dict).digest) | default ""))) -}}
{{- if $isProd -}}
{{- fail "control-plane.factory.gitSync.image.digest must be a sha256 digest when environment=production" -}}
{{- end -}}
{{- end -}}
{{- if $gitSync.existingSecret -}}
{{- if not $gitSync.sshKey -}}
{{- if or (not $gitSync.usernameKey) (not $gitSync.passwordKey) -}}
{{- fail "gitSync.usernameKey and gitSync.passwordKey are both required for HTTPS credentials when gitSync.existingSecret is set" -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if $syncJob.enabled -}}
{{- if not $gitSync.repository -}}
{{- fail "control-plane.factory.gitSync.repository is required when control-plane.factory.syncJob.enabled=true (the Job checks out the factory repository with git-sync before running factoryctl sync)" -}}
{{- end -}}
{{- if not $gitSync.revision -}}
{{- fail "control-plane.factory.gitSync.revision is required when control-plane.factory.syncJob.enabled=true" -}}
{{- end -}}
{{- if not (regexMatch "^sha256:[a-f0-9]{64}$" (toString (($syncJob.image | default dict).digest | default ""))) -}}
{{- if $isProd -}}
{{- fail "control-plane.factory.syncJob.image.digest must be a sha256 digest when environment=production" -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- range $workspace, $repo := ($cpFactory.git.repositories | default dict) -}}
{{- if kindIs "slice" $repo -}}
{{- if eq (len $repo) 0 -}}
{{- fail (printf "control-plane.factory.git.repositories.%s must name at least one owner/repo" $workspace) -}}
{{- end -}}
{{- range $entry := $repo -}}
{{- if not (regexMatch "^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$" (toString $entry)) -}}
{{- fail (printf "control-plane.factory.git.repositories.%s entries must be owner/repo (got %q)" $workspace (toString $entry)) -}}
{{- end -}}
{{- end -}}
{{- else if kindIs "string" $repo -}}
{{- if not (regexMatch "^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$" $repo) -}}
{{- fail (printf "control-plane.factory.git.repositories.%s must be owner/repo (got %q)" $workspace $repo) -}}
{{- end -}}
{{- else -}}
{{- fail (printf "control-plane.factory.git.repositories.%s must be owner/repo or a list of owner/repo" $workspace) -}}
{{- end -}}
{{- end -}}
{{- if eq (toString ($cp.workflowWorker | default false)) "true" -}}
{{- /* A separate worker Deployment automatically disables the API worker; no failure needed. */ -}}
{{- end -}}
{{- $builder := $cp.runtimeBuilder | default dict -}}
{{- $runtimeRegistries := $cp.runtimeRegistries | default dict -}}
{{- include "agentarch.validatePullSecrets" (dict "source" "images.pullSecrets" "list" ($images.pullSecrets | default (list))) -}}
{{- include "agentarch.validatePullSecrets" (dict "source" "control-plane.runtimeRegistries.pullSecrets" "list" ($runtimeRegistries.pullSecrets | default (list))) -}}
{{- $effectiveProvider := include "agentarch.runtimeBuilderProvider" . -}}
{{- $runtimeRegistry := include "agentarch.runtimeImageRegistry" . -}}
{{- $runtimeImagePrefix := include "agentarch.runtimeImagePrefix" . -}}
{{- include "agentarch.validateRegistryHost" (dict "host" $runtimeRegistry "name" "effective runtime image registry") -}}
{{- include "agentarch.validateRepositoryPath" (dict "path" $runtimeImagePrefix "name" "effective runtime image prefix") -}}
{{- $runtimeAllowedCsv := include "agentarch.runtimeAllowedHosts" . -}}
{{- $runtimeAllowed := list -}}
{{- if $runtimeAllowedCsv -}}
{{- $runtimeAllowed = splitList "," $runtimeAllowedCsv -}}
{{- end -}}
{{- range $entry := $runtimeAllowed -}}
{{- include "agentarch.validateRegistryEntry" (dict "entry" $entry "source" "control-plane.runtimeRegistries.allowedHosts / control-plane.factory.allowedImageRegistries entry") -}}
{{- end -}}
{{- $builderHarness := $builder.harnessBase | default "" -}}
{{- $factoryHarness := $cpFactory.runtimeHarnessBase | default "" -}}
{{- if and $builderHarness $factoryHarness (ne $builderHarness $factoryHarness) -}}
{{- fail "control-plane.runtimeBuilder.harnessBase and control-plane.factory.runtimeHarnessBase are both set and differ; configure one shared harness base" -}}
{{- end -}}
{{- $effectiveHarness := trim (toString ($builderHarness | default $factoryHarness)) -}}
{{- if $effectiveHarness -}}
{{- include "agentarch.validateHarnessBase" (dict "value" $effectiveHarness "name" "control-plane.runtimeBuilder harness base") -}}
{{- end -}}
{{- if and $builder.enabled (eq $effectiveProvider "none") -}}
{{- fail "control-plane.runtimeBuilder.enabled=true requires provider=github; set enabled=false or provider=github" -}}
{{- end -}}
{{- if $builder.enabled -}}
{{- $platformRepo := toString ($builder.platformRepository | default "agentarchdev/agentarch") -}}
{{- if not (regexMatch "^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$" $platformRepo) -}}
{{- fail "control-plane.runtimeBuilder.platformRepository must be owner/repo when runtimeBuilder.enabled=true" -}}
{{- end -}}
{{- $configRepo := toString ($builder.configRepository | default "agentarchdev/agentarch-config") -}}
{{- if not (regexMatch "^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$" $configRepo) -}}
{{- fail "control-plane.runtimeBuilder.configRepository must be owner/repo when runtimeBuilder.enabled=true" -}}
{{- end -}}
{{- range $repo := ($builder.configRepositories | default (list)) -}}
{{- if not (regexMatch "^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$" (toString $repo)) -}}
{{- fail (printf "control-plane.runtimeBuilder.configRepositories entries must be owner/repo (got %q)" (toString $repo)) -}}
{{- end -}}
{{- end -}}
{{- if not $builder.workflowRef -}}
{{- fail "control-plane.runtimeBuilder.workflowRef is required when runtimeBuilder.enabled=true" -}}
{{- end -}}
{{- if not $builder.workflowFile -}}
{{- fail "control-plane.runtimeBuilder.workflowFile is required when runtimeBuilder.enabled=true" -}}
{{- end -}}
{{- $appSecret := toString ($builder.appSecret | default "agentarch-builder") -}}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$" $appSecret) -}}
{{- fail "control-plane.runtimeBuilder.appSecret must be a Kubernetes Secret name when runtimeBuilder.enabled=true" -}}
{{- end -}}
{{- if lt (int ($builder.concurrency | default 1)) 1 -}}
{{- fail "control-plane.runtimeBuilder.concurrency must be at least 1" -}}
{{- end -}}
{{- if not $effectiveHarness -}}
{{- fail "control-plane.runtimeBuilder.enabled=true requires a live harness base: set control-plane.factory.runtimeHarnessBase (or control-plane.runtimeBuilder.harnessBase) to the digest in runtimes/harness-base.yaml" -}}
{{- end -}}
{{- $imageRepo := printf "%s/%s/runtime" $runtimeRegistry $runtimeImagePrefix -}}
{{- $registryAllowed := include "agentarch.runtimeRegistryAllowed" (dict "registry" $runtimeRegistry "repository" $imageRepo "allowed" $runtimeAllowed) -}}
{{- if ne $registryAllowed "true" -}}
{{- fail (printf "control-plane.runtimeBuilder.registry %q must be included in control-plane.runtimeRegistries.allowedHosts (or legacy control-plane.factory.allowedImageRegistries) when runtimeBuilder.enabled=true" $runtimeRegistry) -}}
{{- end -}}
{{- $workerEnabled := ($cp.worker | default dict).enabled | default false -}}
{{- $workflowWorker := true -}}
{{- if hasKey $cp "workflowWorker" -}}
{{- $workflowWorker = $cp.workflowWorker -}}
{{- end -}}
{{- if and (not $workerEnabled) (not $workflowWorker) -}}
{{- fail "control-plane.runtimeBuilder.enabled=true requires a workflow worker: enable control-plane.worker.enabled or set control-plane.workflowWorker=true" -}}
{{- end -}}
{{- end -}}
{{- end -}}
