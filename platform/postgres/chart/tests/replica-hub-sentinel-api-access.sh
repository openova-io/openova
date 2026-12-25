#!/usr/bin/env bash
# replica-hub-sentinel-api-access.sh - the replica hub sentinel reaches the API
# server and reaps only on an answer of it (#6114).
#
# kubectl takes a Pod's in-cluster login only while its client configuration is
# the default one. --request-timeout changes it: without a kubeconfig the client
# then calls localhost:8080. The stand-in kubectl here behaves the same way. The
# sentinel's script is taken from the render and runs one tick against it.
#
#   the tick reads the Jobs and the Secrets and writes its status;
#   the kubeconfig names the API server (an IPv6 host in brackets), the CA file
#   and the token's file, never the token's content;
#   an old, incomplete initdb Job is deleted when the API server answers that a
#   Secret it names is absent; it stays when that read fails, when the Secret is
#   there, and when the Job is complete or young;
#   without a host, a port, a CA or a token the script names it and exits 1.
#
# It cannot prove what only a cluster shows: that the API server accepts the token.
#
# Usage: bash replica-hub-sentinel-api-access.sh [<chart directory>]
# Exit code: 0 pass; 1 a render failed or a value differs.
# Needs helm (with the chart's dependencies built), yq (mikefarah v4), jq and a POSIX sh.
set -euo pipefail
export LC_ALL=C

CHART="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"
TAG="[replica-hub-sentinel-api-access]"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
rc=0
ok() { echo "$TAG PASS $1"; }
bad() { echo "$TAG FAIL $1"; rc=1; }
# same <label> <got> <want>
same() {
  if [ "$2" = "$3" ]; then ok "$1"; else bad "$1: got '$2', want '$3'"; fi
}

cat > "$TMP/values.yaml" <<'YAML'
instance: { name: shared-pg, namespace: shared-data }
topology:
  mode: singleton
  side: secondary
  instances: 1
  primary: { region: hz-fsn-rtz-prod }
  replica: { region: hz-hel-rtz-prod }
databases:
  - name: registry
    owner: harbor
    reflect: { secretName: harbor-database-secret, namespaces: [harbor] }
YAML
if ! helm template shared-pg "$CHART" -f "$TMP/values.yaml" --namespace shared-data \
    --api-versions postgresql.cnpg.io/v1 > "$TMP/render.yaml" 2> "$TMP/err"; then
  cat "$TMP/err"
  echo "$TAG FAIL: the chart does not render"
  exit 1
fi
yq ea -N '[select(.kind == "Deployment" and .metadata.name == "shared-pg-replica-hub-sentinel")] | .[0] | .spec.template.spec.containers[0].args[0]' \
  "$TMP/render.yaml" > "$TMP/rendered.sh"
if ! grep -q reap_wedged_initdb_jobs "$TMP/rendered.sh"; then
  echo "$TAG FAIL: the render holds no sentinel script"
  exit 1
fi
# The alive mark goes into the case's folder, so runs on one machine do not share it.
sed "s#/tmp/alive#\${HOME}/alive#g" "$TMP/rendered.sh" > "$TMP/sentinel.sh"

mkdir -p "$TMP/bin" "$TMP/sa"
echo stand-in-ca > "$TMP/sa/ca.crt"
echo stand-in-token-content > "$TMP/sa/token"
# One tick: the sleep of the loop ends the script.
cat > "$TMP/bin/sleep" <<'FAKE'
#!/usr/bin/env bash
kill "$PPID"
FAKE
cat > "$TMP/bin/kubectl" <<'FAKE'
#!/usr/bin/env bash
set -u
case " $* " in *" --request-timeout="*)
  if [ ! -r "${KUBECONFIG:-}" ]; then
    echo "The connection to the server localhost:8080 was refused - did you specify the right host or port?" >&2
    exit 1
  fi ;;
esac
echo "$*" >> "$CALLS"
case " $* " in
  *" get jobs "*) cat "$JOBS" ;;
  *" get secret "*)
    case "$SECRETS" in
      present) echo secret/there ;;
      absent)
        case " $* " in *" --ignore-not-found "*) ;; *) echo "Error from server (NotFound)" >&2; exit 1 ;; esac ;;
      *) echo "Error from server (Timeout)" >&2; exit 1 ;;
    esac ;;
  *" apply "*) cat > "$HOME/status.json" ;;
  *" create configmap "*) printf '%s\n' "$@" | sed -n 's/^--from-literal=//p' ;;
  *" create "*) cat > "$HOME/event" ;;
esac
FAKE
chmod +x "$TMP/bin/kubectl" "$TMP/bin/sleep"

