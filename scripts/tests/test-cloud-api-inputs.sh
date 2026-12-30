#!/bin/sh
# test-cloud-api-inputs.sh: the scripts that call a cloud's API with a deployment's variables
# document take the cloud API domain and region from that document and nowhere else, with no
# default (scripts/cloud-api-inputs.sh, sourced by scripts/prov-preflight.sh,
# scripts/region-kill-drill.sh and scripts/reclaim-obs-orphans.sh).
#
# Part 1 runs cloud_api_inputs on a table of documents: every absent, empty and malformed domain
# and region is refused with the sentence that names it; a well-formed pair is used. Part 2 runs
# each script with stand-ins on the PATH: python3 (a program on standard input is a call to the
# cloud: its arguments are recorded and a canned answer printed; any other use runs the real
# python3), curl, kubectl, git and gh. A good document gives each call the host
# <service>.region-1.example-cloud.test; a refused one stops before any call. Part 3 runs
# scripts/reclaim-obs-orphans.sh with the real python3 and its no-network hook OBS_STUB_DIR: the
# endpoint it prints is the one the document gives. Part 4 runs checks 3 and 3f of
# scripts/prov-preflight.sh in the real python3 on a canned address list (its hook EIP_STUB_FILE):
# PREFLIGHT_KEEP_EIPS empty refuses every address besides the bastion's as before; a listed address is
# passed over; a leftover not listed still refuses; a listed address the project does not hold refuses.
#
# Usage: sh scripts/tests/test-cloud-api-inputs.sh   Exit 0: every case passed. Needs bash and jq.
set -u
export KUBECONFIG=/dev/null LC_ALL=C
here="$(cd "$(dirname "$0")/../.." && pwd)"
t="$(mktemp -d)"
trap 'rm -rf "$t"' EXIT
real_py="$(command -v python3)"
bash_bin="$(command -v bash)"
failed=0
ok() { echo "ok   $1"; }
no() {
  echo "FAIL $1"
  failed=1
}

# doc <name> <JSON text>: writes the variables document $t/<name>.json.
doc() { printf '%s\n' "$2" > "$t/$1.json"; }
KEYS='"huawei_access_key":"ak","huawei_secret_key":"sk","huawei_project_id":"p1"'
GOOD_REGIONS='"regions":[{"code":"region-1-a","cloud_region":"region-1"},{"code":"region-1-b","cloud_region":"region-1"}]'
doc good "{$KEYS,\"cloud_api_domain\":\"example-cloud.test\",$GOOD_REGIONS}"

# ---- Part 1: the table of cloud_api_inputs --------------------------------------------------------
# inputs <document>: "<exit>|<domain>|<region>|<refusal>" of cloud_api_inputs.
inputs() {
  "$bash_bin" -c '. "$1"; cloud_api_inputs "$2"; printf "%s|%s|%s|%s\n" "$?" "$CLOUD_API_DOMAIN" "$CLOUD_REGION" "$CLOUD_API_REFUSAL"' \
    _ "$here/scripts/cloud-api-inputs.sh" "$1"
}
used() { # used <case> <JSON text>: the pair example-cloud.test / region-1 is used
  doc case "$2"
  got="$(inputs "$t/case.json")"
  [ "$got" = "0|example-cloud.test|region-1|" ] && ok "inputs: $1 is used" || no "inputs: $1 is used: $got"
}
refused() { # refused <case> <JSON text> <text the sentence carries>
  doc case "$2"
  got="$(inputs "$t/case.json")"
  case "$got" in
    "1|||"*"$3"*) ok "inputs: $1 is refused" ;;
    *) no "inputs: $1 is refused with '$3': $got" ;;
  esac
}
R1="$GOOD_REGIONS"
used "a domain and the region of every region" "{\"cloud_api_domain\":\"example-cloud.test\",$R1}"
used "a domain and a single region" "{\"cloud_api_domain\":\"example-cloud.test\",\"regions\":[{\"cloud_region\":\"region-1\"}]}"
refused "a document without cloud_api_domain" "{$R1}" "gives no cloud_api_domain, the API domain of the cloud's installation"
refused "an empty cloud_api_domain" "{\"cloud_api_domain\":\"\",$R1}" "gives no cloud_api_domain"
refused "a null cloud_api_domain" "{\"cloud_api_domain\":null,$R1}" "gives no cloud_api_domain"
for bad in "https://example-cloud.test" "Example-Cloud.test" "example_cloud.test" "example-cloud" ".example-cloud.test" \
  "example..test" "-example.test" "example-.test" "example-cloud.test." "example.-cloud.test" "example cloud.test" \
  "example-cloud.test/v3" "\${CLOUD_API_DOMAIN}"; do
  refused "the cloud_api_domain '$bad'" "{\"cloud_api_domain\":\"$bad\",$R1}" "the cloud_api_domain '$bad' of the variables document $t/case.json is not a domain name"
