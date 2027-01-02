#!/usr/bin/env bash
# secrets-lib — render gate of the three library templates (SEC-200).
#
# A fixture chart in a temporary directory uses the library through a file
# dependency, the way a platform chart does, and renders in namespace acme:
#
#   R1  openova.secretStores: ServiceAccount eso-reader (no token mount) and
#       SecretStore openbao (mount secret, role eso-ns), exactly; no store
#       for mounted/;
#   R2  a mounted value (scope sa), one region: no Secret, ExternalSecret,
#       PushSecret or Password; the birth Job's plan holds exactly
#       acme/sa/wordpress/db-password/e1, this region only; the Job logs in
#       as secrets-birth with a projected token for audience openbao, ends on
#       exit 3; the chart renders no network policy (the policy chart owns them);
#   R3  a shared mounted value in the primary of two regions: reach "all",
#       the peer's OpenBao address and this region's id reach the Job;
#   R4  the same chart in the region that is not the primary: no Job for the
#       shared value; a value with sharedAcrossRegions false is written there
#       for that region only;
#   R5  a synced value: Password, PushSecret (IfNotExists, deletionPolicy
#       None: no finalizer, the value stays) into openbao alone; in the
#       primary a second PushSecret (Replace) from Secret <name>, key
#       password-e<epoch>, into ClusterSecretStore vault-<peer>, so that a
#       peer never gets a value of its own; ExternalSecret with the register
#       id; in the other region only the ExternalSecret. A value of one
#       region renders no push to a peer and a plain Secret. Its mountedCopies
#       are taken in every region from the Secret of their own epoch, and no
#       value joins it;
#   R6  mountedCopies: the Job copies Secret <name> into
#       mounted/acme/sa/<sa>/<name>/e<epoch>, from a read-only Secret volume;
#   R7  raising an epoch renames the Job (a new run);
#   R8  openova.envFromFiles renders exactly the shim text, each exec
#       argument shell-quoted;
#   R9  a named key and a placeholder (SEC-201): the plan line carries the
#       key as a sixth field and a placeholder as source "empty", length and
#       symbols 0; key password renders the line of a value without the new
#       fields; a shared placeholder in the primary still reaches the peers;
#   R10 the namespace input (SEC-217), both cases of one chart (stores, a
#       mounted value, a synced value with a copy, a shared value of the
#       primary): without it (or null) every object is in namespace acme and every
#       path of the birth Job's plan is below acme/; with namespace
#       org-services every object, path, remote key and peer role names
#       org-services and nothing names acme. In both the Job's namespace is
#       the first part of every path it writes: a birth Job in one namespace
#       is never given a path of another unless the input names it;
#   R11 a template (SEC-219), the role Secret of a database operator in
#       namespace postgres: target.template with type kubernetes.io/basic-auth,
#       label cnpg.io/reload "true" and keys username and password, exactly;
#   R12 copies (SEC-219): one ExternalSecret per copy, by name, in the value's
#       namespace (a copy that names that namespace too), each of the same
#       remote key and register id, with its own template or none;
#   R13 join (SEC-219): one Secret carries two values, each under its own
#       key; the joined value is born (Password, PushSecret) but renders no
#       ExternalSecret; a copy carries both;
#   R14 seedFrom (SEC-226): each plan line of a seeded value has source
#       seed:<Secret>/<key>; Role fx-secrets-birth-seed grants get on exactly the
#       Secrets of this region's plan, bound to fx-secrets-birth; the Job gets an
#       API token (no audience) and the cluster CA; a plan without a seed
#       renders none of it;
#   R15 source external (SEC-228), primary of two regions and the other
#       region: only ExternalSecrets (no Password, PushSecret or Job), each
#       reading openova/apps/<ns>/<name>/e<epoch> with its template and the
#       joined external value, annotated with the writer, exactly; a
#       generated value of the same chart renders as alone;
#   R16 source generated renders the value without source, byte for byte;
#   R17 seedFrom on a synced value (SEC-254), primary of two regions, the
#       other region and alone: no Password or PushSecret for it; Job
#       <release>-secrets-seed-<hash> (mount secret, the API token, no Secret volume,
#       R14's script) holds exactly its lines openova/apps/<ns>/<name>/e<epoch>
#       with source seed:<Secret>/<key>; the birth Job keeps the mounted seed
#       and copies; the Role names every seed; its ExternalSecrets are those
#       of the value without seedFrom, byte for byte;
#   R18 readers (SEC-225), primary of two regions and the other region: each
#       reader is a line openova/apps/<reader ns>/<name>/e<epoch> with source
#       reader:<chart>:<keys> and the value's reach, right after the value's
#       seed line; the seed Job logs in as secrets-birth-readers-<ns> and runs
#       the probe; nothing renders in a reader's namespace; without readers
#       every other object is the same, byte for byte, and the seed Job is
#       R17's; a region that writes no reader line logs in as secrets-birth;
#   R19 secret-not-in-env (SEC-256): every env entry of every Job rendered
#       above is a plain value, the names are exactly the Jobs' inputs, and
#       none matches the policy's own name pattern (read from the policy);
#       the predicate refuses PEER_TOKEN_ROLE, the name used before;
#   R20 perRelease (SEC-264), two releases blog-a and blog-b of one chart in
#       acme, primary of two regions: each object and path of a per-release
#       value (mounted, synced with join, copy and mountedCopies, seeded)
#       carries <release>-<name>, exactly; each release renders its own
#       birth identity (ServiceAccount <release>-secrets-birth, Role and
#       RoleBinding <release>-secrets-birth-seed), so the two releases share
#       no kind and name, only the plan line of the value that is not per
#       release; a joined value keeps its key; names of 63 characters render
#       (a value's, the ServiceAccount's, the seed Role's); perRelease false
#       renders as no perRelease, byte for byte, and names only the birth
#       identity per release;
#   R21 pushToPeers (SEC-341), primary of two regions and the other region:
#       in the primary every plan line reaches this region only and no Job
#       names a peer; the shared seeded value goes to the peer by PushSecret
#       <name>-e<epoch> from key password of its Secret, exactly; a generated
#       value keeps its own PushSecret; pushToPeers false, null and one
#       region render as without it, byte for byte; the other region renders
#       as without it: the ExternalSecrets and a birth Job that only copies,
#       with no activeDeadlineSeconds and a Secret volume that is not
#       optional; a Job with a value to write has no deadline either and
#       says it waits for its store to bind its ServiceAccount (R2), the copy
#       Job of R6 says it waits for its Secrets;
#   R22 readers of a shared seeded value of pushToPeers (SEC-224), primary of
#       two regions and the other region: the primary's seed Job writes the
#       value and its readers with reach self and runs R18's script; the other
#       region's seed Job has the line received:<file> for the value (its
#       Secret, a volume that is not optional, no deadline), then each reader
#       with length and symbols 0 (never generated), logs in as role
#       secrets-birth-readers-<ns> and writes each reader where absent from
#       the value received (put: check-and-set 0); the ExternalSecret of the
#       value is as without readers but for two lines, annotation force-sync
#       and template key epoch, both the epoch, and its volume takes every key;
#       a raised epoch moves them all (birth-live.sh L15 runs the wait);
#   R23 the wait for a peer region: the script and the Job of a plan whose
#       value reaches a peer hold it (the text logged on each try, no deadline);
#       those of every other plan hold none of it: one region, a region that is
#       not the primary, pushToPeers, and two regions without a shared value
#       have R2's script byte for byte;
#   R24 onlyWithPeers: without peers the render is that of the chart without
#       the entry, byte for byte; with peers, in the primary and in the other
#       region, it is that of the entry without the field, byte for byte, and
#       holds the value: the primary pushes it to both stores, the other
#       region generates none and reads it; false is no field, byte for byte;
#   R25 for (SEC-664): the value lies at mounted/<ns>/sa/<sa>/for/<reader's
#       namespace>/<reader's account>/<name>/e<epoch>, the one line of the plan
#       that differs from the value without it, and the path of openova.bus.*
#       for an account is the path the value of that account is born at;
#   F1-F107 every refused input fails the render with its message; F33 is a
#       copy in another namespace, F45 the seedFrom of an external value
#       (SEC-254), F46 to F51 the seedFrom of SEC-226, F52 to F66 the source
#       external of SEC-228, F67 and F68 the seedFrom of a synced value, F69
#       to F82 the readers of SEC-225, F83 to F88 the perRelease of SEC-264,
#       F89 to F92 the pushToPeers of SEC-341 (F90 is an input that renders:
#       readers of a pushed value are accepted, a join on it is refused by
#       F91), F93 to F95 the birth identity per release (a ServiceAccount or
#       seed Role name over 63 characters or not [a-z0-9-]), F96 and F97 the
#       birthReaders of SEC-224 (the other region of a pushed value with
#       readers needs the entry of its namespace, naming the reader's path),
#       F98 a template key epoch there (the library writes it), F99 an
#       onlyWithPeers that is not a boolean, F100 without peers a join on an
#       onlyWithPeers value by a value that is not one, F101 to F107 the for
#       of SEC-664 (synced, shared, no map, an unknown field, no namespace, no
#       account, a wildcard as the name).
#
# Tools: helm, grep, awk, diff. No yq: the acceptance job runs it as is.
set -euo pipefail

LIB="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
FAIL=0
pass() { echo "  PASS  $1"; }
fail() { echo "  FAIL  $1"; FAIL=1; }

FX="$TMP/fx"
mkdir -p "$FX/templates"
cat > "$FX/Chart.yaml" <<EOF
apiVersion: v2
name: fx
version: 0.1.0
dependencies:
  - name: secrets-lib
    version: 0.1.0
    repository: "file://$LIB"
EOF
# The input namespace is given only when the values hold the key: every other
# case calls the library as a chart that does not know it (the default).
cat > "$FX/templates/all.yaml" <<'EOF'
{{- $in := dict "ctx" . "secrets" .Values.generatedSecrets "peers" .Values.peers "primary" .Values.primary "self" .Values.self }}
{{- if hasKey .Values "namespace" }}{{ $_ := set $in "namespace" .Values.namespace }}{{ end }}
{{- if hasKey .Values "pushToPeers" }}{{ $_ := set $in "pushToPeers" .Values.pushToPeers }}{{ end }}
{{- if .Values.stores }}{{ include "openova.secretStores" (ternary (dict "ctx" . "namespace" .Values.namespace) . (hasKey .Values "namespace")) }}{{ end }}
{{- include "openova.generatedSecrets" $in }}
EOF
cat > "$FX/templates/shim.yaml" <<'EOF'
{{- if .Values.shim }}
apiVersion: v1
kind: Pod
metadata:
  name: shim
spec:
  containers:
    - name: app
      image: busybox
      {{- include "openova.envFromFiles" .Values.shim | nindent 6 }}
{{- end }}
EOF
printf 'stores: false\ngeneratedSecrets: {}\npeers: []\n' > "$FX/values.yaml"
helm dependency build "$FX" >/dev/null

# r <values file> <out>: render the fixture in namespace acme, as release REL (default fx).
r() { helm template "${REL:-fx}" "$FX" --namespace acme -f "$1" > "$2" 2> "$2.err"; }
# doc <file> <kind> <name>: the one document of that kind and name.
doc() {
  awk -v k="$2" -v n="$3" '
    function flush() { if (kind == k && name == n) printf "%s", buf; buf = ""; kind = ""; name = ""; meta = 0 }
    /^---/ { flush(); next }
    /^# Source: / { next }
    /^kind: / { kind = $2 }
    /^metadata:/ { meta = 1 }
    meta && /^  name: / && name == "" { name = $2 }
    { buf = buf $0 "\n" }
    END { flush() }' "$1"
}
kinds() { grep -E '^kind: ' "$1" | awk '{print $2}' | LC_ALL=C sort | uniq -c | awk '{print $2 "=" $1}' | tr '\n' ' '; }
# plan <file>: the plan lines of the birth ConfigMap.
plan() { awk '/^  plan: \|/ { on = 1; next } on && /^  [a-z]/ { on = 0 } on { sub(/^    /, ""); if ($0 != "") print }' "$1"; }
has() { doc "$1" "$2" "$3" > "$TMP/has.doc"; grep -qxF -- "$4" "$TMP/has.doc"; }
jobname() { grep -E '^  name: [a-z0-9-]+-secrets-birth-[0-9a-f]{10}$' "$1" | sed -n 1p | awk '{print $2}'; }

# ── R1 ──────────────────────────────────────────────────────────────────
printf 'stores: true\n' > "$TMP/r1.v"
r "$TMP/r1.v" "$TMP/r1.yaml"
cat > "$TMP/r1.want" <<'EOF'
apiVersion: v1
kind: ServiceAccount
metadata:
  name: eso-reader
  namespace: "acme"
  labels:
    app.kubernetes.io/component: eso-reader
    secrets.openova.io/library: secrets-lib
automountServiceAccountToken: false
apiVersion: external-secrets.io/v1
kind: SecretStore
metadata:
  name: openbao
  namespace: "acme"
  labels:
    secrets.openova.io/library: secrets-lib
spec:
  provider:
    vault:
      server: "https://openbao.openbao.svc.cluster.local:8202"
      caProvider:
        type: ConfigMap
        name: openbao-listener-trust
        key: ca.crt
      path: secret
      version: v2
      auth:
        kubernetes:
          mountPath: kubernetes
          role: eso-ns
          serviceAccountRef:
            name: eso-reader
EOF
{ doc "$TMP/r1.yaml" ServiceAccount eso-reader; doc "$TMP/r1.yaml" SecretStore openbao; } > "$TMP/r1.got"
if diff -u "$TMP/r1.want" "$TMP/r1.got" && [ "$(kinds "$TMP/r1.yaml")" = "ConfigMap=1 SecretStore=1 ServiceAccount=1 " ]; then
  pass "R1 secretStores: eso-reader and SecretStore openbao exactly, nothing for mounted/"
else fail "R1 secretStores ($(kinds "$TMP/r1.yaml"))"; fi

# ── R2 ──────────────────────────────────────────────────────────────────
cat > "$TMP/r2.v" <<'EOF'
generatedSecrets:
  db-password:
    delivery: mounted
    epoch: 1
    serviceAccount: wordpress
EOF
r "$TMP/r2.v" "$TMP/r2.yaml"
J2="$(jobname "$TMP/r2.yaml")"
doc "$TMP/r2.yaml" Job "$J2" > "$TMP/r2.job"
r2=""
[ "$(kinds "$TMP/r2.yaml")" = "ConfigMap=2 Job=1 ServiceAccount=1 " ] || r2="$r2 kinds($(kinds "$TMP/r2.yaml"))"
[ "$(plan "$TMP/r2.yaml")" = "acme/sa/wordpress/db-password/e1 32 0 - self" ] || r2="$r2 plan($(plan "$TMP/r2.yaml"))"
for l in '      serviceAccountName: fx-secrets-birth' '      automountServiceAccountToken: false' \
         '            - {name: BAO_ROLE, value: secrets-birth}' '            - {name: PEERS, value: ""}' \
         '                  audience: openbao' '          values: [3]' '      - action: FailJob' \
         '          args: ["/etc/secrets-birth/plan/birth.sh"]'; do
  grep -qxF -- "$l" "$TMP/r2.job" || r2="$r2 job-line[$l]"
done
has "$TMP/r2.yaml" ConfigMap "$J2" '    #!/bin/sh' || r2="$r2 script"
[ -z "$r2" ] && pass "R2 mounted, one region: only the birth Job (plan acme/sa/wordpress/db-password/e1 self), no Secret, ExternalSecret or PushSecret" || fail "R2:$r2"

# ── R3 / R4 ─────────────────────────────────────────────────────────────
cat > "$TMP/r3.v" <<'EOF'
self: hw-a
peers: [hw-b]
primary: true
generatedSecrets:
  token:
    delivery: mounted
    epoch: 2
    length: 40
    symbols: 4
    scope: shared
  local-key:
    delivery: mounted
    epoch: 1
    scope: shared
    sharedAcrossRegions: false
