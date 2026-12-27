#!/bin/sh
# release-region.sh - one region's part of delivering a release candidate to a
# Sovereign that has cut over (#7922).
#
# It runs inside the region whose Gitea it writes (a region's gitea-http answers
# only inside that region), makes no Kubernetes API call and does one phase:
#
#   stage    Clone this region's UPSTREAM_BRANCH, the branch Flux follows: the
#            release the region runs plus this Sovereign's own commits (the
#            variables of cutover step 05, upstream-flip, and anything the
#            sovereign-admin committed). Fetch rc/CANDIDATE from
#            UPSTREAM_REPO_URL and merge it. Every commit of the branch stays:
#            this is a merge, never a reset. Nothing is rewritten: the kit's
#            chart sources name their registry through those variables, so the
#            candidate's files hold for this region as they are. Push the
#            result as release/CANDIDATE. A conflict moves nothing and names
#            each file. DRY_RUN=true reports and pushes nothing.
#   check    release/CANDIDATE is still STAGED_SHA and UPSTREAM_BRANCH is still
#            MAIN_SHA, the commit the staged one was merged onto: a promote is a
#            fast-forward.
#   promote  Push STAGED_SHA as UPSTREAM_BRANCH with a plain push, which the
#            server refuses unless it is a fast-forward. Never --force.
#   rollback (SOV-521) MAIN_SHA is the main recorded at the stage of the
#            request that promoted this region, STAGED_SHA the commit that
#            promote pushed. Refused unless UPSTREAM_BRANCH is still
#            STAGED_SHA. Push one commit whose tree is MAIN_SHA's and whose
#            parent is STAGED_SHA, with a plain push, a fast-forward the server
#            checks: Flux applies the earlier tree, the promoted commit stays in
#            the history, and nothing is forced. A branch that already is that
#            commit (an earlier rollback of the same promote) is left as it is.
#
# Output: log lines "[release <region>] ...", report lines
# "release-report region=<r> <kind> <text>" and one last line
# "release-result region=<r> phase=<phase> [main=<sha>] [candidate=<sha>] [staged=<sha>]".
# Phases: staged, up-to-date, dry-run, checked, promoted, rolled-back, conflict,
# moved, refused, failed.
# Exit: 0 done; 2 refused; 3 conflict; 4 the branch moved; 1 a tool failed.
#
# Environment: PHASE CANDIDATE REGION DRY_RUN MAIN_SHA STAGED_SHA UPSTREAM_REPO_URL
# UPSTREAM_BRANCH UPSTREAM_PREFIX GITEA_INTERNAL_URL GITEA_ORG GITEA_REPO
# GITEA_USERNAME GITEA_PAT GITEA_ADMIN_USERNAME GITEA_ADMIN_PASSWORD
# REPORT_MAX WORK MECHANISM_OUT CUTOVER_CHART_PATH CUTOVER_SLOT LIST_CHARTS
# RELEASE_FROM RELEASE_PUBLIC_KEY_B64 ORIGIN_REGISTRY_CA_B64.
set -eu
export HOME="${HOME:-/tmp}"
: "${REGION:=primary}" "${DRY_RUN:=false}" "${REPORT_MAX:=40}"
: "${MAIN_SHA:=}" "${STAGED_SHA:=}"
: "${CUTOVER_CHART_PATH:=platform/self-sovereign-cutover/chart}"
: "${CUTOVER_SLOT:=clusters/_template/bootstrap-kit/06a-bp-self-sovereign-cutover.yaml}"
export GIT_AUTHOR_NAME=sovereign-release GIT_COMMITTER_NAME=sovereign-release
export GIT_AUTHOR_EMAIL=release@sovereign.invalid GIT_COMMITTER_EMAIL=release@sovereign.invalid
export GIT_TERMINAL_PROMPT=0

say() { echo "[release ${REGION}] $*"; }
report() { echo "release-report region=${REGION} $*"; }
result() { echo "release-result region=${REGION} $*"; }
refuse() { report "reason $*"; say "REFUSED: $*"; result "phase=refused"; exit 2; }
fail() { report "reason $*"; say "FAILED: $*"; result "phase=failed"; exit 1; }

