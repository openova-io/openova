#!/usr/bin/env bash
# bp-stalwart-sovereign: the sending identity of the notification service
# (ADR-0044 N12, templates/notify-identity.yaml).
#
#   D1  off by default: no object of the chart names the identity, and an empty
#       domain or enabled=false renders the same bytes as the values without the
#       block; relay mode renders nothing.
#   D2  on: notify.json holds the domain, the mail host, SPF that ends in -all,
#       DMARC reject with strict alignment, two selectors; no private key and no
#       login is rendered.
#   D3  on: the Job has the OpenBao token (audience openbao), the listener's CA and
#       the address of the listener stage; the egress to OpenBao is open.
#   D4  values that cannot work are refused at render time.
#   D9  on: a delivery report of a notice goes to the notification service before
#       every other rule, other mail keeps the server's own rules, the reports
#       have a queue apart from the notices, and the mail server's own policy,
#       not the setup Job's, lets them out to that one port.
#   D5  a first run makes the domain, both DKIM signatures and a user that may
#       only send, stores the login in OpenBao and the public keys in the ConfigMap.
#   D6  a second run changes no login; without the note, or without the user, it
#       makes a new one, also when a run in between was refused by OpenBao.
#   D7  each refusal of the server, of OpenBao or of the API ends the run with
#       exit 1, and nothing is noted as stored.
#   D8  the Job prints no password and no token and leaves no file behind.
#   D9  two runs that meet never leave a noted login that OpenBao does not hold:
#       the one whose version of the ConfigMap is not the newest is refused, ends
#       with exit 1 and leaves no note; the next run stores one login anew.
#
# The servers are stand-ins: that the real mail server answers in this form is
# proven on a Sovereign, not here.
#
# Needs helm, jq and yq. Usage: notify-domain.sh [chart dir]
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
chart="$(cd "${1:-$here/..}" && pwd)"
helm="${HELM_BIN:-helm}"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
fail=0
bad() { echo "FAIL $1: $2"; fail=1; }

cp -r "$chart" "$work/chart"
rm -rf "$work/chart/charts"
awk '/^dependencies:/{skip=1;next} skip&&/^[^ #-]/{skip=0} !skip' "$chart/Chart.yaml" > "$work/chart/Chart.yaml"
# The login and the admin password are random at each render without a cluster.
render() { # <out file> [helm arguments]
  local out="$1"; shift
  "$helm" template s "$work/chart" --namespace platform --skip-tests \
    --set global.sovereignFQDN=sov.example.org "$@" > "$out" 2> "$out.err"
}
same() { sed -E 's/^( +[A-Za-z_-]*([Pp]ass(word)?|PASSWORD|secret)[A-Za-z_-]*:).*/\1 X/; s/(-setup-)[0-9a-f]{10}/\1H/; s/(checksum[^:]*:).*/\1 X/' "$1"; }
on=(--set notifyDomain.domain=notify.example.org)

# D1
render "$work/off" || { cat "$work/off.err"; exit 1; }
if grep -q -i -e notify -e 'openbao' "$work/off"; then bad D1 "the default render names the notify domain or OpenBao"; fi
render "$work/off2" --set notifyDomain=null
render "$work/off3" "${on[@]}" --set notifyDomain.enabled=false --set global.openbaoListenerStage=tls
for f in off2 off3; do
  if ! diff <(same "$work/off") <(same "$work/$f") > "$work/diff"; then bad D1 "$f differs from the default render"; head -20 "$work/diff"; fi
done
render "$work/relay" "${on[@]}" --set mailMode=relay
if grep -q '^kind:' "$work/relay"; then bad D1 "relay mode renders an object"; fi

