#!/usr/bin/env bash
# bp-catalyst-platform — baseline-CNP allow-list contract gate.
#
# Verifies that `templates/network-policies/baseline-catalyst-system.yaml`
# continues to allow the load-bearing east-west and egress surfaces that
# customer journey and Sovereign handover depend on. This gate was
# created in response to the 3-PR regression cascade in May 2026:
#
#   - #1785 (chart 1.4.171) introduced the baseline CNP for
#     catalyst-system with WORLD egress restricted to TCP/443 ONLY and
#     NO `catalyst`/`flux-system`/`kube-system` namespace ingress
#     allow-list.
#   - #1803 (chart 1.4.177) re-added SMTP egress (587/465/25 TCP) after
#     catalyst-api PIN-issue 502'd on every fresh onboarding.
#   - #1847 (chart 1.4.178) re-added ingress from `catalyst` namespace
#     (cutover Pods → catalyst-api on TCP/8080) after t24 fresh-prov
#     handover hung at WAIT_TIMEOUT_SECONDS=1500s.
#
# The cascade shipped because nothing in CI rendered the chart and
# asserted on the rendered CNP shape. This script fills that gap so
# any future narrowing of the allow-list — accidental or otherwise —
# fails Blueprint Release publish BEFORE the OCI artifact reaches a
# Sovereign. See issue #1850.
#
# Test framework: pure `helm template` + grep/awk on rendered YAML,
# matching the established `platform/self-sovereign-cutover/chart/
# tests/cutover-contract.sh` pattern. Picked up automatically by
# `.github/workflows/blueprint-release.yaml` (the "Run chart
# integration tests (chart/tests/*.sh)" step at line 384).
#
# Usage: bash tests/baseline-cnp-allowlist.sh [CHART_DIR]

set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
# The chart depends on platform/secrets-lib (SEC-216): build it into charts/ before the first render.
helm dependency build --skip-refresh "$CHART_DIR" > /dev/null
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

cd "$CHART_DIR"

CNP_TEMPLATE="templates/network-policies/baseline-catalyst-system.yaml"

echo "[baseline-cnp] Case 1: chart renders the baseline-catalyst-system CNP with defaults"
helm template smoke . --show-only "${CNP_TEMPLATE}" > "$TMP/cnp.yaml"
if ! grep -q "name: baseline-default-deny" "$TMP/cnp.yaml"; then
  echo "FAIL: baseline-default-deny CNP missing from default render — chart broken or template renamed" >&2
  exit 1
fi
if ! grep -q "namespace: catalyst-system" "$TMP/cnp.yaml"; then
  echo "FAIL: baseline CNP not scoped to catalyst-system namespace" >&2
  exit 1
fi
if ! grep -q "kind: CiliumNetworkPolicy" "$TMP/cnp.yaml"; then
  echo "FAIL: baseline CNP is not a CiliumNetworkPolicy (regressed to CCNP or NetworkPolicy?)" >&2
  exit 1
fi
echo "  PASS (baseline-default-deny CNP rendered, namespaced to catalyst-system)"

echo "[baseline-cnp] Case 2: egress allow-list includes SMTP submission (TCP/587) — #1803 regression guard"
# The catalyst-api PIN-issue handler calls mail.openova.io:587. Without
# 587 in the world-egress allow-list, /api/v1/auth/pin-request returns
# 502 and every fresh onboarding is blocked. This was caught LIVE on
# t22 2026-05-18 after chart 1.4.171 rolled out. Re-narrowing this
# block — even "for security hardening" — must fail CI here.
if ! grep -E '^\s*-\s+port:\s+"587"' "$TMP/cnp.yaml" >/dev/null; then
  echo "FAIL: egress port 587/TCP missing — PIN-issue email delivery will 502 (#1803 regression)" >&2
  exit 1
fi
# Confirm 587 is on a toEntities:[world] rule, not accidentally on a
# kube-dns toEndpoints block (which would be a different bug).
#
# Every yes-or-no search in this file reads its text whole: a here-string, or
# grep on the file. A writer piped into grep -q is cut off when grep stops at
# its first match, and pipefail then fails the case although the match was
# found (8 in 1000 runs for a 4.5 KiB slice, now and then on the runner).
# tools/guards/cmd/pipe-cannot-break fails on echo or printf of a variable
# piped into grep -q; a command as the writer (awk '/egress:/,0' "$f" |
# grep -q x, the larger source of the flake here) it does not judge: review
# holds that one.
if ! grep -q ok <<<"$(awk '/toEntities:/,/toPorts:/{block=block"\n"$0} /port: "587"/{if (block ~ /world/) {print "ok"; exit 0}; exit 1}' "$TMP/cnp.yaml")"; then
  # Looser fallback: render the egress section and confirm world + 587 co-occur within 30 lines.
  if ! grep -q '\- world' <<<"$(awk '/egress:/,0' "$TMP/cnp.yaml" | grep -B30 'port: "587"')"; then
    echo "FAIL: port 587/TCP exists but not scoped to toEntities:[world] (#1803)" >&2
    exit 1
  fi
fi
echo "  PASS (egress TCP/587 SMTP submission allowed to world)"

echo "[baseline-cnp] Case 3: egress allow-list includes SMTPS (TCP/465) — #1803 regression guard"
# 465 is the SMTPS fallback path. Stalwart accepts both 587 and 465;
# the chart-1.4.177 fix added BOTH so a future Stalwart deployment that
# disables 587 doesn't silently rebreak PIN-issue.
if ! grep -E '^\s*-\s+port:\s+"465"' "$TMP/cnp.yaml" >/dev/null; then
  echo "FAIL: egress port 465/TCP missing — SMTPS fallback unavailable (#1803 regression)" >&2
  exit 1
fi
echo "  PASS (egress TCP/465 SMTPS allowed)"

echo "[baseline-cnp] Case 4: egress allow-list includes legacy SMTP (TCP/25) — #1803 regression guard"
# 25 is the legacy SMTP fallback path. Same reasoning as 465.
if ! grep -E '^\s*-\s+port:\s+"25"' "$TMP/cnp.yaml" >/dev/null; then
  echo "FAIL: egress port 25/TCP missing — legacy SMTP fallback unavailable (#1803 regression)" >&2
  exit 1
fi
echo "  PASS (egress TCP/25 legacy SMTP allowed)"

