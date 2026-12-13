#!/bin/bash
# ACC-221 lab: show when the password of one lab account last changed (pwdLastSet,
# whenChanged, badPwdCount) as the domain controller sees it. The administrator password is
# read from the file inside the container (-y), never put on a command line.
D=$(cd "$(dirname "$0")" && pwd)
source "$D/lab.env"
"${P[@]}" exec -e LDAPTLS_REQCERT=never acc221-dc ldapsearch -LLL -o ldif-wrap=no \
  -H ldaps://127.0.0.1 -D Administrator@lab.test -y /ctl/dc-admin \
  -b CN=Users,DC=lab,DC=test "(sAMAccountName=${1:-acc-rdp-1})" \
  sAMAccountName pwdLastSet whenChanged badPwdCount 2>&1 | grep -v CNI
