{{/*
The cloud-init of a worker the autoscaler creates (SOV-153).

It is the user data of infra/providers/hetzner/cloudinit-worker.tftpl as the
module renders it, comment lines removed: the first-boot user data of the
control plane no longer carries it (Secret flux-system/cloud-credentials
lost its key hcloud-cloud-init), so this chart renders it in the cluster.
tests/e2e/bootstrap-kit/worker_cloudinit_sov153_test.go compares the text
byte for byte with the module's render, for a primary and a secondary region.
A change to the module's worker file is made here too.

workerCloudInitFrom takes a dict:
  w                 the values clusterAutoscalerHcloud.workerCloudInit
  k3sToken          the join token (Secret catalyst-infra/k3s-join, key token)
  harborRobotToken  the parent registry's robot secret (Secret
                    flux-system/harbor-robot-token, key token), used only
                    when workerNeedsRobot says so
*/}}

{{/*
workerRegistries: /etc/rancher/k3s/registries.yaml as one line of JSON, the
rule of contract C5 (Go form: upstream.Variables.RegistriesYAML; tofu form:
local.registry_mirror_yaml_hetzner). Each proxy name lists this region's
registry, then (while sovereignConsume is origin) its origin, with a rewrite
to its project path when that is not empty; then LOCAL_REGISTRY_HOST, then
ORIGIN_REGISTRY_HOST (while origin, unless it is a proxy name), then "*".
toJson sorts the keys as tofu jsonencode does.
*/}}
{{- define "bp-cluster-autoscaler-hcloud.workerRegistries" -}}
{{- $w := .w -}}
{{- $local := printf "https://%s" $w.localRegistryHost -}}
{{- $originOn := eq (toString $w.sovereignConsume) "origin" -}}
{{- $projects := dict -}}
{{- if $w.registryProxyProjectsJson -}}{{- $projects = fromJson $w.registryProxyProjectsJson -}}{{- end -}}
{{- $endpoints := dict -}}
{{- if $w.originProxyEndpointsJson -}}{{- $endpoints = fromJson $w.originProxyEndpointsJson -}}{{- end -}}
{{- $originHost := printf "%s://%s" $w.originRegistryScheme $w.originRegistryHost -}}
{{- $mirrors := dict -}}
{{- $hosts := list -}}
{{- range $n, $p := $projects -}}
  {{- $o := default $originHost (toString (get $endpoints $n)) -}}
  {{- $ep := list $local -}}
  {{- if $originOn -}}{{- $ep = append $ep $o -}}{{- end -}}
  {{- $m := dict "endpoint" $ep -}}
  {{- if ne (toString $p) "" -}}
    {{- $_ := set $m "rewrite" (dict "(.*)" (printf "%s/$1" $p)) -}}
    {{- if $originOn -}}
      {{- $h := regexReplaceAll "^[a-z]+://" (regexFind "^[a-z]+://[^/]+" $o) "" -}}
      {{- if not $h -}}{{- fail (printf "bp-cluster-autoscaler-hcloud: the origin %q of proxy %q has no host" $o $n) -}}{{- end -}}
      {{- $hosts = append $hosts $h -}}
    {{- end -}}
  {{- end -}}
  {{- $_ := set $mirrors $n $m -}}
{{- end -}}
{{- $_ := set $mirrors (toString $w.localRegistryHost) (dict "endpoint" (list $local)) -}}
{{- if and $originOn (not (hasKey $projects (toString $w.originRegistryHost))) -}}
  {{- $_ := set $mirrors (toString $w.originRegistryHost) (dict "endpoint" (list $local $originHost)) -}}
{{- end -}}
{{- $_ := set $mirrors "*" (dict "endpoint" (list $local)) -}}
{{- $configs := dict -}}
{{- range $h := uniq $hosts -}}
  {{- $_ := set $configs $h (dict "auth" (dict "username" "robot$openova-bot" "password" $.harborRobotToken)) -}}
{{- end -}}
{{- toJson (dict "configs" $configs "mirrors" $mirrors) -}}
{{- end -}}

