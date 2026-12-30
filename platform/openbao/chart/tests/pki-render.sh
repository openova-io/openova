#!/usr/bin/env bash
# bp-openbao — the internal PKI (SEC-250), rendered as a Sovereign renders it.
#
# bp-openbao is rendered with the values of kit slot 08 after Flux's post-build
# substitution with tests/fixtures/variables/today.env (one region),
# two-region-primary.env and two-region-secondary.env (each laid over
# today.env), and bp-cert-manager-issuers into the namespace of kit slot 02a.
#
#   P1  primary (one region, and the primary of two): the desired state mounts
#       pki/ (largest lifetime 8760h) and pki-root/ (87600h) before it writes
#       the roles internal-server and mesh of pki/, with the payloads of the
#       design; policies pki-sign-internal and pki-bootstrap, word for word,
#       before the auth roles cert-manager-pki (cert-manager/cert-manager,
#       audience openbao) and pki-bootstrap (openbao/openbao-pki-bootstrap,
#       audience openbao) that name them; the reconciler's grant gains exactly
#       sys/mounts/pki, sys/mounts/pki-partner, sys/mounts/pki-root, pki/roles/*
#       and pki-partner/roles/*. In every region pki-partner/ (8760h), the mount
#       of partner client certificates only (PRD-504), is mounted before its one
#       role, and the shared pki/ holds no partner role.
#   P2  secondary: pki/, its two roles, policy pki-sign-internal and role
#       cert-manager-pki with the same payloads (the role alone waits, in every
#       secondary and in no primary, until pki/ serves its default issuer: a
#       request made earlier waits instead of being refused), and nothing that needs the
#       primary region's OpenBao: no line of the render names pki-root, and
#       the Job and policy pki-bootstrap there (SEC-310) hold no PKI step or
#       grant: the policy is the SSH authority's grant alone.
#   P3  pki off and engines.ssh off: no op, policy line or Job of the PKI;
#       chart defaults (pki off, engines.ssh on): no PKI op or grant, and the
#       Job's script names no PKI mount; with
#       the PKI on, a region role other than primary or secondary fails the
#       render, and so does an empty one (it is never read as primary).
#   P4  the Job (primary): one Job openbao-pki-bootstrap-<10 hex>, service
#       account openbao-pki-bootstrap (the one role pki-bootstrap binds), a
#       token for audience openbao, the OpenBao server image, the domain and
#       region of the fixture; another domain gives another name, the same
#       inputs the same name; it is deleted as soon as it finishes
#       (ttlSecondsAfterFinished 0) and is no Helm hook (SEC-163).
#   P5  the Job's script, run against a stand-in for the bao command: on an
#       empty store it makes the root, then the intermediate, signs it with
#       the root and sets exactly the signed certificate, then the same for the
#       partner intermediate of pki-partner/; a second run writes nothing; a
#       store with a root gets only the two intermediates, a store with the root
#       and pki/ only the partner intermediate; a listing
#       refused, a listing that answers anything but the empty answer of the
#       OpenBao 2.7.2 command and a login refused are each asked again without
#       an end (80 tries, longer than the 600 seconds after which the Job once
#       gave up), each try says what it waits for, and nothing is written; a
#       login or a listing refused twice (a sealed store) and then answered
#       goes on in the same container; an empty domain ends it with an error
#       and no write. The stand-in answers an empty list as
#       `bao list` does (internal/command/list.go: exit 2 and the line
#       "No value found at <path>", the path without its trailing slash).
#       Policy pki-bootstrap grants exactly the paths the script writes (the
#       list of issuers/ is served without a token check, builtin/logical/
#       pki/backend.go), with no glob, and none of generate/exported or
#       cross-sign.
#   P13 SEC-330: every run ends with the listener's CA as issuer
#       openbao-listener of pki/: a first run, a run after one that ended
#       between the import and the name, a run after the CA was renewed, and a
#       bundle of two certificates, of which the one that verifies the TLS
#       listener gets the name; the run after each writes nothing.
#   P6  bp-cert-manager-issuers: ClusterIssuers openbao-internal
#       (pki/sign/internal-server) and sovereign-mesh-ca (pki/sign/mesh) on
#       the region's OpenBao, role cert-manager-pki, service account
#       cert-manager with the extra audience openbao; a Role in the release
#       namespace lets cert-manager ask for that token, and nothing more.
#   P7  cert-manager's login: the token cert-manager asks for each issuer
#       (audiences vault://<issuer> and those of serviceAccountRef.audiences)
#       is judged against role cert-manager-pki of each region by the rule of
#       the Kubernetes auth of OpenBao 2.7.2 (the image the chart pins;
#       internal/builtin/credential/kubernetes/path_login.go): the service
#       account and namespace must be bound, and a role with an audience
#       takes only a token that carries it (the token's claim is checked and
#       the token review asks for that audience). Both issuers log in in both
#       regions; the same token without the audience openbao is refused, and
#       so is a token of another service account or namespace. The policy
#       lets each issuer's path sign, at a role the desired state writes. (The
#       rule is applied here; no OpenBao or API server runs.)
#   P8  the keys cert-manager makes (v1.16.5, the release platform/cert-manager
#       pins; pkg/util/pki/generate.go: a Certificate that names no key gets
#       RSA 2048, ECDSA defaults to P-256) are signed by roles internal-server
#       and mesh of each region by the rule of OpenBao 2.7.2
#       (internal/builtin/logical/pki/cert_util.go, the key check of a CSR):
#       key_type any takes RSA of at least 2048 bits, EC of at least P-224 and
#       Ed25519; any other key_type takes only its own type. An RSA key of
#       1024 bits is refused, and so is cert-manager's default key at a role
#       of key_type ec. (The rule is applied here; no OpenBao runs.)
#   P9  the SSH authority (SEC-310), in the primary, the secondary and with
#       chart defaults: mount ssh/ ({"type":"ssh"}) before role node-admin
#       (user certificates for user catalyst, 30m, at most 1h, permit-pty),
#       role pki-bootstrap after its policy, the reconciler's grant on ssh/
#       exactly sys/mounts/ssh and ssh/roles/* (never ssh/config/ca), one Job;
#       engines.ssh off: no line names ssh; kubernetesAuth off: no Job. The
#       secondary's script against the stand-in: on an empty ssh/ it writes
#       ssh/config/ca generate_signing_key=true once and calls no PKI path; a
#       second run writes nothing; a read refused (403), a mount not there
#       (404, "No value found"), a 502 quoting the empty answer, the empty
#       answer with exit 1, and a 400 with another error are each asked again
#       with no write; a read refused twice and then answered goes on. The stand-in answers an empty ssh/ as bao 2.7.2
#       does: exit 2, "Code: 400. Errors:" and "* no default issuer currently
#       configured" (internal/builtin/logical/ssh/storage.go fetchDefaultIssuer,
#       api/response.go ResponseError, internal/command/read.go). Policy
#       pki-bootstrap of the secondary grants exactly the paths the script
#       reads and writes, each with the capability it uses.
#   P10 a secondary region's intermediates, signed by the primary (SEC-252),
#       with the regions named by id. The primary: per peer, mount
#       jwt-pki-<peer> before its config (jwks_url the peer's keys over
#       bao-<peer>.<domain>, bound_issuer the peer's cluster issuer), policy
#       pki-sign-intermediate-<peer> before role pki-sign (audience
#       openbao-pki, claim openova_region=<peer>, 5m, one use), the policy
#       signing only the peer's two names for 8760h; no identity role
#       openbao-pki. The secondary: identity role openbao-pki (5m, its region),
#       the client id on the key, policy pki-bootstrap exact (its two mounts'
#       intermediate paths, the token read, ssh/), no jwt-pki or pki-root op,
#       PRIMARY_ADDR https://bao-primary.<domain>. With no pki.domain, or a
#       primary that is not a peer, neither side has any of it. Its script against the
#       stand-in: CSR here, login at the primary with the identity token and
#       no token, the root signs with the one-use token, set-signed here, for
#       both mounts (pki/ with the root's own certificate behind it), the SSH authority made before the first try; a second run
#       writes nothing; a login refused throughout or a primary without its
#       root is tried on without an end with no set-signed, the last error
#       in the log once a minute, on one request; a container started again on
#       the same work folder uses the request it left; an expired token of this
#       region is renewed; a login refused twice is retried and succeeds.
#   P12 a secondary whose names no certificate covers yet: the wait at the
#       primary ends when the parent of the Sovereign has set the issuers,
#       also when this region's token ended meanwhile; nothing is set twice.
#   P11 a login at the primary that answers no token is a refusal: the Job
#       never asks the root to sign without the token of one use (SEC-252).
#
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>` under the yq of
# the release (v4.44.3); only plain selections and index access are used.
set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
repo="$(cd "$chart_dir/../../.." && pwd)"
issuers_chart="$repo/platform/cert-manager-issuers/chart"
kit="$repo/clusters/_template/bootstrap-kit"
vars="$repo/tests/fixtures/variables"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
FAIL=0
fail() { echo "  FAIL  $1"; FAIL=1; }
pass() { echo "  ok    $1"; }
die() { echo "FAIL: $1" >&2; exit 1; }
# With no Chart.lock, helm dependency build resolves from the repository URL and
# writes one; a later plain build then needs that repository in repositories.yaml.
# So a lock this build wrote is removed again, and the chart is left as found.
for c in "$chart_dir" "$issuers_chart"; do
  if ! ls "$c"/charts/*.tgz >/dev/null 2>&1; then
    had_lock=0; [ ! -e "$c/Chart.lock" ] || had_lock=1
    helm dependency build "$c" >/dev/null
    [ "$had_lock" = 1 ] || rm -f "$c/Chart.lock"
  fi
done

# flux_subst (as tests/kit-probes-present.sh): ${NAME}, ${NAME:=d} and ${NAME:-d}
# substituted as Flux's post-build step does.
flux_subst() {
  local s name value re='[$][{]([A-Za-z_][A-Za-z0-9_]*)(:[-=]([^${}]*))?[}]'
  s="$(cat)"
  while [[ $s =~ $re ]]; do
    name="${BASH_REMATCH[1]}"
    value="${!name-}"
    [ -n "$value" ] || value="${BASH_REMATCH[3]}"
    s="${s/"${BASH_REMATCH[0]}"/"$value"}"
  done
  printf '%s\n' "$s"
}
# fixture <name> <file>...: the value of NAME in the variables files (a later file wins).
fixture() {
  local name="$1" v="" f line
  shift
  for f in "$@"; do
    while IFS= read -r line; do
      case "$line" in "$name="*) v="${line#*=}" ;; esac
    done < "$f"
  done
  printf '%s' "$v"
}
# kit_render <label> <variables file>...: slot 08 substituted, then the chart with its values.
kit_render() {
  local label="$1" d="$tmp/$1" f line
  shift
  mkdir -p "$d"
  (
    for f in "$@"; do
      while IFS= read -r line; do
        case "$line" in '' | '#'*) continue ;; esac
        export "${line%%=*}=${line#*=}"
      done < "$f"
    done
    flux_subst < "$kit/08-openbao.yaml" > "$d/slot.yaml"
  )
  yq ea -N 'select(.kind == "HelmRelease" and .metadata.name == "bp-openbao") | .spec.values' "$d/slot.yaml" > "$d/values.yaml"
  helm template openbao "$chart_dir" --namespace openbao -f "$d/values.yaml" > "$d/render.yaml"
  desired "$d"
}
# desired <dir>: <dir>/manifest (the ordered ops) and <dir>/p/<key> (each payload) of ConfigMap openbao-config-desired.
desired() {
  local d="$1" k
  yq ea -N 'select(.kind == "ConfigMap" and .metadata.name == "openbao-config-desired")' "$d/render.yaml" > "$d/desired.yaml"
  yq '.data.manifest' "$d/desired.yaml" > "$d/manifest"
  mkdir -p "$d/p"
  while read -r k; do
    K="$k" yq '.data[strenv(K)]' "$d/desired.yaml" > "$d/p/$k"
  done < <(yq '.data | keys | .[]' "$d/desired.yaml")
}
# same <label> <file> <expected JSON>: the payload equals the expected value, key order aside.
same() {
  local got want
  got="$(jq -S -c . "$2" 2>/dev/null || echo "<no payload>")"
  want="$(jq -S -c . <<<"$3")"
  if [ "$got" = "$want" ]; then pass "$1"; else fail "$1: got $got, want $want"; fi
}
policy_of() { jq -r .policy "$1/p/sys.policies.acl.$2.json" 2>/dev/null || echo "<no policy $2>"; }
line_of() { grep -nxF "$2" "$1/manifest" | cut -d: -f1 || true; }
before() {
  local a b
  a="$(line_of "$1" "$2")"; b="$(line_of "$1" "$3")"
  if [ -n "$a" ] && [ -n "$b" ] && [ "$a" -lt "$b" ]; then pass "$4"; else fail "$4: '$2' at line ${a:-none}, '$3' at line ${b:-none}"; fi
}

today="$vars/today.env"
kit_render primary "$today"
# SEC-252: the two-region sets name their regions by id (cloudRegion), as the provisioner writes them.
# This overlay takes the ids away: primary2 and secondary are the regions without cross-region signing.
printf '%s\n' 'SOVEREIGN_REGIONS_JSON=[{"primary":true,"region":"region-a"},{"primary":false,"region":"region-b"}]' > "$tmp/unnamed.env"
kit_render primary2 "$today" "$vars/two-region-primary.env" "$tmp/unnamed.env"
kit_render secondary "$today" "$vars/two-region-secondary.env" "$tmp/unnamed.env"
domain="$(fixture SOVEREIGN_FQDN "$today")"
region="$(fixture SOVEREIGN_REGION_CANONICAL_LABEL "$today")"
[ -n "$domain" ] && [ -n "$region" ] || die "today.env names no SOVEREIGN_FQDN or SOVEREIGN_REGION_CANONICAL_LABEL"
kit_render primary2p "$today" "$vars/two-region-primary.env"
kit_render secondary2p "$today" "$vars/two-region-secondary.env"

INTERNAL='{"allowed_domains":["svc.cluster.local","cluster.local"],"allow_subdomains":true,"server_flag":true,"client_flag":true,"max_ttl":"720h","key_type":"any","require_cn":false}'
MESH='{"allow_any_name":true,"server_flag":true,"client_flag":true,"max_ttl":"2160h","key_type":"any","require_cn":false}'
CM_ROLE='{"bound_service_account_names":["cert-manager"],"bound_service_account_namespaces":["cert-manager"],"policies":["pki-sign-internal"],"ttl":"15m","max_ttl":"1h","audience":"openbao"}'
SIGN_POLICY='path "pki/sign/internal-server" {
  capabilities = ["create", "update"]
}
path "pki/sign/mesh" {
  capabilities = ["create", "update"]
}'
BOOT_PATHS="pki-root/root/generate/internal pki-root/root/sign-intermediate pki/intermediate/generate/internal pki/intermediate/set-signed pki-partner/intermediate/generate/internal pki-partner/intermediate/set-signed"
BOOT_POLICY=""
for p in $BOOT_PATHS; do
  BOOT_POLICY+="path \"$p\" {"$'\n''  capabilities = ["create", "update"]'$'\n''}'$'\n'
done
# SEC-310: with engines.ssh (on in the chart) the Job also makes the region's SSH authority.
SSH_BOOT_POLICY='path "ssh/config/ca" {
  capabilities = ["create", "update", "read"]
}'
# SEC-330: with pki/ (primary or remote) the Job also imports the listener CA into pki/ and names it.
LISTENER_POLICY='path "pki/issuers/import/cert" {
  capabilities = ["create", "update"]
}
path "pki/issuer/+" {
  capabilities = ["read", "update"]
}
'
BOOT_POLICY+="$LISTENER_POLICY$SSH_BOOT_POLICY"
# issuer_path: a named issuer of pki/ (pki/issuer/<id or name>) read as the policy's one-segment rule.
issuer_path() { sed -E 's#^(.* )?pki/issuer/[^/ ]+$#\1pki/issuer/+#'; }
# grants <policy text> <path> <capability>: "yes" when a rule of the policy grants the capability on
# the path, by OpenBao's matching of a policy path: exact, `+` one segment, a trailing `*` any rest.
grants() {
  local line p="" re
  while IFS= read -r line; do
    case "$line" in
      'path "'*'" {') p="${line#path \"}"; p="${p%\" \{}" ;;
      *capabilities*)
        re="${p//./\\.}"; re="${re//+/[^/]+}"
        [[ $re != *'*' ]] || re="${re%\*}.*"
        if [[ $2 =~ ^${re}$ ]] && [[ $line == *"\"$3\""* ]]; then echo yes; return; fi ;;
    esac
  done <<<"$1"
  echo no
}
common() {
  local d="$tmp/$1"
  same "$1: mount pki/" "$d/p/sys.mounts.pki.json" '{"type":"pki","config":{"max_lease_ttl":"8760h"}}'
  same "$1: mount pki-partner/" "$d/p/sys.mounts.pki-partner.json" '{"type":"pki","config":{"max_lease_ttl":"8760h"}}'
  before "$d" "secrets-mount sys/mounts/pki-partner" "write pki-partner/roles/fingate-partner" "$1: pki-partner/ is mounted before its role"
  before "$d" "secrets-mount sys/mounts/pki-partner" "write pki-partner/roles/fingate-server" "$1: pki-partner/ is mounted before its serving role"
  [ ! -e "$d/p/pki.roles.fingate-partner.json" ] && pass "$1: no partner role on the shared pki/" || fail "$1: pki/ holds the role fingate-partner"
  same "$1: role internal-server" "$d/p/pki.roles.internal-server.json" "$INTERNAL"
  same "$1: role mesh" "$d/p/pki.roles.mesh.json" "$MESH"
  same "$1: auth role cert-manager-pki" "$d/p/auth.kubernetes.role.cert-manager-pki.json" "$CM_ROLE"
  [ "$(policy_of "$d" pki-sign-internal)" = "$SIGN_POLICY" ] && pass "$1: policy pki-sign-internal" || fail "$1: policy pki-sign-internal is: $(policy_of "$d" pki-sign-internal)"
  before "$d" "secrets-mount sys/mounts/pki" "write pki/roles/internal-server" "$1: pki/ is mounted before its roles"
  before "$d" "write sys/policies/acl/pki-sign-internal" "write auth/kubernetes/role/cert-manager-pki${2:+ $2}" "$1: policy pki-sign-internal before role cert-manager-pki"
}
# The one read of pki/ that answers 200 only when a signed authority is the default issuer, at the
# address the reconciler itself dials (these renders keep the listener stage plain).
CA_SERVED="http://openbao.openbao.svc.cluster.local:8200/v1/pki/issuer/default/pem"
# waits_for_authority <render> <yes|no>: the manifest lines that name role cert-manager-pki or the
# authority's address are exactly one: the role's, with that address as its probe or without any.
waits_for_authority() {
  local got want="write auth/kubernetes/role/cert-manager-pki"
  [ "$2" = no ] || want+=" $CA_SERVED"
  got="$(grep -E 'role/cert-manager-pki|/v1/pki/' "$tmp/$1/manifest" || true)"
  [ "$got" = "$want" ] && pass "$1: role cert-manager-pki waits for the signed authority: $2" || fail "$1: role cert-manager-pki, waits=$2, is: $got"
}

echo "[bp-openbao] P1: the desired state of the primary region"
for r in primary primary2; do
  d="$tmp/$r"
  common "$r"
  same "$r: mount pki-root/" "$d/p/sys.mounts.pki-root.json" '{"type":"pki","config":{"max_lease_ttl":"87600h"}}'
  same "$r: auth role pki-bootstrap" "$d/p/auth.kubernetes.role.pki-bootstrap.json" '{"bound_service_account_names":["openbao-pki-bootstrap"],"bound_service_account_namespaces":["openbao"],"policies":["pki-bootstrap"],"ttl":"15m","max_ttl":"1h","audience":"openbao"}'
  [ "$(policy_of "$d" pki-bootstrap)" = "$BOOT_POLICY" ] && pass "$r: policy pki-bootstrap" || fail "$r: policy pki-bootstrap is: $(policy_of "$d" pki-bootstrap)"
  got=""
  for f in pki/intermediate/generate/exported pki/intermediate/cross-sign pki/issuers/generate/intermediate/exported \
    pki-root/root/generate/exported pki-root/issuers/generate/root/exported pki-root/intermediate/cross-sign pki-root/root/sign-self-issued; do
    for c in create update; do
      [ "$(grants "$(policy_of "$d" pki-bootstrap)" "$f" "$c")" = no ] || got+=" $c:$f"
    done
  done
  [ -z "$got" ] && pass "$r: policy pki-bootstrap grants no generate/exported and no cross-sign" || fail "$r: policy pki-bootstrap grants$got"
  before "$d" "secrets-mount sys/mounts/pki-root" "write pki/roles/internal-server" "$r: pki-root/ is mounted before the roles of pki/"
  before "$d" "write sys/policies/acl/pki-bootstrap" "write auth/kubernetes/role/pki-bootstrap" "$r: policy pki-bootstrap before role pki-bootstrap"
  got="$(policy_of "$d" openbao-config-admin | grep -F pki || true)"
  want='path "sys/mounts/pki" { capabilities = ["create", "update"] }
path "sys/mounts/pki-partner" { capabilities = ["create", "update"] }
path "sys/mounts/pki-root" { capabilities = ["create", "update"] }
path "pki/roles/*" { capabilities = ["create", "update", "read"] }
path "pki-partner/roles/*" { capabilities = ["create", "update", "read"] }'
  [ "$got" = "$want" ] && pass "$r: the reconciler's grant on the PKI is the three mounts and the roles of pki/ and pki-partner/" || fail "$r: the reconciler's grant on the PKI is: $got"
done

echo "[bp-openbao] P2: the secondary region renders nothing that needs the primary"
common secondary "$CA_SERVED"
n="$(grep -c 'pki-root' "$tmp/secondary/render.yaml" || true)"
[ "$n" = 0 ] && pass "secondary: no line names pki-root" || fail "secondary: $n lines name pki-root"
[ "$(policy_of "$tmp/secondary" pki-bootstrap)" = "$SSH_BOOT_POLICY" ] && pass "secondary: policy pki-bootstrap is the SSH authority's grant alone" \
  || fail "secondary: policy pki-bootstrap is: $(policy_of "$tmp/secondary" pki-bootstrap)"
script_of() { yq ea -N 'select(.kind == "ConfigMap" and .metadata.name == "openbao-pki-bootstrap-script") | .data["bootstrap.sh"]' "$1/render.yaml"; }
script_of "$tmp/secondary" > "$tmp/secondary/bootstrap.sh"
n="$(grep -cE 'pki/|pki-root/|pki-partner/|DOMAIN' "$tmp/secondary/bootstrap.sh" || true)"
grep -qF 'ssh/config/ca' "$tmp/secondary/bootstrap.sh" && [ "$n" = 0 ] && pass "secondary: the Job's script makes the SSH authority and names no PKI mount" \
  || fail "secondary: the Job's script names a PKI mount $n times or holds no SSH step"

echo "[bp-openbao] P3: off in the chart; the region role is checked"
mkdir -p "$tmp/off" "$tmp/def"
helm template openbao "$chart_dir" --namespace openbao --set engines.ssh=null > "$tmp/off/render.yaml"
desired "$tmp/off"
n="$(grep -c pki "$tmp/off/manifest" || true)"; m="$(policy_of "$tmp/off" openbao-config-admin | grep -c pki || true)"
j="$(yq ea '[select(.kind == "Job" and .metadata.name != "openbao-listener-ca")] | length' "$tmp/off/render.yaml")"
[ "$n" = 0 ] && [ "$m" = 0 ] && [ "$j" = 0 ] && pass "pki and engines.ssh off: no PKI op, grant or Job" || fail "pki and engines.ssh off: $n PKI ops, $m grant lines, $j Jobs"
helm template openbao "$chart_dir" --namespace openbao > "$tmp/def/render.yaml"
desired "$tmp/def"
n="$(grep -vF pki-bootstrap "$tmp/def/manifest" | grep -c pki || true)"; m="$(policy_of "$tmp/def" openbao-config-admin | grep -c pki || true)"
script_of "$tmp/def" > "$tmp/def/bootstrap.sh"
s="$(grep -cE 'pki/|pki-root/|pki-partner/|DOMAIN' "$tmp/def/bootstrap.sh" || true)"
grep -qF 'ssh/config/ca' "$tmp/def/bootstrap.sh" && [ -s "$tmp/def/manifest" ] && [ "$n" = 0 ] && [ "$m" = 0 ] && [ "$s" = 0 ] \
  && [ "$(policy_of "$tmp/def" pki-bootstrap)" = "$SSH_BOOT_POLICY" ] \
  && pass "defaults: no PKI op or grant; the Job and policy pki-bootstrap hold only the SSH authority" \
  || fail "defaults: $n PKI ops, $m grant lines, $s PKI lines in the Job's script; policy pki-bootstrap: $(policy_of "$tmp/def" pki-bootstrap)"
if helm template openbao "$chart_dir" --set pki.enabled=true --set pki.regionRole=tertiary > /dev/null 2> "$tmp/role.err"; then
  fail "regionRole tertiary renders"
elif grep -qF 'pki.regionRole: "tertiary" is neither primary nor secondary' "$tmp/role.err"; then
  pass "regionRole tertiary fails the render with its message"
else
  fail "regionRole tertiary fails with another message: $(cat "$tmp/role.err")"
fi
if helm template openbao "$chart_dir" --set pki.enabled=true --set pki.regionRole= > "$tmp/role0.yaml" 2> "$tmp/role0.err"; then
  fail "an empty regionRole renders ($(grep -c -F 'pki-root' "$tmp/role0.yaml" || true) lines name pki-root)"
elif grep -qF 'pki.regionRole: "" is neither primary nor secondary' "$tmp/role0.err"; then
  pass "an empty regionRole fails the render with its message, it is not read as primary"
else
  fail "an empty regionRole fails with another message: $(cat "$tmp/role0.err")"
fi

echo "[bp-openbao] P4: the bootstrap Job of the primary region"
d="$tmp/primary"
yq ea -N 'select(.kind == "Job" and .metadata.name != "openbao-listener-ca")' "$d/render.yaml" > "$d/job.yaml"
name="$(yq ea -N 'select(.kind == "Job" and .metadata.name != "openbao-listener-ca") | .metadata.name' "$d/render.yaml")"
[[ $name =~ ^openbao-pki-bootstrap-[0-9a-f]{10}$ ]] && pass "one Job, $name" || fail "the Jobs are named: $name"
img="$(yq '.openbao.server.image.registry + "/" + .openbao.server.image.repository + ":" + .openbao.server.image.tag' "$chart_dir/values.yaml")"
got="$(yq '.spec.template.spec.serviceAccountName + " " + .spec.template.spec.containers[0].image + " " + .spec.template.spec.volumes[1].projected.sources[0].serviceAccountToken.audience' "$d/job.yaml")"
want="$(jq -r '.bound_service_account_names[0]' "$d/p/auth.kubernetes.role.pki-bootstrap.json") $img openbao"
[ "$got" = "$want" ] && pass "service account, image and token audience: $got" || fail "service account, image and token audience: $got, want $want"
yq '.spec.template.spec.containers[0].env[] | .name + "=" + .value' "$d/job.yaml" > "$d/env"
# SEC-330: slot 08 sets the kit's default stage both-clients-plain, so the Job dials the plain
# address; at stage tls it dials the TLS one. BAO_CACERT names the listener CA at every stage.
for kv in "DOMAIN=$domain" "REGION=$region" "BAO_ROLE=pki-bootstrap" "BAO_K8S_AUTH_PATH=kubernetes" \
  "BAO_ADDR=http://openbao.openbao.svc.cluster.local:8200" "BAO_CACERT=/etc/openbao-listener/ca.crt" \
  "LISTENER_ADDR=https://openbao.openbao.svc.cluster.local:8202" "ROOT_TTL=87600h" "INTERMEDIATE_TTL=8760h" "BAO_CLI_NO_COLOR=1"; do
  grep -qxF "$kv" "$d/env" && pass "env $kv" || fail "env $kv missing: $(tr '\n' ' ' < "$d/env")"
done
tlsaddr="$(helm template openbao "$chart_dir" --namespace openbao -f "$d/values.yaml" --set listenerStage=tls | yq ea -N 'select(.kind == "Job" and .metadata.name != "openbao-listener-ca") | .spec.template.spec.containers[0].env[] | select(.name == "BAO_ADDR") | .value')"
[ "$tlsaddr" = "https://openbao.openbao.svc.cluster.local:8202" ] && pass "at stage tls the Job dials $tlsaddr" || fail "at stage tls the Job dials '$tlsaddr', want https 8202"
other="$(helm template openbao "$chart_dir" --namespace openbao -f "$d/values.yaml" --set pki.domain=other.example.test | yq ea -N 'select(.kind == "Job" and .metadata.name != "openbao-listener-ca") | .metadata.name')"
again="$(helm template openbao "$chart_dir" --namespace openbao -f "$d/values.yaml" | yq ea -N 'select(.kind == "Job" and .metadata.name != "openbao-listener-ca") | .metadata.name')"
[ "$other" != "$name" ] && [ "$again" = "$name" ] && pass "another domain renames the Job, the same inputs keep its name" || fail "names: $name, again $again, other domain $other"
# SEC-163: gate check SEC-G03 admits no Job in namespace openbao but those of the
# two CronJobs; on the Sovereign the finished Job stayed (no time to live, no hook).
rp="$(yq '.spec.template.spec.restartPolicy' "$d/job.yaml")"
[ "$rp" = OnFailure ] && pass "a failed container starts again in its pod, so the work folder is kept" || fail "restartPolicy is $rp, want OnFailure"
ttl="$(yq '.spec.ttlSecondsAfterFinished' "$d/job.yaml")"; hook="$(yq '.metadata.annotations["helm.sh/hook"]' "$d/job.yaml")"
[ "$ttl" = 0 ] && [ "$hook" = null ] && pass "the Job is deleted as soon as it finishes and stays in the release (ttlSecondsAfterFinished $ttl, no hook)" \
  || fail "ttlSecondsAfterFinished is $ttl and helm.sh/hook is $hook, want 0 and none"

echo "[bp-openbao] P5: the Job's script against a stand-in for bao"
yq ea -N 'select(.kind == "ConfigMap" and .metadata.name == "openbao-pki-bootstrap-script") | .data["bootstrap.sh"]' "$d/render.yaml" > "$tmp/bootstrap.sh"
grep -qF 'openbao-pki-bootstrap (SEC-250)' "$tmp/bootstrap.sh" || die "ConfigMap openbao-pki-bootstrap-script holds no script"
mkdir -p "$tmp/bin"
cat > "$tmp/bin/bao" <<'EOF'
#!/bin/sh
# Stand-in for bao: state in $ST (<mount>.issuer, logins), every call in $ST/calls.
{ [ "$BAO_ADDR" != "${PRIMARY_ADDR:-}" ] || printf '@primary '; printf 'token=%s' "${BAO_TOKEN:-none}"; for a in "$@"; do printf ' [%s]' "$a"; done; echo; } >> "$ST/calls"
arg() { for a in "$@"; do case "$a" in "$K"=@*) cat "${a#*=@}"; return ;; esac; done; }
odd() { o=$(($(cat "$ST/odd" 2>/dev/null || echo 0) + 1)); echo "$o" > "$ST/odd"; [ -z "$FAIL_FIRST" ] || [ "$o" -le "$FAIL_FIRST" ]; }
# SEC-252: the primary region's OpenBao at PRIMARY_ADDR (its root in $ST/primary.root); a login on
# jwt-pki-<region> takes only that region's identity token and no token, and gives a token of one use.
no_issuer() { printf 'Error with %s: Error making API request.\n\nCode: 400. Errors:\n\n* unable to find PKI issuer for reference: %s\n' "$1" "$2" >&2; }
if [ "$BAO_ADDR" = "${PRIMARY_ADDR:-}" ]; then
  case "$1 $2 $3" in
    "write -field=token auth/jwt-pki-$REGION/login")
      n=$(($(cat "$ST/sign-logins" 2>/dev/null || echo 0) + 1)); echo "$n" > "$ST/sign-logins"
      # PARENT_SETS=<n>: the parent of the Sovereign sets both intermediates during the n-th try.
      [ "$n" != "${PARENT_SETS:-}" ] || touch "$ST/pki.issuer" "$ST/pki-partner.issuer"
      [ -z "$BAO_TOKEN" ] && [ "$4" = role=pki-sign ] && [ "$(K=jwt arg "$@")" = "id-jwt-$REGION" ] || { echo "Error writing data: permission denied" >&2; exit 2; }
      if [ "$SIGN_FAILS" = all ] || [ "$n" -le "$SIGN_FAILS" ]; then echo "Error writing data to auth/jwt-pki-$REGION/login: Code: 400. Errors: * role \"pki-sign\" could not be found" >&2; exit 2; fi
      # SIGN_EMPTY=1: the login exits 0 and prints no token (the primary would then take an empty token).
      if [ "$SIGN_EMPTY" = 1 ]; then : > "$ST/sign-token"; exit 0; fi
      echo "s.sign-$n" > "$ST/sign-token"; cat "$ST/sign-token" ;;
    "write -format=json pki-root/root/sign-intermediate")
      [ -f "$ST/primary.root" ] && [ "$BAO_TOKEN" = "$(cat "$ST/sign-token" 2>/dev/null)" ] || { echo "Error writing data: permission denied" >&2; exit 2; }
      rm -f "$ST/sign-token"
      printf '{\n  "data": {\n    "certificate": "ROOT-SIGNED(%s)",\n    "issuing_ca": "ROOT-CERT",\n    "serial_number": "1"\n  }\n}\n' "$(K=csr arg "$@")" ;;
    *) echo "unexpected at the primary: $*" >&2; exit 2 ;;
  esac
  exit 0
fi
case "$1 $2" in
  "read -field=token") [ "$3" = identity/oidc/token/openbao-pki ] && [ "$BAO_TOKEN" = s.fake ] || exit 2
    # EXPIRES_AFTER=<n>: the token of the first login is refused from the read after the n-th on.
    n=$(($(cat "$ST/id-reads" 2>/dev/null || echo 0) + 1)); echo "$n" > "$ST/id-reads"
    if [ -n "$EXPIRES_AFTER" ] && [ "$n" -gt "$EXPIRES_AFTER" ] && [ "$(cat "$ST/logins")" = 1 ]; then echo "Error reading identity/oidc/token/openbao-pki: Code: 403. Errors: * permission denied" >&2; exit 2; fi
    echo "id-jwt-$REGION" ;;
  "write -field=token")
    n=$(($(cat "$ST/logins" 2>/dev/null || echo 0) + 1)); echo "$n" > "$ST/logins"
    [ "$(K=jwt arg "$@")" = the-jwt ] || { echo "Error writing data: no jwt" >&2; exit 2; }
    if [ "$LOGIN_FAILS" = all ] || [ "$n" -le "$LOGIN_FAILS" ]; then echo 'Error writing data to auth/kubernetes/login: Code: 400. Errors: * invalid role name "pki-bootstrap"' >&2; exit 2; fi
    echo s.fake ;;
  "list pki-root/issuers" | "list pki/issuers" | "list pki-partner/issuers")
    m="${2%/issuers}"
    # FAIL_FIRST=<n>: only the first n of these answers are given, as by a store that is sealed and then opened.
    if [ "$LIST_ERR" = "$m" ] && odd; then printf 'Error listing %s: Error making API request.\n\nURL: GET %s/v1/%s?list=true\nCode: 403. Errors:\n\n* permission denied\n' "$2" "$BAO_ADDR" "$2" >&2; exit 2; fi
    if [ "$LIST_ODD" = "$m" ] && odd; then echo "$ODD_OUT" >&2; exit "$ODD_RC"; fi
    if [ -f "$ST/$m.issuer" ]; then printf 'Keys\n----\n0f1e2d\n'; else echo "No value found at $2" >&2; exit 2; fi ;;
  "write pki-root/root/generate/internal") touch "$ST/pki-root.issuer"; echo "certificate root" ;;
  "write -field=csr") echo "CSR-${3%%/*}-$(cat "$ST/logins")" ;;
  "write -field=certificate") [ -f "$ST/pki-root.issuer" ] || exit 2; echo "SIGNED($(K=csr arg "$@"))" ;;
  "write pki/intermediate/set-signed") K=certificate arg "$@" > "$ST/set-signed"; touch "$ST/pki.issuer"
    ! grep -qx ROOT-CERT "$ST/set-signed" || touch "$ST/pki.chained" ;;
  "write pki-partner/intermediate/set-signed") K=certificate arg "$@" > "$ST/partner-set-signed"; touch "$ST/pki-partner.issuer" ;;
  # SEC-310: ssh/ empty is the answer of bao 2.7.2 to HTTP 400 "no default issuer currently configured".
  "read -field=public_key")
    [ "$3" = ssh/config/ca ] || { echo "unexpected: $*" >&2; exit 2; }
    if [ -n "$CA_ODD_OUT" ] && odd; then printf '%s\n' "$CA_ODD_OUT" >&2; exit "$CA_ODD_RC"; fi
    if [ -f "$ST/ssh.ca" ]; then echo "ssh-rsa AAAAB3NzaC1yc2E-stand-in"; else
      printf 'Error reading ssh/config/ca: Error making API request.\n\nURL: GET %s/v1/ssh/config/ca\nCode: 400. Errors:\n\n* no default issuer currently configured\n' "$BAO_ADDR" >&2; exit 2; fi ;;
  "write ssh/config/ca") [ "$*" = "write ssh/config/ca generate_signing_key=true" ] || exit 2; touch "$ST/ssh.ca" ;;
  # SEC-330: the listener CA in pki/ as OpenBao 2.7.2 answers it (builtin/logical/pki/path_manage_issuers.go,
  # path_fetch_issuers.go, storage.go): $ST/iss.<id> holds an issuer's certificate, $ST/listener.issuer the id
  # that has the name. A certificate that is an issuer already is in mapping and not in imported_issuers.
  # The chain of pki/: the intermediate, and behind it the root once pki/ holds the root's certificate
  # ($ST/pki.chained). The root's own certificate is read without a token.
  "read -field=ca_chain")
    [ "$3" = pki/issuer/default ] && [ -f "$ST/pki.issuer" ] || { echo "unexpected: $*" >&2; exit 2; }
    printf '[-----BEGIN CERTIFICATE-----\nINTERMEDIATE\n-----END CERTIFICATE-----\n'
    [ ! -f "$ST/pki.chained" ] || printf ' -----BEGIN CERTIFICATE-----\nROOT-CERT\n-----END CERTIFICATE-----\n'
    echo "]" ;;
  "read -field=issuer_id" | "read -field=certificate")
    if [ "$*" = "read -field=certificate pki-root/cert/ca" ]; then [ -f "$ST/pki-root.issuer" ] || exit 2; echo ROOT-CERT; exit 0; fi
    [ "$3" = pki/issuer/openbao-listener ] || { echo "unexpected: $*" >&2; exit 2; }
    [ -f "$ST/listener.issuer" ] || { no_issuer "$3" openbao-listener; exit 2; }
    i="$(cat "$ST/listener.issuer")"
    if [ "$2" = -field=issuer_id ]; then echo "$i"; else cat "$ST/iss.$i"; fi ;;
  "write -field=imported_issuers" | "write -field=mapping")
    [ "$3" = pki/issuers/import/cert ] || { echo "unexpected: $*" >&2; exit 2; }
    K=pem_bundle arg "$@" > "$ST/bundle"
    ! grep -qx ROOT-CERT "$ST/bundle" || touch "$ST/pki.chained"
    new=""; map=""
    for c in 0a1b2c:LISTENER-CA 0d4e5f:OLD-CA 0c7a8b:OTHER-CA 0e9d8c:ROOT-CERT; do
      grep -qxF "${c#*:}" "$ST/bundle" || continue
      i="${c%%:*}"
      map="$map${map:+ }$i:"
      [ -f "$ST/iss.$i" ] || { new="$new${new:+ }$i"; printf '%s\n' "-----BEGIN CERTIFICATE-----" "${c#*:}" "-----END CERTIFICATE-----" > "$ST/iss.$i"; }
    done
    if [ "$2" = -field=mapping ]; then echo "map[$map]"
    elif [ -n "$new" ]; then echo "[$new]"
    else echo 'Field "imported_issuers" not present in secret' >&2; exit 1; fi ;;
  # An update takes what it is not given from the defaults: no issuer_name clears the name, no usage asks for
  # CRL signing, which the listener CA (cert-manager gives it no CRLSign key usage) is refused before the name is stored.
  "write pki/issuer/"*)
    i="${2#pki/issuer/}"
    [ "$i" != openbao-listener ] || i="$(cat "$ST/listener.issuer" 2>/dev/null)"
    [ -n "$i" ] && [ -f "$ST/iss.$i" ] || { no_issuer "$2" "${2#pki/issuer/}"; exit 2; }
    name=""; usage="read-only,issuing-certificates,crl-signing,ocsp-signing"
    for a in "$@"; do case "$a" in issuer_name=*) name="${a#*=}" ;; usage=*) usage="${a#*=}" ;; esac; done
    held="$(cat "$ST/listener.issuer" 2>/dev/null)"
    if [ -n "$name" ] && [ -n "$held" ] && [ "$held" != "$i" ]; then echo "Error writing data to $2: Code: 400. Errors: * issuer name already in use" >&2; exit 2; fi
    case "$usage" in *crl-signing*) echo "Error writing data to $2: Code: 400. Errors: * This issuer's underlying certificate lacks the CRLSign KeyUsage value; unable to set CRLSigningUsage on this issuer as a result." >&2; exit 2 ;; esac
    if [ "$name" = openbao-listener ]; then echo "$i" > "$ST/listener.issuer"; elif [ "$held" = "$i" ]; then rm -f "$ST/listener.issuer"; fi ;;
  # Only a TLS address proves a CA, and LISTENER-CA is the one that signed the listener's certificate.
  "status ")
    case "$BAO_ADDR" in
      https://*) grep -qxF LISTENER-CA "$BAO_CACERT" || { echo "Error checking seal status: tls: failed to verify certificate: x509: certificate signed by unknown authority" >&2; exit 1; } ;;
    esac ;;
  "token revoke") ;;
  # LOOKUP_ENDED=1: the token of the first login has ended by the time it is looked up.
  "token lookup") [ "$BAO_TOKEN" = s.fake ] && { [ -z "${LOOKUP_ENDED:-}" ] || [ "$(cat "$ST/logins")" != 1 ]; } || { echo "Error looking up token: Code: 403" >&2; exit 2; } ;;
  *) echo "unexpected: $*" >&2; exit 2 ;;
esac
EOF
# MAX_SLEEPS stops a script that waits without an end: that sleep ends the script, as a stopped container.
cat > "$tmp/bin/sleep" <<'EOF'
#!/bin/sh
echo "sleep $*" >> "$ST/calls"
[ -z "$MAX_SLEEPS" ] || [ "$(grep -c '^sleep' "$ST/calls")" -lt "$MAX_SLEEPS" ] || kill "$PPID"
EOF
chmod +x "$tmp/bin/bao" "$tmp/bin/sleep"
mkdir -p "$tmp/sa"
printf 'the-jwt' > "$tmp/sa/token"
printf '%s\n' "-----BEGIN CERTIFICATE-----" LISTENER-CA "-----END CERTIFICATE-----" > "$tmp/sa/listener-ca.crt"
mapfile -t jobenv < "$d/env"
script_file="$tmp/bootstrap.sh"
# run <case> [VAR=value]...: the script with the Job's environment, its token and work folders here.
run() {
  local c="$1" w="$tmp/run-$1"
  shift
  mkdir -p "$w/work"
  set +e
  env -i PATH="$tmp/bin:/usr/bin:/bin" "${jobenv[@]}" SA_DIR="$tmp/sa" BAO_CACERT="$tmp/sa/listener-ca.crt" WORK_DIR="$w/work" HOME="$w/work" \
    ST="$STATE" LOGIN_FAILS=0 SIGN_FAILS=0 SIGN_EMPTY="" LIST_ERR="" LIST_ODD="" ODD_OUT="" ODD_RC=2 CA_ODD_OUT="" CA_ODD_RC=2 MAX_SLEEPS="" EXPIRES_AFTER="" FAIL_FIRST="" "$@" sh "$script_file" > "$w/out" 2>&1
  echo $? > "$w/rc"
  set -e
}
writes() { grep -c -E '\[write\] .*\[(pki|ssh)' "$STATE/calls" || true; }  # every write but the login
fresh() { STATE="$tmp/$1"; mkdir -p "$STATE"; : > "$STATE/calls"; }
CN="$domain $region intermediate"
LOGIN="token=none [write] [-field=token] [auth/kubernetes/login] [role=pki-bootstrap] [jwt=@$tmp/sa/token]"
fresh st1; run s1
cat > "$tmp/want1" <<EOF
$LOGIN
token=s.fake [list] [pki-root/issuers]
token=s.fake [write] [pki-root/root/generate/internal] [common_name=$domain root] [ttl=87600h] [key_type=ec] [key_bits=384]
token=s.fake [list] [pki/issuers]
token=s.fake [write] [-field=csr] [pki/intermediate/generate/internal] [common_name=$CN] [key_type=ec] [key_bits=256]
token=s.fake [write] [-field=certificate] [pki-root/root/sign-intermediate] [csr=@$tmp/run-s1/work/csr.pem] [common_name=$CN] [ttl=8760h]
token=none [read] [-field=certificate] [pki-root/cert/ca]
token=s.fake [write] [pki/intermediate/set-signed] [certificate=@$tmp/run-s1/work/bundle.pem]
token=s.fake [list] [pki-partner/issuers]
token=s.fake [write] [-field=csr] [pki-partner/intermediate/generate/internal] [common_name=$domain $region partner intermediate] [key_type=ec] [key_bits=256]
token=s.fake [write] [-field=certificate] [pki-root/root/sign-intermediate] [csr=@$tmp/run-s1/work/partner-csr.pem] [common_name=$domain $region partner intermediate] [ttl=8760h]
token=s.fake [write] [pki-partner/intermediate/set-signed] [certificate=@$tmp/run-s1/work/partner-cert.pem]
token=s.fake [read] [-field=public_key] [ssh/config/ca]
token=s.fake [write] [ssh/config/ca] [generate_signing_key=true]
token=s.fake [read] [-field=certificate] [pki/issuer/openbao-listener]
token=s.fake [write] [-field=mapping] [pki/issuers/import/cert] [pem_bundle=@$tmp/run-s1/work/listener-ca-1.pem]
token=s.fake [write] [pki/issuer/0a1b2c] [issuer_name=openbao-listener] [usage=read-only]
token=s.fake [token] [revoke] [-self]
EOF
if [ "$(cat "$tmp/run-s1/rc")" = 0 ] && diff "$tmp/want1" "$STATE/calls" > "$tmp/diff1"; then pass "empty store: root, intermediate, signed by the root, set, then the SSH authority"; else fail "empty store: exit $(cat "$tmp/run-s1/rc"); $(cat "$tmp/diff1" "$tmp/run-s1/out")"; fi
[ "$(cat "$STATE/set-signed" 2>/dev/null)" = "$(printf 'SIGNED(CSR-pki-1)\nROOT-CERT')" ] && pass "set-signed of pki/ gets the certificate the root signed and the root's own" || fail "set-signed got: $(cat "$STATE/set-signed" 2>/dev/null)"
[ "$(cat "$STATE/partner-set-signed" 2>/dev/null)" = "SIGNED(CSR-pki-partner-1)" ] && pass "pki-partner/ set-signed gets exactly its own request, signed by the root" || fail "pki-partner/ set-signed got: $(cat "$STATE/partner-set-signed" 2>/dev/null)"
# The paths the script writes, but the login (auth/kubernetes/login is a login path, served without a token).
sed -n -E 's/^token=[^ ]+ \[write\] (\[-[^]]*\] )*\[([^]]*)\].*$/\2/p' "$STATE/calls" | grep -v -x -F "auth/kubernetes/login" | issuer_path | sort -u > "$tmp/written"
pol="$(policy_of "$tmp/primary" pki-bootstrap)"
got=""
while read -r w; do [ "$(grants "$pol" "$w" update)" = yes ] || got+=" $w"; done < "$tmp/written"
[ -s "$tmp/written" ] && [ -z "$got" ] && pass "policy pki-bootstrap grants every path the script writes" || fail "policy pki-bootstrap does not grant:${got:- (no write seen)}"
grep -oE '^path "[^"]+"' <<<"$pol" | sed -e 's/^path "//' -e 's/"$//' | sort > "$tmp/granted"
diff "$tmp/granted" "$tmp/written" > /dev/null && pass "policy pki-bootstrap grants no path the script does not write" || fail "granted and written differ: $(diff "$tmp/granted" "$tmp/written" | tr '\n' ' ')"
n="$(grep -c -E '^token=s\.fake \[list\] \[(pki|pki-root|pki-partner)/issuers\]$' "$STATE/calls" || true)"
r="$(grep -F '[read]' "$STATE/calls" | tr '\n' '|' || true)"
[ "$n" = 3 ] && [ "$r" = "token=none [read] [-field=certificate] [pki-root/cert/ca]|token=s.fake [read] [-field=public_key] [ssh/config/ca]|token=s.fake [read] [-field=certificate] [pki/issuer/openbao-listener]|" ] \
  && [ "$(grants "$pol" ssh/config/ca read)" = yes ] && [ "$(grants "$pol" pki/issuer/openbao-listener read)" = yes ] \
  && pass "the script lists only the issuers/ lists, which need no grant, and reads only the listener issuer's certificate and ssh/config/ca, which the policy grants, and the root's certificate without a token" \
  || fail "the script lists $n times issuers/ and reads: ${r:-nothing}; calls: $(grep -E '\[(list|read)\]' "$STATE/calls" | tr '\n' ' ')"
: > "$STATE/calls"; run s2
[ "$(cat "$tmp/run-s2/rc")" = 0 ] && [ "$(writes)" = 0 ] && pass "a second run writes nothing" || fail "second run: exit $(cat "$tmp/run-s2/rc"), $(writes) writes"
fresh st3; touch "$STATE/pki-root.issuer"; run s3
n="$(grep -c 'root/generate' "$STATE/calls" || true)"
[ "$(cat "$tmp/run-s3/rc")" = 0 ] && [ "$n" = 0 ] && [ -f "$STATE/pki.issuer" ] && [ -f "$STATE/pki-partner.issuer" ] && pass "a store with a root gets only the two intermediates" || fail "store with a root: exit $(cat "$tmp/run-s3/rc"), $n root writes"
# An installation made before pki-partner/: root and pki/ there, so only the partner intermediate is made.
fresh st11; touch "$STATE/pki-root.issuer" "$STATE/pki.issuer"; run s11
n="$(grep -c -E '\[write\] .*\[(pki-root/root/generate|pki/intermediate)' "$STATE/calls" || true)"
[ "$(cat "$tmp/run-s11/rc")" = 0 ] && [ "$n" = 0 ] && [ "$(cat "$STATE/partner-set-signed" 2>/dev/null)" = "SIGNED(CSR-pki-partner-1)" ] \
  && pass "a store with the root and pki/ gets only the partner intermediate" || fail "store with root and pki/: exit $(cat "$tmp/run-s11/rc"), $n other writes; $(cat "$tmp/run-s11/out")"
refused() { # refused <case> <message> <label>: exit 1, the message, no write
  if [ "$(cat "$tmp/run-$1/rc")" = 1 ] && [ "$(writes)" = 0 ] && grep -qF "$2" "$tmp/run-$1/out"; then pass "$3"; else fail "$3: exit $(cat "$tmp/run-$1/rc"), $(writes) writes; $(cat "$tmp/run-$1/out")"; fi
}
# waits <case> <message> <last error> <label>: 80 tries, then only the stop of the container ends it; a line per
# try that says what it waits for, the store's own answer in the log, no write.
waits() {
  local n
  n="$(grep -cF "openbao-pki-bootstrap: waiting for the secrets store to $2" "$tmp/run-$1/out" || true)"
  if [ "$(cat "$tmp/run-$1/rc")" -gt 128 ] && [ "$n" = 80 ] && [ "$(writes)" = 0 ] && grep -qF "$3" "$tmp/run-$1/out"; then pass "$4"; else fail "$4: exit $(cat "$tmp/run-$1/rc"), $n waiting lines, $(writes) writes; $(head -n 5 "$tmp/run-$1/out")"; fi
}
ROOT_LIST="answer which issuers pki-root/ holds, nothing is written before it does, next try in 10 seconds"
fresh st4; run s4 LIST_ERR=pki-root MAX_SLEEPS=80
waits s4 "$ROOT_LIST (exit 2)" "* permission denied" "a refused listing is asked again without an end, nothing written"
fresh st12; run s12 LIST_ODD=pki-root ODD_OUT="Error listing pki-root/issuers: Code: 503. Errors: * Vault is sealed" FAIL_FIRST=2 MAX_SLEEPS=80
n="$(grep -c 'root/generate' "$STATE/calls" || true)"
[ "$(cat "$tmp/run-s12/rc")" = 0 ] && [ "$n" = 1 ] && [ -f "$STATE/pki.issuer" ] && [ "$(grep -cF "$ROOT_LIST" "$tmp/run-s12/out")" = 2 ] \
  && pass "a store sealed for two tries of the listing and then open: the same container goes on and makes one root" || fail "sealed store: exit $(cat "$tmp/run-s12/rc"), $n roots; $(head -n 5 "$tmp/run-s12/out")"
# The command's other answer with exit 2 (data but no keys), the empty answer quoted inside an error,
# and the empty answer with an exit code the command does not give it: none is an empty mount.
fresh st8; run s8 MAX_SLEEPS=80 LIST_ODD=pki-root ODD_RC=2 ODD_OUT="No entries found at pki-root/issuers"
waits s8 "$ROOT_LIST (exit 2)" "No entries found at pki-root/issuers" "the answer 'No entries found' is not an empty mount: asked again, nothing written"
fresh st9; run s9 MAX_SLEEPS=80 LIST_ODD=pki-root ODD_RC=2 ODD_OUT="Error listing pki-root/issuers: Code: 502. Errors: * proxy: No value found at pki-root/issuers"
waits s9 "$ROOT_LIST (exit 2)" "Error listing pki-root/issuers: Code: 502." "an error that quotes the empty answer is asked again, nothing written"
fresh st10; run s10 MAX_SLEEPS=80 LIST_ODD=pki-root ODD_RC=1 ODD_OUT="No value found at pki-root/issuers"
waits s10 "$ROOT_LIST (exit 1)" "No value found at pki-root/issuers" "the empty answer with exit code 1, not 2, is asked again, nothing written"
fresh st5; run s5 LOGIN_FAILS=all MAX_SLEEPS=80
waits s5 "accept role pki-bootstrap on auth/kubernetes, next try in 10 seconds" 'invalid role name "pki-bootstrap"' "a login refused is tried again without an end, nothing written"
[ "$(cat "$STATE/logins")" = 80 ] && pass "one login a try" || fail "logins: $(cat "$STATE/logins")"
fresh st6; run s6 DOMAIN=
refused s6 "pki.domain is empty" "an empty domain ends the Job"
[ ! -s "$STATE/calls" ] && pass "an empty domain calls no bao" || fail "an empty domain called: $(cat "$STATE/calls")"
fresh st7; run s7 LOGIN_FAILS=2
[ "$(cat "$tmp/run-s7/rc")" = 0 ] && [ "$(cat "$STATE/logins")" = 3 ] && [ -f "$STATE/pki.issuer" ] && pass "a login refused twice, then accepted, goes on" || fail "late login: exit $(cat "$tmp/run-s7/rc"); $(cat "$tmp/run-s7/out")"

echo "[bp-openbao] P13: the listener's CA is issuer openbao-listener of pki/ at the end of every run (SEC-330)"
pem() { local c; for c in "$@"; do printf '%s\n' "-----BEGIN CERTIFICATE-----" "$c" "-----END CERTIFICATE-----"; done; }
# listener <case> <label> [VAR=value]...: a store with everything but the listener's CA; the run gives the CA the
# name, and a run after it writes nothing.
listener() {
  local c="$1" label="$2" rc first
  shift 2
  touch "$STATE/pki-root.issuer" "$STATE/pki.issuer" "$STATE/pki.chained" "$STATE/pki-partner.issuer" "$STATE/ssh.ca"
  run "$c" "$@"; rc="$(cat "$tmp/run-$c/rc")"; first="$(cat "$tmp/run-$c/out")"
  : > "$STATE/calls"; run "$c" "$@"
  if [ "$rc" = 0 ] && [ "$(cat "$STATE/listener.issuer" 2>/dev/null)" = 0a1b2c ] && [ "$(cat "$tmp/run-$c/rc")" = 0 ] && [ "$(writes)" = 0 ]; then
    pass "$label"
  else
    fail "$label: exit $rc then $(cat "$tmp/run-$c/rc"), the name is on '$(cat "$STATE/listener.issuer" 2>/dev/null || true)', $(writes) writes in the second run; $first"
  fi
}
# The regions trust one another by the root: cert-manager writes the top of the chain into ca.crt. A pki/
# that holds its intermediate alone (as the older chart made it) gets the root's certificate, once.
fresh st13; touch "$STATE/pki-root.issuer" "$STATE/pki.issuer" "$STATE/pki-partner.issuer" "$STATE/ssh.ca"; pem LISTENER-CA > "$STATE/iss.0a1b2c"; echo 0a1b2c > "$STATE/listener.issuer"; run s13
w="$(grep -F '[write]' "$STATE/calls" | grep -vF auth/kubernetes/login || true)"; : > "$STATE/calls"; run s13
[ "$(cat "$tmp/run-s13/rc")" = 0 ] && [ "$(writes)" = 0 ] && [ "$w" = "token=s.fake [write] [-field=imported_issuers] [pki/issuers/import/cert] [pem_bundle=@$tmp/run-s13/work/root.pem]" ] \
  && [ "$(grants "$pol" pki/issuer/default read)" = yes ] \
  && pass "pki/ holding its intermediate alone gets the root's certificate, once" || fail "intermediate alone: exit $(cat "$tmp/run-s13/rc"), $(writes) writes in the second run, the first wrote: ${w:-nothing}; $(cat "$tmp/run-s13/out")"
fresh l1; listener l1 "a first run names the CA it imports, and the next run writes nothing"
fresh l2; pem LISTENER-CA > "$STATE/iss.0a1b2c"
listener l2 "a run after one that ended between the import and the name gives the name"
fresh l3; pem OLD-CA > "$STATE/iss.0d4e5f"; echo 0d4e5f > "$STATE/listener.issuer"
listener l3 "after a renewal the name leaves the old CA for the present one"
fresh l4; pem OTHER-CA LISTENER-CA > "$tmp/sa/two.crt"
listener l4 "of two certificates the one that verifies the TLS listener gets the name" BAO_CACERT="$tmp/sa/two.crt"
[ ! -e "$STATE/iss.0c7a8b" ] && pass "the other certificate of the two is no issuer of pki/" || fail "the other certificate of the two was imported"
fresh l5; touch "$STATE/pki-root.issuer" "$STATE/pki.issuer" "$STATE/pki.chained" "$STATE/pki-partner.issuer" "$STATE/ssh.ca"; pem OTHER-CA OLD-CA > "$tmp/sa/none.crt"
run l5 BAO_CACERT="$tmp/sa/none.crt" MAX_SLEEPS=3
[ "$(cat "$tmp/run-l5/rc")" -gt 128 ] && [ "$(writes)" = 0 ] && grep -qF "certificate signed by unknown authority" "$tmp/run-l5/out" \
  && pass "two certificates of which none verifies the listener: asked again, nothing written" || fail "no certificate verifies: exit $(cat "$tmp/run-l5/rc"), $(writes) writes; $(cat "$tmp/run-l5/out")"

echo "[bp-cert-manager-issuers] P6: the ClusterIssuers of the PKI"
ns="$(yq ea -N 'select(.kind == "HelmRelease" and .metadata.name == "bp-cert-manager-issuers") | .spec.targetNamespace' "$kit/02a-bp-cert-manager-issuers.yaml")"
[ "$ns" = cert-manager ] || die "kit slot 02a installs bp-cert-manager-issuers into '$ns', not cert-manager"
helm template cert-manager-issuers "$issuers_chart" --namespace "$ns" --show-only templates/clusterissuer-openbao-internal.yaml > "$tmp/issuers.yaml"
for ip in openbao-internal:internal-server sovereign-mesh-ca:mesh; do
  I="${ip%%:*}" yq ea -N 'select(.kind == "ClusterIssuer" and .metadata.name == strenv(I))' "$tmp/issuers.yaml" > "$tmp/issuer-${ip%%:*}.yaml"
  yq -o=json '.spec' "$tmp/issuer-${ip%%:*}.yaml" > "$tmp/issuer-${ip%%:*}.json"
  same "ClusterIssuer ${ip%%:*}" "$tmp/issuer-${ip%%:*}.json" "{\"vault\":{\"server\":\"https://openbao.openbao.svc.cluster.local:8202\",\"caBundleSecretRef\":{\"name\":\"openbao-listener-ca\",\"key\":\"ca.crt\"},\"path\":\"pki/sign/${ip#*:}\",\"auth\":{\"kubernetes\":{\"mountPath\":\"/v1/auth/kubernetes\",\"role\":\"cert-manager-pki\",\"serviceAccountRef\":{\"name\":\"cert-manager\",\"audiences\":[\"openbao\"]}}}}}"
done
yq ea -N 'select(.kind == "Role")' "$tmp/issuers.yaml" > "$tmp/role.yaml"
yq -o=json '{"namespace": .metadata.namespace, "rules": .rules}' "$tmp/role.yaml" > "$tmp/role.json"
same "Role: in $ns, create a token of cert-manager, nothing else" "$tmp/role.json" \
  "{\"namespace\":\"$ns\",\"rules\":[{\"apiGroups\":[\"\"],\"resources\":[\"serviceaccounts/token\"],\"resourceNames\":[\"cert-manager\"],\"verbs\":[\"create\"]}]}"
got="$(yq ea -N 'select(.kind == "RoleBinding") | .metadata.namespace + " " + .roleRef.name + " " + .subjects[0].kind + "/" + .subjects[0].namespace + "/" + .subjects[0].name' "$tmp/issuers.yaml")"
[ "$got" = "$ns cert-manager-openbao-token ServiceAccount/$ns/cert-manager" ] && pass "RoleBinding: $got" || fail "RoleBinding: $got"

echo "[bp-openbao] P7: cert-manager's token at role cert-manager-pki"
# login <role payload> <sa> <ns> <audience>...: "accepted" or "refused". With no
# audience on the role OpenBao reviews the token for the token's own audiences.
login() {
  local role="$1" sa="$2" sns="$3" aud a
  shift 3
  jq -e --arg sa "$sa" --arg ns "$sns" '(.bound_service_account_names | index($sa)) != null and (.bound_service_account_namespaces | index($ns)) != null' "$role" > /dev/null || { echo refused; return; }
  aud="$(jq -r '.audience // ""' "$role")"
  [ -n "$aud" ] || { echo accepted; return; }
  for a in "$@"; do
    [ "$a" != "$aud" ] || { echo accepted; return; }
  done
  echo refused
}
for i in openbao-internal sovereign-mesh-ca; do
  sa="$(yq '.spec.vault.auth.kubernetes.serviceAccountRef.name' "$tmp/issuer-$i.yaml")"
  mapfile -t auds < <(yq '.spec.vault.auth.kubernetes.serviceAccountRef.audiences[]' "$tmp/issuer-$i.yaml")
  for r in primary secondary; do
    role="$tmp/$r/p/auth.kubernetes.role.$(yq '.spec.vault.auth.kubernetes.role' "$tmp/issuer-$i.yaml").json"
    got="$(login "$role" "$sa" "$ns" "vault://$i" "${auds[@]}")"
    [ "$got" = accepted ] && pass "$i logs in in the $r region" || fail "$i is refused in the $r region"
    got="$(login "$role" "$sa" "$ns" "vault://$i")"
    [ "$got" = refused ] && pass "$i without the audience openbao is refused in the $r region" || fail "$i without the audience openbao is $got in the $r region"
    got="$(login "$role" default "$ns" "vault://$i" "${auds[@]}") $(login "$role" "$sa" default "vault://$i" "${auds[@]}")"
    [ "$got" = "refused refused" ] && pass "a token of another service account or namespace is refused in the $r region" || fail "another service account, another namespace: $got in the $r region"
    leaf="$(yq '.spec.vault.path' "$tmp/issuer-$i.yaml")"
    pol="$(policy_of "$tmp/$r" pki-sign-internal)"
    if grep -qxF "path \"$leaf\" {" <<<"$pol" && [ -s "$tmp/$r/p/pki.roles.${leaf##*/}.json" ]; then
      pass "$i: the policy signs at $leaf, a role of the $r region"
    else
      fail "$i: no grant on $leaf or no role ${leaf##*/} in the $r region"
    fi
  done
done

echo "[bp-openbao] P8: the keys cert-manager makes, at roles internal-server and mesh"
# signs <role payload> <algorithm> <bits>: "signed" or "refused", by the key check of OpenBao 2.7.2
# for a CSR at pki/sign/<role>. A role names key_type rsa when it names none; key_bits 0 means 2048
# for rsa and 256 for ec.
signs() {
  local kt kb
  kt="$(jq -r '.key_type // "rsa"' "$1")"; kb="$(jq -r '.key_bits // 0' "$1")"
  case "$kt" in
    any) case "$2" in RSA) [ "$3" -ge 2048 ] ;; ECDSA) [ "$3" -ge 224 ] ;; Ed25519) true ;; *) false ;; esac ;;
    rsa) [ "$2" = RSA ] && [ "$3" -ge "$([ "$kb" != 0 ] && echo "$kb" || echo 2048)" ] ;;
    ec) [ "$2" = ECDSA ] && [ "$3" -ge "$([ "$kb" != 0 ] && echo "$kb" || echo 256)" ] ;;
    ed25519) [ "$2" = Ed25519 ] ;;
    *) false ;;
  esac && echo signed || echo refused
}
# The keys of cert-manager v1.16.5: a Certificate that names no key, then each algorithm it allows.
KEYS="RSA:2048 ECDSA:256 ECDSA:384 ECDSA:521 RSA:3072 RSA:4096 Ed25519:0"
for r in primary secondary; do
  for role in internal-server mesh; do
    f="$tmp/$r/p/pki.roles.$role.json"
    got=""
    for k in $KEYS; do [ "$(signs "$f" "${k%%:*}" "${k#*:}")" = signed ] || got+=" ${k%%:*} ${k#*:}"; done
    [ -s "$f" ] && [ -z "$got" ] && pass "$r: role $role signs every key cert-manager makes, its default RSA 2048 first" || fail "$r: role $role refuses:$got"
    [ "$(signs "$f" RSA 1024)" = refused ] && pass "$r: role $role refuses an RSA key of 1024 bits" || fail "$r: role $role signs an RSA key of 1024 bits"
  done
done
printf '%s' '{"key_type":"ec","key_bits":256}' > "$tmp/ec-role.json"
[ "$(signs "$tmp/ec-role.json" RSA 2048)" = refused ] && pass "the rule can fail: a role of key_type ec refuses cert-manager's default key" || fail "a role of key_type ec signs RSA 2048"

echo "[bp-openbao] P9: the SSH authority of each region (SEC-310)"
NODE_ADMIN='{"key_type":"ca","allow_user_certificates":true,"allowed_users":"catalyst","default_user":"catalyst","ttl":"30m","max_ttl":"1h","default_extensions":{"permit-pty":""}}'
BOOT_ROLE='{"bound_service_account_names":["openbao-pki-bootstrap"],"bound_service_account_namespaces":["openbao"],"policies":["pki-bootstrap"],"ttl":"15m","max_ttl":"1h","audience":"openbao"}'
SSH_GRANT='path "sys/mounts/ssh" { capabilities = ["create", "update"] }
path "ssh/roles/*" { capabilities = ["create", "update", "read"] }'
for r in primary primary2 secondary def; do
  d="$tmp/$r"
  same "$r: mount ssh/" "$d/p/sys.mounts.ssh.json" '{"type":"ssh"}'
  same "$r: role node-admin" "$d/p/ssh.roles.node-admin.json" "$NODE_ADMIN"
  same "$r: auth role pki-bootstrap" "$d/p/auth.kubernetes.role.pki-bootstrap.json" "$BOOT_ROLE"
  before "$d" "secrets-mount sys/mounts/ssh" "write ssh/roles/node-admin" "$r: ssh/ is mounted before its role"
  before "$d" "write sys/policies/acl/pki-bootstrap" "write auth/kubernetes/role/pki-bootstrap" "$r: policy pki-bootstrap before role pki-bootstrap"
  got="$(policy_of "$d" openbao-config-admin | grep -F ssh || true)"
  [ "$got" = "$SSH_GRANT" ] && pass "$r: the reconciler's grant on ssh/ is the mount and its roles, never the authority" || fail "$r: the reconciler's grant on ssh/ is: $got"
  n="$(yq ea '[select(.kind == "Job" and .metadata.name != "openbao-listener-ca")] | length' "$d/render.yaml")"
  [ "$n" = 1 ] && pass "$r: one Job" || fail "$r: $n Jobs"
done
n="$(grep -c ssh "$tmp/off/manifest" || true)"; m="$(policy_of "$tmp/off" openbao-config-admin | grep -c ssh || true)"
[ -s "$tmp/off/manifest" ] && [ "$n" = 0 ] && [ "$m" = 0 ] && pass "engines.ssh off: no op or grant names ssh" || fail "engines.ssh off: $n ops and $m grant lines name ssh"
n="$(helm template openbao "$chart_dir" --namespace openbao --set kubernetesAuth.enabled=false | yq ea '[select(.kind == "Job" and .metadata.name != "openbao-listener-ca")] | length')"
[ "$n" = 0 ] && pass "kubernetesAuth off: no Job (it could not log in)" || fail "kubernetesAuth off: $n Jobs"
# The secondary's script, with the secondary's Job environment.
yq ea -N 'select(.kind == "Job" and .metadata.name != "openbao-listener-ca") | .spec.template.spec.containers[0].env[] | .name + "=" + .value' "$tmp/secondary/render.yaml" > "$tmp/secondary/env"
mapfile -t jobenv < "$tmp/secondary/env"
script_file="$tmp/secondary/bootstrap.sh"
fresh sh1; run h1
cat > "$tmp/wanth1" <<EOF
$LOGIN
token=s.fake [read] [-field=public_key] [ssh/config/ca]
token=s.fake [write] [ssh/config/ca] [generate_signing_key=true]
token=s.fake [token] [revoke] [-self]
EOF
if [ "$(cat "$tmp/run-h1/rc")" = 0 ] && [ -f "$STATE/ssh.ca" ] && diff "$tmp/wanth1" "$STATE/calls" > "$tmp/diffh1"; then
  pass "secondary, empty ssh/: the authority is generated once, and no PKI path is called"
else
  fail "secondary, empty ssh/: exit $(cat "$tmp/run-h1/rc"); $(cat "$tmp/diffh1" "$tmp/run-h1/out")"
fi
pol="$(policy_of "$tmp/secondary" pki-bootstrap)"
{ sed -n -E 's/^token=[^ ]+ \[(write|read)\] (\[-[^]]*\] )*\[([^]]*)\].*$/\1 \3/p' "$STATE/calls" | grep -v -x -F "write auth/kubernetes/login" || true; } > "$tmp/used-h1"
got=""
while read -r op p; do [ "$(grants "$pol" "$p" "$([ "$op" = read ] && echo read || echo update)")" = yes ] || got+=" $op:$p"; done < "$tmp/used-h1"
grep -oE '^path "[^"]+"' <<<"$pol" | sed -e 's/^path "//' -e 's/"$//' | sort -u > "$tmp/granted-h1"
cut -d' ' -f2 "$tmp/used-h1" | sort -u > "$tmp/usedp-h1"
[ -s "$tmp/used-h1" ] && [ -z "$got" ] && diff "$tmp/granted-h1" "$tmp/usedp-h1" > /dev/null \
  && pass "secondary: policy pki-bootstrap grants exactly the paths the script reads and writes, each with its capability" \
  || fail "secondary: not granted:${got:- none}; granted $(tr '\n' ' ' < "$tmp/granted-h1"), used $(tr '\n' ' ' < "$tmp/usedp-h1")"
: > "$STATE/calls"; run h2
[ "$(cat "$tmp/run-h2/rc")" = 0 ] && [ "$(writes)" = 0 ] && grep -qF '[read] [-field=public_key] [ssh/config/ca]' "$STATE/calls" \
  && pass "secondary: a second run reads the authority and writes nothing" || fail "secondary, second run: exit $(cat "$tmp/run-h2/rc"), $(writes) writes; $(cat "$tmp/run-h2/out")"
EMPTY_LINES=$'Code: 400. Errors:\n\n* no default issuer currently configured'
HEAD_LINES="Error reading ssh/config/ca: Error making API request."$'\n\n'"URL: GET https://openbao.openbao.svc.cluster.local:8202/v1/ssh/config/ca"
SSH_READ="answer whether ssh/ holds an authority, nothing is written before it does, next try in 10 seconds"
fresh sh3; run h3 MAX_SLEEPS=80 CA_ODD_RC=2 CA_ODD_OUT="$HEAD_LINES"$'\nCode: 403. Errors:\n\n* permission denied'
waits h3 "$SSH_READ (exit 2)" "* permission denied" "secondary: a refused read (403) is asked again, nothing written"
fresh sh4; run h4 MAX_SLEEPS=80 CA_ODD_RC=2 CA_ODD_OUT="No value found at ssh/config/ca"
waits h4 "$SSH_READ (exit 2)" "No value found at ssh/config/ca" "secondary: ssh/ not mounted yet (404, no value) is asked again, nothing written"
fresh sh5; run h5 MAX_SLEEPS=80 CA_ODD_RC=2 CA_ODD_OUT="$HEAD_LINES"$'\nCode: 502. Raw Message:\n\n* no default issuer currently configured'
waits h5 "$SSH_READ (exit 2)" "Code: 502. Raw Message:" "secondary: a 502 that quotes the empty answer is asked again, nothing written"
fresh sh6; run h6 MAX_SLEEPS=80 CA_ODD_RC=1 CA_ODD_OUT="$HEAD_LINES"$'\n'"$EMPTY_LINES"
waits h6 "$SSH_READ (exit 1)" "* no default issuer currently configured" "secondary: the empty answer with exit code 1, not 2, is asked again, nothing written"
fresh sh7; run h7 MAX_SLEEPS=80 CA_ODD_RC=2 CA_ODD_OUT="$HEAD_LINES"$'\nCode: 400. Errors:\n\n* proxy: no default issuer currently configured'
waits h7 "$SSH_READ (exit 2)" "* proxy: no default issuer currently configured" "secondary: a 400 with another error line is asked again, nothing written"
fresh sh9; run h9 CA_ODD_OUT="$HEAD_LINES"$'\nCode: 503. Errors:\n\n* Vault is sealed' FAIL_FIRST=2 MAX_SLEEPS=80
n="$(grep -c 'generate_signing_key' "$STATE/calls" || true)"
[ "$(cat "$tmp/run-h9/rc")" = 0 ] && [ "$n" = 1 ] && [ "$(grep -cF "$SSH_READ" "$tmp/run-h9/out")" = 2 ] \
  && pass "secondary: a store sealed for two tries of the read and then open: the same container goes on and makes one authority" || fail "secondary, sealed store: exit $(cat "$tmp/run-h9/rc"), $n authorities; $(head -n 5 "$tmp/run-h9/out")"
fresh sh8; run h8 CA_ODD_RC=2 CA_ODD_OUT="$HEAD_LINES"$'\n'"$EMPTY_LINES"
[ "$(cat "$tmp/run-h8/rc")" = 0 ] && [ -f "$STATE/ssh.ca" ] && pass "secondary: the stand-in's empty answer given through the same path is read as empty (the cases above differ only in the line they change)" \
  || fail "secondary: the exact empty answer was not read as empty: exit $(cat "$tmp/run-h8/rc"); $(cat "$tmp/run-h8/out")"

echo "[bp-openbao] P10: a secondary region's intermediates, signed by the primary (SEC-252)"
d="$tmp/primary2p"
JWKS="https://bao-secondary.$domain/v1/identity/oidc/.well-known/keys"
same "primary: mount jwt-pki-secondary" "$d/p/sys.auth.jwt-pki-secondary.json" '{"type":"jwt","description":"SEC-252 peer-region intermediate signing (bp-openbao)"}'
# SEC-330: the peer's issuer is its address at the kit's stage (slot 08: both-clients-plain); at tls the TLS one.
same "primary: jwt-pki-secondary checks the peer's keys, fetched over bao-secondary.<domain>, and its cluster issuer" "$d/p/auth.jwt-pki-secondary.config.json" \
  "{\"jwks_url\":\"$JWKS\",\"bound_issuer\":\"http://openbao-secondary.openbao.svc.cluster.local:8200/v1/identity/oidc\"}"
mkdir -p "$tmp/primary2t"
helm template openbao "$chart_dir" --namespace openbao -f "$d/values.yaml" --set listenerStage=tls > "$tmp/primary2t/render.yaml"
desired "$tmp/primary2t"
same "primary at stage tls: jwt-pki-secondary checks the peer's TLS issuer" "$tmp/primary2t/p/auth.jwt-pki-secondary.config.json" \
  "{\"jwks_url\":\"$JWKS\",\"bound_issuer\":\"https://openbao-secondary.openbao.svc.cluster.local:8202/v1/identity/oidc\"}"
same "primary: role pki-sign takes only the peer's token for openbao-pki and gives a token of one use for 5m" "$d/p/auth.jwt-pki-secondary.role.pki-sign.json" \
  '{"role_type":"jwt","bound_audiences":["openbao-pki"],"user_claim":"sub","bound_claims":{"openova_region":"secondary"},"token_policies":["pki-sign-intermediate-secondary"],"token_ttl":"5m","token_max_ttl":"5m","token_num_uses":1}'
PKI_SIGN="path \"pki-root/root/sign-intermediate\" {
  capabilities = [\"update\"]
  allowed_parameters = {
    \"csr\" = []
    \"common_name\" = [\"$domain secondary intermediate\", \"$domain secondary partner intermediate\"]
    \"ttl\" = [\"8760h\"]
  }
}"
got="$(policy_of "$d" pki-sign-intermediate-secondary)"
[ "$got" = "$PKI_SIGN" ] && pass "primary: policy pki-sign-intermediate-secondary signs only the peer's two names, for 8760h" || fail "primary: policy pki-sign-intermediate-secondary is: $got"
for op in "mount sys/auth/jwt-pki-secondary" "write auth/jwt-pki-secondary/config" "write sys/policies/acl/pki-sign-intermediate-secondary" "write auth/jwt-pki-secondary/role/pki-sign"; do
  [ -n "$(line_of "$d" "$op $JWKS")" ] && pass "primary: '$op', probed on the peer's keys" || fail "primary: no line '$op $JWKS'"
done
before "$d" "mount sys/auth/jwt-pki-secondary $JWKS" "write auth/jwt-pki-secondary/config $JWKS" "primary: jwt-pki-secondary is mounted before its config"
before "$d" "write auth/jwt-pki-secondary/config $JWKS" "write auth/jwt-pki-secondary/role/pki-sign $JWKS" "primary: the config of jwt-pki-secondary before its role"
before "$d" "write sys/policies/acl/pki-sign-intermediate-secondary $JWKS" "write auth/jwt-pki-secondary/role/pki-sign $JWKS" "primary: policy pki-sign-intermediate-secondary before role pki-sign"
n="$(grep -cF openbao-pki "$d/manifest" || true)"; c="$(jq -r '.allowed_client_ids | index("openbao-pki") // "none"' "$d/p/identity.oidc.key.openbao-peer-push.json" 2>/dev/null || echo unread)"
[ "$n" = 0 ] && [ "$c" = none ] && pass "primary: no identity role openbao-pki and no such client on its key" || fail "primary: $n lines name openbao-pki, the key's client index is $c"
[ "$(policy_of "$d" pki-bootstrap)" = "$BOOT_POLICY" ] && pass "primary: policy pki-bootstrap is the primary's" || fail "primary: policy pki-bootstrap is: $(policy_of "$d" pki-bootstrap)"
n="$(cat "$tmp/primary/manifest" "$tmp/primary2/manifest" "$tmp/secondary/manifest" | grep -cE 'jwt-pki|openbao-pki' || true)"
[ "$n" = 0 ] && pass "regions not named by id (one region, two by key only): no line names jwt-pki or openbao-pki" || fail "$n lines name jwt-pki or openbao-pki without peers"
# The same two regions with no pki.domain, and a secondary whose primary is not a peer: nothing to
# address the other region by, so neither side opens or takes a signing route.
for v in primary2p:primary2nd:pki.domain=:primary2 secondary2p:secondary2nd:pki.domain=:secondary secondary2p:secondary2x:pki.primaryRegion=elsewhere:secondary; do
  IFS=: read -r src dst set base <<< "$v"; d="$tmp/$dst"; mkdir -p "$d"
  helm template openbao "$chart_dir" --namespace openbao -f "$tmp/$src/values.yaml" --set "$set" > "$d/render.yaml" 2> "$d/err" || die "$dst: render failed: $(cat "$d/err")"
  desired "$d"
  n="$(cat "$d/manifest" "$d"/p/* | grep -cE 'jwt-pki|openbao-pki([^-]|$)|pki-sign-intermediate' || true)"
  a="$(grep -c PRIMARY_ADDR "$d/render.yaml" || true)"
  k="$(grep -c 'jwt-peer-' "$d/manifest" || true)"
  b="$(policy_of "$d" pki-bootstrap)"
  [ "$n" = 0 ] && [ "$a" = 0 ] && [ "$k" -gt 0 ] && [ "$b" = "$(policy_of "$tmp/$base" pki-bootstrap)" ] \
    && pass "$dst ($set): no signing route, login or token, no primary address, policy pki-bootstrap as in $base, the peer push still there" \
    || fail "$dst ($set): $n lines name a signing route, login or token; $a name PRIMARY_ADDR; $k peer-push lines; policy pki-bootstrap: $b"
done
for r in primary primary2 primary2p primary2nd; do waits_for_authority "$r" no; done
for r in secondary secondary2p secondary2nd secondary2x; do waits_for_authority "$r" yes; done
d="$tmp/secondary2p"
same "secondary: identity role openbao-pki names this region and lives 5m" "$d/p/identity.oidc.role.openbao-pki.json" '{"key":"openbao-peer-push","client_id":"openbao-pki","ttl":"5m","template":"{\"openova_region\":\"secondary\"}"}'
c="$(jq -r '.allowed_client_ids | index("openbao-pki") // "none"' "$d/p/identity.oidc.key.openbao-peer-push.json" 2>/dev/null || echo unread)"
[ "$c" != none ] && [ "$c" != unread ] && pass "secondary: the key signs tokens for client openbao-pki" || fail "secondary: the key's client index of openbao-pki is $c"
REMOTE_POLICY=""
for p in pki/intermediate/generate/internal pki/intermediate/set-signed pki-partner/intermediate/generate/internal pki-partner/intermediate/set-signed; do
  REMOTE_POLICY+="path \"$p\" {"$'\n''  capabilities = ["create", "update"]'$'\n''}'$'\n'
done
REMOTE_POLICY+='path "identity/oidc/token/openbao-pki" {'$'\n''  capabilities = ["read"]'$'\n''}'$'\n'"$LISTENER_POLICY$SSH_BOOT_POLICY"
[ "$(policy_of "$d" pki-bootstrap)" = "$REMOTE_POLICY" ] && pass "secondary: policy pki-bootstrap is its two intermediates, the token read and ssh/, nothing of pki-root/" \
  || fail "secondary: policy pki-bootstrap is: $(policy_of "$d" pki-bootstrap)"
n="$(grep -cE 'jwt-pki|pki-root' "$d/manifest" || true)"
[ -s "$d/manifest" ] && [ "$n" = 0 ] && pass "secondary: no line names jwt-pki or pki-root" || fail "secondary: $n lines name jwt-pki or pki-root"
yq ea -N 'select(.kind == "Job" and .metadata.name != "openbao-listener-ca") | .spec.template.spec.containers[0].env[] | .name + "=" + .value' "$d/render.yaml" > "$d/env"
for kv in "PRIMARY_ADDR=https://bao-primary.$domain" "DOMAIN=$domain" "REGION=secondary" "INTERMEDIATE_TTL=8760h"; do
  grep -qxF "$kv" "$d/env" && pass "secondary: the Job has $kv" || fail "secondary: the Job has no $kv: $(tr '\n' ' ' < "$d/env")"
done
n="$(yq ea '[select(.kind == "Job" and .metadata.name != "openbao-listener-ca")] | length' "$d/render.yaml")"
r="$(grep -c '^ROOT_TTL=' "$d/env" || true)"
[ "$n" = 1 ] && [ "$r" = 0 ] && pass "secondary: one Job, with no root lifetime" || fail "secondary: $n Jobs, $r root lifetimes"
# The peers' listener authorities come from the network registry before a public name answers: the
# CronJob's account may read that one ConfigMap, and only where it is given peers. The one other
# object of the chart in flux-system is openbao-client-vars, which grants nothing (SEC-330).
for v in primary2p secondary2p primary; do
  yq -N -o=json -I=0 'select(.metadata.namespace == "flux-system" and ((.kind == "ConfigMap" and .metadata.name == "openbao-client-vars") | not)) | del(.apiVersion) | .metadata |= .name' "$tmp/$v/render.yaml" > "$tmp/$v/registry-rbac"
done
RBAC='{"kind":"Role","metadata":"openbao-listener-ca-registry","rules":[{"apiGroups":[""],"resources":["configmaps"],"resourceNames":["sovereign-network-registry"],"verbs":["get"]}]}
{"kind":"RoleBinding","metadata":"openbao-listener-ca-registry","roleRef":{"apiGroup":"rbac.authorization.k8s.io","kind":"Role","name":"openbao-listener-ca-registry"},"subjects":[{"kind":"ServiceAccount","name":"openbao-listener-ca","namespace":"openbao"}]}'
for v in primary2p secondary2p; do
  [ "$(cat "$tmp/$v/registry-rbac")" = "$RBAC" ] && pass "$v: the listener-ca account reads the network registry and nothing else in flux-system" \
    || fail "$v: the objects in flux-system are: $(cat "$tmp/$v/registry-rbac")"
done
[ ! -s "$tmp/primary/registry-rbac" ] && pass "one region: no access to flux-system" || fail "one region: the objects in flux-system are: $(cat "$tmp/primary/registry-rbac")"
# The secondary's script against the stand-in; the primary region answers at PRIMARY_ADDR.
script_of "$d" > "$d/bootstrap.sh"
mapfile -t jobenv < "$d/env"
script_file="$d/bootstrap.sh"
CN2="$domain secondary intermediate"
PCN2="$domain secondary partner intermediate"
W="$tmp/run-r1/work"
fresh sr1; touch "$STATE/primary.root"; run r1
cat > "$tmp/wantr1" <<EOF
$LOGIN
token=s.fake [read] [-field=public_key] [ssh/config/ca]
token=s.fake [write] [ssh/config/ca] [generate_signing_key=true]
token=s.fake [list] [pki/issuers]
token=s.fake [write] [-field=csr] [pki/intermediate/generate/internal] [common_name=$CN2] [key_type=ec] [key_bits=256]
token=s.fake [read] [-field=token] [identity/oidc/token/openbao-pki]
@primary token=none [write] [-field=token] [auth/jwt-pki-secondary/login] [role=pki-sign] [jwt=@$W/id.jwt]
@primary token=s.sign-1 [write] [-format=json] [pki-root/root/sign-intermediate] [csr=@$W/csr.pem] [common_name=$CN2] [ttl=8760h]
token=s.fake [write] [pki/intermediate/set-signed] [certificate=@$W/bundle.pem]
token=s.fake [list] [pki-partner/issuers]
token=s.fake [write] [-field=csr] [pki-partner/intermediate/generate/internal] [common_name=$PCN2] [key_type=ec] [key_bits=256]
token=s.fake [read] [-field=token] [identity/oidc/token/openbao-pki]
@primary token=none [write] [-field=token] [auth/jwt-pki-secondary/login] [role=pki-sign] [jwt=@$W/id.jwt]
@primary token=s.sign-2 [write] [-format=json] [pki-root/root/sign-intermediate] [csr=@$W/partner-csr.pem] [common_name=$PCN2] [ttl=8760h]
token=s.fake [write] [pki-partner/intermediate/set-signed] [certificate=@$W/partner-cert.pem]
token=s.fake [read] [-field=certificate] [pki/issuer/openbao-listener]
token=s.fake [write] [-field=mapping] [pki/issuers/import/cert] [pem_bundle=@$W/listener-ca-1.pem]
token=s.fake [write] [pki/issuer/0a1b2c] [issuer_name=openbao-listener] [usage=read-only]
token=s.fake [token] [revoke] [-self]
EOF
if [ "$(cat "$tmp/run-r1/rc")" = 0 ] && diff "$tmp/wantr1" "$STATE/calls" > "$tmp/diffr1"; then
  pass "secondary, empty store: each intermediate's request made here, signed at the primary after a login with the identity token alone, set here"
else
  fail "secondary, empty store: exit $(cat "$tmp/run-r1/rc"); $(cat "$tmp/diffr1" "$tmp/run-r1/out")"
fi
[ "$(cat "$STATE/set-signed" 2>/dev/null)" = "$(printf 'ROOT-SIGNED(CSR-pki-1)\nROOT-CERT')" ] && [ "$(cat "$STATE/partner-set-signed" 2>/dev/null)" = "ROOT-SIGNED(CSR-pki-partner-1)" ] \
  && pass "secondary: each mount sets exactly its own request, signed by the primary's root, and pki/ the root's own certificate behind it" \
  || fail "secondary: set-signed got $(cat "$STATE/set-signed" 2>/dev/null), pki-partner/ got $(cat "$STATE/partner-set-signed" 2>/dev/null)"
pol="$(policy_of "$d" pki-bootstrap)"
{ sed -n -E 's/^token=[^ ]+ \[(write|read)\] (\[-[^]]*\] )*\[([^]]*)\].*$/\1 \3/p' "$STATE/calls" | grep -v -x -F "write auth/kubernetes/login" || true; } > "$tmp/used-r1"
got=""
while read -r op p; do [ "$(grants "$pol" "$p" "$([ "$op" = read ] && echo read || echo update)")" = yes ] || got+=" $op:$p"; done < "$tmp/used-r1"
grep -oE '^path "[^"]+"' <<<"$pol" | sed -e 's/^path "//' -e 's/"$//' | sort -u > "$tmp/granted-r1"
cut -d' ' -f2 "$tmp/used-r1" | issuer_path | sort -u > "$tmp/usedp-r1"
[ -s "$tmp/used-r1" ] && [ -z "$got" ] && diff "$tmp/granted-r1" "$tmp/usedp-r1" > /dev/null \
  && pass "secondary: policy pki-bootstrap grants exactly the paths the script reads and writes here, each with its capability" \
  || fail "secondary: not granted:${got:- none}; granted $(tr '\n' ' ' < "$tmp/granted-r1"), used $(tr '\n' ' ' < "$tmp/usedp-r1")"
: > "$STATE/calls"; run r2
n="$(grep -c '^@primary' "$STATE/calls" || true)"
[ "$(cat "$tmp/run-r2/rc")" = 0 ] && [ "$(writes)" = 0 ] && [ "$n" = 0 ] && pass "secondary: a second run writes nothing and calls no primary" || fail "secondary, second run: exit $(cat "$tmp/run-r2/rc"), $(writes) writes, $n calls at the primary"
fresh sr3; touch "$STATE/primary.root"; run r3 SIGN_FAILS=all MAX_SLEEPS=13
n="$(grep -c 'sign-intermediate' "$STATE/calls" || true)"
l="$(grep -cF "https://bao-primary.$domain has not signed \"$CN2\" for " "$tmp/run-r3/out" || true)"
if [ "$(cat "$tmp/run-r3/rc")" != 0 ] && [ "$l" = 3 ] && grep -qF "for 120 seconds, trying on: Error writing data to auth/jwt-pki-secondary/login" "$tmp/run-r3/out" \
  && [ ! -e "$STATE/set-signed" ] && [ "$n" = 0 ] && [ "$(cat "$STATE/sign-logins")" = 13 ] && [ -f "$STATE/ssh.ca" ]; then
  pass "secondary: a login refused for 130 seconds is tried on until the container is stopped, its error in the log once a minute, nothing signed or set, the SSH authority there"
else
  fail "secondary, login refused: exit $(cat "$tmp/run-r3/rc"), $n signs, $(cat "$STATE/sign-logins" 2>/dev/null) logins; $(cat "$tmp/run-r3/out")"
fi
# The container starts again in the same pod: the same work folder, the primary bound by now.
run r3
n="$(grep -c 'pki/intermediate/generate' "$STATE/calls" || true)"
[ "$(cat "$tmp/run-r3/rc")" = 0 ] && [ "$n" = 1 ] && [ "$(cat "$STATE/set-signed" 2>/dev/null)" = "$(printf 'ROOT-SIGNED(CSR-pki-1)\nROOT-CERT')" ] \
  && pass "secondary: a container started again signs the one request the stopped one left" \
  || fail "secondary, started again: exit $(cat "$tmp/run-r3/rc"), $n requests, set-signed $(cat "$STATE/set-signed" 2>/dev/null); $(cat "$tmp/run-r3/out")"
fresh sr7; touch "$STATE/primary.root"; run r7 SIGN_FAILS=3 EXPIRES_AFTER=2 MAX_SLEEPS=20
[ "$(cat "$tmp/run-r7/rc")" = 0 ] && [ "$(cat "$STATE/logins")" = 2 ] && [ "$(cat "$STATE/set-signed" 2>/dev/null)" = "$(printf 'ROOT-SIGNED(CSR-pki-1)\nROOT-CERT')" ] \
  && pass "secondary: the token of this region expired during the wait, one new login goes on" \
  || fail "secondary, expired token: exit $(cat "$tmp/run-r7/rc"), $(cat "$STATE/logins") logins; $(cat "$tmp/run-r7/out")"
fresh sr4; touch "$STATE/primary.root"; run r4 SIGN_FAILS=2
n="$(grep -c 'pki/intermediate/generate' "$STATE/calls" || true)"
[ "$(cat "$tmp/run-r4/rc")" = 0 ] && [ "$n" = 1 ] && [ "$(cat "$STATE/set-signed" 2>/dev/null)" = "$(printf 'ROOT-SIGNED(CSR-pki-1)\nROOT-CERT')" ] && [ "$(cat "$STATE/sign-logins")" = 4 ] \
  && pass "secondary: a login refused twice (the primary not bound yet) is tried again, on the one request" \
  || fail "secondary, login refused twice: exit $(cat "$tmp/run-r4/rc"), $n requests, $(cat "$STATE/sign-logins" 2>/dev/null) logins; $(cat "$tmp/run-r4/out")"
fresh sr5; run r5 MAX_SLEEPS=3
[ "$(cat "$tmp/run-r5/rc")" != 0 ] && grep -qF "https://bao-primary.$domain has not signed \"$CN2\" for 0 seconds, trying on: Error writing data: permission denied" "$tmp/run-r5/out" && [ ! -e "$STATE/set-signed" ] \
  && pass "secondary: a primary without its root is waited for, nothing set" || fail "secondary, primary without root: exit $(cat "$tmp/run-r5/rc"); $(cat "$tmp/run-r5/out")"

echo "[bp-openbao] P12: a secondary whose primary answers no login yet takes the intermediates its parent sets (SEC-252)"
for ended in "" 1; do
  fresh "sr8$ended"; run "r8$ended" SIGN_FAILS=all PARENT_SETS=2 LOOKUP_ENDED="$ended" MAX_SLEEPS=8
  want=1; [ -z "$ended" ] || want=2
  if [ "$(cat "$tmp/run-r8$ended/rc")" = 0 ] && [ "$(cat "$STATE/sign-logins")" = 2 ] && [ "$(cat "$STATE/logins")" = "$want" ] \
    && [ ! -e "$STATE/set-signed" ] && [ ! -e "$STATE/partner-set-signed" ] && [ -f "$STATE/listener.issuer" ]; then
    pass "secondary: the wait ends at the issuer the parent set, nothing set over it, the listener CA imported ($want login(s) here)"
  else
    fail "secondary, set by the parent: exit $(cat "$tmp/run-r8$ended/rc"), $(cat "$STATE/sign-logins" 2>/dev/null) tries, $(cat "$STATE/logins") logins; $(cat "$tmp/run-r8$ended/out")"
  fi
done

echo "[bp-openbao] P11: a login at the primary that answers no token is a refusal (SEC-252)"
fresh sr6; touch "$STATE/primary.root"; run r6 SIGN_EMPTY=1 MAX_SLEEPS=3
n="$(grep -c 'sign-intermediate' "$STATE/calls" || true)"
if [ "$(cat "$tmp/run-r6/rc")" != 0 ] && grep -qF "https://bao-primary.$domain has not signed \"$CN2\" for 0 seconds, trying on: " "$tmp/run-r6/out" \
  && [ ! -e "$STATE/set-signed" ] && [ "$n" = 0 ] && [ "$(cat "$STATE/sign-logins")" = 3 ]; then
  pass "secondary: a login that exits 0 with no token is tried 3 times, the root never asked to sign, nothing set"
else
  fail "secondary, login with no token: exit $(cat "$tmp/run-r6/rc"), $n signs, $(cat "$STATE/sign-logins" 2>/dev/null) logins; $(cat "$tmp/run-r6/out")"
fi

[ "$FAIL" = 0 ] || { echo "FAIL: bp-openbao internal PKI"; exit 1; }
echo "PASS: bp-openbao internal PKI"
