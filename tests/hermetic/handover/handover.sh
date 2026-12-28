#!/usr/bin/env bash
# handover.sh - the hand-over scenario: a fixture parent, and two regions of the local provider
# pack bootstrapped against it (part 1, SOV-210); the parent's API, PowerDNS, mail catcher and S3
# store, the flip started by its start route, and the lifecycle checks of the suite (part 2,
# SOV-212). tests/hermetic/handover/Makefile runs it; the job handover-hermetic of
# .github/workflows/conformance-local.yaml runs the Makefile.
#
#   bash tests/hermetic/handover/handover.sh parent
#   bash tests/hermetic/handover/handover.sh bootstrap
#   bash tests/hermetic/handover/handover.sh handover
#   bash tests/hermetic/handover/handover.sh assert
#   bash tests/hermetic/handover/handover.sh evidence
#   bash tests/hermetic/handover/handover.sh down
#   bash tests/hermetic/handover/handover.sh --self-test
#
# parent     The fixture parent: an OCI registry named registry.parent.test (PARENT_HOST) that holds
#            a fixture release, signed with a fixture key. In order:
#            - one fixture certificate authority, and a server certificate of PARENT_HOST it signs;
#            - a fixture cosign key pair (no password), and a second pair the signature must refuse;
#            - the registry: a container PARENT of REGISTRY_IMAGE on the host's default bridge,
#              serving TLS on 443; this host reaches it by its name through one line of /etc/hosts
#              (marked HOSTS_MARK, written with sudo -n);
#            - the fixture source: the files of HEAD that release-build reads (clusters/_template,
#              infra/providers, the value sets), pruned by prune_tree to the reduced kit of
#              fixtures/kit (tools/guards/cmd/handover-kit) and the local pack, committed in a
#              scratch repository;
#            - the fixture release: sovereign-ops release-build, built from this tree, run on that
#              commit at VERSION in channel CHANNEL: release.yaml (the bill of materials) and an OCI
#              layout with the kit artifact and the provider pack of the local pack;
#            - the push: release.yaml as <REGISTRY_PATH_RELEASE>/catalyst-bom with the tags VERSION
#              and CHANNEL (one layer), every artifact of the layout under its reference name, and
#              every chart, image, Crossplane package and OpenTofu provider of release.yaml copied by
#              digest from its source (source_of) to its path with its tags; then the images the
#              pack's machines pull and no release lists: the k3s images of the k3s version of the
#              local module (k3s-images.txt of that k3s release) and fixtures/extra-images.txt. A copy
#              is tried COPY_ATTEMPTS times; each copy that fails is named and the step fails;
#            - the signature: catalyst-bom and catalyst-kit signed by digest with the fixture key; the
#              step passes only when cosign verifies both with the fixture public key and refuses
#              both with the second key;
#            - the parent's other services (SOV-212), each a container on the default bridge with
#              a fixture credential under DIR/keys, each probed so that it takes the credential and
#              refuses another: the parent's API (API, handover-stub of tools/guards, serving TLS
#              on 443 at API_HOST under API_BASE with a certificate of the fixture CA, over the
#              store folder DIR/stores), PowerDNS (PDNS, its API on 8081 at PDNS_HOST; pdns_probe),
#              a mail catcher (MAIL, SMTP on 1025 with a login and its API on 8025 at MAIL_HOST;
#              mail_probe) and an S3 store (S3, on 8333 at S3_HOST; handover-stub s3-probe creates
#              the bucket S3_BUCKET). This host reaches each by its name through a line of
#              /etc/hosts, as the registry;
#            - the parent's hand-over key pair (handover-stub parent-key): the private half
#              DIR/keys/handover-parent.key signs the calls of the step handover, the public half
#              DIR/keys/handover-parent.jwk goes to the pack at bootstrap.
#            It writes DIR/parent.env (the digests, the version, the addresses and the URLs of the
#            services; never a credential).
# bootstrap  Brings up two regions of the local pack (scripts/local-pack.sh up) with the reduced
#            kit fixtures/kit (in the kit artifact of the tree that the pack builds and signs with the
#            fixture release key, up --kit-key, SOV-510), the variables document of the contract fixture with the lines of
#            variables_file (fixtures/variables.env and the fixture CA, public key and version), and
#            the node registry mirror fixtures/registries.yaml, which sends every pull of a machine
#            to the fixture parent, with no other endpoint. The parent's public hand-over key goes in
#            as the module input handover_jwt_public_key, as a parent gives it to a Sovereign it
#            provisions (the environment variable TF_VAR_handover_jwt_public_key). Right after the apply, up calls
#            `handover.sh attach <network> <machine>...`: the registry and the parent's services join
#            the pack's network, each under its name, and every machine gets the fixture CA at
#            PARENT_CA_ON_MACHINE and a line of /etc/hosts that names PARENT_HOST at the registry's
#            address on that network (HOSTS_ADD): the reduced kit holds the DNS front, so up gives
#            every machine the host's upstream name servers in place of Docker's resolver
#            (resolver_plan of local-pack.sh), and only Docker's resolver knows the names of the
#            pack's network. Then, in each region, the k3s CoreDNS resolves each name of the
#            parent to its address there (coredns_entry; the key
#            COREDNS_KEY of ConfigMap kube-system/coredns-custom, written by server-side apply as the
#            field manager FIELD_MANAGER), and the step waits until every HelmRelease of the reduced
#            kit is Ready in each region, or suspended in that region by the kit (kit_suspends: a
#            release whose spec.suspend in the kit is a variable that is "true" in the region's
#            ConfigMap flux-system/sovereign-variables, suspended_here; in the primary region the
#            kit suspends none), within READY_LIMIT seconds (ready_judge). It prints the releases
#            that are not Ready every 2 minutes, and all of them when the limit ends the wait.
#            Environment: BRANCH and COMMIT (the commit under test; default the HEAD of this tree),
#            CHANGED (a file of changed paths for up --changed, optional), GHCR_USER and GHCR_TOKEN
#            (the pack's pull credential; see scripts/local-pack.sh).
# handover   The flip (SOV-212). The console of the primary region answers with the owner session
#            (scripts/local-pack.sh discovery, which also starts its port forward again); the
#            parent's API is given the child: handover-stub seed writes the deployment of the pack,
#            handed over and holding everything, with a release token and an owner session (each
#            under DIR/keys), and handover-stub api-probe checks that the API holds it and refuses
#            what the parent refuses. Then the parent's courier role at hand-over (deliver_peer): the
#            kubeconfig of region B goes to the primary through POST
#            /api/v1/sovereign/secondary-kubeconfig, as the parent sends it: with a token signed by
#            its hand-over key (without one the route must answer 401), and before the flip
#            region A must hold it as the step Jobs read it and a pod of the cutover's namespace
#            must list the namespaces of region B with it (check_peer). Then POST
#            /api/v1/sovereign/cutover/start of the console must answer 200 (its code and body are
#            logged), and GET /api/v1/sovereign/cutover/status is read every 15 seconds until
#            handover_judge ends the wait (follow_flip): the flip completed (every step success:
#            pass), failed (fail: a failedStep that names no step, a step failed for good, or a
#            status unchanged for STALL_LIMIT seconds while no step runs), or HANDOVER_LIMIT
#            seconds passed (fail). It prints one line per step, "<region> <step> <result>
#            <seconds>", every 2 minutes and at the end, with each step of
#            fixtures/handover-steps.txt that the chain does not have yet as absent and the story
#            that adds it, and, on a failure, why. The variables (fixtures/variables.env) set
#            HANDOVER_AUTO to false, so nothing but this route starts the flip, and
#            HANDOVER_HOLD_SECONDS to 30.
# assert     The lifecycle checks (SOV-212): the gate suite tests/acceptance/sovereign, as built by
#            scripts/local-pack.sh up, runs on the pack with --run-in local and a manifest of the
#            checks of the area SOV only (assert_manifest of scripts/acceptance-gate.py export), so
#            the suite runs each of them that lists local, is expected-fail or required and is a
#            Go file of the suite. assert_plan prints which it runs and, as not-built, which list
#            local and are not built yet. Exit status of the suite: 0 when its discovery steps and
#            every required check pass (an expected-fail check may fail).
# evidence   The scenario's record of the flip, before down, whatever the outcome; per region
#            under DIR/evidence/<region>: the status ConfigMap self-sovereign-cutover-status, every
#            ConfigMap with the label bp.openova.io/cutover-order, the Secret PEER_SECRET by its
#            name and key names (never a value), the Jobs and pods of CUTOVER_NS described with
#            their events, the events of CUTOVER_NS, the network policies of every namespace, and
#            the log of catalyst-api since the start request (DIR/cutover-start-time). Exit 0.
# down       Removes the registry container and its volume, the parent's services, the lines of
#            /etc/hosts, and then the pack (scripts/local-pack.sh down). Exit status of the pack's
#            down.
#
# DIR is HANDOVER_DIR, default $RUNNER_TEMP/handover or /tmp/handover. Requires bash, git, go, kubectl,
# docker, openssl, curl, jq, yq (v4), helm, oras and cosign; parent also needs sudo -n for the lines
# of /etc/hosts, assert python3 (the export of the gate manifest). --self-test needs bash, jq, yq,
# git, go and kubectl. Nothing publishes a port and nothing uses a node port: the machines reach the
# parent on the pack's own network.
# Exit codes: 0 pass; 1 fail; 2 wrong usage.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
HERE="tests/hermetic/handover"
KIT="$HERE/fixtures/kit"
DIR="${HANDOVER_DIR:-${RUNNER_TEMP:-/tmp}/handover}"
PACK="$ROOT/scripts/local-pack.sh"
PARENT_HOST="registry.parent.test"
PARENT="handover-parent-registry"
PARENT_VOLUME="handover-parent-data"
# SOV-510: the keys, the signature and its check are those of the local pack's kit
# (tests/hermetic/lib/kit-registry.sh), and so is the registry image.
# shellcheck source=tests/hermetic/lib/kit-registry.sh
. "$ROOT/tests/hermetic/lib/kit-registry.sh"
REGISTRY_IMAGE=$KR_REGISTRY_IMAGE
HOSTS_MARK="# handover-hermetic"
PARENT_CA_ON_MACHINE="/etc/rancher/k3s/parent-ca.pem"
# HOSTS_ADD: the program (sh -c, arguments <line> <file>) that attach runs in each machine: it
# appends the line to the file unless the file holds that line, compared literally and whole.
# shellcheck disable=SC2016
HOSTS_ADD='grep -qxF "$1" "$2" || echo "$1" >> "$2"'
VERSION="0.1.0"
CHANNEL="stable"
# The value set release-build reads first (its default): the registry paths and the proxy projects.
VALUES="tests/fixtures/variables/today.env"
COPY_ATTEMPTS=3
COPY_PARALLEL=6
READY_LIMIT=1800
COREDNS_KEY="parent-test.server"
FIELD_MANAGER="handover-hermetic"
# The parent's other services (SOV-212). The API is handover-stub run in REGISTRY_IMAGE.
API="handover-parent-api"
API_HOST="console.parent.test"
API_BASE="/sovereign"
PDNS="handover-parent-pdns"
PDNS_HOST="pdns.parent.test"
# docker.io/powerdns/pdns-auth-50:5.0.3, by the digest of its index.
PDNS_IMAGE="docker.io/powerdns/pdns-auth-50@sha256:1f136c4fa4f995279b43c6a8413dde05147cc9b74a437e188f92b0088c523a8d"
MAIL="handover-parent-mail"
MAIL_HOST="mail.parent.test"
MAIL_USER="handover-parent"
# docker.io/axllent/mailpit:v1.21.8, by the digest of its index.
MAIL_IMAGE="docker.io/axllent/mailpit@sha256:81370195cd4a0eab9604d17c2617a7525b0486f9365555253b6c5376c6350f1a"
S3="handover-parent-s3"
S3_HOST="s3.parent.test"
S3_ACCESS="handover-parent"
S3_BUCKET="handover-state"
# docker.io/chrislusf/seaweedfs:4.22, by the digest of its index.
S3_IMAGE="docker.io/chrislusf/seaweedfs@sha256:84429e5f21fad82246f5cfae7b39e9a17da18afb62f2b79c25ccd364ab02793b"
SERVICE_LIMIT=120
HANDOVER_LIMIT=3600
# A failed step that the API's reconciler has not taken up within this many seconds is final.
FAIL_GRACE=600
# A status that has not changed at all for this many seconds while no step runs is final. It is
# the longest time the cutover's own timings let the status stand still with no step running:
# the third repetition of a failed step waits 20 minutes (cutoverreconcile.DefaultPolicy: 5, 10,
# 20) and the reconciler acts on its 2-minute tick (defaultCutoverReconcileInterval of
# cutover_reconciler.go), and the engine's one silent wait, for the deployment record before
# its pre-step secondary-kubeconfigs, ends by the parent's import budget, also 20 minutes
# (defaultHandoverExportBudget of handover_export_retry.go), with a failedStep it writes. So
# 20 minutes and two ticks; a running step is never judged by it (a step's Job may run long).
STALL_LIMIT=1440
# The cutover's namespace (slot 06a targetNamespace; catalyst-api CATALYST_CUTOVER_NAMESPACE),
# where catalyst-api writes the status ConfigMap and the step Jobs and their Secret of the
# secondary regions' kubeconfigs (cutover_secondary_kubeconfigs.go, chart value
# secondaryRegions.kubeconfigSecretName), which they mount at /secondary-kubeconfigs.
CUTOVER_NS="catalyst"
PEER_SECRET="cutover-secondary-kubeconfigs"
# The pod that lists the namespaces of region B from region A before the flip (check_peer). The
# Secret must hold the delivered kubeconfig within PEER_LIMIT seconds: the primary's
# materializer writes it on the delivery's kick or on its 60-second tick
# (secondary_kubeconfig_secret_materializer.go). The pod must end within PEER_CHECK_LIMIT.
PEER_CHECK_POD="handover-peer-check"
PEER_LIMIT=120
PEER_CHECK_LIMIT=180

log() { echo "[handover $(date -u +%H:%M:%S)] $*"; }
die() { echo "handover: $*" >&2; exit 1; }
usage() { sed -n '8,14p' "${BASH_SOURCE[0]}" | sed 's/^# //' >&2; exit 2; }

# --- pure parts (covered by --self-test) -------------------------------------------------

# kit_slots <kustomization.yaml of the reduced kit>: the slot files of the shared kit it lists, by
# name, in its order. Exit 1 when it lists none.
kit_slots() {
  local out
  out=$(yq -r '.resources[] | select(test("/clusters/_template/bootstrap-kit/[^/]+$"))' "$1" | sed 's|.*/||') || return 1
  [ -n "$out" ] || return 1
  printf '%s\n' "$out"
}

