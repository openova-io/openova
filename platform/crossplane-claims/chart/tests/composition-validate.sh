#!/usr/bin/env bash
# bp-crossplane-claims Composition validation gate (issue #240).
#
# This is the chart-level lint+template+kubectl-dry-run pass that runs
# against every render of bp-crossplane-claims' templates/xrds +
# templates/crds directory tree. The XRDs are NodePool (contract C6,
# CLD-175), VirtualMachine (contract C6, INF-230), VirtualMachineSnapshot
# (contract C6, INF-470), ObjectBucket (contract C6, CLD-221),
# PostgresInstance (contract C6, SVC-330) and
# WebApplicationFirewall, and the default render ships no Composition: every
# Composition is the provider overlay's
# (clusters/_template/providers/<pack>/compositions/). SOV-450 deleted the
# read-only adoption kind XCloudAdoption and its Composition
# opentofu-cloud-adoption; Case 3 proves that neither renders. CLD-023 deleted the six
# Hetzner-only day-2 kinds (RegionClaim, ClusterClaim, NodePoolClaim,
# LoadBalancerClaim, PeeringClaim, NodeActionClaim), their Compositions and
# their fixtures; Case 3e proves that none of them renders.
#
# Sovereign IAM access plane (UserAccess — issue #322): as of Refs #4773
# UserAccess is a PLAIN CustomResourceDefinition (templates/crds/
# useraccess.yaml), NOT a Crossplane XRD/Claim. The old XRD's
# `claimNames: {kind: UserAccess}` spawned XUserAccess composites that
# could never bind (the legacy Composition was retired by default,
# PR #1309 / Fix #71) — an unbounded leak. The XRD + the legacy
# Composition are removed; the canonical realization is the in-cluster
# catalyst-useraccess-controller.
#
# Verifies, in order:
#   1. `helm template` renders without error (no Go-template breakage).
#   2. The render contains exactly 6 XRDs (NodePool, VirtualMachine,
#      VirtualMachineSnapshot, ObjectBucket, PostgresInstance,
#      WebApplicationFirewall) — UserAccess is NO LONGER an XRD and
#      XCloudAdoption is deleted (SOV-450).
#   2e. WebApplicationFirewall's default Composition is defaults.waf
#      (waf-coraza unless a Sovereign sets waf-native), and an empty or
#      non-DNS value refuses the render with a sentence (NET-257).
#   2b. NodePool's default Composition is defaults.nodepool, ObjectBucket's
#      is defaults.objectbucket, PostgresInstance's is
#      defaults.postgresinstance and VirtualMachineSnapshot's is
#      defaults.virtualmachinesnapshot, and a value that is empty or not a
#      DNS label refuses the render with a sentence.
#   2c. The same for VirtualMachine and defaults.virtualmachine.
#   2d. The overlay's Composition postgresinstance-native validates against
#      the PostgresInstance definition: its kind and default, every field of
#      spec read, every field of status written from an output of the module,
#      and the keys of status.databases[] are those of the module's output.
#      (The Go test TestSnapshotCompositions of
#      products/catalyst/bootstrap/api/internal/cloudprofile does the same for
#      each pack's Composition of VirtualMachineSnapshot.)
#   3. The render contains no Composition at all: not the deleted
#      opentofu-cloud-adoption (SOV-450), not a useraccess one (removed
#      Refs #4773).
#   3e. None of the six deleted day-2 kinds renders (CLD-023).
#   3d. UserAccess ships as a plain namespaced CRD and NO XUserAccess
#      composite type is rendered anywhere.
#   3c. No Kyverno policy renders: useraccess-boundary is a policy of
#      platform/kyverno-policies/chart since CMP-086.
#   4. Each expected claim/CR kind is present in the render.
#   5. Each XRC sample fixture under tests/fixtures/ refers to a kind that
#      matches one of the rendered XRDs / CRDs.
#
# Usage: bash tests/composition-validate.sh [CHART_DIR]
#
# Per docs/INVIOLABLE-PRINCIPLES.md #2 every gate is non-negotiable —
# `set -euo pipefail` ensures one failure aborts the whole run.

set -euo pipefail

