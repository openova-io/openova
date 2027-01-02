{{- /*
ping.name: the name of every object of one component. Arguments: root, component.
The longest are the CronJobs, which Kubernetes limits to 52 characters.
*/ -}}
{{- define "ping.name" -}}
{{- $name := printf "%s-%s" .root.Release.Name .component -}}
{{- if gt (len $name) 52 -}}
{{- fail (printf "bp-ping: the name %s is longer than 52 characters; choose a shorter release name" $name) -}}
{{- end -}}
{{- $name -}}
{{- end }}

{{- /* ping.selector: the labels that select one component. Arguments: root, component. */ -}}
{{- define "ping.selector" -}}
app.kubernetes.io/name: bp-ping
app.kubernetes.io/instance: {{ .root.Release.Name | quote }}
app.kubernetes.io/component: {{ .component }}
{{- end }}

{{- /* ping.labels: the labels of every object. Arguments: root, component. */ -}}
{{- define "ping.labels" -}}
{{ include "ping.selector" . }}
app.kubernetes.io/managed-by: {{ .root.Release.Service }}
catalyst.openova.io/blueprint: bp-ping
{{- end }}

{{- /* ping.podLabels: the labels of every pod. Arguments: root, component. */ -}}
{{- define "ping.podLabels" -}}
{{ include "ping.selector" . }}
catalyst.openova.io/blueprint: bp-ping
{{- /* The platform's admission policy asks for it: the pod is under Cilium's network rules. */}}
policy.cilium.io/enforced: "true"
{{- end }}

{{- /*
ping.contracts: the aliases products/ping/blueprint.yaml requires, all of capability postgres v1,
with the keys of the contract in the order of platform/_capabilities/postgres.yaml;
chart/tests/render.sh compares them with that file.
*/ -}}
{{- define "ping.contracts" -}}
{{- $keys := list "type" "provider" "host" "port" "database" "username" "password" "sslmode" "ca.crt" -}}
{{- toJson (dict "aliases" (list "ledger" "offramp" "transfer" "usersvc") "keys" $keys) -}}
{{- end }}

{{- /*
ping.bindings: the checked bindings as a JSON map of alias to path, empty when .Values.bindings is
empty: then only the ServiceAccounts and the network fence render. Once anything is bound, all four
aliases must be, each with its contract, a path in this namespace's shared tier and the mount path
/bindings/<alias>. The name in the path is the alias, or the alias behind the name of the release:
products that share a namespace share that tier, so there each must use names of its own. The render
fails on anything else.
Argument: the root.
*/ -}}
{{- define "ping.bindings" -}}
{{- $contracts := include "ping.contracts" . | fromJson -}}
{{- $bindings := .Values.bindings | default dict -}}
{{- $out := dict -}}
{{- if $bindings -}}
{{- range $alias, $_ := $bindings -}}
{{- if not (has $alias $contracts.aliases) }}{{ fail (printf "bp-ping: bindings.%s: the Blueprint requires no alias %s" $alias $alias) }}{{ end -}}
{{- end -}}
{{- range $alias := $contracts.aliases -}}
{{- $at := printf "bp-ping: bindings.%s" $alias -}}
{{- $b := get $bindings $alias -}}
{{- if not (kindIs "map" $b) }}{{ fail (printf "%s is missing or not a map" $at) }}{{ end -}}
{{- $id := printf "%s/%s" (toString ($b.capability | default "")) (toString ($b.contract | default "")) -}}
{{- if ne $id "postgres/v1" }}{{ fail (printf "%s is %q, want postgres/v1" $at $id) }}{{ end -}}
{{- $path := toString ($b.path | default "") -}}
{{- if not (regexMatch (printf "^mounted/data/%s/shared/binding-(%s-)?%s/e[1-9][0-9]*$" $.Release.Namespace $.Release.Name $alias) $path) -}}
{{- fail (printf "%s: path %q is not mounted/data/%s/shared/binding-%s/e<N>, or binding-%s-%s in its place" $at $path $.Release.Namespace $alias $.Release.Name $alias) -}}
{{- end -}}
{{- $mount := toString ($b.mountPath | default "") -}}
{{- if ne $mount (printf "/bindings/%s" $alias) }}{{ fail (printf "%s: mountPath %q, want /bindings/%s" $at $mount $alias) }}{{ end -}}
{{- $_ := set $out $alias $path -}}
{{- end -}}
{{- end -}}
{{- toJson $out -}}
{{- end }}

{{- /*
ping.service: one entry of `services` on top of `serviceDefaults`, as YAML. Arguments: root, name.
*/ -}}
{{- define "ping.service" -}}
{{- $service := get .root.Values.services .name -}}
{{- if not $service -}}
{{- fail (printf "bp-ping: %q is not an entry of services" .name) -}}
{{- end -}}
{{- mergeOverwrite (deepCopy .root.Values.serviceDefaults) (deepCopy $service) | toYaml -}}
{{- end }}

{{- /* ping.registry: the registry address of the installation, or nothing. Argument: the root. */ -}}
{{- define "ping.registry" -}}
{{- (.Values.global | default dict).imageRegistry | default "" | trimSuffix "/" -}}
{{- end }}

{{- /*
ping.image: an image of Ping by tag and digest. One the platform publishes (ghcr.io/openova-io/) has
global.imageRegistry in the place of its host when that is set, as chargeback.pivotImage does it: the
registry of the installation holds a copy of those alone. Every other address stays as it is written.
Arguments of ping.image: root, name (of the service); of ping.imageOf: root, image, at (its name in
the values).
*/ -}}
{{- define "ping.image" -}}
{{- include "ping.imageOf" (dict "root" .root "image" (include "ping.service" . | fromYaml).image "at" (printf "services.%s.image" .name)) -}}
{{- end }}
{{- define "ping.imageOf" -}}
{{- $image := .image -}}
{{- if not (and $image.tag $image.digest) -}}
{{- fail (printf "bp-ping: %s has no tag or no digest: %s is not published yet" .at $image.repository) -}}
{{- end -}}
{{- $repository := $image.repository -}}
{{- with and (hasPrefix "ghcr.io/openova-io/" $repository) (include "ping.registry" .root) -}}
{{- $repository = printf "%s/%s" . (rest (splitList "/" $repository) | join "/") -}}
{{- end -}}
{{- printf "%s:%s@%s" $repository $image.tag $image.digest -}}
{{- end }}

{{- /*
ping.put: a text with one part of it replaced. The text is that of a library, so the render fails when
the part is not there: a change of the library must not undo ours in silence. Arguments: text, old, new.
*/ -}}
{{- define "ping.put" -}}
{{- if not (contains .old .text) }}{{ fail (printf "bp-ping: the birth Job of secrets-lib no longer holds %q" .old) }}{{ end -}}
{{- replace .old .new .text -}}
{{- end }}

{{- /*
ping.hosted: true when the repository of an image begins with the name of a host: a copy that lies in
a registry of its own. Argument: the image.
*/ -}}
{{- define "ping.hosted" -}}
{{- if regexMatch "^[^/]*[.:][^/]*/" .repository }}true{{ end -}}
{{- end }}

{{- /*
ping.proxied: an image that is not ours, through the proxy path of the installation's registry, or as it
stands when it names a host. templates/validate.yaml has refused an empty registry before.
Arguments: root, image.
*/ -}}
{{- define "ping.proxied" -}}
{{- $repository := .image.repository -}}
{{- if not (include "ping.hosted" .image) }}{{ $repository = printf "%s/%s" (include "ping.registry" .root) $repository }}{{ end -}}
{{- printf "%s:%s@%s" $repository .image.tag .image.digest -}}
{{- end }}

