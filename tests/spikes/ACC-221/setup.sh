#!/usr/bin/env bash
# ACC-221 spike: pull the images into a private podman store and show what they carry.
set -euo pipefail
. "$(dirname "$0")/lab.env"
touch "$R/KEEP"
for i in "$ALPINE" "$BAO" "$GUACD"; do "${P[@]}" pull -q "$i" 2>&1 | grep -v CNI; done
"${P[@]}" images --digests --format '{{.Repository}}:{{.Tag}} {{.Digest}} {{.Size}}' 2>&1 | grep -v CNI
echo "--- alpine packages"
"${P[@]}" run --rm "$ALPINE" sh -c 'apk update -q >/dev/null; apk search -x samba-dc freerdp freerdp-server freerdp-shadow xvfb openldap-clients; apk info -L freerdp 2>/dev/null | head -0; cat /etc/alpine-release' 2>&1 | grep -v CNI
echo "--- openbao builtin ldap plugin"
"${P[@]}" run --rm --entrypoint bao "$BAO" version 2>&1 | grep -v CNI
du -sh "$R/store"
