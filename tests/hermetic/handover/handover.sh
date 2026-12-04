#!/usr/bin/env bash
# handover.sh - the hand-over scenario, part 1 (SOV-210): a fixture parent, and two regions of
# the local provider pack bootstrapped against it. tests/hermetic/handover/Makefile runs it; the
# job handover-hermetic of .github/workflows/conformance-local.yaml runs the Makefile.
#
#   bash tests/hermetic/handover/handover.sh parent
#   bash tests/hermetic/handover/handover.sh bootstrap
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
#              both with the second key.
#            It writes DIR/parent.env (the digests, the version and the registry's address).
# bootstrap  Brings up two regions of the local pack (scripts/local-pack.sh up) with the reduced
#            kit fixtures/kit, the variables document of the contract fixture with the lines of
#            variables_file (fixtures/variables.env and the fixture CA, public key and version), and
#            the node registry mirror fixtures/registries.yaml, which sends every pull of a machine
#            to the fixture parent, with no other endpoint. Right after the apply, up calls
#            `handover.sh attach <network> <machine>...`: the registry joins the pack's network under
#            the name PARENT_HOST, and every machine gets the fixture CA at PARENT_CA_ON_MACHINE and
#            a line of /etc/hosts that names PARENT_HOST at the registry's address on that network
#            (HOSTS_ADD): the reduced kit holds the DNS front, so up gives every machine the host's
#            upstream name servers in place of Docker's resolver (resolver_plan of local-pack.sh),
#            and only Docker's resolver knows the names of the pack's network.
#            Then, in each region, the k3s CoreDNS resolves PARENT_HOST to that address (the key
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
# down       Removes the registry container and its volume, the line of /etc/hosts, and then the
#            pack (scripts/local-pack.sh down). Exit status of the pack's down.
#
# DIR is HANDOVER_DIR, default $RUNNER_TEMP/handover or /tmp/handover. Requires bash, git, go, kubectl,
# docker, openssl, curl, jq, yq (v4), helm, oras and cosign; parent also needs sudo -n for the line
# of /etc/hosts. --self-test needs bash, jq, yq, git, go and kubectl. Nothing publishes a port and nothing uses a
# node port: the machines reach the registry on the pack's own network.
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
# docker.io/library/registry:2.8.3, by the digest of its index.
REGISTRY_IMAGE="docker.io/library/registry@sha256:a3d8aaa63ed8681a604f1dea0aa03f100d5895b6a58ace528858a7b332415373"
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

log() { echo "[handover $(date -u +%H:%M:%S)] $*"; }
die() { echo "handover: $*" >&2; exit 1; }
usage() { sed -n '6,9p' "${BASH_SOURCE[0]}" | sed 's/^# //' >&2; exit 2; }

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

# coredns_entry <address>: the ConfigMap kube-system/coredns-custom with the one key COREDNS_KEY: a
# server block of the zone parent.test that answers PARENT_HOST with the address.
coredns_entry() {
  [[ "$1" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]] || return 1
  printf 'apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: coredns-custom\n  namespace: kube-system\ndata:\n'
  printf '  %s: |\n    parent.test:53 {\n        hosts {\n            %s %s\n        }\n    }\n' "$COREDNS_KEY" "$1" "$PARENT_HOST"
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
  ( cd "$DIR/keys" && COSIGN_PASSWORD="" cosign generate-key-pair --output-key-prefix release > /dev/null 2>&1 \
      && COSIGN_PASSWORD="" cosign generate-key-pair --output-key-prefix other > /dev/null 2>&1 ) || die "cosign could not make the key pairs"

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
  git -C "$ROOT" archive --format=tar HEAD clusters/_template infra/providers tests/fixtures/variables | tar -x -C "$DIR/src" \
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
  # Each artifact of release.yaml from its source; one without a tag gets a tag named by its digest.
  yq -o=json '.artifacts' "$rel" | jq -r '.[] | select(.kind != "provider-pack")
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
    SSL_CERT_FILE="$DIR/certs/bundle.pem" COSIGN_PASSWORD="" cosign sign --yes --tlog-upload=false --key "$DIR/keys/release.key" "$ref" \
      > "$DIR/sign.log" 2>&1 || { cat "$DIR/sign.log"; die "cosign could not sign $ref"; }
    SSL_CERT_FILE="$DIR/certs/bundle.pem" cosign verify --insecure-ignore-tlog=true --key "$DIR/keys/release.pub" "$ref" \
      > /dev/null 2> "$DIR/verify.log" || { cat "$DIR/verify.log"; die "the signature of $ref does not verify with the fixture key"; }
    if SSL_CERT_FILE="$DIR/certs/bundle.pem" cosign verify --insecure-ignore-tlog=true --key "$DIR/keys/other.pub" "$ref" > /dev/null 2>&1; then
      die "the signature of $ref verifies with a key that did not sign it"
    fi
    log "signed: $ref"
  done
  printf 'PARENT_IP=%s\nVERSION=%s\nBOM_DIGEST=%s\nKIT_DIGEST=%s\nCOPIED=%s\n' "$ip" "$VERSION" "$bom" "$kit" "$(grep -c . "$DIR/copies.txt")" > "$DIR/parent.env"
  log "parent: done; $(grep -c . "$DIR/copies.txt") artifacts, catalyst-bom $bom, catalyst-kit $kit"
}

