{{/*
Native Kubernetes sidecar (initContainer with restartPolicy: Always) running
Cloud SQL Auth Proxy v2 on loopback so each workload pod owns its own proxy
lifecycle and IAM DB Auth tokens without routing through a shared proxy SPOF.
*/}}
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
