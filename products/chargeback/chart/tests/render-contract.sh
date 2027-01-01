#!/usr/bin/env bash
# bp-chargeback — render contract (EPIC #6723, ADR-0014 D4/D5).
#
# Asserts, at render time, the shape the bootstrap-kit slot 13f and the
# per-Org install both depend on:
#
#   1. DEFAULTS render a real Deployment (no smoke-render-mode annotation
#      needed): 2 replicas, distroless non-root 65532, read-only rootfs, drop
#      ALL, probes on the named `http` port, requests == limits, the
#      policy.cilium.io/enforced pod label, every spec §6 env, the
#      database of SEC-300 (DATABASE_URL the Cluster's address with no
#      credential, DATABASE_OPENBAO_ROLE, OPENBAO_ADDR, the projected token
#      of audience openbao, the wait-for-database gate), no
#      APP_ENCRYPTION_KEY, and no cloud endpoint with certificate checks on
#      (CLD-165: the installation gives the endpoint).
#   2. SOVEREIGN placement (sovereignFqdn set): HTTPRoute chargeback.<fqdn>
#      on kube-system/cilium-gateway; PUBLIC_URL derived; ClusterIP only;
#      NEVER an Ingress, NEVER a NodePort (§854).
#   3. PER-ORG placement: explicit hostname + console-gateway parentRef.
#   4. FAIL-CLOSED: no hostname resolvable → no HTTPRoute.
#   5. CNPs (cilium.io/v2 present): gateway `ingress` entity admit; egress
#      world/cluster/host/remote-node on 443 + 8080 + 5432 AND the kube-dns
#      53 UDP+TCP carve-out with the dns matchPattern (#4604 / #5617).
#   6. CNPG (postgresql.cnpg.io/v1 present): a Cluster whose owner is
#      declared login false and whose group role chargeback_rw is a member of
#      the owner, and the binder of platform/secrets-lib with the one dynamic
#      role chargeback.chargeback.chargeback.rw (SEC-300); no Secret object,
#      no sync Job; without the CRD neither renders but the rest does (kind
#      CI); cnpg.enabled=false is refused.
#   7. The cutover global.imageRegistry pivot re-prefixes the image.
#   9. The master key (SEC-257): a mounted value of the secret store (the
#      birth Job's plan, the SecretProviderClass, the pod's volume, mount
#      and path annotation), no key Job; a key the pod cannot read or a
#      seed that would birth a new key is refused.
#  10. The bus (BSS-090): default values render no NATS address and no
#      egress to the bus; nats.url renders NATS_URL, EVENT_SOURCE and the
#      egress to nats-system on 4222; nats.credsSecret the mounted
#      credentials file, only with a URL.
#  11. The wallet (BSS-122): default values render WALLET_PROVIDER internal
#      and nothing of the billing wallet; walletProvider commerce renders
#      BILLING_HOOK_URL, BILLING_HOOK_BEARER_FILE and the projected token of
#      audience billing-wallet, adapter on or off; never a hook Secret.
#  12. The daily run (BSS-639): one CronJob starts `erase-ended` once a day
#      with the engine's image, service account, database role and Pod
#      settings and nothing else of the engine; its Pod is no endpoint of the
#      Service and the engine's egress policy does not select it.
#
# Usage: tests/render-contract.sh [chart_dir]   (blueprint-release.yaml passes chart_dir)

set -euo pipefail


# The expected image tag is the chart appVersion — never a hardcoded literal
# (the 0.1.1 publish died on a stale 0.1.0 literal here).
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
version="$(awk '/^appVersion:/{gsub(/"/,"",$2); print $2}' "$SCRIPT_DIR/../Chart.yaml")"
[ -n "$version" ] || { echo "FAIL: could not read appVersion from Chart.yaml"; exit 1; }

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
helm="${HELM_BIN:-helm}"
FQDN=hw305.omani.works

# This chart declares the docrender sub-chart (#6867) and the secrets-lib
# library (SEC-257) as file:// dependencies,
# so `helm template` fails with "missing in charts/ directory" until it is
# resolved. blueprint-release.yaml and chart-tests-pr.yaml both run
# `helm dependency build` before these suites; a fresh clone has not, so
# resolve it here rather than fail with a message about a directory nobody
# deleted. The file:// URL resolves from the LOCAL committed bytes, no network.
if ! ls "$chart_dir"/charts/docrender-*.tgz "$chart_dir"/charts/secrets-lib-*.tgz >/dev/null 2>&1; then
  "$helm" dependency build "$chart_dir" >/dev/null 2>&1 || {
    echo "FAIL: could not resolve the dependencies of $chart_dir (docrender, secrets-lib)" >&2; exit 1; }
fi

run_tmp="$(mktemp -d)"
trap 'rm -rf "$run_tmp"' EXIT

render() {
  "$helm" template chargeback "$chart_dir" --namespace chargeback \
    --api-versions "cilium.io/v2" --api-versions "postgresql.cnpg.io/v1" "$@" 2>/dev/null
}
fail() { echo "FAIL: $*" >&2; exit 1; }
has() { grep -q -- "$2" <<<"$1" || fail "$3"; }
lacks() { grep -q -- "$2" <<<"$1" && fail "$3"; return 0; }
# deployment <render>: the Deployment's document alone (the birth Job and the
# SecretProviderClass of the master key carry tokens and audiences of their own).
deployment() { sed -n '/^kind: Deployment$/,/^---/p' <<<"$1"; }