# D2
render "$work/on" "${on[@]}" || { cat "$work/on.err"; exit 1; }
awk '/^  notify.json: \|$/{f=1;next} f&&/^    /{print;next} f{exit}' "$work/on" > "$work/notify.json"
cat > "$work/want.json" <<'EOF'
{"dmarc":"v=DMARC1; p=reject; adkim=s; aspf=s; rua=mailto:reports@example.org","domain":"notify.example.org","mailHost":"mail.sov.example.org","mxPriority":10,"selectors":["a","b"],"spf":"v=spf1 a:mail.sov.example.org -all"}
EOF
norm() { jq -S -c . "$1"; }
render "$work/rua" "${on[@]}" --set notifyDomain.dmarcRua=reports@example.org
awk '/^  notify.json: \|$/{f=1;next} f&&/^    /{print;next} f{exit}' "$work/rua" > "$work/rua.json"
if ! diff <(norm "$work/want.json") <(norm "$work/rua.json"); then bad D2 "notify.json is not the one the record set is made from"; fi
if ! grep -q 'rua=mailto:[^"]*@' "$work/notify.json"; then bad D2 "DMARC has no report address by default"; fi
render "$work/ips" "${on[@]}" --set 'notifyDomain.sendingAddresses={192.0.2.7,2001:db8::7}'
if ! grep -q -F '"v=spf1 ip4:192.0.2.7 ip6:2001:db8::7 -all"' "$work/ips"; then bad D2 "SPF does not name the sending addresses"; fi
if grep -q -e 'PRIVATE KEY' -e 'NOTIFY_LOGIN: ' -e 'notify-dkim.json: ' "$work/on"; then bad D2 "a key, a login or the Job's own data key is rendered"; fi

# D3
for want in 'audience: openbao' 'mountPath: /etc/openbao-listener-ca' 'kubernetes.io/metadata.name: openbao' \
  'value: "producer-notification-mail-login"' 'value: "mounted/data/notification/sa/notification/mail-login/e1"' 'value: "https://openbao.openbao.svc.'; do
  if ! grep -q -F "$want" "$work/on"; then bad D3 "the render has no line with $want"; fi
done
render "$work/plain" "${on[@]}" --set global.openbaoListenerStage=both-clients-plain
if ! grep -A1 'name: NOTIFY_STORE_ADDRESS' "$work/plain" | grep '"http://openbao\.' >/dev/null; then bad D3 "the plain stage does not give the plain address"; fi

# D4
refused() { if render "$work/refused" "$@"; then bad D4 "accepted: $*"; fi; }
refused --set notifyDomain.domain=sov.example.org
refused --set 'notifyDomain.domain=Notify example'
refused "${on[@]}" --set 'notifyDomain.selectors={a}'
refused "${on[@]}" --set 'notifyDomain.selectors={a,a}'
refused "${on[@]}" --set 'notifyDomain.user=a@b'
refused "${on[@]}" --set dnsRecords.enabled=false
refused "${on[@]}" --set global.openbaoListenerStage=none

