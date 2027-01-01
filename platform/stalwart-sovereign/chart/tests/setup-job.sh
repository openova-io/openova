#!/usr/bin/env bash
# setup-job.sh - the setup Job of bp-stalwart-sovereign is bounded, is not a hook, can reach
# the admin API, can run again, and takes no other party's password; and that the chart can
# deliver sign-in mail: the certificate of mail.<fqdn>, the name inside the cluster, admission.
#
# Usage: bash setup-job.sh [<chart dir>]   check the chart (default: the chart this file is in)
#        bash setup-job.sh --self-test      show that every rule below can fail
#
# The chart is rendered with helm from a copy whose Chart.yaml has no dependencies block, so
# no chart repository is needed. Rules R9 to R12 and R24 to R27 run the Job's script,
# taken from the render, under sh against a stand-in for curl that this file writes into a
# temporary folder; the others read the render. No network and no cluster is used.
#   R1  No rendered object is a Helm hook: Helm always waits for a hook, and a hook Job that
#       does not finish holds the release and the bootstrap kit.
#   R2  Exactly one Job, named <fullname>-setup-<10 hex>: the suffix is a checksum of its pod
#       template and its bounds, so a change of them gets a new Job and an unchanged one is
#       left alone. Changing the script changes the name. And one CronJob, <fullname>-setup,
#       with the same pod template on a schedule: a green Job never runs a second time. Its
#       Jobs carry the label by which the policy flux-managed admits them.
#   R3  The Job is bounded: activeDeadlineSeconds and backoffLimit are set.
#   R4  The mirror Secret carries every key its readers use (smtp-*, user, password, SMTP_*)
#       and the reflector annotations, with the default reflection namespace chargeback.
#   R5  The mirror is written only after the principal is confirmed.
#   R6  The submission password is read from the chart's own submission Secret or generated;
#       the helper never reads the mirror Secret, which may hold another server's password.
#   R7  The NetworkPolicy <fullname>-setup, which selects the Job's pod, lets it reach the admin
#       API: an egress rule to the server's pods on TCP 8080. The server's policy selects only
#       the server's pods, so the Job's pod has none of its ways out.
#   R8  With sovereignSMTPCredentialsMirror.enabled=false nothing is rendered into the mirror
#       namespace and the Job is told not to write the mirror.
#   R9  First run: the domain is created, the principal is created when the server says
#       notFound (with HTTP 200, as release v0.15.5 answers), then confirmed, then
#       mail.<fqdn> is pinned to the mail Service's cluster address in the CoreDNS extension
#       ConfigMap, then the mirror is created with the values of the submission Secret;
#       exit 0; no password is printed and no request file is left.
#   R10 Second run: the domain is found, the principal's secret is set, the pin is patched
#       and the mirror is replaced (PUT) by the same body as in the first run; exit 0.
#       Running again leaves the same result.
#   R11 A refused principal read or write, a principal that is not confirmed, a refused
#       mirror write, a domain refused in the body of an HTTP 200 answer, or a refused pin
#       write ends the run with exit 1; only in the mirror case is a mirror write tried.
#   R12 When the server is never ready, the run gives up after at most 60 tries with exit 1
#       and calls nothing else.
#   R13 The chart's Services select only the server's pods: the Job's pod is never an endpoint.
#   R14 The Job's container has CPU and memory requests and limits (admission requires them
#       after the hand-over).
#   R15 The Job's image is curl pinned by digest, not the server's image; global.imageRegistry
#       replaces the registry of both images.
#   R16 With certificate.issuerName the chart asks for the certificate of mail.<fqdn> from
#       that issuer, the server presents it, the pod mounts it and reloader restarts the pod
#       on renewal; without an issuer none of it is rendered.
#   R17 The server's file declares the administrator from ADMIN_PASSWORD and no one-argument
#       is_local_domain, which the server cannot parse.
#   R18 With mailMode relay or none no object is rendered.
#   R19 The Job may write only the ConfigMap coredns-custom in kube-system; with the pin
#       switched off nothing is rendered there and the Job is told.
#   R20 A ClusterIP mail Service carries no externalTrafficPolicy and no node port.
#   R21 No env entry of the Job with a plain value has a name that the admission policy
#       secret-not-in-env reads as a secret (PASSWORD, TOKEN, KEY, SECRET).
#   R22 The Job outlasts a first boot, on a Sovereign of one region and of a pair (whose follower
#       suspends the release in the kit; the chart has no region value): the deadline is at least
#       7 days, the retries of 300 s each do not end before it, and a changed bound changes the name.
#   R23 Without notifyDomain.domain the Job has no notify step, no way to OpenBao, and no volume.
#   R24 The Job makes the RSA and the Ed25519 key of the Sovereign's domain before it reads them;
#       a refused key, a refused reload or a key the server does not list ends the run with exit 1.
#   R25 A second run keeps the keys. After a lost mail volume a run makes new ones and stores them,
#       under selectors that never had another key.
#   R26 postmaster and abuse are addresses of the submission account, confirmed by a read.
#   R27 Both public keys, as the server lists them, are stored in the records ConfigMap, where the
#       control-plane API reads them to publish them; exit 1 when they are not stored.
#   R28 No object of the chart knows a key, an address or a network path of the name server, and
#       none reads the network registry: the control-plane API publishes the records.
#   R29 records.json tells the control-plane API to publish the records only with dns.publish;
#       the domain is signed either way.
#   R31 The Job is not green while the control-plane API published nothing, waits for something
#       or published older records, and it prints the reason. The wait is bounded. Without
#       dns.publish there is no such step and no network path to that API.
#   R32 The Job's log names every record of another hand that the API replaced, one per line, also
#       while the API waits; without one it says nothing about it.
#   R33 A change of the key loses no mail: the new selectors are published beside the old ones,
#       the server signs at every moment with keys the name server answers with, and the old ones
#       get a last day seven days after the change. Keys made before a selector was part of a
#       signature's id stay in use.
#   R30 The Job has a ServiceAccount of its own, the one subject of every RoleBinding of the
#       chart; the server's pod runs under another one.
# Exit 0 when every rule holds, 1 when one fails.
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
helm="${HELM_BIN:-helm}"

render() { # <chart dir> <out file> [helm arguments]; without the test hook, which only `helm test`
  # runs and which tests/function-test-render.sh checks, so rule R1 reads the objects of an install
  local src="$1" out="$2" tmp rc=0
  shift 2
  tmp="$(mktemp -d)"
  cp -r "$src" "$tmp/chart"
  rm -rf "$tmp/chart/charts"
  awk '/^dependencies:/{skip=1;next} skip&&/^[^ #-]/{skip=0} !skip' "$src/Chart.yaml" > "$tmp/chart/Chart.yaml"
  "$helm" template stalwart-sovereign "$tmp/chart" --namespace stalwart-sovereign --skip-tests \
    --set global.sovereignFQDN=render-test.example.test "$@" > "$out" || rc=1
  rm -rf "$tmp"
  return "$rc"
}

job_name() { # <rendered file>
  awk '/^kind: Job$/{f=1;next} f&&/^  name: /{print $2;exit}' "$1"
}

write_fake_curl() { # <file>: a stand-in for curl that answers from files under $FAKE
  cat > "$1" <<'FAKE_CURL'
#!/usr/bin/env bash
# Stand-in for curl. It answers as the mail server release v0.15.5 does: HTTP 200 for
# almost every admin call, with the body {"data":...} for a success and
# {"error":"<name>",...} for a refusal. State and answers are files under $FAKE:
#   health-down        the server is not ready (exit 7)
#   domain             the Sovereign's domain is a principal
#   domain-refused     a domain create answers 200 with an error body
#   principal          the submission principal exists (holds the last body written)
#   principal-read     HTTP code for every read of the principal
#   principal-write    HTTP code for every write of the principal or the domain
#   principal-lost     a principal create answers {"data":2} and stores nothing
#   pin-cm             the CoreDNS extension ConfigMap exists (holds the last body written)
#   pin-write          HTTP code for every write of that ConfigMap
#   mirror             the mirror Secret exists (holds the last body written)
#   mirror-write       HTTP code for every write of the mirror
#   dkim-<id>, key-<id>  a DKIM signature: the body that asked for it, and its public key
#   dkim-refused, rule-refused, reload-refused, no-keys   no signature is made, ruled, loaded or listed
#   rule               the last body written to the server's settings
#   signing            the ids of the signatures the server signs the domain's mail with, once loaded
#   roles              the addresses added to the submission principal
#   role-refused, role-lost   an address is refused, or answered with a success and not kept
#   dkim-json          the last body written to the records ConfigMap that holds dkim.json
#   records-write      HTTP code for every write of a records ConfigMap
#   status             HTTP code and answer of the API's status route; absent = the API answers
#                      the first look at a new version as before, and publishes it by the next look
#   version, seen, observed  the version of the records ConfigMap (absent = 7), the one looked at, the published one
#   published          what the name server answers with: <selector> <value>, one line per key
#   history            the selectors of every publication, one line each
#   not-published      the server signed with a key the name server did not hold
# Every call is one line of $FAKE/calls: <method> <path>.
method=GET; url=""; w=0; f=0; data=""; out=""
while [ $# -gt 0 ]; do
  case "$1" in
    -X) method="$2"; shift ;;
    -d) data="$2"; shift ;;
    -w) w=1; shift ;;
    -o) out="$2"; shift ;;
    -K) cat > "$FAKE/login"; shift ;;
    -m|-u|-H|--cacert) shift ;;
    -fsS) f=1 ;;
    http*) url="$1" ;;
  esac
  shift
