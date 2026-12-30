#!/usr/bin/env bash
# bp-openbao — the roles of an Organization's namespaces, by their label
# (SEC-259), as the chart renders them into the desired state.
#
#   N1  one region: per tier of organizationNamespaces (org, corporate, the
#       values the Organization controller states for openova.io/tier) one
#       Kubernetes-auth role org-birth-<tier>: service account secrets-birth,
#       a matchLabels selector on that label and tier and NO namespace list,
#       audience openbao, policy secrets-birth; no peer ops;
#   N2  two regions: the roles also carry policy org-birth, which reads only
#       identity token openbao-peer-org-birth; that identity role's template
#       names the caller's namespace (unquoted, as OpenBao fills a JSON
#       template) and this region; the key allows its client id; on the
#       peer's mount, policy org-birth-peer-<peer> (create only, below the
#       namespace in the token's alias metadata) is written before role
#       org-birth, which binds that audience and the peer's region;
#   N3  the server may get namespaces (nothing else), and the label's writer
#       lock is one policy that judges openova.io/tier and
#       openova.io/organization-kind (the label by which bp-sso-bridge admits
#       a namespace to the platform's realm; both charts are read) and admits
#       kustomize-controller alone;
#   N4  a label or a locked label that is not a label key, an empty tier
#       list, a lockedLabels that is no list or a writer that is not a user
#       name fails the render; lockedLabels can only add keys: whatever it
#       leaves out, openova.io/tier and openova.io/organization-kind stay
#       locked.
#
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>` under the yq of
# the release (v4.44.3); only plain selections and index access are used.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
repo="$(cd "$CHART_DIR/../../.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
cd "$CHART_DIR"
if ! ls charts/*.tgz >/dev/null 2>&1; then helm dependency build >/dev/null; fi
FAIL=0
pass() { echo "  PASS  $1"; }
fail() { echo "  FAIL  $1"; FAIL=1; }
A="hw-me-east-215-a-rtz-prod"; B="hw-me-east-215-b-rtz-prod"
# pl <render> <api path>: the payload of that op, or nothing when the render has none.
pl() { { grep -E "^  $(printf '%s' "$2" | tr '/' '.' | sed 's/\./\\./g')\\.json: " "$1" || true; } | sed -n 1p | sed 's/^[^:]*: //' | jq -r . ; }
man() { awk '/^  manifest: \|/ { on = 1; next } on && /^  [^ ]/ { exit } on { sub(/^    /, ""); if ($0 != "") print $2 }' "$1"; }

helm template openbao . --namespace openbao > "$TMP/one.yaml"
jq -n --arg s "$A" --arg g "[{\"cloudRegion\":\"$A\"},{\"cloudRegion\":\"$B\"}]" '{baoAddress: "http://x", peerTrust: {selfRegion: $s, regions: $g}}' > "$TMP/two.json"
helm template openbao . --namespace openbao -f "$TMP/two.json" > "$TMP/two.yaml"

echo "[bp-openbao] N1: one region"
tiers="$(sed -n 's|^[[:space:]]*// Tier is \(.*\)\.$|\1|p' "$repo/core/controllers/organization/internal/gitops/manifests.go" | sed 's/ | / /g')"
[ "$tiers" = "org corporate" ] || fail "N1 the Organization controller states the tiers as '$tiers'"
n1=""
for t in $tiers; do
  want='{"audience":"openbao","bound_service_account_names":["secrets-birth","*-secrets-birth"],"bound_service_account_namespace_selector":"{\"matchLabels\":{\"openova.io/tier\":\"'"$t"'\"}}","max_ttl":"1h","policies":["secrets-birth"],"ttl":"15m"}'
  got="$(pl "$TMP/one.yaml" "auth/kubernetes/role/org-birth-$t" | jq -cS .)"
  [ "$got" = "$want" ] || n1="$n1 role-$t($got)"
done
[ "$(man "$TMP/one.yaml" | grep -c 'org-birth')" = 2 ] || n1="$n1 ops($(man "$TMP/one.yaml" | { grep 'org-birth' || true; } | tr '\n' ' '))"
[ -z "$n1" ] && pass "N1 one role per tier ($tiers), bound by the label alone, policy secrets-birth; nothing else" || fail "N1:$n1"

echo "[bp-openbao] N2: two regions"
n2=""
want='{"audience":"openbao","bound_service_account_names":["secrets-birth","*-secrets-birth"],"bound_service_account_namespace_selector":"{\"matchLabels\":{\"openova.io/tier\":\"org\"}}","max_ttl":"1h","policies":["secrets-birth","org-birth"],"ttl":"15m"}'
[ "$(pl "$TMP/two.yaml" auth/kubernetes/role/org-birth-org | jq -cS .)" = "$want" ] || n2="$n2 role-org"
[ "$(pl "$TMP/two.yaml" sys/policies/acl/org-birth | jq -r .policy)" = "$(printf 'path "identity/oidc/token/openbao-peer-org-birth" {\n  capabilities = ["read"]\n}')" ] || n2="$n2 mint-policy"
want='{"client_id":"openbao-peer-org-birth","key":"openbao-peer-push","template":"{\"openova_namespace\":{{identity.entity.aliases.AUTH_ACCESSOR_KUBERNETES.metadata.service_account_namespace}},\"openova_region\":\"'"$A"'\"}","ttl":"15m"}'
[ "$(pl "$TMP/two.yaml" identity/oidc/role/openbao-peer-org-birth | jq -cS .)" = "$want" ] || n2="$n2 identity-role"
[ "$(pl "$TMP/two.yaml" identity/oidc/key/openbao-peer-push | jq -r '.allowed_client_ids | index("openbao-peer-org-birth")')" != null ] || n2="$n2 key-clients"
ns="{{identity.entity.aliases.AUTH_ACCESSOR_OF(jwt-peer-$B).metadata.openova_namespace}}"
[ "$(pl "$TMP/two.yaml" "sys/policies/acl/org-birth-peer-$B" | jq -r .policy)" = "$(printf 'path "mounted/data/%s/*" {\n  capabilities = ["create"]\n}\npath "secret/data/openova/apps/%s/*" {\n  capabilities = ["create"]\n}' "$ns" "$ns")" ] || n2="$n2 peer-policy"
want='{"bound_audiences":["openbao-peer-org-birth"],"bound_claims":{"openova_region":"'"$B"'"},"claim_mappings":{"openova_namespace":"openova_namespace"},"role_type":"jwt","token_max_ttl":"1h","token_policies":["org-birth-peer-'"$B"'"],"token_ttl":"15m","user_claim":"sub"}'
[ "$(pl "$TMP/two.yaml" "auth/jwt-peer-$B/role/org-birth" | jq -cS .)" = "$want" ] || n2="$n2 peer-role"
pos() { man "$TMP/two.yaml" | grep -n -x -F "$1" | cut -d: -f1; }
[ "$(pos "sys/auth/jwt-peer-$B")" -lt "$(pos "sys/policies/acl/org-birth-peer-$B")" ] && [ "$(pos "sys/policies/acl/org-birth-peer-$B")" -lt "$(pos "auth/jwt-peer-$B/role/org-birth")" ] || n2="$n2 order"
[ "$(man "$TMP/two.yaml" | grep -c "jwt-peer-$A\|org-birth-peer-$A")" = 0 ] || n2="$n2 self-trust"
[ -z "$n2" ] && pass "N2 the mint policy, the identity role naming the caller's namespace, and the peer's create-only policy and role, in order" || fail "N2:$n2"

echo "[bp-openbao] N3: the server's namespace read and the label's writer lock"
yq ea -N 'select(.kind == "ClusterRole" and .metadata.name == "openbao-openbao-namespace-reader") | .rules' "$TMP/one.yaml" -o json | jq -c . > "$TMP/rules.json"
yq ea -N 'select(.kind == "ClusterRoleBinding" and .metadata.name == "openbao-openbao-namespace-reader") | .roleRef.name + " " + .subjects[0].namespace + "/" + .subjects[0].name' "$TMP/one.yaml" > "$TMP/binding"
[ "$(cat "$TMP/rules.json")" = '[{"apiGroups":[""],"resources":["namespaces"],"verbs":["get"]}]' ] && [ "$(cat "$TMP/binding")" = "openbao-openbao-namespace-reader openbao/openbao" ] \
  && pass "N3 the server's account gets namespaces, nothing else" || fail "N3 namespace read: $(cat "$TMP/rules.json") $(cat "$TMP/binding")"
yq ea -N 'select(.kind == "ValidatingAdmissionPolicy" and .metadata.name == "organization-namespace-label") | .spec.variables[] | .name + "=" + .expression' "$TMP/one.yaml" | sed -n '1,2p' > "$TMP/vars"
vap() { yq ea -N 'select(.kind == "ValidatingAdmissionPolicy" and .metadata.name == "organization-namespace-label") | '"$1" "$TMP/one.yaml"; }
[ "$(cat "$TMP/vars")" = "$(printf 'keys=["openova.io/tier","openova.io/organization-kind"]\nwriters=["system:serviceaccount:flux-system:kustomize-controller"]')" ] \
  && [ "$(vap '.spec.variables[2].name')" = sets ] && [[ "$(vap '.spec.variables[2].expression')" == 'variables.keys.filter(k, '* ]] \
  && [ "$(vap '.spec.validations[].expression')" = "size(variables.sets) == 0 || request.userInfo.username in variables.writers" ] \
  && [ "$(yq ea -N 'select(.kind == "ValidatingAdmissionPolicyBinding" and .metadata.name == "organization-namespace-label") | .spec.policyName + " " + .spec.validationActions[0]' "$TMP/one.yaml")" = "organization-namespace-label Deny" ] \
  && pass "N3 the writer lock judges openova.io/tier and openova.io/organization-kind, admits kustomize-controller alone, and denies" || fail "N3 writer lock: $(tr '\n' ' ' < "$TMP/vars")"
# The bridge's label and the lock's key are the same string.
kindkey="$(sed -n 's|.*\.metadata\.labels\["\(openova\.io/organization-[a-z]*\)"\].*|\1|p' "$repo/platform/sso-bridge/chart/templates/configmap-reconciler.yaml" | sort -u)"
[ -n "$kindkey" ] && [ "$(sed -n 1p "$TMP/vars" | sed 's/^keys=//' | jq --arg k "$kindkey" 'index($k) != null')" = true ] \
  && pass "N3 the label bp-sso-bridge reads the kind from ($kindkey) is a key of the lock" || fail "N3 bp-sso-bridge reads '$kindkey', which the lock does not hold"

echo "[bp-openbao] N4: a bad value fails the render"
n4=""
for bad in 'organizationNamespaces.label=bad label' 'organizationNamespaces.tiers=null' 'organizationNamespaces.labelWriters[0]=a"b' 'organizationNamespaces.lockedLabels=openova.io/tier' 'organizationNamespaces.lockedLabels[0]=bad label'; do
  if helm template openbao . --namespace openbao --set "$bad" > /dev/null 2> "$TMP/bad.err"; then n4="$n4 [$bad renders]"
  elif ! grep -q 'organizationNamespaces\.' "$TMP/bad.err"; then n4="$n4 [$bad: $(head -c 200 "$TMP/bad.err")]"; fi
done
[ -z "$n4" ] && pass "N4 a label or locked label that is no label key, no tier, lockedLabels that is no list, a writer that is no user name: each fails the render" || fail "N4:$n4"
n4=""
both='"openova.io/tier","openova.io/organization-kind"'
for list in '[]' '["openova.io/tier"]' '["openova.io/organization-kind"]' '["x.io/y"]'; do
  want="[$both]"; [ "$list" != '["x.io/y"]' ] || want="[$both,\"x.io/y\"]"
  helm template openbao . --namespace openbao --set-json "organizationNamespaces.lockedLabels=$list" --show-only templates/organization-label-writers.yaml > "$TMP/short.yaml" 2> "$TMP/bad.err" || n4="$n4 [$list: $(head -c 200 "$TMP/bad.err")]"
  got="$(yq ea -N 'select(.kind == "ValidatingAdmissionPolicy") | .spec.variables[0].expression' "$TMP/short.yaml")"
  [ "$got" = "$want" ] || n4="$n4 [$list locks $got]"
done
[ -z "$n4" ] && pass "N4 lockedLabels can only add keys: empty, or with one key alone, it leaves openova.io/tier and openova.io/organization-kind locked" || fail "N4:$n4"

if [ "$FAIL" -ne 0 ]; then echo "FAIL: bp-openbao Organization namespaces render"; exit 1; fi
echo "PASS: bp-openbao Organization namespaces render"
