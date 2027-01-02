#!/usr/bin/env bash
# check-mothership-proxy-image-path.sh — prov pre-flight check 7 (#6778):
# every image a fresh Sovereign pulls before its cutover must be pullable,
# whole, along the path a node pulls it, with the credential a node is given,
# BEFORE a fire. GET and HEAD only, never a push, a delete or a cluster write;
# but the fill's GET of a proxied blob (step 4) makes the origin store it.
#
# ─── THE FAILURE CLASSES THIS GUARDS AGAINST ──────────────────────────────
#
# 2026-09-01: the parent's registry blob store was wiped by hand. The proxy
# cache kept its MANIFEST rows, so a health endpoint, a `/v2/` ping and a GET of
# a tag's index all answered 200 while the index's linux/amd64 CHILD manifest
# was gone; hw306 and hw307 were fired into it (every shared-pg initdb Pod in
# ImagePullBackOff, Phase 1 timed out, #6778 #6795).
# 2026-11-20: release candidate rc/20261120T073828Z-11731a9. This check said
# `IMAGE-PATH PASS 93` while a fresh install would have failed:
#   - its list missed at least 36 images the install pulls (raw manifests of
#     clusters/_template such as the Job of slot 12b, whose tag is a
#     Kustomization `images: newTag`; components only kit variables switch on,
#     the continuum controller; 18 charts that render EMPTY at their defaults;
#     k3s's own images);
#   - it read no layer, and read anonymously because its default robot account
#     was refused; the origin answered 200 for an index whose linux/amd64 child
#     was `manifest unknown` (25 repositories), and HEAD 404 for blobs it had
#     not cached yet;
#   - continuum-controller:920753e and sovereign-ops:fe65309 were absent from
#     the origin's hosted project.
# Since SOV-132 every node pulls EVERY image through the origin (its proxy
# projects for upstream images, its hosted project `openova-io` for
# ghcr.io/openova-io/openova/*) with --disable-default-registry-endpoint:
# there is no public fallback, so what the origin cannot serve, no node pulls.
#
# ─── CONTRACT ─────────────────────────────────────────────────────────────
#
#   1. The image list is BUILT FROM WHAT A FRESH INSTALL APPLIES, never a hand
#      list. Four sources, each counted; a source that yields no image FAILS
#      (exit 2), because a list that lost a source is not the list. An image
#      is an `image:` or `imageName:` value, or the `spec.package` of a
#      Crossplane Provider, Function or Configuration (pkg.crossplane.io): the
#      package fetch bypasses containerd, but the provider's and function's
#      Deployment runs that same ref as its container image, which the kubelet
#      pulls through the node map. So is a first-party image that a manifest of
#      kit or raw hands to a program in an argument or an environment variable:
#      the image of the Jobs and Pods a controller starts
#      (check-freshprov-image-registry.sh, handed_images). The sources:
#        kit     every HelmRelease of clusters/_template/bootstrap-kit (the
#                files its kustomization.yaml lists), rendered with the values
#                the kit gives it: `check-freshprov-image-registry.sh
#                --list-images`, the one renderer (see its block for the value
#                sets and the Flux substitution);
#        raw     every manifest under clusters/_template that a Flux
#                Kustomization applies (the folders a `path:
#                ./clusters/_template/<folder>` names, HelmReleases excluded:
#                they are the kit), with the `images:` overrides of the
#                Kustomization that applies the folder (spec.images of a Flux
#                Kustomization, images of a kustomization.yaml);
#        k3s     the images k3s itself pulls: the release's k3s-images.txt,
#                pinned in infra/providers/_shared/k3s-images/<version>.txt for
#                the default of variable k3s_version of the huawei module;
#        org     the first-party images of the Applications the platform itself
#                installs in every new Organization (initialApplications of
#                products/catalyst/bootstrap/api/internal/orgintake): the agent
#                workspace among them. Nobody orders them, so an image the
#                origin lacks is an Organization that does not start;
#        phase0  what cloud-init pulls before Flux: the cilium chart version
#                it installs (infra/providers/_shared/cloudinit-control-plane.tftpl).
#      An image above the size limit of core/controllers/pkg/release/ondemand.tsv
#      is in no list, also not in one given with --images, and is named: the
#      parent registry does not carry it, an installation fetches it at its origin.
#      A line of a source that is not an image reference FAILS the list (exit 2)
#      and is named with its source and file: a list that holds a non-image is
#      not the list. It is read after the `images:` overrides, so an image whose
#      tag comes from an override is a reference.
#      `--list-only` prints the list (`--first-party`: only the images
#      of ghcr.io/openova-io/: the node takes those under openova/ from the
#      hosted project and every other one from the pull-through project
#      proxy-ghcr, which a chart may also name itself). The same list feeds .github/workflows/warmup-bastion-harbor.yaml
#      and check 5 of scripts/check-train-coherent.sh.
#   2. Each ref is resolved THE WAY THE NODE RESOLVES IT, from the node registry
#      map /etc/rancher/k3s/registries.yaml. Each provider module builds that map
#      from the installation's variables document (`registry_mirror_yaml_<provider>`
#      in infra/providers/<provider>/main.tf, the rule of
#      upstream.Variables.RegistriesYAML), so this check builds the same map the
#      same way (node_map below): the document is `.variables` of HW_TFVARS, the
#      hosted rewrites are the module's `node_registry_hosted_rewrites`
#      (MIRROR_TF). Every entry lists the origin first and the Sovereign's own
#      registry last; before the fire that registry does not exist, so the node
#      pulls through the origin (SOV-654). A host no mirror of the map serves has no path.
#   3. The credential is the one the node is given: the login of the `configs`
#      of that map, `robot$openova-bot` (read from MIRROR_TF; HARBOR_ROBOT_USER
#      overrides it) with HARBOR_ROBOT_TOKEN from the environment, else the
#      `.harbor_robot_token` of HW_TFVARS. Without it the check refuses to run
#      (exit 2): an anonymous read is not what a node does. As on a node it is
#      sent only to the parent's addresses: the endpoints of the names the map
#      rewrites into a project of the origin, and the origin itself. A name that
#      keeps its own registry is read without a login.
#   4. Per image (tools/guards/cmd/image-path probe): the manifest of the tag,
#      the linux/amd64 child, then the config AND every layer by HEAD.
#        - a blob of a PROXY project that answers 404 is "not cached yet". Two
#          things fill it, and both start at once: the origin pulls a proxied
#          image's blobs by itself some minutes after its manifest was asked
#          for, so the manifest is asked for once more; and each missing blob
#          is asked for by GET at the origin registry
#          itself (ORIGIN_REGISTRY_URL, default https://harbor.openova.io, the
#          same variable as check 5 of check-train-coherent.sh; the same proxy
#          project, the node's login; a pull, never a push): the origin stores
#          a proxied blob only on a GET of it, and the relay in front of it
#          asks by HEAD first, so no wait fills it (20 Nov 2026: eight blobs
#          of 67-351 bytes of two cilium images, warmed by hand). NOT the
#          document's ORIGIN_REGISTRY_SCHEME://ORIGIN_REGISTRY_HOST: on every
#          fresh install that is ghcr.io, a registry the origin proxies; the
#          probe refuses such an origin (exit 2), since the GET carries the
#          node's credential. Smallest first, at most PROBE_FILL_MAX_BYTES
#          (16 MiB) a run. Then the blobs are read again at once and every
#          PROBE_FILL_EVERY until PROBE_FILL_WAIT (default 10m) has passed:
#          that wait is for a blob over the bound, which only the origin's own
#          pull can fill, and for one a GET did not settle. The run lists each
#          object found missing, which way it was filled and after how long;
#          still missing then is NEVER FILLED. Left unfilled by design, and
#          the run says so in its last lines: a blob over the bound that only
#          a GET fills (NEVER FILLED, the line names it and the bound: GET it
#          at the origin by hand, or raise PROBE_FILL_MAX_BYTES), and every
#          image the list does not hold (never probed: this check passes, and
#          at the fire its Pod stays in ImagePullBackOff when one of its blobs
#          is one only a GET fills);
#        - a blob the cache does not hold yet is answered only when the cache has
#          fetched it whole: minutes for a large layer. That request is HELD, never
#          cut and sent again (a cut can throw the fetch away), up to
#          PROBE_FILL_WAIT an image; the PASS line then says "was still filling".
#          A blob that answered 404 is then read again for up to once more that
#          time. No answer by then is STILL FILLING, which is not the same as not
#          served: the line names a blob that answered 404, or says that nothing
#          is known to be missing; run the check again. After the first
#          such image the others wait only PROBE_TIMEOUT, so a cache that answers
#          nobody ends the run instead of holding it for hours. A registry that
#          cannot be reached, and one that answers "not there", are named at once;
#        - an index served with its linux/amd64 child unknown is a DAMAGED CACHE
#          ENTRY, the repository named. Only a registry-side repair helps
#          (story SOV-162); this check deletes nothing;
#        - a first-party image (the hosted project) whose tag or blob is absent
#          is MISSING AT THE ORIGIN.
#   5. Summary line (paste it into the train manifest):
#          IMAGE-PATH PASS <n> images resolved through the origin (index+child+config+layers)
#          IMAGE-PATH FAIL <k>/<n>: <first 5 failures>
#
# ─── USAGE ────────────────────────────────────────────────────────────────
#   HW_TFVARS=<tofu.auto.tfvars.json> [HARBOR_ROBOT_TOKEN=...] scripts/check-mothership-proxy-image-path.sh
#   scripts/check-mothership-proxy-image-path.sh --images <file>      # a targeted list (still needs HW_TFVARS)
#   scripts/check-mothership-proxy-image-path.sh --list-only [--first-party] [--root <dir>] [--sources "kit raw org k3s phase0"]
#   scripts/check-mothership-proxy-image-path.sh --release <candidate id> [--list-only] [--root <dir>]
#                                                                     # the list signed with that candidate
#   scripts/check-mothership-proxy-image-path.sh --list-only --release-list <candidate id> [--root <dir>]
#                                                                     # the list as the release train signs it
#   HARBOR_ROBOT_TOKEN=... scripts/check-mothership-proxy-image-path.sh --fill --release <candidate id> --root <dir>
#                                                                     # no installation yet: see --fill below
#   scripts/check-mothership-proxy-image-path.sh --resolve <ref>      # the node's resolution of one ref
#   scripts/check-mothership-proxy-image-path.sh --self-test          # stand-in registry and a fixture kit
# Needs bash, jq, yq (v4), helm and Go (the list and the probe), curl (self-test).
# Env: PROBE_PARALLEL (4), PROBE_TIMEOUT (25s: an answer later than this was a fill), PROBE_FILL_WAIT (10m),
#      PROBE_FILL_EVERY (20s), PROBE_FILL_MAX_BYTES (16777216),
#      ORIGIN_REGISTRY_URL (https://harbor.openova.io),
#      MIRROR_TF, CLOUDINIT, HARBOR_ROBOT_USER,
#      KIT_VALUE_SETS (see check-freshprov-image-registry.sh);
#      with --release: RELEASE_ORIGIN (ghcr.io), RELEASE_CANDIDATES
#      (openova-io/release-candidates), ORAS and COSIGN (the programs, else PATH).
# --release (SOV-638): the train builds the list of a candidate once and signs it
# with the release key (tools/guards/cmd/release-publish, stage and images); this
# reads it instead of building it anew. It must verify with
# keys/release-cosign.pub, be the list of that candidate, and name the commit
# that --root stands on. A list that does not is refused (exit 2) and never
# replaced by one built here. A candidate staged before the train wrote lists has
# none: the run says so and builds the list, from a tree of that candidate alone.
# --fill (SOV-639): the same walk before any installation exists, run by
# release-fill.yaml. Asking the cache for a layer is what fills it, so a
# release that was walked once lies ready for the first create. The address is the
# one the tree of --root gives a new installation (projectRegistry of its
# provider's adapter; a tree without one: legacyOriginRegistry, the parent's
# public name); the variables document is the one of the module's test with that
# address in it. A name without a proxy at the parent keeps its own registry.
# The login is the pull-only one of a node; any other user name is refused (exit
# 2), so that a robot that may push never travels this way.
# Exit: 0 every image resolved whole; 1 at least one failed; 2 nothing could be
#       judged (no credential, no variables document, a source without image
#       or with a line that is none, a list that could not be built).
# Credentials are NEVER printed. Refs #6778 #6795.

