#!/usr/bin/env bash
# Host-free contract for dev/rpc-contract-revision.py on a disposable Git history:
# post-release freeze of a moved default branch, in-flight conflict and tag-bound verification.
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
tool() { python3 -B "$repo/dev/rpc-contract-revision.py" "$@"; }
commit() { git -C "$repo" add -A && git -C "$repo" commit -q -m "$1"; }
digest_of() { python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["revisions"][sys.argv[2]]["sha256"])' \
  "$repo/api/yard-rpc/revisions/revisions.json" "$1"; }
vocabulary() { jq -c "$1" "$contract/vocabulary.json"; }

git init -q --initial-branch=master "$repo"
mkdir -p "$repo/dev/e2e" "$repo/internal/rpc" "$repo/api/yard-rpc"
cp "$ROOT/dev/rpc-contract-revision.py" "$ROOT/dev/generate-rpc-vocabulary.py" "$repo/dev/"
cp "$ROOT/internal/rpc/vocabulary_gen.go" "$repo/internal/rpc/"
# Released history: each release tag carries the contract frozen for it.
for release in 0.32.0:r1 0.33.0:r2; do
  rm -rf "$contract"
  cp -r "$ROOT/api/yard-rpc/revisions/${release#*:}" "$contract"
  commit "release ${release%%:*}"
  git -C "$repo" tag "v${release%%:*}"
