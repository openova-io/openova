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
#   M6  the Secret keeps the keys its readers outside the pods read, named from
#       their files (configmap-sovereign-realm.yaml, the host bridge of
#       bp-catalyst-platform, crossregion/inputs.go of catalyst-api).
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

# The post-render of the slot: one kustomize patch of StatefulSet keycloak.
yq 'select(.kind == "HelmRelease") | .spec.postRenderers[0].kustomize.patches[0]' "$SLOT" >"$TMP/p.yaml"
yq '.patch' "$TMP/p.yaml" >"$TMP/ops.yaml"
# The annotation the post-render selects, as the slot sets it (values
# keycloak.statefulsetAnnotations); a sovereign render below takes it (ANN).
yq 'select(.kind == "HelmRelease") | {"keycloak": {"statefulsetAnnotations": .spec.values.keycloak.statefulsetAnnotations}}' "$SLOT" >"$TMP/ann.yaml"
ANN=(-f "$TMP/ann.yaml")
sel="$(yq '.target.annotationSelector' "$TMP/p.yaml")"
[ "$(yq '.target.kind + "/" + .target.name' "$TMP/p.yaml")" = StatefulSet/keycloak ] || die "the slot's post-render does not target StatefulSet keycloak"
case "$sel" in *=*) ;; *) die "the slot's post-render selects by no annotation ('$sel')" ;; esac

ptr() { # JSON pointer -> yq path; refuses what this applier cannot read
  local p="$1" out="" tok
  case "$p" in /*) ;; *) return 1 ;; esac
  IFS=/ read -r -a toks <<<"${p#/}"
  for tok in "${toks[@]}"; do
    if [[ "$tok" =~ ^[0-9]+$ ]]; then out="$out[$tok]"
    elif [[ "$tok" =~ ^[A-Za-z0-9_.-]+$ ]]; then out="$out[\"$tok\"]"
    else return 1; fi
  done
  printf '.%s' "$out"
}
# postrender IN OUT: the StatefulSet keycloak of IN with the slot's patch,
# applied as kustomize does when the target's annotation matches; every other
# document unchanged.
postrender() {
  local in="$1" out="$2" n i op path q
  yq 'select(.kind == "StatefulSet" and .metadata.name == "keycloak")' "$in" >"$TMP/sts.yaml"
  yq 'select((.kind == "StatefulSet" and .metadata.name == "keycloak") | not)' "$in" >"$TMP/rest.yaml"
  K="${sel%%=*}" V="${sel#*=}" yq '.metadata.annotations[strenv(K)] == strenv(V)' "$TMP/sts.yaml" >"$TMP/match"
  if [ "$(cat "$TMP/match")" = true ]; then
    n="$(yq 'length' "$TMP/ops.yaml")"
    for ((i = 0; i < n; i++)); do
      op="$(yq ".[$i].op" "$TMP/ops.yaml")"
      path="$(yq ".[$i].path" "$TMP/ops.yaml")"
      yq ".[$i].value" "$TMP/ops.yaml" >"$TMP/val.yaml"
      case "$op" in
        test)
          q="$(ptr "$path")" || die "post-render: cannot read path $path"
          [ "$(yq -o=json -I=0 "$q" "$TMP/sts.yaml")" = "$(yq -o=json -I=0 '.' "$TMP/val.yaml")" ] || return 1 ;;
        remove)
          q="$(ptr "$path")" || die "post-render: cannot read path $path"
          yq -i "del($q)" "$TMP/sts.yaml" ;;
        add)
          case "$path" in */-) ;; *) die "post-render: add at $path is not an append, which this applier does not read" ;; esac
          q="$(ptr "${path%/-}")" || die "post-render: cannot read path $path"
          yq -i "$q += [load(\"$TMP/val.yaml\")]" "$TMP/sts.yaml" ;;
        *) die "post-render: operation $op is not one this applier reads" ;;
      esac
    done
  fi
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
  other="$(grep -v -c '^Job/secrets-birth-[0-9a-f]\{10\}/keycloak-secrets-birth$' "$TMP/$f.names" || true)"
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
birth="$(yq 'select(.kind == "Job" and (.metadata.name | test("^secrets-birth-[0-9a-f]{10}$"))) | .metadata.name' "$TMP/r.yaml")"
copy="$(B="$birth" yq 'select(.kind == "ConfigMap" and .metadata.name == strenv(B)) | .data.plan' "$TMP/r.yaml" | grep ' /etc/secrets-birth/copy-[0-9]*/password self$' || true)"
vol="$(printf '%s' "$copy" | sed -n 's#.* /etc/secrets-birth/\(copy-[0-9]*\)/password self$#\1#p')"
src="$(B="$birth" V="$vol" yq 'select(.kind == "Job" and .metadata.name == strenv(B)) | .spec.template.spec.volumes[] | select(.name == strenv(V)) | .secret.secretName + "#" + .secret.items[0].key' "$TMP/r.yaml")"
if [ "$spath" = "mounted/data/${copy%% *}" ] && [ "${copy%% *}" = "keycloak/sa/$SA/keycloak-admin/e1" ] && [ "$src" = "keycloak-admin#password" ]; then
  pass "M4 $spath is the copy of key password of Secret keycloak-admin that $birth writes"
