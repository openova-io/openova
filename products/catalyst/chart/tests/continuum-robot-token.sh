#!/usr/bin/env bash
# bp-catalyst-platform gives Continuum a robot of its own on this region's Git
# server and keeps its token beside the control plane's (CTL-638).
#
# The hook Job catalyst-gitea-token-mint creates the user
# catalyst-continuum-bot, without administrator rights, and mints its token
# with the scope write:repository into the key continuum-token of the Secret
# catalyst-gitea-token. Before the token it gives the robot write access to the
# fleet repository and to <org>/catalyst-tenant of every Organization the Git
# server has; the organization-controller does the same for those made later
# (core/controllers/organization/internal/iacbootstrap).
#
# helm template has no cluster, so the test renders copies of the chart in
# which each lookup of a Secret answers through a fake, as
# gitea-admin-secret-reader-only.sh does, and runs the Job's own script with a
# curl and a kubectl that record what they are given.
#
# Cases:
#   1. no token yet: the Job renders and mints both; the robot is a restricted
#      user, its token has the scope write:repository alone
#   2. an upgraded Sovereign has `token` alone: the Job renders and no Secret
#      does (the live one is never made again, hook-secret-not-its-own-copy.sh),
#      and the script mints Continuum's alone
#   3. both are there: neither a Secret nor a Job renders; a Job that runs for
#      an old key writes no token and asks the Git server nothing
#   4. a robot that exists is kept and gets a token; a robot that Gitea
#      neither creates nor knows fails the Job
#   5. no credential of these calls is an argument of curl or kubectl, and
#      none is printed
#   6. an Organization whose reconcile fails before its end: no controller runs
#      here, and the robot can write its repository all the same, before the
#      token is there. Every page of the Organizations is read; one without the
#      repository is passed over; no other repository is given
#   7. a region that takes over: neither user nor token is there, the
#      repositories are, and no program but the Git server is asked: the
#      sign-in service does not answer
#   8. access that is refused, or Organizations that cannot be listed, fail the
#      Job before a token is minted
#
# On main this fails at case 1.

set -euo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
helm dependency build --skip-refresh "$chart_dir" > /dev/null

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

fail() { echo "FAIL: $1" >&2; exit 1; }

LOOKUP_RE='lookup "v1" "Secret" ([^ )}]+) ([^ )}]+)'
cp -R "$chart_dir" "$tmp/live"
grep -rlE "$LOOKUP_RE" "$tmp/live/templates" | while read -r f; do
  sed -i -E "s#${LOOKUP_RE}#(include \"test.liveSecret\" (list \\1 \\2) | fromYaml)#g" "$f"
done

# render <name> <data line of catalyst-gitea-token>...: the Secret and the Job
# of a Sovereign whose catalyst-gitea-token holds these keys.
render() {
  local name="$1"
  shift
  {
    echo '{{- define "test.liveSecret" -}}'
    echo '{{- if and (eq (index . 0) "gitea") (eq (index . 1) "gitea-admin-secret") }}'
    printf 'data:\n  username: %s\n  password: %s\n' "$(printf 'gitea_admin' | base64)" "$(printf 'live"admin\\pw' | base64)"
    if [ "$#" -gt 0 ]; then
      echo '{{- else if eq (index . 1) "catalyst-gitea-token" }}'
      echo 'data:'
      printf '  %s\n' "$@"
    fi
    echo '{{- end }}'
    echo '{{- end -}}'
  } > "$tmp/live/templates/_test-live-secret.tpl"
  helm template catalyst-platform "$tmp/live" --namespace catalyst-system --set global.sovereignFQDN=t01.omani.works \
    --show-only templates/catalyst-gitea-token-secret.yaml > "$tmp/$name.yaml" 2> "$tmp/render.err" && return
  # A template that renders to nothing is "not found" for --show-only.
  grep -qF 'could not find template templates/catalyst-gitea-token-secret.yaml' "$tmp/render.err" ||
    { head -n 5 "$tmp/render.err" >&2; fail "$name: the chart does not render"; }
  echo '{}' > "$tmp/$name.yaml"
}
secrets() { yq ea '[select(.kind == "Secret")] | length' "$tmp/$1.yaml"; }
jobs() { yq ea '[select(.kind == "Job" and .metadata.name == "catalyst-gitea-token-mint")] | length' "$tmp/$1.yaml"; }
key() { yq "select(.kind == \"Secret\") | .data[\"$2\"]" "$tmp/$1.yaml"; }

