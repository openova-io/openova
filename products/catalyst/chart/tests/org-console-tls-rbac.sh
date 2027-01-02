#!/usr/bin/env bash
# org-console-tls-rbac.sh — CTL-204: the console certificate of an Organization
# has one writer, the organization-controller's TLS step, and the two roles say
# so.
#
#   1. The organization-controller ClusterRole grants every verb the TLS step
#      uses: it writes and deletes the Certificate (certificates create, update,
#      delete), asks for a failed issuance again (certificates/status update,
#      NET-632), ends the request of a hung order (certificaterequests get,
#      certificaterequests/status update, orders and challenges list), reads it and watches it (get, list, watch), reads the
#      ClusterIssuer it names (clusterissuers get, new with CTL-204), appends and
#      removes the Organization's listeners on the console Gateway (gateways get,
#      update) and writes and deletes the console route (httproutes create,
#      update, delete). A verb missing here passes every unit test (the fake
#      client grants everything) and fails on a cluster. The issued Secret it
#      copies into the other regions it reads under a Role of the Organization's own
#      tree, by name; the ClusterRole reads no Secret (case 2b).
#   2. catalyst-api's ClusterRole (cutover-driver) grants none of the write verbs
#      its deleted console writers used: certificates create and delete,
#      gateways patch and update, httproutes create and delete, namespaces
#      delete.
#   3. Vacuity: the same assertion of case 1 fails on a render whose
#      clusterissuers rule was removed, and passes again on the real render.
#   4. The organization-controller reads the agent workers (workerpools get, list,
#      watch) by its own ClusterRole: the removal of an Organization waits until
#      they are gone, also where the agent platform and its role are not
#      installed (CTL-830). It writes none.
#   5. The organization-controller lists and watches the databases by its own
#      ClusterRole, and nothing more on them: without it the watch that raises
#      an Organization's storage quota never begins (SVC-672).
#
# POSIX tools, helm and yq only (the assertions read the rendered rules, never a
# text grep, which a YAML comment would satisfy).
set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
bash "$(cd "$CHART_DIR/../../.." && pwd)/scripts/helm-dep.sh" build "$CHART_DIR" > /dev/null
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
cd "$CHART_DIR"

ORG_ROLE="templates/controllers/organization-controller-clusterrole.yaml"
ORG_TLS_ROLE="templates/controllers/organization-controller-console-tls-secret-role.yaml"
API_ROLE="templates/clusterrole-cutover-driver.yaml"

helm template ctl204 . --show-only "$ORG_ROLE" > "$TMP/org.yaml"
helm template ctl204 . --show-only "$API_ROLE" > "$TMP/api.yaml"
helm template ctl204 . --show-only "$ORG_TLS_ROLE" | yq 'select(.kind == "Role")' > "$TMP/org-tls.yaml"

for f in org api; do
  if [ "$(yq -r '.kind' "$TMP/$f.yaml")" != "ClusterRole" ]; then
    echo "FAIL: the $f render is not one ClusterRole: the gate would test nothing" >&2
    exit 1
  fi
done

# verbs_of <rendered> <apiGroup> <resource>: the verbs every rule grants on the
# resource, one per line, sorted. A rule restricted by resourceNames does not
# count: it does not grant the verb on the objects the TLS step names.
verbs_of() {
  yq -r ".rules[] | select(has(\"resourceNames\") | not) | select(.apiGroups[] == \"$2\") | select(.resources[] == \"$3\") | .verbs[]" "$1" | sort -u
}

fail=0
# granted <rendered> <apiGroup> <resource> <verb...>
granted() {
  local file="$1" group="$2" res="$3" have v
  shift 3
  have="$(verbs_of "$file" "$group" "$res")"
  for v in "$@"; do
    if ! grep -qx -- "$v" <<<"$have"; then
      echo "FAIL: ${group:-core}/${res} does not grant '${v}' (granted: $(printf '%s ' $have))"
      fail=1
    fi
  done
}
# withheld <rendered> <apiGroup> <resource> <verb...>
withheld() {
  local file="$1" group="$2" res="$3" have v
  shift 3
  have="$(verbs_of "$file" "$group" "$res")"
  for v in "$@" '*'; do
    if grep -qx -- "$v" <<<"$have"; then
      echo "FAIL: ${group:-core}/${res} grants '${v}': catalyst-api writes no console certificate, listener or route since CTL-204"
      fail=1
    fi
  done
}

