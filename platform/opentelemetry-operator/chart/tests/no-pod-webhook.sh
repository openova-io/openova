#!/usr/bin/env bash
# No mutating webhook for Pods may be rendered by bp-opentelemetry-operator.
#
# Why: a mutating webhook hands the whole object back as its own types know it.
# The operator's compiled Pod type is older than the cluster's, so its Pod hook
# took every field it does not know out of every new Pod. The projected volume
# source `podCertificate` came back empty, no certificate was requested, and
# programs far from this chart ended in a crash loop. The hook ignores failures
# and logs nothing, so nothing here would show it. No Pod of the platform uses
# the injection the hook serves.
#
# The hooks of the operator's own two kinds stay, with their certificate and
# Service: without them no Instrumentation could be written.
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>`.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }
render() { helm template opentelemetry-operator "$CHART_DIR" --namespace opentelemetry "$@"; }

render > "$TMP/default.yaml"

echo "[no-pod-webhook] Case 1: no mutating webhook covers Pods"
# pod_hooks <render>: the names of the mutating hooks whose rules match core Pods, a wildcard included.
pod_hooks() {
  yq -o=json -I=0 'select(.kind == "MutatingWebhookConfiguration")' "$1" | jq -r '.webhooks[]
    | select(any(.rules[]; any(.apiGroups[]; . == "" or . == "*")
        and any(.resources[]; . == "pods" or . == "pods/*" or . == "*" or . == "*/*")))
    | .name'
}
found="$(pod_hooks "$TMP/default.yaml")"
[ -z "$found" ] || fail "a mutating webhook for Pods is rendered again: $found. It removes Pod fields the operator does not know, for example the volume source podCertificate"

echo "[no-pod-webhook] Case 2: the check sees the upstream chart's own Pod hook"
render --set opentelemetry-operator.admissionWebhooks.create=true > "$TMP/upstream.yaml"
[ "$(pod_hooks "$TMP/upstream.yaml")" = "mpod.kb.io" ] || fail "case 1 does not find the Pod hook when the upstream chart renders it"

echo "[no-pod-webhook] Case 3: the other hooks are the upstream chart's, unchanged"
# hooks <render> <configuration kind>: its hooks but the Pod one, one sorted JSON line each.
hooks() {
  yq -N -o=json -I=0 "select(.kind == \"$2\") | .webhooks[] | select(.name != \"mpod.kb.io\") | sort_keys(..)" "$1" | sort -u
}
for want in MutatingWebhookConfiguration:2 ValidatingWebhookConfiguration:4; do
  kind="${want%%:*}"
  hooks "$TMP/default.yaml" "$kind" > "$TMP/ours"
  hooks "$TMP/upstream.yaml" "$kind" > "$TMP/theirs"
  [ "$(wc -l < "$TMP/ours")" -eq "${want##*:}" ] || fail "$kind has $(wc -l < "$TMP/ours") hooks, expected ${want##*:}"
  diff -u "$TMP/theirs" "$TMP/ours" || fail "the hooks of $kind differ from the upstream chart's"
done

echo "[no-pod-webhook] Case 4: the hooks reach the operator with a certificate"
service="$(yq -N 'select(.kind == "MutatingWebhookConfiguration") | .webhooks[0].clientConfig.service.name' "$TMP/default.yaml")"
[ -n "$(yq -N "select(.kind == \"Service\" and .metadata.name == \"$service\") | .metadata.name" "$TMP/default.yaml")" ] || fail "no Service $service is rendered"
secret="$(yq -N 'select(.kind == "Certificate") | .spec.secretName' "$TMP/default.yaml")"
mounted="$(yq -N 'select(.kind == "Deployment") | .spec.template.spec.volumes[] | select(has("secret")) | .secret.secretName' "$TMP/default.yaml")"
[ -n "$secret" ] && [ "$secret" = "$mounted" ] || fail "the certificate goes to Secret '$secret', the operator mounts '$mounted'"
certificate="opentelemetry/$(yq -N 'select(.kind == "Certificate") | .metadata.name' "$TMP/default.yaml")"
for kind in MutatingWebhookConfiguration ValidatingWebhookConfiguration; do
  from="$(yq -N "select(.kind == \"$kind\") | .metadata.annotations[\"cert-manager.io/inject-ca-from\"]" "$TMP/default.yaml")"
  [ "$from" = "$certificate" ] || fail "$kind takes its CA from '$from', not from '$certificate'"
done

echo "no-pod-webhook: all cases passed"
