#!/usr/bin/env bash
# bp-cinova chart test: bash products/cinova/chart/tests/render.sh [<chart dir>]
#
# D  The defaults (nothing bound, no key) render the ServiceAccount and the policies alone.
# B  A bound release with every key on: the workloads; no Secret object, NodePort, ClusterRole or
#    secret in an environment; probes, resources and a read-only root on every container; no volume;
#    the jobs; each client reaches what it needs and no other place.
# L  Links: whatever one object names in another is there (links.jq): each selector finds the pods of its own
#    component and names the release; each port, volume, class, setting, file, account and Service exists;
#    no container runs as root. The pods and addresses of others are the ones meant.
# V  The cache: address, password file, client label and server pod are those that the chart of
#    bp-valkey-instance renders for the instance that cache.instance names.
# C  The form of the card: its defaults are those of values.yaml, and a schedule takes only what
#    Kubernetes takes.
# F  Files: the binding is read as the contract file says; each client has the settings that the program
#    reads, names and mounts the secrets it uses and no other; every class asks the store in the same role.
# U  An upgrade: the name of a class follows its whole spec, so another path, field or address is another
#    class for exactly the pods that mount it; Helm keeps the old one.
# I  Images: each container has its own; global.imageRegistry takes the place of ghcr.io and is not needed.
# S  Switches: without the database no workload renders; without the keys from outside the API renders and
#    the jobs that need them are suspended. A new setting or a new path of a
#    file restarts the servers that read it.
# N  /api/v1 and /healthz are the only public paths, on the host of the endpoint or of route.host.
# R  The render refuses a bound release without a cache, a missing image tag and a wrong binding.
# G  No render of this test names a graph database.
set -euo pipefail
CHART="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
CONTRACT="$CHART/../../../platform/_capabilities/postgres.yaml"
SEED="$CHART/../../catalyst/chart/templates/catalog-seed/blueprints.yaml"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
[ -f "$CHART/charts/secrets-lib-0.1.0.tgz" ] || (cd "$CHART" && helm dependency build >/dev/null)
VALKEY="$CHART/../../../platform/valkey-instance/chart"
[ -f "$VALKEY/charts/secrets-lib-0.1.0.tgz" ] || (cd "$VALKEY" && helm dependency build >/dev/null)
CACHE=films-cache-rtz-a
FAIL=0
same() { if [ "$2" = "$3" ]; then echo "  PASS  $1"; else echo "  FAIL  $1"; echo "        got:  $2"; echo "        want: $3"; FAIL=1; fi; }
q() { yq ea "[$2] | join(\" \")" "$TMP/$1.yaml"; }   # q <render> <expression>: its results on one line
n() { yq ea "[$2] | length" "$TMP/$1.yaml"; }
render() {  # render <name> [helm flags]: the bound release
  local out=$1
  shift
  helm template cinova "$CHART" -f "$CHART/ci/nodeport-render-values.yaml" --api-versions cilium.io/v2 "$@" >"$TMP/$out.yaml"
}
refused() {  # refused <message> [helm flags]
  local msg=$1
  shift
  if render refused "$@" 2>"$TMP/err"; then same "refuses: $msg" "rendered" "refused"; return; fi
  same "refuses: $msg" "$(grep -c -F -- "$msg" "$TMP/err")" 1
}
WORKLOADS='select(.kind == "Deployment" or .kind == "StatefulSet" or .kind == "CronJob" or (.kind == "Job" and .metadata.name == "cinova-function-test"))'
CLIENTS='select((.kind == "Deployment" and .metadata.name == "cinova-api") or .kind == "CronJob")'
SPEC='(.spec.jobTemplate.spec.template.spec // .spec.template.spec // .spec)'
PODS="$WORKLOADS | $SPEC"
ALL="$PODS"' | (.containers[], (select(has("initContainers")) | .initContainers[]))'
COMPONENT='.metadata.labels["app.kubernetes.io/component"]'
CNP='select(.kind == "CiliumNetworkPolicy")'

# The class of the cache password is not of this release: links.jq reads it from the instance.
instance() { helm template "$1" "$VALKEY" -f "$VALKEY/ci/render-values.yaml" >"$TMP/instance-$1.yaml"; }
instance "$CACHE"

echo "D  defaults"
helm template cinova "$CHART" --api-versions cilium.io/v2 >"$TMP/none.yaml"
kinds() { yq ea '[select(. != null) | .kind] | unique | sort | join(" ")' "$TMP/$1.yaml"; }
same "the ServiceAccount and the policies alone" "$(kinds none)" "CiliumNetworkPolicy ServiceAccount"

