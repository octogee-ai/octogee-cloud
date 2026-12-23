#!/bin/sh
# Single-placement provider fixture. Requires the test-only endpoint, alias
# and an isolated per-test state directory in place of real mTLS material.
set -eu
[ "$1 $2 $3 $4" = "--gateway openshell --gateway-endpoint https://worker.invalid:17670" ]
[ "$HOME" = "/nonexistent" ] && [ -z "${PARENT_SECRET_FIXTURE-}" ] || exit 1
shift 4
cd "${XDG_CONFIG_HOME:?}"
workspace=''
member=''
if [ -s fixture-workspace ]; then read -r workspace < fixture-workspace; fi
if [ -s fixture-member ]; then read -r member < fixture-member; fi

match_workspace() {
  case "$workspace" in
    "{\"name\":\"$1\","*) return 0 ;;
    *) exit 1 ;;
  esac
}

case "$*" in
  "whoami -o json")
    echo '{"subject":"admin","roles":["admin"],"identity_provider":"mtls"}'
    ;;
  "workspace list -o json")
    extra=''
    if [ -n "$workspace" ]; then extra=",$workspace"; fi
    printf '{"workspaces":[{"id":"marker","name":"inventory-sentinel","status":"Active"}%s],"next_page_token":""}\n' "$extra"
    ;;
  "workspace create --name ocw-"*)
    [ -z "$workspace" ]
    [ "$5 $7 $9 ${11} ${13} ${14}" = "--label --label --label --label -o json" ]
    [ "$6" = "owner=$4" ]
    printf '{"name":"%s","id":"opaque-id","status":"Active","labels":{"owner":"%s","gateway":"%s","placement":"%s","epoch":"%s"}}\n' \
      "$4" "$4" "${8#gateway=}" "${10#placement=}" "${12#epoch=}" > fixture-workspace
    read -r workspace < fixture-workspace
    if [ -e replace-on-create ]; then
      printf '%s%s%s\n' "${workspace%%opaque-id*}" replacement-id "${workspace#*opaque-id}" > fixture-workspace
    fi
    printf '%s\n' "$workspace"
    ;;
  "workspace get ocw-"*" -o json")
    match_workspace "$3"
    printf '%s\n' "$workspace"
    ;;
  "workspace member list --workspace inventory-sentinel -o json")
    echo '{"members":[],"next_page_token":""}'
    ;;
  "workspace member list --workspace ocw-"*" -o json")
    match_workspace "$5"
    printf '{"members":[%s],"next_page_token":""}\n' "$member"
    ;;
  "workspace member add --workspace ocw-"*" --subject octo-session-"*" --role user")
    match_workspace "$5"
    [ -z "$member" ]
    printf '{"subject":"%s","role":"user"}\n' "$7" > fixture-member
    ;;
  "workspace member remove --workspace ocw-"*" --subject octo-session-"*)
    match_workspace "$5"
    [ "$member" = "{\"subject\":\"$7\",\"role\":\"user\"}" ]
    : > fixture-member
    ;;
  "--workspace ocw-"*" sandbox list -o json")
    match_workspace "$2"
    echo '{"sandboxes":[],"next_page_token":""}'
    ;;
  "workspace delete ocw-"*)
    match_workspace "$3"
    [ -z "$member" ] && [ "$#" = 3 ] || exit 1
    : > fixture-workspace
    ;;
  *) exit 1 ;;
esac
