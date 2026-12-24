#!/usr/bin/env bash
# baseline-pod-security.sh — AIP-159: every Pod of bp-agenity passes the
# baseline pod-security level, and an agent session starts as a child process
# of the workspace container.
#
# It renders the chart as an Organization install renders it, and once more
# with podman.inPod=true, the switch that rendered SYS_ADMIN, the hostPath
# /dev/fuse and the Unconfined seccomp profile until AIP-159 (it must change
# nothing now). For each render it asserts:
#   1. the Pods: the chart renders exactly the workspace StatefulSet and the
#      sign-in gate's Deployment, with exactly the expected containers, and no
#      other kind of object that makes a Pod (so no check below passes on an
#      empty render);
#   2. every control of the baseline level, on each Pod and each of its
#      containers: no host namespace, no privileged or HostProcess container,
#      no capability added beyond the baseline list, no hostPath volume, no
#      host port, no seccomp or AppArmor profile Unconfined, no SELinux type
#      outside the baseline list and no SELinux user or role, no unmasked
#      /proc, no sysctl outside the safe list;
#   3. the session path: the workspace container blanks the in-cluster API
#      host, so the runtime takes its local spawner, and no container gets an
#      agent image for a container runtime in the Pod (no AGENT_IMAGE_REF, no
#      /agent-image.tar), so the runtime forks the agent directly (BareExec),
#      which needs none of the three.
# Needs helm, yq and bash; no cluster.
set -euo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
helm="${HELM_BIN:-helm}"

fail() { echo "FAIL: $*" >&2; exit 1; }

render() {
  "$helm" template agenity "$chart_dir" --namespace acme \
    --set sovereignFqdn=acme.omani.homes \
    --set "httpRoute.hostnames[0]=agenity.acme.omani.homes" \
    --set oidcGate.issuerHost=t99.omani.works \
    --set "oidcGate.allowedGroups[0]=acme" \
    --api-versions cilium.io/v2 \
    --api-versions external-secrets.io/v1 \
    --api-versions gateway.networking.k8s.io/v1 \
    "$@" 2>/dev/null
}

# The baseline level's lists (Kubernetes Pod Security Standards, baseline).
caps_ok='^(AUDIT_WRITE|CHOWN|DAC_OVERRIDE|FOWNER|FSETID|KILL|MKNOD|NET_BIND_SERVICE|SETFCAP|SETGID|SETPCAP|SETUID|SYS_CHROOT)$'
selinux_ok='^(container_t|container_init_t|container_kvm_t|container_engine_t)$'
sysctl_ok='^(kernel\.shm_rmid_forced|net\.ipv4\.ip_local_port_range|net\.ipv4\.ip_unprivileged_port_start|net\.ipv4\.tcp_syncookies|net\.ipv4\.ping_group_range|net\.ipv4\.ip_local_reserved_ports|net\.ipv4\.tcp_keepalive_time|net\.ipv4\.tcp_fin_timeout|net\.ipv4\.tcp_keepalive_intvl|net\.ipv4\.tcp_keepalive_probes)$'

# One list of {name, meta, spec}: one entry per pod template.
pods_of() {
  yq ea '[select(.kind == "StatefulSet" or .kind == "Deployment") | {"name": .kind + "/" + .metadata.name, "meta": .spec.template.metadata, "spec": .spec.template.spec}]' <<<"$1"
}
# Every container of every pod template, as a stream.
C='.[] | .spec | ((.initContainers // []) + (.containers // []) + (.ephemeralContainers // [])) | .[]'
# Every securityContext of a Pod and of its containers, as a stream.
SC="((.[] | .spec.securityContext), ($C | .securityContext)) | select(. != null)"