# D9
awk '/^    \[queue.strategy\]$/{f=1} f&&/^    #/{exit} f{print}' "$work/on" > "$work/strategy"
report="is_empty(sender) && rcpt_domain == 'notify.example.org'"
if [ "$(grep -c -F "{ if = \"$report\", then = \"'notice-reports'\" }," "$work/strategy")" != 2 ]; then bad D9 "a delivery report has no route or no schedule of its own"; fi
for list in route schedule; do
  if ! grep -A1 "^    $list = \[" "$work/strategy" | grep -F "$report" >/dev/null; then bad D9 "$list: the rule for the delivery reports is not the first one"; fi
done
for want in "is_local_domain('*', rcpt_domain)\", then = \"'local'\"" "else = \"'mx'\"" "source == 'dsn'\", then = \"'dsn'\"" \
  "source == 'report'\", then = \"'report'\"" "else = \"'remote'\"" "sender_domain == 'notify.example.org'\", then = \"'notices'\""; do
  if ! grep -q -F "$want" "$work/strategy"; then bad D9 "no rule with $want"; fi
done
for want in 'address = "notification.notification.svc.cluster.local"' 'port = 2525' 'notify = ["3m", "1d"]'; do
  if ! grep -q -F "$want" "$work/on"; then bad D9 "the render has no line with $want"; fi
done
queue_of() { awk -v head="    [queue.schedule.$1]" '$0==head{f=1;next} f&&/^    \[/{f=0} f&&/queue-name/{print $3}' "$work/on"; }
for pair in notices:notices notice-reports:reports; do
  if [ "$(queue_of "${pair%%:*}")" != "\"${pair#*:}\"" ]; then bad D9 "the schedule ${pair%%:*} is not on the queue ${pair#*:}"; fi
  if ! grep -q -F "[queue.virtual.${pair#*:}]" "$work/on"; then bad D9 "the queue ${pair#*:} does not exist"; fi
done
# One line for each rule out to 2525: the chosen pods, the namespace, the ports.
yq -o=json -I=0 'select(.kind == "NetworkPolicy")' "$work/on" > "$work/policies"
out="$(jq -r '.spec.podSelector.matchLabels as $pods | .spec.egress[] | select(any(.ports[]; .port == 2525))
  | [$pods["app.kubernetes.io/component"] // "-", $pods["catalyst.openova.io/job"] // "-", (.to | tojson), (.ports | tojson)] | join(" ")' "$work/policies")"
want='mail-server - [{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"notification"}}}] [{"protocol":"TCP","port":2525}]'
if [ "$out" != "$want" ]; then bad D9 "the way out to 2525 is not the mail server's alone: ${out:-none}"; fi
if grep -q -e 'queue.strategy' -e 2525 "$work/off"; then bad D9 "the default render changes the mail queue"; fi

# The Job's script against stand-ins.
w="$work/run"
mkdir -p "$w/bin" "$w/sa" "$w/store" "$w/ca"
printf 'standin-token' > "$w/sa/token"; : > "$w/sa/ca.crt"
printf 'standin-jwt' > "$w/store/token"; : > "$w/ca/ca.crt"
printf '#!/bin/sh\nexit 0\n' > "$w/bin/sleep"
cat > "$w/bin/curl" <<'FAKE_CURL'
#!/usr/bin/env bash
# Stand-in for curl. State and answers are files under $FAKE:
#   refuse       one line, "<method> <path>": that call is refused
#   user         the send-only user exists (holds the last body written)
#   note         the login is noted on the ConfigMap
#   no-dkim      the record list holds one selector only
#   version      the version of the ConfigMap; every write makes a new one
#   race         "claim" or "note": another run writes just before that write
# It keeps the login body in "stored", the ConfigMap's DKIM patch in "dkim" and
# each call as a line of "calls".
method=GET; url=""; w=0; data=""; out=""; token=0
while [ $# -gt 0 ]; do
  case "$1" in
    -X) method="$2"; shift ;;
    -d) data="$2"; shift ;;
    -w) w=1; shift ;;
    -o) out="$2"; shift ;;
    -H) if [ "$2" = "@$TMPD/notify-header" ] && [ "$(cat "$TMPD/notify-header")" = "X-Vault-Token: standin-client-token" ]; then token=1; fi; shift ;;
    -K) cat > /dev/null; shift ;;
    -m|-u|--cacert) shift ;;
    http*) url="$1" ;;
  esac
  shift
done
call="$method /${url#*://*/}"
echo "$call" >> "$FAKE/calls"
body() { cat "${data#@}"; }
answer() { if [ -n "$out" ] && [ "$out" != /dev/null ]; then printf '%s' "$1" > "$out"; fi; }
version="$(cat "$FAKE/version" 2>/dev/null || echo 1)"
race="$(cat "$FAKE/race" 2>/dev/null || true)"
code=200
if [ "$call" = "$(cat "$FAKE/refuse" 2>/dev/null)" ]; then
  case "$call" in
    *" /api/v1/"*|*" /v1/"*) code=403; answer '{"errors":["permission denied"]}' ;;
    *) answer '{"error":"unsupported","details":"stand-in"}' ;;
  esac
