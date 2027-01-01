#!/usr/bin/env bash
# SEC-644: when an upgrade renews the login of a server that an application uses
# with the server's own login, and with which steps and rights.
#
# helm template has no cluster, so lookup returns nothing. In a copy of the chart
# every lookup of the renewal reads the value `world` instead: live objects by
# "<kind>/<namespace>/<name>". What the commands do to a server is proven by
# login-renewal/run.sh against a real API server and a real PostgreSQL.
#
# Usage: bash login-renewal.sh [<chart directory>]
# Exit code: 0 pass; 1 a render failed or a value differs. Needs helm and yq v4.
set -euo pipefail
export LC_ALL=C
CHART="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
rc=0
same() { if [ "$2" = "$3" ]; then echo "[login-renewal] PASS $1"; else echo "[login-renewal] FAIL $1: got '$2', want '$3'"; rc=1; fi; }

cp -R "$CHART" "$TMP/chart"
T="$TMP/chart/templates/login-renewal.yaml"
sed -i -E 's/lookup "[a-z0-9.\/]+" "?(\$?[A-Za-z]+)"? ([^ ]+) ([^ )]+)/get (default dict $.Values.world) (printf "%s\/%s\/%s" "\1" \2 \3)/; s/"\$kind"/$kind/' "$T"
same "every lookup of the renewal reads the world" "$(grep -c 'get (default dict $.Values.world)' "$T") $(grep -c 'lookup "' "$T" || true)" "7 0"

M=reflector.v1.k8s.emberstack.com
cat > "$TMP/handed.yaml" <<YAML
world:
  Secret/org-acme/pg-app: &login { metadata: { uid: u-1, annotations: { $M/reflection-auto-enabled: "true" } } }
  Secret/org-other/pg-app: { metadata: { annotations: { $M/reflects: org-acme/pg-app } } }
  Secret/org-own/pg-app: { metadata: { annotations: { note: "a server of the same name" } } }
  Namespace//: { items: [{ metadata: { name: org-acme } }, { metadata: { name: org-other } }, { metadata: { name: org-own } }, { metadata: { name: empty } }] }
  Deployment/org-acme/:
    items:
      - { metadata: { name: shop }, spec: { template: { spec: { containers: [{ env: [{ valueFrom: { secretKeyRef: { name: pg-app, key: uri } } }] }] } } } }
      - { metadata: { name: other }, spec: { template: { spec: { containers: [{ envFrom: [{ secretRef: { name: pg-app-2 } }] }] } } } }
  StatefulSet/org-acme/:
    items: [{ metadata: { name: books }, spec: { template: { spec: { volumes: [{ secret: { secretName: pg-app } }] } } } }]
YAML
cat > "$TMP/kept.yaml" <<YAML
world:
  Secret/org-acme/pg-app: { metadata: { uid: u-1, annotations: { $M/reflection-auto-enabled: "false" } } }
YAML
cat > "$TMP/halfway.yaml" <<YAML
world:
  Secret/org-acme/pg-app: { metadata: { uid: u-2, annotations: { $M/reflection-auto-enabled: "false" } } }
  Namespace//: { items: [{ metadata: { name: org-acme } }, { metadata: { name: org-other } }, { metadata: { name: empty } }] }
  Role/org-other/pg-login-renewal: { metadata: { name: pg-login-renewal } }
  Cluster/org-acme/pg: { metadata: { annotations: { openova.io/login-renewal: u-1 } } }
YAML
# After a rollback: the Cluster has no annotation of the release, and the operator has not marked the Secret yet.
cat > "$TMP/rolled.yaml" <<YAML
world:
  Secret/org-acme/pg-app: { metadata: { uid: u-2, annotations: { $M/reflection-auto-enabled: "false" } } }
  Cluster/org-acme/pg:
    metadata: { annotations: { openova.io/login-renewal-record: u-1 } }
    spec: { inheritedMetadata: { annotations: { $M/reflection-auto-enabled: "true" } } }
YAML
cat > "$TMP/recorded.yaml" <<YAML
world:
  Secret/org-acme/pg-app: { metadata: { uid: u-2, annotations: { $M/reflection-auto-enabled: "false" } } }
  Cluster/org-acme/pg:
    metadata: { annotations: { openova.io/login-renewal-record: u-1 } }
    spec: { inheritedMetadata: { annotations: { $M/reflection-auto-enabled: "false" } } }
YAML
render() { # render <case> [<helm argument> ...]
  local out="$1"
  shift
  helm template pg "$TMP/chart" --namespace org-acme --set instance.name=pg --set instance.namespace=org-acme \
    --api-versions postgresql.cnpg.io/v1 "$@" > "$TMP/$out.out" || { echo "[login-renewal] FAIL $out does not render"; exit 1; }
}
JOB='select(.kind == "Job" and .metadata.name == "pg-login-renewal")'
LOGIN='select(.kind == "Job" and .metadata.name == "pg-login-renewal-login")'
MARK='select(.kind == "Job" and .metadata.name == "pg-login-renewal-mark")'
all='select(.kind == "Job" and (.metadata.name | test("^pg-login-renewal(-login)?$")))'
steps() { yq ea -N "[${2:-$all} | .spec.template.spec | (.initContainers[], .containers[]) | .name] | join(\" \")" "$TMP/$1.out"; }
marked() { yq ea -N 'select(.kind == "Cluster") | .metadata.annotations."openova.io/login-renewal" // "none"' "$TMP/$1.out"; }
rules() { yq ea -N -o=json -I=0 "select(.kind == \"Role\" and .metadata.namespace == \"$2\" and .metadata.name == \"pg-login-renewal\") | .rules[] | [.resources[0], .resourceNames, .verbs]" "$TMP/$1.out"; }

