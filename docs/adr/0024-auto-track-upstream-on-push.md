# 0024 — Auto-track upstream on broker push; precise sync_branch upstream errors

- Status: accepted
- Date: 2027-01-01

## Context

Host clones are operator-placed ([0007](0007-operator-placed-clones.md)) and the
broker hardcodes `origin` for fetch/push and repo-identity derivation. Upstream
tracking config (`branch.<name>.remote` / `branch.<name>.merge`) is what
`sync_branch` ([0022](0022-branch-lifecycle-tools.md)) resolves to fast-forward
a host-local branch after a forge-side merge, and what `pull`/`verify`/`status`
report ahead/behind against. `git clone` sets it for the default branch only;
no broker flow sets it — `create_branch` does not, and `push` runs
`git push origin <sha>:refs/heads/<branch>` without `-u` (and `-u` is a no-op
with a sha refspec, verified empirically), because pushing the resolved sha
guarantees the push publishes exactly the reported sha even if the ref moves
mid-call. Clones provisioned via `git init` + `git remote add` never get it at
all.

Observed in testing: on such a clone every `sync_branch` call refuses with
"no upstream tracking ref … call fetch first" — misleading, because `fetch`
never writes `branch.*` config — and `pull`/`verify` silently skip upstream
reporting, so post-merge catch-up dead-ends mid-task. Read-tier agents can read
origin's state after a fetch via `diff`/`show_file` at remote-tracking refs,
but cannot move the host local branch (commit tier), so repair depends on
commit-tier agents or the operator.

## Decision

**Push-time auto-track, default on.** After a successful broker `push`, if the
branch's upstream is not configured, the broker sets it via
`git branch --set-upstream-to=origin/<branch> <branch>` through the hardened
executor. "Not configured" means **both** `branch.<name>.remote` and
`branch.<name>.merge` are entirely absent — verified against git semantics:
git resolves `<branch>@{upstream}` only when both keys are present, and honors
custom values when they are. Both keys present (standard or custom values) →
silent skip; exactly one key present (partial config) → skip + audit-log; the
broker never clobbers existing config. The mapping is fixed and
server-side: remote `origin`, same branch name, built from the validated branch
name; direct argv, no shell. An auto-track failure never turns a successful
push into an error — it is audit-logged instead. Every auto-track is audited
(tool `push`, `upstream_set: true`), and the push response gains `upstream_set`
(true only when the broker performed the auto-track in that call).

Default-on rather than opt-in: broker clients have no shell on the host, so
upstream tracking is load-bearing for the documented post-merge flow
(`fetch` → `sync_branch` → `pull`), not a convenience as in plain git (where
`push.autoSetupRemote` is default off and users can always run manual git).
The broker already hardcodes `origin` everywhere, so this adds no new
assumption. Applies to any branch pushed via the broker, feature branches
included — branch scope is not the security boundary (see Alternatives).

**Precise `sync_branch` upstream error.** When `rev-parse <branch>@{upstream}`
fails, the broker reads `git config --list` once and scans for the exact
`branch.<name>.remote` / `branch.<name>.merge` keys, server-side (not stderr
parsing — brittle across versions/locales; `--list` also avoids exit-code
ambiguity, since executor errors don't expose exit codes). Unless both keys are
present — absent and partial config alike, matching git's own "no upstream
configured" semantics — → a hardcoded, generic message whose only placeholder
is the client-supplied, validated branch name:
`branch %q has no upstream tracking config on the host; an operator must set it
on the host clone` (audit class `config-absent` when both keys are absent,
`config-partial` when exactly one is present). Both keys present → the existing
generic "call fetch first" message is kept (audit class
`config-present-ref-missing`). No subprocess text, URLs, or host paths reach the client
(gitx also redacts error fields at construction, threat model G8); the failure
class is audit-logged server-side ([0023](0023-doctor-provisioning-checklist.md)
pattern). The exact one-time operator command lives in the operational docs,
not in the error.

This ADR records the error-text change to the precondition quoted in
[0022](0022-branch-lifecycle-tools.md) ('tracking ref exists, else "call fetch
first"'); 0022 is pushed and immutable, so the change is recorded here rather
than by editing 0022.

## Alternatives considered

- **`sync_branch` auto-fix (opt-in `set_upstream` flag)** — complement for
  branches never published via broker push (web-UI-created branches, other
  machines pushing directly to the forge, manual host-shell pushes, retroactive
  state). Not chosen as the primary fix: push-time tracking establishes
  tracking at the moment the branch first appears on origin, which covers the
  broker workflow. Safety analysis if ever added: commit tier, explicit flag,
  ff-only/divergence/clean-worktree guards unchanged, remote-tracking refs
  unforgeable by agents, and no tool makes an authorization decision from
  `branch.*` config (`push` uses an explicit refspec + `CheckPush`;
  `rewrite_unpushed_identity` uses `HEAD --not --remotes` per
  [0015](0015-repo-local-identity-and-unpushed-rewrite.md)).
- **`push -u`** — rejected: empirically a no-op with the broker's
  `<sha>:refs/heads/<branch>` refspec.
- **Restrict auto-track to the default branch** — rejected as a security
  control: the boundary is the tier plus the ff-only/divergence guards plus
  unforgeable remote-tracking refs, not branch scope; commit tier can already
  move any local branch with arbitrary content via `apply_commits`. Open scope
  also covers release-branch targets and multi-machine workflows.
- **Opt-in operator config, default off (mirroring `push.autoSetupRemote`)** —
  rejected: broker clients have no host shell, so tracking is load-bearing, not
  a convenience; default-off would leave the dead-end in place for operators
  who don't know to enable it.
- **Auto-track inside `fetch`/`pull` (read tier)** — rejected: read tier is
  read-only on the host clone ([0005](0005-four-tier-acl.md)); writing
  `branch.*` config there breaks the tier contract.
- **Do nothing / error message only** — rejected: leaves the dead-end recurring
  on every branch that was never clone-provisioned.

## Consequences

- `push` now mutates `.git/config` on the first push of a branch (unset-only,
  idempotent, audited). Operators with scripted host provisioning should know
  their clone's config can change at runtime; documented in
  `docs/configuration.md`.
- The post-merge flow works with no operator action on broker-pushed branches:
  `fetch` → `sync_branch <target>` → `pull`. Feature branches included.
- Pre-existing untracked branches (init+remote-add clones, retroactive state)
  still need a one-time operator command on the host; documented in
  `docs/provisioning.md`, surfaced generically by the new `sync_branch` error,
  and the client skill tells agents to relay it rather than loop `fetch`.
- Branches never published via broker push remain untracked — accepted
  limitation; human/other-path responsibility per forge docs, covered when hit
  by the new error + docs note.
- Extends [0005](0005-four-tier-acl.md) and
  [0016](0016-push-rules-scope-and-merge-tier.md) without changing tier
  assignments or push rules; [0003](0003-no-force-push.md) unchanged. `push`
  stays push tier; the config write is within the commit-tier class that push
  hierarchically includes.
- Locked by tests: `write_tools_test.go` (auto-track fires only when both keys
  are absent; both-keys-present skips are silent, partial-config skips are
  audit-logged; a successful push is never turned into an error; `upstream_set`
  semantics; audit events), `sync_test.go` (fix A classification: not both keys
  present — absent or partial — → new message with class `config-absent` /
  `config-partial`; both keys present → existing message; no subprocess text in
  client output).
- Reopened only by a superseding ADR.
