#!/usr/bin/env bash
# bp-external-secrets-stores — remote-key scope render gate (SEC-080, SEC-207).
#
# The chart renders an admission rule that limits the OpenBao key an
# ExternalSecret or a PushSecret may name, and which namespace may name the
# store vault-region1. This test asserts, on the render:
#
#   K1  the ValidatingAdmissionPolicy external-secret-remote-key-scope:
#       failurePolicy Fail, no parameter kind, CREATE and UPDATE of
#       externalsecrets and pushsecrets in group external-secrets.io, exactly
#       the variables below plus storeNamespaces and refs (K6), two
#       validations, the first one below, no expression that reads params, and
#       one match condition: an update that leaves the spec as it is passes;
#   K2  its binding: validationActions exactly [Deny], no parameter
#       reference and no matchResources, so that every namespace is judged, a
#       namespace of an Organization too (SEC-632);
#   K3  the variable legacyMap is a map literal that holds exactly the legacy
#       map of the platform namespaces below, keys in sorted order, and the
#       chart renders no ConfigMap eso-legacy-key-map;
#   K4  an added namespace renders in the map literal, and a prefix without a
#       trailing slash, a prefix with a comma, an empty list and a namespace
#       name with a capital letter each fail the render;
#   K5  nothing in the chart sets failurePolicy Ignore;
#   K6  the store vault-region1 has exactly one condition: the namespaces of
#       legacyKeyMap and ownPrefixNamespaces, sorted (no selector, so no
#       namespace of an Organization, SEC-632); the variable storeNamespaces
#       holds the same list, and the variable refs and the second validation
#       are exactly as below; a bad ownPrefixNamespaces fails the render; the
#       store does not carry the label by which the second validation admits
#       the peer stores;
#   K7  the store serves exactly its readers in the tree: every reader is
#       served, and every entry of ownPrefixNamespaces has a reader (an entry
#       without one fails with its name). The readers are the charts whose
#       templates or values name vault-region1 outside a comment, the charts
#       whose call of openova.dbBinder (secrets-lib) renders a reference to it
#       (regions, peers or a static entry of another namespace: each such
#       chart is rendered with its binder values of BINDER_VALUES below, which
#       must be there and must render the binder), and the
#       HelmReleases of clusters/_template whose values name it. Each
#       chart's namespaces come from its HelmReleases in clusters/_template
#       (values.instance.namespace, else the target namespace); bp-sso-bridge
#       writes into the namespaces of the HelmReleases with sso.enabled and
#       not skipClientUpsert, and a chart that registers an app with
#       externalSecret.json adds the serviceRef.namespace of its values. A
#       chart without a HelmRelease there is installed into Organization
#       namespaces, which the store does not serve: such a chart must not name
#       the store, it uses the namespace's own SecretStore openbao. Every other
#       namespace must be in the store's list.
#
# Vacuity: the checker rejects a binding that only warns, a map with one
# namespace missing, a policy with a parameter kind, a binding with a
# parameter reference, a binding that leaves the Organizations out, a store
# with a selector for the Organizations, a reader in an Organization, a store
# list without shared-data (K6 and K7), a store list with ops-records, whose
# binder renders no reference to the store (K7), and a second validation that
# admits everything; K7 stops on a chart of the binder without binder values
# or with values that render no binder.
#
# This test checks the render only. The rendered expressions are compiled and
# evaluated by the Kubernetes admission CEL evaluator in the Go test
# core/cmd/cert-manager-dynadot-webhook/remotekeyscope (workflow
# remote-key-scope-cel.yaml).
set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
NS=external-secrets-system

helm template external-secrets-stores "$CHART_DIR" --namespace "$NS" > "$TMP/default.yaml"
helm template external-secrets-stores "$CHART_DIR" --namespace "$NS" \
  --set-json 'legacyKeyMap={"team-a":["sso/","catalyst/"]}' > "$TMP/override.yaml"

cat > "$TMP/check.py" <<'PYEOF'
import json, sys, yaml
path, want_map = sys.argv[1], json.loads(sys.argv[2])
docs = [d for d in yaml.safe_load_all(open(path)) if d]
errs = []
def ok(c, m):
    if not c: errs.append(m)
