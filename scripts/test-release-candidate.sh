#!/usr/bin/env bash
# test-release-candidate.sh - proves every exit code of scripts/release-candidate.sh.
#
# It builds a throwaway origin repository with the nine kernel components and a stand-in
# scripts/check-train-coherent.sh, clones it, and runs the tool in the clone. It contacts no
# network and no registry. The last section proves the refusal of a chart whose files changed
# after its version was set (exit 6, scripts/check-chart-content-after-version.py, #7922). The
# section after it proves that the kernel rule reads upstream versions only: a file:// library
# dependency is no move, any other file:// dependency of a kernel chart is refused (exit 4).
# There, two moves are refused without a decision record and pass with an accepted one that
# names them (ADR-0040), not with a third move, a record not accepted or a later candidate.
# The batch section ends with the cut of the workflow's dry step in that step's environment, the
# registry's two reads answered by stubs on PATH.
# Exit 0: every case passed. Exit 1: a case failed (named).
set -euo pipefail

TOOL="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/release-candidate.sh"
W="$(mktemp -d)"
trap 'rm -rf "$W"' EXIT
export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL="$W/gitconfig"
export GIT_AUTHOR_NAME=test GIT_AUTHOR_EMAIL=test@example.invalid
export GIT_COMMITTER_NAME=test GIT_COMMITTER_EMAIL=test@example.invalid
printf '[init]\n\tdefaultBranch = main\n[commit]\n\tgpgsign = false\n' > "$GIT_CONFIG_GLOBAL"
# OWNCI_DISPATCH_DIR: the runner's push mode, in which the cut first asks the job image's gh what it
# can do; here gh is a stub (tools/guards/cmd/release-cut tests that question).
unset RC_COHERENCE_CMD RC_CUT_TIME RC_CUT_GUARDS RC_REGISTRY RC_SIGN_KEY OWNCI_DISPATCH_DIR
# The throwaway repository has none of the scripts the release guards call; the section "guards"
# proves which guards a cut runs and what a refusal of one does.
export RC_CUT_GUARDS=true

FAILED=0
PASSED=0
ok() { PASSED=$((PASSED + 1)); echo "ok   $1"; }
bad() { FAILED=$((FAILED + 1)); echo "FAIL $1"; }
# run <expected exit> <name> <args...>: runs the tool in the clone; output in $W/out, $W/err.
run() {
  local want="$1" name="$2" rc=0
  shift 2
  # A cut of main's head without --commit needs a whole release (registry, keys, programs);
  # the cases before the batch section judge the commit cut, so they name main's head.
  if [ "$1" = cut ] && [ -z "${BATCH:-}" ] && [[ " $* " != *" --commit "* ]]; then
    set -- cut --commit "$(git -C "$W/work" ls-remote origin refs/heads/main | cut -f1)" "${@:2}"
  fi
  (cd "$W/work" && bash "$TOOL" "$@") > "$W/out" 2> "$W/err" || rc=$?
  if [ "$rc" -eq "$want" ]; then ok "$name (exit $rc)"; else bad "$name: exit $rc, expected $want"; sed 's/^/     | /' "$W/err"; fi
}
rcount() { git -C "$W/work" ls-remote origin 'refs/heads/rc/*' | wc -l | tr -d ' '; }
head_of() { git -C "$W/seed" rev-parse "$1"; }
# commit <message>: commit everything in the seed and push it to main.
commit() { git -C "$W/seed" add -A && git -C "$W/seed" commit -q -m "$1" && git -C "$W/seed" push -q origin main; }
dep() { # dep <component> <version>: the chart of <component> with one dependency at <version>
  # The chart version moves with the dependency, as the release writer moves it on main.
  mkdir -p "$W/seed/platform/$1/chart"
  printf 'apiVersion: v2\nname: bp-%s\nversion: %s\ndependencies:\n  - name: %s\n    # a comment\n    version: "%s"\n    repository: "https://example.invalid"\n' \
    "$1" "$2" "$1" "$2" > "$W/seed/platform/$1/chart/Chart.yaml"
}
k3s() { # k3s <version>: both providers default to <version>
  local p
  for p in alpha beta; do
    mkdir -p "$W/seed/infra/providers/$p"
    printf 'variable "k3s_version" {\n  type        = string\n  description = <<-EOT\n    The default below.\n  EOT\n  default     = "%s"\n}\n' \
      "$1" > "$W/seed/infra/providers/$p/variables.tf"
  done
}

git init -q --bare "$W/origin.git"
git clone -q "$W/origin.git" "$W/seed" 2>/dev/null
mkdir -p "$W/seed/scripts" "$W/seed/docs/ledger/acceptance"
# The stand-in prints the commit it runs at, and exits with the number in the file coherence-exit.
# shellcheck disable=SC2016
printf '#!/usr/bin/env bash\necho "coherence ran at $(git rev-parse HEAD)"\nexit "$(cat coherence-exit)"\n' > "$W/seed/scripts/check-train-coherent.sh"
echo 0 > "$W/seed/coherence-exit"
k3s v1.31.8+k3s1
for c in cilium flux crossplane openbao kyverno cnpg keycloak cert-manager; do dep "$c" 1.0.0; done
commit "base"
git clone -q "$W/origin.git" "$W/work"
C1="$(head_of HEAD)"

# cut: the default coherence command runs scripts/check-train-coherent.sh at the commit.
run 0 "cut: first candidate, coherent" cut
ID1="$(cat "$W/out")"
if [[ "$ID1" =~ ^[0-9]{8}T[0-9]{6}Z-${C1:0:7}$ ]]; then ok "cut: the id is <time>-<7 hex of main>"; else bad "cut: the id is $ID1"; fi
if [ "$(git -C "$W/work" ls-remote origin "refs/heads/rc/$ID1" | cut -f1)" = "$C1" ]; then ok "cut: rc/<id> points at main"; else bad "cut: rc/$ID1 does not point at $C1"; fi
if grep -c -F "coherence ran at $C1" "$W/err" >/dev/null; then ok "cut: the coherence script ran in a checkout of the commit"; else bad "cut: the coherence script did not run at $C1"; fi
if [ -z "$(git -C "$W/work" status --porcelain)" ] && [ "$(git -C "$W/work" worktree list | wc -l | tr -d ' ')" = 1 ]; then ok "cut: the clone is clean and has no extra worktree"; else bad "cut: the clone changed"; fi

