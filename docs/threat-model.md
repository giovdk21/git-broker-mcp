# Threat model: git-broker-mcp
<!-- threat-model-format: 1 -->

Deeper context for security-relevant decisions lives in the ADR log
(`docs/adr/`, index in `docs/adr/README.md`); each `Not wanted` entry
below cites its source ADR.

## System

Git-broker-mcp is an MCP server ("broker") that runs on the operator's
machine and lets AI agents work on the operator's local git clones under
per-token permissions. Agents connect over HTTP with bearer tokens; bulk
data (patches, archives, file contents) moves over single-use, short-lived
capability URLs on a separate data plane. The operator provisions and
configures the broker locally (`init`, `config`, `serve`). Deployment
facts: trusted LAN; several tokens may share one broker with one agent per
repo at a time, different agents on different repos, a token determines
permissions only (ADR 0017); a reverse proxy is optional
(`docs/reverse-proxy.md`). (assumed) host OS mix, whether a proxy is
actually deployed, and real multi-token usage patterns are not known to
the repository. Client-side harness scripts ship in `skills/` and run on
the operator's workstation; `docs/reference-harness.py` is example code
(an optional README step), not a working surface (N13). Tests and tooling
do not ship in the release binaries.

## Principals

- P1 remote agent holding a bearer token or a stolen capability URL:
  controls tool-call inputs, patch and archive payloads, capability URLs,
  session IDs. Trusted for: only what its token's tier (read < commit <
  push < merge) and per-repo grants allow.
- P2 unauthenticated LAN peer: controls raw HTTP requests to the MCP and
  data-plane endpoints. Trusted for: nothing.
- P3 reverse proxy, when deployed: controls TLS termination, the
  X-Forwarded-For header, and the source IP the broker sees. Trusted for:
  transport only; trusting X-Forwarded-For stays an open question
  (ADR 0017).
- P4 local operator: controls config.json, scan roots, origin URLs, host
  repos, and the CLI. Trusted for: everything on the host.

## Assets

- A1 host git repositories (worktree + .git): integrity and availability.
- A2 origin repositories, reached with forge credentials that the push and
  merge tiers spend.
- A3 token secrets in config.json (mode 0600).
- A4 audit log: the accountability record of every operation.
- A5 host resources: disk, memory, CPU, file descriptors.

## Wanted

- W1 a client writes outside its granted repo (path traversal, symlink
  escape, .git or .gitmodules writes). Where: S3, S4. Why: host compromise
  beyond the grant.
- W2 a client acts above its token's tier or reuses another token's
  session. Where: S1. Why: permission boundary between tokens.
- W3 one request grows shared resource use beyond the documented caps
  (bodies, streams, sessions, capability slots, archive floods). Where:
  S1, S2, S3, S4. Why: availability for other tokens.
- W4 a client reads or acts on a repo outside its grants (repo-ID
  confusion, cross-token access). Where: S1, S5. Why: confidentiality
  between tokens.
- W5 release tooling executes mutable or unpinned versions. Where: S8.
  Why: supply chain.

## Not wanted

- N1 clients behind the recommended reverse proxy share rate-limit
  buckets (same-token clients; the failed-auth budget). Reason: accepted —
  worst case is temporary 429 responses on a trusted LAN, and same-token
  sharing is rare under one-agent-per-repo. Source: `docs/reverse-proxy.md`,
  ADR 0017.
- N2 a rewritten signed commit keeps a signature that no longer verifies.
  Reason: accepted — the broker never creates signed commits, so repos
  requiring signatures are outside the target workflow; stripping the
  header was declined. Source: ADR 0015.
- N3 a mid-run audit-log write failure loses the event (stderr only).
  Reason: accepted — serve refuses to start without a writable log, and a
  mid-run failure usually means disk full. Source: `README.md` audit log
  section.
- N4 downloaded content can expand beyond the wire caps on the client.
  Reason: accepted knowing host repo content has three provenances
  (operator, origin fetches, client writes) and clone_repo has no
  provenance check; the host pays disk first for worktree content,
  per-file planting is capped on the way in, and the harm is visible,
  recoverable disk fill on the operator's own machine. Source: owner
  decision 2026-12-29, recorded here.
