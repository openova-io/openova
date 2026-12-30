# kit-registry.sh - the kit artifact of a tree under test: built, signed with a key of the run and
# served from a registry the machines reach (SOV-510). Sourced, never run, by scripts/local-pack.sh
# (every install of the local pack) and tests/hermetic/handover/handover.sh (the fixture parent):
# one implementation of "build, sign, serve, verify", the way a Sovereign verifies a release.
# Requires bash, git, docker, jq, oras and cosign; kr_build needs a sovereign-ops binary.
# No function publishes a port: the host reaches a registry container at its address on the
# default bridge, the machines at the one it gets on the pack's network.

# The registry: docker.io/library/registry:2.8.3, by the digest of its index.
KR_REGISTRY_IMAGE="docker.io/library/registry@sha256:a3d8aaa63ed8681a604f1dea0aa03f100d5895b6a58ace528858a7b332415373"
KR_PORT=5000
# What sovereign-ops release-build --kit-only reads of a commit: the kit, the value sets, and the
# one folder outside the kit that a kustomization.yaml of the kit names (the Sovereign kind of
# clusters/_template/sovereign-object). A kit that names another outside path makes the build
# fail and name it: add the path here.
KR_PATHS="clusters/_template tests/fixtures/variables products/catalyst/chart/crds"

# kr_keys <dir> <prefix>: a cosign key pair without a password, <dir>/<prefix>.key and .pub,
# made for this run in its work folder (never the release key). cosign reads its standard input
# from /dev/null: where a key file is there already it asks whether to overwrite it, and that
# question must fail at once instead of waiting for an answer (the callers make <dir> afresh).
kr_keys() {
  ( cd "$1" && COSIGN_PASSWORD="" cosign generate-key-pair --output-key-prefix "$2" < /dev/null > /dev/null 2>&1 ) && [ -s "$1/$2.pub" ]
}

# kr_source <tree> <commit> <dir> [<path>...]: the files of <commit> that the kit build reads
# (KR_PATHS and the paths given), extracted into <dir>.
kr_source() {
  local tree=$1 commit=$2 dir=$3
  shift 3
  mkdir -p "$dir"
  # shellcheck disable=SC2086
  git -C "$tree" archive --format=tar "$commit" $KR_PATHS "$@" | tar -x -C "$dir"
}

# kr_commit <dir> <message>: <dir> as one commit of a new repository, at a fixed date, so that
# the same files make the same kit; prints the commit.
kr_commit() {
  ( cd "$1" && git init -q && git add -A && GIT_AUTHOR_DATE=2026-01-01T00:00:00Z GIT_COMMITTER_DATE=2026-01-01T00:00:00Z \
      git -c user.name=kit-registry -c user.email=kit@registry.invalid commit -q -m "$2" && git rev-parse HEAD )
}

# kr_build <sovereign-ops> <repo> <commit> <version> <out>: release-build --kit-only; prints the
# reference name and the digest of the kit artifact, tab separated.
kr_build() {
  "$1" release-build --kit-only --repo "$2" --commit "$3" --version "$4" --out "$5" > "$5.log" 2>&1 || { cat "$5.log" >&2; return 1; }
  jq -r '.manifests[] | [.annotations["org.opencontainers.image.ref.name"], .digest] | @tsv' "$5/oci/index.json"
}

# kr_registry <container> <volume>: starts the registry, plain HTTP on KR_PORT, on the default
# bridge (once: a running one is kept); prints its address there once it answers /v2/.
kr_registry() {
  local ip t=0
  if ! docker inspect "$1" > /dev/null 2>&1; then
    docker volume create "$2" > /dev/null && docker run -d --name "$1" -v "$2:/var/lib/registry" "$KR_REGISTRY_IMAGE" > /dev/null || return 1
  fi
  ip=$(docker inspect -f '{{with index .NetworkSettings.Networks "bridge"}}{{.IPAddress}}{{end}}' "$1")
  [ -n "$ip" ] || return 1
  until curl -fsS -o /dev/null "http://$ip:$KR_PORT/v2/"; do
    t=$((t + 1)); [ "$t" -lt 30 ] || return 1; sleep 1
  done
  echo "$ip:$KR_PORT"
}

# kr_push <out> <registry> <reference name> <digest>: copies that artifact of the layout <out>/oci
# to <registry>/<reference name> over plain HTTP, and the registry must hold its tag at that digest.
kr_push() {
  oras cp --to-plain-http --from-oci-layout "$1/oci@$4" "$2/$3" > /dev/null \
    && [ "$(oras resolve --plain-http "$2/$3")" = "$4" ]
}

# kr_sign <reference@digest> <key> [<CA bundle>]: signs by digest with cosign, no transparency log;
# without a bundle the registry is plain HTTP.
kr_sign() {
  local http=--allow-http-registry
  [ -z "${3:-}" ] || http=""
  # shellcheck disable=SC2086
  SSL_CERT_FILE="${3:-/dev/null}" COSIGN_PASSWORD="" cosign sign --yes --tlog-upload=false $http --key "$2" "$1" > /dev/null 2>&1
}

# kr_verify <reference@digest> <public key> <other public key> [<CA bundle>]: exit 0 when the
# signature verifies with the key and is refused with the other one (as the machines judge it).
kr_verify() {
  local http=--allow-http-registry
  [ -z "${4:-}" ] || http=""
  # shellcheck disable=SC2086
  SSL_CERT_FILE="${4:-/dev/null}" cosign verify --insecure-ignore-tlog=true $http --key "$2" "$1" > /dev/null 2>&1 || return 1
  # shellcheck disable=SC2086
  ! SSL_CERT_FILE="${4:-/dev/null}" cosign verify --insecure-ignore-tlog=true $http --key "$3" "$1" > /dev/null 2>&1
}

# kr_host <IPv4 CIDR> <n>: host number <n> of the network, as cidrhost of OpenTofu.
kr_host() {
  local a b c d n
  IFS=./ read -r a b c d _ <<< "$1"
  n=$(( ((a << 24) | (b << 16) | (c << 8) | d) + $2 ))
  echo "$(( (n >> 24) & 255 )).$(( (n >> 16) & 255 )).$(( (n >> 8) & 255 )).$(( n & 255 ))"
}