set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
PROBE_PARALLEL="${PROBE_PARALLEL:-4}"
PROBE_TIMEOUT="${PROBE_TIMEOUT:-25s}"
PROBE_FILL_WAIT="${PROBE_FILL_WAIT:-10m}"
PROBE_FILL_EVERY="${PROBE_FILL_EVERY:-20s}"
PROBE_FILL_MAX_BYTES="${PROBE_FILL_MAX_BYTES:-16777216}"
MIRROR_TF="${MIRROR_TF:-${REPO_ROOT}/infra/providers/huawei/main.tf}"
MODULE_REL="$(dirname "${MIRROR_TF#"${REPO_ROOT}"/}")"   # the module folder, under the repository root
CACHE_SOURCE="products/catalyst/bootstrap/api/internal/providers/$(basename "$(dirname "$MIRROR_TF")")/origin_registry.go"
PARENT_SOURCE="products/catalyst/bootstrap/api/internal/provisioner/provisioner.go"
# shellcheck source=scripts/lib/image-origin.sh
. "${SCRIPT_DIR}/lib/image-origin.sh"
FIRST_PARTY_RE='^(ghcr\.io|[a-z0-9.-]+/proxy-ghcr)/openova-io/'
# An image reference: [host[:port]/]path[:tag][@sha256:digest]. Each part of the
# path starts and ends with a letter or a digit, so a YAML document separator,
# a flow collection or an unfilled placeholder is none.
IMAGE_REF_RE='^([A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?(:[0-9]+)?/)?[a-z0-9]+([._-]+[a-z0-9]+)*(/[a-z0-9]+([._-]+[a-z0-9]+)*)*(:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?(@sha256:[0-9a-f]{64})?$'

IMAGES_FILE=""; MODE="probe"; RESOLVE_REF=""; FIRST_PARTY=0; FILL=0; LIST_ROOT="$REPO_ROOT"
LIST_SOURCES="kit raw org k3s phase0"; RELEASE=""; RELEASE_LIST=""
while [ $# -gt 0 ]; do
  case "$1" in
    --images) IMAGES_FILE="${2:?--images needs a file}"; shift 2 ;;
    --parallel) PROBE_PARALLEL="${2:?--parallel needs N}"; shift 2 ;;
    --list-only) MODE="list"; shift ;;
    --first-party) FIRST_PARTY=1; shift ;;
    --fill) FILL=1; shift ;;
    --root) LIST_ROOT="$(cd "${2:?--root needs a folder}" && pwd)" || exit 2; shift 2 ;;
    --sources) LIST_SOURCES="${2:?--sources needs a list}"; shift 2 ;;
    --release) RELEASE="${2:?--release needs a candidate id}"; shift 2 ;;
    --release-list) RELEASE_LIST="${2:?--release-list needs a candidate id}"; shift 2 ;;
    --resolve) MODE="resolve"; RESOLVE_REF="${2:?--resolve needs an image ref}"; shift 2 ;;
    --self-test) MODE="self-test"; shift ;;
    -h|--help) sed -n '2,100p' "$0"; exit 0 ;;
    *) echo "usage error: unknown argument '$1' (see --help)" >&2; exit 2 ;;
  esac
done
# The list of a release is whole: no option that reduces or replaces it goes with it.
if [ -n "${RELEASE}${RELEASE_LIST}" ]; then
  if { [ -n "$RELEASE" ] && [ -n "$RELEASE_LIST" ]; } || { [ -n "$RELEASE_LIST" ] && [ "$MODE" != "list" ]; } \
     || { [ "$MODE" != "list" ] && [ "$MODE" != "probe" ]; } \
     || [ -n "$IMAGES_FILE" ] || [ "$FIRST_PARTY" = "1" ] || [ "$LIST_SOURCES" != "kit raw org k3s phase0" ] || [ -n "${KIT_VALUE_SETS:-}" ]; then
    echo "usage error: --release goes with --list-only and --root alone, --release-list with --list-only (not with --images, --sources, --first-party or KIT_VALUE_SETS: the list of a release is whole)" >&2; exit 2
  fi
fi
CLOUDINIT="${CLOUDINIT:-${LIST_ROOT}/infra/providers/_shared/cloudinit-control-plane.tftpl}"
VALUE_SETS="${KIT_VALUE_SETS:-tests/fixtures/variables/today.env tests/fixtures/variables/today.env+tests/fixtures/variables/two-region-secondary.env tests/fixtures/variables/today.env+tests/fixtures/variables/model-plane.env}"

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

# ─── The registry half, in Go (tools/guards/cmd/image-path) ───────────────
TOOL="${WORK}/image-path"
if ! ( cd "${REPO_ROOT}/tools/guards" && go build -o "$TOOL" ./cmd/image-path ) >"${WORK}/build.log" 2>&1; then
  echo "IMAGE-PATH FAIL 0/0: cannot build tools/guards/cmd/image-path (needs Go):"; sed 's/^/  /' "${WORK}/build.log"
  exit 2
fi

