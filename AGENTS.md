# AGENTS.md

Ask before changing the cache format.

## Analyzer changes

Before adding or extending a check, compare it with the simpler version on
the same revisions of representative projects. Show which findings or
checked edits it adds, which it loses, any false positives, and the change
in runtime. Keep new machinery ONLY when that evidence justifies its cost.
Use temporary comparisons outside the repository.

## Release

- Releases are Go module tags. Tag only a commit that passed the full health
  gate; push the tag and check the remote tag resolves to that commit.
- Untagged commits never become `@latest`. Install with
  `go install github.com/manuel-huez/slopelint/cmd/slopelint@<tag>`; if a proxy
  returns an older tag, retry with `GOPROXY=direct`.
- Update every active install (`~/.local/bin/slopelint`,
  `$(go env GOPATH)/bin/slopelint`; set `GOBIN` per destination). Check each with
  `go version -m`, compare SHA-256 hashes, and run it on this repository.
