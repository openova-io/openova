#!/usr/bin/env bash
# A push mirror never overwrites a follower region that is ahead of the writer
# (CTL-615, templates/mirror-hooks.yaml). CI runs every chart/tests/*.sh as
# `bash <script> <chart dir>`. It needs helm, yq and git.
#
# Cases 1 to 9 use real git repositories: the environment of the rendered Gitea
# container, the rendered hooks in the folder it names, and the git command
# Gitea 1.22 runs for a push mirror (services/mirror/mirror_push.go).
#
# Cases:
#   1. a follower that is behind is filled
#   2. a follower ahead on main keeps its commit, and the push names it
#   3. a branch only the follower has (a mirror push would delete it) is kept
#   4. a tag only the follower has is kept
#   5. what the writer rewrote or deleted itself still reaches the follower
#   6. a commit only a pull-request ref of the follower has is kept (no push
#      mirror carries such a ref, and each one deletes it)
#   7. a follower that cannot be read gets nothing, and no credential is printed
#   8. a push into a repository of this server is not held
#   9. the repository's own receive hooks still run and can refuse
#  10. the wiring of the pod: the folder is mounted, not optional, executable,
#      in each container that has the environment
#  11. the decision record of this rule is accepted and in the index, and the
#      hook and the controllers name it
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }

