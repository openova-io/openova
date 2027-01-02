#!/usr/bin/env bash
# ipsec-path-test.sh - the cloud-free test of two machines whose cluster encrypts with IPsec.
#
# A given machine whose kernel has no WireGuard gets IPsec from its first boot, and so does every
# machine that joins it. This test takes the machines, the network and the kit's Cilium of
# encrypted-path-test.sh beside it and gives Cilium the values that first boot writes
# (core/cmd/sovereign-ops/internal/firstboot/machine_encryption.go, ciliumMachineValues) and a key
# of the same form, made for this run. The kernel under the machines may have WireGuard: the test
# asserts that no machine has a WireGuard device and no node a WireGuard key, so it is not used.
# One Pod on each agent serves a known text to the other. While that runs, each agent counts every
# frame it sends on its node interface (wireread capture). In order:
#   up        the nodes are Ready, Cilium has rolled out, and both agents have the key 1;
#   path      a whole answer arrives Pod to Pod, both ways;
#   encrypted one fetch each way sends IPsec packets and no readable or inner one, within 120 s
#             (an agent learns the other's key after it is Ready);
#   transfer  while both agents count: 5 fetches each way, then the Secret gets the key 2 and
#             fetches go on, one a second in turn, until both agents have it, then 5 more each way;
#   reader    the same text between the machines' own addresses. IPsec covers Pods only, so it MUST
#             be seen readable: this is what the eye sees when nothing encrypts.
# PASS: every fetch arrived whole, both agents took the key 2, each agent sent IPsec packets, no
# agent sent a readable or inner packet, no frame was lost to the count, and the eye did see the
# text in the clear between the machines. A step before transfer that fails is an ERROR.
#
# Usage (from the repository root):
#   bash tests/hermetic/encrypted-path/ipsec-path-test.sh run          the case
#   bash tests/hermetic/encrypted-path/ipsec-path-test.sh down         remove machines and network
#   bash tests/hermetic/encrypted-path/ipsec-path-test.sh --self-test  the verdict and the values only
# It needs what encrypted-path-test.sh needs, and go. Exit codes: 0 passed; 1 failed or could not
# run; 2 wrong usage. The key is in the work folder of the run only, never in results/.
set -euo pipefail
# shellcheck source=tests/hermetic/encrypted-path/encrypted-path-test.sh
source "$(dirname "${BASH_SOURCE[0]}")/encrypted-path-test.sh"

WIREREAD="$ROOT/tests/hermetic/encrypted-path/wireread"
POD_PORT=18122
# How long the agents count. The kubelet brings a changed Secret into a Pod within about 90 s.
CAPTURE=240
ROTATE_LIMIT=180

# key ID: a line as the first boot writes it (newKeyLine).
key() { printf '%s+ rfc4106(gcm(aes)) %s 128\n' "$1" "$(od -An -v -N20 -tx1 /dev/urandom | tr -d ' \n')"; }

# secret ID: the Secret the agents mount, with a new key of that number.
secret() {
  printf 'apiVersion: v1\nkind: Secret\nmetadata:\n  name: cilium-ipsec-keys\n  namespace: kube-system\ntype: Opaque\nstringData:\n  keys: "%s"\n' "$(key "$1")"
}

# ipsec_values: the values the first boot writes, nothing beside them.
ipsec_values() { printf 'cilium:\n  encryption:\n    enabled: true\n    type: ipsec\n    nodeEncryption: false\n'; }

# ipsec_config_ok FILE: the rendered cilium-config encrypts with IPsec and with nothing else.
ipsec_config_ok() {
  local doc kv
  doc=$(config_doc "$1")
  for kv in 'enable-ipsec: "true"' 'ipsec-key-file: /etc/ipsec/keys' 'routing-mode: "native"' "mtu: \"$NODE_MTU\""; do
    grep -q -x -F "  $kv" <<< "$doc" || { echo "missing: $kv"; return 1; }
  done
  if grep -q -E '^  (enable-wireguard|encrypt-node): "true"$' <<< "$doc"; then echo "WireGuard is on too"; return 1; fi
  echo "cilium-config: IPsec alone, native routing, mtu $NODE_MTU"
}

