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

nothing "the origin serves the images" --set consume=origin --set capabilities.SPEECH=true
nothing "no capability at all" --set consume=local
nothing "every capability off" --set consume=local \
  --set capabilities.A=false --set-string capabilities.B=false \
  --set-string capabilities.C=False --set-string capabilities.D=

render --set consume=local --set runningVersion=1.2.3 \
  --set capabilities.SPEECH=true --set-string capabilities.EMBED=true --set capabilities.OFF=false
python3 - "$OUT" <<'PY' || fail "the hook of a capability that is on"
import sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if d]
assert [d["kind"] for d in docs] == ["Job"], docs
job = docs[0]
notes = job["metadata"]["annotations"]
assert notes["helm.sh/hook"] == "post-install,post-upgrade", notes
assert "hook-failed" not in notes["helm.sh/hook-delete-policy"], "a failed Job must stay readable"
assert notes["catalyst.openova.io/capabilities"] == "EMBED,SPEECH", notes
assert notes["catalyst.openova.io/release"] == "1.2.3", notes
assert job["metadata"]["labels"]["app.kubernetes.io/managed-by"] == "flux"
pod = job["spec"]["template"]["spec"]
box = pod["containers"][0]
assert box["args"] == ["capability-images"], box["args"]
assert box["image"].endswith("/sovereign-ops:abcdef0"), box["image"]
assert pod["serviceAccountName"] == "release-sync"
names = [e["configMapRef"]["name"] for e in box["envFrom"]]
assert names == ["sovereign-variables", "sovereign-release"], names
rule = job["spec"]["podFailurePolicy"]["rules"][0]["onExitCodes"]
assert rule["containerName"] == box["name"], rule
PY
echo "[capability-images-render] PASS: a capability that is on renders the hook"

if helm template capability-images "$CHART_DIR" --set consume=local --set capabilities.A=true > "$OUT" 2>&1; then
  fail "a hook without an image tag is rendered"
fi
echo "[capability-images-render] PASS: an image tag is required"