def get(kind, name):
    m = [d for d in docs if d["kind"] == kind and d["metadata"]["name"] == name]
    return m[0] if len(m) == 1 else None

NAME, CM = "external-secret-remote-key-scope", "eso-legacy-key-map"
pol = get("ValidatingAdmissionPolicy", NAME)
ok(pol is not None, "K1 exactly one ValidatingAdmissionPolicy " + NAME)
if pol:
    s = pol["spec"]
    ok(s.get("failurePolicy") == "Fail", "K1 failurePolicy is %r, want Fail" % s.get("failurePolicy"))
    ok("paramKind" not in s, "K1 the policy has a paramKind %r" % s.get("paramKind"))
    ok(s.get("matchConstraints") == {"resourceRules": [{"apiGroups": ["external-secrets.io"], "apiVersions": ["*"],
        "operations": ["CREATE", "UPDATE"], "resources": ["externalsecrets", "pushsecrets"]}]}, "K1 matchConstraints %r" % s.get("matchConstraints"))
    want_vars = {
        "ns": "object.metadata.namespace",
        "ownA": "'openova/apps/' + object.metadata.namespace + '/'",
        "ownB": "object.metadata.namespace + '/'",
        "legacy": "variables.ns in variables.legacyMap ? variables.legacyMap[variables.ns] : []",
        "keys": "(has(object.spec.data) ? object.spec.data.map(d, has(d.remoteRef) ? d.remoteRef.key : (has(d.match) && has(d.match.remoteRef) ? d.match.remoteRef.remoteKey : '')) : []) + (has(object.spec.dataFrom) ? object.spec.dataFrom.map(f, has(f.extract) ? f.extract.key : (has(f.find) ? (has(f.find.path) && f.find.path != '' ? f.find.path : '*') : '')) : []) + (has(object.spec.dataTo) ? object.spec.dataTo.map(d, has(d.remoteKey) && d.remoteKey != '' ? d.remoteKey : '*') : [])",
    }
    order = [v["name"] for v in s.get("variables", [])]
    ok(order == ["ns", "ownA", "ownB", "legacyMap", "legacy", "keys", "storeNamespaces", "refs"], "K1 variable order %r" % order)
    got_vars = {v["name"]: " ".join(v["expression"].split()) for v in s.get("variables", []) if v["name"] not in ("storeNamespaces", "refs")}
    lit = got_vars.pop("legacyMap", None)
    ok(got_vars == want_vars, "K1 variables differ: %r" % got_vars)
    vals = s.get("validations", [])
    ok(len(vals) == 2, "K1 %d validations, want 2" % len(vals))
    if vals:
        ok(vals[0].get("expression") == "variables.keys.all(k, !k.split('/').exists(s, s == '..' || s == '.')) && variables.keys.all(k, k == '' || k.startsWith(variables.ownA) || (!['openova/apps/', 'secret/'].exists(p, p.startsWith(variables.ownB)) && k.startsWith(variables.ownB)) || variables.legacy.exists(p, p != '' && k.startsWith(p)))",
           "K1 validation %r" % vals[0].get("expression"))
        ok("values.legacyKeyMap" in vals[0].get("message", ""), "K1 the message does not name values.legacyKeyMap")
        ok(CM not in vals[0].get("message", ""), "K1 the message names ConfigMap " + CM)
    ok("params" not in json.dumps(s), "K1 an expression of the policy reads params")
    ok([m["expression"] for m in s.get("matchConditions", [])] == ["request.operation != 'UPDATE' || !has(object.spec) || !has(oldObject.spec) || object.spec != oldObject.spec"], "K1 matchConditions %r" % s.get("matchConditions"))
    # K3: the literal is JSON, which is also CEL map syntax; its keys are in sorted order.
    try:
        got_map = json.loads(lit) if lit is not None else None
    except ValueError as e:
        got_map = "not JSON: %s" % e
    ok(got_map == want_map, "K3 legacyMap literal %r, want %r" % (lit, want_map))
    if isinstance(got_map, dict):
        keys = list(json.loads(lit, object_pairs_hook=lambda kv: [k for k, _ in kv]))
        ok(keys == sorted(keys), "K3 the keys of the literal are not sorted: %r" % keys)
