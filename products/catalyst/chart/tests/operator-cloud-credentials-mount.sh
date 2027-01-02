#!/usr/bin/env bash
# bp-catalyst-platform — the operator's cloud credentials are mounted files (CLD-106).
#
# catalyst-api reads the operator's own cloud credentials from the files
# cloud-credential.<provider>.<key> of its flag --cloud-credentials-dir,
# default /var/run/secrets/openova. The Secrets Store CSI driver mounts them
# there from OpenBao. No Secret volume and no environment variable carries
# them: the variables CATALYST_HUAWEI_ACCESS_KEY / _SECRET_KEY / _PROJECT_ID /
# _REGION and the Secret huawei-operator-creds are gone.
#
# Cases, each on the values the clause names:
#   1. the binary's default directory, read from the Go source, is
#      /var/run/secrets/openova;
#   2. the Helm render with the default values: no such variable, no reference
#      to huawei-operator-creds, and no cloud-credentials volume or mount
#      ("" mounts nothing: a Sovereign provisions with no operator credential);
#   3. the Helm render with catalystApi.cloudCredentials.secretProviderClass
#      set: a CSI volume of driver secrets-store.csi.k8s.io naming that class,
#      mounted read-only at the default directory;
#   4. the literal manifest api-deployment-kustomize.yaml (the mothership):
#      the same CSI volume, naming catalyst-api-cloud-credentials;
#   5. the Helm render with global.sovereignMode=mothership and no class named
#      (SOV-810): a mothership always mounts its cloud credentials, of class
#      catalyst-api-cloud-credentials; a class named still wins;
#   6. the class itself (SOV-631): with catalystApi.cloudCredentials.clouds set
#      the chart renders it, one object for each key of each cloud from
#      catalyst-api's own store path, never a Secret object, and mounts it by
#      the same name; without clouds none is rendered; a cloud without an epoch
#      or a key, or with a malformed name, does not render.
# Every case first finds the catalyst-api container by one variable it must
# carry, so an absent container or env list is a failure, never a pass.
#
# Runs under helm and yq as installed by blueprint-release.yaml (yq v4.44.3):
# plain index access and select only, no slices and no `//` alternative.
#
# Usage: bash tests/operator-cloud-credentials-mount.sh [CHART_DIR]

set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
# The chart depends on platform/secrets-lib (SEC-216): build it into charts/ before the first render.
helm dependency build --skip-refresh "$CHART_DIR" > /dev/null
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
cd "$CHART_DIR"

DIR="/var/run/secrets/openova"
SPC="catalyst-api-cloud-credentials"
GO_SOURCE="../bootstrap/api/internal/provisioner/provisioner.go"
fail=0

expect() { # label got want
  if [ "$2" = "$3" ]; then
    echo "  PASS $1 = $3"
  else
    echo "FAIL: $1 = '$2', want '$3'" >&2
    fail=1
  fi
}

# pod_spec FILE OUT — writes the pod spec of Deployment catalyst-api in FILE to OUT.
pod_spec() {
  yq 'select(.kind == "Deployment" and .metadata.name == "catalyst-api") | .spec.template.spec' "$1" > "$2"
}

# no_env_credentials SPEC RENDER LABEL — the container carries its other
# variables and none of the four retired ones; RENDER names no such Secret.
no_env_credentials() {
  yq '.containers[] | select(.name == "catalyst-api") | .env[] | .name' "$1" > "$TMP/env-names"
  expect "$3: catalyst-api carries CATALYST_HARBOR_ROBOT_TOKEN" "$(grep -cx 'CATALYST_HARBOR_ROBOT_TOKEN' "$TMP/env-names" || true)" "1"
  expect "$3: retired CATALYST_HUAWEI_ variables" "$(grep -cE '^CATALYST_HUAWEI_(ACCESS_KEY|SECRET_KEY|PROJECT_ID|REGION)$' "$TMP/env-names" || true)" "0"
  expect "$3: references to Secret huawei-operator-creds" "$(grep -c 'huawei-operator-creds' "$2" || true)" "0"
}

