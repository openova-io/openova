#!/usr/bin/env bash
# prove.sh <folder> [step...] : shows that a trial can fail. For each step of the recipe it builds
# an image without that step and runs the trial the step is there for. The trial must be red.
# Slow (a build for each step); run it when a step or a trial changes.
set -euo pipefail
HERE=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
[ $# -ge 1 ] || { echo "usage: prove.sh <folder> [step...]" >&2; exit 2; }
OUT=$1; shift
# <step> <its trial>|<the line that must be red>. Another red line proves nothing about the step.
declare -A TRIAL=(
  [cloud-login]='login|sudo leads to root without a password'
  [host-requirements]='login|control groups version 2'
  [keys-only]='password|openeuler enters with the right password'
  [cloud-network]='network|the server does not answer at the address'
  [second-start]='second-start|the server does not come back|other host keys'
  [no-disk-report]='no-disk|nothing is said on the serial line'
  [storage-driver]='storage-driver|hiraid is not in the start-up image'
  [no-firmware-writes]='card-firmware|cxgb4 is in the start-up image'
)
[ $# -gt 0 ] || set -- "${!TRIAL[@]}"
RED=0
for step in "$@"; do
  want=${TRIAL[$step]:?no such step: $step}; trial=${want%%|*}; want=${want#*|}
  SKIP=$step "$HERE/build.sh" "$OUT/without-$step"
  code=0; "$HERE/trial.sh" "$OUT/without-$step/image.qcow2" "$trial" | tee "$OUT/without-$step/trial.txt" || code=$?
  # Exit code 1 with that line is the red trial; anything else is another fault or no trial.
  if [ "$code" = 1 ] && grep -qE "^FAIL $trial: ($want)" "$OUT/without-$step/trial.txt" && grep -q '^TRIALS FAILED' "$OUT/without-$step/trial.txt"; then
    echo "PROVEN without $step the trial $trial is red"
  else
    echo "NOT PROVEN without $step the trial $trial ended with $code and not with: $want"; RED=1
  fi
done
exit $RED