echo "[baseline-cnp] Case 5: egress includes HTTPS (TCP/443) to world"
# 443 is the original allow from chart 1.4.171 — Dynadot, S3, GitHub,
# ghcr/harbor pulls. Belt-and-braces guard.
if ! grep -E '^\s*-\s+port:\s+"443"' "$TMP/cnp.yaml" >/dev/null; then
  echo "FAIL: egress port 443/TCP missing — Dynadot/S3/GitHub/registry pulls broken" >&2
  exit 1
fi
echo "  PASS (egress TCP/443 HTTPS allowed)"

echo "[baseline-cnp] Case 5b: egress allow-list includes kube-apiserver (TCP/6443) to world — #1908 regression guard"
# catalyst-api fans out to SECONDARY-REGION kube-apiservers on TCP/6443
# (D5 nodes endpoint, D16 dashboard treemap, D20 per-region jobs queries).
# A152 diagnostic on t31 isolated the symptom:
#   kubectl -n catalyst-system exec deploy/catalyst-api -- \
#     nc -zvw 3 49.12.210.78 6443
#   nc: connect to 49.12.210.78 port 6443 (tcp) timed out
# while the SAME endpoint from the bastion connected. The baseline
# CNP world-egress block only allowed 443/587/465/25 — secondary CP
# api-server List() calls timed out silently and fan-out returned
# primary-only. Re-narrowing this block — even "for security
# hardening" — must fail CI here.
if ! grep -E '^\s*-\s+port:\s+"6443"' "$TMP/cnp.yaml" >/dev/null; then
  echo "FAIL: egress port 6443/TCP missing — multi-region fan-out (D5/D16/D20) will silently return primary-only (#1908 regression)" >&2
  exit 1
fi
# Confirm 6443 is on a toEntities:[world] rule (the secondary CPs are
# reachable only via public LB IPs per ClusterMesh model), not on a
# kube-dns or kube-apiserver-entity block.
if ! grep -q '\- world' <<<"$(awk '/egress:/,0' "$TMP/cnp.yaml" | grep -B30 'port: "6443"')"; then
  echo "FAIL: port 6443/TCP exists but not scoped to toEntities:[world] (#1908)" >&2
  exit 1
fi
echo "  PASS (egress TCP/6443 to world allowed — secondary CP fan-out unblocked)"

echo "[baseline-cnp] Case 5b2: every pod reaches the gateway from inside: a node's address on any port, a cloud's load balancer on 443 and 8443"
nodes=$(yq -N 'select(.metadata.name == "baseline-default-deny") | .spec.egress[] | select((.toEntities // []) | contains(["host", "remote-node"])) | (.toPorts // "every port")' "$TMP/cnp.yaml")
if [ "$nodes" != "every port" ]; then
  echo "FAIL: the entities host and remote-node are not admitted on every port: '$nodes'" >&2
  exit 1
fi
balancer=$(yq -N -o=json -I=0 'select(.metadata.name == "baseline-default-deny") | [.spec.egress[] | select((.toEntities // []) | contains(["world"])) | .toPorts[].ports[] | select(.protocol == "TCP" and (.port == "443" or .port == "8443")) | .port]' "$TMP/cnp.yaml")
if [ "$balancer" != '["443","8443"]' ]; then
  echo "FAIL: the entity world is admitted on $balancer of 443 and 8443" >&2
  exit 1
fi
echo "  PASS (the gateway's load balancer addresses are admitted)"

echo "[baseline-cnp] Case 5c: egress allow-list includes 'org-services' namespace — #1917/#1920 regression guard (TBD-A38/A43; #3383 renamed 'sme' → 'org-services')"
# catalyst-ui (catalyst-system) → gateway.org-services.svc:8080 carries every
# tenant-facing Organization action (admin, auth, billing, catalog, console,
# domain, marketplace). #3383 eradicated the legacy 'sme'-named subsystem,
# renaming the namespace + its gateway to 'org-services' (chart
# templates/org-services/, values.yaml security.baselineCnp.allowedPlatformNamespaces).
# Without `org-services` in the egress allow-list, the baseline-default-deny CNP
# drops the traffic and the Console returns 503 `context deadline exceeded`.
# Caught LIVE on t32 fresh-prov walk 2026-05-19 (then under the 'sme' name);
# any re-narrowing must fail here.
if ! grep -q '"org-services"' <<<"$(awk '/egress:/,0' "$TMP/cnp.yaml")"; then
  echo "FAIL: egress allow-list missing 'org-services' namespace — Console → gateway.org-services.svc will 503 (#1920/#3383 regression)" >&2
  exit 1
fi
echo "  PASS (egress to 'org-services' namespace allowed — Console → gateway.org-services.svc unblocked)"

echo "[baseline-cnp] Case 5d: no policy names the removed 'newapi' namespace (AIP-185)"
# The old gateway bp-newapi (kit slot 80) is deleted (AIP-183): no Sovereign
# installs namespace `newapi`, so no policy may name it. Three renders: the
# default values, the template's own fallback list (allowedPlatformNamespaces
# unset), and the qa-fixtures default-deny CCNP, whose exclusion list must not
# carry it either. Each render is first checked to hold the policy it reads,
# so an empty render cannot pass.
helm template smoke-fallback . --set security.baselineCnp.allowedPlatformNamespaces=null --show-only "${CNP_TEMPLATE}" > "$TMP/cnp-fallback.yaml"
if ! grep -q '"org-services"' "$TMP/cnp-fallback.yaml"; then
  echo "FAIL: fallback render lacks 'org-services' — the template's default allow-list did not render" >&2
  exit 1
fi
helm template qa . --set qaFixtures.enabled=true --set qaFixtures.cnpgPrimaryRegion=hw-me-east-215-a-rtz-prod \
  --show-only templates/qa-fixtures/cilium-network-policies.yaml > "$TMP/qa-cnp.yaml"
if ! grep -q '"catalyst-system"' "$TMP/qa-cnp.yaml"; then
  echo "FAIL: qa-fixtures render lacks the default-deny exclusion list" >&2
  exit 1
fi
for f in "$TMP/cnp.yaml" "$TMP/cnp-fallback.yaml" "$TMP/qa-cnp.yaml"; do
  if grep -n 'newapi' "$f" >&2; then
    echo "FAIL: $(basename "$f") still names namespace 'newapi' — bp-newapi is removed" >&2
    exit 1
  fi