# csi_mount SPEC LABEL CLASS — the cloud-credentials CSI volume and its mount.
csi_mount() {
  expect "$2: volume cloud-credentials csi.driver" "$(yq '.volumes[] | select(.name == "cloud-credentials") | .csi.driver' "$1")" "secrets-store.csi.k8s.io"
  expect "$2: volume cloud-credentials csi.readOnly" "$(yq '.volumes[] | select(.name == "cloud-credentials") | .csi.readOnly' "$1")" "true"
  expect "$2: volume cloud-credentials secretProviderClass" "$(yq '.volumes[] | select(.name == "cloud-credentials") | .csi.volumeAttributes.secretProviderClass' "$1")" "$3"
  expect "$2: volume cloud-credentials keys" "$(yq '.volumes[] | select(.name == "cloud-credentials") | keys | .[] ' "$1" | sort | tr '\n' ' ')" "csi name "
  expect "$2: catalyst-api mount cloud-credentials mountPath" "$(yq '.containers[] | select(.name == "catalyst-api") | .volumeMounts[] | select(.name == "cloud-credentials") | .mountPath' "$1")" "$DIR"
  expect "$2: catalyst-api mount cloud-credentials readOnly" "$(yq '.containers[] | select(.name == "catalyst-api") | .volumeMounts[] | select(.name == "cloud-credentials") | .readOnly' "$1")" "true"
}

