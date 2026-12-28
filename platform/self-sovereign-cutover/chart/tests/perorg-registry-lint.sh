#!/usr/bin/env bash
# perorg-registry-lint.sh — the last cutover step accepts the vCluster release
# the organization-controller writes after the registry switch, and still
# refuses a release that names the origin's registry.
#
# The release is the controller's own: the file its unit test compares with
# what it renders (core/controllers/organization/internal/gitops/testdata/
# vcluster-local-registry.yaml). The lint is taken from the rendered Job, with
# the hosts the Job gives it, and runs against a stub kubectl.
#
#   1. the controller's release of a switched Sovereign passes, and it was read
#   2. the same release with the origin's host fails and is named
#   3. so does one Application release whose global.imageRegistry names it
#   4. a release outside every Organization is not this lint's
#   5. a listing that fails is a failure, never a pass
#
# helm, yq and jq only.
set -euo pipefail

CHART_DIR="$(cd "$(dirname "$0")/.." && pwd)"
REPO_ROOT="$(cd "$CHART_DIR/../../.." && pwd)"
RELEASE="$REPO_ROOT/core/controllers/organization/internal/gitops/testdata/vcluster-local-registry.yaml"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

helm template ssc "$CHART_DIR" --set sovereign.fqdn=sovereign.example > "$TMP/render.yaml"
awk '/^ *run_perorg_hr_values_registry_lint\(\) \{/,/^ *\}$/' "$TMP/render.yaml" | sed 's/^ *//' > "$TMP/fn.sh"
# A nested function in the lint would cut the extraction short.
if ! grep -q '^return 0$' "$TMP/fn.sh" || ! grep -q 'PERORG-MOTHERSHIP-REGISTRY' "$TMP/fn.sh"; then
  echo "FAIL: run_perorg_hr_values_registry_lint could not be read whole from the rendered Job" >&2
  exit 1
fi
# The Job is text inside a ConfigMap: its environment is read by line.
HOSTS="$(sed -n '/- name: PERORG_HR_MOTHERSHIP_HOSTS$/{n;s/^ *value: "\(.*\)"$/\1/p;}' "$TMP/render.yaml" | sort -u)"
ORIGIN="${HOSTS%% *}"
if [ -z "$ORIGIN" ]; then
  echo "FAIL: the rendered Job gives the lint no origin host: it would refuse nothing" >&2
  exit 1
fi

mkdir -p "$TMP/bin" "$TMP/work"
cat > "$TMP/bin/kubectl" <<'STUB'
#!/usr/bin/env bash
case "$*" in
  "get namespaces -l openova.io/organization "*) echo acme ;;
  "get helmreleases.helm.toolkit.fluxcd.io -A "*)
    [ -f "$STUB_ROWS" ] || { echo "error: Unauthorized" >&2; exit 1; }
    cat "$STUB_ROWS" ;;
  *) echo "unexpected: kubectl $*" >&2; exit 1 ;;
esac
STUB
chmod +x "$TMP/bin/kubectl"

# row <namespace> <release name> <organization label> <values JSON>
row() { printf '%s|%s|%s|%s\n' "$1" "$2" "$3" "$4" >> "$TMP/rows"; }
# lint <PASS or FAIL> <text the output must hold> <what>
lint() {
  local want="$1" text="$2" what="$3" got=PASS
  (
    export PATH="$TMP/bin:$PATH" STUB_ROWS="$TMP/rows" WORK_DIR="$TMP/work"
    export PERORG_HR_MOTHERSHIP_HOSTS="$HOSTS" PERORG_HR_ALLOW_RELEASES=""
    # shellcheck disable=SC1091
    . "$TMP/fn.sh"
    run_perorg_hr_values_registry_lint primary ""
  ) > "$TMP/out" 2>&1 || got=FAIL
  if [ "$got" != "$want" ] || ! grep -qF -- "$text" "$TMP/out"; then
    echo "FAIL: $what: the lint says $got, want $want with '$text':"
    cat "$TMP/out"
    exit 1
  fi
  echo "  ok: $what ($got)"
  rm -f "$TMP/rows"
}

yq -o=json -I=0 'select(.kind == "HelmRelease")' "$RELEASE" > "$TMP/release.json"
NS="$(jq -r '.metadata.namespace' "$TMP/release.json")"
NAME="$(jq -r '.metadata.name' "$TMP/release.json")"
LABEL="$(jq -r '.metadata.labels["openova.io/organization"] // ""' "$TMP/release.json")"
VALUES="$(jq -c '.spec.values' "$TMP/release.json")"
LOCAL="$(jq -r '.spec.values.vcluster.controlPlane.statefulSet.image.registry' "$TMP/release.json")"
case "$LOCAL" in
  registry.*) ;;
  *) echo "FAIL: the release names no registry of the Sovereign ('$LOCAL')" >&2; exit 1 ;;
esac

echo "[perorg-registry-lint] origin hosts of the Job: $HOSTS"
row flux-system bp-cilium "" '{}'
row "$NS" "$NAME" "$LABEL" "$VALUES"
lint PASS "1 per-Organization HelmRelease(s) examined out of 2" "the controller's release after the switch"

row flux-system bp-cilium "" '{}'
row "$NS" "$NAME" "$LABEL" "${VALUES//$LOCAL/$ORIGIN}"
lint FAIL "PERORG-MOTHERSHIP-REGISTRY [primary] $NS/$NAME (host:$ORIGIN)" "the same release with the origin's registry"

row "$NS" "$NAME" "$LABEL" "$VALUES"
row acme site acme "{\"global\":{\"imageRegistry\":\"$ORIGIN/proxy-dockerhub\"}}"
lint FAIL "PERORG-MOTHERSHIP-REGISTRY [primary] acme/site (host:$ORIGIN)" "an Application's release with the origin's registry"

row flux-system bp-other "" "{\"image\":\"$ORIGIN/x\"}"
lint PASS "0 per-Organization HelmRelease(s) examined out of 1" "a release outside every Organization"

lint FAIL "cannot enumerate helmreleases" "a listing that fails"
echo "perorg-registry-lint: PASS"
