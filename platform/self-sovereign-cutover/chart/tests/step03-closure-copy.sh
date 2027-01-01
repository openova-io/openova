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
#       and carries the same values, but those that are the region's own (h), and its ConfigMap
#       has no skopeo copy either;
#   (d) both scripts first check that the sovereign-ops image has closure-copy --capabilities: run
#       with a stub lacking it they exit 1 with one sentence naming the image, before any kubectl,
#       curl or copy; with a stub that has it they go on;
#   (e) the release Jobs list a candidate's charts by the same command and values;
#   (f) the release both scripts ask closure-copy for: the one the Sovereign runs, beside its kit
#       while it is a candidate (also a kit behind the proxy of the parent's registry, over http and
#       https, with the origin's CA); a delivery's own version; never a channel; and bootstrap-kit
#       slot 06a sets the three values from the Sovereign's own settings;
#   (g) step 03 stops before any change when the version to copy is empty or is not the release the
#       Sovereign runs, and the secondary script stops when it is handed no version;
#   (h) in a pair of two clouds each region's copy reads a candidate's kit at the address of its OWN
#       variables document, and that region's allow-harbor admits it; no copy is told an address of
#       another registry's artifacts, so it reads them at that registry, and allow-harbor admits it;
#       both copies take the platforms of the nodes of BOTH regions and keep whole what a node, a Pod
#       or a workload without a Pod names in either region, each kind judged alone, the follower's also
#       what step 03 kept whole; a region whose document, nodes, Pods or workloads cannot be read stops
#       the step by its name before a Job is made there; a kind the region does not have is not read;
#   (j) the switches of the capabilities reach every copy as slot 06a renders them, and none is
#       told a switch when the value is empty, so the whole release is copied;
#   (i) a replica region without a mounted kubeconfig fails the step (SOV-622), and a single-region
#       Sovereign goes on.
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
  REGISTRY_PROXY_PROJECTS_JSON=p-json closureCopy.proxyProjectsJSON
  REGISTRY_PATH_XPKG=acme/xpkg closureCopy.xpkgPath
  RELEASE_CAPABILITIES=EMBEDDINGS=false closureCopy.capabilities
  RELEASE_VERSION=9.8.7 closureCopy.version
  RELEASE_CANDIDATE=20260102T030405Z-0a1b2c3 closureCopy.candidate
  RELEASE_CANDIDATE_KIT=http://parent.example.test/proxy-ghcr/acme/candidates/catalyst-kit closureCopy.candidateKit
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
cc=$(grep -n '/ops/sovereign-ops closure-copy "\$@"' "${TMP}/run.sh" | sed -n 1p | cut -d: -f1)
# Besides the image check of (d), the only other call is the pre-flight's read of the candidate's
# chart pins, which copies nothing.
o=$(grep '/ops/sovereign-ops closure-copy' "${TMP}/run.sh" | grep -v 'closure-copy "\$@"' | grep -v 'closure-copy --help ')
[ "$(grep -c . <<<"${o}")" = 1 ] && grep -q -- 'closure-copy --list-charts ' <<<"${o}" \
  && pass "the one other call is --list-charts (the pre-flight's read)" || fail "other closure-copy calls: ${o}"
rs=$(grep -n 're-seeded totalSteps' "${TMP}/run.sh" | sed -n 1p | cut -d: -f1)
pf=$(grep -n 'settled-roll-preflight BEGIN' "${TMP}/run.sh" | sed -n 1p | cut -d: -f1)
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
  case "${k}" in RELEASE_VERSION | RELEASE_CANDIDATE | RELEASE_CANDIDATE_KIT | RELEASE_PUBLIC_KEY_B64) continue ;; esac # handed over by step 03, below
  got=$(grep -A1 -- "- name: ${k}\$" "${TMP}/sec-job.yaml" | sed -n 's/^ *value: *//p' | tr -d '"' | sed -n 1p)
  [ "${got}" = "${want}" ] && pass "secondary env ${k}=${got}" || fail "secondary env ${k}='${got}', want ${want}"
done
# The release version step 03 resolved and the key it verified with reach the secondary region
# through the ConfigMap step 03 writes, which the secondary script reads from /work; so do that
# region's own address of the candidate's kit and the platforms of the nodes (h).
! grep -q -- 'ORIGIN_PROXY_ENDPOINTS_JSON\|--origin-endpoints' "${TMP}/all.yaml" && pass "no copy is told an address of another registry's artifacts" \
  || fail "a copy is still told where the artifacts of other registries are proxied (ORIGIN_PROXY_ENDPOINTS_JSON)"
for f in release-public-key-b64 release-version release-candidate release-candidate-kit platforms; do
  n=$(grep -c -- "--from-literal=${f}=" "${TMP}/run.sh")
  m=$(grep -c -- "\$(cat /work/${f} " "${TMP}/sec.sh")
  [ "${n}" = 1 ] && [ "${m}" = 1 ] && pass "step 03 hands ${f} to the secondary region, which reads it" \
    || fail "${f}: step 03 writes it ${n} times, the secondary script reads it ${m} times, want 1 and 1"
