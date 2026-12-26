{{/*
Resolve the revision id for this render.

`revisionId` ({gatewayId}-r{n}) is the disposable instance dimension: every
per-instance K8s resource NAME and the `gateway-instance` selector key off it so
two simultaneous revisions of one gateway never collide. Legacy renders that
pass only `gatewayId` (e.g. `shared-a`) get revisionId == gatewayId, so their
resource names are unchanged. Tenant identity (KSA, secrets, GATEWAY_ID) stays
gateway-scoped on `.Values.gatewayId` — see serviceAccountName / GATEWAY_ID.
*/}}
{{- define "octogee-gateway.revisionId" -}}
{{- $gateway := required "gatewayId is required (the fleet controller must pass --set gatewayId=<id>)" .Values.gatewayId -}}
{{- .Values.revisionId | default $gateway -}}
{{- end }}

{{/*
Resolve the control-plane namespace hosting platform services (octogee-api,
llm-broker, mattermost, gitea, gateway-router, mattermost-callback-router,
glm-controller). Defaults to .Release.Namespace when unset.
*/}}
{{- define "octogee-gateway.controlPlaneNamespace" -}}
{{- .Values.controlPlaneNamespace | default .Release.Namespace -}}
{{- end }}

{{/*
Common labels for the gateway pod's resources.

`gateway-instance` is the per-revision instance identity that selects this
revision's per-instance Services. The shared public gateway-router forwards
`/g/<id>/*` traffic to the gateway-scoped Service, whose selector the fleet controller points
at the serving revision.
*/}}
{{- define "octogee-gateway.labels" -}}
helm.sh/chart: {{ .Chart.Name }}-{{ .Chart.Version }}
app.kubernetes.io/name: octogee-gateway
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
gateway-instance: {{ include "octogee-gateway.revisionId" . }}
{{- end }}

{{/*
Resolve the Kubernetes ServiceAccount for this gateway pod.

Gateways must never fall back to the shared platform KSA (`octogee-gateway`)
just because a manual Helm render or legacy release value omitted the fleet controller's
serviceAccountName override. The API broker binds tenant identity from this KSA
name, so derive the locked per-gateway KSA whenever the requested name is empty
or still the legacy shared value.
*/}}
{{- define "octogee-gateway.generatedServiceAccountName" -}}
octogee-gw-{{ required "gatewayId is required (the fleet controller must pass --set gatewayId=<id>)" .Values.gatewayId }}
{{- end }}

{{- define "octogee-gateway.serviceAccountName" -}}
{{- $requested := .Values.serviceAccountName | default "" -}}
{{- if or (eq $requested "") (eq $requested "octogee-gateway") -}}
{{- include "octogee-gateway.generatedServiceAccountName" . -}}
{{- else -}}
{{- required "serviceAccountName is required" $requested -}}
{{- end -}}
{{- end }}

{{/*
Resolve the product/security class for this gateway.

New desired state passes `.Values.gatewayClass`. Missing class defaults to the
shared gateway; retired user operator values are rejected by the schema.
*/}}
{{- define "octogee-gateway.gatewayClass" -}}
{{- if .Values.gatewayClass -}}
{{- .Values.gatewayClass -}}
{{- else -}}
shared
{{- end -}}
{{- end }}

{{- define "octogee-gateway.dualReadGatewayClass" -}}
{{- $class := include "octogee-gateway.gatewayClass" . -}}
{{- ternary "isolated" $class (eq $class "builder") -}}
{{- end }}

{{- define "octogee-gateway.dualReadImageProfile" -}}
{{- $profile := include "octogee-gateway.imageProfile" . -}}
{{- ternary "isolated" $profile (eq $profile "builder") -}}
{{- end }}

{{/*
Resolve the installed image/tooling profile. Shared uses the standard image;
owner-bound isolated gateways use the isolated image.
*/}}
{{- define "octogee-gateway.imageProfile" -}}
{{- if .Values.imageProfile -}}
{{- .Values.imageProfile -}}
{{- else if .Values.profile -}}
{{- .Values.profile -}}
{{- else if eq (include "octogee-gateway.dualReadGatewayClass" .) "isolated" -}}
isolated
{{- else -}}
standard
{{- end -}}
{{- end }}

{{/*
Validate required values up front so a typo in the fleet controller's --set call
fails at helm render rather than producing a half-rendered Deployment.

The `$_ :=` discards the return value so the helper emits no text.
Without that, `required` returns the value it just validated, and
the literal gatewayId got concatenated onto the top of every doc
that called this helper — producing `blueapiVersion: apps/v1` on
the first line of the rendered Deployment and the famous helm
`apiVersion not set` validation error that broke add-gateway
end-to-end on first real exercise.
*/}}
{{- define "octogee-gateway.requireIdentity" -}}
{{- $_ := required "gatewayId is required (the fleet controller must pass --set gatewayId=<id>)" .Values.gatewayId -}}
{{- end }}

