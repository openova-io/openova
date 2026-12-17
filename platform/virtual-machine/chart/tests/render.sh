#!/usr/bin/env bash
# bp-virtual-machine chart test: bash platform/virtual-machine/chart/tests/render.sh [chart dir, default: this chart]
#
# R  The render (helm template, yq). Values with a flavor and an image render one VirtualMachine and
#    nothing else, named as the Application, in the release's namespace; its spec is the values in the
#    definition's shape, computed here independently; deletionProtection true is the annotation
#    helm.sh/resource-policy keep and false is no annotation; no label, annotation or field names a
#    provider, a region, a ring or an endpoint. A first render of the default values renders nothing,
#    as the release workflow renders them; an upgrade without both a flavor and an image is refused
#    (R5). Every value the definition VirtualMachine refuses at admission is refused at the render.
# B  The Blueprint (yq). blueprint.yaml beside the chart has the chart's version, pins its Applications
#    to their region as singletons, and its configSchema has the values' keys with their defaults and
#    the rules of the definition VirtualMachine, read from the claims chart (B4).
set -euo pipefail
CHART=${1:-$(cd "$(dirname "$0")/.." && pwd)}
BLUEPRINT=$CHART/../blueprint.yaml
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
export LC_ALL=C
FAIL=0
check() { if "${@:2}"; then echo "  PASS  $1"; else echo "  FAIL  $1"; FAIL=1; fi; }

APP='openova={"application":{"name":"build-box","namespace":"acme"}}'
render() {  # render <out> [helm flags]: release rel in namespace acme with a flavor and an image
  local out=$1
  shift
  helm template rel "$CHART" --namespace acme --set-json 'flavor="s6.large.2"' --set-json 'image="ubuntu-24.04"' "$@" >"$out"
}
refused() {  # refused <message> [helm flags]
  local msg=$1
  shift
  ! helm template rel "$CHART" --namespace acme --set-json 'flavor="s6.large.2"' --set-json 'image="ubuntu-24.04"' "$@" >/dev/null 2>"$TMP/err" &&
    grep -q -F -- "bp-virtual-machine: $msg" "$TMP/err"
}
q() { yq ea "[$1] | .[]" "$2"; }   # q <expression> <render>: every result, one document read as one list
docs() { yq ea '[select(. != null)] | length' "$1"; }
many() {  # many <count> <printf format of one entry, %d the index> -> a JSON list
  local i out=""
  for ((i = 0; i < $1; i++)); do out="$out${out:+,}$(printf "$2" "$i" "$i")"; done
  printf '[%s]' "$out"
}
LONG=$(printf 'a%.0s' $(seq 64))     # one character more than a flavor, an image key or a zone may have
LONGER=$(printf 'a%.0s' $(seq 254))  # one character more than a Secret name or a Secret key may have

echo "R  render"
render "$TMP/one.yaml" --set-json "$APP"
check "R1 a flavor and an image render exactly one object, a VirtualMachine of compose.openova.io/v1alpha1" \
  test "$(docs "$TMP/one.yaml") $(q '.apiVersion + " " + .kind' "$TMP/one.yaml")" = "1 compose.openova.io/v1alpha1 VirtualMachine"
check "R1 it is named as the Application, build-box, in the release's namespace acme" \
  test "$(q '.metadata.name + " " + .metadata.namespace' "$TMP/one.yaml")" = "build-box acme"
check "R1 its spec is the values in the definition's shape, the defaults filled in, nothing else" \
  test "$(q '.spec | to_json(0)' "$TMP/one.yaml")" = '{"dataDisks":[],"flavor":"s6.large.2","image":"ubuntu-24.04","network":{"ingress":[],"privateAddress":""},"powerState":"Running","rootDisk":{"sizeGiB":40},"stateless":false,"zone":""}'
check "R1 the system disk's size is the integer 40" test "$(q '.spec.rootDisk.sizeGiB | tag' "$TMP/one.yaml")" = '!!int'
check "R1 deletionProtection, true by default, is the one annotation helm.sh/resource-policy keep" \
  test "$(q '.metadata.annotations | to_json(0)' "$TMP/one.yaml")" = '{"helm.sh/resource-policy":"keep"}'
check "R1 it carries the Blueprint's label" \
  test "$(q '.metadata.labels["catalyst.openova.io/blueprint"]' "$TMP/one.yaml")" = bp-virtual-machine
check "R1 no label or annotation of it names a provider, a region or a ring, in its key or its value" \
  test "$(q '[((.metadata.labels // {}) * (.metadata.annotations // {})) | to_entries | .[] | select((.key + " " + .value) | test("(?i)provider|region|ring|huawei|aws|azure|gcp|hetzner|kom4dc"))] | length' "$TMP/one.yaml")" = 0
check "R1 no field of it, at any depth, is a selector, a Composition, a region, a ring, a tier or an endpoint" \
  test "$(q '[.. | select(tag == "!!map") | keys | .[] | select(test("(?i)selector|composition|region|ring|tier|endpoint|provider|matchlabels"))] | length' "$TMP/one.yaml")" = 0

render "$TMP/open.yaml" --set-json "$APP" --set-json 'deletionProtection=false'
check "R2 deletionProtection false renders no annotation" test "$(q '.metadata | has("annotations")' "$TMP/open.yaml")" = false
check "R2 and the same spec" test "$(q '.spec | to_json(0)' "$TMP/open.yaml")" = "$(q '.spec | to_json(0)' "$TMP/one.yaml")"
render "$TMP/unset.yaml" --set-json "$APP" --set-json 'deletionProtection=null'
check "R2 deletionProtection removed from the values still protects the machine" \
  test "$(q '.metadata.annotations | to_json(0)' "$TMP/unset.yaml")" = '{"helm.sh/resource-policy":"keep"}'
