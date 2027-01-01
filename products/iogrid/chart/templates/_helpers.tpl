{{- /*
iogrid.workloads: what the product consists of. Deployments, files, network policies and the function
test are all made from this table; a new call between two workloads needs a line here and nowhere else.
  port      the port its callers use (default 8080)
  h2c       it takes long-lived HTTP/2 streams from provider machines
  public    the public gateway reaches it, on the paths of iogrid.routes only
  database  alias of the database it reads and writes
  calls     whom it calls; <name>:<port> is one more port of a workload already named
  uses      cache, events, mail, google, sign-in, internet: what else it reaches, when that is configured
  files     its secret files, by their names in iogrid.secretFiles
  shows     whom it shows which service it is, with a token of the cluster; each of those reads the keys of the
            cluster from the API server and counts what it finds
  copies    2: two pods on two nodes, and a disruption budget. Only for a service that keeps nothing in memory
            that the other one needs; ../README.md, "Copies", has the reason for each. Default 1
  rolling   true: an update starts a new pod before it stops an old one, and the old one answers for 10 s more:
            the public gateway learns up to 2 s late that a pod goes. Only for a service whose old and new pod may
            answer side by side; ../README.md, "Copies", says why the others may not. Those get no 10 s: their new
            pod waits for the end of the old one, so the 10 s would only make the gap longer
  blind     true: it says that it is ready without having reached anything, so it is asked after 15 s for the first
            time: its network rules open some seconds after its start, and the old pod must not stop before that
  idle      true: no pod, because the product is not told to run it
*/ -}}
{{- define "iogrid.workloads" -}}
identity-svc:
  public: true
  database: identity
  uses: [cache, mail, google]
  files: [service-token, identity-internal, jwt-signing]
providers-svc:
  public: true
  h2c: true
  database: providers
  uses: [events]
  files: [service-token]
workloads-svc:
  public: true
  h2c: true
  database: workloads
  calls: [providers-svc, build-gateway]
  shows: [build-gateway]
  files: [service-token, dispatch-token]
antiabuse-svc:
  database: antiabuse
  # Lists of phishing sites.
  uses: [cache, events, internet]
billing-svc:
  copies: 2
  database: billing
  # Mail only to tell somebody of an alarm.
  uses: [events{{ if .Values.alarms.email }}, mail{{ end }}]
  files: [service-token]
gateway-bff:
  rolling: true
  public: true
  blind: true
  calls: [identity-svc, providers-svc, workloads-svc, vpn-svc, vpn-gateway, billing-svc, antiabuse-svc, build-gateway]
  shows: [identity-svc, billing-svc, build-gateway]
  files: [service-token]
vpn-svc:
  public: true
  h2c: true
  database: vpn
  calls: [providers-svc, billing-svc]
  uses: [events]
  files: [service-token]
vpn-gateway: {}
web:
  copies: 2
  rolling: true
  public: true
  port: 3000
  database: web
  calls: [gateway-bff, identity-svc]
  shows: [gateway-bff, identity-svc]
  uses: [mail, google, sign-in]
  files: [service-token, web-session]
admin:
  copies: 2
  rolling: true
  public: true
  port: 3000
  database: admin
  calls: [gateway-bff, providers-svc]
  shows: [gateway-bff]
  uses: [mail, google, sign-in]
  files: [service-token, admin-session]
build-gateway:
  idle: {{ not .Values.builds.enabled }}
  public: {{ .Values.builds.enabled }}
  database: build
  calls: [identity-svc, providers-svc, workloads-svc, billing-svc]
  shows: [workloads-svc, billing-svc]
  # internet: the addresses customers want to be told at.
  uses: [events, internet]
  files: [service-token, identity-internal, dispatch-token, build-database, build-api-key, build-storage-id, build-storage-secret, build-secrets-key]
proxy-gateway:
  idle: {{ not .Values.proxy.enabled }}
  rolling: true
  blind: true
  port: 8443
  calls: [workloads-svc, "workloads-svc:9091", billing-svc, antiabuse-svc]
  uses: [cache, events]
  files: [service-token, proxy-certificate, proxy-key]
{{- end }}

{{- /* iogrid.reads: not empty for a workload that others show who they are: it reads the keys of the cluster. Arguments: root, name. */ -}}
{{- define "iogrid.reads" -}}
{{- $name := .name }}
{{- range include "iogrid.workloads" .root | fromYaml }}{{ if has $name (.shows | default list) }}true{{ end }}{{ end }}
{{- end }}

