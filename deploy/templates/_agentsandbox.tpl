{{/*
Agent-sandbox controller helpers.

The controller resources are vendored from kubernetes-sigs/agent-sandbox
v1.0.14 into deploy/templates/agent-sandbox.yaml, with the CRD-only
companion dependency in deploy/charts/agent-sandbox/crds/. Keeping the
rendering in the parent chart lets the global images.registry/prefix and
images.pullSecrets settings, plus digest pinning, apply to the controller pod
as they do to every other platform pod.
*/}}

{{- define "agentarch.agentSandboxName" -}}
{{- $as := index .Values "agent-sandbox" | default dict -}}
{{- default "agent-sandbox" $as.nameOverride -}}
{{- end }}

{{- define "agentarch.agentSandboxNamespace" -}}
{{- $as := index .Values "agent-sandbox" | default dict -}}
{{- $namespace := $as.namespace | default dict -}}
{{- default .Release.Namespace $namespace.name -}}
{{- end }}

{{- define "agentarch.agentSandboxServiceName" -}}
{{- $as := index .Values "agent-sandbox" | default dict -}}
{{- $service := $as.service | default dict -}}
{{- default "agent-sandbox-controller" $service.name -}}
{{- end }}

{{- define "agentarch.agentSandboxLabels" -}}
helm.sh/chart: {{ include "agentarch.chart" . | quote }}
app.kubernetes.io/name: {{ include "agentarch.agentSandboxName" . | quote }}
app.kubernetes.io/instance: {{ .Release.Name | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service | quote }}
{{- $as := index .Values "agent-sandbox" | default dict }}
{{- $image := $as.image | default dict }}
{{- if $image.tag }}
app.kubernetes.io/version: {{ $image.tag | quote }}
{{- end }}
{{- end }}

{{- define "agentarch.agentSandboxSelectorLabels" -}}
app.kubernetes.io/name: {{ include "agentarch.agentSandboxName" . | quote }}
app.kubernetes.io/instance: {{ .Release.Name | quote }}
{{- end }}

{{- define "agentarch.agentSandboxImage" -}}
{{- $as := index .Values "agent-sandbox" | default dict }}
{{- $image := $as.image | default dict }}
{{- if $image.digest }}
{{- include "agentarch.image" (dict "root" . "image" (dict "repository" $image.repository "digest" $image.digest)) -}}
{{- else }}
{{- include "agentarch.image" (dict "root" . "image" (dict "repository" $image.repository "tag" (required "agent-sandbox.image.tag or digest is required when agent-sandbox is enabled" $image.tag))) -}}
{{- end }}
{{- end }}

{{- define "agentarch.agentSandboxPullSecrets" -}}
{{- $as := index .Values "agent-sandbox" | default dict }}
{{- $secrets := list }}
{{- range ((.Values.images | default dict).pullSecrets | default list) }}
{{- $secrets = append $secrets . }}
{{- end }}
{{- range ($as.imagePullSecrets | default list) }}
{{- $secrets = append $secrets . }}
{{- end }}
{{- if $secrets }}
{{- range $secret := $secrets }}
{{- if kindIs "map" $secret }}
- name: {{ required "image pull secret entries must be strings or {name: ...}" $secret.name | quote }}
{{- else }}
- name: {{ $secret | quote }}
{{- end }}
{{- end }}
{{- end }}
{{- end }}