render "$TMP/ring.yaml" --set-json "$APP" --set-json 'ring="canary"'
check "R2 ring canary adds the one label machines.openova.io/ring: canary" \
  test "$(q '.metadata.labels | to_entries | map(select(.key | test("ring"))) | from_entries | to_json(0)' "$TMP/ring.yaml")" = '{"machines.openova.io/ring":"canary"}'
check "R2 and the same spec and annotations" \
  test "$(q '[.spec, .metadata.annotations] | to_json(0)' "$TMP/ring.yaml")" = "$(q '[.spec, .metadata.annotations] | to_json(0)' "$TMP/one.yaml")"
check "R2 a ring that is no label value is refused by the values schema" \
  bash -c '! helm template rel "$0" --set-json "flavor=\"s6.large.2\"" --set-json "image=\"ubuntu-24.04\"" --set-json "ring=\"-canary\"" >/dev/null 2>&1' "$CHART"

render "$TMP/full.yaml" --set-json "$APP" --set-json 'stateless=true' --set-json 'powerState="Stopped"' \
  --set-json 'zone="me-east-215a"' --set-json 'rootDiskGiB=100.0' --set-json 'privateAddress="10.1.2.3"' \
  --set-json 'dataDisks=[{"name":"data","sizeGiB":10},{"name":"logs-2","sizeGiB":32768}]' \
  --set-json 'ingress=[{"protocol":"tcp","port":22,"from":"10.0.0.0/8"},{"protocol":"udp","port":65535,"from":"0.0.0.0/0"}]' \
  --set-json 'userDataSecretRef={"name":"boot.config","key":"cloud-config.yaml"}'
check "R3 every value lands in its place of the definition's shape" \
  test "$(q '.spec | to_json(0)' "$TMP/full.yaml")" = '{"dataDisks":[{"name":"data","sizeGiB":10},{"name":"logs-2","sizeGiB":32768}],"flavor":"s6.large.2","image":"ubuntu-24.04","network":{"ingress":[{"from":"10.0.0.0/8","port":22,"protocol":"tcp"},{"from":"0.0.0.0/0","port":65535,"protocol":"udp"}],"privateAddress":"10.1.2.3"},"powerState":"Stopped","rootDisk":{"sizeGiB":100},"stateless":true,"userDataSecretRef":{"key":"cloud-config.yaml","name":"boot.config"},"zone":"me-east-215a"}'
check "R3 sizes and ports are integers, a whole 100.0 too" \
  test "$(q '[.spec.rootDisk.sizeGiB, .spec.dataDisks[0].sizeGiB, .spec.dataDisks[1].sizeGiB, .spec.network.ingress[0].port, .spec.network.ingress[1].port] | .[] | tag' "$TMP/full.yaml" | sort -u)" = '!!int'
RI='{"refs":{"native":"img-0123/ubuntu:24.04@x"},"osFamily":"linux","osVersion":"24.04","arch":"x86_64","defaultUser":"ubuntu"}'
render "$TMP/resolved.yaml" --set-json "$APP" --set-json "resolvedImage=$RI"
check "R3 the image's catalogue entry, resolvedImage, lands beside the image as written" \
  test "$(q '.spec.resolvedImage | to_json(0)' "$TMP/resolved.yaml")" = '{"arch":"x86_64","defaultUser":"ubuntu","osFamily":"linux","osVersion":"24.04","refs":{"native":"img-0123/ubuntu:24.04@x"}}'
check "R3 and nothing else of the spec changes" \
  test "$(q '.spec | del(.resolvedImage) | to_json(0)' "$TMP/resolved.yaml")" = "$(q '.spec | to_json(0)' "$TMP/one.yaml")"
render "$TMP/edge.yaml" --set-json 'rootDiskGiB=1' --set-json "dataDisks=$(many 23 '{"name":"d%d","sizeGiB":1%d}')" \
  --set-json "ingress=$(many 64 '{"protocol":"tcp","port":%d,"from":"10.0.0.%d/32"}' | sed 's/"port":0,/"port":65535,/')" \
  --set-json "zone=\"${LONG:1}\"" --set-json "userDataSecretRef={\"name\":\"${LONGER:1}\",\"key\":\"${LONGER:1}\"}"
check "R3 the least system disk, 23 data disks and 64 rules render" \
  test "$(q '(.spec.rootDisk.sizeGiB | tostring) + " " + (.spec.dataDisks | length | tostring) + " " + (.spec.network.ingress | length | tostring)' "$TMP/edge.yaml")" = "1 23 64"
check "R3 a zone of 63 characters and a Secret name and key of 253 characters render" \
  test "$(q '(.spec.zone | length | tostring) + " " + (.spec.userDataSecretRef.name | length | tostring) + " " + (.spec.userDataSecretRef.key | length | tostring)' "$TMP/edge.yaml")" = "63 253 253"

render "$TMP/release.yaml"
check "R4 with no Application named in the values, the machine is named as the release" \
  test "$(q '.metadata.name' "$TMP/release.yaml")" = rel