printf '%s\n' "${CANDIDATE:-}" | grep -Eqx '[0-9]{8}T[0-9]{6}Z-[0-9a-f]{7}' \
  || refuse "'${CANDIDATE:-}' is not a candidate id (<yyyymmddThhmmssZ>-<first 7 hex of the commit>)"
case "${PHASE:-}" in stage|check|promote|rollback) ;; *) refuse "unknown phase '${PHASE:-}'" ;; esac
for v in UPSTREAM_REPO_URL UPSTREAM_BRANCH UPSTREAM_PREFIX GITEA_INTERNAL_URL GITEA_ORG GITEA_REPO GITEA_USERNAME; do
  eval "[ -n \"\${${v}:-}\" ]" || fail "${v} is empty"
done
# CTL-801: a follower region's Gitea has its own database, which holds no token
# of the writer's. A follower's Job (the follower mirror Job of the installed
# cutover chart) brings this region's admin credential instead of a token: mint
# a token of this region's database with it (at GITEA_INTERNAL_URL, checked
# above), the way the cutover's follower legs do (followerGiteaToken of the
# cutover chart), and revoke it at exit.
# admin_curl: curl with the admin credential on its standard input (-K -), not
# in its arguments.
admin_curl() {
  printf 'user = "%s"\n' "$(printf '%s' "${GITEA_ADMIN_USERNAME}:${GITEA_ADMIN_PASSWORD}" | sed 's/[\\"]/\\&/g')" | curl -K - "$@"
}
if [ -z "${GITEA_PAT:-}" ] && [ -n "${GITEA_ADMIN_USERNAME:-}" ] && [ -n "${GITEA_ADMIN_PASSWORD:-}" ]; then
  mint_url="${GITEA_INTERNAL_URL%/}/api/v1/users/${GITEA_ADMIN_USERNAME}/tokens"
  mint_name="release-follower-$(date +%s)"
  for _try in 1 2 3 4 5 6; do
    GITEA_PAT=$(admin_curl -fsS --max-time 40 -X POST -H "Content-Type: application/json" \
      -d "{\"name\":\"${mint_name}\",\"scopes\":[\"all\"]}" "${mint_url}" 2>/dev/null | grep -o '"sha1":"[^"]*"' | sed -E 's/"sha1":"([^"]*)"/\1/' || true)
    [ -n "${GITEA_PAT}" ] && break
    say "mint attempt ${_try}/6 of a token of this region's Gitea failed; retrying in 15s"
    sleep 15
  done
  [ -z "${GITEA_PAT}" ] || trap 'admin_curl -fsS -o /dev/null --max-time 40 -X DELETE "${mint_url}/${mint_name}" 2>/dev/null || say "could not revoke the token ${mint_name}"' EXIT
fi
[ -n "${GITEA_PAT:-}" ] || fail "no Gitea token in this region"

rc_ref="rc/${CANDIDATE}"
staging="release/${CANDIDATE}"
branch="${UPSTREAM_BRANCH}"
local_url="${GITEA_INTERNAL_URL%/}/${GITEA_ORG}/${GITEA_REPO}.git"
token_auth=$(printf '%s' "${GITEA_USERNAME}:${GITEA_PAT}" | base64 | tr -d '\n')
work="${WORK:-$(mktemp -d)}"
mkdir -p "${work}"
# Both values reach sed and git by a file and by the environment, never as an
# argument: every process of the machine can read the arguments of the others.
(umask 077; printf 's#%s#REDACTED#g\ns#%s#REDACTED#g\n' "${GITEA_PAT}" "${token_auth}" > "${work}/redact.sed")
redact() { sed -f "${work}/redact.sed"; }
# g: git against this region's Gitea. The token rides a header, never the URL.
g() { GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=http.extraHeader GIT_CONFIG_VALUE_0="Authorization: Basic ${token_auth}" git -c http.lowSpeedLimit=1000 -c http.lowSpeedTime=600 "$@"; }
remote_sha() { g ls-remote "${local_url}" "refs/heads/$1" 2>"${work}/ls.err" | cut -f1 | head -n 1; }
retry3() { _n=1; while :; do if "$@"; then return 0; fi; [ "${_n}" -ge 3 ] && return 1; _n=$((_n+1)); sleep 10; done; }

