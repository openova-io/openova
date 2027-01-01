{{/*
Expand the name of the chart.
*/}}
{{- define "bp-self-sovereign-cutover.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
Common labels — applied to every resource emitted by this chart.

Why these label keys are load-bearing
─────────────────────────────────────
The catalyst-api cutover endpoint (issue #792, products/catalyst/bootstrap/api/
internal/handler/cutover.go) discovers step ConfigMaps via:

    app.kubernetes.io/part-of=self-sovereign-cutover
    app.kubernetes.io/component=cutover-step

…and resolves order/mode/daemonsetRef via:

    bp.openova.io/cutover-order        integer 1..N
    bp.openova.io/cutover-mode         "job" | "daemonset-wait"
    bp.openova.io/cutover-daemonset    DaemonSet name (mode=daemonset-wait only)

Those labels are EMITTED PER-STEP-TEMPLATE because each step's order /
mode / daemonsetRef differ. The helpers below provide ONLY the common
ones; per-step templates inline their own.
*/}}
{{- define "bp-self-sovereign-cutover.labels" -}}
app.kubernetes.io/name: {{ include "bp-self-sovereign-cutover.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/part-of: self-sovereign-cutover
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | quote }}
catalyst.openova.io/blueprint: bp-self-sovereign-cutover
catalyst.openova.io/sovereign-fqdn: {{ .Values.sovereign.fqdn | quote }}
{{- end -}}

{{/*
Image reference helper. Routes through .Values.global.imageRegistry IF
set AND the caller passes `cutoverPhase: post`. Step 1 (harbor-prewarm)
and the registry-pivot DaemonSet MUST use
upstream-public images (cutoverPhase: pre) because they run BEFORE
registries.yaml v2 takes effect on the node containerd. The post-pivot
steps (upstream-flip, egress-block-test) declare cutoverPhase: post so
they pull from local Harbor when the operator overlay sets
global.imageRegistry.

Inputs (dict): .repository .tag .cutoverPhase (pre|post) .Values
*/}}
{{- define "bp-self-sovereign-cutover.image" -}}
{{- $repo := .repository -}}
{{- $tag := .tag -}}
{{- $registry := "" -}}
{{- if and (eq .cutoverPhase "post") .Values.global.imageRegistry -}}
{{- $registry = printf "%s/" .Values.global.imageRegistry -}}
{{- end -}}
{{- printf "%s%s:%s" $registry $repo $tag -}}
{{- end -}}