# ── 1. defaults ────────────────────────────────────────────────────────────
def="$(render)"
has "$def" 'kind: Deployment' "defaults: no Deployment rendered"
has "$def" 'replicas: 2' "defaults: replicas is not 2"
has "$def" 'maxUnavailable: 1' "defaults: rollout strategy lacks integer maxUnavailable (#6079)"
has "$def" "image: ghcr.io/openova-io/chargeback:${version}" "defaults: image is not ghcr.io/openova-io/chargeback:<appVersion>"
has "$def" 'name: ghcr-pull' "defaults: imagePullSecrets ghcr-pull missing (#4111)"
has "$def" 'runAsNonRoot: true' "defaults: runAsNonRoot missing"
has "$def" 'runAsUser: 65532' "defaults: numeric runAsUser 65532 missing (#5114)"
has "$def" 'type: RuntimeDefault' "defaults: seccomp RuntimeDefault missing"
has "$def" 'readOnlyRootFilesystem: true' "defaults: readOnlyRootFilesystem missing"
has "$def" 'allowPrivilegeEscalation: false' "defaults: allowPrivilegeEscalation missing"
has "$def" 'drop: \["ALL"\]' "defaults: capabilities drop ALL missing"
has "$def" 'path: /readyz' "defaults: readiness /readyz missing"
has "$def" 'path: /healthz' "defaults: liveness /healthz missing"
# SEC-300: the engine waits in process for its first database user for up to
# credentialsWait before it listens; a startupProbe must hold the liveness
# probe off for that wait plus the 20 s connect, 60 s migration and 2 min
# offer seed that follow it (200 s), or the pod restarts instead of waiting.
wait_go="$SCRIPT_DIR/../../cmd/chargeback/database.go"
wait_min="$(sed -n 's/^const credentialsWait = \([0-9][0-9]*\) \* time\.Minute$/\1/p' "$wait_go" 2>/dev/null)"
[ -n "$wait_min" ] || fail "could not read credentialsWait (N * time.Minute) from $wait_go"
sp="$(sed -n '/^          startupProbe:$/,/^          [a-zA-Z]/p' <<<"$(deployment "$def")")"
grep -q -x '              path: /healthz' <<<"$sp" || fail "defaults: no startupProbe on /healthz"
sp_period="$(sed -n 's/^            periodSeconds: \([0-9][0-9]*\)$/\1/p' <<<"$sp")"
sp_fail="$(sed -n 's/^            failureThreshold: \([0-9][0-9]*\)$/\1/p' <<<"$sp")"
[ -n "$sp_period" ] && [ -n "$sp_fail" ] || fail "defaults: startupProbe lacks periodSeconds or failureThreshold"
[ $((sp_period * sp_fail)) -ge $((wait_min * 60 + 200)) ] \
  || fail "defaults: startupProbe allows $((sp_period * sp_fail)) s, less than credentialsWait ${wait_min} min + 200 s"
has "$def" 'policy.cilium.io/enforced: "true"' "defaults: pod label policy.cilium.io/enforced missing"
has "$def" 'automountServiceAccountToken: false' "defaults: SA token mounted — zero-RBAC contract broken"
for env in LISTEN_ADDR DATABASE_URL OPERATOR_EMAILS PUBLIC_URL \
           CLOUD_API_ENDPOINT_TEMPLATE CLOUD_API_INSECURE_TLS COLLECT_INTERVAL CTS_POLL_INTERVAL PROFILE; do
  has "$def" "name: $env" "defaults: env $env not wired"
done
lacks "$def" 'name: APP_ENCRYPTION_KEY' "defaults: env APP_ENCRYPTION_KEY rendered — the master key is the mounted file (SEC-257)"
# SEC-300: the database user comes from OpenBao. The values are exact: the
# Cluster's address without a credential, the role the binder writes, this
# region's OpenBao, and the projected token the engine logs in with.
dep="$(deployment "$def")"
env_of() { grep -A1 -x -- "            - name: $2" <<<"$1" | sed -n 2p; }
[ "$(env_of "$dep" DATABASE_URL)" = '              value: "postgres://chargeback-pg-rw.chargeback.svc.cluster.local:5432/chargeback?sslmode=require"' ] \
  || fail "defaults: DATABASE_URL is $(env_of "$dep" DATABASE_URL), not the Cluster's address without a credential"
[ "$(env_of "$dep" DATABASE_OPENBAO_ROLE)" = '              value: "chargeback.chargeback.chargeback.rw"' ] \
  || fail "defaults: DATABASE_OPENBAO_ROLE is $(env_of "$dep" DATABASE_OPENBAO_ROLE), not chargeback.chargeback.chargeback.rw"
[ "$(env_of "$dep" OPENBAO_ADDR)" = '              value: "https://openbao.openbao.svc.cluster.local:8202"' ] \
  || fail "defaults: OPENBAO_ADDR is $(env_of "$dep" OPENBAO_ADDR)"
lacks "$dep" 'secretKeyRef' "defaults: the Deployment reads a Secret key — the database credential must not come from a Secret"
tok="$(sed -n '/^        - name: openova-token$/,/expirationSeconds/p' <<<"$dep")"
[ "$(grep -c -x -E '                  (path: token|audience: openbao|expirationSeconds: 3600)' <<<"$tok")" = 3 ] \
  || fail "defaults: no projected token volume openova-token (path token, audience openbao, 3600 s)"
grep -A1 -x -- '            - name: openova-token' <<<"$dep" | grep -x '              mountPath: /var/run/secrets/openova-token' >/dev/null \
  || fail "defaults: the token is not mounted at /var/run/secrets/openova-token (baocreds.DefaultJWTFile)"
has "$def" 'name: wait-for-database$' "defaults: wait-for-database initContainer missing"
lacks "$def" 'wait-for-database-url' "defaults: the DSN gate of the deleted DSN Secret still renders"
# CLD-165: the cloud's endpoint is required with no default (the installation
# gives it through slot 13f, and the engine refuses to start without it), and
# the certificate is checked unless the installation says otherwise.
[ "$(env_of "$dep" CLOUD_API_ENDPOINT_TEMPLATE)" = '              value: ""' ] \
  || fail "defaults: CLOUD_API_ENDPOINT_TEMPLATE is $(env_of "$dep" CLOUD_API_ENDPOINT_TEMPLATE), not empty — the chart must carry no cloud endpoint"
[ "$(env_of "$dep" CLOUD_API_INSECURE_TLS)" = '              value: "false"' ] \
  || fail "defaults: CLOUD_API_INSECURE_TLS is $(env_of "$dep" CLOUD_API_INSECURE_TLS), not \"false\" — certificate checks are on by default"
given="$(deployment "$(render --set-string 'config.cloudApiEndpointTemplate=https://%s.%s.example-cloud.test' --set-string config.cloudApiInsecureTls=true)")"
[ "$(env_of "$given" CLOUD_API_ENDPOINT_TEMPLATE)" = '              value: "https://%s.%s.example-cloud.test"' ] \
  || fail "config.cloudApiEndpointTemplate is not rendered as CLOUD_API_ENDPOINT_TEMPLATE: $(env_of "$given" CLOUD_API_ENDPOINT_TEMPLATE)"
[ "$(env_of "$given" CLOUD_API_INSECURE_TLS)" = '              value: "true"' ] \
  || fail "config.cloudApiInsecureTls=true (the slot's string) is not rendered as CLOUD_API_INSECURE_TLS \"true\": $(env_of "$given" CLOUD_API_INSECURE_TLS)"
