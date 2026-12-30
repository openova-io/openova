#!/usr/bin/env bash
# mtls-render — the access certificate is the proxy's only credential and
# TLS its only listener (ACC-260). This file proves it on the RENDER:
#
#   * ONE LISTENER — the container exposes https and nothing else, the
#     Service publishes https and nothing else, and both probes speak
#     HTTPS to it. A plaintext port that comes back is a way in that
#     needs no certificate.
#
#   * ONE CREDENTIAL — the listener's trust is the access authority (the
#     Certificate k8s-ws-proxy-access-trust of the ClusterIssuer
#     openbao-internal). No variable of the removed legs renders, no
#     Certificate carries "client auth", and the chart's own CA leaf
#     (k8s-ws-proxy-authority) only publishes ca.crt to guacamole.
#
#   * NO HALF GATE — the DaemonSet always mounts its server Secret; when
#     the Certificates are off the Pod waits, it never serves plaintext.
#
# Read with yq (plain selections, v4.44.3 in CI), so a comment in a
# template can never satisfy an assertion.
set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"
TMP="$(mktemp -d)"
trap 'rm -rf "${TMP}"' EXIT
fails=0
pass() { printf '  ok   — %s\n' "$1"; }
fail() { printf '  FAIL — %s\n' "$1"; fails=$((fails + 1)); }

cd "${CHART_DIR}"
if [[ ! -d charts ]] || [[ -z "$(ls -A charts 2>/dev/null)" ]]; then
  helm dependency update >/dev/null 2>&1 || {
    echo "[mtls-render] SKIPPED — helm dependency update failed (no network);"
    echo "[mtls-render] NOTHING WAS ASSERTED. Re-run after \`helm dep build\`."
    exit 0
  }
fi

# --api-versions cert-manager.io/v1 arms the Certificates: they are gated
# on that API (bp-k8s-ws-proxy.tlsEnabled). The vacuity check at the end
# catches a render that came back empty for some other reason.
render() { # render <outfile> [--api-versions …] [extra --set args…]
  local out="$1"; shift
  helm template k8s-ws-proxy . --set k8sWsProxy.enabled=true "$@" \
    >"${out}" 2>"${out}.err"
}

# y <render> <yq-expression> — the values on one line, space-separated.
y() { yq -r "$2" "$1" | { grep -v -x -e '---' -e 'null' -e '' || true; } | tr '\n' ' ' | sed 's/ $//'; }
DS='select(.kind == "DaemonSet") | .spec.template.spec'
C="${DS}"' | .containers[0]'

echo "[mtls-render] 1/6 — armed render ships the server chain, the authority leaf and the access trust"
render "${TMP}/armed.yaml" --api-versions cert-manager.io/v1 \
  || { echo "helm template failed:"; cat "${TMP}/armed.yaml.err"; exit 1; }
certs="$(y "${TMP}/armed.yaml" 'select(.kind == "Certificate") | .metadata.name' | tr ' ' '\n' | sort | tr '\n' ',' | sed 's/,$//')"
if [[ "${certs}" == "k8s-ws-proxy-access-trust,k8s-ws-proxy-authority,k8s-ws-proxy-ca,k8s-ws-proxy-server-tls" ]]; then
  pass "Certificates: CA, server leaf, authority leaf, access trust"
else
  fail "Certificates are '${certs}', want the CA, the server leaf, the authority leaf and the access trust"
fi
issuers="$(y "${TMP}/armed.yaml" 'select(.kind == "Issuer") | .metadata.name' | tr ' ' '\n' | sort | tr '\n' ',' | sed 's/,$//')"
[[ "${issuers}" == "k8s-ws-proxy-ca-issuer,k8s-ws-proxy-selfsigned" ]] \
  && pass "the two-step self-signed → CA issuer chain renders" || fail "Issuers are '${issuers}'"