done
echo "  PASS (no rendered policy names namespace 'newapi')"

echo "[baseline-cnp] Case 6: egress allow-list includes DNS (53/UDP + 53/TCP) to kube-dns"
# Without DNS, every name lookup in catalyst-system fails. The CNP
# explicitly allows kube-dns endpoints in kube-system on 53/UDP +
# 53/TCP. The presence of BOTH protocols is asserted because TCP/53
# is required for DNS-over-TCP fallback whenever a UDP response would
# exceed 512 bytes (every AAAA/A combo for a multi-region host).
if ! grep -E '^\s*-\s+port:\s+"53"\s*$' "$TMP/cnp.yaml" >/dev/null; then
  echo "FAIL: egress port 53 missing — DNS resolution will fail cluster-wide" >&2
  exit 1
fi
if ! grep -E 'protocol:\s+UDP' "$TMP/cnp.yaml" >/dev/null; then
  echo "FAIL: egress to port 53 has no UDP protocol entry — DNS will fail" >&2
  exit 1
fi
# Both 53/UDP AND 53/TCP must be present. Collapse the rendered DNS
# block and check the protocol set.
dns_block=$(head -60 <<<"$(awk '/k8s-app: kube-dns/,/toPorts/{print}; /toPorts/,/^\s{4}-/{print}' "$TMP/cnp.yaml")")
udp_53=$(grep -c "protocol: UDP" <<<"$dns_block" || true)
tcp_53=$(grep -c "protocol: TCP" <<<"$dns_block" || true)
if [ "${udp_53}" -lt 1 ] || [ "${tcp_53}" -lt 1 ]; then
  echo "FAIL: kube-dns toPorts must include BOTH UDP and TCP on port 53 (got UDP=${udp_53} TCP=${tcp_53})" >&2
  exit 1
fi
echo "  PASS (egress 53/UDP + 53/TCP to kube-dns allowed)"

echo "[baseline-cnp] Case 7: ingress allow-list includes the 'catalyst' namespace — #1847 regression guard"
# bp-self-sovereign-cutover stamps Jobs into the `catalyst` namespace.
# The 10-auto-trigger Pod (platform/self-sovereign-cutover/chart/
# templates/10-auto-trigger-job.yaml) curls
#   http://catalyst-api.catalyst-system.svc.cluster.local:8080/api/v1/internal/cutover/trigger
# at chart install time. Without `catalyst` in the ingress allow-list
# the auto-trigger Pod times out at WAIT_TIMEOUT_SECONDS=1500s,
# handoverFiredAt stays null, the operator is stuck on mothership
# /jobs forever (D0 auto-redirect never fires). Caught LIVE on t24
# fresh-prov verification 2026-05-18.
if ! grep -q '"catalyst"' "$TMP/cnp.yaml"; then
  echo "FAIL: ingress allow-list missing 'catalyst' namespace — cutover auto-trigger will time out, handover broken (#1847 regression)" >&2
  exit 1
fi
echo "  PASS (ingress from 'catalyst' namespace allowed — cutover Pods can reach catalyst-api:8080)"

echo "[baseline-cnp] Case 8: ingress allow-list includes 'flux-system' (HelmRelease readiness probes)"
# Helm Controller, Kustomize Controller, and Source Controller probe
# backend Services in catalyst-system for HelmRelease/Kustomization
# health rollups. Without this, every HelmRelease that targets
# catalyst-system shows Ready=Unknown indefinitely on the mothership
# dashboard.
if ! grep -q '"flux-system"' "$TMP/cnp.yaml"; then
  echo "FAIL: ingress allow-list missing 'flux-system' — HelmRelease health rollups will stall" >&2
  exit 1
fi
echo "  PASS (ingress from 'flux-system' allowed)"

echo "[baseline-cnp] Case 9: ingress allow-list includes 'kube-system' (operator + ccm + CoreDNS)"
# kube-system Pods (cilium-operator, hcloud-ccm, coredns) need cluster
# introspection into catalyst-system. The gateway's proxy is not one of
# them: the entity `ingress` admits it (Case 21).
if ! grep -q '"kube-system"' "$TMP/cnp.yaml"; then
  echo "FAIL: ingress allow-list missing 'kube-system' — Cilium operator + ccm + CoreDNS introspection broken" >&2
  exit 1
fi
echo "  PASS (ingress from 'kube-system' allowed)"

echo "[baseline-cnp] Case 10: ingress allow-list is namespace-scoped (NOT reserved/world/cluster wildcard)"
# The baseline CNP MUST stay namespace-scoped per issue #1746 design:
# only the entity `ingress` (the gateway's proxy alone, not a wildcard),
# the node entities AND `matchExpressions` In-listed namespaces are
# allowed. A future "simplify" refactor that
# replaces the namespace allow-list with `fromEntities: [cluster]` or
# `fromEntities: [world]` would render the default-deny CNP toothless
# and must fail here.
ingress_block=$(awk '/^  ingress:/,/^  egress:/' "$TMP/cnp.yaml")
if grep -qE '^\s*-\s*cluster\s*$' <<<"$ingress_block"; then
  echo "FAIL: ingress fromEntities includes 'cluster' (toothless wildcard) — must use namespace allow-list" >&2
  exit 1
fi
if grep -qE '^\s*-\s*world\s*$' <<<"$ingress_block"; then
  echo "FAIL: ingress fromEntities includes 'world' — the catalyst-system CNP must not allow direct internet ingress" >&2
  exit 1
fi
if grep -qE '^\s*-\s*all\s*$' <<<"$ingress_block"; then
  echo "FAIL: ingress fromEntities includes 'all' — toothless wildcard" >&2
  exit 1
fi
echo "  PASS (ingress is namespace-scoped, no wildcard reserved/world/cluster/all)"

