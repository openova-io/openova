#!/usr/bin/env bash
# SOV-680: nothing opens a way out while the hold stands, and no exit of the
# step leaves a region closed.
#
# Allow rules of several network policies add up, so the step closes with a deny
# what the other policies of a region open (sovereign-ops egress-ways --phase
# close) and reads them again after the apply and in each poll of the window
# (--phase check). What the subcommand decides is tested in Go
# (core/cmd/sovereign-ops/internal/egressways; with the step's own arguments and
# every cloud pack in internal/cloudopening/step_test.go). This test runs the rendered
# blocks of the step, from the first region's apply to the removal of the holds,
# for a Sovereign with two regions. A stub kubectl keeps the hold each region has,
# and it can refuse a delete: then the step fails and names the region (what the
# release itself repeats and reads back is tested in Go with the rest).
#
# Usage: bash tests/egress-hold-is-true.sh [CHART_DIR]
set -uo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "${TMP}"' EXIT
FAILURES=0
fail() { echo "  FAIL - $*"; FAILURES=$((FAILURES + 1)); }
pass() { echo "  ok   - $*"; }

helm template ssc "${CHART_DIR}" --set sovereign.fqdn=alpha.example.org \
  --show-only templates/08-egress-block-test-job.yaml >"${TMP}/render.yaml" || exit 1
yq -r '.data.podSpec' "${TMP}/render.yaml" >"${TMP}/pod.yaml" || exit 1
yq -r '.containers[] | select(.name == "egress-block-test") | .args[0]' "${TMP}/pod.yaml" >"${TMP}/step.sh" || exit 1
S="${TMP}/step.sh"
{
  awk '/^(hold_release|not_ready)\(\) \{$/ {f=1} f {print} f && /^\}$/ {f=0}' "${S}"
  awk '/# hold-guard BEGIN/ {f=1} f {print} /# hold-guard END/ {exit}' "${S}"
  awk '/# egress-ways BEGIN/ {f=1} f {print} /# egress-ways END/ {exit}' "${S}"
  awk '/# cloud-opening-primary BEGIN/ || /^  if \[ -f \/work\/egress-deny\.yaml \]; then$/ {f=1} f && /^else$/ {exit} f {print}' "${S}"
  awk '/# secondary-hold BEGIN/ {f=1} f && /# region-verdict BEGIN/ {exit} f {print}' "${S}"
} >"${TMP}/blocks.raw"
for want in "trap 'hold_release || exit 1; wait' EXIT" 'apply -f /work/egress-deny.yaml' 'extending the deny-egress hold' 'window complete' 'the hold is removed in every region'; do
  grep -qF -- "${want}" "${TMP}/blocks.raw" || { echo "the blocks of the step do not hold '${want}'"; exit 1; }
done

# kubectl keeps each region's hold in live/<region>. FAIL_APPLY=<region>: the
# answer of that apply is lost, the object is there. TERM_APPLY=<region>: the
# Pod is ended in that apply. FAIL_DELETE=<region>: its API refuses every delete.
# SLOW_APPLY=<region>: the object is there and the call takes 40 s.
# With one of the next two, the Flux objects of a region are one that is Ready
# and one that never was.
# FLUX_BAD=<region>.<hr|ks>: a third is not Ready from the second read on.
# FLUX_UNREAD=<region>.<hr|ks>.<n>: the list is not answered from read n on.
# An object over 262144 bytes does not fit the annotation of a client-side apply.
cat >"${TMP}/kubectl" <<'EOF'
#!/usr/bin/env bash
region=primary; verb=""; file=""; hold=""; side=client; flux=""
while [ $# -gt 0 ]; do
  case "$1" in
    --kubeconfig) region=$(basename "$2" .yaml); shift ;;
    --kubeconfig=*) region=$(basename "${1#--kubeconfig=}" .yaml) ;;
    apply|delete|get) verb=$1 ;;
    -f) file=$2; shift ;;
    --server-side) side=server ;;
    cutover-egress-block) hold=yes ;;
    helmreleases.*) flux=hr ;;
    kustomizations.*) flux=ks ;;
  esac
  shift
