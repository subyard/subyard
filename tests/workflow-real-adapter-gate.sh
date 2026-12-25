#!/usr/bin/env bash
# Host-free contract: CI and Release must use the same real-adapter entrypoint.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
[ "${SUBYARD_TEST_PROCESS_OWNER:-}" = "$PPID" ] \
  || exec python3 "$ROOT/dev/test-processes.py" bash "$0" "$@"
TEST_LIB_DIE_STATUS=1
# shellcheck source=tests/helpers/test-lib.sh
. "$ROOT/tests/helpers/test-lib.sh"
RUNNER='tests/real-host/adapter-contracts.sh'
fail() { die "workflow real-adapter gate: $*"; }

python3 -B "$ROOT/tests/test-lane-matrices.py"
python3 -B "$ROOT/tests/test-p0-declarations.py"
[ -x "$ROOT/$RUNNER" ] || fail "shared runner is missing or not executable: $RUNNER"

verify_entrypoint="$(awk '/^test verify:/ {inside=1; next} inside && /^[^[:space:]]/ {exit} inside {print}' "$ROOT/Makefile")"
[[ "$verify_entrypoint" == *'bash dev/with-test-temp.sh $(MAKE) $@-in-run'* ]] \
  || fail 'shared verification entrypoints must own their temporary run'
verify_recipe="$(awk '/^verify-in-run:/ {inside=1; next} inside && /^[^[:space:]]/ {exit} inside {print}' "$ROOT/Makefile")"
[[ "$verify_recipe" == *'./tests/run.sh'* && "$verify_recipe" == *'bash dev/test-profiles.sh'* ]] \
  || fail 'shared verification gate must include core and profile checks'
# A hosted job certifies exactly one selection: each hosted check leaves the checks that the
# collector would select with it, such as the split checks of vm:p0-full, out of its invocation.
selection_tmp="$(mktemp -d "${TMPDIR:-/tmp}/subyard-hosted-selection.XXXXXX")"
eval "$(sed -n '/^run_collector_selection() {/,/^}$/p' "$ROOT/dev/ci/periodic-e2e.sh")"
install -d -m 0700 "$selection_tmp/bin"
printf '#!/bin/sh\nprintf "%%s\\n" "$@" > "$ARGS_SEEN"\n' > "$selection_tmp/bin/python3"
chmod 0700 "$selection_tmp/bin/python3"
selection_rows="$(PYTHONDONTWRITEBYTECODE=1 python3 -B - "$ROOT" <<'PY'
import importlib.util, pathlib, sys
root = pathlib.Path(sys.argv[1])
spec = importlib.util.spec_from_file_location("release_acceptance", root / "dev/release-acceptance.py")
a = importlib.util.module_from_spec(spec)
spec.loader.exec_module(a)
receipt = {"requirements": a.core_vm_requirements(root)}
for name in a.hosted_checks(root, "0.0.0", a.profile_inventory(root)):
    print(name + "\t" + " ".join(sorted(a.selected_requirements(receipt, [name]))))
PY
)" || fail 'hosted selection rows could not be computed'
grep -q $'^vm:p0-full\t.' <<<"$selection_rows" || fail 'hosted vm:p0-full lost its required split checks'
while IFS=$'\t' read -r selection expected_excludes; do
  : > "$selection_tmp/args"
  # shellcheck disable=SC2034 # read by the evaluated run_collector_selection
  WORKSPACE="$ROOT" DOCKER_MIRROR=m PATH="$selection_tmp/bin:$PATH" ARGS_SEEN="$selection_tmp/args" \
    run_collector_selection "$selection_tmp/out" "$selection" >/dev/null 2>&1 || true
  grep -qx -- "$selection" "$selection_tmp/args" \
    && [ "$(awk 'previous == "--exclude" { print } { previous = $0 }' "$selection_tmp/args" | sort | xargs)" = "$expected_excludes" ] \
    || fail "hosted $selection must exclude exactly the checks its selection requires"
done <<<"$selection_rows"
rm -rf -- "$selection_tmp"
# A rerun attempt of an older run is not stale: age counts from the latest attempt's start.
PYTHONDONTWRITEBYTECODE=1 python3 -B - "$ROOT" <<'PY'
import contextlib
import importlib.util
import io
import json
import os
import re
import subprocess
import sys
import tempfile
from copy import deepcopy
from itertools import product
from pathlib import Path
from textwrap import dedent
root = Path(sys.argv[1])

sys.path.insert(0, str(root / "tests/helpers"))
from workflow_yaml import action, load_workflows, runs, scalar_strings, select_step, steps, triggers

workflows = load_workflows(root)
ci_workflow = workflows["ci.yml"]
deep = workflows["deep-ci.yml"]
release = workflows["release.yml"]
hosted_vm = workflows["release-vm.yml"]
workflow = workflows["periodic-e2e.yml"]
ci = ci_workflow["jobs"]
release_jobs = release["jobs"]


def ci_triggers(events):
    assert {"push", "pull_request", "merge_group", "schedule", "workflow_dispatch"} == events.keys(), (
        "core CI trigger set differs from the required events")
    assert events["push"] == {"branches": ["release/**"]}
    for event in ("pull_request", "merge_group", "workflow_dispatch"):
        assert events[event] in (None, {}), f"core CI {event} must be unfiltered"
    assert events["schedule"] == [{"cron": "13 2,10 * * *"}], "core CI schedule must match the required cron"


ci_triggers(triggers(ci_workflow))
try:
    ci_triggers({event: config for event, config in triggers(ci_workflow).items() if event != "merge_group"})
except AssertionError as error:
    assert str(error) == "core CI trigger set differs from the required events"
else:
    raise AssertionError("core CI accepted a missing merge group trigger")


PUBLISHED_TAG_STEP = ("ci.yml", "verify-go", "Fetch published upgrade window tags")
PUBLISHED_TAG_INPUTS = r"""refs="$(awk -F '\t' 'NF {
  if ($1 !~ /^[0-9]+\.[0-9]+\.[0-9]+$/) exit 1
  print "refs/tags/v" $1 ":refs/tags/v" $1
}' dev/e2e/published-upgrade-baselines.tsv)"
test -n "$refs"
mapfile -t refspecs <<< "$refs"
readonly -a refspecs
"""
PUBLISHED_TAG_FETCH = 'if git fetch --depth=1 --no-tags --no-write-fetch-head origin "${refspecs[@]}"; then'


secret = re.compile(r"\bsecrets\s*(?:\.|\[)", re.I)
privileged = re.compile(r"self-hosted|pull_request_target|/dev/kvm|dev/agent-e2e|dev/e2e/")


def host_free_contract(filename, document):
    assert document["permissions"]["contents"] == "read"
    for name, job in document["jobs"].items():
        assert job["runs-on"] == ("ubuntu-24.04-arm" if name == "native-engine-arm64" else "ubuntu-24.04"), name
        assert type(job["timeout-minutes"]) is int and job["timeout-minutes"] > 0, name
        assert "write" not in job.get("permissions", {}).values(), name
    assert "write" not in document["permissions"].values()
    scanned = deepcopy(document)
    fetch_workflow, fetch_job, fetch_name = PUBLISHED_TAG_STEP
    if filename == fetch_workflow:
        fetch = select_step(scanned["jobs"][fetch_job], name=fetch_name)
        # Exempt the validated TSV read and scan the rest of the workflow.
        fetch["run"] = fetch["run"].removeprefix(PUBLISHED_TAG_INPUTS)
    assert not any(secret.search(value) or privileged.search(value) for value in scalar_strings(scanned)), (
        "host-free workflow contains a privileged CI mechanism")
    actions = [step for step in steps(document) if "uses" in step]
    assert all(re.fullmatch(r"[^@\s]+@[0-9a-f]{40}", step["uses"]) for step in actions)
    assert {"actions/checkout", "actions/setup-go"} <= {action(step) for step in actions}
    assert all(step["with"]["persist-credentials"] is False for step in actions if action(step) == "actions/checkout")


for filename in ("ci.yml", "deep-ci.yml"):
    host_free_contract(filename, workflows[filename])

unsafe = deepcopy(ci_workflow)
unsafe["jobs"]["verify-go"]["steps"].append({
    "name": "Read the baseline outside the tag fetch",
    "run": "cat dev/e2e/published-upgrade-baselines.tsv",
})
try:
    host_free_contract("ci.yml", unsafe)
except AssertionError as error:
    assert str(error) == "host-free workflow contains a privileged CI mechanism"
else:
    raise AssertionError("host-free workflow accepted a baseline reference in another step")


# The compatibility parser must come from the Ubuntu host.
assert all("container" not in job for job in ci.values())
assert {"verify", "compatibility"} <= ci.keys()
assert {"workflow_dispatch", "schedule"} <= triggers(deep).keys()
deep_runs = runs(deep["jobs"]["deep-go"]["steps"]).splitlines()
for command in (
    "make build VERSION=0.29.0-test",
    "umask 0022 && go test -race -shuffle=on -count=2 -timeout=60m ./...",
    "go test ./internal/command -run '^$' -fuzz '^FuzzParseDoesNotPanic$' -fuzztime=60s",
    "go test ./internal/observation -run '^$' -fuzz '^FuzzValidateJSON$' -fuzztime=60s",
):
    assert command in deep_runs, command

for document in (ci_workflow, release):
    native = document["jobs"]["native-engine-arm64"]
    assert native["runs-on"] == "ubuntu-24.04-arm"
    settings = {action(step): step.get("with", {}) for step in native["steps"] if "uses" in step}
    assert settings["actions/checkout"]["persist-credentials"] is False
    assert settings["actions/setup-go"]["go-version-file"] == "go.mod"
    native_runs = runs(native["steps"]).splitlines()
    for command in ("make build VERSION=0.29.0-test", ".build/yard version",
                    "go test -count=1 -timeout=20m ./cmd/... ./internal/..."):
        assert command in native_runs, command
    for step in native["steps"]:
        if step.get("run", "").startswith("bash "):
            assert (root / step["run"].split()[1]).is_file(), step
    assert not any("scripts/install-key-tools.sh" in value for value in scalar_strings(document)), (
        "workflow bypasses the prepared-context installer")

prepare = release_jobs["prepare"]
assert set(prepare["needs"]) == {"host-free-verify", "native-engine-arm64"}
# The parts run each `make verify` command and each release-only check exactly once.
verify = release_jobs["host-free-part"]
parts = verify["strategy"]["matrix"]["include"]
assert verify["strategy"]["matrix"].keys() == {"include"} and verify["strategy"]["fail-fast"] is False
shell_count = sum(part["part"].startswith("shell-") for part in parts)
makefile = (root / "Makefile").read_text()
prerequisites, recipe = re.search(r"^verify-in-run:(.*)\n((?:\t.*\n)+)", makefile, re.M).groups()
expected = ["make " + name for name in prerequisites.split()]
expected += [line.strip().replace("$(MAKE)", "make") for line in recipe.splitlines()]
expected.remove("./tests/run.sh")
expected += ["./tests/run.sh --go", *(f"./tests/run.sh --shell --part {i}/{shell_count}" for i in range(1, shell_count + 1))]
expected += ["bash dev/shellcheck.sh", "make cli-docs-check", "bash dev/test-profiles.sh --e2e --list",
             "make build VERSION=0.29.0-test", "python3 -B dev/release-acceptance.py run-preflights"]
assert sorted(line for part in parts for line in part["checks"].splitlines()) == sorted(expected)
run_part = select_step(verify, name="Verify release candidate")
assert run_part["env"] == {"PART_CHECKS": "${{ matrix.checks }}"}
assert 'bash -exo pipefail -c "$PART_CHECKS" 2>&1 | tee .build/ci-logs/verify.log' in run_part["run"].splitlines()
assert "set -o pipefail" in run_part["run"].splitlines()
assert "unshare --user --map-root-user --mount --pid --fork --kill-child=SIGKILL true" in runs(verify["steps"])
# The counted job needs every other host-free job and is skipped unless all of them succeeded.
counted = release_jobs["host-free-verify"]
assert {counted["needs"]} == release_jobs.keys() - {"validate", "native-engine-arm64", "host-free-verify", "prepare"}
for block in (verify, run_part, counted, prepare):
    assert "if" not in block and "continue-on-error" not in block
diagnostics = select_step(verify, name="Preserve failed host-free diagnostics")
assert diagnostics["if"] == "failure()" and ".build/test-runs/" in diagnostics["with"]["path"].splitlines()
assert diagnostics["with"]["name"] == "release-host-free-${{ matrix.part }}-${{ github.run_attempt }}"
freeze = select_step(prepare, name="Freeze prepared source and exact assets")
adapter = select_step(prepare, run="bash tests/real-host/adapter-contracts.sh")
build = select_step(prepare, name="Build final-version release assets once")
compat = select_step(prepare, name="Verify released updater compatibility")
order = prepare["steps"].index
assert order(adapter) < order(freeze) and order(build) < order(compat) < order(freeze)
assert "2>&1 | tee .build/ci-logs/verify-release-upgrades.log" in compat["run"]
assert "python3 dev/verify-release-upgrades.py --release-dir .build/release --version 99.0.0" in runs(ci["compatibility"]["steps"])
assert all("ubuntu-latest" not in job["runs-on"] for job in release_jobs.values())
print("ok: CI and Release share the prepared-context real-adapter gate")

stale_script = select_step(workflows["stale-runs.yml"]["jobs"]["cancel"], name="Cancel runs older than a day")["run"]
assert "select(now - (.startedAt // .createdAt | fromdateiso8601) > 24 * 3600)" in stale_script
assert "[.databaseId, .workflowName, .headBranch, .startedAt // .createdAt]" in stale_script
mock_stale_gh = r'''
gh() {
    if [[ $1 == run && $2 == list ]]; then
        if [[ $4 == queued ]]; then
            printf '123\tTest workflow\tmaster\t%s\n' "$(date -u -d "$STALE_AGE minutes ago" +%FT%TZ)"
        fi
    elif [[ $* == "api --silent -X POST repos/$GH_REPO/actions/runs/123/$ENDPOINT" ]]; then
        printf 'gh: Cancellation refused. (HTTP %s)\n' "$HTTP_STATUS" >&2
        return 1
    else
        printf 'Unexpected gh command: %s\n' "$*" >&2
        return 2
    fi
}
'''
for age, endpoint in (("1470", "cancel"), ("1560", "force-cancel")):
    for status, expected_rc in (("409", 0), ("500", 1)):
        env = dict(os.environ, STALE_AGE=age, ENDPOINT=endpoint, HTTP_STATUS=status,
                   GITHUB_SERVER_URL="https://github.com", GH_REPO="example/repo",
                   GITHUB_STEP_SUMMARY=os.devnull)
        result = subprocess.run(["bash", "-e", "-c", mock_stale_gh + stale_script],
                                env=env, capture_output=True, text=True, check=False)
        url = "https://github.com/example/repo/actions/runs/123"
        assert result.returncode == expected_rc, (endpoint, status, result)
        if status == "409":
            assert "::warning" in result.stdout and f"HTTP 409 ({url})" in result.stdout, result
        else:
            assert "::error" in result.stdout and f"{url}: gh: Cancellation refused. (HTTP 500)" in result.stderr, result

for lane, command, standalone, extra in (
    ("go", "./tests/run.sh --go", "make cli-docs-check", "make lint 2>&1 | tee .build/ci-logs/lint.log"),
    ("shell", './tests/run.sh --shell --part "$PART" --shuffle "$GITHUB_RUN_ID"', "bash dev/shellcheck.sh", "bash tests/real-host/adapter-contracts.sh"),
    ("profiles", "}", "bash dev/test-profiles.sh --e2e --list",
     'make build VERSION=0.29.0-test &&\n'
     '    bash dev/test-profiles.sh --shuffle "$GITHUB_RUN_ID"'),
):
    job = ci[f"verify-{lane}"]
    select_step(job, run=standalone)
    for contract in (extra, "set -o pipefail", f"{command} 2>&1 | tee .build/ci-logs/verify-{lane}.log"):
        assert contract in runs(job["steps"]), (lane, contract)
    diagnostics = select_step(job, name="Preserve failed host-free diagnostics")
    assert diagnostics["if"] == "failure()"
    artifact = "shell-${{ matrix.part }}" if lane == "shell" else lane
    assert diagnostics["with"]["name"] == "ci-host-free-" + artifact + "-${{ github.run_attempt }}"
    if lane != "profiles":
        assert ".build/test-runs/" in diagnostics["with"]["path"].splitlines()

# The parts together cover every core shell check, and each other step runs in one of them.
# `needs.verify-shell.result` is success only when every part succeeded.
shell_job = ci["verify-shell"]
shell_parts = shell_job["strategy"]["matrix"]["part"]
assert shell_job["strategy"]["matrix"].keys() == {"part"} and shell_parts == list(range(1, len(shell_parts) + 1))
assert "if" not in shell_job and "continue-on-error" not in shell_job
core_shell = select_step(shell_job, name="Core shell verification")
assert core_shell["env"]["PART"] == "${{ matrix.part }}/${{ strategy.job-total }}" and "if" not in core_shell
for once in ("bash dev/shellcheck.sh", "bash tests/real-host/adapter-contracts.sh"):
    assert select_step(shell_job, run=once)["if"] == "matrix.part == 1", once

gate = ci["verify"]
assert set(gate["needs"]) == {"verify-go", "verify-shell", "verify-profiles"}
check = select_step(gate, name="Require every verification job to succeed")
assert gate["if"] == check["if"] == "always()"
for name in ("go", "shell", "profiles"):
    assert check["env"][name.upper() + "_RESULT"] == "${{ needs.verify-" + name + ".result }}"
assert select_step(gate, run="exit 1")["if"] == "cancelled()"
gate_script = check["run"]
for results in product(("success", "failure", "cancelled", "skipped"), repeat=3):
    env = dict(os.environ, **dict(zip(("GO_RESULT", "SHELL_RESULT", "PROFILES_RESULT"), results)))
    rc = subprocess.run(["bash", "-e", "-c", gate_script], env=env, stdout=subprocess.DEVNULL, check=False).returncode
    assert (rc == 0) == (results == ("success",) * 3), (results, rc)

def blocking(block):
    return "if" not in block and block.get("continue-on-error", False) is False


EXACT_GUARD = 'test "$WORKFLOW_SHA" = "$COMMIT" && test "$(git rev-parse HEAD)" = "$COMMIT"'
CANDIDATE_REF = "${{ steps.candidate.outputs.commit }}"
HEAD_REF = "${{ github.sha }}"
cpu_condition = "steps.cpu.outputs.run == 'true'"