done

echo "[step03-closure-copy] (d) an image without closure-copy --capabilities stops the copy at its start"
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
  hc=$(grep -n 'closure-copy --help' "${TMP}/${s}" | sed -n 1p | cut -d: -f1)
  fw=$(grep -nE 'kubectl |curl |closure-copy "\$@"' "${TMP}/${s}" | sed -n 1p | cut -d: -f1)
  [ -n "${hc}" ] && [ -n "${fw}" ] && [ "${hc}" -lt "${fw}" ] && pass "${s}: the image check (line ${hc}) runs before any kubectl, curl or copy (line ${fw})" \
    || fail "${s}: the image check is at line '${hc}', the first kubectl, curl or copy at '${fw}'"
  stub '  -release-path string' '  -proxy-projects string' '  -whole-out string'
  gate "${TMP}/${s}"; rc=$?
  if [ "${rc}" = 1 ] && [ "$(grep -c . "${TMP}/gate.out")" = 1 ] \
    && grep -q "FATAL: the image ${OPS_IMAGE} lacks the command sovereign-ops closure-copy --capabilities, so .* stops before it copies or deletes anything.\$" "${TMP}/gate.out"; then
    pass "${s}: an image lacking --capabilities exits 1 with one sentence naming ${OPS_IMAGE}"
  else
    fail "${s}: an image lacking --capabilities gave exit ${rc} and: $(paste -sd'|' - <"${TMP}/gate.out")"
  fi
  stub '  -proxy-projects string' '  -capabilities string' '  -release-path string'
  gate "${TMP}/${s}"; rc=$?
  [ "${rc}" = 0 ] && grep -qx REACHED-COPY "${TMP}/gate.out" && pass "${s}: an image with --capabilities goes on" \
    || fail "${s}: an image with --capabilities gave exit ${rc} and: $(paste -sd'|' - <"${TMP}/gate.out")"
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

echo "[step03-closure-copy] (f) the release the scripts copy is the one the Sovereign runs"
asked() { # asked <script> <env assignment ...>: the release arguments the script gives closure-copy
  local s="$1"; shift
  { echo 'set -eu'; awk '/^_cc_version=/{p=1} /^set -- --from /{p=1} /ORIGIN_REGISTRY_CA_B64/{p=0} p' "${TMP}/${s}"; echo 'echo "$*"'; } >"${TMP}/asked.sh"
  env -i PATH="${PATH}" ORIGIN_REGISTRY_HOST=o ORIGIN_REGISTRY_SCHEME=https HARBOR_HOST=h LOCAL_REGISTRY_SCHEME=https \
    REGISTRY_PATH_RELEASE=r REGISTRY_PROXY_PROJECTS_JSON= "$@" sh "${TMP}/asked.sh" 2>&1 | sed 's#^.*--to-login-dir /tmp/login ##'
}
want() { # want <script> <case> <arguments> <env assignment ...>
  local s="$1" c="$2" w="$3" got; shift 3
  got=$(asked "${s}" "$@")
  [ "${got}" = "${w}" ] && pass "${s}: ${c}: ${got}" || fail "${s}: ${c}: '${got}', want '${w}'"
}
ID=20260102T030405Z-0a1b2c3
for s in run.sh sec.sh; do
 for KIT in oci://o/candidates/catalyst-kit http://parent.example.test/proxy-ghcr/acme/candidates/catalyst-kit \
   https://parent.example.test/proxy-ghcr/acme/candidates/catalyst-kit; do
  want "${s}" "a Sovereign on a candidate" "--version 1.2.3 --candidate ${ID} --candidate-kit ${KIT}" \
    RELEASE_VERSION=1.2.3 RELEASE_CANDIDATE="${ID}" RELEASE_CANDIDATE_KIT="${KIT}"
 done
  # The one origin CA is given to the copy of either address: the parent's registry may need it.
  ca=$(grep -n -- '--from-ca ' "${TMP}/${s}" | sed -n 1p | cut -d: -f1)
  cp=$(grep -n 'closure-copy "\$@"' "${TMP}/${s}" | sed -n 1p | cut -d: -f1)
  [ -n "${ca}" ] && [ -n "${cp}" ] && [ "${ca}" -lt "${cp}" ] && pass "${s}: --from-ca (line ${ca}) is given to the copy (line ${cp})" \
    || fail "${s}: --from-ca at '${ca}', the copy at '${cp}'"
  ! grep -q -- '--channel\|RELEASE_CHANNEL' "${TMP}/${s}" && pass "${s}: no channel names the release" || fail "${s}: a channel can still name the release"
  want "${s}" "a version alone" "--version 1.2.3" RELEASE_VERSION=1.2.3 RELEASE_CANDIDATE= RELEASE_CANDIDATE_KIT=
  want "${s}" "the artifacts of other registries" \
    '--version 1.2.3 --proxy-projects {"quay.io":"proxy-quay"} --xpkg-path proxy-xpkg' \
    RELEASE_VERSION=1.2.3 RELEASE_CANDIDATE= RELEASE_CANDIDATE_KIT= REGISTRY_PROXY_PROJECTS_JSON='{"quay.io":"proxy-quay"}' \
    REGISTRY_PATH_XPKG=proxy-xpkg
  want "${s}" "(j) a capability off, one on" '--version 1.2.3 --capabilities EMBEDDINGS=true,SPEECH=false' \
    RELEASE_VERSION=1.2.3 RELEASE_CANDIDATE= RELEASE_CANDIDATE_KIT= RELEASE_CAPABILITIES=EMBEDDINGS=true,SPEECH=false
  want "${s}" "(j) no switch is told: the whole release" '--version 1.2.3' \
    RELEASE_VERSION=1.2.3 RELEASE_CANDIDATE= RELEASE_CANDIDATE_KIT= RELEASE_CAPABILITIES=
