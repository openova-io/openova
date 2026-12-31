#!/usr/bin/env bash
# bp-catalyst-platform: the notification service reaches the Valkey that records
# which events have given their mail.
#
# The service sends nothing while that record cannot be written, so a
# notification Deployment without the address, or without the password when
# Valkey wants one, sends no mail at all. The auth Deployment reads the same
# Valkey: notification renders the address auth renders, and when Valkey wants
# a password it mounts, as a file, the Secret key that auth reads.
#
# Usage: bash tests/notification-event-ledger.sh [CHART_DIR]

set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
helm dependency build --skip-refresh "$CHART_DIR" > /dev/null
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

render() { # $1=service $2=auth enabled -> its Deployment as JSON in $TMP/$1.json
  helm template smoke "$CHART_DIR" \
    --set global.sovereignFQDN=sovereign.example \
    --set ingress.marketplace.enabled=true \
    --set ingress.hosts.marketplace.host=marketplace.sovereign.example \
    --set "orgServices.valkey.auth.enabled=$2" \
    --show-only "templates/org-services/$1.yaml" > "$TMP/$1.yaml"
  yq -o=json -I=0 'select(.kind == "Deployment")' "$TMP/$1.yaml" > "$TMP/$1.json"
}

fail() { echo "FAIL: valkey auth $1: $2" >&2; exit 1; }

for enabled in true false; do
  render auth "$enabled"
  render notification "$enabled"
  addr_auth="$(jq -c '.spec.template.spec.containers[0].env[] | select(.name == "VALKEY_ADDR")' "$TMP/auth.json")"
  addr_notification="$(jq -c '.spec.template.spec.containers[0].env[] | select(.name == "VALKEY_ADDR")' "$TMP/notification.json")"
  if [ -z "$addr_notification" ] || [ "$addr_auth" != "$addr_notification" ]; then
    fail "$enabled" "notification renders VALKEY_ADDR '$addr_notification', auth '$addr_auth'"
  fi
  # The Secret and key auth reads the password from; nothing when auth is off.
  want="$(jq -c '[.spec.template.spec.containers[0].env[] | select(.name == "VALKEY_PASSWORD")
    | .valueFrom.secretKeyRef | {secretName: .name, key}]' "$TMP/auth.json")"
  # The Secret and key behind the file notification is told to read.
  got="$(jq -c '
    .spec.template.spec as $s
    | [$s.containers[0].env[] | select(.name == "VALKEY_PASSWORD_FILE") | .value as $file
       | ($file | split("/") | last) as $path
       | $s.containers[0].volumeMounts[]? | select($file == .mountPath + "/" + $path) | .name as $vol
       | $s.volumes[]? | select(.name == $vol) | .secret as $sec
       | $sec.items[]? | select(.path == $path) | {secretName: $sec.secretName, key}]' "$TMP/notification.json")"
  if [ "$enabled" = true ] && [ "$want" = "[]" ]; then
    fail "$enabled" "auth reads no VALKEY_PASSWORD: this test no longer knows which Secret to expect"
  fi
  if [ "$got" != "$want" ]; then
    fail "$enabled" "notification reads the password from $got, auth from $want"
  fi
  if jq -e '.spec.template.spec.containers[0].env[] | select(.name == "VALKEY_PASSWORD")' "$TMP/notification.json" > /dev/null; then
    fail "$enabled" "notification renders the password as an environment value, not as a mounted file"
  fi
  echo "PASS: valkey auth $enabled: notification reads Valkey as auth does (password $got)"
done
