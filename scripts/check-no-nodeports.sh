#!/usr/bin/env bash
# check-no-nodeports.sh — CI guard that NodePorts stay ERADICATED, forever.
#
# Founder 2026-07-03 (verbatim): "YOU CAN NEVER EVER USE NODEPORT EVEN FOR
# TESTING PURPOSE!!! ... FUCK THE NODEPORTS!!!" (#4765). NodePorts are
# ABSOLUTELY FORBIDDEN: no `Service type=NodePort`, no `nodePort:` field,
# no `serviceType: NodePort`, no `type = "NodePort"` in IaC, no ELB/LB pool
# member pointing at a node:nodePort. The gateway is served DIRECT (cilium
# LB-IPAM VIP / shared-EIP, OR gateway-api hostNetwork host ports
# node:443/:80), and clustermesh rides the sovereign-vip VIP on :2379 —
# never a NodePort.
#
# This guard fails ANY future PR that reintroduces a NodePort. It runs two
# phases:
#   Phase 1 (authoritative, always enforced) — a static scan of the repo
#     sources (platform/ products/ clusters/ infra/ core/) for the forbidden
#     NodePort field/literal patterns, ignoring comments and lines that
#     merely DOCUMENT the ban.
#   Phase 2 (best-effort) — `helm template` every chart under platform/*/chart
#     and products/*/charts/* with default values and grep the RENDERED
#     output for `type: NodePort` / `nodePort:` (catches values-driven
#     NodePorts that only appear post-render). A chart that cannot be
#     rendered offline (unvendored subchart deps, required values) is
#     WARN-skipped — Phase 1 already covers its template sources.
#     A chart that renders nothing at its defaults on purpose carries
#     ci/nodeport-render-values.yaml: it is rendered a second time with those
#     values and with its CRDs, and that render is scanned too.
#   Phases 1c and 2b — the Services no source and no render shows. With the
#     Gateway listeners on host ports, Cilium's operator (since 1.20) creates
#     the Service of each Gateway at run time with type NodePort, and no
#     setting of Cilium takes the ports away. A render that switches that mode
#     on must therefore carry the admission policy that rewrites the write, its
#     binding, and the Node IPAM that gives the rewritten Service its address
#     (2b), and the kit must switch the three parts together (1c).
#     scripts/check-live-nodeports.sh looks at the Services themselves.
#
# Usage:  scripts/check-no-nodeports.sh
# Exit:   0 = clean, 1 = a NodePort reappeared, 2 = usage/setup error.

set -euo pipefail

HELM_DEP="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/helm-dep.sh"
ROOT="${ROOT:-.}"
cd "${ROOT}"

EXIT=0
fail() {
  echo "FAIL: $1" >&2
  EXIT=1
}

# ─── Phase 1 — static source scan ────────────────────────────────────────
#
# Forbidden real-field / real-literal patterns (NOT comments, NOT template
# guards like `{{- if eq $svcType "NodePort" }}`, NOT the k8s Services-list
# viewer label, NOT `allocateLoadBalancerNodePorts:`):
#   type: NodePort            (k8s Service YAML)
#   serviceType: NodePort     (chart values / bootstrap-kit overlays)
#   nodePort: <nonzero>       (explicit NodePort field; `nodePort: 0` is the
#                             k8s "unspecified" sentinel — inert, ignored)
#   type = "NodePort"         (Terraform / HCL)
PATTERN='(^|[[:space:]])type:[[:space:]]*NodePort|(^|[[:space:]])serviceType:[[:space:]]*NodePort|(^|[[:space:]])nodePort:[[:space:]]*[1-9][0-9]*|type[[:space:]]*=[[:space:]]*"NodePort"'

SCAN_ROOTS=(platform products clusters infra core)

# A candidate line is a VIOLATION unless it is a comment or documents the
# ban. Strip leading whitespace, drop lines whose first char is a comment
# marker (# // *), and drop lines that carry an explicit ban marker.
BAN_MARKERS='FORBIDDEN|forbidden|§854|#4765|NEVER|never use|must not|not a nodeport'

echo "== Phase 0: guard self-test (vacuity) =="
# #5517: this guard is an ABSENCE assertion, and absence assertions fail OPEN.
# Two ways this script could have passed while checking nothing:
#   1. SCAN_ROOTS drift (a dir renamed/moved) -> grep matches no files -> RAW
#      empty -> "no violations". Indistinguishable from a clean repo.
#   2. PATTERN rot (an edit that breaks the regex) -> matches nothing, forever
#      green.
# The #5473 lesson generalised: a negative assertion needs a POSITIVE control.
# Phase 0 proves the pattern still bites and the scan still reaches real files
# BEFORE any verdict is trusted. Exit 2 (not 1) so a broken guard is never
# mistaken for a NodePort violation.

# 0a. PATTERN must still match every banned form. If an edit breaks the regex
#     this fails loudly instead of going quietly green.
for probe in \
  '  type: NodePort' \
  '  serviceType: NodePort' \
  '  nodePort: 30853' \
  '  type = "NodePort"'
do
  if ! printf '%s\n' "${probe}" | grep -qE "${PATTERN}"; then
    echo "GUARD BROKEN (#5517): PATTERN no longer matches a banned form: ${probe}" >&2
    echo "  The scan below would report 'clean' while NodePorts pass through." >&2
    exit 2
  fi
done

