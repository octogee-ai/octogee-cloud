#!/usr/bin/env bash

probe_gitea_token_consumer() {
  local deployment="$1" pod="$2" probe
  case "$deployment" in
    octogee-api)
      probe=(node --input-type=module -e '
const token = process.env.GITEA_TOKEN;
if (!token) throw new Error("missing GITEA_TOKEN");
const service = process.env.GITEA_URL
  || `http://octogee-gitea-http.${process.env.K8S_NAMESPACE || "octogee"}.svc.cluster.local:3000`;
const api = `${service.replace(/\/$/, "")}/api/v1/`;
const headers = { Authorization: `token ${token}` };
const response = await fetch(new URL("user", api), { headers });
if (!response.ok) throw new Error(`Gitea authentication returned HTTP ${response.status}`);
const body = await response.json();
if (body.login !== "octogee-admin") throw new Error("Gitea authentication did not resolve octogee-admin");
const issues = await fetch(new URL("repos/issues/search?limit=1", api), { headers });
if (!issues.ok) throw new Error(`Gitea issue access returned HTTP ${issues.status}`);
')
      ;;
    glm-controller) probe=(/usr/local/bin/octogee-fleet-controller verify-gitea) ;;
    *) return 1 ;;
  esac
  kubectl exec -n "$K8S_NAMESPACE" --context "$K8S_CONTEXT" "$pod" -c "$deployment" -- "${probe[@]}"
}

validate_gitea_token_consumer() {
  local deployment="$1" pods pod
  if ! pods="$(kubectl get pods -n "$K8S_NAMESPACE" --context "$K8S_CONTEXT" \
    -l "app=$deployment" \
    -o json | python3 -c '
import json
import sys

for pod in json.load(sys.stdin).get("items", []):
    metadata = pod.get("metadata", {})
    status = pod.get("status", {})
    ready = any(
        condition.get("type") == "Ready" and condition.get("status") == "True"
        for condition in status.get("conditions", [])
    )
    if (
        not metadata.get("deletionTimestamp")
        and status.get("phase") == "Running"
        and ready
    ):
        print(metadata["name"])
')"; then
    fail "Could not list Gitea token consumer pods for $deployment"
    return 1
  fi
  if [[ -z "$pods" ]]; then
    fail "Gitea token consumer validation failed: no Ready non-terminating $deployment pod"
    return 1
  fi

  while IFS= read -r pod <&3; do
    [[ -n "$pod" ]] || continue
    if ! probe_gitea_token_consumer "$deployment" "$pod" >/dev/null; then
      fail "Gitea token consumer validation failed: $deployment/$pod"
      return 1
    fi
  done 3<<< "$pods"
}

validate_gitea_token_consumers() {
  validate_gitea_token_consumer octogee-api || return 1
  validate_gitea_token_consumer glm-controller || return 1
}

restart_gitea_token_consumers() {
  local deployment
  info "Restarting and authenticating Gitea token consumers serially: octogee-api and glm-controller"
  for deployment in octogee-api glm-controller; do
    kubectl rollout restart "deployment/$deployment" -n "$K8S_NAMESPACE" --context "$K8S_CONTEXT" >/dev/null \
      || fail "Could not restart Gitea token consumer $deployment"
    kubectl rollout status "deployment/$deployment" -n "$K8S_NAMESPACE" --context "$K8S_CONTEXT" --timeout=180s >/dev/null \
      || fail "Gitea token consumers did not become Ready: $deployment"
    validate_gitea_token_consumer "$deployment"
  done
  ok "Gitea token consumers restarted and authenticated"
}
