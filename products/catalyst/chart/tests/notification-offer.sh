#!/usr/bin/env bash
# bp-catalyst-platform: the offer of the notification service (ADR-0044) to the
# Sovereigns this one creates, as catalyst-api reads it.
#   1. no offer: both variables are there and empty;
#   2. an offer without publicURL: https://notification.<global.sovereignFQDN>;
#   3. an offer with publicURL: that address;
#   4. an address that no child could call fails the render, by name;
#   5. the records document has the name that the mail server's chart gives it
#      under the release name of its kit slot.
#   6. no parent's offer: the own service's address, no caller token;
#   7. with the address of the parent's service (ADR-0045): that address, the
#      token file, its mount and a token for the audience
#      <address>/callers/<deployment id> that lives 600 seconds;
#   8. in the MAIL_MODE parent or relay, or with an own offer, the parent's
#      address changes nothing;
#   9. a missing deployment id or a wrong address fails the render, by name;
#  10. the token is the one the parent accepts: its account is the subject the
#      parent registers for a child's API (notifycallers.APISubject), its
#      audience has the path the parent's service asks for (callersPath of
#      internal/caller, whose own tests hold what it refuses), it is read where
#      it is mounted, and it lives the shortest time a kubelet gives;
#  11. kit slot 13, filled as Flux fills it, gives the API the parent's address
#      and its token, and without an address the own service's address;
#  12. the literal manifest beside the template names both, empty: no caller.
# Usage: bash tests/notification-offer.sh [CHART_DIR]
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
helm dependency build --skip-refresh "$CHART_DIR" > /dev/null
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
cd "$CHART_DIR"
fail=0

render() { helm template smoke . --show-only templates/api-deployment.yaml --set global.sovereignFQDN=t01.example.org "$@"; }
value() { # FILE NAME: "<name>=<value>" of the env entry, so an absent entry is no pass
  yq "select(.kind == \"Deployment\" and .metadata.name == \"catalyst-api\") | .spec.template.spec.containers[] | select(.name == \"catalyst-api\") | .env[] | select(.name == \"$2\") | .name + \"=\" + .value" "$1"
}
expect() { # label got want
  if [ "$2" = "$3" ]; then echo "  PASS $1"; else echo "FAIL: $1: '$2', want '$3'" >&2; fail=1; fi
}
offer=(--set catalystApi.notification.offerDomain=notify.example.org)
url=catalystApi.notification.publicURL

render > "$TMP/none.yaml"
expect "no offer: no address" "$(value "$TMP/none.yaml" CATALYST_NOTIFICATION_PUBLIC_URL)" "CATALYST_NOTIFICATION_PUBLIC_URL="
expect "no offer: no domain" "$(value "$TMP/none.yaml" NOTIFY_OFFER_DOMAIN)" "NOTIFY_OFFER_DOMAIN="
render "${offer[@]}" > "$TMP/own.yaml"
expect "the Sovereign's own name" "$(value "$TMP/own.yaml" CATALYST_NOTIFICATION_PUBLIC_URL)" "CATALYST_NOTIFICATION_PUBLIC_URL=https://notification.t01.example.org"
expect "the offered domain" "$(value "$TMP/own.yaml" NOTIFY_OFFER_DOMAIN)" "NOTIFY_OFFER_DOMAIN=notify.example.org"
render "${offer[@]}" --set "$url=https://notices.example.org" > "$TMP/set.yaml"
expect "the given address" "$(value "$TMP/set.yaml" CATALYST_NOTIFICATION_PUBLIC_URL)" "CATALYST_NOTIFICATION_PUBLIC_URL=https://notices.example.org"

root="$(cd "$CHART_DIR/../../.." && pwd)"
slot="$root/clusters/_template/bootstrap-kit/95-bp-stalwart-sovereign.yaml"
release="$(yq 'select(.kind == "HelmRelease") | .spec.releaseName' "$slot")"
grep -q -F 'printf "%s-dns-records-required" (include "bp-stalwart-sovereign.fullname" .)' "$root/platform/stalwart-sovereign/chart/templates/_helpers.tpl" ||
  { echo "FAIL: the mail server's chart names its records document otherwise" >&2; fail=1; }