# 0b. PATTERN must NOT match the k8s inert sentinel or the LB viewer label,
#     or the guard would cry wolf on every LoadBalancer Service.
for negprobe in '  nodePort: 0' '  allocateLoadBalancerNodePorts: true'; do
  if printf '%s\n' "${negprobe}" | grep -qE "${PATTERN}"; then
    echo "GUARD OVER-BROAD (#5517): PATTERN matches an allowed form: ${negprobe}" >&2
    exit 2
  fi
done

# 0c. The scan must actually reach files. A floor, not an exact count, so
#     ordinary repo growth never trips it but a vanished tree does.
# `|| true` is load-bearing: under `set -e` a grep that matches nothing exits
# non-zero and would abort the script HERE, before the check below ever runs --
# making this very vacuity guard unreachable in exactly the scenario it exists
# to catch. Observed while proving the guard: a SCAN_ROOTS drift exited 1 from
# the assignment instead of 2 from the check.
SCANNED="$( { grep -rlIE '.' \
  --include='*.yaml' --include='*.yml' \
  --include='*.tf' --include='*.tftpl' \
  --include='*.go' --include='*.ts' \
  "${SCAN_ROOTS[@]}" 2>/dev/null || true; } | wc -l | tr -d ' ')"
if [ "${SCANNED:-0}" -lt 200 ]; then
  echo "GUARD VACUOUS (#5517): static scan reached only ${SCANNED} files across" >&2
  echo "  SCAN_ROOTS=(${SCAN_ROOTS[*]}) — expected >=200." >&2
  echo "  A root was renamed/moved, so a 'clean' result would prove nothing." >&2
  exit 2
fi
echo "  self-test OK: pattern matches 4/4 banned forms, rejects 2/2 allowed forms, ${SCANNED} files in scope"

echo "== Phase 1: static NodePort source scan =="
RAW="$(grep -rnIE "${PATTERN}" \
  --include='*.yaml' --include='*.yml' \
  --include='*.tf' --include='*.tftpl' \
  --include='*.go' --include='*.ts' \
  "${SCAN_ROOTS[@]}" 2>/dev/null || true)"

VIOLATIONS=""
if [ -n "${RAW}" ]; then
  while IFS= read -r line; do
    [ -z "${line}" ] && continue
    # Skip the Kyverno forbid-NodePort TEST FIXTURES: they INTENTIONALLY contain
    # `type: NodePort` / `nodePort: <n>` as the "bad" inputs that prove the §854
    # audit ClusterPolicy actually CATCHES a NodePort (#5088/#5089). They are
    # kyverno-cli test resources, never deployed Services — excluding them is
    # correct, not a §854 weakening.
    case "${line%%:*}" in
      platform/kyverno-policies/chart/tests/*) continue ;;
    esac
    # line == path:lineno:content — strip the path:lineno: prefix for the
    # comment/marker tests.
    content="${line#*:}"; content="${content#*:}"
    trimmed="${content#"${content%%[![:space:]]*}"}"
    first="${trimmed:0:1}"
    # Skip pure comment lines (# yaml/tf, // go/ts, * block-comment body).
    case "${first}" in
      '#' | '*') continue ;;
    esac
    case "${trimmed}" in
      '//'*) continue ;;
    esac
    # Skip lines that DOCUMENT the ban (they name the forbidden thing on
    # purpose, e.g. an error_message or a fail-render guard string).
    if printf '%s' "${content}" | grep -qE "${BAN_MARKERS}"; then
      continue
    fi
    VIOLATIONS="${VIOLATIONS}${line}"$'\n'
  done <<< "${RAW}"
fi

if [ -n "${VIOLATIONS}" ]; then
  fail "a NodePort field/literal reappeared in repo sources (#4765):"
  printf '%s' "${VIOLATIONS}" >&2
else
  echo "OK — no NodePort field/literal in ${SCAN_ROOTS[*]} sources."
fi

# ─── Phase 1b — IaC nodePort-range port literals (30000-32767) ───────────
#
# #4765 residue class this phase eradicates: Phase 1 catches the FIELD
# shapes (`type: NodePort`, `nodePort:`, `serviceType: NodePort`,
# `type = "NodePort"`) but MISSED the Hetzner provider's LB→node:nodePort
# pool members (`destination_port = 30053`, health_check `port = 30053`)
# and nodePort firewall rules (`port = "30053"` / `port = "32379"`).
# An LB/firewall/listener targeting ANY port inside the k8s NodePort range
# (30000-32767) IS the forbidden §854 shape "LB pool member pointing at
# node-IP:nodePort" — nothing legitimate listens in that range in a
# §854-clean world (gateway = node:443/:80 direct, clustermesh = VIP:2379,
# clustermesh-proxy = host :12379, DNS = :53). Scan infra/ HCL for
# port-assignment literals inside the range.
echo ""
echo "== Phase 1b: IaC nodePort-range (30000-32767) port-literal scan =="
RAW_1B="$(grep -rnIE '(^|[[:space:]])(port|destination_port|listen_port|protocol_port|port_range_min|port_range_max|default)[[:space:]]*=[[:space:]]*"?[0-9]+"?' \
  --include='*.tf' --include='*.tftpl' infra 2>/dev/null || true)"

VIOLATIONS_1B=""
if [ -n "${RAW_1B}" ]; then
  while IFS= read -r line; do
    [ -z "${line}" ] && continue
    content="${line#*:}"; content="${content#*:}"
    trimmed="${content#"${content%%[![:space:]]*}"}"
    # Skip comment lines and lines that document the ban.
    case "${trimmed:0:1}" in '#') continue ;; esac
    if printf '%s' "${content}" | grep -qE "${BAN_MARKERS}"; then
      continue
    fi
    # Extract the assigned number (first numeric literal after the `=`).
    num="$(printf '%s' "${trimmed}" | sed -nE 's/^[A-Za-z_]+[[:space:]]*=[[:space:]]*"?([0-9]+)"?.*/\1/p')"
    [ -z "${num}" ] && continue
    if [ "${num}" -ge 30000 ] && [ "${num}" -le 32767 ]; then
      VIOLATIONS_1B="${VIOLATIONS_1B}${line}"$'\n'
    fi
  done <<< "${RAW_1B}"
