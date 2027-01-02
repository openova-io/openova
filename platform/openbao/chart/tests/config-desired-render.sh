#!/usr/bin/env bash
# bp-openbao — declarative OpenBao configuration render gate (1.2.72, ADR-0015,
# Refs #7067).
#
# Every ACL policy and auth role is desired state (ConfigMap
# openbao-config-desired) applied by the openbao-config reconciler. The store
# writes only the reconciler's own grant itself, once, on its first start
# (initialize.hcl of ConfigMap openbao-seal-config, SEC-162). This test
# asserts:
#
#   C1  MIGRATION COMPLETE: every policy and role the 1.2.71 auth-bootstrap
#       wrote (LEGACY below, per render flag) is in the desired state, with
#       the same bound ServiceAccount / namespace / policies and the same
#       policy paths + capabilities; policy external-secrets-read is compared
#       as its exact text in shell, yq and jq, before C8;
#   C2  the self-initialisation writes NO policy and NO role except
#       openbao-config-admin;
#   C3  config-admin SCOPE: configuration surfaces only — no secret data (kv
#       mount), no sys/raw, sys/seal, sys/unseal, sys/generate-root,
#       sys/rekey, sys/storage, auth/token (but token roles), sys/leases, no
#       transit path but key configuration, no bare `*`, no delete,
#       sys/mounts read-only, sys/mounts/secret, mounted and transit create +
#       update (SEC-190), ssh (SEC-310) and no other sys/mounts/ path, of ssh/
#       only the roles; it can rewrite its own policy, not its own role;
#   C4  no Job renders but the bootstrap Job of the SSH authority (SEC-310)
#       and the writer of the listener CA (SEC-330, a CronJob that reads the
#       public ca.crt only) and the function test, a helm test hook, and
#       the self-initialisation block is rendered;
#   C5  policies are written before any role (ordering, #5829);
#   C6  the reconciler logs in on the mount the role is bound on;
#   C7  the first op writes sys/policies/acl/openbao-config-admin with the
#       policy text the self-initialisation writes; the second is
#       `secrets-mount sys/mounts/secret` with a kv version 2 payload;
#   C8  SEC-192 (shell, yq and jq): the default renders exactly nine producer
#       identities: catalyst-api, whose policy has create + update on its seven
#       patterns and read + delete on their metadata and no read of a value,
#       and whose role binds the catalyst-api service account with audience
#       openbao, sso-bridge (SEC-344), the same on +/shared/sso-oidc/e1 for
#       the bp-sso-bridge reconciler, binding (SVC-270), the same on
#       +/shared/binding-* and +/backup/binding-* (SEC-631, the bucket of a
#       database's backup) for the Jobs of bp-object-bucket (object-bucket of
#       seaweedfs), and organization-controller (CTL-126), the same on the
#       robot tokens catalyst-system/sa/catalyst-api-cutover-driver/
#       gitea-robot-*, the realm registrars sso-bridge/sa/sso-bridge-reconciler/
#       realm-registrar-* (ADR-0069), and with gitClients.enabled (SVC-638,
#       default off) a product's Git client +/sa/+/git-client-* and the place
#       of a person's grant +/sa/+/git-grant-* (ACC-640), for
#       catalyst-organization-controller of
#       catalyst-system, model-upstream-key (AIP-321), the same on
#       model-gateway/sa/model-meter/upstream-key/e1 alone, for the Job
#       model-meter-upstream-key of bp-model-gateway, never for the meter
#       itself, and provider-opentofu (CLD-221), the same on
#       the same two patterns for the engine pod of every Workspace
#       (provider-opentofu of crossplane-system), release-sync-login
#       (SOV-520), the same on flux-system/sa/release-sync/registry-login/e1
#       alone, for the Job release-sync-login of bp-harbor,
#       notification-mail-login (ADR-0044), the same on
#       notification/sa/notification/mail-login/e1 alone, and
#       agent-snapshot-key (SEC-660), the same on catalyst-system/sa/
#       catalyst-organization-controller/agent-snapshots/e1 alone, for the
#       Job agent-snapshot-key of bp-kagent; the simulation
#       back end's own policy and
#       role axon-credential;
#       an entry of `producers` renders its own pair and replaces the default,
#       an empty list renders none; the render refuses a pattern outside the
#       path grammar, a bad or repeated name, an entry without paths or
#       without a service account, each with its own message.
#   C9  SEC-196 (shell, yq and jq): policy sovereign-ops has exactly create,
#       update and read below catalyst/tofu/ and catalyst/cloud/ of the kv
#       mount and (SEC-197) below openova/apps/catalyst-infra/sovereign-base-
#       secret-inputs/, reaching no neighbouring name, metadata or namespace
#       of that path, (SEC-229, C13) at each reader path of handoverReaders,
#       read of the hand-over archive and read + delete of its
#       metadata, delete of the metadata of the four entries of an ended cloud
#       key (ADR-0060) and of no other name beside them; role sovereign-ops binds service account sovereign-ops in
#       the namespace of the FIRST stateKey.jobIdentities entry, audience
#       openbao, policies sovereign-ops and tofu-state, 15m / 1h, written after
#       its policy; no job identity renders the policy and no role; a first
#       entry without a namespace fails the render.
#       SOV-693: policy cloud-watch has exactly read, of the variables of the
#       clouds' units, of the key in use of each cloud and of the hand-over
#       inputs; role cloud-watch binds service account cloud-watch beside it.
#   C10 SEC-225 (shell, yq and jq): each entry of birthReaders renders policy
#       secrets-birth-readers-<ns> (create, nothing else, at each reader path
#       below openova/apps/) before role secrets-birth-readers-<ns> (service
#       accounts secrets-birth and *-secrets-birth of <ns>, audience
#       openbao, policies secrets-birth and that one, 15m / 1h); role
#       secrets-birth binds the same names in every namespace, and every
#       birth role (secrets-birth, secrets-birth-readers-<ns>,
#       org-birth-<tier>) admits the per-release accounts of secrets-lib
#       (fx-secrets-birth, bp-stalwart-tenant-secrets-birth) and the name
#       before (secrets-birth) and refuses every other name (eso-reader,
#       default, secrets-birth-x, secrets-birthday, x-secrets-birth-seed),
#       matched as OpenBao 2.7.2 matches them (go-glob: `*` is any run of
#       characters, nothing else is special; the shell's case does the same
#       for names and patterns of [a-z0-9*-] alone, which is checked);
#       with peers, secrets-birth-peer-<ns> also creates at those
#       paths and a namespace without readers keeps its two lines; the
#       default renders none; the render refuses a value that is not a list,
#       a bad or repeated namespace, an entry without readers, a reader that
#       is not <namespace>/<Secret name>, one in the producing namespace and
#       one path of two writers, each with its own message.
#   C11 INF-160 (shell, yq and jq): policies machine-runner and
#       machine-evidence-read read the evidence binding of machine-ops; roles
#       machine-runner (mr-*) and machine-controller of machine-ops. INF-460:
#       policy machine-enrol-erase, of role machine-controller, destroys one
#       version of machine-ops/sa/+/enrol-* (update at mounted/destroy/) and
#       nothing else; every producer may destroy a version of what it
#       writes. ADR-0079: policy machine-join-write, of role
#       machine-join-tokens (machine-controller-join-tokens alone), writes,
#       reads the versions of and destroys machine-ops/sa/+/+/j1, no read of
#       the value. INF-320:
#       policy machine-cloud-credential-read is read of
#       openova/apps/machine-ops/cloud-credential/* and nothing else; role
#       machine-inventory binds machine-controller-inventory of machine-ops to
#       it (audience openbao, 15m / 1h). INF-920: machine-runner also lists,
#       reads and creates winrm-* of the caller's own service account subtree
#       (<namespace>/sa/<service account>/), no update, no delete.
#       ADR-0060: policy etcd-snapshot-key is read of
#       openova/apps/kube-system/etcd-snapshot-key/* and nothing else; role
#       etcd-snapshot-key binds that service account of kube-system to it.
#   C12 INF-410 (shell, yq and jq): role machine-ops of ssh/ (the caller's
#       service account name the one principal, no default, 30m / 1h,
#       permit-pty), written after the ssh/ mount; policy machine-runner, and
#       no other, may update ssh/sign/machine-ops; engines.ssh off renders
#       neither the role nor the line.
#   C13 SEC-229 (shell, yq, jq and awk): handoverReaders adds to policy
#       sovereign-ops one block per reader path, create, update and read on
#       openova/apps/<path>/*; for each default path the policy reaches
#       <path>/e1 and none of another name of the namespace, the name with a
#       suffix, its metadata, the name in catalyst-infra or in an
#       Organization's namespace; an empty list renders the policy of before,
#       with peers too, and no peer object; the render refuses a value that
#       is not a list, a path that is not <namespace>/<name> and a path listed
#       twice, each with its own message. With peers: the token line in
#       sovereign-ops, its client on the key, identity role
#       openbao-peer-sovereign-ops (this region, 15m), role sovereign-ops on
#       each peer's jwt mount (that peer, policy sovereign-ops-peer, 15m / 1h)
#       and policy sovereign-ops-peer, exactly the same blocks, with the same
#       cells; without peers none of them. Every provider pack's map
#       infra/providers/<pack>/workspaces/cloud-values.yaml: each reader path
#       is a default path, each input a variable of the pack's variables.tf
#       marked sensitive, no reader path written twice; the checker refuses a
#       fixture of each kind.
#   C14 INF-920 (shell, yq, jq, awk and sed): who reaches the epochs of the
#       remote-management password of machine acme/m1, kept under
#       machine-ops/sa/mr-acme/winrm-acme.m1/: with the identity names of the
#       caller in place, the runner of acme creates and reads an epoch and
#       lists them through policy machine-runner; the runner of another
#       namespace, another service account of machine-ops and the service
#       accounts of acme reach none of it, neither through machine-runner nor
#       through workload, nor through any other policy of the roles that bind
#       them; whatever the roles, the policies that reach it are exactly
#       eso-ns, secrets-birth and sovereign-admin, plus machine-runner and
#       workload for the runner of acme; the checker reads + as one segment
#       and a trailing * as any rest, and refuses fixtures of a workload
#       policy widened to the whole sa/ tree, of the role of eso-ns bound to
#       every service account and of a runner policy without its grant.
#   C15 INF-460 (shell, jq and sed): who reads, writes and destroys the
#       enrolment credential of machine m1 of acme, kept under the subtree of
#       the runner account of acme, machine-ops/sa/mr-acme/enrol-m1/: through
#       the roles that bind each caller, the runner of acme reads it through
#       workload's own-subtree grant alone; the runner of another
#       Organization, another account of machine-ops and the accounts of acme
#       have no grant on it; the catalyst API creates and updates it, never
#       reads it, and keeps the producer form on its metadata and destroy/;
#       the controller destroys a version and nothing else; whatever the
#       roles, workload is the one policy that reads it. Fixtures of each
#       grant removed or widened flip the line that names it.
#
# Vacuity: C3's checker must reject a policy granting secret/* and sys/seal,
# and the self-locked policy that has no grant on sys/mounts/secret.
set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
cd "$CHART_DIR"
if ! ls charts/*.tgz >/dev/null 2>&1; then helm dependency build >/dev/null; fi

printf 'seal "static" {\n  current_key_id = "k1"\n}\n' > "$TMP/seal.hcl"
R=(helm template openbao . --namespace openbao --set-file seal.stanza="$TMP/seal.hcl")
"${R[@]}" > "$TMP/default.yaml"
"${R[@]}" --set kubernetesAuth.catalystApi.enabled=false > "$TMP/nocapi.yaml"

cat > "$TMP/check.py" <<'PYEOF'
import json, re, sys, yaml
mode, path = sys.argv[1], sys.argv[2]
flags = set(sys.argv[3].split(",")) if len(sys.argv) > 3 and sys.argv[3] else set()
errs = []
def ok(c, m):
    if not c: errs.append(m)
def caps(hcl):
    return {p: sorted(c.replace('"', "").replace(" ", "").split(",")) for p, c in
            re.findall(r'path "([^"]+)"\s*\{\s*capabilities\s*=\s*\[([^\]]*)\]\s*\}', hcl)}

def check_scope(hcl):
    out = []
    pc = caps(hcl)
    if not pc: out.append("C3 config-admin policy is empty / unparsable")
    for p, c in pc.items():
        if p == "*" or (p.startswith(("secret", "sys/raw", "sys/seal", "sys/unseal", "sys/generate-root", "sys/rekey", "sys/storage", "auth/token", "sys/leases", "sys/mounts/")) and p not in ("sys/mounts/secret", "sys/mounts/db", "sys/mounts/mounted", "sys/mounts/transit", "sys/mounts/ssh", "auth/token/roles/*")):
            out.append(f"C3 config-admin reaches forbidden path {p}")
        if "delete" in c: out.append(f"C3 config-admin may delete {p}")
        if not p.startswith(("sys/policies/acl/", "sys/policy/", "sys/auth", "sys/mounts", "auth/+/", "identity/oidc/", "transit/keys/", "auth/token/roles/", "ssh/roles/")):
            out.append(f"C3 config-admin path outside the configuration surfaces: {p}")
    if pc.get("sys/mounts") != ["read"]: out.append(f"C3 sys/mounts must be read-only, got {pc.get('sys/mounts')}")
    if pc.get("sys/mounts/secret") != ["create", "update"]: out.append(f"C3 sys/mounts/secret must be create + update, got {pc.get('sys/mounts/secret')}")
    if pc.get("auth/+/role/openbao-config-admin") != ["read"]: out.append(f"C3 config-admin must not rewrite auth/+/role/openbao-config-admin (got {pc.get('auth/+/role/openbao-config-admin')})")
    for own in ("sys/policies/acl/openbao-config-admin", "sys/policy/openbao-config-admin"):
        if own in pc: out.append(f"C3 config-admin must be able to rewrite its own policy, but {own} is narrowed to {pc[own]}")
    return out

if mode == "scope-mutant":
    sys.exit(0 if not check_scope(open(path).read()) else 1)

docs = [d for d in yaml.safe_load_all(open(path)) if d]
get = lambda k, n: next((d for d in docs if d["kind"] == k and d["metadata"]["name"] == n), None)
cm = get("ConfigMap", "openbao-config-desired")
ok(cm is not None, "desired-state ConfigMap missing")
data = cm["data"] if cm else {}
man = [l.split() for l in data.get("manifest", "").splitlines() if l.strip()]
pl = lambda p: json.loads(data.get(p.replace("/", ".") + ".json", "null") or "null")
seal = get("ConfigMap", "openbao-seal-config")
init = seal["data"].get("initialize.hcl", "") if seal else ""

# ── LEGACY: exactly what bp-openbao 1.2.71 auth-bootstrap wrote ───────────
RW, R = ["create", "read", "update"], ["list", "read"]
LEGACY_POLICIES = {
    "external-secrets-push": (set(), {"secret/data/catalyst/newapi/admin-token": RW, "secret/metadata/catalyst/newapi/admin-token": RW,
                                   "secret/data/openova/apps/*": RW, "secret/metadata/openova/apps/*": RW}),
    "sso-bridge-write": (set(), {"secret/data/sso/*": ["create", "delete", "list", "read", "update"], "secret/metadata/sso/*": ["delete", "list", "read"], "secret/data/org/+/keycloak/sovereign-broker-secret": RW,
                                 "secret/data/openova/apps/+/sso/*": ["create", "update"]}),
    "sso-configure-admin": (set(), {"sys/auth": R, "sys/auth/oidc": ["create", "delete", "sudo", "update"],
                                 "sys/auth/oidc/*": ["create", "delete", "list", "read", "sudo", "update"],
                                 "auth/oidc/*": ["create", "delete", "list", "read", "update"],
                                 "sys/policies/acl/sso-operator-admin": ["create", "delete", "read", "update"],
                                 "sys/policies/acl/sso-operator-read": ["create", "delete", "read", "update"],
                                 "identity/group": ["create", "update"], "identity/group/name/*": RW,
                                 "identity/group-alias": ["create", "update"], "identity/group-alias/id/*": RW}),
    "catalyst-api-write": ({"capi"}, {"secret/data/catalyst/*": ["create", "list", "read", "update"], "secret/metadata/catalyst/*": R}),
    "openbao-snapshot": ({"snap"}, {"sys/storage/raft/snapshot": ["read"]}),
}
LEGACY_ROLES = [  # (mount, role, sa, ns, policies, needs)
    ("kubernetes", "external-secrets", "external-secrets", "external-secrets-system", ["external-secrets-read", "external-secrets-push"], set()),
    ("kubernetes", "sso-bridge", "sso-bridge-reconciler", "sso-bridge", ["sso-bridge-write"], set()),
    ("kubernetes", "sso-configure", "openbao-sso-configure", "openbao", ["sso-configure-admin"], set()),
    ("kubernetes", "catalyst-api", "catalyst-api-cutover-driver", "catalyst-system", ["catalyst-api-write"], {"capi"}),
    ("kubernetes", "openbao-snapshot", "openbao-snapshot", "openbao", ["openbao-snapshot"], {"snap"}),
]

if mode == "render":
    # C1 policies
    for name, (needs, want) in LEGACY_POLICIES.items():
        p = pl(f"sys/policies/acl/{name}")
        if needs <= flags:
            ok(p is not None, f"C1 policy {name} (written by 1.2.71 auth-bootstrap) is missing from the desired state")
            if p: ok(caps(p["policy"]) == want, f"C1 policy {name} drifted: {caps(p['policy'])} != {want}")
        else:
            ok(p is None, f"C1 policy {name} rendered although its feature is off")
    # C1 roles
    for mount, role, sa, ns, pols, needs in LEGACY_ROLES:
        r = pl(f"auth/{mount}/role/{role}")
        if needs <= flags:
            ok(r is not None, f"C1 role auth/{mount}/role/{role} (written by 1.2.71 auth-bootstrap) is missing from the desired state")
            if r:
                ok(r.get("bound_service_account_names") == [sa] and r.get("bound_service_account_namespaces") == [ns], f"C1 role {mount}/{role} binds {r}")
                ok(r.get("policies") == pols, f"C1 role {mount}/{role} policies {r.get('policies')} != {pols}")
                ok(r.get("ttl") == "1h" and r.get("max_ttl") == "24h", f"C1 role {mount}/{role} ttl")
        else:
            ok(r is None, f"C1 role {mount}/{role} rendered although its feature is off")
    # every manifest op has its payload
    for o in man:
        ok(pl(o[1]) is not None, f"op {o} has no payload in the ConfigMap")
    # C2
    writes = re.findall(r'path\s*=\s*"sys/policies/acl/([^"]+)"', init)
    ok(writes == ["openbao-config-admin"], f"C2 the self-initialisation writes policies {writes}; only openbao-config-admin is allowed")
    roles = re.findall(r'path\s*=\s*"auth/[^"]+/role/([^"]+)"', init)
    ok(roles == ["openbao-config-admin"], f"C2 the self-initialisation writes roles {roles}; only openbao-config-admin is allowed")
    # C3
    m = re.search(r'policy = ("(?:[^"\\]|\\.)*")', init)
    ok(m is not None, "C3 config-admin policy block not found")
    if m: errs.extend(check_scope(json.loads(m.group(1))))
    ok(re.search(r'bound_service_account_names\s*=\s*\["openbao-config"\]\n\s*bound_service_account_namespaces\s*=\s*\["openbao"\]', init) is not None, "C3 config-admin role must bind ONLY the openbao-config SA")
    # C4
    ok(not [d for d in docs if d["kind"] in ("Job", "CronJob") and not re.fullmatch(r"openbao-pki-bootstrap-[0-9a-f]{10}|openbao-listener-ca|openbao-function-test", d["metadata"]["name"])], "C4 a Job other than the SSH authority's bootstrap Job renders; the store initialises itself and nothing else may")
    ok('initialize "platform"' in init, "C4 the self-initialisation block is missing from ConfigMap openbao-seal-config")
    # C5
    kinds = [("policy" if o[1].startswith("sys/policies/") else "other") for o in man if o[0] != "secrets-mount"]
    ok("policy" not in kinds[kinds.index("other"):] if "other" in kinds else True, "C5 a policy op comes after a role/mount op")
    # C6
    dep = get("Deployment", "openbao-config")
    env = {e["name"]: e.get("value") for e in dep["spec"]["template"]["spec"]["containers"][0]["env"]} if dep else {}
    ok(env.get("BAO_K8S_AUTH_PATH") == "kubernetes" and env.get("BAO_ROLE") == "openbao-config-admin", f"C6 reconciler login {env}")
    ok('path      = "auth/kubernetes/role/openbao-config-admin"' in init, "C6 config-admin must be bound on auth/kubernetes")
    # C7
    ok(man[:1] == [["write", "sys/policies/acl/openbao-config-admin"]], f"C7 the first op must write sys/policies/acl/openbao-config-admin, got {man[:1]}")
    own = pl("sys/policies/acl/openbao-config-admin")
    lines = lambda t: [l.strip() for l in t.splitlines() if l.strip()]
    ok(bool(own and m) and lines(own["policy"]) == lines(json.loads(m.group(1))), "C7 the policy text of the first op differs from the text the self-initialisation writes")
    ok(man[1:2] == [["secrets-mount", "sys/mounts/secret"]], f"C7 the second op must be secrets-mount sys/mounts/secret, got {man[1:2]}")
    ok(pl("sys/mounts/secret") == {"type": "kv", "options": {"version": "2"}}, f"C7 the kv mount payload is {pl('sys/mounts/secret')}")
else:
    raise SystemExit("bad mode")
if errs:
    print("\n".join("    " + e for e in errs)); sys.exit(1)
PYEOF

cat > "$TMP/mutant.hcl" <<'EOF'
path "sys/policies/acl/*" { capabilities = ["create", "read", "update", "list"] }
path "sys/policies/acl/openbao-config-admin" { capabilities = ["read"] }
path "auth/+/role/openbao-config-admin" { capabilities = ["read"] }
path "sys/mounts" { capabilities = ["read"] }
path "secret/data/*" { capabilities = ["read"] }
path "sys/seal" { capabilities = ["update", "sudo"] }
EOF
cat > "$TMP/self-locked.hcl" <<'EOF'
path "sys/policies/acl/*" { capabilities = ["create", "read", "update", "list"] }
path "sys/policy/*" { capabilities = ["create", "read", "update", "list"] }
path "sys/policies/acl/openbao-config-admin" { capabilities = ["read"] }
path "sys/policy/openbao-config-admin" { capabilities = ["read"] }
path "sys/auth" { capabilities = ["read"] }
path "sys/auth/*" { capabilities = ["create", "read", "update", "sudo"] }
path "sys/mounts" { capabilities = ["read"] }
path "auth/+/role/*" { capabilities = ["create", "read", "update", "list"] }
path "auth/+/role/openbao-config-admin" { capabilities = ["read"] }
path "auth/+/config" { capabilities = ["create", "read", "update"] }
path "identity/oidc/*" { capabilities = ["create", "read", "update", "list"] }
EOF

FAIL=0
pass() { echo "  PASS  $1"; }
must() { if python3 "$TMP/check.py" "${@:2}"; then pass "$1"; else echo "  FAIL  $1"; FAIL=1; fi; }

must "C1-C7 default (catalyst-api role on)"        render "$TMP/default.yaml" "capi"
must "C1-C7 catalyst-api role off"                 render "$TMP/nocapi.yaml" ""
if python3 "$TMP/check.py" scope-mutant "$TMP/mutant.hcl"; then
  echo "  FAIL  C3 vacuity: a policy granting secret/* + sys/seal passed the scope check"; FAIL=1
else
  pass "C3 vacuity: the scope check rejects secret/* + sys/seal"
fi
if python3 "$TMP/check.py" scope-mutant "$TMP/self-locked.hcl"; then
  echo "  FAIL  C3 vacuity: the self-locked policy without sys/mounts/secret passed the scope check"; FAIL=1
else
  pass "C3 vacuity: the scope check rejects the self-locked policy without sys/mounts/secret"
fi
if python3 "$TMP/check.py" render "$TMP/nocapi.yaml" "capi" >/dev/null; then
  echo "  FAIL  C1 vacuity: a render without catalyst-api passed as if it had it"; FAIL=1
else
  pass "C1 vacuity: a missing legacy role is caught"
fi

# ── C8 producer identities and axon-credential (SEC-192) ──────────────────
desired() {  # $1 render, $2 key of openbao-config-desired -> the value, or nothing
  yq "select(.kind == \"ConfigMap\" and .metadata.name == \"openbao-config-desired\") | .data[\"$2\"] | select(. != null)" "$1"
}
producer_text() {  # $@ patterns -> the text a producer policy must have
  local p
  for p in "$@"; do
    printf 'path "mounted/data/%s" {\n  capabilities = ["create", "update"]\n}\npath "mounted/metadata/%s" {\n  capabilities = ["read", "delete"]\n}\npath "mounted/destroy/%s" {\n  capabilities = ["update"]\n}\n' "$p" "$p" "$p"
  done
}
same_policy() {  # $1 render, $2 policy, $3 file with the exact text it must have
  desired "$1" "sys.policies.acl.$2.json" | jq -j .policy > "$TMP/got.hcl" && cmp -s "$TMP/got.hcl" "$3"
}
same_role() {  # $1 render, $2 role on auth/kubernetes, $3 its payload as sorted JSON
  [ "$(desired "$1" "auth.kubernetes.role.$2.json" | jq -c -S .)" = "$3" ]
}
ops_named() { desired "$1" manifest | grep -F -- "$2" || true; }   # $1 render, $2 fixed string
check() { if "${@:2}"; then pass "$1"; else echo "  FAIL  $1"; FAIL=1; fi; }
refused() {  # $1 the message the render must fail with, rest: helm flags
  local msg=$1; shift
  ! "${R[@]}" "$@" > /dev/null 2> "$TMP/err" && grep -q -F -- "$msg" "$TMP/err"
}
# C1, the one legacy policy LEGACY_POLICIES leaves out: external-secrets-read,
# compared here as its exact text (shell, yq and jq). It reads three prefixes
# and is denied the hand-over archive (SEC-080): its index, and the parts below
# it (SOV-655), and what the hand-over keeps below catalyst/tofu/ (SOV-728).
{
  for p in 'sso' 'catalyst' 'openova/apps'; do
    printf 'path "secret/data/%s/*" {\n  capabilities = ["read"]\n}\npath "secret/metadata/%s/*" {\n  capabilities = ["read", "list"]\n}\n' "$p" "$p"
  done
  for p in 'tofu-phase0-archive' 'tofu-phase0-archive/*' 'tofu/*'; do
    printf 'path "secret/data/catalyst/%s" {\n  capabilities = ["deny"]\n}\npath "secret/metadata/catalyst/%s" {\n  capabilities = ["deny"]\n}\n' "$p" "$p"
  done
} > "$TMP/want-es-read.hcl"
for f in default nocapi; do
  check "C1 policy external-secrets-read ($f): reads sso/, catalyst/ and the apps prefix, denied the hand-over archive, its index and the parts below it, and catalyst/tofu/" \
    same_policy "$TMP/$f.yaml" external-secrets-read "$TMP/want-es-read.hcl"
done
producer_text 'catalyst-system/sa/catalyst-api-cutover-driver/gitea-robot-*' 'catalyst-system/sa/catalyst-api-cutover-driver/install-keys-*' \
  'axon/sa/axon/model-credential/*' \
  'machine-ops/sa/+/enrol-*' 'vm-migration-system/sa/vm-migration-worker/source-*' '+/shared/user-*' '+/shared/model-key-*' > "$TMP/want-capi.hcl"
producer_text '+/shared/binding-*' 'pack-x/sa/probe/binding-x/e1' > "$TMP/want-binding.hcl"
producer_text '+/shared/sso-oidc/e1' > "$TMP/want-sso.hcl"
producer_text '+/shared/binding-*' '+/backup/binding-*' > "$TMP/want-object-bucket.hcl"
producer_text 'catalyst-system/sa/catalyst-api-cutover-driver/gitea-robot-*' \
  'sso-bridge/sa/sso-bridge-reconciler/realm-registrar-*' > "$TMP/want-org.hcl"
producer_text 'catalyst-system/sa/catalyst-api-cutover-driver/gitea-robot-*' \
  'sso-bridge/sa/sso-bridge-reconciler/realm-registrar-*' '+/sa/+/git-client-*' '+/sa/+/git-grant-*' > "$TMP/want-org-git.hcl"
producer_text 'model-gateway/sa/model-meter/upstream-key/e1' > "$TMP/want-model-upstream.hcl"
producer_text 'notification/sa/notification/mail-login/e1' > "$TMP/want-notification-mail.hcl"
producer_text 'flux-system/sa/release-sync/registry-login/e1' > "$TMP/want-release-sync-login.hcl"
producer_text 'catalyst-system/sa/catalyst-organization-controller/agent-snapshots/e1' > "$TMP/want-agent-snapshot-key.hcl"
cat > "$TMP/want-axon.hcl" <<'EOF'
path "mounted/data/axon/sa/axon/model-credential/*" {
  capabilities = ["create", "update", "read"]
}
path "mounted/metadata/axon/sa/axon/model-credential/*" {
  capabilities = ["read"]
}
EOF
"${R[@]}" --set-json 'producers=[{"name":"binding","serviceAccount":"binding-producer","namespace":"pack-x","paths":["+/shared/binding-*","pack-x/sa/probe/binding-x/e1"]}]' > "$TMP/binding.yaml"
"${R[@]}" --set-json 'producers=[]' > "$TMP/noproducer.yaml"
check "C8 producer-catalyst-api: create + update on its seven patterns, read + delete on their metadata, update on their destroy/ (INF-460), no read" \
  same_policy "$TMP/default.yaml" producer-catalyst-api "$TMP/want-capi.hcl"
check "C8 role producer-catalyst-api binds catalyst-api-cutover-driver of catalyst-system, audience openbao, 15m / 1h" \
  same_role "$TMP/default.yaml" producer-catalyst-api '{"audience":"openbao","bound_service_account_names":["catalyst-api-cutover-driver"],"bound_service_account_namespaces":["catalyst-system"],"max_ttl":"1h","policies":["producer-catalyst-api"],"ttl":"15m"}'
check "C8 axon-credential: create, update and read on its own model-credential path, read on its metadata" \
  same_policy "$TMP/default.yaml" axon-credential "$TMP/want-axon.hcl"
check "C8 role axon-credential binds axon of axon, audience openbao, 15m / 15m" \
  same_role "$TMP/default.yaml" axon-credential '{"audience":"openbao","bound_service_account_names":["axon"],"bound_service_account_namespaces":["axon"],"max_ttl":"15m","policies":["axon-credential"],"ttl":"15m"}'
check "C8 the default renders nine producer identities, catalyst-api, sso-bridge, binding, organization-controller, model-upstream-key, provider-opentofu, release-sync-login, notification-mail-login and agent-snapshot-key (sso-bridge: create + update on +/shared/sso-oidc/e1; role binds sso-bridge-reconciler of sso-bridge, audience openbao, 15m / 1h)" \
  test "$(ops_named "$TMP/default.yaml" /producer-)" = "$(printf 'write sys/policies/acl/producer-catalyst-api\nwrite sys/policies/acl/producer-sso-bridge\nwrite sys/policies/acl/producer-binding\nwrite sys/policies/acl/producer-organization-controller\nwrite sys/policies/acl/producer-model-upstream-key\nwrite sys/policies/acl/producer-provider-opentofu\nwrite sys/policies/acl/producer-release-sync-login\nwrite sys/policies/acl/producer-notification-mail-login\nwrite sys/policies/acl/producer-agent-snapshot-key\nwrite auth/kubernetes/role/producer-catalyst-api\nwrite auth/kubernetes/role/producer-sso-bridge\nwrite auth/kubernetes/role/producer-binding\nwrite auth/kubernetes/role/producer-organization-controller\nwrite auth/kubernetes/role/producer-model-upstream-key\nwrite auth/kubernetes/role/producer-provider-opentofu\nwrite auth/kubernetes/role/producer-release-sync-login\nwrite auth/kubernetes/role/producer-notification-mail-login\nwrite auth/kubernetes/role/producer-agent-snapshot-key')" \
  -a "$(same_policy "$TMP/default.yaml" producer-sso-bridge "$TMP/want-sso.hcl" && echo y)" = y \
  -a "$(same_role "$TMP/default.yaml" producer-sso-bridge '{"audience":"openbao","bound_service_account_names":["sso-bridge-reconciler"],"bound_service_account_namespaces":["sso-bridge"],"max_ttl":"1h","policies":["producer-sso-bridge"],"ttl":"15m"}' && echo y)" = y
check "C8 default producer-binding (SVC-270): create + update on +/shared/binding-* and +/backup/binding-*, read + delete on its metadata, update on its destroy/, no read" \
  same_policy "$TMP/default.yaml" producer-binding "$TMP/want-object-bucket.hcl"
check "C8 default role producer-binding binds object-bucket of seaweedfs, the Jobs of bp-object-bucket, audience openbao, 15m / 1h" \
  same_role "$TMP/default.yaml" producer-binding '{"audience":"openbao","bound_service_account_names":["object-bucket"],"bound_service_account_namespaces":["seaweedfs"],"max_ttl":"1h","policies":["producer-binding"],"ttl":"15m"}'
check "C8 default producer-organization-controller (CTL-126): create + update on the robot tokens gitea-robot-* below catalyst-api's subtree and the realm registrars realm-registrar-* below the sso-bridge's (ADR-0069), nothing else, read + delete on their metadata, update on their destroy/, no read" \
  same_policy "$TMP/default.yaml" producer-organization-controller "$TMP/want-org.hcl"
check "C8 default role producer-organization-controller binds catalyst-organization-controller of catalyst-system, audience openbao, 15m / 1h" \
  same_role "$TMP/default.yaml" producer-organization-controller '{"audience":"openbao","bound_service_account_names":["catalyst-organization-controller"],"bound_service_account_namespaces":["catalyst-system"],"max_ttl":"1h","policies":["producer-organization-controller"],"ttl":"15m"}'
check "C8 default producer-model-upstream-key (AIP-321): create + update on the meter's upstream key model-gateway/sa/model-meter/upstream-key/e1 and nothing else, read + delete on its metadata, update on its destroy/, no read" \
  same_policy "$TMP/default.yaml" producer-model-upstream-key "$TMP/want-model-upstream.hcl"
check "C8 default role producer-model-upstream-key binds model-meter-upstream-key of model-gateway, the Job of bp-model-gateway, and not the meter, audience openbao, 15m / 1h" \
  same_role "$TMP/default.yaml" producer-model-upstream-key '{"audience":"openbao","bound_service_account_names":["model-meter-upstream-key"],"bound_service_account_namespaces":["model-gateway"],"max_ttl":"1h","policies":["producer-model-upstream-key"],"ttl":"15m"}'
check "C8 default producer-notification-mail-login (ADR-0044): create + update on the mail login notification/sa/notification/mail-login/e1 and nothing else, read + delete on its metadata, update on its destroy/, no read" \
  same_policy "$TMP/default.yaml" producer-notification-mail-login "$TMP/want-notification-mail.hcl"
check "C8 default role producer-notification-mail-login binds bp-stalwart-sovereign-setup of platform, the setup Job of the mail server, audience openbao, 15m / 1h" \
  same_role "$TMP/default.yaml" producer-notification-mail-login '{"audience":"openbao","bound_service_account_names":["bp-stalwart-sovereign-setup"],"bound_service_account_namespaces":["platform"],"max_ttl":"1h","policies":["producer-notification-mail-login"],"ttl":"15m"}'
check "C8 default producer-agent-snapshot-key (SEC-660): create + update on the key of the agent snapshots catalyst-system/sa/catalyst-organization-controller/agent-snapshots/e1 and nothing else, read + delete on its metadata, update on its destroy/, no read" \
  same_policy "$TMP/default.yaml" producer-agent-snapshot-key "$TMP/want-agent-snapshot-key.hcl"
check "C8 default role producer-agent-snapshot-key binds substrate-secrets-birth of ate-system, the Jobs of the agent platform, audience openbao, 15m / 1h" \
  same_role "$TMP/default.yaml" producer-agent-snapshot-key '{"audience":"openbao","bound_service_account_names":["substrate-secrets-birth"],"bound_service_account_namespaces":["ate-system"],"max_ttl":"1h","policies":["producer-agent-snapshot-key"],"ttl":"15m"}'
check "C8 default producer-provider-opentofu (CLD-221): create + update on +/shared/binding-* and +/backup/binding-* and nothing else, read + delete on its metadata, update on its destroy/, no read" \
  same_policy "$TMP/default.yaml" producer-provider-opentofu "$TMP/want-object-bucket.hcl"
check "C8 default role producer-provider-opentofu binds provider-opentofu of crossplane-system, the engine pod of every Workspace, audience openbao, 15m / 1h" \
  same_role "$TMP/default.yaml" producer-provider-opentofu '{"audience":"openbao","bound_service_account_names":["provider-opentofu"],"bound_service_account_namespaces":["crossplane-system"],"max_ttl":"1h","policies":["producer-provider-opentofu"],"ttl":"15m"}'
check "C8 default producer-release-sync-login (SOV-520): create + update on the one pattern flux-system/sa/release-sync/registry-login/e1 the SecretProviderClass of release-sync reads and nothing else, read + delete on its metadata, update on its destroy/, no read" \
  same_policy "$TMP/default.yaml" producer-release-sync-login "$TMP/want-release-sync-login.hcl"
check "C8 default role producer-release-sync-login binds harbor-release-sync-login of harbor, the Job of bp-harbor and not the pull robot's, audience openbao, 15m / 1h" \
  same_role "$TMP/default.yaml" producer-release-sync-login '{"audience":"openbao","bound_service_account_names":["harbor-release-sync-login"],"bound_service_account_namespaces":["harbor"],"max_ttl":"1h","policies":["producer-release-sync-login"],"ttl":"15m"}'
check "C8 an entry of producers renders its own policy producer-binding" \
  same_policy "$TMP/binding.yaml" producer-binding "$TMP/want-binding.hcl"
check "C8 role producer-binding binds the entry's service account and namespace" \
  same_role "$TMP/binding.yaml" producer-binding '{"audience":"openbao","bound_service_account_names":["binding-producer"],"bound_service_account_namespaces":["pack-x"],"max_ttl":"1h","policies":["producer-binding"],"ttl":"15m"}'
check "C8 the entries replace the default: producer-binding only" \
  test "$(ops_named "$TMP/binding.yaml" /producer-)" = "$(printf 'write sys/policies/acl/producer-binding\nwrite auth/kubernetes/role/producer-binding')"
check "C8 producers empty: no producer op, axon-credential stays" \
  test "$(ops_named "$TMP/noproducer.yaml" /producer-)$(ops_named "$TMP/noproducer.yaml" /axon-credential)" = "$(printf 'write sys/policies/acl/axon-credential\nwrite auth/kubernetes/role/axon-credential')"
E='"name":"x","serviceAccount":"s","namespace":"n"'
for c in '*' '+/*' '+/shared/*' '+/+/x-*' 'n/sa/s/../x-*' 'secret/data/x'; do
  check "C8 the render refuses the pattern $c" refused "pattern \"$c\" is not in the path grammar of mounted/" --set-json "producers=[{$E,\"paths\":[\"$c\"]}]"
done
check "C8 the render refuses a name outside [a-z0-9-]+" \
  refused 'producers: name "Bad_x" is not [a-z0-9-]+' --set-json 'producers=[{"name":"Bad_x","serviceAccount":"s","namespace":"n","paths":["+/shared/x-*"]}]'
check "C8 the render refuses a name listed twice" \
  refused 'producers: "x" is listed twice' --set-json "producers=[{$E,\"paths\":[\"+/shared/x-*\"]},{$E,\"paths\":[\"+/shared/y-*\"]}]"
check "C8 the render refuses an entry without paths" refused 'producers: "x" has no paths' --set-json "producers=[{$E,\"paths\":[]}]"
check "C8 the render refuses an entry without a service account" \
  refused 'producers: "x" needs a serviceAccount and a namespace' --set-json 'producers=[{"name":"x","namespace":"n","paths":["+/shared/x-*"]}]'

# ── C9 the hand-over identity sovereign-ops (SEC-196) ─────────────────────
cat > "$TMP/want-sovops.hcl" <<'EOF'
path "secret/data/catalyst/tofu/*" {
  capabilities = ["create", "update", "read"]
}
path "secret/data/catalyst/cloud/*" {
  capabilities = ["create", "update", "read"]
}
path "secret/metadata/catalyst/cloud/+/sovereign-previous" {
  capabilities = ["delete"]
}
path "secret/metadata/catalyst/cloud/+/sovereign-minted" {
  capabilities = ["delete"]
}
path "secret/metadata/catalyst/cloud/+/sovereign-next" {
  capabilities = ["delete"]
}
path "secret/metadata/catalyst/cloud/+/bootstrap" {
  capabilities = ["delete"]
}
path "secret/data/openova/apps/catalyst-infra/sovereign-base-secret-inputs/*" {
  capabilities = ["create", "update", "read"]
}
path "secret/data/catalyst/tofu-phase0-archive" {
  capabilities = ["read"]
}
path "secret/metadata/catalyst/tofu-phase0-archive" {
  capabilities = ["read", "list", "delete"]
}
path "secret/data/catalyst/tofu-phase0-archive/*" {
  capabilities = ["read"]
}
path "secret/metadata/catalyst/tofu-phase0-archive/*" {
  capabilities = ["read", "list", "delete"]
}
EOF
# SEC-229: the blocks of the default handoverReaders, and the policy with them
# after the hand-over inputs (C13); want-sovops.hcl is the policy without them.
printf 'path "secret/data/openova/apps/%s/*" {\n  capabilities = ["create", "update", "read"]\n}\n' \
  cluster-autoscaler/cloud-credential machine-ops/cloud-credential kube-system/etcd-snapshot-key > "$TMP/want-hr.hcl"
{ head -n 21 "$TMP/want-sovops.hcl"; cat "$TMP/want-hr.hcl"; tail -n +22 "$TMP/want-sovops.hcl"; } > "$TMP/want-sovops-hr.hcl"
# reaches <render> <path>: a path pattern of policy sovereign-ops covers the
# path (a trailing * matches any rest, as OpenBao's glob; a + of the policy stands
# in the four entries of the cloud key alone, which same_policy compares).
reaches() {
  local p
  while IFS= read -r p; do
    case "$p" in *'*') [ "${2#"${p%\*}"}" != "$2" ] && return 0 ;; *) [ "$p" = "$2" ] && return 0 ;; esac
  done < <(desired "$1" sys.policies.acl.sovereign-ops.json | jq -r .policy | sed -n 's/^path "\(.*\)" {$/\1/p')
  return 1
}
sovops_inputs_only() {  # $1 render: the inputs' name of catalyst-infra, and no neighbour of it
  reaches "$1" secret/data/openova/apps/catalyst-infra/sovereign-base-secret-inputs/e1 \
    && ! reaches "$1" secret/data/openova/apps/catalyst-infra/other/e1 \
    && ! reaches "$1" secret/data/openova/apps/catalyst-infra/sovereign-base-secret-inputs-x/e1 \
    && ! reaches "$1" secret/data/openova/apps/catalyst-infra/sovereign-base-inputs/e1 \
    && ! reaches "$1" secret/metadata/openova/apps/catalyst-infra/sovereign-base-secret-inputs/e1 \
    && ! reaches "$1" secret/data/openova/apps/catalyst/sovereign-base-secret-inputs/e1
}
"${R[@]}" --set-json 'stateKey.jobIdentities=[{"serviceAccount":"handover","namespace":"hand-over"},{"serviceAccount":"provider","namespace":"crossplane-system"}]' > "$TMP/sovops-first.yaml"
"${R[@]}" --set-json 'stateKey.jobIdentities=[]' > "$TMP/sovops-none.yaml"
check "C9 policy sovereign-ops: create + update + read below catalyst/tofu/, catalyst/cloud/, the hand-over inputs of catalyst-infra (SEC-197) and the three default reader paths of handoverReaders (SEC-229), read of the hand-over archive, read + delete of its metadata, nothing else" \
  same_policy "$TMP/default.yaml" sovereign-ops "$TMP/want-sovops-hr.hcl"
check "C9 policy sovereign-ops reaches openova/apps/catalyst-infra/sovereign-base-secret-inputs/e1 and no neighbouring name, metadata or namespace of it (SEC-197)" \
  sovops_inputs_only "$TMP/default.yaml"
check "C9 role sovereign-ops binds sovereign-ops of catalyst, audience openbao, policies sovereign-ops and tofu-state, 15m / 1h" \
  same_role "$TMP/default.yaml" sovereign-ops '{"audience":"openbao","bound_service_account_names":["sovereign-ops"],"bound_service_account_namespaces":["catalyst"],"max_ttl":"1h","policies":["sovereign-ops","tofu-state"],"ttl":"15m"}'
check "C9 the default writes the policy sovereign-ops, then the role, once each" \
  test "$(ops_named "$TMP/default.yaml" sovereign-ops)" = "$(printf 'write sys/policies/acl/sovereign-ops\nwrite auth/kubernetes/role/sovereign-ops')"
check "C9 role sovereign-ops keeps its service account and takes the namespace of the first job identity only" \
  same_role "$TMP/sovops-first.yaml" sovereign-ops '{"audience":"openbao","bound_service_account_names":["sovereign-ops"],"bound_service_account_namespaces":["hand-over"],"max_ttl":"1h","policies":["sovereign-ops","tofu-state"],"ttl":"15m"}'
check "C9 no job identity: the policy sovereign-ops and no role" \
  test "$(ops_named "$TMP/sovops-none.yaml" sovereign-ops)" = "write sys/policies/acl/sovereign-ops"
check "C9 the render refuses a first job identity without a namespace" \
  refused 'stateKey.jobIdentities: the first entry has no namespace for role sovereign-ops' --set-json 'stateKey.jobIdentities=[{"serviceAccount":"sovereign-ops"}]'

# The watch of the clouds (SOV-693): it reads and has no other right.
cat > "$TMP/want-cloudwatch.hcl" <<'EOF'
path "secret/data/catalyst/tofu/sovereign-base-*" {
  capabilities = ["read"]
}
path "secret/data/catalyst/cloud/+/sovereign" {
  capabilities = ["read"]
}
path "secret/data/openova/apps/catalyst-infra/sovereign-base-secret-inputs/*" {
  capabilities = ["read"]
}
EOF
check "C9 policy cloud-watch: read of the units' variables, of the key in use of each cloud and of the hand-over inputs, nothing else" \
  same_policy "$TMP/default.yaml" cloud-watch "$TMP/want-cloudwatch.hcl"
check "C9 role cloud-watch binds cloud-watch of catalyst, audience openbao, policies cloud-watch and tofu-state, 15m / 1h" \
  same_role "$TMP/default.yaml" cloud-watch '{"audience":"openbao","bound_service_account_names":["cloud-watch"],"bound_service_account_namespaces":["catalyst"],"max_ttl":"1h","policies":["cloud-watch","tofu-state"],"ttl":"15m"}'
check "C9 no job identity: the policy cloud-watch and no role" \
  test "$(ops_named "$TMP/sovops-none.yaml" cloud-watch)" = "write sys/policies/acl/cloud-watch"

# ── C10 the write-through of a seed Job to its readers (SEC-225) ──────────
BR='birthReaders=[{"namespace":"powerdns","readers":["external-dns/powerdns-api-credentials","catalyst/powerdns-api-credentials"]},{"namespace":"keycloak","readers":["org-a/sso-client"]}]'
"${R[@]}" --set-json "$BR" > "$TMP/readers.yaml"
jq -n '{peerTrust: {selfRegion: "hw-a", regions: ([{cloudRegion: "hw-a"}, {cloudRegion: "hw-b"}] | tojson), birthNamespaces: ["powerdns", "acme"]}}' > "$TMP/readers2.json"
"${R[@]}" --set-json "$BR" -f "$TMP/readers2.json" > "$TMP/readers2.yaml"
printf 'path "secret/data/openova/apps/catalyst/powerdns-api-credentials/*" {\n  capabilities = ["create"]\n}\npath "secret/data/openova/apps/external-dns/powerdns-api-credentials/*" {\n  capabilities = ["create"]\n}\n' > "$TMP/want-readers.hcl"
{ printf 'path "mounted/data/powerdns/*" {\n  capabilities = ["create"]\n}\npath "secret/data/openova/apps/powerdns/*" {\n  capabilities = ["create"]\n}\n'; cat "$TMP/want-readers.hcl"; } > "$TMP/want-peer-readers.hcl"
printf 'path "mounted/data/acme/*" {\n  capabilities = ["create"]\n}\npath "secret/data/openova/apps/acme/*" {\n  capabilities = ["create"]\n}\n' > "$TMP/want-peer-acme.hcl"
check "C10 policy secrets-birth-readers-powerdns: create, and nothing else, at each of its reader paths" \
  same_policy "$TMP/readers.yaml" secrets-birth-readers-powerdns "$TMP/want-readers.hcl"
check "C10 role secrets-birth-readers-powerdns binds secrets-birth and *-secrets-birth of powerdns, audience openbao, policies secrets-birth and secrets-birth-readers-powerdns, 15m / 1h" \
  same_role "$TMP/readers.yaml" secrets-birth-readers-powerdns '{"audience":"openbao","bound_service_account_names":["secrets-birth","*-secrets-birth"],"bound_service_account_namespaces":["powerdns"],"max_ttl":"1h","policies":["secrets-birth","secrets-birth-readers-powerdns"],"ttl":"15m"}'
check "C10 one policy and one role per producing namespace, each policy before the roles" \
  test "$(ops_named "$TMP/readers.yaml" secrets-birth-readers-)" = "$(printf 'write sys/policies/acl/secrets-birth-readers-keycloak\nwrite sys/policies/acl/secrets-birth-readers-powerdns\nwrite auth/kubernetes/role/secrets-birth-readers-keycloak\nwrite auth/kubernetes/role/secrets-birth-readers-powerdns')"
check "C10 role secrets-birth keeps every namespace and its one policy" \
  same_role "$TMP/readers.yaml" secrets-birth '{"audience":"openbao","bound_service_account_names":["secrets-birth","*-secrets-birth"],"bound_service_account_namespaces":["*"],"max_ttl":"1h","policies":["secrets-birth"],"ttl":"15m"}'
# admits <render> <role> <name>: the role's bound names admit the service
# account name as OpenBao 2.7.2 does (path_login.go: one "*" alone admits any
# name, else strutil.StrListContainsGlob, go-glob). Names and patterns are of
# [a-z0-9*-] alone, where the shell's case matches as go-glob.
admits() {
  local p
  while IFS= read -r p; do
    case "$p" in *[!a-z0-9*-]*|'') return 2 ;; esac
    # shellcheck disable=SC2254
    case "$3" in $p) return 0 ;; esac
  done < <(desired "$1" "auth.kubernetes.role.$2.json" | jq -r '.bound_service_account_names[]')
  return 1
}
birth_names() {  # $1 render, $2 role: admits the per-release and old names, refuses the others
  local n
  for n in fx-secrets-birth bp-stalwart-tenant-secrets-birth secrets-birth; do admits "$1" "$2" "$n" || return 1; done
  for n in eso-reader default secrets-birth-x secrets-birthday x-secrets-birth-seed; do
    if admits "$1" "$2" "$n"; then return 1; elif [ $? -ne 1 ]; then return 1; fi
  done
}
check "C10 roles secrets-birth, secrets-birth-readers-powerdns and org-birth-org admit fx-secrets-birth, bp-stalwart-tenant-secrets-birth and secrets-birth, and refuse eso-reader, default, secrets-birth-x, secrets-birthday and x-secrets-birth-seed" \
  test "$(birth_names "$TMP/readers.yaml" secrets-birth && echo y)$(birth_names "$TMP/readers.yaml" secrets-birth-readers-powerdns && echo y)$(birth_names "$TMP/default.yaml" org-birth-org && echo y)" = yyy
check "C10 two regions: the peer policy secrets-birth-peer-powerdns also creates at its reader paths; acme, without readers, keeps its two lines" \
  test "$(same_policy "$TMP/readers2.yaml" secrets-birth-peer-powerdns "$TMP/want-peer-readers.hcl" && echo y)$(same_policy "$TMP/readers2.yaml" secrets-birth-peer-acme "$TMP/want-peer-acme.hcl" && echo y)" = yy
check "C10 the default renders no reader policy or role" test -z "$(ops_named "$TMP/default.yaml" secrets-birth-readers)"
check "C10 the render refuses birthReaders that is not a list" refused 'birthReaders must be a list of namespace and readers' --set-json 'birthReaders={"namespace":"powerdns"}'
check "C10 the render refuses a producing namespace that is not a namespace name" \
  refused 'birthReaders: "Power_DNS" is not a namespace name' --set-json 'birthReaders=[{"namespace":"Power_DNS","readers":["a/b"]}]'
check "C10 the render refuses a namespace listed twice" \
  refused 'birthReaders: "powerdns" is listed twice' --set-json 'birthReaders=[{"namespace":"powerdns","readers":["a/b"]},{"namespace":"powerdns","readers":["a/c"]}]'
check "C10 the render refuses an entry without readers" refused 'birthReaders: "powerdns" has no readers' --set-json 'birthReaders=[{"namespace":"powerdns","readers":[]}]'
for c in 'external-dns' 'external-dns/a/b' 'external-dns/*' 'Ext/a' '+/a'; do
  check "C10 the render refuses the reader $c" refused "birthReaders: \"powerdns\": reader \"$c\" is not <namespace>/<Secret name>" --set-json "birthReaders=[{\"namespace\":\"powerdns\",\"readers\":[\"$c\"]}]"
done
check "C10 the render refuses a reader in the producing namespace" \
  refused 'birthReaders: "powerdns": reader "powerdns/a" is in its own namespace' --set-json 'birthReaders=[{"namespace":"powerdns","readers":["powerdns/a"]}]'
check "C10 the render refuses a reader path of two writers" \
  refused 'birthReaders: reader "a/b" is written by "keycloak" and "powerdns": a reader path has one writer' --set-json 'birthReaders=[{"namespace":"keycloak","readers":["a/b"]},{"namespace":"powerdns","readers":["a/b"]}]'

# ── C11 the readers of the evidence binding of bp-machine-operations (INF-160) ──
printf 'path "mounted/data/machine-ops/shared/binding-evidence/*" {\n  capabilities = ["read"]\n}\n' > "$TMP/want-evidence.hcl"
# INF-920: the runner lists, reads and creates the epochs of
# winrm-<namespace>.<machine> in its own service account subtree, named with
# the identity template as the workload policy names it; no update, no delete.
# INF-460: the controller destroys the one version of the enrolment credential
# its run named, after the run; C15 proves who reaches that credential.
IDNS='{{identity.entity.aliases.AUTH_ACCESSOR_KUBERNETES.metadata.service_account_namespace}}'
IDSA='{{identity.entity.aliases.AUTH_ACCESSOR_KUBERNETES.metadata.service_account_name}}'
{ cat "$TMP/want-evidence.hcl"; printf 'path "mounted/data/%s/sa/%s/winrm-*" {\n  capabilities = ["create", "read"]\n}\npath "mounted/metadata/%s/sa/%s/winrm-*" {\n  capabilities = ["list"]\n}\n' "$IDNS" "$IDSA" "$IDNS" "$IDSA"; } > "$TMP/want-runner-nossh.hcl"
{ cat "$TMP/want-runner-nossh.hcl"; printf 'path "ssh/sign/machine-ops" {\n  capabilities = ["update"]\n}\n'; } > "$TMP/want-runner.hcl"
printf 'path "mounted/destroy/machine-ops/sa/+/enrol-*" {\n  capabilities = ["update"]\n}\n' > "$TMP/want-enrol-erase.hcl"
printf 'path "mounted/data/machine-ops/sa/+/+/j1" {\n  capabilities = ["create", "update"]\n}\npath "mounted/metadata/machine-ops/sa/+/+/j1" {\n  capabilities = ["read"]\n}\npath "mounted/destroy/machine-ops/sa/+/+/j1" {\n  capabilities = ["update"]\n}\n' > "$TMP/want-join-write.hcl"
check "C11 policy machine-join-write: write, versions and destroy of the join secrets of enrolled machines, no read of a value, no other path (ADR-0079)" \
  same_policy "$TMP/default.yaml" machine-join-write "$TMP/want-join-write.hcl"
check "C11 role machine-join-tokens binds machine-controller-join-tokens of machine-ops, audience openbao, policy machine-join-write, 15m / 1h (ADR-0079)" \
  same_role "$TMP/default.yaml" machine-join-tokens '{"audience":"openbao","bound_service_account_names":["machine-controller-join-tokens"],"bound_service_account_namespaces":["machine-ops"],"max_ttl":"1h","policies":["machine-join-write"],"ttl":"15m"}'
check "C11 policy machine-evidence-read: read of the evidence binding of machine-ops, nothing else" \
  same_policy "$TMP/default.yaml" machine-evidence-read "$TMP/want-evidence.hcl"
check "C11 policy machine-runner: read of the evidence binding, list, read and create of winrm-* in the caller's own service account subtree (INF-920) and, with ssh/ (INF-410), update at ssh/sign/machine-ops, nothing else" \
  same_policy "$TMP/default.yaml" machine-runner "$TMP/want-runner.hcl"
check "C11 policy machine-enrol-erase: delete of the enrolment credentials one version at a time (update at mounted/destroy/), no read, no other path (INF-460)" \
  same_policy "$TMP/default.yaml" machine-enrol-erase "$TMP/want-enrol-erase.hcl"
check "C11 role machine-runner binds mr-* of machine-ops, audience openbao, policy machine-runner, 15m / 1h" \
  same_role "$TMP/default.yaml" machine-runner '{"audience":"openbao","bound_service_account_names":["mr-*"],"bound_service_account_namespaces":["machine-ops"],"max_ttl":"1h","policies":["machine-runner"],"ttl":"15m"}'
check "C11 role machine-controller binds machine-controller-operations of machine-ops, audience openbao, policies machine-evidence-read and machine-enrol-erase, 15m / 1h" \
  same_role "$TMP/default.yaml" machine-controller '{"audience":"openbao","bound_service_account_names":["machine-controller-operations"],"bound_service_account_namespaces":["machine-ops"],"max_ttl":"1h","policies":["machine-evidence-read","machine-enrol-erase"],"ttl":"15m"}'
# INF-320: the inventory controller reads the one path the hand-over writes for
# reader machine-ops/cloud-credential (C13), read alone; a wider text (list,
# metadata, a sibling or parent path) is not this file and fails the check.
printf 'path "secret/data/openova/apps/machine-ops/cloud-credential/*" {\n  capabilities = ["read"]\n}\n' > "$TMP/want-cloud-credential.hcl"
check "C11 policy machine-cloud-credential-read: read of openova/apps/machine-ops/cloud-credential/*, no list, no metadata, no other path (INF-320)" \
  same_policy "$TMP/default.yaml" machine-cloud-credential-read "$TMP/want-cloud-credential.hcl"
check "C11 role machine-inventory binds machine-controller-inventory of machine-ops, audience openbao, policy machine-cloud-credential-read, 15m / 1h (INF-320)" \
  same_role "$TMP/default.yaml" machine-inventory '{"audience":"openbao","bound_service_account_names":["machine-controller-inventory"],"bound_service_account_namespaces":["machine-ops"],"max_ttl":"1h","policies":["machine-cloud-credential-read"],"ttl":"15m"}'
# ADR-0060: the Job that rewrites the k3s file of a control-plane node reads the
# one path sovereign-ops writes for reader kube-system/etcd-snapshot-key.
printf 'path "secret/data/openova/apps/kube-system/etcd-snapshot-key/*" {\n  capabilities = ["read"]\n}\n' > "$TMP/want-etcd-snapshot-key.hcl"
check "C11 policy etcd-snapshot-key: read of openova/apps/kube-system/etcd-snapshot-key/*, no list, no metadata, no other path (ADR-0060)" \
  same_policy "$TMP/default.yaml" etcd-snapshot-key "$TMP/want-etcd-snapshot-key.hcl"
check "C11 role etcd-snapshot-key binds etcd-snapshot-key of kube-system, audience openbao, policy etcd-snapshot-key, 15m / 1h (ADR-0060)" \
  same_role "$TMP/default.yaml" etcd-snapshot-key '{"audience":"openbao","bound_service_account_names":["etcd-snapshot-key"],"bound_service_account_namespaces":["kube-system"],"max_ttl":"1h","policies":["etcd-snapshot-key"],"ttl":"15m"}'
check "C11 the five policies, the SSH role machine-ops and the four auth roles, once each, in that order" \
  test "$(ops_named "$TMP/default.yaml" /machine-)" = "$(printf 'write sys/policies/acl/machine-runner\nwrite sys/policies/acl/machine-evidence-read\nwrite sys/policies/acl/machine-enrol-erase\nwrite sys/policies/acl/machine-join-write\nwrite sys/policies/acl/machine-cloud-credential-read\nwrite ssh/roles/machine-ops\nwrite auth/kubernetes/role/machine-runner\nwrite auth/kubernetes/role/machine-controller\nwrite auth/kubernetes/role/machine-join-tokens\nwrite auth/kubernetes/role/machine-inventory')"

# ── C12 the SSH role machine-ops and the sign line of machine-runner (INF-410) ──
signers() {  # $1 render -> every policy whose text names ssh/sign/machine-ops, one per line
  local p
  for p in $(desired "$1" manifest | sed -n 's|^write sys/policies/acl/\([^ ]*\).*$|\1|p'); do
    if desired "$1" "sys.policies.acl.$p.json" | jq -j .policy | grep -F 'ssh/sign/machine-ops' >/dev/null; then echo "$p"; fi
  done
}
line_of() { desired "$1" manifest | grep -nxF -- "$2" | cut -d: -f1 || true; }   # $1 render, $2 op -> its line
check "C12 role machine-ops of ssh/: user certificates whose one allowed principal is the caller's service account name (identity template), no default principal, 30m / 1h, permit-pty, no key id of the caller" \
  test "$(desired "$TMP/default.yaml" ssh.roles.machine-ops.json | jq -c -S .)" = '{"allow_user_certificates":true,"allow_user_key_ids":false,"allowed_users":"{{identity.entity.aliases.AUTH_ACCESSOR_KUBERNETES.metadata.service_account_name}}","allowed_users_template":true,"default_extensions":{"permit-pty":""},"default_user":"","key_type":"ca","max_ttl":"1h","ttl":"30m"}'
check "C12 policy machine-runner, and no other policy, names ssh/sign/machine-ops" test "$(signers "$TMP/default.yaml")" = machine-runner
m="$(line_of "$TMP/default.yaml" 'secrets-mount sys/mounts/ssh')"; r="$(line_of "$TMP/default.yaml" 'write ssh/roles/machine-ops')"
check "C12 ssh/ is mounted (op ${m:-none}) before role machine-ops is written (op ${r:-none})" test -n "$m" -a -n "$r" -a "${m:-0}" -lt "${r:-0}"
"${R[@]}" --set engines.ssh=null > "$TMP/nossh.yaml"
check "C12 engines.ssh off: policy machine-runner is the evidence and winrm-* lines alone, no role machine-ops" \
  same_policy "$TMP/nossh.yaml" machine-runner "$TMP/want-runner-nossh.hcl"
check "C12 engines.ssh off: no op names ssh/roles/machine-ops and no policy names ssh/sign/machine-ops" \
  test -s "$TMP/nossh.yaml" -a -z "$(ops_named "$TMP/nossh.yaml" ssh/roles/machine-ops)" -a -z "$(signers "$TMP/nossh.yaml")"

# ── C13 the hand-over's cloud values (SEC-229) ────────────────────────────
blocks_of() {  # $1 render, $2 policy -> one line "<path pattern> <capabilities>" per block
  desired "$1" "sys.policies.acl.$2.json" | jq -r .policy \
    | awk '/^path "/ { p = $2; gsub(/"/, "", p); next } /^  capabilities = / && p != "" { c = $0; sub(/^  capabilities = /, "", c); print p " " c; p = "" }'
}
paths_of() { blocks_of "$1" "$2" | cut -d' ' -f1; }   # $1 render, $2 policy
# covers <pattern> <path>: as OpenBao's glob, a trailing * matches any rest
# (a bare * matches every path) and + is one segment; 2 for a pattern with both
# (not modelled here).
covers() {
  case "$1" in *+*'*' | *+*+*) return 2 ;; *+*) case "$2" in "${1%%+*}"*"${1#*+}") ;; *) return 1 ;; esac
    local mid="${2#"${1%%+*}"}"; mid="${mid%"${1#*+}"}"; case "$mid" in '' | */*) return 1 ;; esac; return 0 ;; *'*') case "$2" in "${1%\*}"*) return 0 ;; esac; return 1 ;; *) [ "$1" = "$2" ] ;; esac
}
# reaches_in <render> <policy> <path>: a block with exactly create, update and
# read covers the path. misses_in: the policy has blocks and none covers the
# path, whatever its capabilities.
reaches_in() {
  local p c rc
  while read -r p c; do
    rc=0; covers "$p" "$3" || rc=$?
    [ "$rc" -eq 2 ] && return 2
    [ "$rc" -eq 0 ] && [ "$c" = '["create", "update", "read"]' ] && return 0
  done < <(blocks_of "$1" "$2")
  return 1
}
misses_in() {
  local p c rc n=0
  while read -r p c; do
    n=$((n + 1)); rc=0; covers "$p" "$3" || rc=$?
    [ "$rc" -eq 1 ] || return 1
  done < <(blocks_of "$1" "$2")
  [ "$n" -gt 0 ]
}
jq -n '{peerTrust: {selfRegion: "hw-a", regions: ([{cloudRegion: "hw-a"}, {cloudRegion: "hw-b"}, {cloudRegion: "hw-c"}] | tojson)}}' > "$TMP/hr3.json"
"${R[@]}" -f "$TMP/hr3.json" > "$TMP/hr-peers.yaml"
"${R[@]}" --set-json 'handoverReaders=[]' > "$TMP/hr-empty.yaml"
"${R[@]}" -f "$TMP/hr3.json" --set-json 'handoverReaders=[]' > "$TMP/hr-peers-empty.yaml"
{ head -n 21 "$TMP/want-sovops.hcl"; cat "$TMP/want-hr.hcl"; printf 'path "identity/oidc/token/openbao-peer-sovereign-ops" {\n  capabilities = ["read"]\n}\n'; tail -n +22 "$TMP/want-sovops.hcl"; } > "$TMP/want-sovops-hr-peers.hcl"
CK=secret/metadata/catalyst/cloud
check "C13 vacuity: + is one segment" \
  test "$(for q in "$CK/a/bootstrap" "$CK/a/b/bootstrap" "$CK//bootstrap" "$CK/a/sovereign"; do covers "$CK/+/bootstrap" "$q" && printf y || printf n; done)" = ynnn