expect "the records document" "$(value "$TMP/own.yaml" NOTIFY_RECORDS_CONFIGMAP)" "NOTIFY_RECORDS_CONFIGMAP=$release-dns-records-required"

for bad in http://notices.example.org https://notices.example.org/ https://notices.example.org:8443 https://notices.example.org/v1 notices.example.org; do
  if render "${offer[@]}" --set "$url=$bad" > /dev/null 2> "$TMP/err"; then echo "FAIL: $bad renders" >&2; fail=1
  elif grep -q -F "$url" "$TMP/err"; then echo "  PASS $bad is refused"
  else echo "FAIL: $bad: refused for another reason" >&2; tail -n 2 "$TMP/err" >&2; fail=1; fi
done

parent_url=https://notices.example.org
parent=(--set "catalystApi.notification.parentURL=$parent_url" --set global.sovereignSelfDeploymentId=d1)

# 6
render --set global.sovereignSelfDeploymentId=d1 > "$TMP/unset.yaml"
expect "without a parent's offer" "$(value "$TMP/unset.yaml" CATALYST_NOTIFICATION_URL)" "CATALYST_NOTIFICATION_URL=http://notification.notification.svc.cluster.local:8080"
if grep -qE 'name: (CATALYST_NOTIFICATION_TOKEN_FILE|parent-notification)' "$TMP/unset.yaml"; then
  echo "FAIL without a parent's offer: the API has the token of a caller"
  fail=1
fi

# 7
render "${parent[@]}" > "$TMP/child.yaml"
expect "with a parent's offer" "$(value "$TMP/child.yaml" CATALYST_NOTIFICATION_URL)" "CATALYST_NOTIFICATION_URL=$parent_url"
expect "with a parent's offer" "$(value "$TMP/child.yaml" CATALYST_NOTIFICATION_TOKEN_FILE)" "CATALYST_NOTIFICATION_TOKEN_FILE=/var/run/secrets/openova.io/parent-notification/token"
expect "the token's mount" "$(grep -A2 -F -- '- name: parent-notification-token' "$TMP/child.yaml" | grep -c -F 'mountPath: /var/run/secrets/openova.io/parent-notification')" 1
expect "the token's volume" "$(grep -A7 -F -- '- name: parent-notification-token' "$TMP/child.yaml" | grep -E 'audience:|expirationSeconds:|path:' | tr -d ' ' | tr '\n' ' ')" "audience:\"$parent_url/callers/d1\" expirationSeconds:600 path:token "

# 8
same() {
  local label="$1"; shift
  render --set global.sovereignSelfDeploymentId=d1 "$@" > "$TMP/base.yaml"
  render "${parent[@]}" "$@" > "$TMP/with.yaml"
  if ! cmp -s "$TMP/base.yaml" "$TMP/with.yaml"; then
    echo "FAIL $label: the parent's offer changes the API"
    fail=1
  fi
}
same "mode parent" --set catalystApi.notification.mailMode=parent
same "mode relay" --set catalystApi.notification.mailMode=relay
same "a Sovereign that offers a service itself" "${offer[@]}"

# 9
if out="$(render --set "catalystApi.notification.parentURL=$parent_url" 2>&1)" || [[ "$out" != *sovereignSelfDeploymentId* ]]; then
  echo "FAIL a parent's offer without a deployment id is not refused by name"
  fail=1
fi
for bad in http://notices.example.org https://notices.example.org/ https://notices.example.org/v1 https://notices.example.org:8443 https://notices https://Notices.example.org; do
  if out="$(render --set global.sovereignSelfDeploymentId=d1 --set "catalystApi.notification.parentURL=$bad" 2>&1)" || [[ "$out" != *catalystApi.notification.parentURL* ]]; then
    echo "FAIL the parent's address $bad is not refused by name"
    fail=1
  fi
done

