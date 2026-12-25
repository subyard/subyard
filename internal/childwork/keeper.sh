# Leads a script's process group and ends the script's whole process tree, also
# children in a group or session of their own (timeout, setsid). The engine writes
# a line to stop it; end of input means that the engine died. Another line skips the
# grace period in $1. Processes of another user cannot be signalled: wait for them.
# Every round prints the living process IDs.
trap '' HUP INT QUIT TERM PIPE
declare -A groups=([$$]=1)
running=()
members() {
  local stat line pid grown=1
  local -a parent=() group=() found=()
  for stat in /proc/[0-9]*/stat; do
    line=
    { read -r -d '' line < "$stat"; } 2>/dev/null
    [ -n "$line" ] || continue
    pid=${line%% *}
    # shellcheck disable=SC2086 # fields after the command name: state ppid pgrp
    set -- ${line##*) }
    if [ "$pid" = "$$" ]; then continue; fi
    case $1 in Z|X) ;; *) parent[$pid]=$2 group[$pid]=$3 ;; esac
  done
  while [ -n "$grown" ]; do
    grown=
    for pid in "${!parent[@]}"; do
      if [ -n "${groups[${group[$pid]}]-}${found[${parent[$pid]}]-}" ]; then
        found[$pid]=1 groups[${group[$pid]}]=1 grown=1
        unset "parent[$pid]"
      fi
    done
  done
  # An ended group's ID may be used again by a stranger.
  groups=([$$]=1)
  for pid in "${!found[@]}"; do groups[${group[$pid]}]=1; done
  running=("${!found[@]}")
  [ "${#running[@]}" -gt 0 ]
}
read -r _
# Freeze the tree first: a parent that ends would hide a child it has just started.
# A root process cannot be frozen and may go on starting others, so try a few times.
for _ in 1 2 3 4 5; do
  frozen="${running[*]}"
  members && [ "${running[*]}" != "$frozen" ] || break
  kill -STOP "${running[@]}" 2>/dev/null
done
kill -TERM "${running[@]}" 2>/dev/null
kill -CONT "${running[@]}" 2>/dev/null
deadline=$((SECONDS + $1))
while members; do
  printf '%s\n' "${running[*]}" 2>/dev/null
  [ "$SECONDS" -lt "$deadline" ] || kill -KILL "${running[@]}" 2>/dev/null
  if read -r -t 0.1 _; then
    deadline=0
  elif [ "$?" -le 128 ]; then
    sleep 0.1
  fi
done