done
want run.sh "a delivery on that Sovereign" "--version 1.2.4" \
  CANDIDATE=1.2.4 RELEASE_VERSION=1.2.3 RELEASE_CANDIDATE="${ID}" RELEASE_CANDIDATE_KIT="${KIT}"
SLOT="${CHART_DIR}/../../../clusters/_template/bootstrap-kit/06a-bp-self-sovereign-cutover.yaml"
if [ -f "${SLOT}" ]; then
  for kv in 'version=${RELEASE_RUNNING_VERSION:=}' 'candidate=${RELEASE_VERSION:=}' 'candidateKit=${CATALOG_URL:=}' \
    'proxyProjectsJSON=${REGISTRY_PROXY_PROJECTS_JSON:=}' \
    'xpkgPath=${REGISTRY_PATH_XPKG:=proxy-xpkg}' \
    'capabilities=MODEL_PLANE_EMBEDDINGS=${MODEL_PLANE_EMBEDDINGS:=false},MODEL_PLANE_TRANSCRIPTION=${MODEL_PLANE_TRANSCRIPTION:=false}'; do
    got=$(yq -r "select(.kind == \"HelmRelease\") | .spec.values.closureCopy.${kv%%=*}" "${SLOT}")
    [ "${got}" = "${kv#*=}" ] && pass "slot 06a sets closureCopy.${kv%%=*} to ${got}" || fail "slot 06a sets closureCopy.${kv%%=*} to '${got}', want ${kv#*=}"
  done
  # The way Flux delivers them: kustomize writes the slot's values without the quotes they do not
  # need, and the text with the JSON in it is parsed again, so the chart gets an object.
  F_PROJECTS='{"docker.io":"proxy-dockerhub","quay.io":"proxy-quay"}'
  yq 'select(.kind == "HelmRelease") | {"closureCopy": .spec.values.closureCopy} | (.. | select(tag == "!!str")) style=""' "${SLOT}" \
    | sed -e "s|\${REGISTRY_PROXY_PROJECTS_JSON:=}|${F_PROJECTS}|" \
      -e 's|\${[A-Z0-9_]*:=\([^}]*\)}|\1|g' >"${TMP}/flux.yaml"
  kinds=$(yq -r '.closureCopy.proxyProjectsJSON | tag' "${TMP}/flux.yaml")
  [ "${kinds}" = "!!map" ] && pass "slot 06a, substituted as Flux does, delivers an object" || fail "slot 06a, substituted as Flux does, delivers '${kinds}', want a map"
  if helm template ssc "${CHART_DIR}" --namespace catalyst "${SETS[@]:0:8}" -f "${TMP}/flux.yaml" >"${TMP}/flux-all.yaml" 2>"${TMP}/err"; then
    fluxcm() { yq -r "select(.kind == \"ConfigMap\" and .metadata.name == \"$1\") | .data[\"$2\"]" "${TMP}/flux-all.yaml"; }
    fluxcm cutover-step-03-harbor-prewarm podSpec | yq -o=json '.containers[0].env' >"${TMP}/flux-pod.json"
    fluxcm cutover-secondary-harbor-prewarm-script secondary-harbor-prewarm-job.yaml | yq -o=json '.spec.template.spec.containers[0].env' >"${TMP}/flux-sec.json"
    fluxenv() { # fluxenv <where> <file> <name> <the JSON it must be>
      local got; got=$(jq -r --arg n "$3" '.[] | select(.name == $n) | .value' "$2")
      [ "$(jq -cS . <<<"${got}" 2>/dev/null)" = "$(jq -cS . <<<"$4")" ] && pass "$1 env $3 is the JSON object: ${got}" \
        || fail "$1 env $3='${got}', want the JSON object $4"
    }
    fluxenv copier "${TMP}/flux-pod.json" REGISTRY_PROXY_PROJECTS_JSON "${F_PROJECTS}"
    fluxenv secondary "${TMP}/flux-sec.json" REGISTRY_PROXY_PROJECTS_JSON "${F_PROJECTS}"
    for f in flux-pod flux-sec; do
      got=$(jq -r '.[] | select(.name == "RELEASE_CAPABILITIES") | .value' "${TMP}/${f}.json")
      [ "${got}" = MODEL_PLANE_EMBEDDINGS=false,MODEL_PLANE_TRANSCRIPTION=false ] && pass "${f}: (j) the switches stay one text: ${got}" \
        || fail "${f}: (j) RELEASE_CAPABILITIES='${got}'"
    done
  else fail "the chart does not render with the values Flux delivers: $(paste -sd'|' - <"${TMP}/err")"; fi
