#!/usr/bin/env python3
"""Known-root registration; status is read-only. search prints the nested repositories it finds,
and discover registers them from standard input."""

import argparse
import json
from pathlib import Path
import signal
import sys
import time

from discovery import NESTED_BUDGET, discover, nested_repositories
from reconcile import reconcile
from transport import RuntimeRPC


REGISTRATION_BUDGET = 85


class DeadlineExceeded(Exception):
    pass


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("command", choices=("sync", "status", "search", "discover"))
    parser.add_argument("--workspaces", default="/srv/workspaces")
    parser.add_argument("--state", default="/srv/agents/orca")
    parser.add_argument("--host-name", default="")
    # A caller sharing one budget passes its absolute time.monotonic() deadline.
    parser.add_argument("--deadline", type=float, default=None)
    args = parser.parse_args()
    report = {"ready": False, "settled": False, "registered": 0, "total": 0,
              "errors": [], "warnings": [], "projects": []}
    started = time.monotonic()
    if args.command == "search":
        # The later registration reports the errors of the project scan.
        paths, warnings = nested_repositories(discover(args.workspaces, deadline=started + 20), started + NESTED_BUDGET)
        print(json.dumps({"paths": paths, "warnings": warnings}))
        return 0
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
        found = json.load(sys.stdin) if args.command == "discover" else {"paths": [], "warnings": []}
        rpc = RuntimeRPC(Path(args.state) / "config/orca/orca-runtime.json", deadline=deadline)
        report = reconcile(scan, rpc, args.state, apply=args.command != "status", deadline=deadline,
                           host_name=args.host_name, known_paths=found["paths"])
        report["warnings"].extend(found["warnings"])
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
