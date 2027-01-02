#!/usr/bin/env bash
# bp-ping chart test: bash products/ping/chart/tests/render.sh [<chart dir>]
# Without an argument it tests the chart it lives in. Needs helm, yq, jq and awk.
#
# U  Nothing bound (the defaults): the three ServiceAccounts and the network fence, whole; no workload.
# D  The defaults: whatever runs an image that is not ours is off, no host outside is open, and the
#    images of Ping are the platform's, by tag and digest once they are published.
# M  The four bindings, published images, the two cache instances and the birth Job alone: 15
#    services, one pod each, on the test network, with no payout, public route, job, gate or fixed
#    sign-in code. And without the birth Job: no switch on, no registry needed.
# W  Every pod of ci/render-values.yaml (everything on): non-root by number, read-only root, no
#    privilege, no API token, requests and limits, probes, an image by tag and digest through the
#    registry of the installation, listed for a release, with the pull secret; the port of each
#    service; on an update the new pod of a service is ready before the old one goes, only the
#    gate stops first; a budget and a spread with two pods only.
# S  Services: ClusterIP only, each selecting its own pods; no NodePort, LoadBalancer or Ingress.
# C  Credentials: no Secret object, no reference to one, no ExternalSecret, no RBAC object. A
#    variable with a credential's name is only ever the path of a mounted file, and each pod mounts
#    exactly the files its variables name, those of a provider only while its entry is on. The
#    generated values are read where the birth Job writes them, each under the one ServiceAccount
#    that reads it. The database files are the keys of the postgres v1 contract in its order,
#    wherever they lie. No setting is given both as a value and as a file. A raised epoch starts new
#    pods.
# V  The caches: no server of ours. Each service that uses one meets, in the objects of
#    platform/valkey-instance itself, the address, the port, the password and the network rule of its
#    instance, auth another one than the rest; no order leaves one out or gives both the same name.
# R  The public paths, exactly the table below, and nothing inside made public. Every route, the
#    gate's too, hangs on the encrypted listener of the Organization alone.
# G  The gate of the back office: its arguments whole and quoted, the client public with PKCE and one
#    exact redirect, an id of its own for each release, no other way to the back office or the config
#    service.
# N  Network rules: the fence, the callers of each service, the hosts
#    outside the cluster each service calls, the gateway for exactly the public services.
# J  Jobs: off by default; no overlap, no retry, no shell; the answer each accepts and refuses.
# P  The values the platform adds to those of an order: admitted, and OpenBao is asked at the
#    listener of its stage, by the pods as by the birth Job.
# L  What an order may name under settings and vendors: closed lists, the same in the card, in the
#    schema and in the helper. Every name that once slipped through is refused in each of the three.
#    The plain variables, the generated credentials and the names of the services are closed too, in
#    schema and helper.
# T  The text of an order is no template.
# S  The sign-in: a fixed code for the test phones alone, never outside production.
# E  The refusals. With real money, which one value says: each thing that has to be in place, taken away
#    alone, is refused live or not, bound or not, and the same values are taken on the test network.
# X  Payments for other products: off, nothing of it; on, an identity, a database login and network
#    rules of its own, the owner of the database only where the tables are made, and to the letter
#    what the program reads. Its test plays one shop, by the public name and with its token alone;
#    function-test-render.sh runs the script of it. The way between it and wallet: payments.sh.
# B  blueprint.yaml agrees with the chart.
#
# The tables (ports, callers, users of a credential) follow from the code of the Ping repository.
set -euo pipefail
CHART=$(cd "${1:-$(dirname "$0")/..}" && pwd)
CAPS=$CHART/../../../platform/_capabilities
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
FAIL=0
is() { if [ "$2" = "$3" ]; then echo "  PASS  $1"; else echo "  FAIL  $1"; echo "        got:  $2"; echo "        want: $3"; FAIL=1; fi; }
ok() { if "${@:2}"; then echo "  PASS  $1"; else echo "  FAIL  $1"; FAIL=1; fi; }

