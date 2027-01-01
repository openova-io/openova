#!/usr/bin/env bash
# bp-catalyst-platform — the two pods that keep the robot tokens carry their own
# service-account token of audience openbao (CTL-126).
#
# The Gitea token of each robot rests in OpenBao. The organization-controller
# writes it: its store logs in with Kubernetes auth as role
# producer-organization-controller (TokenFile of
# core/controllers/organization/internal/iacbootstrap/openbao_store.go).
# catalyst-api reads it before each commit of package intent: it logs in as role
# workload (RobotTokenFile of products/catalyst/bootstrap/api/internal/intent/tokens.go).
# Both read the pod's projected token from /var/run/secrets/openova-token/token;
# without that file every login is refused, no robot token is stored or read,
# and every commit of package intent fails.
#
# Cases, for each of the two pods, on the Helm render with the default values:
#   1. the constant of the Go source is /var/run/secrets/openova-token/token;
#   2. the Deployment has the container (found by name, so an absent Deployment
#      or container is a failure);
#   3. its volume openbao-token is a projected volume with exactly one source, a
#      serviceAccountToken of audience openbao, path token, 3600 seconds;
#   4. the container mounts openbao-token read-only, and the mount directory
#      joined with the token's path is the constant of case 1.
# And for the identity each login is bound to:
#   5. bp-openbao (platform/openbao/chart/values.yaml, producers) has exactly
#      one entry whose role, producer-<name>, is the Role of openbao_store.go,
#      and it binds the service account and namespace of the rendered
#      organization-controller Deployment;
#   6. the robot token path of tokens.go lies below <ns>/sa/<sa>/ of the
#      rendered catalyst-api Deployment: policy workload reads only the pod's
#      own subtree mounted/data/<ns>/sa/<sa>/*.
# And for the keys given for an installation (SEC-654), which catalyst-api keeps
# in the store with the same token:
#   7. the three settings of internal/modelkeys/installkeys.go are rendered with a
#      Sovereign FQDN, in mode mothership and without either, and in the
#      Kustomize twin: the address, the authority's file below a mounted
#      ConfigMap, the Pod's namespace;
#   8. the Kustomize twin projects the token as the Helm twin does;
#   9. the path of installkeys.go lies below the Pod's own <ns>/sa/<sa>/ and is
#      a path of the producer catalyst-api of bp-openbao.
# And the second token of catalyst-api (ACC-204), cases 1 to 4 for its volume
# access-disposition: audience access-disposition, the DispositionAudience the
# access controller's TokenReview names, at DispositionTokenFile of
# products/catalyst/bootstrap/api/internal/accessintent/dispositions.go.
# And the third (SEC-639), cases 1 to 4 for its volume vm-migration-token: audience
# vm-migration at IdentityFile of
# products/catalyst/bootstrap/api/internal/migration/machines.go.
# On the chart before CTL-126 cases 3 and 4 fail for both pods; without the
# producer entry case 5 fails.
#
# Runs under helm and yq as installed by blueprint-release.yaml (yq v4.44.3):
# plain index access and select only, no slices and no `//` alternative.
#
# Usage: bash tests/openbao-token-projected.sh [CHART_DIR]

set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
HELM="${HELM_BIN:-helm}"
# The chart depends on platform/secrets-lib (SEC-216): build it into charts/ before the first render.
"$HELM" dependency build --skip-refresh "$CHART_DIR" > /dev/null
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
REPO="$CHART_DIR/../../.."
WANT_FILE="/var/run/secrets/openova-token/token"
fail=0

expect() { # label got want
  if [ "$2" = "$3" ]; then
    echo "  PASS $1 = $3"
  else
    echo "FAIL: $1 = '$2', want '$3'" >&2
    fail=1
  fi
}

"$HELM" template t "$CHART_DIR" --namespace catalyst-system > "$TMP/render.yaml"

