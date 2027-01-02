#!/usr/bin/env bash
# check-freshprov-image-registry.sh — CI guard that a fresh Sovereign's
# Phase-1 image pulls never depend on a registry the node has no working
# Harbor pull-through for, forever (#5281).
#
# ─── THE FAILURE CLASS THIS GUARDS AGAINST ────────────────────────────────
#
# A fresh Sovereign converges in "Phase-1" by having Flux install the
# bootstrap-kit charts (clusters/_template/bootstrap-kit/*.yaml). BEFORE the
# sovereignty cutover rewrites node containerd `certs.d`, every image the
# kubelet pulls is resolved through the node registry MIRROR that cloud-init
# bakes into `/etc/rancher/k3s/registries.yaml` (built in
# infra/providers/{hetzner,huawei}/main.tf). That mirror transparently
# rewrites a fixed set of upstream hosts to the mothership Harbor
# pull-through proxy:
#
#     docker.io / registry-1.docker.io / index.docker.io  -> proxy-dockerhub
#     quay.io                                              -> proxy-quay
#     gcr.io / k8s.gcr.io                                  -> proxy-gcr
#     registry.k8s.io                                      -> proxy-k8s
#     ghcr.io                                              -> proxy-ghcr
#
# So a BARE `docker.io/velero/velero` ref is NOT a direct external pull — the
# node mirror serves it from `harbor.openova.io/proxy-dockerhub/...`. That is
# the intended, repo-wide pattern (many charts pin bare upstream refs and rely
# on the mirror). Flagging bare docker.io/quay.io/… would be WRONG.
#
# The genuine hw279 hostage class is an image whose host is EITHER:
#   (a) NOT in the node mirror at all — e.g. `mirror.gcr.io` (bp-trivy),
#       `cgr.dev`, `nvcr.io`, `mcr.microsoft.com`, `docker.elastic.co`; OR
#   (b) in the mirror but mapped to a Harbor proxy project that does NOT
#       EXIST on the mothership — `xpkg.upbound.io`->proxy-xpkg and
#       `public.ecr.aws`->proxy-ecr (the live mothership carries only
#       proxy-dockerhub/gcr/ghcr/k8s/quay — #5281). The rewrite 404s and
#       containerd falls back to the upstream, which is then hostage to that
#       registry's uptime.
#
# Live proof (hw279 dep 059126bb, 2026-07-20): crossplane's CORE image
# inherited the upstream subchart default `xpkg.upbound.io/crossplane/
# crossplane:v1.18.0`. The node mirror rewrites xpkg.upbound.io -> proxy-xpkg,
# which does NOT exist on the mothership, so the pull fell back to
# xpkg.upbound.io direct and upbound 503'd — wedging crossplane-system at
# Init:ErrImagePull and stalling the whole dependency chain. PR #5282 rerouted
# the core image to `harbor.openova.io/proxy-dockerhub/crossplane/crossplane`
# (docker.io publishes the identical release; proxy-dockerhub EXISTS). This
# gate makes the whole class un-reintroducible.
#
# ─── WHY A NEW GATE (vs. the two adjacent guards) ─────────────────────────
#   * scripts/check-kyverno-proxy-images.sh enforces the Kyverno
#     `harbor-proxy-pull` ADMISSION policy (a different concern: pod admission,
#     not pull-uptime — crossplane-system was already admission-exempt yet
#     still 503'd on the pull).
#   * platform/self-sovereign-cutover/chart/tests/image-registry-coverage.sh
#     checks the CUTOVER offline-mirror coverage map (a different window: it
#     ensures harbor-prewarm mirrors every host at cutover; e.g. it maps
#     mirror.gcr.io -> proxy-gcr, which is valid POST-cutover because harbor-prewarm
#     skopeo-PUSHES the real image, but is INERT during Phase-1 where the
#     mothership proxy-gcr is a gcr.io pull-through that has no aquasec/* image).
#   Neither guards the Phase-1 node-mirror pull window this gate owns. (Both
#   are also, today, not wired into CI on the paths that matter.)
#
# ─── TWO PHASES (same shape as check-no-nodeports.sh / check-no-local-path.sh) ─
#   Phase 1 (authoritative, always enforced, NETWORK-FREE) — a static scan of
#     every bootstrap-kit chart's OWN sources (values.yaml + templates/**,
#     excluding vendored charts/) for an image/registry/repository ref pinned
#     to a host the node mirror has no working proxy for.
#   Phase 2 (best-effort, RENDER) — `helm dependency build` + `helm template`
#     every SUBCHART-WRAPPING bootstrap-kit chart and check every rendered
#     `image:` ref the same way. This is the ONLY phase that sees a
#     subchart-DEFAULT leak (the exact crossplane class). It is hook-aware:
#     images that appear ONLY in helm delete/rollback hook resources are NOT
#     Phase-1-install pulls, so they are excluded. A chart whose deps will not
#     build / will not render is WARN-skipped (never fails the gate on an
#     upstream-registry/tooling flake); Phase 1 still covers its own sources.
#
# Usage:
#   scripts/check-freshprov-image-registry.sh              # Phase 1 + best-effort Phase 2
#   RENDER_SWEEP=0 scripts/check-freshprov-image-registry.sh  # Phase 1 only
#   scripts/check-freshprov-image-registry.sh --self-test  # negative-control unit test
#   scripts/check-freshprov-image-registry.sh --list-images  # emit the install
#       image set of the kit (one ref per line, sorted, on stdout): every
#       HelmRelease the kit applies, rendered with the values the kit gives it
#       (see the --list-images block below) — the kit source of the list
#       scripts/check-mothership-proxy-image-path.sh --list-only builds (prov
#       pre-flight check 7 and check 5 of scripts/check-train-coherent.sh).
#       Needs helm, yq, jq and Go. Diagnostics go to stderr; exit 2 when a
#       release cannot be rendered or the render yields zero refs.
#       With KIT_RENDER_DIR=<dir> each release render is also written there as
#       JSON, one object a line, in <n>.<chart>.<namespace>.jsonl (the namespace
#       the release installs into): the input of tools/guards/cmd/cronjob-jobs.
#   scripts/check-freshprov-image-registry.sh --list-org-images  # "<file><TAB><ref>"
#       of every image of the Applications the platform itself installs in each
#       new Organization (see the --list-org-images block below)
#   scripts/check-freshprov-image-registry.sh --handed-images  # stdin: manifests;
#       stdout: the first-party images they hand to a program (handed_images)
# Exit: 0 = clean, 1 = a hostage image ref reappeared, 2 = usage/setup error.

