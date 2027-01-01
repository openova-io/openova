#!/usr/bin/env bash
# bp-chargeback — the Sovereign's Kyverno policy set, applied to the rendered
# chart (EPIC #6867).
#
# WHAT
#   Renders this chart the way the bootstrap-kit slot 13f and a per-Org install
#   do (enforcement off AND over events on the bus; adapter.billingHook.callbackSecret set),
#   renders every ClusterPolicy and ValidatingPolicy of platform/kyverno-policies/chart but
#   the image rule cosign-verified and the two rules that read the Gateways,
#   route-host-ownership and dns-name-ownership, at its canonical action
#   (compliancePolicies.bootstrapMode=false), and runs
#   `kyverno apply <policies> --resource <render>` with the kyverno CLI. Any
#   `fail` or `error` result fails this gate.
#
# WHY
#   hw307 2026-09-11, namespace chargeback, PolicyReports 30 pass / 7 fail:
#   otel-injected, prometheus-scrape, topology-spread and secret-not-in-env on
#   Deployment/chargeback, resource-requests on the CNPG instance Pod, and
#   secret-not-in-env on both hook Jobs. Every one of them was decidable from
#   the rendered YAML alone — nothing here needs a cluster — so the proof moves
#   from "discovered live" to "blocked at PR time" (the check-kyverno-proxy-
#   images.sh shape, but with the real policy engine instead of a re-hand-
#   rolled predicate).
#
# HOW THE RENDER IS MADE ADMISSION-FAITHFUL
#   Flux's helm-controller post-renders every object it applies with the labels
#   helm.toolkit.fluxcd.io/name + helm.toolkit.fluxcd.io/namespace, which is
#   what the flux-managed (Enforce) policy keys on. `helm template` does not
#   add them, so this script stamps exactly those two labels (and the release
#   namespace) before applying the policies — the same object the apiserver
#   sees on a Sovereign. Nothing else is altered.
#
# WHAT IT CANNOT SEE
#   The CNPG instance Pod is created by the CNPG operator, not by the chart;
#   the policy that failed on it (resource-requests/requests-pod) reads the
#   Cluster spec's `resources` block, which tests/render-contract.sh asserts.
#
# KYVERNO CLI
#   Pinned below to the Sovereign's Kyverno appVersion (platform/kyverno/chart/
#   Chart.yaml) with the release's published sha256 (checksums.txt on the
#   GitHub release). A `kyverno` on PATH reporting exactly that version is
#   used; otherwise the pinned release is downloaded once into a cache dir.
#   KYVERNO_BIN=<path> overrides both (local runs).
#
# VACUITY GUARDS (each one fails the gate)
#   - the policy set must contain the five policies named above;
#   - the CLI must report > 0 policy rules applied to >= 10 resources (a
#     multi-doc file that also carries ClusterRoles loads ZERO policies on
#     kyverno 1.13-1.18 — silently; this guard is what caught it);
#   - every rendered object must carry the stamped Flux labels.
#
# Usage: tests/kyverno-policies.sh [chart_dir]   (CI passes chart_dir)

set -euo pipefail

# = platform/kyverno/chart/Chart.yaml appVersion (Sovereign Kyverno). v1.18.0
# cannot judge a ValidatingPolicy against a CiliumNetworkPolicy of this render
# ("failed to map gvk to gvr cilium.io/v2"); v1.19.2 can (measured, CMP-062).
KYVERNO_CLI_VERSION="v1.19.2"
declare -A KYVERNO_CLI_SHA256=(
  ["x86_64"]="357eaf1df8bc24ddd5a73979fadeaae6a032e8710f11af264229756e4956bf4a"
  ["arm64"]="250f2a02f143d5c6425e686b13c130d3a3ba7372dba6a7210d599d1b0dd12e92"
)
REQUIRED_POLICIES=(prometheus-scrape otel-injected topology-spread secret-not-in-env resource-requests flux-managed)

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
chart_dir="$(cd "$chart_dir" && pwd)"
repo_root="$(cd "$chart_dir/../../.." && pwd)"
policies_chart="$repo_root/platform/kyverno-policies/chart"
kyverno_chart="$repo_root/platform/kyverno/chart/Chart.yaml"
helm="${HELM_BIN:-helm}"
FQDN=hw305.omani.works

