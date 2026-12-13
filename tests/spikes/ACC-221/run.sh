#!/bin/bash
# ACC-221 evidence run: run.sh default | window0
#   default  the domain controller keeps its default old password allowed period (60 minutes):
#            setup, the four guacd sessions, expiry, one account per session, policy matrix.
#   window0  control: the period is 0; setup, the NLA session and expiry again.
# Each phase starts a fresh lab and removes it at the end. The output goes to $R/evidence-<phase>.txt.
D=$(cd "$(dirname "$0")" && pwd)
source "$D/lab.env"
phase=${1:-default}
out="$R/evidence-$phase.txt"
[ -x "$R/plugins/openbao-plugin-secrets-ldap_linux_amd64_v1" ] || bash "$D/fetch-plugin.sh"

guaclines() { bash "$D/env.sh" logs acc221-guacd | wc -l; }
# The guacd lines a session added: channels loaded, security negotiated, errors. Parameter values
# are never logged by these patterns.
guacdelta() {
  bash "$D/env.sh" logs acc221-guacd | tail -n +"$(($1 + 1))" |
    grep -iE 'cliprdr|rdpdr|rdpsnd|drive|clipboard|security|negotiat|svc|filesystem|error|disconnect' |
    grep -v CNI | sed 's/^/  guacd| /'
}
session() {
  local before
  before=$(guaclines)
  bash "$D/drv.sh" session "$1"
  echo "-- guacd log lines of this session"
  guacdelta "$before"
}

{
  echo "== ACC-221 evidence, phase $phase, $(date -u +%FT%TZ)"
  bash "$D/env.sh" stop >/dev/null
  if [ "$phase" = window0 ]; then bash "$D/env.sh" start 0; else bash "$D/env.sh" start; fi
  bash "$D/build-driver.sh"
  bash "$D/wait-lab.sh"
  echo "== versions"
  "${P[@]}" exec acc221-dc samba --version 2>&1 | grep -v CNI
  bash "$D/env.sh" logs acc221-dc | grep '^provision: ok'
  echo "domain controller LDAPS certificate (made by env.sh start):"
  "${P[@]}" exec acc221-dc cat /var/lib/samba/private/tls/cert.pem 2>/dev/null | openssl x509 -noout -serial -subject
  "${P[@]}" exec acc221-bao bao version 2>&1 | grep -v CNI
  bash "$D/env.sh" logs acc221-guacd | grep -m1 -i 'proxy daemon'
  sha256sum "$R/plugins/openbao-plugin-secrets-ldap_linux_amd64_v1" | sed "s|$R/plugins/||"
  bash "$D/drv.sh" setup
  session nla
  echo "== directory record of the account after the two check-ins"
  bash "$D/ldapq.sh" acc-rdp-1
  if [ "$phase" = default ]; then
    session wrongpw
    session tls
    session control
  fi
  bash "$D/drv.sh" expiry
  if [ "$phase" = default ]; then
    bash "$D/drv.sh" second
    bash "$D/drv.sh" matrix
  fi
  echo "== removing the lab"
  bash "$D/env.sh" stop
} 2>&1 | tee "$out" | grep -E '^(==|RESULT|FAIL)'
echo "full output: $out ($(wc -l < "$out") lines)"
