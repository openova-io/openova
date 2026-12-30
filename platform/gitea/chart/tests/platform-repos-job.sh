#!/usr/bin/env bash
# Render test of templates/platform-repos-job.yaml (SOV-160, SOV-163). CI runs every
# chart/tests/*.sh as `bash <script> <chart dir>`. Each case is named where it runs.
# It needs helm and yq (the chart tests' yq, v4.44.3).
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
REPO="$(cd "$CHART_DIR/../../.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }

cd "$CHART_DIR"
if ! ls charts/*.tgz >/dev/null 2>&1; then
  helm dependency build >/dev/null
fi

render() {
  helm template gitea . --namespace gitea --show-only templates/platform-repos-job.yaml "$@"
}

# The render leaves the Job out: helm refuses --show-only of a template that renders
# nothing, and only that refusal passes (any other error fails the case).
absent() {
  local name="$1"
  shift
  if render "$@" > "$TMP/absent.out" 2>&1; then
    fail "$name: a Job rendered"
  fi
  grep -q -x -F 'Error: could not find template templates/platform-repos-job.yaml in chart' "$TMP/absent.out" \
    || fail "$name: the render failed for another reason: $(cat "$TMP/absent.out")"
}

# Checks the shape of one rendered Job and prints "<org> | <repositories> | <address>".
inspect() {
  python3 - "$1" <<'PY'
import sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if d]
assert len(docs) == 1 and docs[0]["kind"] == "Job", "expected exactly one Job"
job = docs[0]
assert job["metadata"]["name"].startswith("gitea-platform-repos-"), job["metadata"]["name"]
assert job["metadata"]["namespace"] == "gitea"
assert "helm.sh/hook" not in (job["metadata"].get("annotations") or {}), "the Job must not be a Helm hook"
pod = job["spec"]["template"]["spec"]
assert pod["restartPolicy"] == "Never"
assert pod["securityContext"]["runAsNonRoot"] is True
(c,) = pod["containers"]
assert "/proxy-" in c["image"], "the image must come through a proxy project: " + c["image"]
req = c["resources"]["requests"]
assert req.get("cpu") and req.get("memory"), "cpu and memory requests are required"
assert c["securityContext"]["readOnlyRootFilesystem"] is True
env = {e["name"]: e.get("value") for e in c["env"]}
vols = {v["name"]: v for v in pod["volumes"]}
assert vols["gitea-admin"]["secret"]["secretName"] == "gitea-admin-secret"
script = c["args"][0]
for text in ('{\\"username\\":\\"${ORG}\\",\\"visibility\\":\\"public\\"}',
             '\\"private\\":true,\\"auto_init\\":true,\\"default_branch\\":\\"main\\"',
             '"/repos/${ORG}/${r}/contents/README.md"'):
    assert text in script, "the script lacks " + text
assert "DELETE" not in script and "PATCH /repos" not in script and "PATCH \"/repos" not in script, "the Job must never change an existing repository"
print("%s | %s | %s" % (env["ORG"], env["REPOS"], env["GITEA_URL"]))
PY
}

WANT="openova | sovereign-regions provider-pack | http://gitea-http.gitea.svc.cluster.local:3000"

echo "[platform-repos] Case 1: default render"
render > "$TMP/1.yaml"
[ "$(inspect "$TMP/1.yaml")" = "$WANT" ] || fail "default render: $(inspect "$TMP/1.yaml")"
got="$(yq -o=json -I=0 '.spec.template.spec | [(.containers[0].env[] | select(.name == "READER*") | .value), (.volumes[] | select(.name == "git-reader") | .secret.secretName)]' "$TMP/1.yaml")"
[ "$got" = '["provider-pack-reader","provider-pack","provider-pack-reader"]' ] || fail "the reader, its repositories and its Secret: $got"

echo "[platform-repos] Case 2: a region that is not the writer"
absent "outside the writer region" --set platformRepos.regionId=region-b --set platformRepos.writerRegionId=region-a

echo "[platform-repos] Case 3: the writer region"
render --set platformRepos.regionId=region-a --set platformRepos.writerRegionId=region-a > "$TMP/3.yaml"
[ "$(inspect "$TMP/3.yaml")" = "$WANT" ] || fail "writer region: $(inspect "$TMP/3.yaml")"

echo "[platform-repos] Case 4: enabled=false"
absent "enabled=false" --set platformRepos.enabled=false

echo "[platform-repos] Case 5: the values of bootstrap-kit slot 10"
# Prints slot 10's platformRepos substituted with the fixture of first boot, which no longer
# writes the writer region (SOV-147); each KEY=VALUE argument sets a key, as ConfigMap
# sovereign-writer does after a promotion (ADR-0027 R4).
slot10values() {
  python3 - "$REPO" "$@" <<'PY'
import re, sys, yaml
repo, values = sys.argv[1], {}
for line in open(repo + "/tests/fixtures/variables/today.env"):
    line = line.rstrip("\n")
    if line and not line.startswith("#"):
        k, _, v = line.partition("=")
        values[k] = v
values.pop("SOVEREIGN_WRITER_REGION_ID", None)
values.update(a.split("=", 1) for a in sys.argv[2:])
form = re.compile(r"\$\{([A-Za-z_][A-Za-z0-9_]*)(?::=([^${}]*))?\}")
def one(m): return values.get(m.group(1)) or (m.group(2) or "")
def sub(x):
    if isinstance(x, dict):
        return {k: sub(v) for k, v in x.items()}
    if isinstance(x, str):
        return form.sub(one, form.sub(one, x))  # the ${...} inside a default first
    return x
docs = yaml.safe_load_all(open(repo + "/clusters/_template/bootstrap-kit/10-gitea.yaml"))
(hr,) = [d for d in docs if d and d.get("kind") == "HelmRelease" and d["metadata"]["name"] == "bp-gitea"]
print(yaml.safe_dump({"platformRepos": sub(hr["spec"]["values"]["platformRepos"])}))
PY
}
primary="$(sed -n 's/^SOVEREIGN_PRIMARY_REGION=//p' "$REPO/tests/fixtures/variables/today.env")"
[ -n "$primary" ] || fail "the fixture has no SOVEREIGN_PRIMARY_REGION"
slot10values > "$TMP/5-primary-values.yaml"
render -f "$TMP/5-primary-values.yaml" > "$TMP/5-primary.yaml"
[ "$(inspect "$TMP/5-primary.yaml")" = "$WANT" ] || fail "slot 10 in the primary region: $(inspect "$TMP/5-primary.yaml")"
slot10values "SOVEREIGN_REGION_CANONICAL_LABEL=$primary-other" > "$TMP/5-other-values.yaml"
absent "slot 10 in a region that is not the primary" -f "$TMP/5-other-values.yaml"
# Promoted: sovereign-writer names the region, so it is the writer and the primary is not.
slot10values "SOVEREIGN_REGION_CANONICAL_LABEL=$primary-other" "SOVEREIGN_WRITER_REGION_ID=$primary-other" \
  > "$TMP/5-promoted-values.yaml"
render -f "$TMP/5-promoted-values.yaml" > "$TMP/5-promoted.yaml"
[ "$(inspect "$TMP/5-promoted.yaml")" = "$WANT" ] || fail "slot 10 in a promoted region: $(inspect "$TMP/5-promoted.yaml")"
slot10values "SOVEREIGN_WRITER_REGION_ID=$primary-other" > "$TMP/5-demoted-values.yaml"
absent "slot 10 in the primary region after another region was promoted" -f "$TMP/5-demoted-values.yaml"

echo "[platform-repos] Case 6: a follower region"
absent "follower" --set platformRepos.follower=true
absent "follower named the writer" --set platformRepos.follower=true \
  --set platformRepos.regionId=region-a --set platformRepos.writerRegionId=region-a
absent "follower as a string" --set-string platformRepos.follower=true
render --set-string platformRepos.follower=false > "$TMP/6.yaml"
[ "$(inspect "$TMP/6.yaml")" = "$WANT" ] || fail "follower=false as a string: $(inspect "$TMP/6.yaml")"

echo "[platform-repos] Case 7: slot 10 with every key but SECONDARY_HR_SUSPEND unset"
# Substituted as Flux does, on the text: SECONDARY_HR_SUSPEND set, every other key unset;
# a default may hold a further ${...} (SOV-147), so the inner one goes first.
slot10() {
  sed -e "s/\${SECONDARY_HR_SUSPEND:=[^}]*}/$1/g" -e 's/\${[A-Za-z_][A-Za-z0-9_]*:=\([^$}]*\)}/\1/g' \
    -e 's/\${[A-Za-z_][A-Za-z0-9_]*:=\([^$}]*\)}/\1/g' \
    "$REPO/clusters/_template/bootstrap-kit/10-gitea.yaml" \
    | yq 'select(.kind == "HelmRelease" and .metadata.name == "bp-gitea") | {"platformRepos": .spec.values.platformRepos}'
}
for side in true false; do
  slot10 "$side" > "$TMP/7-$side-values.yaml"
  got="$(yq -o=json -I=0 '.platformRepos' "$TMP/7-$side-values.yaml")"
  [ "$got" = "{\"follower\":$side,\"regionId\":\"\",\"writerRegionId\":\"\"}" ] || fail "slot 10 values ($side): $got"
done
absent "slot 10 on a secondary control plane" -f "$TMP/7-true-values.yaml"
render -f "$TMP/7-false-values.yaml" > "$TMP/7-false.yaml"
[ "$(inspect "$TMP/7-false.yaml")" = "$WANT" ] || fail "slot 10 on the primary: $(inspect "$TMP/7-false.yaml")"

echo "[platform-repos] Case 8: the Job's script against a stand-in Gitea"
got="$(yq -o=json -I=0 '.spec.podFailurePolicy' "$TMP/1.yaml")"
[ "$got" = '{"rules":[{"action":"FailJob","onExitCodes":{"containerName":"ensure","operator":"In","values":[3]}}]}' ] \
  || fail "podFailurePolicy: $got"
[ "$(yq '.spec.backoffLimit' "$TMP/1.yaml")" = 6 ] || fail "backoffLimit: $(yq '.spec.backoffLimit' "$TMP/1.yaml")"
mkdir -p "$TMP/bin" "$TMP/admin" "$TMP/reader"
printf readerpassword > "$TMP/reader/password"
printf gitea_admin > "$TMP/admin/username"
printf secret > "$TMP/admin/password"
printf '#!/bin/sh\nexit 0\n' > "$TMP/bin/sleep"
# Logs "<method> <path>" of each request and answers by FAKE_MODE: refuse = 401 to everything;
# wait = no answer to the first two requests, then 200 (204 to a PUT); fresh = as wait, but the
# reader does not exist (404) and a POST answers 201; broken = 200 to GET /user, 500 to the rest.
# FAKE_LOG.args gets every argument, FAKE_LOG.body the content of each body given as a file.
cat > "$TMP/bin/curl" <<'SH'
#!/bin/sh
out=/dev/null; method=GET; url=""
printf '%s\n' "$@" >> "$FAKE_LOG.args"
while [ $# -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    -X) method="$2"; shift 2 ;;
    --data) case "$2" in @*) cat "${2#@}" >> "$FAKE_LOG.body"; echo >> "$FAKE_LOG.body" ;; esac; shift 2 ;;
    -w|-u|-H|--max-time) shift 2 ;;
    -*) shift ;;
    *) url="$1"; shift ;;
  esac
done
req="${method} ${url#*/api/v1}"
echo "$req" >> "$FAKE_LOG"
n="$(grep -c . "$FAKE_LOG")"
case "$FAKE_MODE" in
  refuse) printf '%s' '{"message":"user'"'"'s password is invalid"}' > "$out"; printf 401 ;;
  wait|fresh) if [ "$n" -le 2 ]; then printf 000; exit 7; fi
    printf '%s' '{"empty":false}' > "$out"
    case "$FAKE_MODE $req" in
      *" PUT "*) printf 204 ;;
      "fresh GET /users/"*) printf 404 ;;
      "fresh POST "*) printf 201 ;;
      *) printf 200 ;;
    esac ;;
  broken) if [ "$req" = "GET /user" ]; then printf 200; else printf 500; fi ;;
