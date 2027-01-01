#!/usr/bin/env bash
# waf-composition.sh — the WebApplicationFirewall definition, its admission
# policy and its two Compositions agree (NET-257, ADR-0038 WF1 to WF6).
#
# Verifies, in order:
#   1. The Composition waf-coraza is one file, byte-identical in the huawei,
#      aws, local and hetzner packs (WF6: one writer of the front listener).
#   2. waf-coraza and waf-native carry the labels contract waf and
#      implementation coraza / native (WF5), and their compositeTypeRef is
#      the group, version and kind of the rendered XRD.
#   3. waf-coraza holds one directive list, in the function's environment, and
#      the patch set both listeners apply writes it into them as JSON text in
#      a StringValue (NET-633). Every directive slot a patch writes exists in
#      that list and no two patches write one slot; every '#' placeholder is
#      written by exactly one patch and no patch writes over a fixed
#      directive; in every pack slots 1, 22 and 57 to 100 read, word for word,
#      the engine on, the detect switch, the request-body switch, the gRPC
#      switch, the ordinary methods, the sign-in server's credentials, the
#      addresses of its clients, the entries the back office saves (each of
#      these for the one host it names, NET-631) and the
#      Core Rule Set include, the last slot; one entry holds one directive;
#      no two rules have one number; each of the 32 rules on SERVER_NAME
#      carries t:none,t:lowercase and its patch lower-cases the host it writes.
#   4. Both front listeners of waf-coraza carry the annotation
#      cec.cilium.io/use-original-source-address "false" (WF2) and the
#      spec.nodeSelector catalyst.openova.io/node-role=edge, the nodes where
#      the Gateway binds, with catalyst.openova.io/coraza-filter=placed, the
#      label the filter's DaemonSet gives a node that holds the file (WF2,
#      WF3); in every pack both connection managers accept the websocket
#      upgrade, and the HTTPS front takes host names and certificates from the
#      variables of bp-sovereign-tls-vars and offers h2 and http/1.1
#      (NET-633); the front of the console's own Gateway has its ports, names
#      and certificates, and its Organizations' chain is the first chain over
#      again (NET-634); both bind [::] with ipv4Compat, 443 and 80, and check the
#      form of the host before the filter reads the request (ADR-0050).
#   5. The admission policy renders waf.ruleSetVersions into its version rule
#      (judged only when the version changes), refuses pathPrefix "/" and an
#      exclusion expiring in the past or more than 180 days ahead, admits
#      waf-coraza for the shared Gateway and the console's own only (ADR-0050),
#      and its binding
#      denies (WF4).
#   6. waf-native turns mode and level into vars[2] protection_mode and
#      vars[3] level by string Replace (detect = log; the level as text, 4 =
#      3), the transform the test of the workspace module renders over the
#      values the definition admits, and reads protection_mode back into
#      status.effectiveMode by a map (log = detect).
#   7. One writer per status field (NET-258): every Composition writes
#      status.composed and none writes status.ready, reason or lastProofAt,
#      which the hourly proof alone writes; the XRD defines all four.
#
# Usage: bash waf-composition.sh   (needs helm and yq v4 on PATH)
set -euo pipefail

CHART_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
REPO="$(cd "$CHART_DIR/../../.." && pwd)"
PACKS="$REPO/clusters/_template/providers"
CORAZA_PACKS="huawei aws local hetzner"
CORAZA="$PACKS/huawei/compositions/waf-coraza.yaml"
NATIVE="$PACKS/huawei/compositions/waf-native.yaml"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
cd "$CHART_DIR"

echo "[waf-composition] Case 1: waf-coraza is byte-identical in every pack"
for pack in $CORAZA_PACKS; do
  if ! cmp -s "$CORAZA" "$PACKS/$pack/compositions/waf-coraza.yaml"; then
    echo "FAIL: $PACKS/$pack/compositions/waf-coraza.yaml differs from $CORAZA" >&2
    exit 1
  fi
done
echo "  PASS (huawei, aws, local, hetzner)"

echo "[waf-composition] Case 2: labels and compositeTypeRef match the rendered XRD"
helm template smoke-cp . --skip-tests --show-only templates/xrds/webapplicationfirewall.yaml \
  | yq 'select(.kind == "CompositeResourceDefinition")' > "$TMP/xrd.yaml"
want="$(yq '.spec.group + "/" + .spec.versions[0].name + " " + .spec.names.kind' "$TMP/xrd.yaml")"
if [ "$want" != "compose.openova.io/v1alpha1 WebApplicationFirewall" ]; then
  echo "FAIL: the rendered XRD names '$want'" >&2
  exit 1
fi
for pair in "$CORAZA:coraza" "$NATIVE:native"; do
  file="${pair%:*}"
  impl="${pair##*:}"
  got="$(yq '.spec.compositeTypeRef.apiVersion + " " + .spec.compositeTypeRef.kind' "$file")"
  if [ "$got" != "$want" ]; then
    echo "FAIL: $file compositeTypeRef is '$got', the XRD is '$want'" >&2
    exit 1
  fi
  labels="$(yq '.metadata.labels["compose.openova.io/contract"] + " " + .metadata.labels["compose.openova.io/implementation"]' "$file")"
  if [ "$labels" != "waf $impl" ]; then
    echo "FAIL: $file labels are '$labels', expected 'waf $impl'" >&2
    exit 1
  fi
done
echo "  PASS ($want; contract waf, implementation coraza and native)"

echo "[waf-composition] Case 3: every directive slot a patch writes exists, once"
# One list of directives, in the function's environment (input.environment):
# its patches fill the slots, and the patch set filter writes the object that
# holds it into both listeners.
lists="$(yq '[.. | select(has("directives_map"))] | length' "$CORAZA")"
in_env="$(yq '[.spec.pipeline[0].input.environment.patches[] | .. | select(has("directives_map"))] | length' "$CORAZA")"
if [ "$lists" != 1 ] || [ "$in_env" != 1 ]; then
  echo "FAIL: $CORAZA holds $lists directive lists, $in_env of them under input.environment; it must hold one, there" >&2
  exit 1
fi
SLOTS="$(yq '[.. | select(has("directives_map")) | .directives_map.default | length] | .[0]' "$CORAZA")"
if [ -z "$SLOTS" ] || [ "$SLOTS" = "null" ] || [ "$SLOTS" -lt 1 ]; then
  echo "FAIL: no base directive list found in $CORAZA" >&2
  exit 1
fi
yq '.. | select(has("toFieldPath")) | .toFieldPath' "$CORAZA" \
  | sed -n 's/.*directives_map\.default\[\([0-9][0-9]*\)\].*/\1/p' > "$TMP/slots.txt"
if [ ! -s "$TMP/slots.txt" ]; then
  echo "FAIL: no patch of $CORAZA writes a directive slot" >&2
  exit 1
fi
dups="$(sort -n "$TMP/slots.txt" | uniq -d | paste -sd ' ')"
if [ -n "$dups" ]; then
  echo "FAIL: directive slots written by more than one patch: $dups" >&2
  exit 1
fi
while read -r slot; do
  if [ "$slot" -ge "$SLOTS" ]; then
    echo "FAIL: a patch writes directive slot $slot; the base list has $SLOTS" >&2
    exit 1
  fi