EOF
r "$TMP/r3.v" "$TMP/r3.yaml"
sed 's/^self: hw-a/self: hw-b/; s/^peers: \[hw-b\]/peers: [hw-a]/; s/^primary: true/primary: false/' "$TMP/r3.v" > "$TMP/r4.v"
r "$TMP/r4.v" "$TMP/r4.yaml"
J3="$(jobname "$TMP/r3.yaml")"
r3=""
[ "$(plan "$TMP/r3.yaml")" = "$(printf 'acme/shared/local-key/e1 32 0 - self\nacme/shared/token/e2 40 4 - all')" ] || r3="$r3 plan($(plan "$TMP/r3.yaml" | tr '\n' ';'))"
has "$TMP/r3.yaml" Job "$J3" '            - {name: PEERS, value: "hw-b=https://openbao-hw-b.openbao.svc.cluster.local:8202"}' || r3="$r3 peers-env"
has "$TMP/r3.yaml" Job "$J3" '            - {name: SELF_REGION, value: "hw-a"}' || r3="$r3 self-env"
has "$TMP/r3.yaml" Job "$J3" '            - {name: PEER_ROLE, value: "secrets-birth-acme"}' || r3="$r3 peer-role"
has "$TMP/r3.yaml" Job "$J3" '            - {name: PEER_OIDC_ROLE, value: "openbao-peer-birth-acme"}' || r3="$r3 peer-oidc-role"
[ -z "$r3" ] && pass "R3 primary of two regions: the shared value reaches all, the peer's address and this region's id reach the Job" || fail "R3:$r3"
r4=""
[ "$(plan "$TMP/r4.yaml")" = "acme/shared/local-key/e1 32 0 - self" ] || r4="$r4 plan($(plan "$TMP/r4.yaml" | tr '\n' ';'))"
grep -q 'acme/shared/token' "$TMP/r4.yaml" && r4="$r4 shared-value-rendered"
[ -z "$r4" ] && pass "R4 the other region: nothing for the shared value, its own value for itself only" || fail "R4:$r4"
printf 'self: hw-b\npeers: [hw-a]\nprimary: false\ngeneratedSecrets:\n  token: {delivery: mounted, epoch: 1, scope: shared}\n' > "$TMP/r4b.v"
r "$TMP/r4b.v" "$TMP/r4b.yaml"
[ "$(kinds "$TMP/r4b.yaml")" = "" ] && pass "R4 the other region with only a shared value renders no Job at all" || fail "R4 no-job ($(kinds "$TMP/r4b.yaml"))"

# ── R5 ──────────────────────────────────────────────────────────────────
cat > "$TMP/r5.v" <<'EOF'
self: hw-a
peers: [hw-b]
primary: true
generatedSecrets:
  api-key:
    delivery: synced
    registerId: reg-api-key
    epoch: 3
EOF
r "$TMP/r5.v" "$TMP/r5.yaml"
cat > "$TMP/r5.want" <<'EOF'
apiVersion: generators.external-secrets.io/v1alpha1
kind: Password
metadata:
  name: api-key-e3
  namespace: "acme"
  labels:
    secrets.openova.io/library: secrets-lib
spec:
  length: 32
  digits: 6
  symbols: 0
  noUpper: false
  allowRepeat: true
apiVersion: external-secrets.io/v1alpha1
kind: PushSecret
metadata:
  name: api-key-e3
  namespace: "acme"
  labels:
    secrets.openova.io/library: secrets-lib
spec:
  refreshInterval: 1h
  updatePolicy: IfNotExists
  deletionPolicy: None
  secretStoreRefs:
    - kind: SecretStore
      name: openbao
  selector:
    generatorRef:
      apiVersion: generators.external-secrets.io/v1alpha1
      kind: Password
      name: api-key-e3
  data:
    - match:
        secretKey: password
        remoteRef:
          remoteKey: openova/apps/acme/api-key/e3
          property: password
apiVersion: external-secrets.io/v1alpha1
kind: PushSecret
metadata:
  name: api-key-e3-peers
  namespace: "acme"
  labels:
    secrets.openova.io/library: secrets-lib
spec:
  refreshInterval: 1h
  updatePolicy: Replace
  deletionPolicy: None
  secretStoreRefs:
    - kind: ClusterSecretStore
      name: vault-hw-b
  selector:
    secret:
      name: api-key
  data:
    - match:
        secretKey: password-e3
        remoteRef:
          remoteKey: openova/apps/acme/api-key/e3
          property: password
apiVersion: external-secrets.io/v1
kind: ExternalSecret
metadata:
  name: api-key
  namespace: "acme"
  labels:
    secrets.openova.io/library: secrets-lib
  annotations:
    secrets.openova.io/register-id: "reg-api-key"
    force-sync: "3"
spec:
  refreshInterval: 1h
  secretStoreRef:
    kind: SecretStore
    name: openbao
  target:
    name: api-key
    creationPolicy: Owner
    template:
      engineVersion: v2
      data:
        "epoch": "3"
        "password": "{{ .password }}"
        "password-e3": "{{ .password }}"
  data:
    - secretKey: password
      remoteRef:
        key: openova/apps/acme/api-key/e3
        property: password
EOF
{ doc "$TMP/r5.yaml" Password api-key-e3; doc "$TMP/r5.yaml" PushSecret api-key-e3; doc "$TMP/r5.yaml" PushSecret api-key-e3-peers; doc "$TMP/r5.yaml" ExternalSecret api-key; } > "$TMP/r5.got"
sed 's/^self: hw-a/self: hw-b/; s/^peers: \[hw-b\]/peers: [hw-a]/; s/^primary: true/primary: false/' "$TMP/r5.v" > "$TMP/r5b.v"
r "$TMP/r5b.v" "$TMP/r5b.yaml"
if diff -u "$TMP/r5.want" "$TMP/r5.got" && [ "$(kinds "$TMP/r5.yaml")" = "ExternalSecret=1 Password=1 PushSecret=2 " ] \
   && [ "$(kinds "$TMP/r5b.yaml")" = "ExternalSecret=1 " ]; then
  pass "R5 synced: Password, PushSecret into openbao alone, a push of the Secret's value to vault-hw-b, ExternalSecret with its register id; the other region reads only"
else fail "R5 synced ($(kinds "$TMP/r5.yaml") / $(kinds "$TMP/r5b.yaml"))"; fi
r5=""
# The other region's Secret holds the epoch of its value and no key to send.
doc "$TMP/r5b.yaml" ExternalSecret api-key > "$TMP/r5b.got"
{ grep -qxF '        "epoch": "3"' "$TMP/r5b.got" && grep -qxF '    force-sync: "3"' "$TMP/r5b.got"; } || r5="$r5 b-epoch"
if grep -q 'password-e3' "$TMP/r5b.got"; then r5="$r5 b-sends"; fi
# One region, or a value the regions do not share: no peer, a plain Secret.
sed 's/^peers: .*/peers: []/' "$TMP/r5.v" > "$TMP/r5c.v"
{ cat "$TMP/r5.v"; echo '    sharedAcrossRegions: false'; } > "$TMP/r5d.v"
for v in r5c r5d; do
  r "$TMP/$v.v" "$TMP/$v.yaml" || r5="$r5 $v-render"
  [ "$(kinds "$TMP/$v.yaml")" = "ExternalSecret=1 Password=1 PushSecret=1 " ] || r5="$r5 $v-kinds($(kinds "$TMP/$v.yaml"))"
  if grep -q -e vault- -e epoch: -e force-sync -e template: "$TMP/$v.yaml"; then r5="$r5 $v-peer"; fi
done
# The mounted copy of each region waits for the Secret of its own epoch.
{ cat "$TMP/r5.v"; printf '    mountedCopies:\n      - serviceAccount: app\n'; } > "$TMP/r5e.v"
sed 's/^self: hw-a/self: hw-b/; s/^peers: \[hw-b\]/peers: [hw-a]/; s/^primary: true/primary: false/' "$TMP/r5e.v" > "$TMP/r5f.v"
for v in r5e r5f; do
  r "$TMP/$v.v" "$TMP/$v.yaml" || r5="$r5 $v-render"
  grep -qF 'acme/sa/app/api-key/e3 0 0 epoch:/etc/secrets-birth/copy-0/password self' "$TMP/$v.yaml" || r5="$r5 $v-copy"
done
# A template of its own keeps its keys beside the two of the library.
{ cat "$TMP/r5.v"; printf '    template:\n      data:\n        user: "x"\n'; } > "$TMP/r5g.v"
r "$TMP/r5g.v" "$TMP/r5g.yaml" || r5="$r5 template-render"
for l in '"user": "x"' '"password": "{{ .password }}"' '"password-e3": "{{ .password }}"'; do
  grep -qF "        $l" "$TMP/r5g.yaml" || r5="$r5 template($l)"
done
# No value joins it: it goes to the peers from a Secret of its own.
{ grep -v "registerId:" "$TMP/r5.v"; printf '  other:\n    delivery: synced\n    registerId: reg-other\n    epoch: 1\n    join: [api-key]\n'; } > "$TMP/r5h.v"
if r "$TMP/r5h.v" "$TMP/r5h.yaml"; then r5="$r5 joined-renders"
elif ! grep -qF 'no value joins it' "$TMP/r5h.yaml.err"; then r5="$r5 joined($(tr '\n' ' ' < "$TMP/r5h.yaml.err"))"; fi
[ -z "$r5" ] && pass "R5 a value of one region has no push to a peer; each region's copy waits for the epoch of its value; a template keeps its keys; a joined value is refused" || fail "R5:$r5"

# ── R6 / R7 ─────────────────────────────────────────────────────────────
cat > "$TMP/r6.v" <<'EOF'
generatedSecrets:
  gitea-webhook-token:
    delivery: synced
    registerId: reg-webhook
    epoch: 1
    mountedCopies:
      - serviceAccount: organization-controller
EOF
r "$TMP/r6.v" "$TMP/r6.yaml"
J6="$(jobname "$TMP/r6.yaml")"
r6=""
[ "$(plan "$TMP/r6.yaml")" = "acme/sa/organization-controller/gitea-webhook-token/e1 0 0 /etc/secrets-birth/copy-0/password self" ] || r6="$r6 plan($(plan "$TMP/r6.yaml"))"
has "$TMP/r6.yaml" Job "$J6" '            secretName: gitea-webhook-token' || r6="$r6 volume"
has "$TMP/r6.yaml" Job "$J6" '            - {name: copy-0, mountPath: /etc/secrets-birth/copy-0, readOnly: true}' || r6="$r6 mount"
[ "$(grep -c '^kind: PushSecret' "$TMP/r6.yaml")" = 1 ] || r6="$r6 pushsecrets"
[ -z "$r6" ] && pass "R6 mountedCopies: the Job copies Secret gitea-webhook-token to mounted/, no second PushSecret" || fail "R6:$r6"
sed 's/epoch: 1/epoch: 2/' "$TMP/r2.v" > "$TMP/r7.v"
r "$TMP/r7.v" "$TMP/r7.yaml"
J7="$(jobname "$TMP/r7.yaml")"
[ -n "$J2" ] && [ -n "$J7" ] && [ "$J2" != "$J7" ] && pass "R7 raising the epoch renames the Job ($J2 -> $J7)" || fail "R7 job names '$J2' '$J7'"

# ── R8 ──────────────────────────────────────────────────────────────────
cat > "$TMP/r8.v" <<'EOF'
shim:
  map:
    PGPASSWORD: db-password
    DB_USER: db-user
  exec: ["psql", "-c", "select 'ok'"]
EOF
r "$TMP/r8.v" "$TMP/r8.yaml"
cat > "$TMP/r8.want" <<'EOF'
      command: ["/bin/sh", "-c"]
      args:
        - |
          set -eu
          while IFS='=' read -r var file; do
            [ -n "$var" ] || continue
            [ -r "/var/run/secrets/openova/$file" ] || { echo "openova: secret file $file is not mounted" >&2; exit 78; }
            export "$var=$(cat "/var/run/secrets/openova/$file")"
          done <<'OPENOVA_ENV_MAP'
          DB_USER=db-user
          PGPASSWORD=db-password
          OPENOVA_ENV_MAP
          exec 'psql' '-c' 'select '\''ok'\'''
EOF
awk '/^      command: /{on=1} on' "$TMP/r8.yaml" > "$TMP/r8.got"
diff -u "$TMP/r8.want" "$TMP/r8.got" && pass "R8 envFromFiles: the exact shim text, arguments shell-quoted" || fail "R8 shim text"

# ── R9 ──────────────────────────────────────────────────────────────────
cat > "$TMP/r9.v" <<'EOF'
generatedSecrets:
  model-credential:
    delivery: mounted
    epoch: 1
    serviceAccount: axon
    sharedAcrossRegions: false
    key: document
    placeholder: true
  api:
    delivery: mounted
    epoch: 1
    serviceAccount: app
    key: token
    length: 24
  db-password:
    delivery: mounted
    epoch: 1
    serviceAccount: wordpress
    key: password
    placeholder: false
EOF
r "$TMP/r9.v" "$TMP/r9.yaml"
cat > "$TMP/r9.want" <<'EOF'
acme/sa/app/api/e1 24 0 - self token
acme/sa/wordpress/db-password/e1 32 0 - self
acme/sa/axon/model-credential/e1 0 0 empty self document
EOF
plan "$TMP/r9.yaml" > "$TMP/r9.got"
r9=""
diff -u "$TMP/r9.want" "$TMP/r9.got" || r9="$r9 plan"
[ "$(kinds "$TMP/r9.yaml")" = "ConfigMap=2 Job=1 ServiceAccount=1 " ] || r9="$r9 kinds($(kinds "$TMP/r9.yaml"))"
printf 'self: hw-a\npeers: [hw-b]\nprimary: true\ngeneratedSecrets:\n  seed: {delivery: mounted, epoch: 1, scope: shared, key: document, placeholder: true}\n' > "$TMP/r9b.v"
r "$TMP/r9b.v" "$TMP/r9b.yaml"
J9="$(jobname "$TMP/r9b.yaml")"
[ "$(plan "$TMP/r9b.yaml")" = "acme/shared/seed/e1 0 0 empty all document" ] || r9="$r9 shared-plan($(plan "$TMP/r9b.yaml"))"
has "$TMP/r9b.yaml" Job "$J9" '            - {name: PEERS, value: "hw-b=https://openbao-hw-b.openbao.svc.cluster.local:8202"}' || r9="$r9 shared-peers-env"
[ -z "$r9" ] && pass "R9 named key and placeholder: key as sixth field, placeholder as 'empty' 0 0, key password as before, a shared placeholder reaches the peers" || fail "R9:$r9"

# ── R10 ─────────────────────────────────────────────────────────────────
cat > "$TMP/r10a.v" <<'EOF'
stores: true
self: hw-a
peers: [hw-b]
primary: true
generatedSecrets:
  auth-signing:
    delivery: mounted
    epoch: 1
    serviceAccount: auth
  api-key:
    delivery: synced
    registerId: reg-api-key
    epoch: 1
    mountedCopies:
      - serviceAccount: auth
  token:
    delivery: mounted
    epoch: 1
    scope: shared
EOF
{ cat "$TMP/r10a.v"; printf 'namespace: org-services\n'; } > "$TMP/r10b.v"
r10=""
r "$TMP/r10a.v" "$TMP/r10a.yaml" || r10="$r10 a-render($(tr '\n' ' ' < "$TMP/r10a.yaml.err"))"
r "$TMP/r10b.v" "$TMP/r10b.yaml" || r10="$r10 b-render($(tr '\n' ' ' < "$TMP/r10b.yaml.err"))"
# nslines <file>: per distinct namespace line, the count of documents and the namespace.
nslines() { grep -E '^  namespace: ' "$1" | LC_ALL=C sort | uniq -c | awk '{print $1 " " $3 ";"}' | tr -d '\n'; }
# heads <file>: the first part of every path of the plan, each once.
heads() { plan "$1" | awk -F/ '{print $1}' | LC_ALL=C sort -u | tr '\n' ' '; }
# jobns <file> <job>: the namespace of the birth Job.
jobns() { doc "$1" Job "$2" | awk '/^  namespace: / && !n { print $2; n = 1 }'; }
# Each measure is taken once; on a failed (empty) render it is empty and fails below.
KA="$(kinds "$TMP/r10a.yaml" || true)"; KB="$(kinds "$TMP/r10b.yaml" || true)"
NA="$(nslines "$TMP/r10a.yaml" || true)"; NB="$(nslines "$TMP/r10b.yaml" || true)"
JA="$(jobname "$TMP/r10a.yaml" || true)"; JB="$(jobname "$TMP/r10b.yaml" || true)"
JNA="$(jobns "$TMP/r10a.yaml" "$JA" || true)"; JNB="$(jobns "$TMP/r10b.yaml" "$JB" || true)"
HA="$(heads "$TMP/r10a.yaml" || true)"; HB="$(heads "$TMP/r10b.yaml" || true)"
[ "$KA" = "ConfigMap=3 ExternalSecret=1 Job=1 Password=1 PushSecret=2 SecretStore=1 ServiceAccount=2 " ] || r10="$r10 a-kinds($KA)"
[ "$NA" = '11 "acme";' ] || r10="$r10 a-namespaces($NA)"
cat > "$TMP/r10a.want" <<'EOF'
acme/sa/auth/api-key/e1 0 0 epoch:/etc/secrets-birth/copy-0/password self
acme/sa/auth/auth-signing/e1 32 0 - all
acme/shared/token/e1 32 0 - all
EOF
plan "$TMP/r10a.yaml" > "$TMP/r10a.got"
diff -u "$TMP/r10a.want" "$TMP/r10a.got" || r10="$r10 a-plan"
[ "$JNA" = '"acme"' ] && [ "$HA" = 'acme ' ] || r10="$r10 a-job-writes-another($JNA / $HA)"
has "$TMP/r10a.yaml" Job "$JA" '            - {name: PEER_ROLE, value: "secrets-birth-acme"}' || r10="$r10 a-peer-role"
[ "$KB" = "ConfigMap=3 ExternalSecret=1 Job=1 Password=1 PushSecret=2 SecretStore=1 ServiceAccount=2 " ] || r10="$r10 b-kinds($KB)"
[ "$NB" = '11 "org-services";' ] || r10="$r10 b-namespaces($NB)"
cat > "$TMP/r10b.want" <<'EOF'
org-services/sa/auth/api-key/e1 0 0 epoch:/etc/secrets-birth/copy-0/password self
org-services/sa/auth/auth-signing/e1 32 0 - all
org-services/shared/token/e1 32 0 - all
EOF
plan "$TMP/r10b.yaml" > "$TMP/r10b.got"
diff -u "$TMP/r10b.want" "$TMP/r10b.got" || r10="$r10 b-plan"
[ "$JNB" = '"org-services"' ] && [ "$HB" = 'org-services ' ] || r10="$r10 b-job-writes-another($JNB / $HB)"
has "$TMP/r10b.yaml" Job "$JB" '            - {name: PEER_ROLE, value: "secrets-birth-org-services"}' || r10="$r10 b-peer-role"
has "$TMP/r10b.yaml" Job "$JB" '            - {name: PEER_OIDC_ROLE, value: "openbao-peer-birth-org-services"}' || r10="$r10 b-peer-oidc-role"
has "$TMP/r10b.yaml" PushSecret api-key-e1 '          remoteKey: openova/apps/org-services/api-key/e1' || r10="$r10 b-remote-key"
has "$TMP/r10b.yaml" ExternalSecret api-key '        key: openova/apps/org-services/api-key/e1' || r10="$r10 b-external-key"
[ -s "$TMP/r10b.yaml" ] && ! grep -q acme "$TMP/r10b.yaml" || r10="$r10 b-names-acme"
[ -n "$JB" ] && [ "$JB" != "$JA" ] || r10="$r10 same-job-name"
# The input given as null (a values key that is not set) is the default.
{ cat "$TMP/r10a.v"; printf 'namespace: null\n'; } > "$TMP/r10c.v"
r "$TMP/r10c.v" "$TMP/r10c.yaml" || r10="$r10 c-render($(tr '\n' ' ' < "$TMP/r10c.yaml.err"))"
plan "$TMP/r10c.yaml" > "$TMP/r10c.got"
NC="$(nslines "$TMP/r10c.yaml" || true)"
diff -u "$TMP/r10a.want" "$TMP/r10c.got" && [ "$NC" = '11 "acme";' ] || r10="$r10 c-null-not-default($NC)"
[ -z "$r10" ] && pass "R10 namespace input: absent or null, all 11 objects and every plan path in acme; org-services, all 11 objects, paths, keys and peer roles in org-services, nothing names acme; the Job writes only below its own namespace" || fail "R10:$r10"

