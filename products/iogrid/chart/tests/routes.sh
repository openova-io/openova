#!/usr/bin/env bash
# bp-iogrid chart test: bash products/iogrid/chart/tests/routes.sh [<chart dir>]
#
# Which service the public routes give a path to. The other half of iogrid.routes in _helpers.tpl:
# OPEN are the paths machines, phones and customers call, each with the service that must answer;
# CLOSED are paths of the same services that trust their caller, and new ones nobody has decided about.
# Also: every route names one HTTPS listener; the two streams of a machine reach their service over
# HTTP/2 and have no time limit; a regular expression has ^ and $, some gateways search in the path;
# every rule marks its requests as coming from outside and takes out the headers of INNER.
# Needs helm, yq (mikefarah) and jq.
set -euo pipefail

CHART="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
CI="$CHART/ci/render-values.yaml"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
U=11111111-1111-4111-8111-111111111111
WEB=grid.acme.example.org API=api-grid.acme.example.org ADMIN=admin-grid.acme.example.org BUILD=build-grid.acme.example.org

# What only a service of the release may say, and the addresses that the gateway does not write itself.
INNER='["x-iogrid-user-id", "x-iogrid-user-roles", "x-iogrid-user-email", "x-iogrid-session-id", "x-iogrid-workload", "forwarded", "true-client-ip", "cf-connecting-ip", "x-real-ip"]'

cat > "$TMP/open" <<END
$WEB web / /sign-in /api/v1/me
$ADMIN admin / /account
$API providers-svc /api/v1/providers/pair /api/v1/providers/address /api/v1/providers/$U/capabilities /iogrid.providers.v1.SchedulingService/StreamHeartbeats
$API workloads-svc /iogrid.workloads.v1.WorkloadDispatchService/Dispatch /v1/providers/$U/assigned-workloads
$API workloads-svc /v1/providers/$U/assigned-workloads/$U/status /v1/providers/$U/assigned-workloads/$U/logs
$API workloads-svc /v1/providers/$U/assigned-workloads/$U/source /v1/providers/$U/assigned-workloads/$U/artifacts/App.ipa
$API vpn-svc /v1/vpn/regions /v1/vpn/regions/us-east-1/providers /v1/vpn/sessions /v1/vpn/sessions/mobile /v1/vpn/sessions/$U
$API vpn-svc /v1/vpn/sessions/$U/confirm /v1/vpn/sessions/$U/refresh /v1/vpn/sessions/$U/terminate /v1/vpn/sessions/$U/failover
$API vpn-svc /v1/vpn/sessions/$U/heartbeat /v1/vpn/sessions/$U/bind-provider /v1/vpn/sessions/$U/bind-customer-wg-key
$API vpn-svc /v1/vpn/customers/$U/sessions /v1/vpn/customers/$U/sessions/terminate-all
$API vpn-svc /v1/vpn/providers/$U/register /v1/vpn/providers/$U/candidates /v1/vpn/providers/$U/health /v1/vpn/providers/$U/offline
$API vpn-svc /v1/vpn/providers/$U/assigned-sessions /v1/vpn/providers/$U/bound-sessions
$API identity-svc /v1/auth/magic-link/request /v1/auth/magic-link/complete /v1/auth/refresh /v1/auth/sign-out
$API gateway-bff /healthz /api/v1/me /api/v1/provide/pairing-tokens /status/transparency/2026/4 /status/posture /status/uptime
$BUILD build-gateway /v1/xcode-versions /v1/builds /v1/builds/b1 /v1/builds/b1/logs /v1/builds/b1/source /v1/builds/b1/lease /v1/builds/b1/artifacts/App.ipa
$BUILD build-gateway /v1/builds/b1/install-links /v1/builds/b1/install-links/0123456789abcdef0123456789abcdef
$BUILD build-gateway /v1/install-links/lookup /v1/installs /v1/installs/events /v1/installs/current /v1/installs/current/app /v1/installs/current/rights
END
# Behind the API host these may end at gateway-bff, which knows no such path, and nowhere else.
cat > "$TMP/closed" <<END
$API /iogrid.workloads.v1.WorkloadSubmissionService/SubmitWorkload /iogrid.workloads.v1.WorkloadSubmissionService/GetWorkload
$API /iogrid.workloads.v1.WorkloadSubmissionService/ListWorkloads /iogrid.workloads.v1.WorkloadSubmissionService/CancelWorkload
$API /iogrid.workloads.v1.WorkloadSubmissionService/StreamWorkloadEvents
$API /iogrid.workloads.v1.WorkloadDispatchService/AckAssignment /iogrid.workloads.v1.WorkloadDispatchService/GetAssignment
$API /iogrid.providers.v1.ProviderRegistrationService/IssuePairingToken /iogrid.providers.v1.ProviderRegistrationService/PairDaemon
$API /iogrid.providers.v1.ProviderRegistrationService/GetPairing /internal/v1/providers/$U/build-trust /internal/v1/builds/b1/job
$API /iogrid.providers.v1.ProviderRegistrationService/GetProvider /iogrid.providers.v1.ProviderRegistrationService/ListProviders
$API /iogrid.providers.v1.ProviderRegistrationService/DeactivateProvider /iogrid.providers.v1.ProviderRegistrationService/SetPrimaryProvider
$API /iogrid.providers.v1.ProviderRegistrationService/UpdateHostInfo /iogrid.providers.v1.ProviderRegistrationService/UpdateCapabilityInventory
$API /iogrid.providers.v1.SchedulingService/GetSchedulingConfig /iogrid.providers.v1.SchedulingService/UpdateSchedulingConfig
$API /iogrid.providers.v1.SchedulingService/GetCurrentState /iogrid.providers.v1.SchedulingService/StreamHeartbeats/x
$API /iogrid.providers.v1.DashboardService/ListAuditEvents /iogrid.identity.v1.IdentityService/GetUser /iogrid.identity.v1.AuthService/CompleteSiwsBinding
$API /iogrid.antiabuse.v1.AbuseFilterService/CheckDomain /iogrid.billing.v1.BillingService/GetBalance
$API /internal/v1/providers/$U/public-key /internal/v1/users/$U/wallet /internal/v1/users/sign-in
$API /v1/users/$U /v1/auth/siws/complete /v1/auth/magic-link /v1/vpn/sessions/$U/settle /v1/vpn/anything-new
$API /v1/providers/$U/anything-new /api/v1/providers/$U/anything-new /api/v1/providers/address/x
$API /v1/providers/$U/assigned-workloads/j1/artifacts /v1/providers/$U/assigned-workloads/j1/anything-new
$BUILD /internal/v1/builds/b1/job /internal/v1/builds/b1/source /internal/v1/builds/b1/artifacts/App.ipa
$BUILD / /metrics /internal/v1/builds/b1/status /internal/v1/builds/b1/logs /v1/builds/b1/artifacts /v1/anything-new
$BUILD /internal/v1/workspaces/$U/builds/b1/install-links /v1/builds/b1/install-links/x /v1/builds/b1/lease/x /v1/builds/b1/anything-new
$BUILD /v1/install-links /v1/install-links/x /v1/installs/x /v1/installs/ /v1/installs/events/ /v1/installs/events/x /v1/installs/events/app /v1/installs/current/ /v1/installs/current/anything-new /v1/installs/current/app/x /x/v1/installs
$API /internal/v1/workspaces/$U/builds/b1/install-links /v1/install-links/lookup /v1/installs /v1/installs/current/app
END