echo "B  bound"
render on
same "the workloads" "$(q on "$WORKLOADS | .kind + \"/\" + .metadata.name")" \
  "Deployment/cinova-api CronJob/cinova-delta CronJob/cinova-enrich CronJob/cinova-full CronJob/cinova-notify CronJob/cinova-vertical-trailers Job/cinova-function-test"
same "no Secret, ClusterRole or ClusterRoleBinding" "$(n on 'select(.kind == "Secret" or .kind == "ClusterRole*")')" 0
same "no secretObjects and no secretKeyRef" "$(grep -c -E 'secretObjects|secretKeyRef|secretRef' "$TMP/on.yaml" || true)" 0
same "every Service is a ClusterIP" "$(q on 'select(.kind == "Service") | .spec.type')" "ClusterIP"
same "no node port" "$(grep -c -i nodeport "$TMP/on.yaml" || true)" 0
same "no entry of env has the name of a secret" "$(n on "$ALL | select(has(\"env\")) | .env[] | select(.name | test(\"PASSWORD|TOKEN|KEY|SECRET\"))")" 0
same "seven containers" "$(n on "$ALL")" 7
same "each requests cpu and memory and has a limit of both" \
  "$(n on "$ALL | select(.resources.requests.cpu != null and .resources.requests.memory != null and .resources.limits.memory != null and .resources.limits.cpu != null)")" 7
same "each has a read-only root and no privilege" \
  "$(n on "$ALL | select(.securityContext.readOnlyRootFilesystem == true and .securityContext.allowPrivilegeEscalation == false and .securityContext.capabilities.drop[0] == \"ALL\")")" 7
same "each pod has the pull login" "$(n on "$PODS | select(.imagePullSecrets[0].name == \"ghcr-pull\")")" 7
same "each pod runs as another user than root and without an API token" \
  "$(n on "$PODS | select(.securityContext.runAsNonRoot == true and .automountServiceAccountToken == false and .serviceAccountName == \"cinova\")")" 7
same "the server has both probes" \
  "$(q on 'select(.kind == "Deployment" or .kind == "StatefulSet") | .spec.template.spec.containers[] | select(has("livenessProbe") and has("readinessProbe")) | .name')" "api"
same "the API is alive by itself, and ready only with its stores" \
  "$(q on 'select(.kind == "Deployment" and .metadata.name == "cinova-api") | .spec.template.spec.containers[0] | .livenessProbe.httpGet.path + " " + .readinessProbe.httpGet.path')" "/healthz /readyz"
same "the API has five minutes to start" \
  "$(q on 'select(.kind == "Deployment") | .spec.template.spec.containers[] | select(has("startupProbe")) | .startupProbe | .httpGet.path + " " + (.periodSeconds * .failureThreshold | tostring)')" "/healthz 300"
same "no volume that outlives a pod: the card declares none" \
  "$(n on 'select(.kind == "PersistentVolumeClaim" or .kind == "StatefulSet")') $(n on "$PODS | select(has(\"volumes\")) | .volumes[] | select((has(\"csi\") or has(\"emptyDir\")) | not)")" "0 0"
same "no Temporal" "$(grep -c TEMPORAL "$TMP/on.yaml" || true)" 0
same "one API with one model call at once" \
  "$(q on 'select(.kind == "Deployment" and .metadata.name == "cinova-api") | .spec.replicas') $(q on 'select(.kind == "ConfigMap" and .metadata.name == "cinova-api") | .data.AXON_MAX_CALLS')" "1 1"
# The images of Cinova have a CMD and no ENTRYPOINT: args without a command would run as the command.
same "no container has arguments without a command" "$(n on "$ALL | select(has(\"args\") and (has(\"command\") | not))")" 0
same "the command of each container; the API starts as its image does" \
  "$(q on "$ALL | .name + \"=\" + ([.command[]] | join(\" \")) + \";\"")" \
  "api=; ingestion=/usr/local/bin/ingestion; ingestion=/usr/local/bin/ingestion; ingestion=/usr/local/bin/ingestion; ingestion=/usr/local/bin/ingestion; ingestion=/usr/local/bin/ingestion; function-test=/bin/sh -uc;"
same "the five jobs: time, overlap, command and arguments" \
  "$(q on 'select(.kind == "CronJob") | .spec.schedule + " " + .spec.timeZone + " " + .spec.concurrencyPolicy + " " + (.spec.jobTemplate.spec.template.spec.containers[0] | .command + .args | join(" ")) + ";"')" \
  "0 2 * * * Etc/UTC Forbid /usr/local/bin/ingestion --mode=delta --media-type=all --country=US; 0 6 * * * Etc/UTC Forbid /usr/local/bin/ingestion --mode=enrich-only --media-type=all; 0 5 * * 0 Etc/UTC Forbid /usr/local/bin/ingestion --mode=full --media-type=all --country=US --min-votes=100 --min-popularity=1; 0 17 * * * Etc/UTC Forbid /usr/local/bin/ingestion --mode=notify; 30 8 * * * Etc/UTC Forbid /usr/local/bin/ingestion --mode=vertical-trailers;"
suspended() { q "$1" 'select(.kind == "CronJob") | select(.spec.suspend) | .metadata.name'; }
same "with every key on no job is suspended" "$(suspended on)" ""
same "a run that is cut starts again, and exit code 3 of the program ends the Job" \
  "$(yq ea '[select(.kind == "CronJob") | .spec.jobTemplate.spec | (.backoffLimit | tostring) + " " + (.podFailurePolicy.rules | to_json(0))] | unique | join(" ")' "$TMP/on.yaml")" \
  '6 [{"action":"FailJob","onExitCodes":{"containerName":"ingestion","operator":"In","values":[3]}},{"action":"Ignore","onPodConditions":[{"type":"DisruptionTarget","status":"True"}]}]'
same "no server of a kind that the catalog has" "$(n on 'select(.kind == "StatefulSet" or .kind == "Cluster")')$(grep -c -E 'image: .*(valkey|redis|postgres)' "$TMP/on.yaml" || true)" 00
same "the API admits the shared gateway and the function test on 8080, and no other policy admits anybody" \
  "$(q on "$CNP | select(.spec | has(\"ingress\")) | $COMPONENT + \" \" + (.spec.ingress | map(((.fromEntities // []) + [(.fromEndpoints // [])[] | .matchLabels[\"app.kubernetes.io/component\"]] | join(\",\")) + \":\" + .toPorts[0].ports[0].port) | join(\" \"))")" \
  "api ingress:8080 function-test:8080"
same "each client reaches its hosts, on 443" \
  "$(q on "$CNP | $COMPONENT + \":\" + ([.spec.egress[] | select(has(\"toFQDNs\")) | ([.toFQDNs[] | .matchName // .matchPattern] | join(\",\")) + \":\" + .toPorts[0].ports[0].port] | join(\";\"))")" \
  "api: delta:api.themoviedb.org,query.wikidata.org,www.wikidata.org,*.wikipedia.org:443 enrich: full:api.themoviedb.org,files.tmdb.org,query.wikidata.org,www.wikidata.org,*.wikipedia.org:443 function-test: notify:api.themoviedb.org,exp.host:443 vertical-trailers:www.googleapis.com:443"
# 53 cluster DNS, 5432 PostgreSQL, 6379 the cache, 8080 the model gateway (for the function test the
# API), 4317 the collector, 443 the hosts above
same "each client reaches what it needs" \
  "$(q on "$CNP | $COMPONENT + \":\" + ([.spec.egress[].toPorts[0].ports[0].port] | join(\",\"))")" \
  "api:53,5432,6379,8080,4317 delta:53,5432,4317,443 enrich:53,5432,6379,8080,4317 full:53,5432,4317,443 function-test:53,8080 notify:53,5432,4317,443 vertical-trailers:53,5432,4317,443"
same "no policy opens an address range or the world" "$(grep -c -E 'ipBlock|toCIDR|toEntities' "$TMP/on.yaml" || true)" 0

echo "L  links"
links() {  # links <render> <faults, outsiders, addresses or services> [<instance>]: what links.jq says about it
  { cat "$TMP/$1.yaml"; echo ---; yq ea 'select(.kind == "SecretProviderClass")' "$TMP/instance-${3:-$CACHE}.yaml"; } >"$TMP/linked.yaml"
  yq ea -o json -I 0 '(select(.kind == "SecretProviderClass") | .spec.parameters.objects) |= from_yaml | [select(. != null)]' "$TMP/linked.yaml" |
    jq -r -L "$CHART/tests" "include \"links\"; $2" || echo "links.jq did not run"
}
same "whatever one object names in another is there" "$(links on faults)" ""
same "the pods of others, and the ports called there" "$(links on outsiders)" \
  '4317 {"matchLabels":{"k8s:io.kubernetes.pod.namespace":"opentelemetry"}}
53 {"matchLabels":{"k8s:io.kubernetes.pod.namespace":"kube-system","k8s-app":"kube-dns"}}
5432 {"matchExpressions":[{"key":"cnpg.io/cluster","operator":"Exists"}]}
6379 {"matchLabels":{"app.kubernetes.io/name":"bp-valkey-instance","app.kubernetes.io/instance":"films-cache-rtz-a","app.kubernetes.io/component":"server"}}
8080 {"matchLabels":{"k8s:io.kubernetes.pod.namespace":"model-gateway","catalyst.openova.io/model-plane":"gateway"},"matchExpressions":[{"key":"io.cilium.k8s.policy.cluster","operator":"Exists"}]}'
same "our pods call our Service, the cache, the model gateway, the collector and nobody else inside" "$(links on addresses | sort)" \
  "$({ links on services; echo "$CACHE-valkey:6379"; echo model-gateway.model-gateway.svc.cluster.local:8080
    echo opentelemetry-opentelemetry-collector.opentelemetry.svc.cluster.local:4317; } | sort)"

