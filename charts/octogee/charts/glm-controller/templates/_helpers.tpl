{{- define "glm-controller.replicas" -}}
{{- if or (kindIs "invalid" .Values.replicaCount) (eq (toString .Values.replicaCount) "") -}}
2
{{- else -}}
{{- int .Values.replicaCount -}}
{{- end -}}
{{- end -}}