has "$def" 'value: "sovereign"' "defaults: PROFILE default missing"
# #7909 — a fresh Sovereign publishes the offer the engine ships: DEFAULT_OFFER
# is on by default (DESIGN.md §22.12), and a placement can turn it off.
grep -A1 -- 'name: DEFAULT_OFFER' <<<"$def" | grep 'value: "true"' >/dev/null || fail "defaults: DEFAULT_OFFER is not on — a fresh Sovereign would publish no packages (#7909)"
grep -A1 -- 'name: DEFAULT_OFFER' <<<"$(render --set config.defaultOffer=false)" | grep 'value: "false"' >/dev/null || fail "config.defaultOffer=false does not turn DEFAULT_OFFER off"
# requests == limits (Guaranteed QoS — the per-Org LimitRange requires 1:1, #4362)
req_cpu="$(grep -A2 'requests:' <<<"$def" | awk '/cpu:/ && !n {print $2; n=1}')"
lim_cpu="$(grep -A2 'limits:' <<<"$def" | awk '/cpu:/ && !n {print $2; n=1}')"
[ "$req_cpu" = "$lim_cpu" ] || fail "defaults: cpu requests ($req_cpu) != limits ($lim_cpu)"
# no route without a hostname (fail-closed)
lacks "$def" 'kind: HTTPRoute' "fail-closed broken: HTTPRoute rendered with no hostname"
# no origin and no FQDN → the public routes answer same-origin only
lacks "$def" 'name: PUBLIC_CALCULATOR_ORIGINS' "defaults: PUBLIC_CALCULATOR_ORIGINS rendered with no origin and no FQDN"

# ── 2. sovereign placement ────────────────────────────────────────────────
sov="$(render --set "sovereignFqdn=$FQDN")"
has "$sov" 'kind: HTTPRoute' "sovereign: no HTTPRoute rendered"
has "$sov" "\"chargeback.$FQDN\"" "sovereign: hostname chargeback.$FQDN missing"
has "$sov" 'name: cilium-gateway$' "sovereign: parentRef cilium-gateway missing"
has "$sov" 'namespace: kube-system' "sovereign: parentRef namespace kube-system missing"
has "$sov" "value: \"https://chargeback.$FQDN\"" "sovereign: PUBLIC_URL not derived from the FQDN"
has "$sov" 'type: ClusterIP' "sovereign: Service is not ClusterIP"
lacks "$sov" 'kind: Ingress' "an Ingress rendered — product charts use HTTPRoute ONLY"
grep -qi 'nodeport' <<<"$sov" && fail "NodePort rendered — §854 ABSOLUTE BAN"
# the Sovereign's own storefront is always a public-route CORS origin (0.1.58):
# alone when the operator set none, after the operator's list otherwise
has "$sov" "value: \"https://marketplace.$FQDN\"" "sovereign: PUBLIC_CALCULATOR_ORIGINS does not carry the storefront origin https://marketplace.$FQDN"
cors="$(render --set "sovereignFqdn=$FQDN" --set "publicCalculator.origins[0]=https://www.example.om")"
has "$cors" "value: \"https://www.example.om,https://marketplace.$FQDN\"" "sovereign: operator origins must precede the storefront origin in PUBLIC_CALCULATOR_ORIGINS"

# ── 3. per-Org placement ──────────────────────────────────────────────────
org="$(render --set "httpRoute.hostnames[0]=chargeback.demo.omani.homes" \
  --set httpRoute.parentRef.name=cilium-gateway-console \
  --set config.publicUrl=https://chargeback.demo.omani.homes)"
has "$org" 'chargeback.demo.omani.homes' "org: explicit hostname missing"
has "$org" 'cilium-gateway-console' "org: console gateway parentRef missing"

# ── 4. platform enforcement (DESIGN.md §9.6) ─────────────────────────────
# Enforcement runs on events (BSS-112): ENFORCEMENT_TRANSPORT renders from
# enforcement.transport, events by default and none on request, and nothing
# of the retired HTTP seam renders — no sovereign-admin URL, no bearer path,
# no platform-api volume, no second projected token. The value is read from
# the env entry itself, so a hard-coded or missing value fails both halves.
enforcement_value() { grep -A1 -- '- name: ENFORCEMENT_TRANSPORT$' <<<"$(deployment "$1")" | sed -n 's/^ *value: //p'; }
[ "$(enforcement_value "$sov")" = '"events"' ] || fail "enforcement: ENFORCEMENT_TRANSPORT is not \"events\" by default (got '$(enforcement_value "$sov")')"
none="$(render --set "sovereignFqdn=$FQDN" --set enforcement.transport=none)"
[ "$(enforcement_value "$none")" = '"none"' ] || fail "enforcement: enforcement.transport=none did not reach ENFORCEMENT_TRANSPORT (got '$(enforcement_value "$none")')"
lacks "$sov" 'PLATFORM_API' "enforcement: an env of the retired HTTP seam (PLATFORM_API_*) rendered"
lacks "$sov" 'platform-api' "enforcement: the retired platform-api token volume or mount rendered"
# The one projected token left is the OpenBao token of SEC-300 (openova-token).
[ "$(grep -c 'serviceAccountToken:' <<<"$(deployment "$sov")")" = 1 ] || fail "enforcement: a second projected token rendered"
# With the adapter on (the placement of the bootstrap-kit slot) the transport
# is the same and the retired seam stays absent.
enf="$(render --set "sovereignFqdn=$FQDN" --set adapter.enabled=true)"
[ "$(enforcement_value "$enf")" = '"events"' ] || fail "enforcement: ENFORCEMENT_TRANSPORT is not \"events\" with the adapter on (got '$(enforcement_value "$enf")')"
lacks "$enf" 'PLATFORM_API\|platform-api' "enforcement: the retired HTTP seam rendered with the adapter on"
# The wallet (BSS-122): by default the engine owns it — WALLET_PROVIDER
# internal, no billing URL, no wallet bearer, no third projected token.
# With commerce the URL, the bearer PATH and a projected token of audience
# billing-wallet (the billing service's TokenReview audience) all render,
# also with the adapter off (the binary then refuses to start), and no
# Secret-fed hook credential renders in either case.
[ "$(env_of "$enf" WALLET_PROVIDER)" = '              value: "internal"' ] || fail "wallet: WALLET_PROVIDER is not internal by default"
lacks "$enf" 'name: BILLING_HOOK_URL' "wallet: BILLING_HOOK_URL rendered with the engine owning the wallet"
lacks "$enf" 'name: BILLING_HOOK_BEARER_FILE' "wallet: BILLING_HOOK_BEARER_FILE rendered with the engine owning the wallet"
lacks "$enf" 'billing-wallet' "wallet: the billing-wallet token rendered with the engine owning the wallet"
wal="$(render --set "sovereignFqdn=$FQDN" --set adapter.enabled=true --set adapter.billingHook.walletProvider=Commerce \
  --set adapter.billingHook.url=http://billing.org-services.svc.cluster.local:8085)"