echo "[org-console-tls-rbac] Case 1: the organization-controller grants every verb of the TLS step"
granted "$TMP/org.yaml" cert-manager.io certificates get list watch create update delete
granted "$TMP/org.yaml" cert-manager.io certificates/status update
granted "$TMP/org.yaml" cert-manager.io certificaterequests get
granted "$TMP/org.yaml" cert-manager.io certificaterequests/status update
granted "$TMP/org.yaml" acme.cert-manager.io orders list
granted "$TMP/org.yaml" acme.cert-manager.io challenges list
granted "$TMP/org.yaml" cert-manager.io clusterissuers get
# The issued Secret goes with the Organization. To read it, the controller has a
# right by its name, from the Organization's own tree: none here.
granted "$TMP/org-tls.yaml" "" secrets delete
if [ "$(verbs_of "$TMP/org-tls.yaml" "" secrets)" != delete ]; then
  echo "FAIL: the Role of the certificates' namespace grants more on Secrets than delete"
  fail=1
fi
granted "$TMP/org.yaml" gateway.networking.k8s.io gateways get update
granted "$TMP/org.yaml" gateway.networking.k8s.io httproutes get create update delete
granted "$TMP/org.yaml" compose.openova.io webapplicationfirewalls get list watch update

echo "[org-console-tls-rbac] Case 2: catalyst-api's role holds none of its former console write verbs"
withheld "$TMP/api.yaml" cert-manager.io certificates create update patch delete
withheld "$TMP/api.yaml" gateway.networking.k8s.io gateways patch update
withheld "$TMP/api.yaml" gateway.networking.k8s.io httproutes create update patch delete
withheld "$TMP/api.yaml" "" namespaces delete

echo "[org-console-tls-rbac] Case 2b: the organization-controller's ClusterRole reads no Secret"
if [ -n "$(verbs_of "$TMP/org.yaml" "" secrets)" ]; then
  echo "FAIL: the ClusterRole grants '$(verbs_of "$TMP/org.yaml" "" secrets | tr '\n' ' ')' on Secrets of every namespace"
  fail=1
fi
# Control: the read the console's Organization page uses stays.
granted "$TMP/api.yaml" cert-manager.io certificates get list watch

if [ "$fail" -ne 0 ]; then
  echo "org-console-tls-rbac: FAILED"
  exit 1
fi

echo "[org-console-tls-rbac] Case 3: vacuity, the case-1 assertion fails without the clusterissuers rule"
yq '.rules |= map(select((.resources | contains(["clusterissuers"])) | not))' "$TMP/org.yaml" > "$TMP/stripped.yaml"
granted "$TMP/stripped.yaml" cert-manager.io clusterissuers get > "$TMP/vacuity.txt"
if [ "$fail" -eq 0 ]; then
  echo "FAIL: the assertion passed on a render without the clusterissuers rule: it cannot fail" >&2
  exit 1
fi
fail=0
granted "$TMP/stripped.yaml" cert-manager.io certificates get list watch create update delete
if [ "$fail" -ne 0 ]; then
  echo "FAIL: the stripped render lost more than the clusterissuers rule" >&2
  exit 1
fi

echo "[org-console-tls-rbac] Case 4: the organization-controller reads the agent workers and writes none"
granted "$TMP/org.yaml" ate.dev workerpools get list watch
if [ "$(verbs_of "$TMP/org.yaml" ate.dev workerpools | wc -l)" -ne 3 ]; then
  echo "FAIL: ate.dev/workerpools grants more than get, list and watch"
  fail=1
fi
if [ "$fail" -ne 0 ]; then
  echo "org-console-tls-rbac: FAILED"
  exit 1
fi

echo "[org-console-tls-rbac] Case 5: the organization-controller lists and watches the databases and writes none"
granted "$TMP/org.yaml" postgresql.cnpg.io clusters list watch
if [ "$(verbs_of "$TMP/org.yaml" postgresql.cnpg.io clusters | wc -l)" -ne 2 ]; then
  echo "FAIL: postgresql.cnpg.io/clusters grants other than list and watch"
  fail=1
fi
if [ "$fail" -ne 0 ]; then
  echo "org-console-tls-rbac: FAILED"
  exit 1
fi
echo "org-console-tls-rbac: PASS"
