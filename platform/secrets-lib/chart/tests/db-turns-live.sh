#!/usr/bin/env bash
# secrets-lib — a changed database password refuses nobody (SOV-664): the
# rendered rotator and binder scripts against a REAL PostgreSQL 16 and two REAL
# OpenBao servers (region a, region b), while stand-ins of pods open one new
# connection after the other with the user name and password they hold.
#
# The stand-ins: a pod holds one pair and takes a new one only when the test
# says so (the CSI driver's poll, up to an hour later); External Secrets
# (`eso`) copies a login into the stores as the rendered PushSecret says; the
# API (kubectl) answers from files and runs psql in the one PostgreSQL, which
# is the database of both regions after a replication that lost nothing; the
# clock (date) can be moved forward. OpenBao gives the rotator the rendered
# policy db-binder of bp-openbao, nothing more.
#
#   L0  the probe itself: a password set in place, as OpenBao's own rotation
#       does it, is seen as refused connections;
#   L1  first install: the first login, every pod of both regions logs in;
#   L1b the 30 days of a password are over: the change refuses nobody (a
#       rotator that sets the password of the one login in place fails here);
#   L2  an administrator asks for a change (dbPasswordChange): it waits while a
#       pod may not have the login of the last one yet, then the other login
#       gets a new password; pods that hold the former pair for an hour and
#       pods that take the new one log in; the word is carried out once;
#   L3  24 hours later the former login is retired and its pair is refused;
#   L4  a session still holds the former login: no change; after it, a change;
#   L5  a run is killed after each step that changes something, two runs start
#       at once, and OpenBao is away in the middle: the next run finishes the
#       change, and a run that cannot says so (change-unfinished, exit 1);
#   L6  the primary moves to region b in the middle of a change, before any
#       store names the new login: region b finishes, both stores end equal;
#   L7  the primary moves back after only ONE store got the new login: pods of
#       the two regions hold different logins, both stay valid, a third login
#       takes over, both stores end equal;
#   L8  a region was lost before its last change reached the database: the
#       login the stores show is refused, and gets a new password at once;
#   L9  a reader of ANY chart that takes the password without the user name
#       stops every change, and the status names it; so does a region that has
#       not reported its readers;
#   L10 one region whose pods read OpenBao itself, upgraded from a release with
#       one login (timer 720h): the upgrade sets no password and a change
#       afterwards refuses nobody; a second run of the binder changes nothing.
# In L1 to L7, L9 and L10 not one connection is refused.
#
# PostgreSQL: initdb and postgres of the PATH (version 16, not as root), else
# the platform's image by docker. Without both the test fails; it never skips.
# Tools: bash, helm, yq v4.44.3, jq, curl, tar. bao: BAO_BIN, else the release
# tarball of OPENBAO_VERSION is downloaded into the temporary directory.
set -euo pipefail
export LC_ALL=C

LIB="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
ROOT="$(cd "$(dirname "$0")/../../../.." && pwd)"
OB="$ROOT/platform/openbao/chart"
OPENBAO_VERSION="${OPENBAO_VERSION:-2.7.2}"
# The platform's PostgreSQL image (instance.pgVersion of platform/postgres), pinned by digest (PostgreSQL 16.15).
PG_IMAGE="${PG_IMAGE:-ghcr.io/cloudnative-pg/postgresql@sha256:34cd4159d07b3410a1b29da35072e2e927a0905e717a61afa3814624a2e8859a}"
TMP="$(mktemp -d)"
PIDS=(); PGC=""
cleanup() {
  rm -f "$TMP/open"
  for p in "${PIDS[@]:-}"; do [ -z "$p" ] || kill "$p" 2>/dev/null || true; done
  [ -z "$PGC" ] || docker rm -f "$PGC" >/dev/null 2>&1 || true
  wait 2>/dev/null || true
  rm -rf "$TMP"
}
trap cleanup EXIT
FAIL=0
pass() { echo "  PASS  $1"; }
fail() { echo "  FAIL  $1"; FAIL=1; }
die() { echo "FATAL: $1"; for f in "$TMP"/*.log; do [ -f "$f" ] || continue; echo "--- $f"; tail -15 "$f"; done; exit 1; }
for t in helm yq jq curl tar; do command -v "$t" >/dev/null || die "$t required"; done

# ── PostgreSQL 16, every login over the network by password ──────────────
mkdir -p "$TMP/bin" "$TMP/stub" "$TMP/pod" "$TMP/s"
cat > "$TMP/pg-start" <<'EOF'
set -e
bin="$(ls -d /usr/lib/postgresql/*/bin 2>/dev/null | sort -V | tail -1)"; PATH="$PATH${bin:+:$bin}"
initdb -D "$1/data" -U postgres --auth=trust --encoding=UTF8 --no-locale >/dev/null
printf 'local all postgres trust\nhost all all 127.0.0.1/32 scram-sha-256\n' > "$1/data/pg_hba.conf"
exec postgres -D "$1/data" -c listen_addresses=127.0.0.1 -c "port=$2" -c "unix_socket_directories=$1" -c fsync=off -c password_encryption=scram-sha-256
EOF
if command -v initdb >/dev/null && command -v postgres >/dev/null && [ "$(id -u)" != 0 ]; then
  PGDIR="$TMP/pg"; mkdir -p "$PGDIR"
