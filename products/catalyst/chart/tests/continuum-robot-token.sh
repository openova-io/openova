#!/usr/bin/env bash
# bp-catalyst-platform gives Continuum a robot of its own on this region's Git
# server and keeps its token beside the control plane's (CTL-638).
#
# The hook Job catalyst-gitea-token-mint creates the user
# catalyst-continuum-bot, without administrator rights, and mints its token
# with the scope write:repository into the key continuum-token of the Secret
# catalyst-gitea-token. Which repositories the robot writes is granted by the
# organization-controller (core/controllers/organization/internal/iacbootstrap).
#
# helm template has no cluster, so the test renders copies of the chart in
# which each lookup of a Secret answers through a fake, as
# gitea-admin-secret-reader-only.sh does, and runs the Job's own script with a
# curl and a kubectl that record what they are given.
#
# Cases:
#   1. no token yet: the Job renders and mints both; the robot is a restricted
#      user, its token has the scope write:repository alone
#   2. an upgraded Sovereign has `token` alone: the Job renders, the Secret
#      keeps that token, and the script mints Continuum's alone
#   3. both are there: the Secret carries both on and no Job renders
#   4. a robot that exists is kept and gets a token; a robot that Gitea
#      neither creates nor knows fails the Job
#   5. no credential of these calls is an argument of curl or kubectl, and
#      none is printed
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
    --show-only templates/catalyst-gitea-token-secret.yaml > "$tmp/$name.yaml" || fail "$name: the chart does not render"
}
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
  *"/version"*) printf 403 ;;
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
! grep -qF -e "$(b64 minted-robot)" -e minted-robot -e "$(yq -p json '.password' <<< "$created")" "$tmp/args" "$tmp/out" || fail "the robot's token or password is an argument of a program or printed"
robot_calls="$(grep -F -e '/admin/users' -e '/users/catalyst-continuum-bot' "$tmp/args")"
[[ "$robot_calls" != *'live"admin'* ]] || fail "the admin password is an argument of curl"

echo "[continuum-robot-token] Case 2: an upgraded Sovereign keeps its token and gets Continuum's"
render upgrade "token: $(b64 kept-admin)"
[ "$(key upgrade token)" = "$(b64 kept-admin)" ] || fail "the upgrade does not keep the control plane's token"
[ "$(jobs upgrade)" = "1" ] || fail "a Sovereign without Continuum's token renders $(jobs upgrade) mint Job(s), want 1"
run upgrade kept-admin "" 201 404 || { cat "$tmp/out" >&2; fail "the mint of an upgrade failed"; }
! grep -qF '/users/gitea_admin/tokens' "$tmp/calls" || fail "the upgrade mints the control plane's token again"
[ "$(grep -c '"data"' "$tmp/patches")" = "1" ] && grep -qF "$robot_token" "$tmp/patches" || fail "the upgrade does not write Continuum's token alone"

echo "[continuum-robot-token] Case 3: both tokens are carried on and nothing is minted"
render both "token: $(b64 kept-admin)" "continuum-token: $(b64 kept-robot)"
[ "$(key both token) $(key both continuum-token)" = "$(b64 kept-admin) $(b64 kept-robot)" ] || fail "an upgrade does not keep both tokens"
[ "$(jobs both)" = "0" ] || fail "with both tokens the mint Job still renders"
run fresh kept-admin kept-robot 201 404 || fail "the Job fails where both tokens came before it"
[ ! -s "$tmp/patches" ] || fail "the Job writes a token where both are there"

echo "[continuum-robot-token] Case 4: a robot that exists is kept; one that is neither made nor there fails the Job"
run upgrade kept-admin "" 422 200 || { cat "$tmp/out" >&2; fail "the Job fails on a robot that exists"; }
grep -qF "$robot_token" "$tmp/patches" || fail "a robot that exists gets no token"
! grep -q 'DELETE' "$tmp/args" || fail "the Job deletes the robot: its access to the repositories goes with it"
if run upgrade kept-admin "" 422 404; then fail "the Job succeeds without a robot"; fi
[ ! -s "$tmp/patches" ] || fail "the Job writes a token without a robot"

echo "[continuum-robot-token] PASS"
