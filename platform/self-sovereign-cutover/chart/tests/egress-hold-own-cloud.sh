#!/usr/bin/env bash
# SOV-679: the hold of each region leaves open that region's OWN cloud.
#
# The step wrote one hold, with the first region's cloud API in it, and applied
# it in every region: a region on another cloud could neither attach a disk nor
# archive a database while the hold lasted. This test runs the rendered blocks
# of the step for a Sovereign with one region on each of two clouds and reads
# what each region is given. What an opening holds for each cloud is judged
# with the packs' own variables by core/cmd/sovereign-ops/internal/cloudopening.
set -uo pipefail

CHART_DIR="$(cd "$(dirname "$0")/.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "${TMP}"' EXIT
FAILURES=0
fail() { echo "  FAIL - $*"; FAILURES=$((FAILURES + 1)); }
pass() { echo "  ok   - $*"; }

helm template ssc "${CHART_DIR}" --set sovereign.fqdn=alpha.example.org \
  --show-only templates/08-egress-block-test-job.yaml >"${TMP}/render.yaml" || exit 1
yq -r '.data.podSpec' "${TMP}/render.yaml" >"${TMP}/pod.yaml" || exit 1
yq -r '.containers[] | select(.name == "egress-block-test") | .args[0]' "${TMP}/pod.yaml" >"${TMP}/step.sh" || exit 1

# The blocks of the step, in its order. /work and /secondary-kubeconfigs are
# folders of the test, /ops/sovereign-ops a stand-in.
S="${TMP}/step.sh"
{
  awk '/# cloud-opening BEGIN/ {f=1} f {print} /# cloud-opening END/ {exit}' "${S}"
  awk '/^long\(\) \{$/ {f=1} f {print} f && /^\}$/ {exit}' "${S}"
  awk '/# egress-ways BEGIN/ {f=1} f {print} /# egress-ways END/ {exit}' "${S}"
  # The manifest writer of the default-deny branch.
  awk '/^    \{$/ && !d {f=1} f {print} f && /^    \} >\/work\/egress-deny\.yaml$/ {d=1; exit}' "${S}"
  awk '/# cloud-opening-primary BEGIN/ {f=1} f {print} /# cloud-opening-primary END/ {exit}' "${S}"
  echo 'kubectl apply -f /work/egress-deny.yaml'
  # The secondary legs, from the base manifest to the end of the region loop.
  awk '/^  cp \/work\/egress-deny.*\/work\/egress-deny-secondary\.yaml$/ {f=1} f {print} f && /^  done$/ {exit}' "${S}"
} >"${TMP}/blocks.raw"
sed -e "s#/work/#${TMP}/work/#g" -e "s#/ops/sovereign-ops#${TMP}/sovereign-ops#g" \
  -e "s#/secondary-kubeconfigs/#${TMP}/kubeconfigs/#g" "${TMP}/blocks.raw" >"${TMP}/blocks.sh"

mkdir -p "${TMP}/kubeconfigs"
: >"${TMP}/kubeconfigs/second.yaml"
: >"${TMP}/kubeconfigs/third.yaml"

# kubectl keeps what each region is given, by its kubeconfig.
cat >"${TMP}/kubectl" <<'EOF'
#!/usr/bin/env bash
region=primary; file=""; apply=""
while [ $# -gt 0 ]; do
  case "$1" in
    --kubeconfig) region=$(basename "$2" .yaml); shift ;;
    apply) apply=yes ;;
    -f) file=$2; shift ;;
  esac
  shift
done
[ -z "${apply}" ] || cp "${file}" "${GIVEN}/${region}.yaml"
EOF
cat >"${TMP}/sovereign-ops" <<'EOF'
#!/usr/bin/env bash
if [ -n "${REFUSED:-}" ]; then
  echo '{"command":"cloud-opening","result":"failed","evidence":[],"error":"region second (eu-x): its variables name no cloud API"}'
  exit 1