elif command -v docker >/dev/null; then
  docker pull --quiet "$PG_IMAGE" >/dev/null || die "the PostgreSQL image could not be pulled"
  PGDIR=/tmp; PGC="db-turns-live-$$-$RANDOM"
else die "no PostgreSQL: neither initdb and postgres (not as root) nor docker"; fi
pgrun() { # pgrun <command...>: in the instance, its socket and port in the environment.
  if [ -n "$PGC" ]; then docker exec -i -e PGHOST="$PGDIR" -e PGPORT="$PGP" "$PGC" "$@"
  else PGHOST="$PGDIR" PGPORT="$PGP" "$@"; fi
}
for _ in 1 2 3 4 5; do
  PGP=$((20000 + RANDOM % 10000)); up=no
  if [ -n "$PGC" ]; then docker rm -f "$PGC" >/dev/null 2>&1 || true; docker run -d --name "$PGC" --network host --entrypoint bash "$PG_IMAGE" -c "$(cat "$TMP/pg-start")" pg "$PGDIR" "$PGP" > /dev/null
  else rm -rf "$PGDIR/data"; bash "$TMP/pg-start" "$PGDIR" "$PGP" > "$TMP/pg.log" 2>&1 & PIDS+=("$!"); fi
  for _ in $(seq 60); do
    if [ "$(pgrun psql -X -U postgres -d postgres -t -A -c 'SELECT 1' 2>/dev/null || true)" = 1 ]; then up=yes; break; fi
    sleep 0.5
  done
  [ "$up" = no ] || break
done
[ "$up" = yes ] || die "PostgreSQL did not start"
su_sql() { pgrun psql -X -q -v ON_ERROR_STOP=1 -U postgres -d "${1:-postgres}" -t -A; }
case "$(echo 'SHOW server_version_num' | su_sql)" in 16*) ;; *) die "PostgreSQL 16 required" ;; esac
# login <user> <password> <database>: one NEW connection; prints the role its session works as.
login() { pgrun env PGPASSWORD="$2" psql -X -w -h 127.0.0.1 -U "$1" -d "$3" -t -A -c 'SELECT current_user' 2>&1; }

# ── two OpenBao servers ───────────────────────────────────────────────────
if [ -n "${BAO_BIN:-}" ]; then ln -s "$BAO_BIN" "$TMP/bin/bao"
else
  url="https://github.com/openbao/openbao/releases/download/v${OPENBAO_VERSION}/openbao_${OPENBAO_VERSION}_linux_amd64.tar.gz"
  curl -sSfL --retry 3 --max-time 300 -o "$TMP/bao.tgz" "$url" || die "downloading $url failed"
  tar -xzf "$TMP/bao.tgz" -C "$TMP/bin" bao || die "the tarball holds no bao"
