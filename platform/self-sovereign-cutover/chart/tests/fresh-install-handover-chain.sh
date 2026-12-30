#!/usr/bin/env bash
# #7900 — four defects of the hand-over chain that a fresh two-region
# installation met on 15 November 2026. Each case below fails on the tree
# before the repair: it either EXECUTES the shell the chart renders, with
# stubbed tools, or reads the render of the kit slot's own values.
#
#   D6   the chart shipped a Helm hook that waited for the hand-over, so the
#        first phase waited 900 s for it on every fresh installation.
#   D10  step 03 pushed before CoreDNS served the registry pin: its readiness
#        probe took a 401 over the public path for ready.
#   D11  the follower legs followed the database-pair flag, which flips after
#        the first step has been stamped.
#   D16  the hold denied a region's Envoy the backends in the other region, and
#        the survival window never asked the front door.
#
# Usage: bash tests/fresh-install-handover-chain.sh [CHART_DIR]
# REPO_ROOT (env) overrides where clusters/ is read from.
set -uo pipefail

CHART_DIR="${1:-$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")/.." && pwd)}"
CHART_DIR="$(cd "${CHART_DIR}" && pwd)"
REPO_ROOT="${REPO_ROOT:-$(cd "${CHART_DIR}/../../.." && pwd)}"
SLOT="${REPO_ROOT}/clusters/_template/bootstrap-kit/06a-bp-self-sovereign-cutover.yaml"
FQDN="sov.example.test"
TMP="$(mktemp -d)"
trap 'rm -rf "${TMP}"' EXIT
FAILURES=0
fail() { echo "  FAIL — $*"; FAILURES=$((FAILURES + 1)); }
pass() { echo "  ok   — $*"; }
has()  { grep -qF -- "$1" "$2"; }

render() { # $1 = outfile, rest = helm arguments
  local out="$1"; shift
  helm template ssc "${CHART_DIR}" --set sovereign.fqdn="${FQDN}" "$@" >"${out}" 2>"${TMP}/render.err" || {
    echo "helm template failed ($*):"; cat "${TMP}/render.err"; exit 1
  }
}

# extract <render> <outdir>: one file per step script (<stepName>.sh) and one
# per key of the two follower script ConfigMaps.
extract() {
  mkdir -p "$2"
  python3 - "$1" "$2" <<'PY'
import sys, yaml
render, out = sys.argv[1], sys.argv[2]
for d in yaml.safe_load_all(open(render)):
    if not d or d.get("kind") != "ConfigMap":
        continue
    data = d.get("data") or {}
    name = d["metadata"]["name"]
    step = data.get("stepName")
    if step:
        if "run.sh" in data:
            open(f"{out}/{step}.sh", "w").write(data["run.sh"])
        elif "podSpec" in data:
            spec = yaml.safe_load(data["podSpec"])
            open(f"{out}/{step}.sh", "w").write(spec["containers"][0]["args"][0])
            open(f"{out}/{step}.podspec.yaml", "w").write(data["podSpec"])
    if name == "cutover-secondary-harbor-prewarm-script":
        for k, v in data.items():
            open(f"{out}/{name}.{k}", "w").write(v)
PY
}

# fn <script> <name>: print the shell function <name> (column-0 definition).
fn() { awk -v n="$2" '$0 ~ "^"n"\\(\\) \\{" {f=1} f {print} f && (/^\}$/ || $0 ~ "^"n"\\(\\) \\{.*\\}$") {exit}' "$1"; }

render "${TMP}/single.yaml"
render "${TMP}/two.yaml" --set secondaryRegions.replicaRegion=hw-x-b-rtz-prod
extract "${TMP}/single.yaml" "${TMP}/single"
extract "${TMP}/two.yaml" "${TMP}/two"
for f in harbor-prewarm egress-block-test; do
  [ -s "${TMP}/single/${f}.sh" ] || { echo "FAIL: could not extract the ${f} step script from the render"; exit 1; }
done