{{- /*
iogrid.secretFiles: every secret file, its environment variable and where the value comes from:
  generated  made once by the birth Job; the value is the length. only: the one workload that may read
             it, else every service account of the Organization's namespace can
  stored     the name under which the Organization stored it; an entry with an empty name does not exist
*/ -}}
{{- define "iogrid.secretFiles" -}}
{{- $v := .Values }}
service-token: {env: IOGRID_SERVICE_TOKEN_FILE, generated: 48}
identity-internal: {env: IDENTITY_INTERNAL_TOKEN_FILE, generated: 48}
dispatch-token: {env: BUILD_GATEWAY_DISPATCH_TOKEN_FILE, generated: 48}
jwt-signing: {env: JWT_SIGNING_SECRET_FILE, generated: 64, only: identity-svc}
web-session: {env: AUTH_SECRET_FILE, generated: 48, only: web}
admin-session: {env: AUTH_SECRET_FILE, generated: 48, only: admin}
cache-password: {env: REDIS_PASSWORD_FILE, stored: {{ $v.cache.credential | quote }}}
events-password: {env: NATS_CREDENTIALS_FILE, stored: {{ $v.events.credential | quote }}}
mail-password: {env: SMTP_PASSWORD_FILE, stored: {{ $v.mail.credential | quote }}}
app-mail-password: {env: EMAIL_SERVER_PASSWORD_FILE, stored: {{ $v.mail.credential | quote }}}
google-secret: {env: GOOGLE_CLIENT_SECRET_FILE, stored: {{ $v.google.credential | quote }}}
build-database: {env: DATABASE_URL_FILE, stored: {{ ternary "" $v.builds.databaseCredential (hasKey ($v.bindings | default dict) "build") | quote }}}
build-api-key: {env: BUILD_GATEWAY_STATIC_API_KEY_FILE, stored: {{ $v.builds.apiKeyCredential | quote }}}
build-storage-id: {env: BUILD_GATEWAY_S3_ACCESS_KEY_ID_FILE, stored: {{ $v.builds.storageKeyIdCredential | quote }}}
build-storage-secret: {env: BUILD_GATEWAY_S3_SECRET_ACCESS_KEY_FILE, stored: {{ $v.builds.storageKeyCredential | quote }}}
{{- if $v.builds.enabled }}
# What customers' signing keys are encrypted with. Without it their open builds cannot be read any more.
build-secrets-key: {env: BUILD_GATEWAY_SECRETS_KEY_FILE, generated: 64, only: build-gateway}
{{- end }}
proxy-certificate: {env: TLS_CERT_PATH, stored: {{ $v.proxy.certificateCredential | quote }}}
proxy-key: {env: TLS_KEY_PATH, stored: {{ $v.proxy.keyCredential | quote }}}
{{- end }}

{{- /*
iogrid.stored: the name of a generated value in the store, behind the name of the release. The two may have 63 characters
together, so a release with more than 45 cuts the longest ones; no two begin alike (tests/render.sh). Arguments: root, name.
*/ -}}
{{- define "iogrid.stored" -}}
{{- .name | trunc (sub 62 (len .root.Release.Name) | int) | trimSuffix "-" }}
{{- end }}

{{- /*
iogrid.files: the secret files of one workload, or of the function test, as a JSON list of
{file, env, path, key}. Arguments: root, name.
*/ -}}
{{- define "iogrid.files" -}}
{{- $root := .root }}
{{- $w := get (include "iogrid.workloads" $root | fromYaml) .name | default dict }}
{{- $names := ternary (list "service-token" "cache-password" "events-password") ($w.files | default list) (eq .name "function-test") }}
{{- if has "cache" ($w.uses | default list) }}{{ $names = append $names "cache-password" }}{{ end }}
{{- if has "events" ($w.uses | default list) }}{{ $names = append $names "events-password" }}{{ end }}
{{- if has "mail" ($w.uses | default list) }}{{ $names = append $names (ternary "app-mail-password" "mail-password" (eq (int $w.port) 3000)) }}{{ end }}
{{- if has "google" ($w.uses | default list) }}{{ $names = append $names "google-secret" }}{{ end }}
{{- $all := include "iogrid.secretFiles" $root | fromYaml }}
{{- $area := printf "mounted/data/%s" $root.Release.Namespace }}
{{- $out := list }}
{{- range $n := $names }}
{{- $s := get $all $n | default dict }}
{{- if $s.generated }}
{{- $of := ternary (printf "sa/%s-%s" $root.Release.Name $s.only) "shared" (hasKey $s "only") }}
{{- $out = append $out (dict "file" $n "env" $s.env "path" (printf "%s/%s/%s-%s/e%d" $area $of $root.Release.Name (include "iogrid.stored" (dict "root" $root "name" $n)) (include "iogrid.epoch" (dict "root" $root "name" $n) | int)) "key" "password") }}
{{- else if $s.stored }}
{{- $out = append $out (dict "file" $n "env" $s.env "path" (printf "%s/shared/user-%s/e1" $area $s.stored) "key" "value") }}
{{- end }}
{{- end }}
{{- toJson $out }}
{{- end }}

{{- /*
iogrid.stores: the servers whose password a workload, or the function test, takes from the SecretProviderClass that
comes with the server, as a JSON list of {name, class, env}. An instance of the catalog makes its password itself and
hands it to its clients in no other way. Arguments: root, name.
*/ -}}
{{- define "iogrid.stores" -}}
{{- $root := .root }}
{{- $uses := (get (include "iogrid.workloads" $root | fromYaml) .name | default dict).uses | default list }}
{{- if eq .name "function-test" }}{{ $uses = list "cache" "events" }}{{ end }}
{{- $out := list }}
{{- range $store, $env := dict "cache" "REDIS_PASSWORD" "events" "NATS_CREDENTIALS" }}
{{- $class := (get $root.Values $store).passwordClass }}
{{- if and $class (has $store $uses) }}{{ $out = append $out (dict "name" $store "class" $class "env" $env) }}{{ end }}
{{- end }}
{{- toJson $out }}
{{- end }}

{{- define "iogrid.epoch" -}}
{{- get (.root.Values.secretsBirth.epochs | default dict) .name | default 1 | int -}}
{{- end }}