helm template smoke "$CHART" --namespace smoke >"$TMP/none.yaml"
check "R5 a first render of the default values renders nothing" test "$(docs "$TMP/none.yaml")" = 0
upgrade() {  # upgrade <message> [helm flags]: helm template --is-upgrade of the default values is refused
  local msg=$1
  shift
  ! helm template rel "$CHART" --namespace acme --is-upgrade "$@" >/dev/null 2>"$TMP/err" &&
    grep -q -F -- "bp-virtual-machine: $msg" "$TMP/err"
}
NEVER='a machine needs both; empty values never upgrade an existing machine to nothing'
check "R5 an upgrade with neither a flavor nor an image is refused" upgrade "flavor \"\" and image \"\": $NEVER"
check "R5 an upgrade with both removed from the values is refused" upgrade "flavor \"\" and image \"\": $NEVER" \
  --set-json 'flavor=null' --set-json 'image=null'
check "R5 an upgrade with a flavor and no image is refused" upgrade "flavor \"s6.large.2\" and image \"\": $NEVER" --set-json 'flavor="s6.large.2"'
check "R5 an upgrade with an image and no flavor is refused" upgrade "flavor \"\" and image \"ubuntu-24.04\": $NEVER" --set-json 'image="ubuntu-24.04"'
render "$TMP/upgrade.yaml" --is-upgrade
check "R5 an upgrade with both renders the machine" test "$(docs "$TMP/upgrade.yaml") $(q '.kind' "$TMP/upgrade.yaml")" = "1 VirtualMachine"
# The release workflow renders each packaged chart with its defaults and no values file, and fails on a
# render error (.github/workflows/blueprint-release.yaml lines 651-657); a render under 5 lines passes
# there only with the annotation smoke-render-mode default-off. Run here as that workflow runs it.
NAME=$(yq '.name' "$CHART/Chart.yaml")
mkdir "$TMP/pkg"
helm package "$CHART" -d "$TMP/pkg" >/dev/null
API=gateway.networking.k8s.io/v1/GatewayClass,gateway.networking.k8s.io/v1/Gateway,gateway.networking.k8s.io/v1/HTTPRoute,gateway.networking.k8s.io/v1/GRPCRoute
API=$API,gateway.networking.k8s.io/v1/TLSRoute,gateway.networking.k8s.io/v1/ReferenceGrant,gateway.networking.k8s.io/v1/BackendTLSPolicy
smoke() {
  helm template "smoke-$NAME" "$TMP/pkg/$NAME-$(yq '.version' "$CHART/Chart.yaml").tgz" --namespace "smoke-$NAME" --api-versions "$API" \
    >"$TMP/smoke.yaml" && [ "$(wc -l <"$TMP/smoke.yaml")" -lt 5 ] && [ "$(docs "$TMP/smoke.yaml")" = 0 ]
}
check "R5 the release workflow's render of the packaged chart's defaults succeeds and renders nothing" smoke
check "R5 the chart is marked smoke-render-mode default-off, as that workflow needs for a render under 5 lines" \
  test "$(yq '.annotations["catalyst.openova.io/smoke-render-mode"]' "$CHART/Chart.yaml")" = default-off

check "R6 refuses a flavor without an image" refused 'flavor "s6.large.2" and image "": a machine needs both' --set-json 'image=""'
check "R6 refuses an image without a flavor" refused 'flavor "" and image "ubuntu-24.04": a machine needs both' --set-json 'flavor=""'
check "R6 refuses a flavor that is not a flavor name" refused 'flavor "S6_large" is not a flavor name' --set-json 'flavor="S6_large"'
check "R6 refuses a flavor longer than 63 characters" refused "flavor \"$LONG\" is not a flavor name" --set-json "flavor=\"$LONG\""
check "R6 refuses an image longer than 63 characters" refused "image \"$LONG\" is not a key of the image catalogue" --set-json "image=\"$LONG\""
check "R6 refuses a flavor that is not a string" refused 'flavor 5 is not a string' --set-json 'flavor=5'
check "R6 refuses an image that is not a catalogue key" refused 'image "Ubuntu 24" is not a key of the image catalogue' --set-json 'image="Ubuntu 24"'
check "R6 refuses an image key that starts with a hyphen" refused 'image "-ubuntu" is not a key of the image catalogue' --set-json 'image="-ubuntu"'
check "R6 refuses an image key that ends with a dot" refused 'image "ubuntu." is not a key of the image catalogue' --set-json 'image="ubuntu."'
check "R6 refuses an Application name that is not a DNS label" \
  refused "the machine's name \"Build_Box\" is not a DNS label of at most 63 characters" --set-json 'openova={"application":{"name":"Build_Box"}}'
