#!/usr/bin/env bash
# bp-wordpress-tenant: who administers the site is read from the
# Organization's record at every sign-in through its realm (ACC-621).
#
# The Organization's own realm puts its owners and admins into the group
# org-admins and sends the claim `groups`. With that realm
#   1. the rendered wp-config code sets the role at each sign-in;
#   2. no Job names an administrator beside it;
#   3. no other sign-in stands beside the realm: a password of the site and an
#      application password are refused.
# With the Sovereign's realm (it carries an idpHint), with the Organization's
# own Keycloak, without an identity and with sign-in off, those groups are not
# kept, so nothing reads them, the admin-user Job stays and so do passwords.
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

HOOK="\$GLOBALS['wp_filter']['openid-connect-generic-update-user-using-current-claim'][10]['openova_role_from_groups']"
PASSWORD="\$GLOBALS['wp_filter']['authenticate'][PHP_INT_MAX]['openova_realm_only']"
APPLICATION="\$GLOBALS['wp_filter']['wp_is_application_passwords_available'][PHP_INT_MAX]['openova_realm_only']"
door() {  # $1 = variant, $2 = groups | job, $3 = what, $4 = the code that closes it
  local want=open got=open
  if [ "$2" = groups ]; then want=closed; fi
  if grep -qF -- "$4" "$TMP/$1.txt"; then got=closed; fi
  if [ "$got" = "$want" ]; then pass "$1: $3: $got"; else fail "$1: $3: $got, wanted $want"; fi
}
check() {  # $1 = name, $2 = groups | job, the rest: helm flags
  local n="$1" want="$2" got_code=no got_job=no; shift 2
  helm template smoke-wp . -n acme --set smeDomain=acme.example.test --set adminUser.email=admin@example.test "$@" \
    >"$TMP/$n.yaml" 2>"$TMP/err" || { echo "helm template failed:"; cat "$TMP/err"; exit 1; }
  yq 'select(.kind == "Deployment") | .spec.template.spec.containers[0].env[] | select(.name == "WORDPRESS_CONFIG_EXTRA") | .value' \
    "$TMP/$n.yaml" >"$TMP/$n.txt"
  [ -s "$TMP/$n.txt" ] || { echo "FAIL: $n renders no WORDPRESS_CONFIG_EXTRA"; exit 1; }
  if grep -qF -- "$HOOK" "$TMP/$n.txt"; then got_code=yes; fi
  if grep -q '^  name: .*-admin-user$' "$TMP/$n.yaml"; then got_job=yes; fi
  case "$want:$got_code:$got_job" in
    groups:yes:no|job:no:yes) pass "$n: the administrator comes from the $want";;
    *) fail "$n: wanted the $want, sign-in code [$got_code], admin-user Job [$got_job]";;
  esac
  door "$n" "$want" "password of the site" "$PASSWORD"
  door "$n" "$want" "application passwords" "$APPLICATION"
}

OWN=(--set openova.identity.realm=acme --set openova.identity.issuerURL=https://auth.example.test/realms/acme)
check own-realm         groups "${OWN[@]}"
check own-realm-pvc     groups "${OWN[@]}" --set media.store=pvc
check sovereign-realm   job    "${OWN[@]}" --set openova.identity.idpHint=broker
check own-keycloak      job    "${OWN[@]}" --set oidc.issuerURL=https://keycloak.acme.example.test/realms/org-acme
check no-identity       job
check sign-in-off       job    "${OWN[@]}" --set oidc.enabled=false

if command -v php >/dev/null 2>&1; then
  cat >"$TMP/run.php" <<'PHP'
<?php
[$me, $file, $default, $roles, $claim] = $argv;
class WP_User {
  public $roles;
  function set_role($role) { $this->roles = array($role); }
}
function get_option($name) { global $default; return $name === 'default_role' ? $default : false; }
eval(file_get_contents($file));
$user = new WP_User();
$user->roles = json_decode($roles, true);
$cb = $GLOBALS['wp_filter']['openid-connect-generic-update-user-using-current-claim'][10]['openova_role_from_groups'];
foreach (array(1, 2) as $twice) { ($cb['function'])(...array_slice(array($user, json_decode($claim, true), 'more'), 0, $cb['accepted_args'])); }
echo json_encode($user->roles);
PHP
  run() {  # label, wanted roles, default role, roles before, claim
    local got; got="$(php "$TMP/run.php" "$TMP/own-realm.txt" "$3" "$4" "$5" 2>&1)"
    if [ "$got" = "$2" ]; then pass "run: $1"; else fail "run: $1: $got"; fi
  }
  cat >"$TMP/door.php" <<'PHP'
<?php
[$me, $file, $tag, $args] = $argv;
class WP_User {}
class WP_Error { public $code; function __construct($code, $message) { $this->code = $code; } }
function get_option($name) { return false; }
eval(file_get_contents($file));
$args = json_decode($args, true);
if ($args[0] === 'person') { $args[0] = new WP_User(); }
$cb = $GLOBALS['wp_filter'][$tag][PHP_INT_MAX]['openova_realm_only'];
$got = ($cb['function'])(...array_slice($args, 0, $cb['accepted_args']));
echo $got instanceof WP_Error ? 'refused ' . $got->code : ($got instanceof WP_User ? 'signed in' : json_encode($got));
PHP
  try() {  # label, wanted answer, filter, its arguments
    local got; got="$(php "$TMP/door.php" "$TMP/own-realm.txt" "$3" "$4" 2>&1)"
    if [ "$got" = "$2" ]; then pass "run: $1"; else fail "run: $1: $got"; fi
  }
  R='refused openova_realm_only'
  try "a right password of the site is refused"  "$R"        authenticate '["person","owner","right"]'
  try "a wrong one gets the same answer"         "$R"        authenticate '[null,"owner","wrong"]'
  try "a password without a name is refused"     "$R"        authenticate '["person","","right"]'
  try "a name without a password is refused"     "$R"        authenticate '["person","owner",""]'
  try "an open session goes on"                  "signed in" authenticate '["person","",""]'
  try "no session and no password gives nothing" "null"      authenticate '[null,"",""]'
  try "application passwords are off"            "false"     wp_is_application_passwords_available '[true]'
  A='["administrator"]' S='["subscriber"]' E='["editor"]'
  run "an owner becomes administrator"           "$A" subscriber    "$S" '{"groups":["org-admins"]}'
  run "an owner stays administrator"             "$A" subscriber    "$A" '{"groups":["other","org-admins"]}'
  run "a developer does not become one"          "$S" subscriber    "$S" '{"groups":["org-ops"]}'
  run "a former owner loses it"                  "$S" subscriber    "$A" '{"groups":["org-viewers"]}'
  run "a customer in no group loses it"          "$S" subscriber    "$A" '{"groups":[]}'
  run "a sign-in without the claim loses it"     "$S" subscriber    "$A" '{}'
  run "a claim that is no list gives nothing"    "$S" subscriber    "$S" '{"groups":"org-admins"}'
  run "a similar group name gives nothing"       "$S" subscriber    "$S" '{"groups":["/org-admins","org-admins2"]}'
  run "an editor of the site stays editor"       "$E" subscriber    "$E" '{"groups":["org-ops"]}'
  run "a default of administrator gives nothing" "$S" administrator "$A" '{"groups":["org-ops"]}'
else
  echo "  NOT RUN  the rendered code executed: no php binary here"
fi

[ "$failures" = 0 ] || { echo "FAIL: admin-role-from-groups ($failures)"; exit 1; }
echo "PASS: admin-role-from-groups"