echo "[baseline-cnp] Case 11: catalyst-system api-service contract — auto-trigger Pod hits port 8080"
# Cross-check: the api-service.yaml in this same chart MUST expose port
# 8080 (the port the catalyst ns cutover Pods connect to). If a future
# refactor moves catalyst-api to a non-8080 port, the ingress allow we
# just asserted would still pass but the cutover Pod would still time
# out. This guard catches that drift.
helm template smoke . --show-only templates/api-service.yaml > "$TMP/api-service.yaml" 2>/dev/null || true
if [ -s "$TMP/api-service.yaml" ]; then
  if ! grep -E '^\s*-\s+port:\s+8080' "$TMP/api-service.yaml" >/dev/null; then
    echo "FAIL: catalyst-api Service no longer exposes port 8080 — cutover auto-trigger contract broken" >&2
    exit 1
  fi
  echo "  PASS (catalyst-api Service exposes port 8080)"
else
  # api-service.yaml didn't render — fall back to a textual check
  # against the template source (template content is what matters; the
  # path may be relocated by a future refactor).
  if ! grep -RE 'port:\s+8080' templates/api-service.yaml >/dev/null 2>&1; then
    echo "FAIL: catalyst-api template no longer references port 8080" >&2
    exit 1
  fi
  echo "  PASS (catalyst-api template references port 8080)"
fi

echo "[baseline-cnp] Case 12: CNP toggles off cleanly when baselineCnp.enabled=false"
# Operator escape hatch — the chart MUST not render any baseline CNP
# when the toggle is flipped. Catches future regressions that hardcode
# the policy outside the conditional.
helm template smoke-disabled . --set security.baselineCnp.enabled=false --show-only "${CNP_TEMPLATE}" > "$TMP/cnp-off.yaml" 2>&1 || true
if grep -q "name: baseline-default-deny" "$TMP/cnp-off.yaml"; then
  echo "FAIL: baseline CNP still rendered with security.baselineCnp.enabled=false — toggle broken" >&2
  exit 1
fi
echo "  PASS (CNP toggles off when security.baselineCnp.enabled=false)"

echo "[baseline-cnp] Case 13: allow-list is operator-tunable via values"
# Operators must be able to extend the ingress allow-list (e.g. to add
# a custom tenant ns) without forking the chart. This test asserts
# .Values.security.baselineCnp.allowedIngressNamespaces propagates.
helm template smoke-extra . \
  --set 'security.baselineCnp.allowedIngressNamespaces[0]=catalyst' \
  --set 'security.baselineCnp.allowedIngressNamespaces[1]=flux-system' \
  --set 'security.baselineCnp.allowedIngressNamespaces[2]=kube-system' \
  --set 'security.baselineCnp.allowedIngressNamespaces[3]=tenant-acme' \
  --show-only "${CNP_TEMPLATE}" > "$TMP/cnp-extra.yaml"
if ! grep -q '"tenant-acme"' "$TMP/cnp-extra.yaml"; then
  echo "FAIL: custom ingress namespace 'tenant-acme' did not propagate via --set — operator-tunability broken" >&2
  exit 1
fi
echo "  PASS (allowedIngressNamespaces is operator-tunable)"

# ── Case 14 (#4444 / UAT row R22): cnpg-system must be in BOTH directions ──
#
# The CNPG operator reverse-probes the Pods it manages. Several CNPG Clusters
# are host-rendered into catalyst-system (org-pg, shared-pg family), so that
# probe is INGRESS cnpg-system -> catalyst-system. Listing the namespace for
# egress only is one-directional and fails SILENTLY: Clusters still admit and
# run, the console looks healthy, and the breakage surfaces only as
# "Cannot extract Pod status ... i/o timeout" in the operator log — 90 lines in
# 600 on hw292.
#
# This asserts the pair, not just the presence, because the egress half was
# already correct and it is the ASYMMETRY that is the defect.
echo "[baseline-cnp] Case 14: cnpg-system allowed in BOTH ingress and egress"
# #5813 (UAT row R22). cnpg-system was listed for EGRESS
# (allowedPlatformNamespaces) and omitted from INGRESS
# (allowedIngressNamespaces). The CNPG operator does not only receive
# connections — it REVERSE-PROBES the Pods it manages, and several Clusters
# are host-rendered into catalyst-system (org-pg, the shared-pg family), so
# that probe is INGRESS cnpg-system -> catalyst-system and was denied.
#
# Silent: the Clusters still ADMIT and RUN. The only symptom is
# "Cannot extract Pod status ... i/o timeout" in the operator log (90 lines
# in 600 on hw292). A console-only walk cannot see this class of defect.
#
# ASSERTS THE PAIR, not the presence: the egress half was already correct, so
# a presence-only check would have passed before the fix. The ASYMMETRY is
# the defect.
#
# #5829 — this case originally ran its OWN `helm template` over the WHOLE
# chart with stderr sent to /dev/null. That passed locally and FAILED in the
# publish job, blocking bp-catalyst-platform from reaching GHCR: CI runs
# after `helm dependency build`, so a full-chart render behaves differently
# there, and the discarded stderr made it undiagnosable — an empty render
# fails both greps and reports the ingress message, which describes a defect
# that is not present. It now reads $TMP/cnp.yaml, the targeted --show-only
# render Case 1 already produced and every other case consumes. One render,
# one derivation, no swallowed errors.
_ing14="$(awk '/^  ingress:/,/^  egress:/' "$TMP/cnp.yaml")"
_egr14="$(awk '/^  egress:/,0' "$TMP/cnp.yaml")"

# Vacuity control: both slices must be non-empty, or the two greps below
# would "pass" or "fail" on nothing at all.
if [ -z "$_ing14" ] || [ -z "$_egr14" ]; then
  echo "FAIL: could not slice ingress/egress out of the rendered CNP — the awk ranges are broken, not the policy" >&2
  exit 1
fi

if ! grep -q '"cnpg-system"' <<<"$_ing14"; then
  echo "FAIL: cnpg-system missing from the INGRESS allow-list — the CNPG operator's reverse status probe into catalyst-system is denied. Clusters still admit and run; the only symptom is 'Cannot extract Pod status ... i/o timeout' in the operator log (#5813, UAT row R22)." >&2
  exit 1
fi
if ! grep -q '"cnpg-system"' <<<"$_egr14"; then
  echo "FAIL: cnpg-system missing from the EGRESS allow-list — this half was already correct before #5813; losing it breaks catalyst-system -> cnpg-system calls." >&2
  exit 1
fi
echo "  PASS (cnpg-system present in both ingress and egress)"

