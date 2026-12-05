# Grouped Spaces groups file contract

Subyard writes `~/.config/herdr-grouped-spaces/groups.json` for the
[Grouped Spaces](https://github.com/Dmitry-Borodin/herdr-grouped-spaces) Herdr mod. The contract is
the mod's `docs/groups-file.md` and `docs/groups.schema.json`. Subyard follows Herdr releases
(`config/profiles/herdr/release.env`); the mod's code and release version are outside the contract.

- `groups.schema.json`: unmodified copy of the mod's `docs/groups.schema.json` (Apache-2.0) at commit
  `c2df17c592a2a4ae7b33ca29fd0c9bc398e6c362`, SHA-256
  `017c4a7236d2047f2d89c11cdcb622a5b111592a0c102592819d97455d7c92af`. The tests validate every file
  Subyard writes against it. `herdr-mod-copy-check.yml` compares it with the mod's master weekly; to
  update, copy the file from a newer commit and record the commit and hash here.
- `subyard.golden.json`: a typical file Subyard writes, compared byte for byte by
  `TestGroupsGoldenFile`. It is the source of the mod's `tests/fixtures/writers/subyard.json`, which
  the mod's tests read on every pull request.

## Changing what Subyard writes

1. Change the code and `subyard.golden.json` on a branch.
2. First open a pull request in https://github.com/Dmitry-Borodin/herdr-grouped-spaces that updates
   `tests/fixtures/writers/subyard.json` from the new golden file.
3. Merge the Subyard change only after that pull request is merged. If the mod's reader code had to
   change to read the new output, also wait for a mod release that contains it. Link the mod pull
   request (and the release, if any) in the Subyard pull request.

Subyard writes schema 1 until the operator decides otherwise; a reader that learns a newer schema
keeps reading schema 1.