b = get("ValidatingAdmissionPolicyBinding", NAME)
ok(b is not None, "K2 exactly one ValidatingAdmissionPolicyBinding " + NAME)
if b:
    s = b["spec"]
    ok(s.get("policyName") == NAME, "K2 policyName %r" % s.get("policyName"))
    ok(s.get("validationActions") == ["Deny"], "K2 validationActions %r, want ['Deny']" % s.get("validationActions"))
    ok("paramRef" not in s, "K2 the binding has a paramRef %r" % s.get("paramRef"))
    ok("matchResources" not in s, "K2 the binding leaves namespaces out: matchResources %r" % s.get("matchResources"))
ok(not [d for d in docs if d["kind"] == "ConfigMap" and d["metadata"]["name"] == CM], "K3 the chart renders ConfigMap " + CM)
ok("Ignore" not in json.dumps(docs), "K5 the render contains Ignore")
if errs:
    print("\n".join("    " + e for e in errs)); sys.exit(1)
PYEOF

WANT='{"gitea":["sso/"],"grafana":["sso/"],"harbor":["sso/"],"kube-system":["sso/"],"newapi":["catalyst/","sso/"],"oidc-gate":["sso/"],"openbao":["sso/"],"powerdns-admin":["sso/"]}'

FAIL=0
pass() { echo "  PASS  $1"; }
must() { if python3 "$TMP/check.py" "${@:2}"; then pass "$1"; else echo "  FAIL  $1"; FAIL=1; fi; }
mustnot() { if python3 "$TMP/check.py" "${@:2}" >/dev/null; then echo "  FAIL  $1"; FAIL=1; else pass "$1"; fi; }

must "K1-K3, K5 default render" "$TMP/default.yaml" "$WANT"
must "K4 an added namespace renders in the map literal" "$TMP/override.yaml" \
  "$(python3 -c 'import json,sys; m=json.loads(sys.argv[1]); m["team-a"]=["sso/","catalyst/"]; print(json.dumps(m))' "$WANT")"

for bad in '{"team-a":["sso"]}' '{"team-a":["sso/,catalyst/"]}' '{"team-a":[]}' '{"Team-A":["sso/"]}'; do
  if helm template external-secrets-stores "$CHART_DIR" --namespace "$NS" --set-json "legacyKeyMap=$bad" > /dev/null 2> "$TMP/err.txt"; then
    echo "  FAIL  K4 legacyKeyMap $bad rendered"; FAIL=1
  elif ! grep -q 'execution error at .*remote-key-scope-policy.yaml.*: legacyKeyMap' "$TMP/err.txt"; then
    echo "  FAIL  K4 legacyKeyMap $bad fails the render, but not by the check of legacyKeyMap: $(head -1 "$TMP/err.txt")"; FAIL=1
  else
    pass "K4 legacyKeyMap $bad fails the render"
  fi
done

# K6, K7 (SEC-207): the store's namespace condition and the second validation.
WANT_NS='["cnpg","external-secrets-system","gitea","grafana","harbor","kube-system","newapi","oidc-gate","openbao","powerdns-admin","shared-data"]'
REFS='(has(object.spec.secretStoreRef) ? [object.spec.secretStoreRef] : []) + (has(object.spec.secretStoreRefs) ? object.spec.secretStoreRefs : []) + (has(object.spec.data) ? object.spec.data.filter(d, has(d.sourceRef) && has(d.sourceRef.storeRef)).map(d, d.sourceRef.storeRef) : []) + (has(object.spec.dataFrom) ? object.spec.dataFrom.filter(f, has(f.sourceRef) && has(f.sourceRef.storeRef)).map(f, f.sourceRef.storeRef) : []) + (has(object.spec.dataTo) ? object.spec.dataTo.filter(d, has(d.storeRef)).map(d, d.storeRef) : [])'
VAL2="variables.ns in variables.storeNamespaces || variables.refs.all(r, !has(r.kind) || r.kind != 'ClusterSecretStore' || (!has(r.labelSelector) && has(r.name) && r.name != 'vault-region1') || (!has(r.name) && has(r.labelSelector) && !has(r.labelSelector.matchExpressions) && has(r.labelSelector.matchLabels) && r.labelSelector.matchLabels == {'catalyst.openova.io/store-scope': 'peer-region'}))"
POL='select(.kind == "ValidatingAdmissionPolicy" and .metadata.name == "external-secret-remote-key-scope")'
STORE='select(.kind == "ClusterSecretStore" and .metadata.name == "vault-region1")'