A=secret/data/openova/apps
# One check per cell: each default reader path, in policy sovereign-ops (no
# peers) and in policy sovereign-ops-peer (two peers).
for cell in "$TMP/default.yaml sovereign-ops" "$TMP/hr-peers.yaml sovereign-ops-peer"; do
  r="${cell% *}"; pol="${cell##* }"
  for e in cluster-autoscaler/cloud-credential machine-ops/cloud-credential; do
    ns="${e%%/*}"; n="${e#*/}"
    check "C13 $pol reaches $e/e1" reaches_in "$r" "$pol" "$A/$e/e1"
    check "C13 $pol does not reach $ns/other/e1, another name of the namespace" misses_in "$r" "$pol" "$A/$ns/other/e1"
    check "C13 $pol does not reach $e-x/e1, the name with a suffix" misses_in "$r" "$pol" "$A/$e-x/e1"
    check "C13 $pol does not reach the metadata of $e/e1" misses_in "$r" "$pol" "secret/metadata/openova/apps/$e/e1"
    check "C13 $pol does not reach catalyst-infra/$n/e1, the name in another namespace" misses_in "$r" "$pol" "$A/catalyst-infra/$n/e1"
    check "C13 $pol does not reach acme/$n/e1, the name in an Organization's namespace" misses_in "$r" "$pol" "$A/acme/$n/e1"
  done