done < "$TMP/slots.txt"
# Both listeners take the list, as one JSON text in a StringValue: Envoy hands
# the filter the bytes of any other message, a Struct too, as protobuf, the
# filter does not load and, failing closed, refuses every request
# (tests/waf/front runs it in the platform's Envoy).
uses="$(yq '[.. | select(has("patchSetName")) | select(.patchSetName == "filter")] | length' "$CORAZA")"
if [ "$uses" != 2 ]; then
  echo "FAIL: $uses resources of $CORAZA apply the patch set filter; both listeners must" >&2
  exit 1
fi
config=typedConfig.httpFilters[1].typedConfig.config.configuration
handover="$(yq '.spec.pipeline[0].input.patchSets[] | select(.name == "filter") | .patches[] | select(.type == "FromEnvironmentFieldPath") | .fromFieldPath + " > " + .toFieldPath + ": " + ([.transforms[] | .string.type + "=" + .string.convert] | join(" ")) + ", " + .policy.fromFieldPath' "$CORAZA")"
if [ "$handover" != "coraza > spec.resources[0].filterChains[*].filters[0].$config.value: Convert=ToJson, Required" ]; then
  echo "FAIL: the patch set filter hands the directive list over as: $handover" >&2
  exit 1
fi
types="$(yq '.. | select(has("configuration")) | .configuration["@type"]' "$CORAZA" | sort | uniq -c | tr -s ' ' | sed 's/^ //')"
if [ "$types" != "3 type.googleapis.com/google.protobuf.StringValue" ]; then
  echo "FAIL: the filter's configuration in the two listeners and the chain of the Organizations has the types: $types" >&2
  exit 1
fi
# A '#' entry is a placeholder slot: every one is written by exactly one patch,
# and no patch writes over a fixed directive.
yq '[.. | select(has("directives_map")) | .directives_map.default] | .[0] | to_entries | .[] | select(.value | test("^#")) | .key' "$CORAZA" \
  | sort -n > "$TMP/placeholders.txt"
sort -n "$TMP/slots.txt" > "$TMP/slots-sorted.txt"
if ! cmp -s "$TMP/placeholders.txt" "$TMP/slots-sorted.txt"; then
  echo "FAIL: the placeholder slots of the base list and the slots the patches write differ:" >&2
  diff "$TMP/placeholders.txt" "$TMP/slots-sorted.txt" >&2 || true
  exit 1