# The chart needs its library built; a lock this build wrote is removed again.
if ! ls "$CHART"/charts/*.tgz >/dev/null 2>&1; then
  had_lock=0; [ ! -e "$CHART/Chart.lock" ] || had_lock=1
  helm dependency build "$CHART" >/dev/null
  [ "$had_lock" = 1 ] || rm -f "$CHART/Chart.lock"
fi
CI=$CHART/ci/render-values.yaml
# render <name> [helm flags]: $TMP/<name>.yaml, and as one JSON list $TMP/<name>.json. The list holds
# the objects as an install stores them: it cuts the line break before each "---", so a text that ends
# its document loses its last one, and `helm template` prints it all the same. The names of the
# SecretProviderClasses stand there without the hash of their content; $TMP/<name>.raw.json has them whole.
render() {
  local n=$1; shift
  helm template ping "$CHART" "$@" >"$TMP/$n.yaml"
  rm -rf "$TMP/$n.d"; mkdir "$TMP/$n.d"
  awk -v at="$TMP/$n.d/" 'function put(f) { sub(/[ \t\n]+$/, "", doc); if (doc ~ /(^|\n)kind:/) { f = sprintf("%s%04d.yaml", at, ++i); printf "%s", doc >f; close(f) } doc = "" }
    /^---/ { put(); next } { doc = doc $0 "\n" } END { put() }' "$TMP/$n.yaml"
  yq ea -o=json -I=0 '[.]' "$TMP/$n.d"/*.yaml >"$TMP/$n.raw.json"
  jq -c 'def bare: sub("-[0-9a-f]{8}$"; ""); map(if .kind == "SecretProviderClass" then .metadata.name |= bare else . end)
    | walk(if type == "object" and has("secretProviderClass") then .secretProviderClass |= bare else . end)' "$TMP/$n.raw.json" >"$TMP/$n.json"
}
# classes <render>: the names of its SecretProviderClasses, whole
classes() { jq -r '.[] | select(.kind == "SecretProviderClass") | .metadata.name' "$TMP/$1.raw.json" | LC_ALL=C sort; }
# renamed <render> <render>: the classes that have another name in the second one, without the hash
renamed() { comm -13 <(classes "$1") <(classes "$2") | sed 's/-[0-9a-f]\{8\}$//' | tr '\n' ' '; }
# restarted <render> <render>: the Deployments whose pods the step from the first to the second replaces
restarted() { jq -rn --slurpfile a "$TMP/$1.raw.json" --slurpfile b "$TMP/$2.raw.json" '
  ($a[0] | map(select(.kind == "Deployment") | {(.metadata.name): .spec.template}) | add) as $old
  | [$b[0][] | select(.kind == "Deployment" and .spec.template != $old[.metadata.name]) | .metadata.name] | sort | join(" ")'; }
# strangers <render>: what a volume names and no class of the same render is, but for those of the cache
# instances (section V)
strangers() { jq -r '[.[] | select(.kind == "SecretProviderClass") | .metadata.name] as $there
  | [.. | .secretProviderClass? | strings | select(endswith("-valkey-password") | not) | select(IN($there[]) | not)] | unique | join(" ")' "$TMP/$1.raw.json"; }
# j <name> [jq options] <jq program>: over the list of objects, in the words below
j() { jq -r "${@:2:$#-2}" "$WORDS ${!#}" "$TMP/$1.json"; }
WORDS='
def of($k): .[] | select(.kind == $k);
def one($k; $n): [of($k) | select(.metadata.name == $n)][0];
def comp: .metadata.labels["app.kubernetes.io/component"];
def pod: .spec.jobTemplate.spec.template // .spec.template // .;
def ours: select(comp != null);
def pods: .[] | select(.kind | IN("Deployment", "CronJob", "Pod", "Job")) | ours;  # the birth Job names no component
def all_containers: (.spec.initContainers // []) + .spec.containers;
def names: sort | join(" ");
def images: [.. | objects | .image? | strings] | unique | .[];
def files: (.spec.parameters.objects | [scan("objectName: \"([^\"]+)\"\\s+secretPath: \"([^\"]+)\"\\s+secretKey: \"([^\"]+)\"")]);
'
# the values that bind the four databases and publish the images (with the invented tag and digest of
# the ci values), and nothing else; and what a real order adds to them
yq -o=json '.' "$CI" | jq '{services: (.services | map_values({image}))}' >"$TMP/images.json"
BOUND=(-f "$TMP/images.json")
ORDER=(--set global.imageRegistry=registry.example.com,cache.instance=ping-data-rtz-a,cache.authInstance=ping-auth-rtz-a,secretsBirth.enabled=true)
for a in ledger offramp transfer usersvc; do
  BOUND+=(--set "bindings.$a.capability=postgres,bindings.$a.contract=v1,bindings.$a.mountPath=/bindings/$a,bindings.$a.path=mounted/data/default/shared/binding-$a/e1")
done

echo "U  nothing bound"
render off
is "U1 the three ServiceAccounts and the fence, nothing else" \
  "$(j off '[.[].kind] | unique | join(" ")') $(j off '[of("ServiceAccount") | .metadata.name] | names')" "CiliumNetworkPolicy NetworkPolicy ServiceAccount ping ping-auth ping-gate"
is "U2 no account mounts a token of the Kubernetes API" "$(j off '[of("ServiceAccount") | .automountServiceAccountToken] | unique | tostring')" "[false]"

echo "D  the defaults"
yq -o=json '.' "$CHART/values.yaml" >"$TMP/values.json"
# value <jq program>: over values.yaml
value() { jq -r "$1" "$TMP/values.json"; }
is "D1 whatever runs an image that is not ours is off" "$(value '[.secretsBirth.enabled, .functionTest.enabled, .services["back-office"].enabled, .jobs.items[].enabled] | unique | tostring')" "[false]"
is "D5 no address of ours that collects money, no group and no network but the test network" "$(value '[.settings.OFFRAMP_TREASURY_USDC_ADDRESS, .gate.allowedGroups, .settings.SOLANA_CLUSTER, .settings.VENDORS_LIVE] | tostring')" '["",[],"devnet","false"]'
is "D2 the registry is empty and no provider or host is named" "$(value '[.global.imageRegistry, .vendors, .networkPolicy.stores] | tostring')" '["",{},[]]'
is "D3 every image of Ping is one the platform builds" "$(value '[.services | to_entries[] | (.key | if IN("web", "web-claim", "back-office") then . else . + "-service" end) as $n | select(.value.image.repository != "ghcr.io/openova-io/openova/ping-" + $n) | .key] | join(" ")')" ""
UNBUILT=$(value '[.services | to_entries | sort_by(.key)[] | select(.value.enabled != false) | select(.value.image | .tag == "" or .digest == "") | .key][0] // "none"')
is "D4 a bound release names the first image that is not published" "$(helm template ping "$CHART" "${BOUND[@]:2}" "${ORDER[@]}" 2>&1 >/dev/null | grep -o 'services\.[a-z-]*\.image has no tag or no digest' | sort -u || true)" "$([ "$UNBUILT" = none ] || echo "services.$UNBUILT.image has no tag or no digest")"

echo "M  bound, everything else left out"
render min "${BOUND[@]}" "${ORDER[@]}"
BACKEND="auth claim compliance config earn-vault fx gamification ledger notify offramp token transfer user wallet"
is "M1 15 services, no server of a cache and no payout service" "$(j min '[of("Deployment") | comp] | names')" "$(echo "${BACKEND/ offramp/} web web-claim" | tr ' ' '\n' | sort | tr '\n' ' ' | sed 's/ $//')"
is "M2 one pod each" "$(j min '[of("Deployment") | .spec.replicas] | unique | tostring')" "[1]"
is "M3 no route, job, gate or budget" "$(j min '[.[] | select(.kind == "HTTPRoute" or .kind == "CronJob" or .kind == "PodDisruptionBudget" or (.metadata.name | test("sso-registration|gate-cookie")))] | length')" 0
is "M4 the test network, no broker, nothing live" "$(j min 'one("ConfigMap"; "ping-settings").data | [.SOLANA_CLUSTER, .SOLANA_RPC_URL, .KAFKA_BROKERS, .VENDORS_LIVE] | join("|")')" "devnet|https://api.devnet.solana.com||false"
is "M5 no fixed sign-in code" "$(grep -c TEST_PHONES "$TMP/min.yaml" || true)" 0
is "M6 a claim link leads to no other installation" "$(j min 'one("ConfigMap"; "ping-settings").data.CLAIM_URL_BASE')" "https://ping-web-claim/c"
# origins <render>: where the site sends a browser, and the claim pages
origins() { j "$1" '[of("Deployment") | .spec.template.spec.containers[0].env[]? | select(.name | IN("APP_ORIGIN", "PUBLIC_ORIGIN", "SITE_ORIGIN")) | .name + "=" + .value] | names'; }
is "M6 nor does the site or a claim page, which take https alone; no site, no address of one" "$(origins min)" "APP_ORIGIN=https://ping-web-claim PUBLIC_ORIGIN=https://ping-web-claim"
settings() { j "$1" 'one("ConfigMap"; "ping-settings").data | to_entries | map(.key + "=" + .value) | sort | .[]'; }
ALWAYS="CORS_ALLOWED_ORIGINS= DEVNET_PING_MINT=$(value .solana.always.DEVNET_PING_MINT) DEVNET_SOLANA_RPC_URL=https://api.devnet.solana.com DEVNET_USDC_MINT=$(value .solana.always.DEVNET_USDC_MINT) KAFKA_BROKERS= LOG_LEVEL=info MAINNET_SOLANA_RPC_URL=https://api.mainnet-beta.solana.com MAINNET_USDC_MINT=$(value .solana.always.MAINNET_USDC_MINT) NODE_ENV=production TRUSTED_PROXY_HOPS=0 CLAIM_URL=https://ping-web-claim/c CLAIM_URL_BASE=https://ping-web-claim/c"
lines() { echo "$*" | tr ' ' '\n' | grep -v '^CORS_ALLOWED_ORIGINS=$' | LC_ALL=C sort; }
is "M10 the settings of an order that names none, whole: the test network, and no money leaves a treasury" "$(settings min | LC_ALL=C sort)" \
  "$(lines "$ALWAYS" VENDORS_LIVE=false SOLANA_CLUSTER=devnet SOLANA_RPC_URL=https://api.devnet.solana.com "$(value '.solana.networks.devnet | to_entries | map(.key + "=" + .value) | join(" ")')")"
# No order is live without the list of sanctions: see E.
LIST=(--set-json 'vendors.acme-list={"enabled":true,"services":["compliance"],"hosts":["list.example.com"]}')
render live "${BOUND[@]}" "${ORDER[@]}" "${LIST[@]}" --set-string settings.VENDORS_LIVE=true,settings.SOLANA_CLUSTER=mainnet-beta,settings.MIN_APP_BUILD_IOS=364,settings.MIN_APP_BUILD_ANDROID=25
is "M10 of a live order on the main network, whole: nothing of the test network but under its own name" "$(settings live | LC_ALL=C sort)" \
  "$(lines "$ALWAYS" VENDORS_LIVE=true SOLANA_CLUSTER=mainnet-beta SOLANA_RPC_URL=https://api.mainnet-beta.solana.com SOLANA_USDC_MINT=EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v MIN_APP_BUILD_IOS=364 MIN_APP_BUILD_ANDROID=25)"
render node "${BOUND[@]}" "${ORDER[@]}" "${LIST[@]}" --set-string settings.SOLANA_CLUSTER=mainnet-beta,settings.MAINNET_SOLANA_RPC_URL=https://node.example.com,settings.MIN_APP_BUILD_IOS=364,settings.MIN_APP_BUILD_ANDROID=25
is "M10 a node of the order's own is that of the server's work too" "$(settings node | grep SOLANA_RPC_URL= | LC_ALL=C sort | tr '\n' ' ')" "DEVNET_SOLANA_RPC_URL=https://api.devnet.solana.com MAINNET_SOLANA_RPC_URL=https://node.example.com SOLANA_RPC_URL=https://node.example.com "
is "M8 nothing has the address of the payout service" "$(grep -c -E 'OFFRAMP_SERVICE_URL|ping-offramp' "$TMP/min.yaml" || true)" 0
is "M7 the birth Job writes the three values something reads" "$(grep -o 'default/sa/[^ ]* [0-9]* 0 - self' "$TMP/min.yaml" | tr '\n' '|')" "default/sa/ping/ping-internal/e1 48 0 - self|default/sa/ping-auth/ping-sign-seed-a/e1 64 0 - self|default/sa/ping-auth/ping-sign-seed-b/e1 64 0 - self|"
render bare "${BOUND[@]}" --set cache.instance=ping-data-rtz-a,cache.authInstance=ping-auth-rtz-a --api-versions cilium.io/v2
is "M9 with no switch on: only images of Ping, from where they are published" "$(j bare '[images | sub("ping-[a-z-]+:0[.]0[.]0-test@sha256:0{64}$"; "ping-<name>")] | unique | join(" ")')" "ghcr.io/openova-io/openova/ping-<name>"
is "M9 and no Job, no test, no volume" "$(j bare '[.[] | select(.kind == "Job" or .kind == "Pod" or .kind == "CronJob" or .kind == "PersistentVolumeClaim") | .kind + "/" + .metadata.name] | names')" ""
# ways_out <render>: the policies with an egress rule that is not for pods of the cluster alone: an address, a
# name, an entity, a Service, or no target at all, which means anywhere
ways_out() { j "$1" '[.[] | select(.kind == "NetworkPolicy" or .kind == "CiliumNetworkPolicy" or .kind == "CiliumClusterwideNetworkPolicy") | . as $p | (.spec, .specs[]?) | .egress[]?
  | select(if $p.kind == "NetworkPolicy" then (.to // []) | length == 0 or any(.[]; has("ipBlock")) else ((.toEndpoints // []) | length == 0) or (keys - ["toEndpoints", "toPorts"] != []) end)
  | $p.kind + "/" + $p.metadata.name] | unique | join(" ")'; }
is "M9 no way out of the cluster: the one rule that names no pods leads to its API, for those that check a token" "$(ways_out bare) $(j bare 'one("CiliumNetworkPolicy"; "ping-cluster-keys").spec | [.egress[] | keys[] | select(IN("toEndpoints", "toPorts") | not)], [.egress[].toEntities[]?], [.endpointSelector.matchExpressions[].values[]] | names' | xargs)" "CiliumNetworkPolicy/ping-cluster-keys toEntities kube-apiserver user wallet"

echo "W  every pod, everything on"
render on -f "$CI" --api-versions cilium.io/v2
# each line of a finding names the object; none is the pass
none() { is "$1" "$(j "$2" "[pods | . as \$o | pod | $3 | \$o.kind + \"/\" + \$o.metadata.name] | unique | join(\" \")")" ""; }
# safe <render>: what holds for every pod
safe() {
  none "W1 every pod runs as a numbered user that is not root, seccomp RuntimeDefault" "$1" 'select((.spec.securityContext | (.runAsNonRoot == true and .runAsUser > 0 and .runAsGroup > 0 and .seccompProfile.type == "RuntimeDefault")) | not)'
  none "W1 no pod mounts a token of the Kubernetes API or a folder of the machine, or shares its network" "$1" 'select(.spec.automountServiceAccountToken != false or .spec.hostNetwork or .spec.hostPID or .spec.hostIPC or any(.spec.volumes[]?; has("hostPath")))'
  none "W1 every pod is under Cilium's rules, without the variables of every Service" "$1" 'select(.metadata.labels["policy.cilium.io/enforced"] != "true" or .spec.enableServiceLinks != false)'
  none "W2 every container: read-only root, no privilege, no capability" "$1" 'select(any(all_containers[]; .securityContext | (.readOnlyRootFilesystem == true and .allowPrivilegeEscalation == false and .capabilities.drop == ["ALL"] and (.privileged // false) == false and (.capabilities.add == null)) | not))'
  none "W2 every container has requests and limits" "$1" 'select(any(all_containers[]; .resources | (.requests.cpu and .requests.memory and .limits.cpu and .limits.memory) | not))'
  none "W2 every image has a tag and a digest and comes through the registry of the installation" "$1" 'select(any(all_containers[]; .image | test("^registry\\.example\\.com/(openova-io/openova/ping-[a-z-]+|proxy-(dockerhub|quay)/[a-z0-9/-]+):[0-9v][A-Za-z0-9._-]*@sha256:[0-9a-f]{64}$") | not))'
  none "W2 every pod names the pull secret the platform gives each namespace" "$1" 'select(.spec.imagePullSecrets != [{"name": "ghcr-pull"}])'
}
safe on
# A copy of a public image under a host of its own needs no registry of the installation.
render mirror "${BOUND[@]}" --set cache.instance=ping-data-rtz-a,cache.authInstance=ping-auth-rtz-a,secretsBirth.enabled=true,functionTest.enabled=true --set jobs.image.repository=ghcr.io/acme/mirror/curl
is "W2 an image of others that names its host keeps its address: the birth Job and the function test" "$(j mirror '[(of("Job") | .spec.template.spec), (of("Pod") | .spec) | .containers[].image | split("@")[0]] | unique | names')" "ghcr.io/acme/mirror/curl:8.10.1"
is "W2 with that one alone, the gate still asks for the registry" "$(helm template ping "$CHART" "${BOUND[@]}" --set cache.instance=ping-data-rtz-a,cache.authInstance=ping-auth-rtz-a,secretsBirth.enabled=true,services.back-office.enabled=true,jobs.image.repository=ghcr.io/acme/mirror/curl 2>&1 >/dev/null | grep -c -F 'global.imageRegistry is empty, but needed for services.back-office.enabled:')" 1
is "W2 the name of every object begins with that of the release" "$(j on '[.[].metadata.name | select(. != "ping" and (startswith("ping-") | not))] | names')" ""
# job <render>: the name of the birth Job, and of the ConfigMap it mounts
job() { j "$1" '(of("Job") | select(comp == null) | .metadata.name) + " " + ([of("Job") | .spec.template.spec.volumes[] | select(.name == "plan") | .configMap.name] | names) + " " + ([of("ConfigMap") | select(.data.plan) | .metadata.name] | names)'; }
is "W2 the birth Job and its ConfigMap have one name" "$(job on | sed -E 's/[0-9a-f]{8}( |$)/<hash>\1/g')" "ping-secrets-birth-<hash> ping-secrets-birth-<hash> ping-secrets-birth-<hash>"
# The pod of a Job cannot be changed, and a finished Job stays: another pod needs another name.
for set in "imagePullSecrets[0].name=acme-pull" "global.openbaoListenerStage=both-clients-plain" "jobs.image.tag=8.10.2"; do
  render again -f "$CI" --set openova.secrets.openbaoAddress=http://bao.example.com:8200 --set "$set"; one=$(job again)
  render again -f "$CI" --set openova.secrets.openbaoAddress=http://bao.example.com:8200
  ok "W2 the birth Job has another name with $set" test "$one" != "$(job again)"
done
# The texts the chart puts its own into are those of a library: a change there must stop the render.
moved() {  # moved <sed program>: the chart with its library changed, rendered at the plain stage
  rm -rf "$TMP/moved"; cp -r "$CHART" "$TMP/moved"; tar xzf "$CHART"/charts/secrets-lib-*.tgz -C "$TMP/moved/charts"; rm "$TMP"/moved/charts/*.tgz
  sed -i "$1" "$TMP/moved/charts/secrets-lib/templates/_generated-secrets.tpl"
  helm template ping "$TMP/moved" -f "$CI" --set global.openbaoListenerStage=both-clients-plain 2>&1 >/dev/null | grep -c 'the birth Job of secrets-lib no longer holds' || true
}
is "W2 the unchanged library renders" "$(moved 's/^$//')" 0
is "W2 a library that names the Job otherwise stops the render" "$(moved 's/"prefix" "secrets-birth"/"prefix" "birth"/')" 1
is "W2 so does one with another line before the pull secrets" "$(moved 's/restartPolicy: Never/restartPolicy: "Never"/')" 1
is "W2 and one with another volume of the CA" "$(moved 's/items: \[{key: ca.crt, path: ca.crt}\]/items: [{path: ca.crt, key: ca.crt}]/')" 1
# The longest release name the chart takes gives no Job, ConfigMap or Service a name over 63 characters.
LONGEST=$(printf 'n%.0s' {1..35})
helm template "$LONGEST" "$CHART" "${BOUND[@]}" "${ORDER[@]}" --set hosts.app[0]=pay.example.org --set gateway.parentRefs[0].name=edge,gateway.parentRefs[0].sectionName=edge-tls >"$TMP/long.yaml"
is "W2 a release name of 35 characters still fits" "$(yq ea -o=json -I=0 '[select(. != null)]' "$TMP/long.yaml" | jq '[.[] | select(.kind == "Job" or .kind == "Service" or .kind == "Deployment" or .kind == "SecretProviderClass") | .metadata.name | length] | (length > 15) and (max <= 63)')" true
is "W2 and one of 36 is refused" "$(helm template "${LONGEST}n" "$CHART" "${BOUND[@]}" "${ORDER[@]}" 2>&1 >/dev/null | grep -c 'is longer than 52 characters; choose a shorter release name')" 1
is "W2 no object is cluster-wide or in another namespace" "$(j on '[.[] | select(.metadata.namespace != "default") | .kind + "/" + .metadata.name] | names')" ""
render elsewhere -f "$CI" --set services.auth.image.repository=registry.example.org/acme/auth,services.user.image.repository=ghcr.io/acme/user,services.ledger.image.repository=ghcr.io/openova-iox/ledger,services.claim.image.repository=ghcr.io/openova-io-acme/claim --set "imagePullSecrets[0].name=ghcr-pull,imagePullSecrets[1].name=acme-pull"
is "W2 an image the platform does not publish keeps its address, also under a name that begins like the platform's; the others stay behind the registry" "$(j elsewhere '[of("Deployment") | select(comp | IN("auth", "user", "fx", "ledger", "claim")) | .spec.template.spec.containers[0].image | split(":")[0]] | names')" \
  "ghcr.io/acme/user ghcr.io/openova-io-acme/claim ghcr.io/openova-iox/ledger registry.example.com/openova-io/openova/ping-fx-service registry.example.org/acme/auth"
is "W2 and every pod can name a pull secret of its own beside that of the platform, the birth Job too" "$(j elsewhere '[(pods, of("Job")) | pod | .spec.imagePullSecrets | map(.name) | join(",")] | unique | names')" "ghcr-pull,acme-pull"
is "W3 every server container has a liveness and a readiness probe" "$(j on '[of("Deployment") | select(any(.spec.template.spec.containers[]; (.livenessProbe and .readinessProbe) | not)) | .metadata.name] | names')" ""
PROXIED=$(value '[.gate.image, .jobs.image][] | .repository + ":" + .tag + "@" + .digest' | LC_ALL=C sort)
is "W4 the images that are not ours are the two of values.yaml, the birth Job's too" "$(j on '[images | select(contains("/proxy-")) | ltrimstr("registry.example.com/")] | unique | .[]' | LC_ALL=C sort)" "$PROXIED"
is "W4 Chart.yaml lists their public names, and an image of Ping exactly when it is published" "$(yq '.annotations["artifacthub.io/images"]' "$CHART/Chart.yaml" | yq -r '.[].image' | LC_ALL=C sort)" \
  "$({ echo "$PROXIED" | sed 's|^proxy-dockerhub/|docker.io/|; s|^proxy-quay/|quay.io/|'; value '.services[].image | select(.tag != "" and .digest != "") | .repository + ":" + .tag + "@" + .digest'; } | LC_ALL=C sort)"
PORTS="auth=3001 back-office=8080 claim=3006 compliance=3011 config=3010 earn-vault=3015 fx=3004 gamification=3009 gate=4180 ledger=3005 notify=3008 offramp=3007 token=3010 transfer=3000 user=3002 wallet=3003 web-claim=3100 web=8080"
is "W5 the port of each Deployment" "$(j on '[of("Deployment") | comp + "=" + (.spec.template.spec.containers[0].ports[0].containerPort | tostring)] | names')" "$(echo "$PORTS" | tr ' ' '\n' | LC_ALL=C sort | tr '\n' ' ' | sed 's/ $//')"
is "W5 each back-end service is told that port" "$(j on '[of("Deployment") | .spec.template.spec.containers[0] | select(.envFrom) | select(.ports[0].containerPort != ((.env[] | select(.name == "API_PORT").value) | tonumber)) | .name] | names')" ""
is "W5 the 14 back-end services read the settings" "$(j on '[of("Deployment") | select(.spec.template.spec.containers[0].envFrom) | comp] | names')" "$BACKEND"
UPDATE='[of("Deployment") | comp + "=" + (.spec.strategy | if .type == "RollingUpdate" then .rollingUpdate | "\(.maxSurge)/\(.maxUnavailable)" else .type end)]'
is "W6 on an update the new pod of compliance is ready before the old one goes" "$(j on "$UPDATE"' | map(select(startswith("compliance="))) | names')" "compliance=1/0"
is "W6 so it is with every service; only the gate stops first" "$(j on "$UPDATE"' | map(select(endswith("=1/0") | not)) | names')" "gate=0/1"
render first -f "$CI" --set services.fx.rollingUpdate.maxSurge=0,services.fx.rollingUpdate.maxUnavailable=1,services.token.strategy=Recreate
is "W6 one service can be told to stop first" "$(j first "$UPDATE"' | map(select(test("^(fx|token|user)="))) | names')" "fx=0/1 token=Recreate user=1/0"
is "W6 the memory of compliance: 116 MiB while it loads the list" "$(j on 'one("Deployment"; "ping-compliance").spec.template.spec.containers[0].resources | .requests.memory + " " + .limits.memory')" "128Mi 256Mi"
is "W7 a budget and a spread for the one service with two pods" "$(j on '([of("PodDisruptionBudget") | comp + ":" + (.spec.maxUnavailable | tostring)] | names) + " " + ([of("Deployment") | select(.spec.template.spec.topologySpreadConstraints) | comp] | names)')" "auth:1 auth"
is "W8 the four services with a database have 300 seconds for their migrations" "$(j on '[of("Deployment") | .spec.template.spec.containers[0] | select(.startupProbe) | .name + "=" + (.startupProbe.periodSeconds * .startupProbe.failureThreshold | tostring)] | names')" "ledger=300 offramp=300 transfer=300 user=300"
is "W8 and a home they can write to" "$(j on '[of("Deployment") | .spec.template.spec.containers[0] | .name as $n | .env[]? | select(.name == "HOME") | $n + "=" + .value] | names')" "ledger=/tmp offramp=/tmp transfer=/tmp user=/tmp"
is "W9 the health paths are those each program answers" "$(j on '[of("Deployment") | .spec.template.spec.containers[0] | {name, at: (.livenessProbe.httpGet.path + " " + .readinessProbe.httpGet.path)}] | group_by(.at)[] | .[0].at + ": " + ([.[].name] | names)')" "/ /: back-office web web-claim
/health/live /health/ready: transfer
/healthz /readyz: ${BACKEND/transfer /}
/ping /ready: oauth2-proxy"
is "W10 every folder a program writes to is a volume" "$(j on '[of("Deployment") | {name: comp, at: ([.spec.template.spec.containers[0].volumeMounts[]? | select(.readOnly != true) | .mountPath] | names)}] | group_by(.at)[] | .[0].at + ": " + ([.[].name] | names)')" ": gate
/app/apps/web-claim/.next/cache /tmp: web-claim
/run /tmp /var/cache/nginx: back-office web
/tmp: $BACKEND"

echo "S  Services"
is "S1 ClusterIP only" "$(j on '[of("Service") | .spec.type] | unique | join(" ")')" ClusterIP
is "S1 the guard of the repository renders the same values" "$(yq -o=json '.' "$CHART/ci/nodeport-render-values.yaml" | jq -S -c .)" "$(yq -o=json '.' "$CI" | jq -S -c .)"
is "S1 no NodePort, LoadBalancer, Ingress or Istio object" "$(grep -c -E 'nodePort|NodePort|LoadBalancer|^kind: Ingress$|istio\.io' "$TMP/on.yaml" || true)" 0
is "S2 one Service per server, which selects its own pods" "$(j on '[of("Service") | {name: .metadata.name, sel: .spec.selector}] | sort_by(.name) | tostring')" "$(j on '[of("Deployment") | {name: .metadata.name, sel: .spec.selector.matchLabels}] | sort_by(.name) | tostring')"

echo "C  credentials"
is "C1 no Secret, ExternalSecret, PushSecret or RBAC object" "$(j on '[.[].kind | select(test("Secret$|Role|SecretStore"))] | unique | join(" ")')" ""
is "C1 no reference to a Secret and no synced copy" "$(grep -c -E 'secretKeyRef|secretRef|secretObjects|secretName:' "$TMP/on.yaml" || true)" 0
is "C1 no address with a password in it" "$(grep -c -E '://[^/ "]*:[^/ "]+@' "$TMP/on.yaml" || true)" 0
SECRETISH='(SECRET|SECRET_KEY|PASSWORD|TOKEN|API_KEY|PRIVATE_KEY|PRIVATE_KEY_BASE64|_SID|_NUMBER)$|^(POSTGRES|SOLANA_RPC)_URL$'
is "C2 no variable holds a credential" "$(j on "[pods | . as \$o | pod | all_containers[] | .env[]? | select(.name | test(\"$SECRETISH\")) | \$o.metadata.name + \":\" + .name] | names")" ""
is "C2 no setting is a credential" "$(j on "[one(\"ConfigMap\"; \"ping-settings\").data | keys[] | select(test(\"$SECRETISH\"))] | names")" ""
is "C2 every *_FILE variable is a path of a mounted folder, the seeds of the sign-in two" "$(j on '[of("Deployment") | .spec.template.spec.containers[0].env[]? | select(.name | endswith("_FILE")) | select(.value | test("^/run/secrets/(ping/[a-z][a-z0-9-]*|cache/password|vendors/[a-z-]+/[A-Z][A-Z0-9_]*|ping/sign-seed-a,/run/secrets/ping/sign-seed-b)$") | not) | .name] | names')" ""
is "C3 the class of each service lists exactly the generated values its variables name" \
  "$(j on '[of("SecretProviderClass") | select(comp | test("^(binding-|vendors-|jobs$|gate$)") | not) | comp + ":" + ([files[][0]] | sort | join(","))] | sort | .[]')" \
  "$(j on '[of("Deployment") | [.spec.template.spec.containers[0].env[]? | select(.name | endswith("_FILE")) | .value | split(",")[] | select(startswith("/run/secrets/ping/")) | sub("^.*/"; "")] as $f | select($f | length > 0) | comp + ":" + ($f | unique | join(","))] | sort | .[]')"
is "C3 the class of each entry of vendors that is on lists exactly its credentials, and one that is off has none" \
  "$(j on '[of("SecretProviderClass") | select(comp | startswith("vendors-")) | (comp | ltrimstr("vendors-")) + ":" + ([files[] | .[0] + "=" + .[1] + "#" + .[2]] | join(","))] | sort | .[]')" \
  "$(yq -o=json '.vendors' "$CI" | jq -r '[to_entries[] | select(.value.enabled and .value.credentials) | .key + ":" + ([.value.credentials | to_entries | sort_by(.key)[] | .key + "=mounted/data/default/shared/user-" + .value + "/e1#value"] | join(","))] | sort | .[]')"
is "C3 each pod mounts the classes its variables lead to, its database and nothing else, each at its folder" \
  "$(j on '[of("Deployment") | . as $o | .spec.template.spec | . as $s | .volumes[]? | select(.csi) | . as $v | if .csi.driver != "secrets-store.csi.k8s.io" or .csi.readOnly != true then "?" else $o.metadata.name + " " + .csi.volumeAttributes.secretProviderClass + " " + ([$s.containers[0].volumeMounts[] | select(.name == $v.name and .readOnly) | .mountPath] | join(",")) end] | sort | .[]')" \
  "$(j on '[of("Deployment") | . as $o | ([.spec.template.spec.containers[0].env[]? | if .name == "POSTGRES_BINDING_DIR" then "ping-binding-" + (.value | ltrimstr("/bindings/")) + " " + .value elif .name == "REDIS_PASSWORD_FILE" then (if ($o | comp) == "auth" then "ping-auth" else "ping-data" end) + "-rtz-a-valkey-password /run/secrets/cache" elif (.name | endswith("_FILE")) then (.value | split(",")[] | capture("^/run/secrets/(?<d>.*)/[^/]+$").d) as $d | (if $d == "ping" then $o.metadata.name else "ping-" + ($d | gsub("/"; "-")) end) + " /run/secrets/" + $d else empty end] | unique | .[]), (select(comp == "gate") | $o.metadata.name + " /run/secrets/ping") | $o.metadata.name + " " + .] | sort | .[]')"
render vendoroff -f "$CI" --set vendors.acme-payout.enabled=false
is "C3 an entry turned off takes its volume, its class, its variable and its host along" "$(grep -c -E 'acme-payout|ACMEPAY_API_KEY|matchName: "payout\.example\.com"' "$TMP/vendoroff.yaml" || true)" 0
users() { j on "[of(\"Deployment\") | select(any(.spec.template.spec.containers[0].env[]?; .name == \"$1\")) | comp] | names"; }
CACHED="auth claim compliance config gamification notify offramp transfer wallet"
is "C4 the seeds of the sign-in reach auth alone, and nobody has the old secret" "$(users JWT_KEY_SEEDS_FILE), $(users JWT_SECRET_FILE)" "auth, "
INTERNAL="claim config gamification ledger notify offramp transfer user wallet"
is "C4 the internal secret, which auth does not have" "$(users INTERNAL_SERVICE_SECRET_FILE)" "$INTERNAL"
is "C4 the same value for compliance and its callers" "$(users COMPLIANCE_SERVICE_TOKEN_FILE)" "claim compliance offramp wallet"
is "C4 the address of a cache and its password go to the same nine" "$(users REDIS_URL)|$(users REDIS_PASSWORD_FILE)" "$CACHED|$CACHED"
is "C4 a provider's credential reaches exactly the services its entry of vendors names, one that is off nobody" \
  "$(j on '[of("Deployment") | [.spec.template.spec.containers[0].env[]? | select(.value | startswith("/run/secrets/vendors/")) | if .name == (.value | sub("^.*/"; "")) + "_FILE" then .name else .name + "?" end] as $v | select($v | length > 0) | comp + ": " + ($v | names)] | sort | .[]')" "auth: ACMESMS_ACCOUNT_SID_FILE ACMESMS_AUTH_TOKEN_FILE