esac
SH
chmod +x "$TMP/bin/curl" "$TMP/bin/sleep"
yq '.spec.template.spec.containers[0].args[0]' "$TMP/1.yaml" \
  | sed -e "s#/etc/gitea-admin/#$TMP/admin/#g" -e "s#/etc/git-reader/#$TMP/reader/#g" \
        -e "s#/tmp/out#$TMP/out#g" -e "s#/tmp/reader.json#$TMP/reader.json#g" > "$TMP/job.sh"
jobenv() { yq ".spec.template.spec.containers[0].env[] | select(.name == \"$1\") | .value" "$TMP/1.yaml"; }
# Runs the script with the Job's env and prints its exit code.
runjob() {
  local rc=0
  : > "$TMP/$1.log"
  env FAKE_MODE="$1" FAKE_LOG="$TMP/$1.log" PATH="$TMP/bin:$PATH" GITEA_URL="$(jobenv GITEA_URL)" \
    ORG="$(jobenv ORG)" REPOS="$(jobenv REPOS)" ADMIN_SECRET="$(jobenv ADMIN_SECRET)" \
    READER="$(jobenv READER)" READER_REPOS="$(jobenv READER_REPOS)" \
    sh "$TMP/job.sh" > "$TMP/$1.out" 2> "$TMP/$1.err" || rc=$?
  echo "$rc"
}
rc="$(runjob refuse)"
[ "$rc" = 3 ] || fail "a refused login exits $rc, not 3: $(cat "$TMP/refuse.err")"
[ "$(cat "$TMP/refuse.log")" = "GET /user" ] || fail "a refused login was tried again: $(cat "$TMP/refuse.log")"
grep -q -x -F '[platform-repos] FATAL: Gitea refused user gitea_admin (401 on GET /user) with the password of Secret gitea/gitea-admin-secret of this region.' "$TMP/refuse.err" \
  || fail "the refusal does not name the user and the Secret: $(cat "$TMP/refuse.err")"
