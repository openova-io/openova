#!/usr/bin/env bash
# ACC-221 spike: build the domain controller and RDP server images in the private store.
set -euo pipefail
. "$(dirname "$0")/lab.env"
D="$(cd "$(dirname "$0")" && pwd)"
for n in dc rdp; do
  "${P[@]}" build -q -t "localhost/acc221-$n" -f "$D/$n.Containerfile" "$D" 2>&1 | grep -v CNI | tail -2
done
"${P[@]}" run --rm localhost/acc221-rdp sh -c 'apk info -v freerdp xvfb; ls /usr/bin | grep -i "shadow\|winpr"' 2>&1 | grep -v CNI
"${P[@]}" run --rm localhost/acc221-dc sh -c 'samba --version; apk info -v samba-dc; grep Bound /usr/share/samba/setup/idmap_init.ldif' 2>&1 | grep -v CNI
"${P[@]}" run --rm --entrypoint sh "$GUACD" -c '/opt/guacamole/sbin/guacd -v; find / -name "libfreerdp2.so*" 2>/dev/null | head -3' 2>&1 | grep -v CNI