else
  case "$call" in
    "POST /api/principal")
      if body | grep -q '"name":"no-reply"'; then body > "$FAKE/user"; fi; answer '{"data":3}' ;;
    "GET /api/principal/no-reply")
      if [ -e "$FAKE/user" ]; then answer '{"data":{"id":3,"name":"no-reply"}}'; else answer '{"error":"notFound","item":"no-reply"}'; fi ;;
    "PATCH /api/principal/no-reply") body > "$FAKE/user"; answer '{"data":null}' ;;
    "GET /api/principal/"*) answer '{"data":{"id":2,"emails":["noreply@sov.example.org","postmaster@sov.example.org","abuse@sov.example.org"]}}' ;;
    "PATCH /api/principal/"*) answer '{"data":null}' ;;
    "POST /api/dkim")
      if grep -q -F "$(body)" "$FAKE/signatures" 2>/dev/null; then answer '{"error":"fieldAlreadyExists","field":"id"}'
      else body >> "$FAKE/signatures"; echo >> "$FAKE/signatures"; answer '{"data":null}'; fi ;;
    "GET /api/reload") answer '{"data":{"warnings":{},"errors":{}}}' ;;
    "GET /api/dns/records/sov.example.org")
      answer '{"data":[{"type":"TXT","name":"a._domainkey.sov.example.org.","content":"v=DKIM1; k=rsa; h=sha256; p=U09W"},{"type":"TXT","name":"b._domainkey.sov.example.org.","content":"v=DKIM1; k=ed25519; h=sha256; p=U09F"}]}' ;;
    "GET /api/dns/records/notify.example.org")
      b='{"type":"TXT","name":"b._domainkey.notify.example.org.","content":"v=DKIM1; k=ed25519; h=sha256; p=c3RhbmRpbg=="},'
      if [ -e "$FAKE/no-dkim" ]; then b=""; fi
      answer '{"data":[{"type":"MX","name":"notify.example.org.","content":"10 x."},{"type":"TXT","name":"a._domainkey.notify.example.org.","content":"v=DKIM1; k=rsa; h=sha256; p=QUJD+/D="},'"$b"'{"type":"TXT","name":"notify.example.org.","content":"v=spf1 mx ra=postmaster -all"}]}' ;;
    "GET /api/v1/namespaces/platform/configmaps/"*)
      n=""; if [ -e "$FAKE/note" ]; then n=',"catalyst.openova.io/notify-login":"no-reply@notify.example.org"'; fi
      answer '{"kind":"ConfigMap","metadata":{"annotations":{"helm.sh/resource-policy":"keep"'"$n"'},"resourceVersion":"'"$version"'"}}' ;;
    "PATCH /api/v1/namespaces/platform/configmaps/"*)
      case "$race $(body)" in
        'claim '*'"catalyst.openova.io/notify-login":null'*) version=$((version + 1)); rm "$FAKE/race" ;;
        'note '*'notify-login":"no-reply@notify.example.org"'*) version=$((version + 1)); : > "$FAKE/note"; rm "$FAKE/race" ;;
      esac
      at="$(body | sed -n 's/.*"resourceVersion":"\([^"]*\)".*/\1/p')"
      if [ -n "$at" ] && [ "$at" != "$version" ]; then
        echo "$version" > "$FAKE/version"; code=409; answer '{"reason":"Conflict"}'; printf '%s' "$code"; exit 0
      fi
      version=$((version + 1)); echo "$version" > "$FAKE/version"
      answer '{"kind":"ConfigMap","metadata":{"resourceVersion":"'"$version"'"}}'
      if body | grep -q notify-dkim; then body > "$FAKE/dkim"; elif body | grep -q 'notify-login":"no-reply@notify.example.org"'; then : > "$FAKE/note"
      elif body | grep -q -F '"catalyst.openova.io/notify-login":null'; then rm -f "$FAKE/note"; fi ;;
    "POST /v1/auth/kubernetes/login")
      if body | grep -q -F '{"role":"producer-notification-mail-login","jwt":"standin-jwt"}'; then answer '{"auth":{"client_token":"standin-client-token","policies":[]}}'
      else code=403; answer '{"errors":["denied"]}'; fi ;;
    "POST /v1/mounted/data/notification/sa/notification/mail-login/e1")
      if [ "$token" = 1 ]; then body > "$FAKE/stored"; else code=403; fi ;;
    "GET /api/settings/group?prefix=signature&"*)
      answer '{"data":{"total":2,"items":[{"_id":"rsa-sov.example.org","selector":"a"},{"_id":"ed25519-sov.example.org","selector":"b"}]}}' ;;
    "POST /api/settings") answer '{"data":null}' ;;
    "GET /healthz/ready"|"GET /api/settings/group"*) answer '{"public-key":"QUJD"}' ;;
    *) code=500; answer '{"error":"other"}' ;;
  esac