access="$(y "${TMP}/armed.yaml" 'select(.kind == "Certificate" and .metadata.name == "k8s-ws-proxy-access-trust") | .spec.secretName + " " + .spec.issuerRef.kind + "/" + .spec.issuerRef.name')"
[[ "${access}" == "k8s-ws-proxy-access-trust ClusterIssuer/openbao-internal" ]] \
  && pass "Certificate k8s-ws-proxy-access-trust of the ClusterIssuer openbao-internal" || fail "access Certificate is '${access}'"

echo "[mtls-render] 2/6 — no certificate of the chart is a client credential"
clientauth="$(y "${TMP}/armed.yaml" 'select(.kind == "Certificate") | .spec.usages[] | select(. == "client auth")')"
[[ -z "${clientauth}" ]] && pass "no Certificate carries the usage 'client auth'" || fail "a Certificate carries '${clientauth}'"
auth_usages="$(y "${TMP}/armed.yaml" 'select(.kind == "Certificate" and .metadata.name == "k8s-ws-proxy-authority") | .spec.usages[]')"
[[ "${auth_usages}" == "digital signature" ]] && pass "the authority leaf's only usage is 'digital signature'" || fail "authority usages are '${auth_usages}'"
reflect="$(y "${TMP}/armed.yaml" 'select(.kind == "Certificate" and .metadata.name == "k8s-ws-proxy-authority") | .spec.secretTemplate.annotations["reflector.v1.k8s.emberstack.com/reflection-allowed-namespaces"] + " " + .spec.secretTemplate.annotations["reflector.v1.k8s.emberstack.com/reflection-auto-namespaces"]')"
[[ "${reflect}" == "guacamole guacamole" ]] && pass "the authority Secret is reflected to guacamole only" || fail "authority reflection is '${reflect}'"

echo "[mtls-render] 3/6 — one listener: https, with HTTPS probes"
ports="$(y "${TMP}/armed.yaml" "${C}"' | .ports[] | .name + ":" + (.containerPort | tostring)')"
[[ "${ports}" == "https:8443" ]] && pass "container exposes https:8443 and nothing else" || fail "container ports are '${ports}'"
svcports="$(y "${TMP}/armed.yaml" 'select(.kind == "Service") | .spec.ports[] | .name + ":" + (.port | tostring) + ":" + .targetPort')"
[[ "${svcports}" == "https:8443:https" ]] && pass "Service publishes https:8443 → https and nothing else" || fail "Service ports are '${svcports}'"
probes="$(y "${TMP}/armed.yaml" "${C}"' | (.livenessProbe, .readinessProbe) | .httpGet.port + "/" + .httpGet.scheme')"
[[ "${probes}" == "https/HTTPS https/HTTPS" ]] && pass "liveness and readiness probe https over HTTPS" || fail "probes are '${probes}'"

echo "[mtls-render] 4/6 — one credential: the access trust, and no variable of the removed legs"
envs="$(y "${TMP}/armed.yaml" "${C}"' | .env[] | .name' | tr ' ' '\n' | sort | tr '\n' ',' | sed 's/,$//')"
[[ "${envs}" == "LOG_LEVEL,TLS_ACCESS_CLIENT_CA_FILE,TLS_CERT_FILE,TLS_KEY_FILE,TLS_LISTEN_ADDR,TMUX_CASCADE" ]] \
  && pass "env is exactly the TLS listener, the access trust, tmux and the log level" || fail "env names are '${envs}'"
file="$(y "${TMP}/armed.yaml" "${C}"' | .env[] | select(.name == "TLS_ACCESS_CLIENT_CA_FILE") | .value')"
mnt="$(y "${TMP}/armed.yaml" "${C}"' | .volumeMounts[] | select(.name == "access-trust") | .mountPath')"
[[ "${mnt}" == "/etc/k8s-ws-proxy/access" && "${file}" == "/etc/k8s-ws-proxy/access/ca.crt" ]] \
  && pass "TLS_ACCESS_CLIENT_CA_FILE names the mounted file" || fail "mount '${mnt}', TLS_ACCESS_CLIENT_CA_FILE '${file}'"
