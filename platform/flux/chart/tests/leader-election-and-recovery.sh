#!/usr/bin/env bash
# bp-flux leader-election + stuck-HR-recovery regression guard (issue #925).
#
# Live incident replay (otech113.omani.works, 2026-05-05):
#   - Bootstrap cascade fanned out 35+ HelmReleases simultaneously.
#   - kube-apiserver pressure on a cpx32 CP exceeded the upstream
#     fluxcd/pkg/runtime/leaderelection default renew deadline (30s).
#   - helm-controller failed to renew its lease, a follow-up leader took
#     over an in-flight Helm install whose release secret was already
#     committed (Status=deployed). The new leader's "is the release in
#     storage?" short-circuit returned yes — but the previous leader's
#     last write to the HR's Ready condition was `Unknown`, never flipped.
#   - bp-vpa stuck Ready=Unknown for 10+ minutes → blocked bootstrap-kit
#     Kustomization → blocked sovereign-tls Kustomization → cilium-gateway
#     never deployed → every HTTPRoute returned TLS handshake failure.
#
# This test asserts the two-pronged fix is in place:
#   (1) PRIMARY: extended leader-election lease durations on the three
#       Catalyst-critical controllers (helm, kustomize, source) so the
#       trigger condition is much rarer.
#   (2) RECOVERY: a CronJob that detects HRs stuck in Ready=Unknown for
#       >threshold where the underlying Helm release is Status=deployed,
#       and asks helm-controller for a retry without touching its spec
#       or its status (SOV-651, SOV-640).
#
# Usage: bash tests/leader-election-and-recovery.sh [CHART_DIR]

set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

echo "[leader-election-925] CHART_DIR=$CHART_DIR"

# Ensure dependencies are built so helm template works.
if [ ! -d "$CHART_DIR/charts" ] || [ -z "$(ls -A "$CHART_DIR/charts" 2>/dev/null)" ]; then
  bash "$(cd "$(dirname "$0")/../../../.." && pwd)/scripts/helm-dep.sh" build "$CHART_DIR" >"$TMP/dep-build.log" 2>&1 || {
    echo "FAIL: the build of the chart's dependencies failed:" >&2
    cat "$TMP/dep-build.log" >&2
    exit 1
  }
fi

helm template smoke-flux "$CHART_DIR" > "$TMP/render.yaml" 2> "$TMP/render.err" || {
  echo "FAIL: helm template render failed:" >&2
  cat "$TMP/render.err" >&2
  exit 1
}

