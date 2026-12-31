#!/usr/bin/env bash
# bp-catalyst-platform: the intent lock (templates/intent-lock/).
#
# Render cases (helm and python3 with PyYAML, no cluster):
#   1. Defaults: one ValidatingAdmissionPolicy catalyst-intent-lock with
#      failurePolicy Fail; one binding catalyst-intent-lock-<stage> for each
#      of the ten stages; the binding of a stage that values.yaml sets to
#      deny carries Deny alone, every other binding ["Audit", "Warn"]; every
#      binding rule is a rule of the policy; the audit annotation's false
#      branch is '' and not null. Which stages are at deny is held by guard
#      G6 (scripts/check-lock-stages.py and its baseline), not here.
#   2. intentLock.stages.applications=deny: the binding of applications
#      carries Deny alone as well, and no other binding gains it.
#   3. The render fails for an action other than audit or deny, and for a
#      stage that has no entry in intentLock.resources.
#
# With --apiserver as the second argument it then applies the lock to a
# throwaway API server, reached with the command in $KUBECTL (default
# kubectl; .github/workflows/intent-lock-apiserver.yaml sets it to a kubectl
# inside a k3s container). Files go to it on standard input.
#   4. The API server accepts the policy and the ten bindings.
#   5. At audit, a cluster-admin create of an Application is admitted with
#      the lock's warning, and the metric
#      apiserver_validating_admission_policy_check_total counts it with
#      enforcement_action="audit". A create of a NodePool is admitted with
#      the lock's warning too.
#   6. With stage applications at deny, a cluster-admin create is refused by
#      the lock, and a label change, which leaves spec unchanged, passes.
#   7. With stage infrastructure at deny, the service account of Crossplane
#      sets spec.crossplane of a NodePool; the lock refuses it a change of
#      spec.replicas and a create, and refuses a cluster-admin a change of
#      spec.crossplane. The NodePool's CRD is derived from the definition of
#      bp-crossplane-claims (helm and yq). A NodePool can neither gain nor
#      lose a key of spec (each has a default or is required), so a kind
#      LockProbe of compose.openova.io, locked in this case alone, shows that
#      Crossplane may set its spec.crossplane but neither add a key of spec
#      nor remove one, spec.crossplane included.
#   8. With stage access at deny, the grant of an owner of an Organization
#      (the shape catalyst-api commits, its CRD rendered from
#      bp-crossplane-claims): a create by the organization-controller's
#      account is refused by the lock, the same object applied server-side
#      by Flux's account (kustomize-controller) is admitted, a label change
#      by the controller's account is admitted, and a role change by it is
#      refused. The controller writes no grant since the owner grants moved
#      to Git; this is the refusal it would meet if it did.
#   9. With stage organizations at deny (values.yaml), an Organization that
#      Flux created without spec.identity: the lock refuses the organization
#      controller's account a whole-object update that adds spec.identity and
#      spec.tenantPublic, as the value structs of a typed client add them, and
#      admits it a merge patch of metadata.finalizers alone, add and remove.
#
# Usage: bash tests/intent-lock.sh [CHART_DIR] [--apiserver]
set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
REPO="$(cd "$(dirname "$0")/../../../.." && pwd)"
# The chart depends on platform/secrets-lib (SEC-216): build it into charts/ before the first render
# (through scripts/helm-dep.sh, the one entry point of a dependency build).
"$(dirname "$0")/../../../../scripts/helm-dep.sh" build --skip-refresh "$CHART_DIR" > /dev/null
MODE="${2:-}"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
cd "$CHART_DIR"
STAGES="access applications blueprints environments flux infrastructure machine-ops organizations policy topology"
render() { helm template lock . --show-only templates/intent-lock/policy.yaml --show-only templates/intent-lock/bindings.yaml "$@"; }
fail() { echo "FAIL: $*" >&2; exit 1; }
# DENY: the stages that values.yaml sets to deny, read from intentLock.stages.
DENY="$(awk '/^[^ #]/ {lock = ($0 == "intentLock:")} lock && /^  [^ #]/ {stages = ($0 == "  stages:")} lock && stages && /^    [a-z][a-z0-9-]*: deny$/ {sub(/:.*/, ""); printf "%s%s", sep, $1; sep = " "}' values.yaml)"
# denies FILE: the number of bindings in FILE that carry Deny.
denies() { grep -c '"Deny"' "$1" || true; }