done
check "C13 an empty handoverReaders renders policy sovereign-ops as without it, byte for byte" \
  same_policy "$TMP/hr-empty.yaml" sovereign-ops "$TMP/want-sovops.hcl"
check "C13 an empty handoverReaders with peers: policy sovereign-ops as without it, and no peer object of sovereign-ops (policy, identity role, jwt role, key client)" \
  test "$(same_policy "$TMP/hr-peers-empty.yaml" sovereign-ops "$TMP/want-sovops.hcl" && echo y)$(ops_named "$TMP/hr-peers-empty.yaml" sovereign-ops | cut -d' ' -f1,2)$(desired "$TMP/hr-peers-empty.yaml" identity.oidc.key.openbao-peer-push.json | jq -r '.allowed_client_ids | index("openbao-peer-sovereign-ops")')" \
  = "y$(printf 'write sys/policies/acl/sovereign-ops\nwrite auth/kubernetes/role/sovereign-ops')null"
check "C13 no peers: no peer object of sovereign-ops (the default writes its policy and its role alone, without the token line)" \
  test "$(ops_named "$TMP/default.yaml" sovereign-ops)$(paths_of "$TMP/default.yaml" sovereign-ops | grep -c -F identity/oidc)" = "$(printf 'write sys/policies/acl/sovereign-ops\nwrite auth/kubernetes/role/sovereign-ops')0"