# ─── The node registry map, built the way the provider modules build it ───
# SOV-132: `registry_mirror_yaml_<provider>` of infra/providers/<provider>/
# main.tf is built from the variables document by the rule of
# upstream.Variables.RegistriesYAML. NODE_MAP_JQ is that rule for `mirrors`:
# each proxy name N with project path P lists (while SOVEREIGN_CONSUME is
# origin) ORIGIN_PROXY_ENDPOINTS_JSON[N] or the default origin, then the local
# registry, with the module's hosted rewrite of N, else "(.*)" -> "P/$1" when P
# is not empty; then LOCAL_REGISTRY_HOST (local only), ORIGIN_REGISTRY_HOST
# (origin, local; only while origin and when it is not a proxy name) and "*"
# (local only). With $prefire "1" the local registry, which the fire creates,
# is dropped from every entry: what is left is what a node can pull through
# before the fire.
NODE_MAP_JQ='. as $d
  | ("https://" + $d.LOCAL_REGISTRY_HOST) as $local
  | ($d.SOVEREIGN_CONSUME == "origin") as $on
  | ($d.REGISTRY_PROXY_PROJECTS_JSON | fromjson) as $projects
  | ($d.ORIGIN_PROXY_ENDPOINTS_JSON | fromjson) as $origins
  | ($d.ORIGIN_REGISTRY_SCHEME + "://" + $d.ORIGIN_REGISTRY_HOST) as $origin
  | (($projects | to_entries | map(.key as $n | .value as $p | {($n): (
        {endpoint: ((if $on then [($origins[$n] // "") | if . == "" then $origin else . end] else [] end) + [$local])}
        + (if ($hosted | has($n)) then {rewrite: $hosted[$n]} elif $p != "" then {rewrite: {"(.*)": ($p + "/$1")}} else {} end))})
      | add) // {})
    + {($d.LOCAL_REGISTRY_HOST): {endpoint: [$local]}}
    + (if $on and (($projects | has($d.ORIGIN_REGISTRY_HOST)) | not) then {($d.ORIGIN_REGISTRY_HOST): {endpoint: [$origin, $local]}} else {} end)
    + {"*": {endpoint: [$local]}}
  | if $prefire == "1" then map_values(.endpoint |= map(select(. != $local))) else . end'

# hosted_rewrites <main.tf> — the module's `node_registry_hosted_rewrites` as JSON.
hosted_rewrites() {
  grep -q -E '^  node_registry_hosted_rewrites = \{' "$1" \
    || { echo "no node_registry_hosted_rewrites in $1: that module builds no node registry map" >&2; return 2; }
  awk '/^  node_registry_hosted_rewrites = \{$/ {r = 1; next}
       r && /^  \}$/ {exit}
       r && /^    "[^"]*" = \{$/ {h = $1; next}
       r && /^      "/ {s = $0; sub(/^ +/, "", s); i = index(s, "\" "); v = substr(s, i + 1); sub(/^ *= */, "", v); print "[" h "," substr(s, 1, i) "," v "]"}' "$1" \
    | jq -s -e 'reduce .[] as $x ({}; .[$x[0]][$x[1]] = $x[2])'
}

# fill_document <document.json> <address> — the document of a new installation
# whose machines pull through the cache at <address>.
fill_document() {
  jq -e --arg a "$2" '(.ORIGIN_PROXY_ENDPOINTS_JSON | fromjson) as $e | ($e["ghcr.io"] // error("no ghcr.io")) as $parent
    | .ORIGIN_PROXY_ENDPOINTS_JSON = ($e | with_entries(.value = (if .value == $parent then $a else "https://" + .key end)) | tojson)' "$1"
}

# node_map <document.json> <main.tf> [1] — the node registry map (`mirrors`)
# the module builds from that document; with 1, its pre-fire view.
node_map() {
  local hosted
  hosted="$(hosted_rewrites "$2")" || return 2
  jq -c -e --argjson hosted "$hosted" --arg prefire "${3:-}" "$NODE_MAP_JQ" "$1"
}

# proxy_projects <document.json> — the proxy projects of the origin (the
# first segment of each project path), as a JSON list.
proxy_projects() {
  jq -c -e '.REGISTRY_PROXY_PROJECTS_JSON | fromjson | [.[] | select(. != "") | split("/")[0]] | unique' "$1"
}

# fill_origin — the origin registry itself, scheme and host, whose proxy
# projects the node path fronts and which the fill asks by GET:
# ORIGIN_REGISTRY_URL, the same variable and default as check 5 of
# scripts/check-train-coherent.sh. Never the document's ORIGIN_REGISTRY_HOST:
# a fresh install's document says ghcr.io there (the provisioner's
# LocalRegistryHost, copied by core/controllers/pkg/upstream), and the relay
# address of ORIGIN_PROXY_ENDPOINTS_JSON is the node path, not the origin.
fill_origin() {
  printf '%s\n' "${ORIGIN_REGISTRY_URL:-https://harbor.openova.io}"
}

# node_user <main.tf> — the login the module writes into the `configs` of the map.
node_user() {
  sed -n -E 's/.*auth = \{ username = "([^"]+)".*/\1/p' "$1" | head -1
}

# tftest_document <multi_region.tftest.hcl> — the module test's own variables
# document (its top-level `variables = { ... }`) as JSON.
tftest_document() {
  awk '/^variables \{$/ {t = 1} t && /^  variables = \{$/ {v = 1; next} v && /^  \}$/ {exit} v' "$1" \
    | sed -n -E 's/^ +([A-Z0-9_]+) += (".*")$/["\1",\2]/p' | jq -s -e 'map({(.[0]): .[1]}) | add'
}

# ─── The sources of the image list ────────────────────────────────────────
# Each writes one line a ref to stdout, "<file it comes from><TAB><ref>";
# nothing printed is a source that yielded no image.

# value_args <set> — the -vars arguments of `image-path subst` for one value set.
value_args() {
  local p; local -a parts
  IFS='+' read -r -a parts <<< "$1"
  for p in "${parts[@]}"; do printf -- '-vars\n%s\n' "${LIST_ROOT}/${p}"; done
}

src_kit() {
  ROOT="$LIST_ROOT" IMAGE_PATH_BIN="$TOOL" KIT_VALUE_SETS="$VALUE_SETS" KIT_IMAGE_ORIGINS="${WORK}/kit-origins.tsv" \
    bash "${SCRIPT_DIR}/check-freshprov-image-registry.sh" --list-images 2>"${WORK}/kit.err" >/dev/null \
    || { echo "  the kit could not be rendered:" >&2; grep -v '^WARNING: Kubernetes' "${WORK}/kit.err" | sed 's/^/    /' >&2; return 2; }
  cat "${WORK}/kit-origins.tsv"
}

src_raw() {
  local kdir="${LIST_ROOT}/clusters/_template" p f set img found="${WORK}/raw-found.tsv" ov="${WORK}/raw-overrides.jsonl"
  local -a folders vargs
  : > "$found"; : > "$ov"; : > "${WORK}/raw-handed.tsv"
  mapfile -t folders < <(grep -rhoE 'path: \./clusters/_template/[A-Za-z0-9._/-]+' "$kdir" "${LIST_ROOT}/infra/providers/_shared" 2>/dev/null \
    | sed -E 's#^path: \./clusters/_template/##; s#/+$##' | sort -u)
  [ "${#folders[@]}" -gt 0 ] || { echo "  raw: no Flux Kustomization under $kdir names a folder" >&2; return 0; }
  while IFS= read -r f; do
    yq -o=json -I=0 'select(.kind == "Kustomization" and ((.apiVersion // "") | test("^kustomize\.toolkit\.fluxcd\.io/")) and ((.spec.images // []) | length) > 0)
      | {"path": (.spec.path | sub("^\./clusters/_template/"; "") | sub("/+$"; "")), "images": .spec.images}' "$f" >> "$ov" 2>/dev/null
  done < <(find "$kdir" -type f -name '*.yaml')
  for p in "${folders[@]}"; do
    [ -d "$kdir/$p" ] || continue
    if [ -f "$kdir/$p/kustomization.yaml" ]; then
      P="$p" yq -o=json -I=0 'select(((.images // []) | length) > 0) | {"path": strenv(P), "images": .images}' "$kdir/$p/kustomization.yaml" >> "$ov" 2>/dev/null
    fi
    while IFS= read -r f; do
      for set in $VALUE_SETS; do
        mapfile -t vargs < <(value_args "$set")
        yq 'select(.kind != "HelmRelease") | ... comments=""' "$f" 2>/dev/null > "${WORK}/raw.yaml" \
          && "$TOOL" subst "${vargs[@]}" < "${WORK}/raw.yaml" > "${WORK}/raw.sub.yaml" 2>"${WORK}/raw.err" \
          || { echo "  raw: ${f#"${LIST_ROOT}"/} cannot be read or substituted: $(head -1 "${WORK}/raw.err")" >&2; return 2; }
        # -N (--no-doc): without it yq prints "---" between the results of two documents.
        yq -N '(.. | select(tag == "!!map") | (.image, .imageName) | select(tag == "!!str")),
          (select(((.apiVersion // "") | test("^pkg\.crossplane\.io/")) and (.kind == "Provider" or .kind == "Function" or .kind == "Configuration"))
            | .spec.package | select(tag == "!!str"))' "${WORK}/raw.sub.yaml" > "${WORK}/raw.images" 2>"${WORK}/raw.err" \
          || { echo "  raw: the images of ${f#"${LIST_ROOT}"/} cannot be read: $(head -1 "${WORK}/raw.err")" >&2; return 2; }
        while IFS= read -r img; do [ -z "$img" ] || printf '%s\t%s\t%s\n' "$p" "${f#"${LIST_ROOT}"/}" "$img"; done < "${WORK}/raw.images" >> "$found"
        # A handed image: no override of a Kustomization reaches it, so it is listed as written.
        grep -q 'ghcr\.io/openova-io/openova/' "${WORK}/raw.sub.yaml" || continue
        bash "${SCRIPT_DIR}/check-freshprov-image-registry.sh" --handed-images < "${WORK}/raw.sub.yaml" > "${WORK}/raw.images" 2>"${WORK}/raw.err" \
          || { echo "  raw: the images ${f#"${LIST_ROOT}"/} hands to its programs cannot be read: $(head -1 "${WORK}/raw.err")" >&2; return 2; }
        while IFS= read -r img; do printf '%s\t%s\n' "${f#"${LIST_ROOT}"/}" "$img"; done < "${WORK}/raw.images" >> "${WORK}/raw-handed.tsv"
      done
    done < <(find "$kdir/$p" -type f \( -name '*.yaml' -o -name '*.yml' \) ! -name kustomization.yaml | sort)
  done
  sort -u "${WORK}/raw-handed.tsv"
  # An override of the Kustomization that applies the folder: newName, then a
  # digest or newTag (kustomize's images transformer).
  sort -u "$found" | jq -R -r --slurpfile ov "$ov" '
    split("\t") | .[0] as $folder | .[1] as $file | (.[2:] | join("\t")) as $img
    | (($img | capture("^(?<name>[^@]+?)(:(?<tag>[^:/@]+))?(@(?<digest>.+))?$")) // {name: $img}) as $r
    | ([$ov[] | select(.path == $folder) | .images[] | select(.name == $r.name)] | first) as $o
    | $file + "\t" + if $o == null then $img
      else ($o.newName // $r.name) + (if $o.digest then "@" + $o.digest elif $o.newTag then ":" + ($o.newTag | tostring) elif $r.tag then ":" + $r.tag else "" end)
      end'
}

src_org() {
  ROOT="$LIST_ROOT" bash "${SCRIPT_DIR}/check-freshprov-image-registry.sh" --list-org-images 2>"${WORK}/org.err" >"${WORK}/org.tsv" \
    || { echo "  the Applications of a new Organization could not be rendered:" >&2; grep -v '^WARNING: Kubernetes' "${WORK}/org.err" | sed 's/^/    /' >&2; return 2; }
  FP="$FIRST_PARTY_RE" awk -F'\t' '$2 ~ ENVIRON["FP"]' "${WORK}/org.tsv"
}

src_k3s() {
  local tf="${LIST_ROOT}/${MODULE_REL}/variables.tf" v f
  v="$(awk '/^variable "k3s_version"/ {k = 1} k && /^[[:space:]]*default[[:space:]]*=/ {gsub(/[" ]/, ""); sub(/^default=/, ""); print; exit}' "$tf" 2>/dev/null)"
  f="${LIST_ROOT}/infra/providers/_shared/k3s-images/${v}.txt"
  if [ -z "$v" ] || [ ! -s "$f" ]; then
    echo "  k3s: no image list is pinned for k3s '${v:-?}' (the release's k3s-images.txt as infra/providers/_shared/k3s-images/${v:-?}.txt)" >&2
    return 0
  fi
  sed -e 's/#.*//' -e 's/[[:space:]]//g' -e '/^$/d' "$f" | awk -v f="${f#"${LIST_ROOT}"/}" '{print f "\t" $0}'
}

src_phase0() {
  local cv at="${CLOUDINIT#"${LIST_ROOT}"/}"
  [ -s "$CLOUDINIT" ] || { echo "  phase0: no cloud-init template at $CLOUDINIT" >&2; return 0; }
  awk '/for img in \\$/{f=1; next} f && /; do/{f=0} f{gsub(/[[:space:]\\]/,""); if ($0!="") print at "\t" $0}' at="$at" "$CLOUDINIT"
  cv="$(grep -oE 'helm upgrade --install cilium cilium/cilium --version [0-9][0-9.]*' "$CLOUDINIT" | head -1 | awk '{print $NF}')"
  if [ -n "$cv" ]; then printf '%s\tquay.io/cilium/cilium:v%s\n%s\tquay.io/cilium/operator-generic:v%s\n' "$at" "$cv" "$at" "$cv"; fi
}

# build_image_list <out> — the list of a fresh install; one count line per
# source into ${WORK}/counts. 2 when a source failed, yielded no image or holds a
# line that is not an image reference.
build_image_list() {
  local out="$1" s n fp rc bad
  : > "$out"; : > "${WORK}/counts"
  for s in $LIST_SOURCES; do
    case "$s" in kit|raw|org|k3s|phase0) ;; *) echo "  unknown source '$s'" >> "${WORK}/counts"; return 2 ;; esac
    rc=0; "src_$s" > "${WORK}/src-$s.tsv" || rc=$?
    sed -i -E -e 's/\t[[:space:]]+/\t/' -e 's/[[:space:]]+$//' -e '/\t/!d' "${WORK}/src-$s.tsv"
    cut -f2- "${WORK}/src-$s.tsv" > "${WORK}/src-$s.txt"
    n="$(sort -u "${WORK}/src-$s.txt" | wc -l)"
    fp="$(sort -u "${WORK}/src-$s.txt" | grep -cE "$FIRST_PARTY_RE")"
    echo "  ℹ source ${s}: ${n} image(s), ${fp} first-party" >> "${WORK}/counts"
    if [ "$rc" -ne 0 ]; then echo "IMAGE-PATH FAIL 0/0: the source '${s}' could not be read" >> "${WORK}/counts"; return 2; fi
    if [ "$n" -eq 0 ]; then echo "IMAGE-PATH FAIL 0/0: the source '${s}' yielded no image (a list that lost a source is not the list)" >> "${WORK}/counts"; return 2; fi
    bad="$(sort -u "${WORK}/src-$s.txt" | LC_ALL=C grep -vE "$IMAGE_REF_RE")"
    if [ -n "$bad" ]; then
      BAD="$bad" awk -v s="$s" 'BEGIN {n = split(ENVIRON["BAD"], b, "\n"); for (i = 1; i <= n; i++) bad[b[i]] = 1}
        {ref = substr($0, index($0, "\t") + 1); at = substr($0, 1, index($0, "\t") - 1)}
        (ref in bad) && !seen[$0]++ {print "IMAGE-PATH FAIL 0/0: the source \047" s "\047 holds a line that is not an image reference: \"" ref "\" from " at " (a list that holds a non-image is not the list)"}' \
        "${WORK}/src-$s.tsv" >> "${WORK}/counts"
      return 2
    fi
    cat "${WORK}/src-$s.txt" >> "$out"
  done
  sort -u -o "$out" "$out"
  # A node pulls name:tag, name@digest or name:tag@digest; a bare first-party name (no :latest is published) means a source read half a reference.
  FP="$FIRST_PARTY_RE" awk '$0 ~ ENVIRON["FP"] && !/[{$*?]/ && !/@/ && !/:[^\/]*$/ {print "IMAGE-PATH FAIL 0/0: " $0 " has neither tag nor digest (a node pulls an image by its tag or its digest)"; b=1} END {exit b}' "$out" >> "${WORK}/counts" || return 2
  if [ "$FIRST_PARTY" = "1" ]; then
    grep -E "$FIRST_PARTY_RE" "$out" > "${out}.fp" || true
    mv "${out}.fp" "$out"
    [ -s "$out" ] || { echo "IMAGE-PATH FAIL 0/0: no first-party image in the list" >> "${WORK}/counts"; return 2; }
  fi
  leave_to_origin "$out" >> "${WORK}/counts"
}

# leave_to_origin <list> — takes out of the list the images above the size limit
# (release.OnDemand of core/controllers/pkg/release, the table ondemand.tsv),
# at whichever host they are named, and prints how many and which. The parent
# registry does not carry them: a question about one would make it fetch
# gigabytes, so neither the walk nor a copy that takes this list names it.
leave_to_origin() {
  local list="$1" table="${LIST_ROOT}/core/controllers/pkg/release/ondemand.tsv" large ref host repo at names="" n=0
  [ -f "$table" ] || table="${REPO_ROOT}/core/controllers/pkg/release/ondemand.tsv"   # a root older than the table
  [ -s "$table" ] || { echo "IMAGE-PATH FAIL 0/0: no table of the images above the size limit at $table"; return 2; }
  large=" $(cut -f1 "$table" | tr '\n' ' ')"
  : > "${list}.kept"
  while IFS= read -r ref; do
    read -r host repo at < <(image_split "$ref")
    read -r host repo < <(image_origin "$host" "$repo") || true
    case "$large" in
      *" ${host}/${repo} "*) n=$((n + 1)); names="${names} ${ref}" ;;
      *) printf '%s\n' "$ref" >> "${list}.kept" ;;
    esac
  done < "$list"
  mv "${list}.kept" "$list"
  [ "$n" -eq 0 ] || echo "  ℹ not carried by the parent registry, fetched at their origin: ${n} image(s) above the size limit:${names}"
}