fi
# The fixed directives, by their exact text, in every pack: the engine is on,
# the detect switch reads detect, the request-body switch reads pass and lifts
# only what an upload needs (bodies, methods, content types; .git/ for git's
# own addresses alone), the gRPC switch lifts the reading of the body and no
# rule (rule 920420 must go on refusing the content type in mode block), PUT,
# PATCH and DELETE are ordinary methods, the credentials sent to the sign-in
# server are neither judged nor logged, the addresses of its clients are judged
# on its own host by the rules made for them, two rules leave what the back
# office saves in the catalog alone (each of these on the one host it names,
# NET-631), and the Core Rule Set is included, after all of them.
fixed_want="$(printf '%s\n' \
  'SecRuleEngine On' \
  'SecRule TX:waf_mode "@streq detect" "id:10030,phase:1,pass,t:none,nolog,ctl:ruleEngine=DetectionOnly"' \
  'SecRule TX:request_body "@streq pass" "id:10031,phase:1,pass,t:none,nolog,ctl:requestBodyAccess=Off,ctl:ruleRemoveById=911100,ctl:ruleRemoveById=920420"' \
  'SecRule TX:request_body "@streq pass" "id:10032,phase:1,pass,t:none,nolog,chain"' \
  'SecRule REQUEST_FILENAME "@rx [.]git/(info/refs|git-upload-pack|git-receive-pack|info/lfs/[a-z0-9/-]+)$" "t:none,ctl:ruleRemoveById=930130"' \
  'SecRule REQUEST_HEADERS:Content-Type "@rx ^application/grpc" "id:10033,phase:1,pass,t:none,t:lowercase,log,msg:'\''gRPC, the request body is not inspected'\'',severity:'\''WARNING'\'',ctl:requestBodyAccess=Off"' \
  'SecAction "id:10040,phase:1,pass,t:none,nolog,setvar:'\''tx.allowed_methods=GET HEAD POST OPTIONS PUT PATCH DELETE'\''"' \
  'SecRule &ARGS_GET:password|&ARGS_GET:password-new|&ARGS_GET:password-confirm|&ARGS_GET:client_secret|&ARGS_GET:otp|&ARGS_GET:totp|&ARGS_GET:totpSecret|&ARGS_GET:recoveryCodeInput|&ARGS_GET:generatedRecoveryAuthnCodes|&ARGS_GET:refresh_token|&ARGS_GET:token|&ARGS_GET:subject_token|&ARGS_GET:client_assertion "@gt 0" "id:10045,phase:1,pass,t:none,nolog,setvar:tx.credential_in_query=1"' \
  'SecRule SERVER_NAME "@streq auth.${SOVEREIGN_FQDN}" "id:10041,phase:1,pass,t:none,t:lowercase,nolog,chain"' \
  'SecRule REQUEST_FILENAME "@beginsWith /realms/" "t:none,chain"' \
  'SecRule REQUEST_METHOD "@streq POST" "t:none,chain"' \
  'SecRule &TX:credential_in_query "@eq 0" "t:none,ctl:ruleRemoveTargetByTag=OWASP_CRS;ARGS:password,ctl:ruleRemoveTargetByTag=OWASP_CRS;ARGS:password-new,ctl:ruleRemoveTargetByTag=OWASP_CRS;ARGS:password-confirm,ctl:ruleRemoveTargetByTag=OWASP_CRS;ARGS:client_secret,ctl:ruleRemoveTargetByTag=OWASP_CRS;ARGS:otp,ctl:ruleRemoveTargetByTag=OWASP_CRS;ARGS:totp,ctl:ruleRemoveTargetByTag=OWASP_CRS;ARGS:totpSecret,ctl:ruleRemoveTargetByTag=OWASP_CRS;ARGS:recoveryCodeInput,ctl:ruleRemoveTargetByTag=OWASP_CRS;ARGS:generatedRecoveryAuthnCodes,ctl:ruleRemoveTargetByTag=OWASP_CRS;ARGS:refresh_token,ctl:ruleRemoveTargetByTag=OWASP_CRS;ARGS:token,ctl:ruleRemoveTargetByTag=OWASP_CRS;ARGS:subject_token,ctl:ruleRemoveTargetByTag=OWASP_CRS;ARGS:client_assertion,ctl:ruleRemoveTargetByTag=OWASP_CRS;REQUEST_BODY"' \
  'SecRule SERVER_NAME "@streq auth.${SOVEREIGN_FQDN}" "id:10042,phase:1,pass,t:none,t:lowercase,nolog,chain"' \
  'SecRule REQUEST_FILENAME "@beginsWith /admin/realms/" "t:none,chain"' \
  'SecRule REQUEST_METHOD "@within POST PUT" "t:none,ctl:ruleRemoveTargetByTag=OWASP_CRS;ARGS:json.value,ctl:ruleRemoveTargetByTag=OWASP_CRS;ARGS:json.secret,ctl:ruleRemoveTargetByTag=OWASP_CRS;ARGS:json.credentials.0.value,ctl:ruleRemoveTargetByTag=OWASP_CRS;ARGS:json.credentials.1.value,ctl:ruleRemoveTargetByTag=OWASP_CRS;ARGS:json.password,ctl:ruleRemoveTargetByTag=OWASP_CRS;ARGS:json.smtpServer.password,ctl:ruleRemoveTargetByTag=OWASP_CRS;ARGS:json.config.clientSecret,ctl:ruleRemoveTargetByTag=OWASP_CRS;ARGS:json.bindCredential,ctl:ruleRemoveTargetByTag=OWASP_CRS;ARGS:json.config.bindCredential.0,ctl:ruleRemoveTargetByTag=OWASP_CRS;REQUEST_BODY"' \
  'SecRule SERVER_NAME "@streq auth.${SOVEREIGN_FQDN}" "id:10046,phase:1,pass,t:none,t:lowercase,nolog,chain"' \
  'SecRule REQUEST_FILENAME "@beginsWith /admin/realms" "t:none,chain"' \
  'SecRule REQUEST_FILENAME "@within /admin/realms/" "t:none,chain"' \
  'SecRule REQUEST_METHOD "@streq POST" "t:none,ctl:requestBodyAccess=Off"' \
  'SecRule SERVER_NAME "@streq auth.${SOVEREIGN_FQDN}" "id:10043,phase:1,pass,t:none,t:lowercase,nolog,chain"' \
  'SecRule REQUEST_FILENAME "@beginsWith /realms/" "t:none,setvar:tx.sign_in_path=1,ctl:ruleRemoveTargetById=931100;ARGS:redirect_uri,ctl:ruleRemoveTargetById=934110;ARGS:redirect_uri,ctl:ruleRemoveTargetById=932130;ARGS:redirect_uri,ctl:ruleRemoveTargetById=931100;ARGS:post_logout_redirect_uri,ctl:ruleRemoveTargetById=934110;ARGS:post_logout_redirect_uri,ctl:ruleRemoveTargetById=932130;ARGS:post_logout_redirect_uri"' \
  'SecRule SERVER_NAME "@streq auth.${SOVEREIGN_FQDN}" "id:10044,phase:1,pass,t:none,t:lowercase,nolog,chain"' \
  'SecRule REQUEST_FILENAME "@rx ^/admin/realms/[^/]+/clients(/[^/]+)?$" "t:none,chain"' \
  'SecRule REQUEST_METHOD "@within POST PUT" "t:none,setvar:tx.client_save=1,ctl:ruleRemoveTargetById=931100;ARGS:json.rootUrl,ctl:ruleRemoveTargetById=934110;ARGS:json.rootUrl,ctl:ruleRemoveTargetById=932130;ARGS:json.rootUrl,ctl:ruleRemoveTargetById=931100;ARGS:json.baseUrl,ctl:ruleRemoveTargetById=934110;ARGS:json.baseUrl,ctl:ruleRemoveTargetById=932130;ARGS:json.baseUrl,ctl:ruleRemoveTargetById=931100;ARGS:json.redirectUris.0,ctl:ruleRemoveTargetById=934110;ARGS:json.redirectUris.0,ctl:ruleRemoveTargetById=932130;ARGS:json.redirectUris.0,ctl:ruleRemoveTargetById=931100;ARGS:json.redirectUris.1,ctl:ruleRemoveTargetById=934110;ARGS:json.redirectUris.1,ctl:ruleRemoveTargetById=932130;ARGS:json.redirectUris.1,ctl:ruleRemoveTargetById=931100;ARGS:json.redirectUris.2,ctl:ruleRemoveTargetById=934110;ARGS:json.redirectUris.2,ctl:ruleRemoveTargetById=932130;ARGS:json.redirectUris.2,ctl:ruleRemoveTargetById=931100;ARGS:json.redirectUris.3,ctl:ruleRemoveTargetById=934110;ARGS:json.redirectUris.3,ctl:ruleRemoveTargetById=932130;ARGS:json.redirectUris.3,ctl:ruleRemoveTargetById=931100;ARGS:json.redirectUris.4,ctl:ruleRemoveTargetById=934110;ARGS:json.redirectUris.4,ctl:ruleRemoveTargetById=932130;ARGS:json.redirectUris.4,ctl:ruleRemoveTargetById=931100;ARGS:json.redirectUris.5,ctl:ruleRemoveTargetById=934110;ARGS:json.redirectUris.5,ctl:ruleRemoveTargetById=932130;ARGS:json.redirectUris.5,ctl:ruleRemoveTargetById=931100;ARGS:json.redirectUris.6,ctl:ruleRemoveTargetById=934110;ARGS:json.redirectUris.6,ctl:ruleRemoveTargetById=932130;ARGS:json.redirectUris.6,ctl:ruleRemoveTargetById=931100;ARGS:json.redirectUris.7,ctl:ruleRemoveTargetById=934110;ARGS:json.redirectUris.7,ctl:ruleRemoveTargetById=932130;ARGS:json.redirectUris.7,ctl:ruleRemoveTargetById=931100;ARGS:json.redirectUris.8,ctl:ruleRemoveTargetById=934110;ARGS:json.redirectUris.8,ctl:ruleRemoveTargetById=932130;ARGS:json.redirectUris.8,ctl:ruleRemoveTargetById=931100;ARGS:json.redirectUris.9,ctl:ruleRemoveTargetById=934110;ARGS:json.redirectUris.9,ctl:ruleRemoveTargetById=932130;ARGS:json.redirectUris.9,ctl:ruleRemoveTargetById=931100;ARGS:json.redirectUris.10,ctl:ruleRemoveTargetById=934110;ARGS:json.redirectUris.10,ctl:ruleRemoveTargetById=932130;ARGS:json.redirectUris.10,ctl:ruleRemoveTargetById=931100;ARGS:json.redirectUris.11,ctl:ruleRemoveTargetById=934110;ARGS:json.redirectUris.11,ctl:ruleRemoveTargetById=932130;ARGS:json.redirectUris.11,ctl:ruleRemoveTargetById=931100;ARGS:json.redirectUris.12,ctl:ruleRemoveTargetById=934110;ARGS:json.redirectUris.12,ctl:ruleRemoveTargetById=932130;ARGS:json.redirectUris.12,ctl:ruleRemoveTargetById=931100;ARGS:json.redirectUris.13,ctl:ruleRemoveTargetById=934110;ARGS:json.redirectUris.13,ctl:ruleRemoveTargetById=932130;ARGS:json.redirectUris.13,ctl:ruleRemoveTargetById=931100;ARGS:json.redirectUris.14,ctl:ruleRemoveTargetById=934110;ARGS:json.redirectUris.14,ctl:ruleRemoveTargetById=932130;ARGS:json.redirectUris.14,ctl:ruleRemoveTargetById=931100;ARGS:json.redirectUris.15,ctl:ruleRemoveTargetById=934110;ARGS:json.redirectUris.15,ctl:ruleRemoveTargetById=932130;ARGS:json.redirectUris.15,ctl:ruleRemoveTargetById=931100;ARGS:json.redirectUris.16,ctl:ruleRemoveTargetById=934110;ARGS:json.redirectUris.16,ctl:ruleRemoveTargetById=932130;ARGS:json.redirectUris.16,ctl:ruleRemoveTargetById=931100;ARGS:json.redirectUris.17,ctl:ruleRemoveTargetById=934110;ARGS:json.redirectUris.17,ctl:ruleRemoveTargetById=932130;ARGS:json.redirectUris.17,ctl:ruleRemoveTargetById=931100;ARGS:json.redirectUris.18,ctl:ruleRemoveTargetById=934110;ARGS:json.redirectUris.18,ctl:ruleRemoveTargetById=932130;ARGS:json.redirectUris.18,ctl:ruleRemoveTargetById=931100;ARGS:json.redirectUris.19,ctl:ruleRemoveTargetById=934110;ARGS:json.redirectUris.19,ctl:ruleRemoveTargetById=932130;ARGS:json.redirectUris.19,ctl:ruleRemoveTargetById=931100;ARGS:json.webOrigins.0,ctl:ruleRemoveTargetById=934110;ARGS:json.webOrigins.0,ctl:ruleRemoveTargetById=932130;ARGS:json.webOrigins.0,ctl:ruleRemoveTargetById=931100;ARGS:json.webOrigins.1,ctl:ruleRemoveTargetById=934110;ARGS:json.webOrigins.1,ctl:ruleRemoveTargetById=932130;ARGS:json.webOrigins.1,ctl:ruleRemoveTargetById=931100;ARGS:json.webOrigins.2,ctl:ruleRemoveTargetById=934110;ARGS:json.webOrigins.2,ctl:ruleRemoveTargetById=932130;ARGS:json.webOrigins.2,ctl:ruleRemoveTargetById=931100;ARGS:json.webOrigins.3,ctl:ruleRemoveTargetById=934110;ARGS:json.webOrigins.3,ctl:ruleRemoveTargetById=932130;ARGS:json.webOrigins.3,ctl:ruleRemoveTargetById=931100;ARGS:json.webOrigins.4,ctl:ruleRemoveTargetById=934110;ARGS:json.webOrigins.4,ctl:ruleRemoveTargetById=932130;ARGS:json.webOrigins.4,ctl:ruleRemoveTargetById=931100;ARGS:json.webOrigins.5,ctl:ruleRemoveTargetById=934110;ARGS:json.webOrigins.5,ctl:ruleRemoveTargetById=932130;ARGS:json.webOrigins.5,ctl:ruleRemoveTargetById=931100;ARGS:json.webOrigins.6,ctl:ruleRemoveTargetById=934110;ARGS:json.webOrigins.6,ctl:ruleRemoveTargetById=932130;ARGS:json.webOrigins.6,ctl:ruleRemoveTargetById=931100;ARGS:json.webOrigins.7,ctl:ruleRemoveTargetById=934110;ARGS:json.webOrigins.7,ctl:ruleRemoveTargetById=932130;ARGS:json.webOrigins.7,ctl:ruleRemoveTargetById=931100;ARGS:json.webOrigins.8,ctl:ruleRemoveTargetById=934110;ARGS:json.webOrigins.8,ctl:ruleRemoveTargetById=932130;ARGS:json.webOrigins.8,ctl:ruleRemoveTargetById=931100;ARGS:json.webOrigins.9,ctl:ruleRemoveTargetById=934110;ARGS:json.webOrigins.9,ctl:ruleRemoveTargetById=932130;ARGS:json.webOrigins.9,ctl:ruleRemoveTargetById=931100;ARGS:json.webOrigins.10,ctl:ruleRemoveTargetById=934110;ARGS:json.webOrigins.10,ctl:ruleRemoveTargetById=932130;ARGS:json.webOrigins.10,ctl:ruleRemoveTargetById=931100;ARGS:json.webOrigins.11,ctl:ruleRemoveTargetById=934110;ARGS:json.webOrigins.11,ctl:ruleRemoveTargetById=932130;ARGS:json.webOrigins.11,ctl:ruleRemoveTargetById=931100;ARGS:json.webOrigins.12,ctl:ruleRemoveTargetById=934110;ARGS:json.webOrigins.12,ctl:ruleRemoveTargetById=932130;ARGS:json.webOrigins.12,ctl:ruleRemoveTargetById=931100;ARGS:json.webOrigins.13,ctl:ruleRemoveTargetById=934110;ARGS:json.webOrigins.13,ctl:ruleRemoveTargetById=932130;ARGS:json.webOrigins.13,ctl:ruleRemoveTargetById=931100;ARGS:json.webOrigins.14,ctl:ruleRemoveTargetById=934110;ARGS:json.webOrigins.14,ctl:ruleRemoveTargetById=932130;ARGS:json.webOrigins.14,ctl:ruleRemoveTargetById=931100;ARGS:json.webOrigins.15,ctl:ruleRemoveTargetById=934110;ARGS:json.webOrigins.15,ctl:ruleRemoveTargetById=932130;ARGS:json.webOrigins.15,ctl:ruleRemoveTargetById=931100;ARGS:json.webOrigins.16,ctl:ruleRemoveTargetById=934110;ARGS:json.webOrigins.16,ctl:ruleRemoveTargetById=932130;ARGS:json.webOrigins.16,ctl:ruleRemoveTargetById=931100;ARGS:json.webOrigins.17,ctl:ruleRemoveTargetById=934110;ARGS:json.webOrigins.17,ctl:ruleRemoveTargetById=932130;ARGS:json.webOrigins.17,ctl:ruleRemoveTargetById=931100;ARGS:json.webOrigins.18,ctl:ruleRemoveTargetById=934110;ARGS:json.webOrigins.18,ctl:ruleRemoveTargetById=932130;ARGS:json.webOrigins.18,ctl:ruleRemoveTargetById=931100;ARGS:json.webOrigins.19,ctl:ruleRemoveTargetById=934110;ARGS:json.webOrigins.19,ctl:ruleRemoveTargetById=932130;ARGS:json.webOrigins.19,ctl:ruleRemoveTargetById=931100;ARGS:json.attributes.post.logout.redirect.uris,ctl:ruleRemoveTargetById=934110;ARGS:json.attributes.post.logout.redirect.uris,ctl:ruleRemoveTargetById=932130;ARGS:json.attributes.post.logout.redirect.uris,ctl:ruleRemoveTargetById=931100;ARGS:json.attributes.frontchannel.logout.url,ctl:ruleRemoveTargetById=934110;ARGS:json.attributes.frontchannel.logout.url,ctl:ruleRemoveTargetById=932130;ARGS:json.attributes.frontchannel.logout.url,ctl:ruleRemoveTargetById=933135;ARGS:json.rootUrl,ctl:ruleRemoveTargetById=932130;ARGS:json.name,ctl:ruleRemoveTargetById=933135;ARGS:json.name,ctl:ruleRemoveTargetById=931100;ARGS:json.adminUrl,ctl:ruleRemoveTargetById=931100;ARGS:json.attributes.backchannel.logout.url,ctl:ruleRemoveTargetById=931100;ARGS:json.attributes.jwks.url"' \
  'SecRule TX:sign_in_path "@eq 1" "id:10060,phase:2,deny,status:403,t:none,log,msg:'\''A shell expression in the return address of a sign-in'\'',severity:'\''CRITICAL'\'',chain"' \
  'SecRule ARGS:redirect_uri|ARGS:post_logout_redirect_uri "@rx \$(?:\(.*\)|\{.*\}|\[.*\])|[<>]\(.*\)|/[0-9A-Z_a-z]+\[!?.+\]|/\[(?:[^:].*|:|:[^:].*|::|::[^1].*|::1[^\]].*)\]" "t:none,t:cmdLine"' \
  'SecRule TX:client_save "@eq 1" "id:10061,phase:2,deny,status:403,t:none,log,msg:'\''A shell expression in an address of a sign-in client'\'',severity:'\''CRITICAL'\'',chain"' \
  'SecRule ARGS:json.baseUrl|ARGS:json.redirectUris.0|ARGS:json.redirectUris.1|ARGS:json.redirectUris.2|ARGS:json.redirectUris.3|ARGS:json.redirectUris.4|ARGS:json.redirectUris.5|ARGS:json.redirectUris.6|ARGS:json.redirectUris.7|ARGS:json.redirectUris.8|ARGS:json.redirectUris.9|ARGS:json.redirectUris.10|ARGS:json.redirectUris.11|ARGS:json.redirectUris.12|ARGS:json.redirectUris.13|ARGS:json.redirectUris.14|ARGS:json.redirectUris.15|ARGS:json.redirectUris.16|ARGS:json.redirectUris.17|ARGS:json.redirectUris.18|ARGS:json.redirectUris.19|ARGS:json.webOrigins.0|ARGS:json.webOrigins.1|ARGS:json.webOrigins.2|ARGS:json.webOrigins.3|ARGS:json.webOrigins.4|ARGS:json.webOrigins.5|ARGS:json.webOrigins.6|ARGS:json.webOrigins.7|ARGS:json.webOrigins.8|ARGS:json.webOrigins.9|ARGS:json.webOrigins.10|ARGS:json.webOrigins.11|ARGS:json.webOrigins.12|ARGS:json.webOrigins.13|ARGS:json.webOrigins.14|ARGS:json.webOrigins.15|ARGS:json.webOrigins.16|ARGS:json.webOrigins.17|ARGS:json.webOrigins.18|ARGS:json.webOrigins.19|ARGS:json.attributes.post.logout.redirect.uris|ARGS:json.attributes.frontchannel.logout.url "@rx \$(?:\(.*\)|\{.*\}|\[.*\])|[<>]\(.*\)|/[0-9A-Z_a-z]+\[!?.+\]|/\[(?:[^:].*|:|:[^:].*|::|::[^1].*|::1[^\]].*)\]" "t:none,t:cmdLine"' \
  'SecRule TX:client_save "@eq 1" "id:10062,phase:2,deny,status:403,t:none,log,msg:'\''A variable or a shell expression in the root address of a sign-in client'\'',severity:'\''CRITICAL'\'',chain"' \
  'SecRule ARGS:json.rootUrl "!@rx \A[$][{]auth(?:Base|Admin)Url[}]\z" "t:none,chain"' \
  'SecRule ARGS:json.rootUrl "@rx \$(?:\(.*\)|\{.*\}|\[.*\])|[<>]\(.*\)|/[0-9A-Z_a-z]+\[!?.+\]|/\[(?:[^:].*|:|:[^:].*|::|::[^1].*|::1[^\]].*)\]|\$\s*\{.*\}" "t:none,t:cmdLine"' \
  'SecRule TX:client_save "@eq 1" "id:10063,phase:2,deny,status:403,t:none,log,msg:'\''A variable or a shell expression in the name of a sign-in client'\'',severity:'\''CRITICAL'\'',chain"' \
  'SecRule ARGS:json.name "!@rx \A[$][{]client_[a-z-]+[}]\z" "t:none,chain"' \
  'SecRule ARGS:json.name "@rx \$(?:\(.*\)|\{.*\}|\[.*\])|[<>]\(.*\)|/[0-9A-Z_a-z]+\[!?.+\]|/\[(?:[^:].*|:|:[^:].*|::|::[^1].*|::1[^\]].*)\]|\$\s*\{.*\}" "t:none,t:cmdLine"' \
  'SecRule TX:client_save "@eq 1" "id:10064,phase:2,deny,status:403,t:none,log,msg:'\''The sign-in server would call an address of its own machine or network link'\'',severity:'\''CRITICAL'\'',chain"' \
  'SecRule ARGS:json.adminUrl|ARGS:json.attributes.backchannel.logout.url|ARGS:json.attributes.jwks.url "@rx (?i)^\s*(?:file|ftps?|https?)://(?:(?:0[0-9a-fx]*|127|169\.254)\.[0-9]|\[|(?:localhost|instance-data|metadata(?:\.google\.internal)?|0x[0-9a-f]+|[0-9]+)(?:[:/]|$))" "t:none"' \
  'SecRule TX:client_save "@eq 1" "id:10065,phase:2,deny,status:403,t:none,log,msg:'\''The sign-in server would call an address of its own machine or network link, behind the root address'\'',severity:'\''CRITICAL'\'',chain"' \
  'SecRule ARGS:json.adminUrl|ARGS:json.attributes.backchannel.logout.url|ARGS:json.attributes.jwks.url "@beginsWith /" "t:none,chain"' \
  'SecRule ARGS:json.rootUrl "@rx (?i)^\s*(?:file|ftps?|https?)://(?:(?:0[0-9a-fx]*|127|169\.254)\.[0-9]|\[|(?:localhost|instance-data|metadata(?:\.google\.internal)?|0x[0-9a-f]+|[0-9]+)(?:[:/]|$))" "t:none"' \
  'SecRule SERVER_NAME "@streq marketplace.${SOVEREIGN_FQDN}" "id:10047,phase:1,pass,t:none,t:lowercase,nolog,chain"' \
  'SecRule REQUEST_FILENAME "@rx ^/api/catalog/admin/(apps|industries)(/[0-9A-Za-z_-]+)?$" "t:none,chain"' \
  'SecRule REQUEST_METHOD "@within POST PUT" "t:none,ctl:ruleRemoveTargetById=932235;ARGS:json.tagline,ctl:ruleRemoveTargetById=932370;ARGS:json.tagline,ctl:ruleRemoveTargetById=942350;ARGS:json.tagline,ctl:ruleRemoveTargetById=932235;ARGS:json.description,ctl:ruleRemoveTargetById=932370;ARGS:json.description,ctl:ruleRemoveTargetById=942350;ARGS:json.description"' \
  'SecRule SERVER_NAME "@streq marketplace.${SOVEREIGN_FQDN}" "id:10048,phase:1,pass,t:none,t:lowercase,nolog,chain"' \
  'SecRule REQUEST_FILENAME "@rx ^/api/catalog/admin/apps(/[0-9A-Za-z_-]+)?$" "t:none,chain"' \
  'SecRule REQUEST_METHOD "@within POST PUT" "t:none,ctl:ruleRemoveTargetById=932260;ARGS:json.name,ctl:ruleRemoveTargetById=932260;ARGS:json.slug,ctl:ruleRemoveTargetById=932260;ARGS:json.dependencies.0,ctl:ruleRemoveTargetById=932260;ARGS:json.dependencies.1,ctl:ruleRemoveTargetById=932260;ARGS:json.dependencies.2,ctl:ruleRemoveTargetById=932260;ARGS:json.dependencies.3,ctl:ruleRemoveTargetById=932260;ARGS:json.dependencies.4,ctl:ruleRemoveTargetById=932260;ARGS:json.dependencies.5,ctl:ruleRemoveTargetById=932260;ARGS:json.dependencies.6,ctl:ruleRemoveTargetById=932260;ARGS:json.dependencies.7,ctl:ruleRemoveTargetById=932260;ARGS:json.dependencies.8,ctl:ruleRemoveTargetById=932260;ARGS:json.dependencies.9"' \
  'Include @owasp_crs/*.conf')"
