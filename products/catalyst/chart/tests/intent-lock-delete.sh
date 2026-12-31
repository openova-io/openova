#!/usr/bin/env bash
# bp-catalyst-platform: a delete of an Application by hand is answered with
# the right way (templates/intent-lock/policy.yaml, CTL-621). An Application
# deleted in the cluster comes back from its file in Git; only the console's
# Uninstall, which deletes the file, lasts (docs/RUNBOOKS.md 2.38).
#
# Render case (helm, no cluster):
#   1. The lock's message has a branch for the DELETE of an Application that
#      names Uninstall, the Settings tab, the console and Git, and keeps the
#      general sentence for everything else.
#
# With --apiserver as the second argument, on a throwaway API server reached
# with the command in $KUBECTL (as in intent-lock.sh, which runs before it):
#   2. At audit the delete goes through and carries the sentence as a warning;
#      a create carries the general sentence.
#   3. At deny the delete is refused with the sentence and the Application
#      stays; Flux's account deletes it.
# Both stages are set here, so the cases hold whatever values.yaml says.
#
# Usage: bash tests/intent-lock-delete.sh [CHART_DIR] [--apiserver]
set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
"$(dirname "$0")/../../../../scripts/helm-dep.sh" build --skip-refresh "$CHART_DIR" > /dev/null
MODE="${2:-}"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
cd "$CHART_DIR"
render() { helm template lock . --show-only templates/intent-lock/policy.yaml --show-only templates/intent-lock/bindings.yaml "$@"; }
fail() { echo "FAIL: $*" >&2; exit 1; }
WAY="to remove the Application for good, use Uninstall on its Settings tab in the console, which deletes its file in Git; while that file is in Git, Flux creates a deleted Application again"
GENERAL="commit the change through the Catalyst API"

echo "[intent-lock-delete] case 1: the message names the way for a delete of an Application, and only there"
render --set intentLock.stages.applications=audit > "$TMP/audit.yaml"
render --set intentLock.stages.applications=deny > "$TMP/deny.yaml"
WANT="messageExpression: >- 'desired state of ' + request.kind.kind + ' is owned by Git; ' + (request.operation == 'DELETE' && request.kind.kind == 'Application' ? '$WAY' : '$GENERAL') + ' (user ' + variables.user + ')'"
tr -s ' \n' ' ' < "$TMP/audit.yaml" > "$TMP/one-line"
grep -qF -- "$WANT" "$TMP/one-line" || fail "the lock's message does not name the way; want: $WANT"
echo "  PASS"

[ "$MODE" = "--apiserver" ] || { echo "[intent-lock-delete] all render cases passed"; exit 0; }

read -r -a KUBE <<<"${KUBECTL:-kubectl}"
k() { "${KUBE[@]}" "$@"; }
NS=lock-delete
app() { printf '{"apiVersion":"apps.openova.io/v1","kind":"Application","metadata":{"name":"%s","namespace":"%s"},"spec":{"blueprintRef":{"name":"bp-wordpress","version":"1.0.0"},"environmentRef":"acme-prod","regions":["region-a"]}}\n' "$1" "$NS"; }
FLUX=(--as=system:serviceaccount:flux-system:kustomize-controller --as-group=system:masters)
# until_delete TEXT ABSENT: a server-side dry-run delete of the Application
# kept until its answer holds TEXT and not ABSENT (a changed stage takes a
# moment to act).
until_delete() {
  local out=""
  for _ in $(seq 1 60); do
    out="$(k -n "$NS" delete applications.apps.openova.io kept --dry-run=server 2>&1 || true)"
    if grep -qF "$1" <<<"$out" && ! grep -qF "$2" <<<"$out"; then return 0; fi
    sleep 2
  done
  fail "after 120 s a delete is still not answered with '$1' and without '$2': $out"
}

k apply --server-side -f - < crds/application.yaml
k wait --for=condition=Established crd/applications.apps.openova.io --timeout=60s
k create namespace "$NS"
app kept | k apply --server-side -f - "${FLUX[@]}"
app byhand | k apply --server-side -f - "${FLUX[@]}"

echo "[intent-lock-delete] case 2: at audit the delete goes through and is told the way that lasts"
k apply -f - < "$TMP/audit.yaml"
until_delete "$WAY" "denied request"
out="$(k -n "$NS" delete applications.apps.openova.io byhand 2>&1)" || fail "the delete at audit was refused: $out"
grep -qF "$WAY" <<<"$out" || fail "the delete at audit does not name the way: $out"
out="$(app created | k create --dry-run=server -f - 2>&1)" || fail "the create at audit was refused: $out"
grep -qF "$GENERAL" <<<"$out" || fail "the create at audit lost the general sentence: $out"
if grep -qF "Uninstall" <<<"$out"; then fail "the create at audit is told how to remove: $out"; fi
echo "  PASS"

echo "[intent-lock-delete] case 3: at deny the delete is refused with the same sentence, and Flux's is not"
k apply -f - < "$TMP/deny.yaml"
until_delete "denied request" "(server dry run)"
if out="$(k -n "$NS" delete applications.apps.openova.io kept 2>&1)"; then fail "the delete at deny was admitted: $out"; fi
grep -qF "$WAY" <<<"$out" || fail "the refusal does not name the way: $out"
k -n "$NS" get applications.apps.openova.io kept > /dev/null || fail "the Application is gone although its delete was refused"
k -n "$NS" delete applications.apps.openova.io kept "${FLUX[@]}" || fail "the lock refused the delete by Flux's account"
echo "  PASS"
echo "[intent-lock-delete] all cases passed"
