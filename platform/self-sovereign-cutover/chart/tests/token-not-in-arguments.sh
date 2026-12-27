#!/usr/bin/env bash
# No script of this chart gives a program a secret value as an argument.
#
# The arguments of a process are not private to its container: the process list
# of the machine shows them and a run-time detector records them. The scripts of
# the chart hand a token or a password over on standard input (curl -K -).
#
# Each part able to fail; on the chart before this rule 1 and 2 fail:
#   (1) no line of the render holds a credential header, a basic-auth pair or a
#       --token flag built from a variable on a command line;
#   (2) EXECUTION of the rendered pivot.sh for three sweeps against stand-ins
#       that record every argument and standard input: the token is in no
#       argument and not in the log, and every call to the API server brings it
#       on standard input, the renewed one from the sweep after it was renewed;
#   (3) the calls to the API server are the four the DaemonSet needs, by method
#       and address, each with its time limit.
#
# Usage: bash tests/token-not-in-arguments.sh [CHART_DIR]
# With CALLS_OUT=<file> it also writes the list of (3) there.
# shellcheck disable=SC2016  # ${T_DIR} is expanded by the script under test
set -uo pipefail

CHART_DIR="${1:-$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")/.." && pwd)}"
CHART_DIR="$(cd "${CHART_DIR}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "${TMP}"' EXIT
FAILURES=0
fail() { echo "  FAIL — $*"; FAILURES=$((FAILURES + 1)); }
pass() { echo "  ok   — $*"; }

helm template ssc "${CHART_DIR}" --namespace catalyst --set sovereign.fqdn=sov.example.test \
  >"${TMP}/render.yaml" 2>"${TMP}/render.err" || { echo "helm template failed:"; cat "${TMP}/render.err"; exit 1; }

echo "[1] the render"
form='(-H|--header)[= ]*["'\'']?(Authorization|X-Vault-Token|PRIVATE-TOKEN): *[A-Za-z]* *["'\'']?\$|(^|[[:space:]])(-u|--user)[= ]*["'\'']?[^[:space:]"'\'']+:["'\'']?\$|--(token|password)[= ]+["'\'']?\$|extraHeader=[^%]*\$'
printf '%s\n' '  curl -H "Authorization: Bearer ${t}" u' '  curl -u "admin:${p}" u' '  kubectl --token="${t}" get x' >"${TMP}/planted"
[ "$(grep -cE -- "${form}" "${TMP}/planted")" = 3 ] || fail "the pattern no longer finds the three planted lines"
grep -nE -- "${form}" "${TMP}/render.yaml" | grep -vE '^[0-9]+: *#' >"${TMP}/static" || true
if [ -s "${TMP}/static" ]; then
  fail "a secret value is an argument of a program on $(wc -l <"${TMP}/static") line(s) of the render:"; cut -c1-160 "${TMP}/static"
else pass "no secret value on a command line"; fi

awk '
  /^---/ { doc = 0; blk = 0 }
  /^  name: registry-pivot-script$/ { doc = 1 }
  blk && /^    / { print substr($0, 5); next }
  blk && /^ *$/ { print ""; next }
  blk { blk = 0 }
  doc && /^  pivot.sh: \|$/ { blk = 1 }
' "${TMP}/render.yaml" >"${TMP}/pivot.rendered.sh"
awk '
  /^---/ { ds = 0 }
  /^kind: DaemonSet$/ { ds = 1 }
  ds && /^ *- name: [A-Z_]+$/ { n = $3; next }
  ds && n != "" && /^ *value: / { v = $0; sub(/^ *value: /, "", v); gsub(/^"|"$/, "", v); printf "export %s=\047%s\047\n", n, v }
  { n = "" }
' "${TMP}/render.yaml" >"${TMP}/env.sh"

export T_DIR="${TMP}/t"
mkdir -p "${T_DIR}/certs.d" "${TMP}/bin"
printf 'made-up-token-1' >"${T_DIR}/token"
printf '127.0.0.1 localhost\n' >"${T_DIR}/hosts"
: >"${T_DIR}/calls"; : >"${T_DIR}/argv"; echo 0 >"${T_DIR}/sweep"; echo v2 >"${T_DIR}/state"
sed -e 's#/host/var/lib/rancher/k3s/agent/etc/containerd/certs.d#${T_DIR}/certs.d#' \
  -e 's#^etc_hosts=/host/etc/hosts$#etc_hosts="${T_DIR}/hosts"#' \
  -e 's#/var/run/secrets/kubernetes.io/serviceaccount/token#${T_DIR}/token#' \
  -e 's#^node_registries=/host/etc/rancher/k3s/registries.yaml$#node_registries="${T_DIR}/registries.yaml"#' \
  -e 's#^sovereign_ops=/render/sovereign-ops$#sovereign_ops=sovereign-ops#' \
  -e 's#touch /tmp/ready#touch "${T_DIR}/ready"#' "${TMP}/pivot.rendered.sh" >"${TMP}/pivot.sh"
grep -qF '${T_DIR}/token' "${TMP}/pivot.sh" || { echo "FAIL: the render has no pivot.sh that reads the mounted token"; exit 1; }

cat >"${TMP}/bin/curl" <<'EOF'
#!/bin/sh
# The API server and the registry. Records every argument in argv and, per call
# to the API server, "<method> <address> <time limit>" in calls and what came on
# standard input in stdin.
printf 'curl %s\n' "$*" >>"${T_DIR}/argv"
m=GET; w=0; k=0; t=none; prev=""; u=""; d=""
for a in "$@"; do
  case "${prev}" in -X) m="${a}" ;; --data) d="${a}" ;; --max-time) t="${a}" ;; -K) k=1 ;; esac
  [ "${a}" = -w ] && w=1
  prev="${a}"; u="${a}"