for pack in $CORAZA_PACKS; do
  fixed_got="$(yq '[.. | select(has("directives_map")) | .directives_map.default] | .[0] | [.[1], .[22]] + .[57:101] | .[]' "$PACKS/$pack/compositions/waf-coraza.yaml")"
  if [ "$fixed_got" != "$fixed_want" ]; then
    echo "FAIL: $pack waf-coraza: slots 1, 22 and 57 to 100 read:" >&2
    printf '%s\n' "$fixed_got" >&2
    exit 1
  fi
done
if [ "$SLOTS" != 101 ]; then
  echo "FAIL: the directive list has $SLOTS slots; the Core Rule Set, slot 100, must be the last" >&2
  exit 1
fi
# The filter does not load when two rules have one number, and then no request
# passes the front. A patch writes its rule only for an object that asks for it,
# so a number it shares shows on that object alone.
twice="$(grep -v '^ *#' "$CORAZA" | grep -oE '["(,]id:[0-9]+' | grep -oE '[0-9]+' | sort | uniq -d | paste -sd ' ')"
if [ -n "$twice" ]; then
  echo "FAIL: two rules of waf-coraza have the number $twice" >&2
  exit 1
fi
# One entry, one directive: with several in one entry the filter's memory was
# damaged at some starts (platform/crossplane-claims/firewall-filter-measurements.md).
several="$(yq '[.. | select(has("directives_map")) | .directives_map.default[] | select(test("\n"))] | length' "$CORAZA")"
if [ "$several" != 0 ]; then
  echo "FAIL: $several entries of the directive list hold more than one directive" >&2
  exit 1
