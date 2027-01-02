#!/usr/bin/env bash
# bp-network-policies: the object store's inner ports answer only to the object
# store itself and to the workloads named for them.
#
# SeaweedFS has one door for its callers, the S3 gateway on 8333, where each
# workload brings its own key. The filer (8888, gRPC 18888), the master (9333,
# gRPC 19333) and the volume servers (8080, gRPC 18080) are inner ports. The
# render with every allow file enforced must hold:
#   I1  allow-seaweedfs admits to the inner ports exactly its own namespace of
#       this region, the peer region's filer.sync pods on the filer, by their
#       pod label, and the probes of the node; no other peer, and none of
#       another namespace.
#   I2  allow-gitea lets no pod dial an inner port, also not one with the label
#       of the object storage mirror (off by default); its pods dial the S3
#       gateway.
#   I3  The S3 gateway admits every caller that is named for it: the full list
#       of the peers on 8333, and on that port alone.
#   I4  The label named in I1 is the one the chart of SeaweedFS puts on these
#       pods.
#   I5  No other allow object names the object store on an inner port.
# A rule without ports, or with a port range, counts for every port it covers.
#
# Usage: bash tests/object-store-inner-ports.sh [CHART_DIR]
# Needs: bash, helm, yq v4, jq. No cluster.
export KUBECONFIG=/dev/null
set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
SCRATCH="${TMPDIR:-/tmp}"
TMP="$(mktemp -d "$SCRATCH/np-object-store.XXXXXX")"
trap 'rm -rf "$TMP"' EXIT

fails=0
fail() { printf 'FAIL: %s\n' "$*"; fails=$((fails + 1)); }
pass() { printf 'ok   %s\n' "$*"; }

# Every allow file enforced, so that no object that names the store is missed.
namespaces=""
for f in "$CHART_DIR"/templates/allow/*.yaml; do
  namespaces="${namespaces:+$namespaces,}$(basename "$f" .yaml)"
done
if ! helm template np "$CHART_DIR" --skip-tests --set enabled=true \
    --set "enforcedNamespaces={$namespaces}" > "$TMP/all.yaml" 2> "$TMP/err"; then
  printf 'FAIL: the chart does not render with every allow file enforced: %s\n' "$(tail -3 "$TMP/err")"
  exit 1
fi
yq ea -o=json -I=0 '[select(.kind == "CiliumClusterwideNetworkPolicy")]' "$TMP/all.yaml" > "$TMP/all.json"

cat > "$TMP/lib.jq" <<'JQ'
def inner: [8888, 18888, 9333, 19333, 8080, 18080];
# The ports of $want that a rule covers: all of them when it names none.
def covered($want):
  if (.toPorts // []) == [] then $want | sort
  else [.toPorts[].ports[]
        | ((.port | tonumber? // 0)) as $p | (.endPort // $p) as $e
        | $want[] | select($p == 0 or (. >= $p and . <= $e))] | unique
  end;
def selector:
  ([(.matchLabels // {}) | to_entries[] | "\(.key)=\(.value)"] | sort)
  + ([(.matchExpressions // [])[] | "\(.key) \(.operator)\(if .values then " " + (.values | sort | join(",")) else "" end)"] | sort)
  | join(" ");
# One line per peer; a rule that names no peer admits every peer.
def peers($d):
  if $d == "in" then
    ((.fromEndpoints // [])[] | selector), ((.fromEntities // [])[] | "entity \(.)"),
    (del(.fromEndpoints, .fromEntities, .toPorts) | to_entries[] | "\(.key) \(.value | tostring)"),
    (if [keys[] | select(startswith("from"))] == [] then "every peer" else empty end)
  else
    ((.toEndpoints // [])[] | selector)
  end;
# An allow object holds spec, and specs beside it for the pods it names.
def rules($name; $d):
  .[] | select(.metadata.name == $name) | ([.spec // empty] + (.specs // []))[]
  | (.endpointSelector.matchLabels | to_entries | map("\(.key)=\(.value)") | sort | join(" ")) as $s
  | (if $d == "in" then .ingress else .egress end // [])[] | {subject: $s, rule: .};
JQ

ns() { printf 'io.kubernetes.pod.namespace=%s' "$1"; }

# same LABEL GOT WANT: the two lists of lines are equal.
same() {
  sort -u "$2" > "$2.s"; sort -u "$3" > "$3.s"
  if diff -u "$3.s" "$2.s" > "$TMP/diff"; then
    pass "$1"
  else
    fail "$1: < wanted, > rendered"
    grep -E '^[-+][^-+]' "$TMP/diff" | sed 's/^-/       </; s/^+/       >/'
  fi
}

sync="app.kubernetes.io/component=filer-sync"
cluster="io.cilium.k8s.policy.cluster Exists"

# I1 — the complete list of the peers admitted to an inner port.
jq -r -L "$TMP" 'include "lib"; rules("allow-seaweedfs"; "in") | .rule | covered(inner) as $p | select($p != [])
  | "\($p | map(tostring) | join(",")) from \(peers("in"))"' "$TMP/all.json" > "$TMP/i1.got"
{
  echo "8080,8888,9333,18080,18888,19333 from $(ns seaweedfs)"
  echo "8888,18888 from $sync $(ns seaweedfs) $cluster"
  echo "8080,8888,9333 from entity host"
} > "$TMP/i1.want"
same "I1 the inner ports admit the store's own pods, the peer region's filer.sync and the node's probes, and no other peer" "$TMP/i1.got" "$TMP/i1.want"

# I2 — no pod of namespace gitea dials an inner port.
jq -r -L "$TMP" 'include "lib"; rules("allow-gitea"; "out") | .subject as $s | .rule
  | covered(inner + [8333]) as $p | select($p != []) | peers("out") | select(test("namespace=seaweedfs"))
  | "\($s): \($p | map(tostring) | join(",")) to \(.)"' "$TMP/all.json" > "$TMP/i2.got"
{
  echo "$(ns gitea): 8333 to $(ns seaweedfs)"
  echo "cnpg.io/podRole=instance $(ns gitea): 8333 to $(ns seaweedfs)"
} > "$TMP/i2.want"
same "I2 no pod of namespace gitea dials an inner port; they dial the S3 gateway" "$TMP/i2.got" "$TMP/i2.want"

# I3 — the S3 gateway keeps every caller.
jq -r -L "$TMP" 'include "lib"; rules("allow-seaweedfs"; "in") | .rule | select(covered([8333]) != []) | peers("in")' \
  "$TMP/all.json" | sed 's/namespace=qa-.*$/namespace=qa-*/' > "$TMP/i3.got"
{
  ns seaweedfs; echo
  for n in machine-ops gitea harbor velero 'qa-*'; do ns "$n"; echo; done
  for n in shared-data powerdns powerdns-admin cnpg org-services chargeback ate-system ops-records notification; do
    echo "cnpg.io/podRole=instance $(ns "$n")"
  done
  # The readers of the Secret object-storage that dial this gateway where the
  # provider pack has no store of its cloud.
  echo "app.kubernetes.io/name=openbao-backup $(ns openbao)"
  echo "app.kubernetes.io/name=openbao-restore-drill $(ns openbao)"
  echo "$(ns crossplane-system) pkg.crossplane.io/provider=provider-opentofu"
  # The state of the infrastructure in that store: the cutover's two steps,
  # the two runs that renew the cloud's key and the watch of the clouds, and no
  # other Pod of catalyst.
  echo "cutover.openova.io/step=ownership-pivot $(ns catalyst)"
  echo "cutover.openova.io/step=parent-release $(ns catalyst)"
  echo "app.kubernetes.io/name=credential-rotation $(ns catalyst)"
  echo "app.kubernetes.io/name=cloud-key-replacement $(ns catalyst)"
  echo "app.kubernetes.io/name=cloud-watch $(ns catalyst)"
  echo "app.kubernetes.io/name=access-controller $(ns guacamole)"
  echo "app.kubernetes.io/name=access-frame-renderer $(ns guacamole)"
  echo "io.cilium.k8s.namespace.labels.openova.io/tier In corporate,org"
  echo "entity host"
} > "$TMP/i3.want"
same "I3 the S3 gateway admits every caller of the object store on 8333" "$TMP/i3.got" "$TMP/i3.want"