done
refused "a cloud_api_domain that is a number" "{\"cloud_api_domain\":5,$R1}" "the cloud_api_domain '5' of the variables document"
refused "a cloud_api_domain that is an object" "{\"cloud_api_domain\":{\"a\":1},$R1}" "is not a domain name"
refused "a cloud_api_domain with a tab" "{\"cloud_api_domain\":\"example\\tcloud.test\",$R1}" "is not a domain name"
D='"cloud_api_domain":"example-cloud.test"'
refused "a document without regions" "{$D}" "gives no regions[0].cloud_region, the cloud region of the installation"
refused "an empty regions" "{$D,\"regions\":[]}" "gives no regions[0].cloud_region"
refused "a first region without cloud_region" "{$D,\"regions\":[{\"code\":\"region-1-a\"}]}" "gives no regions[0].cloud_region"
refused "an empty cloud_region" "{$D,\"regions\":[{\"cloud_region\":\"\"}]}" "gives no regions[0].cloud_region"
refused "a null cloud_region" "{$D,\"regions\":[{\"cloud_region\":null}]}" "gives no regions[0].cloud_region"
for bad in "Region-1" "region_1" "-region-1" "region-1-" "region.1" "region 1" "\${CLOUD_REGION}"; do
  refused "the cloud_region '$bad'" "{$D,\"regions\":[{\"cloud_region\":\"$bad\"}]}" "the regions[0].cloud_region '$bad' of the variables document $t/case.json is not a cloud region name"
done
refused "a cloud_region that is an object" "{$D,\"regions\":[{\"cloud_region\":{\"a\":1}}]}" "is not a cloud region name"
refused "a regions that is a text" "{$D,\"regions\":\"region-1\"}" "cannot be read as a JSON object whose regions is a list"
refused "a document that is not JSON" "not json" "cannot be read as a JSON object whose regions is a list"
refused "a document that is a list" "[1]" "cannot be read as a JSON object whose regions is a list"
got="$(inputs "$t/absent.json")"
case "$got" in "1|||"*"cannot be read"*) ok "inputs: a document that does not exist is refused" ;; *) no "inputs: a missing document: $got" ;; esac
got="$(PATH="$t/empty" inputs "$t/good.json")"
case "$got" in "1|||jq is not on the PATH"*) ok "inputs: without jq, refused" ;; *) no "inputs: without jq: $got" ;; esac

# ---- Part 2: each script, with stand-ins on the PATH ---------------------------------------------
mkdir -p "$t/bin" "$t/empty"
cat > "$t/bin/python3" << 'EOF'
#!/bin/sh
# A program on standard input is a call to the cloud: record its arguments, print STUB_ANSWER; with
# EIP_STUB_FILE set, the program that reads it runs in the real python3.
if [ "${1:-}" = "-" ]; then
  shift
  printf '%s\n' "$*" >> "$T/calls"
  prog="$(cat)"
  case "${EIP_STUB_FILE:+hook}$prog" in hook*EIP_STUB_FILE*) printf '%s\n' "$prog" | "$REAL_PY" - "$@"; exit $? ;; esac
  printf '%s\n' "${STUB_ANSWER:-0}"
  exit 0
fi
exec "$REAL_PY" "$@"
EOF
printf '#!/bin/sh\necho %s\n' "'{\"deployments\":[]}'" > "$t/bin/curl"
printf '#!/bin/sh\nexit 1\n' > "$t/bin/kubectl"
printf '#!/bin/sh\nexit 1\n' > "$t/bin/git"
printf '#!/bin/sh\nexit 1\n' > "$t/bin/gh"
chmod +x "$t/bin/"*
mkdir -p "$t/product"
export T="$t" REAL_PY="$real_py"
unset BEARER COOK GITOPS_BRANCH PREFLIGHT_BEFORE_WIPE REGION_A_TOKEN PROTECT OBS_STUB_DIR OBS_STUB_FILE EIP_STUB_FILE PREFLIGHT_KEEP_EIPS