{{- /*
iogrid.class: the SecretProviderClass of one database (root, database) or of the files of one workload
(root, name), as JSON {name, spec}. The name ends in a hash of the spec: Helm changes a class only after
the Deployments, so at an update a new pod would mount the old list from a class of the same name and keep
the old passwords. A class with a new name does not exist yet, and the pod waits for it.
*/ -}}
{{- define "iogrid.class" -}}
{{- $root := .root }}
{{- $of := "" }}
{{- $objects := list }}
{{- if .database }}
{{- $of = printf "database-%s" .database }}
{{- $path := (get $root.Values.bindings .database).path }}
{{- range list "type" "provider" "host" "port" "database" "username" "password" "sslmode" "ca.crt" }}
{{- $objects = append $objects (printf "- {objectName: %s, secretPath: %s, secretKey: %s}" . $path .) }}
{{- end }}
{{- else }}
{{- $of = printf "%s-files" .name }}
{{- range include "iogrid.files" (dict "root" $root "name" .name) | fromJsonArray }}
{{- $objects = append $objects (printf "- {objectName: %s, secretPath: %s, secretKey: %s}" .file .path .key) }}
{{- end }}
{{- end }}
{{- $spec := dict "provider" "openbao" "parameters" (dict "openbaoAddress" (include "iogrid.openbao" $root) "roleName" $root.Values.openbao.role "audience" "openbao" "objects" (join "\n" $objects)) }}
{{- $hash := toJson $spec | sha256sum | trunc 10 }}
{{- toJson (dict "name" (printf "%s-%s-%s" $root.Release.Name $of $hash) "spec" $spec) }}
{{- end }}

{{- /* iogrid.aliases: the databases of spec.requires, and `build` for the day the platform binds a ninth one. */ -}}
{{- define "iogrid.aliases" -}}
{{- toJson (dict "required" (list "identity" "providers" "workloads" "antiabuse" "billing" "vpn" "web" "admin") "optional" (list "build")) -}}
{{- end }}

{{- /*
iogrid.settings: every setting of values.yaml, a block with its keys (tests/render.sh compares the two). An empty list:
not looked into. iogrid.gone: those of earlier versions that ended, and what to do instead.
*/ -}}
{{- define "iogrid.settings" -}}
bindings: []
databaseRanges: []
global: []
admins: [emails]
mail: [host, port, sender, tls, username, credential, namespace, podLabels]
alarms: [email]
google: [clientId, credential]
privateBeta: []
blockedDomains: []
cache: [host, port, passwordClass, credential, namespace, podLabels, clientLabels]
events: [host, port, username, passwordClass, credential, namespace, podLabels]
secretsBirth: [epochs]
builds: [enabled, databaseCredential, storageAddress, storageRegion, storageBucket, storagePathStyle, storageKeyIdCredential, storageKeyCredential, storageMegabytes, apiKeyCredential, workspace, user]
credit: [minutesPerDay, openBuilds, buildsPerHour, workspaceOpenBuilds, grantMax, grantsPerDay]
carrierNatAddresses: []
proxy: [enabled, address, certificateCredential, keyCredential]
telemetry: [enabled]
signIn: [issuer, name, enabled]
images: [identity-svc, providers-svc, workloads-svc, antiabuse-svc, billing-svc, gateway-bff, vpn-svc, vpn-gateway, build-gateway, proxy-gateway, web, admin, secrets-birth]
imagePullSecrets: []
route: [hosts, parentRef]
openbao: [address, role]
vpnCountries: []
logLevel: []
telemetryAddress: []
networkPolicy: [internet, kubernetesApi, denyOthers]
resources: [identity-svc, providers-svc, workloads-svc, antiabuse-svc, billing-svc, gateway-bff, vpn-svc, vpn-gateway, build-gateway, proxy-gateway, web, admin, function-test]
{{- end }}
{{- /* iogrid.below: the keys of the blocks inside a block; for images and resources, those of each entry. */ -}}
{{- define "iogrid.below" -}}
images: [repository, tag, digest]
resources: [requests, limits]
route.hosts: [web, api, admin, build]
route.parentRef: [name, namespace, sectionName]
networkPolicy.internet: [cidr, except]
networkPolicy.kubernetesApi: [port, ranges]
{{- end }}
{{- define "iogrid.gone" -}}
imagesDirect: every image comes from where `images` names it, or, once global.imageRegistry is set, through that registry; leave that one empty when it does not have yours
helperImages: the item runs no server of its own any more, and the image of the Job is images.secrets-birth
images.transparency-report: the item writes no such report any more
cache.install: the item brings no cache; order one and name it in cache.host
events.install: the item brings no event server; order one, move the record into it, then name it in events.host (README.md, Move from an installation with its own servers)
events.storage: the volume is that of the event server you order
secretsBirth.install: the Job always runs
transparencyReport: the item writes no such report any more
{{- end }}