# field LINE NAME: a number of a line of wireread capture; nothing when it is not there.
field() { sed -n "s/^capture .*\b$2=\([0-9][0-9]*\)\b.*/\1/p" <<< "$1"; }

# sealed LINE: the agent sent IPsec packets and nothing that could be read, and no frame was missed.
sealed() {
  local esp
  esp=$(field "$1" esp)
  [ -n "$esp" ] && [ "$esp" -gt 0 ] && [ "$(field "$1" readable)" = 0 ] && [ "$(field "$1" inner)" = 0 ] && [ "$(field "$1" lost)" = 0 ]
}

# sees LINE: the eye read the text.
sees() {
  local n
  n=$(field "$1" readable)
  [ -n "$n" ] && [ "$n" -gt 0 ]
}

# ipsec_verdict READY FAILED ROTATED LINE1 LINE2 READER: PASS, FAIL or ERROR.
ipsec_verdict() {
  if [ "$1" != yes ]; then echo ERROR; return 0; fi
  if [ "$2" -eq 0 ] && [ "$3" = yes ] && sealed "$4" && sealed "$5" && sees "$6"; then echo PASS; else echo FAIL; fi
}

ipsec_self_test() {
  local fails=0 t good bad
  t=$(mktemp -d)
  ok() { if [ "$1" = "$2" ]; then echo "ok    $3"; else echo "FAIL  $3 (got '$1', want '$2')"; fails=$((fails + 1)); fi; }
  good="capture readable=0 inner=0 esp=900 other=40 lost=0"
  bad="capture readable=12 inner=3 esp=900 other=40 lost=0"
  ok "$(ipsec_verdict yes 0 yes "$good" "$good" "$bad")" PASS "passes when all is sealed and the eye can read"
  ok "$(ipsec_verdict no 0 yes "$good" "$good" "$bad")" ERROR "a path that never came up is an error"
  ok "$(ipsec_verdict yes 1 yes "$good" "$good" "$bad")" FAIL "fails when one fetch did not arrive"
  ok "$(ipsec_verdict yes 0 no "$good" "$good" "$bad")" FAIL "fails when an agent did not take the next key"
  ok "$(ipsec_verdict yes 0 yes "${good/readable=0/readable=1}" "$good" "$bad")" FAIL "fails when the first agent sent readable packets"
  ok "$(ipsec_verdict yes 0 yes "$good" "$bad" "$bad")" FAIL "fails when the second agent sent readable packets"
  ok "$(ipsec_verdict yes 0 yes "$good" "${good/inner=0/inner=1}" "$bad")" FAIL "fails on one packet between the Pods outside IPsec"
  ok "$(ipsec_verdict yes 0 yes "$good" "${good/esp=900/esp=0}" "$bad")" FAIL "fails when an agent sent no IPsec packet"
  ok "$(ipsec_verdict yes 0 yes "$good" "${good/lost=0/lost=2}" "$bad")" FAIL "fails when frames were not counted"
  ok "$(ipsec_verdict yes 0 yes "$good" "" "$bad")" FAIL "fails when an agent counted nothing"
  ok "$(ipsec_verdict yes 0 yes "$good" "$good" "$good")" FAIL "fails when the eye reads nothing where nothing is encrypted"

  ok "$(key 2 | grep -c -E '^2\+ rfc4106\(gcm\(aes\)\) [0-9a-f]{40} 128$')" 1 "a key has the form the first boot writes"
  ok "$([ "$(key 1)" != "$(key 1)" ] && echo yes)" yes "two keys differ"
  printf -- '---\nkind: ConfigMap\nmetadata:\n  name: cilium-config\ndata:\n  enable-ipsec: "true"\n  ipsec-key-file: /etc/ipsec/keys\n  routing-mode: "native"\n  mtu: "%s"\n' "$NODE_MTU" > "$t/cfg"
  ok "$(ipsec_config_ok "$t/cfg" > /dev/null && echo yes || echo no)" yes "a render with IPsec alone holds"
  { cat "$t/cfg"; echo '  enable-wireguard: "true"'; } > "$t/cfg2"
  ok "$(ipsec_config_ok "$t/cfg2" > /dev/null && echo yes || echo no)" no "a render with both does not"
  grep -v enable-ipsec "$t/cfg" > "$t/cfg3"
  ok "$(ipsec_config_ok "$t/cfg3" > /dev/null && echo yes || echo no)" no "a render without IPsec does not"
  ok "$(ipsec_values | sed -n 's/^    \([a-zA-Z]*: .*\)/\1/p' | paste -s -d ' ' -)" "enabled: true type: ipsec nodeEncryption: false" "the values are the first boot's"
  rm -rf "$t"
  echo "self-test: $fails failed"
  [ "$fails" -eq 0 ]
}