# Resolve CHART_DIR to an ABSOLUTE path BEFORE the cd below — otherwise
# CI invokes us with the relative path `platform/crossplane/chart` and
# every later `"$CHART_DIR/<sub>"` reference (notably FIXTURE_DIR) ends
# up pointing into a non-existent path because we've already chdir'd
# into the chart dir.
CHART_DIR_INPUT="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
CHART_DIR="$(cd "$CHART_DIR_INPUT" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

cd "$CHART_DIR"

# Skip dep build if charts/ is already vendored (CI populates it before
# this step runs; same pattern as observability-toggle.sh).
if [ ! -d charts ] || [ -z "$(ls -A charts 2>/dev/null)" ]; then
  helm dependency build >/dev/null
fi

echo "[composition-validate] Case 1: chart renders cleanly"
# --skip-tests: the function test (templates/tests/function-test.yaml) renders
# its own ClusterRole; the counts below judge the objects the chart installs.
helm template smoke-cp . --skip-tests > "$TMP/render.yaml" 2> "$TMP/render.err" || {
  echo "FAIL: helm template failed:" >&2
  cat "$TMP/render.err" >&2
  exit 1
}
echo "  PASS"

echo "[composition-validate] Case 2: render contains 6 XRDs"
# NodePool (contract C6, CLD-175), VirtualMachine (contract C6, INF-230),
# VirtualMachineSnapshot (contract C6, INF-470), ObjectBucket (contract C6,
# CLD-221), PostgresInstance (contract C6, SVC-330) and
# WebApplicationFirewall. The read-only adoption kind
# XCloudAdoption is deleted (SOV-450). UserAccess is NO LONGER an XRD —
# it is a plain CRD (Refs #4773) so it never spawns an XUserAccess composite.
XRD_COUNT="$(grep -c '^kind: CompositeResourceDefinition$' "$TMP/render.yaml" || true)"
if [ "$XRD_COUNT" -ne 6 ]; then
  echo "FAIL: expected 6 XRDs, found $XRD_COUNT" >&2
  grep -E '^(kind|  name): ' "$TMP/render.yaml" | sed -n '1,40p' >&2
  exit 1
fi
if grep -q '^  name: xcloudadoptions.compose.openova.io$' "$TMP/render.yaml"; then
  echo "FAIL: the deleted XRD xcloudadoptions.compose.openova.io renders (SOV-450)" >&2
  exit 1
fi
for name in nodepools.compose.openova.io virtualmachines.compose.openova.io virtualmachinesnapshots.compose.openova.io objectbuckets.compose.openova.io postgresinstances.compose.openova.io webapplicationfirewalls.compose.openova.io; do
  if ! grep -q "^  name: $name$" "$TMP/render.yaml"; then
    echo "FAIL: XRD $name not found in render" >&2
    exit 1
  fi
done
echo "  PASS ($XRD_COUNT XRDs)"

echo "[composition-validate] Case 2b: the default Composition of NodePool, ObjectBucket and PostgresInstance is defaults.<contract>"
# Contract C6: spec.defaultCompositionRef of a definition is the value
# defaults.<contract>, <contract>-native unless a Sovereign sets another.
# default_of CONTRACT KIND: one definition, judged on its own key.
default_of() {
  local contract="$1" kind="$2" got bad
  got="$(helm template smoke-cp . --skip-tests --show-only "templates/xrds/$contract.yaml" | yq '.spec.defaultCompositionRef.name')"
  if [ "$got" != "$contract-native" ]; then
    echo "FAIL: $kind's default Composition is '$got', expected $contract-native" >&2
    exit 1
  fi
  got="$(helm template smoke-cp . --skip-tests --show-only "templates/xrds/$contract.yaml" --set "defaults.$contract=$contract-other" | yq '.spec.defaultCompositionRef.name')"
  if [ "$got" != "$contract-other" ]; then
    echo "FAIL: defaults.$contract=$contract-other renders the default Composition '$got'" >&2
    exit 1
  fi
  for bad in '' "${kind}_Native"; do
    if helm template smoke-cp . --skip-tests --show-only "templates/xrds/$contract.yaml" \
         --set-string "defaults.$contract=$bad" > "$TMP/bad.out" 2> "$TMP/bad.err"; then
      echo "FAIL: defaults.$contract='$bad' rendered; it must refuse the render" >&2
      exit 1
    fi
    if ! grep -q "defaults.$contract is .*it must name the default Composition of $kind" "$TMP/bad.err"; then
      echo "FAIL: defaults.$contract='$bad' failed without the sentence:" >&2
      cat "$TMP/bad.err" >&2
      exit 1
    fi
  done
}
default_of nodepool NodePool
default_of objectbucket ObjectBucket
default_of postgresinstance PostgresInstance
default_of virtualmachinesnapshot VirtualMachineSnapshot
echo "  PASS (defaults nodepool-native, objectbucket-native, postgresinstance-native and virtualmachinesnapshot-native, overridable, empty and non-DNS refused)"

