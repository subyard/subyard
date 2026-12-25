#!/usr/bin/env python3
"""Light, host-free contracts for the closed diagnostic masking/capture policy."""
from contextlib import redirect_stdout
import hashlib
import importlib.util
import io
import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[2]
spec = importlib.util.spec_from_file_location("hosted_diagnostics", ROOT / "dev/ci/release-vm.py")
m = importlib.util.module_from_spec(spec)
spec.loader.exec_module(m)


def render(data, environ=None):
    with io.BytesIO() as output:
        m.Redactor({} if environ is None else environ).write(io.BytesIO(data), output)
        return output.getvalue()


class Redaction(unittest.TestCase):
    def test_only_secret_named_env_values_are_learned(self):
        names = ["TOKEN", "MY_SECRET", "PASSWORD", "APP_PASSWD", "PASSPHRASE", "CREDENTIAL",
                 "CREDENTIALS", "COOKIE", "API_KEY", "APP_PRIVATE_KEY", "ACCESS_KEY", "SIGNING_KEY"]
        excluded = ["MYTOKEN", "SECRETIVE", "AUTH", "SESSION", "PASS", "KEY", "SSH_KEY_PATH",
                    "TOKEN_FILE", "SECRET_PATH", "PASSWORD_DIR", "API_KEY_SOCK"]
        for name in names + excluded:
            with self.subTest(name=name):
                expected = b"x[redacted]y" if name in names else b"xfixture-valuey"
                self.assertEqual(render(b"xfixture-valuey", {name: "fixture-value"}), expected)
        self.assertEqual(render(b"short12", {"TOKEN": "short12"}), b"short12")
        # A labelled value in a log or broker JSON never becomes a mask.
        data = b'{"token":"fixture-log-value"}\nunlabelled fixture-log-value\n'
        self.assertEqual(render(data), data)
        self.assertEqual(render(b"fixture-log-value", {"BROKER_CONTEXT": data.decode()}), b"fixture-log-value")

    def test_literal_env_values_can_cross_reads_and_newlines(self):
        value = "fixture-first\nfixture-second"
        data = b"x" * 65530 + value.encode() + b"\nlast line\n"
        self.assertEqual(render(data, {"TOKEN": value}), b"x" * 65530 + b"[redacted]\nlast line\n")
        self.assertEqual(render(b"abcdefgh-long-value", {"TOKEN": "abcdefgh", "SECRET": "abcdefgh-long-value"}), b"[redacted]")

    def test_known_token_shapes_only(self):
        tokens = [prefix + b"A1b" * 12 for prefix in (b"ghp_", b"gho_", b"ghu_", b"ghs_", b"ghr_")]
        tokens += [b"github_pat_" + b"Ab_1" * 5, b"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJmaXh0dXJlIn0.c2lnbmF0dXJl"]
        for token in tokens:
            self.assertEqual(render(b"token=" + token + b"\n"), b"token=[redacted]\n")
        for token in (b"ghp_" + b"A1b" * 11, b"sk-" + b"Ab_1" * 12,
                      b"aB3_dE6-gH9_jK2-mN5_pQ8-sT1_vW4-yZ7_cF0-iL3"):
            self.assertEqual(render(token), token)

    def test_hex64_tags_are_stable_and_short_ids_are_kept(self):
        first, second = b"0123456789abcdef" * 4, b"fedcba9876543210" * 4
        tag = b"[hex64:" + hashlib.sha256(first).hexdigest()[:8].encode() + b"]"
        self.assertEqual(render(first), tag)
        self.assertEqual(render(first), render(first))
        self.assertNotEqual(render(first), render(second))
        self.assertEqual(render(b"foo_" + first + b" name-7-" + first), b"foo_" + tag + b" name-7-" + tag)
        self.assertEqual(render(first[:40]), first[:40])
        self.assertEqual(render(first[:32]), first[:32])

    def test_paired_private_keys_require_a_matching_end(self):
        for kind in (b"PRIVATE KEY", b"RSA PRIVATE KEY", b"EC PRIVATE KEY", b"OPENSSH PRIVATE KEY", b"ENCRYPTED PRIVATE KEY"):
            data = b"before\n-----BEGIN " + kind + b"-----\nbody\n-----END OTHER PRIVATE KEY-----\n-----END " + kind + b"-----\nafter\n"
            self.assertEqual(render(data), b"before\n[redacted PEM]\nafter\n")

    def test_env_values_cannot_disable_pem_delimiters(self):
        data = b"before\n-----BEGIN PRIVATE KEY-----\nfixture-private-material\n-----END PRIVATE KEY-----\nafter\n"
        for value in ("PRIVATE KEY", "-----BEGIN PRIVATE KEY-----", "-----END PRIVATE KEY-----"):
            with self.subTest(value=value):
                self.assertEqual(render(data, {"FIXTURE_PASSWORD": value}), b"before\n[redacted PEM]\nafter\n")

    def test_key_larger_than_tail_is_removed_before_tail_cut(self):
        body = b"qwertyuiopASDFGHJKLzxcvbnmQWERTYUIasdfghjklZXCVBNM0123456789+/abcd\n" * 34000
        data = b"before\n-----BEGIN PRIVATE KEY-----\n" + body + b"-----END PRIVATE KEY-----\nafter\n"
        self.assertGreater(len(body), 2 << 20)
        tail, truncated = m.capture_tail(io.BytesIO(data), 128, m.Redactor({}))
        self.assertEqual(tail, b"before\n[redacted PEM]\nafter\n")
        self.assertFalse(truncated)

    def test_unclosed_key_keeps_text_after_128_following_lines(self):
        lines = [f"diagnostic line {index}\n".encode() for index in range(1, 201)]
        data = b"before\n-----BEGIN PRIVATE KEY-----\n" + b"".join(lines)
        expected = b"before\n[redacted PEM]\n" + b"".join(lines[128:])
        self.assertEqual(render(data), expected)
        tail, truncated = m.capture_tail(io.BytesIO(data), 64, m.Redactor({}))
        self.assertEqual(tail, expected[-64:])
        self.assertTrue(truncated)

    def test_unclosed_key_ends_at_the_next_begin(self):
        lines = [f"diagnostic line {index}\n".encode() for index in range(1, 141)]
        pair = b"-----BEGIN PRIVATE KEY-----\nsecond body\n-----END PRIVATE KEY-----\n"
        early = b"before\n-----BEGIN RSA PRIVATE KEY-----\nfirst body\n" + b"-----BEGIN RSA PRIVATE KEY-----\n" + pair + b"after\n"
        self.assertEqual(render(early), b"before\n[redacted PEM]\n[redacted PEM]\n[redacted PEM]\nafter\n")
        data = b"before\n-----BEGIN PRIVATE KEY-----\n" + b"".join(lines) + b"mid " + pair + b"after\n"
        expected = b"before\n[redacted PEM]\n" + b"".join(lines[128:]) + b"mid [redacted PEM]\nafter\n"
        self.assertEqual(render(data), expected)
        tail, truncated = m.capture_tail(io.BytesIO(data), 64, m.Redactor({}))
        self.assertEqual(tail, expected[-64:])
        self.assertTrue(truncated)

