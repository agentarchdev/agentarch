{{/*
Shared pieces for the control-plane API and worker Deployments.
*/}}

{{- define "agentarch.controlPlaneEnv" -}}
- name: PORT
  value: {{ ((index .Values "control-plane").containerPort | default 8080) | quote }}
- name: DATABASE_URL
  valueFrom:
    secretKeyRef:
      name: {{ include "agentarch.secretName" . | quote }}
      key: databaseUrl
- name: LITELLM_MASTER_KEY
  valueFrom:
    secretKeyRef:
      name: {{ include "agentarch.secretName" . | quote }}
      key: litellmMasterKey
- name: INTERNAL_SERVICE_TOKEN
  valueFrom:
    secretKeyRef:
      name: {{ include "agentarch.secretName" . | quote }}
      key: internalToken
      optional: true
- name: GITHUB_WEBHOOK_SECRET
  valueFrom:
    secretKeyRef:
      name: {{ include "agentarch.secretName" . | quote }}
      key: githubWebhookSecret
      optional: true
- name: GITHUB_PULL_WEBHOOK_SECRET
  valueFrom:
    secretKeyRef:
      name: {{ include "agentarch.secretName" . | quote }}
      key: githubPullWebhookSecret
      optional: true
- name: INTAKE_SIGNAL_SECRET
  valueFrom:
    secretKeyRef:
      name: {{ include "agentarch.secretName" . | quote }}
      key: intakeSignalSecret
      optional: true
- name: TEMPORAL_API_KEY
  valueFrom:
    secretKeyRef:
      name: {{ include "agentarch.temporalApiKeySecretName" . | quote }}
      key: {{ .Values.temporal.apiKey.key | default "temporalApiKey" | quote }}
      optional: true
{{- if eq (.Values.environment | default "") "production" }}
- name: AGENTARCH_CLAIMS_PRIVATE_KEY_FILE
  value: /etc/agentarch/claims/claims-private-key.pem
{{- else }}
- name: AGENTARCH_CLAIMS_PRIVATE_KEY
  valueFrom:
    secretKeyRef:
      name: {{ include "agentarch.secretName" . | quote }}
      key: claimsPrivateKey
      optional: true
{{- end }}
{{- if include "agentarch.isDevAuth" . }}
- name: CONTROL_PLANE_DEV_AUTH_TOKEN
  valueFrom:
    secretKeyRef:
      name: {{ include "agentarch.secretName" . | quote }}
      key: devAuthToken
      optional: true
{{- end }}
{{- if .Values.caBundle.enabled }}
- name: SSL_CERT_FILE
  value: /etc/agentarch/ca/ca-bundle.crt
- name: SSL_CERT_DIR
  value: /etc/agentarch/ca
{{- end }}
{{- end }}

{{- define "agentarch.controlPlaneVolumeMounts" -}}
{{- if .Values.caBundle.enabled }}
- name: ca-bundle
  mountPath: /etc/agentarch/ca
  readOnly: true
{{- end }}
{{- $tls := .Values.temporal.tls | default dict }}
{{- if and $tls.enabled (or (and (not $tls.systemRoots) $tls.caKey) $tls.mtls) }}
- name: temporal-tls
  mountPath: /etc/agentarch/temporal
  readOnly: true
{{- end }}
{{- if eq (.Values.environment | default "") "production" }}
- name: claims-private-key
  mountPath: /etc/agentarch/claims
  readOnly: true
{{- end }}
{{- $sourceDir := include "agentarch.factorySourceDir" . }}
{{- if $sourceDir }}
- name: factory
  mountPath: {{ $sourceDir | quote }}
  readOnly: true
{{- end }}
{{- end }}

{{- define "agentarch.controlPlaneVolumes" -}}
{{- if .Values.caBundle.enabled }}
{{- $ca := .Values.caBundle | default dict }}
- name: ca-bundle
  {{- if $ca.configMap }}
  configMap:
    name: {{ $ca.configMap | quote }}
    items:
      - key: {{ $ca.key | quote }}
        path: ca-bundle.crt
  {{- else }}
  secret:
    secretName: {{ include "agentarch.caSecretName" . | quote }}
    items:
      - key: {{ $ca.key | quote }}
        path: ca-bundle.crt
  {{- end }}
{{- end }}
{{- $tls := .Values.temporal.tls | default dict }}
{{- if and $tls.enabled (or (and (not $tls.systemRoots) $tls.caKey) $tls.mtls) }}
- name: temporal-tls
  secret:
    secretName: {{ include "agentarch.temporalSecretName" . | quote }}
    items:
      {{- if and (not $tls.systemRoots) $tls.caKey }}
      - key: {{ $tls.caKey | quote }}
        path: ca.crt
      {{- end }}
      {{- if $tls.mtls }}
      - key: {{ $tls.certKey | quote }}
        path: tls.crt
      - key: {{ $tls.keyKey | quote }}
        path: tls.key
      {{- end }}
{{- end }}
{{- if eq (.Values.environment | default "") "production" }}
- name: claims-private-key
  secret:
    secretName: {{ include "agentarch.secretName" . | quote }}
    items:
      - key: claimsPrivateKey
        path: claims-private-key.pem
{{- end }}
{{- $sourceDir := include "agentarch.factorySourceDir" . }}
{{- if $sourceDir }}
- name: factory
  emptyDir: {}
{{- end }}
{{- end }}

