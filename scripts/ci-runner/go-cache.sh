#!/bin/sh
# go-cache.sh: Go's build cache and module cache of this machine, shared by the jobs of pull
# requests. run-workflow.sh sources it (go_cache_take) for a pull request's workflow and for nothing
# else: a push, a dispatch and a run on main (run-main.sh) compile from nothing.
#
#   sh go-cache.sh trim        within the limits below, at most once an hour (after a workflow)
#   sh go-cache.sh trim now    the same at once (free-disk.sh)
#   sh go-cache.sh empty       the next workflows start with an empty cache; safe while jobs run
#   sh go-cache.sh size        what it holds
#
# The folder (/var/lib/ci/gocache) holds generations: current -> g.<time>.<pid>/{build,mod}. A workflow
# holds a shared lock on the .users file of the generation it uses. To empty the cache is to point
# current at a new generation; an old one is deleted when no workflow holds its lock, so a running job
# never loses a file. Go itself allows many processes at one cache: it writes the entries of the build
# cache under the hash of their content, and extracts a module under a lock, with a .partial mark that
# makes the next process extract it again when the first was cut.
#
# Limits, a value in the machine's /etc/ownci/machine.env wins:
#   OWNCI_GO_CACHE            1       0: this machine's jobs get no cache
#   OWNCI_GO_CACHE_BUILD_MB   30720   the build cache: the entries unused the longest go first
#   OWNCI_GO_CACHE_MOD_MB     15360   the module cache: over it a new generation begins
#   OWNCI_GO_CACHE_DAYS       14      a generation older than this gives way to a new one
# An entry of the build cache used in the last 5 hours stays whatever the size: a go command that runs
# has been told its path. (Go marks a use at most once an hour, and a workflow may run 4 hours.)

go_cache_dir="${OWNCI_GO_CACHE_DIR:-/var/lib/ci/gocache}"

# go_cache_new: a new, empty generation becomes the current one. Under the lock of the folder.
go_cache_new() {
  g="g.$(date +%s).$$"
  while [ -e "$go_cache_dir/$g" ]; do g="$g.1"; done
  mkdir -p "$go_cache_dir/$g/build" "$go_cache_dir/$g/mod" && : >> "$go_cache_dir/$g.users" || return 1
  ln -sfn "$g" "$go_cache_dir/current.new" && mv -T "$go_cache_dir/current.new" "$go_cache_dir/current"
}

# go_cache_take: sets GO_CACHE to the folder of the current generation and holds its lock on
# descriptor 3 (go_cache_leave gives it back), or leaves GO_CACHE empty and says why.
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
  for _ in 1 2 3; do
    if [ ! -d "$go_cache_dir/current/" ]; then
      (
        flock 9
        [ -d "$go_cache_dir/current/" ] || go_cache_new
      ) 9>> "$go_cache_dir/lock" || break
    fi
    g="$(readlink "$go_cache_dir/current")" || break
    # In a subshell first: a failed exec would end the calling script.
    (: >> "$go_cache_dir/$g.users") 2> /dev/null || break
    exec 3>> "$go_cache_dir/$g.users"
    # Deleted between the two lines above: the next generation.
    if flock -s 3 && [ -d "$go_cache_dir/$g/build" ]; then
      GO_CACHE="$go_cache_dir/$g"
      return 0
    fi
    exec 3>&-
  done
  echo "run-workflow: no Go cache: no generation of $go_cache_dir could be taken"
}
go_cache_leave() { exec 3>&-; }

# go_cache_sweep: deletes the generations that are not current and that no workflow holds.
go_cache_sweep() {
  cur="$(readlink "$go_cache_dir/current" 2> /dev/null || true)"
  for u in "$go_cache_dir"/g.*.users; do
    [ -e "$u" ] || continue
    old="${u%.users}"
    [ "${old##*/}" != "$cur" ] || continue
    (
      flock -n 8 || exit 0
      # Go writes the module cache read only.
      [ ! -d "$old" ] || chmod -R u+w "$old"
      rm -rf "$old" "$u"
      echo "go-cache: deleted the old generation ${old##*/}"
    ) 8>> "$u"
  done
}

go_cache_mb() { du -sm "$1" 2> /dev/null | cut -f1; }

# go_cache_oldest <kB>: from "<last use> <kB> <file>" lines, oldest first, the files to delete so that
# the sum falls to the limit; none that was used in the last 5 hours.
go_cache_oldest() {
  awk -v limit="$1" -v floor="$(($(date +%s) - 18000))" '
    {t[NR] = $1; k[NR] = $2; f[NR] = $3; sum += $2}
    END {for (i = 1; i <= NR && sum > limit && t[i] < floor; i++) {print f[i]; sum -= k[i]}}'
}

go_cache_trim() {
  [ -d "$go_cache_dir/current/" ] || return 0
  if [ "${1:-}" != now ] && [ -n "$(find "$go_cache_dir/trimmed" -mmin -60 2> /dev/null)" ]; then return 0; fi
  (
    flock -n 9 || exit 0
    : > "$go_cache_dir/trimmed"
    cur="$go_cache_dir/$(readlink "$go_cache_dir/current")"
    born="${cur##*/g.}"
    born="${born%%.*}"
    mod="$(go_cache_mb "$cur/mod")"
    if [ $(($(date +%s) - born)) -gt $((${OWNCI_GO_CACHE_DAYS:-14} * 86400)) ]; then
      go_cache_new
      echo "go-cache: a new generation: the old one is older than ${OWNCI_GO_CACHE_DAYS:-14} days"
    elif [ "${mod:-0}" -gt "${OWNCI_GO_CACHE_MOD_MB:-15360}" ]; then
      go_cache_new
      echo "go-cache: a new generation: the module cache held $mod MB, over ${OWNCI_GO_CACHE_MOD_MB:-15360}"
    else
      find "$cur/build" -mindepth 2 -type f -printf '%T@ %k %p\n' | sort -n |
        go_cache_oldest $((${OWNCI_GO_CACHE_BUILD_MB:-30720} * 1024)) > "$go_cache_dir/gone"
      if [ -s "$go_cache_dir/gone" ]; then
        xargs rm -f -- < "$go_cache_dir/gone"
        echo "go-cache: $(wc -l < "$go_cache_dir/gone") entries of the build cache deleted, the longest unused"
      fi
      rm -f "$go_cache_dir/gone"
    fi
    go_cache_sweep
  ) 9>> "$go_cache_dir/lock"
}

go_cache_empty() {
  [ -d "$go_cache_dir/current/" ] || return 0
  (
    flock 9
    go_cache_new
    echo "go-cache: a new, empty generation; the old one goes when the last workflow that uses it ends"
    go_cache_sweep
  ) 9>> "$go_cache_dir/lock"
}

case "${0##*/}" in
  go-cache.sh)
    set -eu
    if [ -f "${OWNCI_MACHINE_ENV:-/etc/ownci/machine.env}" ]; then . "${OWNCI_MACHINE_ENV:-/etc/ownci/machine.env}"; fi
    case "${1:-}" in
      trim) go_cache_trim "${2:-}" ;;
      empty) go_cache_empty ;;
      size) if [ -d "$go_cache_dir/current/" ]; then du -shL "$go_cache_dir/current/build" "$go_cache_dir/current/mod"; fi ;;
      *)
        echo "usage: go-cache.sh trim [now] | empty | size"
        exit 2
        ;;
    esac
    ;;
esac