{{/*
ServiceAccount name — every step Job (stamped by catalyst-api from the
PodSpec ConfigMaps in this chart) uses the same SA so RBAC is single-source.
The registry-pivot DaemonSet does not: it runs on every node for ever, so it
has an account of its own (registryPivotServiceAccountName below).
*/}}
{{- define "bp-self-sovereign-cutover.serviceAccountName" -}}
{{- printf "%s-runner" (include "bp-self-sovereign-cutover.name" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
The account of the registry-pivot DaemonSet of the primary region, with only
the rights of templates/04-registry-pivot-rbac.yaml. In a follower region the
same DaemonSet runs under the account cutover-follower-registry-pivot applies.
*/}}
{{- define "bp-self-sovereign-cutover.registryPivotServiceAccountName" -}}
{{- printf "%s-registry-pivot" (include "bp-self-sovereign-cutover.name" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
A second exception: step 05 (upstream-flip) runs under its own ServiceAccount
with only the rights of templates/05-upstream-flip-rbac.yaml (SOV-240).
*/}}
{{- define "bp-self-sovereign-cutover.upstreamFlipServiceAccountName" -}}
{{- printf "%s-upstream-flip" (include "bp-self-sovereign-cutover.name" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
── #4975 offline-mirror coverage map (single source of truth) ───────────────
The bare host of the LOCAL Sovereign Harbor (registry.<fqdn>), derived from
sovereign.harborPublicURL. Every step resolves the local registry from THIS
one helper so "which host is local" is never hardcoded per-step (the
"harbor." vs "registry." drift that made the proof exclude the mothership
tether and needlessly roll local refs).
*/}}
{{- define "bp-self-sovereign-cutover.localRegistryHost" -}}
{{- .Values.sovereign.harborPublicURL | trimPrefix "https://" | trimPrefix "http://" | trimSuffix "/" -}}
{{- end -}}

{{/*
The bare host of the MOTHERSHIP Harbor (harbor.openova.io), derived from
upstream.mothershipHarborURL. Post-cutover this host is a tether: its
`harbor.openova.io/proxy-<x>/PATH` refs host-swap to
`registry.<fqdn>/proxy-<x>/PATH` (path preserved).
*/}}
{{- define "bp-self-sovereign-cutover.mothershipHost" -}}
{{- .Values.upstream.mothershipHarborURL | trimPrefix "https://" | trimPrefix "http://" | trimSuffix "/" -}}
{{- end -}}

{{/*
The host→local-Harbor-project coverage map, rendered as a single-line,
env-safe, space-separated list of `host:project` tokens (empty project =
host-swap/path-preserve, used for the mothership host whose path already
carries the proxy-<x> project segment). Consumed VERBATIM by step 2
(registry-pivot: the containerd certs.d rewrite target) and step 4
(egress-block-test: the pre-hold roll-set) so both derive identical local
paths from one declaration.
*/}}
{{- define "bp-self-sovereign-cutover.hostProjectMapInline" -}}
{{- $pairs := list -}}
{{- $hosts := list -}}
{{- range .Values.offlineMirror.hostProjects -}}
{{- $pairs = append $pairs (printf "%s:%s" .host (.project | default "")) -}}
{{- $hosts = append $hosts .host -}}
{{- end -}}
{{- /*
   #5026 (Refs #5010 #4977): the mothership host is a tether (mothershipHost
   above). offlineMirror.hostProjects carries it, but an operator overlay that
   rewrites the list could drop it, so it is guaranteed here, for both steps
   that read the map. */ -}}
{{- $mo := (include "bp-self-sovereign-cutover.mothershipHost" .) -}}
{{- if and $mo (not (has $mo $hosts)) -}}
{{- $pairs = append $pairs (printf "%s:" $mo) -}}
{{- end -}}
{{- /*
   The Sovereign's own Harbor answers on BOTH registry.<fqdn> and
   harbor.<fqdn>. Workloads pivoted onto harbor.<fqdn> (vcluster control
   planes, sso-bridge) are local, but the proof counted them UNMAPPED and the
   sovereignty proof failed on hw307 (2026-11-06). Treat harbor.<fqdn> as a
   host-swap/path-preserve alias of the local registry. */ -}}
{{- $alias := include "bp-self-sovereign-cutover.localRegistryAliasesInline" . -}}
{{- if and $alias (not (has $alias $hosts)) -}}
{{- $pairs = append $pairs (printf "%s:" $alias) -}}
{{- end -}}
{{- join " " $pairs -}}
{{- end -}}

{{/*
The other name of the local registry: harbor.<fqdn>, onto which references
have been pivoted. The coverage map above reads this one declaration.
*/}}
{{- define "bp-self-sovereign-cutover.localRegistryAliasesInline" -}}
{{- $fq := .Values.sovereign.fqdn | default "" -}}
{{- if and $fq (ne $fq "example.local") -}}{{- printf "harbor.%s" $fq -}}{{- end -}}
{{- end -}}

{{/*
Hosts EXCLUDED from the roll-set (handled elsewhere / un-mirrorable):
xpkg.upbound.io is pulled by the Crossplane package manager, which bypasses
containerd. Space-separated, env-safe.
*/}}
{{- define "bp-self-sovereign-cutover.excludedHostsInline" -}}
{{- .Values.offlineMirror.excludedHosts | default (list) | join " " -}}
{{- end -}}

{{/*
Image-path substrings EXCLUDED from the egress-block-test roll-set
(rancher/k3s = per-Org vcluster distro, un-mirrorable on the host plane).
Space-separated.
*/}}
{{- define "bp-self-sovereign-cutover.excludedSubstringsInline" -}}
{{- .Values.offlineMirror.excludedImageSubstrings | default (list) | join " " -}}
{{- end -}}

{{/*
curl_no_answer <curl exit code> names a curl that ended without an HTTP answer; the registry's
readiness probes (harbor-prewarm in both regions) count it as one not-ready probe, not a pod's end.
*/}}
{{- define "bp-self-sovereign-cutover.curlNoAnswer" -}}
curl_no_answer() {
  case "$1" in
    6) echo "could not resolve host, curl exit 6" ;;
    7) echo "could not connect, curl exit 7" ;;
    28) echo "timed out, curl exit 28" ;;
    35) echo "TLS not ready, curl exit 35" ;;
    *) echo "no HTTP answer, curl exit $1" ;;
  esac
}
{{- end -}}

{{/* SOV-343 — the settings tofuProviders of values.yaml, the environment of step 4 (egress-block-test). */}}
{{- define "bp-self-sovereign-cutover.tofuProvidersEnv" -}}
- name: TOFU_NAMESPACE
  value: {{ .Values.tofuProviders.namespace | quote }}
- name: TOFU_CLI_CM
  value: {{ .Values.tofuProviders.cliConfigMapName | quote }}
{{- end -}}