def dispatch_contract(name, document):
    for job, body in document["jobs"].items():
        job_steps = body.get("steps", [])
        for index, step in enumerate(job_steps):
            uses = action(step)
            context = f"{name}/{job}: {uses or 'run'}"
            arguments = step.get("with", {})
            script = step.get("run", "").replace("\\\n", " ")
            # The baseline fetch writes only validated version tags and leaves HEAD alone.
            if (name, job, step.get("name")) == PUBLISHED_TAG_STEP:
                assert script.startswith(PUBLISHED_TAG_INPUTS), context + " must derive refspecs from baseline versions"
                script = "\n".join(line for line in script.splitlines() if line.strip() != PUBLISHED_TAG_FETCH)
            # All revision changes use reviewed checkout actions, even refs hidden in variables.
            assert not re.search(r"\bgit\b[^\n;&|]*\b(?:fetch|checkout|switch|reset|pull|clone|worktree)\b",
                script), context + " must not change revisions through shell Git"
            if uses == "actions/checkout":
                publication = name == "release-publish.yml" and job == "publish" and arguments.get("ref") == CANDIDATE_REF
                assert "ref" not in arguments or arguments["ref"] == HEAD_REF or publication, (
                    context + " must not check out an input- or output-derived ref")
                if publication:
                    producer = job_steps[index - 1] if index else {}
                    assert blocking(body) and blocking(producer), context + " requires a blocking validated fetch"
                    assert producer.get("id") == "candidate"
                    lines = [line.strip() for line in producer.get("run", "").splitlines()]
                    assert 'identity = module.fetch(module.GitHub(), os.environ["CANDIDATE"], prepared)' in lines
                    assert 'stream.write("commit=" + identity["commit"] + "\\n")' in lines
                if name in ("release.yml", "release-vm.yml"):
                    guard = job_steps[index + 1] if index + 1 < len(job_steps) else {}
                    # On an unsupported CPU the nested copy skips checkout and guard together.
                    if name == "release-vm.yml" and job == "nested":
                        assert step.get("if") == guard.get("if") == cpu_condition, (
                            context + " requires the exact CPU gate for checkout and guard")
                        guard_blocks = guard.get("continue-on-error", False) is False
                    else:
                        guard_blocks = blocking(guard)
                    assert (blocking(body) or name == "release-vm.yml") and guard_blocks, (
                        context + " requires an unconditional blocking job and guard")
                    env = guard.get("env", {})
                    assert (env.get("COMMIT"), env.get("WORKFLOW_SHA"), guard.get("run", "").strip()) == (
                        "${{ inputs.commit }}", HEAD_REF, EXACT_GUARD), (
                        context + " must immediately require exact workflow and candidate commit")
            if uses == "actions/setup-go" and name == "release.yml":
                cache = arguments.get("cache")
                assert cache is False or cache == "false", context + " must set cache: false"


for filename, document in workflows.items():
    if "workflow_dispatch" in triggers(document):
        dispatch_contract(filename, document)


def require_refusal(filename, document):
    try:
        dispatch_contract(filename, document)
    except AssertionError:
        pass
    else:
        raise AssertionError(f"dispatch contract accepted an unsafe {filename} checkout")


for original, replacement in (
    ("refs/tags/v", "refs/heads/"),
    ('"${refspecs[@]}"', '"${{ inputs.commit }}"'),
    ("exit 0", "git checkout FETCH_HEAD"),
):
    unsafe = deepcopy(ci_workflow)
    fetch = select_step(unsafe["jobs"]["verify-go"], name="Fetch published upgrade window tags")
    assert original in fetch["run"]
    fetch["run"] = fetch["run"].replace(original, replacement)
    require_refusal("ci.yml", unsafe)


# A disabled Go cache must never excuse an input checkout or a missing/late guard.
for index, changes in (
    (0, {"with": {"ref": "${{ inputs.commit }}"}}),
    (1, {"run": "true"}),
    (1, {"env": {"COMMIT": "${{ inputs.commit }}", "WORKFLOW_SHA": "${{ inputs.commit }}"}}),
    (1, {"continue-on-error": True}),
    (1, {"if": False}),
):
    unsafe = deepcopy(release)
    unsafe["jobs"]["native-engine-arm64"]["steps"][index].update(changes)
    require_refusal("release.yml", unsafe)
for changes in ({"continue-on-error": True}, {"if": False}):
    unsafe = deepcopy(release)
    unsafe["jobs"]["native-engine-arm64"].update(changes)
    require_refusal("release.yml", unsafe)
for index, step in (
    (1, {"uses": "actions/setup-go@abc", "with": {"cache": False}}),
    (2, {"run": 'git fetch origin "${{ inputs.commit }}"'}),
    (2, {"run": 'git checkout "${{ steps.ref.outputs.commit }}"'}),
    (2, {"run": 'git -C "$RUNNER_TEMP/source" checkout "${{ inputs.commit }}"'}),
    (2, {"env": {"REF": "${{ inputs.commit }}"}, "run": 'git fetch origin "$REF"'}),
    (2, {"uses": "actions/checkout@abc", "with": {"ref": "${{ steps.ref.outputs.commit }}"}}),
):
    unsafe = deepcopy(release)
    unsafe["jobs"]["native-engine-arm64"]["steps"].insert(index, step)
    require_refusal("release.yml", unsafe)
for changes in ({"if": "steps.cpu.outputs.run == 'false'"}, {"continue-on-error": True}):
    unsafe = deepcopy(hosted_vm)
    select_step(unsafe["jobs"]["nested"], name="Require exact workflow and candidate commit").update(changes)
    require_refusal("release-vm.yml", unsafe)
safe = deepcopy(release)
checkout, guard, *_ = safe["jobs"]["native-engine-arm64"]["steps"]
checkout["with"]["ref"] = HEAD_REF
guard["continue-on-error"] = False
dispatch_contract("release.yml", safe)
publish = workflows["release-publish.yml"]
require_refusal("other.yml", publish)
unsafe = deepcopy(publish)
publish_steps = unsafe["jobs"]["publish"]["steps"]
checkout, = [step for step in publish_steps if action(step) == "actions/checkout"
             and step.get("with", {}).get("ref") == CANDIDATE_REF]
checkout["with"]["ref"] = "${{ steps.other.outputs.commit }}"
require_refusal("release-publish.yml", unsafe)

unsafe = deepcopy(publish)
producer = select_step(unsafe["jobs"]["publish"], id="candidate")
producer["run"] = producer["run"].replace("identity = module.fetch", "identity = unchecked_fetch")
require_refusal("release-publish.yml", unsafe)

def module(name, path):
    spec = importlib.util.spec_from_file_location(name, root / path)
    result = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(result)
    return result
# Token access is limited to these runner steps. Guests and diagnostic steps
# must never receive repository secrets or github.token.
token_sites = {
    "release-vm.yml": {
        ("check", "actions/download-artifact", "github-token: ${{ github.token }}"),
        ("nested", "actions/download-artifact", "github-token: ${{ github.token }}"),
        ("reschedule", "Find nested checks that ran on no supported Intel runner", "GH_TOKEN: ${{ github.token }}"),
        ("reschedule", "Dispatch nested checks again on new runners", "GH_TOKEN: ${{ github.token }}"),
    },
    "periodic-e2e.yml": {
        ("changes", "Compare with the last finished run", "GH_TOKEN: ${{ github.token }}"),
        ("supersede", "Replace earlier runs on this branch", "GH_TOKEN: ${{ github.token }}"),
        ("check", "Fetch the activation predecessor release", "GH_TOKEN: ${{ github.token }}"),
        # Reads sibling jobs before the source is checked out on this runner.
        ("nested", "Leave the check to an earlier copy on Intel", "GH_TOKEN: ${{ github.token }}"),
        ("reschedule", "Retry nested VM checks that landed on an excluded CPU", "GH_TOKEN: ${{ github.token }}"),
    },
}
token = re.compile(r"github\s*(?:\.\s*token|\[\s*['\"]token['\"]\s*\])", re.I)
for filename, allowed in token_sites.items():
    document = deepcopy(workflows[filename])
    for job, selector, setting in sorted(allowed):
        key, value = setting.split(": ", 1)
        if selector.startswith("actions/"):
            step, = [step for step in document["jobs"][job]["steps"] if action(step) == selector]
            assert step["with"].pop(key) == value
        else:
            assert select_step(document["jobs"][job], name=selector)["env"].pop(key) == value
    assert not any(token.search(value) or secret.search(value) for value in scalar_strings(document)), filename

# Diagnostics run and upload independently of PASS with time reserved before the job limit.
snapshot_name = "Snapshot hosted check diagnostics"
upload_name = "Upload hosted check diagnostics"
hosted_run_name = "Run exact collector selection through the shared pool setup"
pool_run_name = "Install the pool and hold one lease"
hosted = hosted_vm["jobs"]
periodic_jobs = workflow["jobs"]
assert triggers(hosted_vm).keys() == {"workflow_dispatch"}
assert hosted_vm["permissions"] == {"contents": "read", "actions": "read"}
assert hosted["reschedule"]["permissions"] == {"contents": "read", "actions": "write"}
for name, job in hosted.items():
    assert job["runs-on"] == "ubuntu-24.04", name
    if name != "reschedule":
        assert "write" not in job.get("permissions", {}).values(), name
assert hosted["check"]["strategy"]["max-parallel"] == 16
for name in ("check", "nested"):
    job = hosted[name]
    assert job["timeout-minutes"] == 350 and job["strategy"]["fail-fast"] is False
    download, = [step["with"] for step in job["steps"] if action(step) == "actions/download-artifact"]
    assert download["run-id"] == "${{ inputs.candidate_run }}"
    assert download["name"] == "release-candidate-${{ inputs.candidate_attempt }}"
    assert "bash dev/ci/periodic-e2e.sh acceptance" in select_step(job, name=hosted_run_name)["run"]
    exporter = select_step(job, id="evidence")
    assert "python3 -B dev/ci/release-vm.py" in exporter["run"] and "continue-on-error" not in exporter
    copy = "-copy${{ matrix.copy }}" if name == "nested" else ""
    evidence, = [step for step in job["steps"] if action(step) == "actions/upload-artifact"
                 and step["with"]["name"] == f"ci-hosted{copy}-${{{{ strategy.job-index }}}}-${{{{ github.run_attempt }}}}"]
    condition = "always()" + (f" && {cpu_condition}" if name == "nested" else "")
    assert evidence["if"] == condition + " && steps.evidence.outcome == 'success'"
    assert "continue-on-error" not in evidence

for document, jobs in ((hosted_vm, {"check": hosted_run_name, "nested": hosted_run_name}),
                       (workflow, {"pool": pool_run_name, "check": "Run the check", "nested": "Run the check"})):
    document_steps = steps(document)
    for name in (snapshot_name, upload_name):
        assert sum(step.get("name") == name for step in document_steps) == len(jobs)
    assert sum(step.get("name") in jobs.values() for step in document_steps) == len(jobs), (
        "unexpected number of hosted check run steps")
    for job_id, run_name in jobs.items():
        job = document["jobs"][job_id]
        snapshot = select_step(job, name=snapshot_name)
        upload = select_step(job, name=upload_name)
        for step in (snapshot, upload):
            condition = "always()"
            if job_id == "nested":
                condition += " && " + (cpu_condition if document is hosted_vm else "steps.copy.outputs.run == 'true'")
            assert step["if"] == condition
            assert step["continue-on-error"] is True
        for command in ('periodic-e2e.sh diagnostics', '--diagnostics --status',
                        '--logs "$RUNNER_TEMP/hosted-logs"', '--evidence "$HOME/.subyard/e2e"',
                        '--destination "$RUNNER_TEMP/hosted-diagnostics"'):
            assert command in snapshot["run"], command
        assert action(upload) == "actions/upload-artifact"
        assert upload["with"]["path"] == "${{ runner.temp }}/hosted-diagnostics/"
        assert upload["with"]["if-no-files-found"] == "error"
        assert not upload["with"]["name"].startswith("ci-hosted-")
        assert select_step(job, name=run_name)["timeout-minutes"] in {340, 110}
        # A refused age or SOPS download must not fail a job that sets up yards.
        archives = select_step(job, uses="./.github/actions/key-tool-archives")
        assert archives.get("if") == select_step(job, name=run_name).get("if"), job_id
        assert job["steps"].index(archives) < job["steps"].index(select_step(job, name=run_name)), job_id
a = module("acceptance", "dev/release-acceptance.py")
hosted_blob = a.git_blob_sha((root / ".github/workflows/release-vm.yml").read_bytes())
assert a.CI_HOSTED_POLICIES == {"911e6588dded3367817a8c21c5a849dd5b945b2e",
                                "836bbd8229d65149c75731a2f9ea46f2aa45e241",
                                "14d5180368026f77db2f4890ec5b3d0fd9706a24",
                                "bf7eea8d8a2ddc4073a7fe7d4be8a6ce6475a13e",
                                "dcccabd1926c795ef9749c89e770a89875eeaf50",
                                "db009feebe6cca65e065ad05f8c1f7a7deeeca56",
                                "f7f01b7da3478cabd211ea7459ae206d609267b2",
                                "f570c03d9b38e11f37d62231f488890b708c2b6f",
                                hosted_blob}
assert a.CI_HOSTED_NESTED_POLICIES == {"f7f01b7da3478cabd211ea7459ae206d609267b2",
                                       "f570c03d9b38e11f37d62231f488890b708c2b6f", hosted_blob}
p = module("periodic", "dev/ci/plan-periodic-checks.py")
# Hosted release work that needs nested VMs uses the Intel-gated job.
# A CI_HOSTED_RUNNER check runs its KVM guests on the hosted runner itself, on any CPU.
release_declarations = a.check_declarations(root, a.profile_inventory(root))
hosted_nested = {name for name, entry in release_declarations.items()
                 if "nested-vm" in entry.get("needs", [])} & a.CI_HOSTED_CHECKS - a.CI_HOSTED_RUNNER
assert not {name for name in a.CI_HOSTED_RUNNER if "nested-kvm" in release_declarations[name]["needs"]}
# The split-covered full run needs no nested VM; the release smoke on all three images does.
assert "vm:p0-full" not in hosted_nested and "p0-release-smoke" in hosted_nested
hosted_nested |= a.SMOKE_IMAGES.keys()
assert a.hosted_nested_checks(root, a.profile_inventory(root)) == hosted_nested
publication = module("publication", "dev/release-publication.py")
assert hosted["check"]["if"] == "${{ inputs.checks != '[]' }}"
assert hosted["nested"]["if"] == "${{ inputs.nested != '[]' }}"
assert hosted["nested"]["name"] == "${{ matrix.check }} #${{ matrix.copy }}"
# Like Periodic E2E: one copy in the first run, HOSTED_NESTED_COPIES in each retry.
copies = list(range(1, publication.HOSTED_NESTED_COPIES + 1))
assert hosted["nested"]["strategy"]["matrix"]["copy"] == f"${{{{ fromJSON(inputs.attempt > 0 && '{copies}' || '[1]') }}}}"
# Every nested step after the CPU gate runs only on a supported CPU.
hosted_cpu, *hosted_nested_steps = hosted["nested"]["steps"]
assert hosted_cpu["name"] == "Require a runner CPU on which nested VMs work for these checks"
assert all(cpu_condition in step.get("if", "") for step in hosted_nested_steps)
assert sum(step.get("name") == publication.HOSTED_RUN_STEP for step in hosted_nested_steps) == 1
assert publication.HOSTED_ARTIFACT.fullmatch("ci-hosted-copy2-7-1").groups() == ("2", "1")
# Only a first attempt continues the chain, from a job that checks out and runs no repository code.
retry_guard = "${{ !cancelled() && needs.nested.result != 'skipped' && github.run_attempt == 1 }}"
reschedule = hosted["reschedule"]
assert reschedule["needs"] in ("nested", ["nested"]) and reschedule["if"] == retry_guard
assert not any("uses" in step for step in reschedule["steps"]) and "bash dev/" not in runs(reschedule["steps"])
missed_step = select_step(reschedule, id="missed")
dispatch_step = select_step(reschedule, name=publication.HOSTED_DISPATCH_STEP)
assert reschedule["steps"].index(missed_step) < reschedule["steps"].index(dispatch_step), (
    "Release VM must find missed checks before dispatching retries")
dispatch_script = dispatch_step["run"]
assert 'if [ "$head" != "$COMMIT" ]; then' in dispatch_script and "branch moved" in dispatch_script
assert type(hosted_vm["env"]["NESTED_ATTEMPTS"]) is int

regular_checks = periodic_jobs["check"]
activation_fetch = select_step(regular_checks, name="Fetch the activation predecessor release")
activation_run = select_step(regular_checks, name="Run the check")
assert regular_checks["steps"].index(activation_fetch) < regular_checks["steps"].index(activation_run), (
    "Periodic E2E must fetch the activation predecessor before running the check")
# This credentialed step reads the version pin and calls GitHub without running checkout code.
assert activation_fetch["if"] == "matrix.id == 'profile:github/release-activation'"
assert activation_fetch["run"].splitlines() == [
    r'''baseline="$(awk -F '\t' '$4 == "anchor" { print $1 }' dev/e2e/published-upgrade-baselines.tsv)"''',
    r'''[[ "$baseline" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]''',
    'gh api --hostname github.com "repos/Subyard/Subyard/releases/tags/v$baseline" > "$RUNNER_TEMP/published-release.json"',
]
assert activation_run["env"]["SUBYARD_E2E_PUBLISHED_RELEASE_JSON"] == "${{ runner.temp }}/published-release.json"
planner = ["python3", "-B", "dev/ci/plan-periodic-checks.py"]
default_plan = json.loads(subprocess.check_output(planner, cwd=root, text=True))
assert default_plan == p.plan(root)
matrices = module("matrices", "tests/test-lane-matrices.py")
assert matrices.planner_id_literals('"p0:peer p0:transport".split()', default_plan) == ["p0:peer", "p0:transport"]
assert matrices.planner_id_literals('"p0:peer,p0:transport".split(",")', default_plan) == ["p0:peer", "p0:transport"]
images = ("debian-13", "ubuntu-24.04", "ubuntu-26.04")
events = triggers(workflow)
image_input = events["workflow_dispatch"]["inputs"]["image"]
assert image_input["type"] == "choice" and image_input["default"] == images[0]
assert tuple(image_input["options"]) == images
debian, ubuntu, _ = images
daily_cron = "0 5 * * *"
assert {entry["cron"] for entry in events["schedule"]} == {"23 0,12 * * *", "23 6,18 * * *", daily_cron}
assert events["push"]["branches"] == ["ci-probe/**"]
lease_image = "inputs.image || (github.event.schedule == '23 6,18 * * *' && 'ubuntu-24.04') || 'debian-13'"
assert workflow["env"]["LEASE_IMAGE"] == f"${{{{ {lease_image} }}}}"
release_vm_input = f"inputs.release_vm || github.event.schedule == '{daily_cron}'"
assert workflow["env"]["RELEASE_VM"] == f"${{{{ {release_vm_input} }}}}"
run_name = " ".join(workflow["run-name"].split())
concurrency = workflow["concurrency"]
# Every run names its image, pushes too; the image does not depend on the branch.
assert f"format(' ({{0}})', {lease_image})" in run_name and "github.ref" not in run_name
# Full runs, selected checks and retries retain separate groups per branch.
assert " ".join(concurrency["group"].split()) == (
    "periodic-e2e-${{ github.ref }}${{ inputs.origin && format('-retry-{0}', inputs.origin)"
    f" || (inputs.checks || {release_vm_input}) && format(':selected:{{0}}', github.run_id)"
    f" || format(':image:{{0}}', {lease_image}) }}}}"
)
assert "|| (inputs.checks && format('{0}, selected checks', github.workflow)) || github.workflow }}" in run_name
# Supersede recognizes daily runs and their retry origins by this title.
assert f"|| (({release_vm_input}) && format('{{0}}, release VM checks', github.workflow))" in run_name
assert concurrency["cancel-in-progress"] == "${{ !inputs.origin }}"
pool_run = select_step(periodic_jobs["pool"], name=pool_run_name)["run"]
assert '--image "$LEASE_IMAGE" bash dev/e2e/p0-acceptance.sh --lane boundary --slot 1' in pool_run
assert '-f attempt="$attempt" -f image="$LEASE_IMAGE"' in runs(periodic_jobs["reschedule"]["steps"])

