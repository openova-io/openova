#!/usr/bin/env bash
# bp-seaweedfs: who may copy the object store's login (SEC-643).
#
# The reflector fills a Secret that asks for a copy (`reflects`) only when the
# source allows the namespace of that Secret. This test renders the source and
# the Secret of every chart of the repository that asks for it, and judges each
# pair as the reflector does: the list is split at each comma, an entry must
# match the whole name, and a list without an entry admits every name.
#
#   R1  the source allows copies and names the namespaces that may ask
#   R2  each chart that asks finds the login from the namespace it runs in
#       (an Organization's namespace is its slug)
#   R3  a namespace of the platform that does not ask is refused (the guard
#       scripts/check-reflector-scope.sh judges every namespace of the kit)
#   R4  a chart that asks for the login and has no case here fails
#   R5  the judgement can fail: with another list each reader is refused
#
# Usage: bash tests/s3-secret-readers.sh [CHART_DIR]
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
REPO="$(cd "$CHART_DIR/../../.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
MARK=reflector.v1.k8s.emberstack.com

fails=0
judge() { # <text> <command...>
  local text="$1"
  shift
  if "$@"; then echo "  PASS  $text"; else echo "  FAIL  $text"; fails=$((fails + 1)); fi
}

# The value of an annotation of the Secrets of a render that carry it.
annotation() { # <render> <annotation>
  KEY="$MARK/$2" yq -N 'select(.kind == "Secret" and (.metadata.annotations | has(strenv(KEY)))) | .metadata.annotations[strenv(KEY)]' "$1"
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

# A reader's own template, helpers and values, in a chart without dependencies:
# nothing is downloaded, and nothing else of that chart is judged here.
reader() { # <template> <release namespace> [helm args]
  local template="$1" ns="$2" chart="${1%%/templates/*}"
  local from="$REPO/$chart" to="$TMP/$chart"
  shift 2
  mkdir -p "$to/templates"
  printf 'apiVersion: v2\nname: reader\nversion: 0.0.0\n' > "$to/Chart.yaml"
  cp "$from/values.yaml" "$to/values.yaml"
  find "$from/templates" "$REPO/platform/topology-lib/chart/templates" -maxdepth 1 -name '_*.tpl' -exec cp {} "$to/templates/" \;
  cp "$REPO/$template" "$to/templates/"
  helm template reader "$to" --namespace "$ns" "$@" > "$TMP/reader.yaml"
  judge "R2 $chart in $ns asks for the login" [ "$(annotation "$TMP/reader.yaml" reflects)" = seaweedfs/seaweedfs-s3-secret ]
  judge "R2 a reader in the namespace $ns finds the login" allows "$list" "$ns"
  judge "R5 with another list the reader in $ns is refused" refuses nobody "$ns"
}

helm template seaweedfs "$CHART_DIR" --namespace seaweedfs > "$TMP/source.yaml"
list="$(annotation "$TMP/source.yaml" reflection-allowed-namespaces)"
judge "R1 the source allows copies" [ "$(annotation "$TMP/source.yaml" reflection-allowed)" = true ]
judge "R1 the source names who may ask" [ -n "$list" ]

reader platform/gitea/chart/templates/objectstorage-secret.yaml gitea --set objectStorage.enabled=true
for slug in acme a1-b2 org-0a1b2c3d-4e5f-6789-abcd-ef0123456789 gitea-team; do
  reader platform/wordpress-tenant/chart/templates/media-s3-secret.yaml "$slug"
done

for ns in catalyst-system default harbor kube-system openbao; do
  judge "R3 the platform's namespace $ns may not ask" refuses "$list" "$ns"
done

# The Blueprints whose chart asks the reflector for a copy and names the login.
asking=""
for chart in "$REPO"/platform/*/chart "$REPO"/products/*/chart; do
  if grep -rqE '^[^#]*emberstack\.com/reflects' "$chart/templates" 2>/dev/null &&
     grep -rqE '^[^#]*seaweedfs-s3-secret' "$chart/templates" "$chart/values.yaml" 2>/dev/null; then
    asking="$asking $(basename "$(dirname "$chart")")"
  fi
done
judge "R4 the charts that ask are the ones judged here:$asking" [ "$asking" = " gitea wordpress-tenant" ]

[ "$fails" -eq 0 ] || { echo "s3-secret-readers: $fails case(s) failed"; exit 1; }
echo "s3-secret-readers: all cases passed"