echo "[composition-validate] Case 2c: VirtualMachine's default Composition is defaults.virtualmachine"
# Contract C6, as Case 2b: virtualmachine-native unless a Sovereign sets another.
vm_default() {
  helm template smoke-cp . --skip-tests --show-only templates/xrds/virtualmachine.yaml "$@" \
    | yq '.spec.defaultCompositionRef.name'
}
got="$(vm_default)"
if [ "$got" != "virtualmachine-native" ]; then
  echo "FAIL: VirtualMachine's default Composition is '$got', expected virtualmachine-native" >&2
  exit 1
fi
got="$(vm_default --set defaults.virtualmachine=virtualmachine-other)"
if [ "$got" != "virtualmachine-other" ]; then
  echo "FAIL: defaults.virtualmachine=virtualmachine-other renders the default Composition '$got'" >&2
  exit 1
fi
for bad in '' 'Virtualmachine_Native'; do
  if helm template smoke-cp . --skip-tests --show-only templates/xrds/virtualmachine.yaml \
       --set-string "defaults.virtualmachine=$bad" > "$TMP/vm-bad.out" 2> "$TMP/vm-bad.err"; then
    echo "FAIL: defaults.virtualmachine='$bad' rendered; it must refuse the render" >&2
    exit 1
  fi
  if ! grep -q "it must name the default Composition of VirtualMachine" "$TMP/vm-bad.err"; then
    echo "FAIL: defaults.virtualmachine='$bad' failed without the sentence:" >&2
    cat "$TMP/vm-bad.err" >&2
    exit 1
  fi
done
echo "  PASS (default virtualmachine-native, overridable, empty and non-DNS refused)"

echo "[composition-validate] Case 2d: the overlay's Composition postgresinstance-native validates against the PostgresInstance definition"
# The Composition of the provider overlay composes the definition's kind and
# is its default; it reads every field of spec and no other; it writes every
# field of status and no other, each from an output of the module
# infra/providers/huawei/day2/postgresinstance; and the keys of the module's
# output databases are the keys of status.databases[]. Crossplane prunes a
# status field the definition does not declare, so the module's answer would
# not reach the PostgresInstance that CLD-G19 reads.
REPO_DIR="$(cd "$CHART_DIR/../../.." && pwd)"
PG_COMP="$REPO_DIR/clusters/_template/providers/huawei/compositions/postgresinstance-native.yaml"
PG_OUT="$REPO_DIR/infra/providers/huawei/day2/postgresinstance/outputs.tf"
PG_SCHEMA='.spec.versions[0].schema.openAPIV3Schema.properties'
PG_PATCHES='.spec.pipeline[].input.resources[].patches[]'
helm template smoke-cp . --skip-tests --show-only templates/xrds/postgresinstance.yaml > "$TMP/pg-xrd.yaml"
# same WHAT A B: the sorted lines of the files A and B are equal.
same() {
  if [ "$(LC_ALL=C sort -u "$2" | tr '\n' ' ')" != "$(LC_ALL=C sort -u "$3" | tr '\n' ' ')" ] || [ ! -s "$2" ]; then
    echo "FAIL: $1: the Composition or the module has '$(LC_ALL=C sort -u "$2" | tr '\n' ' ')', the definition '$(LC_ALL=C sort -u "$3" | tr '\n' ' ')'" >&2
    exit 1
  fi
}
want="$(yq '.spec.group + "/" + (.spec.versions[] | select(.referenceable) | .name) + " " + .spec.names.kind + " " + .spec.defaultCompositionRef.name' "$TMP/pg-xrd.yaml")"
got="$(yq '.spec.compositeTypeRef.apiVersion + " " + .spec.compositeTypeRef.kind + " " + .metadata.name' "$PG_COMP")"
if [ "$got" != "$want" ]; then
  echo "FAIL: the Composition composes '$got', the definition is '$want'" >&2
  exit 1
