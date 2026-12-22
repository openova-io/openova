#!/usr/bin/env bash
# bp-stalwart-tenant: each HTTP Service of the chart reaches its own server only.
#
# The webmail Pod carries the selector labels of the mail server, so the
# mail server's Services select it too. A Service sends traffic to a selected
# Pod only when the Pod has a container port named like its targetPort, so the
# port names keep the two servers apart. The Deployment's selector cannot be
# changed on a running release.
#
#   P1  Services -web and -headless find their HTTP port on the mail server's
#       Pod (8080, and 8443 for https on -web) and on no other Pod.
#   P2  Service -webmail finds its port on the webmail Pod (8888) and on no
#       other Pod.
#   P3  both probes of the webmail container name a port the container has.
#
# Usage: tests/service-ports-render.sh [chart_dir]. CI runs it under the yq of
# the release (v4.44.3); only plain selections, `yq e` one document at a time.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
FAIL=0
pass() { echo "  ok    $1"; }
fail() { echo "  FAIL  $1"; FAIL=1; }

cd "$CHART_DIR"
if [ ! -f charts/secrets-lib-0.1.0.tgz ] || [ ! -f charts/common-0.1.3.tgz ]; then
  helm dependency build >/dev/null
fi
helm template stalwart-tenant . --namespace acme --set domain.primary=acme.example.test > "$TMP/r.yaml"
q() { yq e -N "$1" "$TMP/r.yaml"; }
FULL=stalwart-tenant-bp-stalwart-tenant
POD='select(.kind == "Deployment" or .kind == "StatefulSet" or .kind == "DaemonSet" or .kind == "Job")'

q "$POD | .kind + \"/\" + .metadata.name" > "$TMP/workloads"

# reached <service>: one line "<service port name> <workload> <container port>"
# for each Pod template the Service selects that has a container port of the
# name the Service's targetPort gives, sorted.
reached() {
  local svc="select(.kind == \"Service\" and .metadata.name == \"$1\")" wl sel want
  q "$svc | .spec.selector | to_entries | .[] | .key + \"=\" + .value" > "$TMP/selector"
  q "$svc | .spec.ports[] | .name + \" \" + .targetPort" > "$TMP/ports"
  while IFS= read -r wl; do
    sel="select(.kind == \"${wl%%/*}\" and .metadata.name == \"${wl#*/}\") | .spec.template"
    q "$sel | .metadata.labels | to_entries | .[] | .key + \"=\" + .value" > "$TMP/labels"
    while IFS= read -r want; do
      grep -qxF -- "$want" "$TMP/labels" || continue 2
    done < "$TMP/selector"
    q "$sel | .spec.containers[].ports[] | .name + \" \" + .containerPort" > "$TMP/cports"
    awk -v wl="$wl" 'NR == FNR { n[$1] = $2; next } ($2 in n) { print $1, wl, n[$2] }' "$TMP/cports" "$TMP/ports"
  done < "$TMP/workloads" | sort
}
check() { # <id> <service> <expected lines>
  local got
  got="$(reached "$2")"
  if [ "$got" = "$3" ]; then pass "$1 Service $2: $(printf '%s' "$got" | tr '\n' ';')"
  else fail "$1 Service $2 reaches '$(printf '%s' "$got" | tr '\n' ';')', want '$(printf '%s' "$3" | tr '\n' ';')'"; fi
}

echo "[bp-stalwart-tenant] P1: the mail server's Services reach the mail server only"
check P1 "$FULL-web" "http StatefulSet/$FULL 8080
https StatefulSet/$FULL 8443"
check P1 "$FULL-headless" "http StatefulSet/$FULL 8080"

echo "[bp-stalwart-tenant] P2: the webmail Service reaches the webmail only"
check P2 "$FULL-webmail" "http Deployment/$FULL-webmail 8888"

echo "[bp-stalwart-tenant] P3: the webmail probes name a port of the container"
C="select(.kind == \"Deployment\" and .metadata.name == \"$FULL-webmail\") | .spec.template.spec.containers[] | select(.name == \"webmail\")"
port="$(q "$C | .ports[] | .name")"
got="$(q "$C | .livenessProbe.tcpSocket.port + \" \" + .readinessProbe.httpGet.port")"
[ -n "$port" ] && [ "$got" = "$port $port" ] && pass "P3 both probes use port $port" || fail "P3 port '$port', probes '$got'"

[ "$FAIL" = 0 ] || { echo "FAIL: bp-stalwart-tenant service ports render"; exit 1; }
echo "PASS: bp-stalwart-tenant service ports render"
