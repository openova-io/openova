#!/usr/bin/env bash
# SOV-662: runs copier_test.go, the shipped copier against a real API server.
#
# It takes the copier's program out of the published image of the version that
# ../../Chart.yaml pins, and starts it as an ordinary process beside the API
# server and etcd of controller-runtime's envtest: no container runtime and no
# cluster. It downloads all three, so no workflow runs it: run it again when
# the pin moves. Usage: run.sh <work directory> [go test flags]
#
# COPIER_VERSION=7.1.288 runs another version: that one is red.
# The exit status is the test's.
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
work="$(mkdir -p "${1:?usage: run.sh <work directory> [go test flags]}" && cd "$1" && pwd)"
shift

pinned="$(yq -e '.dependencies[] | select(.name == "reflector") | .version' "$here/../../Chart.yaml")"
version="${COPIER_VERSION:-$pinned}"
image="docker.io/emberstack/kubernetes-reflector:$version"
arch="$(go env GOARCH)"

root="$work/copier-$version"
if [ ! -f "$root/complete" ]; then
  mkdir -p "$root"
  go run github.com/google/go-containerregistry/cmd/crane@v0.20.2 \
    export --platform "linux/$arch" "$image" "$root/image.tar"
  tar -xf "$root/image.tar" -C "$root" --no-same-owner app usr/share/dotnet
  touch "$root/complete"
fi

mkdir -p "$work/module"
cp "$here/copier_test.go" "$work/module/copier_test.go"

# L4 takes the platform's Git token Secret as bp-catalyst-platform renders it:
# its one template in a chart of its own. The template renders only when the
# cluster holds gitea/gitea-admin-secret, so its lookups answer from a file.
token="$work/token-chart"
mkdir -p "$token/templates"
printf 'apiVersion: v2\nname: token\nversion: 0.0.0\n' > "$token/Chart.yaml"
printf 'giteaWait: {}\n' > "$token/values.yaml"
sed -E 's#lookup "v1" "Secret" ([^ )}]+) ([^ )}]+)#(include "live" (list \1 \2) | fromYaml)#g' \
  "$here/../../../../../products/catalyst/chart/templates/catalyst-gitea-token-secret.yaml" \
  > "$token/templates/token.yaml"
printf '%s\n' '{{- define "live" -}}' \
  '{{- if eq (join "/" .) "gitea/gitea-admin-secret" }}{data: {username: dQ==, password: cA==}}{{ end -}}' \
  '{{- end -}}' > "$token/templates/_live.tpl"
helm template catalyst-platform "$token" --namespace catalyst-system > "$work/token.yaml"
yq -e -o=json 'select(.kind == "Secret")' "$work/token.yaml" > "$work/module/hook-token.json"

cd "$work/module"
[ -f go.mod ] || go mod init copier-live
go get sigs.k8s.io/controller-runtime@v0.19.4
go mod tidy
assets="$(go run sigs.k8s.io/controller-runtime/tools/setup-envtest@release-0.19 \
  use 1.31.x -p path --bin-dir "$work/envtest")"

echo "copier $version, API server from $assets"
KUBECONFIG=/dev/null KUBEBUILDER_ASSETS="$assets" COPIER_ROOT="$root" \
  go test -v -count=1 "$@" .
