#!/usr/bin/env bash
# bp-iogrid chart test: bash products/iogrid/chart/tests/render.sh [<chart dir>]
#
# D  Nothing bound: no object at all, and a sentence that says so. The defaults of configSchema are those of values.yaml,
#    what it requires has none, the schema is closed, no part of it is about paying somebody, and what is off by default
#    is shown in the form. The list of settings in the chart is that of values.yaml.
# C  A complete installation (ci/render-values.yaml): the objects by kind; the two workloads that wait
#    for something at 0 replicas; two pods, spread and with a disruption budget, for the three services that
#    may have them and for nobody else; measurements announced where there are some; every container, also an init container, with an image by its
#    full public name, requests, limits, the restricted security context, a user that is not root and, in a Deployment, probes; no Secret
#    object and no secret in an environment; every file a variable names is mounted, and every mounted
#    file is named; the tokens with which the services show who they are, as in the table SHOWS, and nobody else with a token
#    of the Kubernetes API than those who check them; the birth Job writes exactly the paths that pods read; no cache and no event server of
#    its own. The settings that are empty are those of the table NONE.
# U  A change reaches the pods that read it, and no other: a new password, a new binding, another event
#    server, another configuration.
# O  Everything on: the same rules hold, and each workload has exactly the database and the secret files of the
#    table WHAT and the settings of the table SETTINGS; the same with a cache and an event server whose passwords
#    are stored, and with the images of a registry of one's own.
# S  Sign-in at the platform. By hand: an issuer registers the release and changes no pod; `enabled` gives web and
#    admin, and nobody else, the client and its secret as a file. For an order: the realm that the platform writes
#    does both at once, and never against an issuer given by hand. A name of the client that is too long for the platform is cut.
# N  The release may have another name than `grid`, up to 48 characters: every name and label fits, and those who show
#    who they are do it under the accounts that the receivers know. It begins with a letter.
# R  An incomplete or contradictory installation is refused, all of it in one message.
# Needs helm, yq (mikefarah) and jq.
set -euo pipefail

CHART="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
CI="$CHART/ci/render-values.yaml"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
bad=0
ok() { echo "ok   $1"; }
fail() { echo "FAIL $1" >&2; bad=1; }
# same <what> <expected> <seen>
same() { if [ "$2" = "$3" ]; then ok "$1"; else fail "$1"; diff <(printf '%s\n' "$2") <(printf '%s\n' "$3") | sed 's/^/     /' >&2 || true; fi; }
# none <what> <json file> <jq program that names every offender>
none() {
  local out
  out="$(jq -r "$3" "$2")"
  if [ -z "$out" ]; then ok "$1"; else fail "$1"; printf '%s\n' "$out" | sed 's/^/     /' >&2; fi
}
# render <file> [helm arguments]: the objects as one JSON list. The names of the SecretProviderClasses end in
# a hash of their content; <file> has them without it, <file>.raw as they are.
render() {
  local to="$1"; shift
  helm template "${RELEASE:-grid}" "${FROM:-$CHART}" -n default "$@" > "$TMP/raw.yaml"
  yq -o=json -I=0 '.' "$TMP/raw.yaml" | jq -s 'map(select(. != null))' > "$to.raw"
  jq 'def bare: sub("-[0-9a-f]{10}$"; ""); (.[] | select(.kind == "SecretProviderClass") | .metadata.name) |= bare
    | (.. | objects | select(has("secretProviderClass")) | .secretProviderClass) |= bare' "$to.raw" > "$to"
}
# born <what> <file>: what the Job writes into the store, against what the pods read there
born() {
  same "$1: the birth Job writes every path that a pod reads, under the key it reads" \
    "$(jq -r '[.[] | select(.kind == "SecretProviderClass") | .spec.parameters.objects | split("\n")[] | capture("secretPath: (?<p>[^,]+), secretKey: (?<k>[^}]+)") | select(.p | test("/shared/(binding|user)-") | not) | "\(.p) \(.k)"] | unique[]' "$2")" \
    "$(jq -r '[.[] | select(.kind == "ConfigMap" and .data.plan != null) | .data.plan | split("\n")[] | select(. != "") | split(" ") | "mounted/data/\(.[0]) \(.[5] // "password")"] | unique[]' "$2")"
}
# restarted <file> <file>: the Deployments whose pods the change from the first to the second replaces
restarted() {
  jq -rn --slurpfile a "$1.raw" --slurpfile b "$2.raw" 'def pods: [.[0][] | select(.kind == "Deployment") | {key: .metadata.name, value: .spec.template}] | from_entries;
    ($a | pods) as $x | ($b | pods) as $y | [$x + $y | keys[] | select($x[.] != $y[.])] | join(" ")'
}
# refused <what> <text of the message> [helm arguments]
refused() {
  local what="$1" text="$2"; shift 2
  if helm template "${RELEASE:-grid}" "$CHART" -n default "$@" > /dev/null 2> "$TMP/err"; then fail "$what: rendered"; return; fi
  if grep -qF -- "$text" "$TMP/err"; then ok "$what"; else fail "$what: another message"; sed 's/^/     /' "$TMP/err" >&2; fi
}