done
case "${verb}" in
  delete)
    [ "${FAIL_DELETE:-}" != "${region}" ] || { echo "Forbidden" >&2; exit 1; }
    rm -f "${D}/live/${region}"; echo "delete ${region}" >>"${D}/order" ;;
  get)
    if [ -n "${flux}" ] && [ -n "${FLUX_BAD:-}${FLUX_UNREAD:-}" ]; then
      echo read >>"${D}/flux.${region}.${flux}"; n=$(wc -l <"${D}/flux.${region}.${flux}")
      case "${FLUX_UNREAD:-}" in "${region}.${flux}."*) [ "${n}" -lt "${FLUX_UNREAD##*.}" ] || { echo "the server is not reachable" >&2; exit 1; } ;; esac
      echo a/fine=True; echo a/old=False
      [ "${FLUX_BAD:-}" != "${region}.${flux}" ] || [ "${n}" -lt 2 ] || echo a/new=False
      exit 0
    fi
    [ "${flux}" != hr ] || [ ! -f "${D}/notready/${region}" ] || cat "${D}/notready/${region}"
    [ -z "${hold}" ] || [ ! -f "${D}/live/${region}" ] || echo "the hold" ;;
  apply)
    echo "apply ${region}" >>"${D}/order"
    [ "${side}" = server ] || [ "$(wc -c <"${file}")" -le 262144 ] || { echo "metadata.annotations: Too long: may not be more than 262144 bytes" >&2; exit 1; }
    cp "${file}" "${D}/live/${region}"; echo "${region}" >>"${D}/applied"
    [ "${SLOW_APPLY:-}" != "${region}" ] || exec sleep 40
    [ "${TERM_APPLY:-}" != "${region}" ] || kill -TERM "$(cat "${D}/pid")"
    [ "${FAIL_APPLY:-}" != "${region}" ] || { echo "connection lost" >&2; exit 1; } ;;
esac
exit 0
EOF
# egress-ways: a policy that opens a way out is the file late/<region>; it is
# there from the start, or from the first read of the region in the window on
# (late/<region>.window). UNSAID=<region>: Cilium has not said that its hold is
# valid, which only --last asks for. UNSERVED=<region>: its API server does not
# know the hold's kind, which is a release only for a region without --applied.
# The probes of the proof (PROOF_ARGS) take 40 s; asked to stop they clean up for
# 3 s and end with the file cleaned.
cat >"${TMP}/sovereign-ops" <<'EOF'
#!/usr/bin/env bash
echo "$*" >>"${D}/ops"
case "$*" in
  *'--phase hold '*) echo '{"evidence":["2"],"error":""}'; exit 0 ;;
  *'--phase probes '*)
    trap 'kill $!; sleep 3; : >"${D}/cleaned"; exit 1' TERM
    echo probes >>"${D}/order"; sleep 40 & wait $! ;;