fi
# The port is the kernel's choice; the server's log names it (see birth-live.sh).
devserver() {
  local pid port log="$TMP/bao-$1.log"
  mkdir -p "$TMP/home-$1"
  TZ=UTC HOME="$TMP/home-$1" BAO_TOKEN_PATH="$TMP/home-$1/token" "$TMP/bin/bao" server -dev -dev-root-token-id=root -dev-listen-address=127.0.0.1:0 > "$log" 2>&1 & pid=$!; PIDS+=("$pid")
  for _ in $(seq 120); do
    kill -0 "$pid" 2>/dev/null || die "the OpenBao server $1 ended"
    port="$(sed -n 's/^ *Listener 1: tcp (addr: "127\.0\.0\.1:0", cluster address: "127\.0\.0\.1:\([0-9]*\)".*/\1/p' "$log")"
    if [ -n "$port" ]; then URL="http://127.0.0.1:$((port - 1))"; ! curl -s -o /dev/null --max-time 5 "$URL/v1/sys/health" || return 0; fi
    sleep 0.5
  done
  die "the OpenBao server $1 did not come up"
}
declare -A ADDR
devserver a; ADDR[a]="$URL"
devserver b; ADDR[b]="$URL"
root() { local r=$1 m=$2 p=$3; shift 3; curl -sS --max-time 20 -H 'X-Vault-Token: root' -X "$m" "$@" "${ADDR[$r]}/v1/$p"; }
(cd "$OB" && { ls charts/*.tgz >/dev/null 2>&1 || helm dependency build >/dev/null; }) || die "helm dependency build of bp-openbao failed"
helm template openbao "$OB" --namespace openbao --show-only templates/config-reconciler.yaml > "$TMP/ob.yaml"
pol="$(grep -E '^  sys\.policies\.acl\.db-binder\.json: "' "$TMP/ob.yaml" | sed 's/^[^:]*: //' | jq -r . | jq -r .policy | sed -E 's/\{\{identity\.[^}]*\}\}/acme/g')"
case "$pol" in *'path "db/static-roles/acme.*"'*) ;; *) die "bp-openbao renders no policy db-binder" ;; esac
for r in a b; do
  root $r POST sys/mounts/db -d '{"type":"database"}' >/dev/null
  jq -n --arg p "$pol" '{policy: $p}' | root $r PUT sys/policies/acl/db-binder -d @- >/dev/null
done

# ── the stand-ins of the programs in the rotator's image ──────────────────
export REAL_CURL REAL_DATE T="$TMP" PGC PGDIR PGP
REAL_CURL="$(command -v curl)"; REAL_DATE="$(command -v date)"
echo 0 > "$TMP/offset"; echo "0 0" > "$TMP/clock"
# OpenBao's times are real ones; `shifted` moves each to what the test's clock said then.
cat > "$TMP/shifted.jq" <<'EOF'
def shifted: capture("^(?<d>[0-9-]+T[0-9:]+)") | (.d + "Z" | fromdateiso8601) as $t
  | $t + ([$clock | split("\n")[] | select(. != "") | split(" ") | map(tonumber) | select(.[0] <= $t) | .[1]] | last) | todate;
if (.data.metadata.created_time? // "") != "" then .data.metadata.created_time |= shifted else . end
| if (.data.last_vault_rotation? // "") != "" then .data.last_vault_rotation |= shifted else . end
EOF
cat > "$TMP/stub/date" <<'EOF'
#!/usr/bin/env bash
if [ "$*" = +%s ]; then echo $(($("$REAL_DATE" +%s) + $(cat "$T/offset"))); else exec "$REAL_DATE" "$@"; fi
EOF
# curl: signs in as role db-binder, sends the connection to the test's
# PostgreSQL, and does what FAULT says: kill-after-delete, kill-after-create
# (the pod ends there) or away (the store answers no more after the DELETE).
cat > "$TMP/stub/curl" <<'EOF'
#!/usr/bin/env bash
set -u
m=GET; url=""; file=""; prev=""; args=()
for a in "$@"; do
  case "$prev" in -X) m="$a" ;; --data-binary) file="$a" ;; esac
  case "$a" in http://*) url="$a" ;; esac
  prev="$a"; args+=("$a")
done
case "$url" in
  */v1/auth/kubernetes/login)
    cat > /dev/null
    t="$("$REAL_CURL" -sS -H 'X-Vault-Token: root' -X POST -d '{"policies":["db-binder"],"ttl":"15m"}' "$BAO_ADDR/v1/auth/token/create")"
    printf '%s\n200' "$t"; exit 0 ;;
  */v1/db/config/*)
    if [ "$m" = POST ]; then
      jq --arg u "postgresql://{{username}}:{{password}}@127.0.0.1:$PGP/postgres?sslmode=disable" '.connection_url = $u' "${file#@}" > "${file#@}.to" && mv "${file#@}.to" "${file#@}"
    fi ;;
esac
if [ "${FAULT:-}" = away ] && [ -f "$T/away" ]; then echo "curl: (7) Failed to connect" >&2; exit 7; fi
out="$("$REAL_CURL" "${args[@]}")"; rc=$?
if [ "$m" = GET ]; then
  b="$(printf '%s\n' "$out" | sed '$d')"
  if s="$(printf '%s' "$b" | jq -c --rawfile clock "$T/clock" -f "$T/shifted.jq" 2>/dev/null)" && [ -n "$s" ]; then b="$s"; fi
  out="$b
${out##*
}"
fi
printf '%s' "$out"
case "$FAULT $m $url" in
  "away DELETE "*/v1/db/static-roles/*) : > "$T/away" ;;
  "kill-after-delete DELETE "*/v1/db/static-roles/*|"kill-after-create POST "*/v1/db/static-roles/*) kill -9 "$(cat "$T/run.pid")" ;;
esac
exit $rc
EOF
cat > "$TMP/stub/kubectl" <<'EOF'
#!/usr/bin/env bash
set -u
[ "$1" != -n ] || shift 2
S="$T/s/$REGION.$DB"
case "$1 ${2:-}" in
  "get configmap") [ ! -f "$S.cm" ] || cat "$S.cm" ;;
  # As the API: an apply that names a resourceVersion is refused when the object has another.
  "create configmap") exec 9> "$S.lock"; flock 9; [ ! -f "$S.cm" ] || exit 1; echo '{"metadata": {"resourceVersion": "1"}}' > "$S.cm" ;;
  "apply --server-side") f=""; p=""; for a in "$@"; do [ "$p" != -f ] || f="$a"; p="$a"; done
    exec 9> "$S.lock"; flock 9; v=0; [ ! -f "$S.cm" ] || v="$(jq -r .metadata.resourceVersion "$S.cm")"
    [ "$(jq -r --arg v "$v" '.metadata.resourceVersion // $v' "$f")" = "$v" ] || { echo "error: the object has been modified" >&2; exit 1; }
    jq --arg v $((v + 1)) '.metadata.resourceVersion = $v' "$f" > "$S.cm.new"; mv "$S.cm.new" "$S.cm"; printf '%s' $((v + 1)) ;;
  "get secretproviderclasses.secrets-store.csi.x-k8s.io") cat "$T/spc.json" ;;
  "patch fakes.generators.external-secrets.io") f=""; p=""; for a in "$@"; do [ "$p" != --patch-file ] || f="$a"; p="$a"; done; jq -r .spec.data.readers "$f" > "$S.readers" ;;
  "get pushsecret") [ -f "$S.ps" ] && cat "$S.ps" ;;
  "get pods") [ "$(cat "$T/primary")" != "$REGION" ] && [ "$REGION" != one ] || printf 'app-db-1' ;;
  "exec -i") shift 6
    if [ -n "$PGC" ]; then exec docker exec -i -e PGHOST="$PGDIR" -e PGPORT="$PGP" "$PGC" "$@"; else PGHOST="$PGDIR" PGPORT="$PGP" exec "$@"; fi ;;
  *) echo "kubectl stand-in: $*" >&2; exit 1 ;;
esac
EOF
chmod +x "$TMP"/stub/*

# ── the fixture chart: one static entry ───────────────────────────────────
FX="$TMP/fx"; mkdir -p "$FX/templates"
printf 'apiVersion: v2\nname: fx\nversion: 0.1.0\ndependencies:\n  - name: secrets-lib\n    version: 0.1.0\n    repository: "file://%s"\n' "$LIB" > "$FX/Chart.yaml"
cat > "$FX/templates/all.yaml" <<'EOF'
{{- include "openova.dbBinder" (dict "ctx" . "cluster" "app-db" "static" .Values.static "regions" .Values.regions) }}
EOF
echo 'static: [{serviceAccount: app, database: appdb, role: app_user, setRole: appdb_owner}]' > "$FX/values.yaml"
helm dependency build "$FX" >/dev/null
# shape <name> <helm args>: the scripts, the roles and the rotator's environment of one render.
shape() {
  local d="$TMP/r/$1" f="$TMP/r/$1.yaml"; shift; mkdir -p "$d/roles"
  helm template fx "$FX" --namespace acme "$@" > "$f"
  yq e 'select(.kind == "ConfigMap" and .data["rotate.sh"] != null) | .data["rotate.sh"]' "$f" | grep -v -x -e --- > "$d/rotate.sh" || true
  yq e 'select(.kind == "ConfigMap" and .data["bind.sh"] != null) | .data["bind.sh"]' "$f" | grep -v -x -e --- > "$d/bind.sh" || true
  yq e -o json 'select(.metadata.name == "app-db-openbao-db-roles" and .kind == "ConfigMap") | .data' "$f" | jq -r 'to_entries[] | .key + " " + .value' | while read -r k v; do printf '%s' "$v" > "$d/roles/$k"; done
  yq e -o json 'select(.kind == "CronJob") | .spec.jobTemplate.spec.template.spec.containers[0].env' "$f" | jq -r 'select(. != null) | .[] | .name + "=" + (.value | @sh)' > "$d/env"
}
for p in a b; do for r in a b; do
  o=b; [ "$r" = a ] || o=a
  shape "$r-$p" --set-json "regions={\"name\":\"app\",\"self\":\"$r\",\"primary\":\"$p\",\"peers\":[\"$o\"]}"
done; done
shape one
shape word --set openova.secrets.dbPasswordChange=2027-01-02
mkdir -p "$TMP/kube"; echo jwt > "$TMP/jwt"; : > "$TMP/kube/ca.crt"; echo token > "$TMP/kube/token"

# run <rotate|bind> <region|one> [fault]: one run of the pod, its exit code in RC, its log in $TMP/last.log.
WORD=""; RC=0; DB=app
run() {
  local what=$1 r=$2 shape w; shape="$r-$(cat "$TMP/primary")"; [ "$r" != one ] || shape=one
  [ -s "$TMP/r/$shape/$what.sh" ] || die "the render of $shape holds no $what.sh"
  w="$(mktemp -d "$TMP/work.XXXXXX")"; RC=0
  { (
    set -a; . "$TMP/r/$shape/env"; set +a
    export PATH="$TMP/stub:$PATH" REGION="$r" DB FAULT="${3:-}" WORK_DIR="$w" ROLES_DIR="$TMP/r/$shape/roles" JWT_FILE="$TMP/jwt" KUBE_DIR="$TMP/kube" \
      BAO_ADDR="${ADDR[$([ "$r" = one ] && echo a || echo "$r")]}" CHANGE_WORD="$WORD" RETRY_PAUSE=0 DB_NAMESPACE=acme DB_CLUSTER=app-db \
      BAO_CACERT=/dev/null BAO_K8S_AUTH_PATH=kubernetes BAO_ROLE=db-binder KUBE_API=http://x
    sh -c 'echo $$ > "$1"; exec sh "$2"' sh "$TMP/run.pid" "$TMP/r/$shape/$what.sh"
  ) > "$TMP/last.log" 2>&1 || RC=$?; } 2>/dev/null
  rm -rf "$w"
  cat "$TMP/last.log" >> "$TMP/all.log"
}
state() { jq -r '.data["acme.app.appdb"] // ""' "$TMP/s/$1.$DB.cm" 2>/dev/null | cut -d' ' -f1; }
line() { jq -r '.data["acme.app.appdb"] // ""' "$TMP/s/$1.$DB.cm"; }
skip_ahead() {
  local o=$(($(cat "$TMP/offset") + $1)); sleep 1.1
  echo "$("$REAL_DATE" +%s) $o" >> "$TMP/clock"; echo "$o" > "$TMP/offset"
}
# later <seconds>: the clock goes on, and the region without the primary has reported meanwhile.
later() { local r=b; [ "$(cat "$TMP/primary")" = a ] || r=a; skip_ahead "$1"; eso a; eso b; run rotate $r; eso a; eso b; }

# ── External Secrets ──────────────────────────────────────────────────────
COPY=secret/data/openova/apps/acme/db.static/acme/app/appdb
put() { # put <store> <path> <json>: a new version only where the content differs.
  [ "$(root "$1" GET "$2" | jq -S -c '.data.data // {}')" = "$(printf '%s' "$3" | jq -S -c .)" ] || printf '%s' "$3" | jq '{data: .}' | root "$1" POST "$2" -d @- >/dev/null
}
# eso <region> [stores]: one refresh of that region's PushSecrets.
eso() {
  local r=$1 to="${2:-a b}" s j ok=True
  for s in $to; do
    put "$s" "secret/data/openova/apps/acme/db.regions/app/$r" "{\"primary\":\"$(cat "$TMP/primary")\"}"
    [ ! -f "$TMP/s/$r.$DB.readers" ] || put "$s" "secret/data/openova/apps/acme/db.regions/app/$r/readers" "$(jq -R '{readers: .}' "$TMP/s/$r.$DB.readers")"
  done
  [ "$(cat "$TMP/primary")" = "$r" ] || { rm -f "$TMP/s/$r.$DB.ps"; return 0; }
  j="$(root "$r" GET db/static-creds/acme.app.appdb | jq -c 'select(.data != null) | {username: .data.username, password: .data.password}')"
  if [ -n "$j" ]; then for s in $to; do put "$s" "$COPY" "$j"; done; [ "$to" = "a b" ] || ok=False; else ok=False; fi
  jq -n --arg ok "$ok" --arg t "$("$REAL_DATE" -u -d "@$(PATH="$TMP/stub:$PATH" date +%s)" +%Y-%m-%dT%H:%M:%SZ)" '{status: {refreshTime: $t, conditions: [{type: "Ready", status: $ok, message: "stand-in"}]}}' > "$TMP/s/$r.$DB.ps"
}
# round: what ten minutes do in both regions: External Secrets, both rotators (region a, then b), External Secrets.
round() { eso a; eso b; run rotate a "${1:-}"; run rotate b "${2:-}"; sleep 1.1; eso a; eso b; }

# ── the pods ──────────────────────────────────────────────────────────────
# take <pod> <region|direct>: the CSI driver's poll: both files of one pair.
take() {
  local j
  if [ "$2" = direct ]; then j="$(root a GET db/static-creds/acme.app.appdb | jq -r '.data | .username + " " + .password')"
  else j="$(root "$2" GET "$COPY" | jq -r '.data.data | .username + " " + .password')"; fi
  printf '%s\n' "$j" > "$TMP/pod/$1.new"; mv "$TMP/pod/$1.new" "$TMP/pod/$1"
}
polls() { take a1 a; sleep 0.3; take b1 b; sleep 0.3; take a2 a; }
who() { cut -d' ' -f1 "$TMP/pod/$1"; }
# open <pod>...: each opens new connections without a pause until `closed`.
open() {
  local x; : > "$TMP/open"; rm -f "$TMP"/tries.*; OPEN=()
  for x in "$@"; do
    ( while [ -f "$TMP/open" ]; do
        read -r u p < "$TMP/pod/$x"; o="$(login "$u" "$p" "$DBNAME")" || true
        if [ "$o" = appdb_owner ]; then echo ok; else echo "refused $x $u: $(printf '%s' "$o" | tr '\n' ' ')"; fi
      done > "$TMP/tries.$x" ) & OPEN+=("$!"); PIDS+=("$!")
  done
}
# closed <what>: ends them; passes when every pod tried and none was refused.
closed() {
  local n r f p
  sleep 0.5; rm -f "$TMP/open"; for p in "${OPEN[@]}"; do wait "$p" 2>/dev/null || true; done
  n="$(cat "$TMP"/tries.* | grep -c -x ok || true)"; r="$(cat "$TMP"/tries.* | grep -v -x ok | sed -n 1,2p || true)"
  for f in "$TMP"/tries.*; do [ -s "$f" ] || r="a pod opened no connection"; done
  REFUSED="$(cat "$TMP"/tries.* | grep -c '^refused' || true)"
  if [ -z "$r" ] && [ "$n" -gt 0 ]; then pass "$1: $n new connections, none refused"; else fail "$1: $REFUSED of $((n + REFUSED)) new connections refused: $r"; fi
}
want() { if [ "$2" = "$3" ]; then pass "$1"; else fail "$1: '$2', want '$3' ($(tail -3 "$TMP/last.log" | tr '\n' ';'))"; fi; }
equal() { # equal <what>: both stores hold one pair, and it logs in.
  local a b; a="$(root a GET "$COPY" | jq -S -c .data.data)"; b="$(root b GET "$COPY" | jq -S -c .data.data)"
  if [ "$a" = "$b" ] && [ "$(login "$(jq -r .username <<< "$a")" "$(jq -r .password <<< "$a")" appdb)" = appdb_owner ]; then pass "$1: both stores hold the same login, and it logs in"
  else fail "$1: the stores differ or their login is refused"; fi
}

# ── the database as CloudNativePG leaves it: login A without a password ───
su_sql <<'EOF'
CREATE ROLE appdb_owner NOLOGIN;
CREATE ROLE app_user LOGIN INHERIT IN ROLE appdb_owner;
CREATE DATABASE appdb OWNER appdb_owner;
EOF
DBNAME=appdb
echo a > "$TMP/primary"
spc() { jq -n --arg p "$1" '{items: [{metadata: {name: "app-db"}, spec: {parameters: {objects: $p}}}]}' > "$TMP/spc.json"; }
BOTH="$(printf -- '- objectName: username\n  secretPath: secret/data/openova/apps/acme/db.static/acme/app/appdb\n  secretKey: username\n- objectName: password\n  secretPath: secret/data/openova/apps/acme/db.static/acme/app/appdb\n  secretKey: password\n')"
spc "$BOTH"

echo "secrets-lib: a changed database password refuses nobody"
if [ "$(yq e 'select(.kind == "CronJob") | .spec.jobTemplate.spec.template.spec.containers[0].env[] | select(.name == "CHANGE_WORD") | .value' "$TMP/r/word.yaml" | grep -v -x -e ---)" = 2027-01-02 ]; then pass "L2 openova.secrets.dbPasswordChange reaches the rotator"; else fail "L2 the word does not reach the rotator"; fi

# L1
run bind a; [ "$RC" = 0 ] || die "the binder failed"
eso a; eso b; run rotate b; eso b; run rotate a; want "L1 a view that is not 900 s old: no login yet" "$(state a)" settling
skip_ahead 1000
round; want "L1 first install: region a takes the role" "$(state a)" taken-over
want "L1 region b owns nothing" "$(state b)" not-owner
round
for x in a1 a2; do take $x a; done; take b1 b
want "L1 the first login is the Cluster's own" "$(who a1)" app_user
open a1 a2 b1; sleep 1; closed "L1 both regions log in"

# L0
open a1 a2 b1; root a POST db/rotate-role/acme.app.appdb >/dev/null; sleep 1
( closed probe ) > "$TMP/probe.txt"
if grep -q 'FAIL.*[1-9][0-9]* of .*password authentication failed' "$TMP/probe.txt"; then pass "L0 a password set in place is seen: $(sed 's/^.*probe: //; s/:.*//' "$TMP/probe.txt")"; else fail "L0 the probe does not see a refused login: $(cat "$TMP/probe.txt")"; fi
sleep 1.1; eso a; for x in a1 a2; do take $x a; done; take b1 b

# L1b
polls; was="$(cat "$TMP/pod/a1")"; open a1 a2 b1; later 2700000; round; round; sleep 1; polls
closed "L1b 31 days later the password is changed"
if [ "$(cat "$TMP/pod/a1")" != "$was" ]; then pass "L1b the pods hold another password than before"; else fail "L1b the password was not changed"; fi
equal L1b

# L2
WORD=w1
open a1 a2 b1
round; want "L2 the change waits for the pods of the last one" "$(state a)" waiting
later 7300; round
want "L2 then it is made" "$(state a)" rotated
sleep 1; want "L2 the pods still hold the former login" "$(who a1)$(who b1)" app_user_bapp_user_b
take a1 a; sleep 1; take b1 b; sleep 1; take a2 a
want "L2 and take the other one" "$(who a1) $(who a2) $(who b1)" "app_user app_user app_user"
round; want "L2 a word is carried out once" "$(state a)" current
closed "L2 an administrator changes the password"
equal L2

# L3
OLD="$(su_sql <<< "SELECT rolpassword IS NOT NULL FROM pg_authid WHERE rolname = 'app_user_b'")"
open a1 b1; later 90000; round; round; closed "L3 a day later"
want "L3 the former login was valid until then, and is retired" "$OLD $(su_sql <<< "SELECT rolpassword IS NULL FROM pg_authid WHERE rolname = 'app_user_b'")" "t t"

# L4
WORD=w2; read -r u p < "$TMP/pod/a1"; cp "$TMP/pod/a1" "$TMP/pod/old"
open a1 a2 b1; round; want "L4 the next change" "$(state a)" rotated; for x in a1 a2; do take $x a; done; take b1 b
WORD=w3
( pgrun env PGPASSWORD="$p" PGAPPNAME=late psql -X -w -h 127.0.0.1 -U "$u" -d appdb -c 'SELECT pg_sleep(600)' >/dev/null 2>&1 || true ) & PIDS+=("$!")
sleep 1; later 7300; round
want "L4 a session holds the former login: no change" "$(state a)" former-login-in-use
case "$(line a)" in *"a change is due since"*"(late "*) pass "L4 the status names the session and since when the change waits" ;; *) fail "L4 the status: $(line a)" ;; esac
su_sql <<< "SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity WHERE application_name = 'late'" >/dev/null
round; want "L4 it may come back: still none" "$(state a)" former-login-in-use
later 7300; round; want "L4 two hours after its last session" "$(state a)" rotated
closed "L4 a pod that holds the former login"
for x in a1 a2; do take $x a; done; take b1 b

