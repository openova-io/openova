#!/bin/sh
# copier.sh - the part of provider-package-copy-test.sh that runs in the copier container (the
# image of the cutover pod, images.kubectl of the chart), in the network namespace of the two
# registries: localhost:5001 (in place of ghcr.io) and localhost:5002 (in place of the parent's
# Harbor). /w holds the publisher's ORAS and the warm-up's pinned skopeo (bin/), the warm-up's copy
# step (warmup-step.sh), its environment (warmup-env.sh) and the trees being warmed (gh*/); each case
# writes /w/out/case-<name>.txt, one "ok" or "FAIL" line per check.
set -u
export PATH="/w/bin:${PATH}"
OUT=/w/out
CA=/w/certs/ca.crt
ACCEPT='application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json'

# Both registries answer /v2/ before anything starts.
for p in 5001 5002; do
  i=0
  until [ "$(curl -s -o /dev/null -w '%{http_code}' --cacert "${CA}" "https://localhost:${p}/v2/")" = 200 ]; do
    i=$((i + 1)); [ "${i}" -lt 60 ] || { echo "FAIL — the registry at localhost:${p} did not answer" >"${OUT}/case-warmup.txt"; exit 1; }
    sleep 1
  done
done

# blob FILE: put FILE into the image layout O by its sha256; prints "sha256:<hex> <size>".
blob() { _h=$(sha256sum <"$1" | awk '{print $1}'); cp "$1" "${O}/blobs/sha256/${_h}"; printf 'sha256:%s %s' "${_h}" "$(wc -c <"$1" | tr -d ' ')"; }

# A first-party list as docker/build-push-action pushes it (catalyst-api:4166721 on 23 Nov 2026):
# an OCI index of one linux/amd64 image and its attestation manifest (platform unknown/unknown,
# one in-toto layer), as an image layout, pushed to the first registry at openova-io/openova/app.
O=/tmp/ppc-buildx
mkdir -p "${O}/blobs/sha256" /tmp/ppc-layers/bx
printf 'a first-party image\n' >/tmp/ppc-layers/bx/hello.txt
tar -C /tmp/ppc-layers/bx -cf /tmp/ppc-layers/bx.tar hello.txt
gzip -n -c /tmp/ppc-layers/bx.tar >/tmp/ppc-layers/bx.tgz
set -- $(blob /tmp/ppc-layers/bx.tgz); ld=$1; ls=$2
printf '{"architecture":"amd64","os":"linux","config":{},"rootfs":{"type":"layers","diff_ids":["sha256:%s"]}}' "$(sha256sum </tmp/ppc-layers/bx.tar | awk '{print $1}')" >/tmp/ppc-layers/bx.cfg
set -- $(blob /tmp/ppc-layers/bx.cfg); cd_=$1; cs=$2
printf '{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"%s","size":%s},"layers":[{"mediaType":"application/vnd.oci.image.layer.v1.tar+gzip","digest":"%s","size":%s}]}' \
  "${cd_}" "${cs}" "${ld}" "${ls}" >/tmp/ppc-layers/bx.man
set -- $(blob /tmp/ppc-layers/bx.man); BX_CHILD=$1; bxs=$2
printf '{"_type":"https://in-toto.io/Statement/v0.1","predicateType":"https://slsa.dev/provenance/v0.2","subject":[{"name":"_","digest":{"sha256":"%s"}}],"predicate":{"buildType":"https://mobyproject.org/buildkit@v1"}}' "${BX_CHILD#sha256:}" >/tmp/ppc-layers/att.json
set -- $(blob /tmp/ppc-layers/att.json); al=$1; als=$2
printf '{"architecture":"unknown","os":"unknown","config":{},"rootfs":{"type":"layers","diff_ids":["%s"]}}' "${al}" >/tmp/ppc-layers/att.cfg
set -- $(blob /tmp/ppc-layers/att.cfg); ac=$1; acs=$2
printf '{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"%s","size":%s},"layers":[{"mediaType":"application/vnd.in-toto+json","digest":"%s","size":%s,"annotations":{"in-toto.io/predicate-type":"https://slsa.dev/provenance/v0.2"}}]}' \
  "${ac}" "${acs}" "${al}" "${als}" >/tmp/ppc-layers/att.man
set -- $(blob /tmp/ppc-layers/att.man)
printf '{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"%s","size":%s,"platform":{"architecture":"amd64","os":"linux"}},{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"%s","size":%s,"annotations":{"vnd.docker.reference.digest":"%s","vnd.docker.reference.type":"attestation-manifest"},"platform":{"architecture":"unknown","os":"unknown"}}]}' \
  "${BX_CHILD}" "${bxs}" "$1" "$2" "${BX_CHILD}" >/tmp/ppc-layers/bx.index
set -- $(blob /tmp/ppc-layers/bx.index); BX_DIGEST=$1
printf '{"schemaVersion":2,"manifests":[{"mediaType":"application/vnd.oci.image.index.v1+json","digest":"%s","size":%s,"annotations":{"org.opencontainers.image.ref.name":"1.0"}}]}' "$1" "$2" >"${O}/index.json"
printf '{"imageLayoutVersion":"1.0.0"}' >"${O}/oci-layout"
oras cp --from-oci-layout "${O}:1.0" localhost:5001/openova-io/openova/app:1.0 --to-ca-file "${CA}" --to-plain-http=false >/dev/null \
  || { echo "FAIL — oras could not push the first-party list" >"${OUT}/case-warmup.txt"; exit 1; }
echo "pushed the first-party list localhost:5001/openova-io/openova/app:1.0 at ${BX_DIGEST} (linux/amd64 child ${BX_CHILD}) with oras $(oras version | sed -n 's/^Version: *//p')"
# The same list is the image the listed Blueprint and the unlisted Blueprint the kit installs pin
# in the tree of case warmup; unpublished:0.21.0 and listed-absent:1.0 are never pushed.
for r in listed-app kit-app; do
  oras cp --from-oci-layout "${O}:1.0" "localhost:5001/openova-io/openova/${r}:1.0" --to-ca-file "${CA}" --to-plain-http=false >/dev/null \
    || { echo "FAIL — oras could not push the first-party list as ${r}:1.0" >"${OUT}/case-warmup.txt"; exit 1; }
done

# get REGISTRY KIND REPO REF FILE: one GET of the distribution API; prints the sha256 of the body.
get() {
  curl -fsS --cacert "${CA}" -H "Accept: ${ACCEPT}" -o "$5" "https://localhost:$1/v2/$3/$2/$4" 2>/dev/null || { : >"$5"; echo none; return 0; }
  echo "sha256:$(sha256sum <"$5" | awk '{print $1}')"
}
# same KIND SRCREPO DSTREPO REF: the document or blob is at the destination with the origin's bytes.
same() {
  s=$(get 5001 "$1" "$2" "$4" /tmp/ppc.s); d=$(get 5002 "$1" "$3" "$4" /tmp/ppc.d)
  if [ "${s}" != none ] && [ "${s}" = "${d}" ] && cmp -s /tmp/ppc.s /tmp/ppc.d; then return 0; fi
  echo "    $1 $4: origin ${s}, destination ${d}"; return 1
}
# judge LABEL SRCREPO DSTREPO TAG DIGEST: the tag serves the digest; the list, every entry and
# every blob of every entry are at the destination with the origin's digests and bytes.
judge() {
  tag=$(get 5002 manifests "$3" "$4" /tmp/ppc.t)
  ok=1; [ "${tag}" = "$5" ] || { ok=0; echo "    the tag $3:$4 serves ${tag}, want $5"; }
  same manifests "$2" "$3" "$5" || ok=0
  get 5001 manifests "$2" "$5" /tmp/ppc.i >/dev/null
  nm=0; nb=0
  for m in $(jq -r '.manifests[].digest' /tmp/ppc.i); do
    same manifests "$2" "$3" "${m}" || ok=0
    get 5001 manifests "$2" "${m}" /tmp/ppc.m >/dev/null
    for b in $(jq -r '.config.digest, .layers[].digest' /tmp/ppc.m); do same blobs "$2" "$3" "${b}" || ok=0; nb=$((nb + 1)); done
    nm=$((nm + 1))
  done
  if [ "${ok}" = 1 ] && [ "${nm}" -gt 0 ] && [ "${nb}" -gt 0 ]; then
    echo "ok   — $1: $3:$4 serves $5; the list and its ${nm} manifest(s) and ${nb} blob(s) have the origin's digests and bytes"
  else
    echo "FAIL — $1: $3:$4 is not in the destination as published"
  fi
}

echo "── case warmup: the warm-up's copy step, run as written, copies a first-party list from ghcr.io whole ──"
# A skopeo first on PATH sends every docker://ghcr.io/ reference to the first registry and runs the
# warm-up's pinned skopeo (/w/bin/skopeo, the file its install step fetched). The step runs in
# /w/gh, the ref being warmed (its list names app:1.0); /w/rt is the RUNNER_TEMP the install step
# wrote the values pins reader to.
mkdir -p /tmp/ppc-warmup-stub
cat >/tmp/ppc-warmup-stub/skopeo <<'STUB'
#!/bin/sh
for a in "$@"; do case "${a}" in docker://ghcr.io/*) a="docker://localhost:5001/${a#docker://ghcr.io/}" ;; esac; set -- "$@" "${a}"; shift; done
exec /w/bin/skopeo "$@"
STUB
chmod +x /tmp/ppc-warmup-stub/skopeo
warmup_step() { (cd "$1" && . /w/warmup-env.sh && PATH="/tmp/ppc-warmup-stub:${PATH}" bash --noprofile --norc -eo pipefail /w/warmup-step.sh); }
rc=0
warmup_step /w/gh >"${OUT}/warmup.out" 2>&1 || rc=$?
cat /tmp/warmup-copies/*.log >>"${OUT}/warmup.out" 2>/dev/null
sed 's/^/    /' "${OUT}/warmup.out"
{
  if [ "${rc}" -eq 0 ] && ls /tmp/warmup-copies/*.ok >/dev/null 2>&1; then echo "ok   — warmup: the copy step exits 0 and marks the image ok"
  else echo "FAIL — warmup: the copy step exits ${rc}, $(cat /tmp/warmup-copies/*.fail 2>/dev/null || echo 'no .ok')"; fi
  judge warmup openova-io/openova/app openova-io/openova/app 1.0 "${BX_DIGEST}"
  # The component pins of the tree: the listed Blueprint's and that of the unlisted Blueprint the
  # kit installs are copied; the unlisted Blueprint nothing installs contributes no image.
  for r in listed-app kit-app; do
    if [ -e "/tmp/warmup-copies/ghcr.io_openova-io_openova_${r}_1.0.ok" ]; then echo "ok   — warmup: the component pin ${r}:1.0 is in the list and copied"
    else echo "FAIL — warmup: the component pin ${r}:1.0 was not copied ($(ls /tmp/warmup-copies/ 2>/dev/null | tr '\n' ' ')): a listed Blueprint and one the kit installs keep their images"; fi
  done
  if grep -q 'queue ghcr.io/openova-io/openova/unpublished:' "${OUT}/warmup.out"; then echo "FAIL — warmup: the image unpublished:0.21.0 of bp-unlisted, unlisted in the catalogue seed and installed by no HelmRelease of the kit, is in the list"
  else echo "ok   — warmup: the image of bp-unlisted, unlisted in the catalogue seed and installed by no HelmRelease of the kit, is not in the list"; fi
} >"${OUT}/case-warmup.txt" 2>&1

echo "── case warmup-fail: a copy that fails fails the copy step (its list names an image ghcr does not have) ──"
frc=0
warmup_step /w/gh-fail >"${OUT}/warmup-fail.out" 2>&1 || frc=$?
sed 's/^/    /' "${OUT}/warmup-fail.out"
if [ "${frc}" -ne 0 ] && ls /tmp/warmup-copies/*absent*.fail >/dev/null 2>&1; then
  echo "ok   — warmup-fail: the copy of absent:1.0 is marked failed and the step exits ${frc}" >"${OUT}/case-warmup-fail.txt"
else
  echo "FAIL — warmup-fail: the step exits ${frc} with $(ls /tmp/warmup-copies/ 2>/dev/null | tr '\n' ' '): a copy that fails must fail the warm-up job" >"${OUT}/case-warmup-fail.txt"
fi

echo "── case warmup-listed: the missing image of a listed Blueprint still fails the copy step ──"
lrc=0
warmup_step /w/gh-listed >"${OUT}/warmup-listed.out" 2>&1 || lrc=$?
sed 's/^/    /' "${OUT}/warmup-listed.out"
{
  if [ "${lrc}" -ne 0 ] && [ -e /tmp/warmup-copies/ghcr.io_openova-io_openova_listed-absent_1.0.fail ]; then
    echo "ok   — warmup-listed: the copy of listed-absent:1.0, the pin of a listed Blueprint, is marked failed and the step exits ${lrc}"
  else echo "FAIL — warmup-listed: the step exits ${lrc} with $(ls /tmp/warmup-copies/ 2>/dev/null | tr '\n' ' '): the missing image of a listed Blueprint must fail the warm-up job"; fi
  if grep -q 'queue ghcr.io/openova-io/openova/unpublished:' "${OUT}/warmup-listed.out"; then echo "FAIL — warmup-listed: the image of the unlisted bp-unlisted is in the list"
  else echo "ok   — warmup-listed: the image of the unlisted bp-unlisted is not in the list"; fi
} >"${OUT}/case-warmup-listed.txt"

echo "── case warmup-control: skopeo at its default, the warm-up's copy before 24 Nov 2026, writes the child ──"
crc=0
/w/bin/skopeo copy --insecure-policy docker://localhost:5001/openova-io/openova/app:1.0 docker://localhost:5002/warmup-control/app:1.0 >"${OUT}/warmup-control.out" 2>&1 || crc=$?
sed 's/^/    /' "${OUT}/warmup-control.out"
tag=$(get 5002 manifests warmup-control/app 1.0 /tmp/ppc.wc)
if [ "${crc}" -eq 0 ] && [ "${tag}" = "${BX_CHILD}" ] && [ "${tag}" != "${BX_DIGEST}" ]; then
  echo "ok   — warmup-control: skopeo at its default writes the linux/amd64 child ${tag} under the tag, not the list ${BX_DIGEST}: one tag, two digests" >"${OUT}/case-warmup-control.txt"
else
  echo "FAIL — warmup-control: skopeo at its default exited ${crc} and the tag serves ${tag} (child ${BX_CHILD}, list ${BX_DIGEST}): this test cannot see the defect" >"${OUT}/case-warmup-control.txt"
fi
exit 0