hosts() { [ -s "$t/calls" ] && awk '{ print $NF }' "$t/calls" | tr '\n' ' '; }

# preflight <document> [before]: scripts/prov-preflight.sh with the stand-ins; its output in $t/out.
preflight() {
  : > "$t/calls"
  PATH="$t/bin:$PATH" HW_TFVARS="$1" PREFLIGHT_BEFORE_WIPE="${2:-0}" PREFLIGHT_ROLLOUT_WAIT=0 PREFLIGHT_PRODUCT_ROOT="$t/product" \
    "$bash_bin" "$here/scripts/prov-preflight.sh" hw999.example.test auto-hw999 > "$t/out" 2>&1
  echo "$?" > "$t/rc"
}
preflight "$t/good.json"
want="vpc.region-1.example-cloud.test ecs.region-1.example-cloud.test vpc.region-1.example-cloud.test evs.region-1.example-cloud.test obs.region-1.example-cloud.test "
[ "$(hosts)" = "$want" ] && ok "prov-preflight: checks 3, 3b, 3c, 3d and 3e call <service>.region-1.example-cloud.test of the document" \
  || no "prov-preflight: the hosts of the calls: '$(hosts)'"
grep -q -F '  ❌ 3. ' "$t/out" && no "prov-preflight: a good document is refused at check 3" || ok "prov-preflight: a good document is not refused at check 3"
doc nodomain "{$KEYS,$GOOD_REGIONS}"
preflight "$t/nodomain.json"
if [ ! -s "$t/calls" ] && [ "$(cat "$t/rc")" = 1 ] && grep -q -F "  ❌ 3. the variables document $t/nodomain.json gives no cloud_api_domain" "$t/out"; then
  ok "prov-preflight: a document without cloud_api_domain fails check 3 and calls nothing"
else no "prov-preflight: without cloud_api_domain: rc $(cat "$t/rc"), calls '$(hosts)', $(grep -F ' 3. ' "$t/out")"; fi
doc badregion "{$KEYS,\"cloud_api_domain\":\"example-cloud.test\",\"regions\":[{\"cloud_region\":\"Region-1\"}]}"
preflight "$t/badregion.json"
if [ ! -s "$t/calls" ] && grep -q -F "  ❌ 3. the regions[0].cloud_region 'Region-1' of the variables document $t/badregion.json is not a cloud region name" "$t/out"; then
  ok "prov-preflight: a malformed cloud_region fails check 3 and calls nothing"
else no "prov-preflight: a malformed cloud_region: calls '$(hosts)', $(grep -F ' 3. ' "$t/out")"; fi
doc noregion "{$KEYS,\"cloud_api_domain\":\"example-cloud.test\"}"
preflight "$t/noregion.json" 1
if [ ! -s "$t/calls" ] && grep -q -F "  ❌ 3. the variables document $t/noregion.json gives no regions[0].cloud_region" "$t/out"; then
  ok "prov-preflight: before the wipe, a document without a cloud region fails check 3"
else no "prov-preflight: before the wipe, without a cloud region: $(grep -F ' 3. ' "$t/out")"; fi
preflight "$t/good.json" 1
if [ ! -s "$t/calls" ] && grep -q -F '  ⏭ 3. skipped before the wipe' "$t/out" && ! grep -q -F '  ❌ 3. ' "$t/out"; then
  ok "prov-preflight: before the wipe, a good document skips check 3"
else no "prov-preflight: before the wipe, a good document: $(grep -F ' 3. ' "$t/out")"; fi

# drill <document> <token> <command...>: scripts/region-kill-drill.sh with the stand-ins.
drill() {
  : > "$t/calls"
  d="$1" k="$2"
  shift 2
  PATH="$t/bin:$PATH" HW_TFVARS="$d" REGION_A_TOKEN="$k" STUB_ANSWER='[{"id":"i-1","name":"t1-region-1-a-cp1","status":"ACTIVE"}]' \
    "$bash_bin" "$here/scripts/region-kill-drill.sh" "$@" > "$t/out" 2>&1
  echo "$?" > "$t/rc"
}
drill "$t/good.json" -region-1-a- discover
if [ "$(hosts)" = "ecs.region-1.example-cloud.test " ] && grep -q -F -- ' -region-1-a- ' "$t/calls" && grep -q -F 'i-1 t1-region-1-a-cp1' "$t/out"; then
  ok "region-kill-drill: discover calls ecs.region-1.example-cloud.test of the document with the token"