# Run both read/cancel steps with fake GitHub metadata and the real jq filters.
for name in ("check", "nested"):
    run = select_step(periodic_jobs[name], name="Run the check")
    assert run["env"]["SUBYARD_E2E_POOL_CPU"] == "${{ matrix.cpu }}", f"{name} must pass the matrix CPU to the pool"
    assert run["env"]["CHECK_COMMAND"] == "${{ toJSON(matrix.command) }}"
    assert 'tar.gz" "${command[@]}"' in run["run"]
assert runs(steps(workflow)).count('tar.gz" "${command[@]}"') == 2, "Periodic E2E must invoke only the two check commands"
assert sum(step.get("env", {}).get("CHECK_COMMAND") == "${{ toJSON(matrix.command) }}"
           for step in steps(workflow)) == 2
gh = r'''
gh() {
  case "$1 $2" in
    'run list')
      if [ "$TEST_JOB" = changes ]; then
        [[ " $* " == *" --commit $HEAD --status completed "* ]] || return 90
      else
        [[ " $* " == *" --branch $REF "* ]] || return 91
      fi
      printf '%s\n' "$RUNS"
      return "$LIST_EXIT" ;;
    'run view')
      printf 'view %s\n' "$3" >> "$TRACE"
      [[ "$4" == --json && "$6" == --jq ]] || return 94
      jq -c --arg id "$3" '.[$id] // error("unexpected run")' <<<"$JOB_RESULTS" | jq -r "$7" ;;
    'run cancel') printf 'cancel %s\n' "$3" >> "$TRACE" ;;
    *) return 92 ;;
  esac
}
'''

def run_metadata(run_id, event, title, status="completed", conclusion="success"):
    return {"databaseId": run_id, "event": event, "displayTitle": title,
            "status": status, "conclusion": conclusion}

def job_result(name, conclusion, *others):
    jobs = [(name, conclusion), *others]
    return {"status": "completed", "jobs": [{"name": job, "status": "completed", "conclusion": result}
                                            for job, result in jobs]}

def exercise_step(job, image, runs, job_results, event="schedule", ref="master", origin="", run_id=50, list_exit=0,
                  release_vm="false"):
    name = {"changes": "Compare with the last finished run", "supersede": "Replace earlier runs on this branch"}[job]
    script = select_step(periodic_jobs[job], name=name)["run"]
    with tempfile.TemporaryDirectory(dir="/tmp") as directory:
        trace, output, summary = (Path(directory) / name for name in ("trace", "output", "summary"))
        trace.touch()
        output.touch()
        result = subprocess.run(["bash", "-euo", "pipefail", "-c", gh + script], cwd=root,
                                env=dict(os.environ, TEST_JOB=job, RUNS=json.dumps(runs), LIST_EXIT=str(list_exit),
                                         JOB_RESULTS=json.dumps(job_results), EVENT=event, REF=ref, HEAD="ab" * 20,
                                         GITHUB_REF=f"refs/heads/{ref}", RUN_ID=str(run_id), ORIGIN=origin,
                                         LEASE_IMAGE=image, RELEASE_VM=release_vm, TRACE=str(trace),
                                         GITHUB_OUTPUT=str(output), GITHUB_STEP_SUMMARY=str(summary)))
        return result.returncode, output.read_text().strip(), trace.read_text().splitlines()

debian_run = run_metadata(10, "schedule", f"Periodic E2E ({debian})", conclusion="failure")
daily_run = run_metadata(11, "schedule", f"Periodic E2E, release VM checks ({debian})")
ubuntu_run = run_metadata(20, "schedule", f"Periodic E2E ({ubuntu})")
cancelled = run_metadata(9, "schedule", f"Periodic E2E ({ubuntu})", conclusion="cancelled")
manual = run_metadata(8, "workflow_dispatch", f"Periodic E2E ({ubuntu})")
probe = run_metadata(7, "push", f"Periodic E2E ({ubuntu})")  # Push titles are commit messages.
legacy = run_metadata(6, "schedule", "Periodic E2E")
assert exercise_step("changes", ubuntu, [debian_run, cancelled, manual, probe, legacy], {}) == (0, "matrix=true", [])
pool_ok = job_result("pool", "success", ("supersede", "success"))
# A pool-only run skipped supersede; it does not cover the commit on its own.
pool_only = job_result("pool", "success", ("supersede", "skipped"))
assert exercise_step("changes", ubuntu, [ubuntu_run], {"20": pool_only}) == (0, "matrix=true", ["view 20"])
assert exercise_step("changes", ubuntu, [ubuntu_run, debian_run], {"20": pool_ok}) == (0, "matrix=false", ["view 20"])
assert exercise_step("changes", debian, [ubuntu_run, debian_run], {"10": pool_ok}) == (0, "matrix=false", ["view 10"])
assert exercise_step("changes", debian, [daily_run], {}) == (0, "matrix=true", [])
assert exercise_step("changes", debian, [debian_run], {}, release_vm="true", list_exit=93) == (0, "matrix=true", [])
assert exercise_step("changes", ubuntu, [ubuntu_run], {"20": job_result("pool", "skipped")}) == (0, "matrix=true", ["view 20"])
assert exercise_step("changes", debian, [probe, legacy], {"6": job_result("pool", "failure"), "7": pool_ok}) == (
    0, "matrix=false", ["view 6", "view 7"])
for event in ("push", "workflow_dispatch"):
    assert exercise_step("changes", ubuntu, [], {}, event=event, list_exit=93) == (0, "matrix=true", [])
assert exercise_step("changes", ubuntu, [], {}, list_exit=93) == (93, "", [])
# A covered schedule still builds the candidate and leases through pool, but plans no checks.
assert "if" not in periodic_jobs["candidate"], "candidate must run on covered commits"
assert not any("needs.changes" in value for value in scalar_strings(periodic_jobs["pool"])), "pool must run on covered commits"
assert " ".join(periodic_jobs["supersede"]["if"].split()) == (
    "${{ needs.changes.outputs.matrix == 'true' && (inputs.origin || !inputs.checks)"
    f" && !inputs.release_vm && github.event.schedule != '{daily_cron}' }}}}"
)

retry_title = "Nested VM checks on Intel, attempt 1, for run 10"
def full_run(run_id, image, event="schedule", status="completed"):
    return run_metadata(run_id, event, f"Periodic E2E ({image})", status)
debian_retry = run_metadata(30, "workflow_dispatch", f"{retry_title} ({debian})", "in_progress")
ubuntu_retry = run_metadata(40, "workflow_dispatch", f"{retry_title} ({ubuntu})", "in_progress")
legacy_retry = run_metadata(25, "workflow_dispatch", retry_title, "in_progress")
retries = [ubuntu_retry, debian_retry, legacy_retry]
assert exercise_step("supersede", ubuntu, [*retries, full_run(10, ubuntu)], {}) == (0, "", ["cancel 40"])
assert exercise_step("supersede", debian, [*retries, full_run(10, debian)], {}) == (0, "", ["cancel 30"])
# Branches supersede per image too: a run for one image leaves retries for another running.
for image, cancelled_retry in ((debian, "cancel 30"), (ubuntu, "cancel 40")):
    assert exercise_step("supersede", image, [*retries, full_run(10, image, "workflow_dispatch")], {},
                         event="workflow_dispatch", ref="feature") == (0, "", [cancelled_retry])
assert exercise_step("supersede", debian, [*retries, run_metadata(10, "push", "Probe")], {}, event="push",
                     ref="ci-probe/test") == (0, "", ["cancel 30"])
assert exercise_step("supersede", ubuntu, [*retries, full_run(10, ubuntu)], {}, ref="ci-probe/test") == (
    0, "", ["cancel 40"])
assert exercise_step("supersede", debian, [legacy_retry], {}, ref="ci-probe/test") == (0, "", [])
# Retries of selected checks, and retries whose origin is no longer listed, keep running.
selected_main = run_metadata(12, "workflow_dispatch", f"Periodic E2E, selected checks ({debian})")
selected_retry = run_metadata(32, "workflow_dispatch", f"{retry_title.replace('run 10', 'run 12')} ({debian})",
                              "in_progress")
orphan_retry = run_metadata(33, "workflow_dispatch", f"{retry_title.replace('run 10', 'run 4')} ({debian})",
                            "in_progress")
daily_retry = run_metadata(31, "workflow_dispatch", f"{retry_title.replace('run 10', 'run 11')} ({debian})", "in_progress")
assert exercise_step("supersede", debian, [orphan_retry, selected_retry, daily_retry, debian_retry, selected_main, daily_run,
                                           full_run(10, debian)], {}) == (0, "", ["cancel 30"])
branch_debian = run_metadata(60, "workflow_dispatch", f"Periodic E2E ({debian})", "in_progress")
branch_push = run_metadata(61, "push", "Probe a runner change", "in_progress")
assert exercise_step("supersede", debian, [ubuntu_run], {}, origin="10") == (0, "", [])
supersede_ok = job_result("supersede", "success")
assert exercise_step("supersede", ubuntu, [ubuntu_run, debian_run, full_run(5, ubuntu)], {"20": supersede_ok},
                     origin="5") == (0, "", ["view 20", "cancel 50"])
assert exercise_step("supersede", ubuntu, [debian_run, full_run(5, ubuntu)], {"10": supersede_ok}, origin="5",
                     ref="ci-probe/test") == (0, "", [])
assert exercise_step("supersede", ubuntu, [ubuntu_run, full_run(5, ubuntu)], {"20": job_result("supersede", "skipped")},
                     origin="5") == (0, "", ["view 20"])
assert exercise_step("supersede", ubuntu, [manual, full_run(5, ubuntu)], {"8": supersede_ok}, origin="5") == (
    0, "", ["view 8", "cancel 50"])
# A retry on a branch stops only for a newer main run of its own image; pushes are Debian runs.
for ref in ("feature", "ci-probe/test"):
    assert exercise_step("supersede", ubuntu, [branch_push, branch_debian, full_run(5, ubuntu, "workflow_dispatch")],
                         {}, event="workflow_dispatch", ref=ref, origin="5") == (0, "", [])
assert exercise_step("supersede", debian, [branch_debian, full_run(5, debian, "workflow_dispatch")],
                     {"60": supersede_ok}, event="workflow_dispatch", ref="feature", origin="5") == (
    0, "", ["view 60", "cancel 50"])
assert exercise_step("supersede", debian, [branch_push, run_metadata(5, "push", "Probe")], {"61": supersede_ok},
                     event="workflow_dispatch", ref="ci-probe/test", origin="5") == (0, "", ["view 61", "cancel 50"])
# A retry of selected checks, or of a run no longer listed, is never replaced; a newer run of
# selected checks replaces no retry.
newer_selected = run_metadata(70, "workflow_dispatch", f"Periodic E2E, selected checks ({debian})", "in_progress")
for origin in ("12", "4"):
    assert exercise_step("supersede", debian, [branch_debian, selected_main], {"60": supersede_ok},
                         event="workflow_dispatch", ref="feature", origin=origin) == (0, "", [])
assert exercise_step("supersede", debian, [newer_selected, full_run(5, debian, "workflow_dispatch")],
                     {"70": supersede_ok}, event="workflow_dispatch", ref="feature", origin="5") == (0, "", [])

# While its replacement was queued, a retry of run 10 could have started with a later run ID.
late_retry = run_metadata(50, "workflow_dispatch", f"{retry_title} ({debian})", "in_progress")
new_chain = run_metadata(55, "workflow_dispatch", f"{retry_title.replace('run 10', 'run 21')} ({debian})", "in_progress")
assert exercise_step("supersede", debian, [new_chain, late_retry, ubuntu_retry, full_run(21, debian, status="in_progress"),
                                           full_run(10, debian)], {}, run_id=20) == (0, "", ["cancel 50"])

# The old concurrency group is still active. Only the scheduled origin proves the image.
legacy_main = run_metadata(10, "schedule", "Periodic E2E", "in_progress")
legacy_manual = run_metadata(11, "workflow_dispatch", "Periodic E2E", "in_progress")
manual_retry = run_metadata(26, "workflow_dispatch", retry_title.replace("run 10", "run 11"), "in_progress")
legacy_runs = [manual_retry, legacy_retry, legacy_manual, legacy_main]
assert exercise_step("supersede", debian, legacy_runs, {}, run_id=20) == (0, "", ["cancel 10", "cancel 25"])
assert exercise_step("supersede", ubuntu, legacy_runs, {}, run_id=20) == (0, "", [])
print("ok: periodic schedule tracks commit coverage and supersedes full-run retries per lease image")

# A nested check runs only on Intel runners outside Hyper-V. Reschedule retries
# each check whose copies all skipped it, found by the CPU step's exact name.
nested_steps = periodic_jobs["nested"]["steps"]
cpu_step = select_step(periodic_jobs["nested"], id="cpu")
cpu_name = cpu_step["name"]
assert sum(step.get("name") == cpu_name for step in steps(workflow)) == 1
assert f'.name == "{cpu_name}" and .conclusion == "success"' in runs(periodic_jobs["reschedule"]["steps"])
cpu_script = cpu_step["run"]
assert cpu_script.count("/proc/cpuinfo") == 2

release_cpu_script = hosted_cpu["run"]
assert release_cpu_script.count("/proc/cpuinfo") == 2

def exercise_cpu(vendor, model, hypervisor, script=cpu_script):
    with tempfile.TemporaryDirectory(dir="/tmp") as directory:
        cpuinfo, output, summary = (Path(directory) / name for name in ("cpuinfo", "output", "summary"))
        cpuinfo.write_text(f"processor\t: 0\nvendor_id\t: {vendor}\nmodel name\t: {model}\n\n"
                           "processor\t: 1\nvendor_id\t: OtherVendor\nmodel name\t: Other\n")
        output.touch()
        summary.touch()
        # lscpu as on a runner: a missing hypervisor line on bare metal, field names translated
        # outside the C locale, or lscpu failing after part of its output.
        lscpu = Path(directory) / "bin" / "lscpu"
        lscpu.parent.mkdir()
        name = hypervisor.split(":")[-1]
        lines = f"Architecture:  x86_64\nModel name:    {model}\n"
        if name:
            lines += f"Hypervisor vendor:                       {name}\nVirtualization type:     full\n"
        script_text = f"printf '%s' '{lines}'\n"
        if hypervisor.startswith("de:"):
            german = lines.replace("Hypervisor vendor:", "Hypervisor-Anbieter:")
            script_text = f'[ "$LC_ALL" = C ] || {{ printf \'%s\' \'{german}\'; exit 0; }}\n' + script_text
        if hypervisor.startswith("fails:"):
            script_text += "exit 1\n"
        lscpu.write_text("#!/bin/sh\n" + script_text)
        lscpu.chmod(0o700)
        result = subprocess.run(["bash", "-euo", "pipefail", "-c", script.replace("/proc/cpuinfo", str(cpuinfo))],
                                cwd=root, capture_output=True, text=True,
                                env=dict(os.environ, CHECK_ID="p0-release-smoke", GITHUB_OUTPUT=str(output),
                                         GITHUB_STEP_SUMMARY=str(summary),
                                         PATH=f"{lscpu.parent}:{os.environ['PATH']}"))
        assert result.returncode == 0, result.stderr
        warnings = [line for line in result.stdout.splitlines() if line.startswith("::warning")]
        return output.read_text(), warnings, summary.read_text()

# The Periodic and the Release VM CPU steps share one table: vendor, model, hypervisor vendor and
# the skip title, or None where the check runs. Intel under Hyper-V skips on every CPU model; the
# CPU models formerly excluded run under KVM.
hyperv = "Rescheduled%2C nested VMs corrupt memory under Hyper-V"
amd = "Rescheduled%2C nested VMs are too slow on AMD"
cpu_table = [
    ("GenuineIntel", "Intel(R) Xeon(R) 6975P-C", "KVM", None),
    ("GenuineIntel", "INTEL(R) XEON(R) PLATINUM 8573C", "KVM", None),
    ("GenuineIntel", "Intel(R) Xeon(R) 6973P-C", "KVM", None),
    ("GenuineIntel", "Intel(R) Xeon(R) Platinum 8370C CPU @ 2.80GHz", "KVM", None),
    ("GenuineIntel", "Intel(R) Xeon(R) 6975P-C", "", None),
    ("GenuineIntel", "Intel(R) Xeon(R) 6975P-C", "fails:Microsoft", None),
    ("GenuineIntel", "Intel(R) Xeon(R) 6973P-C", "de:Microsoft", hyperv),
    ("GenuineIntel", "Intel(R) Xeon(R) 6973P-C", "Microsoft", hyperv),
    ("GenuineIntel", "INTEL(R) XEON(R) PLATINUM 8573C", "Microsoft", hyperv),
    ("GenuineIntel", "Intel(R) Xeon(R) Platinum 8370C CPU @ 2.80GHz", "Microsoft", hyperv),
    ("GenuineIntel", "Intel(R) Xeon(R) 6975P-C", "Microsoft", hyperv),
    ("AuthenticAMD", "AMD EPYC 7763 64-Core Processor", "Microsoft", amd),
    ("AuthenticAMD", "AMD EPYC 9V74 80-Core Processor", "KVM", amd),
]
for script in (cpu_script, release_cpu_script):
    for vendor, model, hypervisor, title in cpu_table:
        ran, warnings, summary = exercise_cpu(vendor, model, hypervisor, script)
        if title is None:
            assert (ran, warnings, summary) == ("run=true\n", [], ""), (model, hypervisor)
            continue
        assert ran == "run=false\n" and len(warnings) == 1, (model, hypervisor, warnings)
        assert warnings[0].startswith(f"::warning title={title}::"), (model, hypervisor, warnings)
        assert summary.startswith(f"### p0-release-smoke\nNot run on this {model} runner"), (model, summary)
        assert "rescheduled on another runner" in summary, summary
        if title == hyperv:
            assert "Hyper-V" in summary and "4 of 27" in summary and "AMD" not in summary, summary
        else:
            assert "Hyper-V" in summary and "AMD under KVM is unmeasured" in summary, summary