# ── R11 ─────────────────────────────────────────────────────────────────
cat > "$TMP/r11.v" <<'EOF'
namespace: postgres
generatedSecrets:
  shared-pg-harbor:
    delivery: synced
    registerId: shared-pg-role-passwords
    epoch: 1
    template:
      type: kubernetes.io/basic-auth
      labels:
        cnpg.io/reload: "true"
      data:
        username: harbor
        password: "{{ .password }}"
EOF
cat > "$TMP/r11.want" <<'EOF'
apiVersion: external-secrets.io/v1
kind: ExternalSecret
metadata:
  name: shared-pg-harbor
  namespace: "postgres"
  labels:
    secrets.openova.io/library: secrets-lib
  annotations:
    secrets.openova.io/register-id: "shared-pg-role-passwords"
spec:
  refreshInterval: 1h
  secretStoreRef:
    kind: SecretStore
    name: openbao
  target:
    name: shared-pg-harbor
    creationPolicy: Owner
    template:
      engineVersion: v2
      type: "kubernetes.io/basic-auth"
      metadata:
        labels:
          "cnpg.io/reload": "true"
      data:
        "password": "{{ .password }}"
        "username": "harbor"
  data:
    - secretKey: password
      remoteRef:
        key: openova/apps/postgres/shared-pg-harbor/e1
        property: password
EOF
r11=""
r "$TMP/r11.v" "$TMP/r11.yaml" || r11="$r11 render($(tr '\n' ' ' < "$TMP/r11.yaml.err"))"
doc "$TMP/r11.yaml" ExternalSecret shared-pg-harbor > "$TMP/r11.got"
diff -u "$TMP/r11.want" "$TMP/r11.got" || r11="$r11 external-secret"
K11="$(kinds "$TMP/r11.yaml" || true)"
[ "$K11" = "ExternalSecret=1 Password=1 PushSecret=1 " ] || r11="$r11 kinds($K11)"
[ -z "$r11" ] && pass "R11 template: the role Secret in postgres, type kubernetes.io/basic-auth, label cnpg.io/reload, keys username and password" || fail "R11:$r11"

# ── R12 ─────────────────────────────────────────────────────────────────
cat > "$TMP/r12.v" <<'EOF'
self: hw-a
peers: [hw-b]
primary: true
generatedSecrets:
  app-owner:
    delivery: synced
    registerId: reg-app
    epoch: 2
    copies:
      - name: app-db
        template:
          type: Opaque
          labels:
            catalyst.openova.io/binding-secret: app
          annotations:
            helm.sh/resource-policy: keep
          data:
            password: "{{ .password }}"
            uri: "postgresql://app:{{ .password }}@pg-rw.acme.svc.cluster.local:5432/app"
      - name: app-db-x-mgmt-x-mgmt-vcluster
        namespace: acme
EOF
cat > "$TMP/r12.want" <<'EOF'
apiVersion: external-secrets.io/v1
kind: ExternalSecret
metadata:
  name: "app-db"
  namespace: "acme"
  labels:
    secrets.openova.io/library: secrets-lib
  annotations:
    secrets.openova.io/register-id: "reg-app"
spec:
  refreshInterval: 1h
  secretStoreRef:
    kind: SecretStore
    name: openbao
  target:
    name: "app-db"
    creationPolicy: Owner
    template:
      engineVersion: v2
      type: "Opaque"
      metadata:
        labels:
          "catalyst.openova.io/binding-secret": "app"
        annotations:
          "helm.sh/resource-policy": "keep"
      data:
        "password": "{{ .password }}"
        "uri": "postgresql://app:{{ .password }}@pg-rw.acme.svc.cluster.local:5432/app"
  data:
    - secretKey: password
      remoteRef:
        key: openova/apps/acme/app-owner/e2
        property: password
apiVersion: external-secrets.io/v1
kind: ExternalSecret
metadata:
  name: "app-db-x-mgmt-x-mgmt-vcluster"
  namespace: "acme"
  labels:
    secrets.openova.io/library: secrets-lib
  annotations:
    secrets.openova.io/register-id: "reg-app"
spec:
  refreshInterval: 1h
  secretStoreRef:
    kind: SecretStore
    name: openbao
  target:
    name: "app-db-x-mgmt-x-mgmt-vcluster"
    creationPolicy: Owner
  data:
    - secretKey: password
      remoteRef:
        key: openova/apps/acme/app-owner/e2
        property: password
EOF
r12=""
r "$TMP/r12.v" "$TMP/r12.yaml" || r12="$r12 render($(tr '\n' ' ' < "$TMP/r12.yaml.err"))"
{ doc "$TMP/r12.yaml" ExternalSecret '"app-db"'; doc "$TMP/r12.yaml" ExternalSecret '"app-db-x-mgmt-x-mgmt-vcluster"'; } > "$TMP/r12.got"
diff -u "$TMP/r12.want" "$TMP/r12.got" || r12="$r12 copies"
K12="$(kinds "$TMP/r12.yaml" || true)"
[ "$K12" = "ExternalSecret=3 Password=1 PushSecret=2 " ] || r12="$r12 kinds($K12)"
has "$TMP/r12.yaml" ExternalSecret app-owner '    name: app-owner' || r12="$r12 own-target"
[ "$(grep -c -x -F '  namespace: "acme"' "$TMP/r12.yaml")" = 6 ] || r12="$r12 namespaces"
sed 's/^self: hw-a/self: hw-b/; s/^peers: \[hw-b\]/peers: [hw-a]/; s/^primary: true/primary: false/' "$TMP/r12.v" > "$TMP/r12b.v"
r "$TMP/r12b.v" "$TMP/r12b.yaml" || r12="$r12 b-render"
K12B="$(kinds "$TMP/r12b.yaml" || true)"
[ "$K12B" = "ExternalSecret=3 " ] || r12="$r12 b-kinds($K12B)"
[ -z "$r12" ] && pass "R12 copies: ExternalSecrets app-db (own template) and app-db-x-mgmt-x-mgmt-vcluster (namespace acme named) beside app-owner, all in acme, one remote key and register id; the other region reads all three" || fail "R12:$r12"

# ── R13 ─────────────────────────────────────────────────────────────────
cat > "$TMP/r13.v" <<'EOF'
self: hw-a
peers: []
primary: true
generatedSecrets:
  powerdns-api-credentials:
    delivery: synced
    registerId: reg-pdns
    epoch: 1
    join: [webserver-password]
    template:
      data:
        api-key: "{{ .password }}"
        webserver-password: '{{ index . "webserver-password" }}'
    copies:
      - name: pdns-zone-bootstrap
  webserver-password:
    delivery: synced
    epoch: 2
    length: 24
EOF
cat > "$TMP/r13.want" <<'EOF'
apiVersion: external-secrets.io/v1
kind: ExternalSecret
metadata:
  name: powerdns-api-credentials
  namespace: "acme"
  labels:
    secrets.openova.io/library: secrets-lib
  annotations:
    secrets.openova.io/register-id: "reg-pdns"
spec:
  refreshInterval: 1h
  secretStoreRef:
    kind: SecretStore
    name: openbao
  target:
    name: powerdns-api-credentials
    creationPolicy: Owner
    template:
      engineVersion: v2
      data:
        "api-key": "{{ .password }}"
        "webserver-password": "{{ index . \"webserver-password\" }}"
  data:
    - secretKey: password
      remoteRef:
        key: openova/apps/acme/powerdns-api-credentials/e1
        property: password
    - secretKey: webserver-password
      remoteRef:
        key: openova/apps/acme/webserver-password/e2
        property: password
EOF
r13=""
r "$TMP/r13.v" "$TMP/r13.yaml" || r13="$r13 render($(tr '\n' ' ' < "$TMP/r13.yaml.err"))"
doc "$TMP/r13.yaml" ExternalSecret powerdns-api-credentials > "$TMP/r13.got"
diff -u "$TMP/r13.want" "$TMP/r13.got" || r13="$r13 joined-secret"
K13="$(kinds "$TMP/r13.yaml" || true)"
[ "$K13" = "ExternalSecret=2 Password=2 PushSecret=2 " ] || r13="$r13 kinds($K13)"
has "$TMP/r13.yaml" PushSecret webserver-password-e2 '          remoteKey: openova/apps/acme/webserver-password/e2' || r13="$r13 joined-born"
has "$TMP/r13.yaml" Password webserver-password-e2 '  length: 24' || r13="$r13 joined-length"
[ -z "$(doc "$TMP/r13.yaml" ExternalSecret webserver-password)" ] || r13="$r13 joined-has-own-secret"
doc "$TMP/r13.yaml" ExternalSecret '"pdns-zone-bootstrap"' > "$TMP/r13.copy"
[ "$(grep -c -x -E '    - secretKey: (password|webserver-password)' "$TMP/r13.copy")" = 2 ] || r13="$r13 copy-carries-both"
[ -z "$r13" ] && pass "R13 join: Secret powerdns-api-credentials carries both values under api-key and webserver-password; webserver-password is born but has no Secret; the copy carries both" || fail "R13:$r13"

# ── R14 ─────────────────────────────────────────────────────────────────
cat > "$TMP/r14.v" <<'EOF'
self: hw-a
peers: [hw-b]
primary: true
generatedSecrets:
  master-key:
    delivery: mounted
    epoch: 1
    serviceAccount: chargeback
    sharedAcrossRegions: false
    key: key
    length: 43
    seedFrom: {name: chargeback-master-key, key: master-key}
  again:
    delivery: mounted
    epoch: 1
    scope: shared
    sharedAcrossRegions: false
    seedFrom: {name: chargeback-master-key, key: other}
  signing:
    delivery: mounted
    epoch: 2
    scope: shared
    seedFrom: {name: old.signing, key: tls.key}
  fresh:
    delivery: mounted
    epoch: 1
    scope: shared
    sharedAcrossRegions: false
EOF
cat > "$TMP/r14.want" <<'EOF'
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: fx-secrets-birth-seed
  namespace: "acme"
  labels:
    app.kubernetes.io/name: secrets-birth
    app.kubernetes.io/instance: "fx"
    secrets.openova.io/library: secrets-lib
rules:
  - apiGroups: [""]
    resources: [secrets]
    resourceNames: ["chargeback-master-key","old.signing"]
    verbs: [get]
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: fx-secrets-birth-seed
  namespace: "acme"
  labels:
    app.kubernetes.io/name: secrets-birth
    app.kubernetes.io/instance: "fx"
    secrets.openova.io/library: secrets-lib
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: fx-secrets-birth-seed
subjects:
  - kind: ServiceAccount
    name: fx-secrets-birth
    namespace: "acme"
EOF
r14=""
r "$TMP/r14.v" "$TMP/r14.yaml" || r14="$r14 render($(tr '\n' ' ' < "$TMP/r14.yaml.err"))"
J14="$(jobname "$TMP/r14.yaml")"
[ "$(plan "$TMP/r14.yaml")" = "$(printf '%s\n' 'acme/shared/again/e1 32 0 seed:chargeback-master-key/other self' 'acme/shared/fresh/e1 32 0 - self' \
  'acme/sa/chargeback/master-key/e1 43 0 seed:chargeback-master-key/master-key self key' 'acme/shared/signing/e2 32 0 seed:old.signing/tls.key all')" ] \
  || r14="$r14 plan($(plan "$TMP/r14.yaml" | tr '\n' ';'))"
{ doc "$TMP/r14.yaml" Role fx-secrets-birth-seed; doc "$TMP/r14.yaml" RoleBinding fx-secrets-birth-seed; } > "$TMP/r14.got"
diff -u "$TMP/r14.want" "$TMP/r14.got" || r14="$r14 role"
[ "$(kinds "$TMP/r14.yaml")" = "ConfigMap=2 Job=1 Role=1 RoleBinding=1 ServiceAccount=1 " ] || r14="$r14 kinds($(kinds "$TMP/r14.yaml"))"
doc "$TMP/r14.yaml" Job "$J14" > "$TMP/r14.job"
for l in '            - {name: KUBE_API, value: "https://kubernetes.default.svc"}' '            - {name: KUBE_NAMESPACE, value: "acme"}' \
         '            - {name: KUBE_DIR, value: /var/run/secrets/openova-birth-kube}' \
         '            - {name: kube, mountPath: /var/run/secrets/openova-birth-kube, readOnly: true}' \
         '                  name: kube-root-ca.crt' '                    - {key: ca.crt, path: ca.crt}' '                  path: token'; do
  grep -qxF -- "$l" "$TMP/r14.job" || r14="$r14 job-line[$l]"
done
# The API token has the API's audience: the one audience line is OpenBao's.
[ "$(grep -c 'audience:' "$TMP/r14.job")" = 1 ] || r14="$r14 audiences"
has "$TMP/r14.yaml" ConfigMap "$J14" '    seed_read() {' || r14="$r14 script"
# A plan without a seed renders none of it (R2): no Role, no API token, no seed functions.
grep -qE 'seed_read|KUBE_|secrets-birth-seed|kube-root-ca' "$TMP/r2.yaml" && r14="$r14 seedless-plan-has-seed-parts"
# The other region: its plan holds no shared value, so its Role names only its own seed.
sed 's/^self: hw-a/self: hw-b/; s/^peers: \[hw-b\]/peers: [hw-a]/; s/^primary: true/primary: false/' "$TMP/r14.v" > "$TMP/r14b.v"
r "$TMP/r14b.v" "$TMP/r14b.yaml" || r14="$r14 b-render"
has "$TMP/r14b.yaml" Role fx-secrets-birth-seed '    resourceNames: ["chargeback-master-key"]' || r14="$r14 b-role"
[ -z "$r14" ] && pass "R14 seedFrom (SEC-226): plan sources seed:<Secret>/<key>; Role fx-secrets-birth-seed (get on chargeback-master-key and old.signing only) bound to ServiceAccount fx-secrets-birth (release fx); the Job's API token and CA; the other region's Role names only its own seed; no seed, none of it" || fail "R14:$r14"

# ── R15 ─────────────────────────────────────────────────────────────────
cat > "$TMP/r15.v" <<'EOF'
self: hw-a
peers: [hw-b]
primary: true
namespace: backup-fx
generatedSecrets:
  object-store-credentials:
    delivery: synced
    source: external
    registerId: object-store-credentials
    writer: "the hand-over Job (SEC-229), as sovereign-ops"
    epoch: 1
    join: [s3-secret-key]
    template:
      data:
        cloud: 'aws_access_key_id={{ .password }} aws_secret_access_key={{ index . "s3-secret-key" }}'
    copies:
      - name: object-store-copy
  s3-secret-key:
    delivery: synced
    source: external
    epoch: 2
  api-key:
    delivery: synced
    registerId: reg-api-key
    epoch: 3