# K7: the consumers, read from the tree. One line each: <namespace, or org> <source>.
REPO="$(cd "$CHART_DIR/../../.." && pwd)"
KIT="$REPO/clusters/_template"
STORE_RE='(^|[^-a-z0-9])vault-region1([^-a-z0-9.]|$)'
grep -rlE --include='*.yaml' '^kind: HelmRelease' "$KIT" | xargs yq e "select(.kind == \"HelmRelease\") | [.spec.chart.spec.chart // \"-\", .spec.values.instance.namespace // .spec.targetNamespace // .metadata.namespace, .spec.values.sso.enabled == true and .spec.values.sso.skipClientUpsert != true, (.spec.values // {} | @json | test(\"$STORE_RE\"))] | @tsv" > "$TMP/hrs.tsv"
[ -s "$TMP/hrs.tsv" ] || { echo "FAIL: K7 no HelmRelease under $KIT"; exit 1; }
# The binder values of each chart of the kit that calls openova.dbBinder: the
# shape its HelmReleases or region files give it (regions, peers, static roles).
BINDER_VALUES='{"bp-chargeback": {"cnpg": {"enabled": true}}, "bp-ops-records": {}, "bp-notification": {},
 "bp-catalyst-platform": {"global": {"sovereignFQDN": "sovereign.example"}, "ingress": {"hosts": {"marketplace": {"host": "marketplace.sovereign.example"}}, "marketplace": {"enabled": true}}},
 "bp-cnpg-pair": {"cnpgPair": {"enabled": true, "image": {"tag": "16.3-23"}, "primary": {"region": "hw-a-rtz-prod"}, "replica": {"region": "hw-b-rtz-prod"}, "clusterMesh": {"enabled": true},
   "databaseCredentials": {"static": [{"serviceAccount": "app", "database": "app", "role": "app_user", "setRole": "app"}], "dynamic": [{"serviceAccount": "reports", "database": "app", "mode": "ro"}]}},
   "openova": {"topology": {"mode": "active-hot-standby", "self": "hw-a-rtz-prod", "primary": "hw-a-rtz-prod", "peers": ["hw-b-rtz-prod"]}}},
 "bp-wordpress-tenant": {"adminUser": {"email": "admin@acme.example.local"}, "openova": {"application": {"name": "blog", "namespace": "acme"}}},
 "bp-postgres": {"instance": {"name": "shared-pg", "namespace": "shared-data"}, "databases": [{"name": "app", "owner": "app"}],
   "databaseCredentials": {"static": [{"serviceAccount": "app", "database": "app", "role": "app_user", "setRole": "app"}], "dynamic": [{"serviceAccount": "reports", "database": "app", "mode": "ro"}]},
   "topology": {"crossRegion": true, "primary": {"region": "ha"}, "replica": {"region": "hb"}}, "secretRegions": {"selfRegion": "ra", "regions": "[\"ra\",\"rb\"]"}}}'