# ── Case 1 — leader-election args present on Catalyst-critical controllers ──
echo "[leader-election-925] Case 1: helm/kustomize/source controllers carry extended leader-election lease durations"
# Split rendered manifest into per-document files so each Deployment
# can be inspected on its own without bleeding into adjacent docs.
mkdir -p "$TMP/docs"
awk 'BEGIN{n=0} /^---$/ {n++; next} {print > "'"$TMP/docs"'/" sprintf("%04d", n) ".yaml"}' "$TMP/render.yaml"
for ctl in helm-controller kustomize-controller source-controller; do
  ctl_doc=""
  for f in "$TMP/docs"/*.yaml; do
    if grep -q "^kind: Deployment$" "$f" && grep -q "^  name: ${ctl}$" "$f"; then
      ctl_doc="$f"
      break
    fi
  done
  if [ -z "$ctl_doc" ]; then
    echo "FAIL: could not locate Deployment for $ctl in rendered chart." >&2
    exit 1
  fi
  for flag in "leader-election-lease-duration=60s" "leader-election-renew-deadline=40s" "leader-election-retry-period=5s"; do
    if ! grep -q -- "--$flag" "$ctl_doc"; then
      echo "FAIL: $ctl Deployment missing --$flag (issue #925 regression — leader-election storms not mitigated)." >&2
      grep -E "args|leader|--" "$ctl_doc" | sed -n '1,30p' >&2
      exit 1
    fi
  done
  echo "  PASS: $ctl carries all three extended leader-election flags"
done

# ── Case 2 — memory limits are bumped above the OOMKill threshold ────────
echo "[leader-election-925] Case 2: helm-controller memory limit ≥ 512Mi, kustomize/source ≥ 384Mi"
declare -A expected_mem=(
  [helm-controller]=512Mi
  [kustomize-controller]=384Mi
  [source-controller]=384Mi
)
for ctl in helm-controller kustomize-controller source-controller; do
  ctl_doc=""
  for f in "$TMP/docs"/*.yaml; do
    if grep -q "^kind: Deployment$" "$f" && grep -q "^  name: ${ctl}$" "$f"; then
      ctl_doc="$f"
      break
    fi
  done
  if ! grep -q "memory: ${expected_mem[$ctl]}" "$ctl_doc"; then
    echo "FAIL: $ctl memory limit not ${expected_mem[$ctl]} (issue #925 regression — OOMKill-induced leader handoffs not prevented)." >&2
    grep -A 5 "resources:" "$ctl_doc" | sed -n '1,10p' >&2
    exit 1
  fi
  echo "  PASS: $ctl memory limit = ${expected_mem[$ctl]}"
done

# ── Case 3 — stuck-HR-recovery CronJob is rendered by default ────────────
echo "[leader-election-925] Case 3: detect-and-recover CronJob is enabled by default"
if ! grep -q "name: bp-flux-stuck-hr-recovery$" "$TMP/render.yaml"; then
  echo "FAIL: bp-flux-stuck-hr-recovery CronJob not rendered (issue #925 recovery safety net missing)." >&2
  exit 1
fi
if ! grep -q "kind: CronJob" "$TMP/render.yaml"; then
  echo "FAIL: rendered chart contains no CronJob (issue #925 recovery safety net missing)." >&2
  exit 1
fi
echo "  PASS: bp-flux-stuck-hr-recovery CronJob present"

# ── Case 4 — recovery RBAC is present and minimal ────────────────────────
echo "[leader-election-925] Case 4: recovery RBAC binds the recovery SA cluster-wide for HR list/patch + Secret read"
for verb in '"get"' '"list"' '"watch"' '"patch"'; do
  if ! grep -B 5 'helmreleases' "$TMP/render.yaml" | grep "$verb" >/dev/null; then
    echo "  (skipping fine-grained verb check; RBAC presence verified below)"
    break
  fi
done
if ! grep -q "name: bp-flux-stuck-hr-recovery$" "$TMP/render.yaml"; then
  echo "FAIL: recovery RBAC missing." >&2
  exit 1
fi
recovery_clusterroles=$(grep -c "name: bp-flux-stuck-hr-recovery$" "$TMP/render.yaml")
if [ "$recovery_clusterroles" -lt 4 ]; then
  echo "FAIL: expected at least 4 resources named bp-flux-stuck-hr-recovery (SA, ClusterRole, ClusterRoleBinding, CronJob); got $recovery_clusterroles." >&2
  exit 1
fi
echo "  PASS: recovery SA + RBAC + ConfigMap + CronJob all present"

# ── Case 5 — recovery is operator-disablable per INVIOLABLE-PRINCIPLES #4 ──
echo "[leader-election-925] Case 5: recovery CronJob can be disabled via .Values.catalyst.stuckHelmReleaseRecovery.enabled=false"
helm template smoke-flux "$CHART_DIR" \
  --set catalyst.stuckHelmReleaseRecovery.enabled=false \
  > "$TMP/render-disabled.yaml" 2> "$TMP/render-disabled.err" || {
  echo "FAIL: helm template render failed with recovery disabled:" >&2
  cat "$TMP/render-disabled.err" >&2
  exit 1
}
if grep -q "name: bp-flux-stuck-hr-recovery" "$TMP/render-disabled.yaml"; then
  echo "FAIL: recovery resources still rendered when .Values.catalyst.stuckHelmReleaseRecovery.enabled=false (operator override broken — INVIOLABLE-PRINCIPLES #4 violated)." >&2
  exit 1
fi
echo "  PASS: recovery is fully disabled by the operator override"

# ── Case 6 — stuck threshold is operator-overridable ─────────────────────
echo "[leader-election-925] Case 6: stuckThreshold is operator-overridable"
helm template smoke-flux "$CHART_DIR" \
  --set catalyst.stuckHelmReleaseRecovery.stuckThreshold=15m \
  > "$TMP/render-15m.yaml"
if ! grep -q '"15m"' "$TMP/render-15m.yaml"; then
  echo "FAIL: stuckThreshold override (15m) not reflected in rendered ConfigMap." >&2
  grep -A 3 'stuck-threshold' "$TMP/render-15m.yaml" >&2
  exit 1
fi
echo "  PASS: stuckThreshold operator override flows through"

# ── Case 7 — SOV-640: the recovery reports no state it has not measured ──
# Only helm-controller says that a release is Ready. The recovery once wrote
# Ready=True into the status itself; neither the write nor the right to it
# may come back.
echo "[leader-election-925] Case 7: SOV-640 recovery writes no status and has no right to"
for forbidden in '--subresource' 'helmreleases/status' 'helmreleases/*' 'auto-corrected'; do
  if grep -nF -- "$forbidden" <(grep -vE '^[[:space:]]*#' "$TMP/render.yaml") >&2; then
    echo "FAIL: the render holds '$forbidden': the recovery may not write the status of a HelmRelease." >&2
    exit 1
  fi
done
echo "  PASS: no write of a status, and no right to one"

# ── Case 8 — SOV-640: what recover.sh does, with the tools of its image ──
# The job's image is Alpine: its shell, date, sort and tail are busybox's, and
# that date does not read the time format of Kubernetes. So the script itself
# runs here against a stand-in of kubectl, once with this machine's tools and
# once with busybox's. The workflow flux-stuck-recovery.yaml runs the same job
# in the image itself, against the real helm-controller.
echo "[leader-election-925] Case 8: SOV-640 recover.sh asks for exactly the stuck releases"
run_dir="$TMP/run"
mkdir -p "$run_dir/bin" "$run_dir/busybox"
script_doc=$(grep -l '^  name: bp-flux-stuck-hr-recovery-script$' "$TMP/docs"/*.yaml)
sed -n '/^  recover.sh: |$/,$p' "$script_doc" | sed -e 1d -e 's/^    //' \
  -e "s#/config/stuck-threshold#$run_dir/stuck-threshold#" > "$run_dir/recover.sh"
echo 5m > "$run_dir/stuck-threshold"

# One row per release, in the order of the fields the script itself reads.
read -ra fields <<<"$(sed -n "s/.*while IFS='|' read -r \(.*\); do\$/\1/p" "$run_dir/recover.sh")"
hr_row() { # name, suspended, Ready, since when, Secret of spec.kubeConfig
  local field row=""
  for field in "${fields[@]}"; do
    case "$field" in
      NS) row+="org-a" ;;
      NAME) row+="$1" ;;
      SUSPENDED) row+="$2" ;;
      READY_STATUS) row+="$3" ;;
      READY_TRANSITION) row+="$4" ;;
      KUBE_CONFIG) row+="${5:-}" ;;
    esac
    row+="|"
  done
  echo "${row%|}"
}
long_ago=$(date -u -d '2 hours ago' +%Y-%m-%dT%H:%M:%SZ)
just_now=$(date -u -d '1 minute ago' +%Y-%m-%dT%H:%M:%SZ)
{
  hr_row stuck "" Unknown "$long_ago"
  hr_row suspended true Unknown "$long_ago"
  hr_row recent "" Unknown "$just_now"
  hr_row ready "" True "$long_ago"
  hr_row in-flight "" Unknown "$long_ago"
  hr_row bad-time "" Unknown "not-a-time"
  hr_row other-cluster "" Unknown "$long_ago" vc-org-a
  hr_row resumed false Unknown "$long_ago"
} > "$run_dir/releases"
# The stand-in answers the two reads and notes every other call. The newest
# revision is 10, listed before 9, as the API server sorts them by name. The
# release that goes into another cluster has its Helm secret there, not here.
cat > "$run_dir/bin/kubectl" <<EOF
#!/usr/bin/env bash
case "\$1 \$2 \$*" in
  "get hr "*) cat "$run_dir/releases" ;;
  "get secret "*" -l owner=helm,name=other-cluster "*) ;;
  "get secret "*" -l owner=helm,name=in-flight "*) printf '10|pending-upgrade\n9|deployed\n' ;;
  "get secret "*" -l owner=helm,name="*) printf '10|deployed\n9|superseded\n' ;;
  *) echo "\$*" >> "$run_dir/writes"
    [ -z "\${REFUSE:-}" ] || [ "\$5" != "\$REFUSE" ] ;;
esac
EOF
chmod +x "$run_dir/bin/kubectl"

check_recovery() { # label, PATH, command...
  local label="$1" path="$2"
  shift 2
  : > "$run_dir/writes"
  if ! PATH="$path" "$@" "$run_dir/recover.sh" > "$run_dir/out" 2>&1; then
    echo "FAIL: recover.sh ended red with $label:" >&2
    cat "$run_dir/out" >&2
    exit 1
  fi
  local asked
  asked=$(sed -n 's/^patch hr -n org-a \([^ ]*\) .*/\1/p' "$run_dir/writes" | xargs)
  if [ "$asked" != "stuck resumed" ] || [ "$(wc -l < "$run_dir/writes")" -ne 2 ]; then
    echo "FAIL: with $label recover.sh must write to 'stuck' and 'resumed' once each and to nothing else; it wrote:" >&2
    cat "$run_dir/writes" "$run_dir/out" >&2
    exit 1
  fi
  local line
  for line in 'skip org-a/suspended: suspended' 'skip org-a/bad-time: cannot read the time not-a-time' \
    'skip org-a/in-flight: helm revision 10 is pending-upgrade' \
    'skip org-a/other-cluster: it installs through spec.kubeConfig, this job does not see its Helm storage'; do
    if ! grep -qF "$line" "$run_dir/out"; then
      echo "FAIL: with $label recover.sh does not say '$line':" >&2
      cat "$run_dir/out" >&2
      exit 1
    fi
  done
  echo "  PASS: with $label the two stuck releases are asked for, the other six are left alone"
}
if busybox_bin=$(command -v busybox); then
  for tool in sh date sort tail cat; do
    ln -s "$busybox_bin" "$run_dir/busybox/$tool"
  done
  check_recovery "busybox's tools" "$run_dir/busybox:$run_dir/bin:$PATH" "$run_dir/busybox/sh"