fi
yq "$PG_SCHEMA.spec.properties | keys | .[]" "$TMP/pg-xrd.yaml" > "$TMP/pg-spec.txt"
yq '['"$PG_PATCHES"' | ((select(.type == "FromCompositeFieldPath") | .fromFieldPath), (select(.type == "CombineFromComposite") | .combine.variables[].fromFieldPath))] | .[] | select(test("^spec[.]")) | sub("^spec[.]"; "") | sub("[^A-Za-z0-9_].*$"; "")' "$PG_COMP" > "$TMP/pg-reads.txt"
same "the fields of spec read" "$TMP/pg-reads.txt" "$TMP/pg-spec.txt"
yq "$PG_SCHEMA.status.properties | keys | .[]" "$TMP/pg-xrd.yaml" > "$TMP/pg-status.txt"
yq "$PG_PATCHES"' | select(.type == "ToCompositeFieldPath" or .type == "CombineToComposite") | .toFieldPath | sub("^status[.]"; "") | sub("[^A-Za-z0-9_].*$"; "")' "$PG_COMP" > "$TMP/pg-writes.txt"
same "the fields of status written" "$TMP/pg-writes.txt" "$TMP/pg-status.txt"
for out in $(yq "$PG_PATCHES"' | select(.type == "ToCompositeFieldPath") | .fromFieldPath | sub("^status[.]atProvider[.]outputs[.]"; "")' "$PG_COMP"); do
  if ! grep -q "^output \"$out\" {" "$PG_OUT"; then
    echo "FAIL: the Composition copies the output '$out', which $PG_OUT does not have" >&2
    exit 1
  fi
done
awk '/^output "databases" \{/,/^\}/' "$PG_OUT" | sed -n 's/^    \([A-Za-z_][A-Za-z0-9_]*\) *= .*/\1/p' > "$TMP/pg-out-keys.txt"
yq "$PG_SCHEMA.status.properties.databases.items.properties | keys | .[]" "$TMP/pg-xrd.yaml" > "$TMP/pg-status-keys.txt"
same "the keys of status.databases[]" "$TMP/pg-out-keys.txt" "$TMP/pg-status-keys.txt"
echo "  PASS (compositeTypeRef, default, $(wc -l < "$TMP/pg-reads.txt") fields of spec read, $(wc -l < "$TMP/pg-writes.txt") of status written from module outputs, status.databases[] keys $(LC_ALL=C sort "$TMP/pg-status-keys.txt" | paste -sd ' '))"

echo "[composition-validate] Case 2e: WebApplicationFirewall's default Composition is defaults.waf"
# NET-257 (WF5): waf-coraza is the default; a Sovereign whose cloud has a
# managed firewall sets waf-native. The template renders the XRD and the
# front-listener ClusterRole, so the XRD document is selected by kind.
waf_default() {
  helm template smoke-cp . --skip-tests --show-only templates/xrds/webapplicationfirewall.yaml "$@" \
    | yq 'select(.kind == "CompositeResourceDefinition") | .spec.defaultCompositionRef.name'
}
got="$(waf_default)"
if [ "$got" != "waf-coraza" ]; then
  echo "FAIL: WebApplicationFirewall's default Composition is '$got', expected waf-coraza" >&2
  exit 1
fi
got="$(waf_default --set defaults.waf=waf-native)"
if [ "$got" != "waf-native" ]; then
  echo "FAIL: defaults.waf=waf-native renders the default Composition '$got'" >&2
  exit 1
