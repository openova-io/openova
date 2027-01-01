#!/usr/bin/env bash
# Render tests of bp-notification: the notification service of a Sovereign
# (platform/notification/DESIGN.md).
#
#   R1  The mode "own" with an offer: two replicas behind a disruption budget,
#       one ClusterIP Service without a node port, no Secret object, every
#       credential a mounted file, and mail leaves only to the mail server's
#       submission port. The Pods of the Organizations are admitted on 8080
#       alone, by the label the platform writes on their namespaces. The mail
#       server's pods alone reach the port for delivery reports, and only where
#       the envelope names the notice.
#   R2  The mode "own" without an offer (a new Sovereign before its owner
#       turned anything on): no mail login, no way out for mail, no route.
#   R3  The mode "parent": the one way out is the parent's address on 443, no
#       mail login is mounted, and the token for the parent carries the
#       audience <url>/callers/<id> and lives 600 seconds.
#   R4  The public route carries the three published requests and nothing
#       else, above all not the registration of callers.
#   R5  Every refusal of _helpers.tpl (notification.validate).
#   R6  The API of this Sovereign: one value, api.namespace, says from where
#       it is admitted and which account registers callers.
#   R7  onlyWhenUsed (the kit): nothing at all renders on a Sovereign without
#       a use for the service, and the whole service with an offer or in the
#       mode "parent". A refusal is one in every case.
#
# Run: bash platform/notification/chart/tests/render.sh [chart dir]. CI runs
# every chart/tests/*.sh as `bash <script> <chart dir>` under yq v4.44.3: no
# expression here starts with a literal.
set -euo pipefail
export LC_ALL=C

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
REPO="$(cd "$CHART_DIR/../../.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

FAIL=0
fail() { echo "  FAIL  $1"; FAIL=1; }
pass() { echo "  ok    $1"; }
die() { echo "FAIL: $1" >&2; exit 1; }
is() { if [ "$2" = "$3" ]; then pass "$1"; else fail "$1: got '$2', want '$3'"; fi; }

