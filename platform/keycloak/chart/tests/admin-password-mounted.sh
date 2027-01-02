#!/usr/bin/env bash
# SEC-341 — the Keycloak pods read the admin password as a file mounted from
# the store; Secret keycloak-admin stays only for its readers outside them.
# The chart is rendered as kit slot 09 installs it (release and namespace
# keycloak, with the slot's annotation keycloak.statefulsetAnnotations), then
# StatefulSet keycloak is patched with the post-render of slot 09 (its JSON
# 6902 operations, applied by yq; another operation is refused).
#   M1  no pod of the Keycloak account names Secret keycloak-admin; only the
#       library's birth Job does, which copies it into the store.
#   M2  the StatefulSet mounts SecretProviderClass keycloak-admin and takes
#       ConfigMap keycloak-admin-file last in envFrom, which points Keycloak at
#       the mounted file; the projected volume keeps the database password.
#   M3  the realm import Job (the upstream Job's name, hook and account) reads
#       the password as the configtree file keycloak.password, no variable.
#   M4  that class reads the path the birth Job copies Secret keycloak-admin to.
#   M5  a fresh install and an upgrade end with one value in the store and in
#       the Secret: Helm renders no Secret, Password or PushSecret of it; the
#       seed Job writes the store from key admin-password of Secret
#       keycloak-admin (an earlier release's, kept by Helm) or, where it does
#       not exist, a new value; the ExternalSecret writes every key from that
#       one path. Two regions (the library's pushToPeers): no Job logs in at
#       the peer, whose OpenBao is reached over the cluster mesh alone
#       (connected after the primary's kit is Ready); the primary seeds its
#       own region, imports the realm and pushes the value into the peer's
#       store once (PushSecret); the secondary seeds nothing, imports nothing
#       (no realm import Job, no keycloak-sso-clients), reads the value and
#       copies it below mounted/ with a Job that has no deadline and waits for
#       the Secret; its Keycloak pods mount it through the post-render too.
#   M6  the password has no reader outside this chart (ADR-0069 took the
#       sso-bridge's copy away); configmap-sovereign-realm.yaml, the
#       host bridge of bp-catalyst-platform and crossregion/inputs.go of
#       catalyst-api no longer read it.
#   M7  M1 and M2 can fail: without the post-render the StatefulSet names the
#       Secret; the chart sets no annotation itself, and a StatefulSet without
#       it is left unchanged.
#   M8  tenant mode keeps Secret keycloak-admin and renders no store object;
#       the slot's annotation is refused there (no class to mount).
#   M9  keycloakAdminPasswordOverride is refused in sovereign mode.
#   M10 the realm import Job equals the upstream subchart's Job, with every
#       field of keycloak.keycloakConfigCli set to a probe value, but for
#       KEYCLOAK_PASSWORD (SPRING_CONFIG_IMPORT in its place) and the admin
#       volumes, in sovereign and in tenant mode.
#   M11 SEC-292, the slot's database values as Flux substitutes them: with the
#       shared database Keycloak logs in as static role keycloak_app or its
#       second login (they take turns when the password changes, SOV-664),
#       user name and password the files db-username and db-password of
#       SecretProviderClass keycloak-admin
#       (the copy path of namespace keycloak, account keycloak, database
#       keycloak); keycloak-admin-file, the last envFrom source, sets
#       KC_DB_USERNAME_FILE and KC_DB_PASSWORD_FILE; the pod template names the
#       login; the second patch of the post-render makes the owner's Secret
#       keycloak-database-secret an optional source; Reloader rolls on a new
#       version of the class. With Keycloak's own cluster none of it. The
#       path is openova.dbCopyPath of secrets-lib (a probe library's prefix
#       reaches it). One predicate, bp-keycloak.dbLogin: the db-login
#       annotation, the login and the password file agree with the shared
#       database, in sovereign mode without the slot's mount annotation and
#       outside sovereign mode.
#   M12 the upgrade: no value with a reader sits at keycloak-admin/e1 or /e2,
#       which earlier releases wrote; bp-sso-bridge's values read its reader
#       copies at the paths bp-keycloak's seed Job writes.
# Usage: tests/admin-password-mounted.sh [chart dir]. helm, jq and yq (CI:
# v4.44.3; plain selections and index access only).
set -euo pipefail
shopt -s inherit_errexit

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
SLOT="${SLOT:-$CHART_DIR/../../../clusters/_template/bootstrap-kit/09-keycloak.yaml}"
REPO="$(cd "$CHART_DIR/../../.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
FAIL=0
pass() { echo "  PASS  $1"; }
fail() { echo "  FAIL  $1"; FAIL=1; }
die() { echo "FAIL: $*" >&2; exit 1; }

[ -f "$SLOT" ] || die "no slot file at $SLOT (set SLOT)"
cd "$CHART_DIR"
if [ ! -f charts/secrets-lib-0.1.0.tgz ]; then helm dependency build >/dev/null; fi

render() { # OUT [helm flags...]
  local out="$1"
  shift
  helm template keycloak "$CHART_DIR" --namespace keycloak --set sovereignFQDN=hw00.omani.works "$@" >"$out" 2>"$out.err"
}
EXTDB=(--set keycloak.postgresql.enabled=false --set keycloak.externalDatabase.host=pg.test --set keycloak.externalDatabase.existingSecret=keycloak-database-secret)

# The post-render of the slot: kustomize patches of StatefulSet keycloak, each
# selected by an annotation, applied in their order.
NP="$(yq 'select(.kind == "HelmRelease") | .spec.postRenderers[0].kustomize.patches | length' "$SLOT")"
[ "$NP" -ge 1 ] || die "the slot has no post-render patch"
for ((j = 0; j < NP; j++)); do
  yq "select(.kind == \"HelmRelease\") | .spec.postRenderers[0].kustomize.patches[$j]" "$SLOT" >"$TMP/p$j.yaml"
  yq '.patch' "$TMP/p$j.yaml" >"$TMP/ops$j.yaml"
  [ "$(yq '.target.kind + "/" + .target.name' "$TMP/p$j.yaml")" = StatefulSet/keycloak ] || die "patch $j of the slot's post-render does not target StatefulSet keycloak"
  case "$(yq '.target.annotationSelector' "$TMP/p$j.yaml")" in *=*) ;; *) die "patch $j of the slot's post-render selects by no annotation" ;; esac
done
# The annotations the post-render selects, as the slot sets them (values
# keycloak.statefulsetAnnotations); a sovereign render below takes them (ANN).
# The first patch writes the annotation the SEC-292 patch selects by.
yq 'select(.kind == "HelmRelease") | {"keycloak": {"statefulsetAnnotations": .spec.values.keycloak.statefulsetAnnotations}}' "$SLOT" >"$TMP/ann.yaml"
ANN=(-f "$TMP/ann.yaml")