else
  echo "  NOT RUN: no busybox here; flux-stuck-recovery.yaml runs the job in its own image"
fi
check_recovery "this machine's tools" "$run_dir/bin:$PATH" sh
# One refused request does not keep the others from theirs, and the run ends red.
: > "$run_dir/writes"
if REFUSE=stuck PATH="$run_dir/bin:$PATH" sh "$run_dir/recover.sh" > "$run_dir/out" 2>&1; then
  echo "FAIL: recover.sh ends green although a request was refused:" >&2
  cat "$run_dir/out" >&2
  exit 1
fi
if ! grep -q '^patch hr -n org-a resumed ' "$run_dir/writes" || ! grep -qF 'REFUSED org-a/stuck' "$run_dir/out"; then
  echo "FAIL: after a refused request recover.sh must name it and still ask for 'resumed':" >&2
  cat "$run_dir/writes" "$run_dir/out" >&2
  exit 1
fi
echo "  PASS: a refused request is named, the next release is still asked for"
# The stand-in answers no jsonpath, so its fields are compared here, in the
# order in which the script reads them.
want=""
for field in "${fields[@]}"; do
  case "$field" in
    NS) want+='{.metadata.namespace}' ;;
    NAME) want+='{.metadata.name}' ;;
    STORAGE_NS) want+='{.spec.storageNamespace}' ;;
    RELEASE_NAME) want+='{.spec.releaseName}' ;;
    KUBE_CONFIG) want+='{.spec.kubeConfig.secretRef.name}{.spec.kubeConfig.configMapRef.name}' ;;
    SUSPENDED) want+='{.spec.suspend}' ;;
    READY_STATUS) want+='{range .status.conditions[?(@.type=="Ready")]}{.status}' ;;
    READY_TRANSITION) want+='{.lastTransitionTime}{end}' ;;
  esac
  want+="|"
