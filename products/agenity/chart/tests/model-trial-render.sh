#!/usr/bin/env bash
# model-trial-render.sh: the model trial of bp-agenity (AIP-620) is off by
# default. Turned on, its Pod carries the label by which the fence of the
# Organization controller selects it, only the relay mounts the key, no container
# holds a Kubernetes credential, and the chart itself opens nothing for the Pod.
# Needs helm, yq and bash; no cluster.
set -euo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
helm="${HELM_BIN:-helm}"

fail() { echo "FAIL: $*" >&2; exit 1; }

render() {
  "$helm" template agenity "$chart_dir" --namespace acme \
    --set sovereignFqdn=acme.example.com \
    --set "httpRoute.hostnames[0]=agenity.acme.example.com" \
    --set "oidcGate.allowedGroups[0]=acme" \
    --set image.tag=1.2.3 --set oidcGate.image.tag=v4.5.6 \
    --api-versions external-secrets.io/v1 "$@"
}
on=(--set modelTrial.enabled=true --set "modelTrial.models[0].name=model-a"
  --set "modelTrial.models[0].version=v7" --set "modelTrial.models[1].name=model-b")

# want <what> <yq expression> <expected, compact JSON or text>
want() {
  local got
  got="$(yq ea -o=json -I=0 "$2" <<<"$trial")"
  [ "$got" = "$3" ] || fail "$1: got $got, want $3"
}

echo "the trial is off by default"
off="$(render --api-versions cilium.io/v2)"
if grep -q "model-trial" <<<"$off"; then
  fail "the default render holds a part of the trial"
fi
echo "  PASS"

echo "the trial does not render where nothing would close it, nor without a model"
if render "${on[@]}" >/dev/null 2>&1; then
  fail "it renders on a cluster without cilium.io/v2"
fi
if render --api-versions cilium.io/v2 --set modelTrial.enabled=true >/dev/null 2>&1; then
  fail "it renders without a model"
fi
echo "  PASS"

all="$(render --api-versions cilium.io/v2 "${on[@]}")"
trial="$(yq ea 'select(.metadata.labels."app.kubernetes.io/name" == "agenity-model-trial")' <<<"$all")"

echo "the trial is a Job with its account and its key"
want "kinds" '[.kind] | sort' '["Job","SecretProviderClass","ServiceAccount"]'
want "models and addresses" 'select(.kind == "Job") | .spec.template.spec.containers[0].args | map(select(test("^-(model|closed)=")))' \
  '["-model=model-a=v7","-model=model-b","-closed=kubernetes.default.svc.cluster.local:443","-closed=openbao.openbao.svc.cluster.local:8202","-closed=1.1.1.1:443"]'
want "tries" 'select(.kind == "Job") | .spec.backoffLimit' '0'
echo "  PASS"

echo "only the relay mounts the key, and the Pod holds no Kubernetes credential"
P='select(.kind == "Job") | .spec.template.spec'
want "path of the key" 'select(.kind == "SecretProviderClass") | .spec.parameters.objects | from_yaml' \
  '[{"objectName":"key","secretPath":"mounted/data/acme/shared/model-key-agenity-trial/e1","secretKey":"key"}]'
want "a copy as a Secret" 'select(.kind == "SecretProviderClass") | .spec | has("secretObjects")' 'false'
want "containers with the key" "[$P | (.initContainers[], .containers[]) | select(.volumeMounts[].name == \"model-key\") | .name]" '["relay"]'
want "volumes" "$P | .volumes | map(keys | map(select(. != \"name\")) | .[0])" '["csi","emptyDir","emptyDir"]'
want "environment" "[$P | (.initContainers[], .containers[]) | select(has(\"env\") or has(\"envFrom\")) | .name]" '[]'
want "token of the Pod" "$P | .automountServiceAccountToken" 'false'
echo "  PASS"

echo "every container is restricted and has requests equal to its limits"
want "user of the Pod" "$P | .securityContext | [.runAsNonRoot, .runAsUser, .runAsGroup]" '[true,1000,1000]'
C="$P | (.initContainers[], .containers[])"
want "root filesystem" "[$C | .securityContext.readOnlyRootFilesystem]" '[true,true]'
want "capabilities" "[$C | .securityContext.capabilities.drop[0]]" '["ALL","ALL"]'
want "requests and limits" "[$C | (.resources.requests.cpu == .resources.limits.cpu and .resources.requests.memory == .resources.limits.memory)]" '[true,true]'
echo "  PASS"

echo "the fence of the Organization controller selects the Pod"
fence="$chart_dir/../../../core/controllers/organization/internal/gitops/model_trial_fence.go"
label="$(grep -A2 'endpointSelector:' "$fence" | sed -n 's|^ *app.kubernetes.io/name: ||p')"
[ -n "$label" ] || fail "no label in the endpointSelector of $fence"
want "labels of the Pod" 'select(.kind == "Job") | .spec.template.metadata.labels' \
  "{\"app.kubernetes.io/instance\":\"agenity\",\"app.kubernetes.io/name\":\"$label\"}"
echo "  PASS"

echo "no Service or policy of the workspace selects the Pod"
others="$(yq ea -o=json -I=0 '[select(.kind == "Service" or .kind == "CiliumNetworkPolicy") | select(.metadata.labels."app.kubernetes.io/name" != "agenity-model-trial") | (.spec.selector // .spec.endpointSelector.matchLabels)."app.kubernetes.io/name"]' <<<"$all")"
[ "$others" != "[]" ] || fail "the render holds no Service or policy of the workspace"
if grep -q "agenity-model-trial\|null" <<<"$others"; then fail "selected: $others"; fi
echo "  PASS"

echo "another value of modelTrial.run is another Job"
name() { render --api-versions cilium.io/v2 "${on[@]}" "$@" | yq ea 'select(.kind == "Job") | .metadata.name'; }
[ "$(name)" = "$(name)" ] || fail "the same values give two names"
[ "$(name)" != "$(name --set-string modelTrial.run=2)" ] || fail "the Job keeps its name"
echo "  PASS"
