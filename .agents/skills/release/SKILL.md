---
name: release
description: Cut a git-broker-mcp release or pre-release — validate locally with GoReleaser, tag, push, wait for the release workflow, then prepend a curated "New in this release" summary to the published release body while keeping GoReleaser's changelog list at the bottom. Load when the user asks to tag, publish, or cut a release.
metadata:
  internal: "true"
---

# Release

Follows the agentskills.io SKILL.md convention; also loadable by Vibe from
`.agents/skills/` (project scope).

## Pipeline

1. **Suggest and confirm the version with the user.** Derive a suggestion
   from the latest tag (`git tag --sort=-v:refname | head -1` or
   `gh release list --limit 1`): if it is a pre-release (suffix `-rc.N`,
   `-beta.N`, `-alpha.N`), propose the next suffix number (e.g. `rc.1` →
   `v0.1.0-rc.2`) and mention the stable version (`v0.1.0`) as the
   alternative; if it is stable, propose a patch bump (e.g. `v0.1.0` →
   `v0.1.1`) and ask whether a minor/major bump is intended instead.
   Check for commits since the latest tag (`git log <tag>..HEAD --oneline`) —
   no new commits means there is nothing to release. Never invent a version;
   always get the user's confirmation before tagging. Derive the expected
   release type from the tag: a pre-release suffix means GitHub pre-release;
   a plain semver tag means stable.
2. **Pre-flight — all must pass before tagging:**
   - Working tree clean, on `master`, HEAD pushed to `origin/master`.
   - CI green on HEAD: `gh run list --limit 1`.
   - `goreleaser check` (install locally if missing:
     `go install github.com/goreleaser/goreleaser/v2@v2.20.6`). The version is
     pinned to match `.github/workflows/release.yml`; when updating, bump both
     and prefer releases at least 14 days old.
   - Dry-run the release body and inspect it:
     `goreleaser release --clean --skip=publish,announce,validate`, then read
     `dist/CHANGELOG.md`. Do NOT use `--snapshot` for this — snapshot mode
     skips the changelog pipe. Delete `dist/` afterwards (it is gitignored).
3. **Tag** the verified HEAD: `git tag -a <version> -m "<version>"`.
   **Ask the user before pushing the tag** — pushing triggers the release
   workflow and publishes a public release.
4. **Push the tag** (`git push origin <version>`) and wait for the release
   workflow to finish: `gh run list --workflow=release.yml`, then
   `gh run watch <id>` (or poll `gh run view <id> --json status,conclusion`).
   **Verify the release type matches the tag**:
   `gh release view <version> --json isPrerelease` — a suffix tag must show
   `true`, a plain tag `false`. GoReleaser's default is `prerelease: false`,
   so a mismatch means the config regressed: fix a suffix tag with
   `gh release edit <version> --prerelease` (and the reverse via
   `gh api -X PATCH repos/{owner}/{repo}/releases/<id> -f prerelease=false`),
   then report the discrepancy.
5. **Curate the release body:**
   - Fetch what GoReleaser published:
     `gh release view <version> --json body -q .body`.
   - Generate a short "New in this release" summary locally from
     `git log <base>..<tag> --format=%s`; the base range, content filter, and
     wording rules are defined in Conventions. A handful of highlight
     bullets — not a commit dump. Never include author names or emails.
   - Compose `notes.md`: a `## New in this release` section with the summary,
     then a `## What's Changed` section containing GoReleaser's changelog
     entries verbatim at the bottom. GoReleaser's list spans only the commits
     since the immediately previous tag, so for a stable tag after a
     pre-release series it can be empty or partial — that is expected; the
     curated summary above is the authoritative overview.
   - Apply: `gh release edit <version> --notes-file notes.md`, then verify
     with `gh release view <version>`.
6. **Report** the tag, the release URL, and the summary that was applied.

## Conventions

- Pre-release tags carry a suffix (`-rc.N`, `-beta.N`); `.goreleaser.yaml`
  sets `release.prerelease: auto`, so suffix tags publish as GitHub
  pre-releases and plain tags as stable releases.
- The changelog format is message-only (`changelog.format: "{{ .Message }}"`)
  — no SHAs, no author names/emails, `^gofmt:` commits filtered out. Keep it
  that way: the curated summary goes on top, the GoReleaser list stays at the
  bottom.
- Summary base range: a pre-release tag uses the previous tag of any kind; a
  stable tag uses the previous stable tag — the latest plain-semver tag
  without a pre-release suffix, e.g.
  `git tag --sort=-v:refname | grep -E '^v?[0-9]+\.[0-9]+\.[0-9]+$' | head -1`.
  When there is no usable base tag (no previous tag at all, or no stable tag
  yet for a stable release), use the full history (`git log --format=%s`).
- Summary content: user-perspective highlights only. Include new user-facing
  features (tools, commands, subcommands, skills, integrations), major bug
  fixes, backward-compatibility breaks relative to the previous stable
  release, and major decisions or known-limitation changes that affect end
  users. Exclude under-the-hood changes (error-handling hardening, resource
  bounds, internal ID/format changes, refactors), docs-only changes, minor
  tweaks to project-shipped skills or prompts, CI/build/release-tooling
  changes, and minor bug fixes. Omit any category with nothing to report
  (e.g. no breaking changes when there is no previous stable release) — no
  empty sections and no "none" placeholder bullets.
- Summary wording: write bullets as facts of the new release, not deltas from
  pre-releases — avoid "now", "no longer", "removed", "are now" when the
  change only happened between pre-releases and never shipped in a stable
  release; state the capability or decision as-is. Call out breaking changes
  only when they break relative to the previous stable release, not a
  pre-release.
- Releases are cut with GoReleaser from `.goreleaser.yaml`; the workflow is
  `.github/workflows/release.yml` (fires on `v*` tags).