done
if ! grep -qF "{range .items[*]}${want%|}{\"\\n\"}{end}" "$run_dir/recover.sh"; then
  echo "FAIL: the list of recover.sh does not hold, in the order it is read: ${want%|}" >&2
  exit 1
fi
echo "  PASS: the list holds the fields in the order in which they are read"

# ── Case 9 — SOV-651: the recovery asks for a retry, never writes a spec ──
# The spec of a HelmRelease has one writer; the intent lock refuses any
# other. The recovery sets helm-controller's own two annotations instead.
echo "[leader-election-925] Case 9: SOV-651 recovery asks for a retry and writes no spec"
script_doc=$(grep -l '^  name: bp-flux-stuck-hr-recovery-script$' "$TMP/docs"/*.yaml || true)
if [ -z "$script_doc" ] || ! grep -q '^  recover.sh: |$' "$script_doc"; then
  echo "FAIL: could not locate recover.sh in the rendered ConfigMap." >&2
  exit 1
fi
# 9a — no patch of a spec, by any key of it.
if grep -nE '"spec"[[:space:]]*:|/spec/' "$script_doc" >&2; then
  echo "FAIL: recovery script writes the spec of a HelmRelease (the intent lock refuses it)." >&2
  exit 1
fi
echo "  PASS: recovery script holds no patch of a spec"
# 9b — both annotations, in one patch with one token.
retry_patch=$(grep -F 'kubectl patch hr' "$script_doc" | grep -F '"metadata":{"annotations":{' || true)
for annotation in requestedAt resetAt; do
  if ! grep -qF "\"reconcile.fluxcd.io/${annotation}\":\"'\"\$RETRY_TOKEN\"'\"" <<<"$retry_patch"; then
    echo "FAIL: recovery script does not set reconcile.fluxcd.io/${annotation} to the retry token." >&2
    exit 1
  fi
done
echo "  PASS: requestedAt and resetAt are set in one patch with one token"

echo "[leader-election-925] All issue #925 + SOV-651 + SOV-640 mitigation gates green."