fi

if [ -n "${VIOLATIONS_1B}" ]; then
  fail "an IaC port literal inside the k8s NodePort range (30000-32767) reappeared (#4765 §854 — LB/firewall→node:nodePort is FORBIDDEN):"
  printf '%s' "${VIOLATIONS_1B}" >&2
else
  echo "OK — no nodePort-range port literal in infra HCL."
fi

# ─── Phase 1c — the kit switches the gateway's parts together ────────────
#
# gatewayAPI.hostNetwork makes the operator create NodePort Services. The chart
# answers with a policy that needs Node IPAM, and Kubernetes 1.34 and 1.35
# serve the policy's kind only after the Plan of slot 04a. So wherever a kit
# file sets the host network, nodeIPAM carries the same value in that file, and
# gatewayAdmission of slot 04a the value of slot 01.
echo ""
echo "== Phase 1c: the kit's host-network gateway has its policy's parts =="
# block_enabled <key>: the value of `enabled` directly under each block <key>
# of the YAML on stdin, one per line.
block_enabled() {
  awk -v key="$1" '
    /^[[:space:]]*(#|$)/ { next }
    { match($0, /^ */); indent = RLENGTH; line = substr($0, indent + 1); sub(/[[:space:]]+#.*$/, "", line) }
    open && indent <= at { open = 0 }
    open && !child { child = indent }
    open && indent == child && line ~ /^enabled:/ { sub(/^enabled:[[:space:]]*/, "", line); gsub(/"/, "", line); print line }
    line == key ":" { open = 1; at = indent; child = 0 }
  '
}
# kit_gap <host network> <other part>: what is wrong, or nothing.
kit_gap() {
  if [ -n "$1" ] && [ "$1" != "false" ] && [ "$1" != "$2" ]; then
    printf 'hostNetwork is %s and this is %s' "$1" "${2:-absent}"
  fi
}
kit_fixture=$'gatewayAPI:\n  hostNetwork:\n    enabled: ${X:=false} # why\n    nodes:\n      enabled: no\nnodeIPAM:\n  enabled: "true"'
if [ "$(block_enabled hostNetwork <<< "${kit_fixture}")" != '${X:=false}' ] \
  || [ "$(block_enabled nodeIPAM <<< "${kit_fixture}")" != "true" ] \
  || [ -z "$(kit_gap '${X:=false}' true)" ] || [ -z "$(kit_gap true '')" ] \
  || [ -n "$(kit_gap true true)" ] || [ -n "$(kit_gap false '')" ]; then
  echo "GUARD BROKEN (#4765): the kit check misreads its own fixture." >&2
  exit 2
fi
KIT_SLOT_CILIUM="clusters/_template/bootstrap-kit/01-cilium.yaml"
KIT_SLOT_ADMISSION="clusters/_template/bootstrap-kit/04a-bp-system-upgrade-controller.yaml"
KIT_FILES=0
while IFS= read -r kit_file; do
  [ -n "${kit_file}" ] || continue
  host_network="$(block_enabled hostNetwork < "${kit_file}")"
  [ -n "${host_network}" ] || continue
  KIT_FILES=$((KIT_FILES + 1))
  gap="$(kit_gap "${host_network}" "$(block_enabled nodeIPAM < "${kit_file}")")"
  [ -z "${gap}" ] || fail "${kit_file}: nodeIPAM.enabled does not follow the gateway's host network (${gap}): the Gateways would get no address without a node port."
  if [ "${kit_file}" = "${KIT_SLOT_CILIUM}" ]; then
    gap="$(kit_gap "${host_network}" "$(block_enabled gatewayAdmission < "${KIT_SLOT_ADMISSION}")")"
    [ -z "${gap}" ] || fail "${KIT_SLOT_ADMISSION}: gatewayAdmission.enabled does not follow the gateway's host network (${gap}): an installed region would keep its gateway's node ports."
  fi
done <<< "$(grep -rlE '^[[:space:]]*hostNetwork:[[:space:]]*$' --include='*.yaml' clusters 2>/dev/null || true)"
if [ "${KIT_FILES}" -eq 0 ]; then
  echo "GUARD BROKEN (#4765): no kit file sets gatewayAPI.hostNetwork any more: this check looks at nothing." >&2
  exit 2
fi
echo "Phase 1c read ${KIT_FILES} kit files that set the gateway's host network."

# ─── Phase 2 — rendered-chart scan ───────────────────────────────────────
#
# Charts that cannot render offline used to be WARN-skipped silently and the
# run still printed "zero NodePorts across sources + rendered charts". On
# 2026-08-01 that was 17 of 89 charts — 19% of the fleet carried NO render
# coverage while the summary claimed it did (#5512). Phase 1 only matches
# literal source patterns, so a values-driven NodePort inside a chart that
# never renders would pass BOTH phases.
#
# The skip is now RATCHETED. RENDER_SKIP_ALLOWLIST records the charts known
# not to render with default values — every one fails a deliberate fail-loud
# `required` / `fail` guard (e.g. bp-anthropic-adapter's "image.tag MUST be
# SHA-pinned by the per-cluster overlay"), which is correct chart design, not
# a defect. A chart OUTSIDE that list failing to render is a NEW blind spot
# and FAILS the guard. A chart INSIDE it that now renders is reported so the
# list cannot rot (same anti-rot reasoning as the Phase 0a pattern self-test).
RENDER_SKIP_ALLOWLIST=(
  platform/anthropic-adapter/chart
  platform/catalyst-edge-routes/chart
  platform/cilium-policies/chart
  platform/cnpg-pair/chart
  platform/guacamole/chart
  platform/hcloud-csi/chart
  platform/huawei-evs-csi/chart
  platform/k8s-ws-proxy/chart
  platform/netbird/chart
  platform/oidc-gate/chart
  platform/plane-isolation/chart
  platform/postgres/chart
  platform/sandbox/chart
  platform/sovereign-tls-vars/chart
)

is_render_skip_allowed() {
  local needle="$1" c
  for c in "${RENDER_SKIP_ALLOWLIST[@]}"; do
    [ "${c}" = "${needle}" ] && return 0
  done
  return 1
}

# True when <chart>/charts/ holds a dependency tarball that is NOT tracked in
# git — i.e. leftover from a `helm dependency update` on this machine. A chart
# can render off that cache while being unbuildable from a clean checkout, so
# "it rendered" must not be read as "the allowlist entry is stale".
has_untracked_cached_dep() {
  local chart="$1" f
  [ -d "${chart}/charts" ] || return 1
  for f in "${chart}"/charts/*.tgz; do
    [ -e "${f}" ] || continue
    if ! git ls-files --error-unmatch "${f}" >/dev/null 2>&1; then
      return 0
    fi
  done
  return 1
}

# pack_missing_libs <chart>: package into <chart>/charts/ each file://
# dependency that charts/ holds neither as <name>-*.tgz nor as <name>/Chart.yaml;
# true when it packaged one. A chart that vendors its upstream chart and takes a
# library by its path (bp-keycloak and platform/secrets-lib, SEC-221) lacks only
# the library: the source build packages it from its folder, offline, and so
# does this guard, before any fetch.
pack_missing_libs() {
  local chart="$1" name path packed=1
  [ -d "${chart}/charts" ] || return 1
  while read -r name path; do
    # compgen, not ls: under the nullglob of phase 2 a glob that matches
    # nothing leaves `ls` with no argument, and it succeeds.
    { compgen -G "${chart}/charts/${name}-*.tgz" >/dev/null || [ -f "${chart}/charts/${name}/Chart.yaml" ]; } && continue
    helm package "${chart}/${path}" -d "${chart}/charts" >/dev/null 2>&1 && packed=0
  done < <(awk -v sq="'" '
    /^dependencies:/ { d = 1; next }
    !d || /^[ \t]*(#|$)/ { next }
    /^[^ -]/ { exit }
    { l = $0; sub(/ #.*/, "", l); lead = match(l, /[^ ]/) - 1
      if (l ~ /^ *- /) { if (ind == "") ind = lead; if (lead == ind) { if (r ~ /^file:\/\//) print n, substr(r, 8); n = ""; r = "" } sub(/- /, "", l) }
      sub(/^ */, "", l); v = l; sub(/^[^:]*: */, "", v); gsub(/"/, "", v); gsub(sq, "", v); sub(/ *$/, "", v)
      if (l ~ /^name:/) n = v; if (l ~ /^repository:/) r = v }
    END { if (r ~ /^file:\/\//) print n, substr(r, 8) }' "${chart}/Chart.yaml")
  return "${packed}"
}

RENDERED_COUNT=0
SKIPPED_COUNT=0
RENDER_PHASE_RAN=0
UNEXPECTED_RENDERABLE=""
CACHE_MASKED=""

echo ""
echo "== Phase 2: rendered-chart NodePort scan =="
if ! command -v helm >/dev/null 2>&1; then
  echo "WARN: helm not on PATH — skipping the rendered-chart phase (Phase 1"
  echo "      already covers chart template sources). Install helm to enforce."
else
  RENDER_PHASE_RAN=1
  shopt -s nullglob
  # Per-chart render timeout so a pathological chart can never hang CI.
  #
  # Charts render OFFLINE from their vendored charts/*.tgz — that is the fast
  # path and it is tried first, always. What this used to assume, and what was
  # false, is that the tarballs are THERE. `.gitignore:6` ignores
  # `platform/*/chart/charts/`, and no Chart.lock is committed for any of the
  # 67 dependency-bearing charts, so a clean checkout has neither. The vendored
  # copies exist only on a machine that has previously run a dependency update.
  #
  # That is why this guard passed locally and failed in CI on the SAME commit:
  # locally alloy rendered from a cached alloy-1.8.0.tgz; on the runner helm
  # said "found in Chart.yaml, but missing in charts/ directory: alloy", the
  # render came back empty, and the (correct, #5512) ratchet failed the build.
  # Every one of the 67 would have done the same.
  #
  # So: keep offline-first, and fall back to a bounded `helm dependency update`
  # ONLY when the failure is specifically a missing vendored dependency. Helm
  # resolves the repository URL straight from Chart.yaml — verified against a
  # helm config with zero repos registered, which is what a runner looks like:
  # "Getting updates for unmanaged Helm repositories...". Set NO_NETWORK=1 to
  # suppress the fallback (air-gapped); charts then fail as before.
  HELM_TIMEOUT="${HELM_TIMEOUT:-30s}"
  DEP_TIMEOUT="${DEP_TIMEOUT:-120s}"
  # Every chart render describes the cluster of a Sovereign (NET-310): its
  # Kubernetes, read from the one place that names the K3s of a node (FND-649;
  # Helm's own built-in version is no Sovereign's), and the seven kinds
  # bp-cilium needs served at gateway.networking.k8s.io/v1.
  # MutatingAdmissionPolicy: first boot has the API server serve it, and the
  # Cilium chart renders its gateway policy only on a server that does.
  KUBE_VERSION="$(sed -n 's/^k3sVersion: \(v[0-9]*\.[0-9]*\.[0-9]*\)+k3s[0-9]*$/\1/p' infra/node-content/manifest.yaml 2>/dev/null || true)"
  if [ -z "$KUBE_VERSION" ]; then
    echo "FAIL: infra/node-content/manifest.yaml names no k3sVersion such as v1.31.4+k3s1: no chart can be rendered" >&2
    exit 2
  fi
  HELM_CLUSTER=(--kube-version "$KUBE_VERSION" --api-versions "gateway.networking.k8s.io/v1/GatewayClass,gateway.networking.k8s.io/v1/Gateway,gateway.networking.k8s.io/v1/HTTPRoute,gateway.networking.k8s.io/v1/GRPCRoute,gateway.networking.k8s.io/v1/TLSRoute,gateway.networking.k8s.io/v1/ReferenceGrant,gateway.networking.k8s.io/v1/BackendTLSPolicy,admissionregistration.k8s.io/v1beta1/MutatingAdmissionPolicy")
  VENDORED_ON_DEMAND=0
  # A chart that renders nothing at its defaults ON PURPOSE (a kit slot or an
  # overlay switches it on) is not skipped. It carries RENDER_VALUES_FILE, the
  # values that switch it on, and is rendered a second time with them and with
  # its CRDs (--include-crds). Both renders are scanned, and an empty
  # switched-on render fails the ratchet below like any chart that does not
  # render.
  RENDER_VALUES_FILE="ci/nodeport-render-values.yaml"
  render_switched_on() {
    timeout "${HELM_TIMEOUT}" helm template "$(basename "$1")" "$1" "${HELM_CLUSTER[@]}" \
      --include-crds -f "$1/${RENDER_VALUES_FILE}" 2>/dev/null || true
  }
  rendered_nodeports() {
    grep -nE '(^|[[:space:]])type:[[:space:]]*NodePort|(^|[[:space:]])nodePort:[[:space:]]*[1-9][0-9]*' || true
  }
  # gateway_gaps: reads one render on stdin. When it puts the Gateway listeners
  # on host ports, prints each part that is missing of what keeps the Services
  # Cilium's operator then creates free of node ports (phase 2b).
  gateway_gaps() {
    awk '
      function close_doc() {
        if (kind == "MutatingAdmissionPolicy" && select && ops && lb && none && zero && class) policies[name] = 1
        if (kind == "MutatingAdmissionPolicyBinding") bound[policy] = 1
        kind = name = policy = ""; select = ops = lb = none = zero = class = 0
      }
      /^---/ { close_doc(); next }
      /^kind:/ { kind = $2 }
      /^  name:/ && name == "" { name = $2 }
      /^  policyName:/ { policy = $2 }
      /key: *io\.cilium\.gateway\/owning-gateway/ { select = 1 }
      /operations:.*CREATE.*UPDATE/ { ops = 1 }
      /^ *type: *"LoadBalancer",?$/ { lb = 1 }
      /^ *allocateLoadBalancerNodePorts: *false,?$/ { none = 1 }
      /^ *loadBalancerClass: *"io\.cilium\/node",?$/ { class = 1 }
      /^ *nodePort: *0,?$/ { zero = 1 }
      /^  gateway-api-hostnetwork-enabled: *"?true"?$/ { host = 1 }
      /^  enable-node-ipam: *"?true"?$/ { ipam = 1 }
      END {
        close_doc()
        if (host) {
          for (n in policies) if (n in bound) held = 1
          if (!held) print "no bound MutatingAdmissionPolicy that writes the Service of a Gateway as a LoadBalancer of class io.cilium/node without node ports"
          if (!ipam) print "enable-node-ipam is not true: that Service would get no address"
        }
      }
    '
  }
  gw_config=$'---\nkind: ConfigMap\ndata:\n  gateway-api-hostnetwork-enabled: "true"\n  enable-node-ipam: "true"'
  gw_policy=$'---\nkind: MutatingAdmissionPolicy\nmetadata:\n  name: p\nspec:\n  x:\n    - key: io.cilium.gateway/owning-gateway\n    - operations: ["CREATE", "UPDATE"]\n      type: "LoadBalancer",\n      allocateLoadBalancerNodePorts: false,\n      loadBalancerClass: "io.cilium/node",\n      nodePort: 0'
  gw_binding=$'---\nkind: MutatingAdmissionPolicyBinding\nmetadata:\n  name: p\nspec:\n  policyName: p'
  gw_count() { printf '%s\n' "$@" | gateway_gaps | wc -l | tr -d ' '; }
  gw_got="$(gw_count "${gw_config}" "${gw_policy}" "${gw_binding}")"        # whole: 0
  gw_got+=" $(gw_count "${gw_config}")"                                     # no policy: 1
  gw_got+=" $(gw_count "${gw_config}" "${gw_policy}")"                      # not bound: 1
  gw_got+=" $(gw_count "${gw_config}" "${gw_policy/nodePort: 0/}" "${gw_binding}")"  # old ports kept: 1
  gw_got+=" $(gw_count "${gw_config/  enable-node-ipam: \"true\"/}")"       # neither: 2
  gw_got+=" $(gw_count "${gw_config/hostnetwork-enabled: \"true\"/hostnetwork-enabled: \"false\"}")"  # not on host ports: 0
  if [ "${gw_got}" != "0 1 1 1 2 0" ]; then
    echo "GUARD BROKEN (#4765): the host-network gateway self-test counted '${gw_got}', not '0 1 1 1 2 0'." >&2
    exit 2
  fi
  echo "  self-test OK: a host-network gateway without its policy, binding, nodePort 0 or Node IPAM is caught"
  # Self-test of the switched-on render, with the scan the sweep uses. The
  # fixture renders nothing at its defaults; switched on, it renders a NodePort
  # Service from a template and one from crds/. Both must be caught: a lost -f
  # or a lost --include-crds drops one. Exit 2, as in Phase 0.
  st="$(mktemp -d)"
  mkdir -p "${st}/fixture/templates" "${st}/fixture/crds" "${st}/fixture/ci"
  printf 'apiVersion: v2\nname: fixture\nversion: 0.1.0\n' > "${st}/fixture/Chart.yaml"
  printf '{{- if .Values.enabled }}\napiVersion: v1\nkind: Service\nmetadata:\n  name: a\nspec:\n  type: {{ .Values.kind }}\n{{- end }}\n' > "${st}/fixture/templates/service.yaml"
  printf 'apiVersion: v1\nkind: Service\nmetadata:\n  name: b\nspec:\n  type: %s\n' NodePort > "${st}/fixture/crds/service.yaml"
  printf 'enabled: true\nkind: %s\n' NodePort > "${st}/fixture/${RENDER_VALUES_FILE}"
  st_default="$(timeout "${HELM_TIMEOUT}" helm template fixture "${st}/fixture" 2>/dev/null || true)"
  st_hits="$(printf '%s\n' "$(render_switched_on "${st}/fixture")" | rendered_nodeports | wc -l | tr -d ' ')"
  rm -rf "${st}"
  if [ -n "${st_default}" ] || [ "${st_hits}" != "2" ]; then
    echo "GUARD BROKEN (#4765): the switched-on render self-test caught ${st_hits} of 2 NodePorts" >&2
    echo "  (default render empty: $([ -z "${st_default}" ] && echo yes || echo no))." >&2
    exit 2
  fi
  echo "  self-test OK: the switched-on render catches 2/2 NodePorts (template and crds/)"
  # NODEPORT_CHARTS (chart folders, space-separated) limits this phase to
  # those charts for a quick local run. CI never sets it: it sweeps them all.
  if [ -n "${NODEPORT_CHARTS:-}" ]; then
    read -r -a CHART_DIRS <<< "${NODEPORT_CHARTS}"
  else
    CHART_DIRS=(platform/*/chart products/*/charts/*)
  fi
  for chart in "${CHART_DIRS[@]}"; do
    [ -f "${chart}/Chart.yaml" ] || continue
    # ADR-0015 D2: a `type: library` chart (platform/topology-lib) is not
    # installable; its templates are rendered — and NodePort-scanned — inside
    # every consumer that vendors it. Phase 1 still scans its sources.
    if grep -qE '^type:[[:space:]]*"?library"?[[:space:]]*$' "${chart}/Chart.yaml"; then
      echo "SKIP: ${chart} is a library chart (rendered via its consumers)."
      continue
    fi
    rendered="$(timeout "${HELM_TIMEOUT}" helm template "$(basename "${chart}")" "${chart}" "${HELM_CLUSTER[@]}" 2>/dev/null || true)"
    # A vendored upstream chart beside a missing file:// library (SEC-221):
    # package the library offline and render again, before any fetch.
    if [ -z "${rendered}" ] && pack_missing_libs "${chart}"; then
      rendered="$(timeout "${HELM_TIMEOUT}" helm template "$(basename "${chart}")" "${chart}" "${HELM_CLUSTER[@]}" 2>/dev/null || true)"
    fi

    # Missing-dependency recovery. Narrow on purpose: a chart that fails for
    # ANY other reason (a fail-loud values guard, a template bug) must still
    # reach the ratchet below rather than being masked by a network round-trip.
    if [ -z "${rendered}" ] && [ "${NO_NETWORK:-0}" != "1" ]; then
      why="$(timeout "${HELM_TIMEOUT}" helm template "$(basename "${chart}")" "${chart}" "${HELM_CLUSTER[@]}" 2>&1 || true)"
      if printf '%s' "${why}" | grep -q 'missing in charts/ directory'; then
        # Capture stderr rather than discarding it. Swallowing it once already
        # cost a CI round-trip: the runner reported only the downstream "missing
        # in charts/ directory", which says the fetch did not happen but not
        # why, and the same fetch succeeded locally in 6s. A fallback that can
        # fail silently just moves the blind spot one layer down.
        # `x="$(cmd)"; rc=$?` is WRONG under `set -e`: the assignment carries the
        # command's exit status, so a failing fetch kills the script before
        # `rc=$?` ever runs. That is not theoretical — it silently truncated a CI
        # sweep after the FIRST chart whose fetch failed, printing no verdict for
        # the remaining ~80 charts while the red check still read like a NodePort
        # violation. The `&& ... || ...` form keeps the status without tripping
        # `set -e`. (Same hazard the Phase-0 `|| true` comment describes.)
        # helm 3.16.0 — the version CI pins via azure/setup-helm — fails a
        # dependency update when the chart has no `charts/` directory yet,
        # misreading the save destination as a repository name:
        #   Save error occurred: could not download charts/vcluster-0.23.0.tgz:
        #   repo charts not found
        # A clean checkout NEVER has that directory (.gitignore:6), so on the
        # runner this hit 11 charts at once while every one of them fetched
        # fine locally on 3.16.3. Creating it first sidesteps the bug on any
        # helm version, which beats depending on the runner's pin.
        mkdir -p "${chart}/charts"
        depout=""; deprc=0
        # Retry the fetch. The failure this recovers is not a chart defect: helm
        # downloads the index of an UNMANAGED dependency repository into its
        # cache, and when that download does not land the next step reports
        #   Error: no cached repository for helm-manager-<sha> found
        #          (try 'helm repo update')
        # which the guard then reads as "this chart does not render offline" and
        # fails the PR with the ABSOLUTELY-FORBIDDEN NodePort banner. Measured
        # 2026-09-02 on PR #6806 (a UI-only change) and on main: one chart,
        # platform/cnpg/chart, pulling https://cloudnative-pg.github.io/charts.
        # A red gate nobody believes is worse than no gate, so a transient must
        # cost a retry rather than a false accusation. scripts/helm-dep.sh is the
        # retry (each attempt re-downloads that index; the retries of one job
        # share one budget, so a lasting outage still ends red within the job's
        # time limit); a chart that genuinely cannot fetch still fails, with
        # every attempt named in its output. No second loop around it.
        depout="$(HELM_DEP_TIMEOUT="${DEP_TIMEOUT}" "${HELM_DEP}" update "${chart}" 2>&1)" || deprc=$?
        if [ "${deprc}" -eq 0 ]; then
          rendered="$(timeout "${HELM_TIMEOUT}" helm template "$(basename "${chart}")" "${chart}" "${HELM_CLUSTER[@]}" 2>/dev/null || true)"
          if [ -n "${rendered}" ]; then
            VENDORED_ON_DEMAND=$((VENDORED_ON_DEMAND + 1))
          else
            echo "NOTE: ${chart} fetched its dependencies but still does not render." >&2
          fi
        else
          echo "NOTE: ${chart} dependency fetch failed after the retries of scripts/helm-dep.sh (rc=${deprc}, timeout of each attempt=${DEP_TIMEOUT}):" >&2
          printf '%s\n' "${depout}" | tail -5 | sed 's/^/      /' >&2
        fi
      fi
    fi

    gateway_missing="$(printf '%s\n' "${rendered}" | gateway_gaps)"
    if [ -f "${chart}/${RENDER_VALUES_FILE}" ]; then
      switched_on="$(render_switched_on "${chart}")"
      if [ -n "${switched_on}" ]; then
        rendered="${rendered}"$'\n'"${switched_on}"
        gateway_missing+="$(printf '%s\n' "${switched_on}" | gateway_gaps)"
      fi
    fi

    if [ -z "${rendered}" ]; then
      SKIPPED_COUNT=$((SKIPPED_COUNT + 1))
      if is_render_skip_allowed "${chart}"; then
        echo "SKIP: ${chart} does not render offline (known fail-loud values guard) — Phase 1 covers its sources."
      else
        fail "chart ${chart} did NOT render offline and is not in RENDER_SKIP_ALLOWLIST — a values-driven NodePort here would evade BOTH phases (#5512). Either make it render offline, or add it to the allowlist with a reason:"
        # `|| true` is load-bearing. helm exits non-zero here BY CONSTRUCTION —
        # this line only runs because the chart failed to render — and under
        # `set -o pipefail` that non-zero propagates through `head` and `set -e`
        # kills the sweep. The ratchet therefore reported only the FIRST
        # offending chart and exited, with the same rc=1 a complete run gives,
        # so the truncation was invisible: every remaining chart went unscanned
        # while the check looked like an ordinary failure.
        timeout "${HELM_TIMEOUT}" helm template "$(basename "${chart}")" "${chart}" "${HELM_CLUSTER[@]}" 2>&1 | head -3 >&2 || true
      fi
      continue
    fi
    RENDERED_COUNT=$((RENDERED_COUNT + 1))
    if is_render_skip_allowed "${chart}"; then
      # An allowlisted chart that renders is normally allowlist rot — EXCEPT
      # when it only rendered because an UNTRACKED dependency tarball is
      # sitting in <chart>/charts/ from an earlier fetch on this machine. CI
      # checks out clean, so there the same chart still cannot build, and
      # "remove it from the allowlist" would break the sweep for everyone.
      #
      # This is not hypothetical: platform/sealed-secrets/chart declares
      # https://bitnami-labs.github.io/sealed-secrets, which answers 404. It
      # rendered here purely off a months-old untracked sealed-secrets-*.tgz,
      # and this NOTE advised deleting the entry that documents exactly that.
      if has_untracked_cached_dep "${chart}"; then
        CACHE_MASKED="${CACHE_MASKED}  ${chart}"$'\n'
      else
        UNEXPECTED_RENDERABLE="${UNEXPECTED_RENDERABLE}  ${chart}"$'\n'
      fi
    fi
    # `nodePort: 0` is the k8s "unspecified" sentinel (vcluster/upstream
    # ClusterIP Services render it) — inert; only a NONZERO nodePort or a
    # `type: NodePort` Service is a real violation.
    hits="$(printf '%s\n' "${rendered}" | rendered_nodeports)"
    if [ -n "${hits}" ]; then
      fail "chart ${chart} RENDERS a NodePort (#4765):"
      printf '%s\n' "${hits}" >&2
    else
      echo "OK — ${chart} renders zero NodePorts."
    fi
    if [ -n "${gateway_missing}" ]; then
      fail "chart ${chart} serves its Gateways on host ports, and Cilium's operator would give their Services node ports (#4765):"
      printf '%s\n' "${gateway_missing}" >&2
    fi
  done
fi

echo ""
if [ -n "${UNEXPECTED_RENDERABLE}" ]; then
  echo "NOTE: these charts are in RENDER_SKIP_ALLOWLIST but now render offline"
  echo "      from a CLEAN tree (no untracked cached dependency)."
  echo "      Remove them from the list so the allowlist cannot rot:"
  printf '%s' "${UNEXPECTED_RENDERABLE}"
  echo ""
fi

if [ -n "${CACHE_MASKED}" ]; then
  echo "NOTE: these allowlisted charts rendered ONLY because an untracked"
  echo "      dependency tarball is cached in <chart>/charts/ on this machine."
  echo "      CI checks out clean, so they still cannot build there."
  echo "      Do NOT remove their allowlist entries on the strength of this run:"
  printf '%s' "${CACHE_MASKED}"
  echo "      To test for real: git clean -xdf the chart dir, then re-run."
  echo ""
fi

# ─────────────────────────────────────────────────────────────────────────
# TAMPER-EVIDENCE for the guard's own negative coverage.
#
# The scan above deliberately EXCLUDES
# platform/kyverno-policies/chart/tests/ — those Services carry
# `type: NodePort` on purpose, as the "bad" inputs proving the §854
# ClusterPolicy actually DENIES a NodePort (#5088/#5089). kyverno-test.yaml
# asserts `result: fail` against exactly those resources.
#
# But an exclusion with nothing behind it is worse than no exclusion: if
# someone "helpfully" converts the fixtures to ClusterIP, this scan still
# passes, kyverno-test's deny-assertions no longer exercise anything, and
# the §854 Enforce policy silently loses its only negative coverage — with
# ZERO signal. (This has been proposed repeatedly under the reasoning "the
# repo still greps NodePort, convert them".)
#
# So: assert the fixtures are STILL NodePort. This check fails when the
# guard's own test coverage is removed, which is the failure mode the
# exclusion would otherwise hide.
FIXTURE_DIR="platform/kyverno-policies/chart/tests/forbid-nodeport-service"
if [ -d "${FIXTURE_DIR}" ]; then
  fixture_hits="$(grep -rlE '(^|[[:space:]])type:[[:space:]]*NodePort' "${FIXTURE_DIR}" 2>/dev/null || true)"
  if [ -z "${fixture_hits}" ]; then
    fail "§854 NEGATIVE-TEST COVERAGE LOST: no 'type: NodePort' fixture remains under ${FIXTURE_DIR}."
    echo "  The forbid-nodeport-service policy's deny-assertions (kyverno-test.yaml," >&2
    echo "  result: fail) now exercise nothing — the Enforce policy is unproven." >&2
    echo "  Those fixtures MUST stay NodePort. Restore them; do not 'clean them up'." >&2
  else
    echo "OK — §854 negative-test fixtures intact (still NodePort): ${fixture_hits}"
  fi
fi

echo ""
if [ "${EXIT}" -ne 0 ]; then
  echo "───────────────────────────────────────────────────────────────" >&2
  echo "NodePorts are ABSOLUTELY FORBIDDEN (founder 2026-07-03, #4765)." >&2
  echo "The gateway is served DIRECT (cilium LB-IPAM VIP / shared-EIP, or" >&2
  echo "gateway-api hostNetwork node:443/:80); clustermesh dials the VIP" >&2
  echo ":2379. If a fix appears to need a NodePort, it is the WRONG fix —" >&2
  echo "find the no-NodePort path (LoadBalancer + lbipam.cilium.io/sharing-" >&2
  echo "key: sovereign-vip, or hostNetwork host ports)." >&2
  echo "───────────────────────────────────────────────────────────────" >&2
  exit 1
fi
# State the ACTUAL coverage. The old summary said "sources + rendered charts"
# unconditionally, including when the render phase never ran or skipped a
# fifth of the fleet (#5512).
if [ "${RENDER_PHASE_RAN}" -eq 1 ]; then
  echo "OK: zero NodePorts — sources clean; ${RENDERED_COUNT} chart(s) rendered and scanned, ${SKIPPED_COUNT} allowlisted chart(s) covered by the source scan only (#4765)."
  # Print it even at 0: the difference between "0 fetched because everything was
  # vendored" and "0 fetched because the fallback never fired" is the whole
  # local-vs-CI divergence this line exists to expose.
  echo "     dependencies fetched on demand this run: ${VENDORED_ON_DEMAND:-0} (NO_NETWORK=1 disables the fetch)"
else
  echo "OK: zero NodePorts in sources (#4765). Rendered-chart phase did NOT run (helm absent) — this run does NOT cover values-driven NodePorts."
fi
exit 0