{{- /*
iogrid.bound: "true" when the databases are bound, else empty: then no template renders an object.
Once they are, everything else must be there too. What is missing is said at once and in full, because a
half-configured product would start, take customers' traffic and lose the record of it.
*/ -}}
{{- define "iogrid.bound" -}}
{{- $v := .Values }}
{{- $bindings := $v.bindings | default dict }}
{{- if $bindings }}
{{- $no := list }}
{{- $missing := list }}
{{- $settings := include "iogrid.settings" . | fromYaml }}
{{- $gone := include "iogrid.gone" . | fromYaml }}
{{- range $block, $keys := $settings }}
{{- $have := get $v $block }}
{{- if or (not (hasKey $v $block)) (and $keys (not (kindIs "map" $have))) }}{{ $missing = append $missing $block }}
{{- else if $keys }}
{{- /* An empty map of labels or epochs may have been taken out; a value may not. */ -}}
{{- range $key := $keys }}{{ if not (or (hasKey $have $key) (hasSuffix "Labels" $key) (eq $key "epochs")) }}{{ $missing = append $missing (printf "%s.%s" $block $key) }}{{ end }}{{ end }}
{{- range $key, $_ := $have }}{{ if not (has $key $keys) }}{{ $of := printf "%s.%s" $block $key }}{{ $no = append $no (printf "%s is no setting of this item%s" $of (get $gone $of | default "" | printf ": %s" | trimSuffix ": ")) }}{{ end }}{{ end }}
{{- end }}
{{- end }}
{{- /* A slip of the pen further down would leave the default in force without a word. */ -}}
{{- range $where, $keys := include "iogrid.below" . | fromYaml }}
{{- $path := splitList "." $where }}
{{- $block := get $v (first $path) | default dict }}
{{- $blocks := dict }}
{{- if eq (len $path) 2 }}{{ $_ := set $blocks $where (get $block (last $path)) }}
{{- else }}{{ range $name, $one := $block }}{{ $_ := set $blocks (printf "%s.%s" $where $name) $one }}{{ end }}{{ end }}
{{- range $name, $one := $blocks }}
{{- if kindIs "map" $one }}{{ range $key, $_ := $one }}{{ if not (has $key $keys) }}{{ $no = append $no (printf "%s.%s is no setting of this item" $name $key) }}{{ end }}{{ end }}
{{- else }}{{ $no = append $no (printf "%s has to hold %s" $name (join ", " $keys)) }}{{ end }}
{{- end }}
{{- end }}
{{- /* What the platform writes itself is not looked at: openova, and names that begin with an underscore. */ -}}
{{- range $key, $_ := $v }}
{{- if not (or (hasKey $settings $key) (hasPrefix "_" $key) (has $key (list "openova" "secrets-lib"))) }}{{ $no = append $no (printf "%s is no setting of this item%s" $key (get $gone $key | default "" | printf ": %s" | trimSuffix ": ")) }}{{ end }}
{{- end }}
{{- if $missing }}{{ fail (printf "bp-iogrid: these settings are missing: %s. Each has a default in values.yaml. An upgrade with --reuse-values takes the defaults of the version before, which does not know them: use --reset-then-reuse-values, or hand over the whole list of your values." (join ", " $missing)) }}{{ end }}
{{- $aliases := include "iogrid.aliases" . | fromJson }}
{{- $paths := dict }}
{{- range $alias, $_ := $bindings }}
{{- if not (has $alias (concat $aliases.required $aliases.optional)) }}{{ $no = append $no (printf "bindings.%s: the Blueprint requires no database %s" $alias $alias) }}{{ end }}
{{- end }}
{{- range $alias := concat $aliases.required $aliases.optional }}
{{- $b := get $bindings $alias }}
{{- if kindIs "map" $b }}
{{- if ne (printf "%v/%v" $b.capability $b.contract) "postgres/v1" }}{{ $no = append $no (printf "bindings.%s is %v/%v, not postgres/v1" $alias $b.capability $b.contract) }}{{ end }}
{{- /* The platform names it after the alias; whoever installs by hand may have ordered it under another name.
     The namespace is not compared: the store lets a pod read its own alone, and the sample renders in any. */ -}}
{{- if not (regexMatch "^mounted/data/[a-z0-9]([-a-z0-9]*[a-z0-9])?/shared/binding-[a-z0-9]([-a-z0-9]*[a-z0-9])?/e[1-9][0-9]*$" (toString $b.path)) }}{{ $no = append $no (printf "bindings.%s.path %q is not mounted/data/<namespace>/shared/binding-<name>/e<number>" $alias (toString $b.path)) }}
{{- else if hasKey $paths $b.path }}{{ $no = append $no (printf "bindings.%s.path is also bindings.%s.path: each service needs a database of its own" $alias (get $paths $b.path)) }}
{{- else }}{{ $_ := set $paths $b.path $alias }}{{ end }}
{{- if ne (toString $b.mountPath) (printf "/bindings/%s" $alias) }}{{ $no = append $no (printf "bindings.%s.mountPath %q is not /bindings/%s" $alias (toString $b.mountPath) $alias) }}{{ end }}
{{- else if has $alias $aliases.required }}{{ $no = append $no (printf "bindings.%s is missing: all eight databases are needed" $alias) }}
{{- end }}
{{- end }}
{{- /* The name of a Service has at most 63 characters, and the longest one here adds 14. That of an order has at most 42, and
     the platform adds the cluster, for example -rtz-a: every order fits (tests/servers.sh). */ -}}
{{- if gt (len .Release.Name) 48 }}{{ $no = append $no (printf "the name of the release, %s, has more than 48 characters" .Release.Name) }}{{ end }}
{{- /* The name of a Service begins with a letter, and has no dot. The platform takes an order that begins with a digit. */ -}}
{{- if not (regexMatch "^[a-z][a-z0-9-]*$" .Release.Name) }}{{ $no = append $no (printf "the name of the release, %s, has to begin with a letter and may hold small letters, digits and hyphens" .Release.Name) }}{{ end }}
{{- range $name := list "web" "api" "admin" }}
{{- if not (include "iogrid.host" (dict "root" $ "name" $name)) }}{{ $no = append $no (printf "route.hosts.%s: the platform passed no host name for the endpoint %s" $name $name) }}{{ end }}
{{- end }}
{{- range $store := list "cache" "events" }}
{{- $s := get $v $store }}
{{- if not $s.host }}{{ $no = append $no (printf "%s.host is empty: name the server that you ordered for it (README.md, Order it)" $store) }}
{{- else }}
{{- if not $s.podLabels }}{{ $no = append $no (printf "%s.podLabels is empty: the network policies need the labels of its pods" $store) }}{{ end }}
{{- if and $s.passwordClass $s.namespace (ne $s.namespace $.Release.Namespace) }}{{ $no = append $no (printf "%s.passwordClass works in the own namespace alone: for a server in %s store its password and name it in %s.credential" $store $s.namespace $store) }}{{ end }}
{{- if eq (empty $s.passwordClass) (empty $s.credential) }}{{ $no = append $no (printf "%s needs its password from one place: %s.passwordClass, the SecretProviderClass of an instance of the catalog, or %s.credential, the name of a stored password" $store $store $store) }}{{ end }}
{{- end }}
{{- end }}
{{- range $label, $_ := $v.cache.clientLabels }}
{{- if regexMatch "^(app[.]kubernetes[.]io|catalyst[.]openova[.]io)/" $label }}{{ $no = append $no (printf "cache.clientLabels.%s: this label is the chart's own" $label) }}{{ end }}
{{- end }}
{{- if and $v.events.host (not $v.events.username) }}{{ $no = append $no "events.username is empty: the password of the event server is that of a user" }}
{{- else if and $v.events.host (not (regexMatch "^[A-Za-z0-9._-]+$" (toString $v.events.username))) }}{{ $no = append $no (printf "events.username %q: it becomes a part of an address and may hold letters, digits, dots, hyphens and underscores" (toString $v.events.username)) }}{{ end }}
{{- range $block := list "mail" "cache" "events" }}
{{- $s := get $v $block }}
{{- if and $s.host (not (regexMatch "^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?$" (toString $s.host))) }}{{ $no = append $no (printf "%s.host %q is not the name of a host; its port is %s.port" $block (toString $s.host) $block) }}{{ end }}
{{- if not (and (regexMatch "^[1-9][0-9]{0,4}$" (toString $s.port)) (le (int $s.port) 65535)) }}{{ $no = append $no (printf "%s.port is %v, not a port from 1 to 65535" $block $s.port) }}{{ end }}
{{- end }}
{{- if ne (empty $v.mail.username) (empty $v.mail.credential) }}{{ $no = append $no "mail.username and mail.credential belong together: set both or neither" }}{{ end }}
{{- if and $v.alarms.email (not (regexMatch "^[^@\\s,<>]+@[^@\\s,<>]+$" $v.alarms.email)) }}{{ $no = append $no (printf "alarms.email %q is not one e-mail address" $v.alarms.email) }}{{ end }}
{{- if and $v.alarms.email (not $v.mail.host) }}{{ $no = append $no "alarms.email needs mail.host: without a mail server nobody is told of an alarm" }}{{ end }}
{{- range $k, $n := $v.credit }}
{{- if or (lt (int64 $n) 1) (gt (int64 $n) 1000000000) (ne (float64 $n) (int64 $n | float64)) }}{{ $no = append $no (printf "credit.%s is %s, not a whole number from 1 to 1000000000" $k (toJson $n)) }}{{ end }}
{{- end }}
{{- if and $v.mail.username (not $v.mail.tls) }}{{ $no = append $no "mail.tls is off, but the services never send mail.username and its password without encryption: switch it on, or use a server that needs no login" }}{{ end }}
{{- $signIn := include "iogrid.signIn" . | fromJson }}
{{- if and $signIn.issuer (not (regexMatch "^https://([a-z0-9]([a-z0-9-]*[a-z0-9])?[.])+[a-z0-9-]+/realms/[a-z0-9-]+$" $signIn.issuer)) }}{{ $no = append $no (printf "%s is not of the form https://<host>/realms/<realm>" $signIn.from) }}{{ end }}
{{- if and (eq $signIn.from "signIn.issuer") $signIn.on (not (and $signIn.issuer $signIn.name)) }}{{ $no = append $no "signIn.enabled needs signIn.issuer and signIn.name" }}{{ end }}
{{- if ne (empty $v.google.clientId) (empty $v.google.credential) }}{{ $no = append $no "google.clientId and google.credential belong together: set both or neither" }}{{ end }}
{{- if $v.builds.enabled }}
{{- if not (or (hasKey $bindings "build") $v.builds.databaseCredential) }}{{ $no = append $no "builds.enabled needs a database: bindings.build or builds.databaseCredential" }}{{ end }}
{{- range $k := list "storageAddress" "storageBucket" "storageKeyIdCredential" "storageKeyCredential" "apiKeyCredential" "workspace" "user" }}{{ if not (get $v.builds $k) }}{{ $no = append $no (printf "builds.enabled needs builds.%s" $k) }}{{ end }}{{ end }}
{{- if and $v.builds.storageAddress (not (regexMatch "^https://([a-z0-9]([a-z0-9-]*[a-z0-9])?[.])+[a-z0-9-]+/?$" $v.builds.storageAddress)) }}{{ $no = append $no "builds.storageAddress is not of the form https://<host>: the network policy opens port 443 alone" }}{{ end }}
{{- if lt (int $v.builds.storageMegabytes) 500 }}{{ $no = append $no "builds.storageMegabytes is below 500, the largest result of one build" }}{{ end }}
{{- end }}
{{- if $v.proxy.enabled }}
{{- range $k := list "address" "certificateCredential" "keyCredential" }}{{ if not (get $v.proxy $k) }}{{ $no = append $no (printf "proxy.enabled needs proxy.%s" $k) }}{{ end }}{{ end }}
{{- end }}
{{- $secrets := include "iogrid.secretFiles" . | fromYaml }}
{{- range $name, $number := $v.secretsBirth.epochs | default dict }}
{{- if not (get (get $secrets $name | default dict) "generated") }}{{ $no = append $no (printf "secretsBirth.epochs.%s: this installation makes no value of that name" $name) }}
{{- else if not (regexMatch "^[1-9][0-9]*$" (toString $number)) }}{{ $no = append $no (printf "secretsBirth.epochs.%s is %v, not a number from 1 on" $name $number) }}{{ end }}
{{- end }}
{{- range $v.databaseRanges }}
{{- if not (regexMatch "^((25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])[.]){3}(25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])/([89]|[12][0-9]|3[0-2])$" (toString .)) }}{{ $no = append $no (printf "databaseRanges: %q is not an address range with a prefix from /8 to /32, such as 10.20.0.0/16" (toString .)) }}{{ end }}
{{- end }}
{{- with $v.networkPolicy.kubernetesApi }}{{ if kindIs "map" . }}
{{- if not (and (regexMatch "^[1-9][0-9]{0,4}$" (toString .port)) (le (int .port) 65535)) }}{{ $no = append $no (printf "networkPolicy.kubernetesApi.port is %v, not a port from 1 to 65535" .port) }}{{ end }}
{{- if not (and .ranges (kindIs "slice" .ranges)) }}{{ $no = append $no "networkPolicy.kubernetesApi.ranges names no address range: a rule without one opens the way to every address" }}
{{- else }}{{ range .ranges }}{{ if not (regexMatch "^(((25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])[.]){3}(25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])/([12]?[0-9]|3[0-2])|[0-9a-fA-F:]*:[0-9a-fA-F:]*/([1-9]?[0-9]|1[01][0-9]|12[0-8]))$" (toString .)) }}{{ $no = append $no (printf "networkPolicy.kubernetesApi.ranges: %q is no address range; one address alone is 192.0.2.10/32" (toString .)) }}{{ end }}{{ end }}{{ end }}
{{- end }}{{ end }}
{{- range $v.carrierNatAddresses }}
{{- if not (regexMatch "^((25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])[.]){3}(25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])(/([89]|[12][0-9]|3[0-2]))?$" (toString .)) }}{{ $no = append $no (printf "carrierNatAddresses: %q is neither an address nor a range such as 203.0.113.0/24" (toString .)) }}
{{- else if regexMatch "^(0|10|127|169[.]254|192[.]168|172[.](1[6-9]|2[0-9]|3[01])|100[.](6[4-9]|[7-9][0-9]|1[01][0-9]|12[0-7]))[.]" (toString .) }}{{ $no = append $no (printf "carrierNatAddresses: %q is private, so it is a load balancer and no carrier: homes would be told a wrong address" (toString .)) }}{{ end }}
{{- end }}
{{- range $f, $s := $secrets }}
{{- if and $s.stored (not (regexMatch "^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$" $s.stored)) }}{{ $no = append $no (printf "%q is not the name of a stored credential: at most 40 small letters, digits and hyphens" $s.stored) }}{{ end }}
{{- end }}
{{- if $no }}{{ fail (printf "bp-iogrid: this installation is not complete:\n  - %s" (join "\n  - " (uniq $no))) }}{{ end -}}
true
{{- end }}
{{- end }}