fi
if [ "$w" = 1 ]; then printf '%s' "$code"; fi
FAKE_CURL
chmod +x "$w/bin/curl" "$w/bin/sleep"
# The DNS records of the Sovereign's own domain are the matter of setup-job.sh.
render "$work/job" "${on[@]}" --set dns.publish.enabled=false --set sovereignSMTPCredentialsMirror.enabled=false --set corednsPin.enabled=false --set conformanceMailbox.user=
awk '/^kind: Job$/{j=1} j&&/^            - \|$/{s=1;next} s&&/^---/{exit} s{sub(/^              /,""); print}' "$work/job" \
  | sed "s#/tmp/#$w/tmp/#g; s#/var/run/secrets/kubernetes.io/serviceaccount#$w/sa#g; s#/var/run/secrets/openbao#$w/store#g; s#/etc/openbao-listener-ca#$w/ca#g" > "$w/script.sh"
# The Job's own environment: every plain value the render gives it.
awk '/^kind: Job$/{j=1} j&&/^---/{exit} j&&/^ +- name: /{n=$3;next} j&&n!=""&&/^ +value: /{sub(/^ +value: /,""); gsub(/"/,""); print n "=" $0} {n=""}' "$work/job" > "$w/env"
mapfile -t jobenv < "$w/env"

