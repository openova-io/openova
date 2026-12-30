#!/usr/bin/env bash
# provider-package-copy-test.sh - the bastion warm-up copies each first-party list whole into a
# real registry, digest for digest, with its own pinned skopeo.
#
# WHAT WAS MEASURED. On 21 Nov 2026 Phase A5 of cutover step 03 refused every OpenTofu provider
# package under skopeo 1.15.2; on 23 Nov 2026 the warm-up gave one tag two digests (the gate records
# of catalyst-api:4166721: 3097ff33..., the linux/amd64 child, and 82264606..., ghcr's list). Step 03
# now copies the signed release by `sovereign-ops closure-copy` (the provider packages ride its
# provider-pack, tested in its own package); the copy functions of the resolver 03a and
# scripts/cutover-copy-functions.sh went with it. What stays here is the warm-up of
# .github/workflows/warmup-bastion-harbor.yaml, which copies arbitrary first-party refs with no
# signed BOM and so runs its own pinned skopeo.
#
# WHAT THIS TEST DOES, with no cloud and no cluster. Two registries (docker.io/library/registry:2.8.3
# over TLS) share one network namespace that has no other network; a copier container of the image
# the cutover pod runs (images.kubectl of the chart, read from the render of step 08) joins it with
# the publisher's ORAS (the version and checksum of .github/workflows/mirror-tofu-providers.yaml) and
# the skopeo the warm-up's install step fetched. Cases:
#   warmup-workflow  the install step of the workflow, its `run:` block run as written on this host
#             for a ref being warmed that has no cutover chart, copies scripts/values-image-pins.sh
#             from the checkout at the workflow's own commit (ref github.workflow_sha) to
#             RUNNER_TEMP and puts the workflow's pinned skopeo (SKOPEO_VERSION, SKOPEO_URL and
#             SKOPEO_SHA256 of its env), checked against that sha256, on PATH; the workflow reads
#             no scripts/cutover-copy-functions.sh, sets PREWARM_DEST_TLS_VERIFY 'true' and installs
#             no apt skopeo;
#   warmup    the copy step of the same workflow (into the parent's hosted project, the registry
#             every node pulls first-party images from until the cutover), its `run:` block run
#             as written in that ref's tree, copies a list of the shape docker/build-push-action
#             pushes (a linux/amd64 image and its attestation manifest) from ghcr.io (a skopeo
#             first on PATH sends ghcr.io to the first registry): the tag serves the list's digest,
#             the list, both manifests and every blob are byte-equal. The tree's component pins are
#             those of a listed Blueprint and of an unlisted one the bootstrap kit installs (both
#             copied) and of an unlisted one nothing installs, whose image ghcr does not have
#             (bp-nemo-guardrails, #5468): it is not in the list;
#   warmup-pinform  the same step, with no container and a fake skopeo, copies a pin
#             name:tag@digest by its digest to name@digest (skopeo refuses a tag and a digest together);
#   warmup-published  the same step, called by an image build (SOV-646), copies the reference the
#             build has just published and no other, though the ref's list names an older image;
#   warmup-fail  the same step for a list naming an image ghcr does not have exits non-zero;
#   warmup-listed  the same step for a tree whose listed Blueprint pins an image ghcr does not
#             have exits non-zero, that copy marked failed: only the unlisted pin leaves the list;
#   warmup-control  skopeo at its default (--multi-arch system), the warm-up's copy before
#             24 Nov 2026, writes the linux/amd64 child under the tag, not the list: the list has
#             the shape that gave one tag two digests.
# With the warm-up workflow of main before 24 Nov 2026 the case warmup fails (the tag serves the
# child); with one whose failed copy is only a warning the case warmup-fail fails; with the warm-up
# that copies the pins of every chart, an unlisted Blueprint's never-published image among them, the
# case warmup fails (the copy of unpublished:0.21.0 fails the step); with the warm-up of main before
# 21 Dec 2026, which passed name:tag@digest to skopeo as written, the case warmup-pinform fails; with one that reads
# scripts/cutover-copy-functions.sh (deleted) the case warmup-workflow fails.
#
# Usage: bash tests/hermetic/provider-package-copy/provider-package-copy-test.sh [CHART_DIR]
# PPC_DIR (default RUNNER_TEMP/provider-package-copy) holds bin/, work/ and results.txt.
# PPC_ENGINE is the container command (default docker; podman works). Exit 0: every case passed;
# 1: a case failed or could not run. No cluster is read or written (KUBECONFIG is /dev/null), no
# port is published and nothing uses a node port.
set -euo pipefail
export KUBECONFIG=/dev/null

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
HERE="${ROOT}/tests/hermetic/provider-package-copy"
CHART_DIR="$(cd "${1:-${ROOT}/platform/self-sovereign-cutover/chart}" && pwd)"
DIR="${PPC_DIR:-${RUNNER_TEMP:-/tmp}/provider-package-copy}"
ENGINE="${PPC_ENGINE:-docker}"
PUBLISHER_WF="${ROOT}/.github/workflows/mirror-tofu-providers.yaml"
WARMUP_WF="${ROOT}/.github/workflows/warmup-bastion-harbor.yaml"
REGISTRY_IMAGE="docker.io/library/registry:2.8.3"
ID="ppc-$$"
BIN="${DIR}/bin"
W="${DIR}/work"
say() { echo "[provider-package-copy] $*"; }
die() { say "FAIL: $*"; exit 1; }

