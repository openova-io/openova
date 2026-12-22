#!/usr/bin/env bash
# bp-fingate-sandbox chart test: bash products/fingate-sandbox/chart/tests/render.sh <chart dir>
#
# U  The chart's defaults (image tag empty, the source tree): the ServiceAccount alone.
# P  The published chart (ci/render-values.yaml: the tag build-bp-fingate.yaml pins), in namespace
#    org-acme: every kind once as listed; the serving certificate issued by
#    pki-partner/issue/fingate-server for <release>.<namespace>.svc under the role fingate-server,
#    asked at the OpenBao address of the listener stage (global.openbaoListenerStage);
#    no Secret, no secretKeyRef, no env, no Role and no Job; exactly one Service, of type ClusterIP,
#    labelled with the Blueprint, on 8443 to the ledger pods alone, and no NodePort; the ledger's
#    command and arguments, the pinned image and the TCP probes of its port.
set -euo pipefail
CHART=${1:?usage: render.sh <chart dir>}
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
FAIL=0
check() { if "${@:2}"; then echo "  PASS  $1"; else echo "  FAIL  $1"; FAIL=1; fi; }
q() { yq ea "[$1] | .[]" "$2"; }   # q <expression> <render>: every result over all documents
kinds() { yq ea '[.kind] | sort | join(" ")' "$1"; }
CI=$CHART/ci/render-values.yaml

echo "U  defaults"
helm template fingate-sandbox "$CHART" -n org-acme >"$TMP/off.yaml"
check "U1 only the ServiceAccount renders, without an API token" \
  test "$(q 'select(.kind == "ServiceAccount") | .metadata.name + "=" + (.automountServiceAccountToken | tostring)' "$TMP/off.yaml")|$(kinds "$TMP/off.yaml")" = "fingate-ledger=false|ServiceAccount"

echo "P  published"
helm template fingate-sandbox "$CHART" -n org-acme -f "$CI" >"$TMP/on.yaml"
SPC=$(q 'select(.kind == "SecretProviderClass")' "$TMP/on.yaml")
check "P1 every kind once as listed" \
  test "$(kinds "$TMP/on.yaml")" = "Deployment Pod SecretProviderClass Service ServiceAccount"
check "P2 the serving certificate: three objects of one issue for fingate-sandbox.org-acme.svc under fingate-server" \
  test "$(echo "$SPC" | yq '.metadata.name + " " + .spec.parameters.roleName + " " + .spec.parameters.audience')|$(echo "$SPC" | yq '.spec.parameters.objects' | yq '[.[] | .objectName + "=" + .secretPath + ":" + .secretKey + ":" + .method + ":" + .secretArgs.common_name] | join(" ")')" = "fingate-sandbox-tls fingate-server openbao|tls.crt=pki-partner/issue/fingate-server:certificate:PUT:fingate-sandbox.org-acme.svc tls.key=pki-partner/issue/fingate-server:private_key:PUT:fingate-sandbox.org-acme.svc ca.crt=pki-partner/issue/fingate-server:issuing_ca:PUT:fingate-sandbox.org-acme.svc"
BAO=openbao.openbao.svc.cluster.local PLAIN=8200
for at in "=https://$BAO:8202" "tls=https://$BAO:8202" "both-clients-tls=https://$BAO:8202" "both-clients-plain=http://$BAO:$PLAIN"; do
  check "P2 at the listener stage '${at%%=*}' the mount dials ${at#*=}" \
    test "$(q 'select(.kind == "SecretProviderClass") | .spec.parameters.openbaoAddress' <(helm template fingate-sandbox "$CHART" -n org-acme -f "$CI" --set "global.openbaoListenerStage=${at%%=*}"))" = "${at#*=}"
done
check "P3 no Secret, no secretKeyRef, no secretObjects and no env" \
  test "$(grep -c -E 'kind: Secret$|secretKeyRef|secretObjects|^ *env:' "$TMP/on.yaml" || true)" = "0"
check "P4 exactly one Service labelled with the Blueprint: ClusterIP on 8443 to the ledger pods, no NodePort" \
  test "$(q 'select(.kind == "Service" and .metadata.labels."catalyst.openova.io/blueprint" == "bp-fingate-sandbox") | .metadata.name + " " + .spec.type + " " + ([.spec.ports[] | .name + ":" + (.port | tostring) + ">" + .targetPort + ":" + ((.nodePort // 0) | tostring)] | join(",")) + " " + (.spec.selector | to_entries | map(.key + "=" + .value) | join(","))' "$TMP/on.yaml")" = "fingate-sandbox ClusterIP ledger:8443>ledger:0 app.kubernetes.io/name=bp-fingate-sandbox,app.kubernetes.io/instance=fingate-sandbox,app.kubernetes.io/component=ledger"
check "P5 the ledger: pinned image, its command and arguments, the TCP probes, the certificate mounted read-only" \
  test "$(q 'select(.kind == "Deployment") | .spec.template.spec.serviceAccountName + " " + (.spec.template.spec.containers[0] | .image + " " + (.command | join(" ")) + " " + (.args | join(" ")) + " " + .livenessProbe.tcpSocket.port + "," + .readinessProbe.tcpSocket.port + " " + (.volumeMounts[0] | .mountPath + ":" + (.readOnly | tostring)))' "$TMP/on.yaml")" = "fingate-ledger ghcr.io/openova-io/openova/fingate:0000000 /fingate-ledger --listen=:8443 --cert-file=/tls/tls.crt --key-file=/tls/tls.key ledger,ledger /tls:true"
check "P6 the pods run as user 65534 on a read-only root, without privilege" \
  test "$(q '((select(.kind == "Deployment") | .spec.template.spec.containers[0].securityContext), (select(.kind == "Pod") | .spec.containers[0].securityContext)) | (.runAsUser | tostring) + (.readOnlyRootFilesystem | tostring) + (.allowPrivilegeEscalation | tostring)' "$TMP/on.yaml" | tr '\n' ' ')" = "65534truefalse 65534truefalse "

[ "$FAIL" = 0 ] && echo "render: all cases passed" || { echo "render: FAILED"; exit 1; }
