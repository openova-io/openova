#!/usr/bin/env bash
# Render test of bp-vllm: the serving rules of README.md hold in what the chart
# renders, and every value the Blueprint's configSchema refuses fails the render.
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>`. Needs helm and yq.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }
cd "$CHART_DIR"
if [ ! -d charts ] || [ -z "$(ls -A charts 2>/dev/null)" ]; then
  helm dependency build >/dev/null
fi

A=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
SNAP=/models/0123456789abcdef0123456789abcdef01234567
# An oci:// model as an overlay states it: revision "" (null in a Kustomize patch
# deletes the key and the chart's hf:// commit comes back).
printf 'model:\n  source: oci://registry.example/models/qwen@sha256:%s\n  revision: ""\n' "$A" > "$TMP/oci-values.yaml"
OCI=(-f "$TMP/oci-values.yaml")
SERVE=(--set home=true --set enabled=true)
HF=("${SERVE[@]}" --set networkPolicy.hubEgress=true)
GPU=(--set gpu.count=2 --set gpu.pool=gpu-a --set-json gpu.memoryUtilization=0.93)
KEY=(--set apiKey.secretProviderClass=vllm-api-key)
render() { helm template vllm . --namespace vllm "$@"; }
# kinds <file>: the kinds of the render, one per line, in order.
kinds() { yq -N '.kind' "$1" | grep -v '^null$' || true; }
# refuses <message part> <helm args...>: the render fails and names the reason.
refuses() {
  local want=$1
  shift
  if render "$@" > "$TMP/refused.yaml" 2> "$TMP/refused.err"; then
    fail "the render passed with $* (expected a refusal naming: $want)"
  fi
  grep -q -F -- "$want" "$TMP/refused.err" || fail "the refusal of $* does not name '$want': $(cat "$TMP/refused.err")"
}
c='.spec.template.spec.containers[0]'
i='.spec.template.spec.initContainers[0]'
# env_of <file> <name>: the value of one environment variable of the server.
env_of() { yq "$c.env[] | select(.name == \"$2\") | .value" "$1"; }
# args <file>: the server's arguments on one line.
args() { yq -N "$c.args[]" "$1" | tr '\n' ' '; }
dep() { render "$@" --show-only templates/deployment.yaml; }
# claim_of <source@revision>: the weights claim of that model, as the chart names it.
claim_of() { printf 'vllm-bp-vllm-models-%s' "$(printf '%s' "$1" | sha256sum | cut -c1-10)"; }

echo "[render] Case 1: home or enabled false renders nothing, and still judges the values"
for a in "" "--set home=true" "--set enabled=true"; do
  # shellcheck disable=SC2086
  render $a > "$TMP/off.yaml"
  [ -z "$(kinds "$TMP/off.yaml")" ] || fail "with '${a:-defaults}' the chart renders $(kinds "$TMP/off.yaml" | tr '\n' ' ')"
done
refuses "model.revision must be the 40-character commit" --set model.revision=main

echo "[render] Case 2: an hf:// model: a ClusterIP Service, one replica, the pinned image and revision, no route, no credential"
render "${HF[@]}" > "$TMP/hf.yaml"
[ "$(kinds "$TMP/hf.yaml" | sort | tr '\n' ' ')" = "Deployment Job NetworkPolicy PersistentVolumeClaim Service ServiceAccount " ] \
  || fail "the hf:// render has the kinds $(kinds "$TMP/hf.yaml" | sort | tr '\n' ' ')"
if grep -q -E '^kind: (HTTPRoute|Ingress|Gateway|GRPCRoute|Namespace|Secret)$' "$TMP/hf.yaml"; then fail "the chart renders a route, a Namespace or a Secret"; fi
render "${HF[@]}" --show-only templates/service.yaml > "$TMP/svc.yaml"
[ "$(yq '.spec.type' "$TMP/svc.yaml")" = "ClusterIP" ] || fail "the Service is not ClusterIP"
[ "$(yq '.spec.ports[0].port' "$TMP/svc.yaml")" = "8000" ] || fail "the Service is not on port 8000"
[ "$(yq '.spec.ports[0].nodePort' "$TMP/svc.yaml")" = "null" ] || fail "the Service names a node port"
[ "$(yq '.spec.selector."app.kubernetes.io/name"' "$TMP/svc.yaml")" = "bp-vllm" ] || fail "the Service does not select the server"
# The policy keeps cluster DNS, in the form the egress-completeness gate reads
# (it renders this chart with these values: scripts/netpol-render-inputs.json).
render "${HF[@]}" --show-only templates/networkpolicy.yaml > "$TMP/np.yaml"
[ "$(yq -o=json -I=0 '[.spec.egress[] | select(.to | any_c(.namespaceSelector.matchLabels."kubernetes.io/metadata.name" == "kube-system" and .podSelector.matchLabels."k8s-app" == "kube-dns")) | .ports[] | .protocol + "/" + (.port | tostring)] | sort' "$TMP/np.yaml")" = '["TCP/53","UDP/53"]' ] \
  || fail "the network policy does not keep egress to cluster DNS on 53 UDP and TCP"
dep "${HF[@]}" > "$TMP/dep.yaml"
# The pinned image is the one of values.yaml, by digest.
IMAGE="$(yq '.image' values.yaml)"
case "$IMAGE" in *@sha256:????????????????????????????????????????????????????????????????) ;; *) fail "values.yaml does not pin the server image by digest: $IMAGE" ;; esac
REV=989aa7980e4cf806f80c7fef2b1adb7bc71aa306
[ "$(yq '.spec.replicas' "$TMP/dep.yaml")" = "1" ] || fail "replicas is not 1"
[ "$(yq '.spec.strategy.type' "$TMP/dep.yaml")" = "Recreate" ] || fail "the strategy is not Recreate"
[ "$(yq '.spec.template.metadata.labels."helm.sh/chart"' "$TMP/dep.yaml")" = "null" ] || fail "the Pod carries the chart version, so every chart release reloads the model"
[ "$(yq '.spec.template.metadata.labels."app.kubernetes.io/version"' "$TMP/dep.yaml")" = "null" ] || fail "the Pod carries the app version"
[ "$(yq '.spec.template.metadata.labels | ."app.kubernetes.io/component" + " " + ."catalyst.openova.io/blueprint"' "$TMP/dep.yaml")" = "ai-runtime bp-vllm" ] \
  || fail "the Pod does not carry its component and Blueprint"
[ "$(yq "$c.image" "$TMP/dep.yaml")" = "$IMAGE" ] || fail "the server image is not the pinned digest"
[ "$(yq '.spec.template.spec.initContainers' "$TMP/dep.yaml")" = "null" ] || fail "an hf:// render has an init container"
[ "$(args "$TMP/dep.yaml")" = "--enable-auto-tool-choice --tool-call-parser hermes --host 0.0.0.0 --port 8000 --model Qwen/Qwen2.5-1.5B-Instruct --revision $REV --tokenizer-revision $REV --download-dir /models/hf --served-model-name qwen2.5-1.5b-instruct --max-model-len 4096 --device cpu --disable-log-requests " ] \
  || fail "the hf:// server runs with $(args "$TMP/dep.yaml")"
for v in "HOME=/tmp" "HF_HUB_CACHE=/models/hf" "HF_HUB_DISABLE_TELEMETRY=1" "VLLM_NO_USAGE_STATS=1" "VLLM_DO_NOT_TRACK=1"; do
  [ "$(env_of "$TMP/dep.yaml" "${v%%=*}")" = "${v#*=}" ] || fail "the server does not run with $v"
done
for v in HF_HUB_OFFLINE HF_TOKEN_PATH VLLM_LOGGING_CONFIG_PATH VLLM_API_KEY; do
  [ -z "$(env_of "$TMP/dep.yaml" "$v")" ] || fail "the hf:// server without a key or token runs with $v"
done
[ "$(yq '.spec.template.spec.automountServiceAccountToken' "$TMP/dep.yaml")" = "false" ] || fail "the Pod mounts a service account token"
[ "$(yq '.spec.template.spec.securityContext.runAsNonRoot' "$TMP/dep.yaml")" = "true" ] || fail "the Pod may run as root"
[ "$(yq "$c.securityContext.readOnlyRootFilesystem" "$TMP/dep.yaml")" = "true" ] || fail "the server's root file system is writable"
[ "$(yq "$c.securityContext.allowPrivilegeEscalation" "$TMP/dep.yaml")" = "false" ] || fail "the server may escalate"
[ "$(yq "$c.securityContext.capabilities.drop[0]" "$TMP/dep.yaml")" = "ALL" ] || fail "the server keeps capabilities"
[ "$(yq "$c.volumeMounts[0].name" "$TMP/dep.yaml")" = "models" ] || fail "the first mount of the server is not the weights"
[ "$(yq "$c.volumeMounts[0].readOnly" "$TMP/dep.yaml")" = "null" ] || fail "the hf:// server cannot write the weights it fetches"
CLAIM_HF="$(claim_of "hf://Qwen/Qwen2.5-1.5B-Instruct@$REV")"
[ "$(yq '.spec.template.spec.volumes[0].persistentVolumeClaim.claimName' "$TMP/dep.yaml")" = "$CLAIM_HF" ] || fail "the weights are not the claim of the model"
[ "$(yq '.spec.template.spec.nodeSelector' "$TMP/dep.yaml")" = "null" ] || fail "the CPU shape selects a node pool"
[ "$(yq "$c.resources.limits.\"nvidia.com/gpu\"" "$TMP/dep.yaml")" = "null" ] || fail "the CPU shape asks for a GPU"
[ "$(yq "$c.startupProbe.httpGet.path" "$TMP/dep.yaml")" = "/health" ] || fail "the start-up probe does not ask /health"
[ "$(yq "$c.startupProbe.periodSeconds" "$TMP/dep.yaml")" = "10" ] || fail "the start-up probe does not run every 10 seconds, the period its failureThreshold is counted in"
[ "$(yq "$c.startupProbe.failureThreshold" "$TMP/dep.yaml")" = "90" ] || fail "loadSeconds 600 does not give 90 probes of 10 seconds"
render "${HF[@]}" --show-only templates/pvc.yaml > "$TMP/pvc.yaml"
[ "$(yq '.metadata.name' "$TMP/pvc.yaml")" = "$CLAIM_HF" ] || fail "the claim is not named after the model"
REV2=0123456789abcdef0123456789abcdef01234567
render "${HF[@]}" --set "model.revision=$REV2" --show-only templates/pvc.yaml > "$TMP/pvc-rev2.yaml"
[ "$(yq '.metadata.name' "$TMP/pvc-rev2.yaml")" = "$(claim_of "hf://Qwen/Qwen2.5-1.5B-Instruct@$REV2")" ] && [ "$CLAIM_HF" != "$(claim_of "hf://Qwen/Qwen2.5-1.5B-Instruct@$REV2")" ] \
  || fail "a new revision does not get a new claim, so the weights of old models fill the volume"
[ "$(yq '.spec.resources.requests.storage' "$TMP/pvc.yaml")" = "20Gi" ] || fail "the claim is not cache.sizeGi"
[ "$(yq '.spec.accessModes[0]' "$TMP/pvc.yaml")" = "ReadWriteOnce" ] || fail "the claim is not ReadWriteOnce"
[ "$(yq '.spec.storageClassName' "$TMP/pvc.yaml")" = "null" ] || fail "cache.storageClass \"\" names a class"
render "${HF[@]}" --set cache.storageClass=fast --set cache.sizeGi=40 --show-only templates/pvc.yaml > "$TMP/pvc2.yaml"
[ "$(yq '.spec.storageClassName' "$TMP/pvc2.yaml")" = "fast" ] || fail "cache.storageClass is not the claim's class"
[ "$(yq '.spec.resources.requests.storage' "$TMP/pvc2.yaml")" = "40Gi" ] || fail "cache.sizeGi 40 is not the claim's size"
render "${HF[@]}" --show-only templates/networkpolicy.yaml > "$TMP/np.yaml"
[ "$(yq '.spec.ingress[0].from[0].namespaceSelector.matchLabels."kubernetes.io/metadata.name"' "$TMP/np.yaml")" = "model-gateway" ] || fail "ingress is not from the model gateway's namespace"
[ "$(yq '.spec.ingress[].ports[].port' "$TMP/np.yaml" | sort -u | tr '\n' ' ')" = "8000 " ] || fail "ingress is open on another port"
[ "$(yq '[.spec.egress[].ports[] | select(.port == 443)] | length' "$TMP/np.yaml")" = "1" ] || fail "the hf:// server cannot reach the hub on 443"
[ "$(yq '.spec.egress[] | select(.ports[0].port == 443) | .to[0].ipBlock.except | join(" ")' "$TMP/np.yaml")" = "10.0.0.0/8 100.64.0.0/10 169.254.0.0/16 172.16.0.0/12 192.168.0.0/16" ] \
  || fail "the hub egress reaches private ranges"
if grep -q -E 'secretKeyRef|kind: Secret$' "$TMP/hf.yaml"; then fail "the render reads or writes a Secret"; fi

echo "[render] Case 3: an oci:// model image is copied into the claim by /bin/cp and served offline"
render "${SERVE[@]}" "${OCI[@]}" > "$TMP/oci.yaml"
dep "${SERVE[@]}" "${OCI[@]}" > "$TMP/oci-dep.yaml"
[ "$(yq "$i.name" "$TMP/oci-dep.yaml")" = "model" ] || fail "the oci:// render has no model copy"
[ "$(yq "$i.image" "$TMP/oci-dep.yaml")" = "registry.example/models/qwen@sha256:$A" ] || fail "the copy does not run the model image by digest"
[ "$(yq -N "$i.command[]" "$TMP/oci-dep.yaml" | tr '\n' ' ')" = "/bin/cp -R /model/. $SNAP " ] || fail "the copy runs $(yq -N "$i.command[]" "$TMP/oci-dep.yaml" | tr '\n' ' ')"
[ "$(yq "$i.securityContext.readOnlyRootFilesystem" "$TMP/oci-dep.yaml")" = "true" ] || fail "the copy's root file system is writable"
[ "$(args "$TMP/oci-dep.yaml")" = "--enable-auto-tool-choice --tool-call-parser hermes --host 0.0.0.0 --port 8000 --model $SNAP --served-model-name qwen2.5-1.5b-instruct --max-model-len 4096 --device cpu --disable-log-requests " ] \
  || fail "the oci:// server runs with $(args "$TMP/oci-dep.yaml")"
[ "$(env_of "$TMP/oci-dep.yaml" HF_HUB_OFFLINE)" = "1" ] || fail "the oci:// server may reach the hub"
[ "$(yq "$c.volumeMounts[0].readOnly" "$TMP/oci-dep.yaml")" = "true" ] || fail "the oci:// server may write the weights"
[ "$(yq '.spec.template.spec.volumes[0].persistentVolumeClaim.claimName' "$TMP/oci-dep.yaml")" = "$(claim_of "oci://registry.example/models/qwen@sha256:$A@")" ] \
  || fail "the oci:// weights are not the claim of the model"
render "${SERVE[@]}" "${OCI[@]}" --show-only templates/networkpolicy.yaml > "$TMP/oci-np.yaml"
[ "$(yq '[.spec.egress[].ports[] | select(.port == 443)] | length' "$TMP/oci-np.yaml")" = "0" ] || fail "the oci:// server may reach the internet"
if grep -q -E 'secretKeyRef|kind: Secret$' "$TMP/oci.yaml"; then fail "the oci:// render reads or writes a Secret"; fi

echo "[render] Case 4: GPUs: the pool, the taint, the GPUs of one node, the split and the memory share"
dep "${SERVE[@]}" "${OCI[@]}" "${GPU[@]}" --set model.quantization=fp8 > "$TMP/gpu.yaml"
[ "$(yq '.spec.template.spec.nodeSelector."catalyst.openova.io/pool"' "$TMP/gpu.yaml")" = "gpu-a" ] || fail "the server does not run on gpu.pool"
[ "$(yq '.spec.template.spec.tolerations[0] | .key + "=" + .value + ":" + .effect + "/" + .operator' "$TMP/gpu.yaml")" = "openova.io/gpu=true:NoSchedule/Equal" ] || fail "the server does not tolerate the GPU taint"
[ "$(yq "$c.resources.limits.\"nvidia.com/gpu\"" "$TMP/gpu.yaml")" = "2" ] || fail "the server does not take gpu.count GPUs"
[ "$(yq "$c.resources.limits.memory" "$TMP/gpu.yaml")" = "16Gi" ] || fail "the GPU limit replaced the memory limit"
[ "$(args "$TMP/gpu.yaml")" = "--enable-auto-tool-choice --tool-call-parser hermes --host 0.0.0.0 --port 8000 --model $SNAP --served-model-name qwen2.5-1.5b-instruct --max-model-len 4096 --quantization fp8 --tensor-parallel-size 2 --gpu-memory-utilization 0.93 --disable-log-requests " ] \
  || fail "the GPU server runs with $(args "$TMP/gpu.yaml")"
dep "${SERVE[@]}" "${OCI[@]}" --set gpu.count=1 --set gpu.pool=gpu-a > "$TMP/gpu1.yaml"
args "$TMP/gpu1.yaml" | grep -F -- '--tensor-parallel-size 1 --gpu-memory-utilization 0.9 --disable-log-requests' >/dev/null || fail "one GPU does not run at the default share 0.9: $(args "$TMP/gpu1.yaml")"
[ "$(yq "$c.resources.limits.\"nvidia.com/gpu\"" "$TMP/gpu1.yaml")" = "1" ] || fail "gpu.count 1 does not take one GPU"
dep "${SERVE[@]}" "${OCI[@]}" --set gpu.count=1 --set gpu.pool= > "$TMP/any.yaml"
[ "$(yq '.spec.template.spec.nodeSelector' "$TMP/any.yaml")" = "null" ] || fail "gpu.pool \"\" still selects a node pool"
[ "$(yq '.spec.template.spec.tolerations | length' "$TMP/any.yaml") $(yq "$c.resources.limits.\"nvidia.com/gpu\"" "$TMP/any.yaml")" = "1 1" ] || fail "gpu.pool \"\" loses the GPU or its toleration"

echo "[render] Case 5: the API key is a file of the secret store, read as vLLM's config file; its logger stays quiet"
render "${HF[@]}" "${KEY[@]}" --set hubToken.secretProviderClass=vllm-hub-token > "$TMP/key.yaml"
[ "$(kinds "$TMP/key.yaml" | sort | tr '\n' ' ')" = "ConfigMap Deployment Job NetworkPolicy PersistentVolumeClaim Service ServiceAccount " ] \
  || fail "the render with a key has the kinds $(kinds "$TMP/key.yaml" | sort | tr '\n' ' ')"
if grep -q -E 'secretKeyRef|kind: Secret$|api-key:' "$TMP/key.yaml"; then fail "the render with a key carries a Secret or a key"; fi
dep "${HF[@]}" "${KEY[@]}" --set hubToken.secretProviderClass=vllm-hub-token > "$TMP/key-dep.yaml"
[ "$(args "$TMP/key-dep.yaml" | cut -d ' ' -f 1-3)" = "--enable-auto-tool-choice --config /var/run/secrets/openova/api/config.yaml" ] \
  || fail "the config file is not read right after the first argument (vLLM inserts its entries there)"
[ "$(yq '.spec.template.spec.volumes[] | select(.name == "api-key") | .csi.driver + " " + .csi.volumeAttributes.secretProviderClass' "$TMP/key-dep.yaml")" = "secrets-store.csi.k8s.io vllm-api-key" ] \
  || fail "the key is not mounted from apiKey.secretProviderClass"
[ "$(yq "$c.volumeMounts[] | select(.name == \"api-key\") | .mountPath + \" \" + (.readOnly | tostring)" "$TMP/key-dep.yaml")" = "/var/run/secrets/openova/api true" ] || fail "the key is not mounted read-only where --config reads it"
[ "$(env_of "$TMP/key-dep.yaml" VLLM_LOGGING_CONFIG_PATH)" = "/etc/vllm/logging.json" ] || fail "with a key the server logs with its own logging config"
[ "$(yq '.spec.template.spec.volumes[] | select(.name == "logging") | .configMap.name' "$TMP/key-dep.yaml")" = "vllm-bp-vllm-logging" ] || fail "the logging config is not the release's ConfigMap"
[ "$(yq "$c.volumeMounts[] | select(.name == \"logging\") | .mountPath" "$TMP/key-dep.yaml")" = "/etc/vllm" ] || fail "the logging config is not mounted at /etc/vllm"
[ "$(env_of "$TMP/key-dep.yaml" HF_TOKEN_PATH)" = "/var/run/secrets/openova/hub/hf-token" ] || fail "the hub token is not read from its file"
[ "$(yq '.spec.template.spec.volumes[] | select(.name == "hub-token") | .csi.volumeAttributes.secretProviderClass' "$TMP/key-dep.yaml")" = "vllm-hub-token" ] || fail "the hub token is not mounted from hubToken.secretProviderClass"
render "${HF[@]}" "${KEY[@]}" --show-only templates/configmap.yaml > "$TMP/cm.yaml"
yq '.data."logging.json"' "$TMP/cm.yaml" > "$TMP/logging.json"
[ "$(yq -p json -o yaml '.loggers."vllm.entrypoints.openai.api_server".level' "$TMP/logging.json")" = "WARNING" ] || fail "the server's argument logger is not at WARNING"
[ "$(yq -p json -o yaml '.loggers.vllm.level + " " + (.loggers.vllm.handlers | join(",")) + " " + (.version | tostring)' "$TMP/logging.json")" = "DEBUG vllm 1" ] || fail "the rest of vLLM does not log as by default"
[ "$(yq -p json -o yaml '.handlers.vllm.class + " " + .handlers.vllm.stream' "$TMP/logging.json")" = "logging.StreamHandler ext://sys.stdout" ] || fail "vLLM does not log to stdout"

echo "[render] Case 6: the start-up probe allows loadSeconds x 1.5"
for p in 30:5 101:16 600:90 1000:150; do
  dep "${HF[@]}" --set "startup.loadSeconds=${p%%:*}" > "$TMP/probe.yaml"
  [ "$(yq "$c.startupProbe.failureThreshold" "$TMP/probe.yaml")" = "${p#*:}" ] || fail "loadSeconds ${p%%:*} gives $(yq "$c.startupProbe.failureThreshold" "$TMP/probe.yaml") probes, not ${p#*:}"
done

echo "[render] Case 7: every value the schema refuses fails the render"
refuses "home must be true or false" --set home=yes
refuses "enabled must be true or false" --set enabled=1
refuses "image must name the server image by digest" --set image=vllm/vllm-openai:v0.6.4
refuses "image must name the server image by digest" --set "image=vllm/vllm-openai:v0.6.4@sha256:${A:0:12}"
refuses "image must name the server image by digest" --set "image=vllm/vllm-openai:v0.6.4@sha256:${A}0"
refuses "model is required" --set model=null
refuses "model.name is not a key of the model" --set model.name=x
refuses "model.source must be oci://" --set model.source=Qwen/Qwen2.5-1.5B-Instruct
refuses "model.source must be oci://" --set model.source=oci://registry.example/models/qwen:latest
refuses "model.source of the hub may not hold -- or .." --set model.source=hf://Qwen/a--b
refuses "model.revision must be the 40-character commit" --set model.revision=null
refuses "model.revision is for an hf:// model only" --set "model.source=oci://registry.example/models/qwen@sha256:$A"
refuses "model.servedName must match" --set model.servedName=Qwen
refuses "model.contextLength must be a whole number of tokens, at least 1024" --set model.contextLength=512
refuses "model.contextLength must be a whole number of tokens, at least 1024" --set model.contextLength=null
refuses "model.toolCallParser must name the tool-call parser" --set model.toolCallParser=
refuses "model.toolCallParser must name the tool-call parser" --set model.toolCallParser=null
refuses "model.quantization must be" --set model.quantization=gptq
refuses "gpu is required" --set gpu=null
refuses "gpu.type is not a key of gpu" --set gpu.type=a100
refuses "gpu.count must be a whole number from 0 to 8" --set gpu.count=9
refuses "gpu.count must be a whole number from 0 to 8" --set gpu.count=-1
refuses "gpu.count must be a whole number from 0 to 8" --set gpu.count=null
refuses "gpu.pool must name the GPU node pool" --set gpu.count=1
refuses "gpu.pool must name the GPU node pool" --set gpu.count=1 --set gpu.pool=GPU_A
refuses "gpu.memoryUtilization must be a number from 0.5 to 0.98" --set-json gpu.memoryUtilization=0.99
refuses "gpu.memoryUtilization must be a number from 0.5 to 0.98" --set-json gpu.memoryUtilization=0.4
refuses "gpu.memoryUtilization must be a number from 0.5 to 0.98" --set gpu.memoryUtilization=0.93
refuses "cache is required" --set cache=null
refuses "cache.path is not a key of cache" --set cache.path=/x
refuses "cache.sizeGi must be a whole number of Gi, at least 10" --set cache.sizeGi=5
refuses "cache.storageClass must be a string" --set cache.storageClass=1
refuses "startup is required" --set startup=null
refuses "startup.timeout is not a key of startup" --set startup.timeout=1
refuses "startup.loadSeconds must be a whole number of seconds, at least 30" --set startup.loadSeconds=20
refuses "apiKey is required" --set apiKey=null
refuses "apiKey.file is not a key of apiKey" --set apiKey.file=x
refuses "apiKey.secretProviderClass must be a string" --set apiKey.secretProviderClass=1
refuses "hubToken.secretProviderClass must be a string" --set hubToken.secretProviderClass=true
refuses "networkPolicy.egress is not a key of networkPolicy" --set networkPolicy.egress=true
refuses "networkPolicy.enabled and networkPolicy.hubEgress must be true or false" --set networkPolicy.enabled=yes
refuses "networkPolicy.enabled and networkPolicy.hubEgress must be true or false" --set networkPolicy.hubEgress=1
refuses "networkPolicy.llmGatewayNamespace must be a namespace name" --set networkPolicy.llmGatewayNamespace=Bad_NS
refuses "hubToken is for an hf:// model only" "${OCI[@]}" --set hubToken.secretProviderClass=vllm-hub-token
refuses "an hf:// model is fetched from the hub at start" "${SERVE[@]}"
refuses "functionTest.image is required" "${HF[@]}" --set functionTest.image=
render "${SERVE[@]}" --set networkPolicy.enabled=false > /dev/null || fail "an hf:// model without a network policy is refused"

echo "render: all cases passed"