{{- define "agentarch.factoryUsesGitSource" -}}
{{- $cp := (index .Values "control-plane") | default dict }}
{{- $factory := $cp.factory | default dict }}
{{- $gitSync := $factory.gitSync | default dict }}
{{- $syncJob := $factory.syncJob | default dict }}
{{- if or $gitSync.enabled $syncJob.enabled -}}true{{- end }}
{{- end }}

{{/*
The git-sync sidecar (or one-shot init container in the factory sync Job).
Accepts a dict with root and oneTime (bool). The caller supplies the volume
mounts/volumes for the shared factory directory and the optional credential
Secret.
*/}}
{{- define "agentarch.caTrustEnv" -}}
{{- if .Values.caBundle.enabled }}
- name: SSL_CERT_FILE
  value: /etc/agentarch/ca/ca-bundle.crt
- name: SSL_CERT_DIR
  value: /etc/agentarch/ca
{{- end }}
{{- end }}

{{- define "agentarch.gitSyncEnv" -}}
{{- $cp := (index .Values "control-plane") | default dict }}
{{- $factory := $cp.factory | default dict }}
{{- $gitSync := $factory.gitSync | default dict }}
{{- if .Values.caBundle.enabled }}
- name: SSL_CERT_FILE
  value: /etc/agentarch/ca/ca-bundle.crt
- name: SSL_CERT_DIR
  value: /etc/agentarch/ca
- name: GIT_SSL_CAINFO
  value: /etc/agentarch/ca/ca-bundle.crt
{{- end }}
{{- if $gitSync.existingSecret }}
{{- if $gitSync.sshKey }}
- name: GITSYNC_SSH_KEY_FILE
  value: /etc/git-secret/ssh
{{- if and $gitSync.sshKnownHosts $gitSync.knownHostsKey }}
- name: GITSYNC_SSH_KNOWN_HOSTS_FILE
  value: /etc/git-secret/known_hosts
{{- end }}
{{- else }}
- name: GITSYNC_USERNAME
  valueFrom:
    secretKeyRef:
      name: {{ $gitSync.existingSecret | quote }}
      key: {{ $gitSync.usernameKey | default "username" | quote }}
- name: GITSYNC_PASSWORD_FILE
  value: /etc/git-secret/password
{{- end }}
{{- end }}
{{- end }}

{{/*
SSH transports need a passwd entry for the container UID: OpenSSH fails with
"No user exists for uid 65532" otherwise, and git-sync's --add-user cannot
append to /etc/passwd on a read-only root filesystem. Detect SSH from the
credential setting or the repository URL so HTTPS-only installs stay unchanged.
*/}}
{{- define "agentarch.gitSyncNeedsSSH" -}}
{{- $factory := ((index .Values "control-plane").factory) | default dict }}
{{- $gitSync := $factory.gitSync | default dict }}
{{- $repo := toString ($gitSync.repository | default "") }}
{{- if or $gitSync.sshKey (hasPrefix "git@" $repo) (hasPrefix "ssh://" $repo) -}}true{{- end }}
{{- end }}

{{/*
Writable scratch space for git-sync. The image defaults HOME and os.TempDir to
/tmp and creates a private global gitconfig with os.CreateTemp at startup, so
readOnlyRootFilesystem requires a writable /tmp. --root=/factory overrides the
image's GITSYNC_ROOT=/git, so /git is not used. SSH transports also get a
writable copy of /etc/passwd created by an init container and mounted over the
read-only one so ssh can resolve UID 65532 and --add-user can append if needed.
*/}}
{{- define "agentarch.gitSyncVolumes" -}}
- name: git-sync-tmp
  emptyDir: {}
{{- if include "agentarch.gitSyncNeedsSSH" . }}
- name: git-sync-passwd
  emptyDir: {}
{{- end }}
{{- end }}