[ "$(env_of "$wal" WALLET_PROVIDER)" = '              value: "commerce"' ] || fail "wallet: walletProvider did not reach WALLET_PROVIDER lower-cased"
[ "$(env_of "$wal" BILLING_HOOK_URL)" = '              value: "http://billing.org-services.svc.cluster.local:8085"' ] || fail "wallet: url did not reach BILLING_HOOK_URL"
[ "$(env_of "$wal" BILLING_HOOK_BEARER_FILE)" = '              value: /var/run/secrets/billing-wallet/token' ] || fail "wallet: BILLING_HOOK_BEARER_FILE does not point at the projected token"
has "$wal" 'mountPath: /var/run/secrets/billing-wallet$' "wallet: the token volume is not mounted"
# wallet_token <render>: the volume billing-wallet-token, the Deployment's last.
wallet_token() { sed -n '/^        - name: billing-wallet-token$/,$p' <<<"$(deployment "$1")"; }
has "$(wallet_token "$wal")" 'audience: billing-wallet$' "wallet: the bearer is not a projected token of audience billing-wallet"
has "$(wallet_token "$wal")" 'expirationSeconds: 3600' "wallet: the projected token is not rotated hourly"
off="$(render --set "sovereignFqdn=$FQDN" --set adapter.billingHook.walletProvider=commerce)"
lacks "$off" 'name: ADAPTER_ENABLED' "wallet: ADAPTER_ENABLED rendered with the adapter off"
[ "$(env_of "$off" WALLET_PROVIDER)" = '              value: "commerce"' ] || fail "wallet: WALLET_PROVIDER dropped with the adapter off — the broken pair would go quiet"
lacks "$wal$enf" 'BILLING_HOOK_TOKEN\|BILLING_HOOK_CALLBACK_SECRET\|secretKeyRef' "wallet: a Secret-fed hook credential rendered — the wallet bearer is the projected token"

# ── 4b. the committed offer (BSS-107) ────────────────────────────────────
# With the adapter on, a Role in catalyst-system grants get, list and watch on
# the one ConfigMap commerce-offer — nothing else, no write — bound to the
# chart's ServiceAccount. With the adapter off nothing of it renders.
offer_role="$(sed -n '/^kind: Role$/,/^---/p' <<<"$enf" | sed -n '/^  name: .*-committed-offer$/,/^---/p')"
[ -n "$offer_role" ] || fail "committed offer: no Role named *-committed-offer with adapter.enabled=true"
has "$offer_role" 'namespace: catalyst-system' "committed offer: the Role is not in catalyst-system, where commerce-offer lives"
has "$offer_role" 'resourceNames: \["commerce-offer"\]' "committed offer: the Role is not scoped to the ConfigMap commerce-offer"
has "$offer_role" 'resources: \["configmaps"\]' "committed offer: the Role does not name configmaps"
has "$offer_role" 'verbs: \["get", "list", "watch"\]' "committed offer: the Role does not grant exactly get, list and watch"
[ "$(grep -c 'verbs:' <<<"$offer_role")" = 1 ] || fail "committed offer: the Role carries a second rule"
offer_binding="$(sed -n '/^kind: RoleBinding$/,/^---/p' <<<"$enf" | sed -n '/^  name: .*-committed-offer$/,/^---/p')"
has "$offer_binding" 'namespace: catalyst-system' "committed offer: the RoleBinding is not in catalyst-system"
has "$offer_binding" 'kind: ServiceAccount' "committed offer: the RoleBinding does not bind the chart's ServiceAccount"
lacks "$sov" 'committed-offer' "committed offer: the Role rendered with the adapter off"

# ── 5. CNPs ───────────────────────────────────────────────────────────────
has "$sov" 'kind: CiliumNetworkPolicy' "CNP: none rendered with cilium.io/v2 present"
has "$sov" 'name: chargeback-ingress' "CNP: ingress policy missing"
has "$sov" 'name: chargeback-egress' "CNP: egress policy missing"
has "$sov" '- ingress$' "CNP: gateway ingress ENTITY admit missing (#4180)"
# #6971 — the marketplace billing pod reads the public packages document in-cluster,
# admitted by an L7 rule on GET ^/api/v1/public/ only (no identity door, #6841).
has "$sov" 'app: org-billing' "CNP: public-reader (billing) admit missing (#6971)"
has "$sov" 'k8s:io.kubernetes.pod.namespace: org-services' "CNP: public-reader namespace missing (#6971)"
has "$sov" 'path: "\^/api/v1/public/\.\*"' "CNP: public-reader L7 path scope missing (#6971)"
has "$sov" 'method: "GET"' "CNP: public-reader L7 method scope missing (#6971)"
has "$sov" '- world$' "CNP: world egress missing"
has "$sov" '- remote-node$' "CNP: remote-node egress missing"
has "$sov" 'port: "443"' "CNP: 443 egress missing"
has "$sov" 'port: "5432"' "CNP: 5432 (CNPG) egress missing"
has "$sov" 'k8s-app: kube-dns' "CNP: DNS egress carve-out missing (#4604)"
has "$sov" 'port: "53"' "CNP: port 53 missing"
has "$sov" 'protocol: UDP' "CNP: DNS UDP missing"
has "$sov" 'matchPattern: "\*"' "CNP: dns matchPattern missing"
# SMTP submission opens ONLY when mail is configured — hw307 2026-09-07: the
# scheduled-report send timed out on 587 behind a policy that allowed
# 443/8080/5432 only; statements, budget alerts and reports were undeliverable.
lacks "$sov" 'port: "587"' "CNP: 587 rendered with no smtp.existingSecret"
mail="$(render --set "sovereignFqdn=$FQDN" --set smtp.existingSecret=sovereign-smtp-credentials)"
has "$mail" 'port: "587"' "CNP: SMTP 587 egress missing when smtp.existingSecret is set"
mail465="$(render --set "sovereignFqdn=$FQDN" --set smtp.existingSecret=x --set smtp.port=465)"
has "$mail465" 'port: "465"' "CNP: smtp.port not honoured on the egress policy"
nocnp="$("$helm" template chargeback "$chart_dir" --namespace chargeback --api-versions "postgresql.cnpg.io/v1" 2>/dev/null)"
lacks "$nocnp" 'kind: CiliumNetworkPolicy' "CNP rendered WITHOUT the cilium.io/v2 CRD (kind CI would fail)"

