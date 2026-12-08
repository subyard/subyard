#!/usr/bin/env bash
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
python3 - "$ROOT" <<'PY'
import fcntl
import json
import os
from pathlib import Path
import select
import subprocess
import sys
import tempfile
import unittest

scripts = Path(sys.argv.pop(1)) / "dev/ci"
repo = "subyard/subyard"
actions = f"repos/{repo}/actions"
runs = f"{actions}/runs"
queue = ["api", f"{runs}?status=queued&per_page=1", "--jq", ".total_count"]
retries = ["api", f"{actions}/workflows/periodic-e2e.yml/runs", "--method", "GET",
           "--paginate", "--slurp", "-f", "event=workflow_dispatch", "-f", "per_page=100",
           "-f", "branch=ci-test", "-f", "created=>=2026-01-01T00:00:00Z"]


def pages(*rows):
    return [{"workflow_runs": list(rows)}]


def retry(run_id, origin, attempt, image=" (debian-13)"):
    return dict(id=run_id, created_at=f"2026-01-01T00:00:{attempt:02}Z",
                display_title=f"Nested VM checks on Intel, attempt {attempt}, for run {origin}{image}")


def watch(run_id):
    return ["run", "watch", str(run_id), "-i", "60", "--exit-status", "-R", repo]


def status(run_id):
    return ["api", f"{runs}/{run_id}"]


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
import json
import os
from pathlib import Path
import sys

assert os.environ.get("CI_TEST_AUTHORIZED") == "1"
state = Path(os.environ["CI_FAKE_CALLS"])
calls = json.loads(state.read_text())
expected, value, code = calls[0]
actual = sys.argv[1:]
assert actual == expected, (expected, actual)
state.write_text(json.dumps(calls[1:]))
if value is not None:
    print(value if isinstance(value, str) else json.dumps(value))
sys.exit(code)
""")
        self.fake("sleep", "#!/usr/bin/env bash\n[[ $1 == 15 || $1 == 30 ]]\n")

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

    def test_waits_for_capacity_before_launching_rerun(self):
        self.fake("sleep", """#!/usr/bin/env bash
if [[ $1 == 30 ]]; then
  flock -n .git/ci-pace.lock true
fi
""")
        rerun = ["run", "rerun", "42", "-R", repo]
        self.check("ci-pace.sh", ["--max-queued", "2", "--", "gh", *rerun], [
            (queue, 3), (queue, 2), (queue, 3), (queue, 2), (queue, 2), (rerun, None),
        ])

    def test_stricter_caller_waits_without_blocking_launch(self):
        self.fake("sleep", """#!/usr/bin/env bash
if [[ $1 == 30 ]]; then
  echo 'waiting for capacity'
  read -r _
  exit 124
fi
""")
        self.state.write_text(json.dumps([(queue, 1, 0)]))
        with subprocess.Popen([scripts / "ci-pace.sh", "--max-queued", "0", "--", "true"],
                              cwd=self.root, env=self.env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                              stderr=subprocess.STDOUT, text=True) as stricter:
            self.assertTrue(select.select([stricter.stdout], [], [], 5)[0], "stricter caller never waited")
            self.assertEqual(stricter.stdout.readline(), "waiting for capacity\n")
            result = self.check("ci-pace.sh", ["--max-queued", "1", "--timeout", "3", "--", "echo", "launched"],
                                [(queue, 1), (queue, 1)])
            self.assertEqual(result.stdout, "launched\n")
            self.assertIsNone(stricter.poll())
            stricter.communicate(timeout=5)
            self.assertEqual(stricter.returncode, 124)

    def test_capacity_timeout_prevents_command(self):
        self.expire_on_sleep()
        result = self.check("ci-pace.sh", ["--", "false"], [(queue, 2)], status=124)
        self.assertIn("waiting for queue capacity", result.stderr)
        self.assertIn("ci-pace: command not launched", result.stderr)

    def test_queue_read_recovers_before_launch(self):
        self.check("ci-pace.sh", ["--", "true"], [(queue, None, 4)] * 2 + [(queue, 0)] * 2)

    def test_queue_read_errors_prevent_launch(self):
        result = self.check("ci-pace.sh", ["--", "false"], [(queue, None, 4)] * 3, status=124)
        self.assertIn("could not read the queue after 3 attempts", result.stderr)
        self.assertIn("ci-pace: command not launched", result.stderr)

    def test_checkout_lock_serializes_queue_check_and_cooldown(self):
        # Model the timed wait with a nonblocking attempt on the real lock.
        self.fake("flock", """#!/usr/bin/env bash
