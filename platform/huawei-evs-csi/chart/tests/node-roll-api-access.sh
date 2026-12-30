#!/usr/bin/env bash
# node-roll-api-access.sh - the node roll reaches the API server (CLD-167).
#
# kubectl takes a Pod's in-cluster login only while its client configuration is
# the default one. --request-timeout changes it: without a kubeconfig the client
# then calls localhost:8080. The stand-in kubectl here behaves the same way, and
# files/node-roll.sh runs against it in the environment a kubelet gives a Pod.
#
#   every call and both watches carry one readable kubeconfig, and each call that
#   is not a watch keeps its time limit;
#   the kubeconfig names the API server of the environment (an IPv6 host in
#   brackets), the CA file and the token's file, never the token's content;
#   without a host, a port, a CA or a token the script writes one line that names
#   it, calls nothing, removes the ready mark and exits 1.
#
# It cannot prove what only a cluster shows: that the API server accepts the token.
#
# Usage: bash node-roll-api-access.sh [<chart directory>]
# Exit code: 0 pass; 1 a value differs. Needs jq, yq (mikefarah v4), mkfifo and a POSIX sh.
set -euo pipefail
export LC_ALL=C

CHART="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"
SCRIPT="$CHART/files/node-roll.sh"
TAG="[node-roll-api-access]"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
rc=0
ok() { echo "$TAG PASS $1"; }
bad() { echo "$TAG FAIL $1"; rc=1; }
# same <label> <got> <want>
same() {
  if [ "$2" = "$3" ]; then ok "$1"; else bad "$1: got '$2', want '$3'"; fi
}

mkdir -p "$TMP/bin" "$TMP/sa"
echo stand-in-ca > "$TMP/sa/ca.crt"
echo stand-in-token-content > "$TMP/sa/token"
cat > "$TMP/bin/kubectl" <<'FAKE'
#!/usr/bin/env bash
set -u
case " $* " in *" --watch "*) kind=watch ;; *) kind=call ;; esac
case " $* " in *" --request-timeout="*) limit=yes ;; *) limit=no ;; esac
if [ -r "${KUBECONFIG:-}" ]; then config="$KUBECONFIG"; else config=none; fi
echo "$kind limit=$limit config=$config" >> "$CALLS"
if [ "$limit" = yes ] && [ "$config" = none ]; then
  echo "The connection to the server localhost:8080 was refused - did you specify the right host or port?" >&2
  exit 1
fi
if [ "$kind" = watch ]; then
  case " $* " in *" nodes "*) echo node/a; exit 0 ;; *) exec sleep 30 ;; esac
fi
case " $* " in
  *" get daemonset "*)
    echo '{"apiVersion":"apps/v1","kind":"DaemonSet","metadata":{"name":"ds","uid":"u","generation":1},"spec":{"selector":{"matchLabels":{"a":"b"}}},"status":{"observedGeneration":1}}' ;;
  *" get controllerrevisions "*)
    echo '{"items":[{"revision":1,"metadata":{"labels":{"controller-revision-hash":"new"},"ownerReferences":[{"uid":"u","controller":true}]}}]}' ;;
  *" get configmap "*|*" apply "*|*" create "*) ;;
  *) echo '{"items":[]}' ;;
esac
FAKE
chmod +x "$TMP/bin/kubectl"

# run <case> <pass|watch> [NAME=value ...]: the script in a Pod's environment,
# the given values last; sets S (the case's folder) and got (the exit code).
run() {
  local arg="$2"
  S="$TMP/$1"
  shift 2
  mkdir -p "$S/state"
  : > "$S/state/ready"
  : > "$S/calls"
  [ "$arg" = watch ] && arg=
  got=0
  env -u KUBECONFIG PATH="$TMP/bin:$PATH" CALLS="$S/calls" NAMESPACE=ns DAEMONSET=ds DRIVER=drv \
    STATUS_CONFIGMAP=cm STATE_DIR="$S/state" POD_NAME=roll-0 SERVICEACCOUNT_DIR="$TMP/sa" \
    KUBERNETES_SERVICE_HOST=192.0.2.1 KUBERNETES_SERVICE_PORT=6443 "$@" \
    sh "$SCRIPT" ${arg:+"$arg"} > "$S/log" 2>&1 || got=$?
}
mark() { if [ -f "$S/state/ready" ]; then echo set; else echo none; fi; }

run pass pass
same "a pass reads the cluster through a client that needs a kubeconfig" "$got $(mark)" "0 set"
[ "$got" = 0 ] || sed 's/^/    /' "$S/log"
same "each call of a pass has the kubeconfig and its time limit" "$(sort -u "$S/calls")" "call limit=yes config=$S/state/kubeconfig"
kc="$S/state/kubeconfig"
[ -f "$kc" ] || : > "$kc"
same "the kubeconfig: server, CA file, token file, context" \
  "$(yq -o=json '.' "$kc" | jq -r '(."current-context" // "") as $c | ((.contexts // [])[] | select(.name == $c) | .context) as $x
     | [((.clusters[] | select(.name == $x.cluster)).cluster | .server, ."certificate-authority"), ((.users[] | select(.name == $x.user)).user | tojson)] | join(" ")')" \
  "https://192.0.2.1:6443 $TMP/sa/ca.crt {\"tokenFile\":\"$TMP/sa/token\"}"
same "the token's content is in no file of the state folder" "$(grep -rl stand-in-token-content "$S/state" || true)" ""

run ipv6 pass KUBERNETES_SERVICE_HOST=2001:db8::1
same "an IPv6 host stands in brackets" "$got $(sed -n 's/^ *server: //p' "$S/state/kubeconfig" 2> /dev/null || true)" "0 https://[2001:db8::1]:6443"

run watch watch
same "both watches have the kubeconfig" "$(grep '^watch' "$S/calls" | sort | uniq -c | tr -s ' ')" " 2 watch limit=no config=$S/state/kubeconfig"
same "the pass of a watch event has it too" "$(grep '^call' "$S/calls" | sort -u) $(mark)" "call limit=yes config=$S/state/kubeconfig set"

mkdir -p "$TMP/no-ca" "$TMP/no-token"
cp "$TMP/sa/token" "$TMP/no-ca/token"
cp "$TMP/sa/ca.crt" "$TMP/no-token/ca.crt"
# lacks <case> <missing input> <NAME=value>: a pass and the watch both refuse.
lacks() {
  local mode
  for mode in pass watch; do
    run "$1-$mode" "$mode" "$3"
    same "$1, $mode: exit 1, no call, no ready mark" "$got $(wc -l < "$S/calls" | tr -d ' ') $(mark)" "1 0 none"
    same "$1, $mode: one line names it" "$(sed 's/^[^ ]* //' "$S/log")" "[node-roll] the API server cannot be called, missing: $2"
  done
}
lacks no-host KUBERNETES_SERVICE_HOST KUBERNETES_SERVICE_HOST=
lacks no-port KUBERNETES_SERVICE_PORT KUBERNETES_SERVICE_PORT=
lacks no-ca "$TMP/no-ca/ca.crt" "SERVICEACCOUNT_DIR=$TMP/no-ca"
lacks no-token "$TMP/no-token/token" "SERVICEACCOUNT_DIR=$TMP/no-token"

exit "$rc"
