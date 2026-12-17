"""Load workflow properties using the Go module's existing YAML parser."""

import json
import subprocess


def load_workflows(root, *names):
    directory = root / ".github/workflows"
    paths = [directory / name for name in names] if names else sorted(
        path for path in directory.iterdir() if path.suffix in {".yml", ".yaml"}
    )
    documents = json.loads(subprocess.check_output(
        ["go", "run", "./tests/helpers/workflow-yaml", *paths], cwd=root,
    ))
    return {path.name: documents[str(path)] for path in paths}


def triggers(workflow):
    events = workflow["on"]
    if isinstance(events, str):
        events = [events]
    return dict.fromkeys(events) if isinstance(events, list) else events


def action(step):
    return step.get("uses", "").partition("@")[0]


def steps(workflow):
    return [step for job in workflow["jobs"].values() for step in job.get("steps", [])]


def scalar_strings(value):
    if isinstance(value, dict):
        for key, item in value.items():
            yield key
            yield from scalar_strings(item)
    elif isinstance(value, list):
        for item in value:
            yield from scalar_strings(item)
    elif isinstance(value, str):
        yield value


def select_step(job, *, run=None, **properties):
    matches = [
        step for step in job["steps"]
        if all(step.get(key) == value for key, value in properties.items())
        and (run is None or step.get("run", "").rstrip("\n") == run)
    ]
    assert len(matches) == 1, f"expected one step matching {properties} and run={run!r}, found {len(matches)}"
    return matches[0]


def runs(steps):
    return "\n".join(step.get("run", "").rstrip() for step in steps)