echo 1 > "$W/seed/coherence-exit"; commit "incoherent"
run 1 "cut: the coherence script fails at the commit" cut
if [ "$(rcount)" = 1 ]; then ok "cut: an incoherent commit creates no ref"; else bad "cut: a ref was created"; fi
RC_COHERENCE_CMD=false run 1 "cut: RC_COHERENCE_CMD=false" cut
# The coherence check of a real cut may copy absent images to the origin; no other call may.
RC_COHERENCE_CMD='echo "copy=${ORIGIN_COPY_MISSING-unset}"; exit 1' run 1 "cut: refused, to read what the coherence check was given" cut
if grep -q -x -F "copy=1" "$W/err"; then ok "cut: the coherence check copies the absent images to the origin (ORIGIN_COPY_MISSING=1)"; else bad "cut: the coherence check got $(grep -F copy= "$W/err")"; fi
ORIGIN_COPY_MISSING=1 RC_COHERENCE_CMD='echo "copy=${ORIGIN_COPY_MISSING-unset}"; exit 1' run 1 "cut --dry-run: refused, to read the same" cut --dry-run
if grep -q -x -F "copy=0" "$W/err"; then ok "cut --dry-run: the coherence check copies nothing, whatever is inherited"; else bad "cut --dry-run: the coherence check got $(grep -F copy= "$W/err")"; fi
ORIGIN_COPY_MISSING=1 RC_COHERENCE_CMD='echo "copy=${ORIGIN_COPY_MISSING-unset}"; exit 1' run 1 "verify: refused, to read the same" verify "$ID1"
if grep -q -x -F "copy=0" "$W/err"; then ok "verify: the coherence check copies nothing, whatever is inherited"; else bad "verify: the coherence check got $(grep -F copy= "$W/err")"; fi
RC_COHERENCE_CMD='exit 2' run 5 "cut: a coherence exit 2 (not measured) is exit 5, not 'not coherent'" cut
if grep -q -F "could not all be measured" "$W/err" && ! grep -q -F "are not coherent" "$W/err"; then ok "cut: a coherence exit 2 is said as not measured"; else bad "cut: a coherence exit 2 is said as: $(tail -n 1 "$W/err")"; fi
if [ "$(rcount)" = 1 ]; then ok "cut: a commit whose pins were not measured creates no ref"; else bad "cut: a ref was created for unmeasured pins"; fi
RC_COHERENCE_CMD=true RC_CUT_TIME=29990101T000001Z run 0 "cut: RC_COHERENCE_CMD=true replaces the coherence script" cut
echo 0 > "$W/seed/coherence-exit"; commit "coherent again"

dep cilium 1.0.1; commit "one kernel upgrade"
RC_COHERENCE_CMD=true RC_CUT_TIME=29990101T000002Z run 0 "cut: one kernel component moved" cut
dep flux 2.0.0; k3s v1.32.0+k3s1; commit "two kernel upgrades"
RC_COHERENCE_CMD=true run 2 "cut: two kernel components moved" cut
if grep -c -E '^  flux \(' "$W/err" >/dev/null && grep -c -E '^  k3s \(' "$W/err" >/dev/null; then ok "cut: both moved components are named"; else bad "cut: the moved components are not named"; fi
RC_COHERENCE_CMD=true run 2 "cut: two kernel components moved, dry run" cut --dry-run
if [ "$(rcount)" = 3 ]; then ok "cut: a refused upgrade creates no ref"; else bad "cut: $(rcount) refs, expected 3"; fi
k3s v1.31.8+k3s1; commit "one kernel upgrade again"
C2="$(head_of HEAD)"

RC_COHERENCE_CMD=true run 0 "cut: dry run" cut --dry-run
if [ "$(rcount)" = 3 ]; then ok "cut: a dry run pushes nothing"; else bad "cut: a dry run pushed a ref"; fi
RC_COHERENCE_CMD=true RC_CUT_TIME=20000101T000000Z run 0 "cut: fixed time" cut
ID2="$(cat "$W/out")"
RC_COHERENCE_CMD=true RC_CUT_TIME=20000101T000000Z run 3 "cut: the ref exists" cut
if [ "$(git -C "$W/work" ls-remote origin "refs/heads/rc/$ID2" | cut -f1)" = "$C2" ]; then ok "cut: the existing ref did not move"; else bad "cut: rc/$ID2 moved"; fi
RC_COHERENCE_CMD=true RC_CUT_TIME=20000101T000000Z run 0 "cut: --commit names an earlier commit of main" cut --commit "$C1"

git -C "$W/seed" switch -q -c side
echo side > "$W/seed/side.txt"; git -C "$W/seed" add -A; git -C "$W/seed" commit -q -m side
SIDE="$(head_of HEAD)"
git -C "$W/seed" push -q origin "side:refs/heads/rc/20000102T000000Z-${SIDE:0:7}"
git -C "$W/seed" push -q origin side
git -C "$W/seed" switch -q main
RC_COHERENCE_CMD=true run 4 "cut: --commit not on main" cut --commit "$SIDE"
if grep -c -F "is not on origin/main" "$W/err" >/dev/null; then ok "cut: says the commit is not on main"; else bad "cut: no reason given"; fi
# FND-652: the guard that builds the whole release judges a commit given too; no chart is excepted.
RC_COHERENCE_CMD=true RC_CUT_TIME=20000101T000001Z RC_CUT_GUARDS='[ "$CUT_COMMIT${CUT_PUBLISHES-unset}" = '"$C1"' ] && ! echo "no such image" >&2' \
  run 1 "cut: --commit whose release cannot be built" cut --commit "$C1"