# have_key ID: both agents say that they encrypt with that key, and neither has one of WireGuard.
have_key() {
  local n
  for n in "$W1" "$W2"; do
    [ "$(kc get ciliumnode "$n" -o jsonpath='{.spec.encryption.key}/{.metadata.annotations.network\.cilium\.io/wg-pub-key}')" = "$1/" ] || return 1
  done
}

no_wireguard_device() {
  local n
  for n in "$W1" "$W2"; do [ "$(mtu_of "$n" cilium_wg0)" = none ] || return 1; done
}

# pods IMAGE: one server on each agent, on the Pod network, from an image the machines have.
pods() {
  local n
  for n in "$W1" "$W2"; do
    cat <<EOF
---
apiVersion: v1
kind: Pod
metadata: {name: $n, namespace: default}
spec:
  nodeName: $n
  automountServiceAccountToken: false
  tolerations: [{operator: Exists}]
  volumes: [{name: ept, hostPath: {path: /ept}}]
  containers:
    - name: server
      image: $1
      imagePullPolicy: IfNotPresent
      command: [/ept/wireread, serve, ":$POD_PORT"]
      volumeMounts: [{name: ept, mountPath: /ept, readOnly: true}]
EOF
  done
}

pod_ip() { kc get pod "$1" -o jsonpath='{.status.podIP}'; }
pod_fetch() { kc exec "$1" -- /ept/wireread fetch "http://$2:$POD_PORT/" 2>&1; }
# count NODE SECONDS A B
count() { "$ENGINE" exec "$1" /ept/wireread capture eth0 "$2" "$3" "$4"; }

# both: one fetch each way; counts what did not arrive in FAILED.
both() {
  pod_fetch "$W1" "$IP2" || { FAILED=$((FAILED + 1)); echo "fetch $W1 <- $W2 did not arrive"; }
  pod_fetch "$W2" "$IP1" || { FAILED=$((FAILED + 1)); echo "fetch $W2 <- $W1 did not arrive"; }
}

# probe: one fetch each way is sealed on both agents.
probe() {
  local l1 l2 bad=0
  count "$W1" 6 "$IP1" "$IP2" > "$WORK/probe1" & l1=$!
  count "$W2" 6 "$IP1" "$IP2" > "$WORK/probe2" & l2=$!
  sleep 2
  pod_fetch "$W1" "$IP2" > /dev/null || bad=1
  pod_fetch "$W2" "$IP1" > /dev/null || bad=1
  wait "$l1" && wait "$l2" && [ "$bad" = 0 ] &&
    sealed "$(grep '^capture' "$WORK/probe1")" && sealed "$(grep '^capture' "$WORK/probe2")"
}

