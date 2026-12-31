#!/usr/bin/env bash
# bp-project-stage: what an agent stages is one container at one port behind the
# Application's own address, without a right, a secret or a disk; an image without a
# registry or a digest, a privileged port and a host that is not the Application's are
# refused by the render, and the default values render nothing.
#
# Usage: bash tests/render.sh [CHART_DIR]
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "${BASH_SOURCE[0]}")/..}" && pwd)"
VALUES="$CHART_DIR/ci/nodeport-render-values.yaml"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $*"; exit 1; }
render() { helm template web-rtz-a "$CHART_DIR" -n acme "$@" >"$TMP/out.yaml" 2>"$TMP/err"; }

# expect <what> <wanted> <yq expression>: over every object of the last render.
expect() {
  local got
  got="$(yq -N "$3" "$TMP/out.yaml")"
  [ "$got" = "$2" ] || fail "$1: got '$got', want '$2'"
  echo "  ok    $1"
}

# refused <words of the refusal> <helm arguments...>
refused() {
  local words="$1"
  shift
  if render -f "$VALUES" "$@"; then fail "$* renders"; fi
  grep -F -- "$words" "$TMP/err" >/dev/null || { cat "$TMP/err"; fail "$* is refused for another reason than '$words'"; }
  echo "  ok    $* is refused"
}

render || { cat "$TMP/err"; fail "the default values do not render"; }
[ -z "$(yq -N 'select(.kind != null) | .kind' "$TMP/out.yaml")" ] || fail "the default values render an object"
echo "  ok    the default values render nothing"

render -f "$VALUES" || { cat "$TMP/err"; fail "a staging does not render"; }
[ "$(yq -N 'select(.kind != null) | .kind' "$TMP/out.yaml" | sort | tr '\n' ' ')" = "Deployment HTTPRoute Service ServiceAccount " ] || fail "a staging renders other objects: $(yq -N .kind "$TMP/out.yaml")"
echo "  ok    a staging is a Deployment, a Service, a ServiceAccount and a route"
pod='select(.kind == "Deployment") | .spec.template.spec'
expect "one container" 1 "$pod | .containers | length"
expect "no account token in the Pod" false "$pod | .automountServiceAccountToken"
expect "no account token of the account" false 'select(.kind == "ServiceAccount") | .automountServiceAccountToken'
expect "not as root" "true true" "$pod | (.securityContext.runAsNonRoot | tostring) + \" \" + (.containers[0].securityContext.runAsNonRoot | tostring)"
expect "no further right" "false true ALL" "$pod | .containers[0].securityContext | (.allowPrivilegeEscalation | tostring) + \" \" + (.readOnlyRootFilesystem | tostring) + \" \" + (.capabilities.drop | join(\",\"))"
expect "the default seccomp profile" RuntimeDefault "$pod | .securityContext.seccompProfile.type"
expect "an empty folder is the only volume" "name,emptyDir" "$pod | .volumes[] | keys | join(\",\")"
expect "the image as named" "$(yq '.image' "$VALUES")" "$pod | .containers[0].image"
expect "the Pods are held to the Organization's images" "organization" 'select(.kind == "Deployment") | .spec.template.metadata.labels["catalyst.openova.io/image-path"]'
expect "a Service inside the cluster" "ClusterIP" 'select(.kind == "Service") | .spec.type'
expect "the route names the Application's address alone" "web-stage.acme.example.test" 'select(.kind == "HTTPRoute") | .spec.hostnames[]'

render -f "$VALUES" --set port=9000 --set replicas=2 || { cat "$TMP/err"; fail "another port does not render"; }
expect "the port reaches the container" "9000 9000 2" 'select(.kind == "Deployment") | (.spec.template.spec.containers[0].ports[0].containerPort | tostring) + " " + .spec.template.spec.containers[0].env[0].value + " " + (.spec.replicas | tostring)'
render -f "$VALUES" --set openova.endpoints=null || { cat "$TMP/err"; fail "a staging without an address does not render"; }
[ -z "$(yq -N 'select(.kind == "HTTPRoute") | .kind' "$TMP/out.yaml")" ] || fail "a route without an address"
echo "  ok    without an address there is no route"

digest="@sha256:$(printf 'a%.0s' {1..64})"
refused "image is empty" --set-string image=
for image in "registry.example.test/shop/web:1.2" "shop/web$digest" "registry.example.test/shop/web@sha256:aa" "registry.example.test/Shop/web$digest" "registry.example.test/shop/web $digest"; do
  refused "image names" --set-string "image=$image"
done
for port in 80 0 65536 http -1; do
  refused "port is" --set-string "port=$port"
done
refused "at most 63 characters" --set-string "openova.endpoints[0].hostname=$(printf 'a%.0s' {1..64}).example.test"

# The table the policy and the API are tested with too: the column chart.
TABLE="$CHART_DIR/../../kyverno-policies/chart/tests/route-host-ownership/hosts.tsv"
n=0
while IFS=$'\t' read -r host _ want _; do
  case "$host" in ''|'#'*) continue ;; esac
  n=$((n + 1))
  printf 'openova:\n  endpoints:\n    - {name: web, hostname: "%s", launchDefault: true}\n' "$host" >"$TMP/host.yaml"
  got=refuse
  if render -f "$VALUES" -f "$TMP/host.yaml"; then
    got=admit
    yq -N 'select(.kind == "HTTPRoute") | .spec.hostnames[]' "$TMP/out.yaml" >"$TMP/hosts"
    grep -Fx -- "$host" "$TMP/hosts" >/dev/null || fail "the address $host renders, and no route names it"
  else
    grep -F "openova.endpoints names" "$TMP/err" >/dev/null || { cat "$TMP/err"; fail "the address $host is refused without naming the value"; }
  fi
  [ "$got" = "$want" ] || fail "the address $host: the render says $got, the table $want"
done <"$TABLE"
[ "$n" -ge 20 ] || fail "only $n hosts read from $TABLE"
echo "  ok    the render agrees with the table on $n hosts"
echo "PASS: bp-project-stage render"
