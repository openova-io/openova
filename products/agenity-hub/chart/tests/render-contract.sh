#!/usr/bin/env bash
# bp-agenity-hub: what the rendered chart must hold.
#   1. the plain defaults render the ServiceAccount alone, half an answer or a
#      wrong one is refused with the name of the missing value
#   2. no Secret object, no value of one, and the hub's own secret only as a
#      file from the secret store, by the role of its own account; a higher
#      epoch is a new path
#   3. without that file the hub does not start: the mount is required and the
#      start command ends with 78 before it reaches the program
#   4. no port on the nodes, and the load balancer carries each relay port
#   5. default-deny with exactly the named openings
#   6. the caller's address from a header only where the value turns it on
#   7. both images from the Sovereign's registry where the value names it
# Usage: bash products/agenity-hub/chart/tests/render-contract.sh [chart dir]
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }
render() { helm template hub "$CHART_DIR" --namespace acme --api-versions cilium.io/v2 "$@"; }
same() { [ "$2" = "$3" ] || fail "$1: want [$3], got [$2]"; }
refused() { # refused <word of the message> <helm arguments>
  local word="$1"; shift
  if render "$@" >"$TMP/refused" 2>&1; then fail "rendered, but must be refused: $*"; fi
  grep -qF -- "$word" "$TMP/refused" || fail "refused without naming '$word': $(tail -n 1 "$TMP/refused")"
}

ON=(-f "$CHART_DIR/ci/render-values.yaml")
R="$TMP/on.yaml"
render "${ON[@]}" >"$R"
# One document per file: a yq list expression answers once per document it reads.
D="$TMP/deployment.yaml"
yq -N 'select(.kind == "Deployment")' "$R" >"$D"
L="$TMP/load-balancer.yaml"
yq -N 'select(.kind == "Service" and .spec.type == "LoadBalancer")' "$R" >"$L"
[ -s "$D" ] && [ -s "$L" ] || fail "no Deployment or no load balancer in the render"
HUB=".spec.template.spec.containers[0]"

# 1
render >"$TMP/default.yaml"
same "kinds at the defaults" "$(yq -N 'select(.) | .kind' "$TMP/default.yaml" | xargs)" "ServiceAccount"
refused relay.publicAddress --set 'httpRoute.hostnames={hub.example.com}'
refused httpRoute.hostnames --set relay.publicAddress=203.0.113.10
refused relay.publicAddress "${ON[@]}" --set relay.publicAddress=hub.example.com
refused relay.publicAddress "${ON[@]}" --set relay.publicAddress=203.0.113.256
refused relay.minPort "${ON[@]}" --set relay.minPort=50000
refused "more than 100 ports" "${ON[@]}" --set relay.maxPort=50160
refused "mounted value" "${ON[@]}" --set generatedSecrets.turn-secret.delivery=secret
echo "ok: defaults and refusals"