done
path="/${url#*://*/}"
echo "$method $path" >> "$FAKE/calls"
body() { if [ "${data#@}" != "$data" ]; then cat "${data#@}"; else printf '%s' "$data"; fi; }
answer() { if [ -n "$out" ] && [ "$out" != /dev/null ]; then printf '%s' "$1" > "$out"; elif [ -z "$out" ]; then printf '%s' "$1"; fi; }
rule_ids() { # the ids the server signs with: those of the rule, else of the release's own rule
  if [ -e "$FAKE/rule" ]; then jq -r '.[0].values[] | select(.[0] == "auth.dkim.sign.0.then") | .[1]' "$FAKE/rule" | tr -d "[]',"
  else echo "rsa-render-test.example.test ed25519-render-test.example.test"; fi
}
key_line() { # <id>: <selector> <value> of the signature
  local type=ed25519
  if grep -q '"algorithm":"Rsa"' "$FAKE/dkim-$1"; then type=rsa; fi
  echo "$(jq -r .selector "$FAKE/dkim-$1") v=DKIM1; k=$type; h=sha256; p=$(cat "$FAKE/key-$1")"
}
look_up() { # a receiver looks up every key the server signs with
  local id
  for id in $(cat "$FAKE/signing" 2>/dev/null); do
    if ! key_line "$id" | grep -q -s -x -F -f - "$FAKE/published"; then echo "$id" >> "$FAKE/not-published"; fi
  done
}
version() { cat "$FAKE/version" 2>/dev/null || echo 7; }
code=500
case "$method $path" in
  "GET /healthz/ready")
    if [ -e "$FAKE/health-down" ]; then exit 7; fi
    code=200 ;;
  "GET /api/principal/"*)
    if [ -e "$FAKE/principal-read" ]; then code="$(cat "$FAKE/principal-read")"; answer '{"error":"other"}'
    elif [ -e "$FAKE/principal" ]; then code=200; answer '{"data":{"id":2,"type":"individual","name":"noreply","emails":["noreply@render-test.example.test"'"$(cat "$FAKE/roles" 2>/dev/null)"']}}'
    else code=200; answer '{"error":"notFound","item":"noreply"}'; fi ;;
  "POST /api/principal")
    if [ -e "$FAKE/principal-write" ]; then code="$(cat "$FAKE/principal-write")"; answer '{"error":"other"}'
    elif body | grep -q '"type":"domain"'; then
      code=200
      if [ -e "$FAKE/domain-refused" ]; then answer '{"error":"other","details":"refused"}'
      elif [ -e "$FAKE/domain" ]; then answer '{"error":"fieldAlreadyExists","field":"name","value":"render-test.example.test"}'
      else : > "$FAKE/domain"; answer '{"data":1}'; fi
    elif [ ! -e "$FAKE/domain" ]; then code=200; answer '{"error":"notFound","item":"render-test.example.test"}'
    else code=200; answer '{"data":2}'; [ -e "$FAKE/principal-lost" ] || body > "$FAKE/principal"; fi ;;
  "PATCH /api/principal/"*)
    if [ -e "$FAKE/principal-write" ]; then code="$(cat "$FAKE/principal-write")"; answer '{"error":"other"}'
    elif body | grep -q '"action":"addItem","field":"emails"'; then
      code=200; value="$(body | sed 's/.*"value":\("[^"]*"\).*/\1/')"
      if [ -e "$FAKE/role-refused" ]; then answer '{"error":"other"}'
      else
        answer '{"data":null}'
        if [ ! -e "$FAKE/role-lost" ] && ! grep -q -s -F "$value" "$FAKE/roles"; then printf ',%s' "$value" >> "$FAKE/roles"; fi
      fi
    else code=200; answer '{"data":null}'; body > "$FAKE/principal"; fi ;;
  "POST /api/dkim")
    code=200; id="$(body | sed -n 's/^{"id":"\([^"]*\)".*/\1/p')"
    if [ -e "$FAKE/dkim-refused" ]; then answer '{"error":"unsupported","details":"refused"}'
    elif [ -e "$FAKE/dkim-$id" ]; then answer '{"error":"fieldAlreadyExists","field":"id","value":"'"$id"'"}'
    else
      body > "$FAKE/dkim-$id"
      n=43; case "$id" in rsa-*) n=385 ;; esac
      head -c 600 /dev/urandom | base64 -w0 | head -c "$n" > "$FAKE/key-$id"
      answer '{"data":null}'
    fi ;;
  "GET /api/reload")
    code=200
    if [ -e "$FAKE/reload-refused" ]; then answer '{"error":"other"}'
    else
      answer '{"data":{"warnings":{},"errors":{}}}'
      for id in $(rule_ids); do if [ -e "$FAKE/key-$id" ]; then echo "$id"; fi; done > "$FAKE/signing"
      look_up
    fi ;;
  "GET /api/settings/group?prefix=signature&suffix=selector&field=selector")
    code=200; list=""
    for k in "$FAKE"/dkim-*-render-test.example.test; do
      if [ -e "$k" ]; then list="$list$(jq -c '{selector, _id: .id}' "$k"),"; fi
    done
    answer "{\"data\":{\"total\":2,\"items\":[${list%,}]}}" ;;
  "POST /api/settings")
    code=200
    if [ -e "$FAKE/rule-refused" ]; then answer '{"error":"assertFailed"}'; else body > "$FAKE/rule"; answer '{"data":null}'; fi ;;
  "GET /api/dns/records/render-test.example.test")
    code=200; list='{"type":"MX","name":"render-test.example.test.","content":"10 mail.render-test.example.test."}'
    if [ ! -e "$FAKE/no-keys" ]; then
      for k in "$FAKE"/key-*; do
        if [ -e "$k" ]; then
          line="$(key_line "${k#"$FAKE/key-"}")"
          list="$list,{\"type\":\"TXT\",\"name\":\"${line%% *}._domainkey.render-test.example.test.\",\"content\":\"${line#* }\"}"
        fi
      done
    fi
    answer "{\"data\":[$list]}" ;;
  "GET /api/v1/namespaces/"*"/services/"*)
    code=200; answer '{"kind":"Service","spec":{"type":"ClusterIP","clusterIP": "10.43.0.25","ports":[]}}' ;;
  "PATCH /api/v1/namespaces/kube-system/configmaps/coredns-custom")
    if [ -e "$FAKE/pin-write" ]; then code="$(cat "$FAKE/pin-write")"
    elif [ -e "$FAKE/pin-cm" ]; then code=200; body > "$FAKE/pin-cm"
    else code=404; fi ;;
  "POST /api/v1/namespaces/kube-system/configmaps")
    if [ -e "$FAKE/pin-write" ]; then code="$(cat "$FAKE/pin-write")"
    elif [ -e "$FAKE/pin-cm" ]; then code=409
    else code=201; body > "$FAKE/pin-cm"; fi ;;
  "GET /api/v1/namespaces/"*"/secrets/"*)
    if [ -e "$FAKE/mirror" ]; then code=200; else code=404; fi ;;
  "POST /api/v1/namespaces/"*"/secrets")
    if [ -e "$FAKE/mirror-write" ]; then code="$(cat "$FAKE/mirror-write")"
    elif [ -e "$FAKE/mirror" ]; then code=409
    else code=201; body > "$FAKE/mirror"; fi ;;
  "PUT /api/v1/namespaces/"*"/secrets/"*)
    if [ -e "$FAKE/mirror-write" ]; then code="$(cat "$FAKE/mirror-write")"
    elif [ -e "$FAKE/mirror" ]; then code=200; body > "$FAKE/mirror"
    else code=404; fi ;;
  "GET /api/v1/namespaces/stalwart-sovereign/configmaps/dns-records")
    code=200; content='{}'
    if [ -e "$FAKE/dkim-json" ]; then content="$(sed 's/^{"data"://; s/}$//' "$FAKE/dkim-json")"; fi
    answer '{"kind":"ConfigMap","metadata":{"name":"dns-records","resourceVersion":"'"$(version)"'"},"data":'"$content"'}' ;;
  "GET /api/v1/internal/mail-domain/records-status")
    code=200
    if ! grep -q 'Bearer route-token"' "$FAKE/login"; then code=502; answer '{"error":"token-review-failed"}'
    elif [ -e "$FAKE/status" ]; then read -r code data < "$FAKE/status" || true; answer "$data"
    else
      if [ -e "$FAKE/dkim-json" ] && [ "$(cat "$FAKE/observed" 2>/dev/null)" != "$(version)" ] && [ "$(cat "$FAKE/seen" 2>/dev/null)" = "$(version)" ]; then
        jq -r '.data["dkim.json"] | fromjson | .records[] | select(.retire == null or .retire > now) | "\(.selector) \(.value)"' "$FAKE/dkim-json" > "$FAKE/published"
        cut -d ' ' -f 1 "$FAKE/published" | sort | tr '\n' ' ' >> "$FAKE/history"; echo >> "$FAKE/history"
        version > "$FAKE/observed"
        look_up
      fi
      version > "$FAKE/seen"
      if [ -e "$FAKE/observed" ]; then answer '{"dkim":"Published","state":"Published","observedResourceVersion":"'"$(cat "$FAKE/observed")"'"}'
      else answer '{}'; fi
    fi ;;
  "PATCH /api/v1/namespaces/"*"/configmaps/"*)
    if [ -e "$FAKE/records-write" ]; then code="$(cat "$FAKE/records-write")"
    else
      code=200
      if body | grep -q '"dkim.json"' && ! body | cmp -s - "$FAKE/dkim-json"; then
        if [ -e "$FAKE/dkim-json" ]; then echo "$(($(version) + 1))" > "$FAKE/version"; fi
        body > "$FAKE/dkim-json"
      fi
    fi ;;
