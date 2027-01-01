#!/usr/bin/env bash
# bp-openbao — declarative config + peer trust against REAL
# OpenBao servers (ADR-0015, Refs #7067).
#
# Runs the CHART'S OWN rendered artifacts — the openbao-config reconcile
# script, the openbao-config-desired ConfigMap content, and the
# openbao-config-admin policy of the self-initialisation block (SEC-162,
# initialize.hcl of ConfigMap openbao-seal-config) — against real `bao server`
# processes (the binary of the image the chart runs; see the workflow):
#
#   L1  reconciler, two dev servers A and B (each rendered for its own region
#       of a two-region registry): round 1 converges both; every desired
#       policy reads back byte-identical (with the accessor of the login mount
#       in place of AUTH_ACCESSOR_KUBERNETES), every desired role exists, and the
#       kv mount secret/ (removed from each dev server first) is created by
#       the reconciler as kv version 2;
#   L2  round 2 is a no-op: the sys/policy listing, every policy body, every
#       role read, the auth-mount table and the secrets-mount table are
#       identical before and after; secret/ was enabled once per server;
#   L5  logged in as openbao-config-admin: secret/data/x denied, sys/seal
#       denied, writing its own policy allowed, rewriting its own role
#       denied, enabling a secrets mount other than secret/ denied, deleting
#       a policy denied, writing a test policy allowed;
#   L7  a payload that names AUTH_ACCESSOR_KUBERNETES is written with the
#       accessor of the reconciler's login mount in its place;
#   L6  peer trust A <- B: A's jwt-peer-<B> mount (configured by A's
#       reconciler from B's REAL discovery URL); the eso-reader of namespace a
#       in B mints its token at B's identity OIDC role and logs in to A;
#       create + read + update under secret/data/openova/apps/a work; delete,
#       metadata delete and any path outside openova/apps are denied; a token
#       minted by A itself is refused.
#       SEC-640: no admission policy runs here, so the refusal is A's own: the
#       same token cannot read, write or see the metadata of namespace b's
#       value, namespace b's token can; a token that names no namespace logs
#       in and reaches nothing.
#   L8  SEC-190, on A: the state key is exportable, backup-able and not
#       deletable, token role tofu-state is an orphan, not renewable, 1h;
#       eso-ns of namespace a creates mounted/data/a/sa/x/t once, cannot
#       rewrite or read it, cannot write below b; refused the metadata write
#       of a push under the old eso-ns text, it makes every request of an
#       External Secrets PushSecret after one reconciler tick and none below
#       namespace b; workload of a/x reads it
#       and a/shared, not a/sa/y nor b/shared; a token minted at
#       auth/token/create/tofu-state by tofu-state-mint of crossplane-system
#       uses the key and reaches nothing under secret/ nor the backup; a job
#       identity encrypts and decrypts; the administrators take the one
#       wrapped backup and read no value; a login with only the OIDC baseline
#       sso-operator-read lists but gets no value, no backup and no export of
#       the key, nor does an administrator export it; config-admin cannot use
#       the key.
#   L9  SEC-192, on A: producer catalyst-api creates and updates a value in
#       another namespace (+/shared/user-*), cannot read it back, reads and
#       deletes its metadata, and is refused every path outside its patterns;
#       a pod of that namespace reads the value; catalyst-api reads back the
#       robot token it wrote only through its own workload identity;
#       axon-credential reads the model credential catalyst-api seeded,
#       writes it back with check-and-set and reaches nothing else.
#   L10 SEC-196, on A: the hand-over identity sovereign-ops (a stand-in with
#       the policies of the rendered role) creates, updates and reads back the
#       hand-over inputs below secret/data/catalyst/tofu/ and a cloud
#       credential below catalyst/cloud/, and (SEC-197) the hand-over inputs
#       at openova/apps/catalyst-infra/sovereign-base-secret-inputs/e1, and is
#       refused a neighbouring name of catalyst-infra, its listing, the
#       inputs' metadata delete and the same name in another namespace;
#       (SEC-229) writes machine-ops/cloud-credential/e1 of
#       handoverReaders and is refused machine-ops/other/e1;
#       reads the hand-over archive and
#       cannot rewrite it; is refused every other catalyst/ value, the
#       mothership cloud path, sso/, the metadata listing, the inputs'
#       metadata delete, mounted/ and the key backup; uses the state key; and
#       deletes the archive, after which it is gone.
#   L11 SEC-259, against a REAL Kubernetes API (etcd and kube-apiserver of
#       envtest, downloaded here) and the chart's own RBAC and admission
#       policy: only kustomize-controller sets openova.io/tier and
#       openova.io/organization-kind on a Namespace (for each of the two, an
#       identity that may write Namespaces, their status and finalize is
#       refused adding, changing or creating with it, also through those
#       subresources and by a server-side apply under Flux's field manager
#       name; helm-controller is refused creating a Namespace with it; the
#       identity may remove it, not put it back, and may set another label);
#       after one
#       tick of each reconciler logged in through Kubernetes auth, with a
#       token of the audience its Pod mounts (read from the render, as is the
#       audience of its role), roles openbao-config-admin and sso-configure
#       admit that audience and refuse the account's token without it; the seed
#       Job of a labelled namespace logs in as org-birth-<tier> by the label
#       (as secrets-lib's per-release account <release>-secrets-birth, two
#       releases of one namespace each, or as secrets-birth, the name before;
#       roles org-birth-org and secrets-birth refuse another account by name)
#       and creates only below its own namespace (orga is refused orgb's
#       paths), its reader eso-ns reads the value, a namespace of the other
#       tier or without the label is refused at login until the platform
#       labels it, and the login needs the chart's namespace read; with the
#       peer, orga's Job mints at B a token naming orga, creates its value at
#       A below orga only, A's reader reads it, and A's own token is refused.
#   L12 PRD-512, on a third dev server C, the chart rendered with PKI on (the
#       primary region) and one entry of transitKeys: the reconciler converges
#       in one tick and its next tick also converges; with a root issuer on pki/
#       (made as root, in place of the pki-bootstrap Job), workload of a/x, a/y
#       and b/x (namespace/service account) each signs its own name
#       urn:openova:partner-client:<namespace>:<service account> through role
#       partner-client, and the certificate holds exactly that one name, an
#       empty subject and client authentication only; a/y is refused a/x's
#       name, b/x is refused it too; a request with only a common name, with
#       a DNS name, with an IP address, with the common name localhost, with
#       a common name that is no host name, or with a common name in the API
#       is refused; names given in the API are ignored; a request with no name
#       yields a certificate with no name at all; eso-ns is refused the
#       signing path, workload creates no role and no key and cannot rewrite
#       partner-client, and the listed key a.x.sig is rsa-3072, not exportable.
#       It runs before L11, as it needs no Kubernetes API.
#   L13 CLD-221, on A, after L9: producer provider-opentofu makes the
#       requests of the unit module objectbucket (vault_kv_secret_v2 with
#       disable_read and delete_all_versions): it creates and updates an
#       object-storage binding in another namespace (+/shared/binding-*),
#       cannot read it back, reads its metadata; a pod of that namespace reads
#       the binding; the delete of the metadata removes the binding, every
#       version; the producer is refused every path outside its pattern.
#   L14 PRD-607, on A and B, after L10 (before L11): the listed key a.x.sig
#       exists in both regions, each its own; workload a/x signs with it and
#       reads its public key, a/y and b/x are refused the signing, a/x is
#       refused the export, the rotation, the listing and a/y's key; a/x mints
#       openbao-peer-transit-keys at A, logs in to B at jwt-peer-<A> and reads
#       B's public key only; a/y's peer token cannot read a/x's key, a token of
#       another audience or minted by B itself is refused; a signature that
#       a/x makes in B verifies against the set of public keys of A and B and
#       not against A's key alone. The store's own verify of a.x.sig says
#       valid true for a/x's signature over the record and valid false over
#       another input; b/x's peer token, of another namespace, logs in to B
#       and is refused a/x's public key.
#   L15 a pass that lasts longer than its login's token (a role with a token
#       life of 5 s, three ops that each wait about 3 s for their probe)
#       converges: every op is applied and none is refused;
#   L16 a login that the store itself ends inside a pass (a token of four uses:
#       two listings and two ops): the third op is sent once more with a new
#       login and the pass converges;
#   L17 an op that the role may not do is sent once, reported with its cause, and
#       asks for no new login;
#   L18 SEC-661, right after L6: a third region on a real server of its own,
#       configured by its own render. A refuses the account of namespace a
#       there at B's mount and has no mount for that region; it refuses a token
#       of the third region that names region B (the key), and a token that B
#       signed and that names the third region (bound_claims of the peer role).
#
# The ONLY stand-ins (L1 to L10, L12 to L18): the reconciler and the B-side ESO log in through a
# `jwt` mount (`login-jwt`) instead of Kubernetes TokenReview (there is no
# apiserver here; the login request shape is identical). For L8, L9, L13 and L14 a
# stand-in role per generic role carries the same policies and maps the token's
# kubernetes.io claim to the alias metadata service_account_namespace and
# service_account_name, which Kubernetes auth sets; the policies of SEC-190
# are written by the reconciler with the accessor of login-jwt; the stand-ins
# of a person (admin, viewer) also carry sso-operator-read, the baseline of the
# OIDC role, written from the render of the sign-on reconciler. The seal, the
# self-initialisation itself and the audit device run in a real pod in the
# workflow test-bp-openbao-fresh-prov.
#
# Usage: BAO_BIN=/path/to/bao tests/e2e/bp-openbao-config-live.sh
# shellcheck disable=SC2015  # `[ … ] && pass … || fail …`: pass always returns 0
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
CHART="$ROOT/platform/openbao/chart"
BAO_BIN="${BAO_BIN:-$(command -v bao || true)}"
[ -x "$BAO_BIN" ] || { echo "FAIL: BAO_BIN not set / not executable"; exit 2; }
for t in helm python3 openssl curl wget yq jq; do command -v "$t" >/dev/null || { echo "FAIL: $t required"; exit 2; }; done

TMP="$(mktemp -d)"
PIDS=()
cleanup() { for p in "${PIDS[@]:-}"; do [ -n "$p" ] && kill "$p" 2>/dev/null; done; rm -rf "$TMP"; }
trap cleanup EXIT
mkdir -p "$TMP/bin"; ln -s "$BAO_BIN" "$TMP/bin/bao"
export PATH="$TMP/bin:$PATH"
# Bounded network in every wget the chart scripts run.
printf 'tries = 2\ntimeout = 10\n' > "$TMP/wgetrc"; export WGETRC="$TMP/wgetrc"
CURL=(curl -s --max-time 10)
# The reconciler requires BAO_CACERT and passes it to every curl (SEC-330). The
# dev servers here listen in plain http, where curl never reads the file; a
# throwaway CA stands in for the mounted listener CA.
openssl req -x509 -newkey rsa:2048 -nodes -keyout "$TMP/listener-ca.key" -out "$TMP/listener-ca.crt" \
  -subj /CN=openbao-live-test -days 1 >/dev/null 2>&1 || { echo "FAIL: openssl could not make the stand-in CA"; exit 2; }