# ─────────────────────────────────────────────────────────────────────────
# Cases 15-18 (#6106) — the catalyst-pin OIDC backchannel ingress carve-out.
#
# #6087/#6089 repointed the sovereign realm's catalyst-pin IdP so tokenUrl /
# userInfoUrl / jwksUrl dial catalyst-api.catalyst-system.svc:8080 in-cluster
# instead of hairpinning through the Sovereign's public EIP. Before that split
# Keycloak arrived as the reserved `ingress` (cilium-gateway) identity rule 1
# admits; after it, the leg had NO allow anywhere and every brokered login
# died in keycloak-0's log with
#   ConnectTimeoutException: Connect to
#   catalyst-api.catalyst-system.svc.cluster.local:8080 [10.96.1.11] timed out
# (hw293, UAT rows 30/31/33/34/35/37/39/219).
#
# The allow ships as its OWN policy — baseline-allow-keycloak-oidc-backchannel,
# templates/network-policies/keycloak-backchannel-ingress.yaml — rather than as
# another entry in allowedIngressNamespaces, because that list's rule carries no
# toPorts and would admit keycloak to every Pod in catalyst-system on every
# port. Case 17 is the CONTROL that keeps it that way.
# ─────────────────────────────────────────────────────────────────────────
BACKCHANNEL_TEMPLATE="templates/network-policies/keycloak-backchannel-ingress.yaml"

echo "[baseline-cnp] Case 15: catalyst-pin OIDC backchannel ingress CNP renders with the right VALUES (#6106)"
helm template smoke . --show-only "${BACKCHANNEL_TEMPLATE}" > "$TMP/backchannel.yaml" 2>"$TMP/backchannel.err" || {
  echo "FAIL: ${BACKCHANNEL_TEMPLATE} did not render — keycloak cannot reach catalyst-api's OIDC backchannel and EVERY brokered SSO login ConnectTimeouts (#6106)." >&2
  cat "$TMP/backchannel.err" >&2
  exit 1
}
# Vacuity control: the render must be non-empty before any grep below can mean
# anything. An empty file makes every `grep -q` fail, which would report the
# right verdict for the wrong reason; an inverted check would "pass" on nothing.
if [ ! -s "$TMP/backchannel.yaml" ]; then
  echo "FAIL: ${BACKCHANNEL_TEMPLATE} rendered EMPTY — the assertions below would be vacuous." >&2
  exit 1
fi
if ! grep -q '^  name: baseline-allow-keycloak-oidc-backchannel$' "$TMP/backchannel.yaml"; then
  echo "FAIL: baseline-allow-keycloak-oidc-backchannel CNP missing (#6106)." >&2
  exit 1
fi
if ! grep -q '^kind: CiliumNetworkPolicy$' "$TMP/backchannel.yaml"; then
  echo "FAIL: the backchannel allow is not a CiliumNetworkPolicy — a vanilla NetworkPolicy cannot express the ClusterMesh cluster key (#6106)." >&2
  exit 1
fi
# Assert on the VALUE of the destination selector, not merely that the key
# exists: `endpointSelector: {}` would also carry an endpointSelector key and
# would silently widen the grant to the whole namespace.
if ! grep -q '^      app.kubernetes.io/name: catalyst-api$' <<<"$(awk '/^  endpointSelector:/,/^  ingress:/' "$TMP/backchannel.yaml")"; then
  echo "FAIL: the backchannel CNP is not scoped to the catalyst-api Pods (endpointSelector app.kubernetes.io/name=catalyst-api). A namespace-wide selector would admit keycloak to org-pg / guacamole-pg / shared-pg too (#6106)." >&2
  exit 1
fi
# Comment-only lines are dropped first: this template documents the CIDR trap
# it avoids, and the form check in Case 16 would otherwise fail on its own
# rationale. Every assertion below runs against real YAML only.
_ing6106="$(awk '/^  ingress:/,0' "$TMP/backchannel.yaml" | grep -v '^[[:space:]]*#' || true)"
if [ -z "$_ing6106" ]; then
  echo "FAIL: could not slice the ingress block out of the backchannel CNP — the awk range is broken, not the policy." >&2
  exit 1
fi
if ! grep -q 'k8s:io.kubernetes.pod.namespace: "keycloak"' <<<"$_ing6106"; then
  echo "FAIL: the backchannel CNP does not admit the 'keycloak' namespace — the broker's token exchange stays denied (#6106)." >&2
  exit 1
fi
if ! grep -q 'port: "8080"' <<<"$_ing6106"; then
  echo "FAIL: the backchannel CNP does not name TCP/8080 — catalyst-api's only Service port, the port keycloak-0 timed out on (#6106)." >&2
  exit 1
fi
if ! grep -q 'protocol: TCP' <<<"$_ing6106"; then
  echo "FAIL: the backchannel CNP's port rule has no TCP protocol (#6106)." >&2
  exit 1
fi
echo "  PASS (baseline-allow-keycloak-oidc-backchannel admits ns keycloak -> catalyst-api Pods on TCP/8080)"

echo "[baseline-cnp] Case 16: the backchannel allow uses ClusterMesh-safe ENDPOINT selectors, never CIDR (#6106)"
# An ipBlock / fromCIDR can NEVER match a ClusterMesh remote pod identity — it
# renders clean and silently denies. On a 2-region Sovereign bp-keycloak runs in
# BOTH regions while bp-catalyst-platform is SECONDARY_HR_SUSPEND'd, so the
# region-B backchannel arrives here over the mesh. Naming
# io.cilium.k8s.policy.cluster suppresses Cilium's implicit cluster=<local>
# AND-injection; dropping it re-breaks region B while region A keeps passing.
if ! grep -q 'fromEndpoints:' <<<"$_ing6106"; then
  echo "FAIL: the backchannel allow does not use fromEndpoints (#6106)." >&2
  exit 1
fi
if ! grep -q 'key: io.cilium.k8s.policy.cluster' <<<"$_ing6106"; then
  echo "FAIL: the backchannel allow does not name io.cilium.k8s.policy.cluster — Cilium AND-injects cluster=<local> and the region-B Keycloak Pod is silently denied (#6106)." >&2
  exit 1
fi
if ! grep -q 'operator: Exists' <<<"$(grep -A1 'key: io.cilium.k8s.policy.cluster' <<<"$_ing6106")"; then
  echo "FAIL: io.cilium.k8s.policy.cluster is named but not with operator Exists — the AND-injection suppression is what makes the peer-region source match (#6106)." >&2
  exit 1
