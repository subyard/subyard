#!/usr/bin/env bash
# Host-free contract for dev/pr-areas: the paths whose area depends on rule order.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SCRIPT="${DEV_FLOW_PR_STATS:-$HOME/.agents/skills/dev-flow/scripts/pr-stats.py}"
if [[ ! -f "$SCRIPT" ]]; then
  echo "pr-areas: skipped: dev-flow scripts/pr-stats.py is not installed at $SCRIPT"
  exit 0
fi
exec python3 -B - "$SCRIPT" "$ROOT/dev/pr-areas" <<'PY'
import importlib.util
import sys

spec = importlib.util.spec_from_file_location("pr_stats", sys.argv[1])
tool = importlib.util.module_from_spec(spec)
spec.loader.exec_module(tool)
refusals = []
rules = tool.load_rules(sys.argv[2], refusals)
if refusals:
    sys.exit("pr-areas: rules refused: " + "; ".join(refusals))
cases = {
    "go.mod": "product",
    "go.sum": "product",
    "dev/e2e/notes.md": "tests",
    "dev/e2e/fixtures/lane.json": "tests",
    "dev/pr-stats-test.py": "tests",
    "dev/fixtures/sample.json": "fixtures and tools",
    "dev/check.sh": "fixtures and tools",
    "tests/fixtures/x.env": "fixtures and tools",
    "tests/fixtures/sub/y.json": "fixtures and tools",
    "tests/a.sh": "tests",
    "internal/yard/tests/case.go": "tests",
    "internal/yard/testdata/in.json": "fixtures and tools",
    "internal/testkit/fake.go": "fixtures and tools",
    "internal/yard/run_test.go": "tests",
    "internal/yard/run.go": "product",
    "config/skills/core/subyard-environment/SKILL.md": "product",
    "config/skills/tests/delivery-test.py": "tests",
    "config/agents/claude/provision.sh": "product",
    "api/yard-rpc/v1/fixtures/context.json": "fixtures and tools",
    "api/yard-rpc/v1/README.md": "documentation",
    "api/yard-rpc/v1/vocabulary.json": "product",
    "api/yard-rpc/revisions/released/README.md": "fixtures and tools",
    ".agents/skills/subyard-dev-flow/SKILL.md": "documentation",
    ".github/workflows/ci.yml": "fixtures and tools",
    "docs/development.md": "documentation",
    "unknown/file": None,
}
failures = [f"{path}: got {tool.area(rules, path)!r}, want {want!r}"
            for path, want in cases.items() if tool.area(rules, path) != want]
if failures:
    sys.exit("pr-areas: " + "\n".join(failures))
print(f"pr-areas: {len(cases)} cases pass")
PY