{{- /* iogrid.host: a public host name. Arguments: root, name (web, api, admin, build). */ -}}
{{- define "iogrid.host" -}}
{{- $name := .name }}
{{- $host := get .root.Values.route.hosts $name }}
{{- range $e := dig "openova" "endpoints" list (.root.Values | toJson | fromJson) }}
{{- if and (not $host) (eq (toString $e.name) $name) }}{{ $host = $e.hostname }}{{ end }}
{{- end }}
{{- if and (not $host) (eq $name "build") }}{{ $host = printf "build-%s" (include "iogrid.host" (dict "root" .root "name" "web")) }}{{ end }}
{{- if and $host (not (regexMatch "^([a-z0-9]([a-z0-9-]*[a-z0-9])?[.])+[a-z0-9-]+$" $host)) }}{{ fail (printf "bp-iogrid: route.hosts.%s: %q is not a host name" $name $host) }}{{ end }}
{{- $host }}
{{- end }}

{{- define "iogrid.selector" -}}
app.kubernetes.io/name: bp-iogrid
app.kubernetes.io/instance: {{ .root.Release.Name }}
app.kubernetes.io/component: {{ .name }}
{{- end }}

{{- /* iogrid.labels: the labels of every object. Arguments: root, name (the workload it belongs to). */ -}}
{{- define "iogrid.labels" -}}
{{ include "iogrid.selector" . }}
app.kubernetes.io/version: {{ .root.Chart.AppVersion | quote }}
app.kubernetes.io/part-of: iogrid
app.kubernetes.io/managed-by: {{ .root.Release.Service }}
catalyst.openova.io/blueprint: bp-iogrid
{{- end }}