fi
for bad in '' 'Waf_Native'; do
  if helm template smoke-cp . --skip-tests --show-only templates/xrds/webapplicationfirewall.yaml \
       --set-string "defaults.waf=$bad" > "$TMP/waf-bad.out" 2> "$TMP/waf-bad.err"; then
    echo "FAIL: defaults.waf='$bad' rendered; it must refuse the render" >&2
    exit 1
  fi
  if ! grep -q "it must name the default Composition of WebApplicationFirewall" "$TMP/waf-bad.err"; then
    echo "FAIL: defaults.waf='$bad' failed without the sentence:" >&2
    cat "$TMP/waf-bad.err" >&2
    exit 1
  fi
done
echo "  PASS (default waf-coraza, waf-native selectable, empty and non-DNS refused)"

echo "[composition-validate] Case 3: render contains no Composition"
# The chart's only Composition, opentofu-cloud-adoption (read-only adoption
# into a kubernetes-backend state), is DELETED with its XCloudAdoption XRD
# (SOV-450): every Composition is now the provider overlay's
# (clusters/_template/providers/<pack>/compositions/).
#
# The legacy useraccess.compose.openova.io Composition was retired by
# default in PR #1309 (Fix #71) and is now DELETED outright (Refs #4773) —
# along with its XUserAccess XRD — because it fed an unbounded composite
# leak. The canonical day-2 IaC for IAM grants is the in-cluster
# catalyst-useraccess-controller.
COMPOSITION_COUNT="$(grep -c '^kind: Composition$' "$TMP/render.yaml" || true)"
if [ "$COMPOSITION_COUNT" -ne 0 ]; then
  echo "FAIL: expected no Composition in the default render, found $COMPOSITION_COUNT" >&2
  echo "      hint: a Composition belongs to the provider overlay (clusters/_template/providers/<pack>/compositions/), not to this chart" >&2
  grep -E '^(kind|  name): ' "$TMP/render.yaml" | grep -B1 'compose.openova.io' >&2 || true
  exit 1
fi
if grep -q '^  name: opentofu-cloud-adoption.compose.openova.io$' "$TMP/render.yaml"; then
  echo "FAIL: the deleted Composition opentofu-cloud-adoption renders (SOV-450)" >&2
  exit 1
fi
echo "  PASS (no Composition renders)"

echo "[composition-validate] Case 3a: legacy useraccess Composition is fully removed"
# Refs #4773: useraccess.compose.openova.io is DELETED (not merely gated
# off). It must never render, at any values combination — the leak it
# fed was the XUserAccess composite it backed.
if grep -q '^  name: useraccess.compose.openova.io$' "$TMP/render.yaml"; then
  echo "FAIL: useraccess.compose.openova.io still renders — it should be removed (Refs #4773)" >&2
  exit 1
fi
echo "  PASS (useraccess Composition removed)"

echo "[composition-validate] Case 3d: UserAccess ships as a plain CRD, no XUserAccess composite"
# Refs #4773: the plain useraccesses.access.openova.io CustomResourceDefinition
# MUST render (it registers the CRD the catalyst-useraccess-controller
# watches), and the composite type XUserAccess / xuseraccesses MUST NOT
# appear anywhere (that is the leaked type — removing the XRD removes it).
if ! grep -q '^  name: useraccesses.access.openova.io$' "$TMP/render.yaml"; then
  echo "FAIL: plain CRD useraccesses.access.openova.io did not render — controller would lose its CRD" >&2
  exit 1
fi
# Strip comment lines (the plain-CRD template's own history note names the
# retired type in prose) before asserting the composite type is gone —
# match only real manifest declarations of the XUserAccess composite.
# `grep -Ec … >/dev/null` — NOT `grep -Eq`. Refs #6235: `-q` exits on the FIRST
# match, so the producer's next write hits a pipe with no reader (SIGPIPE 141
# locally; EPIPE -> rc 1 on the GitHub runner, where SIGPIPE is SIG_IGN). Under
# `set -o pipefail` that poisons the pipeline status, and a PRESENT XUserAccess
# reads as absent — the `if` goes false and this fail-open assertion reports a
# pass. `-c` counts, so it reads to EOF and the producer always finishes. This
# producer emits 492,746 bytes; the earliest offending line is near the top.
if grep -vE '^\s*#' "$TMP/render.yaml" | grep -Ec 'kind: XUserAccess|xuseraccesses' >/dev/null; then
  echo "FAIL: XUserAccess / xuseraccesses composite type still present — the XR-spawning layer must be gone (Refs #4773)" >&2
  grep -vE '^\s*#' "$TMP/render.yaml" | grep -nE 'kind: XUserAccess|xuseraccesses' >&2
  exit 1