claim: ACMESMS_ACCOUNT_SID_FILE ACMESMS_AUTH_TOKEN_FILE SOLANA_RPC_URL_FILE
config: BACK_OFFICE_ADMIN_TOKEN_FILE
gamification: SOLANA_RPC_URL_FILE
notify: ACMEPAY_WEBHOOK_SECRET_FILE ACMESMS_ACCOUNT_SID_FILE ACMESMS_AUTH_TOKEN_FILE ACMESMS_FROM_NUMBER_FILE
offramp: ACMEPAY_API_KEY_FILE SOLANA_RPC_URL_FILE
wallet: ACMEPAY_WEBHOOK_SECRET_FILE SOLANA_RPC_URL_FILE
web-claim: GITHUB_RELEASE_TOKEN_FILE"
is "C5 the databases" "$(j on '[of("Deployment") | .spec.template.spec | . as $s | .containers[0] | (.env[]? | select(.name == "POSTGRES_BINDING_DIR").value) as $d | .name + " " + $d + " " + (.volumeMounts[] | select(.name == "database").mountPath) + " " + ($s.volumes[] | select(.name == "database").csi.volumeAttributes.secretProviderClass)] | join("|")')" \
  "ledger /bindings/ledger /bindings/ledger ping-binding-ledger|offramp /bindings/offramp /bindings/offramp ping-binding-offramp|transfer /bindings/transfer /bindings/transfer ping-binding-transfer|user /bindings/usersvc /bindings/usersvc ping-binding-usersvc"
want=$(yq '.spec.contracts[] | select(.version == "v1") | .keys[].name' "$CAPS/postgres.yaml" | tr '\n' ' ')
for a in ledger offramp transfer usersvc; do
  is "C5 $a: the files are the keys of postgres v1 in the contract's order" "$(j on "one(\"SecretProviderClass\"; \"ping-binding-$a\") | files | map(select(.[1] == \"mounted/data/default/shared/binding-$a/e1\" and .[0] == .[2]) | .[0]) | join(\" \")") " "$want"
done
render far -f "$CI" --set bindings.ledger.path=mounted/data/default/shared/binding-ledger/e4 --set bindings.offramp.path=mounted/data/default/shared/binding-offramp/e7 --set bindings.transfer.path=mounted/data/default/shared/binding-transfer/e12 --set bindings.usersvc.path=mounted/data/default/shared/binding-usersvc/e5
is "C5 each database is read at the place the platform names, one server or four" "$(j far '[of("SecretProviderClass") | select(.metadata.name | startswith("ping-binding-")) | [files[] | .[1]] | unique | .[]] | names')" "mounted/data/default/shared/binding-ledger/e4 mounted/data/default/shared/binding-offramp/e7 mounted/data/default/shared/binding-transfer/e12 mounted/data/default/shared/binding-usersvc/e5"
is "C5 no object names a database server" "$(grep -c -i -E 'postgresql?://|:5432|-rw\.' "$TMP/far.yaml" || true)" 0
is "C6 OpenBao is asked as the role workload with a token of audience openbao" "$(j on '[of("SecretProviderClass") | .spec | [.provider, .parameters.openbaoAddress, .parameters.roleName, .parameters.audience] | join(" ")] | unique | join("|")')" "openbao https://openbao.openbao.svc.cluster.local:8202 workload openbao"
BORN=$(grep -o 'default/sa/[^ ]*' "$TMP/on.yaml" | grep -v '"' | sort -u | tr '\n' ' ')
is "C7 the birth Job writes five values" "$BORN" "default/sa/ping-auth/ping-sign-seed-a/e1 default/sa/ping-auth/ping-sign-seed-b/e1 default/sa/ping-gate/ping-gate-client/e1 default/sa/ping-gate/ping-gate-cookie/e1 default/sa/ping/ping-internal/e1 "
is "C7 the pods read them there, under the key password" "$(j on '[of("SecretProviderClass") | files[] | select(.[1] | contains("/sa/")) | (.[1] | ltrimstr("mounted/data/")) + "=" + .[2]] | unique | join(" ")')" "$(echo "$BORN" | sed 's/ $//; s/ /=password /g')=password"
is "C7 only the gate runs as the gate's account" "$(j on '[pods | . as $o | pod | select(.spec.serviceAccountName == "ping-gate") | $o.metadata.name] | names') $(j on '[pods | pod | .spec.serviceAccountName] | unique | join(" ")')" "ping-gate ping ping-auth ping-gate"
is "C7 and only auth as that of auth" "$(j on '[pods | . as $o | pod | select(.spec.serviceAccountName == "ping-auth") | $o.metadata.name] | names')" "ping-auth"
is "C9 no service gets a setting both as a value and as a file" "$(j on '(one("ConfigMap"; "ping-settings").data | keys) as $s | [of("Deployment") | .spec.template.spec.containers[0] | . as $c | ((if .envFrom then $s else [] end) + [.env[]?.name]) as $plain | $plain[] | select(endswith("_FILE")) | rtrimstr("_FILE") | select(IN($plain[])) | $c.name + ":" + .] | names')" ""
is "C9 an address with an access key stands in no ConfigMap, and no public one takes its place" "$(settings on | grep SOLANA_RPC_URL= | tr '\n' ' ')" "DEVNET_SOLANA_RPC_URL=https://api.devnet.solana.com MAINNET_SOLANA_RPC_URL=https://api.mainnet-beta.solana.com "
render epoch -f "$CI" --set generatedSecrets.internal.epoch=2 --set bindings.usersvc.path=mounted/data/default/shared/binding-usersvc/e2
sums() { j "$1" '[of("Deployment") | comp + "=" + .spec.template.metadata.annotations["checksum/credentials"]] | sort | .[]'; }
is "C10 a raised epoch starts new pods of the services that read the value" "$(comm -13 <(sums on | LC_ALL=C sort) <(sums epoch | LC_ALL=C sort) | sed 's/=.*//' | tr '\n' ' ')" "${INTERNAL/ config/ compliance config} "
render louder -f "$CI" --set settings.LOG_LEVEL=debug
read_settings() { j "$1" '[of("Deployment") | comp + "=" + (.spec.template.metadata.annotations["checksum/settings"] // "none")] | sort | .[]'; }
is "C10 a changed setting starts new pods of the 14 services that read the settings" "$(comm -13 <(read_settings on | LC_ALL=C sort) <(read_settings louder | LC_ALL=C sort) | sed 's/=.*//' | tr '\n' ' ')" "$BACKEND "
render role -f "$CI" --set openbao.role=other; render address -f "$CI" --set openova.secrets.openbaoAddress=http://bao.example.com:8200
render again -f "$CI"
is "C11 the name of a class ends with a hash, and the same values give the same names" "$(classes again | grep -c -v -E '^ping-[a-z-]+-[0-9a-f]{8}$' || true) $(classes again | sha256sum)" "0 $(classes on | sha256sum)"
for n in min on epoch vendoroff role; do is "C11 every pod of $n names a class of its own release" "$(strangers $n)" ""; done
is "C11 one name never has two contents, one content of a component never two names" "$(cd "$TMP" && jq -rn '[inputs[] | select(.kind == "SecretProviderClass") | {name: .metadata.name, of: [.metadata.labels["app.kubernetes.io/component"], .spec]}] | unique
  | [(group_by(.name), group_by(.of))[] | select(length > 1) | .[].name] | unique | join(" ")' min.raw.json on.raw.json far.raw.json epoch.raw.json vendoroff.raw.json role.raw.json address.raw.json)" ""
is "C11 a raised epoch renames exactly the classes that ask for the value, and so starts new pods" "$(renamed on epoch)" "$(for a in $INTERNAL compliance jobs; do printf 'ping-%s\n' "$a"; done | cat - <(echo ping-binding-usersvc) | LC_ALL=C sort | tr '\n' ' ')"
is "C11 the hash of a name is made of names alone: its three callers" "$(grep -rhoE 'include "ping.nameHash" .*' "$CHART/templates" | LC_ALL=C sort)" 'include "ping.nameHash" (include "ping.secretSpec" .) }}
include "ping.nameHash" (printf "%s/%s" .Release.Namespace .Release.Name) -}}
include "ping.nameHash" (printf "%s|%s|%s" $name (toJson .Values.imagePullSecrets) $stage) }}'
is "C11 another role or another address renames them all" "$(renamed on role | wc -w) $(renamed on address | wc -w)" "$(classes on | wc -l) $(classes on | wc -l)"