# check DEPLOYMENT CONTAINER GO_SOURCE CONSTANT [VOLUME AUDIENCE TOKEN_FILE]
# (the volume openbao-token, audience openbao and WANT_FILE when not given)
check() {
  local deployment="$1" container="$2" source="$3" constant="$4" volume="${5:-openbao-token}" audience="${6:-openbao}" want="${7:-$WANT_FILE}" token_file mount_path
  echo "[$volume] $deployment"
  token_file="$(sed -n "s/^[[:space:]]*\\(const[[:space:]]\\{1,\\}\\)\\{0,1\\}$constant = \"\\([^\"]*\\)\".*\$/\\2/p" "$REPO/$source")"
  expect "$deployment: $constant in $source" "$token_file" "$want"
  yq "select(.kind == \"Deployment\" and .metadata.name == \"$deployment\") | .spec.template.spec" "$TMP/render.yaml" > "$TMP/pod.yaml"
  expect "$deployment: containers named $container" "$(yq "[.containers[] | select(.name == \"$container\")] | length" "$TMP/pod.yaml")" "1"
  expect "$deployment: volumes named $volume" "$(yq "[.volumes[] | select(.name == \"$volume\")] | length" "$TMP/pod.yaml")" "1"
  yq ".volumes[] | select(.name == \"$volume\")" "$TMP/pod.yaml" > "$TMP/volume.yaml"
  expect "$deployment: $volume keys" "$(yq 'keys | .[]' "$TMP/volume.yaml" | sort | tr '\n' ' ')" "name projected "
  expect "$deployment: $volume sources" "$(yq '.projected.sources | length' "$TMP/volume.yaml")" "1"
  expect "$deployment: $volume source keys" "$(yq '.projected.sources[0] | keys | .[]' "$TMP/volume.yaml" | tr '\n' ' ')" "serviceAccountToken "
  expect "$deployment: serviceAccountToken.audience" "$(yq '.projected.sources[0].serviceAccountToken.audience' "$TMP/volume.yaml")" "$audience"
  expect "$deployment: serviceAccountToken.path" "$(yq '.projected.sources[0].serviceAccountToken.path' "$TMP/volume.yaml")" "token"
  expect "$deployment: serviceAccountToken.expirationSeconds" "$(yq '.projected.sources[0].serviceAccountToken.expirationSeconds' "$TMP/volume.yaml")" "3600"
  yq ".containers[] | select(.name == \"$container\") | .volumeMounts[] | select(.name == \"$volume\")" "$TMP/pod.yaml" > "$TMP/mount.yaml"
  mount_path="$(yq '.mountPath' "$TMP/mount.yaml")"
  expect "$deployment: $container mount $volume readOnly" "$(yq '.readOnly' "$TMP/mount.yaml")" "true"
  expect "$deployment: mountPath/path = $constant" "$mount_path/$(yq '.projected.sources[0].serviceAccountToken.path' "$TMP/volume.yaml")" "$token_file"
}

check catalyst-organization-controller controller core/controllers/organization/internal/iacbootstrap/openbao_store.go TokenFile
check catalyst-api catalyst-api products/catalyst/bootstrap/api/internal/intent/tokens.go RobotTokenFile
# The token catalyst-api presents to the access controller with the
# disposition of a finding (ACC-204); the controller's TokenReview names the
# audience access-disposition (core/controllers/access/internal/broker/internal.go).
check catalyst-api catalyst-api products/catalyst/bootstrap/api/internal/accessintent/dispositions.go DispositionTokenFile \
  access-disposition access-disposition /var/run/secrets/access-disposition/token
audience="$(sed -n 's/^const DispositionAudience = "\([^"]*\)".*$/\1/p' "$REPO/core/controllers/access/internal/broker/internal.go")"
expect "DispositionAudience in internal/broker/internal.go" "$audience" "access-disposition"
# The token catalyst-api presents to the controller of machine migrations when
# it lists the machines of a source (SEC-639).
check catalyst-api catalyst-api products/catalyst/bootstrap/api/internal/migration/machines.go IdentityFile \
  vm-migration-token vm-migration /var/run/secrets/vm-migration/token

# identity DEPLOYMENT -> "<namespace> <service account>" of the render. A
# Deployment that names no namespace lands in the release namespace, the
# targetNamespace of the kit (clusters/_template/bootstrap-kit/13-bp-catalyst-platform.yaml).
identity() {
  local ns
  yq "select(.kind == \"Deployment\" and .metadata.name == \"$1\")" "$TMP/render.yaml" > "$TMP/identity.yaml"
  ns="$(yq '.metadata.namespace' "$TMP/identity.yaml")"
  if [ "$ns" = null ]; then ns=catalyst-system; fi
  printf '%s %s\n' "$ns" "$(yq '.spec.template.spec.serviceAccountName' "$TMP/identity.yaml")"
}

echo "[openbao-token] identities"
role="$(sed -n 's/^[[:space:]]*Role = "\([^"]*\)".*$/\1/p' "$REPO/core/controllers/organization/internal/iacbootstrap/openbao_store.go")"
expect "Role in openbao_store.go" "$role" "producer-organization-controller"
yq ".producers[] | select(\"producer-\" + .name == \"$role\")" "$REPO/platform/openbao/chart/values.yaml" > "$TMP/producer.yaml"
expect "bp-openbao producers entries of role $role" "$(yq '[.producers[] | select("producer-" + .name == "'"$role"'")] | length' "$REPO/platform/openbao/chart/values.yaml")" "1"
expect "bp-openbao $role binds the organization-controller's identity" "$(yq '.namespace + " " + .serviceAccount' "$TMP/producer.yaml")" "$(identity catalyst-organization-controller)"
reader="$(sed -n 's/^[[:space:]]*return "\([^/"]*\)\/sa\/\([^/"]*\)\/gitea-robot-" + robot + "\/e1"$/\1 \2/p' "$REPO/products/catalyst/bootstrap/api/internal/intent/tokens.go")"
expect "robot token path of tokens.go lies below the catalyst-api pod's own <ns>/sa/<sa>/" "$reader" "$(identity catalyst-api)"

echo "[install-keys] SEC-654"
KUST="$CHART_DIR/templates/api-deployment-kustomize.yaml"
INSTALLKEYS="$REPO/products/catalyst/bootstrap/api/internal/modelkeys/installkeys.go"
constant() { sed -n "s/^[[:space:]]*$1[[:space:]]*= \"\([^\"]*\)\".*\$/\1/p" "$INSTALLKEYS"; }
"$HELM" template t "$CHART_DIR" --namespace catalyst-system --set global.sovereignFQDN=t90.omani.works > "$TMP/sovereign.yaml"
"$HELM" template t "$CHART_DIR" --namespace catalyst-system --set global.sovereignFQDN=t90.omani.works --set global.sovereignMode=mothership > "$TMP/mothership.yaml"
install_vault() { # LABEL FILE
  yq "select(.kind == \"Deployment\" and .metadata.name == \"catalyst-api\") | .spec.template.spec" "$2" > "$TMP/api.yaml"
  yq '.containers[] | select(.name == "catalyst-api")' "$TMP/api.yaml" > "$TMP/api-container.yaml"
  setting() { yq ".env[] | select(.name == \"$(constant "$1")\") | $2" "$TMP/api-container.yaml"; }
  expect "$1: $(constant InstallVaultAddrEnv)" "$(setting InstallVaultAddrEnv .value)" "https://openbao.openbao.svc.cluster.local:8202"
  expect "$1: $(constant InstallVaultNamespaceEnv)" "$(setting InstallVaultNamespaceEnv .valueFrom.fieldRef.fieldPath)" "metadata.namespace"
  expect "$1: $(constant InstallVaultCAFileEnv)" "$(setting InstallVaultCAFileEnv .value)" \
    "$(yq '.volumeMounts[] | select(.name == "openbao-listener-ca") | .mountPath' "$TMP/api-container.yaml")/ca.crt"
  expect "$1: the authority is an optional ConfigMap" \
    "$(yq '.volumes[] | select(.name == "openbao-listener-ca") | .configMap.name + " " + (.configMap.optional | tostring)' "$TMP/api.yaml")" "openbao-listener-ca true"
  expect "$1: token audience and path" \
    "$(yq '.volumes[] | select(.name == "openbao-token") | .projected.sources[0].serviceAccountToken | .audience + " " + .path' "$TMP/api.yaml")" "openbao token"
  expect "$1: token mount" "$(yq '.volumeMounts[] | select(.name == "openbao-token") | .mountPath' "$TMP/api-container.yaml")/token" "$WANT_FILE"
}
install_vault "default" "$TMP/render.yaml"
install_vault "sovereign" "$TMP/sovereign.yaml"
install_vault "mothership" "$TMP/mothership.yaml"
install_vault "kustomize" "$KUST"
own="$(identity catalyst-api)"
path="$(constant installKeysPath)"
expect "installKeysPath lies below the service account of catalyst-api" "${path%/*}" "/sa/${own#* }"
expect "bp-openbao producer catalyst-api writes ${own% *}$path*" \
  "$(yq '.producers[] | select(.name == "catalyst-api") | .paths[]' "$REPO/platform/openbao/chart/values.yaml" | grep -c -x -F -- "${own% *}$path*")" "1"

if [ "$fail" -ne 0 ]; then
  echo "FAIL: openbao-token-projected" >&2
  exit 1
fi
echo "PASS: openbao-token-projected"