# A later Intel copy leaves the check to an earlier copy that already checked out the source.
copy_step = select_step(periodic_jobs["nested"], id="copy")
assert nested_steps.index(copy_step) == nested_steps.index(cpu_step) + 1
assert copy_step["if"] == cpu_condition
gated = nested_steps[nested_steps.index(copy_step) + 1:]
assert gated[0]["name"] == "Check out the source" and len(gated) == 7
assert all("steps.copy.outputs.run == 'true'" in step["if"] and "steps.cpu.outputs" not in step["if"] for step in gated)
assert periodic_jobs["nested"]["permissions"] == {"contents": "read", "actions": "read"}
copy_script = copy_step["run"]
fake_jobs = r"""
gh() {
  [ "$1 $2" = "api --paginate" ] && [ "$4" = "repos/owner/repo/actions/runs/10/attempts/2/jobs?per_page=100" ] || return 92
  printf '%s\n' "$JOBS"
}
"""

def copy_job(name, check, checkout=None):
    # A copy that skipped the check also skipped checkout; one that failed checkout skipped the check.
    checkout = checkout or ({"status": "completed", "conclusion": "success"} if check["status"] != "queued" else check)
    return {"name": name, "steps": [{"name": cpu_name, "status": "completed", "conclusion": "success"},
                                     {"name": "Check out the source", **checkout},
                                     {"name": "Run the check", **check}]}

started = {"status": "in_progress", "conclusion": None}
skipped = {"status": "completed", "conclusion": "skipped"}
queued = {"status": "queued", "conclusion": None}
failed = {"status": "completed", "conclusion": "failure"}

def exercise_copy(copy, jobs, check="p0:release"):
    with tempfile.TemporaryDirectory(dir="/tmp") as directory:
        output, summary = Path(directory) / "output", Path(directory) / "summary"
        output.touch()
        summary.touch()
        result = subprocess.run(["bash", "-euo", "pipefail", "-c", fake_jobs + copy_script], cwd=root,
                                capture_output=True, text=True,
                                env=dict(os.environ, JOBS=json.dumps([{"jobs": jobs}]), GH_REPO="owner/repo",
                                         RUN_ID="10", RUN_ATTEMPT="2", CHECK_ID=check, COPY=copy,
                                         GITHUB_OUTPUT=str(output), GITHUB_STEP_SUMMARY=str(summary)))
        assert result.returncode == 0, result.stderr
        return output.read_text(), summary.read_text()

others = [copy_job("p0:release #1", skipped, skipped), copy_job("p0:release-smoke #1", started),
          copy_job("p0:release #3", started), copy_job("p0:release #2", queued), copy_job("changes", started),
          # Failed checkout on Intel: this copy never started the check.
          copy_job("p0:release #1", skipped, failed),
          # Still preparing on Intel: the check has not started yet.
          copy_job("p0:release #2", queued, started)]
# A main run has no copies, and the first copy never waits for another.
assert exercise_copy("", [copy_job("p0:release #1", started)]) == ("run=true\n", "")
assert exercise_copy("1", [copy_job("p0:release #2", started)]) == ("run=true\n", "")
# Earlier copies on AMD, other checks, later copies and queued steps do not count.
assert exercise_copy("2", others) == ("run=true\n", "")
for check in (started, failed):
    ran, summary = exercise_copy("3", [*others, copy_job("p0:release #2", check)])
    assert ran == "run=false\n" and summary == "### p0:release\nNot run on this copy: p0:release #2 runs this check on Intel.\n"
# GitHub evaluates this job gate before running the dispatch step. Every new run may
# reschedule on its first execution, including a dispatched Intel retry.
assert periodic_jobs["reschedule"]["if"] == retry_guard
retry_step = select_step(periodic_jobs["reschedule"], name="Retry nested VM checks that landed on an excluded CPU")
reschedule_script = retry_step["run"]
fake_actions = r"""
gh() {
  case "$1" in
    api) [ -n "${API_EXIT:-}" ] && return "$API_EXIT"; printf '%s\n' "$JOBS" ;;
    workflow) printf '%s\n' "$*" >> "$TRACE" ;;
    *) return 92 ;;
  esac
}
"""

def nested_job(name, ran):
    return {"name": name, "steps": [{"name": cpu_name, "conclusion": "success"},
                                     {"name": "Run the check", "conclusion": "success" if ran else "skipped"}]}

def exercise_reschedule(jobs, api_exit="", shell=("bash", "-euo", "pipefail", "-c"), attempt="0", release_vm="false"):
    with tempfile.TemporaryDirectory(dir="/tmp") as directory:
        trace, summary = Path(directory) / "trace", Path(directory) / "summary"
        trace.touch()
        summary.touch()
        result = subprocess.run([*shell, fake_actions + reschedule_script], cwd=root,
                                env=dict(os.environ, JOBS=json.dumps([{"jobs": jobs}]), TRACE=str(trace), API_EXIT=api_exit,
                                         GH_REPO="owner/repo", RUN_ID="10", RUN_ATTEMPT="1", REF="master",
                                         ORIGIN="10", ATTEMPT=attempt, NESTED_ATTEMPTS="30", LEASE_IMAGE=debian,
                                         RELEASE_VM=release_vm, GITHUB_STEP_SUMMARY=str(summary)))
        return result.returncode, trace.read_text().splitlines(), summary.read_text()

# The selected real-Incus lane skipped on two excluded CPUs; p0:release ran on one copy.
code, dispatched, _ = exercise_reschedule([nested_job("p0:real-incus #1", False), nested_job("p0:real-incus #2", False),
                                           nested_job("p0:release #1", True), nested_job("p0:release #2", False)])
assert (code, dispatched) == (0, [f"workflow run periodic-e2e.yml --ref master -f checks=p0:real-incus -f origin=10 -f attempt=1 -f image={debian} -f release_vm=false"])
code, dispatched, _ = exercise_reschedule([nested_job("p0:real-incus #1", False)], attempt="1", release_vm="true")
assert (code, dispatched) == (0, [f"workflow run periodic-e2e.yml --ref master -f checks=p0:real-incus -f origin=10 -f attempt=2 -f image={debian} -f release_vm=true"])
code, dispatched, summary = exercise_reschedule([nested_job("p0:release #1", True)])
assert (code, dispatched) == (0, []) and summary == "Every nested VM check ran on a supported Intel runner.\n"
# A failed jobs read fails the step without dispatching, also under GitHub's default shell, which
# has no pipefail. The step itself selects bash, which adds pipefail.
assert retry_step["shell"] == "bash"
for shell in (("bash", "-e", "-c"), ("bash", "--noprofile", "--norc", "-eo", "pipefail", "-c")):
    code, dispatched, summary = exercise_reschedule([nested_job("p0:release #1", False)], api_exit="7", shell=shell)
    assert code != 0 and dispatched == [] and summary == "", (shell, code, dispatched, summary)
code, dispatched, _ = exercise_reschedule([nested_job("p0:release #1", False)], shell=("bash", "-e", "-c"))
assert (code, dispatched) == (0, [f"workflow run periodic-e2e.yml --ref master -f checks=p0:release -f origin=10 -f attempt=1 -f image={debian} -f release_vm=false"])
print("ok: nested VM checks skip AMD and Intel under Hyper-V and reschedule on other runners")

# Release VM: the same CPU gate, and a reschedule that keeps the request, commit and candidate inputs,
# refuses a moved branch and stops after NESTED_ATTEMPTS.
assert hosted_cpu["name"] == cpu_name
find_script = missed_step["run"]
release_actions = r"""
gh() {
  case "$*" in
    "api --paginate --slurp repos/owner/repo/actions/runs/10/attempts/1/jobs?per_page=100") printf '%s\n' "$JOBS" ;;
    "api repos/owner/repo/git/ref/heads/release/1.2.3-abc --jq .object.sha") printf '%s\n' "$HEAD" ;;
    "workflow run "*) printf '%s\n' "$*" >> "$TRACE" ;;
    *) return 92 ;;
  esac
}
"""

def release_reschedule(jobs, head="c" * 40, attempt="0"):
    with tempfile.TemporaryDirectory(dir="/tmp") as directory:
        trace, summary, output = (Path(directory) / name for name in ("trace", "summary", "output"))
        for path in (trace, summary, output):
            path.touch()
        env = dict(os.environ, JOBS=json.dumps([{"jobs": jobs}]), TRACE=str(trace), HEAD=head, GH_REPO="owner/repo",
                   RUN_ID="10", REF="release/1.2.3-abc", CANDIDATE_RUN="7", CANDIDATE_ATTEMPT="2", COMMIT="c" * 40,
                   VERSION="1.2.3", REQUEST="req", ATTEMPT=attempt, NESTED_ATTEMPTS="45",
                   GITHUB_STEP_SUMMARY=str(summary), GITHUB_OUTPUT=str(output))
        found = subprocess.run(["bash", "-euo", "pipefail", "-c", release_actions + find_script], cwd=root, env=env,
                               capture_output=True, text=True)
        assert found.returncode == 0, found.stderr
        checks = output.read_text().removeprefix("checks=").strip()
        if checks == "[]":
            return checks, None, [], summary.read_text()
        result = subprocess.run(["bash", "-euo", "pipefail", "-c", release_actions + dispatch_script], cwd=root,
                                env=dict(env, CHECKS=checks), capture_output=True, text=True)
        return checks, result.returncode, trace.read_text().splitlines(), result.stdout

def release_copy(name, ran):
    return {"name": name, "steps": [{"name": cpu_name, "conclusion": "success"},
                                     {"name": publication.HOSTED_RUN_STEP, "conclusion": "success" if ran else "skipped"}]}

missed = [release_copy("vm:p0-full #1", False), release_copy("vm:p0-full #2", False),
          release_copy("profile:amnezia #1", False), release_copy("profile:amnezia #2", True),
          {"name": "profile:github", "steps": [{"name": "Run exact collector selection", "conclusion": "success"}]}]
checks, code, dispatched, _ = release_reschedule(missed)
assert (checks, code) == ('["vm:p0-full"]', 0), (checks, code)
assert dispatched == ["workflow run release-vm.yml --ref release/1.2.3-abc -f candidate_run=7 -f candidate_attempt=2 "
                      f"-f commit={'c' * 40} -f version=1.2.3 -f checks=[] -f nested=[\"vm:p0-full\"] -f request=req -f attempt=1"]
assert release_reschedule(missed, head="d" * 40)[1:3] == (1, [])
_, code, dispatched, stdout = release_reschedule(missed, attempt="45")
assert (code, dispatched) == (1, []) and "No supported Intel runner in 45 attempts" in stdout
assert release_reschedule([release_copy("vm:p0-full #3", True)])[0] == "[]"
print("ok: release nested checks run on Intel copies and reschedule only at the candidate commit")

ubuntu_plan = p.plan(root, ubuntu)
core = p.declarations.load_core(root)
profile_inventory = a.profile_inventory(root)
profile_checks = [entry for profile in profile_inventory.values() for entry in profile.get("checks", [])]
declared_checks = {entry["id"]: entry for entry in [*core["checks"], *profile_checks]}
# A check is manual on an image outside its default images, and on every image when it is manual
# where it runs by default.
def for_image(entry, image):
    declaration = declared_checks.get(entry["id"], {})
    defaults = core["published_images"] if entry["id"].startswith("published:") else images
    manual = declaration.get("schedule") == "dispatch" or image not in declaration.get("images", defaults)
    return ({key: value for key, value in entry.items() if key != "manual"}
            | {"command": ["--image", image, *entry["command"][2:]]} | ({"manual": True} if manual else {}))
maintenance = "vm:p0-yard-maintenance"
# Runner checks with a VM tier on the other images keep their proof there in the nested job.
# Periodic runs the split checks of vm:p0-full under their P0 lane IDs.
for name in declared_checks["vm:p0-full"]["requires"]:
    declared_checks["p0:" + declared_checks[name]["command"][3]] = declared_checks[name]
by_image = {name for name, entry in declared_checks.items() if entry.get("tier_by_image")}
assert by_image >= {maintenance, "profile:android/gradle", "profile:telemetry/local", "profile:test-vms/memory-boundary",
                    "p0:release", "p0:nested-teardown", "periodic:disk-tmp-acceptance", "p0:real-incus",
                    "vm:staging-reliability", "profile:test-vms/broker-cold-upgrade",
                    "periodic:broker-storage-contract"}
for image in images:
    selected = json.loads(subprocess.check_output(planner + ["--image", image], cwd=root, text=True))
    assert {kind: {"include": [entry for entry in group["include"] if entry["id"] not in by_image]}
            for kind, group in selected.items()} == {
        kind: {"include": [for_image(entry, image) for entry in group["include"]
                           if entry["id"] not in by_image and (entry["tier"] != "runner" or image == ubuntu)]}
        for kind, group in ubuntu_plan.items()
    }
    for name in by_image & {entry["id"] for group in ubuntu_plan.values() for entry in group["include"]}:
        tier = declared_checks[name]["tier_by_image"].get(image, declared_checks[name]["tier"])
        kind = "nested" if tier == "vm" else "checks"
        entry = next(entry for group in ubuntu_plan.values() for entry in group["include"] if entry["id"] == name)
        assert [(group, item) for group, matrix in selected.items() for item in matrix["include"]
                if item["id"] == name] == [(kind, for_image(entry, image) | {"tier": tier})]
for group in default_plan.values():
    assert all(entry["command"][:2] == ["--image", debian]
               for entry in group["include"])

# The matrix CPU reaches the actual pool config, and a missing field leaves the default intact.
wrapper = (root / "dev/ci/periodic-e2e.sh").read_text()
pool_probes = "\n".join(re.search(rf"(?ms)^{name}\(\) \{{.*?^\}}", wrapper)[0]
                        for name in ("install_pool", "host_probes", "pool_probes", "check_probes")).replace("$HOME", "$FIXTURE_HOME")
pool_probes += dedent("""\

    probe() { :; }
    probe_after() { if [ "$2" = test-vms-service ]; then "$3" "${@:4}"; fi; }
    incus_root() { :; }
    incus_builds() { :; }
    sg() { :; }
    write_summary() { :; }
    check_probes profile:fixture/cpu bundle
    """)
for cpu in ("", "5"):
    with tempfile.TemporaryDirectory() as directory:
        fixture = Path(directory)
        yard = fixture / ".local/bin/yard"
        yard.parent.mkdir(parents=True)
        yard.write_text("#!/bin/sh\nexit 0\n")
        yard.chmod(0o700)
        subprocess.run(["bash", "-eu", "-c", pool_probes], check=True,
                       env=dict(os.environ, FIXTURE_HOME=directory, LOGS=directory,
                                RESULTS=str(fixture / "results"), SUBYARD_E2E_TIER="vm", SUBYARD_E2E_POOL_CPU=cpu))
        config = (fixture / ".config/subyard/config.env").read_text().splitlines()
        assert [line for line in config if line.startswith("E2E_VM_CPU=")] == ([f"E2E_VM_CPU={cpu}"] if cpu else [])

# Exercise both hosted check paths through the real probe and its log pipeline.
def write_proc_sample(proc, available, swap_free, avgs, totals, kills, swap_out, with_psi):
    proc.mkdir()
    (proc / "meminfo").write_text(
        f"MemTotal: 16777216 kB\nMemAvailable: {available} kB\nSwapTotal: 2048 kB\nSwapFree: {swap_free} kB\n")
    (proc / "vmstat").write_text(f"oom_kill {kills}\npswpout {swap_out}\n")
    if with_psi:
        pressure = proc / "pressure"
        pressure.mkdir()
        for index, resource in enumerate(("cpu", "memory", "io")):
            (pressure / resource).write_text("".join(
                f"{kind} avg10={avgs[i]:.2f} avg60=99.00 avg300=99.00 total={totals[i]}\n"
                for i, kind in enumerate(("some", "full"), 2 * index)))