# I4 — the chart puts this label on these pods. The source is read, since the
# workload is off by default; the pod's labels stand deeper than the object's
# own.
platform="$(cd "$CHART_DIR/../.." && pwd)"
pod_label() { # FILE LABEL VALUE WHAT
  if [ ! -f "$1" ]; then fail "I4 $4: ${1#"$platform/"} is not in the tree"; return; fi
  if awk -v l="$2: $3" '
      /^[[:space:]]*template:[[:space:]]*$/ { pod = 1 }
      /^[[:space:]]*spec:[[:space:]]*$/ && pod { pod = 0 }
      pod { s = $0; gsub(/^[[:space:]]+|[[:space:]]+$/, "", s); if (s == l) found = 1 }
      END { exit !found }' "$1"; then
    pass "I4 $4 carries the label $2: $3"
  else
    fail "I4 $4 does not carry the label $2: $3 on its pod: the allow file names a pod nobody runs"
  fi
}
pod_label "$platform/seaweedfs/chart/templates/filer-sync.yaml" "${sync%%=*}" "${sync#*=}" "the filer.sync of SeaweedFS"

# I5 — no other object names the store on an inner port.
jq -r -L "$TMP" 'include "lib"; .[].metadata.name as $n | select($n | startswith("allow-"))
  | select($n != "allow-seaweedfs" and $n != "allow-gitea") | rules($n; "out") | .subject as $s | .rule
  | covered(inner) as $p | select($p != []) | peers("out") | select(test("namespace=seaweedfs"))
  | "\($n) (\($s)): \($p | map(tostring) | join(","))"' "$TMP/all.json" > "$TMP/i5.got"
if [ -s "$TMP/i5.got" ]; then
  fail "I5 other allow objects name the object store on an inner port:"
  sed 's/^/       /' "$TMP/i5.got"
else
  pass "I5 no other allow object names the object store on an inner port"
fi

if [ "$fails" -gt 0 ]; then
  printf '\n%d check(s) failed: an inner port of the object store is open to more than the workloads named for it, or a caller lost the S3 gateway\n' "$fails"
  exit 1
fi
printf '\nall checks passed\n'
