#!/usr/bin/env bash
# bp-sovereign-tls-vars render gate (Refs #5187).
#
# Asserts the chart's load-bearing rules — the SAME contract the removed
# products/catalyst/chart/templates/sovereign-tls-vars-cm.yaml template
# satisfied, now on its own dedicated (always-on, every-region) chart:
#
#   1. Default render (global.sovereignFQDN empty) → ZERO resources
#      (Catalyst-Zero / not-yet-provisioned safe-empty shape).
#   2. Single-zone render (parentZones empty, only sovereignFQDN set) →
#      exactly 1 ConfigMap named sovereign-tls-vars in flux-system,
#      carrying PARENT_DOMAINS_LISTENERS_YAML with bare "https"/"http"
#      listener names + CONSOLE_LISTENERS_YAML with SPECIFIC per-host
#      listeners (console-/api-/marketplace-https+http hostnamed to the
#      exact 2-label endpoint, NEVER `*.<fqdn>` — #5341), all referencing
#      the per-prov wildcard Secret.
#   3. Multi-zone render (2 parentZones) → per-zone-sanitised listener
#      names, org-pool zone bound to its OWN per-zone Secret (#3376).
#   4. consoleGateway port overrides (Huawei hostNetwork 8443/8080) flow
#      into CONSOLE_LISTENERS_YAML (#4706).
#   5. sharedGateway port overrides move every shared listener and no
#      console listener; bad ports fail the render (NET-257).
#   6. Every listener names a host and admits routes from exactly the
#      namespaces of routeNamespaces, or a plain-HTTP one of the shared
#      Gateway from the Gateway's own namespace alone; an empty list fails
#      the render (SEC-648).
#   7. The variables of what stands in front of the shared Gateway hold
#      every zone, certificate and the HTTP port of its listeners (NET-633);
#      those of the console Gateway its exact hosts and its certificate, on
#      whatever ports (NET-634).
#   8. The Kustomizations that bring the firewall render with two inner ports
#      and not with 443 / 80 (ADR-0050), nor with the console Gateway's
#      8443 / 8080 (NET-634).
#
# Usage: bash tests/sovereign-tls-vars-render.sh [CHART_DIR]
#
# CI consumes this via blueprint-release.yaml's `tests/*.sh` gate (the
# chart is annotated catalyst.openova.io/smoke-render-mode: default-off,
# so the generic smoke-render step expects a short default render and
# this script covers the enabled-render path per that gate's contract).

set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

cd "$CHART_DIR"

# ── Case 1: default render (empty sovereignFQDN) → ZERO resources ──
echo "[render] Case 1: default render (global.sovereignFQDN empty) emits ZERO resources"
helm template smoke-sovereign-tls-vars . > "$TMP/disabled.yaml" 2> "$TMP/disabled.err" || {
  echo "FAIL: default render errored:" >&2
  cat "$TMP/disabled.err" >&2
  exit 1
}
KINDS=$(grep -cE "^kind: " "$TMP/disabled.yaml" || true)
if [ "$KINDS" -ne 0 ]; then
  echo "FAIL: default render produced $KINDS resource(s); expected 0." >&2
  grep -E "^kind: " "$TMP/disabled.yaml" >&2
  exit 1
fi
echo "  PASS"

# ── Case 2: single-zone render ──────────────────────────────────────
echo "[render] Case 2: single-zone render (only global.sovereignFQDN set)"
helm template smoke-sovereign-tls-vars . \
  --set global.sovereignFQDN=t99.omani.works \
  > "$TMP/single.yaml" 2> "$TMP/single.err" || {
  echo "FAIL: single-zone render errored:" >&2
  cat "$TMP/single.err" >&2
  exit 1
}
if [ "$(grep -cE '^kind: ConfigMap$' "$TMP/single.yaml")" != "1" ]; then
  echo "FAIL: expected exactly 1 ConfigMap." >&2
  grep -E "^kind: " "$TMP/single.yaml" >&2
  exit 1
