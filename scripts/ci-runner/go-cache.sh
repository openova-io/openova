#!/bin/sh
# go-cache.sh: Go's build cache and module cache of the pull requests on this machine, one folder for
# each: the jobs of a pull request take from it what an earlier run of the same pull request compiled,
# and never what another one wrote. run-workflow.sh sources it (go_cache_take) for a pull request's
# workflow and for nothing else: a push, a dispatch and a run on main (run-main.sh) compile from nothing.
#
#   sh go-cache.sh trim        within the limits below, at most once an hour (after a workflow)
#   sh go-cache.sh trim now    the same at once (free-disk.sh)
#   sh go-cache.sh empty       the next workflows start with an empty cache; safe while jobs run
#   sh go-cache.sh size        what it holds
#
# The folder (/var/lib/ci/gocache) holds pr-<number>/{build,mod}. A workflow holds a shared lock on
# pr-<number>.users while it runs, and a folder is deleted only under the whole lock, so a running job
# never loses a file. Go itself allows many processes at one cache: it writes the entries of the build
# cache under the hash of their content, and extracts a module under a lock, with a .partial mark that
# makes the next process extract it again when the first was cut.
#
# Limits, a value in the machine's /etc/ownci/machine.env wins:
#   OWNCI_GO_CACHE        1       0: this machine's jobs get no cache
#   OWNCI_GO_CACHE_MB     46080   all folders together: the ones unused the longest go first
#   OWNCI_GO_CACHE_DAYS   14      a folder no workflow used for so long goes

go_cache_dir="${OWNCI_GO_CACHE_DIR:-/var/lib/ci/gocache}"

# go_cache_take: sets GO_CACHE to the folder of the pull request PR and holds its lock on descriptor 3
# (go_cache_leave gives it back), or leaves GO_CACHE empty and says why.
go_cache_take() {
  GO_CACHE=""
  if [ "${OWNCI_GO_CACHE:-1}" = 0 ]; then
    echo "run-workflow: no Go cache: OWNCI_GO_CACHE=0 on this machine"
    return 0
  fi
  if ! mkdir -p "$go_cache_dir" 2> /dev/null || ! (: >> "$go_cache_dir/lock") 2> /dev/null; then
    echo "run-workflow: no Go cache: $go_cache_dir cannot be written"
    return 0
  fi
  c="$go_cache_dir/pr-$PR"
  for _ in 1 2 3; do
    # In a subshell first: a failed exec would end the calling script.
    (: >> "$c.users") 2> /dev/null || break
    exec 3>> "$c.users"
    # empty was asked for while a workflow used the folder: it goes before the next one takes it.
    if [ -e "$c.stale" ] && flock -n 3 && [ "$c.users" -ef "/proc/$$/fd/3" ]; then go_cache_delete "$c"; fi
    # Deleted between the lines above: once more.
    if flock -s 3 && [ "$c.users" -ef "/proc/$$/fd/3" ]; then
      if [ -e "$c.stale" ]; then
        exec 3>&-
        echo "run-workflow: no Go cache: the one of pull request $PR gives way to a new one when the workflows that use it have ended"
        return 0
      fi
      if mkdir -p "$c/build" "$c/mod" && touch "$c.users"; then
        GO_CACHE="$c"
        return 0
      fi
    fi
    exec 3>&-
  done
  echo "run-workflow: no Go cache: $c could not be taken"
}
go_cache_leave() { exec 3>&-; }

# go_cache_delete <folder>: under its whole lock. It is renamed first: a removal that is cut short leaves
# no half module behind, which Go would take for a whole one.
go_cache_delete() {
  gone="$go_cache_dir/gone.$$.${1##*/}"
  [ ! -d "$1" ] || mv -T "$1" "$gone" || return 1
  rm -f "$1.stale" "$1.users"
  go_cache_rm "$gone"
}
# Go writes the module cache read only.
go_cache_rm() { [ ! -d "$1" ] || { chmod -R u+w "$1" && rm -rf "$1"; }; }

go_cache_mb() { if [ -d "$1" ]; then du -sm "$1" 2> /dev/null | cut -f1; else echo 0; fi; }

# go_cache_each <limit MB> <days>: the folders from the last used to the longest unused; one that is over
# its days, or with which the sum passes the limit, is deleted when no workflow holds it. With a third
# word one that is held is marked stale. The folders g.<time> and the link current are of a runner that
# shared one cache among all pull requests: nothing uses them, they go.
go_cache_each() {
  for d in "$go_cache_dir"/pr-*/ "$go_cache_dir"/g.*/; do
    d="${d%/}"
    [ ! -d "$d" ] || [ -e "$d.users" ] || : > "$d.users"
  done
  rm -f "$go_cache_dir/current"
  for u in "$go_cache_dir"/*.users; do
    [ ! -e "$u" ] || printf '%s %s %s\n' "$(stat -c %Y "$u")" "$(go_cache_mb "${u%.users}")" "$u"
  done | sort -rn | awk -v limit="$1" -v from="$(($(date +%s) - $2 * 86400))" '
    $3 ~ /\/g\.[^\/]*$/ {print $2, $3; next}
    {sum += $2; if (sum > limit || $1 < from) print $2, $3}' |
    while read -r mb u; do
      c="${u%.users}"
      (
        if flock -n 8; then
          if go_cache_delete "$c"; then echo "go-cache: deleted ${c##*/} ($mb MB)"; else echo "go-cache: could not delete ${c##*/}"; fi
        elif [ -n "${3:-}" ]; then
          : > "$c.stale"
        fi
      ) 8>> "$u"
    done
}

go_cache_trim() {
  [ -d "$go_cache_dir" ] || return 0
  if [ "${1:-}" != now ] && [ -n "$(find "$go_cache_dir/trimmed" -mmin -60 2> /dev/null)" ]; then return 0; fi
  (
    flock -n 9 || exit 0
    : > "$go_cache_dir/trimmed"
    go_cache_each "${OWNCI_GO_CACHE_MB:-46080}" "${OWNCI_GO_CACHE_DAYS:-14}"
    # What a removal that was cut short left.
    for d in "$go_cache_dir"/gone.*/; do
      p="${d#"$go_cache_dir"/gone.}"
      kill -0 "${p%%.*}" 2> /dev/null || go_cache_rm "${d%/}"
    done
  ) 9>> "$go_cache_dir/lock"
}

go_cache_empty() {
  [ -d "$go_cache_dir" ] || return 0
  (
    flock 9
    go_cache_each -1 0 stale
    echo "go-cache: empty; a folder in use goes when the last workflow that uses it has ended"
  ) 9>> "$go_cache_dir/lock"
}

case "${0##*/}" in
  go-cache.sh)
    set -eu
    if [ -f "${OWNCI_MACHINE_ENV:-/etc/ownci/machine.env}" ]; then . "${OWNCI_MACHINE_ENV:-/etc/ownci/machine.env}"; fi
    case "${1:-}" in
      trim) go_cache_trim "${2:-}" ;;
      empty) go_cache_empty ;;
      size) if [ -d "$go_cache_dir" ]; then du -sh "$go_cache_dir"/pr-*/ 2> /dev/null || echo 0; fi ;;
      *)
        echo "usage: go-cache.sh trim [now] | empty | size"
        exit 2
        ;;
    esac
    ;;
esac