echo "V  the cache"
of_instance() { yq ea "[$1] | join(\" \")" "$TMP/instance-$CACHE.yaml"; }
# clients <what a pod is asked>: the API and the jobs whose pod template answers true
clients() { q on "$CLIENTS | select((.spec.jobTemplate.spec.template // .spec.template) | $1) | $COMPONENT"; }
LABEL="$(of_instance 'select(.kind == "NetworkPolicy" and .metadata.name == "'"$CACHE"'-valkey") | .spec.ingress[].from[].podSelector.matchLabels | to_entries | .[] | .key + "=" + .value')"
same "the instance admits a client by one label" "$LABEL" "$CACHE-valkey-client=true"
same "the clients of the cache carry it, and no other pod does" "$(clients ".metadata.labels[\"${LABEL%=*}\"] == \"${LABEL#*=}\"")" "api enrich"
same "they are the ones that mount its password" "$(clients '.spec.volumes[] | select(.name == "valkey-password") | .csi.volumeAttributes.secretProviderClass == "'"$CACHE"'-valkey-password"')" "api enrich"
same "the address is its Service, for each client" \
  "$(yq ea '[select(.kind == "ConfigMap") | .data.REDIS_URL | select(. != null)] | unique | join(" ")' "$TMP/on.yaml")" \
  "redis://$(of_instance 'select(.kind == "Service" and .spec.clusterIP != "None") | .metadata.name + ":" + (.spec.ports[0].port | tostring)')/0"