# ───────────────────────────────────────────────────────────────────────── D6
echo "[fresh-install] D6: nothing in the chart can make Helm wait for the hand-over"
d6_bad=0
for v in single two; do
  if grep -Eq '^[[:space:]]*"?helm\.sh/hook[-a-z]*"?:' "${TMP}/${v}.yaml"; then
    d6_bad=1
    fail "the ${v}-region render carries a helm.sh/hook annotation: Helm waits for a hook even with disableWait"
  fi
  if grep -q -e 'HANDOVER_WAIT_SECONDS' -e '/api/v1/internal/cutover/trigger' "${TMP}/${v}.yaml"; then
    d6_bad=1
    fail "the ${v}-region render still polls the cutover trigger until the hand-over"
  fi
done
[ "${d6_bad}" = 0 ] && pass "no Helm hook and no hand-over poll in the single-region and the two-region render"
if ls "${CHART_DIR}/templates" | grep 'auto-trigger' >/dev/null; then
  fail "templates/ still holds an auto-trigger template"
else
  pass "templates/ holds no auto-trigger template"
fi

# ──────────────────────────────────────────────────────────────────────── D11
echo "[fresh-install] D11: the kit slot switches the follower legs on at installation time, without the database-pair flag"
# The slot's own values, substituted the way Flux postBuild does it, for the
# variables a region carries at INSTALLATION time: SOVEREIGN_REPLICA_REGION is
# set on a two-region Sovereign, SOVEREIGN_ENABLE_CNPG_PAIR is not set yet.
slot_values() { # $1 = replica region ("" = single region), $2 = outfile
  python3 - "${SLOT}" "$1" "$2" <<'PY'
import re, sys, yaml
slot, replica, out = sys.argv[1], sys.argv[2], sys.argv[3]
env = {"SOVEREIGN_REPLICA_REGION": replica, "SOVEREIGN_FQDN": "sov.example.test"}
text = open(slot).read()
pat = re.compile(r"\$\{([A-Za-z_][A-Za-z0-9_]*)(?:(:[-=]|[-=])([^${}]*))?\}")
def sub(m):
    name, op, default = m.group(1), m.group(2), m.group(3)
    val = env.get(name)
    if op and (val is None or (op.startswith(":") and val == "")):
        return default or ""
    return val if val is not None else ""
for _ in range(8):
    new = pat.sub(sub, text)
    if new == text:
        break
    text = new
for d in yaml.safe_load_all(text):
    if d and d.get("kind") == "HelmRelease":
        yaml.safe_dump(d["spec"].get("values") or {}, open(out, "w"))
        break
else:
    sys.exit("no HelmRelease in the slot")
PY
}
if [ ! -f "${SLOT}" ]; then
  fail "the kit slot ${SLOT} is missing"
else
  slot_values "hw-x-b-rtz-prod" "${TMP}/slot-two.values.yaml" || fail "could not read the slot's values (two regions)"
  slot_values "" "${TMP}/slot-single.values.yaml" || fail "could not read the slot's values (single region)"
  render "${TMP}/slot-two.yaml" -f "${TMP}/slot-two.values.yaml"
  render "${TMP}/slot-single.yaml" -f "${TMP}/slot-single.values.yaml"
  extract "${TMP}/slot-two.yaml" "${TMP}/slot-two"
  extract "${TMP}/slot-single.yaml" "${TMP}/slot-single"
  if python3 -c 'import sys,yaml; v=yaml.safe_load(open(sys.argv[1])); s=v["secondaryRegions"]; sys.exit(0 if s.get("prewarmSecondaryHarbor") is False else 1)' "${TMP}/slot-two.values.yaml"; then
    pass "precondition: at installation time the slot's database-pair flag is false (the pair is not on yet)"
  else
    fail "precondition lost: the slot's database-pair flag is not false at installation time, so this case no longer shows the race"
  fi
  if has '#6764 secondary-region Harbor prewarm leg' "${TMP}/slot-two/harbor-prewarm.sh" \
     && [ -s "${TMP}/slot-two/cutover-secondary-harbor-prewarm-script.secondary-harbor-prewarm.sh" ]; then
    pass "two regions, pair flag unset: step 03's follower leg and its follower script ConfigMap are rendered"
  else
    fail "two regions, pair flag unset: step 03's follower leg or a follower script ConfigMap is missing"
  fi
  if has 'secondary-region Harbor prewarm leg' "${TMP}/slot-single/harbor-prewarm.sh" \
     || [ -e "${TMP}/slot-single/cutover-secondary-harbor-prewarm-script.secondary-harbor-prewarm.sh" ]; then
    fail "single region: a follower leg is rendered"
  else
    pass "single region (empty replica region): no follower leg is rendered"
  fi
