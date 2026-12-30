#!/usr/bin/env bash
# Orca's postinst respects an existing source file, including during a later
# dpkg --configure -a that no longer has the install command's environment.
set -euo pipefail
cd "${1:-/etc/apt/sources.list.d}"
if [ ! -e orca-ide.sources ] && [ ! -L orca-ide.sources ]; then
  set -C
  umask 022
  printf '%s\n' '# Subyard installs a pinned Orca package without enabling the Orca repository.' >orca-ide.sources
fi
