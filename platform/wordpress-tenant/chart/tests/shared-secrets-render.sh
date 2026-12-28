#!/usr/bin/env bash
# bp-wordpress-tenant — shared cross-region secrets render gate (0.5.1, Refs #7067).
#
# A two-region CNPG pair needs `<pair>-replication-ca` with the SAME bytes in
# every region. (`<pair>-app-credentials`, the owner password, is a value of
# platform/secrets-lib since SEC-213: tests/db-password-render.sh; its objects,
# labelled secrets.openova.io/library, are left out here.) The chart
# renders, per region:
#
#   S1  primary: the SEED — cert-manager self-signed CA (Issuer + Certificate)
#       + one PushSecret, no Password generator (the db-owner seed is gone),
#       updatePolicy=IfNotExists and deletionPolicy=None (write-once; never
#       regenerated, never deleted on a primary move);
#   S2  replica: NO seed object at all (only the writer pushes);
#   S3  every region: the ExternalSecret, reading the SAME remote keys in
#       both regions even though each region's release has a different name
#       (the HelmRelease is `<app>-<cluster>`) — the prefix is the PAIR
#       identity `openova/apps/<ns>/<cnpgClusterName>`;
#   S4  the seed writes exactly the keys/properties the ExternalSecrets read;
#   S5  swapped primary: the seed moves to B, A renders none;
#   S6  default fan-out (0.6.1): the seed pushes into storeRef (SecretStore
#       openbao, the namespace's own: vault-region1 serves no Organization, SEC-632)
#       AND vault-<peer> for every openova.topology.peers entry — A primary ⇒
#       [openbao, vault-<B>], B primary ⇒ [openbao, vault-<A>];
#       an explicit seed.secretStoreRefs replaces the list verbatim;
#   S7  storeRef.name="" ⇒ neither seed nor ExternalSecret; seed.enabled=false
#       ⇒ ExternalSecrets only; contract absent ⇒ none of it;
#   S8  every store the seed pushes into is the namespace's SecretStore openbao
#       (organization-controller renders it) or a ClusterSecretStore that
#       bp-external-secrets-stores actually renders in that region (rendered
#       from the same region registry), so the default needs no values.
#
# Vacuity: S1's body run against the replica render must FAIL, and S2's body
# against the primary render must FAIL.
#
# Usage: bash tests/shared-secrets-render.sh [CHART_DIR]
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
cd "$CHART_DIR"

if [ ! -d charts ] || [ "$(ls charts 2>/dev/null | wc -l)" -lt 2 ]; then
  helm dependency build >/dev/null
fi

A="hw-me-east-215-a-rtz-prod"
B="hw-me-east-215-b-rtz-prod"
COMMON=(
  --namespace acme
  --set smeDomain=acme.example.local
  --set adminUser.email=admin@acme.example.local
  --api-versions postgresql.cnpg.io/v1
  --api-versions cilium.io/v2
  --api-versions external-secrets.io/v1alpha1
  --api-versions external-secrets.io/v1
  --api-versions cert-manager.io/v1
)
topo() {  # $1 self  $2 primary  $3 peer
  printf '%s\n' --set openova.topology.mode=active-hot-standby \
    --set "openova.topology.self=$1" --set "openova.topology.primary=$2" \
    --set "openova.topology.peers={$3}" \
    --set database.topology.promotion.mechanism=manual
}
render() {  # $1 out, $2 release, rest = args
  local out="$1" rel="$2"; shift 2
  helm template "$rel" . "${COMMON[@]}" "$@" > "$out"
}

mapfile -t TA < <(topo "$A" "$A" "$B")
mapfile -t TB < <(topo "$B" "$A" "$A")
mapfile -t SA < <(topo "$A" "$B" "$B")
mapfile -t SB < <(topo "$B" "$B" "$A")
# Per-region release names, exactly as the application-controller names them.
render "$TMP/a-primary.yaml" "wordpress-rtz-a" "${TA[@]}"
render "$TMP/b-replica.yaml" "wordpress-rtz-b" "${TB[@]}"
render "$TMP/a-replica.yaml" "wordpress-rtz-a" "${SA[@]}"
render "$TMP/b-primary.yaml" "wordpress-rtz-b" "${SB[@]}" --set database.topology.promotionToken=T
render "$TMP/fanout.yaml" "wordpress-rtz-a" "${TA[@]}" \
  --set 'database.topology.sharedSecrets.seed.secretStoreRefs[0].name=vault-region1' \
  --set 'database.topology.sharedSecrets.seed.secretStoreRefs[1].name=vault-peer-b'
render "$TMP/nostore.yaml" "wordpress-rtz-a" "${TA[@]}" --set database.topology.sharedSecrets.externalSecret.storeRef.name=
render "$TMP/noseed.yaml" "wordpress-rtz-a" "${TA[@]}" --set database.topology.sharedSecrets.seed.enabled=false
render "$TMP/legacy.yaml" "wordpress"

