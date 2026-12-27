"""Behaviour of dev/e2e/agent-skills-discovery.py against fake agent clients."""
import importlib.util
from pathlib import Path
import tempfile
import unittest

SOURCE = Path(__file__).resolve().parent.parent / "dev/e2e/agent-skills-discovery.py"
spec = importlib.util.spec_from_file_location("probe", SOURCE)
probe = importlib.util.module_from_spec(spec)
spec.loader.exec_module(probe)
EXPECTED = {"demo": "Demo skill"}


class ProbeTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        self.env = dict(PATH=f"{self.root}:/usr/bin:/bin", HOME=str(self.root))

    def client(self, name, body):
        path = self.root / name
        path.write_text("#!/bin/sh\n" + body)
        path.chmod(0o755)

    def failure(self, client):
        with self.assertRaises(ValueError) as caught:
            getattr(probe, client)(self.root, self.env, EXPECTED)
        return str(caught.exception)

    def test_opencode_waits_for_registration_and_stops_its_server(self):
        self.client("opencode", '''
if [ "$1" = service ]; then touch "$HOME/stopped"; exit; fi
if [ ! -e "$HOME/started" ]; then touch "$HOME/started"; echo '{"data":[]}'; exit; fi
echo '{"data":[{"id":"demo","name":"demo","description":"Demo skill"}]}'
''')
        probe.opencode(self.root, self.env, EXPECTED)
        self.assertTrue((self.root / "stopped").exists())

    def test_failed_client_shows_its_bounded_error_text(self):
        for client in ("opencode", "claude", "codex"):
            with self.subTest(client):
                self.client(client, '''
[ "$1" != service ] || exit 0
head -c 100000 /dev/zero | tr '\\0' x >&2
printf '\\033[31mclient refused\\033[0m\\n' >&2
exit 1
''')
                message = self.failure(client)
                self.assertIn("client refused", message)
                self.assertNotIn("\x1b", message)
                self.assertLess(len(message), 5000)

    def test_rejected_codex_request_shows_the_reason(self):
        self.client("codex", '''read -r line; echo '{"id":0,"error":{"message":"bad request"}}'; cat >/dev/null\n''')
        self.assertIn("bad request", self.failure("codex"))

    def test_timed_out_client_shows_its_output(self):
        self.client("slow", "echo waiting for login >&2; sleep 60\n")
        with self.assertRaisesRegex(ValueError, "(?s)did not finish.*waiting for login"):
            probe.command(["slow"], self.root, self.env, timeout=1)


unittest.main()