{{- /*
ping.gateClient: the id of the gate's sign-in client. bp-sso-bridge takes a lower-case DNS label and
nothing else: no dot, at most 63 characters. Several namespaces can share a realm, and release `a-b`
in namespace `c` reads like `a` in `b-c`, so the hash of both names ends the id: no name holds the
slash between them. Argument: the root.
*/ -}}
{{- define "ping.gateClient" -}}
{{- $hash := include "ping.nameHash" (printf "%s/%s" .Release.Namespace .Release.Name) -}}
{{- printf "%s-%s" .Release.Name .Release.Namespace | trunc 54 }}-{{ $hash }}
{{- end }}

{{- /* ping.serviceURL: where a caller reaches a service. Arguments: root, name. */ -}}
{{- define "ping.serviceURL" -}}
{{- $service := include "ping.service" . | fromYaml -}}
http://{{ include "ping.name" (dict "root" .root "component" .name) }}{{ $service.urlPath }}
{{- end }}

{{- /*
ping.hosts: the public host names of an entry point as a JSON list: hosts.<entry>, else the host
of the endpoint of that name in openova.endpoints, else none. Arguments: root, entry.
*/ -}}
{{- define "ping.hosts" -}}
{{- $hosts := get .root.Values.hosts .entry | default list -}}
{{- if not $hosts -}}
{{- range dig "endpoints" list (.root.Values.openova | default dict) -}}
{{- if and (eq (toString .name) (kebabcase $.entry)) .hostname -}}
{{- $hosts = append $hosts .hostname -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- toJson $hosts -}}
{{- end }}

{{- /*
ping.origin: the address of an entry point, written into claim links and pages. Without a public host
it is a name inside the cluster: a link that works nowhere outside, and never a link to another
installation. Always https: the pages refuse anything else at their start. Arguments: root, entry,
component (the service behind it).
*/ -}}
{{- define "ping.origin" -}}
https://{{ first (include "ping.hosts" (dict "root" .root "entry" .entry) | fromJsonArray) | default (include "ping.name" (dict "root" .root "component" .component)) }}
{{- end }}

{{- /*
ping.siteOrigin: the address of the public site, or nothing while it has no host or is off: a name
inside the cluster would lead a visitor of the claim pages nowhere. Argument: the root.
*/ -}}
{{- define "ping.siteOrigin" -}}
{{- $host := first (include "ping.hosts" (dict "root" . "entry" "site") | fromJsonArray) -}}
{{- if and $host (include "ping.service" (dict "root" . "name" "web") | fromYaml).enabled }}https://{{ $host }}{{ end -}}
{{- end }}

{{- /*
ping.parentRefs: the Gateway a route hangs on, always at one named listener. Without a name the route
hangs on the listener for plain http too, and a sign-in works unencrypted. The platform calls the
encrypted listener of an Organization console-https-<label> and serves on it the names directly under
<label>.<parent domain>; both follow from the hosts it writes for the endpoints. A sectionName in
gateway.parentRefs wins. Any other host has no listener the chart could know, so the render stops.
Arguments: root, hosts.
*/ -}}
{{- define "ping.parentRefs" -}}
{{- $given := .root.Values.gateway.parentRefs -}}
{{- if not $given }}{{ fail (printf "bp-ping: gateway.parentRefs is empty: name the Gateway that serves %s" (first .hosts)) }}{{ end -}}
{{- $zone := "" -}}
{{- range dig "endpoints" list (.root.Values.openova | default dict) -}}
{{- if and .hostname (not $zone) }}{{ $zone = regexReplaceAll "^[^.]+[.]" .hostname "" }}{{ end -}}
{{- end -}}
{{- $refs := list -}}
{{- range $ref := $given -}}
{{- if not $ref.sectionName -}}
{{- range $host := $.hosts -}}
{{- if ne $zone (regexReplaceAll "^[^.]+[.]" $host "") -}}
{{- fail (printf "bp-ping: %s does not lie directly under the domain of the Organization (%s), so its encrypted listener is unknown: name it in gateway.parentRefs, sectionName" $host ($zone | default "none given")) -}}
{{- end -}}
{{- end -}}
{{- $ref = merge (dict "sectionName" (printf "console-https-%s" (first (splitList "." $zone)))) $ref -}}
{{- end -}}
{{- $refs = append $refs $ref -}}
{{- end -}}
{{- toYaml $refs -}}
{{- end }}

{{- /*
ping.publicOrigins: every page that may call the API from a browser of another host. The back
office is not one: its page and its API share the host of the gate. Argument: the root.
*/ -}}
{{- define "ping.publicOrigins" -}}
{{- $origins := list -}}
{{- range $entry := list "site" "app" -}}
{{- range include "ping.hosts" (dict "root" $ "entry" $entry) | fromJsonArray -}}
{{- $origins = append $origins (printf "https://%s" .) -}}
{{- end -}}
{{- end -}}
{{- join "," $origins -}}
{{- end }}

{{- /*
ping.names: what an order may name under `settings` and `vendors`, as JSON. Both lists are closed. A
name that is not here is refused, because a name can change what runs or who gets a secret: those of
Node.js, npm, Prisma and the loader, the addresses of our own services, the switches that weaken a
check, the address of the sanctions list. Nobody can name them all, so the chart names the others.
- settings: each name with the values it takes. An address is https and a host alone: what follows the
  host can hold a key.
- inside: the last words of a host inside the cluster, which no address and no entry of vendors may
  name: those of its DNS, and the namespaces of its API, its credential store and its sign-in.
- providerAddress, credential: this repository names no provider, so in the names of theirs the first
  word is free and the rest is closed. A credential reaches a service as <NAME>_FILE, and our code
  reads only the names it knows.
- services: those whose code calls a provider or checks its calls.
- programs: the services of Ping, every one that `services` may name. An entry with another name would run
  a program that no rule, no test and no table of this chart knows. Like the next line it is no part of an
  order.
- env, builds, secrets: the plain variables and the generated credentials of a service. No order carries
  them, so values.schema.json alone holds the same. What an installation chooses, and every credential, has
  another place. Each of env has the one text of values.yaml, compared before the template runs; the two
  builds take a file and its digest.
The card and values.schema.json hold the same; chart/tests/render.sh compares the three.
*/ -}}
{{- define "ping.names" -}}
{{- $address := `^(https://([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z]{2,})?$` -}}
{{- $settings := dict
  "LOG_LEVEL" `^(debug|info|warn|error)$`
  "TRUSTED_PROXY_HOPS" `^0$`
  "VENDORS_LIVE" `^(true|false)$`
  "SOLANA_CLUSTER" `^(devnet|mainnet-beta)$`
  "SOLANA_RPC_URL" $address
  "DEVNET_SOLANA_RPC_URL" $address
  "MAINNET_SOLANA_RPC_URL" $address
  "OFFRAMP_TREASURY_USDC_ADDRESS" `^([1-9A-HJ-NP-Za-km-z]{32,44})?$`
  "MIN_APP_BUILD_IOS" `^([1-9][0-9]{0,8})?$`
  "MIN_APP_BUILD_ANDROID" `^([1-9][0-9]{0,8})?$` -}}
{{- $origin := `{{ include "ping.origin" (dict "root" . "entry" "app" "component" "web-claim") }}` -}}
{{- $env := dict
  "HOME" `/tmp`
  "NPM_CONFIG_CACHE" `/tmp/.npm`
  "NPM_CONFIG_UPDATE_NOTIFIER" `false`
  "CHECKPOINT_DISABLE" `1`
  "NODE_ENV" `production`
  "PUBLIC_ORIGIN" $origin
  "APP_ORIGIN" $origin
  "SITE_ORIGIN" `{{ include "ping.siteOrigin" . }}` -}}
{{- $builds := dict
  "IOS_BUILD" `^(adhoc-[0-9]+/[A-Za-z0-9_.-]+\.ipa@sha256:[0-9a-f]{64})?$`
  "ANDROID_BUILD" `^(android-[0-9]+/[A-Za-z0-9_.-]+\.apk@sha256:[0-9a-f]{64})?$` -}}
{{- toJson (dict
  "settings" $settings
  "env" $env
  "builds" $builds
  "secrets" (list "COMPLIANCE_SERVICE_TOKEN" "INTERNAL_SERVICE_SECRET")
  "address" $address
  "inside" `(^|\.)(svc|local|internal|localhost|default|openbao|keycloak)$`
  "providerAddress" `^[A-Z]{2,20}_API_BASE_URL$`
  "credential" `^((DEVNET_|MAINNET_)?SOLANA_RPC_URL|BACK_OFFICE_ADMIN_TOKEN|GITHUB_RELEASE_TOKEN|[A-Z]{2,20}_(ACCESS_TOKEN|ACCOUNT_SID|API_KEY|API_PASSWORD|APP_ID|APP_SECRET|AUTH_TOKEN|FROM_NUMBER|MID|PHONE_NUMBER_ID|PROFILE_ID|SECRET_KEY|SIGNING_SECRET|USERNAME|VERIFY_SID|WEBHOOK_SECRET|WEBHOOK_SECRET_HASH))$`
  "services" (list "auth" "claim" "compliance" "config" "earn-vault" "fx" "gamification" "notify" "offramp" "wallet" "web-claim")
  "programs" (list "auth" "back-office" "claim" "compliance" "config" "earn-vault" "fx" "gamification" "ledger" "notify" "offramp" "token" "transfer" "user" "wallet" "web" "web-claim")) -}}
{{- end }}

