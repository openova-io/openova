#!/usr/bin/env bash
# bp-agenity — the containers around the workspace hold no more rights than
# they use. workspace-home and both tool-identity containers write files into
# mounted folders and call one address, so they pass the restricted
# pod-security level and have a read-only root filesystem.
#
#   1. the workspace Pod says runAsNonRoot, beside its numeric user;
#   2. each of the three has the whole restricted set;
#   3. the workspace container itself is as it was: the person's agents run in
#      it, and what they need of it is not known to this chart;
#   4. neither the workspace Pod nor the sign-in gate mounts the token of its
#      account by itself (the tool-identity containers ask for theirs), and
#      the gate has an account and the release label of its own.
set -euo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
helm="${HELM_BIN:-helm}"

fail() { echo "FAIL: $*" >&2; exit 1; }

all="$("$helm" template agenity "$chart_dir" --namespace acme \
  --set sovereignFqdn=acme.example.com \
  --set "httpRoute.hostnames[0]=agenity.acme.example.com" \
  --set "oidcGate.allowedGroups[0]=acme" \
  --api-versions cilium.io/v2 \
  --api-versions external-secrets.io/v1)"
pod="$(yq -N 'select(.kind == "StatefulSet") | .spec.template.spec' - <<<"$all")"

echo "[helper-containers] Case 1: the Pod runs as a user that is not root"
got="$(yq '[.securityContext.runAsNonRoot, .securityContext.runAsUser] | join(" ")' <<<"$pod")"
[ "$got" = "true 1000" ] || fail "runAsNonRoot and runAsUser are '$got'"
echo "  PASS"

echo "[helper-containers] Case 2: the restricted set on each helper"
want="1000 1000 false true ALL RuntimeDefault"
seen=0
while read -r name; do
  got="$(name="$name" yq '((.initContainers // []) + .containers) | .[] | select(.name == strenv(name)) | .securityContext | [.runAsUser, .runAsGroup, .allowPrivilegeEscalation, .readOnlyRootFilesystem, (.capabilities.drop | join(",")), .seccompProfile.type] | join(" ")' <<<"$pod")"
  [ "$got" = "$want" ] || fail "$name: '$got', want '$want'"
  seen=$((seen + 1))
done <<<"$(yq '((.initContainers // []) + .containers) | .[] | select(.name != "chepherd") | .name' <<<"$pod")"
[ "$seen" = 3 ] || fail "judged $seen helpers, want workspace-home, tool-identity-init and tool-identity"
echo "  PASS"

echo "[helper-containers] Case 3: nothing is set on the workspace container"
got="$(yq '.containers[] | select(.name == "chepherd") | has("securityContext")' <<<"$pod")"
[ "$got" = "false" ] || fail "the workspace container has a securityContext"
echo "  PASS"

echo "[helper-containers] Case 4: neither Pod gets the token of its account unasked"
got="$(yq ea -N '[select(.kind == "StatefulSet" or .kind == "Deployment") | .kind + "=" + (.spec.template.spec.automountServiceAccountToken | tostring)] | sort | join(" ")' - <<<"$all")"
[ "$got" = "Deployment=false StatefulSet=false" ] || fail "automountServiceAccountToken: $got"
echo "  PASS"

echo "[helper-containers] Case 5: the gate has an account and the release label"
gate="$(yq -N 'select(.kind == "Deployment") | .spec' - <<<"$all")"
got="$(yq '.template.spec.serviceAccountName + " " + .template.metadata.labels["app.kubernetes.io/instance"]' <<<"$gate")"
[ "$got" = "agenity-gate agenity" ] || fail "the account and the release label of the gate are '$got'"
[ "$(yq '.selector.matchLabels | has("app.kubernetes.io/instance")' <<<"$gate")" = false ] || fail "the selector of the gate changed; Kubernetes refuses that at an upgrade"
got="$(yq -N 'select(.kind == "ServiceAccount" and .metadata.name == "agenity-gate") | .automountServiceAccountToken' - <<<"$all")"
[ "$got" = false ] || fail "the account of the gate: automountServiceAccountToken is '$got'"
[ "$(yq -N 'select(.kind == "RoleBinding" or .kind == "ClusterRoleBinding") | .metadata.name' - <<<"$all")" = "" ] || fail "an account of this chart is bound to a role"
echo "  PASS"

echo "[bp-agenity helper-containers] All cases PASS"
