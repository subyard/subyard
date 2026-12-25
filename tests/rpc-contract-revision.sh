#!/usr/bin/env bash
# Host-free contract for dev/rpc-contract-revision.py on a disposable Git history:
# post-release freeze of a moved default branch, in-flight conflict and tag-bound verification.
# Tags and versions derive from the checked-in revisions.json and published baselines, so the
# test stays valid after every real freeze; before 0.34.0 it simulates the first freeze.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TMP="$(mktemp -d "${TMPDIR:-/tmp}/subyard-rpc-contract.XXXXXX")"
trap 'rm -rf "$TMP"' EXIT
export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null GIT_TERMINAL_PROMPT=0
export GIT_AUTHOR_NAME=fixture GIT_AUTHOR_EMAIL=fixture@example.invalid
export GIT_COMMITTER_NAME=fixture GIT_COMMITTER_EMAIL=fixture@example.invalid
fail() { printf 'rpc-contract-revision: %s\n' "$*" >&2; exit 1; }

repo="$TMP/repo"
contract="$repo/api/yard-rpc/v1"
revisions="$repo/api/yard-rpc/revisions"
snapshot="$revisions/released"
tool() { python3 -B "$repo/dev/rpc-contract-revision.py" "$@"; }
commit() { git -C "$repo" add -A && git -C "$repo" commit -q -m "$1"; }
vocabulary() { jq -c "$1" "$contract/vocabulary.json"; }

git init -q --initial-branch=master "$repo"
mkdir -p "$repo/dev/e2e" "$repo/internal/rpc" "$repo/api/yard-rpc"
cp "$ROOT/dev/rpc-contract-revision.py" "$ROOT/dev/generate-rpc-vocabulary.py" "$repo/dev/"
cp "$ROOT/internal/rpc/vocabulary_gen.go" "$repo/internal/rpc/"
# Recreate tags for releases of the revision kept in released/. Earlier tags stay absent.
python3 - "$ROOT/api/yard-rpc/revisions/revisions.json" > "$TMP/releases" <<'PY'
import json, sys
released = {int(key): value["releases"] for key, value in json.load(open(sys.argv[1]))["revisions"].items()
            if value.get("releases")}
for version in released[max(released)] if released else []:
    print(version)
PY
if [ -s "$TMP/releases" ]; then
  cp -r "$ROOT/api/yard-rpc/revisions/released" "$contract"
fi
while read -r version; do
  # Releases that share a revision ship the same contract, so their commit may be empty.
  git -C "$repo" add -A && git -C "$repo" commit -q --allow-empty -m "release $version"
  git -C "$repo" tag "v$version"
done < "$TMP/releases"
if [ -s "$TMP/releases" ]; then
  git -C "$repo" rm -qr -- api/yard-rpc/v1
fi
mkdir -p "$repo/api/yard-rpc"
cp -r "$ROOT/api/yard-rpc/v1" "$contract"
cp -r "$ROOT/api/yard-rpc/revisions" "$revisions"
# The real baselines plus a blank line, which the tool skips.
{ cat "$ROOT/dev/e2e/published-upgrade-baselines.tsv"; printf '\n'; } > "$repo/dev/e2e/published-upgrade-baselines.tsv"
commit 'current contract'
tool verify || fail 'the checked-in revisions do not verify against their tags'
edit_vocabulary() { # <jq filter>
  jq --argjson revision "$(vocabulary .revision)" "$1" "$contract/vocabulary.json" > "$TMP/vocabulary.json"
  python3 -c 'import json,sys; open(sys.argv[2],"w").write(json.dumps(json.load(open(sys.argv[1])),indent=2)+"\n")' \
    "$TMP/vocabulary.json" "$contract/vocabulary.json"
  tool pin >/dev/null
}
add_error_code() { edit_vocabulary ".errorCodes[\"$1\"] = {since: \$revision}"; }
revision_releases() { jq -c ".revisions[\"$1\"].releases // []" "$revisions/revisions.json"; }
# Precondition: the latest revision is open. Right after a real freeze it is released, so open one.
if [ "$(revision_releases "$(vocabulary .revision)")" != '[]' ]; then
  add_error_code fixture_open
  commit 'open a revision'