{{- /*
ping.live: "true" when the money is real, else nothing. settings.SOLANA_CLUSTER alone says it, with the
word mainnet-beta: ping.settings takes VENDORS_LIVE with no other network. What an installation then needs
stands in templates/validate.yaml and ping.claimLinks. Argument: the root.
*/ -}}
{{- define "ping.live" -}}
{{- if eq (toString (include "ping.settings" . | fromJson).SOLANA_CLUSTER) "mainnet-beta" }}true{{ end -}}
{{- end }}

{{- /*
ping.settings: the settings of the services as a JSON map: what the order gives, each checked against
ping.names, and what follows from it: the links and browser origins from the hosts, the addresses of
tokens and programs from the network, but for that of the escrow (ping.claimLinks). An address that an
entry of `vendors` gives as a credential takes the place of the chart's own. The refusals never repeat a
value, it may hold a password.

An order can write any value here, so a value is text and never goes through tpl: as a template it
could change every other value of the release. Argument: the root.
*/ -}}
{{- define "ping.settings" -}}
{{- $names := include "ping.names" . | fromJson -}}
{{- $given := dict -}}
{{- range $name, $value := .Values.settings -}}
{{- $value = toString $value -}}
{{- $pattern := get $names.settings $name -}}
{{- if regexMatch $names.providerAddress $name }}{{ $pattern = $names.address }}{{ end -}}
{{- if not $pattern }}{{ fail (printf "bp-ping: settings.%s is not a setting of this chart (products/ping/README.md, Settings)" $name) }}{{ end -}}
{{- if regexMatch "://[^/]*@" $value }}{{ fail (printf "bp-ping: settings.%s holds a user or a password: every pod can read the settings" $name) }}{{ end -}}
{{- if not (regexMatch $pattern $value) }}{{ fail (printf "bp-ping: settings.%s does not match %s" $name $pattern) }}{{ end -}}
{{- if and (eq $pattern $names.address) (regexMatch $names.inside $value) }}{{ fail (printf "bp-ping: settings.%s is a host inside the cluster" $name) }}{{ end -}}
{{- if $value }}{{ $_ := set $given $name $value }}{{ end -}}
{{- end -}}
{{- $cluster := $given.SOLANA_CLUSTER | default "devnet" -}}
{{- if and (eq (toString $given.VENDORS_LIVE) "true") (ne $cluster "mainnet-beta") -}}
{{- fail (printf "bp-ping: settings.VENDORS_LIVE cannot go with settings.SOLANA_CLUSTER %s: real money would be paid for test money" $cluster) -}}
{{- end -}}
{{- range $name := list "MIN_APP_BUILD_IOS" "MIN_APP_BUILD_ANDROID" -}}
{{- if and (eq $cluster "mainnet-beta") (not (hasKey $given $name)) }}{{ fail (printf "bp-ping: settings.%s is empty: on mainnet-beta wallet, transfer, claim and offramp do not start without the lowest build of the app that may move money" $name) }}{{ end -}}
{{- end -}}
{{- /* Only images from before Ping's commit f1ed2825 read the two CLAIM_URLs: they go in the version after this one. */ -}}
{{- $claims := printf "%s/c" (include "ping.origin" (dict "root" . "entry" "app" "component" "web-claim")) -}}
{{- $follows := dict "CORS_ALLOWED_ORIGINS" (include "ping.publicOrigins" .) "CLAIM_URL_BASE" $claims "CLAIM_URL" $claims "SOLANA_CLUSTER" $cluster -}}
{{- $out := merge (deepCopy $given) $follows (deepCopy .Values.solana.always) (omit (get .Values.solana.networks $cluster) "CLAIM_ESCROW_PROGRAM_ID") -}}
{{- $node := ternary "DEVNET_SOLANA_RPC_URL" "MAINNET_SOLANA_RPC_URL" (eq $cluster "devnet") -}}
{{- $secret := list -}}
{{- range $vendor := .Values.vendors }}{{ if $vendor.enabled }}{{ $secret = concat $secret (keys ($vendor.credentials | default dict)) }}{{ end }}{{ end -}}
{{- range $secret }}{{ if not (hasKey $given .) }}{{ $_ := unset $out . }}{{ end }}{{ end -}}
{{- if and (hasKey $out $node) (not (hasKey $out "SOLANA_RPC_URL")) (not (has "SOLANA_RPC_URL" $secret)) -}}
{{- $_ := set $out "SOLANA_RPC_URL" (get $out $node) -}}
{{- end -}}
{{- toJson $out -}}
{{- end }}

{{- /*
ping.claimLinks: what claimLinks means for the services, as a JSON map: program, the address of the
escrow on the network of the server, or nothing; and paused, per service that can begin a link, the text
it is told. Three words and no switch per service: transfer opened before wallet accepts a transfer
whose money wallet then refuses. Links are made where the escrow has an address and nowhere else, and it
takes all three services to get their money out again, so the render refuses wallet and open without one of
these four.

On the main network it refuses both words, and the address of the escrow as well, because an image that
does not know the pause opens links as soon as it sees the address. A claim stands in the cache and nowhere
else, the cache writes its file once a second, and this chart makes no backup of it: a claim that is lost
there leaves real money in the escrow that nobody can claim. No value lifts this. A chart that keeps claims
in a database does. Argument: the root.
*/ -}}
{{- define "ping.claimLinks" -}}
{{- $words := dict
  "closed" (dict "transfer" "true" "wallet" "true")
  "wallet" (dict "transfer" "true" "wallet" "false")
  "open" (dict "transfer" "false" "wallet" "false") -}}
{{- $word := toString .Values.claimLinks -}}
{{- if not (hasKey $words $word) }}{{ fail "bp-ping: claimLinks is none of closed, wallet and open" }}{{ end -}}
{{- $cluster := (include "ping.settings" . | fromJson).SOLANA_CLUSTER -}}
{{- $program := get (get .Values.solana.networks $cluster) "CLAIM_ESCROW_PROGRAM_ID" -}}
{{- if include "ping.live" . -}}
{{- $lost := "a claim stands in the cache alone, which writes to its volume once a second, and this chart makes no backup of it: a claim that is lost there leaves real money that nobody can claim" -}}
{{- if ne $word "closed" }}{{ fail (printf "bp-ping: claimLinks is %s, and that cannot go with settings.SOLANA_CLUSTER mainnet-beta: %s" $word $lost) }}{{ end -}}
{{- if $program }}{{ fail (printf "bp-ping: solana.networks.mainnet-beta.CLAIM_ESCROW_PROGRAM_ID cannot go with settings.SOLANA_CLUSTER mainnet-beta: an image that does not know claimLinks opens links as soon as it sees the address, and %s" $lost) }}{{ end -}}
{{- end -}}
{{- if and (ne $word "closed") (not $program) }}{{ fail (printf "bp-ping: claimLinks is %s, and solana.networks.%s has no CLAIM_ESCROW_PROGRAM_ID: links may hold money here, and nothing could pay them out" $word $cluster) }}{{ end -}}
{{- range $name := list "claim" "transfer" "wallet" -}}
{{- if and (ne $word "closed") (not (include "ping.service" (dict "root" $ "name" $name) | fromYaml).enabled) }}{{ fail (printf "bp-ping: claimLinks is %s, and services.%s is off: transfer begins a link, wallet puts its money aside and claim pays it out" $word $name) }}{{ end -}}
{{- end -}}
{{- toJson (dict "program" $program "paused" (get $words $word)) -}}
{{- end }}