# attach <network> <machine>...: called by scripts/local-pack.sh up right after the apply.
cmd_attach() {
  local net=${1:-} m ip
  if [ -z "$net" ] || [ $# -lt 2 ]; then usage; fi
  shift
  if ! docker inspect -f '{{json .NetworkSettings.Networks}}' "$PARENT" | jq -e --arg n "$net" 'has($n)' > /dev/null; then
    docker network connect --alias "$PARENT_HOST" "$net" "$PARENT" || die "the registry could not join the network $net"
  fi
  ip=$(docker inspect -f "{{(index .NetworkSettings.Networks \"$net\").IPAddress}}" "$PARENT")
  [ -n "$ip" ] || die "the registry has no address on the network $net"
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
  log "attach: $PARENT is $PARENT_HOST at $ip on $net; the fixture CA and the line of $PARENT_HOST in /etc/hosts are on $*"
}

cmd_bootstrap() {
  local d="${LOCAL_PACK_DIR:-${RUNNER_TEMP:-/tmp}/local-pack}" branch commit code kc t0 last=0 all
  [ -f "$DIR/parent.env" ] || die "no $DIR/parent.env: run parent first"
  commit="${COMMIT:-$(git -C "$ROOT" rev-parse HEAD)}"
  branch="${BRANCH:-$(git -C "$ROOT" rev-parse --abbrev-ref HEAD)}"
  variables_file "$DIR/variables.env" "$DIR/certs/ca.pem" "$DIR/keys/release.pub"
  kit_releases "$ROOT/$KIT" > "$DIR/kit-releases.txt" || die "the kit $KIT does not build"
  [ -s "$DIR/kit-releases.txt" ] || die "the kit $KIT holds no HelmRelease"
  kit_suspends "$ROOT/$KIT" > "$DIR/kit-suspends.txt" || die "the kit $KIT suspends a release by a value that is neither true nor a variable"
  # The command line of the hook quotes the path of this script (a checkout path may hold a space).
  bash "$PACK" up --regions 2 --branch "$branch" --commit "$commit" ${CHANGED:+--changed "$CHANGED"} \
    --kit "$KIT" --variables "$DIR/variables.env" --mirror "$ROOT/$HERE/fixtures/registries.yaml" \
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
    coredns_entry "$(cat "$DIR/parent-pack-ip")" \
      | kubectl --kubeconfig "$kc" apply --server-side --field-manager="$FIELD_MANAGER" -f - > /dev/null \
      || die "$code: the ConfigMap kube-system/coredns-custom was not applied"
    kubectl --kubeconfig "$kc" -n kube-system patch deploy coredns --field-manager="$FIELD_MANAGER" \
      -p "{\"spec\":{\"template\":{\"metadata\":{\"annotations\":{\"catalyst.openova.io/restartedAt\":\"$(date -u +%FT%TZ)\",\"catalyst.openova.io/restartedBy\":\"$FIELD_MANAGER\"}}}}}" > /dev/null \
      || die "$code: CoreDNS was not restarted"
    log "$code: CoreDNS resolves $PARENT_HOST"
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

cmd_down() {
  if docker inspect "$PARENT" > /dev/null 2>&1; then docker rm -f "$PARENT" > /dev/null || log "the container $PARENT was not removed"; fi
  if docker volume inspect "$PARENT_VOLUME" > /dev/null 2>&1; then docker volume rm "$PARENT_VOLUME" > /dev/null || log "the volume $PARENT_VOLUME was not removed"; fi
  if grep -q " $HOSTS_MARK\$" /etc/hosts 2> /dev/null; then sudo -n sed -i "/ $HOSTS_MARK\$/d" /etc/hosts || log "the line of $PARENT_HOST stays in /etc/hosts"; fi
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
  fk() { printf 'apiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\nmetadata:\n  name: %s\n  namespace: flux-system\nspec:\n  path: ./clusters/_template/%s\n  sourceRef:\n    kind: %s\n    name: openova\n' "$1" "$2" "${3:-GitRepository}"; }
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
  fk only-b only-b OCIRepository > "$t/tree5/clusters/_template/bootstrap-kit/02-b.yaml"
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
  coredns_entry 10.0.0.5 > "$t/coredns.yaml" || true
  same "coredns_entry: one server block of the zone parent.test answers the parent's name" "parent.test:53|10.0.0.5 registry.parent.test" \
    bash -c "yq '.data[\"$COREDNS_KEY\"]' '$t/coredns.yaml' | awk 'NR == 1 {printf \"%s|\", \$1} \$2 == \"$PARENT_HOST\" {print \$1, \$2}'"
  expect 1 "coredns_entry: an address that is not IPv4 is refused" coredns_entry "10.0.0.5; evil"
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

  echo "self-test: $n cases, $fail failed"
  [ "$fail" = 0 ]
}

case "${1:-}" in
  parent) cmd_parent ;;
  bootstrap) cmd_bootstrap ;;
  attach) shift; cmd_attach "$@" ;;
  copy) shift; [ $# = 4 ] || usage; cmd_copy "$@" ;;
  down) cmd_down ;;
  --self-test) self_test ;;
  *) usage ;;
esac