{{/*
workerNeedsRobot: "true" when registries.yaml carries the robot login, that
is while sovereignConsume is origin and a proxy name has a project path.
Only then is Secret flux-system/harbor-robot-token read.
*/}}
{{- define "bp-cluster-autoscaler-hcloud.workerNeedsRobot" -}}
{{- $need := false -}}
{{- if and (eq (toString .sovereignConsume) "origin") .registryProxyProjectsJson -}}
  {{- range $n, $p := fromJson .registryProxyProjectsJson -}}
    {{- if ne (toString $p) "" -}}{{- $need = true -}}{{- end -}}
  {{- end -}}
{{- end -}}
{{- if $need -}}true{{- end -}}
{{- end -}}

{{/*
workerCloudInitB64: the base64 of the worker cloud-init, from a dict:
  w      the values clusterAutoscalerHcloud.workerCloudInit
  join   the Secret catalyst-infra/k3s-join as lookup returns it
  robot  the Secret flux-system/harbor-robot-token as lookup returns it
         (read only when workerNeedsRobot says so)
An empty k3sVersion, or a Secret or key token that is absent, empty or only
whitespace, FAILS the render: the cloud-init is never rendered with an
empty token.
*/}}
{{- define "bp-cluster-autoscaler-hcloud.workerCloudInitB64" -}}
{{- $w := .w -}}
{{- if not $w.k3sVersion -}}
  {{- fail "bp-cluster-autoscaler-hcloud: clusterAutoscalerHcloud.workerCloudInit.k3sVersion is empty (slot 50 substitutes K3S_VERSION from sovereign-variables)" -}}
{{- end -}}
{{- $k3sToken := index ((.join | default dict).data | default dict) "token" | default "" | b64dec -}}
{{- if not (trim $k3sToken) -}}
  {{- fail "bp-cluster-autoscaler-hcloud: Secret catalyst-infra/k3s-join or its key token is absent, empty or only whitespace; the worker cloud-init is never rendered with an empty join token" -}}
{{- end -}}
{{- $robot := "" -}}
{{- if include "bp-cluster-autoscaler-hcloud.workerNeedsRobot" $w -}}
  {{- $robot = index ((.robot | default dict).data | default dict) "token" | default "" | b64dec -}}
  {{- if not (trim $robot) -}}
    {{- fail "bp-cluster-autoscaler-hcloud: Secret flux-system/harbor-robot-token or its key token is absent, empty or only whitespace; the worker registries are never rendered with an empty robot secret" -}}
  {{- end -}}
{{- end -}}
{{- include "bp-cluster-autoscaler-hcloud.workerCloudInitFrom" (dict "w" $w "k3sToken" $k3sToken "harborRobotToken" $robot) | b64enc -}}
{{- end -}}

{{- define "bp-cluster-autoscaler-hcloud.workerCloudInitFrom" -}}
{{- $w := .w -}}
{{- $minor := 0 -}}
{{- $parts := splitList "." (toString $w.k3sVersion) -}}
{{- if gt (len $parts) 1 -}}{{- $minor = atoi (index $parts 1) -}}{{- end -}}
{{- $c := dict "w" $w "k3sToken" .k3sToken "cpPrivateIP" (default "10.0.1.2" $w.cpPrivateIP) "podCertGates" (ge $minor 35) "registries" (include "bp-cluster-autoscaler-hcloud.workerRegistries" .) -}}
{{- include "bp-cluster-autoscaler-hcloud.workerCloudInitText" $c -}}
{{- end -}}

{{- define "bp-cluster-autoscaler-hcloud.workerCloudInitText" -}}
#cloud-config

