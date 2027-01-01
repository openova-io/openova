#!/usr/bin/env bash
# bp-openbao — peer-region trust render gate (ADR-0015, Refs #7067).
#
# Each region runs its own OpenBao; the primary of a multi-region Application
# writes the shared material into every region's OpenBao. Rendered per region
# from the region registry (peerTrust.selfRegion + peerTrust.regions), this
# test asserts:
#
#   P1  region A renders the OWNER Service openbao-<A> (ClusterMesh global,
#       shared, selector = the active OpenBao server, ClusterIP) and a
#       selector-less stub openbao-<B> (global, shared=false); B mirrors it;
#   P2  A's declarative desired state (ConfigMap openbao-config-desired):
#       issuer = https://openbao-<A>…:8202, identity role aud =
#       openbao-peer-push + claims openova_region=<A> and openova_namespace =
#       the caller's own namespace; per PEER a jwt mount +
#       config whose oidc_discovery_url is the PEER's issuer (and probes it)
#       and a role binding openova_region=<peer> — never self;
#   P3  the push policy of each peer grants create/update/read on
#       secret/{data,metadata}/openova/apps/<the token's namespace>/* only: no
#       delete, nothing wider; the former region-wide policy is refused;
#   P4  each namespace's eso-reader mints its own token (role eso-ns), no
#       central account does, and the main external-secrets role keeps
#       exactly read + push; the openbao-config Deployment applies it;
#   P5  ingress CNP admits ESO + peer OpenBao from any ClusterMesh cluster on
#       8202 only; egress CNP lets OpenBao reach peers' OpenBao on 8202;
#   P6  no Service of type NodePort and no nodePort field anywhere;
#   P7  single region / self unset / self not in the registry ⇒ NOTHING of
#       the above renders (and the desired state has no peer op);
#   P8  three regions: two stubs, two jwt mounts;
#   P9  both CNPs set enableDefaultDeny false in both directions, and the
#       chart renders no Cilium policy that turns default-deny on: on a fresh
#       installation they are the only policies on the server until
#       bp-plane-isolation lands (#7901).
#   P10 SEC-200 — per namespace of peerTrust.birthNamespaces and
#       per peer: policy secrets-birth-peer-<ns> (create below mounted/data/
#       <ns>/ and secret/data/openova/apps/<ns>/, nothing else; SEC-254),
#       written before role secrets-birth-<ns> on
#       jwt-peer-<peer> (claims openova_region=<peer> + openova_namespace=
#       <ns>, audience openbao-peer-birth-<ns>); the identity role
#       openbao-peer-birth-<ns> names <ns> and this region; the local policy
#       secrets-birth lets a Job mint only its own namespace's token;
#   P11 the ingress admits the birth Job (secrets-birth) of any namespace
#       from any ClusterMesh cluster;
#   P12 one region: role secrets-birth (create + metadata read below its
#       namespace of mounted/ and, SEC-254, of the apps prefix; audience
#       openbao) and no peer op;
#   P13 a namespace name that is not a DNS label fails the render;
#   P14 the ingress admits the cutover's ownership-pivot step (namespace
#       catalyst AND pod label cutover.openova.io/step=ownership-pivot) from
#       any ClusterMesh cluster on 8202, and no catalyst Pod without it;
#   P15 (SVC-638) with gitClients.enabled the ingress admits the
#       organization-controller of any ClusterMesh cluster, and no other Pod of
#       catalyst-system; by default no Pod of catalyst-system at all.
#
# Vacuity: P1's assertions run against the single-region render must fail.
set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
cd "$CHART_DIR"
if ! ls charts/*.tgz >/dev/null 2>&1; then helm dependency build >/dev/null; fi

A="hw-me-east-215-a-rtz-prod"
B="hw-me-east-215-b-rtz-prod"
C="hw-me-east-215-c-rtz-prod"
REG2='[{"cloudRegion":"'"$A"'","provider":"huawei"},{"cloudRegion":"'"$B"'","provider":"huawei"}]'
REG3='["'"$A"'","'"$B"'","'"$C"'"]'
REG1='[{"cloudRegion":"'"$A"'"}]'

render() {  # $1 out, $2 self, $3 regions — passed exactly as Flux substitutes them (a string)
  python3 -c 'import json,sys; print(json.dumps({"peerTrust": {"selfRegion": sys.argv[1], "regions": sys.argv[2]}}))' "$2" "$3" > "$1.values.json"
  helm template openbao . --namespace openbao \
    -f "$1.values.json" > "$1"
}
render "$TMP/a.yaml" "$A" "$REG2"
render "$TMP/b.yaml" "$B" "$REG2"
render "$TMP/c3.yaml" "$C" "$REG3"
render "$TMP/single.yaml" "$A" "$REG1"
render "$TMP/noself.yaml" "" "$REG2"
render "$TMP/foreign.yaml" "hw-eu-west-1-a-rtz-prod" "$REG2"

cat > "$TMP/check.py" <<'PYEOF'
import json, re, sys, yaml
mode, path, self_id, peers = sys.argv[1], sys.argv[2], sys.argv[3], [p for p in sys.argv[4].split(",") if p]
docs = [d for d in yaml.safe_load_all(open(path)) if d]
errs = []
def ok(c, m):
    if not c: errs.append(m)
def get(kind, name):
    m = [d for d in docs if d["kind"] == kind and d["metadata"]["name"] == name]
    return m[0] if m else None
host = lambda r: f"openbao-{r}.openbao.svc.cluster.local"

if mode == "peers":
    own = get("Service", f"openbao-{self_id}")
    ok(own is not None, f"P1 owner Service openbao-{self_id} missing")
    if own:
        a = own["metadata"].get("annotations", {})
        ok(a.get("service.cilium.io/global") == "true" and a.get("service.cilium.io/shared") == "true", "P1 owner must be global + shared")
        ok(own["spec"].get("type") == "ClusterIP", "P1 owner must be ClusterIP")
        ok(own["spec"].get("selector", {}).get("openbao-active") == "true", "P1 owner must select the ACTIVE OpenBao")
    for p in peers:
        s = get("Service", f"openbao-{p}")
        ok(s is not None, f"P1 stub openbao-{p} missing")
        if s:
            ok(not s["spec"].get("selector"), f"P1 stub openbao-{p} must have NO selector (no local backends)")
            a = s["metadata"].get("annotations", {})
            ok(a.get("service.cilium.io/global") == "true" and a.get("service.cilium.io/shared") == "false", f"P1 stub openbao-{p} must be global, shared=false")
    stubs = [d["metadata"]["name"] for d in docs if d["kind"] == "Service" and d["metadata"].get("labels", {}).get("catalyst.openova.io/component") == "openbao-region-service-stub"]
    ok(sorted(stubs) == sorted(f"openbao-{p}" for p in peers), f"P1/P8 stubs {stubs} != peers {peers}")

    cm = get("ConfigMap", "openbao-config-desired")
    ok(cm is not None, "P2 openbao-config-desired ConfigMap missing")
    d = cm["data"] if cm else {}
    man = [l.split() for l in d.get("manifest", "").splitlines() if l.strip()]
    pl = lambda path: json.loads(d.get(path.replace("/", ".") + ".json", "{}"))
    if cm:
        ok(pl("identity/oidc/config").get("issuer") == f"https://{host(self_id)}:8202", "P2 issuer must be this region's openbao-<self>")
        role = pl("identity/oidc/role/openbao-peer-push")
        ok(role.get("client_id") == "openbao-peer-push" and role.get("key") == "openbao-peer-push", "P2 identity role aud/key")
        ok(role.get("template") == '{"openova_namespace":{{identity.entity.aliases.AUTH_ACCESSOR_KUBERNETES.metadata.service_account_namespace}},"openova_region":"%s"}' % self_id, "P2 identity token must claim the caller's namespace and openova_region=<self>")
        ok("openbao-peer-push" in pl("identity/oidc/key/openbao-peer-push").get("allowed_client_ids", []), "P2 key must allow the audience")
        mounts = sorted(o[1] for o in man if o[0] == "mount")
        ok(mounts == sorted(f"sys/auth/jwt-peer-{p}" for p in peers), f"P2/P8 jwt mounts {mounts} != peers {peers}")
        ok(all(f"jwt-peer-{self_id}" not in o[1] for o in man), "P2 a region must not trust ITSELF as a peer")
        for p in peers:
            disc = f"https://{host(p)}:8202/v1/identity/oidc"
            c = pl(f"auth/jwt-peer-{p}/config")
            ok(c.get("oidc_discovery_url") == disc, f"P2 jwt-peer-{p} must discover the PEER issuer, got {c}")
            ops = [o for o in man if f"jwt-peer-{p}" in o[1]]
            ok(len(ops) == 6 and all(len(o) == 3 and o[2] == disc + "/.well-known/openid-configuration" for o in ops), f"P2 jwt-peer-{p} ops must wait on the peer's discovery URL: {ops}")
            r = pl(f"auth/jwt-peer-{p}/role/openbao-peer-push")
            ok(r.get("bound_claims") == {"openova_region": p}, f"P2 jwt-peer-{p} role must bind openova_region={p}")
            ok(r.get("bound_audiences") == ["openbao-peer-push"] and r.get("token_policies") == [f"openbao-peer-push-{p}"] and r.get("claim_mappings") == {"openova_namespace": "openova_namespace"}, f"P2 jwt-peer-{p} role aud/policy/claim {r}")
        pol = pl("sys/policies/acl/openbao-peer-push").get("policy", "")
        paths = dict(re.findall(r'path "([^"]+)" \{\s*capabilities = \[([^\]]*)\]', pol))
        ok(set(paths) == {"secret/data/openova/apps/*", "secret/metadata/openova/apps/*"}, f"P3 push policy paths {sorted(paths)}")
        ok(all(v == '"deny"' for v in paths.values()), f"P3 the region-wide push policy must be refused: {paths}")
        ok(not pl("auth/kubernetes/role/openbao-peer-token"), "P4 no central account may mint the push token")
        tok = pl("auth/kubernetes/role/eso-ns")
        ok(tok.get("bound_service_account_names") == ["eso-reader"] and tok.get("policies") == ["eso-ns", "openbao-peer-token"], f"P4 eso-ns role {tok}")
        eso = pl("auth/kubernetes/role/external-secrets")
        ok(eso.get("policies") == ["external-secrets-read", "external-secrets-push"], f"P4 main ESO role policies {eso.get('policies')}")
    dep = get("Deployment", "openbao-config")
    ok(dep is not None, "P4 openbao-config Deployment missing")

    ing = get("CiliumNetworkPolicy", "openbao-allow-peer-region-ingress")
    egr = get("CiliumNetworkPolicy", "openbao-allow-peer-region-egress")
    ok(ing is not None and egr is not None, "P5 peer ingress/egress CNPs missing")
    if ing:
        rule = ing["spec"]["ingress"][0]
        ports = [p["port"] for tp in rule["toPorts"] for p in tp["ports"]]
        ok(ports == ["8202"], f"P5 ingress ports {ports}")
        frm = rule["fromEndpoints"]
        ok(any(f["matchLabels"].get("k8s:io.kubernetes.pod.namespace") == "external-secrets-system" for f in frm), "P5 ingress must admit ESO")
        ok(all(any(e["key"] == "io.cilium.k8s.policy.cluster" for e in f.get("matchExpressions", [])) for f in frm), "P5 ingress must match any ClusterMesh cluster")
    if egr:
        ports = [p["port"] for r in egr["spec"]["egress"] for tp in r["toPorts"] for p in tp["ports"]]
        ok(ports == ["8202"], f"P5 egress ports {ports}")
    # P9 (#7901): both policies only add an allow. A CiliumNetworkPolicy with
    # rules and no enableDefaultDeny denies everything else in its direction
    # for the pods it selects; these two must never be what closes the server.
    additive = {"ingress": False, "egress": False}
    for cnp in (ing, egr):
        if cnp:
            ok(cnp["spec"].get("enableDefaultDeny") == additive,
               f"P9 {cnp['metadata']['name']} must set enableDefaultDeny ingress=false egress=false, "
               f"got {cnp['spec'].get('enableDefaultDeny')}")
    closing = [f"{d['kind']}/{d['metadata']['name']}" for d in docs
               if d["kind"] in ("CiliumNetworkPolicy", "CiliumClusterwideNetworkPolicy")
               and (d.get("spec") or {}).get("enableDefaultDeny") != additive]
    ok(not closing, f"P9 the chart renders a Cilium policy that turns default-deny on: {closing}")
elif mode == "none":
    names = [f"{d['kind']}/{d['metadata']['name']}" for d in docs
             if "peer" in d["metadata"]["name"] or d["metadata"]["name"].startswith("openbao-hw-")]
    ok(not names, f"P7 single-region render carries peer objects: {names}")
    cm = get("ConfigMap", "openbao-config-desired")
    man = cm["data"]["manifest"] if cm else "MISSING"
    ok(cm is not None, "P7 the desired state must still render (single region)")
    ok("peer" not in man and "identity/oidc" not in man, f"P7 single-region desired state carries peer ops: {man}")
else:
    raise SystemExit("bad mode")

for d in docs:   # P6 — every mode
    if d["kind"] == "Service":
        ok(d["spec"].get("type", "ClusterIP") != "NodePort", f"P6 {d['metadata']['name']} is a NodePort")
        ok(all("nodePort" not in p for p in d["spec"].get("ports", [])), f"P6 {d['metadata']['name']} carries a nodePort")
if errs:
    print("\n".join("    " + e for e in errs)); sys.exit(1)
PYEOF

FAIL=0
pass() { echo "  PASS  $1"; }
must()     { if python3 "$TMP/check.py" "$2" "$3" "$4" "$5"; then pass "$1"; else echo "  FAIL  $1"; FAIL=1; fi; }
must_not() { if python3 "$TMP/check.py" "$2" "$3" "$4" "$5" >/dev/null; then echo "  FAIL  $1 (vacuous)"; FAIL=1; else pass "$1"; fi; }

must     "P1-P6 region A: owner openbao-A, stub + trust for B"    peers "$TMP/a.yaml" "$A" "$B"
must     "P1-P6 region B: owner openbao-B, stub + trust for A"    peers "$TMP/b.yaml" "$B" "$A"
must     "P8 three regions: C trusts A and B"                     peers "$TMP/c3.yaml" "$C" "$A,$B"
must     "P7 single region: nothing"                              none  "$TMP/single.yaml" "$A" ""
must     "P7 selfRegion unset: nothing"                           none  "$TMP/noself.yaml" "" ""
must     "P7 self not in the registry: nothing"                   none  "$TMP/foreign.yaml" "x" ""
must_not "P1 vacuity: the single-region render has no peer trust" peers "$TMP/single.yaml" "$A" "$B"
must_not "P2 vacuity: A's render does not trust A as a peer"     peers "$TMP/a.yaml" "$A" "$A"


# ── P10-P13 (SEC-200): the birth Job's way into the peers ─────────────────
# Shell only: jq on the payloads of the desired-state ConfigMap.
rbn() {  # $1 out, $2 self, $3 regions, $4 birthNamespaces (JSON list)
  jq -n --arg s "$2" --arg g "$3" --argjson n "$4" '{peerTrust: {selfRegion: $s, regions: $g, birthNamespaces: $n}}' > "$1.values.json"
  helm template openbao . --namespace openbao -f "$1.values.json" > "$1" 2> "$1.err"
}
pl() { grep -E "^  $(printf '%s' "$2" | tr '/' '.' | sed 's/\./\\./g')\\.json: " "$1" | sed -n 1p | sed 's/^[^:]*: //' | jq -r . ; }
man() { awk '/^  manifest: \|/ { on = 1; next } on && /^  [^ ]/ { exit } on { sub(/^    /, ""); if ($0 != "") print $2 }' "$1"; }
# P3 and P4 per peer (SEC-640): the push policy opens the namespace the token
# names in the apps prefix and nothing else, and it is written after the mount
# whose accessor it names and before the role that names it.
push_from() {  # $1 render, $2 peer
  local me mount policy role
  me="openova/apps/{{identity.entity.aliases.AUTH_ACCESSOR_OF(jwt-peer-$2).metadata.openova_namespace}}/*"
  [ "$(pl "$1" "sys/policies/acl/openbao-peer-push-$2" | jq -r .policy)" = "$(printf 'path "secret/data/%s" {\n  capabilities = ["create", "update", "read"]\n}\npath "secret/metadata/%s" {\n  capabilities = ["create", "update", "read"]\n}' "$me" "$me")" ] || { echo "policy"; return; }
  at() { man "$1" | grep -n -x -F "$2" | cut -d: -f1; }
  mount="$(at "$1" "sys/auth/jwt-peer-$2")"; policy="$(at "$1" "sys/policies/acl/openbao-peer-push-$2")"; role="$(at "$1" "auth/jwt-peer-$2/role/openbao-peer-push")"
  [ -n "$mount" ] && [ -n "$policy" ] && [ -n "$role" ] && [ "$mount" -lt "$policy" ] && [ "$policy" -lt "$role" ] || echo "order"
}
p3="$(push_from "$TMP/a.yaml" "$B")$(push_from "$TMP/b.yaml" "$A")$(push_from "$TMP/c3.yaml" "$A")$(push_from "$TMP/c3.yaml" "$B")"
[ -z "$p3" ] && pass "P3 each peer's push policy opens the token's namespace only, after its mount and before its role" || { echo "  FAIL  P3 the push policy of a peer: $p3"; FAIL=1; }
[ -n "$(push_from "$TMP/a.yaml" "$A")" ] && pass "P3 vacuity: A has no push policy for itself" || { echo "  FAIL  P3 (vacuous)"; FAIL=1; }
rbn "$TMP/ba.yaml" "$A" "$REG2" '["acme","kube-x","acme"]'
rbn "$TMP/bs.yaml" "$A" "$REG1" '["acme"]'
p10=""
[ "$(pl "$TMP/ba.yaml" sys/policies/acl/secrets-birth-peer-acme | jq -r .policy)" = "$(printf 'path "mounted/data/acme/*" {\n  capabilities = ["create"]\n}\npath "secret/data/openova/apps/acme/*" {\n  capabilities = ["create"]\n}')" ] || p10="$p10 policy-acme"
want='{"bound_audiences":["openbao-peer-birth-acme"],"bound_claims":{"openova_namespace":"acme","openova_region":"'"$B"'"},"role_type":"jwt","token_max_ttl":"1h","token_policies":["secrets-birth-peer-acme"],"token_ttl":"15m","user_claim":"sub"}'
[ "$(pl "$TMP/ba.yaml" "auth/jwt-peer-$B/role/secrets-birth-acme" | jq -cS .)" = "$want" ] || p10="$p10 role-acme($(pl "$TMP/ba.yaml" "auth/jwt-peer-$B/role/secrets-birth-acme"))"
[ "$(man "$TMP/ba.yaml" | grep -c '/role/secrets-birth-')" = 2 ] || p10="$p10 roles-per-namespace"
[ "$(man "$TMP/ba.yaml" | grep -c "jwt-peer-$A")" = 0 ] || p10="$p10 self-trust"
pos() { man "$TMP/ba.yaml" | grep -n -x -F "$1" | cut -d: -f1; }
[ "$(pos sys/policies/acl/secrets-birth-peer-kube-x)" -lt "$(pos "auth/jwt-peer-$B/role/secrets-birth-kube-x")" ] || p10="$p10 order"
[ "$(pl "$TMP/ba.yaml" identity/oidc/role/openbao-peer-birth-acme | jq -cS .)" = '{"client_id":"openbao-peer-birth-acme","key":"openbao-peer-push","template":"{\"openova_namespace\":\"acme\",\"openova_region\":\"'"$A"'\"}","ttl":"15m"}' ] || p10="$p10 identity-role"
[ "$(pl "$TMP/ba.yaml" identity/oidc/key/openbao-peer-push | jq -c .allowed_client_ids)" = '["openbao-peer-push","openbao-peer-birth-acme","openbao-peer-birth-kube-x","openbao-peer-org-birth","openbao-peer-sovereign-ops","openbao-peer-transit-keys"]' ] || p10="$p10 key-clients"
[ "$(pl "$TMP/ba.yaml" sys/policies/acl/secrets-birth | jq -r .policy | grep -c -F 'identity/oidc/token/openbao-peer-birth-{{identity.entity.aliases.AUTH_ACCESSOR_KUBERNETES.metadata.service_account_namespace}}')" = 1 ] || p10="$p10 local-mint"
[ -z "$p10" ] && pass "P10 per namespace and peer a create-only role (claims region + namespace), its policy first; the identity token carries the namespace" || { echo "  FAIL  P10:$p10"; FAIL=1; }
awk '/^kind: CiliumNetworkPolicy/ { on = 1 } on && /^  name: openbao-allow-peer-region-ingress/ { take = 1 } /^---/ { on = 0; take = 0 } take' "$TMP/ba.yaml" > "$TMP/ing.yaml"
grep -A6 -x "            k8s:app.kubernetes.io/name: secrets-birth" "$TMP/ing.yaml" > "$TMP/ing-birth.txt" || true
if grep -q -x "            - key: k8s:io.kubernetes.pod.namespace" "$TMP/ing-birth.txt" \
   && grep -q -x "            - key: io.cilium.k8s.policy.cluster" "$TMP/ing-birth.txt"; then
  pass "P11 the ingress admits the birth Job (secrets-birth) of any namespace and any ClusterMesh cluster on 8202"
else echo "  FAIL  P11 the ingress does not admit the birth Job"; FAIL=1; fi
# P14 (SOV-420): one entry admits the ownership-pivot step, namespace catalyst
# AND its pod label, from any ClusterMesh cluster, on 8202 only; no entry
# admits a catalyst Pod that lacks the label (bare: an entry whose every
# constraint a Pod labelled only with namespace catalyst meets). The check
# must flag the render with the step label removed.
entries() { awk '/^        - matchLabels:/ { if (e != "") print e; e = "m"; next } /^      toPorts:/ { if (e != "") print e; e = ""; next } e != "" { s = $0; sub(/^ +/, "", s); e = e "|" s }' "$1"; }
bare() { entries "$1" | awk -F'|' '{ c = 0; k = 0; for (i = 2; i <= NF; i++) { s = $i
  if (s == "matchExpressions:" || s == "k8s:io.kubernetes.pod.namespace: catalyst" || s ~ /^values: /) continue
  if (s == "- key: io.cilium.k8s.policy.cluster" || s == "- key: k8s:io.kubernetes.pod.namespace") { k = 1; continue }
  if (s ~ /^- key: /) { k = 0; c++; continue }
  if (s ~ /^operator: /) { if (s != "operator: Exists" && k) c++; continue }
  c++ }
  if (c == 0) n++ } END { print n + 0 }'; }
grep -v -x "            k8s:cutover.openova.io/step: ownership-pivot" "$TMP/ing.yaml" > "$TMP/ing-nolabel.yaml"
p14=""
[ "$(entries "$TMP/ing.yaml" | grep -c -x -F 'm|k8s:io.kubernetes.pod.namespace: catalyst|k8s:cutover.openova.io/step: ownership-pivot|matchExpressions:|- key: io.cilium.k8s.policy.cluster|operator: Exists')" = 1 ] || p14="$p14 selector"
[ "$(grep -E '^ +- port: ' "$TMP/ing.yaml" | sed 's/^ *//')" = '- port: "8202"' ] || p14="$p14 port"
[ "$(bare "$TMP/ing.yaml")" = 0 ] || p14="$p14 bare-catalyst-admitted"
[ "$(bare "$TMP/ing-nolabel.yaml")" = 1 ] || p14="$p14 vacuous"
[ -z "$p14" ] && pass "P14 the ingress admits the ownership-pivot step (namespace catalyst + cutover.openova.io/step=ownership-pivot) of any ClusterMesh cluster on 8202, and no catalyst Pod without the label" || { echo "  FAIL  P14:$p14"; FAIL=1; }
# P15 (SVC-638): by default no entry names namespace catalyst-system; with the
# Git clients on exactly one does, with the organization-controller's own label.
helm template openbao . --namespace openbao -f "$TMP/ba.yaml.values.json" --set gitClients.enabled=true > "$TMP/git.yaml"
awk '/^kind: CiliumNetworkPolicy/ { on = 1 } on && /^  name: openbao-allow-peer-region-ingress/ { take = 1 } /^---/ { on = 0; take = 0 } take' "$TMP/git.yaml" > "$TMP/ing-git.yaml"
if [ "$(entries "$TMP/ing.yaml" | grep -c -F 'k8s:io.kubernetes.pod.namespace: catalyst-system')" = 0 ] \
   && [ "$(entries "$TMP/ing-git.yaml" | grep -c -F 'k8s:io.kubernetes.pod.namespace: catalyst-system')" = 1 ] \
   && [ "$(entries "$TMP/ing-git.yaml" | grep -c -x -F 'm|k8s:io.kubernetes.pod.namespace: catalyst-system|k8s:app.kubernetes.io/name: organization-controller|matchExpressions:|- key: io.cilium.k8s.policy.cluster|operator: Exists')" = 1 ]; then
  pass "P15 the ingress admits no Pod of catalyst-system by default; with the Git clients on the organization-controller of any ClusterMesh cluster and no other Pod of catalyst-system"