same "the policy names the labels of its server pod" \
  "$(q on "$CNP | select($COMPONENT == \"api\") | .spec.egress[] | select(.toPorts[0].ports[0].port == \"6379\") | .toEndpoints[].matchLabels | to_entries | .[] | .key + \"=\" + .value")" \
  "$(of_instance 'select(.kind == "StatefulSet" or .kind == "Deployment") | .spec.template.metadata.labels | to_entries | .[] | select(.key == "app.kubernetes.io/name" or .key == "app.kubernetes.io/instance" or .key == "app.kubernetes.io/component") | .key + "=" + .value')"

echo "C  the form of the card"
# From the copy that the generator writes into the seed of the catalog.
awk '$0 == "---" { on = 0 } $0 == "  name: bp-cinova" { on = 1 } on' "$SEED" | sed -n '/^  configSchema:/,/^  [a-z]/p' |
  yq -o json '.configSchema' >"$TMP/form.json"
same "it names the Blueprint of the cache, which opens the fence between the two releases" \
  "$(awk '$0 == "---" { on = 0 } $0 == "  name: bp-cinova" { on = 1 } on' "$SEED" | sed -n '/^  depends:/,/^  [a-z]/p' |
    yq '[.depends[].blueprint | select(. == "bp-valkey-instance")] | length')" 1
yq -o json '.' "$CHART/values.yaml" >"$TMP/values.json"
form() { jq -r -n --slurpfile form "$TMP/form.json" --slurpfile values "$TMP/values.json" \
  "[\$form[0] | paths(type == \"object\" and has(\"default\")) as \$at | $1] | join(\" \")"; }
same "it has fields with a default" "$(form '1' | wc -w)" 13
same "it asks for the cache, which has no default" "$(jq -r '(.required | join(",")) + " " + (.properties.cache | (.required | join(",")) + " " + (.properties.instance.default | tostring))' "$TMP/form.json")" "cache instance null"
same "each default is that of values.yaml" \
  "$(form '[$at[] | select(. != "properties")] as $value | select(getpath($at).default != ($values[0] | getpath($value))) | $value | join(".")')" ""