set -euo pipefail

# ─── Registry classification ──────────────────────────────────────────────
#
# SAFE hosts: the node registries.yaml mirror set INTERSECTED with the Harbor
# proxy projects that actually EXIST on the mothership (proxy-dockerhub / gcr /
# ghcr / k8s / quay — #5281). To ADD a host here it must be BOTH (a) mirrored
# in infra/providers/{hetzner,huawei}/main.tf registries.yaml AND (b) backed by
# a live mothership proxy-<x> project. `xpkg.upbound.io` + `public.ecr.aws` are
# in the mirror but their proxy-xpkg / proxy-ecr projects do NOT exist, so they
# are deliberately NOT safe.
SAFE_HOSTS_RE='^(docker\.io|registry-1\.docker\.io|index\.docker\.io|quay\.io|gcr\.io|k8s\.gcr\.io|registry\.k8s\.io|ghcr\.io|harbor\.openova\.io)$'

# An explicit Harbor-proxy route (any Sovereign FQDN) or a native openova-io
# ref is always safe regardless of the leading host token. The `/proxy-<x>`
# segment may be the END of the string (a split `registry:` field value like
# `harbor.openova.io/proxy-dockerhub`, whose `repository:` sibling carries the
# path) or mid-path (a full `image:` ref like `.../proxy-dockerhub/foo:tag`).
PROXY_SAFE_RE='(/proxy-[a-z0-9-]+(/|$))|(/openova-io/)'

# ─── Documented allowlist — genuine, deliberate non-mirror Phase-1 refs ───
#
#  * xpkg.upbound.io/{crossplane-contrib,upbound}/provider-*  — Crossplane
#    PROVIDER PACKAGES. `Provider.pkg.crossplane.io` CRs with a `spec.package:`
#    field fetched by crossplane's in-process xpkg fetcher (NOT a kubelet
#    `image:` pull — a containerd mirror is inert for it), rewritten to the
#    local Harbor by crossplane-provider-pivot of earlier cutover charts (crossplaneProviderPivot). Known + tracked
#    (#4541/#5204, #5281 body, self-sovereign-cutover offlineMirror.excludedHosts).
#    They are `spec.package:` not `image:`, so the scans below never see them;
#    the entry documents the boundary.
ALLOWLIST_RE='(xpkg\.upbound\.io/(crossplane-contrib|upbound)/provider-)'

