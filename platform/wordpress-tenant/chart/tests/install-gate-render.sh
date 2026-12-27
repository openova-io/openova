#!/usr/bin/env bash
# bp-wordpress-tenant: a site is never open to a visitor before it is
# installed and its sign-in is set.
#
# The public route exists from the first second of an install, and the hook
# that installs WordPress runs last. An uninstalled WordPress makes whoever
# opens its installer page the administrator. The rendered wp-config code
# must therefore:
#   1. close install.php and setup-config.php for every web request, also with
#      oidc.enabled=false (no hook, so nothing ever installs the site);
#   2. with sign-in on, close every page until the hook has written the client
#      id and secret, and let only the kubelet probe pass (a failing probe
#      would keep `helm --wait` from ever reaching the hook);
#   3. leave wp-cli alone: the hook runs it;
#   4. hold no gate behind another setting (media store, regions).
# And the hook stops before `wp core install` when the client secret is empty.
#
# When a php binary is there the rendered code is also executed; without one
# those cases print NOT RUN.
set -uo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
cd "$CHART_DIR"
if [ ! -d charts ] || [ -z "$(ls -A charts 2>/dev/null)" ]; then helm dependency build >/dev/null; fi

failures=0
pass() { echo "  PASS  $1"; }
fail() { echo "  FAIL  $1"; failures=$((failures + 1)); }
has() { if grep -qF -- "$3" "$2"; then pass "$1"; else fail "$1: no [$3]"; fi; }
hasnot() { if grep -qF -- "$3" "$2"; then fail "$1: found [$3]"; else pass "$1"; fi; }

render() {  # $1 = name, the rest: helm flags; writes $TMP/<name>.yaml and the PHP to $TMP/<name>.txt
  local n="$1"; shift
  helm template smoke-wp . -n acme --set smeDomain=acme.example.test --set adminUser.email=admin@example.test "$@" \
    >"$TMP/$n.yaml" 2>"$TMP/err" || { echo "helm template failed:"; cat "$TMP/err"; exit 1; }
  yq 'select(.kind == "Deployment") | .spec.template.spec.containers[0].env[] | select(.name == "WORDPRESS_CONFIG_EXTRA") | .value' \
    "$TMP/$n.yaml" >"$TMP/$n.txt"
  [ -s "$TMP/$n.txt" ] || { echo "FAIL: $n renders no WORDPRESS_CONFIG_EXTRA"; exit 1; }
}

INSTALLER="if (PHP_SAPI !== 'cli' && array_intersect(array('install.php', 'setup-config.php'),"
SIGNIN="\$GLOBALS['wp_filter']['muplugins_loaded'][0]['openova_sign_in_gate']"
render default
render nosso --set oidc.enabled=false
render pvc --set media.store=pvc

for n in default nosso pvc; do
  has "$n: the installer page is closed" "$TMP/$n.txt" "$INSTALLER"
done
has "default: the site is closed until its sign-in is set" "$TMP/default.txt" "$SIGNIN"
has "default: open only with a client id and a client secret" "$TMP/default.txt" "!empty(\$s['client_id']) && !empty(\$s['client_secret'])"
has "default: the kubelet probe passes" "$TMP/default.txt" "'kube-probe/') === 0"
hasnot "nosso: no wait for a sign-in that never comes" "$TMP/nosso.txt" "openova_sign_in_gate"

# The hook: the empty-secret stop comes before the install.
yq 'select(.kind == "Job" and .metadata.name == "*oidc-config*") | .spec.template.spec.containers[0] | (.command // []) + (.args // []) | .[]' \
  "$TMP/default.yaml" >"$TMP/hook.txt"
stop="$(grep -nF 'if [ -z "${KC_CLIENT_SECRET:-}" ]; then' "$TMP/hook.txt" | head -1 | cut -d: -f1)"
inst="$(grep -nE '^[^#]*wp .*core install|^[^#]*core install' "$TMP/hook.txt" | head -1 | cut -d: -f1)"
if [ -n "$stop" ] && [ -n "$inst" ] && [ "$stop" -lt "$inst" ]; then pass "hook: an empty client secret stops it before the install"
else fail "hook: stop at line [$stop], install at line [$inst]"; fi

# The rendered code, executed. The command-line PHP names itself cli, so the
# name is replaced by the one of the image's web server.
if command -v php >/dev/null 2>&1; then
  cat >"$TMP/run.php" <<'PHP'
<?php
[$me, $file, $sapi, $script, $agent, $option] = $argv;
$_SERVER['SCRIPT_FILENAME'] = "/var/www/html/$script";
$_SERVER['SCRIPT_NAME'] = "/$script";
$_SERVER['HTTP_USER_AGENT'] = $agent;
function get_option($name) { global $option; return json_decode($option, true); }
register_shutdown_function(function () { echo "\nCODE ", http_response_code() ?: 'none'; });
eval(str_replace('PHP_SAPI', var_export($sapi, true), file_get_contents($file)));
foreach ($GLOBALS['wp_filter']['muplugins_loaded'][0] ?? array() as $cb) { ($cb['function'])(); }
echo 'OPEN';
PHP
  run() {  # label, wanted (OPEN or a code), render, sapi, script, agent, option
    local got; got="$(php "$TMP/run.php" "$TMP/$3.txt" "$4" "$5" "$6" "$7" 2>&1)"
    if [ "$2" = OPEN ]; then case "$got" in *OPEN*) pass "$1";; *) fail "$1: $got";; esac
    else case "$got" in *OPEN*) fail "$1: open";; *"CODE $2"*) pass "$1";; *) fail "$1: $got";; esac; fi
  }
  W=apache2handler SET='{"client_id":"a","client_secret":"b"}'
  run "run: installer page"              503  default "$W" wp-admin/install.php      Mozilla       "$SET"
  run "run: set-up page"                 503  default "$W" wp-admin/setup-config.php Mozilla       "$SET"
  run "run: installer page, sign-in off" 503  nosso   "$W" wp-admin/install.php      Mozilla       false
  run "run: page before the sign-in"     503  default "$W" index.php                 Mozilla       false
  run "run: page with an empty secret"   503  default "$W" index.php                 Mozilla       '{"client_id":"a","client_secret":""}'
  run "run: kubelet before the sign-in"  200  default "$W" index.php                 kube-probe/1  false
  run "run: page after the sign-in"      OPEN default "$W" index.php                 Mozilla       "$SET"
  run "run: wp-cli before the sign-in"   OPEN default cli  index.php                 ""            false
  run "run: wp-cli installs"             OPEN default cli  wp-admin/install.php      ""            false
else
  echo "  NOT RUN  the rendered code executed: no php binary here"
fi

[ "$failures" = 0 ] || { echo "FAIL: install-gate-render ($failures)"; exit 1; }
echo "PASS: install-gate-render"