# L5
n=4
for f in kill-after-delete kill-after-create; do
  WORD=w$n; n=$((n + 1)); later 7300; round
  skip_ahead 100
  open a1 a2 b1
  case "$(state a)" in rotated) for x in a1 a2; do take $x a; done; take b1 b; WORD=w$n; n=$((n + 1)); later 7300 ;; esac
  eso a; eso b; run rotate b; eso b; run rotate a $f; want "L5 $f: the run is gone" "$RC" 137
  want "L5 $f: the status names it" "$(state a)" change-unfinished
  run rotate a; want "L5 $f: a run at once leaves the cut one's lock alone" "$RC $(state a)" "0 change-unfinished"
  skip_ahead 600; eso a; round; round
  want "L5 $f: the next run finished it" "$(state a)" current
  take a1 a; sleep 0.5; take b1 b; take a2 a
  closed "L5 $f"; equal "L5 $f"
done
WORD=w20; later 7300; eso a; eso b; run rotate b; eso b
open a1 a2 b1; rm -f "$TMP/away"; run rotate a away
want "L5 OpenBao is away in the middle: the run fails" "$RC" 1
want "L5 and says what is not finished" "$(state a)" change-unfinished
rm -f "$TMP/away"; sleep 1.1; eso a; round; round; want "L5 finished once it is back" "$(state a)" current
take a1 a; take b1 b; take a2 a; closed "L5 the store away"; equal "L5 the store away"
WORD=w21; later 7300; eso a; eso b
open a1 a2 b1; ( run rotate a ) & q=$!; run rotate a; wait "$q" || true; sleep 1.1; eso a; eso b; take a1 a; round; take b1 b; take a2 a; closed "L5 two runs at once"; equal "L5 two runs at once"

