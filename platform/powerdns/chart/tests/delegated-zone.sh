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
# once and goes on. Every other issuer keeps the central path. With two or
# more regions this Job, which Helm waits for, waits for no other region: the
# ordinary Jobs powerdns-zone-writer and powerdns-zone-replica do.
#
# Cases:
#   D1 the default render holds no delegated zone (no SOVEREIGN_ZONE).
#   D2 kit slot 11 takes the four values from the kit keys
#      WILDCARD_CERT_ISSUER, SOVEREIGN_FQDN, SOVEREIGN_LB_IP and
#      SOVEREIGN_CONSOLE_LB_IP; the decision no longer reads DNS_MODE or the
#      regions.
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
#   D7 a zone that exists: its NS set is written again, and its SOA with the
#      negative TTL and the serial the zone has; a server that does not say the
#      serial gets no write.
#   D8 a Job that started 100 s before a deadline of 60 s: the script fails
#      at once with its reason, because the wait counts from the Job's start.
#   D9 two regions, the writer (the registry's first region): the hook Job
#      mounts no transfer key and makes each zone an unsigned Master; the Job
#      powerdns-zone-writer, no hook, reads the key, the store entry
#      zone-transfer-key, as a file the CSI driver mounts (no sha256sum in the
#      Job) and gives it to each zone, updates signed with it. The apex and
#      *.<zone> are a LUA record over the edges in region order.
#   D10 two regions, a secondary whose render knows the registry: its hook Job
#      mounts no key and touches no zone; the Job powerdns-zone-replica, no
#      hook, has the same mounted key and holds each zone as a Slave of the
#      writer's edge address, the one that serves port 53, on that port, the
#      same update metadata, retrieved at once.
#      D9 and D10 also: the key of the certificate challenges (store entry
#      acme-solver-key) is a second mounted file of both Jobs; each installs
#      it and each zone accepts updates signed with it, transfers still only
#      with the other key. It reaches the namespace cert-manager as a Secret.
#   D11 a secondary rendered before the network registry exists: its hook Job
#      mounts no key, touches no zone and ends well (D18 holds the zones).
#   D12 one region listed renders the Job as before.
#   D13 two regions, the writer: bao-<region>.<zone> is an A record of that
#      region's own edge address, one per region (SEC-252, the name OpenBao
#      signs intermediates over); a secondary, one region and a region list
#      that does not pair with the registry write none.
#   D14 the writer value (ADR-0027 R4): a region whose regions.self is the
#      region regions.writer names writes, whatever its first-boot role; its
#      edge comes first and the transfers start from its address; a zone it
#      held as a Slave becomes a Master without masters.
#   D15 the writer value names another region: this region is a Slave of the
#      writer's address, whatever its first-boot role.
#   D16 per-Application items (ADR-0027 R9): the writer writes each item into
#      the most specific zone that holds it, as ifportup over the edges of its
#      regions in its order; an item with one known edge is not written; a
#      name no zone here holds is skipped; a secondary writes none.
#   D17 the writer of two regions rendered before the network registry exists:
#      the hook Job writes no bao-<region>.<zone> and does not wait (Helm
#      waits for a hook); the Job powerdns-region-names, no hook, waits for
#      the ConfigMap of the registry and writes both names on its arrival. It
#      waits on while the registry holds fewer edge addresses than regions. It
#      may read that one ConfigMap. No such Job in a secondary, with one
#      region, or when the registry is a value.
#   D18 a secondary rendered before the network registry exists: the Job
#      powerdns-zone-replica, no hook, waits for the ConfigMap of the registry
#      and then holds each zone as D10 does. It waits on while an edge address
#      is missing and does a failed pass again. No such Job in the writer or
#      with one region.
#   D19 an install of two regions, the writer: the hook Job ends well while
#      the parent does not delegate the zone; the Job powerdns-zone-writer
#      waits for the delegation without a deadline and writes the glue of
#      both name servers. No such Job in a secondary or with one region.
#   D20 a secondary says that every zone is held only once its own name server
#      knows the serial of each; until then it waits and says for which zone.
#   D21 the regions block of kit slot 11 in the form Flux hands to Helm: the
#      region list is a YAML list, not a string (Flux drops the quotes around
#      a variable). Two regions expect one name server per region, as the
#      parent refers them, and the install ends well; both forms of the list
#      render the same; no list renders one region; an unreadable list and
#      an element without its region fail.
#   D22 a secondary that holds an older zone of its own (it was installed as
#      a single region) removes it and gets the writer's by transfer. It
#      never removes a proper copy, nor a zone while the writer does not
#      answer for it, nor one of the writer region; and it never says of a
#      zone that is no copy that it is held.
#   D24 the keys, in both regions' Jobs against a name server that keeps its
#      keys and refuses to overwrite one, as the real one does: a key that is
#      absent is created, one that stands with the wanted secret is left
#      alone, one with another secret or algorithm is replaced. Each time the
#      Job ends, a pass that a later step fails writes no key again, and no
#      line of the Job holds a secret.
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
dz="$(yq 'select(.kind == "HelmRelease" and .metadata.name == "bp-powerdns") | .spec.values.delegatedZone | .issuer + " " + .name + " " + .lbIP + " " + .consoleLBIP + " " + .registryPerRegion + " " + (keys | join(","))' "$slot")"
want='${WILDCARD_CERT_ISSUER:=} ${SOVEREIGN_FQDN} ${SOVEREIGN_LB_IP:=} ${SOVEREIGN_CONSOLE_LB_IP:=} ${SOVEREIGN_REGISTRY_PER_REGION:=false} issuer,name,lbIP,consoleLBIP,registryPerRegion'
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
# reply file $FAKE_REPLY. With -K - curl reads the API key and the body from its
# standard input; $FAKE_CALLS.args keeps the arguments of every call.
mkdir -p "$tmp/bin"
cat > "$tmp/bin/curl" <<'FAKE'
#!/bin/sh
out="" method=GET data="" url="" conf=""
echo "$*" >> "$FAKE_CALLS.args"
while [ $# -gt 0 ]; do
  case "$1" in
    -K) conf="$(cat)"; shift
        data="$(printf '%s\n' "$conf" | sed -n 's/^data = "\(.*\)"$/\1/p' | sed 's/\\\(.\)/\1/g')" ;;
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
  https://kubernetes.default.svc/api/v1/namespaces/flux-system/configmaps/sovereign-network-registry)
    # The registry arrives after $FAKE_LATE reads; each read is a line of $FAKE_READS.
    echo read >> "$FAKE_READS"
    if [ "$(wc -l < "$FAKE_READS")" -le "$FAKE_LATE" ]; then echo '{"kind":"Status","code":404}' > "$out"; printf 404
    else cat "$FAKE_REGISTRY" > "$out"; printf 200; fi
    exit 0 ;;
esac
echo "$method $url $data" >> "$FAKE_CALLS"
[ -z "$out" ] || echo '{}' > "$out"
# The keys, one file per key in $FAKE_KEYS with "<algorithm> <secret>". A key that
# stands is not overwritten: the server inserts a row for a PUT as well, and its
# database refuses the second row of one name and algorithm.
case "$url" in
  */tsigkeys*)
    printf '%s\n' "$conf" | grep -q '^header = "X-API-Key: [^"]' || { printf 401; exit 0; }
    field() { printf '%s' "$data" | sed -n "s/.*\"$1\":\"\([^\"]*\)\".*/\1/p"; }
    name="${url##*/}"
    [ "$method" != POST ] || name="$(field name)."
    f="$FAKE_KEYS/$name"
    case "$method" in
      GET)
        [ -f "$f" ] || { echo '{"error": "Not Found"}' > "$out"; printf 404; exit 0; }
        read -r alg secret < "$f"
        printf '{"algorithm": "%s", "id": "%s", "key": "%s", "name": "%s", "type": "TSIGKey"}' "$alg" "$name" "$secret" "${name%.}" > "$out"
        printf 200 ;;
      POST)
        [ ! -f "$f" ] || { printf 409; exit 0; }
        [ "${FAKE_CREATE:-201}" != 201 ] || echo "$(field algorithm) $(field key)" > "$f"
        printf '%s' "${FAKE_CREATE:-201}" ;;
      DELETE) [ -f "$f" ] || { printf 404; exit 0; }; rm "$f"; printf 204 ;;
      *) printf 'Internal Server Error' > "$out"; printf 500 ;;
    esac
    exit 0 ;;
esac
case "$url" in
  *"&rrset_type=TXT")
    # A new zone whose transfer is only asked for has the serial 0: so it is for
    # the first $FAKE_ARRIVES looks.
    n=2026010101
    [ "$(grep -c 'rrset_type=TXT' "$FAKE_CALLS")" -gt "${FAKE_ARRIVES:-0}" ] || n=0
    printf '{"edited_serial":7,"kind":"%s","notified_serial":5,"rrsets":[],"serial":%s}' "${FAKE_KIND:-Slave}" "$n" > "$out" ;;
  *"/zones?zone="*) echo '[]' > "$out" ;;
  *"?rrsets=false") [ -n "${FAKE_NOSERIAL:-}" ] || printf '{"edited_serial":8,"kind":"Native","notified_serial":5,"serial":2026010107}' > "$out" ;;
esac
# With $FAKE_ZONES, a folder, the name server keeps its zones: one file per zone
# with "<kind> <content> <mark> <key>": whose content it has (none = no record),
# whether it holds the disabled record, whether the transfer key may take it. As
# in PowerDNS 5.0.3, a change of the kind keeps the content, and a transfer that
# the API asks for replaces all records whatever the serial (every zone here has
# the serial 7). $FAKE_PEER is the folder of the region the zone is transferred
# from: it gives a zone only where the key may take it; without it the writer gives.
if [ -n "${FAKE_ZONES:-}" ]; then
  z="${url#*/zones}"; z="${z#[/?]}"; z="${z#zone=}"; z="${z%%[/?&]*}"
  [ "$method" != POST ] || z="$(printf '%s' "$data" | sed -n 's/^{"name":"\([^"]*\)".*/\1/p')"
  f="$FAKE_ZONES/$z" kind="" has="" mark="" allow=""
  [ ! -f "$f" ] || read -r kind has mark allow < "$f"
  new="$(printf '%s' "$data" | sed -n 's/.*"kind":"\([A-Za-z]*\)".*/\1/p')"
  case "$data" in
    *'"master_tsig_key_ids":[]'*) allow=closed ;;
    *'"master_tsig_key_ids":["zone-transfer."]'*) allow=open ;;
  esac
  case "$method $url" in
    "GET "*"/zones?zone="*) [ -z "$kind" ] || printf '[{"dnssec":false,"id":"%s","kind":"%s","serial":7}]' "$z" "$kind" > "$out" ;;
    "GET "*"&rrset_type=TXT")
      [ -n "$kind" ] || { printf 404; exit 0; }
      n=7; [ "$has" != none ] || n=0
      rr=""; [ "$mark" != marked ] || rr="{\"name\":\"_not-arrived.$z\",\"records\":[{\"content\":\"x\",\"disabled\":true}],\"type\":\"TXT\"}"
      printf '{"edited_serial":7,"kind":"%s","notified_serial":5,"rrsets":[%s],"serial":%s}' "$kind" "$rr" "$n" > "$out" ;;
    "POST "*/zones) [ -z "$kind" ] || { printf 409; exit 0; }; echo "$new none clean $allow" > "$f" ;;
    "DELETE "*) [ -n "$kind" ] || { printf 404; exit 0; }; rm "$f" ;;
    "PATCH "*/zones/"$z")
      case "$data" in *'"_not-arrived.'"$z"'","type":"TXT"'*'"disabled":true'*) echo "$kind $has marked $allow" > "$f" ;; esac ;;
    "PUT "*/axfr-retrieve)
      from=copy
      if [ -n "${FAKE_PEER:-}" ]; then
        from="" pkind="" phas="" pallow=""
        read -r pkind phas pmark pallow < "$FAKE_PEER/$z"
        [ "$pallow" != open ] || [ "$phas" = none ] || from="$phas"
      fi
      [ -n "${FAKE_NOTRANSFER:-}" ] || [ "$kind" != Slave ] || [ -z "$from" ] || echo "$kind $from clean $allow" > "$f" ;;
    "PUT "*/zones/"$z") [ -n "$kind" ] || { printf 404; exit 0; }; echo "$new $has $mark $allow" > "$f" ;;
  esac
