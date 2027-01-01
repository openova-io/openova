#!/usr/bin/env bash
# bp-agenity — how the sign-in gate runs its proxy.
#
#   1. The proxy is not older than the release that closed the last hole known
#      in the way the gate uses it (credentials of a failed sign-in in the log).
#   2. The client secret and the cookie secret reach the proxy as files of a
#      read-only mount: no variable, no argument, no secretKeyRef holds one,
#      and the files are the keys the ExternalSecret writes.
#   3. The ExternalSecret names its entry in the exception register, and that
#      entry matches the Secret's name.
#   4. The proxy asks Keycloak for new tokens before the access token ends.
#      It compares the groups of its own cookie; without this a person who left
#      the group keeps the access until the cookie ends. A page that is still
#      open must not break the sign-in that follows: its calls get a 401 and no
#      cookie, and tabs loaded at once have a cookie each.
#   5. The client asks for the scope `basic`, which carries the user's `sub`,
#      and not for `roles`: a session of more than 4 KB is split into two
#      cookies, and one that grows past that at a refresh ends early (#5334).
#   6. The route drops the headers X-Auth-Request-* and X-Forwarded-Access-Token
#      of a caller. The proxy replaces X-Forwarded-User and its kind by itself,
#      but passes these on.
#   7. A sign-in may take an hour, and who does not get in reads what to do: the
#      page comes with the chart, in the folder where the proxy looks for it, and
#      a changed page starts the proxy again.
#   8. The proxy has the arguments listed here and no other. One more, such as
#      --skip-auth-regex, can open the gate to everybody: read about it, then
#      add it to the list.
#   8. The session cookie is SameSite=Lax. Each answer of the gate's route says
#      that only a page of the same address may show it in a frame, and the
#      header is added beside one of the workspace's own, never in its place.
#
# Usage: gate-proxy-hardening-render.sh [chart dir]
# Needs helm, yq and bash; no cluster.

set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
register="$chart_dir/../../../scripts/secret-guard-baselines/secret-object-register.yaml"
helm="${HELM_BIN:-helm}"
oldest=v7.15.5

fail() {
  echo "FAIL: $1" >&2
  exit 1
}

render="$("$helm" template agenity "$chart_dir" --namespace acme \
  --set "sovereignFqdn=acme.example.com" \
  --set "httpRoute.hostnames[0]=agenity.acme.example.com" \
  --set "oidcGate.issuerHost=example.com" \
  --set "oidcGate.allowedGroups[0]=acme" \
  --api-versions "cilium.io/v2" \
  --api-versions "external-secrets.io/v1")" || fail "the chart does not render"

gate="$(yq 'select(.kind == "Deployment" and .metadata.name == "oidc-gate-agenity-acme")' <<<"$render")"
[ -n "$gate" ] || fail "no gate rendered, the test proves nothing"
pod() { yq "$1" <<<"$gate"; }
args="$(pod '.spec.template.spec.containers[0].args[]')"
arg() { sed -n "s/^--$1=//p" <<<"$args"; }