# release_commit <candidate id> — the commit --root stands on, which must be the
# candidate's: its id ends in the first seven characters.
release_commit() {
  local head
  head="$(git -C "$LIST_ROOT" rev-parse HEAD 2>/dev/null)" \
    || { echo "IMAGE-PATH FAIL 0/0: the commit of the tree given by --root cannot be read, so the candidate ${1} cannot be held against it" >> "${WORK}/counts"; return 2; }
  [ "${1##*-}" = "${head:0:7}" ] \
    || { echo "IMAGE-PATH FAIL 0/0: the tree given by --root is at the commit ${head}, not at the one of the candidate ${1}" >> "${WORK}/counts"; return 2; }
  echo "$head"
}

# take_image_list <out> — the list of the run: the signed one of --release, else
# (no --release, or a candidate that has none) the one built here. 2 on a refusal.
take_image_list() {
  local out="$1" bin="${WORK}/release-publish" head got
  if [ -z "$RELEASE" ]; then build_image_list "$out"; return $?; fi
  : > "${WORK}/counts"
  head="$(release_commit "$RELEASE")" || return 2
  if ! ( cd "${REPO_ROOT}/tools/guards" && go build -o "$bin" ./cmd/release-publish ) >"${WORK}/build.log" 2>&1; then
    { echo "IMAGE-PATH FAIL 0/0: cannot build tools/guards/cmd/release-publish (needs Go):"; sed 's/^/  /' "${WORK}/build.log"; } >> "${WORK}/counts"; return 2
  fi
  if ! got="$("$bin" images -candidate "$RELEASE" -origin "${RELEASE_ORIGIN:-ghcr.io}" -candidates "${RELEASE_CANDIDATES:-openova-io/release-candidates}" \
       -key "${REPO_ROOT}/keys/release-cosign.pub" -oras "${ORAS:-oras}" -cosign "${COSIGN:-cosign}" -dest "$out" 2>"${WORK}/release.log")"; then
    echo "IMAGE-PATH FAIL 0/0: the image list of the candidate ${RELEASE} is refused: $(tail -n 1 "${WORK}/release.log" | sed 's/^::error:://')" >> "${WORK}/counts"; return 2
  fi
  case "$got" in
    "commit=${head}")
      echo "  ℹ the image list signed with the candidate ${RELEASE}: $(wc -l < "$out") image(s), $(grep -cE "$FIRST_PARTY_RE" "$out") first-party" >> "${WORK}/counts" ;;
    commit=none)
      build_image_list "$out" || return 2
      echo "  ℹ the candidate ${RELEASE} has no signed image list: built here from its tree" >> "${WORK}/counts" ;;
    *) echo "IMAGE-PATH FAIL 0/0: the image list of the candidate ${RELEASE} is of another commit (${got#commit=}) than the tree given by --root (${head})" >> "${WORK}/counts"; return 2 ;;
  esac
}

# probe <list> — the walk of every image; the summary line is the tool's.
run_probe() {
  PROBE_USER="$1" PROBE_TOKEN="$2" "$TOOL" probe -parallel "$PROBE_PARALLEL" -timeout "$PROBE_TIMEOUT" \
    -fill-wait "$PROBE_FILL_WAIT" -fill-every "$PROBE_FILL_EVERY" \
    -fill-max-bytes "$PROBE_FILL_MAX_BYTES" < "$3"
}

