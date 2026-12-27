#!/usr/bin/env bash
# bp-openbao: who acts as a service account of the store's namespace, and which
# token the store's configuration roles take.
#
#   S1  the admission rule openbao-store-account-scope and its binding render
#       with the default values: refusing (Deny), failurePolicy Fail, on the
#       release's namespace, flux-system, velero and kube-system. What the rule
#       decides is evaluated by core/cmd/cert-manager-dynadot-webhook/
#       remotekeyscope/store_account_scope_test.go.
#   S2  both configuration roles name the audience openbao: openbao-config-admin
#       at the store's self-initialisation, sso-configure in the desired state.
#   S3  the two Deployments that sign in with these roles mount a token of
#       that audience and no automatic token; the restore drill, which signs in
#       to a store restored from an older snapshot too, has both tokens.
#   S4  every ConfigMap the store's Pods take a script or their desired state
#       from is on the rule's list.
#   S5  the rule's secret operator is the account the store's own role for it
#       binds, and the account it may read as is the one of the role eso-ns.
#
# Usage: bash tests/store-account-scope-render.sh [CHART_DIR]
set -euo pipefail
CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

[ -d "$CHART_DIR/charts" ] || helm dependency build "$CHART_DIR" >/dev/null
printf 'seal "static" {\n  current_key_id = "3f9a1c0b7d2e4a61"\n  current_key    = "file:///openbao/seal/openbao-seal-3f9a1c0b7d2e4a61.key"\n}\n' >"$WORK/stanza.hcl"
helm template openbao "$CHART_DIR" --namespace openbao --set-file seal.stanza="$WORK/stanza.hcl" \
  --set restoreDrill.enabled=true --set backup.enabled=true >"$WORK/all.yaml"
yq -o=json -I=0 '.' "$WORK/all.yaml" | jq -s '[.[] | select(. != null)]' >"$WORK/all.json"

# one: the single rendered object of a kind and a name, an error otherwise.
# tokens: path -> audience of the projected tokens of the volumes it is given.
LIB='
def one($k; $n): [.[] | select(.kind == $k and .metadata.name == $n)]
  | if length == 1 then .[0] else error("\($k) \($n): \(length) rendered, want 1") end;
def tokens: [.[].projected.sources[]?.serviceAccountToken | select(. != null) | {(.path): (.audience // "")}] | add // {};
def rule: "openbao-store-account-scope";
'
failed=0
# check <name> <jq expression that is true when the check holds>
check() {
  if jq -e "$LIB $2" "$WORK/all.json" >"$WORK/out" 2>&1; then
    echo "ok   $1"
  else
    echo "FAIL $1: $(head -c 300 "$WORK/out")"
    failed=1
  fi
}

check "S1 the binding refuses" \
  'one("ValidatingAdmissionPolicyBinding"; rule).spec | .policyName == rule and .validationActions == ["Deny"]'
check "S1 failurePolicy Fail" 'one("ValidatingAdmissionPolicy"; rule).spec.failurePolicy == "Fail"'
check "S1 namespaces" \
  'one("ValidatingAdmissionPolicy"; rule).spec.matchConstraints.namespaceSelector.matchExpressions[0].values
   == ["openbao", "flux-system", "velero", "kube-system"]'

check "S2 openbao-config-admin" \
  '[one("ConfigMap"; "openbao-seal-config").data[]] | join("\n") | split("role/openbao-config-admin")
   | length > 1 and (.[1:] | join("role/openbao-config-admin") | split("\n}\n")[0] | test("\\baudience\\s*=\\s*\"openbao\""))'
# The role's body is the one desired payload that binds the account of
# openbao-sso-configure; the plan only names its path.
check "S2 sso-configure" \
  '[one("ConfigMap"; "openbao-config-desired").data[] | (try fromjson catch null) | objects
    | select(.bound_service_account_names // "" | tostring | contains("openbao-sso-configure")) | .audience] == ["openbao"]'

for name in openbao-config openbao-sso-configure; do
  pod="one(\"Deployment\"; \"$name\").spec.template.spec"
  check "S3 $name tokens" "$pod | [.volumes[] | select(.name == \"store-identity\")] | tokens == {token: \"openbao\"}"
  check "S3 $name no automatic token" "$pod.automountServiceAccountToken == false"
  check "S3 $name mount" \
    "$pod | [.containers[].volumeMounts[] | select(.name == \"store-identity\") | .mountPath] == [\"/var/run/secrets/kubernetes.io/serviceaccount\"]"
done
check "S3 restore drill tokens" \
  'one("CronJob"; "openbao-restore-drill").spec.jobTemplate.spec.template.spec.volumes | tokens
   | .["openbao-token"] == "openbao" and .token == ""'

# openbao-sso-landing is the static landing page: its web server signs in nowhere.
check "S4 every mounted ConfigMap is on the list" \
  '([one("ValidatingAdmissionPolicy"; rule).spec.validations[].expression] | join(" ")) as $rule
   | [.[] | select((.metadata.namespace // "openbao") == "openbao")
      | (if .kind == "CronJob" then .spec.jobTemplate.spec.template.spec else .spec.template?.spec? end)
      | .volumes[]? | (.configMap.name, .projected.sources[]?.configMap.name) | select(. != null)]
   | unique - ["kube-root-ca.crt", "openbao-sso-landing"]
   | length > 0 and all(.[]; . as $n | $rule | contains("\"" + $n + "\""))'

check "S5 the secret operator and the reading account are those of the store's roles" \
  'def flat: [.] | flatten | join(",");
   [one("ConfigMap"; "openbao-config-desired").data[] | (try fromjson catch null) | objects
    | select(.bound_service_account_names != null)
    | {n: (.bound_service_account_names | flat), ns: (.bound_service_account_namespaces | flat),
       p: ((.token_policies // .policies) | flat)}] as $roles
   | ($roles | map(select(.p | contains("external-secrets-read")))) as $operator
   | ($roles | map(select(.p == "eso-ns"))) as $reader
   | (one("ValidatingAdmissionPolicy"; rule).spec.variables[] | select(.name == "readsForSecretOperator") | .expression) as $e
   | ($operator | length) == 1 and ($reader | length) == 1
     and ($e | contains("== \u0027system:serviceaccount:" + $operator[0].ns + ":" + $operator[0].n + "\u0027"))
     and ($e | contains("request.namespace == \u0027flux-system\u0027 && request.name == \u0027" + $reader[0].n + "\u0027"))'

[ "$failed" -eq 0 ] || exit 1
echo "PASS store-account-scope-render"