fi

# ──────────────────────────────────────────────────────────────────────── D10
S03="${TMP}/single/harbor-prewarm.sh"

echo "[fresh-install] D10: step 03 does not push before its own pod resolves the registry pin"
# run_probe <script> <pin variable assignment> — runs the REAL readiness loop.
# getent answers a public address twice, then the pinned one; curl always
# answers 401 (the public path answers 401 too, which is what hid the race).
run_probe() {
  awk '/^_pr_ok=0$/ {f=1} f && /^if \[ "\$\{_pr_ok\}" != "1" \]; then$/ {exit} f {print}' "$1" >"${TMP}/probe.sh"
  grep -q '_pr_code=' "${TMP}/probe.sh" || { echo "noslice"; return; }
  (
    set -eu
    HARBOR_HOST="registry.${FQDN}"
    eval "$2"
    : >"${TMP}/probe.n"
    curl() { printf '401'; }
    sleep() { :; }
    seq() { command seq 1 6; }
    getent() {
      echo x >>"${TMP}/probe.n"
      if [ "$(wc -l <"${TMP}/probe.n")" -le 2 ]; then echo "203.0.113.59  STREAM registry.${FQDN}"; else echo "10.96.22.235  STREAM registry.${FQDN}"; fi
    }
    # shellcheck source=/dev/null
    . "${TMP}/probe.sh" >/dev/null
    echo "${_pr_ok}:${_pr_i}"
  ) 2>&1 | tail -1
}
r=$(run_probe "${S03}" '_pin_ips="10.96.22.234 10.96.22.235"')
[ "${r}" = "1:3" ] && pass "primary: ready at the third probe, the first one whose lookup returns the pinned address (not at the first 401)" \
  || fail "primary: the readiness loop ended '${r}' (wanted ready at probe 3): a 401 over the public path counts as ready before CoreDNS serves the pin"
r=$(run_probe "${S03}" 'unset _pin_ips')
[ "${r}" = "1:1" ] && pass "primary, pin switched off: ready at the first 401, as before" || fail "primary, pin switched off: the readiness loop ended '${r}' (wanted 1:1)"
SEC="${TMP}/two/cutover-secondary-harbor-prewarm-script.secondary-harbor-prewarm.sh"
r=$(run_probe "${SEC}" 'REGISTRY_PIN_IP="10.96.22.235 10.96.22.234"')
[ "${r}" = "1:3" ] && pass "follower Job: ready only when its pod resolves the pinned address" \
  || fail "follower Job: the readiness loop ended '${r}' (wanted ready at probe 3)"
r=$(run_probe "${SEC}" 'REGISTRY_PIN_IP=')
[ "${r}" = "1:1" ] && pass "follower Job, no pin address handed over: ready at the first 401, as before" || fail "follower Job, no pin address: the readiness loop ended '${r}' (wanted 1:1)"
if has 'value: "__REGISTRY_PIN_IP__"' "${TMP}/two/cutover-secondary-harbor-prewarm-script.secondary-harbor-prewarm-job.yaml" \
   && has 's/__REGISTRY_PIN_IP__/${_pin_ips:-}/g' "${TMP}/two/harbor-prewarm.sh"; then
  pass "the primary leg hands the follower Job the address it pinned"
else
  fail "the follower Job never receives the pinned address (placeholder or its substitution is missing)"
fi