echo "V  the caches"
is "V1 no server of ours" "$(j on '[(of("Deployment", "Service", "ConfigMap", "PersistentVolumeClaim", "StatefulSet", "SecretProviderClass", "NetworkPolicy") | .metadata.name), images | select(test("valkey|redis"))] | names')" ""
# The two instances as their own chart renders them, under the names of the ci values.
VALKEY=$CHART/../../../platform/valkey-instance/chart
if ! ls "$VALKEY"/charts/*.tgz >/dev/null 2>&1; then
  had_lock=0; [ ! -e "$VALKEY/Chart.lock" ] || had_lock=1
  helm dependency build "$VALKEY" >/dev/null
  [ "$had_lock" = 1 ] || rm -f "$VALKEY/Chart.lock"
fi
for name in ping-data-rtz-a ping-auth-rtz-a; do helm template "$name" "$VALKEY" --set profile=durable; echo ---; done >"$TMP/instances.yaml"
yq ea -o=json -I=0 '[select(. != null)]' "$TMP/instances.yaml" >"$TMP/instances.json"
# meets <render>: each service with a cache, and the instance whose Service has its address and port, whose
# class holds the file at the path it is told, and whose network rule selects the server and admits its pod
meets() {
  jq -rn --slurpfile ping "$TMP/$1.raw.json" --slurpfile there "$TMP/instances.json" '
    def within($have): to_entries | all($have[.key] == .value);
    [$ping[0][] | select(.kind == "Deployment") | . as $d | .spec.template as $t | $t.spec.containers[0] as $c
      | ($c.env // [] | map({(.name): .value}) | add // {}) as $env | select($env.REDIS_URL or $env.REDIS_PASSWORD_FILE)
      | ($env.REDIS_URL | capture("^redis://(?<host>[a-z0-9-]+):(?<port>[0-9]+)$")) as $at
      | [$there[0][] | . as $o
          | select($o.kind == "Service" and $o.metadata.name == $at.host and $o.metadata.namespace == $d.metadata.namespace and any($o.spec.ports[]; .port == ($at.port | tonumber)))
          | . as $service
          | $there[0][] | select(.kind == "SecretProviderClass" and .metadata.labels["app.kubernetes.io/instance"] == $o.metadata.labels["app.kubernetes.io/instance"]) | . as $class
          | $t.spec.volumes[] | select(.csi.volumeAttributes.secretProviderClass == $class.metadata.name) | .name as $volume
          | $c.volumeMounts[] | select(.name == $volume and .readOnly)
          | select(($class.spec.parameters.objects | capture("objectName: *(?<file>[a-z-]+)").file) as $file | .mountPath + "/" + $file == $env.REDIS_PASSWORD_FILE)
          | $there[0][] | select(.kind == "NetworkPolicy") | select(.spec.podSelector.matchLabels | within($service.spec.selector))
          | select(any(.spec.ingress[]; any(.from[]; .podSelector.matchLabels | within($t.metadata.labels)) and any(.ports[]; .port == ($at.port | tonumber))))
          | $service.metadata.labels["app.kubernetes.io/instance"]] as $met
      | ($d.metadata.name | ltrimstr("ping-")) + "=" + ($met | join("+"))] | sort | join(" ")'
}
is "V2 each of the nine meets its instance, and auth one of its own" "$(meets on)" "auth=ping-auth-rtz-a $(for s in ${CACHED#auth }; do printf '%s=ping-data-rtz-a ' "$s"; done | sed 's/ $//')"
LABELLED='[of("Deployment") | select(.spec.template.metadata.labels | keys | any(endswith("-valkey-client"))) | comp + ":" + ([.spec.template.metadata.labels | keys[] | select(endswith("-valkey-client"))] | join(","))] | names'
is "V3 nobody else has the label that opens one, and nobody has both" "$(j on "$LABELLED")" "auth:ping-auth-rtz-a-valkey-client $(for s in ${CACHED#auth }; do printf '%s:ping-data-rtz-a-valkey-client ' "$s"; done | sed 's/ $//')"
is "V3 nor the password, the jobs and the tests included" "$(j on '[pods, of("Job") | . as $o | pod | .spec.volumes[]? | select(.csi.volumeAttributes.secretProviderClass // "" | endswith("-valkey-password")) | $o | comp // .metadata.name] | names')" "$CACHED"
render moved -f "$CI" --set cache.instance=other-data-rtz-a
is "V4 another instance starts new pods of its eight services, and not of auth" "$(restarted on moved)" "$(for s in ${CACHED#auth }; do printf 'ping-%s ' "$s"; done | sed 's/ $//')"
is "V4 the selector of no Deployment holds the name, so it can change" "$(j on '[of("Deployment").spec.selector.matchLabels | keys[] | select(test("valkey"))] | length')" 0
no_cache() {  # no_cache <message> <helm flags>: bound, published, and refused with that message
  if helm template ping "$CHART" "${BOUND[@]}" --set global.imageRegistry=registry.example.com,secretsBirth.enabled=true "${@:2}" >/dev/null 2>"$TMP/err"; then echo "  FAIL  passed: $1"; FAIL=1
  elif grep -q -F -- "$1" "$TMP/err"; then echo "  PASS  refused: $1 (${*:2})"
  else echo "  FAIL  not '$1': $(head -c 700 "$TMP/err")"; FAIL=1; fi
}
no_cache "cache.authInstance is not the release name of a bp-valkey-instance in this namespace"
no_cache "cache.authInstance is not the release name" --set cache.instance=ping-data-rtz-a
no_cache "cache.instance is not the release name" --set cache.authInstance=ping-auth-rtz-a
no_cache "cache.instance and cache.authInstance are one" --set cache.instance=ping-data-rtz-a,cache.authInstance=ping-data-rtz-a
for name in cache.data cache:6379/x Cache cache- "$(printf 'c%.0s' {1..46})"; do
  no_cache "cache.instance is not the release name" --skip-schema-validation --set "cache.authInstance=ping-auth-rtz-a,cache.instance=$name"
done
render fits "${BOUND[@]}" --set "cache.authInstance=ping-auth-rtz-a,cache.instance=$(printf 'c%.0s' {1..45})"
is "V5 the longest name an instance can have gives no label over 63 characters" "$(j fits '[of("Deployment").spec.template.metadata.labels | keys[] | split("/")[-1] | length] | max | . <= 63')" true
is "V5 payouts with test providers render" "$(helm template ping "$CHART" -f "$CI" --set services.offramp.enabled=true >/dev/null 2>&1 && echo yes)" yes
LIVE=settings.OFFRAMP_TREASURY_USDC_ADDRESS=ExampLeTreasuryAddress1111111111111111111111,settings.VENDORS_LIVE=true,settings.SOLANA_CLUSTER=mainnet-beta,settings.MIN_APP_BUILD_IOS=364,settings.MIN_APP_BUILD_ANDROID=25
for live in true false; do
  no_cache "services.offramp.enabled cannot go with settings.SOLANA_CLUSTER mainnet-beta" --set cache.instance=ping-data-rtz-a,cache.authInstance=ping-auth-rtz-a "${LIST[@]}" --set-string "$LIVE,settings.VENDORS_LIVE=$live" --set services.offramp.enabled=true
done
yq ea -o=json -I=0 '[select(. != null)]' "$TMP/on.yaml" >"$TMP/printed.json"
is "V6 no text of ours changes when an install cuts its last line break; the script of the library may" "$(jq -rn --slurpfile a "$TMP/printed.json" --slurpfile b "$TMP/on.raw.json" '
  [range($a[0] | length) as $i | $a[0][$i] as $x | $b[0][$i] as $y | if ($x.kind + $x.metadata.name) == ($y.kind + $y.metadata.name) then $x | paths(strings) as $p | select(getpath($p) != ($y | getpath($p))) | $p[-1] else "another object" end] | unique | join(" ")')" birth.sh

echo "R  public paths"
API="/auth>auth /claims>claim /device>auth /fx>fx /gamification>gamification /kyc>user /notify>notify /offramp>offramp /transfers>transfer /users>user /wallet>wallet"
paths() { j on "one(\"HTTPRoute\"; \"ping-route-$1\").spec | (.hostnames | join(\",\")) + \" \" + ([.rules[] | .matches[0].path.value + \">\" + (.backendRefs[0].name | ltrimstr(\"ping-\"))] | sort | join(\" \"))"; }
is "R1 the app host" "$(paths app)" "ping.acme.example.com $(echo "/>web-claim $API" | tr ' ' '\n' | LC_ALL=C sort | tr '\n' ' ' | sed 's/ $//')"
is "R1 the API host" "$(paths api)" "ping-api.acme.example.com $API"
is "R1 the public site" "$(paths site)" "ping-site.acme.example.com />web"
is "R1 the back office leads to the gate alone" "$(paths back-office)" "ping-office.acme.example.com />gate"
is "R2 four routes, by path prefix, to port 80, through the console gateway" "$(j on '[of("HTTPRoute") | .metadata.name] | length | tostring') $(j on '[of("HTTPRoute").spec | (.rules[] | [(.matches | length), .matches[0].path.type, (.backendRefs | length), .backendRefs[0].port]), .parentRefs] | unique | tostring')" '4 [[1,"PathPrefix",1,80],[{"name":"cilium-gateway-console","namespace":"kube-system","sectionName":"console-https-acme"}]]'
is "R3 links and browser origins follow the hosts" "$(j on 'one("ConfigMap"; "ping-settings").data | [.CLAIM_URL_BASE, .CLAIM_URL, .CORS_ALLOWED_ORIGINS] | join(" ")')" "https://ping.acme.example.com/c https://ping.acme.example.com/c https://ping-site.acme.example.com,https://ping.acme.example.com"
is "R3 so do the site and the claim pages" "$(origins on)" "APP_ORIGIN=https://ping.acme.example.com PUBLIC_ORIGIN=https://ping.acme.example.com SITE_ORIGIN=https://ping-site.acme.example.com"
render own -f "$CI" --set 'hosts.site={shop.acme.example.com,www.acme.example.com}'
render nosite -f "$CI" --set services.web.enabled=false
is "R3 while the site is off, no page leads to its host" "$(origins nosite)" "PUBLIC_ORIGIN=https://ping.acme.example.com"
is "R3 and no variable is empty" "$(j nosite '[of("Deployment") | .spec.template.spec.containers[].env[]? | select(.value == "") | .name] | names') $(j min '[of("Deployment") | .spec.template.spec.containers[].env[]? | select(.value == "") | .name] | names')" " "
is "R4 a host by value wins over the endpoint" "$(j own 'one("HTTPRoute"; "ping-route-site").spec.hostnames | join(" ")')" "shop.acme.example.com www.acme.example.com"
# <route>=<listener> of each route.
listeners() { j "$1" '[of("HTTPRoute") | (.metadata.name | ltrimstr("ping-route-")) + "=" + ([.spec.parentRefs[] | .sectionName // "every one"] | join(","))] | names'; }
is "R6 every route hangs on the encrypted listener of the Organization alone" "$(listeners on)" "api=console-https-acme app=console-https-acme back-office=console-https-acme site=console-https-acme"
is "R6 so does one with a host by value under the same domain" "$(listeners own)" "api=console-https-acme app=console-https-acme back-office=console-https-acme site=console-https-acme"
is "R6 no route redirects or changes a request, but that the claim pages get no header Upgrade" "$(j on '[of("HTTPRoute").spec.rules[] | select(.filters or .backendRefs[0].name == "ping-web-claim") | [.backendRefs[0].name, .filters]] | unique | tostring')" '[["ping-web-claim",[{"type":"RequestHeaderModifier","requestHeaderModifier":{"remove":["Upgrade"]}}]]]'
render named -f "$CI" --set 'gateway.parentRefs[0].name=edge,gateway.parentRefs[0].namespace=edge,gateway.parentRefs[0].sectionName=shop-tls' --set 'hosts.site={example.com},hosts.backOffice={staff.example.net}'
is "R7 a named listener wins, for a host of any domain" "$(listeners named) $(j named '[of("HTTPRoute").spec.hostnames[]] | names')" "api=shop-tls app=shop-tls back-office=shop-tls site=shop-tls example.com ping-api.acme.example.com ping.acme.example.com staff.example.net"
render noout -f "$CI" --set services.offramp.enabled=false
is "R5 a service that is off has no object, no public path and no address" "$(j noout '[.[] | select(comp == "offramp" or any(.spec.rules[]?.backendRefs[]?; .name == "ping-offramp") or any(.spec.template.spec.containers[]?.env[]?; .name == "OFFRAMP_SERVICE_URL")) | .kind + "/" + .metadata.name] | names')" ""

echo "G  the gate of the back office"
KC=http://keycloak.keycloak.svc.cluster.local/realms/acme/protocol/openid-connect
is "G1 its arguments" "$(j on 'one("Deployment"; "ping-gate").spec.template.spec.containers[0].args | .[]')" "--http-address=0.0.0.0:4180
--provider=keycloak-oidc
--oidc-issuer-url=https://auth.example.com/realms/acme
--client-id=ping-default-2f3d8729
--client-secret-file=/run/secrets/ping/gate-client
--cookie-secret-file=/run/secrets/ping/gate-cookie
--redirect-url=https://ping-office.acme.example.com/oauth2/callback
--upstream=http://ping-config/config
--upstream=http://ping-config/admin/config
--upstream=http://ping-back-office/
--allowed-group=ping-operators
--email-domain=*
--scope=openid profile email groups
--skip-oidc-discovery=true
--login-url=https://auth.example.com/realms/acme/protocol/openid-connect/auth
--redeem-url=$KC/token
--oidc-jwks-url=$KC/certs
--profile-url=$KC/userinfo
--cookie-secure=true
--cookie-name=_ping_back_office
--cookie-expire=8h
--skip-provider-button=true
--reverse-proxy=true
--whitelist-domain=ping-office.acme.example.com"
is "G1 PKCE is set once, in its environment, and by no argument" "$(j on 'one("Deployment"; "ping-gate").spec.template.spec.containers[0] | (.env | tostring) + " " + ([.args[] | select(test("challenge"))] | length | tostring)')" '[{"name":"OAUTH2_PROXY_CODE_CHALLENGE_METHOD","value":"S256"}] 0'
j on 'one("ConfigMap"; "ping-gate-sso-registration").data["client.json"]' >"$TMP/client.json"
is "G2 the client is public with PKCE, the code flow alone and one exact redirect" "$(jq -r '[.clientId, .publicClient, .standardFlowEnabled, .directAccessGrantsEnabled, .implicitFlowEnabled, .serviceAccountsEnabled, .attributes["pkce.code.challenge.method"], (.redirectUris | join(",")), (.webOrigins | join(","))] | map(tostring) | join(" ")' "$TMP/client.json")" "ping-default-2f3d8729 true true false false false S256 https://ping-office.acme.example.com/oauth2/callback https://ping-office.acme.example.com"
is "G2 it is registered in the realm of the staff" "$(j on 'one("ConfigMap"; "ping-gate-sso-registration") | .metadata.labels["sso.openova.io/app-registration"] + " " + .metadata.labels["catalyst.openova.io/org-slug"] + " " + .data.realm')" "ping-default-2f3d8729 acme acme"
is "G3 the realm of the customers, which the platform may pass, changes nothing at the gate" "$(diff "$TMP/on.yaml" <(helm template ping "$CHART" -f "$CI" --api-versions cilium.io/v2 --set openova.identity.realm=customers,openova.identity.idpHint=x) | wc -l) $(value '.gate | [.realm, .issuerURL] | tostring')" '0 ["",""]'
is "G5 its scopes are client scopes of Keycloak, with the one that carries the user's id" "$(jq -r '.defaultClientScopes | join(" ")' "$TMP/client.json")" "web-origins basic profile email groups"
# ids <release> <namespace>: the id at its five places, once if they agree, and whether the bridge takes it (its
# app_reg_name_ok, platform/sso-bridge/chart/templates/configmap-reconciler.yaml)
ids() {
  sed "s#mounted/data/default/#mounted/data/$2/#" "$CI" >"$TMP/ns.yaml"
  helm template "$1" "$CHART" -n "$2" -f "$TMP/ns.yaml" --api-versions cilium.io/v2 | yq -o=json -I=0 '.' | jq -rs '[.[] | select(.kind == "ConfigMap" and (.metadata.labels | has("sso.openova.io/app-registration"))) | .metadata.labels["sso.openova.io/app-registration"], (.data["client.json"] | fromjson | .clientId, (.protocolMappers[0] | (.name | rtrimstr("-audience")), .config["included.client.audience"]))] + [.[] | select(.kind == "Deployment") | .spec.template.spec.containers[0].args[]? | select(startswith("--client-id=")) | ltrimstr("--client-id=")] | (length | tostring) + " " + (unique | join(" ")) + " " + (unique | map(test("^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$")) | tostring)'
}
is "G6 the id of the client is one at all five places, a name the bridge takes, with the release and the namespace" "$(ids ping default); $(ids ping-b default); $(ids ping globex)" "5 ping-default-2f3d8729 [true]; 5 ping-b-default-a5536853 [true]; 5 ping-globex-77fd905b [true]"
is "G6 no two releases share an id, also where their two names read the same" "$(for of in "a-b c" "a b-c" "a-a a" "a a-a"; do ids $of; done | sed -E 's/-[0-9a-f]{8} / <hash> /')
$(for of in "a-b c" "a b-c" "a-a a" "a a-a"; do ids $of; done | sort -u | wc -l)" "5 a-b-c <hash> [true]
5 a-b-c <hash> [true]
5 a-a-a <hash> [true]
5 a-a-a <hash> [true]
4"
# 28: with the longest entry of these values, vendors-acme-sms-sender, the chart refuses one letter more (ping.name).
LONG=$(printf 'n%.0s' {1..63}) RELEASE=$(printf 'r%.0s' {1..28}); one=$(ids ping "$LONG") two=$(ids ping "${LONG%n}m") three=$(ids "$RELEASE" "$LONG")
is "G6 also where the names are too long for one label, and still another for another namespace" "$(sed -E 's/ ping-n{49}-[0-9a-f]{8} / <id> /' <<<"$one"); $(sed -E 's/ ping-n{49}-[0-9a-f]{8} / <id> /' <<<"$two"); $(sed -E 's/ r{28}-n{25}-[0-9a-f]{8} / <id> /' <<<"$three"); $([ "$one" = "$two" ] && echo same || echo different)" "5 <id> [true]; 5 <id> [true]; 5 <id> [true]; different"
is "G7 a text in the arguments of a template is quoted" "$(grep -nE '^ *- [^"'"'"' ]*\{\{' "$CHART"/templates/gate.yaml "$CHART"/templates/cronjobs.yaml | grep -v 'quote }}$' || true)" ""
render noffice -f "$CI" --set services.back-office.enabled=false
is "G4 without the back office no gate, no registration and no way to the config service" "$(j noffice '[.[] | select((comp == "gate" or .metadata.name == "ping-config") and .kind != "ServiceAccount") | .kind + "/" + .metadata.name] | names')" "Deployment/ping-config SecretProviderClass/ping-config Service/ping-config"

echo "N  network rules"
is "N1 the fence: closed, but for the namespace, DNS and OpenBao as targets" "$(j on 'one("NetworkPolicy"; "ping-fence").spec | tostring')" '{"podSelector":{"matchLabels":{"app.kubernetes.io/name":"bp-ping","app.kubernetes.io/instance":"ping"}},"policyTypes":["Ingress","Egress"],"ingress":[],"egress":[{"to":[{"podSelector":{}}]},{"to":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"kube-system"}},"podSelector":{"matchLabels":{"k8s-app":"kube-dns"}}}],"ports":[{"protocol":"UDP","port":53},{"protocol":"TCP","port":53}]},{"to":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"openbao"}},"podSelector":{"matchLabels":{"app.kubernetes.io/name":"openbao","component":"server"}}}],"ports":[{"protocol":"TCP","port":8200},{"protocol":"TCP","port":8202}]}]}'
is "N1 the same fence stands before anything is bound" "$(j off 'one("NetworkPolicy"; "ping-fence").spec | tostring')" "$(j on 'one("NetworkPolicy"; "ping-fence").spec | tostring')"
none "N1 it selects every pod" on 'select(.metadata.labels["app.kubernetes.io/name"] != "bp-ping" or .metadata.labels["app.kubernetes.io/instance"] != "ping")'
callers() { j "$1" '[of("NetworkPolicy") | select(comp != "network" and comp != "gate" and comp != "function-test") | comp + "<" + ([.spec.ingress[].from[].podSelector.matchExpressions[0].values[]] | sort | join(",")) + "@" + (.spec.ingress[0].ports[0].port | tostring)] | sort | .[]'; }
CALLS="auth<earn-vault,gamification,notify,offramp,transfer,user,wallet@3001
claim<transfer@3006
compliance<claim,offramp,wallet@3011
fx<offramp@3004
ledger<user@3005
notify<claim,offramp,wallet@3008
offramp<claim,wallet@3007
user<auth,gamification,transfer,wallet@3002
wallet<auth,notify@3003"
is "N2 exactly the callers of the code, without the payout service" "$(callers min)" "$(echo "$CALLS" | sed '/^offramp</d; /^fx</d; s/,offramp//')"
is "N2 and, everything on, the jobs and the gate" "$(callers on)" "$(printf '%s\nback-office<gate@8080\nconfig<gate@3010\n' "$CALLS" | sed 's/^wallet<.*/wallet<auth,cctp-rebalance,grid-scan,notify,receive-scan,treasury-check@3003/' | LC_ALL=C sort)"
is "N2 and each caller is a pod of this release" "$(j on '[of("NetworkPolicy") | select(comp != "network" and comp != "gate" and comp != "function-test") | .spec.ingress[].from[].podSelector.matchLabels | to_entries | map(.key + "=" + .value) | sort | join(",")] | unique | join(" ")')" "app.kubernetes.io/instance=ping,app.kubernetes.io/name=bp-ping"
is "N3 each caller knows the address" "$(j on '[of("Deployment") | comp as $c | .spec.template.spec.containers[0].env[]? | select(.name | endswith("_SERVICE_URL")) | (.name | rtrimstr("_SERVICE_URL") | ascii_downcase | gsub("_"; "-")) + "<" + $c + "=" + .value] | sort | .[]')" "claim<transfer=http://ping-claim
compliance<claim=http://ping-compliance/compliance
compliance<offramp=http://ping-compliance/compliance
compliance<wallet=http://ping-compliance/compliance
fx<offramp=http://ping-fx
ledger<user=http://ping-ledger
notify<claim=http://ping-notify
notify<offramp=http://ping-notify
notify<wallet=http://ping-notify
offramp<claim=http://ping-offramp
offramp<wallet=http://ping-offramp
user<auth=http://ping-user
user<gamification=http://ping-user
user<transfer=http://ping-user
user<wallet=http://ping-user
wallet<auth=http://ping-wallet
wallet<notify=http://ping-wallet"
hosts() { j "$1" '[of("CiliumNetworkPolicy") | select(any(.spec.egress[]?; .toFQDNs)) | comp + ": " + ([.spec.egress[].toFQDNs[]?.matchName] | join(" "))] | sort | .[]'; }
is "N4 each service calls exactly the hosts of the entries that name it" "$(hosts on)" "auth: api.sms.example.com verify.sms.example.com
claim: api.sms.example.com solana.example.com verify.sms.example.com
compliance: list.example.com
earn-vault: api.devnet.solana.com api.mainnet-beta.solana.com
gamification: solana.example.com
notify: api.sms.example.com
offramp: payout.example.com solana.example.com
wallet: api.devnet.solana.com api.mainnet-beta.solana.com solana.example.com
web-claim: releases.example.com"
is "N4 by name, HTTPS only, with the lookups Cilium learns the names from" "$(j on '[of("CiliumNetworkPolicy") | select(any(.spec.egress[]?; .toFQDNs)) | .spec.egress | map(if .toFQDNs then .toFQDNs = (.toFQDNs | map(keys) | add | unique) else . end) | tostring] | unique | .[]')" '[{"toEndpoints":[{"matchLabels":{"k8s:io.kubernetes.pod.namespace":"kube-system","k8s:k8s-app":"kube-dns"}}],"toPorts":[{"ports":[{"port":"53","protocol":"UDP"},{"port":"53","protocol":"TCP"}],"rules":{"dns":[{"matchPattern":"*"}]}}]},{"toFQDNs":["matchName"],"toPorts":[{"ports":[{"port":"443","protocol":"TCP"}]}]}]'
is "N4 each of these rules selects its own service alone" "$(j on '[of("CiliumNetworkPolicy") | select(any(.spec.egress[]?; .toFQDNs) and (.spec.endpointSelector.matchLabels != {"app.kubernetes.io/name": "bp-ping", "app.kubernetes.io/instance": "ping", "app.kubernetes.io/component": comp})) | comp] | names')" ""
is "N4 no other policy leads out of the cluster, and one to its API" "$(ways_out on)" "$(for s in auth claim cluster-keys compliance earn-vault gamification notify offramp wallet web-claim; do echo "CiliumNetworkPolicy/ping-$s-internet"; done | sed s/cluster-keys-internet/cluster-keys/ | xargs)"
is "N5 the gateway reaches the public services and the gate, on their port" "$(j on '[of("CiliumNetworkPolicy") | select(.spec.ingress) | comp + "@" + ([.spec.ingress[] | select(.fromEntities == ["ingress"]) | .toPorts[0].ports[0].port] | join(","))] | sort | join(" ")')" "auth@3001 claim@3006 fx@3004 gamification@3009 gate@4180 notify@3008 offramp@3007 transfer@3000 user@3002 wallet@3003 web-claim@3100 web@8080"
is "N7 every rule for one service names DNS itself" "$(j on --arg dns '{"to":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"kube-system"}},"podSelector":{"matchLabels":{"k8s-app":"kube-dns"}}}],"ports":[{"protocol":"UDP","port":53},{"protocol":"TCP","port":53}]}' '[of("NetworkPolicy") | select(comp != "function-test") | select(any(.spec.egress[]?; tostring == $dns) | not) | .metadata.name] | names')" ""
ALL='{"key":"k8s:io.kubernetes.pod.namespace","operator":"Exists"},{"key":"io.cilium.k8s.policy.cluster","operator":"Exists"}'
is "N8 no pod of anybody else reaches a pod of this release, whatever the namespace admits" "$(j on 'one("CiliumNetworkPolicy"; "ping-fence-deny").spec | tostring')" '{"endpointSelector":{"matchLabels":{"app.kubernetes.io/name":"bp-ping","app.kubernetes.io/instance":"ping"}},"enableDefaultDeny":{"ingress":false,"egress":false},"ingressDeny":[{"fromEndpoints":[{"matchExpressions":['"$ALL"',{"key":"k8s:app.kubernetes.io/instance","operator":"NotIn","values":["ping"]}]}]}]}'
is "N8 a pod that needs nobody inside reaches DNS there and nothing else" "$(j on 'one("CiliumNetworkPolicy"; "ping-alone-deny").spec | del(.endpointSelector) | tostring')" '{"enableDefaultDeny":{"ingress":false,"egress":false},"egress":[{"toEndpoints":[{"matchLabels":{"k8s:io.kubernetes.pod.namespace":"kube-system","k8s:k8s-app":"kube-dns"}}],"toPorts":[{"ports":[{"port":"53","protocol":"UDP"},{"port":"53","protocol":"TCP"}]}]}],"egressDeny":[{"toEndpoints":[{"matchExpressions":['"$ALL"',{"key":"k8s:io.kubernetes.pod.namespace","operator":"NotIn","values":["kube-system"]}]}]},{"toEntities":["kube-apiserver"]}]}'
alone() { j "$1" 'one("CiliumNetworkPolicy"; "ping-alone-deny").spec.endpointSelector | [.matchLabels["app.kubernetes.io/instance"], (.matchExpressions[] | .key, .operator, .values)] | flatten | join(" ")'; }
is "N8 these pods" "$(alone on)" "ping app.kubernetes.io/component In back-office fx token web web-claim"
is "N8 none of them is told of a database, a cache or another service" "$(j on 'one("CiliumNetworkPolicy"; "ping-alone-deny").spec.endpointSelector.matchExpressions[0].values as $alone | [of("Deployment") | select(comp | IN($alone[])) | select(any(.spec.template.spec.containers[].env[]?; .name | test("_SERVICE_URL$|^POSTGRES|^REDIS"))) | .metadata.name] | names')" ""
render calling -f "$CI" --api-versions cilium.io/v2 --set 'services.fx.calls={notify}'
is "N8 a service that only calls another one is none of them" "$(alone calling)" "ping app.kubernetes.io/component In back-office token web web-claim"
render others -f "$CI" --api-versions cilium.io/v2 --set networkPolicy.denyOthers=false
is "N8 one value takes both back, and nothing else" "$(j on '[.[] | select(.metadata.name | test("-(fence|alone)-deny$") | not)] | tostring' | sha256sum)" "$(j others . | jq -r tostring | sha256sum)"
render fences -f "$CI" --api-versions cilium.io/v2 --set networkPolicy.testTarget=db-rw:5432
FENCES='(.metadata.name | test("-(fence|alone)-test$"))'
is "N9 the test of the two rules: two Pods" "$(j fences "[.[] | select($FENCES) | .kind + \"/\" + .metadata.name] | names")" "Pod/ping-alone-test Pod/ping-fence-test"
is "N9 and nothing else" "$(j fences "[.[] | select($FENCES | not)] | tostring" | sha256sum)" "$(j on '[.[]] | tostring' | sha256sum)"
safe fences
is "N9 the first is no pod of this release, for its rules and for its Services" "$(j fences 'one("Pod"; "ping-fence-test").metadata.labels | tostring')" '{"app.kubernetes.io/instance":"ping-somebody-else","app.kubernetes.io/name":"fence-test","policy.cilium.io/enforced":"true"}'
is "N9 the second is a claim page to every rule" "$(j fences 'one("Pod"; "ping-alone-test").metadata.labels' | jq -cS .)" "$(j fences 'one("Deployment"; "ping-web-claim").spec.template.metadata.labels' | jq -cS .)"
is "N9 what each must reach and must not" "$(j fences '[of("Pod") | select(.metadata.name | test("(fence|alone)-test$")) | [.metadata.name, (.spec.containers[0].env[:2][].value)] | join(" ")] | sort | .[]')" "ping-alone-test kube-dns.kube-system.svc:53 ping-user:80 db-rw:5432 kubernetes.default.svc:443
ping-fence-test db-rw:5432 ping-auth:80 ping-user:80"
is "N9 helm test alone starts them, no Service sends them anything, and they mount nothing" "$(j fences '[of("Pod") | select(.metadata.name | test("(fence|alone)-test$")) | [.metadata.annotations["helm.sh/hook"], .spec.containers[0].readinessProbe.exec.command[0], (.spec.volumes // [] | length), (.spec.containers[0].volumeMounts // [] | length)] | join(" ")] | unique | join("; ")')" "test false 0 0"
is "N9 with the rules it wants the targets closed" "$(j fences '[of("Pod") | select(.metadata.name | test("(fence|alone)-test$")) | .spec.containers[0].env[2] | .name + "=" + .value] | unique | join(" ")')" "WANT=closed"
render openfence -f "$CI" --api-versions cilium.io/v2 --set networkPolicy.testTarget=db-rw:5432 --set networkPolicy.denyOthers=false
is "N9 it renders without the rules too, and then wants them open" "$(j openfence "[.[] | select($FENCES) | .metadata.name + \" \" + .spec.containers[0].env[2].value] | sort | join(\"; \")")" "ping-alone-test open; ping-fence-test open"
is "N6 the gate reaches Keycloak, in either region" "$(j on 'one("NetworkPolicy"; "ping-gate").spec | (.policyTypes | tostring) + (.egress | tostring)')" '["Egress"][{"to":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"kube-system"}},"podSelector":{"matchLabels":{"k8s-app":"kube-dns"}}}],"ports":[{"protocol":"UDP","port":53},{"protocol":"TCP","port":53}]},{"to":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"keycloak"}},"podSelector":{"matchExpressions":[{"key":"io.cilium.k8s.policy.cluster","operator":"Exists"}]}}],"ports":[{"protocol":"TCP","port":80},{"protocol":"TCP","port":8080}]}]'

