#!/usr/bin/env bash
# Source this file from Bash. The public commands are listed in README.md.
_octogee_scripts="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
source "$_octogee_scripts/lib/deployment-target.sh"
source "$_octogee_scripts/lib/shell-env.sh"
source "$_octogee_scripts/lib/github-oauth-redirect.sh"
unset _octogee_scripts

octogee_deployment_command() {
  local command="${1:-}" scripts
  scripts="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
  case "$command" in
    verify-secrets|package-umbrella-chart|setup-cloud-sql|setup-secrets|setup-mattermost|setup-gitea|verify-env|teardown-env|setup-monitoring|setup-monitoring-iap|verify-monitoring) ;;
    reconcile-pvc-snapshot-schedules) scripts="$scripts/ops" ;;
    *) printf 'Unknown deployment command: %s\n' "$command" >&2; return 2 ;;
  esac
  shift
  "$scripts/$command.sh" "$@"
}
