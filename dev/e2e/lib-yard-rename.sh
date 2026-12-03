#!/usr/bin/env bash
# Real process interruption of a source-managed yard rename at its commit point.

# yard_rename_cut_shim DIR writes DIR/git, a wrapper of the real Git. With
# SUBYARD_E2E_RENAME_CUT set, it kills the calling yard process with SIGKILL:
#   before-commit  at the source check that runs with the rename journal
#                  published, before yards/OLD moves;
#   after-commit   at the source HEAD update, after yards/OLD moved.
# It records the point in DIR/cut. Every other Git call runs unchanged.
yard_rename_cut_shim() {
  local directory="$1" git
  git="$(command -v git)" || return
  install -d -m 0700 "$directory" || return
  cat > "$directory/git" <<EOF
#!/usr/bin/env bash
journal="\${SUBYARD_CONFIG_HOME:?}/.sync/yard-rename.json"
case "\${SUBYARD_E2E_RENAME_CUT:-}:\$*" in
  before-commit:*" status --porcelain=v1 --untracked-files=all"|after-commit:*" update-ref HEAD "*)
    if [ -e "\$journal" ]; then
      printf '%s\n' "\$SUBYARD_E2E_RENAME_CUT" > '$directory/cut'
      kill -KILL "\$PPID"
      exit 1
    fi ;;
esac
exec '$git' "\$@"
EOF
  chmod 0700 "$directory/git"
}
