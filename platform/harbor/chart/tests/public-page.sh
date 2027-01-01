#!/usr/bin/env bash
# bp-harbor: the public page of Harbor is served to a visitor without a session.
#
# The registration of Harbor in the platform's realm names one page that a
# visitor opens without an account (attribute bp-sso-bridge.public-page of the
# client `harbor`, platform/keycloak/chart/templates/configmap-sovereign-realm.yaml):
# /devcenter-api-2.0, Harbor's own API documentation. The page belongs to the
# upstream chart, so a new version of it could drop or move the page while the
# registration still names it. This test holds, on the rendered chart:
#   1. the portal serves the path as a static page of its own;
#   2. the front door hands the path to the portal, without a sign-in in front;
#   3. no rule of the HTTPRoute catches the path but the one of all paths, which
#      goes to the front door and redirects nothing.
#
# Usage: bash tests/public-page.sh [CHART_DIR]
set -euo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
helm="${HELM_BIN:-helm}"
page="/devcenter-api-2.0"
"$helm" dependency build "$chart_dir" >/dev/null 2>&1 || true

out="$("$helm" template smoke "$chart_dir" --set gateway.enabled=true \
  --set gateway.host=registry.smoke.omani.works --set gateway.backendService=harbor \
  --set sso.enabled=true --set sso.sovereignFqdn=smoke.omani.works)"
docs="$(yq -o=json -I=0 'select(.kind == "ConfigMap" or .kind == "HTTPRoute")' <<<"$out")"

# judge <jq program>: runs it on the list of the documents with $page set. The
# program ends with fail(<text>) or with the text of what it found in order.
judge() {
  local found
  found="$(jq -rs --arg page "$page" '
    def fail(text): "FAIL: \(text)\n" | halt_error(1);

    # The nginx.conf of the one ConfigMap whose name has this ending.
    def conf(ending):
      [.[] | select(.kind == "ConfigMap" and (.metadata.name | endswith(ending)))
        | .data["nginx.conf"] // empty]
      | if length == 1 then .[0]
        else fail("\(length) ConfigMaps *\(ending) hold an nginx.conf, want 1") end;

    # The location that nginx takes for the page: the exact one, else the longest prefix.
    def location:
      if test("location\\s+[~^]") then
        fail("the nginx.conf has a location by pattern, which this test does not weigh")
      else
        [scan("location\\s+(=\\s+)?(\\S+)\\s*\\{([^{}]*)\\}")
          | {exact: (.[0] != null), path: .[1], block: .[2]}
          | select(.path as $at | if .exact then $page == $at else ($page | startswith($at)) end)]
        | if length == 0 then fail("no location of the nginx.conf takes \($page)")
          else max_by([.exact, (.path | length)]) end
      end;
    '"$1" <<<"$docs")"
  # A program that found nothing to say has judged nothing.
  [ -n "$found" ] || { echo "FAIL: a case of this test gave no answer" >&2; return 1; }
  echo "  ok: $found"
}

judge '
  conf("-portal") | location
  | if .path == $page and (.block | contains("/swagger-ui-index.html"))
      and (.block | test("auth_|return|rewrite|proxy_pass") | not)
    then "the portal serves \($page) as a static page"
    else fail("the portal does not serve \($page) as a page of its own: location \(.path) {\(.block)}") end'

judge '
  conf("-nginx") | location
  | if .path == "/" and (.block | test("proxy_pass\\s+https?://portal/?;"))
      and (.block | test("auth_|return|rewrite") | not)
    then "the front door hands \($page) to the portal"
    else fail("the front door does not hand \($page) to the portal: location \(.path) {\(.block)}") end'

judge '
  [.[] | select(.kind == "HTTPRoute" and (.spec.hostnames // [] | index("registry.smoke.omani.works") != null))]
  | if length != 1 then fail("\(length) HTTPRoutes of the host of the registry, want 1") else .[0].spec.rules end
  # The sign-in redirect is what could catch the page: a render without it proves nothing.
  | if any(.[].filters[]?; .type == "RequestRedirect") then .
    else fail("the HTTPRoute was rendered without its sign-in redirect") end
  | [.[] | . as $rule | (.matches // [] | if length == 0 then [{}] else . end)[]
      | (.path // {type: "PathPrefix", value: "/"}) as $at
      | if $at.type != "Exact" and $at.type != "PathPrefix"
        then fail("the HTTPRoute matches by \($at), which this test does not weigh") else . end
      | select($page == $at.value or ($at.type == "PathPrefix"
          and ($page + "/" | startswith(($at.value | sub("/+$"; "")) + "/"))))
      | [$at.value, [$rule.filters[]?.type], [$rule.backendRefs[]?.name]]]
  | if . == [["/", [], ["harbor"]]] then "the HTTPRoute sends \($page) to the front door and redirects nothing"
    else fail("the rules of the HTTPRoute that take \($page) are \(.), want the one of all paths to the front door") end'

echo "[bp-harbor public page] All cases PASS"
