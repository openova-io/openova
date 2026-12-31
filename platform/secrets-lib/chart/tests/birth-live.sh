#!/usr/bin/env bash
# secrets-lib — the birth Job against two REAL OpenBao servers (SEC-200,
# SEC-140).
#
# Two `bao server -dev` processes stand for two regions, A (the primary) and
# B. Each is configured by bp-openbao's own reconciler
# (platform/openbao/chart/files/openbao-config-reconcile.sh) from bp-openbao's
# own desired state, rendered for its region of a two-region registry with
# peerTrust.birthNamespaces [acme] and the birthReaders of acme (L12). The birth script and plan are cut from the
# render of a chart that uses this library in namespace acme, in region A:
#
#   L1  first run: exit 0; the shared value acme/shared/token/e1 is present
#       in A AND in B, at version 1, the same 40 characters (4 symbols); the
#       value of this region only (acme/sa/app/key/e1) is in A and not in B;
#   L2  second run: exit 0, writes nothing, fails on no region: every
#       version and value is unchanged, the log says present for each region;
#   L3  the rights: the Job's token in A reads no value and cannot mint the
#       identity token of another listed namespace (other2); its token in B
#       (identity token of A, role secrets-birth-acme on B's jwt-peer-<A>)
#       may create below mounted/data/acme/ and is refused reading,
#       overwriting, listing and creating below another namespace;
#   L4  a peer that lost the value: the run rewrites it there, fails with exit
#       3 and names region B;
#   L5  a peer that is not there yet: while nothing listens at B's address, and
#       then while B's store does not know this region (a login mount without
#       this role), the run logs on every try the region and its answer and
#       writes nothing in A or B; once B accepts the login the same run writes
#       one value in both (version 1), exit 0;
#   L6  a namespace that peerTrust.birthNamespaces does not list (other): no
#       identity token for the peers, exit 1, nothing is written in A;
#   L7  a named key and a placeholder (SEC-201), after every run above: the
#       placeholder acme/sa/axon/model-credential/e1 holds exactly
#       {"document":""} at version 1 in A and is absent in B; the shared
#       placeholder acme/shared/seed/e1 holds {"document":""} in A and B; the
#       value with key token holds only that key, 24 characters; the values
#       without the new fields hold only the key password, as before;
#   L8  a writer with update rights replaces the placeholder: a run of the
#       two placeholder lines writes nothing, exit 0, the real document stays
#       at version 2, and the shared placeholder alone still reaches B;
#   L9  the namespace input (SEC-217): the chart, released in acme, names
#       namespace org-services; its Job, account and plan render there and
#       the plan holds only org-services/sa/auth/auth-signing/e1. A birth Job
#       of acme given that plan is refused the create right (exit 1, nothing
#       written); the Job of org-services writes it (32 characters, version 1);
#   L10 seedFrom (SEC-226), the plan and Role of a chart of five seeded
#       values: a path that is absent gets the key of the Secret that exists
#       (a shared one in A and B), a new random value of the stated length
#       (43) when the Secret does not exist; a path that holds a value keeps
#       it and its Secret, which differs, is not read (the stand-in token may
#       not read it, so a read fails the run); no value reaches the log; a
#       second run, its token revoked, writes and reads nothing; a Secret
#       without the key, an empty value, a value with a trailing newline (not
#       printable ASCII) and a Secret the token may not read (403) fail the
#       run (exit 1) with nothing written, not even the absent path before
#       the seed in the plan, never a random value;
#   L11 seedFrom on a synced value (SEC-254), the seed Job of a chart of
#       three seeded synced values (mount secret, the same API stand-in): a
#       shared value gets the Secret's key at openova/apps/acme/<name>/e1 in
#       A and B, an unshared one a new random value of 43 in A only (no
#       Secret), one whose path holds a value keeps it, its Secret unread;
#       role eso-ns of acme (the ExternalSecret's reader) reads the seed in A
#       and B; the Job's token in A and in B reads no value there, overwrites
#       none and is refused another namespace's path; a second run, its API
#       token revoked, writes and reads nothing;
#   L12 readers (SEC-225), the seed Job of a chart of two seeded synced values
#       read in other namespaces, as the rendered role
#       secrets-birth-readers-acme (bp-openbao birthReaders): the shared one
#       gets the Secret's key at its path and at its readers' paths
#       openova/apps/external-dns/... and openova/apps/powerdns-admin/... in A
#       and B, the unshared one a new value at its path and its reader's in A
#       only; role eso-ns of external-dns reads its own prefix and no other;
#       the Job's token in A and B creates at a reader's path and is refused
#       reading, its metadata, overwriting and an unlisted path, and role
#       secrets-birth is refused the reader's path; a second run, its API
#       token revoked, writes and reads nothing; a reader that lost its value
#       in B, a reader's path another writer holds while the value's is
#       absent, and a reader that birthReaders does not list fail the run
#       (exit 1) with nothing written;
#   L13 perRelease (SEC-264), releases blog-a and blog-b of one chart in acme:
#       each birth Job writes its own shared value at
#       acme/sa/wordpress/<release>-db-password/e1 in A and B, two values;
#       a second run writes nothing; the Pod's account wordpress reads it as
#       the rendered policy workload, another account is refused;
#   L14 a store from before the per-release account (role secrets-birth
#       binds only secrets-birth): the Job of account fx-secrets-birth is
#       refused with "service account name not authorized" (403), logs in
#       again every LOGIN_WAIT_SECONDS with nothing written in A or B, and,
#       once the role binds the rendered names, writes acme/shared/late/e1 in
#       A and B (version 1, one value); a 403 for another reason fails the run
#       at once (exit 1), nothing written.
#   L15 a follower region (primary false, values pushed): while the mounted
#       Secret of a received value holds epoch 1 and the plan wants epoch 2,
#       the Job writes nothing and logs only that it waits, once a second;
#       once the Secret holds epoch 2 it writes the readers' e2 paths from the
#       e2 value (a reader's path that holds a value is kept); a second run
#       writes nothing; a reader of a local value that holds a value while the
#       value's path is absent: exit 1, nothing written.
#   L16 the birth Job of that follower: its mountedCopies copy of a received
#       value waits the same way (epoch 1 held, nothing written) and, at
#       epoch 2, is written from the e2 value; a second run writes nothing.
#
# The stand-ins: the Job and the reconciler log in through a `jwt` mount
# (login-jwt) instead of Kubernetes TokenReview (there is no API server here;
# the login request has the same shape); L10 reads its Secrets from a KV
# mount at the API's path (below), over plain HTTP, so the CA is not used. The Job's stand-in role carries the
# policies of the rendered role secrets-birth, binds its service account
# names as globs (bound_claims_type glob; the Job's token names the rendered
# Job's account, fx-secrets-birth, and L3 shows another name refused) and maps
# the token's claims to the alias metadata service_account_namespace and
# service_account_name, as Kubernetes auth does (the same stand-in as
# tests/e2e/bp-openbao-config-live.sh).
#
# Tools: bash, helm, jq, openssl, curl, wget, tar. The bao binary: BAO_BIN,
# else the OpenBao release tarball of OPENBAO_VERSION (the version the
# bp-openbao chart runs) is downloaded once into the temporary directory.
set -euo pipefail

LIB="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
ROOT="$(cd "$LIB/../../.." && pwd)"
OB="$ROOT/platform/openbao/chart"
OPENBAO_VERSION="${OPENBAO_VERSION:-2.7.2}"
for t in helm jq openssl curl wget tar; do command -v "$t" >/dev/null || { echo "FAIL: $t required"; exit 2; }; done
TMP="$(mktemp -d)"
PIDS=()
cleanup() { for p in "${PIDS[@]:-}"; do [ -n "$p" ] && { kill "$p" 2>/dev/null || true; }; done; rm -rf "$TMP"; }
trap cleanup EXIT
FAIL=0
pass() { echo "  PASS  $1"; }
fail() { echo "  FAIL  $1"; FAIL=1; }
die() { echo "FATAL: $1"; for f in "$TMP"/*.log; do [ -f "$f" ] || continue; echo "--- $f"; tail -20 "$f"; done; exit 1; }

# ── the bao binary ────────────────────────────────────────────────────────
mkdir -p "$TMP/bin"
if [ -n "${BAO_BIN:-}" ]; then
  ln -s "$BAO_BIN" "$TMP/bin/bao"
else
  url="https://github.com/openbao/openbao/releases/download/v${OPENBAO_VERSION}/openbao_${OPENBAO_VERSION}_linux_amd64.tar.gz"
  curl -sSfL --retry 3 --max-time 300 -o "$TMP/bao.tgz" "$url" || die "downloading $url failed"
  tar -xzf "$TMP/bao.tgz" -C "$TMP/bin" bao || die "the tarball holds no bao"
fi
export PATH="$TMP/bin:$PATH"
bao version >/dev/null || die "bao does not run"
printf 'tries = 2\ntimeout = 10\n' > "$TMP/wgetrc"; export WGETRC="$TMP/wgetrc"

# ── the two dev servers ───────────────────────────────────────────────────
# devserver <a|b>: starts one and sets URL to its address. It binds port 0, so
# the kernel assigns the port at the bind and two runs on one machine never
# share one. Its own log names the port: the banner prints port 0 as the
# listener's address, and the assigned port + 1 as its cluster address (when
# that one is taken the server serves on without it). Each server writes its
# root token to a file of its own, whatever BAO_TOKEN_PATH the caller has set.
devserver() {
  local pid port="" log="$TMP/dev-$1.log"
  mkdir -p "$TMP/home-$1"
  HOME="$TMP/home-$1" BAO_TOKEN_PATH="$TMP/home-$1/token" bao server -dev -dev-root-token-id=root -dev-listen-address=127.0.0.1:0 > "$log" 2>&1 & pid=$!; PIDS+=("$pid")
  for _ in $(seq 120); do
    kill -0 "$pid" 2>/dev/null || die "the dev server $1 ended"
    port="$(sed -n 's/^ *Listener 1: tcp (addr: "127\.0\.0\.1:0", cluster address: "127\.0\.0\.1:\([0-9]*\)".*/\1/p' "$log")"
    if [ -n "$port" ]; then
      URL="http://127.0.0.1:$((port - 1))"
      if curl -s -o /dev/null --max-time 5 "$URL/v1/sys/health"; then return 0; fi
    fi
    sleep 0.5
  done
  die "the dev server $1 did not come up (cluster port in its log: '${port:-none}')"
}
A="hw-me-east-215-a-rtz-prod"; B="hw-me-east-215-b-rtz-prod"
devserver a; AURL="$URL"
devserver b; BURL="$URL"
# A peer is named by its TLS listener: a fresh install renders stage tls.
host() { printf 'https://openbao-%s.openbao.svc.cluster.local:8202' "$1"; }