check() {
  local label="$1" all="$2" pods got
  echo "[baseline] $label: 1. the Pods"
  pods="$(pods_of "$all")"
  got="$(yq '[.[] | .name] | join(" ")' <<<"$pods")"
  [ "$got" = "Deployment/oidc-gate-agenity-acme StatefulSet/agenity-bp-agenity" ] || fail "$label: the pod templates are '$got'"
  got="$(yq "[$C | .name] | join(\" \")" <<<"$pods")"
  [ "$got" = "oauth2-proxy workspace-home tool-identity-init chepherd tool-identity" ] || fail "$label: the containers are '$got'"
  got="$(yq ea '[select(.kind == "Pod" or .kind == "Job" or .kind == "CronJob" or .kind == "DaemonSet" or .kind == "ReplicaSet" or .kind == "ReplicationController") | .kind + "/" + .metadata.name] | join(" ")' <<<"$all")"
  [ -z "$got" ] || fail "$label: another object makes Pods that this test does not judge: $got"

  echo "[baseline] $label: 2. the controls of the baseline level"
  got="$(yq '[.[] | select(.spec.hostNetwork == true or .spec.hostPID == true or .spec.hostIPC == true) | .name] | join(" ")' <<<"$pods")"
  [ -z "$got" ] || fail "$label: host namespaces in $got"
  got="$(yq "[$C | select(.securityContext.privileged == true) | .name] | join(\" \")" <<<"$pods")"
  [ -z "$got" ] || fail "$label: privileged containers: $got"
  got="$(yq "[$SC | select(.windowsOptions.hostProcess == true)] | length" <<<"$pods")"
  [ "$got" = 0 ] || fail "$label: $got HostProcess settings"
  got="$(yq "[$C | .securityContext.capabilities.add[]? | select(test(\"$caps_ok\") | not)] | join(\" \")" <<<"$pods")"
  [ -z "$got" ] || fail "$label: capabilities added beyond the baseline list: $got"
  got="$(yq '[.[] | .spec.volumes[]? | select(has("hostPath")) | .name + "=" + .hostPath.path] | join(" ")' <<<"$pods")"
  [ -z "$got" ] || fail "$label: hostPath volumes: $got"
  got="$(yq "[$C | .ports[]? | select((.hostPort // 0) != 0) | .hostPort] | join(\" \")" <<<"$pods")"
  [ -z "$got" ] || fail "$label: host ports: $got"
  got="$(yq "[$SC | .seccompProfile.type | select(. != null and . != \"RuntimeDefault\" and . != \"Localhost\")] | join(\" \")" <<<"$pods")"
  [ -z "$got" ] || fail "$label: seccomp profiles outside the baseline: $got"
  got="$(yq "[$SC | .appArmorProfile.type | select(. != null and . != \"RuntimeDefault\" and . != \"Localhost\")] | join(\" \")" <<<"$pods")"
  [ -z "$got" ] || fail "$label: AppArmor profiles outside the baseline: $got"
  got="$(yq '[.[] | .meta.annotations // {} | to_entries | .[] | select(.key | test("^container\.apparmor\.security\.beta\.kubernetes\.io/")) | select(.value != "runtime/default" and (.value | test("^localhost/") | not)) | .value] | join(" ")' <<<"$pods")"
  [ -z "$got" ] || fail "$label: AppArmor annotations outside the baseline: $got"
  got="$(yq "[$SC | .seLinuxOptions | select(. != null) | select((.type != null and (.type | test(\"$selinux_ok\") | not)) or .user != null or .role != null)] | length" <<<"$pods")"
  [ "$got" = 0 ] || fail "$label: $got SELinux settings outside the baseline"
  got="$(yq "[$C | .securityContext.procMount | select(. != null and . != \"Default\")] | join(\" \")" <<<"$pods")"
  [ -z "$got" ] || fail "$label: /proc mount types outside the baseline: $got"
  got="$(yq "[.[] | .spec.securityContext.sysctls[]? | .name | select(test(\"$sysctl_ok\") | not)] | join(\" \")" <<<"$pods")"
  [ -z "$got" ] || fail "$label: sysctls outside the safe list: $got"

  echo "[baseline] $label: 3. the session path"
  local chepherd='.[] | .spec.containers[] | select(.name == "chepherd")'
  got="$(yq "[$chepherd | .env[] | select(.name == \"KUBERNETES_SERVICE_HOST\") | .value == \"\"] | join(\" \")" <<<"$pods")"
  [ "$got" = true ] || fail "$label: the workspace container does not blank KUBERNETES_SERVICE_HOST once ('$got'), so the runtime would take its Kubernetes spawner"
  got="$(yq "[$C | .env[]? | select(.name == \"AGENT_IMAGE_REF\") | .value] | join(\" \")" <<<"$pods")"
  [ -z "$got" ] || fail "$label: AGENT_IMAGE_REF is set ($got): the runtime would start sessions in a container runtime in the Pod"
  got="$(yq "[$C | .volumeMounts[]? | select(.mountPath == \"/agent-image.tar\" or .mountPath == \"/dev/fuse\") | .mountPath] | join(\" \")" <<<"$pods")"
  [ -z "$got" ] || fail "$label: a container mounts $got"
}

check "default" "$(render)"
check "podman.inPod=true" "$(render --set podman.inPod=true)"

echo "[baseline] PASS"
