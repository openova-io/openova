#!/usr/bin/env bash
# What the chart renders, and what it refuses. Needs helm and yq (v4).
# CI calls this as: bash render.sh <chart folder>
set -euo pipefail
CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
FAILED=0

# check <what it proves> <expected> <found>
check() {
  if [ "$2" = "$3" ]; then echo "PASS $1"; else
    echo "FAIL $1: expected '$2', found '$3'"
    FAILED=1
  fi
}

# query <file> <yq expression>: the matches, on one line
query() { yq ea "[$2] | join(\" \")" "$1"; }

# kinds <file>: the kinds, in the order of the alphabet
kinds() { yq ea '[.kind] | sort | join(" ")' "$1"; }

# env_of <file> <name>: one environment value of the backend
env_of() { query "$1" "select(.kind == \"Deployment\") | .spec.template.spec.containers[0].env[] | select(.name == \"$2\") | .value"; }

# objects <file>: every object under its kind and name, as JSON with sorted keys, without what a release
# changes: image and version
objects() {
  yq ea -o json '[.] | map({"key": .kind + "/" + .metadata.name, "value": .}) | from_entries | del(.[].kind)
    | del(.[].metadata.labels."app.kubernetes.io/version", .[].spec.template.metadata.labels."app.kubernetes.io/version")
    | del(.[].spec.containers[].image, .[].spec.template.spec.containers[].image) | sort_keys(..)' "$1"
}

# refused <what it proves> <text of the refusal> <helm option...>
refused() {
  local name="$1" text="$2"
  shift 2
  if helm template arsvp "$CHART_DIR" "$@" > "$TMP/refused.yaml" 2> "$TMP/refused.txt"; then
    check "$name" "refused" "rendered"
  else
    check "$name" "1" "$(grep -c -- "$text" "$TMP/refused.txt")"
  fi
}

helm template arsvp "$CHART_DIR" > "$TMP/default.yaml"
check "at the defaults: it runs, without a route, a sign-in client or a key" \
  "Deployment Job NetworkPolicy Service ServiceAccount" "$(kinds "$TMP/default.yaml")"
check "at the defaults: no issuer, so the backend refuses every page" "" "$(env_of "$TMP/default.yaml" ISSUER)"
check "at the defaults: no volume that a Pod would wait for" "0" "$(grep -c 'volumes:' "$TMP/default.yaml" || true)"

# The application controller writes openova.identity; it is the only way an install from the catalog gets a realm.
PLATFORM=openova.identity.realm=other,openova.identity.issuerURL=https://auth.example.org/realms/other
realm_of() { query "$1" 'select(.kind == "ConfigMap") | .data.realm'; }
helm template arsvp "$CHART_DIR" --set "$PLATFORM" > "$TMP/other.yaml"
check "the realm that the platform names is the readers' realm: issuer, signing keys and sign-in client" \
  "https://auth.example.org/realms/other http://keycloak.keycloak.svc.cluster.local/realms/other/protocol/openid-connect/certs other" \
  "$(env_of "$TMP/other.yaml" ISSUER) $(env_of "$TMP/other.yaml" JWKS_URL) $(realm_of "$TMP/other.yaml")"
helm template arsvp "$CHART_DIR" --set "$PLATFORM" --set identity.issuerURL=https://auth.example.org/realms/acme > "$TMP/own.yaml"
check "an issuer in the chart's own values wins" "https://auth.example.org/realms/acme acme" \
  "$(env_of "$TMP/own.yaml" ISSUER) $(realm_of "$TMP/own.yaml")"
refused "the realm master, also from the platform" 'administers Keycloak' --set openova.identity.issuerURL=https://auth.example.org/realms/master

helm template arsvp "$CHART_DIR" -f "$CHART_DIR/ci/render-values.yaml" > "$TMP/full.yaml"
objects "$TMP/full.yaml" > "$TMP/found.json"
yq -p json -o json 'sort_keys(..)' "$CHART_DIR/tests/expected.json" > "$TMP/expected.json"
if diff -u "$TMP/expected.json" "$TMP/found.json"; then echo "PASS in an Organization: every object is the one of expected.json"; else
  echo "FAIL in an Organization: the objects differ from expected.json, see above; change that file only for a wanted change"
  FAILED=1
fi
check "the function test has the backend's settings" \
  "$(yq ea 'select(.kind == "Deployment") | .spec.template.spec.containers[0].env' "$TMP/full.yaml")" \
  "$(yq ea 'select(.kind == "Job") | .spec.template.spec.containers[0].env' "$TMP/full.yaml")"
check "no environment value comes from a Secret" "0" "$(grep -c 'valueFrom\|secretKeyRef\|envFrom' "$TMP/full.yaml" || true)"
yq ea 'select(.kind == "ConfigMap") | .data."client.json"' "$TMP/full.yaml" > "$TMP/client.json"
check "the sign-in client goes to the realm of the Organization" "acme default-arsvp" \
  "$(query "$TMP/full.yaml" 'select(.kind == "ConfigMap") | (.data.realm, .metadata.labels."sso.openova.io/app-registration")')"