check "R6 refuses stateless that is not a boolean" refused 'stateless yes is not true or false' --set-json 'stateless="yes"'
check "R6 refuses deletionProtection that is not a boolean" refused 'deletionProtection no is not true or false' --set-json 'deletionProtection="no"'
check "R6 refuses a power state other than Running and Stopped" refused 'powerState "Paused" is not Running or Stopped' --set-json 'powerState="Paused"'
check "R6 refuses a zone that is not a zone name" refused 'zone "-a" is not a zone name' --set-json 'zone="-a"'
check "R6 refuses a zone longer than 63 characters" refused "zone \"$LONG\" is not a zone name" --set-json "zone=\"$LONG\""
check "R6 refuses a zone that is not a string, 0 too" refused 'zone 0 is not a string' --set-json 'zone=0'
check "R6 refuses a system disk of 0 GiB" refused 'rootDiskGiB 0 is not a whole number from 1 to 1024' --set-json 'rootDiskGiB=0'
check "R6 refuses a system disk above 1024 GiB" refused 'rootDiskGiB 1025 is not a whole number from 1 to 1024' --set-json 'rootDiskGiB=1025'
check "R6 refuses a fractional system disk" refused 'rootDiskGiB 40.5 is not a whole number from 1 to 1024' --set-json 'rootDiskGiB=40.5'
check "R6 refuses a system disk size that is not a number" refused 'rootDiskGiB 40 is not a number' --set-json 'rootDiskGiB="40"'
check "R6 refuses data disks that are not a list" refused 'dataDisks is not a list' --set-json 'dataDisks="data"'
check "R6 refuses more than 23 data disks" refused 'dataDisks has 24 disks, more than 23' --set-json "dataDisks=$(many 24 '{"name":"d%d","sizeGiB":1%d}')"
check "R6 refuses a data disk that is not a map" refused 'dataDisks[0] is not a map' --set-json 'dataDisks=["data"]'
check "R6 refuses a data disk that is a list" refused 'dataDisks[0] is not a map' --set-json 'dataDisks=[[]]'
check "R6 refuses a data disk name with a capital" \
  refused 'dataDisks[0].name "Data" is not 1 to 15 lower-case letters, digits and dashes starting with a letter' --set-json 'dataDisks=[{"name":"Data","sizeGiB":10}]'
check "R6 refuses a data disk name of 16 characters" \
  refused 'dataDisks[0].name "abcdefghijklmnop" is not 1 to 15' --set-json 'dataDisks=[{"name":"abcdefghijklmnop","sizeGiB":10}]'
check "R6 refuses a second data disk of one name" \
  refused 'dataDisks[1].name "data" names a second disk' --set-json 'dataDisks=[{"name":"data","sizeGiB":10},{"name":"data","sizeGiB":20}]'
check "R6 refuses a data disk under 10 GiB" refused 'dataDisks[0].sizeGiB 9 is not a whole number from 10 to 32768' --set-json 'dataDisks=[{"name":"data","sizeGiB":9}]'
check "R6 refuses a data disk above 32768 GiB" refused 'dataDisks[0].sizeGiB 32769 is not a whole number from 10 to 32768' --set-json 'dataDisks=[{"name":"data","sizeGiB":32769}]'
check "R6 refuses a data disk with no size" refused 'dataDisks[0].sizeGiB <nil> is not a number' --set-json 'dataDisks=[{"name":"data"}]'
check "R6 refuses an address that is not IPv4" refused 'privateAddress "10.0.0.256" is not an IPv4 address' --set-json 'privateAddress="10.0.0.256"'
check "R6 refuses rules that are not a list" refused 'ingress is not a list' --set-json 'ingress="ssh"'
check "R6 refuses more than 64 rules" refused 'ingress has 65 rules, more than 64' \
  --set-json "ingress=$(many 65 '{"protocol":"tcp","port":1%d,"from":"10.0.0.%d/32"}')"
check "R6 refuses a rule that is not a map" refused 'ingress[0] is not a map' --set-json 'ingress=["ssh"]'
check "R6 refuses a rule that is a list" refused 'ingress[0] is not a map' --set-json 'ingress=[[]]'
check "R6 refuses a protocol other than tcp and udp" refused 'ingress[0].protocol "icmp" is not tcp or udp' --set-json 'ingress=[{"protocol":"icmp","port":1,"from":"10.0.0.0/8"}]'
check "R6 refuses port 0" refused 'ingress[0].port 0 is not a whole number from 1 to 65535' --set-json 'ingress=[{"protocol":"tcp","port":0,"from":"10.0.0.0/8"}]'
check "R6 refuses port 65536" refused 'ingress[0].port 65536 is not a whole number from 1 to 65535' --set-json 'ingress=[{"protocol":"tcp","port":65536,"from":"10.0.0.0/8"}]'
check "R6 refuses a source with no prefix length" refused 'ingress[0].from "10.0.0.0" is not an IPv4 CIDR' --set-json 'ingress=[{"protocol":"tcp","port":22,"from":"10.0.0.0"}]'
check "R6 refuses a prefix length of 33" refused 'ingress[0].from "10.0.0.0/33" is not an IPv4 CIDR' --set-json 'ingress=[{"protocol":"tcp","port":22,"from":"10.0.0.0/33"}]'
check "R6 refuses a second rule of one protocol, port and source" refused 'ingress[1] is a second rule tcp/22/10.0.0.0/8' \
  --set-json 'ingress=[{"protocol":"tcp","port":22,"from":"10.0.0.0/8"},{"protocol":"tcp","port":22,"from":"10.0.0.0/8"}]'
check "R6 refuses a start-up data reference that is not a map" refused 'userDataSecretRef is not a map' --set-json 'userDataSecretRef="boot"'
check "R6 refuses a Secret name with a capital" refused 'userDataSecretRef.name "Boot" is not a Secret name' --set-json 'userDataSecretRef={"name":"Boot","key":"k"}'
check "R6 refuses a Secret key with a blank" refused 'userDataSecretRef.key "a b" is not a Secret key' --set-json 'userDataSecretRef={"name":"boot","key":"a b"}'
check "R6 refuses a Secret name with no key" refused 'userDataSecretRef.key "" is not a Secret key' --set-json 'userDataSecretRef={"name":"boot"}'
check "R6 refuses a Secret name longer than 253 characters" refused "userDataSecretRef.name \"$LONGER\" is not a Secret name" \
  --set-json "userDataSecretRef={\"name\":\"$LONGER\",\"key\":\"k\"}"