for t in helm curl openssl sha256sum awk "${ENGINE}"; do
  command -v "${t}" >/dev/null 2>&1 || die "${t} is not on PATH"
done
# One container per call, joiners before the namespace's owner: one call removes in parallel,
# and podman then refuses the owner while a joiner exists (measured: src was left behind).
cleanup() { for c in cp dst src; do "${ENGINE}" rm -f "${ID}-${c}" >/dev/null 2>&1 || true; done; }
trap cleanup EXIT
rm -rf "${W}"
mkdir -p "${BIN}" "${W}/certs" "${W}/out"

# ---- the pins, read from the tree: the publisher's ORAS, the warm-up's skopeo, the copier image.
ORAS_VERSION=$(sed -n 's/^ *ORAS_VERSION: *\([0-9.]*\) *$/\1/p' "${PUBLISHER_WF}")
ORAS_SHA256=$(sed -n 's/^ *ORAS_SHA256: *\([0-9a-f]*\) *$/\1/p' "${PUBLISHER_WF}")
[ -n "${ORAS_VERSION}" ] && [ "${#ORAS_SHA256}" -eq 64 ] || die "no ORAS_VERSION and ORAS_SHA256 in ${PUBLISHER_WF}"
SKOPEO_VERSION=$(sed -n "s/^ *SKOPEO_VERSION: *'\([^']*\)'.*/\1/p" "${WARMUP_WF}" | sed -n 1p)
SKOPEO_URL=$(sed -n "s/^ *SKOPEO_URL: *'\([^']*\)'.*/\1/p" "${WARMUP_WF}" | sed -n 1p)
SKOPEO_SHA256=$(sed -n "s/^ *SKOPEO_SHA256: *'\([0-9a-f]*\)'.*/\1/p" "${WARMUP_WF}" | sed -n 1p)
[ -n "${SKOPEO_VERSION}" ] && [ -n "${SKOPEO_URL}" ] && [ "${#SKOPEO_SHA256}" -eq 64 ] \
  || die "${WARMUP_WF} pins no skopeo (SKOPEO_VERSION, SKOPEO_URL and SKOPEO_SHA256 of its install step)"
# The copier runs the image of the cutover pod, read from the render of step 08.
helm template ssc "${CHART_DIR}" --set sovereign.fqdn=sov.example.test --show-only templates/08-egress-block-test-job.yaml >"${W}/pod.yaml" 2>"${W}/render.err" \
  || { cat "${W}/render.err"; die "helm template of step 08 failed"; }
COPIER_IMAGE=$(grep -o 'proxy-dockerhub/alpine/k8s:[^"[:space:]]*' "${W}/pod.yaml" | sed -n 1p)
[ -n "${COPIER_IMAGE}" ] || die "the pod of step 08 does not run alpine/k8s"
COPIER_IMAGE="docker.io/${COPIER_IMAGE#proxy-dockerhub/}"
say "ORAS ${ORAS_VERSION} (the publisher's), skopeo ${SKOPEO_VERSION} (the warm-up's, sha256 ${SKOPEO_SHA256}), copier ${COPIER_IMAGE}, registries ${REGISTRY_IMAGE}"