esac
[ "$1" = egress-ways ] || { echo '{"evidence":["600"],"error":""}'; exit 0; }
case "$3" in
  release)
    left=""; applied=" ${5:-} "
    for f in primary "${D}"/skc/*.yaml; do
      r=$(basename "${f}" .yaml); set --
      if [ "${UNSERVED:-}" = "${r}" ]; then
        case "${applied}" in *" ${r} "*) left="${left}region ${r}: the hold cannot be read back" ;; esac
        continue
      fi
      [ "${r}" = primary ] || set -- --kubeconfig "${f}"
      kubectl "$@" delete ciliumclusterwidenetworkpolicies.cilium.io cutover-egress-block 2>/dev/null
      [ -z "$(kubectl "$@" get ciliumclusterwidenetworkpolicies.cilium.io cutover-egress-block)" ] || left="${left}region ${r}: the hold is still there"
    done
    [ -z "${left}" ] || { echo '{"result":"failed","evidence":[],"error":"'"${left}"'"}'; exit 1; }
    echo '{"result":"success","evidence":[],"error":""}' ;;
  close)
    [ "${REFUSED:-}" != "$5" ] || { echo '{"result":"failed","evidence":[],"error":"region '"$5"': its network policies cannot be read"}'; exit 1; }
    echo "closed" >>"$7"
    echo '{"result":"success","evidence":["*.'"$5"'.cloud.example port-53-everywhere","Pods on the host network; port 53 of '"$5"'","closed for the hold: origin.example, opened by CiliumNetworkPolicy registry/registry"],"error":""}' ;;
  check)
    for r in $5; do
      grep -qx closed "${D}/live/${r}" 2>/dev/null || { echo '{"result":"failed","evidence":[],"error":"region '"${r}"': the closed hold is not there"}'; exit 1; }
      if [ -f "${D}/late/${r}" ]; then echo '{"result":"failed","evidence":[],"error":"region '"${r}"': NetworkPolicy tools/late opens a way out to 0.0.0.0/0 that the hold does not close"}'; exit 1; fi
      if [ "${UNSAID:-}" = "${r}" ] && [ "${6:-}" = --last ]; then echo '{"result":"failed","evidence":[],"error":"region '"${r}"': Cilium has not said that the hold is valid"}'; exit 1; fi
      [ ! -f "${D}/late/${r}.window" ] || mv "${D}/late/${r}.window" "${D}/late/${r}"
    done
    echo '{"result":"success","evidence":["region '"$5"': no way out"],"error":""}' ;;
  report)
    for r in $7; do
      s=""; [ "${r}" = primary ] || s="_${r}"
      echo "${r}: $(cat "$9/not_proven_${r}.txt"); $(cat "$9/baseline_hr${s}.txt"); $(grep "^${r} (" "$9/ws_not_measured.txt"); door=${11}" >>"${D}/report"
    done
    [ -z "${UNREPORTED:-}" ] || { echo '{"result":"failed","evidence":[],"error":"no list"}'; exit 1; }
    echo '{"result":"success","evidence":[],"error":""}' ;;
esac
EOF
chmod +x "${TMP}/kubectl" "${TMP}/sovereign-ops"

cat >"${TMP}/prelude.sh" <<'EOF'
set -eu
echo $$ >"${D}/pid"
step_fail() { echo "STEP_FAIL: $1"; exit 1; }
status_record() { while [ "$#" -ge 2 ]; do echo "RECORD $1=$2"; shift 2; done; }
ws_regressed() { :; }
getent() { :; }
ENFORCE_CIDR_BLOCK=true; DEFAULT_DENY_EGRESS=true; POLICY_APPLIED=""; RUN_ID=7
SECONDARY_EXTRA_ALLOW_CIDRS=""; SOVEREIGN_FQDN=alpha.example.org; LOCAL_REGISTRY_HOST=registry.alpha.example.org
PROOF_ARGS="${PROOF:-}"; FRONT_DOOR_JUDGED=""; FRONT_DOOR_HOSTS=""; STATUS_CONFIGMAP=status
EOF

# start <case>: a fresh folder for the case.
start() {
  D="${TMP}/$1"; export D
  mkdir -p "${D}/work/cloud-opening" "${D}/live" "${D}/late" "${D}/skc"
  mkdir -p "${D}/notready"
  : >"${D}/skc/second.yaml"; : >"${D}/ops"; : >"${D}/applied"; : >"${D}/order"
  echo base >"${D}/work/egress-deny.yaml"
  : >"${D}/work/cloud-opening/primary.yaml"; : >"${D}/work/cloud-opening/second.yaml"
  sed -e "s#/work/#${D}/work/#g" -e "s#/ops/sovereign-ops#${TMP}/sovereign-ops#g" \
    -e "s#/secondary-kubeconfigs/#${D}/skc/#g" -e "s#^poll_interval=30#poll_interval=${POLL:-1}#" "${TMP}/blocks.raw" >"${D}/blocks.sh"
  { cat "${TMP}/prelude.sh" "${D}/blocks.sh"; echo 'echo "new_failures=${new_failures}"'; } >"${D}/run.sh"
}
# go: the step's shell in the background, as a process of its own that a signal
# reaches alone; ends in its exit code.
go() {
  PATH="${TMP}:${PATH}" DURATION_SECONDS="${DURATION:-2}" sh "${D}/run.sh" >"${D}/out" 2>&1 &
  step=$!
  if [ -n "${TERM_WINDOW:-}" ]; then
    local i=0
    until grep -q 'entering .* survival window' "${D}/out" || [ "${i}" -ge 100 ]; do sleep 0.1; i=$((i + 1)); done
    sleep 1; began=${SECONDS}; kill -TERM "${step}"
  fi
  if [ -n "${TERM_AFTER:-}" ]; then
    local i=0
    until grep -qxF "${TERM_AFTER}" "${D}/order" || [ "${i}" -ge 200 ]; do sleep 0.1; i=$((i + 1)); done
    sleep 1; began=${SECONDS}; kill -TERM "${step}"
    until [ -z "$(ls "${D}/live")" ] || [ $((SECONDS - began)) -ge 60 ]; do sleep 0.1; done
    opened=$((SECONDS - began)); [ ! -f "${D}/cleaned" ] || opened="${opened}, after the program's own clean-up"
  fi
  wait "${step}"; rc=$?
}
released() {
  if [ -z "$(ls "${D}/live")" ] && [ -s "${D}/applied" ]; then pass "$1: no region stays closed"
  else fail "$1: still closed: $(ls "${D}/live" | tr '\n' ' '); applied: $(tr '\n' ' ' <"${D}/applied")"; fi
}
says() { if grep -qF -- "$1" "${D}/out"; then pass "$2"; else fail "$2: $(tail -4 "${D}/out")"; fi; }

echo "1. nothing opens a way out"
start clean; go
if [ "${rc}" = 0 ] && grep -qx 'new_failures=0' "${D}/out"; then pass "the window ends clean"; else fail "rc=${rc}: $(tail -4 "${D}/out")"; fi
released "after the window"
for r in primary second; do
  says "region ${r}: beside the cluster itself, these stay open during the hold: *.${r}.cloud.example port-53-everywhere" "region ${r}: the log lists what stays open"
  says "RECORD step.egress-block-test.region.${r}.stayedOpen=7:*.${r}.cloud.example port-53-everywhere" "region ${r}: the report carries that list"
  says "region ${r}: the hold does not prove: Pods on the host network; port 53 of ${r}" "region ${r}: the log says what the hold does not prove"
  says "RECORD step.egress-block-test.region.${r}.notProven=7:Pods on the host network; port 53 of ${r}" "region ${r}: the report says it too"
  says "region ${r}: closed for the hold: origin.example, opened by CiliumNetworkPolicy registry/registry" "region ${r}: the way out another policy opens is closed and named"
done

echo "2. a policy that comes later, in the window"
for r in primary second; do
  start "late-${r}"; : >"${D}/late/${r}.window"; go
  if [ "${rc}" = 0 ] && ! grep -qx 'new_failures=0' "${D}/out"; then pass "region ${r}: the window counts it"; else fail "region ${r}: rc=${rc}: $(tail -4 "${D}/out")"; fi
  says "region ${r}: NetworkPolicy tools/late opens a way out to 0.0.0.0/0" "region ${r}: the step names the policy"
  if [ "${r}" = primary ]; then f=own_region_failed.txt; w=network-policies; else f=secondary_failed_regions.txt; w=second; fi
  if grep -qx "${w}" "${D}/work/${f}" 2>/dev/null; then pass "region ${r}: its verdict is failed"; else fail "region ${r}: its verdict is not failed"; fi
  released "region ${r}"
done

echo "3. a way out that is open when the hold is applied"
for r in primary second; do
  start "open-${r}"; : >"${D}/late/${r}"; go
  if [ "${rc}" = 1 ]; then pass "region ${r}: the step fails"; else fail "region ${r}: rc=${rc}"; fi
  says "STEP_FAIL: SOV-680: the hold does not close region ${r}: region ${r}: NetworkPolicy tools/late" "region ${r}: the step says why"
  released "region ${r}"
done

echo "4. a region whose policies cannot be read"
start unread; export REFUSED=second; go; unset REFUSED
if [ "${rc}" = 1 ]; then pass "the step fails"; else fail "rc=${rc}"; fi
says "STEP_FAIL: SOV-680: the hold did not begin in region second" "the step names the region"
released "an unread region"

echo "5. an apply whose answer is lost"
for r in primary second; do
  start "lost-${r}"; export FAIL_APPLY=${r}; go; unset FAIL_APPLY
  if [ "${rc}" != 0 ]; then pass "region ${r}: the step fails"; else fail "region ${r}: rc=${rc}"; fi
  released "region ${r}"
done

echo "6. the Pod is ended"
for r in primary second; do
  start "term-${r}"; export TERM_APPLY=${r}; go; unset TERM_APPLY
  if [ "${rc}" = 143 ]; then pass "in the apply of region ${r}: the step ends"; else fail "in the apply of region ${r}: rc=${rc}, the step went on"; fi
  released "in the apply of region ${r}"
done
POLL=20; DURATION=60; start term-window; TERM_WINDOW=yes; go; TERM_WINDOW=""
if [ "${rc}" = 143 ] && [ $((SECONDS - began)) -lt 10 ]; then pass "in the window: the step ends at once"; else fail "in the window: rc=${rc} after $((SECONDS - began)) s"; fi
released "in the window"

POLL=1; DURATION=2
# The grace period of the Pod is 120 s, a program of the step may take longer
# than that: here it takes 40 s, and the network is open within 10.
soon() {
  if [ "${rc}" = 143 ] && [ "${opened%%,*}" -lt 10 ]; then pass "$1: every region is open after ${opened} s"
  else fail "$1: rc=${rc}, every region is open only after ${opened} s"; fi
}
for r in primary second; do
  start "long-apply-${r}"; export SLOW_APPLY=${r}; TERM_AFTER="apply ${r}"; go; unset SLOW_APPLY TERM_AFTER
  soon "in a long apply of region ${r}"; released "in a long apply of region ${r}"
done
start long-probes; export PROOF=--on; TERM_AFTER=probes; go; unset PROOF TERM_AFTER
soon "in the probes"; released "in the probes"
if [ -f "${D}/cleaned" ] && [ "${opened}" = "${opened%%,*}" ]; then pass "in the probes: they clean up after the network is open, and the step waits for them"
else fail "in the probes: cleaned: $(ls "${D}/cleaned" 2>&1), open after ${opened}"; fi

echo "7. a region that refuses the delete"
# still <words>: the refused region is closed, and the step ends red with its name.
still() {
  if [ -f "${D}/live/${r}" ] && [ "${rc}" != 0 ]; then pass "region ${r}, $1: the step fails"; else fail "region ${r}, $1: rc=${rc}, live: $(ls "${D}/live" | tr '\n' ' ')"; fi
  says "RECORD step.egress-block-test.holdLeft=7:region ${r}: the hold is still there" "region ${r}, $1: the report names the region"
}
for r in primary second; do
  start "kept-${r}"; export FAIL_DELETE=${r}; go
  still "before the verdict"
  says "STEP_FAIL: SOV-680: the hold could not be removed, so there is no verdict: region ${r}: the hold is still there" "region ${r}, before the verdict: the step says why"
  start "kept-exit-${r}"; : >"${D}/late/${r}"; go; still "on the way out of a failed step"
  start "kept-term-${r}"; export TERM_APPLY=${r}; go; unset TERM_APPLY; still "when the Pod is ended"
  start "kept-start-${r}"; echo old >"${D}/live/${r}"; go; still "left by an earlier run"
  says "STEP_FAIL: SOV-680: a hold of an earlier run could not be removed: region ${r}" "region ${r}, left by an earlier run: the step says why"
  if [ ! -s "${D}/applied" ]; then pass "region ${r}, left by an earlier run: no region is closed anew"; else fail "region ${r}: applied $(tr '\n' ' ' <"${D}/applied")"; fi
  unset FAIL_DELETE
done

echo "8. a hold that a killed Pod left"
start left; echo old >"${D}/live/primary"; echo old >"${D}/live/second"; go
if [ "${rc}" = 0 ] && [ "$(sed -n 1,3p "${D}/order" | tr '\n' ' ')" = "delete primary delete second apply primary " ]; then
  pass "both regions are released before anything is applied"
else
  fail "rc=${rc}, order: $(tr '\n' ' ' <"${D}/order")"
fi
released "a hold that was left"
guard=$(grep -n '# hold-guard END' "${S}" | cut -d: -f1)
for part in 'independence-begin' '# closure-check BEGIN' '# image-hosts BEGIN' '# cloud-opening BEGIN'; do
  at=$(grep -n -m1 -- "${part}" "${S}" | cut -d: -f1)
  if [ -n "${guard}" ] && [ -n "${at}" ] && [ "${guard}" -lt "${at}" ]; then pass "the guard stands before ${part#\# }"; else fail "the guard (${guard:-none}) does not stand before ${part} (${at:-none})"; fi
done

echo "9. a hold larger than an annotation may be"
start large; head -c 300000 /dev/zero | tr '\0' '#' >>"${D}/work/egress-deny.yaml"; echo >>"${D}/work/egress-deny.yaml"; go
if [ "${rc}" = 0 ] && [ "$(sort -u "${D}/applied" | tr '\n' ' ')" = "primary second " ]; then pass "every region gets it"; else fail "rc=${rc}: $(tail -2 "${D}/out" | cut -c1-300)"; fi
released "a large hold"

echo "10. a hold of which Cilium says nothing"
for r in primary second; do
  start "unsaid-${r}"; export UNSAID=${r}; go; unset UNSAID
  if [ "${rc}" = 0 ] && grep -qx 'new_failures=1' "${D}/out"; then pass "region ${r}: the end of the window counts it, no check before it does"; else fail "region ${r}: rc=${rc}: $(tail -4 "${D}/out")"; fi
  says "region ${r}: Cilium has not said that the hold is valid" "region ${r}: the step names the region"
  if [ "${r}" = primary ]; then f=own_region_failed.txt; w=network-policies; else f=secondary_failed_regions.txt; w=second; fi
  if grep -qx "${w}" "${D}/work/${f}" 2>/dev/null; then pass "region ${r}: its verdict is failed"; else fail "region ${r}: its verdict is not failed"; fi
  released "region ${r}"
done

echo "11. an API server that does not know the hold's kind"
for r in primary second; do
  export UNSERVED=${r}
  start "unserved-${r}"; go
  says "STEP_FAIL: SOV-680: the hold could not be removed, so there is no verdict: region ${r}" "region ${r}, after the window: no release"
  if grep -qF "a hold of an earlier run" "${D}/out"; then fail "region ${r}: the start of the step fails"; else pass "region ${r}, before any hold: a release"; fi
  start "unserved-lost-${r}"; export FAIL_APPLY=${r}; go; unset FAIL_APPLY
  says "RECORD step.egress-block-test.holdLeft=7:region ${r}: the hold cannot be read back" "region ${r}, after an apply whose answer is lost: no release"
  unset UNSERVED
done

# What the last check and the report write to the status is tested in Go
# (internal/egressways/report_test.go); here, that the step asks for it, once, at
# the end of the window, and gives it every record of the run.
echo "12. the end of the window records its source and all that was not judged"
start ending; echo 'apps/broken=False' >"${D}/notready/second"; echo 'apps/old=False' >"${D}/notready/primary"
echo 'second (3 exist, 0 in the baseline)' >"${D}/work/ws_not_measured.txt"; go
if [ "${rc}" = 0 ] && grep -qx 'new_failures=0' "${D}/out"; then pass "the window ends clean"; else fail "rc=${rc}: $(tail -4 "${D}/out")"; fi
want="egress-ways --phase check --regions primary --last --run 7
egress-ways --phase check --regions second --last --run 7
egress-ways --phase report --run 7 --regions primary  second --work ${D}/work/ --front-door "
if [ "$(grep -n -e --last -e report "${D}/ops" | cut -d: -f2-)" = "${want}" ]; then pass "each region's last check gets the run, and one report follows"; else fail "the calls: $(cat "${D}/ops")"; fi
want="primary: Pods on the host network; port 53 of primary; apps/old=False; ; door=
second: Pods on the host network; port 53 of second; apps/broken=False; second (3 exist, 0 in the baseline); door="
if [ "$(cat "${D}/report")" = "${want}" ]; then pass "the report finds every record of the run"; else fail "the report: $(cat "${D}/report")"; fi
start judged; : >"${D}/work/ws_not_measured.txt"; sed -i 's/FRONT_DOOR_JUDGED=""/FRONT_DOOR_JUDGED=yes; front_door_bad() { :; }/' "${D}/run.sh"; go
if grep -q '^primary: .*door=yes$' "${D}/report"; then pass "the report is told that the front door was judged"; else fail "the report: $(cat "${D}/report")"; fi
start unreported; export UNREPORTED=yes; go; unset UNREPORTED
if [ "${rc}" = 1 ]; then pass "a report that is not known fails the step"; else fail "rc=${rc}"; fi
says 'STEP_FAIL: SOV-695: what the run did not judge is not known: {"result":"failed","evidence":[],"error":"no list"}' "the step says why"
released "a report that is not known"

echo "13. the Flux objects of each region, in the window (SOV-733)"
# verdict <region> <kind> <words>: the window counted this region and no other.
verdict() {
  if [ "$1" = primary ]; then own=helmreleases-kustomizations; other=""; else own=""; other=$1; fi
  if [ "${rc}" = 0 ] && ! grep -qx 'new_failures=0' "${D}/out" &&
    [ "$(sort -u "${D}/work/own_region_failed.txt")" = "${own}" ] && [ "$(sort -u "${D}/work/secondary_failed_regions.txt")" = "${other}" ]; then
    pass "region $1, $2, $3: its verdict is failed, and no other region's"
  else
    fail "region $1, $2, $3: rc=${rc}, own: $(sort -u "${D}/work/own_region_failed.txt" | tr '\n' ' '), other: $(sort -u "${D}/work/secondary_failed_regions.txt" | tr '\n' ' ')"
  fi
}
for r in primary second; do
  for k in hr ks; do
    start "flux-${r}-${k}"; export FLUX_BAD=${r}.${k}; go; unset FLUX_BAD
    verdict "${r}" "${k}" "an object that is not Ready any more"
    if grep -q 'NEW.*a/new=False' "${D}/out" && ! grep -q 'NEW.*a/old' "${D}/out"; then pass "region ${r}, ${k}: the log names it, and not the one from before"; else fail "region ${r}, ${k}: $(grep NEW "${D}/out")"; fi
    start "unread-${r}-${k}"; export FLUX_UNREAD=${r}.${k}.2; go
    verdict "${r}" "${k}" "a list that is not answered in the window"
    says "the server is not reachable" "region ${r}, ${k}: the log says why"
    start "unread-before-${r}-${k}"; export FLUX_UNREAD=${r}.${k}.1; go; unset FLUX_UNREAD
    if [ "${rc}" = 1 ] && grep -q "STEP_FAIL: SOV-733: .*NOT MEASURED" "${D}/out"; then pass "region ${r}, ${k}: no window without a list from before it"; else fail "region ${r}, ${k}, before the window: rc=${rc}: $(tail -2 "${D}/out")"; fi
    released "region ${r}, ${k}"
  done
done

if [ "${FAILURES}" -gt 0 ]; then echo "RESULT: FAIL (${FAILURES})"; exit 1; fi
echo "RESULT: PASS"
