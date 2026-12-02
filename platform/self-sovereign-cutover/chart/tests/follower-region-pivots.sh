#!/usr/bin/env bash
# #7834 — the three things of a FOLLOWER region that the hand-over chain must
# pivot, and that a fresh two-region Sovereign had to get by hand before:
#
#   H1  flux-system/openova-catalog. A follower's `sovereign-region-bootstrap`
#       Kustomization applies clusters/_template/sovereign-region/
#       multi-region-follower from the region's own Gitea, and its
#       catalog-helmrepository.yaml reads `url: oci://ghcr.io/openova-io`. The
#       step-06 in-region pivot Job rewrote only the bootstrap-kit directory, so
#       the Kustomization put the live object back on ghcr.io and step-08's
#       per-region source-host lint failed the region: cutoverComplete could not
#       become true.
#   H2  bootstrap-kit slot 62 `global.imageRegistry`. Step-07 writes it in the
#       primary region's Gitea only; since ADR-0015 D8 slot 62 runs in every
#       region, so a follower's continuum-controller kept its ghcr.io image name.
#   H3  catalyst-system/catalyst-gitea-token. The follower's continuum-controller
#       reads GITEA_TOKEN from it; only bp-catalyst-platform (primary region
#       only) mints it, and step-01 copied the shared PAT into the follower's
#       gitea namespace only. The running pod reads the copy when H2's
#       imageRegistry edit rolls it in step-06 (after step-01).
#   H4  (SOV-241) the other kit slots that run unsuspended in a follower region
#       with an empty `global.imageRegistry`: 51 bp-k8s-ws-proxy, 52
#       bp-guacamole and 80 bp-newapi. Their entries are marked followerRegions,
#       so the same in-region Job writes their seam. FOLLOWER_SLOTS lists every
#       slot the Job must write; each has an assertion and a mutant.
#
# Evidence, each part able to fail:
#   (a) render gating — every new byte is absent from the single-region render
#       and present in the two-region one.
#   (b) the values are tied to the tree they act on — the follower path
#       cloud-init renders, the slot files and their seam, the continuum
#       chart's token Secret and namespace, and that the continuum chart's pod
#       image follows global.imageRegistry (the roll that makes the pod read
#       the copied token).
#   (c) EXECUTION of the real rendered secondary-pivot.sh + kit-rewrite.sh,
#       with the env of the rendered in-region Job, against a bare git origin
#       holding the REAL clusters/_template trees; the verdict is read from the
#       origin's main. Idempotent re-run. Two mutants (each new input emptied)
#       must turn H1 and H2 red, and one mutant per slot of FOLLOWER_SLOTS (its
#       followerRegions mark removed in the render) must turn that slot red.
#   (d) EXECUTION of step-01's real rendered secondary leg with a recording
#       kubectl stub: the Secret lands in the follower's catalyst-system in the
#       same apply as the existing gitea-namespace copy; the value set empty
#       writes the gitea copy only.
#
# Usage: bash tests/follower-region-pivots.sh [CHART_DIR]
# REPO_ROOT (env) overrides where clusters/, infra/ and products/ are read from.
set -uo pipefail

CHART_DIR="${1:-$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")/.." && pwd)}"
CHART_DIR="$(cd "${CHART_DIR}" && pwd)"
REPO_ROOT="${REPO_ROOT:-$(cd "${CHART_DIR}/../../.." && pwd)}"
FQDN="hw306.omani.works"
UP="oci://ghcr.io/openova-io"
REG="registry.${FQDN}"
LOCAL="oci://${REG}/openova-io"
TRUST="cutover-harbor-ca"
REGION="me-east-215-b-1"
PAT="deadbeefcafe"
# Every kit slot whose seam the in-region Job must write in a follower region (H2, H4).
FOLLOWER_SLOTS="clusters/_template/bootstrap-kit/62-bp-continuum.yaml clusters/_template/bootstrap-kit/51-bp-k8s-ws-proxy.yaml clusters/_template/bootstrap-kit/52-bp-guacamole.yaml clusters/_template/bootstrap-kit/80-newapi.yaml"
TMP="$(mktemp -d)"
trap 'rm -rf "${TMP}"' EXIT
FAILURES=0
fail() { echo "  FAIL — $*"; FAILURES=$((FAILURES + 1)); }
pass() { echo "  ok   — $*"; }