EOF
cat > "$TMP/r15.want" <<'EOF'
apiVersion: external-secrets.io/v1
kind: ExternalSecret
metadata:
  name: object-store-credentials
  namespace: "backup-fx"
  labels:
    secrets.openova.io/library: secrets-lib
  annotations:
    secrets.openova.io/register-id: "object-store-credentials"
    secrets.openova.io/writer: "the hand-over Job (SEC-229), as sovereign-ops"
spec:
  refreshInterval: 1h
  secretStoreRef:
    kind: SecretStore
    name: openbao
  target:
    name: object-store-credentials
    creationPolicy: Owner
    template:
      engineVersion: v2
      data:
        "cloud": "aws_access_key_id={{ .password }} aws_secret_access_key={{ index . \"s3-secret-key\" }}"
  data:
    - secretKey: password
      remoteRef:
        key: openova/apps/backup-fx/object-store-credentials/e1
        property: password
    - secretKey: s3-secret-key
      remoteRef:
        key: openova/apps/backup-fx/s3-secret-key/e2
        property: password
apiVersion: external-secrets.io/v1
kind: ExternalSecret
metadata:
  name: "object-store-copy"
  namespace: "backup-fx"
  labels:
    secrets.openova.io/library: secrets-lib
  annotations:
    secrets.openova.io/register-id: "object-store-credentials"
    secrets.openova.io/writer: "the hand-over Job (SEC-229), as sovereign-ops"
spec:
  refreshInterval: 1h
  secretStoreRef:
    kind: SecretStore
    name: openbao
  target:
    name: "object-store-copy"
    creationPolicy: Owner
  data:
    - secretKey: password
      remoteRef:
        key: openova/apps/backup-fx/object-store-credentials/e1
        property: password
    - secretKey: s3-secret-key
      remoteRef:
        key: openova/apps/backup-fx/s3-secret-key/e2
        property: password
EOF
r15=""
r "$TMP/r15.v" "$TMP/r15.yaml" || r15="$r15 render($(tr '\n' ' ' < "$TMP/r15.yaml.err"))"
{ doc "$TMP/r15.yaml" ExternalSecret object-store-credentials; doc "$TMP/r15.yaml" ExternalSecret '"object-store-copy"'; } > "$TMP/r15.got"
diff -u "$TMP/r15.want" "$TMP/r15.got" || r15="$r15 external-secrets"
# Exactly the two ExternalSecrets of the external values beside the generated
# value's four objects: no Password, PushSecret or birth Job for them.
K15="$(kinds "$TMP/r15.yaml" || true)"
[ "$K15" = "ExternalSecret=3 Password=1 PushSecret=2 " ] || r15="$r15 kinds($K15)"
[ "$(grep -c -E '^  name: (object-store-credentials|s3-secret-key)-e[0-9]+$' "$TMP/r15.yaml")" = 0 ] || r15="$r15 external-value-born"
# The generated value beside them renders as it does alone (R5, in backup-fx).
printf 'self: hw-a\npeers: [hw-b]\nprimary: true\nnamespace: backup-fx\n' > "$TMP/r15a.v"
awk '/^  api-key:/ { on = 1 } /^generatedSecrets:/ || on' "$TMP/r15.v" >> "$TMP/r15a.v"
r "$TMP/r15a.v" "$TMP/r15a.yaml" || r15="$r15 alone-render"
for k in "Password api-key-e3" "PushSecret api-key-e3" "PushSecret api-key-e3-peers" "ExternalSecret api-key"; do
  # shellcheck disable=SC2086
  [ "$(doc "$TMP/r15.yaml" $k)" = "$(doc "$TMP/r15a.yaml" $k)" ] && [ -n "$(doc "$TMP/r15a.yaml" $k)" ] || r15="$r15 generated-differs[$k]"
done
# The other region renders the same two ExternalSecrets, and nothing more for them.
sed 's/^self: hw-a/self: hw-b/; s/^peers: \[hw-b\]/peers: [hw-a]/; s/^primary: true/primary: false/' "$TMP/r15.v" > "$TMP/r15b.v"
r "$TMP/r15b.v" "$TMP/r15b.yaml" || r15="$r15 b-render"
K15B="$(kinds "$TMP/r15b.yaml" || true)"
[ "$K15B" = "ExternalSecret=3 " ] || r15="$r15 b-kinds($K15B)"
{ doc "$TMP/r15b.yaml" ExternalSecret object-store-credentials; doc "$TMP/r15b.yaml" ExternalSecret '"object-store-copy"'; } > "$TMP/r15b.got"
diff -u "$TMP/r15.want" "$TMP/r15b.got" || r15="$r15 b-external-secrets"
[ -z "$r15" ] && pass "R15 source external: ExternalSecrets object-store-credentials and its copy read e1 and the joined s3-secret-key e2, annotated with the writer; no Password, PushSecret or Job in either region; the generated api-key renders as alone" || fail "R15:$r15"

# ── R16 ─────────────────────────────────────────────────────────────────
awk '{ print } /^    delivery: synced$/ { print "    source: generated" }' "$TMP/r5.v" > "$TMP/r16.v"
r16=""
r "$TMP/r16.v" "$TMP/r16.yaml" || r16="$r16 render($(tr '\n' ' ' < "$TMP/r16.yaml.err"))"
grep -qxF '    source: generated' "$TMP/r16.v" || r16="$r16 no-source-in-input"
[ -s "$TMP/r16.yaml" ] && cmp -s "$TMP/r5.yaml" "$TMP/r16.yaml" || r16="$r16 differs"
[ -z "$r16" ] && pass "R16 source generated renders R5's value byte for byte" || fail "R16:$r16"

# ── R17 ─────────────────────────────────────────────────────────────────
# seedFrom on a synced value (SEC-254), the primary of two regions: a shared
# value with a mounted copy, an unshared value that joins a shared one, a
# generated value and a seeded mounted value beside them.
cat > "$TMP/r17.v" <<'EOF'
self: hw-a
peers: [hw-b]
primary: true
generatedSecrets:
  db-owner:
    delivery: synced
    registerId: r-db
    epoch: 1
    length: 24
    seedFrom: {name: app-db, key: password}
    mountedCopies: [{serviceAccount: wordpress}]
  api-key:
    delivery: synced
    registerId: r-api
    epoch: 2
    sharedAcrossRegions: false
    seedFrom: {name: pdns-old, key: api-key}
    join: [web-pw]
  web-pw:
    delivery: synced
    epoch: 1
    seedFrom: {name: pdns-old, key: webserver-password}
  fresh:
    delivery: synced
    registerId: r-fresh
    epoch: 1
  master:
    delivery: mounted
    epoch: 1
    serviceAccount: app
    sharedAcrossRegions: false
    seedFrom: {name: old-master, key: master-key}
EOF
seedname() { { grep -E '^  name: [a-z0-9-]+-secrets-seed-[0-9a-f]{10}$' "$1" || true; } | sed -n 1p | awk '{print $2}'; }
# planof <file> <ConfigMap>: the plan lines of that ConfigMap alone.
planof() { doc "$1" ConfigMap "$2" > "$TMP/planof.doc"; plan "$TMP/planof.doc"; }
# scriptof <file> <ConfigMap>: its birth.sh.
scriptof() { doc "$1" ConfigMap "$2" | awk '/^  birth\.sh: \|/ { on = 1; next } on && /^  [a-z]/ { on = 0 } on'; }
r17=""
# A refused render (the library before SEC-254) is one FAIL, never an abort.
if ! r "$TMP/r17.v" "$TMP/r17.yaml"; then r17=" render($(tr '\n' ' ' < "$TMP/r17.yaml.err"))"
else
  S17="$(seedname "$TMP/r17.yaml")"; J17="$(jobname "$TMP/r17.yaml" || true)"
  [ -n "$S17" ] && [ -n "$J17" ] || r17="$r17 jobs(seed=$S17 birth=$J17)"
  [ "$(kinds "$TMP/r17.yaml")" = "ConfigMap=3 ExternalSecret=3 Job=2 Password=1 PushSecret=2 Role=1 RoleBinding=1 ServiceAccount=1 " ] || r17="$r17 kinds($(kinds "$TMP/r17.yaml"))"
  has "$TMP/r17.yaml" Password fresh-e1 '  name: fresh-e1' && has "$TMP/r17.yaml" PushSecret fresh-e1 '  name: fresh-e1' || r17="$r17 generated-push"
  [ "$(planof "$TMP/r17.yaml" "$S17")" = "$(printf '%s\n' 'openova/apps/acme/api-key/e2 32 0 seed:pdns-old/api-key self' \
    'openova/apps/acme/db-owner/e1 24 0 seed:app-db/password all' 'openova/apps/acme/web-pw/e1 32 0 seed:pdns-old/webserver-password all')" ] \
    || r17="$r17 seed-plan($(planof "$TMP/r17.yaml" "$S17" | tr '\n' ';'))"
  [ "$(planof "$TMP/r17.yaml" "$J17")" = "$(printf '%s\n' 'acme/sa/wordpress/db-owner/e1 0 0 /etc/secrets-birth/copy-0/password self' \
    'acme/sa/app/master/e1 32 0 seed:old-master/master-key self')" ] || r17="$r17 birth-plan($(planof "$TMP/r17.yaml" "$J17" | tr '\n' ';'))"
  doc "$TMP/r17.yaml" Job "$S17" > "$TMP/r17.seed"
  for l in '            - {name: MOUNT, value: secret}' '            - {name: BAO_ROLE, value: secrets-birth}' \
           '            - {name: PEERS, value: "hw-b=https://openbao-hw-b.openbao.svc.cluster.local:8202"}' \
           '            - {name: KUBE_API, value: "https://kubernetes.default.svc"}' '            - {name: KUBE_NAMESPACE, value: "acme"}' \
           '            - {name: kube, mountPath: /var/run/secrets/openova-birth-kube, readOnly: true}' '      serviceAccountName: fx-secrets-birth' \
           '        app.kubernetes.io/name: secrets-birth' "            name: $S17"; do
    grep -qxF -- "$l" "$TMP/r17.seed" || r17="$r17 seed-job-line[$l]"
  done
  # The seed Job mounts no Secret: it starts before any Secret of its values exists.
  grep -q 'secretName:' "$TMP/r17.seed" && r17="$r17 seed-job-mounts-a-secret"
  doc "$TMP/r17.yaml" Job "$J17" > "$TMP/r17.birth"
  for l in '            - {name: MOUNT, value: mounted}' '            secretName: db-owner' '            - {name: KUBE_API, value: "https://kubernetes.default.svc"}'; do
    grep -qxF -- "$l" "$TMP/r17.birth" || r17="$r17 birth-job-line[$l]"
  done
  has "$TMP/r17.yaml" ConfigMap "$S17" '  # <path under secret/> <length> <symbols> <source: - = new random value | empty = placeholder | seed:<Secret>/<key> = that key of that Secret, a new random value only when the Secret does not exist | file> <reach: all | self> [<key>, default password]' \
    || r17="$r17 seed-plan-comment"
  has "$TMP/r17.yaml" Role fx-secrets-birth-seed '    resourceNames: ["app-db","old-master","pdns-old"]' || r17="$r17 role"
  # The seed Job runs the birth script of a plan with a seed (R14), the same text.
  scriptof "$TMP/r17.yaml" "$S17" > "$TMP/r17.sh"; scriptof "$TMP/r14.yaml" "$J14" > "$TMP/r14.sh"
  [ -s "$TMP/r17.sh" ] && grep -q 'seed_read() {' "$TMP/r17.sh" && cmp -s "$TMP/r17.sh" "$TMP/r14.sh" || r17="$r17 script"
  # In one region the ExternalSecrets are those of the same values without
  # seedFrom (with peers a generated shared value also carries its epoch, R5).
  sed 's/^peers: .*/peers: []/' "$TMP/r17.v" > "$TMP/r17s.v"
  r "$TMP/r17s.v" "$TMP/r17s.yaml" || r17="$r17 one-region-render"
  grep -v 'seedFrom:' "$TMP/r17s.v" > "$TMP/r17g.v"
  r "$TMP/r17g.v" "$TMP/r17g.yaml" || r17="$r17 unseeded-render"
  for n in db-owner api-key fresh; do
    doc "$TMP/r17s.yaml" ExternalSecret "$n" > "$TMP/r17.es"; doc "$TMP/r17g.yaml" ExternalSecret "$n" > "$TMP/r17g.es"
    [ -s "$TMP/r17.es" ] && cmp -s "$TMP/r17.es" "$TMP/r17g.es" || r17="$r17 external-secret-$n"
  done
  has "$TMP/r17g.yaml" PushSecret db-owner-e1 '  name: db-owner-e1' || r17="$r17 unseeded-has-no-push"
  # The other region: the shared values are the primary's to write; it seeds
  # only its own value, for itself.
  sed 's/^self: hw-a/self: hw-b/; s/^peers: \[hw-b\]/peers: [hw-a]/; s/^primary: true/primary: false/' "$TMP/r17.v" > "$TMP/r17b.v"
  r "$TMP/r17b.v" "$TMP/r17b.yaml" || r17="$r17 b-render"
  S17B="$(seedname "$TMP/r17b.yaml")"
  [ "$(kinds "$TMP/r17b.yaml")" = "ConfigMap=3 ExternalSecret=3 Job=2 Role=1 RoleBinding=1 ServiceAccount=1 " ] || r17="$r17 b-kinds($(kinds "$TMP/r17b.yaml"))"
  [ "$(planof "$TMP/r17b.yaml" "$S17B")" = 'openova/apps/acme/api-key/e2 32 0 seed:pdns-old/api-key self' ] || r17="$r17 b-seed-plan($(planof "$TMP/r17b.yaml" "$S17B" | tr '\n' ';'))"
  has "$TMP/r17b.yaml" Job "$S17B" '            - {name: PEERS, value: ""}' || r17="$r17 b-peers"
  has "$TMP/r17b.yaml" Role fx-secrets-birth-seed '    resourceNames: ["old-master","pdns-old"]' || r17="$r17 b-role"
  # Alone: a single seeded synced value renders the seed Job and no birth Job.
  printf 'generatedSecrets: {x: {delivery: synced, registerId: r, epoch: 1, seedFrom: {name: s, key: k}}}\n' > "$TMP/r17s.v"
  r "$TMP/r17s.v" "$TMP/r17s.yaml" || r17="$r17 s-render"
  [ "$(kinds "$TMP/r17s.yaml")" = "ConfigMap=2 ExternalSecret=1 Job=1 Role=1 RoleBinding=1 ServiceAccount=1 " ] && [ -z "$(jobname "$TMP/r17s.yaml")" ] \
    && [ "$(planof "$TMP/r17s.yaml" "$(seedname "$TMP/r17s.yaml")")" = 'openova/apps/acme/x/e1 32 0 seed:s/k self' ] || r17="$r17 alone($(kinds "$TMP/r17s.yaml"))"
fi
[ -z "$r17" ] && pass "R17 seedFrom on a synced value (SEC-254): no Password or PushSecret for it; Job <release>-secrets-seed-<hash> (mount secret, the API token, no Secret volume, the birth script of R14) writes openova/apps/acme/<name>/e<epoch> from seed:<Secret>/<key>, a shared value also to the peer; the birth Job keeps the mounted seed and the mounted copy; Role fx-secrets-birth-seed names every seed; the ExternalSecrets are those of the unseeded values; the other region seeds only its own value; alone, only the seed Job" || fail "R17:$r17"

# ── R18 ─────────────────────────────────────────────────────────────────
# readers (SEC-225), the primary of two regions: a shared seeded value read in
# two other namespaces, an unshared one read in a third, and a seeded value
# without readers beside them.
cat > "$TMP/r18.v" <<'EOF'
self: hw-a
peers: [hw-b]
primary: true
generatedSecrets:
  api-key:
    delivery: synced
    registerId: r-api
    epoch: 2
    seedFrom: {name: powerdns-api-credentials, key: api-key}
    readers:
      - {namespace: external-dns, name: powerdns-api-credentials, keys: [api-key], chart: bp-external-dns}
      - {namespace: powerdns-admin, name: pdns-api-credentials, keys: [api-key], chart: bp-powerdns-admin}
  local:
    delivery: synced
    registerId: r-local
    epoch: 1
    sharedAcrossRegions: false
    seedFrom: {name: old-local, key: token}
    readers:
      - {namespace: catalyst, name: acme-local, keys: [token, url], chart: bp-catalyst-platform}
  plain:
    delivery: synced
    registerId: r-plain
    epoch: 1
    seedFrom: {name: old-plain, key: password}