{{/*
Resolve the effective sizing tier for this gateway instance.

Precedence:
  1. `.Values.sizingTier` if set (the fleet controller passed it explicitly).
  2. `.Values.classDefaults[<gatewayClass>]` if declared.
  3. `.Values.profileDefaults[<imageProfile>]` for legacy values.
  4. `.Values.profileDefaults.standard` as the last-resort default.

The result is a string — one of the declared sizing tiers. The schema rejects any
other value before this helper runs, so callers can trust the lookup
into `.Values.tiers` will succeed.
*/}}
{{- define "octogee-gateway.effectiveTier" -}}
{{- if .Values.sizingTier -}}
{{- .Values.sizingTier -}}
{{- else if and .Values.classDefaults (index .Values.classDefaults (include "octogee-gateway.dualReadGatewayClass" .)) -}}
{{- index .Values.classDefaults (include "octogee-gateway.dualReadGatewayClass" .) -}}
{{- else if and .Values.profileDefaults (index .Values.profileDefaults (include "octogee-gateway.dualReadImageProfile" .)) -}}
{{- index .Values.profileDefaults (include "octogee-gateway.dualReadImageProfile" .) -}}
{{- else -}}
{{- .Values.profileDefaults.standard -}}
{{- end -}}
{{- end }}

{{/*
Return the resolved tier preset dict — has `.resources` (requests/limits)
and `.nodejs` (uvThreadpoolSize, maxOldSpaceSizeMb). Fails loud if the
tier isn't declared in `.Values.tiers`.
*/}}
{{- define "octogee-gateway.tierPreset" -}}
{{- $tier := include "octogee-gateway.effectiveTier" . -}}
{{- $preset := index .Values.tiers $tier -}}
{{- if not $preset -}}
{{- fail (printf "no preset defined for sizingTier=%q (add it under .Values.tiers in values.yaml)" $tier) -}}
{{- end -}}
{{- $preset | toYaml -}}
{{- end }}

{{- define "octogee-gateway.imageLabel" -}}
{{- $imageTag := .Values.image.tag | default .Values.imageTag -}}
{{- $imageReference := index (splitList "@" $imageTag) 0 -}}
{{- $shortSha := regexFind "^[a-f0-9]{7}" $imageReference -}}
{{- if $shortSha -}}
{{- $shortSha -}}
{{- else if and (le (len $imageTag) 63) (regexMatch "^[A-Za-z0-9]([A-Za-z0-9_.-]*[A-Za-z0-9])?$" $imageTag) -}}
{{- $imageTag -}}
{{- else -}}
{{- printf "sha256-%s" (trunc 56 (sha256sum $imageTag)) -}}
{{- end -}}
{{- end -}}

{{- define "octogee-gateway.computerDesktop" -}}
{{- $class := include "octogee-gateway.dualReadGatewayClass" . -}}
{{- $tier := include "octogee-gateway.effectiveTier" . -}}
{{- $desktop := .Values.computerDesktop | default "auto" -}}
{{- if eq $desktop "auto" -}}
{{- if and (eq $class "isolated") (eq (.Values.runtimeKind | default "cluster") "gce-vm") -}}x11{{- else -}}none{{- end -}}
{{- else if has $desktop (list "none" "x11" "omarchy") -}}
{{- $desktop -}}
{{- else -}}{{- fail "computerDesktop must be auto, none, x11, or omarchy" -}}{{- end -}}
{{- end -}}

{{- define "octogee-gateway.goMemoryLimitEnv" -}}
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

{{/*
Opt-in OpenShell support for Shared Barn gateways.
Returns "true" only when .Values.openshell.shared.enabled is explicitly true.
*/}}
{{- define "octogee-gateway.openshellSharedEnabled" -}}
{{- if eq (dig "shared" "enabled" false (.Values.openshell | default dict)) true -}}true{{- end -}}
{{- end -}}

{{- define "octogee-gateway.openshellPolicyConfigMapName" -}}
octogee-gateway-{{ include "octogee-gateway.revisionId" . }}-openshell-policy
{{- end -}}

{{- define "octogee-gateway.openshellSharedPolicyPath" -}}
{{- $raw := dig "shared" "policyPath" "" (.Values.openshell | default dict) | toString | trim -}}
{{- if $raw -}}{{ $raw }}{{- else -}}/etc/octogee/openshell/policy.yaml{{- end -}}
{{- end -}}