render() { # $1=extra --set args (space-sep), $2=outfile
  # shellcheck disable=SC2086
  helm template ssc "${CHART_DIR}" --set sovereign.fqdn="${FQDN}" $1 >"$2" 2>"${TMP}/render.err" || {
    echo "helm template failed ($1):"; cat "${TMP}/render.err"; exit 1
  }
}
render "--set secondaryRegions.mirrorToSecondaryGitea=true" "${TMP}/on.yaml"
render "" "${TMP}/off.yaml"

echo "[follower] (a) render gating — single-region carries none of it, two-region carries all of it"
for tok in 'FOLLOWER_SOURCE_DIRS' 'IMAGE_REGISTRY_SLOT_FILES' 'FOLLOWER_GIT_TOKEN_SECRET' 'pat_dst' 'pivot_paths='; do
  if grep -qF "${tok}" "${TMP}/off.yaml"; then fail "OFF render contains '${tok}' (single-region is not a no-op)"; else pass "OFF render is free of '${tok}'"; fi
  if grep -qF "${tok}" "${TMP}/on.yaml"; then pass "ON render contains '${tok}'"; else fail "ON render is missing '${tok}'"; fi
done

# Slice what (b)..(d) need out of the ON render: the pivot Job (after the
# step-06 run-time substitutions), its scripts, and step-01's args + env.
python3 - "${TMP}/on.yaml" "${TMP}" "${REGION}" "${LOCAL}" "${TRUST}" <<'PY' || { echo "slicing the render failed"; exit 1; }
import json, sys, yaml
on, tmp, region, local, trust = sys.argv[1:6]
docs = [d for d in yaml.safe_load_all(open(on)) if d]
def cm(name):
    return [d for d in docs if d.get("kind") == "ConfigMap" and d["metadata"]["name"] == name][0]
piv = cm("cutover-secondary-pivot-script")
raw = piv["data"]["secondary-pivot-job.yaml"].replace("__REGION__", region).replace("__LOCAL_PREFIX__", local).replace("__TRUST_SECRET__", trust)
job = yaml.safe_load(raw)
env = {e["name"]: e["value"] for e in job["spec"]["template"]["spec"]["containers"][0]["env"] if "value" in e}
json.dump(env, open(tmp + "/pivot-env.json", "w"))
open(tmp + "/secondary-pivot.sh", "w").write(piv["data"]["secondary-pivot.sh"])
open(tmp + "/kit-rewrite.sh", "w").write(cm("cutover-step-06-helmrepository-patches")["data"]["kit-rewrite.sh"])
s1 = [d for d in docs if d.get("kind") == "ConfigMap" and d["metadata"]["name"].startswith("cutover-step-01-")][0]
c = yaml.safe_load(s1["data"]["podSpec"])["containers"][0]
open(tmp + "/step01.sh", "w").write(c["args"][0])
json.dump({e["name"]: e["value"] for e in c["env"] if "value" in e}, open(tmp + "/step01-env.json", "w"))
PY
envval() { python3 -c 'import json,sys; print(json.load(open(sys.argv[1])).get(sys.argv[2], ""))' "$1" "$2"; }
slots_of() { # $1 = a two-region render; prints IMAGE_REGISTRY_SLOT_FILES of its in-region pivot Job
  python3 - "$1" <<'PY'
import sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if d]
cm = [d for d in docs if d.get("kind") == "ConfigMap" and d["metadata"]["name"] == "cutover-secondary-pivot-script"][0]
job = yaml.safe_load(cm["data"]["secondary-pivot-job.yaml"])
print(" ".join(e["value"] for e in job["spec"]["template"]["spec"]["containers"][0]["env"] if e["name"] == "IMAGE_REGISTRY_SLOT_FILES"))
PY
}
DIRS="$(envval "${TMP}/pivot-env.json" FOLLOWER_SOURCE_DIRS)"
SLOTS="$(envval "${TMP}/pivot-env.json" IMAGE_REGISTRY_SLOT_FILES)"
TOK="$(envval "${TMP}/step01-env.json" FOLLOWER_GIT_TOKEN_SECRET)"
TOK_NS="${TOK%%/*}"
TOK_NAME="${TOK#*/}"

