#!/usr/bin/env bash
# bp-valkey-instance: two instances in one namespace share no object, no
# address, no password and no client.
# Usage: bash chart/tests/two-instances.sh [chart dir]
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL $1" >&2; exit 1; }

[ -d "$CHART_DIR/charts" ] || helm dependency build "$CHART_DIR" >/dev/null

check() {
  python3 - "$1" "$2" <<'PY'
import sys, yaml
one, two = ([d for d in yaml.safe_load_all(open(p)) if d] for p in sys.argv[1:3])
bad = []
names = lambda docs: {(d["kind"], d["metadata"]["name"]) for d in docs}
if len(names(one)) < 8:
    sys.exit("fewer than eight objects rendered: the check would prove nothing")
for kind, name in sorted(names(one) & names(two)):
    bad.append(f"both render {kind}/{name}")

def path(docs):
    c = next(d for d in docs if d["kind"] == "SecretProviderClass")
    return yaml.safe_load(c["spec"]["parameters"]["objects"])[0]["secretPath"]
if path(one) == path(two):
    bad.append(f"both read the password at {path(one)}")

subset = lambda want, have: all(have.get(k) == v for k, v in want.items())
def pods(docs):
    return [d["metadata"]["labels"] if d["kind"] == "Pod" else d["spec"]["template"]["metadata"]["labels"]
            for d in docs if d["kind"] in ("Pod", "StatefulSet", "Job")]
for a, b in ((one, two), (two, one)):
    for d in a:
        if d["kind"] == "Service":
            select = d["spec"]["selector"]
        elif d["kind"] == "StatefulSet":
            select = d["spec"]["selector"]["matchLabels"]
        elif d["kind"] == "NetworkPolicy":
            select = d["spec"]["podSelector"]["matchLabels"]
            for rule in d["spec"].get("ingress", []):
                for peer in rule["from"]:
                    if any(subset(peer["podSelector"]["matchLabels"], p) for p in pods(b)):
                        bad.append(f'{d["metadata"]["name"]} admits a client of the other instance')
        else:
            continue
        if any(subset(select, p) for p in pods(b)):
            bad.append(f'{d["kind"]}/{d["metadata"]["name"]} selects a pod of the other instance')
if bad:
    sys.exit("\n".join(bad))
PY
}

both() { # both <chart dir> <profile>
  helm template one "$1" --namespace org --set profile="$2" > "$TMP/one.yaml"
  helm template two "$1" --namespace org --set profile="$2" > "$TMP/two.yaml"
}

for profile in cache durable; do
  both "$CHART_DIR" $profile
  check "$TMP/one.yaml" "$TMP/two.yaml" || fail "profile $profile"
  echo "PASS two instances of profile $profile share nothing"
done

# broken <what> <sed expression> <file>: the check must refuse the change.
broken() {
  rm -rf "$TMP/chart"
  cp -r "$CHART_DIR" "$TMP/chart"
  sed -i "$2" "$TMP/chart/templates/$3"
  cmp -s "$CHART_DIR/templates/$3" "$TMP/chart/templates/$3" && fail "the case '$1' changed nothing"
  both "$TMP/chart" cache
  if check "$TMP/one.yaml" "$TMP/two.yaml" 2> "$TMP/why"; then fail "not found: $1"; fi
  if grep -q Traceback "$TMP/why"; then fail "the check crashed on: $1: $(tail -1 "$TMP/why")"; fi
  echo "PASS refused: $1 ($(head -1 "$TMP/why"))"
}
broken "a fixed object name" 's/printf "%s-valkey" .Release.Name/print "valkey"/' _helpers.tpl
broken "a selector without the release" '/^app.kubernetes.io\/instance:/d' _helpers.tpl
broken "one client label for all" 's/printf "%s-client" (include "valkey-instance.name" .)/print "valkey-client"/' _helpers.tpl

# A name that would have to be cut is refused, because two cut names can be equal.
long=$(printf 'a%.0s' $(seq 46))
if helm template "$long" "$CHART_DIR" --namespace org > /dev/null 2> "$TMP/why"; then
  fail "a release name of 46 characters was accepted"
fi
grep -q 'has more than 45 characters' "$TMP/why" || fail "a long release name failed for another reason: $(cat "$TMP/why")"
helm template "${long%a}" "$CHART_DIR" --namespace org > /dev/null || fail "a release name of 45 characters was refused"
echo "PASS a release name of 46 characters fails the render, 45 are accepted"
