#!/bin/sh
# install.sh - make a fresh Ubuntu 24.04 machine a CI runner of this repository.
#
# Run as root on the machine, from a checkout of this folder:
#   sh install.sh
# It installs Docker, act, the tools of versions.env (each checked against its checksum), Go,
# Python with PyYAML, builds the program ownci and the image of the light jobs. It is safe to
# run again: a tool at its version is kept. The token is not installed here (see README.md).
set -eu
here="$(cd "$(dirname "$0")" && pwd)"
. "$here/versions.env"

export DEBIAN_FRONTEND=noninteractive
log() { printf '%s install: %s\n' "$(date -u +%H:%M:%S)" "$*"; }

fetch() { # url file sha256
  curl -fsSL --retry 5 --retry-delay 3 -o "$2" "$1"
  printf '%s  %s\n' "$3" "$2" | sha256sum -c - > /dev/null
}

has_version() { # expected-substring command [args]
  want="$1"
  shift
  command -v "$1" > /dev/null 2>&1 || return 1
  "$@" 2> /dev/null | grep -q -F -- "$want"
}

log "packages"
apt-get update -q
apt-get install -y -q ca-certificates curl gnupg git jq make unzip xz-utils zstd \
  python3 python3-pip python3-yaml python3-venv build-essential rsync uidmap \
  iptables kmod socat conntrack ebtables ethtool

if ! command -v docker > /dev/null 2>&1; then
  log "docker (the docker-ce packages of download.docker.com)"
  install -m 0755 -d /etc/apt/keyrings
  curl -fsSL https://download.docker.com/linux/ubuntu/gpg -o /etc/apt/keyrings/docker.asc
  chmod a+r /etc/apt/keyrings/docker.asc
  . /etc/os-release
  printf 'deb [arch=%s signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu %s stable\n' \
    "$(dpkg --print-architecture)" "$VERSION_CODENAME" > /etc/apt/sources.list.d/docker.list
  apt-get update -q
  apt-get install -y -q docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin
fi
systemctl enable --now docker
# The user runner (GitHub's runner user) may use Docker, as on GitHub's machines.
if id runner > /dev/null 2>&1; then usermod -aG docker runner; fi

# DNS: the subnet hands out 8.8.8.8 and 114.114.114.114; a job's lookup of sum.golang.org
# timed out once under load (pull request 9475). Three public resolvers, tried in turn.
mkdir -p /etc/systemd/resolved.conf.d
printf '[Resolve]\nDNS=8.8.4.4 1.1.1.1 8.8.8.8\nFallbackDNS=1.0.0.1 9.9.9.9\nCache=yes\n' > /etc/systemd/resolved.conf.d/ownci.conf
systemctl restart systemd-resolved

# Kernel settings the local pack and kind need for many machines on one host.
cat > /etc/sysctl.d/90-ownci.conf << 'EOF'
fs.inotify.max_user_watches = 1048576
fs.inotify.max_user_instances = 8192
vm.max_map_count = 262144
net.ipv4.ip_forward = 1
EOF
sysctl --system > /dev/null
for m in br_netfilter overlay ip_tables iptable_nat nf_conntrack; do modprobe "$m" || true; done

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

if ! has_version "${ACT_VERSION#v}" act --version; then
  log "act $ACT_VERSION"
  fetch "https://github.com/nektos/act/releases/download/${ACT_VERSION}/act_Linux_x86_64.tar.gz" "$tmp/act.tgz" "$ACT_SHA256"
  tar -xzf "$tmp/act.tgz" -C "$tmp" act
  install -m 0755 "$tmp/act" /usr/local/bin/act
fi

if ! has_version "go${GO_VERSION} " /usr/local/go/bin/go version; then
  log "go $GO_VERSION"
  fetch "https://go.dev/dl/go${GO_VERSION}.linux-amd64.tar.gz" "$tmp/go.tgz" "$GO_SHA256"
  rm -rf /usr/local/go
  tar -xzf "$tmp/go.tgz" -C /usr/local
fi
ln -sf /usr/local/go/bin/go /usr/local/bin/go
ln -sf /usr/local/go/bin/gofmt /usr/local/bin/gofmt

if ! has_version "$HELM_VERSION" helm version; then
  log "helm $HELM_VERSION"
  fetch "https://get.helm.sh/helm-${HELM_VERSION}-linux-amd64.tar.gz" "$tmp/helm.tgz" "$HELM_SHA256"
  tar -xzf "$tmp/helm.tgz" -C "$tmp" linux-amd64/helm
  install -m 0755 "$tmp/linux-amd64/helm" /usr/local/bin/helm
fi

if ! has_version "$YQ_VERSION" yq --version; then
  log "yq $YQ_VERSION"
  fetch "https://github.com/mikefarah/yq/releases/download/${YQ_VERSION}/yq_linux_amd64" "$tmp/yq" "$YQ_SHA256"
  install -m 0755 "$tmp/yq" /usr/local/bin/yq
fi

if ! has_version "$KUBECTL_VERSION" kubectl version --client; then
  log "kubectl $KUBECTL_VERSION"
  fetch "https://dl.k8s.io/release/${KUBECTL_VERSION}/bin/linux/amd64/kubectl" "$tmp/kubectl" "$KUBECTL_SHA256"
  install -m 0755 "$tmp/kubectl" /usr/local/bin/kubectl
fi