echo "[follower] (b) the values are tied to the tree they act on"
python3 - "${REPO_ROOT}" "${DIRS}" "${SLOTS}" "${TOK_NS}" "${TOK_NAME}" "${UP}" "${FOLLOWER_SLOTS}" <<'PY' || FAILURES=$((FAILURES + 1))
import glob, os, re, sys, yaml
root, dirs, slots, tok_ns, tok_name, up, want = sys.argv[1:8]
dirs, slots, want = dirs.split(), slots.split(), want.split()
bad = 0
def say(ok, msg):
    global bad
    print(("  ok   — " if ok else "  FAIL — ") + msg)
    bad += 0 if ok else 1
tf = open(os.path.join(root, "clusters/_template/root/multi-region-follower-secondary/kustomization.yaml")).read()
m = re.search(r"name: sovereign-region-bootstrap, .*path: \./(clusters/_template/sovereign-region/)([a-z-]+)\}", tf)
say(m is not None, "the follower region's root folder (SOV-154) gives the sovereign-region-bootstrap path")
if m:
    follower = m.group(1) + m.group(2)
    say(follower in dirs, f"{follower} (the follower path of cloud-init) is in FOLLOWER_SOURCE_DIRS {dirs}")
ups = []
for d in dirs:
    say(os.path.isdir(os.path.join(root, d)), f"{d} exists in the repository")
    for f in glob.glob(os.path.join(root, d, "*.yaml")):
        if re.search(r"(?m)^\s*url:\s*" + re.escape(up) + r"\s*$", open(f).read()):
            ups.append(os.path.relpath(f, root))
say("clusters/_template/sovereign-region/multi-region-follower/catalog-helmrepository.yaml" in ups,
    f"the follower catalog source is among the files the rewrite has to move off {up} ({ups})")
slot62 = "clusters/_template/bootstrap-kit/62-bp-continuum.yaml"
for s in want:
    say(s in slots, f"{s} is in IMAGE_REGISTRY_SLOT_FILES {slots}")
for s in slots:
    t = open(os.path.join(root, s)).read()
    say(len(re.findall(r"(?m)^      imageRegistry:", t)) == 1, f"{s} carries exactly one 6-space imageRegistry seam")
    hrs = [d for d in yaml.safe_load_all(t) if d and d.get("kind") == "HelmRelease"]
    susp = str(hrs[0]["spec"].get("suspend", "")) if hrs else "<no HelmRelease>"
    say(bool(hrs) and "SECONDARY_HR_SUSPEND" not in susp and susp.lower() != "true", f"{s} is not suspended in a follower region (spec.suspend={susp!r})")
    role = ((hrs[0]["metadata"].get("labels") or {}).get("catalyst.openova.io/region-role", "every-region")) if hrs else "<no HelmRelease>"
    say(role == "every-region", f"{s} runs in every region (region-role={role!r}; no label means every region)")
s62 = [d for d in yaml.safe_load_all(open(os.path.join(root, slot62))) if d and d.get("kind") == "HelmRelease"][0]
cv = yaml.safe_load(open(os.path.join(root, "products/continuum/chart/values.yaml")))
say(s62["spec"]["targetNamespace"] == tok_ns, f"the token goes where slot 62 runs Continuum ({tok_ns!r})")
say(cv["continuum"]["git"]["tokenSecret"]["name"] == tok_name, f"the token Secret is the one the continuum chart reads ({tok_name!r})")
k13 = [d for d in yaml.safe_load_all(open(os.path.join(root, "clusters/_template/bootstrap-kit/13-bp-catalyst-platform.yaml"))) if d]
say(any(d.get("kind") == "Namespace" and d["metadata"]["name"] == tok_ns for d in k13),
    f"the kit itself creates namespace {tok_ns!r} in every region (slot 13's Namespace object, applied even where its HelmRelease is suspended)")
sys.exit(1 if bad else 0)
PY
# The copied token reaches the RUNNING follower pod through H2: the continuum
# chart's pod image follows global.imageRegistry, so the slot-62 edit rolls it.
img() { helm template c "${REPO_ROOT}/products/continuum/chart" --set continuum.enabled=true --set continuum.region="hw-${REGION}" "$@" 2>/dev/null \
  | python3 -c 'import sys,yaml; print([c["image"] for d in yaml.safe_load_all(sys.stdin) if d and d.get("kind")=="Deployment" for c in d["spec"]["template"]["spec"]["containers"]])'; }
