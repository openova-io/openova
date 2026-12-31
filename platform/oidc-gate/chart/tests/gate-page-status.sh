#!/usr/bin/env bash
# bp-oidc-gate: what the page of a sign-in gate says for each status of the
# proxy, for the three charts that bring such a page.
#
# Only 502, 503 and 504 mean that the application behind the gate does not
# answer: there the page loads the same address again by itself. The proxy
# answers 500 when the sign-in itself failed (a used or expired code). The same
# address fails again each time, so the page must lead to "/", where a new
# sign-in starts, and must not reload.
#
# The page is a Go template. A chart made here for the test runs it once per
# status, with the fields the proxy gives it.
#
# Usage: gate-page-status.sh [chart dir]
# Needs helm and bash; no cluster.
set -euo pipefail
chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
helm="${HELM_BIN:-helm}"
fail() { echo "[gate-page-status] FAIL: $*" >&2; exit 1; }
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

mkdir "$tmp/templates"
printf 'apiVersion: v2\nname: page\nversion: 0.0.0\n' >"$tmp/Chart.yaml"

# show <status> <message>: the page the proxy would send.
show() {
  printf '{{ dict "page" (include "error.html" (dict "StatusCode" %s "Message" "%s" "RequestID" "made-up-id")) | toYaml }}\n' "$1" "$2" \
    >"$tmp/templates/page.yaml"
  "$helm" template page "$tmp"
}

judge() {
  local page="$1" status message want got heading reload button
  [ -f "$page" ] || fail "no page at $page"
  cp "$page" "$tmp/templates/_page.tpl"
  while IFS='|' read -r status message want; do
    got="$(show "$status" "$message")" || fail "$page: status $status does not render"
    heading="$(sed -n 's:.*<h1>\(.*\)</h1>.*:\1:p' <<<"$got")"
    button="$(sed -n 's/.*class="go" href="\([^"]*\)".*/\1/p' <<<"$got")"
    reload=stays
    if grep -q 'http-equiv="refresh"' <<<"$got"; then reload=reloads; fi
    # "application" in two of the pages, "workspace" in the third.
    heading="$(sed 's/application\|workspace/X/' <<<"$heading")"
    [ "$heading, $reload, button to '$button'" = "$want" ] \
      || fail "$page: status $status shows: $heading, $reload, button to '$button'; expected: $want"
    grep -q 'made-up-id' <<<"$got" || fail "$page: status $status does not show the number of the request"
  done <<'CASES'
400|The request is not readable|Please sign in once more, stays, button to '/'
403|You do not have permission to access this resource.|Your account has no access to this X, stays, button to '/'
403|Login Failed: Unable to find a valid CSRF token. Please try again.|Please sign in once more, stays, button to '/'
500|Oops! Something went wrong.|Please sign in once more, stays, button to '/'
502|There was a problem connecting to the upstream server.|The X does not answer yet, reloads, button to ''
503|No answer|The X does not answer yet, reloads, button to ''
504|No answer|The X does not answer yet, reloads, button to ''
CASES
}

judge "$chart_dir/files/gate-error.html"
judge "$chart_dir/../../cilium/chart/files/gate-error.html"
judge "$chart_dir/../../../products/agenity/chart/files/gate-error.html"
echo "[gate-page-status] PASS"
