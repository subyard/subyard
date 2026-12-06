#!/usr/bin/env bash
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
python3 - "$ROOT" <<'PY'
import fcntl
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

scripts = Path(sys.argv.pop(1)) / "dev/ci"
repo = "subyard/subyard"
actions = f"repos/{repo}/actions"
runs = f"{actions}/runs"
queue = ["api", f"{runs}?status=queued&per_page=1", "--jq", ".total_count"]
recent = ["api", runs, "--method", "GET", "--paginate", "--slurp",
          "-f", "per_page=100", "-f", "created=>=*"]
retries = ["api", f"{actions}/workflows/periodic-e2e.yml/runs", "--method", "GET",
           "--paginate", "--slurp", "-f", "event=workflow_dispatch", "-f", "per_page=100",
           "-f", "branch=ci-test", "-f", "created=>=2026-01-01T00:00:00Z"]


def pages(*rows):
    return [{"workflow_runs": list(rows)}]


def run(run_id, status, event="pull_request", branch="ci-test", sha="new"):
    return dict(id=run_id, status=status, event=event, head_branch=branch, head_sha=sha)


def retry(run_id, origin, attempt, image=" (debian-13)"):
    return dict(id=run_id, created_at=f"2026-01-01T00:00:{attempt:02}Z",
                display_title=f"Nested VM checks on Intel, attempt {attempt}, for run {origin}{image}")


def watch(run_id):
    return ["run", "watch", str(run_id), "-i", "60", "--exit-status", "-R", repo]