if grep -c -F "no such image" "$W/err" >/dev/null; then ok "cut: says why the release cannot be built"; else bad "cut: the builder's words are lost"; fi
RC_COHERENCE_CMD=true RC_CUT_TIME=yesterday run 4 "cut: a malformed RC_CUT_TIME" cut
run 4 "cut: an unknown argument" cut --force
run 4 "an unknown command" move
mv "$W/seed/platform/kyverno/chart/Chart.yaml" "$W/seed/platform/kyverno/chart/Chart.yml"; commit "kyverno unreadable"
RC_COHERENCE_CMD=true run 4 "cut: a kernel version cannot be read" cut
mv "$W/seed/platform/kyverno/chart/Chart.yml" "$W/seed/platform/kyverno/chart/Chart.yaml"; commit "kyverno back"

# guards: a commit given with --commit passes the release guards before anything is published. The
# coherence check may copy images to the origin, so it does not start after a guard's refusal.
N="$(rcount)"
for G in 'echo "guard says no" >&2; exit 1' 'no-such-guard'; do
  RC_CUT_GUARDS="true"$'\n'"$G" RC_COHERENCE_CMD='echo coherence-started' run 1 "guards: the commit given is refused by: $G" cut --commit "$C2"
  if grep -q -F "the guard \"${G//\"/\\\"}\" fails on the cut's commit ${C2:0:7}" "$W/err"; then ok "guards: the guard and the commit are named"; else bad "guards: the guard is not named"; sed 's/^/     | /' "$W/err"; fi
  if [ "$(rcount)" = "$N" ] && [ ! -s "$W/out" ] && ! grep -q -F coherence-started "$W/err"; then ok "guards: nothing is published and no ref is created"; else bad "guards: the cut went on after the refusal"; fi
done
RC_CUT_GUARDS='' RC_COHERENCE_CMD=true run 1 "guards: a commit given is not cut without a guard" cut --commit "$C2"
# shellcheck disable=SC2016
RC_CUT_GUARDS='test "$(git rev-parse HEAD) $CUT_COMMIT $CUT_BASE" = "'"$C2 $C2 $C2"'"' RC_COHERENCE_CMD=true run 0 "guards: they run in a checkout of the commit given" cut --dry-run --commit "$C2"
if [ "$(git -C "$W/work" worktree list | wc -l | tr -d ' ')" = 1 ]; then ok "guards: no worktree is left"; else bad "guards: a worktree is left"; fi