cd "$CHART_DIR"
if ! ls charts/*.tgz >/dev/null 2>&1; then
  helm dependency build >/dev/null
fi
helm template gitea . --namespace gitea > "$TMP/all.yaml"
yq 'select(.kind == "Deployment" and .metadata.name == "gitea")' "$TMP/all.yaml" > "$TMP/deploy.yaml"
yq 'select(.kind == "ConfigMap" and .metadata.name == "gitea-mirror-hooks")' "$TMP/all.yaml" > "$TMP/hooks.yaml"
C='.spec.template.spec.containers[] | select(.name == "gitea")'

# The rendered hooks, as the mount gives them.
mkdir "$TMP/hooks"
for h in $(yq '.data // {} | keys | .[]' "$TMP/hooks.yaml"); do
  h="$h" yq '.data[strenv(h)]' "$TMP/hooks.yaml" > "$TMP/hooks/$h"
  chmod 0555 "$TMP/hooks/$h"
done

# The rendered environment; the folder is where this test wrote the hooks.
export HOME="$TMP" GIT_CONFIG_NOSYSTEM=1
export GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@example.com GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@example.com
MOUNT="$(yq "$C | (.volumeMounts // [])[] | select(.name == \"mirror-hooks\") | .mountPath" "$TMP/deploy.yaml")"
SERVER_ENV=()
while IFS='=' read -r k v; do
  if [ -n "$MOUNT" ] && [ "$v" = "$MOUNT" ]; then v="$TMP/hooks"; fi
  if [ -n "$k" ]; then SERVER_ENV+=("$k=$v"); fi
done < <(yq "$C | (.env // [])[] | select(.name == \"GIT_CONFIG_*\") | .name + \"=\" + .value" "$TMP/deploy.yaml")
server() { env "${SERVER_ENV[@]}" git "$@"; }

W="$TMP/writer.git"
F="$TMP/follower.git"
commit() { # commit <repository> <ref> <text> [<parent>]: prints the commit
  local tree id
  tree=$(git -C "$1" mktree </dev/null)
  id=$(echo "$3" | git -C "$1" commit-tree "$tree" ${4:+-p "$4"})
  git -C "$1" update-ref "$2" "$id"
  echo "$id"
}
at() { git -C "$1" rev-parse --verify --quiet "$2" || echo none; }
# regions: a writer with two commits on main and a follower in step with it.
regions() {
  rm -rf "$W" "$F"
  git init -q --bare -b main "$W"
  git init -q --bare -b main "$F"
  c1=$(commit "$W" refs/heads/main c1)
  c2=$(commit "$W" refs/heads/main c2 "$c1")
  git -C "$W" remote add --mirror=push m "file://$F"
  git -C "$W" config --add remote.m.push '+refs/heads/*:refs/heads/*'
  git -C "$W" config --add remote.m.push '+refs/tags/*:refs/tags/*'
  mirror || fail "the first push to an empty follower is refused: $(cat "$TMP/err")"
  [ "$(at "$F" refs/heads/main)" = "$c2" ] || fail "the first push did not fill the follower"
}
mirror() { server -C "$W" push -f --mirror -- m > "$TMP/out" 2> "$TMP/err"; }
# held <ref> <commit>: the push fails, names both, and the follower keeps them.
held() {
  if mirror; then fail "the push passed over $1 at $2, which only the follower holds; the follower now has $(at "$F" "$1")"; fi
  [ "$(at "$F" "$1")" = "$2" ] || fail "the follower lost $1 at $2"
  grep -q "the follower region is ahead of the writer: it holds $1 at $2," "$TMP/err" || fail "the refusal does not name $1 at $2: $(cat "$TMP/err")"
}

echo "[mirror-hooks] Case 1: a follower that is behind is filled"
regions
c3=$(commit "$W" refs/heads/main c3 "$c2")
mirror || fail "the push to a follower that is behind is refused: $(cat "$TMP/err")"
[ "$(at "$F" refs/heads/main)" = "$c3" ] || fail "the follower did not get the new commit"

echo "[mirror-hooks] Case 2: a follower ahead on main"
regions
own=$(commit "$F" refs/heads/main own "$c2")
c3=$(commit "$W" refs/heads/topic c3 "$c2")
held refs/heads/main "$own"
[ "$(at "$F" refs/heads/topic)" = none ] || fail "a part of the refused push arrived"

echo "[mirror-hooks] Case 3: a branch only the follower has"
regions
own=$(commit "$F" refs/heads/only-here own "$c2")
held refs/heads/only-here "$own"

echo "[mirror-hooks] Case 4: a tag only the follower has"
regions
own=$(commit "$F" refs/tags/v9 own "$c2")
held refs/tags/v9 "$own"

echo "[mirror-hooks] Case 5: the writer's own rewrite and deletion"
regions
commit "$W" refs/heads/gone g "$c2" >/dev/null
mirror || fail "a new branch is refused: $(cat "$TMP/err")"
git -C "$W" update-ref -d refs/heads/gone
re=$(commit "$W" refs/heads/main rewritten "$c1")
mirror || fail "the writer's own rewrite is refused: $(cat "$TMP/err")"
[ "$(at "$F" refs/heads/main)" = "$re" ] || fail "the writer's rewrite did not reach the follower"
[ "$(at "$F" refs/heads/gone)" = none ] || fail "the writer's deletion did not reach the follower"

echo "[mirror-hooks] Case 6: a pull-request ref of the follower"
regions
own=$(commit "$F" refs/pull/1/head own "$c2")
held refs/pull/1/head "$own"

echo "[mirror-hooks] Case 7: a follower that cannot be read"
regions
if (cd "$W" && "$TMP/hooks/pre-push" "file://$TMP/absent" "http://someone:hidden-value@follower.invalid/acme/site.git") > "$TMP/out" 2> "$TMP/err"; then
  fail "the push goes on although the follower cannot be read"
fi
grep -q "cannot read what the follower region holds" "$TMP/err" || fail "the refusal does not say that the follower cannot be read: $(cat "$TMP/err")"
if grep -q "hidden-value" "$TMP/out" "$TMP/err"; then fail "the hook prints the credential of the URL"; fi

echo "[mirror-hooks] Case 8: a push into a repository of this server"
regions
git init -q --bare -b main "$TMP/local.git"
own=$(commit "$TMP/local.git" refs/heads/other own)
server -C "$W" push -q "$TMP/local.git" main:main 2> "$TMP/err" || fail "a push into a repository of this server is held: $(cat "$TMP/err")"
[ "$(at "$TMP/local.git" refs/heads/main)" = "$c2" ] || fail "a push into a repository of this server did not arrive"

echo "[mirror-hooks] Case 9: the repository's own receive hooks"
# receive <new commit>: a push over a transport, received with the server's
# environment, as Gitea serves one (git receive-pack in the server's process).
printf '#!/bin/sh\nexec env' > "$TMP/receive"
printf " '%s'" "${SERVER_ENV[@]}" >> "$TMP/receive"
printf ' git receive-pack "$@"\n' >> "$TMP/receive"
chmod 0755 "$TMP/receive"
receive() { git -C "$W" push -q --receive-pack="$TMP/receive" "file://$F" "$1:refs/heads/main" > "$TMP/out" 2> "$TMP/err"; }
regions
c3=$(commit "$W" refs/heads/main c3 "$c2")
for h in pre-receive update post-receive; do
  printf '#!/bin/sh\necho "%s $# $(cat | wc -l)" >> "%s/ran"\n' "$h" "$TMP" > "$F/hooks/$h"
  chmod 0755 "$F/hooks/$h"
done
: > "$TMP/ran"
receive "$c3" || fail "a push that the repository's hooks allow is refused: $(cat "$TMP/err")"
[ "$(tr -s ' ' < "$TMP/ran" | tr '\n' ';')" = "pre-receive 0 1;update 3 0;post-receive 0 1;" ] || fail "the repository's own hooks did not run with their arguments and input: $(cat "$TMP/ran")"
printf '#!/bin/sh\necho "branch is protected" >&2\nexit 1\n' > "$F/hooks/pre-receive"
c4=$(commit "$W" refs/heads/main c4 "$c3")
if receive "$c4"; then fail "a push passed that the repository's own pre-receive refuses: branch protection is off"; fi
grep -q "branch is protected" "$TMP/err" || fail "the refusal is not the one of the repository's hook: $(cat "$TMP/err")"
[ "$(at "$F" refs/heads/main)" = "$c3" ] || fail "a refused push changed the branch"

echo "[mirror-hooks] Case 10: the wiring of the pod"
[ "$(yq '.data | keys | sort | join(" ")' "$TMP/hooks.yaml")" = "post-receive pre-push pre-receive proc-receive update" ] || fail "the hooks are '$(yq '.data | keys | sort | join(" ")' "$TMP/hooks.yaml")'"
v='.spec.template.spec.volumes[] | select(.name == "mirror-hooks") | .configMap'
[ "$(yq "$v | .name" "$TMP/deploy.yaml")" = "gitea-mirror-hooks" ] || fail "the volume mirror-hooks is not ConfigMap gitea-mirror-hooks"
[ "$(yq "$v | .optional // false" "$TMP/deploy.yaml")" = "false" ] || fail "the volume is optional: without the folder Gitea's own receive hooks are off"
mode=$(yq "$v | .defaultMode" "$TMP/deploy.yaml")
case "$mode" in 365|0555|0o555) ;; *) fail "the hooks are mounted with mode $mode, want 0555: git skips a hook it cannot execute" ;; esac
yq '(.spec.template.spec.initContainers[], .spec.template.spec.containers[]) | select((.env // [])[] | select(.name == "GIT_CONFIG_COUNT")) | .name' "$TMP/deploy.yaml" | sort -u > "$TMP/with-env"
yq '(.spec.template.spec.initContainers[], .spec.template.spec.containers[]) | select((.volumeMounts // [])[] | select(.name == "mirror-hooks" and .mountPath == "/etc/gitea-mirror-hooks")) | .name' "$TMP/deploy.yaml" | sort -u > "$TMP/with-mount"
grep -qx gitea "$TMP/with-env" || fail "the Gitea container does not set core.hooksPath"
[ "$(cat "$TMP/with-env")" = "$(cat "$TMP/with-mount")" ] || fail "containers with core.hooksPath: $(tr '\n' ' ' < "$TMP/with-env"); with the folder: $(tr '\n' ' ' < "$TMP/with-mount")"

echo "[mirror-hooks] Case 11: the decision record"
REPO="$(cd "$CHART_DIR/../../.." && pwd)"
grep -qx 'Status: Accepted' "$REPO/docs/adr/0059-a-git-mirror-asks-before-it-pushes.md" || fail "decision record 0059 is missing or not accepted"
grep -qF "| [0059](0059-a-git-mirror-asks-before-it-pushes.md) |" "$REPO/docs/adr/README.md" || fail "decision record 0059 is not in the index"
for f in platform/gitea/chart/templates/mirror-hooks.yaml core/controllers/pkg/gitea/followers.go; do
  grep -qF 'decision record 0059' "$REPO/$f" || fail "$f does not name decision record 0059"
done

echo "PASS: a push mirror leaves a follower region that is ahead as it is and names it"