fi
# Envoy matches a host without regard to case. Every rule on SERVER_NAME
# lower-cases the request's host (t:none,t:lowercase); its patch lower-cases
# the object's host (Convert ToLower) before the one Format that writes the
# rule, and the text a combine adds holds no upper-case letter for ToLower to
# change. One line per directive patch: combine format || its transforms.
yq '.. | select(has("toFieldPath")) | select(.toFieldPath | test("directives_map")) | (.combine.string.fmt // "-") + " || " + ([(.transforms // [])[] | (.string.type // .type) + "=" + (.string.convert // .string.fmt // "")] | join(" >> "))' "$CORAZA" > "$TMP/directive-patches.txt"
host_rules="$(grep -F 'SERVER_NAME' "$TMP/directive-patches.txt" || true)"
host_count="$(grep -c . <<<"$host_rules" || true)"
if [ "$host_count" != 32 ]; then
  echo "FAIL: $host_count patches write a rule on SERVER_NAME; 8 host overrides x 3 and 8 exclusions are 32" >&2
  exit 1
fi
while IFS= read -r rule; do
  combine="${rule%% || *}"
  transforms="${rule#* || }"
  if [[ "$rule" != *',t:none,t:lowercase,'* ]] \
     || [[ "$transforms" != 'Convert=ToLower >> Format=SecRule SERVER_NAME "@streq %s'* ]] \
     || [[ "$transforms" == *' >> '*' >> '* ]] \
     || [[ "$combine" == *[[:upper:]]* ]]; then
    echo "FAIL: a rule on SERVER_NAME does not lower-case both hosts: $rule" >&2
    exit 1
  fi