{{- define "octogee-gateway.assertOpenShellToken" -}}
{{- $val := toString (.value | default "") | trim -}}
{{- $label := .label -}}
{{- if or (eq $val "") (regexMatch `[\x00-\x1f\x7f\s]` $val) -}}
{{- fail (printf "openshell.shared: %s must be a non-empty single-line token without whitespace" $label) -}}
{{- end -}}
{{- if hasPrefix "-" $val -}}
{{- fail (printf "openshell.shared: %s must not start with '-'" $label) -}}
{{- end -}}
{{- end -}}

{{- define "octogee-gateway.assertOpenShellPolicyPath" -}}
{{- $val := toString (.value | default "") | trim -}}
{{- $label := .label -}}
{{- if or (eq $val "") (not (hasPrefix "/" $val)) (contains "//" $val) (regexMatch `[\x00-\x1f\x7f\s]` $val) -}}
{{- fail (printf "openshell.shared: %s must be a non-empty single-line absolute path without whitespace (got %q)" $label $val) -}}
{{- end -}}
{{- if or (eq $val "/") (hasSuffix "/" $val) -}}
{{- fail (printf "openshell.shared: %s must reference a file path (got %q)" $label $val) -}}
{{- end -}}
{{- range $seg := splitList "/" $val -}}
{{- if eq $seg ".." -}}
{{- fail (printf "openshell.shared: %s must not contain parent directory traversal (got %q)" $label $val) -}}
{{- end -}}
{{- if hasPrefix "." $seg -}}
{{- fail (printf "openshell.shared: %s must not contain hidden segment %q (got %q)" $label $seg $val) -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- define "octogee-gateway.assertOpenShellManagedRemoteDir" -}}
{{- $val := toString (.value | default "") | trim -}}
{{- $label := .label -}}
{{- if or (eq $val "") (not (hasPrefix "/" $val)) (contains "//" $val) (regexMatch `[\x00-\x1f\x7f\s]` $val) -}}
{{- fail (printf "openshell.shared: %s must be a single-line absolute path (got %q)" $label $val) -}}
{{- end -}}
{{- if not (regexMatch `^/(?:sandbox|agent)(?:/|$)` $val) -}}
{{- fail (printf "openshell.shared: %s must stay under /sandbox or /agent (got %q)" $label $val) -}}
{{- end -}}
{{- range $seg := splitList "/" $val -}}
{{- if or (eq $seg "..") (eq $seg ".git") -}}
{{- fail (printf "openshell.shared: %s must not contain %q (got %q)" $label $seg $val) -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
Validate an IPv4 CIDR (a.b.c.d/p) or bare IPv4 address (when allowBareIp is true).
Always rejects overlap with link-local / metadata 169.254.0.0/16 and /0 prefixes.
When forbidPrivate is true, also rejects RFC1918 (10/8, 172.16/12, 192.168/16),
CGNAT (100.64/10), loopback (127/8), and unspecified (0/8).
*/}}
{{- define "octogee-gateway.assertOpenShellIpv4" -}}
{{- $raw := toString (.value | default "") | trim -}}
{{- $label := .label -}}
{{- $allowBare := .allowBareIp | default false -}}
{{- $forbidPrivate := .forbidPrivate | default false -}}
{{- $parts := splitList "/" $raw -}}
{{- $ip := index $parts 0 -}}
{{- $prefix := 32 -}}
{{- if eq (len $parts) 2 -}}
{{- $pStr := index $parts 1 -}}
{{- if not (regexMatch `^(?:[1-9]|[12][0-9]|3[0-2])$` $pStr) -}}
{{- fail (printf "openshell.shared: %s must be a valid IPv4 CIDR with prefix 1..32 (got %q)" $label $raw) -}}
{{- end -}}
{{- $prefix = atoi $pStr -}}
{{- else if or (ne (len $parts) 1) (not $allowBare) -}}
{{- fail (printf "openshell.shared: %s must be a valid IPv4 CIDR (got %q)" $label $raw) -}}
{{- end -}}
{{- if not (regexMatch `^(?:0|[1-9][0-9]{0,2})\.(?:0|[1-9][0-9]{0,2})\.(?:0|[1-9][0-9]{0,2})\.(?:0|[1-9][0-9]{0,2})$` $ip) -}}
{{- fail (printf "openshell.shared: %s must be a valid IPv4 address/CIDR without leading zeros (got %q)" $label $raw) -}}
{{- end -}}
{{- $octets := splitList "." $ip -}}
{{- $a := atoi (index $octets 0) -}}
{{- $b := atoi (index $octets 1) -}}
{{- $c := atoi (index $octets 2) -}}
{{- $d := atoi (index $octets 3) -}}
{{- if or (gt $a 255) (gt $b 255) (gt $c 255) (gt $d 255) -}}
{{- fail (printf "openshell.shared: %s contains out-of-range IPv4 octet (got %q)" $label $raw) -}}
{{- end -}}
{{- $pow2 := list 1 2 4 8 16 32 64 128 256 512 1024 2048 4096 8192 16384 32768 65536 -}}
{{- $v1 := add (mul $a 256) $b -}}
{{- $forbidden := list (dict "a" 169 "b" 254 "p" 16 "reason" "link-local/metadata range 169.254.0.0/16") -}}
{{- if $forbidPrivate -}}
{{- $forbidden = concat $forbidden (list
  (dict "a" 10 "b" 0 "p" 8 "reason" "RFC1918 range 10.0.0.0/8")
  (dict "a" 172 "b" 16 "p" 12 "reason" "RFC1918 range 172.16.0.0/12")
  (dict "a" 192 "b" 168 "p" 16 "reason" "RFC1918 range 192.168.0.0/16")
  (dict "a" 100 "b" 64 "p" 10 "reason" "CGNAT range 100.64.0.0/10")
  (dict "a" 127 "b" 0 "p" 8 "reason" "loopback range 127.0.0.0/8")
  (dict "a" 0 "b" 0 "p" 8 "reason" "unspecified range 0.0.0.0/8")
) -}}
{{- end -}}
{{- range $rule := $forbidden -}}
{{- $minP := min $prefix $rule.p -}}
{{- $divisor := index $pow2 (sub 16 $minP) -}}
{{- $v2 := add (mul $rule.a 256) $rule.b -}}
{{- if eq (div $v1 $divisor) (div $v2 $divisor) -}}
{{- fail (printf "openshell.shared: %s %q must not overlap %s" $label $raw $rule.reason) -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
Validate a public IPv6 address or CIDR (when allowCidr is true).
Permits ONLY canonical hex IPv6 addresses/CIDRs strictly within Global Unicast
2000::/3 (first hextet 2000..3fff and prefix 3..128), while also denying
6to4 (2002::/16, which embeds arbitrary IPv4) and RFC 3849 documentation
(2001:db8::/32). Automatically rejects broad supernets (8000::/1, fe00::/8, ::/0),
loopback (::1), link-local (fe80::/10), ULA (fc00::/7), multicast (ff00::/8),
IPv4-compatible (::169.254.169.254), IPv4-mapped (::ffff:169.254.169.254),
and NAT64 (64:ff9b::/96, 64:ff9b:1::/48).
*/}}
{{- define "octogee-gateway.assertOpenShellPublicIpv6" -}}
{{- $raw := toString (.value | default "") | trim -}}
{{- $label := .label -}}
{{- $allowCidr := .allowCidr | default false -}}
{{- $lower := lower $raw -}}
{{- $parts := splitList "/" $lower -}}
{{- $addr := index $parts 0 -}}
{{- if eq (len $parts) 2 -}}
{{- if not $allowCidr -}}
{{- fail (printf "openshell.shared: %s %q must be an IPv6 address, not a CIDR" $label $raw) -}}
{{- end -}}
{{- $pStr := index $parts 1 -}}
{{- if not (regexMatch `^(?:[3-9]|[1-9][0-9]|1[01][0-9]|12[0-8])$` $pStr) -}}
{{- fail (printf "openshell.shared: IPv6 %s %q must have prefix length 3..128 (cannot broaden outside 2000::/3)" $label $raw) -}}
{{- end -}}
{{- else if ne (len $parts) 1 -}}
{{- fail (printf "openshell.shared: invalid IPv6 %s %q" $label $raw) -}}
{{- end -}}
{{- if or (eq $addr "") (not (regexMatch `^[0-9a-f:]+$` $addr)) (hasPrefix ":" $addr) (contains ":::" $addr) -}}
{{- fail (printf "openshell.shared: forbidden or invalid IPv6 %s %q (only Global Unicast 2000::/3 is permitted)" $label $raw) -}}
{{- end -}}
{{- if and (hasSuffix ":" $addr) (not (hasSuffix "::" $addr)) -}}
{{- fail (printf "openshell.shared: invalid IPv6 %s %q" $label $raw) -}}
{{- end -}}
{{- $halves := splitList "::" $addr -}}
{{- if gt (len $halves) 2 -}}
{{- fail (printf "openshell.shared: invalid IPv6 %s %q (multiple '::' compressions)" $label $raw) -}}
{{- end -}}
{{- $leftHextets := splitList ":" (index $halves 0) -}}
{{- $rightHextets := list -}}
{{- if eq (len $halves) 2 -}}
{{- if ne (index $halves 1) "" -}}
{{- $rightHextets = splitList ":" (index $halves 1) -}}
{{- end -}}
{{- if gt (add (len $leftHextets) (len $rightHextets)) 7 -}}
{{- fail (printf "openshell.shared: invalid IPv6 %s %q (too many hextets)" $label $raw) -}}
{{- end -}}
{{- else if ne (len $leftHextets) 8 -}}
{{- fail (printf "openshell.shared: invalid IPv6 %s %q (expected 8 hextets)" $label $raw) -}}
{{- end -}}
{{- range $h := concat $leftHextets $rightHextets -}}
{{- if not (regexMatch `^[0-9a-f]{1,4}$` $h) -}}
{{- fail (printf "openshell.shared: invalid IPv6 hextet %q in %s %q" $h $label $raw) -}}
{{- end -}}
{{- end -}}
{{- $first := index $leftHextets 0 -}}
{{- if not (regexMatch `^[23][0-9a-f]{3}$` $first) -}}
{{- fail (printf "openshell.shared: forbidden IPv6 %s %q (only Global Unicast 2000::/3 is permitted)" $label $raw) -}}
{{- end -}}
{{- if eq $first "2002" -}}
{{- fail (printf "openshell.shared: forbidden IPv6 %s %q (6to4 2002::/16 is denied)" $label $raw) -}}
{{- end -}}
{{- if and (eq $first "2001") (ge (len $leftHextets) 2) (regexMatch `^0?db8$` (index $leftHextets 1)) -}}
{{- fail (printf "openshell.shared: forbidden IPv6 %s %q (documentation range 2001:db8::/32 is denied)" $label $raw) -}}
{{- end -}}
{{- end -}}

