#!/bin/bash
# ACC-221 lab: wait (at most 3 minutes) until the domain controller answers LDAPS and the
# whole selftest passes, then print the selftest.
D=$(cd "$(dirname "$0")" && pwd)
for i in $(seq 1 18); do
  if bash "$D/drv.sh" selftest >/dev/null 2>&1; then
    echo "lab ready after about $((i * 10)) s"
    bash "$D/drv.sh" selftest
    exit 0
  fi
  sleep 10
done
echo "lab not ready after 180 s"
bash "$D/drv.sh" selftest
exit 1
