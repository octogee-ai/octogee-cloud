{{/* Standalone gateway-edge renders without the sibling controller chart. */}}
{{- define "gateway-edge.goMemoryLimitEnv" -}}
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
