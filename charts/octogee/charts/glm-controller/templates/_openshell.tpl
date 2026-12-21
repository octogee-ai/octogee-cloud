{{- define "octogee.openShellCanaryEnv" -}}
{{- with .Values.openShellCanary }}
{{- range $tier, $cfg := . }}
{{- if not (has $tier (list "builder" "shared")) }}
{{- fail "openShellCanary expects builder or shared" }}
{{- end }}
{{- if not (regexMatch "^[a-z0-9][a-z0-9-]*$" ($cfg.gatewayId | default "")) }}
{{- fail "openShellCanary requires one exact gatewayId" }}
{{- end }}
{{- if not (regexMatch "^[a-z0-9][a-z0-9./:_-]*@sha256:[a-f0-9]{64}$" ($cfg.image | default "")) }}
{{- fail "openShellCanary requires a digest-pinned sandbox image" }}
{{- end }}
{{- if eq $tier "builder" }}
{{- if not ((($.Values.global).computer | default dict).enabled) }}
{{- fail "Builder OpenShell requires global.computer.enabled" }}
{{- end }}
{{- if $cfg.qualificationReceiptSha256 }}
{{- if not (regexMatch "^[a-f0-9]{64}$" (toString $cfg.qualificationReceiptSha256)) }}
{{- fail "Builder OpenShell qualificationReceiptSha256 must be a 64-character lowercase hex SHA-256 digest" }}
{{- end }}
{{- end }}
{{- if $cfg.qualifiedDesktopImage }}
{{- if not (regexMatch "^octogee-computer-[a-f0-9]{24}$" (toString $cfg.qualifiedDesktopImage)) }}
{{- fail "Builder OpenShell qualifiedDesktopImage must match octogee-computer-<24hex>" }}
{{- end }}
{{- end }}
- name: OCTOGEE_BUILDER_OPENSHELL_GATEWAYS
  value: {{ $cfg.gatewayId | quote }}
- name: OCTOGEE_BUILDER_OPENSHELL_ENABLED
  value: "true"
- name: OCTOGEE_BUILDER_OPENSHELL_IMAGE
  value: {{ $cfg.image | quote }}
- name: OCTOGEE_BUILDER_OPENSHELL_GATEWAY
  value: "openshell"
- name: OCTOGEE_BUILDER_OPENSHELL_GATEWAY_ENDPOINT
  value: "https://127.0.0.1:17670"
{{- if $cfg.qualificationReceiptSha256 }}
- name: OCTOGEE_BUILDER_OPENSHELL_RECEIPT_SHA256
  value: {{ $cfg.qualificationReceiptSha256 | quote }}
{{- end }}
{{- if $cfg.qualifiedDesktopImage }}
- name: OCTOGEE_BUILDER_OPENSHELL_DESKTOP_IMAGE
  value: {{ $cfg.qualifiedDesktopImage | quote }}
{{- end }}
{{- else }}
{{- if not (regexMatch "^https://[a-z0-9.-]+:[1-9][0-9]{0,4}$" ($cfg.gatewayEndpoint | default "")) }}
{{- fail "Shared OpenShell requires an HTTPS gatewayEndpoint with an explicit port" }}
{{- end }}
{{- $np := required "Shared OpenShell requires networkPolicy" $cfg.networkPolicy }}
{{- if ne (toString $np.port) (last (splitList ":" $cfg.gatewayEndpoint)) }}
{{- fail "Shared OpenShell networkPolicy.port must match gatewayEndpoint" }}
{{- end }}
- name: OCTOGEE_SHARED_OPENSHELL_CANARY_ID
  value: {{ $cfg.gatewayId | quote }}
- name: OCTOGEE_SHARED_OPENSHELL_CANARY_JSON
  value: {{ dict "enabled" true "gateway" "openshell" "mountClientTLS" true "image" $cfg.image "gatewayEndpoint" $cfg.gatewayEndpoint "networkPolicy" $np "remoteWorkspaceDir" "/sandbox/workspace" "remoteAgentWorkspaceDir" "/sandbox/agent" | toJson | quote }}
{{- end }}
{{- end }}
{{- end }}
{{- with (.Values.builderOpenShell | default dict).defaultImage }}
{{- if not ((($.Values.global).computer | default dict).enabled) }}
{{- fail "builderOpenShell.defaultImage requires global.computer.enabled" }}
{{- end }}
{{- if not (regexMatch "^[A-Za-z0-9][A-Za-z0-9._:/-]*@sha256:[a-f0-9]{64}$" .) }}
{{- fail "builderOpenShell.defaultImage requires a digest-pinned sandbox image" }}
{{- end }}
- name: OCTOGEE_BUILDER_OPENSHELL_DEFAULT_IMAGE
  value: {{ . | quote }}
{{- end }}
{{- end -}}

{{- define "octogee.openShellCleanupEnv" -}}
{{- with .Values.openShellCleanup }}
{{- if not (regexMatch "^https://[a-z0-9.-]+:[1-9][0-9]{0,4}$" (.gatewayEndpoint | default "")) }}
{{- fail "openShellCleanup.gatewayEndpoint must be an HTTPS endpoint with an explicit port" }}
{{- end }}
{{- if not (regexMatch "^[a-z0-9](?:[a-z0-9.-]*[a-z0-9])?$" (.clientTlsSecretName | default "")) }}
{{- fail "openShellCleanup.clientTlsSecretName is required" }}
{{- end }}
- name: OCTOGEE_OPENSHELL_CLEANUP_ENABLED
  value: "true"
- name: OCTOGEE_OPENSHELL_CLEANUP_ENDPOINT
  value: {{ .gatewayEndpoint | quote }}
- name: OCTOGEE_OPENSHELL_CLIENT_TLS_DIR
  value: "/var/run/secrets/openshell-cleanup-tls"
{{- with .cliBin }}
- name: OCTOGEE_OPENSHELL_CLI_BIN
  value: {{ . | quote }}
{{- end }}
{{- end }}
{{- end -}}