# 2
same "Secret objects" "$(yq -N 'select(.kind == "Secret") | .metadata.name' "$R" | xargs)" ""
same "secretObjects" "$(yq -N 'select(.kind == "SecretProviderClass") | .spec | has("secretObjects")' "$R")" "false"
same "references to a Secret in a variable" "$(yq -N "$HUB | [.env[] | select(has(\"valueFrom\"))] + (.envFrom // []) | length" "$D")" "0"
same "the secret as a literal" "$(yq -N "$HUB | [.env[] | select(.name == \"CHEPHERD_HUB_TURN_SECRET\")] | length" "$D")" "0"
SA="$(yq -N ".spec.template.spec.serviceAccountName" "$D")"
OBJECTS="$(yq -N 'select(.kind == "SecretProviderClass") | .spec.parameters.objects' "$R")"
grep -qxF "  secretPath: mounted/data/acme/sa/$SA/turn-secret/e1" <<<"$OBJECTS" || fail "the secret is not at the path of the hub's own account $SA"
same "the store's role" "$(yq -N 'select(.kind == "SecretProviderClass") | .spec.parameters.roleName' "$R")" "workload"
render "${ON[@]}" --set generatedSecrets.turn-secret.epoch=2 >"$TMP/epoch.yaml"
OBJECTS="$(yq -N 'select(.kind == "SecretProviderClass") | .spec.parameters.objects' "$TMP/epoch.yaml")"
grep -qxF "  secretPath: mounted/data/acme/sa/$SA/turn-secret/e2" <<<"$OBJECTS" || fail "epoch 2 does not give the hub a new secret"
echo "ok: no Secret and no value of one"

# 3
same "CSI volume" "$(yq -N ".spec.template.spec.volumes[] | select(.name == \"secrets\") | .csi.driver" "$D")" "secrets-store.csi.k8s.io"
same "mount" "$(yq -N "$HUB | .volumeMounts[] | select(.name == \"secrets\") | .mountPath" "$D")" "/var/run/secrets/openova"
same "runAsNonRoot" "$(yq -N ".spec.template.spec.securityContext.runAsNonRoot" "$D")" "true"
same "command" "$(yq -N "$HUB | .command | join(\" \")" "$D")" "/bin/sh -c"
yq -N "$HUB | .args[0]" "$D" >"$TMP/start.raw"
# The same text with the folder and the program moved into this test's folder.
mkdir "$TMP/files"
printf '#!/bin/sh\nprintf "started with %%s" "$CHEPHERD_HUB_TURN_SECRET"\n' >"$TMP/hub"
chmod +x "$TMP/hub"
sed -e "s#/var/run/secrets/openova#$TMP/files#g" -e "s#/chepherd-hub#$TMP/hub#g" "$TMP/start.raw" >"$TMP/start.sh"
code=0; sh "$TMP/start.sh" >"$TMP/out" 2>&1 || code=$?
same "exit without the secret's file" "$code" "78"
grep -q "started" "$TMP/out" && fail "the hub started without the secret's file"
printf 'placeholder' >"$TMP/files/turn-secret"
same "start with the file" "$(sh "$TMP/start.sh")" "started with placeholder"
echo "ok: no start without the secret's file"

# 4
if grep -qi 'type: *NodePort' "$R"; then fail "a Service of type NodePort"; fi
same "node ports that are not 0" "$(yq -N 'select(.kind == "Service") | .spec.ports[] | select((.nodePort // 0) != 0) | .name' "$R" | xargs)" ""
same "allocateLoadBalancerNodePorts" "$(yq -N ".spec.allocateLoadBalancerNodePorts" "$L")" "false"
same "externalTrafficPolicy" "$(yq -N ".spec.externalTrafficPolicy" "$L")" "Local"
same "relay ports without nodePort 0" "$(yq -N "[.spec.ports[] | select(has(\"nodePort\") | not)] | length" "$L")" "0"
same "relay ports" "$(yq -N ".spec.ports[].port" "$L" | xargs)" "3478 $(seq -s ' ' 49160 49199)"
same "protocols" "$(yq -N ".spec.ports[].protocol" "$L" | sort -u)" "UDP"
same "range in the program" "$(yq -N "$HUB | .env[] | select(.name | test(\"RELAY_M\")) | .value" "$D" | xargs)" "49160 49199"
echo "ok: the relay's way in, without a port on the nodes"

# 5
NP='select(.kind == "NetworkPolicy")'
same "directions" "$(yq -N "$NP | .spec.policyTypes | join(\" \")" "$R")" "Ingress Egress"
same "ingress" "$(yq -N "$NP | .spec.ingress[].ports[] | .protocol + \" \" + (.port | tostring) + \"-\" + ((.endPort // .port) | tostring)" "$R" | xargs)" "UDP 3478-3478 UDP 49160-49199"
same "egress" "$(yq -N "$NP | .spec.egress[].ports[] | .protocol + \" \" + (.port | tostring) + \"-\" + ((.endPort // .port) | tostring)" "$R" | xargs)" "UDP 1024-65535 UDP 53-53 TCP 53-53"
CLOSED="$(yq -N "$NP | .spec.egress[].to[].ipBlock.except[]" "$R")"
for range in 10.0.0.0/8 172.16.0.0/12 192.168.0.0/16 100.64.0.0/10 169.254.0.0/16 127.0.0.0/8; do
  grep -qxF "$range" <<<"$CLOSED" || fail "the relay may send to $range"
done
CNP='select(.kind == "CiliumNetworkPolicy")'
same "the gateway's opening" "$(yq -N "$CNP | .spec.ingress[] | (.fromEntities | join(\" \")) + \" \" + .toPorts[0].ports[0].port" "$R")" "ingress 8443"
echo "ok: default-deny and its openings"

# 6
FROM="$HUB | [.env[] | select(.name == \"CHEPHERD_HUB_ADDRESS_FROM\") | .value] | join(\" \")"
same "header, default" "$(yq -N "$FROM" "$D")" ""
render "${ON[@]}" --set forwardedAddress.enabled=true |
  yq -N 'select(.kind == "Deployment")' >"$TMP/forwarded.yaml"
same "header, on" "$(yq -N "$FROM" "$TMP/forwarded.yaml")" "X-Forwarded-For"
echo "ok: the forwarded address is off by default"

# 7
IMAGES=".spec.template.spec | .initContainers[0].image + \" \" + .containers[0].image"
same "images" "$(yq -N "$IMAGES" "$D")" "docker.io/library/busybox:1.36.1-musl ghcr.io/agenity-org/agenity-hub:v0.18.1"
render "${ON[@]}" --set global.imageRegistry=registry.example.com |
  yq -N 'select(.kind == "Deployment")' >"$TMP/registry.yaml"
same "images, own registry" "$(yq -N "$IMAGES" "$TMP/registry.yaml")" "registry.example.com/proxy-dockerhub/library/busybox:1.36.1-musl registry.example.com/proxy-ghcr/agenity-org/agenity-hub:v0.18.1"
refused quay.io/other/shell "${ON[@]}" --set global.imageRegistry=registry.example.com --set shellImage=quay.io/other/shell:1
echo "ok: the Sovereign's own registry"
echo "PASS"