else fail "no bootstrap-kit slot at ${SLOT}: nothing to judge"; fi

echo "[step03-closure-copy] (g) a release that is not the running one stops the copy before any change"
mkdir -p "${TMP}/bin"
# The stub answers the one read of the running version, and records every call.
cat >"${TMP}/bin/kubectl" <<'EOF'
#!/bin/sh
echo "$*" >>"${CALLS}"
[ "$*" = "-n flux-system get configmap sovereign-release -o jsonpath={.data.RELEASE_RUNNING_VERSION}" ] || exit 1
[ -n "${RUNS}" ] || exit 1
printf '%s' "${RUNS}"
EOF
chmod +x "${TMP}/bin/kubectl"
stub '  -capabilities string'
# The head of step 03: from its first line to the status re-seed, its first change on the cluster.
awk '/cutover-status|re-seed|STATUS/{exit} {print}' "${TMP}/run.sh" | sed "s#/ops/sovereign-ops#${TMP}/ops/sovereign-ops#g" >"${TMP}/head.sh"
echo 'echo REACHED-CHANGE' >>"${TMP}/head.sh"
# Without its stop a script runs on into code that waits: the time limit turns that into a failure.
head03() { # head03 <running version, empty = unreadable> <env assignment ...>
  local r="$1"; shift; : >"${TMP}/calls"
  env -i PATH="${TMP}/bin:${PATH}" CALLS="${TMP}/calls" RUNS="${r}" "$@" timeout 20 sh "${TMP}/head.sh" >"${TMP}/head.out" 2>&1
}
stops() { # stops <case> <running version> <env assignment ...>
  local c="$1"; shift
  head03 "$@"; local rc=$?
  [ "${rc}" = 1 ] && grep -q 'FATAL: the release to copy .* is not the release this Sovereign runs' "${TMP}/head.out" \
    && ! grep -q REACHED-CHANGE "${TMP}/head.out" && ! grep -qv ' get configmap sovereign-release ' "${TMP}/calls" \
    && pass "run.sh: ${c}: stops before any change" || fail "run.sh: ${c}: exit ${rc}, $(paste -sd'|' - <"${TMP}/head.out")"
}
goes() { # goes <case> <running version> <env assignment ...>
  local c="$1"; shift
  head03 "$@"; local rc=$?
  [ "${rc}" = 0 ] && grep -qx REACHED-CHANGE "${TMP}/head.out" && pass "run.sh: ${c}: goes on" \
    || fail "run.sh: ${c}: exit ${rc}, $(paste -sd'|' - <"${TMP}/head.out")"
}
goes "the version is the running one" 1.2.3 RELEASE_VERSION=1.2.3
goes "a delivery brings another version" 1.2.3 RELEASE_VERSION=1.2.3 CANDIDATE=1.2.4
stops "an older release than the running one" 1.2.3 RELEASE_VERSION=1.2.2
stops "no version, a running one" 1.2.3 RELEASE_VERSION=
stops "a version, no readable running one" "" RELEASE_VERSION=1.2.3
stops "neither is known" "" RELEASE_VERSION=
{ echo 'set -eu'; awk '/^RELEASE_VERSION=/{p=1} /^export RELEASE_PUBLIC_KEY_B64/{e=1} p {print} e && /^fi$/{exit}' "${TMP}/sec.sh" \
  | sed "s#/work/#${TMP}/work/#g"; echo 'echo REACHED-COPY'; } >"${TMP}/sechead.sh"
mkdir -p "${TMP}/work"
echo linux/amd64 >"${TMP}/work/platforms"
for v in "" 1.2.3; do
  printf '%s' "${v}" >"${TMP}/work/release-version"
  env -i PATH="${PATH}" HARBOR_HOST=h RELEASE_PUBLIC_KEY_B64=k timeout 20 sh "${TMP}/sechead.sh" >"${TMP}/sec.out" 2>&1; rc=$?
  if [ -z "${v}" ]; then
    [ "${rc}" = 1 ] && grep -q 'FATAL: no release version' "${TMP}/sec.out" && pass "sec.sh: no version: stops before it copies" \
      || fail "sec.sh: no version: exit ${rc}, $(paste -sd'|' - <"${TMP}/sec.out")"
  else
    [ "${rc}" = 0 ] && grep -qx REACHED-COPY "${TMP}/sec.out" && pass "sec.sh: version ${v}: goes on" \
      || fail "sec.sh: version ${v}: exit ${rc}, $(paste -sd'|' - <"${TMP}/sec.out")"
  fi
done