with tempfile.TemporaryDirectory(dir="/tmp") as directory:
    wrapper = (root / "dev/ci/periodic-e2e.sh").read_text()
    wrapper = wrapper.replace("WORKSPACE=/srv/workspaces/Subyard/src", 'WORKSPACE="$RUNNER_TEMP"')
    wrapper = wrapper.replace('Path("/proc")', 'Path("proc")')
    wrapper = wrapper.replace("\nrequire_runner\n", "\nkeep_diagnostics() { :; }\nrequire_runner\n")
    wrapper, count = re.subn(r"(?ms)^check_probes\(\) \{.*?^\}",
                            dedent("""\
                                check_probes() {
                                  local name="check:$1"
                                  BUNDLE="$2"
                                  shift 2
                                  probe "$name" run_check "$@"
                                  passed "$name"
                                }"""), wrapper)
    assert count == 1
    # Synchronize fixture changes with complete samples. The first wait still uses the
    # real interval. Once the middle sample is taken, advance only when the pipe closes.
    wrapper = wrapper.replace("from select import select", dedent("""\
        from select import select as wait_for_stop
        from time import sleep

        def select(readers, writers, errors, interval):
            if Path("first-sampled").exists():
                Path("middle-sampled").touch()
                interval = None
            else:
                Path("first-sampled").touch()
                while not Path("middle-ready").exists():
                    assert Path.cwd().is_dir(), "sampler fixture directory lost"
                    sleep(0.01)
            return wait_for_stop(readers, writers, errors, interval)
        """))
    controller = """
import json, os, sys
from pathlib import Path
from time import sleep

assert not any(int(fd) > 2 and os.path.exists(f"/proc/self/fd/{fd}") for fd in os.listdir("/proc/self/fd"))
assert os.environ["SUBYARD_E2E_ROUTE_REGISTRY"].endswith("/.subyard/e2e/routes")
print(os.environ["SUBYARD_E2E_LEASE_IMAGE"])
Path("next-proc").symlink_to("middle", target_is_directory=True)
Path("next-proc").replace("proc")
Path("middle-ready").touch()
while not Path("middle-sampled").exists():
    assert Path.cwd().is_dir(), "controller fixture directory lost"
    sleep(0.01)
Path("next-proc").symlink_to("end", target_is_directory=True)
Path("next-proc").replace("proc")
if sys.argv[1] == "run":
    assert sys.argv[8:] == ["--exclude", "vm:fixture/split"], sys.argv
    runs = Path(sys.argv[3]) / "runs"
    runs.mkdir(parents=True)
    (runs / "fixture.json").write_text(json.dumps({
        "state": "finished", "capture_status": "recorded", "selected": [sys.argv[5]], "selected_status": "passed",
    }))
else:
    sys.exit(int(sys.argv[1]))
"""
    for image, status, collector in zip(images, (0, 0, 23), (False, True, False)):
        lane = Path(directory) / image
        (lane / "dev").mkdir(parents=True)
        bundle = lane / "bundle"
        bundle.touch()
        (lane / "dev/release-acceptance.py").write_text(controller)
        if collector:
            catalog = lane / a.CORE_VM_CATALOG
            catalog.parent.mkdir()
            catalog.write_text(json.dumps({"schema_version": 3, "checks": [
                {"id": "vm:fixture", "release": True, "requires": ["vm:fixture/split"]}]}))
        agent = lane / "dev/agent-e2e.sh"
        agent.write_text("#!/bin/sh\nexit 0\n")
        agent.chmod(0o700)
        with_psi = not status
        write_proc_sample(lane / "start", 4096, 1792, (2, 1, 6, 1, 3, 2), (1000, 300, 2000, 500, 3000, 750),
                          13, 210, with_psi)
        write_proc_sample(lane / "middle", 1024, 1024, (8, 3, 5, 4, 7, 3), (1010, 301, 2020, 515, 3050, 780),
                          14, 214, with_psi)
        write_proc_sample(lane / "end", 2048, 1536, (4, 2, 4, 2, 5, 2), (1040, 306, 2060, 520, 3070, 785),
                          16, 222, with_psi)
        (lane / "proc").symlink_to("start", target_is_directory=True)
        command = (["run_collector_selection", str(lane / "collector"), "vm:fixture"] if collector
                   else ["python3", "dev/release-acceptance.py", str(status)])
        result = subprocess.run(
            ["timeout", "-k", "1s", "8s", "bash", "-c", wrapper, "periodic-e2e.sh", "check", "fixture", str(bundle),
             "--image", image, *command],
            env=dict(os.environ, RUNNER_TEMP=str(lane), GITHUB_ACTIONS="true", RUNNER_ENVIRONMENT="github-hosted"),
            text=True, capture_output=True)
        evidence = (image, result.returncode, result.stdout, result.stderr)
        assert result.returncode == bool(status), evidence
        logs = lane / "hosted-logs"
        expected_status = f"fail({status})" if status else "pass"
        assert (logs / "results.tsv").read_text().split("\t")[:2] == ["check:fixture", expected_status], evidence
        summary = "Runner resource margin mem_total_kib=16777216 min_mem_available_kib=1024 max_swap_used_kib=1024"
        for key, peak, delta in zip(("cpu_some", "cpu_full", "memory_some", "memory_full", "io_some", "io_full"),
                                    ("8.00", "3.00", "6.00", "4.00", "7.00", "3.00"), (40, 6, 60, 20, 70, 35)):
            summary += f" max_psi_{key}_avg10_pct={peak if with_psi else 'n/a'}"
            summary += f" psi_{key}_total_us_delta={delta if with_psi else 'n/a'}"
        summary += " oom_kill_delta=3 pswpout_pages_delta=12"
        reports = [summary, f"::notice::{summary}"]
        assert [line for line in result.stdout.splitlines()
                if line.startswith(("Runner resource margin", "::notice::"))] == reports, evidence
        check_output = [image, "Native collector aggregate exit: 0"] if collector else [image]
        assert (logs / "check-fixture.log").read_text().splitlines() == check_output + reports, evidence
        assert (logs / "check.log").exists() != collector, evidence
# Standalone and hosted acceptance verdicts preserve setup and probe failures and require evidence.
standalone_source = (root / "dev/ci/periodic-e2e.sh").read_text().replace(
    "WORKSPACE=/srv/workspaces/Subyard/src", 'WORKSPACE="$RUNNER_TEMP"')
standalone_stubs = dedent("""
    facts() { :; }
    enable_kvm() { :; }
    prepare_host() { :; }
    prepare_packages() { :; }
    drop_docker() { :; }
    install_candidate() { :; }
    install_runtime() { :; }
    install_pool() { :; }
    prepare_runner_host() { :; }
    keep_diagnostics() { :; }
    lease_events() { printf '[]\\n'; }
    incus_builds() { :; }
    sudo() { :; }
    sample_runner_margin() { printf '\\n'; cat >/dev/null; }
    """)
standalone_failures = []
for case, stub, replacement, expected, message in (
    ("vm", "", "", 0, "check:fixture: pass"),
    ("runner", "", "", 0, "runner-host: pass"),
    ("os-release", "facts", "", 1, "facts: fail("),
    ("cpu-count", "facts", "nproc() { return 7; }", 1, "facts: fail(7)"),
    ("nested-kvm", "facts", dedent('''
        cat() { if [[ "${1:-}" == */parameters/nested ]]; then return 7; fi; command cat "$@"; }
        '''), 1, "facts: fail(7)"),
    ("kvm", "enable_kvm", "udevadm() { :; }; ls() { :; }", 1, "kvm-udev: fail("),
    ("vsock", "prepare_host", "sysctl() { return 1; }; free_disk() { :; }", 1, "prepare-host: fail("),
    ("package-path", "prepare_packages", dedent('''
        dirname() { printf '.\\n'; return 7; }
        bash() { :; }
        python3() { touch "$WORKSPACE/collector-ran"; return 8; }
        '''), 7, ""),
    ("candidate-owner", "install_candidate", 'id() { printf "fixture\\n"; return 7; }; tar() { :; }',
     1, "candidate: fail(7)"),
    ("candidate-group", "install_candidate", dedent('''
        id() { printf 'fixture\\n'; if [ "$1" = -gn ]; then return 7; fi; }
        tar() { :; }
        '''), 1, "candidate: fail(7)"),
    ("checksum", "", 'sha256sum() { return 7; }', 1, "check:fixture: fail(7)"),
    ("probe-status", "", dedent('''
        drop_docker() { return 7; }
        facts() { if [ -s "$RESULTS" ]; then sed -i 's/fail(7)/pass/' "$RESULTS"; fi; }
        '''), 1, "facts-after: pass"),
    ("missing-results", "", dedent('''
        facts() {
          if [ -s "$RESULTS" ]; then
            mv "$RESULTS" "$RESULTS.old"
            ln -s "$LOGS/missing/results.tsv" "$RESULTS"
          fi
        }
        '''), 1, "Incomplete periodic results"),
    ("partial-results", "", 'facts() { if [ -s "$RESULTS" ]; then : > "$RESULTS"; fi; }',
     1, "Incomplete periodic results"),
    ("skipped-prerequisite", "", dedent('''
        grep() {
          if [[ "$2" == '^test-vms-service'* ]]; then return 2; fi
          command grep "$@"
        }
        # Keep the table complete and all-pass so only the saved probe status can fail the job.
        facts() { if [ -s "$RESULTS" ]; then sed -i 's/skip (needs test-vms-service)/pass/' "$RESULTS"; fi; }
        '''), 1, "facts-after: pass"),
    ("wrong-probe", "", 'facts() { if [ -s "$RESULTS" ]; then sed -i "s/^check:fixture/candidate/" "$RESULTS"; fi; }',
     1, "Incomplete periodic results"),
    ("nul-results", "", dedent(r'''
        facts() { if [ -s "$RESULTS" ]; then sed -i 's/^check:fixture/check:\x00fixture/' "$RESULTS"; fi; }
        '''), 1, "Periodic results contain a NUL byte"),
    ("wrong-tier", "", 'facts() { if [ -s "$RESULTS" ]; then sed -i "s/^runner-host/test-vms-service/" "$RESULTS"; fi; }',
     1, "Incomplete periodic results"),
    ("wrong-status", "", dedent('''
        facts() { if [ -s "$RESULTS" ]; then sed -i '/^check:fixture/s/pass/skip (needs test-vms-service)/' "$RESULTS"; fi; }
        '''), 1, "skip (needs test-vms-service)"),
    ("log-dir", "", 'install() { return 73; }', 73, ""),
    ("diagnostics-workspace", "", 'cd() { return 76; }', 76, ""),
    ("diagnostics-log-dir", "keep_diagnostics", dedent('''
        install() {
          if [ "${made_logs:-}" ]; then return 73; fi
          made_logs=1
          command install "$@"
        }
        timeout() { :; }
        '''), 73, ""),
    ("catalog", "", dedent('''
        python3() {
          case "$3" in
            prepare) return 0 ;;
            hosted-tier) printf 'vm\\n' ;;
            run) touch "$WORKSPACE/collector-ran" ;;
            *) return 64 ;;
          esac
        }
        jq() { if [ "$1" = -r ]; then return 7; fi; }
        '''), 1, "check:vm:p0-full: fail(7)"),
):
    with tempfile.TemporaryDirectory(dir="/tmp") as directory:
        lane = Path(directory)
        bundle = lane / "bundle"
        bundle.touch()
        stubs = standalone_stubs.replace(f"{stub}() {{ :; }}\n", "") if stub else standalone_stubs
        script = standalone_source.replace("\nrequire_runner\n", stubs + replacement + "\nrequire_runner\n")
        for path in ("/etc/os-release", "/dev/kvm", "/dev/vsock", "/dev/vhost-vsock"):
            script = script.replace(path, str(lane / Path(path).name))
        if case != "os-release":
            (lane / "os-release").write_text("PRETTY_NAME=fixture\n")
        if case == "nested-kvm":
            nested = lane / "kvm_intel/parameters/nested"
            nested.parent.mkdir(parents=True)
            nested.write_text("1\n")
            script = script.replace("/sys/module/", f"{lane}/")
        if case in ("candidate-owner", "candidate-group"):
            manifest = lane / ".subyard-acceptance/candidate.json"
            manifest.parent.mkdir()
            manifest.write_text('{"version": "1.0.0"}\n')
        if case == "log-dir":
            (lane / "hosted-logs").mkdir()
        if case == "catalog":
            catalog = lane / "dev/e2e/release-vm-checks.json"
            catalog.parent.mkdir(parents=True)
            catalog.write_text("{}\n")
        if case in ("catalog", "package-path"):
            args = ["acceptance", "vm:p0-full", str(lane / "prepared"), str(lane / "output"), "1.0.0"]
        elif case.startswith("diagnostics-"):
            (lane / "dev").mkdir()
            (lane / "dev/agent-e2e.sh").touch()
            (lane / "broker-state.sh").touch()
            args = ["diagnostics"]
        else:
            args = ["check", "fixture", str(bundle), "--image", debian, "touch", str(lane / "controller-ran")]
        result = subprocess.run(["bash", "-c", script, "periodic-e2e.sh", *args], cwd=lane,
                                env=dict(os.environ, RUNNER_TEMP=directory, GITHUB_ACTIONS="true",
                                         RUNNER_ENVIRONMENT="github-hosted", GITHUB_STEP_SUMMARY=str(lane / "summary"),
                                         SUBYARD_E2E_POOL_CPU="", SUBYARD_E2E_TIER="runner" if case in ("runner", "wrong-tier") else "vm"),
                                text=True, capture_output=True, timeout=10)
        expects_facts = args[0] != "diagnostics" and case not in ("log-dir", "package-path")
        if (result.returncode != expected or message not in result.stdout + result.stderr
                or ("facts-after:" in result.stdout) != expects_facts
                or (lane / "collector-ran").exists()
                or (case in ("log-dir", "checksum", "skipped-prerequisite") and (lane / "controller-ran").exists())):
            standalone_failures.append((case, result.returncode, result.stdout, result.stderr))
        if case == "missing-results":
            assert not (lane / "hosted-logs/results.tsv").exists()
        if case == "nul-results":
            assert b"check:\x00fixture\tpass\t" in (lane / "hosted-logs/results.tsv").read_bytes()
        if case in ("probe-status", "skipped-prerequisite"):
            assert all(row.split("\t")[1] == "pass" for row in (lane / "hosted-logs/results.tsv").read_text().splitlines())

# A batch runs every check after a failing, hanging or slot-leaking one and records each separately.
batch_source = (root / "dev/ci/periodic-e2e.sh").read_text()
batch_limits = {name: int(value) for name, value in re.findall(
    r"(?m)^(BATCH_SECONDS|KILL_GRACE_SECONDS|DIAGNOSTICS_SECONDS|SLOT_WAIT_SECONDS|SLOT_POLL_SECONDS|READ_SECONDS|BROKER_STATE_SECONDS)=([0-9]+)$",
    batch_source)}
assert len(batch_limits) == 7, batch_limits
# A failed check's diagnostics fit their reserve: two inline event reads, then the snapshot,
# whose reads run at once. The snapshot step bounds the same reads and keeps time for the export.
snapshot = max(batch_limits["READ_SECONDS"], batch_limits["BROKER_STATE_SECONDS"]) + 5
assert 2 * (batch_limits["READ_SECONDS"] + 5) + snapshot <= batch_limits["DIAGNOSTICS_SECONDS"], batch_limits
for job in ("pool", "check", "nested"):
    step = select_step(periodic_jobs[job], name=snapshot_name)
    bound = re.search(r"(?m)^timeout -k 5s ([0-9]+)s bash dev/ci/periodic-e2e.sh diagnostics \|\| true$", step["run"])
    assert bound and snapshot + 10 <= int(bound[1]), step
    assert int(bound[1]) + 5 + 30 <= step["timeout-minutes"] * 60, step
# The batch deadline leaves the step time to write the summary after the last lifecycle.
assert batch_limits["BATCH_SECONDS"] + 600 <= activation_run["timeout-minutes"] * 60
assert batch_limits["KILL_GRACE_SECONDS"] == 600  # The launch builder's --kill-after.

def batch_wrapper(stubs="", **limits):
    text = batch_source.replace("WORKSPACE=/srv/workspaces/Subyard/src", 'WORKSPACE="$RUNNER_TEMP"')
    for name, value in limits.items():
        text, count = re.subn(rf"(?m)^{name}=[0-9]+$", f"{name}={value}", text)
        assert count == 1, name
    return text.replace("\nrequire_runner\n", dedent("""
        facts() { :; }
        host_probes() { : > "$RESULTS"; }
        pool_probes() { probe test-vms-service true; }
        """) + stubs + "\nrequire_runner\n")

def run_batch(lane, wrapper, members, path=None):
    bundle = lane / "bundle"
    bundle.touch()
    checks = json.dumps([{"id": name, "timeout_seconds": seconds, "command": command}
                         for name, seconds, command in members])
    env = dict(os.environ, RUNNER_TEMP=str(lane), GITHUB_ACTIONS="true", RUNNER_ENVIRONMENT="github-hosted")
    if path:
        env["PATH"] = f"{path}:{env['PATH']}"
    started = time.monotonic()
    result = subprocess.run(["timeout", "-k", "1s", "60s", "bash", "-c", wrapper, "periodic-e2e.sh", "batch",
                             "batch:system-container/1", str(bundle), checks],
                            env=env, text=True, capture_output=True)
    logs = lane / "hosted-logs"
    rows = [line.split("\t")[:2] for line in (logs / "results.tsv").read_text().splitlines()]
    return result, rows, logs, time.monotonic() - started

import time
for case, stub, message in (
    ("batch count", dedent("""
        jq() {
          command jq "$@" || return
          if [ "$1" = length ]; then return 7; fi
        }
        """), "could not count batch checks"),
    ("batch workspace", "cd() { return 76; }", "could not enter managed workspace"),
):
    with tempfile.TemporaryDirectory(dir="/tmp") as directory:
        lane = Path(directory)
        wrapper = batch_wrapper(stub + '\nslot_clean() { :; }\nrun_check() { "$@"; }\n')
        members = [(f"periodic:{name}", 60, ["--image", debian, "touch", str(lane / name)]) for name in ("a", "b")]
        result, rows, _, _ = run_batch(lane, wrapper, members)
        if result.returncode != 1 or message not in result.stdout:
            standalone_failures.append((case, result.returncode, result.stdout, result.stderr))
        if case == "batch workspace":
            skips = [[f"check:{name}", "skip (needs managed-workspace)"] for name, *_ in members]
            started = [name for name, _, command in members if Path(command[-1]).exists()]
            assert all(row in rows for row in skips) and not started, (rows, started)
assert not standalone_failures, standalone_failures

with tempfile.TemporaryDirectory(dir="/tmp") as directory:
    lane = Path(directory)
    wrapper = batch_wrapper(dedent("""
        slot_clean() { [ ! -e "$WORKSPACE/occupied" ]; }
        keep_diagnostics() { touch "$LOGS/${DIAGNOSTICS_PREFIX}service-events.json"; }
        """))
    result, rows, logs, _ = run_batch(lane, wrapper, [
        ("periodic:a", 60, ["--image", debian, "bash", "-c", 'echo "ran a on $SUBYARD_E2E_LEASE_IMAGE"']),
        ("periodic:b", 60, ["--image", debian, "bash", "-c", "exit 3"]),
        ("periodic:c", 60, ["--image", ubuntu, "timeout", "-k", "1s", "1s", "sleep", "30"]),
        ("periodic:d", 99999, ["--image", debian, "bash", "-c", "echo never"]),
        ("periodic:e", 60, ["--image", debian, "bash", "-c", "touch occupied"]),
        ("periodic:f", 60, ["--image", debian, "bash", "-c", "echo never"]),
    ])
    evidence = (result.returncode, result.stdout, result.stderr)
    assert result.returncode == 1, evidence
    assert rows == [
        ["test-vms-service", "pass"],
        ["check:periodic:a", "pass"], ["clean:periodic:a", "pass"],
        ["check:periodic:b", "fail(3)"], ["clean:periodic:b", "pass"],
        ["check:periodic:c", "fail(124)"], ["clean:periodic:c", "pass"],
        ["check:periodic:d", "fail(not run: batch time)"],
        ["check:periodic:e", "pass"], ["clean:periodic:e", "fail(1)"],
        ["check:periodic:f", "skip (needs clean:periodic:e)"], ["clean:periodic:f", "skip (needs clean:periodic:e)"],
        ["facts-after", "pass"],
    ], evidence
    assert "ran a on debian-13" in (logs / "check-periodic-a.log").read_text()
    assert not (logs / "check.log").exists()
    assert sorted(path.name for path in logs.glob("*service-events.json")) == [
        "periodic-b-service-events.json", "periodic-c-service-events.json"]
    assert "::error title=check:periodic:d::not run" in result.stdout, evidence
    refused = subprocess.run(["bash", "-c", wrapper, "periodic-e2e.sh", "batch", "batch:x/1", str(lane / "bundle"),
                              json.dumps([{"id": "periodic:a", "timeout_seconds": 60, "command": []}])],
                             env=dict(os.environ, RUNNER_TEMP=str(lane), GITHUB_ACTIONS="true",
                                      RUNNER_ENVIRONMENT="github-hosted"), text=True, capture_output=True)
    assert refused.returncode == 2 and "usage: periodic-e2e.sh batch" in refused.stderr, refused.stderr