# All containers of all pod templates, with what the rules below need.
PODS='def pods: .[] | . as $o
  | ({Deployment: .spec.template, CronJob: .spec.jobTemplate.spec.template, Job: .spec.template, Pod: .}[.kind] // empty)
  | {kind: $o.kind, name: $o.metadata.name, spec: .spec, labels: .metadata.labels};
def containers: pods | . as $p | (((.spec.initContainers // []) + .spec.containers)[]) | {pod: $p, c: .};
def ours: select(.pod.name | test("secrets-birth") | not);
'
# Who shows whom which service he is, and whose account stands for whom. Written by hand from the services' code.
SHOWS="admin gateway-bff
build-gateway billing-svc workloads-svc
gateway-bff billing-svc build-gateway identity-svc
web gateway-bff identity-svc
workloads-svc build-gateway"
READERS="$(printf '%s\n' "$SHOWS" | cut -d' ' -f2- | tr ' ' '\n' | LC_ALL=C sort -u)"
ACCOUNTS="admin=grid-admin build-gateway=grid-build-gateway gateway-bff=grid-gateway-bff web=grid-web workloads-svc=grid-workloads-svc"
# Which database and which secret files each workload has, with everything switched on; class/ is the class that comes
# with the cache or the event server. Written by hand: a line that changes here gives a workload more, or less, than it had.
WHAT="admin admin-session app-mail-password database/admin google-secret service-token
antiabuse-svc class/grid-cache-rtz-a-valkey-password class/grid-events-rtz-a-nats-client database/antiabuse
billing-svc class/grid-events-rtz-a-nats-client database/billing mail-password service-token
build-gateway build-api-key build-database build-secrets-key build-storage-id build-storage-secret class/grid-events-rtz-a-nats-client dispatch-token identity-internal service-token
function-test class/grid-cache-rtz-a-valkey-password class/grid-events-rtz-a-nats-client service-token
gateway-bff service-token
identity-svc class/grid-cache-rtz-a-valkey-password database/identity google-secret identity-internal jwt-signing mail-password service-token
providers-svc class/grid-events-rtz-a-nats-client database/providers service-token
proxy-gateway class/grid-cache-rtz-a-valkey-password class/grid-events-rtz-a-nats-client proxy-certificate proxy-key service-token
vpn-gateway
vpn-svc class/grid-events-rtz-a-nats-client database/vpn service-token
web app-mail-password database/web google-secret service-token web-session
workloads-svc database/workloads dispatch-token service-token"
# What each workload is told with everything switched on, written by hand from what the services read.
# X=@<name> is an entry of SETTINGS_FILES, a secret file, @cache/password the one of the cache; ><name> is the address of a workload of this release. A line that is missing or
# different here is a service that uses a default of its own: another address, no login, no limit.
SETTINGS="$(cat <<'END'
admin
  DATABASE_BINDING_DIR=/bindings/admin LOG_LEVEL=warn
  IOGRID_SERVICE_TOKEN=@service-token AUTH_SECRET=@admin-session EMAIL_SERVER_PASSWORD=@app-mail-password GOOGLE_CLIENT_SECRET=@google-secret
  AUTH_TRUST_HOST=true AUTH_URL=https://admin-grid.acme.example.org GOOGLE_CLIENT_ID=client
  EMAIL_SERVER_HOST=mail.example.org EMAIL_SERVER_PORT=2587 EMAIL_SERVER_USER=grid EMAIL_FROM=no-reply@grid.acme.example.org
  IOGRID_ADMIN_EMAILS=operator@example.org,second@example.org IOGRID_ADMIN_HOST=admin-grid.acme.example.org IOGRID_SITE_URL=https://grid.acme.example.org
  IOGRID_GATEWAY_BFF_URL=>gateway-bff IOGRID_PROVIDERS_RPC_URL=>providers-svc
antiabuse-svc
  DATABASE_BINDING_DIR=/bindings/antiabuse LOG_LEVEL=warn BLOCK_DOMAINS=one.example.org,*.two.example.org
  REDIS_URL=redis://grid-cache-rtz-a-valkey:6379/0 REDIS_PASSWORD=@cache/password NATS_URL=nats://product@grid-events-rtz-a-nats:4222 NATS_CREDENTIALS=@events/password
billing-svc
  DATABASE_BINDING_DIR=/bindings/billing LOG_LEVEL=warn WEB_BASE_URL=https://grid.acme.example.org IOGRID_SERVICE_TOKEN=@service-token
  NATS_URL=nats://product@grid-events-rtz-a-nats:4222 NATS_CREDENTIALS=@events/password
  IOGRID_CREDIT_MINUTES_PER_DAY=1201 IOGRID_CREDIT_OPEN_BUILDS=11 IOGRID_CREDIT_BUILDS_PER_HOUR=101 IOGRID_CREDIT_WORKSPACE_OPEN_BUILDS=21
  IOGRID_CREDIT_GRANT_MAX=1000001 IOGRID_CREDIT_GRANTS_PER_DAY=1000000000 IOGRID_ALARM_MAIL_TO=alarms@example.org
  SMTP_HOST=mail.example.org SMTP_PORT=2587 SMTP_USERNAME=grid SMTP_PASSWORD=@mail-password SMTP_STARTTLS=true SMTP_FROM=no-reply@grid.acme.example.org
build-gateway
  DATABASE_URL=@build-database LOG_LEVEL=warn IOGRID_SERVICE_TOKEN=@service-token IDENTITY_INTERNAL_TOKEN=@identity-internal
  BUILD_GATEWAY_DISPATCH_TOKEN=@dispatch-token BUILD_GATEWAY_STATIC_API_KEY=@build-api-key
  BUILD_GATEWAY_STATIC_WORKSPACE=11111111-1111-4111-8111-111111111111 BUILD_GATEWAY_STATIC_USER=22222222-2222-4222-8222-222222222222
  BUILD_GATEWAY_S3_ENDPOINT=https://objects.example.org BUILD_GATEWAY_S3_BUCKET=grid-builds BUILD_GATEWAY_S3_REGION=region-1 BUILD_GATEWAY_S3_PATH_STYLE=false
  BUILD_GATEWAY_S3_ACCESS_KEY_ID=@build-storage-id BUILD_GATEWAY_S3_SECRET_ACCESS_KEY=@build-storage-secret BUILD_GATEWAY_SECRETS_KEY=@build-secrets-key
  BUILD_GATEWAY_MAX_STORED_MB=6000 BUILD_GATEWAY_INSTALL_BASE_URL=https://grid.acme.example.org GOMEMLIMIT=400MiB NATS_URL=nats://product@grid-events-rtz-a-nats:4222 NATS_CREDENTIALS=@events/password
  IDENTITY_SVC_URL=>identity-svc PROVIDERS_SVC_URL=>providers-svc WORKLOADS_SVC_URL=>workloads-svc BILLING_SVC_URL=>billing-svc
gateway-bff
  LOG_LEVEL=warn IOGRID_SERVICE_TOKEN=@service-token
  IDENTITY_SVC_URL=>identity-svc PROVIDERS_SVC_URL=>providers-svc WORKLOADS_SVC_URL=>workloads-svc ANTIABUSE_SVC_URL=>antiabuse-svc
  BILLING_SVC_URL=>billing-svc VPN_SVC_URL=>vpn-svc VPN_GATEWAY_URL=>vpn-gateway BUILD_GATEWAY_URL=>build-gateway TELEMETRY_SVC_URL=>telemetry-svc
  JWKS_URL=>identity-svc/v1/.well-known/jwks.json JWT_ISSUER=https://api-grid.acme.example.org/identity
  CORS_ALLOWED_ORIGINS=https://grid.acme.example.org PROXY_ENDPOINT=proxy.example.org:443 BUILDS_OFF=false
identity-svc
  DATABASE_BINDING_DIR=/bindings/identity LOG_LEVEL=warn
  IOGRID_SERVICE_TOKEN=@service-token IDENTITY_INTERNAL_TOKEN=@identity-internal JWT_SIGNING_SECRET=@jwt-signing
  REDIS_URL=redis://grid-cache-rtz-a-valkey:6379/0 REDIS_PASSWORD=@cache/password
  BASE_URL=https://api-grid.acme.example.org JWT_ISSUER=https://api-grid.acme.example.org/identity ALLOWED_RETURN_HOSTS=grid.acme.example.org
  SMTP_HOST=mail.example.org SMTP_PORT=2587 SMTP_USERNAME=grid SMTP_PASSWORD=@mail-password SMTP_STARTTLS=true
  SMTP_FROM=no-reply@grid.acme.example.org SMTP_FROM_NAME=ioGrid
  GOOGLE_CLIENT_ID=client GOOGLE_CLIENT_SECRET=@google-secret GOOGLE_REDIRECT_URL=https://grid.acme.example.org/api/auth/callback/google
providers-svc
  DATABASE_BINDING_DIR=/bindings/providers LOG_LEVEL=warn IOGRID_SERVICE_TOKEN=@service-token CARRIER_NAT_ADDRESSES=203.0.113.7,198.51.100.0/24
  NATS_URL=nats://product@grid-events-rtz-a-nats:4222 NATS_CREDENTIALS=@events/password
proxy-gateway
  LOG_LEVEL=warn LISTEN_ADDR=:8443 IOGRID_SERVICE_TOKEN=@service-token
  TLS_CERT_PATH=/var/run/secrets/iogrid/proxy-certificate TLS_KEY_PATH=/var/run/secrets/iogrid/proxy-key
  REDIS_URL=redis://grid-cache-rtz-a-valkey:6379/0 REDIS_PASSWORD=@cache/password NATS_URL=nats://product@grid-events-rtz-a-nats:4222 NATS_CREDENTIALS=@events/password
  ANTIABUSE_SVC_URL=>antiabuse-svc WORKLOADS_SVC_URL=>workloads-svc BILLING_SVC_URL=>billing-svc
vpn-gateway
  LOG_LEVEL=warn WG_LISTEN_ENABLE=true SUPPORTED_COUNTRIES=US,DE BLOCKLIST_FILE=/etc/iogrid/blocklist.txt
vpn-svc
  DATABASE_BINDING_DIR=/bindings/vpn LOG_LEVEL=warn IOGRID_SERVICE_TOKEN=@service-token
  NATS_URL=nats://product@grid-events-rtz-a-nats:4222 NATS_CREDENTIALS=@events/password PROVIDERS_SVC_URL=>providers-svc BILLING_SVC_URL=>billing-svc
web
  DATABASE_BINDING_DIR=/bindings/web LOG_LEVEL=warn
  IOGRID_SERVICE_TOKEN=@service-token AUTH_SECRET=@web-session EMAIL_SERVER_PASSWORD=@app-mail-password GOOGLE_CLIENT_SECRET=@google-secret
  AUTH_TRUST_HOST=true AUTH_URL=https://grid.acme.example.org GOOGLE_CLIENT_ID=client
  EMAIL_SERVER_HOST=mail.example.org EMAIL_SERVER_PORT=2587 EMAIL_SERVER_USER=grid EMAIL_FROM=no-reply@grid.acme.example.org
  IOGRID_API_URL=https://api-grid.acme.example.org PROXY_ENDPOINT=proxy.example.org:443
  IOGRID_GATEWAY_BFF_URL=>gateway-bff IOGRID_IDENTITY_SVC_URL=>identity-svc IOGRID_PRIVATE_BETA=true
workloads-svc
  DATABASE_BINDING_DIR=/bindings/workloads LOG_LEVEL=warn IOGRID_SERVICE_TOKEN=@service-token BUILD_GATEWAY_DISPATCH_TOKEN=@dispatch-token
  GOMEMLIMIT=400MiB PROVIDERS_SVC_URL=>providers-svc FORWARDER_LISTEN_ADDR=:9091 WORKLOADS_SVC_PROVIDER_ENDPOINT=grid-workloads-svc:9091 BUILD_GATEWAY_INTERNAL_URL=>build-gateway
END
)"
# The settings that are empty in an installation without mail server, Google, blocked domains and the two
# that wait. Each of these services was read: it takes empty for none. One that takes empty for a default
# of its own, such as identity-svc its SMTP_HOST, must never stand here.
NONE="admin EMAIL_SERVER_HOST EMAIL_SERVER_USER GOOGLE_CLIENT_ID
antiabuse-svc BLOCK_DOMAINS
billing-svc IOGRID_ALARM_MAIL_TO
build-gateway BUILD_GATEWAY_S3_BUCKET BUILD_GATEWAY_S3_ENDPOINT BUILD_GATEWAY_STATIC_USER BUILD_GATEWAY_STATIC_WORKSPACE
gateway-bff PROXY_ENDPOINT
identity-svc GOOGLE_CLIENT_ID SMTP_USERNAME
web EMAIL_SERVER_HOST EMAIL_SERVER_USER GOOGLE_CLIENT_ID PROXY_ENDPOINT"
# What the cache and the event server of the sample bring: a class with one file, `password`.
THEIRS='def theirs: {cache: "grid-cache-rtz-a-valkey-password", events: "grid-events-rtz-a-nats-client"};
'
CLASSES='([.[] | select(.kind == "SecretProviderClass") | {key: .metadata.name, value: .spec.parameters.objects}] | from_entries) as $objects'

rules() { # <name of the render> <json file>
  local n="$1" f="$2"
  none "$n: every image has its full public name and a tag" "$f" "$PODS"'containers
    | select(.c.image | (test("^(ghcr[.]io/openova-io/openova/iogrid-[a-z-]+|docker[.]io/curlimages/curl):[^:@]+(@sha256:[0-9a-f]{64})?$") | not) or test(":latest(@|$)")) | "\(.pod.name)/\(.c.name): \(.c.image)"'
  none "$n: every container has requests and limits" "$f" "$PODS"'containers
    | select([.c.resources.requests.cpu, .c.resources.requests.memory, .c.resources.limits.cpu, .c.resources.limits.memory] | any(. == null))
    | "\(.pod.name)/\(.c.name)"'
  none "$n: no container asks for more than its limit" "$f" "$PODS"'def cpu: if endswith("m") then rtrimstr("m") | tonumber else tonumber * 1000 end;
    def memory: if endswith("Gi") then rtrimstr("Gi") | tonumber * 1024 else rtrimstr("Mi") | tonumber end;
    containers | .c.resources as $r | select(($r.requests.cpu | tostring | cpu) > ($r.limits.cpu | tostring | cpu) or ($r.requests.memory | memory) > ($r.limits.memory | memory))
    | "\(.pod.name)/\(.c.name): \($r.requests) of \($r.limits)"'
  none "$n: what a service may use for its data is below its memory limit" "$f" "$PODS"'containers | .pod.name as $p | (.c.env // [] | .[] | select(.name == "GOMEMLIMIT") | .value | rtrimstr("MiB") | tonumber) as $go
    | (.c.resources.limits.memory | if endswith("Gi") then (rtrimstr("Gi") | tonumber * 1024) else (rtrimstr("Mi") | tonumber) end) as $max | select($go * 1.2 > $max) | "\($p): \($go) of \($max)"'
  none "$n: every container is restricted" "$f" "$PODS"'containers
    | select((.c.securityContext.allowPrivilegeEscalation != false) or (.c.securityContext.readOnlyRootFilesystem != true)
        or (.c.securityContext.capabilities.drop != ["ALL"]) or (.pod.spec.securityContext.runAsNonRoot != true)
        or (.pod.spec.securityContext.seccompProfile.type != "RuntimeDefault")) | "\(.pod.name)/\(.c.name)"'
  # The files of the mounts belong to the group: without it, or as another user, no service can read them.
  none "$n: every pod runs as the one user without rights, in his group" "$f" "$PODS"'pods | select(.name | test("secrets-birth") | not)
    | [.spec.securityContext | .runAsUser, .runAsGroup, .fsGroup] as $who | select($who != [65532, 65532, 65532]) | "\(.name): \($who)"'
  none "$n: no pod gets the addresses of its neighbours as variables" "$f" "$PODS"'pods | select(.name | test("secrets-birth") | not) | select(.spec.enableServiceLinks != false) | .name'
  none "$n: every Deployment keeps three old versions for a way back" "$f" '.[] | select(.kind == "Deployment" and .spec.revisionHistoryLimit != 3) | .metadata.name'
  # Alive is the process; ready is the process with its database.
  none "$n: every service answers three probes, and is ready only with its database" "$f" "$PODS"'containers | select(.pod.kind == "Deployment")
    | [.c.livenessProbe, .c.readinessProbe, .c.startupProbe | .httpGet.path, .httpGet.port] as $seen | select($seen != ["/healthz", "http", "/readyz", "http", "/healthz", "http"]) | "\(.pod.name): \($seen)"'
  none "$n: every probe and every Service meets a port of the pod" "$f" "$PODS"'. as $all
    | ([pods | {labels, ports: [.spec.containers[].ports[]?.name]}]) as $pods
    | (containers | . as $x | (.c.livenessProbe, .c.readinessProbe, .c.startupProbe) | select(. != null) | .httpGet.port as $p
        | select([$x.c.ports[]?.name] | index($p) | not) | "\($x.pod.name): probe at \($p)"),
      ($all[] | select(.kind == "Service") | . as $s | [$pods[] | select(.labels as $l | $s.spec.selector | to_entries | all($l[.key] == .value))] as $to
        | if ($to | length) != 1 then "\($s.metadata.name) selects \($to | length) kinds of pods" else $s.spec.ports[].targetPort | select(. as $p | $to[0].ports | index($p) | not) | "\($s.metadata.name): port \(.)" end)'
  none "$n: every volume is mounted, and every mount has a volume" "$f" "$PODS"'pods | . as $p | ([.spec.volumes[]?.name] | sort) as $have
    | ([(.spec.initContainers // [])[], .spec.containers[] | .volumeMounts[]?.name] | unique) as $used | select($have != $used) | "\(.name): volumes \($have), mounts \($used)"'
  # A class whose list changes gets a new name: under the old one a new pod would mount the old list.
  # Helm must not remove the old class: old pods need it until the new ones are ready.
  none "$n: Helm keeps every class" "$f" '.[] | select(.kind == "SecretProviderClass" and .metadata.annotations["helm.sh/resource-policy"] != "keep") | .metadata.name'
  none "$n: every pod names a class of this release, with the hash of its content, or that of the cache or the event server" "$f.raw" "$PODS$THEIRS"'[.[] | select(.kind == "SecretProviderClass") | .metadata.name] as $have
    | ($have[] | select(test("-[0-9a-f]{10}$") | not) | "\(.) has no hash"),
      (pods | .name as $p | .spec.volumes[]? | . as $v | .csi.volumeAttributes.secretProviderClass // empty | select(. as $c | ($have | index($c)) or $c == theirs[$v.name] | not) | "\($p): no class \(.)")'
  born "$n" "$f"
  none "$n: no pod has the default account" "$f" "$PODS"'pods | select(.name | test("secrets-birth") | not) | select(.spec.serviceAccountName != .name) | .name'
  same "$n: those that read the keys of the cluster have a token of the Kubernetes API, and no other" "$READERS" \
    "$(jq -r "$PODS"'[pods | select(.name | test("secrets-birth") | not) | select(.spec.automountServiceAccountToken != false) | .name | ltrimstr("grid-")] | sort[]' "$f")"
  same "$n: they are told whose account is whose, and no other" "$(sed "s/\$/ $ACCOUNTS/" <<<"$READERS")" \
    "$(jq -r "$PODS"'[containers | (.pod.name | ltrimstr("grid-")) as $w | .c.env[]? | select(.name == "IOGRID_WORKLOAD_ACCOUNTS") | "\($w) \(.value)"] | sort[]' "$f")"
  same "$n: each caller has a token for each service it shows itself to, for ten minutes and no other" "$SHOWS" \
    "$(jq -r "$PODS"'[pods | . as $p | .spec.volumes[]? | select(has("projected")) | .name as $v
      | select([$p.spec.containers[].volumeMounts[] | select(.name == $v)] == [{name: $v, mountPath: "/var/run/secrets/iogrid-workload", readOnly: true}])
      | [$p.name | ltrimstr("grid-")] + ([.projected.sources[] | select(. == {serviceAccountToken: {audience: "iogrid/\(.serviceAccountToken.path)", path: .serviceAccountToken.path, expirationSeconds: 600}}) | .serviceAccountToken.path] | sort)
      | join(" ")] | sort[]' "$f")"
  none "$n: no account of this release hands out a token" "$f" '.[] | select(.kind == "ServiceAccount" and (.metadata.name | test("secrets-birth") | not) and .automountServiceAccountToken != false) | .metadata.name'
  none "$n: no Secret, NodePort, LoadBalancer or role" "$f" '.[]
    | select((.kind | test("^(Secret|ExternalSecret|PushSecret|Role|RoleBinding|ClusterRole|ClusterRoleBinding)$")) or (.kind == "Service" and .spec.type != "ClusterIP"))
    | "\(.kind) \(.metadata.name)"'
  none "$n: no pod takes a port or the network of its node" "$f" "$PODS"'(pods | select(.spec.hostNetwork == true) | "\(.name): hostNetwork"),
    (pods | .name as $p | (.spec.initContainers // [])[], .spec.containers[] | .ports[]? | select(.hostPort) | "\($p): hostPort \(.hostPort)")'
  # The expression of the platform's policy secret-not-in-env, for the pods of others and init containers too:
  # no variable with such a name has a value. The one exception is a setting of proxy-gateway, which is a path
  # and nothing else, and which that service takes in no other way.
  none "$n: no variable that is named like a secret has a value" "$f" "$PODS"'containers | .pod.name as $p | .c.env // [] | .[]
    | select((.value // "") != "" and (.name | test("PASSWORD|TOKEN|KEY|SECRET"; "i")))
    | select("\($p) \(.name)=\(.value)" != "grid-proxy-gateway TLS_KEY_PATH=/var/run/secrets/iogrid/proxy-key") | "\($p): \(.name)"'
  none "$n: no secret in an environment" "$f" "$PODS"'containers | .pod.name as $p | .c.env // [] | .[]
    | select(.valueFrom.secretKeyRef != null or ((.value // "") | test("://[^/@]*:[^/@]*@"))) | "\($p): \(.name)"'
  none "$n: SETTINGS_FILES is a list of settings with paths" "$f" "$PODS"'containers | .pod.name as $p | .c.env // [] | .[] | select(.name == "SETTINGS_FILES")
    | select(.value | test("^[A-Z0-9_]+=/var/run/secrets/iogrid(-sign-in|-cache|-events)?/[a-z-]+( [A-Z0-9_]+=/var/run/secrets/iogrid(-sign-in|-cache|-events)?/[a-z-]+)*$") | not) | "\($p): \(.value)"'
  none "$n: no variable comes twice, also not in SETTINGS_FILES" "$f" "$PODS"'containers | .pod.name as $p
    | [.c.env // [] | .[] | .name, (select(.name == "SETTINGS_FILES") | .value | split(" ")[] | split("=")[0])] | group_by(.)[] | select(length > 1) | "\($p): \(.[0])"'
  # The secret files of a pod: what its SecretProviderClass mounts, against what its variables name. The tokens are above.
  none "$n: every file a variable names is mounted, and every mounted file is named" "$f" "$PODS$THEIRS"'
    ([.[] | select(.kind == "SecretProviderClass") | {key: .metadata.name, value: [.spec.parameters.objects | scan("objectName: ([^,}]+)")[0]]}] | from_entries) as $classes
    | pods | select(.name | test("secrets-birth|function-test$") | not) | . as $p
    | ([.spec.volumes[] as $v | .spec.containers[].volumeMounts[] | select(.name == $v.name and ($v.projected | not) and (.mountPath | startswith("/var/run/secrets/"))) | .mountPath as $at
        | if $v.secret then $v.secret.items[].path else ($v.csi.volumeAttributes.secretProviderClass | if . == theirs[$v.name] then "password" else $classes[.] // ["no class \(.)"] | .[] end) end | "\($at)/\(.)"] | sort) as $mounted
    | ([.spec.containers[].env[] | if .name == "SETTINGS_FILES" then .value | split(" ")[] | sub("^[^=]*="; "") else .value // "" end | select(startswith("/var/run/secrets/"))] | sort) as $named
    | select($mounted != $named) | "\($p.name): mounted \($mounted), named \($named)"'
  # A path below sa/ can be read by that one service account; any other pod would never start.
  none "$n: no pod mounts a file of another service account" "$f" "$PODS$CLASSES"' | pods | . as $p
    | .spec.volumes[] | .csi.volumeAttributes.secretProviderClass // empty | . as $class | ($objects[$class] // "") | scan("secretPath: [^,]*/sa/([^/,]+)/")[0]
    | select(. != $p.spec.serviceAccountName) | "\($p.name): \($class) reads from \(.)"'
  none "$n: each workload mounts the database that its variable names" "$f" "$PODS"'containers | .pod.name as $p
    | ([.pod.spec.volumes[] | select(.name == "database") | .csi.volumeAttributes.secretProviderClass | ltrimstr("grid-database-")]) as $db
    | ([.c.env // [] | .[] | select(.name == "DATABASE_BINDING_DIR") | .value | ltrimstr("/bindings/")]) as $dir
    | ([.c.volumeMounts // [] | .[] | select(.name == "database") | .mountPath | ltrimstr("/bindings/")]) as $at
    | select($db != $dir or $db != $at) | "\($p): class \($db), variable \($dir), mounted at \($at)"'
  # No program of the services pays anybody, and nothing here may bring one back: not a setting, not a wallet. The
  # function test asks identity-svc for a sign-in challenge, and that call has a field of such a name.
  none "$n: nothing pays anybody" "$f" '.. | strings | gsub("body: [{] wallet_address: nobody [}]"; "") | select(test("settlement|payout|wallet|solana|grid_token"; "i")) | .[0:200]'
}

echo "== D: defaults"
render "$TMP/none.json"
same "nothing bound, nothing rendered" 0 "$(jq length "$TMP/none.json")"
# helm template does not show the notes, so a copy of the chart has them as a manifest too.
cp -r "$CHART" "$TMP/said"
{ echo "said: |-"; sed 's/^/  /' "$CHART/templates/NOTES.txt"; } > "$TMP/said/templates/said.yaml"
notes() { helm template grid "$TMP/said" -n default --show-only templates/said.yaml "$@" | yq .said; }
same "and whoever installed it is told" "bp-iogrid installed nothing: no database is bound. An order of the catalog binds them; whoever installs by hand names them in \`bindings\` (README.md, \"Order it\")." "$(notes | sed 's/ *$//' | grep .)"
same "a complete installation has nothing to say" "" "$(notes -f "$CI" | tr -d ' ')"
CARD="$CHART/../blueprint.yaml"
VERSION="$(yq .appVersion "$CHART/Chart.yaml")"
# A setting that has to be filled in has no default there: an order without it is refused at once, with its name.
DEFAULTS='def defaults: (.required // []) as $needed | if has("default") then .default elif .type == "object" then ((.properties // {}) | with_entries(select(.value.properties or (.key as $k | $needed | index($k) | not)) | .value |= defaults)) else "no default" end;'
yq -o=json '.spec.configSchema' "$CARD" > "$TMP/schema.json"
yq -o=json '.' "$CHART/values.yaml" > "$TMP/values.json"
jq -S "$DEFAULTS defaults" "$TMP/schema.json" > "$TMP/defaults.json"
same "the defaults of the schema are those of values.yaml" "$(cat "$TMP/defaults.json")" \
  "$(jq -S --slurpfile d "$TMP/defaults.json" 'del(.cache.host, .cache.podLabels, .events.host, .events.username, .events.podLabels) | with_entries(select(.key as $k | $d[0] | has($k)))' "$TMP/values.json")"
# These are empty in values.yaml, and the card asks for them; what the labels are nobody can guess either.
NEEDED="cache events cache.host cache.podLabels events.host events.username events.podLabels"
same "an order has to name the two servers, and may leave nothing of it empty" "$NEEDED" "$(jq -r '[.required[], (.properties | to_entries[] | select(.value.required) | .key as $n | .value
  | .required[] as $k | .properties[$k] | select((has("default") | not) and (.minLength // .minProperties) == 1) | "\($n).\($k)")] | join(" ")' "$TMP/schema.json")"
same "of the class and the stored password the form says that one is needed" 4 "$(jq '[.properties | .cache, .events | .properties | .passwordClass, .credential | select(.description | test("^Needed unless "))] | length' "$TMP/schema.json")"
same "the settings that the chart knows are those of values.yaml" "$(jq -r 'to_entries[] | .key as $b | if (.value | type) == "object" and .key != "bindings" and .key != "global" then .value | keys[] | "\($b).\(.)" else $b end' "$TMP/values.json" | sort)" \
  "$(sed -n '/define "iogrid.settings"/,/end }}/p' "$CHART/templates/_helpers.tpl" | grep -v '{{' | yq -o=json '.' | jq -r 'to_entries[] | .key as $b | if .value == [] then $b else .value[] | "\($b).\(.)" end' | sort)"
none "every object of the schema is closed" "$TMP/schema.json" '[paths(type == "object" and .type == "object") as $p | {p: $p, o: getpath($p)}] + [{p: [], o: .}]
  | .[] | select(.o.additionalProperties == null and (.p != ["properties", "bindings"])) | ["configSchema"] + .p | join(".")'
# Whoever sees a listed card may order it. The line and the word go together, in the change that adds the build.
none "a card whose images nobody builds is offered to nobody" <(yq -o=json '.' "$CARD") 'select(.metadata.annotations["catalyst.openova.io/image-state"] == "not-built" and .spec.visibility != "unlisted") | .spec.visibility'
same "paying somebody is no setting, neither of the card nor of the chart" "" "$(jq -r '.. | objects | keys[] | select(test("settlement|payout|wallet"; "i"))' "$TMP/schema.json" "$TMP/values.json")"
same "an order cannot choose whose images run" "false" "$(jq '.properties | has("global") or has("images") or has("imagePullSecrets")' "$TMP/schema.json")"
# What is off by default is worth nothing where nobody sees it.
same "everything that is off by default is in the form" "builds.enabled privateBeta proxy.enabled" "$(jq -r 'def off($at; $shown): (.["x-catalyst-ui-hint"] != "hidden" and $shown) as $s
  | if .type == "boolean" and .default == false then (if $s then "" else "hidden: " end) + ($at | join(".")) else (.properties // {} | to_entries[] | .key as $k | .value | off($at + [$k]; $s)) end;
  [off([]; true)] | sort | join(" ")' "$TMP/schema.json")"
none "every field of the form says what it is, and each group has a title" "$TMP/schema.json" 'def shown($at): select(.["x-catalyst-ui-hint"] != "hidden") | (select($at | length == 1) | select(.title == null) | "\($at[0]) has no title"),
  (if .type == "object" and .properties then .properties | to_entries[] | .key as $k | .value | shown($at + [$k]) else select(.description == null and .title == null) | $at | join(".") end);
  .properties | to_entries[] | .key as $k | .value | shown([$k])'
none "builds and the proxy say what they need" "$TMP/schema.json" '.properties | (.builds, .proxy) | select((.description // "" | test("^Needs ")) | not) | .title'
same "the card knows the same passwords as the birth Job" "$(helm template grid "$CHART" -n default -f "$CHART/ci/nodeport-render-values.yaml" | yq 'select(.kind == "ConfigMap") | .data.plan // ""' | sed -nE 's|^[^ ]*/grid-([a-z-]+)/e1 .*|\1|p' | sort)" \
  "$(jq -r '.properties.secretsBirth.properties.epochs | select(.additionalProperties == false) | .properties | keys[]' "$TMP/schema.json")"
# The pattern of the card and the check of the template refuse the same ranges (part R).
same "the card takes address ranges only" "10.20.0.0/16 10.0.0.0/8 192.0.2.7/32 255.255.255.0/24" "$(jq -r '.properties.databaseRanges.items.pattern as $p
  | ["10.20.0.0/16", "10.0.0.0/8", "192.0.2.7/32", "255.255.255.0/24", "10.20.0.0/99", "10.20.0.0/33", "0.0.0.0/0", "10.0.0.0/7", "999.1.1.1/16", "10.20.0/16", "010.1.1.1/16", "10.20.0.0/16x"] | map(select(test($p))) | join(" ")' "$TMP/schema.json")"
same "card and chart have one version" "$(yq '.spec.version' "$CARD")" "$(yq '.version' "$CHART/Chart.yaml")"
same "the databases of the card are those of the chart" "$(yq '[.spec.requires[].alias] | sort | join(" ")' "$CARD")" \
  "$(yq '.bindings | keys | sort | join(" ")' "$CI")"

echo "== C: a complete installation"
render "$TMP/ci.json" -f "$CI"
same "the objects by kind" "ConfigMap 3
Deployment 12
HTTPRoute 4
Job 2
NetworkPolicy 14
PodDisruptionBudget 3
SecretProviderClass 19
Service 12
ServiceAccount 14" "$(jq -r 'group_by(.kind)[] | "\(.[0].kind) \(length)"' "$TMP/ci.json")"
same "two workloads wait" "grid-build-gateway grid-proxy-gateway" \
  "$(jq -r '[.[] | select(.kind == "Deployment" and .spec.replicas == 0) | .metadata.name] | sort | join(" ")' "$TMP/ci.json")"
none "no cache, no event server and no report are part of the release" "$TMP/ci.json" '.[] | select(.metadata.name | test("^grid-(cache|events|report)(-|$)")) | "\(.kind) \(.metadata.name)"'
same "the pods that use the cache carry the labels that it wants, and nobody else does" "antiabuse-svc function-test identity-svc proxy-gateway" \
  "$(jq -r "$PODS"'[pods | select(.labels["grid-cache-rtz-a-valkey-client"] == "true") | .name | ltrimstr("grid-")] | sort | join(" ")' "$TMP/ci.json")"
# TWICE is written by hand from the services' code, as the table "Copies" of the README; every other one keeps
# something in memory that a second copy would miss, or changes its tables without a lock.
TWICE="grid-admin grid-billing-svc grid-web"
same "these run twice and no other" "$TWICE" "$(jq -r '[.[] | select(.kind == "Deployment" and .spec.replicas > 1) | select(.spec.replicas == 2) | .metadata.name] | sort | join(" ")' "$TMP/ci.json")"
same "each on two nodes where it can" "$TWICE" "$(jq -r '[.[] | select(.kind == "Deployment" and .spec.template.spec.topologySpreadConstraints == [{maxSkew: 1, topologyKey: "kubernetes.io/hostname", whenUnsatisfiable: "ScheduleAnyway", labelSelector: .spec.selector}]) | .metadata.name] | sort | join(" ")' "$TMP/ci.json")"
same "each with a budget for its own pods that lets a node be emptied, and no other" "$TWICE" "$(jq -r '. as $all | [.[] | select(.kind == "PodDisruptionBudget") | . as $b
  | if ([$all[] | select(.kind == "Deployment" and .spec.selector == $b.spec.selector and .spec.replicas > $b.spec.minAvailable) | .metadata.name] == [$b.metadata.name]) and $b.spec.minAvailable == 1 then $b.metadata.name else "\($b.metadata.name) does not fit" end] | sort | join(" ")' "$TMP/ci.json")"
ROLLING="grid-admin grid-gateway-bff grid-proxy-gateway grid-web"
same "the website, the console and the two gateways without tables go on during an update" "${ROLLING// / 1 0,} 1 0" "$(jq -r '[.[] | select(.kind == "Deployment" and .spec.strategy.type == "RollingUpdate") | "\(.metadata.name) \(.spec.strategy.rollingUpdate | "\(.maxSurge) \(.maxUnavailable)")"] | sort | join(",")' "$TMP/ci.json")"
same "there the old pod answers for 10 s more and has time to end, and nowhere else" "$ROLLING" "$(jq -r '[.[] | select(.kind == "Deployment") | .metadata.name as $n | .spec.template.spec | select(.terminationGracePeriodSeconds or .containers[0].lifecycle)
  | if .terminationGracePeriodSeconds == 45 and .containers[0].lifecycle == {preStop: {sleep: {seconds: 10}}} then $n else "\($n) has only one of the two" end] | sort | join(" ")' "$TMP/ci.json")"
none "every other Deployment stops the old pod first" "$TMP/ci.json" '.[] | select(.kind == "Deployment" and .spec.strategy.type != "RollingUpdate" and .spec.strategy != {type: "Recreate"}) | .metadata.name'
# The two gateways say that they are ready before they can reach anybody, and then the old pod would stop too early.
same "so they are asked after 15 s for the first time, and nobody else is" "grid-gateway-bff 15,grid-proxy-gateway 15" \
  "$(jq -r '[.[] | select(.kind == "Deployment") | "\(.metadata.name) \(.spec.template.spec.containers[0].readinessProbe.initialDelaySeconds // empty)"] | sort | join(",")' "$TMP/ci.json")"
# The ten services answer at /metrics (coordinator/shared/server); the applications do not.
same "measurements are announced where there are some" "antiabuse-svc billing-svc build-gateway gateway-bff identity-svc providers-svc proxy-gateway vpn-gateway vpn-svc workloads-svc" \
  "$(jq -r '[.[] | select(.kind == "Deployment") | . as $d | .spec.template.metadata.annotations | select(."prometheus.io/scrape" == "true" and ."prometheus.io/path" == "/metrics")
    | ."prometheus.io/port" as $p | select($d.spec.template.spec.containers[0].ports | any(.name == "http" and (.containerPort | tostring) == $p)) | $d.metadata.name | ltrimstr("grid-")] | sort | join(" ")' "$TMP/ci.json")"
same "and nowhere else" "10" "$(jq -r '[.[] | select(.kind == "Deployment" and (.spec.template.metadata.annotations // {} | keys | any(startswith("prometheus.io/"))))] | length' "$TMP/ci.json")"
traced() { jq -r "$PODS"'[containers | select(.c.env // [] | any(.name == "OTEL_EXPORTER_OTLP_ENDPOINT" and (.value | test("^http://.+:4317$")))) | .pod.name | ltrimstr("grid-")] | sort | join(" ")' "$1"; }
same "and the same ten send traces, without a setting" "antiabuse-svc billing-svc build-gateway gateway-bff identity-svc providers-svc proxy-gateway vpn-gateway vpn-svc workloads-svc" "$(traced "$TMP/ci.json")"
none "each trace says from which installation it is: the namespace" "$TMP/ci.json" "$PODS"'containers | .pod.name as $p | .c.env // [] | (map({key: .name, value: (.value // "")}) | from_entries) as $e
  | select($e.OTEL_EXPORTER_OTLP_ENDPOINT and $e.DEPLOY_ENV != "default") | "\($p): \($e.DEPLOY_ENV)"'
render "$TMP/quiet.json" -f "$CI" --set telemetry.enabled=false
same "telemetry.enabled ends that" "" "$(traced "$TMP/quiet.json")"
none "the labels of every object" "$TMP/ci.json" '.[] | select(.metadata.labels["app.kubernetes.io/instance"] != "grid" and (.metadata.name | test("secrets-birth") | not)) | "\(.kind) \(.metadata.name)"'
rules "complete" "$TMP/ci.json"
same "the keys of a database, in the order of the contract" "type provider host port database username password sslmode ca.crt" \
  "$(jq -r '.[] | select(.metadata.name == "grid-database-vpn") | [.spec.parameters.objects | scan("secretKey: ([^,}]+)")[0]] | join(" ")' "$TMP/ci.json")"
same "each database is read from its own binding" "admin antiabuse billing identity providers vpn web workloads" \
  "$(jq -r '[.[] | select(.kind == "SecretProviderClass" and (.metadata.name | startswith("grid-database-"))) | (.metadata.name | ltrimstr("grid-database-")) as $a
    | select([.spec.parameters.objects | scan("secretPath: ([^,}]+)")[0]] | unique == ["mounted/data/default/shared/binding-\($a)/e1"]) | $a] | sort | join(" ")' "$TMP/ci.json")"
same "the signing key and the session keys are for one workload each" "admin web identity-svc" \
  "$(jq -r '[("admin-session", "web-session", "jwt-signing") as $f | [.[] | select(.kind == "SecretProviderClass" and (.spec.parameters.objects | test("objectName: \($f),"))) | (.metadata.name | ltrimstr("grid-") | rtrimstr("-files")) as $w
    | select(.spec.parameters.objects | test("secretPath: mounted/data/default/sa/grid-\($w)/grid-\($f)/e1,")) | $w] | join("+")] | join(" ")' "$TMP/ci.json")"
# env_of <render> <workload> <variable>; file_of <render> <workload> <setting>: its path in SETTINGS_FILES
env_of() { jq -r --arg w "grid-$2" --arg e "$3" '.[] | select(.kind == "Deployment" and .metadata.name == $w) | .spec.template.spec.containers[0].env[] | select(.name == $e) | "=\(.value)"' "$1"; }
file_of() { env_of "$1" "$2" SETTINGS_FILES | sed 's/^=//' | tr ' ' '\n' | sed -n "s/^$3=//p"; }
same "nobody but the website may be returned to" "=grid.acme.example.org" "$(env_of "$TMP/ci.json" identity-svc ALLOWED_RETURN_HOSTS)"
same "the website is open" "=false" "$(env_of "$TMP/ci.json" web IOGRID_PRIVATE_BETA)"
same "one issuer on both sides" "=https://api-grid.acme.example.org/identity" "$(env_of "$TMP/ci.json" identity-svc JWT_ISSUER)"
same "gateway-bff expects it" "=https://api-grid.acme.example.org/identity" "$(env_of "$TMP/ci.json" gateway-bff JWT_ISSUER)"
# identity-svc takes an empty host for one built into it. This name exists nowhere, by RFC 6761.
same "no mail server: identity-svc is given a name that no server can have" "=no-mail-server.invalid." "$(env_of "$TMP/ci.json" identity-svc SMTP_HOST)"
same "exactly these settings are empty" "$NONE" "$(jq -r "$PODS"'[containers | select(.pod.kind == "Deployment") | (.pod.name | ltrimstr("grid-")) as $w | [.c.env // [] | .[] | select((.value // "") == "") | .name] | sort | select(. != []) | [$w] + . | join(" ")] | sort[]' "$TMP/ci.json")"
same "what exists for one processor asks for it" "grid-admin grid-function-test grid-web" "$(jq -r "$PODS"'[pods | select(.spec.nodeSelector == {"kubernetes.io/arch": "amd64"}) | .name] | sort | join(" ")' "$TMP/ci.json")"

echo "== U: what a change reaches"
render "$TMP/epoch.json" -f "$CI" --set secretsBirth.epochs.web-session=2
same "a new session key restarts the website alone" "grid-web" "$(restarted "$TMP/ci.json" "$TMP/epoch.json")"
rules "a new session key" "$TMP/epoch.json"
render "$TMP/moved.json" -f "$CI" --set bindings.vpn.path=mounted/data/default/shared/binding-vpn/e2
same "a new binding restarts its reader alone" "grid-vpn-svc" "$(restarted "$TMP/ci.json" "$TMP/moved.json")"
render "$TMP/role.json" -f "$CI" --set openbao.role=other
same "another way to the store gives every class a new name" "" "$(jq -rn --slurpfile a "$TMP/ci.json.raw" --slurpfile b "$TMP/role.json.raw" 'def names: [.[0][] | select(.kind == "SecretProviderClass") | .metadata.name]; ($a | names) as $x | $b | names[] | select(. as $n | $x | index($n))')"
classes() { jq -r '[.[] | select(.kind == "SecretProviderClass") | .metadata.name] | sort[]' "$1.raw"; }
render "$TMP/file.json" -f "$CI" --set google.clientId=id --set google.credential=g
same "one more file gives a new name to the lists that hold it, and to no other" "grid-admin-files grid-identity-svc-files grid-web-files" \
  "$(LC_ALL=C comm -13 <(classes "$TMP/ci.json") <(classes "$TMP/file.json") | sed -E 's/-[0-9a-f]{10}$//' | paste -sd' ')"
rules "one more file" "$TMP/file.json"
render "$TMP/again.json" -f "$CI"
same "the same input gives the same names" "$(classes "$TMP/ci.json")" "$(classes "$TMP/again.json")"
render "$TMP/ports.json" -f "$CI" --set cache.port=6390 --set events.port=4333
same "another port of the two servers is in every address of them" "grid-cache-rtz-a-valkey:6390 grid-events-rtz-a-nats:4333" \
  "$(jq -r "$PODS"'[containers | .c.env[]?.value // empty | match("grid-(cache|events)-rtz-a-(valkey|nats):[0-9]+"; "g").string] | unique | join(" ")' "$TMP/ports.json")"
render "$TMP/server.json" -f "$CI" --set events.passwordClass=other
same "the class of another event server restarts its readers alone" "grid-antiabuse-svc grid-billing-svc grid-build-gateway grid-providers-svc grid-proxy-gateway grid-vpn-svc" "$(restarted "$TMP/ci.json" "$TMP/server.json")"
cp -r "$CHART" "$TMP/chart"
echo "changed.example.org" >> "$TMP/chart/files/blocklist.txt"
FROM="$TMP/chart" render "$TMP/config.json" -f "$CI"
same "another configuration restarts its reader alone" "grid-vpn-gateway" "$(restarted "$TMP/ci.json" "$TMP/config.json")"

echo "== O: everything on"
BUILD=(--set builds.enabled=true --set builds.databaseCredential=build-database --set builds.storageAddress=https://objects.example.org
  --set builds.apiKeyCredential=build-key --set builds.workspace=11111111-1111-4111-8111-111111111111 --set builds.user=22222222-2222-4222-8222-222222222222
  --set builds.storageBucket=grid-builds --set builds.storageRegion=region-1 --set builds.storagePathStyle=false --set builds.storageMegabytes=6000
  --set builds.storageKeyIdCredential=build-storage-id --set builds.storageKeyCredential=build-storage-key)
PROXY=(--set proxy.enabled=true --set proxy.address=proxy.example.org:443 --set proxy.certificateCredential=proxy-chain --set proxy.keyCredential=proxy-key)
MAIL=(--set mail.host=mail.example.org --set mail.port=2587 --set mail.username=grid --set mail.credential=mail --set google.clientId=client --set google.credential=google)
MORE=(--set privateBeta=true --set logLevel=warn --set 'vpnCountries={US,DE}'
  --set alarms.email=alarms@example.org --set credit.minutesPerDay=1201 --set credit.openBuilds=11 --set credit.buildsPerHour=101
  --set credit.workspaceOpenBuilds=21 --set-json credit.grantMax=1000001 --set-json credit.grantsPerDay=1000000000
  --set 'admins.emails={operator@example.org,second@example.org}' --set 'carrierNatAddresses={203.0.113.7,198.51.100.0/24}' --set 'blockedDomains={one.example.org,*.two.example.org}')
render "$TMP/all.json" -f "$CI" "${BUILD[@]}" "${PROXY[@]}" "${MAIL[@]}" "${MORE[@]}"
rules "everything" "$TMP/all.json"
has() { jq -r "$PODS$CLASSES"' | [pods | select(.name | test("secrets-birth") | not)
  | (.name | ltrimstr("grid-")) as $p | [.spec.volumes[] | .csi.volumeAttributes.secretProviderClass // empty
    | if startswith("grid-database-") then "database/" + ltrimstr("grid-database-") elif $objects[.] then ($objects[.] | scan("objectName: ([^,}]+)")[0]) else "class/\(.)" end]
  | sort | [$p] + . | join(" ")] | sort[]' "$1"; }
same "each workload has exactly its database and its secret files" "$WHAT" "$(has "$TMP/all.json")"
same "each workload is told exactly this" "$(awk '/^[^ ]/ { w = $1; next } { for (i = 1; i <= NF; i++) print w, $i }' <<<"$SETTINGS" | LC_ALL=C sort)" \
  "$(jq -r "$PODS"'containers | ours | select(.pod.name != "grid-function-test") | (.pod.name | ltrimstr("grid-")) as $w | .c.env // [] | .[] | select(.name | test("^(OTEL_EXPORTER_OTLP_ENDPOINT|DEPLOY_ENV|IOGRID_WORKLOAD_ACCOUNTS)$") | not)
    | if .name == "SETTINGS_FILES" then .value | split(" ")[] | sub("=/var/run/secrets/iogrid[/-]"; "=@") else "\(.name)=\(.value | sub("^http://grid-(?<n>[a-z-]+):8080"; ">\(.n)"))" end
    | "\($w) \(.)"' "$TMP/all.json" | LC_ALL=C sort)"
same "nothing waits" "" "$(jq -r '.[] | select((.kind == "Deployment" and .spec.replicas < 1) or .spec.suspend == true) | .metadata.name' "$TMP/all.json")"
same "and nothing else runs twice" "$TWICE" "$(jq -r '[.[] | select(.kind == "Deployment" and .spec.replicas > 1) | .metadata.name] | sort | join(" ")' "$TMP/all.json")"
same "the address of the proxy is offered" "=proxy.example.org:443 =proxy.example.org:443" "$(env_of "$TMP/all.json" gateway-bff PROXY_ENDPOINT) $(env_of "$TMP/all.json" web PROXY_ENDPOINT)"
# One setting, three readers: the service itself, the address of the builds, and what gateway-bff says at it.
builds() { echo "$(jq -r '.[] | select(.kind == "Deployment" and .metadata.name == "grid-build-gateway") | .spec.replicas' "$1") $(jq -r '.[] | select(.kind == "HTTPRoute") | select(any(.spec.rules[].matches[]?; .path.value == "/v1/xcode-versions")) | [.spec.rules[].backendRefs[].name] | unique | join(",")' "$1") BUILDS_OFF$(env_of "$1" gateway-bff BUILDS_OFF)"; }
same "builds are on: their own service answers, and gateway-bff knows of no builds that are off" "1 grid-build-gateway BUILDS_OFF=false" "$(builds "$TMP/all.json")"
same "builds are off: gateway-bff answers at their address, and says so" "0 grid-gateway-bff BUILDS_OFF=true" "$(builds "$TMP/ci.json")"
same "builds read their stored database address" "/var/run/secrets/iogrid/build-database" "$(file_of "$TMP/all.json" build-gateway DATABASE_URL)"
same "the key for customers' secrets is made for the one service that reads it" "mounted/data/default/sa/grid-build-gateway/grid-build-secrets-key/e1" \
  "$(jq -r '.[] | select(.kind == "SecretProviderClass") | .spec.parameters.objects | capture("objectName: build-secrets-key, secretPath: (?<p>[^,]+)") | .p' "$TMP/all.json")"
none "without builds there is no key for them" "$TMP/ci.json" '.. | strings | select(contains("build-secrets-key")) | .[0:200]'
same "a stored credential is read from its own path" "mounted/data/default/shared/user-proxy-key/e1 value" \
  "$(jq -r '.[] | select(.metadata.name == "grid-proxy-gateway-files") | .spec.parameters.objects | split("\n")[] | select(contains("objectName: proxy-key,")) | capture("secretPath: (?<p>[^,]+), secretKey: (?<k>[a-z]+)") | "\(.p) \(.k)"' "$TMP/all.json")"
render "$TMP/off.json" -f "$CI" "${PROXY[@]}" --set proxy.enabled=false
same "the address of a proxy that is off is offered to nobody" "= =" "$(env_of "$TMP/off.json" gateway-bff PROXY_ENDPOINT) $(env_of "$TMP/off.json" web PROXY_ENDPOINT)"
render "$TMP/relay.json" -f "$CI" --set mail.host=relay.example.org --set mail.tls=false
same "a mail server without a login may be one without encryption" "=relay.example.org =false" "$(env_of "$TMP/relay.json" identity-svc SMTP_HOST) $(env_of "$TMP/relay.json" identity-svc SMTP_STARTTLS)"
render "$TMP/mail.json" -f "$CI" "${MAIL[@]}"
same "billing-svc is given the mail server only to tell somebody of an alarm" "" "$(jq -r '.[] | select(.metadata.name == "grid-billing-svc" or .metadata.name == "grid-billing-svc-files") | .. | strings | select(test("SMTP|mail-password"))' "$TMP/mail.json")"
render "$TMP/ninth.json" -f "$CI" "${BUILD[@]}" --set builds.databaseCredential= \
  --set-json 'bindings.build={"capability":"postgres","contract":"v1","path":"mounted/data/default/shared/binding-build/e1","mountPath":"/bindings/build"}'
rules "a ninth binding" "$TMP/ninth.json"
same "a ninth binding is read like the others" "=/bindings/build" "$(env_of "$TMP/ninth.json" build-gateway DATABASE_BINDING_DIR)"
OTHER=(--set cache.passwordClass= --set cache.host=cache.other.svc --set cache.namespace=other --set-json 'cache.podLabels={"app":"cache"}' --set cache.credential=cache --set cache.clientLabels=null
  --set events.passwordClass= --set events.host=events.other.svc --set events.namespace=other --set-json 'events.podLabels={"app":"events"}' --set events.username=grid --set events.credential=events)
render "$TMP/other.json" -f "$CI" "${BUILD[@]}" "${PROXY[@]}" "${MAIL[@]}" "${MORE[@]}" "${OTHER[@]}"
rules "servers whose passwords are stored" "$TMP/other.json"
same "the passwords are stored, the rest is as before" "$(sed 's|class/grid-cache-rtz-a-valkey-password|cache-password|; s|class/grid-events-rtz-a-nats-client|events-password|' <<<"$WHAT" | jq -rR 'split(" ") | [.[0]] + (.[1:] | sort) | join(" ")')" "$(has "$TMP/other.json")"
same "their addresses and the files with their passwords" "=redis://cache.other.svc:6379/0 =nats://grid@events.other.svc:4222 /var/run/secrets/iogrid/cache-password /var/run/secrets/iogrid/events-password" \
  "$(env_of "$TMP/other.json" antiabuse-svc REDIS_URL) $(env_of "$TMP/other.json" antiabuse-svc NATS_URL) $(file_of "$TMP/other.json" antiabuse-svc REDIS_PASSWORD) $(file_of "$TMP/other.json" antiabuse-svc NATS_CREDENTIALS)"
none "no pod carries a label for a server that wants none" "$TMP/other.json" "$PODS"'pods | select(.labels | keys | any(test("valkey"))) | .name'
# Every image as it is named, or its copy in a registry of one's own; an image of another organization too.
OWN=(--set images.web.repository=ghcr.io/acme/web --set images.web.tag=9 --set images.web.digest=sha256:aa)
images() { jq -r "$PODS"'[containers | select(.pod.name | test("grid-(web|admin)$|secrets-birth")) | .c.image] | unique | join(" ")' "$1"; }
render "$TMP/own.json" -f "$CI" "${OWN[@]}" --set 'imagePullSecrets[0].name=own-pull'
CURL="curlimages/curl:8.10.1@sha256:d9b4541e214bcd85196d6e92e2753ac6d0ea699f0af5741f8c6cccbfcf00ef4b"
same "without a registry of one's own every image is named in full" "docker.io/$CURL ghcr.io/acme/web:9@sha256:aa ghcr.io/openova-io/openova/iogrid-admin:$VERSION" "$(images "$TMP/own.json")"
same "with the Secret for them" "own-pull" "$(jq -r "$PODS"'[pods | select(.name | test("secrets-birth") | not) | .spec.imagePullSecrets[].name] | unique | join(" ")' "$TMP/own.json")"
render "$TMP/registry.json" -f "$CI" "${OWN[@]}" --set global.imageRegistry=registry.example.org
same "with one, each comes from its copy there" \
  "registry.example.org/openova-io/openova/iogrid-admin:$VERSION registry.example.org/proxy-dockerhub/$CURL registry.example.org/proxy-ghcr/acme/web:9@sha256:aa" "$(images "$TMP/registry.json")"
none "and none from anywhere else" "$TMP/registry.json" "$PODS"'containers | select(.c.image | startswith("registry.example.org/") | not) | .c.image'

# Without an order nobody passes openova.* and the bindings are written by hand, below names of one's own.
HAND=(--set route.hosts.web=iogrid.acme.example.org --set route.hosts.api=iogrid-api.acme.example.org --set route.hosts.admin=iogrid-admin.acme.example.org
  --set cache.host=c-valkey --set cache.passwordClass=c-valkey-password --set cache.podLabels.a=c --set events.host=e-nats --set events.username=product
  --set events.passwordClass=e-nats-client --set events.podLabels.a=e)
for a in $(yq '.bindings | keys | .[]' "$CI"); do
  HAND+=(--set "bindings.$a.capability=postgres,bindings.$a.contract=v1,bindings.$a.path=mounted/data/acme/shared/binding-iogrid-$a/e1,bindings.$a.mountPath=/bindings/$a")
done
helm template iogrid "$CHART" -n acme "${HAND[@]}" > "$TMP/raw.yaml"
yq -o=json -I=0 '.' "$TMP/raw.yaml" | jq -s 'map(select(. != null))' > "$TMP/hand.json"
same "installed by hand, the same objects as by an order" "$(jq -r 'map(.kind) | sort | join(" ")' "$TMP/ci.json")" "$(jq -r 'map(.kind) | sort | join(" ")' "$TMP/hand.json")"
same "each at the HTTPS listener of the Organization" "console-https-acme" "$(jq -r '[.[] | select(.kind == "HTTPRoute") | .spec.parentRefs[].sectionName] | unique | join(" ")' "$TMP/hand.json")"
none "every object is in the own namespace and named after the release" "$TMP/hand.json" '.[] | select(.metadata.namespace != "acme" or (.metadata.name | test("^(iogrid|secrets-birth)(-|$)") | not)) | "\(.kind) \(.metadata.namespace)/\(.metadata.name)"'

echo "== S: sign-in at the platform"
ISSUER=(--set signIn.issuer=https://auth.example.org/realms/acme --set signIn.name=Acme)
render "$TMP/registered.json" -f "$CI" "${ISSUER[@]}"
same "an issuer alone restarts nobody" "" "$(restarted "$TMP/ci.json" "$TMP/registered.json")"
same "and adds the registration alone" "ConfigMap grid-sso-registration" "$(jq -rn --slurpfile a "$TMP/ci.json" --slurpfile b "$TMP/registered.json" 'def names: [.[0][] | "\(.kind) \(.metadata.name)"]; ($b | names) - ($a | names) | .[]')"
same "the platform finds it by its label, in its realm" "grid acme" "$(jq -r '.[] | select(.metadata.name == "grid-sso-registration") | "\(.metadata.labels["sso.openova.io/app-registration"]) \(.data.realm)"' "$TMP/registered.json")"
same "one client with a secret, the code flow alone, the narrow scope, and two return addresses" \
  '{"clientId":"grid","defaultClientScopes":["basic","email","profile"],"directAccessGrantsEnabled":false,"enabled":true,"fullScopeAllowed":false,"name":"ioGrid","publicClient":false,"redirectUris":["https://grid.acme.example.org/api/auth/callback/organization","https://admin-grid.acme.example.org/api/auth/callback/organization"],"standardFlowEnabled":true,"webOrigins":["https://grid.acme.example.org","https://admin-grid.acme.example.org"]}' \
  "$(jq -cS '.[] | select(.metadata.name == "grid-sso-registration") | .data["client.json"] | fromjson' "$TMP/registered.json")"
same "its secret is asked for in the own namespace" '{"data":[{"property":"client_secret","secretKey":"client-secret"}],"name":"grid-oidc","namespace":"default"}' \
  "$(jq -cS '.[] | select(.metadata.name == "grid-sso-registration") | .data["externalSecret.json"] | fromjson' "$TMP/registered.json")"
# 0440: the user of the pod reads it through his group, nobody else does. As a number that is 288, or 440 as it is written.
SECRETS='pods | .name as $p | .spec.volumes // [] | .[] | select(.secret or ([.projected.sources[]? | select(.secret)] != [])) | "\($p) \(.name) \(.secret.secretName) \(.secret.items // [] | map(.key) | join(",")) \(.secret.defaultMode | if . == 288 or . == 440 then "group" else . end) \(.secret.optional // false)"'
none "no pod mounts a Secret before the sign-in is switched on" "$TMP/registered.json" "$PODS$SECRETS"
render "$TMP/sign-in.json" -f "$CI" "${ISSUER[@]}" --set signIn.enabled=true
rules "sign-in at the platform" "$TMP/sign-in.json"
same "switched on, it restarts the website and the console alone" "grid-admin grid-web" "$(restarted "$TMP/registered.json" "$TMP/sign-in.json")"
MOUNTED="grid-admin sign-in grid-oidc client-secret group false
grid-web sign-in grid-oidc client-secret group false"
same "they alone mount the one Secret of the product, and wait for it" "$MOUNTED" "$(jq -r "$PODS$SECRETS" "$TMP/sign-in.json" | sort)"
for app in web admin; do
  same "$app is told who signs people in, and where its secret is" "=https://auth.example.org/realms/acme =grid =Acme /var/run/secrets/iogrid-sign-in/client-secret" \
    "$(env_of "$TMP/sign-in.json" $app IOGRID_OIDC_ISSUER) $(env_of "$TMP/sign-in.json" $app IOGRID_OIDC_CLIENT_ID) $(env_of "$TMP/sign-in.json" $app IOGRID_OIDC_NAME) $(file_of "$TMP/sign-in.json" $app IOGRID_OIDC_CLIENT_SECRET)"
done
same "no order can name the issuer" "false" "$(jq '.properties | has("signIn") or has("openova")' "$TMP/schema.json")"
# What the application controller writes for an Organization whose realm is ready.
REALM=(--set openova.identity.realm=acme --set openova.identity.issuerURL=https://auth.example.org/realms/acme)
render "$TMP/ordered.json" -f "$CI" "${REALM[@]}"
rules "the realm of the Organization" "$TMP/ordered.json"
same "an order without a realm has no sign-in at the platform" "" "$(jq -r '.. | strings | select(test("sso-registration|IOGRID_OIDC|grid-oidc"))' "$TMP/ci.json")"
same "the realm that the platform writes switches it on, for the website and the console alone" "grid-admin grid-web" "$(restarted "$TMP/ci.json" "$TMP/ordered.json")"
same "and adds the registration alone" "ConfigMap grid-sso-registration" "$(jq -rn --slurpfile a "$TMP/ci.json" --slurpfile b "$TMP/ordered.json" 'def names: [.[0][] | "\(.kind) \(.metadata.name)"]; ($b | names) - ($a | names) | .[]')"
same "they wait for the same Secret" "$MOUNTED" "$(jq -r "$PODS$SECRETS" "$TMP/ordered.json" | sort)"
# Organizations of the platform itself share one realm: there the name of the release alone is taken once.
same "its client is named after the namespace too, in all three places and in the two pods" "default-grid default-grid acme grid-oidc default-grid default-grid" \
  "$(jq -r '.[] | select(.metadata.name == "grid-sso-registration") | "\(.metadata.labels["sso.openova.io/app-registration"]) \(.data["client.json"] | fromjson | .clientId) \(.data.realm) \(.data["externalSecret.json"] | fromjson | .name)"' "$TMP/ordered.json") $(for app in web admin; do env_of "$TMP/ordered.json" $app IOGRID_OIDC_CLIENT_ID; done | tr -d = | paste -sd' ')"
same "apart from that and the text on the button it is the sign-in by hand" "$(jq -S . "$TMP/sign-in.json")" \
  "$(jq -S 'walk(if type == "string" then gsub("default-grid"; "grid") else . end) | (.[] | select(.metadata.name == "grid-web" or .metadata.name == "grid-admin") | select(.kind == "Deployment") | .spec.template.spec.containers[0].env)
    |= (map(select(.name == "IOGRID_OIDC_CLIENT_ID")) as $id | (map(.name) | index("IOGRID_OIDC_CLIENT_ID")) as $at | .[:$at] + $id + [{name: "IOGRID_OIDC_NAME", value: "Acme"}] + .[$at + 1:])' "$TMP/ordered.json")"
render "$TMP/named.json" -f "$CI" "${REALM[@]}" --set signIn.name=Acme
same "whoever runs the Sovereign can write the text on the button" "=Acme =Acme" "$(env_of "$TMP/named.json" web IOGRID_OIDC_NAME) $(env_of "$TMP/named.json" admin IOGRID_OIDC_NAME)"
render "$TMP/both.json" -f "$CI" "${REALM[@]/realms\/acme/realms/other}" "${ISSUER[@]}"
same "an issuer given by hand wins, and waits for its second step" "$(jq -S . "$TMP/registered.json")" "$(jq -S . "$TMP/both.json")"

# The platform takes one DNS label of 63 characters. The realm is often ready only after the installation, so a name that is
# refused then would stop every later update of a product that runs.
ORG=northern-lights-logistics SHORT=a23456789-123456789-123456789-z-rtz-a
clients() { jq -r --arg r "$2" '[(.[] | select(.metadata.name == "\($r)-sso-registration") | .metadata.labels["sso.openova.io/app-registration"], (.data["client.json"] | fromjson | .clientId)),
  (.[] | select(.kind == "Deployment") | .spec.template.spec.containers[].env[]? | select(.name == "IOGRID_OIDC_CLIENT_ID") | .value)] | "\(length) \(unique | join(" "))"' "$1"; }
# client <namespace> <release> [helm arguments]: how often the client is named, and every name that it has there
client() { local org="$1" name="$2"; shift 2; RELEASE="$name" render "$TMP/client.json" -f "$CI" "${REALM[@]}" -n "$org" "$@"; clients "$TMP/client.json" "$name"; }
same "a client of 63 characters keeps its whole name" "63 4 $ORG-$SHORT" "$(printf '%s-%s' "$ORG" "$SHORT" | wc -c) $(client "$ORG" "$SHORT")"
shortened() { printf '%s-%.10s' "$(printf '%.52s' "$1-$2")" "$(printf '%s/%s' "$1" "$2" | sha256sum)"; }
LONGER="a${SHORT}"
same "a longer one is cut and ends in a sum of the whole, the same in all four places" "4 $(shortened "$ORG" "$LONGER")" "$(client "$ORG" "$LONGER")"
none "the platform takes it" "$TMP/client.json" '.[] | select(.kind == "ConfigMap") | .metadata.labels["sso.openova.io/app-registration"] // empty | select(test("^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$") | not)'
cp "$TMP/client.json.raw" "$TMP/before.json.raw"
same "an update leaves it as it is" "4 $(shortened "$ORG" "$LONGER")" "$(client "$ORG" "$LONGER" --set images.web.tag=2)"
same "and starts new pods of the image that is new alone" "$LONGER-web" "$(restarted "$TMP/before.json" "$TMP/client.json")"
same "no two releases and no two Organizations share one" 4 "$( { client "$ORG" "$LONGER"; client "$ORG" "${LONGER%-a}-b"; client "$ORG-two" "$LONGER"; client "$ORG" "two-$LONGER"; } | sort -u | wc -l)"

render "$TMP/org.json" -f "$CI" -n org
same "the sample in another namespace: databases as they were bound, everything else from its own" "binding default own org" "$(jq -r '[.[] | select(.kind == "SecretProviderClass")
  | .spec.parameters.objects | scan("secretPath: mounted/data/([^/]+)/([^,]+)") | (if .[1] | startswith("shared/binding-") then "binding " else "own " end) + .[0]] | unique | join(" ")' "$TMP/org.json")"

echo "== N: the name of the release"
LONG=a23456789-123456789-123456789-123456789-1234567z
for name in g grid-rtz-a "$LONG"; do
  RELEASE="$name" render "$TMP/other.json" -f "$CI" "${BUILD[@]}" "${PROXY[@]}" "${MAIL[@]}" "${MORE[@]}" --api-versions cilium.io/v2
  none "$name: every name and every label fits" "$TMP/other.json" \
    '.[] | (select(.kind == "Service" or .kind == "Job" or .kind == "Pod") | .metadata.name), (.. | objects | (.labels?, .matchLabels?) | objects | .[] | strings) | select(length > 63)'
  born "$name" "$TMP/other.json"
  same "$name: and each of the seven has a path of its own" "7 0" "$(jq -r --arg r "$name-" '[.[] | select(.kind == "ConfigMap" and .data.plan != null) | .data.plan | split("\n")[] | select(. != "") | split(" ")[0]]
    | "\(unique | length) \(map(split("/")[-2] | select((startswith($r) | not) or length > 63)) | length)"' "$TMP/other.json")"
  same "$name: the callers have the accounts that the receivers know" "$(sed "s/=grid-/=$name-/g" <<<"$ACCOUNTS" | tr ' ' '\n')" \
    "$(jq -r '[.[] | select(.kind == "Deployment") | .spec.template.spec.containers[].env[]? | select(.name == "IOGRID_WORKLOAD_ACCOUNTS") | .value] | unique[] | gsub("[, ]+"; "\n")' "$TMP/other.json" | sort)"
  same "$name: and those accounts are theirs" "$(sed "s/=grid-/=$name-/g" <<<"$ACCOUNTS" | tr ' ' '\n')" \
    "$(jq -r --arg r "$name-" '. as $all | .[] | select(.kind == "Deployment") | select([.spec.template.spec.volumes[]? | .projected.sources[]? | .serviceAccountToken | objects | .audience // "" | select(startswith("iogrid"))] != [])
      | .spec.template.spec.serviceAccountName as $a | select(any($all[]; .kind == "ServiceAccount" and .metadata.name == $a)) | "\(.metadata.name | ltrimstr($r))=\($a)"' "$TMP/other.json" | sort)"
done
RELEASE="${LONG}y" refused "a release with a longer name" "has more than 48 characters" -f "$CI"
# The order route takes a digit in front; the API server then refuses every Service of the release.
for name in 1grid-rtz-a grid.two; do RELEASE="$name" refused "a release with the name $name" "the name of the release, $name, has to begin with a letter" -f "$CI"; done
render "$TMP/as-text.json" -f "$CI" --set cache.clientLabels.grid-cache-rtz-a-valkey-client=true
same "a label for the cache is text, however it was written" "$(jq -S . "$TMP/ci.json")" "$(jq -S . "$TMP/as-text.json")"

echo "== R: refused"
refused "a sign-in without an issuer" "signIn.enabled needs signIn.issuer and signIn.name" -f "$CI" --set signIn.enabled=true --set signIn.name=Acme
refused "a realm of the platform that is no address of one" "openova.identity.issuerURL is not of the form" -f "$CI" --set openova.identity.issuerURL=https://auth.example.org/acme
refused "a sign-in without a name for its button" "signIn.enabled needs signIn.issuer and signIn.name" -f "$CI" "${ISSUER[@]}" --set signIn.name= --set signIn.enabled=true
for issuer in http://auth.example.org/realms/acme https://auth.example.org https://auth.example.org/realms/acme/ https://auth.example.org:8443/realms/acme https://u@auth.example.org/realms/acme; do
  refused "the issuer $issuer" "signIn.issuer is not of the form" -f "$CI" --set signIn.issuer="$issuer"
done
refused "a database missing" "bindings.vpn is missing" -f "$CI" --set bindings.vpn=null
refused "a database that nobody requires" "the Blueprint requires no database other" -f "$CI" --set bindings.other.capability=postgres
refused "another contract" "bindings.web is postgres/v2" -f "$CI" --set bindings.web.contract=v2
refused "one database for two services" "bindings.admin.path is also bindings.web.path" -f "$CI" --set bindings.web.path=mounted/data/default/shared/binding-admin/e1
refused "a path that is no binding" "bindings.web.path" -f "$CI" --set bindings.web.path=mounted/data/default/shared/user-web/e1
refused "no host name" "route.hosts.web" -f "$CI" --set-json openova.endpoints=[]
for s in cache events; do
  refused "no server: $s" "$s.host is empty: name the server that you ordered" -f "$CI" --set $s.host=
  refused "a server without labels: $s" "$s.podLabels is empty" -f "$CI" --set $s.podLabels=null
  refused "a server without a password: $s" "$s needs its password from one place" -f "$CI" --set $s.passwordClass=
  refused "two passwords for one server: $s" "$s needs its password from one place" -f "$CI" --set $s.credential=x
done
refused "an event server without a user" "events.username is empty" -f "$CI" --set events.username=
USERS="$(jq -r '.properties.events.properties.username.pattern' "$TMP/schema.json")"
for user in me@else:where/x 'a b' a:b; do
  refused "the user $user" "events.username \"$user\": it becomes a part of an address" -f "$CI" --set-json "events.username=\"$user\""
  same "and the card takes it no more than the chart" "false" "$(jq -n --arg u "$user" --arg p "$USERS" '$u | test($p)')"
done
for s in mail cache events; do
  refused "a host with a port: $s" "$s.host \"a:1\" is not the name of a host; its port is $s.port" -f "$CI" --set $s.host=a:1
  for port in 0 65536 many; do refused "the port $port: $s" "$s.port is $port, not a port" -f "$CI" --set $s.port=$port; done
done
for s in cache events; do
  refused "a class of another namespace: $s" "$s.passwordClass works in the own namespace alone: for a server in elsewhere store its password" -f "$CI" --set $s.namespace=elsewhere
done
render "$TMP/named-own.json" -f "$CI" --set cache.namespace=default --set events.namespace=default
same "the own namespace may be named" "$(jq -S . "$TMP/ci.json")" "$(jq -S . "$TMP/named-own.json")"
# A name that nobody reads is no setting: a slip of the pen, or one of an earlier version. Those say what to do instead.
refused "a slip of the pen in a block" "events.hots is no setting of this item" -f "$CI" --set events.hots=x
refused "a slip of the pen" "blockedDomain is no setting of this item" -f "$CI" --set blockedDomain=x
# The same further down, where the default would stay in force without a word.
for slip in images.web.tga resources.web.limit route.hosts.wbe route.parentRef.section networkPolicy.internet.excpet networkPolicy.kubernetesApi.range; do
  refused "a slip of the pen further down: $slip" "$slip is no setting of this item" -f "$CI" --set "$slip=x"
done
refused "a block that is none" "images.web has to hold repository, tag, digest" -f "$CI" --set images.web=x
same "the keys of the blocks inside a block are those of values.yaml" "$(jq -r '{images: .images["identity-svc"], resources: .resources["identity-svc"], "route.hosts": .route.hosts, "route.parentRef": .route.parentRef,
    "networkPolicy.internet": .networkPolicy.internet, "networkPolicy.kubernetesApi": .networkPolicy.kubernetesApi} | to_entries[] | "\(.key) \(.value | keys | sort | join(" "))"' "$TMP/values.json" | sort)" \
  "$(sed -n '/define "iogrid.below"/,/end }}/p' "$CHART/templates/_helpers.tpl" | grep -v '{{' | yq -o=json '.' | jq -r 'to_entries[] | "\(.key) \(.value | sort | join(" "))"' | sort)"
same "and every other block has none inside" "images networkPolicy resources route" \
  "$(jq -r '[to_entries[] | select(.key != "bindings" and .key != "global") | select((.value | type) == "object" and any(.value[]; type == "object" and . != {})) | .key] | sort | join(" ")' "$TMP/values.json")"
API="networkPolicy.kubernetesApi"
for ranges in '[]' null '"192.0.2.10/32"'; do refused "$API.ranges=$ranges" "$API.ranges names no address range" -f "$CI" --set-json "$API.ranges=$ranges"; done
for range in 192.0.2.10 192.0.2.0/33 192.0.2.256/32 api.example.org 2001:db8::/129; do refused "the API server at $range" "$API.ranges: \"$range\" is no address range" -f "$CI" --set-json "$API.ranges=[\"$range\"]"; done
for port in 0 65536 many; do refused "the API server at port $port" "$API.port is $port, not a port" -f "$CI" --set "$API.port=$port"; done
render "$TMP/api.json" -f "$CI" --set-json "$API.ranges=[\"192.0.2.10/32\",\"2001:db8::/64\",\"0.0.0.0/0\"]"
for gone in "imagesDirect every image comes from where \`images\` names it" "helperImages.cache the item runs no server of its own" "cache.install order one and name it in cache.host" \
  "events.install move the record into it" "events.storage the volume is that of the event server you order" "secretsBirth.install the Job always runs" "transparencyReport.enabled the item writes no such report" "images.transparency-report the item writes no such report"; do
  name="${gone%% *}"; key="$name"; case "$name" in helperImages.*|transparencyReport.*) key="${name%.*}" ;; esac
  refused "the former setting $name" "$key is no setting of this item: " -f "$CI" --set "$name=true"
  same "and it says what to do" 1 "$(grep -cF "${gone#* }" "$TMP/err")"
done
render "$TMP/platform.json" -f "$CI" --set _openova_standby=false --set openova.anything=x --set global.anything=x
same "what the platform writes itself is taken" "$(jq -S . "$TMP/ci.json")" "$(jq -S . "$TMP/platform.json")"
refused "the defaults of an earlier version" "these settings are missing: alarms, credit, images.secrets-birth. Each has a default in values.yaml. An upgrade with --reuse-values" -f "$CI" \
  --set alarms=null --set credit=null --set images.secrets-birth=null
refused "a label of the chart in the place of one for the cache" "cache.clientLabels.app.kubernetes.io/instance: this label is the chart's own" -f "$CI" --set 'cache.clientLabels.app\.kubernetes\.io/instance=x'
refused "a mail user without a password" "mail.username and mail.credential belong together" -f "$CI" --set mail.host=m --set mail.username=x
refused "a login at a mail server without encryption" "mail.tls is off" -f "$CI" --set mail.host=m --set mail.username=x --set mail.credential=x --set mail.tls=false
refused "somebody to tell of alarms, and no mail server" "alarms.email needs mail.host" -f "$CI" --set alarms.email=alarms@example.org
ALARMS="$(jq -r '.properties.alarms.properties.email.pattern' "$TMP/schema.json")"
for to in alarms alarms@ @example.org alarms@example@org 'alarms@example.org,other@example.org' 'Alarms <alarms@example.org>' '<alarms@example.org>'; do
  refused "alarms to $to" "alarms.email \"$to\" is not one e-mail address" -f "$CI" --set mail.host=m --set-json "alarms.email=$(jq -n --arg to "$to" '$to')"
  same "and the card takes it no more than the chart" "false" "$(jq -n --arg to "$to" --arg p "$ALARMS" '$to | test($p)')"
done
for n in 0 1.5 '"many"' 1000000001; do
  refused "a limit of the credit of $n" "credit.openBuilds is $n, not a whole number" -f "$CI" --set-json "credit.openBuilds=$n"
done
refused "a password by another name" "secretsBirth.epochs.service_token: this installation makes no value of that name" -f "$CI" --set secretsBirth.epochs.service_token=2
refused "a password that somebody else makes" "secretsBirth.epochs.events-password: this installation makes no value" -f "$CI" --set secretsBirth.epochs.events-password=2
refused "an epoch that is no number" "secretsBirth.epochs.service-token is two" -f "$CI" --set secretsBirth.epochs.service-token=two
refused "an epoch below 1" "secretsBirth.epochs.service-token is 0" -f "$CI" --set secretsBirth.epochs.service-token=0
for range in 10.20.0.0/99 10.20.0.0/33 0.0.0.0/0 10.0.0.0/7 999.1.1.1/16 10.20.0/16 010.1.1.1/16; do
  refused "the range $range" "databaseRanges: \"$range\" is not an address range" -f "$CI" --set-json "databaseRanges=[\"$range\"]"
done
refused "a Google client without its secret" "google.clientId and google.credential belong together" -f "$CI" --set google.clientId=x
refused "builds without their database" "builds.enabled needs a database" -f "$CI" --set builds.enabled=true
for k in storageAddress storageBucket storageKeyIdCredential storageKeyCredential apiKeyCredential workspace user; do
  refused "builds without $k" "builds.enabled needs builds.$k" -f "$CI" "${BUILD[@]}" --set "builds.$k="
done
for a in http://objects.example.org https://objects.example.org:9000 https://objects.example.org/grid; do
  refused "the store $a" "builds.storageAddress is not of the form" -f "$CI" "${BUILD[@]}" --set "builds.storageAddress=$a"
done
refused "a store with no room for one result" "builds.storageMegabytes is below 500" -f "$CI" "${BUILD[@]}" --set builds.storageMegabytes=499
for a in 203.0.113.0/99 203.0.113 2001:db8::1 carrier.example.org; do
  refused "the carrier $a" "carrierNatAddresses: \"$a\" is neither" -f "$CI" --set-json "carrierNatAddresses=[\"$a\"]"
done
for a in 10.1.2.3 172.31.0.0/16 192.168.1.1 100.64.0.0/10; do
  refused "a load balancer in the place of a carrier, $a" "carrierNatAddresses: \"$a\" is private" -f "$CI" --set-json "carrierNatAddresses=[\"$a\"]"
done
refused "a proxy without a certificate" "proxy.enabled needs proxy.certificateCredential" -f "$CI" --set proxy.enabled=true
refused "a password in the place of a name" "is not the name of a stored credential" -f "$CI" --set mail.host=m --set mail.username=x --set 'mail.credential=Pass word!'
helm template grid "$CHART" -n default -f "$CI" --set cache.host= --set events.host= > /dev/null 2> "$TMP/err" || true
same "everything that is missing is said at once" 2 "$(grep -cE '^  - (cache|events)[.]host is empty' "$TMP/err")"

[ "$bad" = 0 ] || { echo "render: FAILED" >&2; exit 1; }
echo "render: all cases passed"