# L6
move() { echo "$1" > "$TMP/primary"; run bind "$1"; [ "$RC" = 0 ] || die "the binder of region $1 failed"; }
WORD=w30; later 7300; eso a; eso b; run rotate b; eso b
before="$(who a1)"
open a1 a2 b1; run rotate a kill-after-create; want "L6 the change is cut" "$RC" 137
move b; skip_ahead 600; round; round
want "L6 region a gives the role up" "$(state a)" not-owner
skip_ahead 1000; round
case "$(state b)" in taken-over|former-login-in-use|waiting) pass "L6 region b has taken it over, or names what it waits for ($(state b))" ;; *) fail "L6 region b: $(line b)" ;; esac
for _ in 1 2 3; do later 7300; round; polls; done
want "L6 region b finished the change" "$(state b)" current
closed "L6 the primary moves in the middle of a change"; equal L6
if [ "$(who a1)" != "$before" ]; then pass "L6 the pods have another login than before"; else fail "L6 the change is lost"; fi
want "L6 one store holds the static role" "$(root a GET db/static-roles/acme.app.appdb | jq -r '.data.username // "none"')" none

# L7
WORD=w31; later 7300; eso a; eso b; run rotate a; eso a
open a1 a2 b1; run rotate b; want "L7 region b changes the password" "$(state b)" rotated
sleep 1.1; eso b b; take b1 b      # region a's store was not reached
move a
if [ "$(who a1)" != "$(who b1)" ]; then pass "L7 the pods of the two regions hold two logins"; else fail "L7 the scene is not set"; fi
# The regions meet again before region a acts: their views and reports cross.
round; round; skip_ahead 1000; round
for _ in 1 2 3; do later 7300; round; polls; done
want "L7 region a took the role over" "$(state a)" current
want "L7 with the third login" "$(root a GET "$COPY" | jq -r .data.data.username)" app_user_c
take a1 a; sleep 0.5; take b1 b; take a2 a
closed "L7 only one store got the new login before the primary moved"; equal L7
open a1 b1; for _ in 1 2 3; do later 90000; round; done; closed "L7 three days later"
want "L7 both former logins are retired" "$(su_sql <<< "SELECT count(*) FROM pg_authid WHERE rolname IN ('app_user','app_user_b') AND rolpassword IS NOT NULL")" 0

