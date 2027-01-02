#!/usr/bin/env bash
# bp-machine-operations: render test of the SecretProviderClasses evidence-store
# and evidence-store-runner (templates/secretproviderclass.yaml, INF-160), and
# of the pull secret of the runner Jobs (templates/rbac-operations.yaml).
#
# Rules:
#   E1  Switched on with evidence.binding set to a binding of the release
#       namespace, the render holds exactly two SecretProviderClasses of the
#       release namespace, evidence-store with role machine-controller and
#       evidence-store-runner with role machine-runner, each with exactly the
#       spec of expected below: provider openbao, audience openbao, the two
#       keys access-key-id and secret-access-key of that binding as two files
#       of their own name, and no secretObjects.
#   E2  Switched on with evidence.binding empty, and at the defaults, no
#       SecretProviderClass is rendered.
#   E3  A binding of another namespace, or one that does not end in e<N>,
#       fails the render and names .Values.evidence.binding.
#   E4  Kit slot 64 names, as evidence.binding, the binding.path of the
#       Context machine-operations/evidence of namespace machine-ops in kit
#       slot 63, as evidence.bucket the bucket bp-object-bucket makes for
#       that Context (the BUCKET of its Job rendered at slot 63's values),
#       and as evidence.endpoint and evidence.region the endpoint and the
#       region that bp-object-bucket writes into the binding (ENDPOINT_JSON and
#       REGION_JSON of that Job).
#   E5  Rendered at kit slot 64's values, the service account mr-node of the
#       runner Jobs names the pull secret ghcr-pull, as the three controller
#       Deployments do: a runner Pod names none itself and receives the
#       service account's.
#
# --self-test changes a copy of the chart for rules E1 to E3 and of the two
# slots for E4 and of the chart for E5, eight copies, and fails unless each
# copy breaks its rule.
# Tools: bash, helm, yq. Exit 0 = pass, 1 = a rule failed.
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
chart="$(cd "$here/.." && pwd)"
mode=check
case "${1:-}" in
  --self-test) mode=self-test ;;
  "") ;;
  *) chart="$(cd "$1" && pwd)" ;;
esac
repo="$(cd "$chart/../../.." && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