echo "J  jobs"
is "J1 the four jobs and what each asks" "$(j on '[of("CronJob") | comp + " " + .spec.schedule + " " + (.spec.jobTemplate.spec.template.spec.initContainers[0].args | .[index("--request") + 1] + " " + last)] | sort | .[]')" "cctp-rebalance 0 6,18 * * * POST http://ping-wallet/wallet/cron/cctp-rebalance
grid-scan */15 * * * * POST http://ping-wallet/wallet/cron/grid-scan
receive-scan */15 * * * * POST http://ping-wallet/wallet/cron/receive-scan
treasury-check 0 6,18 * * * GET http://ping-wallet/wallet/internal/treasury"
is "J2 in UTC, never two at once, no repeat, with deadlines, marked as managed" "$(j on '[of("CronJob").spec | [.timeZone, .concurrencyPolicy, .jobTemplate.spec.backoffLimit, (.startingDeadlineSeconds > 0), (.jobTemplate.spec.activeDeadlineSeconds > 0), .jobTemplate.metadata.labels["app.kubernetes.io/managed-by"]]] | unique | tostring')" '[["Etc/UTC","Forbid",0,true,true,"flux"]]'
is "J3 no shell; the secret is read from its file by curl itself" "$(j on '[of("CronJob").spec.jobTemplate.spec.template | (all_containers | map(.command | join(" ")) | join(" ")) + " " + (.spec.initContainers[0].args | .[index("--variable") + 1] + " " + .[index("--expand-header") + 1])] | unique | join("|")')" "curl awk internal@/run/secrets/ping/internal x-internal-secret: {{internal:trim}}"
is "J3 an answer with an error status fails the run" "$(j on '[of("CronJob").spec.jobTemplate.spec.template.spec.initContainers[0].args | index("--fail-with-body") != null] | unique | tostring')" "[true]"
# judge <job> <answer>: the job's own awk over that answer
judge() {
  printf '%s' "$2" >"$TMP/answer"
  mapfile -t a < <(j on "one(\"CronJob\"; \"ping-$1\").spec.jobTemplate.spec.template.spec.containers[0].args[]")
  if awk "${a[@]:0:3}" "$TMP/answer" >/dev/null; then echo passed; else echo failed; fi
}
for o in stub locked no-action bridged resumed; do is "J4 cctp-rebalance passes on $o" "$(judge cctp-rebalance "{\"live\":true,\"outcome\":\"$o\"}")" passed; done
for o in burn-stranded error; do is "J4 cctp-rebalance fails on $o" "$(judge cctp-rebalance "{\"live\":true,\"outcome\":\"$o\"}")" failed; done
is "J4 treasury-check passes on 1 SOL and fails on less or on no balance" "$(judge treasury-check '{"solBalance":"1.0000"}') $(judge treasury-check '{"solBalance":"0.9999"}') $(judge treasury-check '{"solBalance":null}')" "passed failed failed"
is "J4 a scan passes on an answer that says how it ended and fails on none" "$(judge grid-scan '{"outcome":"done"}') $(judge grid-scan '') $(judge receive-scan '{"outcome":"locked"}') $(judge receive-scan '')" "passed failed passed failed"

echo "P  the values the platform adds"
yq -o=json '.openova' "$CI" | jq '{openova: (. + {topology: {mode: "singleton", self: "r1", primary: "r1", peers: []}, identity: {realm: "customers", issuerURL: "https://auth.example.com/realms/customers", idpHint: "x"}})}' >"$TMP/platform.json"
is "P1 the four of the application controller" "$(jq -r '.openova | keys | join(" ")' "$TMP/platform.json")" "application endpoints identity topology"
# asked <render>: the address in every SecretProviderClass, that of the birth Job, and whether the fence opens the port
asked() {
  j "$1" '([of("SecretProviderClass") | .spec.parameters.openbaoAddress] | unique | join(",")) as $pods | ([of("Job") | .. | objects | select(.name? == "BAO_ADDR") | .value] | unique | join(",")) as $job | [one("NetworkPolicy"; "ping-fence").spec.egress[] | select(any(.to[]; .podSelector.matchLabels.component? == "server")) | .ports[].port | tostring] as $open | $pods + " " + $job + " " + ($open | index($pods | sub("^.*:"; "")) != null | tostring)'
}
BAO=openbao.openbao.svc.cluster.local
for stage in "" tls both-clients-plain both-clients-tls; do
  render stage -f "$CI" -f "$TMP/platform.json" --set "global.openbaoListenerStage=$stage" --api-versions cilium.io/v2
  want=https://$BAO:8202; [ "$stage" != both-clients-plain ] || want=http://$BAO:8200
  is "P2 stage ${stage:-unset}: the pods and the birth Job ask the same listener, and the fence opens its port" "$(asked stage)" "$want $want true"
  plain=false; [ "$stage" != both-clients-plain ] || plain=true
  is "P4 and the birth Job waits for the listener's CA only where it reads it; the plain stage names no other port" \
    "$(j stage '([of("Job") | .spec.template.spec.volumes[] | select(.name == "openbao-ca") | .configMap.optional // false] | tostring) + " " + ([one("NetworkPolicy"; "ping-fence").spec.egress[].ports[]?.port | select(. == 8202)] | length == 0 | tostring)')" "[$plain] $plain"
done
render elsewhere -f "$CI" --set openova.secrets.openbaoAddress=https://bao.example.com:8202
is "P3 an address given to the library counts for the pods too" "$(asked elsewhere)" "https://bao.example.com:8202 https://bao.example.com:8202 true"