# prune_tree <tree> <file of slot names>: makes an extracted tree the fixture source. Of
# clusters/_template/providers only the local pack's overlay stays, without local-path.yaml (its
# chart source is a GitRepository, which release-build refuses: no registry holds that chart by
# digest) and without the entry of that file in the overlay's kustomization.yaml; of
# infra/providers every pack folder (one with a pack.yaml) but local goes. Then, in
# clusters/_template/bootstrap-kit, only the named slot files stay, and with every slot file that
# goes, every file of clusters/_template that only removed files name goes too, to closure: a
# folder a removed Flux Kustomization applies, as clusters/_template/sovereign-object of slot 12b,
# whose Job takes its image tag from that slot's images entry (tools/guards/cmd/handover-kit
# -prune computes it, and refuses a removed file that names a path it cannot classify). Every
# path removed that way is printed. kustomization.yaml of bootstrap-kit lists the named slot
# files in the order of the file. Then both kustomization.yaml files must build (kubectl
# kustomize, with the load restrictor off as Flux runs it). Exit 1 when a named slot file is not
# in the tree, when handover-kit refuses the prune, or when either does not build after it.
prune_tree() {
  local t list kit own f d gone
  t=$(cd "$1" && pwd) && list=$(realpath "$2") || return 1
  kit="$t/clusters/_template/bootstrap-kit" own="$t/clusters/_template/providers/local/kit"
  while IFS= read -r f; do [ -f "$kit/$f" ] || return 1; done < "$list"
  for d in "$t"/clusters/_template/providers/*/; do
    [ "$(basename "$d")" = local ] || rm -rf "$d"
  done
  rm -f "$own/local-path.yaml"
  yq -i 'del(.resources[] | select(. == "local-path.yaml"))' "$own/kustomization.yaml" || return 1
  for d in "$t"/infra/providers/*/; do
    [ -f "$d/pack.yaml" ] && [ "$(basename "$d")" != local ] && rm -rf "$d"
  done
  gone=$(cd "$ROOT/tools/guards" && go run ./cmd/handover-kit -prune "$t" -keep "$list") || return 1
  while IFS= read -r f; do
    [ -n "$f" ] || continue
    case "$f" in clusters/_template/?* ) ;; *) return 1 ;; esac
    case "/$f/" in */../* | */./* ) return 1 ;; esac
    rm -rf "${t:?}/$f"
    echo "$f"
  done <<< "$gone"
  {
    printf 'apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n'
    sed 's/^/  - /' "$list"
  } > "$kit/kustomization.yaml"
  for d in "$kit" "$own"; do
    kubectl kustomize --load-restrictor LoadRestrictionsNone "$d" > /dev/null || return 1
  done
  return 0
}

# proxy_projects <value set>: the value of REGISTRY_PROXY_PROJECTS_JSON in it.
proxy_projects() { sed -n 's/^REGISTRY_PROXY_PROJECTS_JSON=//p' "$1" | tail -n 1; }

# value_of <value set> <key>: one value of a KEY=VALUE file.
value_of() { sed -n "s/^$2=//p" "$1" | tail -n 1; }

# source_of <kind> <path> <value set>: the reference (host/repository) an artifact of release.yaml
# is copied from. A chart: REGISTRY_HOST/<path>. A Crossplane package: xpkg.upbound.io under
# REGISTRY_PATH_XPKG. An OpenTofu provider: ghcr.io/openova-io/<path>, where the workflow
# mirror-tofu-providers publishes it. An image: the host whose proxy project (the value of
# REGISTRY_PROXY_PROJECTS_JSON, the first host in name order when two share one) is the first part of
# the path, then the rest of the path; a first-party image (openova-io/openova/...) is ghcr.io. Exit 1
# for any other path or kind.
source_of() {
  local kind=$1 p=$2 set=$3 first rest host
  case "$kind" in
    chart) echo "$(value_of "$set" REGISTRY_HOST)/$p" ;;
    xpkg) first=$(value_of "$set" REGISTRY_PATH_XPKG); [ -n "$first" ] && [ "${p#"$first"/}" != "$p" ] || return 1
      echo "xpkg.upbound.io/${p#"$first"/}" ;;
    tofu-provider) echo "ghcr.io/openova-io/$p" ;;
    image)
      case "$p" in openova-io/openova/*) echo "ghcr.io/$p"; return 0 ;; esac
      first=${p%%/*}; rest=${p#*/}
      [ "$rest" != "$p" ] || return 1
      host=$(proxy_projects "$set" | jq -r --arg p "$first" '[to_entries[] | select(.value == $p) | .key] | sort | .[0] // empty') || return 1
      [ -n "$host" ] || return 1
      echo "$host/$rest" ;;
    *) return 1 ;;
  esac
}

# dest_of <image reference>: the path in the fixture parent of an image the machines pull by that
# reference (a line of k3s-images.txt or of fixtures/extra-images.txt), by the rules of
# fixtures/registries.yaml: <proxy project of its host>/<repository>:<tag>. Exit 1 when the
# reference has no tag or its host has no proxy project.
dest_of() {
  local ref=$1 set=$2 host rest p
  host=${ref%%/*}; rest=${ref#*/}
  [ "$rest" != "$ref" ] && [[ "$rest" =~ :[A-Za-z0-9_][A-Za-z0-9._-]*$ ]] || return 1
  p=$(proxy_projects "$set" | jq -r --arg h "$host" '.[$h] // empty') || return 1
  [ -n "$p" ] || return 1
  echo "$p/$rest"
}

# variables_file <out> <CA file> <public key file>: fixtures/variables.env, then the fixture CA, the
# fixture public key (each base64 of the PEM) and the fixture version.
variables_file() {
  { grep -v -e '^#' -e '^$' "$ROOT/$HERE/fixtures/variables.env"
    printf 'ORIGIN_REGISTRY_CA_B64=%s\n' "$(base64 -w0 < "$2")"
    printf 'RELEASE_PUBLIC_KEY_B64=%s\n' "$(base64 -w0 < "$3")"
    printf 'RELEASE_VERSION=%s\n' "$VERSION"
  } > "$1"
}

# kit_releases <kit folder>: namespace/name of every HelmRelease of the kit, sorted.
kit_releases() {
  kubectl kustomize --load-restrictor LoadRestrictionsNone "$1" \
    | yq -N 'select(.kind == "HelmRelease") | .metadata.namespace + "/" + .metadata.name' | LC_ALL=C sort
}

