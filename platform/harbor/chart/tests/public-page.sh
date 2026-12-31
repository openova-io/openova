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
"$helm" dependency build "$chart_dir" >/dev/null 2>&1 || true

out="$("$helm" template smoke "$chart_dir" --set gateway.enabled=true \
  --set gateway.host=registry.smoke.omani.works --set gateway.backendService=harbor \
  --set sso.enabled=true --set sso.sovereignFqdn=smoke.omani.works)"

printf '%s' "$out" | python3 -c '
import re, sys, yaml

page = "/devcenter-api-2.0"
# Only the kinds this test reads: a StatefulSet of the upstream chart
# has a tab at the end of a line, which this parser refuses.
docs = [yaml.safe_load(d) for d in re.split(r"^---.*$", sys.stdin.read(), flags=re.M)
        if re.search(r"^kind: (ConfigMap|HTTPRoute)\s*$", d, flags=re.M)]


def fail(text):
    print("FAIL: " + text, file=sys.stderr)
    sys.exit(1)


def conf(ending):
    found = [d["data"]["nginx.conf"] for d in docs if d["kind"] == "ConfigMap"
             and d["metadata"]["name"].endswith(ending) and "nginx.conf" in d.get("data", {})]
    if len(found) != 1:
        fail(f"{len(found)} ConfigMaps *{ending} hold an nginx.conf, want 1")
    return found[0]


def location(text, path):
    """The block of the location that nginx takes for this path: the longest prefix."""
    if re.search(r"location\s+[~^]", text):
        fail("the nginx.conf has a location by pattern, which this test does not weigh")
    blocks = [(p, b) for eq, p, b in re.findall(r"location\s+(=\s+)?(\S+)\s*\{([^{}]*)\}", text)
              if (path == p if eq else path.startswith(p))]
    if not blocks:
        fail(f"no location of the nginx.conf takes {path}")
    return max(blocks, key=lambda b: len(b[0]))


path, block = location(conf("-portal"), page)
if path != page or "/swagger-ui-index.html" not in block or re.search(r"auth_|return|rewrite|proxy_pass", block):
    fail(f"the portal does not serve {page} as a page of its own: location {path} {{{block}}}")
print(f"  ok: the portal serves {page} as a static page")

path, block = location(conf("-nginx"), page)
if path != "/" or not re.search(r"proxy_pass\s+https?://portal/?;", block) or re.search(r"auth_|return|rewrite", block):
    fail(f"the front door does not hand {page} to the portal: location {path} {{{block}}}")
print(f"  ok: the front door hands {page} to the portal")

routes = [d for d in docs if d["kind"] == "HTTPRoute" and "registry.smoke.omani.works" in d["spec"].get("hostnames", [])]
if len(routes) != 1:
    fail(f"{len(routes)} HTTPRoutes of the host of the registry, want 1")
# The sign-in redirect is what could catch the page: a render without it proves nothing.
if not any(f["type"] == "RequestRedirect" for r in routes[0]["spec"]["rules"] for f in r.get("filters") or []):
    fail("the HTTPRoute was rendered without its sign-in redirect")
taking = []
for rule in routes[0]["spec"]["rules"]:
    for match in rule.get("matches") or [{}]:
        at = match.get("path") or {"type": "PathPrefix", "value": "/"}
        prefix = at["value"].rstrip("/")
        if at["type"] not in ("Exact", "PathPrefix"):
            fail(f"the HTTPRoute matches by {at}, which this test does not weigh")
        if page == at["value"] or (at["type"] == "PathPrefix" and (page + "/").startswith(prefix + "/")):
            taking.append((at["value"], [f["type"] for f in rule.get("filters") or []], [b["name"] for b in rule.get("backendRefs") or []]))
if taking != [("/", [], ["harbor"])]:
    fail(f"the rules of the HTTPRoute that take {page} are {taking}, want the one of all paths to the front door")
print(f"  ok: the HTTPRoute sends {page} to the front door and redirects nothing")
'

echo "[bp-harbor public page] All cases PASS"