echo "[step03-closure-copy] (h) a pair of two clouds: each region's copy asks its own region's addresses"
W="${TMP}/two"
mkdir -p "${W}/kc" "${W}/script" "${W}/bin" "${W}/ops" "${W}/t"
# What each region's flux-system/sovereign-variables says: the primary's cloud has a mirror inside the
# cloud, the follower's nodes read the parent's registry. Slot 06a renders the primary's kit into the chart.
P_KIT=http://192.0.2.7:5000/proxy-ghcr/acme/candidates/catalyst-kit
F_EP='{"docker.io":"https://parent.example.test","quay.io":"https://parent.example.test"}'
F_KIT=https://parent.example.test/proxy-ghcr/acme/candidates/catalyst-kit
PROJECTS='{"docker.io":"proxy-dockerhub","quay.io":"proxy-quay"}'
jq -n --arg e "${F_EP}" --arg k "${F_KIT}" '{data: {ORIGIN_PROXY_ENDPOINTS_JSON: $e, CATALOG_URL: $k}}' >"${W}/follower.json"
# The nodes and Pods of each region: two architectures, and an image each that a node or a Pod holds.
d() { printf 'sha256:%064d' "$1"; }
nodes() { jq -n --arg a "$1" --arg i "$2" '{items: [{status: {nodeInfo: {operatingSystem: "linux", architecture: $a}, images: [{names: ["r.example/x@" + $i, "r.example/x:1"]}]}}]}'; }
pods() { jq -n --arg i "$1" '{items: [{spec: {containers: [{image: "r.example/y:2"}]}, status: {containerStatuses: [{imageID: ("r.example/y@" + $i)}]}}]}'; }
nodes amd64 "$(d 1)" >"${W}/nodes.primary"; pods "$(d 2)" >"${W}/pods.primary"
nodes arm64 "$(d 3)" >"${W}/nodes.follower"; pods "$(d 4)" >"${W}/pods.follower"
# Every other kind that describes a Pod, with the place of the image in it: one object of each in either
# region, no Pod of it running, naming a digest of its own (primary 101.., follower 201..).
T_POD='{containers: [{image: ("r.example/z@" + $i)}]}'
KINDS=(replicationcontrollers "{spec: {replicas: 0, template: {spec: ${T_POD}}}}" podtemplates "{template: {spec: ${T_POD}}}"
  deployments.apps "{spec: {replicas: 0, template: {spec: ${T_POD}}}}" statefulsets.apps "{spec: {replicas: 0, template: {spec: ${T_POD}}}}"
  daemonsets.apps "{spec: {template: {spec: ${T_POD}}}}" replicasets.apps "{spec: {replicas: 0, template: {spec: ${T_POD}}}}"
  jobs.batch "{spec: {suspend: true, template: {spec: ${T_POD}}}}" cronjobs.batch "{spec: {jobTemplate: {spec: {template: {spec: ${T_POD}}}}}}"
  revisions.serving.knative.dev '{status: {containerStatuses: [{imageDigest: ("r.example/z@" + $i)}]}}' servingruntimes.serving.kserve.io "{spec: ${T_POD}}"
  clusterservingruntimes.serving.kserve.io "{spec: ${T_POD}}" inferenceservices.serving.kserve.io "{spec: {predictor: ${T_POD}}}")