kit="clusters/_template/bootstrap-kit"
# chart_pins <version> <file>: into <file>, "<chart>\t<tag>" per line, the chart
# pins of release <version>, as closure-copy --list-charts writes them, with
# the release key the bootstrap hands over (RELEASE_PUBLIC_KEY_B64) and the
# origin's CA when the release base names one (ORIGIN_REGISTRY_CA_B64).
chart_pins() {
  set -- "$1" "$2"
  if [ -n "${ORIGIN_REGISTRY_CA_B64:-}" ]; then
    printf '%s' "${ORIGIN_REGISTRY_CA_B64}" | base64 -d >"${work}/origin-ca.pem" && set -- "$@" --from-ca "${work}/origin-ca.pem"
  fi
  _v="$1" _o="$2"; shift 2
  ${LIST_CHARTS} --list-charts "${_o}" --version "${_v}" "$@" >"${work}/list.err" 2>&1
}

stage() {
  say "stage ${rc_ref} onto ${branch} of ${local_url} (dry run: ${DRY_RUN})"
  up_rc=0
  up_line=$(git ls-remote --exit-code "${UPSTREAM_REPO_URL}" "refs/heads/${rc_ref}" 2>"${work}/up.err") || up_rc=$?
  case "${up_rc}" in
    0) ;;
    2) refuse "${rc_ref} does not exist at ${UPSTREAM_REPO_URL}" ;;
    *) fail "cannot read the refs of ${UPSTREAM_REPO_URL}: $(tail -n 1 "${work}/up.err")" ;;
  esac
  cand=$(printf '%s\n' "${up_line}" | head -n 1 | cut -f1)
  case "${cand}" in
    "${CANDIDATE##*-}"*) ;;
    *) refuse "${rc_ref} points at ${cand}, which does not end the id ${CANDIDATE}" ;;
  esac

  rm -rf "${work}/repo"
  if ! retry3 g clone --quiet --branch "${branch}" "${local_url}" "${work}/repo" 2>"${work}/clone.err"; then
    fail "cannot clone ${branch} of ${local_url}: $(redact <"${work}/clone.err" | tail -n 1)"
  fi
  cd "${work}/repo"
  before=$(git rev-parse HEAD)
  if ! retry3 git fetch --quiet --no-tags "${UPSTREAM_REPO_URL}" "+refs/heads/${rc_ref}:refs/remotes/upstream/${rc_ref}" 2>"${work}/fetch.err"; then
    fail "cannot fetch ${rc_ref} from ${UPSTREAM_REPO_URL}: $(tail -n 1 "${work}/fetch.err")"
  fi
  got=$(git rev-parse "refs/remotes/upstream/${rc_ref}^{commit}")
  [ "${got}" = "${cand}" ] || fail "fetched ${got} for ${rc_ref}, the ref list said ${cand}"

  if git merge-base --is-ancestor "${cand}" "${before}"; then
    report "nothing to deliver: ${branch} (${before}) already contains ${rc_ref} (${cand})"
    staged="${before}"
  else
    base=$(git merge-base "${before}" "${cand}") || refuse "${branch} and ${rc_ref} share no history"
    report "commits $(git rev-list --count "${base}..${cand}") from ${base} (the release this region runs) to ${rc_ref}; $(git rev-list --count "${base}..${before}") commit(s) of this Sovereign on ${branch} are kept"
    git log --format='%h %s' "${base}..${cand}" | head -n "${REPORT_MAX}" | while IFS= read -r l; do report "commit ${l}"; done

    git checkout --quiet -B "${staging}" "${before}"
    merge_msg="release: deliver ${rc_ref} (${cand}) onto ${branch}"
    if ! git merge --no-ff --no-edit -m "${merge_msg}" "${cand}" >"${work}/merge.log" 2>&1; then
      conflicts=$(git diff --name-only --diff-filter=U)
      [ -n "${conflicts}" ] || fail "git merge failed without a conflict: $(tail -n 1 "${work}/merge.log")"
      git merge --abort
      for f in ${conflicts}; do report "conflict ${f}"; done
      say "CONFLICT: ${rc_ref} and this Sovereign's commits on ${branch} change the same files; nothing was pushed, ${branch} is still ${before}"
      result "phase=conflict main=${before} candidate=${cand}"
      exit 3
    fi
    [ -d "${kit}" ] || refuse "${kit} is not in the merged tree"
    staged=$(git rev-parse HEAD)
    git merge-base --is-ancestor "${before}" "${staged}" || fail "the staged commit does not contain ${branch}"
    git merge-base --is-ancestor "${cand}" "${staged}" || fail "the staged commit does not contain ${rc_ref}"

    # The charts the candidate moves: the chart pins of the release this region
    # runs (RELEASE_FROM) against the candidate's, each read by
    # `sovereign-ops closure-copy --list-charts` (LIST_CHARTS: the command with
    # its origin flags) from the release's signed bill of materials, which it
    # verifies and copies nothing. The release base sets LIST_CHARTS; the
    # bootstrap sets RELEASE_FROM from <region>.release, which a promote records
    # in the state: it is empty only before the first promote of this region
    # (or after a rollback), and the report says so.
    if [ -z "${RELEASE_FROM:-}" ]; then
      report "charts not listed: the release this region runs is not recorded (no promote recorded one: a first release, or a rollback since)"
    elif [ -z "${LIST_CHARTS:-}" ]; then
      report "charts not listed: the release base sets no LIST_CHARTS (a cutover chart older than this release)"
    elif chart_pins "${RELEASE_FROM}" "${work}/pins.before" && chart_pins "${CANDIDATE}" "${work}/pins.staged"; then
      awk -F '\t' 'NR == FNR {o[$1] = $2; next} {n[$1] = $2}
        END {
          for (c in n) if (!(c in o)) print "chart " c " new " n[c]; else if (o[c] != n[c]) print "chart " c " " o[c] " -> " n[c]
          for (c in o) if (!(c in n)) print "chart " c " removed " o[c]
        }' "${work}/pins.before" "${work}/pins.staged" | sort | head -n "${REPORT_MAX}" | while IFS= read -r l; do report "${l}"; done
    else
      report "charts not listed: closure-copy --list-charts failed: $(tail -n 1 "${work}/list.err")"
    fi
    git diff --unified=0 --no-color "${before}" "${staged}" -- '*values.yaml' \
      | awk '/^\+\+\+ / {f = substr($2, 3); next} /^\+[ \t]*(image|repository|tag):/ {l = $0; sub(/^\+[ \t]*/, "", l); print "image " f ": " l}' \
      | head -n "${REPORT_MAX}" | while IFS= read -r l; do report "${l}"; done
  fi

  # The release mechanism (#7938): the primary's stage exports the cutover chart
  # and its kit slot from the staged commit, for release-run.sh to verify and
  # render. ".candidate" says whether a commit of this Sovereign changed the
  # chart folder: the mechanism must be the candidate's own.
  if [ -n "${MECHANISM_OUT:-}" ]; then
    rm -rf "${MECHANISM_OUT}"; mkdir -p "${MECHANISM_OUT}"
    { git archive -o "${work}/mech.tar" "${staged}" -- "${CUTOVER_CHART_PATH}" "${CUTOVER_SLOT}" && tar -xf "${work}/mech.tar" -C "${MECHANISM_OUT}"; } 2>"${work}/mech.err" \
      || fail "cannot export ${CUTOVER_CHART_PATH} and ${CUTOVER_SLOT} of the staged commit: $(tail -n 1 "${work}/mech.err")"
    if git diff --quiet "${cand}" "${staged}" -- "${CUTOVER_CHART_PATH}"; then echo same; else echo changed; fi >"${MECHANISM_OUT}/.candidate"
    git rev-parse "${staged}:${CUTOVER_CHART_PATH}" >"${MECHANISM_OUT}/.tree"
  fi

  if [ "${DRY_RUN}" = "true" ]; then
    report "dry run: nothing was pushed"
    result "phase=dry-run main=${before} candidate=${cand} staged=${staged}"
    return 0
  fi
  # The candidate ref is immutable: a different commit under its name is refused.
  # The staging branch is read by nothing but this release's prewarm; a new
  # staging replaces an earlier one. The branch Flux follows is not pushed here.
  if ! g push --quiet "${local_url}" "${cand}:refs/heads/${rc_ref}" "+${staged}:refs/heads/${staging}" 2>"${work}/push.err"; then
    fail "cannot push ${rc_ref} and ${staging} to ${local_url}: $(redact <"${work}/push.err" | tail -n 1)"
  fi
  [ "$(remote_sha "${staging}")" = "${staged}" ] || fail "${staging} at ${local_url} is not ${staged} after the push"
  if [ "${staged}" = "${before}" ]; then
    result "phase=up-to-date main=${before} candidate=${cand} staged=${staged}"
  else
    result "phase=staged main=${before} candidate=${cand} staged=${staged}"
  fi
}

