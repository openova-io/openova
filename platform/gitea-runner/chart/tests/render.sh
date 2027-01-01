#!/usr/bin/env bash
# bp-gitea-runner chart test: bash platform/gitea-runner/chart/tests/render.sh [chart dir, default: this chart]
#
# G  The rights: a Role of this namespace with the verbs of the runner's Kubernetes mode, no cluster rights.
# P  The Pod of a job (pod_template of the runner's configuration): requests on every container, a user
#    namespace, no API token, no privilege, the node group, not evictable.
# Q  The quota: computed here independently, above what runner.capacity asks for; the values that would put it
#    at or below are refused at the render.
# N  The closed network: default deny in both directions for every Pod, and what the two allow objects open.
# R  The runner: the registration token is a mounted file and no Secret object, one small Pod, probes.
# M  Each group can fail: the checks above run again on a render with one line changed and must be red.
#
# Needs helm (with the chart's dependencies built) and yq (mikefarah v4).
set -euo pipefail
CHART=${1:-$(cd "$(dirname "$0")/.." && pwd)}
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
export LC_ALL=C
FAIL=0
QUIET=0
check() {
  if "${@:2}"; then
    if [ "$QUIET" = 0 ]; then echo "  PASS  $1"; fi
  else
    if [ "$QUIET" = 0 ]; then echo "  FAIL  $1"; fi
    FAIL=1
  fi
}
render() { helm template runner "$CHART" --namespace gitea-runner "${@:2}" >"$1"; }
refused() { # refused <message> [helm flags]
  ! helm template runner "$CHART" --namespace gitea-runner "${@:2}" >/dev/null 2>"$TMP/err" && grep -q -F -- "$1" "$TMP/err"
}
one() { yq ea "select(.kind == \"$2\" and .metadata.name == \"$3\") | $4" "$1"; } # one <render> <kind> <name> <expression>
kinds() { yq ea '[.kind] | sort | join(" ")' "$1"; }
config() { one "$1" ConfigMap gitea-runner '.data["config.yaml"]'; }