for ((i = 0; i < ${#KINDS[@]}; i += 2)); do
  jq -n --arg i "$(d $((101 + i / 2)))" "{items: [{metadata: {annotations: {seen: (\"sha256:\" + \"9\" * 64)}}} + ${KINDS[i + 1]}]}" >"${W}/${KINDS[i]}.primary"
  jq -n --arg i "$(d $((201 + i / 2)))" "{items: [${KINDS[i + 1]}]}" >"${W}/${KINDS[i]}.follower"
done
jq -n --arg k "${P_KIT}" --arg p "${PROJECTS}" --arg id "${ID}" '{sovereign: {fqdn: "sov.example.test"},
  secondaryRegions: {replicaRegion: "region-b"}, closureCopy: {version: "9.8.7", candidate: $id, candidateKit: $k,
  proxyProjectsJSON: $p, capabilities: "SPEECH=false", publicKeyB64: "a2V5"}}' >"${W}/values.json"
helm template ssc "${CHART_DIR}" --namespace catalyst -f "${W}/values.json" >"${TMP}/all.yaml" 2>"${TMP}/err" \
  || { echo "helm template of the pair failed:"; cat "${TMP}/err"; exit 1; }
cm cutover-step-03-harbor-prewarm run.sh >"${W}/run.sh"
cm cutover-secondary-harbor-prewarm-script secondary-harbor-prewarm.sh >"${W}/script/secondary-harbor-prewarm.sh"
cm cutover-secondary-harbor-prewarm-script secondary-harbor-prewarm-job.yaml >"${W}/script/secondary-harbor-prewarm-job.yaml"
# The environment each copy gets, as rendered (the values from Secrets are set below).
envs='.env[] | select(has("value")) | "export " + .name + "=" + (.value | @sh)'
cm cutover-step-03-harbor-prewarm podSpec | yq -o=json '.containers[0]' | jq -r "${envs}" >"${W}/run.env"
yq -o=json '.spec.template.spec.containers[0]' "${W}/script/secondary-harbor-prewarm-job.yaml" | jq -r "${envs}" >"${W}/sec.env"
# kubectl of the primary's step: reads of the follower's cluster are answered, the ConfigMap handed to
# the follower is kept as files, its Job succeeds. FOLLOWER_VARS empty: its document cannot be read.
# UNREADABLE: the read that fails, as <kind>.<region>. ABSENT: the kinds of an own group it does not have.
cat >"${W}/bin/kubectl" <<'EOF'
#!/bin/sh
echo "$*" >>"${W}/calls"
case "$*" in
  *"get customresourcedefinitions -o name" | *" -A -o json")
    kind="$*"; kind="${kind#*get }"; kind="${kind%% *}"
    case "$*" in "--kubeconfig ${W}/kc/region-b.yaml "*) region=follower ;; *) region=primary ;; esac
    [ "${UNREADABLE:-}" != "${kind}.${region}" ] || { echo "the server is not reachable" >&2; exit 1; }
    if [ "${kind}" = customresourcedefinitions ]; then
      echo customresourcedefinition.apiextensions.k8s.io/clusters.postgresql.cnpg.io
      for f in "${W}"/*.serving.*."${region}"; do f=${f##*/}; [ -n "${ABSENT:-}" ] || echo "customresourcedefinition.apiextensions.k8s.io/${f%.*}"; done
      exit 0
    fi
    case "${ABSENT:-}${kind}" in absent*.serving.*) echo "the server doesn't have a resource type ${kind}" >&2; exit 1 ;; esac
    cat "${W}/${kind}.${region}" ;;
  *" get configmap sovereign-variables "*)
    case "$*" in "--kubeconfig ${W}/kc/region-b.yaml "*) ;; *) echo "not the follower's cluster" >&2; exit 1 ;; esac
    [ -n "${FOLLOWER_VARS}" ] || { echo "Error from server (NotFound)" >&2; exit 1; }
    cat "${FOLLOWER_VARS}" ;;
  *" create configmap cutover-secondary-harbor-prewarm "*)
    mkdir -p "${W}/work"
    for a in "$@"; do case "$a" in --from-literal=*) a=${a#--from-literal=}; printf '%s' "${a#*=}" >"${W}/work/${a%%=*}" ;;
      --from-file=*) a=${a#--from-file=}; cat "${a#*=}" >"${W}/work/${a%%=*}" ;; esac; done
    echo '{}' ;;
  *" get secret "*) echo '{"metadata":{},"data":{}}' ;;
  *" get job "*succeeded*) echo 1 ;;
  *" apply "*" -f -") cat >/dev/null ;;
esac
EOF
# The copy keeps its arguments and the list of --whole, and writes the list of --whole-out.
cat >"${W}/ops/sovereign-ops" <<'EOF'
#!/bin/sh
for a in "$@"; do echo "$a"; done >"${ARGS}"
p=
for a in "$@"; do
  case "${p}" in --whole) sort -u "${a}" >"${ARGS}.whole" ;; --whole-out) echo "${KEPT}" >"${a}" ;; esac
  p=${a}
done
EOF
chmod +x "${W}/bin/kubectl" "${W}/ops/sovereign-ops"
: >"${W}/kc/region-b.yaml"
# ${W} goes in last: it lies under /tmp where TMPDIR is unset, and /tmp/ is one of the paths replaced.
here() { sed "s#/ops/sovereign-ops#@W@/ops/sovereign-ops#g; s#/secondary-kubeconfigs/#@W@/kc/#g; s#/secondary-harbor-prewarm/#@W@/script/#g; s#/work/#@W@/work/#g; s#/tmp/#@W@/t/#g; s#@W@#${W}#g"; }
# Step 03 from its copy to the end of its follower leg; the follower's script but its readiness probe.
{ echo 'set -eu'; cat "${W}/run.env"; echo 'install_coredns_registry_pin() { _pin_ips=192.0.2.9; }; HARBOR_HOST=h HARBOR_USERNAME=u HARBOR_PASSWORD= dc_decoded=origin-login'
  awk '/^_cc_version=/{p=1} p {print} p && /^done$/{exit}' "${W}/run.sh" | here; } >"${W}/leg.sh"
{ echo 'set -eu'; cat "${W}/sec.env"; echo 'HARBOR_HOST=h HARBOR_USERNAME=u HARBOR_PASSWORD=pw dc_decoded=origin-login'
  awk '/^RELEASE_PUBLIC_KEY_B64=/{p=1} /readiness probe/{p=0} /^set -- --from /{p=1} p' "${W}/script/secondary-harbor-prewarm.sh" | here; } >"${W}/copy.sh"