done <<<"$host_rules"
fixed_host="$(yq '[.. | select(has("directives_map")) | .directives_map.default[] | select(test("SERVER_NAME")) | select(test(",t:none,t:lowercase,") | not)] | length' "$CORAZA")"
if [ "$fixed_host" != 0 ]; then
  echo "FAIL: $fixed_host fixed directives match SERVER_NAME without t:none,t:lowercase" >&2
  exit 1
fi
echo "  PASS ($(wc -l < "$TMP/slots.txt") patched slots of $SLOTS, each placeholder once, handed to both listeners as JSON text; $(grep -c . <<<"$fixed_want") fixed directives in 4 packs; $host_count host rules lower-cased)"

echo "[waf-composition] Case 4: both front listeners keep the source address off"
n="$(yq '[.. | select(has("cec.cilium.io/use-original-source-address")) | .["cec.cilium.io/use-original-source-address"] | select(. == "false")] | length' "$CORAZA")"
kinds="$(yq '[.. | select(has("base")) | .base | select(.kind == "CiliumEnvoyConfig")] | length' "$CORAZA")"
if [ "$kinds" -lt 2 ] || [ "$n" != "$kinds" ]; then
  echo "FAIL: $kinds CiliumEnvoyConfig bases, $n carry use-original-source-address \"false\"" >&2
  exit 1
fi
# The listeners go only to the edge nodes, where the Gateway binds and the
# filter file lies (WF2, WF3); without a nodeSelector cilium-envoy on every
# node would bind 443 and 80 and load a wasm file that is not there.
edge="$(yq '[.. | select(has("base")) | .base | select(.kind == "CiliumEnvoyConfig") | select(.spec.nodeSelector.matchLabels["catalyst.openova.io/node-role"] == "edge")] | length' "$CORAZA")"
if [ "$edge" != "$kinds" ]; then
  echo "FAIL: $kinds CiliumEnvoyConfig bases, $edge carry spec.nodeSelector catalyst.openova.io/node-role=edge" >&2
  exit 1
fi
placed="$(yq '[.. | select(has("base")) | .base | select(.kind == "CiliumEnvoyConfig") | select(.spec.nodeSelector.matchLabels["catalyst.openova.io/coraza-filter"] == "placed")] | length' "$CORAZA")"
if [ "$placed" != "$kinds" ]; then
  echo "FAIL: $kinds CiliumEnvoyConfig bases, $placed carry spec.nodeSelector catalyst.openova.io/coraza-filter=placed" >&2
  exit 1
fi
# [::] beside the 0.0.0.0 of the Gateway's listeners: Envoy refuses a second
# listener on one address and does not try again.
bind="$(yq '.spec.pipeline[0].input.resources[].base.spec.resources[0] | .name + " " + .address.socketAddress.address + " " + (.address.socketAddress.ipv4Compat | tostring) + " " + (.address.socketAddress.portValue | tostring)' "$CORAZA")"
if [ "$bind" != "$(printf '%s\n' 'front-https :: true 443' 'front-http :: true 80')" ]; then
  echo "FAIL: the front listeners bind: $bind" >&2
  exit 1