echo "[cloud-credentials] Case 1: the default of --cloud-credentials-dir in the binary"
expect "DefaultCloudCredentialsDir in $GO_SOURCE" \
  "$(sed -n 's/^const DefaultCloudCredentialsDir = "\([^"]*\)".*$/\1/p' "$GO_SOURCE")" "$DIR"

echo "[cloud-credentials] Case 2: Helm render, default values"
helm template smoke . --show-only templates/api-deployment.yaml > "$TMP/default.yaml"
pod_spec "$TMP/default.yaml" "$TMP/default-spec.yaml"
no_env_credentials "$TMP/default-spec.yaml" "$TMP/default.yaml" "default"
expect "default: volumes named cloud-credentials" "$(yq '.volumes[] | select(.name == "cloud-credentials") | .name' "$TMP/default-spec.yaml" | grep -c . || true)" "0"
expect "default: mounts at $DIR" "$(yq '.containers[] | select(.name == "catalyst-api") | .volumeMounts[] | .mountPath' "$TMP/default-spec.yaml" | grep -cx "$DIR" || true)" "0"
expect "default: CSI volumes, the bus password alone" "$(yq '.volumes[] | select(has("csi")) | .name' "$TMP/default-spec.yaml")" "bus-password"

echo "[cloud-credentials] Case 3: Helm render, catalystApi.cloudCredentials.secretProviderClass=$SPC-x"
helm template smoke . --show-only templates/api-deployment.yaml \
  --set catalystApi.cloudCredentials.secretProviderClass="$SPC-x" > "$TMP/set.yaml"
pod_spec "$TMP/set.yaml" "$TMP/set-spec.yaml"
no_env_credentials "$TMP/set-spec.yaml" "$TMP/set.yaml" "set"
csi_mount "$TMP/set-spec.yaml" "set" "$SPC-x"

echo "[cloud-credentials] Case 4: the literal manifest templates/api-deployment-kustomize.yaml"
pod_spec templates/api-deployment-kustomize.yaml "$TMP/kustomize-spec.yaml"
no_env_credentials "$TMP/kustomize-spec.yaml" templates/api-deployment-kustomize.yaml "kustomize"
csi_mount "$TMP/kustomize-spec.yaml" "kustomize" "$SPC"

echo "[cloud-credentials] Case 5: Helm render, global.sovereignMode=mothership (SOV-810)"
helm template smoke . --show-only templates/api-deployment.yaml \
  --set global.sovereignMode=mothership > "$TMP/mothership.yaml"
pod_spec "$TMP/mothership.yaml" "$TMP/mothership-spec.yaml"
no_env_credentials "$TMP/mothership-spec.yaml" "$TMP/mothership.yaml" "mothership"
csi_mount "$TMP/mothership-spec.yaml" "mothership" "$SPC"
helm template smoke . --show-only templates/api-deployment.yaml \
  --set global.sovereignMode=mothership --set catalystApi.cloudCredentials.secretProviderClass="$SPC-x" > "$TMP/mothership-set.yaml"
pod_spec "$TMP/mothership-set.yaml" "$TMP/mothership-set-spec.yaml"
csi_mount "$TMP/mothership-set-spec.yaml" "mothership-set" "$SPC-x"

echo "[cloud-credentials] Case 6: the class of the clouds an installation serves (SOV-631)"
CLASS=templates/secretproviderclass-cloud-credentials.yaml
CC=catalystApi.cloudCredentials
TWO=(--set "$CC.clouds.huawei.epoch=2" --set "$CC.clouds.huawei.keys={access_key,secret_key}"
  --set "$CC.clouds.hetzner.epoch=1" --set "$CC.clouds.hetzner.keys={hcloud_token}")
helm template smoke . > "$TMP/none.yaml"
expect "no clouds: classes $SPC" "$(yq 'select(.kind == "SecretProviderClass" and .metadata.name == "'"$SPC"'") | .metadata.name' "$TMP/none.yaml" | grep -cx "$SPC" || true)" "0"
helm template smoke . --namespace parent-ns --show-only "$CLASS" "${TWO[@]}" --set "$CC.registryPullConfigEpoch=3" > "$TMP/class.yaml"
expect "class name" "$(yq '.metadata.name' "$TMP/class.yaml")" "$SPC"
expect "class namespace" "$(yq '.metadata.namespace' "$TMP/class.yaml")" "parent-ns"
expect "class provider and role" "$(yq '.spec.provider + " " + .spec.parameters.roleName + " " + .spec.parameters.audience' "$TMP/class.yaml")" "openbao workload openbao"
expect "class has secretObjects" "$(yq '.spec | has("secretObjects")' "$TMP/class.yaml")" "false"
yq '.spec.parameters.objects' "$TMP/class.yaml" > "$TMP/objects.yaml"
yq '.[] | .objectName + " " + .secretPath + " " + .secretKey' "$TMP/objects.yaml" > "$TMP/objects"
SA_PATH=mounted/data/parent-ns/sa/catalyst-api-cutover-driver
{
  echo "cloud-credential.hetzner.hcloud_token $SA_PATH/cloud-credential.hetzner/e1 hcloud_token"
  echo "cloud-credential.huawei.access_key $SA_PATH/cloud-credential.huawei/e2 access_key"
  echo "cloud-credential.huawei.secret_key $SA_PATH/cloud-credential.huawei/e2 secret_key"
  echo "registry-pull-config.json $SA_PATH/registry-pull-config/e3 registry-pull-config.json"
} > "$TMP/objects-want"
expect "class objects" "$(cat "$TMP/objects")" "$(cat "$TMP/objects-want")"
helm template smoke . --show-only templates/api-deployment.yaml "${TWO[@]}" > "$TMP/clouds.yaml"
pod_spec "$TMP/clouds.yaml" "$TMP/clouds-spec.yaml"
no_env_credentials "$TMP/clouds-spec.yaml" "$TMP/clouds.yaml" "clouds"
csi_mount "$TMP/clouds-spec.yaml" "clouds" "$SPC"
expect "clouds: service account of the Pod" "$(yq '.serviceAccountName' "$TMP/clouds-spec.yaml")" "catalyst-api-cutover-driver"
helm template smoke . --show-only "$CLASS" "${TWO[@]}" --set "$CC.secretProviderClass=$SPC-x" > "$TMP/class-x.yaml"
expect "class name when one is named" "$(yq '.metadata.name' "$TMP/class-x.yaml")" "$SPC-x"

# refused LABEL TEXT SET... — the render fails and says TEXT.
refused() {
  label="$1" text="$2"
  shift 2
  if helm template smoke . --show-only "$CLASS" "$@" > /dev/null 2> "$TMP/refused"; then
    expect "$label" "rendered" "refused"
  else
    expect "$label: the refusal says '$text'" "$(grep -cF -- "$text" "$TMP/refused" || true)" "1"
  fi
}
refused "a cloud without an epoch" "clouds.huawei.epoch must be 1 or more" --set "$CC.clouds.huawei.keys={access_key}"
refused "a cloud without a key" "clouds.huawei.keys names no key" --set "$CC.clouds.huawei.epoch=1"
refused "a malformed provider" "is no provider name" --set "$CC.clouds.Huawei.epoch=1" --set "$CC.clouds.Huawei.keys={access_key}"
refused "a malformed key" "is no credential key" --set "$CC.clouds.huawei.epoch=1" --set "$CC.clouds.huawei.keys={access/key}"
refused "a setting of the cloud calls" "cloud_api_domain is set from the installation document" --set "$CC.clouds.huawei.epoch=1" --set "$CC.clouds.huawei.keys={access_key,cloud_api_domain}"
refused "the second setting" "cloud_api_insecure_tls is set from the installation document" --set "$CC.clouds.huawei.epoch=1" --set "$CC.clouds.huawei.keys={cloud_api_insecure_tls}"
refused "a key named twice" "clouds.huawei.keys names a key twice" --set "$CC.clouds.huawei.epoch=1" --set "$CC.clouds.huawei.keys={access_key,access_key}"

# CLD-603: further accounts of one cloud, each with a name, its own path and epoch.
ACC="$CC.clouds.huawei.accounts"
helm template smoke . --namespace parent-ns --show-only "$CLASS" "${TWO[@]}" \
  --set "$ACC.second.epoch=3" --set "$ACC.second.keys={access_key,secret_key}" \
  --set "$CC.clouds.aws.accounts.only.epoch=1" --set "$CC.clouds.aws.accounts.only.keys={access_key}" > "$TMP/accounts.yaml"
yq '.spec.parameters.objects' "$TMP/accounts.yaml" > "$TMP/accounts-objects.yaml"
yq '.[] | .objectName + " " + .secretPath + " " + .secretKey' "$TMP/accounts-objects.yaml" > "$TMP/accounts"
{
  echo "cloud-credential.aws.only.access_key $SA_PATH/cloud-credential.aws.only/e1 access_key"
  echo "cloud-credential.hetzner.hcloud_token $SA_PATH/cloud-credential.hetzner/e1 hcloud_token"
  echo "cloud-credential.huawei.access_key $SA_PATH/cloud-credential.huawei/e2 access_key"
  echo "cloud-credential.huawei.secret_key $SA_PATH/cloud-credential.huawei/e2 secret_key"
  echo "cloud-credential.huawei.second.access_key $SA_PATH/cloud-credential.huawei.second/e3 access_key"
  echo "cloud-credential.huawei.second.secret_key $SA_PATH/cloud-credential.huawei.second/e3 secret_key"
} > "$TMP/accounts-want"
expect "objects of named accounts" "$(cat "$TMP/accounts")" "$(cat "$TMP/accounts-want")"
refused "an account without an epoch" "clouds.huawei.accounts.second.epoch must be 1 or more" --set "$ACC.second.keys={access_key}"
refused "an account without a key" "clouds.huawei.accounts.second.keys names no key" --set "$ACC.second.epoch=1"
refused "a malformed account" "is no name of an account" --set "$ACC.Second.epoch=1" --set "$ACC.Second.keys={access_key}"
refused "a setting in an account" "cloud_api_domain is set from the installation document" --set "$ACC.second.epoch=1" --set "$ACC.second.keys={cloud_api_domain}"
refused "an account's key named twice" "clouds.huawei.accounts.second.keys names a key twice" --set "$ACC.second.epoch=1" --set "$ACC.second.keys={access_key,access_key}"

if [ "$fail" -ne 0 ]; then
  echo "FAIL: the operator's cloud credentials are not delivered as mounted files only (CLD-106)" >&2
  exit 1
fi
echo "PASS: operator cloud credentials are CSI-mounted files at $DIR, never variables or a Secret (CLD-106)"