else echo "  FAIL  P15 the ingress entry of the organization-controller"; FAIL=1; fi
p12=""
man "$TMP/bs.yaml" | grep 'secrets-birth-peer\|openbao-peer-birth' >/dev/null && p12="$p12 peer-ops"
[ "$(pl "$TMP/bs.yaml" sys/policies/acl/secrets-birth | jq -r .policy)" = "$(printf 'path "mounted/data/{{identity.entity.aliases.AUTH_ACCESSOR_KUBERNETES.metadata.service_account_namespace}}/*" {\n  capabilities = ["create"]\n}\npath "mounted/metadata/{{identity.entity.aliases.AUTH_ACCESSOR_KUBERNETES.metadata.service_account_namespace}}/*" {\n  capabilities = ["read"]\n}\npath "secret/data/openova/apps/{{identity.entity.aliases.AUTH_ACCESSOR_KUBERNETES.metadata.service_account_namespace}}/*" {\n  capabilities = ["create"]\n}\npath "secret/metadata/openova/apps/{{identity.entity.aliases.AUTH_ACCESSOR_KUBERNETES.metadata.service_account_namespace}}/*" {\n  capabilities = ["read"]\n}')" ] || p12="$p12 local-policy"
[ "$(pl "$TMP/bs.yaml" auth/kubernetes/role/secrets-birth | jq -cS .)" = '{"audience":"openbao","bound_service_account_names":["secrets-birth","*-secrets-birth"],"bound_service_account_namespaces":["*"],"max_ttl":"1h","policies":["secrets-birth"],"ttl":"15m"}' ] || p12="$p12 local-role"
[ -z "$p12" ] && pass "P12 one region: role secrets-birth (create + metadata read below mounted/<ns>/ and openova/apps/<ns>/, audience openbao), no peer role and no identity token" || { echo "  FAIL  P12:$p12"; FAIL=1; }
if rbn "$TMP/bad.yaml" "$A" "$REG2" '["Acme_1"]'; then echo "  FAIL  P13 a bad namespace name rendered"; FAIL=1
elif grep -q 'peerTrust.birthNamespaces: "Acme_1" is not a namespace name' "$TMP/bad.yaml.err"; then pass "P13 a bad namespace name fails the render"
else echo "  FAIL  P13 $(cat "$TMP/bad.yaml.err")"; FAIL=1; fi

if [ "$FAIL" -ne 0 ]; then echo "FAIL: bp-openbao peer-trust render"; exit 1; fi
echo "PASS: bp-openbao peer-region trust — owner + stubs, peer jwt mounts, scoped push grant"
