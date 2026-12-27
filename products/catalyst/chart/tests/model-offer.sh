#!/usr/bin/env bash
# bp-catalyst-platform: the offer of the model gateway (ADR-0051) to the
# Sovereigns this one creates, as catalyst-api reads it.
#   1. no offer: the variable is there and empty;
#   2. an offer: https://models.<global.sovereignFQDN>;
#   3. an offer that is no boolean, or without a name, fails the render, by name;
#   4. the kit key MODEL_PLANE_OFFER, filled as Flux fills it, gives the API the
#      address (slot 13) and opens the route on that same host (slot 81), and
#      without the key neither is there;
#   5. the literal manifest beside the template names it, empty;
#   6. the API reads the variable the chart sets;
#   7. the key is one an owner may set.
# Usage: bash tests/model-offer.sh [CHART_DIR]
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
helm dependency build --skip-refresh "$CHART_DIR" > /dev/null
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
cd "$CHART_DIR"
root="$(cd "$CHART_DIR/../../.." && pwd)"
kit="$root/clusters/_template/bootstrap-kit"
name=CATALYST_MODEL_GATEWAY_URL
fail=0

render() { helm template smoke . --show-only templates/api-deployment.yaml --set global.sovereignFQDN=t01.example.org "$@"; }
value() { # FILE: "<name>=<value>" of the env entry, so an absent entry is no pass
  yq "select(.kind == \"Deployment\" and .metadata.name == \"catalyst-api\") | .spec.template.spec.containers[] | select(.name == \"catalyst-api\") | .env[] | select(.name == \"$name\") | .name + \"=\" + .value" "$1"
}
expect() { # label got want
  if [ "$2" = "$3" ]; then echo "  PASS $1"; else echo "FAIL: $1: '$2', want '$3'" >&2; fail=1; fi
}

# 1, 2
render > "$TMP/none.yaml"
expect "no offer: no address" "$(value "$TMP/none.yaml")" "$name="
render --set catalystApi.modelGateway.offer=true > "$TMP/offer.yaml"
expect "an offer: the Sovereign's own name" "$(value "$TMP/offer.yaml")" "$name=https://models.t01.example.org"

# 3
refused() { # label, text of the refusal, helm arguments
  local label="$1" text="$2"; shift 2
  if render "$@" > /dev/null 2> "$TMP/err"; then echo "FAIL: $label renders" >&2; fail=1
  elif grep -q -F "$text" "$TMP/err"; then echo "  PASS $label is refused"
  else echo "FAIL: $label: refused for another reason" >&2; tail -n 2 "$TMP/err" >&2; fail=1; fi
}
refused "the text true" "catalystApi.modelGateway.offer must be true or false" --set-string catalystApi.modelGateway.offer=true
refused "an offer without a value" "catalystApi.modelGateway.offer must be true or false" --set catalystApi.modelGateway=null
refused "an offer without a name" "catalystApi.modelGateway.offer needs global.sovereignFQDN" --set catalystApi.modelGateway.offer=true --set global.sovereignFQDN=

# 4
slot_values() { # SLOT RELEASE OFFER: the release's values as Flux fills them
  sed -e "s|\${MODEL_PLANE_OFFER:=false}|$3|g" -e 's|${SOVEREIGN_FQDN}|t01.example.org|g' \
    -e 's/${[A-Z0-9_]*:[=-]\([^{}]*\)}/\1/g' -e 's/${[A-Z0-9_]*:[=-]\([^{}]*\)}/\1/g' "$kit/$1" > "$TMP/slot.yaml"
  yq "select(.kind == \"HelmRelease\" and .metadata.name == \"$2\") | .spec.values" "$TMP/slot.yaml"
}
from_slot() { # OFFER: the address of slot 13 and the route of slot 81
  slot_values 13-bp-catalyst-platform.yaml bp-catalyst-platform "$1" |
    yq '{"catalystApi": {"modelGateway": .catalystApi.modelGateway}}' - > "$TMP/slot13.yaml"
  render -f "$TMP/slot13.yaml" > "$TMP/slot-render.yaml"
  echo "$(value "$TMP/slot-render.yaml") $(slot_values 81-bp-model-gateway.yaml bp-model-gateway "$1" |
    yq '(.publish.enabled | tostring) + " https://" + .publish.hostname' -)"
}
expect "the key opens the route on the host the API issues keys for" "$(from_slot true)" \
  "$name=https://models.t01.example.org true https://models.t01.example.org"
expect "without the key neither is there" "$(from_slot false)" "$name= false https://models.t01.example.org"

# 5
expect "the literal manifest: no address" "$(value templates/api-deployment-kustomize.yaml)" "$name="

# 6
expect "the API reads it" "$(grep -c -F "os.Getenv(\"$name\")" "$root/products/catalyst/bootstrap/api/internal/provisioner/provisioner.go")" 1

# 7
expect "the key may be set" "$(grep -c -x MODEL_PLANE_OFFER "$root/docs/contracts/c5-kit-keys-settable.txt")" 1

exit "$fail"
