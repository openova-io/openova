#!/usr/bin/env bash
# bp-valkey-instance: the password is in no Secret object, no environment
# variable and no argument (ADR-0018 S11, S12). Read from the rendered objects.
# Usage: bash chart/tests/no-secret-object.sh [chart dir]
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL $1" >&2; exit 1; }

[ -d "$CHART_DIR/charts" ] || helm dependency build "$CHART_DIR" >/dev/null

check() {
  python3 - "$1" <<'PY'
import sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if d]
bad = []
classes = [d for d in docs if d["kind"] == "SecretProviderClass"]
servers = [d for d in docs if d["kind"] == "StatefulSet"]
if len(classes) != 1 or len(servers) != 1:
    sys.exit("expected one SecretProviderClass and one StatefulSet")
for d in docs:
    where = f'{d["kind"]}/{d["metadata"]["name"]}'
    if d["kind"] in ("Secret", "ExternalSecret"):
        bad.append(f"{where} makes a Secret object")
    if d["kind"] == "SecretProviderClass" and d["spec"].get("secretObjects"):
        bad.append(f"{where} makes a Secret object through secretObjects")
    if d["kind"] == "StatefulSet":
        pod = d["spec"]["template"]["spec"]
    elif d["kind"] == "Pod":
        pod = d["spec"]
    else:
        continue
    mounted = [v["csi"]["volumeAttributes"]["secretProviderClass"] for v in pod["volumes"] if "csi" in v]
    if mounted != [classes[0]["metadata"]["name"]]:
        bad.append(f"{where} does not mount the password's SecretProviderClass")
    if any("secret" in v for v in pod["volumes"]):
        bad.append(f"{where} mounts a Secret object")
    for v in pod["volumes"]:
        if v["name"] == "run" and v.get("emptyDir", {}).get("medium") != "Memory":
            bad.append(f"{where} writes the password to a disk")
    for c in pod["containers"] + pod.get("initContainers", []):
        if c.get("envFrom") or any("secretKeyRef" in (e.get("valueFrom") or {}) for e in c.get("env", [])):
            bad.append(f"{where} {c['name']} takes a Secret object into its environment")
        words = " ".join(c.get("command", []) + c.get("args", [])).split()
        if "--requirepass" in words or "-a" in words or "--pass" in words or "REDISCLI_AUTH" in " ".join(words):
            bad.append(f"{where} {c['name']} hands the password over in an argument or a variable")
if bad:
    sys.exit("\n".join(bad))
PY
}

for profile in cache durable; do
  helm template vk "$CHART_DIR" --namespace org --set profile=$profile > "$TMP/$profile.yaml"
  check "$TMP/$profile.yaml" || fail "profile $profile"
  echo "PASS profile $profile renders no Secret object and mounts the password"
done

# broken <what> <sed expression> <template>: the check must refuse the change.
broken() {
  rm -rf "$TMP/chart"
  cp -r "$CHART_DIR" "$TMP/chart"
  sed -i "$2" "$TMP/chart/templates/$3"
  cmp -s "$CHART_DIR/templates/$3" "$TMP/chart/templates/$3" && fail "the case '$1' changed nothing"
  helm template vk "$TMP/chart" --namespace org > "$TMP/broken.yaml"
  if check "$TMP/broken.yaml" 2> "$TMP/why"; then fail "not found: $1"; fi
  if grep -q Traceback "$TMP/why"; then fail "the check crashed on: $1: $(tail -1 "$TMP/why")"; fi
  echo "PASS refused: $1 ($(head -1 "$TMP/why"))"
}
broken "the delivery through a synced Secret object" 's/^  provider: openbao$/  provider: openbao\n  secretObjects: [{secretName: x, type: Opaque}]/' password.yaml
broken "the password in an argument" 's|"/run/valkey/valkey.conf"\]|"/run/valkey/valkey.conf", "--requirepass", "x"]|' statefulset.yaml
broken "the configuration with the password on a disk" 's/medium: Memory/medium: ""/' statefulset.yaml