fi
# The check of the host stands before the filter that judges by the host.
hosts_first="$(yq '.. | select(has("httpFilters")) | .statPrefix + " " + ([.httpFilters[].name | sub("envoy.filters.http.", "")] | join(" ")) + " " + .httpFilters[0].typedConfig.rules.action + " " + .httpFilters[0].typedConfig.rules.policies.well-formed-host.permissions[0].header.name + " " + .httpFilters[0].typedConfig.rules.policies.well-formed-host.permissions[0].header.stringMatch.safeRegex.regex' "$CORAZA")"
form='router ALLOW :authority [A-Za-z0-9._-]+(:[0-9]*)?'
if [ "$hosts_first" != "$(printf '%s\n' "front-https rbac wasm rbac $form" "front-https rbac wasm rbac $form" "front-http rbac wasm $form")" ]; then
  echo "FAIL: the HTTP filters of the Organizations' chain and the two listeners read:" >&2
  printf '%s\n' "$hosts_first" >&2
  exit 1
fi
# On HTTPS the host is the name of the TLS handshake, or the answer is 421: the
# first filter notes it, the third refuses what is not noted as allowed.
# tests/waf/front sends the requests.
tls_names="$(yq -o=json -I=0 '.. | select(has("httpFilters")) | [.statPrefix, .httpFilters[0].typedConfig.shadowRules.action, .httpFilters[0].typedConfig.shadowRules.policies.host-of-the-tls-name.condition.callExpr.function, .httpFilters[2].typedConfig.rules.action, .httpFilters[2].typedConfig.rules.policies.host-of-the-tls-name.permissions[0].metadata.value.stringMatch.exact, .localReplyConfig.mappers[0].statusCode, .localReplyConfig.mappers[0].filter.metadataFilter.matcher.value.stringMatch.exact]' "$CORAZA")"
https_form='["front-https","ALLOW","startsWith","ALLOW","allowed",421,"denied"]'
if [ "$tls_names" != "$(printf '%s\n' "$https_form" "$https_form" '["front-http",null,null,null,null,null,null]')" ]; then
  echo "FAIL: the check of the TLS name in the Organizations' chain and the two listeners reads:" >&2
  printf '%s\n' "$tls_names" >&2
  exit 1
fi
filter_nodes="$(grep -A1 -E '^ *nodeSelector:' "$REPO/platform/cilium/chart/templates/coraza-filter.yaml" || true)"
if ! grep -qE '^ *catalyst\.openova\.io/node-role: edge$' <<<"$filter_nodes"; then
  echo "FAIL: platform/cilium coraza-filter.yaml no longer places the filter file on catalyst.openova.io/node-role=edge" >&2
  exit 1
fi
# Every connection manager accepts the websocket upgrade, as the Gateway's own
# listeners do; without it Envoy answers 403 to every Upgrade request. The chain
# that hands TLS on unread has no connection manager.
ws_want="$(printf '%s\n' 'front-https 1 websocket' 'front-passthrough 0 ' 'front-https 1 websocket' 'front-http 1 websocket')"
for pack in $CORAZA_PACKS; do
  ws_got="$(yq '.. | select(has("statPrefix")) | .statPrefix + " " + ((.upgradeConfigs // []) | length | tostring) + " " + ([(.upgradeConfigs // [])[] | .upgradeType] | join(","))' "$PACKS/$pack/compositions/waf-coraza.yaml")"
  if [ "$ws_got" != "$ws_want" ]; then
    echo "FAIL: $pack waf-coraza connection managers (statPrefix, upgrades, types):" >&2
    printf '%s\n' "$ws_got" >&2
    exit 1
  fi
done
# The HTTPS front answers for what the shared Gateway's HTTPS listeners answer
# for: its host names and certificates are the two variables that
# bp-sovereign-tls-vars reads from those listeners, which the Kustomization
# provider-compositions substitutes. It offers HTTP/2 and HTTP/1.1.
front_want="$(printf '%s\n' '${SHARED_FRONT_SERVER_NAMES}' '${SHARED_FRONT_CERTIFICATES}' 'h2 http/1.1')"
for pack in $CORAZA_PACKS; do
  front_got="$(yq '.spec.pipeline[0].input.resources[] | select(.name == "front-https") | .base.spec.resources[0].filterChains[0] | [.filterChainMatch.serverNames, .transportSocket.typedConfig.commonTlsContext.tlsCertificateSdsSecretConfigs, (.transportSocket.typedConfig.commonTlsContext.alpnProtocols | join(" "))] | .[]' "$PACKS/$pack/compositions/waf-coraza.yaml")"
  if [ "$front_got" != "$front_want" ]; then
    echo "FAIL: $pack waf-coraza front-https server names, certificates and protocols read:" >&2
    printf '%s\n' "$front_got" >&2
    exit 1
  fi
done
# The firewall of the console's own Gateway (NET-634): the ports that Gateway has
# where it listens on the nodes, and its names and certificates.
console="$(yq -o=json -I=0 '[.spec.pipeline[0].input.environment.patches[] | select(.toFieldPath == "console") | .transforms[0].match.patterns[] | [.literal, .result.httpsPort, .result.httpPort, .result.serverNames, .result.certificates]]' "$CORAZA")"
if [ "$console" != '[["cilium-gateway-console",8443,8080,"${CONSOLE_FRONT_SERVER_NAMES}","${CONSOLE_FRONT_CERTIFICATES}"]]' ]; then
  echo "FAIL: the front of the console's own Gateway reads: $console" >&2
  exit 1
fi
# The hosts of Organizations get the first chain over again: the same filters,
# limits and protocols, other names and certificates.
chain_got="$(yq -o=json '.spec.pipeline[0].input.environment.patches[] | select(.toFieldPath == "organizationChain") | .transforms[0].match.fallbackValue | sort_keys(..)' "$CORAZA")"
chain_want="$(yq -o=json '.spec.pipeline[0].input.resources[] | select(.name == "front-https") | .base.spec.resources[0].filterChains[0] | del(.filterChainMatch.serverNames) | del(.transportSocket.typedConfig.commonTlsContext.tlsCertificateSdsSecretConfigs) | sort_keys(..)' "$CORAZA")"
if [ -z "$chain_got" ] || [ "$chain_got" != "$chain_want" ]; then
  echo "FAIL: the filter chain of the Organizations' hosts differs from the front's first one:" >&2
  diff <(printf '%s\n' "$chain_want") <(printf '%s\n' "$chain_got") >&2 || true
  exit 1
fi
VARS="$REPO/platform/sovereign-tls-vars/chart/templates/configmap.yaml"
for name in SHARED_FRONT_SERVER_NAMES SHARED_FRONT_CERTIFICATES CONSOLE_FRONT_SERVER_NAMES CONSOLE_FRONT_CERTIFICATES; do
  if ! grep -qE "^  $name: " "$VARS"; then
    echo "FAIL: $VARS does not write $name" >&2
    exit 1
  fi