# The list is the same in both ways: a stand-in of go "builds" a release-cut that writes down each
# -guard it is given, so the lists compared are the tool's own (no RC_CUT_GUARDS).
mkdir -p "$W/gostub"
cat > "$W/gostub/recorder" <<STUB
#!/usr/bin/env bash
sub="\$1"
while [ \$# -gt 0 ]; do if [ "\$1" = -guard ]; then printf '%s\n' "\$2" >> "$W/guards.\$sub"; shift; fi; shift; done
if [ "\$sub" = batch ]; then echo "$C2"; fi
STUB
cat > "$W/gostub/go" <<STUB
#!/usr/bin/env bash
[ "\$1 \$2 \$4" = "build -o ./cmd/release-cut" ] || { echo "go stub: \$*" >&2; exit 9; }
cp "$W/gostub/recorder" "\$3"
STUB
chmod +x "$W/gostub/recorder" "$W/gostub/go"
for way in made given; do
  args=(cut --dry-run); if [ "$way" = given ]; then args+=(--commit "$C2"); fi
  rc=0
  (cd "$W/work" && env -u RC_CUT_GUARDS PATH="$W/gostub:$PATH" RC_COHERENCE_CMD=true bash "$TOOL" "${args[@]}") > "$W/out" 2> "$W/err" || rc=$?
  if [ "$rc" -eq 0 ]; then ok "guards: a cut whose commit is $way, its guards written down"; else bad "guards: a cut whose commit is $way: exit $rc"; sed 's/^/     | /' "$W/err"; fi
done
if [ -s "$W/guards.batch" ] && cmp "$W/guards.batch" "$W/guards.guards" >&2; then ok "guards: both ways run the same list ($(grep -c . "$W/guards.batch") guards)"; else bad "guards: the two ways do not run the same list"; fi

# verify
run 0 "verify: a candidate of main" verify "$ID1"
if [ "$(cat "$W/out")" = "$C1" ]; then ok "verify: prints the commit"; else bad "verify: printed $(cat "$W/out")"; fi
RC_COHERENCE_CMD=false run 1 "verify: coherence fails at the commit" verify "$ID1"
run 1 "verify: the ref does not exist" verify "20000103T000000Z-${C1:0:7}"
run 1 "verify: a malformed id" verify "rc-1"
run 1 "verify: the commit is not on main" verify "20000102T000000Z-${SIDE:0:7}"
git -C "$W/seed" push -q origin "$C1:refs/heads/rc/20000104T000000Z-0000000"
run 1 "verify: the id does not end in the commit" verify "20000104T000000Z-0000000"

# prune: 13 candidates of the id shape, one named by a gate record; the newest ten stay.
for i in 01 02 03 04 05 06 07; do git -C "$W/seed" push -q origin "$C1:refs/heads/rc/199901${i}T000000Z-${C1:0:7}"; done
git -C "$W/seed" push -q origin "$C1:refs/heads/rc/nested/keep"
printf '{"candidate": {"id": "19990101T000000Z-%s", "commit": "%s"}}\n' "${C1:0:7}" "$C1" > "$W/seed/docs/ledger/acceptance/r1.json"
commit "a gate record"
BEFORE="$(git -C "$W/work" ls-remote origin 'refs/heads/rc/*' | cut -f2 | sort)"
run 0 "prune: dry run" prune --dry-run
if [ "$(git -C "$W/work" ls-remote origin 'refs/heads/rc/*' | cut -f2 | sort)" = "$BEFORE" ]; then ok "prune: a dry run deletes nothing"; else bad "prune: a dry run deleted a ref"; fi
WANT="$(printf '19990102T000000Z-%s\n19990103T000000Z-%s\n19990104T000000Z-%s\n' "${C1:0:7}" "${C1:0:7}" "${C1:0:7}")"
if [ "$(cat "$W/out")" = "$WANT" ]; then ok "prune: a dry run names the three to delete"; else bad "prune: dry run named: $(tr '\n' ' ' < "$W/out")"; fi
run 0 "prune" prune
LEFT="$(git -C "$W/work" ls-remote origin 'refs/heads/rc/*' | cut -f2 | sed 's#^refs/heads/rc/##' | sort)"
if [ "$(printf '%s\n' "$LEFT" | wc -l | tr -d ' ')" = 12 ] && printf '%s\n' "$LEFT" | grep -c -x -F "19990101T000000Z-${C1:0:7}" >/dev/null \
  && printf '%s\n' "$LEFT" | grep -c -x -F "nested/keep" >/dev/null && ! printf '%s\n' "$LEFT" | grep -c -x -F "19990104T000000Z-${C1:0:7}" >/dev/null; then
  ok "prune: the named one, the newest ten and the other ref stay"
else
  bad "prune: left $(printf '%s\n' "$LEFT" | tr '\n' ' ')"
fi
echo '{not json' > "$W/seed/docs/ledger/acceptance/r2.json"; commit "a broken record"
git -C "$W/seed" push -q origin "$C1:refs/heads/rc/19980101T000000Z-${C1:0:7}"
run 4 "prune: a gate record cannot be read" prune
if git -C "$W/work" ls-remote origin 'refs/heads/rc/*' | grep -c -F "19980101T000000Z" >/dev/null; then ok "prune: nothing is deleted when a record cannot be read"; else bad "prune: deleted a ref"; fi

# content after version (#7922): the version a pin names must hold every file of its chart.
# The bp-harbor 1.2.55 shape: the release of the next version lost its push, so main kept the
# old version line under a later template change. Each cut below is a dry run with the
# coherence stand-in replaced, so only scripts/check-chart-content-after-version.py decides.
APP="$W/seed/platform/app/chart"
LIB="$W/seed/platform/lib/chart"
ALLOWF="$W/seed/scripts/chart-content-after-version.allow"
app() { # app <version> <appVersion>: platform/app/chart, with a file:// dependency on platform/lib/chart
  mkdir -p "$APP/templates"
  printf 'apiVersion: v2\nname: bp-app\nversion: %s\nappVersion: "%s"\ndependencies:\n  - name: bp-lib\n    version: "0.1.0"\n    repository: "file://../../lib/chart"\n' \
    "$1" "$2" > "$APP/Chart.yaml"
}
dry() { RC_COHERENCE_CMD=true run "$1" "$2" cut --dry-run; } # dry <expected exit> <name>
says() { # says <name> <text>: the stderr of the last run holds <text>
  if grep -c -F -- "$2" "$W/err" >/dev/null; then ok "$1"; else bad "$1: stderr lacks: $2"; sed 's/^/     | /' "$W/err"; fi
}
lacks() { # lacks <name> <text>: the stderr of the last run does not hold <text>
  if grep -c -F -- "$2" "$W/err" >/dev/null; then bad "$1: stderr holds: $2"; sed 's/^/     | /' "$W/err"; else ok "$1"; fi
}
mkdir -p "$LIB/templates"
printf 'apiVersion: v2\nname: bp-lib\ntype: library\nversion: 0.1.0\n' > "$LIB/Chart.yaml"
echo '{{- define "lib.x" }}one{{ end }}' > "$LIB/templates/_x.tpl"
app 0.1.0 1.0; echo 'kind: ConfigMap # one' > "$APP/templates/cm.yaml"; commit "app: a new chart and a library"
N="$(rcount)"
dry 0 "content: a new chart, its files and its version in one commit"
echo 'kind: ConfigMap # two' > "$APP/templates/cm.yaml"; commit "app: a template change after the version"
T1="$(head_of HEAD)"
dry 6 "content: a template change after the version is refused"
says "content: names the chart and its version" "FAIL platform/app/chart: version 0.1.0"
says "content: names the later commit" "after: ${T1:0:9} "
says "content: says the published version lacks it" "the published 0.1.0 lacks them"
if [ "$(rcount)" = "$N" ]; then ok "content: a refused cut creates no ref"; else bad "content: a ref was created"; fi
git -C "$W/seed" push -q origin "$T1:refs/heads/rc/20000105T000000Z-${T1:0:7}"
run 1 "verify: a chart's files changed after its version" verify "20000105T000000Z-${T1:0:7}"
says "verify: names the chart" "FAIL platform/app/chart: version 0.1.0"
app 0.1.1 1.0; commit "app: 0.1.1, as the release writer writes it"
dry 0 "content: a later version bump covers the change"
app 0.1.1 1.1; commit "app: appVersion only"
T2="$(head_of HEAD)"
dry 6 "content: a change to the other lines of Chart.yaml is refused"
says "content: names the Chart.yaml commit" "after: ${T2:0:9} "
app 0.1.2 1.1; commit "app: 0.1.2"
dry 0 "content: the version bump after it covers it"
echo '{{- define "lib.x" }}two{{ end }}' > "$LIB/templates/_x.tpl"; commit "lib: a change to the library"
T3="$(head_of HEAD)"
dry 6 "content: a change to a file:// dependency after the consumer's version is refused"
says "content: names the consumer and the dependency folder" "changed platform/app/chart platform/lib/chart"
says "content: names the dependency commit" "after: ${T3:0:9} "
lacks "content: a library chart itself is not refused (never published)" "FAIL platform/lib/chart"

# An allow entry, read from the commit that is cut, covers its chart only at its version and
# up to its commit; any other entry covers nothing.
printf '# a comment\nplatform/app/chart 0.1.2 %s 0.1.2 was published from this commit\n' "$T3" > "$ALLOWF"; commit "allow: app 0.1.2 up to the library change"
dry 0 "allow: an entry covers its chart at its version up to its commit"
says "allow: the covered chart is named" "allowed platform/app/chart: version 0.1.2"
printf 'platform/app/chart 0.1.1 %s another version\n' "$T3" > "$ALLOWF"; commit "allow: another version"
dry 6 "allow: an entry for another version covers nothing"
says "allow: says the versions differ" "names version 0.1.1, the chart is at 0.1.2"
printf 'platform/app/chart 0.1.2 %s not on main\n' "$SIDE" > "$ALLOWF"; commit "allow: a commit that is not on main"
dry 6 "allow: an entry whose commit is not an ancestor covers nothing"
says "allow: says the commit is not an ancestor" "names ${SIDE:0:9}, which is not"
printf 'platform/cilium/chart 1.0.1 %s another chart\n' "$T3" > "$ALLOWF"; commit "allow: another chart"
dry 6 "allow: an entry for another chart does not cover this one"
says "allow: the needless entry is named" "platform/cilium/chart needs no entry"
printf 'platform/app/chart 0.1.2 %s 0.1.2 was published from this commit\n' "$T3" > "$ALLOWF"; commit "allow: app again"
echo 'kind: ConfigMap # three' > "$APP/templates/cm.yaml"; commit "app: a change after the entry's commit"
T4="$(head_of HEAD)"
dry 6 "allow: a change after the entry's commit is refused"
says "allow: names the change after the entry" "after: ${T4:0:9} "
lacks "allow: the commits the entry covers are not listed" "after: ${T3:0:9} "
printf 'platform/app/chart 0.1.2\n' > "$ALLOWF"; commit "allow: a malformed entry"
dry 4 "allow: a malformed entry stops the cut, it is never read as no entry"
says "allow: names the malformed line" "chart-content-after-version.allow line 1"

# A shallow history hides the commit that set a version: the check cannot judge, never passes.
git clone -q --depth 1 "file://$W/origin.git" "$W/shallow" 2>/dev/null
rc=0; (cd "$W/shallow" && RC_COHERENCE_CMD=true bash "$TOOL" cut --dry-run) > "$W/out" 2> "$W/err" || rc=$?
if [ "$rc" -eq 4 ]; then ok "content: a shallow history stops the cut (exit 4)"; else bad "content: a shallow history: exit $rc, expected 4"; sed 's/^/     | /' "$W/err"; fi
says "content: says the history is shallow" "the history is shallow"

# The kernel rule compares upstream versions (cut run 44646900900, #8403): a file:// dependency
# of a kernel chart on a library chart of this repository is no upstream version, so its
# appearance or disappearance is no move; any other file:// dependency stops the cut (exit 4).
rm -f "$ALLOWF"; app 0.1.3 1.1
KLIB="$W/seed/platform/kube-access-lib/chart"
mkdir -p "$KLIB/templates" "$W/seed/platform/notlib/chart"
printf 'apiVersion: v2\nname: kube-access-lib\ntype: library\nversion: 0.1.0\n' > "$KLIB/Chart.yaml"
echo '{{- define "kal.x" }}x{{ end }}' > "$KLIB/templates/_x.tpl"
printf 'apiVersion: v2\nname: notlib\ntype: application # not a library\nversion: 0.1.0\n' > "$W/seed/platform/notlib/chart/Chart.yaml"
commit "kernel: a library chart and an application chart in the repository"
RC_COHERENCE_CMD=true RC_CUT_TIME=29990301T000000Z run 0 "kernel: a candidate to compare with" cut
K1="$(cat "$W/out")"
KV=0
kchart() { # kchart <component> <upstream version> [<file:// path>...]: a new chart version each time
  local c="$1" up="$2" p n
  shift 2
  KV=$((KV + 1))
  {
    printf 'apiVersion: v2\nname: bp-%s\nversion: 9.0.%s\ndependencies:\n' "$c" "$KV"
    for p in "$@"; do
      n="${p%/chart}"
      printf '  - name: %s\n    version: "0.1.0"\n    repository: "file://%s"\n' "${n##*/}" "$p"
    done
    printf '  - name: %s\n    version: "%s"\n    repository: "https://example.invalid"\n' "$c" "$up"
  } > "$W/seed/platform/$c/chart/Chart.yaml"
}
L=../../kube-access-lib/chart
for c in flux:2.0.0 crossplane:1.0.0 cnpg:1.0.0 cert-manager:1.0.0; do kchart "${c%%:*}" "${c#*:}" "$L"; done
commit "kernel: four kernel charts gain the library, no upstream version moves"
dry 0 "kernel: (a) four charts gain a file:// library dependency, no upstream version moved"
says "kernel: (a) says none moved" "kernel components moved since rc/$K1: none"
kchart flux 2.0.0 "$L" ../../notlib/chart; commit "kernel: a file:// dependency on an application chart"
dry 4 "kernel: (d) a file:// dependency on a chart that is not a library is refused"
says "kernel: (d) names the chart and the dependency" "kernel chart platform/flux/chart: the dependency notlib=0.1.0 (file://../../notlib/chart)"
says "kernel: (d) says it is not a library" "platform/notlib/chart/Chart.yaml does not say type: library"
kchart flux 2.0.0 "$L" ../../missing/chart; commit "kernel: a file:// path that does not exist"
dry 4 "kernel: (e) a file:// path that does not exist is refused"
says "kernel: (e) names the chart and the path" "kernel chart platform/flux/chart: the dependency missing=0.1.0 (file://../../missing/chart)"
says "kernel: (e) says it does not exist" "platform/missing/chart/Chart.yaml does not exist"
kchart flux 2.0.0 "$L"; kchart cilium 1.0.2 "$L"; kchart kyverno 1.0.0 "$L"
commit "kernel: one upstream move, and the library in two more charts"
dry 0 "kernel: (b) one upstream version moved and a library was added"
says "kernel: (b) names only the upstream move" "kernel components moved since rc/$K1: cilium (cilium=1.0.1 -> cilium=1.0.2)"
kchart openbao 1.0.1 "$L"; commit "kernel: a second upstream move"
dry 2 "kernel: (c) two upstream versions moved"
says "kernel: (c) says two moved" "refused: 2 kernel components moved since rc/$K1"
says "kernel: (c) names openbao" "  openbao (openbao=1.0.0 -> openbao=1.0.1)"
lacks "kernel: (c) a library dependency is never a move" "kube-access-lib=0.1.0"
says "kernel: (c) says no decision record allows it" "no decision record in docs/adr allows kernel moves"
# One accepted decision record may allow exactly one transition (ADR-0040): the earlier candidate,
# the components that moved and their versions, read at the commit that is cut.
mkdir -p "$W/seed/docs/adr"
printf '# ADR-0040 - a test record\n\nStatus: Accepted\nAllows-Kernel-Moves-After: rc/%s\nAllows-Kernel-Move: cilium (cilium=1.0.1 -> cilium=1.0.2)\nAllows-Kernel-Move: openbao (openbao=1.0.0 -> openbao=1.0.1)\n' "$K1" > "$W/seed/docs/adr/0040-kernel.md"
commit "kernel: a decision record allows the two moves"
dry 0 "kernel: (f) an accepted decision record allows exactly these two moves"
says "kernel: (f) names the record" "allowed by ADR-0040 (docs/adr/0040-kernel.md): the 2 kernel moves since rc/$K1"
kchart kyverno 1.0.1 "$L"; commit "kernel: a third move the record does not name"
dry 2 "kernel: (f) a third move is refused"
says "kernel: (f) names the move the record does not allow" "kyverno (kyverno=1.0.0 -> kyverno=1.0.1) moved, and docs/adr/0040-kernel.md does not allow it"
kchart kyverno 1.0.0 "$L"; sed -i 's/^Status: Accepted$/Status: Proposed/' "$W/seed/docs/adr/0040-kernel.md"; commit "kernel: the record is not accepted"
dry 2 "kernel: (f) a record that is not accepted allows nothing"
says "kernel: (f) says the record is not accepted" "docs/adr/0040-kernel.md allows kernel moves but does not hold the line 'Status: Accepted'"
sed -i 's/^Status: Proposed$/Status: Accepted/' "$W/seed/docs/adr/0040-kernel.md"
kchart cilium 1.0.1 "$L"; kchart openbao 1.0.0 "$L"; commit "kernel: the upstream versions of rc/$K1 again"
RC_COHERENCE_CMD=true RC_CUT_TIME=29990302T000000Z run 0 "kernel: a candidate whose kernel charts have the library" cut
K2="$(cat "$W/out")"
says "kernel: a cut with the library added says none moved" "kernel components moved since rc/$K1: none"
kchart cilium 1.0.2 "$L"; kchart openbao 1.0.1 "$L"; commit "kernel: the same two moves after the next candidate"
dry 2 "kernel: (g) the record allows its transition once: not after the next candidate"
says "kernel: (g) says the record names another earlier candidate" "docs/adr/0040-kernel.md allows the kernel moves after rc/$K1, not after rc/$K2"
for c in cilium:1.0.1 flux:2.0.0 crossplane:1.0.0 openbao:1.0.0 kyverno:1.0.0 cnpg:1.0.0 cert-manager:1.0.0; do kchart "${c%%:*}" "${c#*:}"; done
commit "kernel: every kernel chart drops the library"
dry 0 "kernel: the library dependency goes, no upstream version moved"
says "kernel: a library that goes is no move" "kernel components moved since rc/$K2: none"

# The cut makes the release writer's one commit (tools/guards/cmd/release-cut batch): the held
# pins reach main only in it, and a cut refuses to start without all a whole cut needs.
mkdir -p "$W/seed/deploy"
printf 'image: app:1.0.0\n' > "$W/seed/deploy/pins.yaml"; commit "batch: a pin on main"
# The image writer holds the pin in release/pending:pins.jsonl (release-cut hold); the cut applies it.
# The pushed cut, its guards and its release are the Go tests of tools/guards/cmd/release-cut.
BATCH=1
(cd "$(dirname "$(readlink -f "$TOOL")")/../tools/guards/cmd/release-cut" && go build -o "$W/release-cut" .) || bad "batch: release-cut does not build"
pending() { # pending <line>: the image writer holds deploy/pins.yaml = <line> in release/pending
  printf '%s\n' "$1" > "$W/seed/deploy/pins.yaml"
  "$W/release-cut" hold -workflow .github/workflows/build-app.yaml -source HEAD -repo "$W/seed" -message "deploy: $1 [skip ci]" -- deploy/pins.yaml > /dev/null || bad "batch: the hold failed"
  git -C "$W/seed" checkout -q -- deploy/pins.yaml
}
ref() { git -C "$W/work" ls-remote origin "refs/heads/$1" | cut -f1; }
M0="$(ref main)"; N0="$(rcount)"
pending 'image: app:1.0.1'
P1="$(ref release/pending)"
if [ "$(git -C "$W/seed" ls-tree --name-only -r "$P1")" = "pins.jsonl" ]; then ok "batch: release/pending holds only pins.jsonl"; else bad "batch: release/pending holds files of main"; fi
RC_COHERENCE_CMD=true RC_CUT_GUARDS=true RC_CUT_TIME=29990402T000000Z run 1 "batch: a cut without a registry refuses to start" cut
says "batch: names what the cut misses" "missing"
if [ "$(ref main)" = "$M0" ] && [ "$(rcount)" = "$N0" ] && [ "$(ref release/pending)" = "$P1" ]; then ok "batch: a cut refused at its start writes nothing"; else bad "batch: a refused cut moved main, rc or pending"; fi
# A guard of the cut reads the held pins from the fetched ref: the tool fetches it, in a clone that lacks it too.
git -C "$W/work" update-ref -d refs/remotes/origin/release/pending
RC_COHERENCE_CMD=true RC_CUT_GUARDS="[ \"\$(git rev-parse --verify --quiet refs/remotes/origin/release/pending)\" = $P1 ]" \
  run 0 "batch: the guards of a cut find the held pins fetched" cut --dry-run --commit "$M0"
RC_COHERENCE_CMD=true RC_CUT_GUARDS=true RC_CUT_TIME=29990402T000000Z run 0 "batch: a dry run makes and judges the cut's commit" cut --dry-run
says "batch: a dry run says the pins of the unpushed commit are not measured" "dry run: the commit of the cut is not pushed"
if [ "$(ref main)" = "$M0" ] && [ "$(ref release/pending)" = "$P1" ]; then ok "batch: a dry run pushes nothing"; else bad "batch: a dry run moved main or pending"; fi

# A provider that boots its control plane only from the pinned node content, and a release without
# that pin: refused, by a cut of main's head and by a cut of a commit given, before anything else.
VALUES="$W/seed/products/catalyst/chart/values.yaml"
content() { # content <digest> <version>: the pair on main
  printf 'provisioner:\n  nodeContentDigest: "%s"\n  nodeContentVersion: "%s"\n' "$1" "$2" > "$VALUES"; commit "node content: '$1' '$2'"
}
mkdir -p "$W/seed/products/catalyst/chart" "$W/seed/infra/node-content"
printf 'spec:\n  bootstrap: {controlPlaneNeedsNodeContent: true}\n' > "$W/seed/infra/providers/alpha/profile.yaml"
echo 'contentVersion: v1' > "$W/seed/infra/node-content/manifest.yaml"
mkdir -p "$W/seed/core/cmd/sovereign-ops"
echo 'package main' > "$W/seed/core/cmd/sovereign-ops/program.go"
echo 'COPY core/cmd/sovereign-ops/ ./' > "$W/seed/infra/node-content/Containerfile"
built() { # built <digest>: the pin says that the content was built from main's head
  printf 'builtFrom: "%s@%s"\n' "$(head_of HEAD)" "$1" > "$W/seed/infra/node-content/pin.yaml"; commit "node content: built from main"
}
content "" ""
RC_COHERENCE_CMD=true RC_CUT_GUARDS=true RC_CUT_TIME=29990402T000001Z run 1 "node content: a dry cut without the pin a provider needs is refused" cut --dry-run
says "node content: the refusal names the profile" "infra/providers/alpha/profile.yaml declares controlPlaneNeedsNodeContent"
says "node content: the refusal names the build that fills the pin" "Run .github/workflows/build-node-content.yaml"
RC_COHERENCE_CMD=true run 1 "node content: a commit given with --commit is refused too" cut --dry-run --commit "$(ref main)"
says "node content: names the build for a commit given" "Run .github/workflows/build-node-content.yaml"
CONTENT="sha256:$(printf 'a%.0s' {1..64})"
content "$CONTENT" v1
built "$CONTENT"
echo '// a newer program' >> "$W/seed/core/cmd/sovereign-ops/program.go"; commit "a newer first-boot program"
RC_COHERENCE_CMD=true RC_CUT_GUARDS=true RC_CUT_TIME=29990402T000001Z run 1 "node content: content older than its program is refused" cut --dry-run
says "node content: the refusal names the changed file" "core/cmd/sovereign-ops/program.go"
says "node content: the refusal names the commit that changed it" "a newer first-boot program"
RC_COHERENCE_CMD=true RC_CUT_TIME=29990402T000001Z run 1 "node content: older content is refused for a commit given" cut --dry-run --commit "$(ref main)"
built "$CONTENT"
RC_COHERENCE_CMD=true RC_CUT_GUARDS=true RC_CUT_TIME=29990402T000001Z run 0 "node content: the pair set, the dry cut passes" cut --dry-run
RC_COHERENCE_CMD=true RC_CUT_TIME=29990402T000001Z run 0 "node content: the pair set, a commit given passes" cut --dry-run --commit "$(ref main)"

# An image older than its code: a commit given is refused, and passes once the pin names the new build.
# The guard is the line of CUT_GUARDS, with the program of this tree on the checkout the cut makes.
# shellcheck disable=SC2016
IMAGES='at="$PWD"; cd '"$(dirname "$TOOL")/../tools/guards/cmd/release-cut"' && go run . images -repo "$at" >&2'
mkdir -p "$W/seed/.github/workflows" "$W/seed/app" "$W/seed/infra"
printf 'on:\n  push:\n    paths: [app/**]\nenv:\n  IMAGE: ghcr.io/openova-io/app\njobs:\n  build:\n    permissions:\n      packages: write\n    steps:\n      - uses: docker/build-push-action@v6\n' > "$W/seed/.github/workflows/build-app.yaml"
apppin() { printf 'image: ghcr.io/openova-io/app:%s\n' "$(git -C "$W/seed" rev-parse --short=7 HEAD)" > "$W/seed/infra/app.yaml"; commit "$1"; }
echo one > "$W/seed/app/main.go"; commit "images: the first code"; apppin "images: its build"
RC_CUT_GUARDS="$IMAGES" RC_COHERENCE_CMD=true RC_CUT_TIME=29990402T000001Z run 0 "images: a commit whose image is fresh passes" cut --dry-run --commit "$(ref main)"
echo two > "$W/seed/app/main.go"; commit "images: later code"
RC_CUT_GUARDS="$IMAGES" RC_COHERENCE_CMD=true run 1 "images: a commit whose image is older than its code is refused" cut --dry-run --commit "$(ref main)"
says "images: the refusal names the image" "older               openova-io/app"
says "images: the refusal names the change it lacks" "images: later code (app/main.go)"
apppin "images: the later build"

# The step "Cut, dry run" of .github/workflows/cut-release-candidate.yaml runs this cut with the
# registry and nothing else: no signing key or its password, no release writer's key, no git
# identity, no API token. Each of those once stopped the dry cut before it read the registry
# (#11208). Stubs stand in for the two reads of the registry (gh api, helm show) and refuse any
# other call; the dry run reads the version, says what it would publish, and ends on its own line.
: > "$W/seed/scripts/generate-catalog.py"
echo 'kind: ConfigMap # four' > "$APP/templates/cm.yaml"; commit "batch: a template change after 0.1.3, released by the cut"
M1="$(ref main)"
mkdir -p "$W/stub"
touch "$W/calls"
cat > "$W/stub/gh" <<STUB
#!/usr/bin/env bash
echo "\${0##*/} \$*" >> "$W/calls"
case "\${0##*/} \$1 \$2" in
  "gh api /orgs/openova-io/packages/container/bp-app/versions") printf '0.1.3\nsha256-0123.sig\n' ;;
  "helm show chart") [ "\$5" = 0.1.3 ] || { echo "Error: \${3#oci://}:\$5: not found" >&2; exit 1; }
    printf 'apiVersion: v2\nname: bp-app\nversion: 0.1.3\n' ;;
  *) echo "stub: \$* is not a read of the registry" >&2; exit 9 ;;