# The programs of the Job: each records its arguments and its standard input.
mkdir "$tmp/bin"
cat > "$tmp/bin/curl" << 'EOF'
#!/usr/bin/env bash
printf '%s\n' "$*" >> "$T/args"
in=""
case " $* " in *" -K - "*) in="$(cat)" ;; esac
printf '%s\n%s\n' "$*" "$in" >> "$T/calls"
case "$*" in
  *" http://gitea-http.gitea.svc.cluster.local:3000/api/v1/"*) ;;
  *) echo "no answer" >&2; exit 7 ;;
esac
case "$*" in
  *"/version"*) printf 403 ;;
  *"/repos/gone/catalyst-tenant/collaborators/"*) printf '{"message":"not found"}\n404' ;;
  *"/collaborators/"*) printf '\n%s' "${GRANT:-204}" ;;
  *"/admin/orgs?"*"page=${REPEATED:-none}") printf '[{"id":3,"name":"held-org","full_name":"Held","username":"held-org"}]\n200' ;;
  *"/admin/orgs?"*"page=1") if [ -n "${NO_ORGS:-}" ]; then printf '[]\n200'; else printf '[{"id":1,"name":"acme","full_name":"A \\"name\\":\\"x\\" Corp","username":"acme"},{"id":2,"name":"gone","full_name":"","username":"gone"}]\n%s' "${ORGS:-200}"; fi ;;
  *"/admin/orgs?limit=50&page=2") printf '[{"id":3,"name":"held-org","full_name":"Held","username":"held-org"}]\n200' ;;
  *"/admin/orgs?"*) printf '[]\n200' ;;
  *"/users/gitea_admin/tokens"*) printf '{"sha1":"minted-admin"}' ;;
  *"/admin/users"*) printf '{}\n%s' "$CREATE" ;;
  *"/users/catalyst-continuum-bot/tokens"*) printf '{"id":2,"sha1":"minted-robot"}\n201' ;;
  *"/users/catalyst-continuum-bot"*) printf '{}\n%s' "$FOUND" ;;
  *) printf '{}\n500' ;;
esac
EOF
cat > "$tmp/bin/kubectl" << 'EOF'
#!/usr/bin/env bash
case "$*" in
  *".data.token}"*) printf '%s' "$HAVE_TOKEN" | base64 ;;
  *".data.continuum-token}"*) printf '%s' "$HAVE_CONTINUUM" | base64 ;;
  *".data.username}"*) printf 'gitea_admin' | base64 ;;
  *".data.password}"*) printf 'live"admin\\pw' | base64 ;;
  *" patch "*)
    printf '%s\n' "$*" >> "$T/args"
    printf '%s\n' "$*" >> "$T/patches"
    case "$*" in *"--patch-file=/dev/stdin"*) cat >> "$T/patches" ;; esac ;;
esac
EOF
chmod +x "$tmp/bin/curl" "$tmp/bin/kubectl"

# run <render> <token> <continuum token> <status of the create> <status of the read>
run() {
  yq 'select(.kind == "Job") | .spec.template.spec.containers[0].args[0]' "$tmp/$1.yaml" > "$tmp/mint.sh"
  : > "$tmp/args"; : > "$tmp/calls"; : > "$tmp/patches"
  T="$tmp" HAVE_TOKEN="$2" HAVE_CONTINUUM="$3" CREATE="$4" FOUND="$5" PATH="$tmp/bin:$PATH" sh "$tmp/mint.sh" > "$tmp/out" 2>&1
}
b64() { printf '%s' "$1" | base64; }
# robot_written: did the Job write Continuum's key? (An upgrade also writes the
# url and the admin credential of the live Secret, before everything else.)
robot_written() { grep -qF '"continuum-token"' "$tmp/patches"; }
robot_token="{\"data\":{\"continuum-token\":\"$(b64 minted-robot)\"}}"

