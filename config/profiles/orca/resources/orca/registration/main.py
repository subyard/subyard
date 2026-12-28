#!/usr/bin/env python3
"""Known-root registration; discover also searches for nested repositories, status is read-only."""

import argparse
import json
from pathlib import Path
import signal
import time

from discovery import NESTED_BUDGET, discover, nested_repositories
from reconcile import reconcile
from transport import RuntimeRPC


REGISTRATION_BUDGET = 85


class DeadlineExceeded(Exception):
    pass


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("command", choices=("sync", "status", "discover"))
    parser.add_argument("--workspaces", default="/srv/workspaces")
    parser.add_argument("--state", default="/srv/agents/orca")
    parser.add_argument("--host-name", default="")
    # A caller sharing one budget passes its absolute time.monotonic() deadline.
    parser.add_argument("--deadline", type=float, default=None)
    args = parser.parse_args()
    report = {"ready": False, "settled": False, "registered": 0, "total": 0,
              "errors": [], "warnings": [], "projects": []}
    started = time.monotonic()
    deadline = started + REGISTRATION_BUDGET
    if args.deadline is not None:
        deadline = min(deadline, args.deadline)

    def expired(*_):
        raise DeadlineExceeded()

    signal.signal(signal.SIGALRM, expired)
    try:
        signal.setitimer(signal.ITIMER_REAL, max(0.001, deadline - time.monotonic()))
        scan = discover(args.workspaces, deadline=min(deadline, started + 20))
        report["total"] = sum(len(project.roots) for project in scan.projects)
        found, warnings = [], []
        if args.command == "discover":
            found, warnings = nested_repositories(scan, min(deadline, started + NESTED_BUDGET))
        rpc = RuntimeRPC(Path(args.state) / "config/orca/orca-runtime.json", deadline=deadline)
        report = reconcile(scan, rpc, args.state, apply=args.command != "status", deadline=deadline,
                           host_name=args.host_name, known_paths=found)
        report["warnings"].extend(warnings)
    except DeadlineExceeded:
        report["errors"].append("Orca registration time budget exhausted; result is incomplete")
    except Exception:
        # Exceptions may include runtime credentials or private configuration.
        report["errors"].append("Orca registration failed unexpectedly; result is incomplete")
    finally:
        signal.setitimer(signal.ITIMER_REAL, 0)
    if report["errors"]:
        report["ready"] = report["settled"] = False
    print(json.dumps(report, separators=(",", ":")))
    return 0 if report["ready"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
