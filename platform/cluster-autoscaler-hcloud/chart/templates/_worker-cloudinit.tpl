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
                    when workerNeedsRobot says so; on an independent
                    Sovereign the password of its own registry's login
  pullUser          the user of that login, empty while sovereignConsume is
                    origin
*/}}

{{/*
jsonObject: a value that holds a JSON object, as JSON for fromJson. The kit
writes it as a string, and Flux substitutes the text kustomize built, which
holds no quotes: the object reaches the chart as a map. Both are taken; nothing
is {}, and a text that is no JSON object fails the render.
*/}}
{{- define "bp-cluster-autoscaler-hcloud.jsonObject" -}}
{{- if kindIs "map" . -}}{{- toJson . -}}
{{- else if not . -}}{}
{{- else -}}
  {{- $o := fromJson (toString .) -}}
  {{- if hasKey $o "Error" -}}{{- fail (printf "bp-cluster-autoscaler-hcloud: %q is not a JSON object: %v" (toString .) $o.Error) -}}{{- end -}}
  {{- toJson $o -}}
{{- end -}}
{{- end -}}

{{/*
workerRegistries: /etc/rancher/k3s/registries.yaml as one line of JSON, the
rule of contract C5 (Go form: upstream.Variables.RegistriesYAML; tofu form:
local.registry_mirror_yaml_hetzner). Each proxy name lists (while
sovereignConsume is origin) its origin, then this region's registry, which runs
only once its Blueprint is installed (SOV-654), with a rewrite
to its project path when that is not empty; then LOCAL_REGISTRY_HOST, then
ORIGIN_REGISTRY_HOST (while origin, unless it is a proxy name), then "*".
toJson sorts the keys as tofu jsonencode does.
*/}}
{{- define "bp-cluster-autoscaler-hcloud.workerRegistries" -}}
{{- $w := .w -}}
{{- $local := printf "https://%s" $w.localRegistryHost -}}
{{- $originOn := eq (toString $w.sovereignConsume) "origin" -}}
{{- $projects := include "bp-cluster-autoscaler-hcloud.jsonObject" $w.registryProxyProjectsJson | fromJson -}}
{{- $endpoints := include "bp-cluster-autoscaler-hcloud.jsonObject" $w.originProxyEndpointsJson | fromJson -}}
{{- $originHost := printf "%s://%s" $w.originRegistryScheme $w.originRegistryHost -}}
{{- $mirrors := dict -}}
{{- $hosts := list -}}
{{- range $n, $p := $projects -}}
  {{- $o := default $originHost (toString (get $endpoints $n)) -}}
  {{- $ep := list $local -}}
  {{- if $originOn -}}{{- $ep = list $o $local -}}{{- end -}}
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
  {{- $_ := set $mirrors (toString $w.originRegistryHost) (dict "endpoint" (list $originHost $local)) -}}
{{- end -}}
{{- $_ := set $mirrors "*" (dict "endpoint" (list $local)) -}}
{{- $configs := dict -}}
{{- range $h := uniq $hosts -}}
  {{- $_ := set $configs $h (dict "auth" (dict "username" "robot$openova-bot" "password" $.harborRobotToken)) -}}
{{- end -}}
{{- if and (not $originOn) .pullUser -}}
  {{- $_ := set $configs (toString $w.localRegistryHost) (dict "auth" (dict "username" .pullUser "password" .harborRobotToken)) -}}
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
{{- if eq (toString .sovereignConsume) "origin" -}}
  {{- range $n, $p := include "bp-cluster-autoscaler-hcloud.jsonObject" .registryProxyProjectsJson | fromJson -}}
    {{- if ne (toString $p) "" -}}{{- $need = true -}}{{- end -}}
  {{- end -}}
{{- end -}}
{{- if $need -}}true{{- end -}}
{{- end -}}

{{/*
ownLoginServes: "true" when the region's own pull login is one of the registry
a new worker asks: the Sovereign has one registry for all its regions.
*/}}
{{- define "bp-cluster-autoscaler-hcloud.ownLoginServes" -}}
{{- if ne (toString .registryPerRegion) "true" -}}true{{- end -}}
{{- end -}}