check "C13 with peers: policy sovereign-ops also mints identity token openbao-peer-sovereign-ops" \
  same_policy "$TMP/hr-peers.yaml" sovereign-ops "$TMP/want-sovops-hr-peers.hcl"
check "C13 with peers: policy sovereign-ops-peer is the three blocks of handoverReaders and nothing else" \
  same_policy "$TMP/hr-peers.yaml" sovereign-ops-peer "$TMP/want-hr.hcl"
check "C13 with peers: identity role openbao-peer-sovereign-ops on key openbao-peer-push names this region, 15m, and the key allows its client" \
  test "$(desired "$TMP/hr-peers.yaml" identity.oidc.role.openbao-peer-sovereign-ops.json | jq -c -S .)$(desired "$TMP/hr-peers.yaml" identity.oidc.key.openbao-peer-push.json | jq -r '.allowed_client_ids | index("openbao-peer-sovereign-ops") != null')" \
  = '{"client_id":"openbao-peer-sovereign-ops","key":"openbao-peer-push","template":"{\"openova_region\":\"hw-a\"}","ttl":"15m"}true'
for p in hw-b hw-c; do
  check "C13 with peers: role sovereign-ops on jwt-peer-$p accepts that peer's token for policy sovereign-ops-peer alone, 15m / 1h" \
    test "$(desired "$TMP/hr-peers.yaml" "auth.jwt-peer-$p.role.sovereign-ops.json" | jq -c -S .)" \
    = '{"bound_audiences":["openbao-peer-sovereign-ops"],"bound_claims":{"openova_region":"'"$p"'"},"role_type":"jwt","token_max_ttl":"1h","token_policies":["sovereign-ops-peer"],"token_ttl":"15m","user_claim":"sub"}'