done
source_got="$(yq '.spec.postBuild.substituteFrom[] | select(.name == "sovereign-tls-vars") | .kind + " " + (.optional | tostring)' "$REPO/clusters/_template/root/base-primary/provider-compositions.yaml")"
if [ "$source_got" != "ConfigMap true" ]; then
  echo "FAIL: provider-compositions reads sovereign-tls-vars as '$source_got', expected an optional ConfigMap" >&2
  exit 1
fi
echo "  PASS ($kinds listeners, on edge nodes that hold the filter, on [::], the host checked first, websocket upgrade on both, zones and certificates of the shared Gateway, HTTP/2, in every pack)"

echo "[waf-composition] Case 5: the admission policy renders the rules of WF4"
helm template smoke-cp . --skip-tests --show-only templates/policies/waf-admission.yaml > "$TMP/vap.yaml"
yq 'select(.kind == "ValidatingAdmissionPolicy") | .spec.validations[].expression' "$TMP/vap.yaml" > "$TMP/rules.txt"
for want_rule in "object.metadata.name == 'cilium-gate-bee0b646' && object.spec.gatewayRef.name == 'cilium-gateway-console'" 'object.spec.ruleSet.version in ["4.14.0"]' 'oldObject.spec.ruleSet.version == object.spec.ruleSet.version' "e.pathPrefix == '/'" '>= variables.today' "duration('4320h')" "object.spec.gatewayRef.name == 'cilium-gateway'"; do
  if ! grep -qF "$want_rule" "$TMP/rules.txt"; then
    echo "FAIL: no validation of the admission policy holds: $want_rule" >&2
    exit 1
  fi
done
got="$(yq 'select(.kind == "ValidatingAdmissionPolicy") | .spec.failurePolicy' "$TMP/vap.yaml") $(yq 'select(.kind == "ValidatingAdmissionPolicyBinding") | .spec.policyName + " " + (.spec.validationActions | join(","))' "$TMP/vap.yaml")"
if [ "$got" != "Fail openova-webapplicationfirewall Deny" ]; then
  echo "FAIL: policy failurePolicy / binding is '$got'" >&2
  exit 1
fi
helm template smoke-cp . --skip-tests --show-only templates/policies/waf-admission.yaml \
  --set 'waf.ruleSetVersions={4.14.0,4.15.0}' > "$TMP/vap2.yaml"
if ! grep -qF 'object.spec.ruleSet.version in ["4.14.0","4.15.0"]' "$TMP/vap2.yaml"; then
  echo "FAIL: waf.ruleSetVersions does not reach the version rule" >&2
  exit 1
fi
for bad in 'waf.ruleSetVersions=null' 'waf.ruleSetVersions={4.14}' 'waf.ruleSetVersions={4.14.0"]}'; do
  if helm template smoke-cp . --skip-tests --show-only templates/policies/waf-admission.yaml \
       --set "$bad" > "$TMP/vap-bad.out" 2> "$TMP/vap-bad.err"; then
    echo "FAIL: $bad rendered; it must refuse the render" >&2
    exit 1
  fi
  if ! grep -q "waf.ruleSetVersions" "$TMP/vap-bad.err"; then
    echo "FAIL: $bad failed without the sentence:" >&2
    cat "$TMP/vap-bad.err" >&2
    exit 1
  fi
done
echo "  PASS (version list from values, empty or malformed list refused, pathPrefix /, past and 180-day expiry, one front for the shared Gateway, Fail and Deny)"

echo "[waf-composition] Case 6: waf-native turns mode and level into the module's strings"
# Each patch into vars or status.effectiveMode, as from > to: its transforms,
# each as its type, then its map entries, convert type, string type and
# replace pair, whichever it has.
yq '.. | select(has("transforms")) | select(.toFieldPath | test("vars\[|effectiveMode")) | .fromFieldPath + " > " + .toFieldPath + ": " + ([.transforms[] | [.type, ([(.map // {}) | to_entries | .[] | .key + "=" + .value] | join(",")), (.convert.toType // ""), (.string.type // ""), ([(.string.replace // {}) | to_entries | .[] | .value] | join("="))] | map(select(. != "")) | join(" ")] | join("; "))' "$NATIVE" > "$TMP/native-maps.txt"
printf '%s\n' \
  'spec.mode > spec.forProvider.vars[2].value: string Replace detect=log' \
  'spec.level > spec.forProvider.vars[3].value: convert string; string Replace 4=3' \
  'spec.forProvider.vars[2].value > status.effectiveMode: map log=detect,block=block' > "$TMP/native-maps.want"
if ! cmp -s "$TMP/native-maps.txt" "$TMP/native-maps.want"; then
  echo "FAIL: the transforms of waf-native differ from the contract:" >&2
  diff "$TMP/native-maps.want" "$TMP/native-maps.txt" >&2 || true
  exit 1
fi
vars="$(yq '[.. | select(has("vars")) | .vars[] | .key] | join(" ")' "$NATIVE")"
if [ "$vars" != "waf_name hosts_json protection_mode level primary_dns secondary_dns" ]; then
  echo "FAIL: waf-native vars are '$vars'; vars[2] must be protection_mode and vars[3] level" >&2
  exit 1
fi
echo "  PASS (mode by Replace detect=log, level by convert and Replace 4=3, status map)"

echo "[waf-composition] Case 7: one writer per status field (NET-258)"
# The Compositions write status.composed; status.ready, reason and lastProofAt
# are the hourly proof's alone (bp-conformance CronJob conformance-waf-proof).
for file in "$PACKS"/*/compositions/waf-*.yaml; do
  owned="$(yq '[.. | select(has("toFieldPath")) | .toFieldPath | select(test("^status\.(ready|reason|lastProofAt|nodes)$"))] | join(" ")' "$file")"
  if [ -n "$owned" ]; then
    echo "FAIL: $file patches $owned; only the hourly proof writes it" >&2
    exit 1
  fi
  composed="$(yq '[.. | select(has("toFieldPath")) | select(.toFieldPath == "status.composed")] | length' "$file")"
  if [ "$composed" != 1 ]; then
    echo "FAIL: $composed patches of $file write status.composed; exactly one must" >&2
    exit 1
  fi
done
status="$(yq -o=json -I=0 '.spec.versions[0].schema.openAPIV3Schema.properties.status.properties | {"composed": .composed.type, "ready": .ready.type, "reason": .reason.enum, "lastProofAt": (.lastProofAt.type + " " + .lastProofAt.format), "nodes": [.nodes.items.properties.state.enum, .nodes.items.properties.traffic.enum]}' "$TMP/xrd.yaml")"
if [ "$status" != '{"composed":"boolean","ready":"boolean","reason":["NotProvenYet","NotComposed","Unreachable","ProofFailed","PortsInUse"],"lastProofAt":"string date-time","nodes":[["Running","NotRunning","NoAnswer"],["Judged","Passed","Refused"]]}' ]; then
  echo "FAIL: the XRD status of composed, ready, reason, lastProofAt and nodes is $status" >&2
  exit 1
fi
echo "  PASS (every pack: status.composed from the Composition, no patch of ready, reason, lastProofAt or nodes; the XRD defines all five)"

echo "[waf-composition] all cases passed"