judge() { # judge <render>: groups G, P, Q, N and R on the default values
  local r=$1 c=$TMP/config.yaml
  config "$r" >"$c"
  check "G1 the kinds of the release, and no cluster role among them" test "$(kinds "$r")" = \
    "CiliumNetworkPolicy CiliumNetworkPolicy CiliumNetworkPolicy ConfigMap Namespace ResourceQuota Role RoleBinding SecretProviderClass ServiceAccount StatefulSet"
  check "G2 the Role is the verbs of the runner's Kubernetes mode and no other" test "$(one "$r" Role gitea-runner '.rules | to_json(0)')" = \
    '[{"apiGroups":[""],"resources":["pods"],"verbs":["create","get","list","delete"]},{"apiGroups":[""],"resources":["pods/exec"],"verbs":["create","get"]},{"apiGroups":[""],"resources":["pods/log"],"verbs":["get"]},{"apiGroups":[""],"resources":["secrets"],"verbs":["create","delete"]}]'
  check "G3 it is bound to the runner's service account alone" test "$(one "$r" RoleBinding gitea-runner '[.roleRef.kind, .roleRef.name, (.subjects | length), .subjects[0].kind, .subjects[0].name, .subjects[0].namespace] | join(" ")')" = \
    "Role gitea-runner 1 ServiceAccount gitea-runner gitea-runner"
  check "G4 every object of the release stands in its namespace" test "$(yq ea '[select(.kind != "Namespace") | .metadata.namespace] | unique | join(" ")' "$r")" = gitea-runner
  check "G5 the runner creates its Pods in the namespace of the Role" test "$(yq '.kubernetes.namespace' "$c")" = gitea-runner
  check "G6 the namespace is of the class plain and enforces the baseline standard" test "$(yq ea 'select(.kind == "Namespace") | .metadata.labels | [.["openova.io/ci-class"], .["pod-security.kubernetes.io/enforce"]] | join(" ")' "$r")" = "plain baseline"

  check "P1 the label gives a job its own Pod, from an image by digest" grep -q -E '^ubuntu-latest:kubernetes://[^@ ]+:[^@: ]+@sha256:[0-9a-f]{64}$' <<<"$(yq '.runner.labels | join(",")' "$c")"
  check "P2 the template is of the job and of every service container" test "$(yq '[.kubernetes.pod_template.spec.containers[].name] | join(" ")' "$c")" = 'job $services'
  check "P3 every one of them requests processor, memory and disk" test \
    "$(yq '[.kubernetes.pod_template.spec.containers[].resources.requests | [.cpu, .memory, .["ephemeral-storage"]] | join(" ")] | join(", ")' "$c")" = "2000m 4096Mi 10240Mi, 250m 512Mi 1024Mi"
  check "P4 a user namespace, no API token" test "$(yq '.kubernetes.pod_template.spec | [.hostUsers, .automountServiceAccountToken] | join(" ")' "$c")" = "false false"
  check "P5 no privilege, in the runner's setting and in each container" test \
    "$(yq '[.container.privileged, .kubernetes.pod_template.spec.containers[].securityContext.allowPrivilegeEscalation] | join(" ")' "$c")" = "false false false"
  check "P6 on the node group of the jobs, by selector and toleration" test \
    "$(yq '.kubernetes.pod_template.spec | [.nodeSelector["openova.io/ci-pool"], .tolerations[0].key, .tolerations[0].value, .tolerations[0].effect] | join(" ")' "$c")" = "ci openova.io/ci-pool ci NoSchedule"
  check "P7 the autoscaler does not take the node of a running job" test "$(yq '.kubernetes.pod_template.metadata.annotations["cluster-autoscaler.kubernetes.io/safe-to-evict"] | . + " " + tag' "$c")" = "false !!str"
  check "P8 a Pod that an earlier runner left is removed: both cleanups are on" test "$(yq '.runner | [.idle_cleanup_interval, .workdir_cleanup_age] | join(" ")' "$c")" = "10m 240m"

  # 25 job Pods of 2000m + 2 x 250m, 4096Mi + 2 x 512Mi, 10240Mi + 2 x 1024Mi, and the runner's 200m, 256Mi, 512Mi.
  check "Q1 the quota is the runner and 25 job Pods, 5 above the capacity of 20" test "$(one "$r" ResourceQuota gitea-runner '.spec.hard | to_json(0)')" = \
    '{"pods":"26","requests.cpu":"62700m","requests.memory":"128256Mi","requests.ephemeral-storage":"307712Mi","persistentvolumeclaims":"1"}'
  check "Q2 the runner takes 20 jobs at once" test "$(yq '.runner.capacity' "$c")" = 20

  check "N1 every Pod is under default deny in both directions" test "$(one "$r" CiliumNetworkPolicy gitea-runner-default-deny '.spec | to_json(0)')" = \
    '{"endpointSelector":{},"ingress":[{}],"egress":[{}]}'
  check "N2 the job's object selects the Pods the runner makes, and nothing enters them" test "$(one "$r" CiliumNetworkPolicy gitea-runner-job '[.spec.endpointSelector.matchLabels, .spec.ingress] | to_json(0)')" = \
    '[{"app.kubernetes.io/managed-by":"gitea-runner"},[{}]]'
  check "N3 a job reaches DNS and Gitea alone" test "$(peers "$r" gitea-runner-job)" = "kube-system:53,53 gitea:3000"
  check "N4 the runner reaches DNS, Gitea and the API server alone" test "$(peers "$r" gitea-runner)" = "kube-system:53,53 gitea:3000 kube-apiserver:443,6443"
  check "N5 only its own node enters the runner, on the health port" test "$(one "$r" CiliumNetworkPolicy gitea-runner '.spec.ingress | to_json(0)')" = \
    '[{"fromEntities":["host"],"toPorts":[{"ports":[{"port":"9101","protocol":"TCP"}]}]}]'

  check "R1 the registration token is read from the store as a file" test \
    "$(one "$r" SecretProviderClass gitea-runner '.spec.parameters.objects' | yq '.[0] | [.objectName, .secretPath, .secretKey] | join(" ")')" = "token mounted/data/gitea-runner/sa/gitea-runner/registration-token/e1 value"
  check "R2 the container gets the path of that file, and no value from a Secret" test \
    "$(one "$r" StatefulSet gitea-runner '.spec.template.spec.containers[0] | [(.env[] | select(.name == "GITEA_RUNNER_REGISTRATION_TOKEN_FILE") | .value), (.volumeMounts[] | select(.name == "registration") | .mountPath), ([.env[] | select(has("valueFrom"))] | length)] | join(" ")')" = "/run/registration/token /run/registration 0"
  check "R3 one runner, as an ordinary user, without privilege, on a read-only root" test \
    "$(one "$r" StatefulSet gitea-runner '[.spec.replicas, .spec.template.spec.securityContext.runAsNonRoot, .spec.template.spec.containers[0].securityContext.allowPrivilegeEscalation, .spec.template.spec.containers[0].securityContext.readOnlyRootFilesystem] | join(" ")')" = "1 true false true"
  check "R4 it is given one minute more than it waits for its jobs" test \
    "$(yq '.runner.shutdown_timeout' "$c") $(one "$r" StatefulSet gitea-runner '.spec.template.spec.terminationGracePeriodSeconds')" = "60m 3660"
  check "R5 its Pod does not carry the label by which the job's object selects" test \
    "$(one "$r" StatefulSet gitea-runner '.spec.template.metadata.labels["app.kubernetes.io/managed-by"]')" = Helm
}
peers() { # peers <render> <policy>: "<namespace, entity or name>:<ports>" of each egress rule
  one "$1" CiliumNetworkPolicy "$2" '[.spec.egress[] | (((.toEndpoints // []) | map(.matchLabels["k8s:io.kubernetes.pod.namespace"])) + (.toEntities // []) + ((.toFQDNs // []) | map(.matchName)) | join("+")) + ":" + ([.toPorts[].ports[].port] | join(","))] | join(" ")'
}