# S8 — the stores chart, rendered per region from the same registry the
# bootstrap-kit slot 15a threads in (a JSON string, as Flux substitutes it).
STORES_DIR="$(cd "$CHART_DIR/../../external-secrets-stores/chart" && pwd)"
# It declares platform/kube-access-lib as a file:// dependency (#8403).
if ! ls "$STORES_DIR"/charts/kube-access-lib-*.tgz >/dev/null 2>&1; then
  helm dependency build "$STORES_DIR" >/dev/null
fi
stores() {  # $1 out $2 self $3 registry-json
  python3 -c 'import json,sys; print(json.dumps({"peerStores": {"selfRegion": sys.argv[1], "regions": sys.argv[2]}}))' "$2" "$3" > "$1.v.json"
  helm template external-secrets-stores "$STORES_DIR" --namespace external-secrets-system -f "$1.v.json" > "$1"
}
REG='[{"cloudRegion":"'"$A"'"},{"cloudRegion":"'"$B"'"}]'
stores "$TMP/stores-a.yaml" "$A" "$REG"
stores "$TMP/stores-b.yaml" "$B" "$REG"
stores "$TMP/stores-single.yaml" "$A" '[{"cloudRegion":"'"$A"'"}]'

cat > "$TMP/check.py" <<'PYEOF'
import sys, yaml, json
mode, path = sys.argv[1], sys.argv[2]
arg = sys.argv[3] if len(sys.argv) > 3 else ""
docs = [d for d in yaml.safe_load_all(open(path)) if d and ((d.get("metadata") or {}).get("labels") or {}).get("secrets.openova.io/library") != "secrets-lib"]
kind = lambda k: [d for d in docs if d.get("kind") == k]
errs = []
def ok(c, m):
    if not c: errs.append(m)
PREFIX = "openova/apps/acme/wordpress-db"
SEED_KINDS = ("PushSecret", "Password", "Issuer", "Certificate")

def es_keys(ds):
    out = set()
    for e in ds:
        for d in e["spec"].get("data", []):
            out.add((d["remoteRef"]["key"], d["remoteRef"]["property"]))
    return out

def ps_keys(ds):
    out = set()
    for p in ds:
        for d in p["spec"]["data"]:
            r = d["match"]["remoteRef"]
            out.add((r["remoteKey"], r["property"]))
    return out

if mode == "seed":                      # S1 + S4
    ps = kind("PushSecret")
    ok(len(ps) == 1, f"S1 want 1 PushSecret, got {len(ps)}")
    for p in ps:
        ok(p["spec"].get("updatePolicy") == "IfNotExists", f"S1 {p['metadata']['name']} must be IfNotExists (write-once)")
        ok(p["spec"].get("deletionPolicy") == "None", f"S1 {p['metadata']['name']} must keep the material on uninstall")
    ok(not kind("Password"), "S1 the db-owner Password generator is gone (SEC-213)")
    certs = kind("Certificate")
    ok(len(certs) == 1 and certs[0]["spec"].get("isCA") is True, "S1 want one isCA Certificate")
    ok(len(kind("Issuer")) == 1, "S1 want the self-signed Issuer")
    gen = [p for p in ps if "generatorRef" in p["spec"]["selector"]]
    ok(not gen, "S1 no PushSecret pushes from a generator (SEC-213)")
    want = {(PREFIX + "/replication-ca", "ca.crt"), (PREFIX + "/replication-ca", "ca.key")}
    ok(ps_keys(ps) == want, f"S4 seed writes {sorted(ps_keys(ps))}, want {sorted(want)}")
    ok(es_keys(kind("ExternalSecret")) == want, f"S4 readers read {sorted(es_keys(kind('ExternalSecret')))}, want {sorted(want)}")
elif mode == "noseed-replica":         # S2 + S3
    for k in SEED_KINDS:
        ok(not kind(k), f"S2 a replica rendered {k} — only the writer may push")
    want = {(PREFIX + "/replication-ca", "ca.crt"), (PREFIX + "/replication-ca", "ca.key")}
    ok(es_keys(kind("ExternalSecret")) == want, f"S3 replica reads {sorted(es_keys(kind('ExternalSecret')))}, want {sorted(want)}")
elif mode == "fanout":                  # S6 explicit override
    for p in kind("PushSecret"):
        names = [s["name"] for s in p["spec"]["secretStoreRefs"]]
        ok(names == ["vault-region1", "vault-peer-b"], f"S6 {p['metadata']['name']} stores {names}")
elif mode == "default-fanout":          # S6 default: self + one per topology peer
    want = arg.split(",")
    ps = kind("PushSecret")
    ok(len(ps) == 1, f"S6 want 1 PushSecret, got {len(ps)}")
    for p in ps:
        refs = p["spec"]["secretStoreRefs"]
        names = [s["name"] for s in refs]
        ok(names == want, f"S6 {p['metadata']['name']} stores {names}, want {want}")
        ok([s["kind"] for s in refs] == ["SecretStore"] + ["ClusterSecretStore"] * (len(refs) - 1), f"S6 {p['metadata']['name']} store kinds")