EOF
r18=""
if ! r "$TMP/r18.v" "$TMP/r18.yaml"; then r18=" render($(tr '\n' ' ' < "$TMP/r18.yaml.err"))"
else
  S18="$(seedname "$TMP/r18.yaml")"
  [ "$(planof "$TMP/r18.yaml" "$S18")" = "$(printf '%s\n' \
    'openova/apps/acme/api-key/e2 32 0 seed:powerdns-api-credentials/api-key all' \
    'openova/apps/external-dns/powerdns-api-credentials/e2 0 0 reader:bp-external-dns:api-key all' \
    'openova/apps/powerdns-admin/pdns-api-credentials/e2 0 0 reader:bp-powerdns-admin:api-key all' \
    'openova/apps/acme/local/e1 32 0 seed:old-local/token self' \
    'openova/apps/catalyst/acme-local/e1 0 0 reader:bp-catalyst-platform:token,url self' \
    'openova/apps/acme/plain/e1 32 0 seed:old-plain/password all')" ] || r18="$r18 seed-plan($(planof "$TMP/r18.yaml" "$S18" | tr '\n' ';'))"
  doc "$TMP/r18.yaml" Job "$S18" > "$TMP/r18.seed"
  for l in '            - {name: BAO_ROLE, value: "secrets-birth-readers-acme"}' '            - {name: PEER_ROLE, value: "secrets-birth-acme"}' \
           '            - {name: MOUNT, value: secret}' '            - {name: PEERS, value: "hw-b=https://openbao-hw-b.openbao.svc.cluster.local:8202"}'; do
    grep -qxF -- "$l" "$TMP/r18.seed" || r18="$r18 seed-job-line[$l]"
  done
  has "$TMP/r18.yaml" ConfigMap "$S18" '  # <path under secret/> <length> <symbols> <source: - = new random value | empty = placeholder | seed:<Secret>/<key> = that key of that Secret, a new random value only when the Secret does not exist | reader:<chart>:<keys> = the value of the line before, for a reader in another namespace | file> <reach: all | self> [<key>, default password]' \
    || r18="$r18 plan-comment"
  scriptof "$TMP/r18.yaml" "$S18" > "$TMP/r18.sh"
  for l in '    probe() {' '        reader:*)' '              r="$(put "$id" "$path" password "$v")"'; do grep -qxF -- "$l" "$TMP/r18.sh" || r18="$r18 script-line[$l]"; done
  has "$TMP/r18.yaml" Role fx-secrets-birth-seed '    resourceNames: ["old-local","old-plain","powerdns-api-credentials"]' || r18="$r18 role"
  # Nothing renders in a reader's namespace: the reader's chart reads its own prefix.
  grep -qE '^  namespace: "?(external-dns|powerdns-admin|catalyst)"?$' "$TMP/r18.yaml" && r18="$r18 object-in-a-reader-namespace"
  # The same values without readers: the objects of every value but the seed
  # Job and its plan are the same, byte for byte; that Job logs in as
  # secrets-birth and runs R17's script.
  grep -v -e '^    readers:' -e '^      - {namespace: ' "$TMP/r18.v" > "$TMP/r18n.v"
  r "$TMP/r18n.v" "$TMP/r18n.yaml" || r18="$r18 readerless-render"
  S18N="$(seedname "$TMP/r18n.yaml")"
  for k in "ExternalSecret api-key" "ExternalSecret local" "ExternalSecret plain" "Role fx-secrets-birth-seed" "RoleBinding fx-secrets-birth-seed" "ServiceAccount fx-secrets-birth"; do
    doc "$TMP/r18.yaml" $k > "$TMP/r18.o"; doc "$TMP/r18n.yaml" $k > "$TMP/r18n.o"
    [ -s "$TMP/r18.o" ] && cmp -s "$TMP/r18.o" "$TMP/r18n.o" || r18="$r18 same[$k]"
  done
  [ "$(kinds "$TMP/r18.yaml")" = "$(kinds "$TMP/r18n.yaml")" ] && [ "$(kinds "$TMP/r18.yaml")" = "ConfigMap=2 ExternalSecret=3 Job=1 Role=1 RoleBinding=1 ServiceAccount=1 " ] || r18="$r18 kinds($(kinds "$TMP/r18.yaml"))"
  has "$TMP/r18n.yaml" Job "$S18N" '            - {name: BAO_ROLE, value: secrets-birth}' || r18="$r18 readerless-role"
  scriptof "$TMP/r18n.yaml" "$S18N" > "$TMP/r18n.sh"
  [ -s "$TMP/r18n.sh" ] && cmp -s "$TMP/r18n.sh" "$TMP/r17.sh" || r18="$r18 readerless-script"
  # The other region: the shared value and its readers are the primary's to write.
  sed 's/^self: hw-a/self: hw-b/; s/^peers: \[hw-b\]/peers: [hw-a]/; s/^primary: true/primary: false/' "$TMP/r18.v" > "$TMP/r18b.v"
  r "$TMP/r18b.v" "$TMP/r18b.yaml" || r18="$r18 b-render"
  S18B="$(seedname "$TMP/r18b.yaml")"
  [ "$(planof "$TMP/r18b.yaml" "$S18B")" = "$(printf '%s\n' 'openova/apps/acme/local/e1 32 0 seed:old-local/token self' \
    'openova/apps/catalyst/acme-local/e1 0 0 reader:bp-catalyst-platform:token,url self')" ] || r18="$r18 b-plan($(planof "$TMP/r18b.yaml" "$S18B" | tr '\n' ';'))"
  has "$TMP/r18b.yaml" Job "$S18B" '            - {name: BAO_ROLE, value: "secrets-birth-readers-acme"}' || r18="$r18 b-role"
  # There, with readers on the shared value only, no reader line and no reader role.
  awk '/^  local:/ { l = 1 } /^  plain:/ { l = 0 } !(l && (/^    readers:/ || /^      - \{namespace: /))' "$TMP/r18b.v" > "$TMP/r18c.v"
  r "$TMP/r18c.v" "$TMP/r18c.yaml" || r18="$r18 c-render"
  S18C="$(seedname "$TMP/r18c.yaml")"
  [ "$(planof "$TMP/r18c.yaml" "$S18C")" = 'openova/apps/acme/local/e1 32 0 seed:old-local/token self' ] \
    && has "$TMP/r18c.yaml" Job "$S18C" '            - {name: BAO_ROLE, value: secrets-birth}' || r18="$r18 c-no-reader($(planof "$TMP/r18c.yaml" "$S18C" | tr '\n' ';'))"
fi
[ -z "$r18" ] && pass "R18 readers (SEC-225): the seed plan writes each value through to openova/apps/<reader ns>/<name>/e<epoch> (source reader:<chart>:<keys>, the value's reach) right after its line; the seed Job logs in as secrets-birth-readers-acme and runs the probe; nothing renders in a reader's namespace; without readers every other object is the same and the seed Job is R17's; the other region writes only its own value's reader" || fail "R18:$r18"

# ── R20 ─────────────────────────────────────────────────────────────────
# perRelease (SEC-264): releases blog-a and blog-b of one chart in acme.
cat > "$TMP/r20.v" <<'EOF'
self: hw-a
peers: [hw-b]
primary: true
generatedSecrets:
  db-password: {delivery: mounted, epoch: 1, serviceAccount: wordpress, perRelease: true}
  db-owner: {delivery: synced, registerId: r-db, epoch: 2, perRelease: true, join: [salt], copies: [{name: db-uri}], mountedCopies: [{serviceAccount: wordpress}]}
  salt: {delivery: synced, epoch: 1, sharedAcrossRegions: false, perRelease: true}
  seeded: {delivery: synced, registerId: r-s, epoch: 1, perRelease: true, seedFrom: {name: old, key: k}}
  site-key: {delivery: mounted, epoch: 1, scope: shared}
EOF
REL=blog-a r "$TMP/r20.v" "$TMP/r20a.yaml"
REL=blog-b r "$TMP/r20.v" "$TMP/r20b.yaml"
# names <file>: "<kind> <name>" of each document, the hash of a plan as H.
names() { awk '/^---/ { m = 0; k = "" } /^kind: / { k = $2 } /^metadata:/ { m = 1 } m && /^  name: / { print k " " $2; m = 0 }' "$1" | sed -E 's/-[0-9a-f]{10}$/-H/' | LC_ALL=C sort; }
r20=""
for rel in blog-a blog-b; do
  f="$TMP/r20${rel#blog-}.yaml"
  want="$(printf '%s\n' "ConfigMap $rel-secrets-birth-openbao-ca" "ConfigMap $rel-secrets-birth-H" "ConfigMap $rel-secrets-seed-H" "ExternalSecret \"$rel-db-uri\"" "ExternalSecret $rel-db-owner" "ExternalSecret $rel-seeded" \
    "Job $rel-secrets-birth-H" "Job $rel-secrets-seed-H" "Password $rel-db-owner-e2" "Password $rel-salt-e1" "PushSecret $rel-db-owner-e2" "PushSecret $rel-db-owner-e2-peers" "PushSecret $rel-salt-e1" \
    "Role $rel-secrets-birth-seed" "RoleBinding $rel-secrets-birth-seed" "ServiceAccount $rel-secrets-birth" | LC_ALL=C sort)"
  [ "$(names "$f")" = "$want" ] || r20="$r20 $rel-names($(names "$f" | tr '\n' ';'))"
  want="$(printf '%s\n' "acme/sa/wordpress/$rel-db-owner/e2 0 0 epoch:/etc/secrets-birth/copy-0/password self" "acme/sa/wordpress/$rel-db-password/e1 32 0 - all" \
    'acme/shared/site-key/e1 32 0 - all' "openova/apps/acme/$rel-seeded/e1 32 0 seed:old/k all")"
  [ "$(plan "$f")" = "$want" ] || r20="$r20 $rel-plan($(plan "$f" | tr '\n' ';'))"
  for c in "PushSecret|$rel-db-owner-e2|      name: $rel-db-owner-e2" "PushSecret|$rel-db-owner-e2|          remoteKey: openova/apps/acme/$rel-db-owner/e2" \
           "PushSecret|$rel-db-owner-e2-peers|      name: $rel-db-owner" "PushSecret|$rel-db-owner-e2-peers|          remoteKey: openova/apps/acme/$rel-db-owner/e2" \
           "PushSecret|$rel-salt-e1|          remoteKey: openova/apps/acme/$rel-salt/e1" "ExternalSecret|$rel-db-owner|    name: $rel-db-owner" \
           "ExternalSecret|$rel-db-owner|        key: openova/apps/acme/$rel-db-owner/e2" "ExternalSecret|$rel-db-owner|    - secretKey: salt" \
           "ExternalSecret|$rel-db-owner|        key: openova/apps/acme/$rel-salt/e1" "ExternalSecret|\"$rel-db-uri\"|    name: \"$rel-db-uri\"" \
           "ExternalSecret|\"$rel-db-uri\"|        key: openova/apps/acme/$rel-salt/e1" "ExternalSecret|$rel-seeded|        key: openova/apps/acme/$rel-seeded/e1" \
           "Job|$(jobname "$f")|            secretName: $rel-db-owner"; do
    IFS='|' read -r k n l <<< "$c"
    has "$f" "$k" "$n" "$l" || r20="$r20 $rel-line[$k $n: $l]"
  done
done
# perRelease false is no perRelease, byte for byte, and names each object without a release.
sed 's/perRelease: true/perRelease: false/' "$TMP/r20.v" > "$TMP/r20f.v"; sed 's/, perRelease: true//' "$TMP/r20.v" > "$TMP/r20n.v"
REL=blog-a r "$TMP/r20f.v" "$TMP/r20f.yaml"; REL=blog-a r "$TMP/r20n.v" "$TMP/r20n.yaml"
diff -q "$TMP/r20f.yaml" "$TMP/r20n.yaml" >/dev/null || r20="$r20 false-differs"
# Without perRelease only the birth objects carry the release: the Jobs, their
# ConfigMaps and the label app.kubernetes.io/instance, ServiceAccount
# blog-a-secrets-birth (the Jobs' account and the binding's subject), Role and
# RoleBinding blog-a-secrets-birth-seed.
names "$TMP/r20n.yaml" | grep -xF 'ExternalSecret db-owner' >/dev/null && [ "$(grep -v -E '^ *(name|serviceAccountName|secretName): blog-a-secrets-(birth(-seed|-openbao-ca)?|(birth|seed)-[0-9a-f]{10})$|^    app.kubernetes.io/instance: "blog-a"$' "$TMP/r20n.yaml" | grep -c blog-a)" = 0 ] \
  && [ "$(grep -c -E '^ *(name|serviceAccountName): blog-a-secrets-birth(-seed)?$' "$TMP/r20n.yaml")" = 7 ] || r20="$r20 unprefixed($(names "$TMP/r20n.yaml" | tr '\n' ';'))"
# The two releases share no kind and name (two releases install into one
# namespace); the names as rendered, each hash in full.
rawnames() { awk '/^---/ { m = 0; k = "" } /^kind: / { k = $2 } /^metadata:/ { m = 1 } m && /^  name: / { print k " " $2; m = 0 }' "$1" | LC_ALL=C sort; }
rawnames "$TMP/r20a.yaml" > "$TMP/r20a.names"; rawnames "$TMP/r20b.yaml" > "$TMP/r20b.names"
[ -s "$TMP/r20a.names" ] && [ -z "$(LC_ALL=C comm -12 "$TMP/r20a.names" "$TMP/r20b.names")" ] || r20="$r20 shared($(LC_ALL=C comm -12 "$TMP/r20a.names" "$TMP/r20b.names" | tr '\n' ';'))"
# The longest per-release names render: 49 + 1 + 13 = 63 characters, the value's
# and the ServiceAccount's <release>-secrets-birth (F84 and F93 are 64).
L52="$(printf '%052d' 0 | tr 0 a)"; L51="${L52%a}"; L50="${L51%a}"; L49="${L50%a}"; L45="${L49%aaaa}"; L44="${L45%a}"
printf 'generatedSecrets: {db-password-x: {delivery: mounted, epoch: 1, scope: shared, perRelease: true}}\n' > "$TMP/r20l.v"
REL="$L49" r "$TMP/r20l.v" "$TMP/r20l.yaml" && [ "$(plan "$TMP/r20l.yaml")" = "acme/shared/$L49-db-password-x/e1 32 0 - self" ] \
  && has "$TMP/r20l.yaml" ServiceAccount "$L49-secrets-birth" "  name: $L49-secrets-birth" || r20="$r20 sixty-three($(cat "$TMP/r20l.yaml.err"))"
# With a seed the Role <release>-secrets-birth-seed is the longest: 44 + 1 + 18 = 63 (F94 is 64).
printf 'generatedSecrets: {x: {delivery: mounted, epoch: 1, scope: shared, seedFrom: {name: a, key: b}}}\n' > "$TMP/r20s.v"
REL="$L44" r "$TMP/r20s.v" "$TMP/r20s.yaml" && has "$TMP/r20s.yaml" RoleBinding "$L44-secrets-birth-seed" "    name: $L44-secrets-birth" || r20="$r20 sixty-three-seed($(cat "$TMP/r20s.yaml.err"))"
[ -z "$r20" ] && pass "R20 perRelease: every object and path of a per-release value carries <release>-<name> for blog-a and for blog-b, a joined value keeps its key, the value that is not per release is in each release's plan; the birth identity is each release's own (ServiceAccount <release>-secrets-birth, Role and RoleBinding <release>-secrets-birth-seed), so the two releases share no kind and name; 63 characters render; perRelease false is no perRelease and names only the birth identity per release" || fail "R20:$r20"

# ── R21 ─────────────────────────────────────────────────────────────────
# pushToPeers (SEC-341), the primary of two regions: a shared seeded value
# with a template and a mounted copy, a shared mounted value, an unshared
# seeded value and a generated value.
cat > "$TMP/r21.v" <<'EOV'
self: hw-a
peers: [hw-b]
primary: true
pushToPeers: true
generatedSecrets:
  admin:
    delivery: synced
    registerId: r-admin
    epoch: 1
    seedFrom: {name: admin, key: admin-password}
    template: {data: {password: "{{ .password }}", admin-password: "{{ .password }}"}}
    mountedCopies: [{serviceAccount: app}]
  client:
    delivery: mounted
    epoch: 1
    serviceAccount: app
  own:
    delivery: synced
    registerId: r-own
    epoch: 2
    sharedAcrossRegions: false
    seedFrom: {name: own-old, key: k}
  fresh:
    delivery: synced
    registerId: r-fresh
    epoch: 1
EOV
cat > "$TMP/r21.want" <<'EOV'
apiVersion: external-secrets.io/v1alpha1
kind: PushSecret
metadata:
  name: admin-e1
  namespace: "acme"
  labels:
    secrets.openova.io/library: secrets-lib
spec:
  refreshInterval: 1h
  updatePolicy: IfNotExists
  deletionPolicy: None
  secretStoreRefs:
    - kind: ClusterSecretStore
      name: vault-hw-b
  selector:
    secret:
      name: admin
  data:
    - match:
        secretKey: password
        remoteRef:
          remoteKey: openova/apps/acme/admin/e1
          property: password