# measure: the transfers, the next key, and the eye. Sets FAILED, ROTATED, LINE1, LINE2, READER.
measure() {
  local c1 c2 i start
  count "$W1" "$CAPTURE" "$IP1" "$IP2" > "$WORK/count1" 2>&1 & c1=$!
  count "$W2" "$CAPTURE" "$IP1" "$IP2" > "$WORK/count2" 2>&1 & c2=$!
  sleep 2
  for i in $(seq 1 "$TRIES"); do both; done
  secret 2 | "$ENGINE" exec -i "$CP" kubectl replace -f - > /dev/null || echo "the next key was not written"
  start=$SECONDS
  while ! have_key 2 && [ $((SECONDS - start)) -lt "$ROTATE_LIMIT" ]; do both; sleep 1; done
  if have_key 2; then ROTATED=yes; fi
  echo "the next key after $((SECONDS - start)) s: $ROTATED"
  for i in $(seq 1 "$TRIES"); do both; done
  wait "$c1" || true
  wait "$c2" || true
  LINE1=$(grep '^capture' "$WORK/count1" || true)
  LINE2=$(grep '^capture' "$WORK/count2" || true)
  echo "$W1 sent: $LINE1"
  echo "$W2 sent: $LINE2"
  "$ENGINE" exec -d "$W2" /ept/wireread serve ":$PORT" || true
  sleep 1
  count "$W2" 6 "$IP1" "$IP2" > "$WORK/reader" & c1=$!
  sleep 2
  "$ENGINE" exec "$W1" /ept/wireread fetch "http://$W2_IP:$PORT/" || echo "the fetch between the machines did not arrive"
  wait "$c1" || true
  READER=$(grep '^capture' "$WORK/reader" || true)
  echo "the eye, between the machines' own addresses: $READER"
}

ipsec_case() {
  local f m image v ready=no out
  CASE=ipsec FAILED=0 ROTATED=no LINE1="" LINE2="" READER="" IP1="" IP2=""
  m="$WORK/manifest-$CASE.yaml"
  f="$RES/case-$CASE.txt"
  mkdir -p "$RES/$CASE"
  : > "$f"
  (cd "$WIREREAD" && CGO_ENABLED=0 go build -o "$WORK/srv/wireread" .) || { log "wireread does not build"; return 1; }
  ipsec_values > "$WORK/values-ipsec.yaml"
  if ! render "$CASE" "$CP_IP" "$WORK/render.yaml" -f "$WORK/values-ipsec.yaml" 2>> "$f" || ! out=$(ipsec_config_ok "$WORK/render.yaml"); then
    echo "render no ${out:-}" >> "$f"
  else
    echo "render yes $out" >> "$f"
    (umask 077; { secret 1; echo ---; cat "$WORK/render.yaml"; } > "$m")
    image=$(sed -n 's/^[[:space:]]*image:[[:space:]]*"\{0,1\}\([^"]*\/cilium\/cilium:[^"]*\)"\{0,1\}[[:space:]]*$/\1/p' "$m" | head -1)
    if up 2>> "$f" && wait_for 120 have_key 1 && no_wireguard_device; then
      echo "up yes, both agents have the key 1, no WireGuard device" >> "$f"
      pods "$image" | "$ENGINE" exec -i "$CP" kubectl apply -f - > /dev/null
      if kc wait --for=condition=Ready pod "$W1" "$W2" --timeout=180s > /dev/null 2>> "$f"; then
        IP1=$(pod_ip "$W1") IP2=$(pod_ip "$W2")
        if wait_for "$PATH_LIMIT" pod_fetch "$W1" "$IP2" && wait_for "$PATH_LIMIT" pod_fetch "$W2" "$IP1"; then
          echo "path yes" >> "$f"
          if wait_for "$ENCRYPTED_LIMIT" probe; then ready=yes; fi
          echo "encrypted $ready" >> "$f"
        else
          echo "path no" >> "$f"
        fi
      fi
    else
      echo "up no" >> "$f"
    fi
  fi
  if [ "$ready" = yes ]; then measure >> "$f" 2>&1; fi
  evidence
  v=$(ipsec_verdict "$ready" "$FAILED" "$ROTATED" "$LINE1" "$LINE2" "$READER")
  echo "verdict $v fetches_failed=$FAILED" >> "$f"
  cat "$f"
  if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
    { echo "### Two machines with IPsec (cloud-free)"; echo; echo '```'; cat "$f"; echo '```'; } >> "$GITHUB_STEP_SUMMARY"
  fi
  down
  [ "$v" = PASS ]
}

case "${1:-}" in
  --self-test) ipsec_self_test ;;
  down) down ;;
  run)
    mkdir -p "$WORK" "$RES"
    prepare || exit 1
    ipsec_case
    ;;
  *) log "usage: $0 run | down | --self-test"; exit 2 ;;
esac