fi
for _bad in 'ipBlock' 'fromCIDR' 'fromCIDRSet'; do
  if grep -q "${_bad}" <<<"$_ing6106"; then
    echo "FAIL: the backchannel allow uses ${_bad} — a CIDR match NEVER resolves a ClusterMesh remote pod identity (#6106)." >&2
    exit 1
  fi
done
for _wild in 'world' 'cluster' 'all'; do
  if grep -qE "^\s*-\s*${_wild}\s*$" <<<"$_ing6106"; then
    echo "FAIL: the backchannel allow includes the '${_wild}' entity — that is a wildcard, not a carve-out (#6106)." >&2
    exit 1
  fi
done
echo "  PASS (fromEndpoints + io.cilium.k8s.policy.cluster Exists; no CIDR, no wildcard entity)"

echo "[baseline-cnp] Case 17: CONTROL — baseline-default-deny is UNCHANGED, keycloak never enters the blanket ingress list (#6106)"
# The one-line "fix" for #6106 was to append `keycloak` to
# security.baselineCnp.allowedIngressNamespaces. That rule carries NO toPorts,
# so it would admit the keycloak namespace to every Pod in catalyst-system on
# every port — org-pg, guacamole-pg and the shared-pg family included.
#
# This case is the control that proves the shipped diff is a NEW CONSTRAINT and
# not a LOOSENED one: the sibling policy that shares the suspect property (a
# catalyst-system CNP granting ingress) must still carry exactly its six
# pre-#6106 namespaces and must NOT have gained keycloak. If a later change
# widens the blanket list instead, Case 15 would still pass and this one fails.
if grep -q '"keycloak"' <<<"$_ing14"; then
  echo "FAIL: 'keycloak' appears in baseline-default-deny's blanket ingress allow-list. That admits the namespace to EVERY catalyst-system Pod on EVERY port; the backchannel needs one workload on one port and has its own policy (#6106)." >&2
  exit 1
fi
for _ns in catalyst flux-system kube-system oidc-gate guacamole cnpg-system; do
  if ! grep -q "\"${_ns}\"" <<<"$_ing14"; then
    echo "FAIL: baseline-default-deny lost '${_ns}' from its ingress allow-list — the #6106 diff must not have touched this policy at all." >&2
    exit 1
  fi
done
echo "  PASS (baseline-default-deny still admits exactly its 6 namespaces; keycloak is NOT among them)"

echo "[baseline-cnp] Case 18: VACUITY — the backchannel CNP genuinely disappears when toggled off (#6106)"
# Proof that Case 15 can fail. If the assertions there passed against a subject
# that cannot produce the absent state, they would be decorative. Each toggle
# below must actually remove the policy.
helm template smoke-bc-off . \
  --set security.baselineCnp.keycloakBackchannel.enabled=false \
  --show-only "${BACKCHANNEL_TEMPLATE}" > "$TMP/backchannel-off.yaml" 2>&1 || true
if grep -q 'name: baseline-allow-keycloak-oidc-backchannel' "$TMP/backchannel-off.yaml"; then
  echo "FAIL: the backchannel CNP still renders with keycloakBackchannel.enabled=false — the toggle is dead and Case 15 proves nothing." >&2
  exit 1
fi
helm template smoke-baseline-off . \
  --set security.baselineCnp.enabled=false \
  --show-only "${BACKCHANNEL_TEMPLATE}" > "$TMP/backchannel-baseline-off.yaml" 2>&1 || true
if grep -q 'name: baseline-allow-keycloak-oidc-backchannel' "$TMP/backchannel-baseline-off.yaml"; then
  echo "FAIL: the backchannel CNP still renders with security.baselineCnp.enabled=false — it must follow the baseline master gate." >&2
  exit 1
fi
# And the derived values must actually be derived: move the port and the policy
# must move with it. A hardcoded 8080 would pass Case 15 and fail here.
helm template smoke-bc-port . \
  --set security.baselineCnp.keycloakBackchannel.port=18080 \
  --set security.baselineCnp.keycloakBackchannel.namespace=keycloak-alt \
  --show-only "${BACKCHANNEL_TEMPLATE}" > "$TMP/backchannel-port.yaml"
if ! grep -q 'port: "18080"' "$TMP/backchannel-port.yaml"; then
  echo "FAIL: keycloakBackchannel.port did not propagate — the port is hardcoded in the template, so Case 15's 8080 assertion is a tautology." >&2
  exit 1
fi
if ! grep -q 'k8s:io.kubernetes.pod.namespace: "keycloak-alt"' "$TMP/backchannel-port.yaml"; then
  echo "FAIL: keycloakBackchannel.namespace did not propagate — the source namespace is hardcoded in the template." >&2
  exit 1
fi
echo "  PASS (policy disappears on both toggles; port + namespace are genuinely values-derived)"

# Cases 19-20 (#6867) — the chargeback billing-enforcement ingress carve-out.
#
# The chargeback Sovereign placement (slot 13f, namespace chargeback) suspends
# and resumes Organizations by POSTing catalyst-api's ServiceAccount-
# authenticated /api/v1/internal/organizations/{slug}/suspend | /resume
# in-cluster. Same shape and same reasoning as the keycloak backchannel
# (Cases 15-18): its own port-scoped policy, never an entry in the blanket
# list. Case 20 is the vacuity + derivation control.
# ─────────────────────────────────────────────────────────────────────────
ENFORCEMENT_TEMPLATE="templates/network-policies/chargeback-enforcement-ingress.yaml"

echo "[baseline-cnp] Case 19: chargeback billing-enforcement ingress CNP renders with the right VALUES (#6867)"
helm template smoke . --show-only "${ENFORCEMENT_TEMPLATE}" > "$TMP/enforcement.yaml" 2>"$TMP/enforcement.err" || {
  echo "FAIL: ${ENFORCEMENT_TEMPLATE} did not render — chargeback cannot reach catalyst-api and every suspension stays 'not executed at the platform' (#6867)." >&2
  cat "$TMP/enforcement.err" >&2
  exit 1
}
if [ ! -s "$TMP/enforcement.yaml" ]; then
  echo "FAIL: ${ENFORCEMENT_TEMPLATE} rendered EMPTY — the assertions below would be vacuous." >&2
  exit 1
