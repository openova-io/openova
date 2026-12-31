#!/usr/bin/env bash
# bp-keycloak: the first sign-in through a company's own sign-in service.
#
# Every sign-in service of the realm `sovereign` other than the mail one names
# the flow "first broker login known account". It must find an existing
# account, ask the person and take a proof of that account. It must never make
# an account and never join one without the proof (ADR-0069).
#
# The realm itself must not name a flow for the first sign-in: the import makes
# the realm before its flows, and Keycloak refuses a realm that names a flow it
# does not hold.
#
# Usage: bash tests/realm-first-sign-in-known-account.sh [CHART_DIR]
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
helm="${HELM_BIN:-helm}"

"$helm" dependency build "$CHART_DIR" >/dev/null 2>&1 || true

realm=$("$helm" template smoke "$CHART_DIR" --set sovereignFQDN=smoke.example.test | python3 -c '
import sys, yaml
for d in yaml.safe_load_all(sys.stdin):
    if d and d.get("kind") == "ConfigMap" and "sovereign-realm-config" in d["metadata"]["name"]:
        print(d["data"]["sovereign-realm.json"])
')
[ -n "$realm" ] || { echo "FAIL: no sovereign-realm.json in the render" >&2; exit 1; }

fail=0
check() { # <what> <jq filter> <wanted>
  local got
  got=$(jq -c "$2" <<<"$realm")
  if [ "$got" = "$3" ]; then
    echo "PASS: $1"
  else
    echo "FAIL: $1: got $got, want $3" >&2
    fail=1
  fi
}

steps='[.authenticationFlows[] | select(.alias == $f) | .authenticationExecutions | sort_by(.priority)[] | [.authenticator // .flowAlias, .requirement]]'
check "the flow finds an account, asks the person, takes a proof" \
  "\"first broker login known account\" as \$f | $steps" \
  '[["idp-detect-existing-broker-user","REQUIRED"],["idp-confirm-link","REQUIRED"],["known account proof","REQUIRED"]]'
check "the proof is the mail or the account's own sign-in" \
  "\"known account proof\" as \$f | $steps" \
  '[["idp-email-verification","ALTERNATIVE"],["idp-username-password-form","ALTERNATIVE"]]'
check "the realm names no flow for the first sign-in" 'has("firstBrokerLoginFlow")' false
check "only the mail sign-in has another flow" \
  '[.identityProviders[] | select(.firstBrokerLoginFlowAlias != "first broker login known account") | .alias]' \
  '["catalyst-pin"]'

exit "$fail"