fail() { echo "FAIL: $*" >&2; exit 1; }
for tool in "$helm" yq awk sha256sum tar curl; do
  command -v "$tool" >/dev/null 2>&1 || fail "$tool not on PATH"
done
[ -d "$policies_chart/templates/baseline" ] || fail "policy source missing at $policies_chart/templates/baseline"

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

# ── kyverno CLI ─────────────────────────────────────────────────────────────
sovereign_kyverno="$(awk '/^appVersion:/{gsub(/"/,"",$2); print $2}' "$kyverno_chart")"
if [ "$sovereign_kyverno" != "$KYVERNO_CLI_VERSION" ]; then
  echo "WARN: kyverno CLI pin $KYVERNO_CLI_VERSION differs from the Sovereign's Kyverno $sovereign_kyverno ($kyverno_chart) — bump KYVERNO_CLI_VERSION + KYVERNO_CLI_SHA256 in $0" >&2
fi

resolve_kyverno() {
  if [ -n "${KYVERNO_BIN:-}" ]; then
    [ -x "$KYVERNO_BIN" ] || fail "KYVERNO_BIN=$KYVERNO_BIN is not executable"
    echo "$KYVERNO_BIN"; return
  fi
  if command -v kyverno >/dev/null 2>&1 && kyverno version 2>/dev/null | grep "Version: ${KYVERNO_CLI_VERSION#v}$" >/dev/null; then
    command -v kyverno; return
  fi
  local arch
  case "$(uname -m)" in
    x86_64|amd64) arch=x86_64 ;;
    aarch64|arm64) arch=arm64 ;;
    *) fail "no kyverno CLI checksum pinned for $(uname -m); set KYVERNO_BIN" ;;
  esac
  local cache="${KYVERNO_CLI_CACHE:-${XDG_CACHE_HOME:-${HOME:-/tmp}/.cache}/openova/kyverno-cli/$KYVERNO_CLI_VERSION}"
  if [ ! -x "$cache/kyverno" ]; then
    mkdir -p "$cache"
    local tgz="$cache/kyverno-cli.tgz"
    local url="https://github.com/kyverno/kyverno/releases/download/${KYVERNO_CLI_VERSION}/kyverno-cli_${KYVERNO_CLI_VERSION}_linux_${arch}.tar.gz"
    echo "kyverno CLI $KYVERNO_CLI_VERSION not on PATH — fetching $url" >&2
    curl -sSfL --retry 3 --retry-all-errors -o "$tgz" "$url" || fail "download failed: $url"
    echo "${KYVERNO_CLI_SHA256[$arch]}  $tgz" | sha256sum -c - >/dev/null 2>&1 || fail "sha256 mismatch for $url (expected ${KYVERNO_CLI_SHA256[$arch]})"
    tar -xzf "$tgz" -C "$cache" kyverno || fail "could not extract kyverno from $tgz"
    rm -f "$tgz"
  fi
  echo "$cache/kyverno"
}
kyverno="$(resolve_kyverno)"
echo "kyverno CLI: $kyverno ($("$kyverno" version 2>/dev/null | awk '/^Version/{print $2}'))"

# ── policy set: every ClusterPolicy and ValidatingPolicy at its canonical action ──
# The policy chart declares platform/kube-access-lib as a file:// dependency
# (#8403); a fresh clone has not built it, so resolve it from the local bytes.
if ! ls "$policies_chart"/charts/kube-access-lib-*.tgz >/dev/null 2>&1; then
  "$helm" dependency build "$policies_chart" >/dev/null 2>&1 \
    || fail "could not resolve the kube-access-lib dependency of $policies_chart"