# binder_reads <chart dir>: true when the chart's render with its binder values
# names the store; a chart of the binder without binder values fails.
binder_reads() {
  local name ns
  name="$(yq '.name' "$1/Chart.yaml")"
  ns="$(awk -F'\t' -v c="$name" '$1 == c {print $2; exit}' "$TMP/hrs.tsv")"
  ns="${ns:-acme}" # a chart outside the kit installs into the namespace of an Organization
  yq -p=json -o=json ".[\"$name\"]" <<< "$BINDER_VALUES" > "$TMP/binder.json"
  grep -qv '^null$' "$TMP/binder.json" || { echo "FAIL: K7 $name calls openova.dbBinder and has no BINDER_VALUES" >&2; exit 1; }
  bash "$REPO/scripts/helm-dep.sh" build "$1" > /dev/null
  helm template k7 "$1" --namespace "$ns" --api-versions postgresql.cnpg.io/v1 -f "$TMP/binder.json" > "$TMP/binder.yaml"
  grep -q 'openbao-db-roles' "$TMP/binder.yaml" || { echo "FAIL: K7 the binder of $name does not render with its BINDER_VALUES" >&2; exit 1; }
  grep -qE "^[^#]*$STORE_RE" "$TMP/binder.yaml"
}
for cy in $(git -C "$REPO" ls-files -- 'platform/*/Chart.yaml' 'products/*/Chart.yaml'); do
  chart="$REPO/${cy%/Chart.yaml}"
  case "$chart" in */external-secrets-stores/chart | */secrets-lib/chart) continue ;; esac
  if ! grep -rqsE "^[^#]*$STORE_RE" "$chart/templates" "$chart/values.yaml"; then
    grep -rqsE 'include "openova\.db(Binder|Regions)' "$chart/templates" || continue
    binder_reads "$chart" || continue
  fi
  name="$(yq '.name' "$chart/Chart.yaml")"
  if [ "$name" = bp-sso-bridge ]; then # configmap-reconciler.yaml writes into each HelmRelease's namespace
    awk -F'\t' '$3 == "true" {print $2, "bp-sso-bridge for " $1}' "$TMP/hrs.tsv"; continue
  fi
  awk -F'\t' -v c="$name" '$1 == c {print $2, c; n++} END {if (!n) print "org", c}' "$TMP/hrs.tsv"
  if grep -rqs 'externalSecret.json' "$chart/templates"; then # the namespace declared to bp-sso-bridge
    yq '.. | select(tag == "!!map" and has("serviceRef")) | .serviceRef.namespace' "$chart/values.yaml" | sed "s/\$/ $name app registration/"
  fi
done > "$TMP/consumers.txt"
awk -F'\t' '$4 == "true" {print $2, $1 " values"}' "$TMP/hrs.tsv" >> "$TMP/consumers.txt"
grep -qv '^org ' "$TMP/consumers.txt" || { echo "FAIL: K7 no consumer found in the tree"; exit 1; }
echo "  K7 consumers: $(sort -u "$TMP/consumers.txt" | tr '\n' ';')"

