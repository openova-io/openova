#!/usr/bin/env bash
# bp-seaweedfs: each reader of the store asks for the key of its own bucket, and the store's own login
# stays in the store's namespace (SEC-643, INF-645, INF-646).
#
# The reflector fills a Secret that asks for a copy (`reflects`) only when the source allows the
# namespace of that Secret. This test renders the store and the Secret of every chart of the repository
# that asks the store for a key, and judges each pair as the reflector does: the list is split at each
# comma, an entry must match the whole name, and a list without an entry admits every name.
#
#   R1  the store's own login carries no mark of the reflector, in no render of the store
#   R2  each chart that asks names the Secret of its own bucket, and may ask for it from the namespace
#       it runs in (an Organization's namespace is its slug)
#   R3  no namespace of the kit may ask for the key of the Organizations' bucket, and no Organization
#       for another key
#   R4  no chart and no file of the kit outside the store names the store's own login: a workload
#       elsewhere can neither mount it, nor read it, nor ask for it
#   R5  a chart that asks the store for a key and has no case here fails
#   R6  the judgement can fail: an offer, a mount, a request and a right are each found
#   R7  the store's own chart gives a right to accounts of the store's namespace alone, so that no
#       account of another namespace can read the login through it
#
# Usage: bash tests/s3-secret-readers.sh [CHART_DIR]
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
REPO="$(cd "$CHART_DIR/../../.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
MARK=reflector.v1.k8s.emberstack.com
OWN=http://seaweedfs-s3.seaweedfs.svc.cluster.local:8333

fails=0
judge() { # <text> <command...>
  local text="$1"
  shift
  if "$@"; then echo "  PASS  $text"; else echo "  FAIL  $text"; fails=$((fails + 1)); fi
}

allows() { # <list> <namespace>
  local entry entries=()
  IFS=, read -r -a entries <<< "$1"
  [ "${#entries[@]}" -gt 0 ] || return 0
  for entry in "${entries[@]}"; do
    if grep -qxP -- "$entry" <<< "$2"; then return 0; fi
  done
  return 1
}
refuses() { ! allows "$@"; }
not() { ! "$@"; }

# The store: beside a store outside the cluster, as the platform's store, and under another release name.
helm template seaweedfs "$CHART_DIR" --namespace seaweedfs > "$TMP/beside.yaml"
helm template seaweedfs "$CHART_DIR" --namespace seaweedfs --set "purposeKeys.platformEndpoint=$OWN" > "$TMP/own.yaml"
helm template store "$CHART_DIR" --namespace seaweedfs > "$TMP/renamed.yaml"
offers() { # <render>: the marks of the reflector on the store's own login
  yq ea -N -r 'select(.kind == "Secret" and (.metadata.name | test("-s3-secret$"))) | .metadata.annotations // {} | keys | .[] | select(test("emberstack"))' "$1"
}
quiet() { [ -z "$(offers "$1")" ]; }
for r in beside own renamed; do
  judge "R1 $r: the store has its own login" [ "$(yq ea -N -r 'select(.kind == "Secret" and (.metadata.name | test("-s3-secret$"))) | .kind' "$TMP/$r.yaml")" = Secret ]
  judge "R1 $r: it stays in the store's namespace" quiet "$TMP/$r.yaml"
done
helm template seaweedfs "$CHART_DIR" --namespace seaweedfs \
  --set-string 'seaweedfs.s3.secretAnnotations.reflector\.v1\.k8s\.emberstack\.com/reflection-allowed=true' > "$TMP/offer.yaml"
judge "R6 an offer is found" not quiet "$TMP/offer.yaml"

# Whom the store's own chart gives a right: every subject of its bindings that is no account of the
# store's namespace, a user and a group among them.
strangers() { # <render>
  yq e -N -r 'select(.kind == "RoleBinding" or .kind == "ClusterRoleBinding") | .metadata.name as $b | .subjects[] |
    select(.kind != "ServiceAccount" or .namespace != "seaweedfs") | $b + ":" + .kind + "/" + .name' "$1"
}
alone() { [ -z "$(strangers "$1")" ]; }
for r in beside own renamed; do
  judge "R7 $r: the chart gives rights" grep -q '^kind: ClusterRoleBinding$' "$TMP/$r.yaml"
  judge "R7 $r: and to accounts of the store's namespace alone: $(strangers "$TMP/$r.yaml" | tr '\n' ' ')" alone "$TMP/$r.yaml"
done
mkdir "$TMP/right"
cp -R "$CHART_DIR/." "$TMP/right/"
cat > "$TMP/right/templates/right.yaml" <<'YAML'
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: {name: reader, namespace: seaweedfs}
rules: [{apiGroups: [""], resources: [secrets], resourceNames: [seaweedfs-s3-secret], verbs: [get]}]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: reader, namespace: seaweedfs}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: reader}
subjects: [{kind: ServiceAccount, name: reader, namespace: elsewhere}, {kind: Group, name: readers}]
YAML
helm template seaweedfs "$TMP/right" --namespace seaweedfs > "$TMP/right.yaml"
judge "R6 a right for an account of another namespace and for a group is found" \
  [ "$(strangers "$TMP/right.yaml" | tr '\n' ' ')" = "reader:ServiceAccount/reader reader:Group/readers " ]

# The namespaces that may ask for the key of a bucket.
list_of() { # <purpose or application bucket>
  NAME="object-storage-$1" KEY="$MARK/reflection-allowed-namespaces" yq ea -N -r \
    'select(.kind == "ExternalSecret" and .spec.target.name == strenv(NAME)) | .spec.target.template.metadata.annotations[strenv(KEY)]' "$TMP/own.yaml"
}