{{/*
Validate a public OpenShell policy egress target (hostname, IP, or CIDR when allowCidr=true).
Rejects metadata hosts, localhost, wildcards, any IPv6 outside Global Unicast 2000::/3
(plus 6to4/documentation), ambiguous numeric literals, and any IPv4 overlapping
169.254.0.0/16, RFC1918, CGNAT, or loopback.
*/}}
{{- define "octogee-gateway.assertOpenShellPublicTarget" -}}
{{- $raw := toString (.value | default "") | trim -}}
{{- $label := .label -}}
{{- $allowCidr := .allowCidr | default false -}}
{{- if or (eq $raw "") (regexMatch `[\x00-\x1f\x7f\s]` $raw) -}}
{{- fail (printf "openshell.shared: invalid %s %q" $label $raw) -}}
{{- end -}}
{{- if or (contains "*" $raw) (contains "[" $raw) (contains "]" $raw) (contains "%" $raw) -}}
{{- fail (printf "openshell.shared: invalid %s %q (wildcards, brackets, and zone ids are forbidden)" $label $raw) -}}
{{- end -}}
{{- $lower := trimSuffix "." (lower $raw) -}}
{{- if or (eq $lower "") (eq $lower "localhost") (hasSuffix ".localhost" $lower) (eq $lower "metadata") (eq $lower "metadata.goog") (eq $lower "metadata.google.internal") (hasSuffix ".metadata.goog" $lower) (hasSuffix ".metadata.google.internal" $lower) -}}
{{- fail (printf "openshell.shared: forbidden %s %q (metadata and loopback hosts must remain denied)" $label $raw) -}}
{{- end -}}
{{- if contains ":" $raw -}}
{{- include "octogee-gateway.assertOpenShellPublicIpv6" (dict "value" $raw "label" $label "allowCidr" $allowCidr) -}}
{{- else if contains "/" $lower -}}
{{- if not $allowCidr -}}
{{- fail (printf "openshell.shared: %s %q must be a host, not a CIDR" $label $raw) -}}
{{- end -}}
{{- include "octogee-gateway.assertOpenShellIpv4" (dict "value" $lower "label" $label "allowBareIp" false "forbidPrivate" true) -}}
{{- else if regexMatch `^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$` $lower -}}
{{- include "octogee-gateway.assertOpenShellIpv4" (dict "value" $lower "label" $label "allowBareIp" true "forbidPrivate" true) -}}
{{- else -}}
{{- if $allowCidr -}}
{{- fail (printf "openshell.shared: %s %q must be a valid IP address or CIDR" $label $raw) -}}
{{- end -}}
{{- if gt (len $lower) 253 -}}
{{- fail (printf "openshell.shared: %s %q exceeds DNS name length" $label $raw) -}}
{{- end -}}
{{- $labels := splitList "." $lower -}}
{{- range $lbl := $labels -}}
{{- if or (not (regexMatch `^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$` $lbl)) (regexMatch `^0x[0-9a-f]+$` $lbl) -}}
{{- fail (printf "openshell.shared: invalid %s %q" $label $raw) -}}
{{- end -}}
{{- end -}}
{{- if regexMatch `^[0-9]+$` (last $labels) -}}
{{- fail (printf "openshell.shared: invalid %s %q (ambiguous numeric host literal)" $label $raw) -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
Validate all openshell.shared settings when openshell.shared.enabled is true.
Fails helm template cleanly on misconfiguration or non-shared gateway classes.
*/}}
{{- define "octogee-gateway.validateOpenShellShared" -}}
{{- if include "octogee-gateway.openshellSharedEnabled" . -}}
{{- $class := include "octogee-gateway.dualReadGatewayClass" . -}}
{{- if ne $class "shared" -}}
{{- fail (printf "openshell.shared.enabled=true is allowed on shared gateways only (got gatewayClass=%q)" (include "octogee-gateway.gatewayClass" .)) -}}
{{- end -}}
{{- if eq .Values.networkPolicy.enabled false -}}
{{- fail "openshell.shared requires networkPolicy.enabled" -}}
{{- end -}}
{{- $os := .Values.openshell.shared | default dict -}}
{{- include "octogee-gateway.assertOpenShellToken" (dict "value" $os.gatewayEndpoint "label" "gatewayEndpoint") -}}
{{- include "octogee-gateway.assertOpenShellToken" (dict "value" $os.image "label" "image") -}}
{{- $policyPath := include "octogee-gateway.openshellSharedPolicyPath" . -}}
{{- include "octogee-gateway.assertOpenShellPolicyPath" (dict "value" $policyPath "label" "policyPath") -}}
{{- if and $os.mountClientTLS (or (ne $os.gateway "openshell") (not (hasPrefix "https://" $os.gatewayEndpoint))) -}}
{{- fail "openshell.shared.mountClientTLS requires gateway openshell and an HTTPS endpoint" -}}
{{- end -}}
{{- if $os.command -}}
{{- include "octogee-gateway.assertOpenShellToken" (dict "value" $os.command "label" "command") -}}
{{- end -}}
{{- if $os.gateway -}}
{{- include "octogee-gateway.assertOpenShellToken" (dict "value" $os.gateway "label" "gateway") -}}
{{- end -}}
{{- $allowlist := $os.imageAllowlist | default (list) -}}
{{- if gt (len $allowlist) 0 -}}
{{- $trimmedAllowlist := list -}}
{{- range $img := $allowlist -}}
{{- include "octogee-gateway.assertOpenShellToken" (dict "value" $img "label" "imageAllowlist entry") -}}
{{- $trimmedAllowlist = append $trimmedAllowlist (toString $img | trim) -}}
{{- end -}}
{{- if not (has (toString $os.image | trim) $trimmedAllowlist) -}}
{{- fail (printf "openshell.shared: image %q is not present in imageAllowlist" (toString $os.image | trim)) -}}
{{- end -}}
{{- range $agentId, $agentImg := ($os.agentImages | default dict) -}}
{{- include "octogee-gateway.assertOpenShellToken" (dict "value" $agentImg "label" (printf "agentImages.%s" $agentId)) -}}
{{- if not (has (toString $agentImg | trim) $trimmedAllowlist) -}}
{{- fail (printf "openshell.shared: agentImages.%s %q is not present in imageAllowlist" $agentId (toString $agentImg | trim)) -}}
{{- end -}}
{{- end -}}
{{- else -}}
{{- range $agentId, $agentImg := ($os.agentImages | default dict) -}}
{{- include "octogee-gateway.assertOpenShellToken" (dict "value" $agentImg "label" (printf "agentImages.%s" $agentId)) -}}
{{- end -}}
{{- end -}}
{{- if and (not (kindIs "invalid" $os.timeoutSeconds)) (ne (toString $os.timeoutSeconds | trim) "") -}}
{{- $tStr := toString $os.timeoutSeconds | trim -}}
{{- if not (regexMatch `^[1-9][0-9]*$` $tStr) -}}
{{- fail (printf "openshell.shared: timeoutSeconds must be a positive integer (got %q)" $tStr) -}}
{{- end -}}
{{- $tVal := atoi $tStr -}}
{{- if or (lt $tVal 1) (gt $tVal 2147000) -}}
{{- fail (printf "openshell.shared: timeoutSeconds must be between 1 and 2147000 (got %d)" $tVal) -}}
{{- end -}}
{{- end -}}
{{- if $os.remoteWorkspaceDir -}}
{{- include "octogee-gateway.assertOpenShellManagedRemoteDir" (dict "value" $os.remoteWorkspaceDir "label" "remoteWorkspaceDir") -}}
{{- end -}}
{{- if $os.remoteAgentWorkspaceDir -}}
{{- include "octogee-gateway.assertOpenShellManagedRemoteDir" (dict "value" $os.remoteAgentWorkspaceDir "label" "remoteAgentWorkspaceDir") -}}
{{- end -}}
{{- $np := $os.networkPolicy | default dict -}}
{{- $portRaw := dig "port" 8080 $np -}}
{{- $portStr := toString $portRaw | trim -}}
{{- if not (regexMatch `^[1-9][0-9]*$` $portStr) -}}
{{- fail (printf "openshell.shared: networkPolicy.port must be an integer between 1 and 65535 (got %q)" $portStr) -}}
{{- end -}}
{{- $port := atoi $portStr -}}
{{- if or (lt $port 1) (gt $port 65535) -}}
{{- fail (printf "openshell.shared: networkPolicy.port must be between 1 and 65535 (got %d)" $port) -}}
{{- end -}}
{{- $egressCidrs := $np.egressCidrs | default (list) -}}
{{- $nsSelector := $np.egressNamespaceSelector | default dict -}}
{{- $podSelector := $np.egressPodSelector | default dict -}}
{{- if and (eq (len $egressCidrs) 0) (eq (len $nsSelector) 0) -}}
{{- fail "openshell.shared: networkPolicy requires at least one of egressCidrs or egressNamespaceSelector" -}}
{{- end -}}
{{- if and (gt (len $podSelector) 0) (eq (len $nsSelector) 0) -}}
{{- fail "openshell.shared: networkPolicy.egressPodSelector requires networkPolicy.egressNamespaceSelector" -}}
{{- end -}}
{{- range $cidr := $egressCidrs -}}
{{- include "octogee-gateway.assertOpenShellIpv4" (dict "value" $cidr "label" "networkPolicy.egressCidrs" "allowBareIp" false "forbidPrivate" false) -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
Render the 4-layer Shared Barn OpenShell policy YAML stored in the read-only ConfigMap.
*/}}
{{- define "octogee-gateway.openshellSharedPolicyYaml" -}}
{{- $os := .Values.openshell.shared | default dict -}}
{{- $policyCfg := $os.policy | default dict -}}
{{- $defaultRo := list "/usr" "/lib" "/lib64" "/proc" "/dev/urandom" "/etc" "/opt" -}}
{{- $roPaths := $policyCfg.readOnlyPaths | default $defaultRo -}}
{{- $forbiddenOverlapRo := list "/var/run/secrets" "/var/run/docker.sock" "/run/secrets" "/run/octogee-desktop-control" "/run/octogee-desktop-vnc" "/run/user" "/srv/octogee/tokens" -}}
{{- $forbiddenExactOrChildRo := list "/etc/octogee-registry-credentials" -}}
{{- range $p := $roPaths -}}
{{- $s := toString $p -}}
{{- if or (ne (trim $s) $s) (not (hasPrefix "/" $s)) (contains "//" $s) (regexMatch `[\x00-\x1f\x7f#]` $s) -}}
{{- fail (printf "openshell.shared: invalid policy.readOnlyPaths entry %q" $s) -}}
{{- end -}}
{{- $norm := trimSuffix "/" $s -}}
{{- if eq $norm "" -}}
{{- fail "openshell.shared: policy.readOnlyPaths must not expose '/'" -}}
{{- end -}}
{{- range $seg := splitList "/" $norm -}}
{{- if or (eq $seg "..") (eq $seg ".git") (eq $seg ".ssh") (eq $seg "tokens") -}}
{{- fail (printf "openshell.shared: forbidden policy.readOnlyPaths entry %q" $s) -}}
{{- end -}}
{{- end -}}
{{- range $f := $forbiddenOverlapRo -}}
{{- if or (eq $norm $f) (hasPrefix (printf "%s/" $f) $norm) (hasPrefix (printf "%s/" $norm) $f) -}}
{{- fail (printf "openshell.shared: policy.readOnlyPaths %q overlaps restricted host path %q" $s $f) -}}
{{- end -}}
{{- end -}}
{{- range $f := $forbiddenExactOrChildRo -}}
{{- if or (eq $norm $f) (hasPrefix (printf "%s/" $f) $norm) -}}
{{- fail (printf "openshell.shared: policy.readOnlyPaths %q must not expose restricted host secret path %q" $s $f) -}}
{{- end -}}
{{- end -}}
{{- end -}}
# Octogee Cloud Shared Barn OpenShell 4-layer policy (managed by Helm)
version: 1