{{- /* iogrid.clientLabels: a label is text, also when somebody writes --set …=true. */ -}}
{{- define "iogrid.clientLabels" -}}
{{- range $label, $value := .Values.cache.clientLabels }}
{{ $label }}: {{ toString $value | quote }}
{{- end }}
{{- end }}

{{- /*
iogrid.image: the full public name of an image. With global.imageRegistry, for a cluster that pulls everything through
a registry of its own, the copy there: an image of the platform under its own path, any other one of ghcr.io below
proxy-ghcr/, one of docker.io below proxy-dockerhub/. Arguments: root, name.
*/ -}}
{{- define "iogrid.image" -}}
{{- $i := get .root.Values.images .name }}
{{- $repository := $i.repository }}
{{- with .root.Values.global.imageRegistry }}
{{- $path := rest (splitList "/" $repository) | join "/" }}
{{- if hasPrefix "docker.io/" $repository }}{{ $path = printf "proxy-dockerhub/%s" $path }}
{{- else if and (hasPrefix "ghcr.io/" $repository) (not (hasPrefix "openova-io/" $path)) }}{{ $path = printf "proxy-ghcr/%s" $path }}{{ end }}
{{- $repository = printf "%s/%s" (trimSuffix "/" .) $path }}
{{- end }}
{{- printf "%s:%s" $repository ($i.tag | default .root.Chart.AppVersion | toString) }}{{ with $i.digest }}@{{ . }}{{ end }}
{{- end }}