esac
STUB
chmod +x "$W/stub/gh"
for p in helm cosign syft; do cp "$W/stub/gh" "$W/stub/$p"; done
DRYSTEP="batch: the dry step's cut, with its environment only (registry; no key, no identity)"
rc=0
# shellcheck disable=SC2016
(cd "$W/work" && env -u GIT_AUTHOR_NAME -u GIT_AUTHOR_EMAIL -u GIT_COMMITTER_NAME -u GIT_COMMITTER_EMAIL \
  -u EMAIL -u RC_SIGN_KEY -u RELEASE_KEY -u COSIGN_PASSWORD -u ACTIONS_ID_TOKEN_REQUEST_URL \
  -u GH_TOKEN -u GITHUB_TOKEN -u ORIGIN_TOKEN \
  GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=user.useConfigOnly GIT_CONFIG_VALUE_0=true \
  ORIGIN_USER='robot$openova-warmup' RC_REGISTRY=oci://ghcr.io/openova-io PATH="$W/stub:$PATH" \
  RC_COHERENCE_CMD=true RC_CUT_GUARDS=true RC_CUT_TIME=29990403T000000Z \
  bash "$TOOL" cut --dry-run) > "$W/out" 2> "$W/err" || rc=$?
if [ "$rc" -eq 0 ]; then ok "$DRYSTEP (exit 0)"; else bad "$DRYSTEP: exit $rc, expected 0"; sed 's/^/     | /' "$W/err"; fi
says "batch: the dry step's cut reads the version and says what it would publish" "platform/app/chart 0.1.4 would be published and signed"
says "batch: the dry step's cut says its commit is not signed" "the cut's commit is not signed"
says "batch: the dry step's cut says the start check does not run" "the start check does not run"
says "batch: the dry step's cut ends on its own line" "would point at"
says "batch: the dry step's cut pushes nothing" "; nothing pushed"
if ! grep -q -v -x -F -e 'gh api /orgs/openova-io/packages/container/bp-app/versions --paginate --jq .[].metadata.container.tags[]?' \
  -e 'helm show chart oci://ghcr.io/openova-io/bp-app --version 0.1.3' -e 'helm show chart oci://ghcr.io/openova-io/bp-app --version 0.1.4' "$W/calls" \
  && grep -q '^helm show .* 0\.1\.4$' "$W/calls"; then
  ok "batch: the dry step's cut only reads the registry"