{{- /*
ping.gateHost: the host of the back office when its gate renders, else nothing: it needs the back
office enabled and a host. Argument: the root.
*/ -}}
{{- define "ping.gateHost" -}}
{{- $service := include "ping.service" (dict "root" . "name" "back-office") | fromYaml -}}
{{- if $service.enabled -}}
{{- first (include "ping.hosts" (dict "root" . "entry" "backOffice") | fromJsonArray) -}}
{{- end -}}
{{- end }}

{{- /*
ping.accountOf: the ServiceAccount of a service. It decides what its pod can read in OpenBao: the folder
of that account and the shared tier, no more. The services have that of the release, and auth has its
own: whoever reads its seeds can sign in as anybody. Arguments: root, name.
*/ -}}
{{- define "ping.accountOf" -}}
{{- if eq .name "auth" }}{{ include "ping.name" (dict "root" .root "component" "auth") }}{{ else }}{{ .root.Release.Name }}{{ end -}}
{{- end }}

{{- /*
ping.cacheOf: the release name of the bp-valkey-instance that a service uses: cache.authInstance for auth,
cache.instance for every other one. The two differ, because the first says who is signed in: with one
instance for all, the pod of every service would hold its password. The name goes into the address, into
the label that opens the instance and into the class that shows its password, so no order can write an
address here. Arguments: root, name.
*/ -}}
{{- define "ping.cacheOf" -}}
{{- $cache := .root.Values.cache -}}
{{- $field := ternary "authInstance" "instance" (eq .name "auth") -}}
{{- $instance := toString (get $cache $field | default "") -}}
{{- if not (and (regexMatch "^[a-z]([a-z0-9-]*[a-z0-9])?$" $instance) (le (len $instance) 45)) -}}
{{- fail (printf "bp-ping: cache.%s is not the release name of a bp-valkey-instance in this namespace: order one with the profile durable for auth and one for all others" $field) -}}
{{- end -}}
{{- if and (include "ping.service" (dict "root" .root "name" "auth") | fromYaml).enabled (eq (toString $cache.instance) (toString $cache.authInstance)) -}}
{{- fail "bp-ping: cache.instance and cache.authInstance are one: auth needs an instance of its own, or every service holds the password of who is signed in" -}}
{{- end -}}
{{- $instance -}}
{{- end }}

{{- /*
ping.generatedSecrets: the values the birth Job writes, in the form of platform/secrets-lib, as
JSON. Each belongs to one ServiceAccount, so no pod of another Application can mount it: the gate's
two to the gate, the payment gateway's to it, the seeds of the sign-in to auth, the other to the
services. The two of a shop are the exception. A value nothing reads is left out. Argument: the root.
*/ -}}
{{- define "ping.generatedSecrets" -}}
{{- $out := dict -}}
{{- $gate := include "ping.gateHost" . -}}
{{- $auth := (include "ping.service" (dict "root" . "name" "auth") | fromYaml).enabled -}}
{{- range $name, $spec := .Values.generatedSecrets -}}
{{- $account := $.Release.Name -}}
{{- $read := true -}}
{{- if hasPrefix "gate-" $name -}}
{{- $account = include "ping.name" (dict "root" $ "component" "gate") -}}
{{- $read = $gate -}}
{{- else if hasPrefix "sign-seed-" $name -}}
{{- $account = include "ping.accountOf" (dict "root" $ "name" "auth") -}}
{{- $read = $auth -}}
{{- end -}}
{{- if $read -}}
{{- $_ := set $out $name (dict "delivery" "mounted" "scope" "sa" "serviceAccount" $account "epoch" (int $spec.epoch) "length" (int $spec.length) "sharedAcrossRegions" false "perRelease" true) -}}
{{- end -}}
{{- end -}}
{{- if include "ping.merchantOn" . -}}
{{- /* The ids of all payments follow from this one, so no value can raise its epoch. */ -}}
{{- $account := include "ping.name" (dict "root" . "component" "merchant") -}}
{{- $_ := set $out "merchant-ids" (dict "delivery" "mounted" "scope" "sa" "serviceAccount" $account "epoch" 1 "length" 48 "sharedAcrossRegions" false "perRelease" true) -}}
{{- /* What a shop reads too lies in the tier of the namespace. 48 letters and digits are base64 of 36 bytes, a key of Standard Webhooks. */ -}}
{{- range $id, $shop := .Values.merchant.shops -}}
{{- range $kind, $epoch := dict "token" $shop.tokenEpoch "events" $shop.eventKeyEpoch -}}
{{- $_ := set $out (printf "shop-%s-%s" $id $kind) (dict "delivery" "mounted" "scope" "shared" "epoch" (int ($epoch | default 1)) "length" 48 "sharedAcrossRegions" false "perRelease" true) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- toJson $out -}}
{{- end }}

{{- /*
ping.credential: where one generated credential lies, as a JSON map of file, path and key.
Arguments: root, ref (a name of generatedSecrets).
*/ -}}
{{- define "ping.credential" -}}
{{- $root := .root -}}
{{- $spec := get (include "ping.generatedSecrets" $root | fromJson) .ref -}}
{{- if not $spec }}{{ fail (printf "bp-ping: %q is not an entry of generatedSecrets" .ref) }}{{ end -}}
{{- $tier := "shared" -}}
{{- if eq $spec.scope "sa" }}{{ $tier = printf "sa/%s" $spec.serviceAccount }}{{ end -}}
{{- $out := dict "file" .ref "path" (printf "mounted/data/%s/%s/%s-%s/e%d" $root.Release.Namespace $tier $root.Release.Name .ref (int $spec.epoch)) "key" "password" -}}
{{- toJson $out -}}
{{- end }}

{{- /*
ping.vendorsOf: the enabled entries of `vendors` that name a service, as a JSON list. Fails on an
entry that names a service which uses no provider, or a host inside the cluster. Arguments: root,
name.
*/ -}}
{{- define "ping.vendorsOf" -}}
{{- $names := include "ping.names" .root | fromJson -}}
{{- $out := list -}}
{{- range $vendor, $spec := .root.Values.vendors -}}
{{- range $spec.services -}}
{{- if not (has . $names.services) }}{{ fail (printf "bp-ping: vendors.%s.services: %s is no service that uses a provider" $vendor .) }}{{ end -}}
{{- end -}}
{{- range $spec.hosts -}}
{{- if regexMatch $names.inside . }}{{ fail (printf "bp-ping: vendors.%s.hosts: %s lies inside the cluster" $vendor .) }}{{ end -}}
{{- end -}}
{{- if and $spec.enabled (has $.name $spec.services) }}{{ $out = append $out $vendor }}{{ end -}}
{{- end -}}
{{- toJson $out -}}
{{- end }}