fi
# imageVerification.enabled=false leaves cosign-verified out: the image rule
# verifies at the registry named in the image (ghcr.io), which a render-time
# gate cannot reach for an unpublished image tag, and the CLI reports a fail
# then whatever the action. Gate check SEC-G14 proves the rule on a Sovereign.
# routeHostOwnership.enabled=false and dnsNameOwnership.enabled=false leave
# route-host-ownership and dns-name-ownership out: they read the owner of a name
# from the Gateways of the cluster, and without a cluster the read is an error.
# tools/guards/cmd/kit-policies renders those Gateways and applies both rules to
# this chart as the kit installs it.
"$helm" template kp "$policies_chart" --set compliancePolicies.bootstrapMode=false \
  --set compliancePolicies.routeHostOwnership.enabled=false \
  --set compliancePolicies.dnsNameOwnership.enabled=false \
  --set imageVerification.enabled=false > "$work/policies-all.yaml" 2>"$work/policies.err" \
  || fail "rendering $policies_chart failed: $(head -3 "$work/policies.err")"
# ClusterPolicy and ValidatingPolicy documents ONLY — the CLI loads zero policies from a file that
# also carries the chart's ClusterRoles (see VACUITY GUARDS).
yq 'select(.kind == "ClusterPolicy" or .kind == "ValidatingPolicy")' "$work/policies-all.yaml" > "$work/policies.yaml"
policy_count="$(grep -c -E '^kind: (ClusterPolicy|ValidatingPolicy)$' "$work/policies.yaml" || true)"
[ "$policy_count" -ge 20 ] || fail "only $policy_count policies rendered from $policies_chart — expected the full baseline set"
for p in "${REQUIRED_POLICIES[@]}"; do
  yq -e "select((.kind == \"ClusterPolicy\" or .kind == \"ValidatingPolicy\") and .metadata.name == \"$p\") | .metadata.name" "$work/policies.yaml" >/dev/null 2>&1 \
    || fail "policy $p is missing from the rendered set — the gate would pass on nothing"
done
echo "policy set: $policy_count policies (canonical actions), incl. ${REQUIRED_POLICIES[*]}"