bootcmd:
- systemctl mask --now apt-daily.timer apt-daily-upgrade.timer unattended-upgrades
package_update: true
package_upgrade: false
packages:
  - curl
  - iptables
  - ca-certificates
  - jq
{{ if .w.enableFail2ban }}  - fail2ban
{{ end }}{{ if .w.enableUnattendedUpgrades }}  - unattended-upgrades
{{ end }}
write_files:
  - path: /etc/ssh/sshd_config.d/99-catalyst-hardening.conf
    content: |
      PasswordAuthentication no
      KbdInteractiveAuthentication no
      ChallengeResponseAuthentication no
      PermitRootLogin prohibit-password
      PermitEmptyPasswords no
      UsePAM yes
      X11Forwarding no
      AllowAgentForwarding no
      AllowTcpForwarding no
      ClientAliveInterval 300
      ClientAliveCountMax 2
      MaxAuthTries 3
      LoginGraceTime 30


{{ if .w.enableFail2ban }}  - path: /etc/fail2ban/jail.d/catalyst-sshd.local
    content: |
      [sshd]
      enabled = true
      port = ssh
      filter = sshd
      maxretry = 5
      findtime = 10m
      bantime = 1h
      backend = systemd
{{ end }}
  - path: /etc/rancher/k3s/registries.yaml
    permissions: '0600'
    content: |
      {{ .registries }}

  - path: /var/lib/catalyst/variables.env
    permissions: '0600'
    content: |
      ORIGIN_REGISTRY_SCHEME={{ .w.originRegistryScheme }}
      ORIGIN_REGISTRY_HOST={{ .w.originRegistryHost }}
      REGISTRY_PATH_NODE_ARTIFACTS={{ .w.registryPathNodeArtifacts }}

  - path: /var/lib/catalyst/oci_fetch
    permissions: '0700'
    content: |
      #!/bin/sh
      NODE_ARTIFACT_FALLBACK=true
      v() { sed -n "s/^$1=//p" /var/lib/catalyst/variables.env; }
      h=$(v ORIGIN_REGISTRY_HOST) r=$(v REGISTRY_PATH_NODE_ARTIFACTS)/$1 o=$3.oci s= t=
      u=$(v ORIGIN_REGISTRY_SCHEME)://$h/v2/$r
      trap 'rm -f $o $o.h' 0
      c="curl -sS --connect-timeout 10 -m 300"
      m="Accept: application/vnd.oci.image.manifest.v1+json"
      if [ -n "$h" ]; then
        s=$($c -o $o -D $o.h -w '%{http_code}' -H "$m" $u/manifests/$2)
        if [ "$s" = 401 ]; then
          t=$($c -f "$(tr -d '\r' < $o.h | sed -n 's/.*realm="\([^"]*\)",service="\([^"]*\)".*/\1?service=\2/p')&scope=repository:$r:pull" | jq -r .token)
          s=$($c -o $o -w '%{http_code}' -H "$m" -H "Authorization: Bearer $t" $u/manifests/$2)
        fi
      fi
      if [ "$s" = 200 ]; then
        d=$(jq -r '.layers[0].digest' $o)
        $c -fL -o $o ${t:+-H "Authorization: Bearer $t"} $u/blobs/$d && [ "sha256:$(sha256sum $o | cut -d' ' -f1)" = "$d" ] && mv $o $3 && exit
        echo "oci_fetch: $1:$2: bad layer $d" >&2
        false
      else
        echo "oci_fetch: $1:$2 not at the origin ($s), fallback $NODE_ARTIFACT_FALLBACK: $4" >&2
        [ "$NODE_ARTIFACT_FALLBACK" = true ] && curl -fsSL --max-time 60 $4 -o $3
      fi