echo "[continuum-robot-token] Case 1: a first install mints both tokens"
render fresh
[ "$(jobs fresh)" = "1" ] || fail "without a token the render holds $(jobs fresh) mint Job(s), want 1"
[ "$(key fresh continuum-token)" = "" ] || fail "the Secret has no empty key continuum-token before the mint: '$(key fresh continuum-token)'"
run fresh "" "" 201 404 || { cat "$tmp/out" >&2; fail "the mint of a first install failed"; }
grep -qF "\"token\":\"$(b64 minted-admin)\"" "$tmp/patches" || fail "the control plane's token is not written to the key token"
grep -qF "$robot_token" "$tmp/patches" || fail "Continuum's token is not written to the key continuum-token"
created="$(grep -A 3 -F '/api/v1/admin/users' "$tmp/calls" | sed -n 's/^data = "\(.*\)"$/\1/p' | sed 's/\\\(["\\]\)/\1/g')"
[ "$(yq -p json '.username + " " + .email + " " + (.restricted | tostring) + " " + (.must_change_password | tostring)' <<< "$created")" = "catalyst-continuum-bot catalyst-continuum-bot@gitea.t01.omani.works true false" ] || fail "the robot is not a restricted user catalyst-continuum-bot"
[ "$(yq -p json '.password | length' <<< "$created")" -ge 32 ] || fail "the robot's password is shorter than 32 characters"
scopes="$(grep -A 3 -F '/users/catalyst-continuum-bot/tokens' "$tmp/calls" | sed -n 's/^data = "\(.*\)"$/\1/p' | sed 's/\\\(["\\]\)/\1/g' | yq -p json '.scopes | join(",")')"
[ "$scopes" = "write:repository" ] || fail "the robot's token has the scopes '$scopes', want write:repository alone"
grep -qxF 'user = "gitea_admin:live\"admin\\pw"' "$tmp/calls" || fail "the admin credential does not reach curl whole on its standard input"

echo "[continuum-robot-token] Case 5: no credential is an argument or printed"
for made in minted-robot minted-admin; do
  ! grep -qF -e "$(b64 "$made")" -e "$made" "$tmp/args" "$tmp/out" || fail "a token is an argument of a program or printed: $made"
done
! grep -qF -e "$(yq -p json '.password' <<< "$created")" "$tmp/args" "$tmp/out" || fail "the robot's password is an argument of a program or printed"
! grep -qF 'live"admin' "$tmp/args" "$tmp/out" || fail "the admin password is an argument of a program or printed"

echo "[continuum-robot-token] Case 2: an upgraded Sovereign keeps its token and gets Continuum's"
render upgrade "token: $(b64 kept-admin)"
[ "$(secrets upgrade)" = "0" ] || fail "the upgrade makes the live Secret again"
[ "$(jobs upgrade)" = "1" ] || fail "a Sovereign without Continuum's token renders $(jobs upgrade) mint Job(s), want 1"
run upgrade kept-admin "" 201 404 || { cat "$tmp/out" >&2; fail "the mint of an upgrade failed"; }
! grep -qF '/users/gitea_admin/tokens' "$tmp/calls" || fail "the upgrade mints the control plane's token again"
grep -qF "$robot_token" "$tmp/patches" || fail "the upgrade does not write Continuum's token"
! grep -qF '"token"' "$tmp/patches" || fail "the upgrade writes the control plane's token again"

echo "[continuum-robot-token] Case 3: both tokens stay and nothing is minted"
current=("url: $(key fresh url)" "admin-username: $(key fresh admin-username)" "admin-password: $(key fresh admin-password)")
render both "token: $(b64 kept-admin)" "continuum-token: $(b64 kept-robot)" "${current[@]}"
[ "$(secrets both)" = "0" ] || fail "with both tokens the live Secret is made again"
[ "$(jobs both)" = "0" ] || fail "with both tokens the mint Job still renders"
render oldkey "token: $(b64 kept-admin)" "continuum-token: $(b64 kept-robot)" "${current[@]/#url: */url: b2xk}"
[ "$(jobs oldkey)" = "1" ] || fail "with both tokens and an old url no Job renders"
run oldkey kept-admin kept-robot 201 404 || { cat "$tmp/out" >&2; fail "the Job fails on a live Secret with both tokens and an old url"; }
[ "$(grep -c '"data"' "$tmp/patches")" = "1" ] && ! grep -qF -e '"token"' -e '"continuum-token"' "$tmp/patches" || fail "the Job writes a token where both are there and the url is old"
[ ! -s "$tmp/calls" ] || fail "the Job asks the Git server where both tokens are there"
run fresh kept-admin kept-robot 201 404 || fail "the Job fails where both tokens came before it"
[ ! -s "$tmp/patches" ] || fail "the Job writes a token where both are there"

