#!/usr/bin/env bash
# bp-external-secrets-stores — peer-region ClusterSecretStores (ADR-0015, Refs #7067).
#
# Rendered per region from the region registry, asserts:
#
#   S1  region A renders vault-<B> and NOT vault-<A>; region B renders
#       vault-<A> and NOT vault-<B>; vault-region1 (self) stays in both;
#   S2  vault-<peer> dials https://openbao-<peer>.openbao.svc.cluster.local:8202
#       (SEC-330, default listener stage) trusting ConfigMap openbao-listener-peer-ca
#       and authenticates with jwt mount jwt-peer-<self>, role
#       openbao-peer-push, token from the Secret openbao-peer-push-token of
#       the namespace that writes (the store names no namespace);
#   S3  the token is produced per namespace: a ClusterGenerator reads
#       identity/oidc/token/openbao-peer-push from THIS region's OpenBao as
#       the namespace's own eso-reader, and a ClusterExternalSecret keeps it
#       in every Organization namespace (by label) and in the platform
#       namespaces of peerStores.pushNamespaces; no central token. With that
#       list empty or null, the rule for Organization namespaces is the only
#       one left, and the peer stores and the generator are unchanged;
#   S4  single region / self unset / self not in the registry ⇒ only
#       vault-region1 (no peer store, no generator);
#   S5  three regions: two peer stores;
#   S6  CROSS-CHART CONTRACT with bp-openbao rendered for the PEER region:
#       the peer renders the Service this store dials (owner, with backends),
#       this region renders the selector-less stub of it, the peer renders a
#       jwt mount payload named jwt-peer-<self> whose role is the one this
#       store logs in as and whose policy opens the token's namespace only,
#       and this region's OpenBao issues tokens for that role's audience with
#       the caller's namespace and openova_region=<self>;
#   S7  the bootstrap kit's namespaces whose chart writes to a peer are
#       exactly peerStores.pushNamespaces (a missing one would never log in);
#   S8  in each namespace of peerStores.pushNamespaces the kit renders what the
#       token is minted with, exactly once: ServiceAccount eso-reader and the
#       CA mirror openbao-listener-trust. The slots' own values, two regions,
#       both region roles, before and after the owner logins of the shared
#       databases retire (ConfigMap bp-postgres-shared-retired).
#
# Vacuity: S1 against the single-region render must fail; S3 with one account
# for every namespace must fail, and with an empty list both the four listed
# namespaces and a rule that selects every namespace must fail; S7 with
# one namespace left out must fail; S8 without slot 16a must fail.
set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
BAO_DIR="$(cd "$CHART_DIR/../../openbao/chart" && pwd)"
ROOT="$(cd "$CHART_DIR/../../.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
if ! ls "$BAO_DIR"/charts/*.tgz >/dev/null 2>&1; then helm dependency build "$BAO_DIR" >/dev/null; fi

A="hw-me-east-215-a-rtz-prod"
B="hw-me-east-215-b-rtz-prod"
C="hw-me-east-215-c-rtz-prod"
REG2='[{"cloudRegion":"'"$A"'","provider":"huawei"},{"cloudRegion":"'"$B"'","provider":"huawei"}]'
REG3='["'"$A"'","'"$B"'","'"$C"'"]'
REG1='[{"cloudRegion":"'"$A"'"}]'

vals() {  # $1 file $2 key $3 self $4 regions — the registry as Flux substitutes it (a string)
  jq -n --arg k "$2" --arg s "$3" --arg r "$4" '{($k): {selfRegion: $s, regions: $r}}' > "$1"
}
stores() {  # $1 out $2 self $3 regions
  vals "$1.v.json" peerStores "$2" "$3"
  helm template external-secrets-stores "$CHART_DIR" --namespace external-secrets-system -f "$1.v.json" > "$1"
}
bao() {  # $1 out $2 self $3 regions
  vals "$1.v.json" peerTrust "$2" "$3"
  helm template openbao "$BAO_DIR" --namespace openbao --set autoUnseal.enabled=true -f "$1.v.json" > "$1"
}
stores "$TMP/a.yaml" "$A" "$REG2"
stores "$TMP/b.yaml" "$B" "$REG2"
stores "$TMP/c3.yaml" "$C" "$REG3"
stores "$TMP/single.yaml" "$A" "$REG1"
stores "$TMP/noself.yaml" "" "$REG2"
stores "$TMP/foreign.yaml" "hw-eu-west-1-a-rtz-prod" "$REG2"
bao "$TMP/bao-a.yaml" "$A" "$REG2"
bao "$TMP/bao-b.yaml" "$B" "$REG2"

cat > "$TMP/check.py" <<'PYEOF'
import json, re, sys, yaml
mode, path, self_id = sys.argv[1], sys.argv[2], sys.argv[3]
peers = [p for p in sys.argv[4].split(",") if p]
load = lambda p: [d for d in yaml.safe_load_all(open(p)) if d]
docs = load(path)
errs = []
def ok(c, m):
    if not c: errs.append(m)
def get(ds, kind, name):
    m = [d for d in ds if d["kind"] == kind and d["metadata"]["name"] == name]
    return m[0] if m else None
stores = sorted(d["metadata"]["name"] for d in docs if d["kind"] == "ClusterSecretStore")

if mode in ("peers", "contract"):
    ok(stores == sorted(["vault-region1"] + [f"vault-{p}" for p in peers]), f"S1/S5 stores {stores}, want vault-region1 + {peers}")
    ok(f"vault-{self_id}" not in stores, "S1 a region must not render a peer store for ITSELF")
    for p in peers:
        s = get(docs, "ClusterSecretStore", f"vault-{p}")
        if not s: continue
        v = s["spec"]["provider"]["vault"]
        ok(v["server"] == f"https://openbao-{p}.openbao.svc.cluster.local:8202" and v.get("caProvider") == {"type": "ConfigMap", "name": "openbao-listener-peer-ca", "key": "ca.crt", "namespace": "external-secrets-system"}, f"S2 vault-{p} server {v['server']} caProvider {v.get('caProvider')}")
        j = v["auth"].get("jwt", {})
        ok(j.get("path") == f"jwt-peer-{self_id}" and j.get("role") == "openbao-peer-push", f"S2 vault-{p} jwt auth {j}")
        ok(j.get("secretRef") == {"name": "openbao-peer-push-token", "key": "token"}, f"S2 vault-{p} token ref {j.get('secretRef')}")

if mode == "contract":     # S6 — argv[5] = this region's bp-openbao, argv[6] = the peer's
    mine, theirs = load(sys.argv[5]), load(sys.argv[6])
    p = peers[0]
    owner = get(theirs, "Service", f"openbao-{p}")
    ok(owner is not None and owner["spec"].get("selector", {}).get("openbao-active") == "true", f"S6 peer {p} must render the OWNER openbao-{p} with backends")
    stub = get(mine, "Service", f"openbao-{p}")
    ok(stub is not None and not stub["spec"].get("selector"), f"S6 this region must render the selector-less stub openbao-{p}")
    def desired(ds):
        cm = get(ds, "ConfigMap", "openbao-config-desired")
        data = cm["data"] if cm else {}
        return data, (lambda path: json.loads(data.get(path.replace("/", ".") + ".json", "{}")))
    d, pl = desired(theirs)
    ok(f"mount sys/auth/jwt-peer-{self_id}" in d.get("manifest", ""), f"S6 peer {p} has no jwt-peer-{self_id} mount for this store's auth path")
    role = pl(f"auth/jwt-peer-{self_id}/role/openbao-peer-push")
    ok(role.get("bound_claims") == {"openova_region": self_id} and role.get("bound_audiences") == ["openbao-peer-push"], f"S6 peer role binds {role}")
    ok(role.get("claim_mappings") == {"openova_namespace": "openova_namespace"} and role.get("token_policies") == [f"openbao-peer-push-{self_id}"], f"S6 the peer must take the namespace from the token {role}")
    pol = pl(f"sys/policies/acl/openbao-peer-push-{self_id}").get("policy", "")
    name = "{{identity.entity.aliases.AUTH_ACCESSOR_OF(jwt-peer-%s).metadata.openova_namespace}}" % self_id
    ok(re.findall(r'path "([^"]+)"', pol) == [f"secret/{t}/openova/apps/{name}/*" for t in ("data", "metadata")], f"S6 the peer must open the namespace of the token only: {pol}")
    ok(pl(f"auth/jwt-peer-{self_id}/config").get("oidc_discovery_url") == f"https://openbao-{self_id}.openbao.svc.cluster.local:8202/v1/identity/oidc", "S6 peer must discover THIS region's issuer")
    md, mpl = desired(mine)
    r = mpl("identity/oidc/role/openbao-peer-push")
    ok(r.get("client_id") == "openbao-peer-push" and r.get("template") == '{"openova_namespace":{{identity.entity.aliases.AUTH_ACCESSOR_KUBERNETES.metadata.service_account_namespace}},"openova_region":"%s"}' % self_id, f"S6 this region's issuer role {r}")
    ok(mpl("identity/oidc/config").get("issuer") == f"https://openbao-{self_id}.openbao.svc.cluster.local:8202", "S6 issuer must be the openbao-<self> Service the peer discovers")
    tok = mpl("auth/kubernetes/role/eso-ns")
    ok(tok.get("bound_service_account_names") == ["eso-reader"] and tok.get("bound_service_account_namespaces") == ["*"] and "openbao-peer-token" in tok.get("policies", []), f"S6 the generator's role eso-ns must mint the token for every namespace's eso-reader: {tok}")
elif mode == "none":
    ok(stores == ["vault-region1"], f"S4 stores {stores}, want only vault-region1")
    for kind in ("ClusterGenerator", "ClusterExternalSecret", "VaultDynamicSecret", "ExternalSecret"):
        ok(get(docs, kind, "openbao-peer-push-token") is None, f"S4 single region renders {kind} openbao-peer-push-token")
elif mode != "peers":
    raise SystemExit("bad mode")
if errs:
    print("\n".join("    " + e for e in errs)); sys.exit(1)
PYEOF

FAIL=0
pass() { echo "  PASS  $1"; }
must()     { if python3 "$TMP/check.py" "$@"; then pass "$MSG"; else echo "  FAIL  $MSG"; FAIL=1; fi; }
must_not() { if python3 "$TMP/check.py" "$@" >/dev/null; then echo "  FAIL  $MSG (vacuous)"; FAIL=1; else pass "$MSG"; fi; }

MSG="S1-S2 region A renders vault-B";            must peers "$TMP/a.yaml" "$A" "$B"
MSG="S1-S2 region B renders vault-A";            must peers "$TMP/b.yaml" "$B" "$A"
MSG="S5 three regions: C renders vault-A + B";   must peers "$TMP/c3.yaml" "$C" "$A,$B"
MSG="S4 single region: vault-region1 only";      must none "$TMP/single.yaml" "$A" ""
MSG="S4 selfRegion unset: vault-region1 only";   must none "$TMP/noself.yaml" "" ""
MSG="S4 self not in registry: vault-region1 only"; must none "$TMP/foreign.yaml" "x" ""
MSG="S6 A's vault-B matches B's OpenBao trust";  must contract "$TMP/a.yaml" "$A" "$B" "$TMP/bao-a.yaml" "$TMP/bao-b.yaml"
MSG="S6 B's vault-A matches A's OpenBao trust";  must contract "$TMP/b.yaml" "$B" "$A" "$TMP/bao-b.yaml" "$TMP/bao-a.yaml"
MSG="S1 vacuity: single region has no peer store"; must_not peers "$TMP/single.yaml" "$A" "$B"
MSG="S6 vacuity: A's store vs A's own OpenBao as the peer"; must_not contract "$TMP/a.yaml" "$A" "$B" "$TMP/bao-b.yaml" "$TMP/bao-a.yaml"

# S3: both objects whole. A field more or less is a finding, above all a
# namespace in the generator, or a selector that serves a namespace not meant.
cat > "$TMP/token.want.yaml" <<'YAML'
kind: VaultDynamicSecret
generator:
  vaultDynamicSecretSpec:
    method: GET
    path: identity/oidc/token/openbao-peer-push
    resultType: Data
    provider:
      server: https://openbao.openbao.svc.cluster.local:8202
      caProvider: {type: ConfigMap, name: openbao-listener-trust, key: ca.crt}
      auth: {kubernetes: {mountPath: kubernetes, role: eso-ns, serviceAccountRef: {name: eso-reader}}}
---
externalSecretName: openbao-peer-push-token
externalSecretMetadata: {annotations: {secrets.openova.io/register-id: peer-region-login}, labels: {catalyst.openova.io/component: external-secrets, catalyst.openova.io/secret-backend: openbao}}
namespaceSelectors:
  - matchExpressions: [{key: openova.io/organization, operator: Exists}]
  - matchExpressions: [{key: kubernetes.io/metadata.name, operator: In, values: [gitea, harbor, keycloak, shared-data]}]
externalSecretSpec:
  refreshInterval: 15m
  target: {name: openbao-peer-push-token, creationPolicy: Owner}
  dataFrom: [{sourceRef: {generatorRef: {apiVersion: generators.external-secrets.io/v1alpha1, kind: ClusterGenerator, name: openbao-peer-push-token}}}]
YAML
yq e -N -o=json -I0 'sort_keys(..)' "$TMP/token.want.yaml" > "$TMP/token.want"
token() {  # $1 render, $2 other wanted objects: exit 0 when its two token objects are the ones above and no central one is there
  yq e -N 'select(.metadata.name == "openbao-peer-push-token" and .kind != "ClusterGenerator" and .kind != "ClusterExternalSecret") | .kind' "$1" > "$TMP/token.central"
  yq e -N -o=json -I0 'select(.kind == "ClusterGenerator") | .spec | sort_keys(..)' "$1" > "$TMP/token.got"
  yq e -N -o=json -I0 'select(.kind == "ClusterExternalSecret") | .spec | sort_keys(..)' "$1" >> "$TMP/token.got"
  [ ! -s "$TMP/token.central" ] && diff "${2:-$TMP/token.want}" "$TMP/token.got"
}
for r in a b c3; do
  if token "$TMP/$r.yaml"; then pass "S3 $r: each namespace mints its own token, no central one"; else echo "  FAIL  S3 $r: the token's objects"; FAIL=1; fi
done
sed 's/^\( *\)name: eso-reader$/&\n\1namespace: external-secrets-system/' "$TMP/a.yaml" > "$TMP/central.yaml"
if cmp -s "$TMP/a.yaml" "$TMP/central.yaml" || token "$TMP/central.yaml" > /dev/null; then echo "  FAIL  S3 vacuity: one account for every namespace is not found"; FAIL=1; else pass "S3 vacuity: one account for every namespace is found"; fi
# No platform namespace listed: the rule for Organizations alone. An empty rule
# or an empty selector would serve every namespace of the cluster instead.
jq -c 'if .namespaceSelectors then .namespaceSelectors |= .[:1] else . end' "$TMP/token.want" > "$TMP/token.want.empty"
for v in '[]' null; do
  jq --argjson v "$v" '.peerStores.pushNamespaces = $v' "$TMP/a.yaml.v.json" > "$TMP/empty.v.json"
  if helm template external-secrets-stores "$CHART_DIR" --namespace external-secrets-system -f "$TMP/empty.v.json" > "$TMP/empty.yaml" \
    && token "$TMP/empty.yaml" "$TMP/token.want.empty" && python3 "$TMP/check.py" peers "$TMP/empty.yaml" "$A" "$B"; then pass "S3 pushNamespaces $v: the rule for Organizations alone"
  else echo "  FAIL  S3 pushNamespaces $v: not the rule for Organizations alone"; FAIL=1; fi
done
yq e '(select(.kind == "ClusterExternalSecret") | .spec.namespaceSelectors) += [{"matchExpressions": []}]' "$TMP/empty.yaml" > "$TMP/every.yaml"
for w in a every; do
  if token "$TMP/$w.yaml" "$TMP/token.want.empty" > "$TMP/$w.diff"; then echo "  FAIL  S3 vacuity: with an empty list, the namespaces of $w.yaml are not found"; FAIL=1
  else pass "S3 vacuity: with an empty list, the namespaces of $w.yaml are found"; fi
done

# The kit's slots as Flux substitutes them: the variables in the raw text, then
# the default of every other one (twice, an inner default first).
NAMESPACES="$(yq e '.peerStores.pushNamespaces[]' "$CHART_DIR/values.yaml")"
kit() {  # $1 out dir $2 region role
  local f
  mkdir -p "$1"
  for f in "$ROOT"/clusters/_template/bootstrap-kit/*.yaml; do
    sed -E -e 's|\$\{SOVEREIGN_REGION_CANONICAL_LABEL(:?[=-][^}]*)?\}|'"$A"'|g' -e 's|\$\{SOVEREIGN_REGIONS_JSON(:?[=-][^}]*)?\}|'"$REG2"'|g' \
      -e 's|\$\{SOVEREIGN_REGION_ROLE(:?[=-][^}]*)?\}|'"$2"'|g' -e 's|\$\{SOVEREIGN_FQDN(:?[=-][^}]*)?\}|sovereign.example|g' \
      -e 's|\$\{SOVEREIGN_ENABLE_SHARED_PG(:?[=-][^}]*)?\}|true|g' \
      -e 's/\$\{[A-Za-z0-9_]+(:?[=-]([^}$]*))?\}/\2/g' -e 's/\$\{[A-Za-z0-9_]+(:?[=-]([^}$]*))?\}/\2/g' "$f" > "$1/$(basename "$f")"
  done
}
kit "$TMP/kit-primary" primary
kit "$TMP/kit-secondary" secondary
hr='select(.kind == "HelmRelease" and .metadata.name == strenv(N))'

# S7: the kit's slots whose chart writes to the peers, against pushNamespaces.
# The database engine's copies cross regions when the chart hands it the
# regions and the slot names a credential (postgres, cnpg-pair).
writes() {  # $1 chart $2 file of the slot's HelmRelease
  local d
  : > "$TMP/templates"
  for d in "$ROOT/platform/$1/chart/templates" "$ROOT/products/$1/chart/templates"; do
    [ ! -d "$d" ] || find "$d" -type f -exec cat {} + | perl -0777 -pe 's/\{\{-? ?\/\*.*?\*\/ ?-?\}\}//gs' >> "$TMP/templates"
  done
  if grep -qE '"pushToPeers" true|^kind: PushSecret' "$TMP/templates"; then return 0; fi
  grep -qE '"openova\.dbBinder".*"regions"' "$TMP/templates" && grep -qE '^ *databaseCredentials:' "$2"
}
SLOTS=0
: > "$TMP/writers"
for f in "$TMP"/kit-primary/*.yaml; do
  yq e -N 'select(.kind == "HelmRelease") | .metadata.name + " " + .spec.chart.spec.chart + " " + .spec.targetNamespace' "$f" > "$TMP/releases"
  while read -r name chart ns; do
    case "$chart" in bp-*) ;; *) continue ;; esac
    SLOTS=$((SLOTS + 1))
    case "$chart" in bp-external-secrets | bp-external-secrets-stores) continue ;; esac
    N="$name" yq e "$hr" "$f" > "$TMP/hr.yaml"
    if writes "${chart#bp-}" "$TMP/hr.yaml"; then echo "${ns:-$name-names-no-targetNamespace}" >> "$TMP/writers"; fi
  done < "$TMP/releases"
done
sort -u -o "$TMP/writers" "$TMP/writers"
if [ "$SLOTS" -ge 20 ] && [ "$(sort <<< "$NAMESPACES")" = "$(cat "$TMP/writers")" ]; then pass "S7 every kit namespace that writes to a peer has its login"
else echo "  FAIL  S7 $SLOTS slots; the charts that write to a peer install into: $(tr '\n' ' ' < "$TMP/writers"); peerStores.pushNamespaces: $(tr '\n' ' ' <<< "$NAMESPACES")"; FAIL=1; fi
if [ "$(sort <<< "$NAMESPACES" | grep -vx gitea)" = "$(cat "$TMP/writers")" ]; then echo "  FAIL  S7 vacuity: a namespace left out is not found"; FAIL=1; else pass "S7 vacuity: a namespace left out is found"; fi

# S8: what the ClusterGenerator names in the namespace it serves. The releases
# are every kit HelmRelease that installs into a listed namespace.
for c in "$ROOT/platform/gitea/chart" "$ROOT/platform/harbor/chart" "$ROOT/platform/keycloak/chart" "$ROOT/platform/postgres/chart"; do
  # A chart may carry one dependency in the tree (keycloak) and lack another.
  case "$(helm dependency list "$c")" in *missing*) bash "$ROOT/scripts/helm-dep.sh" build "$c" > /dev/null ;; esac
done
objects() {  # $1 region role $2 owner logins retired: "<release> <namespace> <object>" per line
  local f name chart ns rel set
  for f in "$TMP/kit-$1"/*.yaml; do
    yq e -N 'select(.kind == "HelmRelease") | .metadata.name + " " + .spec.chart.spec.chart + " " + .spec.targetNamespace + " " + .spec.releaseName' "$f" > "$TMP/releases"
    while read -r name chart ns rel; do
      grep -qxF -- "${ns:-none}" <<< "$NAMESPACES" || continue
      N="$name" yq e "$hr | .spec.values" "$f" > "$TMP/values.yaml"
      set="$(N="$name" yq e "$hr"' | .spec.valuesFrom[] | select(.name == "bp-postgres-shared-retired") | .name' "$f")"
      if [ "$2" = false ] || [ -z "$set" ]; then set=global.unused=true; else set=rolePasswords.retired=true; fi
      if ! helm template "$rel" "$ROOT/platform/${chart#bp-}/chart" --namespace "$ns" --api-versions postgresql.cnpg.io/v1 -f "$TMP/values.yaml" --set "$set" > "$TMP/release.yaml" 2> "$TMP/release.err"; then
        echo "$name $ns does-not-render: $(tail -n 1 "$TMP/release.err")"; continue
      fi
      # An upstream chart ends a line with a tab, which Helm takes and a strict reader refuses.
      sed -i -E 's/[ \t]+$//' "$TMP/release.yaml"
      N="$name" yq e -N 'select((.kind == "ServiceAccount" and .metadata.name == "eso-reader") or (.kind == "ConfigMap" and .metadata.name == "openbao-listener-trust")) | strenv(N) + " " + .metadata.namespace + " " + .metadata.name' "$TMP/release.yaml"
      N="$name" yq e -N 'select(.kind == "PushSecret") | strenv(N) + " " + .metadata.namespace + " push:" + .spec.secretStoreRefs[].name' "$TMP/release.yaml"
    done < "$TMP/releases"
  done
}
judge() {  # $1 file of objects $2 region role: one line per fault
  local n o c
  grep -F does-not-render "$1" || true
  for n in $NAMESPACES; do
    for o in eso-reader openbao-listener-trust; do
      c="$(grep -cE "^[^ ]+ $n $o\$" "$1" || true)"
      [ "$c" = 1 ] || echo "namespace $n: $o is rendered by $c releases, want one"
    done
    [ "$2" != primary ] || grep -qxE "[^ ]+ $n push:vault-$B" "$1" || echo "namespace $n: no PushSecret into the peer's store, so the case proves nothing"
  done
}
for role in primary secondary; do
  for retired in false true; do
    objects "$role" "$retired" > "$TMP/objects-$role-$retired"
    faults="$(judge "$TMP/objects-$role-$retired" "$role")"
    if [ -z "$faults" ]; then pass "S8 $role, owner logins retired=$retired: each pushing namespace holds its reader and the CA once"
    else echo "  FAIL  S8 $role, owner logins retired=$retired"; echo "    ${faults//$'\n'/$'\n'    }"; FAIL=1; fi
  done
done
grep -v '^bp-postgres-shared ' "$TMP/objects-primary-true" > "$TMP/without" || true
judge "$TMP/without" primary > "$TMP/without.faults"
if grep -qxF "namespace shared-data: eso-reader is rendered by 0 releases, want one" "$TMP/without.faults"; then pass "S8 vacuity: shared-data without slot 16a is found"
else echo "  FAIL  S8 vacuity: shared-data without slot 16a is not found"; FAIL=1; fi

if [ "$FAIL" -ne 0 ]; then echo "FAIL: bp-external-secrets-stores peer stores"; exit 1; fi
echo "PASS: bp-external-secrets-stores — one store per peer region, contract-matched with bp-openbao"
