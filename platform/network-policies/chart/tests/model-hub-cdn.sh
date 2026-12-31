#!/usr/bin/env bash
# bp-network-policies: a model server that fetches its models (vllm) reaches the
# hosts that serve the files of the Hugging Face Hub; the servers of
# model-serving, whose models are images, reach no host outside.
#
# The Hub (huggingface.co) answers a request for a model file with a redirect to
# a content network name that has several labels before hf.co, for example
# us.aws.cdn.hf.co. The rule of a namespace that fetches models admits names by
# pattern, and the documentation of the Cilium version this platform pins
# (v1.20, security/policy/layer3, "DNS based") says of a pattern:
#   "* within a domain allows 0 or more valid DNS characters, except for the .
#    separator. *.cilium.io will match sub.cilium.io but not cilium.io or
#    sub.sub.cilium.io."
#   "**. is a special prefix supported in DNS match pattern to wildcard all
#    cascaded subdomains in the prefix. For example: **.cilium.io pattern will
#    match both app.cilium.io and test.app.cilium.io but not cilium.io."
# The matcher below follows these two sentences. The proxy must also see the
# lookup of the name, so the DNS rule of the baseline is judged by the same
# matcher.
#
# Usage: bash platform/network-policies/chart/tests/model-hub-cdn.sh [chart-dir]
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
cd "$CHART_DIR"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }

# matches <pattern> <host>: Cilium's documented meaning of a matchPattern.
matches() {
  local p="${1,,}" h="${2,,}" re=""
  [ "$p" = "*" ] && return 0
  case "$p" in
    '**.'*) re='([-a-z0-9_]+\.)+'; p="${p#'**.'}" ;;
  esac
  p="${p//./\\.}"
  re="${re}${p//\*/[-a-z0-9_]*}"
  [[ "$h" =~ ^${re}$ ]]
}

# admits <host> <matchName and matchPattern values, one per line>
admits() {
  local host="$1" p
  while IFS= read -r p; do
    [ -n "$p" ] && matches "$p" "$host" && return 0
  done <<< "$2"
  return 1
}

echo "[model-hub-cdn] Case 1: the matcher follows the documentation's own examples"
matches '*.cilium.io' sub.cilium.io || fail "*.cilium.io must match sub.cilium.io"
matches '*.cilium.io' cilium.io && fail "*.cilium.io must not match cilium.io"
matches '*.cilium.io' sub.sub.cilium.io && fail "*.cilium.io must not match sub.sub.cilium.io"
matches '**.cilium.io' app.cilium.io || fail "**.cilium.io must match app.cilium.io"
matches '**.cilium.io' test.app.cilium.io || fail "**.cilium.io must match test.app.cilium.io"
matches '**.cilium.io' cilium.io && fail "**.cilium.io must not match cilium.io"

helm template network-policies . --namespace catalyst-system \
  --set 'enforcedNamespaces={model-serving,vllm}' > "$TMP/rendered.yaml" || fail "the chart does not render"
yq eval-all -o=json -I=0 'select(.kind == "CiliumClusterwideNetworkPolicy")' "$TMP/rendered.yaml" > "$TMP/policies.jsonl"

echo "[model-hub-cdn] Case 2: the namespace that fetches models admits the Hub and its file hosts on 443"
for ns in vllm; do
  names="$(jq -r --arg n "allow-$ns" 'select(.metadata.name == $n) | (.spec, .specs[]?) | .egress[]?
    | select(any(.toPorts[]?.ports[]?; .port == "443" and .protocol == "TCP"))
    | .toFQDNs[]? | .matchName // .matchPattern' "$TMP/policies.jsonl")"
  [ -n "$names" ] || fail "$ns: no rule names a host on 443"
  for host in huggingface.co cdn-lfs.huggingface.co cdn-lfs.hf.co us.aws.cdn.hf.co cas-bridge.xethub.hf.co; do
    admits "$host" "$names" || fail "$ns: $host is not admitted by: $(tr '\n' ' ' <<< "$names")"
  done
  for host in hf.co.example.com nothf.co us.aws.cdn.hf.co.example.com example.com; do
    if admits "$host" "$names"; then fail "$ns: $host must not be admitted"; fi
  done
  echo "  $ns: $(tr '\n' ' ' <<< "$names")"
done

echo "[model-hub-cdn] Case 3: the DNS rule of the baseline lets the proxy see the lookup"
dns="$(jq -r 'select(.metadata.name == "baseline-default-deny") | .spec.egress[]?.toPorts[]?.rules.dns[]?
  | .matchName // .matchPattern' "$TMP/policies.jsonl")"
admits us.aws.cdn.hf.co "$dns" || fail "the baseline's DNS rule does not cover us.aws.cdn.hf.co"

echo "[model-hub-cdn] Case 4: negative control, one * before hf.co does not admit the content network"
old="$(printf '%s\n' huggingface.co '*.huggingface.co' '*.hf.co' '*.xethub.hf.co')"
if admits us.aws.cdn.hf.co "$old"; then fail "the matcher lets one * cross a dot"; fi

echo "[model-hub-cdn] Case 5: the model servers whose models are images send to no host outside"
[ "$(jq -r 'select(.metadata.name == "allow-model-serving") | .metadata.name' "$TMP/policies.jsonl")" = "allow-model-serving" ] \
  || fail "allow-model-serving is not rendered"
out="$(jq -c 'select(.metadata.name == "allow-model-serving") | (.spec, .specs[]?) | .egress[]?
  | select(has("toFQDNs") or has("toCIDR") or has("toCIDRSet") or has("toEntities"))' "$TMP/policies.jsonl")"
[ -z "$out" ] || fail "model-serving may send outside: $out"

echo "[model-hub-cdn] PASS"
