#!/usr/bin/env bash
# The hook exists exactly when the Sovereign takes its images from its own
# registry and a capability is on, and Helm waits for it.
set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
OUT="$(mktemp)"
trap 'rm -f "$OUT"' EXIT

fail() { echo "[capability-images-render] FAIL: $*" >&2; exit 1; }

render() {
  helm template capability-images "$CHART_DIR" --namespace flux-system \
    --set image.tag=abcdef0 "$@" > "$OUT" || fail "helm template failed: $*"
}

nothing() {
  local name="$1"; shift
  render "$@"
  if grep -q '^kind:' "$OUT"; then fail "$name: something is rendered"; fi
  echo "[capability-images-render] PASS: $name renders nothing"
}

nothing "the origin serves the images" --set consume=origin --set capabilities=SPEECH=true
nothing "no capability at all" --set consume=local
nothing "every capability off" --set consume=local --set 'capabilities=A=false\,B=false'

render --set consume=local --set runningVersion=1.2.3 \
  --set 'capabilities=SPEECH=true\,OFF=false\,EMBED=on\,UNREAD='
# is <expression> <value>: the rendered document says exactly this.
is() {
  local got
  got="$(yq eval "$1" "$OUT")" || fail "yq cannot read $1"
  [ "$got" = "$2" ] || fail "$1 is '$got', not '$2'"
}
[ "$(grep -c '^kind:' "$OUT")" = 1 ] || fail "not exactly one object is rendered"
is '.kind' Job
is '.metadata.annotations."helm.sh/hook"' post-install,post-upgrade
is '.metadata.annotations."catalyst.openova.io/capabilities"' EMBED,SPEECH,UNREAD
is '.metadata.annotations."catalyst.openova.io/release"' 1.2.3
is '.metadata.labels."app.kubernetes.io/managed-by"' flux
# A failed Job must stay readable.
is '.metadata.annotations."helm.sh/hook-delete-policy" | test("hook-failed")' false
is '.spec.template.spec.serviceAccountName' release-sync
is '.spec.template.spec.containers | length' 1
is '.spec.template.spec.containers[0].args | join(" ")' capability-images
is '.spec.template.spec.containers[0].image | test("/sovereign-ops:abcdef0$")' true
is '[.spec.template.spec.containers[0].envFrom[].configMapRef.name] | join(" ")' \
  "sovereign-variables sovereign-release"
# The program reads the switches from this one variable: without it the hook
# would ask for the whole release, also what is off.
is '.spec.template.spec.containers[0].env[] | select(.name == "RELEASE_CAPABILITIES") | .value' \
  "SPEECH=true,OFF=false,EMBED=on,UNREAD="
is '.spec.podFailurePolicy.rules[0].onExitCodes.containerName == .spec.template.spec.containers[0].name' true
is '.spec.template.spec.dnsPolicy' null
is '[.spec.template.spec.volumes[].name] | join(" ")' "tmp registry registry-chain"
echo "[capability-images-render] PASS: a capability that is on renders the hook"

# In an added region the program reads the writer region's registry: by the
# node's resolvers and with the region's pull login.
render --set consume=local --set capabilities=SPEECH=true --set fill=true --set pullSecret=kit-pull
is '.spec.template.spec.dnsPolicy' Default
is '.spec.template.spec.volumes[] | select(.name == "writer") | .secret.secretName + " " + .secret.items[0].key + " " + .secret.items[0].path' \
  "kit-pull .dockerconfigjson config.json"
is '.spec.template.spec.containers[0].volumeMounts[] | select(.name == "writer") | .mountPath' /var/run/release-sync/writer
echo "[capability-images-render] PASS: an added region reads from the writer region"

if helm template capability-images "$CHART_DIR" --set consume=local --set capabilities=A=true > "$OUT" 2>&1; then
  fail "a hook without an image tag is rendered"
fi
echo "[capability-images-render] PASS: an image tag is required"