# ──────────────────────────────────────────────────────────────────────── D16
echo "[fresh-install] D16: the hold lets in-mesh traffic through in every region"
S08="${TMP}/two/egress-block-test.sh"
# The default-deny manifest writer and the secondary extension, as rendered.
awk '/^    \{$/ && !d {f=1} f {print} f && /^    \} >\/work\/egress-deny\.yaml$/ {d=1; exit}' "${S08}" >"${TMP}/hold.sh"
awk '/^  cp \/work\/egress-deny-common\.yaml \/work\/egress-deny-secondary\.yaml$/ {f=1} f {print} f && /^  fi$/ {exit}' "${S08}" >"${TMP}/hold-sec.sh"
grep -q 'kind: CiliumClusterwideNetworkPolicy' "${TMP}/hold.sh" || fail "could not slice the hold manifest writer out of the rendered step-08 script"
grep -q 'egress-deny-secondary.yaml' "${TMP}/hold-sec.sh" || fail "could not slice the secondary hold extension out of the rendered step-08 script"
mkdir -p "${TMP}/work"
(
  set -eu
  ALLOW_CIDRS="10.42.0.0/16 10.96.0.0/12"; SECONDARY_EXTRA_ALLOW_CIDRS=""
  DEFAULT_DENY_EGRESS=true; SOVEREIGN_FQDN="${FQDN}"; LOCAL_REGISTRY_HOST="registry.${FQDN}"
  FRONT_DOOR_HOSTS="console"
  getent() { case "$2" in "console.${FQDN}") echo "203.0.113.3 STREAM x" ;; "registry.${FQDN}"|"gitea.${FQDN}") echo "203.0.113.59 STREAM x" ;; esac; }
  # shellcheck source=/dev/null
  . <(sed "s#/work/#${TMP}/work/#g" "${TMP}/hold.sh")
  cp "${TMP}/work/egress-deny.yaml" "${TMP}/work/egress-deny-common.yaml"
  # shellcheck source=/dev/null
  . <(sed "s#/work/#${TMP}/work/#g" "${TMP}/hold-sec.sh")
) >"${TMP}/hold.out" 2>&1 || fail "the hold manifest writer failed: $(tail -3 "${TMP}/hold.out")"
for m in egress-deny egress-deny-secondary; do
  verdict=$(python3 - "${TMP}/work/${m}.yaml" <<'PY' 2>&1
import sys, yaml
try:
    d = yaml.safe_load(open(sys.argv[1]))
    rules = d["spec"]["egress"]
except Exception as e:
    print(f"unreadable: {e}"); sys.exit(0)
problems = []
mesh = False
for r in rules:
    for sel in r.get("toEndpoints", []) or []:
        if not sel:
            problems.append("toEndpoints [{}] selects the LOCAL cluster only")
        for e in (sel or {}).get("matchExpressions", []) or []:
            if e.get("key") == "io.cilium.k8s.policy.cluster" and e.get("operator") == "Exists" and not (sel or {}).get("matchLabels"):
                mesh = True
if not mesh:
    problems.append("no rule selects the endpoints of every cluster of the mesh (io.cilium.k8s.policy.cluster Exists)")
door = [r for r in rules if "203.0.113.3/32" in (r.get("toCIDR") or [])]
if not door:
    problems.append("the front door's own address is not opened, so the window cannot sample it")
for r in door:
    ports = [(p.get("port"), p.get("protocol")) for tp in (r.get("toPorts") or []) for p in tp.get("ports", [])]
    if ports != [("443", "TCP")]:
        problems.append(f"the front door is opened on {ports}, not on 443/TCP only")
print("; ".join(problems) if problems else "ok")
PY
)
  [ "${verdict}" = "ok" ] && pass "${m}.yaml: in-mesh endpoints of every cluster are allowed, no local-only selector, the front door is open on 443 only" \
    || fail "${m}.yaml: ${verdict}"
done