run() { # prints the exit code
  local rc=0
  rm -rf "$w/tmp"; mkdir -p "$w/tmp" "$w/fake"; rm -f "$w/fake/calls"
  env -i PATH="$w/bin:$PATH" FAKE="$w/fake" TMPD="$w/tmp" ADMIN_PASSWORD=standin-admin-pw SUBMISSION_PASSWORD=standin-submission-pw \
    "${jobenv[@]}" sh -ec "$(cat "$w/script.sh")" > "$w/out" 2>&1 || rc=$?
  # D8 at every run. The login itself is never shown, also not by this test.
  local login=""
  login="$(sed -n 's/.*"secrets":\["\([^"]*\)".*/\1/p; s/.*"secrets","value":\["\([^"]*\)".*/\1/p' "$w/fake/user" 2>/dev/null | awk 'NR == 1')"
  if { [ -n "$login" ] && grep -q -F "$login" "$w/out" "$w/fake/calls"; } || grep -q -e standin- "$w/out"; then echo leak > "$w/leak"; fi
  if [ -n "$(ls -A "$w/tmp")" ]; then ls -A "$w/tmp" > "$w/leak"; fi
  echo "$rc"
}
login_of() { sed -n 's/.*"secrets":\["\([^"]*\)".*/\1/p; s/.*"secrets","value":\["\([^"]*\)".*/\1/p' "$w/fake/user" | awk 'NR == 1'; }
stored_is_login() { [ -n "$(login_of)" ] && [ "$(cat "$w/fake/stored" 2>/dev/null)" = "{\"data\":{\"username\":\"no-reply\",\"password\":\"$(login_of)\"}}" ]; }
show() { grep -v -i -e secret "$w/out" | tail -5; }

# D5
if [ "$(run)" != 0 ]; then bad D5 "a first run fails"; show; fi
if [ "$(grep -F '"domain":"notify.example.org"' "$w/fake/signatures" 2>/dev/null | sort | tr -d '\n')" != '{"id":"ed25519-notify.example.org","algorithm":"Ed25519","domain":"notify.example.org","selector":"b"}{"id":"rsa-notify.example.org","algorithm":"Rsa","domain":"notify.example.org","selector":"a"}' ]; then bad D5 "not exactly the two DKIM signatures are asked for"; fi
if ! grep -q -F '"emails":["no-reply@notify.example.org","@notify.example.org"],"roles":[],"enabledPermissions":["authenticate","email-send"],"disabledPermissions":[' "$w/fake/user" \
  || ! grep -q -F '"imap-authenticate"' "$w/fake/user"; then bad D5 "the user is not a send-only one of this domain"; fi
if [ "$(login_of | tr -d '\n' | wc -c)" != 32 ] || ! stored_is_login; then bad D5 "OpenBao does not hold the user's login"; fi
if [ ! -e "$w/fake/note" ]; then bad D5 "the stored login is not noted"; fi
want='{"domain":"notify.example.org","records":[{"selector":"a","value":"v=DKIM1; k=rsa; h=sha256; p=QUJD+/D="},{"selector":"b","value":"v=DKIM1; k=ed25519; h=sha256; p=c3RhbmRpbg=="}]}'
if ! jq -e --argjson want "$want" '(.data["notify-dkim.json"] | fromjson) == $want' "$w/fake/dkim" > /dev/null; then bad D5 "notify-dkim.json is not the one the record set is made from"; fi

# D6
first="$(cksum < "$w/fake/stored" 2>/dev/null || true)"
if [ "$(run)" != 0 ] || [ "$(cksum < "$w/fake/stored")" != "$first" ] || grep -q -e ' /v1/' -e '^PATCH /api/principal/no-reply' "$w/fake/calls"; then bad D6 "a second run fails or touches the login"; show; fi
rm -f "$w/fake/note"
if [ "$(run)" != 0 ] || [ "$(cksum < "$w/fake/stored")" = "$first" ] || ! stored_is_login; then bad D6 "without the note no new login is stored"; show; fi
first="$(cksum < "$w/fake/stored")"; rm -f "$w/fake/user"
if [ "$(run)" != 0 ] || [ "$(cksum < "$w/fake/stored")" = "$first" ] || ! stored_is_login; then bad D6 "a lost user is not made again with a stored login"; show; fi
# The user is lost with its note present, and OpenBao refuses the new login.
rm -f "$w/fake/user"; printf 'POST /v1/mounted/data/notification/sa/notification/mail-login/e1' > "$w/fake/refuse"
if [ "$(run)" != 1 ] || [ -e "$w/fake/note" ]; then bad D6 "the note of a lost user outlives a refused login"; show; fi
rm -f "$w/fake/refuse"
if [ "$(run)" != 0 ] || [ ! -e "$w/fake/note" ] || ! stored_is_login; then bad D6 "after that refusal the next run stores no login"; show; fi

# D7
cm="/api/v1/namespaces/platform/configmaps/$(sed -n 's/^DNS_RECORDS_CONFIGMAP=//p' "$w/env")"
while IFS= read -r call; do
  rm -rf "$w/fake"; mkdir -p "$w/fake"
  printf '%s' "$call" > "$w/fake/refuse"
  rc="$(run)"
  if [ "$rc" != 1 ] || [ -e "$w/fake/note" ]; then bad D7 "refused $call: exit $rc, or the login is noted"; show; fi
  if ! grep -q -F "$call" "$w/fake/calls"; then bad D7 "the Job never makes the call $call"; fi
  rm -f "$w/fake/refuse"
  if [ "$(run)" != 0 ] || [ ! -e "$w/fake/note" ] || ! stored_is_login; then bad D7 "after a refused $call the next run does not finish"; show; fi
done <<EOF
POST /api/dkim
GET /api/reload
GET /api/dns/records/notify.example.org
GET $cm
PATCH $cm
GET /api/principal/no-reply
POST /v1/auth/kubernetes/login
POST /v1/mounted/data/notification/sa/notification/mail-login/e1
EOF
rm -rf "$w/fake"; mkdir -p "$w/fake"; : > "$w/fake/no-dkim"
if [ "$(run)" = 0 ] || [ -e "$w/fake/dkim" ]; then bad D7 "a record list without the second key is accepted"; fi

# D9
rm -rf "$w/fake"; mkdir -p "$w/fake"; echo claim > "$w/fake/race"
if [ "$(run)" != 1 ] || [ -e "$w/fake/stored" ] || [ -e "$w/fake/user" ] || ! grep -q 'another run makes it' "$w/out"; then bad D9 "a run that lost the claim makes a login"; show; fi
if [ "$(run)" != 0 ] || [ ! -e "$w/fake/note" ] || ! stored_is_login; then bad D9 "after a lost claim the next run does not finish"; show; fi
rm -rf "$w/fake"; mkdir -p "$w/fake"; echo note > "$w/fake/race"
if [ "$(run)" != 1 ] || [ -e "$w/fake/note" ]; then bad D9 "a run that another one overtook leaves a note"; show; fi
if [ "$(run)" != 0 ] || [ ! -e "$w/fake/note" ] || ! stored_is_login; then bad D9 "after two runs that met the next one does not finish"; show; fi

# D8
if [ -e "$w/leak" ]; then bad D8 "a password or a token is printed, or a file is left ($(tr '\n' ' ' < "$w/leak"))"; fi

if [ "$fail" != 0 ]; then exit 1; fi
echo "PASS: the notify domain is off by default; on, it makes one domain, two DKIM keys and a user that may only send"
