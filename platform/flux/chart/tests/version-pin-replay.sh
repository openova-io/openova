#!/usr/bin/env bash
# bp-flux version-pin replay test — catastrophic-failure regression guard.
#
# Live incident replay (omantel.omani.works, 2026-04-29):
#   - Cloud-init pre-installed Flux core via
#       https://github.com/fluxcd/flux2/releases/download/v2.4.0/install.yaml
#   - bp-flux:1.1.1 declared `flux2` subchart 2.13.0 (= upstream
#     appVersion 2.3.0). MISMATCH against cloud-init's v2.4.0.
#   - helm-controller ran `helm install` for bp-flux on top of the
#     running v2.4.0 Flux. CRD `status.storedVersions` carried "v1"
#     from the v2.4.0 install; the chart's v2.3.0 CRDs only declare
#     "v1beta1". apiserver rejected the chart's CRD update with:
#       status.storedVersions[0]: Invalid value: "v1": must appear in
#       spec.versions
#   - Helm rolled back the install — and the rollback DELETED the
#     running Flux controller Deployments (helm-controller,
#     source-controller, kustomize-controller, image-automation,
#     image-reflector, notification-controller).
#   - Cluster lost its GitOps engine. No further HelmRelease could
#     progress. Catastrophic, in-place unrecoverable.
#
# This test replays the precondition for the catastrophic failure
# (version disagreement between cloud-init's flux2 install URL and the
# chart's `flux2` subchart pin) and FAILS LOUDLY if the disagreement is
# ever reintroduced.
#
# CTL-620 (Flux 2.8) adds two agreements of the same kind:
#   Case 5a — every controller/CLI `tag:` that values.yaml sets under
#             `flux2:` is the subchart's own default tag. values.yaml
#             overrides each image to the Harbor proxy and so must name a
#             tag; a stale tag would leave the controllers on the old
#             release while the subchart's CRDs move to the new one.
#   Case 5b — every workflow step that installs the Flux CLI with
#             fluxcd/flux2/action pins `with.version` to the release
#             cloud-init installs (without it the action installs the
#             newest release, which `flux install` then puts on the kind
#             cluster instead of the Sovereign's Flux).
#   Case 5c — the render holds no source-watcher: nothing uses it, so
#             values.yaml leaves it off (cloud-init deletes the one the
#             install.yaml creates).
# Cases 6a, 6b and 6c prove that each of them can fail.
#
# Usage: bash tests/version-pin-replay.sh [CHART_DIR]

set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
# REPO_ROOT can be overridden via env (used by Case 6's self-test which
# runs against a /tmp fake chart but still needs to validate against the
# real repo's cloud-init template).
REPO_ROOT="${REPO_ROOT:-$(cd "$CHART_DIR/../../.." && pwd)}"
# #3145 — the cloud-init control-plane template is now ONE cloud-agnostic
# template at infra/providers/_shared/ (collapsed from the per-provider copies).
CLOUDINIT_TPL="$REPO_ROOT/infra/providers/_shared/cloudinit-control-plane.tftpl"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

echo "[version-pin-replay] CHART_DIR=$CHART_DIR"
echo "[version-pin-replay] REPO_ROOT=$REPO_ROOT"