fi
current="$(vocabulary .revision)"
[ "$(revision_releases "$current")" = '[]' ] || fail 'the fixture does not start with an open revision'
# Fixture releases follow the latest real release: the next two minors.
read -r first second < <(python3 - "$TMP/releases" "$repo/dev/e2e/published-upgrade-baselines.tsv" <<'PY'
import sys
versions = [line.split()[0] for path in sys.argv[1:] for line in open(path) if line.split()]
major, minor, _ = max(tuple(int(part) for part in version.split(".")) for version in versions)
print(f"{major}.{minor + 1}.0 {major}.{minor + 2}.0")
PY
)

# A freeze before the release tag is fetched names the missing tag instead of failing in git.
tool freeze --version "$first" 2>"$TMP/notag.err" && fail 'freeze ran without the release tag'
grep -Fq "release tag v$first is not available locally; fetch it first" "$TMP/notag.err" \
  || fail 'missing tag refusal is unclear'

# Release the open revision, then change the contract on the default branch after the tag.
mkdir "$contract/freeze-fixture"
printf 'tag-only contract file\n' > "$contract/freeze-fixture/obsolete"
tool pin >/dev/null
commit 'add a contract file before the tag'
git -C "$repo" tag "v$first"
git -C "$repo" rm -q -- api/yard-rpc/v1/freeze-fixture/obsolete
printf 'replacement contract file\n' > "$contract/freeze-fixture"
add_error_code brand_new
# Pin fills a missing since; a deprecation written as the current revision follows it.
edit_vocabulary '.errorCodes.no_since = {} | .capabilities.snapshot.deprecated = $revision'
[ "$(vocabulary .errorCodes.no_since.since)" = "$current" ] || fail 'pin did not set a missing since'
[ "$(vocabulary .revision)" = "$current" ] || fail 'pin opened a revision while the current one is unreleased'
commit 'add brand_new after the tag'
pre_freeze="$(git -C "$repo" rev-parse HEAD)"
printf '%s a b direct\n' "$first" >> "$repo/dev/e2e/published-upgrade-baselines.tsv"
tool verify 2>"$TMP/stale.err" && fail 'verify accepted an unfrozen published release'
grep -Fq "published release $first has no frozen contract" "$TMP/stale.err" || fail 'stale freeze refusal is missing'

# One command freezes the tag, opens the next revision for the moved branch and keeps it green.
tool freeze --version "$first" >/dev/null
next=$((current + 1))
[ "$(vocabulary .revision)" = "$next" ] && [ "$(vocabulary .errorCodes.brand_new.since)" = "$next" ] \
  && [ "$(vocabulary .errorCodes.no_since.since)" = "$next" ] \
  && [ "$(vocabulary .capabilities.snapshot.deprecated)" = "$next" ] \
  || fail 'freeze did not move post-tag entries and deprecations to the next revision'
grep -Fq "const ContractRevision = $next" "$repo/internal/rpc/vocabulary_gen.go" \
  || fail 'freeze did not regenerate the Go vocabulary'
[ "$(revision_releases "$current")" = "[\"$first\"]" ] || fail 'freeze did not record the release on its revision'
git -C "$repo" archive "v$first" api/yard-rpc/v1 | tar -x -C "$TMP" --strip-components=3 --one-top-level=tagged
diff -r "$TMP/tagged" "$snapshot" >/dev/null || fail 'frozen snapshot differs from the tag'
tool verify || fail 'freeze left revisions that do not verify'
commit "freeze $first"
[ "$(tool pin)" = "Yard RPC contract revision $next" ] && git -C "$repo" diff --quiet \
  || fail 'pin after freeze is not a no-op'

# The next release ships the unchanged branch: its freeze adds no revision.
git -C "$repo" tag "v$second"
printf '%s a b direct\n' "$second" >> "$repo/dev/e2e/published-upgrade-baselines.tsv"

refuse_unsafe_snapshot() {
  tool freeze --version "$second" 2>"$TMP/unsafe.err" && fail "freeze accepted $1"
  grep -Fq "$2" "$TMP/unsafe.err" || fail "freeze did not name $1"
}
mv "$snapshot" "$TMP/snapshot.saved"
cp -r "$TMP/snapshot.saved" "$TMP/outside-snapshot"
ln -s "$TMP/outside-snapshot" "$snapshot"
refuse_unsafe_snapshot 'a symlink at the snapshot root' 'api/yard-rpc/revisions/released must be a directory'
diff -r "$TMP/snapshot.saved" "$TMP/outside-snapshot" >/dev/null || fail 'freeze modified the linked snapshot'
mv "$snapshot" "$TMP/snapshot-link"
mv "$TMP/snapshot.saved" "$snapshot"