FAIL=0
pass() { echo "  PASS  $1"; }
fail() { echo "  FAIL  $1"; FAIL=1; }
# head AND tail: a listener that failed to bind reports it in the first lines,
# which tail -20 cut off (PR #7085: "dev server B did not come up" with B's
# log showing only a healthy unseal).
die()  { echo "FATAL: $1"; for f in "$TMP"/*.log; do echo "--- $f (head)"; head -15 "$f"; echo "--- $f (tail)"; tail -15 "$f"; done; exit 1; }

# A dev server binds its API port AND port+1 (cluster listener). Ports picked
# one at a time can land on another server's port+1, so pick them all at once:
# each P with P+1 free, no two pairs overlapping. They lie below the range from
# which the kernel numbers outgoing connections: a port of that range can be
# taken by any connection of the host between this choice and the server's start
# (etcd: "bind: address already in use", then the API server never came up).
freeports() {  # $1 count -> space-separated ports
  local first_outgoing _
  read -r first_outgoing _ < /proc/sys/net/ipv4/ip_local_port_range
  python3 - "$1" "$first_outgoing" <<'PYP'
import random, socket, sys
n, first_outgoing, picked = int(sys.argv[1]), int(sys.argv[2]), []
def free(p):
    s = socket.socket()
    try:
        s.bind(("127.0.0.1", p))
        return True
    except OSError:
        return False
    finally:
        s.close()
while len(picked) < n:
    p = random.randrange(10000, first_outgoing - 1)
    if free(p) and free(p + 1) and all(abs(p - q) > 1 for q in picked):
        picked.append(p)
print(" ".join(map(str, picked)))
PYP
}
wait_up() {  # $1 port $2 what
  for _ in $(seq 60); do "${CURL[@]}" -o /dev/null "http://127.0.0.1:$1/v1/sys/health?uninitcode=200&sealedcode=200&standbyok=true" && return 0; sleep 0.5; done
  die "$2 on :$1 did not come up"
}
code() { "${CURL[@]}" -o /dev/null -w '%{http_code}' "$@"; }   # HTTP status only

A="hw-me-east-215-a-rtz-prod"; B="hw-me-east-215-b-rtz-prod"; C="hw-me-east-215-c-rtz-prod"   # C: no peer of A (L18)
read -r PA PB PE PK PP PT < <(freeports 6)   # PE, PE+1: etcd; PK: kube-apiserver (L11); PP: dev server C (L12); PT: the third region (L18)

# ── render the chart once per region ──────────────────────────────────────
# The addresses of the desired state (the peer issuers and the probes of their
# discovery URLs) derive from listenerStage. The dev servers here listen in
# plain http, so the render takes the kit's default stage, both-clients-plain,
# whose addresses are http on 8200: those are the ones the rewrite below maps
# to the local servers. The chart's own default ("", TLS on 8202) would leave
# every probe on an in-cluster name and no reconciler would converge.
STAGE=both-clients-plain
helm dependency build "$CHART" >/dev/null 2>&1 || ls "$CHART"/charts/*.tgz >/dev/null 2>&1 || die "helm dependency build failed"
REG="$(python3 -c 'import json,sys; print(json.dumps([{"cloudRegion": a} for a in sys.argv[1:]]))' "$A" "$B")"
for r in A B; do
  self="$A"; [ "$r" = B ] && self="$B"
  python3 -c 'import json,sys; print(json.dumps({"baoAddress":"http://x","listenerStage":sys.argv[3],"peerTrust":{"selfRegion":sys.argv[1],"regions":sys.argv[2]}}))' "$self" "$REG" "$STAGE" > "$TMP/v$r.json"
  helm template openbao "$CHART" --namespace openbao -f "$TMP/v$r.json" --set 'transitKeys[0]=a/x/sig' > "$TMP/render-$r.yaml"
done
printf 'seal "static" {\n  current_key_id = "k1"\n}\n' > "$TMP/stanza.hcl"
helm template openbao "$CHART" --namespace openbao --set-file seal.stanza="$TMP/stanza.hcl" > "$TMP/render-single.yaml"

# Extract the desired state (in-cluster Service URLs -> the local servers),
# the reconcile script and the config-admin policy of the self-initialisation.
python3 - "$TMP" "$A" "$B" "$PA" "$PB" <<'PYEOF'
import json, os, re, sys, yaml
tmp, A, B, PA, PB = sys.argv[1:]
host = lambda r: f"http://openbao-{r}.openbao.svc.cluster.local:8200"
rw = {host(A): f"http://127.0.0.1:{PA}", host(B): f"http://127.0.0.1:{PB}"}
def docs(p): return [d for d in yaml.safe_load_all(open(p)) if d]
def get(ds, k, n): return next(d for d in ds if d["kind"] == k and d["metadata"]["name"] == n)
for r in ("A", "B"):
    ds = docs(f"{tmp}/render-{r}.yaml")
    out = f"{tmp}/desired-{r}"; os.makedirs(out)
    for k, v in get(ds, "ConfigMap", "openbao-config-desired")["data"].items():
        for a, b in rw.items(): v = v.replace(a, b)
        open(f"{out}/{k}", "w").write(v)
    if r == "A":
        open(f"{tmp}/reconcile.sh", "w").write(get(ds, "ConfigMap", "openbao-config-reconciler")["data"]["reconcile.sh"])
ds = docs(f"{tmp}/render-single.yaml")
init = get(ds, "ConfigMap", "openbao-seal-config")["data"]["initialize.hcl"]
m = re.search(r'policy = ("(?:[^"\\]|\\.)*")', init)
open(f"{tmp}/config-admin.hcl", "w").write(json.loads(m.group(1)))
PYEOF

# ── JWT login stand-in (same request shape as Kubernetes auth) ────────────
openssl genrsa -out "$TMP/jwt.key" 2048 2>/dev/null
openssl rsa -in "$TMP/jwt.key" -pubout -out "$TMP/jwt.pub" 2>/dev/null
mint() {  # $1 sub → RS256 JWT, aud=openbao-live, iss=live-test
  python3 - "$TMP/jwt.key" "$1" <<'PYEOF'
import base64, json, subprocess, sys, time
key, sub = sys.argv[1:]
b = lambda x: base64.urlsafe_b64encode(x).rstrip(b"=").decode()
now = int(time.time())
h = b(json.dumps({"alg": "RS256", "typ": "JWT"}).encode())
p = b(json.dumps({"iss": "live-test", "sub": sub, "aud": "openbao-live", "iat": now, "nbf": now - 5, "exp": now + 900, "kubernetes.io": dict(zip(("namespace", "sa"), sub.split(":")[2:]))}).encode())
sig = subprocess.run(["openssl", "dgst", "-sha256", "-sign", key], input=f"{h}.{p}".encode(), capture_output=True, check=True).stdout
print(f"{h}.{p}.{b(sig)}")
PYEOF
}
# setup_server <port>: what the self-initialisation leaves behind on a real
# Sovereign (kubernetes auth mount, kv, openbao-config-admin policy + role),
# with the reconciler's role bound on the login-jwt stand-in mount.
setup_server() {
  local port="$1"
  export BAO_ADDR="http://127.0.0.1:$port" BAO_TOKEN=root
  timeout 20 bao auth enable kubernetes >/dev/null
  timeout 20 bao auth enable -path=login-jwt jwt >/dev/null
  # A dev server mounts kv at secret/; remove it, so that the reconciler's
  # secrets-mount op is what creates it.
  timeout 20 bao secrets disable secret >/dev/null
  timeout 20 bao write auth/login-jwt/config jwt_validation_pubkeys=@"$TMP/jwt.pub" bound_issuer=live-test >/dev/null
  timeout 20 bao policy write openbao-config-admin "$TMP/config-admin.hcl" >/dev/null
  timeout 20 bao write auth/login-jwt/role/openbao-config-admin role_type=jwt user_claim=sub \
    bound_audiences=openbao-live bound_subject=system:serviceaccount:openbao:openbao-config \
    token_policies=openbao-config-admin token_ttl=1h >/dev/null
}
run_reconciler() {  # $1 port $2 desired dir → exit code of one tick
  local rc=0
  mint system:serviceaccount:openbao:openbao-config > "$TMP/sa-config.jwt"
  BAO_ADDR="http://127.0.0.1:$1" BAO_K8S_AUTH_PATH=login-jwt BAO_ROLE=openbao-config-admin \
    INTERVAL_SECONDS=0 MAX_TICKS=1 CONFIG_DIR="$2" SA_TOKEN_FILE="$TMP/sa-config.jwt" BAO_CACERT="$TMP/listener-ca.crt" \
    HEARTBEAT_FILE="$TMP/hb" timeout 120 sh "$TMP/reconcile.sh" >> "$TMP/reconcile-$1.log" 2>&1 || rc=$?
  return "$rc"
}
snapshot() {  # $1 port $2 desired dir → stable JSON of policies, roles, mounts
  python3 - "$1" "$2" <<'PYEOF'
import json, sys, urllib.request
port, d = sys.argv[1:]
def call(path, method="GET"):
    req = urllib.request.Request(f"http://127.0.0.1:{port}/v1/{path}", method=method, headers={"X-Vault-Token": "root"})
    return json.load(urllib.request.urlopen(req, timeout=10))
out = {"policies": sorted(call("sys/policies/acl", "LIST")["data"]["keys"])}
out["bodies"] = {p: call(f"sys/policies/acl/{p}")["data"]["policy"] for p in out["policies"] if p != "root"}
out["roles"] = {}
for line in open(f"{d}/manifest"):
    kind, path = line.split()[:2]
    if "/role/" in path:
        data = call(path)["data"]
        out["roles"][path] = {k: v for k, v in data.items()}
mounts = call("sys/auth")["data"]
out["mounts"] = {k: {"type": v["type"], "accessor": v["accessor"]} for k, v in mounts.items()}
out["smounts"] = {k: {"type": v["type"], "accessor": v["accessor"]} for k, v in call("sys/mounts")["data"].items()}
print(json.dumps(out, sort_keys=True))
PYEOF
}

# ══ L1 / L2 / L5 / L6 — two dev servers ══════════════════════════════════
# -dev-no-store-token: without it each dev server writes its root token to the
# token helper's file ~/.vault-token through ~/.vault-token.tmp, the two
# writes race and the loser exits with "rename … no such file or directory".
# Every call below passes BAO_TOKEN, so nothing reads that file.
bao server -dev -dev-no-store-token -dev-root-token-id=root -dev-listen-address="127.0.0.1:$PA" > "$TMP/devA.log" 2>&1 & PIDS+=($!)
bao server -dev -dev-no-store-token -dev-root-token-id=root -dev-listen-address="127.0.0.1:$PB" > "$TMP/devB.log" 2>&1 & PIDS+=($!)
wait_up "$PA" "dev server A"; wait_up "$PB" "dev server B"
setup_server "$PA"; setup_server "$PB"

# B first (sets B's issuer), then A (discovers B).
run_reconciler "$PB" "$TMP/desired-B" || true
run_reconciler "$PA" "$TMP/desired-A" || true
# Round 1 must leave both converged: a further tick of B (which discovers A's
# issuer, set by A's round) completes B.
if run_reconciler "$PB" "$TMP/desired-B" && run_reconciler "$PA" "$TMP/desired-A"; then
  pass "L1 both reconcilers converge against real OpenBao (B then A)"
else
  fail "L1 reconciler did not converge"; tail -n 15 "$TMP"/reconcile-*.log
fi
python3 - "$PA" "$TMP/desired-A" <<'PYEOF' && pass "L1 every desired policy reads back exactly; every desired role/mount exists" || fail "L1 desired state not applied exactly"
import json, re, sys, urllib.request
port, d = sys.argv[1:]
def call(path):
    req = urllib.request.Request(f"http://127.0.0.1:{port}/v1/{path}", headers={"X-Vault-Token": "root"})
    return json.load(urllib.request.urlopen(req, timeout=10))
mounts = call("sys/auth")["data"]
smounts = call("sys/mounts")["data"]
for line in open(f"{d}/manifest"):
    kind, path = line.split()[:2]
    body = json.load(open(f"{d}/{path.replace('/', '.')}.json"))
    if kind == "mount":
        assert path[len("sys/auth/"):] + "/" in mounts, path
    elif kind == "secrets-mount":
        got = smounts[path[len("sys/mounts/"):] + "/"]
        assert got["type"] == body["type"] and got["options"] == body.get("options", {}), (path, got)
    elif path.startswith("sys/policies/acl/"):
        assert call(path)["data"]["policy"] == re.sub(r"AUTH_ACCESSOR_OF\(([a-z0-9-]+)\)", lambda m: mounts[m.group(1) + "/"]["accessor"], body["policy"].replace("AUTH_ACCESSOR_KUBERNETES", mounts["login-jwt/"]["accessor"])), path
    elif path.startswith("identity/oidc/role/"):
        got = call(path)["data"]
        assert got["key"] == body["key"] and got["client_id"] == body["client_id"] and (got["template"] == body["template"].replace("AUTH_ACCESSOR_KUBERNETES", mounts["login-jwt/"]["accessor"]) or json.loads(got["template"]) == json.loads(body["template"])), (path, got)
    elif path.startswith("auth/") and "/role/" in path:
        got = call(path)["data"]
        for k in ("bound_service_account_names", "bound_service_account_namespaces", "bound_audiences", "bound_claims", "audience"):
            if k in body: assert got.get(k) == body[k], (path, k, got.get(k), body[k])
        pol = body.get("policies") or body.get("token_policies")
        have = got.get("token_policies") or got.get("policies") or []
        assert sorted(have) == sorted(pol), (path, {k: got.get(k) for k in ("token_policies", "policies")}, pol)
    elif path == "identity/oidc/config":
        assert call(path)["data"]["issuer"] == body["issuer"], path
PYEOF

snapshot "$PA" "$TMP/desired-A" > "$TMP/snap1.json"
snapshot "$PB" "$TMP/desired-B" > "$TMP/snapB1.json"
run_reconciler "$PA" "$TMP/desired-A" || fail "L2 round 2 on A reported pending"
run_reconciler "$PB" "$TMP/desired-B" || fail "L2 round 2 on B reported pending"
snapshot "$PA" "$TMP/desired-A" > "$TMP/snap2.json"
snapshot "$PB" "$TMP/desired-B" > "$TMP/snapB2.json"
if cmp -s "$TMP/snap1.json" "$TMP/snap2.json" && cmp -s "$TMP/snapB1.json" "$TMP/snapB2.json"; then
  pass "L2 round 2 is a no-op (policy listing + bodies, role reads, auth and secrets mounts identical on A and B)"
else
  fail "L2 round 2 changed state"; diff <(python3 -m json.tool "$TMP/snap1.json") <(python3 -m json.tool "$TMP/snap2.json") | sed -n '1,20p'
fi
if [ "$(grep -c -F 'enabled secrets mount secret/' "$TMP/reconcile-$PA.log")" = 1 ] && [ "$(grep -c -F 'enabled secrets mount secret/' "$TMP/reconcile-$PB.log")" = 1 ]; then
  pass "L2 secret/ was enabled once on each server over all rounds"
else
  fail "L2 secret/ was not enabled exactly once per server"
fi

# ── L5 scope, as openbao-config-admin on A ──
export BAO_ADDR="http://127.0.0.1:$PA"
CA_TOK="$("${CURL[@]}" -X POST -d "{\"role\":\"openbao-config-admin\",\"jwt\":\"$(mint system:serviceaccount:openbao:openbao-config)\"}" "$BAO_ADDR/v1/auth/login-jwt/login" | python3 -c 'import json,sys; print(json.load(sys.stdin)["auth"]["client_token"])')"
H=(-H "X-Vault-Token: $CA_TOK")
BAO_TOKEN=root timeout 20 bao kv put secret/x k=v >/dev/null
[ "$(code "${H[@]}" "$BAO_ADDR/v1/secret/data/x")" = 403 ] && pass "L5 config-admin: read secret/data/x denied" || fail "L5 config-admin could read secret/data/x"
[ "$(code "${H[@]}" -X PUT "$BAO_ADDR/v1/sys/seal")" = 403 ] && pass "L5 config-admin: sys/seal denied" || fail "L5 config-admin could call sys/seal"
[ "$(code "${H[@]}" -X PUT --data-binary @"$TMP/desired-A/sys.policies.acl.openbao-config-admin.json" "$BAO_ADDR/v1/sys/policies/acl/openbao-config-admin")" = 204 ] && pass "L5 config-admin: writing its own policy allowed" || fail "L5 config-admin could not write its own policy"
[ "$(code "${H[@]}" -X POST -d '{"bound_subject":"x"}' "$BAO_ADDR/v1/auth/login-jwt/role/openbao-config-admin")" = 403 ] && pass "L5 config-admin: rewriting its own role denied" || fail "L5 config-admin rewrote its own role"
[ "$(code "${H[@]}" -X POST -d '{"type":"kv","options":{"version":"2"}}' "$BAO_ADDR/v1/sys/mounts/other-kv")" = 403 ] && pass "L5 config-admin: enabling a secrets mount other than secret/ denied" || fail "L5 config-admin enabled a secrets mount other than secret/"
[ "$(code "${H[@]}" -X PUT -d '{"policy":"path \"secret/data/live-test\" { capabilities = [\"read\"] }"}' "$BAO_ADDR/v1/sys/policies/acl/live-test-policy")" = 204 ] && pass "L5 config-admin: writing a test policy allowed" || fail "L5 config-admin could not write a test policy"
[ "$(code "${H[@]}" -X DELETE "$BAO_ADDR/v1/sys/policies/acl/live-test-policy")" = 403 ] && pass "L5 config-admin: deleting a policy denied" || fail "L5 config-admin could delete a policy"

# ── L7 accessor substitution, on A ──
cp -r "$TMP/desired-A" "$TMP/desired-acc"
echo "write sys/policies/acl/accessor-test" >> "$TMP/desired-acc/manifest"
printf '%s' '{"policy":"path \"secret/data/{{identity.entity.aliases.AUTH_ACCESSOR_KUBERNETES.metadata.service_account_namespace}}/*\" { capabilities = [\"read\"] }"}' \
  > "$TMP/desired-acc/sys.policies.acl.accessor-test.json"
run_reconciler "$PA" "$TMP/desired-acc" || fail "L7 the tick with an accessor payload did not converge"
python3 - "$PA" <<'PYEOF' && pass "L7 AUTH_ACCESSOR_KUBERNETES is written as the accessor of the login mount" || fail "L7 accessor substitution"
import json, sys, urllib.request
port = sys.argv[1]
def call(path):
    req = urllib.request.Request(f"http://127.0.0.1:{port}/v1/{path}", headers={"X-Vault-Token": "root"})
    return json.load(urllib.request.urlopen(req, timeout=10))
acc = call("sys/auth")["data"]["login-jwt/"]["accessor"]
got = call("sys/policies/acl/accessor-test")["data"]["policy"]
want = 'path "secret/data/{{identity.entity.aliases.%s.metadata.service_account_namespace}}/*" { capabilities = ["read"] }' % acc
assert acc and got == want, (got, want)
PYEOF

# ── L15 to L17 the login of a pass, on A ──
# A curl in front of the real one: it waits 3 s before a probe that says so, and
# notes the address of every call (never a token: that is on standard input).
mkdir "$TMP/slow-bin"
printf '#!/bin/sh\nfor url; do :; done\necho "$url" >> "%s"\ncase "$url" in *slow=*) sleep 3 ;; esac\nexec "%s" "$@"\n' \
  "$TMP/calls" "$(command -v curl)" > "$TMP/slow-bin/curl"
chmod +x "$TMP/slow-bin/curl"
config_role_login() {  # $1 token_ttl $2 token_max_ttl $3 token_num_uses (0 = no limit)
  BAO_TOKEN=root timeout 20 bao write auth/login-jwt/role/openbao-config-admin role_type=jwt user_claim=sub \
    bound_audiences=openbao-live bound_subject=system:serviceaccount:openbao:openbao-config \
    token_policies=openbao-config-admin token_ttl="$1" token_max_ttl="$2" token_num_uses="$3" >/dev/null
}
one_pass() {  # $1 desired dir → pass_rc, $TMP/pass.log, $TMP/calls
  local from; from=$(( $(wc -l < "$TMP/reconcile-$PA.log") + 1 ))
  : > "$TMP/calls"; pass_rc=0
  PATH="$TMP/slow-bin:$PATH" run_reconciler "$PA" "$1" || pass_rc=$?
  tail -n "+$from" "$TMP/reconcile-$PA.log" > "$TMP/pass.log"
}
policies() { BAO_TOKEN=root timeout 20 bao policy list | grep -c "^$1-" || true; }
mkdir "$TMP/desired-long" "$TMP/desired-ended" "$TMP/desired-refused"
for i in 1 2 3; do
  echo "write sys/policies/acl/long-pass-$i http://127.0.0.1:$PA/v1/sys/health?slow=$i" >> "$TMP/desired-long/manifest"
  echo "write sys/policies/acl/ended-pass-$i" >> "$TMP/desired-ended/manifest"
  echo '{"policy":"path \"secret/data/long-pass\" { capabilities = [\"read\"] }"}' \
    | tee "$TMP/desired-long/sys.policies.acl.long-pass-$i.json" > "$TMP/desired-ended/sys.policies.acl.ended-pass-$i.json"
done
echo "write secret/data/refused" > "$TMP/desired-refused/manifest"
echo '{"data":{"k":"v"}}' > "$TMP/desired-refused/secret.data.refused.json"

config_role_login 5s 5s 0
one_pass "$TMP/desired-long"
if [ "$pass_rc" = 0 ] && [ "$(policies long-pass)" = 3 ] && ! grep -q WARN "$TMP/pass.log"; then
  pass "L15 a pass longer than the life of its token keeps its login to its end"
else
  fail "L15 a pass longer than the life of its token: $(policies long-pass) of 3 ops applied"; tail -n 5 "$TMP/pass.log"
fi
config_role_login 1h 0 4
one_pass "$TMP/desired-ended"
if [ "$pass_rc" = 0 ] && [ "$(policies ended-pass)" = 3 ] && ! grep -q WARN "$TMP/pass.log" && [ "$(grep -c '/login$' "$TMP/calls")" = 2 ]; then
  pass "L16 a login that the store ends inside a pass is replaced and the refused op sent once more"
else
  fail "L16 a login that the store ends inside a pass: $(policies ended-pass) of 3 ops applied"; tail -n 5 "$TMP/pass.log"
fi
config_role_login 1h 0 0
one_pass "$TMP/desired-refused"
if [ "$pass_rc" != 0 ] && grep -q 'WARN: write secret/data/refused failed: HTTP 403: .*permission denied' "$TMP/pass.log" \
   && [ "$(grep -c '/login$' "$TMP/calls")" = 1 ] && [ "$(grep -c '/secret/data/refused$' "$TMP/calls")" = 1 ]; then
  pass "L17 an op refused for another reason is sent once and reported with its cause"
else
  fail "L17 an op refused for another reason was hidden or sent again"; tail -n 5 "$TMP/pass.log" "$TMP/calls"
fi

# ── L6 peer trust: a B-minted token writes into A ──
export BAO_ADDR="http://127.0.0.1:$PB" BAO_TOKEN=root
# eso-sim stands in for the kubernetes login role eso-ns, with the policies the
# render gives that role; the login's metadata names the namespace, as the
# Kubernetes login's does.
ESO_NS_POLICIES="$(python3 -c 'import json,sys; print(json.dumps(json.load(open(sys.argv[1]))["policies"]))' "$TMP/desired-B/auth.kubernetes.role.eso-ns.json")"
eso_sim() {  # $1 server port: the stand-in role there
  "${CURL[@]}" -H "X-Vault-Token: root" -X POST -o /dev/null -d "{\"role_type\":\"jwt\",\"user_claim\":\"sub\",\"bound_audiences\":[\"openbao-live\"],\"claim_mappings\":{\"/kubernetes.io/namespace\":\"service_account_namespace\",\"/kubernetes.io/sa\":\"service_account_name\"},\"token_policies\":$ESO_NS_POLICIES,\"token_ttl\":\"15m\"}" \
    "http://127.0.0.1:$1/v1/auth/login-jwt/role/eso-sim"
}
eso_login() {  # $1 server port, $2 namespace -> client token of its eso-reader
  "${CURL[@]}" -X POST -d "{\"role\":\"eso-sim\",\"jwt\":\"$(mint "system:serviceaccount:$2:eso-reader")\"}" "http://127.0.0.1:$1/v1/auth/login-jwt/login" | sed -n 's/.*"client_token":"\([^"]*\)".*/\1/p'
}
peer_login() {  # $1 a push token of B -> client token at A
  "${CURL[@]}" -X POST -d "{\"role\":\"openbao-peer-push\",\"jwt\":\"$1\"}" "http://127.0.0.1:$PA/v1/auth/jwt-peer-$B/login" | sed -n 's/.*"client_token":"\([^"]*\)".*/\1/p'
}
eso_sim "$PB"
ESO_B="$(eso_login "$PB" a)"
PEER_JWT="$(BAO_TOKEN="$ESO_B" timeout 20 bao read -field=token identity/oidc/token/openbao-peer-push || true)"
[ -n "$PEER_JWT" ] && pass "L6 the eso-reader of namespace a mints its push token through B's identity OIDC role" || fail "L6 B could not mint a peer token"
CLAIMS="$(printf '%s' "$PEER_JWT" | cut -d. -f2 | python3 -c 'import base64,sys; s=sys.stdin.read().strip(); print(base64.urlsafe_b64decode(s+"="*(-len(s)%4)).decode())')"
python3 -c 'import json,sys; c=json.loads(sys.argv[1]); assert c["iss"]==sys.argv[2] and c["aud"]=="openbao-peer-push" and c["openova_region"]==sys.argv[3] and c["openova_namespace"]=="a", c' \
  "$CLAIMS" "http://127.0.0.1:$PB/v1/identity/oidc" "$B" && pass "L6 token claims: iss = B's discovered issuer, aud openbao-peer-push, openova_region=B, openova_namespace=a" || fail "L6 token claims $CLAIMS"