filesystem_policy:
  include_workdir: true
  read_only:
{{- range $p := $roPaths }}
    - {{ $p | toString | quote }}
{{- end }}
  read_write:
    - "/sandbox"
    - "/tmp"
    - "/dev/null"

landlock:
  compatibility: hard_requirement

process:
  run_as_user: sandbox
  run_as_group: sandbox
{{- $netPolicies := $policyCfg.networkPolicies | default (list) -}}
{{- if gt (len $netPolicies) 0 }}

network_policies:
{{- $seenKeys := dict -}}
{{- $allowedProtocols := list "rest" "graphql" "http" "https" -}}
{{- $allowedAccess := list "read-only" "read-write" "full" -}}
{{- $allowedMethods := list "GET" "HEAD" "OPTIONS" "POST" "PUT" "PATCH" "DELETE" -}}
{{- range $np := $netPolicies }}
{{- $key := toString ($np.key | default "") | trim -}}
{{- if not (regexMatch `^[a-z0-9_]+$` $key) -}}
{{- fail (printf "openshell.shared: invalid policy.networkPolicies key %q" $key) -}}
{{- end -}}
{{- if hasKey $seenKeys $key -}}
{{- fail (printf "openshell.shared: duplicate policy.networkPolicies key %q" $key) -}}
{{- end -}}
{{- $_ := set $seenKeys $key true -}}
{{- $name := toString ($np.name | default $key) | trim -}}
{{- if or (eq $name "") (regexMatch `[\x00-\x1f\x7f]` $name) -}}
{{- fail (printf "openshell.shared: invalid policy.networkPolicies.%s.name" $key) -}}
{{- end -}}
{{- include "octogee-gateway.assertOpenShellPublicTarget" (dict "value" $np.host "label" (printf "policy.networkPolicies.%s.host" $key) "allowCidr" false) -}}
{{- $pStr := toString ($np.port | default "") | trim -}}
{{- if not (regexMatch `^[1-9][0-9]*$` $pStr) -}}
{{- fail (printf "openshell.shared: invalid policy.networkPolicies.%s.port %q" $key $pStr) -}}
{{- end -}}
{{- $pVal := atoi $pStr -}}
{{- if or (lt $pVal 1) (gt $pVal 65535) -}}
{{- fail (printf "openshell.shared: policy.networkPolicies.%s.port must be 1..65535 (got %d)" $key $pVal) -}}
{{- end -}}
{{- $protocol := toString ($np.protocol | default "rest") | trim -}}
{{- if not (has $protocol $allowedProtocols) -}}
{{- fail (printf "openshell.shared: unsupported policy.networkPolicies.%s.protocol %q" $key $protocol) -}}
{{- end -}}
{{- $binaries := $np.binaries | default (list) -}}
{{- if eq (len $binaries) 0 -}}
{{- fail (printf "openshell.shared: policy.networkPolicies.%s.binaries must declare at least one binary path" $key) -}}
{{- end -}}
{{- range $bin := $binaries -}}
{{- $bStr := toString $bin -}}
{{- if or (not (hasPrefix "/" $bStr)) (regexMatch `[\x00-\x1f\x7f\s\[\]\{\},#"']` $bStr) (has ".." (splitList "/" $bStr)) -}}
{{- fail (printf "openshell.shared: invalid binary path %q in policy.networkPolicies.%s" $bStr $key) -}}
{{- end -}}
{{- end }}
  {{ $key }}:
    name: {{ $name | quote }}
    endpoints:
      - host: {{ $np.host | toString | trim }}
        port: {{ $pVal }}
        protocol: {{ $protocol }}
        enforcement: enforce
{{- $allowedIps := $np.allowedIps | default (list) -}}
{{- if gt (len $allowedIps) 0 }}
        allowed_ips:
{{- range $ip := $allowedIps }}
{{- include "octogee-gateway.assertOpenShellPublicTarget" (dict "value" $ip "label" (printf "policy.networkPolicies.%s.allowedIps" $key) "allowCidr" true) }}
          - {{ $ip | toString | trim | quote }}
{{- end }}
{{- end }}
{{- $rules := $np.rules | default (list) -}}
{{- if gt (len $rules) 0 }}
        rules:
{{- range $rule := $rules }}
{{- $method := upper (toString ($rule.method | default "") | trim) -}}
{{- $rPath := toString ($rule.path | default "") -}}
{{- if or (not (has $method $allowedMethods)) (not (hasPrefix "/" $rPath)) (regexMatch `[\x00-\x1f\x7f"'\s]` $rPath) -}}
{{- fail (printf "openshell.shared: invalid HTTP rule in policy.networkPolicies.%s (method=%q path=%q)" $key $rule.method $rule.path) -}}
{{- end }}
          - allow: { method: {{ $method }}, path: {{ $rPath | quote }} }
{{- end }}
{{- else }}
{{- $access := toString ($np.access | default "read-only") | trim -}}
{{- if not (has $access $allowedAccess) -}}
{{- fail (printf "openshell.shared: unsupported policy.networkPolicies.%s.access %q" $key $access) -}}
{{- end }}
        access: {{ $access }}
{{- end }}
    binaries:
{{- range $bin := $binaries }}
      - path: {{ $bin | toString | quote }}
{{- end }}
{{- end }}
{{- end }}
{{- end -}}