schedules() { jq -r --arg line "$1" '[.properties.ingestion.properties.jobs.properties[].properties.schedule.pattern as $p | $line | test($p)] | unique | join(" ")' "$TMP/form.json"; }
for line in '0 1 * * *' '59 23 31 12 6' '* * * * *'; do same "a schedule takes $line" "$(schedules "$line")" true; done
for line in '60 1 * * *' '0 24 * * *' '0 0 0 * *' '0 0 32 * *' '0 0 1 0 *' '0 0 1 13 *' '0 0 * * 7' '0 1 * *' '*/0 1 * * *' '0 1 * * * *'; do
  same "and not $line" "$(schedules "$line")" false
done
render many --set-json 'models.maxConcurrent=1000000'
same "a large number of calls stays an integer" "$(q many 'select(.kind == "ConfigMap" and .metadata.name == "cinova-api") | .data.AXON_MAX_CALLS')" 1000000

echo "F  files"
yq ea 'select(.kind == "SecretProviderClass" and .metadata.name == "cinova-db-*") | .spec.parameters.objects' "$TMP/on.yaml" >"$TMP/binding.yaml"
same "the binding is read as the contract file says" "$(yq '[.[] | .objectName + "=" + .secretKey] | join(" ")' "$TMP/binding.yaml")" \
  "$(yq '[.spec.contracts[] | select(.version == "v1") | .keys[] | .name + "=" + .name] | join(" ")' "$CONTRACT")"
same "from the binding's path" "$(yq '[.[].secretPath] | unique | join(" ")' "$TMP/binding.yaml")" "mounted/data/default/shared/binding-db/e1"
same "the other classes: file, path, field" \
  "$(q on 'select(.kind == "SecretProviderClass" and .metadata.name != "cinova-db-*") | (.metadata.name | sub("-[0-9a-f]{8}$", "")) + " " + (.spec.parameters.objects | from_yaml | .[] | .objectName + " " + .secretPath + " " + .secretKey) + ";"')" \
  "cinova-expo value mounted/data/default/shared/user-expo-access-token/e1 value; cinova-jwt-secret value mounted/data/default/sa/cinova/jwt-secret/e1 password; cinova-model-key value mounted/data/default/shared/model-key-cinova/e1 key; cinova-tmdb value mounted/data/default/shared/user-tmdb-api-key/e1 value; cinova-youtube value mounted/data/default/shared/user-youtube-api-key/e1 value;"
# settings and mounts <render>: per client the secrets its settings name, and those it mounts
settings() { q "$1" "select(.kind == \"ConfigMap\") | select(.data | has(\"AXON_URL\")) | $COMPONENT + \":\" + ([.data | to_entries | .[] | select(.key == \"*_FILE\") | .value | sub(\"^/var/run/secrets/openova/(.*)/(value|password)\$\", \"\${1}\")] | sort | join(\",\"))"; }
mounts() { q "$1" "$CLIENTS | $COMPONENT + \":\" + ([$SPEC | .containers[0].volumeMounts[] | select(.mountPath == \"/var/run/secrets/openova/*\") | .mountPath | sub(\"^/var/run/secrets/openova/\", \"\")] | sort | join(\",\"))"; }
WANT="api:jwt-secret,model-key,valkey-password delta:jwt-secret,tmdb enrich:jwt-secret,model-key,valkey-password full:jwt-secret,tmdb notify:expo,jwt-secret,tmdb vertical-trailers:jwt-secret,youtube"
same "each client names the secrets it uses" "$(settings on)" "$WANT"
same "and mounts them" "$(mounts on)" "$WANT"
same "and the database login" "$(n on "$CLIENTS | $SPEC | .containers[0].volumeMounts[] | select(.mountPath == \"/bindings/db\")")" 6
# The names are those that the programs read (config.Load of Cinova).
same "the setting of each secret" \
  "$(yq ea '[select(.kind == "ConfigMap") | select(.data | has("AXON_URL")) | .data | to_entries | .[] | select(.key == "*_FILE") | .key + "=" + (.value | sub("^/var/run/secrets/openova/(.*)/value$", "${1}") | sub("^/var/run/secrets/openova/", ""))] | unique | sort | join(" ")' "$TMP/on.yaml")" \
  "AXON_API_KEY_FILE=model-key EXPO_ACCESS_TOKEN_FILE=expo JWT_SECRET_FILE=jwt-secret REDIS_PASSWORD_FILE=valkey-password/password TMDB_API_KEY_FILE=tmdb YOUTUBE_API_KEY_FILE=youtube"