else
  fail "M4 SecretProviderClass path '$spath', birth copy line '$copy', its source '$src'"
fi

echo "[M5] one value in the store and in the Secret, on a fresh install and on an upgrade"
own="$(yq -N 'select((.kind == "Secret" and .metadata.name == "keycloak-admin") or ((.kind == "Password" or .kind == "PushSecret") and (.metadata.name | test("^keycloak-admin")))) | .kind + "/" + .metadata.name' "$TMP/r.yaml")"
[ -z "$own" ] && pass "M5 Helm renders no Secret keycloak-admin and no Password or PushSecret of it" || fail "M5 rendered: $own"
seed="$(yq 'select(.kind == "Job" and (.metadata.name | test("^secrets-seed-[0-9a-f]{10}$"))) | .metadata.name' "$TMP/r.yaml")"
plan="$(S="$seed" yq 'select(.kind == "ConfigMap" and .metadata.name == strenv(S)) | .data.plan' "$TMP/r.yaml" | grep -v '^#' | grep . || true)"
[ -n "$seed" ] && [ "$plan" = "openova/apps/keycloak/keycloak-admin/e1 32 0 seed:keycloak-admin/admin-password self" ] \
  && pass "M5 $seed: the store's value is key admin-password of Secret keycloak-admin, or a new value only where that Secret does not exist" \
  || fail "M5 the seed Job '$seed' has the plan '$plan'"