# The real slot check and event reads against a fake broker client and Incus: the slot must be
# available as well as empty, every read is bounded, and each check keeps only its own lease events.
FAKE_AGENT = r"""#!/bin/bash
cd "$(dirname "$0")/.."
case " $* " in
  *" --status "*)
    [ ! -e slow-status ] || sleep "$(cat slow-status)"
    state="$(cat state)"
    if [ -s recover ]; then
      left="$(cat recover)"
      if [ "$left" -gt 0 ]; then echo "$((left - 1))" > recover; else state=available; echo available > state; fi
    fi
    jq -cn --arg state "$state" '{pool: {slots: [{slot_id: "slot-001", state: $state}]}}' ;;
  *" --logs "*)
    [ ! -e stall ] || exec sleep 60
    if [ -s logs-fail ]; then
      echo "$(($(cat logs-fail) - 1))" > logs-fail
      [ "$(cat logs-fail)" -lt 0 ] || { echo 'test environment unavailable' >&2; exit 2; }
    fi
    [ -s events.json ] || { echo 'no controller lease history' >&2; exit 2; }
    cat events.json ;;
  *) exit 64 ;;
esac
"""
FAKE_SUDO = r"""#!/bin/bash
[ ! -e "$RUNNER_TEMP/stall" ] || exec sleep 60
echo '[]'
"""
def broker_lane(directory, state="available"):
    lane = Path(directory)
    (lane / "dev").mkdir()
    agent = lane / "dev/agent-e2e.sh"
    agent.write_text(FAKE_AGENT)
    agent.chmod(0o700)
    bin_dir = lane / "bin"
    bin_dir.mkdir()
    (bin_dir / "sudo").write_text(FAKE_SUDO)
    (bin_dir / "sudo").chmod(0o700)
    (lane / "state").write_text(state + "\n")
    return lane, bin_dir

def lease_event(sequence):
    return f'{{\\"sequence\\": {sequence}, \\"kind\\": \\"lease.granted\\"}}'

fast = {"READ_SECONDS": 1, "SLOT_POLL_SECONDS": 0, "KILL_GRACE_SECONDS": 0, "DIAGNOSTICS_SECONDS": 0}
with tempfile.TemporaryDirectory(dir="/tmp") as directory:
    lane, bin_dir = broker_lane(directory)
    # b fails after its own lease and leaves a quarantined slot that recovers on the third status read.
    result, rows, logs, _ = run_batch(lane, batch_wrapper(**fast, SLOT_WAIT_SECONDS=20), [
        ("periodic:a", 60, ["--image", debian, "bash", "-c", f'echo "[{lease_event(1)},{lease_event(2)}]" > events.json']),
        ("periodic:b", 60, ["--image", debian, "bash", "-c",
                            f'echo "[{lease_event(1)},{lease_event(2)},{lease_event(3)}]" > events.json; '
                            'echo quarantined > state; echo 2 > recover; exit 1']),
        ("periodic:c", 60, ["--image", debian, "bash", "-c", "test \"$(cat state)\" = available"]),
    ], bin_dir)
    evidence = (result.returncode, result.stdout, result.stderr)
    assert rows == [["test-vms-service", "pass"],
                    ["check:periodic:a", "pass"], ["clean:periodic:a", "pass"],
                    ["check:periodic:b", "fail(1)"], ["clean:periodic:b", "pass"],
                    ["check:periodic:c", "pass"], ["clean:periodic:c", "pass"],
                    ["facts-after", "pass"]], evidence
    assert json.loads((logs / "periodic-b-service-events.json").read_text()) == [
        {"sequence": 3, "kind": "lease.granted"}], evidence
    assert (logs / "periodic-b-events-scope.txt").read_text() == "Lease events after broker sequence 2\n"
    assert '{"sequence":3,"kind":"lease.granted"}' in (logs / "check-periodic-b.log").read_text()
    assert '"sequence":1' not in (logs / "check-periodic-b.log").read_text()
with tempfile.TemporaryDirectory(dir="/tmp") as directory:
    # An empty project in a slot that stays quarantined is not clean.
    lane, bin_dir = broker_lane(directory, "quarantined")
    result, rows, _, elapsed = run_batch(lane, batch_wrapper(**fast, SLOT_WAIT_SECONDS=2), [
        ("periodic:a", 60, ["--image", debian, "true"]), ("periodic:b", 60, ["--image", debian, "true"])], bin_dir)
    assert result.returncode == 1 and rows[1:4] == [
        ["check:periodic:a", "pass"], ["clean:periodic:a", "fail(1)"],
        ["check:periodic:b", "skip (needs clean:periodic:a)"]], (rows, result.stderr)
    assert "slot 1 is not available with an empty project" in result.stdout
with tempfile.TemporaryDirectory(dir="/tmp") as directory:
    # A stalled Incus read ends at its bound, so the wait still ends on time and the summary is written.
    lane, bin_dir = broker_lane(directory)
    (lane / "stall").touch()
    result, rows, _, elapsed = run_batch(lane, batch_wrapper(**fast, SLOT_WAIT_SECONDS=2), [
        ("periodic:a", 60, ["--image", debian, "true"]), ("periodic:b", 60, ["--image", debian, "true"])], bin_dir)
    assert result.returncode == 1 and rows[2] == ["clean:periodic:a", "fail(1)"] and rows[-1] == ["facts-after", "pass"]
    assert elapsed < 20, elapsed
    assert "| clean:periodic:a | fail(1) |" in result.stdout
with tempfile.TemporaryDirectory(dir="/tmp") as directory:
    # Near the deadline a check starts only if its run, grace, diagnostics and slot wait all fit.
    lane, bin_dir = broker_lane(directory)
    result, rows, _, elapsed = run_batch(lane, batch_wrapper(**fast, BATCH_SECONDS=7, SLOT_WAIT_SECONDS=3), [
        ("periodic:a", 2, ["--image", debian, "sleep", "3"]),
        ("periodic:b", 2, ["--image", debian, "true"])], bin_dir)
    assert result.returncode == 1 and rows == [
        ["test-vms-service", "pass"], ["check:periodic:a", "pass"], ["clean:periodic:a", "pass"],
        ["check:periodic:b", "fail(not run: batch time)"], ["facts-after", "pass"]], (rows, result.stderr)
    assert elapsed < 7, elapsed
with tempfile.TemporaryDirectory(dir="/tmp") as directory:
    # A clean slot seen only after the wait's deadline does not count.
    lane, bin_dir = broker_lane(directory)
    result, rows, _, _ = run_batch(lane, batch_wrapper(**fast | {"READ_SECONDS": 10}, SLOT_WAIT_SECONDS=1), [
        ("periodic:a", 60, ["--image", debian, "bash", "-c", "echo 2 > slow-status"]),
        ("periodic:b", 60, ["--image", debian, "true"])], bin_dir)
    assert rows[1:4] == [["check:periodic:a", "pass"], ["clean:periodic:a", "fail(1)"],
                         ["check:periodic:b", "skip (needs clean:periodic:a)"]], (rows, result.stderr)
with tempfile.TemporaryDirectory(dir="/tmp") as directory:
    # An unread baseline is not an empty history: b's failure leaves its lease events out, not a's.
    lane, bin_dir = broker_lane(directory)
    result, rows, logs, _ = run_batch(lane, batch_wrapper(**fast, SLOT_WAIT_SECONDS=5), [
        ("periodic:a", 60, ["--image", debian, "bash", "-c",
                            f'echo "[{lease_event(1)},{lease_event(12)}]" > events.json; echo 1 > logs-fail']),
        ("periodic:b", 60, ["--image", debian, "bash", "-c", "exit 1"]),
    ], bin_dir)
    assert rows[3] == ["check:periodic:b", "fail(1)"], (rows, result.stderr)
    unscoped = "Lease events omitted: the broker sequence before this check could not be read\n"
    assert (logs / "periodic-b-events-scope.txt").read_text() == unscoped
    assert not list(logs.glob("periodic-b-*-events.json")), sorted(logs.iterdir())
    assert unscoped in (logs / "check-periodic-b.log").read_text()
    assert '"sequence"' not in (logs / "check-periodic-b.log").read_text()
with tempfile.TemporaryDirectory(dir="/tmp") as directory:
    # The diagnostics step reads both event routes and the broker state at once, each bounded.
    lane, bin_dir = broker_lane(directory)
    (lane / "stall").touch()
    (lane / "broker-state.sh").write_text("true\n")
    env = dict(os.environ, RUNNER_TEMP=str(lane), GITHUB_ACTIONS="true", RUNNER_ENVIRONMENT="github-hosted",
               PATH=f"{bin_dir}:{os.environ['PATH']}")
    started = time.monotonic()
    result = subprocess.run(["bash", "-c", batch_wrapper(READ_SECONDS=2, BROKER_STATE_SECONDS=2),
                             "periodic-e2e.sh", "diagnostics"], env=env, text=True, capture_output=True, timeout=30)
    elapsed = time.monotonic() - started
    assert result.returncode == 0 and elapsed < 5, (elapsed, result.stderr)
    assert sorted(path.name for path in (lane / "hosted-logs").iterdir()) == [
        "broker-state.log", "drained-incidents.log", "events-scope.txt", "service-events.json", "yard-events.json"]
with tempfile.TemporaryDirectory(dir="/tmp") as directory:
    # An interrupted batch names its started check in running.tsv, and the export keeps its log.
    lane, bin_dir = broker_lane(directory)
    (lane / "bundle").touch()
    members = json.dumps([{"id": name, "timeout_seconds": 60, "command": ["--image", debian, *command]}
                          for name, command in (("periodic:a", ["true"]),
                                                ("periodic:b", ["bash", "-c", "echo started b; exec sleep 60"]))])
    env = dict(os.environ, RUNNER_TEMP=str(lane), GITHUB_ACTIONS="true", RUNNER_ENVIRONMENT="github-hosted",
               PATH=f"{bin_dir}:{os.environ['PATH']}")
    process = subprocess.Popen(["bash", "-c", batch_wrapper(**fast, SLOT_WAIT_SECONDS=5), "periodic-e2e.sh", "batch",
                                "batch:system-container/1", str(lane / "bundle"), members],
                               env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, start_new_session=True)
    logs = lane / "hosted-logs"
    try:
        for _ in range(200):
            if "started b" in ((logs / "check-periodic-b.log").read_text()
                               if (logs / "check-periodic-b.log").exists() else ""):
                break
            time.sleep(0.05)
        else:
            raise AssertionError("periodic:b did not start")
    finally:
        os.killpg(process.pid, 9)
        process.wait()
    rows = [line.split("\t")[:2] for line in (logs / "results.tsv").read_text().splitlines()]
    assert rows == [["test-vms-service", "pass"], ["check:periodic:a", "pass"], ["clean:periodic:a", "pass"]], rows
    assert (logs / "running.tsv").read_text() == "check:periodic:b\trunning\t0\n"
    (logs / "periodic-b-events-scope.txt").write_text("Lease events omitted\n")
    export_module = module("interrupted_export", "dev/ci/release-vm.py")
    with contextlib.redirect_stdout(io.StringIO()) as printed:
        export_module.diagnostic_snapshot(lane / "absent", lane / "export", "batch:system-container/1", "cancelled", logs)
    assert "started b" in (lane / "export/runner/check-periodic-b.log").read_text()
    assert (lane / "export/runner/running.tsv").read_text() == "check:periodic:b\trunning\t0\n"
    assert (lane / "export/runner/periodic-b-events-scope.txt").read_text() == "Lease events omitted\n"
with tempfile.TemporaryDirectory(dir="/tmp") as directory:
    # The result table is only appended, so a failed check's row stays in the same file.
    lane, bin_dir = broker_lane(directory)
    result, rows, logs, _ = run_batch(lane, batch_wrapper(**fast, SLOT_WAIT_SECONDS=5), [
        ("periodic:a", 60, ["--image", debian, "bash", "-c", "stat -c %i hosted-logs/results.tsv > inode; exit 3"]),
        ("periodic:b", 60, ["--image", debian, "true"])], bin_dir)
    assert result.returncode == 1 and rows == [
        ["test-vms-service", "pass"], ["check:periodic:a", "fail(3)"], ["clean:periodic:a", "pass"],
        ["check:periodic:b", "pass"], ["clean:periodic:b", "pass"], ["facts-after", "pass"]], (rows, result.stderr)
    assert (lane / "inode").read_text().strip() == str((logs / "results.tsv").stat().st_ino)
with tempfile.TemporaryDirectory(dir="/tmp") as directory:
    # Every check passes, but a running marker that cannot be written fails the batch.
    lane, bin_dir = broker_lane(directory)
    (lane / "hosted-logs/running.tsv").mkdir(parents=True)
    result, rows, _, _ = run_batch(lane, batch_wrapper(**fast, SLOT_WAIT_SECONDS=5), [
        ("periodic:a", 60, ["--image", debian, "true"]), ("periodic:b", 60, ["--image", debian, "true"])], bin_dir)
    evidence = (result.returncode, rows, result.stdout, result.stderr)
    assert result.returncode == 1 and all(row[1] == "pass" for row in rows), evidence
    assert "Batch verdict: fail, 2 of 2 checks passed" in result.stdout, evidence
    assert "periodic:a: running marker not written" in result.stdout, evidence
with tempfile.TemporaryDirectory(dir="/tmp") as directory:
    # The real pool probes: a pool that fails to install skips every check and fails the batch.
    lane = Path(directory)
    stub = "pool_probes() { probe test-vms-service true; }\n"
    wrapper = batch_wrapper("""
        host_probes() { : > "$RESULTS"; probe candidate true; }
        install_runtime() { :; }
        install_pool() { false; :; }
        """)
    assert wrapper.count(stub) == 1
    result, rows, _, _ = run_batch(lane, wrapper.replace(stub, ""), [
        ("periodic:a", 60, ["--image", debian, "true"]), ("periodic:b", 60, ["--image", debian, "true"])])
    evidence = (result.returncode, rows, result.stdout, result.stderr)
    assert result.returncode == 1 and rows == [
        ["candidate", "pass"], ["candidate-runtime", "pass"], ["test-vms-service", "fail(1)"],
        ["check:periodic:a", "skip (needs test-vms-service)"], ["clean:periodic:a", "skip (needs test-vms-service)"],
        ["check:periodic:b", "skip (needs test-vms-service)"], ["clean:periodic:b", "skip (needs test-vms-service)"],
        ["facts-after", "pass"]], evidence
    assert "Batch verdict: fail, 0 of 2 checks passed" in result.stdout, evidence
    assert "::error title=batch:system-container/1::pool setup failed" in result.stdout, evidence
with tempfile.TemporaryDirectory(dir="/tmp") as directory:
    # The verdict is kept in memory: a passing check whose row cannot be written fails the batch,
    # although the table then holds no failure.
    lane = Path(directory)
    wrapper = batch_wrapper("""
        slot_clean() { chmod u+w "$RESULTS"; }
        """)
    result, rows, logs, _ = run_batch(lane, wrapper, [
        ("periodic:a", 60, ["--image", debian, "bash", "-c", "chmod a-w hosted-logs/results.tsv"]),
        ("periodic:b", 60, ["--image", debian, "true"])])
    evidence = (result.returncode, rows, result.stdout, result.stderr)
    assert result.returncode == 1 and not any("fail(" in row[1] for row in rows), evidence
    assert ["check:periodic:b", "pass"] in rows and "check:periodic:a" not in (row[0] for row in rows), evidence
    assert "Batch verdict: fail, 1 of 2 checks passed" in result.stdout, evidence
    assert "periodic:a: failed, or its result row was not written" in result.stdout, evidence
with tempfile.TemporaryDirectory(dir="/tmp") as directory:
    # The export skips a line cut short by a failed write and keeps the other logs.
    logs = Path(directory) / "logs"
    logs.mkdir()
    (logs / "results.tsv").write_text("check:periodic:a\tpass\t1\ncheck:periodic:b\n")
    (logs / "running.tsv").write_text("check:periodic:c")
    for name in ("a", "b", "c"):
        (logs / f"check-periodic-{name}.log").write_text(f"log of {name}\n")
    with contextlib.redirect_stdout(io.StringIO()):
        module("malformed_export", "dev/ci/release-vm.py").diagnostic_snapshot(
            Path(directory) / "absent", Path(directory) / "export", "batch:system-container/1", "failure", logs)
    for name in ("a", "b", "c"):
        assert (Path(directory) / f"export/runner/check-periodic-{name}.log").read_text() == f"log of {name}\n"
with tempfile.TemporaryDirectory(dir="/tmp") as directory:
    # A member without an executable after its image is refused before anything runs.
    lane = Path(directory)
    (lane / "bundle").touch()
    env = dict(os.environ, RUNNER_TEMP=str(lane), GITHUB_ACTIONS="true", RUNNER_ENVIRONMENT="github-hosted")
    for command in (["--image", debian], ["--image", debian, ""], ["true"], ["--image", debian, "echo\nx"]):
        members = json.dumps([{"id": "periodic:a", "timeout_seconds": 60, "command": command},
                              {"id": "periodic:b", "timeout_seconds": 60, "command": ["--image", debian, "true"]}])
        refused = subprocess.run(["bash", "-c", batch_wrapper(), "periodic-e2e.sh", "batch", "batch:x/1",
                                  str(lane / "bundle"), members], env=env, text=True, capture_output=True, timeout=30)
        assert refused.returncode == 2 and "usage: periodic-e2e.sh batch" in refused.stderr, (command, refused)
        assert not (lane / "hosted-logs/results.tsv").exists(), command
with tempfile.TemporaryDirectory(dir="/tmp") as directory:
    # A failed runner probe fails the batch, while the checks it does not gate still run.
    lane = Path(directory)
    result, rows, _, _ = run_batch(lane, batch_wrapper("""
        host_probes() { : > "$RESULTS"; probe kvm-udev kvm_setup; }
        kvm_setup() { false; :; }
        slot_clean() { :; }
        """), [("periodic:a", 60, ["--image", debian, "true"]), ("periodic:b", 60, ["--image", debian, "true"])])
    evidence = (result.returncode, rows, result.stdout, result.stderr)
    assert result.returncode == 1 and rows[:2] == [["kvm-udev", "fail(1)"], ["test-vms-service", "pass"]], evidence
    assert ["check:periodic:a", "pass"] in rows and ["check:periodic:b", "pass"] in rows, evidence
    assert "Batch verdict: fail, 2 of 2 checks passed" in result.stdout, evidence
    assert "::error title=batch:system-container/1::runner setup failed" in result.stdout, evidence
with tempfile.TemporaryDirectory(dir="/tmp") as directory:
    # A batch job cancelled in its first slot wait still exports its table and its one check log first.
    logs = Path(directory) / "logs"
    logs.mkdir()
    (logs / "results.tsv").write_text("test-vms-service\tpass\t1\ncheck:periodic:a\tpass\t1\n")
    (logs / "running.tsv").write_text("")
    (logs / "check-periodic-a.log").write_bytes(b"a" * (3 << 20) + b"\nend of a\n")
    for index in range(9):
        (logs / f"aaa-{index}.json").write_bytes(b"y" * (2 << 20))
    with contextlib.redirect_stdout(io.StringIO()):
        module("first_wait_export", "dev/ci/release-vm.py").diagnostic_snapshot(
            Path(directory) / "absent", Path(directory) / "export", "batch:system-container/1", "cancelled", logs)
    exported = Path(directory) / "export/runner"
    assert (exported / "results.tsv").read_text() == (logs / "results.tsv").read_text()
    assert (exported / "check-periodic-a.log").read_bytes().endswith(b"\nend of a\n")