echo "[continuum-robot-token] Case 4: a robot that exists is kept; one that is neither made nor there fails the Job"
run upgrade kept-admin "" 422 200 || { cat "$tmp/out" >&2; fail "the Job fails on a robot that exists"; }
grep -qF "$robot_token" "$tmp/patches" || fail "a robot that exists gets no token"
! grep -q 'DELETE' "$tmp/args" || fail "the Job deletes the robot: its access to the repositories goes with it"
if run upgrade kept-admin "" 422 404; then fail "the Job succeeds without a robot"; fi
! robot_written || fail "the Job writes a token without a robot"

# granted: the repositories the robot got write access to, in order.
granted() { sed -n 's#^.*-X PUT .*/api/v1/repos/\(.*\)/collaborators/catalyst-continuum-bot$#\1#p' "$tmp/args" | tr '\n' ' '; }
want_granted="openova/sovereign-regions acme/catalyst-tenant gone/catalyst-tenant held-org/catalyst-tenant "

echo "[continuum-robot-token] Case 6: the hook alone gives the robot access to every Organization's repository, before the token"
run upgrade kept-admin "" 201 404 || { cat "$tmp/out" >&2; fail "the mint of an upgrade with Organizations failed"; }
[ "$(granted)" = "$want_granted" ] || fail "the robot was given access to '$(granted)', want '$want_granted'"
[ "$(grep -cxF 'data = "{\"permission\":\"write\"}"' "$tmp/calls")" = "4" ] || fail "the access is not write on each repository"
grep -qF 'can write held-org/catalyst-tenant' "$tmp/out" || fail "the Job does not name a repository it gave"
! grep -qF 'can write gone/catalyst-tenant' "$tmp/out" || fail "the Job names a repository that is not there"
last_grant="$(grep -n '/collaborators/' "$tmp/args" | tail -n 1 | cut -d: -f1)"
first_token="$(grep -n -m 1 -F '/users/catalyst-continuum-bot/tokens' "$tmp/args" | cut -d: -f1)"
[ "$last_grant" -lt "$first_token" ] || fail "the token comes before the access"

echo "[continuum-robot-token] Case 7: a region that takes over asks the Git server alone"
run fresh "" "" 201 404 || { cat "$tmp/out" >&2; fail "the Job of a region that takes over failed"; }
[ "$(granted)" = "$want_granted" ] || fail "in a region that takes over the robot was given access to '$(granted)', want '$want_granted'"
grep -qF "$robot_token" "$tmp/patches" || fail "a region that takes over gets no token of Continuum"

echo "[continuum-robot-token] Case 8: refused access fails the Job before a token is minted"
for refused in GRANT=422 GRANT=500 ORGS=500; do
  if (export "${refused?}"; run upgrade kept-admin "" 422 200); then fail "$refused: the Job succeeds"; fi
  ! grep -qF '/tokens' "$tmp/args" || fail "$refused: a token is minted"
  ! robot_written || fail "$refused: the Job writes a token"
done

echo "[continuum-robot-token] Case 9: the list of Organizations ends at its empty page, also at once, and a server that repeats a page fails the Job"
(export NO_ORGS=1; run fresh "" "" 201 404) || { cat "$tmp/out" >&2; fail "the Job fails on a Git server without an Organization"; }
[ "$(granted)" = "openova/sovereign-regions " ] || fail "without an Organization the robot was given access to '$(granted)'"
if (export REPEATED=3; run upgrade kept-admin "" 201 404); then fail "the Job succeeds on a list that repeats its page"; fi
grep -qF 'FATAL: the Git server answers page 3' "$tmp/out" || { cat "$tmp/out" >&2; fail "the Job does not say that the list repeats its page"; }
! robot_written || fail "the Job writes a token while the list does not end"

echo "[continuum-robot-token] PASS"