elif mode == "stores-exist":            # S8: arg = that region's bp-external-secrets-stores render
    have = {d["metadata"]["name"] for d in yaml.safe_load_all(open(arg)) if d and d.get("kind") == "ClusterSecretStore"}
    ps = kind("PushSecret")
    ok(ps, "S8 no PushSecret to check")
    for p in ps:
        for s in p["spec"]["secretStoreRefs"]:
            ok((s["kind"], s["name"]) == ("SecretStore", "openbao") or (s["kind"] == "ClusterSecretStore" and s["name"] in have), f"S8 {p['metadata']['name']} pushes into {s['name']}, which the region's stores chart does not render (has {sorted(have)})")
    for e in kind("ExternalSecret"):
        ok(e["spec"]["secretStoreRef"] == {"kind": "SecretStore", "name": "openbao"}, f"S8 {e['metadata']['name']} reads through {e['spec']['secretStoreRef']}, not the namespace's own store")
elif mode == "none":                    # S7
    for k in SEED_KINDS + ("ExternalSecret",):
        ok(not kind(k), f"S7 rendered {k}")
elif mode == "es-only":
    for k in SEED_KINDS:
        ok(not kind(k), f"S7 seed.enabled=false rendered {k}")
    ok(len(kind("ExternalSecret")) == 1, "S7 seed.enabled=false must keep the ExternalSecret")
else:
    raise SystemExit("bad mode " + mode)
if errs:
    print("\n".join("    " + e for e in errs)); sys.exit(1)
PYEOF

FAIL=0
pass() { echo "  PASS  $1"; }
must()     { if python3 "$TMP/check.py" "$2" "$3" "${4:-}"; then pass "$1"; else echo "  FAIL  $1"; FAIL=1; fi; }
must_not() { if python3 "$TMP/check.py" "$2" "$3" "${4:-}" >/dev/null; then echo "  FAIL  $1 (vacuous: passed on the wrong render)"; FAIL=1; else pass "$1"; fi; }

must     "S1/S4 A primary renders the write-once seed"      seed "$TMP/a-primary.yaml"
must_not "S1 vacuity: the replica render carries no seed"   seed "$TMP/b-replica.yaml"
must     "S2/S3 B replica: readers only"                    noseed-replica "$TMP/b-replica.yaml"
must_not "S2 vacuity: the primary render has a seed"        noseed-replica "$TMP/a-primary.yaml"
must     "S5 swapped: B primary renders the seed"           seed "$TMP/b-primary.yaml"
must     "S5 swapped: A replica renders none"               noseed-replica "$TMP/a-replica.yaml"
must     "S6 explicit seed.secretStoreRefs is used verbatim" fanout "$TMP/fanout.yaml"
must     "S6 default: A primary pushes to self + vault-B"   default-fanout "$TMP/a-primary.yaml" "openbao,vault-$B"
must     "S6 default: B primary pushes to self + vault-A"   default-fanout "$TMP/b-primary.yaml" "openbao,vault-$A"
must_not "S6 vacuity: A's fan-out is not B's"               default-fanout "$TMP/a-primary.yaml" "openbao,vault-$A"
must     "S8 A's push targets exist in A's stores render"   stores-exist "$TMP/a-primary.yaml" "$TMP/stores-a.yaml"
must     "S8 B's push targets exist in B's stores render"   stores-exist "$TMP/b-primary.yaml" "$TMP/stores-b.yaml"
must_not "S8 vacuity: A's targets vs a single-region stores render" stores-exist "$TMP/a-primary.yaml" "$TMP/stores-single.yaml"
must     "S7 storeRef.name empty: nothing"                  none "$TMP/nostore.yaml"
must     "S7 seed.enabled=false: ExternalSecrets only"      es-only "$TMP/noseed.yaml"
must     "S7 contract absent: nothing"                      none "$TMP/legacy.yaml"

# S3 across regions: the two regions' readers are byte-identical in their
# remote references although the releases differ in name.
ka="$(python3 -c "import yaml,sys,json;print(json.dumps(sorted((d['remoteRef']['key'],d['remoteRef']['property']) for e in yaml.safe_load_all(open(sys.argv[1])) if e and e.get('kind')=='ExternalSecret' for d in e['spec']['data'])))" "$TMP/a-primary.yaml")"
kb="$(python3 -c "import yaml,sys,json;print(json.dumps(sorted((d['remoteRef']['key'],d['remoteRef']['property']) for e in yaml.safe_load_all(open(sys.argv[1])) if e and e.get('kind')=='ExternalSecret' for d in e['spec']['data'])))" "$TMP/b-replica.yaml")"
if [ "$ka" = "$kb" ] && [ "$ka" != "[]" ]; then pass "S3 A and B read the same remote keys"; else echo "  FAIL  S3 A reads $ka, B reads $kb"; FAIL=1; fi

if [ "$FAIL" -ne 0 ]; then echo "FAIL: bp-wordpress-tenant shared-secrets render"; exit 1; fi
echo "PASS: bp-wordpress-tenant shared secrets — writer-only write-once seed, identical readers in every region"