CONSUMERS="$TMP/consumers.txt"
# store_check <render> <namespaces JSON>: K6 and K7 on one render.
store_check() {
  local f="$1" want="$2" e=0 conds list got ns from legacy
  conds="$(yq ea -o=json -I=0 "[$STORE | .spec.conditions]" "$f")"
  [ "$conds" = "[[{\"namespaces\":$want}]]" ] || { echo "    K6 store conditions $conds"; e=1; }
  got="$(yq ea -o=json -I=0 "[$STORE | .metadata.labels]" "$f")"
  case "$got" in *'"catalyst.openova.io/store-scope":"peer-region"'*) echo "    K6 vault-region1 carries the label of the peer stores"; e=1 ;; esac
  list="$(yq ea -o=json -I=0 "[$STORE | .spec.conditions[] | select(has(\"namespaces\")) | .namespaces[]]" "$f")"
  got="$(yq ea "[$POL | .spec.variables[] | select(.name == \"storeNamespaces\") | .expression] | .[]" "$f")"
  [ "$got" = "$want" ] || { echo "    K6 variable storeNamespaces $got"; e=1; }
  got="$(yq ea "[$POL | .spec.variables[] | select(.name == \"refs\") | .expression] | .[]" "$f")"
  [ "$got" = "$REFS" ] || { echo "    K6 variable refs $got"; e=1; }
  got="$(yq ea "[$POL | .spec.validations[1].expression] | .[]" "$f")"
  [ "$got" = "$VAL2" ] || { echo "    K6 second validation $got"; e=1; }
  got="$(yq ea "[$POL | .spec.validations[1].message] | .[]" "$f")"
  case "$got" in *values.legacyKeyMap*values.ownPrefixNamespaces*) ;; *) echo "    K6 second message $got"; e=1 ;; esac
  while read -r ns from; do
    case "$ns" in
      org) echo "    K7 $from installs into Organization namespaces, which the store does not serve"; e=1 ;;
      *) case "$list" in *"\"$ns\""*) ;; *) echo "    K7 $from uses the store in $ns, not served"; e=1 ;; esac ;;
    esac
  done < "$CONSUMERS"
  legacy="$(yq ea "[$POL | .spec.variables[] | select(.name == \"legacyMap\") | .expression] | .[]" "$f" | yq -p=json -o=json -I=0 'keys')"
  for ns in $(yq -p=json '.[]' <<< "$list"); do # every entry of ownPrefixNamespaces has a reader
    case "$legacy" in *"\"$ns\""*) continue ;; esac
    grep -q "^$ns " "$CONSUMERS" || { echo "    K7 $ns is listed in ownPrefixNamespaces and no reader in the tree names the store there"; e=1; }
  done
  return "$e"
}
# k7rejects <case> <render> <namespaces JSON> <message>: K6 holds and K7 fails with the message.
k7rejects() {
  local out
  out="$(store_check "$2" "$3" || true)"
  case "$out" in
    *K6*) echo "  FAIL  vacuity: the list $1 differs beyond K7: $out"; FAIL=1 ;;
    *"$4"*) pass "vacuity: K7 rejects a store list $1" ;;
    *) echo "  FAIL  vacuity: K7 accepts a store list $1"; FAIL=1 ;;
  esac
}
smust() { if store_check "${@:2}"; then pass "$1"; else echo "  FAIL  $1"; FAIL=1; fi; }
smustnot() { if store_check "${@:2}" >/dev/null; then echo "  FAIL  $1"; FAIL=1; else pass "$1"; fi; }
smust "K6, K7 default render" "$TMP/default.yaml" "$WANT_NS"
smust "K6 an added legacy namespace is served" "$TMP/override.yaml" "${WANT_NS%]},\"team-a\"]"
for bad in '["*"]' '[""]' '["Team-A"]' '["cnpg","cnpg"]' '["gitea"]' '"cnpg"' '[1]'; do
  if helm template external-secrets-stores "$CHART_DIR" --namespace "$NS" --set-json "ownPrefixNamespaces=$bad" > /dev/null 2> "$TMP/err.txt"; then
    echo "  FAIL  K6 ownPrefixNamespaces $bad rendered"; FAIL=1
  elif ! grep -q 'execution error at .*remote-key-scope-policy.yaml.*: ownPrefixNamespaces' "$TMP/err.txt"; then
    echo "  FAIL  K6 ownPrefixNamespaces $bad fails the render, but not by its check: $(head -1 "$TMP/err.txt")"; FAIL=1
  else
    pass "K6 ownPrefixNamespaces $bad fails the render"
  fi
done