# jobs <succeeded> <creationTimestamp>: the list with one initdb Job.
jobs() {
  jq -n --argjson s "$1" --arg t "$2" '{items: [{metadata: {name: "shared-pg-1-initdb", creationTimestamp: $t},
    status: {succeeded: $s}, spec: {template: {spec: {containers: [{env: [{valueFrom: {secretKeyRef: {name: "wanted"}}}]}]}}}}]}' > "$TMP/jobs.json"
}
# run <case> <present|absent|unreadable> [NAME=value ...]: one tick in a Pod's
# environment; sets S (the case's folder, also HOME) and got (the exit code).
run() {
  local secrets="$2"
  S="$TMP/$1"
  shift 2
  mkdir -p "$S"
  : > "$S/calls"
  got=0
  env -u KUBECONFIG PATH="$TMP/bin:$PATH" HOME="$S" CALLS="$S/calls" JOBS="$TMP/jobs.json" SECRETS="$secrets" \
    NS=shared-data INSTANCE=shared-pg STATUS_CM=status INTERVAL=60 MIN_WEDGE_AGE=180 EXPECTED_SECRETS="one two" \
    SERVICEACCOUNT_DIR="$TMP/sa" KUBERNETES_SERVICE_HOST=192.0.2.1 KUBERNETES_SERVICE_PORT=6443 "$@" \
    sh "$TMP/sentinel.sh" > "$S/log" 2>&1 || got=$?
}
deleted() { grep -c ' delete job shared-pg-1-initdb ' "$S/calls" || true; }

jobs 0 2026-01-01T00:00:00Z
run present present
same "a tick finds the Secrets that are there" "$(grep '^state=' "$S/status.json" 2> /dev/null || true)" "state=synced"
same "every Secret named by the Job is there: the Job stays" "$(deleted)" "0"
[ -f "$S/kubeconfig" ] || : > "$S/kubeconfig"
same "the kubeconfig: server, CA file, token file, context" \
  "$(yq -o=json '.' "$S/kubeconfig" | jq -r '(."current-context" // "") as $c | ((.contexts // [])[] | select(.name == $c) | .context) as $x
     | [((.clusters[] | select(.name == $x.cluster)).cluster | .server, ."certificate-authority"), ((.users[] | select(.name == $x.user)).user | tojson)] | join(" ")')" \
  "https://192.0.2.1:6443 $TMP/sa/ca.crt {\"tokenFile\":\"$TMP/sa/token\"}"
same "the token's content is in no file" "$(grep -rl stand-in-token-content "$S" || true)" ""

run absent absent
same "an old incomplete Job that names an absent Secret is deleted" "$(deleted)" "1"
same "the absent Secrets are reported" "$(grep '^state=' "$S/status.json" 2> /dev/null || true)" "state=MISSING"
run unreadable unreadable
same "a Secret read that fails deletes nothing" "$(grep -c ' get secret wanted' "$S/calls" || true) $(deleted)" "1 0"
jobs 1 2026-01-01T00:00:00Z
run complete absent
same "a complete Job stays" "$(grep -c ' get jobs ' "$S/calls" || true) $(deleted)" "1 0"
jobs 0 "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
run young absent
same "a young Job stays" "$(grep -c ' get jobs ' "$S/calls" || true) $(deleted)" "1 0"

run ipv6 present KUBERNETES_SERVICE_HOST=2001:db8::1
same "an IPv6 host stands in brackets" "$(sed -n 's/^ *server: //p' "$S/kubeconfig" 2> /dev/null || true)" "https://[2001:db8::1]:6443"

mkdir -p "$TMP/no-ca" "$TMP/no-token"
cp "$TMP/sa/token" "$TMP/no-ca/token"
cp "$TMP/sa/ca.crt" "$TMP/no-token/ca.crt"
# lacks <case> <missing input> <NAME=value>
lacks() {
  run "$1" present "$3"
  same "$1: exit 1, no call" "$got $(wc -l < "$S/calls" | tr -d ' ')" "1 0"
  same "$1: one line names it" "$(grep ERROR "$S/log" || true)" "[sentinel] ERROR: the API server cannot be called, missing: $2"
}
lacks no-host KUBERNETES_SERVICE_HOST KUBERNETES_SERVICE_HOST=
lacks no-port KUBERNETES_SERVICE_PORT KUBERNETES_SERVICE_PORT=
lacks no-ca "$TMP/no-ca/ca.crt" "SERVICEACCOUNT_DIR=$TMP/no-ca"
lacks no-token "$TMP/no-token/token" "SERVICEACCOUNT_DIR=$TMP/no-token"

exit "$rc"
