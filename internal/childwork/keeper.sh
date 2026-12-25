# Leads a script's process group and empties it. The engine writes a line to
# stop the group; end of input means that the engine died. Another line skips the
# grace period in $1. Processes of another user cannot be signalled: wait for them.
trap '' HUP INT QUIT TERM
members() {
  local stat line pid
  running=()
  for stat in /proc/[0-9]*/stat; do
    line=
    { read -r -d '' line < "$stat"; } 2>/dev/null
    [ -n "$line" ] || continue
    pid=${line%% *}
    # shellcheck disable=SC2086 # fields after the command name: state ppid pgrp
    set -- ${line##*) }
    if [ "$3" != "$$" ] || [ "$pid" = "$$" ]; then continue; fi
    case $1 in Z|X) ;; *) running+=("$pid") ;; esac
  done
  [ "${#running[@]}" -gt 0 ]
}
read -r _
kill -TERM 0
kill -CONT 0
deadline=$((SECONDS + $1))
while members; do
  [ "$SECONDS" -lt "$deadline" ] || kill -KILL "${running[@]}" 2>/dev/null
  if read -r -t 0.1 _; then
    deadline=0
  elif [ "$?" -le 128 ]; then
    sleep 0.1
  fi
done