{{- /* iogrid.openbao: the address the files are fetched from. */ -}}
{{- define "iogrid.openbao" -}}
{{- .Values.openbao.address | default (include "openova.openbao.address" .) }}
{{- end }}

{{- define "iogrid.podSecurity" -}}
runAsNonRoot: true
runAsUser: 65532
runAsGroup: 65532
fsGroup: 65532
seccompProfile: {type: RuntimeDefault}
{{- end }}

{{- define "iogrid.containerSecurity" -}}
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
capabilities: {drop: [ALL]}
{{- end }}

{{- /*
iogrid.podSpec: what every pod of the release has in common. Arguments: root, name; account (default: name).
*/ -}}
{{- define "iogrid.podSpec" -}}
serviceAccountName: {{ .root.Release.Name }}-{{ .account | default .name }}
{{- if include "iogrid.reads" . }}
# To read the keys of the cluster, which every account may. The account has no other right.
automountServiceAccountToken: true
{{- else }}
# This one never talks to the Kubernetes API.
automountServiceAccountToken: false
{{- end }}
enableServiceLinks: false
{{- with .root.Values.imagePullSecrets }}
imagePullSecrets: {{- toYaml . | nindent 2 }}
{{- end }}
securityContext: {{- include "iogrid.podSecurity" . | nindent 2 }}
{{- end }}

{{- /*
iogrid.signIn: the sign-in at the platform, as JSON: issuer, client, name (the text on the button), on, and from,
the setting that names the issuer. By hand it is signIn.* of the values. For an order it is openova.identity,
the realm of the Organization: the application controller alone writes it, once the realm is ready, and takes
one out that an order names. It needs no second step, because an order has the time to wait for the Secret of
the client. Its client is named after the namespace too: the Organizations of the platform itself share one realm.
The platform takes 63 characters for that name. A longer one is cut and ends in a short sum of the whole, so it is
the same at every update and nobody else's. It is a name and no secret: it stands in the address of the sign-in page.
*/ -}}
{{- define "iogrid.signIn" -}}
{{- $hand := .Values.signIn }}
{{- $issuer := dig "openova" "identity" "issuerURL" "" (.Values | toJson | fromJson) }}
{{- if or $hand.issuer (not $issuer) }}
{{- dict "issuer" $hand.issuer "client" .Release.Name "name" $hand.name "on" $hand.enabled "from" "signIn.issuer" | toJson }}
{{- else }}
{{- $client := printf "%s-%s" .Release.Namespace .Release.Name }}
{{- if gt (len $client) 63 }}{{ $client = printf "%s-%s" ($client | trunc 52 | trimSuffix "-") (printf "%s/%s" .Release.Namespace .Release.Name | sha256sum | trunc 10) }}{{ end }}
{{- dict "issuer" $issuer "client" $client "name" $hand.name "on" true "from" "openova.identity.issuerURL" | toJson }}
{{- end }}
{{- end }}

{{- /* iogrid.signsIn: not empty for a workload that signs people in at the platform. Arguments: root, name. */ -}}
{{- define "iogrid.signsIn" -}}
{{- $w := get (include "iogrid.workloads" .root | fromYaml) .name | default dict }}
{{- if and (include "iogrid.signIn" .root | fromJson).on (has "sign-in" ($w.uses | default list)) }}true{{ end }}
{{- end }}

{{- /* iogrid.mounts and iogrid.volumes: the secret files, the database binding, the tokens and /tmp. Arguments: root, name; database. */ -}}
{{- define "iogrid.mounts" -}}
{{- if include "iogrid.files" . | fromJsonArray }}
- {name: files, mountPath: /var/run/secrets/iogrid, readOnly: true}
{{- end }}
{{- range include "iogrid.stores" . | fromJsonArray }}
- {name: {{ .name }}, mountPath: /var/run/secrets/iogrid-{{ .name }}, readOnly: true}
{{- end }}
{{- with .database }}
- {name: database, mountPath: {{ printf "/bindings/%s" . }}, readOnly: true}
{{- end }}
{{- if include "iogrid.signsIn" . }}
- {name: sign-in, mountPath: /var/run/secrets/iogrid-sign-in, readOnly: true}
{{- end }}
{{- if (get (include "iogrid.workloads" .root | fromYaml) .name | default dict).shows }}
- {name: workload, mountPath: /var/run/secrets/iogrid-workload, readOnly: true}
{{- end }}
- {name: tmp, mountPath: /tmp}
{{- end }}