# ─── Self-test ─────────────────────────────────────────────────────────────
if [ "$MODE" = "self-test" ]; then
  st_fail=0
  expect() { # expect <label> <want-rc> <got-rc> <must-contain> <output>
    if [ "$3" = "$2" ] && grep -q -- "$4" <<< "$5"; then echo "  ok   $1"
    else echo "  FAIL $1 (rc=$3 want $2; output must contain '$4')"; printf '%s\n' "$5" | sed 's/^/       | /'; st_fail=1; fi
  }
  lacks() { # lacks <label> <must-not-contain> <output>
    if grep -q -- "$2" <<< "$3"; then echo "  FAIL $1 (output must not contain '$2')"; st_fail=1; else echo "  ok   $1"; fi
  }
  echo "== self-test: the node's resolution table is the map the provider modules build =="
  P="${REPO_ROOT}/infra/providers"
  for p in huawei hetzner; do
    tftest_document "${P}/${p}/tests/multi_region.tftest.hcl" > "${WORK}/doc-${p}.json"; drc=$?
    keys="$(node_map "${WORK}/doc-${p}.json" "${P}/${p}/main.tf" 2>&1 | jq -r 'keys | join(" ")' 2>&1)"
    expect "${p}: the map of its module test's document has the ten entries of a child" 0 "$drc" "^\* docker.io gcr.io ghcr.io harbor.openova.io quay.io registry-1.docker.io registry.k8s.io registry.sov.example.test xpkg.upbound.io$" "$keys"
  done
  rp() { PROBE_MIRRORS="$1" "$TOOL" resolve "$2"; }
  HWDOC="${WORK}/doc-huawei.json"; HWTF="${P}/huawei/main.tf"
  hw="$(node_map "$HWDOC" "$HWTF" 1)"
  r() { rp "$hw" "$1"; }
  o="https://origin.parent.example.test"
  expect "ghcr bare -> the origin's proxy-ghcr"   0 0 "^OK $o/proxy-ghcr/cloudnative-pg/postgresql 16$" "$(r ghcr.io/cloudnative-pg/postgresql:16)"
  expect "private catalyst -> hosted project"     0 0 "^OK $o/openova-io/openova/catalyst-api 1e45db8$" "$(r ghcr.io/openova-io/openova/catalyst-api:1e45db8)"
  expect "harbor host -> its origin, at the root" 0 0 "^OK $o/proxy-ghcr/cloudnative-pg/postgresql 16$" "$(r harbor.openova.io/proxy-ghcr/cloudnative-pg/postgresql:16)"
  expect "quay -> proxy-quay"                     0 0 "^OK $o/proxy-quay/cilium/cilium v1.19.3$" "$(r quay.io/cilium/cilium:v1.19.3)"
  expect "docker.io -> proxy-dockerhub"           0 0 "^OK $o/proxy-dockerhub/velero/velero v1.18.0$" "$(r docker.io/velero/velero:v1.18.0)"
  expect "short name -> proxy-dockerhub library/" 0 0 "^OK $o/proxy-dockerhub/library/busybox 1.36$" "$(r busybox:1.36)"
  expect "digest ref probes BY DIGEST"            0 0 "^OK $o/proxy-k8s/pause sha256:0123$" "$(r registry.k8s.io/pause:3.9@sha256:0123)"
  expect "docker.io official image gets library/" 0 0 "^OK $o/proxy-dockerhub/library/busybox latest$" "$(r docker.io/busybox:latest)"
  expect "xpkg -> its own origin, at the root"    0 0 "^OK https://xpkg.example.test/crossplane/crossplane v1.18.0$" "$(r xpkg.upbound.io/crossplane/crossplane:v1.18.0)"
  expect "host outside the list -> only *, FAIL"  0 0 "^FAIL host=mirror.gcr.io " "$(r mirror.gcr.io/library/busybox:1.36)"
  expect "the Sovereign's own registry -> FAIL"   0 0 "^FAIL host=registry.sov.example.test " "$(r registry.sov.example.test/openova-io/app:1)"
  expect "hetzner: no hosted rewrite there"       0 0 "^OK https://registry.parent.example.test/proxy-ghcr/openova-io/openova/catalyst-api 1e45db8$" "$(rp "$(node_map "${WORK}/doc-hetzner.json" "${P}/hetzner/main.tf" 1)" ghcr.io/openova-io/openova/catalyst-api:1e45db8)"
  jq '.SOVEREIGN_CONSUME = "local"' "$HWDOC" > "${WORK}/doc-local.json"
  expect "SOVEREIGN_CONSUME local -> no origin"   0 0 "^FAIL host=ghcr.io " "$(rp "$(node_map "${WORK}/doc-local.json" "$HWTF" 1)" ghcr.io/cloudnative-pg/postgresql:16)"
  jq '.ORIGIN_REGISTRY_HOST = "registry.parent.example.test"' "$HWDOC" > "${WORK}/doc-originhost.json"
  expect "origin host not a proxy name -> entry"  0 0 "^OK https://registry.parent.example.test/openova-io/app 1$" "$(rp "$(node_map "${WORK}/doc-originhost.json" "$HWTF" 1)" registry.parent.example.test/openova-io/app:1)"
  expect "placeholder is SKIP"                    0 0 "^SKIP helm/envsubst placeholder" "$(r '{{ .Values.image }}:latest')"
  expect "Kyverno allowed-image GLOB is SKIP"     0 0 "^SKIP image GLOB pattern" "$(r '*/proxy-*/*')"
  expect "a bare name is docker.io library/:latest" 0 0 "^OK $o/proxy-dockerhub/library/busybox latest$" "$(r busybox)"
  expect "the node's login is read from the module" 0 0 '^robot\$openova-bot$' "$(node_user "$HWTF")"
  expect "the proxy projects are read from the document" 0 0 '"proxy-ghcr"' "$(proxy_projects "$HWDOC")"

  echo "== self-test: the walk against a stand-in origin (tools/guards/cmd/image-path stub) =="
  port_file="${WORK}/port"
  "$TOOL" stub -port-file "$port_file" -user 'robot$openova-bot' -password stub-node-token -fill-after 2s \
    -absent openova-io/openova/gone & srv_pid=$!
  for _ in $(seq 1 50); do [ -s "$port_file" ] && break; sleep 0.1; done
  [ -s "$port_file" ] || { echo "SELF-TEST FAILED — the stand-in registry did not start" >&2; kill "$srv_pid" 2>/dev/null; exit 1; }
  fport="$(cat "$port_file")"
  # The map the module builds from its test's document with every origin
  # pointed at the stand-in: the same SHAPE as a real one. Its
  # ORIGIN_REGISTRY_HOST stays the document's (ghcr.io, as on a fresh install).
  jq --arg o "http://127.0.0.1:${fport}" '.ORIGIN_PROXY_ENDPOINTS_JSON |= (fromjson | map_values($o) | tojson)' \
    "$HWDOC" > "${WORK}/fixture-doc.json"
  fixture_mirrors="$(node_map "${WORK}/fixture-doc.json" "$HWTF" 1)"
  PROBE_PROXY_PROJECTS="$(proxy_projects "${WORK}/fixture-doc.json")"
  doc_origin="$(jq -r '.ORIGIN_REGISTRY_SCHEME + "://" + .ORIGIN_REGISTRY_HOST' "${WORK}/fixture-doc.json")"
  expect "the document of a real shape names a registry the origin proxies as its origin host" 0 0 "^https://ghcr.io$" "$doc_origin"
  expect "  the fill asks the origin registry itself, not that" 0 0 "^https://harbor.openova.io$" "$(ORIGIN_REGISTRY_URL='' fill_origin)"
  ORIGIN_REGISTRY_URL="http://127.0.0.1:${fport}"   # the stand-in plays the origin registry
  PROBE_ORIGIN="$(fill_origin)"
  export PROBE_MIRRORS="$fixture_mirrors" PROBE_PROXY_PROJECTS PROBE_ORIGIN
  PROBE_FILL_WAIT=10s; PROBE_FILL_EVERY=500ms
  node='robot$openova-bot'
  pr() { printf '%s\n' "$@" > "${WORK}/l.txt"; run_probe "$node" stub-node-token "${WORK}/l.txt"; }
  out="$(PROBE_ORIGIN="$doc_origin" pr ghcr.io/getfill/app:1)"; rc=$?
  expect "the document's origin host as the fill's origin -> refused before any request, the credential never sent there" 2 "$rc" "^IMAGE-PATH FAIL 0/0: PROBE_ORIGIN https://ghcr.io is a registry the origin proxies (the node map rewrites ghcr.io into the proxy project proxy-ghcr), not the origin: " "$out"
  out="$(pr ghcr.io/healthy/app:16 harbor.openova.io/single/app:1.0 harbor.openova.io/redirected/app:1.0 ghcr.io/openova-io/openova/catalyst-api:1)"; rc=$?
  expect "healthy index+child+config+layers (a 301, a first-party image) -> PASS 4" 0 "$rc" "^IMAGE-PATH PASS 4 images resolved through the origin (index+child+config+layers)$" "$out"
  expect "  the first-party image came from the hosted project" 0 "$rc" "^PASS ghcr.io/openova-io/openova/catalyst-api:1 -> http://127.0.0.1:${fport}/openova-io/openova/catalyst-api:1 " "$out"
  jq '.REGISTRY_PROXY_PROJECTS_JSON |= (fromjson | del(."harbor.openova.io") | tojson)' "${WORK}/fixture-doc.json" > "${WORK}/fixture-cut.json"
  out="$(PROBE_MIRRORS="$(node_map "${WORK}/fixture-cut.json" "$HWTF" 1)" pr ghcr.io/healthy/app:16 harbor.openova.io/single/app:1.0)"; rc=$?
  expect "a host no mirror of the node map serves -> FAIL" 1 "$rc" "^IMAGE-PATH FAIL 1/2: harbor.openova.io/single/app:1.0 (NO NODE PATH)$" "$out"
  out="$(pr ghcr.io/healthy/app:16 ghcr.io/damaged/app:16)"; rc=$?
  expect "index 200 + amd64 child unknown -> DAMAGED CACHE ENTRY" 1 "$rc" "^IMAGE-PATH FAIL 1/2: ghcr.io/damaged/app:16 (DAMAGED CACHE ENTRY)$" "$out"
  expect "  naming the repository, deleting nothing" 1 "$rc" "DAMAGED CACHE ENTRY http://127.0.0.1:${fport}/proxy-ghcr/damaged/app \[.*this check deletes nothing\]" "$out"
  expect "  the /v2/ ping the old check trusted answers 200 all the same" 0 0 "^200$" "$(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:${fport}/v2/")"
  out="$(pr ghcr.io/filling/app:1)"; rc=$?
  expect "layers not cached yet, then filled -> PASS, and it says so" 0 "$rc" "^PASS ghcr.io/filling/app:1 .*(was not cached yet: filled after" "$out"
  out="$(PROBE_TIMEOUT=500ms pr ghcr.io/slowfill/app:1)"; rc=$?
  expect "a layer answered only once the cache fetched it -> held, PASS, and it says so" 0 "$rc" "^PASS ghcr.io/slowfill/app:1 .*(was still filling: answered after" "$out"
  out="$(PROBE_TIMEOUT=500ms PROBE_FILL_WAIT=1s pr ghcr.io/neveranswer/app:1)"; rc=$?
  expect "a layer not answered within the fill time -> STILL FILLING" 1 "$rc" "^IMAGE-PATH FAIL 1/1: ghcr.io/neveranswer/app:1 (STILL FILLING)$" "$out"
  fr="${WORK}/fill-root"; mkdir -p "$fr/$(dirname "$CACHE_SOURCE")"
  fill() { printf '%s\n' "$@" > "${WORK}/fill-images"
    env -u HW_TFVARS HARBOR_ROBOT_USER='robot$openova-bot' HARBOR_ROBOT_TOKEN=stub-node-token bash "$0" --fill --root "$fr" --images "${WORK}/fill-images" 2>&1; }
  echo "const projectRegistry = \"http://127.0.0.1:${fport}\"" > "$fr/$CACHE_SOURCE"
  out="$(fill ghcr.io/healthy/app:16)"; rc=$?
  expect "--fill walks the cache the tree names, without a document of an installation" 0 "$rc" "^IMAGE-PATH PASS 1 images" "$out"
  out="$(fill ghcr.io/healthy/app:16 ghcr.io/openova-io/openova/gone:1)"; rc=$?
  expect "  an image that the origin lacks is refused and named" 1 "$rc" "^IMAGE-PATH FAIL 1/2: ghcr.io/openova-io/openova/gone:1 (MISSING AT THE ORIGIN)$" "$out"
  expect "  a name without a proxy at the parent keeps its own registry" 0 0 "^https://xpkg.upbound.io http://c.example.test$" \
    "$(fill_document "$HWDOC" http://c.example.test | jq -r '.ORIGIN_PROXY_ENDPOINTS_JSON | fromjson | .["xpkg.upbound.io"] + " " + .["quay.io"]')"
  out="$(env -u HW_TFVARS HARBOR_ROBOT_USER='robot$openova-warmup' HARBOR_ROBOT_TOKEN=stub-node-token bash "$0" --fill --root "$fr" --images "${WORK}/fill-images" 2>&1)"; rc=$?
  expect "  a login other than the node's pull-only one -> exit 2, nothing is read" 2 "$rc" "^IMAGE-PATH FAIL 0/0: --fill reads with the node's pull-only login" "$out"
  echo "package fixture" > "$fr/$CACHE_SOURCE"
  out="$(fill ghcr.io/healthy/app:16)"; rc=$?
  expect "  a tree that names no cache -> exit 2, no pass" 2 "$rc" "^IMAGE-PATH FAIL 0/0: no address of the cache" "$out"
  rm -f "$fr/$CACHE_SOURCE"; mkdir -p "$fr/$(dirname "$PARENT_SOURCE")"
  echo "const legacyOriginRegistry = \"http://127.0.0.1:${fport}\"" > "$fr/$PARENT_SOURCE"
  out="$(fill ghcr.io/healthy/app:16)"; rc=$?
  expect "  a tree whose provider names no address of its own -> the parent's name" 0 "$rc" "^IMAGE-PATH PASS 1 images" "$out"
  out="$(PROBE_FILL_WAIT=2s pr ghcr.io/neverfill/app:1)"; rc=$?
  expect "layers not cached yet and never filled -> FAIL" 1 "$rc" "^IMAGE-PATH FAIL 1/1: ghcr.io/neverfill/app:1 (NEVER FILLED)$" "$out"
  out="$(PROBE_FILL_WAIT=1s pr ghcr.io/getfill/app:1)"; rc=$?
  expect "a blob the origin stores only on a GET -> filled at once by a GET there, PASS" 0 "$rc" "^PASS ghcr.io/getfill/app:1 .*(was not cached yet: filled by a GET at the origin, 1 object(s), 67 bytes, after [0-9]*s)$" "$out"
  expect "  the run counts it" 0 "$rc" "filled 1 object(s), 67 bytes, by a GET through the origin's proxy project at http://127.0.0.1:${fport} " "$out"
  expect "  and names it with its size, the way and the time" 0 "$rc" "^    filled proxy-ghcr/getfill/app@sha256:1\{64\} 67 bytes by a GET at the origin after [0-9]*s$" "$out"
  expect "  and says what it leaves unfilled by design" 0 "$rc" "^  ℹ left unfilled by design: a blob over the fill bound that only a GET fills (NEVER FILLED, .*); and every image this list does not hold (never probed, never filled: .* ImagePullBackOff at the fire)$" "$out"
  out="$(PROBE_FILL_WAIT=1s pr ghcr.io/bigfill/app:1)"; rc=$?
  expect "a layer over the fill bound is not fetched -> FAIL" 1 "$rc" "^IMAGE-PATH FAIL 1/1: ghcr.io/bigfill/app:1 (NEVER FILLED)$" "$out"
  expect "  and the line names the bound, left unfilled by design" 1 "$rc" "^FAIL ghcr.io/bigfill/app:1 NEVER FILLED .* left unfilled by design (a GET of it at the origin by hand, or a larger -fill-max-bytes), first sha256:222222222222 of 3221225472 bytes is over the fill bound of 16777216 bytes a run" "$out"
  out="$(pr ghcr.io/openova-io/openova/gone:920753e)"; rc=$?
  expect "a first-party image the hosted project lacks -> MISSING AT THE ORIGIN" 1 "$rc" "^IMAGE-PATH FAIL 1/1: ghcr.io/openova-io/openova/gone:920753e (MISSING AT THE ORIGIN)$" "$out"
  printf 'ghcr.io/healthy/app:16\n' > "${WORK}/one.txt"
  out="$(run_probe "$node" "" "${WORK}/one.txt")"; rc=$?
  expect "no credential -> nothing is read" 2 "$rc" "^IMAGE-PATH FAIL 0/0: no credential" "$out"
  out="$(run_probe 'robot$catalyst' stub-node-token "${WORK}/one.txt")"; rc=$?
  expect "a credential the origin refuses -> FAIL" 1 "$rc" "^IMAGE-PATH FAIL 1/1: ghcr.io/healthy/app:16 (CREDENTIAL REFUSED)$" "$out"
  : > "${WORK}/empty.txt"
  out="$(run_probe "$node" stub-node-token "${WORK}/empty.txt")"; rc=$?
  expect "empty list -> FAIL 'no images extracted'" 2 "$rc" "^IMAGE-PATH FAIL 0/0: no images extracted" "$out"
  out="$(pr '{{ .Values.image }}:latest' '*/proxy-*/*')"; rc=$?
  expect "all-skipped list -> FAIL 'no images extracted'" 2 "$rc" "^IMAGE-PATH FAIL 0/0: no images extracted" "$out"
  kill "$srv_pid" 2>/dev/null; wait "$srv_pid" 2>/dev/null

  echo "== self-test: the list holds one image of each source of a fixture install =="
  F="${WORK}/fixture"
  mkdir -p "$F/clusters/_template/bootstrap-kit" "$F/clusters/_template/fixture-raw" "$F/platform/fixture/chart/templates" \
    "$F/products" "$F/${MODULE_REL}" "$F/infra/providers/_shared/k3s-images" "$F/infra/node-content" "$F/tests/fixtures/variables"
  printf 'k3sVersion: v1.35.10+k3s1\n' > "$F/infra/node-content/manifest.yaml"
  printf 'resources:\n  - 01-fixture.yaml\n  - 02-fixture-base.yaml\n  - 03-fixture-defaults.yaml\n  - 04-fixture-model.yaml\n  - 12b-raw.yaml\n' > "$F/clusters/_template/bootstrap-kit/kustomization.yaml"
  cat > "$F/clusters/_template/bootstrap-kit/01-fixture.yaml" <<'YAML'
# ${A comment the substitution never sees}
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: bp-fixture
  namespace: flux-system
spec:
  releaseName: fixture
  targetNamespace: fixture
  chart:
    spec:
      chart: bp-fixture
      version: 1.0.0
  values:
    enabled: ${FIXTURE_ENABLED:-false}
    image: ghcr.io/openova-io/openova/fixture-app:kit1
    package: xpkg.upbound.io/crossplane-contrib/fixture-provider:kit1
YAML
  # A release of the same chart that the kit switches on itself, whatever the
  # value set: the kit source keeps an image when the overlay is not laid on.
  cat > "$F/clusters/_template/bootstrap-kit/02-fixture-base.yaml" <<'YAML'
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: bp-fixture-base
  namespace: flux-system
spec:
  releaseName: fixture-base
  targetNamespace: fixture
  chart:
    spec:
      chart: bp-fixture
      version: 1.0.0
  values:
    enabled: true
    image: ghcr.io/openova-io/openova/fixture-base:kit1
    package: xpkg.upbound.io/crossplane-contrib/fixture-base-provider:kit1
YAML
  # A release only the key of a model capability switches on, as slots 42 and 85
  # are: neither today.env nor the two-region overlay holds the key.
  cat > "$F/clusters/_template/bootstrap-kit/04-fixture-model.yaml" <<'YAML'
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: bp-fixture-model
  namespace: flux-system
spec:
  releaseName: fixture-model
  targetNamespace: fixture
  chart:
    spec:
      chart: bp-fixture
      version: 1.0.0
  values:
    enabled: ${FIXTURE_MODEL_ENABLED:-false}
    image: ghcr.io/openova-io/openova/fixture-model:kit1
    package: xpkg.upbound.io/crossplane-contrib/fixture-base-provider:kit1
YAML
  # A release only a values document of the kit switches on (valuesFrom without a
  # targetPath), as the storefront of slot 13 is: spec.values wins over it, and
  # the optional document no file carries changes nothing.
  cat > "$F/clusters/_template/bootstrap-kit/03-fixture-defaults.yaml" <<'YAML'
apiVersion: v1
kind: ConfigMap
metadata:
  name: fixture-defaults
  namespace: flux-system
data:
  values.yaml: |
    # the switch of the fixture storefront
    enabled: ${FIXTURE_STORE_ENABLED:-true}
    image: ghcr.io/openova-io/openova/fixture-store:document
