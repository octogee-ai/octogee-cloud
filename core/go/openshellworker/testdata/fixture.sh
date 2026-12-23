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
    [ -n "$workspace" ]
    printf '%s\n' "$workspace"
    ;;
  "workspace member list --workspace inventory-sentinel -o json")
    echo '{"members":[],"next_page_token":""}'
    ;;
  "workspace member list --workspace ocw-"*" -o json")
    [ -n "$workspace" ]
    printf '{"members":[%s],"next_page_token":""}\n' "$member"
    ;;
  "workspace member add --workspace ocw-"*" --subject octo-session-"*" --role user")
    [ -n "$workspace" ] && [ -z "$member" ] || exit 1
    printf '{"subject":"%s","role":"user"}\n' "$7" > fixture-member
    ;;
  "workspace member remove --workspace ocw-"*" --subject octo-session-"*)
    [ "$member" = "{\"subject\":\"$7\",\"role\":\"user\"}" ]
    : > fixture-member
    ;;
  "--workspace ocw-"*" sandbox list -o json")
    [ -n "$workspace" ]
    echo '{"sandboxes":[],"next_page_token":""}'
    ;;
  "workspace delete ocw-"*)
    [ -n "$workspace" ] && [ -z "$member" ] || exit 1
    [ "$#" = 3 ] || exit 1
    case "$workspace" in
      "{\"name\":\"$3\","*) : > fixture-workspace ;;
      *) exit 1 ;;
    esac
    ;;
  *) exit 1 ;;
esac