NS=machine-ops
BINDING=mounted/data/machine-ops/shared/binding-evidence/e1
# expected <role>: the spec of a class that logs in as <role>.
expected() {
  cat <<EOF
provider: openbao
parameters:
  openbaoAddress: https://openbao.openbao.svc.cluster.local:8202
  roleName: $1
  audience: openbao
  objects: |
    - objectName: access-key-id
      secretPath: $BINDING
      secretKey: access-key-id
    - objectName: secret-access-key
      secretPath: $BINDING
      secretKey: secret-access-key
EOF
}
on=(--set enabled=true --set image=registry.example/catalyst-api:test --set runner.image=registry.example/machine-runner:test
    --set evidence.endpoint=https://objects.example --set evidence.region=example-1)

# spcs <render> <out>: the SecretProviderClass objects of a render, one per
# document, but the one of the bus password (render.sh R3).
spcs() { yq ea 'select(.kind == "SecretProviderClass" and (.metadata.name | test("-bus-e") | not))' "$1" > "$2"; }

# check <chart dir> <kit dir>: one line per broken rule; returns 1 when a rule is broken.
check() {
  local c="$1" kit="$2" w="$tmp/w-$RANDOM" bad=0 bad_path
  mkdir -p "$w"
  if ! helm template mo "$c" --namespace "$NS" "${on[@]}" --set evidence.binding="$BINDING" > "$w/on.yaml" 2> "$w/on.err"; then
    echo "E1: the render with the binding fails: $(tr '\n' ' ' < "$w/on.err")"; return 1
  fi
  spcs "$w/on.yaml" "$w/spc.yaml"
  local got class role
  got="$(yq ea '[.metadata.namespace + "/" + .metadata.name] | join(",")' "$w/spc.yaml")"
  if [ "$got" != "$NS/evidence-store,$NS/evidence-store-runner" ]; then
    echo "E1: the SecretProviderClass objects are '$got', want $NS/evidence-store,$NS/evidence-store-runner"; bad=1
  else
    for class in evidence-store:machine-controller evidence-store-runner:machine-runner; do
      role="${class#*:}" class="${class%%:*}"
      if ! diff -u <(expected "$role" | yq -o=json ".") <(yq ea -o=json "select(.metadata.name == \"$class\") | .spec" "$w/spc.yaml") > "$w/spec.diff"; then
        echo "E1: the spec of $class is not expected $role: $(tr '\n' ' ' < "$w/spec.diff")"; bad=1
      fi
    done
  fi
  for at in "--set evidence.binding=" ""; do
    # shellcheck disable=SC2086
    if ! helm template mo "$c" --namespace "$NS" ${at:+"${on[@]}"} $at > "$w/off.yaml" 2> "$w/off.err"; then
      echo "E2: the render ${at:-at the defaults} fails: $(tr '\n' ' ' < "$w/off.err")"; bad=1; continue
    fi
    spcs "$w/off.yaml" "$w/off-spc.yaml"
    if [ -s "$w/off-spc.yaml" ]; then echo "E2: a SecretProviderClass is rendered ${at:-at the defaults}"; bad=1; fi
  done
  for bad_path in mounted/data/other/shared/binding-evidence/e1 mounted/data/machine-ops/shared/binding-evidence; do
    if helm template mo "$c" --namespace "$NS" "${on[@]}" --set evidence.binding="$bad_path" > /dev/null 2> "$w/err"; then
      echo "E3: the binding $bad_path renders"; bad=1
    elif ! grep -q -F '.Values.evidence.binding' "$w/err"; then
      echo "E3: the failed render of $bad_path names another value: $(tr '\n' ' ' < "$w/err")"; bad=1
    fi
  done
  local s64="$kit/64-bp-machine-operations.yaml" s63="$kit/63-bp-object-bucket.yaml" ctx key want got
  # Flux's default of the listener stage applied: unset, the stage tls.
  yq 'select(.kind == "HelmRelease") | .spec.values' "$s63" | sed 's|\${OPENBAO_LISTENER_STAGE:=both-clients-plain}||g' > "$w/v63.yaml"
  yq 'select(.kind == "HelmRelease") | .spec.values.evidence' "$s64" > "$w/e64.yaml"
  ctx="$(yq '.buckets[] | select(.consumer.namespace == "machine-ops" and .name == "machine-operations" and .alias == "evidence") | .binding.path' "$w/v63.yaml")"
  helm template object-bucket "$repo/platform/object-bucket/chart" --namespace seaweedfs -f "$w/v63.yaml" > "$w/o63.yaml"
  # binding: the Context's path; bucket: the BUCKET of its Job; endpoint and region: what
  # bp-object-bucket writes into the binding, the JSON strings ENDPOINT_JSON and
  # REGION_JSON of that Job. Slot 63 creates a bucket for other consumers too, so the
  # Job is the one whose CONTEXT is this chart's evidence bucket.
  local job='select(.kind == "Job" and .metadata.labels."app.kubernetes.io/component" == "create" and (.spec.template.spec.containers[0].env | any_c(.name == "CONTEXT" and .value == "machine-ops/machine-operations/evidence"))) | .spec.template.spec.containers[0].env[]'
  for key in binding bucket endpoint region; do
    case "$key" in
      binding) want="$ctx" ;;
      bucket) want="$(yq ea "$job"' | select(.name == "BUCKET") | .value' "$w/o63.yaml")" ;;
      endpoint) want="$(yq ea "$job"' | select(.name == "ENDPOINT_JSON") | .value' "$w/o63.yaml" | yq -p=json '.')" ;;
      region) want="$(yq ea "$job"' | select(.name == "REGION_JSON") | .value' "$w/o63.yaml" | yq -p=json '.')" ;;
    esac
    got="$(yq ".$key" "$w/e64.yaml")"
    if [ -z "$want" ] || [ "$want" = null ] || [ "$got" != "$want" ]; then
      echo "E4: slot 64 names the $key '$got', slot 63 and bp-object-bucket give '$want'"; bad=1
    fi
  done
  yq 'select(.kind == "HelmRelease") | .spec.values' "$s64" | sed 's|\${OPENBAO_LISTENER_STAGE:=both-clients-plain}||g' > "$w/v64.yaml"
  if ! helm template machine-operations "$c" --namespace "$NS" -f "$w/v64.yaml" > "$w/r64.yaml" 2> "$w/r64.err"; then
    echo "E5: the render at slot 64's values fails: $(tr '\n' ' ' < "$w/r64.err")"; return 1
  fi
  got="$(yq ea '[select(.kind == "ServiceAccount" and .metadata.name == "mr-node") | .imagePullSecrets[].name] | join(",")' "$w/r64.yaml")"
  want="$(yq ea '[select(.kind == "Deployment") | .spec.template.spec.imagePullSecrets[].name] | join(",")' "$w/r64.yaml")"
  if [ "$got" != ghcr-pull ] || [ "$want" != ghcr-pull,ghcr-pull,ghcr-pull ]; then
    echo "E5: the service account mr-node names the pull secrets '$got' and the Deployments '$want', want ghcr-pull and ghcr-pull,ghcr-pull,ghcr-pull"; bad=1
  fi
  return "$bad"
}