grep -q -F "user's password is invalid" "$TMP/refuse.err" || fail "the refusal does not show Gitea's answer: $(cat "$TMP/refuse.err")"
rc="$(runjob wait)"
[ "$rc" = 0 ] || fail "a Gitea that answers late: exit $rc: $(cat "$TMP/wait.err")"
[ "$(cat "$TMP/wait.log")" = "$(printf '%s\n' 'GET /user' 'GET /user' 'GET /user' 'GET /orgs/openova' \
  'GET /repos/openova/sovereign-regions' 'GET /repos/openova/provider-pack' 'GET /users/provider-pack-reader' \
  'PATCH /admin/users/provider-pack-reader' 'PUT /repos/openova/provider-pack/collaborators/provider-pack-reader')" ] || fail "a Gitea that answers late: $(cat "$TMP/wait.log")"
[ "$(tail -n 1 "$TMP/wait.out")" = "[platform-repos] user provider-pack-reader may read: provider-pack" ] || fail "a Gitea that answers late: $(cat "$TMP/wait.out")"
rc="$(runjob fresh)"
[ "$rc" = 0 ] || fail "a Gitea without the reader: exit $rc: $(cat "$TMP/fresh.err")"
[ "$(tail -n 3 "$TMP/fresh.log")" = "$(printf '%s\n' 'GET /users/provider-pack-reader' 'POST /admin/users' \
  'PUT /repos/openova/provider-pack/collaborators/provider-pack-reader')" ] || fail "a Gitea without the reader: $(cat "$TMP/fresh.log")"
