{{- /*
openova.dbRotatorScript: how the password of a static role is changed without
a refused login (SEC-291, SOV-653, SOV-664). One run per CronJob tick in every
region, in one region too; never a loop.

Two logins that take turns. A static entry names login A (its role, declared
in the Cluster's managed.roles); the rotator makes login B, <role>_b, beside
it: a member of A whose sessions take the same role, so both own and see the
same objects. OpenBao holds ONE static role per entry,
<ns>.<serviceAccount>.<database>, and its user name is A or B. A change of the
password deletes that static role and creates it again with the OTHER login:
OpenBao sets a new password on that one and leaves the login in use alone. So
a pod that still holds the former user name and password logs in with them,
until its mounted files (username and password, always of one login) show the
new pair.

The one rule everything else follows: no password is ever set on a login that
a copy names, in this region's store or, as each region reports, in another's
(for an entry without a copy: the login the last run saw). Where a change was
cut between two stores, so that the pods of one region hold A and those of the
other B, a third login, <role>_c, is made and takes over from both. A change that was cut in the middle, by a store that
went away, by an ended run or by a primary that moved to another region, is
therefore finished by the same few lines that begin one: whoever owns the role
next finds no static role, reads which login the pods hold, and sets the other.

A change is due 30 days after the last one, and when CHANGE_WORD
(openova.secrets.dbPasswordChange) is a word this region has not carried out
yet. It starts only when it locks nobody out; until then the status says what
it waits for, and since when it is asked nothing is forgotten:
  waiting-for-regions  the stores of other regions hold copies, and the
                       regions form no pair yet
  reader-fixed-login   a SecretProviderClass (of any chart; found by the path
                       it reads) takes the password but not the user name, so
                       its pods would use the new password with the old name;
                       or another region has not reported that its readers take
                       both, and which login its copy names
                       (openova/apps/<ns>/db.regions/<name>/<region>/readers)
  waiting              fewer than HOLD seconds since the last change, or since
                       the readers take both: the time the slowest pod needs
  former-login-in-use  the other login has sessions, or had some within HOLD
  waiting-for-primary  no primary instance answers here
  waiting-for-store    OpenBao does not let this identity read the copy yet
A former login that had no session for 24 hours, while every store shows its
successor, is retired: its password is removed, so an old password does not
stay valid until the next change.

Per static role, in this order:
  1. this region's view (PRIMARY_REGION) is not itself: not-owner, and the
     static role is removed from this store (it would set a password the moment
     that region's database turns writable);
  2. a peer's view is missing or names another region: regions-disagree;
     nothing is created, changed or removed;
  3. no static role here and the newest view is under 900 s old: settling;
  4. no static role: created (first install: login A), or the change or
     take-over as above: taken-over, rotated; where the database refuses the
     login that the copy names (a region was lost before its last change
     arrived), that login gets a new password at once: repaired;
  5. the copies name another login than the static role, or External Secrets
     has not written since the last change: copy-pending;
  6. a change is due: rotated, or what it waits for;
  7. else current.
OpenBao's own timer of a static role is ten years (87600h), so every change is
this script's. Each role's decision is one line of ConfigMap STATUS_NAME,
"<state> <unix time> <sentence>", which this script alone writes; its memory
between runs (which login, a change begun, when the other login was last seen)
is the annotation secrets.openova.io/db-login-memory of that ConfigMap and
holds no password. One run at a time: a run begins by writing its lock there
(480 s, by the ConfigMap's resourceVersion, so of two runs only one gets it),
and sets no password once the lock has less than 100 s left; a run started by
hand beside the CronJob's, or after one that was cut, leaves everything alone
until then. A failed call makes the run exit 1 after the status is
written. A password passes only from one program's output to the next one's
input. Input of the template: none of its values is rendered into the text.
*/ -}}
{{- define "openova.dbRotatorScript" -}}
#!/bin/sh
# openbao-db-rotate: two logins take turns, so a changed password refuses nobody.
set -eu
umask 077
say() { echo "openbao-db-rotate: $*"; }
die() { echo "openbao-db-rotate: FATAL: $*" >&2; exit 1; }
last() { printf '%s\n' "$1" | tail -n 1; }
body() { printf '%s\n' "$1" | sed '$d'; }
errors() { printf '%s\n' "$1" | grep -E '(ERROR|FATAL):' | grep -v -E '^ *LINE [0-9]' | head -n 3; }
req() {
  _m="$1"; _u="$2"; shift 2
  curl -sS --cacert "$BAO_CACERT" --max-time 20 --retry 3 --retry-connrefused -X "$_m" -w '\n%{http_code}' "$@" "$_u"
}
bao() {
  if [ $# -ge 3 ]; then req "$1" "$BAO_ADDR/v1/$2" -H "@$WORK_DIR/bao-auth" --data-binary "@$3"
  else req "$1" "$BAO_ADDR/v1/$2" -H "@$WORK_DIR/bao-auth"; fi
}
cleanup() {
  # A run that ends early gives the lock back with what it remembers.
  [ -z "$LOCK" ] || { LOCK=""; save 2>/dev/null || true; }
  if [ -f "$WORK_DIR/bao-auth" ]; then
    curl -sS --cacert "$BAO_CACERT" --max-time 10 -H "@$WORK_DIR/bao-auth" -X POST "$BAO_ADDR/v1/auth/token/revoke-self" >/dev/null 2>&1 || true
  fi
  rm -f "$WORK_DIR/bao-auth" "$WORK_DIR/copy.json"
}
LOCK=""; RV=""
trap cleanup EXIT
# epoch <time in RFC 3339>: its seconds since 1970, or nothing.
epoch() { printf '%s' "$1" | jq -R -r 'capture("^(?<d>[0-9-]+T[0-9:]+)(\\.[0-9]+)?(?<z>Z|[+-][0-9]{2}:[0-9]{2})$") | (.d + "Z" | fromdateiso8601) - (if .z == "Z" then 0 else ((.z[1:3] | tonumber) * 3600 + (.z[4:6] | tonumber) * 60) * (if .z[0:1] == "-" then -1 else 1 end) end) | tostring' 2>/dev/null || true; }
NOW="$(date +%s)"
CONN="$DB_NAMESPACE.$DB_CLUSTER"
MGMT=openbao_dbadmin
KEEP=87600h
KEEP_SECONDS=315360000
# A take-over waits until the newest view naming this region is 900 s old:
# longer than a run of the former owner's rotator (every 600 s), which deletes
# its static role, and than the upgrade that removes its copy's PushSecret,
# so the two stores never hold two writers of the copy.
SETTLE=900
# What the slowest pod needs to take a changed login: the copy (60 s), the CSI
# driver's poll (3600 s) and the roll of a workload that reads it only at start.
HOLD=7200
RETIRE_AFTER=86400
# One run's lock: shorter than the time between two runs (600 s).
LOCKED=480
RETRY_PAUSE="${RETRY_PAUSE:-10}"
BAD=0
if [ -n "$PEER_REGIONS" ]; then STORES="the stores of $SELF_REGION and $PEER_REGIONS"; else STORES="the store"; fi
mkdir -p "$WORK_DIR/status"
# st <role> <state> <sentence>: one line of the status.
st() { printf '%s %s %s\n' "$2" "$NOW" "$3" > "$WORK_DIR/status/$1"; say "$1: $2: $3"; }
ident() { printf '%s\n' "$1" | grep -q -x -E '[a-z_][a-z0-9_]{0,62}'; }
: > "$WORK_DIR/static"
for f in "$ROLES_DIR"/*; do
  [ -f "$f" ] || continue
  n="$(basename "$f")"
  case "$n" in "$DB_NAMESPACE".*) ;; *) die "role $n is not of namespace $DB_NAMESPACE" ;; esac
  if jq -e 'has("role")' "$f" >/dev/null; then
    jq -r --arg n "$n" --arg ns "$DB_NAMESPACE" '[$n, .role, (.setRole // .role), (.namespace // $ns), .serviceAccount, .database] | join(" ")' "$f" >> "$WORK_DIR/static"
  fi
done
[ -s "$WORK_DIR/static" ] || { say "no static role"; exit 0; }
cat > "$WORK_DIR/kubeconfig" <<EOF
apiVersion: v1
kind: Config
clusters:
  - name: here
    cluster: {server: "$KUBE_API", certificate-authority: "$KUBE_DIR/ca.crt"}
users:
  - name: rotator
    user: {tokenFile: "$KUBE_DIR/token"}
contexts:
  - name: here
    context: {cluster: here, user: rotator, namespace: "$DB_NAMESPACE"}
current-context: here
EOF
export KUBECONFIG="$WORK_DIR/kubeconfig"
[ -r "$JWT_FILE" ] || die "the service-account token $JWT_FILE is not mounted"

# The lock, the memory of the last run, and its status lines (a role this run has not
# judged yet keeps its line while a change of another one is written down).
cm="$(kubectl -n "$DB_NAMESPACE" get configmap "$STATUS_NAME" --ignore-not-found -o json < /dev/null)" || die "ConfigMap $STATUS_NAME could not be read"
if [ -z "$cm" ]; then
  kubectl -n "$DB_NAMESPACE" create configmap "$STATUS_NAME" --field-manager=openbao-db-rotate < /dev/null > /dev/null 2>&1 || true
  cm="$(kubectl -n "$DB_NAMESPACE" get configmap "$STATUS_NAME" -o json < /dev/null)" || die "ConfigMap $STATUS_NAME could not be made"
fi
RV="$(printf '%s' "$cm" | jq -r '.metadata.resourceVersion // empty')"
printf '%s' "$cm" | jq -c '(.metadata.annotations["secrets.openova.io/db-login-memory"] // "{}") | (fromjson? // {})' > "$WORK_DIR/memory.json" 2>/dev/null || true
[ -s "$WORK_DIR/memory.json" ] || echo '{}' > "$WORK_DIR/memory.json"
v="$(jq -r '.run // 0' "$WORK_DIR/memory.json")"
if [ "$v" -gt "$NOW" ]; then say "another run is at work, or was cut, and holds the lock until $v; nothing was changed"; exit 0; fi
jq -c 'del(.run)' "$WORK_DIR/memory.json" > "$WORK_DIR/memory.next"; mv "$WORK_DIR/memory.next" "$WORK_DIR/memory.json"
while read -r n _; do
  v="$(printf '%s' "$cm" | jq -r --arg n "$n" '.data[$n] // empty' 2>/dev/null)" || v=""
  [ -z "$v" ] || printf '%s\n' "$v" > "$WORK_DIR/status/$n"
done < "$WORK_DIR/static"
# mem <key>, keep <key> <value>: one value of role $n in the memory.
mem() { jq -r --arg n "$n" --arg k "$1" '.[$n][$k] // empty' "$WORK_DIR/memory.json"; }
keep() {
  jq -c --arg n "$n" --arg k "$1" --arg v "$2" 'if $v == "" then del(.[$n][$k]) else .[$n][$k] = $v end' "$WORK_DIR/memory.json" > "$WORK_DIR/memory.next"
  mv "$WORK_DIR/memory.next" "$WORK_DIR/memory.json"
}
# save: memory and status, with the lock while this run holds it; refused when
# anyone wrote the ConfigMap since this run last did.
save() {
  jq -c --arg l "$LOCK" 'if $l == "" then . else .run = ($l | tonumber) end' "$WORK_DIR/memory.json" > "$WORK_DIR/memory.out"
  jq -n --arg n "$STATUS_NAME" --arg ns "$DB_NAMESPACE" --arg rv "$RV" --rawfile m "$WORK_DIR/memory.out" \
    '{apiVersion: "v1", kind: "ConfigMap", metadata: {name: $n, namespace: $ns, resourceVersion: $rv, labels: {"app.kubernetes.io/name": "openbao-db-rotate", "secrets.openova.io/library": "secrets-lib"}, annotations: {"secrets.openova.io/db-login-memory": ($m | rtrimstr("\n"))}}, data: {}}' > "$WORK_DIR/status.json"
  for f in "$WORK_DIR/status"/*; do
    [ -f "$f" ] || continue
    jq --arg k "$(basename "$f")" --rawfile v "$f" '.data[$k] = ($v | rtrimstr("\n"))' "$WORK_DIR/status.json" > "$WORK_DIR/status.next"
    mv "$WORK_DIR/status.next" "$WORK_DIR/status.json"
  done
  v="$(kubectl apply --server-side --field-manager=openbao-db-rotate -f "$WORK_DIR/status.json" -o jsonpath='{.metadata.resourceVersion}' < /dev/null)" || return 1
  RV="$v"
}
# mine: this run still holds the lock, with time for one more call (80 s with its retries).
mine() { [ "$(date +%s)" -lt $((LOCK - 100)) ]; }
LOCK=$((NOW + LOCKED))
save || { LOCK=""; say "another run took the lock; nothing was changed"; exit 0; }

out="$(printf '{"role":"%s","jwt":"%s"}' "$BAO_ROLE" "$(cat "$JWT_FILE")" \
  | req POST "$BAO_ADDR/v1/auth/$BAO_K8S_AUTH_PATH/login" --data-binary @-)" || true
t="$(body "$out" | jq -r '.auth.client_token // empty' 2>/dev/null)" || t=""
[ -n "$t" ] || die "login as $BAO_ROLE on auth/$BAO_K8S_AUTH_PATH refused (HTTP $(last "$out"))"
printf 'X-Vault-Token: %s\n' "$t" > "$WORK_DIR/bao-auth"
t=""

# Who reads the login here. A SecretProviderClass that takes the password of a
# static role must take its user name too: found by the path it reads, so a
# reader of any chart counts. readers = the time since when all of them do.
record=""
while read -r n _ _ cns sa db; do
  [ -f "$WORK_DIR/spc-$cns" ] || kubectl -n "$cns" get secretproviderclasses.secrets-store.csi.x-k8s.io -o json < /dev/null > "$WORK_DIR/spc-$cns" 2>/dev/null || : > "$WORK_DIR/spc-$cns"
  fixed="$(jq -r --arg a "db/static-creds/$n" --arg b "secret/data/openova/apps/$DB_NAMESPACE/db.static/$cns/$sa/$db" '
    def val($k): [split("\n")[] | select(test("^\\s*" + $k + "\\s*:"))][0] // "" | sub("^\\s*" + $k + "\\s*:\\s*"; "") | sub("\\s+#.*$"; "") | gsub("[\"'"'"'\\s]"; "");
    [.items[] | .metadata.name as $name
      | [(.spec.parameters.objects // "") | gsub("(^|\n)\\s*-\\s+"; "\u0001") | split("\u0001")[]
         | {p: val("secretPath"), k: val("secretKey")} | select(.p == $a or .p == $b) | .k]
      | select(index("password") != null and index("username") == null) | $name] | join(" ")' "$WORK_DIR/spc-$cns" 2>/dev/null)" || fixed="?"
  [ -s "$WORK_DIR/spc-$cns" ] || fixed="?"
  if [ -n "$fixed" ]; then keep readers ""; keep fixed "$fixed"
  else [ -n "$(mem readers)" ] || keep readers "$NOW"; keep fixed ""; fi
  r="$(mem readers)"; h="-"
  if [ -n "$PEER_REGIONS" ]; then
    o="$(bao GET "secret/data/openova/apps/$DB_NAMESPACE/db.static/$cns/$sa/$db" < /dev/null)" || true
    case "$(last "$o")" in
      200) h="$(body "$o" | jq -r '.data.data.username // "-"' 2>/dev/null)" || h="?" ;;
      404) ;;
      *) h="?" ;;
    esac
    o=""; ident "$h" || [ "$h" = "-" ] || { h="-"; r=""; }
  fi
  record="$record $n=${r:-0}=$h"
done < "$WORK_DIR/static"
if [ -n "$PEER_REGIONS" ]; then
  # The other regions read this before they change a login this region's pods use.
  jq -n --arg r "${record# }" '{spec: {data: {readers: $r}}}' > "$WORK_DIR/readers.json"
  kubectl -n "$DB_NAMESPACE" patch fakes.generators.external-secrets.io "$PAIR_NAME-db-region-readers" --type merge --patch-file "$WORK_DIR/readers.json" < /dev/null > /dev/null \
    || { say "the readers of region $SELF_REGION could not be reported"; BAD=1; }
fi

# Which region owns the static roles: this region's view and each peer's.
OWNER=yes; STATE=""; WHY=""; SINCE=0
if [ "$PRIMARY_REGION" != "$SELF_REGION" ]; then
  OWNER=no; STATE=not-owner; WHY="the topology of region $SELF_REGION names $PRIMARY_REGION as primary"
else
  for p in $PEER_REGIONS; do
    o="$(bao GET "secret/data/openova/apps/$DB_NAMESPACE/db.regions/$PAIR_NAME/$p" < /dev/null)" || true
    case "$(last "$o")" in
      200) v="$(body "$o" | jq -r '.data.data.primary // empty' 2>/dev/null)" || v=""
           # When the view took its value: External Secrets writes a version only on a change.
           a="$(epoch "$(body "$o" | jq -r '.data.metadata.created_time // empty' 2>/dev/null)")"
           [ -n "$a" ] || a="$NOW"
           [ "$a" -le "$SINCE" ] || SINCE="$a" ;;
      404) v="" ;;
      *) die "reading the view of region $p failed (HTTP $(last "$o"))" ;;
    esac
    if [ -z "$v" ]; then
      OWNER=no; STATE=regions-disagree; WHY="region $p has written no view of the primary into this store, so neither region rotates"; break
    fi
    if [ "$v" != "$SELF_REGION" ]; then
      OWNER=no; STATE=regions-disagree; WHY="region $SELF_REGION names itself primary and region $p names $v, so neither region rotates"; break
    fi
  done
fi
say "region $SELF_REGION, primary $PRIMARY_REGION, peers ${PEER_REGIONS:-none}: ${STATE:-owner}"
if [ "$OWNER" = yes ]; then
  for p in $PEER_REGIONS; do
    o="$(bao GET "secret/data/openova/apps/$DB_NAMESPACE/db.regions/$PAIR_NAME/$p/readers" < /dev/null)" || true
    : > "$WORK_DIR/readers-$p"
    [ "$(last "$o")" != 200 ] || body "$o" | jq -r '.data.data.readers // empty' > "$WORK_DIR/readers-$p" 2>/dev/null || true
  done
fi

# The primary instance, found once; sql runs as the superuser inside it.
POD=""
if [ "$OWNER" = yes ]; then
  POD="$(kubectl -n "$DB_NAMESPACE" get pods -l "cnpg.io/cluster=$DB_CLUSTER,cnpg.io/instanceRole=primary" \
    --field-selector=status.phase=Running -o jsonpath='{.items[*].metadata.name}' < /dev/null 2>/dev/null)" || POD=""
  POD="${POD%% *}"
fi
sql() { kubectl -n "$DB_NAMESPACE" exec -i "$POD" -c postgres -- psql -X -q -v ON_ERROR_STOP=1 -U postgres -d postgres -t -A; }
QUIET="SET log_statement = 'none'; SET log_min_duration_statement = -1; SET log_min_error_statement = panic;"
if [ -n "$POD" ]; then
  a="$(echo "SELECT CASE WHEN pg_catalog.pg_is_in_recovery() THEN 'standby' ELSE 'primary' END;" | sql 2>/dev/null)" || a=""
  [ "$a" = primary ] || POD=""
fi

# login_ok: can the login that the copy names log in, over the network's rules,
# from inside the primary instance? yes, refused (only what PostgreSQL itself
# says about the login) or unknown. The password goes from file to input.
login_ok() {
  a="$(jq -r '.data.data.password // empty' "$WORK_DIR/copy.json" 2>/dev/null \
    | kubectl -n "$DB_NAMESPACE" exec -i "$POD" -c postgres -- sh -c 'IFS= read -r PGPASSWORD; export PGPASSWORD; exec psql -X -w -h 127.0.0.1 -U "$1" -d "$2" -t -A -c "SELECT 1"' sh "$held" "$db" 2>&1)" || true
  if [ "$a" = 1 ]; then echo yes
  elif printf '%s' "$a" | grep -q -E 'password authentication failed for user|role ".*" does not exist|is not permitted to log in'; then echo refused
  else echo unknown; fi
}
# make_login <login>: the second login, as the first one's equal. Login A is
# the Cluster's (managed.roles) and the binder's setup step.
make_login() {
  [ "$1" != "$role" ] || return 0
  sql 2>&1 <<EOF
$QUIET
DO \$do\$ BEGIN IF NOT EXISTS (SELECT FROM pg_catalog.pg_roles WHERE rolname = '$1') THEN CREATE ROLE "$1" NOLOGIN; END IF; END \$do\$;
DO \$do\$ DECLARE n int; BEGIN SELECT rolconnlimit INTO n FROM pg_catalog.pg_roles WHERE rolname = '$role'; EXECUTE format('ALTER ROLE "$1" WITH LOGIN INHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS CONNECTION LIMIT %s', n); END \$do\$;
GRANT "$role" TO "$1" WITH INHERIT TRUE, SET TRUE;
GRANT "$1" TO $MGMT WITH ADMIN OPTION, INHERIT FALSE, SET FALSE;
ALTER ROLE "$1" SET role TO '$setrole';
EOF
}
# reported <field>: what each other region's record says of role $n.
reported() { for p in $PEER_REGIONS; do tr ' ' '\n' < "$WORK_DIR/readers-$p" | awk -F= -v n="$n" -v f="$1" '$1 == n { print $f; exit }'; done; }
# pick: idle = the first login that no region's pods hold.
pick() {
  idle=""
  for x in "$role" "$second" "$third"; do
    [ "$x" != "$held" ] && [ "$x" != "$cur" ] || continue
    case " $away " in *" $x "*) continue ;; esac
    idle="$x"; return 0
  done
}
# look <login>: its state (set: it has a password), its sessions, when it was last seen.
look() {
  l_state="$(awk -F'|' -v x="$1" '$1 == x { print $2 }' "$WORK_DIR/logins")"
  sessions="$(awk -F'|' -v x="$1" '$1 == x { print $3 }' "$WORK_DIR/logins")"
  apps="$(awk -F'|' -v x="$1" '$1 == x { print $4 }' "$WORK_DIR/logins")"
  seen="$(mem "seen_$1")"; seen="${seen:-$NOW}"
}
# forget: this region's memory of a login it no longer changes.
forget() { for k in turn_to turn_at turn_word login "seen_$role" "seen_$second" "seen_$third"; do keep "$k" ""; done; }
# free <login>: no pod can still hold this login. Else HELD_STATE and HELD say why.
free() {
  if [ -n "$WAIT_REGIONS" ] && [ "$copied" = yes ]; then
    HELD_STATE=waiting-for-regions; HELD="region $WAIT_REGIONS reads copies of this login and forms no pair with this one yet"; return 1; fi
  if [ -z "$1" ]; then
    HELD_STATE=waiting-for-regions; HELD="the regions' pods hold three different logins (here $held, elsewhere $away), so none is free"; return 1; fi
  r="$(mem readers)"
  if [ -z "$r" ]; then
    HELD_STATE=reader-fixed-login; f="$(mem fixed)"
    if [ "$f" = "?" ]; then HELD="the SecretProviderClasses of namespace $cns could not be read"
    else HELD="SecretProviderClass $f of namespace $cns takes the password and not the user name; its chart must read both"; fi
    return 1; fi
  for p in $PEER_REGIONS; do
    v="$(tr ' ' '\n' < "$WORK_DIR/readers-$p" | awk -F= -v n="$n" '$1 == n { print $2; exit }')" || v=""
    case "$v" in ''|0|*[!0-9]*) HELD_STATE=reader-fixed-login; HELD="region $p has not reported that every reader there takes the user name with the password"; return 1 ;; esac
    [ "$v" -le "$r" ] || r="$v"
  done
  c="$changed"; [ "$c" -ge "$r" ] || c="$r"
  if [ $((c + HOLD)) -gt "$NOW" ]; then
    HELD_STATE=waiting; HELD="every pod has taken the login of the last change at $((c + HOLD)) at the latest"; return 1; fi
  look "$1"
  [ "$l_state" = set ] || return 0
  if [ $((seen + HOLD)) -gt "$NOW" ]; then
    HELD_STATE=former-login-in-use
    if [ "$sessions" != 0 ]; then HELD="$sessions session(s) still use the former login $1 ($apps)"; else HELD="the former login $1 counts as in use until $((seen + HOLD)), 2 hours after its last session or after this region began to watch it"; fi
    return 1; fi
  return 0
}
# turn <login> <state> <sentence>: the static role gets this login and a new
# password. The change is written down before the first step that changes
# anything, so a run that ends in the middle is finished by the next.
turn() {
  to="$1"
  o="$(printf '{"paths":["db/static-roles/%s"]}' "$n" | req POST "$BAO_ADDR/v1/sys/capabilities-self" -H "@$WORK_DIR/bao-auth" --data-binary @-)" || true
  if ! body "$o" | jq -e --arg p "db/static-roles/$n" '(.[$p] // []) as $c | ["create", "update", "delete"] - $c == []' >/dev/null 2>&1; then
    st "$n" waiting-for-store "a change is due, and OpenBao does not let this identity create, update and delete db/static-roles/$n; nothing was changed"; return 0; fi
  a="$(make_login "$to")" || { st "$n" error "login $to could not be made: $(errors "$a")"; BAD=1; return 0; }
  [ "$(mem turn_to)" = "$to" ] && [ -n "$(mem turn_at)" ] || keep turn_at "$NOW"
  keep turn_to "$to"; keep turn_word "$CHANGE_WORD"
  # Named before it begins: a run that is cut leaves this line.
  st "$n" change-unfinished "the change to login $to began at $(mem turn_at); ${held:+login $held stays valid, and }the next run goes on with it if this one is cut"
  save || die "writing ConfigMap $STATUS_NAME failed; nothing was changed"
  mine || { say "$n: this run took too long to begin a change; the next run does"; BAD=1; return 0; }
  if [ "$have" = yes ]; then
    o="$(bao DELETE "db/static-roles/$n" < /dev/null)" || true
    case "$(last "$o")" in 200|204) ;; *) st "$n" error "the change to login $to did not begin: removing db/static-roles/$n failed (HTTP $(last "$o")); login ${held:-$to} stays valid"; BAD=1; return 0 ;; esac
  fi
  jq -n --arg db "$CONN" --arg u "$to" --arg p "$KEEP" '{db_name: $db, username: $u, rotation_period: $p}' > "$WORK_DIR/role.json"
  for i in 1 2 3 4 5 6 7 8 9 10 11 12; do
    o="$(bao POST "db/static-roles/$n" "$WORK_DIR/role.json" < /dev/null)" || true
    case "$(last "$o")" in 200|204) break ;; esac
    if [ "$i" = 12 ] || ! mine; then
      st "$n" change-unfinished "the change to login $to began at $(mem turn_at) and OpenBao has not set its password (HTTP $(last "$o"): $(body "$o" | jq -r '(.errors // []) | join("; ")' 2>/dev/null | tr '\n\t' '  ' | cut -c1-200)); ${held:+login $held stays valid, and }the next run goes on with it"
      BAD=1; return 0
    fi
    sleep "$RETRY_PAUSE"
  done
  keep changed "$NOW"
  finished "$to" "$CHANGE_WORD"
  st "$n" "$2" "$3"
}
# finished <login> <word>: the memory after a change to this login.
finished() {
  keep turn_to ""; keep turn_at ""; keep turn_word ""; keep word "$2"; keep login "$1"; keep due ""
  [ -z "$held" ] || [ "$held" = "$1" ] || keep "seen_$held" "$NOW"
  keep retired ""
}

while read -r n role setrole cns sa db; do
  mine || { say "$n: this run took too long; the next run looks at it"; BAD=1; break; }
  second="${role}_b"; third="${role}_c"
  for x in "$role" "$second" "$third" "$setrole" "$db"; do ident "$x" || die "'$x' of $n is not a role or database name"; done
  copied=no; [ -z "$PEER_REGIONS" ] && [ "$cns" = "$DB_NAMESPACE" ] || copied=yes
  copy="$PAIR_NAME-db-copy-$(printf '%s' "$n" | sha256sum | cut -c1-10)"
  o="$(bao GET "db/static-roles/$n" < /dev/null)" || true
  case "$(last "$o")" in
    200) have=yes ;;
    404) have=no ;;
    *) st "$n" error "reading db/static-roles/$n failed (HTTP $(last "$o"))"; BAD=1; continue ;;
  esac
  cur="$(body "$o" | jq -r '.data.username // empty' 2>/dev/null)" || cur=""
  period="$(body "$o" | jq -r '.data.rotation_period // empty' 2>/dev/null)" || period=""
  L="$(epoch "$(body "$o" | jq -r '.data.last_vault_rotation // empty' 2>/dev/null)")"
  begun=""; [ -z "$(mem turn_to)" ] || begun="; a change to login $(mem turn_to) began at $(mem turn_at) and is not finished: the owner of the role finishes it, and the login the pods hold stays valid"
  if [ "$OWNER" = no ] && [ "$have" = no ]; then
    [ "$STATE" != not-owner ] || { begun=""; forget; }
    st "$n" "$STATE" "$WHY; this store holds no static role of it$begun"
    continue
  fi
  if [ "$STATE" = not-owner ]; then
    d="$(bao DELETE "db/static-roles/$n" < /dev/null)" || true
    case "$(last "$d")" in
      200|204) forget
               st "$n" "$STATE" "$WHY; the static role is removed from this store, which rotates it no more" ;;
      *) st "$n" error "$WHY, but removing db/static-roles/$n failed (HTTP $(last "$d"))"; BAD=1 ;;
    esac
    continue
  fi
  if [ "$have" = yes ]; then
    if [ "$cur" != "$role" ] && [ "$cur" != "$second" ] && [ "$cur" != "$third" ]; then
      st "$n" error "db/static-roles/$n holds login '$cur', which is none of $role, $second and $third; nothing was changed"; BAD=1; continue
    fi
    # An existing role: this write sets the timer and leaves the password alone.
    if [ "$period" != "$KEEP_SECONDS" ]; then
      jq -n --arg db "$CONN" --arg u "$cur" --arg p "$KEEP" '{db_name: $db, username: $u, rotation_period: $p}' > "$WORK_DIR/role.json"
      c="$(bao POST "db/static-roles/$n" "$WORK_DIR/role.json" < /dev/null)" || true
      case "$(last "$c")" in
        200|204) say "$n: OpenBao's own timer set to $KEEP" ;;
        *) st "$n" error "setting the timer of db/static-roles/$n failed (HTTP $(last "$c"))"; BAD=1; continue ;;
      esac
    fi
  fi
  if [ "$STATE" = regions-disagree ]; then
    st "$n" "$STATE" "$WHY; the static role stays in this store and its password is unchanged$begun"
    continue
  fi
  if [ "$have" = no ] && [ $((NOW - SINCE)) -lt "$SETTLE" ]; then
    st "$n" settling "every region names $SELF_REGION primary since $SINCE; this region takes the role over at $((SINCE + SETTLE)) at the earliest, once the former owner's copy writer and static role are gone"
    continue
  fi
  if [ -z "$POD" ]; then
    st "$n" waiting-for-primary "no primary instance of Cluster $DB_CLUSTER answers here; nothing is changed, and the login the pods hold stays valid$begun"
    continue
  fi

  # held: the login the pods hold. changed: since when.
  held="$(mem login)"; changed="$(mem changed)"; changed="${changed:-0}"; rm -f "$WORK_DIR/copy.json"
  [ "$have" = no ] || [ "$copied" = yes ] || { held="$cur"; changed="${L:-$NOW}"; }
  if [ "$copied" = yes ]; then
    o="$(bao GET "secret/data/openova/apps/$DB_NAMESPACE/db.static/$cns/$sa/$db" < /dev/null)" || true
    case "$(last "$o")" in
      200) body "$o" > "$WORK_DIR/copy.json"
           held="$(jq -r '.data.data.username // empty' "$WORK_DIR/copy.json" 2>/dev/null)" || held=""
           changed="$(epoch "$(jq -r '.data.metadata.created_time // empty' "$WORK_DIR/copy.json" 2>/dev/null)")"; changed="${changed:-$NOW}" ;;
      404) held="" ;;
      *) o="$(last "$o")"
         st "$n" waiting-for-store "the copy of this login could not be read (HTTP $o), so nothing is changed: which login the pods hold is not known$begun"
         [ "$o" = 403 ] || BAD=1
         continue ;;
    esac
    o=""
    if [ -n "$held" ] && [ "$held" != "$role" ] && [ "$held" != "$second" ] && [ "$held" != "$third" ]; then
      st "$n" error "the copy names login '$held', which is none of $role, $second and $third; nothing was changed"; BAD=1; continue
    fi
  fi
  # away: the logins the other regions' pods hold; idle: one that nobody holds.
  away="$(reported 3 | grep -v -x -e - | sort -u | tr '\n' ' ')" || away=""
  pick
  a="$(echo "SELECT l || '|' || coalesce((SELECT CASE WHEN rolpassword IS NULL OR NOT rolcanlogin THEN 'none' ELSE 'set' END FROM pg_catalog.pg_authid WHERE rolname = l), 'absent') || '|' || (SELECT count(*) || '|' || coalesce(left(regexp_replace(string_agg(DISTINCT application_name || ' ' || coalesce(host(client_addr), 'local'), ', '), '[^ -{}~]', '', 'g'), 120), '') FROM pg_catalog.pg_stat_activity WHERE usename = l) FROM unnest(ARRAY['$role', '$second', '$third']) l;" | sql 2>&1)" \
    || { st "$n" error "the sessions of the logins could not be read: $(errors "$a")"; BAD=1; continue; }
  printf '%s\n' "$a" > "$WORK_DIR/logins"
  [ "$(grep -c -E '^[a-z0-9_]+[|](set|none|absent)[|][0-9]+[|]' "$WORK_DIR/logins")" = 3 ] || { st "$n" error "the sessions of the logins could not be counted"; BAD=1; continue; }
  # A login this region has not watched yet counts as seen now.
  for x in "$role" "$second" "$third"; do look "$x"; [ "$l_state" = set ] && [ "$sessions" = 0 ] && [ -n "$(mem "seen_$x")" ] || keep "seen_$x" "$NOW"; done
  works=unknown; [ ! -f "$WORK_DIR/copy.json" ] || works="$(login_ok)"
  rm -f "$WORK_DIR/copy.json"

  if [ "$have" = no ]; then
    turn_at="$(mem turn_at)"; turn_to="$(mem turn_to)"
    if [ -z "$held" ] && [ -z "$PEER_REGIONS" ]; then
      st "$n" waiting "no login of it was ever made in this region: the Job openbao-db-bind makes the first one"
    elif [ -z "$held" ]; then
      turn "${idle:-$third}" taken-over "${SELF_REGION:+region $SELF_REGION: }login ${idle:-$third} got its first password from OpenBao"
    elif [ "$works" = refused ]; then
      turn "$held" repaired "PostgreSQL refuses login $held as $STORES show it, so nobody could log in with it: it got a new password, which PushSecret $copy writes into $STORES"
    elif [ -n "$turn_to" ] && [ "$turn_to" = "$idle" ] && [ "$turn_at" -gt "$SINCE" ] && [ "$turn_at" -ge "$changed" ]; then
      turn "$turn_to" rotated "the change to login $turn_to, begun at $turn_at, is finished; login $held stays valid until nobody has used it for 24 hours"
    elif free "$idle"; then
      turn "$idle" taken-over "region $SELF_REGION takes the role over with login $idle, whose new password PushSecret $copy writes into $STORES; login $held stays valid until nobody has used it for 24 hours"
    else
      st "$n" "$HELD_STATE" "region $SELF_REGION takes the role over, and waits: $HELD; login $held stays valid, and the next run looks again"
    fi
    continue
  fi
  if [ -z "$L" ]; then
    st "$n" error "OpenBao names no time of the last rotation of db/static-roles/$n"; BAD=1; continue
  fi
  # A change whose last answer was lost: OpenBao made it, this run notes it.
  if [ "$(mem turn_to)" = "$cur" ]; then finished "$cur" "$(mem turn_word)"; fi
  keep login "$cur"; keep changed "$changed"; keep turn_to ""; keep turn_at ""; keep turn_word ""
  [ "$held" = "$cur" ] || [ -n "$held" ] || held=none
  if [ "$copied" = yes ]; then
    ps="$(kubectl -n "$DB_NAMESPACE" get pushsecret "$copy" -o json < /dev/null 2>/dev/null)" || ps="{}"
    ready="$(printf '%s' "$ps" | jq -r '[.status.conditions[]? | select(.type == "Ready")][0].status // "Unknown"' 2>/dev/null)" || ready=Unknown
    msg="$(printf '%s' "$ps" | jq -r '[.status.conditions[]? | select(.type == "Ready")][0].message // "no status yet"' 2>/dev/null | cut -c1-200)" || msg="no status yet"
    R="$(epoch "$(printf '%s' "$ps" | jq -r '.status.refreshTime // empty' 2>/dev/null)")"
    if [ "$held" != "$cur" ] || [ "$ready" != True ] || [ -z "$R" ] || [ "$R" -le "$L" ]; then
      st "$n" copy-pending "$STORES do not show the password set at $L (login $cur) yet (PushSecret $copy, Ready $ready: $msg); the pods hold login $held, which stays valid, and no change starts before they do"
      continue
    fi
    if [ "$works" = refused ]; then
      a="$(make_login "$cur")" || { st "$n" error "login $cur could not be made again: $(errors "$a")"; BAD=1; continue; }
      r="$(bao POST "db/rotate-role/$n" < /dev/null)" || true
      case "$(last "$r")" in
        200|204) st "$n" repaired "PostgreSQL refused login $cur as $STORES show it, so nobody could log in with it: it got a new password, which PushSecret $copy writes into $STORES" ;;
        *) st "$n" error "PostgreSQL refuses login $cur as $STORES show it, and setting a new password failed (HTTP $(last "$r"))"; BAD=1 ;;
      esac
      continue
    fi
  fi
  due=""
  [ $((NOW - L)) -lt "$ROTATE_EVERY" ] || due="30 days have passed since the last change"
  [ -z "$CHANGE_WORD" ] || [ "$CHANGE_WORD" = "$(mem word)" ] || due="an administrator asked for it (dbPasswordChange)"
  if [ -n "$due" ]; then
    [ -n "$(mem due)" ] || keep due "$NOW"
    asked="$(mem due)"
    if free "$idle"; then
      if [ "$copied" = yes ]; then where="which PushSecret $copy writes into $STORES"; else where="which the pods read from OpenBao"; fi
      turn "$idle" rotated "$due: login $idle got a new password, $where; login $cur stays valid until nobody has used it for 24 hours"
    else
      st "$n" "$HELD_STATE" "a change is due since $asked ($due) and waits: $HELD; login $cur stays valid, and the next run looks again"
    fi
    continue
  fi
  keep due ""
  tail=""
  for x in "$role" "$second" "$third"; do
    [ "$x" != "$cur" ] && [ "$x" != "$held" ] || continue
    look "$x"; [ "$l_state" = set ] || continue
    case " $away " in *" $x "*) tail="$tail; login $x stays valid, the pods of another region hold it"; continue ;; esac
    if free "$x" && [ $((seen + RETIRE_AFTER)) -le "$NOW" ] && [ $((changed + RETIRE_AFTER)) -le "$NOW" ]; then
      a="$(printf '%s\n' "$QUIET ALTER ROLE \"$x\" PASSWORD NULL;" | sql 2>&1)" || { st "$n" error "the former login $x could not be retired: $(errors "$a")"; BAD=1; continue 2; }
      keep retired "$NOW"; tail="$tail; the former login $x is retired since $NOW"
    else tail="$tail; the former login $x stays valid until nobody has used it for 24 hours"; fi
  done
  [ -n "$tail" ] || [ -z "$(mem retired)" ] || tail="; the former login is retired since $(mem retired)"
  st "$n" current "$STORES and the database hold login $cur with the password set at $L; the next change is due at $((L + ROTATE_EVERY))$tail"
done < "$WORK_DIR/static"

LOCK=""
save || die "writing ConfigMap $STATUS_NAME failed"
[ "$BAD" = 0 ] || die "a call failed; the status names it"
say "done"
{{- end -}}