mv "$snapshot/vocabulary.json" "$TMP/vocabulary.saved"
cp "$TMP/vocabulary.saved" "$TMP/outside-vocabulary.json"
ln -s "$TMP/outside-vocabulary.json" "$snapshot/vocabulary.json"
refuse_unsafe_snapshot 'a symlink in the snapshot' 'api/yard-rpc/revisions/released/vocabulary.json'
cmp "$TMP/vocabulary.saved" "$TMP/outside-vocabulary.json" || fail 'freeze modified the linked vocabulary'
mv "$snapshot/vocabulary.json" "$TMP/vocabulary-link"
mv "$TMP/vocabulary.saved" "$snapshot/vocabulary.json"

mkfifo "$snapshot/special"
refuse_unsafe_snapshot 'a FIFO in the snapshot' 'api/yard-rpc/revisions/released/special'
mv "$snapshot/special" "$TMP/snapshot-fifo"
git -C "$repo" diff --quiet -- api/yard-rpc || fail 'refused freezes modified the contract or pins'

tool freeze --version "$second" >/dev/null
[ "$(revision_releases "$next")" = "[\"$second\"]" ] && [ "$(vocabulary .revision)" = "$next" ] \
  || fail 'freeze of an unchanged branch did not release the open revision'
[ "$(find "$revisions" -mindepth 1 -maxdepth 1 -type d -printf '%f\n')" = released ] \
  || fail 'freeze did not leave exactly one released snapshot'
diff -r "$contract" "$snapshot" >/dev/null || fail 'freeze did not replace the first snapshot'
commit "freeze $second"

# A patch release on an older line ships an already released contract and maps to it; a later
# release mapped to an older revision, or one before the first supported release, is refused.
patch="${first%.0}.1"
git -C "$repo" tag "v$patch" "v$first"
printf '%s a b direct\n' "$patch" >> "$repo/dev/e2e/published-upgrade-baselines.tsv"
commit "publish $patch"
tool freeze 2>"$TMP/version.err" && fail 'freeze accepted an omitted version after publishing an older-line patch'
grep -Fq 'the following arguments are required: --version' "$TMP/version.err" || fail 'missing version refusal is unclear'
tool freeze --version "$patch" >/dev/null || fail 'freeze refused a patch release on an older line'
[ "$(revision_releases "$current")" = "[\"$first\",\"$patch\"]" ] || fail 'the older-line patch release is not on its revision'
[ "$(git -C "$repo" diff --name-only)" = api/yard-rpc/revisions/revisions.json ] \
  || fail 'freeze of the older-line patch release changed files beyond revisions.json'
tool verify || fail 'the older-line patch release does not verify'
commit "freeze $patch"
git -C "$repo" tag "v${second%.0}.1" "v$first"
tool freeze --version "${second%.0}.1" 2>"$TMP/order.err" && fail 'freeze mapped a later release to an older revision'
grep -Fq 'older than the revision of an earlier release' "$TMP/order.err" || fail 'release order refusal is missing'
git -C "$repo" tag v0.33.9 "v$first"
tool freeze --version 0.33.9 2>"$TMP/floor.err" && fail 'freeze accepted a release before the first supported contract'
grep -Fq 'predates the first supported contract release' "$TMP/floor.err" || fail 'first release refusal is missing'
git -C "$repo" diff --quiet || fail 'a refused freeze changed files'

# Fetching a missing tag never turns a complete clone shallow.
git clone -q "$repo" "$TMP/clone"
git -C "$TMP/clone" tag -d "v$second" >/dev/null
python3 -B "$TMP/clone/dev/rpc-contract-revision.py" verify --fetch origin || fail 'verify --fetch failed in a full clone'
[ "$(git -C "$TMP/clone" rev-parse --is-shallow-repository)" = false ] || fail 'verify --fetch made a full clone shallow'

manifest_edit() { # <python statement on manifest, tool, snapshots> [checkout]
  local checkout="${2:-$repo}"
  python3 - "$checkout/api/yard-rpc/revisions/revisions.json" "$checkout/dev/rpc-contract-revision.py" "$1" <<'PY'
import importlib.util, json, pathlib, sys
spec = importlib.util.spec_from_file_location("tool", sys.argv[2]); tool = importlib.util.module_from_spec(spec)
spec.loader.exec_module(tool)
path = pathlib.Path(sys.argv[1]); snapshots = path.parent
manifest = json.loads(path.read_text())
exec(sys.argv[3])
tool.save(path.parents[3], manifest)
PY
}