fi
grep -qE '^  name: sovereign-tls-vars$' "$TMP/single.yaml" || {
  echo "FAIL: ConfigMap name != sovereign-tls-vars." >&2
  exit 1
}
grep -qE '^  namespace: flux-system$' "$TMP/single.yaml" || {
  echo "FAIL: ConfigMap not rendered into flux-system." >&2
  exit 1
}
grep -q 'PARENT_DOMAINS_LISTENERS_YAML:' "$TMP/single.yaml" || {
  echo "FAIL: missing PARENT_DOMAINS_LISTENERS_YAML key." >&2
  exit 1
}
grep -q 'CONSOLE_LISTENERS_YAML:' "$TMP/single.yaml" || {
  echo "FAIL: missing CONSOLE_LISTENERS_YAML key." >&2
  exit 1
}
# Single zone → bare "https"/"http" listener names (escaped inside the
# quoted+escaped JSON string Helm emits).
grep -q '\\"name\\":\\"https\\"' "$TMP/single.yaml" || {
  echo "FAIL: single-zone PARENT_DOMAINS_LISTENERS_YAML missing bare 'https' listener name." >&2
  cat "$TMP/single.yaml" >&2
  exit 1
}
# NET-635: the bare host has its own listener; no wildcard matches it.
APEX='\\"hostname\\":\\"t99\.omani\.works\\",\\"name\\":\\"apex-https\\"'
grep -q "PARENT_DOMAINS_LISTENERS_YAML:.*$APEX" "$TMP/single.yaml" || {
  echo "FAIL: PARENT_DOMAINS_LISTENERS_YAML has no listener apex-https for the bare host t99.omani.works." >&2
  cat "$TMP/single.yaml" >&2
  exit 1
}
# CONSOLE_LISTENERS_YAML (#5341) — the dedicated console gateway MUST hostname
# each listener to the SPECIFIC operator endpoint it serves (console./api./
# marketplace.<fqdn>), NEVER the apex wildcard `*.<fqdn>`. A wildcard here made
# the console CEC's cilium-envoy filter chain claim every `*.<fqdn>` TLS
# handshake, colliding with the shared gateway's own `*.<fqdn>` chain and
# 404'ing ~50% of every OTHER subdomain (e.g. mcp.<fqdn>).
CONSOLE_LINE="$(grep 'CONSOLE_LISTENERS_YAML:' "$TMP/single.yaml")"
for want in \
  '\\"name\\":\\"console-https\\"' \
  '\\"hostname\\":\\"console.t99.omani.works\\"' \
  '\\"name\\":\\"api-https\\"' \
  '\\"hostname\\":\\"api.t99.omani.works\\"' \
  '\\"name\\":\\"marketplace-https\\"' \
  '\\"hostname\\":\\"marketplace.t99.omani.works\\"'; do
  grep -q "$want" <<<"$CONSOLE_LINE" || {
    echo "FAIL: CONSOLE_LISTENERS_YAML missing expected #5341 token: $want" >&2
    echo "$CONSOLE_LINE" >&2
    exit 1
  }
done
# Every listener of the console Gateway names HTTPRoute as its one kind, and
# keeps the selector of the namespaces.
LISTENERS=$({ grep -o '\\"hostname\\":' <<<"$CONSOLE_LINE" || true; } | wc -l)
KINDS=$({ grep -o '\\"allowedRoutes\\":{\\"kinds\\":\[{\\"kind\\":\\"HTTPRoute\\"}\],\\"namespaces\\":{\\"from\\":\\"Selector\\"' <<<"$CONSOLE_LINE" || true; } | wc -l)
if [ "$LISTENERS" -ne 6 ] || [ "$KINDS" -ne 6 ]; then
  echo "FAIL: $KINDS of $LISTENERS console listeners name HTTPRoute as their one kind; want 6 of 6." >&2
  echo "$CONSOLE_LINE" >&2
  exit 1
fi
# Collision guard: the console listener set must carry NO `*.<fqdn>` hostname.
if grep -q '\\"hostname\\":\\"\*\.t99\.omani\.works\\"' <<<"$CONSOLE_LINE"; then
  echo "FAIL: CONSOLE_LISTENERS_YAML still carries a wildcard '*.t99.omani.works' hostname — the #5341 gateway collision is back." >&2
  echo "$CONSOLE_LINE" >&2
  exit 1
