#!/usr/bin/env python3
"""Add the failed checks of finished Periodic E2E runs on master to a ledger and summarize it."""
import argparse
import collections
import json
import pathlib
import re
import subprocess
import sys

REPO = "subyard/subyard"
ACTIONS = f"repos/{REPO}/actions"
COLUMNS = ("date", "check", "image", "run", "job", "class", "reason", "fix")
CLASSES = ("product", "test", "service", "unknown", "unclassified")
# The titles come from run-name in .github/workflows/periodic-e2e.yml.
RETRY = re.compile(r"Nested VM checks on Intel, attempt \d+, for run (\d+)(?: \([^()]+\))?")
IMAGE = re.compile(r" \(([^()]+)\)$")
# A batch job prints one such line for each check that it started.
MEMBER = re.compile(r"^(?:\S+Z )?check:(\S+): (pass|fail\(.*\)) in \d+s$", re.MULTILINE)


def api(*arguments):
    result = subprocess.run(["subyard-github", "run", "--", "gh", "api", *arguments], stdin=subprocess.DEVNULL,
                            stdout=subprocess.PIPE, text=True, encoding="utf-8", errors="replace")
    if result.returncode:
        raise SystemExit(f"red-runs: could not read {arguments[-1]}")
    return result.stdout


def cached(directory, name, read):
    """Finished run attempts and jobs do not change, so each is read once."""
    path = directory / f"{name}.json" if directory else None
    if path and path.exists():
        return json.loads(path.read_text(encoding="utf-8"))
    value = read()
    if path:
        directory.mkdir(parents=True, exist_ok=True)
        partial = path.with_suffix(".partial")
        partial.write_text(json.dumps(value), encoding="utf-8")
        partial.replace(path)
    return value


def list_runs(since, until):
    """Return the original runs of the period by ID, and the finished runs with their original ID."""
    pages = json.loads(api("--method", "GET", "--paginate", "--slurp", "-f", "branch=master", "-f", "per_page=100",
                           "-f", f"created=>={since}", f"{ACTIONS}/workflows/periodic-e2e.yml/runs"))
    if pages[0]["total_count"] > 1000:
        raise SystemExit("red-runs: GitHub lists at most 1000 runs; use a later --since")
    runs = {run["id"]: run for page in pages for run in page["workflow_runs"]}
    retries = {run_id: int(match[1]) for run_id, run in runs.items() if (match := RETRY.fullmatch(run["display_title"]))}
    originals = {run_id: run for run_id, run in runs.items()
                 if run_id not in retries and (not until or run["created_at"][:10] <= until)}
    # A retry of a run before the period belongs to that earlier period.
    finished = [(run, retries.get(run_id, run_id)) for run_id, run in sorted(runs.items())
                if run["status"] == "completed" and run["conclusion"] != "cancelled"
                and retries.get(run_id, run_id) in originals]
    return originals, finished


def read_jobs(run, cache):
    """Return the check, job ID and verdict of every check that ran, in all attempts of a run."""
    pages = cached(cache, f"jobs-{run['id']}-{run['run_attempt']}", lambda: json.loads(api(
        "--paginate", "--slurp", f"{ACTIONS}/runs/{run['id']}/jobs?filter=all&per_page=100")))
    for job in sorted((job for page in pages for job in page["jobs"]), key=lambda job: job["id"]):
        failed = job["conclusion"] in ("failure", "timed_out")
        # A nested job on an excluded CPU succeeds without running its check.
        skipped = any(step["name"] == "Run the check" and step["conclusion"] == "skipped" for step in job["steps"])
        if not failed and (job["conclusion"] != "success" or skipped):
            continue
        members = []
        if job["name"].startswith("batch:"):
            members = cached(cache, f"batch-{job['id']}", lambda: MEMBER.findall(
                api("--allow-escape-sequences", f"{ACTIONS}/jobs/{job['id']}/logs")))
            for check, verdict in members:
                yield check, job["id"], verdict != "pass"
        # A batch that failed outside its checks is a failure of the batch itself.
        if not members or failed and all(verdict == "pass" for _, verdict in members):
            yield re.sub(r" #\d+$", "", job["name"]), job["id"], failed


def read_ledger(path):
    rows = []
    for number, line in enumerate(path.read_text(encoding="utf-8").splitlines() if path.exists() else [], 1):
        fields = line.split("\t")
        if not line or line.startswith("#") or fields == list(COLUMNS):
            continue
        row = dict(zip(COLUMNS, fields))
        if len(fields) != len(COLUMNS) or row["class"] not in CLASSES:
            raise SystemExit(f"red-runs: {path}:{number}: need {len(COLUMNS)} tab-separated fields "
                             f"and a class of: {' '.join(CLASSES)}")
        rows.append(row)
    return rows


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("ledger", type=pathlib.Path, help="tab-separated ledger file; created when missing")
    parser.add_argument("--since", required=True, metavar="YYYY-MM-DD", help="first day of the original runs, UTC")
    parser.add_argument("--until", metavar="YYYY-MM-DD", help="last day of the original runs, UTC")
    parser.add_argument("--cache", type=pathlib.Path, metavar="DIR", help="keep API answers here for the next call")
    args = parser.parse_args()

    ledger = read_ledger(args.ledger)
    known = {(row["run"], row["check"]) for row in ledger}
    originals, finished = list_runs(args.since, args.until)
    ran, added = collections.defaultdict(set), []
    for run, origin in finished:
        for check, job, failed in read_jobs(run, args.cache):
            ran[check].add(str(origin))
            if not failed or (str(origin), check) in known:
                continue
            known.add((str(origin), check))
            image = IMAGE.search(run["display_title"])
            added.append(dict(zip(COLUMNS, (
                originals[origin]["created_at"][:10], check, image[1] if image else "debian-13", str(origin),
                f"https://github.com/{REPO}/actions/runs/{run['id']}/job/{job}", "unclassified", "-", "-"))))
    # Existing lines stay as they are; new ones only follow them.
    if added or not args.ledger.exists():
        text = args.ledger.read_text(encoding="utf-8") if args.ledger.exists() else "\t".join(COLUMNS) + "\n"
        text += "" if text.endswith("\n") or not text else "\n"
        added.sort(key=lambda row: (row["date"], row["run"], row["check"]))
        args.ledger.write_text(text + "".join("\t".join(row.values()) + "\n" for row in added), encoding="utf-8")

    rows = [row for row in ledger + added if int(row["run"]) in originals]
    failures = collections.Counter(row["check"] for row in rows)
    causes = collections.Counter((row["check"], row["class"]) for row in rows)
    print("\t".join(("check", "runs", "failed", *CLASSES)))
    for check in sorted(ran.keys() | failures.keys(), key=lambda check: (-failures[check], check)):
        print("\t".join(map(str, (check, len(ran[check]), failures[check], *(causes[check, name] for name in CLASSES)))))
    print("\t".join(map(str, ("total", len({origin for origins in ran.values() for origin in origins}), len(rows),
                              *(sum(row["class"] == name for row in rows) for name in CLASSES)))))
    rest = [row for row in rows if row["class"] == "unclassified"]
    print(f"\n{len(added)} added, {len(rest)} unclassified")
    for row in rest:
        print("\t".join((row["date"], row["check"], row["image"], row["job"])))


if __name__ == "__main__":
    sys.exit(main())
