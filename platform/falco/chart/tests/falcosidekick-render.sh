#!/usr/bin/env bash
# The chart's falcosidekick and the sensor fit together (CMP-101, SEC-664):
#   1. the sensor keeps its settings and posts JSON to the Service that is rendered;
#   2. falcosidekick publishes the one subject of contract C3 on the platform's bus;
#   3. its password reaches it as a mounted file: no Secret, and no value in the Pod.
set -euo pipefail
cd "$(dirname "$0")/.."
fail() { echo "FAIL: $*" >&2; exit 1; }
out=$(helm template falco . --namespace falco)
sensor=$(yq 'select(.kind == "ConfigMap" and .metadata.name == "falco") | .data["falco.yaml"]' <<< "$out")
sidekick=$(yq 'select(.kind == "Deployment" and .metadata.name == "falco-falcosidekick")' <<< "$out")

is() { [ "$2" = "$3" ] || fail "$1: '$2', want '$3'"; }
is "the sensor's lowest priority" "$(yq '.priority' <<< "$sensor")" notice
is "the sensor's rule files" "$(yq '.rules_files | length' <<< "$sensor")" 4
is "the sensor's JSON output" "$(yq '.json_output' <<< "$sensor")" true
is "the sensor's HTTP output" "$(yq '.http_output.enabled' <<< "$sensor")" true
url=$(yq '.http_output.url' <<< "$sensor")
name=$(yq 'select(.kind == "Service" and .metadata.name == "falco-falcosidekick") | "http://" + .metadata.name + ":" + (.spec.ports[0].port | tostring)' <<< "$out")
is "the address the sensor posts to" "$url" "$name"

is "the subject" "$(yq '.spec.template.spec.containers[0].env[] | select(.name == "NATS_SUBJECTTEMPLATE") | .value' <<< "$sidekick")" catalyst.security.runtime_detected.v1
grep -q "nats://falcosidekick:\$NATS_PASSWORD@nats-jetstream.nats-system.svc" <<< "$sidekick" || fail "falcosidekick does not sign in as its account"
class=$(yq '.spec.template.spec.volumes[] | select(.name == "bus-password") | .csi.volumeAttributes.secretProviderClass' <<< "$sidekick")
is "the class of the mounted password" "$(yq 'select(.kind == "SecretProviderClass") | .metadata.name' <<< "$out")" "$class"
is "Secrets of the release" "$(yq 'select(.kind == "Secret") | .metadata.name' <<< "$out")" ""
echo "PASS: falcosidekick publishes with its own account, and the sensor posts to it"