esac
if [ "$w" = 1 ]; then printf '%s' "$code"; fi
if [ "$f" = 1 ] && [ "$code" -ge 400 ]; then exit 22; fi
exit 0
FAKE_CURL
  chmod +x "$1"
}

run_job() { # <work dir>: runs the Job's script once; prints its exit code; output in <work dir>/out
  local w="$1" rc=0
  rm -f "$w/fake/calls"
  mkdir -p "$w/tmp"
  ( cd "$w" && env -i PATH="$w/bin:$PATH" FAKE="$w/fake" \
      STALWART_URL="http://stalwart.test:8080" SOVEREIGN_FQDN="render-test.example.test" \
      MAIL_HOST="mail.render-test.example.test" SENDER_ADDRESS="noreply@render-test.example.test" \
      SUBMISSION_USER="noreply" RELEASE_NAMESPACE="stalwart-sovereign" DNS_RECORDS_CONFIGMAP="dns-records" \
      MAIL_SERVICE="stalwart-sovereign-bp-stalwart-sovereign-mail" PIN_ENABLED="true" PIN_NAMESPACE="kube-system" \
      PIN_CONFIGMAP="coredns-custom" PIN_ENTRY="stalwart-sovereign-mail-pin.server" \
      MIRROR_NAMESPACE="catalyst-system" MIRROR_NAME="sovereign-smtp-credentials" MIRROR_ENABLED="true" \
      DKIM_SELECTOR_RSA="${SEL_RSA:-a}" DKIM_SELECTOR_ED25519="${SEL_ED25519:-b}" RECORDS_ENABLED="true" \
      REFLECTION_NAMESPACES="chargeback" ADMIN_PASSWORD="standin-admin-pw" SUBMISSION_PASSWORD="standin-submission-pw" \
      sh -ec "$(cat "$w/script.sh")" ) > "$w/out" 2>&1 || rc=$?
  touch "$w/fake/calls"
  echo "$rc"
}

fresh() { # <work dir>: forget every state and answer of the stand-in
  rm -rf "$1/fake" "$1/tmp"
  mkdir -p "$1/fake" "$1/tmp"
}

mirror_writes() { # <work dir>: number of calls that write the mirror
  grep -c -E '^(POST|PUT|PATCH) /api/v1/namespaces/catalyst-system/secrets' "$1/fake/calls" || true
}

writes() { # <work dir>: the calls about the principals, the pin and the mirror, in order, each followed by a comma
  grep -E ' /api/principal| /api/v1/namespaces/kube-system/configmaps| /api/v1/namespaces/catalyst-system/secrets' "$1/fake/calls" | tr '\n' ',' || true
}

pin_ok() { # <work dir>: the pin the stand-in holds maps mail.<fqdn> to the Service's cluster address
  local p="$1/fake/pin-cm"
  [ -e "$p" ] && grep -q -F '"stalwart-sovereign-mail-pin.server":"mail.render-test.example.test {\n    hosts {\n        10.43.0.25 mail.render-test.example.test\n        fallthrough\n    }\n    forward . /etc/resolv.conf\n}\n"' "$p"
}

dkim_why() { # <work dir> [selector selector]: prints why the stored public keys in use are not the ones of the stand-in, or nothing
  local f="$1/fake" d=render-test.example.test rsa="${2:-a}" ed="${3:-b}"
  jq -e --arg d "$d" --arg a "$rsa" --arg b "$ed" \
      --arg rsa "$(cat "$f/key-rsa-$rsa-$d" 2>/dev/null)" --arg ed "$(cat "$f/key-ed25519-$ed-$d" 2>/dev/null)" '
      (.data["dkim.json"] | fromjson | .records |= map(select(.retire == null))) == {domain: $d, records: [
        {selector: $a, value: "v=DKIM1; k=rsa; h=sha256; p=\($rsa)"},
        {selector: $b, value: "v=DKIM1; k=ed25519; h=sha256; p=\($ed)"}]}
      and $rsa != "" and $ed != ""' "$f/dkim-json" >/dev/null 2>&1 \
    || echo "dkim.json cannot be read, or holds other records in use than the two keys of the server"
}

signs_with() { # <work dir>: the ids of the signatures the server signs with, in one line
  { cat "$1/fake/signing" 2>/dev/null || true; } | tr '\n' ' ' | sed 's/ $//'
}