# ── chart renders ───────────────────────────────────────────────────────────
render() {
  "$helm" template chargeback "$chart_dir" --namespace chargeback \
    --api-versions cilium.io/v2 --api-versions postgresql.cnpg.io/v1 "$@" 2>/dev/null
}
# helm-controller's post-render labels + the release namespace (see header).
stamp_flux() {
  yq '
    select(.kind != null)
    | .metadata.labels."helm.toolkit.fluxcd.io/name" = "chargeback"
    | .metadata.labels."helm.toolkit.fluxcd.io/namespace" = "chargeback"
    | with(select(.kind != "ClusterRole" and .kind != "ClusterRoleBinding"); .metadata.namespace = (.metadata.namespace // "chargeback"))
  '
}

# A: the Sovereign slot with platform enforcement off (transport none, no bus).
render --set "sovereignFqdn=$FQDN" --set enforcement.transport=none | stamp_flux > "$work/render-a.yaml"
# B: the Sovereign slot fully wired — adapter on, the bus named, enforcement
#    over events (the default), billing callback Secret named, SMTP Secret
#    named.
render --set "sovereignFqdn=$FQDN" --set adapter.enabled=true \
  --set nats.url=nats://nats-jetstream.nats-system.svc.cluster.local:4222 \
  --set adapter.billingHook.callbackSecret=chargeback-billing-callback \
  --set adapter.billingHook.tokenSecret=chargeback-billing-hook \
  --set smtp.existingSecret=chargeback-smtp \
  --set einvoice.profile=oman \
  --set einvoice.signingKey.existingSecret=chargeback-einvoice-signer \
  --set einvoice.keyId=omt-2026 | stamp_flux > "$work/render-b.yaml"

for r in a b; do
  f="$work/render-$r.yaml"
  docs="$(grep -c '^kind: ' "$f" || true)"
  [ "$docs" -ge 10 ] || fail "render $r produced only $docs objects — the chart did not render"
  stamped="$(grep -c 'helm.toolkit.fluxcd.io/name: chargeback' "$f" || true)"
  [ "$stamped" -eq "$docs" ] || fail "render $r: $stamped of $docs objects carry the Flux post-render label — the stamp step is broken"
done
grep -A1 -- '- name: ENFORCEMENT_TRANSPORT$' "$work/render-b.yaml" | grep 'value: "events"' >/dev/null || fail "render b did not wire enforcement over events — the enforcement env is not under test"
grep -A1 -- '- name: ENFORCEMENT_TRANSPORT$' "$work/render-a.yaml" | grep 'value: "none"' >/dev/null || fail "render a did not carry enforcement.transport=none"
grep -q 'name: NATS_URL' "$work/render-b.yaml" || fail "render b did not wire the bus — the events transport has no bus under test"
# E-invoicing renders env whose names sit closest to `secret-not-in-env`: the
# policy matches (?i)(PASSWORD|TOKEN|KEY|SECRET) as a SUBSTRING against any env
# carrying a literal value, so a name like EINVOICE_SIGNING_KEY_FILE is refused
# on a Sovereign despite the _FILE suffix. Rendering the feature OFF would test
# a surface that cannot fail, so render b turns it on and this asserts it did.
grep -q 'name: EINVOICE_SIGNER_PATH' "$work/render-b.yaml" || fail "render b did not wire e-invoicing — the signing-key env is not under test"
grep -q 'name: EINVOICE_PROFILE' "$work/render-a.yaml" && fail "render a wired e-invoicing with einvoice.profile unset"
grep -qE 'name: EINVOICE_[A-Z_]*(PASSWORD|TOKEN|KEY|SECRET)' "$work/render-b.yaml" && fail "an e-invoice env name carries a secret-shaped substring with a literal value — secret-not-in-env refuses it on a Sovereign"

# ── apply ───────────────────────────────────────────────────────────────────
overall=0
for r in a b; do
  f="$work/render-$r.yaml"
  out="$work/apply-$r.txt"
  set +e
  "$kyverno" apply "$work/policies.yaml" --resource "$f" > "$out" 2>"$work/apply-$r.err"
  rc=$?
  set -e
  applying="$(grep -m1 -oE 'Applying [0-9]+ policy rule\(s\) to [0-9]+ resource\(s\)' "$out" || true)"
  rules="$(grep -oE '^Applying [0-9]+' <<<"$applying" | grep -oE '[0-9]+' || echo 0)"
  resources="$(grep -oE 'to [0-9]+ resource' <<<"$applying" | grep -oE '[0-9]+' || echo 0)"
  summary="$(grep -m1 -E '^pass: [0-9]+, fail: [0-9]+' "$out" || true)"
  [ -n "$summary" ] || { cat "$out" "$work/apply-$r.err" >&2; fail "render $r: kyverno apply printed no summary (rc=$rc)"; }
  n_fail="$(grep -oE 'fail: [0-9]+' <<<"$summary" | grep -oE '[0-9]+')"
  n_err="$(grep -oE 'error: [0-9]+' <<<"$summary" | grep -oE '[0-9]+')"
  n_pass="$(grep -oE 'pass: [0-9]+' <<<"$summary" | grep -oE '[0-9]+')"
  echo "render $r: $applying — $summary"
  # vacuity: the engine must have evaluated real rules against real objects.
  [ "$rules" -gt 0 ] || { overall=1; echo "FAIL render $r: 0 policy rules applied — the policy file did not load" >&2; }
  [ "$resources" -ge 10 ] || { overall=1; echo "FAIL render $r: only $resources resources evaluated" >&2; }
  [ "$n_pass" -gt 0 ] || { overall=1; echo "FAIL render $r: zero passes — nothing was evaluated" >&2; }
  if [ "$n_fail" -ne 0 ] || [ "$n_err" -ne 0 ]; then
    overall=1
    echo "FAIL render $r: $n_fail fail / $n_err error — the Sovereign's PolicyReports would carry these rows:" >&2
    grep -E -A2 '^policy .* -> resource .* (failed|error)' "$out" | sed 's/^/  /' >&2
    [ -s "$work/apply-$r.err" ] && sed 's/^/  stderr: /' "$work/apply-$r.err" >&2
  fi
done

[ "$overall" -eq 0 ] || exit 1
echo "PASS: bp-chargeback satisfies all $policy_count bp-kyverno-policies policies (kyverno CLI $KYVERNO_CLI_VERSION; enforcement none + events, callbackSecret set; zero fail, zero error)"