echo "the default values"
render "$TMP/default.yaml"
judge "$TMP/default.yaml"

echo "the values an installation sets"
render "$TMP/set.yaml" --set gitea.publicHost=gitea.t99.omani.works --set 'network.jobHosts={registry.t99.omani.works}' \
  --set global.registryMirror=registry.t99.omani.works --set jobs.nodePool= --set runner.capacity=10 --set registration.epoch=2
config "$TMP/set.yaml" >"$TMP/set-config.yaml"
check "S1 a job reaches Gitea by its public name and the named hosts, on 443" test "$(peers "$TMP/set.yaml" gitea-runner-job)" = \
  "kube-system:53,53 gitea:3000 gitea.t99.omani.works+registry.t99.omani.works:443 ingress+host+remote-node:443"
check "S2 the runner reaches the public name, not the hosts of the jobs" test "$(peers "$TMP/set.yaml" gitea-runner)" = \
  "kube-system:53,53 gitea:3000 gitea.t99.omani.works:443 ingress+host+remote-node:443 kube-apiserver:443,6443"
check "S3 names are answered through the DNS proxy, which a rule by name needs" test \
  "$(one "$TMP/set.yaml" CiliumNetworkPolicy gitea-runner-job '.spec.egress[0].toPorts[0].rules.dns[0].matchPattern')" = '*'
check "S4 without a node group a job selects and tolerates nothing" test "$(yq '.kubernetes.pod_template.spec | [has("nodeSelector"), has("tolerations")] | join(" ")' "$TMP/set-config.yaml")" = "false false"
check "S5 the quota follows the capacity" test "$(one "$TMP/set.yaml" ResourceQuota gitea-runner '.spec.hard | [.pods, .["requests.cpu"]] | join(" ")')" = "16 37700m"
check "S6 a new epoch is a new path of the token" grep -q 'registration-token/e2"' "$TMP/set.yaml"

