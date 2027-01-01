#!/usr/bin/env bash
# bp-wordpress-tenant: who administers the site is read from the
# Organization's record at every sign-in through its realm, and again at every
# renewal of the open session there (ACC-621).
#
# The Organization's own realm puts its owners and admins into the group
# org-admins and sends the claim `groups`. With that realm
#   1. the rendered wp-config code sets the role at each sign-in;
#   2. no Job names an administrator beside it;
#   3. no other sign-in stands beside the realm: a password of the site and an
#      application password are refused;
#   4. each open session is renewed at the realm by itself and ends when the
#      realm refuses it; a site user is found by the realm's account only;
#   5. the settings of the sign-in come from this chart, not from the site.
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
SESSION="\$GLOBALS['wp_filter']['init'][11]['openova_session_from_realm']"
SETTINGS="\$GLOBALS['wp_filter']['option_openid_connect_generic_settings'][PHP_INT_MAX]['openova_sign_in_settings']"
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
  door "$n" "$want" "a session the realm does not renew" "$SESSION"
  door "$n" "$want" "the settings of the sign-in" "$SETTINGS"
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
  cat >"$TMP/site.php" <<'PHP'
<?php
# One WordPress with its realm, several people and several browsers, and a
# clock the steps move. The sign-in plugin stands in with what version 3.11.3
# does: tokens per site user, one refresh token per browser session.
namespace Site;
[$me, $file, $steps] = $argv;
$now = 1800000000;
$people = array();    # the realm's accounts: name => sub, mail, verified, groups
$realm = array();     # the realm's sessions: refresh token => account, or false when ended
$users = array();     # site users: ID => WP_User
$sessions = array();  # site sessions as stored: ID => token => data
$cache = array();     # the copy a request reads
$cookies = array();   # browser => (ID, session token)
$options = array('default_role' => 'subscriber', 'openid_connect_generic_settings' => array('client_id' => 'wordpress', 'client_secret' => 's3cret', 'link_existing_users' => 1));
$current = null; $lifetime = 900; $twist = array(); $broken = false; $meanwhile = null; $mails = 0; $answer = '';

function time() { return $GLOBALS['now']; }
function hooks($tag, ...$args) {  # apply_filters over what wp-config registered
  $list = $GLOBALS['wp_filter'][$tag] ?? array(); ksort($list);
  foreach ($list as $same) { foreach ($same as $cb) { $args[0] = ($cb['function'])(...array_slice($args, 0, $cb['accepted_args'])) ?? $args[0] ?? null; } }
  return $args[0] ?? null;
}
class Gone extends \Exception {}
class WP_Error { public $code; function __construct($code = '', $message = '') { $this->code = $code; } }
function is_wp_error($x) { return $x instanceof WP_Error; }
class WP_User {
  public $ID; public $roles = array('subscriber'); public $mail; public $meta = array();
  function set_role($role) { $this->roles = array($role); }
}
class WP_Session_Tokens {  # like WordPress: all sessions of a user are one row
  public $id;
  static function get_instance($id) { $me = new self(); $me->id = $id; return $me; }
  function get($token) { global $cache; return $cache[$this->id][$token] ?? null; }
  function update($token, $data) { global $cache, $sessions; $cache[$this->id][$token] = $data; $sessions[$this->id] = $cache[$this->id]; }
  function destroy($token) { global $cache, $sessions; unset($cache[$this->id][$token]); $sessions[$this->id] = $cache[$this->id]; }
}
function wp_cache_delete($id, $group) { global $cache, $sessions; if ($group === 'user_meta') { $cache[$id] = $sessions[$id] ?? array(); } }
function get_option($name, $default = false) { global $options; return isset($options[$name]) ? hooks("option_$name", $options[$name], $name) : $default; }
function update_option($name, $new) { global $options; $old = get_option($name); $new = hooks("pre_update_option_$name", $new, $old, $name); if ($new !== $old) { $options[$name] = $new; } }
function get_user_option($name, $id = 0) { global $users, $current; return hooks("get_user_option_$name", $users[$id ?: $current[0]]->meta[$name] ?? false); }
function is_user_logged_in() { global $current, $sessions; return $current && isset($sessions[$current[0]][$current[1]]); }
function wp_get_current_user() { global $users, $current; return $users[$current[0]]; }
function wp_get_session_token() { global $current; return $current[1]; }
function wp_doing_ajax() { return $GLOBALS['ajax']; }
function wp_login_url() { return 'https://site/wp-login.php'; }
function wp_logout() { global $current; WP_Session_Tokens::get_instance($current[0])->destroy($current[1]); }
function add_filter($tag, $f, $priority = 10, $args = 1) { $GLOBALS['wp_filter'][$tag][$priority][] = array('accepted_args' => $args, 'function' => $f); }
function remove_filter($tag, $f) { unset($GLOBALS['wp_filter'][$tag]); }
function wp_redirect($to) { throw new Gone(hooks('wp_redirect', $to)); }
function email_exists($mail) { global $users; foreach ($users as $u) { if ($mail !== '' && $u->mail === $mail) { return $u->ID; } } return false; }
function wp_update_user($new) { global $users, $mails; $users[$new['ID']]->mail = $new['user_email']; if (!isset($GLOBALS['wp_filter']['send_email_change_email'])) { $mails++; } }
function remove_action($tag, $f, $priority) { $all = &$GLOBALS['wp_filter'][$tag]->callbacks[$priority]; $all = array_filter($all, function ($cb) use ($f) { return $cb['function'] !== $f; }); }