behaviour() { # <rendered file>; prints one line per failed rule
  local out="$1" w fail=0 rc n first mirror="/api/v1/namespaces/catalyst-system/secrets"
  local cm="/api/v1/namespaces/kube-system/configmaps"
  w="$(mktemp -d)"
  mkdir -p "$w/bin" "$w/sa"
  write_fake_curl "$w/bin/curl"
  printf '#!/bin/sh\nexit 0\n' > "$w/bin/sleep"
  chmod +x "$w/bin/sleep"
  printf 'standin-token' > "$w/sa/token"
  mkdir -p "$w/route"
  printf 'route-token' > "$w/route/token"
  : > "$w/sa/ca.crt"
  awk '/^kind: Job$/{j=1} j&&/^            - \|$/{s=1;next} s&&/^---/{exit} s{sub(/^              /,""); print}' "$out" \
    | sed "s#/tmp/#$w/tmp/#g; s#/var/run/secrets/kubernetes.io/serviceaccount#$w/sa#g; s#/var/run/secrets/catalyst-api#$w/route#g" > "$w/script.sh"
  if ! grep -q '^set -eu$' "$w/script.sh"; then
    echo "FAIL R9: the Job's script cannot be read from the render"
    echo "FAIL R10: the Job's script cannot be read from the render"
    echo "FAIL R11: the Job's script cannot be read from the render"
    echo "FAIL R12: the Job's script cannot be read from the render"
    echo "FAIL R24: the Job's script cannot be read from the render, so R25 to R27 are not checked"
    rm -rf "$w"; return 1
  fi

  # R9: first run.
  local why=""
  fresh "$w"
  rc="$(run_job "$w")"
  first="$(cat "$w/fake/mirror" 2>/dev/null || true)"
  if [ "$rc" != "0" ]; then why="exit $rc"
  elif [ "$(writes "$w")" != "POST /api/principal,GET /api/principal/noreply,POST /api/principal,GET /api/principal/noreply,PATCH $cm/coredns-custom,POST $cm,GET $mirror/sovereign-smtp-credentials,POST $mirror,PATCH /api/principal/noreply,PATCH /api/principal/noreply,GET /api/principal/noreply," ]; then why="other calls, or another order: $(writes "$w")"
  elif ! pin_ok "$w"; then why="the pin is not mail.<fqdn> to the Service's cluster address: $(cat "$w/fake/pin-cm" 2>/dev/null || true)"
  elif grep -q -e 'standin-admin-pw' -e 'standin-submission-pw' "$w/out"; then why="a password is printed"
  elif [ -n "$(ls -A "$w/tmp")" ]; then why="a request file is left"
  else
    why="$(python3 - "$w/fake/principal" "$w/fake/mirror" <<'PY' || true
import base64, json, sys
def need(ok, what):
    if not ok:
        print(what)
        sys.exit(1)
try:
    principal = json.load(open(sys.argv[1]))
    mirror = json.load(open(sys.argv[2]))
    meta = mirror["metadata"]
    got = {k: base64.b64decode(v).decode() for k, v in mirror["data"].items()}
except Exception as e:
    need(False, "a request body is not what was expected: %s" % type(e).__name__)
need(principal.get("name") == "noreply" and principal.get("secrets") == ["standin-submission-pw"]
     and principal.get("emails") == ["noreply@render-test.example.test"], "the principal has another name, secret or address")
need((mirror.get("kind"), mirror.get("type"), meta.get("name"), meta.get("namespace"))
     == ("Secret", "Opaque", "sovereign-smtp-credentials", "catalyst-system"), "the mirror is not the Secret catalyst-system/sovereign-smtp-credentials")
pre = "reflector.v1.k8s.emberstack.com/"
need(meta.get("annotations") == {pre + "reflection-allowed": "true", pre + "reflection-allowed-namespaces": "chargeback",
                                 pre + "reflection-auto-enabled": "true", pre + "reflection-auto-namespaces": "chargeback"},
     "the mirror has other annotations than the four reflector annotations")
want = {"host": "mail.render-test.example.test", "port": "587", "from": "noreply@render-test.example.test",
        "user": "noreply", "pass": "standin-submission-pw"}
keys = {"smtp-" + k: v for k, v in want.items()}
keys.update({"SMTP_" + k.upper(): v for k, v in want.items()})
keys.update({"user": want["user"], "password": want["pass"]})
need(sorted(got) == sorted(keys), "the mirror has other keys: " + " ".join(sorted(got)))
need(got == keys, "a key of the mirror has another value: " + " ".join(sorted(k for k in keys if got[k] != keys[k])))
PY
)"
  fi
  if [ -n "$why" ]; then
    echo "FAIL R9: a first run does not create the principal, confirm it and then create the mirror with the right values ($why)"; fail=1
  fi

  # R10: second run, on the state the first run left.
  rc="$(run_job "$w")"
  if [ "$rc" != "0" ] || [ -z "$first" ] || [ "$(cat "$w/fake/mirror" 2>/dev/null || true)" != "$first" ] \
     || [ "$(writes "$w")" != "POST /api/principal,GET /api/principal/noreply,PATCH /api/principal/noreply,GET /api/principal/noreply,PATCH $cm/coredns-custom,GET $mirror/sovereign-smtp-credentials,PUT $mirror/sovereign-smtp-credentials,PATCH /api/principal/noreply,PATCH /api/principal/noreply,GET /api/principal/noreply," ] \
     || ! pin_ok "$w" \
     || ! grep -q -F '"value":["standin-submission-pw"]' "$w/fake/principal" \
     || [ -n "$(ls -A "$w/tmp")" ]; then
    echo "FAIL R10: a second run does not set the principal's secret and replace the mirror by the same body (exit $rc)"; fail=1
  fi

  # R11: a failure ends the run with exit 1.
  n=0
  fresh "$w"; echo 500 > "$w/fake/principal-read"
  rc="$(run_job "$w")"; if [ "$rc" != "1" ] || [ "$(mirror_writes "$w")" != "0" ]; then n=$((n+1)); fi
  fresh "$w"; echo 500 > "$w/fake/principal-write"
  rc="$(run_job "$w")"; if [ "$rc" != "1" ] || [ "$(mirror_writes "$w")" != "0" ]; then n=$((n+1)); fi
  fresh "$w"; : > "$w/fake/principal-lost"
  rc="$(run_job "$w")"; if [ "$rc" != "1" ] || [ "$(mirror_writes "$w")" != "0" ]; then n=$((n+1)); fi
  fresh "$w"; echo 403 > "$w/fake/mirror-write"
  rc="$(run_job "$w")"; if [ "$rc" != "1" ] || [ -e "$w/fake/mirror" ]; then n=$((n+1)); fi
  fresh "$w"; : > "$w/fake/domain-refused"
  rc="$(run_job "$w")"; if [ "$rc" != "1" ] || [ "$(mirror_writes "$w")" != "0" ]; then n=$((n+1)); fi
  fresh "$w"; echo 403 > "$w/fake/pin-write"
  rc="$(run_job "$w")"; if [ "$rc" != "1" ] || [ "$(mirror_writes "$w")" != "0" ]; then n=$((n+1)); fi
  if [ "$n" != "0" ]; then
    echo "FAIL R11: $n of 6 failures (principal read, principal write, principal not confirmed, mirror write, domain refused with HTTP 200, pin write) do not end the run with exit 1, or a mirror is written"; fail=1
  fi

  # R12: the wait for the server is bounded.
  fresh "$w"; : > "$w/fake/health-down"
  rc="$(run_job "$w")"
  n="$(grep -c -x 'GET /healthz/ready' "$w/fake/calls" || true)"
  if [ "$rc" != "1" ] || [ "$n" -lt 1 ] || [ "$n" -gt 60 ] || [ "$(grep -c . "$w/fake/calls" || true)" != "$n" ]; then
    echo "FAIL R12: with no admin API the run does not give up after at most 60 tries (exit $rc, $n tries)"; fail=1
  fi

  # R24: the keys of the domain are made before they are read, and no green run without them.
  local fqdn=render-test.example.test f
  fresh "$w"; why=""
  rc="$(run_job "$w")"
  if [ "$rc" != "0" ]; then why="exit $rc: $(tail -1 "$w/out")"
  elif [ "$(grep -E ' /api/(dkim|reload|dns/|settings)' "$w/fake/calls" | sed 's/?.*//' | tr '\n' ',')" != "GET /api/dns/records/$fqdn,POST /api/dkim,GET /api/dns/records/$fqdn,POST /api/dkim,GET /api/dns/records/$fqdn,GET /api/settings/group,POST /api/settings,GET /api/reload," ]; then why="other calls, or another order"
  elif [ "$(cat "$w/fake/dkim-rsa-a-$fqdn" 2>/dev/null)" != "{\"id\":\"rsa-a-$fqdn\",\"algorithm\":\"Rsa\",\"domain\":\"$fqdn\",\"selector\":\"a\"}" ] \
    || [ "$(cat "$w/fake/dkim-ed25519-b-$fqdn" 2>/dev/null)" != "{\"id\":\"ed25519-b-$fqdn\",\"algorithm\":\"Ed25519\",\"domain\":\"$fqdn\",\"selector\":\"b\"}" ]; then why="another signature is asked for"
  fi
  if [ -n "$why" ]; then echo "FAIL R24: the Job does not make the two DKIM keys of the domain before it reads them ($why)"; fail=1; fi

  # R26, first half, and R27, on the state of that run.
  if [ "$(cat "$w/fake/roles" 2>/dev/null)" != ",\"postmaster@$fqdn\",\"abuse@$fqdn\"" ]; then
    echo "FAIL R26: postmaster and abuse are not both addresses of the submission account"; fail=1
  fi
  why="$(dkim_why "$w")"
  if [ -n "$why" ]; then echo "FAIL R27: the public keys are not stored for the control-plane API ($why)"; fail=1; fi

  # R25: a second run keeps the keys; after a lost mail volume a run makes and stores new ones.
  first="$(cat "$w"/fake/key-* 2>/dev/null || true)"
  rc="$(run_job "$w")"
  if [ "$rc" != "0" ] || [ -z "$first" ] || [ "$(cat "$w"/fake/key-*)" != "$first" ] || [ -n "$(dkim_why "$w")" ]; then
    echo "FAIL R25: a second run makes other keys, or fails (exit $rc: $(tail -1 "$w/out"))"; fail=1
  fi
  rm -f "$w"/fake/key-* "$w"/fake/dkim-rsa-* "$w"/fake/dkim-ed25519-* "$w/fake/domain" "$w/fake/principal" "$w/fake/roles" \
    "$w/fake/rule" "$w/fake/signing"
  rc="$(run_job "$w")"
  why="$(dkim_why "$w" a-r2 b-r2)"
  if [ "$rc" != "0" ] || [ -n "$why" ] || [ "$(cat "$w"/fake/key-* 2>/dev/null || true)" = "$first" ]; then
    echo "FAIL R25: after a lost mail volume a run does not make and store new keys (exit $rc: $(tail -1 "$w/out"); ${why:-stored})"; fail=1
  fi

  for f in dkim-refused rule-refused reload-refused no-keys; do
    fresh "$w"; : > "$w/fake/$f"
    rc="$(run_job "$w")"
    if [ "$rc" != "1" ] || grep -q 'is signed' "$w/out"; then
      echo "FAIL R24: with $f the run does not end with exit 1 (exit $rc)"; fail=1
    fi
  done
  for f in role-refused role-lost; do
    fresh "$w"; : > "$w/fake/$f"
    rc="$(run_job "$w")"
    if [ "$rc" != "1" ]; then echo "FAIL R26: with $f the run does not end with exit 1 (exit $rc)"; fail=1; fi
  done

  # R27: no green run without the stored keys.
  fresh "$w"; printf '500' > "$w/fake/records-write"
  rc="$(run_job "$w")"
  if [ "$rc" != "1" ] || grep -q 'is signed' "$w/out" || ! grep -q 'not stored (HTTP 500)' "$w/out"; then
    echo "FAIL R27: with public keys that cannot be stored the run does not end with exit 1 (exit $rc)"; fail=1
  fi

  # R31: what the control-plane API reports is what the Job says.
  local status want looks
  while IFS='|' read -r status want; do
    fresh "$w"; printf '%s\n' "$status" > "$w/fake/status"
    rc="$(run_job "$w")"
    looks="$(grep -c 'mail-domain/records-status$' "$w/fake/calls" || true)"
    if [ "$rc" != "1" ] || ! grep -q -F "are not published: $want" "$w/out" || grep -q 'are published' "$w/out"; then
      echo "FAIL R31: the API reports <$status> and the run ends with exit $rc: $(tail -1 "$w/out")"; fail=1
    fi
    if [ "$looks" -lt 2 ] || [ "$looks" -gt 20 ]; then
      echo "FAIL R31: the Job looks $looks times at the status, not 2 to 20 times"; fail=1
    fi
  done <<'EOF'
