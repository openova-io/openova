#!/usr/bin/env bash
# bp-wordpress-tenant: a host under `console.` and a wildcard are refused by the render with a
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
render() { helm template release "$CHART_DIR" -n acme --set smeDomain=acme.example.test --set adminUser.email=admin@example.test "$@" >"$TMP/out.yaml" 2>"$TMP/err"; }

for key in gateway.host; do
  render --set "$key=blog.acme.example.test" || { echo "FAIL: $key on an own host does not render"; cat "$TMP/err"; exit 1; }
  hosts="$(yq -N 'select(.kind == "HTTPRoute") | .spec.hostnames[]' "$TMP/out.yaml")"
  case " $(echo $hosts) " in
    *" blog.acme.example.test "*) echo "  ok    $key: the route names the own host" ;;
    *) echo "FAIL: $key: no HTTPRoute names blog.acme.example.test, the routes name: $hosts"; exit 1 ;;
  esac
  for host in console.acme.example.test Console.acme.example.test '*.console.acme.example.test' '*.acme.example.test'; do
    if render --set "$key=$host"; then echo "FAIL: $key=$host renders"; exit 1; fi
    grep -F "${key%%\[*} names" "$TMP/err" >/dev/null || { echo "FAIL: $key=$host is refused without naming the value:"; cat "$TMP/err"; exit 1; }
    echo "  ok    $key=$host is refused"
  done
done

# The table the policy and the API are tested with too: the column chart.
TABLE="$CHART_DIR/../../kyverno-policies/chart/tests/route-host-ownership/hosts.tsv"
n=0
while IFS=$'\t' read -r host _ want _; do
  case "$host" in ''|'#'*) continue ;; esac
  n=$((n + 1))
  got=refuse
  if render --set-string "gateway.host=$host"; then
    got=admit
    yq -N 'select(.kind == "HTTPRoute") | .spec.hostnames[]' "$TMP/out.yaml" > "$TMP/hosts"
    grep -Fx -- "$host" "$TMP/hosts" >/dev/null || { echo "FAIL: gateway.host=$host renders, and no route names it"; exit 1; }
  else
    grep -F "gateway.host names" "$TMP/err" >/dev/null || { echo "FAIL: gateway.host=$host is refused without naming the value:"; cat "$TMP/err"; exit 1; }
  fi
  [ "$got" = "$want" ] || { echo "FAIL: gateway.host=$host: the render says $got, the table $want"; exit 1; }
done < "$TABLE"
[ "$n" -ge 20 ] || { echo "FAIL: only $n hosts read from $TABLE"; exit 1; }
echo "  ok    the render agrees with the table on $n hosts"