fi
grep -q '\\"name\\":\\"sovereign-wildcard-tls-t99-omani-works\\"' "$TMP/single.yaml" || {
  echo "FAIL: listener certificateRefs does not target the per-prov wildcard Secret sovereign-wildcard-tls-t99-omani-works." >&2
  exit 1
}
echo "  PASS"

# ── Case 3: multi-zone render (org-pool zone, own per-zone Secret) ──
echo "[render] Case 3: multi-zone render — org-pool zone binds its OWN per-zone Secret (#3376)"
helm template smoke-sovereign-tls-vars . \
  --set global.sovereignFQDN=t99.omani.works \
  --set 'parentZones[0].name=t99.omani.works' \
  --set 'parentZones[0].role=primary' \
  --set 'parentZones[1].name=omani.homes' \
  --set 'parentZones[1].role=org-pool' \
  > "$TMP/multi.yaml" 2> "$TMP/multi.err" || {
  echo "FAIL: multi-zone render errored:" >&2
  cat "$TMP/multi.err" >&2
  exit 1
}
grep -q '\\"name\\":\\"https-omani-homes\\"' "$TMP/multi.yaml" || {
  echo "FAIL: multi-zone render missing sanitised 'https-omani-homes' listener name." >&2
  cat "$TMP/multi.yaml" >&2
  exit 1
}
grep -q '\\"name\\":\\"sovereign-wildcard-tls-omani-homes\\"' "$TMP/multi.yaml" || {
  echo "FAIL: org-pool zone (omani.homes) must bind its OWN per-zone Secret sovereign-wildcard-tls-omani-homes, not the primary cert (#3376)." >&2
  exit 1
}
echo "  PASS"

# ── Case 4: consoleGateway port override (#4706 Huawei hostNetwork) ─
echo "[render] Case 4: consoleGateway httpsPort/httpPort override flows into CONSOLE_LISTENERS_YAML"
helm template smoke-sovereign-tls-vars . \
  --set global.sovereignFQDN=t99.omani.works \
  --set consoleGateway.httpsPort=8443 \
  --set consoleGateway.httpPort=8080 \
  > "$TMP/consoleport.yaml" 2> "$TMP/consoleport.err" || {
  echo "FAIL: consoleGateway port-override render errored:" >&2
  cat "$TMP/consoleport.err" >&2
  exit 1
}
grep -q '\\"port\\":8443' "$TMP/consoleport.yaml" || {
  echo "FAIL: CONSOLE_LISTENERS_YAML did not pick up consoleGateway.httpsPort=8443." >&2
  cat "$TMP/consoleport.yaml" >&2
  exit 1
}
grep -q '\\"port\\":8080' "$TMP/consoleport.yaml" || {
  echo "FAIL: CONSOLE_LISTENERS_YAML did not pick up consoleGateway.httpPort=8080." >&2
  exit 1
}
echo "  PASS"