# A reader's own template, helpers and values, in a chart without dependencies:
# nothing is downloaded, and nothing else of that chart is judged here.
reader() { # <template> <release namespace> <bucket> [helm args]
  local template="$1" ns="$2" bucket="$3" chart="${1%%/templates/*}"
  local from="$REPO/$chart" to="$TMP/$chart" list
  shift 3
  mkdir -p "$to/templates"
  printf 'apiVersion: v2\nname: reader\nversion: 0.0.0\n' > "$to/Chart.yaml"
  cp "$from/values.yaml" "$to/values.yaml"
  find "$from/templates" "$REPO/platform/topology-lib/chart/templates" -maxdepth 1 -name '_*.tpl' -exec cp {} "$to/templates/" \;
  cp "$REPO/$template" "$to/templates/"
  helm template reader "$to" --namespace "$ns" "$@" > "$TMP/reader.yaml"
  list="$(list_of "$bucket")"
  judge "R2 $chart in $ns asks for the key of $bucket" [ "$(KEY="$MARK/reflects" yq -N 'select(.kind == "Secret" and (.metadata.annotations | has(strenv(KEY)))) | .metadata.annotations[strenv(KEY)]' "$TMP/reader.yaml")" = "seaweedfs/object-storage-$bucket" ]
  judge "R2 the store names who may ask for $bucket" [ -n "$list" ]
  judge "R2 a reader in the namespace $ns gets it" allows "$list" "$ns"
  judge "R6 with another list the reader in $ns is refused" refuses nobody "$ns"
}
reader platform/gitea/chart/templates/objectstorage-secret.yaml gitea gitea-blobs --set objectStorage.enabled=true
for slug in acme a1-b2 org-0a1b2c3d-4e5f-6789-abcd-ef0123456789 gitea-team; do
  reader platform/wordpress-tenant/chart/templates/media-s3-secret.yaml "$slug" replicated
done

# The kit's namespaces, as its placement table names them.
namespaces="$(grep -oP '^[^#]*\bnamespace:\s*"?\K[a-z0-9][a-z0-9-]*' "$REPO/clusters/_template/bootstrap-kit/placement.yaml" | sort -u)"
judge "R3 the kit names its namespaces" [ "$(wc -w <<< "$namespaces")" -gt 20 ]
taken=""
for ns in $namespaces default kube-system openbao; do
  if allows "$(list_of replicated)" "$ns"; then taken="$taken $ns"; fi
done
judge "R3 no namespace of the platform may ask for the key of the Organizations' bucket:$taken" [ -z "$taken" ]
for b in $(yq ea -N -r 'select(.kind == "ExternalSecret") | .spec.target.name | sub("^object-storage-", "")' "$TMP/own.yaml"); do
  [ "$b" = replicated ] || judge "R3 the namespace of an Organization may not ask for $b" refuses "$(list_of "$b")" acme
done

# Who names the store's own login outside the store. A comment names it freely, and so does a list of
# findings; everything else is a mount, a read, a request or a right.
named() { # <root>: <file>:<line> of each place
  { grep -rnE 'seaweedfs-s3-secret' --include='*.yaml' --include='*.yml' --include='*.tpl' --include='*.tf' --include='*.tftpl' --include='*.json' --include='*.sh' --include='*.go' \
      "$1/platform" "$1/products" "$1/clusters" "$1/infra" "$1/core" 2>/dev/null || true; } |
    { grep -vE '^[^:]*/(tests|e2e|node_modules)/|^[^:]*_test\.go:' || true; } |
    { grep -vF "$1/platform/seaweedfs/" || true; } |
    { grep -vE '^[^:]+:[0-9]+:\s*(#|//)' || true; } | sed "s#^$1/##" | cut -d: -f1,2 | sort
}
found="$(named "$REPO" | tr '\n' ' ')"
judge "R4 nothing outside the store names its own login: $found" [ -z "$found" ]
mkdir -p "$TMP/tree/platform/one/chart/templates" "$TMP/tree/clusters/_template"
printf 'volumes:\n  # seaweedfs-s3-secret is not for this Pod\n  - secret:\n      secretName: seaweedfs-s3-secret\n' > "$TMP/tree/platform/one/chart/templates/pod.yaml"
printf '    reflector.v1.k8s.emberstack.com/reflects: seaweedfs/seaweedfs-s3-secret\n' > "$TMP/tree/clusters/_template/copy.yaml"
judge "R6 a mount and a request elsewhere are found, a comment is none" \
  [ "$(named "$TMP/tree" | tr '\n' ' ')" = "clusters/_template/copy.yaml:1 platform/one/chart/templates/pod.yaml:4 " ]

# The Blueprints whose chart asks the reflector for a copy of a Secret of the store.
asking=""
for chart in "$REPO"/platform/*/chart "$REPO"/products/*/chart; do
  if grep -rqE '^[^#]*emberstack\.com/reflects' "$chart/templates" 2>/dev/null &&
     grep -rqE '^[^#]*object-storage-[a-z%]' "$chart/templates" "$chart/values.yaml" 2>/dev/null; then
    asking="$asking $(basename "$(dirname "$chart")")"
  fi
done
judge "R5 the charts that ask are the ones judged here:$asking" [ "$asking" = " gitea wordpress-tenant" ]

[ "$fails" -eq 0 ] || { echo "s3-secret-readers: $fails case(s) failed"; exit 1; }
echo "s3-secret-readers: all cases passed"