i0="$(img)"; i1="$(img --set global.imageRegistry="${REG}")"
if [ -n "${i0}" ] && [ "${i0}" != "[]" ] && [ "${i0}" != "${i1}" ] && grep -qF "${REG}/" <<<"${i1}"; then
  pass "the continuum pod image follows global.imageRegistry (${i0} -> ${i1}): H2's edit rolls the follower pod after step-01's copy"
else
  fail "the continuum pod image does not follow global.imageRegistry (${i0} / ${i1}) — nothing restarts the follower pod after the token copy"
fi

echo "[follower] (c) EXECUTE the real secondary-pivot.sh against a bare origin holding the real kit + sovereign-region trees"
mkdir -p "${TMP}/sp" "${TMP}/home"
cp "${TMP}/secondary-pivot.sh" "${TMP}/kit-rewrite.sh" "${TMP}/sp/"
seed_origin() {
  rm -rf "${TMP}/gitea" "${TMP}/seed"
  mkdir -p "${TMP}/gitea/openova" "${TMP}/seed/clusters/_template"
  git init -q --bare "${TMP}/gitea/openova/openova.git"
  git init -q -b main "${TMP}/seed"
  cp -R "${REPO_ROOT}/clusters/_template/bootstrap-kit" "${REPO_ROOT}/clusters/_template/sovereign-region" "${TMP}/seed/clusters/_template/"
  ( cd "${TMP}/seed" && git add -A && git -c user.name=t -c user.email=t@t commit -q -m seed && git push -q "${TMP}/gitea/openova/openova.git" main:main )
}
run_pivot() { # $1 = FOLLOWER_SOURCE_DIRS, $2 = IMAGE_REGISTRY_SLOT_FILES; prints rc; log at ${TMP}/run.log
  ( cd "${TMP}" && env -i PATH="${PATH}" HOME="${TMP}/home" TMPDIR="${TMP}" \
      REGION="${REGION}" UPSTREAM_BRANCH="$(envval "${TMP}/pivot-env.json" UPSTREAM_BRANCH)" \
      GITEA_INTERNAL_URL="file://${TMP}/gitea" GITEA_ORG="$(envval "${TMP}/pivot-env.json" GITEA_ORG)" \
      GITEA_REPO="$(envval "${TMP}/pivot-env.json" GITEA_REPO)" GITEA_USERNAME=gitea_admin GITEA_PAT="${PAT}" \
      UPSTREAM_PREFIX="$(envval "${TMP}/pivot-env.json" UPSTREAM_PREFIX)" \
      LOCAL_PREFIX="$(envval "${TMP}/pivot-env.json" LOCAL_PREFIX)" TRUST_SECRET="$(envval "${TMP}/pivot-env.json" TRUST_SECRET)" \
      FOLLOWER_SOURCE_DIRS="$1" IMAGE_REGISTRY_SLOT_FILES="$2" SECONDARY_PIVOT_DIR="${TMP}/sp" \
      sh "${TMP}/sp/secondary-pivot.sh" >"${TMP}/run.log" 2>&1 )
  echo $?
}
origin_main() { git --git-dir="${TMP}/gitea/openova/openova.git" rev-parse main; }
origin_tree() { # extract the origin's main into ${TMP}/out
  rm -rf "${TMP}/out"; mkdir -p "${TMP}/out"
  git --git-dir="${TMP}/gitea/openova/openova.git" archive main | tar -x -C "${TMP}/out"
}
# H1 and H2 read from the origin's main. Each prints its verdict and returns 0 only when the follower state is reached.
h1_state() {
  python3 - "${TMP}/out/clusters/_template/sovereign-region/multi-region-follower/catalog-helmrepository.yaml" "${LOCAL}" "${TRUST}" <<'PY'
import sys, yaml
path, local, trust = sys.argv[1:4]
d = [x for x in yaml.safe_load_all(open(path)) if x][0]
s = d["spec"]
ok = d["kind"] == "HelmRepository" and d["metadata"]["name"] == "openova-catalog" and s.get("url") == local \
     and (s.get("certSecretRef") or {}).get("name") == trust and (s.get("secretRef") or {}).get("name") == "ghcr-pull"
print(f"openova-catalog url={s.get('url')} certSecretRef={s.get('certSecretRef')} secretRef={s.get('secretRef')}")
sys.exit(0 if ok else 1)
PY
}
slot_state() { # $1 = a slot file; 0 only when the origin's main has its global.imageRegistry at the local registry
  python3 - "${TMP}/out/$1" "${REG}" <<'PY'
import sys, yaml
path, reg = sys.argv[1:3]
hr = [x for x in yaml.safe_load_all(open(path)) if x and x.get("kind") == "HelmRelease"][0]
v = hr["spec"]["values"]["global"]["imageRegistry"]
print(f"{hr['metadata']['name']} global.imageRegistry={v!r}")
sys.exit(0 if v == reg else 1)
PY
}
h2_state() { slot_state clusters/_template/bootstrap-kit/62-bp-continuum.yaml; }

