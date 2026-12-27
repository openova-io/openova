#!/usr/bin/env bash
# bp-catalyst-platform: the notification service reaches the Valkey that records
# which events have given their mail.
#
# The service sends nothing while that record cannot be written, so a
# notification Deployment without the address, or without the password when
# Valkey wants one, sends no mail at all. The auth Deployment reads the same
# Valkey: both must render the same entries.
#
# Usage: bash tests/notification-event-ledger.sh [CHART_DIR]

set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
helm dependency build --skip-refresh "$CHART_DIR" > /dev/null
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

entries() { # $1=service $2=auth enabled -> the VALKEY_* entries of its container
  helm template smoke "$CHART_DIR" \
    --set global.sovereignFQDN=sovereign.example \
    --set ingress.marketplace.enabled=true \
    --set ingress.hosts.marketplace.host=marketplace.sovereign.example \
    --set "orgServices.valkey.auth.enabled=$2" \
    --show-only "templates/org-services/$1.yaml" > "$TMP/$1.yaml"
  yq -o=json -I=0 'select(.kind == "Deployment") | .spec.template.spec.containers[0].env[] | select(.name == "VALKEY_*")' "$TMP/$1.yaml"
}

for enabled in true false; do
  entries auth "$enabled" > "$TMP/auth.env"
  entries notification "$enabled" > "$TMP/notification.env"
  want=1
  if [ "$enabled" = true ]; then want=2; fi
  got="$(wc -l < "$TMP/notification.env")"
  if [ "$got" -ne "$want" ] || ! diff "$TMP/auth.env" "$TMP/notification.env"; then
    echo "FAIL: valkey auth $enabled: notification renders $got of $want VALKEY entries, or not those of auth" >&2
    exit 1
  fi
  echo "PASS: valkey auth $enabled: notification reads Valkey as auth does ($want entries)"
done