{{/*
workerCloudInitB64: the base64 of the worker cloud-init, from a dict:
  w      the values clusterAutoscalerHcloud.workerCloudInit
  join   the Secret catalyst-infra/k3s-join as lookup returns it
  robot  the Secret flux-system/harbor-robot-token as lookup returns it
         (read only when workerNeedsRobot says so)
  pull   the Secret flux-system/ghcr-pull as lookup returns it (read only when
         sovereignConsume is local): the Sovereign's pull login, of which the
         worker's registry file takes the entry of localRegistryHost
  login  base64 of "user:password" of the registry the worker asks (the value
         workerRegistryLogin); when it is there, pull is not read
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
{{- $user := "" -}}
{{- if ne (toString $w.sovereignConsume) "origin" -}}
  {{- $config := index ((.pull | default dict).data | default dict) ".dockerconfigjson" | default "" | b64dec | default "{}" | fromJson -}}
  {{- $login := index ($config.auths | default dict) (toString $w.localRegistryHost) | default dict -}}
  {{- if .login -}}{{- $login = dict "auth" .login -}}{{- end -}}
  {{- $user = $login.username | default "" -}}
  {{- $robot = $login.password | default "" -}}
  {{- if and $login.auth (not (and $user $robot)) -}}
    {{- $pair := splitn ":" 2 (b64dec $login.auth) -}}
    {{- $user = $pair._0 | default "" -}}
    {{- $robot = $pair._1 | default "" -}}
  {{- end -}}
  {{- if not (and (trim $user) (trim $robot)) -}}
    {{- fail "bp-cluster-autoscaler-hcloud: Secret flux-system/ghcr-pull holds no login of the Sovereign's own registry, or a region with its own registry has no key registry-login in flux-system/cloud-credentials yet; a worker of an independent Sovereign is never rendered without one" -}}
  {{- end -}}
{{- end -}}
{{- include "bp-cluster-autoscaler-hcloud.workerCloudInitFrom" (dict "w" $w "k3sToken" $k3sToken "harborRobotToken" $robot "pullUser" $user) | b64enc -}}
{{- end -}}

{{- define "bp-cluster-autoscaler-hcloud.workerCloudInitFrom" -}}
{{- $w := .w -}}
{{- $minor := 0 -}}
{{- $parts := splitList "." (toString $w.k3sVersion) -}}
{{- if gt (len $parts) 1 -}}{{- $minor = atoi (index $parts 1) -}}{{- end -}}
{{- $c := dict "w" $w "k3sToken" .k3sToken "cpPrivateIP" (default "10.0.1.2" $w.cpPrivateIP) "podCertGates" (ge $minor 35) "originOn" (eq (toString $w.sovereignConsume) "origin") "registries" (include "bp-cluster-autoscaler-hcloud.workerRegistries" .) -}}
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

runcmd:
  - swapoff -a
  - sed -i '/swap/d' /etc/fstab
  - for i in iptables ip6tables;do update-alternatives --set $i /usr/sbin/$i-legacy||true;done
  - systemctl reload ssh || systemctl reload sshd || true
{{ if .w.enableFail2ban }}  - systemctl enable --now fail2ban
{{ end }}  - |
    if systemctl is-active systemd-resolved; then
     d=/etc/systemd/resolved.conf.d;mkdir -p $d;printf '[Resolve]\nDNSStubListener=no' >$d/90-no-stub.conf
     u=/run/systemd/resolve/resolv.conf;r=/etc/resolv.conf;rm $r;grep ^n $u>$r||ln -sf $u $r
     systemctl restart systemd-resolved
     echo "[resolver] stub off: $(grep -c ^nameserver /etc/resolv.conf) servers"
    fi

  - |
    C={{ .cpPrivateIP }}
    up() { ip -4 route get $C 2>/dev/null|grep -qE 'dev (eth|en)'; }
    for i in $(seq 60); do
     up&&break
     E=$(ip -br link|awk '$1!~/^(lo$|eth0$|docker|veth|tun|wg|cni|flannel|cilium)/{print $1;exit}')
     if [ "$E" ]&&! grep -sq "$E:" /etc/netplan/*.yaml; then
      echo "[private-nic] netplan for $E"
      n=/etc/netplan/60-private-network.yaml
      echo "network: {version: 2, ethernets: {$E: {dhcp4: true, dhcp4-overrides: {use-dns: false, use-routes: false}}}}">$n
      chmod 0600 $n
      netplan apply||true
     fi
     sleep 2
    done
    up||{ echo "[private-nic] FATAL: no route to CP $C after 120s">&2;ip -br addr>&2;exit 1;}

  - mkdir -p /var/lib/catalyst
  - |
    cd /var/lib/catalyst
{{- if .originOn }}
    r={{ .w.registryPathNodeArtifacts }}/k3s-install t={{ .w.k3sVersion | replace "+" "-" }}
    u={{ .originOn | ternary .w.originRegistryScheme "https" }}://{{ .originOn | ternary .w.originRegistryHost .w.localRegistryHost }}/v2/$r
    g() { curl -sSL --connect-timeout 10 -m 300 -H @k3s.auth "$@"; }
    :>k3s.auth
    a=$(g -I $u/manifests/$t|sed -n 's/.*realm="\([^"]*\)",service="\([^"]*\)".*/\1?service=\2/p')||:
    [ -z "$a" ]||printf 'Authorization: Bearer %s' "$(g "$a&scope=repository:$r:pull"|sed -n 's/.*"token": *"\([^"]*\).*/\1/p')">k3s.auth
    d=$(g -fH 'Accept: application/vnd.oci.image.manifest.v1+json' $u/manifests/$t|grep -o 'sha256:[0-9a-f]*'|tail -c65)||:
    g -fo k3s.sh $u/blobs/sha256:$d&&echo "$d  k3s.sh"|sha256sum -c||{
     echo "oci_fetch: k3s-install:$t not at the origin ($d), fallback get.k3s.io">&2;curl -fsSLm60 https://get.k3s.io -o k3s.sh||rm -f k3s.sh
    };rm k3s.auth
{{- else }}
    h={{ .w.localRegistryHost }} a= r={{ .w.registryPathNodeArtifacts }} t={{ .w.k3sVersion | replace "+" "-" }}
    g() { sed -n 's/.*"password":"\([^"]*\)","username":"\([^"]*\)".*/user = "\2:\1"/p' /etc/rancher/k3s/registries.yaml|curl -fsSLK- --connect-timeout 10 -m 600 "$@"; }
    f() {
     d=$(g -H 'Accept: application/vnd.oci.image.manifest.v1+json' https://$h/v2/$r/$1/manifests/$t|grep -o 'sha256:[0-9a-f]*'|tail -c65)
     [ "$d" ]&&g -o $2.new https://$h/v2/$r/$1/blobs/sha256:$d&&echo "$d  $2.new"|sha256sum -c&&mv $2.new $2
    }
    until f k3s-install k3s.sh&&f k3s /usr/local/bin/k3s; do
     echo "own registry $h does not give k3s $t, next try in 15s"
     if [ "$a" ]; then grep -q " $h$" /etc/hosts&&sed -i "/ $h$/d" /etc/hosts||echo "$a $h">>/etc/hosts; fi
     sleep 15
    done
    chmod 755 /usr/local/bin/k3s
{{- end }}
  - '{{ if not .originOn }}INSTALL_K3S_SKIP_DOWNLOAD=true {{ end }}INSTALL_K3S_VERSION={{ .w.k3sVersion }} K3S_URL=https://{{ .cpPrivateIP }}:6443 K3S_TOKEN={{ .k3sToken }} INSTALL_K3S_EXEC="agent --disable-default-registry-endpoint --kubelet-arg=max-pods=220 --kubelet-arg=image-gc-high-threshold=70 --kubelet-arg=image-gc-low-threshold=60 --kubelet-arg=minimum-image-ttl-duration=2h --node-label catalyst.openova.io/role=worker{{ if .podCertGates }} --kubelet-arg=feature-gates=ClusterTrustBundle=true,ClusterTrustBundleProjection=true,PodCertificateRequest=true{{ end }}" sh k3s.sh'
  - touch /var/lib/catalyst/cloud-init-complete
final_message: "Catalyst worker bootstrap complete after $UPTIME seconds"
{{ end -}}
