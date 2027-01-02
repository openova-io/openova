#!/usr/bin/env bash
# bp-postgres — the owner logins retire only after the consumers run on their
# static roles (SEC-292): the order in the kit's dependsOn graph.
#
# Kit slot 16c installs this chart a second time as HelmRelease
# bp-postgres-shared-retire (templates/retire-gate.yaml); its marker ConfigMap
# turns rolePasswords.retired on in slots 16a, 16c and 16d. Read from the kit
# (clusters/_template/bootstrap-kit/*.yaml):
#   O1  the release is there once, chart bp-postgres, enabled false, the gate
#       on by the same flag as the instances.
#   O2  the namespaces the static entries of 16a, 16c and 16d name are the
#       gate's consumers and are exactly keycloak, harbor, grafana and
#       powerdns-admin; the gate also names auth, billing (the Deployment and
#       the CronJob billing-erase-ended), ferretdb and the two users of the old
#       documents (the Deployment organizations, whose start container reads
#       them, and the CronJob organizations-erase-old-documents, SVC-642) of
#       org-services, skipped while they run on their own Cluster (SEC-645: no
#       installation the platform wrote does otherwise, so they are no edge);
#       the one static entry of org-services is the Organization service's,
#       which its own database needs: the retirement does not touch that login
#       (SVC-641), only the one for the old documents;
#       the release is in ring foundation and depends directly
#       on the three instances and on the HelmRelease of each consumer of ring
#       foundation or provider (Keycloak, Harbor): Flux reconciles it, so the
#       removal, only once each of them is Ready. A consumer of a ring a
#       sovereign-admin may switch off (Grafana: observability, PowerDNS-Admin:
#       operations) is NOT a dependsOn edge (ADR-0020, check-service-model G8)
#       and is one of the gate's consumers: the hook's own check orders it
#       (tests/retire-gate.sh G5).
#   O3  no HelmRelease of the kit depends on it: a fresh install never waits on
#       the retirement.
#   O4  the two pins of bp-postgres in slot 16c are equal (the release bump
#       rewrites every version line of the file; the pin audit reads the first).
#   O5  slots 16a, 16c and 16d read the marker the gate writes (the chart's
#       retireGate.marker, in namespace flux-system: valuesFrom reads the
#       release's namespace) through valuesFrom, key values.yaml, optional.
#   O6  a reduced kit (the local pack's, a kit profile, the hand-over
#       scenario's) that lists the slot file of the release lists a slot file
#       for each release it depends on: else it would wait for ever there.
#
# Usage: bash tests/retire-order.sh [CHART_DIR]
# Needs: bash, yq v4. No cluster.
export KUBECONFIG=/dev/null
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
KIT="$(cd "$CHART_DIR/../../.." && pwd)/clusters/_template/bootstrap-kit"
[ -d "$KIT" ] || { echo "FAIL: the kit $KIT is missing" >&2; exit 1; }
RET=bp-postgres-shared-retire
INSTANCES="bp-postgres-shared bp-postgres-shared-b bp-postgres-shared-c"
# The consumers of the shared databases, written out: never read from the kit.
WANT_CONSUMERS="grafana harbor keycloak powerdns-admin"
FLAG='${SOVEREIGN_ENABLE_SHARED_PG:=false}'