class OpenID_Connect_Generic_Settings_Page { function admin_menu() {} function admin_init() {} }
class Jwt { public static $leeway = 0; }  # firebase/php-jwt, which the plugin reads tokens with
class Client {
  function request_new_tokens($refresh) {
    global $realm, $people, $lifetime, $twist, $broken, $meanwhile;
    if ($meanwhile) { [$do, $meanwhile] = array($meanwhile, null); $do(); }
    if ($broken) { return new WP_Error('http_request_failed'); }
    $who = $people[$realm[$refresh] ?? ''] ?? null;
    if (!$who) { return array('body' => array('error' => 'invalid_grant')); }
    $realm["$refresh+"] = $realm[$refresh];
    return array('body' => array('refresh_token' => "$refresh+", 'expires_in' => $lifetime, 'id_token' => 'h.' . rtrim(strtr(base64_encode(json_encode($twist + array('iss' => 'own', 'sid' => rtrim($refresh, '+'), 'sub' => $who['sub'], 'groups' => $who['groups']))), '+/', '-_'), '=') . '.s'));
  }
  function get_token_response($r) { return isset($r['body']['error']) ? new WP_Error($r['body']['error']) : $r['body']; }
  function get_id_token_claim($t) {
    $c = json_decode(base64_decode(strtr(explode('.', $t['id_token'])[1], '-_', '+/')), true);
    return isset($c['forged']) || ($c['iat'] ?? 0) > time() + Jwt::$leeway ? new WP_Error('jwt-verification-failed') : $c;
  }
  function validate_id_token_claim($c) { return $c['iss'] === 'own' ? true : new WP_Error('invalid-iss'); }
}
class OpenID_Connect_Generic {
  private $client; public $client_wrapper;
  static function instance() { $me = new self(); $me->client = new Client(); $me->client_wrapper = $me; return $me; }
  function ensure_tokens_still_fresh() {
    $u = wp_get_current_user(); $last = get_user_option('openid-connect-generic-last-token-response');
    if (!empty($last['time']) && time() < $last['time'] + $last['expires_in']) { return; }
    $m = WP_Session_Tokens::get_instance($u->ID); $s = $m->get(wp_get_session_token());
    if (empty($s['openid-connect-generic-refresh']['refresh_token'])) { return; }
    $t = $this->client->request_new_tokens($s['openid-connect-generic-refresh']['refresh_token']);
    $t = is_wp_error($t) ? $t : $this->client->get_token_response($t);
    if (is_wp_error($t)) { wp_logout(); wp_redirect(wp_login_url() . '?login-error=' . $t->code); }
    $u->meta['openid-connect-generic-last-token-response'] = $t + array('time' => time());
    $s['openid-connect-generic-refresh'] = array('refresh_token' => $t['refresh_token']); $m->update(wp_get_session_token(), $s);
  }
}
function setting($key) {  # class OpenID_Connect_Generic_Option_Settings: a constant wins over the option
  static $constant = array('login_type' => 'LOGIN_TYPE', 'client_id' => 'CLIENT_ID', 'client_secret' => 'CLIENT_SECRET', 'scope' => 'CLIENT_SCOPE', 'issuer' => 'ISSUER',
    'endpoint_login' => 'ENDPOINT_LOGIN_URL', 'endpoint_userinfo' => 'ENDPOINT_USERINFO_URL', 'endpoint_token' => 'ENDPOINT_TOKEN_URL', 'endpoint_end_session' => 'ENDPOINT_LOGOUT_URL', 'endpoint_jwks' => 'ENDPOINT_JWKS_URL',
    'create_if_does_not_exist' => 'CREATE_IF_DOES_NOT_EXIST', 'enforce_privacy' => 'ENFORCE_PRIVACY', 'link_existing_users' => 'LINK_EXISTING_USERS', 'redirect_on_logout' => 'REDIRECT_ON_LOGOUT', 'redirect_user_back' => 'REDIRECT_USER_BACK',
    'acr_values' => 'ACR_VALUES', 'enable_logging' => 'ENABLE_LOGGING', 'log_limit' => 'LOG_LIMIT');
  if (isset($constant[$key]) && defined('OIDC_' . $constant[$key])) { return constant('OIDC_' . $constant[$key]); }
  return get_option('openid_connect_generic_settings')[$key] ?? null;
}

