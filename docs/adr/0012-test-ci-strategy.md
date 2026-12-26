# 0012 — Test & CI strategy: fully offline, full suite on every push

- Status: accepted
- Date: 2026-12-26

## Context

The broker's correctness and security properties are behavioral — subprocess
isolation, ACL boundaries, data-plane capability semantics — and must be
verified continuously on all target OSes, without network access, live forges,
or real credentials.

## Decision

- **Test tiering:** unit tests + git-free parser fixture tests (recorded
  porcelain-v2 / log / patch output strings) run everywhere, including `-short`
  mode. Real-git integration + e2e tests are **fully offline** (remotes are
  local bare repos in `t.TempDir()`; no network at any tier) and run in full
  mode. `-short` exists only as a local quick-run convenience; CI runs the full
  suite on every push/PR across all three OSes. No pre-release differentiation
  in CI.
- **Fake forge CLIs:** `internal/forge/fakecli` turns the test binary into a
  scripted fake `gh`/`glab` (response files + recorded argv/env) — forge tests
  need no real CLIs, network, or credentials.
- **Drift guards:** `internal/tools/harness_e2e_test.go` runs
  `docs/reference-harness.py` through the full client loop
  (`TestReferenceHarnessEndToEnd`) and the skill's `put`/`get` CLIs against real
  minted capability URLs (`TestSkillHarnessPutGet`) as part of the `go test`
  CI step on all OSes — tool-schema or capability-URL drift fails CI instead of
  rotting the scripts silently.
- **CI gates:** gofmt, `go vet`, the full test suite, and build on the OS
  matrix.
- **Dependency age gate** (`cmd/dep-age-gate`): fails CI on any pinned module
  released less than 14 days ago (the Go equivalent of pnpm's
  `minimumReleaseAge`; timestamps from the module proxy `.info` endpoints;
  unresolvable modules warn + skip). Reviewed exceptions live in
  `dep-age-gate.allow` (`module@version until=YYYY-MM-DD`) and expire
  automatically.
- **Releases:** GoReleaser, cross-compiled static binaries (`CGO_ENABLED=0`);
  suffix tags (e.g. `-rc.1`) mark pre-releases; the changelog is
  commit-message-only.

## Alternatives considered

- **Network-dependent e2e against live forges** — rejected: non-hermetic and
  credential-dependent; local bare repos plus fake CLIs cover the same ground
  offline.
- **Gating the full suite to pre-release runs only** — rejected: CI runs
  everything on every push; `-short` is a local convenience, not a CI tier.

## Consequences

- Developer workflow is documented in the README (`go test ./...`,
  `go test -short ./...`, `go vet ./...`).
- New tools must come with tests at the appropriate tier: parser fixtures for
  formats, offline real-git integration/e2e for behavior, and drift guards
  whenever a script or skill implements the client contract.
