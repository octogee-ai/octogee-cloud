#!/usr/bin/env bash
# Terraform expect_failures cannot match a lifecycle prevent_destroy error.
# Replay the retired mock state and require that exact plan failure.
set -euo pipefail
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
cp ./*.tf .terraform.lock.hcl "$work/"
cp -R fixtures worker "$work/"
src_data=$(cd "${TF_DATA_DIR:-$PWD/.terraform}" && pwd -P)
unset TF_DATA_DIR
for phase in marker complete; do
  sed '/^run "retain_additional_after_source_removal"/,$d' upgrade.tftest.hcl > "$work/revert.tftest.hcl"
  if [[ $phase == marker ]]; then
    # Simulate interruption after persisting only the retirement decision.
    sed '/^run "retire_keep_disks" {/a\
  plan_options { target = [terraform_data.retirement] }
' "$work/revert.tftest.hcl" | sed '/^run "retire_keep_disks"/,$ {
    /^  assert {/,/^  }/d
  }' > "$work/partial"
    mv "$work/partial" "$work/revert.tftest.hcl"
  fi
  sed -n '/^run "activate_recovered_original"/,/^}/p' upgrade.tftest.hcl |
    sed 's/"activate_recovered_original"/"reactivate"/; s/command[[:space:]]*=[[:space:]]*apply/command = plan/' >> "$work/revert.tftest.hcl"
  terraform -chdir="$work" init -backend=false -input=false -plugin-dir="$src_data/providers" >/dev/null
  if terraform -chdir="$work" test -no-color > "$work/log" 2>&1; then
    echo "Reactivation unexpectedly succeeded" >&2
    exit 1
  fi
  if ! grep -Fq 'terraform_data.retirement[0]' "$work/log" ||
     ! grep -Fq 'Instance cannot be destroyed' "$work/log" ||
     ! grep -Fq 'run "reactivate"... fail' "$work/log" ||
     [[ $(grep -c '^Error:' "$work/log") != 1 ]]; then
    cat "$work/log" >&2
    exit 1
  fi
done