- N5 the identity rewrite also re-authors the operator's hand-made
  commits. Reason: accepted — convenience tool, plan-first with a backup
  ref, now opt-in gated. Source: ADR 0015, ADR 0020.
- N6 the 14-day dependency-age rule is only checked manually when an
  update PR arrives. Reason: accepted — the enforced controls are the
  pinned action SHAs and exact tool versions in CI; the age rule is a
  guardrail. Source: `.agents/skills/release/SKILL.md`,
  `.github/dependabot.yml`.
- N7 the identity-tools gate is left enabled and forgotten. Reason:
  accepted residual — operator-owned posture risk; the client skill and
  tool responses carry disable-when-done reminders. Source: ADR 0020.
- N8 merge-tier PR operations write branches outside the push deny rules.
  Reason: intended semantics — deny rules govern direct pushes; PR merge
  is the sanctioned write path, mirroring forge branch protection.
  Source: ADR 0016.
- N9 identity changes rely on the client's self-attested confirm flag.
  Reason: accepted — the broker cannot prompt a human, and the tools are
  opt-in gated. Source: ADR 0015, ADR 0020.
- N10 a rollback reset can discard operator hand edits made while a broker
  operation was failing on the same repo. Reason: accepted — the operator
  is trusted (P4); the precondition is narrow (same repo, same moment,
  operation fails) and recovery is via reflog and backup refs. Source:
  trusted-operator posture.
- N11 resource exhaustion bounded by the documented caps (for example
  holding both download slots indefinitely). Reason: accepted — resources
  stay capped; service degrades but remains bounded. Source: ADR 0017, V2.
- N12 four or more colluding tokens can temporarily fill the global
  capability pool. Reason: accepted — each token is capped at one quarter
  of the pool and capabilities self-heal via TTL. Source: ADR 0017.
- N13 defects in `docs/reference-harness.py`. Reason: example code — an
  optional README step for setup validation, not meant for normal work.
  Source: `README.md` section 5.
- N14 `fetch` prunes remote-tracking refs by default, narrowing
  `rewrite_unpushed_identity`'s published-set after squash/rebase merges
  plus branch deletion on origin. Reason: accepted — the abandoned commits
  are reachable from no origin branch, the rewrite is plan-first with
  explicit confirm, and `prune: false` is the per-call escape hatch.
  Source: ADR 0021.
- N15 a free-form `delete_local_branch` target would be forgeable by
  commit-tier agents (`create_branch` at the branch tip makes any
  trial-merge check pass). Reason: mitigated by design — the tool has no
  target input and anchors to `origin/<default>`; residual accepted: branches
  merged into non-default targets cannot be cleaned via the tool (v1
  limitation). Source: ADR 0022.

## Validation

- V1 a finding names the principal, the input they control, and the
  handler path to the operation.
- V2 a denial of service counts only if one request within the documented
  rate limits and caps causes unbounded resource growth; bounded
  degradation within the caps is accepted (N11).
- V3 parser and cap findings are checked with `go test ./...` on Windows
  plus the Linux cross-compile test run in WSL; attack tests must fail on
  the pre-fix code.
- V4 a finding that relies on a deployment fact not shown in the source
  needs that fact confirmed by the owner first; facts marked (assumed)
  above are not evidence.

## Surfaces