# judge FILE DENY_STAGES: prints one line per finding; DENY_STAGES is the
# space-separated list of the stages whose binding must carry Deny.
judge() {
  python3 - "$1" "$2" "$STAGES" <<'PY'
import sys, yaml
path, deny, stages = sys.argv[1], sys.argv[2], sorted(sys.argv[3].split())
docs = [d for d in yaml.safe_load_all(open(path)) if d]
pols = [d for d in docs if d["kind"] == "ValidatingAdmissionPolicy"]
binds = [d for d in docs if d["kind"] == "ValidatingAdmissionPolicyBinding"]
bad = []
if [p["metadata"]["name"] for p in pols] != ["catalyst-intent-lock"]:
    bad.append("want one policy catalyst-intent-lock, got %s" % [p["metadata"]["name"] for p in pols])
else:
    spec = pols[0]["spec"]
    if spec.get("failurePolicy") != "Fail":
        bad.append("failurePolicy is %r, want Fail" % spec.get("failurePolicy"))
    expr = spec["auditAnnotations"][0]["valueExpression"]
    if not expr.endswith(": ''") or "null" in expr:
        bad.append("the audit annotation's false branch must be '' and not null: " + expr)
    have = {(g, r) for rule in spec["matchConstraints"]["resourceRules"] for g in rule["apiGroups"] for r in rule["resources"]}
    for b in binds:
        for rule in b["spec"]["matchResources"]["resourceRules"]:
            for g in rule["apiGroups"]:
                for r in rule["resources"]:
                    if (g, r) not in have:
                        bad.append("%s matches %s/%s, which the policy does not" % (b["metadata"]["name"], g, r))
names = sorted(b["metadata"]["name"] for b in binds)
if names != ["catalyst-intent-lock-" + s for s in stages]:
    bad.append("want the bindings of %s, got %s" % (stages, names))
for b in binds:
    stage = b["metadata"]["name"][len("catalyst-intent-lock-"):]
    want = ["Deny"] if stage in deny.split() else ["Audit", "Warn"]
    if b["spec"]["validationActions"] != want or b["spec"]["policyName"] != "catalyst-intent-lock":
        bad.append("%s: validationActions %s, want %s" % (b["metadata"]["name"], b["spec"]["validationActions"], want))
print("\n".join(bad))
PY
}

echo "[intent-lock] case 1: defaults"
render > "$TMP/default.yaml"
out="$(judge "$TMP/default.yaml" "$DENY")"
[ -z "$out" ] || fail "$out"
[ "$(denies "$TMP/default.yaml")" = "$(wc -w <<<"$DENY")" ] || fail "want one binding with Deny for each stage at deny in values.yaml: ${DENY:-none}"
echo "  PASS (one policy, ten bindings, Deny exactly for: ${DENY:-none})"

echo "[intent-lock] case 2: intentLock.stages.applications=deny"
case " $DENY " in *" applications "*) fail "values.yaml sets applications to deny; cases 2 and 5 need it at audit" ;; esac
render --set intentLock.stages.applications=deny > "$TMP/deny.yaml"
out="$(judge "$TMP/deny.yaml" "$DENY applications")"
[ -z "$out" ] || fail "$out"
[ "$(denies "$TMP/deny.yaml")" = "$(( $(wc -w <<<"$DENY") + 1 ))" ] || fail "want Deny for applications and for: ${DENY:-none}"
echo "  PASS (Deny for applications and for: ${DENY:-none})"

echo "[intent-lock] case 3: the render refuses wrong stage data"
if render --set intentLock.stages.applications=enforce > /dev/null 2>&1; then fail "an action other than audit or deny rendered"; fi
if render --set intentLock.stages.extra=audit > /dev/null 2>&1; then fail "a stage without resources rendered"; fi
echo "  PASS (both refused)"

[ "$MODE" = "--apiserver" ] || { echo "[intent-lock] all render cases passed"; exit 0; }