EOV
# nodeadline <file> <Job>: the Job has no activeDeadlineSeconds and says why.
nodeadline() { doc "$1" Job "$2" > "$TMP/nd.doc"; ! grep -q '^  activeDeadlineSeconds:' "$TMP/nd.doc" && grep -qxF '  # No deadline: this Job only copies Secrets into mounted/, and its Pod' "$TMP/nd.doc"; }
# waits <file> <Job>: a Job with a value to write has no activeDeadlineSeconds
# either: it waits for its store to bind its ServiceAccount, and says so.
waits() { doc "$1" Job "$2" > "$TMP/wt.doc"; [ -s "$TMP/wt.doc" ] && ! grep -q '^  activeDeadlineSeconds:' "$TMP/wt.doc" && grep -qxF "  # No deadline: its Pod waits for this region's store to bind its" "$TMP/wt.doc"; }
r21=""
if ! r "$TMP/r21.v" "$TMP/r21.yaml"; then r21=" render($(tr '\n' ' ' < "$TMP/r21.yaml.err"))"
else
  S21="$(seedname "$TMP/r21.yaml")"; J21="$(jobname "$TMP/r21.yaml" || true)"
  [ "$(kinds "$TMP/r21.yaml")" = "ConfigMap=3 ExternalSecret=3 Job=2 Password=1 PushSecret=3 Role=1 RoleBinding=1 ServiceAccount=1 " ] || r21="$r21 kinds($(kinds "$TMP/r21.yaml"))"
  # The shared seeded value goes to the peer from its Secret, never by a Job.
  doc "$TMP/r21.yaml" PushSecret admin-e1 > "$TMP/r21.got"
  diff -u "$TMP/r21.want" "$TMP/r21.got" > "$TMP/r21.diff" || r21="$r21 push($(tr '\n' ' ' < "$TMP/r21.diff"))"
  [ "$(planof "$TMP/r21.yaml" "$S21")" = "$(printf '%s\n' 'openova/apps/acme/admin/e1 32 0 seed:admin/admin-password self' 'openova/apps/acme/own/e2 32 0 seed:own-old/k self')" ] \
    || r21="$r21 seed-plan($(planof "$TMP/r21.yaml" "$S21" | tr '\n' ';'))"
  [ "$(planof "$TMP/r21.yaml" "$J21")" = "$(printf '%s\n' 'acme/sa/app/admin/e1 0 0 /etc/secrets-birth/copy-0/password self' 'acme/sa/app/client/e1 32 0 - self')" ] \
    || r21="$r21 birth-plan($(planof "$TMP/r21.yaml" "$J21" | tr '\n' ';'))"
  for j in "$S21" "$J21"; do
    has "$TMP/r21.yaml" Job "$j" '            - {name: PEERS, value: ""}' || r21="$r21 peers[$j]"
    waits "$TMP/r21.yaml" "$j" || r21="$r21 deadline[$j]"
  done
  # The generated value is pushed by its own two PushSecrets (R5), as without pushToPeers.
  has "$TMP/r21.yaml" PushSecret fresh-e1-peers '      name: vault-hw-b' && has "$TMP/r21.yaml" PushSecret fresh-e1 '      name: openbao' || r21="$r21 generated-push"
  # Without pushToPeers the same values reach the peer through the Jobs (R17), and no PushSecret of admin.
  grep -v '^pushToPeers:' "$TMP/r21.v" > "$TMP/r21o.v"
  r "$TMP/r21o.v" "$TMP/r21o.yaml" || r21="$r21 off-render"
  [ "$(planof "$TMP/r21o.yaml" "$(seedname "$TMP/r21o.yaml")" | sed -n 1p)" = 'openova/apps/acme/admin/e1 32 0 seed:admin/admin-password all' ] \
    && [ -z "$(doc "$TMP/r21o.yaml" PushSecret admin-e1)" ] || r21="$r21 off-differs"
  # false and null are no pushToPeers, byte for byte; so is pushToPeers in one region.
  for v in false null; do
    sed "s/^pushToPeers: true/pushToPeers: $v/" "$TMP/r21.v" > "$TMP/r21$v.v"; r "$TMP/r21$v.v" "$TMP/r21$v.yaml" || r21="$r21 $v-render"
    cmp -s "$TMP/r21$v.yaml" "$TMP/r21o.yaml" || r21="$r21 $v-differs"
  done
  grep -v -E '^(self|peers|primary):' "$TMP/r21.v" > "$TMP/r21s.v"; grep -v '^pushToPeers:' "$TMP/r21s.v" > "$TMP/r21so.v"
  r "$TMP/r21s.v" "$TMP/r21s.yaml" && r "$TMP/r21so.v" "$TMP/r21so.yaml" && cmp -s "$TMP/r21s.yaml" "$TMP/r21so.yaml" || r21="$r21 one-region-differs"
  # The other region: the ExternalSecrets, its own seeded value, and a Job that only copies.
  sed 's/^self: hw-a/self: hw-b/; s/^peers: \[hw-b\]/peers: [hw-a]/; s/^primary: true/primary: false/' "$TMP/r21.v" > "$TMP/r21b.v"
  r "$TMP/r21b.v" "$TMP/r21b.yaml" || r21="$r21 b-render"
  J21B="$(jobname "$TMP/r21b.yaml" || true)"; S21B="$(seedname "$TMP/r21b.yaml")"
  [ "$(kinds "$TMP/r21b.yaml")" = "ConfigMap=3 ExternalSecret=3 Job=2 Role=1 RoleBinding=1 ServiceAccount=1 " ] || r21="$r21 b-kinds($(kinds "$TMP/r21b.yaml"))"
  [ "$(planof "$TMP/r21b.yaml" "$J21B")" = 'acme/sa/app/admin/e1 0 0 /etc/secrets-birth/copy-0/password self' ] || r21="$r21 b-birth-plan($(planof "$TMP/r21b.yaml" "$J21B" | tr '\n' ';'))"
  [ "$(planof "$TMP/r21b.yaml" "$S21B")" = 'openova/apps/acme/own/e2 32 0 seed:own-old/k self' ] || r21="$r21 b-seed-plan"
  nodeadline "$TMP/r21b.yaml" "$J21B" || r21="$r21 b-copy-job-deadline"
  doc "$TMP/r21b.yaml" Job "$J21B" > "$TMP/r21b.job"
  grep -qxF '            secretName: admin' "$TMP/r21b.job" && ! grep -q 'optional:' "$TMP/r21b.job" || r21="$r21 b-copy-volume"
  waits "$TMP/r21b.yaml" "$S21B" || r21="$r21 b-seed-deadline"
  grep -v '^pushToPeers:' "$TMP/r21b.v" > "$TMP/r21bo.v"
  r "$TMP/r21bo.v" "$TMP/r21bo.yaml" && cmp -s "$TMP/r21b.yaml" "$TMP/r21bo.yaml" || r21="$r21 b-differs-from-no-push"
  # No Job has a deadline: one with a value to write waits for its store (R2), one of copies alone also for its Secrets (R6).
  waits "$TMP/r2.yaml" "$J2" || r21="$r21 r2-deadline"
  nodeadline "$TMP/r6.yaml" "$J6" || r21="$r21 r6-deadline"
fi
[ -z "$r21" ] && pass "R21 pushToPeers (SEC-341): in the primary every plan line reaches this region only and no Job names a peer; PushSecret admin-e1 writes key password of Secret admin into vault-hw-b; a generated value keeps its own two PushSecrets; false, null and one region render as without it; the other region renders the ExternalSecrets and a copy Job with no deadline that waits for its Secret, as without it; a Job with a value to write has no deadline and waits for its store to bind its ServiceAccount" || fail "R21:$r21"

# ── R22 ─────────────────────────────────────────────────────────────────
# readers of a shared seeded value of pushToPeers (SEC-224), the primary of
# two regions and the other region. The primary's seed Job writes the value and
# its readers in this region only; the other region writes the readers in its
# own store from the value it received (its Secret, read as a volume), as role
# secrets-birth-readers-<ns>, create-only, and generates nothing for them.
cat > "$TMP/r22.v" <<'EOV'
self: hw-a
peers: [hw-b]
primary: true
pushToPeers: true
openova: {secrets: {birthReaders: [{namespace: acme, readers: [catalyst-system/kc-admin, sso-bridge/kc-admin]}, {namespace: other, readers: [x/y]}]}}
generatedSecrets:
  admin:
    delivery: synced
    registerId: r-admin
    epoch: 1
    seedFrom: {name: admin, key: admin-password}
    template: {data: {password: "{{ .password }}", admin-password: "{{ .password }}"}}
    mountedCopies: [{serviceAccount: app}]
    readers:
      - {namespace: catalyst-system, name: kc-admin, keys: [password], chart: bp-catalyst-platform}
      - {namespace: sso-bridge, name: kc-admin, keys: [admin-password], chart: bp-sso-bridge}
  own:
    delivery: synced
    registerId: r-own
    epoch: 2
    sharedAcrossRegions: false
    seedFrom: {name: own-old, key: k}
EOV
r22=""
if ! r "$TMP/r22.v" "$TMP/r22.yaml"; then r22=" render($(tr '\n' ' ' < "$TMP/r22.yaml.err"))"
else
  S22="$(seedname "$TMP/r22.yaml")"
  [ "$(planof "$TMP/r22.yaml" "$S22")" = "$(printf '%s\n' 'openova/apps/acme/admin/e1 32 0 seed:admin/admin-password self' \
    'openova/apps/catalyst-system/kc-admin/e1 0 0 reader:bp-catalyst-platform:password self' \
    'openova/apps/sso-bridge/kc-admin/e1 0 0 reader:bp-sso-bridge:admin-password self' \
    'openova/apps/acme/own/e2 32 0 seed:own-old/k self')" ] || r22="$r22 primary-plan($(planof "$TMP/r22.yaml" "$S22" | tr '\n' ';'))"
  for l in '            - {name: BAO_ROLE, value: "secrets-birth-readers-acme"}' '            - {name: PEERS, value: ""}' '            - {name: MOUNT, value: secret}'; do
    has "$TMP/r22.yaml" Job "$S22" "$l" || r22="$r22 primary-job-line[$l]"
  done
  has "$TMP/r22.yaml" PushSecret admin-e1 '      name: vault-hw-b' || r22="$r22 primary-push"
  # No value of the primary reaches the peer from the Job, so its script is that
  # of R18's other region: a received line is the other region's alone.
  scriptof "$TMP/r22.yaml" "$S22" > "$TMP/r22.sh"
  scriptof "$TMP/r18b.yaml" "$S18B" > "$TMP/r18b.sh"
  [ -s "$TMP/r22.sh" ] && cmp -s "$TMP/r22.sh" "$TMP/r18b.sh" && ! grep -q 'received' "$TMP/r22.sh" || r22="$r22 primary-script"
  # A reader whose path is absent while its value's is present fails the run there, as before (no received line).
  grep -qxF '              present|absent) [ "$r" = "$lst" ] || die "$at" "$MOUNT/data/$path is $r while $lpath is $lst in $HERE: raise the epoch" ;;' "$TMP/r18.sh" \
    && ! grep -q 'lrecv' "$TMP/r18.sh" || r22="$r22 non-pushed-refusal"
  # The other region.
  sed 's/^self: hw-a/self: hw-b/; s/^peers: \[hw-b\]/peers: [hw-a]/; s/^primary: true/primary: false/' "$TMP/r22.v" > "$TMP/r22b.v"
  if ! r "$TMP/r22b.v" "$TMP/r22b.yaml"; then r22="$r22 b-render($(tr '\n' ' ' < "$TMP/r22b.yaml.err"))"
  else
    S22B="$(seedname "$TMP/r22b.yaml")"
    [ "$(planof "$TMP/r22b.yaml" "$S22B")" = "$(printf '%s\n' 'openova/apps/acme/admin/e1 0 0 received:/etc/secrets-birth/copy-0/password self' \
      'openova/apps/catalyst-system/kc-admin/e1 0 0 reader:bp-catalyst-platform:password self' \
      'openova/apps/sso-bridge/kc-admin/e1 0 0 reader:bp-sso-bridge:admin-password self' \
      'openova/apps/acme/own/e2 32 0 seed:own-old/k self')" ] || r22="$r22 b-plan($(planof "$TMP/r22b.yaml" "$S22B" | tr '\n' ';'))"
    # No generating line for the received value or its readers: length 0, symbols 0, never - or seed:.
    planof "$TMP/r22b.yaml" "$S22B" | awk '$1 ~ /(acme\/admin|kc-admin)\// && ($2 != 0 || $3 != 0 || $4 == "-" || $4 ~ /^seed:/)' > "$TMP/r22b.gen"
    [ -s "$TMP/r22b.gen" ] && r22="$r22 b-generates($(tr '\n' ';' < "$TMP/r22b.gen"))"
    doc "$TMP/r22b.yaml" Job "$S22B" > "$TMP/r22b.job"
    for l in '            - {name: BAO_ROLE, value: "secrets-birth-readers-acme"}' '            - {name: PEERS, value: ""}' '            - {name: MOUNT, value: secret}' \
             '            - {name: copy-0, mountPath: /etc/secrets-birth/copy-0, readOnly: true}' '            secretName: admin' \
             '  # No deadline: its Pod waits for the Secret of each value pushed here (a'; do
      grep -qxF -- "$l" "$TMP/r22b.job" || r22="$r22 b-job-line[$l]"
    done
    grep -q '^  activeDeadlineSeconds:' "$TMP/r22b.job" && r22="$r22 b-deadline"
    grep -q 'optional:' "$TMP/r22b.job" && r22="$r22 b-optional-volume"
    # The script reads the received value from its file and writes each reader where absent (put: check-and-set 0), in this region only.
    scriptof "$TMP/r22b.yaml" "$S22B" > "$TMP/r22b.sh"
    for l in 'received:*)' 'v="$(value 0 0 "${src#received:}")"' 'r="$(put self "$path" password "$v")"' 'from the value received' \
             '[ "$lst" = present ] || die "$HERE" "$MOUNT/data/$path is $lst: the value the primary pushes here has not arrived"' \
             '[ "$r" = "$lst" ] || [ "$lrecv" = 1 ] || die "$at"'; do
      grep -qF -- "$l" "$TMP/r22b.sh" || r22="$r22 b-script-line[$l]"
    done
    # The PushSecret is the primary's: nothing goes to a peer from here; the ExternalSecret of admin is as without readers
    # but for the epoch of the value it holds, beside it (template key epoch) and in annotation force-sync (synced at once).
    [ -z "$(doc "$TMP/r22b.yaml" PushSecret admin-e1)" ] || r22="$r22 b-push"
    grep -v -e '^    readers:' -e '^      - {namespace: ' "$TMP/r22b.v" > "$TMP/r22bn.v"
    r "$TMP/r22bn.v" "$TMP/r22bn.yaml" || r22="$r22 bn-render"
    doc "$TMP/r22b.yaml" ExternalSecret admin > "$TMP/r22b.es"; doc "$TMP/r22bn.yaml" ExternalSecret admin > "$TMP/r22bn.es"
    # diff and grep exit 1 on a difference and on no line: under pipefail the
    # failure is reported as R22's, never as the script's exit.
    es22="$(diff "$TMP/r22bn.es" "$TMP/r22b.es" | grep '^[<>]' | tr '\n' ';' || true)"
    [ -s "$TMP/r22b.es" ] && [ "$es22" = '>     force-sync: "1";>         "epoch": "1";' ] || r22="$r22 b-externalsecret($es22)"
    # Its volume takes every key of Secret admin: the value and its epoch.
    awk '/^        - name: copy-0$/ { on = 1; next } on && /^        - name: / { on = 0 } on' "$TMP/r22b.job" > "$TMP/r22b.vol"
    grep -qxF '            secretName: admin' "$TMP/r22b.vol" && ! grep -q 'items:' "$TMP/r22b.vol" || r22="$r22 b-volume($(tr '\n' ';' < "$TMP/r22b.vol"))"
    # Without readers the other region renders as without pushToPeers (R21), and its seed Job is R17's.
    [ "$(planof "$TMP/r22bn.yaml" "$(seedname "$TMP/r22bn.yaml")")" = 'openova/apps/acme/own/e2 32 0 seed:own-old/k self' ] || r22="$r22 bn-plan"
    # A raised epoch: the received line and the readers follow under the new epoch.
    sed 's/^    epoch: 1$/    epoch: 3/' "$TMP/r22b.v" > "$TMP/r22e.v"
    r "$TMP/r22e.v" "$TMP/r22e.yaml" || r22="$r22 e-render"
    [ "$(planof "$TMP/r22e.yaml" "$(seedname "$TMP/r22e.yaml")" | sed -n '1,3p' | awk '{ print $1 }' | tr '\n' ' ')" = 'openova/apps/acme/admin/e3 openova/apps/catalyst-system/kc-admin/e3 openova/apps/sso-bridge/kc-admin/e3 ' ] || r22="$r22 e-plan"
    # Its mountedCopies copy is taken from that Secret only at its epoch (source epoch:<file>, every key mounted, birth.sh
    # step 0; birth-live.sh L16 runs it); the primary's copy and a copy of a value without readers read the file as before.
    for v in b:epoch: e:epoch: '':'' bn:''; do
      f="$TMP/r22${v%%:*}.yaml"; j="$(jobname "$f")"; s="${v#*:}"; e=1; [ "${v%%:*}" != e ] || e=3
      [ "$(planof "$f" "$j")" = "acme/sa/app/admin/e$e 0 0 ${s}/etc/secrets-birth/copy-0/password self" ] || r22="$r22 ${v%%:*}-copy-plan($(planof "$f" "$j" | tr '\n' ';'))"
      doc "$f" Job "$j" | awk '/^        - name: copy-0$/ { on = 1; next } on && /^        - name: / { on = 0 } on' > "$TMP/r22c.vol"
      scriptof "$f" "$j" > "$TMP/r22c.sh"
      if [ -n "$s" ]; then grep -qF 'received:*|epoch:*) ;;' "$TMP/r22c.sh" && grep -qF 'src="${src#epoch:}"' "$TMP/r22c.sh" && ! grep -q 'items:' "$TMP/r22c.vol" || r22="$r22 ${v%%:*}-copy-wait"
      else ! grep -q 'epoch:' "$TMP/r22c.sh" && grep -qxF '              - {key: password, path: password}' "$TMP/r22c.vol" || r22="$r22 ${v%%:*}-copy-file($(tr '\n' ';' < "$TMP/r22c.vol"))"; fi
    done
  fi
