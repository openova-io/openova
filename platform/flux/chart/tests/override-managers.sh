#!/usr/bin/env bash
# bp-flux: the old writers whose fields Flux takes over (CTL-842).
#
# The API server keeps a field of an object while one field manager still owns
# it. Where a writer was replaced by Flux, its old entry stays on the objects of
# an older installation, so a field that leaves the file in Git stays on the
# object. kustomize-controller has a setting for this: --override-manager=NAME.
# At each reconcile it merges the entries of that manager into its own, and the
# apply after it removes what the file does not hold.
#
# The controller compares by prefix (strings.HasPrefix in fluxcd/pkg/ssa,
# patch.go) and acts on every object a Kustomization applies. A name that begins
# the name of a living writer would take that writer's fields away at every
# reconcile, so only the exact name of a writer that no longer runs is listed.
#
# Render cases (helm and yq, no cluster):
#   1. The rendered kustomize-controller names exactly the managers of WANT
#      below, and no other controller names one.
#   2. The slot file clusters/_template/bootstrap-kit/03-flux.yaml gives the
#      same argument list. Its release keeps the values of the release before it
#      (upgrade.preserveValues), and Helm puts the old chart's defaults with
#      them, so a new default of this chart alone never reaches an installation
#      that exists; a value of the HelmRelease does.
#   3. No name of the list is a prefix of a living writer's name. The case
#      first shows that it refuses the short name catalyst-api.
#
# With --engine as the second argument it runs the controller itself, at the
# version the chart pins, against a throwaway API server (WITH_API: the command
# that runs a program beside that API server with KUBECONFIG set;
# KUSTOMIZE_CONTROLLER: the controller's path there). The workflow
# .github/workflows/intent-lock-apiserver.yaml does so with a k3s container.
#   4. Without the setting a field of the old writer that left the file stays.
#   5. With the chart's own arguments the same object loses that field and the
#      old writer's entry at the next reconcile, and a field that leaves the
#      file later goes too.
#   6. What two writers that are not named own stays through all of it: an
#      annotation and a parameter of catalyst-api, also when the parameter left
#      the file, and the finalizer of application-controller.
#
# Usage: bash tests/override-managers.sh [CHART_DIR] [--engine]
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
MODE="${2:-}"
ROOT="$(cd "$CHART_DIR/../../.." && pwd)"
SLOT="$ROOT/clusters/_template/bootstrap-kit/03-flux.yaml"
OLD=catalyst-api/spine-application-producer
WANT="$OLD"
# Writers that run today and write objects Flux applies too.
LIVING="catalyst-api catalyst-api/network-registry catalyst-api/cloud-installation
catalyst-api/infrastructure-facts catalyst-api/peer-listener-authorities application-controller organization-controller
environment-controller helm-controller source-controller kustomize-controller
kube-controller-manager catalyst-self-sovereign-cutover sovereign-ops sovereign-release"
TMP="$(mktemp -d)"
fail() { echo "FAIL: $*" >&2; exit 1; }
say() { echo "[override-managers] $*"; }
trap 'rm -rf "$TMP"' EXIT