read -r -a KUBE <<<"${KUBECTL:-kubectl}"
k() { "${KUBE[@]}" "$@"; }
APP='{"apiVersion":"apps.openova.io/v1","kind":"Application","metadata":{"name":"NAME","namespace":"lock-test"},"spec":{"blueprintRef":{"name":"bp-wordpress","version":"1.0.0"},"environmentRef":"acme-prod","regions":["region-a"]}}'
app() { printf '%s\n' "${APP/NAME/$1}"; }
LOCK_MSG="desired state of Application is owned by Git"
POOL='{"apiVersion":"compose.openova.io/v1alpha1","kind":"NodePool","metadata":{"name":"NAME","namespace":"lock-test"},"spec":{"flavor":"small","replicas":1}}'
pool() { printf '%s\n' "${POOL/NAME/$1}"; }
POOL_MSG="desired state of NodePool is owned by Git"
# until_dry_run TEXT [OBJECT]: a server-side dry-run create of OBJECT (default:
# the Application probe) until its answer holds TEXT.
until_dry_run() {
  local out="" obj="${2:-$(app probe)}"
  for _ in $(seq 1 60); do
    out="$(printf '%s\n' "$obj" | k create --dry-run=server -f - 2>&1 || true)"
    if grep -qF "$1" <<<"$out"; then return 0; fi
    sleep 2
  done
  fail "after 120 s the answer still lacks '$1': $out"
}

CLAIMS="$REPO/platform/crossplane-claims/chart"
"$REPO/scripts/helm-dep.sh" build --skip-refresh "$CLAIMS" > /dev/null
helm template crossplane-claims "$CLAIMS" --show-only templates/xrds/nodepool.yaml | yq --from-file "$CLAIMS/tests/xrd-crd.yq" > "$TMP/nodepool-crd.yaml"

echo "[intent-lock] case 4: the API server accepts the policy and the bindings"
k apply --server-side -f - < crds/application.yaml
k apply --server-side -f - < "$TMP/nodepool-crd.yaml"
k wait --for=condition=Established crd/applications.apps.openova.io crd/nodepools.compose.openova.io --timeout=60s
k create namespace lock-test
k apply -f - < "$TMP/default.yaml"
[ "$(k get validatingadmissionpolicybindings -l app.kubernetes.io/name=catalyst-intent-lock -o name | wc -l)" = 10 ] || fail "want ten bindings on the API server"
echo "  PASS"

echo "[intent-lock] case 5: audit admits with a warning, and the audit series counts it"
until_dry_run "$LOCK_MSG"
out="$(app audited | k create -f - 2>&1)" || fail "the create at audit was refused: $out"
grep -qF "$LOCK_MSG" <<<"$out" || fail "the create at audit carried no warning of the lock: $out"
k get --raw /metrics > "$TMP/metrics.txt"
awk '/^apiserver_validating_admission_policy_check_total[{]/ && /policy="catalyst-intent-lock"/ && /policy_binding="catalyst-intent-lock-applications"/ && /enforcement_action="audit"/ { f = 1 } END { exit !f }' "$TMP/metrics.txt" \
  || fail "no audit series of the lock in /metrics"
until_dry_run "$POOL_MSG" "$(pool probe)"
out="$(pool audited | k create -f - 2>&1)" || fail "the create of a NodePool at audit was refused: $out"
grep -qF "$POOL_MSG" <<<"$out" || fail "the create of a NodePool at audit carried no warning of the lock: $out"
echo "  PASS"

echo "[intent-lock] case 6: deny refuses a create and lets a label change pass"
k apply -f - < "$TMP/deny.yaml"
until_dry_run "denied request"
if out="$(app denied | k create -f - 2>&1)"; then fail "the create at deny was admitted: $out"; fi
grep -qF "$LOCK_MSG" <<<"$out" || fail "the create at deny was refused, but not by the lock: $out"
k -n lock-test label applications.apps.openova.io audited intent-lock-test=label-only
echo "  PASS"