class Capture(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory(dir="/tmp", prefix="subyard-diagnostics-unit-")
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        self.output, self.logs = self.root / "acceptance", self.root / "logs"
        self.output.mkdir()
        self.logs.mkdir()
        self.check = self.output / "vm-fixture-12345678.log"
        self.check.write_bytes(b"fixture check failed\nE2E_PHASE phase=cleanup/release exit_code=1\n")
        self.destination = self.root / "snapshot"

    def snapshot(self, **kwargs):
        printed = io.StringIO()
        with redirect_stdout(printed), patch.dict(os.environ, {}, clear=True):
            m.diagnostic_snapshot(self.output, self.destination, "vm:fixture", "failure", self.logs, **kwargs)
        return printed.getvalue(), json.loads((self.destination / "summary.json").read_text())

    def test_unreadable_check_falls_back_to_the_failed_probe(self):
        self.check.unlink()
        self.check.symlink_to(self.root / "unavailable")
        (self.logs / "results.tsv").write_text("ready\tpass\t1\nprepare-host\tfail(23)\t1\n")
        (self.logs / "ready.log").write_text("passed probe\n")
        (self.logs / "prepare-host.log").write_text("fallback fixture failure\n")
        printed, _ = self.snapshot()
        self.assertIn("fallback fixture failure", printed)
        self.assertNotIn("passed probe", printed)

    def test_same_pass_for_all_files_and_printed_tail(self):
        payload = b"known fixture-env-value\n" + b"f" * 64 + b"\n"
        self.check.write_bytes(payload)
        (self.output / "events.jsonl").write_bytes(payload)
        (self.logs / "service-events.json").write_bytes(payload)
        with patch.dict(os.environ, {"TOKEN": "fixture-env-value"}), redirect_stdout(io.StringIO()) as printed:
            m.diagnostic_snapshot(self.output, self.destination, "vm:fixture", "failure", self.logs)
        expected = render(payload, {"TOKEN": "fixture-env-value"})
        for relative in ("acceptance/" + self.check.name, "acceptance/events.jsonl", "runner/service-events.json"):
            self.assertEqual((self.destination / relative).read_bytes(), expected)
        self.assertIn(expected.splitlines()[1].decode(), printed.getvalue())
        self.assertNotIn("fixture-env-value", printed.getvalue())

    def test_p0_failure_snapshots_are_bounded_without_sweeping_other_evidence(self):
        state = self.root / "e2e"
        for route in ("services/owner/pool/generation", "yards/test-yard"):
            evidence = state / route / "evidence"
            evidence.mkdir(parents=True)
            (evidence / "p0-fixture.failure.log").write_bytes(b"padding\n" * 1000 + b"capacity: exhausted\nkernel: oom-kill\n")
            (evidence / "source.json").write_text("not collected")
            (evidence / "assets.tar.gz").write_text("not collected")
            (evidence / "p0-linked.failure.log").symlink_to(evidence / "source.json")
        with patch.object(m, "DIAGNOSTIC_FILE_BYTES", 128):
            self.snapshot(evidence=state)
        logs = list((self.destination / "p0").rglob("p0-fixture.failure.log"))
        self.assertEqual(len(logs), 2)
        for path in logs:
            self.assertLessEqual(path.stat().st_size, 128)
            self.assertIn(b"kernel: oom-kill", path.read_bytes())
        self.assertFalse(list(self.destination.rglob("source.json")))
        self.assertFalse(list(self.destination.rglob("p0-linked*")))
        self.assertFalse(list(self.destination.rglob("assets.tar.gz")))


if __name__ == "__main__":
    unittest.main()