# ── bp-openbao's desired state for each region ────────────────────────────
(cd "$OB" && { ls charts/*.tgz >/dev/null 2>&1 || helm dependency build >/dev/null; }) || die "helm dependency build of bp-openbao failed"
REG='[{"cloudRegion":"'"$A"'"},{"cloudRegion":"'"$B"'"}]'
for r in A B; do
  self="$A"; [ "$r" = B ] && self="$B"
  jq -n --arg s "$self" --arg g "$REG" '{baoAddress: "http://x", peerTrust: {selfRegion: $s, regions: $g, birthNamespaces: ["acme", "other2"]},
    birthReaders: [{namespace: "acme", readers: ["external-dns/pdns-api", "powerdns-admin/pdns-api-credentials", "catalyst/acme-local"]}]}' > "$TMP/ob-$r.json"
  helm template openbao "$OB" --namespace openbao -f "$TMP/ob-$r.json" --show-only templates/config-reconciler.yaml > "$TMP/ob-$r.yaml"
  d="$TMP/desired-$r"; mkdir -p "$d"
  awk '/^  manifest: \|/ { on = 1; next } on && /^  [^ ]/ { exit } on { sub(/^    /, ""); if ($0 != "") print }' "$TMP/ob-$r.yaml" > "$d/manifest"
  grep -E '^  [A-Za-z0-9._-]+\.json: "' "$TMP/ob-$r.yaml" | while IFS= read -r line; do
    k="${line#  }"; k="${k%%: *}"
    printf '%s' "${line#*: }" | jq -r . | sed "s|$(host "$A")|$AURL|g; s|$(host "$B")|$BURL|g" > "$d/$k"
  done
  [ -s "$d/manifest" ] && [ -s "$d/auth.kubernetes.role.secrets-birth.json" ] || die "the desired state of $r has no role secrets-birth"
done
sed "s|$(host "$A")|$AURL|g; s|$(host "$B")|$BURL|g" -i "$TMP/desired-A/manifest" "$TMP/desired-B/manifest"

# ── the birth Job of a chart in namespace acme, region A ─────────────────
FX="$TMP/fx"; mkdir -p "$FX/templates"
printf 'apiVersion: v2\nname: fx\nversion: 0.1.0\ndependencies:\n  - name: secrets-lib\n    version: 0.1.0\n    repository: "file://%s"\n' "$LIB" > "$FX/Chart.yaml"
cat > "$FX/templates/all.yaml" <<'EOF'
{{- $in := dict "ctx" . "secrets" .Values.generatedSecrets "peers" .Values.peers "primary" .Values.primary "self" .Values.self }}
{{- if hasKey .Values "namespace" }}{{ $_ := set $in "namespace" .Values.namespace }}{{ end }}
{{- include "openova.generatedSecrets" $in }}
EOF
cat > "$FX/values.yaml" <<EOF
self: $A
peers: [$B]
primary: true
generatedSecrets:
  token: {delivery: mounted, epoch: 1, scope: shared, length: 40, symbols: 4}
  key: {delivery: mounted, epoch: 1, serviceAccount: app, sharedAcrossRegions: false}
  model-credential: {delivery: mounted, epoch: 1, serviceAccount: axon, sharedAcrossRegions: false, key: document, placeholder: true}
  seed: {delivery: mounted, epoch: 1, scope: shared, key: document, placeholder: true}
  api: {delivery: mounted, epoch: 1, serviceAccount: app, sharedAcrossRegions: false, key: token, length: 24}
EOF
helm dependency build "$FX" >/dev/null
helm template fx "$FX" --namespace acme > "$TMP/fx.yaml"
block() { awk -v k="$1" '$0 == "  " k ": |" { on = 1; next } on && (/^  [^ ]/ || /^[^ ]/) { exit } on { sub(/^    /, ""); print }' "${2:-$TMP/fx.yaml}"; }
block birth.sh > "$TMP/birth.sh"
block plan | grep . > "$TMP/plan"
envof() { sed -n "s/^ *- {name: $1, value: \"\{0,1\}\([^\"}]*\)\"\{0,1\}}\$/\1/p" "${2:-$TMP/fx.yaml}" | sed -n 1p; }
[ "$(envof PEER_OIDC_ROLE)" = openbao-peer-birth-acme ] && [ "$(envof PEER_ROLE)" = secrets-birth-acme ] && [ "$(envof BAO_ROLE)" = secrets-birth ] \
  || die "the rendered Job does not name roles secrets-birth, secrets-birth-acme and openbao-peer-birth-acme"
[ "$(envof PEERS)" = "$B=$(host "$B")" ] || die "the rendered Job does not name peer $B: $(envof PEERS)"
# jobsa <render>: the account of the render's birth or seed Job, which
# secrets-lib names per release, <release>-secrets-birth; the Job's token names it.
jobsa() { sed -n 's/^      serviceAccountName: //p' "$1" | sed -n 1p; }
JOBSA="$(jobsa "$TMP/fx.yaml")"
[ "$JOBSA" = fx-secrets-birth ] || die "the rendered Job of release fx runs as '$JOBSA', not fx-secrets-birth"
# The same chart, still released in acme, with the namespace input org-services (L9).
FX9="$TMP/fx9"; cp -R "$FX" "$FX9"
printf 'namespace: org-services\ngeneratedSecrets:\n  auth-signing: {delivery: mounted, epoch: 1, serviceAccount: auth, sharedAcrossRegions: false}\n' > "$FX9/values.yaml"
helm template fx "$FX9" --namespace acme > "$TMP/fx9.yaml"
awk '/^  plan: \|/ { on = 1; next } on && /^  [^ ]/ { exit } on { sub(/^    /, ""); if ($0 != "") print }' "$TMP/fx9.yaml" > "$TMP/plan9"
# The same chart with values seeded from Secrets (L10).
FX10="$TMP/fx10"; cp -R "$FX" "$FX10"
cat > "$FX10/values.yaml" <<EOF
self: $A
peers: [$B]
primary: true
generatedSecrets:
  master-key: {delivery: mounted, epoch: 1, serviceAccount: app, sharedAcrossRegions: false, key: key, length: 43, seedFrom: {name: old-master, key: master-key}}
  shared-seed: {delivery: mounted, epoch: 1, scope: shared, seedFrom: {name: old-master, key: master-key}}
  fresh-key: {delivery: mounted, epoch: 1, serviceAccount: app, sharedAcrossRegions: false, length: 43, seedFrom: {name: never-made, key: master-key}}
  kept-key: {delivery: mounted, epoch: 1, serviceAccount: app, sharedAcrossRegions: false, seedFrom: {name: changed, key: master-key}}
  no-key: {delivery: mounted, epoch: 1, serviceAccount: app, sharedAcrossRegions: false, seedFrom: {name: no-key, key: master-key}}
EOF
helm template fx "$FX10" --namespace acme > "$TMP/fx10.yaml"
block birth.sh "$TMP/fx10.yaml" > "$TMP/birth10.sh"
block plan "$TMP/fx10.yaml" | grep . > "$TMP/plan10all"
# The same chart with synced values seeded from Secrets (L11): its one Job is the seed Job.
FX11="$TMP/fx11"; cp -R "$FX" "$FX11"
cat > "$FX11/values.yaml" <<EOF
self: $A
peers: [$B]
primary: true
generatedSecrets:
  db-owner: {delivery: synced, registerId: r-db, epoch: 1, seedFrom: {name: app-db, key: password}}
  api-key: {delivery: synced, registerId: r-api, epoch: 1, sharedAcrossRegions: false, length: 43, seedFrom: {name: never-made, key: api-key}}
  kept: {delivery: synced, registerId: r-kept, epoch: 1, sharedAcrossRegions: false, seedFrom: {name: changed, key: password}}
EOF
helm template fx "$FX11" --namespace acme > "$TMP/fx11.yaml" 2> "$TMP/fx11.err" || die "the chart of seeded synced values does not render: $(cat "$TMP/fx11.err")"
block birth.sh "$TMP/fx11.yaml" > "$TMP/birth11.sh"
block plan "$TMP/fx11.yaml" | grep . > "$TMP/plan11"
# The same chart with seeded synced values read in other namespaces (L12).
FX12="$TMP/fx12"; cp -R "$FX" "$FX12"
cat > "$FX12/values.yaml" <<EOF
self: $A
peers: [$B]
primary: true
generatedSecrets:
  pdns-key:
    delivery: synced
    registerId: r-pdns
    epoch: 1
    seedFrom: {name: pdns-old, key: api-key}
    readers:
      - {namespace: external-dns, name: pdns-api, keys: [api-key], chart: bp-external-dns}
      - {namespace: powerdns-admin, name: pdns-api-credentials, keys: [api-key, url], chart: bp-powerdns-admin}
  local-key:
    delivery: synced
    registerId: r-local
    epoch: 1
    sharedAcrossRegions: false
    seedFrom: {name: never-made, key: token}
    readers:
      - {namespace: catalyst, name: acme-local, keys: [token], chart: bp-catalyst-platform}
EOF
helm template fx "$FX12" --namespace acme > "$TMP/fx12.yaml" 2> "$TMP/fx12.err" || die "the chart of values with readers does not render: $(cat "$TMP/fx12.err")"
block birth.sh "$TMP/fx12.yaml" > "$TMP/birth12.sh"
block plan "$TMP/fx12.yaml" | grep . > "$TMP/plan12"
# Two releases of the same chart in acme, a per-release shared value (L13).
FX13="$TMP/fx13"; cp -R "$FX" "$FX13"
printf 'self: %s\npeers: [%s]\nprimary: true\ngeneratedSecrets:\n  db-password: {delivery: mounted, epoch: 1, serviceAccount: wordpress, perRelease: true}\n' "$A" "$B" > "$FX13/values.yaml"
for rel in blog-a blog-b; do
  helm template "$rel" "$FX13" --namespace acme > "$TMP/fx13-$rel.yaml" 2> "$TMP/fx13.err" || die "release $rel of the per-release chart does not render: $(cat "$TMP/fx13.err")"
  block plan "$TMP/fx13-$rel.yaml" | grep . > "$TMP/plan13-$rel"
  block birth.sh "$TMP/fx13-$rel.yaml" | cmp -s - "$TMP/birth.sh" || die "the birth script of release $rel is not the one of fx"
done
# The same chart in a follower region, its values pushed by the primary (L15).
FX15="$TMP/fx15"; cp -R "$FX" "$FX15"
cat > "$FX15/templates/all.yaml" <<'EOF'
{{- $in := dict "ctx" . "secrets" .Values.generatedSecrets "peers" .Values.peers "primary" .Values.primary "self" .Values.self }}
{{- if hasKey .Values "pushToPeers" }}{{ $_ := set $in "pushToPeers" .Values.pushToPeers }}{{ end }}
{{- include "openova.generatedSecrets" $in }}
EOF
cat > "$FX15/values.yaml" <<EOF
self: $A
peers: [$B]
primary: false
pushToPeers: true
openova: {secrets: {birthReaders: [{namespace: acme, readers: [external-dns/pdns-api, powerdns-admin/pdns-api-credentials, catalyst/acme-local]}]}}
generatedSecrets:
  a15:
    delivery: synced
    registerId: r-a15
    epoch: 2
    seedFrom: {name: a15-old, key: k}
    readers:
      - {namespace: external-dns, name: pdns-api, keys: [api-key], chart: bp-external-dns}
  b15:
    delivery: synced
    registerId: r-b15
    epoch: 2
    sharedAcrossRegions: false
    seedFrom: {name: never-made, key: token}
    readers:
      - {namespace: catalyst, name: acme-local, keys: [token], chart: bp-catalyst-platform}
  c15:
    delivery: synced
    registerId: r-c15
    epoch: 2
    seedFrom: {name: c15-old, key: k}
    readers:
      - {namespace: powerdns-admin, name: pdns-api-credentials, keys: [api-key, url], chart: bp-powerdns-admin}
EOF
helm template fx "$FX15" --namespace acme > "$TMP/fx15.yaml" 2> "$TMP/fx15.err" || die "the follower chart does not render: $(cat "$TMP/fx15.err")"
block birth.sh "$TMP/fx15.yaml" > "$TMP/birth15.sh"
block plan "$TMP/fx15.yaml" | grep . > "$TMP/plan15all"
# The same follower with a mountedCopies copy of its received value (L16): the
# render's birth Job (ConfigMap and Job <release>-secrets-birth-*), not its seed Job, in fx16b.
FX16="$TMP/fx16"; cp -R "$FX15" "$FX16"
cat > "$FX16/values.yaml" <<EOF
self: $A
peers: [$B]
primary: false
pushToPeers: true
openova: {secrets: {birthReaders: [{namespace: acme, readers: [external-dns/pdns-api]}]}}
generatedSecrets:
  a16:
    delivery: synced
    registerId: r-a16
    epoch: 2
    seedFrom: {name: a16-old, key: k}
    mountedCopies: [{serviceAccount: app}]
    readers:
      - {namespace: external-dns, name: pdns-api, keys: [api-key], chart: bp-external-dns}
EOF
helm template fx "$FX16" --namespace acme > "$TMP/fx16.yaml" 2> "$TMP/fx16.err" || die "the follower chart with a mounted copy does not render: $(cat "$TMP/fx16.err")"
awk '/^---/ { if (k) printf "%s", b; b = ""; k = 0 } { b = b $0 "\n" } /^  name: [a-z0-9-]+-secrets-birth-[0-9a-f]+$/ { k = 1 } END { if (k) printf "%s", b }' "$TMP/fx16.yaml" > "$TMP/fx16b.yaml"
block birth.sh "$TMP/fx16b.yaml" > "$TMP/birth16.sh"
block plan "$TMP/fx16b.yaml" | grep . > "$TMP/plan16all"

# ── the login stand-in ────────────────────────────────────────────────────
openssl genrsa -out "$TMP/jwt.key" 2048 2>/dev/null
openssl rsa -in "$TMP/jwt.key" -pubout -out "$TMP/jwt.pub" 2>/dev/null
b64() { openssl base64 -A | tr '+/' '-_' | tr -d '='; }
mint() {  # $1 namespace $2 service account -> RS256 JWT for audience openbao-live
  local now h p s
  now="$(date +%s)"
  h="$(printf '{"alg":"RS256","typ":"JWT"}' | b64)"
  p="$(printf '{"iss":"live-test","sub":"system:serviceaccount:%s:%s","aud":"openbao-live","iat":%s,"nbf":%s,"exp":%s,"kubernetes.io":{"namespace":"%s","sa":"%s"}}' \
    "$1" "$2" "$now" "$((now - 5))" "$((now + 900))" "$1" "$2" | b64)"
  s="$(printf '%s.%s' "$h" "$p" | openssl dgst -sha256 -sign "$TMP/jwt.key" -binary | b64)"
  printf '%s.%s.%s' "$h" "$p" "$s"
}
RT=(-H "X-Vault-Token: root")
setup() {  # $1 address $2 desired dir: what the self-initialisation leaves behind
  export BAO_ADDR="$1" BAO_TOKEN=root
  bao auth enable kubernetes >/dev/null
  bao auth enable -path=login-jwt jwt >/dev/null
  bao secrets disable secret >/dev/null
  bao write auth/login-jwt/config jwt_validation_pubkeys=@"$TMP/jwt.pub" bound_issuer=live-test >/dev/null
  jq -r .policy "$2/sys.policies.acl.openbao-config-admin.json" > "$TMP/config-admin.hcl"
  bao policy write openbao-config-admin "$TMP/config-admin.hcl" >/dev/null
  bao write auth/login-jwt/role/openbao-config-admin role_type=jwt user_claim=sub bound_audiences=openbao-live \
    bound_subject=system:serviceaccount:openbao:openbao-config token_policies=openbao-config-admin token_ttl=1h >/dev/null
  unset BAO_TOKEN
}
reconcile() {  # $1 address $2 desired dir
  mint openbao openbao-config > "$TMP/sa-config.jwt"
  BAO_ADDR="$1" BAO_K8S_AUTH_PATH=login-jwt BAO_ROLE=openbao-config-admin INTERVAL_SECONDS=0 MAX_TICKS=1 \
    BAO_CACERT="$TMP/listener-ca.crt" CONFIG_DIR="$2" SA_TOKEN_FILE="$TMP/sa-config.jwt" HEARTBEAT_FILE="$TMP/hb" PAYLOAD_FILE="$TMP/payload.json" \
    timeout 120 sh "$OB/files/openbao-config-reconcile.sh" >> "$TMP/reconcile.log" 2>&1 || true
}
# The dev servers listen plain on loopback, so the CA file the reconciler
# requires is never read; the TLS path is the chart render's (pki-render).
: > "$TMP/listener-ca.crt"
setup "$AURL" "$TMP/desired-A"; setup "$BURL" "$TMP/desired-B"
reconcile "$AURL" "$TMP/desired-A"; reconcile "$BURL" "$TMP/desired-B"; reconcile "$AURL" "$TMP/desired-A"
curl -sf "${RT[@]}" "$BURL/v1/auth/jwt-peer-$A/role/secrets-birth-acme" >/dev/null || die "B's reconciler did not write role secrets-birth-acme on jwt-peer-$A"
# The stand-in of the rendered role secrets-birth: its policies, and its
# service account names matched as globs, as Kubernetes auth matches them.
jq -c '{role_type: "jwt", user_claim: "sub", bound_audiences: ["openbao-live"], token_policies: .policies, token_ttl: "15m",
  bound_claims_type: "glob", bound_claims: {"/kubernetes.io/sa": .bound_service_account_names},
  claim_mappings: {"/kubernetes.io/namespace": "service_account_namespace", "/kubernetes.io/sa": "service_account_name"}}' "$TMP/desired-A/auth.kubernetes.role.secrets-birth.json" \
  | curl -sf "${RT[@]}" -X POST -o /dev/null -d @- "$AURL/v1/auth/login-jwt/role/secrets-birth" || die "the stand-in role secrets-birth was refused"

# run <namespace> <log> [PEERS] -> the exit code of one birth run in region A;
# its role, region and mount are those of the Job of FXY (default fx.yaml)
run() {
  local rc=0 peers="${3:-$B=$BURL}" fxy="${FXY:-$TMP/fx.yaml}"
  mkdir -p "$TMP/work"; mint "$1" "$(jobsa "$fxy")" > "$TMP/job.jwt"
  BAO_ADDR="$AURL" BAO_K8S_AUTH_PATH=login-jwt BAO_ROLE="$(envof BAO_ROLE "$fxy")" JWT_FILE="$TMP/job.jwt" \
    SELF_REGION="$(envof SELF_REGION "$fxy")" PEERS="$peers" PEER_ROLE="secrets-birth-$1" PEER_OIDC_ROLE="openbao-peer-birth-$1" \
    PLAN_FILE="${PLAN:-$TMP/plan}" WORK_DIR="$TMP/work" MOUNT="$(envof MOUNT "$fxy")" BAO_CACERT="$TMP/listener-ca.crt" timeout 120 sh "${BIRTH:-$TMP/birth.sh}" > "$2" 2>&1 || rc=$?
  return "$rc"
}
rd() { curl -s "${RT[@]}" "$1/v1/mounted/data/$2" | jq -r '.data.data.password // empty'; }
ver() { curl -s "${RT[@]}" "$1/v1/mounted/metadata/$2" | jq -r '.data.current_version // 0'; }
# docof <address> <path>: the document's data as compact JSON ("null" when absent).
docof() { curl -s "${RT[@]}" "$1/v1/mounted/data/$2" | jq -c '.data.data'; }
TOK=acme/shared/token/e1; KEY=acme/sa/app/key/e1
MC=acme/sa/axon/model-credential/e1; SEED=acme/shared/seed/e1; API=acme/sa/app/api/e1
grep -qxF "$MC 0 0 empty self document" "$TMP/plan" && grep -qxF "$SEED 0 0 empty all document" "$TMP/plan" \
  && grep -qxF "$API 24 0 - self token" "$TMP/plan" || die "the rendered plan lacks the named-key and placeholder lines: $(tr '\n' ';' < "$TMP/plan")"

# ── L1 ────────────────────────────────────────────────────────────────────
rc=0; run acme "$TMP/run1.log" || rc=$?
va="$(rd "$AURL" $TOK)"; vb="$(rd "$BURL" $TOK)"
sym="$(printf '%s' "$va" | tr -d 'A-Za-z0-9' | wc -c)"
if [ "$rc" = 0 ] && [ -n "$va" ] && [ "$va" = "$vb" ] && [ "${#va}" = 40 ] && [ "$sym" = 4 ] \
   && [ "$(ver "$AURL" $TOK)$(ver "$BURL" $TOK)" = 11 ] && [ -n "$(rd "$AURL" $KEY)" ] && [ "$(ver "$BURL" $KEY)" = 0 ]; then
  pass "L1 one run: $TOK is present in A and B, version 1, one value (40 characters, 4 symbols); $KEY only in A"
else fail "L1 rc=$rc A=${#va} B=${#vb} symbols=$sym versions=$(ver "$AURL" $TOK)$(ver "$BURL" $TOK) key=$(ver "$AURL" $KEY)/$(ver "$BURL" $KEY): $(tr '\n' ' ' < "$TMP/run1.log")"; fi

# ── L2 ────────────────────────────────────────────────────────────────────
rc=0; run acme "$TMP/run2.log" || rc=$?
if [ "$rc" = 0 ] && [ "$(rd "$AURL" $TOK)" = "$va" ] && [ "$(rd "$BURL" $TOK)" = "$va" ] \
   && [ "$(ver "$AURL" $TOK)$(ver "$BURL" $TOK)$(ver "$AURL" $KEY)" = 111 ] \
   && ! grep -q ': written in ' "$TMP/run2.log" \
   && grep -qx "secrets-birth: $TOK: present in $A" "$TMP/run2.log" && grep -qx "secrets-birth: $TOK: present in $B" "$TMP/run2.log"; then
  pass "L2 second run: exit 0, nothing written, present in A and B, versions and value unchanged"
else fail "L2 rc=$rc: $(tr '\n' ' ' < "$TMP/run2.log")"; fi

# ── L3 ────────────────────────────────────────────────────────────────────
login() { curl -s -X POST -d "{\"role\":\"$2\",\"jwt\":\"$3\"}" "$1" | jq -r '.auth.client_token // empty'; }
code() { curl -s -o /dev/null -w '%{http_code}' "$@"; }
ta="$(login "$AURL/v1/auth/login-jwt/login" secrets-birth "$(mint acme "$JOBSA")")"
idt="$(curl -s -H "X-Vault-Token: $ta" "$AURL/v1/identity/oidc/token/openbao-peer-birth-acme" | jq -r '.data.token // empty')"
tb="$(login "$BURL/v1/auth/jwt-peer-$A/login" secrets-birth-acme "$idt")"
l3=""
[ -n "$ta" ] && [ -n "$tb" ] || l3="$l3 login(A=${ta:+ok} B=${tb:+ok})"
[ -z "$(login "$AURL/v1/auth/login-jwt/login" secrets-birth "$(mint acme secrets-birthday)")" ] || l3="$l3 another-account-logs-in"
[ "$(code -H "X-Vault-Token: $ta" "$AURL/v1/mounted/data/$TOK")" = 403 ] || l3="$l3 A-read"
[ "$(code -H "X-Vault-Token: $ta" "$AURL/v1/identity/oidc/token/openbao-peer-birth-other2")" = 403 ] || l3="$l3 A-mints-other2"
[ "$(code -H "X-Vault-Token: $tb" "$BURL/v1/mounted/data/$TOK")" = 403 ] || l3="$l3 B-read"
[ "$(code -H "X-Vault-Token: $tb" -X POST -d '{"data":{"password":"x"}}' "$BURL/v1/mounted/data/$TOK")" = 403 ] || l3="$l3 B-overwrite"
[ "$(code -H "X-Vault-Token: $tb" -X LIST "$BURL/v1/mounted/metadata/acme")" = 403 ] || l3="$l3 B-list"
[ "$(code -H "X-Vault-Token: $tb" "$BURL/v1/mounted/metadata/$TOK")" = 403 ] || l3="$l3 B-metadata"
[ "$(code -H "X-Vault-Token: $tb" -X POST -d '{"data":{"password":"x"}}' "$BURL/v1/mounted/data/other/shared/x/e1")" = 403 ] || l3="$l3 B-other-namespace"
[ "$(code -H "X-Vault-Token: $tb" -X POST -d '{"data":{"password":"x"}}' "$BURL/v1/mounted/data/acme/shared/probe/e1")" = 200 ] || l3="$l3 B-create"
[ "$(rd "$BURL" $TOK)" = "$va" ] || l3="$l3 B-value-changed"
[ -z "$l3" ] && pass "L3 rights: account fx-secrets-birth logs in, secrets-birthday does not; A's token reads no value and mints no other namespace's token; B's create-only role creates below acme/ and is refused read, overwrite, list, metadata and another namespace" || fail "L3:$l3"

# ── L4 ────────────────────────────────────────────────────────────────────
curl -sf "${RT[@]}" -X DELETE "$BURL/v1/mounted/metadata/$TOK" >/dev/null
rc=0; run acme "$TMP/run4.log" || rc=$?
if [ "$rc" = 3 ] && grep -q "FATAL: region $B: $TOK was missing there" "$TMP/run4.log" && [ "$(rd "$AURL" $TOK)" = "$va" ]; then
  pass "L4 a peer that lost the value: exit 3, region $B named, A unchanged"
else fail "L4 rc=$rc: $(tr '\n' ' ' < "$TMP/run4.log")"; fi

# ── L5 / L6 ───────────────────────────────────────────────────────────────
printf 'acme/shared/fresh/e1 32 0 - all\n' > "$TMP/plan5"
# The curl in front of the birth script sends B's requests to the address in
# file peer5: first a port where nothing listens, then B itself.
l5=""; P5=acme/shared/fresh/e1
REAL_CURL="$(command -v curl)"; export REAL_CURL
mkdir -p "$TMP/late-peer"
cat > "$TMP/late-peer/curl" <<'EOF'
#!/bin/bash
to="$(cat "$PEER5")"; a=()
for x in "$@"; do a+=("${x/#http:\/\/peer.invalid/$to}"); done
exec "$REAL_CURL" "${a[@]}"
EOF
chmod +x "$TMP/late-peer/curl"
export PEER5="$TMP/peer5"
# waits5 <text>: the run logs <text> three times and lives, and nothing is written.
waits5() {
  local n=0
  for _ in $(seq 120); do n="$(grep -cF "$1" "$TMP/run5.log" 2>/dev/null || true)"; [ "${n:-0}" -ge 3 ] && break; sleep 0.5; done
  kill -0 "$p5" 2>/dev/null && [ "${n:-0}" -ge 3 ] && [ "$(ver "$AURL" $P5)$(ver "$BURL" $P5)" = 00 ]
}
ROLE5="$BURL/v1/auth/jwt-peer-$A/role/secrets-birth-acme"
curl -sf "${RT[@]}" "$ROLE5" | jq -c .data > "$TMP/role5.json"
curl -sf "${RT[@]}" -X DELETE "$ROLE5" || l5="$l5 role-kept"
echo "http://127.0.0.1:1" > "$PEER5"  # nothing answers: the kernel never assigns port 1
( export PATH="$TMP/late-peer:$PATH" LOGIN_WAIT_SECONDS=1; PLAN="$TMP/plan5" run acme "$TMP/run5.log" "$B=http://peer.invalid" ) & p5=$!; PIDS+=("$p5")
waits5 "its store does not answer at http://peer.invalid" || l5="$l5 no-wait-unreachable"
echo "$BURL" > "$PEER5.new"; mv "$PEER5.new" "$PEER5"
waits5 "its store at http://peer.invalid answers HTTP 400 (" || l5="$l5 no-wait-refused"
curl -sf "${RT[@]}" -X POST -o /dev/null -d @"$TMP/role5.json" "$ROLE5" || l5="$l5 role-not-back"
rc=0; wait "$p5" || rc=$?
v5="$(rd "$AURL" $P5)"
[ "$rc" = 0 ] && [ "${#v5}" = 32 ] && [ "$(rd "$BURL" $P5)" = "$v5" ] && [ "$(ver "$AURL" $P5)$(ver "$BURL" $P5)" = 11 ] || l5="$l5 after(rc=$rc)"
grep -q "waiting for region $B, try 3: .*Nothing is written" "$TMP/run5.log" || l5="$l5 text"
[ -z "$l5" ] && pass "L5 a peer that is not there yet: the run names region $B and its answer on every try, writes nothing, and once the peer accepts the login writes one value in A and B" \
  || fail "L5$l5: $(tr '\n' ' ' < "$TMP/run5.log")"
printf 'other/shared/fresh/e1 32 0 - all\n' > "$TMP/plan6"
rc=0; PLAN="$TMP/plan6" run other "$TMP/run6.log" || rc=$?
if [ "$rc" = 1 ] && grep -q "no identity token of role openbao-peer-birth-other for peer $B" "$TMP/run6.log" && [ "$(ver "$AURL" other/shared/fresh/e1)" = 0 ]; then
  pass "L6 a namespace that is not listed: no identity token for the peers, exit 1, nothing written in A"
else fail "L6 rc=$rc: $(tr '\n' ' ' < "$TMP/run6.log")"; fi

# ── L7 / L8 ───────────────────────────────────────────────────────────────
l7=""
[ "$(docof "$AURL" $MC)" = '{"document":""}' ] && [ "$(ver "$AURL" $MC)" = 1 ] || l7="$l7 A-placeholder($(docof "$AURL" $MC) v$(ver "$AURL" $MC))"
[ "$(ver "$BURL" $MC)" = 0 ] || l7="$l7 B-has-placeholder"
[ "$(docof "$AURL" $SEED)$(docof "$BURL" $SEED)" = '{"document":""}{"document":""}' ] || l7="$l7 shared-placeholder($(docof "$AURL" $SEED) $(docof "$BURL" $SEED))"
[ "$(docof "$AURL" $API | jq -r 'keys | join(",")')" = token ] && [ "$(docof "$AURL" $API | jq -r '.token | length')" = 24 ] || l7="$l7 named-key($(docof "$AURL" $API | jq -c keys))"
[ "$(docof "$AURL" $TOK | jq -r 'keys | join(",")')$(docof "$AURL" $KEY | jq -r 'keys | join(",")')" = passwordpassword ] || l7="$l7 password-keys"
[ "$(docof "$AURL" $TOK | jq -r .password)" = "$va" ] || l7="$l7 token-changed"
grep -qx "secrets-birth: $MC: written in $A" "$TMP/run1.log" && grep -qx "secrets-birth: $MC: present in $A" "$TMP/run2.log" || l7="$l7 logs"
[ -z "$l7" ] && pass "L7 $MC holds {\"document\":\"\"} at version 1 in A only, $SEED empty in A and B, key token alone (24), the other values only key password" || fail "L7:$l7"
curl -sf "${RT[@]}" -X POST -o /dev/null -d '{"data":{"document":"real-document"}}' "$AURL/v1/mounted/data/$MC" || die "the root writer could not replace $MC"
grep -E "^($MC|$SEED) " "$TMP/plan" > "$TMP/plan8"
rc=0; PLAN="$TMP/plan8" run acme "$TMP/run8.log" || rc=$?
if [ "$rc" = 0 ] && [ "$(docof "$AURL" $MC)" = '{"document":"real-document"}' ] && [ "$(ver "$AURL" $MC)" = 2 ] \
   && grep -qx "secrets-birth: $MC: present in $A" "$TMP/run8.log" && grep -qx "secrets-birth: $SEED: present in $B" "$TMP/run8.log" \
   && ! grep -q ': written in ' "$TMP/run8.log"; then
  pass "L8 a writer with update rights replaced the placeholder: the next run writes nothing, version 2 stays; the shared placeholder alone still reaches $B"
else fail "L8 rc=$rc $(docof "$AURL" $MC) v$(ver "$AURL" $MC): $(tr '\n' ' ' < "$TMP/run8.log")"; fi

# ── L9 ────────────────────────────────────────────────────────────────────
NS9=org-services/sa/auth/auth-signing/e1
l9=""
[ "$(cat "$TMP/plan9")" = "$NS9 32 0 - self" ] || l9="$l9 plan($(tr '\n' ';' < "$TMP/plan9"))"
# Four objects: the three of the birth Job and its listener trust Certificate (SEC-330).
[ "$(grep -c -x '  namespace: "org-services"' "$TMP/fx9.yaml" || true)" = 4 ] && ! grep -q acme "$TMP/fx9.yaml" || l9="$l9 objects-not-in-org-services"
rc=0; PLAN="$TMP/plan9" run acme "$TMP/run9a.log" || rc=$?
[ "$rc" = 1 ] && grep -q "no create right on mounted/data/$NS9" "$TMP/run9a.log" && [ "$(ver "$AURL" $NS9)" = 0 ] \
  || l9="$l9 acme-job(rc=$rc v$(ver "$AURL" $NS9): $(tr '\n' ' ' < "$TMP/run9a.log"))"
rc=0; PLAN="$TMP/plan9" run org-services "$TMP/run9b.log" || rc=$?
v9="$(rd "$AURL" $NS9)"
[ "$rc" = 0 ] && [ "${#v9}" = 32 ] && [ "$(ver "$AURL" $NS9)" = 1 ] && grep -qx "secrets-birth: $NS9: written in $A" "$TMP/run9b.log" \
  || l9="$l9 org-services-job(rc=$rc len=${#v9} v$(ver "$AURL" $NS9): $(tr '\n' ' ' < "$TMP/run9b.log"))"
[ -z "$l9" ] && pass "L9 namespace input org-services of a chart released in acme: the Job, its account and plan are in org-services; a Job of acme is refused $NS9 (exit 1, nothing written), the Job of org-services writes it (32 characters, version 1)" || fail "L9:$l9"

# ── L10 ───────────────────────────────────────────────────────────────────
# The Kubernetes API stand-in: KV v1 mount kapi of A's dev server, under the
# API's path of a Secret. Where the script looks it answers as the API does:
# 200 with the Secret's top-level data map, 404 for a Secret that does not
# exist, 403 for a name the token may not read, the token read from
# "Authorization: Bearer". The token's policy is the rendered Role less
# Secret changed: read on the other Secrets it names, nothing else. changed
# is the Secret of the path that holds a value, which the script must never
# read: a read of it is a 403 and fails the run. Each stand-in Secret also
# carries a last-applied annotation with another value under the same key.
KS=kapi/api/v1/namespaces/acme/secrets
M10=acme/sa/app/master-key/e1; S10=acme/shared/shared-seed/e1; F10=acme/sa/app/fresh-key/e1
K10=acme/sa/app/kept-key/e1; N10=acme/sa/app/no-key/e1; P10=acme/sa/app/before-seed/e1
for l in "$M10 43 0 seed:old-master/master-key self key" "$S10 32 0 seed:old-master/master-key all" \
         "$F10 43 0 seed:never-made/master-key self" "$K10 32 0 seed:changed/master-key self" "$N10 32 0 seed:no-key/master-key self"; do
  grep -qxF "$l" "$TMP/plan10all" || die "the rendered plan lacks the seed line '$l': $(tr '\n' ';' < "$TMP/plan10all")"
done
[ "$(envof KUBE_API "$TMP/fx10.yaml")" = https://kubernetes.default.svc ] && [ "$(envof KUBE_NAMESPACE "$TMP/fx10.yaml")" = acme ] \
  || die "the rendered Job does not name the API and namespace acme"
names="$(sed -n 's/^    resourceNames: //p' "$TMP/fx10.yaml" | jq -r '.[]' | tr '\n' ' ')"
[ "$names" = "changed never-made no-key old-master " ] || die "the rendered Role names: $names"
curl -sf "${RT[@]}" -X POST -o /dev/null -d '{"type":"kv","options":{"version":"1"}}' "$AURL/v1/sys/mounts/kapi" || die "mounting the API stand-in failed"
pol=""; for n in $names; do [ "$n" = changed ] || pol="$pol path \"$KS/$n\" { capabilities = [\"read\"] }"; done
jq -n --arg p "$pol" '{policy: $p}' | curl -sf "${RT[@]}" -X PUT -o /dev/null -d @- "$AURL/v1/sys/policies/acl/kube-standin" || die "the stand-in policy was refused"
mkdir -p "$TMP/kube"; : > "$TMP/kube/ca.crt"
kube_token() {
  curl -sf "${RT[@]}" -X POST -d '{"policies":["kube-standin"],"no_default_policy":true,"ttl":"1h"}' "$AURL/v1/auth/token/create" \
    | jq -r '.auth.client_token // empty' > "$TMP/kube/token"
  [ -s "$TMP/kube/token" ] || die "no stand-in API token"
}
kube_token
kcode() { code -H "Authorization: Bearer $(cat "$TMP/kube/token")" "$AURL/v1/$KS/$1"; }
b64s() { printf '%s' "$1" | openssl base64 -A; }
secret() {  # $1 name $2 data map (JSON)
  jq -n --arg n "$1" --argjson d "$2" --arg o "$(b64s from-the-annotation)" \
    '{apiVersion: "v1", kind: "Secret", type: "Opaque", data: $d, metadata: {name: $n, annotations: {"kubectl.kubernetes.io/last-applied-configuration": ({apiVersion: "v1", data: {"master-key": $o}} | tojson)}}}' \
    | curl -sf "${RT[@]}" -X POST -o /dev/null -d @- "$AURL/v1/$KS/$1" || die "writing the stand-in Secret $1 failed"
}
SEEDV="$(openssl rand -base64 32 | tr '+/' '-_' | tr -d '=')"; NEWV="$(openssl rand -hex 16)"; OLDV="$(openssl rand -hex 16)"
secret old-master "{\"master-key\":\"$(b64s "$SEEDV")\"}"
secret changed "{\"master-key\":\"$(b64s "$NEWV")\"}"
secret no-key "{\"other\":\"$(b64s "$NEWV")\"}"
secret not-granted "{\"master-key\":\"$(b64s "$NEWV")\"}"
curl -sf "${RT[@]}" -X POST -o /dev/null -d "{\"data\":{\"password\":\"$OLDV\"}}" "$AURL/v1/mounted/data/$K10" || die "writing $K10 first failed"
export KUBE_API="$AURL/v1/kapi" KUBE_NAMESPACE=acme KUBE_DIR="$TMP/kube"
[ "$(kcode old-master)$(kcode changed)" = 200403 ] || die "the stand-in token does not read old-master and only that: $(kcode old-master) $(kcode changed)"
grep -v "^$N10 " "$TMP/plan10all" > "$TMP/plan10"
l10=""
rc=0; BIRTH="$TMP/birth10.sh" PLAN="$TMP/plan10" run acme "$TMP/run10.log" || rc=$?
[ "$rc" = 0 ] || l10="$l10 rc=$rc"
[ "$(docof "$AURL" $M10)" = "{\"key\":\"$SEEDV\"}" ] && [ "$(ver "$AURL" $M10)" = 1 ] || l10="$l10 seeded($(ver "$AURL" $M10))"
[ "$(rd "$AURL" $S10)" = "$SEEDV" ] && [ "$(rd "$BURL" $S10)" = "$SEEDV" ] || l10="$l10 shared-seed"
vf="$(rd "$AURL" $F10)"
[ "${#vf}" = 43 ] && [ -z "$(printf '%s' "$vf" | tr -d 'A-Za-z0-9')" ] && [ "$vf" != "$SEEDV" ] || l10="$l10 fresh(${#vf})"
grep -qx "secrets-birth: $F10: Secret never-made does not exist: a new random value" "$TMP/run10.log" || l10="$l10 fresh-log"
grep -qx "secrets-birth: $M10: the value of key master-key of Secret old-master" "$TMP/run10.log" || l10="$l10 seed-log"
[ "$(docof "$AURL" $K10)" = "{\"password\":\"$OLDV\"}" ] && [ "$(ver "$AURL" $K10)" = 1 ] || l10="$l10 kept($(ver "$AURL" $K10))"
grep -qx "secrets-birth: $K10: present in $A" "$TMP/run10.log" && ! grep -q "of Secret changed" "$TMP/run10.log" || l10="$l10 kept-log"
! grep -qF -e "$SEEDV" -e "$NEWV" -e "$(b64s "$SEEDV")" "$TMP/run10.log" || l10="$l10 value-in-log"
# The second run with the stand-in token revoked: any read of a Secret is a
# 403 and fails the run, so exit 0 shows that it reads nothing.
jq -n --arg t "$(cat "$TMP/kube/token")" '{token: $t}' | curl -sf "${RT[@]}" -X POST -o /dev/null -d @- "$AURL/v1/auth/token/revoke" \
  || die "revoking the stand-in API token failed"
[ "$(kcode old-master)" = 403 ] || die "the revoked stand-in token still reads old-master"
rc=0; BIRTH="$TMP/birth10.sh" PLAN="$TMP/plan10" run acme "$TMP/run10b.log" || rc=$?
[ "$rc" = 0 ] && ! grep -q -e ': written in ' -e ' of Secret ' "$TMP/run10b.log" && [ "$(rd "$AURL" $F10)" = "$vf" ] \
  || l10="$l10 second-run(rc=$rc: $(tr '\n' ' ' < "$TMP/run10b.log"))"
kube_token
# refused10 <plan> <log> <line> <name>: exit 1, the log holds <line> and no
# value, and neither the absent path before the seed (P10) nor N10 is written.
refused10() {
  local rc=0
  BIRTH="$TMP/birth10.sh" PLAN="$1" run acme "$2" || rc=$?
  [ "$rc" = 1 ] && [ "$(ver "$AURL" $P10)$(ver "$AURL" $N10)" = 00 ] && grep -qxF "$3" "$2" && ! grep -qF "$NEWV" "$2" \
    || l10="$l10 $4(rc=$rc v$(ver "$AURL" $P10)$(ver "$AURL" $N10): $(tr '\n' ' ' < "$2"))"
}
printf '%s 32 0 - self\n' "$P10" > "$TMP/plan10n"
grep "^$N10 " "$TMP/plan10all" >> "$TMP/plan10n"
refused10 "$TMP/plan10n" "$TMP/run10n.log" "secrets-birth: Secret no-key holds no key master-key" no-key
sed 's|seed:no-key/|seed:not-granted/|' "$TMP/plan10n" > "$TMP/plan10d"
refused10 "$TMP/plan10d" "$TMP/run10d.log" "secrets-birth: reading Secret not-granted failed (HTTP 403)" denied
secret no-key '{"master-key":""}'
refused10 "$TMP/plan10n" "$TMP/run10e.log" "secrets-birth: key master-key of Secret no-key is empty" empty
secret no-key "{\"master-key\":\"$(printf '%s\n' "$NEWV" | openssl base64 -A)\"}"
refused10 "$TMP/plan10n" "$TMP/run10u.log" "secrets-birth: key master-key of Secret no-key is not printable ASCII" newline
[ -z "$l10" ] && pass "L10 seedFrom: $M10 holds the value of Secret old-master (43, not the annotation's), $S10 the same in A and B; $F10 is a new value of 43 (no Secret); $K10 keeps its value though Secret changed differs, unread; no value in the log; a second run writes and reads nothing; a Secret without the key and a 403 are refused (exit 1, nothing written)" || fail "L10:$l10"

# ── L11 ───────────────────────────────────────────────────────────────────
# seedFrom on a synced value (SEC-254): the seed Job of fx11 writes below
# secret/ with the rights bp-openbao renders, through the API stand-in of
# L10. Its token's policy is the rendered Role less Secret changed, the
# Secret of the path that holds a value, which must never be read.
D11=openova/apps/acme/db-owner/e1; F11=openova/apps/acme/api-key/e1; K11=openova/apps/acme/kept/e1
for l in "$D11 32 0 seed:app-db/password all" "$F11 43 0 seed:never-made/api-key self" "$K11 32 0 seed:changed/password self"; do
  grep -qxF "$l" "$TMP/plan11" || die "the rendered seed plan lacks the line '$l': $(tr '\n' ';' < "$TMP/plan11")"
done
[ "$(wc -l < "$TMP/plan11" | tr -d ' ')" = 3 ] && grep -qE '^  name: [a-z0-9-]+-secrets-seed-[0-9a-f]{10}$' "$TMP/fx11.yaml" && [ "$(envof MOUNT "$TMP/fx11.yaml")" = secret ] \
  && [ "$(envof PEERS "$TMP/fx11.yaml")" = "$B=$(host "$B")" ] || die "the rendered seed Job is not <release>-secrets-seed-<hash> on mount secret with peer $B and three lines"
names11="$(sed -n 's/^    resourceNames: //p' "$TMP/fx11.yaml" | jq -r '.[]' | tr '\n' ' ')"
[ "$names11" = "app-db changed never-made " ] || die "the rendered Role of L11 names: $names11"
pol=""; for n in $names11; do [ "$n" = changed ] || pol="$pol path \"$KS/$n\" { capabilities = [\"read\"] }"; done
jq -n --arg p "$pol" '{policy: $p}' | curl -sf "${RT[@]}" -X PUT -o /dev/null -d @- "$AURL/v1/sys/policies/acl/kube-standin" || die "the stand-in policy of L11 was refused"
kube_token
SEED11="$(openssl rand -hex 20)"; OLD11="$(openssl rand -hex 16)"
secret app-db "{\"password\":\"$(b64s "$SEED11")\"}"
curl -sf "${RT[@]}" -X POST -o /dev/null -d "{\"data\":{\"password\":\"$OLD11\"}}" "$AURL/v1/secret/data/$K11" || die "writing $K11 first failed"
[ "$(kcode app-db)$(kcode changed)" = 200403 ] || die "the stand-in token of L11 does not read app-db and only that: $(kcode app-db) $(kcode changed)"
srd() { curl -s "${RT[@]}" "$1/v1/secret/data/$2" | jq -r '.data.data.password // empty'; }
sver() { curl -s "${RT[@]}" "$1/v1/secret/metadata/$2" | jq -r '.data.current_version // 0'; }
l11=""
rc=0; FXY="$TMP/fx11.yaml" BIRTH="$TMP/birth11.sh" PLAN="$TMP/plan11" run acme "$TMP/run11.log" || rc=$?
[ "$rc" = 0 ] || l11="$l11 rc=$rc($(tr '\n' ' ' < "$TMP/run11.log"))"
[ "$(srd "$AURL" $D11)" = "$SEED11" ] && [ "$(srd "$BURL" $D11)" = "$SEED11" ] && [ "$(sver "$AURL" $D11)$(sver "$BURL" $D11)" = 11 ] || l11="$l11 seeded"
grep -qx "secrets-birth: $D11: the value of key password of Secret app-db" "$TMP/run11.log" && grep -qx "secrets-birth: $D11: written in $B" "$TMP/run11.log" || l11="$l11 seed-log"
v11="$(srd "$AURL" $F11)"
[ "${#v11}" = 43 ] && [ -z "$(printf '%s' "$v11" | tr -d 'A-Za-z0-9')" ] && [ "$(sver "$BURL" $F11)" = 0 ] || l11="$l11 fresh(${#v11})"
[ "$(srd "$AURL" $K11)" = "$OLD11" ] && [ "$(sver "$AURL" $K11)" = 1 ] && grep -qx "secrets-birth: $K11: present in $A" "$TMP/run11.log" \
  && ! grep -q "of Secret changed" "$TMP/run11.log" || l11="$l11 kept"
! grep -qF -e "$SEED11" -e "$(b64s "$SEED11")" "$TMP/run11.log" || l11="$l11 value-in-log"
# The value's reader: role eso-ns (its rendered policies) of namespace acme, as the ExternalSecret reads it.
for r in A B; do
  u="$AURL"; [ "$r" = B ] && u="$BURL"
  ep="$(jq -c .policies "$TMP/desired-$r/auth.kubernetes.role.eso-ns.json")"
  curl -sf "${RT[@]}" -X POST -o /dev/null -d "{\"role_type\":\"jwt\",\"user_claim\":\"sub\",\"bound_audiences\":[\"openbao-live\"],\"bound_claims\":{\"/kubernetes.io/sa\":\"eso-reader\"},\"claim_mappings\":{\"/kubernetes.io/namespace\":\"service_account_namespace\",\"/kubernetes.io/sa\":\"service_account_name\"},\"token_policies\":$ep,\"token_ttl\":\"15m\"}" \
    "$u/v1/auth/login-jwt/role/eso-ns" || die "the stand-in role eso-ns was refused in $r"
  te="$(login "$u/v1/auth/login-jwt/login" eso-ns "$(mint acme eso-reader)")"
  [ -n "$te" ] && [ "$(curl -s -H "X-Vault-Token: $te" "$u/v1/secret/data/$D11" | jq -r '.data.data.password // empty')" = "$SEED11" ] || l11="$l11 eso-read-$r"
done
# The Job's rights below secret/: in A its own token, in B the peer trust's.
ta="$(login "$AURL/v1/auth/login-jwt/login" secrets-birth "$(mint acme "$JOBSA")")"
idt="$(curl -s -H "X-Vault-Token: $ta" "$AURL/v1/identity/oidc/token/openbao-peer-birth-acme" | jq -r '.data.token // empty')"
tb="$(login "$BURL/v1/auth/jwt-peer-$A/login" secrets-birth-acme "$idt")"
[ -n "$ta" ] && [ -n "$tb" ] || l11="$l11 login(A=${ta:+ok} B=${tb:+ok})"
rights11() {  # $1 region $2 address $3 token
  [ "$(code -H "X-Vault-Token: $3" "$2/v1/secret/data/$D11")" = 403 ] || l11="$l11 $1-reads"
  [ "$(code -H "X-Vault-Token: $3" -X POST -d '{"data":{"password":"x"}}' "$2/v1/secret/data/$D11")" = 403 ] || l11="$l11 $1-overwrites"
  [ "$(code -H "X-Vault-Token: $3" -X POST -d '{"data":{"password":"x"}}' "$2/v1/secret/data/openova/apps/other/x/e1")" = 403 ] || l11="$l11 $1-other-namespace"
}
rights11 A "$AURL" "$ta"; rights11 B "$BURL" "$tb"
[ "$(srd "$AURL" $D11)$(srd "$BURL" $D11)" = "$SEED11$SEED11" ] || l11="$l11 value-changed"
# The second run with the stand-in token revoked: any read of a Secret fails the run.
jq -n --arg t "$(cat "$TMP/kube/token")" '{token: $t}' | curl -sf "${RT[@]}" -X POST -o /dev/null -d @- "$AURL/v1/auth/token/revoke" \
  || die "revoking the stand-in API token of L11 failed"
rc=0; FXY="$TMP/fx11.yaml" BIRTH="$TMP/birth11.sh" PLAN="$TMP/plan11" run acme "$TMP/run11b.log" || rc=$?
[ "$rc" = 0 ] && ! grep -q -e ': written in ' -e ' of Secret ' "$TMP/run11b.log" && [ "$(srd "$AURL" $F11)" = "$v11" ] \
  && [ "$(sver "$AURL" $D11)$(sver "$BURL" $D11)" = 11 ] && grep -qx "secrets-birth: $D11: present in $B" "$TMP/run11b.log" \
  || l11="$l11 second-run(rc=$rc: $(tr '\n' ' ' < "$TMP/run11b.log"))"
[ -z "$l11" ] && pass "L11 seedFrom on a synced value: the seed Job (mount secret) writes $D11 with the value of Secret app-db in A and B, $F11 a new value of 43 in A only (no Secret), $K11 keeps its value unread; eso-ns reads the seed in A and B; the Job's token reads no value, overwrites none and writes no other namespace, in A and B; a second run writes and reads nothing" || fail "L11:$l11"

# ── L12 ───────────────────────────────────────────────────────────────────
# readers (SEC-225): the seed Job of fx12 writes each value through to its
# readers' paths as role secrets-birth-readers-acme, whose policies the
# reconciler wrote from bp-openbao's birthReaders; in B through the peer
# trust, whose policy secrets-birth-peer-acme carries the same reader paths.
P12=openova/apps/acme/pdns-key/e1; X12=openova/apps/external-dns/pdns-api/e1; Y12=openova/apps/powerdns-admin/pdns-api-credentials/e1
L12=openova/apps/acme/local-key/e1; C12=openova/apps/catalyst/acme-local/e1
[ "$(cat "$TMP/plan12")" = "$(printf '%s\n' "$L12 32 0 seed:never-made/token self" "$C12 0 0 reader:bp-catalyst-platform:token self" \
  "$P12 32 0 seed:pdns-old/api-key all" "$X12 0 0 reader:bp-external-dns:api-key all" "$Y12 0 0 reader:bp-powerdns-admin:api-key,url all")" ] \
  || die "the rendered plan of L12: $(tr '\n' ';' < "$TMP/plan12")"
[ "$(envof BAO_ROLE "$TMP/fx12.yaml")" = secrets-birth-readers-acme ] || die "the seed Job of L12 logs in as $(envof BAO_ROLE "$TMP/fx12.yaml")"
# The stand-in of the rendered role: its policies, service account and namespace.
rr="$TMP/desired-A/auth.kubernetes.role.secrets-birth-readers-acme.json"
[ -s "$rr" ] || die "the desired state of A has no role secrets-birth-readers-acme"
jq -c '{role_type: "jwt", user_claim: "sub", bound_audiences: ["openbao-live"], token_policies: .policies, token_ttl: "15m",
  bound_claims_type: "glob", bound_claims: {"/kubernetes.io/sa": .bound_service_account_names, "/kubernetes.io/namespace": .bound_service_account_namespaces},
  claim_mappings: {"/kubernetes.io/namespace": "service_account_namespace", "/kubernetes.io/sa": "service_account_name"}}' "$rr" \
  | curl -sf "${RT[@]}" -X POST -o /dev/null -d @- "$AURL/v1/auth/login-jwt/role/secrets-birth-readers-acme" || die "the stand-in role secrets-birth-readers-acme was refused"
names12="$(sed -n 's/^    resourceNames: //p' "$TMP/fx12.yaml" | jq -r '.[]' | tr '\n' ' ')"
[ "$names12" = "never-made pdns-old " ] || die "the rendered Role of L12 names: $names12"
pol=""; for n in $names12; do pol="$pol path \"$KS/$n\" { capabilities = [\"read\"] }"; done
jq -n --arg p "$pol" '{policy: $p}' | curl -sf "${RT[@]}" -X PUT -o /dev/null -d @- "$AURL/v1/sys/policies/acl/kube-standin" || die "the stand-in policy of L12 was refused"
kube_token
SEED12="$(openssl rand -hex 20)"
secret pdns-old "{\"api-key\":\"$(b64s "$SEED12")\"}"
run12() { FXY="$TMP/fx12.yaml" BIRTH="$TMP/birth12.sh" PLAN="${2:-$TMP/plan12}" run acme "$1"; }
l12=""
rc=0; run12 "$TMP/run12.log" || rc=$?
[ "$rc" = 0 ] || l12="$l12 rc=$rc($(tr '\n' ' ' < "$TMP/run12.log"))"
for p in $P12 $X12 $Y12; do
  [ "$(srd "$AURL" $p)$(srd "$BURL" $p)" = "$SEED12$SEED12" ] && [ "$(sver "$AURL" $p)$(sver "$BURL" $p)" = 11 ] || l12="$l12 seeded[$p]"
done
v12="$(srd "$AURL" $L12)"
[ "${#v12}" = 32 ] && [ "$(srd "$AURL" $C12)" = "$v12" ] && [ "$(sver "$BURL" $L12)$(sver "$BURL" $C12)" = 00 ] || l12="$l12 local(${#v12})"
for l in "$X12: written in $A for bp-external-dns (keys api-key)" "$X12: written in $B for bp-external-dns (keys api-key)" \
         "$Y12: written in $B for bp-powerdns-admin (keys api-key,url)" "$C12: written in $A for bp-catalyst-platform (keys token)"; do
  grep -qxF "secrets-birth: $l" "$TMP/run12.log" || l12="$l12 log[$l]"
done
! grep -qF -e "$SEED12" -e "$(b64s "$SEED12")" -e "${v12:-no-value}" "$TMP/run12.log" || l12="$l12 value-in-log"
# Each reader reads its own prefix (role eso-ns of external-dns), never another's.
for r in A B; do
  u="$AURL"; [ "$r" = B ] && u="$BURL"
  te="$(login "$u/v1/auth/login-jwt/login" eso-ns "$(mint external-dns eso-reader)")"
  [ -n "$te" ] && [ "$(curl -s -H "X-Vault-Token: $te" "$u/v1/secret/data/$X12" | jq -r '.data.data.password // empty')" = "$SEED12" ] || l12="$l12 reader-reads-$r"
  [ "$(code -H "X-Vault-Token: $te" "$u/v1/secret/data/$P12")$(code -H "X-Vault-Token: $te" "$u/v1/secret/data/$Y12")" = 403403 ] || l12="$l12 reader-reads-another-prefix-$r"
done
# The Job's rights at a reader's path: create, and nothing else; the grant is the reader role's alone.
ta="$(login "$AURL/v1/auth/login-jwt/login" secrets-birth-readers-acme "$(mint acme "$JOBSA")")"
idt="$(curl -s -H "X-Vault-Token: $ta" "$AURL/v1/identity/oidc/token/openbao-peer-birth-acme" | jq -r '.data.token // empty')"
tb="$(login "$BURL/v1/auth/jwt-peer-$A/login" secrets-birth-acme "$idt")"
tp="$(login "$AURL/v1/auth/login-jwt/login" secrets-birth "$(mint acme "$JOBSA")")"
[ -n "$ta" ] && [ -n "$tb" ] && [ -n "$tp" ] || l12="$l12 login(A=${ta:+ok} B=${tb:+ok} plain=${tp:+ok})"
[ -z "$(login "$AURL/v1/auth/login-jwt/login" secrets-birth-readers-acme "$(mint other2 "$JOBSA")")" ] || l12="$l12 another-namespace-logs-in"
rights12() {  # $1 region $2 address $3 token
  [ "$(code -H "X-Vault-Token: $3" "$2/v1/secret/data/$X12")" = 403 ] || l12="$l12 $1-reads"
  [ "$(code -H "X-Vault-Token: $3" "$2/v1/secret/metadata/$X12")" = 403 ] || l12="$l12 $1-metadata"
  [ "$(code -H "X-Vault-Token: $3" -X POST -d '{"data":{"password":"x"}}' "$2/v1/secret/data/$X12")" = 403 ] || l12="$l12 $1-overwrites"
  [ "$(code -H "X-Vault-Token: $3" -X POST -d '{"data":{"password":"x"}}' "$2/v1/secret/data/openova/apps/external-dns/unlisted/e1")" = 403 ] || l12="$l12 $1-unlisted"
}
rights12 A "$AURL" "$ta"; rights12 B "$BURL" "$tb"
[ "$(code -H "X-Vault-Token: $tp" -X POST -d '{"data":{"password":"x"}}' "$AURL/v1/secret/data/openova/apps/external-dns/pdns-api/e8")" = 403 ] || l12="$l12 plain-role-writes-through"
[ "$(code -H "X-Vault-Token: $ta" -X POST -d '{"data":{"password":"x"}}' "$AURL/v1/secret/data/openova/apps/external-dns/pdns-api/e9")" = 200 ] || l12="$l12 reader-role-cannot-create"
[ "$(srd "$AURL" $X12)$(srd "$BURL" $X12)" = "$SEED12$SEED12" ] || l12="$l12 value-changed"
# The second run with the stand-in API token revoked: any read of a Secret fails the run.
jq -n --arg t "$(cat "$TMP/kube/token")" '{token: $t}' | curl -sf "${RT[@]}" -X POST -o /dev/null -d @- "$AURL/v1/auth/token/revoke" \
  || die "revoking the stand-in API token of L12 failed"
rc=0; run12 "$TMP/run12b.log" || rc=$?
[ "$rc" = 0 ] && ! grep -q -e ': written in ' -e ' of Secret ' "$TMP/run12b.log" && [ "$(srd "$AURL" $C12)" = "$v12" ] \
  && grep -qx "secrets-birth: $X12: present in $A" "$TMP/run12b.log" && grep -qx "secrets-birth: $Y12: present in $B" "$TMP/run12b.log" \
  && grep -qx "secrets-birth: $C12: present in $A" "$TMP/run12b.log" && [ "$(sver "$AURL" $X12)$(sver "$BURL" $Y12)$(sver "$AURL" $C12)" = 111 ] \
  || l12="$l12 second-run(rc=$rc: $(tr '\n' ' ' < "$TMP/run12b.log"))"
# A reader's path and the value's path disagree: exit 1, the path named, nothing written.
curl -sf "${RT[@]}" -X DELETE -o /dev/null "$BURL/v1/secret/metadata/$Y12" || die "deleting $Y12 in B failed"
rc=0; run12 "$TMP/run12c.log" || rc=$?
[ "$rc" = 1 ] && grep -qxF "secrets-birth: FATAL: region $B: secret/data/$Y12 is absent while $P12 is present in $A: raise the epoch" "$TMP/run12c.log" \
  && [ "$(sver "$BURL" $Y12)" = 0 ] && ! grep -q ': written in ' "$TMP/run12c.log" || l12="$l12 lost-reader(rc=$rc: $(tr '\n' ' ' < "$TMP/run12c.log"))"
sed 's|/e1 |/e2 |' "$TMP/plan12" > "$TMP/plan12e2"
curl -sf "${RT[@]}" -X POST -o /dev/null -d '{"data":{"password":"another-writer"}}' "$AURL/v1/secret/data/openova/apps/external-dns/pdns-api/e2" \
  || die "writing the reader's path at e2 first failed"
kube_token
rc=0; run12 "$TMP/run12d.log" "$TMP/plan12e2" || rc=$?
[ "$rc" = 1 ] && grep -qxF "secrets-birth: FATAL: region $A: secret/data/openova/apps/external-dns/pdns-api/e2 is present while openova/apps/acme/pdns-key/e2 is absent in $A: raise the epoch" "$TMP/run12d.log" \
  && [ "$(sver "$AURL" openova/apps/acme/pdns-key/e2)$(sver "$BURL" openova/apps/acme/pdns-key/e2)$(sver "$AURL" openova/apps/acme/local-key/e2)$(sver "$AURL" openova/apps/catalyst/acme-local/e2)" = 0000 ] \
  || l12="$l12 squatted-reader(rc=$rc: $(tr '\n' ' ' < "$TMP/run12d.log"))"
# A reader that birthReaders does not list: the store refuses the create right, nothing written.
printf '%s\n' "openova/apps/acme/fresh12/e1 32 0 - self" "openova/apps/external-dns/unlisted/e1 0 0 reader:bp-x:k self" > "$TMP/plan12u"
rc=0; run12 "$TMP/run12u.log" "$TMP/plan12u" || rc=$?
[ "$rc" = 1 ] && grep -qxF "secrets-birth: FATAL: region $A: no create right on secret/data/openova/apps/external-dns/unlisted/e1" "$TMP/run12u.log" \
  && [ "$(sver "$AURL" openova/apps/acme/fresh12/e1)" = 0 ] || l12="$l12 unlisted(rc=$rc: $(tr '\n' ' ' < "$TMP/run12u.log"))"
[ -z "$l12" ] && pass "L12 readers: the seed Job (role secrets-birth-readers-acme) writes the value of Secret pdns-old to $P12 and its readers external-dns and powerdns-admin in A and B, a new value of 32 to $L12 and its reader in A only; each reader reads its own prefix and no other; the Job creates there and reads, overwrites and lists nothing, and role secrets-birth cannot; a second run writes and reads nothing; a reader that lost its value, a reader written by another, an unlisted reader: exit 1, nothing written" || fail "L12:$l12"

# ── L13 ───────────────────────────────────────────────────────────────────
P13A=acme/sa/wordpress/blog-a-db-password/e1; P13B=acme/sa/wordpress/blog-b-db-password/e1
l13=""
[ "$(cat "$TMP/plan13-blog-a")" = "$P13A 32 0 - all" ] && [ "$(cat "$TMP/plan13-blog-b")" = "$P13B 32 0 - all" ] \
  || l13="$l13 plans($(cat "$TMP/plan13-blog-a" "$TMP/plan13-blog-b" | tr '\n' ';'))"
for rel in blog-a blog-b; do
  rc=0; FXY="$TMP/fx13-$rel.yaml" PLAN="$TMP/plan13-$rel" run acme "$TMP/run13-$rel.log" || rc=$?
  [ "$rc" = 0 ] || l13="$l13 $rel(rc=$rc: $(tr '\n' ' ' < "$TMP/run13-$rel.log"))"
done
a13="$(rd "$AURL" $P13A)"; b13="$(rd "$AURL" $P13B)"
[ "${#a13}" = 32 ] && [ "${#b13}" = 32 ] && [ "$a13" != "$b13" ] && [ "$(rd "$BURL" $P13A)" = "$a13" ] && [ "$(rd "$BURL" $P13B)" = "$b13" ] \
  && [ "$(ver "$AURL" $P13A)$(ver "$BURL" $P13A)$(ver "$AURL" $P13B)$(ver "$BURL" $P13B)" = 1111 ] || l13="$l13 values(${#a13}/${#b13})"
rc=0; FXY="$TMP/fx13-blog-a.yaml" PLAN="$TMP/plan13-blog-a" run acme "$TMP/run13-again.log" || rc=$?
[ "$rc" = 0 ] && ! grep -q ': written in ' "$TMP/run13-again.log" && [ "$(rd "$AURL" $P13A)$(rd "$AURL" $P13B)" = "$a13$b13" ] || l13="$l13 second-run(rc=$rc)"
# The Pod's read, as the policy workload that bp-openbao renders: its own account's path, not another's.
curl -sf "${RT[@]}" -X POST -o /dev/null -d '{"role_type":"jwt","user_claim":"sub","bound_audiences":["openbao-live"],"claim_mappings":{"/kubernetes.io/namespace":"service_account_namespace","/kubernetes.io/sa":"service_account_name"},"token_policies":["workload"],"token_ttl":"15m"}' \
  "$AURL/v1/auth/login-jwt/role/workload" || l13="$l13 workload-role"
tw="$(login "$AURL/v1/auth/login-jwt/login" workload "$(mint acme wordpress)")"; to="$(login "$AURL/v1/auth/login-jwt/login" workload "$(mint acme other)")"
[ -n "$tw" ] && [ -n "$to" ] && [ "$(curl -s -H "X-Vault-Token: $tw" "$AURL/v1/mounted/data/$P13B" | jq -r '.data.data.password // empty')" = "$b13" ] \
  && [ "$(code -H "X-Vault-Token: $to" "$AURL/v1/mounted/data/$P13B")" = 403 ] || l13="$l13 pod-read"
[ -z "$l13" ] && pass "L13 perRelease: releases blog-a and blog-b of one chart in acme write their own value at $P13A and $P13B in A and B (version 1, 32 characters, two values); a second run writes nothing; account wordpress reads it as policy workload, account other is refused" || fail "L13:$l13"

# ── L14 ───────────────────────────────────────────────────────────────────
# A store from before the per-release account: the stand-in role
# secrets-birth binds only secrets-birth, as bp-openbao's did. The jwt
# stand-in refuses the account fx-secrets-birth for its bound claim (400); the
# curl in front of the birth script answers that refusal as Kubernetes auth
# does (OpenBao 2.7.2 path_login.go: 403 "service account name not
# authorized"), or with REFUSE_AS, and passes every other request on.
standin() {  # $1 the service account names (JSON) that the stand-in role secrets-birth of A binds
  jq -c --argjson sa "$1" '{role_type: "jwt", user_claim: "sub", bound_audiences: ["openbao-live"], token_policies: .policies, token_ttl: "15m",
    bound_claims_type: "glob", bound_claims: {"/kubernetes.io/sa": $sa},
    claim_mappings: {"/kubernetes.io/namespace": "service_account_namespace", "/kubernetes.io/sa": "service_account_name"}}' "$TMP/desired-A/auth.kubernetes.role.secrets-birth.json" \
    | curl -sf "${RT[@]}" -X POST -o /dev/null -d @- "$AURL/v1/auth/login-jwt/role/secrets-birth"
}
l14=""; P14=acme/shared/late/e1
REAL_CURL="$(command -v curl)"; export REAL_CURL
mkdir -p "$TMP/old-store"
cat > "$TMP/old-store/curl" <<'EOF'
#!/bin/sh
case "$*" in
  */v1/auth/login-jwt/login*)
    o="$("$REAL_CURL" "$@")" || exit $?
    if [ "$(printf '%s\n' "$o" | tail -n 1)" = 400 ] && printf '%s' "$o" | grep -q 'bound claim'; then
      printf '{"errors":["%s"]}\n403' "${REFUSE_AS:-service account name not authorized}"; exit 0
    fi
    printf '%s' "$o"; exit 0 ;;
esac
exec "$REAL_CURL" "$@"
EOF
chmod +x "$TMP/old-store/curl"
printf '%s 32 0 - all\n' "$P14" > "$TMP/plan14"
standin '["secrets-birth"]' || l14="$l14 old-role"
o14="$(printf '{"role":"secrets-birth","jwt":"%s"}' "$(mint acme "$(jobsa "$TMP/fx.yaml")")" | curl -s -w '\n%{http_code}' -X POST -d @- "$AURL/v1/auth/login-jwt/login")"
[ "$(printf '%s\n' "$o14" | tail -n 1)" = 400 ] && grep -q 'bound claim' <<<"$o14" || l14="$l14 stand-in-refusal($(printf '%s' "$o14" | tr '\n' ' '))"
# Another refusal (403, namespace not authorized) fails the run at once, nothing written.
rc=0; ( export PATH="$TMP/old-store:$PATH" LOGIN_WAIT_SECONDS=1 REFUSE_AS="namespace not authorized"; PLAN="$TMP/plan14" run acme "$TMP/run14-other.log" ) || rc=$?
[ "$rc" = 1 ] && grep -q 'refused (HTTP 403)' "$TMP/run14-other.log" && ! grep -q 'trying again' "$TMP/run14-other.log" \
  && [ "$(ver "$AURL" $P14)$(ver "$BURL" $P14)" = 00 ] || l14="$l14 other-refusal(rc=$rc: $(tr '\n' ' ' < "$TMP/run14-other.log"))"
# The account's refusal: the run waits, writes nothing, and goes on once the role binds *-secrets-birth.
( export PATH="$TMP/old-store:$PATH" LOGIN_WAIT_SECONDS=1; PLAN="$TMP/plan14" run acme "$TMP/run14.log" ) & p14=$!; PIDS+=("$p14")
for _ in $(seq 60); do w14="$(grep -c 'trying again in 1 s' "$TMP/run14.log" 2>/dev/null || true)"; [ "${w14:-0}" -ge 3 ] && break; sleep 0.5; done
kill -0 "$p14" 2>/dev/null && [ "${w14:-0}" -ge 3 ] && [ "$(ver "$AURL" $P14)$(ver "$BURL" $P14)" = 00 ] || l14="$l14 no-wait(waits=${w14:-0}: $(tr '\n' ' ' < "$TMP/run14.log"))"
standin "$(jq -c .bound_service_account_names "$TMP/desired-A/auth.kubernetes.role.secrets-birth.json")" || l14="$l14 new-role"
rc=0; wait "$p14" || rc=$?
v14="$(rd "$AURL" $P14)"
[ "$rc" = 0 ] && [ "${#v14}" = 32 ] && [ "$(rd "$BURL" $P14)" = "$v14" ] && [ "$(ver "$AURL" $P14)$(ver "$BURL" $P14)" = 11 ] \
  && grep -q 'login as secrets-birth on auth/login-jwt: the store does not bind this ServiceAccount yet (service account name not authorized)' "$TMP/run14.log" \
  || l14="$l14 after(rc=$rc A=${#v14}: $(tr '\n' ' ' < "$TMP/run14.log"))"
[ -z "$l14" ] && pass "L14 a store whose role secrets-birth binds only secrets-birth: the Job of fx-secrets-birth is refused (403, service account name not authorized), logs in again every second with nothing written, and once the role binds *-secrets-birth writes $P14 in A and B (version 1, 32 characters, one value); a 403 for another reason fails the run at once (exit 1), nothing written" || fail "L14:$l14"

# ── L15 ───────────────────────────────────────────────────────────────────
# A follower region (primary false, its values pushed by the primary): the Job
# of fx15 writes reader copies only, from the mounted Secret of each received
# value, and only once that Secret holds the epoch its path names. The mounted
# Secrets are the files of vol15, as the Job's volumes copy-0 (a15) and copy-1
# (c15) mount them: the value under password, the epoch beside it. The values
# at A15 and C15 in A stand in for the primary's push.
A15=openova/apps/acme/a15/e2; B15=openova/apps/acme/b15/e2; C15=openova/apps/acme/c15/e2
XA15=openova/apps/external-dns/pdns-api/e2; XB15=openova/apps/catalyst/acme-local/e2; XC15=openova/apps/powerdns-admin/pdns-api-credentials/e2
l15=""
[ "$(cat "$TMP/plan15all")" = "$(printf '%s\n' "$A15 0 0 received:/etc/secrets-birth/copy-0/password self" "$XA15 0 0 reader:bp-external-dns:api-key self" \
  "$B15 32 0 seed:never-made/token self" "$XB15 0 0 reader:bp-catalyst-platform:token self" \
  "$C15 0 0 received:/etc/secrets-birth/copy-1/password self" "$XC15 0 0 reader:bp-powerdns-admin:api-key,url self")" ] \
  || die "the rendered plan of L15: $(tr '\n' ';' < "$TMP/plan15all")"
[ "$(envof BAO_ROLE "$TMP/fx15.yaml")" = secrets-birth-readers-acme ] || die "the follower Job of L15 logs in as $(envof BAO_ROLE "$TMP/fx15.yaml")"
[ "$(grep -c '^    force-sync: "2"$' "$TMP/fx15.yaml")" = 2 ] && [ "$(grep -c '^        "epoch": "2"$' "$TMP/fx15.yaml")" = 2 ] \
  || die "the ExternalSecrets of a15 and c15 do not follow epoch 2 (the force-sync annotation and the epoch key)"
names15="$(sed -n 's/^    resourceNames: //p' "$TMP/fx15.yaml" | jq -r '.[]' | tr '\n' ' ')"
[ "$names15" = "never-made " ] || die "the rendered Role of L15 names: $names15"
pol=" path \"$KS/never-made\" { capabilities = [\"read\"] }"
jq -n --arg p "$pol" '{policy: $p}' | curl -sf "${RT[@]}" -X PUT -o /dev/null -d @- "$AURL/v1/sys/policies/acl/kube-standin" || die "the stand-in policy of L15 was refused"
kube_token
sed "s|/etc/secrets-birth/|$TMP/vol15/|" "$TMP/plan15all" > "$TMP/plan15"
# vol15 <volume> <value> <epoch>: the mounted Secret turns, its value first.
vol15() { mkdir -p "$TMP/vol15/$1"; printf '%s' "$2" > "$TMP/vol15/$1/password"; printf '%s' "$3" > "$TMP/vol15/$1/epoch"; }
OA15="$(openssl rand -hex 16)"; OC15="$(openssl rand -hex 16)"; VA15="$(openssl rand -hex 16)"; VC15="$(openssl rand -hex 16)"
vol15 copy-0 "$OA15" 1; vol15 copy-1 "$OC15" 1
for p in "$A15=$VA15" "$C15=$VC15" "${A15%/e2}/e3=$VA15" "${C15%/e2}/e3=$VC15"; do
  curl -sf "${RT[@]}" -X POST -o /dev/null -d "{\"data\":{\"password\":\"${p#*=}\"}}" "$AURL/v1/secret/data/${p%%=*}" || die "writing ${p%%=*} in A failed"
done
# none15 <when>: nothing written in A or B; the reader's path another wrote is kept at version 1.
none15() {
  [ "$(sver "$AURL" $B15)$(sver "$AURL" $XB15)$(sver "$AURL" $XC15)$(sver "$AURL" $XA15)" = 0001 ] \
    && [ "$(sver "$BURL" $B15)$(sver "$BURL" $XB15)$(sver "$BURL" $XC15)" = 000 ] || l15="$l15 written-$1"
}
run15() { ( export EPOCH_WAIT_SECONDS=1; FXY="$TMP/fx15.yaml" BIRTH="$TMP/birth15.sh" PLAN="$2" run acme "$1" ); }
NA15="secrets-birth: $A15: its Secret holds epoch 1, this run writes epoch 2: not yet, again in 1 s"
NC15="secrets-birth: $C15: its Secret holds epoch 1, this run writes epoch 2: not yet, again in 1 s"
run15 "$TMP/run15.log" "$TMP/plan15" & p15=$!; PIDS+=("$p15")
for _ in $(seq 60); do w15="$(grep -cxF "$NA15" "$TMP/run15.log" 2>/dev/null || true)"; [ "${w15:-0}" -ge 3 ] && break; sleep 0.5; done
kill -0 "$p15" 2>/dev/null && [ "${w15:-0}" -ge 3 ] && ! grep -qvxF "$NA15" "$TMP/run15.log" || l15="$l15 no-wait-a15(waits=${w15:-0}: $(tr '\n' ' ' < "$TMP/run15.log"))"
none15 while-a15-holds-epoch-1
vol15 copy-0 "$VA15" 2
for _ in $(seq 60); do w15="$(grep -cxF "$NC15" "$TMP/run15.log" 2>/dev/null || true)"; [ "${w15:-0}" -ge 2 ] && break; sleep 0.5; done
kill -0 "$p15" 2>/dev/null && [ "${w15:-0}" -ge 2 ] && ! grep -qvxF -e "$NA15" -e "$NC15" "$TMP/run15.log" || l15="$l15 no-wait-c15(waits=${w15:-0}: $(tr '\n' ' ' < "$TMP/run15.log"))"
none15 while-c15-holds-epoch-1
vol15 copy-1 "$VC15" 2
rc=0; wait "$p15" || rc=$?
vb15="$(srd "$AURL" $B15)"
[ "$rc" = 0 ] && [ "$(srd "$AURL" $XC15)" = "$VC15" ] && [ "$(sver "$AURL" $XC15)" = 1 ] || l15="$l15 from-the-e2-value(rc=$rc: $(tr '\n' ' ' < "$TMP/run15.log"))"
[ "$(srd "$AURL" $XA15)" = another-writer ] && [ "$(sver "$AURL" $XA15)" = 1 ] || l15="$l15 not-kept"
[ "${#vb15}" = 32 ] && [ "$(srd "$AURL" $XB15)" = "$vb15" ] && [ "$(sver "$BURL" $B15)$(sver "$BURL" $XB15)$(sver "$BURL" $XC15)" = 000 ] || l15="$l15 local(${#vb15})"
for l in "$XC15: written in $A for bp-powerdns-admin (keys api-key,url) from the value received" "$XA15: present in $A" \
         "$XB15: written in $A for bp-catalyst-platform (keys token)"; do
  grep -qxF "secrets-birth: $l" "$TMP/run15.log" || l15="$l15 log[$l]"
done
! grep -qF -e "$VA15" -e "$VC15" -e "$OA15" -e "$OC15" -e "${vb15:-no-value}" "$TMP/run15.log" || l15="$l15 value-in-log"
rc=0; run15 "$TMP/run15b.log" "$TMP/plan15" || rc=$?
[ "$rc" = 0 ] && ! grep -q -e ': written in ' -e 'not yet' "$TMP/run15b.log" && [ "$(sver "$AURL" $XC15)$(sver "$AURL" $XB15)$(sver "$AURL" $B15)$(sver "$AURL" $XA15)" = 1111 ] \
  || l15="$l15 second-run(rc=$rc: $(tr '\n' ' ' < "$TMP/run15b.log"))"
# A reader of the local value b15 holds a value at e3 while b15's path is absent: exit 1, nothing written.
sed 's|/e2 |/e3 |' "$TMP/plan15" > "$TMP/plan15e3"
vol15 copy-0 "$VA15" 3; vol15 copy-1 "$VC15" 3
curl -sf "${RT[@]}" -X POST -o /dev/null -d '{"data":{"password":"another-writer"}}' "$AURL/v1/secret/data/${XB15%/e2}/e3" || die "writing ${XB15%/e2}/e3 first failed"
rc=0; run15 "$TMP/run15c.log" "$TMP/plan15e3" || rc=$?
[ "$rc" = 1 ] && grep -qxF "secrets-birth: FATAL: region $A: secret/data/${XB15%/e2}/e3 is present while ${B15%/e2}/e3 is absent in $A: raise the epoch" "$TMP/run15c.log" \
  && [ "$(sver "$AURL" "${B15%/e2}/e3")$(sver "$AURL" "${XA15%/e2}/e3")$(sver "$AURL" "${XC15%/e2}/e3")" = 000 ] && ! grep -q ': written in ' "$TMP/run15c.log" \
  || l15="$l15 squatted-local(rc=$rc: $(tr '\n' ' ' < "$TMP/run15c.log"))"
[ -z "$l15" ] && pass "L15 a follower region: while the mounted Secret of $A15 holds epoch 1 the Job logs epoch 1 against 2 once a second and writes nothing, and so for $C15; once each holds epoch 2 it writes $XC15 from c15's e2 value (not the e1 value the Secret held, not a15's), keeps $XA15 that another wrote, and writes a new value of 32 to $B15 and $XB15 (not as received), in A only; a second run writes nothing; at e3 a reader of b15 that holds a value while b15's path is absent: exit 1, nothing written" || fail "L15:$l15"

# ── L16 ───────────────────────────────────────────────────────────────────
# The birth Job of the same follower copies the received value to its
# mountedCopies path (source epoch:<file>) only once the mounted Secret holds
# the epoch the path names. The mounted Secret is the files of vol16, as the
# Job's volume copy-0 mounts it: the value under password, the epoch beside it.
M16=acme/sa/app/a16/e2
l16=""
[ "$(cat "$TMP/plan16all")" = "$M16 0 0 epoch:/etc/secrets-birth/copy-0/password self" ] || die "the rendered birth plan of L16: $(tr '\n' ';' < "$TMP/plan16all")"
[ "$(envof MOUNT "$TMP/fx16b.yaml")" = mounted ] && [ "$(envof BAO_ROLE "$TMP/fx16b.yaml")" = secrets-birth ] \
  || die "the birth Job of L16 writes in $(envof MOUNT "$TMP/fx16b.yaml") as $(envof BAO_ROLE "$TMP/fx16b.yaml")"
sed "s|/etc/secrets-birth/|$TMP/vol16/|" "$TMP/plan16all" > "$TMP/plan16"
# vol16 <value> <epoch>: the mounted Secret turns, its value first.
vol16() { mkdir -p "$TMP/vol16/copy-0"; printf '%s' "$1" > "$TMP/vol16/copy-0/password"; printf '%s' "$2" > "$TMP/vol16/copy-0/epoch"; }
O16="$(openssl rand -hex 16)"; V16="$(openssl rand -hex 16)"
vol16 "$O16" 1
run16() { ( export EPOCH_WAIT_SECONDS=1; FXY="$TMP/fx16b.yaml" BIRTH="$TMP/birth16.sh" PLAN="$TMP/plan16" run acme "$1" ); }
N16="secrets-birth: $M16: its Secret holds epoch 1, this run writes epoch 2: not yet, again in 1 s"
run16 "$TMP/run16.log" & p16=$!; PIDS+=("$p16")
for _ in $(seq 60); do w16="$(grep -cxF "$N16" "$TMP/run16.log" 2>/dev/null || true)"; [ "${w16:-0}" -ge 3 ] && break; sleep 0.5; done
kill -0 "$p16" 2>/dev/null && [ "${w16:-0}" -ge 3 ] && ! grep -qvxF "$N16" "$TMP/run16.log" && [ "$(ver "$AURL" $M16)$(ver "$BURL" $M16)" = 00 ] \
  || l16="$l16 no-wait(waits=${w16:-0}: $(tr '\n' ' ' < "$TMP/run16.log"))"
vol16 "$V16" 2
rc=0; wait "$p16" || rc=$?
[ "$rc" = 0 ] && [ "$(rd "$AURL" $M16)" = "$V16" ] && [ "$(ver "$AURL" $M16)$(ver "$BURL" $M16)" = 10 ] && grep -qxF "secrets-birth: $M16: written in $A" "$TMP/run16.log" \
  || l16="$l16 from-the-e2-value(rc=$rc: $(tr '\n' ' ' < "$TMP/run16.log"))"
! grep -qF -e "$O16" -e "$V16" "$TMP/run16.log" || l16="$l16 value-in-log"
rc=0; run16 "$TMP/run16b.log" || rc=$?
[ "$rc" = 0 ] && grep -qxF "secrets-birth: $M16: present in $A" "$TMP/run16b.log" && ! grep -q -e ': written in ' -e 'not yet' "$TMP/run16b.log" && [ "$(ver "$AURL" $M16)" = 1 ] \
  || l16="$l16 second-run(rc=$rc: $(tr '\n' ' ' < "$TMP/run16b.log"))"
[ -z "$l16" ] && pass "L16 a follower region's birth Job: while the mounted Secret of a16 holds epoch 1 it logs epoch 1 against 2 once a second and writes nothing to the mounted copy $M16; once it holds epoch 2 it writes $M16 in $A only from the e2 value (not the e1 value the Secret held); a second run writes nothing" || fail "L16:$l16"

if [ "$FAIL" -ne 0 ]; then tail -30 "$TMP/reconcile.log"; echo "FAIL: secrets-lib birth Job against two OpenBao servers"; exit 1; fi
echo "PASS: secrets-lib birth Job — a shared tier B value in every region, a second run changes nothing"
