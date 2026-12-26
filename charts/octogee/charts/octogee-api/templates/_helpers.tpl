{{/* Standalone octogee-api lint/render helpers mirroring umbrella/glm-controller shared definitions. */}}
{{- define "octogee.goMemoryLimitEnv" -}}
{{- $limit := dig "limits" "memory" "" (. | default dict) | toString -}}
{{- if $limit -}}
{{- if not (regexMatch "^[0-9]+(Mi|Gi)$" $limit) -}}
{{- fail (printf "GOMEMLIMIT needs a memory limit in Mi or Gi, got %q" $limit) -}}
{{- end -}}
{{- $mib := atoi (trimSuffix "Mi" (trimSuffix "Gi" $limit)) -}}
{{- if hasSuffix "Gi" $limit -}}
{{- $mib = mul $mib 1024 -}}
{{- end -}}
- name: GOMEMLIMIT
  value: {{ printf "%dMiB" (div (mul $mib 9) 10) | quote }}
{{- end -}}
{{- end -}}

{{- define "octogee.blobStoreEnv" -}}
{{- $blobBackend := (.Values.global).blobStoreBackend | default "s3" -}}
{{- $blobStore := (.Values.global).blobStore | default dict -}}
- name: BLOB_STORE_BACKEND
  value: {{ $blobBackend | quote }}
{{- if eq $blobBackend "gcs" }}
- name: BLOB_GCS_BUCKET
  value: {{ required "global.blobStore.gcsBucket is required" $blobStore.gcsBucket | quote }}
{{- end }}
{{- if and (eq $blobBackend "s3") $blobStore.endpoint }}
- name: BLOB_S3_ENDPOINT
  value: {{ $blobStore.endpoint | quote }}
- name: BLOB_S3_PUBLIC_ENDPOINT
  value: {{ $blobStore.publicEndpoint | default $blobStore.endpoint | quote }}
- name: AWS_REGION
  value: {{ $blobStore.region | default "us-east-1" | quote }}
- name: BLOB_S3_BUCKET
  value: {{ required "global.blobStore.bucket is required" $blobStore.bucket | quote }}
- name: BLOB_S3_WORKSPACE_BUCKET
  value: {{ required "global.blobStore.workspaceBucket is required" $blobStore.workspaceBucket | quote }}
{{- $credentialsSecret := required "global.blobStore.credentialsSecretName is required" $blobStore.credentialsSecretName }}
- name: AWS_ACCESS_KEY_ID
  valueFrom:
    secretKeyRef:
      name: {{ $credentialsSecret | quote }}
      key: access-key-id
- name: AWS_SECRET_ACCESS_KEY
  valueFrom:
    secretKeyRef:
      name: {{ $credentialsSecret | quote }}
      key: secret-access-key
{{- end }}
{{- end -}}

{{- define "octogee.platformStateSecretEnv" -}}
- name: {{ .name }}
  valueFrom:
    secretKeyRef:
      name: platform-state-postgres
      key: {{ .key }}
      {{- if .optional }}
      optional: true
      {{- end }}
{{- end -}}

{{- define "octogee.platformDatabaseConnectionEnv" -}}
{{ include "octogee.platformStateSecretEnv" (dict "name" "PLATFORM_DB_HOST" "key" "host") }}
{{ include "octogee.platformStateSecretEnv" (dict "name" "PLATFORM_DB_PORT" "key" "port" "optional" true) }}
{{ include "octogee.platformStateSecretEnv" (dict "name" "PLATFORM_DB_NAME" "key" "database") }}
{{ include "octogee.platformStateSecretEnv" (dict "name" "PLATFORM_DB_SSLMODE" "key" "sslmode") }}
{{ include "octogee.platformStateSecretEnv" (dict "name" "PLATFORM_DB_CA_CERT" "key" "ca-cert" "optional" true) }}
{{ include "octogee.platformStateSecretEnv" (dict "name" "PLATFORM_DB_TLS_SERVER_IDENTITY" "key" "tls-server-identity" "optional" true) }}
{{- end -}}

{{- define "octogee.platformDatabaseRuntimeEnv" -}}
{{ include "octogee.platformDatabaseConnectionEnv" . }}
{{ include "octogee.platformStateSecretEnv" (dict "name" "PLATFORM_DB_USER" "key" "runtime-user") }}
{{ include "octogee.platformStateSecretEnv" (dict "name" "PLATFORM_DB_PASSWORD" "key" "runtime-password") }}
{{- end -}}