export BAO_ADDR="http://127.0.0.1:$PA"
PEER_TOK="$(peer_login "$PEER_JWT")"
[ -n "$PEER_TOK" ] && pass "L6 B's token logs in to A at auth/jwt-peer-$B" || fail "L6 B's token was refused by A"
P=(-H "X-Vault-Token: $PEER_TOK")
[ "$(code "${P[@]}" -X POST -d '{"data":{"ca.crt":"x"}}' "$BAO_ADDR/v1/secret/data/openova/apps/a/x")" = 200 ] && pass "L6 create under secret/data/openova/apps/a/x" || fail "L6 create under openova/apps denied"
[ "$(code "${P[@]}" "$BAO_ADDR/v1/secret/data/openova/apps/a/x")" = 200 ] && pass "L6 read under secret/data/openova/apps/a/x" || fail "L6 read under openova/apps denied"
[ "$(code "${P[@]}" -X POST -d '{"data":{"ca.crt":"y"}}' "$BAO_ADDR/v1/secret/data/openova/apps/a/x")" = 200 ] && pass "L6 update under openova/apps" || fail "L6 update under openova/apps denied"
[ "$(code "${P[@]}" -X POST -d '{"custom_metadata":{"managed-by":"external-secrets"}}' "$BAO_ADDR/v1/secret/metadata/openova/apps/a/x")" = 204 ] && [ "$(code "${P[@]}" "$BAO_ADDR/v1/secret/metadata/openova/apps/a/x")" = 200 ] && pass "L6 write and read the metadata a PushSecret marks its value with" || fail "L6 metadata of the own value denied"
[ "$(code "${P[@]}" -X DELETE "$BAO_ADDR/v1/secret/data/openova/apps/a/x")" = 403 ] && pass "L6 delete denied" || fail "L6 delete allowed"
[ "$(code "${P[@]}" -X DELETE "$BAO_ADDR/v1/secret/metadata/openova/apps/a/x")" = 403 ] && pass "L6 metadata delete denied" || fail "L6 metadata delete allowed"
[ "$(code "${P[@]}" -X POST -d '{"data":{"k":"v"}}' "$BAO_ADDR/v1/secret/data/other/x")" = 403 ] && pass "L6 write outside openova/apps denied" || fail "L6 write outside openova/apps allowed"
[ "$(code "${P[@]}" "$BAO_ADDR/v1/secret/data/x")" = 403 ] && pass "L6 read outside openova/apps denied" || fail "L6 read outside openova/apps allowed"

# SEC-640: the limit per namespace, at A's own policy (no admission here).
R0=(-H "X-Vault-Token: root")
[ "$(code "${R0[@]}" -X POST -d '{"data":{"v":"of-b"}}' "$BAO_ADDR/v1/secret/data/openova/apps/b/x")" = 200 ] || fail "L6 could not write the value of namespace b"
d=""
for call in "GET data/openova/apps/b/x" "POST data/openova/apps/b/x" "POST data/openova/apps/b/new" "GET metadata/openova/apps/b/x" "POST metadata/openova/apps/b/x" "DELETE metadata/openova/apps/b/x" "LIST metadata/openova/apps/b" "LIST metadata/openova/apps" "GET data/openova/apps/ab/x" "POST data/openova/apps/x"; do
  got="$(code "${P[@]}" -X "${call%% *}" -d '{"data":{"v":"of-a"}}' "$BAO_ADDR/v1/secret/${call#* }")"
  [ "$got" = 403 ] || d="$d [$call: $got]"
done
[ -z "$d" ] && pass "L6 A refuses namespace a's login every path of another namespace" || fail "L6 namespace a's login reached another namespace at A:$d"
PEER_B="$(peer_login "$(BAO_TOKEN="$(eso_login "$PB" b)" BAO_ADDR="http://127.0.0.1:$PB" timeout 20 bao read -field=token identity/oidc/token/openbao-peer-push || true)")"
[ -n "$PEER_B" ] && [ "$(code -H "X-Vault-Token: $PEER_B" "$BAO_ADDR/v1/secret/data/openova/apps/b/x")" = 200 ] && [ "$(code -H "X-Vault-Token: $PEER_B" "$BAO_ADDR/v1/secret/data/openova/apps/a/x")" = 403 ] \
  && pass "L6 namespace b's own login reads b's value and not a's" || fail "L6 namespace b's login at A"
# A region that still issues the token without a namespace: B's identity role
# as it was before, then the rendered one again.
ROLE_B="http://127.0.0.1:$PB/v1/identity/oidc/role/openbao-peer-push"
python3 -c 'import json,sys; r=json.load(open(sys.argv[1])); r["template"]=json.dumps({"openova_region": sys.argv[2]}); print(json.dumps(r))' "$TMP/desired-B/identity.oidc.role.openbao-peer-push.json" "$B" > "$TMP/old-issuer.json"
old="$(code "${R0[@]}" -X POST -d "@$TMP/old-issuer.json" "$ROLE_B")"
BARE_TOK="$(peer_login "$(BAO_TOKEN="$ESO_B" BAO_ADDR="http://127.0.0.1:$PB" timeout 20 bao read -field=token identity/oidc/token/openbao-peer-push || true)")"
back="$(code "${R0[@]}" -X POST -d "@$TMP/desired-B/identity.oidc.role.openbao-peer-push.json" "$ROLE_B")"
d=""
for p in a/x b/x x ""; do
  got="$(code -H "X-Vault-Token: $BARE_TOK" "$BAO_ADDR/v1/secret/data/openova/apps/$p")"
  [ "$got" = 403 ] || d="$d [$p: $got]"
done
case "$old$back" in 204204|200200) ;; *) d="$d [issuer role: $old $back]" ;; esac
[ -n "$BARE_TOK" ] && [ -z "$d" ] && pass "L6 a token that names no namespace reaches nothing at A" || fail "L6 a token without a namespace: login '${BARE_TOK:+yes}'$d"
eso_sim "$PA"
ESO_A="$(eso_login "$PA" a)"
SELF_JWT="$(BAO_TOKEN="$ESO_A" timeout 20 bao read -field=token identity/oidc/token/openbao-peer-push)"
[ "$(code -X POST -d "{\"role\":\"openbao-peer-push\",\"jwt\":\"$SELF_JWT\"}" "$BAO_ADDR/v1/auth/jwt-peer-$B/login")" = 400 ] && pass "L6 a token minted by A itself is refused at jwt-peer-$B" || fail "L6 A's own token was accepted as B's"

# ── L18 SEC-661: a region that is not the peer, on its own real server ──
# One tick of B first: it writes B's rendered identity role again, with the
# accessor of the login mount in it.
run_reconciler "$PB" "$TMP/desired-B" || fail "L18 B did not converge"
jq -n --arg s "$C" --arg r "$(jq -cn '[$ARGS.positional[] | {cloudRegion: .}]' --args "$A" "$B" "$C")" --arg l "$STAGE" \
  '{baoAddress: "http://x", listenerStage: $l, peerTrust: {selfRegion: $s, regions: $r}}' > "$TMP/vC.json"
helm template openbao "$CHART" --namespace openbao -f "$TMP/vC.json" > "$TMP/render-C.yaml"
yq -o json 'select(.kind == "ConfigMap" and .metadata.name == "openbao-config-desired") | .data' "$TMP/render-C.yaml" > "$TMP/desired-C.json"
mkdir "$TMP/desired-C"
while read -r k; do
  jq -j --arg k "$k" '.[$k]' "$TMP/desired-C.json" | sed -e "s|http://openbao-$A.openbao.svc.cluster.local:8200|http://127.0.0.1:$PA|g" \
    -e "s|http://openbao-$B.openbao.svc.cluster.local:8200|http://127.0.0.1:$PB|g" -e "s|http://openbao-$C.openbao.svc.cluster.local:8200|http://127.0.0.1:$PT|g" > "$TMP/desired-C/$k"
done < <(jq -r 'keys[]' "$TMP/desired-C.json")
bao server -dev -dev-no-store-token -dev-root-token-id=root -dev-listen-address="127.0.0.1:$PT" > "$TMP/devT.log" 2>&1 & PIDS+=($!)
wait_up "$PT" "dev server of the third region"
setup_server "$PT"
run_reconciler "$PT" "$TMP/desired-C" || { fail "L18 the third region did not converge"; tail -n 15 "$TMP/reconcile-$PT.log"; }
eso_sim "$PT"
push_token() {  # $1 server port -> the push token of the eso-reader of namespace a there
  "${CURL[@]}" -H "X-Vault-Token: $(eso_login "$1" a)" "http://127.0.0.1:$1/v1/identity/oidc/token/openbao-peer-push" | jq -r '.data.token // empty'
}
names() {  # $1 token -> "<region> <namespace> <server that signed it>"
  jq -rn --arg t "$1" '$t | split(".")[1] | gsub("-"; "+") | gsub("_"; "/") | @base64d | fromjson | "\(.openova_region) \(.openova_namespace) \(.iss)"' || true
}
issue_as() {  # $1 server port, $2 its region, $3 the region its tokens name from now on -> HTTP status
  "${CURL[@]}" -H "X-Vault-Token: root" "http://127.0.0.1:$1/v1/identity/oidc/role/openbao-peer-push" \
    | jq --arg o "$2" --arg n "$3" '.data | {key, client_id, ttl, template: (.template | sub($o; $n))}' > "$TMP/issue.json"
  code -H "X-Vault-Token: root" -X POST -d "@$TMP/issue.json" "http://127.0.0.1:$1/v1/identity/oidc/role/openbao-peer-push"
}
at_a() { code -X POST -d "{\"role\":\"openbao-peer-push\",\"jwt\":\"$2\"}" "http://127.0.0.1:$PA/v1/auth/jwt-peer-$1/login"; }   # $1 mount's region, $2 token -> HTTP status
T="$(push_token "$PB")"
[ "$(names "$T")" = "$B a http://127.0.0.1:$PB/v1/identity/oidc" ] && [ "$(at_a "$B" "$T")" = 200 ] \
  && pass "L18 the account of namespace a in B logs in to A" || fail "L18 B's own account: names '$(names "$T")', login $(at_a "$B" "$T")"
T="$(push_token "$PT")"
[ "$(names "$T")" = "$C a http://127.0.0.1:$PT/v1/identity/oidc" ] && [ "$(at_a "$B" "$T")" = 400 ] && [ "$(at_a "$C" "$T")" = 403 ] \
  && pass "L18 A refuses the account of the same namespace in a third region: at the peer's mount, and it has no mount for that region" \
  || fail "L18 the third region's account: names '$(names "$T")', login at B's mount $(at_a "$B" "$T"), at its own $(at_a "$C" "$T")"
# Each of the two things that refuse it, alone: the key that signed the token,
# then the region the token names.
s="$(issue_as "$PT" "$C" "$B")"; T="$(push_token "$PT")"
case "$s" in 200 | 204) ;; *) fail "L18 could not change the third region's identity role: $s" ;; esac
[ "$(names "$T")" = "$B a http://127.0.0.1:$PT/v1/identity/oidc" ] && [ "$(at_a "$B" "$T")" = 400 ] \
  && pass "L18 a token of the third region that names region B is refused: B did not sign it" || fail "L18 a token signed by the third region: names '$(names "$T")', login $(at_a "$B" "$T")"