---
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: bp-fixture-store
  namespace: flux-system
spec:
  releaseName: fixture-store
  targetNamespace: fixture
  chart:
    spec:
      chart: bp-fixture
      version: 1.0.0
  valuesFrom:
    - kind: ConfigMap
      name: fixture-defaults
      valuesKey: values.yaml
    - kind: ConfigMap
      name: fixture-settings
      optional: true
  values:
    image: ghcr.io/openova-io/openova/fixture-store:kit1
    package: xpkg.upbound.io/crossplane-contrib/fixture-base-provider:kit1
YAML
  cat > "$F/clusters/_template/bootstrap-kit/12b-raw.yaml" <<'YAML'
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata:
  name: fixture-raw
  namespace: flux-system
spec:
  path: ./clusters/_template/fixture-raw
  images:
    - name: ghcr.io/openova-io/openova/fixture-ops
      newTag: raw1
YAML
  printf 'apiVersion: batch/v1\nkind: Job\nmetadata:\n  name: ops\nspec:\n  template:\n    spec:\n      containers:\n        - name: ops\n          image: ghcr.io/openova-io/openova/fixture-ops\n' \
    > "$F/clusters/_template/fixture-raw/job.yaml"
  # A Crossplane package is an image (its Deployment runs the same ref); a
  # `package:` of another kind is not.
  pkgdocs='apiVersion: pkg.crossplane.io/v1\nkind: %s\nmetadata:\n  name: fixture\nspec:\n  package: %s\n---\napiVersion: example.test/v1\nkind: Widget\nmetadata:\n  name: fixture\nspec:\n  package: fixture-not-an-image\n'
  # shellcheck disable=SC2059
  printf "$pkgdocs" Function xpkg.upbound.io/crossplane-contrib/fixture-fn:v1 > "$F/clusters/_template/fixture-raw/function.yaml"
  # shellcheck disable=SC2059
  printf "{{- if .Values.enabled }}\n${pkgdocs}{{- end }}\n" Provider '{{ .Values.package }}' > "$F/platform/fixture/chart/templates/provider.yaml"
  printf 'apiVersion: v2\nname: bp-fixture\nversion: 1.0.0\n' > "$F/platform/fixture/chart/Chart.yaml"
  printf 'enabled: false\nimage: ghcr.io/openova-io/openova/fixture-app:default\npackage: xpkg.upbound.io/crossplane-contrib/fixture-provider:default\n' > "$F/platform/fixture/chart/values.yaml"
  printf '{{- if .Values.enabled }}\napiVersion: v1\nkind: Pod\nmetadata:\n  name: app\nspec:\n  containers:\n    - name: app\n      image: {{ .Values.image }}\n{{- end }}\n' \
    > "$F/platform/fixture/chart/templates/pod.yaml"
  hdg="sha256:$(printf '%064d' 5)"
  # A controller is handed the image of the Jobs it starts: in an argument or an
  # environment variable, never as the image of a rendered object. A name
  # without a tag is a prefix, and a script that names an image hands none.
  printf '%s\n' '{{- if .Values.enabled }}' 'apiVersion: apps/v1' 'kind: Deployment' 'metadata:' '  name: controller' 'spec:' '  template:' '    spec:' '      containers:' \
    '        - name: controller' '          image: {{ .Values.image }}' '          command:' '            - /controller' \
    "            - \"--runner-image=ghcr.io/openova-io/openova/fixture-runner:1@${hdg}\"" \
    '          args: ["--image-prefix=ghcr.io/openova-io/openova/fixture-prefix", "echo ghcr.io/openova-io/openova/fixture-script:1"]' \
    '          env:' '            - name: SESSION_IMAGE' '              value: ghcr.io/openova-io/openova/fixture-session:1' '{{- end }}' \
    > "$F/platform/fixture/chart/templates/controller.yaml"
  printf 'apiVersion: batch/v1\nkind: Job\nmetadata:\n  name: handed\nspec:\n  template:\n    spec:\n      containers:\n        - name: ops\n          image: ghcr.io/openova-io/openova/fixture-ops\n          args: [--copy-image, ghcr.io/openova-io/openova/fixture-copied:1]\n' \
    > "$F/clusters/_template/fixture-raw/handed.yaml"
  # A system-upgrade-controller Plan names its image without a tag: the node pulls it at spec.version, "+" as "-".
  printf '{{- if .Values.enabled }}\napiVersion: upgrade.cattle.io/v1\nkind: Plan\nmetadata:\n  name: fixture\nspec:\n  upgrade:\n    image: ghcr.io/openova-io/openova/fixture-plan\n  version: "v1.0.0+fx1"\n{{- end }}\n' \
    > "$F/platform/fixture/chart/templates/plan.yaml"
  printf 'variable "k3s_version" {\n  type    = string\n  default = "v9.9.9+k3s1"\n}\n' > "$F/${MODULE_REL}/variables.tf"
  printf '# the release list\ndocker.io/rancher/mirrored-pause:3.6\n' > "$F/infra/providers/_shared/k3s-images/v9.9.9+k3s1.txt"
  printf 'runcmd:\n  - rt helm upgrade --install cilium cilium/cilium --version 9.9.9 -n kube-system\n' > "$F/infra/providers/_shared/cloudinit-control-plane.tftpl"
  # What the platform installs in a new Organization by itself: its list is Go,
  # its chart no slot of the kit. One image lies outside the hosted project, one
  # is another registry's.
  mkdir -p "$F/products/catalyst/bootstrap/api/internal/orgintake" "$F/products/workspace/chart/templates"
  orgapps="$F/products/catalyst/bootstrap/api/internal/orgintake/initial_applications.go"
  printf 'package orgintake\n\nvar initialApplications = map[string][]string{\n\t"s": {"workspace"},\n\t"m": {"workspace"},\n}\n\nvar cartProducts = map[string]string{"shop": "ordered"}\n' > "$orgapps"
  printf 'apiVersion: v2\nname: bp-workspace\nversion: 1.0.0\nappVersion: "0.9.9"\n' > "$F/products/workspace/chart/Chart.yaml"
  printf 'image: ghcr.io/openova-io/fixture-workspace\n' > "$F/products/workspace/chart/values.yaml"
  printf 'apiVersion: v1\nkind: Pod\nmetadata:\n  name: workspace\nspec:\n  containers:\n    - name: a\n      image: {{ .Values.image }}:{{ .Chart.AppVersion }}\n    - name: b\n      image: origin.example.test/proxy-ghcr/openova-io/openova/fixture-through:1\n    - name: c\n      image: docker.io/library/fixture-other:1\n' \
    > "$F/products/workspace/chart/templates/pod.yaml"
  # The fixture component (fixture-app, fixture-provider) is switched on ONLY by
  # the overlay of a region of a two-region install, as CONTINUUM_ENABLED is
  # (false in today.env): the default value sets must lay the overlay on.
  printf '# the single-region primary: the fixture component is off here\nFIXTURE_ENABLED=false\n' > "$F/tests/fixtures/variables/today.env"
  printf '# the first region of a two-region install: the fixture component is off here too\nFIXTURE_ENABLED=false\n' > "$F/tests/fixtures/variables/two-region-primary.env"
  printf '# a region of a two-region install: only this overlay switches the fixture component on\nFIXTURE_ENABLED=true\n' > "$F/tests/fixtures/variables/two-region-secondary.env"
  printf '# the model capabilities of a creation: only this overlay switches the fixture model on\nFIXTURE_MODEL_ENABLED=true\n' > "$F/tests/fixtures/variables/model-plane.env"
  ls1() { env -u KIT_VALUE_SETS bash "$0" --list-only --root "$F" "$@" 2>&1; }
  out="$(ls1)"; rc=$?
  for img in ghcr.io/openova-io/openova/fixture-app:kit1 ghcr.io/openova-io/openova/fixture-ops:raw1 docker.io/rancher/mirrored-pause:3.6 quay.io/cilium/cilium:v9.9.9 \
    xpkg.upbound.io/crossplane-contrib/fixture-provider:kit1 xpkg.upbound.io/crossplane-contrib/fixture-fn:v1 ghcr.io/openova-io/openova/fixture-base:kit1; do
    expect "the list holds $img" 0 "$rc" "^${img}$" "$out"
  done
  expect "the list holds the image of a release only a values document of the kit switches on" 0 "$rc" "^ghcr.io/openova-io/openova/fixture-store:kit1$" "$out"
  expect "the list holds the image of a release only a model capability's key switches on" 0 "$rc" "^ghcr.io/openova-io/openova/fixture-model:kit1$" "$out"
  lacks "  and spec.values wins over that document" "fixture-store:document" "$out"
  lacks "  but not the package of a kind that is not a Crossplane package" "fixture-not-an-image" "$out"
  expect "a Plan's name-only image is listed at the Plan's version, as the node pulls it" 0 "$rc" "^ghcr.io/openova-io/openova/fixture-plan:v1.0.0-fx1$" "$out"
  for img in "ghcr.io/openova-io/openova/fixture-runner:1@${hdg}" ghcr.io/openova-io/openova/fixture-session:1 ghcr.io/openova-io/openova/fixture-copied:1; do
    expect "an image handed to a program is listed: ${img}" 0 "$rc" "^${img}$" "$out"
  done
  lacks "  but not a name without a tag" "fixture-prefix" "$out"
  lacks "  nor an image a script only names" "fixture-script" "$out"
  expect "the list holds the image of an Application every new Organization gets, at the chart's pin" 0 "$rc" "^ghcr.io/openova-io/fixture-workspace:0.9.9$" "$out"
  expect "  and one that names the pull-through project itself" 0 "$rc" "^origin.example.test/proxy-ghcr/openova-io/openova/fixture-through:1$" "$out"
  lacks "  but not that Application's image of another registry" "fixture-other" "$out"
  expect "  and counts each source" 0 "$rc" "^  ℹ source raw: 3 image(s), 2 first-party$" "$out"
  out="$(KIT_VALUE_SETS=tests/fixtures/variables/today.env bash "$0" --list-only --root "$F" 2>&1)"; rc=$?
  expect "with today.env alone the list still builds" 0 "$rc" "^ghcr.io/openova-io/openova/fixture-base:kit1$" "$out"
  lacks "  but loses the component only the overlay switches on" "fixture-app:kit1" "$out"
  lacks "  and its Crossplane package" "fixture-provider:kit1" "$out"
  lacks "  and the release only a model capability's key switches on" "fixture-model:kit1" "$out"
  out="$(cd "$F" && env -u KIT_VALUE_SETS ROOT="$F" IMAGE_PATH_BIN="$TOOL" bash "${SCRIPT_DIR}/check-freshprov-image-registry.sh" --list-images 2>&1)"; rc=$?
  expect "the renderer's own default value sets lay the overlay on too" 0 "$rc" "^ghcr.io/openova-io/openova/fixture-app:kit1$" "$out"
  expect "  and the one of the model capabilities" 0 "$rc" "^ghcr.io/openova-io/openova/fixture-model:kit1$" "$out"
  store="$F/clusters/_template/bootstrap-kit/03-fixture-defaults.yaml"; cp "$store" "${WORK}/store.keep"
  sed -i 's/^  name: fixture-defaults$/  name: fixture-elsewhere/' "$store"
  out="$(ls1)"; rc=$?
  expect "a required values document that no file of the kit carries fails the source" 2 "$rc" "^IMAGE-PATH FAIL 0/0: the source 'kit' could not be read" "$out"
  expect "  and is named" 2 "$rc" "values document ConfigMap/fixture-defaults values.yaml is required" "$out"
  cp "${WORK}/store.keep" "$store"
  mkdir -p "$F/clusters/_template/bootstrap-kit/folder-entry"
  cp "$F/clusters/_template/bootstrap-kit/kustomization.yaml" "${WORK}/kustomization.keep"
  printf '  - folder-entry\n' >> "$F/clusters/_template/bootstrap-kit/kustomization.yaml"
  out="$(ls1)"; rc=$?
  expect "a kit entry that is not a file (a folder) fails the source" 2 "$rc" "^IMAGE-PATH FAIL 0/0: the source 'kit' could not be read" "$out"
  expect "  and is named" 2 "$rc" "folder-entry: not a file of the kit" "$out"
  cp "${WORK}/kustomization.keep" "$F/clusters/_template/bootstrap-kit/kustomization.yaml"
  lacks "the chart at its DEFAULT values renders no image (the handling before this change loses it)" "image:" \
    "$(helm template fixture "$F/platform/fixture/chart" 2>&1)"
  without() { # without <label> <sources> <lost> <kept>: the list still builds, without that source's image
    out="$(ls1 --sources "$2")"; rc=$?
    expect "without the $1 handling the list still builds" 0 "$rc" "$4" "$out"
    lacks "  but loses $3" "$3" "$out"
  }
  without kit "raw k3s phase0" "fixture-app:kit1" "^ghcr.io/openova-io/openova/fixture-ops:raw1$"
  without raw "kit k3s phase0" "fixture-ops" "^ghcr.io/openova-io/openova/fixture-app:kit1$"
  without org "kit raw k3s phase0" "fixture-workspace" "^ghcr.io/openova-io/openova/fixture-app:kit1$"
  without k3s "kit raw phase0" "mirrored-pause" "^quay.io/cilium/cilium:v9.9.9$"
  without phase0 "kit raw k3s" "quay.io/cilium/cilium" "^docker.io/rancher/mirrored-pause:3.6$"
  out="$(ls1 --first-party)"; rc=$?
  expect "--first-party keeps the first-party images" 0 "$rc" "^ghcr.io/openova-io/openova/fixture-ops:raw1$" "$out"
  for img in ghcr.io/openova-io/fixture-workspace:0.9.9 origin.example.test/proxy-ghcr/openova-io/openova/fixture-through:1; do
    expect "  those outside the hosted project too: ${img}" 0 "$rc" "^${img}$" "$out"
  done
  lacks "  and drops the others" "mirrored-pause" "$out"
  cp "$orgapps" "${WORK}/orgapps.keep"
  sed -i 's/"workspace"/"unknown-app"/' "$orgapps"
  out="$(ls1 --first-party)"; rc=$?
  expect "an Application without a chart fails the source" 2 "$rc" "no chart folder for the initial Application 'unknown-app'" "$out"
  sed -i 's/^var initialApplications/var renamed/' "$orgapps"
  out="$(ls1 --first-party)"; rc=$?
  expect "a list of Applications that cannot be read fails the source, never an empty one" 2 "$rc" "^IMAGE-PATH FAIL 0/0: the source 'org' could not be read" "$out"
  cp "${WORK}/orgapps.keep" "$orgapps"
  dg="sha256:$(printf '%064d' 7)"; pod='apiVersion: v1\nkind: Pod\nmetadata:\n  name: forms\nspec:\n  containers:\n'
  # shellcheck disable=SC2059
  printf "${pod}"'    - image: %s\n    - image: %s\n    - image: %s\n' ghcr.io/openova-io/openova/fixture-t:1 "ghcr.io/openova-io/openova/fixture-d@${dg}" "ghcr.io/openova-io/openova/fixture-td:1@${dg}" > "$F/clusters/_template/fixture-raw/forms.yaml"
  out="$(ls1 --first-party)"; rc=$?
  for img in ghcr.io/openova-io/openova/fixture-t:1 "ghcr.io/openova-io/openova/fixture-d@${dg}" "ghcr.io/openova-io/openova/fixture-td:1@${dg}"; do
    expect "a reference by tag, digest or both is listed as written: ${img}" 0 "$rc" "^${img}$" "$out"
  done
  # shellcheck disable=SC2059
  printf "${pod}"'    - image: ghcr.io/openova-io/openova/fixture-bare\n' > "$F/clusters/_template/fixture-raw/bare.yaml"
  out="$(ls1 --first-party)"; rc=$?
  expect "a reference with neither tag nor digest FAILS the list" 2 "$rc" "^IMAGE-PATH FAIL 0/0: ghcr.io/openova-io/openova/fixture-bare has neither tag nor digest" "$out"
  rm "$F/clusters/_template/fixture-raw/forms.yaml" "$F/clusters/_template/fixture-raw/bare.yaml"

  echo "== self-test: an image above the size limit is in no list, whichever host names it =="
  # shellcheck disable=SC2059
  printf "${pod}"'    - image: %s\n    - image: %s\n    - image: %s\n    - image: %s\n' vllm/vllm-openai:v1 "docker.io/michaelf34/infinity:1@${dg}" "${IMAGE_PARENT_REGISTRY}/proxy-ghcr/speaches-ai/speaches:1" docker.io/library/fixture-small:1 > "$F/clusters/_template/fixture-raw/large.yaml"
  out="$(ls1)"; rc=$?
  expect "the list holds the small image beside them" 0 "$rc" "^docker.io/library/fixture-small:1$" "$out"
  for img in vllm/vllm-openai docker.io/michaelf34/infinity "${IMAGE_PARENT_REGISTRY}/proxy-ghcr/speaches-ai/speaches"; do lacks "  and not ${img}" "^${img}[:@]" "$out"; done
  expect "  and names the ones it leaves to their origin" 0 "$rc" "^  ℹ not carried by the parent registry, fetched at their origin: 3 image(s) above the size limit: .*vllm/vllm-openai:v1" "$out"
  rm "$F/clusters/_template/fixture-raw/large.yaml"
  printf 'docker.io/vllm/vllm-openai:v1\n' > "${WORK}/large.txt"
  jq '{variables: .}' "$HWDOC" > "${WORK}/tfvars.json"
  out="$(HW_TFVARS="${WORK}/tfvars.json" HARBOR_ROBOT_TOKEN=stub bash "$0" --images "${WORK}/large.txt" 2>&1)"; rc=$?
  expect "a list of --images that holds such an image alone probes nothing" 2 "$rc" "^IMAGE-PATH FAIL 0/0: no images extracted" "$out"

  echo "== self-test: a line that is not an image reference is never in the list =="
  # shellcheck disable=SC2059
  printf "${pod}"'    - image: %s\n---\n'"${pod}"'    - image: %s\n' ghcr.io/openova-io/openova/fixture-doc-a:1 localhost:5000/fixture/doc-b:1 > "$F/clusters/_template/fixture-raw/two-documents.yaml"
  out="$(ls1)"; rc=$?
  for img in ghcr.io/openova-io/openova/fixture-doc-a:1 localhost:5000/fixture/doc-b:1; do
    expect "a file of two documents that each name an image: the list holds ${img}" 0 "$rc" "^${img}$" "$out"
  done
  expect "  and the two images are all it adds to the source" 0 "$rc" "^  ℹ source raw: 5 image(s), 3 first-party$" "$out"
  lacks "  and the document separator is not in the list" '^---$' "$out"
  rm "$F/clusters/_template/fixture-raw/two-documents.yaml"
  notimg() { # notimg <source> <file> <line>: the list of $F fails and names the three
    out="$(ls1)"; rc=$?
    expect "a line of the source $1 that is not an image FAILS the list, with its file" 2 "$rc" "^IMAGE-PATH FAIL 0/0: the source '$1' holds a line that is not an image reference: \"$3\" from $2 " "$out"
  }
  # shellcheck disable=SC2059
  printf "${pod}"'    - image: "not an image"\n' > "$F/clusters/_template/fixture-raw/not-an-image.yaml"
  notimg raw clusters/_template/fixture-raw/not-an-image.yaml "not an image"
  # shellcheck disable=SC2059
  printf "${pod}"'    - image: "@"\n' > "$F/clusters/_template/fixture-raw/not-an-image.yaml"
  notimg raw clusters/_template/fixture-raw/not-an-image.yaml "@"
  rm "$F/clusters/_template/fixture-raw/not-an-image.yaml"
  cp "$F/infra/providers/_shared/k3s-images/v9.9.9+k3s1.txt" "${WORK}/k3s.keep"
  printf -- '---\n' >> "$F/infra/providers/_shared/k3s-images/v9.9.9+k3s1.txt"
  notimg k3s "infra/providers/_shared/k3s-images/v9.9.9[+]k3s1.txt" "---"
  cp "${WORK}/k3s.keep" "$F/infra/providers/_shared/k3s-images/v9.9.9+k3s1.txt"
  cp "$F/infra/providers/_shared/cloudinit-control-plane.tftpl" "${WORK}/cloudinit.keep"
  printf 'for img in \\\n  docker.io/library/fixture:1 \\\n  --- \\\n  ; do\n' >> "$F/infra/providers/_shared/cloudinit-control-plane.tftpl"
  notimg phase0 infra/providers/_shared/cloudinit-control-plane.tftpl "---"
  cp "${WORK}/cloudinit.keep" "$F/infra/providers/_shared/cloudinit-control-plane.tftpl"
  cp "$F/clusters/_template/bootstrap-kit/02-fixture-base.yaml" "${WORK}/base.keep"
  sed -i 's#image: ghcr.io/openova-io/openova/fixture-base:kit1#image: "---"#' "$F/clusters/_template/bootstrap-kit/02-fixture-base.yaml"
  notimg kit "clusters/_template/bootstrap-kit/02-fixture-base.yaml" "---"
  cp "${WORK}/base.keep" "$F/clusters/_template/bootstrap-kit/02-fixture-base.yaml"

  echo "== self-test: the parts of a chart are fetched once for all sets of values =="
  # A helm in front of the real one that logs each fetch. `part` can be built, `gone` cannot.
  RH="$(command -v helm)"; mkdir -p "${WORK}/hbin" "$F/platform/part/lib/templates" "$F/platform/part/chart/templates" "$F/platform/gone/chart/templates"
  printf '#!/usr/bin/env bash\nif [ "${1:-} ${2:-}" = "dependency build" ]; then echo "${PWD##*/platform/}" >> "%s"; fi\nexec "%s" "$@"\n' "${WORK}/fetches" "$RH" > "${WORK}/hbin/helm"; chmod +x "${WORK}/hbin/helm"
  printf 'apiVersion: v2\nname: part-lib\nversion: 1.0.0\n' > "$F/platform/part/lib/Chart.yaml"
  printf 'apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: part-lib\n' > "$F/platform/part/lib/templates/cm.yaml"
  printf 'apiVersion: v2\nname: bp-part\nversion: 1.0.0\ndependencies:\n  - name: part-lib\n    version: 1.0.0\n    repository: file://../lib\n' > "$F/platform/part/chart/Chart.yaml"
  sed 's/bp-part/bp-gone/; s#file://../lib#file://../absent#' "$F/platform/part/chart/Chart.yaml" > "$F/platform/gone/chart/Chart.yaml"
  for img in part gone; do
    # shellcheck disable=SC2059
    printf "${pod}"'    - image: ghcr.io/openova-io/openova/fixture-%s:1\n' "$img" > "$F/platform/$img/chart/templates/pod.yaml"
    # The value `set` differs from set to set: a chart with the same values in both is rendered once.
    sed "s/bp-fixture/bp-$img/g; s/fixture-base/fixture-$img/g; s/^    enabled: true\$/&\n    set: \"\${FIXTURE_ENABLED:-false}\"/" "$F/clusters/_template/bootstrap-kit/02-fixture-base.yaml" > "$F/clusters/_template/bootstrap-kit/9-$img.yaml"
  done
  cp "$F/clusters/_template/bootstrap-kit/kustomization.yaml" "${WORK}/kust.keep"; : > "${WORK}/fetches"
  echo '  - 9-part.yaml' >> "$F/clusters/_template/bootstrap-kit/kustomization.yaml"
  out="$(PATH="${WORK}/hbin:$PATH" ls1)"; rc=$?
  expect "a chart with a part renders for both sets" 0 "$rc" "^ghcr.io/openova-io/openova/fixture-part:1$" "$out"
  expect "  and its part is fetched once" 0 "$rc" "^1$" "$(grep -c '^part/chart$' "${WORK}/fetches")"
  echo '  - 9-gone.yaml' >> "$F/clusters/_template/bootstrap-kit/kustomization.yaml"; : > "${WORK}/fetches"
  out="$(PATH="${WORK}/hbin:$PATH" ls1)"; rc=$?
  expect "a part that cannot be fetched FAILS the list" 2 "$rc" "its dependencies could not be built" "$out"
  expect "  and is not fetched again for the second set (one fetch, and one more with the repositories added)" 2 "$rc" "^2$" "$(grep -c '^gone/chart$' "${WORK}/fetches")"
  { cat "${WORK}/kust.keep"; echo '  - 9-part.yaml'; } > "$F/clusters/_template/bootstrap-kit/kustomization.yaml"

  echo "== self-test: the list signed with a release is read, and one that does not fit is refused =="
  git -C "$F" init -q && git -C "$F" -c user.name=fixture -c user.email=fixture@example.test -c commit.gpgsign=false commit -q --allow-empty -m fixture
  at="$(git -C "$F" rev-parse HEAD)"; RC_ID="20260101T000000Z-${at:0:7}"; SR="${WORK}/signed"; mkdir -p "$SR"
  ls1 2>/dev/null | grep -v '^  ℹ ' | LC_ALL=C sort -u > "$SR/built"
  # Stand-ins: an origin that serves what $SR holds, and a cosign that finds the one
  # manifest named in $SR/good signed, and only by the public key of this repository.
  cat > "$SR/oras" <<'EOF'