fi
[ -z "$r22" ] && pass "R22 readers of a pushed value (SEC-224): the primary's seed Job writes the value and its readers in this region only and runs R18's script; the other region's seed Job reads the value it received from Secret admin (a volume that is not optional, no deadline), logs in as secrets-birth-readers-acme and writes each reader in its own store where absent, from that value, never generated; a raised epoch moves them all; its birth Job copies that value only at its epoch (source epoch:), the primary's from the file" || fail "R22:$r22"

# ── R19 ─────────────────────────────────────────────────────────────────
# secret-not-in-env (SEC-256) refuses a container variable whose name matches
# its pattern, in any case, and whose value is not empty. The pattern is read
# from the policy; the Jobs are every birth and seed Job rendered above.
POL="$LIB/../../kyverno-policies/chart/templates/baseline/19-secret-not-in-env.yaml"
PAT="$(sed -n "s/.*!e\.name\.matches('(?i)(\([^)]*\))').*/\1/p" "$POL" 2>/dev/null || true)"
# envs <file>: "<name> <value>" per env entry of each Job; "? <line>" for an
# entry that is not of the form {name: N, value: V}.
envs() {
  awk '/^---/ { job = 0; on = 0; next }
    /^kind: / { job = ($2 == "Job") }
    job && $0 == "          env:" { on = 1; next }
    on && /^            - / {
      if ($0 ~ /^            - \{name: [A-Za-z0-9_]+, value: .*\}$/) {
        s = $0; sub(/^            - \{name: /, "", s); sub(/\}$/, "", s); n = s; sub(/, value: .*$/, "", n)
        v = s; sub(/^[A-Za-z0-9_]+, value: /, "", v); print n " " v
      } else print "? " $0
      next }
    on { on = 0 }' "$1"
}
# refusedenv: the names on stdin that the policy refuses, each once.
refusedenv() { awk -v p="$PAT" 'BEGIN { p = toupper(p) } $2 != "\"\"" && toupper($1) ~ p && !seen[$1]++ { print $1 }'; }
r19=""
[ -n "$PAT" ] && grep -qF "e.?value.orValue('') == ''" "$POL" || r19="$r19 policy-unread[$POL]"
: > "$TMP/r19.env"
for f in "$TMP"/r*.yaml; do envs "$f" >> "$TMP/r19.env"; done
grep -q '^? ' "$TMP/r19.env" && r19="$r19 not-plain($(grep '^? ' "$TMP/r19.env" | tr '\n' ';'))"
names="$(awk '{ print $1 }' "$TMP/r19.env" | LC_ALL=C sort -u | tr '\n' ' ')"
[ "$names" = "BAO_ADDR BAO_CACERT BAO_K8S_AUTH_PATH BAO_ROLE JWT_FILE KUBE_API KUBE_DIR KUBE_NAMESPACE MOUNT PEERS PEER_OIDC_ROLE PEER_ROLE PLAN_FILE SELF_REGION WORK_DIR " ] || r19="$r19 names($names)"
bad="$(refusedenv < "$TMP/r19.env")"
[ -z "$bad" ] || r19="$r19 refused($(printf '%s' "$bad" | tr '\n' ' '))"
# The rule can fail: the name used before and a lower-case name are refused, an empty value is not.
printf '%s\n' 'PEER_TOKEN_ROLE "openbao-peer-birth-acme"' 'A_SECRET ""' 'peer_key "x"' > "$TMP/r19.ctl"
[ "$(refusedenv < "$TMP/r19.ctl" | tr '\n' ' ')" = "PEER_TOKEN_ROLE peer_key " ] || r19="$r19 predicate($(refusedenv < "$TMP/r19.ctl" | tr '\n' ' '))"
[ -z "$r19" ] && pass "R19 secret-not-in-env: every env entry of every birth and seed Job is a plain value, the names are exactly the Jobs' inputs and none matches the policy's pattern ($PAT); the predicate refuses PEER_TOKEN_ROLE" || fail "R19:$r19"

# ── F1-F82 ──────────────────────────────────────────────────────────────
# refused <id> <expected message part> <values>
refused() {
  printf '%s\n' "$3" > "$TMP/$1.v"
  if r "$TMP/$1.v" "$TMP/$1.yaml"; then fail "$1 rendered: $2"
  elif grep -qF -- "$2" "$TMP/$1.yaml.err"; then pass "$1 refused: $2"
  else fail "$1 refused with another message: $(tr '\n' ' ' < "$TMP/$1.yaml.err")"; fi
}
refused F1  "delivery is required"                 'generatedSecrets: {x: {epoch: 1}}'
refused F2  "is neither mounted nor synced"        'generatedSecrets: {x: {delivery: file, epoch: 1}}'
refused F3  "registerId is required for delivery synced" 'generatedSecrets: {x: {delivery: synced, epoch: 1}}'
refused F4  "registerId is only for delivery synced"     'generatedSecrets: {x: {delivery: mounted, registerId: r, epoch: 1, serviceAccount: s}}'
refused F5  "serviceAccount is required for scope sa"    'generatedSecrets: {x: {delivery: mounted, epoch: 1}}'
refused F6  "mountedCopies is only for delivery synced"  'generatedSecrets: {x: {delivery: mounted, epoch: 1, scope: shared, mountedCopies: [{serviceAccount: s}]}}'
refused F7  "epoch must be 1 or more"              'generatedSecrets: {x: {delivery: mounted, epoch: 0, scope: shared}}'
refused F8  "epoch is required"                    'generatedSecrets: {x: {delivery: mounted, scope: shared}}'
refused F9  "is neither sa nor shared"             'generatedSecrets: {x: {delivery: mounted, epoch: 1, scope: pod}}'
refused F10 "the name must match"                  'generatedSecrets: {Db_Password: {delivery: mounted, epoch: 1, scope: shared}}'
refused F11 "self (or openova.topology.self) is required" "$(printf 'peers: [hw-b]\nprimary: true\ngeneratedSecrets: {x: {delivery: mounted, epoch: 1, scope: shared}}')"
refused F12 "primary must be true or false"        "$(printf 'peers: [hw-b]\ngeneratedSecrets: {x: {delivery: mounted, epoch: 1, scope: shared}}')"
refused F13 "symbols between 0 and length"         'generatedSecrets: {x: {delivery: mounted, epoch: 1, scope: shared, length: 4, symbols: 5}}'
refused F14 "map is empty"                         'shim: {map: {}, exec: [a]}'
refused F15 "exec is empty"                        'shim: {map: {A: a}, exec: []}'
refused F16 "key and placeholder are only for delivery mounted" 'generatedSecrets: {x: {delivery: synced, registerId: r, epoch: 1, key: token}}'
refused F17 "key and placeholder are only for delivery mounted" 'generatedSecrets: {x: {delivery: synced, registerId: r, epoch: 1, placeholder: true}}'
refused F18 'key "a b" must match'                 'generatedSecrets: {x: {delivery: mounted, epoch: 1, scope: shared, key: "a b"}}'
refused F19 'key "" must match'                    'generatedSecrets: {x: {delivery: mounted, epoch: 1, scope: shared, key: ""}}'
refused F20 "placeholder must be true or false"    'generatedSecrets: {x: {delivery: mounted, epoch: 1, scope: shared, placeholder: "yes"}}'
refused F21 "a placeholder is empty: it takes no length or symbols" 'generatedSecrets: {x: {delivery: mounted, epoch: 1, scope: shared, placeholder: true, length: 8}}'
refused F22 'namespace "" is not a namespace name'  "$(printf 'namespace: ""\ngeneratedSecrets: {x: {delivery: mounted, epoch: 1, scope: shared}}')"
refused F23 'namespace "Org_Services" is not a namespace name' "$(printf 'namespace: Org_Services\ngeneratedSecrets: {x: {delivery: mounted, epoch: 1, scope: shared}}')"
refused F24 'namespace "-org" is not a namespace name' "$(printf 'stores: true\nnamespace: "-org"\n')"
# SEC-219: template, copies and join. S is a synced value that takes them.
S='delivery: synced, registerId: r, epoch: 1'
refused F25 "template is only for delivery synced"  'generatedSecrets: {x: {delivery: mounted, epoch: 1, scope: shared, template: {type: Opaque}}}'
refused F26 "copies is only for delivery synced"    'generatedSecrets: {x: {delivery: mounted, epoch: 1, scope: shared, copies: [{name: c}]}}'
refused F27 "join is only for delivery synced"      "generatedSecrets: {x: {delivery: mounted, epoch: 1, scope: shared, join: [w]}, w: {$S}}"
refused F28 'template field "label" is none of type, labels, annotations and data' "generatedSecrets: {x: {$S, template: {label: {a: b}}}}"
refused F29 'template labels "cnpg.io/reload" must be a string (quote it)' "generatedSecrets: {x: {$S, template: {labels: {cnpg.io/reload: true}}}}"
refused F30 'template data key "a b" must match'     "generatedSecrets: {x: {$S, template: {data: {\"a b\": v}}}}"
refused F31 'template type "basic auth" is not a Secret type' "generatedSecrets: {x: {$S, template: {type: basic auth}}}"
refused F32 "copies[0]: name is required, a Secret name" "generatedSecrets: {x: {$S, copies: [{template: {type: Opaque}}]}}"
refused F33 "copies[0]: namespace \"external-dns\" is not the value's namespace \"acme\". A copy stays in its value's namespace; a value read in another namespace is written through by its producer (SEC-225)" "generatedSecrets: {x: {$S, copies: [{name: c, namespace: external-dns}]}}"
refused F34 'copies[0]: name "w" is the name of a value of this chart' "generatedSecrets: {x: {$S, copies: [{name: w}]}, w: {$S}}"
refused F35 'copies[0]: name "c" is already a copy of generatedSecrets.w' "generatedSecrets: {x: {$S, copies: [{name: c}]}, w: {$S, copies: [{name: c}]}}"
refused F36 'copies[0]: field "keys" is none of name, namespace and template' "generatedSecrets: {x: {$S, copies: [{name: c, keys: [password]}]}}"
refused F37 'copies[0]: name "Bad_Name" is not a Secret name' "generatedSecrets: {x: {$S, copies: [{name: Bad_Name}]}}"
refused F38 'join names "nope", which is not a synced value of this chart' "generatedSecrets: {x: {$S, join: [nope]}}"
refused F39 'join names "w", which is not a synced value of this chart' "generatedSecrets: {x: {$S, join: [w]}, w: {delivery: mounted, epoch: 1, scope: shared}}"
refused F40 "a value does not join itself"          "generatedSecrets: {x: {$S, join: [x]}}"
refused F41 'join names "w" twice'                  "generatedSecrets: {x: {$S, join: [w, w]}, w: {delivery: synced, epoch: 1}}"
refused F42 "join names password, the key of the value itself" "generatedSecrets: {x: {$S, join: [password]}, password: {delivery: synced, epoch: 1}}"
refused F43 "generatedSecrets.x joins this value, so it renders no Secret of its own and takes no registerId" "generatedSecrets: {x: {$S, join: [w]}, w: {$S}}"
refused F44 "mountedCopies reads key password of Secret x, so template data must hold password" "generatedSecrets: {x: {$S, mountedCopies: [{serviceAccount: a}], template: {data: {token: '{{ .password }}'}}}}"
# SEC-226: seedFrom. M is a mounted value that takes it.
M='delivery: mounted, epoch: 1, scope: shared'
refused F45 "a value given from outside (source external) is never generated or pushed here, so it takes no seedFrom" \
  "generatedSecrets: {x: {delivery: synced, source: external, registerId: r, writer: w, epoch: 1, seedFrom: {name: a, key: b}}}"