s="$(issue_as "$PB" "$B" "$C")"; T="$(push_token "$PB")"
case "$s" in 200 | 204) ;; *) fail "L18 could not change B's identity role: $s" ;; esac
[ "$(names "$T")" = "$C a http://127.0.0.1:$PB/v1/identity/oidc" ] && [ "$(at_a "$B" "$T")" = 400 ] \
  && pass "L18 a token that B signed and that names the third region is refused" || fail "L18 a token of B that names the third region: names '$(names "$T")', login $(at_a "$B" "$T")"
run_reconciler "$PB" "$TMP/desired-B" && [ "$(at_a "$B" "$(push_token "$PB")")" = 200 ] || fail "L18 B's identity role did not come back"

# ── L8 SEC-190: mounts, templated policies, generic roles, state key (on A) ──
export BAO_ADDR="http://127.0.0.1:$PA" BAO_TOKEN=root
RT=(-H "X-Vault-Token: root")
# sso-operator-read as the sign-on reconciler writes it: the baseline
# (token_policies) of every OIDC login, so both stand-ins of a person carry it.
READ_POLICY="$(sed -n "s/^ *READ_POLICY_PAYLOAD='\(.*\)'\$/\1/p" "$TMP/render-A.yaml")"
[ "$(code "${RT[@]}" -X PUT -d "$READ_POLICY" "$BAO_ADDR/v1/sys/policies/acl/sso-operator-read")" = 204 ] || fail "L8 could not write sso-operator-read from the render"
for r in workload=workload eso-ns=eso-ns tofu-state-mint=eso-ns,tofu-state-mint tofu-state=tofu-state admin=sso-operator-read,sovereign-admin,tofu-state-backup viewer=sso-operator-read producer=producer-catalyst-api producer-tofu=producer-provider-opentofu axon=axon-credential; do
  pols="\"$(printf '%s' "${r#*=}" | sed 's/,/","/g')\""
  "${CURL[@]}" "${RT[@]}" -X POST -o /dev/null -d "{\"role_type\":\"jwt\",\"user_claim\":\"sub\",\"bound_audiences\":[\"openbao-live\"],\"claim_mappings\":{\"/kubernetes.io/namespace\":\"service_account_namespace\",\"/kubernetes.io/sa\":\"service_account_name\"},\"token_policies\":[$pols],\"token_ttl\":\"15m\"}" \
    "$BAO_ADDR/v1/auth/login-jwt/role/sim-${r%%=*}"
done
login_as() {  # $1 stand-in role, $2 namespace, $3 service account -> client token
  "${CURL[@]}" -X POST -d "{\"role\":\"sim-$1\",\"jwt\":\"$(mint "system:serviceaccount:$2:$3")\"}" "$BAO_ADDR/v1/auth/login-jwt/login" | sed -n 's/.*"client_token":"\([^"]*\)".*/\1/p'
}
has() { printf '%s' "$1" | grep -F -- "$2" >/dev/null; }   # $1 text, $2 fixed string
K="$("${CURL[@]}" "${RT[@]}" "$BAO_ADDR/v1/transit/keys/tofu-state")"
has "$K" '"type":"aes256-gcm96"' && has "$K" '"exportable":true' && has "$K" '"allow_plaintext_backup":true' && has "$K" '"deletion_allowed":false' \
  && pass "L8 key transit/keys/tofu-state: aes256-gcm96, exportable, plaintext backup allowed, not deletable" || fail "L8 state key $K"
TR="$("${CURL[@]}" "${RT[@]}" "$BAO_ADDR/v1/auth/token/roles/tofu-state")"
has "$TR" '"allowed_policies":["tofu-state"]' && has "$TR" '"orphan":true' && has "$TR" '"renewable":false' && has "$TR" '"token_explicit_max_ttl":3600' \
  && pass "L8 token role tofu-state: policy tofu-state, orphan, not renewable, at most 1h" || fail "L8 token role $TR"

ESO="$(login_as eso-ns a eso-reader)"; E=(-H "X-Vault-Token: $ESO")
[ -n "$ESO" ] && [ "$(code "${E[@]}" -X POST -d '{"data":{"v":"seed"}}' "$BAO_ADDR/v1/mounted/data/a/sa/x/t")" = 200 ] \
  && pass "L8 eso-ns of namespace a creates mounted/data/a/sa/x/t" || fail "L8 eso-ns could not seed mounted/data/a/sa/x/t"
[ "$(code "${E[@]}" -X POST -d '{"data":{"v":"again"}}' "$BAO_ADDR/v1/mounted/data/a/sa/x/t")" = 403 ] && pass "L8 eso-ns cannot rewrite a value (create only)" || fail "L8 eso-ns rewrote a value"
[ "$(code "${E[@]}" "$BAO_ADDR/v1/mounted/data/a/sa/x/t")" = 403 ] && pass "L8 eso-ns cannot read the value it created" || fail "L8 eso-ns read a value below mounted/"
[ "$(code "${E[@]}" -X POST -d '{"data":{"v":"x"}}' "$BAO_ADDR/v1/mounted/data/b/shared/t")" = 403 ] && pass "L8 eso-ns of a cannot write below namespace b" || fail "L8 eso-ns of a wrote below b"
# A PushSecret through SecretStore openbao (External Secrets 0.16.2,
# pkg/provider/vault client_get.go SecretExists, client_push.go PushSecret):
# GET data (absent), PUT metadata custom_metadata, PUT data. The store first
# carries the eso-ns text without the metadata write, as a running Sovereign
# did; one tick of the chart's desired state replaces it, for the same token.
PM="$BAO_ADDR/v1/secret/metadata/openova/apps/a/minio-password/e1"; PD="$BAO_ADDR/v1/secret/data/openova/apps/a/minio-password/e1"
LBL='{"custom_metadata":{"managed-by":"external-secrets"}}'
cp -r "$TMP/desired-A" "$TMP/desired-old"
sed -i 's/\\"create\\", \\"update\\", \\"read\\", \\"list\\", \\"delete\\"/\\"read\\", \\"list\\", \\"delete\\"/' "$TMP/desired-old/sys.policies.acl.eso-ns.json"
run_reconciler "$PA" "$TMP/desired-old" && [ "$(code "${E[@]}" "$PD")" = 404 ] && [ "$(code "${E[@]}" -X PUT -d "$LBL" "$PM")" = 403 ] \
  && pass "L8 under the old eso-ns text the push's metadata write is refused (the 403 of the Sovereign)" || fail "L8 the old eso-ns text did not refuse the metadata write"
run_reconciler "$PA" "$TMP/desired-A" || fail "L8 the tick of the chart's desired state did not converge"
[ "$(code "${E[@]}" "$PD")" = 404 ] && [ "$(code "${E[@]}" -X PUT -d "$LBL" "$PM")" = 204 ] && [ "$(code "${E[@]}" -X PUT -d "$LBL" "$PM")" = 204 ] \
  && [ "$(code "${E[@]}" -X PUT -d '{"data":{"password":"p1"}}' "$PD")" = 200 ] && has "$("${CURL[@]}" "${E[@]}" "$PD")" '"data":{"password":"p1"}' \
  && has "$("${CURL[@]}" "${E[@]}" "$PM")" '"custom_metadata":{"managed-by":"external-secrets"}' \
  && pass "L8 after one tick eso-ns of a pushes: metadata PUT on a new and an existing key, data PUT, value and managed-by read back" || fail "L8 eso-ns of a could not make the requests of a push"
[ "$(code "${E[@]}" -X PUT -d "$LBL" "$BAO_ADDR/v1/secret/metadata/openova/apps/b/minio-password/e1")" = 403 ] \
  && [ "$(code "${E[@]}" -X PUT -d '{"data":{"password":"x"}}' "$BAO_ADDR/v1/secret/data/openova/apps/b/minio-password/e1")" = 403 ] \
  && [ "$(code "${E[@]}" -X PUT -d "$LBL" "$BAO_ADDR/v1/secret/metadata/openova/apps/ab/minio-password/e1")" = 403 ] \
  && pass "L8 eso-ns of a is refused the metadata and the data of namespace b (and of ab)" || fail "L8 eso-ns of a wrote the push of another namespace"
for p in b/shared/t a/sa/y/t a/shared/t; do "${CURL[@]}" "${RT[@]}" -X POST -o /dev/null -d '{"data":{"v":"root"}}' "$BAO_ADDR/v1/mounted/data/$p"; done
WL="$(login_as workload a x)"; W=(-H "X-Vault-Token: $WL")
[ -n "$WL" ] && [ "$(code "${W[@]}" "$BAO_ADDR/v1/mounted/data/a/sa/x/t")" = 200 ] && [ "$(code "${W[@]}" "$BAO_ADDR/v1/mounted/data/a/shared/t")" = 200 ] \
  && pass "L8 workload a/x reads mounted/data/a/sa/x/t and a/shared/t" || fail "L8 workload a/x could not read its own paths"
[ "$(code "${W[@]}" "$BAO_ADDR/v1/mounted/data/b/shared/t")" = 403 ] && [ "$(code "${W[@]}" "$BAO_ADDR/v1/mounted/data/a/sa/y/t")" = 403 ] \
  && pass "L8 workload a/x is refused b/shared/t and a/sa/y/t" || fail "L8 workload a/x read another namespace or service account"

MINT="$(login_as tofu-state-mint crossplane-system eso-reader)"
ST="$("${CURL[@]}" -H "X-Vault-Token: $MINT" -X POST -d '{}' "$BAO_ADDR/v1/auth/token/create/tofu-state" | sed -n 's/.*"client_token":"\([^"]*\)".*/\1/p')"
S=(-H "X-Vault-Token: $ST")
LS="$("${CURL[@]}" "${S[@]}" "$BAO_ADDR/v1/auth/token/lookup-self")"
[ -n "$ST" ] && has "$LS" '"policies":["default","tofu-state"]' && has "$LS" '"orphan":true' && has "$LS" '"renewable":false' \
  && [ "$(code "${S[@]}" -X POST -d '{}' "$BAO_ADDR/v1/transit/datakey/plaintext/tofu-state")" = 200 ] \
  && pass "L8 a token minted at auth/token/create/tofu-state (orphan, not renewable) gets a data key" || fail "L8 minted state token: $LS"
[ "$(code "${S[@]}" "$BAO_ADDR/v1/secret/data/x")" = 403 ] && [ "$(code "${S[@]}" -X POST -d '{"data":{"k":"v"}}' "$BAO_ADDR/v1/secret/data/x")" = 403 ] \
  && [ "$(code "${S[@]}" "$BAO_ADDR/v1/transit/backup/tofu-state")" = 403 ] && [ "$(code -H "X-Vault-Token: $MINT" -X POST -d '{}' "$BAO_ADDR/v1/transit/datakey/plaintext/tofu-state")" = 403 ] \
  && pass "L8 the state token reaches nothing under secret/ nor the backup; the minter cannot use the key" || fail "L8 the state token or its minter reached too far"
JOB="$(login_as tofu-state catalyst sovereign-ops)"; J=(-H "X-Vault-Token: $JOB")
CT="$("${CURL[@]}" "${J[@]}" -X POST -d '{}' "$BAO_ADDR/v1/transit/datakey/plaintext/tofu-state" | sed -n 's/.*"ciphertext":"\([^"]*\)".*/\1/p')"
[ -n "$CT" ] && [ "$(code "${J[@]}" -X POST -d "{\"ciphertext\":\"$CT\"}" "$BAO_ADDR/v1/transit/decrypt/tofu-state")" = 200 ] \
  && pass "L8 a job identity of role tofu-state encrypts and decrypts with the state key" || fail "L8 job identity could not use the state key"

ADM="$(login_as admin openbao human)"; AD=(-H "X-Vault-Token: $ADM")
WRAP="$("${CURL[@]}" "${AD[@]}" -H 'X-Vault-Wrap-TTL: 1h' "$BAO_ADDR/v1/transit/backup/tofu-state" | sed -n 's/.*"wrap_info":{"token":"\([^"]*\)".*/\1/p')"
[ -n "$WRAP" ] && has "$("${CURL[@]}" -H "X-Vault-Token: $WRAP" -X POST "$BAO_ADDR/v1/sys/wrapping/unwrap")" '"backup":"' \
  && pass "L8 the administrators take the wrapped backup of the state key and unwrap it once" || fail "L8 wrapped backup of the state key"
[ "$(code "${AD[@]}" "$BAO_ADDR/v1/secret/data/x")" = 403 ] && [ "$(code "${AD[@]}" "$BAO_ADDR/v1/mounted/data/a/shared/t")" = 403 ] \
  && [ "$(code "${AD[@]}" -X LIST "$BAO_ADDR/v1/secret/metadata")" = 200 ] && [ "$(code "${AD[@]}" "$BAO_ADDR/v1/sys/mounts")" = 200 ] \
  && [ "$(code "${AD[@]}" -X PUT -d '{"policy":"path \"*\" { capabilities = [\"sudo\"] }"}' "$BAO_ADDR/v1/sys/policies/acl/x")" = 403 ] && [ "$(code "${AD[@]}" -X PUT "$BAO_ADDR/v1/sys/seal")" = 403 ] \
  && pass "L8 sovereign-admin lists metadata and mounts, reads no value, writes no policy, cannot seal" || fail "L8 sovereign-admin scope"
VWR="$(login_as viewer openbao human)"; V=(-H "X-Vault-Token: $VWR")
[ -n "$VWR" ] && [ "$(code "${V[@]}" -X LIST "$BAO_ADDR/v1/secret/metadata")" = 200 ] \
  && [ "$(code "${V[@]}" "$BAO_ADDR/v1/transit/backup/tofu-state")" = 403 ] && [ "$(code "${V[@]}" "$BAO_ADDR/v1/transit/export/encryption-key/tofu-state")" = 403 ] \
  && [ "$(code "${AD[@]}" "$BAO_ADDR/v1/transit/export/encryption-key/tofu-state")" = 403 ] \
  && [ "$(code "${V[@]}" "$BAO_ADDR/v1/mounted/data/a/shared/t")" = 403 ] && [ "$(code "${V[@]}" "$BAO_ADDR/v1/secret/data/openova/apps/x")" = 403 ] \
  && pass "L8 the OIDC baseline lists but is refused the backup and export of the state key and every value; an administrator cannot export the key" || fail "L8 the OIDC baseline sso-operator-read reached a value or the state key"
[ "$(code "${H[@]}" -X POST -d '{}' "$BAO_ADDR/v1/transit/datakey/plaintext/tofu-state")" = 403 ] && [ "$(code "${H[@]}" "$BAO_ADDR/v1/transit/backup/tofu-state")" = 403 ] \
  && [ "$(code "${H[@]}" -X POST -d '{}' "$BAO_ADDR/v1/auth/token/create/tofu-state")" = 403 ] \
  && pass "L8 config-admin cannot use the state key, back it up or mint a state token" || fail "L8 config-admin reached the state key"

# ── L9 SEC-192: producer identities and axon-credential (on A) ──
PRD="$(login_as producer catalyst-system catalyst-api-cutover-driver)"; PR=(-H "X-Vault-Token: $PRD")
UV="$BAO_ADDR/v1/mounted/data/o1/shared/user-db/e1"
[ -n "$PRD" ] && [ "$(code "${PR[@]}" -X POST -d '{"data":{"v":"one"}}' "$UV")" = 200 ] && [ "$(code "${PR[@]}" -X POST -d '{"data":{"v":"two"}}' "$UV")" = 200 ] \
  && pass "L9 producer catalyst-api creates and updates mounted/data/o1/shared/user-db/e1 of namespace o1" || fail "L9 producer catalyst-api could not write its pattern +/shared/user-*"
[ "$(code "${PR[@]}" "$UV")" = 403 ] && [ "$(code "${PR[@]}" "$BAO_ADDR/v1/mounted/metadata/o1/shared/user-db/e1")" = 200 ] \
  && [ "$(code "${PR[@]}" -X POST -d '{"data":{"v":"x"}}' "$BAO_ADDR/v1/mounted/data/o1/shared/user-tmp/e1")" = 200 ] \
  && [ "$(code "${PR[@]}" -X DELETE "$BAO_ADDR/v1/mounted/metadata/o1/shared/user-tmp/e1")" = 204 ] \
  && pass "L9 the producer cannot read the value it wrote, and reads and deletes its metadata" || fail "L9 the producer read a value, or not its metadata"
for p in o1/shared/other/e1 o1/sa/x/user-db/e1 axon/sa/axon/other/e1; do "${CURL[@]}" "${RT[@]}" -X POST -o /dev/null -d '{"data":{"v":"root"}}' "$BAO_ADDR/v1/mounted/data/$p"; done
[ "$(code "${PR[@]}" -X POST -d '{"data":{"v":"x"}}' "$BAO_ADDR/v1/mounted/data/o1/shared/other/e1")" = 403 ] \
  && [ "$(code "${PR[@]}" -X POST -d '{"data":{"v":"x"}}' "$BAO_ADDR/v1/mounted/data/o1/sa/x/user-db/e1")" = 403 ] \
  && [ "$(code "${PR[@]}" -X POST -d '{"data":{"v":"x"}}' "$BAO_ADDR/v1/secret/data/openova/apps/o1/x")" = 403 ] \
  && pass "L9 the producer is refused paths outside its patterns (o1/shared/other, o1/sa/x, secret/)" || fail "L9 the producer wrote outside its patterns"
CW="$(login_as workload o1 app)"
has "$("${CURL[@]}" -H "X-Vault-Token: $CW" "$UV")" '"data":{"v":"two"}' \
  && pass "L9 a pod of namespace o1 reads the value the producer wrote, at its second version" || fail "L9 the consumer could not read the produced value"
RB="$BAO_ADDR/v1/mounted/data/catalyst-system/sa/catalyst-api-cutover-driver/gitea-robot-r1/e1"
OWN="$(login_as workload catalyst-system catalyst-api-cutover-driver)"
[ "$(code "${PR[@]}" -X POST -d '{"data":{"token":"t"}}' "$RB")" = 200 ] && [ "$(code "${PR[@]}" "$RB")" = 403 ] && [ "$(code -H "X-Vault-Token: $OWN" "$RB")" = 200 ] \
  && pass "L9 catalyst-api writes a robot token as producer and reads it back only through its own workload identity" || fail "L9 robot token write or read-back"
MC="$BAO_ADDR/v1/mounted/data/axon/sa/axon/model-credential/e1"
[ "$(code "${PR[@]}" -X POST -d '{"data":{"document":"seed"}}' "$MC")" = 200 ] && [ "$(code "${PR[@]}" "$MC")" = 403 ] \
  && pass "L9 catalyst-api seeds the simulation back end's model credential and cannot read it" || fail "L9 catalyst-api seed of the model credential"
AX="$(login_as axon axon axon)"; AXH=(-H "X-Vault-Token: $AX")
[ -n "$AX" ] && has "$("${CURL[@]}" "${AXH[@]}" "$MC")" '"data":{"document":"seed"}' \
  && [ "$(code "${AXH[@]}" -X POST -d '{"options":{"cas":1},"data":{"document":"refreshed"}}' "$MC")" = 200 ] \
  && has "$("${CURL[@]}" "${AXH[@]}" "$MC")" '"data":{"document":"refreshed"}' \
  && pass "L9 axon-credential reads its model credential and writes it back with check-and-set" || fail "L9 axon-credential own-path read or write-back"
[ "$(code "${AXH[@]}" "$BAO_ADDR/v1/mounted/data/axon/sa/axon/other/e1")" = 403 ] && [ "$(code "${AXH[@]}" -X POST -d '{"data":{"v":"x"}}' "$BAO_ADDR/v1/mounted/data/axon/shared/x/e1")" = 403 ] \
  && [ "$(code "${AXH[@]}" -X DELETE "$BAO_ADDR/v1/mounted/metadata/axon/sa/axon/model-credential/e1")" = 403 ] && [ "$(code "${AXH[@]}" "$UV")" = 403 ] \
  && pass "L9 axon-credential reaches nothing beside its model-credential path and cannot delete it" || fail "L9 axon-credential reached too far"

# ── L13 CLD-221: producer provider-opentofu writes an object-storage binding (on A) ──
# The requests of vault_kv_secret_v2 (provider vault 5.14.0) as the unit module
# objectbucket sets it, disable_read and delete_all_versions: a PUT of the data
# on create and on update, no read of the value, and on delete a DELETE of the
# metadata, which removes every version.
PTF="$(login_as producer-tofu crossplane-system provider-opentofu)"; PTB=(-H "X-Vault-Token: $PTF")
BV="$BAO_ADDR/v1/mounted/data/o1/shared/binding-media/e1"; BM="$BAO_ADDR/v1/mounted/metadata/o1/shared/binding-media/e1"
[ -n "$PTF" ] && [ "$(code "${PTB[@]}" -X PUT -d '{"data":{"bucket":"b1"}}' "$BV")" = 200 ] && [ "$(code "${PTB[@]}" -X PUT -d '{"data":{"bucket":"b2"}}' "$BV")" = 200 ] \
  && pass "L13 producer provider-opentofu creates and updates the binding mounted/data/o1/shared/binding-media/e1 of namespace o1" || fail "L13 producer provider-opentofu could not write its pattern +/shared/binding-*"
[ "$(code "${PTB[@]}" "$BV")" = 403 ] && [ "$(code "${PTB[@]}" "$BM")" = 200 ] \
  && pass "L13 the producer cannot read the binding it wrote, and reads its metadata" || fail "L13 the producer read the binding, or not its metadata"
CB="$(login_as workload o1 app)"
has "$("${CURL[@]}" -H "X-Vault-Token: $CB" "$BV")" '"data":{"bucket":"b2"}' \
  && pass "L13 a pod of namespace o1 reads the binding at its second version" || fail "L13 the consumer could not read the binding"
[ "$(code "${PTB[@]}" -X DELETE "$BM")" = 204 ] && [ "$(code "${RT[@]}" "$BV")" = 404 ] && [ "$(code "${RT[@]}" "$BM")" = 404 ] \
  && pass "L13 the producer's delete of the metadata removes the binding, every version and the metadata" || fail "L13 the delete left the binding or its metadata"
[ "$(code "${PTB[@]}" -X PUT -d '{"data":{"v":"x"}}' "$BAO_ADDR/v1/mounted/data/o1/shared/user-db/e1")" = 403 ] \
  && [ "$(code "${PTB[@]}" -X PUT -d '{"data":{"v":"x"}}' "$BAO_ADDR/v1/mounted/data/o1/sa/x/binding-media/e1")" = 403 ] \
  && [ "$(code "${PTB[@]}" -X PUT -d '{"data":{"v":"x"}}' "$BAO_ADDR/v1/secret/data/openova/apps/o1/x")" = 403 ] \
  && [ "$(code "${PTB[@]}" -X DELETE "$BAO_ADDR/v1/mounted/metadata/o1/shared/user-db/e1")" = 403 ] \
  && pass "L13 the producer is refused o1/shared/user-db, o1/sa/x/binding-media, secret/ and the metadata delete of another value" || fail "L13 the producer wrote or deleted outside +/shared/binding-*"

# ── L10 SEC-196: the hand-over identity sovereign-ops (on A) ──
# The stand-in carries the policies of the rendered role sovereign-ops; L1
# checked that role's bindings on auth/kubernetes against the same payload.
SOP=""
[ -f "$TMP/desired-A/auth.kubernetes.role.sovereign-ops.json" ] && SOP="$(sed -n 's/.*"policies":\[\([^]]*\)\].*/\1/p' "$TMP/desired-A/auth.kubernetes.role.sovereign-ops.json")"
[ -n "$SOP" ] || fail "L10 the render has no role sovereign-ops with policies; the stand-in below carries none"
"${CURL[@]}" "${RT[@]}" -X POST -o /dev/null -d "{\"role_type\":\"jwt\",\"user_claim\":\"sub\",\"bound_audiences\":[\"openbao-live\"],\"claim_mappings\":{\"/kubernetes.io/namespace\":\"service_account_namespace\",\"/kubernetes.io/sa\":\"service_account_name\"},\"token_policies\":[$SOP],\"token_ttl\":\"15m\"}" \
  "$BAO_ADDR/v1/auth/login-jwt/role/sim-sovops"
OPS="$(login_as sovops catalyst sovereign-ops)"; O=(-H "X-Vault-Token: $OPS")
IN="$BAO_ADDR/v1/secret/data/catalyst/tofu/sovereign-base-inputs"
CL="$BAO_ADDR/v1/secret/data/catalyst/cloud/p1/sovereign"
AR="$BAO_ADDR/v1/secret/data/catalyst/tofu-phase0-archive"
[ -n "$OPS" ] && [ "$(code "${O[@]}" -X POST -d '{"data":{"v":"one"}}' "$IN")" = 200 ] && [ "$(code "${O[@]}" -X POST -d '{"data":{"v":"two"}}' "$IN")" = 200 ] \
  && has "$("${CURL[@]}" "${O[@]}" "$IN")" '"data":{"v":"two"}' \
  && pass "L10 sovereign-ops creates, updates and reads back the hand-over inputs at secret/data/catalyst/tofu/sovereign-base-inputs" || fail "L10 sovereign-ops could not write or read back the hand-over inputs"
[ "$(code "${O[@]}" -X POST -d '{"data":{"k":"c1"}}' "$CL")" = 200 ] && has "$("${CURL[@]}" "${O[@]}" "$CL")" '"data":{"k":"c1"}' \
  && pass "L10 sovereign-ops writes and reads back a cloud credential at secret/data/catalyst/cloud/p1/sovereign" || fail "L10 sovereign-ops could not write or read a cloud credential"
# SEC-197: the hand-over inputs that External Secrets reads in catalyst-infra.
CI="$BAO_ADDR/v1/secret/data/openova/apps/catalyst-infra"
[ "$(code "${O[@]}" -X POST -d '{"data":{"password":"one"}}' "$CI/sovereign-base-secret-inputs/e1")" = 200 ] \
  && [ "$(code "${O[@]}" -X POST -d '{"data":{"password":"two"}}' "$CI/sovereign-base-secret-inputs/e1")" = 200 ] \
  && has "$("${CURL[@]}" "${O[@]}" "$CI/sovereign-base-secret-inputs/e1")" '"data":{"password":"two"}' \
  && pass "L10 sovereign-ops creates, updates and reads back the hand-over inputs at secret/data/openova/apps/catalyst-infra/sovereign-base-secret-inputs/e1" \
  || fail "L10 sovereign-ops could not write or read back the hand-over inputs of catalyst-infra"
for p in other/e1 sovereign-base-secret-inputs-x/e1; do "${CURL[@]}" "${RT[@]}" -X POST -o /dev/null -d '{"data":{"password":"n"}}' "$CI/$p"; done
[ "$(code "${O[@]}" "$CI/other/e1")" = 403 ] && [ "$(code "${O[@]}" -X POST -d '{"data":{"password":"x"}}' "$CI/other/e1")" = 403 ] \
  && [ "$(code "${O[@]}" "$CI/sovereign-base-secret-inputs-x/e1")" = 403 ] && [ "$(code "${O[@]}" -X POST -d '{"data":{"password":"x"}}' "$CI/sovereign-base-secret-inputs-x/e1")" = 403 ] \
  && [ "$(code "${O[@]}" -X LIST "$BAO_ADDR/v1/secret/metadata/openova/apps/catalyst-infra")" = 403 ] \
  && [ "$(code "${O[@]}" -X DELETE "$BAO_ADDR/v1/secret/metadata/openova/apps/catalyst-infra/sovereign-base-secret-inputs/e1")" = 403 ] \
  && [ "$(code "${O[@]}" -X POST -d '{"data":{"password":"x"}}' "$BAO_ADDR/v1/secret/data/openova/apps/catalyst/sovereign-base-secret-inputs/e1")" = 403 ] \
  && pass "L10 sovereign-ops is refused a neighbouring name of catalyst-infra (other, sovereign-base-secret-inputs-x), the listing, the inputs' metadata delete and the same name in another namespace" \
  || fail "L10 sovereign-ops reached beyond the hand-over inputs of catalyst-infra"
# SEC-229: a reader path of handoverReaders, and no other name of its namespace.
HR="$BAO_ADDR/v1/secret/data/openova/apps/machine-ops"
[ "$(code "${O[@]}" -X POST -d '{"data":{"password":"one"}}' "$HR/cloud-credential/e1")" = 200 ] \
  && [ "$(code "${O[@]}" -X POST -d '{"data":{"password":"x"}}' "$HR/other/e1")" = 403 ] \
  && pass "L10 sovereign-ops writes the reader path machine-ops/cloud-credential/e1 of handoverReaders and is refused machine-ops/other/e1" \
  || fail "L10 sovereign-ops could not write machine-ops/cloud-credential/e1, or wrote machine-ops/other/e1"
for p in catalyst/tofu-phase0-archive catalyst/tofu-phase0-archive/0a/000 catalyst/other/x sso/x; do "${CURL[@]}" "${RT[@]}" -X POST -o /dev/null -d '{"data":{"bundle":"b"}}' "$BAO_ADDR/v1/secret/data/$p"; done
has "$("${CURL[@]}" "${O[@]}" "$AR")" '"data":{"bundle":"b"}' && [ "$(code "${O[@]}" -X POST -d '{"data":{"bundle":"x"}}' "$AR")" = 403 ] \
  && [ "$(code "${O[@]}" "$BAO_ADDR/v1/secret/metadata/catalyst/tofu-phase0-archive")" = 200 ] \
  && pass "L10 sovereign-ops reads the hand-over archive and its metadata and cannot rewrite it" || fail "L10 sovereign-ops archive read, or it rewrote the archive"
# SOV-655: the parts of the archive lie below its index.
has "$("${CURL[@]}" "${O[@]}" "$AR/0a/000")" '"data":{"bundle":"b"}' && [ "$(code "${O[@]}" -X POST -d '{"data":{"bundle":"x"}}' "$AR/0a/000")" = 403 ] \
  && [ "$(code "${O[@]}" -X LIST "$BAO_ADDR/v1/secret/metadata/catalyst/tofu-phase0-archive")" = 200 ] \
  && [ "$(code "${O[@]}" -X LIST "$BAO_ADDR/v1/secret/metadata/catalyst/tofu-phase0-archive/0a")" = 200 ] \
  && pass "L10 sovereign-ops reads and lists the parts of the hand-over archive and cannot rewrite one" || fail "L10 sovereign-ops archive part read or list, or it rewrote a part"
[ "$(code "${O[@]}" "$BAO_ADDR/v1/secret/data/catalyst/other/x")" = 403 ] && [ "$(code "${O[@]}" -X POST -d '{"data":{"k":"v"}}' "$BAO_ADDR/v1/secret/data/catalyst/other/x")" = 403 ] \
  && [ "$(code "${O[@]}" -X POST -d '{"data":{"k":"v"}}' "$BAO_ADDR/v1/secret/data/catalyst/mothership/cloud/p1")" = 403 ] && [ "$(code "${O[@]}" "$BAO_ADDR/v1/secret/data/sso/x")" = 403 ] \
  && [ "$(code "${O[@]}" -X LIST "$BAO_ADDR/v1/secret/metadata/catalyst")" = 403 ] && [ "$(code "${O[@]}" -X DELETE "$BAO_ADDR/v1/secret/metadata/catalyst/tofu/sovereign-base-inputs")" = 403 ] \
  && [ "$(code "${O[@]}" "$BAO_ADDR/v1/mounted/data/a/shared/t")" = 403 ] && [ "$(code "${O[@]}" "$BAO_ADDR/v1/transit/backup/tofu-state")" = 403 ] \
  && pass "L10 sovereign-ops is refused other catalyst/ values, the mothership cloud path, sso/, the listing, the inputs' metadata delete, mounted/ and the key backup" || fail "L10 sovereign-ops reached too far"
CT2="$("${CURL[@]}" "${O[@]}" -X POST -d '{}' "$BAO_ADDR/v1/transit/datakey/plaintext/tofu-state" | sed -n 's/.*"ciphertext":"\([^"]*\)".*/\1/p')"
[ -n "$CT2" ] && [ "$(code "${O[@]}" -X POST -d "{\"ciphertext\":\"$CT2\"}" "$BAO_ADDR/v1/transit/decrypt/tofu-state")" = 200 ] \
  && pass "L10 sovereign-ops encrypts and decrypts with the state key" || fail "L10 sovereign-ops could not use the state key"
[ "$(code "${O[@]}" -X DELETE "$BAO_ADDR/v1/secret/metadata/catalyst/tofu-phase0-archive")" = 204 ] && [ "$(code "${RT[@]}" "$AR")" = 404 ] \
  && [ "$(code "${RT[@]}" "$AR/0a/000")" = 200 ] && [ "$(code "${O[@]}" -X DELETE "$BAO_ADDR/v1/secret/metadata/catalyst/tofu-phase0-archive/0a/000")" = 204 ] && [ "$(code "${RT[@]}" "$AR/0a/000")" = 404 ] \
  && pass "L10 sovereign-ops deletes the hand-over archive and its parts, every version" || fail "L10 sovereign-ops could not delete the hand-over archive"

# ── L14 PRD-607: a workload signs with its own transit keys and reads their
# public keys in every region (on A and B, before L11 rewrites the accessor) ──
TA="http://127.0.0.1:$PA/v1"; TB="http://127.0.0.1:$PB/v1"
"${CURL[@]}" "${RT[@]}" -X POST -o /dev/null -d '{"role_type":"jwt","user_claim":"sub","bound_audiences":["openbao-live"],"claim_mappings":{"/kubernetes.io/namespace":"service_account_namespace","/kubernetes.io/sa":"service_account_name"},"token_policies":["workload"],"token_ttl":"15m"}' "$TB/auth/login-jwt/role/sim-workload"
BAO_ADDR="http://127.0.0.1:$PB"; WXB="$(login_as workload a x)"
BAO_ADDR="http://127.0.0.1:$PA"; WXA="$(login_as workload a x)"; WYA="$(login_as workload a y)"; WBX="$(login_as workload b x)"
printf 'record 1' > "$TMP/rec"; IN="{\"input\":\"$(base64 -w0 < "$TMP/rec")\"}"
[ -n "$WXA" ] && [ "$(code -H "X-Vault-Token: $WXA" -X POST -d "$IN" "$TA/transit/sign/a.x.sig")" = 200 ] \
  && pass "L14 workload a/x signs with its listed key a.x.sig" || fail "L14 workload a/x could not sign with a.x.sig"
SIG_A="$("${CURL[@]}" -H "X-Vault-Token: $WXA" -X POST -d "$IN" "$TA/transit/sign/a.x.sig" | jq -r '.data.signature // empty')" || true
IN2="$(printf 'record 2' | base64 -w0)"
[ -n "$SIG_A" ] && "${CURL[@]}" "${RT[@]}" -X POST -d "{\"input\":\"$(base64 -w0 < "$TMP/rec")\",\"signature\":\"$SIG_A\"}" "$TA/transit/verify/a.x.sig" | jq -e '.data.valid == true' >/dev/null \
  && "${CURL[@]}" "${RT[@]}" -X POST -d "{\"input\":\"$IN2\",\"signature\":\"$SIG_A\"}" "$TA/transit/verify/a.x.sig" | jq -e '.data.valid == false' >/dev/null \
  && pass "L14 the store's verify of a.x.sig says valid true for a/x's signature over the record and valid false over another input" || fail "L14 a/x's signature did not verify against a.x.sig, or verified over another input"
[ -n "$WYA" ] && [ -n "$WBX" ] && [ "$(code -H "X-Vault-Token: $WYA" -X POST -d "$IN" "$TA/transit/sign/a.x.sig")" = 403 ] \
  && [ "$(code -H "X-Vault-Token: $WBX" -X POST -d "$IN" "$TA/transit/sign/a.x.sig")" = 403 ] \
  && pass "L14 workloads a/y and b/x are refused the signing with a/x's key" || fail "L14 another service account signed with a/x's key"
"${CURL[@]}" -H "X-Vault-Token: $WXA" "$TA/transit/keys/a.x.sig" > "$TMP/key-A.json"
jq -e '.data.type == "rsa-3072" and .data.exportable == false' "$TMP/key-A.json" >/dev/null && jq -r '.data.keys["1"].public_key' "$TMP/key-A.json" > "$TMP/pub-A.pem" \
  && grep -q 'BEGIN PUBLIC KEY' "$TMP/pub-A.pem" && pass "L14 workload a/x reads the public key of a.x.sig (rsa-3072, not exportable)" || fail "L14 workload a/x could not read its public key"
[ "$(code -H "X-Vault-Token: $WXA" "$TA/transit/export/signing-key/a.x.sig")" = 403 ] && [ "$(code -H "X-Vault-Token: $WXA" -X POST -d '{}' "$TA/transit/keys/a.x.sig/rotate")" = 403 ] \
  && [ "$(code -H "X-Vault-Token: $WXA" -X POST -d '{"exportable":true}' "$TA/transit/keys/a.x.sig/config")" = 403 ] && [ "$(code -H "X-Vault-Token: $WXA" -X LIST "$TA/transit/keys")" = 403 ] \
  && [ "$(code -H "X-Vault-Token: $WXA" "$TA/transit/keys/a.y.sig")" = 403 ] \
  && pass "L14 workload a/x is refused the export, the rotation, the config, the listing and a/y's key" || fail "L14 workload a/x reached past its own public keys"
peer_tok() {  # $1 client token at A -> client token at B through jwt-peer-<A>
  local j; j="$("${CURL[@]}" -H "X-Vault-Token: $1" "$TA/identity/oidc/token/openbao-peer-transit-keys" | jq -r '.data.token // empty')"
  [ -n "$j" ] && "${CURL[@]}" -X POST -d "{\"role\":\"transit-keys\",\"jwt\":\"$j\"}" "$TB/auth/jwt-peer-$A/login" | jq -r '.auth.client_token // empty'
}
PX="$(peer_tok "$WXA")" || true; PY="$(peer_tok "$WYA")" || true
"${CURL[@]}" -H "X-Vault-Token: $PX" "$TB/transit/keys/a.x.sig" > "$TMP/key-B.json"
[ -n "$PX" ] && jq -r '.data.keys["1"].public_key // empty' "$TMP/key-B.json" > "$TMP/pub-B.pem" && grep -q 'BEGIN PUBLIC KEY' "$TMP/pub-B.pem" && ! cmp -s "$TMP/pub-A.pem" "$TMP/pub-B.pem" \
  && pass "L14 a/x's token of A logs in to B at jwt-peer-$A and reads B's own public key of a.x.sig" || fail "L14 a/x could not read B's public key through the peer login"
[ "$(code -H "X-Vault-Token: $PX" -X POST -d "$IN" "$TB/transit/sign/a.x.sig")" = 403 ] && [ "$(code -H "X-Vault-Token: $PX" "$TB/transit/keys/a.y.sig")" = 403 ] \
  && [ "$(code -H "X-Vault-Token: $PX" "$TB/transit/export/signing-key/a.x.sig")" = 403 ] && [ -n "$PY" ] && [ "$(code -H "X-Vault-Token: $PY" "$TB/transit/keys/a.x.sig")" = 403 ] \
  && pass "L14 the peer token signs nothing in B and reads only its own keys; a/y's peer token cannot read a/x's key" || fail "L14 a peer token reached past its own public keys in B"
PBX="$(peer_tok "$WBX")" || true
[ -n "$PBX" ] && [ "$(code -H "X-Vault-Token: $PBX" "$TB/transit/keys/a.x.sig")" = 403 ] \
  && pass "L14 b/x's peer token of another namespace logs in to B and is refused a/x's public key" || fail "L14 b/x's peer token got no login in B, or read a/x's public key"
OWN_B="$("${CURL[@]}" -H "X-Vault-Token: $WXB" "$TB/identity/oidc/token/openbao-peer-transit-keys" | jq -r '.data.token // empty')" || true
[ -n "$OWN_B" ] && [ "$(code -X POST -d "{\"role\":\"transit-keys\",\"jwt\":\"$OWN_B\"}" "$TB/auth/jwt-peer-$A/login")" = 400 ] \
  && [ "$(code -X POST -d "{\"role\":\"transit-keys\",\"jwt\":\"$SELF_JWT\"}" "$TB/auth/jwt-peer-$A/login")" = 400 ] \
  && pass "L14 B refuses at jwt-peer-$A a transit-keys token minted by B itself and A's token of another audience" || fail "L14 B accepted a token that is not A's transit-keys token"
"${CURL[@]}" -H "X-Vault-Token: $WXB" -X POST -d "$IN" "$TB/transit/sign/a.x.sig" | jq -r '.data.signature // empty' | sed 's/^[a-z]*:v[0-9]*://' | base64 -d > "$TMP/sig-B" 2>/dev/null || true
vfy() { openssl dgst -sha256 -verify "$1" -sigopt rsa_padding_mode:pss -sigopt rsa_pss_saltlen:auto -signature "$TMP/sig-B" "$TMP/rec" >/dev/null 2>&1; }
SET=0; for k in "$TMP/pub-A.pem" "$TMP/pub-B.pem"; do vfy "$k" && SET=1; done
[ -s "$TMP/sig-B" ] && [ "$SET" = 1 ] && ! vfy "$TMP/pub-A.pem" \
  && pass "L14 a signature a/x makes in B verifies against the set of public keys of A and B, not against A's key alone" || fail "L14 B's signature did not verify against the set alone"
export BAO_ADDR="http://127.0.0.1:$PA" BAO_TOKEN=root

# ══ L12 PRD-512: partner client certificates and the listed signing keys, on
# a third dev server C (before L11: it needs no Kubernetes API) ══
# Every role, policy and key below is written by the reconciler from the
# render; the test writes only the root issuer and the login stand-ins.
helm template openbao "$CHART" --namespace openbao --set pki.enabled=true --set pki.regionRole=primary \
  --set 'transitKeys[0]=a/x/sig' > "$TMP/render-12.yaml"
yq -o json 'select(.kind == "ConfigMap" and .metadata.name == "openbao-config-desired") | .data' "$TMP/render-12.yaml" > "$TMP/desired-12.json"
mkdir "$TMP/desired-12"
while read -r k; do jq -j --arg k "$k" '.[$k]' "$TMP/desired-12.json" > "$TMP/desired-12/$k"; done < <(jq -r 'keys[]' "$TMP/desired-12.json")
[ -s "$TMP/desired-12/manifest" ] || fail "L12 the render with PKI on has no desired state"
bao server -dev -dev-no-store-token -dev-root-token-id=root -dev-listen-address="127.0.0.1:$PP" > "$TMP/devC.log" 2>&1 & PIDS+=($!)
wait_up "$PP" "dev server C"
setup_server "$PP"
if run_reconciler "$PP" "$TMP/desired-12" && run_reconciler "$PP" "$TMP/desired-12"; then
  pass "L12 the reconciler converges on the render with PKI on and a listed key, and its next tick too"
else
  fail "L12 the reconciler did not converge on the render with PKI on"; tail -15 "$TMP/reconcile-$PP.log"
fi
[ "$(code "${RT[@]}" -X POST -d '{"common_name":"live-test root","key_type":"ec","ttl":"720h"}' "$BAO_ADDR/v1/pki/root/generate/internal")" = 200 ] \
  || fail "L12 could not make the root issuer on pki/"
# The stand-ins carry the policies of the rendered roles workload and eso-ns.
for r in workload eso-ns; do
  pols=""
  [ -f "$TMP/desired-12/auth.kubernetes.role.$r.json" ] && pols="$(sed -n 's/.*"policies":\[\([^]]*\)\].*/\1/p' "$TMP/desired-12/auth.kubernetes.role.$r.json")"
  [ -n "$pols" ] || fail "L12 the render has no role $r with policies; its stand-in carries none"
  "${CURL[@]}" "${RT[@]}" -X POST -o /dev/null -d "{\"role_type\":\"jwt\",\"user_claim\":\"sub\",\"bound_audiences\":[\"openbao-live\"],\"claim_mappings\":{\"/kubernetes.io/namespace\":\"service_account_namespace\",\"/kubernetes.io/sa\":\"service_account_name\"},\"token_policies\":[$pols],\"token_ttl\":\"15m\"}" \
    "$BAO_ADDR/v1/auth/login-jwt/role/sim-$r"
done
PCN=urn:openova:partner-client
req12() {  # $1 name, $2 subject ("" = empty), $3 subjectAltName ("" = none), $4 API fields (JSON) -> $TMP/sign-<name>.json
  local a=(-new -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -keyout "$TMP/partner-$1.key" -out "$TMP/partner-$1.csr" -subj "${2:-/}")
  [ -z "$3" ] || a+=(-addext "subjectAltName=$3")
  openssl req "${a[@]}" 2>/dev/null || fail "L12 could not make the sign request $1"
  jq -n --rawfile c "$TMP/partner-$1.csr" --argjson x "$4" '{csr: $c, ttl: "1h"} + $x' > "$TMP/sign-$1.json"
}
req12 own-ax "" "URI:$PCN:a:x" '{}'
req12 own-ay "" "URI:$PCN:a:y" '{}'
req12 own-bx "" "URI:$PCN:b:x" '{}'
req12 cn "/CN=partner-a.example" "" '{}'
req12 dns "" "URI:$PCN:a:x,DNS:partner-a.example" '{}'
req12 ip "" "URI:$PCN:a:x,IP:10.0.0.1" '{}'
req12 localhost "/CN=localhost" "URI:$PCN:a:x" '{}'
req12 nothost "/CN=not a hostname" "URI:$PCN:a:x" '{}'
req12 api-names "" "URI:$PCN:a:x" "{\"alt_names\":\"partner-a.example\",\"ip_sans\":\"10.0.0.1\",\"uri_sans\":\"$PCN:a:y\"}"
req12 api-cn "" "URI:$PCN:a:x" '{"common_name":"partner-a.example"}'
req12 nameless "" "" "{\"uri_sans\":\"$PCN:a:x\"}"
sign() {  # $1 token, $2 request name -> HTTP status; the response in $TMP/signed.json
  "${CURL[@]}" -H "X-Vault-Token: $1" -X POST --data-binary @"$TMP/sign-$2.json" -o "$TMP/signed.json" -w '%{http_code}' "$BAO_ADDR/v1/pki/sign/partner-client"
}
certnames() {  # the certificate in $TMP/signed.json -> its subject, EVERY subjectAltName and its extended key usage
  jq -r .data.certificate "$TMP/signed.json" > "$TMP/signed.crt"
  printf 'subject=[%s] names=[%s] usage=[%s]' \
    "$(openssl x509 -in "$TMP/signed.crt" -noout -subject -nameopt RFC2253 | sed 's/^subject=//')" \
    "$(openssl x509 -in "$TMP/signed.crt" -noout -ext subjectAltName 2>/dev/null | sed 1d | tr -d ' \n')" \
    "$(openssl x509 -in "$TMP/signed.crt" -noout -ext extendedKeyUsage 2>/dev/null | sed 1d | tr -d ' \n')"
}
only() { printf 'subject=[] names=[%s] usage=[TLSWebClientAuthentication]' "$1"; }   # $1 the one name
refused() {  # $1 token, $2 request name, $3 the store's reason -> 0 when refused for that reason
  [ -n "$1" ] && [ "$(sign "$1" "$2")" = 400 ] && has "$(cat "$TMP/signed.json")" "$3"
}
WA="$(login_as workload a x)"; WAY="$(login_as workload a y)"; WB="$(login_as workload b x)"; EA="$(login_as eso-ns a eso-reader)"
URIREF='URI Subject Alternative Names were provided via CSR which are not valid for this role'
# The certificate's names, compared whole: one name, the caller's own URI, an
# empty subject, client authentication only (a second name of any kind fails).
for c in WA:own-ax:a:x WAY:own-ay:a:y WB:own-bx:b:x; do
  IFS=: read -r tv rq ns sa <<< "$c"
  N=""; [ -n "${!tv}" ] && [ "$(sign "${!tv}" "$rq")" = 200 ] && N="$(certnames)"
  [ "$N" = "$(only "URI:$PCN:$ns:$sa")" ] \
    && pass "L12 workload of $ns/$sa signs its own name: the certificate holds exactly URI:$PCN:$ns:$sa, an empty subject, client authentication only" \
    || fail "L12 workload of $ns/$sa: its own name not signed, or the certificate holds more: ${N:-$(cut -c1-300 "$TMP/signed.json" 2>/dev/null)}"
done
# Mutant caught: the service-account part dropped from the role's URI template.
refused "$WAY" own-ax "$URIREF" && pass "L12 workload of a/y is refused a/x's name (another service account of the same namespace)" \
  || fail "L12 workload of a/y got a/x's name signed, or was refused for another reason: $(cut -c1-300 "$TMP/signed.json" 2>/dev/null)"
refused "$WB" own-ax "$URIREF" && pass "L12 workload of b/x is refused a/x's name (another namespace)" \
  || fail "L12 workload of b/x got a/x's name signed, or was refused for another reason: $(cut -c1-300 "$TMP/signed.json" 2>/dev/null)"
# Mutant caught: allow_any_name true again (the DNS request also names the caller's own URI).
refused "$WA" cn 'common name partner-a.example not allowed by this role' && pass "L12 a request with only a common name is refused" \
  || fail "L12 a request with only a common name was signed, or refused for another reason: $(cut -c1-300 "$TMP/signed.json" 2>/dev/null)"
refused "$WA" dns 'subject alternate name partner-a.example not allowed by this role' && pass "L12 a request with the own URI and a DNS name is refused" \
  || fail "L12 a request with a DNS name was signed, or refused for another reason: $(cut -c1-300 "$TMP/signed.json" 2>/dev/null)"
refused "$WA" api-cn 'common name partner-a.example not allowed by this role' && pass "L12 a common name given in the API next to the request is refused" \
  || fail "L12 a common name given in the API was signed, or refused for another reason: $(cut -c1-300 "$TMP/signed.json" 2>/dev/null)"
# Mutant caught: IP names allowed.
refused "$WA" ip 'IP Subject Alternative Names are not allowed in this role' && pass "L12 a request with the own URI and an IP address is refused" \
  || fail "L12 a request with an IP address was signed, or refused for another reason: $(cut -c1-300 "$TMP/signed.json" 2>/dev/null)"
# Mutants caught: allow_localhost true; cn_validations disabled (a common name
# that is no host name passes the name checks then).
refused "$WA" localhost 'common name localhost not allowed by this role' && pass "L12 a request with the common name localhost is refused" \
  || fail "L12 a request with the common name localhost was signed, or refused for another reason: $(cut -c1-300 "$TMP/signed.json" 2>/dev/null)"
refused "$WA" nothost 'common name not a hostname not allowed by this role' && pass "L12 a request with a common name that is no host name is refused" \
  || fail "L12 a request with a common name that is no host name was signed: $(cut -c1-300 "$TMP/signed.json" 2>/dev/null)"
# Names given in the API next to a request are ignored by the store (the
# request's own names are used): the certificate still holds the one URI name.
N=""; [ -n "$WA" ] && [ "$(sign "$WA" api-names)" = 200 ] && N="$(certnames)"
[ "$N" = "$(only "URI:$PCN:a:x")" ] && pass "L12 DNS, IP and URI names given in the API are ignored: the certificate holds exactly URI:$PCN:a:x" \
  || fail "L12 names given in the API reached the certificate: ${N:-$(cut -c1-300 "$TMP/signed.json" 2>/dev/null)}"
# What the store (OpenBao 2.7.2) does with a request that has NO name: it signs
# it, and the certificate carries no name at all (no subject, no
# subjectAltName; the API uri_sans is ignored), so it names no namespace and
# no service account and a partner that checks the URI name refuses it.
N=""; [ -n "$WA" ] && [ "$(sign "$WA" nameless)" = 200 ] && N="$(certnames)"
[ "$N" = "$(only "")" ] && pass "L12 a request with no name yields a certificate with no name at all (no subject, no subjectAltName)" \
  || fail "L12 a request with no name: ${N:-$(cut -c1-300 "$TMP/signed.json" 2>/dev/null)}"
[ -n "$EA" ] && [ "$(sign "$EA" own-ax)" = 403 ] && pass "L12 eso-ns of namespace a is refused pki/sign/partner-client" \
  || fail "L12 eso-ns of a reached pki/sign/partner-client"
WAH=(-H "X-Vault-Token: $WA")
[ -n "$WA" ] && [ "$(code "${WAH[@]}" -X POST -d '{"client_flag":true,"allow_any_name":true}' "$BAO_ADDR/v1/pki/roles/a-own")" = 403 ] \
  && [ "$(code "${WAH[@]}" -X POST -d '{"allowed_uri_sans":["*"]}' "$BAO_ADDR/v1/pki/roles/partner-client")" = 403 ] \
  && [ "$(code "${WAH[@]}" -X POST -d '{"type":"rsa-3072"}' "$BAO_ADDR/v1/transit/keys/a.x.other")" = 403 ] \
  && pass "L12 workload creates no PKI role and no transit key and cannot rewrite partner-client" || fail "L12 workload created a role or a key"
TK="$("${CURL[@]}" "${RT[@]}" "$BAO_ADDR/v1/transit/keys/a.x.sig")"
has "$TK" '"type":"rsa-3072"' && has "$TK" '"exportable":false' \
  && pass "L12 the listed key transit/keys/a.x.sig exists: rsa-3072, not exportable" || fail "L12 listed key $TK"
export BAO_ADDR="http://127.0.0.1:$PA" BAO_TOKEN=root

# ══ L11 SEC-259: an Organization's namespaces, by their label, on a REAL
# Kubernetes API (etcd and kube-apiserver of envtest; no cluster, no node) ══
# Pinned here, as the bao image is in the workflow: the minor the platform
# plans (the kind node of test-bp-openbao-fresh-prov is v1.33.1).
ENVTEST_K8S=1.33.0
mkdir -p "$TMP/kube"
timeout 300 curl -fsSL --retry 6 --retry-delay 5 --retry-all-errors --connect-timeout 15 -o "$TMP/envtest.tgz" \
  "https://github.com/kubernetes-sigs/controller-tools/releases/download/envtest-v${ENVTEST_K8S}/envtest-v${ENVTEST_K8S}-linux-amd64.tar.gz" \
  || die "L11 could not download the envtest binaries of Kubernetes $ENVTEST_K8S"
tar -xzf "$TMP/envtest.tgz" -C "$TMP/kube"
EB="$TMP/kube/controller-tools/envtest"
"$EB/etcd" --data-dir "$TMP/kube/etcd" --listen-client-urls "http://127.0.0.1:$PE" --advertise-client-urls "http://127.0.0.1:$PE" \
  --listen-peer-urls "http://127.0.0.1:$((PE+1))" --initial-advertise-peer-urls "http://127.0.0.1:$((PE+1))" \
  --initial-cluster "default=http://127.0.0.1:$((PE+1))" > "$TMP/etcd.log" 2>&1 & PIDS+=($!)
openssl genrsa -out "$TMP/kube/sa.key" 2048 2>/dev/null
openssl rsa -in "$TMP/kube/sa.key" -pubout -out "$TMP/kube/sa.pub" 2>/dev/null
ADMIN_TOKEN="$(openssl rand -hex 16)"
echo "$ADMIN_TOKEN,admin,admin,system:masters" > "$TMP/kube/tokens.csv"
"$EB/kube-apiserver" --etcd-servers "http://127.0.0.1:$PE" --cert-dir "$TMP/kube/certs" --secure-port "$PK" \
  --bind-address 127.0.0.1 --advertise-address 127.0.0.1 --service-cluster-ip-range 10.0.0.0/24 \
  --authorization-mode RBAC --token-auth-file "$TMP/kube/tokens.csv" \
  --service-account-issuer https://kubernetes.default.svc.cluster.local \
  --service-account-key-file "$TMP/kube/sa.pub" --service-account-signing-key-file "$TMP/kube/sa.key" \
  --disable-admission-plugins ServiceAccount > "$TMP/apiserver.log" 2>&1 & PIDS+=($!)
KCA="$TMP/kube/certs/apiserver.crt"
K=("$EB/kubectl" --kubeconfig /dev/null --server "https://127.0.0.1:$PK" --token "$ADMIN_TOKEN" --certificate-authority "$KCA")
for _ in $(seq 90); do "${K[@]}" get --raw /readyz >/dev/null 2>&1 && break; sleep 1; done
"${K[@]}" get --raw /readyz >/dev/null 2>&1 || die "L11 kube-apiserver on :$PK did not become ready"
KC=system:serviceaccount:flux-system:kustomize-controller   # the one writer of the label (labelWriters)
HC=system:serviceaccount:flux-system:helm-controller        # Flux too, and no writer of the label
INTRUDER=system:serviceaccount:orga:intruder               # may write Namespaces (RBAC), not the label
"${K[@]}" create clusterrolebinding flux-kustomize-controller --clusterrole cluster-admin --serviceaccount flux-system:kustomize-controller >/dev/null
"${K[@]}" create clusterrole namespace-writer --verb create,update,patch,get --resource namespaces,namespaces/status,namespaces/finalize >/dev/null
"${K[@]}" create clusterrolebinding flux-helm-controller --clusterrole cluster-admin --serviceaccount flux-system:helm-controller >/dev/null
"${K[@]}" create clusterrolebinding namespace-writer --clusterrole namespace-writer --serviceaccount orga:intruder >/dev/null
# The chart's own objects, as it renders them: the store's namespace read and the label's writer lock.
helm template openbao "$CHART" --namespace openbao --show-only templates/auth-delegator-rbac.yaml > "$TMP/rbac.yaml"
helm template openbao "$CHART" --namespace openbao --show-only templates/organization-label-writers.yaml > "$TMP/vap.yaml"
"${K[@]}" apply -f "$TMP/rbac.yaml" >/dev/null && "${K[@]}" apply -f "$TMP/vap.yaml" >/dev/null || die "L11 the chart's RBAC or admission policy was not accepted"
# In force once a request of the intruder is refused (the policy plugin syncs
# within seconds); a probe namespace that got through meanwhile is never used.
# An expression that does not compile refuses every request (failurePolicy
# Fail), which the admitted writes below would show.
for i in $(seq 30); do
  "${K[@]}" --as "$INTRUDER" create namespace "probe-$i" >/dev/null 2>&1 || break
  "${K[@]}" --as "$INTRUDER" label namespace "probe-$i" openova.io/tier=org >/dev/null 2>&1 || break
  sleep 1
done
for n in openbao flux-system orga orgb orgc plain; do "${K[@]}" --as "$KC" create namespace "$n" >/dev/null; done
lbl() { "${K[@]}" --as "$1" label namespace "$2" "$3" --overwrite >/dev/null 2>"$TMP/label.err"; }   # $1 user $2 ns $3 k=v
lbl "$KC" orga openova.io/tier=org && lbl "$KC" orgb openova.io/tier=org && lbl "$KC" orgc openova.io/tier=corporate \
  && pass "L11 kustomize-controller sets openova.io/tier on orga, orgb (org) and orgc (corporate)" || fail "L11 kustomize-controller was refused the label: $(cat "$TMP/label.err")"
for n in openbao/openbao openbao/openbao-config openbao/openbao-sso-configure orga/bp-stalwart-tenant-secrets-birth orga/blog-a-secrets-birth orga/secrets-birthday orga/eso-reader orgb/secrets-birth orgc/bp-stalwart-tenant-secrets-birth plain/bp-stalwart-tenant-secrets-birth; do
  "${K[@]}" -n "${n%/*}" create serviceaccount "${n#*/}" >/dev/null
done

# (c) only the platform sets the labels: the tier, and the Organization's kind,
# by which bp-sso-bridge admits a namespace to the platform's realm.
lbl "$KC" orgc openova.io/organization-kind=customer \
  && pass "L11 kustomize-controller sets openova.io/organization-kind on orgc (customer)" || fail "L11 kustomize-controller was refused the kind label: $(cat "$TMP/label.err")"
refused() { grep -q "label $1 of a Namespace marks an Organization" "$TMP/label.err"; }
nsjson() { jq -n --arg n "$1" --arg k "$2" --arg v "$3" '{apiVersion: "v1", kind: "Namespace", metadata: {name: $n, labels: {($k): $v}}, spec: {finalizers: ["kubernetes"]}}' > "$TMP/ns.json"; }   # $1 ns $2 key $3 value
deny() {  # $1 key  $2 the request in words  $3... the kubectl arguments
  local key="$1" what="$2"; shift 2
  if ! "${K[@]}" "$@" >/dev/null 2>"$TMP/label.err" && refused "$key"; then pass "L11 $what is refused $key"
  else fail "L11 $what set $key, or was refused for another reason: $(cat "$TMP/label.err")"; fi
}
locked() {  # $1 key  $2 the value the intruder wants  $3 the value orgc has
  local at="{.metadata.labels.${1//./\\.}}"
  if ! lbl "$INTRUDER" plain "$1=$2" && refused "$1" \
    && ! lbl "$INTRUDER" orgc "$1=$2" && refused "$1" \
    && ! "${K[@]}" --as "$INTRUDER" patch namespace plain --subresource=status --type=merge -p "{\"metadata\":{\"labels\":{\"$1\":\"$2\"}}}" >/dev/null 2>"$TMP/label.err" \
    && refused "$1" \
    && ! printf 'apiVersion: v1\nkind: Namespace\nmetadata:\n  name: evil\n  labels:\n    %s: %s\n' "$1" "$2" | "${K[@]}" --as "$INTRUDER" create -f - >/dev/null 2>"$TMP/label.err" \
    && refused "$1"; then
    pass "L11 an identity that may write Namespaces is refused $1: adding it, changing its value, creating a namespace with it, adding it through the status subresource"
  else
    fail "L11 the intruder set $1, or was refused for another reason: $(cat "$TMP/label.err")"
  fi
  nsjson plain "$1" "$2"
  deny "$1" "an update through the finalize subresource" --as "$INTRUDER" replace --raw /api/v1/namespaces/plain/finalize -f "$TMP/ns.json"
  deny "$1" "a server-side apply under the field manager name kustomize-controller by another identity" --as "$INTRUDER" apply --server-side --field-manager kustomize-controller -f "$TMP/ns.json"
  nsjson released "$1" "$2"
  deny "$1" "helm-controller creating a Namespace" --as "$HC" create -f "$TMP/ns.json"
  [ "$("${K[@]}" get namespace plain -o jsonpath="$at")" = "" ] && [ "$("${K[@]}" get namespace orgc -o jsonpath="$at")" = "$3" ] \
    || fail "L11 a refused request changed $1"
  # A removal is not judged: it takes a grant away. Only the platform puts the label back.
  if "${K[@]}" --as "$INTRUDER" label namespace orgc "$1-" >/dev/null 2>"$TMP/label.err" && [ "$("${K[@]}" get namespace orgc -o jsonpath="$at")" = "" ]; then
    pass "L11 an identity that may write Namespaces can remove $1"
  else
    fail "L11 the removal of $1 was refused or changed nothing: $(cat "$TMP/label.err")"
  fi
  deny "$1" "the same identity putting the removed label back" --as "$INTRUDER" label namespace orgc "$1=$3"
  lbl "$KC" orgc "$1=$3" && [ "$("${K[@]}" get namespace orgc -o jsonpath="$at")" = "$3" ] \
    && pass "L11 kustomize-controller puts $1 back" || fail "L11 kustomize-controller could not put $1 back: $(cat "$TMP/label.err")"
}
locked openova.io/tier org corporate
locked openova.io/organization-kind internal customer
lbl "$INTRUDER" orga team=blue && "${K[@]}" --as "$INTRUDER" create namespace free >/dev/null 2>&1 \
  && pass "L11 the same identity may set another label on orga and create a namespace without the label (the refusal is the policy's)" || fail "L11 the intruder could not write a Namespace at all: $(cat "$TMP/label.err")"

# (b) the roles of the store, by the label, against this Kubernetes API.
REVIEWER="$("${K[@]}" -n openbao create token openbao)"
# The audiences as the chart renders them, on both sides of the login: the token
# that a Deployment's Pod finds at the path its script reads, and the role that
# the self-initialisation writes. A chart whose two sides differ fails here.
pod_audience() {  # $1 Deployment -> the audience of its token at the service account path
  D="$1" yq 'select(.kind == "Deployment" and .metadata.name == strenv(D)) | .spec.template.spec
    | (.containers[0].volumeMounts[] | select(.mountPath == "/var/run/secrets/kubernetes.io/serviceaccount") | .name) as $v
    | .volumes[] | select(.name == $v) | .projected.sources[].serviceAccountToken | select(.path == "token") | .audience' "$TMP/render-single.yaml"
}
CONFIG_AUD="$(pod_audience openbao-config)"; SSO_AUD="$(pod_audience openbao-sso-configure)"
ROLE_AUD="$(yq 'select(.kind == "ConfigMap" and .metadata.name == "openbao-seal-config") | .data["initialize.hcl"]' "$TMP/render-single.yaml" \
  | sed -n '/request "role-config-admin"/,/}/s/^ *audience *= *"\([^"]*\)".*/\1/p')"
[ -n "$CONFIG_AUD" ] && [ -n "$SSO_AUD" ] && [ "$ROLE_AUD" = "$CONFIG_AUD" ] \
  && pass "L11 the chart mounts tokens of audience $CONFIG_AUD (openbao-config) and $SSO_AUD (openbao-sso-configure), and role openbao-config-admin asks for $ROLE_AUD" \
  || fail "L11 the chart's audiences: openbao-config mounts '$CONFIG_AUD', openbao-sso-configure mounts '$SSO_AUD', role openbao-config-admin asks for '$ROLE_AUD'"
for port in "$PA" "$PB"; do
  BAO_ADDR="http://127.0.0.1:$port" BAO_TOKEN=root timeout 20 bao write auth/kubernetes/config kubernetes_host="https://127.0.0.1:$PK" \
    kubernetes_ca_cert=@"$KCA" token_reviewer_jwt="$REVIEWER" disable_local_ca_jwt=true >/dev/null
  # The self-initialisation's role of the reconciler (templates/seal-config.yaml), now on this mount.
  BAO_ADDR="http://127.0.0.1:$port" BAO_TOKEN=root timeout 20 bao write auth/kubernetes/role/openbao-config-admin \
    bound_service_account_names=openbao-config bound_service_account_namespaces=openbao token_policies=openbao-config-admin audience="$ROLE_AUD" token_ttl=15m token_max_ttl=1h >/dev/null
done
run_reconciler_k8s() {  # $1 port $2 desired dir: one tick, logged in through auth/kubernetes
  local rc=0
  "${K[@]}" -n openbao create token openbao-config --audience "$CONFIG_AUD" > "$TMP/sa-config-k8s.jwt"
  BAO_ADDR="http://127.0.0.1:$1" BAO_K8S_AUTH_PATH=kubernetes BAO_ROLE=openbao-config-admin \
    INTERVAL_SECONDS=0 MAX_TICKS=1 CONFIG_DIR="$2" SA_TOKEN_FILE="$TMP/sa-config-k8s.jwt" BAO_CACERT="$TMP/listener-ca.crt" \
    HEARTBEAT_FILE="$TMP/hb" timeout 120 sh "$TMP/reconcile.sh" >> "$TMP/reconcile-k8s-$1.log" 2>&1 || rc=$?
  return "$rc"
}
if run_reconciler_k8s "$PB" "$TMP/desired-B" && run_reconciler_k8s "$PA" "$TMP/desired-A"; then
  pass "L11 both reconcilers converge logged in through Kubernetes auth (policies carry that mount's accessor)"
else
  fail "L11 the reconciler did not converge through Kubernetes auth"; tail -n 15 "$TMP"/reconcile-k8s-*.log
fi
kube_login() {  # $1 port $2 role $3 namespace $4 service account [$5 audience] -> client token, or the error text
  local aud=() jwt
  [ -n "${5:-}" ] && aud=(--audience "$5")
  jwt="$("${K[@]}" -n "$3" create token "$4" "${aud[@]}")"
  "${CURL[@]}" -X POST -d "{\"role\":\"$2\",\"jwt\":\"$jwt\"}" "http://127.0.0.1:$1/v1/auth/kubernetes/login" > "$TMP/login.json"
  sed -n 's/.*"client_token":"\([^"]*\)".*/\1/p' "$TMP/login.json"
}
# The two accounts of the chart that configure the store: admitted with the
# audience their Pods mount, refused with the cluster's own, in both regions.
a11=""
for port in "$PA" "$PB"; do
  for r in "openbao-config-admin openbao-config $CONFIG_AUD" "sso-configure openbao-sso-configure $SSO_AUD"; do
    read -r role sa aud <<<"$r"
    [ -n "$(kube_login "$port" "$role" openbao "$sa" "$aud")" ] || a11="$a11 $role with audience $aud: $(cat "$TMP/login.json")"
    [ -z "$(kube_login "$port" "$role" openbao "$sa")" ] && has "$(cat "$TMP/login.json")" 'audience' || a11="$a11 $role without the audience: $(jq -c '.errors // "logged in"' "$TMP/login.json")"
  done
done
[ -z "$a11" ] && pass "L11 at A and B openbao-config-admin and sso-configure admit their account's token of the mounted audience and refuse the same account's token without it: $(jq -c .errors "$TMP/login.json")" \
  || fail "L11 the audience of the store's own roles:$a11"
APPS=secret/data/openova/apps
export BAO_ADDR="http://127.0.0.1:$PB"
SA_="$(kube_login "$PB" org-birth-org orga bp-stalwart-tenant-secrets-birth openbao)"; SAH=(-H "X-Vault-Token: $SA_")
SB_="$(kube_login "$PB" org-birth-org orgb secrets-birth openbao)"; SBH=(-H "X-Vault-Token: $SB_")
[ -n "$SA_" ] && [ -n "$SB_" ] && pass "L11 the seed Jobs of orga (account bp-stalwart-tenant-secrets-birth, secrets-lib's per-release name) and orgb (account secrets-birth, the name of a release before it) log in as org-birth-org" || fail "L11 a labelled namespace was refused at org-birth-org: $(cat "$TMP/login.json")"
# Two releases in one namespace: a second release's account blog-a-secrets-birth
# logs in too, at org-birth-org and at secrets-birth (any namespace); a name
# outside the bound globs (secrets-birthday, eso-reader) is refused by name.
n11=""
[ -n "$(kube_login "$PB" org-birth-org orga blog-a-secrets-birth openbao)" ] || n11="$n11 org-birth-org/blog-a($(cat "$TMP/login.json"))"
[ -n "$(kube_login "$PB" secrets-birth orga blog-a-secrets-birth openbao)" ] || n11="$n11 secrets-birth/blog-a($(cat "$TMP/login.json"))"
for r in org-birth-org secrets-birth; do
  for a in secrets-birthday eso-reader; do
    [ -z "$(kube_login "$PB" "$r" orga "$a" openbao)" ] && has "$(cat "$TMP/login.json")" 'service account name not authorized' || n11="$n11 $r/$a($(cat "$TMP/login.json"))"
  done
done
[ -z "$n11" ] && pass "L11 a second release of orga (account blog-a-secrets-birth) logs in as org-birth-org and secrets-birth; accounts secrets-birthday and eso-reader are refused both by name (service account name not authorized)" \
  || fail "L11 the birth roles' service account names:$n11"
[ "$(code "${SAH[@]}" -X POST -d '{"data":{"password":"a1"}}' "$BAO_ADDR/v1/$APPS/orga/db-password")" = 200 ] \
  && [ "$(code "${SAH[@]}" -X POST -d '{"data":{"v":"a1"}}' "$BAO_ADDR/v1/mounted/data/orga/shared/db/e1")" = 200 ] \
  && [ "$(code "${SBH[@]}" -X POST -d '{"data":{"password":"b1"}}' "$BAO_ADDR/v1/$APPS/orgb/db-password")" = 200 ] \
  && pass "L11 each seed Job creates its own value below the apps prefix (and orga below mounted/)" || fail "L11 a seed Job could not create its own value"
[ "$(code "${SAH[@]}" -X POST -d '{"data":{"password":"x"}}' "$BAO_ADDR/v1/$APPS/orgb/other")" = 403 ] \
  && [ "$(code "${SAH[@]}" -X POST -d '{"data":{"v":"x"}}' "$BAO_ADDR/v1/mounted/data/orgb/shared/db/e1")" = 403 ] \
  && [ "$(code "${SAH[@]}" -X POST -d '{"data":{"password":"a2"}}' "$BAO_ADDR/v1/$APPS/orga/db-password")" = 403 ] \
  && [ "$(code "${SAH[@]}" "$BAO_ADDR/v1/$APPS/orga/db-password")" = 403 ] \
  && pass "L11 orga's token is refused orgb's paths, a second write and a read of its own value (create only)" || fail "L11 orga's token reached too far"
RA="$(kube_login "$PB" eso-ns orga eso-reader)"; RAH=(-H "X-Vault-Token: $RA")
[ -n "$RA" ] && has "$("${CURL[@]}" "${RAH[@]}" "$BAO_ADDR/v1/$APPS/orga/db-password")" '"data":{"password":"a1"}' \
  && [ "$(code "${RAH[@]}" "$BAO_ADDR/v1/$APPS/orgb/db-password")" = 403 ] \
  && pass "L11 orga's reader (eso-ns) reads the value its seed Job wrote, and not orgb's" || fail "L11 orga's reader could not read its own value, or read orgb's"
SC_="$(kube_login "$PB" org-birth-org orgc bp-stalwart-tenant-secrets-birth openbao)"
has "$(cat "$TMP/login.json")" 'namespace not authorized' && [ -z "$SC_" ] && [ -n "$(kube_login "$PB" org-birth-corporate orgc bp-stalwart-tenant-secrets-birth openbao)" ] \
  && pass "L11 orgc (label corporate) is refused org-birth-org and logs in as org-birth-corporate" || fail "L11 the tier roles do not follow the label's value"
SP_="$(kube_login "$PB" org-birth-org plain bp-stalwart-tenant-secrets-birth openbao)"
has "$(cat "$TMP/login.json")" 'namespace not authorized' && [ -z "$SP_" ] \
  && pass "L11 a namespace without the label is refused at login" || fail "L11 the unlabelled namespace logged in: $(cat "$TMP/login.json")"
lbl "$KC" plain openova.io/tier=org || fail "L11 kustomize-controller could not label plain"
[ -n "$(kube_login "$PB" org-birth-org plain bp-stalwart-tenant-secrets-birth openbao)" ] \
  && pass "L11 once the platform labels it, the same namespace logs in (the store reads the label at login)" || fail "L11 plain was refused after the platform labelled it: $(cat "$TMP/login.json")"
can_read_ns() {  # $1 yes|no: wait (at most 10s) until the authorizer answers that for the store's account
  for _ in $(seq 20); do
    [ "$("${K[@]}" auth can-i get namespaces --as system:serviceaccount:openbao:openbao 2>/dev/null || true)" = "$1" ] && return 0; sleep 0.5
  done; return 1
}
"${K[@]}" delete clusterrolebinding openbao-openbao-namespace-reader >/dev/null
can_read_ns no || fail "L11 the store's account can still read namespaces without the chart's binding"
[ -z "$(kube_login "$PB" org-birth-org orga bp-stalwart-tenant-secrets-birth openbao)" ] && has "$(cat "$TMP/login.json")" 'namespace not authorized' \
  && pass "L11 without the chart's namespace read the labelled namespace is refused (the binding is needed)" || fail "L11 login without the namespace read: $(cat "$TMP/login.json")"
"${K[@]}" apply -f "$TMP/rbac.yaml" >/dev/null
can_read_ns yes || fail "L11 the chart's binding, applied again, does not let the store read namespaces"

# With a peer: orga's seed Job of region B writes into A, below orga only.
PJ="$(BAO_TOKEN="$SA_" timeout 20 bao read -field=token identity/oidc/token/openbao-peer-org-birth 2>/dev/null || true)"
b64url() { local s; s="$(printf '%s' "$1" | tr '_-' '/+')"; case $(( ${#s} % 4 )) in 2) s="$s==" ;; 3) s="$s=" ;; esac; printf '%s' "$s" | base64 -d 2>/dev/null; }
PC="$(b64url "$(printf '%s' "$PJ" | cut -d. -f2)")"
has "$PC" '"openova_namespace":"orga"' && has "$PC" "\"openova_region\":\"$B\"" && has "$PC" '"aud":"openbao-peer-org-birth"' \
  && pass "L11 orga's seed Job mints at B a token that names orga and region B" || fail "L11 the org-birth token of orga: '$PC'"
export BAO_ADDR="http://127.0.0.1:$PA"
"${CURL[@]}" -X POST -d "{\"role\":\"org-birth\",\"jwt\":\"$PJ\"}" "$BAO_ADDR/v1/auth/jwt-peer-$B/login" > "$TMP/login.json"
PT="$(sed -n 's/.*"client_token":"\([^"]*\)".*/\1/p' "$TMP/login.json")"; PTH=(-H "X-Vault-Token: $PT")
[ -n "$PT" ] && [ "$(code "${PTH[@]}" -X POST -d '{"data":{"password":"a1"}}' "$BAO_ADDR/v1/$APPS/orga/db-password")" = 200 ] \
  && [ "$(code "${PTH[@]}" -X POST -d '{"data":{"v":"a1"}}' "$BAO_ADDR/v1/mounted/data/orga/shared/db/e1")" = 200 ] \
  && pass "L11 at A, as role org-birth of jwt-peer-$B, the token creates orga's value in the apps prefix and below mounted/" || fail "L11 the peer token could not write orga's value at A: $(cat "$TMP/login.json")"
[ "$(code "${PTH[@]}" -X POST -d '{"data":{"password":"x"}}' "$BAO_ADDR/v1/$APPS/orgb/db-password")" = 403 ] \
  && [ "$(code "${PTH[@]}" -X POST -d '{"data":{"v":"x"}}' "$BAO_ADDR/v1/mounted/data/orgb/shared/db/e1")" = 403 ] \
  && [ "$(code "${PTH[@]}" -X POST -d '{"data":{"password":"a2"}}' "$BAO_ADDR/v1/$APPS/orga/db-password")" = 403 ] \
  && [ "$(code "${PTH[@]}" "$BAO_ADDR/v1/$APPS/orga/db-password")" = 403 ] && [ "$(code "${PTH[@]}" "$BAO_ADDR/v1/secret/data/x")" = 403 ] \
  && pass "L11 at A the peer token is refused orgb's paths, a second write, a read and any other path" || fail "L11 the peer token reached too far at A"
RAA="$(kube_login "$PA" eso-ns orga eso-reader)"
[ -n "$RAA" ] && has "$("${CURL[@]}" -H "X-Vault-Token: $RAA" "$BAO_ADDR/v1/$APPS/orga/db-password")" '"data":{"password":"a1"}' \
  && pass "L11 at A orga's reader reads the value the seed Job of B wrote" || fail "L11 orga's reader at A could not read the value written from B"
SAA="$(kube_login "$PA" org-birth-org orga bp-stalwart-tenant-secrets-birth openbao)"
SELF_PJ="$(BAO_TOKEN="$SAA" timeout 20 bao read -field=token identity/oidc/token/openbao-peer-org-birth 2>/dev/null || true)"
[ -n "$SELF_PJ" ] && [ "$(code -X POST -d "{\"role\":\"org-birth\",\"jwt\":\"$SELF_PJ\"}" "$BAO_ADDR/v1/auth/jwt-peer-$B/login")" = 400 ] \
  && pass "L11 a token that A minted itself is refused at jwt-peer-$B" || fail "L11 A's own org-birth token was accepted as B's"

if [ "$FAIL" -ne 0 ]; then echo "FAIL: bp-openbao live config / peer trust"; exit 1; fi
echo "PASS: bp-openbao against real OpenBao $("$BAO_BIN" version | awk '{print $2}') — reconciler converges + no-op round 2, config-admin scoped, peer trust A<-B and no third region, mounts, generic roles, the state key, the producer identities, the hand-over identity, the Organization namespaces by label on Kubernetes $ENVTEST_K8S, and the partner client certificate by namespace and service account with no other name, and the listed signing key, signed with by its own service account only, its public keys read in every region"