{{- /*
ping.vendorFiles: the credentials of one entry of `vendors` as a JSON list of variable, file (the
name of the variable), path and key. Fails on a variable that ping.names does not hold.
Arguments: root, vendor.
*/ -}}
{{- define "ping.vendorFiles" -}}
{{- $values := .root.Values -}}
{{- $credentials := (get $values.vendors .vendor).credentials | default dict -}}
{{- $names := include "ping.names" .root | fromJson -}}
{{- $out := list -}}
{{- range $variable := keys $credentials | sortAlpha -}}
{{- if not (regexMatch $names.credential $variable) -}}
{{- fail (printf "bp-ping: vendors.%s.credentials.%s is not a credential of this chart (products/ping/README.md, Outside providers and hosts)" $.vendor $variable) -}}
{{- end -}}
{{- $out = append $out (dict "variable" $variable "file" $variable "path" (printf (tpl $values.vendorStore.path $.root) (get $credentials $variable)) "key" $values.vendorStore.key) -}}
{{- end -}}
{{- toJson $out -}}
{{- end }}

{{- /*
ping.files: the credentials of a service as a JSON list of variable, folder, file, path and key, in
the order of the variables. The generated ones lie in the folder ping, each in a file of its own
name, which two variables may share; those of a provider in a folder of its entry, which is a volume
of its own. auth has the two seeds of the sign-in as well, last and under one variable: the first of
them signs, so their order counts. Arguments: root, name.
*/ -}}
{{- define "ping.files" -}}
{{- $root := .root -}}
{{- $service := include "ping.service" . | fromYaml -}}
{{- $refs := deepCopy $service.secrets -}}
{{- $found := dict -}}
{{- range $variable, $ref := $refs -}}
{{- if not (has $variable (include "ping.names" $root | fromJson).secrets) -}}
{{- fail (printf "bp-ping: services.%s.secrets.%s is not a credential of this chart: one of a provider is named under vendors" $.name $variable) -}}
{{- end -}}
{{- $_ := set $found $variable (set (include "ping.credential" (dict "root" $root "ref" $ref) | fromJson) "folder" "ping") -}}
{{- end -}}
{{- range $vendor := include "ping.vendorsOf" . | fromJsonArray -}}
{{- range include "ping.vendorFiles" (dict "root" $root "vendor" $vendor) | fromJsonArray -}}
{{- if hasKey $found .variable }}{{ fail (printf "bp-ping: vendors.%s: %s has another credential %s already" $vendor $.name .variable) }}{{ end -}}
{{- $_ := set $found .variable (set . "folder" (printf "vendors/%s" $vendor)) -}}
{{- end -}}
{{- end -}}
{{- $out := list -}}
{{- range $variable := keys $found | sortAlpha -}}
{{- $out = append $out (set (get $found $variable) "variable" $variable) -}}
{{- end -}}
{{- if eq .name "auth" -}}
{{- $signs := $root.Values.signInSeed -}}
{{- range $seed := list $signs (ternary "b" "a" (eq $signs "a")) -}}
{{- $out = append $out (merge (dict "variable" "JWT_KEY_SEEDS" "folder" "ping") (include "ping.credential" (dict "root" $root "ref" (printf "sign-seed-%s" $seed)) | fromJson)) -}}
{{- end -}}
{{- end -}}
{{- toJson $out -}}
{{- end }}

{{- /* ping.dnsRule: the egress rule to cluster DNS, over UDP and TCP. */ -}}
{{- define "ping.dnsRule" -}}
- to:
    - namespaceSelector:
        matchLabels:
          kubernetes.io/metadata.name: kube-system
      podSelector:
        matchLabels:
          k8s-app: kube-dns
  ports:
    - {protocol: UDP, port: 53}
    - {protocol: TCP, port: 53}
{{- end }}

{{- /*
ping.internet: the hosts outside the cluster a service may call, as a JSON list: those of each
enabled entry of `vendors` that names it, and no other. The name of a setting stands for the host in
its value, so an address and its rule cannot differ. An address that arrives as a credential cannot
be read here, so its entry must name the host. Arguments: root, name.
*/ -}}
{{- define "ping.internet" -}}
{{- $root := .root -}}
{{- $settings := include "ping.settings" $root | fromJson -}}
{{- $refs := list -}}
{{- range $name := include "ping.vendorsOf" . | fromJsonArray -}}
{{- $vendor := get $root.Values.vendors $name -}}
{{- $hosts := $vendor.hosts | default list -}}
{{- $refs = concat $refs $hosts -}}
{{- range $variable, $entry := $vendor.credentials -}}
{{- if and (hasSuffix "_URL" $variable) (not (contains "." (join " " $hosts))) -}}
{{- fail (printf "bp-ping: vendors.%s.credentials.%s is an address no rule can read: name its host in vendors.%s.hosts" $name $variable $name) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- $out := list -}}
{{- range uniq $refs -}}
{{- if contains "." . -}}
{{- $out = append $out . -}}
{{- else -}}
{{- $url := toString (get $settings .) -}}
{{- if not $url }}{{ fail (printf "bp-ping: settings.%s is empty, so the host %s calls is not known" . $.name) }}{{ end -}}
{{- if not (hasPrefix "https://" $url) }}{{ fail (printf "bp-ping: settings.%s is not https://<host>, so the host %s calls is not known" . $.name) }}{{ end -}}
{{- $out = append $out (trimPrefix "https://" $url) -}}
{{- end -}}
{{- end -}}
{{- uniq $out | sortAlpha | toJson -}}
{{- end }}

{{- /*
ping.classFiles: the files of a component, as a JSON list of file, path and key: of the jobs or the
gate, of a bound database, of an entry of `vendors`, or the generated values a service reads.
Arguments: root, component.
*/ -}}
{{- define "ping.classFiles" -}}
{{- $root := .root -}}
{{- $out := list -}}
{{- $refs := get (dict "jobs" (list "internal") "gate" (list "gate-cookie" "gate-client")) .component -}}
{{- if $refs -}}
{{- range $refs }}{{ $out = append $out (include "ping.credential" (dict "root" $root "ref" .) | fromJson) }}{{ end -}}
{{- else if hasPrefix "binding-" .component -}}
{{- $path := get (include "ping.bindings" $root | fromJson) (trimPrefix "binding-" .component) -}}
{{- range (include "ping.contracts" $root | fromJson).keys }}{{ $out = append $out (dict "file" . "path" $path "key" .) }}{{ end -}}
{{- else if hasPrefix "vendors-" .component -}}
{{- $out = include "ping.vendorFiles" (dict "root" $root "vendor" (trimPrefix "vendors-" .component)) | fromJsonArray -}}
{{- else -}}
{{- range include "ping.files" (dict "root" $root "name" .component) | fromJsonArray -}}
{{- if eq .folder "ping" }}{{ $out = append $out . }}{{ end -}}
{{- end -}}
{{- end -}}
{{- toJson $out -}}
{{- end }}

{{- /*
ping.secretSpec: what a SecretProviderClass asks for: the files of its component, or the files given,
for what merchant.yaml alone knows. A file two variables read stands once. Arguments: root, component,
files (optional, a list of file, path and key).
*/ -}}
{{- define "ping.secretSpec" -}}
provider: openbao
parameters:
  openbaoAddress: {{ include "ping.openbaoAddress" .root | quote }}
  roleName: {{ .root.Values.openbao.role | quote }}
  audience: openbao
  objects: |-
    {{- $seen := dict }}
    {{- $files := .files }}
    {{- if not $files }}{{ $files = include "ping.classFiles" . | fromJsonArray }}{{ end }}
    {{- range $files }}
    {{- if not (hasKey $seen .file) }}
    {{- $_ := set $seen .file true }}
    - objectName: {{ .file | quote }}
      secretPath: {{ .path | quote }}
      secretKey: {{ .key | quote }}
    {{- end }}
    {{- end }}
{{- end }}