else
  bad "batch: the dry step's cut called more than the two reads"; sed 's/^/     | /' "$W/calls"
fi
if [ "$(ref main)" = "$M1" ] && [ "$(ref release/pending)" = "$P1" ] && [ "$(rcount)" = "$N0" ]; then ok "batch: the dry step's cut moves no ref"; else bad "batch: the dry step's cut moved main, pending or rc"; fi

# --base: the cut is made from that commit of main; what main merged behind it (the template change
# of bp-app above) is not in it. A cut that main moved past stands on main as a second parent.
rc=0
(cd "$W/work" && PATH="$W/stub:$PATH" RC_REGISTRY=oci://ghcr.io/openova-io RC_COHERENCE_CMD=true RC_CUT_GUARDS=true \
  RC_CUT_TIME=29990404T000000Z bash "$TOOL" cut --dry-run --base "$M1^") > "$W/out" 2> "$W/err" || rc=$?
if [ "$rc" -eq 0 ]; then ok "base: a dry cut from an earlier commit of main (exit 0)"; else bad "base: exit $rc, expected 0"; sed 's/^/     | /' "$W/err"; fi
if ! grep -q -F "platform/app/chart 0.1.4" "$W/err"; then ok "base: what main merged behind it is not released"; else bad "base: the cut releases what main merged behind its base"; fi
RC_COHERENCE_CMD=true run 4 "base: with --commit is refused" cut --base "$M1" --commit "$M1"
says "base: the refusal says to give one" "give one"
RC_COHERENCE_CMD=true run 4 "base: without a value" cut --base
# The help is the whole usage text: its first and its last verb, and both ways to name a commit.
run 0 "help" --help
for WORDS in 'cut [--commit <sha> | --base <sha>] [--dry-run]' 'made from ONE commit of main, --base' 'candidate.id. Prints each deleted id. Exit 0: done.'; do
  if grep -q -F -- "$WORDS" "$W/out"; then ok "help: says \"$WORDS\""; else bad "help: does not say \"$WORDS\""; fi
done
SECOND="$(git -C "$W/seed" commit-tree -p "$M1^" -m "a cut from the base" "$M1^^{tree}")"
JOIN="$(git -C "$W/seed" commit-tree -p "$M1" -p "$SECOND" -m "join" "$M1^{tree}")"
git -C "$W/seed" push -q "$(git -C "$W/work" remote get-url origin)" "$JOIN:refs/heads/main"
RC_COHERENCE_CMD=true RC_CUT_TIME=29990405T000000Z run 0 "base: a commit that reached main as a second parent can be a candidate" cut --dry-run --commit "$SECOND"

echo "passed $PASSED, failed $FAILED"
[ "$FAILED" -eq 0 ]