fi
if ! grep -q '^  name: baseline-allow-chargeback-enforcement$' "$TMP/enforcement.yaml"; then
  echo "FAIL: baseline-allow-chargeback-enforcement CNP missing (#6867)." >&2
  exit 1
fi
if ! grep -q '^kind: CiliumNetworkPolicy$' "$TMP/enforcement.yaml"; then
  echo "FAIL: the enforcement allow is not a CiliumNetworkPolicy (#6867)." >&2
  exit 1
fi
if ! grep -q '^      app.kubernetes.io/name: catalyst-api$' <<<"$(awk '/^  endpointSelector:/,/^  ingress:/' "$TMP/enforcement.yaml")"; then
  echo "FAIL: the enforcement CNP is not scoped to the catalyst-api Pods — a namespace-wide selector would admit chargeback to org-pg / guacamole-pg / shared-pg too (#6867)." >&2
  exit 1
fi
_ing6867="$(awk '/^  ingress:/,0' "$TMP/enforcement.yaml" | grep -v '^[[:space:]]*#' || true)"
if [ -z "$_ing6867" ]; then
  echo "FAIL: could not slice the ingress block out of the enforcement CNP — the awk range is broken, not the policy." >&2
  exit 1
fi
if ! grep -q 'k8s:io.kubernetes.pod.namespace: "chargeback"' <<<"$_ing6867"; then
  echo "FAIL: the enforcement CNP does not admit the 'chargeback' namespace (#6867)." >&2
  exit 1
fi
if ! grep -q 'port: "8080"' <<<"$_ing6867"; then
  echo "FAIL: the enforcement CNP does not name TCP/8080 — catalyst-api's only Service port (#6867)." >&2
  exit 1
fi
if ! grep -q 'protocol: TCP' <<<"$_ing6867"; then
  echo "FAIL: the enforcement CNP's port rule has no TCP protocol (#6867)." >&2
  exit 1
fi
if ! grep -q 'fromEndpoints:' <<<"$_ing6867"; then
  echo "FAIL: the enforcement allow does not use fromEndpoints (#6867)." >&2
  exit 1
fi
if ! grep -q 'operator: Exists' <<<"$(grep -A1 'key: io.cilium.k8s.policy.cluster' <<<"$_ing6867")"; then
  echo "FAIL: the enforcement allow does not name io.cilium.k8s.policy.cluster with operator Exists (#6867)." >&2
  exit 1
fi
for _bad in 'ipBlock' 'fromCIDR' 'fromCIDRSet'; do
  if grep -q "${_bad}" <<<"$_ing6867"; then
    echo "FAIL: the enforcement allow uses ${_bad} — a CIDR match NEVER resolves a ClusterMesh remote pod identity (#6867)." >&2
    exit 1
  fi
done
for _wild in 'world' 'cluster' 'all'; do
  if grep -qE "^\s*-\s*${_wild}\s*$" <<<"$_ing6867"; then
    echo "FAIL: the enforcement allow includes the '${_wild}' entity — that is a wildcard, not a carve-out (#6867)." >&2
    exit 1
  fi
done
# CONTROL: the blanket list did not gain chargeback (Case 17's reasoning).
if grep -q '"chargeback"' <<<"$_ing14"; then
  echo "FAIL: 'chargeback' appears in baseline-default-deny's blanket ingress allow-list — that admits the namespace to EVERY catalyst-system Pod on EVERY port; enforcement has its own port-scoped policy (#6867)." >&2
  exit 1
fi
echo "  PASS (baseline-allow-chargeback-enforcement admits ns chargeback -> catalyst-api Pods on TCP/8080; blanket list unchanged)"

echo "[baseline-cnp] Case 20: VACUITY — the enforcement CNP disappears when toggled off and follows its values (#6867)"
helm template smoke-cb-off . \
  --set security.baselineCnp.chargebackEnforcement.enabled=false \
  --show-only "${ENFORCEMENT_TEMPLATE}" > "$TMP/enforcement-off.yaml" 2>&1 || true
if grep -q 'name: baseline-allow-chargeback-enforcement' "$TMP/enforcement-off.yaml"; then
  echo "FAIL: the enforcement CNP still renders with chargebackEnforcement.enabled=false — the toggle is dead and Case 19 proves nothing." >&2
  exit 1
fi
helm template smoke-cb-baseline-off . \
  --set security.baselineCnp.enabled=false \
  --show-only "${ENFORCEMENT_TEMPLATE}" > "$TMP/enforcement-baseline-off.yaml" 2>&1 || true
if grep -q 'name: baseline-allow-chargeback-enforcement' "$TMP/enforcement-baseline-off.yaml"; then
  echo "FAIL: the enforcement CNP still renders with security.baselineCnp.enabled=false — it must follow the baseline master gate." >&2
  exit 1
fi
helm template smoke-cb-port . \
  --set security.baselineCnp.chargebackEnforcement.port=18080 \
  --set security.baselineCnp.chargebackEnforcement.namespace=chargeback-alt \
  --show-only "${ENFORCEMENT_TEMPLATE}" > "$TMP/enforcement-port.yaml"
if ! grep -q 'port: "18080"' "$TMP/enforcement-port.yaml"; then
  echo "FAIL: chargebackEnforcement.port did not propagate — the port is hardcoded in the template." >&2
  exit 1
fi
if ! grep -q 'k8s:io.kubernetes.pod.namespace: "chargeback-alt"' "$TMP/enforcement-port.yaml"; then
  echo "FAIL: chargebackEnforcement.namespace did not propagate — the source namespace is hardcoded in the template." >&2
  exit 1
fi
echo "  PASS (policy disappears on both toggles; port + namespace are genuinely values-derived)"

