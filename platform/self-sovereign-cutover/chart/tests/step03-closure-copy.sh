#!/usr/bin/env bash
# step03-closure-copy.sh — cutover step 03 (harbor-prewarm) copies the signed release into the
# Sovereign's registry by `sovereign-ops closure-copy`, in the primary region and in every
# secondary region, and keeps no image copy of its own.
#
# Evidence, each part able to fail:
#   (a) step 03's run.sh calls /ops/sovereign-ops closure-copy once, after the status re-seed and
#       the settled-roll pre-flight, which stay; it has no skopeo copy (offlinemirror_copy,
#       skopeo_fetch, skopeo copy) and no image enumeration of its own;
#   (b) its podSpec runs the ops-binary init container at the values' sovereign-ops image, the
#       copier mounts the same /ops volume, and every closureCopy value reaches the copier's
#       environment value for value (each set to a value of its own here);
#   (c) the secondary-region script runs the same command, its Job runs the same init container
#       and carries the same values, and its ConfigMap has no skopeo copy either;
#   (d) both scripts first check that the sovereign-ops image has closure-copy --list-charts: run
#       with a stub lacking it they exit 1 with one sentence naming the image, before any kubectl,
#       curl or copy; with a stub that has it they go on.
# Before the change step 03 ran the skopeo copy of the enumerated images: (a) fails there.
#
# Usage: bash tests/step03-closure-copy.sh [CHART_DIR]
set -uo pipefail

CHART_DIR="${1:-$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")/.." && pwd)}"
CHART_DIR="$(cd "${CHART_DIR}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "${TMP}"' EXIT
FAILURES=0
fail() { echo "  FAIL — $*"; FAILURES=$((FAILURES + 1)); }
pass() { echo "  ok   — $*"; }

# Every closureCopy value distinct, so a value read from the wrong key shows.
VALS=(
  ORIGIN_REGISTRY_HOST=origin.example.test closureCopy.originHost
  ORIGIN_REGISTRY_SCHEME=http closureCopy.originScheme
  ORIGIN_REGISTRY_CA_B64=b3JpZ2luLWNh closureCopy.originCAB64
  LOCAL_REGISTRY_SCHEME=https-local closureCopy.toScheme
  LOCAL_REGISTRY_CA_B64=bG9jYWwtY2E= closureCopy.toCAB64
  REGISTRY_PATH_RELEASE=acme/release-bom closureCopy.releasePath
  RELEASE_VERSION=9.8.7 closureCopy.version
  RELEASE_CHANNEL=beta-channel closureCopy.channel
  RELEASE_PUBLIC_KEY_B64=cmVsZWFzZS1rZXk= closureCopy.publicKeyB64
)
SETS=(--set sovereign.fqdn=sov.example.test --set secondaryRegions.replicaRegion=region-b
  --set images.sovereignOps.repository=ops.example.test/sovereign-ops --set images.sovereignOps.tag=t-ops)