ptr() { # JSON pointer (~1 is /) -> yq path; refuses what this applier cannot read
  local p="$1" out="" tok
  case "$p" in /*) ;; *) return 1 ;; esac
  IFS=/ read -r -a toks <<<"${p#/}"
  for tok in "${toks[@]}"; do
    tok=${tok//\~1//}
    if [[ "$tok" =~ ^[0-9]+$ ]]; then out="$out[$tok]"
    elif [[ "$tok" =~ ^[A-Za-z0-9_./-]+$ ]]; then out="$out[\"$tok\"]"
    else return 1; fi
  done
  printf '.%s' "$out"
}
# postrender IN OUT: the StatefulSet keycloak of IN with the slot's patches,
# each applied in order, as kustomize does, when the target's annotation
# matches; every other document unchanged. OWN_CLUSTER is the value Flux puts for
# SOVEREIGN_KEYCLOAK_PG_OWN_CLUSTER in the patches: true, the slot's default, or
# false, the shared database, for which alone the SEC-292 patch applies.
postrender() {
  local in="$1" out="$2" n i j op path q sel last
  yq 'select(.kind == "StatefulSet" and .metadata.name == "keycloak")' "$in" >"$TMP/sts.yaml"
  yq 'select((.kind == "StatefulSet" and .metadata.name == "keycloak") | not)' "$in" >"$TMP/rest.yaml"
  for ((j = 0; j < NP; j++)); do
    sel="$(yq '.target.annotationSelector' "$TMP/p$j.yaml")"
    K="${sel%%=*}" V="${sel#*=}" yq '.metadata.annotations[strenv(K)] == strenv(V)' "$TMP/sts.yaml" >"$TMP/match"
    [ "$(cat "$TMP/match")" = true ] || continue
    n="$(yq 'length' "$TMP/ops$j.yaml")"
    for ((i = 0; i < n; i++)); do
      op="$(yq ".[$i].op" "$TMP/ops$j.yaml")"
      path="$(yq ".[$i].path" "$TMP/ops$j.yaml")"
      yq ".[$i].value" "$TMP/ops$j.yaml" | sed "s/\${SOVEREIGN_KEYCLOAK_PG_OWN_CLUSTER:=true}/${OWN_CLUSTER:-true}/g" >"$TMP/val.yaml"
      ! grep -q '\${' "$TMP/val.yaml" || die "post-render: the value at $path holds a substitution this test does not make"
      case "$op" in
        test)
          q="$(ptr "$path")" || die "post-render: cannot read path $path"
          [ "$(yq -o=json -I=0 "$q" "$TMP/sts.yaml")" = "$(yq -o=json -I=0 '.' "$TMP/val.yaml")" ] || return 1 ;;
        remove)
          q="$(ptr "$path")" || die "post-render: cannot read path $path"
          yq -i "del($q)" "$TMP/sts.yaml" ;;
        add)
          last="${path##*/}"
          if [ "$last" = - ]; then
            q="$(ptr "${path%/-}")" || die "post-render: cannot read path $path"
            yq -i "$q += [load(\"$TMP/val.yaml\")]" "$TMP/sts.yaml"
          elif [[ "$last" =~ ^[0-9]+$ ]]; then
            die "post-render: add at $path inserts into a list, which this applier does not read"
          else
            # A member of an object: the object must exist (else kustomize fails).
            q="$(ptr "${path%/*}")" || die "post-render: cannot read path $path"
            [ "$(yq "$q | tag" "$TMP/sts.yaml")" = '!!map' ] || return 1
            q="$(ptr "$path")" || die "post-render: cannot read path $path"
            yq -i "$q = load(\"$TMP/val.yaml\")" "$TMP/sts.yaml"
          fi ;;
        *) die "post-render: operation $op is not one this applier reads" ;;
      esac
    done
  done
  { cat "$TMP/rest.yaml"; echo "---"; cat "$TMP/sts.yaml"; } >"$out"
}
# names_admin RENDER: each workload that names Secret keycloak-admin, as
# <kind>/<name>/<account>, sorted.
names_admin() {
  yq -N 'select(.kind == "StatefulSet" or .kind == "Deployment" or .kind == "Job" or .kind == "DaemonSet" or .kind == "Pod")
    | select([.. | select(tag == "!!map") | select(.secretKeyRef.name == "keycloak-admin" or .secretRef.name == "keycloak-admin" or .secretName == "keycloak-admin" or (has("secret") and .secret.name == "keycloak-admin"))] | length > 0)
    | .kind + "/" + .metadata.name + "/" + (.spec.template.spec.serviceAccountName // .spec.serviceAccountName // "-")' "$1" | sort
}

echo "=== SEC-341 admin password mounted (bp-keycloak) ==="
render "$TMP/r.yaml" "${ANN[@]}" || die "the render failed: $(cat "$TMP/r.yaml.err")"
render "$TMP/x.yaml" "${ANN[@]}" "${EXTDB[@]}" || die "the render with an external database failed: $(cat "$TMP/x.yaml.err")"
postrender "$TMP/r.yaml" "$TMP/r.post.yaml" || die "the post-render's test operations fail on the chart's render"
postrender "$TMP/x.yaml" "$TMP/x.post.yaml" || die "the post-render's test operations fail on the render with an external database"
SA="$(yq 'select(.kind == "StatefulSet" and .metadata.name == "keycloak") | .spec.template.spec.serviceAccountName' "$TMP/r.post.yaml")"
[ -n "$SA" ] || die "the StatefulSet keycloak names no account"

echo "[M1] no pod of the Keycloak account names Secret keycloak-admin"
for f in r x; do
  names_admin "$TMP/$f.post.yaml" >"$TMP/$f.names"
  bad="$(grep -c "/$SA\$" "$TMP/$f.names" || true)"
  other="$(grep -v -c '^Job/keycloak-secrets-birth-[0-9a-f]\{10\}/keycloak-secrets-birth$' "$TMP/$f.names" || true)"
  if [ "$bad" = 0 ] && [ "$other" = 0 ] && [ "$(grep -c . "$TMP/$f.names" || true)" = 1 ]; then
    pass "M1 ($f) only $(cat "$TMP/$f.names") names it; no pod of account $SA does"
  else
    fail "M1 ($f) the workloads that name keycloak-admin: $(tr '\n' ' ' <"$TMP/$f.names")"
  fi
done

echo "[M2] the StatefulSet mounts the admin password and points Keycloak at it"
for f in r x; do
  yq -o=json 'select(.kind == "StatefulSet" and .metadata.name == "keycloak") | .spec.template.spec' "$TMP/$f.post.yaml" >"$TMP/$f.sts.json"
  if jq -e '
      ([.volumes[] | select(.name == "openova-admin") | .csi | .driver + "|" + (.readOnly | tostring) + "|" + .volumeAttributes.secretProviderClass] == ["secrets-store.csi.k8s.io|true|keycloak-admin"])
      and ([.containers[] | select(.name == "keycloak") | .volumeMounts[] | select(.name == "openova-admin") | .mountPath + "|" + (.readOnly | tostring)] == ["/var/run/secrets/openova|true"])
      and ([.containers[] | select(.name == "keycloak") | .envFrom[-1].configMapRef.name] == ["keycloak-admin-file"])
      and ([.volumes[] | select(.name == "keycloak-secrets") | .projected.sources[] | .secret.name] | length == 1)' "$TMP/$f.sts.json" >/dev/null; then
    pass "M2 ($f) CSI volume openova-admin at /var/run/secrets/openova, envFrom keycloak-admin-file last, one source left in keycloak-secrets"
  else
    fail "M2 ($f) the StatefulSet's volumes, mounts or envFrom are not as the post-render should leave them"
  fi
done
db="$(jq -r '[.volumes[] | select(.name == "keycloak-secrets") | .projected.sources[] | .secret.name] | join(",")' "$TMP/x.sts.json")"
[ "$db" = keycloak-database-secret ] && pass "M2 the projected volume keeps the database binding keycloak-database-secret" || fail "M2 the projected volume holds '$db'"
file="$(yq 'select(.kind == "ConfigMap" and .metadata.name == "keycloak-admin-file") | .data.KC_BOOTSTRAP_ADMIN_PASSWORD_FILE' "$TMP/r.yaml")"
objs="$(yq 'select(.kind == "SecretProviderClass" and .metadata.name == "keycloak-admin") | .spec.parameters.objects' "$TMP/r.yaml" | yq '[.[].objectName] | join(",")')"
[ "$file" = /var/run/secrets/openova/admin-password ] && [ "$objs" = "admin-password,keycloak.password" ] \
  && pass "M2 KC_BOOTSTRAP_ADMIN_PASSWORD_FILE is object admin-password of SecretProviderClass keycloak-admin" \
  || fail "M2 KC_BOOTSTRAP_ADMIN_PASSWORD_FILE '$file', objects '$objs'"

echo "[M3] the realm import Job reads the admin password as a file"
yq -o=json 'select(.kind == "Job" and .metadata.name == "keycloak-keycloak-config-cli")' "$TMP/r.post.yaml" >"$TMP/job.json"
dir="$(jq -r '[.spec.template.spec.containers[0].env[] | select(.name == "SPRING_CONFIG_IMPORT") | .value] | if length == 1 then .[0] else "" end' "$TMP/job.json" | sed -n 's#^configtree:\(/.*\)/$#\1#p')"
mv="$(jq -r --arg d "$dir" '[.spec.template.spec.containers[0].volumeMounts[] | select(.mountPath == $d) | .name] | join(",")' "$TMP/job.json")"
spc="$(jq -r --arg v "$mv" '[.spec.template.spec.volumes[] | select(.name == $v) | .csi.volumeAttributes.secretProviderClass] | join(",")' "$TMP/job.json")"
if [ -n "$dir" ] && [ "$spc" = keycloak-admin ] && jq -e --arg sa "$SA" '
    .metadata.annotations["helm.sh/hook"] == "post-install,post-upgrade,post-rollback"
    and .spec.template.spec.serviceAccountName == $sa
    and ([.spec.template.spec.containers[0].env[] | select(.name == "KEYCLOAK_PASSWORD")] | length == 0)' "$TMP/job.json" >/dev/null; then
  pass "M3 Job keycloak-keycloak-config-cli (hook, account $SA) imports configtree:$dir/, SecretProviderClass keycloak-admin, no KEYCLOAK_PASSWORD"
else
  fail "M3 the realm import Job does not read the admin password from SecretProviderClass keycloak-admin as a configtree (dir '$dir', volume '$mv', class '$spc')"
fi

echo "[M4] the mounted path is the path the birth Job writes"
spath="$(yq 'select(.kind == "SecretProviderClass" and .metadata.name == "keycloak-admin") | .spec.parameters.objects' "$TMP/r.yaml" | yq '[.[].secretPath] | unique | join(",")')"
birth="$(yq 'select(.kind == "Job" and (.metadata.name | test("-secrets-birth-[0-9a-f]{10}$"))) | .metadata.name' "$TMP/r.yaml")"
copy="$(B="$birth" yq 'select(.kind == "ConfigMap" and .metadata.name == strenv(B)) | .data.plan' "$TMP/r.yaml" | grep '/keycloak-admin/e2 0 0 /etc/secrets-birth/copy-[0-9]*/password self$' || true)"
vol="$(printf '%s' "$copy" | sed -n 's#.* /etc/secrets-birth/\(copy-[0-9]*\)/password self$#\1#p')"
src="$(B="$birth" V="$vol" yq 'select(.kind == "Job" and .metadata.name == strenv(B)) | .spec.template.spec.volumes[] | select(.name == strenv(V)) | .secret.secretName + "#" + .secret.items[0].key' "$TMP/r.yaml")"
if [ "$spath" = "mounted/data/${copy%% *}" ] && [ "${copy%% *}" = "keycloak/sa/$SA/keycloak-admin/e2" ] && [ "$src" = "keycloak-admin#password" ]; then
  pass "M4 $spath is the copy of key password of Secret keycloak-admin that $birth writes"
else
  fail "M4 SecretProviderClass path '$spath', birth copy line '$copy', its source '$src'"
fi

echo "[M5] one value in the store and in the Secret, on a fresh install and on an upgrade"
own="$(yq -N 'select((.kind == "Secret" and .metadata.name == "keycloak-admin") or ((.kind == "Password" or .kind == "PushSecret") and (.metadata.name | test("^keycloak-admin")))) | .kind + "/" + .metadata.name' "$TMP/r.yaml")"
[ -z "$own" ] && pass "M5 Helm renders no Secret keycloak-admin and no Password or PushSecret of it" || fail "M5 rendered: $own"
seed="$(yq 'select(.kind == "Job" and (.metadata.name | test("-secrets-seed-[0-9a-f]{10}$"))) | .metadata.name' "$TMP/r.yaml")"
# Since SEC-224 the seed Job seeds the pin broker's client secret as well
# (tests/pin-broker-secret-platform-only-5400.sh): the lines of keycloak-admin.
plan="$(S="$seed" yq 'select(.kind == "ConfigMap" and .metadata.name == strenv(S)) | .data.plan' "$TMP/r.yaml" | grep -v '^#' | grep -F keycloak-admin || true)"
SEEDED='openova/apps/keycloak/keycloak-admin/e2 32 0 seed:keycloak-admin/admin-password self'
[ -n "$seed" ] && [ "$plan" = "$SEEDED" ] \
  && pass "M5 $seed: the store's value is key admin-password of Secret keycloak-admin, or a new value only where that Secret does not exist; no reader copy is written from it" \
  || fail "M5 the seed Job '$seed' has the plan '$plan'"
role="$(yq 'select(.kind == "Role" and .metadata.name == "keycloak-secrets-birth-seed") | .rules[] | (.verbs | join(",")) + " " + (.resourceNames | join(","))' "$TMP/r.yaml")"
[ "$role" = "get catalyst-kc-sa-credentials,catalyst-pin-broker-credentials,keycloak-admin,organization-realms" ] && pass "M5 the seed Job may get Secret keycloak-admin and the seeds of the pin broker, catalyst-api-server and organization-realms, no other" || fail "M5 Role keycloak-secrets-birth-seed: '$role'"
yq -o=json 'select(.kind == "ExternalSecret" and .metadata.name == "keycloak-admin")' "$TMP/r.yaml" >"$TMP/es.json"
if jq -e -s 'length == 1 and (.[0] |
    .spec.target.name == "keycloak-admin" and .metadata.annotations["secrets.openova.io/register-id"] == "keycloak-admin"
    and ([.spec.data[] | .secretKey + "=" + .remoteRef.key + "#" + .remoteRef.property] == ["password=openova/apps/keycloak/keycloak-admin/e2#password"])
    and ([.spec.target.template.data | to_entries[] | select(.value != "{{ .password }}")] | length == 0)
    and (.spec.target.template.type // "Opaque") == "Opaque")' "$TMP/es.json" >/dev/null; then
  pass "M5 ExternalSecret keycloak-admin writes every key of Secret keycloak-admin from the path the seed Job writes"
else
  fail "M5 ExternalSecret keycloak-admin does not write Secret keycloak-admin from openova/apps/keycloak/keycloak-admin/e2 alone"
fi
REGIONS='[{"cloudRegion":"me-east-215-a"},{"cloudRegion":"me-east-215-b"}]'
printf "secretRegions:\n  selfRegion: me-east-215-a\n  regions: '%s'\n  regionRole: primary\n" "$REGIONS" >"$TMP/pri.yaml"
printf "secretRegions:\n  selfRegion: me-east-215-b\n  regions: '%s'\n  regionRole: secondary\n" "$REGIONS" >"$TMP/sec.yaml"
render "$TMP/a.yaml" "${ANN[@]}" -f "$TMP/pri.yaml" || die "the primary's render failed: $(cat "$TMP/a.yaml.err")"
render "$TMP/b.yaml" "${ANN[@]}" -f "$TMP/sec.yaml" || die "the secondary's render failed: $(cat "$TMP/b.yaml.err")"
# The lines of keycloak-admin: the plans hold the pin broker's and
# catalyst-api-server's too (SEC-224), and organization-realms' (ADR-0069). The
# secondary's seed Job seeds no value of its own.
pa="$(yq 'select(.kind == "ConfigMap" and (.metadata.name | test("-secrets-seed-[0-9a-f]{10}$"))) | .data.plan' "$TMP/a.yaml" | grep -v '^#' | grep -F keycloak-admin || true)"
sb="$(yq -N 'select(.kind == "ConfigMap" and (.metadata.name | test("-secrets-seed-[0-9a-f]{10}$"))) | .data.plan' "$TMP/b.yaml" | grep -v '^#' | grep -F keycloak-admin || true)"
eb="$(yq -N 'select(.kind == "ExternalSecret" and .metadata.name != "catalyst-pin-broker" and .metadata.name != "catalyst-api-server" and .metadata.name != "organization-realms") | .metadata.name' "$TMP/b.yaml")"
cb="$(yq -N 'select(.kind == "ConfigMap" and (.metadata.name | test("-secrets-birth-[0-9a-f]{10}$"))) | .data.plan' "$TMP/b.yaml" | grep -v '^#' | grep -F keycloak-admin || true)"
[ "$pa" = "$SEEDED" ] && [ -z "$sb" ] && [ "$eb" = keycloak-admin ] \
  && [ "$cb" = "keycloak/sa/$SA/keycloak-admin/e2 0 0 /etc/secrets-birth/copy-2/password self" ] \
  && pass "M5 two regions: the primary seeds its own region, the secondary seeds no value and writes no copy for a reader, reads (ExternalSecret keycloak-admin) and copies the Secret below mounted/" \
  || fail "M5 two regions: primary plan '$pa', secondary seed '$sb', secondary ExternalSecrets '$eb', secondary birth plan '$cb'"
# The cause of a fresh install that never converged: the primary's Jobs logged
# in at the peer's OpenBao before they wrote anything, and the peer is reached
# only over the cluster mesh, which the parent connects after the primary's kit
# is Ready (catalyst-api handler/phase1_watch.go, everyRegionInstalled).
yq -N 'select(.kind == "Job" and (.metadata.name | test("-secrets-(birth|seed)-[0-9a-f]{10}$"))) | .spec.template.spec.containers[0].env[] | select(.name == "PEERS") | .value' "$TMP/a.yaml" "$TMP/b.yaml" | grep . >"$TMP/peers" || true
yq -N 'select(.kind == "ConfigMap" and (.metadata.name | test("-secrets-(birth|seed)-[0-9a-f]{10}$"))) | .data.plan' "$TMP/a.yaml" "$TMP/b.yaml" | grep -v '^#' | awk 'NF >= 5 && $5 != "self"' >"$TMP/reach"
[ "$(grep -c . "$TMP/peers" || true)" = 0 ] && [ "$(grep -c . "$TMP/reach" || true)" = 0 ] \
  && pass "M5 two regions: no Job of either region logs in at the peer, and every plan line reaches its own region alone" \
  || fail "M5 two regions: a Job logs in at the peers ($(tr '\n' ' ' <"$TMP/peers")) or a plan line reaches them ($(tr '\n' ' ' <"$TMP/reach"))"
yq -o=json 'select(.kind == "PushSecret" and .metadata.name != "catalyst-pin-broker-e1" and .metadata.name != "catalyst-api-server-e1" and .metadata.name != "organization-realms-e1")' "$TMP/a.yaml" >"$TMP/push.json"
pb="$(yq -N 'select(.kind == "PushSecret") | .metadata.name' "$TMP/b.yaml")"
if [ -z "$pb" ] && jq -e -s 'length == 1 and (.[0] |
    .metadata.name == "keycloak-admin-e2" and .spec.updatePolicy == "IfNotExists" and .spec.deletionPolicy == "None"
    and .spec.selector.secret.name == "keycloak-admin"
    and ([.spec.secretStoreRefs[] | .kind + "/" + .name] == ["ClusterSecretStore/vault-me-east-215-b"])
    and ([.spec.data[] | .match.secretKey + "=" + .match.remoteRef.remoteKey + "#" + .match.remoteRef.property] == ["password=openova/apps/keycloak/keycloak-admin/e2#password"]))' "$TMP/push.json" >/dev/null; then
  pass "M5 two regions: PushSecret keycloak-admin-e2 of the primary writes key password of Secret keycloak-admin into the peer's store once, at the path the secondary's ExternalSecret reads"
else
  fail "M5 two regions: the primary's PushSecret is not the one copy of Secret keycloak-admin into vault-me-east-215-b (secondary PushSecrets '$pb')"
fi
# The secondary: one realm, imported by the primary; its Keycloak pods read the
# pushed password through a copy Job that waits for Secret keycloak-admin
# however late it lands (it comes over the mesh), with no deadline. The
# primary's birth Job has none either: it waits for its store to bind its
# ServiceAccount (secrets-lib birth.sh step 1).
imp() { yq -N 'select(.kind == "Job" and .metadata.name == "keycloak-keycloak-config-cli") | .metadata.name' "$1"; }
spcs() { yq -N 'select(.kind == "SecretProviderClass") | .metadata.name' "$1" | sort | tr '\n' ' '; }
bj="$(yq -N 'select(.kind == "Job" and (.metadata.name | test("-secrets-birth-[0-9a-f]{10}$")))' "$TMP/b.yaml")"
aj="$(yq -N 'select(.kind == "Job" and (.metadata.name | test("-secrets-birth-[0-9a-f]{10}$"))) | .spec.activeDeadlineSeconds' "$TMP/a.yaml")"
bdl="$(printf '%s\n' "$bj" | yq '.spec.activeDeadlineSeconds')"
bopt="$(printf '%s\n' "$bj" | yq '[.spec.template.spec.volumes[] | select(has("secret")) | .secret.secretName + "/" + (.secret.optional // false | tostring)] | join(",")')"
if [ "$(imp "$TMP/a.yaml")" = keycloak-keycloak-config-cli ] && [ -z "$(imp "$TMP/b.yaml")" ] \
   && [ "$(spcs "$TMP/a.yaml")" = "keycloak-admin keycloak-sso-clients " ] && [ "$(spcs "$TMP/b.yaml")" = "keycloak-admin " ] \
   && [ "$aj" = null ] && [ "$bdl" = null ] && [ "$bopt" = "catalyst-api-server/false,catalyst-pin-broker/false,keycloak-admin/false,organization-realms/false" ]; then
  pass "M5 two regions: the secondary renders no realm import Job and no keycloak-sso-clients; its birth Job only copies Secret keycloak-admin and the received values of catalyst-api-server, the pin broker and organization-realms (volumes that are not optional; the OpenBao listener CA is a ConfigMap volume) and has no deadline; the primary's has none either (it waits for its store to bind its ServiceAccount)"
else
  fail "M5 two regions: import Jobs '$(imp "$TMP/a.yaml")'/'$(imp "$TMP/b.yaml")', classes '$(spcs "$TMP/a.yaml")'/'$(spcs "$TMP/b.yaml")', deadlines '$aj'/'$bdl', secondary copy volumes '$bopt'"
fi
postrender "$TMP/b.yaml" "$TMP/b.post.yaml" || die "the post-render's test operations fail on the secondary's render"
names_admin "$TMP/b.post.yaml" >"$TMP/b.names"
[ "$(grep -c "/$SA\$" "$TMP/b.names" || true)" = 0 ] && [ "$(grep -c -x '^Job/keycloak-secrets-birth-[0-9a-f]\{10\}/keycloak-secrets-birth$' "$TMP/b.names" || true)" = 1 ] \
  && pass "M5 two regions: the secondary's Keycloak pods mount the password too (post-render); only its copy Job names Secret keycloak-admin" \
  || fail "M5 two regions: the secondary's workloads that name keycloak-admin: $(tr '\n' ' ' <"$TMP/b.names")"

echo "[M6] nothing outside this chart reads the administrator's password"
jq -r '.spec.target.template.data | keys[]' "$TMP/es.json" | sort >"$TMP/keys"
key_of() { # FILE LOOKUP KEYPATTERN: the key a reader takes from Secret keycloak-admin
  if grep -q -F -- "$2" "$1"; then grep -o -- "$3" "$1" | sed 's/.*"\(.*\)"/\1/' | sort -u; fi
}
# Since ADR-0069 the sso-bridge holds no copy of it; since SEC-224 the realm template, the host bridge and catalyst-api's copy to the followers
# (crossregion/inputs.go) no longer read Secret keycloak-admin.
realm="$(key_of "$CHART_DIR/templates/configmap-sovereign-realm.yaml" 'lookup "v1" "Secret" .Release.Namespace "keycloak-admin"' 'index \$stableAdmin\.data "[^"]*"')"
bridge="$(key_of "$REPO/products/catalyst/chart/templates/catalyst-keycloak-credentials-host-bridge.yaml" 'lookup "v1" "Secret" $stableNs "keycloak-admin"' 'index \$stable\.data "[^"]*"')"
copied="$(grep -c -F 'Name: "keycloak-admin"' "$REPO/products/catalyst/bootstrap/api/internal/crossregion/inputs.go" || true)"
readers="$(yq '.generatedSecrets.keycloak-admin.readers // [] | length' "$CHART_DIR/values.yaml")"
[ -z "$realm" ] && [ -z "$bridge" ] && [ "$copied" = 0 ] \
  && pass "M6 the realm template, the host bridge and crossregion/inputs.go no longer read Secret keycloak-admin" \
  || fail "M6 still reading Secret keycloak-admin: realm '$realm', host bridge '$bridge', inputs.go entries $copied"
[ "$readers" = 0 ] && ! grep -q 'keycloak-admin' "$REPO/platform/sso-bridge/chart/values.yaml" \
  && pass "M6 the value keycloak-admin has no reader, and the sso-bridge's values name none" \
  || fail "M6 the administrator's password has $readers readers in values.yaml, or the sso-bridge's values name keycloak-admin"

echo "[M7] the checks can fail"
names_admin "$TMP/r.yaml" >"$TMP/raw.names"
grep -q -x "StatefulSet/keycloak/$SA" "$TMP/raw.names" && pass "M7 without the post-render the StatefulSet names keycloak-admin (M1 can fail)" \
  || fail "M7 without the post-render: $(tr '\n' ' ' <"$TMP/raw.names")"
render "$TMP/old.yaml" || die "the render without the slot's annotation failed: $(cat "$TMP/old.yaml.err")"
postrender "$TMP/old.yaml" "$TMP/old.post.yaml" || die "the post-render applied to a StatefulSet without the annotation"
a="$(yq -o=json -I=0 'select(.kind == "StatefulSet" and .metadata.name == "keycloak")' "$TMP/old.yaml")"
b="$(yq -o=json -I=0 'select(.kind == "StatefulSet" and .metadata.name == "keycloak")' "$TMP/old.post.yaml")"
ann="$(yq -N 'select(.kind == "StatefulSet" and .metadata.name == "keycloak") | .metadata.annotations["bp-keycloak.openova.io/admin-password-mount"]' "$TMP/old.yaml")"
[ -n "$a" ] && [ "$a" = "$b" ] && [ "$ann" = null ] && pass "M7 the chart sets no annotation (the slot does), and a StatefulSet without it renders unchanged" \
  || fail "M7 the chart's own annotation '$ann', or the post-render changed a StatefulSet without the annotation"

echo "[M8] an Organization's Keycloak keeps the Secret"
render "$TMP/t.yaml" --set realmConfig.tenant.enabled=true --set realmConfig.tenant.subdomain=acme \
  --set realmConfig.tenant.realmName=org-acme --set realmConfig.tenant.parentDomain=omani.homes \
  || die "the tenant render failed: $(cat "$TMP/t.yaml.err")"
keep="$(yq 'select(.kind == "Secret" and .metadata.name == "keycloak-admin") | .metadata.annotations["helm.sh/resource-policy"]' "$TMP/t.yaml")"
store="$(yq -N 'select(.kind == "SecretProviderClass" or .kind == "ExternalSecret" or .kind == "SecretStore" or (.kind == "Job" and (.metadata.name | test("-secrets-(birth|seed)-[0-9a-f]{10}$")))) | .kind + "/" + .metadata.name' "$TMP/t.yaml")"
csi="$(yq -N '.. | select(tag == "!!map" and has("csi")) | .name' "$TMP/t.yaml")"
ref="$(yq 'select(.kind == "Job" and .metadata.name == "keycloak-keycloak-config-cli") | .spec.template.spec.volumes[] | select(.name == "openova-admin") | .secret.secretName + "/" + .secret.items[0].key + ">" + .secret.items[0].path' "$TMP/t.yaml")"
[ "$keep" = keep ] && [ -z "$store" ] && [ -z "$csi" ] && [ "$ref" = "keycloak-admin/admin-password>keycloak.password" ] \
  && pass "M8 tenant mode: Secret keycloak-admin (keep), the Job reads it as its configtree file, no store or CSI object" \
  || fail "M8 tenant mode: keep '$keep', store objects '$store', CSI '$csi', the Job's admin volume '$ref'"
TENANT=(--set realmConfig.tenant.enabled=true --set realmConfig.tenant.subdomain=acme --set realmConfig.tenant.realmName=org-acme --set realmConfig.tenant.parentDomain=omani.homes)
if ! render "$TMP/ta.yaml" "${ANN[@]}" "${TENANT[@]}" && grep -q 'outside sovereign mode the chart renders no such class' "$TMP/ta.yaml.err"; then
  pass "M8 the annotation the post-render selects is refused in tenant mode, which renders no SecretProviderClass keycloak-admin"
else
  fail "M8 the annotation is not refused in tenant mode: $(cat "$TMP/ta.yaml.err")"
fi

echo "[M9] the override is refused in sovereign mode"
if ! render "$TMP/o.yaml" "${ANN[@]}" --set keycloakAdminPasswordOverride=pinned && grep -q 'keycloakAdminPasswordOverride is set, but in sovereign mode' "$TMP/o.yaml.err"; then
  pass "M9 refused, naming the store's value"
else
  fail "M9 not refused for its reason: $(cat "$TMP/o.yaml.err")"
fi

echo "[M10] the realm import Job is the upstream Job, field for field, but for the password"
# Both Jobs rendered side by side (the upstream one switched on), with every
# field of keycloak.keycloakConfigCli that the upstream Job reads set to a probe
# value: after the password's own lines are taken out of each, they are equal.
UP=(--set keycloak.keycloakConfigCli.enabled=true --set-string keycloak.keycloakConfigCli.podAnnotations.probe=a
  --set-string keycloak.keycloakConfigCli.podLabels.probe=l --set-string keycloak.keycloakConfigCli.nodeSelector.probe=n
  --set 'keycloak.keycloakConfigCli.tolerations[0].key=probe' --set 'keycloak.keycloakConfigCli.tolerations[0].operator=Exists'
  --set keycloak.keycloakConfigCli.extraEnvVarsCM=probe-cm --set keycloak.keycloakConfigCli.extraEnvVarsSecret=probe-secret
  --set keycloak.keycloakConfigCli.image.digest=sha256:0000000000000000000000000000000000000000000000000000000000000000
  --set keycloak.keycloakConfigCli.image.pullPolicy=Always --set-string keycloak.keycloakConfigCli.annotations.probe=x
  --set 'keycloak.keycloakConfigCli.hostAliases[0].ip=10.0.0.1' --set 'keycloak.keycloakConfigCli.hostAliases[0].hostnames[0]=probe'
  --set 'keycloak.keycloakConfigCli.initContainers[0].name=probe' --set 'keycloak.keycloakConfigCli.initContainers[0].image=probe'
  --set 'keycloak.keycloakConfigCli.extraVolumes[0].name=probe' --set 'keycloak.keycloakConfigCli.extraVolumes[0].emptyDir.medium=Memory'
  --set 'keycloak.keycloakConfigCli.extraVolumeMounts[0].name=probe' --set 'keycloak.keycloakConfigCli.extraVolumeMounts[0].mountPath=/probe'
  --set keycloak.keycloakConfigCli.automountServiceAccountToken=false)
srcdoc() { awk -v s="# Source: $2" '/^---/ { on = 0; next } $0 == s { on = 1; next } on' "$1"; }
OURS='del(.spec.template.spec.containers[0].env[] | select(.name == "SPRING_CONFIG_IMPORT")) | del(.spec.template.spec.containers[0].volumeMounts[] | select(.name == "openova-admin" or .name == "openova-sso-clients")) | del(.spec.template.spec.volumes[] | select(.name == "openova-admin" or .name == "openova-sso-clients"))'
for m in sovereign tenant; do
  if [ "$m" = sovereign ]; then render "$TMP/u.yaml" "${ANN[@]}" "${UP[@]}" || die "the render with the upstream Job failed: $(cat "$TMP/u.yaml.err")"
  else render "$TMP/u.yaml" "${TENANT[@]}" "${UP[@]}" || die "the tenant render with the upstream Job failed: $(cat "$TMP/u.yaml.err")"; fi
  srcdoc "$TMP/u.yaml" bp-keycloak/charts/keycloak/templates/keycloak-config-cli-job.yaml >"$TMP/up.yaml"
  srcdoc "$TMP/u.yaml" bp-keycloak/templates/keycloak-config-cli-job.yaml >"$TMP/our.yaml"
  yq '[.spec.template.spec.containers[0].env[].name] | join(",")' "$TMP/up.yaml" | sed 's/KEYCLOAK_PASSWORD/SPRING_CONFIG_IMPORT/' >"$TMP/up.env"
  yq '[.spec.template.spec.containers[0].env[].name] | join(",")' "$TMP/our.yaml" >"$TMP/our.env"
  yq -o=json -I=0 'del(.spec.template.spec.containers[0].env[] | select(.name == "KEYCLOAK_PASSWORD")) | sort_keys(..)' "$TMP/up.yaml" >"$TMP/up.json"
  yq -o=json -I=0 "$OURS | sort_keys(..)" "$TMP/our.yaml" >"$TMP/our.json"
  probes="$(grep -o -F probe "$TMP/our.json" | grep -c . || true)"
  if [ -s "$TMP/up.json" ] && cmp -s "$TMP/up.json" "$TMP/our.json" && cmp -s "$TMP/up.env" "$TMP/our.env" && [ "$probes" -ge 10 ] \
     && grep -q -F '"automountServiceAccountToken":false' "$TMP/our.json" && grep -q -F '@sha256:0000' "$TMP/our.json"; then
    pass "M10 ($m) equal to the upstream Job but for KEYCLOAK_PASSWORD (SPRING_CONFIG_IMPORT in its place) and the admin volumes; $probes probe values carried"
  else
    fail "M10 ($m) the chart's Job differs from the upstream Job beyond the password: $(diff <(tr ',' '\n' <"$TMP/up.json") <(tr ',' '\n' <"$TMP/our.json") | sed -n '1,8p' | tr '\n' ' ')"
  fi
done

echo "[M11] SEC-292: with the shared database Keycloak logs in as its static role"
# The slot's database values, StatefulSet annotations and patches as Flux
# substitutes them: the shared database (OWN_CLUSTER false) and Keycloak's own cluster.
kitdb() { # OWN_CLUSTER OUT
  yq 'select(.kind == "HelmRelease") | {"keycloak": {"statefulsetAnnotations": .spec.values.keycloak.statefulsetAnnotations, "postgresql": .spec.values.keycloak.postgresql, "externalDatabase": .spec.values.keycloak.externalDatabase}} | ... comments = ""' "$SLOT" \
    | sed -e "s/\${SOVEREIGN_KEYCLOAK_PG_OWN_CLUSTER:=true}/$1/g" -e 's/\${SOVEREIGN_KEYCLOAK_PG_HOST:=\([^}]*\)}/\1/g' >"$2"
  ! grep -q '\${' "$2" || die "the slot's database values hold a substitution this test does not make: $(grep '\${' "$2")"
}
kitdb false "$TMP/kit-shared.yaml"
kitdb true "$TMP/kit-own.yaml"
render "$TMP/sh.yaml" -f "$TMP/kit-shared.yaml" || die "the render with the shared database failed: $(cat "$TMP/sh.yaml.err")"
render "$TMP/ow.yaml" -f "$TMP/kit-own.yaml" || die "the render with Keycloak's own cluster failed: $(cat "$TMP/ow.yaml.err")"
OWN_CLUSTER=false postrender "$TMP/sh.yaml" "$TMP/sh.post.yaml" || die "the post-render's test operations fail on the render with the shared database"
OWN_CLUSTER=true postrender "$TMP/ow.yaml" "$TMP/ow.post.yaml" || die "the post-render's test operations fail on the render with Keycloak's own cluster"
cmdata() { yq -o=json -I=0 'select(.kind == "ConfigMap" and .metadata.name == "keycloak-admin-file") | .data' "$1"; }
dbobj() { yq 'select(.kind == "SecretProviderClass" and .metadata.name == "keycloak-admin") | .spec.parameters.objects' "$1" | yq -o=json -I=0 '[.[] | select(.objectName == "db-username" or .objectName == "db-password")]'; }
stsq() { yq 'select(.kind == "StatefulSet" and .metadata.name == "keycloak")' "$1" | yq -o=json -I=0 "$2"; }
want_cm='{"KC_BOOTSTRAP_ADMIN_PASSWORD_FILE":"/var/run/secrets/openova/admin-password","KC_DB_USERNAME_FILE":"/var/run/secrets/openova/db-username","KC_DB_PASSWORD_FILE":"/var/run/secrets/openova/db-password"}'
[ "$(cmdata "$TMP/sh.yaml")" = "$want_cm" ] && pass "M11 ConfigMap keycloak-admin-file names the mounted files db-username and db-password" \
  || fail "M11 ConfigMap keycloak-admin-file holds $(cmdata "$TMP/sh.yaml")"
want_obj='[{"objectName":"db-username","secretPath":"secret/data/openova/apps/shared-data/db.static/keycloak/keycloak/keycloak","secretKey":"username"},{"objectName":"db-password","secretPath":"secret/data/openova/apps/shared-data/db.static/keycloak/keycloak/keycloak","secretKey":"password"}]'
[ "$(dbobj "$TMP/sh.yaml")" = "$want_obj" ] && [ "$SA" = keycloak ] \
  && pass "M11 SecretProviderClass keycloak-admin mounts db-username and db-password from the copy of namespace keycloak, account keycloak, database keycloak" \
  || fail "M11 the objects of the login are $(dbobj "$TMP/sh.yaml"), the account $SA"
# The whole entry of slot 16a that writes that copy: the role keycloak_app is a
# member of the database's owner keycloak (setRole), so the objects Keycloak's
# sessions create belong to the owner.
HUB="$(dirname "$SLOT")/16a-bp-postgres-shared.yaml"
hubkc="$(yq 'select(.kind == "HelmRelease" and .metadata.name == "bp-postgres-shared")' "$HUB" | yq -o=json -I=0 '[.spec.values.databaseCredentials.static[] | select(.namespace == "keycloak")]' -)"
[ "$hubkc" = '[{"serviceAccount":"keycloak","namespace":"keycloak","database":"keycloak","role":"keycloak_app","setRole":"keycloak"}]' ] \
  && pass "M11 slot 16a's whole static entry of namespace keycloak: account keycloak, database keycloak, role keycloak_app, setRole keycloak" \
  || fail "M11 slot 16a's static entries of namespace keycloak are $hubkc"
# The path is the library's, not a copy of its format: a copy of the chart
# whose secrets-lib prefixes openova.dbCopyPath with lib-probe/ renders the
# prefix (a hand-written path in bp-keycloak.dbCopyPath does not).
cp -r "$CHART_DIR" "$TMP/libchart"
rm "$TMP/libchart/charts/secrets-lib-0.1.0.tgz"
tar -xzf "$CHART_DIR/charts/secrets-lib-0.1.0.tgz" -C "$TMP/libchart/charts"
sed -i 's|{{- printf "secret/data/%s" (include "openova.dbCopyKey"|lib-probe/&|' "$TMP/libchart/charts/secrets-lib/templates/_db-regions.tpl"
helm template keycloak "$TMP/libchart" --namespace keycloak --set sovereignFQDN=hw00.omani.works -f "$TMP/kit-shared.yaml" >"$TMP/lib.yaml" 2>"$TMP/lib.yaml.err" || die "the render with the probe library failed: $(cat "$TMP/lib.yaml.err")"
[ "$(dbobj "$TMP/lib.yaml")" = "${want_obj//secret\/data/lib-probe/secret/data}" ] \
  && pass "M11 the path of both is openova.dbCopyPath of secrets-lib (the probe library's prefix reaches the class)" \
  || fail "M11 the path of both does not follow openova.dbCopyPath of secrets-lib: $(dbobj "$TMP/lib.yaml")"
envdb="$(stsq "$TMP/sh.post.yaml" '[.spec.template.spec.containers[] | select(.name == "keycloak") | .env[] | select(.name | test("^KC_DB_(USERNAME|PASSWORD)"))] | length')"
last="$(stsq "$TMP/sh.post.yaml" '.spec.template.spec.containers[] | select(.name == "keycloak") | .envFrom[-1].configMapRef.name')"
[ "$envdb" = 0 ] && [ "$last" = '"keycloak-admin-file"' ] \
  && pass "M11 no env entry sets KC_DB_USERNAME or KC_DB_PASSWORD*, and keycloak-admin-file is the last envFrom source, so its two lines win" \
  || fail "M11 env entries of KC_DB_: $envdb, last envFrom source $last"
[ "$(stsq "$TMP/sh.post.yaml" '.spec.template.metadata.annotations["secrets.openova.io/db-login"]')" = '"keycloak_app"' ] \
  && pass "M11 the pod template names the static login keycloak_app (the retire gate reads it)" \
  || fail "M11 the pod's db-login annotation is $(stsq "$TMP/sh.post.yaml" '.spec.template.metadata.annotations["secrets.openova.io/db-login"]')"
src="$(stsq "$TMP/sh.post.yaml" '[.spec.template.spec.volumes[] | select(.name == "keycloak-secrets") | .projected.sources[] | .secret.name + "/" + (.secret.optional // false | tostring)]')"
csi="$(stsq "$TMP/sh.post.yaml" '[.spec.template.spec.volumes[] | select(.name == "openova-admin") | .csi.volumeAttributes.secretProviderClass]')"
[ "$src" = '["keycloak-database-secret/true"]' ] && [ "$csi" = '["keycloak-admin"]' ] \
  && pass "M11 after the post-render the owner's Secret keycloak-database-secret is an optional source and the class is mounted" \
  || fail "M11 projected sources $src, CSI classes $csi"
db="$(stsq "$TMP/sh.post.yaml" '.metadata.annotations["bp-keycloak.openova.io/database"]') $(stsq "$TMP/ow.post.yaml" '.metadata.annotations["bp-keycloak.openova.io/database"]')"
[ "$db" = '"own-cluster-false" "own-cluster-true"' ] \
  && pass "M11 the first patch writes the annotation the second selects by, from the slot's switch" \
  || fail "M11 the annotation bp-keycloak.openova.io/database is $db (shared database, own cluster)"
[ "$(stsq "$TMP/sh.post.yaml" '.metadata.annotations["secretproviderclass.reloader.stakater.com/reload"]')" = '"keycloak-admin"' ] \
  && pass "M11 Reloader rolls the StatefulSet on a new version of SecretProviderClass keycloak-admin" \
  || fail "M11 the Reloader annotation is $(stsq "$TMP/sh.post.yaml" '.metadata.annotations["secretproviderclass.reloader.stakater.com/reload"]')"
src="$(stsq "$TMP/ow.post.yaml" '[.spec.template.spec.volumes[] | select(.name == "keycloak-secrets") | .projected.sources[] | select(.secret.optional == true)] | length')"
[ "$(cmdata "$TMP/ow.yaml")" = '{"KC_BOOTSTRAP_ADMIN_PASSWORD_FILE":"/var/run/secrets/openova/admin-password"}' ] && [ "$(dbobj "$TMP/ow.yaml")" = '[]' ] \
  && [ "$(stsq "$TMP/ow.post.yaml" '.spec.template.metadata.annotations["secrets.openova.io/db-login"]')" = '""' ] && [ "$src" = 0 ] \
  && pass "M11 Keycloak's own cluster: no KC_DB_ line, no object of the login, an empty db-login, no optional source" \
  || fail "M11 Keycloak's own cluster: ConfigMap $(cmdata "$TMP/ow.yaml"), objects $(dbobj "$TMP/ow.yaml"), optional sources $src"
# One predicate, bp-keycloak.dbLogin: with the external database the pod's
# db-login annotation names the static role, ConfigMap keycloak-admin-file
# reads its user name from a file and the class mounts both files, in each mode: the
# kit's shared database, sovereign mode without the slot's mount annotation
# (no post-render mounts the class or the file) and outside sovereign mode.
render "$TMP/sv.yaml" "${EXTDB[@]}" || die "the sovereign render with the external database failed: $(cat "$TMP/sv.yaml.err")"
render "$TMP/te.yaml" "${EXTDB[@]}" "${TENANT[@]}" || die "the render outside sovereign mode with the external database failed: $(cat "$TMP/te.yaml.err")"
login3() { # FILE -> annotation|KC_DB_USERNAME_FILE|objects of the login
  printf '%s|%s|%s' "$(yq ea '[select(.kind == "StatefulSet" and .metadata.name == "keycloak") | .spec.template.metadata.annotations["secrets.openova.io/db-login"]] | .[0] // "-"' "$1")" \
    "$(yq ea '[select(.kind == "ConfigMap" and .metadata.name == "keycloak-admin-file") | .data.KC_DB_USERNAME_FILE] | .[0] // "-"' "$1")" \
    "$(yq ea '[select(.kind == "SecretProviderClass" and .metadata.name == "keycloak-admin") | .spec.parameters.objects | from_yaml | .[] | select(.objectName == "db-username" or .objectName == "db-password")] | length' "$1")"
}
while read -r f want; do
  got="$(login3 "$TMP/$f.yaml")"
  [ "$got" = "$want" ] && pass "M11 one predicate ($f): the annotation, the file of the user name and the objects of the login are '$got'" \
    || fail "M11 one predicate ($f): annotation|file of the user name|objects of the login are '$got', want '$want'"
done <<'EOF'
sh keycloak_app|/var/run/secrets/openova/db-username|2
sv |-|0
te |-|0
EOF

echo "[M12] an upgrade, and the epochs bp-sso-bridge reads (SEC-224)"
# SEC-341 shipped openova/apps/keycloak/keycloak-admin/e1 without a reader and
# SEC-224 shipped e2 with one. The seed Job refuses a reader ADDED to a value
# that is present ("raise the epoch", secrets-lib step 2) and writes nothing at
# all, so neither path may carry a reader now; a reader taken away is no line.
S="$seed" yq 'select(.kind == "ConfigMap" and .metadata.name == strenv(S)) | .data.plan' "$TMP/r.yaml" | grep -v '^#' >"$TMP/seedplan"
awk '$4 !~ /^reader:/ {v = $1} $4 ~ /^reader:/ {print v}' "$TMP/seedplan" | sort -u >"$TMP/withreaders"
if grep -q '/keycloak-admin/' "$TMP/withreaders"; then
  fail "M12 keycloak-admin has a reader (values with readers: $(tr '\n' ' ' <"$TMP/withreaders"))"
elif [ -s "$TMP/withreaders" ]; then
  pass "M12 keycloak-admin, which installed Sovereigns hold at e1 or e2, carries no reader"
else
  fail "M12 the seed plan names no value with a reader at all"
fi
# bp-sso-bridge reads each of its reader copies at the epoch its values name;
# the seed Job writes them at bp-keycloak's epochs. Another epoch on either side
# reads a path nobody writes.
want="$(yq '.generatedSecrets | to_entries[] | select(.value.source == "external") | "openova/apps/sso-bridge/" + .key + "/e" + (.value.epoch | tostring)' "$REPO/platform/sso-bridge/chart/values.yaml" | sort)"
got="$(awk '$4 ~ /^reader:bp-sso-bridge:/ {print $1}' "$TMP/seedplan" | sort)"
[ -n "$want" ] && [ "$want" = "$got" ] \
  && pass "M12 bp-sso-bridge reads its reader copies at the paths the seed Job writes: $(printf '%s' "$got" | tr '\n' ' ')" \
  || fail "M12 bp-sso-bridge reads '$(printf '%s' "$want" | tr '\n' ' ')', the seed Job writes '$(printf '%s' "$got" | tr '\n' ' ')'"

[ "$FAIL" = 0 ] || { echo "FAIL: SEC-341 admin password mounted"; exit 1; }
echo "PASS: SEC-341 admin password mounted"
