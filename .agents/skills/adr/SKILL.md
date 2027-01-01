---
name: adr
description: Load when creating, amending, or superseding an Architecture Decision Record (docs/adr/NNNN-*.md) in git-broker-mcp, or when asked about ADR conventions, numbering, or status values. Carries the ADR conventions and the template (references/template.md).
metadata:
  internal: "true"
---

# ADR

Follows the agentskills.io SKILL.md convention; also loadable by Vibe from
`.agents/skills/` (project scope). ADRs for this repo are managed via this
skill — `docs/adr/README.md` holds only the index and points here.

## When to write an ADR

Write an ADR for an architectural decision — the **why** behind a choice
(trust boundaries, identity models, wire formats, retention policies), not
for bug fixes or routine changes. One file per decision. If a decision
changes, write a NEW ADR that supersedes the old one; never edit a pushed
ADR's decision.

## Procedure

1. **Pick the number.** Next unused zero-padded number from the index in
   `docs/adr/README.md` (numbers are never reused).
2. **Start from the template.** Read `references/template.md` (relative to
   this skill directory) and copy its structure: title `# NNNN — Short
   title`, `- Status:` / `- Date:` lines, then Context, Decision,
   Alternatives considered, Consequences.
3. **Write the file** at `docs/adr/NNNN-short-slug.md` (zero-padded number,
   lowercase hyphenated slug).
4. **Follow the conventions below** — especially self-containedness.
5. **Add the index row** in `docs/adr/README.md` (number, title, status).

## Conventions

- **Status line** has exactly two values: `accepted` (written once, at
  creation) and `superseded by NNNN`. The only edit ever made to a pushed
  accepted ADR is flipping its status line to `superseded by NNNN` (sole
  exception: an explicit maintainer-authorized edit — see Immutability).
- **Immutability:** a pushed accepted ADR never changes — a changed decision
  always means a NEW ADR that supersedes the old one. An unpushed ADR may
  simply be edited in place, with no marking: git history already records
  draft edits. The sole exception to pushed-file immutability is an edit the
  maintainer explicitly authorizes (e.g. adding missing context that does
  not change the decision); record it as an explicit maintainer-authorized
  exception in these conventions — the pre-push amendment label is retired.
- **Self-contained:** an accepted ADR never changes, so everything a reader
  needs to understand the decision — context, rationale, alternatives,
  consequences — must be stated in the ADR itself. Do not defer any of that
  to documents that can change over time (`README.md`,
  `docs/known-limitations.md`, `docs/configuration.md`, …): they can be
  edited or removed while the ADR stays frozen, silently rewriting the
  record. References to other ADRs are fine (they are immutable too).
  Convenience pointers to operational docs are acceptable only when the ADR
  remains fully understandable without them.
- **What/why split:** the what is locked in by tests and the docs; the ADR
  records the why. Keep ADRs short.
- Cross-reference other ADRs as `[0005](0005-four-tier-acl.md)`.

## Template

`references/template.md` — copy it when starting a new ADR.