for ((i = 0; i < ${#VALS[@]}; i += 2)); do SETS+=(--set "${VALS[i + 1]}=${VALS[i]#*=}"); done
helm template ssc "${CHART_DIR}" --namespace catalyst "${SETS[@]}" >"${TMP}/all.yaml" 2>"${TMP}/err" \
  || { echo "helm template failed:"; cat "${TMP}/err"; exit 1; }
cm() { yq -r "select(.kind == \"ConfigMap\" and .metadata.name == \"$1\") | .data[\"$2\"]" "${TMP}/all.yaml"; }
cm cutover-step-03-harbor-prewarm run.sh >"${TMP}/run.sh"
cm cutover-step-03-harbor-prewarm podSpec >"${TMP}/pod.yaml"
cm cutover-secondary-harbor-prewarm-script secondary-harbor-prewarm.sh >"${TMP}/sec.sh"
cm cutover-secondary-harbor-prewarm-script secondary-harbor-prewarm-job.yaml >"${TMP}/sec-job.yaml"
for f in run.sh pod.yaml sec.sh sec-job.yaml; do
  [ "$(wc -l <"${TMP}/${f}")" -gt 5 ] || { echo "  FAIL — the render has no ${f}: nothing to judge"; exit 1; }
done
count() { grep -c -- "$1" "$2"; }
# The image the ops-binary init container must run, as the chart's own image helper renders it.
OPS_IMAGE="ops.example.test/sovereign-ops:t-ops"

echo "[step03-closure-copy] (a) step 03 copies by closure-copy, after the re-seed and the pre-flight it keeps"
n=$(count '/ops/sovereign-ops closure-copy "\$@"' "${TMP}/run.sh")
[ "${n}" = 1 ] && pass "run.sh calls /ops/sovereign-ops closure-copy once" || fail "run.sh calls /ops/sovereign-ops closure-copy ${n} times, want 1"
cc=$(grep -n '/ops/sovereign-ops closure-copy "\$@"' "${TMP}/run.sh" | head -n 1 | cut -d: -f1)
# Besides the image check of (d), the only other call is the pre-flight's read of the candidate's
# chart pins, which copies nothing.
o=$(grep '/ops/sovereign-ops closure-copy' "${TMP}/run.sh" | grep -v 'closure-copy "\$@"' | grep -v 'closure-copy --help ')
[ "$(grep -c . <<<"${o}")" = 1 ] && grep -q -- 'closure-copy --list-charts ' <<<"${o}" \
  && pass "the one other call is --list-charts (the pre-flight's read)" || fail "other closure-copy calls: ${o}"
rs=$(grep -n 're-seeded totalSteps' "${TMP}/run.sh" | head -n 1 | cut -d: -f1)
pf=$(grep -n 'settled-roll-preflight BEGIN' "${TMP}/run.sh" | head -n 1 | cut -d: -f1)
if [ -n "${rs}" ] && [ -n "${pf}" ] && [ -n "${cc}" ] && [ "${rs}" -lt "${cc}" ] && [ "${pf}" -lt "${cc}" ]; then
  pass "the status re-seed (line ${rs}) and the settled-roll pre-flight (line ${pf}) run before the copy (line ${cc})"
else fail "re-seed at '${rs}', pre-flight at '${pf}', copy at '${cc}': both must stay and run before the copy"; fi
for p in 'offlinemirror_copy "' 'skopeo_fetch' 'skopeo copy' 'offlinemirror_skopeo_copy'; do
  n=$(count "${p}" "${TMP}/run.sh")
  [ "${n}" = 0 ] && pass "run.sh has no '${p}'" || fail "run.sh still has ${n} '${p}': step 03 keeps a copy of its own"
done

echo "[step03-closure-copy] (b) the podSpec runs sovereign-ops from the ops-binary init container, with every closureCopy value"
img=$(yq -r '.initContainers[] | select(.name == "ops-binary") | .image' "${TMP}/pod.yaml")
[ "${img}" = "${OPS_IMAGE}" ] && pass "init container ops-binary runs ${img}" || fail "init container ops-binary runs '${img}', want ${OPS_IMAGE}"
iv=$(yq -r '.initContainers[] | select(.name == "ops-binary") | .volumeMounts[] | select(.mountPath == "/ops") | .name' "${TMP}/pod.yaml")
cv=$(yq -r '.containers[0].volumeMounts[] | select(.mountPath == "/ops") | .name' "${TMP}/pod.yaml")
[ -n "${iv}" ] && [ "${iv}" = "${cv}" ] && pass "the init container and the copier share /ops (volume ${iv})" \
  || fail "/ops: init container volume '${iv}', copier volume '${cv}'"
for ((i = 0; i < ${#VALS[@]}; i += 2)); do
  k=${VALS[i]%%=*}; want=${VALS[i]#*=}
  got=$(yq -r ".containers[0].env[] | select(.name == \"${k}\") | .value" "${TMP}/pod.yaml")
  [ "${got}" = "${want}" ] && pass "copier env ${k}=${got} (${VALS[i + 1]})" || fail "copier env ${k}='${got}', want ${want} (${VALS[i + 1]})"
done

echo "[step03-closure-copy] (c) every secondary region copies by the same command and values"
n=$(count '/ops/sovereign-ops closure-copy "\$@"' "${TMP}/sec.sh")
[ "${n}" = 1 ] && pass "the secondary script calls /ops/sovereign-ops closure-copy once" || fail "the secondary script calls it ${n} times, want 1"
for p in 'offlinemirror_copy "' 'skopeo_fetch' 'skopeo copy'; do
  n=$(cm cutover-secondary-harbor-prewarm-script secondary-harbor-prewarm.sh | grep -c -- "${p}")
  m=$(count "${p}" "${TMP}/sec-job.yaml")
  [ "${n}" = 0 ] && [ "${m}" = 0 ] && pass "the secondary ConfigMap has no '${p}'" || fail "the secondary ConfigMap has ${n}+${m} '${p}'"
done
img=$(grep -A1 -- '- name: ops-binary' "${TMP}/sec-job.yaml" | sed -n 's/^ *image: *//p' | tr -d '"')
[ "${img}" = "${OPS_IMAGE}" ] && pass "the secondary Job's ops-binary runs ${img}" || fail "the secondary Job's ops-binary runs '${img}', want ${OPS_IMAGE}"
for ((i = 0; i < ${#VALS[@]}; i += 2)); do
  k=${VALS[i]%%=*}; want=${VALS[i]#*=}
  case "${k}" in RELEASE_VERSION | RELEASE_PUBLIC_KEY_B64) continue ;; esac # handed over by step 03, below
  got=$(grep -A1 -- "- name: ${k}\$" "${TMP}/sec-job.yaml" | sed -n 's/^ *value: *//p' | tr -d '"' | head -n 1)
  [ "${got}" = "${want}" ] && pass "secondary env ${k}=${got}" || fail "secondary env ${k}='${got}', want ${want}"
done
# The release version step 03 resolved and the key it verified with reach the secondary region
# through the ConfigMap step 03 writes, which the secondary script reads from /work.
for f in release-public-key-b64 release-version; do
  n=$(grep -c -- "--from-literal=${f}=" "${TMP}/run.sh")
  m=$(grep -c -- "\$(cat /work/${f} " "${TMP}/sec.sh")
  [ "${n}" = 1 ] && [ "${m}" = 1 ] && pass "step 03 hands ${f} to the secondary region, which reads it" \
    || fail "${f}: step 03 writes it ${n} times, the secondary script reads it ${m} times, want 1 and 1"
done

echo "[step03-closure-copy] (d) an image without closure-copy --list-charts stops the copy at its start"
mkdir -p "${TMP}/ops"
stub() { # stub <help line ...>: a sovereign-ops whose closure-copy --help prints these flags
  { echo '#!/bin/sh'; for l in "$@"; do echo "echo '${l}' >&2"; done; echo 'exit 2'; } >"${TMP}/ops/sovereign-ops"
  chmod +x "${TMP}/ops/sovereign-ops"
}
gate() { # gate <script>: run it up to the image check's closing fi, then print a marker
  awk '{print} /closure-copy --help/{h=1} h && /^fi$/{exit}' "$1" | sed "s#/ops/sovereign-ops#${TMP}/ops/sovereign-ops#g" >"${TMP}/gate.sh"
  echo 'echo REACHED-COPY' >>"${TMP}/gate.sh"
  sh "${TMP}/gate.sh" >"${TMP}/gate.out" 2>&1
}
for s in run.sh sec.sh; do
  hc=$(grep -n 'closure-copy --help' "${TMP}/${s}" | head -n 1 | cut -d: -f1)
  fw=$(grep -nE 'kubectl |curl |closure-copy "\$@"' "${TMP}/${s}" | head -n 1 | cut -d: -f1)
  [ -n "${hc}" ] && [ -n "${fw}" ] && [ "${hc}" -lt "${fw}" ] && pass "${s}: the image check (line ${hc}) runs before any kubectl, curl or copy (line ${fw})" \
    || fail "${s}: the image check is at line '${hc}', the first kubectl, curl or copy at '${fw}'"
  stub '  -release-path string' '  -to string'
  gate "${TMP}/${s}"; rc=$?
  if [ "${rc}" = 1 ] && [ "$(grep -c . "${TMP}/gate.out")" = 1 ] \
    && grep -q "FATAL: the image ${OPS_IMAGE} lacks the command sovereign-ops closure-copy --list-charts, so .* stops before it copies or deletes anything.\$" "${TMP}/gate.out"; then
    pass "${s}: an image lacking --list-charts exits 1 with one sentence naming ${OPS_IMAGE}"
  else
    fail "${s}: an image lacking --list-charts gave exit ${rc} and: $(paste -sd'|' - <"${TMP}/gate.out")"
  fi
  stub '  -list-charts string' '  -release-path string'
  gate "${TMP}/${s}"; rc=$?
  [ "${rc}" = 0 ] && grep -qx REACHED-COPY "${TMP}/gate.out" && pass "${s}: an image with --list-charts goes on" \
    || fail "${s}: an image with --list-charts gave exit ${rc} and: $(paste -sd'|' - <"${TMP}/gate.out")"
done

echo "[step03-closure-copy] (e) the release Jobs list a candidate's charts by the same command and values"
# The stage's report (release-region.sh) lists the charts a candidate moves against those of the
# release the region runs: the release base gives the bootstrap and the follower Job LIST_CHARTS and
# the sovereign-ops binary it runs, and the follower Job the RELEASE_FROM release-run.sh fills in.
cm cutover-release podSpec >"${TMP}/rel-pod.yaml"
cm cutover-release follower-job.yaml >"${TMP}/rel-job.yaml"
want_lc="/ops/sovereign-ops closure-copy --release-path acme/release-bom --from origin.example.test --from-scheme http --to "
for f in rel-pod.yaml rel-job.yaml; do
  c='.containers[0]'; p=''
  [ "${f}" = rel-job.yaml ] && c='.spec.template.spec.containers[0]' && p='.spec.template.spec'
  relenv() { yq -r "${c}.env[] | select(.name == \"$1\") | .value" "${TMP}/${f}"; }
  lc=$(relenv LIST_CHARTS)
  case "${lc}" in
    "${want_lc}"*" --to-scheme https-local") pass "${f}: LIST_CHARTS is closure-copy with the closureCopy values" ;;
    *) fail "${f}: LIST_CHARTS is '${lc}', want '${want_lc}<harbor> --to-scheme https-local'" ;;
  esac
  [ "$(relenv ORIGIN_REGISTRY_CA_B64)" = b3JpZ2luLWNh ] && pass "${f}: ORIGIN_REGISTRY_CA_B64 is closureCopy.originCAB64" \
    || fail "${f}: ORIGIN_REGISTRY_CA_B64 is '$(relenv ORIGIN_REGISTRY_CA_B64)'"
  oi=$(yq -r "${p}.initContainers[] | select(.name == \"ops-binary\") | .image" "${TMP}/${f}")
  om=$(yq -r "${c}.volumeMounts[] | select(.name == \"ops\") | .mountPath" "${TMP}/${f}")
  ov=$(yq -r "${p}.volumes[] | select(.name == \"ops\") | has(\"emptyDir\")" "${TMP}/${f}")
  [ "${oi}" = "${OPS_IMAGE}" ] && [ "${om}" = /ops ] && [ "${ov}" = true ] && pass "${f}: the ops-binary init container puts sovereign-ops in /ops" \
    || fail "${f}: ops-binary image '${oi}', mount '${om}', emptyDir '${ov}'"
done
[ "$(yq -r '.spec.template.spec.containers[0].env[] | select(.name == "RELEASE_FROM") | .value' "${TMP}/rel-job.yaml")" = __RELEASE_FROM__ ] \
  && pass "rel-job.yaml: RELEASE_FROM is the placeholder release-run.sh replaces" || fail "rel-job.yaml: no RELEASE_FROM placeholder"

echo
if [ "${FAILURES}" -gt 0 ]; then echo "[step03-closure-copy] ${FAILURES} failure(s)"; exit 1; fi
echo "[step03-closure-copy] all checks passed"