done
# ADR-0069: the organization-controller writes the registrar of each
# Organization's realm into every region's OpenBao: its identity token here, a
# role of that one pattern at each peer, and no peer object without peers.
MINT_REGISTRAR='path "identity/oidc/token/openbao-peer-realm-registrar" {\n  capabilities = ["read"]\n}\n'
{ cat "$TMP/want-org.hcl"; printf "$MINT_REGISTRAR"; } > "$TMP/want-org-peers.hcl"
producer_text 'sso-bridge/sa/sso-bridge-reconciler/realm-registrar-*' > "$TMP/want-registrar.hcl"
check "C13 realm-registrar without peers: no peer object of it, and no token" \
  test "$(ops_named "$TMP/default.yaml" realm-registrar)$(grep -c -F 'openbao-peer-realm-registrar' "$TMP/default.yaml")" = 0
check "C13 realm-registrar with peers: policy producer-organization-controller also mints identity token openbao-peer-realm-registrar" \
  same_policy "$TMP/hr-peers.yaml" producer-organization-controller "$TMP/want-org-peers.hcl"
check "C13 realm-registrar with peers: no other policy mints that token" \
  test "$(grep -c -F 'identity/oidc/token/openbao-peer-realm-registrar' "$TMP/hr-peers.yaml")" = 1
