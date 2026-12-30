#!/usr/bin/env bash
# bp-plane-isolation — the Jobs of an Organization's namespace reach OpenBao by
# the namespace's label (SEC-259).
#
# An Organization's namespaces are created at run time, so allowIngressFrom
# cannot list them. The Organization controller, the one path that creates
# them since the catalyst API's own template went (CTL-208), labels each
# openova.io/tier with the Organization's tier, and bp-openbao binds its roles
# org-birth-<tier> to that label; openbao-default-deny must admit the same
# namespaces on the port(s) the store serves at the listener stage (SEC-330).
#
#   O1  the Namespace template of the Organization controller sets key
#       openova.io/tier, to the Organization's tier, whose values the
#       controller states as "org | corporate";
#   O2  kit slot 26b passes the ONE stage value (OPENBAO_LISTENER_STAGE), and
#       openbao-default-deny, rendered with the slot's values at each stage,
#       has exactly one ingress rule that selects namespaces by a label: key
#       openova.io/tier, operator In, the values of O1, on 8202/TCP only at ""
#       and tls, on 8200/TCP and 8202/TCP at both-clients-plain and
#       both-clients-tls;
#   O3  bp-openbao binds its roles to the same key and values
#       (organizationNamespaces.label and .tiers);
#   O4  the check of O2 can fail: without the entry the rule is gone and the
#       check refuses the render; an entry without ports fails the render; an
#       unknown stage fails the render.
#
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>` under the yq of
# the release (v4.44.3); only plain selections and index access are used.
set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
repo="$(cd "$chart_dir/../../.." && pwd)"
kit="$repo/clusters/_template/bootstrap-kit"
manifests="$repo/core/controllers/organization/internal/gitops/manifests.go"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
FAIL=0
fail() { echo "  FAIL  $1"; FAIL=1; }
pass() { echo "  ok    $1"; }
die() { echo "FAIL: $1" >&2; exit 1; }
if ! ls "$chart_dir"/charts/*.tgz >/dev/null 2>&1; then
  had_lock=0; [ ! -e "$chart_dir/Chart.lock" ] || had_lock=1
  helm dependency build "$chart_dir" >/dev/null
  [ "$had_lock" = 1 ] || rm -f "$chart_dir/Chart.lock"
fi

echo "[bp-plane-isolation] O1: the label the platform sets on an Organization's namespaces"
# The Namespace documents of the two templates: from "kind: Namespace" to the closing backquote.
awk '/^const namespaceTemplate = `/ { on = 1 } on { print } on && /^`$/ { exit }' "$manifests" > "$tmp/org-ns.tpl"
grep -q '^kind: Namespace$' "$tmp/org-ns.tpl" || die "no Namespace template namespaceTemplate in $manifests"
grep -qxF '    openova.io/tier: {{ .Tier }}' "$tmp/org-ns.tpl" \
  && pass "the controller's Namespace template sets openova.io/tier to the tier" || fail "the controller's Namespace template does not set openova.io/tier"
tiers="$(sed -n 's|^[[:space:]]*// Tier is \(.*\)\.$|\1|p' "$manifests" | sed 's/ | /\n/g')"
[ "$(printf '%s\n' "$tiers" | tr '\n' ' ')" = "org corporate " ] && pass "the controller states the tier as one of: org, corporate" || die "the controller's tier values are '$tiers'"

# labelled <render file>: "key|operator|values|ports" of each rule of openbao-default-deny that selects namespaces by a label.
labelled() {
  yq ea -N 'select(.kind == "NetworkPolicy" and .metadata.name == "openbao-default-deny" and .metadata.namespace == "openbao") | .spec.ingress[] | select(.from[0].namespaceSelector.matchExpressions != null) | (.from | length | tostring) + "|" + .from[0].namespaceSelector.matchExpressions[0].key + "|" + .from[0].namespaceSelector.matchExpressions[0].operator + "|" + (.from[0].namespaceSelector.matchExpressions[0].values | join(",")) + "|" + (.ports | map((.port | tostring) + "/" + .protocol) | join(","))' "$1"
}

echo "[bp-plane-isolation] O2: openbao-default-deny admits those namespaces on the port(s) of the stage"
yq ea -N 'select(.kind == "HelmRelease" and .metadata.name == "bp-plane-isolation") | .spec.values' "$kit/26b-bp-plane-isolation.yaml" > "$tmp/slot-values.yaml"
n="$(yq '.components | length' "$tmp/slot-values.yaml")"
[ "$n" = 0 ] || die "kit slot 26b sets $n components of its own; this test reads the chart's"
[ "$(yq '.global.openbaoListenerStage' "$tmp/slot-values.yaml")" = '${OPENBAO_LISTENER_STAGE:=both-clients-plain}' ] \
  && pass "kit slot 26b passes the stage value OPENBAO_LISTENER_STAGE" || fail "kit slot 26b passes stage '$(yq '.global.openbaoListenerStage' "$tmp/slot-values.yaml")'"
values_of="$(printf '%s\n' "$tiers" | paste -sd, -)"
want="1|openova.io/tier|In|$values_of|8202/TCP"
# stage (as Flux substitutes it) and the ports the store serves at that stage.
for row in "|8202/TCP" "tls|8202/TCP" "both-clients-plain|8200/TCP,8202/TCP" "both-clients-tls|8200/TCP,8202/TCP"; do
  stage="${row%%|*}" ports="${row#*|}"
  stage="$stage" yq '.global.openbaoListenerStage = strenv(stage)' "$tmp/slot-values.yaml" > "$tmp/stage-values.yaml"
  helm template plane-isolation "$chart_dir" --api-versions cilium.io/v2 --skip-tests -f "$tmp/stage-values.yaml" > "$tmp/render.yaml"
  labelled "$tmp/render.yaml" > "$tmp/rules"
  w="1|openova.io/tier|In|$values_of|$ports"
  [ "$(cat "$tmp/rules")" = "$w" ] && pass "stage '$stage': one rule $w" || fail "stage '$stage': the label rules of openbao-default-deny are '$(tr '\n' ' ' < "$tmp/rules")', want '$w'"
done

echo "[bp-plane-isolation] O3: bp-openbao binds its roles to the same label"
ob="$repo/platform/openbao/chart/values.yaml"
[ "$(yq '.organizationNamespaces.label' "$ob")" = openova.io/tier ] && [ "$(yq '.organizationNamespaces.tiers | join(",")' "$ob")" = "$(printf '%s\n' "$tiers" | paste -sd, -)" ] \
  && pass "bp-openbao organizationNamespaces: openova.io/tier, $(yq '.organizationNamespaces.tiers | join(",")' "$ob")" || fail "bp-openbao binds its roles to another label or other values"

echo "[bp-plane-isolation] O4: the check can fail"
yq 'del(.components[] | select(.namespace == "openbao") | .allowIngressFromLabelledNamespaces)' "$chart_dir/values.yaml" > "$tmp/without.yaml"
helm template plane-isolation "$chart_dir" --api-versions cilium.io/v2 --skip-tests -f "$tmp/without.yaml" > "$tmp/render-without.yaml"
grep -q 'name: openbao-default-deny' "$tmp/render-without.yaml" || die "the render without the entry has no openbao-default-deny"
labelled "$tmp/render-without.yaml" > "$tmp/rules-without"
if [ "$(cat "$tmp/rules-without")" != "$want" ]; then pass "without the entry the check refuses the render"; else fail "without the entry the check still sees '$want'"; fi
yq '(.components[] | select(.namespace == "openbao") | .allowIngressFromLabelledNamespaces.portsByListenerStage.tls) = []' "$chart_dir/values.yaml" > "$tmp/noports.yaml"
if helm template plane-isolation "$chart_dir" --api-versions cilium.io/v2 --skip-tests -f "$tmp/noports.yaml" > /dev/null 2> "$tmp/noports.err"; then
  fail "an entry without ports renders"
else
  grep -q 'allowIngressFromLabelledNamespaces needs key, values and ports' "$tmp/noports.err" && pass "an entry without ports fails the render" || fail "an entry without ports failed for another reason: $(cat "$tmp/noports.err")"
fi
if helm template plane-isolation "$chart_dir" --api-versions cilium.io/v2 --skip-tests --set global.openbaoListenerStage=plain > /dev/null 2> "$tmp/stage.err"; then
  fail "an unknown listener stage renders"
else
  grep -q 'has no ports for listener stage "plain"' "$tmp/stage.err" && pass "an unknown listener stage fails the render" || fail "an unknown listener stage failed for another reason: $(cat "$tmp/stage.err")"
fi

[ "$FAIL" = 0 ] || { echo "FAIL: bp-plane-isolation openbao Organization ingress"; exit 1; }
echo "PASS: bp-plane-isolation openbao Organization ingress"