{{- define "iogrid.volumes" -}}
{{- if include "iogrid.files" . | fromJsonArray }}
- name: files
  csi:
    driver: secrets-store.csi.k8s.io
    readOnly: true
    volumeAttributes: {secretProviderClass: {{ get (include "iogrid.class" (dict "root" .root "name" .name) | fromJson) "name" }}}
{{- end }}
{{- range include "iogrid.stores" . | fromJsonArray }}
- name: {{ .name }}
  csi:
    driver: secrets-store.csi.k8s.io
    readOnly: true
    volumeAttributes: {secretProviderClass: {{ .class }}}
{{- end }}
{{- with .database }}
- name: database
  csi:
    driver: secrets-store.csi.k8s.io
    readOnly: true
    volumeAttributes: {secretProviderClass: {{ get (include "iogrid.class" (dict "root" $.root "database" .) | fromJson) "name" }}}
{{- end }}
{{- if include "iogrid.signsIn" . }}
# The one Kubernetes Secret of the product: the platform's bridge hands a client's secret over in no other way.
- name: sign-in
  secret:
    secretName: {{ .root.Release.Name }}-oidc
    defaultMode: 0440
    items: [{key: client-secret, path: client-secret}]
{{- end }}
{{- with (get (include "iogrid.workloads" .root | fromYaml) .name | default dict).shows }}
# Which service this is: one token for each service it shows that, good there alone and for ten minutes.
- name: workload
  projected:
    sources:
      {{- range . }}
      - serviceAccountToken: {audience: iogrid/{{ . }}, path: {{ . }}, expirationSeconds: 600}
      {{- end }}
{{- end }}
- {name: tmp, emptyDir: {}}
{{- end }}

{{- /* iogrid.address: http://<release>-<name>:<port> of a workload. Arguments: root, name. */ -}}
{{- define "iogrid.address" -}}
http://{{ .root.Release.Name }}-{{ .name }}:8080
{{- end }}

{{- /* iogrid.eventsAddress and iogrid.cacheAddress: without the password, which is in a file. */ -}}
{{- define "iogrid.eventsAddress" -}}
nats://{{ .Values.events.username }}@{{ .Values.events.host }}:{{ int .Values.events.port }}
{{- end }}
{{- define "iogrid.cacheAddress" -}}
redis://{{ .Values.cache.host }}:{{ int .Values.cache.port }}/0
{{- end }}

{{- /*
iogrid.routes: the closed list of what is public, by host. Whatever is not here is closed, also for a
service that has an open path: the services trust their callers inside the release. Never publish a
prefix of a service. tests/routes.sh holds the other half, the paths that must be open and closed.
*/ -}}
{{- define "iogrid.routes" -}}
web:
  - service: web
    paths: [{PathPrefix: /}]
admin:
  - service: admin
    paths: [{PathPrefix: /}]
api:
  # The two streams of a provider machine, open for days, what it reports, and the files of its builds.
  - service: workloads-svc
    paths:
      - {Exact: /iogrid.workloads.v1.WorkloadDispatchService/Dispatch}
      - {RegularExpression: "^/v1/providers/[^/]+/assigned-workloads(/[^/]+/(status|logs|source|artifacts/[^/]+))?$"}
  - service: providers-svc
    paths:
      - {Exact: /iogrid.providers.v1.SchedulingService/StreamHeartbeats}
      - {Exact: /api/v1/providers/pair}
      # Tells a home the address it comes from; without it the home offers neither proxy nor VPN.
      - {Exact: /api/v1/providers/address}
      - {RegularExpression: "^/api/v1/providers/[^/]+/capabilities$"}
  - service: vpn-svc
    paths:
      - {RegularExpression: "^/v1/vpn/regions(/[^/]+/providers)?$"}
      - {RegularExpression: "^/v1/vpn/sessions(/[^/]+(/(confirm|refresh|terminate|failover|heartbeat|bind-provider|bind-customer-wg-key))?)?$"}
      - {RegularExpression: "^/v1/vpn/customers/[^/]+/sessions(/terminate-all)?$"}
      - {RegularExpression: "^/v1/vpn/providers/[^/]+/(register|candidates|health|offline|assigned-sessions|bound-sessions)$"}
  - service: identity-svc
    paths:
      - {Exact: /v1/auth/magic-link/request}
      - {Exact: /v1/auth/magic-link/complete}
      - {Exact: /v1/auth/refresh}
      - {Exact: /v1/auth/sign-out}
  # gateway-bff checks every caller itself: its whole purpose is to be public.
  - service: gateway-bff
    paths:
      - {Exact: /healthz}
      - {PathPrefix: /api/v1}
      - {PathPrefix: /status}
build:
  # While builds are off gateway-bff answers here, and says that they are.
  - service: {{ ternary "build-gateway" "gateway-bff" .Values.builds.enabled }}
    paths:
      - {Exact: /v1/xcode-versions}
      - {RegularExpression: "^/v1/builds(/[^/]+(/logs|/source|/lease|/artifacts/[^/]+|/install-links(/[0-9a-f]{32})?)?)?$"}
      # An iPhone installs, renews and removes a finished app with these two. It has no API key: the link, and then the key
      # that it gets for it, are the right, and both stand in the body or in a header, never in the address.
      - {Exact: /v1/install-links/lookup}
      - {RegularExpression: "^/v1/installs(/events|/current(/app|/rights)?)?$"}
{{- end }}
