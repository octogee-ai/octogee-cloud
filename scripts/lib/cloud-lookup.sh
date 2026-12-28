#!/usr/bin/env bash

# Return 1 when the provider says that the resource does not exist. End the script when the lookup fails otherwise.
resource_exists() {
  local absent='Not ?Found|not found|NOT_FOUND|NoSuchEntity|\(404\)|code=404|does not exist' output
  output="$("$@" 2>&1 >/dev/null)" && return 0
  [[ "$output" =~ $absent ]] && return 1
  printf 'Could not tell whether a resource exists: %s\n' "$output" >&2
  exit 1
}