check "C13 realm-registrar with peers: policy realm-registrar-peer writes the bridge's realm-registrar-* and reads no value" \
  same_policy "$TMP/hr-peers.yaml" realm-registrar-peer "$TMP/want-registrar.hcl"
check "C13 realm-registrar with peers: the identity role names this region, 15m, and the key allows its client" \
  test "$(desired "$TMP/hr-peers.yaml" identity.oidc.role.openbao-peer-realm-registrar.json | jq -c -S .)$(desired "$TMP/hr-peers.yaml" identity.oidc.key.openbao-peer-push.json | jq -r '.allowed_client_ids | index("openbao-peer-realm-registrar") != null')" \
  = '{"client_id":"openbao-peer-realm-registrar","key":"openbao-peer-push","template":"{\"openova_region\":\"hw-a\"}","ttl":"15m"}true'
for p in hw-b hw-c; do
  check "C13 realm-registrar with peers: role realm-registrar on jwt-peer-$p accepts that peer's token for policy realm-registrar-peer alone, 15m / 1h" \
    test "$(desired "$TMP/hr-peers.yaml" "auth.jwt-peer-$p.role.realm-registrar.json" | jq -c -S .)" \
    = '{"bound_audiences":["openbao-peer-realm-registrar"],"bound_claims":{"openova_region":"'"$p"'"},"role_type":"jwt","token_max_ttl":"1h","token_policies":["realm-registrar-peer"],"token_ttl":"15m","user_claim":"sub"}'
done
# SVC-638: the organization-controller writes a product's Git client into every
# region's OpenBao: its identity token here, a role of those two patterns at each
# peer, no peer object without peers, and nothing at all by default.
"${R[@]}" --set gitClients.enabled=true > "$TMP/git-one.yaml"
"${R[@]}" -f "$TMP/hr3.json" --set gitClients.enabled=true > "$TMP/git-peers.yaml"
check "C13 git-client off by default, one region and three: the text git-client is nowhere in the render, and the producer writes no pattern of it" \
  test "$(cat "$TMP/default.yaml" "$TMP/hr-peers.yaml" | grep -c -F git-client)$(same_policy "$TMP/hr-peers.yaml" producer-organization-controller "$TMP/want-org-peers.hcl" && echo y)" = 0y
check "C13 git-client on, one region: the producer also writes +/sa/+/git-client-* and +/sa/+/git-grant-*" \
  same_policy "$TMP/git-one.yaml" producer-organization-controller "$TMP/want-org-git.hcl"
{ cat "$TMP/want-org-git.hcl"; printf "$MINT_REGISTRAR"; printf 'path "identity/oidc/token/openbao-peer-git-client" {\n  capabilities = ["read"]\n}\n'; } > "$TMP/want-org-git-peers.hcl"
producer_text '+/sa/+/git-client-*' '+/sa/+/git-grant-*' > "$TMP/want-git-client.hcl"
check "C13 git-client on without peers: no peer object of it" test -z "$(ops_named "$TMP/git-one.yaml" git-client)"
check "C13 git-client with peers: policy producer-organization-controller also mints identity token openbao-peer-git-client" \
  same_policy "$TMP/git-peers.yaml" producer-organization-controller "$TMP/want-org-git-peers.hcl"
check "C13 git-client with peers: no other policy mints that token" \
  test "$(grep -c -F 'identity/oidc/token/openbao-peer-git-client' "$TMP/git-peers.yaml")" = 1
check "C13 git-client with peers: policy git-client-peer writes +/sa/+/git-client-* and +/sa/+/git-grant-* and reads no value" \
  same_policy "$TMP/git-peers.yaml" git-client-peer "$TMP/want-git-client.hcl"