#!/usr/bin/env bash
d="$(dirname "$0")"
case "$1" in
  resolve) [ -s "$d/manifest" ] || { echo "Error: failed to resolve digest: $2: not found" >&2; exit 1; }; echo "sha256:$(sha256sum < "$d/manifest" | cut -d' ' -f1)" ;;
  manifest) cat "$d/manifest" ;;
  blob) cat "$d/images" ;;
  *) exit 9 ;;
esac
EOF
  cat > "$SR/cosign" <<'EOF'
#!/usr/bin/env bash
d="$(dirname "$0")"
[ "$1 $2" = "verify --key" ] && [[ "$3" = */keys/release-cosign.pub ]] && [ "${*: -1}" = "ghcr.io/openova-io/release-candidates/catalyst-images@$(cat "$d/good")" ]
EOF
  chmod +x "$SR/oras" "$SR/cosign"
  put() { # put: $SR/images becomes the candidate's list at the stand-in origin
    printf '{"layers":[{"digest":"sha256:%s"}]}' "$(sha256sum < "$SR/images" | cut -d' ' -f1)" > "$SR/manifest"
  }
  sign() { echo "sha256:$(sha256sum < "$SR/manifest" | cut -d' ' -f1)" > "$SR/good"; }
  rel() { ORAS="$SR/oras" COSIGN="$SR/cosign" PATH="${WORK}/hbin:$PATH" ls1 "$@"; }
  out="$(ls1 --release-list "$RC_ID" 2>/dev/null | grep -v '^  ℹ ')"; rc=$?
  expect "the list as the train signs it names its candidate" 0 "$rc" "^# candidate ${RC_ID}$" "$out"
  expect "  and its commit" 0 "$rc" "^# commit ${at}$" "$out"
  expect "  and below its three lines it is the list built here" 0 0 "^same$" "$(tail -n +4 <<< "$out" | cmp -s - "$SR/built" && echo same)"
  printf '%s\n' "$out" > "$SR/images"; put; sign; : > "${WORK}/fetches"
  rm -rf "$F/platform/part/chart/charts" "$F/platform/part/chart/Chart.lock"
  out="$(rel --release "$RC_ID")"; rc=$?
  expect "the signed list is read" 0 "$rc" "^  ℹ the image list signed with the candidate ${RC_ID}: $(wc -l < "$SR/built") image(s)" "$out"
  expect "  and is identical to the one built here" 0 0 "^same$" "$(grep -v '^  ℹ ' <<< "$out" | cmp -s - "$SR/built" && echo same)"
  expect "  and nothing is fetched or built for it" 0 "$rc" "^0$" "$(grep -c . "${WORK}/fetches")"
  sed -i '4i ghcr.io/aaa/forged:1' "$SR/images"; put
  out="$(rel --release "$RC_ID")"; rc=$?
  expect "a list the release key did not sign is REFUSED" 2 "$rc" "^IMAGE-PATH FAIL 0/0: the image list of the candidate ${RC_ID} is refused: .*does not verify with the release key" "$out"
  lacks "  and none is built in its place" "source kit" "$out"
  out="$(ls1 --release-list "$RC_ID" 2>/dev/null | grep -v '^  ℹ ' | sed '2s/20260101/20250101/')"; printf '%s\n' "$out" > "$SR/images"; put; sign
  out="$(rel --release "$RC_ID")"; rc=$?
  expect "a signed list of another candidate is REFUSED" 2 "$rc" "^IMAGE-PATH FAIL 0/0: .* is the image list of the candidate \"20250101T000000Z-${at:0:7}\", not of ${RC_ID}" "$out"
  sed -i -e "2s/20250101/20260101/" -e "3s/.*/# commit ${at:0:7}$(printf '0%.0s' {1..33})/" "$SR/images"; put; sign
  out="$(rel --release "$RC_ID")"; rc=$?
  expect "a signed list of another commit than the tree's is REFUSED" 2 "$rc" "^IMAGE-PATH FAIL 0/0: the image list of the candidate ${RC_ID} is of another commit" "$out"
  out="$(rel --release 20260101T000000Z-0000000)"; rc=$?
  expect "a tree that is not the candidate's is REFUSED" 2 "$rc" "^IMAGE-PATH FAIL 0/0: the tree given by --root is at the commit ${at}, not at the one of the candidate" "$out"
  rm "$SR/manifest"
  out="$(rel --release "$RC_ID")"; rc=$?
  expect "a candidate without a list has it built here, and the run says so" 0 "$rc" "^  ℹ the candidate ${RC_ID} has no signed image list: built here from its tree$" "$out"
  expect "  the whole list" 0 0 "^same$" "$(grep -v '^  ℹ ' <<< "$out" | LC_ALL=C sort -u | cmp -s - "$SR/built" && echo same)"
  out="$(rel --release "$RC_ID" --sources kit)"; rc=$?
  expect "a reduced list of a release is a usage error" 2 "$rc" "^usage error: --release goes with" "$out"

  rm "$F/infra/providers/_shared/k3s-images/v9.9.9+k3s1.txt"
  out="$(ls1)"; rc=$?
  expect "a source that yields no image FAILS the list" 2 "$rc" "^IMAGE-PATH FAIL 0/0: the source 'k3s' yielded no image" "$out"
  echo ""
  if [ "$st_fail" -ne 0 ]; then echo "SELF-TEST FAILED — the image-path check is broken." >&2; exit 1; fi
  echo "SELF-TEST PASSED — builds the map the modules build, walks index, child, config and every layer with the node's login, waits for a blob that is not cached yet and holds the request of one the cache is still fetching, walks the cache of a new installation before one exists, fills at once by a GET at the origin registry itself a blob only a GET fills (within its byte bound), says what it leaves unfilled by design, and never sends that GET to a registry the origin proxies, names a damaged cache entry and a first-party image missing at the origin, refuses to run without a credential, lists one image of each source, and fails a list that holds a line that is not an image reference, fetches the parts of a chart once for all sets of values, and reads the list signed with a release, refusing one whose signature, candidate or commit does not fit."
  exit 0
