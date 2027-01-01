#!/usr/bin/env bash
# The installation's register entries and keys reach the workspace as files:
#   1. by default neither is there
#   2. an entry is a file of a ConfigMap, and a key a file of the Secrets Store driver, with
#      no Secret object and no value in the render
set -euo pipefail
chart_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
fail() { echo "[register-and-keys] FAIL: $*" >&2; exit 1; }
render() { helm template agenity "$chart_dir" -n acme --set global.openbaoListenerStage=both-clients-plain "$@"; }

echo "[register-and-keys] Case 1: nothing by default"
out="$(render)"
grep -qE "SecretProviderClass|/etc/agenity" <<<"$out" && fail "the default render has a register or keys"

echo "[register-and-keys] Case 2: one entry and one key"
out="$(render --set-json 'register={"voice":{"kind":"provider","id":"voice"}}' --set-json 'keys=["speech"]')"
one() { yq -N "select(.kind == \"$1\") | $2" <<<"$out"; }
[ "$(one ConfigMap 'select(.metadata.name == "agenity-bp-agenity-register") | .data["voice.yaml"]' | yq -o json -I 0)" = '{"id":"voice","kind":"provider"}' ] || fail "the entry is another one: $(one ConfigMap .data)"
objects="$(one SecretProviderClass '.spec.parameters.objects')"
[ "$(yq '.[0].secretPath' <<<"$objects")" = mounted/data/acme/shared/user-speech/e1 ] || fail "the key comes from $objects"
[ "$(one SecretProviderClass '.spec.secretObjects')" = null ] || fail "a Secret object is made of the key"
main='.spec.template.spec.containers[] | select(.name == "chepherd")'
[ "$(one StatefulSet "$main | .volumeMounts[] | select(.name == \"keys\") | .mountPath + \" \" + .readOnly")" = "/etc/agenity/keys true" ] || fail "the keys are not mounted"
[ "$(one StatefulSet "$main | .volumeMounts[] | select(.name == \"register\") | .mountPath")" = /etc/agenity/register ] || fail "the register is not mounted"
[ "$(one StatefulSet '.spec.template.spec.volumes[] | select(.name == "keys") | .csi.volumeAttributes.secretProviderClass')" = "$(one SecretProviderClass .metadata.name)" ] || fail "the volume names another class"
echo "[register-and-keys] PASS"