done
rm -rf "$contract"
cp -r "$ROOT/api/yard-rpc/v1" "$contract"
cp -r "$ROOT/api/yard-rpc/revisions" "$repo/api/yard-rpc/revisions"
printf '0.32.0 a b direct\n\n0.33.0 a b direct\n' > "$repo/dev/e2e/published-upgrade-baselines.tsv"
tool pin >/dev/null
commit 'current contract'
tool verify || fail 'the checked-in revisions do not verify against their tags'
current="$(vocabulary .revision)"
[ "$(jq -r ".revisions[\"$current\"].releases // empty" "$repo/api/yard-rpc/revisions/revisions.json")" = '' ] \
  || fail 'the fixture does not start with an open revision'

# Release the open revision, then change the contract on the default branch after the tag.
git -C "$repo" tag v0.34.0
edit_vocabulary() { # <jq filter>
  jq --argjson revision "$(vocabulary .revision)" "$1" "$contract/vocabulary.json" > "$TMP/vocabulary.json"
  python3 -c 'import json,sys; open(sys.argv[2],"w").write(json.dumps(json.load(open(sys.argv[1])),indent=2)+"\n")' \
    "$TMP/vocabulary.json" "$contract/vocabulary.json"
  tool pin >/dev/null
}
add_error_code() { edit_vocabulary ".errorCodes[\"$1\"] = {since: \$revision}"; }
add_error_code brand_new
# Pin fills a missing since; a deprecation written as the current revision follows it.
edit_vocabulary '.errorCodes.no_since = {} | .capabilities.snapshot.deprecated = $revision'
[ "$(vocabulary .errorCodes.no_since.since)" = "$current" ] || fail 'pin did not set a missing since'
[ "$(vocabulary .revision)" = "$current" ] || fail 'pin opened a revision while the current one is unreleased'
commit 'add brand_new after the tag'
pre_freeze="$(git -C "$repo" rev-parse HEAD)"
printf '0.34.0 a b direct\n' >> "$repo/dev/e2e/published-upgrade-baselines.tsv"
tool verify 2>"$TMP/stale.err" && fail 'verify accepted an unfrozen published release'
grep -Fq 'published release 0.34.0 has no frozen contract' "$TMP/stale.err" || fail 'stale freeze refusal is missing'

# One command freezes the tag, opens the next revision for the moved branch and keeps it green.
tool freeze >/dev/null
next=$((current + 1))
[ "$(vocabulary .revision)" = "$next" ] && [ "$(vocabulary .errorCodes.brand_new.since)" = "$next" ] \
  && [ "$(vocabulary .errorCodes.no_since.since)" = "$next" ] \
  && [ "$(vocabulary .capabilities.snapshot.deprecated)" = "$next" ] \
  || fail 'freeze did not move post-tag entries and deprecations to the next revision'
grep -Fq "const ContractRevision = $next" "$repo/internal/rpc/vocabulary_gen.go" \
  || fail 'freeze did not regenerate the Go vocabulary'
[ "$(jq -c ".revisions[\"$current\"].releases" "$repo/api/yard-rpc/revisions/revisions.json")" = '["0.34.0"]' ] \
  || fail 'freeze did not record the release on its revision'
git -C "$repo" archive v0.34.0 api/yard-rpc/v1 | tar -x -C "$TMP" --strip-components=3 --one-top-level=tagged
diff -r "$TMP/tagged" "$repo/api/yard-rpc/revisions/r$current" >/dev/null || fail 'frozen snapshot differs from the tag'
tool verify || fail 'freeze left revisions that do not verify'
commit 'freeze 0.34.0'
[ "$(tool pin)" = "Yard RPC contract revision $next" ] && git -C "$repo" diff --quiet \
  || fail 'pin after freeze is not a no-op'

# A patch release on an older line ships an already released contract and maps to it; a later
# release mapped to an older revision is refused, as by the Go gate.
git -C "$repo" tag v0.32.1 v0.32.0
tool freeze --version 0.32.1 >/dev/null || fail 'freeze refused a patch release on an older line'
[ "$(jq -c '.revisions["1"].releases' "$repo/api/yard-rpc/revisions/revisions.json")" = '["0.32.0","0.32.1"]' ] \
  || fail 'the older-line patch release is not on its revision'
tool verify || fail 'the older-line patch release does not verify'
commit 'freeze 0.32.1'
git -C "$repo" tag v0.34.1 v0.32.0
tool freeze --version 0.34.1 2>"$TMP/order.err" && fail 'freeze mapped a later release to an older revision'
grep -Fq 'older than the revision of an earlier release' "$TMP/order.err" || fail 'release order refusal is missing'
git -C "$repo" diff --quiet || fail 'a refused freeze changed files'

# Fetching a missing tag never turns a complete clone shallow.
git clone -q "$repo" "$TMP/clone"
git -C "$TMP/clone" tag -d v0.33.0 >/dev/null
python3 -B "$TMP/clone/dev/rpc-contract-revision.py" verify --fetch origin || fail 'verify --fetch failed in a full clone'
[ "$(git -C "$TMP/clone" rev-parse --is-shallow-repository)" = false ] || fail 'verify --fetch made a full clone shallow'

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

# A rewritten snapshot with a matching pin, or a release remapped to another revision, is refused.
printf ' ' >> "$repo/api/yard-rpc/revisions/r1/README.md"
python3 - "$repo/api/yard-rpc/revisions/revisions.json" "$repo/dev/rpc-contract-revision.py" <<'PY'
import importlib.util, json, pathlib, sys
spec = importlib.util.spec_from_file_location("tool", sys.argv[2]); tool = importlib.util.module_from_spec(spec)
spec.loader.exec_module(tool)
path = pathlib.Path(sys.argv[1]); root = path.parents[3]
manifest = json.loads(path.read_text())
manifest["revisions"]["1"]["sha256"] = tool.tree_digest(tool.directory_files(path.parent / "r1"))
tool.save(root, manifest)
PY
tool verify 2>"$TMP/tamper.err" && fail 'verify accepted a rewritten released snapshot'
grep -Fq 'revision 1: the v0.32.0 contract differs from the pinned revision' "$TMP/tamper.err" \
  || fail 'tampered snapshot refusal is missing'
grep -Eq '[0-9a-f]{64}' "$TMP/tamper.err" && fail 'verify printed a digest'
git -C "$repo" checkout -q -- api/yard-rpc
python3 - "$repo/api/yard-rpc/revisions/revisions.json" <<'PY'
import json, pathlib, sys
path = pathlib.Path(sys.argv[1]); manifest = json.loads(path.read_text())
manifest["revisions"]["1"]["releases"].append(manifest["revisions"]["2"].pop("releases").pop())
path.write_text(json.dumps(manifest))
PY
rm -r "$repo/api/yard-rpc/revisions/r2"
tool verify 2>"$TMP/remap.err" && fail 'verify accepted a release remapped to another revision'
grep -Fq 'revision 1: the v0.33.0 contract differs from the pinned revision' "$TMP/remap.err" \
  || fail 'remapped release refusal is missing'
printf 'rpc-contract-revision: freeze, in-flight conflict and tag verification pass\n'