print("ok: a batch records every check and leaves the slot clean between them")
entries = {entry["id"]: entry["command"][2:] for group in default_plan.values() for entry in group["include"]}
plan = {kind: {"include": [entry | {"command": entries[entry["id"]]} for entry in group["include"]]}
        for kind, group in default_plan.items()}
commands = a.commands(root, "0.0.0", a.profile_inventory(root))
config_sync = {"id": "periodic:config-sync", "tier": "system-container",
               "command": ["timeout", "--signal=TERM", "--kill-after=600s", "45m",
                           "bash", "dev/e2e/config-sync-acceptance.sh", "--slot", "1"]}
assert plan["checks"]["include"].count(config_sync) == 1
# Collector commands wrap core VM checks, so also inspect their underlying catalog commands.
release_entries = [{"id": name, "command": command or []} for name, command in commands.items()]
release_entries += a.core_vm_catalog(root)
assert not any(entry["id"].split(":")[-1] == "config-sync" or
               any(Path(arg).name == "config-sync-acceptance.sh" for arg in entry["command"])
               for entry in release_entries), "config sync leaked into release acceptance"
apparmor_id = "vm:incus-apparmor-probe"
apparmor = [entry for group in plan.values() for entry in group["include"] if entry["id"] == apparmor_id]
assert apparmor == [{"id": apparmor_id, "tier": "vm", "needs": ["apparmor", "idmap-shift"],
    "tier_reason": a.TIER_REASONS["needs-apparmor"], "command": [
    "dev/agent-e2e.sh", "--slot", "1", "--vm-count", "1", "--vm", "1",
    "--purpose", "apparmor-probe", "--", "bash", "dev/e2e/incus-apparmor-probe.sh"]}]
assert apparmor[0] in plan["checks"]["include"]  # Containers need no Intel-only nested VM job.
assert apparmor_id not in commands  # Periodic-only; no new release acceptance gate.
# Periodic-only physical checks on one leased guest. A failure of any of them fails the run.
idmap = {"tier": "vm", "needs": ["idmap-shift"], "tier_reason": a.TIER_REASONS["needs-idmap-shift"]}
guest_vms = {}
for name, duration, guest_env, placement in (
    ("cleanup-acceptance", "60m", ["env",
        "SUBYARD_E2E_CLEANUP_CACHE_HELPER=config/profiles/subyard-dev/tests/e2e/cleanup-cache.sh"], idmap),
    ("disk-tmp-acceptance", "60m", [], {"tier": "vm", "needs": ["kvm"]}),
    ("sudo-terminal-ownership", "45m", [], idmap),
    ("zabbly-download-smoke", "15m", [], {"tier": "system-container"}),
):
    check_id = "periodic:" + name
    guest_vms[check_id] = {"id": check_id, **placement, "command": [
        "timeout", "--signal=TERM", "--kill-after=600s", duration,
        "dev/agent-e2e.sh", "--slot", "1", "--vm-count", "1", "--vm", "1",
        "--purpose", name, "--", *guest_env, "bash", f"dev/e2e/{name}.sh",
    ]}
    assert [entry for group in plan.values() for entry in group["include"]
            if entry["id"] == check_id] == [guest_vms[check_id]]
    # On Debian the /tmp policy check boots a VM inside the leased VM, so it runs only on Intel.
    group = "nested" if name == "disk-tmp-acceptance" else "checks"
    assert guest_vms[check_id] in plan[group]["include"]
# Controller-side checks that own their lease and reboot it.
controllers = {}
for name, duration, needs in (("yard-network-policy", "90m", ["host-network", "reboot"]),
                              ("proxy-address-boot", "60m", ["reboot"])):
    check_id = "periodic:" + name
    controllers[check_id] = {"id": check_id, "tier": "vm", "needs": needs, "command": [
        "timeout", "--signal=TERM", "--kill-after=600s", duration, "bash", f"dev/e2e/{name}.sh", "--slot", "1"]}
    assert plan["checks"]["include"].count(controllers[check_id]) == 1
assert not (set(guest_vms) | set(controllers)) & set(commands)
nm_checks = [entry for entry in plan["checks"]["include"] if entry["id"].startswith("periodic:nm-guard/")]
assert nm_checks == [{"id": f"periodic:nm-guard/{lane}", "tier": "vm", "needs": ["host-network", "reboot"],
                      "command": ["timeout", "--signal=TERM", "--kill-after=600s", "90m",
                                  "bash", "dev/e2e/nm-admin-uplink.sh", "--slot", "1",
                                  "--lane", lane]}
                     for lane in ("fresh", "upgrade")]
assert not {entry["id"] for entry in nm_checks} & set(commands)
container_pool = {"id": "periodic:container-pool", "tier": "system-container",
                  "command": ["bash", "dev/ci/container-pool.sh", "--slot", "1"]}
incus_group = {"id": "periodic:incus-group-reexec", "tier": "system-container", "manual": True,
               "command": ["timeout", "--signal=TERM", "--kill-after=600s", "30m",
                           "dev/agent-e2e.sh", "--slot", "1", "--vm-count", "1", "--vm", "1",
                           "--purpose", "incus-group-reexec", "--", "bash", "dev/e2e/incus-group-reexec.sh"]}
# The container proof is its own matrix job: a container defect cannot skip VM checks.
assert plan["checks"]["include"].count(container_pool) == 1
assert container_pool["id"] not in commands
assert plan["checks"]["include"].count(incus_group) == 1
assert incus_group["id"] not in commands
manual_nested = {"p0:real-incus", "periodic:yard-adoption", "periodic:broker-storage-contract",
                 "profile:test-vms/service-container", "profile:amnezia/published", "profile:amnezia/published-hop"}
manual_regular = {"p0:reboot-verify", "periodic:entity-naming-acceptance", "periodic:preview-acceptance",
                  "periodic:preview-acceptance/canonical", "periodic:preview-acceptance/codex-export",
                  "periodic:status-fast-acceptance", "periodic:producer-lifecycle", "periodic:integration-remote",
                  "periodic:operator-extras-upgrade", "profile:github/installed-worker"}
manual_runner = {entry["id"] for entry in profile_checks if entry["schedule"] == "dispatch" and entry["tier"] == "runner"}
manual_lanes = manual_regular | manual_nested
profile_dispatch = {entry["id"] for entry in profile_checks if entry["schedule"] == "dispatch"}
assert not (manual_lanes | manual_runner) & set(commands)
assert profile_dispatch == {name for name in manual_lanes | manual_runner if name.startswith("profile:")}
for kind, expected in (("checks", manual_regular), ("nested", manual_nested)):
    assert {entry["id"] for entry in plan[kind]["include"] if entry["id"] in manual_lanes
            and entry.get("manual") and entry["tier"] == "vm"} == expected
assert entries["p0:real-incus"] == [
    "timeout", "--signal=TERM", "--kill-after=600s", "90m",
    "bash", "dev/e2e/p0-acceptance.sh", "--lane", "real-incus", "--slot", "1",
]
assert entries["periodic:entity-naming-acceptance"] == [
    "timeout", "--signal=TERM", "--kill-after=600s", "60m",
    "bash", "dev/e2e/entity-naming-acceptance.sh", "--slot", "1",
]
assert entries["periodic:integration-remote"] == [
    "timeout", "--signal=TERM", "--kill-after=600s", "60m",
    "env", "-u", "SUBYARD_E2E_CANDIDATE_BUNDLE", "-u", "SUBYARD_E2E_CANDIDATE_SHA256",
    "dev/agent-e2e.sh", "--slot", "1", "--vm-count", "1", "--vm", "1",
    "--purpose", "integration-remote", "--", "bash", "dev/e2e/integration-remote.sh",
]
# Adding periodic-only checks must preserve every existing matrix entry.
from unittest.mock import patch
added_ids = {config_sync["id"], apparmor_id, container_pool["id"], incus_group["id"], *guest_vms, *controllers,
             *(entry["id"] for entry in nm_checks)} | (manual_lanes - profile_dispatch)
without_added = core | {"checks": [entry for entry in core["checks"] if entry["id"] not in added_ids]}
with patch.object(p.declarations, "load_core", return_value=without_added):
    assert {kind: {"include": [entry for entry in group["include"] if entry["id"] not in added_ids]}
            for kind, group in default_plan.items()} == p.plan(root)
# Execute the workflow's actual default/dispatch filtering, without running any VM commands.
plan = default_plan
def planned_ids(plan):
    return {member["id"] for group in plan.values() for entry in group["include"]
            for member in entry.get("checks", [entry])}
selection = select_step(periodic_jobs["candidate"], id="plan")["run"].split('if [ -n "$RETRY" ]; then', 1)[0]

def scheduled_plan(image, release_vm="false"):
    return json.loads(subprocess.check_output(
        ["bash", "-euc", selection + '\nprintf "%s\\n" "$plan"'], cwd=root,
        env=dict(os.environ, ONLY="", LEASE_IMAGE=image, RELEASE_VM=release_vm,
                 MATRIX="true", GITHUB_STEP_SUMMARY="/dev/null")))

daily = scheduled_plan(debian, release_vm="true")
placements = {}
for matrix_plan in (scheduled_plan(debian), scheduled_plan(ubuntu), daily):
    for matrix in matrix_plan.values():
        for check in matrix["include"]:
            for entry in check.get("checks", [check]):
                image_args = entry["command"][:2]
                if len(image_args) == 2 and image_args[0] == "--image":
                    placements.setdefault(entry["id"], set()).add((check["tier"], image_args[1]))

missing = []
release_tiers = a.placement_tiers(root, profile_inventory, "full")
for name, entry in sorted(a.check_declarations(root, profile_inventory).items()):
    # Full P0 is an aggregate gate. Its separate release lanes use their catalog aliases.
    if not entry.get("release") or name == "vm:p0-full":
        continue
    alias = entry.get("periodic_id", name)
    tier = release_tiers[name]
    image = a.SMOKE_IMAGES.get(name, ubuntu if tier == "runner" else debian)
    actual = placements.get(alias, set())
    if (tier, image) not in actual:
        found = ", ".join(f"{tier} on {image}" for tier, image in sorted(actual)) or "no scheduled runs"
        missing.append(f"{name}: expected {tier} on {image}, found {found}")
assert not missing, "Release lanes missing scheduled Periodic coverage:\n" + "\n".join(missing)
assert daily == p.plan(root, debian, "", batch=True, release_vm=True)
print("ok: scheduled Periodic covers the full-release tier and image for each release lane")

# Init settings runs by default; dependencies runs only when named.
assert not next(entry for entry in plan["checks"]["include"] if entry["id"] == "p0:init-settings").get("manual")
assert next(entry for entry in plan["checks"]["include"] if entry["id"] == "p0:dependencies") == {
    "id": "p0:dependencies", "manual": True, "tier": "system-container",
    "command": ["--image", "debian-13", "bash", "dev/e2e/p0-acceptance.sh", "--lane", "dependencies", "--slot", "1"],
}
assert {entry["id"] for group in plan.values() for entry in group["include"] if entry.get("manual")} == {
    "p0:dependencies", incus_group["id"]} | manual_lanes
# A checks input that names no IDs is refused: the title, concurrency group and supersede job
# already treat any non-empty input as a run of selected checks.
for blank in (" ", "\t\r\n ", "\u00a0", "\u202f", "\u00a0\u202f "):
    refused = subprocess.run(["bash", "-euc", selection + '\nprintf "%s\\n" "$plan"'], cwd=root, text=True,
                             capture_output=True, env=dict(os.environ, ONLY=blank, LEASE_IMAGE=debian, MATRIX="true",
                                                           GITHUB_STEP_SUMMARY="/dev/null"))
    assert refused.returncode != 0 and not refused.stdout, repr(blank)
    assert "the checks input names no check IDs" in refused.stderr, refused.stderr
    try:
        p.plan(root, debian, blank)
    except SystemExit as error:
        assert "names no check IDs" in str(error)
    else:
        raise AssertionError(f"planner accepted a checks input without IDs: {blank!r}")
for only in ("", "\u00a0p0:init-settings\u202f", "p0:init-settings",
             "p0:dependencies", config_sync["id"], container_pool["id"], incus_group["id"],
             *guest_vms, *controllers, *(entry["id"] for entry in nm_checks), *sorted(manual_lanes)):
    selected = json.loads(subprocess.check_output(
        ["bash", "-euc", selection + '\nprintf "%s\\n" "$plan"'], cwd=root, text=True,
        env=dict(os.environ, ONLY=only, LEASE_IMAGE=debian, MATRIX="true", GITHUB_STEP_SUMMARY="/dev/null")))
    requested = only.strip()
    expected = ({kind: {"include": [entry for entry in group["include"] if entry["id"] == requested]}
                 for kind, group in plan.items()} if requested else
                {kind: {"include": [entry for entry in group["include"] if not entry.get("manual")]}
                 for kind, group in plan.items()})
    # The workflow packs the selection into batches; one selected check runs alone as before.
    assert selected == p.plan(root, debian, only, batch=True)
    assert planned_ids(selected) == planned_ids(expected)
    assert selected == expected or not requested
for image in images:
    selected = json.loads(subprocess.check_output(
        ["bash", "-euc", selection + '\nprintf "%s\\n" "$plan"'], cwd=root, text=True,
        env=dict(os.environ, ONLY=maintenance, LEASE_IMAGE=image, MATRIX="true", GITHUB_STEP_SUMMARY="/dev/null")))
    kind, tier = ("checks", "runner") if image == ubuntu else ("nested", "vm")
    assert [(group, entry["id"], entry["tier"]) for group, matrix in selected.items()
            for entry in matrix["include"]] == [(kind, maintenance, tier)]
    mixed = subprocess.run(["bash", "-euc", selection + '\nprintf "%s\\n" "$plan"'], cwd=root,
                           env=dict(os.environ, ONLY="profile:android/full p0:peer", LEASE_IMAGE=image,
                                    MATRIX="true", GITHUB_STEP_SUMMARY="/dev/null"),
                           text=True, capture_output=True)
    if image == ubuntu:
        assert mixed.returncode == 0
        assert {entry["id"] for group in json.loads(mixed.stdout).values() for entry in group["include"]} == {
            "profile:android/full", "p0:peer"}
    else:
        assert mixed.returncode != 0 and not mixed.stdout
        assert f"unavailable for {image}: profile:android/full runs on {ubuntu}" in mixed.stderr
unknown = subprocess.run(planner + ["--checks", "p0:peer profile:typo"], cwd=root, text=True, capture_output=True)
assert unknown.returncode != 0 and "unknown check profile:typo" in unknown.stderr
retired = ("p0:cleanup", "p0:peer-cleanup")
assert set(retired).isdisjoint(commands)
refused = subprocess.run([*planner, "--checks", " ".join(retired)], cwd=root, text=True, capture_output=True)
assert refused.returncode != 0 and not refused.stdout
assert all(f"unknown check {name}" in refused.stderr for name in retired), refused.stderr
unavailable = subprocess.run(planner + ["--release-vm", "--checks", "p0:peer profile:typo"],
                             cwd=root, text=True, capture_output=True)
assert unavailable.returncode != 0 and not unavailable.stdout
assert unavailable.stderr.strip() == (
    f"Periodic checks unavailable for {debian}: "
    "p0:peer is not in the daily release VM selection; unknown check profile:typo"
)
# A covered schedule plans no checks, so only candidate and pool run.
selected = json.loads(subprocess.check_output(
    ["bash", "-euc", selection + '\nprintf "%s\\n" "$plan"'], cwd=root, text=True,
    env=dict(os.environ, ONLY="", LEASE_IMAGE=debian, MATRIX="false", GITHUB_STEP_SUMMARY="/dev/null")))
assert selected == {kind: {"include": []} for kind in plan}, selected
# Image-independent checks run by default only on some images; other images run them when named.
first_only = {"vm:published-upgrade/anchor", "periodic:zabbly-download-smoke", "profile:github/release-activation",
              *(entry["id"] for group in plan.values() for entry in group["include"] if entry["id"].startswith("published:"))}
assert len(first_only) == 6
# Profile service lanes skip the newest image; test-VM pool and nested profile lanes keep it.
lts_only = {entry["id"] for entry in plan["checks"]["include"] if not entry.get("manual")
            and entry["id"].startswith("profile:") and not entry["id"].startswith("profile:test-vms")}
# Runner-tier lanes such as profile:android/full exist only in the ubuntu-24.04 plan.
assert {"profile:orca/bootstrap", "profile:hermes", "profile:openclaw"} <= lts_only and len(lts_only) >= 15
assert {entry["id"] for entry in plan["nested"]["include"] if entry["id"].startswith("profile:")}.isdisjoint(lts_only)
always_manual = {"p0:dependencies", incus_group["id"]} | manual_lanes
# Runner-tier dispatch lanes are planned only on the runner image, ubuntu-24.04.
for other, expected in ((images[1], first_only | manual_runner), (images[2], first_only | lts_only)):
    other_plan = json.loads(subprocess.check_output(planner + ["--image", other], cwd=root, text=True))
    assert {entry["id"] for group in other_plan.values() for entry in group["include"]
            if entry.get("manual")} == expected | always_manual
    expected |= always_manual
    for only in ("", "published:0.29.0 periodic:zabbly-download-smoke profile:hermes",
                 " ".join(sorted(manual_lanes))):
        selected = json.loads(subprocess.check_output(
            ["bash", "-euc", selection + '\nprintf "%s\\n" "$plan"'], cwd=root, text=True,
            env=dict(os.environ, ONLY=only, MATRIX="true", GITHUB_STEP_SUMMARY="/dev/null", LEASE_IMAGE=other)))
        ids = planned_ids(selected)
        assert ids == (set(only.split()) if only else
                       {entry["id"] for group in other_plan.values() for entry in group["include"]} - expected)