echo "[fresh-install] D16: the survival window asks the front door"
awk '/# front-door-sample BEGIN/ {f=1} f {print} /# front-door-sample END/ {exit}' "${S08}" >"${TMP}/door-fn.sh"
awk '/^FRONT_DOOR_JUDGED=""$/ {f=1} f {print} f && /^fi$/ {exit}' "${S08}" >"${TMP}/door-base.sh"
awk '/^  if \[ -n "\$\{FRONT_DOOR_JUDGED\}" \]; then$/ {f=1} f {print} f && /^  fi$/ {exit}' "${S08}" >"${TMP}/door-window.sh"
if ! grep -q 'front_door_bad()' "${TMP}/door-fn.sh" || ! grep -q 'fd_base=' "${TMP}/door-base.sh" || ! grep -q 'new_failures=' "${TMP}/door-window.sh"; then
  fail "the rendered step-08 script has no front-door sample (function, pre-hold baseline or window check missing)"
else
  # run_door <codes before the hold> <codes in the window>: one code per request.
  run_door() {
    (
      set -eu
      FRONT_DOOR_HOSTS="${3-console}"; FRONT_DOOR_SAMPLES=4; SOVEREIGN_FQDN="${FQDN}"
      echo "$1" | tr ' ' '\n' >"${TMP}/door.codes"
      curl() { local c; c=$(sed -n 1p "${TMP}/door.codes"); sed -i 1d "${TMP}/door.codes"; printf '%s' "${c}"; }
      start=$(date +%s); new_failures=0
      # shellcheck source=/dev/null
      . "${TMP}/door-fn.sh"
      # shellcheck source=/dev/null
      . "${TMP}/door-base.sh" >/dev/null
      echo "$2" | tr ' ' '\n' >"${TMP}/door.codes"
      # shellcheck source=/dev/null
      . "${TMP}/door-window.sh" >"${TMP}/door.out"
      echo "${FRONT_DOOR_JUDGED:-no}:${new_failures}"
    ) 2>&1 | tail -1
  }
  r=$(run_door "200 200 200 200" "200 403 200 403")
  if [ "${r}" = "yes:1" ] && grep -q 'console=403 console=403' "${TMP}/door.out"; then
    pass "clean before the hold, half of the requests 403 in the window: counted as a regression, with the answers named"
  else
    fail "clean before the hold, half 403 in the window: verdict '${r}' (wanted yes:1)"
  fi
  r=$(run_door "200 302 200 200" "200 200 302 200")
  [ "${r}" = "yes:0" ] && pass "clean before and in the window (2xx and 3xx): no regression" || fail "clean door: verdict '${r}' (wanted yes:0)"
  r=$(run_door "200 000 200 200" "403 403 403 403")
  [ "${r}" = "no:0" ] && pass "not clean before the hold: the door is not judged, and the step says so instead of passing it" || fail "unclean baseline: verdict '${r}' (wanted no:0)"
  r=$(run_door "200 200 200 200" "200 000 200 200")
  [ "${r}" = "yes:1" ] && pass "a request without an answer in the window counts as a regression" || fail "unanswered request in the window: verdict '${r}' (wanted yes:1)"
  r=$(run_door "" "" "")
  [ "${r}" = "no:0" ] && pass "no host configured: not judged" || fail "no host configured: verdict '${r}' (wanted no:0)"
fi
if [ "$(grep -c 'front-door-sample BEGIN' "${TMP}/single/egress-block-test.sh")" = 1 ] && has 'name: FRONT_DOOR_HOSTS' "${TMP}/single/egress-block-test.podspec.yaml"; then
  pass "the sample is part of the step in a single-region render too"
else
  fail "the single-region render has no front-door sample"
fi

for f in "${TMP}/single"/*.sh "${TMP}/two"/*.sh; do
  sh -n "${f}" 2>"${TMP}/syntax.err" || fail "$(basename "${f}") does not parse as POSIX sh: $(head -2 "${TMP}/syntax.err")"
done

echo
if [ "${FAILURES}" -gt 0 ]; then
  echo "[fresh-install] FAILURES=${FAILURES}"; exit 1
fi
echo "[fresh-install] all cases passed"