if ! ls "$CHART_DIR"/charts/*.tgz > /dev/null 2>&1; then "$ROOT/scripts/helm-dep.sh" build "$CHART_DIR" > /dev/null; fi
helm template flux "$CHART_DIR" --namespace flux-system > "$TMP/render.yaml"

# args FILE CONTROLLER: the arguments of a controller, one per line.
args() { yq -r "select(.kind == \"Deployment\" and .metadata.name == \"$2\") | .spec.template.spec.containers[0].args[]" "$1"; }
# named: the managers that the arguments on standard input name.
named() { sed -n 's/^--override-manager=//p'; }

say "case 1: kustomize-controller names exactly the old writers"
args "$TMP/render.yaml" kustomize-controller > "$TMP/args"
[ -s "$TMP/args" ] || fail "the rendered chart has no kustomize-controller with arguments"
got="$(named < "$TMP/args")"
[ "$got" = "$WANT" ] || fail "kustomize-controller overrides '$got', want '$WANT'"
got="$(grep -c -- '--override-manager' "$TMP/render.yaml")"
[ "$got" = "$(wc -l <<<"$WANT")" ] || fail "$got lines of the rendered chart hold --override-manager; only kustomize-controller has the setting"
echo "  PASS"

say "case 2: the slot file gives the same arguments, so an installation that exists gets them"
yq 'select(.kind == "HelmRelease" and .metadata.name == "bp-flux") | .spec.values' "$SLOT" > "$TMP/slot-values.yaml"
KEY=.flux2.kustomizeController.container.additionalArgs
got="$(yq -o json "$KEY" "$TMP/slot-values.yaml")"
want="$(yq -o json "$KEY" "$CHART_DIR/values.yaml")"
[ "$got" = "$want" ] || fail "$KEY of $SLOT is $got, the chart's is $want"
helm template flux "$CHART_DIR" --namespace flux-system --values "$TMP/slot-values.yaml" > "$TMP/slot-render.yaml"
cmp "$TMP/render.yaml" "$TMP/slot-render.yaml" || fail "the values of the slot file change the chart's render"
echo "  PASS"

say "case 3: no name of the list reaches a living writer"
# reaches NAME: the living writers whose name begins with NAME.
reaches() { local w; for w in $LIVING; do case "$w" in "$1"*) echo "$w" ;; esac; done; }
[ "$(reaches catalyst-api | wc -l)" -gt 1 ] || fail "the case does not refuse the short name catalyst-api"
while read -r name; do
  [ -n "$name" ] || fail "an empty name takes the fields of every writer"
  got="$(reaches "$name")"
  [ -z "$got" ] || fail "'$name' also takes the fields of the living writers: $got"
done <<<"$(named < "$TMP/args")"
echo "  PASS"

[ "$MODE" = "--engine" ] || { say "render cases passed; the cases with the controller itself run with --engine"; exit 0; }

read -r -a BESIDE <<<"${WITH_API:?WITH_API is not set: the command that runs a program beside the API server}"
: "${KUSTOMIZE_CONTROLLER:?KUSTOMIZE_CONTROLLER is not set: the path of the controller beside the API server}"
b() { "${BESIDE[@]}" "$@"; }
k() { b kubectl "$@" < /dev/null; }
kin() { b kubectl "$@"; }
PORT=$((20000 + RANDOM % 10000))
APP=applications.apps.openova.io
KS=kustomizations.kustomize.toolkit.fluxcd.io
GIT=gitrepositories.source.toolkit.fluxcd.io
FILES="$(b mktemp -d)"
# stop NAME: ends the program that start gave this name.
stop() { b sh -c 'test ! -f "$0" || { kill "$(cat "$0")" 2> /dev/null; rm -f "$0"; }' "$FILES/$1.pid" < /dev/null || true; }
# start NAME COMMAND...: runs a program beside the API server.
start() {
  local name="$1"; shift
  b sh -c 'echo "$$" > "$0"; exec "$@"' "$FILES/$name.pid" "$@" < /dev/null > "$TMP/$name.log" 2>&1 &
}
finish() {
  local rc=$?
  trap - EXIT
  [ "$rc" = 0 ] || { echo "--- the controller's last lines" >&2; tail -n 25 "$TMP/controller.log" >&2 || true; }
  stop controller; stop files
  b rm -rf "$FILES" < /dev/null || true
  rm -rf "$TMP"
  exit "$rc"
}
trap finish EXIT

# manifest PARAMETERS: the file of the Application in Git.
manifest() { printf '{"apiVersion":"apps.openova.io/v1","kind":"Application","metadata":{"name":"handed-over","namespace":"default"},"spec":{"bootstrap":true,"blueprintRef":{"name":"bp-handed-over","version":"1.0.0"},"parameters":{%s}}}\n' "$1"; }
# publish REVISION PARAMETERS: a new revision of the source, as
# source-controller would report it.
publish() {
  mkdir -p "$TMP/$1"
  manifest "$2" > "$TMP/$1/application.json"
  mv "$TMP/$1/application.json" "$TMP/$1/application.yaml"
  tar -czf "$TMP/$1.tar.gz" -C "$TMP/$1" application.yaml
  b sh -c 'cat > "$0"' "$FILES/$1.tar.gz" < "$TMP/$1.tar.gz"
  local digest
  digest="$(sha256sum "$TMP/$1.tar.gz" | cut -d' ' -f1)"
  k -n flux-system patch "$GIT" source --subresource=status --type=merge -p \
    "{\"status\":{\"artifact\":{\"digest\":\"sha256:$digest\",\"lastUpdateTime\":\"2026-01-01T00:00:00Z\",\"path\":\"$1.tar.gz\",\"revision\":\"$1@sha256:$digest\",\"url\":\"http://127.0.0.1:$PORT/static/$1.tar.gz\"}}}" > /dev/null
}
# reconciled REVISION TOKEN: asks for a reconcile and waits until it is done.
reconciled() {
  k -n flux-system annotate "$KS" source --overwrite "reconcile.fluxcd.io/requestedAt=$2" > /dev/null
  local got i
  for ((i = 0; i < 90; i++)); do
    got="$(k -n flux-system get "$KS" source -o 'jsonpath={.status.lastHandledReconcileAt} {.status.lastAppliedRevision} {.status.conditions[?(@.type=="Ready")].status}')"
    case "$got" in "$2 $1@"*" True") return 0 ;; esac
    sleep 1
  done
  k -n flux-system get "$KS" source -o yaml >&2 || true
  fail "the Kustomization is '$got' after 90 seconds, want the request $2 and the revision $1"
}
# controller ARGUMENT...: starts kustomize-controller. It runs beside the API
# server and not in a Pod, so it has no ports, no receiver for its events and no
# leader election, which needs the namespace of a Pod.
controller() { start controller env RUNTIME_NAMESPACE=flux-system "$KUSTOMIZE_CONTROLLER" "$@" --events-addr= --enable-leader-election=false --metrics-addr=0 --health-addr=0; }
read_app() { k get "$APP" handed-over -n default --show-managed-fields -o json; }
parameter() { read_app | yq -p json -r ".spec.parameters.$1 // \"\""; }
managers() { read_app | yq -p json -r '.metadata.managedFields[].manager' | sort -u | paste -sd' '; }
# others_stay: what the writers that are not named own is still there.
others_stay() {
  local got
  got="$(read_app | yq -p json -r '[.metadata.annotations."example.org/asked", .metadata.finalizers[0], .spec.parameters.edited] | join(" ")')"
  [ "$got" = "yes example.org/held 2" ] || fail "a writer that is not named lost its fields: '$got', want 'yes example.org/held 2'"
}

say "the API server gets the definitions and the object of an older installation"
yq 'select(.kind == "CustomResourceDefinition" and (.spec.group == "kustomize.toolkit.fluxcd.io" or .spec.group == "source.toolkit.fluxcd.io"))' "$TMP/render.yaml" > "$TMP/crds.yaml"
kin apply --server-side -f - < "$TMP/crds.yaml"
kin apply --server-side -f - < "$ROOT/products/catalyst/chart/crds/application.yaml"
k wait --for=condition=Established --timeout=60s "crd/$APP"
kin wait --for=condition=Established --timeout=60s -f - < "$TMP/crds.yaml"
k get namespace flux-system > /dev/null 2>&1 || k create namespace flux-system
ALL='"stays":"1","dropped":"1","later":"1"'
manifest "$ALL,\"edited\":\"1\"" | kin apply --server-side --field-manager="$OLD" -f -
k patch "$APP" handed-over -n default --field-manager=catalyst-api --type=merge -p '{"spec":{"parameters":{"edited":"2"}}}'
k annotate "$APP" handed-over -n default --field-manager=catalyst-api example.org/asked=yes
k patch "$APP" handed-over -n default --field-manager=application-controller --type=merge -p '{"metadata":{"finalizers":["example.org/held"]}}'
kin apply -f - <<'EOF'
apiVersion: source.toolkit.fluxcd.io/v1
kind: GitRepository
metadata: {name: source, namespace: flux-system}
spec: {interval: 1h, url: "https://example.org/source.git"}
---
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata: {name: source, namespace: flux-system}
spec: {interval: 1h, prune: false, path: ./, sourceRef: {kind: GitRepository, name: source}}
EOF
start files kubectl proxy --address=127.0.0.1 --port="$PORT" --www="$FILES"

say "case 4: without the setting the field stays"
grep -v -e '--override-manager' -e '--events-addr' "$TMP/args" > "$TMP/args-without"
grep -v -e '--events-addr' "$TMP/args" > "$TMP/args-with"
mapfile -t WITHOUT < "$TMP/args-without"
mapfile -t WITH < "$TMP/args-with"
controller "${WITHOUT[@]}"
publish one "$ALL,\"edited\":\"2\""
reconciled one first
publish two '"stays":"1","later":"1"'
reconciled two second
[ "$(parameter dropped)" = 1 ] || fail "the field left the object without the setting: the case proves nothing"
[[ " $(managers) " == *" $OLD "* ]] || fail "the old writer has no entry without the setting: '$(managers)'"
others_stay
stop controller; wait "$!" 2> /dev/null || true
echo "  PASS: the file does not hold the field, the object does; writers: $(managers)"

say "case 5: with the chart's arguments the field goes"
controller "${WITH[@]}"
reconciled two third
[ -z "$(parameter dropped)" ] || fail "the field of the old writer is still there: '$(parameter dropped)'"
[ "$(parameter stays) $(parameter later)" = "1 1" ] || fail "a field that the file holds is gone"
[[ " $(managers) " != *" $OLD "* ]] || fail "the old writer still has an entry: '$(managers)'"
publish three '"stays":"1"'
reconciled three fourth
[ -z "$(parameter later)" ] || fail "a field that left the file later is still there"
[ "$(parameter stays)" = 1 ] || fail "a field that the file holds is gone"
echo "  PASS: writers: $(managers)"

say "case 6: what the other writers own stays"
others_stay
for name in application-controller catalyst-api kustomize-controller; do
  [[ " $(managers) " == *" $name "* ]] || fail "$name has no entry any more: '$(managers)'"
done
echo "  PASS"

stop controller
k patch "$APP" handed-over -n default --type=merge -p '{"metadata":{"finalizers":null}}' > /dev/null
k -n flux-system patch "$KS" source --type=merge -p '{"metadata":{"finalizers":null}}' > /dev/null
k delete crd "$APP"
kin delete -f - < "$TMP/crds.yaml"
say "all cases passed"