### S1 MCP endpoint
- paths: `internal/tools/*.go`, `internal/auth/*.go`, `internal/acl/*.go`, `internal/ratelimit/*.go`
- reached by: P1, P2
- input: JSON-RPC tool calls, bearer tokens, session IDs
- invariants:
  - I1 every request is bearer-authenticated before dispatch. Enforced: `internal/auth/auth.go` `Middleware`.
  - I2 every tool call checks the token's tier and repo grant before the handler runs. Enforced: `internal/tools/tools.go` `withGuard`.
  - I3 a session ID is valid only with its creating token. Enforced: `internal/tools/tools.go` `NewHandler`.
  - I4 request bodies have a read deadline and sessions idle-expire. Enforced: `internal/tools/tools.go` `withReadDeadline`.
  - I5 authenticated requests are rate-limited per token, failed auth per IP. Enforced: `internal/ratelimit/ratelimit.go` `Limiter`.
  - I27 doctor returns only fixed, hardcoded, aggregated check results — never raw subprocess output, origin URLs, or host paths; per-repo failure detail goes to the audit log (operator-only) instead. Enforced: `internal/tools/doctor.go` `runDoctorChecks`.
- sinks: tool handlers that mutate host repos or spend/read origin credentials (doctor reads them for connectivity checks).

### S2 Data plane
- paths: `internal/dataplane/*.go`
- reached by: P1, P2
- input: capability URLs, upload bodies, download requests
- invariants:
  - I6 capabilities are single-use, TTL-bound, and bound to token, repo, and operation. Enforced: `internal/dataplane/dataplane.go` `beginUpload`, `finishDownload`.
  - I7 requests are rate-limited per IP+token (valid) or per IP (invalid). Enforced: `internal/dataplane/dataplane.go` `allowRequest`.
  - I8 uploads and downloads have size, duration, and concurrency caps. Enforced: `internal/dataplane/dataplane.go` `UploadHandler`, `DownloadHandler`.
- sinks: artifact writes to the data-plane directory, artifact streaming.

### S3 Patch apply
- paths: `internal/tools/patch.go`, `internal/tools/apply.go`, `internal/tools/binary.go`
- reached by: P1
- input: patch text carried in tool calls
- invariants:
  - I9 unparseable input is rejected fail-closed by the own parser. Enforced: `internal/tools/patch.go` `parseSection`.
  - I10 write paths refuse .git and .gitmodules, case-insensitively. Enforced: `internal/tools/repo.go` `validateWritePath`.
  - I11 created symlink targets are re-validated on disk before commit. Enforced: `internal/tools/patch.go` `checkCreatedSymlinkTargets`.
  - I12 binary declared sizes (forward and reverse blocks) are capped before apply. Enforced: `internal/tools/apply.go` `checkBinaryResultCaps`.
  - I13 concurrent applies are bounded. Enforced: `internal/tools/apply.go` `acquireApplySlot`.
- sinks: `git apply`, worktree writes, commits, branch updates.

### S4 Archive import
- paths: `internal/tools/archive.go`
- reached by: P1
- input: tar.gz archives
- invariants:
  - I14 every entry path is validated before extraction. Enforced: `internal/tools/archive.go` `extractArchive` via `internal/tools/repo.go` `validateWritePath`.
  - I15 entry count and decompressed stream size are capped. Enforced: `internal/tools/archive.go` `extractArchive` (`streamCapReader`).
  - I16 imports colliding with ignored files are refused before mutation. Enforced: `internal/tools/archive.go` `checkImportCollisions`.
  - I17 rollback deletion stays inside the repo. Enforced: `internal/tools/apply.go` `removeAddedFiles`.
- sinks: extraction writes, `reset --hard`, branch checkout.

### S5 Repo discovery
- paths: `internal/repos/*.go`
- reached by: P4
- input: origin remote URLs and directory layout under scan roots
- invariants:
  - I18 repo IDs are host-qualified; reserved hosts and non-canonical encodings are refused. Enforced: `internal/repos/parse.go` `ParseOrigin`, `internal/repos/repos.go` `describe`, `isReservedHost`.
- sinks: ACL keys, forge CLI `-R` and host arguments.

### S6 Config and editor
- paths: `internal/config/*.go`, `internal/configui/*.go`
- reached by: P4
- input: config.json, editor HTTP requests (localhost only)
- invariants:
  - I19 config files must not be group/other-readable on POSIX. Enforced: `internal/config/config.go` `checkPerms`.
  - I20 unknown config fields are rejected. Enforced: `internal/config/config.go` `Load`.
  - I21 the editor binds localhost with a random path token and exits after save or idle. Enforced: `internal/configui/configui.go` `New`.