# host_of <ref> — echo the registry host of an image ref, or empty for a
# registry-less short name (which containerd resolves to docker.io = safe).
host_of() {
  local ref="$1" first
  # No path separator ⇒ a bare short name `name[:tag]` (e.g. `busybox:latest`,
  # `ubuntu-24.04`) — no registry host (the `:` is a TAG, not a port).
  case "$ref" in
    */*) first="${ref%%/*}" ;;
    *)   printf ''; return ;;
  esac
  # With a path, the first segment is a host only if it carries a dot (DNS) or
  # a colon (host:port); otherwise it is a docker-library org (`aquasec/trivy`).
  case "$first" in
    *.* | *:* ) printf '%s' "$first" ;;
    * ) printf '' ;;
  esac
}

# ref_is_hostage <ref-or-host> [is_registry_field]
#   0 = Phase-1 hostage (no working node-mirror proxy), 1 = safe.
#   When is_registry_field=1 the value IS a bare host (split `registry:` shape).
ref_is_hostage() {
  local ref="$1" is_reg="${2:-0}" host
  # Helm/envsubst placeholder → not a real ref.
  case "$ref" in
    *'{{'* | *'${'* ) return 1 ;;
  esac
  # Explicit Harbor-proxy route / native openova-io ref → safe.
  if printf '%s' "$ref" | grep -Eq "$PROXY_SAFE_RE"; then return 1; fi
  # Documented allowlist → safe.
  if printf '%s' "$ref" | grep -Eq "$ALLOWLIST_RE"; then return 1; fi
  if [ "$is_reg" = "1" ]; then
    host="$ref"
  else
    host="$(host_of "$ref")"
  fi
  # Registry-less short name → containerd resolves to docker.io → safe.
  [ -z "$host" ] && return 1
  # Host the node mirror serves via an existing proxy project → safe.
  if printf '%s' "$host" | grep -Eq "$SAFE_HOSTS_RE"; then return 1; fi
  # Anything else has no working Phase-1 proxy → HOSTAGE.
  return 0
}

# handed_images: stdin manifests, stdout every first-party image they hand to a
# container in an item of command or args (alone or behind its flag, --name=) or
# in the value of an environment variable. A controller gets there the image of
# the Jobs and Pods it starts, and no manifest has it as its image: a list
# without it left the image of the nightly machine scan out of the origin, and
# every scan Pod ended in ImagePullBackOff. A name with neither tag nor digest is
# a prefix, not an image. It is the rule by which the release lists its images
# (core/cmd/sovereign-ops/internal/releasebuild/refs.go, handedImages): what one
# of the two lists misses, a node cannot pull. Needs yq and jq.
handed_images() {
  yq -o=json -I=0 '.' | jq -r '.. | objects
    | ((.command, .args) | arrays | .[]), (.env | arrays | .[] | objects | .value)
    | strings | sub("^--?[A-Za-z0-9][A-Za-z0-9._-]*="; "")
    | select(test("^ghcr[.]io/openova-io/openova/[a-z0-9]+([._/-]+[a-z0-9]+)*(:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}(@sha256:[0-9a-f]{64})?|@sha256:[0-9a-f]{64})$"))' | sort -u
}
if [ "${1:-}" = "--handed-images" ]; then handed_images; exit; fi

# ─── Negative control (self-test) ─────────────────────────────────────────
# Proves the classifier CATCHES a host with no working node-mirror proxy and
# does NOT flag a mirror-served host / proxy route / allowlisted ref. Wired
# into CI so the gate can never silently rot into a no-op.
if [ "${1:-}" = "--self-test" ]; then
  st_fail=0
  must_flag() { if ref_is_hostage "$1" "${2:-0}"; then echo "  ok   (flagged) $1"; else echo "  FAIL (missed)  $1" >&2; st_fail=1; fi; }
  must_pass() { if ref_is_hostage "$1" "${2:-0}"; then echo "  FAIL (flagged) $1" >&2; st_fail=1; else echo "  ok   (passed)  $1"; fi; }
  echo "== self-test: hosts with NO working Phase-1 proxy MUST be flagged =="
  must_flag "xpkg.upbound.io/crossplane/crossplane:v1.18.0"   # proxy-xpkg missing (the hw279 image)
  must_flag "mirror.gcr.io/aquasec/trivy-operator:0.30.1"     # not in the node mirror (bp-trivy)
  must_flag "cgr.dev/chainguard/kubectl:latest-dev"           # not in the node mirror
  must_flag "public.ecr.aws/foo/bar:1"                        # proxy-ecr missing
  must_flag "nvcr.io/nvidia/thing:1"                          # not in the node mirror
  must_flag "mcr.microsoft.com/foo/bar:1"                     # not in the node mirror
  must_flag "mirror.gcr.io" 1                                 # split `registry:` field shape
  echo "== self-test: mirror-served hosts / proxy / native / short names must NOT be flagged =="
  must_pass "docker.io/velero/velero:v1.18.0"                 # -> proxy-dockerhub (exists)
  must_pass "quay.io/cilium/cilium:v1.16.0"                   # -> proxy-quay
  must_pass "ghcr.io/anchore/syft:v1.43.0"                    # -> proxy-ghcr
  must_pass "registry.k8s.io/kubectl:v1.31.0"                 # -> proxy-k8s
  must_pass "gcr.io/foo/bar:1"                                # -> proxy-gcr
  must_pass "harbor.openova.io/proxy-dockerhub/crossplane/crossplane:v1.18.0"
  must_pass "registry.hw279.omani.works/proxy-quay/jetstack/cert-manager-controller:v1.16.5"
  must_pass "ghcr.io/openova-io/openova/catalyst-api:1.2.3"
  must_pass "xpkg.upbound.io/crossplane-contrib/provider-hcloud:v0.4.0"  # allowlisted (spec.package, crossplane-provider-pivot)
  must_pass "docker.io" 1                                     # split `registry:` field, mirror-served
  must_pass "harbor.openova.io/proxy-dockerhub" 1             # split `registry:` field, explicit proxy prefix (bp-trivy shape)
  must_pass "busybox:latest"                                  # short name -> docker.io
  must_pass "aquasec/trivy"                                   # docker-library org, no host
  must_pass "ubuntu-24.04"                                    # Hetzner server-image slug, not a container image
  must_pass '{{ .Values.image.repository }}:{{ .Values.image.tag }}'
  echo ""
  if [ "$st_fail" -ne 0 ]; then echo "SELF-TEST FAILED — the registry classifier is broken." >&2; exit 1; fi
  echo "SELF-TEST PASSED — flags hostage hosts, passes mirror-served/proxy/native/short refs."
  exit 0
fi

SELF_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
ROOT="${ROOT:-.}"
cd "${ROOT}"

# --list-images: render-and-emit mode (see usage). Everything diagnostic goes
# to stderr so stdout is exactly the image set.
LIST_MODE=0
case "${1:-}" in --list-images|--list-org-images) LIST_MODE=1 ;; esac

EXIT=0
fail() { echo "FAIL: $1" >&2; EXIT=1; }

# render_chart <dir> [<release> <namespace> <values-file>] — `helm dependency
# build` (only when Chart.yaml declares dependencies AND nothing is vendored
# under charts/ — neither a *.tgz nor an unpacked subchart dir such as
# bp-seaweedfs's) + `helm template`. With no values file it renders at default
# values (Phase 2); with one it renders the release the way the kit installs
# it: its release name, its target namespace and its values (--list-images;
# the schema is not validated there: the values valuesFrom adds in the cluster,
# a bucket name for one, are in the render only as placeholders, and no image
# depends on them).
# Rendered manifests on stdout; empty output = the chart did not render.
# Reports ok | depfail | empty | fail through RENDER_STATUS_FILE so callers can
# say WHY a chart contributed nothing — "renders empty" (a master gate, the
# common case at default values) is not the same finding as "its subcharts
# would not build" or "the render failed" (its first error line is in
# "${RENDER_STATUS_FILE}.err"). The status travels through a FILE, not a
# variable: render_chart is called inside a command substitution, and that
# subshell discards any assignment — which left the caller's WARN unable to
# fire at all. In list mode a dependency build that fails for want of a
# registered repository registers the repositories the chart names (in a
# private copy of the repository list) and builds once more.
RENDER_STATUS_FILE="${RENDER_STATUS_FILE:-$(mktemp)}"
# The cluster both renders describe (NET-310): the Kubernetes of a Sovereign, read from the
# one place that names the K3s of a node (FND-649; Helm's own built-in version is no
# Sovereign's), and the seven kinds bp-cilium needs served at gateway.networking.k8s.io/v1,
# which bp-gateway-api installs before it.
KUBE_VERSION="$(sed -n 's/^k3sVersion: \(v[0-9]*\.[0-9]*\.[0-9]*\)+k3s[0-9]*$/\1/p' infra/node-content/manifest.yaml 2>/dev/null || true)"
if [ -z "$KUBE_VERSION" ]; then
  echo "FAIL: infra/node-content/manifest.yaml names no k3sVersion such as v1.31.4+k3s1: no chart can be rendered" >&2
  exit 2
fi
RENDER_CLUSTER=(--kube-version "$KUBE_VERSION" --api-versions "gateway.networking.k8s.io/v1/GatewayClass,gateway.networking.k8s.io/v1/Gateway,gateway.networking.k8s.io/v1/HTTPRoute,gateway.networking.k8s.io/v1/GRPCRoute,gateway.networking.k8s.io/v1/TLSRoute,gateway.networking.k8s.io/v1/ReferenceGrant,gateway.networking.k8s.io/v1/BackendTLSPolicy")
render_status() { cat "$RENDER_STATUS_FILE" 2>/dev/null; }
dep_build() { ( cd "$1" && HELM_DEP_TIMEOUT="${DEP_TIMEOUT:-120s}" "${SELF_ROOT}/scripts/helm-dep.sh" build >/dev/null 2>&1 ); }
# add_dep_repos <dir>: one definition, shared with the release workflow's dependency build.
# shellcheck source=scripts/lib/helm-dep-repos.sh
. "${SELF_ROOT}/scripts/lib/helm-dep-repos.sh"
# pack_libs <dir>: package into charts/ each file:// dependency that charts/
# holds neither as <name>-*.tgz nor as <name>/Chart.yaml. A chart that vendors
# its upstream chart and takes a library by its path (bp-keycloak and
# platform/secrets-lib, SEC-221) has a charts/ that is not empty and still lacks
# the library; the source build packages it from its folder, and so does this.
pack_libs() {
  local dir="$1" name path
  while read -r name path; do
    { compgen -G "$dir/charts/$name-*.tgz" >/dev/null || [ -f "$dir/charts/$name/Chart.yaml" ]; } && continue
    helm package "$dir/$path" -d "$dir/charts" >/dev/null 2>&1 || return 1
  done < <(awk -v sq="'" '
    /^dependencies:/ { d = 1; next }
    !d || /^[ \t]*(#|$)/ { next }
    /^[^ -]/ { exit }
    { l = $0; sub(/ #.*/, "", l); lead = match(l, /[^ ]/) - 1
      if (l ~ /^ *- /) { if (ind == "") ind = lead; if (lead == ind) { if (r ~ /^file:\/\//) print n, substr(r, 8); n = ""; r = "" } sub(/- /, "", l) }
      sub(/^ */, "", l); v = l; sub(/^[^:]*: */, "", v); gsub(/"/, "", v); gsub(sq, "", v); sub(/ *$/, "", v)
      if (l ~ /^name:/) n = v; if (l ~ /^repository:/) r = v }
    END { if (r ~ /^file:\/\//) print n, substr(r, 8) }' "$dir/Chart.yaml")
}
render_chart() {
  local dir="$1" out rc=0
  printf 'ok' > "$RENDER_STATUS_FILE"
  if grep -q '^dependencies:' "$dir/Chart.yaml" 2>/dev/null \
     && ! ls "$dir"/charts/*.tgz >/dev/null 2>&1 && ! ls "$dir"/charts/*/Chart.yaml >/dev/null 2>&1; then
    # One fetch serves every set of values: what a fetch brings stays in charts/, and
    # one that failed is noted, so a second set does not wait for it again (SOV-638).
    if [ -n "${LIST_TMP:-}" ] && grep -qxF -- "$dir" "$LIST_TMP/depfail" 2>/dev/null; then
      printf 'depfail' > "$RENDER_STATUS_FILE"; return 0
    fi
    if ! dep_build "$dir" && ! { [ "${LIST_MODE:-0}" = "1" ] && add_dep_repos "$dir" && dep_build "$dir"; }; then
      [ -z "${LIST_TMP:-}" ] || printf '%s\n' "$dir" >> "$LIST_TMP/depfail"
      printf 'depfail' > "$RENDER_STATUS_FILE"; return 0
    fi
  fi
  if grep -q '^dependencies:' "$dir/Chart.yaml" 2>/dev/null && ! pack_libs "$dir"; then
    printf 'depfail' > "$RENDER_STATUS_FILE"; return 0
  fi
  if [ "$#" -ge 4 ]; then
    out="$(cd "$dir" && timeout "${RENDER_TIMEOUT:-45s}" helm template "$2" . --namespace "$3" -f "$4" \
      --api-versions postgresql.cnpg.io/v1 --api-versions cilium.io/v2 "${RENDER_CLUSTER[@]}" --skip-schema-validation 2>"${RENDER_STATUS_FILE}.err")" || rc=$?
    if [ "$rc" -ne 0 ]; then printf 'fail' > "$RENDER_STATUS_FILE"; return 0; fi
  else
    out="$( (cd "$dir" && timeout "${RENDER_TIMEOUT:-45s}" helm template guard . "${RENDER_CLUSTER[@]}" 2>/dev/null) || true )"
  fi
  [ -n "$out" ] || printf 'empty' > "$RENDER_STATUS_FILE"
  printf '%s' "$out"
}

# extract_install_images — stdin: rendered manifests; stdout: every INSTALL
# image ref, sorted unique. Hook-aware: images that appear ONLY in helm
# delete/rollback hook resources never run during a fresh-prov install, so they
# are dropped (e.g. sigstore policy-controller's cgr.dev leases-cleanup
# post-delete hook). `imageName:` is the CNPG Cluster CR's image field — the
# exact key the shared-pg/per-app postgres pulls come from (#6778), so it is
# read alongside `image:`. `extract_install_images packages` (the --list-images
# kit source) also reads the `spec.package` of a Crossplane Provider, Function
# or Configuration (pkg.crossplane.io): the package fetch bypasses containerd,
# but the provider's and function's Deployment runs that same ref as its
# container image, pulled by the kubelet through the node map.
extract_install_images() {
  awk -v pk="${1:-}" '
    function emit(  n, i, a) {
      if (doc=="" || doc ~ /helm\.sh\/hook"?:[[:space:]]*"?(pre-delete|post-delete|pre-rollback|post-rollback)/) return
      # system-upgrade-controller pulls a name-only Plan image at spec.version, "+" as "-".
      if (pv!="" && doc ~ /\napiVersion:[[:space:]]*"?upgrade\.cattle\.io\// && doc ~ /\nkind:[[:space:]]*"?Plan"?[[:space:]]*(\n|$)/) { n=split(docimgs,a,"\n"); docimgs=""; for (i=1;i<=n;i++) if (a[i]!="") docimgs=docimgs a[i] ((a[i] ~ /@/ || a[i] ~ /:[^\/]*$/) ? "" : ":" pv) "\n" }
      print docimgs
      if (pk!="" && doc ~ /\napiVersion:[[:space:]]*"?pkg\.crossplane\.io\// && doc ~ /\nkind:[[:space:]]*"?(Provider|Function|Configuration)"?[[:space:]]*(\n|$)/) print docpkgs
    }
    /^---/{ emit(); doc=""; docimgs=""; docpkgs=""; pv="" }
    { doc=doc "\n" $0 }
    /^  version:[[:space:]]*/{ pv=$0; sub(/^  version:[[:space:]]*"?/,"",pv); sub(/["[:space:]].*$/,"",pv); gsub(/\+/,"-",pv) }
    /^[[:space:]]*-?[[:space:]]*(image|imageName):[[:space:]]*/{
      line=$0; sub(/^[[:space:]]*-?[[:space:]]*(image|imageName):[[:space:]]*"?/,"",line); sub(/["[:space:]].*$/,"",line);
      if (line!="") docimgs=docimgs line "\n"
    }
    /^[[:space:]]+package:[[:space:]]*/{
      line=$0; sub(/^[[:space:]]+package:[[:space:]]*"?/,"",line); sub(/["[:space:]].*$/,"",line);
      if (line!="") docpkgs=docpkgs line "\n"
    }
    END{ emit() }
  ' | sed '/^$/d' | sort -u
}

# private_repo_list <dir>: a private copy of the helm repository list, so add_dep_repos never writes the host's.
private_repo_list() {
  local cfg="${HELM_REPOSITORY_CONFIG:-$(helm env HELM_REPOSITORY_CONFIG 2>/dev/null)}"
  if [ -n "$cfg" ] && [ -s "$cfg" ]; then cp "$cfg" "$1/repositories.yaml"; else printf 'apiVersion: ""\nrepositories: []\n' > "$1/repositories.yaml"; fi
  export HELM_REPOSITORY_CONFIG="$1/repositories.yaml"
}

# ─── --list-org-images — the Applications of a new Organization ───────────
#
# The platform installs them itself when an Organization is made, without an
# order: every name in initialApplications of ORG_APPS, each from the Blueprint
# bp-<name>. The catalogue pins the chart version of this tree, so the chart is
# rendered from its folder, at its defaults, as the release builder renders a
# chart that is no slot of the kit. A list that cannot be read, a name without a
# chart or a chart that does not render is exit 2: an image it hides is one no
# cut asks for, and the Pod of the first Organization is where it is missed.
if [ "${1:-}" = "--list-org-images" ]; then
  ORG_APPS="products/catalyst/bootstrap/api/internal/orgintake/initial_applications.go"
  ORG_TMP="$(mktemp -d)"; trap 'rm -rf "$ORG_TMP" "$RENDER_STATUS_FILE" "${RENDER_STATUS_FILE}.err"' EXIT
  mapfile -t apps < <(awk '/^var initialApplications = /{f=1; next} f && /^}/{exit} f{sub(/^[^{]*\{/, ""); print}' "$ORG_APPS" 2>/dev/null | grep -oE '"[a-z0-9-]+"' | tr -d '"' | sort -u)
  [ "${#apps[@]}" -gt 0 ] || { echo "FATAL: $ORG_APPS names no initial Application (var initialApplications)" >&2; exit 2; }
  private_repo_list "$ORG_TMP"
  printf '{}\n' > "$ORG_TMP/values.json"
  for app in "${apps[@]}"; do
    dir="$(grep -rl --include=Chart.yaml -E "^name: bp-${app}\$" platform products 2>/dev/null | head -1 | xargs -r dirname || true)"
    [ -n "$dir" ] || { echo "FATAL: no chart folder for the initial Application '$app' (bp-$app)" >&2; exit 2; }
    rendered="$(render_chart "$dir" "bp-$app" "org-fixture" "$ORG_TMP/values.json")"
    if [ "$(render_status)" != ok ]; then
      echo "FATAL: the chart of the initial Application '$app' does not render ($(render_status)): $(grep -v '^WARNING' "${RENDER_STATUS_FILE}.err" 2>/dev/null | head -1)" >&2; exit 2
    fi
    { extract_install_images <<<"$rendered"; handed_images <<<"$rendered"; } | sort -u | at="$dir/values.yaml" awk '{print ENVIRON["at"] "\t" $0}'
  done
  exit 0
fi

# ─── Enumerate the fresh-prov bootstrap-kit chart set (dynamic) ───────────
BK_DIR="clusters/_template/bootstrap-kit"
if [ ! -d "$BK_DIR" ]; then echo "FATAL: $BK_DIR not found — run from repo root." >&2; exit 2; fi

mapfile -t CHART_NAMES < <(
  grep -rhoE '^[[:space:]]+chart:[[:space:]]+bp-[a-z0-9-]+' "$BK_DIR"/*.yaml \
    | sed -E 's/^[[:space:]]+chart:[[:space:]]+//' | sort -u
)
if [ "${#CHART_NAMES[@]}" -eq 0 ]; then echo "FATAL: no 'chart: bp-*' refs under $BK_DIR" >&2; exit 2; fi

declare -A CHART_DIR=()
UNRESOLVED=()
for name in "${CHART_NAMES[@]}"; do
  dir="$(grep -rl --include=Chart.yaml -E "^name: ${name}\$" platform products 2>/dev/null | head -1 | xargs -r dirname)"
  if [ -n "$dir" ]; then CHART_DIR["$name"]="$dir"; else UNRESOLVED+=("$name"); fi
done
[ "${#UNRESOLVED[@]}" -gt 0 ] && echo "WARN: could not resolve a chart dir for: ${UNRESOLVED[*]}" >&2
echo "Fresh-prov bootstrap-kit chart set: ${#CHART_DIR[@]} charts resolved." >&2

# ─── --list-images — every HelmRelease the kit applies, rendered with the values the kit gives it ───
#
# A fresh install applies the files the kit's kustomization.yaml lists. Each
# HelmRelease of them is rendered the way Flux and helm-controller install it:
# the document (comments dropped) is substituted the way Flux's post-build step
# substitutes the kit (the model of scripts/check-kit-render-equivalence.sh,
# run by `tools/guards/cmd/image-path subst`), a suspended release is skipped
# (it installs nothing), and the chart is rendered with the release's name,
# target namespace and values (release_values below: a values document the kit
# itself carries in a ConfigMap is read, and a placeholder stands at the
# targetPath of each other entry that is not optional). So a chart that renders EMPTY at its defaults (a master gate the
# kit's values open: cert-manager, the Flux controllers, CNPG) and a component
# only a kit variable switches on (the continuum controller) are in the set.
# KIT_VALUE_SETS: the value sets, each a path under ROOT or several joined by
# "+" (later files win); the default is the single-region primary every kit
# check renders with (tests/fixtures/variables/today.env) and that file with each
# region of a two-region install laid over it (two-region-primary.env,
# two-region-secondary.env), its database pair on: each region renders only its
# own half of a pair, and the guard cnpg-backup judges both (SOV-688). The
# last set lays model-plane.env over the primary: the capabilities a creation
# may switch on, whose slots (09, 42, 81, 85) render their images only with their key.
# A release whose chart cannot be rendered leaves the list incomplete: exit 2.
# KIT_IMAGE_ORIGINS: a file that receives the same refs with the kit file whose
# release names each, "<file><TAB><ref>" (a caller that judges a ref names it).
if [ "$LIST_MODE" = "1" ]; then
  for t in helm yq jq; do
    command -v "$t" >/dev/null 2>&1 || { echo "FATAL: $t not on PATH — cannot render the image set." >&2; exit 2; }
  done
  LIST_TMP="$(mktemp -d)"; trap 'rm -rf "$LIST_TMP" "$RENDER_STATUS_FILE" "${RENDER_STATUS_FILE}.err"' EXIT
  if [ -z "${IMAGE_PATH_BIN:-}" ]; then
    IMAGE_PATH_BIN="$LIST_TMP/image-path"
    ( cd "$SELF_ROOT/tools/guards" && go build -o "$IMAGE_PATH_BIN" ./cmd/image-path ) \
      || { echo "FATAL: cannot build tools/guards/cmd/image-path (the substitution of the kit)" >&2; exit 2; }
  fi
  private_repo_list "$LIST_TMP"
  mapfile -t KIT_FILES < <(yq -r '.resources[]' "$BK_DIR/kustomization.yaml")
  [ "${#KIT_FILES[@]}" -gt 0 ] || { echo "FATAL: $BK_DIR/kustomization.yaml lists no resource" >&2; exit 2; }
  # The values of a release, in Flux's order: the whole values documents of
  # valuesFrom ($from, read by release_values), spec.values over them, plus a
  # placeholder string at the targetPath of each valuesFrom entry that is not
  # optional and that both leave unset. Such an entry is always in the cluster, or the release does not install, so a chart
  # may `required` it (the credentials of bp-huawei-cloud-controller, CLD-151);
  # its content is not here, and no image depends on it. A targetPath with an
  # index ([0]) is not modelled. tools/guards/internal/fluxvalues is the same rule.
  VALUES_FROM_PLACEHOLDERS='($from * (.spec.values // {})) as $v | reduce ((.spec.valuesFrom // [])[] | select((.targetPath // "") | test("^[A-Za-z0-9_-]+([.][A-Za-z0-9_-]+)*$")) | select((.optional // false) | not)) as $f ($v; ($f.targetPath | split(".")) as $p | if (try getpath($p) catch true) == null then setpath($p; "valuesFrom \($f.kind)/\($f.name) \($f.valuesKey // "values.yaml")") else . end)'
  # release_values <HelmRelease json>: its values on stdout. An entry of
  # valuesFrom without targetPath is a whole values document, and it can switch
  # components on: the storefront of slot 13 is on only by one. So it is read
  # from the ConfigMaps the kit applies ($LIST_TMP/cm.jsonl). One the kit does
  # not carry is left out when it is optional (a fresh install has none); when it
  # is required the values are not known and the release fails (1, the reason on
  # stderr), because a component it switches on would vanish from the list.
  release_values() {
    local hr="$1" ns kind name key optional text doc from='{}'
    ns="$(jq -r '.metadata.namespace // "default"' <<<"$hr")"
    while IFS=$'\t' read -r kind name key optional; do
      text="$(jq -rs --arg kind "$kind" --arg ns "$ns" --arg name "$name" --arg key "$key" \
        'map(select(.kind == $kind and (.metadata.namespace // "default") == $ns and .metadata.name == $name)) | last | .data[$key] // empty' "$LIST_TMP/cm.jsonl")"
      if [ -z "$text" ]; then
        [ "$optional" = "true" ] && continue
        echo "its values document $kind/$name $key is required and no file of the kit carries it, so what it switches on is not known" >&2; return 1
      fi
      if ! doc="$(yq -o=json -I=0 '.' <<<"$text" 2>/dev/null)" || ! from="$(jq -c --argjson doc "$doc" '. * ($doc // {})' <<<"$from" 2>/dev/null)"; then
        echo "its values document $kind/$name $key is not a YAML map" >&2; return 1
      fi
    done < <(jq -r '(.spec.valuesFrom // [])[] | select((.targetPath // "") == "") | [.kind, .name, .valuesKey // "values.yaml", (.optional // false | tostring)] | @tsv' <<<"$hr")
    jq --argjson from "$from" "$VALUES_FROM_PLACEHOLDERS" <<<"$hr"
  }
  declare -A RENDERED_KEY=()
  LIST_EMPTY=(); LIST_FAILED=(); LIST_RENDERED=0; LIST_SUSPENDED=0; LIST_RELEASES=0
  : > "$LIST_TMP/images"; : > "${KIT_IMAGE_ORIGINS:=$LIST_TMP/origins.tsv}"
  # The default is held by the self-test of check-mothership-proxy-image-path.sh
  # (a fixture component only the overlay switches on must be in the list).
  for set in ${KIT_VALUE_SETS:-tests/fixtures/variables/today.env tests/fixtures/variables/today.env+tests/fixtures/variables/two-region-primary.env tests/fixtures/variables/today.env+tests/fixtures/variables/two-region-secondary.env tests/fixtures/variables/today.env+tests/fixtures/variables/model-plane.env}; do
    vargs=()
    IFS='+' read -r -a parts <<< "$set"
    for p in "${parts[@]}"; do
      [ -s "$p" ] || { echo "FATAL: the value file $p does not exist under $(pwd)" >&2; exit 2; }
      vargs+=(-vars "$p")
    done
    # CLD-144: and the release parts that the overlay of the set's provider pack
    # lists (PROVIDER_OVERLAY_PATH), which provider-pack applies on that cloud.
    files=("${KIT_FILES[@]}")
    ov="$(sed -n 's/^PROVIDER_OVERLAY_PATH=//p' "${parts[@]}" | tail -n 1)"
    [ -z "$ov" ] || mapfile -t -O "${#files[@]}" files < <(yq -r '.resources[] | select(test("^[.][.]/[.][.]/bootstrap-kit/[^/]+$")) | sub("^[.][.]/[.][.]/bootstrap-kit/"; "")' "${ov#./}/kustomization.yaml")
    # The ConfigMaps of the set's files, substituted like the releases.
    : > "$LIST_TMP/cm.jsonl"
    for f in "${files[@]}"; do
      [ -f "$BK_DIR/$f" ] && grep -q '^kind: ConfigMap' "$BK_DIR/$f" || continue
      if ! yq 'select(.kind == "ConfigMap") | ... comments=""' "$BK_DIR/$f" > "$LIST_TMP/cm.yaml" 2>/dev/null \
        || ! "$IMAGE_PATH_BIN" subst "${vargs[@]}" < "$LIST_TMP/cm.yaml" > "$LIST_TMP/cm.sub.yaml" 2>/dev/null \
        || ! yq -o=json -I=0 '.' "$LIST_TMP/cm.sub.yaml" >> "$LIST_TMP/cm.jsonl" 2>/dev/null; then
        LIST_FAILED+=("$f: its ConfigMaps cannot be read with $set")
      fi
    done
    for f in "${files[@]}"; do
      # An entry that is not a file of the kit (a folder, a remote) applies
      # what this list does not read: it fails the source, never vanishes.
      if [ ! -f "$BK_DIR/$f" ]; then LIST_FAILED+=("$f: not a file of the kit (a folder or a remote is not read here, so its images would be missing)"); continue; fi
      if ! yq 'select(.kind == "HelmRelease") | ... comments=""' "$BK_DIR/$f" > "$LIST_TMP/hr.yaml" 2>/dev/null; then
        LIST_FAILED+=("$f: does not parse"); continue
      fi
      [ -s "$LIST_TMP/hr.yaml" ] || continue
      if ! "$IMAGE_PATH_BIN" subst "${vargs[@]}" < "$LIST_TMP/hr.yaml" > "$LIST_TMP/hr.sub.yaml" 2> "$LIST_TMP/subst.err"; then
        LIST_FAILED+=("$f: $(head -1 "$LIST_TMP/subst.err")"); continue
      fi
      if ! yq -o=json -I=0 '.' "$LIST_TMP/hr.sub.yaml" > "$LIST_TMP/hr.jsonl" 2>/dev/null; then
        LIST_FAILED+=("$f: not YAML after the substitution of $set"); continue
      fi
      while IFS= read -r hr; do
        [ -n "$hr" ] && [ "$hr" != "null" ] || continue
        LIST_RELEASES=$((LIST_RELEASES+1))
        if [ "$(jq -r '.spec.suspend // false | tostring' <<<"$hr")" = "true" ]; then LIST_SUSPENDED=$((LIST_SUSPENDED+1)); continue; fi
        chart="$(jq -r '.spec.chart.spec.chart // empty' <<<"$hr")"
        ns="$(jq -r '.spec.targetNamespace // .metadata.namespace // "default"' <<<"$hr")"
        release="$(jq -r 'if .spec.releaseName then .spec.releaseName elif .spec.targetNamespace then .spec.targetNamespace + "-" + .metadata.name else .metadata.name end' <<<"$hr")"
        if ! release_values "$hr" > "$LIST_TMP/values.json" 2> "$LIST_TMP/values.err"; then
          LIST_FAILED+=("$f: $chart ($set): $(head -1 "$LIST_TMP/values.err")"); continue
        fi
        dir="${CHART_DIR[$chart]:-}"
        if [ -z "$dir" ]; then LIST_FAILED+=("$f: no chart folder for '$chart'"); continue; fi
        key="$chart $release $ns $(sha256sum < "$LIST_TMP/values.json" | cut -c1-16)"
        [ -z "${RENDERED_KEY[$key]:-}" ] || continue
        RENDERED_KEY[$key]=1
        rendered="$(render_chart "$dir" "$release" "$ns" "$LIST_TMP/values.json")"
        case "$(render_status)" in
          depfail) LIST_FAILED+=("$chart: its dependencies could not be built"); continue ;;
          fail)    LIST_FAILED+=("$chart ($set): $(grep -v '^WARNING' "${RENDER_STATUS_FILE}.err" | head -1)"); continue ;;
          empty)   LIST_EMPTY+=("$chart"); continue ;;
        esac
        LIST_RENDERED=$((LIST_RENDERED+1))
        if [ -n "${KIT_RENDER_DIR:-}" ] && ! yq -o=json -I=0 '.' <<<"$rendered" > "$KIT_RENDER_DIR/$LIST_RENDERED.$chart.$ns.jsonl"; then
          LIST_FAILED+=("$chart ($set): its render is not YAML, so it cannot be written to KIT_RENDER_DIR"); continue
        fi
        printf '%s\n' "$rendered" | extract_install_images packages > "$LIST_TMP/release-images"
        if [[ "$rendered" == *ghcr.io/openova-io/openova/* ]] && ! handed_images <<<"$rendered" >> "$LIST_TMP/release-images"; then
          LIST_FAILED+=("$chart ($set): the images it hands to its programs cannot be read"); continue
        fi
        cat "$LIST_TMP/release-images" >> "$LIST_TMP/images"
        at="$BK_DIR/$f" awk '{print ENVIRON["at"] "\t" $0}' "$LIST_TMP/release-images" >> "$KIT_IMAGE_ORIGINS"
      done < "$LIST_TMP/hr.jsonl"
    done
  done
  echo "Rendered ${LIST_RENDERED} release render(s) of ${LIST_RELEASES} HelmRelease document(s) the kit applies (${LIST_SUSPENDED} suspended, installing nothing)." >&2
  [ "${#LIST_EMPTY[@]}" -gt 0 ] && echo "NOTE: ${#LIST_EMPTY[@]} render(s) are EMPTY with the kit's values (switched off there): $(printf '%s\n' "${LIST_EMPTY[@]}" | sort -u | tr '\n' ' ')" >&2
  if [ "${#LIST_FAILED[@]}" -gt 0 ]; then
    echo "FATAL: ${#LIST_FAILED[@]} release(s) of the kit could not be rendered, so their images are not in the set (a list that misses them is not the list):" >&2
    printf '  %s\n' "${LIST_FAILED[@]}" >&2
    exit 2
  fi
  n="$(sort -u "$LIST_TMP/images" | sed '/^$/d' | wc -l)"
  echo "Emitted ${n} unique install image ref(s)." >&2
  [ "$n" -gt 0 ] || { echo "FATAL: zero image refs rendered — a list that is empty is not a clean list." >&2; exit 2; }
  sort -u "$LIST_TMP/images" | sed '/^$/d'
  exit 0
fi

# ─── Phase 1 — static source scan (authoritative, network-free) ───────────
echo ""
echo "== Phase 1: static bootstrap-kit image-registry source scan =="
for name in "${!CHART_DIR[@]}"; do
  dir="${CHART_DIR[$name]}"
  while IFS= read -r hit; do
    [ -n "$hit" ] || continue
    file="${hit%%:*}"; rest="${hit#*:}"; lineno="${rest%%:*}"; content="${rest#*:}"
    key="$(printf '%s' "$content" | sed -E 's/^[[:space:]]*-?[[:space:]]*([a-zA-Z]+):.*/\1/')"
    ref="$(printf '%s' "$content" | sed -E 's/^[[:space:]]*-?[[:space:]]*(image|repository|registry):[[:space:]]*"?//; s/["'\''[:space:]].*$//')"
    [ -n "$ref" ] || continue
    is_reg=0; [ "$key" = "registry" ] && is_reg=1
    if ref_is_hostage "$ref" "$is_reg"; then
      fail "${file}:${lineno} pins image host '${ref}' (chart ${name}) — the fresh-prov node registry mirror has no working Harbor proxy for it, so Phase-1 pulls it DIRECT (hostage to that registry's uptime, the hw279 class #5281). Route it through an EXISTING proxy (e.g. harbor.openova.io/proxy-dockerhub/... , same pattern as PR #5282) or add a documented allowlist entry in scripts/check-freshprov-image-registry.sh."
    fi
  done < <(
    grep -rnE '^[[:space:]]*-?[[:space:]]*(image|repository|registry):[[:space:]]*"?[a-z0-9.-]+\.(io|com|aws|dev|net|org)/?' \
      "$dir" --include='*.yaml' --include='*.yml' --include='*.tpl' 2>/dev/null \
      | grep -vE '/charts/[^/]+/' | grep -vE '/tests/'
  )
done
[ "$EXIT" -eq 0 ] && echo "OK — every bootstrap-kit chart's own image pins resolve to a mirror-served proxy."

# ─── Phase 2 — rendered subchart-wrapping charts (best-effort, hook-aware) ─
echo ""
echo "== Phase 2: rendered subchart-wrapping bootstrap-kit chart scan =="
if [ "${RENDER_SWEEP:-1}" = "0" ]; then
  echo "SKIP — RENDER_SWEEP=0 (Phase 1 already covered chart sources)."
elif ! command -v helm >/dev/null 2>&1; then
  echo "WARN: helm not on PATH — skipping the render phase (Phase 1 covers sources)."
else
  SKIPPED=(); RENDERED=0
  for name in "${!CHART_DIR[@]}"; do
    dir="${CHART_DIR[$name]}"
    grep -q '^dependencies:' "$dir/Chart.yaml" 2>/dev/null || continue
    rendered="$(render_chart "$dir")"
    if [ -z "$rendered" ]; then SKIPPED+=("$name ($(render_status))"); continue; fi
    RENDERED=$((RENDERED+1))
    # Hook-aware extraction (delete/rollback hook images dropped) — shared
    # with --list-images via extract_install_images.
    while IFS= read -r ref; do
      [ -n "$ref" ] || continue
      if ref_is_hostage "$ref"; then
        fail "chart ${name} (${dir}) RENDERS install image '${ref}' on a host the fresh-prov node mirror has no working Harbor proxy for — Phase-1 pulls it DIRECT (the hw279 crossplane class, #5281). Route it through an EXISTING proxy (e.g. harbor.openova.io/proxy-dockerhub/... ) or add a documented allowlist entry."
      fi
    done < <(printf '%s\n' "$rendered" | extract_install_images)
  done
  echo "Rendered ${RENDERED} subchart-wrapping bootstrap chart(s)."
  [ "${#SKIPPED[@]}" -gt 0 ] && echo "WARN: render-skipped (Phase 1 still covers their own sources): ${SKIPPED[*]}" >&2
  [ "$EXIT" -eq 0 ] && echo "OK — every rendered install image resolves to a mirror-served proxy."
fi

echo ""
if [ "${EXIT}" -ne 0 ]; then
  echo "───────────────────────────────────────────────────────────────" >&2
  echo "A fresh Sovereign's Phase-1 images must resolve to a mothership" >&2
  echo "Harbor proxy the node registry mirror actually serves (docker.io/" >&2
  echo "quay.io/gcr.io/registry.k8s.io/ghcr.io -> proxy-dockerhub/quay/gcr/" >&2
  echo "k8s/ghcr), or carry an explicit harbor.openova.io/proxy-*/ route." >&2
  echo "A host with NO working node-mirror proxy (mirror.gcr.io, cgr.dev," >&2
  echo "xpkg.upbound.io [proxy-xpkg missing], public.ecr.aws [proxy-ecr" >&2
  echo "missing], nvcr.io, …) makes fresh-prov convergence hostage to that" >&2
  echo "registry's uptime — the hw279 xpkg.upbound.io 503 that wedged" >&2
  echo "crossplane-system (#5281). Route it through an EXISTING proxy (same" >&2
  echo "pattern as PR #5282: pick a registry that publishes the identical" >&2
  echo "image AND has a live mothership proxy-<x> project), or add a" >&2
  echo "DOCUMENTED allowlist entry in scripts/check-freshprov-image-registry.sh." >&2
  echo "───────────────────────────────────────────────────────────────" >&2
  exit 1
fi
echo "OK: every fresh-prov bootstrap-kit image resolves to a mirror-served Harbor proxy (#5281)."
exit 0