# ── 6. CNPG and the database engine of OpenBao (SEC-300) ───────────────────
has "$sov" 'kind: Cluster' "CNPG: Cluster missing with postgresql.cnpg.io/v1 present"
has "$sov" 'name: chargeback-pg$' "CNPG: cluster name chargeback-pg missing"
has "$sov" 'helm.sh/resource-policy: keep' "CNPG: resource-policy keep missing"
# The roles of the engine, exactly: the owner login false, chargeback_rw a
# member of the owner (the migrations change the owner's tables), no
# superuser login over the network.
roles="$(sed -n '/^kind: Cluster$/,/^---/p' <<<"$sov" | sed -n '/^  managed:$/,/^  enableSuperuserAccess:/p')"
want_roles='  managed:
    roles:
      - name: "chargeback"
        ensure: present
        login: false
      - name: "chargeback_rw"
        ensure: present
        login: false
        inRoles:
          - "chargeback"
  enableSuperuserAccess: false'
[ "$roles" = "$want_roles" ] || fail "CNPG: the managed roles are not the owner login false and chargeback_rw in the owner, with enableSuperuserAccess false:
$roles"
# The binder of platform/secrets-lib: its one dynamic role, and its Job.
grep -q -x -F '  chargeback.chargeback.chargeback.rw: "{\"database\":\"chargeback\",\"mode\":\"rw\",\"serviceAccount\":\"chargeback\",\"ttl\":\"1h\"}"' <<<"$sov" \
  || fail "CNPG: ConfigMap chargeback-pg-openbao-db-roles does not hold the role chargeback.chargeback.chargeback.rw of the billing pod (rw, 1h)"
[ "$(grep -c -x -E '  name: openbao-db-bind-[0-9a-f]{10}' <<<"$sov")" = 2 ] || fail "CNPG: the binder's Job and script ConfigMap openbao-db-bind-<hash> did not render"
has "$sov" '^  name: chargeback-pg-openbao-db-engine$' "CNPG: the rule that lets OpenBao reach the database on 5432 did not render: this namespace has a default deny"
grep -q -x -F '  chargeback.chargeback.chargeback.rw: "{\"database\":\"chargeback\",\"mode\":\"rw\",\"serviceAccount\":\"chargeback\",\"ttl\":\"20m\"}"' <<<"$(render --set cnpg.userTtl=20m)" \
  || fail "CNPG: cnpg.userTtl does not set the lease of the role"