# judge <json list of objects> [<open paths>]: one line for each fault, and nothing else
judge() {
  jq -r --rawfile open "${2:-$TMP/open}" --rawfile closed "$TMP/closed" --arg api "$API" --argjson inner "$INNER" '
    ([.[] | select(.kind == "Service") | .metadata.name as $n | .spec.ports[] | {key: "\($n):\(.port)", value: (.appProtocol // "")}] | from_entries) as $speaks
    | [.[] | select(.kind == "HTTPRoute") | .metadata.name as $route | .spec as $s | $s.rules[] | . as $rule | (.matches // [{}])[]
       | {route: $route, hosts: ($s.hostnames // []), type: (.path.type // "PathPrefix"), value: (.path.value // "/"),
          to: ([$rule.backendRefs[]?.name] | join("+")), port: ($rule.backendRefs[0].port // 0), limit: ($rule.timeouts // {} | tojson)}] as $rules
    | ({request: "0s"} | tojson) as $open_end
    # An exact path wins over a regular expression, that over the longest prefix.
    | def target($host; $path): [$rules[] | select(.hosts | index($host))
        | (.value | rtrimstr("/")) as $v
        | select(if .type == "Exact" then .value == $path elif .type == "RegularExpression" then (.value as $r | $path | test($r)) else ($path == $v or ($path | startswith($v + "/"))) end)
        | . + {rank: [{Exact: 3, RegularExpression: 2, PathPrefix: 1}[.type], (.value | length)]}] | max_by(.rank);
    ([$open | split("\n")[] | select(. != "") | split(" ") | .[0] as $h | .[1] as $w | .[2:][] as $p | target($h; $p) as $t
      | select($t.to != "grid-\($w)") | "\($h)\($p) goes to \($t.to // "nobody"), must go to grid-\($w)"]
    + [$closed | split("\n")[] | select(. != "") | split(" ") | .[0] as $h | .[1:][] as $p | target($h; $p) as $t
      | select($t != null and ($h != $api or $t.to != "grid-gateway-bff")) | "\($h)\($p) is public, at \($t.to)"]
    + [$api as $h | "/metrics" as $p | target($h; $p) as $t | select($t != null) | "\($h)\($p) is public, at \($t.to)"]
    + [("/iogrid.workloads.v1.WorkloadDispatchService/Dispatch", "/iogrid.providers.v1.SchedulingService/StreamHeartbeats") as $p | target($api; $p) as $t
      | select($t.limit != $open_end or $speaks["\($t.to):\($t.port)"] != "kubernetes.io/h2c") | "\($p) needs HTTP/2 to its service and no time limit"]
    # Streams stay open for days, and the files of a build have up to 500 MB. The whole of timeouts counts: the
    # gateway has a second limit, backendRequest, that cuts a stream as well.
    + [$rules[] | select(.limit != $open_end) | "\(.route): \(.value) has a time limit"]
    + [$rules[] | select(.type == "RegularExpression" and (.value | test("^\\^.*\\$$") | not)) | "\(.route): \(.value) needs ^ and $"]
    + [$rules[] | select(.hosts == []) | "\(.route) names no host"]
    + [.[] | select(.kind == "HTTPRoute") | .metadata.name as $n | .spec.rules[] | "\($n) to \(.backendRefs[0].name)" as $rule
        | [.filters[]? | select(.type == "RequestHeaderModifier") | .requestHeaderModifier] as $change
        | (select([$change[].set[]? | select((.name | ascii_downcase) == "x-iogrid-from-outside" and .value == "1")] | length != 1) | "\($rule): no mark that a request comes from outside"),
          (($inner - [$change[].remove[]? | ascii_downcase]) | select(. != []) | "\($rule): a caller may send \(join(" "))")]
    + [.[] | select(.kind == "HTTPRoute") | .metadata.name as $n | .spec.parentRefs[] | select((.sectionName // "") | test("^console-https-") | not) | "\($n) names no HTTPS listener"]
    ) | unique[]' "$1"
}
render() { helm template grid "$CHART" -n default -f "$CI" --set builds.enabled=true --set builds.databaseCredential=d --set builds.storageAddress=https://o.example.org \
  --set builds.apiKeyCredential=k --set builds.workspace=$U --set builds.user=$U --set builds.storageBucket=grid-builds --set builds.storageKeyIdCredential=i --set builds.storageKeyCredential=s "$@" > "$TMP/raw.yaml"; yq -o=json -I=0 '.' "$TMP/raw.yaml" | jq -s 'map(select(. != null))'; }

bad=0
render > "$TMP/all.json"
judge "$TMP/all.json" > "$TMP/faults"
if [ -s "$TMP/faults" ]; then echo "FAIL the public paths" >&2; sed 's/^/     /' "$TMP/faults" >&2; bad=1; else echo "ok   every open path reaches its service, every closed one is closed"; fi

# The judge itself: each change must be seen.
sees() { # <what> <text> <jq change>
  jq "$3" "$TMP/all.json" > "$TMP/changed.json"
  if cmp -s "$TMP/all.json" "$TMP/changed.json"; then echo "FAIL the change does nothing: $1" >&2; bad=1; return; fi
  judge "$TMP/changed.json" > "$TMP/faults"
  if grep -qF -- "$2" "$TMP/faults"; then echo "ok   seen: $1"; else echo "FAIL not seen: $1" >&2; bad=1; fi
}
API_ROUTE='(.[] | select(.kind == "HTTPRoute" and .metadata.name == "grid-api"))'
sees "a whole service behind one prefix" "WorkloadSubmissionService/SubmitWorkload is public, at grid-workloads-svc" \
  "$API_ROUTE.spec.rules += [{matches: [{path: {type: \"PathPrefix\", value: \"/iogrid.workloads.v1.WorkloadSubmissionService\"}}], backendRefs: [{name: \"grid-workloads-svc\", port: 8080}]}]"
sees "all of the VPN service" "/v1/vpn/sessions/$U/settle is public, at grid-vpn-svc" \
  "$API_ROUTE.spec.rules += [{matches: [{path: {type: \"PathPrefix\", value: \"/v1/vpn\"}}], backendRefs: [{name: \"grid-vpn-svc\", port: 8080}]}]"
sees "everything at gateway-bff" "/metrics is public" "$API_ROUTE.spec.rules += [{matches: [{path: {type: \"PathPrefix\", value: \"/\"}}], backendRefs: [{name: \"grid-gateway-bff\", port: 8080}]}]"
sees "the internal sign-in at its service" "/internal/v1/users/sign-in is public, at grid-identity-svc" \
  "$API_ROUTE.spec.rules += [{matches: [{path: {type: \"Exact\", value: \"/internal/v1/users/sign-in\"}}], backendRefs: [{name: \"grid-identity-svc\", port: 8080}]}]"
sees "a path forgotten" "goes to nobody, must go to grid-identity-svc" "$API_ROUTE.spec.rules |= map(select(.backendRefs[0].name != \"grid-identity-svc\"))"
sees "a regular expression without an end" "needs ^ and" "$API_ROUTE.spec.rules |= map(.matches |= map(if .path.type == \"RegularExpression\" then .path.value |= rtrimstr(\"\$\") else . end))"
sees "a time limit on the streams" "needs HTTP/2 to its service and no time limit" "$API_ROUTE.spec.rules |= map(.timeouts.request = \"60s\")"
sees "a time limit between the gateway and the service" "needs HTTP/2 to its service and no time limit" "$API_ROUTE.spec.rules |= map(.timeouts.backendRequest = \"30s\")"
sees "a time limit on the files of a build" "grid-build: ^/v1/builds" '(.[] | select(.kind == "HTTPRoute" and .metadata.name == "grid-build")).spec.rules[].timeouts.request = "60s"'
sees "a service that is not told to speak HTTP/2" "needs HTTP/2 to its service and no time limit" 'del(.[] | select(.kind == "Service") | .spec.ports[].appProtocol)'
sees "a rule without the mark" "grid-api to grid-gateway-bff: no mark that a request comes from outside" "$API_ROUTE.spec.rules |= map(if .backendRefs[0].name == \"grid-gateway-bff\" then del(.filters) else . end)"
sees "a mark that can be another one" "no mark that a request comes from outside" "$API_ROUTE.spec.rules[].filters[].requestHeaderModifier.set[].value = \"0\""
sees "a new rule without filters" "a caller may send x-iogrid-user-id" "$API_ROUTE.spec.rules += [{matches: [{path: {type: \"Exact\", value: \"/new\"}}], backendRefs: [{name: \"grid-vpn-svc\", port: 8080}]}]"
sees "a caller who names his role" "a caller may send x-iogrid-user-roles" "$API_ROUTE.spec.rules[].filters[].requestHeaderModifier.remove |= map(select(. != \"X-Iogrid-User-Roles\"))"
sees "a route on every listener" "names no HTTPS listener" '(.[] | select(.kind == "HTTPRoute") | .spec.parentRefs[]) |= del(.sectionName)'

# Builds are off: gateway-bff answers in the place of build-gateway, at the same paths, and says so.
helm template grid "$CHART" -n default -f "$CI" > "$TMP/raw.yaml"
yq -o=json -I=0 '.' "$TMP/raw.yaml" | jq -s 'map(select(. != null))' > "$TMP/off.json"
sed "s/^$BUILD build-gateway /$BUILD gateway-bff /" "$TMP/open" > "$TMP/open-off"
judge "$TMP/off.json" "$TMP/open-off" > "$TMP/faults"
if [ -s "$TMP/faults" ]; then echo "FAIL the public paths while builds are off" >&2; sed 's/^/     /' "$TMP/faults" >&2; bad=1; else echo "ok   while builds are off gateway-bff has their paths, and nothing else changes"; fi
hosts() { helm template grid "$CHART" -n default -f "$CI" "$@" > "$TMP/raw.yaml"; yq -N 'select(.kind == "HTTPRoute") | .spec.hostnames[]' "$TMP/raw.yaml" | sort | tr '\n' ' '; }
if [ "$(hosts)" = "$ADMIN $API $BUILD $WEB " ]; then echo "ok   four hosts"; else echo "FAIL the hosts" >&2; bad=1; fi
if [ "$(hosts --set-json openova.endpoints=[] --set route.hosts.web=w.acme.example.org --set route.hosts.api=a.acme.example.org --set route.hosts.admin=c.acme.example.org)" = "a.acme.example.org build-w.acme.example.org c.acme.example.org w.acme.example.org " ]; then
  echo "ok   without a name of its own the address for builds is build-<host of the website>"; else echo "FAIL the host for builds, installed by hand" >&2; bad=1; fi
if helm template grid "$CHART" -n default -f "$CI" --set route.parentRef.sectionName=console-http-acme > /dev/null 2> "$TMP/err"; then echo "FAIL a listener for plain HTTP is taken" >&2; bad=1
elif grep -qF "is a listener for plain HTTP" "$TMP/err"; then echo "ok   a listener for plain HTTP is refused"; else echo "FAIL another message" >&2; cat "$TMP/err" >&2; bad=1; fi

[ "$bad" = 0 ] || { echo "routes: FAILED" >&2; exit 1; }
echo "routes: all cases passed"
