#!/usr/bin/env bash
# bp-catalyst-platform: the Job that makes the platform's Git token prints a
# state and never a value (SOV-737).
#
# The rendered script of the Job catalyst-gitea-token-mint runs here with a
# stand-in for kubectl and for curl. The administrator's login, the token and
# Gitea's answer hold known markers. The output and every argument of the two
# programs are read for them:
#
#   1. a token is made: it reaches the Secret, the login reaches Gitea;
#   2. Gitea answers with an error, and the answer holds a value: the Job fails
#      and names the HTTP status only;
#   3. control: the search finds a marker, also in base64.
set -euo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
helm dependency build --skip-refresh "$chart_dir" > /dev/null
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }

# Continuum's own token is there already, so the Job makes the platform's alone;
# continuum-robot-token.sh, case 5, reads the calls of the other one.
# A password with the two characters that curl's configuration escapes.
export MARK_PASSWORD='marker"pass\word' MARK_TOKEN=markertoken0123456789 MARK_ANSWER=marker-in-the-answer
export TMP_DIR="$tmp"

# The Job renders only where the administrator's Secret is found; its lookups
# are answered by a fake, as in hook-secret-not-its-own-copy.sh.
cp -R "$chart_dir" "$tmp/live"
t="$tmp/live/templates/catalyst-gitea-token-secret.yaml"
sed -i -E 's#lookup "v1" "Secret" ([^ )}]+) ([^ )}]+)#(include "test.liveSecret" (list \1 \2) | fromYaml)#g' "$t"
cat > "$tmp/live/templates/_test-live-secret.tpl" << 'EOF'
{{- define "test.liveSecret" -}}
{{- if eq (index . 1) "gitea-admin-secret" }}data: {username: YWRtaW4=, password: YWRtaW4=}{{ end -}}
{{- end -}}
EOF
helm template catalyst-platform "$tmp/live" --namespace catalyst-system > "$tmp/r.yaml" 2> "$tmp/err" \
  || { head -n 5 "$tmp/err" >&2; fail "the copy of the chart does not render"; }
yq e -N 'select(.kind == "Job" and .metadata.name == "catalyst-gitea-token-mint") | .spec.template.spec.containers[0].args[0]' "$tmp/r.yaml" > "$tmp/job.sh"
[ -s "$tmp/job.sh" ] || fail "the render holds no Job catalyst-gitea-token-mint"

mkdir "$tmp/bin"
cat > "$tmp/bin/kubectl" << 'EOF'
#!/bin/sh
printf 'kubectl %s\n' "$*" >> "$TMP_DIR/arguments"
case "$*" in
  *" patch "*--patch-file=/dev/stdin*) cat > "$TMP_DIR/patch" ;;
  *" patch "*) ;;
  *.data.continuum-token*) printf kept-robot | base64 -w0 ;;
  *gitea-admin-secret*username*) printf admin | base64 -w0 ;;
  *gitea-admin-secret*password*) printf %s "$MARK_PASSWORD" | base64 -w0 ;;
esac
EOF
cat > "$tmp/bin/curl" << 'EOF'
#!/bin/sh
printf 'curl %s\n' "$*" >> "$TMP_DIR/arguments"
case "$*" in
  */version*) printf 200; exit 0 ;;
  *"-K -"*) cat > "$TMP_DIR/login" ;;
esac
if [ "$ANSWER" = made ]; then
  printf '{"id":1,"name":"catalyst-api","sha1":"%s"}\n201' "$MARK_TOKEN"
else
  printf '{"message":"%s","token":"%s"}\n%s' "$MARK_ANSWER" "$MARK_TOKEN" "$ANSWER"
fi
EOF
chmod +x "$tmp/bin/kubectl" "$tmp/bin/curl"

# shown: the markers found in the output and in the arguments.
shown() {
  local v
  for v in "$MARK_PASSWORD" "$MARK_TOKEN" "$MARK_ANSWER"; do
    if grep -qF -e "$v" -e "$(printf %s "$v" | base64 -w0)" "$tmp/output" "$tmp/arguments"; then echo "$v"; fi
  done
}
# run <answer>: the exit code of the Job's script.
run() {
  rm -f "$tmp/arguments" "$tmp/patch" "$tmp/login"
  local rc=0
  ANSWER="$1" PATH="$tmp/bin:$PATH" sh -c "$(cat "$tmp/job.sh")" > "$tmp/output" 2>&1 || rc=$?
  echo "$rc"
}

echo "[gitea-token-mint-shows-no-value] Case 1: a token is made"
[ "$(run made)" = 0 ] || { cat "$tmp/output" >&2; fail "the Job fails"; }
[ -z "$(shown)" ] || fail "a value is in the output or in an argument"
[ "$(yq e -p=json '.data.token | @base64d' "$tmp/patch" 2> /dev/null)" = "$MARK_TOKEN" ] || fail "the token does not reach the Secret"
[ "$(cat "$tmp/login")" = 'user = "admin:marker\"pass\\word"' ] || fail "the login does not reach Gitea"

echo "[gitea-token-mint-shows-no-value] Case 2: Gitea answers with an error"
[ "$(run 422)" = 1 ] || fail "the Job does not fail"
[ -z "$(shown)" ] || fail "a value of Gitea's answer is in the output"
grep -q 'HTTP 422' "$tmp/output" || fail "the output does not name the HTTP status"
[ ! -e "$tmp/patch" ] || fail "the Secret was written without a token"

echo "[gitea-token-mint-shows-no-value] Case 3: control"
printf %s "$MARK_TOKEN" | base64 -w0 >> "$tmp/output"
[ "$(shown)" = "$MARK_TOKEN" ] || fail "the search does not find a value"

echo "[gitea-token-mint-shows-no-value] PASS"