check "the client, the audience of its tokens and the backend's setting are one id" "default-arsvp default-arsvp default-arsvp" \
  "$(yq -p json '[.clientId, .protocolMappers[0].config."included.client.audience"] | join(" ")' "$TMP/client.json") $(env_of "$TMP/full.yaml" CLIENT_ID)"
check "the client is public with PKCE and has no groups or roles" "true S256 false basic email offline_access" \
  "$(yq -p json '[.publicClient, .attributes."pkce.code.challenge.method", .fullScopeAllowed, .defaultClientScopes[], .optionalClientScopes[]] | join(" ")' "$TMP/client.json")"
check "one exact redirect address per extension, and a stated, empty list of web origins" \
  "https://lkbcgfglbiglkbjefmbfdgpkcaohcpkc.chromiumapp.org/ []" \
  "$(yq -p json '[.redirectUris[], (.webOrigins | @json)] | join(" ")' "$TMP/client.json")"

helm template arsvp "$CHART_DIR" -f "$CHART_DIR/ci/render-values.yaml" \
  --set global.imageRegistry=registry.example.org/proxy --set image.tag=1.2.3 > "$TMP/mirror.yaml"
check "own registry: every image comes from it" \
  "registry.example.org/proxy/openova-io/openova/arsvp-backend:1.2.3 registry.example.org/proxy/openova-io/openova/arsvp-backend:1.2.3" \
  "$(query "$TMP/mirror.yaml" '(select(.kind == "Deployment") | .spec.template.spec.containers[].image), (select(.kind == "Job") | .spec.template.spec.containers[].image)')"
helm template arsvp "$CHART_DIR" --set image.digest=sha256:0123 > "$TMP/digest.yaml"
IMAGE="ghcr.io/openova-io/openova/arsvp-backend:$(yq .appVersion "$CHART_DIR/Chart.yaml")@sha256:0123"
check "both Pods run the public image of this version, with the digest" "$IMAGE $IMAGE" \
  "$(query "$TMP/digest.yaml" '(select(.kind == "Deployment") | .spec.template.spec.containers[].image), (select(.kind == "Job") | .spec.template.spec.containers[].image)')"
check "every Pod names the pull secret" "ghcr-pull ghcr-pull" \
  "$(query "$TMP/mirror.yaml" '(select(.kind == "Deployment") | .spec.template.spec.imagePullSecrets[].name), (select(.kind == "Job") | .spec.template.spec.imagePullSecrets[].name)')"

# client_of <release>: the client id of an install with a long namespace, in the backend and in the label
client_of() {
  helm template "$1" "$CHART_DIR" --namespace org-01234567-89ab-cdef-0123-456789abcdef -f "$CHART_DIR/ci/render-values.yaml" > "$TMP/long.yaml"
  echo "$(env_of "$TMP/long.yaml" CLIENT_ID) $(query "$TMP/long.yaml" 'select(.kind == "ConfigMap") | .metadata.labels."sso.openova.io/app-registration"')"
}
read -r id_a label_a <<< "$(client_of arsvp-with-quite-a-long-name-of-its-own-a)"
read -r id_b label_b <<< "$(client_of arsvp-with-quite-a-long-name-of-its-own-b)"
check "a long client id is cut to a label, the same in both places" "63 $id_a 63 $id_b" "${#id_a} $label_a ${#id_b} $label_b"
check "two long names that differ only at the end keep two client ids" "different" "$([ "$id_a" = "$id_b" ] && echo same || echo different)"

helm template arsvp "$CHART_DIR" --set identity.issuerURL=https://auth.example.org/realms/sovereign > "$TMP/staff.yaml"
check "the platform's realm is taken; bp-sso-bridge decides who may register there" "sovereign default-arsvp default-arsvp" \
  "$(query "$TMP/staff.yaml" 'select(.kind == "ConfigMap") | (.data.realm, .metadata.labels."sso.openova.io/app-registration")') $(env_of "$TMP/staff.yaml" CLIENT_ID)"
refused "a client id that is no DNS label" 'is not a lower-case DNS label' --set identity.clientID=Acme.arsvp
refused "an issuer without https" 'the issuer "http://auth.example.org/realms/acme" is not' --set identity.issuerURL=http://auth.example.org/realms/acme
refused "an issuer that is no realm" 'the issuer "https://auth.example.org" is not' --set identity.issuerURL=https://auth.example.org
refused "the realm master" 'administers Keycloak' --set identity.issuerURL=https://auth.example.org/realms/master
helm template arsvp "$CHART_DIR" --set telemetry.endpoint= > "$TMP/quiet.yaml"
check "without a collector nothing is sent and no way there is open" "0" "$(grep -c 'OTEL_\|opentelemetry' "$TMP/quiet.yaml" || true)"
helm template arsvp "$CHART_DIR" --set telemetry.endpoint=http://otel.obs.svc.cluster.local:14317 > "$TMP/otel.yaml"
check "another collector: the setting and the network rule go there together" "http://otel.obs.svc.cluster.local:14317 obs 14317" \
  "$(env_of "$TMP/otel.yaml" OTEL_EXPORTER_OTLP_ENDPOINT) $(query "$TMP/otel.yaml" 'select(.kind == "NetworkPolicy") | .spec.egress[] | select(.ports[0].port == 14317) | (.to[0].namespaceSelector.matchLabels."kubernetes.io/metadata.name", .ports[0].port)')"