vol="$(y "${TMP}/armed.yaml" "${DS}"' | .volumes[] | select(.name == "access-trust") | .secret.secretName + " optional=" + (.secret.optional | tostring) + " " + .secret.items[0].key + " as " + .secret.items[0].path')"
[[ "${vol}" == "k8s-ws-proxy-access-trust optional=true tls.crt as ca.crt" ]] && pass "the access trust's tls.crt, which carries the region's intermediate, is mounted, optional" || fail "access-trust volume is '${vol}'"
srv="$(y "${TMP}/armed.yaml" "${DS}"' | .volumes[] | select(.name == "server-tls") | .secret.secretName + " optional=" + (.secret.optional // false | tostring)')"
[[ "${srv}" == "k8s-ws-proxy-server-tls optional=false" ]] && pass "the server Secret is mounted and NOT optional" || fail "server-tls volume is '${srv}'"
podrule="$(y "${TMP}/armed.yaml" 'select(.kind == "ClusterRole") | .rules[] | select(.resources[] == "pods") | .verbs[]')"
[[ -z "${podrule}" ]] && pass "the ClusterRole reads no pods (no workload-name lookup)" || fail "the ClusterRole grants pods: '${podrule}'"
execrule="$(y "${TMP}/armed.yaml" 'select(.kind == "ClusterRole") | .rules[] | select(.resources[] == "pods/exec") | .verbs[]')"
[[ "${execrule}" == "create get" ]] && pass "the ClusterRole keeps pods/exec create,get" || fail "pods/exec verbs are '${execrule}'"

echo "[mtls-render] 5/6 — CONTROLS: Certificates off never means plaintext on"
render "${TMP}/nocrd.yaml" || { echo "helm template failed:"; cat "${TMP}/nocrd.yaml.err"; exit 1; }
render "${TMP}/off.yaml" --api-versions cert-manager.io/v1 --set k8sWsProxy.tls.enabled=false \
  || { echo "helm template failed:"; cat "${TMP}/off.yaml.err"; exit 1; }
for ctl in nocrd off; do
  n="$(y "${TMP}/${ctl}.yaml" 'select(.kind == "Certificate" or .kind == "Issuer") | .metadata.name')"
  p="$(y "${TMP}/${ctl}.yaml" "${C}"' | .ports[] | .name')"
  s="$(y "${TMP}/${ctl}.yaml" "${DS}"' | .volumes[] | select(.name == "server-tls") | .secret.secretName')"
  if [[ -z "${n}" && "${p}" == "https" && "${s}" == "k8s-ws-proxy-server-tls" ]]; then
    pass "CONTROL ${ctl}: no Certificate, and still https only with the server Secret mounted"
  else
    fail "CONTROL ${ctl}: cert objects '${n}', ports '${p}', server Secret '${s}'"
  fi
done

echo "[mtls-render] 6/6 — no nodePort anywhere"
if grep -qE '^\s*nodePort:' "${TMP}/armed.yaml"; then
  fail "the render contains a nodePort — absolutely forbidden (docs/PRINCIPLES.md)"
else
  pass "no nodePort in the armed render"
fi
svctype="$(y "${TMP}/armed.yaml" 'select(.kind == "Service") | .spec.type')"
[[ "${svctype}" == "ClusterIP" ]] && pass "Service stays ClusterIP" || fail "Service type is '${svctype}'"

# Vacuity — every assertion above reads the armed render's DaemonSet.
if [[ "$(y "${TMP}/armed.yaml" 'select(.kind == "DaemonSet") | .kind')" == "DaemonSet" ]]; then
  pass "vacuity: the armed render did contain the DaemonSet"
else
  fail "vacuity: no DaemonSet in the armed render — the assertions above compared empty strings"
fi

if [[ "${fails}" -gt 0 ]]; then
  echo "[mtls-render] ${fails} assertion(s) FAILED"
  exit 1
fi
echo "[mtls-render] all assertions passed"