if ! ls "$CHART_DIR"/charts/*.tgz >/dev/null 2>&1; then
  had_lock=0; [ ! -e "$CHART_DIR/Chart.lock" ] || had_lock=1
  bash "$REPO/scripts/helm-dep.sh" build "$CHART_DIR" >/dev/null
  [ "$had_lock" = 1 ] || rm -f "$CHART_DIR/Chart.lock"
fi

APIS=(--api-versions apps/v1/Deployment --api-versions postgresql.cnpg.io/v1 --api-versions cilium.io/v2 --api-versions gateway.networking.k8s.io/v1)
BASE=(--set global.sovereignFQDN=t01.example.org --set global.registryMirror=registry.example.org)
POOLS=(--set "parentDomains[0].name=example.org" --set "parentDomains[0].role=primary" --set "parentDomains[1].name=homes.example.net" --set "parentDomains[1].role=org-pool")
OFFER=("${BASE[@]}" "${POOLS[@]}" --set offer.domain=notify.example.org)
PARENT=("${BASE[@]}" --set mailMode=parent --set parent.url=https://notification.parent.example.org --set parent.callerId=d-0123)

render() { helm template notification "$CHART_DIR" --namespace notification "${APIS[@]}" "$@"; }
# out <name> [args]: one render, kept as $TMP/<name>.yaml without the test's objects.
out() {
  local name=$1; shift
  render "$@" > "$TMP/$name.all" 2> "$TMP/$name.err" || { cat "$TMP/$name.err" >&2; die "the render '$name' failed"; }
  yq 'select(.metadata.annotations["helm.sh/hook"] != "test")' "$TMP/$name.all" > "$TMP/$name.yaml"
}
# get <render> <kind> <name> <expression>
get() { K="$2" N="$3" yq -N "select(.kind == strenv(K) and .metadata.name == strenv(N)) | $4" "$TMP/$1.yaml"; }
# kinds <render> <kind>: how many objects of the kind.
kinds() { grep -c "^kind: $2\$" "$TMP/$1.yaml" || true; }
# envof <render> <variable>
envof() { V="$2" yq -N 'select(.kind == "Deployment" and .metadata.name == "notification") | .spec.template.spec.containers[0].env[] | select(.name == strenv(V)) | .value' "$TMP/$1.yaml"; }
flat() { tr '\n' ' ' | sed 's/ $//'; }

out offer "${OFFER[@]}"
out ownsender "${OFFER[@]}" --set mail.envelopeSender=sender
out closed "${BASE[@]}"
out parent "${PARENT[@]}"
out unpublished "${OFFER[@]}" --set offer.publicRoute=false
out pivoted "${OFFER[@]}" --set global.imageRegistry=local.example.org
out reserved "${OFFER[@]}" --set "senderDomains.reserved={homes.example.net,rest.example.com}"
out defaults
out otherapi "${OFFER[@]}" --set api.namespace=other
out ownsubjects "${OFFER[@]}" --set api.namespace=other --set "adminSubjects[0]=system:serviceaccount:a:b"

echo "R1  mode own with an offer"
is "two replicas" "$(get offer Deployment notification .spec.replicas)" 2
is "one Pod stays during a drain" "$(get offer PodDisruptionBudget notification .spec.minAvailable)" 1
is "the Service is ClusterIP" "$(get offer Service notification .spec.type)" ClusterIP
for r in offer closed parent; do
  is "$r: no Secret object" "$(kinds "$r" Secret)" 0
  if grep -Eq 'nodePort|NodePort|type: LoadBalancer' "$TMP/$r.yaml"; then fail "$r: a node port or a balancer renders"; else pass "$r: no node port and no balancer"; fi
  is "$r: no variable and no volume reads a Secret" "$(grep -Ec 'secretKeyRef|secretRef|secretName' "$TMP/$r.yaml" || true)" 0
done
is "the mode" "$(envof offer NOTIFICATION_MODE)" own
is "the command is the new program" "$(get offer Deployment notification '.spec.template.spec.containers[0].command[0]')" /notices
is "the credentials are mounted files" \
  "$(get offer Deployment notification '.spec.template.spec.volumes[] | select(.csi) | .csi.volumeAttributes.secretProviderClass' | flat)" \
  "notification-bus-e1 notification notification-keys notification-mail"
is "no product sends from the Sovereign's name or a parent domain" "$(envof offer NOTIFICATION_RESERVED_DOMAINS)" t01.example.org,example.org,homes.example.net
is "senderDomains.reserved adds to them, each name once" "$(envof reserved NOTIFICATION_RESERVED_DOMAINS)" t01.example.org,example.org,homes.example.net,rest.example.com
out pools "${OFFER[@]}" --set-string "poolDomains=homes.example.net\, rest.example.com\,"
is "the pool domains of the kit add to them, each name once" "$(envof pools NOTIFICATION_RESERVED_DOMAINS)" t01.example.org,example.org,homes.example.net,rest.example.com
is "the login file" "$(envof offer NOTIFICATION_MAIL_PASSWORD_FILE)" /var/run/notification/mail/password
is "the sender" "$(envof offer NOTIFICATION_MAIL_FROM)" no-reply@notify.example.org
is "the envelope sender of each notice" "$(envof offer NOTIFICATION_MAIL_BOUNCE_DOMAIN)" notify.example.org
is "the sender where the envelope carries it" "$(envof ownsender NOTIFICATION_MAIL_FROM)" no-reply@notify.example.org
is "no bounce domain where the envelope carries the sender" "$(envof ownsender NOTIFICATION_MAIL_BOUNCE_DOMAIN)" ""
is "the login name is the name of the mail server's user" "$(get offer ConfigMap notification '.data["mail-user"]')" no-reply
is "the database address holds no credential" "$(envof offer NOTIFICATION_DATABASE_URL | grep -c '@' || true)" 0
is "mail leaves only to the mail server on 587" \
  "$(get offer CiliumNetworkPolicy notification '.spec.egress[] | select(.toPorts[0].ports[0].port == "587") | .toEndpoints[0].matchLabels["k8s:io.kubernetes.pod.namespace"] + "/" + .toEndpoints[0].matchLabels["k8s:app.kubernetes.io/name"]')" \
  platform/bp-stalwart-sovereign
REPORTS='.spec.ingress[] | select(.toPorts[].ports[].port == "2525") | .fromEndpoints[].matchLabels'
is "the service listens for delivery reports" "$(envof offer NOTIFICATION_REPORT_ADDR)" :2525
is "the port for delivery reports" "$(get offer Service notification '.spec.ports[] | select(.name == "reports") | .port')" 2525
is "the Pod names that port" "$(get offer Deployment notification '.spec.template.spec.containers[0].ports[] | select(.name == "reports") | .containerPort')" 2525
is "delivery reports come from the mail server's pods alone" \
  "$(get offer CiliumNetworkPolicy notification "$REPORTS | .[\"k8s:io.kubernetes.pod.namespace\"] + \"/\" + .[\"k8s:app.kubernetes.io/name\"]")" platform/bp-stalwart-sovereign
out outsiderelay "${OFFER[@]}" --set mail.namespace= --set mail.host=relay.example.org
for r in ownsender closed parent outsiderelay; do
  is "$r: no port for delivery reports" "$(grep -Ec '2525|NOTIFICATION_REPORT_ADDR' "$TMP/$r.yaml" || true)" 0
done
is "no way outside the cluster" "$(get offer CiliumNetworkPolicy notification '.spec.egress[] | select(.toFQDNs or .toCIDR or .toCIDRSet) | .toPorts[0].ports[0].port')" ""
is "the ports out, all of them" \
  "$(get offer CiliumNetworkPolicy notification '.spec.egress[].toPorts[].ports[].port' | sort -un | flat)" "53 443 587 4222 5432 6379 6443"

is "the database image comes from the installation's registry" \
  "$(get offer Cluster notification-pg .spec.imageName)" registry.example.org/proxy-ghcr/cloudnative-pg/postgresql:16.4
is "after the cutover the database image comes from the local registry" \
  "$(get pivoted Cluster notification-pg .spec.imageName)" local.example.org/proxy-ghcr/cloudnative-pg/postgresql:16.4
is "with its defaults the chart names the public database image" \
  "$(get defaults Cluster notification-pg .spec.imageName)" ghcr.io/cloudnative-pg/postgresql:16.4
is "with its defaults the chart names the public image of the function test" \
  "$(grep -c 'image: "docker.io/alpine/k8s:1.31.4"' "$TMP/defaults.all" || true)" 1
is "with its defaults no image names a placeholder registry" \
  "$(grep -Ec '(image|imageName): .*\.invalid/' "$TMP/defaults.all" || true)" 0
if render --set cnpg.cluster.imageName=proxy-quay/x/y:1 >/dev/null 2>"$TMP/unknown.err"; then
  fail "an image of an unknown upstream renders without a registry"
elif grep -q 'global.registryMirror is required for the image proxy-quay/x/y:1' "$TMP/unknown.err"; then
  pass "an image of an unknown upstream needs a registry"
else
  fail "the refusal does not name the image: $(cat "$TMP/unknown.err")"
fi

is "the Organizations are admitted by the label of their namespace" \
  "$(get offer CiliumNetworkPolicy notification '.spec.ingress[] | select(.fromEndpoints[0].matchExpressions[0].operator == "In") | .fromEndpoints[0].matchExpressions[0].key + " " + (.fromEndpoints[0].matchExpressions[0].values | join(",")) + " " + .toPorts[0].ports[].port')" \
  "k8s:io.cilium.k8s.namespace.labels.openova.io/tier org,corporate 8080"
is "nobody is admitted without a selector" \
  "$(get offer CiliumNetworkPolicy notification '.spec.ingress[] | select((.fromEntities == null) and ((.fromEndpoints | length) != 1)) | .toPorts')" ""

echo "R2  mode own without an offer"
is "no mail login" "$(grep -c 'notification-mail\|NOTIFICATION_MAIL_' "$TMP/closed.yaml" || true)" 0
is "no way out for mail" "$(get closed CiliumNetworkPolicy notification '.spec.egress[].toPorts[].ports[].port' | sort -un | flat)" "53 443 4222 5432 6379 6443"
is "no route" "$(kinds closed HTTPRoute)" 0
is "nothing is offered" "$(envof closed NOTIFICATION_OFFER_OUTSIDE)" false

echo "R3  mode parent"
is "the mode" "$(envof parent NOTIFICATION_MODE)" parent
is "the one way out is the parent's address" \
  "$(get parent CiliumNetworkPolicy notification '.spec.egress[] | select(.toFQDNs) | .toFQDNs[].matchName + ":" + .toPorts[0].ports[].port')" \
  notification.parent.example.org:443
is "no submission port" "$(get parent CiliumNetworkPolicy notification '.spec.egress[].toPorts[].ports[].port' | sort -un | flat)" "53 443 4222 5432 6379 6443"
is "no mail login" "$(grep -c 'notification-mail\|NOTIFICATION_MAIL_' "$TMP/parent.yaml" || true)" 0
TOKEN='.spec.template.spec.volumes[] | select(.name == "parent-token") | .projected.sources[0].serviceAccountToken'
is "the token's audience" "$(get parent Deployment notification "$TOKEN | .audience")" https://notification.parent.example.org/callers/d-0123
is "the token lives 600 seconds" "$(get parent Deployment notification "$TOKEN | .expirationSeconds")" 600
is "the parent's address" "$(envof parent NOTIFICATION_PARENT_URL)" https://notification.parent.example.org
is "a child publishes no route" "$(kinds parent HTTPRoute)" 0
is "a child admits no gateway" "$(get parent CiliumNetworkPolicy notification '.spec.ingress[] | select(.fromEntities) | .fromEntities[]' | flat)" "host remote-node"

echo "R4  the public route"
is "the host name" "$(yq -N 'select(.kind == "HTTPRoute") | .spec.hostnames[]' "$TMP/offer.yaml")" notification.t01.example.org
is "the TLS listeners only" "$(yq -N 'select(.kind == "HTTPRoute") | .spec.parentRefs[] | .port' "$TMP/offer.yaml" | flat)" 443
is "exactly the three published requests" \
  "$(yq -N 'select(.kind == "HTTPRoute") | .spec.rules[].matches[] | .method + " " + .path.type + " " + .path.value' "$TMP/offer.yaml" | flat)" \
  "POST Exact /v1/notices GET PathPrefix /v1/notices/ PUT Exact /v1/caller/keys"
is "the gateway is admitted while the route renders" "$(get offer CiliumNetworkPolicy notification '.spec.ingress[] | select(.fromEntities) | .fromEntities[]' | flat)" "host remote-node ingress"
is "offer.publicRoute=false: no route" "$(kinds unpublished HTTPRoute)" 0
is "offer.publicRoute=false: no gateway" "$(get unpublished CiliumNetworkPolicy notification '.spec.ingress[] | select(.fromEntities) | .fromEntities[]' | flat)" "host remote-node"

echo "R5  refusals"
# refuses <case> <message> [args]
refuses() {
  local case=$1 want=$2; shift 2
  if render "$@" > "$TMP/refused" 2>&1; then fail "$case: it renders"
  elif grep -qF -- "$want" "$TMP/refused"; then pass "$case"
  else fail "$case: another message: $(tail -n 1 "$TMP/refused" | cut -c1-200)"; fi
}
refuses "an unknown mail mode" "mailMode must be local, relay, none or parent" "${BASE[@]}" --set mailMode=smtp
refuses "an image by tag" "image.digest must be a sha256 digest" "${BASE[@]}" --set image.digest=latest
refuses "a database name with a quote" "cnpg.database must be" "${BASE[@]}" --set "cnpg.database=a'b"
refuses "no network policy" "networkPolicy.enabled must stay true" "${BASE[@]}" --set networkPolicy.enabled=false
refuses "a child that offers" "offer.domain must be empty in the mode parent" "${PARENT[@]}" --set offer.domain=notify.example.org
refuses "a parent without TLS" "parent.url must be https://<host>" "${PARENT[@]}" --set parent.url=http://notification.parent.example.org
refuses "a parent address with a path" "parent.url must be https://<host>" "${PARENT[@]}" --set parent.url=https://notification.parent.example.org/v1
refuses "a child without its name" "parent.callerId must be" "${PARENT[@]}" --set parent.callerId=
refuses "an offer that is no domain name" "offer.domain must be a domain name" "${BASE[@]}" --set offer.domain=notify_example
refuses "an offer without a mail server" "mail.host is required" "${OFFER[@]}" --set mail.host=
refuses "an unknown envelope sender" "mail.envelopeSender must be notice or sender" "${OFFER[@]}" --set mail.envelopeSender=other
refuses "an offer without the parent domains" "parentDomains is required when offer.domain is set" "${BASE[@]}" --set offer.domain=notify.example.org
refuses "an offer with an empty list from the kit" "parentDomains is required when offer.domain is set" "${BASE[@]}" --set offer.domain=notify.example.org --set-json 'parentDomains=[]'
refuses "additions in place of the parent domains" "parentDomains is required when offer.domain is set" "${BASE[@]}" --set offer.domain=notify.example.org --set "senderDomains.reserved={homes.example.net}"
refuses "a parent domain without a name" "parentDomains: each entry needs a name" "${BASE[@]}" --set-json 'parentDomains=[{"role":"primary"}]'
refuses "a parent domain that is no map" "parentDomains: each entry needs a name" "${BASE[@]}" --set-json 'parentDomains=["example.org"]'
refuses "a parent domain that is no domain name" "is a domain name, not \"*.example.net\"" "${BASE[@]}" --set-json 'parentDomains=[{"name":"*.example.net"}]'
refuses "a reserved domain that is none" "senderDomains.reserved: \"*.example.net\" is no domain name" "${BASE[@]}" --set "senderDomains.reserved={*.example.net}"
refuses "pool domains in place of the parent domains" "parentDomains is required when offer.domain is set" "${BASE[@]}" --set offer.domain=notify.example.org --set poolDomains=homes.example.net
refuses "a pool domain that is none" "poolDomains: \"*.example.net\" is no domain name" "${BASE[@]}" --set "poolDomains=*.example.net"
refuses "no administrator" "adminSubjects must name at least one identity" "${BASE[@]}" --set adminSubjects=null
for ns in "" "Other" "a.b" "a,b"; do
  refuses "the namespace of the API: '$ns'" "api.namespace must be the name of a namespace" "${BASE[@]}" --set "api.namespace=${ns/,/\\,}"
done
refuses "a current key that does not exist" "vaultKeys.current must be one of vaultKeys.ids" "${BASE[@]}" --set vaultKeys.current=k9
refuses "a key without its generated value" "generatedSecrets.notification-vault-k2 is missing" "${BASE[@]}" --set vaultKeys.ids[0]=k1 --set vaultKeys.ids[1]=k2
if helm template notification "$CHART_DIR" --namespace notification "${BASE[@]}" --api-versions apps/v1/Deployment --api-versions postgresql.cnpg.io/v1 > "$TMP/refused" 2>&1; then
  fail "a cluster without Cilium: it renders"
elif grep -qF "does not serve cilium.io/v2" "$TMP/refused"; then pass "a cluster without Cilium"
else fail "a cluster without Cilium: another message"; fi

echo "R6  the API of this Sovereign"
APIPOD='.spec.ingress[0].fromEndpoints[].matchLabels | .["k8s:io.kubernetes.pod.namespace"] + "/" + .["k8s:app.kubernetes.io/name"]'
ACCOUNT=catalyst-api-cutover-driver
is "the API is admitted from catalyst-system" "$(get offer CiliumNetworkPolicy notification "$APIPOD")" catalyst-system/catalyst-api
is "its account registers callers" "$(envof offer NOTIFICATION_ADMIN_SUBJECTS)" "system:serviceaccount:catalyst-system:$ACCOUNT"
is "another namespace: the API is admitted from there alone" "$(get otherapi CiliumNetworkPolicy notification "$APIPOD")" other/catalyst-api
is "another namespace: the account there alone registers callers" "$(envof otherapi NOTIFICATION_ADMIN_SUBJECTS)" "system:serviceaccount:other:$ACCOUNT"
is "another namespace: the fixed one is nowhere" "$(grep -c 'catalyst-system' "$TMP/otherapi.yaml" || true)" 0
is "identities given by name stay as given" "$(envof ownsubjects NOTIFICATION_ADMIN_SUBJECTS)" system:serviceaccount:a:b

echo "R7  only where it is used"
USED=(--set onlyWhenUsed=true)
BUCKET=(--set cnpg.backup.objectStore.bucket=b --set cnpg.backup.objectStore.endpoint=https://s3.example.org --set cnpg.backup.region=r1)
for mode in local relay none; do
  out "unused-$mode" "${BASE[@]}" "${POOLS[@]}" "${USED[@]}" "${BUCKET[@]}" --set "mailMode=$mode"
  is "$mode without an offer: no object, no test" "$(grep -c "^kind:" "$TMP/unused-$mode.all" || true)" 0
done
for c in "offer ${OFFER[*]}" "parent ${PARENT[*]}"; do
  read -ra args <<< "$c"
  render "${args[@]:1}" > "$TMP/used.want"
  render "${args[@]:1}" "${USED[@]}" > "$TMP/used.got"
  if cmp -s "$TMP/used.want" "$TMP/used.got"; then pass "${args[0]}: the whole service"; else fail "${args[0]}: the switch changes the service"; fi
done
refuses "an offer with an empty list, behind the switch" "parentDomains is required when offer.domain is set" "${BASE[@]}" "${USED[@]}" --set offer.domain=notify.example.org --set-json 'parentDomains=[]'
refuses "a parent without an address, behind the switch" "parent.url must be https://<host>" "${PARENT[@]}" "${USED[@]}" --set parent.url=
refuses "an unknown mail mode, behind the switch" "mailMode must be local, relay, none or parent" "${BASE[@]}" "${USED[@]}" --set mailMode=smtp

[ "$FAIL" = 0 ] || die "render.sh: at least one check failed"
echo "render.sh: all checks passed"