{{- define "agentarch.gitSyncMounts" -}}
{{- $cp := (index .Values "control-plane") | default dict }}
{{- $factory := $cp.factory | default dict }}
{{- $gitSync := $factory.gitSync | default dict }}
- name: factory
  mountPath: /factory
- name: git-sync-tmp
  mountPath: /tmp
{{- if include "agentarch.gitSyncNeedsSSH" . }}
- name: git-sync-passwd
  mountPath: /etc/passwd
  subPath: passwd
{{- end }}
{{- if and $gitSync.existingSecret }}
- name: factory-git-secret
  mountPath: /etc/git-secret
  readOnly: true
{{- end }}
{{- if .Values.caBundle.enabled }}
- name: ca-bundle
  mountPath: /etc/agentarch/ca
  readOnly: true
{{- end }}
{{- end }}

{{- define "agentarch.gitSyncPasswdInitContainer" -}}
{{- $cp := (index .Values "control-plane") | default dict }}
{{- $factory := $cp.factory | default dict }}
{{- $gitSync := $factory.gitSync | default dict }}
- name: factory-git-sync-passwd
  image: {{ include "agentarch.gitSyncImage" . | quote }}
  imagePullPolicy: {{ ($gitSync.image | default dict).pullPolicy | default "IfNotPresent" }}
  command:
    - /bin/sh
    - -c
  args:
    - |
      set -eu
      cp /etc/passwd /etc-git-sync-passwd/passwd
      if ! grep -q '^[^:]*:[^:]*:65532:' /etc-git-sync-passwd/passwd; then
        echo 'agentarch-git-sync:x:65532:65532::/tmp:/sbin/nologin' >> /etc-git-sync-passwd/passwd
      fi
  securityContext:
    {{- include "agentarch.containerSecurity" . | nindent 4 }}
  volumeMounts:
    - name: git-sync-passwd
      mountPath: /etc-git-sync-passwd
{{- end }}

{{/*
git-sync v4 publishes the checked-out worktree through the --link symlink
(--dest is only a deprecated alias). With --root=/factory and --link=source the
symlink lives at /factory/source and points to a worktree under
/factory/.worktrees/<hash>, so readers must mount the factory volume at
/factory and read the tree at /factory/source.
*/}}
{{- define "agentarch.gitSyncArgs" -}}
{{- $factory := ((index .Values "control-plane").factory) | default dict }}
{{- $gitSync := $factory.gitSync | default dict }}
- --repo={{ required "control-plane.factory.gitSync.repository is required for git sync" $gitSync.repository }}
- --ref={{ $gitSync.revision | default "HEAD" }}
- --root=/factory
- --link=source
- --period={{ $gitSync.period | default "30s" }}
{{- if include "agentarch.gitSyncNeedsSSH" . }}
- --add-user
{{- end }}
{{- end }}

{{- define "agentarch.gitSyncContainerSecurity" -}}
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
capabilities:
  drop:
    - ALL
{{- end }}

{{- define "agentarch.controlPlanePodSecurity" -}}
runAsNonRoot: true
runAsUser: 65532
runAsGroup: 65532
seccompProfile:
  type: RuntimeDefault
{{- end }}

{{/*
Factory-sync pods mount private git credential Secrets. fsGroup 65532 gives
the mounted files group ownership 65532 so the mode 0440 items are readable by
the non-root git-sync container without making them world-readable.
*/}}
{{- define "agentarch.factorySyncPodSecurity" -}}
{{ include "agentarch.controlPlanePodSecurity" . }}
fsGroup: 65532
{{- end }}

{{- define "agentarch.containerSecurity" -}}
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
capabilities:
  drop:
    - ALL
{{- end }}

{{- define "agentarch.probes" -}}
{{- $probes := (index .Values "control-plane").probes | default dict }}
{{- $readiness := $probes.readiness | default dict }}
{{- $liveness := $probes.liveness | default dict }}
readinessProbe:
  httpGet:
    path: {{ $readiness.path | default "/readyz" }}
    port: http
  initialDelaySeconds: {{ $readiness.initialDelaySeconds | default 5 }}
  periodSeconds: {{ $readiness.periodSeconds | default 10 }}
  timeoutSeconds: {{ $readiness.timeoutSeconds | default 3 }}
  failureThreshold: {{ $readiness.failureThreshold | default 3 }}
livenessProbe:
  httpGet:
    path: {{ $liveness.path | default "/healthz" }}
    port: http
  initialDelaySeconds: {{ $liveness.initialDelaySeconds | default 10 }}
  periodSeconds: {{ $liveness.periodSeconds | default 20 }}
  timeoutSeconds: {{ $liveness.timeoutSeconds | default 3 }}
  failureThreshold: {{ $liveness.failureThreshold | default 3 }}
{{- end }}