images() { # images <render>: the runner's image and the one of a job, without tag and digest
  { one "$1" StatefulSet gitea-runner '.spec.template.spec.containers[0].image'
    config "$1" | yq '.runner.labels[0] | sub("^[^/]*//", "")'; } | sed 's/:[^:@]*@.*//' | tr '\n' ' '; }
check "S7 both images come from the registry the installation names" test "$(images "$TMP/set.yaml")" = \
  "registry.t99.omani.works/proxy-dockerhub/gitea/runner registry.t99.omani.works/proxy-dockerhub/gitea/runner-images "
render "$TMP/pivot.yaml" --set global.registryMirror=registry.t99.omani.works --set global.imageRegistry=registry.t98.omani.works
check "S8 the registry the cutover sets wins" test "$(images "$TMP/pivot.yaml")" = \
  "registry.t98.omani.works/proxy-dockerhub/gitea/runner registry.t98.omani.works/proxy-dockerhub/gitea/runner-images "
check "S9 without a name each image comes from its public registry" test "$(images "$TMP/default.yaml")" = \
  "docker.io/gitea/runner docker.io/gitea/runner-images "

check "S10 the release reads the image of a job from the chart's annotation" test \
  "$(yq '.annotations["artifacthub.io/images"] | from_yaml | .[0].image' "$CHART/Chart.yaml")" = \
  "$(config "$TMP/default.yaml" | yq '.runner.labels[0] | sub("^[^/]*//", "")')"

echo "values that are refused"
check "V1 a quota that is not above the capacity" refused "quota.podsAboveCapacity must be at least 1" --set quota.podsAboveCapacity=0
check "V2 a runner without capacity" refused "runner.capacity must be at least 1" --set runner.capacity=0
check "V3 a job without a request" refused "jobs.requests.cpuMillis must be a whole number of at least 1" --set jobs.requests.cpuMillis=0
check "V4 a service container without a request" refused "jobs.services.requests.memoryMiB must be a whole number of at least 1" --set jobs.services.requests.memoryMiB=null
check "V5 a limit below its request" refused "jobs.limits.memoryMiB must not be below the request" --set jobs.limits.memoryMiB=1
check "V6 a job image without a digest" refused "jobs.image must be" --set jobs.image=registry.example.test/runner-images:1
check "V7 a wildcard as a job host" refused "is not a full DNS name" --set 'network.jobHosts={*.example.test}'

echo "each group can fail"
changed() { # changed <name> <1 red, 0 green> <yq expression of one changed object>
  local got
  yq ea "$3" "$TMP/default.yaml" >"$TMP/changed.yaml"
  got=$(QUIET=1 FAIL=0; judge "$TMP/changed.yaml"; echo "$FAIL")
  check "M  $1" test "$got" = "$2"
}
turns_red() { changed "$1" 1 "$2"; }
changed "a change that no check is about stays green" 0 '(select(.kind == "Role") | .metadata.labels.note) = "x"'
turns_red "a Role that reads Secrets" '(select(.kind == "Role") | .rules[3].verbs) += ["get"]'
turns_red "a job without a request" '(select(.kind == "ConfigMap") | .data["config.yaml"]) |= sub("cpu: 2000m", "cpu: ")'
turns_red "a job on the node's own users" '(select(.kind == "ConfigMap") | .data["config.yaml"]) |= sub("hostUsers: false", "hostUsers: true")'
turns_red "a quota at the capacity" '(select(.kind == "ResourceQuota") | .spec.hard.pods) = "20"'
turns_red "an open way out for a job" '(select(.kind == "CiliumNetworkPolicy" and .metadata.name == "gitea-runner-job") | .spec.egress) += [{"toEntities": ["world"], "toPorts": [{"ports": [{"port": "443"}]}]}]'
turns_red "a token from a Secret object" '(select(.kind == "StatefulSet") | .spec.template.spec.containers[0].env) += [{"name": "GITEA_RUNNER_REGISTRATION_TOKEN", "valueFrom": {"secretKeyRef": {"name": "x", "key": "y"}}}]'

if [ "$FAIL" != 0 ]; then echo "render.sh: FAILED"; exit 1; fi
echo "render.sh: all checks passed"