check "R6 refuses a Secret key longer than 253 characters" refused "userDataSecretRef.key \"$LONGER\" is not a Secret key" \
  --set-json "userDataSecretRef={\"name\":\"boot\",\"key\":\"$LONGER\"}"
check "R6 refuses a catalogue entry with no image reference" refused 'resolvedImage.refs is not a map' --set-json 'resolvedImage={"osFamily":"linux"}'
check "R6 refuses an image reference with a blank" refused 'resolvedImage.refs.native "img 1" is not an image reference' \
  --set-json 'resolvedImage={"refs":{"native":"img 1"},"osFamily":"linux","osVersion":"24.04","arch":"x86_64","defaultUser":"ubuntu"}'
check "R6 refuses an image reference longer than 255 characters" refused "resolvedImage.refs.native \"aa$LONGER\" is not an image reference" \
  --set-json "resolvedImage={\"refs\":{\"native\":\"aa$LONGER\"},\"osFamily\":\"linux\",\"osVersion\":\"24.04\",\"arch\":\"x86_64\",\"defaultUser\":\"ubuntu\"}"
check "R6 refuses a catalogue entry with no default user" refused 'resolvedImage.defaultUser "" is not a name of at most 63 characters' \
  --set-json 'resolvedImage={"refs":{"native":"img-1"},"osFamily":"linux","osVersion":"24.04","arch":"x86_64"}'
check "R6 refuses an operating system family longer than 63 characters" refused "resolvedImage.osFamily \"$LONG\" is not a name of at most 63 characters" \
  --set-json "resolvedImage={\"refs\":{\"native\":\"img-1\"},\"osFamily\":\"$LONG\",\"osVersion\":\"24.04\",\"arch\":\"x86_64\",\"defaultUser\":\"ubuntu\"}"

# F  Every value the helper reads, each set to a falsy value of each kind (0, false, ""): a value that is
#    present is checked for its type and its rule; only an absent key takes the default. A row's message
#    is the refusal, or "renders" when the value is one the definition admits (then the spec is R1's).
render "$TMP/default.yaml"
while IFS='|' read -r at set m0 mfalse mempty; do
  for kind in 0 false '""'; do
    case $kind in 0) msg=$m0 ;; false) msg=$mfalse ;; *) msg=$mempty ;; esac
    # shellcheck disable=SC2059 # the row's --set-json value is a format with the falsy value as %s
    value=$(printf "$set" "$kind")
    if [ "$msg" = renders ]; then
      check "F $at $kind renders as the definition admits it" \
        test "$(render "$TMP/f.yaml" --set-json "$value" && q '.spec | to_json(0)' "$TMP/f.yaml")" = "$(q '.spec | to_json(0)' "$TMP/default.yaml")"
    else
      check "F $at $kind is refused: $msg" refused "$msg" --set-json "$value"
    fi
  done