kitdir="$repo/clusters/_template/bootstrap-kit"
if [ "$mode" = check ]; then
  check "$chart" "$kitdir" || { echo "FAIL: evidence-store render"; exit 1; }
  echo "evidence-store render: E1 to E5 hold"
  exit 0
fi

# mutant <name> <rule> <file of the copy> <sed expression>: the copy must break <rule>.
mutant() {
  local name="$1" rule="$2" file="$3" expr="$4" d="$tmp/m-$1"
  mkdir -p "$d"
  cp -R "$chart" "$d/chart"
  cp -R "$kitdir" "$d/kit"
  sed -i "$expr" "$d/$file"
  local orig="$kitdir/${file#kit/}"
  [ "${file%%/*}" = chart ] && orig="$chart/${file#chart/}"
  if cmp -s "$d/$file" "$orig"; then
    echo "FAIL: self-test $name: the change did not apply to $file" >&2; exit 1
  fi
  if check "$d/chart" "$d/kit" > "$d/out.txt" 2>&1; then
    echo "FAIL: self-test $name: a copy that breaks $rule passes" >&2; exit 1
  fi
  grep -q "^$rule: " "$d/out.txt" || { echo "FAIL: self-test $name: no line for $rule:" >&2; cat "$d/out.txt" >&2; exit 1; }
  echo "ok   $rule: fails when $name"
}
T=chart/templates/secretproviderclass.yaml
mutant "the runner class takes the controller role" E1 "$T" 's|"evidence-store-runner" "machine-runner"|"evidence-store-runner" "machine-controller"|'
mutant "one key is not mounted"      E1 "$T" 's|list "access-key-id" "secret-access-key"|list "access-key-id"|'
mutant "the class renders unset"     E2 "$T" 's|{{- if and .Values.enabled .Values.evidence.binding }}|{{- if .Values.enabled }}|'
# shellcheck disable=SC2016 # the dollar sign is the template's, not the shell's
mutant "any namespace is accepted"   E3 "$T" '/regexMatch/s|\.Release\.Namespace) \$path|"[a-z0-9-]+") $path|'
mutant "slot 64 names another epoch" E4 kit/64-bp-machine-operations.yaml 's|binding-evidence/e1$|binding-evidence/e2|'
mutant "the Context has another name" E4 kit/63-bp-object-bucket.yaml 's|      - name: machine-operations$|      - name: machine-evidence|'
mutant "slot 64 names another endpoint" E4 kit/64-bp-machine-operations.yaml 's|endpoint: http://seaweedfs-s3|endpoint: https://seaweedfs-s3|'
mutant "the runner Jobs name no pull secret" E5 chart/templates/rbac-operations.yaml '/^{{- with .Values.imagePullSecrets }}$/,/^{{- end }}$/d'
echo "self-test passed: 8 cases"
