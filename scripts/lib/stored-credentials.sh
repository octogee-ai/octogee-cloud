#!/usr/bin/env bash

# Print nothing for a credential that does not exist, and fail for one that could not be read.
secret_manager_stored_value() {
  local name="$1" project="$2" errors status=0
  errors="$(mktemp)"
  gcloud secrets versions access latest --secret="$name" --project="$project" 2>"$errors" || status=$?
  if [[ "$status" -ne 0 ]] && grep -q NOT_FOUND "$errors"; then
    status=0
  elif [[ "$status" -ne 0 ]]; then
    printf 'Could not read Secret Manager secret %s/%s: %s\n' "$project" "$name" "$(<"$errors")" >&2
  fi
  rm -f "$errors"
  return "$status"
}

kubernetes_stored_value() {
  local name="$1" key="$2" encoded
  encoded="$(kubectl get secret "$name" -n "$K8S_NAMESPACE" --context "$K8S_CONTEXT" \
    --ignore-not-found -o jsonpath="{.data.$key}")" \
    || { printf 'Could not read Kubernetes secret %s/%s\n' "$K8S_NAMESPACE" "$name" >&2; return 1; }
  [[ -z "$encoded" ]] || printf '%s' "$encoded" | base64 -d
}