# kit_suspends <kit folder>: the releases the kit suspends, and where. One line per HelmRelease
# of the kit whose spec.suspend is not false: "namespace/name VARIABLE" when it is a substitution
# ${VARIABLE...} of the region's variables (slot 13, the console, and slot 06a, the cutover:
# ${SECONDARY_HR_SUSPEND:=false}), "namespace/name *" when it is true in every region; sorted.
# Exit 1 when the kit does not build or a release suspends by any other value.
kit_suspends() {
  local out
  out=$(kubectl kustomize --load-restrictor LoadRestrictionsNone "$1" \
    | yq -o=json -I=0 'select(.kind == "HelmRelease")' \
    | jq -r '"^\\$\\{(?<v>[A-Z_][A-Z0-9_]*)(:=[^}]*)?\\}$" as $re
        | select((.spec.suspend // false) != false)
        | "\(.metadata.namespace)/\(.metadata.name) " + (if .spec.suspend == true then "*"
            elif (.spec.suspend | type) == "string" and (.spec.suspend | test($re)) then (.spec.suspend | capture($re).v)
            else error("\(.metadata.name): spec.suspend is \(.spec.suspend)") end)') || return 1
  [ -z "$out" ] || printf '%s\n' "$out" | LC_ALL=C sort
}

# suspended_here <file of kit_suspends>: stdin is the region's ConfigMap flux-system/sovereign-variables
# (`kubectl get -o json`), the values its kit is substituted with. Prints the namespace/name of
# every release the kit suspends in that region: one whose variable is "true" there (the template
# infra/providers/_shared/cloudinit-control-plane.tftpl sets SECONDARY_HR_SUSPEND to "true" only
# where the region's role is not primary), or one the kit suspends everywhere. Exit 2 when stdin
# is not a ConfigMap.
suspended_here() {
  jq -r --rawfile s "$1" '
    if .kind != "ConfigMap" then error("not a ConfigMap") else (.data // {}) end
    | . as $d
    | $s | split("\n")[] | select(. != "") | split(" ")
    | select(.[1] == "*" or $d[.[1]] == "true") | .[0]' || return 2
}

# ready_judge <file of namespace/name> <file of namespace/name the kit suspends here>: stdin is
# `kubectl get helmrelease -A -o json` of one region. Prints one line per named release that is
# absent, suspended where the kit does not suspend it (in the primary region the kit suspends
# none), or not suspended and not Ready=True (with the reason and message). Exit 0 when there is
# no such line. A release suspended where the kit suspends it (suspended_here) is not judged.
ready_judge() {
  local out
  out=$(jq -r --rawfile want "$1" --rawfile here "$2" '
    ($want | split("\n") | map(select(. != ""))) as $names
    | ($here | split("\n") | map(select(. != ""))) as $kit
    | (reduce .items[] as $h ({}; .[$h.metadata.namespace + "/" + $h.metadata.name] = $h)) as $by
    | $names[]
    | . as $n
    | $by[$n] as $h
    | if $h == null then "\($n): absent"
      elif ($h.spec.suspend // false) then
        (if any($kit[]; . == $n) then empty else "\($n): suspended, where the kit does not suspend it" end)
      else ([$h.status.conditions[]? | select(.type == "Ready")][0]) as $c
        | if ($c.status // "") == "True" then empty
          else "\($n): Ready=\($c.status // "none") \($c.reason // "") \(($c.message // "") | .[0:200])" end
      end') || return 2
  [ -z "$out" ] && return 0
  printf '%s\n' "$out"
  return 1
}

# k3s_version_of <variables.tf>: the default of the local module's input k3s_version.
k3s_version_of() {
  awk '/^variable "k3s_version"/ {v = 1} v && /default *=/ {gsub(/.*= *"|".*/, ""); print; exit}' "$1"
}

# coredns_entry <address> <name> [<address> <name>]...: the ConfigMap kube-system/coredns-custom
# with the one key COREDNS_KEY: a server block of the zone parent.test that answers each name of
# the fixture parent with its address. Exit 1 on an address that is not IPv4, a name outside the
# zone parent.test, or no pair.
coredns_entry() {
  local lines=""
  [ $# -ge 2 ] && [ $(( $# % 2 )) = 0 ] || return 1
  while [ $# -gt 0 ]; do
    [[ "$1" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]] && [[ "$2" =~ ^[a-z0-9-]+\.parent\.test$ ]] || return 1
    lines+="            $1 $2"$'\n'
    shift 2
  done
  printf 'apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: coredns-custom\n  namespace: kube-system\ndata:\n'
  printf '  %s: |\n    parent.test:53 {\n        hosts {\n%s        }\n    }\n' "$COREDNS_KEY" "$lines"
}

# services: one line "<container> <name>" per container of the fixture parent, the registry first.
services() {
  printf '%s %s\n' "$PARENT" "$PARENT_HOST" "$API" "$API_HOST" "$PDNS" "$PDNS_HOST" "$MAIL" "$MAIL_HOST" "$S3" "$S3_HOST"
}

# handover_judge <region> <file of the target steps> <now, seconds since 1970> [<seconds the
# status has not changed, default 0>]: stdin is the answer of GET /api/v1/sovereign/cutover/status.
# Prints one line per step of the answer, "<region> <step> <result> <seconds>" (result pending while
# the step has none; seconds from its start to its end, "-" until it ends), then "<region> <step>
# absent -" for each step of the file that the answer does not list, with "not built yet (<story>)"
# when the file names the story that adds it (a line "<step> <story>"); an absent step is never
# waited for. Exit 0 when the flip completed: cutoverComplete is true and every step, of one at
# least, is success. Exit 1 when it failed, with a last line "<region> failed: <why>" that carries
# failedStep and lastError: the top-level failedStep names no step of the answer (the engine
# stopped outside its steps, as in its pre-step secondary-kubeconfigs: at once); the status has not
# changed for STALL_LIMIT seconds while no step is running; or a step failed and the API's
# reconciler has spent its repetitions of it (raw.autoRetryHalted "true"), or it failed FAIL_GRACE
# seconds ago or more and the reconciler has not taken it up (raw.autoRetryStep is another step).
# Exit 3 while the flip goes on. Exit 2 when stdin is not a status answer.
handover_judge() {
  local s v
  s=$(cat)
  printf '%s' "$s" | jq -r --arg region "$1" --rawfile want "$2" '
    def secs: if (. // "") == "" then null else (sub("\\.[0-9]+"; "") | fromdateiso8601) end;
    if (.steps | type) != "array" then error("not a status answer") else . end
    | [.steps[].name] as $names
    | (.steps[] | "\($region) \(.name) \(if (.result // "") == "" then "pending" else .result end) \((.startedAt | secs) as $b | (.finishedAt | secs) as $e | if $b != null and $e != null then $e - $b else "-" end)"),
      ($want | split("\n")[] | select(. != "" and (startswith("#") | not)) | [splits(" +") | select(. != "")] | select(length > 0)
        | .[0] as $w | (.[1] // "") as $story | select($names | index($w) | not)
        | "\($region) \($w) absent -" + (if $story != "" then " not built yet (\($story))" else "" end))' \
    || return 2
  v=$(printf '%s' "$s" | jq -r --argjson now "$3" --argjson quiet "${4:-0}" --argjson grace "$FAIL_GRACE" --argjson stall "$STALL_LIMIT" '
    def secs: if (. // "") == "" then null else (sub("\\.[0-9]+"; "") | fromdateiso8601) end;
    def why: "failedStep \(.failedStep // "" | if . == "" then "-" else . end)"
      + (.lastError // "" | gsub("[\r\n]+"; " ") | .[0:1000] | if . == "" then "" else ", lastError: \(.)" end);
    ([.steps[] | select(.result == "failed")] | .[0]) as $f
    | (if $f == null then 0 else $now - (($f.finishedAt | secs) // $now) end) as $age
    | (.failedStep // "") as $top
    | if .cutoverComplete == true and (.steps | length) > 0 and all(.steps[]; .result == "success") then "complete"
      elif $top != "" and ([.steps[].name] | index($top) | not) then "failed the engine stopped outside its steps; \(why)"
      elif all(.steps[]; .result != "running") and $quiet >= $stall then "failed the status has not changed for \($quiet)s (bound \($stall)s) and no step is running; \(why)"
      elif $f == null then "running"
      elif (.raw.autoRetryHalted // "") == "true" then "failed step \($f.name) failed and the API spent its repetitions; \(why)"
      elif (.raw.autoRetryStep // "") != $f.name and $age >= $grace then "failed step \($f.name) failed \($age)s ago and the API did not take it up; \(why)"
      else "running" end') || return 2
  case "$v" in
    complete) return 0 ;;
    failed\ *) echo "$1 failed: ${v#failed }"; return 1 ;;
    *) return 3 ;;
  esac
}

# bringup_judge: stdin is the data of the status ConfigMap self-sovereign-cutover-status as JSON.
# The bring-up drivers read the cloud key from flux-system/cloud-credentials; parent-release
# revokes the bootstrap key only once they run on the own key (credential-revoke's stages store
# and propagate), and records release.bringUpPropagatedAt as propagate passes. Exit 0 when
# credential-revoke is not done yet, or is done and either the pack declares no bootstrap key
# (pivot.bootstrapSecretKeys {} and pivot.bringUpReaders []) or the drivers were seen on the own
# key; exit 1 with the reason otherwise: a step that revoked without that wait, or a pivot that
# recorded no bring-up readers. Exit 2 when stdin is not such data.
bringup_judge() {
  local v
  v=$(jq -r '
    if type != "object" then error("not the data of a ConfigMap") else . end
    | (.["pivot.bootstrapSecretKeys"] // "") as $keys | (.["pivot.bringUpReaders"] // "") as $readers
    | if (.["release.credential-revoke"] // "") != "done" then "ok credential-revoke has not run"
      elif $readers == "" then "failed the ownership pivot recorded no bring-up readers (pivot.bringUpReaders): the step cannot have waited for the drivers"
      elif $keys == "{}" and $readers == "[]" then "ok the pack declares no bootstrap key"
      elif $keys == "{}" then "failed the pack declares no bootstrap key and lists bring-up readers"
      elif (.["release.bringUpPropagatedAt"] // "") == "" then "failed credential-revoke is done and the bring-up drivers were never seen on the own key before the revoke"
      else "ok the bring-up drivers ran on the own key at \(.["release.bringUpPropagatedAt"]) before the revoke" end') || return 2
  echo "${v#* }"
  case "$v" in ok\ *) return 0 ;; *) return 1 ;; esac
}

# server_host <kubeconfig>: the IPv4 address of its API server (the host of its one server line).
# Exit 1 when the server is not an IPv4 address or there is not exactly one.
server_host() {
  local h
  h=$(sed -n 's|^ *server: *https://\([^:/]*\).*|\1|p' "$1") || return 1
  [[ "$h" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]] || return 1
  echo "$h"
}

# peer_body <deployment id> <region key> <kubeconfig> <node address>: the JSON body the parent
# posts to POST /api/v1/sovereign/secondary-kubeconfig of the primary for one peer region
# (lifecycle.ForwardBody of products/catalyst/bootstrap/api: deploymentId, regionKey,
# kubeconfigYaml and nodeInternalIp, the address the primary's pods reach the region's API
# server at; the receiver puts it in the server line). The kubeconfig is carried whole.
peer_body() {
  jq -n --arg id "$1" --arg rk "$2" --rawfile kc "$3" --arg ip "$4" \
    '{deploymentId: $id, regionKey: $rk, kubeconfigYaml: $kc, nodeInternalIp: $ip}'
}

# peer_check_pod <image> <key>: the pod (JSON) that lists the namespaces of the peer region from
# the cutover's namespace with the key <key> of the Secret PEER_SECRET, mounted as the step Jobs
# mount it (platform/self-sovereign-cutover/chart/templates/05-flux-gitrepository-patch-job.yaml:
# /secondary-kubeconfigs, read only, user 1001, read-only root, /tmp an emptyDir), in the image of
# the step Jobs' kubectl.
peer_check_pod() {
  jq -n --arg image "$1" --arg key "$2" --arg ns "$CUTOVER_NS" --arg secret "$PEER_SECRET" --arg name "$PEER_CHECK_POD" '{
    apiVersion: "v1", kind: "Pod",
    metadata: {name: $name, namespace: $ns, labels: {"app.kubernetes.io/name": $name, "app.kubernetes.io/part-of": "handover-hermetic"}},
    spec: {
      restartPolicy: "Never", automountServiceAccountToken: false, activeDeadlineSeconds: 120,
      containers: [{
        name: "list", image: $image,
        command: ["kubectl", "--kubeconfig", ("/secondary-kubeconfigs/" + $key), "--request-timeout=20s", "get", "namespaces", "-o", "name"],
        env: [{name: "HOME", value: "/tmp"}],
        resources: {requests: {cpu: "50m", memory: "64Mi"}, limits: {memory: "256Mi"}},
        securityContext: {runAsNonRoot: true, runAsUser: 1001, allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: {drop: ["ALL"]}},
        volumeMounts: [{name: "tmp", mountPath: "/tmp"}, {name: "secondary-kubeconfigs", mountPath: "/secondary-kubeconfigs", readOnly: true}]
      }],
      volumes: [{name: "tmp", emptyDir: {}}, {name: "secondary-kubeconfigs", secret: {secretName: $secret}}]
    }}'
}

# assert_manifest: stdin is the gate manifest (scripts/acceptance-gate.py export); stdout the same
# with the checks of the area SOV only.
assert_manifest() {
  jq -e 'if (.checks | type) != "array" then error("not a gate manifest") else .checks |= map(select(.owner == "SOV")) end'
}

# assert_plan: stdin is the gate manifest. One line per check of the area SOV that lists local:
# "run <id> <state>" when the suite runs it (expected-fail or required, and a Go file of the suite
# tests/acceptance/sovereign), else "not-built <id>"; in the order of the manifest.
assert_plan() {
  jq -r '.checks[] | select(.owner == "SOV" and ((.runs_in // []) | index("local")))
    | if ((.state == "expected-fail" or .state == "required") and ((.implementation // "") | test("^tests/acceptance/sovereign/.*\\.go$")))
      then "run \(.id) \(.state)" else "not-built \(.id)" end'
}

# pdns_probe <API URL> <key file>: the PowerDNS API answers its server for the key (200) and
# refuses another key (401). Exit 1 naming the answers otherwise.
pdns_probe() {
  local k good bad
  k=$(cat "$2")
  good=$(curl -sS -o /dev/null -w '%{http_code}' -H "X-API-Key: $k" "$1/api/v1/servers/localhost") || good=none
  bad=$(curl -sS -o /dev/null -w '%{http_code}' -H "X-API-Key: not-$k" "$1/api/v1/servers/localhost") || bad=none
  [ "$good" = 200 ] && [ "$bad" = 401 ] && return 0
  echo "PowerDNS at $1: its key gave $good (want 200), another key $bad (want 401)" >&2
  return 1
}

# mail_probe <host:port of SMTP> <user> <password file> <API URL> <scratch folder>: the catcher
# takes a message sent with the login, refuses one sent without a login and one with another
# password, and its API then lists exactly the one it took. Exit 1 naming what failed otherwise.
mail_probe() {
  local smtp=$1 user=$2 pass n
  pass=$(cat "$3")
  printf 'Subject: handover probe\r\n\r\nthe parent mail catcher takes mail with its login\r\n' > "$5/probe.eml"
  curl -sS --url "smtp://$smtp" --mail-from probe@parent.test --mail-rcpt owner@child.test --user "$user:$pass" -T "$5/probe.eml" \
    || { echo "the mail catcher at $smtp refused a message sent with its login" >&2; return 1; }
  if curl -sS --url "smtp://$smtp" --mail-from probe@parent.test --mail-rcpt owner@child.test -T "$5/probe.eml" 2> /dev/null; then
    echo "the mail catcher at $smtp took a message sent without a login" >&2; return 1
  fi
  if curl -sS --url "smtp://$smtp" --mail-from probe@parent.test --mail-rcpt owner@child.test --user "$user:not-$pass" -T "$5/probe.eml" 2> /dev/null; then
    echo "the mail catcher at $smtp took a message sent with another password" >&2; return 1
  fi
  n=$(curl -sS "$4/api/v1/messages" | jq -r '.total') || n=none
  [ "$n" = 1 ] && return 0
  echo "the mail catcher's API at $4 lists $n messages, want 1 (the one sent with the login)" >&2
  return 1
}

# jq_of <YAML file> <jq expression>: the expression on the file, as compact JSON. A key is read as
# it is written: "*" is a key, not a pattern.
jq_of() { yq -o=json '.' "$1" | jq -c "$2"; }

# mirror_of <registries.yaml> <registry name>: the endpoints, comma separated, that k3s gives the
# name: those of the name's own entry, else those of the entry "*". Exit 1 when neither exists:
# then the image is pulled from the name's own public address.
mirror_of() {
  yq -o=json '.mirrors // {}' "$1" | jq -e -r --arg h "$2" '(.[$h] // .["*"] // null) | if . == null then null else (.endpoint | join(",")) end' \
    || return 1
}

# --- the steps -----------------------------------------------------------------------------

# copy <source reference> <digest> <destination repository> <tags, comma separated>: one artifact into
# the parent, by digest, then the parent must hold the first tag at that digest.
cmd_copy() {
  local src=$1 digest=$2 dst=$3 tags=$4 n got
  for (( n = 1; n <= COPY_ATTEMPTS; n++ )); do
    if oras cp --to-ca-file "$DIR/certs/ca.pem" "$src@$digest" "$PARENT_HOST/$dst:$tags" > /dev/null 2> "$DIR/copy.err.$$"; then
      got=$(oras resolve --ca-file "$DIR/certs/ca.pem" "$PARENT_HOST/$dst:${tags%%,*}" 2>&1) || got="unresolved: $got"
      [ "$got" = "$digest" ] && { rm -f "$DIR/copy.err.$$"; return 0; }
      echo "copy failed: $src@$digest -> $dst:${tags%%,*} holds $got" >&2
      return 1
    fi
    sleep $(( n * 5 ))
  done
  echo "copy failed: $src@$digest -> $dst:$tags: $(tail -n 2 "$DIR/copy.err.$$" | tr '\n' ' ')" >&2
  rm -f "$DIR/copy.err.$$"
  return 1
}

# copy_all <file of lines "<source> <digest> <destination> <tags>">: every line, COPY_PARALLEL at a time.
copy_all() {
  local n
  n=$(grep -c . "$1" || true)
  log "copy $n artifacts into $PARENT_HOST, $COPY_PARALLEL at a time"
  if ! xargs -P "$COPY_PARALLEL" -L 1 bash "${BASH_SOURCE[0]}" copy < "$1" 2> "$DIR/copy-failures.txt"; then
    cat "$DIR/copy-failures.txt" >&2
    die "$(grep -c '^copy failed' "$DIR/copy-failures.txt" || true) of $n artifacts did not reach $PARENT_HOST (above)"
  fi
}

cmd_parent() {
  local t ip ref digest kind p tags src rel bom kit k3s relpath
  for t in docker openssl curl git go jq yq helm oras cosign kubectl; do command -v "$t" > /dev/null || die "$t is not on PATH"; done
  if docker inspect "$PARENT" > /dev/null 2>&1; then die "the container $PARENT exists: run down first"; fi
  rm -rf "$DIR"
  mkdir -p "$DIR/certs" "$DIR/bin" "$DIR/src" "$DIR/keys"

  log "fixture certificate authority, and the server certificate of $PARENT_HOST"
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 2 -subj "/CN=handover fixture CA" \
    -addext "basicConstraints=critical,CA:TRUE" -addext "keyUsage=critical,keyCertSign,cRLSign" \
    -keyout "$DIR/keys/ca.key" -out "$DIR/certs/ca.pem" 2> /dev/null || die "the fixture CA could not be made"
  openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -subj "/CN=$PARENT_HOST" \
    -keyout "$DIR/certs/registry.key" -out "$DIR/keys/registry.csr" 2> /dev/null || die "the server key could not be made"
  printf 'subjectAltName=DNS:%s\nextendedKeyUsage=serverAuth\n' "$PARENT_HOST" > "$DIR/keys/registry.ext"
  openssl x509 -req -in "$DIR/keys/registry.csr" -CA "$DIR/certs/ca.pem" -CAkey "$DIR/keys/ca.key" -CAcreateserial \
    -days 2 -extfile "$DIR/keys/registry.ext" -out "$DIR/certs/registry.pem" 2> /dev/null || die "the server certificate could not be signed"
  openssl verify -CAfile "$DIR/certs/ca.pem" "$DIR/certs/registry.pem" > /dev/null || die "the server certificate does not verify against the fixture CA"
  # The registry reads its key as root inside the container.
  chmod 644 "$DIR/certs/registry.key"

  log "fixture cosign key pairs (the release key, and another the signature must refuse)"
  kr_keys "$DIR/keys" release && kr_keys "$DIR/keys" other || die "cosign could not make the key pairs"

  log "the registry $PARENT ($REGISTRY_IMAGE)"
  docker volume create "$PARENT_VOLUME" > /dev/null
  docker run -d --name "$PARENT" -v "$DIR/certs:/certs:ro" -v "$PARENT_VOLUME:/var/lib/registry" \
    -e REGISTRY_HTTP_ADDR=0.0.0.0:443 -e REGISTRY_HTTP_TLS_CERTIFICATE=/certs/registry.pem \
    -e REGISTRY_HTTP_TLS_KEY=/certs/registry.key "$REGISTRY_IMAGE" > /dev/null || die "the registry did not start"
  # Its address on the default bridge network (the Docker of the runner no longer fills the deprecated
  # .NetworkSettings.IPAddress).
  ip=$(docker inspect -f '{{with index .NetworkSettings.Networks "bridge"}}{{.IPAddress}}{{end}}' "$PARENT")
  [ -n "$ip" ] || die "the registry has no address on the default bridge"
  if [ "$(getent hosts "$PARENT_HOST" | awk '{print $1}')" != "$ip" ]; then
    if ! sudo -n sed -i "/ $HOSTS_MARK\$/d" /etc/hosts || ! echo "$ip $PARENT_HOST $HOSTS_MARK" | sudo -n tee -a /etc/hosts > /dev/null; then
      die "this host must resolve $PARENT_HOST to $ip: add the line '$ip $PARENT_HOST' to /etc/hosts"
    fi
    [ "$(getent hosts "$PARENT_HOST" | awk '{print $1}')" = "$ip" ] || die "this host does not resolve $PARENT_HOST to $ip after the line of /etc/hosts"
  fi
  t=0
  until curl -fsS -o /dev/null --cacert "$DIR/certs/ca.pem" "https://$PARENT_HOST/v2/"; do
    t=$((t + 1)); [ "$t" -lt 30 ] || die "the registry does not answer https://$PARENT_HOST/v2/ with the fixture CA"; sleep 2
  done

  log "the fixture source: the reduced kit and the local pack, at HEAD of $ROOT"
  kit_slots "$ROOT/$KIT/kustomization.yaml" > "$DIR/slots.txt" || die "$KIT lists no slot file of the shared kit"
  git -C "$ROOT" archive --format=tar HEAD clusters/_template infra/providers infra/node-content/manifest.yaml \
      tests/fixtures/variables | tar -x -C "$DIR/src" \
    || die "the source could not be extracted from HEAD"
  prune_tree "$DIR/src" "$DIR/slots.txt" > "$DIR/pruned.txt" || die "the source could not be pruned to the reduced kit $KIT (above)"
  log "pruned: $(grep -c . "$DIR/pruned.txt") paths of clusters/_template go with the slots the reduced kit leaves out ($DIR/pruned.txt)"
  ( cd "$DIR/src" && git init -q && git add -A && GIT_AUTHOR_DATE=2026-01-01T00:00:00Z GIT_COMMITTER_DATE=2026-01-01T00:00:00Z \
      git -c user.name=handover-fixture -c user.email=fixture@parent.test commit -q -m "fixture source of $(git -C "$ROOT" rev-parse HEAD)" ) \
    || die "the fixture source could not be committed"

  log "the fixture release $VERSION (sovereign-ops release-build of this tree)"
  ( cd "$ROOT/core/cmd/sovereign-ops" && CGO_ENABLED=0 go build -o "$DIR/bin/sovereign-ops" . ) || die "sovereign-ops did not build"
  if ! "$DIR/bin/sovereign-ops" release-build --repo "$DIR/src" --commit "$(git -C "$DIR/src" rev-parse HEAD)" \
      --version "$VERSION" --channel "$CHANNEL" --out "$DIR/release" > "$DIR/release-build.log" 2>&1; then
    tail -n 60 "$DIR/release-build.log"
    die "release-build failed on the fixture source"
  fi
  rel="$DIR/release/release.yaml"
  [ -s "$rel" ] || die "release-build wrote no release.yaml"

  log "push: the bill of materials, the layout, every artifact of release.yaml and the pack's own images"
  relpath=$(value_of "$ROOT/$VALUES" REGISTRY_PATH_RELEASE)
  [ -n "$relpath" ] || die "$VALUES sets no REGISTRY_PATH_RELEASE"
  ( cd "$DIR/release" && oras push --ca-file "$DIR/certs/ca.pem" "$PARENT_HOST/$relpath/catalyst-bom:$VERSION,$CHANNEL" release.yaml > /dev/null ) \
    || die "the bill of materials was not pushed"
  : > "$DIR/copies.txt"
  while IFS=$'\t' read -r ref digest; do
    echo "$ref $digest"
    oras cp --to-ca-file "$DIR/certs/ca.pem" --from-oci-layout "$DIR/release/oci@$digest" "$PARENT_HOST/$ref" > /dev/null \
      || die "the layout artifact $ref did not reach $PARENT_HOST"
  done < <(jq -r '.manifests[] | [.annotations["org.opencontainers.image.ref.name"], .digest] | @tsv' "$DIR/release/oci/index.json")
  # Each artifact of release.yaml that the layout does not hold, from its source; one without a tag
  # gets a tag named by its digest.
  yq -o=json '.artifacts' "$rel" | jq -r '.[] | select(.kind != "provider-pack" and .kind != "node-artifact")
      | [.kind, .path, .digest, ((.tags // []) | if length == 0 then "" else join(",") end)] | @tsv' > "$DIR/artifacts.tsv"
  while IFS=$'\t' read -r kind p digest tags; do
    src=$(source_of "$kind" "$p" "$ROOT/$VALUES") || die "release.yaml: the $kind $p has no source this scenario knows"
    [ -n "$tags" ] || tags="sha256-${digest#sha256:}"
    echo "$src $digest $p $tags" >> "$DIR/copies.txt"
  done < "$DIR/artifacts.tsv"
  k3s=$(k3s_version_of "$ROOT/infra/providers/local/variables.tf")
  [ -n "$k3s" ] || die "infra/providers/local/variables.tf: no default of k3s_version"
  curl -fsSL --retry 3 "https://github.com/k3s-io/k3s/releases/download/$(jq -rn --arg v "$k3s" '$v | @uri')/k3s-images.txt" \
    -o "$DIR/k3s-images.txt" || die "the image list of k3s $k3s could not be read"
  while IFS= read -r ref; do
    case "$ref" in '' | '#'*) continue ;; esac
    p=$(dest_of "$ref" "$ROOT/$VALUES") || die "the image $ref has no path in $PARENT_HOST (no tag, or its host has no proxy project)"
    digest=$(oras resolve "$ref") || die "the image $ref cannot be resolved at its registry"
    echo "$ref $digest ${p%:*} ${p##*:}" >> "$DIR/copies.txt"
  done < <(cat "$DIR/k3s-images.txt" "$ROOT/$HERE/fixtures/extra-images.txt")
  # A source reference carries no tag: drop the tag of a line of the image lists.
  sed -i -E 's|^([^ ]+):[A-Za-z0-9_][A-Za-z0-9._-]* (sha256:)|\1 \2|' "$DIR/copies.txt"
  copy_all "$DIR/copies.txt"

  log "sign the bill of materials and the kit with the fixture key, then verify"
  bom=$(oras resolve --ca-file "$DIR/certs/ca.pem" "$PARENT_HOST/$relpath/catalyst-bom:$VERSION") || die "catalyst-bom:$VERSION cannot be resolved"
  [ "$(oras resolve --ca-file "$DIR/certs/ca.pem" "$PARENT_HOST/$relpath/catalyst-bom:$CHANNEL")" = "$bom" ] \
    || die "catalyst-bom:$CHANNEL is not the digest of catalyst-bom:$VERSION ($bom)"
  kit=$(yq -r '.kit.digest' "$rel")
  [ "$(yq -r '.kit.path' "$rel")" = "$relpath/catalyst-kit" ] || die "release.yaml names the kit at $(yq -r '.kit.path' "$rel"), not $relpath/catalyst-kit"
  cat /etc/ssl/certs/ca-certificates.crt "$DIR/certs/ca.pem" > "$DIR/certs/bundle.pem" 2> /dev/null || cp "$DIR/certs/ca.pem" "$DIR/certs/bundle.pem"
  for ref in "$PARENT_HOST/$relpath/catalyst-bom@$bom" "$PARENT_HOST/$relpath/catalyst-kit@$kit"; do
    kr_sign "$ref" "$DIR/keys/release.key" "$DIR/certs/bundle.pem" || die "cosign could not sign $ref"
    kr_verify "$ref" "$DIR/keys/release.pub" "$DIR/keys/other.pub" "$DIR/certs/bundle.pem" \
      || die "the signature of $ref does not verify with the fixture key, or verifies with a key that did not sign it"
    log "signed: $ref"
  done
  cmd_services
  printf 'PARENT_IP=%s\nVERSION=%s\nBOM_DIGEST=%s\nKIT_DIGEST=%s\nCOPIED=%s\n' "$ip" "$VERSION" "$bom" "$kit" "$(grep -c . "$DIR/copies.txt")" > "$DIR/parent.env"
  cat "$DIR/services.env" >> "$DIR/parent.env"
  log "parent: done; $(grep -c . "$DIR/copies.txt") artifacts, catalyst-bom $bom, catalyst-kit $kit"
}

# bridge_ip <container>: its address on the default bridge (the Docker of the runner no longer fills
# the deprecated .NetworkSettings.IPAddress).
bridge_ip() { docker inspect -f '{{with index .NetworkSettings.Networks "bridge"}}{{.IPAddress}}{{end}}' "$1"; }

# hosts_add <address> <name>: this host resolves the name to the address, through one line of
# /etc/hosts marked HOSTS_MARK (written with sudo -n).
hosts_add() {
  [ "$(getent hosts "$2" | awk '{print $1}')" = "$1" ] && return 0
  if ! sudo -n sed -i "/ $2 $HOSTS_MARK\$/d" /etc/hosts || ! echo "$1 $2 $HOSTS_MARK" | sudo -n tee -a /etc/hosts > /dev/null; then
    die "this host must resolve $2 to $1: add the line '$1 $2' to /etc/hosts"
  fi
  [ "$(getent hosts "$2" | awk '{print $1}')" = "$1" ] || die "this host does not resolve $2 to $1 after the line of /etc/hosts"
}

# answers <seconds> <command>...: the command exits 0 within that many seconds (tried every 2).
answers() {
  local limit=$1 t0
  shift
  t0=$(date +%s)
  until "$@" > /dev/null 2>&1; do
    [ $(( $(date +%s) - t0 )) -lt "$limit" ] || return 1
    sleep 2
  done
}

# services: the parent's API, PowerDNS, the mail catcher and the S3 store, each probed (cmd_parent).
cmd_services() {
  local u g c cn host key ip
  log "the parent's API ($API_HOST), PowerDNS ($PDNS_HOST), mail catcher ($MAIL_HOST) and S3 store ($S3_HOST)"
  ( cd "$ROOT/tools/guards" && CGO_ENABLED=0 go build -o "$DIR/bin/handover-stub" ./cmd/handover-stub ) || die "handover-stub did not build"
  "$DIR/bin/handover-stub" parent-key -key-out "$DIR/keys/handover-parent.key" -jwk-out "$DIR/keys/handover-parent.jwk" \
    || die "the parent's hand-over key could not be made"
  openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -subj "/CN=$API_HOST" \
    -keyout "$DIR/certs/api.key" -out "$DIR/keys/api.csr" 2> /dev/null || die "the API's key could not be made"
  printf 'subjectAltName=DNS:%s\nextendedKeyUsage=serverAuth\n' "$API_HOST" > "$DIR/keys/api.ext"
  openssl x509 -req -in "$DIR/keys/api.csr" -CA "$DIR/certs/ca.pem" -CAkey "$DIR/keys/ca.key" -CAcreateserial \
    -days 2 -extfile "$DIR/keys/api.ext" -out "$DIR/certs/api.pem" 2> /dev/null || die "the API's certificate could not be signed"
  for c in pdns-api-key mail-password s3-secret; do
    openssl rand -hex 24 > "$DIR/keys/$c" || die "the credential $c could not be made"
  done
  printf '{"identities":[{"name":"%s","credentials":[{"accessKey":"%s","secretKey":"%s"}],"actions":["Admin","Read","Write","List","Tagging"]}]}\n' \
    "$S3_ACCESS" "$S3_ACCESS" "$(cat "$DIR/keys/s3-secret")" > "$DIR/keys/s3.json"
  mkdir -p "$DIR/stores"
  u=$(id -u) g=$(id -g)
  # The API runs as this user, so the store folder stays this user's.
  docker run -d --name "$API" --user "$u:$g" -v "$DIR/bin:/stub:ro" -v "$DIR/certs:/certs:ro" -v "$DIR/stores:/stores" \
    --entrypoint /stub/handover-stub "$REGISTRY_IMAGE" serve -store /stores -addr :443 -base "$API_BASE" \
    -cert /certs/api.pem -key /certs/api.key > /dev/null || die "the parent's API did not start"
  docker run -d --name "$PDNS" "$PDNS_IMAGE" --api=yes --api-key="$(cat "$DIR/keys/pdns-api-key")" --webserver=yes \
    --webserver-address=0.0.0.0 --webserver-allow-from=0.0.0.0/0 > /dev/null || die "PowerDNS did not start"
  docker run -d --name "$MAIL" -e MP_SMTP_AUTH="$MAIL_USER:$(cat "$DIR/keys/mail-password")" -e MP_SMTP_AUTH_ALLOW_INSECURE=true \
    "$MAIL_IMAGE" > /dev/null || die "the mail catcher did not start"
  docker run -d --name "$S3" -v "$DIR/keys/s3.json:/etc/s3.json:ro" "$S3_IMAGE" \
    server -dir=/data -s3 -s3.port=8333 -s3.config=/etc/s3.json > /dev/null || die "the S3 store did not start"
  : > "$DIR/services.env"
  for c in "$API:$API_HOST:API_IP" "$PDNS:$PDNS_HOST:PDNS_IP" "$MAIL:$MAIL_HOST:MAIL_IP" "$S3:$S3_HOST:S3_IP"; do
    IFS=: read -r cn host key <<< "$c"
    ip=$(bridge_ip "$cn")
    [ -n "$ip" ] || die "$cn has no address on the default bridge"
    hosts_add "$ip" "$host"
    echo "$key=$ip" >> "$DIR/services.env"
  done
  printf 'API_URL=https://%s%s\nPDNS_API_URL=http://%s:8081\nMAIL_SMTP=%s:1025\nMAIL_API_URL=http://%s:8025\nS3_URL=http://%s:8333\nS3_BUCKET=%s\n' \
    "$API_HOST" "$API_BASE" "$PDNS_HOST" "$MAIL_HOST" "$MAIL_HOST" "$S3_HOST" "$S3_BUCKET" >> "$DIR/services.env"
  answers "$SERVICE_LIMIT" curl -fsS -o /dev/null -H "X-API-Key: $(cat "$DIR/keys/pdns-api-key")" \
    "http://$PDNS_HOST:8081/api/v1/servers/localhost" || { docker logs "$PDNS" 2>&1 | tail -n 20; die "PowerDNS does not answer"; }
  pdns_probe "http://$PDNS_HOST:8081" "$DIR/keys/pdns-api-key" || die "PowerDNS does not refuse what it must"
  answers "$SERVICE_LIMIT" curl -fsS -o /dev/null "http://$MAIL_HOST:8025/api/v1/messages" || { docker logs "$MAIL" 2>&1 | tail -n 20; die "the mail catcher does not answer"; }
  mail_probe "$MAIL_HOST:1025" "$MAIL_USER" "$DIR/keys/mail-password" "http://$MAIL_HOST:8025" "$DIR/keys" || die "the mail catcher does not refuse what it must"
  answers "$SERVICE_LIMIT" curl -sS -o /dev/null "http://$S3_HOST:8333/" || { docker logs "$S3" 2>&1 | tail -n 20; die "the S3 store does not answer"; }
  "$DIR/bin/handover-stub" s3-probe -url "http://$S3_HOST:8333" -access "$S3_ACCESS" -secret-file "$DIR/keys/s3-secret" -bucket "$S3_BUCKET" \
    || die "the S3 store does not refuse what it must"
  # No deployment is in the store yet: the custody route refuses without the owner session.
  answers "$SERVICE_LIMIT" bash -c "[ \"\$(curl -sS -o /dev/null -w '%{http_code}' --cacert '$DIR/certs/ca.pem' 'https://$API_HOST$API_BASE/api/v1/deployments/none/custody')\" = 401 ]" \
    || { docker logs "$API" 2>&1 | tail -n 20; die "the parent's API does not answer 401 at https://$API_HOST$API_BASE with the fixture CA"; }
  log "services: the parent's API, PowerDNS, the mail catcher and the S3 store take their credential and refuse another"
}

# attach <network> <machine>...: called by scripts/local-pack.sh up right after the apply.
cmd_attach() {
  local net=${1:-} m ip c host
  if [ -z "$net" ] || [ $# -lt 2 ]; then usage; fi
  shift
  : > "$DIR/parent-pack-hosts"
  while read -r c host; do
    if ! docker inspect -f '{{json .NetworkSettings.Networks}}' "$c" | jq -e --arg n "$net" 'has($n)' > /dev/null; then
      docker network connect --alias "$host" "$net" "$c" || die "$c could not join the network $net"
    fi
    ip=$(docker inspect -f "{{(index .NetworkSettings.Networks \"$net\").IPAddress}}" "$c")
    [ -n "$ip" ] || die "$c has no address on the network $net"
    echo "$ip $host" >> "$DIR/parent-pack-hosts"
  done < <(services)
  ip=$(awk -v h="$PARENT_HOST" '$2 == h {print $1}' "$DIR/parent-pack-hosts")
  echo "$ip" > "$DIR/parent-pack-ip"
  for m in "$@"; do
    docker exec "$m" mkdir -p "$(dirname "$PARENT_CA_ON_MACHINE")" || die "the folder of the fixture CA could not be made on $m"
    docker cp "$DIR/certs/ca.pem" "$m:$PARENT_CA_ON_MACHINE" || die "the fixture CA could not be put on $m"
    # A machine of a kit with the DNS front resolves through the host's upstream name servers
    # (resolver_plan of scripts/local-pack.sh), not through Docker's resolver, the only one that
    # knows the name the pack's network gives the registry.
    docker exec "$m" sh -c "$HOSTS_ADD" attach "$ip $PARENT_HOST" /etc/hosts \
      || die "the line of $PARENT_HOST could not be put in /etc/hosts of $m"
  done
  log "attach: on $net, $(tr '\n' ';' < "$DIR/parent-pack-hosts"); the fixture CA and the line of $PARENT_HOST in /etc/hosts are on $*"
}

cmd_bootstrap() {
  local d="${LOCAL_PACK_DIR:-${RUNNER_TEMP:-/tmp}/local-pack}" branch commit code kc t0 last=0 all hosts jwk
  [ -f "$DIR/parent.env" ] || die "no $DIR/parent.env: run parent first"
  jwk=$(jq -ce 'select(.kty == "RSA")' "$DIR/keys/handover-parent.jwk") || die "no public hand-over key in $DIR/keys/handover-parent.jwk: run parent first"
  commit="${COMMIT:-$(git -C "$ROOT" rev-parse HEAD)}"
  branch="${BRANCH:-$(git -C "$ROOT" rev-parse --abbrev-ref HEAD)}"
  variables_file "$DIR/variables.env" "$DIR/certs/ca.pem" "$DIR/keys/release.pub"
  kit_releases "$ROOT/$KIT" > "$DIR/kit-releases.txt" || die "the kit $KIT does not build"
  [ -s "$DIR/kit-releases.txt" ] || die "the kit $KIT holds no HelmRelease"
  kit_suspends "$ROOT/$KIT" > "$DIR/kit-suspends.txt" || die "the kit $KIT suspends a release by a value that is neither true nor a variable"
  # The command line of the hook quotes the path of this script (a checkout path may hold a space).
  # SOV-510: the pack installs the kit artifact of this tree with the reduced kit, signed with the
  # fixture release key, whose public half the variables hand to the machines.
  TF_VAR_handover_jwt_public_key="$jwk" bash "$PACK" up --regions 2 --branch "$branch" --commit "$commit" ${CHANGED:+--changed "$CHANGED"} \
    --kit "$KIT" --kit-key "$DIR/keys/release.key" --variables "$DIR/variables.env" --mirror "$ROOT/$HERE/fixtures/registries.yaml" \
    --after-apply "bash $(printf '%q' "$ROOT/$HERE/handover.sh") attach"
  [ -s "$DIR/parent-pack-ip" ] || die "up did not call attach"
  # shellcheck disable=SC1091
  . "$d/env"
  for code in "$REGION_A" "$REGION_B"; do
    kc="$d/$code.kubeconfig"
    kubectl --kubeconfig "$kc" --request-timeout=30s -n flux-system get configmap sovereign-variables -o json \
      | suspended_here "$DIR/kit-suspends.txt" > "$DIR/$code-kit-suspends.txt" \
      || die "$code: the ConfigMap flux-system/sovereign-variables cannot be read"
    log "$code: the kit suspends here: $(tr '\n' ' ' < "$DIR/$code-kit-suspends.txt")"
    read -r -a hosts <<< "$(tr '\n' ' ' < "$DIR/parent-pack-hosts")"
    coredns_entry "${hosts[@]}" \
      | kubectl --kubeconfig "$kc" apply --server-side --field-manager="$FIELD_MANAGER" -f - > /dev/null \
      || die "$code: the ConfigMap kube-system/coredns-custom was not applied"
    kubectl --kubeconfig "$kc" -n kube-system patch deploy coredns --field-manager="$FIELD_MANAGER" \
      -p "{\"spec\":{\"template\":{\"metadata\":{\"annotations\":{\"catalyst.openova.io/restartedAt\":\"$(date -u +%FT%TZ)\",\"catalyst.openova.io/restartedBy\":\"$FIELD_MANAGER\"}}}}}" > /dev/null \
      || die "$code: CoreDNS was not restarted"
    log "$code: CoreDNS resolves every name of the parent: $(awk '{print $2}' "$DIR/parent-pack-hosts" | tr '\n' ' ')"
  done
  log "wait for every HelmRelease of the reduced kit ($(grep -c . "$DIR/kit-releases.txt")) in both regions"
  t0=$(date +%s)
  while :; do
    all=yes
    for code in "$REGION_A" "$REGION_B"; do
      if ! kubectl --kubeconfig "$d/$code.kubeconfig" --request-timeout=30s get helmrelease -A -o json 2> /dev/null \
          | ready_judge "$DIR/kit-releases.txt" "$DIR/$code-kit-suspends.txt" > "$DIR/$code-not-ready.txt"; then
        all=no
      fi
    done
    [ "$all" = yes ] && break
    if [ $(( $(date +%s) - t0 )) -ge "$READY_LIMIT" ]; then
      for code in "$REGION_A" "$REGION_B"; do sed "s/^/$code: /" "$DIR/$code-not-ready.txt"; done
      die "the reduced kit was not Ready in both regions within ${READY_LIMIT}s"
    fi
    if [ $(( $(date +%s) - last )) -ge 120 ]; then
      for code in "$REGION_A" "$REGION_B"; do log "$code: not Ready: $(tr '\n' ';' < "$DIR/$code-not-ready.txt")"; done
      last=$(date +%s)
    fi
    sleep 15
  done
  log "bootstrap: every HelmRelease of the reduced kit is Ready (or suspended by the kit) in $REGION_A and $REGION_B after $(( $(date +%s) - t0 ))s more"
}

# console <method> <path> <out file>: one call of the console API of the pack with the owner session
# of up's env file; prints the HTTP status ("none" when no answer came).
console() {
  local c
  c=$(curl -sS -X "$1" -o "$3" -w '%{http_code}' --max-time 60 --cookie "catalyst_session=$(cat "$SESSION_TOKEN_FILE")" \
    "$CONSOLE_URL$2" 2> "$3.err") || c=none
  echo "$c"
}

cmd_handover() {
  local d="${LOCAL_PACK_DIR:-${RUNNER_TEMP:-/tmp}/local-pack}" code fqdn
  [ -f "$DIR/parent.env" ] || die "no $DIR/parent.env: run parent first"
  [ -f "$d/env" ] || die "no $d/env: run bootstrap first"
  # shellcheck disable=SC1091
  . "$d/env"
  log "the console answers with the owner session in both regions (scripts/local-pack.sh discovery)"
  if ! bash "$PACK" discovery > "$DIR/handover-discovery.txt" 2>&1; then
    tail -n 40 "$DIR/handover-discovery.txt"
    die "the console of the pack does not answer: the flip cannot be started"
  fi
  fqdn=$(kubectl --kubeconfig "$d/$REGION_A.kubeconfig" --request-timeout=30s -n flux-system get configmap sovereign-variables \
    -o jsonpath='{.data.SOVEREIGN_FQDN}') || die "$REGION_A: the ConfigMap flux-system/sovereign-variables cannot be read"
  [ -n "$fqdn" ] || die "$REGION_A: the ConfigMap flux-system/sovereign-variables has no SOVEREIGN_FQDN"
  log "the parent's API holds the child $DEPLOYMENT_ID ($fqdn), handed over"
  rm -f "$DIR/keys/release-token" "$DIR/keys/owner-session"
  "$DIR/bin/handover-stub" seed -store "$DIR/stores" -id "$DEPLOYMENT_ID" -fqdn "$fqdn" -state handed-over -regions 2 \
    -token-out "$DIR/keys/release-token" -session-out "$DIR/keys/owner-session" || die "the parent's API could not be given the child"
  "$DIR/bin/handover-stub" api-probe -url "https://$API_HOST$API_BASE" -ca "$DIR/certs/ca.pem" -id "$DEPLOYMENT_ID" \
    -session-file "$DIR/keys/owner-session" -token-file "$DIR/keys/release-token" || die "the parent's API does not refuse what it must"
  deliver_peer "$d" "$fqdn"
  check_peer "$d"
  log "start the flip: POST $CONSOLE_URL/api/v1/sovereign/cutover/start"
  # The evidence step takes the log of catalyst-api from this moment.
  date -u +%Y-%m-%dT%H:%M:%SZ > "$DIR/cutover-start-time"
  code=$(console POST /api/v1/sovereign/cutover/start "$DIR/cutover-start.json")
  log "the start route answered $code: $(jq -c . "$DIR/cutover-start.json" 2> /dev/null || head -c 2000 "$DIR/cutover-start.json")"
  if [ "$code" != 200 ]; then
    cat "$DIR/cutover-start.json.err" 2> /dev/null
    die "the start route answered $code, not 200"
  fi
  follow_flip "$REGION_A" "$ROOT/$HERE/fixtures/handover-steps.txt" "$DIR/cutover-status.json" "$DIR/handover-steps.txt"
  kubectl --kubeconfig "$d/$REGION_A.kubeconfig" --request-timeout=30s -n "$CUTOVER_NS" get configmap self-sovereign-cutover-status \
    -o json | jq -c '.data // {}' > "$DIR/cutover-status-data.json" || die "$REGION_A: the status ConfigMap of the cutover cannot be read"
  bringup_judge < "$DIR/cutover-status-data.json" || die "$REGION_A: the bootstrap key's revoke did not wait for the bring-up drivers"
}

# now_s: the clock of follow_flip, seconds since 1970; nap <seconds>: its pause. The self-test
# replaces both.
now_s() { date +%s; }
nap() { sleep "$1"; }

# follow_flip <region> <file of the target steps> <status file> <lines file>: reads GET
# /api/v1/sovereign/cutover/status of the console every 15 seconds and judges it (handover_judge,
# with the seconds since the answer last changed: the same JSON, keys sorted, is no change) until
# the judge ends the wait or HANDOVER_LIMIT seconds pass. Prints the lines of the judge every
# 2 minutes and at the end. Exit 0 when the flip completed; fails (die) with the judge's last
# line when it failed, and when the limit passed.
follow_flip() {
  local region=$1 want=$2 st=$3 out=$4 code v t0 now last=0 fp prev="" changed
  t0=$(now_s)
  changed=$t0
  while :; do
    now=$(now_s)
    code=$(console GET /api/v1/sovereign/cutover/status "$st")
    if [ "$code" = 200 ]; then
      fp=$(jq -S -c . "$st" 2> /dev/null | cksum) || fp=""
      if [ "$fp" != "$prev" ]; then prev=$fp; changed=$now; fi
      if handover_judge "$region" "$want" "$now" $(( now - changed )) < "$st" > "$out"; then v=0; else v=$?; fi
    else
      v=3
      log "the status route answered $code"
      # No answer: catalyst-api may have been replaced during the flip and the console's port
      # forward ended with its pod; discovery starts the forward again, as before the start.
      if [ "$code" = none ] && ! bash "$PACK" discovery > "$DIR/handover-discovery.txt" 2>&1; then
        log "discovery after no answer: $(tail -n 1 "$DIR/handover-discovery.txt")"
      fi
    fi
    case "$v" in
      0) cat "$out"; log "handover: the flip completed in $region after $(( now - t0 ))s"; return 0 ;;
      1) cat "$out"; die "the flip ended after $(( now - t0 ))s: $(tail -n 1 "$out")" ;;
      2) cat "$st"; die "the status route answered something that is not a status" ;;
    esac
    if [ $(( now - t0 )) -ge "$HANDOVER_LIMIT" ]; then
      cat "$out" 2> /dev/null
      die "the flip did not end within ${HANDOVER_LIMIT}s"
    fi
    if [ $(( now - last )) -ge 120 ]; then
      log "the flip: $(tr '\n' ';' < "$out" 2> /dev/null)"
      last=$now
    fi
    nap 15
  done
}

# deliver_peer <pack folder> <Sovereign FQDN>: the parent's courier role at hand-over, which the fixture parent
# plays here: the real parent posts each peer region's kubeconfig to POST
# /api/v1/sovereign/secondary-kubeconfig of the primary (exportSecondaryKubeconfigsToChild of
# products/catalyst/bootstrap/api/internal/handler/deployment_handover_export.go, SOV-141), and the
# primary keeps it under /var/lib/catalyst/kubeconfigs, where the cutover's pre-step reads it. The
# route takes a token that the parent signs with its hand-over key for this Sovereign and this
# route (internal/parentcall there); without one it must answer 401. The kubeconfig is the
# pack's own of region B (the API server at the machine address on the pack's network); a region
# of the pack makes no peer kubeconfig of its own (it has no post-back), and a parent then forwards
# the kubeconfig it holds (lifecycle.ForwardBody). The body and the token (credentials) stay under
# DIR/keys and go once posted. The route answers 201.
deliver_peer() {
  local d=$1 fqdn=$2 kc host code
  kc="$d/$REGION_B.kubeconfig"
  host=$(server_host "$kc") || die "$kc names no API server at an IPv4 address"
  log "the parent gives the primary the kubeconfig of $REGION_B (API server $host:6443): POST $CONSOLE_URL/api/v1/sovereign/secondary-kubeconfig"
  code=$(post_peer '{}')
  [ "$code" = 401 ] || die "the route answered $code to a call without the parent's token, not 401"
  "$DIR/bin/handover-stub" parent-token -key-file "$DIR/keys/handover-parent.key" -fqdn "$fqdn" \
    -purpose handover-secondary-kubeconfig -header-out "$DIR/keys/peer-header" || die "the parent's token could not be signed"
  ( umask 077; peer_body "$DEPLOYMENT_ID" "$REGION_B" "$kc" "$host" > "$DIR/keys/peer-kubeconfig.json" ) \
    || die "the body of the peer kubeconfig could not be written"
  code=$(post_peer @"$DIR/keys/peer-kubeconfig.json" -H @"$DIR/keys/peer-header")
  rm -f "$DIR/keys/peer-kubeconfig.json" "$DIR/keys/peer-header"
  log "the route answered $code: $(jq -c . "$DIR/peer-kubeconfig-answer.json" 2> /dev/null || cat "$DIR/peer-kubeconfig-answer.err")"
  [ "$code" = 201 ] || die "the primary did not take the kubeconfig of $REGION_B: POST /api/v1/sovereign/secondary-kubeconfig answered $code, not 201"
}

# post_peer <data> [<curl argument>...]: posts the data to the route of deliver_peer and prints the
# code of the answer ("none" for no answer), which stays in DIR/peer-kubeconfig-answer.json.
post_peer() {
  local c data=$1
  shift
  c=$(curl -sS -o "$DIR/peer-kubeconfig-answer.json" -w '%{http_code}' --max-time 60 -H 'Content-Type: application/json' "$@" \
    --data "$data" "$CONSOLE_URL/api/v1/sovereign/secondary-kubeconfig" 2> "$DIR/peer-kubeconfig-answer.err") || c=none
  echo "$c"
}

# peer_keys <kubeconfig of region A>: the key names of the Secret PEER_SECRET there, one a line;
# never a value.
peer_keys() {
  # shellcheck disable=SC2016
  kubectl --kubeconfig "$1" --request-timeout=30s -n "$CUTOVER_NS" get secret "$PEER_SECRET" \
    -o go-template='{{range $k, $v := .data}}{{$k}}{{"\n"}}{{end}}'
}

# peer_has_key <kubeconfig of region A> <key>: the Secret PEER_SECRET there has the key (grep reads
# the whole list: a grep -q that stops early would fail the pipe under pipefail).
peer_has_key() { peer_keys "$1" | grep -x -F -- "$2" > /dev/null; }

# check_peer <pack folder>: before the flip, region A holds the delivered kubeconfig as the step
# Jobs read it (the key <REGION_B>.yaml of the Secret PEER_SECRET of CUTOVER_NS, within
# PEER_LIMIT seconds), and a pod of CUTOVER_NS that mounts it as they do, in the image their
# kubectl runs in (that of the DaemonSet registry-pivot, which the chart starts at install), lists
# the namespaces of region B with it within PEER_CHECK_LIMIT seconds. Fails with one sentence
# otherwise, so a run does not spend the flip's hour to learn it.
check_peer() {
  local d=$1 kc key image phase t0 why
  kc="$d/$REGION_A.kubeconfig"
  key="$REGION_B.yaml"
  if ! answers "$PEER_LIMIT" peer_has_key "$kc" "$key"; then
    die "$REGION_A holds no key $key in the Secret $CUTOVER_NS/$PEER_SECRET ${PEER_LIMIT}s after the delivery (keys: $(peer_keys "$kc" 2>&1 | tr '\n' ' ')): the step Jobs would have no kubeconfig of $REGION_B"
  fi
  log "$REGION_A holds the kubeconfig of $REGION_B as the step Jobs read it: the key $key of the Secret $CUTOVER_NS/$PEER_SECRET"
  image=$(kubectl --kubeconfig "$kc" --request-timeout=30s -n "$CUTOVER_NS" get daemonset registry-pivot \
    -o jsonpath='{.spec.template.spec.containers[0].image}' 2> /dev/null || true)
  [ -n "$image" ] || die "$REGION_A: the DaemonSet $CUTOVER_NS/registry-pivot names no image, so the step Jobs' kubectl image is unknown"
  kubectl --kubeconfig "$kc" --request-timeout=30s -n "$CUTOVER_NS" delete pod "$PEER_CHECK_POD" --ignore-not-found --wait=true --timeout=60s > /dev/null || true
  peer_check_pod "$image" "$key" | kubectl --kubeconfig "$kc" --request-timeout=30s apply -f - > /dev/null \
    || die "$REGION_A: the pod $CUTOVER_NS/$PEER_CHECK_POD could not be created"
  t0=$(date +%s)
  while :; do
    phase=$(kubectl --kubeconfig "$kc" --request-timeout=30s -n "$CUTOVER_NS" get pod "$PEER_CHECK_POD" -o jsonpath='{.status.phase}' 2> /dev/null || true)
    case "$phase" in Succeeded | Failed) break ;; esac
    [ $(( $(date +%s) - t0 )) -lt "$PEER_CHECK_LIMIT" ] || break
    sleep 3
  done
  kubectl --kubeconfig "$kc" --request-timeout=30s -n "$CUTOVER_NS" logs "pod/$PEER_CHECK_POD" > "$DIR/peer-check.log" 2>&1 || true
  why=$(kubectl --kubeconfig "$kc" --request-timeout=30s -n "$CUTOVER_NS" get pod "$PEER_CHECK_POD" \
    -o jsonpath='{.status.containerStatuses[0].state.waiting.reason}{.status.containerStatuses[0].state.terminated.reason}' 2> /dev/null || true)
  kubectl --kubeconfig "$kc" --request-timeout=30s -n "$CUTOVER_NS" delete pod "$PEER_CHECK_POD" --ignore-not-found --wait=false > /dev/null 2>&1 || true
  if [ "$phase" != Succeeded ] || ! grep -qx 'namespace/kube-system' "$DIR/peer-check.log"; then
    die "$REGION_A: a pod of namespace $CUTOVER_NS cannot list the namespaces of $REGION_B with the kubeconfig the primary holds (pod ${phase:-absent} ${why:--}): $(tail -n 1 "$DIR/peer-check.log")"
  fi
  log "$REGION_A: a pod of namespace $CUTOVER_NS lists $(grep -c '^namespace/' "$DIR/peer-check.log") namespaces of $REGION_B with that kubeconfig, at $(server_host "$d/$REGION_B.kubeconfig"):6443"
}

cmd_assert() {
  local d="${LOCAL_PACK_DIR:-${RUNNER_TEMP:-/tmp}/local-pack}" bin rc
  [ -f "$d/env" ] || die "no $d/env: run bootstrap first"
  # shellcheck disable=SC1091
  . "$d/env"
  bin="$d/bin/sovereign-acceptance"
  [ -x "$bin" ] || die "no $bin: run bootstrap first (scripts/local-pack.sh up builds the suite)"
  python3 "$ROOT/scripts/acceptance-gate.py" export > "$DIR/gates.json" || die "the gate manifest could not be exported"
  assert_manifest < "$DIR/gates.json" > "$DIR/assert-gates.json" || die "the gate manifest has no list of checks"
  assert_plan < "$DIR/gates.json" > "$DIR/assert-plan.txt" || die "the gate manifest has no list of checks"
  log "the lifecycle checks that list local: $(tr '\n' ';' < "$DIR/assert-plan.txt")"
  if ! bash "$PACK" discovery > "$DIR/assert-discovery.txt" 2>&1; then
    tail -n 40 "$DIR/assert-discovery.txt"
    die "the console of the pack does not answer: the checks cannot run"
  fi
  if CATALYST_SESSION="$(cat "$SESSION_TOKEN_FILE")" SUITE_GIT_SHA="$(git -C "$ROOT" rev-parse HEAD)" "$bin" run --env local-pack \
      --run-in local --journeys '' --manifest "$DIR/assert-gates.json" --repo-root "$ROOT" --capabilities multi-region \
      --console "$CONSOLE_URL" --deployment "$DEPLOYMENT_ID" --kubeconfig-a "$d/$REGION_A.kubeconfig" \
      --kubeconfig-b "$d/$REGION_B.kubeconfig" > "$DIR/assert.txt" 2>&1; then rc=0; else rc=$?; fi
  cat "$DIR/assert.txt"
  sed 's/^/assert: /' "$DIR/assert-plan.txt"
  [ "$rc" = 0 ] || die "the suite exited $rc: a discovery step or a required lifecycle check did not pass"
  log "assert: the lifecycle checks that list local ran on the pack; every required one passed"
}

# evidence: see the head of this file. Each read may fail (a region down, an object absent); its
# error is the content of its file.
cmd_evidence() {
  local d="${LOCAL_PACK_DIR:-${RUNNER_TEMP:-/tmp}/local-pack}" code o since
  [ -f "$d/env" ] || { log "evidence: no $d/env: the pack did not come up, so there is nothing of the flip to save"; return 0; }
  # shellcheck disable=SC1091
  . "$d/env"
  since=$(cat "$DIR/cutover-start-time" 2> /dev/null || true)
  for code in "$REGION_A" "$REGION_B"; do
    o="$DIR/evidence/$code"
    mkdir -p "$o"
    k() { kubectl --kubeconfig "$d/$code.kubeconfig" --request-timeout=30s "$@"; }
    k -n "$CUTOVER_NS" get configmap self-sovereign-cutover-status -o yaml > "$o/cutover-status.yaml" 2>&1 || true
    k get configmap -A -l bp.openova.io/cutover-order -o yaml > "$o/cutover-step-configmaps.yaml" 2>&1 || true
    # The Secret by its name and the names of its keys; never a value.
    # shellcheck disable=SC2016
    k -n "$CUTOVER_NS" get secret "$PEER_SECRET" -o go-template='{{.metadata.name}}{{"\n"}}{{range $k, $v := .data}}  {{$k}}{{"\n"}}{{end}}' \
      > "$o/peer-secret-keys.txt" 2>&1 || true
    k -n "$CUTOVER_NS" get jobs,pods -o wide > "$o/cutover-jobs-pods.txt" 2>&1 || true
    k -n "$CUTOVER_NS" describe jobs,pods > "$o/cutover-jobs-pods-described.txt" 2>&1 || true
    k -n "$CUTOVER_NS" get events --sort-by=.lastTimestamp > "$o/cutover-events.txt" 2>&1 || true
    k get networkpolicy,ciliumnetworkpolicy -A > "$o/network-policies.txt" 2>&1 || true
    if [ -n "$since" ]; then
      k -n catalyst-system logs -l app.kubernetes.io/name=catalyst-api --all-containers --prefix --tail=-1 --since-time="$since" \
        > "$o/catalyst-api.log" 2>&1 || true
    else
      echo "no start request was made (no $DIR/cutover-start-time): no log is taken" > "$o/catalyst-api.log"
    fi
  done
  log "evidence: $(find "$DIR/evidence" -type f | wc -l) files under $DIR/evidence, per region; the catalyst-api log since ${since:-no start}"
}

cmd_down() {
  local c
  for c in "$PARENT" "$API" "$PDNS" "$MAIL" "$S3"; do
    if docker inspect "$c" > /dev/null 2>&1; then docker rm -f -v "$c" > /dev/null || log "the container $c was not removed"; fi
  done
  if docker volume inspect "$PARENT_VOLUME" > /dev/null 2>&1; then docker volume rm "$PARENT_VOLUME" > /dev/null || log "the volume $PARENT_VOLUME was not removed"; fi
  if grep -q " $HOSTS_MARK\$" /etc/hosts 2> /dev/null; then sudo -n sed -i "/ $HOSTS_MARK\$/d" /etc/hosts || log "the lines of the parent stay in /etc/hosts"; fi
  bash "$PACK" down
}

self_test() {
  local t n=0 fail=0
  t=$(mktemp -d)
  # shellcheck disable=SC2064
  trap "rm -rf '$t'" EXIT
  ok() { n=$((n + 1)); echo "ok   $1"; }
  bad() { n=$((n + 1)); fail=$((fail + 1)); echo "FAIL $1"; }
  # expect <exit code> <name> <command>...: the command must exit with exactly that code.
  expect() { local want=$1 name=$2 got; shift 2; if "$@" > "$t/out" 2>&1; then got=0; else got=$?; fi
    if [ "$got" = "$want" ]; then ok "$name"; else bad "$name (exit $got, want $want)"; cat "$t/out"; fi; }
  # same <name> <want> <command>...: the command exits 0 and prints exactly want.
  same() { local name=$1 want=$2 got; shift 2
    if got=$("$@" 2>&1) && [ "$got" = "$want" ]; then ok "$name"; else bad "$name: got '$got', want '$want'"; fi; }

  # The value set the release reads; the proxy projects of the contract.
  printf 'REGISTRY_HOST=ghcr.io\nREGISTRY_PATH_XPKG=proxy-xpkg\nREGISTRY_PROXY_PROJECTS_JSON={"docker.io":"proxy-dockerhub","registry-1.docker.io":"proxy-dockerhub","quay.io":"proxy-quay","ghcr.io":"proxy-ghcr","xpkg.upbound.io":"proxy-xpkg"}\n' > "$t/set.env"
  same "source_of: a chart comes from REGISTRY_HOST" "ghcr.io/openova-io/bp-cilium" source_of chart openova-io/bp-cilium "$t/set.env"
  same "source_of: of two hosts with one proxy project the first by name" "docker.io/library/busybox" source_of image proxy-dockerhub/library/busybox "$t/set.env"
  same "source_of: an image of a proxy project comes from its host" "quay.io/jetstack/cert-manager-controller" source_of image proxy-quay/jetstack/cert-manager-controller "$t/set.env"
  same "source_of: a first-party image comes from ghcr.io at its path" "ghcr.io/openova-io/openova/catalyst-api" source_of image openova-io/openova/catalyst-api "$t/set.env"
  same "source_of: a Crossplane package comes from xpkg.upbound.io" "xpkg.upbound.io/crossplane-contrib/provider-helm" source_of xpkg proxy-xpkg/crossplane-contrib/provider-helm "$t/set.env"
  same "source_of: an OpenTofu provider comes from the mirror of the workflow mirror-tofu-providers" "ghcr.io/openova-io/tofu-providers/hashicorp/random" source_of tofu-provider tofu-providers/hashicorp/random "$t/set.env"
  expect 1 "source_of: an image under no proxy project is refused" source_of image proxy-nowhere/x/y "$t/set.env"
  expect 1 "source_of: a one-part image path is refused" source_of image busybox "$t/set.env"
  expect 1 "source_of: a Crossplane package outside REGISTRY_PATH_XPKG is refused" source_of xpkg other/x "$t/set.env"
  expect 1 "source_of: a node artifact is refused (no source is known)" source_of node-artifact node-artifacts/x "$t/set.env"
  same "source_of: the real value set maps proxy-k8s to registry.k8s.io" "registry.k8s.io/pause" source_of image proxy-k8s/pause "$ROOT/$VALUES"
  same "dest_of: an image of the k3s list goes to its proxy project with its tag" "proxy-dockerhub/rancher/mirrored-pause:3.10.2" dest_of docker.io/rancher/mirrored-pause:3.10.2 "$t/set.env"
  expect 1 "dest_of: an image without a tag is refused" dest_of docker.io/rancher/mirrored-pause "$t/set.env"
  expect 1 "dest_of: an image of a host with no proxy project is refused" dest_of example.test/a/b:1 "$t/set.env"

  # The reduced kit of the tree: its slot files are the bootstrap-kit entries, in order.
  kit_slots "$ROOT/$KIT/kustomization.yaml" > "$t/slots" || true
  same "kit_slots: the first slot file of the reduced kit" "01-cilium.yaml" head -n 1 "$t/slots"
  expect 0 "kit_slots: the reduced kit holds the cutover slot" grep -q -x -e 06a-bp-self-sovereign-cutover.yaml "$t/slots"
  expect 0 "kit_slots: and Harbor" grep -q -x 19-harbor.yaml "$t/slots"
  expect 0 "kit_slots: and PowerDNS" grep -q -x 11-powerdns.yaml "$t/slots"
  expect 1 "kit_slots: the pack's own files are not slot files" grep -q local-path "$t/slots"
  printf 'resources:\n  - ../a/local-path.yaml\n' > "$t/k.yaml"
  expect 1 "kit_slots: a kit that lists no slot of the shared kit is refused" kit_slots "$t/k.yaml"

  # The cases of prune_tree, kit_suspends and kit_releases build kits with kubectl: without it
  # they fail, here and in CI; they are never skipped.
  expect 0 "kubectl: on PATH (prune_tree, kit_suspends and kit_releases build kits with it)" command -v kubectl
  expect 0 "go: on PATH (prune_tree runs tools/guards/cmd/handover-kit -prune; the kit check runs sovereign-ops release-refs)" command -v go

  # prune_tree on a throw-away tree of objects kustomize builds. cm <name>: one ConfigMap.
  cm() { printf 'apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: %s\n' "$1"; }
  # stand_in <tree> <the overlay's slot entry>: a tree with three slot files, two pack overlays and
  # two pack folders; the local overlay's kustomization.yaml names the slot entry, local-path.yaml
  # and policy-values.yaml.
  stand_in() { local r=$1 f
    mkdir -p "$r/clusters/_template/bootstrap-kit" "$r/clusters/_template/providers/local/kit" "$r/clusters/_template/providers/other/kit" \
      "$r/clusters/_template/root" "$r/infra/providers/local" "$r/infra/providers/other" "$r/infra/providers/_shared"
    for f in 01-a 02-b 03-c placement; do cm "$f" > "$r/clusters/_template/bootstrap-kit/$f.yaml"; done
    echo "kind: X" > "$r/clusters/_template/bootstrap-kit/kustomization.yaml"
    for f in local/kit/local-path local/kit/policy-values other/kit/x; do cm "${f##*/}" > "$r/clusters/_template/providers/$f.yaml"; done
    printf 'apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n  - ../../../bootstrap-kit/%s\n  - local-path.yaml\n  - policy-values.yaml\n' "$2" \
      > "$r/clusters/_template/providers/local/kit/kustomization.yaml"
    echo "kind: X" > "$r/clusters/_template/root/root.yaml"
    for f in local other; do echo "kind: ProviderPack" > "$r/infra/providers/$f/pack.yaml"; done
    echo "x" > "$r/infra/providers/_shared/template.tftpl"; }
  stand_in "$t/tree" 01-a.yaml
  printf '03-c.yaml\n01-a.yaml\n' > "$t/list"
  expect 0 "prune_tree: a list of slot files of the tree is applied" prune_tree "$t/tree" "$t/list"
  # listing <folder>: its entries, by name, on one line.
  listing() { find "$1" -mindepth 1 -maxdepth 1 -printf '%f\n' | LC_ALL=C sort | tr '\n' ' ' | sed 's/ $//'; }
  same "prune_tree: only the listed slot files stay" "01-a.yaml 03-c.yaml kustomization.yaml" listing "$t/tree/clusters/_template/bootstrap-kit"
  same "prune_tree: kustomization.yaml lists them in the order of the list" "03-c.yaml,01-a.yaml" \
    yq -r '.resources | join(",")' "$t/tree/clusters/_template/bootstrap-kit/kustomization.yaml"
  same "prune_tree: of the pack overlays only local stays" "local" listing "$t/tree/clusters/_template/providers"
  same "prune_tree: the local overlay loses local-path.yaml" "kustomization.yaml policy-values.yaml" listing "$t/tree/clusters/_template/providers/local/kit"
  same "prune_tree: and its kustomization.yaml loses the entry of that file, so it builds" "../../../bootstrap-kit/01-a.yaml,policy-values.yaml" \
    yq -r '.resources | join(",")' "$t/tree/clusters/_template/providers/local/kit/kustomization.yaml"
  same "prune_tree: of the pack folders only local stays, and the shared folder" "_shared local" listing "$t/tree/infra/providers"
  same "prune_tree: the rest of the kit stays" "root.yaml" listing "$t/tree/clusters/_template/root"
  printf 'gone.yaml\n' > "$t/list2"
  expect 1 "prune_tree: a listed slot file that is not in the tree is refused" prune_tree "$t/tree" "$t/list2"
  stand_in "$t/tree3" 02-b.yaml
  expect 1 "prune_tree: an overlay that does not build after the prune (it names a slot file the prune removed) is refused" prune_tree "$t/tree3" "$t/list"
  # A removed slot whose Flux Kustomizations apply folders of the kit (as slot 12b applies
  # clusters/_template/sovereign-object): the folder only it names goes with it, the folder a kept
  # file names too stays. fk <name> <folder> [<source kind>]: one Flux Kustomization.
  fk() { printf 'apiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\nmetadata:\n  name: %s\n  namespace: flux-system\nspec:\n  path: ./clusters/_template/%s\n  sourceRef:\n    kind: %s\n    name: %s\n' "$1" "$2" "${3:-OCIRepository}" "$([ "${3:-OCIRepository}" = OCIRepository ] && echo catalog || echo openova)"; }
  # lines <file>: its lines joined by "|".
  lines() { tr '\n' '|' < "$1" | sed 's/|$//'; }
  stand_in "$t/tree4" 01-a.yaml
  { fk only-b only-b; echo ---; fk shared-b shared; } > "$t/tree4/clusters/_template/bootstrap-kit/02-b.yaml"
  fk shared shared > "$t/tree4/clusters/_template/root/root.yaml"
  mkdir -p "$t/tree4/clusters/_template/only-b" "$t/tree4/clusters/_template/shared"
  cm only > "$t/tree4/clusters/_template/only-b/x.yaml"
  cm shared > "$t/tree4/clusters/_template/shared/x.yaml"
  expect 0 "prune_tree: a removed slot that applies folders of the kit is pruned" prune_tree "$t/tree4" "$t/list"
  same "prune_tree: the folder only the removed slot applies goes with it, and every removed path is printed" \
    "clusters/_template/bootstrap-kit/02-b.yaml|clusters/_template/bootstrap-kit/placement.yaml|clusters/_template/only-b" lines "$t/out"
  same "prune_tree: the folder a kept file applies too stays" "x.yaml" listing "$t/tree4/clusters/_template/shared"
  stand_in "$t/tree5" 01-a.yaml
  fk only-b only-b GitRepository > "$t/tree5/clusters/_template/bootstrap-kit/02-b.yaml"
  expect 1 "prune_tree: a removed slot that names a path in a source the prune does not read is refused" prune_tree "$t/tree5" "$t/list"
  # The fixture source of this tree: its kit folders and value sets, pruned to the slot files of
  # the reduced kit. Then release-build's own reader (sovereign-ops release-refs, no registry) must
  # find every image and package of the kit with a tag or a digest: a file the prune kept of a
  # slot it removed lacks what that slot gave it (the Job of clusters/_template/sovereign-object
  # takes its image tag from the images entry of slot 12b), and release-build would ask a
  # registry for it under the tag latest.
  mkdir -p "$t/real/clusters" "$t/real/infra/providers" "$t/real/tests/fixtures"
  cp -r "$ROOT/clusters/_template" "$t/real/clusters/"
  cp -r "$ROOT/tests/fixtures/variables" "$t/real/tests/fixtures/"
  expect 0 "prune_tree: the fixture source of this tree builds after the prune to the reduced kit" prune_tree "$t/real" "$t/slots"
  # The self-test runs in tree-guards too, under the Go of tools/guards, where setup-go sets
  # GOTOOLCHAIN=local: auto builds sovereign-ops with the Go its go.mod names.
  ( cd "$ROOT/core/cmd/sovereign-ops" && GOTOOLCHAIN=auto CGO_ENABLED=0 go build -o "$t/sovereign-ops" . ) > "$t/ops-build.log" 2>&1 \
    || cat "$t/ops-build.log"
  expect 0 "release-refs: in the fixture source of this tree every image and package the kit names has a tag or a digest" \
    "$t/sovereign-ops" release-refs --tree "$t/real"

  # ready_judge on stand-in HelmRelease lists.
  printf 'a/one\na/two\nb/three\n' > "$t/want"
  hr() { printf '{"metadata":{"namespace":"%s","name":"%s"},"spec":{"suspend":%s},"status":{"conditions":[{"type":"Ready","status":"%s","reason":"%s","message":"m"}]}}' "$@"; }
  printf '{"items":[%s,%s,%s]}' "$(hr a one false True Succeeded)" "$(hr a two false True Succeeded)" "$(hr b three true False Suspended)" > "$t/hr-ok.json"
  # The kit suspends b/three in a secondary region (here-b) and nothing in the primary (here-a).
  printf 'b/three\n' > "$t/here-b"; : > "$t/here-a"
  # judge <HelmRelease list> [<what the kit suspends here>]: ready_judge in a secondary region by default.
  judge() { ready_judge "$t/want" "${2:-$t/here-b}" < "$1"; }
  # judged <file> [<what the kit suspends here>]: the lines of ready_judge, whatever its exit code.
  judged() { ready_judge "$t/want" "${2:-$t/here-b}" < "$1" || true; }
  expect 0 "ready_judge: every release Ready, or suspended where the kit suspends it, passes" judge "$t/hr-ok.json"
  expect 1 "ready_judge: a release suspended in the primary region fails (the kit suspends none there)" judge "$t/hr-ok.json" "$t/here-a"
  same "ready_judge: and is named suspended" "b/three: suspended, where the kit does not suspend it" judged "$t/hr-ok.json" "$t/here-a"
  printf '{"items":[%s,%s,%s]}' "$(hr a one false True Succeeded)" "$(hr a two true False Suspended)" "$(hr b three true False Suspended)" > "$t/hr-other.json"
  expect 1 "ready_judge: a release suspended in a secondary region that the kit does not suspend there fails" judge "$t/hr-other.json"
  printf '{"items":[%s,%s,%s]}' "$(hr a one false True Succeeded)" "$(hr a two false False InstallFailed)" "$(hr b three true False Suspended)" > "$t/hr-bad.json"
  expect 1 "ready_judge: a release Ready=False fails" judge "$t/hr-bad.json"
  same "ready_judge: and names it with its reason" "a/two: Ready=False InstallFailed m" judged "$t/hr-bad.json"
  printf '{"items":[%s,%s]}' "$(hr a one false True Succeeded)" "$(hr b three true False Suspended)" > "$t/hr-absent.json"
  expect 1 "ready_judge: a release of the kit that the region does not hold fails" judge "$t/hr-absent.json"
  same "ready_judge: and is named absent" "a/two: absent" judged "$t/hr-absent.json"
  printf '{"items":[%s,%s,{"metadata":{"namespace":"b","name":"three"},"spec":{}}]}' "$(hr a one false True Succeeded)" "$(hr a two false True Succeeded)" > "$t/hr-nostatus.json"
  same "ready_judge: a release with no status yet is not Ready" "b/three: Ready=none  " judged "$t/hr-nostatus.json"
  echo '{"items":[]}' > "$t/hr-empty.json"
  expect 1 "ready_judge: a region with no release fails, it is not read as all Ready" judge "$t/hr-empty.json"
  echo 'not json' > "$t/hr-junk.json"
  expect 2 "ready_judge: input that is not a list of releases is an error" judge "$t/hr-junk.json"

  # What the kit suspends, and where: read from the reduced kit, then from a region's variables.
  # oneline <command>...: its lines joined by "|"; its exit status is the command's.
  oneline() { local o; o=$("$@") || return 1; printf '%s\n' "$o" | tr '\n' '|' | sed 's/|$//'; }
  kit_suspends "$ROOT/$KIT" > "$t/ks" || true
  same "kit_suspends: the reduced kit suspends the console and the cutover by SECONDARY_HR_SUSPEND, nothing else" \
    "flux-system/bp-catalyst-platform SECONDARY_HR_SUSPEND|flux-system/bp-self-sovereign-cutover SECONDARY_HR_SUSPEND" oneline cat "$t/ks"
  mkdir -p "$t/ks-kit"
  printf 'apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n  - r.yaml\n' > "$t/ks-kit/kustomization.yaml"
  # shellcheck disable=SC2016
  printf 'apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: %s\n  namespace: n\nspec:\n  suspend: %s\n---\n' a true b false c '${X_SUSPEND}' > "$t/ks-kit/r.yaml"
  same "kit_suspends: true is every region (*), a variable is named, false is left out" "n/a *|n/c X_SUSPEND" oneline kit_suspends "$t/ks-kit"
  printf 'apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: d\n  namespace: n\nspec:\n  suspend: maybe\n' > "$t/ks-kit/r.yaml"
  expect 1 "kit_suspends: a release suspended by any other value is refused" kit_suspends "$t/ks-kit"
  vars_cm() { printf '{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"sovereign-variables","namespace":"flux-system"},"data":{"SOVEREIGN_REGION_ROLE":"%s","SECONDARY_HR_SUSPEND":"%s"}}' "$1" "$2"; }
  # here_of <role> <SECONDARY_HR_SUSPEND> <kit_suspends file>: suspended_here of that region, on one line.
  here_of() { vars_cm "$1" "$2" | suspended_here "$3" | tr '\n' ' ' | sed 's/ $//'; }
  same "suspended_here: in a secondary region the kit suspends its releases of SECONDARY_HR_SUSPEND" \
    "flux-system/bp-catalyst-platform flux-system/bp-self-sovereign-cutover" here_of secondary true "$t/ks"
  same "suspended_here: in the primary region the kit suspends none" "" here_of primary false "$t/ks"
  printf 'n/a *\nn/c X_SUSPEND\n' > "$t/ks2"
  same "suspended_here: a release suspended by true is suspended in every region" "n/a" here_of primary false "$t/ks2"
  not_cm() { echo '{"items":[]}' | suspended_here "$t/ks"; }
  expect 2 "suspended_here: input that is not a ConfigMap is an error" not_cm

  # The variables document and the other fixtures.
  printf 'CA\n' > "$t/ca.pem"; printf 'KEY\n' > "$t/pub"
  variables_file "$t/vars.env" "$t/ca.pem" "$t/pub"
  same "variables_file: the parent's registry, then the CA, the key and the version" \
    "REGISTRY_HOST=registry.parent.test|ORIGIN_REGISTRY_HOST=registry.parent.test|ORIGIN_REGISTRY_CA_B64=Q0EK|RELEASE_PUBLIC_KEY_B64=S0VZCg==|RELEASE_VERSION=$VERSION" \
    bash -c "grep -e '^REGISTRY_HOST=' -e '^ORIGIN_REGISTRY_HOST=' -e '_B64=' -e '^RELEASE_VERSION=' '$t/vars.env' | tr '\n' '|' | sed 's/|\$//'"
  expect 0 "variables_file: every key is a key of the contract fixture's variables" bash -c \
    "cut -d= -f1 '$t/vars.env' | while read -r k; do jq -e --arg k \"\$k\" '.variables | has(\$k)' '$ROOT/infra/providers/_contract/fixtures/two-region.tfvars.json' > /dev/null || exit 1; done"
  same "k3s_version_of: the default of the local module" "$(sed -n '/^variable "k3s_version"/,/^}/p' "$ROOT/infra/providers/local/variables.tf" | sed -n 's/.*default *= *"\(.*\)".*/\1/p')" \
    k3s_version_of "$ROOT/infra/providers/local/variables.tf"
  expect 0 "registries.yaml: every endpoint is the parent, with the fixture CA" bash -c \
    "[ \"\$(yq '[.mirrors[].endpoint[]] | unique | join(\",\")' '$ROOT/$HERE/fixtures/registries.yaml')\" = https://$PARENT_HOST ] && [ \"\$(yq '.configs[\"$PARENT_HOST\"].tls.ca_file' '$ROOT/$HERE/fixtures/registries.yaml')\" = $PARENT_CA_ON_MACHINE ]"
  # Completeness: the name of an image no entry lists is pulled from the parent too, never from its
  # public address (k3s runs with --disable-default-registry-endpoint, which only stops the
  # fallback of a name that has an entry).
  same "mirror_of: a listed name goes to the parent" "https://$PARENT_HOST" mirror_of "$ROOT/$HERE/fixtures/registries.yaml" quay.io
  same "mirror_of: a name without an entry of its own goes to the parent too (the entry *)" "https://$PARENT_HOST" \
    mirror_of "$ROOT/$HERE/fixtures/registries.yaml" mcr.microsoft.com
  same "registries.yaml: the entry * is the parent alone, with no rewrite, as contract C5 writes it" "{\"endpoint\":[\"https://$PARENT_HOST\"]}" \
    jq_of "$ROOT/$HERE/fixtures/registries.yaml" '.mirrors["*"]'
  printf 'mirrors:\n  quay.io:\n    endpoint:\n      - "https://%s"\n' "$PARENT_HOST" > "$t/reg-partial.yaml"
  expect 1 "mirror_of: without the entry *, a name without an entry is pulled from its public address" mirror_of "$t/reg-partial.yaml" mcr.microsoft.com
  # extra_paths: dest_of of every line of fixtures/extra-images.txt; exit 1 at the first without one.
  extra_paths() { local r m=0
    while IFS= read -r r; do
      case "$r" in '' | '#'*) continue ;; esac
      dest_of "$r" "$ROOT/$VALUES" > /dev/null || return 1
      m=$((m + 1))
    done < "$ROOT/$HERE/fixtures/extra-images.txt"
    [ "$m" -gt 0 ]; }
  expect 0 "extra-images.txt: it names images, each with a path in the parent" extra_paths
  coredns_entry 10.0.0.5 "$PARENT_HOST" 10.0.0.6 console.parent.test > "$t/coredns.yaml" || true
  same "coredns_entry: one server block of the zone parent.test answers each name of the parent with its address" \
    "parent.test:53|10.0.0.5 registry.parent.test|10.0.0.6 console.parent.test" \
    bash -c "yq '.data[\"$COREDNS_KEY\"]' '$t/coredns.yaml' | awk 'NR == 1 {printf \"%s\", \$1} \$2 ~ /parent.test\$/ {printf \"|%s %s\", \$1, \$2} END {print \"\"}'"
  expect 1 "coredns_entry: an address that is not IPv4 is refused" coredns_entry "10.0.0.5; evil" "$PARENT_HOST"
  expect 1 "coredns_entry: a name outside the zone parent.test is refused" coredns_entry 10.0.0.5 registry.example.test
  expect 1 "coredns_entry: an address without its name is refused" coredns_entry 10.0.0.5
  same "services: the registry, then the parent's API, PowerDNS, mail catcher and S3 store, each under a name of the zone" \
    "registry.parent.test console.parent.test pdns.parent.test mail.parent.test s3.parent.test" bash -c "$(declare -f services); PARENT=$PARENT PARENT_HOST=$PARENT_HOST API=$API API_HOST=$API_HOST PDNS=$PDNS PDNS_HOST=$PDNS_HOST MAIL=$MAIL MAIL_HOST=$MAIL_HOST S3=$S3 S3_HOST=$S3_HOST services | awk '{print \$2}' | tr '\n' ' ' | sed 's/ \$//'"
  # pdns_probe and mail_probe on stand-ins of curl. with_curl <stand-in> <command>...: the command
  # with curl answered by the stand-in. yes_curl answers yes to anything; pdns_curl takes only the
  # key k1; mail_curl takes mail only with the login u:p1; anypass_curl takes mail with any login.
  with_curl() { local f=$1; shift; ( curl() { "$f" "$@"; }; "$@" ); }
  yes_curl() { case "$*" in *api/v1/messages*) printf '{"total":1}' ;; *http_code*) printf 200 ;; esac; }
  pdns_curl() { case "$*" in *"X-API-Key: k1 "*) printf 200 ;; *) printf 401 ;; esac; }
  mail_curl() { case "$*" in *api/v1/messages*) printf '{"total":1}' ;; *"--user u:p1 "*) return 0 ;; *) return 67 ;; esac; }
  anypass_curl() { case "$*" in *api/v1/messages*) printf '{"total":1}' ;; *"--user u:"*) return 0 ;; *) return 67 ;; esac; }
  printf 'k1' > "$t/pdns-key"
  printf 'p1' > "$t/mail-pass"
  expect 0 "pdns_probe: a PowerDNS that takes its key and refuses another passes" with_curl pdns_curl pdns_probe http://pdns.parent.test:8081 "$t/pdns-key"
  expect 1 "pdns_probe: a PowerDNS that answers yes to any key stops the run" with_curl yes_curl pdns_probe http://pdns.parent.test:8081 "$t/pdns-key"
  expect 0 "mail_probe: a mail catcher that takes mail only with its login passes" with_curl mail_curl mail_probe mail.parent.test:1025 u "$t/mail-pass" http://mail.parent.test:8025 "$t"
  expect 1 "mail_probe: a mail catcher that takes mail without a login stops the run" with_curl yes_curl mail_probe mail.parent.test:1025 u "$t/mail-pass" http://mail.parent.test:8025 "$t"
  expect 1 "mail_probe: a mail catcher that takes mail with another password stops the run" with_curl anypass_curl mail_probe mail.parent.test:1025 u "$t/mail-pass" http://mail.parent.test:8025 "$t"
  kit_releases "$ROOT/$KIT" > "$t/rels" || true
  expect 0 "kit_releases: the reduced kit's HelmReleases include the cutover and the console" bash -c \
    "grep -q -x flux-system/bp-self-sovereign-cutover '$t/rels' && grep -q -x flux-system/bp-catalyst-platform '$t/rels' && grep -q -x flux-system/local-path '$t/rels'"

  # The line of the parent's name that attach puts in a machine's /etc/hosts (HOSTS_ADD).
  printf '127.0.0.1 localhost\n10x0x0x5 registry.parent.test\n' > "$t/hosts"
  hosts_twice() { sh -c "$HOSTS_ADD" t "10.0.0.5 $PARENT_HOST" "$t/hosts" && sh -c "$HOSTS_ADD" t "10.0.0.5 $PARENT_HOST" "$t/hosts" \
    && [ "$(grep -c -x -F "10.0.0.5 $PARENT_HOST" "$t/hosts")" = 1 ] && [ "$(grep -c . "$t/hosts")" = 3 ]; }
  expect 0 "HOSTS_ADD: the line is added once, compared literally (a line whose dots are other characters is not it)" hosts_twice
  printf '10.0.0.5 registry.parent.test.example\n' > "$t/hosts-longer"
  hosts_whole() { sh -c "$HOSTS_ADD" t "10.0.0.5 $PARENT_HOST" "$t/hosts-longer" && [ "$(grep -c -x -F "10.0.0.5 $PARENT_HOST" "$t/hosts-longer")" = 1 ]; }
  expect 0 "HOSTS_ADD: a longer line that starts with it is not it (compared whole)" hosts_whole

  # The flip (SOV-212). st <cutoverComplete> <result of step b> <autoRetryHalted> <autoRetryStep>
  # <finishedAt of b>: a status answer of two steps, a (success, 30 seconds) and b.
  st() { printf '{"cutoverComplete":%s,"failedStep":"%s","steps":[{"name":"a","result":"success","startedAt":"2026-12-04T10:00:00Z","finishedAt":"2026-12-04T10:00:30Z"},{"name":"b","result":"%s","startedAt":"2026-12-04T10:01:00Z","finishedAt":"%s"}],"raw":{"autoRetryHalted":"%s","autoRetryStep":"%s"}}' \
    "$1" "$([ "$2" = failed ] && echo b)" "$2" "$5" "$3" "$4"; }
  printf 'a\nb\n' > "$t/steps-ab"
  now=$(date -u -d 2026-12-04T10:20:00Z +%s)
  # Every combination of: the result of b (success, running, failed), cutoverComplete (true, false),
  # autoRetryHalted (true, empty), autoRetryStep (b, empty, another step) and the age of b's end
  # (recent: 5 minutes, under FAIL_GRACE; old: 15 minutes). One row per result and flag; its 12
  # cells are the exit codes for halted/retry/age in the order tbr tbo t-r t-o tar tao -br -bo --r --o -ar -ao.
  # 0 completed, 1 failed for good, 3 goes on.
  judge_table='success true  000000000000
success false 333333333333
running true  333333333333
running false 333333333333
failed  true  111111333131
failed  false 111111333131'
  bad_cells=""
  while read -r res comp cells; do
    i=0
    for h in true ""; do for r in b "" a; do for age in 2026-12-04T10:15:00Z 2026-12-04T10:05:00Z; do
      want=${cells:$i:1}; i=$((i + 1))
      st "$comp" "$res" "$h" "$r" "$age" > "$t/st.json"
      if handover_judge R "$t/steps-ab" "$now" < "$t/st.json" > /dev/null 2>&1; then got=0; else got=$?; fi
      [ "$got" = "$want" ] || bad_cells+="$res/$comp/halted=${h:--}/retry=${r:--}/end=$age: $got want $want; "
    done; done; done
  done <<< "$judge_table"
  same "handover_judge: every combination of result, cutoverComplete, halted, retry step and age of the failure (72 cells) gives its exit code" "" printf '%s' "$bad_cells"
  printf 'a\nownership-pivot\n# a comment\nb\n' > "$t/steps-target"
  st false failed "" "" 2026-12-04T10:15:00Z > "$t/st.json"
  same "handover_judge: one line per step with its result and seconds, and each step of the file the chain lacks as absent" \
    "R a success 30|R b failed 840|R ownership-pivot absent -" bash -c "$(declare -f handover_judge); FAIL_GRACE=$FAIL_GRACE STALL_LIMIT=$STALL_LIMIT handover_judge R '$t/steps-target' $now < '$t/st.json' | tr '\n' '|' | sed 's/|\$//'"
  printf '{"cutoverComplete":false,"steps":[{"name":"a","result":""}]}' > "$t/st-pending.json"
  # judge_lines <arguments of handover_judge>: its lines, whatever its exit code.
  judge_lines() { handover_judge "$@" || true; }
  same "handover_judge: a step with no result yet is pending, with no seconds" "R a pending -" judge_lines R /dev/null "$now" < "$t/st-pending.json"
  printf '{"cutoverComplete":true,"steps":[]}' > "$t/st-empty.json"
  expect 3 "handover_judge: cutoverComplete with no step is not a completed flip" handover_judge R /dev/null "$now" < "$t/st-empty.json"
  expect 2 "handover_judge: input that is not a status answer is an error" handover_judge R /dev/null "$now" < "$t/hr-junk.json"
  printf '{"error":"cutover-unconfigured"}' > "$t/st-err.json"
  expect 2 "handover_judge: an error answer is not a status answer" handover_judge R /dev/null "$now" < "$t/st-err.json"
  same "handover-steps.txt: the six steps of the flip" "harbor-prewarm ownership-pivot upstream-flip registry-pivot parent-release egress-block-test" \
    bash -c "grep -v -e '^#' -e '^\$' '$ROOT/$HERE/fixtures/handover-steps.txt' | awk '{print \$1}' | tr '\n' ' ' | sed 's/ \$//'"
  same "handover-steps.txt: each step the chain lacks today names the story that adds it" "ownership-pivot SOV-420|upstream-flip SOV-240|parent-release SOV-435" \
    bash -c "awk '!/^#/ && NF == 2' '$ROOT/$HERE/fixtures/handover-steps.txt' | tr '\n' '|' | sed 's/|\$//'"

  # The end of the flip (repair of the run of 5 Dec 2026, handover-proof-4). The engine stopped in
  # its pre-step secondary-kubeconfigs, a name that is no step: failedStep and lastError, every
  # step still without a result, the reconciler never took it up.
  printf '{"cutoverComplete":false,"failedStep":"secondary-kubeconfigs","lastError":"cutover: deployment d expects 1 secondary region(s) but no candidate kubeconfig paths resolved","cutoverLastAttemptStartedAt":"2026-12-04T10:19:59Z","steps":[{"name":"a","result":""},{"name":"b","result":""}],"raw":{"autoRetryStep":"","autoRetryHalted":""}}' > "$t/st-prestep.json"
  expect 1 "handover_judge: a top-level failedStep that is no step's name (the engine stopped in a pre-step) fails at once" \
    handover_judge R "$t/steps-ab" "$now" 0 < "$t/st-prestep.json"
  same "handover_judge: and its last line names failedStep and the engine's error text" \
    "R failed: the engine stopped outside its steps; failedStep secondary-kubeconfigs, lastError: cutover: deployment d expects 1 secondary region(s) but no candidate kubeconfig paths resolved" \
    bash -c "$(declare -f handover_judge); FAIL_GRACE=$FAIL_GRACE STALL_LIMIT=$STALL_LIMIT handover_judge R '$t/steps-ab' $now 0 < '$t/st-prestep.json' | tail -n 1"
  # A status that does not change while no step runs: pending steps, no failedStep.
  printf '{"cutoverComplete":false,"steps":[{"name":"a","result":"success","startedAt":"2026-12-04T10:00:00Z","finishedAt":"2026-12-04T10:00:30Z"},{"name":"b","result":""}],"raw":{}}' > "$t/st-still.json"
  expect 3 "handover_judge: a status unchanged for less than STALL_LIMIT seconds while no step runs goes on" \
    handover_judge R "$t/steps-ab" "$now" $(( STALL_LIMIT - 1 )) < "$t/st-still.json"
  expect 1 "handover_judge: a status unchanged for STALL_LIMIT seconds while no step runs fails" \
    handover_judge R "$t/steps-ab" "$now" "$STALL_LIMIT" < "$t/st-still.json"
  printf '{"cutoverComplete":false,"steps":[{"name":"a","result":"success"},{"name":"b","result":"running","startedAt":"2026-12-04T10:01:00Z"}],"raw":{}}' > "$t/st-busy.json"
  expect 3 "handover_judge: a running step is never judged by the time the status stood still (its Job may run long)" \
    handover_judge R "$t/steps-ab" "$now" "$HANDOVER_LIMIT" < "$t/st-busy.json"
  expect 0 "STALL_LIMIT: under HANDOVER_LIMIT, and above the longest silent wait of the cutover (20 minutes and a 2-minute tick)" \
    bash -c "[ $STALL_LIMIT -lt $HANDOVER_LIMIT ] && [ $STALL_LIMIT -gt $(( 20 * 60 + 2 * 60 )) ]"
  # follow_flip on a status that never changes, with a clock that its pauses move (no real
  # sleep): it ends as failed at STALL_LIMIT, not at HANDOVER_LIMIT.
  echo 1000000 > "$t/clock"
  still_flip() (
    console() { cp "$t/st-still.json" "$3"; echo 200; }
    now_s() { cat "$t/clock"; }
    nap() { echo $(( $(cat "$t/clock") + $1 )) > "$t/clock"; }
    log() { :; }
    follow_flip R "$t/steps-ab" "$t/st-follow.json" "$t/lines-follow"
  )
  expect 1 "follow_flip: a status that never changes ends the wait as failed" still_flip
  same "follow_flip: at STALL_LIMIT seconds, not at HANDOVER_LIMIT" "handover: the flip ended after ${STALL_LIMIT}s: R failed: the status has not changed for ${STALL_LIMIT}s (bound ${STALL_LIMIT}s) and no step is running; failedStep -" \
    tail -n 1 "$t/out"
  # Every present step succeeded and the chain lacks a later step: the flip passes, the later step
  # is printed with its story and not waited for.
  printf 'a\nownership-pivot SOV-420\nb\n' > "$t/steps-later"
  printf '{"cutoverComplete":true,"steps":[{"name":"a","result":"success"},{"name":"b","result":"success"}],"raw":{}}' > "$t/st-done.json"
  expect 0 "handover_judge: every present step success with a later step absent passes (an absent step is never waited for)" \
    handover_judge R "$t/steps-later" "$now" 0 < "$t/st-done.json"
  same "handover_judge: the absent later step is printed as not built yet, with the story that adds it" "R ownership-pivot absent - not built yet (SOV-420)" \
    bash -c "$(declare -f handover_judge); FAIL_GRACE=$FAIL_GRACE STALL_LIMIT=$STALL_LIMIT handover_judge R '$t/steps-later' $now 0 < '$t/st-done.json' | tail -n 1"
  # A step that failed for good fails, as before.
  st false failed true "" 2026-12-04T10:15:00Z > "$t/st.json"
  expect 1 "handover_judge: a step failed and the API spent its repetitions fails, as before" handover_judge R "$t/steps-ab" "$now" 0 < "$t/st.json"
  same "handover_judge: and its last line names the step and failedStep" "R failed: step b failed and the API spent its repetitions; failedStep b" \
    bash -c "$(declare -f handover_judge); FAIL_GRACE=$FAIL_GRACE STALL_LIMIT=$STALL_LIMIT handover_judge R '$t/steps-ab' $now 0 < '$t/st.json' | tail -n 1"

  # The parent's courier role (deliver_peer) and the check before the flip (check_peer).
  printf 'apiVersion: v1\nclusters:\n- cluster:\n    certificate-authority-data: Q0E=\n    server: https://172.30.2.10:6443\n  name: default\ncontexts:\n- context:\n    cluster: default\n    user: default\n  name: default\ncurrent-context: default\nkind: Config\nusers:\n- name: default\n  user:\n    client-certificate-data: Q0VSVA==\n    client-key-data: S0VZ\n' > "$t/b.kubeconfig"
  same "server_host: the address of the API server of a kubeconfig of the pack" "172.30.2.10" server_host "$t/b.kubeconfig"
  printf 'clusters:\n- cluster:\n    server: https://region-b.example:6443\n' > "$t/name.kubeconfig"
  expect 1 "server_host: a server named by a host name is refused (the route wants an address)" server_host "$t/name.kubeconfig"
  peer_body dep1 region-b "$t/b.kubeconfig" 172.30.2.10 > "$t/body.json" || true
  same "peer_body: the fields of the route's body (deploymentId, regionKey, kubeconfigYaml, nodeInternalIp)" "deploymentId,kubeconfigYaml,nodeInternalIp,regionKey" \
    jq -r 'keys | join(",")' "$t/body.json"
  expect 0 "peer_body: the kubeconfig is carried whole, byte for byte" bash -c "jq -j .kubeconfigYaml '$t/body.json' | cmp -s - '$t/b.kubeconfig'"
  same "peer_body: the deployment, the region and the address" "dep1 region-b 172.30.2.10" jq -r '"\(.deploymentId) \(.regionKey) \(.nodeInternalIp)"' "$t/body.json"
  peer_check_pod reg/kubectl:1 region-b.yaml > "$t/pod.json" || true
  same "peer_check_pod: in the cutover's namespace, the Secret mounted where the step Jobs mount it" "catalyst cutover-secondary-kubeconfigs /secondary-kubeconfigs true" \
    jq -r '"\(.metadata.namespace) \(.spec.volumes[] | select(.name == "secondary-kubeconfigs") | .secret.secretName) \(.spec.containers[0].volumeMounts[] | select(.name == "secondary-kubeconfigs") | "\(.mountPath) \(.readOnly)")"' "$t/pod.json"
  same "peer_check_pod: lists the namespaces with the key of the region, in the given image, as a user that is not root" \
    "reg/kubectl:1|kubectl --kubeconfig /secondary-kubeconfigs/region-b.yaml --request-timeout=20s get namespaces -o name|1001 true" \
    jq -r '.spec.containers[0] | "\(.image)|\(.command | join(" "))|\(.securityContext.runAsUser) \(.securityContext.runAsNonRoot)"' "$t/pod.json"
  same "variables.env: nothing but the start route starts the flip (HANDOVER_AUTO false), and its hold is 30 seconds" \
    "HANDOVER_AUTO=false HANDOVER_HOLD_SECONDS=30" bash -c "grep -e '^HANDOVER_AUTO=' -e '^HANDOVER_HOLD_SECONDS=' '$ROOT/$HERE/fixtures/variables.env' | tr '\n' ' ' | sed 's/ \$//'"

  # The lifecycle checks (SOV-212). gate <id> <owner> <state> <runs_in> <implementation>: one check.
  gate() { printf '{"id":"%s","owner":"%s","state":"%s","runs_in":%s,"implementation":"%s"}' "$@"; }
  printf '{"schema":"s","checks":[%s,%s,%s,%s,%s,%s,%s,%s]}' \
    "$(gate SOV-G01 SOV expected-fail '["local","cloud"]' tests/acceptance/sovereign/internal/suite/check_born_local.go)" \
    "$(gate SOV-G02 SOV expected-fail '["cloud"]' tests/acceptance/sovereign/internal/suite/x.go)" \
    "$(gate SOV-G03 SOV not-built '["local","cloud"]' '')" \
    "$(gate SOV-G09 SOV expected-fail '["local"]' scripts/restore-drill.sh)" \
    "$(gate SOV-G17 SOV required '["local"]' tests/acceptance/sovereign/internal/suite/y.go)" \
    "$(gate FND-G01 FND required '["local"]' tests/acceptance/sovereign/internal/suite/z.go)" \
    "$(gate SOV-G21 SOV not-built '["local"]' tests/acceptance/sovereign/internal/suite/w.go)" \
    "$(gate SOV-G20 SOV expected-fail '["local"]' tests/acceptance/sovereign/README.md)" > "$t/gates.json"
  same "assert_plan: a lifecycle check that lists local runs when expected-fail or required and a Go file of the suite, else is not-built; others are left out" \
    "run SOV-G01 expected-fail|not-built SOV-G03|not-built SOV-G09|run SOV-G17 required|not-built SOV-G21|not-built SOV-G20" oneline assert_plan < "$t/gates.json"
  same "assert_manifest: the manifest the suite gets holds the checks of the area SOV only" "SOV-G01 SOV-G02 SOV-G03 SOV-G09 SOV-G17 SOV-G21 SOV-G20" \
    bash -c "$(declare -f assert_manifest); assert_manifest < '$t/gates.json' | jq -r '[.checks[].id] | join(\" \")'"
  expect 5 "assert_manifest: input that is not a gate manifest is an error" assert_manifest < "$t/hr-empty.json"

  # bringup_judge: the revoke of the bootstrap key waits for the bring-up drivers. The old order
  # (revoke with no wait: no release.bringUpPropagatedAt, no pivot.bringUpReaders) fails.
  local keys='"pivot.bootstrapSecretKeys":"{\"access_key\":\"huawei-ak\"}"' readers='"pivot.bringUpReaders":"[{\"namespace\":\"kube-system\",\"secret\":\"routes\",\"fields\":{\"access_key\":\"HW_AK\"}}]"'
  expect 0 "bringup_judge: credential-revoke not run yet" bringup_judge <<< "{$keys}"
  expect 0 "bringup_judge: the drivers ran on the own key before the revoke" bringup_judge <<< "{$keys,$readers,\"release.credential-revoke\":\"done\",\"release.bringUpPropagatedAt\":\"2026-12-20T10:00:00Z\"}"
  expect 1 "bringup_judge: the old order, revoked with no wait for the drivers, fails" bringup_judge <<< "{$keys,$readers,\"release.credential-revoke\":\"done\"}"
  expect 1 "bringup_judge: the old order, a pivot that records no bring-up readers, fails" bringup_judge <<< "{$keys,\"release.credential-revoke\":\"done\",\"release.bringUpPropagatedAt\":\"x\"}"
  expect 0 "bringup_judge: the local pack declares no bootstrap key and no reader" bringup_judge <<< '{"pivot.bootstrapSecretKeys":"{}","pivot.bringUpReaders":"[]","release.credential-revoke":"done"}'
  expect 1 "bringup_judge: the local pack's status of the old image (no reader record) fails" bringup_judge <<< '{"pivot.bootstrapSecretKeys":"{}","release.credential-revoke":"done"}'
  expect 2 "bringup_judge: not the data of a ConfigMap" bringup_judge <<< '[]'

  echo "self-test: $n cases, $fail failed"
  [ "$fail" = 0 ]
}

case "${1:-}" in
  parent) cmd_parent ;;
  bootstrap) cmd_bootstrap ;;
  handover) cmd_handover ;;
  assert) cmd_assert ;;
  evidence) cmd_evidence ;;
  attach) shift; cmd_attach "$@" ;;
  copy) shift; [ $# = 4 ] || usage; cmd_copy "$@" ;;
  down) cmd_down ;;
  --self-test) self_test ;;
  *) usage ;;
esac