done <<'ROWS'
flavor|flavor=%s|flavor 0 is not a string|flavor false is not a string|flavor "" and image "ubuntu-24.04": a machine needs both
image|image=%s|image 0 is not a string|image false is not a string|flavor "s6.large.2" and image "": a machine needs both
openova|openova=%s|openova 0 is not a map|openova false is not a map|openova  is not a map
openova.application|openova={"application":%s}|openova.application 0 is not a map|openova.application false is not a map|openova.application  is not a map
openova.application.name|openova={"application":{"name":%s}}|openova.application.name 0 is not a string|openova.application.name false is not a string|the machine's name "" is not a DNS label
stateless|stateless=%s|stateless 0 is not true or false|renders|stateless  is not true or false
deletionProtection|deletionProtection=%s|deletionProtection 0 is not true or false|renders|deletionProtection  is not true or false
powerState|powerState=%s|powerState 0 is not a string|powerState false is not a string|powerState "" is not Running or Stopped
zone|zone=%s|zone 0 is not a string|zone false is not a string|renders
rootDiskGiB|rootDiskGiB=%s|rootDiskGiB 0 is not a whole number from 1 to 1024|rootDiskGiB false is not a number|rootDiskGiB  is not a number
dataDisks|dataDisks=%s|dataDisks is not a list|dataDisks is not a list|dataDisks is not a list
dataDisks[]|dataDisks=[%s]|dataDisks[0] is not a map|dataDisks[0] is not a map|dataDisks[0] is not a map
dataDisks[].name|dataDisks=[{"name":%s,"sizeGiB":10}]|dataDisks[0].name 0 is not a string|dataDisks[0].name false is not a string|dataDisks[0].name "" is not 1 to 15
dataDisks[].sizeGiB|dataDisks=[{"name":"data","sizeGiB":%s}]|dataDisks[0].sizeGiB 0 is not a whole number from 10 to 32768|dataDisks[0].sizeGiB false is not a number|dataDisks[0].sizeGiB  is not a number
privateAddress|privateAddress=%s|privateAddress 0 is not a string|privateAddress false is not a string|renders
ingress|ingress=%s|ingress is not a list|ingress is not a list|ingress is not a list
ingress[]|ingress=[%s]|ingress[0] is not a map|ingress[0] is not a map|ingress[0] is not a map
ingress[].protocol|ingress=[{"protocol":%s,"port":22,"from":"10.0.0.0/8"}]|ingress[0].protocol 0 is not a string|ingress[0].protocol false is not a string|ingress[0].protocol "" is not tcp or udp
ingress[].port|ingress=[{"protocol":"tcp","port":%s,"from":"10.0.0.0/8"}]|ingress[0].port 0 is not a whole number from 1 to 65535|ingress[0].port false is not a number|ingress[0].port  is not a number
ingress[].from|ingress=[{"protocol":"tcp","port":22,"from":%s}]|ingress[0].from 0 is not a string|ingress[0].from false is not a string|ingress[0].from "" is not an IPv4 CIDR
userDataSecretRef|userDataSecretRef=%s|userDataSecretRef is not a map|userDataSecretRef is not a map|userDataSecretRef is not a map
userDataSecretRef.name|userDataSecretRef={"name":%s,"key":"k"}|userDataSecretRef.name 0 is not a string|userDataSecretRef.name false is not a string|userDataSecretRef.name "" is not a Secret name
userDataSecretRef.key|userDataSecretRef={"name":"boot","key":%s}|userDataSecretRef.key 0 is not a string|userDataSecretRef.key false is not a string|userDataSecretRef.key "" is not a Secret key
resolvedImage|resolvedImage=%s|resolvedImage is not a map|resolvedImage is not a map|resolvedImage is not a map
resolvedImage.refs|resolvedImage={"refs":%s}|resolvedImage.refs is not a map|resolvedImage.refs is not a map|resolvedImage.refs is not a map
resolvedImage.refs.native|resolvedImage={"refs":{"native":%s}}|resolvedImage.refs.native 0 is not a string|resolvedImage.refs.native false is not a string|resolvedImage.refs.native "" is not an image reference
resolvedImage.osFamily|resolvedImage={"refs":{"native":"img-1"},"osFamily":%s}|resolvedImage.osFamily 0 is not a string|resolvedImage.osFamily false is not a string|resolvedImage.osFamily "" is not a name of at most 63 characters
resolvedImage.osVersion|resolvedImage={"refs":{"native":"img-1"},"osFamily":"linux","osVersion":%s}|resolvedImage.osVersion 0 is not a string|resolvedImage.osVersion false is not a string|resolvedImage.osVersion "" is not a name of at most 63 characters
resolvedImage.arch|resolvedImage={"refs":{"native":"img-1"},"osFamily":"linux","osVersion":"24","arch":%s}|resolvedImage.arch 0 is not a string|resolvedImage.arch false is not a string|resolvedImage.arch "" is not a name of at most 63 characters
resolvedImage.defaultUser|resolvedImage={"refs":{"native":"img-1"},"osFamily":"linux","osVersion":"24","arch":"x86_64","defaultUser":%s}|resolvedImage.defaultUser 0 is not a string|resolvedImage.defaultUser false is not a string|resolvedImage.defaultUser "" is not a name of at most 63 characters
adoptCloudId|adoptCloudId=%s|adoptCloudId 0 is not a string|adoptCloudId false is not a string|renders
adoptObserveOnly|adoptObserveOnly=%s|adoptObserveOnly 0 is not true or false|renders|adoptObserveOnly  is not true or false
ROWS

# R8 Adoption: adoptCloudId names a running server the machine adopts. The spec carries it and
#    adoptObserveOnly, true unless set false; the machine carries machines.openova.io/adopted "true"; a
#    server only observed is never deleted with its Application, so deletionProtection false is refused.
render "$TMP/adopt.yaml" --set-json "$APP" --set-json 'adoptCloudId="srv-0123_a.b"'
check "R8 adoptCloudId lands in the spec with adoptObserveOnly true" \
  test "$(q '[.spec.adoptCloudId, .spec.adoptObserveOnly] | to_json(0)' "$TMP/adopt.yaml")" = '["srv-0123_a.b",true]'
check "R8 and nothing else of the spec changes" \
  test "$(q '.spec | del(.adoptCloudId) | del(.adoptObserveOnly) | to_json(0)' "$TMP/adopt.yaml")" = "$(q '.spec | to_json(0)' "$TMP/one.yaml")"
check "R8 the adopted machine carries machines.openova.io/adopted true beside keep" \
  test "$(q '.metadata.annotations | to_json(0)' "$TMP/adopt.yaml")" = '{"helm.sh/resource-policy":"keep","machines.openova.io/adopted":"true"}'
check "R8 a machine made new carries no adopted annotation and no adopt field" \
  test "$(q '[(.metadata.annotations | has("machines.openova.io/adopted")), (.spec | has("adoptCloudId")), (.spec | has("adoptObserveOnly"))] | to_json(0)' "$TMP/one.yaml")" = '[false,false,false]'
check "R8 deletionProtection false is refused while the adopted server is only observed" \
  refused 'deletionProtection false with adoptCloudId "srv-0123_a.b" and adoptObserveOnly true: a server only observed is kept when the Application goes' \
  --set-json 'adoptCloudId="srv-0123_a.b"' --set-json 'deletionProtection=false'
render "$TMP/promoted.yaml" --set-json "$APP" --set-json 'adoptCloudId="srv-0123_a.b"' --set-json 'adoptObserveOnly=false' --set-json 'deletionProtection=false'
check "R8 once promoted (adoptObserveOnly false) deletionProtection false renders, adopted and without keep" \
  test "$(q '[.spec.adoptObserveOnly, .metadata.annotations] | to_json(0)' "$TMP/promoted.yaml")" = '[false,{"machines.openova.io/adopted":"true"}]'