fails=0
fail() { printf 'FAIL: %s\n' "$*"; fails=$((fails + 1)); }
pass() { printf 'ok   %s\n' "$*"; }
hrs() { yq ea "[select(.kind == \"HelmRelease\") | $1] | .[]" "$KIT"/*.yaml; }
words() { tr ' ' '\n' | sed '/^$/d' | sort -u | tr '\n' ' ' | sed 's/ $//'; }

# O1
n="$(yq ea "[select(.kind == \"HelmRelease\" and .metadata.name == \"$RET\")] | length" "$KIT"/*.yaml)"
if [ "$n" != "1" ]; then
  fail "O1 the kit holds $n HelmReleases $RET, not one: nothing retires the owner logins after the consumers"
  printf '%d check(s) failed: the owner logins could retire before a consumer runs on its static role\n' "$fails"
  exit 1
fi
r="$(hrs "select(.metadata.name == \"$RET\") | .spec.chart.spec.chart + \" \" + (.spec.values.enabled | tostring) + \" \" + (.spec.values.retireGate.enabled | tostring)")"
if [ "$r" = "bp-postgres false $FLAG" ]; then
  pass "O1 $RET installs bp-postgres with enabled false and the gate on $FLAG"
else
  fail "O1 $RET has chart, enabled and retireGate.enabled '$r', not 'bp-postgres false $FLAG'"
fi

# O2
deps="$(hrs "select(.metadata.name == \"$RET\") | .spec.dependsOn[] | .name" | words)"
ret_ring="$(hrs "select(.metadata.name == \"$RET\") | .metadata.labels[\"catalyst.openova.io/ring\"]")"
static="$(for i in $INSTANCES; do hrs "select(.metadata.name == \"$i\") | .spec.values.databaseCredentials.static[] | select(.namespace != \"org-services\") | .namespace"; done | words)"
orgstatic="$(for i in $INSTANCES; do hrs "select(.metadata.name == \"$i\") | .spec.values.databaseCredentials.static[] | select(.namespace == \"org-services\") | .serviceAccount + \"=\" + .role"; done | words)"
gate="$(hrs "select(.metadata.name == \"$RET\") | .spec.values.retireGate.consumers[] | select(.namespace != \"org-services\") | .namespace" | words)"
org="$(hrs "select(.metadata.name == \"$RET\") | .spec.values.retireGate.consumers[] | select(.namespace == \"org-services\") | .kind + \"/\" + .name + \"=\" + (.ownDatabase // \"-\")" | words)"
own='${SOVEREIGN_ORG_PG_OWN_CLUSTER:=true}${SOVEREIGN_ORG_PG_HOST:=}'
[ "$org" = "CronJob/billing-erase-ended=$own CronJob/organizations-erase-old-documents=$own Deployment/auth=$own Deployment/billing=$own Deployment/ferretdb=$own Deployment/organizations=$own" ] && pass "O2 the gate names auth, billing, ferretdb, organizations and the two CronJobs of org-services, skipped only on their own Cluster with no host set" \
  || fail "O2 the gate names '$org' of org-services, not auth, billing, ferretdb, organizations and the two CronJobs with ownDatabase $own: the owner logins can retire while one of them needs its own"
[ "$orgstatic" = "organizations=org_organizations_app" ] && pass "O2 the one static entry of org-services is the Organization service's own role, which needs no owner login" \
  || fail "O2 the static entries of org-services are '$orgstatic', not organizations=org_organizations_app alone: a service that used an owner login belongs in the gate"
[ "$static" = "$WANT_CONSUMERS" ] && pass "O2 the static entries of 16a, 16c and 16d name the consumers $WANT_CONSUMERS" \
  || fail "O2 the static entries of 16a, 16c and 16d name the consumer namespaces '$static', not '$WANT_CONSUMERS'"
[ "$gate" = "$WANT_CONSUMERS" ] && pass "O2 the gate checks the consumers $WANT_CONSUMERS" \
  || fail "O2 the gate's consumers are in namespaces '$gate', not '$WANT_CONSUMERS'"
[ "$ret_ring" = "foundation" ] && pass "O2 $RET is in ring foundation, with the instances it retires the owner logins of" \
  || fail "O2 $RET is in ring '$ret_ring', not foundation, where the instances it retires the owner logins of are"
for c in $WANT_CONSUMERS; do
  own="$(hrs "select((.spec.targetNamespace // .metadata.namespace) == \"$c\" and .spec.chart.spec.chart != \"bp-postgres\") | .metadata.name + \"@\" + (.metadata.labels[\"catalyst.openova.io/ring\"] // \"none\")" | words)"
  [ -n "$own" ] || { fail "O2 no HelmRelease of the kit installs namespace $c: the order cannot be checked"; continue; }
  for hr in $own; do
    h="${hr%@*}" ring="${hr##*@}"
    case "$ring" in
      foundation|provider|"$ret_ring")
        case " $deps " in
          *" $h "*) pass "O2 $RET waits for $h (namespace $c, ring $ring) to be Ready" ;;
          *) fail "O2 $RET does not depend on $h, which installs consumer namespace $c in ring $ring: the owner logins can retire before it runs on its static role" ;;
        esac ;;
      *)
        case " $deps " in
          *" $h "*) fail "O2 $RET depends on $h of ring $ring, which a sovereign-admin may switch off: a foundation release may not wait on it (ADR-0020, check-service-model G8)" ;;
          *) case " $gate " in
               *" $c "*) pass "O2 $h (namespace $c, ring $ring) is ordered by the gate's own check, not by dependsOn" ;;
               *) fail "O2 $h installs consumer namespace $c in ring $ring and the gate does not check it: the owner logins can retire before it runs on its static role" ;;
             esac ;;
        esac ;;
    esac
  done
done
for i in $INSTANCES; do
  case " $deps " in
    *" $i "*) pass "O2 $RET waits for instance $i to be Ready" ;;
    *) fail "O2 $RET does not depend on instance $i: the gate can pass before that instance has its static roles" ;;
  esac
done

# O3
who="$(hrs "select(.spec.dependsOn[] | .name == \"$RET\") | .metadata.name" | words)"
[ -z "$who" ] && pass "O3 no HelmRelease of the kit waits on $RET" \
  || fail "O3 $who depend on $RET: a fresh install would wait on the retirement"

# O4
v="$(yq ea "[select(.kind == \"HelmRelease\") | .spec.chart.spec.chart + \"@\" + (.spec.chart.spec.version | tostring) + \"@\" + .spec.chart.spec.sourceRef.name] | .[]" "$KIT/16c-bp-postgres-shared-b.yaml" | sort -u | tr '\n' ' ')"
case "$v" in
  "bp-postgres@"*"@bp-postgres ") pass "O4 the two releases of slot 16c pin one bp-postgres ($v)" ;;
  *) fail "O4 the releases of slot 16c pin '$v', not one version of bp-postgres from one source" ;;
esac

# O5
mname="$(yq '.retireGate.marker.name' "$CHART_DIR/values.yaml")"
mns="$(yq '.retireGate.marker.namespace' "$CHART_DIR/values.yaml")"
[ "$mns" = "flux-system" ] && [ "$mname" = "bp-postgres-shared-retired" ] && pass "O5 the gate writes ConfigMap flux-system/bp-postgres-shared-retired" \
  || fail "O5 the gate writes ConfigMap $mns/$mname, not flux-system/bp-postgres-shared-retired, which valuesFrom of slots 16a, 16c and 16d reads"
for i in $INSTANCES; do
  got="$(hrs "select(.metadata.name == \"$i\") | .metadata.namespace + \" \" + ([.spec.valuesFrom[] | select(.kind == \"ConfigMap\" and .name == \"$mname\") | .valuesKey + \"/\" + (.optional | tostring)] | join(\",\"))")"
  [ "$got" = "flux-system values.yaml/true" ] && pass "O5 $i reads the marker, key values.yaml, optional" \
    || fail "O5 $i reads the marker as '$got', not 'flux-system values.yaml/true': its owners never retire, or it waits on the marker"
done

# O6
REPO="$(cd "$KIT/../../.." && pwd)"
slot="$(grep -l "^  name: $RET\$" "$KIT"/*.yaml | sed -n 1p)"
slot="${slot##*/}"
for k in "$REPO"/clusters/_template/providers/*/kit/kustomization.yaml "$REPO"/clusters/_template/providers/*/kit-profiles/*/kustomization.yaml "$REPO"/tests/hermetic/handover/fixtures/kit/kustomization.yaml; do
  [ -f "$k" ] || continue
  files="$(sed -n 's#^  - .*bootstrap-kit/\([^/]*\.yaml\)$#\1#p' "$k")"
  rel="${k#"$REPO"/}"
  case " $(printf '%s' "$files" | tr '\n' ' ') " in *" $slot "*) ;; *) pass "O6 $rel does not list $slot"; continue ;; esac
  have="$(for f in $files; do yq ea '[select(.kind == "HelmRelease") | .metadata.name] | .[]' "$KIT/$f"; done | words)"
  miss=""
  for d in $deps; do case " $have " in *" $d "*) ;; *) miss="$miss $d" ;; esac; done
  [ -z "$miss" ] && pass "O6 $rel lists $slot and every release $RET depends on" \
    || fail "O6 $rel lists $slot but not the releases$miss that $RET depends on: it would wait for ever there"
done

if [ "$fails" -ne 0 ]; then
  printf '%d check(s) failed: the owner logins could retire before a consumer runs on its static role\n' "$fails"
  exit 1
fi
printf 'all checks passed\n'
