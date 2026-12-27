{{/* Project-local inputs. Keep endpoints, CLI paths and transport outside operator control. */}}
{{- define "openshell-pool.validateIP" -}}
{{- range $n := splitList "." . -}}
  {{- if or (gt (atoi $n) 255) (and (gt (len $n) 1) (hasPrefix "0" $n)) -}}
    {{- fail "invalid private IPv4 address" -}}
  {{- end -}}
{{- end -}}
{{- end -}}

{{- define "openshell-pool.config" -}}
{{- if or (ne .Release.Namespace "octogee-openshell-test") (not (regexMatch "^[a-z][a-z0-9-]{0,24}-test$" (default "" .Values.projectId))) -}}
  {{- fail "requires a TEST project and namespace octogee-openshell-test" -}}
{{- end -}}
{{- if not (semverCompare ">=1.33.0-0" .Capabilities.KubeVersion.Version) -}}
  {{- fail "requires Kubernetes 1.33 or later for native sidecars" -}}
{{- end -}}
{{- range $field := list "databasePrivateIP" "image" "workers" "routeAuth" "clients" "databaseSecret" "serverTLSSecret" "serverCASecret" "clientCASecret" -}}
  {{- if empty (index $.Values $field) -}}{{ fail (printf "missing %s" $field) }}{{- end -}}
{{- end -}}
{{- if not (hasPrefix (printf "us-central1-docker.pkg.dev/%s/" .Values.projectId) .Values.image) -}}
  {{- fail "controller image must belong to the selected TEST project" -}}
{{- end -}}
{{- include "openshell-pool.validateIP" .Values.databasePrivateIP -}}
{{- if ne (len .Values.workers) (len .Values.routeAuth) -}}{{ fail "incomplete route credentials" }}{{- end -}}
{{- $seenIPs := dict .Values.databasePrivateIP true -}}
{{- $realms := dict -}}
{{- $secrets := dict .Values.databaseSecret true .Values.serverTLSSecret true .Values.serverCASecret true .Values.clientCASecret true -}}
{{- if ne (len $secrets) 4 -}}{{ fail "provide dedicated database and TLS Secrets" }}{{- end -}}
{{- $routes := dict -}}
{{- $adminPins := dict -}}
{{- $pins := dict -}}
{{- range $id, $worker := .Values.workers -}}
  {{- $a := required "worker needs a matching routeAuth entry" (index $.Values.routeAuth $id) -}}
  {{- include "openshell-pool.validateIP" $worker.address -}}
  {{- if has $worker.address (list "10.128.0.0" "10.128.0.1" "10.128.15.254" "10.128.15.255") -}}
    {{- fail "reserved worker subnet address" -}}
  {{- end -}}
  {{- if or (hasKey $seenIPs $worker.address) (hasKey $realms $worker.realm) (hasKey $secrets $a.secretName) -}}
    {{- fail "workers require distinct addresses, realms and admin Secrets" -}}
  {{- end -}}
  {{- if or (eq $a.sentinelName "default") (gt (len $a.sentinelName) 19) (regexMatch "^ocw-[a-f0-9]{15}$" $a.sentinelName) -}}
    {{- fail "invalid marker workspace" -}}
  {{- end -}}
  {{- $_ := set $seenIPs $worker.address true -}}
  {{- $_ := set $realms $worker.realm true -}}
  {{- $_ := set $secrets $a.secretName true -}}
  {{- if hasKey $pins $a.adminSHA256 -}}{{ fail "duplicate admin identity" }}{{- end -}}
  {{- $_ := set $pins $a.adminSHA256 true -}}
  {{- $_ := set $adminPins $id $a.adminSHA256 -}}
  {{- $_ := set $routes $id (dict
    "Endpoint" (printf "https://%s:17670" $worker.address)
    "Binary" "/usr/local/bin/openshell" "Gateway" "openshell"
    "ClientTLSDir" (printf "/var/run/openshell/%s" $id)
    "Realm" $worker.realm "AdminSubject" $a.adminSubject "AdminRole" $a.adminRole
    "IdentityProvider" $a.identityProvider "SentinelName" $a.sentinelName "SentinelID" $a.sentinelId) -}}
{{- end -}}
{{- $roles := dict -}}
{{- range $p := .Values.clients -}}
  {{- if or (hasKey $pins $p.sha256) (ne (eq $p.role "worker") (hasKey $p "workerId")) (ne (eq $p.role "reporter") (hasKey $p "tenantId")) -}}
    {{- fail "duplicate client pin or invalid role scope" -}}
  {{- end -}}
  {{- if and (eq $p.role "worker") (not (hasKey $.Values.workers $p.workerId)) -}}{{ fail "unknown worker identity" }}{{- end -}}
  {{- $_ := set $pins $p.sha256 true -}}
  {{- $_ := set $roles $p.role true -}}
{{- end -}}
{{- if not (and (hasKey $roles "controller") (hasKey $roles "verifier")) -}}
  {{- fail "controller and independent verifier pins required" -}}
{{- end -}}
{{- $cfg := dict
  "observeAllocations" (default false .Values.observeAllocations)
  "environment" "test" "projectId" .Values.projectId "listen" "${POD_IP}:9443" "serverCert" "/etc/pool/server/tls.crt"
  "serverKey" "/etc/pool/server/tls.key" "serverCA" "/etc/pool/serving-roots/ca.crt" "clientCA" "/etc/pool/clients/ca.crt"
  "databaseURLFile" "/etc/pool/database/url" "routes" $routes "adminPins" $adminPins "clients" .Values.clients
-}}
{{- with .Values.trustedRuntime -}}
  {{- $workers := 0 -}}
  {{- range $.Values.clients -}}{{- if eq .role "worker" -}}{{- $workers = add1 $workers -}}{{- end -}}{{- end -}}
  {{- if or (not .enabled) (not $.Values.observeAllocations) (ne (len $routes) 1) (not (hasKey $routes .workerId)) (ne $workers 1) -}}
    {{- fail "trusted observation requires one registered worker and allocation tracking" -}}
  {{- end -}}
  {{- if or (eq .ownerClaim .meterClaim) (hasKey $secrets .credentialSecret) (hasSuffix .meterDigest $.Values.image) (hasKey $pins .serverSHA256) -}}
    {{- fail "require dedicated owner and meter volumes, images and credentials" -}}
  {{- end -}}
  {{- $runtime := pick . "workerId" "bootId" "assignment" -}}
  {{- with .assignment -}}
    {{- $tenant := .tenantId -}}
    {{- $reporter := false -}}
    {{- range $.Values.clients -}}
      {{- if and (eq .role "reporter") (eq .tenantId $tenant) -}}{{- $reporter = true -}}{{- end -}}
    {{- end -}}
    {{- if not $reporter -}}{{ fail "require a scoped reporter for the assignment" }}{{- end -}}
  {{- end -}}
  {{- $_ := set $cfg "trustedRuntime" $runtime -}}
{{- end -}}
{{- mustToJson $cfg -}}
{{- end -}}