- sinks: config.json writes, including token secrets.

### S7 Provisioning and subprocesses
- paths: `internal/provision/*.go`, `internal/gitx/*.go`
- reached by: P4
- input: operator answers, host names, file paths
- invariants:
  - I22 every git and ssh subprocess runs through the hardened executor (direct argv, environment whitelist, hooks and fsmonitor disarmed, timeouts). Enforced: `internal/gitx/gitx.go` `Executor`, `internal/tools/repo.go` `disarmArgs`.
  - I23 created files and directories get POSIX permission verification. Enforced: `internal/gitx/gitx.go` `CheckPerms`.
- sinks: key and file creation, subprocess execution.

### S8 Release pipeline
- paths: `.github/workflows/*.yml`, `.github/dependabot.yml`
- reached by: P4, repo collaborators
- input: tags, workflow and dependency edits
- invariants:
  - I24 actions are pinned to commit SHAs and the release tool to an exact version. Enforced: `.github/workflows/release.yml`, `.github/workflows/ci.yml`.
- sinks: release publishing with GITHUB_TOKEN.

### S9 Client skill and harness
- paths: `skills/git-broker-client/SKILL.md`, `skills/git-broker-client/scripts/*.py`
- reached by: P1, P4
- input: broker responses and capability-URL downloads; the skill's
  instructions shaping agent behavior
- invariants:
  - I25 harness reads are streamed in bounded chunks with size ceilings and a per-operation timeout, and files are replaced only on verified success. Enforced: `skills/git-broker-client/scripts/harness.py`.
  - I26 the skill instructs the agent to confirm identity changes with the user first and to remind the operator to disable the identity-tools gate when done. Enforced: `skills/git-broker-client/SKILL.md` (instructions, not code-enforced).
- sinks: workstation file writes, disk fill; agent actions shaped by the skill's instructions.

## Global invariants

- G1 the broker never force-pushes and never rewrites published history. Enforced: `internal/tools/push.go` (no force flag exists), `internal/acl/acl.go` `CheckPush`; ADR 0003.
- G2 unparseable input is rejected fail-closed. Enforced: `internal/tools/patch.go` `parseSection`, `internal/tools/binary.go` `parseBinaryPayload`; ADR 0009.
- G3 size caps are enforced before any mutation. Enforced: `internal/tools/apply.go` `parseAllPatches`, `internal/tools/archive.go` `extractArchive`; ADR 0009.
- G4 config.json is writable only by the local operator. Enforced: `internal/configui/configui.go` `New` (localhost one-shot editor); no MCP tool writes config.
- G5 the identity tools are disabled unless the operator opted in. Enforced: `internal/tools/identity.go` `identityToolsGate`; ADR 0020.
- G6 `sync_branch` fast-forwards only: diverged branches (ahead and behind) are refused, never forced, and the worktree must be clean when the branch is checked out. Enforced: `internal/tools/sync.go`; ADR 0022.
- G7 `delete_local_branch` deletes only local refs whose content is contained in the default branch, anchored to `origin/<default>` (unforgeable by commit-tier agents); no free-form target input exists. Enforced: `internal/tools/delete.go`; ADR 0022.
- G8 no raw host subprocess output (stdout/stderr) reaches MCP clients, anywhere: tools return parsed metadata (ADR 0004) or hardcoded messages, client-bound error text never includes git stderr, and every error is constructed through `NewError`, which URL-userinfo-redacts Message + Stderr at construction (fields unexported — the compiler rejects direct construction outside gitx) so no call site can leak origin credentials to clients or the audit log. The audit log keeps the full server-side detail (stderr included) as an operator-only asset. Enforced: `internal/gitx/gitx.go` `NewError`, unexported fields, `Error()`; `internal/tools/tools.go` `withGuard`; locked by `internal/gitx/gitx_test.go` `TestErrorRedactionAtConstruction`.
