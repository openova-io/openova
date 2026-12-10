# ACC-201 spike sandbox shell. Records every line the shell ran into $HOME/ran.log.
cd "$HOME" || exit 1
PS1='$ '
unset HISTFILE
HISTCONTROL=
HISTSIZE=1000
__ran="$HOME/ran.log"
printf -- '--- start %s\n' "$(date +%s%N)" >> "$__ran"
[ -f "$HOME/preload-history" ] && history -r "$HOME/preload-history"
__last=
__armed=
__log() {
  local h n rest
  h=$(HISTTIMEFORMAT= builtin history 1)
  read -r n rest <<< "$h"
  [ -n "$n" ] || return 0
  [ "$n" = "$__last" ] && return 0
  __last=$n
  printf '%s\n' "$rest" >> "$__ran"
}
__dbg() {
  [ -n "$__armed" ] || return 0
  case "$BASH_COMMAND" in __pc*) return 0 ;; esac
  __armed=
  __log
}
__pc() {
  [ -n "$__armed" ] && __log
  __armed=1
}
trap '__dbg' DEBUG
PROMPT_COMMAND=__pc