{{- define "octogee.platformStateEnv" -}}
- name: PLATFORM_STATE_BACKEND
  value: "postgres"
{{ include "octogee.platformDatabaseRuntimeEnv" . }}
{{- end -}}

{{- define "octogee.runtimeSecretStoreEnv" -}}
{{- $backend := (.Values.global).secretStoreBackend | default "postgres" -}}
- name: SECRET_STORE_BACKEND
  value: {{ $backend | quote }}
{{- if eq $backend "postgres" }}
{{- $rootKeySecret := (.Values.global).secretStoreRootKeySecretName | default (.Values.global).encryptionRootKeySecretName }}
{{- with $rootKeySecret }}
- name: SECRET_STORE_ROOT_KEY
  valueFrom:
    secretKeyRef:
      name: {{ . | quote }}
      key: root-key
- name: SECRET_STORE_PREVIOUS_ROOT_KEY
  valueFrom:
    secretKeyRef:
      name: {{ . | quote }}
      key: previous-root-key
      optional: true
{{- end }}
{{- end }}
{{- end -}}

{{- define "octogee.cloudSqlProxySidecar" -}}
{{- $cfg := . -}}
{{- $image := $cfg.image | default dict -}}
{{- $repo := $image.repository | default "gcr.io/cloud-sql-connectors/cloud-sql-proxy" -}}
{{- $tag := $image.tag | default "2.27.0" -}}
{{- $digest := $image.digest | default "sha256:7d156a5c466e31596afd6c8ed134f19c207a297418392fdad2686524ca4e7a3c" -}}
{{- $port := $cfg.port | default 5432 -}}
{{- $healthPort := $cfg.healthPort | default 9090 -}}
{{- $usePrivateIp := true -}}
{{- if not (kindIs "invalid" $cfg.usePrivateIp) -}}
{{- $usePrivateIp = $cfg.usePrivateIp -}}
{{- end -}}
{{- $autoIamAuthn := true -}}
{{- if not (kindIs "invalid" $cfg.autoIamAuthn) -}}
{{- $autoIamAuthn = $cfg.autoIamAuthn -}}
{{- end -}}
{{- $connectionName := required "cloudSqlProxySidecar.connectionName is required when enabled" $cfg.connectionName -}}
- name: cloud-sql-proxy
  image: "{{ $repo }}:{{ $tag }}@{{ $digest }}"
  restartPolicy: Always
  args:
    - "--structured-logs"
    - "--address=127.0.0.1"
    - "--port={{ $port }}"
    - "--health-check"
    - "--http-address=0.0.0.0"
    - "--http-port={{ $healthPort }}"
    - "--max-sigterm-delay=25s"
    {{- if $usePrivateIp }}
    - "--private-ip"
    {{- end }}
    {{- if $autoIamAuthn }}
    - "--auto-iam-authn"
    {{- end }}
    - {{ $connectionName | quote }}
  ports:
    - name: sql-health
      containerPort: {{ $healthPort }}
  startupProbe:
    httpGet:
      path: /startup
      port: sql-health
    periodSeconds: 5
    failureThreshold: 24
  readinessProbe:
    httpGet:
      path: /readiness
      port: sql-health
    initialDelaySeconds: 2
    periodSeconds: 5
    failureThreshold: 3
  livenessProbe:
    httpGet:
      path: /liveness
      port: sql-health
    initialDelaySeconds: 15
    periodSeconds: 30
    failureThreshold: 3
  securityContext:
    runAsNonRoot: true
    runAsUser: 65532
    runAsGroup: 65532
    allowPrivilegeEscalation: false
    readOnlyRootFilesystem: true
    capabilities:
      drop: [ALL]
  resources:
    {{- if $cfg.resources }}
    {{- toYaml $cfg.resources | nindent 4 }}
    {{- else }}
    requests:
      cpu: 50m
      memory: 128Mi
      ephemeral-storage: 32Mi
    limits:
      cpu: 250m
      memory: 256Mi
      ephemeral-storage: 64Mi
    {{- end }}
{{- end -}}