else no "region-kill-drill: discover: calls '$(cat "$t/calls")', $(tail -2 "$t/out")"; fi
drill "$t/good.json" -region-1-a- kill --arm
if [ "$(hosts)" = "ecs.region-1.example-cloud.test ecs.region-1.example-cloud.test " ] && grep -q -F '{"os-stop": {"type": "HARD", "servers": [{"id": "i-1"}]}}' "$t/calls"; then
  ok "region-kill-drill: the os-stop action calls ecs.region-1.example-cloud.test of the document"
else no "region-kill-drill: kill --arm: calls '$(cat "$t/calls")'"; fi
drill "$t/nodomain.json" -region-1-a- discover
if [ ! -s "$t/calls" ] && [ "$(cat "$t/rc")" = 2 ] && grep -q -F "!! the variables document $t/nodomain.json gives no cloud_api_domain" "$t/out"; then
  ok "region-kill-drill: a document without cloud_api_domain is refused before any call"
else no "region-kill-drill: without cloud_api_domain: rc $(cat "$t/rc"), $(cat "$t/out")"; fi
drill "$t/noregion.json" -region-1-a- discover
if [ ! -s "$t/calls" ] && [ "$(cat "$t/rc")" = 2 ] && grep -q -F "gives no regions[0].cloud_region" "$t/out"; then
  ok "region-kill-drill: a document without a cloud region is refused before any call"
else no "region-kill-drill: without a cloud region: rc $(cat "$t/rc"), $(cat "$t/out")"; fi
drill "$t/good.json" "" discover
if [ ! -s "$t/calls" ] && [ "$(cat "$t/rc")" = 2 ] && grep -q -F '!! REGION_A_TOKEN is not set' "$t/out"; then
  ok "region-kill-drill: without REGION_A_TOKEN, refused before any call"
else no "region-kill-drill: without REGION_A_TOKEN: rc $(cat "$t/rc"), $(cat "$t/out")"; fi
for bad in - -- region-1-a -region-1-a region-1-a- -Region-1-a- -region_1-a- "-region 1-" -region--1-; do
  drill "$t/good.json" "$bad" discover
  if [ ! -s "$t/calls" ] && [ "$(cat "$t/rc")" = 2 ] && grep -q -F -- "!! REGION_A_TOKEN '$bad' is not -<region code>-" "$t/out"; then
    ok "region-kill-drill: the token '$bad' is refused before any call"
  else no "region-kill-drill: the token '$bad': rc $(cat "$t/rc"), $(cat "$t/out")"; fi
done

# reclaim <document>: scripts/reclaim-obs-orphans.sh --dry-run with the stand-ins.
reclaim() {
  : > "$t/calls"
  PATH="$t/bin:$PATH" HW_TFVARS="$1" PROTECT=t1 "$bash_bin" "$here/scripts/reclaim-obs-orphans.sh" --dry-run > "$t/out" 2>&1
  echo "$?" > "$t/rc"
}
reclaim "$t/good.json"
[ "$(hosts)" = "obs.region-1.example-cloud.test " ] && ok "reclaim-obs-orphans: calls obs.region-1.example-cloud.test of the document" \
  || no "reclaim-obs-orphans: calls '$(hosts)'"
reclaim "$t/nodomain.json"
if [ ! -s "$t/calls" ] && [ "$(cat "$t/rc")" = 2 ] && grep -q -F "the variables document $t/nodomain.json gives no cloud_api_domain" "$t/out"; then
  ok "reclaim-obs-orphans: a document without cloud_api_domain is refused before any call"
else no "reclaim-obs-orphans: without cloud_api_domain: rc $(cat "$t/rc"), $(cat "$t/out")"; fi
reclaim "$t/badregion.json"
if [ ! -s "$t/calls" ] && [ "$(cat "$t/rc")" = 2 ] && grep -q -F "the regions[0].cloud_region 'Region-1'" "$t/out"; then
  ok "reclaim-obs-orphans: a malformed cloud region is refused before any call"
else no "reclaim-obs-orphans: a malformed cloud region: rc $(cat "$t/rc"), $(cat "$t/out")"; fi

