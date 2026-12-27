#!/usr/bin/env bash
# setup-job.sh - the setup Job of bp-stalwart-sovereign is bounded, is not a hook, can reach
# the admin API, can run again, and takes no other party's password; and that the chart can
# deliver sign-in mail: the certificate of mail.<fqdn>, the name inside the cluster, admission.
#
# Usage: bash setup-job.sh [<chart dir>]   check the chart (default: the chart this file is in)
#        bash setup-job.sh --self-test      show that every rule below can fail
#
# The chart is rendered with helm from a copy whose Chart.yaml has no dependencies block, so
# no chart repository is needed. Rules R1 to R8 read the render. Rules R9 to R12, R24 to R28 and R30 run the Job's
# script, taken from the render, under sh against a stand-in for curl that this file writes
# into a temporary folder; no network and no cluster is used.
#   R1  No rendered object is a Helm hook: Helm always waits for a hook, and a hook Job that
#       does not finish holds the release and the bootstrap kit.
#   R2  Exactly one Job, named <fullname>-setup-<10 hex>: the suffix is a checksum of its pod
#       template and its bounds, so a change of them gets a new Job and an unchanged one is
#       left alone. Changing the script changes the name.
#   R3  The Job is bounded: activeDeadlineSeconds and backoffLimit are set.
#   R4  The mirror Secret carries every key its readers use (smtp-*, user, password, SMTP_*)
#       and the reflector annotations, with the default reflection namespace chargeback.
#   R5  The mirror is written only after the principal is confirmed.
#   R6  The submission password is read from the chart's own submission Secret or generated;
#       the helper never reads the mirror Secret, which may hold another server's password.
#   R7  The NetworkPolicy, which selects the Job's pod, lets it reach the admin API: an egress
#       rule to the chart's own pods on TCP 8080.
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
#   R23 Without notifyDomain.domain the Job has no notify step, no way to OpenBao, and one volume:
#       the key of the name server's API.
#   R24 The Job makes the RSA and the Ed25519 key of the Sovereign's domain before it reads them;
#       a refused key, a refused reload or a key the server does not list ends the run with exit 1.
#   R25 A second run keeps the keys and writes no DNS record again.
#   R26 postmaster and abuse are addresses of the submission account, confirmed by a read.
#   R27 SPF (every egress address of the network registry), both DKIM keys and DMARC are in the
#       zone and read back; another TXT value of the domain stays; exit 1 when one is not there.
#   R28 The key of the name server's API is no argument of a process and is not printed.
#   R29 The network rule, the volume and the right to read the registry exist only with dns.publish.
#   R30 The records go into the closest zone the name server holds, the domain's own or a parent's.
#       Each candidate is asked for once; no zone at all, or an error, ends the run with exit 1.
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
#   dkim-refused, reload-refused, no-keys   no signature is made, loaded or listed
#   roles              the addresses added to the submission principal
#   role-refused, role-lost   an address is refused, or answered with a success and not kept
#   txt/<name>         the TXT values the name server holds, as its API writes them
#   dns-write          HTTP code for every write of a TXT record
#   dns-lost, dns-down, no-zone   a write is not kept, the API is down, no zone holds the domain
#   zone               the one zone the name server holds; without this file it is example.test.
#   no-registry        the network registry does not exist
# Every call is one line of $FAKE/calls: <method> <path>. $FAKE/args holds the arguments.
method=GET; url=""; w=0; f=0; data=""; out=""; login=""
printf '%s\n' "$*" >> "$FAKE/args"
while [ $# -gt 0 ]; do
  case "$1" in
    -X) method="$2"; shift ;;
    -d) data="$2"; shift ;;
    -w) w=1; shift ;;
    -o) out="$2"; shift ;;
    -K) login="$(cat)"; shift ;;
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
    if [ -e "$FAKE/reload-refused" ]; then answer '{"error":"other"}'; else answer '{"data":{"warnings":{},"errors":{}}}'; fi ;;
  "GET /api/dns/records/render-test.example.test")
    code=200; list='{"type":"MX","name":"render-test.example.test.","content":"10 mail.render-test.example.test."}'
    if [ ! -e "$FAKE/no-keys" ]; then
      for k in rsa:a ed25519:b; do
        if [ -e "$FAKE/key-${k%:*}-render-test.example.test" ]; then
          list="$list,{\"type\":\"TXT\",\"name\":\"${k#*:}._domainkey.render-test.example.test.\",\"content\":\"v=DKIM1; k=${k%:*}; h=sha256; p=$(cat "$FAKE/key-${k%:*}-render-test.example.test")\"}"
        fi
      done
    fi
    answer "{\"data\":[$list]}" ;;
  "GET /api/v1/namespaces/flux-system/configmaps/sovereign-network-registry")
    if [ -e "$FAKE/no-registry" ]; then code=404; answer '{"kind":"Status"}'
    else code=200; answer '{"kind":"ConfigMap","data":{"NETWORK_REGISTRY_JSON":"{\n  \"regions\": {\"a\": {\"egressAddresses\": [\"192.0.2.10\", \"192.0.2.11\"]}, \"b\": {\"egressAddresses\": [\"192.0.2.20\"]}}}"}}'; fi ;;
  *" /api/v1/servers/localhost/zones/"*)
    zone="${path#*/zones/}"; zone="${zone%%\?*}"
    if [ "$login" != 'header = "X-API-Key: standin-ns-key"' ]; then code=401
    elif [ -e "$FAKE/dns-down" ]; then code=500
    elif [ "$zone" != "$(cat "$FAKE/zone" 2>/dev/null || echo example.test.)" ] || [ -e "$FAKE/no-zone" ]; then code=404; answer '{"error":"Not Found"}'
    elif [ "$method" = PATCH ]; then
      if [ -e "$FAKE/dns-write" ]; then code="$(cat "$FAKE/dns-write")"
      else
        code=204
        if [ ! -e "$FAKE/dns-lost" ]; then
          mkdir -p "$FAKE/txt"
          name="$(body | sed -n 's/^{"rrsets":\[{"name":"\([^"]*\)\.","type":"TXT","ttl":300,"changetype":"REPLACE",.*/\1/p')"
          body | sed 's/^.*"records":\(\[.*\]\)}\]}$/\1/' > "$FAKE/txt/$name"
        fi
      fi
    else
      code=200; name="${path#*rrset_name=}"; name="${name%.&rrset_type=TXT}"
      if [ -e "$FAKE/txt/$name" ]; then answer "{\"rrsets\":[{\"comments\":[],\"name\":\"$name.\",\"records\":$(cat "$FAKE/txt/$name"),\"ttl\":300,\"type\":\"TXT\"}]}"
      else answer '{"name":"example.test.","rrsets":[]}'; fi
    fi ;;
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
  "PATCH /api/v1/namespaces/"*"/configmaps/"*) code=200 ;;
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
      DKIM_SELECTOR_RSA="a" DKIM_SELECTOR_ED25519="b" RECORDS_ENABLED="true" \
      NAME_SERVER_API="http://ns.test:8081/api/v1/servers/localhost" DMARC_RECORD="v=DMARC1; p=quarantine" \
      SPF_POLICY="~all" SPF_ADDRESSES="" REGISTRY_NAMESPACE="flux-system" REGISTRY_CONFIGMAP="sovereign-network-registry" \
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

txt_is() { # <work dir> <name> <value>...: prints why the TXT values of the name are not these, or nothing
  local file="$1/fake/txt/$2" name="$2" got want; shift 2
  if [ ! -e "$file" ]; then echo "no TXT record of $name"; return 0; fi
  got="$(jq -r '.[].content' "$file" 2>&1 || true)"
  if grep -qvE '^"[^"]{1,255}"( "[^"]{1,255}")*$' <<<"$got"; then
    echo "a string of $name is longer than 255 characters or missing"; return 0
  fi
  got="$(sed 's/" "//g; s/^"//; s/"$//' <<<"$got" | LC_ALL=C sort)"
  want="$(printf '%s\n' "$@" | LC_ALL=C sort)"
  if [ "$got" != "$want" ]; then echo "TXT of $name is $got"; fi
}

behaviour() { # <rendered file>; prints one line per failed rule
  local out="$1" w fail=0 rc n first mirror="/api/v1/namespaces/catalyst-system/secrets"
  local cm="/api/v1/namespaces/kube-system/configmaps"
  w="$(mktemp -d)"
  mkdir -p "$w/bin" "$w/sa" "$w/ns"
  printf 'standin-ns-key' > "$w/ns/api-key"
  write_fake_curl "$w/bin/curl"
  printf '#!/bin/sh\nexit 0\n' > "$w/bin/sleep"
  chmod +x "$w/bin/sleep"
  printf 'standin-token' > "$w/sa/token"
  : > "$w/sa/ca.crt"
  awk '/^kind: Job$/{j=1} j&&/^            - \|$/{s=1;next} s&&/^---/{exit} s{sub(/^              /,""); print}' "$out" \
    | sed "s#/tmp/#$w/tmp/#g; s#/var/run/secrets/kubernetes.io/serviceaccount#$w/sa#g; s#/var/run/secrets/name-server#$w/ns#g" > "$w/script.sh"
  if ! grep -q '^set -eu$' "$w/script.sh"; then
    echo "FAIL R9: the Job's script cannot be read from the render"
    echo "FAIL R10: the Job's script cannot be read from the render"
    echo "FAIL R11: the Job's script cannot be read from the render"
    echo "FAIL R12: the Job's script cannot be read from the render"
    echo "FAIL R24: the Job's script cannot be read from the render, so R25 to R28 and R30 are not checked"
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
  elif grep -q -e 'standin-admin-pw' -e 'standin-submission-pw' -e 'standin-ns-key' "$w/out"; then why="a password is printed"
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
  elif [ "$(grep -E ' /api/(dkim|reload|dns/)' "$w/fake/calls" | tr '\n' ',')" != "POST /api/dkim,POST /api/dkim,GET /api/reload,GET /api/dns/records/$fqdn," ]; then why="other calls, or another order"
  elif [ "$(cat "$w/fake/dkim-rsa-$fqdn" 2>/dev/null)" != "{\"id\":\"rsa-$fqdn\",\"algorithm\":\"Rsa\",\"domain\":\"$fqdn\",\"selector\":\"a\"}" ] \
    || [ "$(cat "$w/fake/dkim-ed25519-$fqdn" 2>/dev/null)" != "{\"id\":\"ed25519-$fqdn\",\"algorithm\":\"Ed25519\",\"domain\":\"$fqdn\",\"selector\":\"b\"}" ]; then why="another signature is asked for"
  fi
  if [ -n "$why" ]; then echo "FAIL R24: the Job does not make the two DKIM keys of the domain before it reads them ($why)"; fail=1; fi

  # R26, first half, and R28, on the state of that run.
  if [ "$(cat "$w/fake/roles" 2>/dev/null)" != ",\"postmaster@$fqdn\",\"abuse@$fqdn\"" ]; then
    echo "FAIL R26: postmaster and abuse are not both addresses of the submission account"; fail=1
  fi
  if grep -q -F 'standin-ns-key' "$w/fake/args" "$w/out"; then
    echo "FAIL R28: the key of the name server's API is an argument of curl or is printed"; fail=1
  fi

  # R25: a second run keeps the keys and writes no record again.
  first="$(cat "$w"/fake/key-* 2>/dev/null || true)"
  rc="$(run_job "$w")"
  if [ "$rc" != "0" ] || [ -z "$first" ] || [ "$(cat "$w"/fake/key-*)" != "$first" ] || grep -q '^PATCH .*/zones/' "$w/fake/calls"; then
    echo "FAIL R25: a second run makes other keys, writes a record that is there, or fails (exit $rc: $(tail -1 "$w/out"))"; fail=1
  fi

  for f in dkim-refused reload-refused no-keys; do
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

  # R27: the records are in the name server, and no green run without them.
  fresh "$w"; mkdir -p "$w/fake/txt"
  printf '%s' '[{"content":"\"site-check=abc\"","disabled":false},{"content":"\"v=spf1 -all\"","disabled":false}]' > "$w/fake/txt/$fqdn"
  rc="$(run_job "$w")"
  why="$(
    txt_is "$w" "$fqdn" 'site-check=abc' 'v=spf1 ip4:192.0.2.10 ip4:192.0.2.11 ip4:192.0.2.20 ~all'
    txt_is "$w" "_dmarc.$fqdn" 'v=DMARC1; p=quarantine'
    txt_is "$w" "a._domainkey.$fqdn" "v=DKIM1; k=rsa; h=sha256; p=$(cat "$w/fake/key-rsa-$fqdn" 2>&1)"
    txt_is "$w" "b._domainkey.$fqdn" "v=DKIM1; k=ed25519; h=sha256; p=$(cat "$w/fake/key-ed25519-$fqdn" 2>&1)"
  )"
  if [ "$rc" != "0" ]; then why="exit $rc: $(tail -1 "$w/out")"; fi
  if [ -n "$why" ]; then echo "FAIL R27: SPF, DKIM and DMARC of the domain are not in the name server ($why)"; fail=1; fi
  for f in dns-write dns-lost dns-down no-zone no-registry no-key-file; do
    fresh "$w"; printf '500' > "$w/fake/$f"
    if [ "$f" = no-key-file ]; then mv "$w/ns/api-key" "$w/ns/away"; fi
    rc="$(run_job "$w")"
    if [ "$f" = no-key-file ]; then mv "$w/ns/away" "$w/ns/api-key"; fi
    if [ "$rc" != "1" ] || grep -q 'are in zone' "$w/out"; then
      echo "FAIL R27: with $f the run does not end with exit 1 (exit $rc)"; fail=1
    fi
  done

  # R30: <state of the name server>|<exit code>|<zones asked for, in order>|<what the run says>.
  local state want asked said
  while IFS='|' read -r state want asked said; do
    fresh "$w"
    case "$state" in
      own-zone) printf '%s.' "$fqdn" > "$w/fake/zone" ;;
      parent-zone) printf 'example.test.' > "$w/fake/zone" ;;
      *) : > "$w/fake/$state" ;;
    esac
    rc="$(run_job "$w")"
    first="$(sed -n 's#^GET .*/zones/\(.*\)\.?rrsets=false$#\1#p' "$w/fake/calls" | tr '\n' ' ')"
    if [ "$rc" != "$want" ] || [ "$first" != "$asked " ] || ! grep -q -F "$said" "$w/out"; then
      echo "FAIL R30: with $state the run ends with exit $rc after asking for the zones ${first:-none}: $(tail -1 "$w/out")"; fail=1
    fi
  done <<ZONES