fi

# ─── List only ────────────────────────────────────────────────────────────
LIST="${WORK}/images.txt"
if [ "$MODE" = "list" ]; then
  take_image_list "$LIST"; rc=$?
  if [ "$rc" -eq 0 ] && [ -n "$RELEASE_LIST" ]; then head="$(release_commit "$RELEASE_LIST")"; rc=$?; fi
  cat "${WORK}/counts" >&2
  [ "$rc" -eq 0 ] || exit 2
  if [ -n "$RELEASE_LIST" ]; then
    # The form release-publish reads: its order is the one of the bytes.
    printf '# catalyst-images/v1\n# candidate %s\n# commit %s\n' "$RELEASE_LIST" "$head"
    LC_ALL=C sort -u "$LIST"
    exit 0
  fi
  cat "$LIST"
  exit 0
fi

# ─── The node's resolution table ──────────────────────────────────────────
# The map the module builds from the installation's own variables document,
# in its pre-fire view.
if [ "$FILL" = "1" ]; then
  [ "${HARBOR_ROBOT_USER:-$(node_user "$MIRROR_TF")}" = "$(node_user "$MIRROR_TF")" ] \
    || { echo "IMAGE-PATH FAIL 0/0: --fill reads with the node's pull-only login ($(node_user "$MIRROR_TF")), HARBOR_ROBOT_USER names another one"; exit 2; }
  cache="$(sed -n -E 's/^const projectRegistry = "(https?:\/\/[^"\/]+)"$/\1/p' "${LIST_ROOT}/${CACHE_SOURCE}" 2>/dev/null)"
  [ -n "$cache" ] || cache="$(sed -n -E 's/^const legacyOriginRegistry = "(https?:\/\/[^"\/]+)"$/\1/p' "${LIST_ROOT}/${PARENT_SOURCE}" 2>/dev/null)"
  [ -n "$cache" ] || { echo "IMAGE-PATH FAIL 0/0: no address of the cache in the tree given by --root (projectRegistry in ${CACHE_SOURCE}, legacyOriginRegistry in ${PARENT_SOURCE})"; exit 2; }
  tftest_document "$(dirname "$MIRROR_TF")/tests/multi_region.tftest.hcl" > "${WORK}/module-doc.json" \
    && fill_document "${WORK}/module-doc.json" "$cache" | jq -s -e '{variables: (.[0] | objects)}' > "${WORK}/fill.json" \
    || { echo "IMAGE-PATH FAIL 0/0: could not build the variables document of a new installation from the module's test"; exit 2; }
  HW_TFVARS="${WORK}/fill.json"
fi
[ -n "${HW_TFVARS:-}" ] && [ -s "${HW_TFVARS}" ] \
  || { echo "IMAGE-PATH FAIL 0/0: no variables document (set HW_TFVARS to the installation's tofu.auto.tfvars.json; the node registry map is built from its .variables)"; exit 2; }
jq -e '.variables | objects' "$HW_TFVARS" > "${WORK}/variables.json" 2>/dev/null \
  && MIRRORS="$(node_map "${WORK}/variables.json" "$MIRROR_TF" 1)" \
  && PROXIES="$(proxy_projects "${WORK}/variables.json")" \
  || { echo "IMAGE-PATH FAIL 0/0: could not build the node registry map from .variables of $HW_TFVARS with the hosted rewrites of $MIRROR_TF"; exit 2; }
PROBE_ORIGIN="$(fill_origin)"
export PROBE_MIRRORS="$MIRRORS" PROBE_PROXY_PROJECTS="$PROXIES" PROBE_ORIGIN

if [ "$MODE" = "resolve" ]; then "$TOOL" resolve "$RESOLVE_REF"; exit $?; fi

# ─── Image list ───────────────────────────────────────────────────────────
if [ -n "$IMAGES_FILE" ]; then
  [ -s "$IMAGES_FILE" ] || { echo "IMAGE-PATH FAIL 0/0: no images extracted (--images file '$IMAGES_FILE' is empty or missing)"; exit 2; }
  sed '/^$/d' "$IMAGES_FILE" | sort -u > "$LIST"
  leave_to_origin "$LIST" || exit 2
else
  take_image_list "$LIST"; rc=$?
  cat "${WORK}/counts"
  [ "$rc" -eq 0 ] || exit 2
fi

# ─── The node's credential (never printed) ────────────────────────────────
NODE_USER="${HARBOR_ROBOT_USER:-$(node_user "$MIRROR_TF")}"
if [ -z "${HARBOR_ROBOT_TOKEN:-}" ]; then
  HARBOR_ROBOT_TOKEN="$(jq -r '.harbor_robot_token // empty' "$HW_TFVARS" 2>/dev/null)"
fi

echo "Probing $(wc -l < "$LIST") image ref(s) along the node's own mirror path (index -> linux/amd64 child -> config and every layer) as ${NODE_USER:-?} …"
run_probe "${NODE_USER:-}" "${HARBOR_ROBOT_TOKEN:-}" "$LIST"
exit $?