# ── the steps ──
function account($name, $sub, $mail, $groups = array('org-admins'), $verified = true) { $GLOBALS['people'][$name] = compact('sub', 'mail', 'groups', 'verified'); }
function site_user($mail, $role = 'subscriber', $sub = null) {
  global $users; $u = new WP_User(); $u->ID = count($users) + 1; $u->mail = $mail; $u->set_role($role);
  if ($sub !== null) { $u->meta['openid-connect-generic-subject-identity'] = $sub; }
  return $users[$u->ID] = $u;
}
function sign_in($browser, $name) {  # authentication_request_callback, create_new_user, login_user
  global $people, $users, $realm, $sessions, $cookies, $lifetime, $answer;
  $who = $people[$name]; $user = null; $claim = array('sub' => $who['sub'], 'email' => $who['mail'], 'email_verified' => $who['verified'], 'groups' => $who['groups']);
  foreach ($users as $u) { if (($u->meta['openid-connect-generic-subject-identity'] ?? null) === $who['sub']) { $user = $u; } }
  if (!$user && setting('link_existing_users') && ($id = email_exists($who['mail']))) { $user = $users[$id]; $user->meta['openid-connect-generic-subject-identity'] = $who['sub']; }
  if (!$user) {
    $new = hooks('openid-connect-generic-alter-user-data', array('user_email' => $who['mail']), $claim);
    if (email_exists($new['user_email'])) { $answer = 'existing_user_email'; return; }
    $user = site_user($new['user_email'], get_option('default_role'), $who['sub']);
  }
  $user->meta['openid-connect-generic-last-token-response'] = array('refresh_token' => $browser, 'expires_in' => $lifetime, 'id_token' => "h.$browser.s");
  hooks('openid-connect-generic-update-user-using-current-claim', $user, $claim);
  $realm[$browser] = $name; $cookies[$browser] = array($user->ID, "s-$browser");
  $sessions[$user->ID]["s-$browser"] = array('openid-connect-generic-refresh' => array('refresh_token' => $browser));
}
function page($browser, $uri = '/wp-admin/', $method = 'GET', $is_ajax = false, $pagenow = 'index.php') {
  global $cookies, $current, $answer, $sessions, $cache, $ajax;
  $_SERVER['REQUEST_METHOD'] = $method; $_SERVER['REQUEST_URI'] = $uri; $GLOBALS['pagenow'] = $pagenow; $ajax = $is_ajax;
  $current = $cookies[$browser] ?? null; $cache = $sessions; unset($GLOBALS['wp_filter']['get_user_option_openid-connect-generic-last-token-response']);
  try { hooks('init'); $answer = is_user_logged_in() ? implode(',', wp_get_current_user()->roles) : 'visitor'; }
  catch (Gone $to) { $answer = (is_user_logged_in() ? 'STILL IN ' : 'out ') . $to->getMessage(); }
}
function later($seconds) { $GLOBALS['now'] += $seconds; }
function realm_ends($browser) { global $realm; foreach ($realm as $r => $who) { if (rtrim($r, '+') === $browser) { $realm[$r] = false; } } }
function show($what) { $GLOBALS['answer'] = is_string($what) ? $what : json_encode($what); }