same "the other settings, the same for each client" \
  "$(yq ea '[select(.kind == "ConfigMap") | select(.data | has("AXON_URL")) | .data | with_entries(select(.key != "*_FILE")) | to_entries | map(.key + "=" + .value) | join(" ")] | unique | .[]' "$TMP/on.yaml")" \
  "AXON_CHAT_MODEL=agent-fast AXON_ENRICHMENT_MODEL=agent-default AXON_MAX_CALLS=1 AXON_SEARCH_MODEL=agent-fast AXON_URL=http://model-gateway.model-gateway.svc.cluster.local:8080 DATABASE_BINDING_DIR=/bindings/db OTEL_EXPORTER_OTLP_ENDPOINT=http://opentelemetry-opentelemetry-collector.opentelemetry.svc.cluster.local:4317 PORT=8080 REDIS_URL=redis://films-cache-rtz-a-valkey:6379/0"
classes() { q "$1" 'select(.kind == "SecretProviderClass") | .metadata.name'; }
same "every class asks the store of the birth Job, in the role of a workload" \
  "$(yq ea '[select(.kind == "SecretProviderClass") | .spec | .provider + " " + .parameters.roleName + " " + .parameters.audience + " " + .parameters.openbaoAddress] | unique | join("; ")' "$TMP/on.yaml")" \
  "openbao workload openbao $(yq ea 'select(.kind == "Job") | .spec.template.spec.containers[0].env // [] | .[] | select(.name == "BAO_ADDR") | .value' "$TMP/on.yaml")"

echo "U  upgrade"
# By hand what the chart does: a SHA-256 of the spec as compact JSON.
named() {  # named <render>: the names that the classes should have
  local name
  while read -r name; do
    echo "${name%-*}-$(yq ea -o json -I 0 "select(.kind == \"SecretProviderClass\" and .metadata.name == \"$name\") | .spec" "$TMP/$1.yaml" | tr -d '\n' | sha256sum | cut -c1-8)"
  done < <(classes "$1" | tr ' ' '\n') | paste -sd' '
}
same "the name of each class ends with the hash of its whole spec" "$(classes on)" "$(named on)"
same "Helm keeps each class" "$(yq ea '[select(.kind == "SecretProviderClass") | .metadata.annotations["helm.sh/resource-policy"]] | unique | join(" ")' "$TMP/on.yaml")" keep
# uses <render>: a line per pod and secret, with the class
uses() {
  yq ea "[$WORKLOADS | $COMPONENT + \" \" + ([$SPEC | select(has(\"volumes\")) | .volumes[] | select(has(\"csi\")) | .name + \"=\" + .csi.volumeAttributes.secretProviderClass] | join(\" \"))] | .[]" "$TMP/$1.yaml" |
    awk '{ for (i = 2; i <= NF; i++) { split($i, a, "="); print $1 ":" a[1], a[2] } }' | sort
}
uses on >"$TMP/on.uses"
moves() {  # moves <the pods and secrets with another class> <helm flags>
  local want=$1
  shift
  render moved "$@"
  uses moved >"$TMP/moved.uses"
  same "$* gives another class to: ${want:-none}" "$(comm -13 "$TMP/on.uses" "$TMP/moved.uses" | cut -d' ' -f1 | paste -sd' ')" "$want"
  same "  and each is there" "$(links moved faults "${MOVED_TO:-}")" ""
}
same "six clients mount 21 files or folders" "$(wc -l <"$TMP/on.uses")" 21
moves "" --set models.chat=other,models.maxConcurrent=2
moves "api:jwt-secret delta:jwt-secret enrich:jwt-secret full:jwt-secret notify:jwt-secret vertical-trailers:jwt-secret" --set generatedSecrets.jwt-secret.epoch=2
instance other
MOVED_TO=other
moves "api:valkey-password enrich:valkey-password" --set cache.instance=other
MOVED_TO=
moves "api:db delta:db enrich:db full:db notify:db vertical-trailers:db" --set bindings.db.path=mounted/data/default/shared/binding-db/e2
moves "delta:tmdb full:tmdb notify:tmdb" --set credentials.tmdb.name=other
moves "$(cut -d' ' -f1 "$TMP/on.uses" | grep -v valkey-password | paste -sd' ')" --set global.openbaoListenerStage=both-clients-plain

echo "I  images"
D0=sha256:0000000000000000000000000000000000000000000000000000000000000000
same "each container has its own image, from the registry that is set" \
  "$(yq ea "[$ALL | .name + \"=\" + .image] | unique | sort | .[]" "$TMP/on.yaml")" \
  "api=registry.example.org/openova-io/openova/cinova-api:0000000@$D0