own-zone|0|$fqdn|are in zone $fqdn
parent-zone|0|$fqdn example.test|are in zone example.test
no-zone|1|$fqdn example.test|the name server holds no zone for $fqdn
dns-down|1|$fqdn|the name server answered HTTP 500 for zone $fqdn
ZONES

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

  # R7: one line per egress rule of the NetworkPolicy; the wanted rule names the chart's own
  # pods (both selector labels) and TCP 8080.
  local policy egress
  policy="$(awk '/^---/{if(f){exit} d=""} {d=d $0 "\n"} /^kind: NetworkPolicy$/{f=1} END{if(f) printf "%s", d}' "$out")"
  egress="$(awk '/^  egress:$/{e=1;next} e&&/^  [^ ]/{e=0} e&&/^    - /{printf "\n"} e&&!/^ *#/{gsub(/^ +/,""); printf "%s|", $0}' <<<"$policy")"
  if [ "$(grep -c '^kind: NetworkPolicy$' "$out" || true)" != "1" ] \
     || ! awk '/^  podSelector:$/{f=1;next} f&&/^  [^ ]/{exit} f&&/app.kubernetes.io\/name: bp-stalwart-sovereign$/{ok=1} END{exit ok?0:1}' <<<"$policy" \
     || ! awk 'index($0, "- to:|- podSelector:|matchLabels:|")==1 && index($0, "app.kubernetes.io/name: bp-stalwart-sovereign|") && index($0, "app.kubernetes.io/instance: stalwart-sovereign|") && index($0, "ports:|- protocol: TCP|port: 8080|"){ok=1} END{exit ok?0:1}' <<<"$egress"; then
    echo "FAIL R7: the NetworkPolicy does not let the Job's pod reach the admin API (no egress rule to the chart's own pods on TCP 8080)"; fail=1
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
  # registry of the Sovereign's proxy replaces the registry of both images.
  local reg
  reg="$(mktemp)"
  if ! grep -qE '^ +image: "docker.io/curlimages/curl@sha256:[0-9a-f]{64}"$' <<<"$spec" \
     || ! render "$dir" "$reg" --set global.imageRegistry=proxy.test/hub \
     || [ "$(grep -cE '^ +image: "proxy.test/hub/(stalwartlabs/stalwart|curlimages/curl)@sha256:[0-9a-f]{64}"$' "$reg" || true)" != "2" ]; then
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

  # R23: without a notify domain the Job has the name server's key as its one volume, and no OpenBao.
  if grep -q -e NOTIFY_ -e openbao <<<"$spec" || [ "$(grep -c ' secretName: ' <<<"$spec" || true)" != 1 ] \
     || [ "$(grep -c ' mountPath: ' <<<"$spec" || true)" != 1 ]; then
    echo "FAIL R23: the Job has another volume than the name server's key, or a notify step, without notifyDomain.domain"; fail=1
  fi

  # R29: publishing has its way to the name server and its one read of the registry, and both go with it.
  local nopub
  nopub="$(mktemp)"
  if ! grep -q '^  name: .*-registry$' "$out" || ! grep -q -F 'resourceNames: ["sovereign-network-registry"]' "$out" || ! grep -q '^          port: 8081$' "$out"; then
    echo "FAIL R29: the Job has no way to the name server or may not read the network registry"; fail=1
  fi
  if ! render "$dir" "$nopub" --set dns.publish.enabled=false || ! grep -q 'admin POST /api/dkim' "$nopub" \
     || grep -q -e '^  name: .*-registry$' -e 'name-server-api' -e 'port: 8081$' "$nopub"; then
    echo "FAIL R29: with dns.publish.enabled=false a right, a volume or a network rule of the publishing stays, or the domain is not signed"; fail=1
  fi
  rm -f "$nopub"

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
  mutate R22 setup-job.yaml '($hashed | sha256sum | trunc 10)' '($pod | sha256sum | trunc 10)'
  mutate R22 setup-job.yaml '{{ .Values.setupJob.activeDeadlineSeconds }}' '1800'
  mutate R22 setup-job.yaml '{{ .Values.setupJob.backoffLimit }}' '6'
  mutate R3 setup-job.yaml $'  activeDeadlineSeconds: {{ .Values.setupJob.activeDeadlineSeconds }}\n' ''
  mutate R4 setup-job.yaml '"SMTP_PASS": "${B64_PASS}"' '"OTHER": "${B64_PASS}"'
  mutate R5 setup-job.yaml 'log "principal ${SUBMISSION_USER} confirmed"' 'log "principal checked"'
  mutate R6 _helpers.tpl '  {{- $pwd = randAlphaNum 32 -}}' $'  {{- $m := lookup "v1" "Secret" "catalyst-system" "sovereign-smtp-credentials" -}}\n  {{- $pwd = randAlphaNum 32 -}}'
  mutate R7 networkpolicy.yaml $'    - to:\n        - podSelector:\n' $'    - to:\n        - namespaceSelector:\n'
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
  mutate R25 mail-domain.yaml '{ [ "${a}" != "data" ] && [ "${a}" != "fieldAlreadyExists" ]; }' '[ "${a}" != "data" ]'
  mutate R26 mail-domain.yaml $'for role in postmaster abuse; do\n  printf' $'for role in postmaster; do\n  printf'
  mutate R27 mail-domain.yaml '  if [ "$(joined /tmp/dns-have)" != "$(joined /tmp/dns-want)" ]; then' '  if false; then'
  mutate R28 mail-domain.yaml 'dns_login | curl -sS -m 20 -K -' 'dns_login | curl -sS -m 20 -H "$(dns_login)"'
  mutate R29 mail-domain.yaml '{{- if and .Values.dns.publish.enabled (include' '{{- if and true (include'
  mutate R30 mail-domain.yaml '    200) zone="${candidate}"; break ;;' '    200) zone="${candidate}" ;;'
  mutate R30 mail-domain.yaml '  candidates="${candidates} ${parent}"' '  :'
  mutate R30 mail-domain.yaml 'if [ -z "${zone}" ]; then log' 'if false; then log'
  return "$rc"
}

if [ "${1:-}" = "--self-test" ]; then
  self_test
  exit $?
fi
chart="${1:-$here/..}"
chart="$(cd "$chart" && pwd)"
if check "$chart"; then
  echo "PASS: setup Job is bounded, not a hook, reaches the admin API, can run again, takes no other party's password, the chart can deliver sign-in mail, and a green Job means a signed domain with its records published"
else
  exit 1
fi