# L8
H="$(su_sql <<< "SELECT rolpassword FROM pg_authid WHERE rolname = 'openbao_dbadmin'")"
printf "ALTER ROLE app_user_c PASSWORD '%s';\n" "$H" | su_sql
round; want "L8 the login the stores show is refused: a new password at once" "$(state a)" repaired
sleep 1.1; eso a; polls; equal L8

# L9
WORD=w40; later 7300; open a1 a2 b1; round; take a1 a; take a2 a; take b1 b
WORD=w41; later 7300
jq '.items += [{metadata: {name: "someone-else"}, spec: {parameters: {objects: "- objectName: pw\n  secretPath: \"secret/data/openova/apps/acme/db.static/acme/app/appdb\"\n  secretKey: password\n"}}}]' "$TMP/spc.json" > "$TMP/spc.new"; mv "$TMP/spc.new" "$TMP/spc.json"
round; want "L9 a reader takes the password alone: no change" "$(state a)" reader-fixed-login
case "$(line a)" in *someone-else*) pass "L9 the status names it" ;; *) fail "L9 $(line a)" ;; esac
spc "$BOTH"; round; round; want "L9 once it takes both, its pods have two hours" "$(state a)" waiting
later 7300; echo '{"data":{"readers":"0"}}' | root a POST secret/data/openova/apps/acme/db.regions/app/b/readers -d @- >/dev/null
run rotate a; want "L9 region b has not reported: no change" "$(state a)" reader-fixed-login
closed "L9 readers that take the password alone"