fi
echo "  PASS (plain UserAccess CRD present, no XUserAccess composite)"

echo "[composition-validate] Case 3e: the six deleted day-2 kinds do not render"
# CLD-023 deleted the Hetzner-only day-2 definitions and Compositions. Their
# kinds must not come back: no manifest line names one of them. Comment lines
# are stripped first, and `grep -Ec` reads to the end (see Case 3d).
if grep -vE '^\s*#' "$TMP/render.yaml" | grep -Ec 'kind: X?(Region|Cluster|NodePool|LoadBalancer|Peering|NodeAction)Claim$' >/dev/null; then
  echo "FAIL: a deleted day-2 kind still renders (CLD-023)" >&2
  grep -vE '^\s*#' "$TMP/render.yaml" | grep -nE 'kind: X?(Region|Cluster|NodePool|LoadBalancer|Peering|NodeAction)Claim$' >&2
  exit 1
fi
echo "  PASS (no deleted day-2 kind)"

echo "[composition-validate] Case 3b: render contains 9 ClusterRoles (Sovereign IAM + 5 catalog tiers + the firewall front listener)"
# The ninth is openova:crossplane-waf-front-listener (NET-257), aggregated
# into Crossplane's role so waf-coraza can write its CiliumEnvoyConfig.
# 3 legacy openova:application-{admin,editor,viewer} + 5 EPIC-3 tier-*
# ClusterRoles (viewer/developer/operator/admin/owner). When the
# tier-clusterroles toggle is off (.Values.tiers.enabled=false) only
# the 3 legacy roles render; the count check below tracks the default
# values.yaml shape (tiers.enabled=true).
CLUSTERROLE_COUNT="$(grep -c '^kind: ClusterRole$' "$TMP/render.yaml" || true)"
if [ "$CLUSTERROLE_COUNT" -ne 9 ]; then
  echo "FAIL: expected 9 ClusterRoles (3 application-* + 5 tier-* + crossplane-waf-front-listener), found $CLUSTERROLE_COUNT" >&2
  exit 1
fi
if ! grep -q '^  name: openova:crossplane-waf-front-listener$' "$TMP/render.yaml"; then
  echo "FAIL: ClusterRole openova:crossplane-waf-front-listener not found in render" >&2
  exit 1
fi
echo "  PASS ($CLUSTERROLE_COUNT ClusterRoles)"

echo "[composition-validate] Case 3c: render contains no Kyverno policy (useraccess-boundary moved, CMP-086)"
# EPIC-3 (#1098) slice A3's policy useraccess-boundary is
# templates/baseline/25-useraccess-boundary.yaml of
# platform/kyverno-policies/chart since CMP-086; this chart renders no
# policy of either Kyverno group.
POLICY_COUNT="$(grep -c -E '^kind: (ClusterPolicy|Policy|ValidatingPolicy|MutatingPolicy)$' "$TMP/render.yaml" || true)"
if [ "$POLICY_COUNT" -ne 0 ]; then
  echo "FAIL: expected no Kyverno policy (useraccess-boundary is a policy of platform/kyverno-policies/chart), found $POLICY_COUNT" >&2
  exit 1
fi
echo "  PASS (no Kyverno policy)"

echo "[composition-validate] Case 4: every expected CR kind is present"
# NodePool, VirtualMachine, VirtualMachineSnapshot, ObjectBucket and
# PostgresInstance are namespaced composite kinds of contract C6; UserAccess
# is a plain CRD kind (Refs #4773).
# The grep asserts the kind string is present in the render regardless of
# which resource declares it. CloudAdoption is deleted (SOV-450) and must not
# be declared anywhere.
if grep -q -E 'kind: (X)?CloudAdoption$' "$TMP/render.yaml"; then
  echo "FAIL: the deleted kind CloudAdoption is still declared in the render (SOV-450)" >&2
  exit 1