{{- /*
ping.nameHash: the end of a name that says which content or which release it belongs to. For names of
objects and of the sign-in client only: whoever knows the text can compute it. Argument: the text.
*/ -}}
{{- define "ping.nameHash" -}}
{{- . | sha256sum | trunc 8 -}}
{{- end }}

{{- /*
ping.secretName: the name of a SecretProviderClass, with a hash of what it asks for. A pod mounts its
files once, at its start, and an update applies the kinds Helm does not know after the Deployments.
Under a fixed name a new pod would so start with the list of the last release, without the file it came
for. Under this name it waits until its own class is there, and the old pod keeps what it has mounted.
An update leaves the class of the last release on the cluster, because an old pod may start once more and
a release may go back. Going back needs Helm 4.2 with server-side apply: see openbao in values.yaml.
Arguments: those of ping.secretSpec.
*/ -}}
{{- define "ping.secretName" -}}
{{ include "ping.name" . }}-{{ include "ping.nameHash" (include "ping.secretSpec" .) }}
{{- end }}

{{- /*
ping.secretClass: one SecretProviderClass, and with openbao.oldClassNames a second one with the same
content under the name without the hash. Arguments: those of ping.secretSpec.
*/ -}}
{{- define "ping.secretClass" -}}
{{- $names := list (include "ping.secretName" .) }}
{{- if .root.Values.openbao.oldClassNames }}{{ $names = append $names (include "ping.name" .) }}{{ end }}
{{- range $i, $name := $names }}
{{- if $i }}
---
{{ end -}}
apiVersion: secrets-store.csi.x-k8s.io/v1
kind: SecretProviderClass
metadata:
  name: {{ $name }}
  namespace: {{ $.root.Release.Namespace | quote }}
  labels:
    {{- include "ping.labels" $ | nindent 4 }}
  annotations:
    helm.sh/resource-policy: keep
spec:
  {{- include "ping.secretSpec" $ | nindent 2 }}
{{- end }}
{{- end }}

{{- /*
ping.openbaoAddress: OpenBao at the listener the installation has reached (global.openbaoListenerStage),
by the words with which platform/secrets-lib finds it for the birth Job. Argument: the root.
*/ -}}
{{- define "ping.openbaoAddress" -}}
{{- ((.Values.openova | default dict).secrets | default dict).openbaoAddress | default (include "openova.openbao.address" .) -}}
{{- end }}

{{- /* ping.secretVolume: the volume of a SecretProviderClass. Arguments: volume, and those of ping.secretSpec. */ -}}
{{- define "ping.secretVolume" -}}
- name: {{ .volume }}
  csi:
    driver: secrets-store.csi.k8s.io
    readOnly: true
    volumeAttributes:
      secretProviderClass: {{ include "ping.secretName" . }}
{{- end }}

{{- /*
ping.env: the environment variables of a service: its port, the addresses of the services it
calls, its cache and database, its own plain values (a closed list, ping.names), the test phones (sign-in alone), how auth shows and
user and wallet check who calls, what it needs for claim links, the way to the payment gateway (wallet
alone) and the path of each credential.

Of auth the others want one thing: the public halves of the keys that a sign-in is signed with. So
`calls: [auth]` gives their address and not that of the service. Whoever answers there can sign in as
anybody, so no value can name another address.

What belongs to claim links stands here and never in the shared settings: a container that starts again
reads those anew, so one with the image from before would get the address of the escrow, and that image
opens links as soon as it sees it. Arguments: root, name.
*/ -}}
{{- define "ping.env" -}}
{{- $root := .root -}}
{{- $service := include "ping.service" . | fromYaml -}}
{{- if $service.sharedSettings }}
- name: API_PORT
  value: {{ int $service.port | quote }}
{{- end }}
{{- range $service.calls }}
{{- /* A service that is off has no address, so its caller refuses at once. */}}
{{- if not (include "ping.service" (dict "root" $root "name" .) | fromYaml).enabled }}
{{- if eq . "auth" }}{{ fail (printf "bp-ping: services.%s calls auth, and services.auth is off: without its public keys no sign-in can be checked, and the service is never ready" $.name) }}{{ end }}
{{- else if eq . "auth" }}
- name: JWT_PUBLIC_KEYS_URL
  value: {{ include "ping.serviceURL" (dict "root" $root "name" .) }}/.well-known/jwks.json
{{- else }}
- name: {{ . | upper | replace "-" "_" }}_SERVICE_URL
  value: {{ include "ping.serviceURL" (dict "root" $root "name" .) | quote }}
{{- end }}
{{- end }}
{{- if $service.cache }}
- name: REDIS_URL
  value: redis://{{ include "ping.cacheOf" . }}-valkey:6379
- name: REDIS_PASSWORD_FILE
  value: /run/secrets/cache/password
{{- end }}
{{- with $service.database }}
- name: POSTGRES_BINDING_DIR
  value: /bindings/{{ . }}
{{- end }}
{{- $names := include "ping.names" $root | fromJson }}
{{- range $variable, $value := $service.env }}
{{- if not (or (hasKey $names.env $variable) (hasKey $names.builds $variable)) }}
{{- fail (printf "bp-ping: services.%s.env.%s is not a setting of this chart, nor under serviceDefaults.env: what an installation chooses stands under settings, testPhones and claimLinks, and a credential is named under vendors and reaches the pod as a mounted file" $.name $variable) }}
{{- end }}
{{- if not (ternary (eq (get $names.env $variable) (toString $value)) (regexMatch (get $names.builds $variable) (toString $value)) (hasKey $names.env $variable)) }}
{{- fail (printf "bp-ping: services.%s.env.%s has a value that this chart does not take: only IOS_BUILD and ANDROID_BUILD can be chosen, each as a file and its SHA-256" $.name $variable) }}
{{- end }}
{{- /* A template that gives nothing leaves its variable out. */}}
{{- with tpl $value $root }}
- name: {{ $variable }}
  value: {{ . | quote }}
{{- end }}
{{- end }}
{{- if and (eq .name "auth") $root.Values.testPhones.enabled }}
- name: OTP_TEST_PHONES
  value: {{ join "," $root.Values.testPhones.numbers | quote }}
- name: ALLOW_TEST_PHONES_IN_PROD
  value: "true"
{{- end }}
{{- if eq .name "auth" }}
{{- range include "ping.tokensOf" . | fromJsonArray }}
- name: {{ upper .audience }}_SERVICE_TOKEN_PATH
  value: {{ .path }}/token
{{- end }}
{{- end }}
{{- if has .name (list "user" "wallet") }}
- name: AUTH_SERVICE_ACCOUNT
  value: {{ include "ping.account" (dict "root" $root "account" (include "ping.accountOf" (dict "root" $root "name" "auth"))) | quote }}
- name: CLUSTER_KEYS
  value: {{ include "ping.clusterKeys" $root }}
- name: CLUSTER_ISSUER
  value: {{ include "ping.clusterIssuer" $root | quote }}
- name: NODE_EXTRA_CA_CERTS
  value: {{ include "ping.clusterDir" $root }}/ca.crt
{{- end }}
{{- if has .name (list "claim" "transfer" "wallet") }}
{{- $links := include "ping.claimLinks" $root | fromJson }}
{{- with $links.program }}
- name: CLAIM_ESCROW_PROGRAM_ID
  value: {{ . | quote }}
{{- end }}
{{- /* Always written: not set means open to the programs. */}}
{{- with get $links.paused .name }}
- name: CLAIM_LINKS_PAUSED
  value: {{ . | quote }}
{{- end }}
{{- end }}
{{- if eq .name "wallet" }}{{ include "ping.walletEnv" $root }}{{ end }}
{{- $files := include "ping.files" . | fromJsonArray }}
{{- $settings := include "ping.settings" $root | fromJson }}
{{- range $setting := $service.requiredSettings }}
{{- $given := toString (get $settings $setting) }}
{{- range $files }}{{ if eq .variable $setting }}{{ $given = .path }}{{ end }}{{ end }}
{{- if not $given }}{{ fail (printf "bp-ping: %s has no %s: neither settings nor an entry of vendors gives it" $.name $setting) }}{{ end }}
{{- end }}
{{- $paths := dict }}
{{- range $files }}
{{- /* The programs refuse a setting that is given twice, as a value and as a file. */}}
{{- if and $service.sharedSettings (get $settings .variable) }}
{{- fail (printf "bp-ping: %s of %s is both a plain value and a credential" .variable $.name) }}
{{- end }}
{{- $_ := set $paths .variable (append (get $paths .variable | default list) (printf "/run/secrets/%s/%s" .folder .file)) }}
{{- end }}
{{- range $variable := keys $paths | sortAlpha }}
- name: {{ $variable }}_FILE
  value: {{ get $paths $variable | join "," }}
{{- end }}
{{- end }}