render handed -f "$TMP/handed.yaml"
same "a login that was handed on: the steps" "$(steps handed)" "copies change created pgpass login restart done"
same "the steps that hold for the old Secret only have a Job of their own, which runs before" \
  "$(steps handed "$MARK") $(yq ea -N '[select(.kind == "Job" and .metadata.annotations."helm.sh/hook" == "post-upgrade")] | sort_by(.metadata.annotations."helm.sh/hook-weight" | tonumber) | .[].metadata.name' "$TMP/handed.out" | tr '\n' ' ')" \
  "record mark pg-login-renewal-mark pg-login-renewal pg-login-renewal-login "
same "the Cluster holds what is due" "$(marked handed)" u-1
same "it runs after the upgrade" "$(yq ea -N "$JOB | .metadata.annotations.\"helm.sh/hook\"" "$TMP/handed.out")" post-upgrade
same "the workloads that read the Secret restart, no other" \
  "$(yq ea -N "$LOGIN | .spec.template.spec.initContainers[] | select(.name == \"restart\") | [.args[] | select(test(\"^[a-z]+/\"))] | join(\" \")" "$TMP/handed.out")" "deployment/shop statefulset/books"
same "only the copy goes, not another server's Secret" \
  "$(yq ea -N 'select(.kind == "ConfigMap" and .metadata.name == "pg-login-renewal") | .data."copies.json"' "$TMP/handed.out" | yq -p json -N '.items[].metadata | .namespace + "/" + .name')" org-other/pg-app
same "the rights beside a copy" "$(rules handed org-other)" '["secrets",["pg-app"],["delete"]]'
same "the rights in the server's namespace" "$(rules handed org-acme | sort | tr '\n' ' ')" \
  '["clusters",["pg"],["get","patch"]] ["deployments",["shop"],["get","patch"]] ["secrets",["pg-app"],["get","list","patch","delete"]] ["statefulsets",["books"],["get","patch"]] '
same "no right for the whole cluster" "$(yq ea -N '[select(.kind == "ClusterRole" or .kind == "ClusterRoleBinding")] | length' "$TMP/handed.out")" 0

same "the new Secret is a file of the Job that starts when it is there, of no other, and no variable" \
  "$(yq ea -N 'select(.kind == "Job") | select(.spec.template.spec.volumes[] | .secret.secretName == "pg-app") | .metadata.name + " " + (.spec.template.spec.volumes[] | select(.secret) | .secret.items[].path)' "$TMP/handed.out") $(yq ea -N "[$all | .spec.template.spec | (.initContainers[], .containers[]) | .env[] | select(.valueFrom)] | length" "$TMP/handed.out")" \
  "pg-login-renewal-login pgpass 0"
same "the client of the server reads the login from that file, which it takes only when nobody else may read it" \
  "$(yq ea -N "$LOGIN | .spec.template.spec.initContainers[] | select(.name == \"pgpass\") | .command[0] + \" \" + (.args | join(\" \"))" "$TMP/handed.out"); $(yq ea -N "$LOGIN | .spec.template.spec.initContainers[] | select(.name == \"login\") | .env[] | select(.name == \"PGPASSFILE\") | .value" "$TMP/handed.out")" \
  "install -m 0600 /etc/login/pgpass /work/pgpass; /work/pgpass"
same "the login goes to the writer, with the names the Cluster was made with" \
  "$(yq ea -N "$LOGIN | .spec.template.spec.initContainers[] | select(.name == \"login\") | [.args[] | select(test(\"^--(host|port|dbname|username)=\"))] | join(\" \")" "$TMP/handed.out")" \
  "--host=pg-rw --port=5432 --dbname=$(yq ea -N 'select(.kind == "Cluster") | .spec.bootstrap.initdb.database' "$TMP/handed.out") --username=$(yq ea -N 'select(.kind == "Cluster") | .spec.bootstrap.initdb.owner' "$TMP/handed.out")"

render halfway -f "$TMP/halfway.yaml"
same "a renewal that stopped after the change: no second change" "$(steps halfway "$MARK")$(steps halfway) $(marked halfway)" "created pgpass login done u-1"
same "the rights a stopped renewal left are rendered again, to go with the hook" \
  "$(yq ea -N '[select(.kind == "Role" and .metadata.name == "pg-login-renewal") | .metadata.namespace] | join(" ")' "$TMP/halfway.out")" "org-acme org-other"
render rolled -f "$TMP/rolled.yaml"
same "rolled back to a chart that hands the Secret on: the login that stands is renewed" \
  "$(steps rolled "$MARK") $(steps rolled) $(marked rolled)" "record mark change created pgpass login done u-2"
render recorded -f "$TMP/recorded.yaml"
same "rolled back to a chart that does not: the record alone has the renewal finished" \
  "$(steps recorded "$MARK")$(steps recorded) $(marked recorded)" "created pgpass login done u-1"
render absent -f "$TMP/rolled.yaml" --set 'world.Secret/org-acme/pg-app=null'
same "rolled back while the new Secret is not made yet" "$(steps absent "$MARK")$(steps absent) $(marked absent)" "created pgpass login done u-1"
render new
render kept -f "$TMP/kept.yaml"
same "a login that was never copied, and a new installation" "$(steps kept)$(marked kept) $(steps new)$(marked new)" "none none"
same "a login that was never copied renders as a new installation" "$(diff "$TMP/kept.out" "$TMP/new.out" && echo yes)" yes
render bound -f "$TMP/handed.yaml" --set 'databases[0].name=registry' --set 'databases[0].owner=harbor'
same "a server whose owners have their own Secrets" "$(steps bound)$(marked bound)" none
exit "$rc"
