"""Refuse a curl or wget call of the product outside scripts/lib/download.sh."""

from pathlib import Path
import re
import subprocess
import sys

HELPER = "scripts/lib/download.sh"
# The exact part of a line that may call curl directly, and why. Test and CI code is out of scope.
ALLOW = {
    "scripts/06-network.sh": ["curl -4 -sS --max-time 8 "],  # Printed for the operator: a network test.
    "config/profiles/orca/resources/orca/handler.sh": ["curl --silent --output /dev/null "],  # Polls the yard's own endpoint.
    # The standalone installer is one file that runs before any runtime exists.
    "dev/bootstrap-runtime.sh": ['response="$(curl --disable ', "https://*) curl -fsSL ", "'') curl -fsSL "],
    # Printed for the operator: how to fetch that installer.
    "internal/adapters/releaseruntime/source_policy.go": ["curl -fsSL --proto '=https' --tlsv1.2 https://github.com/Subyard/"],
}
SKIP = ("config/profiles/openclaw/",)  # Leaves the product in its own change.
PRODUCT = ("bin/", "cmd/", "config/", "internal/", "scripts/", "dev/bootstrap-runtime.sh")
TEST = re.compile(r"(^|/)(tests?|testdata|testkit)/|_test\.go$")
# A command with an argument, or an argument list of Python or Go with an option, a URL or a variable;
# package lists and messages do not match.
CALL = re.compile(r"""\b(curl|wget)\b(["']\s*,\s*(["'](-|https?:)|[A-Za-z_*])|\s+(-|["']?(\$|https?:)|\\$))""")

failed = False
for name in filter(None, subprocess.check_output(
        ["git", "ls-files", "--cached", "--others", "--exclude-standard", "-z", "--", *PRODUCT],
        text=True).split("\0")):
    path = Path(name)
    if name == HELPER or name.startswith(SKIP) or TEST.search(name) or path.is_symlink() or not path.is_file():
        continue
    if path.suffix not in {"", ".sh", ".bash", ".py", ".go"}:
        continue
    for number, line in enumerate(path.read_text(errors="replace").splitlines(), 1):
        for allowed in ALLOW.get(name, ()):
            line = line.replace(allowed, "")
        if CALL.search(line) and not line.lstrip().startswith(("#", "//")):
            print(f"{name}:{number}: downloads directly; use subyard_download_https_atomic of {HELPER}", file=sys.stderr)
            failed = True
sys.exit(failed)