# verify sets now_main. It exits when the staged commit is not the recorded one
# or when the branch moved after the release was merged onto it.
verify() {
  if [ -z "${MAIN_SHA}" ] || [ -z "${STAGED_SHA}" ]; then refuse "no staged commit is recorded for this region"; fi
  now_staged=$(remote_sha "${staging}")
  [ "${now_staged}" = "${STAGED_SHA}" ] || refuse "${staging} is ${now_staged:-absent}, not the staged ${STAGED_SHA}"
  now_main=$(remote_sha "${branch}")
  [ -n "${now_main}" ] || fail "cannot read ${branch} of ${local_url}: $(redact <"${work}/ls.err" | tail -n 1)"
  [ "${now_main}" = "${STAGED_SHA}" ] && return 0
  if [ "${now_main}" != "${MAIN_SHA}" ]; then
    report "reason ${branch} moved from ${MAIN_SHA} to ${now_main} after the release was staged"
    say "MOVED: ${branch} is ${now_main}, the release was merged onto ${MAIN_SHA}; nothing was pushed"
    result "phase=moved main=${now_main} staged=${STAGED_SHA}"
    exit 4
  fi
}

check() {
  verify
  if [ "${now_main}" = "${STAGED_SHA}" ]; then
    result "phase=promoted main=${now_main} staged=${STAGED_SHA}"
  else
    result "phase=checked main=${now_main} staged=${STAGED_SHA}"
  fi
}