runcmd:
  - swapoff -a
  - sed -i '/swap/d' /etc/fstab
  - update-alternatives --set iptables /usr/sbin/iptables-legacy || true
  - update-alternatives --set ip6tables /usr/sbin/ip6tables-legacy || true
  - systemctl reload ssh || systemctl reload sshd || true
{{ if .w.enableFail2ban }}  - systemctl enable --now fail2ban
{{ end }}  - |
    if systemctl is-active systemd-resolved; then
     d=/etc/systemd/resolved.conf.d;mkdir -p $d;printf '[Resolve]\nDNSStubListener=no' >$d/90-no-stub.conf
     u=/run/systemd/resolve/resolv.conf;r=/etc/resolv.conf;rm $r;grep ^n $u>$r||ln -sf $u $r
     systemctl restart systemd-resolved
     echo "[resolver] stub off: $(grep -c ^nameserver /etc/resolv.conf) servers"
    else echo "[resolver] systemd-resolved not active: unchanged"; fi

  - |
    PRIMARY_NIC=$(ip -br link | awk '$1 == "eth0" {print $1; exit}')
    echo "[private-nic] waiting for private NIC to reach the CP {{ .cpPrivateIP }}..."
    for i in $(seq 1 60); do
     if ip -4 route get {{ .cpPrivateIP }} 2>/dev/null | grep -qE "dev (eth|en|ens|enp)"; then
      SRC=$(ip -4 route get {{ .cpPrivateIP }} | awk '/src/ {for(i=1;i<=NF;i++) if($i=="src") print $(i+1)}')
      echo "[private-nic] route to {{ .cpPrivateIP }} is up via src ${SRC} (iter ${i})"
      break
     fi
     EXTRA=$(ip -br link | awk -v primary="${PRIMARY_NIC}" '$1 != "lo" && $1 != primary && $1 !~ /^(docker|veth|tun|wg|cni|flannel|cilium)/ {print $1; exit}')
     if [ -n "${EXTRA}" ] && ! grep -q "${EXTRA}:" /etc/netplan/*.yaml 2>/dev/null; then
      echo "[private-nic] generating netplan stanza for ${EXTRA}"
      cat >/etc/netplan/60-private-network.yaml <<NETPLAN
    network:
      version: 2
      ethernets:
        ${EXTRA}:
          dhcp4: true
          dhcp4-overrides:
            use-dns: false
            use-routes: false
    NETPLAN
      chmod 0600 /etc/netplan/60-private-network.yaml
      netplan apply || true
     fi
     sleep 2
    done
    if ! ip -4 route get {{ .cpPrivateIP }} 2>/dev/null | grep -qE "dev (eth|en|ens|enp)"; then
     echo "[private-nic] FATAL: no route to CP {{ .cpPrivateIP }} after 120s; k3s agent join will fail" >&2
     ip -br addr >&2
     exit 1
    fi

  - |
    for i in 1 2 3 4 5; do
      sh /var/lib/catalyst/oci_fetch k3s-install {{ .w.k3sVersion | replace "+" "-" }} /var/lib/catalyst/k3s-install.sh https://get.k3s.io && break
      sleep 10
    done
  - 'INSTALL_K3S_VERSION={{ .w.k3sVersion }} K3S_URL=https://{{ .cpPrivateIP }}:6443 K3S_TOKEN={{ .k3sToken }} INSTALL_K3S_EXEC="agent --disable-default-registry-endpoint --kubelet-arg=max-pods=220 --kubelet-arg=image-gc-high-threshold=70 --kubelet-arg=image-gc-low-threshold=60 --kubelet-arg=minimum-image-ttl-duration=2h --node-label catalyst.openova.io/role=worker{{ if .podCertGates }} --kubelet-arg=feature-gates=ClusterTrustBundle=true,ClusterTrustBundleProjection=true,PodCertificateRequest=true{{ end }}" sh /var/lib/catalyst/k3s-install.sh'
  - mkdir -p /var/lib/catalyst
  - touch /var/lib/catalyst/cloud-init-complete
final_message: "Catalyst worker bootstrap complete after $UPTIME seconds"
{{ end -}}
