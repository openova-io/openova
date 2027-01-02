#!/usr/bin/env bash
# bp-network-policies: the Organization service reaches the Organizations'
# database (decision record 0049, step 1), and OpenBao sets its login there.
#
# The flows stand in allow-org-services by the identity of both ends:
# Service stands for the pods app=org-organizations and those of its hourly
# cleanup, app=org-organizations-erase-old-documents.
#   D1  the pods of the service may dial, on 5432 and on no other port,
#       exactly the instance pods of the Cluster org-pg and those of the shared
#       instances, which hold its database where org-pg is off; the one other
#       flow is that of app=org-organizations to catalyst-api on 8080, the
#       change of a team (ACC-630), which the cleanup does not have;
#   D2  those instance pods admit, on 5432 and on no other port, exactly the
#       pods of the service and the OpenBao server pods, whose database
#       engine changes the password of the service's own role;
#   D3  no rule names a whole namespace, and no other rule but the
#       traffic inside the namespace, which every allow object holds, admits a
#       peer to 5432;
#   D4  with org-services not enforced the object is not rendered;
#   D5  in allow-openbao the server pods, and no other pod, may dial exactly
#       those instance pods on 5432 and on no other port;
#   D6  the shared instances admit on 5432, of the whole namespace
#       org-services, the pods of the service only.
#
# Usage: bash tests/organizations-database-flow.sh [CHART_DIR]
# Needs: bash, helm, yq v4. No cluster.
export KUBECONFIG=/dev/null
set -uo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT
failures=0
check() { if [ "$2" = "$3" ]; then echo "  PASS  $1"; else echo "  FAIL  $1: got [$2], want [$3]"; failures=$((failures + 1)); fi; }
render() {  # $1 = enforced namespace, $2 = output file
  helm template np "${chart_dir}" --skip-tests --set enabled=true --set "enforcedNamespaces={$1}" >"$2" 2>"${tmp}/err" \
    || { echo "helm template failed:"; cat "${tmp}/err"; exit 1; }
}
q() { yq ea -o=json -I=0 "$1" "$2"; }

render org-services "${tmp}/on.yaml"
render shared-data "${tmp}/off.yaml"
render openbao "${tmp}/bao.yaml"
f="${tmp}/on.yaml"
specs='[select(.metadata.name == "allow-org-services") | .specs[]]'
service='{"app":"org-organizations","io.kubernetes.pod.namespace":"org-services"}'
cleanup='{"app":"org-organizations-erase-old-documents","io.kubernetes.pod.namespace":"org-services"}'
instance='{"cnpg.io/cluster":"org-pg","cnpg.io/podRole":"instance","io.kubernetes.pod.namespace":"org-services"}'
server='{"app.kubernetes.io/name":"openbao","component":"server","io.kubernetes.pod.namespace":"openbao"}'
api='{"app.kubernetes.io/name":"catalyst-api","io.kubernetes.pod.namespace":"catalyst-system"}'
api_ports='"toPorts":[{"ports":[{"port":"8080","protocol":"TCP"}]}]'
anywhere='"matchExpressions":[{"key":"io.cilium.k8s.policy.cluster","operator":"Exists"}]'
shared='{"cnpg.io/podRole":"instance","io.kubernetes.pod.namespace":"shared-data"}'
ports='"toPorts":[{"ports":[{"port":"5432","protocol":"TCP"}]}]'

echo "[organizations-database-flow]"
for app in "${service}" "${cleanup}"; do
  mine='.[] | select(.endpointSelector.matchLabels.app == "'"$(q .app - <<<"${app}" | tr -d '"')"'")'
  also=''
  [ "${app}" != "${service}" ] || also="{\"toEndpoints\":[{\"matchLabels\":${api}}],${api_ports}},"
  check "D1 the service dials the instances on 5432 only, and itself alone catalyst-api on 8080" \
    "$(q "${specs} | [${mine}"' | .egress[]] | sort_keys(..)' "${f}")" \
    "[{\"toEndpoints\":[{\"matchLabels\":${instance}}],${ports}},${also}{\"toEndpoints\":[{${anywhere},\"matchLabels\":${shared}}],${ports}}]"
  check "D1 that rule selects the service's pods" \
    "$(q "${specs} | [${mine}"' | .endpointSelector.matchLabels] | sort_keys(..)' "${f}")" "[${app}]"
done
check "D2 the instances admit the service and OpenBao on 5432 only" \
  "$(q "${specs}"' | [.[] | select(.endpointSelector.matchLabels."cnpg.io/cluster" == "org-pg") | .ingress[]] | sort_keys(..)' "${f}")" \
  "[{\"fromEndpoints\":[{\"matchLabels\":${service}},{\"matchLabels\":${cleanup}}],${ports}},{\"fromEndpoints\":[{\"matchLabels\":${server}}],${ports}}]"
check "D2 that rule selects the instances of org-pg" \
  "$(q "${specs}"' | [.[] | select(.endpointSelector.matchLabels."cnpg.io/cluster" == "org-pg") | .endpointSelector.matchLabels] | sort_keys(..)' "${f}")" \
  "[${instance}]"
check "D3 5432 is named in these six rules only" \
  "$(q "${specs}"' | [.[] | ((.ingress // []) + (.egress // []))[] | select(.toPorts[].ports[].port == "5432")] | length' "${f}")" 6
check "D4 not enforced, not rendered" \
  "$(q '[select(.metadata.name == "allow-org-services")] | length' "${tmp}/off.yaml")" 0
bao='[select(.metadata.name == "allow-openbao") | .specs[]]'
here='select(([(.toEndpoints // [])[] | select(.matchLabels."io.kubernetes.pod.namespace" == "org-services")] | length) > 0)'
check "D5 OpenBao dials the instances on 5432 only" \
  "$(q "${bao}"' | [.[] | (.egress // [])[] | '"${here}"'] | sort_keys(..)' "${tmp}/bao.yaml")" \
  "[{\"toEndpoints\":[{\"matchLabels\":${instance}}],${ports}}]"
check "D5 only its server pods do" \
  "$(q "${bao}"' | [.[] | select(([(.egress // [])[] | '"${here}"'] | length) > 0) | .endpointSelector.matchLabels] | sort_keys(..)' "${tmp}/bao.yaml")" \
  "[${server}]"
into='[select(.metadata.name == "allow-shared-data") | .. | select(tag == "!!map") | select(has("fromEndpoints"))]'
check "D6 the shared instances admit this service alone of its namespace" \
  "$(q "${into}"' | [.[].fromEndpoints[] | select(.matchLabels."io.kubernetes.pod.namespace" == "org-services")] | sort_keys(..)' "${tmp}/off.yaml")" \
  "[{${anywhere},\"matchLabels\":${service}},{${anywhere},\"matchLabels\":${cleanup}}]"
check "D6 that rule is for 5432 only" \
  "$(q "${into}"' | [.[] | select([.fromEndpoints[].matchLabels.app] | contains(["org-organizations"])) | {"toPorts": .toPorts}] | sort_keys(..)' "${tmp}/off.yaml")" \
  "[{${ports}}]"

if [ "${failures}" -gt 0 ]; then echo "organizations-database-flow: ${failures} failure(s)"; exit 1; fi
echo "organizations-database-flow: all cases pass"