promote() {
  verify
  if [ "${now_main}" = "${STAGED_SHA}" ]; then
    result "phase=promoted main=${now_main} staged=${STAGED_SHA}"
    return 0
  fi
  git init --quiet --bare "${work}/promote.git"
  # Enough history to hold MAIN_SHA as an ancestor of the staged commit (it is
  # two or three parents down), so git can see the push is a fast-forward.
  if ! retry3 g --git-dir="${work}/promote.git" fetch --quiet --depth=5 "${local_url}" \
      "+refs/heads/${staging}:refs/heads/staged" "+refs/heads/${branch}:refs/heads/main-now" 2>"${work}/pfetch.err"; then
    fail "cannot fetch ${staging} from ${local_url}: $(redact <"${work}/pfetch.err" | tail -n 1)"
  fi
  [ "$(git --git-dir="${work}/promote.git" rev-parse refs/heads/staged)" = "${STAGED_SHA}" ] || refuse "${staging} changed while it was fetched"
  if ! g --git-dir="${work}/promote.git" push --quiet "${local_url}" "${STAGED_SHA}:refs/heads/${branch}" 2>"${work}/ppush.err"; then
    report "reason the push of ${STAGED_SHA} as ${branch} was refused: $(redact <"${work}/ppush.err" | tail -n 1)"
    result "phase=moved main=$(remote_sha "${branch}") staged=${STAGED_SHA}"
    exit 4
  fi
  [ "$(remote_sha "${branch}")" = "${STAGED_SHA}" ] || fail "${branch} at ${local_url} is not ${STAGED_SHA} after the push"
  say "${branch} moved ${MAIN_SHA} -> ${STAGED_SHA}; Flux applies it on its next interval"
  result "phase=promoted main=${STAGED_SHA} staged=${STAGED_SHA}"
}