fi
EXPECTED_KINDS=(
  UserAccess
  NodePool
  VirtualMachine
  VirtualMachineSnapshot
  ObjectBucket
  PostgresInstance
  WebApplicationFirewall
)
for kind in "${EXPECTED_KINDS[@]}"; do
  if ! grep -q "kind: $kind$" "$TMP/render.yaml"; then
    echo "FAIL: expected CR kind $kind not found in render" >&2
    exit 1
  fi
done
echo "  PASS (all ${#EXPECTED_KINDS[@]} CR kinds present)"

echo "[composition-validate] Case 5: every rendered document is valid YAML"
# We can't run `kubectl apply --dry-run=client` without an API server
# context that already has Crossplane's apiextensions.crossplane.io/v1
# CRDs registered (the kubectl client resolves kind→resource via the
# server's discovery API and will reject CompositeResourceDefinition
# otherwise). So at this stage we restrict validation to YAML
# well-formedness; the schema-aware pass is Case 7 below, gated on a
# live kubeconfig reaching a kind/k3s cluster with bp-crossplane already
# installed (CI provides one via tests/integration/ infrastructure).
if ! python3 -c "
import sys, yaml
with open('$TMP/render.yaml') as f:
    docs = list(yaml.safe_load_all(f))
print(f'parsed {len(docs)} YAML documents')
for i, d in enumerate(docs):
    if d is None:
        continue
    if 'kind' not in d:
        sys.exit(f'doc {i} missing kind field')
" > "$TMP/yaml.out" 2> "$TMP/yaml.err"; then
  echo "FAIL: rendered YAML is not well-formed:" >&2
  cat "$TMP/yaml.err" >&2
  exit 1
fi
cat "$TMP/yaml.out"
echo "  PASS"

echo "[composition-validate] Case 6: every fixture XRC kind is matched by an XRD"
FIXTURE_DIR="$CHART_DIR/tests/fixtures"
if [ ! -d "$FIXTURE_DIR" ]; then
  echo "FAIL: fixtures dir $FIXTURE_DIR missing" >&2
  exit 1
fi
for fixture in "$FIXTURE_DIR"/*-sample.yaml; do
  fixture_kind="$(grep '^kind:' "$fixture" | sed -n 1p | awk '{print $2}')"
  if ! grep -q "kind: $fixture_kind$" "$TMP/render.yaml"; then
    echo "FAIL: fixture $fixture references kind $fixture_kind which has no XRD" >&2
    exit 1
  fi
done
echo "  PASS"

echo "[composition-validate] Case 7: server-side dry-run for each fixture (when Crossplane is installed)"
# Only run this when a kubeconfig is available AND the cluster has the
# apiextensions.crossplane.io/v1 CRD registered (i.e. bp-crossplane is
# already installed). The chart renders are enforceable without a
# cluster (Cases 1-6); this case is the additional schema-aware pass
# CI gives us when running tests/integration/ infrastructure with
# bp-crossplane pre-installed.
if [ -n "${KUBECONFIG:-}" ] \
    && kubectl version --request-timeout=2s >/dev/null 2>&1 \
    && kubectl get crd compositeresourcedefinitions.apiextensions.crossplane.io >/dev/null 2>&1; then
  # Install the rendered XRDs first (so claims can be validated against them).
  kubectl apply -f "$TMP/render.yaml" --dry-run=server > "$TMP/server-render.out" 2> "$TMP/server-render.err" || {
    echo "FAIL: server-side dry-run of rendered manifests failed:" >&2
    cat "$TMP/server-render.err" >&2
    exit 1
  }
  for fixture in "$FIXTURE_DIR"/*-sample.yaml; do
    if ! kubectl apply -f "$fixture" --dry-run=server \
          > "$TMP/$(basename "$fixture").out" 2> "$TMP/$(basename "$fixture").err"; then
      echo "FAIL: server-side dry-run of $fixture failed:" >&2
      cat "$TMP/$(basename "$fixture").err" >&2
      exit 1
    fi
  done
  echo "  PASS (server-side)"
else
  echo "  SKIP (no live cluster — case enforced from CI integration job)"
fi

echo "[composition-validate] All bp-crossplane-claims Composition gates green."
