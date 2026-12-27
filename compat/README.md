# Compatibility Baseline

`scripts/check-api-compat.sh` compares the current module with the latest
release tag using `golang.org/x/exp/cmd/apidiff`. The baseline tag is resolved
with `git describe --tags --abbrev=0 --match 'v[0-9]*' --exclude 'v*-*'`, which
skips pre-releases such as `v0.1.0-rc.1`: the list keeps its entries until the
full release. When that tag points at HEAD the script falls back to the previous
tag, since a tagged HEAD is the release itself. Set `API_BASELINE_VERSION` to
measure against a different tag.

`api-incompatibilities.txt` is the active allowlist: it records incompatible
changes, relative to the latest full release tag, that are accepted. The check
fails when apidiff reports a change the file does not contain, and when the
file contains an entry apidiff does not report. The second half keeps the list
honest across releases: once a full release is tagged it becomes the baseline, the
changes it shipped are no longer reported, and their entries must be removed
in the first commit after the tag — left behind, they would accept the same
break again if the symbol were restored and later removed. `CHANGELOG.md`
keeps the record for upgraders. The stale-entry check is skipped when
`API_BASELINE_VERSION` is set, since the list is written against the latest
tag only.

`api-incompatibilities-from-v0.0.3.txt` is the set apidiff reports against a
v0.0.3 baseline, the gate's previous baseline, kept for downstream upgraders
still coming from v0.0.3. It cannot show a symbol that was added after v0.0.3
and removed again later (`mq/redis.ErrPubSubClosed` is one; see the v0.0.8
entry in `CHANGELOG.md`), and the gate does not read it.

`behavior-changes.md` records changes that keep the same signature but change
runtime behaviour. `apidiff` cannot see those, so they are maintained by hand.

`internal/compatconsumer` is a source-level consumer fixture for the primary
public contracts and constructors. It is compiled by the normal test suite and
kept under `internal` so it does not add another public package to the module.