200 {}|the control-plane API has reported nothing yet
404 {}|the control-plane API does not say how far it is (HTTP 404)
403 {"error":"unauthorized-sa"}|the control-plane API does not say how far it is (HTTP 403)
200 {"state":"Waiting","reason":"no key of the name server","observedResourceVersion":"7"}|the control-plane API reports Waiting: no key of the name server
200 {"state":"Published","observedResourceVersion":"6"}|the control-plane API has not published the newest records yet
EOF
  fresh "$w"
  rc="$(run_job "$w")"
  if [ "$rc" != "0" ] || ! grep -q 'are published' "$w/out"; then
    echo "FAIL R31: with published records the run ends with exit $rc: $(tail -1 "$w/out")"; fail=1
  fi
  if grep -q 'another hand' "$w/out"; then
    echo "FAIL R32: the Job names a replaced record and the API reported none"; fail=1
  fi

  # R32: both values, whole and once each, whether the run ends green or not.
  local lost='render-test.example.test: v=spf1 ip4:192.0.2.1 -all\n_dmarc.render-test.example.test: v=DMARC1; p=none'
  while IFS='|' read -r want status; do
    fresh "$w"; printf '200 {"observedResourceVersion":"7","reason":"","replaced":"%s","state":"%s"}\n' "$lost" "$status" > "$w/fake/status"
    rc="$(run_job "$w")"
    if [ "$rc" != "$want" ] || [ "$(grep -c 'another hand' "$w/out" || true)" != "2" ] \
       || ! grep -q 'another hand.*: render-test\.example\.test: v=spf1 ip4:192\.0\.2\.1 -all$' "$w/out" \
       || ! grep -q 'another hand.*: _dmarc\.render-test\.example\.test: v=DMARC1; p=none$' "$w/out"; then
      echo "FAIL R32: the API reports $status and two replaced records, the run ends with exit $rc and names $(grep -c 'another hand' "$w/out" || true)"; fail=1
    fi
  done <<'EOF'
0|Published
1|Waiting
EOF

  # R33: both selectors of each key published while the key changes, and no signature nobody can check.
  local old="rsa-a-$fqdn ed25519-b-$fqdn" new="rsa-a2-$fqdn ed25519-b2-$fqdn" kept k
  fresh "$w"; why=""
  rc="$(run_job "$w")"
  if [ "$rc" != "0" ] || [ "$(signs_with "$w")" != "$old" ]; then why="the first run ends with exit $rc and the server signs with <$(signs_with "$w")>"; fi
  printf '200 {"dkim":"","state":"Waiting","reason":"held back","observedResourceVersion":"8"}\n' > "$w/fake/status"
  rc="$(SEL_RSA=a2 SEL_ED25519=b2 run_job "$w")"
  if [ "$rc" != "1" ] || [ "$(signs_with "$w")" != "$old" ] \
     || [ "$(jq -r '.data["dkim.json"] | fromjson | .records | map(.selector) | join(" ")' "$w/fake/dkim-json" 2>/dev/null)" != "a2 b2 a b" ]; then
    why="$why; new keys that are not published: exit $rc, the server signs with <$(signs_with "$w")>"
  fi
  rm -f "$w/fake/status"
  rc="$(SEL_RSA=a2 SEL_ED25519=b2 run_job "$w")"
  if [ "$rc" != "0" ] || [ "$(signs_with "$w")" != "$new" ] || [ -n "$(dkim_why "$w" a2 b2)" ]; then why="$why; after the change: exit $rc, the server signs with <$(signs_with "$w")>"; fi
  if ! grep -q -s -x 'a a2 b b2 ' "$w/fake/history"; then why="$why; the old and the new selectors were never published together"; fi
  if ! jq -e '.data["dkim.json"] | fromjson | .records | map(select(.retire != null)) | (map(.selector) | sort) == ["a", "b"]
      and all(.[]; .retire > now + 604200 and .retire <= now + 604800)' "$w/fake/dkim-json" > /dev/null 2>&1; then
    why="$why; the old selectors have no last day in seven days"
  fi
  if ! jq -e '.[0].values | map({key: .[0], value: .[1]}) | from_entries
      | .["auth.dkim.sign.0.if"] == "sender_domain == \u0027render-test.example.test\u0027"
      and .["auth.dkim.sign.1.then"] == "[\u0027rsa-\u0027 + sender_domain, \u0027ed25519-\u0027 + sender_domain]"
      and .["auth.dkim.sign.2.else"] == "false"' "$w/fake/rule" > /dev/null 2>&1; then
    why="$why; the rule is not the domain's own beside the server's rule for every other domain"
  fi
  kept="$(cat "$w/fake/dkim-json" 2>/dev/null || true)"
  rc="$(SEL_RSA=a2 SEL_ED25519=b2 run_job "$w")"
  if [ "$rc" != "0" ] || [ "$(cat "$w/fake/dkim-json" 2>/dev/null)" != "$kept" ] || grep -q 'POST /api/dkim' "$w/fake/calls"; then why="$why; another run changes the keys or their last day (exit $rc)"; fi
  rc="$(run_job "$w")"
  if [ "$rc" != "0" ] || [ "$(signs_with "$w")" != "rsa-a-r2-$fqdn ed25519-b-r2-$fqdn" ]; then why="$why; a retired selector is used again (exit $rc, <$(signs_with "$w")>)"; fi
  if [ -e "$w/fake/not-published" ]; then why="$why; the server signed with a key the name server did not hold: $(sort -u "$w/fake/not-published" | tr '\n' ' ')"; fi
  if [ -n "$why" ]; then echo "FAIL R33: a change of the key loses mail (${why#; })"; fail=1; fi

  # R33: a domain that signs since before a selector was part of the id keeps its keys and its mail signed.
  fresh "$w"; why=""
  for k in rsa:Rsa:a ed25519:Ed25519:b; do
    f="${k%%:*}-$fqdn"; first="${k#*:}"
    printf '{"id":"%s","algorithm":"%s","domain":"%s","selector":"%s"}' "$f" "${first%:*}" "$fqdn" "${k##*:}" > "$w/fake/dkim-$f"
    printf 'c3RhbmRpbg' > "$w/fake/key-$f"
    echo "$f" >> "$w/fake/signing"
    echo "${k##*:} v=DKIM1; k=${k%%:*}; h=sha256; p=c3RhbmRpbg" >> "$w/fake/published"
  done
  rc="$(run_job "$w")"
  if [ "$rc" != "0" ] || [ "$(signs_with "$w")" != "rsa-$fqdn ed25519-$fqdn" ] || grep -q 'POST /api/dkim' "$w/fake/calls"; then
    why="exit $rc, the server signs with <$(signs_with "$w")>"
  fi
  rc="$(SEL_RSA=a2 SEL_ED25519=b2 run_job "$w")"
  if [ "$rc" != "0" ] || [ "$(signs_with "$w")" != "$new" ]; then why="$why; after a change: exit $rc, the server signs with <$(signs_with "$w")>"; fi
  if [ -e "$w/fake/not-published" ]; then why="$why; the server signed with a key the name server did not hold"; fi
  if [ -n "$why" ]; then echo "FAIL R33: a domain that has its keys already does not keep them (${why#; })"; fail=1; fi

  # R33: the keys are published, another record is not: the mail is signed, the run is not green.
  fresh "$w"; printf '200 {"dkim":"Published","state":"Waiting","reason":"no address","observedResourceVersion":"7"}\n' > "$w/fake/status"
  rc="$(run_job "$w")"
  if [ "$rc" != "1" ] || [ "$(signs_with "$w")" != "$old" ]; then
    echo "FAIL R33: with published keys and another record waiting the run ends with exit $rc and the server signs with <$(signs_with "$w")>"; fail=1
  fi

  rm -rf "$w"
  return "$fail"
}