seed_origin
before=$(origin_main)
rc=$(run_pivot "${DIRS}" "${SLOTS}")
if [ "${rc}" = "0" ]; then pass "secondary-pivot.sh exits 0"; else fail "secondary-pivot.sh exit ${rc}"; sed 's/^/      /' "${TMP}/run.log" | tail -20; fi
after=$(origin_main)
[ "${after}" != "${before}" ] && pass "a pivot commit landed on the origin's main" || fail "origin main did not move"
origin_tree
if out=$(h1_state); then pass "H1: ${out} — the state of the hand change, reached by the chain"; else fail "H1: ${out} — the follower catalog source is not pivoted"; fi
if out=$(h2_state); then pass "H2: ${out} — the state of the hand change, reached by the chain"; else fail "H2: ${out} — slot 62 keeps the chart default registry in the follower"; fi
for s in ${FOLLOWER_SLOTS}; do
  if out=$(slot_state "${s}"); then pass "${s}: ${out} — written in the follower by the chain"; else fail "${s}: ${out} — the follower keeps the chart default registry for this slot"; fi
done
left=$(cat "${TMP}/out/clusters/_template/bootstrap-kit/"*.yaml "${TMP}/out/clusters/_template/sovereign-region/multi-region-follower/"*.yaml | grep -cE "^[[:space:]]*url:[[:space:]]*${UP}[[:space:]]*$" || true)
[ "${left}" = "0" ] && pass "no kit or follower file declares ${UP} any more" || fail "${left} line(s) still declare ${UP}"
# Scope: every kit slot the Job was not given keeps its 6-space imageRegistry seam as the repository has it.
for f in "${REPO_ROOT}"/clusters/_template/bootstrap-kit/*.yaml; do
  s="clusters/_template/bootstrap-kit/$(basename "${f}")"
  case " ${SLOTS} " in *" ${s} "*) continue ;; esac
  grep -q '^      imageRegistry:' "${f}" || continue
  if [ "$(grep '^      imageRegistry:' "${f}")" = "$(grep '^      imageRegistry:' "${TMP}/out/${s}")" ]; then pass "${s} (not given to the Job) keeps its seam"; else fail "${s} was edited although the Job was not given it"; fi
done
grep -q "^\[secondary-pivot\] main-sha=${after}$" "${TMP}/run.log" && pass "the Job log reports main-sha=<origin main>" || fail "main-sha line missing or wrong"

rc=$(run_pivot "${DIRS}" "${SLOTS}")
[ "${rc}" = "0" ] && pass "re-run exits 0" || { fail "re-run exit ${rc}"; sed 's/^/      /' "${TMP}/run.log" | tail -20; }
[ "$(origin_main)" = "${after}" ] && pass "re-run pushed nothing (idempotent)" || fail "re-run moved origin main — the transform is not idempotent"
origin_tree
[ "$(grep -c 'certSecretRef:' "${TMP}/out/clusters/_template/sovereign-region/multi-region-follower/catalog-helmrepository.yaml")" = "1" ] \
  && pass "re-run left exactly one certSecretRef on the follower catalog" || fail "re-run duplicated certSecretRef on the follower catalog"

echo "[follower] (M) mutants — each new input emptied MUST turn its state red"
seed_origin
rc=$(run_pivot "" "${SLOTS}")
origin_tree
if out=$(h1_state); then fail "m1: FOLLOWER_SOURCE_DIRS empty and H1 still green (${out}) — the H1 check is vacuous"; else pass "m1: without FOLLOWER_SOURCE_DIRS the follower catalog stays upstream (${out}); H1 detects it"; fi
seed_origin
rc=$(run_pivot "${DIRS}" "")
origin_tree
if out=$(h2_state); then fail "m2: IMAGE_REGISTRY_SLOT_FILES empty and H2 still green (${out}) — the H2 check is vacuous"; else pass "m2: without IMAGE_REGISTRY_SLOT_FILES slot 62 stays on the default (${out}); H2 detects it"; fi
# One mutant per slot of FOLLOWER_SLOTS: the chart rendered with that entry's followerRegions mark removed.
for s in ${FOLLOWER_SLOTS}; do
  if ! python3 - "${CHART_DIR}/values.yaml" "${s}" >"${TMP}/mut-values.yaml" <<'PY'
import sys, yaml
hrs = yaml.safe_load(open(sys.argv[1]))["imageRegistryPivot"]["additionalHRs"]
hit = [e for e in hrs if e.get("slotFile") == sys.argv[2]]
for e in hit:
    e.pop("followerRegions", None)
yaml.safe_dump({"imageRegistryPivot": {"additionalHRs": hrs}}, sys.stdout)
sys.exit(0 if hit else 1)
PY
  then fail "m(${s}): no imageRegistryPivot.additionalHRs entry names this slot"; continue; fi
  render "--set secondaryRegions.mirrorToSecondaryGitea=true -f ${TMP}/mut-values.yaml" "${TMP}/mut.yaml"
  mslots="$(slots_of "${TMP}/mut.yaml")"
  seed_origin
  rc=$(run_pivot "${DIRS}" "${mslots}")
  [ "${rc}" = "0" ] || fail "m(${s}): secondary-pivot.sh exit ${rc} with the mark removed"
  origin_tree
  if out=$(slot_state "${s}"); then fail "m(${s}): mark removed and the slot is still written (${out}) — its check is vacuous"; else pass "m(${s}): without its mark the slot stays on the default (${out}); its check detects it"; fi
done

echo "[follower] (d) EXECUTE step-01's secondary leg: the token reaches the follower (H3)"
# The leg (its start echo .. the no-op echo), closed, with the mount and /tmp paths moved under ${TMP}.
awk '/#6490 secondary-region mirror leg/,/secondary mirror is a no-op/' "${TMP}/step01.sh" >"${TMP}/leg.body"
mkdir -p "${TMP}/skc" "${TMP}/smir" "${TMP}/t" "${TMP}/applied"
python3 - "${TMP}/step01-env.json" >"${TMP}/leg.sh" <<'PY'
import json, shlex, sys
for k, v in json.load(open(sys.argv[1])).items():
    print(f"{k}={shlex.quote(v)}")
PY
{ echo 'set -eu'
  echo '[ -z "${OVERRIDE_TOKEN+x}" ] || FOLLOWER_GIT_TOKEN_SECRET="${OVERRIDE_TOKEN}"'
  echo "MIRROR_JOB_WAIT_SECONDS=5; MIRROR_JOB_POLL_SECONDS=1"
  echo "PAT_SOURCE_NAMESPACE=catalyst-system; PAT_SOURCE_SECRET_NAME=catalyst-gitea-token; GITEA_PAT=${PAT}"
  # /tmp/ first: the later expressions insert ${TMP} paths, which must not be rewritten again.
  sed -e "s#/tmp/#${TMP}/t/#g" -e "s#/secondary-kubeconfigs/#${TMP}/skc/#g" -e "s#/secondary-mirror/#${TMP}/smir/#g" "${TMP}/leg.body"
  echo 'fi'
} >>"${TMP}/leg.sh"
printf 'x\n' >"${TMP}/smir/secondary-mirror.sh"
printf 'kind: Job\n' >"${TMP}/smir/secondary-mirror-job.yaml"
printf 'kubeconfig\n' >"${TMP}/skc/${REGION}.yaml"
# Recording stub: every call to calls.log; `apply -f F` keeps a copy of F; a Job reports Succeeded.
cat >"${TMP}/kubectl" <<STUB
#!/bin/sh
echo "\$*" >> "${TMP}/calls.log"
for a in "\$@"; do case "\$a" in *succeeded*) echo 1; exit 0;; esac; done
prev=""
for a in "\$@"; do
  if [ "\${prev}" = "-f" ] && [ -f "\$a" ]; then n=\$(ls "${TMP}/applied" | wc -l); cp "\$a" "${TMP}/applied/\${n}.yaml"; echo "APPLIED \${n}" >> "${TMP}/calls.log"; fi
  prev="\$a"
done
exit 0
STUB
chmod +x "${TMP}/kubectl"
run_leg() { rm -rf "${TMP}/applied" "${TMP}/calls.log"; mkdir -p "${TMP}/applied"; : >"${TMP}/calls.log"
  ( PATH="${TMP}:${PATH}" sh "${TMP}/leg.sh" >"${TMP}/leg.out" 2>&1 ); echo $?; }
copies() { # every Secret carrying the shared PAT applied through the follower kubeconfig, one "<ns>/<name>" per line
  python3 - "${TMP}/applied" "${TMP}/calls.log" "${TMP}/skc/${REGION}.yaml" "${PAT}" <<'PY'
import glob, os, sys, yaml
applied, calls, skc, pat = sys.argv[1:5]
lines = open(calls).read().splitlines()
for f in sorted(glob.glob(applied + "/*.yaml"), key=lambda p: int(os.path.basename(p)[:-5])):
    call = lines[lines.index("APPLIED " + os.path.basename(f)[:-5]) - 1]
    if f"--kubeconfig {skc}" not in call:
        continue
    try:
        docs = [d for d in yaml.safe_load_all(open(f)) if isinstance(d, dict)]
    except yaml.YAMLError:
        continue
    for d in docs:
        if d.get("kind") == "Secret" and (d.get("stringData") or {}).get("token") == pat:
            print("%s/%s" % (d["metadata"].get("namespace"), d["metadata"].get("name")))
PY
}
rc=$(run_leg)
[ "${rc}" = "0" ] && pass "the leg exits 0 with one follower region" || { fail "the leg exit ${rc}"; sed 's/^/      /' "${TMP}/leg.out" | tail -20; }
got="$(copies | sort | tr '\n' ' ')"
if grep -qxF "${TOK_NS}/${TOK_NAME}" <(copies); then pass "H3: ${TOK_NS}/${TOK_NAME} carrying the shared PAT is applied in the follower (copies: ${got})"; else fail "H3: no Secret ${TOK_NS:-catalyst-system}/${TOK_NAME:-catalyst-gitea-token} carrying the shared PAT was applied in the follower (copies: ${got:-none})"; fi
if [ "${got}" = "${TOK_NS}/${TOK_NAME} " ]; then pass "CTL-801: the PAT reaches no gitea namespace of the follower, whose own database refuses it (copies: ${got})"; else fail "CTL-801: the PAT is copied somewhere besides ${TOK_NS}/${TOK_NAME} (copies: ${got:-none})"; fi
grep -qF -- "${PAT}" "${TMP}/calls.log" && fail "the PAT appears on a kubectl command line" || pass "the PAT never appears on a kubectl command line"
rc=$(OVERRIDE_TOKEN= run_leg)
got="$(copies | sort | tr '\n' ' ')"
if [ "${rc}" = "0" ] && [ -z "${got}" ] && ! grep -qF 'sec-gitea-pat.yaml' "${TMP}/calls.log"; then
  pass "followerGitTokenSecret empty: no copy is written (CTL-801)"
else
  fail "followerGitTokenSecret empty: exit ${rc}, copies ${got:-none}"; sed 's/^/      /' "${TMP}/leg.out" | tail -8
fi

echo
if [ "${FAILURES}" -eq 0 ]; then
  echo "[follower] all assertions passed — a follower region's catalog source, the image registry of every slot of FOLLOWER_SLOTS and Continuum's Git token reach the state the hand changes produced, from the chain alone."
  exit 0
fi
echo "[follower] ${FAILURES} assertion(s) FAILED"
exit 1