echo "[baseline-cnp] Case 21: baseline-default-deny admits the gateway by its entity"
# The gateway's proxy reaches a backend with Cilium's reserved identity
# `ingress`. Without this rule every public host whose backend is in
# catalyst-system answers 503 (connection timeout). The label spelling
# `reserved.ingress: ""` renders and applies, and matches no identity since
# Cilium 1.20: a fresh install stood dead behind it with every case above
# green.
_ing21=$(awk '
  /^  name:/ {on = ($2 == "baseline-default-deny"); ing = 0}
  on && /^  ingress:/ {ing = 1; next}
  on && /^  egress:/ {ing = 0}
  ing {print}' "$TMP/cnp.yaml")
if [ -z "$_ing21" ]; then
  echo "FAIL: no ingress section of baseline-default-deny was read — Case 21 would prove nothing." >&2
  exit 1
fi
if ! grep -qE '^\s*-\s*ingress\s*$' <<<"$_ing21"; then
  echo "FAIL: baseline-default-deny does not admit the entity 'ingress' — the gateway's requests are dropped and the console and the API answer 503." >&2
  exit 1
fi
echo "  PASS (fromEntities: ingress)"

echo "[baseline-cnp] Case 22: the gateway's own policy selects its endpoint and adds no default deny"
# The gateway's endpoint has the label reserved:ingress and no namespace, and
# the agent adds a namespaced policy's namespace to its endpointSelector: only
# a cluster-wide policy selects it, in the colon form.
GATEWAY_TEMPLATE="templates/network-policies/baseline-cilium-gateway.yaml"
helm template smoke . --show-only "${GATEWAY_TEMPLATE}" > "$TMP/gateway.yaml"
for _want in '^kind: CiliumClusterwideNetworkPolicy$' '^      - key: reserved:ingress$' '^        operator: Exists$' \
  '^  enableDefaultDeny:$' '^    ingress: false$' '^    egress: false$'; do
  if ! grep -qE "${_want}" "$TMP/gateway.yaml"; then
    echo "FAIL: ${GATEWAY_TEMPLATE} renders no line ${_want} — the policy selects nothing, or closes the gateway to senders it does not name." >&2
    exit 1
  fi
done
if grep -qE '^  namespace:' "$TMP/gateway.yaml"; then
  echo "FAIL: ${GATEWAY_TEMPLATE} names a namespace — a namespaced policy cannot select the gateway's endpoint." >&2
  exit 1
fi
echo "  PASS (cluster-wide, reserved:ingress Exists, no default deny)"

echo "[baseline-cnp] Case 23: the gateway allow of the QA fixtures selects the same endpoint"
_qa23=$(awk '/^  name:/ {on = ($2 == "allow-gateway-world-ingress")} /^---/ {on = 0} on {print}' "$TMP/qa-cnp.yaml")
if [ -z "$_qa23" ]; then
  echo "FAIL: allow-gateway-world-ingress is not in the render of the QA fixtures — Case 23 would prove nothing." >&2
  exit 1
fi
if ! grep -qE '^\s*- key: reserved:ingress$' <<<"$_qa23"; then
  echo "FAIL: allow-gateway-world-ingress does not select reserved:ingress — the fixtures' default deny then closes the gateway (403 on every public host)." >&2
  exit 1
fi
echo "  PASS (reserved:ingress Exists)"

echo "[baseline-cnp] Case 24: no policy of these templates names a reserved identity by a dotted label"
for _f in "$TMP/cnp.yaml" "$TMP/gateway.yaml" "$TMP/qa-cnp.yaml"; do
  if grep -nE '^[^#]*\breserved\.(ingress|host|world|remote-node|kube-apiserver|health|init|unmanaged)\b' "$_f" >&2; then
    echo "FAIL: a dotted reserved label in ${_f##*/} — it matches nothing since Cilium 1.20." >&2
    exit 1
  fi
done
echo "  PASS (entities and the colon form only)"

echo "[baseline-cnp] Case 25: egress reaches the state port of Axon in every region, and nothing else of it"
# catalyst-api reads GET /stats of Axon (axon.axon.svc:3001) to say whether the
# stored model credential works. Without the rule the call is dropped and
# /api/v1/sovereign/simulation-credential answers 503 axon-unavailable.
_ax25=$(awk '
  /^  egress:/ {eg = 1; next}
  eg && /^    - / {if (rule ~ /pod.namespace: axon\n/) print rule; rule = ""}
  eg && !/^ *#/ {rule = rule $0 "\n"}
  END {if (rule ~ /pod.namespace: axon\n/) print rule}' "$TMP/cnp.yaml")
if [ "$(grep -c 'k8s:io.kubernetes.pod.namespace: axon$' <<<"$_ax25")" != "1" ]; then
  echo "FAIL: baseline-default-deny has no egress rule, or more than one, to namespace axon." >&2
  exit 1
fi
for _want in 'k8s:app.kubernetes.io/name: axon$' 'key: io.cilium.k8s.policy.cluster$' 'operator: Exists$' 'port: "3001"$'; do
  if ! grep -qE "${_want}" <<<"$_ax25"; then
    echo "FAIL: the egress rule to Axon has no line ${_want}" >&2
    exit 1
  fi
done
if [ "$(grep -c 'port: ' <<<"$_ax25")" != "1" ]; then
  echo "FAIL: the egress rule to Axon opens more than its state port 3001." >&2
  exit 1
fi
echo "  PASS (egress TCP/3001 to the Axon Pods of every cluster)"

echo "[baseline-cnp] Case 26: the setup Job of the mail server reaches catalyst-api on 8080, no other Pod of the namespace, and nothing else of namespace platform does (SVC-623)"
# The Job asks catalyst-api whether the DNS records of the mail domain are
# published. Without the rule the call is dropped and the Job never turns green.
_ms26=$(yq -N -o=json -I=0 'select(.metadata.name == "baseline-default-deny") | [(.spec, .specs[]) | select((.ingress // [] | tojson) | contains("\"platform\""))] | map({"to": .endpointSelector, "in": .ingress})' "$TMP/cnp.yaml")
_want26='[{"to":{"matchLabels":{"app.kubernetes.io/name":"catalyst-api"}},"in":[{"fromEndpoints":[{"matchLabels":{"k8s:io.kubernetes.pod.namespace":"platform","k8s:catalyst.openova.io/job":"stalwart-sovereign-setup"}}],"toPorts":[{"ports":[{"port":"8080","protocol":"TCP"}]}]}]}]'
if [ "$_ms26" != "$_want26" ]; then
  printf 'FAIL: the ingress of namespace platform is not the setup Job to catalyst-api on TCP/8080 alone. Rendered:\n%s\n' "$_ms26" >&2
  exit 1
fi
echo "  PASS (the pods of the setup Job, TCP/8080)"

echo "[baseline-cnp] All gates green."