{{- define "agentarch.agentSandboxControllerArgs" -}}
{{- $as := index .Values "agent-sandbox" | default dict }}
{{- $controller := $as.controller | default dict }}
{{- if hasKey $controller "leaderElect" }}
- --leader-elect={{ $controller.leaderElect }}
{{- end }}
{{- if hasKey $controller "clusterDomain" }}
- --cluster-domain={{ $controller.clusterDomain }}
{{- end }}
{{- if hasKey $controller "leaderElectionNamespace" }}
- --leader-election-namespace={{ $controller.leaderElectionNamespace }}
{{- end }}
{{- if hasKey $controller "extensions" }}
- --extensions={{ $controller.extensions }}
{{- end }}
{{- if hasKey $controller "enableTracing" }}
- --enable-tracing={{ $controller.enableTracing }}
{{- end }}
{{- if hasKey $controller "enablePprof" }}
- --enable-pprof={{ $controller.enablePprof }}
{{- end }}
{{- if hasKey $controller "enablePprofDebug" }}
- --enable-pprof-debug={{ $controller.enablePprofDebug }}
{{- end }}
{{- if hasKey $controller "enableRESTClientMetrics" }}
- --enable-rest-client-metrics={{ $controller.enableRESTClientMetrics }}
{{- end }}
{{- if hasKey $controller "pprofBlockProfileRate" }}
- --pprof-block-profile-rate={{ $controller.pprofBlockProfileRate }}
{{- end }}
{{- if hasKey $controller "pprofMutexProfileFraction" }}
- --pprof-mutex-profile-fraction={{ $controller.pprofMutexProfileFraction }}
{{- end }}
{{- if hasKey $controller "kubeApiQps" }}
- --kube-api-qps={{ $controller.kubeApiQps }}
{{- end }}
{{- if hasKey $controller "kubeApiBurst" }}
- --kube-api-burst={{ $controller.kubeApiBurst }}
{{- end }}
{{- if hasKey $controller "apiConnections" }}
- --api-connections={{ $controller.apiConnections }}
{{- end }}
{{- if hasKey $controller "separateWatchConnection" }}
- --separate-watch-connection={{ $controller.separateWatchConnection }}
{{- end }}
{{- if hasKey $controller "sandboxConcurrentWorkers" }}
- --sandbox-concurrent-workers={{ $controller.sandboxConcurrentWorkers }}
{{- end }}
{{- if hasKey $controller "cacheLabelSelectors" }}
- --cache-label-selectors={{ $controller.cacheLabelSelectors }}
{{- end }}
{{- if hasKey $controller "disableSandboxEvents" }}
- --disable-sandbox-events={{ $controller.disableSandboxEvents }}
{{- end }}
{{- if hasKey $controller "sandboxWriteBehindWindow" }}
- --sandbox-write-behind-window={{ $controller.sandboxWriteBehindWindow }}
{{- end }}
{{- if hasKey $controller "sandboxClaimConcurrentWorkers" }}
- --sandbox-claim-concurrent-workers={{ $controller.sandboxClaimConcurrentWorkers }}
{{- end }}
{{- if hasKey $controller "sandboxWarmPoolConcurrentWorkers" }}
- --sandbox-warm-pool-concurrent-workers={{ $controller.sandboxWarmPoolConcurrentWorkers }}
{{- end }}
{{- if hasKey $controller "sandboxTemplateConcurrentWorkers" }}
- --sandbox-template-concurrent-workers={{ $controller.sandboxTemplateConcurrentWorkers }}
{{- end }}
{{- if hasKey $controller "sandboxWarmPoolMaxBatchSize" }}
- --sandbox-warm-pool-max-batch-size={{ $controller.sandboxWarmPoolMaxBatchSize }}
{{- end }}
{{- if hasKey $controller "sandboxWarmPoolReplenishDelay" }}
- --sandbox-warm-pool-replenish-delay={{ $controller.sandboxWarmPoolReplenishDelay }}
{{- end }}
{{- if hasKey $controller "sandboxWarmPoolMaxRefillRate" }}
- --sandbox-warm-pool-max-refill-rate={{ $controller.sandboxWarmPoolMaxRefillRate }}
{{- end }}
{{- if hasKey $controller "sandboxClaimWarmCandidateGracePeriod" }}
- --sandbox-claim-warm-candidate-grace-period={{ $controller.sandboxClaimWarmCandidateGracePeriod }}
{{- end }}
{{- if hasKey $controller "sandboxWarmPoolReadinessGracePeriod" }}
- --sandbox-warm-pool-readiness-grace-period={{ $controller.sandboxWarmPoolReadinessGracePeriod }}
{{- end }}
{{- if hasKey $controller "sandboxWarmPoolUnschedulableRecheckInterval" }}
- --sandbox-warm-pool-unschedulable-recheck-interval={{ $controller.sandboxWarmPoolUnschedulableRecheckInterval }}
{{- end }}
{{- if hasKey $controller "enableWarmPoolEviction" }}
- --enable-warm-pool-eviction={{ $controller.enableWarmPoolEviction }}
{{- end }}
{{- if hasKey $controller "disableClaimEvents" }}
- --disable-claim-events={{ $controller.disableClaimEvents }}
{{- end }}
{{- if hasKey $controller "disableClaimObservabilityAnnotations" }}
- --disable-claim-observability-annotations={{ $controller.disableClaimObservabilityAnnotations }}
{{- end }}
{{- range ($controller.extraArgs | default list) }}
- {{ . | quote }}
{{- end }}
{{- end }}