{{- /*
ping.routed: the enabled services a public route leads to, as a JSON list. Fails on a route to a
service that must stay inside, or to one that does not exist. Argument: the root.
*/ -}}
{{- define "ping.routed" -}}
{{- $routed := list -}}
{{- range $entry, $rules := .Values.routes -}}
{{- $hosts := include "ping.hosts" (dict "root" $ "entry" $entry) | fromJsonArray -}}
{{- range $rules -}}
{{- $service := include "ping.service" (dict "root" $ "name" .service) | fromYaml -}}
{{- if $service.internalOnly -}}
{{- fail (printf "bp-ping: routes.%s sends %s to %s, which has no public route (internalOnly)" $entry .path .service) -}}
{{- end -}}
{{- if and $hosts $service.enabled -}}
{{- $routed = append $routed .service -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- $routed | uniq | toJson -}}
{{- end }}

{{- /* ping.merchantOn: "true" when the payment gateway for merchants is on, else nothing. Argument: the root. */ -}}
{{- define "ping.merchantOn" -}}
{{- if .Values.merchant.enabled }}true{{ end -}}
{{- end }}

{{- /*
ping.merchantHosts: the hosts the payment gateway sends events to, as a JSON list: exactly those in
the addresses of the shops. The program refuses an address inside the cluster too. Argument: the root.
*/ -}}
{{- define "ping.merchantHosts" -}}
{{- $names := include "ping.names" . | fromJson -}}
{{- $out := list -}}
{{- if include "ping.merchantOn" . -}}
{{- range $id, $shop := .Values.merchant.shops -}}
{{- $url := toString $shop.eventUrl -}}
{{- if not (regexMatch "^https://([a-z0-9]([a-z0-9-]*[a-z0-9])?[.])+[a-z]{2,}(/[A-Za-z0-9._~/-]*)?$" $url) }}{{ fail (printf "bp-ping: merchant.shops.%s.eventUrl is not https://<host>/<path>" $id) }}{{ end -}}
{{- $host := index (splitList "/" $url) 2 -}}
{{- if regexMatch $names.inside $host }}{{ fail (printf "bp-ping: merchant.shops.%s.eventUrl: %s lies inside the cluster" $id $host) }}{{ end -}}
{{- $out = append $out $host -}}
{{- end -}}
{{- end -}}
{{- $out | uniq | sortAlpha | toJson -}}
{{- end }}

{{- /*
ping.merchantTest: the id of the shop whose first calls `helm test` makes, else nothing. Argument: the root.
*/ -}}
{{- define "ping.merchantTest" -}}
{{- $m := .Values.merchant -}}
{{- if and (include "ping.merchantOn" .) (include "ping.bindings" . | fromJson) $m.testShop -}}
{{- if not (get $m.shops $m.testShop | default dict).enabled }}{{ fail (printf "bp-ping: merchant.testShop: %s is no entry of merchant.shops that is on" $m.testShop) }}{{ end -}}
{{- $m.testShop -}}
{{- end -}}
{{- end }}

{{- /*
ping.fenceTest: "true" when `helm test` tries the deny rules, else nothing. Not a question of denyOthers:
without the rules the test wants every target open. Argument: the root.
*/ -}}
{{- define "ping.fenceTest" -}}
{{- if and .Values.networkPolicy.enabled .Values.networkPolicy.testTarget (include "ping.bindings" . | fromJson) }}true{{ end -}}
{{- end }}

{{- /*
ping.payments: "true" when wallet and the payment gateway talk to each other, else nothing: both run,
wallet.merchants names a merchant, and merchant.payInApp says that their images can. Until then no pod
gets a token, a rule or a Service for it.
Argument: the root.
*/ -}}
{{- define "ping.payments" -}}
{{- if and (include "ping.merchantOn" .) .Values.merchant.payInApp .Values.wallet.merchants (include "ping.bindings" . | fromJson) -}}
{{- if (include "ping.service" (dict "root" . "name" "wallet") | fromYaml).enabled }}true{{ end -}}
{{- end -}}
{{- end }}

{{- /*
ping.walletMerchants: the file of wallet's own list, as JSON: wallet.merchants without what the chart
alone compares. The program refuses a field that it does not know. Argument: the root.
*/ -}}
{{- define "ping.walletMerchants" -}}
{{- $list := list -}}
{{- range $id := keys .Values.wallet.merchants | sortAlpha -}}
{{- $list = append $list (merge (dict "id" $id) (omit (get $.Values.wallet.merchants $id) "coins")) -}}
{{- end -}}
{{- dict "merchants" $list | toPrettyJson -}}
{{- end }}

{{- /*
ping.merchantsDiffer: how the two lists of merchants differ, as a JSON list of sentences. merchant.shops
goes to the payment gateway and wallet.merchants to wallet, which lets nobody pay when both do not name
the same receiver. Two people write them, so the chart makes none from the other and repairs nothing:
it says which shop and which field. An entry of wallet may stay when its shop is gone. The wallet of a
shop that is off is compared as well: the gateway writes down the first wallet of every shop in its list
and refuses another one from then on, and open payments of the shop still need the entry of wallet. Its
name and its coins do not count. A shop that is off, or without the method ping, gets no new money from
the app, so its wallet may be a former one. A wallet that stands in two entries is told too: wallet does
not start with it, and so no two shops can have one wallet. Argument: the root.
*/ -}}
{{- define "ping.merchantsDiffer" -}}
{{- $out := list -}}
{{- range $id := keys .Values.merchant.shops | sortAlpha -}}
{{- $shop := get $.Values.merchant.shops $id -}}
{{- $own := get $.Values.wallet.merchants $id -}}
{{- if not $own -}}
{{- $out = append $out (printf "merchant.shops.%s is %s and wallet.merchants has no %s" $id (ternary "on" "off" $shop.enabled) $id) -}}
{{- else -}}
{{- range $field := list "name" "nameAr" -}}
{{- $a := get $shop $field -}}{{- $b := get $own $field -}}
{{- if and $shop.enabled (ne $a $b) }}{{ $out = append $out (printf "merchant.shops.%s.%s is %q, wallet.merchants.%s.%s is %q" $id $field $a $id $field $b) }}{{ end -}}
{{- end -}}
{{- $former := list -}}
{{- range $own.formerWallets }}{{ if kindIs "map" . }}{{ $former = append $former .wallet }}{{ else }}{{ $former = append $former . }}{{ end }}{{ end -}}
{{- $pays := and $shop.enabled (has "ping" $shop.methods) -}}
{{- if and $pays (has $shop.wallet $former) -}}
{{- $out = append $out (printf "merchant.shops.%s.wallet is one of wallet.merchants.%s.formerWallets, where no new money goes: take ping out of merchant.shops.%s.methods" $id $id $id) -}}
{{- else if not (has $shop.wallet (concat $own.wallets $former)) -}}
{{- $out = append $out (printf "merchant.shops.%s.wallet %s is not one of wallet.merchants.%s.wallets" $id $shop.wallet $id) -}}
{{- end -}}
{{- /* A price in USD is paid in USDC and one in GRID in GRID. OMR is for cards. */ -}}
{{- $coins := list -}}
{{- if hasKey $shop.maxPaymentMinor "GRID" }}{{ $coins = append $coins "GRID" }}{{ end -}}
{{- if hasKey $shop.maxPaymentMinor "USD" }}{{ $coins = append $coins "USDC" }}{{ end -}}
{{- if and $pays (ne (toJson $coins) (toJson (sortAlpha $own.coins))) -}}
{{- $out = append $out (printf "merchant.shops.%s.maxPaymentMinor takes %s, wallet.merchants.%s.coins says %s" $id (join " and " $coins | default "no coin") $id (sortAlpha $own.coins | join " and " | default "none")) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- $seen := dict -}}
{{- range $id := keys .Values.wallet.merchants | sortAlpha -}}
{{- $own := get $.Values.wallet.merchants $id -}}
{{- range concat $own.wallets ($own.formerWallets | default list) -}}
{{- $address := . -}}
{{- if kindIs "map" . }}{{ $address = .wallet }}{{ end -}}
{{- with get $seen $address }}{{ $out = append $out (printf "wallet.merchants names %s twice, in %s and in %s" $address . $id) }}{{ end -}}
{{- $_ := set $seen $address $id -}}
{{- end -}}
{{- end -}}
{{- toJson $out -}}
{{- end }}