KEPT=$(d 5)
leg() { # leg <follower's document, empty = unreadable> [<unreadable read>] [absent: no kind of an own group]
  : >"${W}/calls"
  env -i PATH="${W}/bin:${PATH}" W="${W}" ARGS="${W}/args.primary" KEPT="${KEPT}" FOLLOWER_VARS="$1" UNREADABLE="${2:-}" ABSENT="${3:-}" timeout 60 sh "${W}/leg.sh" >"${W}/leg.out" 2>&1
}
arg() { grep -A1 -x -- "$2" "${W}/args.$1" 2>/dev/null | sed -n 2p; } # arg <region> <flag>
leg "${W}/follower.json"; rc=$?
[ "${rc}" = 0 ] && pass "step 03 runs its follower leg to the end" || fail "step 03's follower leg: exit ${rc}, $(tail -n 5 "${W}/leg.out" | paste -sd'|' -)"
env -i PATH="${W}/bin:${PATH}" W="${W}" ARGS="${W}/args.follower" timeout 60 sh "${W}/copy.sh" >"${W}/copy.out" 2>&1; rc=$?
[ "${rc}" = 0 ] && pass "the follower's script runs its copy" || fail "the follower's script: exit ${rc}, $(tail -n 5 "${W}/copy.out" | paste -sd'|' -)"
[ "$(cat "${W}/t/auth.json" "${W}/t/login/username" "${W}/t/login/password")" = origin-loginupw ] && [ "$(stat -c %a "${W}/t/auth.json" "${W}/t/login/password" | sort -u)" = 600 ] \
  && pass "both logins of the copy are files only their owner reads" || fail "the logins of the copy: $(stat -c '%a %s %n' "${W}/t/auth.json" "${W}"/t/login/* 2>&1 | paste -sd' ' -)"
own() { # own <region> <flag> <want>
  local got; got=$(arg "$1" "$2")
  [ "${got}" = "$3" ] && pass "the $1's copy: $2 ${got}" || fail "the $1's copy: $2 '${got}', want '$3'"
}
own primary --candidate-kit "${P_KIT}"
own primary --platforms linux/amd64,linux/arm64
own follower --platforms linux/amd64,linux/arm64
WHOLE="${W}/args.primary.whole"
[ "$(grep -c . "${WHOLE}" 2>/dev/null)" = "$((4 + ${#KINDS[@]}))" ] && [ "$(sed -n 1,4p "${WHOLE}")" = "$(d 1; echo; d 2; echo; d 3; echo; d 4)" ] \
  && pass "the primary's copy keeps whole what the nodes and Pods of both regions hold, and no digest of an annotation" \
  || fail "the primary's copy keeps whole: $(paste -sd' ' - <"${WHOLE}")"
