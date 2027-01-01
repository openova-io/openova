#!/bin/sh
# install-tools.sh - puts the tools of the job image in place (Containerfile, at build time).
#
#   sh install-tools.sh            as root in the image: the programs of versions.env and the
#                                  Ubuntu packages of packages.txt
#   sh install-tools.sh <folder>   the programs alone, under <folder>, without root: a test
#
# versions.env and packages.txt lie beside this script. Each program has one version and one
# checksum there; the packages come from Ubuntu's archive as it stood at APT_SNAPSHOT, so two
# builds of one commit hold the same versions. A download that does not match ends the build.
set -eu
here="$(cd "$(dirname "$0")" && pwd)"
# shellcheck source=scripts/ci-runner/versions.env
. "$here/versions.env"
root="${1:-}"
bin="$root/usr/local/bin"
t="$(mktemp -d)"
trap 'rm -rf "$t"' EXIT
mkdir -p "$bin" "$root/usr/bin"

fetch() { # url sha256 file
  curl -fsSL --retry 5 --retry-delay 3 -o "$3" "$1"
  printf '%s  %s\n' "$2" "$3" | sha256sum -c - > /dev/null
}

program() { # url sha256 destination
  fetch "$1" "$2" "$t/program"
  install -m 0755 "$t/program" "$3"
}

packed() { # url sha256 member destination
  fetch "$1" "$2" "$t/packed.tgz"
  tar -xzf "$t/packed.tgz" -C "$t" "$3"
  install -m 0755 "$t/$3" "$4"
}

yq() { # version sha256 destination
  program "https://github.com/mikefarah/yq/releases/download/$1/yq_linux_amd64" "$2" "$3"
}

kind() { # version sha256 destination
  program "https://kind.sigs.k8s.io/dl/$1/kind-linux-amd64" "$2" "$3"
}

kyverno() { # version sha256 destination
  packed "https://github.com/kyverno/kyverno/releases/download/$1/kyverno-cli_$1_linux_x86_64.tar.gz" "$2" kyverno "$3"
}

# The base image has another yq in /usr/bin: this one takes its place.
yq "$YQ_VERSION" "$YQ_SHA256" "$root/usr/bin/yq"
kind "$KIND_VERSION" "$KIND_SHA256" "$bin/kind"
kyverno "$KYVERNO_VERSION" "$KYVERNO_SHA256" "$bin/kyverno"
# The second versions some workflows pin, each under <tool>-<version>.
yq "$YQ_SECOND_VERSION" "$YQ_SECOND_SHA256" "$bin/yq-$YQ_SECOND_VERSION"
kind "$KIND_SECOND_VERSION" "$KIND_SECOND_SHA256" "$bin/kind-$KIND_SECOND_VERSION"
kyverno "$KYVERNO_SECOND_VERSION" "$KYVERNO_SECOND_SHA256" "$bin/kyverno-$KYVERNO_SECOND_VERSION"

program "https://dl.k8s.io/release/${KUBECTL_VERSION}/bin/linux/amd64/kubectl" "$KUBECTL_SHA256" "$bin/kubectl"
program "https://github.com/sigstore/cosign/releases/download/${COSIGN_VERSION}/cosign-linux-amd64" "$COSIGN_SHA256" "$bin/cosign"
packed "https://get.helm.sh/helm-${HELM_VERSION}-linux-amd64.tar.gz" "$HELM_SHA256" linux-amd64/helm "$bin/helm"
packed "https://github.com/oras-project/oras/releases/download/v${ORAS_VERSION}/oras_${ORAS_VERSION}_linux_amd64.tar.gz" "$ORAS_SHA256" oras "$bin/oras"
# gh.real: the name gh is the wrapper gh-dispatch.sh (Containerfile).
packed "https://github.com/cli/cli/releases/download/v${GH_VERSION}/gh_${GH_VERSION}_linux_amd64.tar.gz" "$GH_SHA256" \
  "gh_${GH_VERSION}_linux_amd64/bin/gh" "$bin/gh.real"

fetch "https://go.dev/dl/go${GO_VERSION}.linux-amd64.tar.gz" "$GO_SHA256" "$t/go.tgz"
tar -xzf "$t/go.tgz" -C "$root/usr/local"
ln -sf ../go/bin/go "$bin/go"
ln -sf ../go/bin/gofmt "$bin/gofmt"

[ -z "$root" ] || exit 0

# pip installs into the system Python, as on GitHub's machine ("pip install pyyaml" in a step
# without setup-python; Ubuntu 24.04 refuses it otherwise, PEP 668).
printf '[global]\nbreak-system-packages = true\n' > /etc/pip.conf

for suite in noble noble-updates noble-security; do
  printf 'deb [signed-by=/usr/share/keyrings/ubuntu-archive-keyring.gpg] https://snapshot.ubuntu.com/ubuntu/%s %s main universe\n' \
    "$APT_SNAPSHOT" "$suite"
done > "$t/sources.list"
install -m 0644 "$t/sources.list" /etc/apt/job-image.list
export DEBIAN_FRONTEND=noninteractive
apt_snapshot() {
  apt-get -q -o Dir::Etc::sourcelist=/etc/apt/job-image.list -o Dir::Etc::sourceparts=/dev/null \
    -o Acquire::Retries=5 "$@"
}
apt_snapshot update
# shellcheck disable=SC2046 # one word a package
apt_snapshot -y --no-install-recommends install $(sed '/^#/d;/^$/d' "$here/packages.txt")
rm -rf /etc/apt/job-image.list /var/lib/apt/lists/*