fi
# The ways out of other policies: tests/egress-hold-is-true.sh.
if [ "$1" = egress-ways ]; then echo '{"command":"egress-ways","result":"success","evidence":["port-53-everywhere"],"error":""}'; exit 0; fi
out=""
while [ $# -gt 0 ]; do
  [ "$1" != "--out" ] || out=$2
  shift
done
mkdir -p "${out}"
echo '    - {"toFQDNs":[{"matchPattern":"*.region-a.first.example"}],"toPorts":[{"ports":[{"port":"443","protocol":"TCP"}]}]}' >"${out}/primary.yaml"
echo '    - {"toCIDR":["198.51.100.0/24"]}' >"${out}/second.yaml"
: >"${out}/third.yaml"
echo '{"command":"cloud-opening","result":"success","evidence":["region primary: 1 rules open its own cloud"],"error":""}'
EOF
chmod +x "${TMP}/kubectl" "${TMP}/sovereign-ops"

cat >"${TMP}/run.sh" <<'EOF'
set -eu
step_fail() { echo "STEP_FAIL: $1"; exit 1; }
secondary_policy_teardown() { :; }
status_record() { :; }
RUN_ID=1; POLICY_APPLIED=yes
getent() { :; }
ENFORCE_CIDR_BLOCK=true; DEFAULT_DENY_EGRESS=true
ALLOW_CIDRS="10.40.0.0/13 10.96.0.0/12"; SECONDARY_EXTRA_ALLOW_CIDRS="192.0.2.0/24"
FRONT_DOOR_HOSTS="console"; SOVEREIGN_FQDN=alpha.example.org; LOCAL_REGISTRY_HOST=registry.alpha.example.org
SECONDARY_POLICY_APPLIED=""
EOF
cat "${TMP}/blocks.sh" >>"${TMP}/run.sh"

run() {
  rm -rf "${TMP}/work" "${TMP}/given"
  mkdir -p "${TMP}/work" "${TMP}/given"
  PATH="${TMP}:${PATH}" GIVEN="${TMP}/given" REFUSED="${1:-}" bash "${TMP}/run.sh" >"${TMP}/out" 2>&1
}

# rules <region>: what the region's hold names beyond the Sovereign's own.
rules() {
  yq -o=json '.spec.egress' "${TMP}/given/$1.yaml" 2>/dev/null \
    | jq -c '[.[] | (.toFQDNs // [])[].matchPattern, ((.toCIDR // [])[] | select(startswith("10.") | not))]'
}
expect() {
  local got
  got=$(rules "$1")
  if [ "${got}" = "$2" ]; then pass "$3"; else fail "$3: region $1 is given '${got}', want '$2'"; fi
}

if run; then pass "the blocks of the step run"; else fail "the blocks of the step do not run: $(tail -3 "${TMP}/out")"; fi
expect primary '["*.region-a.first.example"]' "the first region's hold opens the first cloud and no other"
expect second '["192.0.2.0/24","198.51.100.0/24"]' "the second region's hold opens its own cloud and not the first's"
expect third '["192.0.2.0/24"]' "a region whose cloud has no API is given no opening, and none of another region's"
for r in primary second third; do
  if [ "$(yq -r '.spec.enableDefaultDeny.egress' "${TMP}/given/${r}.yaml" 2>/dev/null)" = "true" ] \
    && [ "$(yq -o=json '.spec.egress' "${TMP}/given/${r}.yaml" | jq '[.[].toPorts[]?.ports[]? | select(.port == "53")] | length')" = 2 ]; then
    pass "region ${r}: still the default-deny hold, with its own rules whole"
  else
    fail "region ${r}: the manifest is not the default-deny hold"
  fi
done

if run yes; then fail "the step goes on although a region names no cloud API"; else pass "a region without a cloud API fails the step"; fi
if grep -q '^STEP_FAIL: .*region second (eu-x): its variables name no cloud API$' "${TMP}/out"; then
  pass "the step names that region"
else
  fail "the step does not name the region: $(tail -3 "${TMP}/out")"
fi
if [ -z "$(ls "${TMP}/given")" ]; then pass "no region was put under the hold"; else fail "a hold was applied: $(ls "${TMP}/given")"; fi

# The order in the step itself: the openings are known before the first apply.
before=$(grep -n '# cloud-opening END' "${S}" | cut -d: -f1)
apply=$(grep -n 'kubectl apply -f /work/egress-deny.yaml' "${S}" | sed -n 1p | cut -d: -f1)
if [ -n "${before}" ] && [ -n "${apply}" ] && [ "${before}" -lt "${apply}" ]; then
  pass "the openings are read before the first hold is applied"
else
  fail "the openings are not read before the first hold (${before:-none}, ${apply:-none})"
fi

if [ "${FAILURES}" -gt 0 ]; then echo "RESULT: FAIL (${FAILURES})"; exit 1; fi
echo "RESULT: PASS"
