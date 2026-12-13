#!/usr/bin/env bash
# check-continuum-no-workload-mutation.sh — ADR-0015 D8 guard.
#
# Continuum moves a Primary ONLY by committing to Git; the native operators
# (Flux, CNPG, the chart's own Services/routes, PowerDNS records) carry the
# change out. The pre-D8 sequencer instead patched CNPG Clusters, HTTPRoutes
# and PowerDNS directly, exec'd into pods and deleted them. This guard keeps
# that from coming back, at both layers:
#
#   1. Go source (core/controllers/continuum, non-test): no Kubernetes write
#      verb except a status-subresource Patch on Continuum / Application; no
#      pod exec; no non-GET HTTP request (Git writes go through
#      core/controllers/pkg/gitea, outside this tree).
#   2. Chart RBAC (products/continuum/chart/templates/rbac.yaml): every rule
#      granting a verb beyond get/list/watch must be on an allowed resource
#      (continuums/status, applications/status, leases for in-region leader
#      election, events).
#
# One lock is allowed besides the leases: the reboot agent's. While a
# transition of its region runs, Continuum holds kured's own lock (an
# annotation of the DaemonSet named kured) so that kured starts no drain
# (internal/reboot). Allowed exactly: the one merge-patch call in
# internal/reboot/reboot.go, and an RBAC rule on daemonsets with patch as its
# only write verb and resourceNames ["kured"]. Any other DaemonSet write, or
# that rule without resourceNames, still fails.
#
# One HTTP writer is allowed: the writer lease on the witness (ADR-0027). The
# lease client takes and renews the lease with PUT and gives it back with
# DELETE; those calls go to the witness, not to a workload. Allowed exactly:
# http.MethodPut and http.MethodDelete in the one file
# internal/writerlease/client.go of the Continuum tree. Any other method there,
# and those two methods in any other file, still fail.
#
# Usage:
#   scripts/check-continuum-no-workload-mutation.sh              # scan the tree
#   scripts/check-continuum-no-workload-mutation.sh --self-test  # prove both directions
set -euo pipefail

scan() {
  local src="$1" rbac="$2"
  python3 - "$src" "$rbac" <<'PY'
import os, re, sys
src, rbac, bad = sys.argv[1], sys.argv[2], []
LEASE_CLIENT, LEASE_METHODS = os.path.join('internal', 'writerlease', 'client.go'), re.compile(r'http\.Method(Put|Delete)\b')
WRITE = re.compile(r'\.(Create|Update|UpdateStatus|Delete|DeleteCollection|Apply|ApplyStatus)\(\s*ctx')
PATCH = re.compile(r'\.Patch\(')
STATUS_PATCH = re.compile(r'Resource\((ContinuumGVR|observe\.ApplicationGVR|ApplicationGVR)\).*\.Patch\(.*"status"\)|Resource\(kuredDaemonSetGVR\)\.Namespace\(a\.ns\(\)\)\.Patch\(ctx, a\.name\(\), types\.MergePatchType, body, metav1\.PatchOptions\{\}\)')
FORBIDDEN = [
    (re.compile(r'"k8s\.io/client-go/tools/remotecommand"'), 'pod exec (remotecommand)'),
    (re.compile(r'pods/exec|SubResource\("exec"\)'), 'pod exec'),
    (re.compile(r'http\.Method(Post|Put|Patch|Delete)\b'), 'non-GET HTTP request (Git writes belong in pkg/gitea)'),
    (re.compile(r'"(POST|PUT|PATCH|DELETE)"'), 'non-GET HTTP request literal'),
]
for root, _, files in os.walk(src):
    for f in files:
        if not f.endswith('.go') or f.endswith('_test.go'):
            continue
        p = os.path.join(root, f)
        for n, line in enumerate(open(p, encoding='utf-8'), 1):
            s = line.strip()
            if s.startswith('//'):
                continue
            if WRITE.search(s):
                bad.append(f'{p}:{n}: Kubernetes write verb: {s}')
            if PATCH.search(s) and not STATUS_PATCH.search(s):
                bad.append(f'{p}:{n}: Patch outside the Continuum/Application status subresource: {s}')
            for rx, why in FORBIDDEN:
                if rx.search(LEASE_METHODS.sub('', s) if os.path.relpath(p, src) == LEASE_CLIENT else s):
                    bad.append(f'{p}:{n}: {why}: {s}')
READ = {'get', 'list', 'watch'}
ALLOWED = {'continuums/status', 'applications/status', 'leases', 'events'}
text = open(rbac, encoding='utf-8').read()
for m in re.finditer(r'resources:\s*\[([^\]]*)\]\s*\n\s*verbs:\s*\[([^\]]*)\](\s*\n\s*resourceNames:\s*\["kured"\])?', text):
    res = {x.strip().strip('"\'') for x in m.group(1).split(',') if x.strip()}
    verbs = {x.strip().strip('"\'') for x in m.group(2).split(',') if x.strip()}
    if verbs - READ and not res <= ALLOWED and not (m.group(3) and res == {"daemonsets"} and verbs - READ <= {"patch"}):
        bad.append(f'{rbac}: write verbs {sorted(verbs - READ)} on {sorted(res - ALLOWED)} — Continuum may write only {sorted(ALLOWED)}')
if bad:
    print('check-continuum-no-workload-mutation: FAIL — Continuum must act through Git only (ADR-0015 D8):')
    for b in bad:
        print('  ' + b)
    sys.exit(1)
print(f'check-continuum-no-workload-mutation: OK ({src}, {rbac})')
PY
}