check() { # <chart dir>; prints one line per failed rule
  local dir="$1" out fail=0 name n k
  out="$(mktemp)"
  if ! render "$dir" "$out"; then echo "FAIL render: helm template failed"; rm -f "$out"; return 1; fi

  if grep -q 'helm.sh/hook' "$out"; then echo "FAIL R1: a rendered object is a Helm hook"; fail=1; fi

  n="$(grep -c '^kind: Job$' "$out" || true)"
  name="$(job_name "$out")"
  if [ "$n" != "1" ] || ! [[ "$name" =~ ^stalwart-sovereign-bp-stalwart-sovereign-setup-[0-9a-f]{10}$ ]]; then
    echo "FAIL R2: expected one Job named <fullname>-setup-<10 hex>, got $n Job(s), name '$name'"; fail=1
  else
    local mut out2
    mut="$(mktemp -d)"; out2="$(mktemp)"
    cp -r "$dir" "$mut/chart"
    sed -i 's/log "done"/log "done again"/' "$mut/chart/templates/setup-job.yaml"
    if render "$mut/chart" "$out2" && [ "$(job_name "$out2")" = "$name" ]; then
      echo "FAIL R2: the Job name does not change when its script changes"; fail=1
    fi
    rm -rf "$mut" "$out2"
  fi

  local spec
  spec="$(awk '/^kind: Job$/{f=1} f&&/^---/{exit} f' "$out")"
  # R2, second half: the CronJob runs the Job's own pod template.
  local cron
  cron="$(awk '/^kind: CronJob$/{f=1} f&&/^---/{exit} f' "$out")"
  if [ "$(grep -c '^kind: CronJob$' "$out" || true)" != "1" ] \
     || ! grep -q '^        app.kubernetes.io/managed-by: flux$' <<<"$cron" \
     || ! grep -q '^  name: stalwart-sovereign-bp-stalwart-sovereign-setup$' <<<"$cron" || ! grep -q '^  schedule: "[^"]' <<<"$cron" \
     || [ "$(awk 't{sub(/^    /,""); print} /^      template:$/{t=1}' <<<"$cron")" != "$(awk 't{print} /^  template:$/{t=1}' <<<"$spec")" ]; then
    echo "FAIL R2: there is not one CronJob <fullname>-setup that runs the Job's own pod template on a schedule, in Jobs labelled managed-by flux"; fail=1
  fi

  if ! grep -qE '^  activeDeadlineSeconds: [1-9][0-9]*$' <<<"$spec" || ! grep -qE '^  backoffLimit: [0-9]+$' <<<"$spec"; then
    echo "FAIL R3: the Job has no activeDeadlineSeconds or no backoffLimit"; fail=1
  fi

  for k in smtp-host:HOST smtp-port:PORT smtp-from:FROM smtp-user:USER smtp-pass:PASS user:USER password:PASS \
           SMTP_HOST:HOST SMTP_PORT:PORT SMTP_FROM:FROM SMTP_USER:USER SMTP_PASS:PASS; do
    if ! grep -qF "\"${k%%:*}\": \"\${B64_${k##*:}}\"" <<<"$spec"; then
      echo "FAIL R4: the mirror Secret has no key ${k%%:*}"; fail=1
    fi
  done
  for k in reflection-allowed-namespaces reflection-auto-namespaces; do
    if ! grep -qF "\"reflector.v1.k8s.emberstack.com/$k\": \"\${REFLECTION_NAMESPACES}\"" <<<"$spec"; then
      echo "FAIL R4: the mirror Secret has no annotation $k"; fail=1
    fi
  done
  if [ "$(awk '/- name: REFLECTION_NAMESPACES$/{getline; sub(/^ +/, ""); print; exit}' <<<"$spec")" != 'value: "chargeback"' ]; then
    echo "FAIL R4: the default reflection namespace is not chargeback"; fail=1
  fi

  local confirm write
  confirm="$(awk 'index($0, "principal ${SUBMISSION_USER} confirmed"){print NR; exit}' <<<"$spec")"
  write="$(awk 'index($0, "<<MIRROR_JSON"){print NR; exit}' <<<"$spec")"
  if [ -z "$confirm" ] || [ -z "$write" ] || [ "$confirm" -ge "$write" ]; then
    echo "FAIL R5: the mirror is not written after the principal is confirmed"; fail=1
  fi

  local helper
  helper="$(awk '/define "bp-stalwart-sovereign.submissionPassword"/{f=1} f{print} f&&/^\{\{- end -\}\}$/{exit}' "$dir/templates/_helpers.tpl")"
  if [ -z "$helper" ] || [ "$(grep -c 'lookup' <<<"$helper")" != "1" ] || grep -q 'sovereignSMTPCredentialsMirror\|sovereign-smtp-credentials' <<<"$helper"; then
    echo "FAIL R6: the submission password helper reads more than the chart's own submission Secret"; fail=1
  fi

  # R7: one line per egress rule of the setup policy; the wanted rule names the server's pods
  # (both selector labels and the server's own) and TCP 8080.
  local policy egress server
  policy="$(awk '/^---/{if(k&&m){exit} d="";k=0;m=0} {d=d $0 "\n"} /^kind: NetworkPolicy$/{k=1} /^  name: .*-setup$/{m=1} END{if(k&&m) printf "%s", d}' "$out")"
  server="$(awk '/^---/{if(k&&m){exit} d="";k=0;m=0} {d=d $0 "\n"} /^kind: NetworkPolicy$/{k=1} /^  name: stalwart-sovereign-bp-stalwart-sovereign$/{m=1} END{if(k&&m) printf "%s", d}' "$out")"
  egress="$(awk '/^  egress:$/{e=1;next} e&&/^  [^ ]/{e=0} e&&/^    - /{printf "\n"} e&&!/^ *#/{gsub(/^ +/,""); printf "%s|", $0}' <<<"$policy")"
  if [ "$(grep -c '^kind: NetworkPolicy$' "$out" || true)" != "2" ] \
     || ! awk '/^  podSelector:$/{f=1;next} f&&/^  [^ ]/{exit} f&&/catalyst.openova.io\/job: stalwart-sovereign-setup$/{ok=1} END{exit ok?0:1}' <<<"$policy" \
     || ! awk 'index($0, "- to:|- podSelector:|matchLabels:|")==1 && index($0, "app.kubernetes.io/name: bp-stalwart-sovereign|") && index($0, "app.kubernetes.io/instance: stalwart-sovereign|") && index($0, "app.kubernetes.io/component: mail-server|") && index($0, "ports:|- protocol: TCP|port: 8080|"){ok=1} END{exit ok?0:1}' <<<"$egress"; then
    echo "FAIL R7: no NetworkPolicy lets the Job's pod reach the admin API (an egress rule to the server's pods on TCP 8080)"; fail=1
  fi
  if ! awk '/^  podSelector:$/{f=1;next} f&&/^  [^ ]/{exit} f&&/app.kubernetes.io\/component: mail-server$/{ok=1} END{exit ok?0:1}' <<<"$server"; then
    echo "FAIL R7: the server's NetworkPolicy also selects the Job's pod, which then has the server's ways out"; fail=1
  fi

  # R8: the mirror switched off.
  local off
  off="$(mktemp)"
  if ! render "$dir" "$off" --set sovereignSMTPCredentialsMirror.enabled=false \
     || grep -q 'namespace: "\{0,1\}catalyst-system' "$off" \
     || [ "$(awk '/- name: MIRROR_ENABLED$/{getline; sub(/^ +/, ""); print; exit}' "$off")" != 'value: "false"' ]; then
    echo "FAIL R8: with the mirror switched off an object is still rendered into the mirror namespace, or the Job is not told"; fail=1
  fi
  rm -f "$off"

  # R13: the Services select only the server's pods. Each Service selector carries the label
  # app.kubernetes.io/component: mail-server, the StatefulSet's pod template carries it and the
  # Job's pod template does not.
  local sel
  sel="$(awk '/^kind: Service$/{s=1} s&&/^  selector:$/{f=1;next} f&&/^  [^ ]/{f=0;s=0} f&&/app.kubernetes.io\/component: mail-server$/{n++} END{print n+0}' "$out")"
  if [ "$sel" != "2" ] \
     || ! awk '/^kind: StatefulSet$/{f=1} f&&/^  template:$/{t=1} t&&/app.kubernetes.io\/component: mail-server$/{ok=1} f&&/^---/{exit} END{exit ok?0:1}' "$out" \
     || grep -q 'app.kubernetes.io/component: mail-server' <<<"$spec"; then
    echo "FAIL R13: the Job's pod can be an endpoint of the chart's Services ($sel Service selectors name the server label)"; fail=1
  fi

  # R14: the Job's container asks for and is limited in CPU and memory.
  if [ "$(awk '/^ *resources:$/{r=1;next} r&&/^ *(requests|limits):$/{k=$1} r&&/^ *(cpu|memory): /{print k $1} r&&/^ *(env|command):/{exit}' <<<"$spec" | sort | tr '\n' ' ')" \
       != "limits:cpu: limits:memory: requests:cpu: requests:memory: " ]; then
    echo "FAIL R14: the Job's container has no CPU and memory requests and limits"; fail=1
  fi

  # R15: the Job runs an image with curl, pinned by digest, not the server's image; the
  # registry of the Sovereign's proxy replaces the registry of both images
  # (the server, the Job and the CronJob).
  local reg
  reg="$(mktemp)"
  if ! grep -qE '^ +image: "docker.io/curlimages/curl@sha256:[0-9a-f]{64}"$' <<<"$spec" \
     || ! render "$dir" "$reg" --set global.imageRegistry=proxy.test/hub \
     || [ "$(grep -cE '^ +image: "proxy.test/hub/(stalwartlabs/stalwart|curlimages/curl)@sha256:[0-9a-f]{64}"$' "$reg" || true)" != "3" ]; then
    echo "FAIL R15: the Job's image is not curl pinned by digest, or the proxy registry does not replace both registries"; fail=1
  fi
  rm -f "$reg"

  # R16: with an issuer the chart asks for the certificate of mail.<fqdn>, the server is told to
  # present it and the pod mounts it, and reloader restarts the pod on renewal; without an
  # issuer none of this is rendered.
  local tls notls
  tls="$(mktemp)"; notls="$(mktemp)"
  if ! render "$dir" "$tls" --set certificate.issuerName=standin-issuer || ! render "$dir" "$notls" \
     || ! awk '/^kind: Certificate$/{f=1} f&&/^  dnsNames:$/{d=1;next} d&&/^    - "mail.render-test.example.test"$/{n++} d&&/^  [^ ]/{d=0} f&&/^    name: "standin-issuer"$/{i=1} END{exit (n==1&&i)?0:1}' "$tls" \
     || ! grep -q -F 'cert = "%{file:/opt/stalwart/tls/tls.crt}%"' "$tls" \
     || ! grep -q -F 'private-key = "%{file:/opt/stalwart/tls/tls.key}%"' "$tls" \
     || ! grep -q -E '^ +mountPath: /opt/stalwart/tls$' "$tls" \
     || ! grep -q -E '^ +secretName: stalwart-sovereign-bp-stalwart-sovereign-mail-tls$' "$tls" \
     || ! grep -q -F 'secret.reloader.stakater.com/reload: "stalwart-sovereign-bp-stalwart-sovereign-mail-tls"' "$tls" \
     || grep -q -e '^kind: Certificate$' -e '/opt/stalwart/tls' "$notls"; then
    echo "FAIL R16: the certificate of mail.<fqdn> is not asked for, presented, mounted and reloaded with an issuer, or is rendered without one"; fail=1
  fi
  rm -f "$tls" "$notls"

  # R17: the server's file declares the administrator the Job calls the API as, and no DKIM rule
  # the server cannot parse.
  if ! grep -q -F 'secret = "%{env:ADMIN_PASSWORD}%"' "$out" || ! grep -q -E '^ +\[authentication\.fallback-admin\]$' "$out" \
     || grep -q -E "is_local_domain\('[^']*'\)" "$out"; then
    echo "FAIL R17: the server's file declares no administrator from ADMIN_PASSWORD, or a one-argument is_local_domain"; fail=1
  fi

  # R18: in relay or none mode the chart renders no object.
  local m mode
  m="$(mktemp)"
  for mode in relay none; do
    if ! render "$dir" "$m" --set mailMode="$mode" || grep -q '^kind:' "$m"; then
      echo "FAIL R18: with mailMode=$mode an object is rendered"; fail=1
    fi
  done
  rm -f "$m"

  # R19: the Job may write only the CoreDNS extension ConfigMap in kube-system; with the pin
  # switched off nothing is rendered there and the Job is told.
  local pinoff
  pinoff="$(mktemp)"
  if ! awk '/^---/{f=0} /^kind: Role$/{r=1} r&&/^  namespace: "kube-system"$/{f=1} f&&/resourceNames: \["coredns-custom"\]/{ok=1} END{exit ok?0:1}' "$out" \
     || ! render "$dir" "$pinoff" --set corednsPin.enabled=false \
     || grep -q 'namespace: "kube-system"' "$pinoff" \
     || [ "$(awk '/- name: PIN_ENABLED$/{getline; sub(/^ +/, ""); print; exit}' "$pinoff")" != 'value: "false"' ]; then
    echo "FAIL R19: the Job may not write the CoreDNS extension ConfigMap by name, or the pin cannot be switched off"; fail=1
  fi
  rm -f "$pinoff"

  # R21: no env entry of the Job with a plain value has a name the admission policy
  # secret-not-in-env reads as a secret (PASSWORD, TOKEN, KEY or SECRET, any case).
  local plain
  plain="$(awk '/^ +- name: /{n=$3; next} /^ +value: /{if (n != "") print n} {n=""}' <<<"$spec" | grep -i -E 'PASSWORD|TOKEN|KEY|SECRET' || true)"
  if [ -n "$plain" ]; then
    echo "FAIL R21: the Job has a plain env value under a secret-like name: $(tr '\n' ' ' <<<"$plain")"; fail=1
  fi

  # R22: the certificate the server pod waits for is issued late in a first boot.
  local deadline retries bound
  deadline="$(awk '/^  activeDeadlineSeconds: /{print $2; exit}' <<<"$spec")"
  retries="$(awk '/^  backoffLimit: /{print $2; exit}' <<<"$spec")"
  if [ "${deadline:-0}" -lt 604800 ] || [ $(( ${retries:-0} * 300 )) -lt "${deadline:-0}" ]; then
    echo "FAIL R22: the Job gives up before a first boot is over (activeDeadlineSeconds ${deadline:-unset}, backoffLimit ${retries:-unset})"; fail=1
  fi
  bound="$(mktemp)"
  if ! render "$dir" "$bound" --set setupJob.activeDeadlineSeconds=30000 || [ "$(job_name "$bound")" = "$name" ]; then
    echo "FAIL R22: the Job name does not change with its deadline, so a failed Job is not run again"; fail=1
  fi
  rm -f "$bound"

  # R20: a ClusterIP mail Service carries no externalTrafficPolicy (the API server refuses it)
  # and no node port.
  local cip
  cip="$(mktemp)"
  if ! render "$dir" "$cip" --set service.mail.type=ClusterIP \
     || ! grep -q '^  type: ClusterIP$' "$cip" \
     || grep -q -e 'externalTrafficPolicy' -e 'nodePort' "$cip"; then
    echo "FAIL R20: a ClusterIP mail Service carries externalTrafficPolicy or a node port"; fail=1
  fi
  rm -f "$cip"

  # R23: without a notify domain the Job has no OpenBao and one volume, the token of
  # the control-plane API's status route.
  if grep -q -e NOTIFY_ -e openbao -e ' secretName: ' <<<"$spec" \
     || [ "$(grep -c -e ' mountPath: ' <<<"$spec")" != "1" ] \
     || ! grep -q ' audience: catalyst-mail-records-status$' <<<"$spec"; then
    echo "FAIL R23: the Job has another volume than the token of the status route, or a notify step, without notifyDomain.domain"; fail=1
  fi

  # R28: the name server is no business of this chart.
  if grep -q -i -e 'name-server-api' -e 'NAME_SERVER' -e 'powerdns' -e 'X-API-Key' -e 'network-registry$' -e 'port: 8081$' "$out"; then
    echo "FAIL R28: an object of the chart names a key, an address or a network path of the name server, or the network registry"; fail=1
  fi

  # R29: the records are published only when the chart says so.
  local nopub
  nopub="$(mktemp)"
  if ! grep -q '^ *"publish": true' "$out" || ! render "$dir" "$nopub" --set dns.publish.enabled=false \
     || ! grep -q '^ *"publish": false' "$nopub" || ! grep -q 'admin POST /api/dkim' "$nopub" \
     || ! grep -A2 '^ *store_dkim$' "$nopub" | grep '^ *sign_with_keys$' >/dev/null; then
    echo "FAIL R29: records.json does not follow dns.publish.enabled, or the domain is not signed without it"; fail=1
  fi
  # R31, the render: the step and its network path come and go together.
  if ! grep -q "look 'http://catalyst-api.catalyst-system.svc.cluster.local:8080/api/v1/internal/mail-domain/records-status' route_login" "$out" \
     || [ "$(grep -c '^ *app.kubernetes.io/name: catalyst-api$' "$out")" != "1" ] \
     || grep -q -e 'records-status' -e 'catalyst-api-token' -e 'app.kubernetes.io/name: catalyst-api$' "$nopub"; then
    echo "FAIL R31: the step that asks the control-plane API and its network path do not follow dns.publish.enabled"; fail=1
  fi
  rm -f "$nopub"

  # R30: the rights of the Job are not the server's.
  local own=stalwart-sovereign-bp-stalwart-sovereign-setup subjects
  subjects="$(awk '/^---/{r=0;b=0} /^kind: RoleBinding$/{r=1} r&&/^subjects:$/{b=1;next} b&&/^[^ -]/{b=0} b&&/^    name: /{gsub(/"/,"",$2); print $2}' "$out" | sort -u)"
  if ! grep -q "^      serviceAccountName: $own\$" <<<"$spec" || [ "$subjects" != "$own" ] \
     || ! awk -v own="$own" '/^---/{a=0} /^kind: ServiceAccount$/{a=1} a&&/^  name: /&&$2==own{ok=1} END{exit ok?0:1}' "$out" \
     || awk -v own="$own" '/^kind: StatefulSet$/{f=1} f&&/^---/{exit} f&&/serviceAccountName: /&&$2==own{bad=1} END{exit bad?0:1}' "$out"; then
    echo "FAIL R30: the Job has no ServiceAccount of its own, or a RoleBinding has another subject (${subjects:-none}), or the server runs under it"; fail=1
  fi

  behaviour "$out" || fail=1

  rm -f "$out"
  return "$fail"
}