check "C13 git-client with peers: the identity role names this region, 15m, and the key allows its client" \
  test "$(desired "$TMP/git-peers.yaml" identity.oidc.role.openbao-peer-git-client.json | jq -c -S .)$(desired "$TMP/git-peers.yaml" identity.oidc.key.openbao-peer-push.json | jq -r '.allowed_client_ids | index("openbao-peer-git-client") != null')" \
  = '{"client_id":"openbao-peer-git-client","key":"openbao-peer-push","template":"{\"openova_region\":\"hw-a\"}","ttl":"15m"}true'
for p in hw-b hw-c; do
  check "C13 git-client with peers: role git-client on jwt-peer-$p accepts that peer's token for policy git-client-peer alone, 15m / 1h" \
    test "$(desired "$TMP/git-peers.yaml" "auth.jwt-peer-$p.role.git-client.json" | jq -c -S .)" \
    = '{"bound_audiences":["openbao-peer-git-client"],"bound_claims":{"openova_region":"'"$p"'"},"role_type":"jwt","token_max_ttl":"1h","token_policies":["git-client-peer"],"token_ttl":"15m","user_claim":"sub"}'
done
check "C13 with peers: the objects of sovereign-ops are its policy, sovereign-ops-peer, its role, the identity role and one role per peer, once each, every policy first" \
  test "$(ops_named "$TMP/hr-peers.yaml" sovereign-ops | cut -d' ' -f1,2)" = "$(printf 'write sys/policies/acl/sovereign-ops\nwrite sys/policies/acl/sovereign-ops-peer\nwrite auth/kubernetes/role/sovereign-ops\nwrite identity/oidc/role/openbao-peer-sovereign-ops\nwrite auth/jwt-peer-hw-b/role/sovereign-ops\nwrite auth/jwt-peer-hw-c/role/sovereign-ops')"
check "C13 the render refuses handoverReaders that is not a list" \
  refused 'handoverReaders must be a list of <reader namespace>/<value name>' --set-json 'handoverReaders={"velero":"a"}'
for c in 'velero' 'velero/a/b' 'velero/*' 'Velero/a' '+/a' '/a' 'velero/'; do
  check "C13 the render refuses the reader path $c" refused "handoverReaders: \"$c\" is not <reader namespace>/<value name>" --set-json "handoverReaders=[\"$c\"]"
done
check "C13 the render refuses a reader path listed twice" \
  refused 'handoverReaders: "velero/a" is listed twice: a reader path has one block' --set-json 'handoverReaders=["velero/a","velero/b","velero/a"]'
# The provider packs' maps. sensitive_var <variables.tf> <name>: a variable
# block of that name with sensitive = true at its own top level (a heredoc
# line is deeper). map_ok <map> <variables.tf> <allowed reader paths>.
sensitive_var() {
  awk -v n="$2" '$0 == "variable \"" n "\" {" { inb = 1; next }
    inb && /^}/ { exit }
    inb && /^  sensitive[ ]*=[ ]*true[ ]*$/ { f = 1 }
    END { exit f ? 0 : 1 }' "$1"
}
map_ok() {
  local i
  yq '.values[].readers[]' "$1" > "$TMP/map-readers" && [ -s "$TMP/map-readers" ] || return 1
  yq '.values[].input' "$1" > "$TMP/map-inputs" && [ -s "$TMP/map-inputs" ] || return 1
  while IFS= read -r i; do grep -q -x -F -- "$i" "$3" || return 1; done < "$TMP/map-readers"
  [ -z "$(sort "$TMP/map-readers" | uniq -d)" ] || return 1
  while IFS= read -r i; do sensitive_var "$2" "$i" || return 1; done < "$TMP/map-inputs"
}
yq '.handoverReaders[]' values.yaml > "$TMP/hr-default"
ROOT="$(cd ../../.. && pwd)"
maps=0
for m in "$ROOT"/infra/providers/*/workspaces/cloud-values.yaml; do
  [ -f "$m" ] || continue
  maps=$((maps + 1)); pack="$(dirname "$(dirname "$m")")"
  check "C13 the map of pack ${pack##*/}: each reader path is a default path of handoverReaders, each input a sensitive variable of its variables.tf, no reader path written twice" \
    map_ok "$m" "$pack/variables.tf" "$TMP/hr-default"
done
check "C13 at least one provider pack holds workspaces/cloud-values.yaml (found $maps)" test "$maps" -gt 0
printf 'variable "k" {\n  type      = string\n  sensitive = true\n}\nvariable "plain" {\n  type        = string\n  description = <<-EOT\n    sensitive = true\n  EOT\n}\n' > "$TMP/vars.tf"
printf 'values:\n  - input: k\n    readers: [machine-ops/cloud-credential]\n' > "$TMP/map-good.yaml"
printf 'values:\n  - input: k\n    readers: [velero/other]\n' > "$TMP/map-outside.yaml"
printf 'values:\n  - input: plain\n    readers: [machine-ops/cloud-credential]\n' > "$TMP/map-plain.yaml"
printf 'values:\n  - input: nope\n    readers: [machine-ops/cloud-credential]\n' > "$TMP/map-undeclared.yaml"
printf 'values:\n  - input: k\n    readers: [machine-ops/cloud-credential]\n  - input: k\n    readers: [machine-ops/cloud-credential]\n' > "$TMP/map-twice.yaml"
check "C13 vacuity: the map checker passes a map of one sensitive input to a default path" map_ok "$TMP/map-good.yaml" "$TMP/vars.tf" "$TMP/hr-default"
map_refused() { ! map_ok "$@"; }
for f in 'outside:a reader path outside the list' 'plain:an input not marked sensitive' 'undeclared:an input the variables do not declare' 'twice:a reader path written by two entries'; do
  check "C13 vacuity: the map checker refuses a map with ${f#*:}" map_refused "$TMP/map-${f%%:*}.yaml" "$TMP/vars.tf" "$TMP/hr-default"
done

# ── C14 who reaches the epochs of a Windows machine's password (INF-920) ──
# The epochs of machine acme/m1 live in the subtree of its runner's service
# account, machine-ops/sa/mr-acme/winrm-acme.m1/ (OpenBao lists the metadata
# path with a trailing /). glob_re <pattern>: an anchored ERE of an OpenBao
# path pattern, + one segment, a trailing * any rest, every other character
# itself. grants <blocks> <namespace> <service account> <path>: the
# capabilities of each block of the file (blocks_of's lines) that covers the
# path once the identity names are those of that caller, one per line.
glob_re() {
  printf '^%s$' "$(printf '%s' "$1" | sed -e 's/[].[^$\\|(){}?]/\\&/g' -e 's|/+/|/[^/]+/|g' -e 's|/+/|/[^/]+/|g' -e 's|^+/|[^/]+/|' -e 's|/+$|/[^/]+|' -e 's/\*$/.*/')"
}
grants() {
  local p c
  while read -r p c; do
    p="${p//"$IDNS"/$2}"; p="${p//"$IDSA"/$3}"
    if [[ "$4" =~ $(glob_re "$p") ]]; then echo "$c"; fi
  done < "$1"
}
for p in $(desired "$TMP/default.yaml" manifest | sed -n 's|^write sys/policies/acl/\([^ ]*\).*$|\1|p'); do
  blocks_of "$TMP/default.yaml" "$p" > "$TMP/pol-$p"
done
E=machine-ops/sa/mr-acme/winrm-acme.m1
D="mounted/data/$E/e1"; M="mounted/metadata/$E/"
reach() { echo "$(grants "$1" "$2" "$3" "$D")$(grants "$1" "$2" "$3" "$M")"; }   # $1 blocks, $2 namespace, $3 service account
readers() {  # $1 namespace, $2 service account -> each policy that would let that caller reach the epochs, whatever its roles
  local f
  for f in "$TMP"/pol-*; do
    if [ -n "$(reach "$f" "$1" "$2")" ]; then echo "${f##*/pol-}"; fi
  done
}
# The roles of the kubernetes mounts, one payload a file; a role without
# bound namespaces binds through a namespace selector and is read here as
# binding every namespace.
for k in $(desired "$TMP/default.yaml" manifest | sed -n 's|^write \(auth/[^ ]*/role/[^ ]*\).*$|\1|p'); do
  desired "$TMP/default.yaml" "$(printf '%s' "$k" | tr '/' '.').json" > "$TMP/role-$(printf '%s' "$k" | tr '/' '.')"