{{/*
The readiness probes of step 03 and of a follower's pre-warm Job: ready only
when this pod resolves registry.<fqdn>, and to nothing but the addresses the
pin stands for (#7900: the public path answers 401 too). The argument is the
shell variable that holds them, separated by spaces; empty = the pin is off.
*/}}
{{- define "bp-self-sovereign-cutover.pinServed" -}}
if [ -n "${{ "{" }}{{ . }}:-}" ]; then
  _pr_got=$(getent ahostsv4 "${HARBOR_HOST}" 2>/dev/null | awk '{print $1}' | sort -u || true)
  [ -n "${_pr_got}" ] || _pr_code="pin-not-served"
  for _pr_a in ${_pr_got}; do
    case " ${{ "{" }}{{ . }}} " in *" ${_pr_a} "*) : ;; *) _pr_code="pin-not-served" ;; esac
  done
fi
{{- end -}}

{{/*
A pod whose readiness probe proves the registry's name: it prefers a node that
does not carry the gateway, because an address that answers only on a gateway
node (the ClusterIP of a host-network gateway) looks right from there.
Preferred, not required: a single-node installation has no other node.
*/}}
{{- define "bp-self-sovereign-cutover.awayFromGateway" -}}
affinity:
  nodeAffinity:
    preferredDuringSchedulingIgnoredDuringExecution:
      - weight: 100
        preference:
          matchExpressions:
            - {key: catalyst.openova.io/node-role, operator: NotIn, values: [edge]}
{{- end -}}

{{/* jsonText: a value as text. JSON that the kit writes as a string arrives as an object, because Flux substitutes text without quotes. */}}
{{- define "bp-self-sovereign-cutover.jsonText" -}}
{{- if kindIs "string" . -}}{{- . -}}{{- else if not (kindIs "invalid" .) -}}{{- toJson . -}}{{- end -}}
{{- end -}}

{{/*
closureCopyArgs: the two logins of a copy as files under /tmp (umask 077, never
printed) and the arguments of `sovereign-ops closure-copy` that step 03 and the
follower's copy share. The context is the shell word of the version.
*/}}
{{- define "bp-self-sovereign-cutover.closureCopyArgs" -}}
set -- --from "${ORIGIN_REGISTRY_HOST}" --from-scheme "${ORIGIN_REGISTRY_SCHEME}" --to "${HARBOR_HOST}" --to-scheme "${LOCAL_REGISTRY_SCHEME}" \
  --release-path "${REGISTRY_PATH_RELEASE}" --auth-file /tmp/auth.json --to-login-dir /tmp/login --version "{{ . }}"
if [ -n "${RELEASE_CANDIDATE}" ]; then set -- "$@" --candidate "${RELEASE_CANDIDATE}" --candidate-kit "${RELEASE_CANDIDATE_KIT}"; fi
if [ -n "${REGISTRY_PROXY_PROJECTS_JSON}" ]; then set -- "$@" --proxy-projects "${REGISTRY_PROXY_PROJECTS_JSON}" --xpkg-path "${REGISTRY_PATH_XPKG}"; fi
if [ -n "${RELEASE_CAPABILITIES:-}" ]; then set -- "$@" --capabilities "${RELEASE_CAPABILITIES}"; fi
if [ -n "${ORIGIN_REGISTRY_CA_B64}" ]; then printf '%s' "${ORIGIN_REGISTRY_CA_B64}" | base64 -d > /tmp/origin-ca.pem; set -- "$@" --from-ca /tmp/origin-ca.pem; fi
if [ -n "${LOCAL_REGISTRY_CA_B64}" ]; then printf '%s' "${LOCAL_REGISTRY_CA_B64}" | base64 -d > /tmp/to-ca.pem; set -- "$@" --to-ca /tmp/to-ca.pem; fi
umask 077
mkdir -p /tmp/login
printf '%s' "${dc_decoded}" > /tmp/auth.json
printf '%s' "${HARBOR_USERNAME}" > /tmp/login/username
printf '%s' "${HARBOR_PASSWORD}" > /tmp/login/password
{{- end -}}

{{/*
closureCopyEnv: where sovereign-ops closure-copy reads and writes, one env entry per
key of closureCopy (values.yaml), the same for step 03 and the follower's copy.
Not here: candidateKit, which depends on the region's cloud.
*/}}
{{- define "bp-self-sovereign-cutover.closureCopyEnv" -}}
{{- range $name, $key := dict "ORIGIN_REGISTRY_HOST" "originHost" "ORIGIN_REGISTRY_SCHEME" "originScheme" "ORIGIN_REGISTRY_CA_B64" "originCAB64"
      "LOCAL_REGISTRY_SCHEME" "toScheme" "LOCAL_REGISTRY_CA_B64" "toCAB64" "REGISTRY_PATH_RELEASE" "releasePath" "REGISTRY_PATH_XPKG" "xpkgPath"
      "REGISTRY_PROXY_PROJECTS_JSON" "proxyProjectsJSON" "RELEASE_CAPABILITIES" "capabilities" }}
- name: {{ $name }}
  value: {{ include "bp-self-sovereign-cutover.jsonText" (index $.Values.closureCopy $key) | quote }}
{{- end }}
{{- end -}}