# rollback: put this region back to MAIN_SHA, the main recorded at the stage of
# the request whose promote pushed STAGED_SHA, as one commit on top of it.
rollback() {
  if [ -z "${MAIN_SHA}" ] || [ -z "${STAGED_SHA}" ]; then refuse "no promote of ${rc_ref} is recorded for this region"; fi
  rb="${work}/rollback.git"
  git init --quiet --bare "${rb}"
  # The recorded main is two or three parents below the promoted commit, so a
  # shallow fetch holds it; a branch with a longer history of its own since is
  # fetched in full.
  if ! retry3 g --git-dir="${rb}" fetch --quiet --depth=5 "${local_url}" "+refs/heads/${branch}:refs/heads/main-now" 2>"${work}/rfetch.err"; then
    fail "cannot fetch ${branch} from ${local_url}: $(redact <"${work}/rfetch.err" | tail -n 1)"
  fi
  if ! git --git-dir="${rb}" cat-file -e "${MAIN_SHA}^{commit}" 2>/dev/null; then
    retry3 g --git-dir="${rb}" fetch --quiet --unshallow "${local_url}" "+refs/heads/${branch}:refs/heads/main-now" 2>"${work}/rfetch.err" || true
  fi
  now_main=$(git --git-dir="${rb}" rev-parse refs/heads/main-now)
  main_tree=$(git --git-dir="${rb}" rev-parse -q --verify "${MAIN_SHA}^{tree}" 2>/dev/null || true)
  if [ "${now_main}" != "${STAGED_SHA}" ]; then
    if [ -n "${main_tree}" ] && [ "$(git --git-dir="${rb}" rev-parse -q --verify "${now_main}^1" 2>/dev/null || true)" = "${STAGED_SHA}" ] \
        && [ "$(git --git-dir="${rb}" rev-parse "${now_main}^{tree}")" = "${main_tree}" ]; then
      report "already rolled back: ${branch} is ${now_main}, the tree of ${MAIN_SHA} on top of ${STAGED_SHA}; nothing was pushed"
      result "phase=rolled-back main=${now_main} staged=${STAGED_SHA}"
      return 0
    fi
    report "reason ${branch} is ${now_main}, not ${STAGED_SHA}, the commit the promote of ${rc_ref} pushed: it moved after the promote"
    say "MOVED: ${branch} is ${now_main}, the promote of ${rc_ref} pushed ${STAGED_SHA}; nothing was pushed"
    result "phase=moved main=${now_main} staged=${STAGED_SHA}"
    exit 4
  fi
  [ -n "${main_tree}" ] || refuse "${MAIN_SHA}, the main recorded at the stage, is not in the history of ${branch}"
  if [ "$(git --git-dir="${rb}" rev-parse "${STAGED_SHA}^{tree}")" = "${main_tree}" ]; then
    report "nothing to roll back: ${STAGED_SHA} has the tree of ${MAIN_SHA}"
    result "phase=rolled-back main=${now_main} staged=${STAGED_SHA}"
    return 0
  fi
  new=$(git --git-dir="${rb}" commit-tree "${main_tree}" -p "${STAGED_SHA}" \
    -m "release: roll back ${branch} of region ${REGION} to ${MAIN_SHA}" \
    -m "The tree of ${MAIN_SHA}, the main recorded at the stage of ${rc_ref}, on top of ${STAGED_SHA}, the commit its promote pushed.")
  if ! g --git-dir="${rb}" push --quiet "${local_url}" "${new}:refs/heads/${branch}" 2>"${work}/rpush.err"; then
    report "reason the push of ${new} as ${branch} was refused: $(redact <"${work}/rpush.err" | tail -n 1)"
    result "phase=moved main=$(remote_sha "${branch}") staged=${STAGED_SHA}"
    exit 4
  fi
  [ "$(remote_sha "${branch}")" = "${new}" ] || fail "${branch} at ${local_url} is not ${new} after the push"
  say "${branch} moved ${STAGED_SHA} -> ${new}, the tree of ${MAIN_SHA}; Flux applies it on its next interval"
  result "phase=rolled-back main=${new} staged=${STAGED_SHA}"
}

case "${PHASE}" in
  stage) stage ;;
  check) check ;;
  promote) promote ;;
  rollback) rollback ;;
esac
