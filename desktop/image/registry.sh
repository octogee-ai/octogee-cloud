# shellcheck shell=bash
DESKTOP_DEFAULT_REGISTRY="ghcr.io/octogee-ai/octogee-cloud"
DESKTOP_REGISTRY_CREDENTIALS_FILE="/etc/octogee-registry-credentials"

desktop_registry() {
  local registry="${OCTOGEE_DESKTOP_REGISTRY:-$DESKTOP_DEFAULT_REGISTRY}"
  if [[ ! "$registry" =~ ^[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:[0-9]+)?(/[a-z0-9]+([._-][a-z0-9]+)*)+$ ]]; then
    echo "invalid OCTOGEE_DESKTOP_REGISTRY '$registry': expected host[:port]/repository in lower case, without a scheme" >&2
    return 2
  fi
  printf '%s\n' "$registry"
}

desktop_google_registry_host() {
  [[ "$1" =~ ^([a-z0-9-]+-docker\.pkg\.dev|([a-z]+\.)?gcr\.io)$ ]]
}

desktop_registry_secret() {
  local registry="$1" secret="${OCTOGEE_DESKTOP_REGISTRY_SECRET:-}"
  [[ -n "$secret" ]] || return 0
  if [[ ! "$secret" =~ ^projects/[a-z0-9-]+/secrets/[A-Za-z0-9_-]+/versions/([1-9][0-9]*|latest)$ ]]; then
    echo "invalid OCTOGEE_DESKTOP_REGISTRY_SECRET '$secret': expected projects/<project>/secrets/<secret>/versions/<version>" >&2
    return 2
  fi
  if desktop_google_registry_host "${registry%%/*}"; then
    echo "OCTOGEE_DESKTOP_REGISTRY_SECRET is for a registry outside Google; ${registry%%/*} uses the VM's Google identity" >&2
    return 2
  fi
  printf '%s\n' "$secret"
}

desktop_registry_credentials() {
  local host="${1%%/*}" secret="${2:-}"
  if [[ -n "$secret" ]]; then
    printf '%s secret-ref %s\n' "$host" "$secret"
  elif desktop_google_registry_host "$host"; then
    printf '%s google-identity\n' "$host"
  else
    printf '%s anonymous\n' "$host"
  fi
}

desktop_docker_config() {
  local host="${1%%/*}" secret="${2:-}"
  if [[ -n "$secret" ]] || desktop_google_registry_host "$host"; then
    printf '{"credHelpers": {"%s": "octogee"}}\n' "$host"
  else
    printf '{}\n'
  fi
}

desktop_registry_image() {
  local name="$1" label="$2" image="$3" registry="$4"
  if [[ ! "$image" =~ ^(.+)/${name}@sha256:[a-f0-9]{64}$ ]]; then
    echo "$label image $image is not an immutable digest-pinned image (<registry>/${name}@sha256:<digest>)" >&2
    return 2
  fi
  if [[ "${BASH_REMATCH[1]}" != "$registry" ]]; then
    echo "$label image $image is not in the configured registry $registry (OCTOGEE_DESKTOP_REGISTRY)" >&2
    return 2
  fi
}
