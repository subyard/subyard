#!/usr/bin/env python3
"""Print bounded image and event evidence from the disposable test-VM broker."""

import heapq
import json
import re
import sys
from pathlib import Path


EVENT_LIMIT = 12
EVENT_BYTES = 32 << 10
RECORD_ID = r"[0-9]{20}-[0-9a-f]{16}"
TIMESTAMP = r"[0-9T:.Z+-]{1,40}"
WORD = r"[a-z0-9_.-]{1,64}"
FINGERPRINT = r"[0-9a-f]{64}"


def project(record, patterns):
    if not isinstance(record, dict):
        return {}
    return {key: value for key, pattern in patterns.items()
            if isinstance(value := record.get(key), str) and re.fullmatch(pattern, value)}


def load(stream, limit):
    body = stream.read(limit + 1)
    if len(body) > limit:
        raise ValueError("record exceeds the diagnostic budget")
    return json.loads(body)


def image_summary(path):
    with path.open("rb") as stream:
        images = load(stream, 256 << 10)
    summary = project(images, {"last_error": WORD, "retry_after": TIMESTAMP})
    summary["bases"] = [
        project(base, {"fingerprint": FINGERPRINT, "upstream": FINGERPRINT,
                       "environment": WORD, "image": WORD, "architecture": WORD, "created_at": TIMESTAMP})
        for base in (images.get("bases") or [])[:24]
    ]
    build = images.get("build")
    if isinstance(build, dict):
        summary["build"] = project(build, {"environment": WORD, "image": WORD, "incident_id": RECORD_ID})
        summary["build"]["readiness_failure"] = project(build.get("readiness_failure"), {
            "Phase": WORD, "StartedAt": TIMESTAMP, "ObservedAt": TIMESTAMP,
            "LastProbe": r"error_kind=[a-z_]{1,40}( exit_code=[0-9]+ duration=[0-9.mµhns]{1,32})?",
        })
    return summary


def print_event(record, source):
    event = project(record, {"timestamp": TIMESTAMP, "kind": WORD, "slot_id": r"slot-[0-9]{3}",
                             "from_state": WORD, "to_state": WORD, "step": WORD, "outcome": WORD,
                             "incident_id": RECORD_ID, "event_id": RECORD_ID})
    if "kind" in event:
        print(f"nested broker event ({source}):", json.dumps(event))


def snapshot(state):
    try:
        print("nested broker images.json:", json.dumps(image_summary(state / "images.json")))
    except (OSError, ValueError, TypeError, AttributeError):
        print("nested broker images.json: unavailable")
    events = heapq.nlargest(EVENT_LIMIT, (path for path in (state / "spool/events").glob("*.json")
                                        if re.fullmatch(RECORD_ID, path.stem)))
    for path in reversed(events):
        try:
            with path.open("rb") as stream:
                print_event(load(stream, EVENT_BYTES), "spool")
        except (OSError, ValueError):
            continue


def operator_events(stream):
    for _ in range(EVENT_LIMIT):
        line = stream.readline(EVENT_BYTES + 1)
        if not line or len(line) > EVENT_BYTES:
            break
        try:
            record = json.loads(line)
            if isinstance(record, dict) and record.get("source") == "test-yard":
                print_event(record, "operator")
        except ValueError:
            continue


if __name__ == "__main__":
    if sys.argv[1:] == ["--operator-events"]:
        operator_events(sys.stdin.buffer)
    else:
        snapshot(Path("/var/lib/subyard/test-vms"))