check "R8 refuses an adoptCloudId that starts with a hyphen" refused 'adoptCloudId "-srv" is not a cloud identifier' --set-json 'adoptCloudId="-srv"'
check "R8 refuses an adoptCloudId with a blank" refused 'adoptCloudId "srv 1" is not a cloud identifier' --set-json 'adoptCloudId="srv 1"'
check "R8 refuses an adoptCloudId longer than 128 characters" refused "adoptCloudId \"$LONGER\" is not a cloud identifier" --set-json "adoptCloudId=\"$LONGER\""
check "R8 a 128-character adoptCloudId renders" \
  test "$(render "$TMP/long.yaml" --set-json "adoptCloudId=\"${LONGER:126}\"" && q '.spec.adoptCloudId | length' "$TMP/long.yaml")" = 128

# The values the NodePort guard renders the chart with, as it renders it: no --namespace, so default.
helm template vm "$CHART" --include-crds -f "$CHART/ci/nodeport-render-values.yaml" >"$TMP/guard.yaml"
check "R7 the NodePort guard's values render one VirtualMachine, vm, in namespace default" \
  test "$(docs "$TMP/guard.yaml") $(q '.kind + " " + .metadata.name + " " + .metadata.namespace' "$TMP/guard.yaml")" = "1 VirtualMachine vm default"

echo "B  blueprint"
check "B1 the Blueprint's version is the chart's version and appVersion" \
  test "$(yq '.spec.version' "$BLUEPRINT") $(yq '.spec.version' "$BLUEPRINT")" = "$(yq '.version' "$CHART/Chart.yaml") $(yq '.appVersion' "$CHART/Chart.yaml")"
check "B1 it names this chart" test "$(yq '.metadata.name + " " + .spec.manifests.chart' "$BLUEPRINT")" = "$(yq '.name + " " + .name' "$CHART/Chart.yaml")"
check "B2 it is an infrastructure Blueprint that pins each Application to its region" \
  test "$(yq '.spec.class + " " + (.spec.regionPinned | tostring)' "$BLUEPRINT")" = "infrastructure true"
check "B2 a singleton only, in one region and in many" \
  test "$(yq '.spec.topology | to_json(0)' "$BLUEPRINT")" = '{"supported":["singleton"],"defaults":{"single-region":"singleton","multi-region":"singleton"}}'
check "B2 no tier, no placement list, no endpoint and no sharing" \
  test "$(yq '.spec | has("tier") or has("allowedPlacements") or has("endpoints") or has("shareable") or has("placementSchema")' "$BLUEPRINT")" = false
# Listed only once one named writer writes a machine's inputs into the Organization's namespace
# (docs/ledger/plan/found/INF-240.md line 5).
check "B2 it is unlisted, out of the catalogue a User picks from" test "$(yq '.spec.visibility' "$BLUEPRINT")" = unlisted
check "B3 the configSchema has exactly the values' keys" \
  test "$(yq '.spec.configSchema.properties | keys | .[]' "$BLUEPRINT" | sort | tr '\n' ' ')" = "$(yq 'keys | .[]' "$CHART/values.yaml" | sort | tr '\n' ' ')"
check "B3 it refuses any other key and requires a flavor and an image" \
  test "$(yq '(.spec.configSchema.additionalProperties | tostring) + " " + (.spec.configSchema.required | to_json(0))' "$BLUEPRINT")" = 'false ["flavor","image"]'
for key in $(yq '.spec.configSchema.properties | to_entries | .[] | select(.value | has("default")) | .key' "$BLUEPRINT"); do
  check "B3 the default of $key is the value of values.yaml" \
    test "$(yq ".spec.configSchema.properties.$key.default | to_json(0)" "$BLUEPRINT")" = "$(yq ".$key | to_json(0)" "$CHART/values.yaml")"
done
check "B3 every key but flavor and image has a default" \
  test "$(yq '[.spec.configSchema.properties | to_entries | .[] | select(.value | has("default") | not) | .key] | to_json(0)' "$BLUEPRINT")" = '["flavor","image"]'
# The console's install and edit routes check the values against this configSchema before any render,
# so an empty flavor or image, which R5 renders as nothing at a first render, comes only from a
# hand-written values file: both are required (above) and each one's pattern refuses "" (one empty line).
for key in flavor image; do
  check "B3 the configSchema's pattern of $key refuses an empty $key" \
    test "$(printf '\n' | grep -c -E -- "$(yq ".spec.configSchema.properties.$key.pattern" "$BLUEPRINT")")" = 0
done

