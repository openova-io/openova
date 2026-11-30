#!/usr/bin/env bash
# bp-powerdns: the zone-bootstrap Job creates the Sovereign's own zone, waits
# for the parent's delegation of it and copies the glue (SOV-310), only when
# the parent delegates the zone.
#
# Kit slot 11 sets values.yaml delegatedZone from the kit keys. The parent's
# kept decision reaches the chart as the kit key WILDCARD_CERT_ISSUER (the
# provider module sets it from its input zone_delegated): with the issuer pair
# of the own zone (-own-zone) the Job creates the zone with its name server
# ns1.<zone>. (the name the parent writes, provisioner/delegation.go), its SOA
# and its front doors; it reads the referral for the zone from the name
# servers of the zone above it, over TCP without recursion, and writes the
# glue as the address of its name server. On an install it waits for that
# referral until 30 s before the Job's deadline, counted from the Job's start,
# and fails without it (kit slot 49 depends on this release, so no
# certificate is asked for before the delegation); on an upgrade it reads it
# once and goes on. Every other issuer keeps the central path.
#
# Cases:
#   D1 the default render holds no delegated zone (no SOVEREIGN_ZONE).
#   D2 kit slot 11 takes the four values from the kit keys
#      WILDCARD_CERT_ISSUER, SOVEREIGN_FQDN, SOVEREIGN_LB_IP and
#      SOVEREIGN_CONSOLE_LB_IP, and no longer reads DNS_MODE or the regions.
#   D3 the issuer of the own zone (prod or staging): an install render waits
#      (DELEGATION_WAIT true), an upgrade render does not, the Job may read its
#      own start and names one name server; the central issuers (prod,
#      staging) and none render no zone creation, no wait and no such right.
#   D4 the rendered script, run with fake curl, nslookup and nc (od, awk and
#      the rest are the host's): the zone is created with exactly the NS set,
#      SOA and front doors; the query sent to the parent's server is NS
#      t1.sov.test without recursion; the glue of the referral is written as
#      the address of the name server.
#   D5 a referral without the glue of ns1: an install fails at the deadline
#      and writes no address; an upgrade ends well and writes no address.
#   D6 an authoritative answer of the parent (it still serves the zone
#      itself): an install fails at the deadline.
#   D7 a zone that exists: its NS set is written again.
#   D8 a Job that started 100 s before a deadline of 60 s: the script fails
#      at once with its reason, because the wait counts from the Job's start.
#
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>` under the yq of
# the release (v4.44.3); only plain selections and index access are used.
set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
root="$(git -C "$(dirname "$0")" rev-parse --show-toplevel)"
slot="$root/clusters/_template/bootstrap-kit/11-powerdns.yaml"
helm="${HELM_BIN:-helm}"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }
pass() { echo "PASS: $1"; }

# Subcharts: built only when they are missing, as the chart's other tests do
# (CI's chart-test job has built them; a build over its Chart.lock needs every
# repository added). A Chart.lock this build writes is removed again, so a
# later `helm dependency build` of the chart (acceptance A7) resolves as on a
# clean checkout.
if [ -z "$(ls -A "$chart_dir/charts" 2>/dev/null)" ]; then
  lock=0
  [ ! -f "$chart_dir/Chart.lock" ] || lock=1
  "$helm" dependency build "$chart_dir" >/dev/null
  [ "$lock" = 1 ] || rm -f "$chart_dir/Chart.lock"
fi

job='select(.kind == "Job" and .metadata.name == "powerdns-zone-bootstrap")'

# D1
"$helm" template powerdns "$chart_dir" -n powerdns --set 'zones[0].name=t1.sov.test' > "$tmp/default.yaml"
[ "$(yq "$job | .spec.template.spec.containers[0].env[] | select(.name == \"SOVEREIGN_ZONE\") | .name" "$tmp/default.yaml")" = "" ] \
  || fail "D1 the default render holds a delegated zone"
pass "D1 the default render holds no delegated zone"

# D2
dz="$(yq 'select(.kind == "HelmRelease" and .metadata.name == "bp-powerdns") | .spec.values.delegatedZone | .issuer + " " + .name + " " + .lbIP + " " + .consoleLBIP + " " + (keys | join(","))' "$slot")"
want='${WILDCARD_CERT_ISSUER:=} ${SOVEREIGN_FQDN} ${SOVEREIGN_LB_IP:=} ${SOVEREIGN_CONSOLE_LB_IP:=} issuer,name,lbIP,consoleLBIP'
[ "$dz" = "$want" ] || fail "D2 slot 11 delegatedZone is '$dz', want '$want'"
pass "D2 slot 11 sets delegatedZone from the kit keys, the decision from WILDCARD_CERT_ISSUER only"

# D3
cat > "$tmp/values.yaml" <<'VALUES'
zones: [{name: "sov.test", role: "primary"}]
delegatedZone:
  issuer: letsencrypt-dns01-prod-own-zone
  name: t1.sov.test
  lbIP: "192.0.2.10"
  consoleLBIP: "192.0.2.11"
VALUES
"$helm" template powerdns "$chart_dir" -n powerdns -f "$tmp/values.yaml" > "$tmp/install.yaml"
"$helm" template powerdns "$chart_dir" -n powerdns -f "$tmp/values.yaml" --is-upgrade > "$tmp/upgrade.yaml"
"$helm" template powerdns "$chart_dir" -n powerdns -f "$tmp/values.yaml" --set delegatedZone.issuer=letsencrypt-dns01-staging-own-zone > "$tmp/staging.yaml"
envof() { yq "$job | .spec.template.spec.containers[0].env[] | select(.name == \"$2\") | .value" "$1"; }
jobs_right() { yq 'select(.kind == "Role" and .metadata.name == "powerdns-zone-bootstrap") | .rules[] | select(.resources[0] == "jobs") | .resourceNames[0] + " " + .verbs[0]' "$1"; }
[ "$(envof "$tmp/install.yaml" DELEGATION_WAIT)" = true ] && [ "$(envof "$tmp/upgrade.yaml" DELEGATION_WAIT)" = false ] \
  && [ "$(envof "$tmp/install.yaml" NAME_SERVER_COUNT)" = 1 ] && [ "$(envof "$tmp/install.yaml" SOVEREIGN_ZONE)" = t1.sov.test ] \
  && [ "$(envof "$tmp/staging.yaml" SOVEREIGN_ZONE)" = t1.sov.test ] \
  && [ "$(jobs_right "$tmp/install.yaml")" = "powerdns-zone-bootstrap get" ] \
  || fail "D3 own zone: wait $(envof "$tmp/install.yaml" DELEGATION_WAIT)/$(envof "$tmp/upgrade.yaml" DELEGATION_WAIT), count $(envof "$tmp/install.yaml" NAME_SERVER_COUNT), staging zone '$(envof "$tmp/staging.yaml" SOVEREIGN_ZONE)', right '$(jobs_right "$tmp/install.yaml")'"
for issuer in letsencrypt-dns01-prod-powerdns letsencrypt-dns01-staging-powerdns ''; do
  "$helm" template powerdns "$chart_dir" -n powerdns -f "$tmp/values.yaml" --set "delegatedZone.issuer=$issuer" > "$tmp/central.yaml"
  [ "$(yq "$job | .metadata.name" "$tmp/central.yaml")" = powerdns-zone-bootstrap ] || fail "D3 issuer '$issuer': the Job of the parent domains is not rendered"
  [ "$(envof "$tmp/central.yaml" SOVEREIGN_ZONE)$(envof "$tmp/central.yaml" DELEGATION_WAIT)$(jobs_right "$tmp/central.yaml")" = "" ] \
    && ! grep -q -e 'waiting for the parent to delegate' -e '"nameservers":\[' "$tmp/central.yaml" \
    || fail "D3 issuer '$issuer' renders a delegated zone"
done
pass "D3 the issuer of the own zone: an install waits, an upgrade does not; a central issuer or none: no zone creation, no wait"

# The fakes. curl logs "METHOD URL BODY" and answers 200 (GET), $FAKE_CREATE
# (POST) or 204 (PATCH); asked for the Job by the API, it prints a Job whose
# status.startTime is $FAKE_JOB_START and logs nothing. nslookup knows the
# zone sov.test. and its server 192.0.2.53; nc keeps the query and prints the
# reply file $FAKE_REPLY.
mkdir -p "$tmp/bin"
cat > "$tmp/bin/curl" <<'FAKE'
#!/bin/sh
out="" method=GET data="" url=""
while [ $# -gt 0 ]; do
  case "$1" in
    --output) out="$2"; shift ;;
    -X) method="$2"; shift ;;
    --data) data="$2"; shift ;;
    --write-out|--max-time|--retry|--retry-delay|--cacert|-H) shift ;;
    http*) url="$1" ;;
  esac
  shift
done
case "$url" in
  https://kubernetes.default.svc/apis/batch/v1/namespaces/powerdns/jobs/powerdns-zone-bootstrap)
    printf '{"kind":"Job","status":{"startTime":"%s","active":1}}' "$FAKE_JOB_START"; exit 0 ;;
esac
echo "$method $url $data" >> "$FAKE_CALLS"
[ -z "$out" ] || echo '{}' > "$out"
case "$method" in GET) printf 200 ;; POST) printf '%s' "${FAKE_CREATE:-201}" ;; *) printf 204 ;; esac
FAKE
cat > "$tmp/bin/nslookup" <<'FAKE'
#!/bin/sh
case "$*" in
  "-type=NS sov.test") printf 'Server:\t\t10.43.0.10\nAddress:\t10.43.0.10:53\n\nNon-authoritative answer:\nsov.test\tnameserver = ns.parent.test\n' ;;
  "-type=A ns.parent.test") printf 'Server:\t\t10.43.0.10\nAddress:\t10.43.0.10:53\n\nNon-authoritative answer:\nName:\tns.parent.test\nAddress: 192.0.2.53\n' ;;
  *) exit 1 ;;
esac
FAKE
cat > "$tmp/bin/nc" <<'FAKE'
#!/bin/sh
[ "$1 $2 $3 $4" = "-w 5 192.0.2.53 53" ] || exit 1
cat > "$FAKE_QUERY"
cat "$FAKE_REPLY"
FAKE
printf '#!/bin/sh\nexec /bin/sleep 0.2\n' > "$tmp/bin/sleep"
chmod +x "$tmp/bin/"*

bytes() { local b; for b in "$@"; do printf "\\$(printf %03o "$b")"; done; }
dname() { local l; for l in ${1//./ }; do bytes "${#l}"; printf %s "$l"; done; bytes 0; }
# reply <flags> <with the glue of ns1: yes|no>: a referral for t1.sov.test
# with the NS ns1 and, with yes, its glue (at a compression pointer to the NS
# data), framed for TCP.
reply() {
  {
    bytes 83 16 "$1" 0 0 1 0 0 0 1 0 "$([ "$2" = yes ] && echo 1 || echo 0)"
    dname t1.sov.test; bytes 0 2 0 1
    bytes 192 12 0 2 0 1 0 0 1 44 0 17; dname ns1.t1.sov.test
    if [ "$2" = yes ]; then bytes 192 41 0 1 0 1 0 0 1 44 0 4 203 0 113 1; fi
  } > "$tmp/msg"
  local n; n=$(wc -c < "$tmp/msg")
  { bytes $((n / 256)) $((n % 256)); cat "$tmp/msg"; } > "$tmp/reply"
}

script() { # the Job's script of render $1, its /tmp files moved into the test folder
  yq "$job | .spec.template.spec.containers[0].command[2]" "$1" | sed "s#/tmp/#$tmp/#g" > "$tmp/job.sh"
}
# run <render> [create status]: runs the script with the render's env, a
# deadline of $DEADLINE s (31) from a Job start $JOB_START (now), the fakes
# first in PATH, at most 25 s
run() {
  : > "$tmp/calls"
  local env
  env=$(yq "$job | .spec.template.spec.containers[0].env[] | select(.value != null) | .name + \"=\" + .value" "$1" | grep -v '^JOB_DEADLINE_SECONDS=' | tr '\n' ' ')
  script "$1"
  # shellcheck disable=SC2086
  timeout 25 env -i PATH="$tmp/bin:$PATH" HOME="$tmp" FAKE_CALLS="$tmp/calls" FAKE_QUERY="$tmp/query" FAKE_REPLY="$tmp/reply" FAKE_CREATE="${2:-201}" \
    FAKE_JOB_START="${JOB_START:-$(date -u +%Y-%m-%dT%H:%M:%SZ)}" \
    $env POWERDNS_API=http://powerdns:8081 POWERDNS_API_KEY=k JOB_DEADLINE_SECONDS="${DEADLINE:-31}" sh "$tmp/job.sh" > "$tmp/out" 2>&1
}

# D4
reply 128 yes
run "$tmp/install.yaml" || fail "D4 the script failed: $(tail -5 "$tmp/out")"
ns='"nameservers":["ns1.t1.sov.test."]'
front='{"name":"t1.sov.test.","type":"SOA","ttl":300,"changetype":"REPLACE","records":[{"content":"ns1.t1.sov.test. hostmaster.t1.sov.test. 1 10800 3600 604800 300","disabled":false}]},{"name":"t1.sov.test.","type":"A","ttl":300,"changetype":"REPLACE","records":[{"content":"192.0.2.10","disabled":false}]},{"name":"*.t1.sov.test.","type":"A","ttl":300,"changetype":"REPLACE","records":[{"content":"192.0.2.10","disabled":false}]},{"name":"console.t1.sov.test.","type":"A","ttl":300,"changetype":"REPLACE","records":[{"content":"192.0.2.11","disabled":false}]},{"name":"api.t1.sov.test.","type":"A","ttl":300,"changetype":"REPLACE","records":[{"content":"192.0.2.11","disabled":false}]},{"name":"marketplace.t1.sov.test.","type":"A","ttl":300,"changetype":"REPLACE","records":[{"content":"192.0.2.11","disabled":false}]}'
create="POST http://powerdns:8081/api/v1/servers/localhost/zones {\"name\":\"t1.sov.test.\",\"kind\":\"Native\",\"masters\":[],$ns,\"dnssec\":true,\"api_rectify\":true,\"soa_edit_api\":\"DEFAULT\",\"rrsets\":[$front]}"
glue='PATCH http://powerdns:8081/api/v1/servers/localhost/zones/t1.sov.test. {"rrsets":[{"name":"ns1.t1.sov.test.","type":"A","ttl":300,"changetype":"REPLACE","records":[{"content":"203.0.113.1","disabled":false}]}]}'
[ "$(sed -n 2p "$tmp/calls")" = "$create" ] || fail "D4 the zone is not created as wanted: $(sed -n 2p "$tmp/calls")"
[ "$(sed -n 3p "$tmp/calls")" = "$glue" ] || fail "D4 the glue is not written as wanted: $(sed -n 3p "$tmp/calls")"
query="$( { bytes 0 29 83 16 0 0 0 1 0 0 0 0 0 0; dname t1.sov.test; bytes 0 2 0 1; } | od -An -tu1 -v | tr -s ' \n' ' ')"
[ "$(od -An -tu1 -v "$tmp/query" | tr -s ' \n' ' ')" = "$query" ] || fail "D4 the query is not NS t1.sov.test without recursion: $(od -An -tu1 -v "$tmp/query" | tr -s ' \n' ' ')"
pass "D4 the zone is created with its NS set, SOA and front doors, the glue becomes the name server's address"

# D5
reply 128 no
if run "$tmp/install.yaml"; then fail "D5 an install without the glue of ns1 ended well"; fi
grep -q 'has not delegated t1.sov.test before the deadline of this Job: 192.0.2.53, a name server of sov.test, holds no glue for ns1.t1.sov.test.' "$tmp/out" \
  || fail "D5 the failure does not say why: $(tail -3 "$tmp/out")"
grep -q '/zones/t1.sov.test. ' "$tmp/calls" && fail "D5 an address was written: $(cat "$tmp/calls")"
run "$tmp/upgrade.yaml" || fail "D5 an upgrade without the glue of ns1 failed: $(tail -3 "$tmp/out")"
grep -q '/zones/t1.sov.test. ' "$tmp/calls" && fail "D5 an upgrade wrote an address: $(cat "$tmp/calls")"
pass "D5 without the glue of the name server an install fails at its deadline, an upgrade goes on, no address is written"

# D6
bytes 0 29 83 16 132 0 0 1 0 0 0 0 0 0 > "$tmp/reply"; dname t1.sov.test >> "$tmp/reply"; bytes 0 2 0 1 >> "$tmp/reply"
if run "$tmp/install.yaml"; then fail "D6 an authoritative answer of the parent ended well"; fi
grep -q 'does not refer t1.sov.test to ns1.t1.sov.test.: answer' "$tmp/out" || fail "D6 the failure does not say why: $(tail -3 "$tmp/out")"
pass "D6 a parent that answers for the zone itself is no delegation"

# D7
reply 128 yes
run "$tmp/install.yaml" 409 || fail "D7 the script failed: $(tail -5 "$tmp/out")"
ns_set='PATCH http://powerdns:8081/api/v1/servers/localhost/zones/t1.sov.test. {"rrsets":[{"name":"t1.sov.test.","type":"NS","ttl":300,"changetype":"REPLACE","records":[{"content":"ns1.t1.sov.test.","disabled":false}]}]}'
[ "$(sed -n 3p "$tmp/calls")" = "$ns_set" ] || fail "D7 the NS set of an existing zone is not written: $(sed -n 3p "$tmp/calls")"
pass "D7 a zone that exists gets its NS set again"

# D8
reply 128 no
rc=0
JOB_START="$(date -u -d '-100 seconds' +%Y-%m-%dT%H:%M:%SZ)" DEADLINE=60 run "$tmp/install.yaml" || rc=$?
[ "$rc" = 1 ] && grep -q 'has not delegated t1.sov.test before the deadline of this Job' "$tmp/out" \
  || fail "D8 a Job that started 100 s before a deadline of 60 s did not fail at once with its reason (exit $rc): $(tail -3 "$tmp/out")"
pass "D8 the wait counts from the Job's start: a late Pod prints why before the deadline"