echo "[gate-proxy-hardening] Case 1: the proxy is $oldest or newer"
image="$(pod '.spec.template.spec.containers[0].image')"
tag="${image##*:}"
[[ "$tag" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || fail "the proxy's image has no plain version: $image"
[ "$(printf '%s\n%s\n' "$oldest" "$tag" | sort -V | sed -n 1p)" = "$oldest" ] \
  || fail "the proxy is $tag, older than $oldest"

echo "[gate-proxy-hardening] Case 2: both secrets are files of a read-only mount"
got="$(yq '[.. | select(tag == "!!map" and has("secretKeyRef"))] | length' <<<"$gate")"
[ "$got" = 0 ] || fail "the gate takes $got value(s) through secretKeyRef"
got="$(pod '[.spec.template.spec.containers[0].env // [] | .[].name] | join(" ")')"
[ -z "$got" ] || fail "the gate sets variables: $got"
[ "$(pod '.spec.template.spec.containers[0] | has("envFrom")')" = false ] || fail "the gate takes variables through envFrom"
if grep -qE '^--(client|cookie)-secret=' <<<"$args"; then fail "a secret stands in the arguments"; fi
dir="$(pod '.spec.template.spec.containers[0].volumeMounts[] | select(.readOnly == true and .name == "sign-on") | .mountPath')"
[ "$(wc -w <<<"$dir")" = 1 ] || fail "expected one read-only mount, got: '${dir:-none}'"
got="$(arg client-secret-file) $(arg cookie-secret-file)"
[ "$got" = "$dir/client-secret $dir/cookie-secret" ] || fail "the proxy reads the files '$got', the mount is $dir"
secret="$(pod '.spec.template.spec.volumes[] | select(has("secret")) | .secret.secretName')"
files="$(pod '[.spec.template.spec.volumes[] | select(has("secret")) | .secret.items[] | .key + ">" + .path] | join(" ")')"
[ "$files" = "client-secret>client-secret cookie-secret>cookie-secret" ] || fail "the mount holds: '$files'"
es="$(yq 'select(.kind == "ExternalSecret")' <<<"$render")"
got="$(yq '.spec.target.name + " " + (.spec.target.template.data | keys | sort | join(" "))' <<<"$es")"
[ "$got" = "$secret client-secret cookie-secret" ] || fail "the ExternalSecret writes '$got', the gate mounts $secret"
got="$(pod '.spec.template.spec.volumes[] | select(has("secret")) | .secret.defaultMode')"
[ "$got" = 0440 ] || fail "the files have mode $got, not 0440"
[ "$(pod '.spec.template.spec.securityContext | .fsGroup == .runAsUser')" = true ] \
  || fail "the proxy's user cannot read a file of mode 0440: fsGroup is not its group"

echo "[gate-proxy-hardening] Case 3: the ExternalSecret has its entry in the register"
id="$(yq '.metadata.annotations["secrets.openova.io/register-id"] // ""' <<<"$es")"
[ -n "$id" ] || fail "the ExternalSecret has no annotation secrets.openova.io/register-id"
[ -f "$register" ] || fail "no register at $register"
pattern="$(id="$id" yq '.entries[] | select(.id == strenv(id) and .namespace == "<organization>") | .name' "$register")"
[ -n "$pattern" ] || fail "the register has no entry $id for an Organization's namespace"
[[ "$secret" =~ $pattern ]] || fail "the entry $id ($pattern) does not match the Secret $secret"

echo "[gate-proxy-hardening] Case 4: the groups are read again before the access token ends"
refresh="$(arg cookie-refresh)"
[[ "$refresh" =~ ^([1-9][0-9]*)m$ ]] || fail "the proxy never refreshes a session; --cookie-refresh is '${refresh:-not set}'"
client="$(yq 'select(.kind == "ConfigMap" and .metadata.name == "*-sso-registration") | .data["client.json"]' <<<"$render")"
lifespan="$(yq -p json '.attributes["access.token.lifespan"]' <<<"$client")"
[ $((BASH_REMATCH[1] * 60)) -lt "$lifespan" ] || fail "--cookie-refresh=$refresh is not below the access token's $lifespan seconds"
got="$(arg api-route) $(arg cookie-csrf-per-request) $(arg cookie-csrf-per-request-limit)"
[ "$got" = "^/api true 20" ] || fail "an open page or a second tab breaks the sign-in: '$got'"

echo "[gate-proxy-hardening] Case 5: the client asks for the scope basic, not for roles"
got="$(yq -p json -o yaml '[.defaultClientScopes[] | select(. == "basic")] | length' <<<"$client")"
[ "$got" = 1 ] || fail "defaultClientScopes does not hold basic"
got="$(yq -p json -o yaml '[.defaultClientScopes[] | select(. == "roles")] | length' <<<"$client")"
[ "$got" = 0 ] || fail "defaultClientScopes holds roles, which makes the session larger than one cookie"

echo "[gate-proxy-hardening] Case 6: the route drops the identity headers the proxy passes on"
rules="$(yq 'select(.kind == "HTTPRoute") | .spec.rules[] | select(has("backendRefs"))' <<<"$render")"
got="$(yq '[.filters // [] | .[] | select(.type == "RequestHeaderModifier") | .requestHeaderModifier.remove[]] | sort | join(" ")' <<<"$rules")"
want="X-Auth-Request-Access-Token X-Auth-Request-Email X-Auth-Request-Groups X-Auth-Request-Preferred-Username X-Auth-Request-Redirect X-Auth-Request-User X-Forwarded-Access-Token"
[ "$got" = "$want" ] || fail "the route to the gate drops '${got:-nothing}', expected '$want'"

echo "[gate-proxy-hardening] Case 7: a sign-in may take an hour, and the gate says what to do"
[ "$(arg cookie-csrf-expire)" = 1h ] || fail "a sign-in may take '$(arg cookie-csrf-expire)', not an hour"
pages="$(pod '.spec.template.spec.volumes[] | select(has("configMap")) | .configMap.name')"
got="$(pod '.spec.template.spec.containers[0].volumeMounts[] | select(.name == "pages") | .mountPath')"
[ -n "$got" ] && [ "$got" = "$(arg custom-templates-dir)" ] || fail "the pages are mounted at '$got', the proxy looks in '$(arg custom-templates-dir)'"
page="$(name="$pages" yq 'select(.kind == "ConfigMap" and .metadata.name == strenv(name)) | .data["error.html"]' <<<"$render")"
[ "$page" = "$(cat "$chart_dir/files/gate-error.html")" ] || fail "the ConfigMap $pages does not hold the page of the chart"
got="$(pod '.spec.template.metadata.annotations["checksum/pages"]')"
[ "$got" = "$(sha256sum <"$chart_dir/files/gate-error.html" | cut -d' ' -f1)" ] || fail "a changed page does not start the proxy again"
got="$(yq -p json -o yaml '.name' <<<"$client")"
[ "$got" = Agenity ] || fail "the sign-in page would name the application '$got', not 'Agenity'"

echo "[gate-proxy-hardening] Case 8: the proxy has no argument that is not known here"
got="$(sed -n 's/^--\([a-z0-9-]*\).*/\1/p' <<<"$args" | sort -u | xargs)"
want="allowed-group api-route client-id client-secret-file cookie-csrf-expire cookie-csrf-per-request cookie-csrf-per-request-limit cookie-name cookie-refresh cookie-samesite cookie-secret-file cookie-secure custom-templates-dir email-domain http-address login-url oidc-issuer-url oidc-jwks-url profile-url provider redeem-url redirect-url request-logging-format reverse-proxy scope set-xauthrequest skip-oidc-discovery skip-provider-button standard-logging-format upstream whitelist-domain"
[ "$got" = "$want" ] || fail "the proxy has the arguments '$got', expected '$want'"
[ "$(arg cookie-secure)" = true ] || fail "the session cookie also goes over plain http"

echo "[gate-proxy-hardening] Case 8: the cookie's site, and who may show the dashboard in a frame"
[ "$(arg cookie-samesite)" = lax ] || fail "the session cookie has SameSite '$(arg cookie-samesite)', expected lax"
got="$(yq -o json -I 0 '[.filters // [] | .[] | select(.type == "ResponseHeaderModifier") | .responseHeaderModifier]' <<<"$rules")"
want='[{"add":[{"name":"Content-Security-Policy","value":"frame-ancestors '"'self'"'"}]}]'
[ "$got" = "$want" ] || fail "the route to the gate changes the answer by '$got', expected '$want'"

echo "[gate-proxy-hardening] PASS"
