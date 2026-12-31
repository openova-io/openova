#!/usr/bin/env bash
# bp-agenity: the error page of the sign-in gate fits what happened.
#
# The gate gives 502, 503 and 504 only when the workspace does not answer: the page says
# so and tries again by itself. 500 is a sign-in that failed: the same address never helps,
# so that page does not reload and offers to sign in once more. The page is a Go
# template that the gate fills in, and so does helm here, once per status.
# After that the older rule, "500 and above", must fail.
#
# Usage: gate-error-page-by-status.sh [chart dir]
# Needs helm, yq (v4) and bash; no cluster.
set -euo pipefail
chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
helm="${HELM_BIN:-helm}"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

mkdir -p "$tmp/page/templates"
printf 'apiVersion: v2\nname: page\nversion: 0.0.1\n' >"$tmp/page/Chart.yaml"
printf 'page: {{ include "error.html" .Values | toJson }}\n' >"$tmp/page/templates/page.yaml"

# says <status> <message> <heading> <reloads: yes or no>
says() {
  local page reloads=no
  "$helm" template page "$tmp/page" --set "StatusCode=$1" --set "Message=$2" --set "RequestID=r-1" >"$tmp/out.yaml"
  page="$(yq -r '.page' "$tmp/out.yaml")"
  case "$page" in *'http-equiv="refresh"'*) reloads=yes ;; esac
  case "$page" in *"<h1>$3</h1>"*) ;; *) echo "status $1 does not say: $3"; return 1 ;; esac
  [ "$reloads" = "$4" ] || { echo "status $1 reloads by itself: $reloads, expected $4"; return 1; }
}
# judge <page template>: prints the first fault and returns 1, or returns 0.
judge() {
  cp "$1" "$tmp/page/templates/_page.tpl"
  for down in 502 503 504; do
    says "$down" "" "The workspace does not answer yet" yes || return 1
  done
  says 500 "" "Please sign in once more" no || return 1
  says 403 "You do not have permission to access this resource." "Your account has no access to this workspace" no || return 1
  says 403 "" "Please sign in once more" no || return 1
}

fault="$(judge "$chart_dir/files/gate-error.html")" || { echo "FAIL: $fault" >&2; exit 1; }
echo "[gate-error-page-by-status] 502 to 504, 500 and 403 each have their own page"

# broken <name> <sed edit of the page> <expected fault>
broken() {
  sed "$2" "$chart_dir/files/gate-error.html" >"$tmp/$1.html"
  if fault="$(judge "$tmp/$1.html")"; then echo "FAIL: broken page $1 passes" >&2; exit 1; fi
  case "$fault" in *"$3"*) echo "  ok: $1 fails" ;; *) echo "FAIL: $1 failed for another reason: $fault" >&2; exit 1 ;; esac
}
broken 500-and-above 's/eq .StatusCode 502 503 504/ge (int .StatusCode) 500/' "status 500 does not say"
broken 500-and-above-reloads '12s/eq .StatusCode 502 503 504/ge (int .StatusCode) 500/' "status 500 reloads by itself"
echo "[gate-error-page-by-status] PASS"