role="$(yq 'select(.kind == "Role" and .metadata.name == "keycloak-secrets-birth-seed") | .rules[] | (.verbs | join(",")) + " " + (.resourceNames | join(","))' "$TMP/r.yaml")"
[ "$role" = "get keycloak-admin" ] && pass "M5 the seed Job may get Secret keycloak-admin and no other" || fail "M5 Role keycloak-secrets-birth-seed: '$role'"
yq -o=json 'select(.kind == "ExternalSecret" and .metadata.name == "keycloak-admin")' "$TMP/r.yaml" >"$TMP/es.json"
if jq -e -s 'length == 1 and (.[0] |
    .spec.target.name == "keycloak-admin" and .metadata.annotations["secrets.openova.io/register-id"] == "keycloak-admin"
    and ([.spec.data[] | .secretKey + "=" + .remoteRef.key + "#" + .remoteRef.property] == ["password=openova/apps/keycloak/keycloak-admin/e1#password"])
    and ([.spec.target.template.data | to_entries[] | select(.value != "{{ .password }}")] | length == 0)
    and (.spec.target.template.type // "Opaque") == "Opaque")' "$TMP/es.json" >/dev/null; then
  pass "M5 ExternalSecret keycloak-admin writes every key of Secret keycloak-admin from the path the seed Job writes"
else
  fail "M5 ExternalSecret keycloak-admin does not write Secret keycloak-admin from openova/apps/keycloak/keycloak-admin/e1 alone"
fi
REGIONS='[{"cloudRegion":"me-east-215-a"},{"cloudRegion":"me-east-215-b"}]'
printf "secretRegions:\n  selfRegion: me-east-215-a\n  regions: '%s'\n  regionRole: primary\n" "$REGIONS" >"$TMP/pri.yaml"
printf "secretRegions:\n  selfRegion: me-east-215-b\n  regions: '%s'\n  regionRole: secondary\n" "$REGIONS" >"$TMP/sec.yaml"
render "$TMP/a.yaml" "${ANN[@]}" -f "$TMP/pri.yaml" || die "the primary's render failed: $(cat "$TMP/a.yaml.err")"
render "$TMP/b.yaml" "${ANN[@]}" -f "$TMP/sec.yaml" || die "the secondary's render failed: $(cat "$TMP/b.yaml.err")"
pa="$(yq 'select(.kind == "ConfigMap" and (.metadata.name | test("^secrets-seed-"))) | .data.plan' "$TMP/a.yaml" | grep -v '^#' | grep . || true)"
sb="$(yq -N 'select(.kind == "ConfigMap" and (.metadata.name | test("^secrets-seed-"))) | .metadata.name' "$TMP/b.yaml")"
eb="$(yq -N 'select(.kind == "ExternalSecret") | .metadata.name' "$TMP/b.yaml")"
cb="$(yq -N 'select(.kind == "ConfigMap" and (.metadata.name | test("^secrets-birth-"))) | .data.plan' "$TMP/b.yaml" | grep -v '^#' | grep . || true)"
[ "$pa" = "openova/apps/keycloak/keycloak-admin/e1 32 0 seed:keycloak-admin/admin-password self" ] && [ -z "$sb" ] && [ "$eb" = keycloak-admin ] \
  && [ "$cb" = "keycloak/sa/$SA/keycloak-admin/e1 0 0 /etc/secrets-birth/copy-0/password self" ] \
  && pass "M5 two regions: the primary seeds its own region, the secondary seeds nothing, reads (ExternalSecret keycloak-admin) and copies the Secret below mounted/" \
  || fail "M5 two regions: primary plan '$pa', secondary seed '$sb', secondary ExternalSecrets '$eb', secondary birth plan '$cb'"
# The cause of a fresh install that never converged: the primary's Jobs logged
# in at the peer's OpenBao before they wrote anything, and the peer is reached
# only over the cluster mesh, which the parent connects after the primary's kit
# is Ready (catalyst-api handler/phase1_watch.go, everyRegionInstalled).
yq -N 'select(.kind == "Job" and (.metadata.name | test("^secrets-"))) | .spec.template.spec.containers[0].env[] | select(.name == "PEERS") | .value' "$TMP/a.yaml" "$TMP/b.yaml" | grep . >"$TMP/peers" || true
yq -N 'select(.kind == "ConfigMap" and (.metadata.name | test("^secrets-(birth|seed)-"))) | .data.plan' "$TMP/a.yaml" "$TMP/b.yaml" | grep -v '^#' | awk 'NF >= 5 && $5 != "self"' >"$TMP/reach"
[ "$(grep -c . "$TMP/peers" || true)" = 0 ] && [ "$(grep -c . "$TMP/reach" || true)" = 0 ] \
  && pass "M5 two regions: no Job of either region logs in at the peer, and every plan line reaches its own region alone" \
  || fail "M5 two regions: a Job logs in at the peers ($(tr '\n' ' ' <"$TMP/peers")) or a plan line reaches them ($(tr '\n' ' ' <"$TMP/reach"))"
yq -o=json 'select(.kind == "PushSecret")' "$TMP/a.yaml" >"$TMP/push.json"
pb="$(yq -N 'select(.kind == "PushSecret") | .metadata.name' "$TMP/b.yaml")"
if [ -z "$pb" ] && jq -e -s 'length == 1 and (.[0] |
    .metadata.name == "keycloak-admin-e1" and .spec.updatePolicy == "IfNotExists" and .spec.deletionPolicy == "None"
    and .spec.selector.secret.name == "keycloak-admin"
    and ([.spec.secretStoreRefs[] | .kind + "/" + .name] == ["ClusterSecretStore/vault-me-east-215-b"])
    and ([.spec.data[] | .match.secretKey + "=" + .match.remoteRef.remoteKey + "#" + .match.remoteRef.property] == ["password=openova/apps/keycloak/keycloak-admin/e1#password"]))' "$TMP/push.json" >/dev/null; then
  pass "M5 two regions: PushSecret keycloak-admin-e1 of the primary writes key password of Secret keycloak-admin into the peer's store once, at the path the secondary's ExternalSecret reads"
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
bj="$(yq -N 'select(.kind == "Job" and (.metadata.name | test("^secrets-birth-[0-9a-f]{10}$")))' "$TMP/b.yaml")"
aj="$(yq -N 'select(.kind == "Job" and (.metadata.name | test("^secrets-birth-[0-9a-f]{10}$"))) | .spec.activeDeadlineSeconds' "$TMP/a.yaml")"
bdl="$(printf '%s\n' "$bj" | yq '.spec.activeDeadlineSeconds')"
bopt="$(printf '%s\n' "$bj" | yq '[.spec.template.spec.volumes[] | select(has("secret")) | .secret.secretName + "/" + (.secret.optional // false | tostring)] | join(",")')"
if [ "$(imp "$TMP/a.yaml")" = keycloak-keycloak-config-cli ] && [ -z "$(imp "$TMP/b.yaml")" ] \
   && [ "$(spcs "$TMP/a.yaml")" = "keycloak-admin keycloak-sso-clients " ] && [ "$(spcs "$TMP/b.yaml")" = "keycloak-admin " ] \
   && [ "$aj" = null ] && [ "$bdl" = null ] && [ "$bopt" = "keycloak-admin/false" ]; then
  pass "M5 two regions: the secondary renders no realm import Job and no keycloak-sso-clients; its birth Job only copies Secret keycloak-admin (a volume that is not optional) and has no deadline; the primary's has none either (it waits for its store to bind its ServiceAccount)"