class_alias('Site\OpenID_Connect_Generic', 'OpenID_Connect_Generic');
class_alias('Site\Jwt', 'Firebase\JWT\JWT'); class_alias('Site\Jwt', 'Site\Firebase\JWT\JWT');
eval('namespace Site; ' . file_get_contents($file));
account('owner', 'sub-1', 'owner@example.test');
eval('namespace Site; ' . $steps);
echo $answer;
PHP
  site() {  # label, wanted answer, the steps
    local got; got="$(php "$TMP/site.php" "$TMP/own-realm.txt" "$3" 2>&1)"
    if [ "$got" = "$2" ]; then pass "session: $1"; else fail "session: $1: $got"; fi
  }
  A='administrator' S='subscriber' H='https://wordpress.org.local'  # the chart's default host
  LOGIN='out https://site/wp-login.php?login-error=session-ended&message=Please+sign+in+again.'
  IN='sign_in("A", "owner"); page("A");'
  VIEWER='$people["owner"]["groups"] = array("org-viewers");'
  site "an owner enters"                              "$A" "$IN"
  site "and stays within the token's time"            "$A" "$IN"' realm_ends("A"); later(899); page("A");'
  site "he is renewed and goes on"                    "$A" "$IN"' later(900); page("A");'
  site "and once more with the renewed token"         "$A $A" "$IN"' later(900); page("A"); $was = $answer; $realm["A"] = $realm["A+"] = false; later(900); page("A"); show("$was $answer");'
  site "a former owner loses it at the renewal"       "$S" "$IN $VIEWER"' later(900); page("A");'
  site "a renewal without the claim loses it"         "$S" "$IN"' $twist = array("groups" => null); later(900); page("A");'
  site "a removed owner is out"                       "out $H/wp-admin/" "$IN"' unset($people["owner"]); later(900); page("A");'
  site "and stays out"                                "visitor" "$IN"' unset($people["owner"]); later(900); page("A"); page("A");'
  site "a realm that does not answer ends it"         "out $H/wp-admin/" "$IN"' $broken = true; later(900); page("A");'
  site "a session without a refresh token is out"     "$LOGIN" 'sign_in("A", "owner"); $sessions[1]["s-A"] = array(); page("A");'
  site "and the realm is not asked without one"       "0" 'sign_in("A", "owner"); $sessions[1]["s-A"] = array(); $meanwhile = function () { $GLOBALS["mails"]++; }; page("A"); show($mails);'
  site "a first renewal refused does not go round"    "$LOGIN" 'sign_in("A", "owner"); realm_ends("A"); page("A");'
  site "a removed owner's form goes to the sign-in"   "$LOGIN" "$IN"' realm_ends("A"); later(900); page("A", "/wp-admin/", "POST");'
  site "a background call goes there too"             "$LOGIN" "$IN"' realm_ends("A"); later(900); page("A", "/wp-admin/", "GET", true);'
  site "the sign-out page leads to the site"          "out $H/" "$IN"' realm_ends("A"); later(900); page("A", "/wp-login.php?action=logout", "GET", false, "wp-login.php");'
  site "the way back never leaves the site"           "out $H//other.example.test/" "$IN"' realm_ends("A"); later(900); page("A", "//other.example.test/");'
  site "a visitor without a session is let be"        "visitor" 'page("A");'
  site "a realm with longer tokens is asked as often" "$S" '$lifetime = 36000; '"$IN $VIEWER"' later(900); page("A");'
  site "a forged renewal ends it"                     "out $H/wp-admin/" "$IN"' $twist = array("forged" => 1); later(900); page("A");'
  site "a realm clock some seconds ahead is no reason" "$A" "$IN"' $twist = array("iat" => $now + 910); later(900); page("A");'
  site "a renewal of another realm ends it"           "out $H/wp-admin/" "$IN"' $twist = array("iss" => "other"); later(900); page("A");'
  site "a renewal for another account ends it"        "out $H/wp-admin/" "$IN"' $twist = array("sub" => "sub-9"); later(900); page("A");'
  # each browser's session is judged by its own realm session
  TWO="$IN"' sign_in("B", "owner"); page("B");'
  site "an ended browser is out while another works"  "$A, out $H/wp-admin/" "$TWO"' realm_ends("A"); later(900); page("B"); $b = $answer; page("A"); show("$b, $answer");'
  site "a second sign-in does not feed the first"     "out $H/wp-admin/" "$IN"' realm_ends("A"); later(800); sign_in("B", "owner"); page("B"); later(100); page("A");'
  site "the other browser stays when one is ended"    "$A" "$TWO"' realm_ends("A"); later(900); page("A"); page("B");'
  site "a sign-in during a renewal is kept"           "$A" "$IN"' later(900); $meanwhile = function () { sign_in("B", "owner"); }; page("A"); page("B");'
  site "a session ended during a renewal stays ended" "$LOGIN" 'sign_in("A", "owner"); $meanwhile = function () { $GLOBALS["sessions"][1] = array(); }; page("A");'
  site "a sign-out names its own realm session"       "A" "$TWO"' page("A"); show(json_decode(base64_decode(explode(".", get_user_option("openid-connect-generic-last-token-response", 1)["id_token"])[1]), true)["sid"]);'
  # a site user belongs to one account of the realm, whatever its address
  NEXT='account("next", "sub-2", "owner@example.test"); unset($people["owner"]); sign_in("N", "next"); page("N");'
  site "a new holder of the address enters"           "$A" "$IN $NEXT"
  site "the former holder is out meanwhile"           "out $H/wp-admin/" "$IN $NEXT"' later(900); page("N"); page("A");'
  site "the new holder is another site user"          '["","owner@example.test"]' "$IN $NEXT"' show(array_column($users, "mail"));'
  site "who keeps the role the site gave him"         '["editor"]' 'site_user("owner@example.test", "editor", "sub-0"); sign_in("A", "owner"); show($users[1]->roles);'
  site "a member does not get the role of the address" "$S" '$people["owner"]["groups"] = array(); site_user("owner@example.test", "editor"); sign_in("A", "owner"); page("A");'
  site "nobody is written to about the address"       "0" "$IN $NEXT"' show($mails);'
  site "an unproven address stays with its user"      '["owner@example.test",""]' "$IN"' account("next", "sub-2", "owner@example.test", array(), false); sign_in("N", "next"); show(array_column($users, "mail"));'
  site "the same account finds its site user again"   "1" "$TWO"' $people["owner"]["mail"] = "new@example.test"; sign_in("C", "owner"); show(count($users));'
  # no setting of the sign-in is the site's to change: every key plugin 3.11.3 reads
  KEYS='$keys = explode(" ", "login_type login_button_text client_id client_secret scope endpoint_login endpoint_userinfo endpoint_token endpoint_end_session endpoint_jwks issuer jwks_cache_ttl acr_values no_sslverify http_request_timeout allow_internal_idp identity_key nickname_key email_format displayname_format identify_with_username state_time_limit enforce_privacy alternate_redirect_uri token_refresh_enable link_existing_users create_if_does_not_exist redirect_user_back redirect_on_logout enable_logging log_limit ep_login ep_token ep_userinfo"); $new = array_fill_keys($keys, "changed"); $changed = function () use ($keys) { return implode(" ", array_filter($keys, function ($k) { return setting($k) === "changed"; })); };'
  site "a form changes no setting"                    "" "$KEYS"' update_option("openid_connect_generic_settings", $new); show($changed());'
  site "a changed option changes only the secret"     "client_secret" "$KEYS"' $options["openid_connect_generic_settings"] = $new; show($changed());'
  site "wp-cli still writes the secret"               "client_secret" "$KEYS"' define("WP_CLI", true); update_option("openid_connect_generic_settings", $new); show($changed());'
  site "the gate still finds its client"              "wordpress s3cret" '$o = get_option("openid_connect_generic_settings"); show("$o[client_id] $o[client_secret]");'
  site "a site the hook has not set up stays closed"  "false" 'unset($options["openid_connect_generic_settings"]); show(get_option("openid_connect_generic_settings"));'
  R='https://auth.example.test/realms/acme' P='https://auth.example.test/realms/acme/protocol/openid-connect'
  site "the sign-in goes to the realm" "$(printf '%s\n' "$R" "$P/auth" "$P/userinfo" "$P/token" "$P/logout" "$P/certs" wordpress 'openid email profile' auto s3cret preferred_username '{email}')" 'show(implode("\n", array_map("Site\setting", array("issuer", "endpoint_login", "endpoint_userinfo", "endpoint_token", "endpoint_end_session", "endpoint_jwks", "client_id", "scope", "login_type", "client_secret", "identity_key", "email_format"))));'
  site "the switches of the sign-in" '[0,0,"",1,1,1,0,1000,1,0,0,0,0,"","preferred_username","",3600,5,180]' 'show(array_map("Site\setting", array("link_existing_users", "enforce_privacy", "acr_values", "create_if_does_not_exist", "redirect_user_back", "redirect_on_logout", "enable_logging", "log_limit", "token_refresh_enable", "alternate_redirect_uri", "no_sslverify", "allow_internal_idp", "identify_with_username", "login_button_text", "nickname_key", "displayname_format", "jwks_cache_ttl", "http_request_timeout", "state_time_limit")));'
  site "the settings page is gone, others stay" '{"admin_menu":["other"],"admin_init":["other"]}' '$p = new OpenID_Connect_Generic_Settings_Page(); foreach (array("admin_menu", "admin_init") as $t) { $wp_filter[$t] = (object) array("callbacks" => array(10 => array(array("function" => array($p, $t)), array("function" => "other")))); } page("A"); show(array_map(function ($h) { return array_column($h->callbacks[10], "function"); }, array_intersect_key($wp_filter, array("admin_menu" => 1, "admin_init" => 1))));'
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