class CIHelpers(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.state = self.root / "calls.json"
        self.env = dict(os.environ, PATH=f"{self.root}:{os.environ['PATH']}", CI_FAKE_CALLS=str(self.state))
        subprocess.run(["git", "init", "-q"], cwd=self.root, check=True)
        self.fake("subyard-github", """#!/usr/bin/env bash
set -eu
[[ $1 == run && $2 == -- && $3 == gh ]]
shift 2
CI_TEST_AUTHORIZED=1 exec "$@"
""")
        self.fake("gh", """#!/usr/bin/env python3
import fnmatch
import json
import os
from pathlib import Path
import sys

assert os.environ.get("CI_TEST_AUTHORIZED") == "1"
state = Path(os.environ["CI_FAKE_CALLS"])
calls = json.loads(state.read_text())
expected, value, code = calls[0]
actual = sys.argv[1:]
assert len(expected) == len(actual) and all(fnmatch.fnmatchcase(a, e) for a, e in zip(actual, expected)), (expected, actual)
state.write_text(json.dumps(calls[1:]))
if value is not None:
    print(value if isinstance(value, str) else json.dumps(value))
sys.exit(code)
""")
        self.fake("sleep", "#!/usr/bin/env bash\n[[ $1 == 30 ]]\n")

    def fake(self, name, source):
        path = self.root / name
        path.write_text(source)
        path.chmod(0o700)

    def expire_on_sleep(self):
        self.fake("timeout", """#!/usr/bin/env bash
if [[ ${3-} == sleep && ${4-} == 30 ]]; then exit 124; fi
exec /usr/bin/timeout "$@"
""")

    def check(self, script, args, calls, status=0):
        self.state.write_text(json.dumps([(*call, 0) if len(call) == 2 else call for call in calls]))
        result = subprocess.run([scripts / script, *args], cwd=self.root, env=self.env,
                                capture_output=True, text=True, timeout=10)
        self.assertEqual(result.returncode, status, result.stdout + result.stderr)
        self.assertEqual(json.loads(self.state.read_text()), [], result.stderr)
        return result

    def test_waits_for_capacity_and_exact_dispatch_run(self):
        dispatch = ["workflow", "run", "periodic-e2e.yml", "--ref", "ci-test", "-R", repo]
        status = ["api", f"{runs}/42", "--jq", ".status"]
        url = f"https://github.com/{repo}/actions/runs/42"
        result = self.check("ci-pace.sh", ["--max-queued", "2", "--", "gh", *dispatch], [
            (queue, 3), (queue, 2), (recent, pages()), (dispatch, url),
            (status, "queued"), (status, "pending"), (status, "in_progress"),
        ])
        self.assertEqual(result.stdout.strip(), url)

    def test_branch_update_ignores_old_head_and_unrelated_runs(self):
        update = ["pr", "update-branch", "7", "--rebase"]
        view = ["pr", "view", "-R", repo, "7", "--json", "headRefName,headRefOid"]
        existing = run(40, "completed")
        unrelated = run(41, "in_progress", branch="somewhere-else")
        old_head = run(42, "in_progress", sha="old")
        self.check("ci-pace.sh", ["--", "subyard-github", "run", "--", "gh", *update], [
            (view, dict(headRefName="ci-test", headRefOid="old")), (queue, 1),
            (recent, pages(existing)), (update, None),
            (recent, pages(existing, unrelated, old_head)),
            (recent, pages(run(43, "queued"))),
            (recent, pages(run(43, "completed"))),
        ])

    def test_push_uses_the_destination_branch_and_pushed_commit(self):
        subprocess.run(["git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test",
                        "commit", "-q", "--allow-empty", "-m", "Fixture"], cwd=self.root, check=True)
        sha = subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=self.root, text=True).strip()
        remote = self.root / "remote.git"
        subprocess.run(["git", "init", "-q", "--bare", remote], check=True)
        self.check("ci-pace.sh", ["--", "git", "push", str(remote), "HEAD:refs/heads/ci-test"], [
            (queue, 0), (recent, pages()),
            (recent, pages(run(41, "completed", branch="other", sha=sha),
                           run(42, "completed", sha="other"), run(43, "queued", sha=sha))),
            (recent, pages(run(43, "in_progress", sha=sha))),
        ])

    def test_capacity_timeout_prevents_command(self):
        self.expire_on_sleep()
        result = self.check("ci-pace.sh", ["--", "false"], [(queue, 2)], status=124)
        self.assertIn("waiting for queue capacity", result.stderr)

    def test_locked_checkout_times_out_before_querying_github(self):
        with (self.root / ".git/ci-pace.lock").open("w") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)
            result = self.check("ci-pace.sh", ["--timeout", "1", "--", "false"], [], status=124)
        self.assertIn("acquiring the checkout lock", result.stderr)

    def test_no_run_timeout_and_launch_exit(self):
        self.expire_on_sleep()
        result = self.check("ci-pace.sh", ["--", "true"], [
            (queue, 0), (recent, pages()), (recent, pages()),
        ], status=124)
        self.assertIn("waiting for the new CI run", result.stderr)
        self.check("ci-pace.sh", ["--", "bash", "-c", "exit 17"], [(queue, 0), (recent, pages())], status=17)

    def test_queue_api_error_prevents_command(self):
        self.check("ci-pace.sh", ["--", "false"], [(queue, None, 4)], status=4)

    def test_watch_ordinary_run(self):
        self.check("await-run.sh", ["42"], [
            (["api", f"{runs}/42"], dict(path=".github/workflows/ci.yml")), (watch(42), None),
        ])

    def test_watch_reauthenticates_after_timeout(self):
        self.check("await-run.sh", ["42"], [
            (["api", f"{runs}/42"], dict(path=".github/workflows/ci.yml")),
            (watch(42), None, 124), (watch(42), None),
        ])

    def test_watch_all_retries_and_preserve_failed_result(self):
        first = retry(51, 42, 1, image="")
        second = retry(52, 42, 2)
        metadata = dict(path=".github/workflows/periodic-e2e.yml", display_title="Periodic E2E",
                        head_branch="ci-test", created_at="2026-01-01T00:00:00Z")
        self.check("await-run.sh", ["51"], [
            (["api", f"{runs}/51"], {**metadata, **first}),
            (["api", f"{runs}/42"], metadata), (watch(42), None),
            (retries, pages(retry(90, 420, 1), retry(91, 4, 1))),
            (retries, pages(first)), (watch(51), None, 17),
            (retries, pages(first) + pages(second)), (watch(52), None),
            (retries, pages(second, first)), (retries, pages(second, first)),
        ], status=17)

    def test_retry_lookup_error_fails_wait(self):
        metadata = dict(path=".github/workflows/periodic-e2e.yml", display_title="Periodic E2E",
                        head_branch="ci-test", created_at="2026-01-01T00:00:00Z")
        self.check("await-run.sh", ["42"], [
            (["api", f"{runs}/42"], metadata), (watch(42), None), (retries, None, 4),
        ], status=4)


unittest.main()
PY
