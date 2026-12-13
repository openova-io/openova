#!/usr/bin/env bash
# Run one driver command inside the lab namespace (in the RDP server's container, which
# shares its /dev/shm with the RDP server for the account file).
set -uo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
. "$here/lab.env"
"${P[@]}" exec acc221-rdp /ctl/driver "$@" 2>&1 | grep -v 'CNI'
exit "${PIPESTATUS[0]}"