helm template arsvp "$CHART_DIR" --set modelKey.enabled=true,global.openbaoListenerStage=both-clients-plain > "$TMP/plain.yaml"
check "the secret store is dialled as its listener stage says" "http://openbao.openbao.svc.cluster.local:8200" \
  "$(query "$TMP/plain.yaml" 'select(.kind == "SecretProviderClass") | .spec.parameters.openbaoAddress')"
# classes <helm option...>: the name of the class, and the one that each Pod mounts
classes() { helm template arsvp "$CHART_DIR" --set modelKey.enabled=true "$@" > "$TMP/class.yaml"; query "$TMP/class.yaml" '(select(.kind == "SecretProviderClass") | .metadata.name), (select(.kind == "Deployment") | .spec.template.spec.volumes[].csi.volumeAttributes.secretProviderClass), (select(.kind == "Job") | .spec.template.spec.volumes[].csi.volumeAttributes.secretProviderClass)'; }
read -r class_a in_a test_a <<< "$(classes)"
read -r class_b in_b test_b <<< "$(classes --set modelKey.name=other)"
read -r class_c _ <<< "$(classes --set global.openbaoListenerStage=both-clients-plain)"
read -r class_d _ <<< "$(classes --set model.alias=other,limits.pagesPerDay=5,image.tag=1.2.3)"
read -r class_e _ <<< "$(classes --set openbao.role=other)"
check "both Pods mount the class of the release" "$class_a $class_a $class_b $class_b" "${in_a:-none} ${test_a:-none} ${in_b:-none} ${test_b:-none}"
check "another key, another address of the store and another role are each a class of their own" "4" "$(printf '%s\n' "$class_a" "$class_b" "$class_c" "$class_e" | sort -u | grep -c '^arsvp-model-key-[0-9a-f]\{8\}$')"
check "a change beside the key keeps the class" "$class_a" "$class_d"
stage_address() { helm template arsvp "$CHART_DIR" --set modelKey.enabled=true "$@" > "$TMP/stage.yaml"; query "$TMP/stage.yaml" 'select(.kind == "SecretProviderClass") | .spec.parameters.openbaoAddress'; }
check "the store is dialled over TLS at the last stage" "https://openbao.openbao.svc.cluster.local:8202" "$(stage_address --set global.openbaoListenerStage=both-clients-tls)"
check "an address of the store in the values wins" "https://store.example.org" "$(stage_address --set openbao.addr=https://store.example.org)"
check "no setting has the name of a secret (ISSUER: they were read)" "ISSUER" \
  "$(query "$TMP/full.yaml" 'select(.kind == "Deployment") | .spec.template.spec.containers[].env[] | select((.name == "ISSUER") or (.name | test("(?i)(PASSWORD|TOKEN|KEY|SECRET)"))) | .name')"

refused "a listener stage that the platform does not have" 'must be unset, tls' --set modelKey.enabled=true,global.openbaoListenerStage=other
COLLECTOR='telemetry.endpoint is not http://<service>.<namespace>.svc.cluster.local:<port>'
refused "a collector with a password in its address" "$COLLECTOR" --set telemetry.endpoint=http://user:word@otel.obs.svc.cluster.local:4317
check "and the password is not repeated" "0" "$(grep -c word "$TMP/refused.txt" || true)"
refused "a collector outside the cluster" "$COLLECTOR" --set telemetry.endpoint=http://otel.example.org:4317
refused "a collector at port 0" "$COLLECTOR" --set telemetry.endpoint=http://otel.obs.svc.cluster.local:0
refused "a collector at a port over 65535" "$COLLECTOR" --set telemetry.endpoint=http://otel.obs.svc.cluster.local:99999
refused "a collector at a port that reads as octal" "$COLLECTOR" --set telemetry.endpoint=http://otel.obs.svc.cluster.local:04317
refused "an extension id that is none" '"abc" is not the id of a browser extension' --set 'extensionIDs={abc}'
refused "a key name that the platform never issues" 'is not a name' --set modelKey.enabled=true --set modelKey.name=a123456789b123456789c123456789d123456789e
refused "a key name that leaves its folder" 'modelKey.name "../other" is not a name' --set modelKey.enabled=true --set modelKey.name=../other

exit "$FAILED"