fi
for z in ${FAKE_NOZONE:-}; do
  case "$url" in */zones/"$z".) printf 404; exit 0 ;; esac
done
case "$method" in GET) printf 200 ;; POST) printf '%s' "${FAKE_CREATE:-201}" ;; *) printf 204 ;; esac
FAKE
cat > "$tmp/bin/nslookup" <<'FAKE'
#!/bin/sh
case "$*" in
  "-type=NS sov.test") printf 'Server:\t\t10.43.0.10\nAddress:\t10.43.0.10:53\n\nNon-authoritative answer:\nsov.test\tnameserver = ns.parent.test\n' ;;
  "-type=A ns.parent.test") printf 'Server:\t\t10.43.0.10\nAddress:\t10.43.0.10:53\n\nNon-authoritative answer:\nName:\tns.parent.test\nAddress: 192.0.2.53\n' ;;
  "-type=SOA "*" 192.0.2.2"[12])
    # The writer, asked for a zone; with $FAKE_SILENT it does not have it, or
    # (noserial) gives an answer without a serial.
    [ "${FAKE_SILENT:-}" != noserial ] || { printf '%s\n\torigin = ns1.%s\n' "$2" "$2"; exit 0; }
    [ -z "${FAKE_SILENT:-}" ] || { printf 'Server:\t\t%s\nAddress:\t%s:53\n\n** server can%st find %s: REFUSED\n' "$3" "$3" "'" "$2"; exit 1; }
    printf 'Server:\t\t%s\nAddress:\t%s:53\n\n%s\n\torigin = ns1.%s\n\tserial = 7\n' "$3" "$3" "$2" "$2" ;;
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

