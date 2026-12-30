#!/usr/bin/env bash
# Render test of the image-signature rule (templates/baseline/26-image-signature.yaml,
# SEC-272, SEC-275): the ImageValidatingPolicy cosign-verified, its values block
# imageVerification, the chart's copy of the release key and the kit slot that feeds it.
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>`. Needs helm and yq v4.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
ROOT="$(cd "$CHART_DIR/../../.." && pwd)"
TEMPLATE=templates/baseline/26-image-signature.yaml
SLOT="$ROOT/clusters/_template/bootstrap-kit/27a-kyverno-policies.yaml"
HOST=registry.t01.omani.works
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }

# render <out> [helm arguments...]: the policy alone.
render() { local out="$1"; shift; helm template kyverno-policies "$CHART_DIR" --namespace kyverno --show-only "$TEMPLATE" "$@" > "$out"; }
# globs <file>: the patterns, comma-joined.
globs() { yq '[.spec.matchImageReferences[].glob] | join(",")' "$1"; }
# images <file>: the expression of the image list the validation reads.
images() { yq '.spec.images[0].expression' "$1"; }
# excluded <namespace>...: the exclusion expression the helper renders for the list.
excluded() { local list="" ns; for ns in "$@"; do list="${list:+$list, }'$ns'"; done; printf "!(object.metadata.?namespace.orValue('') in [%s])" "$list"; }

echo "[image-verification] Case 1: the default render is one ImageValidatingPolicy, action Deny held at [Audit] by the bootstrap window, with the release key, offline; Deny enforces only with the window closed and consume origin (or empty, read as origin)"
[ "$(yq '.imageVerification.action' "$CHART_DIR/values.yaml")" = "Deny" ] || fail "the default imageVerification.action of values.yaml is not Deny (SEC-273)"
render "$TMP/default.yaml" || fail "the default values render no image-signature policy"
[ "$(yq '.kind + " " + .apiVersion + " " + .metadata.name' "$TMP/default.yaml")" = "ImageValidatingPolicy policies.kyverno.io/v1 cosign-verified" ] || fail "the template does not render the ImageValidatingPolicy cosign-verified"
[ "$(yq '.spec.validationActions | join(",")' "$TMP/default.yaml")" = "Audit" ] || fail "the default render inside the bootstrap window is not [Audit]"
[ "$(yq '.spec.failurePolicy' "$TMP/default.yaml")" = "Ignore" ] || fail "in [Audit] the policy does not fail open (failurePolicy Ignore), so an unreachable registry blocks a create"
# One row per combination: action, bootstrapMode, sovereignConsume, the action
# and the failurePolicy (none: no failurePolicy, so the default Fail). Only the
# closed window with consume origin may enforce: local is the state after the
# cutover, and an unknown value must never deny. A consume of - is set empty,
# which reads as origin, as the bootstrap-window helper reads it.
enforcing=0
while read -r action boot consume want; do
  value="$consume"
  if [ "$consume" = "-" ]; then value=""; fi
  render "$TMP/row.yaml" --set imageVerification.action="$action" --set compliancePolicies.bootstrapMode="$boot" --set compliancePolicies.sovereignConsume="$value"
  [ "$(yq '.spec.validationActions | length' "$TMP/row.yaml")" = "1" ] || fail "action $action, bootstrapMode $boot, sovereignConsume $consume renders not exactly one validation action"
  got="$(yq '.spec.validationActions[0]' "$TMP/row.yaml")/$(yq '.spec.failurePolicy // "none"' "$TMP/row.yaml")"
  [ "$got" = "$want" ] || fail "action $action, bootstrapMode $boot, sovereignConsume $consume renders $got, not $want"
  if [ "${got%%/*}" = Deny ]; then enforcing=$((enforcing + 1)); fi
done <<'ROWS'
Deny true origin Audit/Ignore
Deny true local Audit/Ignore
Deny false origin Deny/none
Deny false local Audit/Ignore
Deny false cloud Audit/Ignore
Deny false - Deny/none
Deny true - Audit/Ignore
Audit true origin Audit/Ignore
Audit true local Audit/Ignore
Audit false origin Audit/Ignore
Audit false local Audit/Ignore
ROWS
[ "$enforcing" = 2 ] || fail "$enforcing rows of the window and consume table render [Deny], not exactly the two with the window closed and consume origin or empty"
[ "$(yq '.spec.evaluation.background.enabled' "$TMP/default.yaml")" = "false" ] || fail "the policy runs in the background, not at admission only"
[ "$(yq '[.spec.matchConstraints.resourceRules[] | (.apiGroups | join(",")) + "/" + (.apiVersions | join(",")) + ":" + (.resources | join(","))] | join(";")' "$TMP/default.yaml")" = "/v1:pods;apps/v1:deployments,statefulsets,daemonsets;batch/v1:jobs,cronjobs" ] || fail "the policy does not match exactly Pods of v1 and the five workload kinds of apps/v1 and batch/v1"
[ "$(yq '[.spec.matchConstraints.resourceRules[] | .operations | join(",")] | unique | join(";")' "$TMP/default.yaml")" = "CREATE,UPDATE" ] || fail "a resource rule of the policy does not match exactly CREATE and UPDATE"
[ "$(yq '.spec.attestors | length' "$TMP/default.yaml")" = "1" ] || fail "the policy does not hold exactly one attestor"
[ "$(yq '.spec.attestors[0].cosign.key.data' "$TMP/default.yaml")" = "$(cat "$ROOT/keys/release-cosign.pub")" ] || fail "the public key is not keys/release-cosign.pub"
[ "$(yq '.spec.attestors[0].cosign.ctlog.insecureIgnoreTlog' "$TMP/default.yaml")" = "true" ] || fail "ctlog.insecureIgnoreTlog is not true"
[ "$(yq '.spec.attestors[0].cosign.ctlog.insecureIgnoreSCT' "$TMP/default.yaml")" = "true" ] || fail "ctlog.insecureIgnoreSCT is not true"
[ "$(yq '.spec.attestors[0].cosign.ctlog | has("url")' "$TMP/default.yaml")" = "false" ] || fail "the policy names a transparency log address"
[ "$(yq '.spec.attestors[0].cosign | has("keyless")' "$TMP/default.yaml")" = "false" ] || fail "the attestor is keyless, not the release key"
[ "$(yq '.spec.validationConfigurations.mutateDigest' "$TMP/default.yaml")" = "false" ] || fail "mutateDigest is not false, which [Audit] needs"
[ "$(yq '.spec.validationConfigurations.verifyDigest' "$TMP/default.yaml")" = "false" ] || fail "verifyDigest is not false"
[ "$(yq '.spec.validationConfigurations | has("required")' "$TMP/default.yaml")" = "false" ] || fail "the policy turns off the check that every matched image was verified"
[ "$(yq '.spec.validations | length' "$TMP/default.yaml")" = "1" ] || fail "the policy does not hold exactly one validation"
[ "$(yq '.spec.images[0].name + " " + .spec.attestors[0].name' "$TMP/default.yaml")" = "signed release" ] || fail "the image list is not named signed or the attestor not release"
[ "$(yq '.spec.validations[0].expression' "$TMP/default.yaml")" = "images.signed.map(i, verifyImageSignatures(i, [attestors.release])).all(e, e > 0)" ] || fail "the validation does not verify every image of the image list signed with the attestor release"
for field in containers initContainers ephemeralContainers template.?spec.?containers template.?spec.?initContainers jobTemplate.?spec.?template.?spec.?containers jobTemplate.?spec.?template.?spec.?initContainers; do
  grep -q -F "object.spec.?$field.orValue([])" <<<"$(images "$TMP/default.yaml")" || fail "the image list does not read object.spec.$field"
done
[[ "$(images "$TMP/default.yaml")" == *').map(c, c.image)' ]] || fail "the default image list renames an image; only consume local with the own registry host does"
[ "$(globs "$TMP/default.yaml")" = "ghcr.io/openova-io/openova/*,ghcr.io/openova-io/*" ] || fail "the default patterns are not the two ghcr.io patterns"
[ "$(yq '.spec | has("credentials")' "$TMP/default.yaml")" = "false" ] || fail "the default render names a registry credential"
[ "$(yq '.spec.matchConditions | length' "$TMP/default.yaml")" = "1" ] || fail "the policy does not hold exactly the one match condition exclude-namespaces"
[ "$(yq '.spec.matchConditions[0].name' "$TMP/default.yaml")" = "exclude-namespaces" ] || fail "the match condition is not exclude-namespaces"
mapfile -t defaults < <(yq 'explode(.) | .imageVerification.excludeNamespaces[]' "$CHART_DIR/values.yaml")
[ "${#defaults[@]}" -gt 0 ] || fail "imageVerification.excludeNamespaces of values.yaml is empty"
[ "$(yq '.spec.matchConditions[0].expression' "$TMP/default.yaml")" = "$(excluded "${defaults[@]}")" ] || fail "the excluded namespaces are not imageVerification.excludeNamespaces of values.yaml"
if grep -q -i 'sigstore\.dev' "$TMP/default.yaml"; then fail "the render still names a public sigstore address"; fi
render "$TMP/one-excluded.yaml" --set 'imageVerification.excludeNamespaces={kyverno}'
[ "$(yq '.spec.matchConditions[0].expression' "$TMP/one-excluded.yaml")" = "$(excluded kyverno)" ] || fail "imageVerification.excludeNamespaces={kyverno} does not render exactly kyverno as the excluded namespace"

echo "[image-verification] Case 2: the kit's own registry host adds the third pattern; the pull Secret is the credential; with consume local the image names are read at the own host"
render "$TMP/kit.yaml" --set imageVerification.localRegistryHost=$HOST --set imageVerification.registryPullSecret=harbor-pull
[ "$(globs "$TMP/kit.yaml")" = "ghcr.io/openova-io/openova/*,ghcr.io/openova-io/*,$HOST/openova-io/openova/*" ] || fail "the own registry host does not add <host>/openova-io/openova/*"
[ "$(yq '.spec.credentials.secrets | join(",")' "$TMP/kit.yaml")" = "harbor-pull" ] || fail "the pull Secret is not the registry credential"
[[ "$(images "$TMP/kit.yaml")" == *').map(c, c.image)' ]] || fail "with consume origin the image list renames an image"
render "$TMP/host-only.yaml" --set imageVerification.imageReferences=null --set imageVerification.localRegistryHost=$HOST || fail "no imageReferences with the own registry host set does not render"
[ "$(globs "$TMP/host-only.yaml")" = "$HOST/openova-io/openova/*" ] || fail "with no imageReferences the own registry host does not render exactly <host>/openova-io/openova/*"
render "$TMP/local.yaml" --set compliancePolicies.sovereignConsume=local --set imageVerification.localRegistryHost=$HOST
[ "$(globs "$TMP/local.yaml")" = "$HOST/openova-io/openova/*,$HOST/openova-io/*" ] || fail "with consume local the patterns are not exactly the two patterns at the own host"
[[ "$(images "$TMP/local.yaml")" == *").map(c, (c.image.startsWith('ghcr.io/') ? '$HOST/' + c.image.substring(8) : c.image))" ]] || fail "with consume local the image list does not name a ghcr.io image at the own host"
render "$TMP/local-two.yaml" --set compliancePolicies.sovereignConsume=local --set imageVerification.localRegistryHost=$HOST --set 'imageVerification.imageReferences={ghcr.io/openova-io/*,docker.io/openova/*,openova/*}'
[ "$(globs "$TMP/local-two.yaml")" = "$HOST/openova-io/*,$HOST/openova/*,openova/*,$HOST/openova-io/openova/*" ] || fail "with consume local two origin hosts do not both move to the own host, or a pattern without a host is changed"
[[ "$(images "$TMP/local-two.yaml")" == *").map(c, (c.image.startsWith('docker.io/') ? '$HOST/' + c.image.substring(10) : (c.image.startsWith('ghcr.io/') ? '$HOST/' + c.image.substring(8) : c.image)))" ]] || fail "with consume local the image list does not rename each origin host by its own length"
render "$TMP/local-nohost.yaml" --set compliancePolicies.sovereignConsume=local
[ "$(globs "$TMP/local-nohost.yaml")" = "ghcr.io/openova-io/openova/*,ghcr.io/openova-io/*" ] || fail "with consume local and no own registry host the patterns change"
[[ "$(images "$TMP/local-nohost.yaml")" == *').map(c, c.image)' ]] || fail "with consume local and no own registry host the image list renames an image"
render "$TMP/unknown.yaml" --set compliancePolicies.sovereignConsume=cloud --set imageVerification.localRegistryHost=$HOST
[[ "$(images "$TMP/unknown.yaml")" == *').map(c, c.image)' ]] || fail "an unknown consume value renames an image; only local does"

echo "[image-verification] Case 3: a set key replaces the file; a bad or empty action, an own registry host that is not a host, no pattern, no key, a blank key or an exemption without a reason or an owner fail the render"
printf -- '-----BEGIN PUBLIC KEY-----\nOTHER\n-----END PUBLIC KEY-----\n' > "$TMP/other.pub"
render "$TMP/other.yaml" --set-file imageVerification.publicKey="$TMP/other.pub"
[ "$(yq '.spec.attestors[0].cosign.key.data' "$TMP/other.yaml")" = "$(cat "$TMP/other.pub")" ] || fail "imageVerification.publicKey does not replace the file"
if render "$TMP/bad.yaml" --set imageVerification.action=Enforce 2> "$TMP/bad.err"; then fail "action Enforce (not Audit or Deny) renders"; fi
grep -q 'must be Audit or Deny' "$TMP/bad.err" || fail "the bad action fails for another reason: $(cat "$TMP/bad.err")"
if render "$TMP/noaction.yaml" --set-string imageVerification.action= 2> "$TMP/noaction.err"; then fail "an empty action renders"; fi
grep -q 'must be Audit or Deny' "$TMP/noaction.err" || fail "the empty action fails for another reason: $(cat "$TMP/noaction.err")"
if render "$TMP/nullaction.yaml" --set imageVerification.action=null 2> "$TMP/nullaction.err"; then fail "no action renders"; fi
grep -q 'must be Audit or Deny' "$TMP/nullaction.err" || fail "no action fails for another reason: $(cat "$TMP/nullaction.err")"
printf '  \n \n' > "$TMP/blank.pub"
if render "$TMP/blank.yaml" --set-file imageVerification.publicKey="$TMP/blank.pub" 2> "$TMP/blank.err"; then fail "a key of only white space renders"; fi
grep -q 'publicKey holds only white space' "$TMP/blank.err" || fail "a key of only white space fails for another reason: $(cat "$TMP/blank.err")"
[ -z "$(yq '.namespaces.gitea' "$CHART_DIR/model/exemptions.yaml" | grep -v -x null)" ] || fail "the test namespace gitea has a reason in model/exemptions.yaml; pick one that has none"
if render "$TMP/noreason.yaml" --set 'imageVerification.excludeNamespaces={kyverno,gitea}' 2> "$TMP/noreason.err"; then fail "an excluded namespace without a reason renders"; fi
grep -q 'exemption gitea has no reason' "$TMP/noreason.err" || fail "an excluded namespace without a reason fails for another reason: $(cat "$TMP/noreason.err")"
cp -R "$CHART_DIR" "$TMP/noowner"
yq -i '.namespaces["image-test"] = {"reason": "A test exemption with a reason and no owner."}' "$TMP/noowner/model/exemptions.yaml"
if helm template kyverno-policies "$TMP/noowner" --namespace kyverno --show-only "$TEMPLATE" --set 'imageVerification.excludeNamespaces={image-test}' > "$TMP/noowner.yaml" 2> "$TMP/noowner.err"; then fail "an excluded namespace with a reason and no owner renders"; fi
grep -q 'imageVerification.excludeNamespaces: exemption image-test has no reason' "$TMP/noowner.err" || fail "an excluded namespace without an owner fails for another reason: $(cat "$TMP/noowner.err")"
if render "$TMP/badhost.yaml" --set "imageVerification.localRegistryHost=reg.example') || true || ('" 2> "$TMP/badhost.err"; then fail "an own registry host with a quote renders into the CEL strings"; fi
grep -q 'localRegistryHost .* is not a registry host' "$TMP/badhost.err" || fail "the bad own registry host fails for another reason: $(cat "$TMP/badhost.err")"
if render "$TMP/norefs.yaml" --set imageVerification.imageReferences=null 2> "$TMP/norefs.err"; then fail "no pattern renders"; fi
grep -q 'imageReferences is empty' "$TMP/norefs.err" || fail "no pattern fails for another reason: $(cat "$TMP/norefs.err")"
cp -R "$CHART_DIR" "$TMP/nokey"
rm -f "$TMP/nokey/files/release-cosign.pub"
if helm template kyverno-policies "$TMP/nokey" --namespace kyverno --show-only "$TEMPLATE" > "$TMP/nokey.yaml" 2> "$TMP/nokey.err"; then fail "no key renders"; fi
grep -q 'files/release-cosign.pub is missing' "$TMP/nokey.err" || fail "no key fails for another reason: $(cat "$TMP/nokey.err")"

echo "[image-verification] Case 4: the full render holds exactly one cosign-verified, of the new kind; turned off, the chart renders no image verifier"
helm template kyverno-policies "$CHART_DIR" --namespace kyverno > "$TMP/full.yaml"
[ "$(yq ea '[select(.metadata.name == "cosign-verified") | .kind] | join(",")' "$TMP/full.yaml")" = "ImageValidatingPolicy" ] || fail "the full render does not hold exactly one cosign-verified, an ImageValidatingPolicy"
helm template kyverno-policies "$CHART_DIR" --namespace kyverno --set imageVerification.enabled=false > "$TMP/off.yaml"
[ -z "$(yq ea 'select(.metadata.name == "cosign-verified") | .metadata.name' "$TMP/off.yaml")" ] || fail "imageVerification.enabled=false still renders cosign-verified"

echo "[image-verification] Case 5: the chart's key copy is byte-equal to keys/release-cosign.pub"
cmp -s "$ROOT/keys/release-cosign.pub" "$CHART_DIR/files/release-cosign.pub" || fail "files/release-cosign.pub differs from keys/release-cosign.pub"

echo "[image-verification] Case 6: kit slot 27a passes the own registry host and the pull Secret"
yq 'select(.kind == "HelmRelease") | .spec.values.imageVerification' "$SLOT" > "$TMP/slot.yaml"
want_host="localRegistryHost: \"\${LOCAL_REGISTRY_HOST:=}\""
want_secret="registryPullSecret: \${REGISTRY_PULL_SECRET:=ghcr-pull}"
grep -q -x -F "$want_host" "$TMP/slot.yaml" || fail "slot 27a does not set imageVerification.localRegistryHost from LOCAL_REGISTRY_HOST"
grep -q -x -F "$want_secret" "$TMP/slot.yaml" || fail "slot 27a does not set imageVerification.registryPullSecret from REGISTRY_PULL_SECRET"

echo "image-verification-render: all cases passed"