# L10: one region, its own database and entry, read directly.
for r in a b; do root $r DELETE db/static-roles/acme.app.appdb >/dev/null; done
DB=one; WORD=""
su_sql <<< 'CREATE ROLE other LOGIN' ; run bind one; [ "$RC" = 0 ] || die "the binder of one region failed"
spc "$(printf '%s' "$BOTH" | sed 's#secret/data/.*#db/static-creds/acme.app.appdb#')"
# A release before this one: OpenBao's own timer, one login.
u="$(root a GET db/static-roles/acme.app.appdb | jq -r .data.username)"
if [ -z "$u" ] || [ "$u" = null ]; then u=app_user; fi
echo "{\"db_name\":\"acme.app-db\",\"username\":\"$u\",\"rotation_period\":\"720h\"}" | root a POST db/static-roles/acme.app.appdb -d @- >/dev/null
take o1 direct; take o2 direct; p1="$(cat "$TMP/pod/o1")"
open o1 o2
run bind one; run rotate one; take o1 direct
want "L10 the upgrade sets no password" "$([ "$(cat "$TMP/pod/o1")" = "$p1" ] && echo same)" same
want "L10 OpenBao's own timer is ten years" "$(root a GET db/static-roles/acme.app.appdb | jq -r .data.rotation_period)" 315360000
WORD=x1; run rotate one; want "L10 pods of the former release get two hours" "$(state one)" waiting
skip_ahead 7300; for _ in 1 2; do run rotate one; done
want "L10 the change is made" "$(state one)" current
run bind one; sleep 1; take o1 direct; sleep 1; take o2 direct; run rotate one
if [ "$(who o1)" != "$u" ] && [ "$(who o2)" = "$(who o1)" ]; then pass "L10 the pods took the other login"; else fail "L10 the pods hold $(who o1) and $(who o2)"; fi
# The memory is lost while the pods hold the second login, and the binder runs again.
mv "$TMP/s/one.one.cm" "$TMP/cm.kept"; run bind one; mv "$TMP/cm.kept" "$TMP/s/one.one.cm"
want "L10 the binder leaves a role that exists alone" "$RC $(root a GET db/static-roles/acme.app.appdb | jq -r '.data.username // "none"')" "0 $(who o1)"
WORD=x2; skip_ahead 7300; run rotate one kill-after-delete; want "L10 a run is cut in one region" "$RC" 137
skip_ahead 600; run bind one; want "L10 the binder leaves a change under way alone" "$(root a GET db/static-roles/acme.app.appdb | jq -r '.data.username // "none"')" none
run rotate one; want "L10 the rotator finishes it" "$(state one)" rotated
take o1 direct; sleep 0.5; take o2 direct
closed "L10 one region, upgraded from one login"

if [ "$FAIL" != 0 ]; then echo "FAILED"; [ -z "${SHOW_LOG:-}" ] || cat "$TMP/all.log"; exit 1; fi
echo "ok"