lacks "$sov" 'db-dsn' "CNPG: the DSN Secret or its sync Job still renders"
lacks "$sov" '"helm.sh/hook"' "CNPG: a Helm hook renders — the DSN sync Job is gone"
# the real call form is `(lookup "v1" "Secret" ...)` — comments naming the word are fine.
grep -qE '\(\s*lookup\s+"' "$chart_dir"/templates/*.yaml "$chart_dir"/templates/_helpers.tpl && fail "a Helm lookup call is used — pattern A forbids it (#1834)"
nocrd="$("$helm" template chargeback "$chart_dir" --namespace chargeback --api-versions "cilium.io/v2" 2>/dev/null)"
lacks "$nocrd" 'kind: Cluster$' "CNPG Cluster rendered WITHOUT the CRD (cold install would fail)"
lacks "$nocrd" 'openbao-db-bind' "the binder rendered WITHOUT the CNPG CRD"
has "$nocrd" 'kind: Deployment' "without the CNPG CRD the Deployment must still render"
off_err="$("$helm" template chargeback "$chart_dir" --namespace chargeback --set cnpg.enabled=false 2>&1 >/dev/null)" && fail "cnpg.enabled=false rendered"
grep -q -F 'cnpg.enabled=false is not supported: the engine logs in as users that OpenBao issues for its own CNPG Cluster (SEC-300)' <<<"$off_err" \
  || fail "cnpg.enabled=false is not refused with its reason: $off_err"

# ── 7. cutover image pivot ────────────────────────────────────────────────
piv="$(render --set global.imageRegistry=registry.$FQDN)"
has "$piv" "image: registry.$FQDN/openova-io/chargeback:${version}" "pivot: global.imageRegistry not honored for the app image"
has "$piv" "registry.$FQDN/proxy-ghcr/cloudnative-pg/postgresql:16.4" "pivot: global.imageRegistry not honored for the wait-for-database image"

# ── #6819: the apiserver leg of the egress policy ────────────────────────────
# The OpenOva adapter reads the cluster through kubernetes.default.svc. The
# policy once allowed host/remote-node on :443 only; the Service port DNATs to
# the node's :6443 and Cilium enforces the POST-DNAT port, so the packet was
# dropped and the call timed out (measured on hw307 2026-09-02 with the
# DSN-sync Job this chart had before SEC-300).
api="$(render)"
has "$api" 'kube-apiserver' \
  "#6819: the egress policy does not name the kube-apiserver entity — the adapter's apiserver calls are dropped"

# The entity must be its OWN rule: toPorts applies to the whole rule, so folding
# it into the workload block clamps it to 443/8080/5432 and reproduces the drop.
api_ports="$(sed -n '/- kube-apiserver/,/^    - /p' <<<"$api" | grep -oE 'port: "[0-9]+"' | grep -oE '[0-9]+' | sort -u | tr '\n' ',')"
[ "$api_ports" = "443,6443," ] || fail \
  "#6819: the kube-apiserver rule must carry :443 AND :6443 and nothing else (got '$api_ports')"

# Vacuity control — the workload rule must still be present with its own port,
# so this check cannot pass on a policy that lost its main egress leg.
has "$api" 'port: "5432"' \
  "#6819 control: the workload egress rule (:5432 to the CNPG Cluster) vanished — the render is not the policy this test thinks it is"

# SEC-300: the engine reaches this region's OpenBao server pods on 8200 and
# 8202 (SEC-330), as a rule of its own (toPorts clamps a whole rule), and
# nothing else on those ports.
egress="$(sed -n '/^kind: CiliumNetworkPolicy$/,/^---/p' <<<"$api" | sed -n '/name: chargeback-egress$/,/^---/p')"
bao_rule='    - toEndpoints:
        - matchLabels:
            k8s:io.kubernetes.pod.namespace: "openbao"
            app.kubernetes.io/name: openbao
            component: server
      toPorts:
        - ports:
            - port: "8200"
              protocol: TCP
            - port: "8202"
              protocol: TCP'
[[ "$egress" == *"$bao_rule"* ]] && [ "$(grep -c -F 'port: "8200"' <<<"$egress")" = 1 ] \
  && [ "$(grep -c -F 'port: "8202"' <<<"$egress")" = 1 ] \
  || fail "SEC-300: the egress policy has no rule of its own to the OpenBao server pods on 8200 and 8202 (the engine's login and db/creds/)"

# ── 8. Sovereign compliance seams (bp-kyverno-policies, hw307 2026-09-11) ──
# The shapes below are what the policies' own patterns accept
# (platform/kyverno-policies/chart/templates/baseline/); tests/kyverno-policies.sh
# runs the real policy set against the render. Both halves of every toggle are
# asserted so the seam cannot pass vacuously.
has "$def" 'prometheus.io/scrape: "true"' "prometheus-scrape: pod template lacks prometheus.io/scrape"
has "$def" 'prometheus.io/port: "8080"' "prometheus-scrape: prometheus.io/port is not the http port"
has "$def" 'prometheus.io/path: "/metrics"' "prometheus-scrape: prometheus.io/path is not /metrics"
has "$def" 'instrumentation.opentelemetry.io/inject-go: "opentelemetry/default"' "otel-injected: inject-go annotation missing or not the Sovereign's opentelemetry/default CR"
lacks "$def" 'instrumentation.opentelemetry.io/otel-go-auto-target-exe:' "otel-injected: otel-go-auto-target-exe annotation rendered — that turns inject-go into a privileged eBPF sidecar injection"
has "$def" 'topologySpreadConstraints:' "topology-spread: no topologySpreadConstraints"
has "$def" 'topologyKey: "kubernetes.io/hostname"' "topology-spread: topologyKey is not kubernetes.io/hostname"
has "$def" 'whenUnsatisfiable: "ScheduleAnyway"' "topology-spread: whenUnsatisfiable must be ScheduleAnyway (single-node Sovereign)"
has "$def" 'maxSkew: 1' "topology-spread: maxSkew 1 missing"
off="$(render --set metrics.scrape=false --set otel.instrumentation= --set topologySpread.enabled=false)"
lacks "$off" 'prometheus.io/scrape' "prometheus-scrape: annotation rendered with metrics.scrape=false"
lacks "$off" 'inject-go' "otel-injected: annotation rendered with otel.instrumentation empty"
lacks "$off" 'topologySpreadConstraints' "topology-spread: constraints rendered with topologySpread.enabled=false"
# resource-requests (Enforce) evaluates the Pod CNPG creates from the Cluster
# spec — the render carries the spec, so assert requests AND limits there.
# The numbers are the 2026-09-27 sizing: at 1.2 M ledger rows the previous
# 1 GiB / work_mem 4 MB instance spilled 149 GB of sorts to disk and a
# customer page took ten seconds. Pin them, and the parameters that go with
# them, so a values edit cannot quietly starve the database again.
cnpg_doc="$(sed -n '/^kind: Cluster$/,/^---/p' <<<"$sov")"
cnpg_res="$(sed -n '/^  resources:/,/^  [a-z]/p' <<<"$cnpg_doc")"
grep -qE '^\s+cpu: 500m' <<<"$cnpg_res" || fail "resource-requests: CNPG Cluster spec.resources.requests.cpu missing or below 500m (Pod/chargeback-pg-1 would be BestEffort or starved)"
grep -qE '^\s+memory: 1Gi' <<<"$cnpg_res" || fail "resource-requests: CNPG Cluster spec.resources.requests.memory missing or below 1Gi"
grep -qE '^\s+memory: 2Gi' <<<"$cnpg_res" || fail "resource-limits: CNPG Cluster spec.resources.limits.memory missing or below 2Gi"
cnpg_params="$(sed -n '/^  postgresql:/,/^  [a-z]/p' <<<"$cnpg_doc")"
grep -qE '^\s+shared_buffers: "512MB"' <<<"$cnpg_params" || fail "CNPG Cluster spec.postgresql.parameters.shared_buffers missing (the 128 MB default cannot hold the ledger's working set)"
grep -qE '^\s+work_mem: "32MB"' <<<"$cnpg_params" || fail "CNPG Cluster spec.postgresql.parameters.work_mem missing (at 4 MB every summary aggregate sorts on disk)"
grep -qE '^\s+random_page_cost: "1.1"' <<<"$cnpg_params" || fail "CNPG Cluster spec.postgresql.parameters.random_page_cost missing (the 4.0 default plans for spinning disks the volume is not)"
# secret-not-in-env: no env whose NAME matches the policy regex may carry a
# literal value. Mirror the policy's own predicate over every env entry.
# The renderer's shared secret is set so the render carries a secretKeyRef-fed
# secret-shaped name for the control below (the master key is a file since
# SEC-257, no env; the wallet bearer is a projected file since BSS-122, its
# env a path the scan must pass).
scan="$(render --set "sovereignFqdn=$FQDN" --set adapter.enabled=true \
  --set adapter.billingHook.walletProvider=commerce \
  --set adapter.billingHook.url=http://billing.org-services.svc.cluster.local:8085 \
  --set docrender.enabled=true --set docrender.auth.existingSecret=chargeback-docrender)"
has "$scan" 'name: BILLING_HOOK_BEARER_FILE' "secret-not-in-env: the scan render carries no wallet bearer path to judge"
plain_secret_env="$(awk '
  /^ *- name: [A-Za-z_]+$/ { n=$3; if ((getline nx) > 0 && toupper(n) ~ /PASSWORD|TOKEN|KEY|SECRET/ && nx ~ /^ *value:/) print n }
' <<<"$scan" | sort -u | tr '\n' ' ')"
[ -z "$plain_secret_env" ] || fail "secret-not-in-env: env with a literal value and a secret-shaped name: $plain_secret_env — rename it (a path/object name) or make it a secretKeyRef"
# control: the same scan must see the secretKeyRef-fed secret names, else it
# is not reading the render at all.
seen_secret_env="$(awk '/^ *- name: [A-Za-z_]+$/ { if (toupper($3) ~ /PASSWORD|TOKEN|KEY|SECRET/) print $3 }' <<<"$scan" | sort -u | tr '\n' ' ')"
[ "$seen_secret_env" = "DOCRENDER_TOKEN RENDER_TOKEN " ] || fail "secret-not-in-env control: the env scan saw '$seen_secret_env', not exactly the secretKeyRef-fed DOCRENDER_TOKEN (engine) and RENDER_TOKEN (renderer)"

# ── 9. the master key (SEC-257) ──────────────────────────────────────────
# A mounted value of the secret store through platform/secrets-lib, for the
# release of slot 13f (chargeback) and for a release of another name (acme):
# the birth Job's one plan line (the pod's service account, length 43, no
# symbols, seeded from key APP_ENCRYPTION_KEY of the Secret the key Job wrote,
# this region only), the SecretProviderClass that mounts it, the pod's volume,
# mount and path annotation, and the seed Role scoped to that one Secret. No
# key Job, no Secret and no variable of the key remain.
# masterkey <render> <service account> <release fullname> <release name>
masterkey() {
  local out="$1" sa="$2" full="$3" rel="$4" path n spc dep role
  path="mounted/data/chargeback/sa/$sa/app-encryption-key/e1"
  n="$(grep -c -x -F "    chargeback/sa/$sa/app-encryption-key/e1 43 0 seed:$full-app-key/APP_ENCRYPTION_KEY self" <<<"$out" || true)"
  [ "$n" = 1 ] || fail "master key ($full): the birth Job's plan line (sa $sa, length 43, seeded from $full-app-key/APP_ENCRYPTION_KEY) appears $n times, not once"
  n="$(grep -c -x -F '  plan: |' <<<"$out" || true)"
  [ "$n" = 1 ] || fail "master key ($full): $n birth plans rendered, not one"
  spc="$(sed -n '/^kind: SecretProviderClass$/,/^---/p' <<<"$out")"
  for line in "  name: $full" '  provider: openbao' '    roleName: workload' '    audience: openbao' \
              '      - objectName: app-encryption-key' "        secretPath: $path" '        secretKey: password'; do
    grep -q -x -F -- "$line" <<<"$spc" || fail "master key ($full): the SecretProviderClass lacks the line '$line'"
  done
  lacks "$spc" 'secretObjects' "master key ($full): the SecretProviderClass syncs the key into a Secret object"
  dep="$(deployment "$out")"
  grep -q -x -F -- "      serviceAccountName: $sa" <<<"$dep" || fail "master key ($full): the billing pod does not run as $sa, the service account of the key's path"
  grep -q -x -F -- "        secrets.openova.io/app-encryption-key: \"$path\"" <<<"$dep" || fail "master key ($full): the pod template lacks the annotation of the key's path (an epoch raise would not roll the pod)"
  grep -A2 -x -F -- '            - name: openova-secrets' <<<"$dep" | grep -x -F '              mountPath: /var/run/secrets/openova' >/dev/null || fail "master key ($full): the container does not mount volume openova-secrets at /var/run/secrets/openova"
  grep -A6 -x -F -- '        - name: openova-secrets' <<<"$dep" | grep -x -F "              secretProviderClass: $full" >/dev/null || fail "master key ($full): volume openova-secrets is not the CSI volume of SecretProviderClass $full"
  role="$(sed -n '/^kind: Role$/,/^---/p' <<<"$out" | sed -n "/^  name: $rel-secrets-birth-seed$/,/^---/p")"
  grep -q -F "$full-app-key" <<<"$role" || fail "master key ($full): Role $rel-secrets-birth-seed does not name Secret $full-app-key"
  lacks "$out" "^  name: $full-app-key\$" "master key ($full): an object named $full-app-key rendered (the key Job, its RBAC or a Secret): the Secret is only read"
  lacks "$out" 'head -c 32 /dev/urandom' "master key ($full): the key Job's generation step rendered"
}
masterkey "$sov" chargeback chargeback chargeback
masterkey "$("$helm" template acme "$chart_dir" --namespace chargeback --set "sovereignFqdn=$FQDN" 2>/dev/null)" acme-chargeback acme-chargeback acme
# The chart refuses a key the billing pod could not read, and a name the chart
# sets from the release (a seed of another name would birth a new key over the
# stored envelopes); each case names its rule.
refused() {
  local want="$1"; shift
  local err rc=0
  err="$("$helm" template chargeback "$chart_dir" --namespace chargeback "$@" 2>&1 >/dev/null)" || rc=$?
  [ "$rc" != 0 ] || fail "refusal: the render with '$*' succeeded"
  grep -q -F -- "$want" <<<"$err" || fail "refusal: the render with '$*' failed without '$want': $err"
}
refused 'generatedSecrets.app-encryption-key.serviceAccount is set by the chart from the release name' --set generatedSecrets.app-encryption-key.serviceAccount=other
refused 'generatedSecrets.app-encryption-key.seedFrom is set by the chart from the release name' --set generatedSecrets.app-encryption-key.seedFrom.name=other
refused 'generatedSecrets.app-encryption-key must be a mounted value' --set generatedSecrets.app-encryption-key.delivery=synced
refused 'generatedSecrets.app-encryption-key must have scope sa' --set generatedSecrets.app-encryption-key.scope=shared
refused 'generatedSecrets.app-encryption-key.key is not allowed: SecretProviderClass reads the key password' --set generatedSecrets.app-encryption-key.key=document
refused "generatedSecrets.app-encryption-key.perRelease is not allowed: SecretProviderClass reads the path of the value's own name" --set generatedSecrets.app-encryption-key.perRelease=true

# ── 10. the platform's bus (BSS-090) ──────────────────────────────────────
# Default values render no NATS address, no setting of the bus and no egress
# to it; nats.url renders NATS_URL, the event source and the egress rule to
# the bus of nats-system on 4222 (in the egress policy alone); credsSecret
# adds the credentials file, and only with a URL.
for r in "$def" "$sov"; do
  for absent in 'nats://' 'name: NATS_URL' 'name: EVENT_SOURCE' 'name: NATS_CREDS_FILE' 'name: nats-creds' 'port: "4222"' 'namespace: nats-system'; do
    lacks "$r" "$absent" "bus: '$absent' rendered with nats.url empty"
  done
done
NATS=nats://nats-jetstream.nats-system.svc.cluster.local:4222
egress_of() { sed -n '/^kind: CiliumNetworkPolicy$/,/^---/p' <<<"$1" | sed -n '/^  name: chargeback-egress$/,/^---/p'; }
bus="$(render --set "sovereignFqdn=$FQDN" --set "nats.url=$NATS")"
dep="$(deployment "$bus")"
[ "$(env_of "$dep" NATS_URL)" = "              value: \"$NATS\"" ] || fail "bus: NATS_URL is $(env_of "$dep" NATS_URL), not $NATS"
[ "$(env_of "$dep" EVENT_SOURCE)" = "              value: \"chargeback/$FQDN\"" ] || fail "bus: EVENT_SOURCE is $(env_of "$dep" EVENT_SOURCE), not chargeback/$FQDN"
lacks "$bus" 'name: NATS_CREDS_FILE' "bus: NATS_CREDS_FILE rendered with nats.credsSecret empty"
lacks "$bus" 'name: nats-creds' "bus: the credentials volume rendered with nats.credsSecret empty"
grep -A4 -x -F -- '            k8s:io.kubernetes.pod.namespace: nats-system' <<<"$(egress_of "$bus")" | grep -x -F '            - port: "4222"' >/dev/null \
  || fail "bus: the egress policy does not open namespace nats-system on 4222"
[ "$(grep -c -F 'k8s:io.kubernetes.pod.namespace: nats-system' <<<"$bus")" = 1 ] || fail "bus: the rule to nats-system is not in the egress policy alone"
# On the platform's bus the service signs in with its own account; on another
# bus, or with a credentials file, it has none.
[ "$(env_of "$dep" NATS_USER)" = '              value: chargeback' ] || fail "bus: NATS_USER is $(env_of "$dep" NATS_USER), not chargeback"
grep -x -F -- '              secretProviderClass: chargeback-bus-e1' <<<"$dep" >/dev/null || fail "bus: the password of the account is not mounted"
[ "$(grep -c -x -F '  name: chargeback-bus-e1' <<<"$bus")" = 1 ] || fail "bus: the class of the password is not rendered once"
creds="$(render --set "sovereignFqdn=$FQDN" --set "nats.url=$NATS" --set nats.credsSecret=chargeback-nats)"
other="$(render --set "sovereignFqdn=$FQDN" --set nats.url=nats://bus.example.org:4222)"
for r in "$creds" "$other"; do
  for absent in 'name: NATS_USER' 'name: NATS_SIGNIN_FILE' 'chargeback-bus-e1'; do lacks "$r" "$absent" "bus: '$absent' rendered beside another sign-in"; done
done
dep="$(deployment "$creds")"
[ "$(env_of "$dep" NATS_CREDS_FILE)" = '              value: /var/run/secrets/nats/nats.creds' ] || fail "bus: NATS_CREDS_FILE is $(env_of "$dep" NATS_CREDS_FILE)"
grep -A2 -x -F -- '            - name: nats-creds' <<<"$dep" | grep -x -F '              mountPath: /var/run/secrets/nats' >/dev/null || fail "bus: the credentials are not mounted at /var/run/secrets/nats"
grep -A6 -x -F -- '        - name: nats-creds' <<<"$dep" | grep -x -F '            secretName: chargeback-nats' >/dev/null || fail "bus: volume nats-creds is not the Secret chargeback-nats"
grep -A8 -x -F -- '        - name: nats-creds' <<<"$dep" | grep -x -F '              - key: nats.creds' >/dev/null || fail "bus: volume nats-creds does not mount the key nats.creds"
nourl="$(render --set "sovereignFqdn=$FQDN" --set nats.credsSecret=chargeback-nats)"
lacks "$nourl" 'name: NATS_CREDS_FILE' "bus: NATS_CREDS_FILE rendered without nats.url"
lacks "$nourl" 'name: nats-creds' "bus: the credentials volume rendered without nats.url"

# ── 12. the daily run (BSS-639) ───────────────────────────────────────────
echo "$sov" > "$run_tmp/sov.yaml"
q() { yq ea "$1" "${2:-$run_tmp/sov.yaml}"; }
same() { [ "$2" = "$3" ] || fail "daily run: $1 is [$2], want [$3]"; }
cj='[select(.kind == "CronJob")]'
pod="$cj"' | .[0].spec.jobTemplate.spec.template'
eng='[select(.kind == "Deployment" and .metadata.name == "chargeback")] | .[0].spec.template'
same "the CronJobs of the render" "$(q "$cj"' | map(.metadata.name) | join(",")')" chargeback-erase-ended
same "the schedule" "$(q "$cj"' | .[0].spec | .schedule + "|" + .timeZone + "|" + .concurrencyPolicy + "|" + (.startingDeadlineSeconds | tostring) + "|" + (.successfulJobsHistoryLimit | tostring) + "|" + (.failedJobsHistoryLimit | tostring)')" '41 2 * * *|Etc/UTC|Forbid|43200|1|3'
deadline="$(q "$cj"' | .[0].spec.jobTemplate.spec.activeDeadlineSeconds')"
[ "$deadline" -ge $((wait_min * 60 + 300)) ] || fail "daily run: activeDeadlineSeconds $deadline is not 5 minutes above credentialsWait ${wait_min} min"
same "the managed-by label of Job and Pod" "$(q "$cj"' | .[0].spec.jobTemplate | .metadata.labels["app.kubernetes.io/managed-by"] + "|" + .spec.template.metadata.labels["app.kubernetes.io/managed-by"]')" 'flux|flux'
same "the program's arguments" "$(q "$pod"' | .spec.containers | map((.command // [] | join(" ")) + "|" + (.args | join(" "))) | join(";")')" '|erase-ended'
same "the restart policy" "$(q "$pod"' | .spec.restartPolicy')" Never
for path in .spec.serviceAccountName .spec.automountServiceAccountToken .spec.imagePullSecrets .spec.securityContext \
            '.spec.containers[0].image' '.spec.containers[0].securityContext' '.metadata.labels["policy.cilium.io/enforced"]' \
            '.spec.volumes[] | select(.name == "openova-token")' '.spec.volumes[] | select(.name == "openbao-listener-ca")' \
            '.spec.containers[0].volumeMounts[] | select(.name == "openova-token")' '.spec.containers[0].volumeMounts[] | select(.name == "openbao-listener-ca")'; do
  want="$(q "$eng | $path | ... comments=\"\"")"
  [ -n "$want" ] && [ "$want" != null ] || fail "daily run: the engine has no $path to compare with"
  same "$path" "$(q "$pod | $path | ... comments=\"\"")" "$want"
done
same "the environment" "$(q "$pod"' | .spec.containers[0].env | map(.name) | join(",")')" DATABASE_URL,DATABASE_OPENBAO_ROLE,OPENBAO_ADDR,OPENBAO_CA_FILE
for env in DATABASE_URL DATABASE_OPENBAO_ROLE OPENBAO_ADDR OPENBAO_CA_FILE; do
  value=".spec.containers[0].env[] | select(.name == \"$env\") | .value"
  same "$env" "$(q "$pod | $value")" "$(q "$eng | $value")"
done
same "the volumes" "$(q "$pod"' | .spec.volumes | map(.name) | join(",")')" openova-token,openbao-listener-ca
same "requests and limits" "$(q "$pod"' | .spec.containers[0].resources | .requests.cpu + "|" + .requests.memory + "|" + .limits.cpu + "|" + .limits.memory')" '100m|128Mi|100m|128Mi'
label="$(q "$pod"' | .metadata.labels["app.kubernetes.io/name"]')"
[ "$label" != "$(q '[select(.kind == "Service" and .metadata.name == "chargeback")] | .[0].spec.selector["app.kubernetes.io/name"]')" ] \
  || fail "daily run: its Pod is an endpoint of the engine's Service"
same "the network policies of the chart that select its Pod" "$(q '[select(.kind == "CiliumNetworkPolicy" or .kind == "NetworkPolicy")] | map(select((.spec.endpointSelector.matchLabels // .spec.podSelector.matchLabels)["app.kubernetes.io/name"] == "'"$label"'")) | length')" 0

echo "PASS: bp-chargeback render contract (defaults + sovereign + per-Org + fail-closed + CNP + CNPG + pivot + #6819 apiserver egress + compliance seams + mounted master key + bus + wallet + daily run)"