print("ok: periodic config sync runs by default and by dispatch, outside release acceptance")
# Batches: the check group's short system-container checks share runners within the time budget.
groups = json.loads((root / "dev/e2e/check-groups.json").read_text())["periodic_batches"]
assert activation_run["env"]["CHECK_BATCH"] == "${{ toJSON(matrix.checks) }}"
assert 'periodic-e2e.sh batch "$CHECK_ID"' in activation_run["run"]
for image in images:
    for only in ("", "profile:hermes p0:peer", "profile:hermes"):
        try:
            batched, single = p.plan(root, image, only, batch=True), p.plan(root, image, only)
        except SystemExit:
            assert only and image == images[2]  # Profile lanes need a name on the newest image.
            continue
        assert not any("checks" in entry for entry in batched["nested"]["include"])
        assert planned_ids(batched) == planned_ids(single)
        unbatched = {entry["id"]: entry for entry in single["checks"]["include"]}
        packed = [entry for entry in batched["checks"]["include"] if "checks" in entry]
        assert [entry for entry in batched["checks"]["include"] if "checks" not in entry] == [
            entry for name, entry in unbatched.items() if name not in planned_ids({"": {"include": packed}})]
        members = [entry["id"] for entry in single["checks"]["include"]
                   if entry["tier"] == groups["tier"] and entry["id"] in groups["checks"] and "cpu" not in entry]
        assert bool(packed) == (len(members) > 1), (image, only)
        assert [entry["id"] for entry in packed] == [f"batch:system-container/{n}" for n in range(1, len(packed) + 1)]
        for entry in packed:
            assert entry.keys() == {"id", "tier", "checks"} and entry["tier"] == "system-container"
            assert len(entry["checks"]) > 1
            assert sum(groups["checks"][member["id"]] for member in entry["checks"]) + groups["setup_minutes"] \
                <= groups["runner_minutes"]
            for member in entry["checks"]:
                original = unbatched[member["id"]]["command"]
                declared_timeout = declared_checks[member["id"]]["timeout_seconds"]
                # The shared launch builder bounds a check that declares no timeout of its own.
                bound = [] if declared_timeout else ["timeout", "--signal=TERM", "--kill-after=600s",
                                                     f"{groups['timeout_minutes']}m"]
                assert member == {"id": member["id"], "timeout_seconds": declared_timeout or groups["timeout_minutes"] * 60,
                                  "command": [*original[:2], *bound, *original[2:]]}, member
# A declared bound that the command does not apply itself gets the timeout wrapper in a batch.
pack_groups = groups | {"checks": {"p0:x": 5, "p0:y": 5}}
pack_declared = {"p0:x": {"timeout_seconds": 600}, "p0:y": {"timeout_seconds": 600}}
wrapped = ["--image", debian, "timeout", "--signal=TERM", "--kill-after=600s", "10m", "bash", "y.sh"]
(packed_entry, _), = p.pack([({"id": "p0:x", "tier": "system-container", "command": ["--image", debian, "bash", "x.sh"]}, False),
                             ({"id": "p0:y", "tier": "system-container", "command": wrapped}, False)],
                            debian, pack_groups, pack_declared)
assert packed_entry["checks"] == [
    {"id": "p0:x", "timeout_seconds": 600,
     "command": ["--image", debian, "timeout", "--signal=TERM", "--kill-after=600s", "600s", "bash", "x.sh"]},
    {"id": "p0:y", "timeout_seconds": 600, "command": wrapped}], packed_entry
# A check that declares its pool CPU keeps its own job: a batch installs one pool for all members.
cpu_include = [({"id": name, "tier": "system-container", "command": ["--image", debian, "bash", name]}, False)
               for name in ("p0:x", "p0:y", "p0:z")]
cpu_include[2][0]["cpu"] = 3
cpu_packed = p.pack(cpu_include, debian, groups | {"checks": {"p0:x": 5, "p0:y": 5, "p0:z": 5}},
                    {name: {"timeout_seconds": 600} for name in ("p0:x", "p0:y", "p0:z")})
assert [entry["id"] for entry, _ in cpu_packed] == ["batch:system-container/1", "p0:z"], cpu_packed
# Measured medians: two runners on debian-13, one on each Ubuntu image.
for image, runners in zip(images, (2, 1, 1)):
    packed = [entry for entry in p.plan(root, image, "", batch=True)["checks"]["include"] if "checks" in entry]
    assert len(packed) == runners, (image, [entry["id"] for entry in packed])
# A check that alone fills a runner keeps its own job; the rest still share one.
oversized = groups | {"checks": {**groups["checks"], "p0:peer": groups["runner_minutes"] - groups["setup_minutes"] + 1}}
with patch.object(p.declarations, "load_groups", return_value={"periodic_batches": oversized}):
    planned = p.plan(root, images[2], "", batch=True)["checks"]["include"]
assert [entry["id"] for entry in planned if entry["id"] == "p0:peer" or "checks" in entry] == ["batch:system-container/1", "p0:peer"]
assert [member["id"] for entry in planned if "checks" in entry for member in entry["checks"]] == [
    "p0:transport", "periodic:config-sync", "periodic:container-pool"]
# A batch export keeps the result table and a tail of every check's log ahead of other files.
hosted_export = module("hosted_export", "dev/ci/release-vm.py")
with tempfile.TemporaryDirectory() as directory:
    logs, destination = Path(directory) / "logs", Path(directory) / "export"
    logs.mkdir()
    members = [f"profile:m{index}" for index in range(11)]
    for index, name in enumerate(members):
        (logs / f"check-profile-m{index}.log").write_bytes(b"x" * (2 << 20) + f"\nend of {name}\n".encode())
    for index in range(8):
        (logs / f"aaa-{index}.log").write_bytes(b"y" * (2 << 20))
    # Ten checks ended; the eleventh was still running when the job was cancelled.
    (logs / "results.tsv").write_text("".join(f"check:{name}\t{'fail(1)' if index < 8 else 'pass'}\t1\n"
                                              for index, name in enumerate(members[:10])))
    (logs / "running.tsv").write_text(f"check:{members[10]}\trunning\t0\n")
    with contextlib.redirect_stdout(io.StringIO()):
        hosted_export.diagnostic_snapshot(Path(directory) / "absent", destination, "batch:system-container/1",
                                          "failure", logs)
    assert (destination / "runner/results.tsv").read_text() == (logs / "results.tsv").read_text()
    for index, name in enumerate(members):
        assert (destination / f"runner/check-profile-m{index}.log").read_bytes().endswith(f"end of {name}\n".encode())
# The group lists declared checks of its tier with median minutes; every refusal is reported.
with tempfile.TemporaryDirectory() as directory:
    fixture = Path(directory)
    path = fixture / p.declarations.CHECK_GROUPS
    path.parent.mkdir(parents=True)
    path.write_text(json.dumps({"schema_version": 1, "periodic_batches": groups | {
        "tier": "runner", "setup_minutes": 0,
        "checks": {"profile:hermes": 0, "profile:typo": 5, "vm:incus-apparmor-probe": 3}}}))
    try:
        p.declarations.load_groups(fixture, declared_checks)
    except ValueError as error:
        message = str(error)
        for problem in ("only system-container checks share a runner", "setup_minutes must be an integer",
                        "profile:hermes: median minutes", "profile:typo: not a declared check",
                        "vm:incus-apparmor-probe: declared tier vm is not runner"):
            assert problem in message, message
    else:
        raise AssertionError("check groups accepted invalid batches")
    assert p.declarations.load_groups(fixture / "missing", declared_checks) == {}
print("ok: periodic batches pack short container checks by measured medians")
# Periodic-only profile lanes are planned for Periodic E2E but are never release checks.
periodic_only = {entry["id"] for entry in profile_checks if not entry["release"] and entry["schedule"] == "periodic"}
runner_plan = json.loads(subprocess.check_output(planner + ["--image", ubuntu], cwd=root, text=True))
runner_entries = {entry["id"] for group in runner_plan.values() for entry in group["include"] if not entry.get("manual")}
assert periodic_only <= set(entries) | runner_entries and not periodic_only & set(commands)
assert entries["vm:integration-selection/default"] == commands["vm:integration-selection/default"] + ["--slot", "1"]
for name, command in commands.items():
    if name.startswith("vm:published-upgrade/"):
        assert entries[name] == command + ["--slot", "1"]
# Baselines outside the catalog keep one agent-free periodic upgrade each, except those a group lane covers.
covered = p.declarations.covered_baselines(p.declarations.baseline_rows(root), core)
assert not covered & {name.split(":", 1)[1] for name in entries if name.startswith("published:")}
baselines = [(fields[0], fields[3]) for line in (root / "dev/e2e/published-upgrade-baselines.tsv").read_text().splitlines()
             if line and (fields := line.split("\t"))[3] != "pin"]
assert {name for name in entries if name.startswith("published:")} == {
    "published:" + version for version, role in baselines if version not in covered
    if "vm:published-upgrade/" + (role if role in ("anchor", "hop") else version) not in commands}
# No planned check is nonblocking; a check declared optional would still not fail the run.
assert not [entry for group in plan.values() for entry in group["include"] if entry.get("optional")]
assert not {"vm:p0-source-upgrade", *("vm:published-upgrade/" + v for v in ("0.11.0", "0.17.3", "0.27.0"))} & set(commands)
assert "p0:source-upgrade" not in entries
assert all(tuple(map(int, version.split("."))) >= (0, 28, 0) for version, _ in baselines)
assert regular_checks["continue-on-error"] == "${{ matrix.optional || false }}"
# A full P0 lane that release acceptance runs as a separate hosted check keeps one periodic lane run.
assert "vm:p0-power-systemd" in a.CI_HOSTED_CHECKS and "vm:p0-power-systemd" not in entries
assert entries["p0:power-systemd"] == ["bash", "dev/e2e/p0-acceptance.sh", "--lane", "power-systemd", "--slot", "1"]
# An inventory without the owning profiles can still be planned and refuses their explicit IDs.
owners = {name.split(":", 1)[1].split("/", 1)[0] for name in profile_dispatch}
without_owners = {name: profile for name, profile in profile_inventory.items() if name not in owners}
with patch.object(p.declarations, "profile_inventory", return_value=without_owners):
    remaining = p.plan(root, debian)
    assert not profile_dispatch.intersection(item["id"] for matrix in remaining.values() for item in matrix["include"])
    try:
        p.plan(root, debian, " ".join(profile_dispatch))
    except SystemExit as error:
        assert all(f"unknown check {name}" in str(error) for name in profile_dispatch)
    else:
        raise AssertionError("planner accepted dispatch checks without owning profiles")
# Preserve the old defaults for runners with absent or v1 declarations. The last case uses
# Amnezia's shipped v1 manifest from before the declaration migration.
for name, manifest, job, default_images in (
    ("user-dotfiles", None, "checks", images[:2]),
    ("user-dotfiles", {"schema_version": 1, "tier": "vm"}, "checks", images[:2]),
    ("amnezia", {"schema_version": 1, "tier": "vm", "needs": ["kvm", "reboot"]}, "nested", images),
):
    profile_id = "profile:" + name
    profile_path = f"config/profiles/{name}/tests/e2e/acceptance.sh"
    with tempfile.TemporaryDirectory() as directory:
        fixture = Path(directory)
        (fixture / profile_path).parent.mkdir(parents=True)
        (fixture / profile_path).touch()
        (fixture / "dev").mkdir()
        (fixture / "dev/test-profiles.sh").write_text(f"printf '%s\\n' 'runner\t{name}\t{profile_path}'\n")
        if manifest is not None:
            (fixture / profile_path).with_name("acceptance-lanes.json").write_text(json.dumps(manifest))
        inventory = a.profile_inventory(fixture)
        release_command = a.commands(root, "0.0.0", inventory)[profile_id]
        with patch.object(p.declarations, "profile_inventory", return_value=inventory):
            for image in images:
                planned = p.plan(root, image, "")
                checks = [(kind, item) for kind, matrix in planned.items() for item in matrix["include"]
                          if item["id"] == profile_id]
                expected = {"id": profile_id, "tier": "vm", "command": ["--image", image, *release_command, "--slot", "1"]}
                assert checks == ([(job, expected)] if image in default_images else [])
# A declared Periodic alias must not shadow another check, even for an unrelated selection.
aliases = {"vm:p0-power-systemd": "p0:reboot-verify", "vm:p0-release": "p0:real-incus"}
colliding_core = core | {"checks": [entry | {"periodic_id": aliases[entry["id"]]} if entry["id"] in aliases else entry
                                    for entry in core["checks"]]}
with patch.object(p.declarations, "load_core", return_value=colliding_core):
    for selected in (None, "", "p0:peer"):
        try:
            p.plan(root, debian, selected)
        except SystemExit as error:
            assert str(error) == "plan-periodic-checks: duplicate check IDs: p0:real-incus p0:reboot-verify"
        else:
            raise AssertionError("planner accepted duplicate P0 checks")
declared = a.check_declarations(root, a.profile_inventory(root))
assert declared["profile:openclaw"]["tier_reason"] == "needs-idmap-shift"
openclaw = next(item for item in ubuntu_plan["checks"]["include"] if item["id"] == "profile:openclaw")
assert openclaw["tier_reason"] == a.TIER_REASONS["needs-idmap-shift"]
# Keep the real periodic-only checks: a nested one must stay planned.
with tempfile.TemporaryDirectory() as directory:
    fixture = Path(directory)
    path = fixture / a.CORE_VM_CATALOG
    path.parent.mkdir(parents=True)
    bad = core["checks"][0] | {"id": "periodic:bad-reason", "tier_reason": "unknown", "timeout_seconds": False}
    path.write_text(json.dumps(core | {"checks": [*core["checks"], bad]}))
    try:
        p.plan(fixture, ubuntu)
    except ValueError as error:
        assert "unknown tier_reason code 'unknown'" in str(error) and "timeout_seconds" in str(error)
    else:
        raise AssertionError("planner accepted invalid check declarations")
actual_tiers = {item["id"]: item["tier"] for matrix in ubuntu_plan.values() for item in matrix["include"]}
for check_id, declaration in declared.items():
    agent_upgrade = check_id.startswith("vm:published-upgrade/") and declaration["command"][-1] not in ("none", "refusal")
    if agent_upgrade or check_id in {
        "vm:integration-selection/container", "vm:integration-selection/default",
    }:
        assert actual_tiers[check_id] == declaration["tier"] == "vm"
        assert declaration["tier_reason"] == "needs-agent-session-store"
init_settings = next(item for item in default_plan["checks"]["include"] if item["id"] == "p0:init-settings")
assert init_settings["tier"] == "vm" and init_settings["tier_reason"] == a.TIER_REASONS["needs-agent-session-store"]
# Placement comes only from the catalogs: each declared check keeps its declared tier, and
# split P0 lanes take their owning catalog check's declaration.
for name, entry in declared.items():
    if name in actual_tiers:
        assert actual_tiers[name] == a.resolve_tier(entry)
        assert a.resolve_tier(entry, "full", name) == ("runner" if name in a.CI_HOSTED_RUNNER else "vm")
assert {name for name, tier in actual_tiers.items() if tier != "vm"} == {
    name for name, entry in declared.items() if name in actual_tiers and a.resolve_tier(entry) != "vm"
} | {container_pool["id"], incus_group["id"], config_sync["id"],
     "periodic:zabbly-download-smoke", "p0:dependencies", "p0:peer", "p0:transport"} | {
    entry["id"] for entry in [*core["checks"], *profile_checks] if not entry["release"] and entry["tier"] == "runner"} | {
    "p0:" + declared[name]["command"][3] for name in declared["vm:p0-full"]["requires"] if declared[name]["tier"] == "runner"}
split_lanes = {"p0:" + declared[name]["command"][3]: declared[name] for name in declared["vm:p0-full"]["requires"]}
assert {item["id"] for item in default_plan["nested"]["include"]} == {
    name for name, entry in [*((entry["id"], entry) for entry in [*core["checks"], *profile_checks]), *split_lanes.items()]
    if "nested-vm" in entry["needs"] and name in entries
    and (entry["tier"] == "vm" or entry.get("tier_by_image", {}).get(debian) == "vm")}
# A runner-tier check reaches the Intel-gated job only with nested-kvm, never with nested-vm alone;
# the VM tier keeps nested-vm.
nested_cpu = p.declarations.needs_nested_hosted_cpu
assert nested_cpu({"needs": ["kvm", "nested-vm", "nested-kvm"]}, "runner")
assert not nested_cpu({"needs": ["kvm", "nested-vm"]}, "runner")
assert nested_cpu({"needs": ["nested-vm"]}, "vm") and not nested_cpu({"needs": ["nested-kvm"]}, "vm")
assert not nested_cpu({"needs": ["nested-kvm"]}, "system-container")
# The planner places every declared runner-tier nested-kvm check in the nested job.
runner_nested = {entry["id"] for entry in profile_checks if entry["tier"] == "runner" and "nested-kvm" in entry["needs"]}
if runner_nested:
    selected_plan = p.plan(root, ubuntu, " ".join(sorted(runner_nested)))
    assert {item["id"] for item in selected_plan["nested"]["include"]} == runner_nested
    assert not selected_plan["checks"]["include"]
runner_checks = {
    "profile:telemetry/local", "profile:telemetry/resources", "profile:android/gradle",
    "profile:android/full", "profile:android/memory-lease", "profile:android/share",
    "vm:p0-yard-maintenance", "profile:test-vms/memory-boundary",
    "vm:staging-reliability", "profile:test-vms/broker-cold-upgrade",
}
# Non-release runner lanes come from their declarations; split lanes from their release checks.
runner_lanes = {entry["id"] for entry in [*core["checks"], *profile_checks] if not entry["release"] and entry["tier"] == "runner"}
runner_lanes |= {name for name, entry in split_lanes.items() if entry["tier"] == "runner"}
assert {name for name, tier in actual_tiers.items() if tier == "runner"} == runner_checks | runner_lanes
assert all(item["command"][:2] == ["--image", "ubuntu-24.04"]
           for item in ubuntu_plan["checks"]["include"] if item["id"] in runner_checks | runner_lanes)
# At the full level only the CI_HOSTED_RUNNER checks keep the runner tier; android/full stays on a VM.
assert {name for name in runner_checks if a.resolve_tier(declared[name], "full", name) != "vm"} == runner_checks - {"profile:android/full"}
overrides = {"vm:p0-power-systemd": {"tier": "runner", "needs": ["kvm"]},
             maintenance: {"tier": "vm", "lease": declared[maintenance]["lease"] | {"cpu": 5}}}
moved_core = core | {"checks": [entry | overrides.get(entry["id"], {}) for entry in core["checks"]]}
with patch.object(p.declarations, "load_core", return_value=moved_core):
    moved = p.plan(root, ubuntu)
    tiers = {item["id"]: item["tier"] for matrix in moved.values() for item in matrix["include"]}
    assert tiers["p0:power-systemd"] == "runner" and tiers["vm:p0-yard-maintenance"] == "vm"
    # A check restored to the VM tier also resumes its Intel scheduling.
    nested = {item["id"] for item in moved["nested"]["include"]}
    assert maintenance in nested
    assert next(item["cpu"] for item in moved["nested"]["include"] if item["id"] == maintenance) == 5
    runner = [item for item in moved["checks"]["include"] if item["id"] == "p0:power-systemd"]
    assert runner[0]["command"][:2] == ["--image", "ubuntu-24.04"]
PY
printf 'ok: hosted VM workflow binds exact candidates and periodic upgrades retain catalog coverage\n'