# A shallow clone needs the latest tag, and fetches only that revision's tags.
git clone -q --depth=1 --no-tags "file://$repo" "$TMP/shallow"
shallow_tool() { python3 -B "$TMP/shallow/dev/rpc-contract-revision.py" verify "$@"; }
shallow_tool 2>"$TMP/shallow.err" && fail 'verify accepted a missing tag for the latest revision'
grep -Fq "revision $next: release tag v$second is unavailable" "$TMP/shallow.err" \
  || fail 'missing latest tag refusal is unclear'
shallow_tool --fetch origin || fail 'verify --fetch failed in a shallow clone'
[ "$(git -C "$TMP/shallow" tag --list)" = "v$second" ] || fail 'verify fetched older release tags'
manifest_edit "manifest['revisions']['$current']['sha256'] = ''" "$TMP/shallow"
shallow_tool 2>"$TMP/empty-pin.err" && fail 'verify accepted an empty pin for a revision without local tags'
grep -Fq "revision $current: sha256 must be 64 lowercase hexadecimal digits" "$TMP/empty-pin.err" \
  || fail 'invalid historical pin refusal is missing'

# A contract pull request based before the freeze conflicts instead of merging stale revisions.
git -C "$repo" checkout -q -b in-flight "$pre_freeze"
add_error_code in_flight
commit 'in-flight contract change'
git -C "$repo" checkout -q master
if git -C "$repo" merge -q --no-edit in-flight >/dev/null 2>&1; then
  fail 'an in-flight contract change merged without a conflict'
fi
git -C "$repo" diff --name-only --diff-filter=U > "$TMP/conflicts"
grep -Fxq api/yard-rpc/revisions/revisions.json "$TMP/conflicts" \
  || fail 'the in-flight conflict is not on revisions.json'
git -C "$repo" merge --abort

# A contract change without its pin is refused.
printf ' ' >> "$repo/api/yard-rpc/v1/README.md"
tool verify 2>"$TMP/unpinned.err" && fail 'verify accepted a contract that differs from its pin'
grep -Fq 'api/yard-rpc/v1 differs from the pin of revision' "$TMP/unpinned.err" || fail 'outdated pin refusal is missing'
git -C "$repo" checkout -q -- api/yard-rpc

# A rewritten snapshot with a matching pin, a release remapped to another revision, or a
# reformatted revisions.json is refused.
printf ' ' >> "$snapshot/README.md"
manifest_edit "manifest['revisions']['$next']['sha256'] = tool.tree_digest(tool.directory_files(snapshots / 'released'))"
tool verify 2>"$TMP/tamper.err" && fail 'verify accepted a rewritten released snapshot'
grep -Fq "revision $next: the v$second contract differs from the pinned revision" "$TMP/tamper.err" \
  || fail 'tampered snapshot refusal is missing'
grep -Eq '[0-9a-f]{64}' "$TMP/tamper.err" && fail 'verify printed a digest'
git -C "$repo" checkout -q -- api/yard-rpc
manifest_edit "manifest['revisions']['$current']['sha256'] = manifest['revisions']['$next']['sha256']"
tool verify 2>"$TMP/older.err" && fail 'verify skipped a locally available older release tag'
grep -Fq "revision $current: the v$first contract differs from the pinned revision" "$TMP/older.err" \
  || fail 'older revision refusal is missing'
git -C "$repo" checkout -q -- api/yard-rpc
manifest_edit "manifest['revisions']['$current']['releases'].append(manifest['revisions']['$next'].pop('releases').pop())"
tool verify 2>"$TMP/remap.err" && fail 'verify accepted a release remapped to another revision'
grep -Fq "revision $current: the v$second contract differs from the pinned revision" "$TMP/remap.err" \
  || fail 'remapped release refusal is missing'
git -C "$repo" checkout -q -- api/yard-rpc
mkdir "$revisions/r$current"
jq . "$revisions/revisions.json" > "$TMP/expanded.json"
cp "$TMP/expanded.json" "$revisions/revisions.json"
tool verify 2>"$TMP/layout.err" && fail 'verify accepted revisions.json without one line per revision'
grep -Fq 'one line per revision' "$TMP/layout.err" || fail 'layout refusal is missing'
grep -Fq "unexpected revisions entry: r$current" "$TMP/layout.err" || fail 'extra snapshot refusal is missing'
printf 'rpc-contract-revision: freeze, in-flight conflict and tag verification pass\n'
