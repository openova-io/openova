#!/bin/sh
# regcache.sh - the runner's pull-through registry caches, kept between runs.
#
# The machines of the local pack (conformance-local, test-mesh-hermetic) pull every image of the
# kit at each install: two regions, three machines, from the upstream registries. One cache per
# upstream host the pack's registry file names (scripts/local-pack.sh, MIRROR), each a
# registry:2 in proxy mode on the machine's docker0 address (never reachable from outside the
# machine), its blobs under /var/lib/ci/regcache/<name>:
#   5001 ghcr.io            (with the registry pull credential: our private images too)
#   5002 quay.io
#   5003 registry.k8s.io
#   5004 mirror.gcr.io      (the pack's docker.io)
#   5005 registry-1.docker.io
# It writes /var/lib/ci/regcache/registries.yaml: the pack's registry file with each cache
# before the upstream it stands for, the upstreams kept as the fallbacks, the same rewrite; and
# the hosts the kit names directly (ghcr.io, quay.io, registry.k8s.io: cilium, flux) through their
# caches too, each with the host itself as the fallback.
# run-workflow.sh hands that body to the pack as LOCAL_PACK_REGISTRY_MIRROR. The images keep
# their names and digests; only where their bytes come from changes. Run as root; idempotent.
set -eu
IMAGE=registry@sha256:a3d8aaa63ed8681a604f1dea0aa03f100d5895b6a58ace528858a7b332415373 # registry:2.8.3
ADDR="${OWNCI_REGCACHE_ADDR:-$(ip -4 -o addr show docker0 | awk '{print $4}' | cut -d/ -f1)}"
[ -n "$ADDR" ] || { echo "regcache: no docker0 address"; exit 1; }
CRED=/etc/ownci/ghcr-pull.token
umask 077
mkdir -p /etc/ownci/regcache /var/lib/ci/regcache

cache() { # name port upstream [credential file]
  name="$1"
  port="$2"
  up="$3"
  cfg="/etc/ownci/regcache/$name.yml"
  {
    printf 'version: 0.1\nlog:\n  level: info\n  accesslog:\n    disabled: false\n'
    printf 'storage:\n  filesystem:\n    rootdirectory: /var/lib/registry\n  cache:\n    blobdescriptor: inmemory\n'
    printf 'http:\n  addr: %s:%s\nproxy:\n  remoteurl: %s\n' "$ADDR" "$port" "$up"
    if [ -n "${4:-}" ] && [ -s "$4" ]; then
      printf '  username: ownci\n  password: "%s"\n' "$(cat "$4")"
    fi
  } > "$cfg.new"
  chmod 600 "$cfg.new"
  if [ -f "$cfg" ] && cmp -s "$cfg" "$cfg.new" && docker inspect -f '{{.State.Running}}' "ownci-regcache-$name" 2> /dev/null | grep -q true; then
    rm -f "$cfg.new"
    echo "regcache: $name runs on $ADDR:$port ($up)"
    return 0
  fi
  mv "$cfg.new" "$cfg"
  docker rm -f "ownci-regcache-$name" > /dev/null 2>&1 || true
  mkdir -p "/var/lib/ci/regcache/$name"
  docker run -d --name "ownci-regcache-$name" --restart=always --network host \
    -v "$cfg:/etc/docker/registry/config.yml:ro" -v "/var/lib/ci/regcache/$name:/var/lib/registry" \
    "$IMAGE" > /dev/null
  echo "regcache: $name started on $ADDR:$port ($up)"
}

cache ghcr 5001 https://ghcr.io "$CRED"
cache quay 5002 https://quay.io
cache k8s 5003 https://registry.k8s.io
cache gcr 5004 https://mirror.gcr.io
cache dockerhub 5005 https://registry-1.docker.io

# The pack's registry file (scripts/local-pack.sh MIRROR) with the caches first. The $2 is the
# registry's, not the shell's.
# shellcheck disable=SC2016
body='mirrors:
  docker.io:
    endpoint:
      - "http://ADDR:5004"
      - "https://mirror.gcr.io"
  ghcr.io:
    endpoint:
      - "http://ADDR:5001"
      - "https://ghcr.io"
  quay.io:
    endpoint:
      - "http://ADDR:5002"
      - "https://quay.io"
  registry.k8s.io:
    endpoint:
      - "http://ADDR:5003"
      - "https://registry.k8s.io"
  harbor.openova.io:
    endpoint:
      - "http://ADDR:5001"
      - "http://ADDR:5002"
      - "http://ADDR:5003"
      - "http://ADDR:5004"
      - "http://ADDR:5005"
      - "https://ghcr.io"
      - "https://quay.io"
      - "https://registry.k8s.io"
      - "https://mirror.gcr.io"
      - "https://registry-1.docker.io"
    rewrite:
      "^proxy-(ghcr|quay|k8s|dockerhub|docker)/(.*)": "$2"'
printf '%s\n' "$body" | sed "s|ADDR|$ADDR|g" > /var/lib/ci/regcache/registries.yaml
chmod 644 /var/lib/ci/regcache/registries.yaml
for p in 5001 5002 5003 5004 5005; do
  code="$(curl -s -o /dev/null -w '%{http_code}' --max-time 10 "http://$ADDR:$p/v2/" || true)"
  echo "regcache: http://$ADDR:$p/v2/ answers $code"
done
du -sh /var/lib/ci/regcache 2> /dev/null | sed 's/^/regcache: on disk /'