done
policies_of() {  # $1 namespace, $2 service account, $3.. role files -> the policies of each role that binds that caller, one per line
  local ns="$1" sa="$2"; shift 2
  jq -r --arg ns "$ns" --arg sa "$sa" '
    def m($v): . as $g | if $g == "*" then true elif ($g | endswith("*")) then ($v | startswith($g[:-1])) elif ($g | startswith("*")) then ($v | endswith($g[1:])) else $g == $v end;
    select(.bound_service_account_names != null)
    | select(any(.bound_service_account_names[]; m($sa)) and any((.bound_service_account_namespaces // ["*"])[]; m($ns)))
    | (.token_policies // .policies // [])[]' "$@" | sort -u
}
others() {  # $1 namespace, $2 service account, $3 folder of role files -> each policy but machine-runner and workload of the caller's roles that reaches the epochs
  local p
  for p in $(policies_of "$1" "$2" "$3"/role-*); do
    case "$p" in machine-runner | workload) continue ;; esac
    if [ ! -f "$TMP/pol-$p" ] || [ -n "$(reach "$TMP/pol-$p" "$1" "$2")" ]; then echo "$p"; fi
  done
}
check "C14 the runner of acme (machine-ops/mr-acme) creates and reads $D through policy machine-runner, no update, no delete" \
  test "$(grants "$TMP/pol-machine-runner" machine-ops mr-acme "$D")" = '["create", "read"]'
check "C14 the runner of acme lists $M through policy machine-runner, nothing more" \
  test "$(grants "$TMP/pol-machine-runner" machine-ops mr-acme "$M")" = '["list"]'
check "C14 the render holds policy workload ($(wc -l < "$TMP/pol-workload") blocks) and $(find "$TMP" -maxdepth 1 -name 'pol-*' | wc -l) policies in all" \
  test -s "$TMP/pol-workload" -a "$(find "$TMP" -maxdepth 1 -name 'pol-*' | wc -l)" -gt 10
for who in machine-ops/mr-other machine-ops/default acme/mr-acme acme/default; do
  for p in machine-runner workload; do
    check "C14 $who reaches neither $D nor $M through policy $p" test -z "$(reach "$TMP/pol-$p" "${who%/*}" "${who#*/}")"
  done
  check "C14 no other policy of the roles that bind $who lets it reach $D or $M (found: $(others "${who%/*}" "${who#*/}" "$TMP" | tr '\n' ' '))" \
    test -z "$(others "${who%/*}" "${who#*/}" "$TMP")"
done
check "C14 the roles that bind machine-ops/mr-other carry machine-runner and workload alone ($(policies_of machine-ops mr-other "$TMP"/role-* | tr '\n' ' '))" \
  test "$(policies_of machine-ops mr-other "$TMP"/role-* | tr '\n' ' ')" = 'machine-runner workload '
check "C14 vacuity: the roles that bind machine-ops/x-secrets-birth carry secrets-birth, those of acme/mr-acme not machine-runner" \
  test "$(policies_of machine-ops x-secrets-birth "$TMP"/role-* | grep -c -x secrets-birth)|$(policies_of acme mr-acme "$TMP"/role-* | grep -c -x machine-runner)" = '1|0'
# Whatever the roles, the policies that would reach the epochs of a caller
# of machine-ops are exactly these: machine-runner and workload for the
# runner of acme alone, eso-ns and secrets-birth over the caller's whole
# namespace (their roles bind only the ESO reader and the secret births),
# sovereign-admin over every metadata path. A new reader fails here.
check "C14 the policies that reach the epochs for any caller of machine-ops are eso-ns, secrets-birth and sovereign-admin ($(readers machine-ops default | tr '\n' ' '))" \
  test "$(readers machine-ops default | tr '\n' ' ')" = 'eso-ns secrets-birth sovereign-admin '
check "C14 the policies that reach the epochs for the runner of acme add machine-runner and workload ($(readers machine-ops mr-acme | tr '\n' ' '))" \
  test "$(readers machine-ops mr-acme | tr '\n' ' ')" = 'eso-ns machine-runner secrets-birth sovereign-admin workload '
printf '%s\n' 'a/+/c ["read"]' 'p/q.* ["list"]' > "$TMP/fix-glob"
check "C14 vacuity: + is one segment, a trailing * any rest, a dot itself" \
  test "$(grants "$TMP/fix-glob" n s a/b/c)|$(grants "$TMP/fix-glob" n s a/b/d/c)|$(grants "$TMP/fix-glob" n s p/q.r/s)|$(grants "$TMP/fix-glob" n s p/qxr)" = '["read"]||["list"]|'
sed 's|/sa/'"$IDSA"'/\*|/sa/*|' "$TMP/pol-workload" > "$TMP/fix-wide-workload"
check "C14 vacuity: a workload policy widened to the whole sa/ tree lets machine-ops/default read $D" \
  test "$(grants "$TMP/fix-wide-workload" machine-ops default "$D")" = '["read"]'
mkdir -p "$TMP/fix-roles"
for f in "$TMP"/role-*; do
  if jq -e '(.token_policies // .policies // []) | index("eso-ns")' "$f" >/dev/null; then
    jq '.bound_service_account_names = ["*"]' "$f" > "$TMP/fix-roles/${f##*/}"
  else
    cp "$f" "$TMP/fix-roles/"
  fi
done
check "C14 vacuity: the role of eso-ns bound to every service account lets machine-ops/default reach $D through eso-ns" \
  test "$(others machine-ops default "$TMP/fix-roles" | tr '\n' ' ')" = 'eso-ns '
grep -v -F 'winrm-*' "$TMP/pol-machine-runner" > "$TMP/fix-no-grant"
check "C14 vacuity: a runner policy without its grant does not let the runner of acme reach $D or $M" \
  test -s "$TMP/fix-no-grant" -a -z "$(reach "$TMP/fix-no-grant" machine-ops mr-acme)"

# ── C15 who reads, writes and destroys a machine's enrolment credential (INF-460) ──
# The credential of machine m1 of acme lives in the subtree of the runner
# account of acme, machine-ops/sa/mr-acme/enrol-m1/, version 1 at e1. on
# <namespace> <service account> <path> [policy folder]: "<policy>
# <capabilities>" for each policy of the roles that bind that caller and grant
# anything on the path, joined by ";"; a policy the folder does not hold is
# "<policy> missing". holders <namespace> <service account> <path>
# <capability>: whatever the roles, each policy of the render whose grant on
# the path holds the capability.
ED=mounted/data/machine-ops/sa/mr-acme/enrol-m1/e1
EM=mounted/metadata/machine-ops/sa/mr-acme/enrol-m1
EX=mounted/destroy/machine-ops/sa/mr-acme/enrol-m1/e1
on() {
  local p g
  for p in $(policies_of "$1" "$2" "$TMP"/role-*); do
    if [ ! -f "${4:-$TMP}/pol-$p" ]; then echo "$p missing"; continue; fi
    g="$(grants "${4:-$TMP}/pol-$p" "$1" "$2" "$3" | paste -sd ' ' -)"
    if [ -n "$g" ]; then echo "$p $g"; fi
  done | paste -sd ';' -
}
holders() {
  local f
  for f in "$TMP"/pol-*; do
    case "$(grants "$f" "$1" "$2" "$3")" in *"\"$4\""*) echo "${f##*/pol-}" ;; esac
  done | paste -sd ' ' -
}
API=(catalyst-system catalyst-api-cutover-driver)
CTL=(machine-ops machine-controller-operations)
check "C15 the runner of acme (machine-ops/mr-acme) reads $ED through policy workload alone, read and nothing more" \
  test "$(on machine-ops mr-acme "$ED")" = 'workload ["read"]'
check "C15 the runner of acme has no grant on $EM or $EX" \
  test -z "$(on machine-ops mr-acme "$EM")$(on machine-ops mr-acme "$EX")"
for who in machine-ops/mr-other machine-ops/default acme/mr-acme acme/default; do
  check "C15 no policy of the roles that bind $who grants anything on $ED, $EM or $EX" \
    test -z "$(on "${who%/*}" "${who#*/}" "$ED")$(on "${who%/*}" "${who#*/}" "$EM")$(on "${who%/*}" "${who#*/}" "$EX")"
done
check "C15 the catalyst API (${API[0]}/${API[1]}) creates and updates $ED, no read" \
  test "$(on "${API[@]}" "$ED")" = 'producer-catalyst-api ["create", "update"]'
check "C15 the catalyst API reads and deletes $EM and updates $EX, the producer form, to erase what it wrote" \
  test "$(on "${API[@]}" "$EM")|$(on "${API[@]}" "$EX")" = 'producer-catalyst-api ["read", "delete"]|producer-catalyst-api ["update"]'
check "C15 the controller (${CTL[0]}/${CTL[1]}) destroys $EX through policy machine-enrol-erase and has no grant on $ED or $EM" \
  test "$(on "${CTL[@]}" "$EX")|$(on "${CTL[@]}" "$ED")$(on "${CTL[@]}" "$EM")" = 'machine-enrol-erase ["update"]|'
check "C15 whatever the roles, workload is the one policy that reads $ED for the runner of acme ($(holders machine-ops mr-acme "$ED" read)) and none does for machine-ops/default ($(holders machine-ops default "$ED" read))" \
  test "$(holders machine-ops mr-acme "$ED" read)|$(holders machine-ops default "$ED" read)" = 'workload|'
check "C15 whatever the roles, the policies that may destroy $EX are machine-enrol-erase and producer-catalyst-api ($(holders machine-ops mr-acme "$EX" update))" \
  test "$(holders machine-ops mr-acme "$EX" update)" = 'machine-enrol-erase producer-catalyst-api'
# The join secret of the same machine (ADR-0079) is the entry j1 beside it.
JD="${ED%/e1}/j1" JM="$EM/j1" JX="${EX%/e1}/j1"
JOIN=(machine-ops machine-controller-join-tokens)
check "C15 the controller (${JOIN[0]}/${JOIN[1]}) writes $JD without reading it, reads $JM and destroys $JX, through policy machine-join-write alone" \
  test "$(on "${JOIN[@]}" "$JD")|$(on "${JOIN[@]}" "$JM")|$(on "${JOIN[@]}" "$JX")" = 'machine-join-write ["create", "update"]|machine-join-write ["read"]|machine-join-write ["update"]'
check "C15 that controller has no grant on the enrolment credential itself" \
  test -z "$(on "${JOIN[@]}" "$ED")$(on "${JOIN[@]}" "$EM")$(on "${JOIN[@]}" "$EX")"
check "C15 the runner of acme reads $JD, the one of another namespace has no grant on it" \
  test "$(on machine-ops mr-acme "$JD")|$(on machine-ops mr-other "$JD")" = 'workload ["read"]|'
fixture15() {  # $1 name, $2 policy, $3.. command that turns the policy's blocks (stdin) into the fixture's -> a policy folder
  local d="$TMP/fix15-$1" p="$2"; shift 2
  mkdir -p "$d"; cp "$TMP"/pol-* "$d/"
  "$@" < "$TMP/pol-$p" > "$d/pol-$p"
  if cmp -s "$TMP/pol-$p" "$d/pol-$p"; then echo "fixture $d left pol-$p as it was" >&2; return 1; fi
}
fixture15 nosa workload grep -v -F "/sa/$IDSA/"
fixture15 widesa workload sed 's|/sa/'"$IDSA"'/\*|/sa/*|'
fixture15 runner5 machine-runner sed '$a mounted/data/machine-ops/sa/+/enrol-* ["read"]'
fixture15 apiread producer-catalyst-api sed 's|^\(mounted/data/machine-ops/sa/+/enrol-\*\) \["create", "update"\]$|\1 ["create", "update", "read"]|'
fixture15 apinone producer-catalyst-api grep -v -F 'machine-ops/sa/+/enrol-*'
fixture15 eraseread machine-enrol-erase sed '$a mounted/data/machine-ops/sa/+/enrol-* ["read"]'
fixture15 erasenone machine-enrol-erase sed '/enrol-\*/d'
fixture15 joinread machine-join-write sed '$a mounted/data/machine-ops/sa/+/+/j1 ["read"]'
check "C15 vacuity: a join policy widened to a data read lets its controller read $JD" \
  test "$(on "${JOIN[@]}" "$JD" "$TMP/fix15-joinread")" = 'machine-join-write ["create", "update"] ["read"]'
check "C15 vacuity: a workload policy without its sa/ grant leaves the runner of acme nothing on $ED" \
  test -z "$(on machine-ops mr-acme "$ED" "$TMP/fix15-nosa")"
check "C15 vacuity: a workload policy widened to the whole sa/ tree lets machine-ops/mr-other read $ED" \
  test "$(on machine-ops mr-other "$ED" "$TMP/fix15-widesa")" = 'workload ["read"]'
check "C15 vacuity: a runner policy with a read of every enrol-* of every runner account lets machine-ops/mr-other read $ED" \
  test "$(on machine-ops mr-other "$ED" "$TMP/fix15-runner5")" = 'machine-runner ["read"]'
check "C15 vacuity: a producer policy with read on enrol-* lets the catalyst API read $ED" \
  test "$(on "${API[@]}" "$ED" "$TMP/fix15-apiread")" = 'producer-catalyst-api ["create", "update", "read"]'
check "C15 vacuity: a producer policy without its enrol-* grant leaves the catalyst API nothing on $ED" \
  test -z "$(on "${API[@]}" "$ED" "$TMP/fix15-apinone")"
check "C15 vacuity: an erase policy widened to a data read lets the controller read $ED" \
  test "$(on "${CTL[@]}" "$ED" "$TMP/fix15-eraseread")" = 'machine-enrol-erase ["read"]'
check "C15 vacuity: an erase policy without its grant leaves the controller nothing on $EX" \
  test -z "$(on "${CTL[@]}" "$EX" "$TMP/fix15-erasenone")"

# ── C16 a product keeps what a person allowed it at the Git server (ACC-640) ──
# writes_of: each block of a policy on the mount mounted/ that grants more than
# a read. The product's one write is an update of git-grant-* of its own
# account: with a create it could make a place for itself, with metadata it could
# remove or bring back one, and on any other path it could change a secret the
# platform wrote.
writes_of() { grep -E '^mounted/' "$1" | grep -v -F -x -e "$(printf '%s ["read"]' "mounted/data/$IDNS/sa/$IDSA/*")" -e "$(printf '%s ["read"]' "mounted/data/$IDNS/shared/*")" -e "$(printf '%s ["read"]' "mounted/data/+/sa/+/for/$IDNS/$IDSA/*")"; }
GRANT="mounted/data/$IDNS/sa/$IDSA/git-grant-*"
WL="$TMP/pol-workload"
P="git-grant-board/person-1"
check "C16 the one block of policy workload on mounted/ that is more than a read is git-grant-* of the caller's own account, read and update ($(writes_of "$WL" | tr '\n' ' '))" \
  test "$(writes_of "$WL")" = "$GRANT [\"read\", \"update\"]"
for f in default hr-peers; do
  check "C16 $f: exactly one policy of the workload roles names git-grant, one time" \
    test "$(blocks_of "$TMP/$f.yaml" workload | grep -c git-grant)" = 1
done
check "C16 board of acme may read and update its own $P" \
  test "$(grants "$WL" acme board "mounted/data/acme/sa/board/$P" | LC_ALL=C sort -u | tr '\n' ' ')" = '["read", "update"] ["read"] '
for other in "acme chat" "acme default" "globex board"; do
  check "C16 $other reaches nothing of the grants of board of acme" \
    test -z "$(grants "$WL" ${other% *} ${other#* } "mounted/data/acme/sa/board/$P")"
done
for path in "data/acme/sa/board/git-client-board/person-1" "data/acme/sa/board/oidc-client/e1" "data/acme/sa/board/git-grant/x"; do
  check "C16 board of acme only reads $path" test "$(grants "$WL" acme board "mounted/$path")" = '["read"]'
done
check "C16 board of acme only reads what its Organization shares" \
  test "$(grants "$WL" acme board "mounted/data/acme/shared/git-grant-board/person-1")" = '["read"]'
for verb in metadata delete undelete destroy; do
  check "C16 board of acme has nothing on $verb/ of a grant" \
    test -z "$(grants "$WL" acme board "mounted/$verb/acme/sa/board/$P")"
done
fixture16() { sed "$2" "$WL" > "$TMP/fix16-$1"; }
fixture16 create '/git-grant-/s|"update"|"create", "update"|'
fixture16 own 's|/git-grant-\*|/*|'
fixture16 all 's|/sa/'"$IDSA"'/git-grant-\*|/sa/*|'
fixture16 none '/git-grant-/d'
for fix in create own all none; do
  check "C16 vacuity: the fixture $fix differs from the policy" test "$(cmp -s "$WL" "$TMP/fix16-$fix"; echo $?)" = 1
  check "C16 vacuity: a workload policy changed to $fix is refused by the first check" \
    test "$(writes_of "$TMP/fix16-$fix")" != "$GRANT [\"read\", \"update\"]"
done

if [ "$FAIL" -ne 0 ]; then echo "FAIL: bp-openbao declarative config render"; exit 1; fi
echo "PASS: bp-openbao declarative config — every legacy policy/role in the desired state, the self-initialisation writes only config-admin, the producer identities, the hand-over identity sovereign-ops, the seed Jobs that write through to their readers, the SSH role of the runner Jobs"