# ── Case 1 — Chart.yaml's flux2 subchart pin is set ──────────────────
echo "[version-pin-replay] Case 1: Chart.yaml declares the flux2 subchart with an explicit version"
chart_dep_version=$(awk '
  /^dependencies:/ {in_deps=1; next}
  in_deps && /name: *flux2/ {found_name=1; next}
  in_deps && found_name && /version:/ {gsub(/"/, "", $2); print $2; exit}
' "$CHART_DIR/Chart.yaml")
if [ -z "$chart_dep_version" ]; then
  echo "FAIL: Chart.yaml does not declare a flux2 subchart with `version:`. Replay precondition met (catastrophic regression)." >&2
  exit 1
fi
echo "  chart subchart pin: flux2 $chart_dep_version"

# ── Case 2 — cloud-init's install.yaml URL contains an explicit version tag ──
echo "[version-pin-replay] Case 2: cloud-init pins flux2 install.yaml to an explicit v-tag"
if [ ! -f "$CLOUDINIT_TPL" ]; then
  echo "FAIL: cloud-init template missing at $CLOUDINIT_TPL — cannot validate version pin." >&2
  exit 1
fi
cloudinit_url=$(grep -oE 'https://github.com/fluxcd/flux2/releases/download/v[0-9]+\.[0-9]+\.[0-9]+/install.yaml' "$CLOUDINIT_TPL" | sed -n 1p)
if [ -z "$cloudinit_url" ]; then
  echo "FAIL: cloud-init template at $CLOUDINIT_TPL does not pin a flux2 install.yaml URL with explicit v-tag (e.g. v2.4.0)." >&2
  exit 1
fi
cloudinit_version=$(echo "$cloudinit_url" | sed -E 's|.*/v([0-9]+\.[0-9]+\.[0-9]+)/install.yaml|\1|')
echo "  cloud-init flux2 install.yaml pin: v$cloudinit_version"

# ── Case 3 — chart subchart appVersion equals cloud-init install.yaml version ──
# The fluxcd-community `flux2` chart's `appVersion` field is the upstream
# Flux release tag (e.g. 2.4.0). It MUST match cloud-init's URL pin.
echo "[version-pin-replay] Case 3: chart's flux2 subchart appVersion equals cloud-init's pinned upstream version"
subchart_tgz="$CHART_DIR/charts/flux2-${chart_dep_version}.tgz"
subchart_dir="$CHART_DIR/charts/flux2"
if [ ! -f "$subchart_tgz" ] && [ ! -d "$subchart_dir" ]; then
  echo "  charts/ empty — running 'helm dependency build' to fetch flux2 ${chart_dep_version}"
  ( cd "$CHART_DIR" && helm dependency build >"$TMP/dep-build.log" 2>&1 ) || {
    echo "FAIL: helm dependency build failed:" >&2
    cat "$TMP/dep-build.log" >&2
    exit 1
  }
fi
if [ -f "$subchart_tgz" ]; then
  flux2_chart_yaml=$(tar -xzOf "$subchart_tgz" flux2/Chart.yaml)
  app_version=$(awk '/^appVersion:/ {gsub(/"/, "", $2); print $2; exit}' <<<"$flux2_chart_yaml")
elif [ -d "$subchart_dir" ]; then
  app_version=$(awk '/^appVersion:/ {gsub(/"/, "", $2); print $2; exit}' "$subchart_dir/Chart.yaml")
else
  echo "FAIL: helm dependency build did not produce flux2 subchart at $subchart_tgz nor $subchart_dir" >&2
  exit 1
fi
echo "  subchart flux2 ${chart_dep_version}.appVersion = ${app_version}"

if [ "$app_version" != "$cloudinit_version" ]; then
  cat >&2 <<EOF
FAIL: VERSION-PIN MISMATCH (catastrophic regression).
  cloud-init's install.yaml URL pins upstream Flux: v${cloudinit_version}
  bp-flux Chart.yaml's flux2 subchart pin (${chart_dep_version}) carries
    appVersion: ${app_version}

  These MUST match — bp-flux's HelmRelease will run \`helm install\` on
  top of the cloud-init-installed Flux. A version mismatch makes the
  CRD storedVersions update fail, Helm rolls back, and the rollback
  DELETES the running Flux controllers.

  Live verified on omantel.omani.works (2026-04-29). Either:
    (a) bump $CLOUDINIT_TPL to install v${app_version}, or
    (b) bump $CHART_DIR/Chart.yaml's flux2 subchart to a version whose
        appVersion equals v${cloudinit_version}.
EOF
  exit 1
fi
echo "  PASS: cloud-init v${cloudinit_version} == subchart appVersion ${app_version}"

# ── Case 4 — values.yaml catalystBlueprint metadata mirrors Chart.yaml dep ──
echo "[version-pin-replay] Case 4: values.yaml catalystBlueprint.upstream.version mirrors the Chart.yaml dep pin"
values_meta_version=$(awk '
  /catalystBlueprint:/ {in_meta=1; next}
  in_meta && /upstream:/ {
    line=$0
    sub(/.*version:[[:space:]]*"?/, "", line)
    sub(/".*/, "", line)
    sub(/[,}].*/, "", line)
    gsub(/[[:space:]]/, "", line)
    print line
    exit
  }
' "$CHART_DIR/values.yaml")
if [ -z "$values_meta_version" ]; then
  echo "FAIL: values.yaml does not declare catalystBlueprint.upstream.version (provenance metadata missing)." >&2
  exit 1
fi
if [ "$values_meta_version" != "$chart_dep_version" ]; then
  echo "FAIL: values.yaml catalystBlueprint.upstream.version (${values_meta_version}) != Chart.yaml flux2 subchart version (${chart_dep_version}). Provenance metadata is out of sync." >&2
  exit 1
fi
echo "  PASS: values.yaml metadata = Chart.yaml dep = ${chart_dep_version}"

# ── Case 5 — `helm template` renders cleanly with default values ─────
echo "[version-pin-replay] Case 5: helm template renders cleanly and contains the version-aligned Flux controller payload"
helm template smoke-flux "$CHART_DIR" > "$TMP/render.yaml" 2> "$TMP/render.err" || {
  echo "FAIL: helm template render failed:" >&2
  cat "$TMP/render.err" >&2
  exit 1
}
for ctl in source-controller kustomize-controller helm-controller notification-controller; do
  if ! grep -q "name: ${ctl}$" "$TMP/render.yaml"; then
    echo "FAIL: rendered chart missing Flux controller Deployment: ${ctl}" >&2
    exit 1
  fi
done
echo "  PASS: rendered chart contains all four core Flux controllers"

# ── Case 5c — the render holds no source-watcher ──
echo "[version-pin-replay] Case 5c: the rendered chart holds no source-watcher object"
if grep -n -E '^  name: source-watcher$|^ *app\.kubernetes\.io/component: source-watcher$|/fluxcd/source-watcher' "$TMP/render.yaml" > "$TMP/watcher.txt"; then
  echo "FAIL: SOURCE-WATCHER RENDERED: nothing uses source-watcher, so flux2.sourceWatcher.create must stay false. Rendered lines:" >&2
  cat "$TMP/watcher.txt" >&2
  exit 1
fi
echo "  PASS: the rendered chart holds no source-watcher"

# ── Case 5a — values.yaml image tags are the subchart's default tags ──
echo "[version-pin-replay] Case 5a: every flux2.<component>.tag in values.yaml equals the subchart's default tag"
if [ -f "$subchart_tgz" ]; then
  tar -xzOf "$subchart_tgz" flux2/values.yaml > "$TMP/subchart-values.yaml"
else
  cp "$subchart_dir/values.yaml" "$TMP/subchart-values.yaml"
fi
# "<component> <tag>" for each top-level block of the subchart that has a tag.
awk '
  /^[A-Za-z][A-Za-z0-9]*:/ { k = $1; sub(/:$/, "", k) }
  /^  tag: / { t = $2; gsub(/"/, "", t); print k, t }
' "$TMP/subchart-values.yaml" > "$TMP/subchart-tags.txt"
# "<component> <tag>" for each block under flux2: in values.yaml that sets a tag.
awk '
  /^flux2:/ { f = 1; next }
  f && /^[^ #]/ { f = 0 }
  f && /^  [A-Za-z][A-Za-z0-9]*:/ { k = $1; sub(/:$/, "", k) }
  f && /^    tag: / { t = $2; gsub(/"/, "", t); print k, t }
' "$CHART_DIR/values.yaml" > "$TMP/values-tags.txt"
compared=0
tag_fail=0
while read -r component tag; do
  want=$(awk -v k="$component" '$1 == k { print $2; exit }' "$TMP/subchart-tags.txt")
  if [ -z "$want" ]; then
    echo "FAIL: values.yaml sets flux2.${component}.tag=${tag}, but the flux2 ${chart_dep_version} subchart has no default tag for ${component}." >&2
    tag_fail=1
  elif [ "$tag" != "$want" ]; then
    echo "FAIL: TAG MISMATCH: values.yaml flux2.${component}.tag=${tag}, the flux2 ${chart_dep_version} subchart (appVersion ${app_version}) ships ${want}." >&2
    tag_fail=1
  else
    echo "  ${component}: ${tag}"
  fi
  compared=$((compared + 1))
done < "$TMP/values-tags.txt"
if [ "$compared" -eq 0 ]; then
  echo "FAIL: values.yaml sets no flux2.<component>.tag — nothing was compared (a format change of values.yaml?)." >&2
  exit 1
fi
if [ "$tag_fail" -ne 0 ]; then
  exit 1
fi
echo "  PASS: ${compared} tags equal the subchart's defaults"

# ── Case 5b — the Flux CLI action of every workflow pins the cloud-init release ──
echo "[version-pin-replay] Case 5b: every fluxcd/flux2/action step pins with.version to cloud-init's v${cloudinit_version}"
: > "$TMP/action-versions.txt"
for wf in "$REPO_ROOT"/.github/workflows/*.yaml "$REPO_ROOT"/.github/workflows/*.yml; do
  [ -f "$wf" ] || continue
  # One line "<file>:<line> <version or ->" per step that uses the action. The
  # step ends at the next line indented less than its `uses:` key, or at the
  # next list item at the step's own level.
  awk -v file="${wf#"$REPO_ROOT"/}" '
    function done_step() { if (open) print file ":" at, (ver == "" ? "-" : ver); open = 0 }
    {
      ind = match($0, /[^ ]/) - 1
      if (open && $0 !~ /^ *$/ && $0 !~ /^ *#/ && (ind < key || (ind == key - 2 && $0 ~ /^ *- /))) done_step()
      if (open && ind > key && $0 ~ /^ *version: */) { v = $0; sub(/^ *version: */, "", v); sub(/ +#.*/, "", v); gsub(/["'"'"' ]/, "", v); ver = v }
    }
    /uses: *fluxcd\/flux2\/action@/ { done_step(); open = 1; at = NR; ver = ""; key = index($0, "uses:") - 1 }
    END { done_step() }
  ' "$wf" >> "$TMP/action-versions.txt"
done
uses_n=$(wc -l < "$TMP/action-versions.txt")
if [ "$uses_n" -eq 0 ]; then
  echo "FAIL: no workflow under $REPO_ROOT/.github/workflows uses fluxcd/flux2/action — nothing was compared." >&2
  exit 1
fi
action_fail=0
while read -r where ver; do
  if [ "$ver" != "$cloudinit_version" ]; then
    echo "FAIL: FLUX ACTION VERSION MISMATCH: ${where} installs the Flux CLI ${ver} (- is the newest release), cloud-init installs v${cloudinit_version}." >&2
    action_fail=1
  else
    echo "  ${where}: ${ver}"
  fi
done < "$TMP/action-versions.txt"
if [ "$action_fail" -ne 0 ]; then
  exit 1
fi
echo "  PASS: ${uses_n} fluxcd/flux2/action steps install the Flux CLI ${cloudinit_version}"

# ── Case 6a — the tag case rejects a stale controller tag (self-test) ──
echo "[version-pin-replay] Case 6a: Case 5a rejects a values.yaml whose source-controller tag is not the subchart's (self-test)"
stale_chart="$TMP/stale-tag-chart"
mkdir -p "$stale_chart"
cp -R "$CHART_DIR"/Chart.yaml "$CHART_DIR"/templates "$CHART_DIR"/charts "$stale_chart/"
awk '
  /^flux2:/ { f = 1 }
  f && /^  sourceController:/ { s = 1 }
  f && s && /^    tag: / { print "    tag: v0.0.1-stale"; s = 0; next }
  { print }
' "$CHART_DIR/values.yaml" > "$stale_chart/values.yaml"
if cmp -s "$CHART_DIR/values.yaml" "$stale_chart/values.yaml"; then
  echo "FAIL: the self-test could not plant a stale source-controller tag (no flux2.sourceController.tag line)." >&2
  exit 1
fi
if REPO_ROOT="$REPO_ROOT" bash "$0" "$stale_chart" >"$TMP/stale.out" 2>&1; then
  echo "FAIL: self-test did NOT reject a stale source-controller tag — Case 5a is broken." >&2
  cat "$TMP/stale.out" >&2
  exit 1
fi
if ! grep -q "TAG MISMATCH: values.yaml flux2.sourceController.tag=v0.0.1-stale" "$TMP/stale.out"; then
  echo "FAIL: self-test rejected the stale tag but not for the expected reason. Output:" >&2
  cat "$TMP/stale.out" >&2
  exit 1
fi
echo "  PASS: self-test correctly rejected the stale tag"

# ── Case 6b — the action case rejects a workflow without the pinned version (self-test) ──
echo "[version-pin-replay] Case 6b: Case 5b rejects a workflow whose fluxcd/flux2/action step has no with.version (self-test)"
fake_root="$TMP/fake-root"
mkdir -p "$fake_root/$(dirname "${CLOUDINIT_TPL#"$REPO_ROOT"/}")" "$fake_root/.github/workflows"
cp "$CLOUDINIT_TPL" "$fake_root/${CLOUDINIT_TPL#"$REPO_ROOT"/}"
cat > "$fake_root/.github/workflows/fake.yaml" <<YAML
jobs:
  kind:
    steps:
      - name: Install Flux CLI
        uses: fluxcd/flux2/action@0000000000000000000000000000000000000000 # vX
      - name: Next step
        with:
          version: ${cloudinit_version}
        run: flux version --client
YAML
if REPO_ROOT="$fake_root" bash "$0" "$CHART_DIR" >"$TMP/action.out" 2>&1; then
  echo "FAIL: self-test did NOT reject a fluxcd/flux2/action step without with.version — Case 5b is broken." >&2
  cat "$TMP/action.out" >&2
  exit 1
fi
if ! grep -q "FLUX ACTION VERSION MISMATCH: .github/workflows/fake.yaml:5 installs the Flux CLI - " "$TMP/action.out"; then
  echo "FAIL: self-test rejected the workflow but not for the expected reason. Output:" >&2
  cat "$TMP/action.out" >&2
  exit 1
fi
echo "  PASS: self-test correctly rejected the unpinned action step"

# ── Case 6c — the source-watcher case rejects a values.yaml that turns it on (self-test) ──
echo "[version-pin-replay] Case 6c: Case 5c rejects a values.yaml with flux2.sourceWatcher.create true (self-test)"
watcher_chart="$TMP/watcher-chart"
mkdir -p "$watcher_chart"
cp -R "$CHART_DIR"/Chart.yaml "$CHART_DIR"/templates "$CHART_DIR"/charts "$watcher_chart/"
awk '
  /^flux2:/ { f = 1 }
  f && /^  sourceWatcher:/ { s = 1 }
  f && s && /^    create: false$/ { print "    create: true"; s = 0; next }
  { print }
' "$CHART_DIR/values.yaml" > "$watcher_chart/values.yaml"
if cmp -s "$CHART_DIR/values.yaml" "$watcher_chart/values.yaml"; then
  echo "FAIL: the self-test could not turn source-watcher on (no flux2.sourceWatcher.create: false line)." >&2
  exit 1
fi
if REPO_ROOT="$REPO_ROOT" bash "$0" "$watcher_chart" >"$TMP/watcher.out" 2>&1; then
  echo "FAIL: self-test did NOT reject a render with source-watcher — Case 5c is broken." >&2
  cat "$TMP/watcher.out" >&2
  exit 1
fi
if ! grep -q "SOURCE-WATCHER RENDERED" "$TMP/watcher.out"; then
  echo "FAIL: self-test rejected the render but not for the expected reason. Output:" >&2
  cat "$TMP/watcher.out" >&2
  exit 1
fi
echo "  PASS: self-test correctly rejected the render with source-watcher"

# ── Case 6 — rollback-destruction precondition replay ────────────────
# Simulate the disagreement that caused the omantel destruction by
# planting a fake `Chart.yaml` with a mismatched flux2 dep, run this
# very test in dry-mode against it, and assert it FAILS. This is the
# regression-guard's regression-guard: prove the test itself rejects
# the catastrophic precondition.
echo "[version-pin-replay] Case 6: replay test rejects a fake mismatched Chart.yaml (self-test of the gate)"
fake_chart="$TMP/fake-chart"
mkdir -p "$fake_chart/charts"
cp "$CHART_DIR/values.yaml" "$fake_chart/values.yaml"
cat > "$fake_chart/Chart.yaml" <<YAML
apiVersion: v2
name: bp-flux
version: 9.9.9
type: application
dependencies:
  - name: flux2
    version: "2.13.0"
    repository: "https://fluxcd-community.github.io/helm-charts"
YAML
# Re-use the already-fetched 2.13.0 subchart if present in the working
# tree; otherwise download it via helm dependency build.
if [ -f "$REPO_ROOT/.test-cache/flux2-2.13.0.tgz" ]; then
  cp "$REPO_ROOT/.test-cache/flux2-2.13.0.tgz" "$fake_chart/charts/flux2-2.13.0.tgz"
else
  ( cd "$fake_chart" && helm dependency build >"$TMP/fake-dep-build.log" 2>&1 ) || {
    echo "  (skip Case 6: could not fetch flux2 2.13.0 for the self-test)" >&2
    echo "[version-pin-replay] All upstream gates green; self-test skipped (offline)."
    exit 0
  }
fi
# Run THIS test against the fake chart and assert non-zero exit.
# Pass REPO_ROOT through so Case 2 (cloud-init lookup) still resolves.
if REPO_ROOT="$REPO_ROOT" bash "$0" "$fake_chart" >"$TMP/fake.out" 2>&1; then
  echo "FAIL: self-test did NOT reject the mismatched fake chart — the gate is broken." >&2
  cat "$TMP/fake.out" >&2
  exit 1
fi
if ! grep -q "VERSION-PIN MISMATCH" "$TMP/fake.out"; then
  echo "FAIL: self-test rejected the fake chart but not for the expected reason. Output:" >&2
  cat "$TMP/fake.out" >&2
  exit 1
fi
echo "  PASS: self-test correctly rejected the catastrophic fake (mismatch detected)"

echo "[version-pin-replay] All bp-flux version-pin gates green."