for m in wait fresh; do
  [ "$(yq -p=json -o=json -I=0 '[.username, .login_name, .source_id, .password, .must_change_password, .restricted]' "$TMP/$m.log.body")" \
    = '["provider-pack-reader","provider-pack-reader",0,"readerpassword",false,true]' ] || fail "the reader's body ($m): $(cat "$TMP/$m.log.body")"
  grep -q -x -F '{"permission":"read"}' "$TMP/$m.log.args" || fail "the reader is not given read alone ($m)"
  if grep -q -F readerpassword "$TMP/$m.log.args"; then fail "the reader's password is an argument of curl ($m)"; fi
done
rc="$(runjob broken)"
[ "$rc" = 1 ] || fail "a failure other than a refusal exits $rc, not 1 (retried): $(cat "$TMP/broken.err")"
[ "$(cat "$TMP/broken.log")" = "$(printf '%s\n' 'GET /user' 'GET /orgs/openova')" ] || fail "a 500: $(cat "$TMP/broken.log")"

echo "[platform-repos] Case 9: a reader the chart cannot serve"
refused() { # TEXT [helm argument...]
  local text="$1"; shift
  if render "$@" > "$TMP/9.out" 2>&1; then fail "rendered: $text"; fi
  grep -q -F "$text" "$TMP/9.out" || fail "refused for another reason: $(cat "$TMP/9.out")"
}
refused 'platformRepos.reader.secretName "other" is no key of generatedSecrets' --set platformRepos.reader.secretName=other
refused 'platformRepos.reader.repos names "other", which is no repository of platformRepos.repos' --set 'platformRepos.reader.repos={other}'

echo "platform-repos-job: all cases passed"