else
  fail "M5 two regions: import Jobs '$(imp "$TMP/a.yaml")'/'$(imp "$TMP/b.yaml")', classes '$(spcs "$TMP/a.yaml")'/'$(spcs "$TMP/b.yaml")', deadlines '$aj'/'$bdl', secondary copy volumes '$bopt'"
fi
postrender "$TMP/b.yaml" "$TMP/b.post.yaml" || die "the post-render's test operations fail on the secondary's render"
names_admin "$TMP/b.post.yaml" >"$TMP/b.names"
[ "$(grep -c "/$SA\$" "$TMP/b.names" || true)" = 0 ] && [ "$(grep -c -x '^Job/secrets-birth-[0-9a-f]\{10\}/keycloak-secrets-birth$' "$TMP/b.names" || true)" = 1 ] \
  && pass "M5 two regions: the secondary's Keycloak pods mount the password too (post-render); only its copy Job names Secret keycloak-admin" \
  || fail "M5 two regions: the secondary's workloads that name keycloak-admin: $(tr '\n' ' ' <"$TMP/b.names")"

echo "[M6] the Secret keeps the keys its readers outside the Keycloak pods read"
jq -r '.spec.target.template.data | keys[]' "$TMP/es.json" | sort >"$TMP/keys"
key_of() { # FILE LOOKUP KEYPATTERN: the key a reader takes from Secret keycloak-admin
  if grep -q -F -- "$2" "$1"; then grep -o -- "$3" "$1" | sed 's/.*"\(.*\)"/\1/' | sort -u; fi
}
realm="$(key_of "$CHART_DIR/templates/configmap-sovereign-realm.yaml" 'lookup "v1" "Secret" .Release.Namespace "keycloak-admin"' 'index \$stableAdmin\.data "[^"]*"')"
bridge="$(key_of "$REPO/products/catalyst/chart/templates/catalyst-keycloak-credentials-host-bridge.yaml" 'lookup "v1" "Secret" $stableNs "keycloak-admin"' 'index \$stable\.data "[^"]*"')"
copied="$(grep -c -F '{Namespace: "keycloak", Name: "keycloak-admin"},' "$REPO/products/catalyst/bootstrap/api/internal/crossregion/inputs.go" || true)"
for r in "the realm template:$realm" "the host bridge:$bridge" "inputs.go (copied whole, $copied entry):admin-password"; do
  k="${r#*:}"
  if [ -n "$k" ] && [ "$(printf '%s\n' "$k" | grep -c .)" = 1 ] && grep -q -x -F -- "$k" "$TMP/keys" && [ "$copied" = 1 ]; then
    pass "M6 ${r%%:*} reads key $k, which the ExternalSecret writes"
  else
    fail "M6 ${r%%:*}: key '$k' is not one key the ExternalSecret writes ($(tr '\n' ' ' <"$TMP/keys"))"
  fi
done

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
store="$(yq -N 'select(.kind == "SecretProviderClass" or .kind == "ExternalSecret" or .kind == "SecretStore" or (.kind == "Job" and (.metadata.name | test("^secrets-")))) | .kind + "/" + .metadata.name' "$TMP/t.yaml")"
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
    fail "M10 ($m) the chart's Job differs from the upstream Job beyond the password: $(diff <(tr ',' '\n' <"$TMP/up.json") <(tr ',' '\n' <"$TMP/our.json") | head -n 8 | tr '\n' ' ')"
  fi
done

[ "$FAIL" = 0 ] || { echo "FAIL: SEC-341 admin password mounted"; exit 1; }
echo "PASS: SEC-341 admin password mounted"