echo "[intent-lock] case 7: at deny, Crossplane sets spec.crossplane and nothing else of spec"
PROBE_CRD='{"apiVersion":"apiextensions.k8s.io/v1","kind":"CustomResourceDefinition","metadata":{"name":"lockprobes.compose.openova.io"},"spec":{"group":"compose.openova.io","names":{"kind":"LockProbe","plural":"lockprobes","singular":"lockprobe","listKind":"LockProbeList"},"scope":"Namespaced","versions":[{"name":"v1alpha1","served":true,"storage":true,"schema":{"openAPIV3Schema":{"type":"object","required":["spec"],"properties":{"spec":{"type":"object","properties":{"crossplane":{"type":"object","x-kubernetes-preserve-unknown-fields":true},"a":{"type":"string"},"b":{"type":"string"}}}}}}}]}}'
LOCK_PROBE='{"apiVersion":"compose.openova.io/v1alpha1","kind":"LockProbe","metadata":{"name":"NAME","namespace":"lock-test"},"spec":{"a":"x"}}'
probe() { printf '%s\n' "${LOCK_PROBE/NAME/$1}"; }
CROSSPLANE=(--as=system:serviceaccount:crossplane-system:crossplane --as-group=system:masters)
# refused_patch RESOURCE NAME PATCH TEXT [KUBECTL ARGS]: the merge patch is
# refused, and the answer holds TEXT.
refused_patch() {
  local out
  if out="$(k -n lock-test patch "$1" "$2" --type merge -p "$3" "${@:5}" 2>&1)"; then fail "the patch $3 of $2 by ${5:-cluster-admin} was admitted"; fi
  grep -qF "$4" <<<"$out" || fail "the patch $3 of $2 was refused, but not by the lock: $out"
}
printf '%s\n' "$PROBE_CRD" | k apply --server-side -f -
k wait --for=condition=Established crd/lockprobes.compose.openova.io --timeout=60s
probe kept | k create -f -
render --set intentLock.stages.infrastructure=deny \
  --set-json 'intentLock.resources.infrastructure=[{"apiGroup":"compose.openova.io","resources":["nodepools","lockprobes"]}]' > "$TMP/infrastructure.yaml"
k apply -f - < "$TMP/infrastructure.yaml"
until_dry_run "denied request" "$(pool probe)"
until_dry_run "denied request" "$(probe probe)"
k -n lock-test patch nodepools.compose.openova.io audited --type merge -p '{"spec":{"crossplane":{"compositionRef":{"name":"nodepool-native"}}}}' "${CROSSPLANE[@]}" \
  || fail "the lock refused Crossplane its own field spec.crossplane"
[ "$(k -n lock-test get nodepools.compose.openova.io audited -o jsonpath='{.spec.crossplane.compositionRef.name}')" = nodepool-native ] || fail "spec.crossplane was not written"
refused_patch nodepools.compose.openova.io audited '{"spec":{"replicas":2}}' "$POOL_MSG" "${CROSSPLANE[@]}"
refused_patch nodepools.compose.openova.io audited '{"spec":{"crossplane":{"compositionRef":{"name":"other"}}}}' "$POOL_MSG"
if out="$(pool created | k create --dry-run=server -f - "${CROSSPLANE[@]}" 2>&1)"; then fail "a create of a NodePool by Crossplane was admitted"; fi
grep -qF "$POOL_MSG" <<<"$out" || fail "the create of a NodePool by Crossplane was refused, but not by the lock: $out"
k -n lock-test patch lockprobes.compose.openova.io kept --type merge -p '{"spec":{"crossplane":{"resourceRefs":[]}}}' "${CROSSPLANE[@]}" \
  || fail "the lock refused Crossplane spec.crossplane of a LockProbe"
refused_patch lockprobes.compose.openova.io kept '{"spec":{"b":"y"}}' "desired state of LockProbe is owned by Git" "${CROSSPLANE[@]}"
refused_patch lockprobes.compose.openova.io kept '{"spec":{"a":null}}' "desired state of LockProbe is owned by Git" "${CROSSPLANE[@]}"
refused_patch lockprobes.compose.openova.io kept '{"spec":{"crossplane":null}}' "desired state of LockProbe is owned by Git" "${CROSSPLANE[@]}"
echo "  PASS"