# ── Case 5: sharedGateway port override (NET-257 firewall front) ────
# The shared listeners take sharedGateway.httpsPort / .httpPort, every one
# of them (zone pairs and the per-prov pair); the console listeners keep
# their own ports; ports out of range or equal fail the render.
echo "[render] Case 5: sharedGateway httpsPort/httpPort flows into every PARENT_DOMAINS_LISTENERS_YAML listener"
shared_ports() {
  grep -E '^  PARENT_DOMAINS_LISTENERS_YAML: ' "$1" | grep -oE '\\"port\\":[0-9]+' | sort | uniq -c | tr -s ' ' | sed 's/^ //'
}
helm template smoke-sovereign-tls-vars . \
  --set global.sovereignFQDN=t99.omani.works \
  --set 'parentZones[0].name=omani.works' \
  --set 'parentZones[0].role=primary' \
  --set 'parentZones[1].name=omani.homes' \
  --set 'parentZones[1].role=org-pool' \
  > "$TMP/shareddefault.yaml" 2> "$TMP/shareddefault.err" || {
  echo "FAIL: sharedGateway default render errored:" >&2
  cat "$TMP/shareddefault.err" >&2
  exit 1
}
# Three pairs, and apex-https for the bare host.
want_default=$(printf '4 \\"port\\":443\n3 \\"port\\":80')
got=$(shared_ports "$TMP/shareddefault.yaml")
[ "$got" = "$want_default" ] || {
  echo "FAIL: default shared listener ports: want 4 x 443 and 3 x 80, got:" >&2
  echo "$got" >&2
  exit 1
}
helm template smoke-sovereign-tls-vars . \
  --set global.sovereignFQDN=t99.omani.works \
  --set 'parentZones[0].name=omani.works' \
  --set 'parentZones[0].role=primary' \
  --set 'parentZones[1].name=omani.homes' \
  --set 'parentZones[1].role=org-pool' \
  --set sharedGateway.httpsPort=8444 \
  --set sharedGateway.httpPort=8081 --set sharedGateway.frontReady=true \
  > "$TMP/sharedport.yaml" 2> "$TMP/sharedport.err" || {
  echo "FAIL: sharedGateway port-override render errored:" >&2
  cat "$TMP/sharedport.err" >&2
  exit 1
}
want_moved=$(printf '3 \\"port\\":8081\n4 \\"port\\":8444')
got=$(shared_ports "$TMP/sharedport.yaml")
[ "$got" = "$want_moved" ] || {
  echo "FAIL: moved shared listener ports: want 4 x 8444 and 3 x 8081 and no other port, got:" >&2
  echo "$got" >&2
  exit 1
}
# NET-629: the inner ports alone move nothing. Until the front was seen on the
# public ports the listeners and the redirect keep 443 / 80.
helm template smoke-sovereign-tls-vars . --set global.sovereignFQDN=t99.omani.works \
  --set 'parentZones[0].name=omani.works' --set 'parentZones[1].name=omani.homes' --set 'parentZones[1].role=org-pool' \
  --set sharedGateway.httpsPort=8444 --set sharedGateway.httpPort=8081 > "$TMP/sharedwaits.yaml"
