#!/usr/bin/env bash
# Removal of an installation, shared by eks-install.sh and gke-install.sh. The caller defines STATE, the array REMOVABLE,
# and find_resource KIND, which prints the name of an existing resource, prints nothing for an absent one, and fails when it cannot tell.

# The disks of the cluster's persistent volumes outlive the cluster, so their names are kept in the local state.
recorded_disks() {
  [[ ! -s "$STATE/disks" ]] || sort -u "$STATE/disks"
}

# gcloud lists what it can and only warns about a zone that does not answer, so an empty list with that warning proves nothing.
look_up() {
  local found errors status=0
  errors="$(mktemp)"
  found="$(find_resource "$1" 2>"$errors")" || status=$?
  if [[ -z "$found" ]] && grep -E 'did not (respond|succeed)' "$errors" >/dev/null; then status=1; fi
  [[ "$status" -eq 0 ]] || cat "$errors" >&2
  rm -f "$errors"
  [[ "$found" == None ]] || printf '%s' "$found"
  return "$status"
}

resource_exists() {
  local found
  found="$(look_up "$1")" || exit 1
  [[ -n "$found" ]]
}

resources_left() {
  local kind found
  for kind in "${REMOVABLE[@]}" $(recorded_disks); do
    if ! found="$(look_up "$kind" 2>/dev/null)"; then
      printf '  %s: could not be checked\n' "$kind"
    elif [[ -n "$found" ]]; then
      printf '  %s: %s\n' "$kind" "$found"
    fi
  done
}

report_stopped_removal() {
  local left
  left="$(resources_left)"
  printf '\nThe removal stopped before everything was confirmed gone. Left:\n%s\n' "${left:-  nothing that a new check finds}" >&2
  printf 'The credentials in %s are kept. Fix the cause and run down again: that is safe, and it skips what is gone.\n' "$STATE" >&2
}

# Deleted resources can stay visible for a short time.
remove_local_state() {
  local attempt
  for ((attempt = 0; attempt < 6; attempt++)); do
    if [[ -z "$(resources_left)" ]]; then
      trap - EXIT
      rm -rf "$STATE"
      return
    fi
    sleep 10
  done
  exit 1
}