# ---- Part 3: the endpoint the real program uses --------------------------------------------------
mkdir -p "$t/obs"
printf '%s\n' '<ListAllMyBucketsResult><Buckets></Buckets></ListAllMyBucketsResult>' > "$t/obs/list_buckets.xml"
HW_TFVARS="$t/good.json" PROTECT=t1 OBS_STUB_DIR="$t/obs" "$bash_bin" "$here/scripts/reclaim-obs-orphans.sh" --dry-run > "$t/out" 2>&1
grep -q -F 'OBS endpoint: obs.region-1.example-cloud.test (' "$t/out" \
  && ok "reclaim-obs-orphans: the real program uses the endpoint obs.region-1.example-cloud.test of the document" \
  || no "reclaim-obs-orphans: the real program: $(cat "$t/out")"

# ---- Part 4: checks 3 and 3f on a canned address list ---------------------------------------------
bastion="$(sed -n 's/^BASTION_EIP="\(.*\)"$/\1/p' "$here/scripts/prov-preflight.sh")"
up() { printf ',{"public_ip_address":"%s","status":"ACTIVE","port_id":"p"}' "$1"; }
down() { printf ',{"public_ip_address":"%s","status":"DOWN"}' "$1"; }
# eips <case> <kept list> <addresses besides the bastion's> <wanted lines>: the lines of checks 3 and 3f are the wanted.
eips() {
  printf '{"publicips":[{"public_ip_address":"%s","status":"ACTIVE","port_id":"p0"}%s]}\n' "$bastion" "$3" > "$t/eips.json"
  (export EIP_STUB_FILE="$t/eips.json" PREFLIGHT_KEEP_EIPS="$2"; preflight "$t/good.json")
  grep -E '^  (✅|❌) 3f?\. ' "$t/out" > "$t/eip"
  printf '%s\n' "$4" | cmp -s - "$t/eip" && ok "prov-preflight: $1" || no "prov-preflight: $1: $(cat "$t/eip")"
}
K=192.0.2.10,198.51.100.7,203.0.113.5
ci="$(up 192.0.2.10)$(up 198.51.100.7)$(up 203.0.113.5)"
six="$(up 192.0.2.21)$(up 192.0.2.22)$(up 192.0.2.23)$(up 192.0.2.24)$(down 192.0.2.25)$(down 192.0.2.26)"
P3='  ✅ 3. EIP headroom: 0 orphaned EIPs (status=DOWN; ELB-bound excluded)'
LAG="prior env's EIPs not fully released to the shared pool; firing risks VPC.0532 'EIP pool sold out' (#5126). Wait ~10-15min for release."
eips "the bastion's address alone passes checks 3 and 3f" "" "" "$P3
  ✅ 3f. EIP pool recovered: project holds ONLY the bastion EIP (no wipe→fire release lag)"
eips "without PREFLIGHT_KEEP_EIPS, nine addresses besides the bastion's refuse as before" "" "$ci$six" "  ❌ 3. 2 orphaned EIP(s) (status=DOWN, unbound) — delete them first (NEVER touch status=ELB/ACTIVE or bastion $bastion)
  ❌ 3f. 9 non-bastion EIP(s) still allocated — $LAG"
eips "without PREFLIGHT_KEEP_EIPS, three addresses besides the bastion's refuse check 3f as before" "" "$ci" "$P3
  ❌ 3f. 3 non-bastion EIP(s) still allocated — $LAG"
eips "the three addresses PREFLIGHT_KEEP_EIPS keeps pass checks 3 and 3f" "$K" "$ci" "$P3
  ✅ 3f. EIP pool recovered: project holds ONLY the bastion EIP and the kept $K (no wipe→fire release lag)"
eips "a kept address that is down and unbound is no orphan of check 3" "$K" "$(up 192.0.2.10)$(up 198.51.100.7)$(down 203.0.113.5)" "$P3
  ✅ 3f. EIP pool recovered: project holds ONLY the bastion EIP and the kept $K (no wipe→fire release lag)"
eips "six leftovers PREFLIGHT_KEEP_EIPS does not keep still refuse checks 3 and 3f" "$K" "$ci$six" "  ❌ 3. 2 orphaned EIP(s) (status=DOWN, unbound) — delete them first (NEVER touch status=ELB/ACTIVE or bastion $bastion or the kept $K)
  ❌ 3f. 6 non-bastion EIP(s) still allocated besides the kept $K — $LAG"
eips "a kept address the project does not hold refuses check 3f by name" "$K,203.0.113.99" "$ci" "$P3
  ❌ 3f. PREFLIGHT_KEEP_EIPS keeps 203.0.113.99, which the project does not hold — correct the list before the fire"

[ "$failed" = 0 ] && echo "test-cloud-api-inputs: every case passed" || echo "test-cloud-api-inputs: FAILED"
exit "$failed"
