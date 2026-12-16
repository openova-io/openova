#!/usr/bin/env bash
# Render test of the image-signature rule (templates/baseline/18-cosign-verified.yaml,
# SEC-272): the ClusterPolicy cosign-verified, its values block imageVerification,
# the chart's copy of the release key and the kit slot that feeds it.
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>`. Needs helm and yq v4.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
ROOT="$(cd "$CHART_DIR/../../.." && pwd)"
TEMPLATE=templates/baseline/18-cosign-verified.yaml
SLOT="$ROOT/clusters/_template/bootstrap-kit/27a-kyverno-policies.yaml"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }

# render <out> [helm arguments...]: the policy alone.
render() { local out="$1"; shift; helm template kyverno-policies "$CHART_DIR" --namespace kyverno --show-only "$TEMPLATE" "$@" > "$out"; }
# entry <file> <path below the verifyImages entry>
entry() { yq ".spec.rules[0].verifyImages[0]$2" "$1"; }

echo "[image-verification] Case 1: the default render is one verify-only rule, action Deny held at Audit by the bootstrap window, with the release key, offline; Deny enforces only with the window closed and consume origin"
[ "$(yq '.imageVerification.action' "$CHART_DIR/values.yaml")" = "Deny" ] || fail "the default imageVerification.action of values.yaml is not Deny (SEC-273)"
render "$TMP/default.yaml" || fail "the default values render no image-signature policy"
[ "$(yq '.kind + " " + .apiVersion + " " + .metadata.name' "$TMP/default.yaml")" = "ClusterPolicy kyverno.io/v1 cosign-verified" ] || fail "the template does not render the legacy ClusterPolicy cosign-verified"
[ "$(yq '.spec.validationFailureAction' "$TMP/default.yaml")" = "Audit" ] || fail "the default render inside the bootstrap window is not Audit"
[ "$(yq '.spec.webhookConfiguration.failurePolicy' "$TMP/default.yaml")" = "Ignore" ] || fail "in Audit the policy does not fail open (webhookConfiguration.failurePolicy Ignore), so an unreachable registry blocks a create"
# One row per combination: action, bootstrapMode, sovereignConsume, the mode and
# the failurePolicy of webhookConfiguration (none: no webhookConfiguration, so
# Kyverno's default Fail). The verifier reads the registry named in the image,
# which a Sovereign no longer reaches after its cutover (consume local): only
# the closed window with consume origin may enforce.
enforcing=0
while read -r action boot consume want; do
  render "$TMP/row.yaml" --set imageVerification.action="$action" --set compliancePolicies.bootstrapMode="$boot" --set compliancePolicies.sovereignConsume="$consume"
  got="$(yq '.spec.validationFailureAction' "$TMP/row.yaml")/$(yq '.spec.webhookConfiguration.failurePolicy // "none"' "$TMP/row.yaml")"
  [ "$got" = "$want" ] || fail "action $action, bootstrapMode $boot, sovereignConsume $consume renders $got, not $want"
  if [ "${want#*/}" = none ] && [ "$(yq '.spec | has("webhookConfiguration")' "$TMP/row.yaml")" != "false" ]; then fail "action $action, bootstrapMode $boot, sovereignConsume $consume renders a webhookConfiguration in Enforce, not the default failurePolicy Fail"; fi
  if [ "${got%%/*}" = Enforce ]; then enforcing=$((enforcing + 1)); fi
done <<'ROWS'
Deny true origin Audit/Ignore
Deny true local Audit/Ignore
Deny false origin Enforce/none
Deny false local Audit/Ignore
Audit false origin Audit/Ignore
ROWS
[ "$enforcing" = 1 ] || fail "$enforcing rows of the window and consume table render Enforce, not exactly one"
[ "$(yq '.spec | has("failurePolicy")' "$TMP/default.yaml")" = "false" ] || fail "the policy sets the deprecated spec.failurePolicy"
[ "$(yq '.spec.rules | length' "$TMP/default.yaml")" = "1" ] || fail "the policy does not hold exactly one rule"
[ "$(yq '.spec.rules[0].name' "$TMP/default.yaml")" = "cosign-verify" ] || fail "the rule is not named cosign-verify"
[ "$(yq '.spec.rules[0] | keys | map(select(. == "validate" or . == "mutate" or . == "generate")) | length' "$TMP/default.yaml")" = "0" ] || fail "the rule does more than verify images"
[ "$(entry "$TMP/default.yaml" '.attestors[0].entries[0].keys.publicKeys')" = "$(cat "$ROOT/keys/release-cosign.pub")" ] || fail "the public key is not keys/release-cosign.pub"
[ "$(entry "$TMP/default.yaml" '.attestors[0].entries[0].keys.rekor.ignoreTlog')" = "true" ] || fail "rekor.ignoreTlog is not true"
[ "$(entry "$TMP/default.yaml" '.attestors[0].entries[0].keys.ctlog.ignoreSCT')" = "true" ] || fail "ctlog.ignoreSCT is not true"
[ "$(entry "$TMP/default.yaml" '.attestors[0].entries[0].keys.rekor | has("url")')" = "false" ] || fail "the rule names a transparency log address"
[ "$(entry "$TMP/default.yaml" '.mutateDigest')" = "false" ] || fail "mutateDigest is not false, which Audit needs"
[ "$(entry "$TMP/default.yaml" '.verifyDigest')" = "false" ] || fail "verifyDigest is not false"
[ "$(entry "$TMP/default.yaml" '.imageReferences | join(",")')" = "ghcr.io/openova-io/openova/*,ghcr.io/openova-io/*" ] || fail "the default patterns are not the two ghcr.io patterns"
[ "$(entry "$TMP/default.yaml" '| has("imageRegistryCredentials")')" = "false" ] || fail "the default render names a registry credential"
[ "$(yq '.spec.rules[0].exclude.any[0].resources.namespaces | length' "$TMP/default.yaml")" -gt 0 ] || fail "the rule excludes no namespace"
[ "$(yq '.spec.rules[0].exclude.any[0].resources.namespaces | join(",")' "$TMP/default.yaml")" = "$(yq 'explode(.) | .imageVerification.excludeNamespaces | join(",")' "$CHART_DIR/values.yaml")" ] || fail "the excluded namespaces are not imageVerification.excludeNamespaces of values.yaml"
if grep -q -i 'rekor\.sigstore\.dev' "$TMP/default.yaml"; then fail "the render still names the public transparency log"; fi
render "$TMP/one-excluded.yaml" --set 'imageVerification.excludeNamespaces={kyverno}'
[ "$(yq '.spec.rules[0].exclude.any[0].resources.namespaces | join(",")' "$TMP/one-excluded.yaml")" = "kyverno" ] || fail "imageVerification.excludeNamespaces={kyverno} does not render exactly kyverno as the excluded namespaces"

echo "[image-verification] Case 2: the kit's own registry host adds the third pattern; the pull Secret is the credential"
render "$TMP/kit.yaml" --set imageVerification.localRegistryHost=registry.t01.omani.works --set imageVerification.registryPullSecret=harbor-pull
[ "$(entry "$TMP/kit.yaml" '.imageReferences | join(",")')" = "ghcr.io/openova-io/openova/*,ghcr.io/openova-io/*,registry.t01.omani.works/openova-io/openova/*" ] || fail "the own registry host does not add <host>/openova-io/openova/*"
[ "$(entry "$TMP/kit.yaml" '.imageRegistryCredentials.secrets | join(",")')" = "harbor-pull" ] || fail "the pull Secret is not the registry credential"
render "$TMP/host-only.yaml" --set imageVerification.imageReferences=null --set imageVerification.localRegistryHost=registry.t01.omani.works || fail "no imageReferences with the own registry host set does not render"
[ "$(entry "$TMP/host-only.yaml" '.imageReferences | join(",")')" = "registry.t01.omani.works/openova-io/openova/*" ] || fail "with no imageReferences the own registry host does not render exactly <host>/openova-io/openova/*"

echo "[image-verification] Case 3: a set key replaces the file; a bad or empty action, no pattern, no key, a blank key or an exemption without a reason or an owner fail the render"
printf -- '-----BEGIN PUBLIC KEY-----\nOTHER\n-----END PUBLIC KEY-----\n' > "$TMP/other.pub"
render "$TMP/other.yaml" --set-file imageVerification.publicKey="$TMP/other.pub"
[ "$(entry "$TMP/other.yaml" '.attestors[0].entries[0].keys.publicKeys')" = "$(cat "$TMP/other.pub")" ] || fail "imageVerification.publicKey does not replace the file"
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
if render "$TMP/norefs.yaml" --set imageVerification.imageReferences=null 2> "$TMP/norefs.err"; then fail "no pattern renders"; fi
grep -q 'imageReferences is empty' "$TMP/norefs.err" || fail "no pattern fails for another reason: $(cat "$TMP/norefs.err")"
cp -R "$CHART_DIR" "$TMP/nokey"
rm -f "$TMP/nokey/files/release-cosign.pub"
if helm template kyverno-policies "$TMP/nokey" --namespace kyverno --show-only "$TEMPLATE" > "$TMP/nokey.yaml" 2> "$TMP/nokey.err"; then fail "no key renders"; fi
grep -q 'files/release-cosign.pub is missing' "$TMP/nokey.err" || fail "no key fails for another reason: $(cat "$TMP/nokey.err")"

echo "[image-verification] Case 4: turned off, the chart renders no image verifier"
helm template kyverno-policies "$CHART_DIR" --namespace kyverno --set imageVerification.enabled=false > "$TMP/off.yaml"
[ -z "$(yq ea 'select(.kind == "ClusterPolicy" and .metadata.name == "cosign-verified") | .metadata.name' "$TMP/off.yaml")" ] || fail "imageVerification.enabled=false still renders cosign-verified"

echo "[image-verification] Case 5: the chart's key copy is byte-equal to keys/release-cosign.pub"
cmp -s "$ROOT/keys/release-cosign.pub" "$CHART_DIR/files/release-cosign.pub" || fail "files/release-cosign.pub differs from keys/release-cosign.pub"

echo "[image-verification] Case 6: kit slot 27a passes the own registry host and the pull Secret"
yq 'select(.kind == "HelmRelease") | .spec.values.imageVerification' "$SLOT" > "$TMP/slot.yaml"
want_host="localRegistryHost: \"\${LOCAL_REGISTRY_HOST:=}\""
want_secret="registryPullSecret: \${REGISTRY_PULL_SECRET:=ghcr-pull}"
grep -q -x -F "$want_host" "$TMP/slot.yaml" || fail "slot 27a does not set imageVerification.localRegistryHost from LOCAL_REGISTRY_HOST"
grep -q -x -F "$want_secret" "$TMP/slot.yaml" || fail "slot 27a does not set imageVerification.registryPullSecret from REGISTRY_PULL_SECRET"

echo "image-verification-render: all cases passed"