# ---- the tools: ORAS checked against the publisher's checksum.
if [ ! -x "${BIN}/oras-${ORAS_VERSION}" ]; then
  curl -fsSL --retry 3 -o "${BIN}/oras.tar.gz" "https://github.com/oras-project/oras/releases/download/v${ORAS_VERSION}/oras_${ORAS_VERSION}_linux_amd64.tar.gz"
  echo "${ORAS_SHA256}  ${BIN}/oras.tar.gz" | sha256sum -c - >/dev/null || die "ORAS ${ORAS_VERSION} does not match the publisher's checksum"
  tar -xzf "${BIN}/oras.tar.gz" -C "${BIN}" oras
  mv "${BIN}/oras" "${BIN}/oras-${ORAS_VERSION}"
  rm -f "${BIN}/oras.tar.gz"
fi
# sha FILE: the sha256 of FILE, empty when it does not exist.
sha() { [ ! -f "$1" ] || sha256sum <"$1" | cut -c1-64; }
mkdir -p "${W}/bin"
cp "${BIN}/oras-${ORAS_VERSION}" "${W}/bin/oras"

# ---- the warm-up: two steps of its workflow, run as written. run_block FILE NEEDLE prints,
# unindented, the `run: |` block of the first step with a code line NEEDLE (trimmed, whole; a
# leading * matches it anywhere in the line; a comment never matches). checkout_path FILE REF
# prints the path: of the checkout step at ref: REF.
run_block() {
  awk -v n="$2" '
    function hit(l) { sub(/^ +/, "", l); sub(/[ \t]+$/, "", l); if (l ~ /^#/) return 0; return substr(n, 1, 1) == "*" ? index(l, substr(n, 2)) > 0 : l == n }
    f && $0 !~ /^[ \t]*$/ && (match($0, /[^ ]/) - 1) <= ind { if (h) { printf "%s", b; d = 1; exit } f = 0 }
    f { if ($0 ~ /^[ \t]*$/) { b = b "\n"; next } if (!bi) bi = match($0, /[^ ]/) - 1; b = b substr($0, bi + 1) "\n"; if (hit($0)) h = 1; next }
    /^ *run: \|$/ { ind = match($0, /[^ ]/) - 1; f = 1; bi = 0; b = ""; h = 0 }
    END { if (!d && f && h) printf "%s", b }' "$1"
}
checkout_path() {
  awk -v r="$2" '
    function step() { if (ref == r && p != "") { print p; d = 1; exit } p = ""; ref = "" }
    /^ *- / { step() } /^ *path: / { p = $2 } /^ *ref: / { ref = $0; sub(/^ *ref: */, "", ref) }
    END { if (!d) step() }' "$1"
}
# shellcheck disable=SC2016 # the refs are matched as written in the workflow, unexpanded
WARMUP_OWN=$(checkout_path "${WARMUP_WF}" '${{ github.workflow_sha }}')
# shellcheck disable=SC2016
WARMUP_SRC=$(checkout_path "${WARMUP_WF}" "\${{ inputs.ref || '' }}")
[ -n "${WARMUP_OWN}" ] || die "${WARMUP_WF} checks out nothing at its own commit (ref: \${{ github.workflow_sha }}): the pins reader would come from the ref being warmed"
[ -n "${WARMUP_SRC}" ] && [ "${WARMUP_SRC}" != "${WARMUP_OWN}" ] || die "${WARMUP_WF} checks out the ref being warmed (ref: \${{ inputs.ref || '' }}) nowhere, or at the path of its own commit"
run_block "${WARMUP_WF}" '*SKOPEO_SHA256' >"${W}/warmup-install.sh"
run_block "${WARMUP_WF}" 'copy_one() {' >"${W}/warmup-step.sh"
[ -s "${W}/warmup-install.sh" ] || die "${WARMUP_WF} has no step that fetches its pinned skopeo"
[ -s "${W}/warmup-step.sh" ] || die "${WARMUP_WF} has no step that defines copy_one: nothing to run"
WARMUP_TLS=$(sed -n "s/^ *PREWARM_DEST_TLS_VERIFY: *'\([a-z]*\)'.*/\1/p" "${WARMUP_WF}" | sed -n 1p)
# The ref being warmed is a tree WITHOUT the cutover chart; its list builder is a stand-in naming
# one first-party image (gh-fail: one ghcr does not have). The workflow's own commit is this tree.
for g in gh:app gh-fail:absent gh-listed:app; do
  mkdir -p "${W}/${g%%:*}/${WARMUP_SRC}/scripts"
  printf '#!/bin/sh\necho ghcr.io/openova-io/openova/%s:1.0\n' "${g#*:}" >"${W}/${g%%:*}/${WARMUP_SRC}/scripts/check-mothership-proxy-image-path.sh"
done
# The component pins of a tree (cases warmup, warmup-listed): bp_fixture TREE NAME VISIBILITY
# IMAGE TAG [kit] writes platform/NAME with a blueprint.yaml (metadata.name bp-NAME only) and a
# chart whose values.yaml pins ghcr.io/openova-io/openova/IMAGE at TAG, the object bp-NAME of the
# catalogue seed with spec.visibility VISIBILITY (the one place the mark is read from), and with
# kit a HelmRelease of the bootstrap kit that installs chart bp-NAME.
bp_fixture() {
  local t="${W}/$1/${WARMUP_SRC}" seed
  seed="${t}/products/catalyst/chart/templates/catalog-seed/blueprints.yaml"
  mkdir -p "${t}/platform/$2/chart" "${seed%/*}" "${t}/clusters/_template/bootstrap-kit"
  printf 'apiVersion: catalyst.openova.io/v1\nkind: Blueprint\nmetadata:\n  name: bp-%s\nspec:\n  version: 1.0.0\n' "$2" >"${t}/platform/$2/blueprint.yaml"
  printf 'image:\n  repository: "ghcr.io/openova-io/openova/%s"\n  tag: "%s"\n' "$4" "$5" >"${t}/platform/$2/chart/values.yaml"
  printf -- '---\napiVersion: catalyst.openova.io/v1\nkind: Blueprint\nmetadata:\n  name: bp-%s\n  labels:\n    catalyst.openova.io/managed-by: catalog-seed\nspec:\n  version: 1.0.0\n  visibility: %s\n  endpoints:\n  - name: ui\n    visibility: public\n' "$2" "$3" >>"${seed}"
  [ "${6:-}" != kit ] || printf 'apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: %s\nspec:\n  chart:\n    spec:\n      chart: bp-%s\n' "$2" "$2" >"${t}/clusters/_template/bootstrap-kit/52-$2.yaml"
}
# gh: a listed Blueprint, an unlisted one the kit installs (both images at the first registry) and
# an unlisted one nothing installs, whose image was never published (bp-nemo-guardrails, #5468).
bp_fixture gh listed listed listed-app 1.0
bp_fixture gh kitonly unlisted kit-app 1.0 kit
bp_fixture gh unlisted unlisted unpublished 0.21.0
# gh-listed: the same unlisted Blueprint, and a listed one whose image ghcr does not have.
bp_fixture gh-listed listed listed listed-absent 1.0
bp_fixture gh-listed unlisted unlisted unpublished 0.21.0
ln -s "${ROOT}" "${W}/gh/${WARMUP_OWN}"
# The install step on this host, as written, with the env the workflow gives it.
mkdir -p "${W}/rt"; : >"${W}/github-path"
irc=0
(cd "${W}/gh" && SKOPEO_VERSION="${SKOPEO_VERSION}" SKOPEO_URL="${SKOPEO_URL}" SKOPEO_SHA256="${SKOPEO_SHA256}" \
  RUNNER_TEMP="${W}/rt" GITHUB_PATH="${W}/github-path" bash --noprofile --norc -eo pipefail "${W}/warmup-install.sh") >"${W}/out/warmup-install.out" 2>&1 || irc=$?
sed 's/^/  | /' "${W}/out/warmup-install.out"
WARMUP_PATH=$(tail -n 1 "${W}/github-path")
[ -z "${WARMUP_PATH}" ] || [ ! -f "${WARMUP_PATH}/skopeo" ] || { cp "${WARMUP_PATH}/skopeo" "${W}/bin/skopeo"; chmod +x "${W}/bin/skopeo"; }
cat >"${W}/warmup-env.sh" <<ENV
export HARBOR_HOST=localhost:5002 HARBOR_PROJECT=openova-io HARBOR_USERNAME=admin HARBOR_PASSWORD=pw GHCR_USER=bot GHCR_PAT=tok CATALYST_SHA=
export PREWARM_PARALLELISM=6 PREWARM_COPY_ATTEMPTS=1 PREWARM_SKOPEO_TIMEOUT=120s PREWARM_DEST_TLS_VERIFY="${WARMUP_TLS}" RUNNER_TEMP=/w/rt
ENV
{
  if [ "${irc}" -eq 0 ] && [ -s "${W}/rt/values-image-pins.sh" ]; then
    echo "ok   — warmup: its install step, run as written for a ref without the cutover chart, copies the pins reader from its own commit (${WARMUP_OWN})"
  else echo "FAIL — warmup: its install step exited ${irc}, or wrote no ${W}/rt/values-image-pins.sh: $(tail -n 2 "${W}/out/warmup-install.out" | tr '\n' ' ')"; fi
  if [ -n "${WARMUP_PATH}" ] && [ "$(sha "${WARMUP_PATH}/skopeo")" = "${SKOPEO_SHA256}" ]; then echo "ok   — warmup: it puts its pinned skopeo ${SKOPEO_VERSION} (sha256 ${SKOPEO_SHA256}) on PATH"
  else echo "FAIL — warmup: the PATH it adds ('${WARMUP_PATH}') has no skopeo at the pinned sha256 ${SKOPEO_SHA256}"; fi
  if grep -q 'cutover-copy-functions' "${WARMUP_WF}"; then echo "FAIL — warmup: ${WARMUP_WF##*/} still names scripts/cutover-copy-functions.sh, a deleted file"
  else echo "ok   — warmup: the workflow reads no deleted copy functions"; fi
  # skopeo defaults TLS verification on, but the parent's front door must be verified by the step itself.
  if [ "${WARMUP_TLS}" = true ]; then echo "ok   — warmup: the workflow sets PREWARM_DEST_TLS_VERIFY: 'true' (the destination's certificate is verified)"
  else echo "FAIL — warmup: ${WARMUP_WF##*/} does not set PREWARM_DEST_TLS_VERIFY: 'true' (read '${WARMUP_TLS}'): the copy would run with TLS verification off"; fi
  if grep -qE 'apt-get install.*skopeo' "${WARMUP_WF}"; then echo "FAIL — warmup: ${WARMUP_WF##*/} installs a skopeo of its own (apt), a second version"
  else echo "ok   — warmup: the workflow installs no apt skopeo"; fi
} >"${W}/out/case-warmup-workflow.txt"
# Case warmup-pinform, with no container: the copy step for a list naming name:tag@digest, with a
# fake skopeo that records its arguments and refuses a tag and a digest in one reference, as skopeo does.
PIN="ghcr.io/openova-io/openova/conformance:3cdd10a@sha256:$(printf '%064d' 5)"; BYDIG="openova-io/openova/conformance@${PIN#*@}"
mkdir -p "${W}/gh-pin/${WARMUP_SRC}/scripts" "${W}/pin-bin"
printf '#!/bin/sh\necho %s\n' "${PIN}" >"${W}/gh-pin/${WARMUP_SRC}/scripts/check-mothership-proxy-image-path.sh"
cat >"${W}/pin-bin/skopeo" <<'SK'
#!/bin/sh
echo "$*" >>"${PIN_ARGS}"
for a in "$@"; do case "${a}" in docker://*@*) t="${a##*/}"; case "${t%%@*}" in *:*) echo "fake skopeo: a tag and a digest in one reference" >&2; exit 1 ;; esac ;; esac; done
SK
chmod +x "${W}/pin-bin/skopeo"; : >"${W}/pin-args"
# The step as written, its copy records and list errors under W rather than this host's /tmp.
sed -e "s#^cpdir=\"/tmp/warmup-copies\"#cpdir=\"${W}/pin-copies\"#" -e "s#/tmp/list\.err#${W}/list.err#g" "${W}/warmup-step.sh" >"${W}/warmup-step-pin.sh"
prc=0
(cd "${W}/gh-pin" && . "${W}/warmup-env.sh" && RUNNER_TEMP="${W}/rt" PIN_ARGS="${W}/pin-args" PATH="${W}/pin-bin:${PATH}" \
  bash --noprofile --norc -eo pipefail "${W}/warmup-step-pin.sh") >"${W}/out/warmup-pinform.out" 2>&1 || prc=$?
{
  if [ "${prc}" -eq 0 ] && grep -q " docker://ghcr.io/${BYDIG} docker://localhost:5002/${BYDIG}$" "${W}/pin-args"; then
    echo "ok   — warmup-pinform: the pin ${PIN##*/} is copied by its digest to ${BYDIG} at the destination, the reference a node resolves"
  else echo "FAIL — warmup-pinform: the step exited ${prc}; skopeo was called as: $(tr '\n' ' ' <"${W}/pin-args")"; fi
} >"${W}/out/case-warmup-pinform.txt"
# Case warmup-published, with the same fake skopeo and the same tree, whose list names ${PIN}: the
# step as an image build calls it, with the reference it has just published in PUBLISHED_IMAGES.
JUST="openova-io/openova/site-tunnel@sha256:$(printf '%064d' 7)"; : >"${W}/pub-args"; brc=0
(cd "${W}/gh-pin" && . "${W}/warmup-env.sh" && PUBLISHED_IMAGES="ghcr.io/${JUST}" RUNNER_TEMP="${W}/rt" PIN_ARGS="${W}/pub-args" PATH="${W}/pin-bin:${PATH}" \
  bash --noprofile --norc -eo pipefail "${W}/warmup-step-pin.sh") >"${W}/out/warmup-published.out" 2>&1 || brc=$?
{
  if [ "${brc}" -eq 0 ] && grep -q " docker://ghcr.io/${JUST} docker://localhost:5002/${JUST}$" "${W}/pub-args" && ! grep -q "conformance" "${W}/pub-args"; then
    echo "ok   — warmup-published: the reference an image build hands over is copied by its digest, and no image of the ref's list with it"
  else echo "FAIL — warmup-published: the step exited ${brc}; skopeo was called as: $(tr '\n' ' ' <"${W}/pub-args")"; fi
} >"${W}/out/case-warmup-published.txt"

# ---- TLS for both registries: one CA, one certificate for localhost.
(
  cd "${W}/certs"
  openssl req -x509 -newkey rsa:2048 -nodes -keyout ca.key -out ca.crt -days 2 -subj /CN=ppc-ca >/dev/null 2>&1
  openssl req -newkey rsa:2048 -nodes -keyout tls.key -out tls.csr -subj /CN=localhost >/dev/null 2>&1
  printf 'subjectAltName=DNS:localhost,IP:127.0.0.1\nbasicConstraints=CA:FALSE\nextendedKeyUsage=serverAuth\n' >ext.cnf
  openssl x509 -req -in tls.csr -CA ca.crt -CAkey ca.key -CAcreateserial -out tls.crt -days 2 -extfile ext.cnf >/dev/null 2>&1
  chmod 0644 tls.key
) || die "openssl could not make the certificates"
for p in 5001 5002; do mkdir -p "${W}/certs.d/localhost:${p}"; cp "${W}/certs/ca.crt" "${W}/certs.d/localhost:${p}/ca.crt"; done

for img in "${REGISTRY_IMAGE}" "${COPIER_IMAGE}"; do "${ENGINE}" pull -q "${img}" >/dev/null || die "cannot pull ${img}"; done
reg() {
  "${ENGINE}" run -d --name "${ID}-$1" "$2" -v "${W}/certs:/certs:ro" \
    -e REGISTRY_HTTP_ADDR="127.0.0.1:$3" -e REGISTRY_HTTP_TLS_CERTIFICATE=/certs/tls.crt -e REGISTRY_HTTP_TLS_KEY=/certs/tls.key \
    "${REGISTRY_IMAGE}" >/dev/null || die "the registry $1 did not start"
}
reg src --network=none 5001
reg dst "--network=container:${ID}-src" 5002
cp "${HERE}/copier.sh" "${W}/copier.sh"
rc=0
"${ENGINE}" run --rm --name "${ID}-cp" --network "container:${ID}-src" -v "${W}:/w" -v "${W}/certs.d:/etc/containers/certs.d:ro" \
  --entrypoint /bin/sh "${COPIER_IMAGE}" /w/copier.sh >"${W}/out/copier.log" 2>&1 || rc=$?
sed 's/^/  | /' "${W}/out/copier.log"
[ "${rc}" -eq 0 ] || say "the copier exited ${rc}"

RES="${DIR}/results.txt"
cat "${W}/out/"case-*.txt >"${RES}" 2>/dev/null || true
echo
echo "── results ──"
if [ -s "${RES}" ]; then cat "${RES}"; else echo "  FAIL — no case wrote a result"; fi
if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
  { echo "### provider-package-copy (hermetic)"; echo; echo '```'; cat "${RES}" 2>/dev/null; echo '```'; } >>"${GITHUB_STEP_SUMMARY}"
fi
if [ "${rc}" -ne 0 ] || [ ! -s "${RES}" ] || grep -q 'FAIL' "${RES}"; then
  grep -h 'level=fatal' "${W}/out/"*.out 2>/dev/null | sort -u | sed 's/^ */  skopeo said: /' | sed -n '1,3p'
  say "FAILED"
  exit 1
fi
say "all cases passed: the warm-up copies each first-party list whole with its pinned skopeo"