echo "[intent-lock] case 8: at access deny, an owner grant is Flux's to write, not the organization-controller's"
GRANT='{"apiVersion":"access.openova.io/v1alpha1","kind":"UserAccess","metadata":{"name":"acme-ceo-at-acme-com","labels":{"openova.io/organization":"acme","openova.io/sovereign":"t1.omani.works","openova.io/managed-by":"organization-controller","app.kubernetes.io/managed-by":"flux"}},"spec":{"user":{"keycloakSubject":"ceo@acme.com"},"sovereignRef":"acme","applications":[{"app":"acme","role":"admin","namespaces":["acme"]}]}}'
GRANT_MSG="desired state of UserAccess is owned by Git"
# The lock judges the account by its name; only accounts of flux-system that
# it names are writers, so the controller's namespace does not change the verdict.
ORG_CTL=(--as=system:serviceaccount:catalyst-system:catalyst-organization-controller --as-group=system:masters)
FLUX=(--as=system:serviceaccount:flux-system:kustomize-controller --as-group=system:masters)
helm template crossplane-claims "$CLAIMS" --set userAccess.enabled=true --show-only templates/crds/useraccess.yaml | k apply --server-side -f -
k wait --for=condition=Established crd/useraccesses.access.openova.io --timeout=60s
render --set intentLock.stages.access=deny > "$TMP/access.yaml"
k apply -f - < "$TMP/access.yaml"
until_dry_run "denied request" "$GRANT"
if out="$(printf '%s\n' "$GRANT" | k create -f - "${ORG_CTL[@]}" 2>&1)"; then fail "a create of an owner grant by the organization-controller was admitted at deny"; fi
grep -qF "$GRANT_MSG" <<<"$out" || fail "the controller's create was refused, but not by the lock: $out"
out="$(printf '%s\n' "$GRANT" | k apply --server-side --field-manager=kustomize-controller -f - "${FLUX[@]}" 2>&1)" \
  || fail "Flux's apply of the owner grant was refused at deny: $out"
[ "$(k get useraccesses.access.openova.io acme-ceo-at-acme-com -o jsonpath='{.spec.applications[0].role}')" = admin ] || fail "the owner grant Flux applied is not there"
k label useraccesses.access.openova.io acme-ceo-at-acme-com intent-lock-test=label-only "${ORG_CTL[@]}" \
  || fail "the lock refused the controller a label change, which leaves spec unchanged"
refused_patch useraccesses.access.openova.io acme-ceo-at-acme-com '{"spec":{"applications":[{"app":"acme","role":"viewer","namespaces":["acme"]}]}}' "$GRANT_MSG" "${ORG_CTL[@]}"
echo "  PASS"

echo "[intent-lock] case 9: at deny, the organization controller writes finalizers of an Organization Flux created, and no spec"
case " $DENY " in *" organizations "*) ;; *) fail "values.yaml no longer sets organizations to deny; case 9 needs it" ;; esac
ORG='{"apiVersion":"orgs.openova.io/v1","kind":"Organization","metadata":{"name":"NAME"},"spec":{"slug":"NAME","displayName":"Lock test","kind":"customer","tier":"org","billingMode":"real","sovereignRef":"t00.omani.works","owners":[{"email":"owner@omani.homes","role":"owner"}]}}'
org() { printf '%s\n' "${ORG//NAME/$1}"; }
ORG_MSG="desired state of Organization is owned by Git"
k apply --server-side -f - < crds/organization.yaml
k wait --for=condition=Established crd/organizations.orgs.openova.io --timeout=60s
until_dry_run "denied request" "$(org probe)"
org lock-org | k create -f - "${FLUX[@]}" || fail "the lock refused Flux the create of an Organization"
[ -z "$(k get organizations.orgs.openova.io lock-org -o jsonpath='{.spec.identity}')" ] || fail "the Organization Flux created holds spec.identity"
if out="$(k get organizations.orgs.openova.io lock-org -o json | yq -p json -o json '.spec.identity = {} | .spec.tenantPublic = {}' | k replace -f - "${ORG_CTL[@]}" 2>&1)"; then
  fail "a whole-object update that adds spec.identity was admitted: $out"
fi
grep -qF "$ORG_MSG" <<<"$out" || fail "the whole-object update was refused, but not by the lock: $out"
rv="$(k get organizations.orgs.openova.io lock-org -o jsonpath='{.metadata.resourceVersion}')"
k patch organizations.orgs.openova.io lock-org --type merge -p '{"metadata":{"finalizers":["orgs.openova.io/iac-bootstrap"],"resourceVersion":"'"$rv"'"}}' "${ORG_CTL[@]}" \
  || fail "the lock refused the organization controller a patch of metadata.finalizers"
[ "$(k get organizations.orgs.openova.io lock-org -o jsonpath='{.metadata.finalizers[*]}')" = orgs.openova.io/iac-bootstrap ] || fail "the finalizer was not written"
k patch organizations.orgs.openova.io lock-org --type merge -p '{"metadata":{"finalizers":null}}' "${ORG_CTL[@]}" \
  || fail "the lock refused the organization controller the removal of its finalizer"
[ -z "$(k get organizations.orgs.openova.io lock-org -o jsonpath='{.metadata.finalizers}')" ] || fail "the finalizer was not removed"
echo "  PASS"
echo "[intent-lock] all cases passed"