got="$(shared_ports "$TMP/sharedwaits.yaml") $(grep -c 'SHARED_GATEWAY_HTTP_PORT: "80"' "$TMP/sharedwaits.yaml")"
[ "$got" = "$(printf '4 \\"port\\":443\n3 \\"port\\":80') 1" ] || {
  echo "FAIL: the front was not seen yet: want the shared listeners on 443 / 80, got: $got" >&2
  exit 1
}
# NET-623: a plain-HTTP listener admits only the Gateway's own namespace, an
# https one the route namespaces, and the redirect is told the plain port.
# Each line below is one listener: its rule of admission, then its protocol.
shared_admission() {
  grep -E '^  PARENT_DOMAINS_LISTENERS_YAML: ' "$1" | sed 's/{\\"allowedRoutes/\n&/g' \
    | sed -nE 's/^.*\\"from\\":\\"([A-Za-z]+)\\".*\\"protocol\\":\\"([A-Z]+)\\".*$/\1 \2/p' | sort | uniq -c | sed 's/^ *//'
  grep -E '^  SHARED_GATEWAY_HTTP_PORT: ' "$1" || echo "  no SHARED_GATEWAY_HTTP_PORT"
}
for want in "shareddefault 80" "sharedport 8081"; do
  got=$(shared_admission "$TMP/${want% *}.yaml")
  [ "$got" = "$(printf '3 Same HTTP\n4 Selector HTTPS\n  SHARED_GATEWAY_HTTP_PORT: "%s"' "${want#* }")" ] || {
    echo "FAIL: ${want% *}: want 3 plain listeners for the Gateway's own namespace, 4 https ones for the route namespaces and the plain port ${want#* }, got:" >&2
    echo "$got" >&2
    exit 1
  }
done
console_ports=$(grep -E '^  CONSOLE_LISTENERS_YAML: ' "$TMP/sharedport.yaml" | grep -oE '\\"port\\":[0-9]+' | sort -u | paste -sd ' ')
[ "$console_ports" = '\"port\":443 \"port\":80' ] || {
  echo "FAIL: sharedGateway moved the console listeners too; they keep consoleGateway 443 / 80, got: $console_ports" >&2
  exit 1
}
# Refused: out of range, not a number, equal pair, a set 0 or empty value
# (only an absent key takes the default), and a moved port that is a
# consoleGateway port (the Huawei console's 8443 / 8080).
for bad in "sharedGateway.httpsPort=70000" "sharedGateway.httpPort=0x" "sharedGateway.httpsPort=8081" \
           "sharedGateway.httpsPort=0" "sharedGateway.httpsPort=" \
           "consoleGateway.httpsPort=8443,sharedGateway.httpsPort=8443"; do
  if helm template smoke-sovereign-tls-vars . \
      --set global.sovereignFQDN=t99.omani.works \
      --set sharedGateway.httpPort=8081 \
      --set "$bad" > /dev/null 2> "$TMP/sharedbad.err"; then
    echo "FAIL: $bad rendered; the chart must refuse it." >&2
    exit 1
  fi
  grep -q 'sharedGateway ports' "$TMP/sharedbad.err" || {
    echo "FAIL: $bad failed without the sharedGateway sentence:" >&2
    cat "$TMP/sharedbad.err" >&2
    exit 1
  }
done
# The two ports move together or not at all: with one of them left on its
# public port the firewall and the Gateway would both claim it, or nobody
# would. And neither may lie in the range Kubernetes hands out as node ports.
refuse_ports() { # refuse_ports <word of the sentence> <values>
  if helm template smoke-sovereign-tls-vars . --set global.sovereignFQDN=t99.omani.works \
      --set "$2" > /dev/null 2> "$TMP/sharedpair.err"; then
    echo "FAIL: $2 rendered; the chart must refuse it." >&2
    exit 1
  fi
  grep -q "sharedGateway ports.*$1" "$TMP/sharedpair.err" || {
    echo "FAIL: $2 failed without '$1':" >&2
    cat "$TMP/sharedpair.err" >&2
    exit 1
  }
}
refuse_ports 'move together' sharedGateway.httpsPort=8444
refuse_ports 'move together' sharedGateway.httpPort=8081
refuse_ports 'move together' sharedGateway.httpsPort=8444,sharedGateway.httpPort=80
refuse_ports 'below 30000' sharedGateway.httpsPort=30443,sharedGateway.httpPort=30080
refuse_ports 'below 30000' sharedGateway.httpsPort=8444,sharedGateway.httpPort=30000
refuse_ports 'below 30000' sharedGateway.httpsPort=32767,sharedGateway.httpPort=8081
helm template smoke-sovereign-tls-vars . \
  --set global.sovereignFQDN=t99.omani.works \
  --set consoleGateway.httpsPort=8443 --set consoleGateway.httpPort=8080 \
  --set sharedGateway.httpsPort=8444 --set sharedGateway.httpPort=8081 \
  > /dev/null 2> "$TMP/sharedhuawei.err" || {
  echo "FAIL: shared 8444 / 8081 beside the console's 8443 / 8080 must render:" >&2
  cat "$TMP/sharedhuawei.err" >&2
  exit 1
}
# The console Gateway's two ports move together too, off a public pair to two
# inner ports that nobody else has.
refuse_console() { # refuse_console <word of the sentence> <https> <http> [values]
  if helm template smoke-sovereign-tls-vars . --set global.sovereignFQDN=t99.omani.works \
      --set "consoleGateway.httpsPort=$2,consoleGateway.httpPort=$3${4:+,$4}" > /dev/null 2> "$TMP/consolepair.err"; then
    echo "FAIL: consoleGateway $2 / $3 ${4:-} rendered; the chart must refuse it." >&2
    exit 1
  fi
  grep -q "Gateway ports.*$1" "$TMP/consolepair.err" || {
    echo "FAIL: consoleGateway $2 / $3 ${4:-} failed without '$1':" >&2
    cat "$TMP/consolepair.err" >&2
    exit 1
  }
}
refuse_console 'move together' 8445 8080
refuse_console 'move together' 8443 8082
refuse_console 'move together' 443 8080
refuse_console 'move together' 8080 8443
refuse_console 'must be 1-29999' 30443 30080
refuse_console 'must be 1-29999' -1 8082
refuse_console 'must differ' 8445 8445
refuse_console 'must differ' 8444 8082 sharedGateway.httpsPort=8444,sharedGateway.httpPort=8081
refuse_console 'must differ' 8445 8081 sharedGateway.httpsPort=8444,sharedGateway.httpPort=8081
echo "  PASS"

# ── Case 6: a host belongs to one owner (SEC-648) ───────────────────
# The admission policy route-host-ownership reads the owner of a host from the
# listener that carries it, so a listener without a host, or one that admits
# more than the platform's namespaces, would give a platform host away.
# A plain-HTTP listener of the shared Gateway may admit the Gateway's own
# namespace alone, where the redirect to https lives; never more.
echo "[render] Case 6: every listener names a host and admits only the platform's namespaces"
want=$(yq -o=json -I=0 '.routeNamespaces' values.yaml)
for render in single sharedport; do
  for key in PARENT_DOMAINS_LISTENERS_YAML CONSOLE_LISTENERS_YAML; do
    KEY="$key" yq 'select(.kind == "ConfigMap") | .data[strenv(KEY)]' "$TMP/$render.yaml" > "$TMP/listeners.yaml"
    count=$(yq 'length' "$TMP/listeners.yaml")
    [ "$count" -ge 2 ] || { echo "FAIL: $render $key holds $count listener(s); expected at least 2." >&2; exit 1; }
    hostless=$(yq '[.[] | select((.hostname // "") == "") | .name] | join(" ")' "$TMP/listeners.yaml")
    [ -z "$hostless" ] || { echo "FAIL: $render $key: listener(s) without a host: $hostless" >&2; exit 1; }
    own='.protocol == "HTTP" and .allowedRoutes.namespaces.from == "Same"'
    [ "$key" = PARENT_DOMAINS_LISTENERS_YAML ] || own=false
    got=$(yq -o=json -I=0 "[.[] | select(($own) | not) | .allowedRoutes.namespaces] | unique" "$TMP/listeners.yaml")
    [ "$got" = '[{"from":"Selector","selector":{"matchExpressions":[{"key":"kubernetes.io/metadata.name","operator":"In","values":'"$want"'}]}}]' ] || {
      echo "FAIL: $render $key: want every listener to admit exactly the namespaces $want, got: $got" >&2
      exit 1
    }
  done
done
if helm template smoke-sovereign-tls-vars . --set global.sovereignFQDN=t99.omani.works \
    --set 'routeNamespaces=null' > /dev/null 2> "$TMP/nons.err"; then
  echo "FAIL: a render without routeNamespaces must fail." >&2
  exit 1
fi
echo "  PASS"

# ── Case 7: the variables of the firewall front (NET-633) ───────────
# What stands in front of the shared Gateway answers for what its HTTPS
# listeners answer for: every zone, *.<zone> and <zone>, once, with the
# certificates those listeners name, the Sovereign's own first. The redirect
# of the plain-HTTP port (every host, NET-623) takes the port of the HTTP
# listeners.
echo "[render] Case 7: the front's host names, certificates and HTTP port are those of the shared listeners"
front_vars() {
  yq 'select(.kind == "ConfigMap" and .metadata.name == "sovereign-tls-vars") | .data | (.SHARED_GATEWAY_HTTP_PORT, .SHARED_FRONT_SERVER_NAMES, .SHARED_FRONT_CERTIFICATES)' "$1"
}
expect_front() {
  local got
  got="$(front_vars "$1")"
  [ "$got" = "$2" ] || {
    echo "FAIL: $3: the variables of the front read:" >&2
    printf '%s\n' "$got" >&2
    echo "want:" >&2
    printf '%s\n' "$2" >&2
    exit 1
  }
}
own='{"name":"cilium-secrets/kube-system-sovereign-wildcard-tls-t99-omani-works"}'
pool='{"name":"cilium-secrets/kube-system-sovereign-wildcard-tls-omani-homes"}'
expect_front "$TMP/single.yaml" "$(printf '%s\n' 80 '["*.t99.omani.works","t99.omani.works"]' "[$own]")" "one zone"
expect_front "$TMP/multi.yaml" "$(printf '%s\n' 80 '["*.t99.omani.works","t99.omani.works","*.omani.homes","omani.homes"]' "[$own,$pool]")" "the Sovereign's zone and an Organization zone"
expect_front "$TMP/sharedport.yaml" "$(printf '%s\n' 8081 '["*.omani.works","omani.works","*.omani.homes","omani.homes","*.t99.omani.works","t99.omani.works"]' "[$own,$pool]")" "a parent zone, an Organization zone and moved ports"
# The front holds each listener's Secret, whatever the zones are.
for f in single multi shareddefault sharedport; do
  secrets="$(yq 'select(.kind == "ConfigMap" and .metadata.name == "sovereign-tls-vars") | .data.PARENT_DOMAINS_LISTENERS_YAML | from_json | .[] | select(.protocol == "HTTPS") | .tls.certificateRefs[].name' "$TMP/$f.yaml" | sort -u)"
  held="$(yq 'select(.kind == "ConfigMap" and .metadata.name == "sovereign-tls-vars") | .data.SHARED_FRONT_CERTIFICATES | from_json | .[].name | sub("^cilium-secrets/kube-system-", "")' "$TMP/$f.yaml" | sort -u)"
  if [ -z "$secrets" ] || [ "$secrets" != "$held" ]; then
    echo "FAIL: $f: the shared HTTPS listeners name the Secrets '$secrets', the front holds '$held'" >&2
    exit 1
  fi
done
# The console Gateway: each host of its listeners by its exact name, so that the
# front answers for no host of the shared Gateway, and the one certificate they
# name. The listeners follow the ports.
for ports in '443 80' '8443 8080' '8445 8082'; do
  helm template smoke-sovereign-tls-vars . --set global.sovereignFQDN=t99.omani.works \
    --set "consoleGateway.httpsPort=${ports% *},consoleGateway.httpPort=${ports#* },consoleGateway.frontReady=true" > "$TMP/consolefront.yaml"
  got="$(yq 'select(.kind == "ConfigMap" and .metadata.name == "sovereign-tls-vars") | .data | (.CONSOLE_FRONT_SERVER_NAMES, .CONSOLE_FRONT_CERTIFICATES)' "$TMP/consolefront.yaml")"
  want="$(printf '%s\n' '["console.t99.omani.works","api.t99.omani.works","marketplace.t99.omani.works"]' "[$own]")"
  [ "$got" = "$want" ] || {
    echo "FAIL: ports $ports: the names and the certificate of the console's front read:" >&2
    printf '%s\n' "$got" >&2
    exit 1
  }
  got="$(yq 'select(.kind == "ConfigMap" and .metadata.name == "sovereign-tls-vars") | .data.CONSOLE_LISTENERS_YAML | from_json | .[] | .protocol + " " + (.port | tostring) + " " + .hostname' "$TMP/consolefront.yaml" | sort)"
  want="$(for h in api console marketplace; do echo "HTTPS ${ports% *} $h.t99.omani.works"; echo "HTTP ${ports#* } $h.t99.omani.works"; done | sort)"
  [ "$got" = "$want" ] || {
    echo "FAIL: the console's listeners on ports $ports read:" >&2
    printf '%s\n' "$got" >&2
    exit 1
  }
done
# NET-629: without the word of its front they stay on 8443 / 8080.
got="$(helm template smoke-sovereign-tls-vars . --set global.sovereignFQDN=t99.omani.works \
  --set consoleGateway.httpsPort=8445,consoleGateway.httpPort=8082,sharedGateway.frontReady=true \
  | yq 'select(.kind == "ConfigMap" and .metadata.name == "sovereign-tls-vars") | .data.CONSOLE_LISTENERS_YAML | from_json | [.[].port] | unique | sort | join(" ")')"
[ "$got" = "8080 8443" ] || {
  echo "FAIL: the console's front was not seen yet: want its listeners on 8443 / 8080, got: $got" >&2
  exit 1
}
echo "  PASS"

# ── Case 8: the Kustomizations that bring the firewall (ADR-0050) ──
# 443 renders none, two inner ports render the three, in every region the same.
# The way back to 443 needs a cluster to look into: the Go test
# tests/e2e/bootstrap-kit/sovereign_firewall_switch_net626_test.go renders it.
echo "[render] Case 8: the firewall Kustomizations render only at moved ports, each Gateway's own"
expect_firewall() { # expect_firewall <names> [helm arguments]
  local want="$1" got
  shift
  helm template smoke-sovereign-tls-vars . --set global.sovereignFQDN=t99.omani.works "$@" > "$TMP/fw.yaml"
  got="$(yq -N 'select(.kind == "Kustomization") | .metadata.name' "$TMP/fw.yaml" | paste -sd ' ')"
  [ "$got" = "$want" ] || {
    echo "FAIL: with '$*': want Kustomizations '$want', got '$got'" >&2
    exit 1
  }
}
expect_firewall ""
shared_on=(--set sharedGateway.httpsPort=8444 --set sharedGateway.httpPort=8081)
console_public=(--set consoleGateway.httpsPort=8443 --set consoleGateway.httpPort=8080)
console_on=(--set consoleGateway.httpsPort=8445 --set consoleGateway.httpPort=8082)
expect_firewall "" "${console_public[@]}"
shared_all="sovereign-firewall sovereign-firewall-intent sovereign-firewall-front sovereign-firewall-ports"
console_all="sovereign-console-firewall sovereign-console-firewall-intent sovereign-console-firewall-front sovereign-console-firewall-ports"
expect_firewall "sovereign-firewall-gate $shared_all" "${shared_on[@]}" "${console_public[@]}"
expect_firewall "sovereign-firewall-gate $console_all" "${console_on[@]}"
expect_firewall "sovereign-firewall-gate $shared_all $console_all" \
  "${shared_on[@]}" "${console_on[@]}"
if grep -q 'deletionPolicy' "$TMP/fw.yaml"; then
  echo "FAIL: a firewall Kustomization that leaves its objects behind cannot be switched off" >&2
  exit 1
fi
# Each Gateway's Kustomizations take the object of that Gateway and no other.
own_object="$(yq -N 'select(.kind == "Kustomization") | .metadata.name + " " + .spec.path + " " + ([(.spec.patches // [])[] | .target.labelSelector] | join(","))' "$TMP/fw.yaml")"
want_object="$(printf '%s\n' \
  'sovereign-firewall-gate ./clusters/_template/sovereign-firewall/gate ' \
  'sovereign-firewall ./clusters/_template/sovereign-firewall ' \
  'sovereign-firewall-intent ./clusters/t99.omani.works/intent catalyst.openova.io/gateway-front!=true' \
  'sovereign-firewall-front ./clusters/_template/sovereign-firewall/front ' \
  'sovereign-firewall-ports ./clusters/_template/sovereign-firewall/ports ' \
  'sovereign-console-firewall ./clusters/_template/sovereign-firewall/console ' \
  'sovereign-console-firewall-intent ./clusters/t99.omani.works/intent catalyst.openova.io/gateway-front!=cilium-gateway-console' \
  'sovereign-console-firewall-front ./clusters/_template/sovereign-firewall/front ' \
  'sovereign-console-firewall-ports ./clusters/_template/sovereign-firewall/ports ')"
[ "$own_object" = "$want_object" ] || {
  echo "FAIL: the paths and selectors of the firewall Kustomizations read:" >&2
  printf '%s\n' "$own_object" >&2
  exit 1
}
echo "  PASS"

echo "[render] All bp-sovereign-tls-vars render gates green."
