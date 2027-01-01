#!/bin/sh
# registry-login.sh - log the runner host into ghcr.io with the login that only reads, as root.
#
# The credential is read from /etc/ownci/ghcr-read.token (root only) and handed to docker and
# helm on standard input; it is never printed and never put on a command line. It is used
# ONLY as a registry credential (docker login, helm registry login): it is not a job's token.
# The user name does not matter to ghcr.io when the password is a token; conformance-local's
# own login uses github.actor.
set -eu
file="${OWNCI_GHCR_READ_FILE:-/etc/ownci/ghcr-read.token}"
user="${OWNCI_GHCR_USER:-hatiyildiz}"
[ -s "$file" ] || { echo "registry-login: $file is missing or empty"; exit 1; }
docker login ghcr.io --username "$user" --password-stdin < "$file" > /dev/null
helm registry login ghcr.io --username "$user" --password-stdin < "$file" > /dev/null 2>&1
echo "registry-login: docker and helm are logged in to ghcr.io"