function-test=registry.example.org/openova-io/openova/cinova-api:0000000@$D0
ingestion=registry.example.org/openova-io/openova/cinova-ingestion:0000000@$D0"
same "the birth Job runs as the account that the store knows" "$(q on 'select(.kind == "Job" and .metadata.name != "cinova-function-test") | .spec.template.spec.serviceAccountName')" cinova-secrets-birth
same "Chart.yaml lists the image of the birth Job by its public name" \
  "$(yq '.annotations["artifacthub.io/images"]' "$CHART/Chart.yaml" | yq '[.[].image] | join(" ")')" \
  "docker.io/$(q on 'select(.kind == "Job" and .metadata.name != "cinova-function-test") | .spec.template.spec.containers[].image' | sed 's|.*/proxy-dockerhub/||')"

render own --set global.imageRegistry=
same "without a registry: the public names, as an install from the catalog renders them" \
  "$(q own "$ALL | .image | sub(\"[:@].*\", \"\")" | tr ' ' '\n' | sort -u | tr '\n' ' ')" \
  "ghcr.io/openova-io/openova/cinova-api ghcr.io/openova-io/openova/cinova-ingestion "

echo "S  switches"
render unbound --set-json 'bindings={}'
same "no workload without the database" "$(n unbound "$WORKLOADS")$(n unbound 'select(.kind == "Job" or .kind == "HTTPRoute" or .kind == "SecretProviderClass")')" 00
helm template p "$CHART" --namespace org -f "$CHART/ci/render-values.yaml" --api-versions cilium.io/v2 >"$TMP/org.yaml"
same "the values that name no namespace render the same workloads in another" "$(n org "${WORKLOADS//cinova-function-test/p-function-test}")" 7
bound() { yq -o json '.' "$TMP/$1.yaml" | jq -r -s '[.[] | select(. != null and .kind == "SecretProviderClass" and (.metadata.name | test("-db-[0-9a-f]{8}$")))
  | .spec.parameters.objects | scan("secretPath: *\"?([^\\s,}\"]+)")[0]] | unique | join(" ")'; }
same "there the login lies in that namespace's own part" "$(bound org)" "mounted/data/org/shared/binding-db/e1"
render neutral --set bindings.db.path=shared/binding-db/e1
same "in its own namespace that path is the whole one of the platform" "$(cmp "$TMP/neutral.yaml" "$TMP/on.yaml" 2>&1)" ""
same "and are those of namespace default" \
  "$(yq -o json . "$CHART/ci/render-values.yaml" | sed 's|"shared/binding-db|"mounted/data/default/shared/binding-db|')" "$(yq -o json . "$CHART/ci/nodeport-render-values.yaml")"
render bare --set modelKey.enabled=false,credentials.tmdb.enabled=false,credentials.youtube.enabled=false,credentials.expo.enabled=false
same "without the keys from outside the API renders" "$(q bare 'select(.kind == "Deployment" or .kind == "StatefulSet") | .metadata.name')" "cinova-api"
same "and no class of a key" "$(classes bare | sed -E 's/-[0-9a-f]{8}( |$)/\1/g')" "cinova-db cinova-jwt-secret"
BARE="api:jwt-secret,valkey-password delta:jwt-secret enrich:jwt-secret,valkey-password full:jwt-secret notify:jwt-secret vertical-trailers:jwt-secret"
# What the program refuses to start without in every mode (config.Load), each as a value or as a file.
for name in DATABASE_BINDING_DIR REDIS_URL JWT_SECRET AXON_URL; do
  same "each client still has $name" "$(n bare "select(.kind == \"ConfigMap\") | .data | select(((.$name // .${name}_FILE) | length) > 0)")" 6
done
same "no setting names one and no pod mounts one" "$(settings bare) $(mounts bare)" "$BARE $BARE"
same "and whatever one object names in another is there" "$(links bare faults)" ""
same "the jobs that need one are suspended" "$(suspended bare)" "cinova-delta cinova-enrich cinova-full cinova-notify cinova-vertical-trailers"
render nomodel --set modelKey.enabled=false
same "without the model key: enrich" "$(suspended nomodel)" "cinova-enrich"
render notmdb --set credentials.tmdb.enabled=false
same "without TMDB: delta, full and notify" "$(suspended notmdb)" "cinova-delta cinova-full cinova-notify"
render noyoutube --set credentials.youtube.enabled=false
same "without YouTube: vertical-trailers" "$(suspended noyoutube)" "cinova-vertical-trailers"
render noexpo --set credentials.expo.enabled=false
same "without Expo: none, its token is for an account that asks for one" "$(suspended noexpo)" ""
same "and notify runs without it" "$(settings noexpo | tr ' ' '\n' | grep notify) $(mounts noexpo | tr ' ' '\n' | grep notify)" "notify:jwt-secret,tmdb notify:jwt-secret,tmdb"
# A server starts again when anything in its pod changes.
pods() { yq ea '[select(.kind == "Deployment") | .metadata.name + " " + (.spec.template | to_json(0))] | .[]' "$TMP/$1.yaml" | sort; }
pods on >"$TMP/on.pods"
restarts() {  # restarts <servers> <helm flags>
  local want=$1
  shift
  render again "$@"
  pods again >"$TMP/again.pods"
  same "$* restarts $want" "$(comm -13 "$TMP/on.pods" "$TMP/again.pods" | cut -d' ' -f1 | paste -sd' ')" "$want"
}
restarts "" --set modelKey.enabled=true
restarts "cinova-api" --set modelKey.enabled=false
restarts "cinova-api" --set models.chat=other
restarts "cinova-api" --set bindings.db.path=mounted/data/default/shared/binding-db/e2
restarts "cinova-api" --set generatedSecrets.jwt-secret.epoch=2
restarts "cinova-api" --set cache.instance=other
render notelemetry --set telemetry.endpoint=
same "without a collector: no address, and no way to one" "$(grep -c -E 'OTEL_|opentelemetry|"4317"' "$TMP/notelemetry.yaml" || true)" 0

echo "N  public route"
same "two paths and no other" "$(q on 'select(.kind == "HTTPRoute") | .spec.rules[].matches[].path | .type + ":" + .value')" "PathPrefix:/api/v1 Exact:/healthz"
same "the host of the endpoint, to the API" \
  "$(q on 'select(.kind == "HTTPRoute") | .spec.hostnames[0] + " " + .spec.rules[0].backendRefs[0].name + ":" + (.spec.rules[0].backendRefs[0].port | tostring)')" "cinova.example.org cinova:8080"
render host --set route.host=api.example.org
same "route.host wins" "$(q host 'select(.kind == "HTTPRoute") | .spec.hostnames | join(",")')" "api.example.org"
render nohost --set-json 'openova.endpoints=[]'
same "no host, no route" "$(n nohost 'select(.kind == "HTTPRoute")')" 0

echo "R  refusals"
for name in '' Films films.cache "$(printf 'a%.0s' {1..46})"; do
  refused "cache.instance \"$name\" is not the release name of a bp-valkey-instance" --set "cache.instance=$name"
done
refused 'api.image.tag is empty' --set api.image.tag=
refused 'ingestion.image.tag is empty' --set ingestion.image.tag=
render alias --set bindings.db.path=mounted/data/default/shared/binding-cinova-db/e1
same "takes the binding under the name of the product" "$(n alias "$WORKLOADS")" 7
render elsewhere --set bindings.db.path=mounted/data/default/sa/cinova/binding-db/e3
same "takes the binding from another place in the Organization's part" "$(n elsewhere "$WORKLOADS")" 7
refused 'is not mounted/data/other/<binding>/e<N>' --namespace other
refused 'bindings.db.path mounted/data/other/shared/binding-db/e1 is not mounted/data/default/<binding>/e<N>' --set bindings.db.path=mounted/data/other/shared/binding-db/e1
for path in shared/../../other/shared/binding-db/e1 sa/../../other/shared/binding-db/e1 other/shared/binding-db/e1 /shared/binding-db/e1 shared/binding-db; do
  refused "bindings.db.path $path is not mounted/data/default/<binding>/e<N>" --set bindings.db.path="$path"
done
refused 'is not mounted/data/default/<binding>/e<N>' --set bindings.db.path=mounted/data/default/shared/binding-db
refused 'is not mounted/data/default/<binding>/e<N>' --set bindings.db.path=mounted/data/default/../other/shared/binding-db/e1
for address in http://collector:4317 collector.opentelemetry.svc.cluster.local:4317 http://collector.opentelemetry.svc.cluster.local \
  http://collector.opentelemetry.svc.cluster.local:4317/v1 https://otlp.example.com:4317 http://192.0.2.7:4317; do
  refused "telemetry.endpoint $address is not http://<service>.<namespace>.svc.cluster.local:<port>" --set "telemetry.endpoint=$address"
done
refused 'want postgres/v1' --set bindings.db.contract=v2
refused 'mountPath /data, want /bindings/db' --set bindings.db.mountPath=/data
refused 'want db alone' --set bindings.other.path=x

echo "G  no graph database"
same "nothing in any render contains neo4j, in any case of letters" "$(grep -l -i neo4j "$TMP"/*.yaml || true)" ""

[ "$FAIL" = 0 ] || { echo "bp-cinova chart test: FAIL"; exit 1; }
echo "bp-cinova chart test: PASS"
