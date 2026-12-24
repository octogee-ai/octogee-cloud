#!/usr/bin/env bash
# shellcheck disable=SC2154,SC2329 # sourced by startup.sh

# Keep the create client alive until the daemon answers. Bash defers the
# parent's trap through this foreground operation so the label is visible
# before cleanup. Avoid command substitution around the protected section.
create_owned() {
  # GNU timeout establishes a separate process group. Even clients
  # that reset TERM handlers can finish before shell cleanup runs.
  # Keep the output inode locked through timeout and the Docker client.
  # If this shell dies, the supervisor waits on that inode before listing.
  local kind=container status=0
  if [[ "$1" == network ]]; then kind=network; fi
  : > "$work/creating-$kind" || return 1
  python3 -I -c '
import fcntl, os, sys
fcntl.flock(1, fcntl.LOCK_EX)
os.execvp("timeout", ["timeout", "--kill-after=1", "2", "docker", *sys.argv[1:]])
' "$@" > "$work/created" 2>"$work/create-error" || status=$?
  # Clear only definitive daemon rejections. A disconnected client or a
  # timeout still requires positive reconciliation of the late resource.
  if (( status == 0 )) || {
    (( status == 1 || status == 125 )) && [[ ! -s "$work/created" ]] &&
      grep -Eiq '^(docker: )?Error response from daemon: (No such image: |invalid pool request: Pool overlaps with other one on this address space)' "$work/create-error"
  }; then
    rm -f "$work/creating-$kind" || return 1
  fi
  cat "$work/create-error" >&2
  return "$status"
}

# Attach to this invocation alone. docker logs also includes older starts.
rejected_start() {
  local status=0 output
  output=$(timeout --foreground --kill-after=1 20 docker start --attach "$1" 2>&1) || status=$?
  [[ "$status" == 1 && "$output" == *"$2"* ]]
}

wait_container() {
  timeout --foreground --kill-after=1 20 docker wait "$1"
}

# List by our independent UUID to recover IDs even if a signal interrupted
# creation. Remove only immutable IDs and require a successful empty listing.
# shellcheck disable=SC2329 # Called from EXIT cleanup
remove_owned() {
  local kind=$1 id=$2 ids item
  local -a args=() listing=()
  if [[ "$kind" == container ]]; then args=(--force); listing=(--all); fi
  local until_seconds=$((SECONDS+5))
  while (( SECONDS <= until_seconds )); do
    while IFS= read -r item; do
      [[ -n "$item" ]] || continue
      [[ "$item" =~ ^[a-f0-9]{64}$ ]] || return 1
      timeout --foreground --kill-after=1 2 docker "$kind" rm ${args[@]+"${args[@]}"} "$item" >/dev/null 2>&1 || true
      rm -f "$work/creating-$kind"
    done <<< "$id"
    if ids=$(timeout --foreground --kill-after=1 2 docker "$kind" ls --no-trunc --quiet --filter "label=fixture-owner=$owner" ${listing[@]+"${listing[@]}"}); then
      if [[ -z "$ids" && ! -e "$work/creating-$kind" ]]; then
        # A bare return in an EXIT trap can inherit the failing command's
        # status even though the empty listing was successful.
        return 0
      fi
      id=$ids
    fi
    sleep 0.2
  done
  echo "Could not confirm fixture $kind cleanup" >&2
  return 1
}
# shellcheck disable=SC2329 # Registered by trap
cleanup() {
  local status=$?
  trap '' TERM INT HUP
  local alive=false unconfirmed=false state=0
  if ! remove_owned container "$container_id"; then
    unconfirmed=true
    if (( status == 0 )); then status=1; fi
  fi
  if ! remove_owned network "$network_id"; then
    unconfirmed=true
    if (( status == 0 )); then status=1; fi
  fi
  if [[ -e "$work/starting-db" && ! -e "$work/db/postmaster.pid" ]]; then
    unconfirmed=true
    if (( status == 0 )); then status=1; fi
  fi
  # A checkpoint may outlast the first wait. Preserve the fixture result
  # when either shutdown completed and the server is confirmed stopped.
  if [[ -e "$work/db/postmaster.pid" ]] && ! pg_ctl -D "$work/db" -m fast -t 3 -w stop >/dev/null; then
    pg_ctl -D "$work/db" status >/dev/null || state=$?
    if (( state != 3 )); then
      pg_ctl -D "$work/db" -m immediate -t 1 -w stop >/dev/null || true
      state=0
      pg_ctl -D "$work/db" status >/dev/null || state=$?
      if (( state != 3 )); then
        alive=true
        if (( status == 0 )); then status=1; fi
      fi
    fi
  fi
  if [[ $alive == false && $unconfirmed == false ]] && ! rm -rf -- "$work"; then
    if (( status == 0 )); then status=1; fi
  fi
  exit "$status"
}