if [[ "${1:-}" == "--self-test" ]]; then
  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' EXIT
  mkdir -p "$tmp/clean/internal/writerlease" "$tmp/dirty/internal/writerlease" "$tmp/dirty/internal/promote"
  # The lease client: PUT and DELETE in internal/writerlease/client.go pass.
  cat >"$tmp/clean/internal/writerlease/client.go" <<'GO'
package writerlease
func (c *Client) take() {
	resp, err := c.do(ctx, http.MethodPut, slot, body, map[string]string{"If-Match": strconv.FormatInt(gen, 10)})
	resp, err = c.do(ctx, http.MethodDelete, slot, nil, nil)
}
GO
  # PUT and DELETE in any other file fail: another file of the same folder, and a
  # client.go on another path; any other method in the lease client fails too.
  cat >"$tmp/dirty/internal/writerlease/holder.go" <<'GO'
package writerlease
func (c *Client) take() {
	resp, err := c.do(ctx, http.MethodPut, slot, body, nil)
	resp, err = c.do(ctx, http.MethodDelete, slot, nil, nil)
}
GO
  cp "$tmp/dirty/internal/writerlease/holder.go" "$tmp/dirty/internal/promote/client.go"
  sed 's/http\.MethodPut/http.MethodPost/; /MethodDelete/d' "$tmp/dirty/internal/writerlease/holder.go" >"$tmp/dirty/internal/writerlease/client.go"
  cat >"$tmp/clean/ok.go" <<'GO'
package x
func f() {
	_, _ = c.Dyn.Resource(ContinuumGVR).Namespace(ns).Patch(ctx, name, types.MergePatchType, body, metav1.PatchOptions{}, "status")
	_, _ = c.Dyn.Resource(observe.HelmReleaseGVR).Namespace("").List(ctx, metav1.ListOptions{})
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	_, err = a.Dyn.Resource(kuredDaemonSetGVR).Namespace(a.ns()).Patch(ctx, a.name(), types.MergePatchType, body, metav1.PatchOptions{})
}
GO
  cat >"$tmp/clean/rbac.yaml" <<'YAML'
rules:
  - apiGroups: ["postgresql.cnpg.io"]
    resources: ["clusters"]
    verbs: ["get", "list", "watch"]
  - apiGroups: ["dr.openova.io"]
    resources: ["continuums/status"]
    verbs: ["get", "patch"]
  - apiGroups: ["apps"]
    resources: ["daemonsets"]
    verbs: ["get", "patch"]
    resourceNames: ["kured"]
YAML
  cat >"$tmp/dirty/bad.go" <<'GO'
package x
func f() {
	_, _ = c.Dyn.Resource(CNPGClusterGVR).Namespace(ns).Patch(ctx, name, types.MergePatchType, body, metav1.PatchOptions{})
	_ = c.Dyn.Resource(PodGVR).Namespace(ns).Delete(ctx, name, metav1.DeleteOptions{})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, pdnsURL, nil)
	_, _ = c.Dyn.Resource(kuredDaemonSetGVR).Namespace(ns).Patch(ctx, "kube-proxy", types.MergePatchType, body, metav1.PatchOptions{})
}
GO
  cat >"$tmp/dirty/rbac.yaml" <<'YAML'
rules:
  - apiGroups: ["postgresql.cnpg.io"]
    resources: ["clusters"]
    verbs: ["get", "list", "watch", "patch"]
  - apiGroups: ["apps"]
    resources: ["daemonsets"]
    verbs: ["get", "patch"]
YAML
  if ! scan "$tmp/clean" "$tmp/clean/rbac.yaml" >/dev/null; then
    echo "self-test FAIL: clean fixture rejected"; exit 1
  fi
  out="$(scan "$tmp/dirty" "$tmp/dirty/rbac.yaml" || true)"
  for want in "Patch outside" "Kubernetes write verb" "non-GET HTTP" "write verbs ['patch'] on ['clusters']" "kube-proxy" "write verbs ['patch'] on ['daemonsets']" \
    "writerlease/holder.go:3: non-GET HTTP" "writerlease/holder.go:4: non-GET HTTP" "promote/client.go:3: non-GET HTTP" "promote/client.go:4: non-GET HTTP" "writerlease/client.go:3: non-GET HTTP"; do
    if ! grep -qF "$want" <<<"$out"; then
      echo "self-test FAIL: dirty fixture not caught: $want"; echo "$out"; exit 1
    fi
  done
  echo "check-continuum-no-workload-mutation: self-test OK (clean passes, the kured lock and the lease client's PUT and DELETE included; CNPG patch, pod delete, PowerDNS POST, another DaemonSet patch, RBAC writes, PUT and DELETE outside the lease client and POST in it all caught; no cluster contacted)"
  exit 0
fi

ROOT="${ROOT:-$(cd "$(dirname "$0")/.." && pwd)}"
scan "$ROOT/core/controllers/continuum" "$ROOT/products/continuum/chart/templates/rbac.yaml"