refused F46 "seedFrom must be a map of name and key" "generatedSecrets: {x: {$M, seedFrom: a}}"
refused F47 'seedFrom field "namespace" is none of name and key' "generatedSecrets: {x: {$M, seedFrom: {name: a, key: b, namespace: c}}}"
refused F48 "seedFrom.name must be the name of a Secret of namespace acme" "generatedSecrets: {x: {$M, seedFrom: {name: Bad_Name, key: b}}}"
refused F49 "seedFrom.key must be a Secret key"      "generatedSecrets: {x: {$M, seedFrom: {name: a}}}"
refused F50 "seedFrom.key must be a Secret key"      "generatedSecrets: {x: {$M, seedFrom: {name: a, key: \"a/b\"}}}"
refused F51 "a placeholder is empty: it takes no seedFrom" "generatedSecrets: {x: {$M, placeholder: true, seedFrom: {name: a, key: b}}}"
# SEC-228: source external. E is an external value that renders its Secret.
E='delivery: synced, source: external, registerId: r, writer: w, epoch: 1'
X='takes no'
refused F52 'source "file" is neither generated nor external' "generatedSecrets: {x: {$S, source: file}}"
refused F53 "source is only for delivery synced"    "generatedSecrets: {x: {$M, source: external}}"
refused F54 "writer is only for delivery synced"    "generatedSecrets: {x: {$M, writer: w}}"
refused F55 "writer is required for source external: who writes openova/apps/acme/x/e1 (printable text)" "generatedSecrets: {x: {delivery: synced, source: external, registerId: r, epoch: 1}}"
refused F56 "writer is required for source external" "generatedSecrets: {x: {$E, writer: \" \"}}"
refused F57 "writer is required for source external" "generatedSecrets: {x: {$E, writer: 3}}"
refused F58 "writer is required for source external" "generatedSecrets: {x: {$E, writer: \"a\\nb\"}}"
refused F59 "(source external) is never generated or pushed here, so it $X length" "generatedSecrets: {x: {$E, length: 40}}"
refused F60 "(source external) is never generated or pushed here, so it $X symbols" "generatedSecrets: {x: {$E, symbols: 0}}"
refused F61 "(source external) is never generated or pushed here, so it $X sharedAcrossRegions" "generatedSecrets: {x: {$E, sharedAcrossRegions: false}}"
refused F62 "(source external) is never generated or pushed here, so it $X mountedCopies" "generatedSecrets: {x: {$E, mountedCopies: [{serviceAccount: a}]}}"
refused F63 "writer is only for source external: a generated value is written by its PushSecret" "generatedSecrets: {x: {$S, writer: w}}"
refused F64 "generatedSecrets.x joins this value, so it renders no Secret of its own and $X writer" "generatedSecrets: {x: {$E, join: [w]}, w: {delivery: synced, source: external, writer: w, epoch: 1}}"
refused F65 'join names "w", whose source is not this value'"'"'s: the values of one Secret have one source and one writer' "generatedSecrets: {x: {$E, join: [w]}, w: {delivery: synced, epoch: 1}}"
refused F66 'join names "w", whose source is not this value'"'"'s' "generatedSecrets: {x: {$S, join: [w]}, w: {delivery: synced, source: external, epoch: 1}}"
# SEC-254: the seedFrom of a synced value is checked as a mounted one's.
refused F67 "seedFrom.name must be the name of a Secret of namespace acme" "generatedSecrets: {x: {$S, seedFrom: {name: Bad_Name, key: b}}}"
refused F68 "seedFrom must be a map of name and key" "generatedSecrets: {x: {$S, seedFrom: a}}"
# SEC-225: readers. D is a seeded synced value that takes them, RD one reader.
D="$S, seedFrom: {name: a, key: b}"
RD='namespace: external-dns, name: r, keys: [k], chart: bp-x'
refused F69 "readers is only for delivery synced" "generatedSecrets: {x: {$M, readers: [{$RD}]}}"
refused F70 "(source external) is never generated or pushed here, so it $X readers" "generatedSecrets: {x: {$E, readers: [{$RD}]}}"
refused F71 "readers is only for a seeded value (seedFrom): its seed Job, the value's one writer, writes it through to each reader" "generatedSecrets: {x: {$S, readers: [{$RD}]}}"
refused F72 "readers must be a list of namespace, name, keys and chart" "generatedSecrets: {x: {$D, readers: []}}"
refused F73 "readers[0] must be a map of namespace, name, keys and chart" "generatedSecrets: {x: {$D, readers: [external-dns]}}"
refused F74 'readers[0]: field "template" is none of namespace, name, keys and chart' "generatedSecrets: {x: {$D, readers: [{$RD, template: {type: Opaque}}]}}"
refused F75 "readers[0]: namespace must be a namespace name, the reader's" "generatedSecrets: {x: {$D, readers: [{namespace: External_DNS, name: r, keys: [k], chart: bp-x}]}}"
refused F76 'readers[0]: namespace "acme" is the value'"'"'s own: a reader there reads Secret x or a copy (SEC-219)' "generatedSecrets: {x: {$D, readers: [{namespace: acme, name: r, keys: [k], chart: bp-x}]}}"
refused F77 "readers[0]: name must be the reader's Secret, the name of its value there ([a-z0-9-]+)" "generatedSecrets: {x: {$D, readers: [{namespace: external-dns, name: r.s, keys: [k], chart: bp-x}]}}"
refused F78 "readers[0]: keys must be the list of the reader's Secret keys" "generatedSecrets: {x: {$D, readers: [{namespace: external-dns, name: r, keys: [], chart: bp-x}]}}"
refused F79 'readers[0]: key "a/b" is not a Secret key' "generatedSecrets: {x: {$D, readers: [{namespace: external-dns, name: r, keys: [k, a/b], chart: bp-x}]}}"
refused F80 "readers[0]: keys names a key twice" "generatedSecrets: {x: {$D, readers: [{namespace: external-dns, name: r, keys: [k, k], chart: bp-x}]}}"
refused F81 "readers[0]: chart must be the name of the reader's chart" "generatedSecrets: {x: {$D, readers: [{namespace: external-dns, name: r, keys: [k]}]}}"
refused F82 "readers[0]: external-dns/r is already a reader of generatedSecrets.w: a reader's path has one value" "generatedSecrets: {x: {$D, readers: [{$RD}]}, w: {$D, readers: [{$RD}]}}"
# SEC-264: perRelease. A release name of 52 makes 64 characters, of 51 (R20) 63.
refused F83 "generatedSecrets.x: perRelease must be true or false" "generatedSecrets: {x: {$M, perRelease: \"yes\"}}"
REL="$L52" refused F84 "generatedSecrets.db-password: the per-release name \"$L52-db-password\" must be at most 63 characters of [a-z0-9-] (a DNS label)" "generatedSecrets: {db-password: {$M, perRelease: true}}"
REL=blog.a refused F85 'generatedSecrets.x: the per-release name "blog.a-x" must be at most 63 characters of [a-z0-9-]' "generatedSecrets: {x: {$M, perRelease: true}}"
refused F86 'generatedSecrets.a: the per-release name "fx-a" is the name of a value of this chart' "generatedSecrets: {a: {$M, perRelease: true}, fx-a: {$M}}"
refused F87 "generatedSecrets.x: readers is not for a per-release value (perRelease): a reader's path has one value" "generatedSecrets: {x: {$D, perRelease: true, readers: [{$RD}]}}"
REL="$L51" refused F88 "copies[0]: the per-release name \"$L51-db-uri-copy2\" must be at most 63 characters" "generatedSecrets: {x: {$S, perRelease: true, copies: [{name: db-uri-copy2}]}}"
# The birth identity is per release: a release name of 50 makes ServiceAccount
# <release>-secrets-birth 64 characters, of 45 with a seed Role
# <release>-secrets-birth-seed 64 (R20 renders 49 and 44).
REL="$L50" refused F93 "ServiceAccount <release>-secrets-birth: the per-release name \"$L50-secrets-birth\" must be at most 63 characters of [a-z0-9-] (a DNS label)" "generatedSecrets: {x: {$M}}"
REL="$L45" refused F94 "Role <release>-secrets-birth-seed: the per-release name \"$L45-secrets-birth-seed\" must be at most 63 characters of [a-z0-9-] (a DNS label)" "generatedSecrets: {x: {$M, seedFrom: {name: a, key: b}}}"
REL=blog.a refused F95 'ServiceAccount <release>-secrets-birth: the per-release name "blog.a-secrets-birth" must be at most 63 characters of [a-z0-9-]' "generatedSecrets: {x: {$M}}"
# SEC-341: pushToPeers. A shared seeded value goes to the peers from its own Secret, key password.
P='pushToPeers: true'
refused F89 "openova.generatedSecrets: pushToPeers must be true or false" "$(printf 'pushToPeers: "yes"\ngeneratedSecrets: {x: {%s}}' "$D")"
# F90 (SEC-224): readers of a pushed value render; only a join on it is refused (F91).
printf '%s\ngeneratedSecrets: {x: {%s, template: {data: {password: "{{ .password }}"}}, readers: [{%s}]}}\n' "$P" "$D" "$RD" > "$TMP/F90.v"
if r "$TMP/F90.v" "$TMP/F90.yaml" && planof "$TMP/F90.yaml" "$(seedname "$TMP/F90.yaml")" | grep -xF 'openova/apps/external-dns/r/e1 0 0 reader:bp-x:k self' >/dev/null; then pass "F90 accepted: readers of a shared seeded value of pushToPeers"
else fail "F90 readers of a pushed value refused: $(tr '\n' ' ' < "$TMP/F90.yaml.err")"; fi
refused F91 "generatedSecrets.w: generatedSecrets.x joins this shared seeded value of pushToPeers, which goes to the peers from a Secret of its own" \
  "$(printf '%s\ngeneratedSecrets: {x: {%s, join: [w]}, w: {delivery: synced, epoch: 1, seedFrom: {name: a, key: b}}}' "$P" "$S")"
refused F92 "generatedSecrets.x: pushToPeers pushes key password of Secret x, so template data must hold password" \
  "$(printf "%s\ngeneratedSecrets: {x: {%s, template: {data: {token: '{{ .password }}'}}}}" "$P" "$D")"
# SEC-224: the other region writes the readers of a pushed value as role secrets-birth-readers-<ns>.
B='self: hw-b\npeers: [hw-a]\nprimary: false'
refused F96 "generatedSecrets.x: readers[0]: this region writes external-dns/r from the value it received as role secrets-birth-readers-acme, so openova.secrets.birthReaders (bp-openbao birthReaders of this region) needs the entry {namespace: acme, readers: [..., external-dns/r]}" \
  "$(printf "$B\\n%s\\nopenova: {secrets: {birthReaders: [{namespace: acme, readers: [external-dns/s]}, {namespace: other, readers: [external-dns/r]}]}}\\ngeneratedSecrets: {x: {%s, template: {data: {password: '{{ .password }}'}}, readers: [{%s}]}}" "$P" "$D" "$RD")"
refused F97 "openova.generatedSecrets: openova.secrets.birthReaders must be the list of bp-openbao birthReaders" \
  "$(printf "%s\\nopenova: {secrets: {birthReaders: {namespace: acme}}}\\ngeneratedSecrets: {x: {%s}}" "$P" "$D")"
refused F98 "generatedSecrets.x: template data key epoch is the epoch this region received the value at, written beside it by the library" \
  "$(printf "$B\\n%s\\nopenova: {secrets: {birthReaders: [{namespace: acme, readers: [external-dns/r]}]}}\\ngeneratedSecrets: {x: {%s, template: {data: {password: '{{ .password }}', epoch: '7'}}, readers: [{%s}]}}" "$P" "$D" "$RD")"

# ── R23 ───────────────────────────────────────────────────────────────────
# script <file>: birth.sh of the birth ConfigMap.
script() { awk '/^  birth.sh: \|/ { on = 1; next } on && /^[^ ]/ { exit } on { sub(/^    /, ""); print }' "$1"; }
r23=""
script "$TMP/r2.yaml" > "$TMP/r23.one"; script "$TMP/r3.yaml" > "$TMP/r23.peers"
sh -n "$TMP/r23.one" && sh -n "$TMP/r23.peers" || r23="$r23 syntax"
[ -s "$TMP/r23.one" ] || r23="$r23 no-script"
grep -qF 'say "waiting for region $id, try $try: $late' "$TMP/r23.peers" || r23="$r23 no-peer-wait"
doc "$TMP/r3.yaml" Job "$J3" > "$TMP/r23.job"
grep -qF 'for the store of each peer region to answer' "$TMP/r23.job" || r23="$r23 job-comment"
grep -q activeDeadlineSeconds "$TMP/r23.job" && r23="$r23 deadline"
grep -qE 'waiting for region|[$]late' "$TMP/r23.one" && r23="$r23 wait-in-one-region"
grep -qF 'peer region to answer' "$TMP/r2.job" && r23="$r23 one-region-job-comment"
printf 'self: hw-a\npeers: [hw-b]\nprimary: true\npushToPeers: true\ngeneratedSecrets: {x: {%s}}\n' "$M" > "$TMP/r23.push.v"
printf 'self: hw-a\npeers: [hw-b]\nprimary: true\ngeneratedSecrets: {x: {%s, scope: shared, sharedAcrossRegions: false}}\n' "delivery: mounted, epoch: 1" > "$TMP/r23.local.v"
for c in push local; do
  r "$TMP/r23.$c.v" "$TMP/r23.$c.yaml" || r23="$r23 render-$c"
  script "$TMP/r23.$c.yaml" | cmp -s - "$TMP/r23.one" || r23="$r23 script-$c"
done
script "$TMP/r4.yaml" | cmp -s - "$TMP/r23.one" || r23="$r23 script-other-region"
[ -z "$r23" ] && pass "R23 only a plan with a value for a peer waits for that peer; every other plan has the script of one region, byte for byte" || fail "R23:$r23"

# ── R24 ───────────────────────────────────────────────────────────────────
# onlyWithPeers: value pair, beside a mounted value every region has.
r24=""
cat > "$TMP/r24.none" <<'EOV'
generatedSecrets:
  client: {delivery: mounted, epoch: 1, serviceAccount: app}
EOV
{ cat "$TMP/r24.none"; echo '  pair: {delivery: synced, registerId: r-pair, epoch: 1, length: 64, mountedCopies: [{serviceAccount: app}]}'; } > "$TMP/r24.plain"
sed 's/registerId: r-pair/&, onlyWithPeers: true/' "$TMP/r24.plain" > "$TMP/r24.only"
sed 's/registerId: r-pair/&, onlyWithPeers: false/' "$TMP/r24.plain" > "$TMP/r24.false"
for c in one:'peers: []' primary:'self: hw-a\npeers: [hw-b]\nprimary: true' other:'self: hw-b\npeers: [hw-a]\nprimary: false'; do
  for v in none plain only false; do
    { printf "${c#*:}\n"; cat "$TMP/r24.$v"; } > "$TMP/r24.v"
    r "$TMP/r24.v" "$TMP/r24.${c%%:*}.$v" || r24="$r24 render-${c%%:*}-$v"
  done
  cmp -s "$TMP/r24.${c%%:*}.false" "$TMP/r24.${c%%:*}.plain" || r24="$r24 false-${c%%:*}"
done
cmp -s "$TMP/r24.one.only" "$TMP/r24.one.none" || r24="$r24 one-region-differs"
grep -q '^kind: Job$' "$TMP/r24.one.only" || r24="$r24 one-region-empty"
for c in primary other; do
  cmp -s "$TMP/r24.$c.only" "$TMP/r24.$c.plain" || r24="$r24 $c-differs"
  has "$TMP/r24.$c.only" ExternalSecret pair '  name: pair' || r24="$r24 $c-no-value"
done
has "$TMP/r24.primary.only" PushSecret pair-e1-peers '      name: vault-hw-b' && has "$TMP/r24.primary.only" PushSecret pair-e1 '      name: openbao' || r24="$r24 primary-push"
grep -qE '^kind: (Password|PushSecret)$' "$TMP/r24.other.only" && r24="$r24 other-generates"
[ -z "$r24" ] && pass "R24 onlyWithPeers: one region renders as without the entry, byte for byte; two regions as without the field: the primary pushes the value to both stores and the other region reads it; false is no field" || fail "R24:$r24"
refused F99 "generatedSecrets.x: onlyWithPeers must be true or false" "generatedSecrets: {x: {$S, onlyWithPeers: \"yes\"}}"
refused F100 'generatedSecrets.x: join names "w", which is not a synced value of this chart' "generatedSecrets: {x: {$S, join: [w]}, w: {delivery: synced, epoch: 1, onlyWithPeers: true}}"

# ── R25 ───────────────────────────────────────────────────────────────────
r25=""
printf 'generatedSecrets: {bus-billing: {delivery: mounted, epoch: 1, serviceAccount: server}}\n' > "$TMP/r25.none.v"
printf 'generatedSecrets: {bus-billing: {delivery: mounted, epoch: 1, serviceAccount: server, for: {namespace: shop, serviceAccount: billing}}}\n' > "$TMP/r25.for.v"
for c in none for; do r "$TMP/r25.$c.v" "$TMP/r25.$c.yaml" || r25="$r25 render-$c"; plan "$TMP/r25.$c.yaml" > "$TMP/r25.$c.plan"; done
grep -q 'acme/sa/server/bus-billing/e1' "$TMP/r25.none.plan" || r25="$r25 path-without"
sed 's#/sa/server/bus-billing/#/sa/server/for/shop/billing/bus-billing/#' "$TMP/r25.none.plan" | cmp -s - "$TMP/r25.for.plan" || r25="$r25 path-with"
cat > "$TMP/r25.bus.yaml" <<'EOT'
{{- range $n, $a := (include "openova.bus.accounts" . | fromYaml).accounts }}
---
{{ include "openova.bus.secretProviderClass" (dict "ctx" $ "account" $n) }}
{{- end }}
EOT
mkdir -p "$TMP/r25fx/templates" && cp "$FX/Chart.yaml" "$TMP/r25fx/" && cp "$TMP/r25.bus.yaml" "$TMP/r25fx/templates/bus.yaml"
cat > "$TMP/r25fx/templates/born.yaml" <<'EOT'
{{- $b := include "openova.bus.accounts" . | fromYaml }}
{{- $in := dict }}
{{- range $n, $a := $b.accounts }}{{ $_ := set $in (include "openova.bus.secretName" (dict "account" $n)) (dict "delivery" "mounted" "epoch" $a.epoch "serviceAccount" $b.server.serviceAccount "for" (dict "namespace" $a.namespace "serviceAccount" $a.serviceAccount)) }}{{ end }}
---
{{ include "openova.generatedSecrets" (dict "ctx" . "secrets" $in "namespace" $b.server.namespace "peers" list "primary" true "self" "") }}
EOT
if helm dependency build "$TMP/r25fx" >/dev/null 2>&1 && helm template x "$TMP/r25fx" -n nats-system > "$TMP/r25.bus" 2> "$TMP/r25.err"; then
  awk '$1 == "secretPath:" { sub(/^mounted\/data\//, "", $2); print $2 }' "$TMP/r25.bus" | LC_ALL=C sort > "$TMP/r25.read"
  plan "$TMP/r25.bus" | grep -oE 'nats-system/sa/[^ ]+/e[0-9]+' | LC_ALL=C sort > "$TMP/r25.born"
  [ -s "$TMP/r25.read" ] && cmp -s "$TMP/r25.read" "$TMP/r25.born" || r25="$r25 bus-paths"
else r25="$r25 bus-render"; cat "$TMP/r25.err"; fi
[ -z "$r25" ] && pass "R25 for: the reader's namespace and account are in the path, and each account of the bus reads where its value is born ($(wc -l < "$TMP/r25.read") accounts)" || fail "R25:$r25"
W="delivery: mounted, epoch: 1, serviceAccount: server"
refused F101 "generatedSecrets.x: for is only for delivery mounted" "generatedSecrets: {x: {$S, for: {namespace: a, serviceAccount: b}}}"
refused F102 "generatedSecrets.x: for is only for scope sa" "generatedSecrets: {x: {delivery: mounted, epoch: 1, scope: shared, for: {namespace: a, serviceAccount: b}}}"
refused F103 "generatedSecrets.x: for must be a map of namespace and serviceAccount" "generatedSecrets: {x: {$W, for: a}}"
refused F104 'generatedSecrets.x: for field "sa" is none of namespace and serviceAccount' "generatedSecrets: {x: {$W, for: {namespace: a, serviceAccount: b, sa: c}}}"
refused F105 "generatedSecrets.x: for.namespace must be the name of the reader's namespace" "generatedSecrets: {x: {$W, for: {serviceAccount: b}}}"
refused F106 "generatedSecrets.x: for.serviceAccount must be the name of the reader's serviceAccount" "generatedSecrets: {x: {$W, for: {namespace: a}}}"
refused F107 "generatedSecrets.x: for.serviceAccount must be the name of the reader's serviceAccount" "generatedSecrets: {x: {$W, for: {namespace: a, serviceAccount: \"*\"}}}"

if [ "$FAIL" -ne 0 ]; then echo "FAIL: secrets-lib render"; exit 1; fi
echo "PASS: secrets-lib render — stores, generated secrets, birth Job, shim"