if [[ $1 == -E && $3 == -w ]]; then
  set -- -E "$2" -n "$5"
fi
exec /usr/bin/flock "$@"
""")
        with (self.root / ".git/ci-pace.lock").open("w") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)
            result = self.check("ci-pace.sh", ["--", "false"], [(queue, 0)], status=124)
        self.assertIn("acquiring the checkout lock", result.stderr)
        self.fake("sleep", """#!/usr/bin/env bash
if [[ $1 == 15 ]] && ! flock -n .git/ci-pace.lock true; then
  printf 'cooldown lock held\n'
fi
""")
        result = self.check("ci-pace.sh", ["--", "true"], [(queue, 0)] * 2)
        self.assertEqual(result.stdout, "cooldown lock held\n")

    def test_launch_passes_through_status_and_has_no_timeout(self):
        self.fake("timeout", """#!/usr/bin/env bash
if [[ ${3-} == bash ]]; then exit 125; fi
exec /usr/bin/timeout "$@"
""")
        for code in (0, 17, 124):
            with self.subTest(code=code):
                result = self.check("ci-pace.sh", ["--", "bash", "-c", f"exit {code}"], [(queue, 0)] * 2, status=code)
                self.assertEqual(result.stderr, "")

    def test_watch_ordinary_run(self):
        self.check("await-run.sh", ["42"], [
            (status(42), dict(path=".github/workflows/ci.yml")), (watch(42), None),
        ])

    def test_watch_reauthenticates_after_timeout(self):
        self.check("await-run.sh", ["42"], [
            (status(42), dict(path=".github/workflows/ci.yml")),
            (watch(42), None, 124), (status(42), dict(status="in_progress")), (watch(42), None),
        ])

    def test_watch_error_uses_conclusion_after_retrying_api(self):
        self.check("await-run.sh", ["42"], [
            (status(42), dict(path=".github/workflows/ci.yml")), (watch(42), None, 17),
            (status(42), None, 4), (status(42), dict(status="completed", conclusion="success")),
        ])

    def test_persistent_watch_errors_report_observation_error(self):
        result = self.check("await-run.sh", ["42"], [
            (status(42), dict(path=".github/workflows/ci.yml")),
        ] + [(watch(42), None, 17), (status(42), dict(status="queued"))] * 3, status=2)
        self.assertIn("lost watch for run 42", result.stderr)

    def test_watch_all_retries_and_preserve_failed_result(self):
        first = retry(51, 42, 1, image="")
        second = retry(52, 42, 2)
        metadata = dict(path=".github/workflows/periodic-e2e.yml", display_title="Periodic E2E",
                        head_branch="ci-test", created_at="2026-01-01T00:00:00Z")
        result = self.check("await-run.sh", ["51"], [
            (status(51), {**metadata, **first}),
            (status(42), metadata), (watch(42), None),
            (retries, pages(retry(90, 420, 1), retry(91, 4, 1))),
            (retries, pages(first)), (watch(51), None, 17), (status(51), dict(status="completed", conclusion="failure")),
            (retries, pages(first) + pages(second)), (watch(52), None),
            (retries, pages(second, first)), (retries, pages(second, first)),
        ], status=1)
        self.assertIn("run 51 completed with failure", result.stderr)

    def test_retry_lookup_error_fails_wait(self):
        metadata = dict(path=".github/workflows/periodic-e2e.yml", display_title="Periodic E2E",
                        head_branch="ci-test", created_at="2026-01-01T00:00:00Z")
        self.check("await-run.sh", ["42"], [
            (status(42), metadata), (watch(42), None),
        ] + [(retries, None, 4)] * 3, status=2)


unittest.main()
PY