# reply2: the referral for t1.sov.test with the NS ns1 and ns2 and both glue.
reply2() {
  {
    bytes 83 16 128 0 0 1 0 0 0 2 0 2
    dname t1.sov.test; bytes 0 2 0 1
    bytes 192 12 0 2 0 1 0 0 1 44 0 17; dname ns1.t1.sov.test
    bytes 192 12 0 2 0 1 0 0 1 44 0 17; dname ns2.t1.sov.test
    bytes 192 41 0 1 0 1 0 0 1 44 0 4 203 0 113 1
    bytes 192 70 0 1 0 1 0 0 1 44 0 4 203 0 113 2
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
  env=$(yq "$job | .spec.template.spec.containers[0].env[] | select(.value != null and .name != \"GEO_RECORDS\") | .name + \"=\" + .value" "$1" | grep -v '^JOB_DEADLINE_SECONDS=' | tr '\n' ' ')
  script "$1"
  # shellcheck disable=SC2086
  timeout 25 env -i PATH="$tmp/bin:$PATH" HOME="$tmp" FAKE_CALLS="$tmp/calls" FAKE_QUERY="$tmp/query" FAKE_REPLY="$tmp/reply" FAKE_CREATE="${2:-201}" \
    FAKE_JOB_START="${JOB_START:-$(date -u +%Y-%m-%dT%H:%M:%SZ)}" FAKE_NOZONE="${NOZONE:-}" FAKE_NOSERIAL="${NOSERIAL:-}" GEO_RECORDS="$(envof "$1" GEO_RECORDS)" \
    $env TSIG_KEY_FILE="$tmp/tsig-key" CHALLENGE_KEY_FILE="$tmp/solver-key" POWERDNS_API=http://powerdns:8081 POWERDNS_API_KEY=k JOB_DEADLINE_SECONDS="${DEADLINE:-31}" sh "$tmp/job.sh" > "$tmp/out" 2>&1
}

# D4
reply 128 yes
run "$tmp/install.yaml" || fail "D4 the script failed: $(tail -5 "$tmp/out")"
ns='"nameservers":["ns1.t1.sov.test."]'
front='{"name":"t1.sov.test.","type":"SOA","ttl":60,"changetype":"REPLACE","records":[{"content":"ns1.t1.sov.test. hostmaster.t1.sov.test. 1 10800 3600 604800 60","disabled":false}]},{"name":"t1.sov.test.","type":"A","ttl":300,"changetype":"REPLACE","records":[{"content":"192.0.2.10","disabled":false}]},{"name":"*.t1.sov.test.","type":"A","ttl":300,"changetype":"REPLACE","records":[{"content":"192.0.2.10","disabled":false}]},{"name":"console.t1.sov.test.","type":"A","ttl":300,"changetype":"REPLACE","records":[{"content":"192.0.2.11","disabled":false}]},{"name":"api.t1.sov.test.","type":"A","ttl":300,"changetype":"REPLACE","records":[{"content":"192.0.2.11","disabled":false}]},{"name":"marketplace.t1.sov.test.","type":"A","ttl":300,"changetype":"REPLACE","records":[{"content":"192.0.2.11","disabled":false}]}'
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
ns_set='PATCH http://powerdns:8081/api/v1/servers/localhost/zones/t1.sov.test. {"rrsets":[{"name":"t1.sov.test.","type":"NS","ttl":300,"changetype":"REPLACE","records":[{"content":"ns1.t1.sov.test.","disabled":false}]},{"name":"t1.sov.test.","type":"SOA","ttl":60,"changetype":"REPLACE","records":[{"content":"ns1.t1.sov.test. hostmaster.t1.sov.test. 2026010107 10800 3600 604800 60","disabled":false}]}]}'
[ "$(sed -n 4p "$tmp/calls")" = "$ns_set" ] || fail "D7 the NS set and SOA of an existing zone are not written: $(sed -n 3,4p "$tmp/calls")"
! grep -q 'X-API-Key.*rrsets=false' "$tmp/calls.args" || fail "D7 the API key of the call that reads the serial is an argument of curl"
if NOSERIAL=1 run "$tmp/install.yaml" 409; then fail "D7 a zone whose serial cannot be read ended well"; fi
grep -q 'does not say the serial of zone t1.sov.test' "$tmp/out" && ! grep -q '^PATCH' "$tmp/calls" || fail "D7 a zone whose serial cannot be read is written: $(tail -3 "$tmp/out")"
pass "D7 a zone that exists gets its NS set again and its SOA with the serial it has"

# D8
reply 128 no
rc=0
JOB_START="$(date -u -d '-100 seconds' +%Y-%m-%dT%H:%M:%SZ)" DEADLINE=60 run "$tmp/install.yaml" || rc=$?
[ "$rc" = 1 ] && grep -q 'has not delegated t1.sov.test before the deadline of this Job' "$tmp/out" \
  || fail "D8 a Job that started 100 s before a deadline of 60 s did not fail at once with its reason (exit $rc): $(tail -3 "$tmp/out")"
pass "D8 the wait counts from the Job's start: a late Pod prints why before the deadline"

# D9-D12: two regions. The registry lists the writer region first.
printf '%s' '[{"cloudRegion":"a"},{"cloudRegion":"b"}]' > "$tmp/two.json"
printf '%s' '[{"cloudRegion":"a"}]' > "$tmp/one.json"
printf '%s' '{"regions":[{"meshEndpoint":{"ips":["10.1.0.5"]},"edgeAddress":"192.0.2.21"},{"meshEndpoint":{"ips":["10.2.0.5"]},"edgeAddress":"192.0.2.22"}]}' > "$tmp/registry.json"
multi() { "$helm" template powerdns "$chart_dir" -n powerdns -f "$tmp/values.yaml" --is-upgrade --set-file "regions.json=$tmp/two.json" "$@"; }
multi --set-file "regions.registry=$tmp/registry.json" --set regions.self=a > "$tmp/writer.yaml"
multi --set-file "regions.registry=$tmp/registry.json" --set regions.role=secondary --set regions.self=b > "$tmp/secondary.yaml"
multi --set regions.role=secondary --set regions.self=b > "$tmp/lonely.yaml"
# The transfer key as the CSI driver mounts it: the store entry's value, a file.
tk=TransferKeyOfTheStore0123456789abcdefghijklmnopqrstuvwxyzABCDEF
printf '%s' "$tk" > "$tmp/tsig-key"
# The challenge key, the same way.
ck=ChallengeKeyOfTheStore0123456789abcdefghijklmnopqrstuvwxyzABCDE
printf '%s' "$ck" > "$tmp/solver-key"
spc='select(.kind == "SecretProviderClass" and .metadata.name == "powerdns-zone-transfer")'
ces='select(.kind == "ExternalSecret" and .metadata.name == "acme-solver-key")'
cpush='select(.kind == "PushSecret" and .metadata.name == "acme-solver-key-e2")'
# The push of that value to the other regions, from the primary's own Secret.
cpeers='select(.kind == "PushSecret" and .metadata.name == "acme-solver-key-e2-peers")'
# The ordinary Job of a region of two or more: no hook, no deadline.
peerjob='select(.kind == "Job" and (.metadata.name | test("^powerdns-zone-(writer|replica)-")))'
peerenv() { yq "$peerjob | .spec.template.spec.containers[0].env[] | select(.name == \"$2\") | .value" "$1"; }
answer() { printf '{"kind":"ConfigMap","metadata":{"managedFields":[{"fieldsV1":{"f:data":{"f:NETWORK_REGISTRY_JSON":{}}}}]},"data":{"NETWORK_REGISTRY_JSON":"%s"}}\n' "$(sed 's/"/\\"/g' "$1")" > "$tmp/registry-answer"; }
# peer <render> <seconds>: runs the script of that Job with its env. $LATE reads
# find no registry, $ARRIVES looks no zone; $CREATE is the answer to a POST.
# $ZONES_DIR, $PEER_DIR, $NOTRANSFER, $SILENT and $KIND are the fakes' FAKE_ZONES,
# FAKE_PEER, FAKE_NOTRANSFER, FAKE_SILENT and FAKE_KIND; $WITHIN replaces the
# seconds the zones may take. The name server starts without a key, or with
# those of the last run ($KEEP_KEYS).
peer() {
  local env
  [ -n "${KEEP_KEYS:-}" ] || rm -rf "$tmp/keys"
  mkdir -p "$tmp/keys"
  : > "$tmp/calls"; : > "$tmp/reads"
  yq "$peerjob | .spec.template.spec.containers[0].command[2]" "$1" | sed "s#/tmp/#$tmp/#g" > "$tmp/peer.sh"
  [ -s "$tmp/peer.sh" ] || fail "$1 has no Job powerdns-zone-writer or powerdns-zone-replica"
  mapfile -t env < <(yq "$peerjob | .spec.template.spec.containers[0].env[] | select(.value != null) | .name + \"=\" + .value" "$1")
  timeout "$2" env -i PATH="$tmp/bin:$PATH" FAKE_CALLS="$tmp/calls" FAKE_READS="$tmp/reads" FAKE_LATE="${LATE:-0}" FAKE_REGISTRY="$tmp/registry-answer" \
    FAKE_CREATE="${CREATE:-201}" FAKE_ARRIVES="${ARRIVES:-0}" FAKE_QUERY="$tmp/query" FAKE_REPLY="$tmp/reply" \
    FAKE_ZONES="${ZONES_DIR:-}" FAKE_SILENT="${SILENT:-}" FAKE_KIND="${KIND:-}" \
    FAKE_PEER="${PEER_DIR:-}" FAKE_NOTRANSFER="${NOTRANSFER:-}" FAKE_KEYS="$tmp/keys" \
    "${env[@]}" ${WITHIN:+"ARRIVAL_SECONDS=$WITHIN"} TSIG_KEY_FILE="$tmp/tsig-key" CHALLENGE_KEY_FILE="$tmp/solver-key" POWERDNS_API=http://powerdns:8081 POWERDNS_API_KEY=k sh "$tmp/peer.sh" > "$tmp/out" 2>&1
}
nokey() { # nokey <render> <D>: the hook Job, which Helm waits for, needs no transfer key
  [ -z "$(yq "$job | .spec.template.spec.volumes[] | select(.name == \"zone-transfer\") | .name" "$1")" ] \
    && [ -z "$(yq "$job | .spec.template.spec.containers[0].volumeMounts[] | select(.name == \"zone-transfer\") | .name" "$1")" ] \
    && [ -z "$(envof "$1" TSIG_KEY_FILE)" ] \
    || fail "$2: the hook Job, which Helm waits for, waits for the transfer key at its mount"
}
mounted() { # mounted <render> <D>: the ordinary Job reads the key as a mounted store file, never derives one
  [ "$(yq "$peerjob | .metadata.annotations[\"helm.sh/hook\"]" "$1") $(yq "$peerjob | .spec.activeDeadlineSeconds" "$1")" = "null null" ] \
    || fail "$2: the Job that needs another region is missing, a hook or has a deadline"
  [ "$(yq "$peerjob | .spec.template.spec.volumes[] | select(.name == \"zone-transfer\") | .csi.driver + \" \" + .csi.volumeAttributes.secretProviderClass" "$1")" = "secrets-store.csi.k8s.io powerdns-zone-transfer" ] \
    || fail "$2: the Job has no CSI volume of SecretProviderClass powerdns-zone-transfer"
  [ "$(yq "$peerjob | .spec.template.spec.containers[0].volumeMounts[] | select(.name == \"zone-transfer\") | .mountPath" "$1")" = /var/run/secrets/zone-transfer ] \
    || fail "$2: the volume zone-transfer is not mounted at /var/run/secrets/zone-transfer"
  [ "$(peerenv "$1" TSIG_KEY_FILE)" = /var/run/secrets/zone-transfer/key ] || fail "$2: TSIG_KEY_FILE is '$(peerenv "$1" TSIG_KEY_FILE)'"
  [ "$(yq "$spc | .spec.parameters.objects" "$1" | yq '.[0].objectName + " " + .[0].secretPath + " " + .[0].secretKey')" = "key mounted/data/powerdns/sa/powerdns-zone-bootstrap/zone-transfer-key/e1 password" ] \
    || fail "$2: the SecretProviderClass does not read the store entry zone-transfer-key: $(yq "$spc | .spec.parameters.objects" "$1")"
  [ "$(peerenv "$1" CHALLENGE_KEY_NAME) $(peerenv "$1" CHALLENGE_KEY_FILE)" = "acme-challenge /var/run/secrets/zone-transfer/challenge" ] \
    || fail "$2: the challenge key's name and file are '$(peerenv "$1" CHALLENGE_KEY_NAME) $(peerenv "$1" CHALLENGE_KEY_FILE)'"
  [ "$(yq "$spc | .spec.parameters.objects" "$1" | yq '.[1].objectName + " " + .[1].secretPath + " " + .[1].secretKey')" = "challenge mounted/data/powerdns/sa/powerdns-zone-bootstrap/acme-solver-key/e2 password" ] \
    || fail "$2: the SecretProviderClass does not read the store entry acme-solver-key: $(yq "$spc | .spec.parameters.objects" "$1")"
  # The issuer of a region that does not write the zone signs with the Secret
  # of the same name in the namespace cert-manager.
  [ "$(yq "$ces | .spec.target.name + \" \" + .spec.data[0].remoteRef.key + \" \" + .spec.target.template.data.password + \" \" + .spec.target.template.metadata.annotations[\"reflector.v1.k8s.emberstack.com/reflection-auto-namespaces\"]" "$1")" = 'acme-solver-key openova/apps/powerdns/acme-solver-key/e2 {{ .password }} cert-manager' ] \
    || fail "$2: no ExternalSecret acme-solver-key whose Secret is copied into the namespace cert-manager: $(yq "$ces | .spec" "$1")"
  grep -qF 'powerdns/sa/powerdns-zone-bootstrap/acme-solver-key/e2 0 0 epoch:' "$1" || fail "$2: no birth Job writes the mounted copy of acme-solver-key from the value of its own epoch"
  [ "$(yq "$peerjob" "$1" | grep -c sha256sum)" = 0 ] || fail "$2: the Job computes a key with sha256sum: $(yq "$peerjob" "$1" | grep sha256sum)"
}
api=http://powerdns:8081/api/v1/servers/localhost
has() { grep -qxF "$1" "$tmp/calls" || fail "$2: no call '$1' in: $(cat "$tmp/calls")"; }
replicated() { # replicated <zone> <D>: the three metadata of updates
  has "PUT $api/zones/$1/metadata/TSIG-ALLOW-DNSUPDATE {\"kind\":\"TSIG-ALLOW-DNSUPDATE\",\"metadata\":[\"zone-transfer\",\"acme-challenge\"]}" "$2"
  has "PUT $api/zones/$1/metadata/NOTIFY-DNSUPDATE {\"kind\":\"NOTIFY-DNSUPDATE\",\"metadata\":[\"1\"]}" "$2"
  has "PUT $api/zones/$1/metadata/ALLOW-DNSUPDATE-FROM {\"kind\":\"ALLOW-DNSUPDATE-FROM\",\"metadata\":[\"10.0.0.0/8\",\"172.16.0.0/12\",\"192.168.0.0/16\"]}" "$2"
}

# D9
reply2
[ "$(envof "$tmp/writer.yaml" NAME_SERVER_COUNT) $(peerenv "$tmp/writer.yaml" NAME_SERVER_COUNT) $(peerenv "$tmp/writer.yaml" ZONE_ROLE)" = "2 2 writer" ] \
  || fail "D9 the writer's env: $(envof "$tmp/writer.yaml" NAME_SERVER_COUNT) $(peerenv "$tmp/writer.yaml" NAME_SERVER_COUNT) $(peerenv "$tmp/writer.yaml" ZONE_ROLE)"
nokey "$tmp/writer.yaml" D9
mounted "$tmp/writer.yaml" D9
grep -qF 'powerdns/sa/powerdns-zone-bootstrap/zone-transfer-key/e1 64 0 - all' "$tmp/writer.yaml" \
  && grep -qF '{name: PEERS, value: "b=https://openbao-b.openbao.svc.cluster.local:8202"}' "$tmp/writer.yaml" \
  || fail "D9 the primary's birth does not write the random zone-transfer-key into its own store and region b's"
run "$tmp/writer.yaml" || fail "D9 the writer's script failed: $(tail -5 "$tmp/out")"
grep -q -e tsigkeys -e tsig_key "$tmp/calls" && fail "D9 the hook Job uses the transfer key: $(grep -e tsigkeys -e tsig_key "$tmp/calls")"
grep -qF '"name":"t1.sov.test.","kind":"Native","masters":[],"nameservers":["ns1.t1.sov.test.","ns2.t1.sov.test."],"dnssec":false,' "$tmp/calls" \
  || fail "D9 the own zone is not created unsigned with ns1 and ns2: $(grep -F '"kind":"Native"' "$tmp/calls")"
for z in t1.sov.test. sov.test.; do
  has "PUT $api/zones/$z {\"kind\":\"Master\",\"masters\":[],\"soa_edit_api\":\"DEFAULT\",\"dnssec\":false}" "D9 $z"
done
lua='{"content":"A \"ifportup(443, {{'"'"'192.0.2.21'"'"'},{'"'"'192.0.2.22'"'"'}})\"","disabled":false}'
has "PATCH $api/zones/t1.sov.test. {\"rrsets\":[{\"name\":\"t1.sov.test.\",\"type\":\"A\",\"changetype\":\"DELETE\"},{\"name\":\"*.t1.sov.test.\",\"type\":\"A\",\"changetype\":\"DELETE\"},{\"name\":\"t1.sov.test.\",\"type\":\"LUA\",\"ttl\":300,\"changetype\":\"REPLACE\",\"records\":[$lua]},{\"name\":\"*.t1.sov.test.\",\"type\":\"LUA\",\"ttl\":300,\"changetype\":\"REPLACE\",\"records\":[$lua]}]}" D9
peer "$tmp/writer.yaml" 25 || fail "D9 the Job powerdns-zone-writer failed: $(tail -5 "$tmp/out")"
has "POST $api/tsigkeys {\"name\":\"zone-transfer\",\"algorithm\":\"hmac-sha256\",\"key\":\"$tk\"}" D9
has "POST $api/tsigkeys {\"name\":\"acme-challenge\",\"algorithm\":\"hmac-sha256\",\"key\":\"$ck\"}" D9
grep -q 'tsig_key_ids.*acme-challenge' "$tmp/calls" && fail "D9 the challenge key may transfer a zone: $(grep 'tsig_key_ids.*acme-challenge' "$tmp/calls")"
[ "$(yq "$cpush | .spec.updatePolicy + \" \" + (.spec.secretStoreRefs | map(.name) | join(\",\"))" "$tmp/writer.yaml")" = "IfNotExists openbao" ] \
  || fail "D9 the primary does not generate acme-solver-key once, into its own store alone: $(yq "$cpush | .spec" "$tmp/writer.yaml")"
[ "$(yq "$cpeers | .spec.updatePolicy + \" \" + (.spec.secretStoreRefs | map(.name) | join(\",\")) + \" \" + .spec.selector.secret.name + \" \" + .spec.data[0].match.secretKey" "$tmp/writer.yaml")" = "Replace vault-b acme-solver-key password-e2" ] \
  || fail "D9 the primary does not send its own acme-solver-key to region b's store: $(yq "$cpeers | .spec" "$tmp/writer.yaml")"
[ "$(yq "$ces | .spec.target.template.data[\"password-e2\"]" "$tmp/writer.yaml")" = '{{ .password }}' ] \
  || fail "D9 the Secret acme-solver-key does not hold the key that the push to region b reads"
for z in t1.sov.test. sov.test.; do
  has "PUT $api/zones/$z {\"kind\":\"Master\",\"masters\":[],\"master_tsig_key_ids\":[\"zone-transfer.\"],\"soa_edit_api\":\"DEFAULT\",\"dnssec\":false}" "D9 $z"
  replicated "$z" "D9 $z"
done
grep -q 'axfr-retrieve' "$tmp/calls" && fail "D9 the writer retrieves a zone: $(grep axfr-retrieve "$tmp/calls")"
pass "D9 two regions, the writer: the hook needs no transfer key; the ordinary Job reads it from its mounted store file; unsigned Masters with it, updates signed with it, the apex and *.<zone> fail over by port 443 in region order"

# D10
nokey "$tmp/secondary.yaml" D10
mounted "$tmp/secondary.yaml" D10
grep -qF 'zone-transfer-key/e1 64' "$tmp/secondary.yaml" && fail "D10 a secondary generates a zone-transfer-key of its own"
[ -z "$(yq "$cpush | .metadata.name" "$tmp/secondary.yaml")$(yq "$cpeers | .metadata.name" "$tmp/secondary.yaml")" ] || fail "D10 a secondary generates an acme-solver-key of its own"
run "$tmp/secondary.yaml" || fail "D10 the secondary's hook Job failed: $(tail -5 "$tmp/out")"
grep -q -e /tsigkeys -e /zones "$tmp/calls" && fail "D10 the secondary's hook Job touches a key or a zone: $(cat "$tmp/calls")"
[ "$(peerenv "$tmp/secondary.yaml" ZONE_ROLE) $(peerenv "$tmp/secondary.yaml" WRITER_ADDRESS)" = "secondary 192.0.2.21" ] \
  || fail "D10 the secondary's env: $(peerenv "$tmp/secondary.yaml" ZONE_ROLE) $(peerenv "$tmp/secondary.yaml" WRITER_ADDRESS)"
peer "$tmp/secondary.yaml" 25 || fail "D10 the Job powerdns-zone-replica failed: $(tail -5 "$tmp/out")"
[ ! -s "$tmp/reads" ] || fail "D10 the Job reads the registry though the render knows the writer's address"
has "POST $api/tsigkeys {\"name\":\"zone-transfer\",\"algorithm\":\"hmac-sha256\",\"key\":\"$tk\"}" D10
has "POST $api/tsigkeys {\"name\":\"acme-challenge\",\"algorithm\":\"hmac-sha256\",\"key\":\"$ck\"}" D10
grep -q 'tsig_key_ids.*acme-challenge' "$tmp/calls" && fail "D10 the challenge key may transfer a zone: $(grep 'tsig_key_ids.*acme-challenge' "$tmp/calls")"
grep -qF '"kind":"Native"' "$tmp/calls" && fail "D10 a secondary creates a zone of its own: $(grep -F '"kind":"Native"' "$tmp/calls")"
grep -q -e PATCH -e LUA "$tmp/calls" && fail "D10 a secondary writes records: $(grep -e PATCH -e LUA "$tmp/calls")"
slave='"kind":"Slave","masters":["192.0.2.21:53"],"slave_tsig_key_ids":["zone-transfer."],"master_tsig_key_ids":[]'
for z in t1.sov.test. sov.test.; do
  has "POST $api/zones {\"name\":\"$z\",$slave,\"nameservers\":[]}" "D10 $z"
  has "PUT $api/zones/$z {$slave,\"dnssec\":false}" "D10 $z"
  replicated "$z" "D10 $z"
  has "PUT $api/zones/$z/axfr-retrieve " "D10 $z"
done
pass "D10 two regions, a secondary: the hook touches no zone; the ordinary Job has the primary's key from its mounted store file, each zone a Slave of the writer's address on port 53, retrieved at once"

# D11
run "$tmp/lonely.yaml" || fail "D11 a secondary without the writer's address failed: $(tail -5 "$tmp/out")"
grep -q -e /tsigkeys -e /zones "$tmp/calls" && fail "D11 a zone or key call without the writer's address: $(cat "$tmp/calls")"
nokey "$tmp/lonely.yaml" D11
grep -q 'The Job powerdns-zone-replica holds' "$tmp/out" || fail "D11 who holds the zones is not said: $(cat "$tmp/out")"
pass "D11 a secondary rendered before the network registry exists: its hook Job needs no key, touches no zone and ends well"

# D12
"$helm" template powerdns "$chart_dir" -n powerdns -f "$tmp/values.yaml" --is-upgrade --set-file "regions.json=$tmp/one.json" \
  --set-file "regions.registry=$tmp/registry.json" > "$tmp/one.yaml"
diff <(yq "$job" "$tmp/upgrade.yaml") <(yq "$job" "$tmp/one.yaml") > /dev/null || fail "D12 one region listed changes the Job"
[ -z "$(yq "$peerjob | .metadata.name" "$tmp/one.yaml")$(yq "$peerjob | .metadata.name" "$tmp/install.yaml")" ] || fail "D12 one region has a Job for the other regions"
grep -q -e 'primary=yes' -e 'secondary=yes' "$tmp/one.yaml" || fail "D12 the server is not ready to replicate"
for f in one install; do
  grep -qi -e 'acme-challenge' -e 'acme-solver-key' "$tmp/$f.yaml" && fail "D12 one region has a challenge key: $(grep -i -m 3 -e 'acme-challenge' -e 'acme-solver-key' "$tmp/$f.yaml")"
done
pass "D12 one region renders the Job as before"

# D13
[ "$(envof "$tmp/writer.yaml" BAO_HOSTS)" = "a=192.0.2.21,b=192.0.2.22" ] || fail "D13 the writer's BAO_HOSTS: '$(envof "$tmp/writer.yaml" BAO_HOSTS)'"
run "$tmp/writer.yaml" || fail "D13 the writer's script failed: $(tail -5 "$tmp/out")"
for p in a=192.0.2.21 b=192.0.2.22; do
  has "PATCH $api/zones/t1.sov.test. {\"rrsets\":[{\"name\":\"bao-${p%%=*}.t1.sov.test.\",\"type\":\"A\",\"ttl\":300,\"changetype\":\"REPLACE\",\"records\":[{\"content\":\"${p#*=}\",\"disabled\":false}]}]}" "D13 bao-${p%%=*}"
done
[ "$(grep -c '"name":"bao-' "$tmp/calls")" = 2 ] || fail "D13 the writer writes other bao- names: $(grep '"name":"bao-' "$tmp/calls")"
for r in secondary lonely one; do
  [ -z "$(envof "$tmp/$r.yaml" BAO_HOSTS)" ] || fail "D13 the render $r carries BAO_HOSTS"
done
printf '%s' '[{"cloudRegion":"a"},{"cloudRegion":"b"},{"cloudRegion":"c"}]' > "$tmp/three.json"
"$helm" template powerdns "$chart_dir" -n powerdns -f "$tmp/values.yaml" --is-upgrade --set-file "regions.json=$tmp/three.json" \
  --set-file "regions.registry=$tmp/registry.json" --set regions.self=a > "$tmp/unpaired.yaml"
[ -z "$(envof "$tmp/unpaired.yaml" BAO_HOSTS)" ] || fail "D13 three regions over a registry of two carry BAO_HOSTS: $(envof "$tmp/unpaired.yaml" BAO_HOSTS)"
# The region list in its string form names each region as the map form does.
printf '%s' '["a","b"]' > "$tmp/strings.json"
"$helm" template powerdns "$chart_dir" -n powerdns -f "$tmp/values.yaml" --is-upgrade --set-file "regions.json=$tmp/strings.json" \
  --set-file "regions.registry=$tmp/registry.json" --set regions.self=a > "$tmp/strings.yaml"
[ "$(envof "$tmp/strings.yaml" BAO_HOSTS)" = "a=192.0.2.21,b=192.0.2.22" ] || fail "D13 a region list of strings: BAO_HOSTS '$(envof "$tmp/strings.yaml" BAO_HOSTS)'"
# A registry region with no edge address gets no name; the others keep theirs.
printf '%s' '{"regions":[{"meshEndpoint":{"ips":["10.1.0.5"]},"edgeAddress":"192.0.2.21"},{"meshEndpoint":{"ips":["10.2.0.5"]}}]}' > "$tmp/noedge.json"
multi --set-file "regions.registry=$tmp/noedge.json" --set regions.self=a > "$tmp/noedge.yaml"
[ "$(envof "$tmp/noedge.yaml" BAO_HOSTS)" = "a=192.0.2.21" ] || fail "D13 a registry region with no edge address: BAO_HOSTS '$(envof "$tmp/noedge.yaml" BAO_HOSTS)'"
pass "D13 two regions, the writer: bao-<region>.<zone> answers each region's own edge address (a region list of maps or strings; a region with no edge address gets none); a secondary, one region or an unpaired registry writes none"

# D13b (ADR-0048): a registry per region.
grep -q -e 'registry\.t1' "$tmp/calls" && fail "D13b registry.<zone> is written without delegatedZone.registryPerRegion"
multi --set-file "regions.registry=$tmp/registry.json" --set regions.self=a --set delegatedZone.registryPerRegion=true > "$tmp/perregion.yaml"
run "$tmp/perregion.yaml" || fail "D13b the writer's script failed: $(tail -5 "$tmp/out")"
regrec() { printf '%s' "PATCH $api/zones/t1.sov.test. {\"rrsets\":[{\"name\":\"registry.t1.sov.test.\",\"type\":\"A\",\"ttl\":300,\"changetype\":\"REPLACE\",\"records\":[{\"content\":\"$1\",\"disabled\":false}]}]}"; }
has "$(regrec 192.0.2.21)" D13b
multi --set-file "regions.registry=$tmp/registry.json" --set regions.role=secondary --set regions.self=b --set regions.writer=b \
  --set delegatedZone.registryPerRegion=true > "$tmp/perregion-b.yaml"
run "$tmp/perregion-b.yaml" || fail "D13b the promoted region's script failed: $(tail -5 "$tmp/out")"
has "$(regrec 192.0.2.22)" "D13b promoted"
multi --set-file "regions.registry=$tmp/registry.json" --set regions.role=secondary --set regions.self=b --set delegatedZone.registryPerRegion=true > "$tmp/perregion-s.yaml"
"$helm" template powerdns "$chart_dir" -n powerdns -f "$tmp/values.yaml" --is-upgrade --set-file "regions.json=$tmp/one.json" \
  --set-file "regions.registry=$tmp/registry.json" --set delegatedZone.registryPerRegion=true > "$tmp/perregion-one.yaml"
for r in perregion-s perregion-one; do
  [ -z "$(envof "$tmp/$r.yaml" REGISTRY_ADDRESS)" ] || fail "D13b the render $r writes registry.<zone>"
done
pass "D13b a registry per region: the writer answers registry.<zone> with its own edge address alone, also after a promotion; without the value, on a secondary and with one region there is no such record"

# D14: region b holds the writer value; its first-boot role says secondary.
multi --set-file "regions.registry=$tmp/registry.json" --set regions.role=secondary --set regions.self=b --set regions.writer=b > "$tmp/promoted.yaml"
[ "$(peerenv "$tmp/promoted.yaml" ZONE_ROLE) $(envof "$tmp/promoted.yaml" ENTRY_SETS)" = "writer {'192.0.2.22'},{'192.0.2.21'}" ] \
  || fail "D14 the promoted region's env: $(peerenv "$tmp/promoted.yaml" ZONE_ROLE) $(envof "$tmp/promoted.yaml" ENTRY_SETS)"
run "$tmp/promoted.yaml" || fail "D14 the promoted region's script failed: $(tail -5 "$tmp/out")"
for z in t1.sov.test. sov.test.; do
  has "PUT $api/zones/$z {\"kind\":\"Master\",\"masters\":[],\"soa_edit_api\":\"DEFAULT\",\"dnssec\":false}" "D14 $z"
done
lua='{"content":"A \"ifportup(443, {{'"'"'192.0.2.22'"'"'},{'"'"'192.0.2.21'"'"'}})\"","disabled":false}'
grep -qF "\"type\":\"LUA\",\"ttl\":300,\"changetype\":\"REPLACE\",\"records\":[$lua]" "$tmp/calls" || fail "D14 the apex does not answer the writer's edge first: $(grep LUA "$tmp/calls")"
grep -q 'axfr-retrieve' "$tmp/calls" && fail "D14 the promoted region retrieves a zone: $(grep axfr-retrieve "$tmp/calls")"
peer "$tmp/promoted.yaml" 25 || fail "D14 the promoted region's Job powerdns-zone-writer failed: $(tail -5 "$tmp/out")"
for z in t1.sov.test. sov.test.; do
  has "PUT $api/zones/$z {\"kind\":\"Master\",\"masters\":[],\"master_tsig_key_ids\":[\"zone-transfer.\"],\"soa_edit_api\":\"DEFAULT\",\"dnssec\":false}" "D14 $z"
done
# A writer value that names no listed region is ignored: the first-boot role decides.
multi --set-file "regions.registry=$tmp/registry.json" --set regions.self=a --set regions.writer=gone > "$tmp/unknown.yaml"
[ "$(peerenv "$tmp/unknown.yaml" ZONE_ROLE) $(envof "$tmp/unknown.yaml" ENTRY_SETS)" = "writer {'192.0.2.21'},{'192.0.2.22'}" ] \
  || fail "D14 a writer value naming no region: $(peerenv "$tmp/unknown.yaml" ZONE_ROLE) $(envof "$tmp/unknown.yaml" ENTRY_SETS)"
pass "D14 the region the writer value names writes, its edge first, its zones Masters without masters"

# D15: region a, first-boot role primary, after the writer value moved to b.
multi --set-file "regions.registry=$tmp/registry.json" --set regions.self=a --set regions.writer=b > "$tmp/demoted.yaml"
[ "$(peerenv "$tmp/demoted.yaml" ZONE_ROLE) $(peerenv "$tmp/demoted.yaml" WRITER_ADDRESS)" = "secondary 192.0.2.22" ] \
  || fail "D15 the former writer's env: $(peerenv "$tmp/demoted.yaml" ZONE_ROLE) $(peerenv "$tmp/demoted.yaml" WRITER_ADDRESS)"
peer "$tmp/demoted.yaml" 25 || fail "D15 the former writer's script failed: $(tail -5 "$tmp/out")"
has "PUT $api/zones/t1.sov.test. {\"kind\":\"Slave\",\"masters\":[\"192.0.2.22:53\"],\"slave_tsig_key_ids\":[\"zone-transfer.\"],\"master_tsig_key_ids\":[],\"dnssec\":false}" D15
grep -q -e PATCH -e LUA "$tmp/calls" && fail "D15 a secondary writes records: $(grep -e PATCH -e LUA "$tmp/calls")"
pass "D15 the writer value names another region: this region is a Slave of the writer's address"

# D16
cat > "$tmp/items.yaml" <<'VALUES'
geoFailover:
  records:
    - {hostname: wp.t1.sov.test, regions: [b, a], organization: acme}
    - {hostname: x.other.test., regions: [a, b], ttl: 30, probePort: 8443}
    - {hostname: one.t1.sov.test, regions: [a, c]}
VALUES
multi --set-file "regions.registry=$tmp/registry.json" -f "$tmp/items.yaml" --set regions.self=a > "$tmp/items-writer.yaml"
multi --set-file "regions.registry=$tmp/registry.json" -f "$tmp/items.yaml" --set regions.role=secondary --set regions.self=b > "$tmp/items-secondary.yaml"
geo="$(envof "$tmp/items-writer.yaml" GEO_RECORDS)"
[ "$(printf '%s\n' "$geo" | wc -l)" = 2 ] && ! grep -q one.t1 <<<"$geo" || fail "D16 the items rendered: $geo"
grep -qF "\"content\":\"A \\\"ifportup(8443, {{'192.0.2.21'}, {'192.0.2.22'}})\\\"\"" <<<"$geo" && grep -qF '"ttl":30' <<<"$geo" \
  || fail "D16 an item's own TTL and port are not kept: $geo"
other="$(grep -F x.other.test <<<"$geo")"
[[ $other != *comments* ]] || fail "D16 an item without an Organization carries a mark: $other"
NOZONE="wp.t1.sov.test x.other.test other.test" run "$tmp/items-writer.yaml" || fail "D16 the writer's script failed: $(tail -5 "$tmp/out")"
has "PATCH $api/zones/t1.sov.test. {\"rrsets\":[{\"changetype\":\"DELETE\",\"name\":\"wp.t1.sov.test.\",\"type\":\"A\"},{\"changetype\":\"REPLACE\",\"comments\":[{\"account\":\"acme\",\"content\":\"written by the platform for the Organization named in account\"}],\"name\":\"wp.t1.sov.test.\",\"records\":[{\"content\":\"A \\\"ifportup(443, {{'192.0.2.22'}, {'192.0.2.21'}})\\\"\",\"disabled\":false}],\"ttl\":60,\"type\":\"LUA\"}]}" D16
grep -q "zones/other.test. " "$tmp/calls" && ! grep -q -e "zones/test. " -e one.t1 "$tmp/calls" || fail "D16 the zones tried: $(grep -e other -e one.t1 "$tmp/calls")"
grep -qF '[OK]  wp.t1.sov.test follows its Primary (zone t1.sov.test)' "$tmp/out" && grep -qF '[SKIP] no zone here holds x.other.test' "$tmp/out" \
  && ! grep -qF 'x.other.test follows' "$tmp/out" || fail "D16 the output: $(grep -e follows -e 'no zone' "$tmp/out")"
[ -z "$(envof "$tmp/items-secondary.yaml" GEO_RECORDS)" ] || fail "D16 a secondary renders items"
pass "D16 the writer writes each item into the zone that holds it, its Primary first, with the mark of its Organization; one known edge or no zone: not written"

# D16b: the item's door chooses the address of each region; a region without that
# address, or a door this chart does not know, leaves the whole item unwritten.
yq -o=json '.regions[0].consoleAddress = "192.0.2.31" | .regions[1].consoleAddress = "192.0.2.32"' "$tmp/registry.json" > "$tmp/doors.json"
yq -o=json 'del(.regions[1].consoleAddress)' "$tmp/doors.json" > "$tmp/nodoor.json"
cat > "$tmp/door-items.yaml" <<'VALUES'
geoFailover:
  records:
    - {hostname: wp.t1.sov.test, regions: [b, a], door: console}
    - {hostname: edge.t1.sov.test, regions: [a, b], door: edge}
    - {hostname: old.t1.sov.test, regions: [a, b]}
    - {hostname: three.t1.sov.test, regions: [a, b, c], door: console}
    - {hostname: other.t1.sov.test, regions: [a, b], door: window}
VALUES
doors() { # doors <registry>: "<host> <address,address>" of each item the writer writes
  multi --set-file "regions.registry=$1" -f "$tmp/door-items.yaml" --set regions.self=a > "$tmp/doors.yaml"
  envof "$tmp/doors.yaml" GEO_RECORDS | sed -E "s/^([^ ]+) .*ifportup\(443, \{\{'([0-9.]+)'\}, \{'([0-9.]+)'\}\}\).*/\1 \2,\3/" | tr '\n' ';'
}
got="$(doors "$tmp/doors.json")"
want="wp.t1.sov.test 192.0.2.32,192.0.2.31;edge.t1.sov.test 192.0.2.21,192.0.2.22;old.t1.sov.test 192.0.2.21,192.0.2.22;"
[ "${got%;}" = "${want%;}" ] || fail "D16b the doors: $got"
got="$(doors "$tmp/nodoor.json")"
want="edge.t1.sov.test 192.0.2.21,192.0.2.22;old.t1.sov.test 192.0.2.21,192.0.2.22;"
[ "${got%;}" = "${want%;}" ] || fail "D16b a region without a console address: $got"
pass "D16b each item answers the addresses of its own door; a missing address or an unknown door: not written"

# D17: the registry is no value and no ConfigMap where the chart renders.
multi --set regions.self=a > "$tmp/early.yaml"
[ "$(envof "$tmp/early.yaml" SOVEREIGN_ZONE)" = t1.sov.test ] && [ -z "$(envof "$tmp/early.yaml" BAO_HOSTS)" ] || fail "D17 the hook Job of a render without a registry: zone '$(envof "$tmp/early.yaml" SOVEREIGN_ZONE)', BAO_HOSTS '$(envof "$tmp/early.yaml" BAO_HOSTS)'"
names='select(.kind == "Job" and .metadata.labels["catalyst.openova.io/component"] == "zone-bootstrap" and (.metadata.name | test("^powerdns-region-names")))'
name="$(yq "$names | .metadata.name" "$tmp/early.yaml")"
grep -qE '^powerdns-region-names-[0-9a-f]{10}$' <<<"$name" || fail "D17 the writer rendered before the registry exists has no Job that waits for it: '$name'"
[ "$(yq "$names | .metadata.annotations[\"helm.sh/hook\"]" "$tmp/early.yaml") $(yq "$names | .spec.activeDeadlineSeconds" "$tmp/early.yaml")" = "null null" ] \
  || fail "D17 the Job that waits is a hook or has a deadline"
[ "$(yq "$names | .spec.template.metadata.labels[\"catalyst.openova.io/component\"] + \" \" + .spec.template.spec.serviceAccountName" "$tmp/early.yaml")" = "zone-bootstrap powerdns-region-names" ] \
  || fail "D17 the pod's label or service account"
[ "$(yq 'select(.kind == "Role" and .metadata.name == "powerdns-region-names-registry") | .metadata.namespace + " " + .rules[0].resources[0] + " " + .rules[0].resourceNames[0] + " " + .rules[0].verbs[0] + " " + (.rules | length | tostring)' "$tmp/early.yaml")" = "flux-system configmaps sovereign-network-registry get 1" ] \
  && [ "$(yq 'select(.kind == "RoleBinding" and .metadata.name == "powerdns-region-names-registry") | .metadata.namespace + " " + .roleRef.name + " " + .subjects[0].namespace + "/" + .subjects[0].name' "$tmp/early.yaml")" = "flux-system powerdns-region-names-registry powerdns/powerdns-region-names" ] \
  || fail "D17 the Job may not read exactly the ConfigMap of the registry"
yq "$names | .spec.template.spec.containers[0].command[2]" "$tmp/early.yaml" | sed "s#/tmp/#$tmp/#g" > "$tmp/names.sh"
names() { # names <reads without a registry> <seconds>: runs the Job's script with its env
  : > "$tmp/calls"; : > "$tmp/reads"
  timeout "$2" env -i PATH="$tmp/bin:$PATH" FAKE_CALLS="$tmp/calls" FAKE_READS="$tmp/reads" FAKE_LATE="$1" FAKE_REGISTRY="$tmp/registry-answer" POWERDNS_API_KEY=k \
    POWERDNS_API="$(yq "$names | .spec.template.spec.containers[0].env[] | select(.name == \"POWERDNS_API\") | .value" "$tmp/early.yaml")" \
    SOVEREIGN_ZONE="$(yq "$names | .spec.template.spec.containers[0].env[] | select(.name == \"SOVEREIGN_ZONE\") | .value" "$tmp/early.yaml")" \
    DELEGATED_ZONE_TTL="$(yq "$names | .spec.template.spec.containers[0].env[] | select(.name == \"DELEGATED_ZONE_TTL\") | .value" "$tmp/early.yaml")" \
    REGION_IDS="$(yq "$names | .spec.template.spec.containers[0].env[] | select(.name == \"REGION_IDS\") | .value" "$tmp/early.yaml")" \
    sh "$tmp/names.sh" > "$tmp/out" 2>&1
}
answer "$tmp/registry.json"
names 3 25 || fail "D17 the Job did not end on the arrival of the registry: $(tail -5 "$tmp/out")"
for p in a=192.0.2.21 b=192.0.2.22; do
  has "PATCH $api/zones/t1.sov.test. {\"rrsets\":[{\"name\":\"bao-${p%%=*}.t1.sov.test.\",\"type\":\"A\",\"ttl\":300,\"changetype\":\"REPLACE\",\"records\":[{\"content\":\"${p#*=}\",\"disabled\":false}]}]}" "D17 bao-${p%%=*}"
done
[ "$(wc -l < "$tmp/calls") $(wc -l < "$tmp/reads") $(grep -c '^waiting: .*HTTP 404' "$tmp/out")" = "2 4 1" ] || fail "D17 calls, reads and waiting lines: $(cat "$tmp/calls" "$tmp/out")"
answer "$tmp/noedge.json"
rc=0; names 0 3 || rc=$?
[ "$rc" = 124 ] && [ ! -s "$tmp/calls" ] && grep -q '^waiting: the network registry holds 1 edge addresses for the 2 regions a b$' "$tmp/out" \
  || fail "D17 a registry without region b's edge address: exit $rc, $(cat "$tmp/calls" "$tmp/out")"
for r in writer secondary lonely one upgrade; do
  [ -z "$(yq "$names | .metadata.name" "$tmp/$r.yaml")" ] || fail "D17 the render $r carries the Job that waits for the registry"
done
pass "D17 the writer rendered before the registry exists: a Job that is no hook waits for the registry and writes bao-<region>.<zone> for every region on its arrival"

# D18: the same, a secondary.
replica='select(.kind == "Job" and (.metadata.name | test("^powerdns-zone-replica")))'
name="$(yq "$replica | .metadata.name" "$tmp/lonely.yaml")"
grep -qE '^powerdns-zone-replica-[0-9a-f]{10}$' <<<"$name" || fail "D18 a secondary rendered before the registry exists has no Job that holds its zones on the arrival of the registry: '$name'"
[ "$(yq "$replica | .metadata.annotations[\"helm.sh/hook\"]" "$tmp/lonely.yaml") $(yq "$replica | .spec.activeDeadlineSeconds" "$tmp/lonely.yaml")" = "null null" ] \
  || fail "D18 the Job that waits is a hook or has a deadline"
[ "$(yq "$replica | .spec.template.spec.serviceAccountName + \" \" + .spec.template.spec.restartPolicy" "$tmp/lonely.yaml")" = "powerdns-zone-bootstrap Never" ] \
  || fail "D18 the Job does not run as the service account the key's store entry belongs to, or keeps a pod whose token ended"
[ "$(yq "$replica | .spec.template.spec.volumes[] | select(.name == \"zone-transfer\") | .csi.volumeAttributes.secretProviderClass" "$tmp/lonely.yaml")" = powerdns-zone-transfer ] \
  || fail "D18 the Job does not mount the transfer key"
[ "$(yq 'select(.kind == "Role" and .metadata.name == "powerdns-zone-replica-registry") | .metadata.namespace + " " + .rules[0].resources[0] + " " + .rules[0].resourceNames[0] + " " + .rules[0].verbs[0] + " " + (.rules | length | tostring)' "$tmp/lonely.yaml")" = "flux-system configmaps sovereign-network-registry get 1" ] \
  && [ "$(yq 'select(.kind == "RoleBinding" and .metadata.name == "powerdns-zone-replica-registry") | .metadata.namespace + " " + .roleRef.name + " " + .subjects[0].namespace + "/" + .subjects[0].name' "$tmp/lonely.yaml")" = "flux-system powerdns-zone-replica-registry powerdns/powerdns-zone-bootstrap" ] \
  || fail "D18 the Job may not read exactly the ConfigMap of the registry"
answer "$tmp/registry.json"
LATE=3 peer "$tmp/lonely.yaml" 25 || fail "D18 the Job did not end on the arrival of the registry: $(tail -5 "$tmp/out")"
has "POST $api/tsigkeys {\"name\":\"zone-transfer\",\"algorithm\":\"hmac-sha256\",\"key\":\"$tk\"}" D18
for z in t1.sov.test. sov.test.; do
  has "POST $api/zones {\"name\":\"$z\",$slave,\"nameservers\":[]}" "D18 $z"
  has "PUT $api/zones/$z {$slave,\"dnssec\":false}" "D18 $z"
  replicated "$z" "D18 $z"
  has "PUT $api/zones/$z/axfr-retrieve " "D18 $z"
done
[ "$(wc -l < "$tmp/reads") $(grep -c '^waiting: .*HTTP 404' "$tmp/out")" = "4 1" ] || fail "D18 reads and waiting lines: $(cat "$tmp/out")"
rc=0; CREATE=500 peer "$tmp/lonely.yaml" 3 || rc=$?
[ "$rc" = 124 ] && [ "$(cut -d' ' -f1,2 "$tmp/calls" | sort -u | tr '\n' ' ')" = "GET $api/tsigkeys/zone-transfer. POST $api/tsigkeys " ] && [ "$(wc -l < "$tmp/calls")" -gt 2 ] && ! grep -q 'Every zone is held' "$tmp/out" \
  || fail "D18 a name server that refuses the key: exit $rc, $(cat "$tmp/calls" "$tmp/out")"
answer "$tmp/noedge.json"
rc=0; peer "$tmp/lonely.yaml" 3 || rc=$?
[ "$rc" = 124 ] && [ ! -s "$tmp/calls" ] && grep -q '^waiting: the network registry holds 1 edge addresses for the 2 regions a b$' "$tmp/out" \
  || fail "D18 a registry without region b's edge address: exit $rc, $(cat "$tmp/calls" "$tmp/out")"
for r in writer early one upgrade; do
  [ -z "$(yq "$replica | .metadata.name" "$tmp/$r.yaml")" ] || fail "D18 the render $r carries the Job of a secondary"
done
pass "D18 a secondary rendered before the registry exists: a Job that is no hook waits for the registry and holds every zone as a Slave of the writer on its arrival"

# D19: a first install of two regions, the writer, with and without the registry.
two() { "$helm" template powerdns "$chart_dir" -n powerdns -f "$tmp/values.yaml" --set-file "regions.json=$tmp/two.json" --set regions.self=a "$@"; }
two --set-file "regions.registry=$tmp/registry.json" > "$tmp/first.yaml"
two > "$tmp/first-early.yaml"
for r in first first-early; do
  nokey "$tmp/$r.yaml" "D19 $r"
  mounted "$tmp/$r.yaml" "D19 $r"
  # The parent delegates nothing before the other region answers.
  reply 128 no
  run "$tmp/$r.yaml" || fail "D19 $r: the hook Job of an install waits for the delegation, which needs the other region: $(tail -3 "$tmp/out")"
  grep -q 'tsig' "$tmp/calls" && fail "D19 $r: the hook Job uses the transfer key: $(grep tsig "$tmp/calls")"
  rc=0; peer "$tmp/$r.yaml" 4 || rc=$?
  [ "$rc" = 124 ] && grep -q 'waiting for the parent to delegate t1.sov.test: ' "$tmp/out" && ! grep -q 'delegated\.$' "$tmp/out" \
    || fail "D19 $r: the Job powerdns-zone-writer does not wait for the delegation: exit $rc, $(tail -3 "$tmp/out")"
  reply2
  peer "$tmp/$r.yaml" 25 || fail "D19 $r: the Job powerdns-zone-writer failed: $(tail -5 "$tmp/out")"
  has "PATCH $api/zones/t1.sov.test. {\"rrsets\":[{\"name\":\"ns1.t1.sov.test.\",\"type\":\"A\",\"ttl\":300,\"changetype\":\"REPLACE\",\"records\":[{\"content\":\"203.0.113.1\",\"disabled\":false}]},{\"name\":\"ns2.t1.sov.test.\",\"type\":\"A\",\"ttl\":300,\"changetype\":\"REPLACE\",\"records\":[{\"content\":\"203.0.113.2\",\"disabled\":false}]}]}" "D19 $r"
done
rc=0; CREATE=500 peer "$tmp/first.yaml" 3 || rc=$?
[ "$rc" = 124 ] && [ "$(cut -d' ' -f1,2 "$tmp/calls" | sort -u | tr '\n' ' ')" = "GET $api/tsigkeys/zone-transfer. POST $api/tsigkeys " ] && [ "$(wc -l < "$tmp/calls")" -gt 2 ] \
  || fail "D19 a name server that refuses the key: exit $rc, $(cat "$tmp/calls" "$tmp/out")"
for r in secondary lonely one upgrade install; do
  d19names="$(yq "$peerjob | .metadata.name" "$tmp/$r.yaml")"
  ! grep -q writer <<<"$d19names" || fail "D19 the render $r carries the Job of the writer"
done
pass "D19 an install of two regions: the hook Job ends without the other region; an ordinary Job waits for the delegation and writes the glue of both name servers"

# D20
ARRIVES=3 peer "$tmp/secondary.yaml" 25 || fail "D20 the Job did not end once the zones had arrived: $(tail -5 "$tmp/out")"
[ "$(grep -c '^waiting: zone t1.sov.test has not arrived from the writer 192.0.2.21$' "$tmp/out")" = 1 ] \
  && [ "$(grep -cF "GET $api/zones/t1.sov.test.?rrset_name=_not-arrived.t1.sov.test.&rrset_type=TXT" "$tmp/calls")" = 4 ] && [ "$(grep -cF "GET $api/zones/sov.test.?rrset_name=_not-arrived.sov.test.&rrset_type=TXT" "$tmp/calls")" = 1 ] \
  && [ "$(tail -1 "$tmp/out")" = "Every zone is held." ] || fail "D20 the looks and what was said: $(cat "$tmp/calls" "$tmp/out")"
rc=0; ARRIVES=1000 peer "$tmp/secondary.yaml" 4 || rc=$?
[ "$rc" = 124 ] && grep -q '^waiting: zone t1.sov.test has not arrived' "$tmp/out" && ! grep -q 'Every zone is held' "$tmp/out" \
  || fail "D20 a zone that has not arrived is said to be held: exit $rc, $(cat "$tmp/out")"
# It does not wait without end: when the time is up the try fails and says why.
[ "$(peerenv "$tmp/secondary.yaml" ARRIVAL_SECONDS)" = 1800 ] || fail "D20 the time the zones may take: $(peerenv "$tmp/secondary.yaml" ARRIVAL_SECONDS)"
rc=0; WITHIN=2 ARRIVES=1000 peer "$tmp/secondary.yaml" 25 || rc=$?
[ "$rc" = 1 ] && grep -q '\[FAIL\] zone t1.sov.test has not arrived from the writer 192.0.2.21' "$tmp/out" \
  && [ "$(tail -1 "$tmp/out")" = "[FAIL] the zones t1.sov.test sov.test are not all held 2 s after the writer 192.0.2.21 was known; the line above says why" ] \
  || fail "D20 a transfer that never comes does not end the try with its reason: exit $rc, $(cat "$tmp/out")"
rc=0; WITHIN=2 CREATE=500 peer "$tmp/secondary.yaml" 25 || rc=$?
[ "$rc" = 1 ] && [[ "$(tail -1 "$tmp/out")" = "[FAIL] the zones "* ]] || fail "D20 a pass that always fails does not end the try: exit $rc, $(cat "$tmp/out")"
pass "D20 a secondary ends only when its own name server knows the serial of every zone, says which one it waits for, and fails with that reason when the time is up"

# D21: the regions block of kit slot 11 as Flux hands it to Helm. Flux writes
# the slot as YAML again before it substitutes, so the quotes around a variable
# are gone and the region list arrives as a YAML list, never as a string.
# kit_regions <role> <regions json> <self> <writer>
kit_regions() {
  echo "regions:"
  yq 'select(.kind == "HelmRelease" and .metadata.name == "bp-powerdns") | .spec.values.regions' "$slot" | grep -v '^ *#' \
    | sed -E -e "s/: '(.*)'\$/: \\1/" -e 's/: "(.*)"$/: \1/' \
      -e "s/\\\$\\{SOVEREIGN_REGION_ROLE:=primary\\}/$1/" -e "s/\\\$\\{SOVEREIGN_REGIONS_JSON:-\\}/$2/" \
      -e "s/\\\$\\{SOVEREIGN_REGION_CANONICAL_LABEL:-\\}/$3/" \
      -e "s/\\\$\\{SOVEREIGN_WRITER_REGION_ID:=\\\$\\{SOVEREIGN_PRIMARY_REGION:=\\}\\}/$4/" -e 's/^/  /'
}
zonejobs() { "$helm" template powerdns "$chart_dir" -n powerdns -s templates/zone-bootstrap-job.yaml -f "$tmp/values.yaml" "$@"; }
regions2="$(cat "$tmp/two.json")"
kit_regions primary "$regions2" a a > "$tmp/kit-a.yaml"
kit_regions secondary "$regions2" b a > "$tmp/kit-b.yaml"
kit_regions primary "" "" "" > "$tmp/kit-one.yaml"
grep -q '\${' "$tmp"/kit-*.yaml && fail "D21 a Flux variable of slot 11 is left: $(cat "$tmp"/kit-*.yaml)"
[ "$(yq '.regions.json | tag' "$tmp/kit-a.yaml") $(yq '.regions.json | tag' "$tmp/kit-one.yaml")" = '!!seq !!null' ] \
  || fail "D21 the region list is not in the form Flux delivers: $(cat "$tmp/kit-a.yaml" "$tmp/kit-one.yaml")"
zonejobs -f "$tmp/kit-a.yaml" > "$tmp/kit-writer.yaml"
# The parent refers the zone to one name server per region. The Job started
# before its deadline, so a hook that waits for another name server set ends
# at once and says which one it wants.
reply2
JOB_START="$(date -u -d '100 seconds ago' +%Y-%m-%dT%H:%M:%SZ)" DEADLINE=60 run "$tmp/kit-writer.yaml" \
  || fail "D21 the hook Job of a two-region install fails although the parent refers the zone to both name servers: $(tail -3 "$tmp/out")"
[ "$(envof "$tmp/kit-writer.yaml" NAME_SERVER_COUNT)" = 2 ] || fail "D21 the writer expects $(envof "$tmp/kit-writer.yaml" NAME_SERVER_COUNT) name servers, the parent writes one per region"
grep -qF '"nameservers":["ns1.t1.sov.test.","ns2.t1.sov.test."]' "$tmp/calls" || fail "D21 the zone is not created with both name servers: $(cat "$tmp/calls")"
peer "$tmp/kit-writer.yaml" 25 || fail "D21 the Job powerdns-zone-writer does not accept the delegation to both name servers: $(tail -5 "$tmp/out")"
grep -F '"name":"ns1.t1.sov.test."' "$tmp/calls" | grep -F '"name":"ns2.t1.sov.test."' > /dev/null || fail "D21 the glue of both name servers is not written: $(cat "$tmp/calls")"
# Both forms of the list, in both regions, render the same.
for up in "" --is-upgrade; do
  for r in "a primary" "b secondary"; do
    zonejobs -f "$tmp/kit-${r% *}.yaml" $up > "$tmp/form-list.yaml"
    zonejobs --set-file "regions.json=$tmp/two.json" --set "regions.self=${r% *},regions.role=${r#* },regions.writer=a" $up > "$tmp/form-string.yaml"
    cmp -s "$tmp/form-list.yaml" "$tmp/form-string.yaml" || fail "D21 region ${r% *} $up: a region list renders otherwise than its JSON string: $(diff "$tmp/form-string.yaml" "$tmp/form-list.yaml" | sed -n '1,8p')"
  done
  zonejobs -f "$tmp/kit-one.yaml" $up > "$tmp/form-list.yaml"
  zonejobs $up > "$tmp/form-string.yaml"
  cmp -s "$tmp/form-list.yaml" "$tmp/form-string.yaml" || fail "D21 one region $up: slot 11 without a region list renders otherwise than the default: $(diff "$tmp/form-string.yaml" "$tmp/form-list.yaml" | sed -n '1,8p')"
done
# A list that cannot be read is never taken for one region.
for bad in '[{"cloudRegion":"a"},' '{"cloudRegion":"a"}'; do
  printf '%s' "$bad" > "$tmp/bad.json"
  if zonejobs --set-file "regions.json=$tmp/bad.json" > "$tmp/bad.yaml" 2>&1; then fail "D21 the region list '$bad' renders"; fi
done
# Nor is an element without its region left out or counted under an empty name.
for bad in '[{"cloudRegion":"a"},{"role":"secondary"}]' '[{"cloudRegion":"a"},{"cloudRegion":" "}]' '["a",""]' '["a",null]'; do
  printf '%s' "$bad" > "$tmp/bad.json"
  if zonejobs --set-file "regions.json=$tmp/bad.json" > "$tmp/bad.yaml" 2>&1; then fail "D21 the region list '$bad' renders"; fi
  grep -q 'regions.json: element 1 of the region list names no region (cloudRegion)' "$tmp/bad.yaml" || fail "D21 the region list '$bad' fails without a clear text: $(tail -3 "$tmp/bad.yaml")"
done
pass "D21 slot 11 as Flux delivers it: two regions expect the parent's two name servers and end well, one region renders as before, an unreadable list and an element without its region fail the render"

# D22: a secondary that was installed as a single region and holds zones of its own.
export ZONES_DIR="$tmp/zones"
mkdir -p "$ZONES_DIR"
# old <kind> <content>: both zones; only a Master lets the transfer key take it.
old() { local z k=closed; [ "$1" != Master ] || k=open; for z in t1.sov.test. sov.test.; do echo "$1 $2 clean $k" > "$ZONES_DIR/$z"; done; }
state() { cat "$ZONES_DIR/t1.sov.test." "$ZONES_DIR/sov.test." | tr '\n' ' '; }
both() { printf '%s %s ' "$1" "$1"; }
kept() { ! grep -q '^DELETE' "$tmp/calls" || fail "$1 a zone is removed: $(cat "$tmp/calls")"; }
# The serials are equal, and the writer's content still replaces the older one.
for kind in Native Master; do
  old "$kind" own
  peer "$tmp/secondary.yaml" 25 || fail "D22 a secondary with older $kind zones does not end: $(tail -5 "$tmp/out")"
  kept D22
  [ "$(state)" = "$(both "Slave copy clean closed")" ] || fail "D22 the older $kind zones of a secondary count as received copies, nothing was transferred: $(state)$(cat "$tmp/out")"
done
# The transfer never comes: the old records stay, and the try says so.
for kind in Native Master; do
  old "$kind" own
  rc=0; WITHIN=2 NOTRANSFER=yes peer "$tmp/secondary.yaml" 25 || rc=$?
  kept D22
  [ "$rc" = 1 ] && [ "$(state)" = "$(both "Slave own marked closed")" ] && ! grep -q -e 'is here, serial' -e 'Every zone is held' "$tmp/out" \
    && grep -q 'has not arrived from the writer 192.0.2.21; records of its own that it had are still served' "$tmp/out" \
    || fail "D22 older $kind zones without a transfer: exit $rc, $(state)$(cat "$tmp/out")"
done
# The next try finds copies that still carry the mark, and ends on the transfer.
peer "$tmp/secondary.yaml" 25 && [ "$(state)" = "$(both "Slave copy clean closed")" ] || fail "D22 the try after it: $(state)$(cat "$tmp/out")"
# A proper copy stays, also one that has not arrived yet; so does a region without zones.
for has in copy none; do
  old Slave "$has"
  peer "$tmp/secondary.yaml" 25 || fail "D22 a secondary with its copies does not end: $(tail -5 "$tmp/out")"
  kept D22
  ! grep -q '^PATCH' "$tmp/calls" || fail "D22 a copy ($has) is marked: $(cat "$tmp/calls")"
done
rm "$ZONES_DIR"/*
peer "$tmp/secondary.yaml" 25 && [ "$(state)" = "$(both "Slave copy clean closed")" ] || fail "D22 a secondary without zones: $(state)$(cat "$tmp/calls" "$tmp/out")"
kept D22
# The writer does not answer for the zone, or without a serial: it stays this region's own.
for silent in yes noserial; do
  old Native own
  rc=0; SILENT="$silent" peer "$tmp/secondary.yaml" 3 || rc=$?
  [ "$rc" = 124 ] && [ "$(state)" = "$(both "Native own clean closed")" ] && grep -q 'the writer 192.0.2.21 does not say its serial of it yet' "$tmp/out" \
    || fail "D22 a zone is touched while the writer's serial cannot be read ($silent): exit $rc, $(state)$(cat "$tmp/out")"
done
# The writer region keeps its content, whatever the kind; a region with the role
# of a secondary that is itself the writer of the region list touches nothing.
reply2
for kind in Native Master Slave; do
  old "$kind" own
  peer "$tmp/writer.yaml" 25 || fail "D22 the writer with $kind zones does not end: $(tail -5 "$tmp/out")"
  kept D22
  [ "$(state)" = "$(both "Master own clean open")" ] || fail "D22 the writer region with $kind zones: $(state)$(cat "$tmp/calls")"
done
multi --set-file "regions.registry=$tmp/registry.json" --set regions.role=secondary --set regions.self=a > "$tmp/selfwriter.yaml"
old Native own
rc=0; peer "$tmp/selfwriter.yaml" 3 || rc=$?
[ "$rc" = 124 ] && [ "$(state)" = "$(both "Native own clean closed")" ] && grep -q 'this region is the writer itself' "$tmp/out" \
  || fail "D22 a region that is the writer itself touches its zones: exit $rc, $(state)$(cat "$tmp/out")"
# Nor does a region that is not told its own name. The chart refuses that
# render today (generated-secrets.yaml, NET-200), so the value is emptied in
# the rendered Job: its script holds the rule by itself.
sed '/name: SELF_REGION$/{n;s/value: .*/value: ""/}' "$tmp/secondary.yaml" > "$tmp/nameless.yaml"
[ -z "$(peerenv "$tmp/nameless.yaml" SELF_REGION)" ] && [ "$(peerenv "$tmp/secondary.yaml" SELF_REGION)" = b ] \
  || fail "D22 the Job without its own name was not made"
old Native own
rc=0; peer "$tmp/nameless.yaml" 3 || rc=$?
[ "$rc" = 124 ] && [ "$(state)" = "$(both "Native own clean closed")" ] && grep -q 'regions.self does not say which region this is' "$tmp/out" \
  || fail "D22 a region without its own name touches its zones: exit $rc, $(state)$(cat "$tmp/out")"
# A zone that is no copy when it is looked for is not held.
unset ZONES_DIR
rc=0; KIND=Native peer "$tmp/secondary.yaml" 3 || rc=$?
[ "$rc" = 124 ] && ! grep -q -e 'Every zone is held' -e 'is here, serial' "$tmp/out" && grep -q 'is no copy of the writer' "$tmp/out" \
  || fail "D22 a zone that is no copy is said to be held: exit $rc, $(cat "$tmp/out")"
pass "D22 a secondary replaces the content of an older zone of its own by the writer's at any serial and keeps it until then; no zone is ever removed"

# D23: crossed values. Each region has its own Git server, so for a time each can
# take the other for the writer: both render the Job of a copy. Region a's own
# content is "ofa", region b's is "ofb".
multi --set-file "regions.registry=$tmp/registry.json" --set regions.role=secondary --set regions.self=a --set regions.writer=b > "$tmp/crossed-a.yaml"
ids() { echo "$(peerenv "$1" SELF_REGION) $(peerenv "$1" WRITER_REGION) $(peerenv "$1" BEFORE_WRITER)"; }
[ "$(ids "$tmp/crossed-a.yaml")" = "a b 1" ] && [ "$(ids "$tmp/secondary.yaml")" = "b a 0" ] \
  || fail "D23 the two renders are not crossed: $(ids "$tmp/crossed-a.yaml"), $(ids "$tmp/secondary.yaml")"
za="$tmp/zones-a" zb="$tmp/zones-b"
mkdir -p "$za" "$zb"
in_a() { local -x ZONES_DIR="$za" PEER_DIR="$zb"; "$@"; }
in_b() { local -x ZONES_DIR="$zb" PEER_DIR="$za"; "$@"; }
for kind in Native Master; do
  # One after the other, and each a second time, as the tries of the Job are. The
  # first may receive the other's content; the second then finds a copy, which
  # gives nothing.
  in_a old "$kind" ofa; in_b old "$kind" ofb
  for try in 1 2; do
    WITHIN=1 in_a peer "$tmp/crossed-a.yaml" 25 || true
    kept "D23 region a, $kind, try $try:"
    WITHIN=1 in_b peer "$tmp/secondary.yaml" 25 || true
    kept "D23 region b, $kind, try $try:"
  done
  if [ "$kind" = Master ]; then a="Slave ofb clean closed"; else a="Slave ofa marked closed"; fi
  [ "$(in_a state)" = "$(both "$a")" ] && [ "$(in_b state)" = "$(both "Slave ofb marked closed")" ] \
    || fail "D23 crossed values, $kind zones: region a $(in_a state), region b $(in_b state)"
done
# Both at once: whatever the order of their steps, both regions have records at
# the end and at most one of the two contents is replaced, by the other.
main="$tmp"
for r in pa pb; do
  mkdir "$main/$r"
  for f in bin tsig-key solver-key registry-answer reply; do cp -r "$main/$f" "$main/$r/"; done
done
for round in 1 2 3; do
  in_a old Master ofa; in_b old Master ofb
  ( tmp="$main/pa"; WITHIN=1 in_a peer "$main/crossed-a.yaml" 25 || true ) & pa=$!
  ( tmp="$main/pb"; WITHIN=1 in_b peer "$main/secondary.yaml" 25 || true ) & pb=$!
  wait "$pa" "$pb"
  [ -s "$main/pa/calls" ] && [ -s "$main/pb/calls" ] || fail "D23 round $round: a Job made no call: $(cat "$main/pa/out" "$main/pb/out")"
  ! grep -q '^DELETE' "$main/pa/calls" "$main/pb/calls" || fail "D23 round $round: a zone is removed"
  for z in t1.sov.test. sov.test.; do
    now="$(cut -d' ' -f1,2 "$za/$z") $(cut -d' ' -f1,2 "$zb/$z")"
    case "$now" in
      "Slave ofa Slave ofb"|"Slave ofb Slave ofb"|"Slave ofa Slave ofa") ;;
      *) fail "D23 round $round, both at once, $z: $now" ;;
    esac
  done
done
# The values agree again: region a writes, and region b ends with its content.
in_a old Slave ofa; in_b old Native ofb
reply2
in_a peer "$tmp/writer.yaml" 25 || fail "D23 the writer after crossed values: $(tail -5 "$tmp/out")"
in_b peer "$tmp/secondary.yaml" 25 || fail "D23 the copy after crossed values: $(tail -5 "$tmp/out")"
[ "$(in_a state)" = "$(both "Master ofa clean open")" ] && [ "$(in_b state)" = "$(both "Slave ofa clean closed")" ] \
  || fail "D23 after the values agree: region a $(in_a state), region b $(in_b state)"
pass "D23 crossed values: both regions take the other for the writer, neither removes a zone or stands without records, and the pair recovers"

# D24: the keys. The secrets the store entries want, and what the server holds.
unset ZONES_DIR PEER_DIR
reply2
wanted="hmac-sha256 $tk hmac-sha256 $ck "
stored() { cat "$tmp/keys/zone-transfer." "$tmp/keys/acme-challenge." | tr '\n' ' '; }
writes() { grep -v '^GET ' "$tmp/calls" | grep '/tsigkeys' | cut -d' ' -f1,2 | sed "s#$api/##" | tr '\n' ',' || true; }
quiet() { ! grep -qF -e "$tk" -e "$ck" -e b2xkZXI= "$tmp/out" || fail "D24 $1: the Job prints a secret"
  ! grep -qF -e "$tk" -e "$ck" "$tmp/calls.args" || fail "D24 $1: a key is an argument of curl"
  ! grep -q 'X-API-Key.*/tsigkeys' "$tmp/calls.args" || fail "D24 $1: the API key of a call about a key is an argument of curl"; }
new="POST tsigkeys,"
for role in writer secondary; do
  peer "$tmp/$role.yaml" 25 || fail "D24 $role, no key yet: the Job does not end: $(tail -3 "$tmp/out")"
  [ "$(stored)" = "$wanted" ] && [ "$(writes)" = "$new$new" ] || fail "D24 $role, no key yet: $(writes)"
  quiet "$role, no key yet"
  # The same Job again: its keys stand.
  KEEP_KEYS=1 peer "$tmp/$role.yaml" 25 || fail "D24 $role, the keys stand: the Job does not end: $(tail -3 "$tmp/out")"
  [ "$(stored)" = "$wanted" ] && [ -z "$(writes)" ] || fail "D24 $role, the keys stand: $(writes)"
  quiet "$role, the keys stand"
  # Another secret, and the wanted secret under another algorithm.
  echo "hmac-sha256 b2xkZXI=" > "$tmp/keys/zone-transfer."
  echo "hmac-md5 $ck" > "$tmp/keys/acme-challenge."
  KEEP_KEYS=1 peer "$tmp/$role.yaml" 25 || fail "D24 $role, other keys stand: the Job does not end: $(tail -3 "$tmp/out")"
  [ "$(stored)" = "$wanted" ] && [ "$(writes)" = "DELETE tsigkeys/zone-transfer.,${new}DELETE tsigkeys/acme-challenge.,$new" ] \
    || fail "D24 $role, other keys stand: $(writes)"
  quiet "$role, other keys stand"
done
# A later step fails: the pass is done again and the keys are not written again.
rc=0; KIND=Native peer "$tmp/secondary.yaml" 4 || rc=$?
[ "$rc" = 124 ] && [ "$(grep -c "^GET $api/tsigkeys/zone-transfer" "$tmp/calls")" -gt 2 ] && [ "$(writes)" = "$new$new" ] \
  || fail "D24 a pass that a later step fails: exit $rc, $(writes)"
pass "D24 the keys: absent is created, the wanted one is left alone, another one is replaced; the Job ends in both regions, repeats no write, prints no secret and gives curl none as an argument"
