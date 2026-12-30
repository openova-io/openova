#!/usr/bin/env bash
# bp-openova-mcp: a host under `console.` and a wildcard are refused by the render with a
# plain line that names the value, because under a console host only the platform
# serves pages (SEC-648); an own host renders the route on exactly that host.
#
# Usage: tests/console-host-refused.sh [chart_dir]
set -euo pipefail
CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
if [ -f "$CHART_DIR/Chart.lock" ] && [ -z "$(ls -A "$CHART_DIR/charts" 2>/dev/null)" ]; then
  helm dependency build "$CHART_DIR" >/dev/null
fi
render() { helm template release "$CHART_DIR" -n acme  "$@" >"$TMP/out.yaml" 2>"$TMP/err"; }

for key in httpRoute.hostnames[0]; do
  render --set "$key=tools.acme.example.test" || { echo "FAIL: $key on an own host does not render"; cat "$TMP/err"; exit 1; }
  hosts="$(yq -N 'select(.kind == "HTTPRoute") | .spec.hostnames[]' "$TMP/out.yaml")"
  case " $(echo $hosts) " in
    *" tools.acme.example.test "*) echo "  ok    $key: the route names the own host" ;;
    *) echo "FAIL: $key: no HTTPRoute names tools.acme.example.test, the routes name: $hosts"; exit 1 ;;
  esac
  for host in console.acme.example.test Console.acme.example.test '*.console.acme.example.test' '*.acme.example.test'; do
    if render --set "$key=$host"; then echo "FAIL: $key=$host renders"; exit 1; fi
    grep -F "${key%%\[*} names" "$TMP/err" >/dev/null || { echo "FAIL: $key=$host is refused without naming the value:"; cat "$TMP/err"; exit 1; }
    echo "  ok    $key=$host is refused"
  done
done

render --set 'httpRoute.hostnames={}' || { echo "FAIL: one empty entry in httpRoute.hostnames does not render"; cat "$TMP/err"; exit 1; }
if [ -n "$(yq -N 'select(.kind == "HTTPRoute") | .metadata.name' "$TMP/out.yaml")" ]; then
  echo "FAIL: one empty entry in httpRoute.hostnames renders a route"; exit 1
fi
echo "  ok    one empty entry is no host: no route renders"
