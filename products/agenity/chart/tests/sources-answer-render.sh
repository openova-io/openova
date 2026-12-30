#!/usr/bin/env bash
# The check of the installation's own models (helm test):
#   1. it is not there by default, nor for an entry without a key or without models, such as a voice
#   2. it is one Pod with the entries and keys of the workspace, outside its Service and policies, and
#      reaches the addresses of these sources alone
set -euo pipefail
chart_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
fail() { echo "[sources-answer] FAIL: $*" >&2; exit 1; }
render() { helm template agenity "$chart_dir" -n acme --set global.openbaoListenerStage=both-clients-plain --api-versions cilium.io/v2 "$@"; }
name=agenity-bp-agenity-sources-answer

echo "[sources-answer] Case 1: nothing by default, and nothing for a voice"
voice='register={"voice":{"kind":"provider","id":"voice","key_file":"/etc/agenity/keys/speech","offers":{"openai-audio":"https://voice.example.org/v1"}}}'
grep -q sources-answer <<<"$(render)" && fail "the default render has it"
grep -q sources-answer <<<"$(render --set-json "$voice" --set-json 'keys=["speech"]')" && fail "a voice has it"

echo "[sources-answer] Case 2: a source with a key and two models"
house='register={"house":{"kind":"provider","id":"house","key_file":"/etc/agenity/keys/house","offers":{"openai-chat":"https://models.example.org/v1"},"models":[{"id":"big"},{"id":"small"}]}}'
out="$(render --set-json "$house" --set-json 'keys=["house"]')"
one() { yq -N "select(.kind == \"$1\" and .metadata.name == \"$name\") | $2" <<<"$out"; }
[ "$(one Pod '.metadata.annotations["helm.sh/hook"]')" = test ] || fail "the Pod is no test of helm"
[ "$(one Pod '.spec.containers[0].env[] | select(.name == "TRY_MODELS") | .value')" = "house/big house/small" ] || fail "it tries other models"
[ "$(one CiliumNetworkPolicy '.spec.egress[0].toFQDNs[].matchName')" = models.example.org ] || fail "it reaches other hosts"
[ "$(one Pod '.metadata.labels["app.kubernetes.io/name"]')" = "$(one CiliumNetworkPolicy '.spec.endpointSelector.matchLabels["app.kubernetes.io/name"]')" ] || fail "its policy is for another Pod"
service="$(yq -N 'select(.kind == "Service" and .metadata.name == "agenity-bp-agenity") | .spec.selector["app.kubernetes.io/name"]' <<<"$out")"
[ -n "$service" ] && [ "$(one Pod '.metadata.labels["app.kubernetes.io/name"]')" != "$service" ] || fail "the workspace's Service would send people to it"
[ "$(one Pod '.spec.automountServiceAccountToken')" = false ] || fail "it has a token for the Kubernetes API"
[ "$(one ConfigMap '.data["sources-answer.py"]')" = "$(cat "$chart_dir/files/sources-answer.py")" ] || fail "the script is another one"
echo "[sources-answer] PASS"
