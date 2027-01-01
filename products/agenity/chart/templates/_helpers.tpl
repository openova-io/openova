{{/* chart name */}}
{{- define "agenity.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/* fully-qualified name */}}
{{- define "agenity.fullname" -}}
{{- $name := default .Chart.Name .Values.nameOverride -}}
{{- if contains $name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{/* common labels */}}
{{- define "agenity.labels" -}}
app.kubernetes.io/name: {{ include "agenity.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
catalyst.openova.io/blueprint: bp-agenity
{{- end -}}

{{/* selector labels */}}
{{- define "agenity.selectorLabels" -}}
app.kubernetes.io/name: {{ include "agenity.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- /*
agenity.imageRef — one image reference, for every image of this chart. Given
root, repository (registry host first) and tag. global.imageRegistry, when set,
takes the place of the registry host. The path stays, but for ghcr.io: a
Sovereign's registry holds openova-io/openova/* at its own path and every other
image of ghcr.io, the workspace's too, under proxy-ghcr/ (the rule of the nodes
and of the release, hostedRewrites in sovereign-ops).
*/ -}}
{{- define "agenity.imageRef" -}}
{{- $repository := .repository -}}
{{- with (.root.Values.global).imageRegistry -}}
{{- $path := join "/" (rest (splitList "/" $repository)) -}}
{{- if and (hasPrefix "ghcr.io/" $repository) (not (hasPrefix "openova-io/openova/" $path)) -}}
{{- $path = printf "proxy-ghcr/%s" $path -}}
{{- end -}}
{{- $repository = printf "%s/%s" (trimSuffix "/" .) $path -}}
{{- end -}}
{{- printf "%s:%s" $repository .tag -}}
{{- end -}}

{{/* image ref */}}
{{- define "agenity.image" -}}
{{- include "agenity.imageRef" (dict "root" . "repository" .Values.image.repository "tag" (default .Chart.AppVersion .Values.image.tag)) -}}
{{- end -}}

{{- /*
agenity.helperSecurityContext — the containers beside the workspace container:
the restricted pod-security level and a read-only root filesystem. They write
into mounted folders only. The uid is the workspace's, which reads their files.
*/ -}}
{{- define "agenity.helperSecurityContext" -}}
runAsUser: 1000
runAsGroup: 1000
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
capabilities:
  drop: ["ALL"]
seccompProfile:
  type: RuntimeDefault
{{- end -}}

{{- /*
agenity.mcpPort — the port of the daemon's MCP server, the agents' tools:
service.mcpPort. service.metricsPort, the earlier name of this key, has no
default any more and wins when an installation still sets it.
*/ -}}
{{- define "agenity.mcpPort" -}}
{{- .Values.service.metricsPort | default .Values.service.mcpPort -}}
{{- end -}}

{{- /*
agenity.gateHostname — the public hostname the oidc-gate companion (and the
chart's own HTTPRoute) owns. The org-gitops emitter passes the per-Org host as
httpRoute.hostnames[0] (agenity.<slug>.<pool>); else derive agenity.<fqdn> from
sovereignFqdn; else "" (fail-closed — Inviolable Principle #4, the gate then
renders nothing). Single source of truth shared by the gate + the suppression
guard so both agree on the host.
*/ -}}
{{- define "agenity.gateHostname" -}}
{{- if .Values.httpRoute.hostnames -}}
{{- /* One empty entry is no host. */ -}}
{{- with index .Values.httpRoute.hostnames 0 -}}
{{- include "agenity.ownHost" (dict "host" . "value" "httpRoute.hostnames") -}}
{{- end -}}
{{- else if .Values.sovereignFqdn -}}
{{- printf "agenity.%s" .Values.sovereignFqdn -}}
{{- end -}}
{{- end -}}

{{- /*
agenity.directHost — the host under which phones and invited Agenities come
straight to this workspace, empty when that is off or there is no host.
*/ -}}
{{- define "agenity.directHost" -}}
{{- if .Values.direct.enabled -}}
{{- include "agenity.gateHostname" . -}}
{{- end -}}
{{- end -}}

{{- /*
agenity.directRule — the rule of the HTTPRoute that sends the three paths of
guests to their own port. It goes past the sign-in gate, and may do that only
because nothing but guests with a key is answered there.
*/ -}}
{{- define "agenity.directRule" -}}
- matches:
    - path:
        type: PathPrefix
        value: /v2/rooms
    - path:
        type: Exact
        value: /phone
    - path:
        type: Exact
        value: /join
  backendRefs:
    - name: {{ include "agenity.fullname" . | quote }}
      port: {{ .Values.direct.port }}
{{- end -}}

{{- /*
agenity.mcpTenantHost — the Organization console host (console.<slug>.<pool>)
the openova MCP forwards as X-Tenant-Host on the org-scoped install path
(#4116). The catalyst-api base URL is the SOVEREIGN host (console.<sov-fqdn>)
which is NOT a registered tenant, so X-Tenant-Host MUST be the Org host or the
install 404s `tenant-not-registered` (#4610). Resolution:
  1. explicit openovaMCP.tenantHost wins;
  2. else derive from the agenity gate host (agenity.<slug>.<pool>): swap the
     leading `agenity` label for `console` → console.<slug>.<pool>;
  3. else empty (the MCP falls back to deriving from the api-URL host).
*/ -}}
{{- define "agenity.mcpTenantHost" -}}
{{- if .Values.openovaMCP.tenantHost -}}
{{- .Values.openovaMCP.tenantHost -}}
{{- else -}}
{{- $host := include "agenity.gateHostname" . -}}
{{- if $host -}}
{{- $rest := "" -}}
{{- if contains "." $host -}}
{{- $rest = (regexReplaceAll "^[^.]+\\." $host "") -}}
{{- printf "console.%s" $rest -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- /*
agenity.gateEnabled — "true" only when the SSO gate is requested AND a hostname
resolves (no host → fail-closed, the gate would render nothing useful). Drives
BOTH templates/oidc-gate.yaml (render the gate) AND templates/httproute.yaml
(suppress the chart's own route so the gate owns the host).
*/ -}}
{{- define "agenity.gateEnabled" -}}
{{- if and .Values.oidcGate.enabled (include "agenity.gateHostname" .) -}}
true
{{- end -}}
{{- end -}}

{{- /*
agenity.gateClientId — the KC client id the gate registers. Explicit
oidcGate.clientId wins (the org-gitops emitter pins agenity-<slug>); else
derive agenity-<firstLabel> from the gate hostname (agenity.<slug>.<pool> →
agenity-<slug>); else "agenity-gate".
*/ -}}
{{- define "agenity.gateClientId" -}}
{{- if .Values.oidcGate.clientId -}}
{{- .Values.oidcGate.clientId -}}
{{- else -}}
{{- $host := include "agenity.gateHostname" . -}}
{{- $labels := splitList "." $host -}}
{{- if gt (len $labels) 1 -}}
{{- printf "agenity-%s" (index $labels 1) -}}
{{- else -}}
agenity-gate
{{- end -}}
{{- end -}}
{{- end -}}

{{- /*
agenity.gateName — the name of the gate's objects and the value of its label
catalyst.openova.io/component, by which the workspace's policy lets the gate
through: oidcGate.name when set, else oidc-gate-<client id>.
*/ -}}
{{- define "agenity.gateName" -}}
{{- .Values.oidcGate.name | default (printf "oidc-gate-%s" (include "agenity.gateClientId" .)) -}}
{{- end -}}

{{- /*
agenity.catalystApiUrl — the catalyst-api base URL the tool server forwards to
and the tool-identity sidecar asks for its bearer at: openovaMCP.catalystApiUrl
when set, else https://console.<sovereignFqdn>. The console host routes /api/
to catalyst-api, both on a Sovereign host and on an Organization host.
*/ -}}
{{- define "agenity.catalystApiUrl" -}}
{{- if .Values.openovaMCP.catalystApiUrl -}}
{{- .Values.openovaMCP.catalystApiUrl -}}
{{- else -}}
{{- printf "https://console.%s" (.Values.sovereignFqdn | default "openova.io") -}}
{{- end -}}
{{- end -}}

{{- /*
agenity.podsName — the program that creates the Pods of agents, and each object
of it but the account (agenity.podsAccount): agentPods.name when set, else
<release>-pods. A Service's name has at most 63 characters.
*/ -}}
{{- define "agenity.podsName" -}}
{{- .Values.agentPods.name | default (printf "%s-pods" (include "agenity.fullname" . | trunc 58 | trimSuffix "-")) -}}
{{- end -}}

{{- /*
agenity.agentPodsUnheld — why the platform does not hold the Pods of agents on
this cluster, empty when it does. Given account (the name of the account that
creates them) and what the cluster has: policy and binding (the admission rule
agent-pods) and fence (the network rule agent-pod-fence of the namespace). A
policy that means another account would let this one create any Pod. The policy
names the account at the end of a user's name, with or without the $ of a
pattern.
*/ -}}
{{- define "agenity.agentPodsUnheld" -}}
{{- $policy := dig "spec" (dict) (.policy | default dict) -}}
{{- $binding := dig "spec" (dict) (.binding | default dict) -}}
{{- if or (ne (dig "failurePolicy" "" $policy) "Fail") (ne (dig "policyName" "" $binding) "agent-pods") (not (has "Deny" (dig "validationActions" (list) $binding))) -}}
the platform's admission rule agent-pods is not on this cluster, or does not refuse
{{- else if not (regexMatch (printf ":%s[$]?'" .account) (toString $policy)) -}}
{{- printf "the platform's admission rule agent-pods does not name the account %s, so it would not hold it: agentPods.spawnerServiceAccount of the platform's policies has to be that name" .account -}}
{{- else if not .fence -}}
the platform's network rule agent-pod-fence is not in this namespace
{{- end -}}
{{- end -}}

{{- /*
agenity.podsAccount — the account that program runs as, the same for every
release: the platform's admission policy agent-pods knows it by this whole name
(agentPods.spawnerServiceAccount of platform/kyverno-policies/chart). A second
release in one namespace is refused by Helm, which finds the account taken.
*/ -}}
{{- define "agenity.podsAccount" -}}
bp-agenity-pods
{{- end -}}

{{- /*
agenity.podsSelectorLabels — the labels that program's Pod is found by. They
are not the workspace's, so no Service and no rule for the workspace means it.
*/ -}}
{{- define "agenity.podsSelectorLabels" -}}
app.kubernetes.io/name: {{ include "agenity.name" . | trunc 58 | trimSuffix "-" }}-pods
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- /*
agenity.anyPod — the first two expressions of a Cilium selector that denies
Pods: every Pod of every cluster of the mesh. Cilium means only its own cluster
when the key of the cluster is not named.
*/ -}}
{{- define "agenity.anyPod" -}}
- key: k8s:io.kubernetes.pod.namespace
  operator: Exists
- key: io.cilium.k8s.policy.cluster
  operator: Exists
{{- end -}}

{{- /*
agenity.gitHost — the Organization's own Git server by its public name,
gitea.<the platform's domain>. The domain is the one the sign-in host has:
oidcGate.issuerHost, else sovereignFqdn. Empty when neither is set.
*/ -}}
{{- define "agenity.gitHost" -}}
{{- with .Values.oidcGate.issuerHost | default .Values.sovereignFqdn -}}
{{- printf "gitea.%s" (lower .) -}}
{{- end -}}
{{- end -}}

{{- /*
agenity.egressNames — the names of the egress rule toFQDNs, one list item each:
networkPolicy.egress.hosts, then .extraHosts, then the host of
agenity.catalystApiUrl while the tool server is on (a name of the cluster's own
DNS is no host outside and gets no item), then, while agents have Pods of their
own, agenity.gitHost. A name that starts with * is a
matchPattern, every other one a matchName. Whatever Cilium would accept and
never match (an address with https://, a port or a path, an IP address) stops
the render: the person who wrote it would only see a call time out.
*/ -}}
{{- define "agenity.egressNames" -}}
{{- $egress := .Values.networkPolicy.egress -}}
{{- $names := concat ($egress.hosts | default list) ($egress.extraHosts | default list) -}}
{{- if .Values.openovaMCP.enabled -}}
{{- $console := lower (urlParse (include "agenity.catalystApiUrl" .)).hostname -}}
{{- if not (regexMatch "(^[^.]*|[.]svc|[.]cluster[.]local)$" $console) -}}
{{- $names = append $names $console -}}
{{- end -}}
{{- end -}}
{{- if .Values.agentPods.enabled -}}
{{- with include "agenity.gitHost" . -}}{{- $names = append $names . -}}{{- end -}}
{{- end -}}
{{- range $name := uniq $names -}}
{{- if not (regexMatch "^([*]{1,2}[.])?([a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?[.])+[a-z]([-a-z0-9]{0,61}[a-z0-9])?$" (toString $name)) -}}
{{- fail (printf "networkPolicy.egress: %q is no host name; write git.example.com, or *.example.com for the names under it, in small letters, without https://, port or path" (toString $name)) -}}
{{- end }}
- {{ ternary "matchPattern" "matchName" (hasPrefix "*" $name) }}: {{ $name | quote }}
{{- end -}}
{{- end -}}

{{- /*
agenity.triedModels — the models that `helm test` asks (sources-answer.yaml), each as
<source>/<model>, with a space between: those of the sources of the installation
that have a key of their own. Empty when there is none, and then there is no test.
*/ -}}
{{- define "agenity.triedModels" -}}
{{- $models := list -}}
{{- range $entry := .Values.register -}}
{{- if and (eq (toString $entry.kind) "provider") $entry.key_file $entry.models -}}
{{- range $entry.models -}}{{- $models = append $models (printf "%s/%s" $entry.id .id) -}}{{- end -}}
{{- end -}}
{{- end -}}
{{- if .Values.keys -}}{{- join " " $models -}}{{- end -}}
{{- end -}}

{{- /*
agenity.toolsDir — the in-memory folder the tool-identity sidecar writes the
tool bearer (bearer) and catalyst-api's signer key set (signers.jwks) into, by
rename. The workspace container mounts it read-only.
*/ -}}
{{- define "agenity.toolsDir" -}}/var/run/agenity-tools{{- end -}}

{{- /*
agenity.organization — the Organization the tool identity is asked for: the
value toolIdentity.organization, else the namespace of the release. An
Organization's namespace is named after its slug and carries the label
openova.io/organization; catalyst-api admits the workspace's account only for
the Organization of that label.
*/ -}}
{{- define "agenity.organization" -}}
{{- .Values.toolIdentity.organization | default .Release.Namespace -}}
{{- end -}}

{{- /*
agenity.actingPerson — the person the workspace's agent acts for: the value
toolIdentity.actingPerson when set, else the owner of the Organization, read
from spec.owners of the Organization object (orgs.openova.io/v1, named by the
slug), the same object catalyst-api reads the person's role from at every issue.
The one-year bearer this replaces was minted for that owner too. Empty when
neither gives a person: the token then carries no acting person, its tier stays
developer and create_application is not offered. Always empty with
toolIdentity.readOnly.
*/ -}}
{{- define "agenity.actingPerson" -}}
{{- if .Values.toolIdentity.readOnly -}}
{{- else if .Values.toolIdentity.actingPerson -}}
{{- .Values.toolIdentity.actingPerson | lower | trim -}}
{{- else if .Capabilities.APIVersions.Has "orgs.openova.io/v1/Organization" -}}
{{- include "agenity.ownerOf" (lookup "orgs.openova.io/v1" "Organization" "" (include "agenity.organization" .)) -}}
{{- end -}}
{{- end -}}

{{- /*
agenity.ownerOf — given an Organization object, the email of the first entry
of spec.owners with role owner, else the first with role admin, in lower case;
empty for no object or no such entry.
*/ -}}
{{- define "agenity.ownerOf" -}}
{{- $owners := list -}}
{{- if . -}}{{- $owners = dig "spec" "owners" (list) . -}}{{- end -}}
{{- $pick := "" -}}
{{- range $role := list "owner" "admin" -}}
{{- range $owners -}}
{{- if and (not $pick) (kindIs "map" .) (eq (lower (toString (.role | default ""))) $role) -}}
{{- $pick = toString (.email | default "") -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- $pick | lower | trim -}}
{{- end -}}

{{- /*
agenity.toolIdentityRequest — the body the sidecar sends to
POST /api/v1/internal/agent-tokens (docs/contracts/model-contract.md section
2.2): the Organization, the agent and tier the default entry of
agentTokens.callers admits for the account agenity, the life, the acting
person when there is one, and the project and the Environment of toolIdentity
when they are set. With toolIdentity.readOnly the tier is viewer and there is
neither. A project or an Environment that is no name stops the render: left
out, a project would be no limit.
*/ -}}
{{- define "agenity.toolIdentityRequest" -}}
{{- $life := int .Values.toolIdentity.ttlSeconds -}}
{{- if or (lt $life 60) (gt $life 3600) -}}
{{- fail (printf "toolIdentity.ttlSeconds is %d: a tool identity lives 60 to 3600 seconds" $life) -}}
{{- end -}}
{{- if not (kindIs "bool" .Values.toolIdentity.readOnly) -}}
{{- fail "toolIdentity.readOnly is true or false: any other word would leave the tools their writes" -}}
{{- end -}}
{{- $environment := .Values.toolIdentity.environment | default "" -}}
{{- if or (not (kindIs "string" $environment)) (and $environment (not (regexMatch "^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$" (toString $environment)))) -}}
{{- fail "toolIdentity.environment is the name of an Environment in quotes, or \"\" for the Organization's default one" -}}
{{- end -}}
{{- $project := .Values.toolIdentity.project -}}
{{- if not (kindIs "string" $project) -}}
{{- fail "toolIdentity.project is the name of a project in quotes, or \"\" for no limit" -}}
{{- end -}}
{{- if and $project (not (regexMatch "^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$" $project)) -}}
{{- fail (printf "toolIdentity.project is %q: a project's name is 1 to 63 small letters, digits and dashes" $project) -}}
{{- end -}}
{{- $body := dict "organization" (include "agenity.organization" .) "agent" .Values.toolIdentity.agent "tier" (ternary "viewer" .Values.toolIdentity.tier (eq .Values.toolIdentity.readOnly true)) "ttlSeconds" $life -}}
{{- $person := include "agenity.actingPerson" . -}}
{{- if $person -}}{{- $_ := set $body "actingPerson" $person -}}{{- end -}}
{{- if and $project (not .Values.toolIdentity.readOnly) -}}{{- $_ := set $body "project" $project -}}{{- end -}}
{{- if and $environment (not .Values.toolIdentity.readOnly) -}}{{- $_ := set $body "environment" $environment -}}{{- end -}}
{{- $body | toJson -}}
{{- end -}}

{{- /*
agenity.toolIdentityEnv — the environment of both tool-identity containers.
*/ -}}
{{- define "agenity.toolIdentityEnv" -}}
- name: AGENITY_API_URL
  value: {{ include "agenity.catalystApiUrl" . | quote }}
- name: AGENITY_TOOL_REQUEST
  value: {{ include "agenity.toolIdentityRequest" . | quote }}
- name: AGENITY_TOOL_LIFE
  value: {{ int .Values.toolIdentity.ttlSeconds | quote }}
- name: AGENITY_TOOLS_DIR
  value: {{ include "agenity.toolsDir" . | quote }}
- name: AGENITY_ACCOUNT_FILE
  value: /var/run/secrets/agenity/token
{{- end -}}

{{- /*
agenity.toolIdentityPass — the function `pass` of both tool-identity
containers. A pass reads catalyst-api's public signer key set (the tool server
verifies the bearer with it), then asks the token route for a bearer with the
projected token of the account, and replaces each file by rename, so a reader
sees the old file or the new one. A failed pass keeps the files it has and
returns 1. The bearer and the account token are never printed. The init
container runs one pass; the sidecar (statefulset.yaml) runs one every third of
the bearer's life, or 30 seconds after a failed pass.
*/ -}}
{{- define "agenity.toolIdentityPass" -}}
set -u
umask 077
d="$AGENITY_TOOLS_DIR"
renew=$((AGENITY_TOOL_LIFE / 3))
pass() {
  if curl -fsS --connect-timeout 5 --max-time 15 -o "$d/.signers.jwks" "$AGENITY_API_URL/api/v1/auth/signers.jwks"; then
    mv -f "$d/.signers.jwks" "$d/signers.jwks"
  else
    echo "[tool-identity] the signer key set could not be read; the tool server keeps the set it has"
  fi
  code=$(curl -sS --connect-timeout 5 --max-time 15 -o "$d/.answer" -w '%{http_code}' -X POST \
    -H "Authorization: Bearer $(cat "$AGENITY_ACCOUNT_FILE")" -H 'Content-Type: application/json' \
    --data "$AGENITY_TOOL_REQUEST" "$AGENITY_API_URL/api/v1/internal/agent-tokens") || code=000
  bearer=""
  if [ "$code" = 200 ]; then
    bearer=$(sed -n 's/.*"token":"\([^"]*\)".*/\1/p' "$d/.answer")
  fi
  if [ -n "$bearer" ]; then
    printf '%s' "$bearer" > "$d/.bearer"
    mv -f "$d/.bearer" "$d/bearer"
    echo "[tool-identity] renewed the tool bearer, valid until $(sed -n 's/.*"expiresAt":"\([^"]*\)".*/\1/p' "$d/.answer"); next pass in ${renew}s"
    rm -f "$d/.answer"
    return 0
  fi
  echo "[tool-identity] the token route answered HTTP $code: $(head -c 300 "$d/.answer" 2>/dev/null)"
  rm -f "$d/.answer"
  return 1
}
{{- end -}}

{{- /*
agenity.mcpServer — the openova tool-server entry of CHEPHERD_EXTRA_MCP_JSON
and of the onboarding file, as JSON. The launcher reads the signer key set the
sidecar wrote into OPENOVA_MCP_RS256_PUBKEY_SET when the tool server starts,
and the running tool server reads the file again at every call, so a renewed
signer key needs no restart;
the bearer reaches the tool server through the bearer-file setting of the
workspace container's environment, read at every call. Only knobs that are no
credential are written here.
*/ -}}
{{- define "agenity.mcpServer" -}}
{{- $env := dict "OPENOVA_MCP_CATALYST_API_URL" (include "agenity.catalystApiUrl" .) "OPENOVA_MCP_CONTEXT" .Values.openovaMCP.context "OPENOVA_MCP_VERIFY" .Values.openovaMCP.verify "OPENOVA_MCP_RS256_PUBKEY_SET_FILE" (printf "%s/signers.jwks" (include "agenity.toolsDir" .)) -}}
{{- $tenantHost := include "agenity.mcpTenantHost" . -}}
{{- if $tenantHost -}}{{- $_ := set $env "OPENOVA_MCP_TENANT_HOST" $tenantHost -}}{{- end -}}
{{- $launch := printf "f=%s/signers.jwks; if [ -s \"$f\" ]; then OPENOVA_MCP_RS256_PUBKEY_SET=$(cat \"$f\"); export OPENOVA_MCP_RS256_PUBKEY_SET; fi; exec %s" (include "agenity.toolsDir" .) .Values.openovaMCP.binaryPath -}}
{{- dict "command" "/bin/sh" "args" (list "-c" $launch) "env" $env | toJson -}}
{{- end -}}

{{- /*
agenity.ownHost: the host of a route of this chart, checked: a host under
`console.` belongs to the console, a wildcard covers hosts that are not this
Application's alone, and a host is written as the Gateway API asks. The API and the
policy route-host-ownership say the same; who owns a host is theirs alone, a chart
does not know the zones.
Argument: dict host <host> value <the value that names it>.
*/ -}}
{{- define "agenity.ownHost" -}}
{{- $h := toString .host | trim | lower -}}
{{- if eq (first (splitList "." (trimPrefix "*." $h))) "console" -}}
{{- fail (printf "%s names %q: a host that begins with \"console.\" belongs to the console and only the platform serves pages there. Choose another first name." .value .host) -}}
{{- end -}}
{{- if hasPrefix "*" $h -}}
{{- fail (printf "%s names %q: a wildcard covers hosts that are not this Application's alone. Name the exact host." .value .host) -}}
{{- end -}}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$" (toString .host)) -}}
{{- fail (printf "%s names %q: a host is written in lower case with letters, digits, dashes and dots, and without a dot at the end." .value .host) -}}
{{- end -}}
{{- .host -}}
{{- end -}}
