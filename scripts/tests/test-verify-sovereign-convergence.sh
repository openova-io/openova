#!/usr/bin/env bash
# test-verify-sovereign-convergence.sh: step 5 of the post-convergence battery
# reads the wiring where it is in force, in each of the two regions (SOV-628).
# A stand-in kubectl answers from files; no cluster is involved.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
export STUB="$WORK/answers"
mkdir -p "$WORK/bin" "$STUB"
RED=0

# The stand-in knows the two kubeconfigs by their file names. A place without
# an answer fails, as kubectl does for an object that is not there.
cat > "$WORK/bin/kubectl" <<'STAND_IN'
#!/usr/bin/env bash
KEY=SOVEREIGN_ENABLE_CNPG_PAIR
case "$*" in
  *"get pods -o name"*) echo pod/catalyst-api-0; exit 0 ;;
  *" -- ls "*) printf '%s\n' dep.yaml dep-b.yaml; exit 0 ;;
  *" -- cat "*) exit 0 ;;
esac
region=A
case "$2" in */dep-b.yaml) region=B ;; esac
case "$*" in
  *"get kustomization bootstrap-kit"*"{.spec.postBuild.substitute.$KEY}"*) cat "$STUB/$region-inline" 2>/dev/null || true ;;
  *"get configmap sovereign-wiring"*"{.data.$KEY}"*) cat "$STUB/$region-configmap" ;;
  *) exit 1 ;;
esac
STAND_IN
chmod +x "$WORK/bin/kubectl"

# expect <name> <region-A pass|fail> <region-B pass|fail> [<place>=<value>...]
expect() {
  local name="$1" a="$2" b="$3" answer out region want mark
  shift 3
  rm -f "$STUB"/*
  for answer in "$@"; do printf '%s' "${answer#*=}" > "$STUB/${answer%%=*}"; done
  # The exit code counts every step; only step 5 has answers here.
  out="$(PATH="$WORK/bin:$PATH" MOTHERSHIP_KUBECONFIG="$WORK/none" \
    bash "$ROOT/scripts/verify-sovereign-convergence.sh" dep 2>/dev/null || true)"
  for region in "A $a" "B $b"; do
    want="${region#* }"
    mark='❌'
    [ "$want" = pass ] && mark='✅'
    if grep -q "$mark region-${region% *} SOVEREIGN_ENABLE_CNPG_PAIR=" <<<"$out"; then
      echo "ok   $name: region-${region% *} $want"
    else
      echo "FAIL $name: region-${region% *} is not reported as $want"
      RED=$((RED + 1))
    fi
  done
}

expect "the ConfigMap of both regions" pass pass A-configmap=true B-configmap=true
expect "inline, an older release" pass pass A-inline=true B-inline=true
expect "an inline value wins" fail pass A-inline=false A-configmap=true B-configmap=true
expect "region-B has no wiring" pass fail A-configmap=true
expect "the switch is off" fail fail A-configmap=false B-configmap=false

[ "$RED" -eq 0 ] || { echo "$RED case(s) red"; exit 1; }
echo "all cases green"