{{- /* ping.account: a ServiceAccount of the release as a token names it. Arguments: root, account. */ -}}
{{- define "ping.account" -}}
system:serviceaccount:{{ .root.Release.Namespace }}:{{ .account }}
{{- end }}

{{- /*
ping.clusterKeys, ping.clusterIssuer, ping.clusterDir: how user and wallet check a token of auth, and
wallet and the payment gateway one of each other: with the public keys of the cluster, from its API, and
no right in the cluster. The folder is the one where wallet looks for its own token. Argument of the
issuer: the root.
*/ -}}
{{- define "ping.clusterKeys" }}https://kubernetes.default.svc/openid/v1/jwks{{ end }}
{{- define "ping.clusterIssuer" }}{{ .Values.clusterIssuer | default "https://kubernetes.default.svc.cluster.local" }}{{ end }}
{{- /* user, wallet and the gateway refuse a token that was made for longer. */}}
{{- define "ping.tokenLife" }}600{{ end }}
{{- define "ping.clusterDir" }}/var/run/secrets/kubernetes.io/serviceaccount{{ end }}

{{- /*
ping.tokenVolume: a volume with one token of the pod's account, for ten minutes, which the cluster
renews in time. Without an audience it opens the API of the cluster, where the account has no right
but to read the public keys, and the certificate of the cluster lies beside it; OpenBao takes neither
kind. Arguments: volume, audience (or none).
*/ -}}
{{- define "ping.tokenVolume" -}}
- name: {{ .volume }}
  projected:
    sources:
      - serviceAccountToken:
          {{- with .audience }}
          audience: {{ . | quote }}
          {{- end }}
          expirationSeconds: {{ include "ping.tokenLife" . }}
          path: token
      {{- if not .audience }}
      - configMap:
          name: kube-root-ca.crt
          items: [{key: ca.crt, path: ca.crt}]
      {{- end }}
{{- end }}

{{- /*
ping.tokensOf: the tokens that a service holds, as a JSON list of volume, path and audience for
ping.tokenVolume. auth shows one to user and one to wallet, whose code names these audiences. Those two
check it, so they have the one without an audience, for the API of the cluster. With ping.payments wallet
shows one to the payment gateway. Arguments: root, name.
*/ -}}
{{- define "ping.tokensOf" -}}
{{- $out := list -}}
{{- if eq .name "auth" -}}
{{- range list "user" "wallet" }}{{ $out = append $out (dict "volume" (printf "%s-token" .) "path" (printf "/run/tokens/%s" .) "audience" .) }}{{ end -}}
{{- end -}}
{{- if and (eq .name "wallet") (include "ping.payments" .root) -}}
{{- $out = append $out (dict "volume" "merchant-token" "path" "/run/merchant" "audience" (include "ping.name" (dict "root" .root "component" "merchant"))) -}}
{{- end -}}
{{- if has .name (list "user" "wallet") }}{{ $out = append $out (dict "volume" "cluster" "path" (include "ping.clusterDir" .root)) }}{{ end -}}
{{- toJson $out -}}
{{- end }}

{{- /*
ping.walletEnv: what wallet has beyond the other services: its own list of merchants, which also protects
their wallets while the payment gateway is off, and with ping.payments the way to the gateway and back.
Nothing without a merchant. Argument: the root.
*/ -}}
{{- define "ping.walletEnv" -}}
{{- if .Values.wallet.merchants }}
- name: MERCHANT_LIST_PATH
  value: /etc/merchants/merchants.json
{{- end }}
{{- if include "ping.payments" . }}
- name: MERCHANT_SERVICE_URL
  value: http://{{ include "ping.name" (dict "root" . "component" "merchant-internal") }}:8081
- name: MERCHANT_SERVICE_TOKEN_PATH
  value: /run/merchant/token
- name: MERCHANT_SERVICE_ACCOUNT
  value: {{ include "ping.account" (dict "root" . "account" (include "ping.name" (dict "root" . "component" "merchant"))) | quote }}
# The coin that the payment gateway takes, from the same value.
- name: DEVNET_GRID_MINT
  value: {{ (include "ping.settings" . | fromJson).IOGRID_TOKEN_MINT | quote }}
{{- end }}
{{- end }}

{{- /*
ping.says: a function of the shell for the Pods of `helm test`: what a token says about itself. It prints
no token. Arguments: none.
*/ -}}
{{- define "ping.says" -}}
# says <file of a token> <claim>: its value, a text or a number.
says() {
  claims=$(cut -d. -f2 "$1" | tr '_-' '/+')
  while [ $(( ${#claims} % 4 )) -ne 0 ]; do claims="$claims="; done
  printf %s "$claims" | base64 -d 2>/dev/null | sed -n 's/.*"'"$2"'":"\{0,1\}\([^",}]*\).*/\1/p'
}
{{- end }}

{{- /* ping.merchantEnv: what both commands of the payment gateway read. The hash names the test network. Argument: the root. */ -}}
{{- define "ping.merchantEnv" -}}
- name: MERCHANT_ENVIRONMENT
  value: test
- name: MERCHANT_GENESIS_HASH
  value: EtWTRABZaYq6iMfeYKouRu166VU2xqa1wcaWoxPkrZBG
- name: MERCHANT_LIST_FILE
  value: /etc/merchant/merchants.json
{{- end }}

{{- /* ping.containerSecurity: the security context of every container. Argument: readOnly. */ -}}
{{- define "ping.containerSecurity" -}}
allowPrivilegeEscalation: false
readOnlyRootFilesystem: {{ .readOnly }}
capabilities:
  drop: [ALL]
{{- end }}

{{- /* ping.podSecurity: the security context of every pod. Arguments: user, group. */ -}}
{{- define "ping.podSecurity" -}}
runAsNonRoot: true
runAsUser: {{ int64 .user }}
runAsGroup: {{ int64 .group }}
seccompProfile:
  type: RuntimeDefault
{{- end }}

{{- /* ping.probe: an HTTP probe. Argument: an entry liveness or readiness. */ -}}
{{- define "ping.probe" -}}
httpGet:
  path: {{ .path | quote }}
  port: http
initialDelaySeconds: {{ int .initialDelaySeconds }}
periodSeconds: {{ int .periodSeconds }}
timeoutSeconds: {{ int .timeoutSeconds }}
failureThreshold: {{ int .failureThreshold }}
{{- with .terminationGracePeriodSeconds }}
terminationGracePeriodSeconds: {{ int . }}
{{- end }}
{{- end }}