for ((i = 0; i < ${#KINDS[@]}; i += 2)); do
  k=${KINDS[i]}; r=${k%%.*}; g=${k#"${r}"}; g=${g#.}
  grep -qx "$(d $((101 + i / 2)))" "${WHOLE}" && grep -qx "$(d $((201 + i / 2)))" "${WHOLE}" && pass "an image only ${k} name stays whole, in either region" \
    || fail "an image only ${k} name is not kept whole"
  n=$(G="${g}" R="${r}" yq -N 'select(.kind == "ClusterRole") | .rules[] | select((.apiGroups[] == strenv(G)) and (.resources[] == strenv(R))) | .verbs[] | select(. == "list")' "${TMP}/all.yaml" | grep -cx list)
  [ "${n}" -ge 1 ] && pass "the step may list ${k}" || fail "no rule lets the step list ${r} of the group '${g}'"
done
[ "$(cat "${W}/args.follower.whole" 2>/dev/null)" = "${KEPT}" ] && pass "the follower's copy keeps whole what step 03 kept whole" \
  || fail "the follower's copy keeps whole: $(paste -sd' ' - <"${W}/args.follower.whole")"
own follower --candidate-kit "${F_KIT}"
own follower --candidate "${ID}"
own follower --proxy-projects "${PROJECTS}"
own primary --capabilities SPEECH=false
own follower --capabilities SPEECH=false
# The rules of the follower's registry namespace, rendered as its slot 26 does from its own document,
# admit every address its copy asks.
NP="${CHART_DIR}/../../network-policies/chart"
if [ -f "${NP}/Chart.yaml" ]; then
  jq -n --arg k "${F_KIT}" '{enforcedNamespaces: ["harbor"], releaseKit: $k}' >"${W}/np.json"
  helm template np "${NP}" -f "${W}/np.json" 2>"${TMP}/err" | yq -o=json -I=0 'select(.metadata.name == "allow-harbor")' \
    | jq -c '.spec.egress + [.specs[] | select(.endpointSelector.matchLabels["app.kubernetes.io/component"] == "secondary-harbor-prewarm") | .egress[]]' >"${W}/egress.json"
  [ -s "${W}/egress.json" ] || fail "bp-network-policies renders no allow-harbor: $(tail -n 2 "${TMP}/err")"
  admits() { # admits <address>: a rule of allow-harbor holds its host or IP address with its port
    local host="${1#*://}" port=443; host="${host%%/*}"
    case "$1" in http://*) port=80 ;; esac
    case "${host}" in *:*) port="${host##*:}"; host="${host%:*}" ;; esac
    jq -e --arg h "${host}" --arg p "${port}" 'any(.[]; (any(.toFQDNs[]?; .matchName == $h) or any(.toCIDR[]?; . == $h + "/32"))
      and any(.toPorts[]?.ports[]?; (.port | tostring) == $p))' "${W}/egress.json" >/dev/null
  }
  n=0
  for u in https://registry-1.docker.io https://mirror.gcr.io https://quay.io $(arg follower --candidate-kit); do
    n=$((n + 1))
    admits "${u}" && pass "allow-harbor of the follower admits ${u}" || fail "allow-harbor of the follower does not admit ${u}, which its copy asks"
  done
  [ "${n}" = 4 ] || fail "${n} addresses of the follower's copy judged, want 4"
  ! admits "${P_KIT}" && pass "allow-harbor of the follower does not admit the primary's mirror (the check can fail)" \
    || fail "allow-harbor of the follower admits the primary's mirror: the check above proves nothing"
else fail "no chart at ${NP}: nothing to judge"; fi
leg ""; rc=$?
[ "${rc}" = 1 ] && grep -q 'FATAL: .* region-b: .*flux-system/sovereign-variables' "${W}/leg.out" && ! grep -q 'create configmap\|sec-harbor-job' "${W}/calls" \
  && pass "a follower whose document cannot be read stops the step by its name, before a Job" \
  || fail "a follower whose document cannot be read: exit ${rc}, $(tail -n 3 "${W}/leg.out" | paste -sd'|' -)"
leg "${W}/follower.json" "" absent; rc=$?
[ "${rc}" = 0 ] && [ "$(grep -c . "${WHOLE}")" = 20 ] && pass "regions without Knative and KServe: the step goes on" \
  || fail "regions without Knative and KServe: exit ${rc}, $(grep -c . "${WHOLE}") digests, $(tail -n 3 "${W}/leg.out" | paste -sd'|' -)"
UNREAD=(nodes.primary pods.primary nodes.follower pods.follower customresourcedefinitions.primary customresourcedefinitions.follower)
for ((i = 0; i < ${#KINDS[@]}; i += 2)); do UNREAD+=("${KINDS[i]}.primary" "${KINDS[i]}.follower"); done
for u in "${UNREAD[@]}"; do
  : >"${W}/args.primary"
  leg "${W}/follower.json" "${u}"; rc=$?
  case "${u}" in *.follower) who='secondary region region-b' ;; *) who='this region' ;; esac
  [ "${rc}" = 1 ] && grep -q "FATAL: ${who}: its ${u%.*} cannot be read" "${W}/leg.out" && [ ! -s "${W}/args.primary" ] \
    && pass "${u} unreadable: the step stops by the region's name before it copies" \
    || fail "${u} unreadable: exit ${rc}, $(tail -n 3 "${W}/leg.out" | paste -sd'|' -)"
done
: >"${W}/work/platforms"
env -i PATH="${W}/bin:${PATH}" W="${W}" ARGS="${W}/args.none" timeout 60 sh "${W}/copy.sh" >"${W}/copy.out" 2>&1; rc=$?
[ "${rc}" = 1 ] && grep -q 'FATAL: .* no platforms of the nodes' "${W}/copy.out" && [ ! -e "${W}/args.none" ] \
  && pass "the follower's script stops when it is not told the platforms" || fail "the follower's script without platforms: exit ${rc}, $(paste -sd'|' - <"${W}/copy.out")"

echo "[step03-closure-copy] (i) a replica region needs its kubeconfig; a single region goes on"
second() { # second <case> <run.sh> <sec_any> <exit code> <words of the output, may be empty>
  { echo "set -eu"; echo "sec_any=$3"; awk '/^if \[ "\$\{sec_any\}" != "true" \]; then$/{p=1} p {print} p && /^fi$/{exit}' "$2"; } >"${TMP}/second.sh"
  env -i PATH="${PATH}" timeout 20 sh "${TMP}/second.sh" >"${TMP}/second.out" 2>&1; local rc=$?
  [ "$(wc -l <"${TMP}/second.sh")" -ge 5 ] && [ "${rc}" = "$4" ] && grep -q -- "$5" <(cat "${TMP}/second.out"; echo) \
    && pass "run.sh: $1: exit $4" || fail "run.sh: $1: exit ${rc}, $(paste -sd'|' - <"${TMP}/second.out")"
}
helm template ssc "${CHART_DIR}" --namespace catalyst --set sovereign.fqdn=sov.example.test \
  --set secondaryRegions.prewarmSecondaryHarbor=true >"${TMP}/all.yaml" 2>"${TMP}/err" || fail "single-region render: $(cat "${TMP}/err")"
cm cutover-step-03-harbor-prewarm run.sh >"${TMP}/run-single.sh"
second "a replica region without a kubeconfig" "${TMP}/run.sh" false 1 "replica region region-b is configured but no secondary-region kubeconfig is mounted"
second "a replica region with its kubeconfig" "${TMP}/run.sh" true 0 ""
second "a single region" "${TMP}/run-single.sh" false 0 "no-op"

echo
if [ "${FAILURES}" -gt 0 ]; then echo "[step03-closure-copy] ${FAILURES} failure(s)"; exit 1; fi
echo "[step03-closure-copy] all checks passed"
