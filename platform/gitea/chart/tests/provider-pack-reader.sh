#!/usr/bin/env bash
# bp-gitea — the Git login of the OpenTofu provider, from its birth to the
# provider's credential (SOV-716).
#
# A Workspace of source Remote clones its module from the private repository
# provider-pack. The password passes four files that no render joins: this
# chart's values, kit slot 08 (the store's role), the kit's ExternalSecret and
# the ClusterProviderConfig cloud. Each case holds one joint.
#
#   R1  one region: the seed Job's plan seeds the value and writes its reader
#       copy for crossplane-system, as role secrets-birth-readers-gitea.
#   R2  two regions: the primary pushes the value; the secondary writes the
#       reader copy from the value it received, and its render fails without
#       the birthReaders entry.
#   R3  kit slot 08 gives bp-openbao exactly this chart's readers for
#       namespace gitea.
#   R4  the kit's ExternalSecret reads exactly the reader copy of R1, and its
#       .git-credentials names the user the Job platform-repos makes, at the
#       Git server that Job calls.
#   R5  the ClusterProviderConfig cloud reads that Secret's key as the
#       credential .git-credentials, and the layer applies the file.
#
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>` (yq v4.44.3).
set -euo pipefail

CHART="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
REPO="$(cd "$CHART/../../.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }
want() { [ "$2" = "$3" ] || fail "$1: want '$2', got '$3'"; echo "ok   $1"; }

cd "$CHART"
if [ ! -e charts/secrets-lib-0.1.0.tgz ] || [ ! -e charts/gitea-10.5.0.tgz ]; then
  helm dependency build . >/dev/null
fi
render() { local out="$1"; shift; helm template gitea . --namespace gitea "$@" > "$out" 2> "$out.err"; }
plan() { yq -N 'select(.kind == "ConfigMap" and .metadata.labels["app.kubernetes.io/name"] == "secrets-birth") | .data.plan' "$1" | grep -F provider-pack-reader; }
role() { yq -N 'select(.kind == "Job" and .metadata.labels["app.kubernetes.io/name"] == "secrets-birth") | .spec.template.spec.containers[0].env[] | select(.name == "BAO_ROLE") | .value' "$1"; }

own=openova/apps/gitea/provider-pack-reader/e1
copy=openova/apps/crossplane-system/provider-pack-reader/e1
reader="$copy 0 0 reader:bp-crossplane:.git-credentials self"

render "$TMP/one.yaml" || fail "R1: $(cat "$TMP/one.yaml.err")"
want "R1 the seed Job seeds the value and writes its reader copy" \
  "$(printf '%s\n' "$own 32 0 seed:provider-pack-reader/password self" "$reader")" "$(plan "$TMP/one.yaml")"
want "R1 the Job's role" secrets-birth-readers-gitea "$(role "$TMP/one.yaml")"

two='["reg-a","reg-b"]'
printf 'secretRegions:\n  selfRegion: reg-a\n  regions: %s\n' "'$two'" > "$TMP/a-values.yaml"
printf 'secretRegions:\n  selfRegion: reg-b\n  regions: %s\n  regionRole: secondary\n' "'$two'" > "$TMP/b-values.yaml"
render "$TMP/a.yaml" -f "$TMP/a-values.yaml" || fail "R2: $(cat "$TMP/a.yaml.err")"
render "$TMP/b.yaml" -f "$TMP/b-values.yaml" || fail "R2: $(cat "$TMP/b.yaml.err")"
want "R2 the primary pushes the value to the peer" "password $own password" \
  "$(yq -N 'select(.kind == "PushSecret" and .metadata.name == "provider-pack-reader-e1") | .spec.data[0].match | .secretKey + " " + .remoteRef.remoteKey + " " + .remoteRef.property' "$TMP/a.yaml")"
plan "$TMP/b.yaml" > "$TMP/b.plan"
grep -q "^$own 0 0 received:" "$TMP/b.plan" || fail "R2: the secondary does not read the value it received: $(cat "$TMP/b.plan")"
grep -q -x -F "$reader" "$TMP/b.plan" || fail "R2: the secondary writes no reader copy: $(cat "$TMP/b.plan")"
if grep -q seed: "$TMP/b.plan"; then fail "R2: the secondary seeds a value of its own: $(cat "$TMP/b.plan")"; fi
echo "ok   R2 the secondary writes the reader copy from the value it received"
if render "$TMP/c.yaml" -f "$TMP/b-values.yaml" --set-json 'openova.secrets.birthReaders=[]'; then fail "R2: a secondary without the birthReaders entry rendered"; fi
grep -q -F 'needs the entry {namespace: gitea, readers: [..., crossplane-system/provider-pack-reader]}' "$TMP/c.yaml.err" \
  || fail "R2: refused for another reason: $(cat "$TMP/c.yaml.err")"
echo "ok   R2 a secondary needs its birthReaders entry"

readers='.[] | select(.namespace == "gitea") | .readers[]'
sed -E 's/\$\{[A-Z_0-9]+:=([^}]*)\}/\1/g' "$REPO/clusters/_template/bootstrap-kit/08-openbao.yaml" \
  | yq -N "select(.kind == \"HelmRelease\") | .spec.values.birthReaders | $readers" | sort > "$TMP/kit"
yq -N ".openova.secrets.birthReaders | $readers" values.yaml | sort > "$TMP/chart"
[ -s "$TMP/chart" ] || fail "R3: this chart names no reader of namespace gitea"
want "R3 kit slot 08 names this chart's readers" "$(cat "$TMP/chart")" "$(cat "$TMP/kit")"

BASE="$REPO/clusters/_template/infrastructure/base"
es='select(.kind == "ExternalSecret" and .metadata.name == "provider-pack-reader")'
want "R4 the ExternalSecret reads the reader copy" "$copy password" \
  "$(yq -N "$es | .spec.data[0].remoteRef.key + \" \" + .spec.data[0].remoteRef.property" "$BASE/provider-pack-reader.yaml")"
job='select(.kind == "Job" and .metadata.labels["catalyst.openova.io/component"] == "platform-repos") | .spec.template.spec.containers[0].env[]'
user="$(yq -N "$job | select(.name == \"READER\") | .value" "$TMP/one.yaml")"
server="$(yq -N "$job | select(.name == \"GITEA_URL\") | .value" "$TMP/one.yaml")"
want "R4 the login names the Job's user and server" "http://$user:{{ .password }}@${server#http://}" \
  "$(yq -N "$es | .spec.target.template.data[\".git-credentials\"]" "$BASE/provider-pack-reader.yaml")"

want "R5 the provider config reads the Secret" "Secret crossplane-system/provider-pack-reader .git-credentials" \
  "$(yq -N '.spec.credentials[] | select(.filename == ".git-credentials") | .source + " " + .secretRef.namespace + "/" + .secretRef.name + " " + .secretRef.key' "$BASE/provider-config-cloud.yaml")"
want "R5 the layer applies the file" provider-pack-reader.yaml \
  "$(yq -N '.resources[] | select(. == "provider-pack-reader.yaml")' "$BASE/kustomization.yaml")"
echo "PASS: provider-pack-reader"