# B4 The configSchema and the definition VirtualMachine cannot differ: each value's type, enum, pattern,
#    length, bound, item count, item fields, required list and default are the definition's field's.
#    What a schema alone cannot say is compared apart: rootDisk is required there and filled here by
#    rootDiskGiB's default; an absent userDataSecretRef is {} here, and its name and key go together as
#    the definition requires both; the definition's list-map keys refuse a second equal entry, which is
#    uniqueItems here only where the keys are the whole entry (ingress; a second disk name is refused
#    by the render, R6). Descriptions, the change rules and additionalProperties (the definition prunes
#    an unknown field, the configSchema refuses it) are not compared.
sed -e '/^{{/d' -e 's/{{[^}]*}}/x/g' "$CHART/../../crossplane-claims/chart/templates/xrds/virtualmachine.yaml" >"$TMP/xrd.yaml"
DEF='.spec.versions[0].schema.openAPIV3Schema.properties.spec'
NORM='del(.. | .description?) | del(.. | ."x-kubernetes-validations"?) | del(.. | ."x-kubernetes-list-type"?) | del(.. | ."x-kubernetes-list-map-keys"?) | del(.. | .additionalProperties?) | del(.. | .dependentRequired?) | del(.. | .uniqueItems?) | del(.. | ."x-catalyst-ui-hint"?) | sort_keys(..) | to_json(0)'
PAIRS="flavor:flavor image:image resolvedImage:resolvedImage stateless:stateless powerState:powerState zone:zone rootDiskGiB:rootDisk.properties.sizeGiB dataDisks:dataDisks privateAddress:network.properties.privateAddress ingress:network.properties.ingress userDataSecretRef:userDataSecretRef adoptCloudId:adoptCloudId adoptObserveOnly:adoptObserveOnly"
for pair in $PAIRS; do
  key=${pair%%:*} path=${pair#*:} drop=.
  case $key in rootDiskGiB) drop='del(.default)' ;; resolvedImage | userDataSecretRef) drop='del(.default) | del(.required)' ;; esac
  check "B4 $key has the rules of the definition's $path" \
    test "$(yq ".spec.configSchema.properties.$key | $drop | $NORM" "$BLUEPRINT")" = "$(yq "$DEF.properties.$path | $drop | $NORM" "$TMP/xrd.yaml")"
done
check "B4 every field of the definition is one of a value of the configSchema" \
  test "$(for pair in $PAIRS; do p=${pair#*:}; echo "${p%%.*}"; done | sort -u | tr '\n' ' ')" = "$(yq "$DEF.properties | keys | .[]" "$TMP/xrd.yaml" | sort | tr '\n' ' ')"
# resolvedImage is required by the definition and not by the configSchema: a User names the image and the
# install and edit routes write its catalogue entry (products/catalyst/bootstrap/api/internal/intent/machineimages.go).
check "B4 the configSchema requires what the definition requires, rootDisk filled by rootDiskGiB's default and resolvedImage by the routes" \
  test "$(yq '.spec.configSchema.required | sort | to_json(0)' "$BLUEPRINT")" = "$(yq "[$DEF.required[] | select(. != \"rootDisk\" and . != \"resolvedImage\")] | sort | to_json(0)" "$TMP/xrd.yaml")"
check "B4 resolvedImage is required by the definition, and {} in the values renders no resolvedImage" \
  test "$(yq "$DEF.required | contains([\"resolvedImage\"])" "$TMP/xrd.yaml") $(q '.spec | has("resolvedImage")' "$TMP/one.yaml")" = "true false"
# The install dialog validates the configSchema in the browser: a resolvedImage that required its fields
# would refuse its own default {} and block every install. The definition requires them, the routes fill them.
check "B4 the configSchema's resolvedImage requires no field, the definition's requires all five" \
  test "$(yq '.spec.configSchema.properties.resolvedImage | has("required")' "$BLUEPRINT") $(yq "$DEF.properties.resolvedImage.required | sort | to_json(0)" "$TMP/xrd.yaml")" = 'false ["arch","defaultUser","osFamily","osVersion","refs"]'
check "B4 the install dialog picks flavor and image from the profile and the catalogue and hides resolvedImage" \
  test "$(yq '[.spec.configSchema.properties.flavor, .spec.configSchema.properties.image, .spec.configSchema.properties.resolvedImage] | map(."x-catalyst-ui-hint") | to_json(0)' "$BLUEPRINT")" = '["machine-flavor","machine-image","hidden"]'
check "B4 rootDisk is required by the definition and rootDiskGiB has the default 40" \
  test "$(yq "$DEF.required | contains([\"rootDisk\"])" "$TMP/xrd.yaml") $(yq '.spec.configSchema.properties.rootDiskGiB.default' "$BLUEPRINT")" = "true 40"
REQ=$(yq "$DEF.properties.userDataSecretRef.required | sort | .[]" "$TMP/xrd.yaml")
WANT=$(for k in $REQ; do printf '%s:%s\n' "$k" "$(printf '%s\n' $REQ | grep -v -x -F "$k" | tr '\n' ',' | sed 's/,$//')"; done | sort | tr '\n' ' ')
check "B4 userDataSecretRef: each of the fields the definition requires needs the others, and {} is none" \
  test "$(yq '.spec.configSchema.properties.userDataSecretRef | (.default | to_json(0)) + " " + (.dependentRequired | to_entries | map(.key + ":" + (.value | sort | join(","))) | sort | join(" "))' "$BLUEPRINT") " = "{} $WANT"
for pair in dataDisks:dataDisks ingress:network.properties.ingress; do
  key=${pair%%:*} path=${pair#*:}
  whole=false
  if [ "$(yq "$DEF.properties.$path.\"x-kubernetes-list-map-keys\" | sort | to_json(0)" "$TMP/xrd.yaml")" = \
    "$(yq "$DEF.properties.$path.items.properties | keys | sort | to_json(0)" "$TMP/xrd.yaml")" ]; then whole=true; fi
  check "B4 $key is uniqueItems exactly when the definition's list-map keys are the whole entry" \
    test "$(yq ".spec.configSchema.properties.$key.uniqueItems // false" "$BLUEPRINT")" = "$whole"
done

if [ "$FAIL" -ne 0 ]; then
  echo "bp-virtual-machine chart test: FAIL"
  exit 1
fi
echo "bp-virtual-machine chart test: PASS"
