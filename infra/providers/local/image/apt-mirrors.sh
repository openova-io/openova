#!/bin/sh
# apt-mirrors.sh <mirror>...: points apt at the first Ubuntu mirror of the list that answers and
# fetches its package lists. The Containerfile runs it with its build argument APT_MIRRORS.
#
# A mirror is the base URL of an Ubuntu archive that carries the release pockets and the security
# pocket (<codename>, -updates, -backports and -security), so one mirror is the whole source list.
# The mirrors are tried in order. Each is first asked for the InRelease file of its security pocket
# with apt's timeout at PROBE_TIMEOUT seconds and no retry, so a host that does not answer costs
# seconds, not the minutes of the retries below. A mirror that answers becomes the source list and
# apt-get update runs against it with the retries and timeouts of /etc/apt/apt.conf.d and
# --error-on=any: a list it fails to fetch fails the update (without it apt-get update exits 0 with
# a warning) and the next mirror is tried. The first mirror whose update succeeds stays the source
# list of the image. Exit 0 then; exit 1, naming every mirror tried and what it did, when none
# succeeds; exit 2 when no mirror is given.
#
# APT_SOURCES_LIST (default /etc/apt/sources.list) and APT_CODENAME (default VERSION_CODENAME of
# /etc/os-release) exist for the self-test of scripts/local-pack.sh, which runs this file against
# stand-ins for apt-helper and apt-get.
set -u
PROBE_TIMEOUT=5
list=${APT_SOURCES_LIST:-/etc/apt/sources.list}
# shellcheck disable=SC1091
codename=${APT_CODENAME:-$(. /etc/os-release && printf '%s' "${VERSION_CODENAME:-}")}
PATH=$PATH:/usr/lib/apt
if [ "$#" = 0 ]; then
  echo "apt-mirrors: no mirror given (the build argument APT_MIRRORS is empty)" >&2
  exit 2
fi
if [ -z "$codename" ]; then
  echo "apt-mirrors: the codename of the release is unknown" >&2
  exit 2
fi
probe=$(mktemp -d) || exit 2
tried=""
for m in "$@"; do
  m=${m%/}
  t0=$(date +%s)
  echo "apt-mirrors: $m: probe dists/$codename-security/InRelease (timeout ${PROBE_TIMEOUT}s, no retry)"
  if ! apt-helper -o Acquire::Retries=0 -o Acquire::http::Timeout=$PROBE_TIMEOUT \
      -o Acquire::https::Timeout=$PROBE_TIMEOUT -o APT::Sandbox::User=root \
      download-file "$m/dists/$codename-security/InRelease" "$probe/InRelease"; then
    echo "apt-mirrors: $m does not answer ($(($(date +%s) - t0))s): next mirror"
    tried="$tried${tried:+, }$m (no answer to the probe)"
    continue
  fi
  printf 'deb %s %s main restricted universe multiverse\n' "$m" "$codename" "$m" "$codename-updates" \
    "$m" "$codename-backports" "$m" "$codename-security" > "$list"
  t0=$(date +%s)
  if apt-get update --error-on=any; then
    echo "apt-mirrors: $m answered: apt-get update took $(($(date +%s) - t0))s"
    rm -rf "$probe"
    exit 0
  fi
  echo "apt-mirrors: apt-get update from $m failed after $(($(date +%s) - t0))s: next mirror"
  tried="$tried${tried:+, }$m (apt-get update failed)"
done
rm -rf "$probe"
echo "apt-mirrors: no mirror answered; tried in order: $tried" >&2
exit 1