done
case "${u}" in https://kubernetes.default.svc/*) ;; *) printf '200'; exit 0 ;; esac
echo "${m} ${u} ${t}" >>"${T_DIR}/calls"
if [ "${k}" = 1 ]; then printf '%s %s\n' "$(cat "${T_DIR}/sweep")" "$(cat)" >>"${T_DIR}/stdin"; fi
[ "${m}" = GET ] || exit 0
case "${u}" in
  */configmaps/"${STATUS_CONFIGMAP_NAME}") printf '{"data":{"registriesYamlActive":"%s"}}\n' "$(cat "${T_DIR}/state")" ;;
  */configmaps/*) printf '{"data":{"SOVEREIGN_CONSUME":"origin"}}\n' ;;
  *) printf '{"spec":{"type":"LoadBalancer","clusterIP":"192.0.2.10"},"status":{"loadBalancer":{"ingress":[{"ip":"192.0.2.11"}]}}}' ;;
esac
[ "${w}" = 0 ] || printf '\n200'
EOF
printf '#!/bin/sh\nprintf "kubectl %%s\\n" "$*" >>"${T_DIR}/argv"\n' >"${TMP}/bin/kubectl"
printf '#!/bin/sh\nprintf "sovereign-ops %%s\\n" "$*" >>"${T_DIR}/argv"\n' >"${TMP}/bin/sovereign-ops"
cat >"${TMP}/bin/sleep" <<'EOF'
#!/bin/sh
# A sweep has ended: the token is renewed, and the third sweep is the last.
n=$(($(cat "${T_DIR}/sweep") + 1))
echo "${n}" >"${T_DIR}/sweep"
printf 'made-up-token-%s' "$((n + 1))" >"${T_DIR}/token"
[ "${n}" -lt 3 ] || kill -TERM "${PPID}"
EOF
chmod +x "${TMP}/bin/"*
(
  # shellcheck disable=SC1091
  . "${TMP}/env.sh"
  export NODE_NAME=node-1 HOST_IP=192.0.2.1 PATH="${TMP}/bin:${PATH}"
  timeout 60 sh "${TMP}/pivot.sh"
) >"${T_DIR}/log" 2>&1

echo "[2] the token of the running DaemonSet"
if [ "$(cat "${T_DIR}/sweep")" = 3 ]; then pass "three sweeps ran"; else fail "the script ended after $(cat "${T_DIR}/sweep") sweep(s):"; tail -n 5 "${T_DIR}/log"; fi
if grep -q made-up-token "${T_DIR}/argv"; then
  fail "the token is an argument of a program in $(grep -c made-up-token "${T_DIR}/argv") of $(wc -l <"${T_DIR}/argv") calls"
else pass "the token is an argument of none of $(wc -l <"${T_DIR}/argv") calls"; fi
if grep -q made-up-token "${T_DIR}/log"; then fail "the token is in the log"; else pass "the token is not in the log"; fi
want="$(sort -u "${T_DIR}/calls" | wc -l)"
bad="$(awk '{ s = $1; $1 = ""; if ($0 != " header = \"Authorization: Bearer made-up-token-" s + 1 "\"") n++ } END { print n + 0 }' "${T_DIR}/stdin" 2>/dev/null || echo none)"
if [ "$(wc -l <"${T_DIR}/calls")" = "$(cat "${T_DIR}/stdin" 2>/dev/null | wc -l)" ] && [ "${bad}" = 0 ] && [ "${want}" -gt 0 ]; then
  pass "every one of $(wc -l <"${T_DIR}/calls") calls to the API server brings the token of its sweep on standard input"
else fail "a call to the API server came without the token of its sweep on standard input"; fi

echo "[3] the calls"
api=https://kubernetes.default.svc/api/v1/namespaces
# shellcheck disable=SC1091
. "${TMP}/env.sh"
sort -u "${T_DIR}/calls" >"${TMP}/calls"
[ -z "${CALLS_OUT:-}" ] || cp "${TMP}/calls" "${CALLS_OUT}"
sort >"${TMP}/want" <<EOF
GET ${api}/${VARIABLES_CONFIGMAP_NAMESPACE:-}/configmaps/${VARIABLES_CONFIGMAP_NAME:-} 20
GET ${api}/${GATEWAY_LB_SVC_NAMESPACE:-}/services/${GATEWAY_LB_SVC_NAME:-} 20
GET ${api}/catalyst/configmaps/${STATUS_CONFIGMAP_NAME:-} 20
PATCH ${api}/catalyst/configmaps/${STATUS_CONFIGMAP_NAME:-} 20
EOF
if cmp -s "${TMP}/want" "${TMP}/calls"; then pass "the four calls, each with its time limit"; else fail "the calls differ:"; diff "${TMP}/want" "${TMP}/calls"; fi

if [ "${FAILURES}" -ne 0 ]; then echo "[token-not-in-arguments] ${FAILURES} case(s) FAILED"; exit 1; fi
echo "[token-not-in-arguments] all cases PASS"