# Each mutation must change the render, or its rejection proves nothing.
mutate() {
  local name="$1" script="$2"
  python3 -c "$script" "$TMP/default.yaml" "$TMP/$name.yaml"
  if cmp -s "$TMP/default.yaml" "$TMP/$name.yaml"; then echo "  FAIL  vacuity: mutation $name changed nothing"; FAIL=1; fi
}
mutate warn 'import sys; s=open(sys.argv[1]).read(); open(sys.argv[2],"w").write(s.replace("validationActions: [\"Deny\"]", "validationActions: [\"Warn\"]"))'
mustnot "vacuity: a binding that only warns is rejected" "$TMP/warn.yaml" "$WANT"
mutate short 'import sys; s=open(sys.argv[1]).read(); open(sys.argv[2],"w").write(s.replace("\"harbor\":[\"sso/\"],", ""))'
mustnot "vacuity: a map without harbor is rejected" "$TMP/short.yaml" "$WANT"
mutate paramkind 'import sys; s=open(sys.argv[1]).read(); open(sys.argv[2],"w").write(s.replace("  failurePolicy: Fail\n", "  failurePolicy: Fail\n  paramKind:\n    apiVersion: v1\n    kind: ConfigMap\n", 1))'
mustnot "vacuity: a policy with a parameter kind is rejected" "$TMP/paramkind.yaml" "$WANT"
mutate paramref 'import sys; s=open(sys.argv[1]).read(); open(sys.argv[2],"w").write(s.replace("  validationActions: [\"Deny\"]\n", "  validationActions: [\"Deny\"]\n  paramRef:\n    name: eso-legacy-key-map\n    parameterNotFoundAction: Deny\n", 1))'
mustnot "vacuity: a binding with a parameter reference is rejected" "$TMP/paramref.yaml" "$WANT"
smutate() {
  sed "$2" "$TMP/default.yaml" > "$TMP/$1.yaml"
  if cmp -s "$TMP/default.yaml" "$TMP/$1.yaml"; then echo "  FAIL  vacuity: mutation $1 changed nothing"; FAIL=1; fi
}
mutate orgleftout 'import sys; s=open(sys.argv[1]).read(); open(sys.argv[2],"w").write(s.replace("  validationActions: [\"Deny\"]\n", "  validationActions: [\"Deny\"]\n  matchResources:\n    namespaceSelector:\n      matchExpressions:\n        - key: openova.io/organization\n          operator: DoesNotExist\n", 1))'
mustnot "vacuity: a binding that leaves the Organizations out is rejected" "$TMP/orgleftout.yaml" "$WANT"
smutate orgserved 's/^  conditions:$/  conditions:\n    - namespaceSelector: {matchExpressions: [{key: openova.io\/organization, operator: Exists}]}/'
smustnot "vacuity: a store that serves the Organizations is rejected" "$TMP/orgserved.yaml" "$WANT_NS"
{ cat "$TMP/consumers.txt"; echo "org bp-example"; } > "$TMP/consumers-org.txt"
CONSUMERS="$TMP/consumers-org.txt"
k7rejects "with a reader in an Organization" "$TMP/default.yaml" "$WANT_NS" "K7 bp-example installs into Organization namespaces"
CONSUMERS="$TMP/consumers.txt"
smutate open 's/- expression: "variables\.ns in variables\.storeNamespaces .*/- expression: "true"/'
smustnot "vacuity: a second validation that admits everything is rejected" "$TMP/open.yaml" "$WANT_NS"
smutate peerlabel 's/^    catalyst.openova.io\/secret-backend: openbao$/&\n    catalyst.openova.io\/store-scope: peer-region/'
smustnot "vacuity: vault-region1 with the peer stores' label is rejected" "$TMP/peerlabel.yaml" "$WANT_NS"
smutate noshared 's/,"shared-data"//g'
k7rejects "without shared-data" "$TMP/noshared.yaml" "${WANT_NS%,\"shared-data\"]}]" "K7 bp-postgres uses the store in shared-data"
helm template external-secrets-stores "$CHART_DIR" --namespace "$NS" \
  --set-json 'ownPrefixNamespaces=["cnpg","external-secrets-system","ops-records","shared-data"]' > "$TMP/opsrecords.yaml"
k7rejects "with ops-records" "$TMP/opsrecords.yaml" "${WANT_NS/\"openbao\",/\"openbao\",\"ops-records\",}" "K7 ops-records is listed"
# binder_stops <case> <binder values JSON> <message>: binder_reads of bp-chargeback stops with the message.
binder_stops() {
  local out
  if out="$( (BINDER_VALUES="$2" binder_reads "$REPO/products/chargeback/chart") 2>&1)"; then out="reader: $out"; fi
  case "$out" in
    *"$3"*) pass "vacuity: K7 stops on bp-chargeback $1" ;;
    *) echo "  FAIL  vacuity: K7 goes on with bp-chargeback $1: $out"; FAIL=1 ;;
  esac
}
binder_stops "without binder values" '{}' "bp-chargeback calls openova.dbBinder and has no BINDER_VALUES"
binder_stops "with values its chart refuses to render" '{"bp-chargeback": {"cnpg": {"enabled": false}}}' "the binder of bp-chargeback does not render"

if [ "$FAIL" -ne 0 ]; then echo "FAIL: bp-external-secrets-stores remote-key scope render"; exit 1; fi
echo "PASS: bp-external-secrets-stores remote-key scope — admission rule, binding and legacy map render as specified"
