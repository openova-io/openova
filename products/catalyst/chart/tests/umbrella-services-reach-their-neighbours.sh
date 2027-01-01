#!/usr/bin/env bash
# bp-catalyst-platform: the umbrella's services reach their neighbours on a new
# installation.
#
#   Mail. The notices go out through the installation's own mail server. Its
#   login (Secret sovereign-smtp-credentials) is written after this chart has
#   rendered, so notification mounts it as an optional volume and reads it on
#   every send; auth sends no mail and has no such login. The parent's mail Service name exists on the parent alone: a render
#   for a Sovereign that holds it fails here.
#
#   Egress. catalyst-api passes /ops through to ops-records on 8081 and the
#   machine migrations to their controller on 8080. Both must be admitted by
#   the baseline of its namespace, for that Pod and port only.
#
# Usage: bash tests/umbrella-services-reach-their-neighbours.sh [CHART_DIR]   (yq v4, jq, helm v3)

set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
helm dependency build --skip-refresh "$CHART_DIR" > /dev/null
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
cd "$CHART_DIR"

PARENT_HOST=stalwart-web.stalwart.svc.cluster.local
PARENT_SENDER=noreply@openova.io
SLOT95=../../../clusters/_template/bootstrap-kit/95-bp-stalwart-sovereign.yaml
FAILED=0

# shellcheck disable=SC2016  # the $ names are jq's
DEFS='
def find($kind; $name; $ns):
  [.[] | select(.kind == $kind and .metadata.name == $name and .metadata.namespace == $ns)]
  | if length == 1 then .[0] else error("\($kind) \($ns)/\($name): \(length) objects") end;
def decoded: (.data // {}) | map_values((. // "") | @base64d);
def smtp: find("Secret"; "org-services-secrets"; "org-services")
  | ((.stringData // {}) + decoded) | [.SMTP_HOST, .SMTP_PORT, .SMTP_FROM, .SMTP_USER] | map(. // "");
def holders: [.[] | . as $d
  | select([.., (select(.kind == "Secret") | decoded | .[])]
      | any(type == "string" and test("^\\s*" + $host)))
  | "\($d.kind)/\($d.metadata.name)"];
def pod($name): find("Deployment"; $name; "org-services").spec.template.spec;
def dir($name): [pod($name).containers[0].env[]? | select(.name == "SMTP_SETTINGS_DIR") | .value // ""];
def mounts($name): [pod($name).containers[0].volumeMounts[]? | select(.mountPath == $mount)];
def login($name): [pod($name).volumes[]?.secret | select(.secretName? == "sovereign-smtp-credentials")];
def egress($ns): [find("CiliumNetworkPolicy"; "baseline-default-deny"; "catalyst-system").spec.egress[]
  | select(any(.toEndpoints[]?; .matchLabels["k8s:io.kubernetes.pod.namespace"]? == $ns))];
def only($ns; $labels; $port): egress($ns)
  | length == 1
    and .[0].toEndpoints == [{matchLabels: ({"k8s:io.kubernetes.pod.namespace": $ns} + $labels)}]
    and .[0].toPorts == [{ports: [{port: $port, protocol: "TCP"}]}];
'

render() { # $1=name, rest=helm arguments
  local out="$TMP/$1"
  shift
  helm template smoke . --namespace catalyst-system \
    --set ingress.marketplace.enabled=true \
    --set 'ingress.hosts.marketplace.host=marketplace.sovereign.example' \
    "$@" > "$out.yaml"
  yq ea -o=json -I=0 '.' "$out.yaml" | jq -s 'map(select(. != null))' > "$out.json"
}

check() { # $1=render, $2=text, $3=jq expression that must be true
  local got
  got="$(jq -r --arg host "$PARENT_HOST" --arg sender "$PARENT_SENDER" \
    --arg mount /var/run/secrets/sovereign-smtp "$DEFS $3" "$TMP/$1.json" 2>&1)" || true
  if [ "$got" = true ]; then
    echo "  PASS  $2"
  else
    echo "  FAIL  $2 (got: $got)"
    FAILED=$((FAILED + 1))
  fi
}

render sovereign --set global.sovereignFQDN=sovereign.example
render relay --set global.sovereignFQDN=sovereign.example --set catalystApi.notification.mailMode=relay
render parent

for r in sovereign relay; do
  check "$r" "$r: no object holds the parent's mail host" \
    'holders | if . == [] then true else join(" ") end'
  check "$r" "$r: org-services-secrets names neither the parent's host nor its sender" \
    'smtp | .[0] == "" and .[2] != $sender and .[3] != $sender'
done

name=notification
check sovereign "sovereign: $name reads the mail login from its mounted directory" \
  "dir(\"$name\") == [\$mount] and (mounts(\"$name\") | length == 1 and .[0].readOnly == true)"
check sovereign "sovereign: $name starts before the mail login exists (optional volume)" \
  "login(\"$name\") | length == 1 and .[0].optional == true"
check sovereign "sovereign: $name mounts the five keys of the mail login" \
  "login(\"$name\")[0].items | map(.key) | sort == [\"smtp-from\", \"smtp-host\", \"smtp-pass\", \"smtp-port\", \"smtp-user\"]"
for r in relay parent; do
  check "$r" "$r: $name mounts no such login" \
    "(dir(\"$name\") - [\"\"]) == [] and mounts(\"$name\") == [] and login(\"$name\") == []"
done
for r in sovereign relay parent; do
  check "$r" "$r: auth mounts no mail login" \
    'dir("auth") == [] and mounts("auth") == [] and login("auth") == []'
done

check parent "parent: org-services-secrets keeps the parent's mail server, sender and user" \
  'smtp == [$host, "587", $sender, $sender]'
# The search above must be able to find the host at all.
check parent "parent: the search for the parent's mail host finds it" 'holders != []'

if [ -f "$SLOT95" ]; then
  yq ea -o=json -I=0 '.' "$SLOT95" | jq -s 'map(select(.kind? == "HelmRelease"))' > "$TMP/slot95.json"
  check slot95 "kit slot 95: the mail login is reflected into org-services and chargeback" \
    '.[0].spec.values.sovereignSMTPCredentialsMirror.reflectionNamespaces | split(",") | contains(["org-services", "chargeback"])'
else
  echo "  NOT RUN  kit slot 95 is not beside this chart"
fi

check sovereign "baseline: egress to ops-records on 8081 only" \
  'only("ops-records"; {"k8s:app.kubernetes.io/name": "ops-records"}; "8081")'
check sovereign "baseline: egress to vm-migration-system on 8080 only" \
  'only("vm-migration-system"; {"k8s:app.kubernetes.io/name": "bp-vm-migration", "k8s:app.kubernetes.io/component": "controller"}; "8080")'

if [ "$FAILED" != 0 ]; then
  echo "FAIL: $FAILED check(s)"
  exit 1
fi
echo "ALL PASS"