echo "L  what an order may name"
BP=$CHART/../blueprint.yaml
yq -o=json '.spec.configSchema' "$BP" >"$TMP/schema.json"
# form <JSON>: "taken" or "refused" for the parameters of an order, checked against the form of the card
mkdir -p "$TMP/form"; cp "$TMP/schema.json" "$TMP/form/values.schema.json"
printf 'apiVersion: v2\nname: form\nversion: 0.0.0\n' >"$TMP/form/Chart.yaml"
form() {
  if helm template form "$TMP/form" -f - <<<"$1" >/dev/null 2>"$TMP/err"; then echo taken
  elif grep -q "don't meet the specifications of the schema" "$TMP/err"; then echo refused
  else cat "$TMP/err"; fi
}
# helper <JSON>: the helper alone, without the schema in front of it: "taken", or its refusal
mkdir -p "$TMP/helper/templates"; cp "$CHART/templates/_helpers.tpl" "$TMP/helper/templates/"; cp "$CHART/values.yaml" "$TMP/helper/"
printf 'apiVersion: v2\nname: helper\nversion: 0.0.0\n' >"$TMP/helper/Chart.yaml"
cat >"$TMP/helper/templates/names.yaml" <<'YAML'
names: {{ include "ping.names" . | quote }}
settings: {{ include "ping.settings" . | quote }}
files: {{ range $vendor, $_ := .Values.vendors }}{{ include "ping.vendorFiles" (dict "root" $ "vendor" $vendor) | quote }}{{ end }}
services: {{ include "ping.vendorsOf" (dict "root" . "name" "auth") | quote }}
YAML
helper() { if helm template ping "$TMP/helper" -f - <<<"$1" >"$TMP/out" 2>"$TMP/err"; then echo taken; else grep -m 1 -o 'bp-ping: .*' "$TMP/err"; fi; }
helper '{}' >/dev/null; yq '.names' "$TMP/out" >"$TMP/names.json" 2>/dev/null || echo '{}' >"$TMP/names.json"
# bare: a schema without its words (the reason for open keys is one) and defaults, every reference in place
BARE='def put($d): if type == "object" then (if has("$ref") then $d[.["$ref"] | ltrimstr("#/definitions/")] | put($d) else map_values(put($d)) end) elif type == "array" then map(put($d)) else . end; .definitions as $d | put($d) | walk(if type == "object" then del(.description, .default, ."x-catalyst-open-keys") else . end) | .properties'
SHARED='{settings, vendors, hosts, testPhones, cache, groups: .gate.properties.allowedGroups}'
is "L1 the form of the card is as narrow as the schema of the values" "$(diff <(jq -S "$BARE | $SHARED" "$TMP/schema.json") <(jq -S "$BARE | $SHARED" "$CHART/values.schema.json") | sed -n '1,20p')" ""
is "L1 the helper holds the same lists" "$(jq -S . "$TMP/names.json")" "$(jq -S "$BARE"' | {settings: (.settings.properties | map_values(.pattern)), address: .settings.properties.SOLANA_RPC_URL.pattern, inside: .settings.properties.SOLANA_RPC_URL.not.pattern, providerAddress: (.settings.patternProperties | keys[0]), credential: .vendors.additionalProperties.properties.credentials.propertyNames.pattern, services: .vendors.additionalProperties.properties.services.items.enum, programs: .services.propertyNames.enum} + (.serviceDefaults.properties | {env: (.env.properties | map_values(.const // empty)), builds: (.env.properties | map_values(.pattern // empty)), secrets: .secrets.propertyNames.enum})' "$CHART/values.schema.json")"
is "L1 and one list of words for hosts inside the cluster, for each address and each host" "$(jq -r "$BARE | [(.settings | .properties, .patternProperties | .[] | select(.pattern | startswith(\"^(https:\"))), .vendors.additionalProperties.properties.hosts.items] | (length | tostring) + \" \" + (map(.not.pattern) | unique | length | tostring)" "$CHART/values.schema.json")" "5 1"
is "L1 all three are closed" "$(jq -c "$BARE | [.settings.additionalProperties, (.settings.patternProperties | length), .vendors.additionalProperties.additionalProperties, .serviceDefaults.properties.env.additionalProperties]" "$CHART/values.schema.json")" "[false,1,false,false]"
# Each once came through, or belongs to a kind that did: what weakens a check, the addresses of our
# own services and what is sent to them, the runtime with npm and Prisma, the sign-in, the stores,
# what the chart fixes itself, a credential in clear text, and names nobody knows.
CLOSED="VENDORS_ALLOW_INVENTED_DEMO CLAIM_ALLOW_UNFUNDED_DEMO OFAC_SDN_XML_URL
OFFRAMP_SERVICE_URL COMPLIANCE_SERVICE_URL USER_SERVICE_URL KYC_SERVICE_URL KYC_SERVICE_TOKEN ACMEPUSH_PUSH_URL
NPM_CONFIG_NODE_OPTIONS NPM_CONFIG_SCRIPT_SHELL NPM_CONFIG_REGISTRY DEBUG NODE_ENV NODE_OPTIONS NODE_TLS_REJECT_UNAUTHORIZED NODE_EXTRA_CA_CERTS LD_PRELOAD PRISMA_ENGINES_MIRROR OPENSSL_CONF SSL_CERT PATH HOME
OTP_TEST_PHONES ALLOW_TEST_PHONES_IN_PROD AUTH_TEST_BYPASS_SECRET JWT_SECRET JWT_PRIVATE_KEY JWT_PUBLIC_KEYS JWT_PUBLIC_KEYS_URL JWT_KEY_SEEDS AUTH_SERVICE_ACCOUNT CLUSTER_KEYS CLUSTER_ISSUER JWT_ACCESS_TOKEN_TTL INTERNAL_SERVICE_SECRET COMPLIANCE_SERVICE_TOKEN
POSTGRES_URL POSTGRES_BINDING_DIR REDIS_URL REDIS_PASSWORD API_PORT KAFKA_BROKERS
CORS_ALLOWED_ORIGINS CLAIM_URL_BASE CLAIM_URL CLAIM_ESCROW_PROGRAM_ID CLAIM_LINKS_PAUSED MAINNET_USDC_MINT SOLANA_USDC_MINT OFFRAMP_FEE_BPS
TREASURY_FUND_ENABLED CCTP_ENABLED TREASURY_PRIVATE_KEY_BASE64 CCTP_BASE_TREASURY_PRIVATE_KEY BASE_RPC_URL
APNS_KEY DB_PASS AWS_CREDENTIALS PRIVATE_KEY_PEM SENTRY_DSN ACMEPAY_SIGNING_KEY ACMEPAY_API_KEY_FILE
ACME_PAY_API_KEY API_KEY API_BASE_URL SOMETHING_NEW log_level"
INSETTINGS="$CLOSED ACMEPAY_API_KEY ACMEPAY_WEBHOOK_SECRET_HASH ACMESMS_ACCOUNT_SID GITHUB_RELEASE_TOKEN BACK_OFFICE_ADMIN_TOKEN"
INVENDORS="$CLOSED ACMEPAY_API_BASE_URL LOG_LEVEL VENDORS_LIVE SOLANA_CLUSTER"
many() { jq -nc --arg names "$1" '[$names | splits("\\s+") | {(.): "x"}] | add'; }
# unnamed <names>: those the last refusal of a schema does not name
unnamed() { for name in $1; do grep -q -E "(^|[^A-Za-z_])$name([^A-Za-z_]|$)" "$TMP/err" || echo "$name"; done | xargs; }
is "L2 the card refuses each of them as a setting" "$(form "{\"settings\": $(many "$INSETTINGS")}") $(unnamed "$INSETTINGS")" "refused "
is "L2 and as a credential" "$(form "{\"vendors\": {\"x\": {\"services\": [\"auth\"], \"credentials\": $(many "$INVENDORS")}}}") $(unnamed "$INVENDORS")" "refused "
schema() { if helm template ping "$CHART" -f "$CI" -f - <<<"$1" >/dev/null 2>"$TMP/err"; then echo taken; elif grep -q "don't meet the specifications of the schema" "$TMP/err"; then echo refused; else cat "$TMP/err"; fi; }
is "L2 so does the schema of the values" "$(schema "{\"settings\": $(many "$INSETTINGS")}") $(unnamed "$INSETTINGS")" "refused "
is "L2 for credentials too" "$(schema "{\"vendors\": {\"x\": {\"services\": [\"auth\"], \"credentials\": $(many "$INVENDORS")}}}") $(unnamed "$INVENDORS")" "refused "
is "L2 and the helper behind it, name by name" "$(for name in $INSETTINGS; do [ "$(helper "{\"settings\": {\"$name\": \"x\"}}")" = "bp-ping: settings.$name is not a setting of this chart (products/ping/README.md, Settings)" ] || echo "$name"; done | xargs)" ""
is "L2 for credentials too, also in an entry that is off" "$(for name in $INVENDORS; do [ "$(helper "{\"vendors\": {\"x\": {\"services\": [\"auth\"], \"credentials\": {\"$name\": \"x\"}}}}")" = "bp-ping: vendors.x.credentials.$name is not a credential of this chart (products/ping/README.md, Outside providers and hosts)" ] || echo "$name"; done | xargs)" ""
is "L2 and a service that uses no provider" "$(helper '{"vendors": {"x": {"services": ["back-office"], "hosts": ["a.example"]}}}')" "bp-ping: vendors.x.services: back-office is no service that uses a provider"
# The plain variables of a service: the same names, none of which an installation may give there, in
# the schema and in the helper behind it, for one service and for all.
INENV=$(for name in $INSETTINGS LOG_LEVEL VENDORS_LIVE VENDORS_LIVE_FILE SOLANA_CLUSTER ACMEPAY_API_BASE_URL; do case $name in HOME | NODE_ENV) ;; *) echo "$name" ;; esac; done | xargs)
for at in '"services": {"offramp": {"env": @}}' '"serviceDefaults": {"env": @}'; do
  is "L4 the schema refuses each of them in ${at%%: \{\"env*}" "$(schema "{${at/@/$(many "$INENV")}}") $(unnamed "$INENV")" "refused "
  is "L4 so does the helper, name by name" "$(for name in $INENV; do helm template ping "$CHART" -f "$CI" --skip-schema-validation --show-only templates/workloads.yaml -f - <<<"{${at/@/{\"$name\": \"x\"\}}}" >/dev/null 2>"$TMP/err"; grep -q -E "bp-ping: services\.[a-z-]+\.env\.$name is not a setting of this chart" "$TMP/err" || echo "$name"; done | xargs)" ""
done
# What is on the lists: every name with a value it takes, in all three.
TAKEN='{"settings": {"LOG_LEVEL": "debug", "TRUSTED_PROXY_HOPS": "0", "VENDORS_LIVE": "true", "SOLANA_CLUSTER": "mainnet-beta", "SOLANA_RPC_URL": "https://a.example", "DEVNET_SOLANA_RPC_URL": "https://b.example", "MAINNET_SOLANA_RPC_URL": "https://c.example", "OFFRAMP_TREASURY_USDC_ADDRESS": "ExampLeTreasuryAddress1111111111111111111111", "MIN_APP_BUILD_IOS": "364", "MIN_APP_BUILD_ANDROID": "25", "ACMEPAY_API_BASE_URL": "https://pay.example"}, "testPhones": {"enabled": false}}'
is "L3 the example holds every setting of the list" "$(jq -r '.settings | keys - ["ACMEPAY_API_BASE_URL"] | sort | join(" ")' <<<"$TAKEN")" "$(jq -r '.settings // {} | keys | sort | join(" ")' "$TMP/names.json")"
is "L3 card, schema and helper take it" "$(form "$TAKEN") $(schema "$(jq -c '.vendors = {"acme-node": {enabled: false}} | .services = {offramp: {enabled: false}}' <<<"$TAKEN")") $(helper "$TAKEN")" "taken taken taken"
KINDS=$(jq -r '.credential // ""' "$TMP/names.json" | grep -o '(ACCESS_TOKEN[^)]*)' | tr -d '()' | tr '|' '\n' | sed 's/^/ACMEPAY_/')
KEYS=$(echo "$KINDS SOLANA_RPC_URL DEVNET_SOLANA_RPC_URL MAINNET_SOLANA_RPC_URL BACK_OFFICE_ADMIN_TOKEN GITHUB_RELEASE_TOKEN" | xargs)
ENTRY="{\"vendors\": {\"x\": {\"enabled\": true, \"services\": [\"fx\"], \"hosts\": [\"a.example\", \"ACMEPAY_API_BASE_URL\"], \"credentials\": $(many "$KEYS")}}}"
is "L3 and every credential of theirs" "$(echo "$KEYS" | wc -w) $(form "$ENTRY") $(helper "$ENTRY")" "22 taken taken"
# The values. One setting a line; none of these may come through, and no refusal repeats a value.
is "L4 values that none of the three takes" "$(while IFS='=' read -r name text; do
  order=$(jq -nc --arg n "$name" --arg v "$(printf '%b' "$text")" '{settings: {($n): $v}}')
  form=$(form "$order"); schema=$(schema "$order"); helper=$(helper "$order")
  if [ "$form $schema" != "refused refused" ] || [ "$helper" = taken ] || grep -q 'S3CRET' <<<"$helper"; then echo "$name=$text: $form, $schema, $helper"; fi
done <<'LINES'
LOG_LEVEL=trace
LOG_LEVEL=info\nNODE_ENV: development
TRUSTED_PROXY_HOPS=1
TRUSTED_PROXY_HOPS=2
VENDORS_LIVE= true
VENDORS_LIVE=TRUE
VENDORS_LIVE=yes
SOLANA_CLUSTER=testnet
SOLANA_CLUSTER= mainnet-beta
SOLANA_RPC_URL=http://solana.example.com
SOLANA_RPC_URL=https://user:S3CRET@solana.example.com
SOLANA_RPC_URL=https://solana.example.com/v2/S3CRET
MAINNET_SOLANA_RPC_URL=https://solana.example.com?api-key=S3CRET
DEVNET_SOLANA_RPC_URL=https://solana.example.com:8443
ACMEPAY_API_BASE_URL=https://user:S3CRET@pay.example.com
ACMEPAY_API_BASE_URL=https://pay.example.com\nx
ACMEPAY_API_BASE_URL=https://10.0.0.1
OFFRAMP_TREASURY_USDC_ADDRESS=0xS3CRET
MIN_APP_BUILD_IOS=0364
MIN_APP_BUILD_ANDROID=adhoc-S3CRET
LINES
)" ""
# asks <host>: card, schema and helper about it, as the address of a node, of a provider, and as a host
asks() {
  local order
  for order in "{\"settings\": {\"MAINNET_SOLANA_RPC_URL\": \"https://$1\"}}" "{\"settings\": {\"ACMEPAY_API_BASE_URL\": \"https://$1\"}}" "{\"vendors\": {\"x\": {\"services\": [\"fx\"], \"hosts\": [\"$1\"]}}}"; do
    echo "$(form "$order") $(schema "$order") $(helper "$order")"
  done | sort -u | tr '\n' '|'
}
INHOST="bp-ping: settings.ACMEPAY_API_BASE_URL is a host inside the cluster|refused refused bp-ping: settings.MAINNET_SOLANA_RPC_URL is a host inside the cluster|refused refused bp-ping: vendors.x.hosts:"
for host in ping-ledger.default.svc openbao.openbao.svc.cluster.local metadata.google.internal wallet.localhost kubernetes.default openbao.openbao keycloak.keycloak; do
  is "L5 none of the three takes $host" "$(asks "$host")" "refused refused $INHOST $host lies inside the cluster|"
done
is "L5 nor a namespace by a name no domain ends with" "$(asks dns.kube-system | grep -c taken) $(asks a.team1 | grep -c taken)" "1 1"
for host in svc.example.com api.internal.example.com default.example keycloak.example.org; do
  is "L5 all three take $host" "$(asks "$host")" "taken taken taken|"
done
is "L4 a user in an address is named as what it is" "$(helper '{"settings": {"SOLANA_RPC_URL": "https://user@solana.example.com"}}')" "bp-ping: settings.SOLANA_RPC_URL holds a user or a password: every pod can read the settings"

echo "T  the text of an order is no template, also where no schema stands before it"
GROUP='{{$x:=set(.Values.global)("imageRegistry")("other.example")}}{{$y:=set(.Values.vendorStore)("path")("mounted/data/other/shared/user-%s/e1")}}staff'
jq -n --arg group "$GROUP" '{gate: {allowedGroups: [$group]}}' >"$TMP/order-text.json"
render plain -f "$CI" --api-versions cilium.io/v2; render text -f "$CI" -f "$TMP/order-text.json" --api-versions cilium.io/v2 --skip-schema-validation
is "T1 it stands where it belongs, as written" "$(j text 'one("Deployment"; "ping-gate").spec.template.spec.containers[0].args[] | select(startswith("--allowed-group=")) | ltrimstr("--allowed-group=")')" "$GROUP"
REST='[.[] | select(.kind != "Deployment" or .metadata.name != "ping-gate")]'
is "T2 and changes nothing else of the release" "$(diff <(j text "$REST") <(j plain "$REST") >/dev/null && echo same)" same
is "T3 only the chart's own values go through tpl" "$(grep -hoE 'tpl [^ )]+' "$CHART"/templates/*.tpl "$CHART"/templates/*.yaml | sort | tr '\n' '|')" 'tpl $value|tpl $values.vendorStore.path|'

echo "S  the sign-in"
is "S1 the test phones reach the sign-in service alone" "$(j on '[of("Deployment") | .metadata.name + " " + (.spec.template.spec.containers[].env[]? | select(.name | test("TEST_PHONES")) | .name + "=" + .value)] | join("|")')" \
  "ping-auth OTP_TEST_PHONES=+447700900000,+447700900001|ping-auth ALLOW_TEST_PHONES_IN_PROD=true"
is "S2 the services run in production, on the test network too" "$(j on 'one("ConfigMap"; "ping-settings").data.NODE_ENV') $(j min 'one("ConfigMap"; "ping-settings").data.NODE_ENV')" "production production"

echo "E  refusals"
refused() {  # refused <message> <helm flags>: the ci render with these flags fails with <message>
  local msg=$1; shift
  if helm template ping "$CHART" -f "$CI" "$@" >/dev/null 2>"$TMP/err"; then echo "  FAIL  E  passed with $*"; FAIL=1
  elif grep -q -F -- "$msg" "$TMP/err"; then echo "  PASS  E  refused: $msg"
  else echo "  FAIL  E  $* does not name '$msg': $(head -c 400 "$TMP/err")"; FAIL=1; fi
}
refused "bindings.usersvc is missing or not a map" --set bindings.usersvc=null
refused "the Blueprint requires no alias extra" --set bindings.extra.capability=postgres
refused 'is "postgres/v2", want postgres/v1' --set bindings.ledger.contract=v2
refused "is not mounted/data/default/shared/binding-ledger/e<N>" --set bindings.ledger.path=mounted/data/other/shared/binding-ledger/e1
refused "is not mounted/data/default/shared/binding-ledger/e<N>, or binding-ping-ledger in its place" --set bindings.ledger.path=mounted/data/default/shared/binding-other-ledger/e1
refused "is not mounted/data/default/shared/binding-ledger/e<N>" --set bindings.ledger.path=mounted/data/default/shared/binding-ping-transfer/e1
render own -f "$CI" --set bindings.ledger.path=mounted/data/default/shared/binding-ping-ledger/e1 --set bindings.offramp.path=mounted/data/default/shared/binding-ping-offramp/e1 --set bindings.transfer.path=mounted/data/default/shared/binding-ping-transfer/e1 --set bindings.usersvc.path=mounted/data/default/shared/binding-ping-usersvc/e1
is "C5 products that share a namespace put the name of the release before the alias" "$(j own '[of("SecretProviderClass") | select(.metadata.name | startswith("ping-binding-")) | [files[] | .[1]] | unique | .[]] | names')" \
  "mounted/data/default/shared/binding-ping-ledger/e1 mounted/data/default/shared/binding-ping-offramp/e1 mounted/data/default/shared/binding-ping-transfer/e1 mounted/data/default/shared/binding-ping-usersvc/e1"
refused "bindings.offramp is missing or not a map" --set bindings.offramp=null
refused "is not mounted/data/default/shared/binding-offramp/e<N>" --set bindings.offramp.path=mounted/data/other/shared/binding-offramp/e1
refused 'want /bindings/ledger' --set bindings.ledger.mountPath=/etc
refused "services.fx.image has no tag or no digest" --set services.fx.image.digest=
refused "services.fx.image has no tag or no digest" --set services.fx.image.tag=
refused "services.fx.rollingUpdate: with maxSurge and maxUnavailable at 0" --set services.fx.rollingUpdate.maxSurge=0
refused "global.imageRegistry is empty, but needed for secretsBirth.enabled, functionTest.enabled, services.back-office.enabled, jobs.items.cctp-rebalance.enabled, jobs.items.grid-scan.enabled, jobs.items.receive-scan.enabled, jobs.items.treasury-check.enabled:" --set global.imageRegistry=
for v in secretsBirth.enabled functionTest.enabled services.back-office.enabled jobs.items.grid-scan.enabled; do
  is "E  $v alone, nothing bound, asks for the registry" "$(helm template ping "$CHART" --set "$v=true" 2>&1 >/dev/null | grep -c -F "global.imageRegistry is empty, but needed for $v:")" 1
done
refused "meet the specifications of the schema" --set networkPolicy.testTarget=https://db-rw
refused "functionTest.enabled, networkPolicy.testTarget, services.back-office.enabled" --set networkPolicy.testTarget=db-rw:5432 --set global.imageRegistry=
refused "is not an entry of services" --set-json 'routes.api=[{"path":"/x","service":"nobody"}]'
refused "SOLANA_RPC_URL of claim is both a plain value and a credential" --set settings.SOLANA_RPC_URL=https://solana.example.com
refused "vendors.acme-webhook: notify has another credential ACMESMS_AUTH_TOKEN already" --set vendors.acme-webhook.credentials.ACMESMS_AUTH_TOKEN=ping-x
refused "meet the specifications of the schema" --set-json 'vendors.acme-list.hosts=[]'
refused "is not an entry of generatedSecrets" --set services.fx.secrets.INTERNAL_SERVICE_SECRET=nothing
MAIN=(--set-string settings.SOLANA_CLUSTER=mainnet-beta,settings.MIN_APP_BUILD_IOS=364,settings.MIN_APP_BUILD_ANDROID=25)
refused "real money would be paid for test money" --set-string settings.VENDORS_LIVE=true
refused "cannot go with settings.VENDORS_LIVE or the main network" "${MAIN[@]}"
refused "cannot go with settings.VENDORS_LIVE or the main network" "${MAIN[@]}" --set-string settings.VENDORS_LIVE=true
# What settings and testPhones refuse finds no second way in: each case at the schema and, without it, in
# the templates. A refusal names the variable and never repeats its value.
closed() {  # closed <where the name stands> <value> <message of the templates> <helm flags>
  refused "meet the specifications of the schema" "${@:4}" --set-string "$1=$2"
  if grep -q -F -- "$2" "$TMP/err"; then echo "  FAIL  E  the refusal repeats the value of $1"; FAIL=1; fi
  refused "$3" --skip-schema-validation "${@:4}" --set-string "$1=$2"
  if grep -q -F -- "$2" "$TMP/err"; then echo "  FAIL  E  the refusal repeats the value of $1"; FAIL=1; fi
}
MAIN+=(--set testPhones.enabled=false)
REAL=("${MAIN[@]}" --set-string settings.VENDORS_LIVE=true --set services.offramp.enabled=false)
for live in true false; do
  refused "services.offramp.enabled cannot go with settings.SOLANA_CLUSTER mainnet-beta" "${MAIN[@]}" --set-string "settings.VENDORS_LIVE=$live"
done
render real -f "$CI" "${REAL[@]}"
# needs <message> <helm flags>: what these flags take away or open is refused when the money is real, and
# taken on the test network.
needs() {
  local msg=$1; shift
  refused "$msg" "${MAIN[@]}" --set services.offramp.enabled=false "$@"
  refused "$msg" "${REAL[@]}" "$@"
  refused "$msg" "${REAL[@]}" --skip-schema-validation --set bindings=null "$@"
  ok "E  on the test network this is taken: ${*: -1}" helm template ping "$CHART" -f "$CI" "$@" --output-dir "$TMP/taken"
}
RULES="so the money is real: without the"
needs "networkPolicy.enabled is off, and settings.SOLANA_CLUSTER is mainnet-beta, $RULES network rules" --set networkPolicy.enabled=false
needs "networkPolicy.enabled is off" --set networkPolicy.enabled=null
needs "networkPolicy.denyOthers is off, and settings.SOLANA_CLUSTER is mainnet-beta, $RULES refusal of all other traffic" --set networkPolicy.denyOthers=false
needs "networkPolicy.denyOthers is off" --set networkPolicy.denyOthers=null
for wide in world all ingress,world ingress,cluster; do
  needs "networkPolicy.gatewayEntities names more than ingress" --set "networkPolicy.gatewayEntities={$wide}"
done
for wide in '{"ipBlock":{"cidr":"0.0.0.0/0"}}' '{"namespaceSelector":{}}' '{"podSelector":{}}' '{"namespaceSelector":{"matchLabels":{"team":"stores"}}}' \
  '{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"stores"}}},{"ipBlock":{"cidr":"0.0.0.0/0"}}' \
  '{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"stores"}},"ipBlock":{"cidr":"0.0.0.0/0"}}'; do
  needs "is not one namespace, named by the label kubernetes.io/metadata.name" --set-json "networkPolicy.stores=[$wide]"
done
ok "E  with real money one namespace is taken as a store" helm template ping "$CHART" -f "$CI" "${REAL[@]}" --output-dir "$TMP/taken" \
  --set-json 'networkPolicy.stores=[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"stores"}},"podSelector":{"matchLabels":{"app":"db"}}}]'
needs "services.compliance is off or has no pod, and settings.SOLANA_CLUSTER is mainnet-beta, so the money is real: nothing would check the persons" --set services.compliance.enabled=false
needs "services.compliance is off or has no pod" --set services.compliance.replicas=0
refused "services.compliance is off or has no pod" "${REAL[@]}" --set serviceDefaults.enabled=false
refused '"compliance" is not an entry of services' "${REAL[@]}" --set services.compliance=null
needs "no entry of vendors that is on opens a host for compliance" --set vendors.acme-list.enabled=false
needs "no entry of vendors that is on opens a host for compliance" --set 'vendors.acme-list.services={config}'
needs "services.compliance.secrets has no COMPLIANCE_SERVICE_TOKEN" --set services.compliance.secrets.COMPLIANCE_SERVICE_TOKEN=null
# The payout service is refused there anyway. Its check stands for the day that refusal goes.
for name in claim wallet offramp; do
  on=()
  if [ "$name" = offramp ]; then on=(--set services.offramp.enabled=true); fi
  needs_on=("${on[@]}" --set "services.$name.calls={auth,notify}")
  refused "services.$name.calls does not name compliance, and settings.SOLANA_CLUSTER is mainnet-beta" "${REAL[@]}" "${needs_on[@]}"
  refused "services.$name.calls does not name compliance" "${MAIN[@]}" --set services.offramp.enabled=false "${needs_on[@]}"
  ok "E  on the test network $name may go without" helm template ping "$CHART" -f "$CI" "${needs_on[@]}" --output-dir "$TMP/taken"
  for token in null sign-seed-a; do
    refused "services.$name.secrets has not the COMPLIANCE_SERVICE_TOKEN of services.compliance" "${REAL[@]}" "${on[@]}" --set "services.$name.secrets.COMPLIANCE_SERVICE_TOKEN=$token"
  done
done
ok "E  a service that is off pays nobody, so it names nobody" helm template ping "$CHART" -f "$CI" "${REAL[@]}" --set services.claim.enabled=false --set 'services.claim.calls={notify}' --output-dir "$TMP/taken"
# The list of the services takes no unknown name, on either network, bound or not.
is "E  the list of the services is the seventeen of the values" "$(jq -c .programs "$TMP/names.json")" "$(value '.services | keys | tostring')"
OTHER=$(value '.services.fx | .image += {tag: "0.0.0-test", digest: "sha256:0000000000000000000000000000000000000000000000000000000000000000"} | tojson')
for name in miner fx2 Claim; do
  refused "meet the specifications of the schema" --set-json "services.$name=$OTHER"
  for where in "${MAIN[*]}" "--set bindings=null" "--set services.$name.enabled=false"; do
    # shellcheck disable=SC2086  # each word is a flag of its own
    refused "services.$name is not a service of Ping: the chart takes auth, back-office, claim," --skip-schema-validation --set-json "services.$name=$OTHER" $where
  done
done
closed services.offramp.env.VENDORS_LIVE yes-live "services.offramp.env.VENDORS_LIVE is not a setting of this chart" "${MAIN[@]}"
closed services.offramp.env.VENDORS_LIVE_FILE /tmp/live "services.offramp.env.VENDORS_LIVE_FILE is not a setting of this chart" "${MAIN[@]}"
closed serviceDefaults.env.VENDORS_LIVE yes-live ".env.VENDORS_LIVE is not a setting of this chart" "${MAIN[@]}"
closed services.auth.env.OTP_TEST_PHONES +447700900123 "services.auth.env.OTP_TEST_PHONES is not a setting of this chart" "${REAL[@]}"
closed services.auth.env.ALLOW_TEST_PHONES_IN_PROD yes-allow "services.auth.env.ALLOW_TEST_PHONES_IN_PROD is not a setting of this chart" "${REAL[@]}"
closed services.auth.env.AUTH_TEST_BYPASS_SECRET not-a-secret "services.auth.env.AUTH_TEST_BYPASS_SECRET is not a setting of this chart" "${REAL[@]}"
closed services.auth.secrets.AUTH_TEST_BYPASS_SECRET internal "services.auth.secrets.AUTH_TEST_BYPASS_SECRET is not a credential of this chart" "${REAL[@]}"
closed services.auth.env.NODE_ENV development "services.auth.env.NODE_ENV has a value that this chart does not take" "${REAL[@]}"
closed serviceDefaults.env.VENDORS_ALLOW_INVENTED_DEMO yes-allow ".env.VENDORS_ALLOW_INVENTED_DEMO is not a setting of this chart" "${REAL[@]}"
closed services.claim.env.CLAIM_ALLOW_UNFUNDED_DEMO yes-allow "services.claim.env.CLAIM_ALLOW_UNFUNDED_DEMO is not a setting of this chart" "${REAL[@]}"
closed services.compliance.env.OFAC_SDN_XML_URL https://list.example "services.compliance.env.OFAC_SDN_XML_URL is not a setting of this chart" "${REAL[@]}"
closed services.wallet.env.ACMEPAY_API_KEY not-a-key "services.wallet.env.ACMEPAY_API_KEY is not a setting of this chart"
closed services.wallet.env.TREASURY_PRIVATE_KEY_BASE64 not-a-key "services.wallet.env.TREASURY_PRIVATE_KEY_BASE64 is not a setting of this chart"
# an address can carry a user, a password or a key in its path
for value in https://user:word@app.example https://app.example/not-a-key https://app.example 'x{{ .Release.Name }}'; do
  closed services.web-claim.env.PUBLIC_ORIGIN "$value" "services.web-claim.env.PUBLIC_ORIGIN has a value that this chart does not take"
done
closed services.web-claim.env.APP_ORIGIN https://app.example "services.web-claim.env.APP_ORIGIN has a value that this chart does not take"
closed services.web-claim.env.SITE_ORIGIN https://app.example "services.web-claim.env.SITE_ORIGIN has a value that this chart does not take"
refused "meet the specifications of the schema" --set services.web-claim.env.IOS_BUILD=not-a-build
refused "services.web-claim.env.IOS_BUILD has a value that this chart does not take" --skip-schema-validation --set services.web-claim.env.IOS_BUILD=not-a-build
render builds -f "$CI" --set "services.web-claim.env.IOS_BUILD=adhoc-1/a.ipa@sha256:$(printf 'a%.0s' {1..64})"
refused "offramp has no OFFRAMP_TREASURY_USDC_ADDRESS: neither settings nor an entry of vendors gives it" --set settings.OFFRAMP_TREASURY_USDC_ADDRESS=
refused "hosts: ping.acme.example.com stands for more than one entry point" --set 'hosts.backOffice={ping.acme.example.com}'
refused "hosts: ping.acme.example.com stands for more than one entry point" --set 'hosts.site={ping.acme.example.com}'
is "E  the host of a back office that is off competes with none" "$(helm template ping "$CHART" -f "$CI" --set services.back-office.enabled=false --set 'hosts.backOffice={ping.acme.example.com}' 2>&1 >/dev/null || echo refused)" ""
refused "testPhones.enabled needs testPhones.numbers" --set-json 'testPhones.numbers=[]'
# An empty group list would admit every user of the realm: empty, missing, or a name that is none.
refused "gate.allowedGroups is empty" --set-json 'gate.allowedGroups=[]'
refused "gate.allowedGroups is empty" --set gate.allowedGroups=null
refused ".Values.gate" --set gate=null
refused 'global.openbaoListenerStage "other"' --set global.openbaoListenerStage=other
refused "services.back-office.enabled is on without gate.realm:" --set gate.realm=
refused "services.back-office.enabled is on without gate.issuerURL:" --set gate.issuerURL=
refused "services.back-office.enabled is on without gate.realm and gate.issuerURL:" --set gate.realm= --set gate.issuerURL=
refused "is not https://<host>/realms/acme" --set gate.issuerURL=http://auth.example.com/realms/acme
refused "is not https://<host>/realms/acme" --set gate.issuerURL=https://auth.example.com/realms/other
refused "gateway.parentRefs is empty: name the Gateway that serves ping-office.acme.example.com" --set-json 'gateway.parentRefs=[]' --set-json 'openova.endpoints=[{"name": "back-office", "hostname": "ping-office.acme.example.com"}]'
refused "gateway.parentRefs is empty: name the Gateway that serves ping-api.acme.example.com" --set-json 'gateway.parentRefs=[]' --set services.back-office.enabled=false
# A host whose encrypted listener the chart cannot know: another domain, a name too deep or too short,
# the staff's host, and any host while the platform names none.
OUTSIDE="does not lie directly under the domain of the Organization (acme.example.com)"
refused "pay.example.org $OUTSIDE" --set 'hosts.app={pay.example.org}'
refused "a.shop.acme.example.com $OUTSIDE" --set 'hosts.site={shop.acme.example.com,a.shop.acme.example.com}'
refused "acme.example.com $OUTSIDE" --set 'hosts.site={acme.example.com}'
refused "staff.other.example.com $OUTSIDE" --set 'hosts.backOffice={staff.other.example.com}'
refused "does not lie directly under the domain of the Organization (none given)" --set-json 'openova.endpoints=[]' --set 'hosts.app={ping.acme.example.com}'
refused "which is not enabled" --set services.wallet.enabled=false
refused "vendors.acme-node.credentials.SOLANA_RPC_URL is an address no rule can read" --set-json 'vendors.acme-node.hosts=[]'
refused "vendors.acme-node.credentials.SOLANA_RPC_URL is an address no rule can read" --set 'vendors.acme-node.hosts={ACMEPAY_API_BASE_URL}'
NODES="claim gamification offramp wallet"
for s in $NODES; do
  others=$(echo "$NODES" | tr ' ' '\n' | grep -v "^$s$" | paste -sd,)
  refused "$s has no SOLANA_RPC_URL: neither settings nor an entry of vendors gives it" --set "vendors.acme-node.services={$others}"
done
for s in earn-vault wallet; do
  refused "$s has no DEVNET_SOLANA_RPC_URL: neither settings nor an entry of vendors gives it" --set 'vendors.acme-key.enabled=true,vendors.acme-key.services={fx},vendors.acme-key.hosts={node.example.com},vendors.acme-key.credentials.DEVNET_SOLANA_RPC_URL=ping-x' --set "services.$([ $s = wallet ] && echo earn-vault || echo wallet).requiredSettings=null"
done
refused "settings.ACMEPAY_API_BASE_URL is empty, so the host offramp calls is not known" --set settings.ACMEPAY_API_BASE_URL=
refused "is not mounted/data/default/shared/binding-ledger/e<N>" --set bindings.ledger.path=mounted/data/default/shared/binding-ledger/e1/../../../other
for v in "services.auth.image.tag=latest" "services.auth.image.digest=sha256:0" "services.auth.image.repository=ping" "global.imageRegistry=https://registry.example.com" "services.auth.replica=1" "services.auth.type=NodePort" "services.auth.resources.limits=null" "services.auth.strategy=OnDelete" "services.auth.rollingUpdate.maxSurge=25%" "services.auth.runAsUser=0" "cache.install=true" "cache.instance=redis://cache:6379" "cache.instance=cache.data" "cache.instance=$(printf 'c%.0s' {1..46})" "cache.authInstance=Ping-auth" "generatedSecrets.cache-password.epoch=1" "generatedSecrets.jwt.length=16" "services.fx.internet[0]=api.example.com" \
  "gate.clientId=ping" "gate.allowedGroups[0]=" "gate.allowedGroups[0]= " "vendors.acme-off.hosts[0]=*.example.com" "vendors.acme-off.services=null" "vendors.acme-list.hosts=null" "vendors.acme-off.credentials.ACMEOFF_API_KEY=" \
  "vendors.acme-off.credentials.ACMEOFF_API_KEY=mounted/data/x" "vendors.acme-off.apiKey=x" "vendors.acme-off.services[0]=nobody" "vendors.acme-off.services[0]=back-office" "vendors.acme-off.hosts[0]=CLAIM_URL" "vendors.acme-off.hosts[0]=10.0.0.1" \
  "gate.allowedGroups[0]=staff\,everybody" "hosts.app[0]=*.example.com" "hosts.app[0]=Ping.example.com" "hosts.app[0]=10.0.0.1" "hosts.backOffice={a.example.com,b.example.com}" "solana.networks.devnet.X=y"; do
  ok "E  the schema refuses $v" test "$(helm template ping "$CHART" -f "$CI" --set "$v" >/dev/null 2>"$TMP/err" && echo passed || grep -c -E "don't meet the specifications of the schema" "$TMP/err")" = 1
done

# What lies inside stays inside: each of these fails when a public route names it.
INSIDE="back-office compliance config earn-vault ledger token"
is "E  the services without a public path" "$(value '[.services | to_entries[] | select(.value.internalOnly) | .key] | sort | join(" ")')" "$INSIDE"
for s in $INSIDE; do
  refused "routes.api sends /x to $s, which has no public route" --set-json "routes.api=[{\"path\":\"/x\",\"service\":\"$s\"}]"
done

# The test phones: values that did not pass the form are held to the same numbers.
SHORT='"+968" "+12025550123" "+447700900" "+4477009001" "+44770090012" "+4477009001234"'
for number in $SHORT; do
  refused "testPhones" --set-json "testPhones.numbers=[$number]"
done
ELEVEN=$(jq -nc '[range(100; 111) | "+447700900\(.)"]')
refused "testPhones" --set-json "testPhones.numbers=$ELEVEN"

echo "X  payments for other products"
cat >"$TMP/shops.yaml" <<'EOF'
merchant:
  enabled: true
  image: {repository: ghcr.io/openova-io/openova/ping-merchant-service, tag: 0.0.0-test, digest: "sha256:0000000000000000000000000000000000000000000000000000000000000000"}
  host: ping-pay.acme.example.com
  database:
    ownerPath: mounted/data/default/shared/binding-pay/e1
    servicePath: mounted/data/default/shared/binding-pay-service/e2
    serviceRole: pay_service_0a1b2c3d
  shops:
    acme-books:
      enabled: true
      name: Acme Books
      contact: help@books.example.com
      wallet: "11111111111111111111111111111111"
      walletSince: "2026-12-24T00:00:00Z"
      returnDomains: [books.example.com]
      eventUrl: https://books.example.com/hooks/ping
      methods: [ping]
      maxPaymentMinor: {USD: 10000}
    acme-films:
      enabled: false
      name: Acme Films
      contact: https://films.example.com/help
      wallet: "11111111111111111111111111111112"
      walletSince: "2026-12-24T00:00:00Z"
      returnDomains: [films.example.com]
      eventUrl: https://films.example.com
      methods: [ping]
      maxPaymentMinor: {USD: 2000, GRID: 500000}
      requestsPerSecond: 5
      eventKeyEpoch: 3
wallet:
  merchants:
    acme-books: {name: Acme Books, wallets: ["11111111111111111111111111111111"], coins: [USDC]}
    acme-films: {name: Acme Films, wallets: ["11111111111111111111111111111112"], coins: [USDC, GRID]}
EOF
# The node of ci/render-values.yaml is a credential, which this program does not take.
PAY=(-f "$CI" -f "$TMP/shops.yaml" --set vendors.acme-node.enabled=false --api-versions cilium.io/v2)
render pay "${PAY[@]}"
render nopay -f "$CI" --set vendors.acme-node.enabled=false --api-versions cilium.io/v2
is "X1 off, nothing of it" "$(grep -c -i merchant "$TMP/on.yaml" || true)" 0
OWN='(.metadata.name | test("^ping-(merchant|route-pay|wallet-merchants)"))' BORN='(.metadata.name | test("^ping-secrets-birth-[0-9a-f]"))'
is "X2 its objects" "$(j pay "[.[] | select($OWN) | .kind + \"/\" + .metadata.name] | names" | tr ' ' '\n')" "CiliumNetworkPolicy/ping-merchant-gateway
CiliumNetworkPolicy/ping-merchant-internal-deny
CiliumNetworkPolicy/ping-merchant-internet
ConfigMap/ping-merchant
ConfigMap/ping-wallet-merchants
Deployment/ping-merchant
HTTPRoute/ping-route-pay
NetworkPolicy/ping-merchant-internal
PodDisruptionBudget/ping-merchant
SecretProviderClass/ping-merchant
SecretProviderClass/ping-merchant-login
SecretProviderClass/ping-merchant-owner
Service/ping-merchant
Service/ping-merchant-internal
ServiceAccount/ping-merchant"
WALLET='((.metadata.name == "ping-wallet" and (.kind == "Deployment" or .kind == "NetworkPolicy")) or .metadata.name == "ping-cluster-keys")'
is "X2 it changes nothing else of Ping but the birth Job, wallet, its pod and who may call it, and who asks the API of the cluster" "$(j pay "[.[] | select(($OWN or $BORN or $WALLET) | not)] | tostring" | sha256sum)" "$(j nopay "[.[] | select(($BORN or $WALLET) | not)] | tostring" | sha256sum)"
safe pay
is "X2 it runs as an identity of its own, for which its values are born" "$(j pay 'one("Deployment"; "ping-merchant").spec.template.spec.serviceAccountName')" ping-merchant
is "X3 the owner of the database is mounted where the tables are made, and not where the program runs" "$(j pay 'one("Deployment"; "ping-merchant").spec.template.spec | [(.initContainers[], .containers[]) | .name + " " + (.args | join(" ")) + ": " + ([.volumeMounts[].name] | unique | join(","))] | join("; ")')" "migrate migrate: list,owner; merchant serve: cluster,list,merchant,service,wallet-token"
is "X3 the program enters the first database with the second login" "$(j pay '[of("SecretProviderClass") | select(.metadata.name | test("merchant-")) | .metadata.name + ": " + ([files[] | select(.[0] == .[2]) | .[0] + "=" + (.[1] | ltrimstr("mounted/data/default/shared/"))] | join(" "))] | sort | .[]')" "ping-merchant-login: host=binding-pay/e1 port=binding-pay/e1 database=binding-pay/e1 username=binding-pay-service/e2 password=binding-pay-service/e2 sslmode=binding-pay/e1 ca.crt=binding-pay/e1
ping-merchant-owner: host=binding-pay/e1 port=binding-pay/e1 database=binding-pay/e1 username=binding-pay/e1 password=binding-pay/e1 sslmode=binding-pay/e1 ca.crt=binding-pay/e1"
is "X4 its credentials: the ids for it alone, two of each shop where the shop can mount them" "$(j pay '[of("SecretProviderClass") | select(.metadata.name == "ping-merchant") | files[] | .[0] + " " + .[1] + " " + .[2]] | .[]')" "merchant-ids mounted/data/default/sa/ping-merchant/ping-merchant-ids/e1 password
shop-acme-books-token mounted/data/default/shared/ping-shop-acme-books-token/e1 password
shop-acme-books-events mounted/data/default/shared/ping-shop-acme-books-events/e1 password
shop-acme-films-token mounted/data/default/shared/ping-shop-acme-films-token/e1 password
shop-acme-films-events mounted/data/default/shared/ping-shop-acme-films-events/e3 password"
is "X4 the birth Job makes exactly these, 48 letters and digits each, which are base64 of 36 bytes" "$(grep -o 'default/[^ ]*/ping-\(merchant\|shop\)[^ ]* [0-9]* 0 - self' "$TMP/pay.yaml" | sort)" "$(j pay '[of("SecretProviderClass") | select(.metadata.name == "ping-merchant") | files[][1] | ltrimstr("mounted/data/") + " 48 0 - self"] | .[]' | sort)"
is "X4 the program finds each in the folder of its shop" "$(j pay '[one("Deployment"; "ping-merchant").spec.template.spec.containers[0].volumeMounts[] | select(.subPath) | .name + " " + .mountPath + " " + .subPath] | .[]')" "merchant /run/merchant/tokens/acme-books/current shop-acme-books-token
merchant /run/merchant/event-keys/acme-books/current shop-acme-books-events
merchant /run/merchant/tokens/acme-films/current shop-acme-films-token
merchant /run/merchant/event-keys/acme-films/current shop-acme-films-events"
is "X5 the list of the shops, whole, without what only the chart reads" "$(j pay 'one("ConfigMap"; "ping-merchant").data["merchants.json"]' | jq -cS .)" "$(yq -o=json '.merchant.shops' "$TMP/shops.yaml" | jq -cS '{merchants: (to_entries | sort_by(.key) | map({id: .key} + (.value | del(.tokenEpoch, .eventKeyEpoch))))}')"
envs() { j pay "[one(\"Deployment\"; \"ping-merchant\").spec.template.spec.$1[0].env[] | .name + \"=\" + .value] | .[]"; }
is "X6 what the tables are made with" "$(envs initContainers)" "MERCHANT_ENVIRONMENT=test
MERCHANT_GENESIS_HASH=EtWTRABZaYq6iMfeYKouRu166VU2xqa1wcaWoxPkrZBG
MERCHANT_LIST_FILE=/etc/merchant/merchants.json
MERCHANT_SERVICE_ROLE=pay_service_0a1b2c3d
POSTGRES_OWNER_BINDING_DIR=/bindings/owner"
is "X6 what the program reads" "$(envs containers)" "MERCHANT_ENVIRONMENT=test
MERCHANT_GENESIS_HASH=EtWTRABZaYq6iMfeYKouRu166VU2xqa1wcaWoxPkrZBG
MERCHANT_LIST_FILE=/etc/merchant/merchants.json
POSTGRES_BINDING_DIR=/bindings/service
MERCHANT_ID_SECRET_FILE=/run/secrets/merchant/merchant-ids
MERCHANT_TOKENS_DIR=/run/merchant/tokens
MERCHANT_EVENT_KEYS_DIR=/run/merchant/event-keys
MERCHANT_NODES_FILE=/etc/merchant/nodes
MERCHANT_MINT_USDC=$(value .solana.networks.devnet.SOLANA_USDC_MINT)
MERCHANT_MINT_GRID=$(value .solana.networks.devnet.IOGRID_TOKEN_MINT)
MERCHANT_CHECKOUT_URL=https://ping-pay.acme.example.com
MERCHANT_APP_URL=https://ping.acme.example.com
MERCHANT_VAULT_PROGRAM=$(value .solana.networks.devnet.EARN_VAULT_PROGRAM_ID)
MERCHANT_VAULT_SHARE_MINT=$(value .solana.networks.devnet.V_USDC_MINT)
MERCHANT_VAULT_ADDRESS=$(value .solana.networks.devnet.EARN_VAULT_PDA)
MERCHANT_WALLET_URL=http://ping-wallet
MERCHANT_WALLET_TOKEN_FILE=/run/wallet/token
MERCHANT_INTERNAL_AUDIENCE=ping-merchant
MERCHANT_INTERNAL_CALLER=system:serviceaccount:default:ping
MERCHANT_CLUSTER_KEYS=https://kubernetes.default.svc/openid/v1/jwks
MERCHANT_CLUSTER_ISSUER=https://kubernetes.default.svc.cluster.local
MERCHANT_CLUSTER_DIR=/var/run/secrets/kubernetes.io/serviceaccount"
is "X6 every path in them is mounted" "$(j pay '[one("Deployment"; "ping-merchant").spec.template.spec | .initContainers[0], .containers[0] | [.volumeMounts[].mountPath] as $m | .env[].value | select(startswith("/")) | . as $p | select(any($m[]; . as $x | $p == $x or ($p | startswith($x + "/")) or ($x | startswith($p + "/"))) | not)] | join(" ")')" ""
is "X6 the node" "$(j pay 'one("ConfigMap"; "ping-merchant").data.nodes')" https://api.devnet.solana.com
is "X7 one public name, on the encrypted listener, to the port for shops" "$(j pay 'one("HTTPRoute"; "ping-route-pay").spec | [.parentRefs, .hostnames, .rules] | tostring') $(j pay 'one("Service"; "ping-merchant").spec | [.type, .ports] | tostring') $(j pay '[one("Deployment"; "ping-merchant").spec.template.spec.containers[0].ports[] | .name + "=" + (.containerPort | tostring)] | join(" ")')" '[[{"name":"cilium-gateway-console","namespace":"kube-system","sectionName":"console-https-acme"}],["ping-pay.acme.example.com"],[{"matches":[{"path":{"type":"PathPrefix","value":"/"}}],"backendRefs":[{"name":"ping-merchant","port":80}]}]] ["ClusterIP",[{"name":"http","port":80,"targetPort":"http","protocol":"TCP"}]] http=8080 internal=8081'
is "X7 the gateway reaches that port alone, and the other one has a Service and rules of its own" "$(j pay 'one("CiliumNetworkPolicy"; "ping-merchant-gateway").spec | tostring') $(j pay '[.[] | select(.kind != "Deployment" and (tostring | test("8081"))) | .kind + "/" + .metadata.name] | names')" '{"endpointSelector":{"matchLabels":{"app.kubernetes.io/name":"bp-ping","app.kubernetes.io/instance":"ping","app.kubernetes.io/component":"merchant"}},"ingress":[{"fromEntities":["ingress"],"toPorts":[{"ports":[{"port":"8080","protocol":"TCP"}]}]}]} CiliumNetworkPolicy/ping-merchant-internal-deny NetworkPolicy/ping-merchant-internal Service/ping-merchant-internal'
is "X8 the fence closes it for every other product too: a shop comes by the public name" "$(j pay '[of("CiliumNetworkPolicy") | select(.spec.ingressDeny or .spec.egressDeny) | .metadata.name + " " + ((.spec.endpointSelector.matchExpressions[0].values // []) | map(select(. == "merchant")) | join(""))] | join("; ")')" "ping-fence-deny ; ping-alone-deny ; ping-merchant-internal-deny "
is "X8 it reaches the shops outside and nothing else there" "$(j pay '[one("CiliumNetworkPolicy"; "ping-merchant-internet").spec.egress[] | (.toFQDNs // [])[]] | tostring') $(j pay 'one("CiliumNetworkPolicy"; "ping-merchant-internet").spec.egress | length')" '[{"matchName":"books.example.com"},{"matchName":"films.example.com"}] 2'
sums() { j "$1" 'one("Deployment"; "ping-merchant").spec.template.metadata.annotations | to_entries | sort_by(.key) | map(.value) | join(" ")'; }
render pay2 "${PAY[@]}" --set merchant.shops.acme-books.tokenEpoch=2; render pay3 "${PAY[@]}" --set merchant.shops.acme-books.enabled=false
ok "X9 a new token of a shop starts new pods, with its new place" test "$(sums pay2 | cut -d' ' -f1)" != "$(sums pay | cut -d' ' -f1)" -a "$(j pay2 '[of("SecretProviderClass") | files[][1] | select(endswith("ping-shop-acme-books-token/e2"))] | length')" = 1
ok "X9 so does a change in the list" test "$(sums pay3 | cut -d' ' -f2)" != "$(sums pay | cut -d' ' -f2)"
yq 'del(.merchant.shops.acme-films)' "$TMP/shops.yaml" >"$TMP/one-shop.yaml"
render fewer -f "$CI" -f "$TMP/one-shop.yaml" --set vendors.acme-node.enabled=false --api-versions cilium.io/v2
is "X9 one shop more: a class with a new name for the new pod, and no other pod of Ping starts anew" "$(renamed fewer pay)$(restarted fewer pay)" "ping-merchant ping-merchant"
is "X9 every pod names a class of its own release" "$(strangers pay)$(strangers fewer)" ""
refused "merchant.enabled works on the test network alone" "${PAY[@]}" --set-string settings.SOLANA_CLUSTER=mainnet-beta,settings.MIN_APP_BUILD_IOS=364,settings.MIN_APP_BUILD_ANDROID=25 --set testPhones.enabled=false,services.offramp.enabled=false
refused "merchant.enabled needs the address of the node in settings" -f "$TMP/shops.yaml" --api-versions cilium.io/v2
refused "merchant.enabled needs merchant.host" "${PAY[@]}" --set merchant.host=
refused "hosts: ping.acme.example.com stands for more than one entry point" "${PAY[@]}" --set merchant.host=ping.acme.example.com
refused "pay.example.org does not lie directly under the domain of the Organization" "${PAY[@]}" --set merchant.host=pay.example.org
refused "merchant.image has no tag or no digest" "${PAY[@]}" --set merchant.image.digest=
refused "merchant.database.serviceRole is not the name of a login" "${PAY[@]}" --set merchant.database.serviceRole=
refused "merchant.database.ownerPath is the login of another database of Ping" "${PAY[@]}" --set merchant.database.ownerPath=mounted/data/default/shared/binding-ledger/e1
refused "merchant.database.servicePath is the login of another database of Ping" "${PAY[@]}" --set merchant.database.servicePath=mounted/data/default/shared/binding-pay/e1
refused "is not mounted/data/default/shared/binding-<alias>/e<N>" "${PAY[@]}" --set merchant.database.ownerPath=mounted/data/other/shared/binding-pay/e1
refused "merchant.shops.acme-books.eventUrl: shop.default.svc lies inside the cluster" "${PAY[@]}" --set merchant.shops.acme-books.eventUrl=https://shop.default.svc/hook
refused "meet the specifications of the schema" "${PAY[@]}" --set merchant.shops.acme-books.eventUrl=http://books.example.com
refused "merchant.shops.acme-books.eventUrl is not https://" "${PAY[@]}" --set merchant.shops.acme-books.eventUrl=http://books.example.com --skip-schema-validation
refused "meet the specifications of the schema" "${PAY[@]}" --set merchant.shops.acme-books.tokenSha256=x
render paytest "${PAY[@]}" --set merchant.testShop=acme-books --api-versions cilium.io/v2
TEST='(.metadata.name | test("merchant-test"))'
is "X11 the test of a shop: a Pod, its token and its way out" "$(j paytest "[.[] | select($TEST) | .kind + \"/\" + .metadata.name] | names")" "CiliumNetworkPolicy/ping-merchant-test-internet Pod/ping-merchant-test SecretProviderClass/ping-merchant-test"
is "X11 it changes nothing else" "$(j paytest "[.[] | select($TEST | not)] | tostring" | sha256sum)" "$(j pay "[.[] | select($TEST | not)] | tostring" | sha256sum)"
safe paytest
is "X11 it runs with helm test alone, and ends" "$(j paytest 'one("Pod"; "ping-merchant-test") | [.metadata.annotations, .spec.restartPolicy, .spec.activeDeadlineSeconds] | tostring')" '[{"helm.sh/hook":"test","helm.sh/hook-delete-policy":"before-hook-creation,hook-succeeded"},"Never",300]'
is "X11 it mounts the token of that shop, from the path the shop mounts, and nothing else" "$(j paytest '[of("SecretProviderClass") | select(.metadata.name == "ping-merchant-test") | files[] | join(" ")] | join("; ")') $(j paytest 'one("Pod"; "ping-merchant-test").spec | [([.volumes[] | .name + "=" + .csi.volumeAttributes.secretProviderClass] | join(" ")), ([.containers[].volumeMounts[] | .name + " " + .mountPath] | join(" "))] | join("; ")')" "token mounted/data/default/shared/ping-shop-acme-books-token/e1 password shop=ping-merchant-test; shop /run/shop"
is "X11 it goes by the public name" "$(j paytest 'one("Pod"; "ping-merchant-test").spec.containers[0].env[0] | .name + "=" + .value') $(j paytest '[one("CiliumNetworkPolicy"; "ping-merchant-test-internet").spec | .endpointSelector.matchLabels["app.kubernetes.io/component"], (.egress[] | (.toFQDNs // [])[].matchName)] | join(" ")')" "PAY_URL=https://ping-pay.acme.example.com merchant-test ping-pay.acme.example.com"
is "X11 its order is one the shop may give" "$(j paytest 'one("Pod"; "ping-merchant-test").spec.containers[0].env[1].value' | jq -cS .)" '{"description":"Played payment of helm test","merchantReference":"helm-test","prices":[{"currency":"USD","listUnitMinor":100,"method":"ping","unitMinor":100}],"quantity":1,"returnUrl":"https://books.example.com/"}'
render payfence "${PAY[@]}" --set networkPolicy.testTarget=db-rw:5432 --api-versions cilium.io/v2
is "X11 the test of the fence tries the payment gateway too" "$(j payfence 'one("Pod"; "ping-fence-test").spec.containers[0].env[1].value')" "ping-auth:80 ping-user:80 ping-merchant:80 ping-merchant-internal:8081"
is "X11 the test of a shop names a class of its own release" "$(strangers paytest)" ""
refused "wallet.merchants needs networkPolicy.enabled and networkPolicy.denyOthers" "${PAY[@]}" --set networkPolicy.denyOthers=false
refused "merchant.testShop: acme-toys is no entry of merchant.shops that is on" "${PAY[@]}" --set merchant.testShop=acme-toys
refused "merchant.testShop: acme-films is no entry of merchant.shops that is on" "${PAY[@]}" --set merchant.testShop=acme-films
refused "meet the specifications of the schema" "${PAY[@]}" --set merchant.testShop=../acme-books
refused "functionTest.enabled, merchant.testShop, services.back-office.enabled" "${PAY[@]}" --set merchant.testShop=acme-books --set global.imageRegistry=
is "X10 no order from the catalog turns it on" "$(form '{"merchant": {"enabled": true}}')" refused

echo "B  blueprint.yaml"
is "B1 one name and one version" "$(yq '.metadata.name + " " + .spec.manifests.chart + " " + .spec.version' "$BP")" "$(yq '.name + " " + .name + " " + .version' "$CHART/Chart.yaml")"
is "B2 it requires the four databases" "$(yq '.spec.requires[] | .capability + "/" + .contract + " " + .alias' "$BP" | tr '\n' '|')" "postgres/v1 ledger|postgres/v1 offramp|postgres/v1 transfer|postgres/v1 usersvc|"
is "B3 its endpoints are the entry points of the chart" "$(yq '.spec.endpoints[].name' "$BP" | sort | tr '\n' ' ')" "$(yq '.hosts | keys | .[]' "$CHART/values.yaml" | sed 's/backOffice/back-office/' | sort | tr '\n' ' ')"
is "B5 it brings no volume, so the card declares none" "$(j on '[of("PersistentVolumeClaim", "StatefulSet") | .metadata.name] | names') $(yq '.spec.regionLocalVolumes' "$BP")" " null"
is "B7 the form takes an order" "$(form '{"cache": {"instance": "ping-data-rtz-a", "authInstance": "ping-auth-rtz-a"}}')" taken
is "B7 no order names the registry of the images" "$(form '{"global": {"imageRegistry": "registry.example"}}')" refused
is "B7 no order carries global at all" "$(form '{"global": {}}')" refused
is "B8 an order names the group of the staff" "$(form '{"gate": {"allowedGroups": ["staff"]}, "services": {"back-office": {"enabled": true}}}')" taken
is "B8 and no realm to register a client in" "$(form '{"gate": {"realm": "sovereign"}}') $(form '{"gate": {"issuerURL": "https://auth.example.com/realms/sovereign"}}')" "refused refused"
is "B8 nor anything else that is the platform's" "$(for v in '{"openova": {}}' '{"solana": {}}' '{"claimLinks": "open"}' '{"openbao": {}}' '{"vendorStore": {}}' '{"gateway": {}}' '{"networkPolicy": {}}' '{"imagePullSecrets": []}' '{"gate": {"image": {}}}' '{"cache": {"install": true}}' '{"cache": {"external": {}}}' '{"signInSeed": "b"}' '{"generatedSecrets": {}}' '{"clusterIssuer": "https://issuer.example.com"}' '{"jobs": {"image": {}}}' '{"services": {"fx": {}}}' '{"services": {"offramp": {"image": {}}}}'; do form "$v"; done | sort | uniq -c | xargs)" "17 refused"
is "B9 no order writes a value that goes through tpl" "$(for v in '{"vendorStore": {"path": "mounted/data/x/%s"}}' '{"serviceDefaults": {"env": {"X": "y"}}}' '{"services": {"web-claim": {"env": {"X": "y"}}}}' '{"services": {"offramp": {"env": {"X": "y"}}}}' '{"services": {"back-office": {"env": {"X": "y"}}}}'; do form "$v"; done | sort | uniq -c | xargs)" "5 refused"
is "B10 two complete test numbers" "$(form '{"testPhones": {"enabled": true, "numbers": ["+447700900000", "+447700900999"]}}')" taken
is "B10 no beginning of a number, no other number, not eleven, no free text" "$({ for number in $SHORT; do form "{\"testPhones\": {\"numbers\": [$number]}}"; done; form "{\"testPhones\": {\"numbers\": $ELEVEN}}"; form '{"testPhones": {"prefixes": "+968"}}'; } | sort | uniq -c | xargs)" "8 refused"
is "B11 the jobs an order can turn on, and no other: two need a key the chart does not take" "$(form '{"jobs": {"items": {"grid-scan": {"enabled": true}, "receive-scan": {"enabled": true}}}}') $(for job in cctp-rebalance treasury-check evil; do form "{\"jobs\": {\"items\": {\"$job\": {\"enabled\": true}}}}"; done | xargs)" "taken refused refused refused"
is "B11 nor another address, path or schedule for one" "$(form '{"jobs": {"items": {"grid-scan": {"enabled": true, "schedule": "* * * * *"}}}}')" refused
OFFICE='"services": {"back-office": {"enabled": true}}' PAYOUT='"services": {"offramp": {"enabled": true}}' PHONES='"testPhones": {"enabled": true, "numbers": ["+447700900000"]}'
is "B12 no back office without a group" "$(form "{$OFFICE}") $(form "{$OFFICE, \"gate\": {}}") $(form "{$OFFICE, \"gate\": {\"allowedGroups\": []}}") $(form "{$OFFICE, \"gate\": {\"allowedGroups\": [\"staff\"]}}")" "refused refused refused taken"
is "B12 no payouts without the address that collects the money" "$(form "{$PAYOUT}") $(form "{$PAYOUT, \"settings\": {\"OFFRAMP_TREASURY_USDC_ADDRESS\": \"\"}}") $(form "{$PAYOUT, \"settings\": {\"OFFRAMP_TREASURY_USDC_ADDRESS\": \"ExampLeTreasuryAddress1111111111111111111111\"}}")" "refused refused taken"
is "B12 no payouts on the main network, live or not" "$(for settings in '"SOLANA_CLUSTER": "mainnet-beta"' '"SOLANA_CLUSTER": "mainnet-beta", "VENDORS_LIVE": "true"' '"SOLANA_CLUSTER": "devnet"'; do form "{$PAYOUT, \"settings\": {\"OFFRAMP_TREASURY_USDC_ADDRESS\": \"ExampLeTreasuryAddress1111111111111111111111\", \"MIN_APP_BUILD_IOS\": \"364\", \"MIN_APP_BUILD_ANDROID\": \"25\", $settings}}"; done | xargs)" "refused refused taken"
is "B12 nothing live on the test network" "$(form '{"settings": {"VENDORS_LIVE": "true"}}') $(form '{"settings": {"VENDORS_LIVE": "true", "SOLANA_CLUSTER": "devnet"}}') $(form '{"settings": {"VENDORS_LIVE": "true", "SOLANA_CLUSTER": "mainnet-beta", "MIN_APP_BUILD_IOS": "364", "MIN_APP_BUILD_ANDROID": "25"}}')" "refused refused taken"
is "B12 no main network without the lowest build of both apps" "$(form '{"settings": {"SOLANA_CLUSTER": "mainnet-beta"}}') $(form '{"settings": {"SOLANA_CLUSTER": "mainnet-beta", "MIN_APP_BUILD_IOS": "364"}}') $(form '{"settings": {"SOLANA_CLUSTER": "mainnet-beta", "MIN_APP_BUILD_IOS": "364", "MIN_APP_BUILD_ANDROID": ""}}') $(form '{"settings": {"SOLANA_CLUSTER": "mainnet-beta", "MIN_APP_BUILD_IOS": "364", "MIN_APP_BUILD_ANDROID": "25"}}')" "refused refused refused taken"
is "B12 no test phones on the main network, live or not, and none without a number" "$(form "{$PHONES, \"settings\": {\"SOLANA_CLUSTER\": \"mainnet-beta\", \"MIN_APP_BUILD_IOS\": \"364\", \"MIN_APP_BUILD_ANDROID\": \"25\"}}") $(form "{$PHONES, \"settings\": {\"VENDORS_LIVE\": \"true\", \"SOLANA_CLUSTER\": \"mainnet-beta\", \"MIN_APP_BUILD_IOS\": \"364\", \"MIN_APP_BUILD_ANDROID\": \"25\"}}") $(form '{"testPhones": {"enabled": true}}') $(form "{$PHONES}")" "refused refused refused taken"
is "B6 the card names no sign-in realm either" "$(yq '.spec.sso' "$BP")" null
is "B4 every parameter is a value of the chart, with the same default" "$(jq -r --slurpfile v "$TMP/values.json" 'def walk($s; $x; $p): ($s.properties // {} | to_entries[]) as $e | ($p + $e.key) as $at | if ($x | type) != "object" or ($x | has($e.key) | not) then $at elif ($e.value | has("default")) and $e.value.default != $x[$e.key] then $at + " (another default)" else walk($e.value; $x[$e.key]; $at + ".") end; [walk(.; $v[0]; "")] | join(" ")' "$TMP/schema.json")" ""

if [ "$FAIL" = 0 ]; then echo "render: every check passed"; else echo "render: a check failed"; fi
exit "$FAIL"