self_test() {
  local base tmp rc=0
  base="$(cd "$here/.." && pwd)"
  if ! check "$base" > /dev/null; then echo "self-test: the chart itself fails"; check "$base" || true; return 1; fi
  mutate() { # <rule> <file under templates> <text that is there> <text that replaces it>
    tmp="$(mktemp -d)"; cp -r "$base" "$tmp/chart"
    python3 - "$tmp/chart/templates/$2" "$3" "$4" <<'PY'
import pathlib, sys
p = pathlib.Path(sys.argv[1])
s = p.read_text()
if sys.argv[2] not in s:
    sys.exit("self-test: the text to change is not in %s: %s" % (p.name, sys.argv[2]))
p.write_text(s.replace(sys.argv[2], sys.argv[3], 1))
PY
    local got
    got="$(check "$tmp/chart" || true)"
    if grep -q "FAIL $1:" <<<"$got"; then echo "self-test: $1 fails as it should"; else echo "self-test: $1 did NOT fail"; rc=1; fi
    rm -rf "$tmp"
  }
  mutate R1 setup-job.yaml $'kind: Job\nmetadata:\n' $'kind: Job\nmetadata:\n  annotations:\n    "helm.sh/hook": post-install\n'
  mutate R2 setup-job.yaml '($hashed | sha256sum | trunc 10)' '"fixed"'
  mutate R2 setup-job.yaml 'app.kubernetes.io/managed-by: flux' 'app.kubernetes.io/managed-by: Helm'
  mutate R2 setup-job.yaml '{{- $pod | nindent 8 }}' '{{- $pod | replace "set -eu" "set -u" | nindent 8 }}'
  mutate R22 setup-job.yaml '($hashed | sha256sum | trunc 10)' '($pod | sha256sum | trunc 10)'
  mutate R22 setup-job.yaml '{{ .Values.setupJob.activeDeadlineSeconds }}' '1800'
  mutate R22 setup-job.yaml '{{ .Values.setupJob.backoffLimit }}' '6'
  mutate R3 setup-job.yaml $'  activeDeadlineSeconds: {{ .Values.setupJob.activeDeadlineSeconds }}\n' ''
  mutate R4 setup-job.yaml '"SMTP_PASS": "${B64_PASS}"' '"OTHER": "${B64_PASS}"'
  mutate R5 setup-job.yaml 'log "principal ${SUBMISSION_USER} confirmed"' 'log "principal checked"'
  mutate R6 _helpers.tpl '  {{- $pwd = randAlphaNum 32 -}}' $'  {{- $m := lookup "v1" "Secret" "catalyst-system" "sovereign-smtp-credentials" -}}\n  {{- $pwd = randAlphaNum 32 -}}'
  mutate R7 networkpolicy.yaml $'    - to:\n        - podSelector:\n' $'    - to:\n        - namespaceSelector:\n'
  mutate R7 networkpolicy.yaml $'      {{- else }}\n      {{- include "bp-stalwart-sovereign.serverSelectorLabels"' $'      {{- else }}\n      {{- include "bp-stalwart-sovereign.selectorLabels"'
  mutate R8 setup-job-rbac.yaml '{{- if $cfgEnabled }}' '{{- if true }}'
  mutate R9 setup-job.yaml "printf '%s' '587'" "printf '%s' '25'"
  mutate R10 setup-job.yaml '-X PUT "${K8S_API}' '-X PATCH "${K8S_API}'
  mutate R11 setup-job.yaml $'not confirmed (HTTP ${code}); the Job retries"\n            exit 1\n' $'not confirmed (HTTP ${code}); the Job retries"\n'
  mutate R12 setup-job.yaml 'for i in $(seq 1 60); do' 'for i in $(seq 1 600); do'
  mutate R13 setup-job.yaml 'include "bp-stalwart-sovereign.selectorLabels" . | nindent 4 }}' 'include "bp-stalwart-sovereign.serverSelectorLabels" . | nindent 4 }}'
  mutate R14 setup-job.yaml '{{- with .Values.setupJob.resources }}' '{{- with .Values.setupJob.noResources }}'
  mutate R15 setup-job.yaml 'include "bp-stalwart-sovereign.setupJobImage" .' 'include "bp-stalwart-sovereign.image" .'
  mutate R16 statefulset.yaml $'            {{- if $tls }}\n            - name: tls\n' $'            {{- if false }}\n            - name: tls\n'
  mutate R17 config-configmap.yaml '    secret = "%{env:ADMIN_PASSWORD}%"' '    secret = "changeme"'
  mutate R18 _helpers.tpl '(eq (toString (.Values.mailMode | default "local")) "local")' 'true'
  mutate R19 setup-job-rbac.yaml '{{- if dig "enabled" true $pin }}' '{{- if true }}'
  mutate R20 service-mail.yaml $'  externalTrafficPolicy: {{ .Values.service.mail.externalTrafficPolicy }}\n  {{- end }}\n' $'  {{- end }}\n  externalTrafficPolicy: {{ .Values.service.mail.externalTrafficPolicy }}\n'
  mutate R21 setup-job.yaml '        - name: MIRROR_NAME' '        - name: MIRROR_SECRET_NAME'
  mutate R23 notify-identity.yaml '$n.domain | default ""' '$n.domain | default "notify.example.org"'
  mutate R24 mail-domain.yaml '  admin POST /api/dkim /tmp/principal.json' '  code=200; a=data'
  mutate R25 mail-domain.yaml 'known="$(line_of "${DKIM_RECORDS}" "${SELECTOR}")"' 'known=""'
  mutate R26 mail-domain.yaml $'for role in postmaster abuse; do\n  printf' $'for role in postmaster; do\n  printf'
  mutate R25 mail-domain.yaml $'  patch_records\n  if' $'  [ -e "$FAKE/dkim-json" ] || patch_records\n  code=200\n  if'
  mutate R27 mail-domain.yaml '  if [ "${code}" != "200" ]; then log "DKIM records' '  if false; then log "DKIM records'
  mutate R27 mail-domain.yaml $'  patch_records\n  if' $'  :\n  if'
  mutate R28 networkpolicy.yaml $'          port: 6443\n' $'          port: 6443\n        - protocol: TCP\n          port: 8081\n'
  mutate R29 dns-records-configmap.yaml 'ternary "true" "false"' 'ternary "true" "true"'
  mutate R29 mail-domain.yaml $'{{- if not (include "bp-stalwart-sovereign.publishEnabled" .) }}\nsign_with_keys' $'{{- if false }}\nsign_with_keys'
  mutate R31 mail-domain.yaml $'if [ "${published}" != "1" ]; then\n' $'if false; then\n'
  mutate R31 mail-domain.yaml '!= "${wanted}" ]' '= "never" ]'
  mutate R31 mail-domain.yaml 'for i in $(seq 1 20); do' 'for i in $(seq 1 60); do'
  mutate R32 mail-domain.yaml 'if [ -n "${replaced}" ]; then' 'if false; then'
  mutate R32 mail-domain.yaml $'if [ -n "${replaced}" ]; then' $'if [ "${published}${replaced:+1}" = "11" ]; then'
  mutate R31 networkpolicy.yaml 'app.kubernetes.io/name: catalyst-api' 'app.kubernetes.io/name: other'
  mutate R33 mail-domain.yaml ' && [ "$(value observedResourceVersion)" = "${wanted}" ] \' ' \'
  mutate R33 mail-domain.yaml '|| [ "$(value dkim)" = "Published" ]; }' '; }'
  mutate R33 mail-domain.yaml '    printf '"'%s\\n'"' "${DKIM_RECORDS}" | sed "/^${USE_RSA} /d;/^${USE_ED25519} /d;/^$/d")"' '    )"'
  mutate R33 mail-domain.yaml 'if [ "${DKIM_RECORDS}" != "${before}" ]; then store_dkim; fi' ':'
  mutate R33 mail-domain.yaml '" "$1-${SOVEREIGN_FQDN}"; do' '"; do'
  mutate R30 setup-job.yaml 'include "bp-stalwart-sovereign.setupServiceAccountName"' 'include "bp-stalwart-sovereign.serviceAccountName"'
  return "$rc"
}

if [ "${1:-}" = "--self-test" ]; then
  self_test
  exit $?
fi
chart="${1:-$here/..}"
chart="$(cd "$chart" && pwd)"
if check "$chart"; then
  echo "PASS: setup Job is bounded, not a hook, reaches the admin API, can run again, takes no other party's password, the chart can deliver sign-in mail, and a green Job means a signed domain whose records the control-plane API has published"
else
  exit 1
fi