# By checksum, not by the version it prints: a job of a release accepts this program only so
# (stored-tofu.sh).
if ! printf '%s  %s\n' "$TOFU_BIN_SHA256" /usr/local/bin/tofu | sha256sum -c - > /dev/null 2>&1; then
  log "tofu $TOFU_VERSION"
  fetch "https://github.com/opentofu/opentofu/releases/download/v${TOFU_VERSION}/tofu_${TOFU_VERSION}_linux_amd64.tar.gz" "$tmp/tofu.tgz" "$TOFU_SHA256"
  tar -xzf "$tmp/tofu.tgz" -C "$tmp" tofu
  printf '%s  %s\n' "$TOFU_BIN_SHA256" "$tmp/tofu" | sha256sum -c - > /dev/null
  install -m 0755 "$tmp/tofu" /usr/local/bin/tofu
fi

if ! has_version "$KIND_VERSION" kind version; then
  log "kind $KIND_VERSION"
  fetch "https://kind.sigs.k8s.io/dl/${KIND_VERSION}/kind-linux-amd64" "$tmp/kind" "$KIND_SHA256"
  install -m 0755 "$tmp/kind" /usr/local/bin/kind
fi

if ! has_version "${COSIGN_VERSION#v}" cosign version; then
  log "cosign $COSIGN_VERSION"
  fetch "https://github.com/sigstore/cosign/releases/download/${COSIGN_VERSION}/cosign-linux-amd64" "$tmp/cosign" "$COSIGN_SHA256"
  install -m 0755 "$tmp/cosign" /usr/local/bin/cosign
fi

if ! has_version "$NODE_VERSION" node --version; then
  log "node $NODE_VERSION (the JavaScript actions of the jobs that run on the machine)"
  fetch "https://nodejs.org/dist/${NODE_VERSION}/node-${NODE_VERSION}-linux-x64.tar.xz" "$tmp/node.txz" "$NODE_SHA256"
  rm -rf /usr/local/node
  mkdir -p /usr/local/node
  tar -xJf "$tmp/node.txz" -C /usr/local/node --strip-components=1
  for b in node npm npx; do ln -sf "/usr/local/node/bin/$b" "/usr/local/bin/$b"; done
fi

# pip installs into the system Python, as on GitHub's machine ("pip install pyyaml" in a step
# of a job that runs on the machine; Ubuntu 24.04 refuses it otherwise, PEP 668).
printf '[global]\nbreak-system-packages = true\n' > /etc/pip.conf

if [ "${OWNCI_TOOLS_ONLY:-}" != 1 ]; then
  log "ownci (the program that selects the workflows, writes the event and the statuses)"
  (cd "$here/ownci" && CGO_ENABLED=0 go build -trimpath -o /usr/local/bin/ownci .)

  log "image of the light jobs: $RUNNER_IMAGE"
  docker pull -q "$ACT_BASE_IMAGE" > /dev/null
  docker build -q -t "$RUNNER_IMAGE" \
    --build-arg YQ_VERSION="$YQ_VERSION" --build-arg YQ_SHA256="$YQ_SHA256" \
    --build-arg KUBECTL_VERSION="$KUBECTL_VERSION" --build-arg KUBECTL_SHA256="$KUBECTL_SHA256" \
    --build-arg HELM_VERSION="$HELM_VERSION" --build-arg HELM_SHA256="$HELM_SHA256" \
    --build-arg KIND_VERSION="$KIND_VERSION" --build-arg KIND_SHA256="$KIND_SHA256" \
    --build-arg GO_VERSION="$GO_VERSION" --build-arg GO_SHA256="$GO_SHA256" \
    --build-arg GH_VERSION="$GH_VERSION" --build-arg GH_SHA256="$GH_SHA256" \
    -f "$here/image/Containerfile" "$here/image" > /dev/null
  # Go's build cache does not see a change of the C libraries of the image.
  sh "$here/go-cache.sh" empty
fi

install -d -m 0755 /var/lib/ci
install -d -m 0700 /root/.config/ownci /etc/ownci
# The registry pull credential, when it is there: docker and helm of the host log in with it.
if [ -s /etc/ownci/ghcr-pull.token ]; then sh "$here/registry-login.sh"; fi
# The trigger: ownci-poll.timer starts poll.sh every 2 minutes. It is installed here and
# enabled by hand once the tokens are in place: systemctl enable --now ownci-poll.timer
for u in ownci-poll.service ownci-poll.timer; do
  sed "s|/opt/ownci/src|$here|g" "$here/systemd/$u" > "/etc/systemd/system/$u"
done
systemctl daemon-reload
mkdir -p /var/lib/ci/queue/light /var/lib/ci/queue/host /var/lib/ci/queue/running /var/lib/ci/locks

# act asks for a default image on its first start when ~/.actrc is missing.
[ -f /root/.actrc ] || printf -- '-P ubuntu-latest=%s\n' "$RUNNER_IMAGE" > /root/.actrc

log "versions"
act --version
go version
helm version --short
yq --version
kubectl version --client 2> /dev/null | head -n 1
tofu version | head -n 1
kind version
docker version --format 'docker {{.Server.Version}}'
python3 --version
printf 'node %s\n' "$(node --version)"
# The marker poll.sh of the first machine reads before it gives this machine a run.
mkdir -p /var/lib/ci
date -u +%Y-%m-%dT%H:%M:%SZ > /var/lib/ci/.installed
log "done"
