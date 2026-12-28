#!/usr/bin/env bash
# Removal of an installation, shared by eks-install.sh and gke-install.sh. The caller defines STATE, k, the array REMOVABLE,
# DISK_DRIVER, DISK_PATTERN for the handles of its own disks, and find_resource KIND, which prints the name of an existing resource,
# prints nothing for an absent one, and fails when it cannot tell.

# Print the disks of the cluster's volumes: "own" for those that the disk driver made and Kubernetes would delete with their claim,
# "kept" for every other, such as a volume with policy Retain or an operator's existing disk.
list_volumes() {
  local listed name policy driver maker handle kind
  listed="$(k get pv -o jsonpath='{range .items[*]}{.metadata.name}{"|"}{.spec.persistentVolumeReclaimPolicy}{"|"}{.spec.csi.driver}{"|"}{.metadata.annotations.pv\.kubernetes\.io/provisioned-by}{"|"}{.spec.csi.volumeHandle}{"\n"}{end}')"
  while IFS='|' read -r name policy driver maker handle; do
    kind=kept
    if [[ "$policy" == Delete && "$driver" == "$DISK_DRIVER" && "$maker" == "$DISK_DRIVER" && "$handle" =~ $DISK_PATTERN ]]; then kind=own; fi
    if [[ -n "$name" && "$kind" == "$1" ]]; then printf '%s\n' "${handle:-$name}"; fi
  done <<<"$listed"
}

# Disks outlive the cluster, so their names are kept in the local state.
record_volumes() {
  list_volumes own >> "$STATE/disks"
  list_volumes kept >> "$STATE/kept-volumes"
}

recorded_disks() {
  [[ -s "$STATE/disks" ]] || return 0
  comm -23 <(grep -E "$DISK_PATTERN" "$STATE/disks" | sort -u) <(sort -u "$STATE/kept-volumes" 2>/dev/null)
}

report_kept_volumes() {
  local handle found kept=""
  [[ -s "$STATE/kept-volumes" ]] || return 0
  for handle in $(sort -u "$STATE/kept-volumes"); do
    if [[ "$handle" =~ $DISK_PATTERN ]] && found="$(look_up "$handle" 2>/dev/null)" && [[ -z "$found" ]]; then continue; fi
    kept+="  $handle"$'\n'
  done
  [[ -z "$kept" ]] || printf '\nKept these volumes, which are marked to be kept or were not made by this installation. They can still cost money:\n%s' "$kept"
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

namespace_exists() {
  local found
  found="$(look_up namespace)" \
    || die "the cluster does not answer, so its volumes cannot be listed. If it will not recover, delete the cluster yourself, run down again, then check for leftover disks"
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
      report_kept_volumes
      trap - EXIT
      rm -rf "$STATE"
      return
    fi
    sleep 10
  done
  exit 1
}