# 10. The wanted values are read from the parent's code, never written here.
constant() { sed -n "s/^[[:space:]]*$2[[:space:]]*= \"\([^\"]*\)\"\$/\1/p" "$1"; } # FILE NAME
callers_path="$(constant "$root/core/services/notification/internal/caller/tokens.go" callersPath)"
api_subject="$(constant "$root/products/catalyst/bootstrap/api/internal/notifycallers/notifycallers.go" APISubject)"
if [ -z "$callers_path" ] || [ -z "$api_subject" ]; then
  echo "FAIL: the parent's callersPath or APISubject cannot be read from its code" >&2
  fail=1
fi
slot13="$root/clusters/_template/bootstrap-kit/13-bp-catalyst-platform.yaml"
namespace="$(yq 'select(.kind == "HelmRelease" and .metadata.name == "bp-catalyst-platform") | .spec.targetNamespace' "$slot13")"
pod() { # FILE EXPRESSION, below the pod template of catalyst-api
  yq "select(.kind == \"Deployment\" and .metadata.name == \"catalyst-api\") | .spec.template.spec | $2" "$1"
}
projected='.volumes[] | select(.name == "parent-notification-token") | .projected.sources[] | .serviceAccountToken'
expect "the token's account is the one the parent registers" "system:serviceaccount:$namespace:$(pod "$TMP/child.yaml" .serviceAccountName)" "$api_subject"
expect "the token's audience is the one the parent accepts" "$(pod "$TMP/child.yaml" "$projected | .audience")" "$parent_url${callers_path}d1"
expect "the token's lifetime" "$(pod "$TMP/child.yaml" "$projected | .expirationSeconds")" 600
mount="$(pod "$TMP/child.yaml" '.containers[] | select(.name == "catalyst-api") | .volumeMounts[] | select(.name == "parent-notification-token") | .mountPath')"
expect "the token is read where it is mounted" "$(value "$TMP/child.yaml" CATALYST_NOTIFICATION_TOKEN_FILE)" "CATALYST_NOTIFICATION_TOKEN_FILE=$mount/$(pod "$TMP/child.yaml" "$projected | .path")"

# 11
from_slot() { # ADDRESS OUT: the chart with what kit slot 13 says of the id and the notification service
  sed -e "s|\${ORIGIN_PARENT_NOTIFY_URL:=}|$1|g" -e 's|${SOVEREIGN_DEPLOYMENT_ID:-}|d1|g' \
    -e 's/${[A-Z0-9_]*:[=-]\([^{}]*\)}/\1/g' -e 's/${[A-Z0-9_]*:[=-]\([^{}]*\)}/\1/g' "$slot13" > "$TMP/slot.yaml"
  yq 'select(.kind == "HelmRelease" and .metadata.name == "bp-catalyst-platform") | .spec.values |
    {"global": {"sovereignSelfDeploymentId": .global.sovereignSelfDeploymentId}, "catalystApi": {"notification": .catalystApi.notification}}' \
    "$TMP/slot.yaml" > "$TMP/slot-values.yaml"
  render -f "$TMP/slot-values.yaml" > "$2"
}
from_slot "$parent_url" "$TMP/slot-parent.yaml"
expect "slot 13 hands on the parent's address" "$(value "$TMP/slot-parent.yaml" CATALYST_NOTIFICATION_URL)" "CATALYST_NOTIFICATION_URL=$parent_url"
expect "slot 13 hands on the id of the audience" "$(pod "$TMP/slot-parent.yaml" "$projected | .audience")" "$parent_url${callers_path}d1"
from_slot "" "$TMP/slot-none.yaml"
expect "slot 13 without a parent's address" "$(value "$TMP/slot-none.yaml" CATALYST_NOTIFICATION_URL)" "CATALYST_NOTIFICATION_URL=http://notification.notification.svc.cluster.local:8080"
expect "slot 13 without a parent's address: no token" "$(pod "$TMP/slot-none.yaml" "$projected | .audience")" ""

# 12
literal=templates/api-deployment-kustomize.yaml
expect "the literal manifest: no address" "$(value "$literal" CATALYST_NOTIFICATION_URL)" "CATALYST_NOTIFICATION_URL="
expect "the literal manifest: no caller token" "$(value "$literal" CATALYST_NOTIFICATION_TOKEN_FILE)" "CATALYST_NOTIFICATION_TOKEN_FILE="

exit "$fail"
