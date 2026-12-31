package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/giovdk21/git-broker-mcp/internal/acl"
	"github.com/giovdk21/git-broker-mcp/internal/audit"
	"github.com/giovdk21/git-broker-mcp/internal/forge"
	"github.com/giovdk21/git-broker-mcp/internal/gitx"
	"github.com/giovdk21/git-broker-mcp/internal/repos"
)

// DoctorInput optionally names one repo to check specifically (the agent's
// linked repo). Empty produces only the aggregated lines.
type DoctorInput struct {
	Repo string `json:"repo,omitempty" jsonschema:"Optional repo ID (as list_repos advertises) to check specifically — pass the linked repo of the current project. Empty checks only the aggregated lines."`
}

// Doctor check statuses.
const (
	// DoctorPass and DoctorFail are broker-verified results.
	DoctorPass = "pass"
	DoctorFail = "fail"
	// DoctorSkip marks a check that does not apply to this token's grants
	// (no repos of that kind in scope, no executor configured).
	DoctorSkip = "skip"
	// DoctorAgent marks a client-side line the AGENT fills in its summary
	// to the user; the broker cannot see the client.
	DoctorAgent = "agent"
)

// Origin failure classes — hardcoded labels classified server-side from the
// exit code and stderr patterns; raw subprocess output is never emitted
// (threat model G8).
const (
	classAuth    = "authentication rejected"
	classNetwork = "network unreachable"
	classTimeout = "timed out"
	classGeneric = "origin check failed"
)

// DoctorCheck is one line of the provisioning checklist. The checklist has a
// fixed set of lines (one per check type) whose count never varies with the
// operator's repos or config. Detail is always a hardcoded message: no raw
// subprocess output, origin URLs, or host paths ever reach the client.
type DoctorCheck struct {
	Name   string `json:"name"`   // fixed id: "broker_home", "origin_https", "forge_auth_github", "linked_repo", "client_skill", …
	Status string `json:"status"` // pass | fail | skip | agent
	Needed bool   `json:"needed"` // false = fine to fail: not required by this token's grants
	Detail string `json:"detail"` // hardcoded operator/agent-readable message
}

// DoctorOutput is the doctor checklist.
type DoctorOutput struct {
	Checks []DoctorCheck `json:"checks"`
}

// doctorCacheTTL is how long one token's doctor result is cached per repo
// argument. Each run spends subprocess time (network timeouts against
// configured origins), so repeated calls within the TTL return the cached
// checklist instead of pinning host subprocesses; runs are also serialized
// per token. Var so tests can shrink it; <= 0 disables caching.
var doctorCacheTTL = time.Minute

type doctorCacheEntry struct {
	out DoctorOutput
	at  time.Time
}

// doctor returns the doctor tool handler for one token. Checks cover only
// repos granted to this token (threat model W4: confidentiality between
// tokens) plus broker-wide booleans about the broker's own health.
func doctor(d *Deps, tokenID string) mcp.ToolHandlerFor[DoctorInput, DoctorOutput] {
	var mu sync.Mutex
	cache := map[string]doctorCacheEntry{}
	return func(ctx context.Context, req *mcp.CallToolRequest, in DoctorInput) (*mcp.CallToolResult, DoctorOutput, error) {
		mu.Lock()
		defer mu.Unlock()
		if doctorCacheTTL > 0 {
			if e, ok := cache[in.Repo]; ok && time.Since(e.at) < doctorCacheTTL {
				return nil, e.out, nil
			}
		}
		out := runDoctorChecks(ctx, d, tokenID, in)
		cache[in.Repo] = doctorCacheEntry{out: out, at: time.Now()}
		return nil, out, nil
	}
}

// doctorAudit records one per-repo (or per-host) detail event in the audit
// log — an operator-only asset — so the operator can find which repo failed
// while the client-visible output stays aggregated and generic. Only the
// hardcoded class label is recorded, never raw subprocess output.
func (d *Deps) doctorAudit(tokenID, repoID, check, status, class string) {
	if d.Audit == nil {
		return
	}
	params := map[string]any{"check": check}
	if class != "" {
		params["class"] = class
	}
	d.Audit.Log(audit.Event{Token: tokenID, Repo: repoID, Tool: "doctor", Status: status, Params: params})
}

// runDoctorChecks executes the checklist. All subprocess work goes through
// the hardened executors (broker HOME credentials, BatchMode ssh, no
// prompting, timeouts) and targets only configured origins — never
// client-supplied hosts. The output is a fixed set of aggregated lines.
func runDoctorChecks(ctx context.Context, d *Deps, tokenID string, in DoctorInput) DoctorOutput {
	var out DoctorOutput
	add := func(name, status string, needed bool, detail string) {
		out.Checks = append(out.Checks, DoctorCheck{Name: name, Status: status, Needed: needed, Detail: detail})
	}

	// Repos this token can read — the only repos doctor may touch.
	var granted []repos.Repo
	if d.Scanner != nil && d.ACL != nil {
		for _, r := range d.Scanner.Repos() {
			if d.ACL.Tier(tokenID, r.ID).Allows(acl.TierRead) {
				granted = append(granted, r)
			}
		}
	}

	// 1. broker_home (the git version floor is enforced at serve startup,
	// so a running broker has already passed it — not re-checked here).
	if d.Git == nil {
		add("broker_home", DoctorSkip, false, "no git executor configured on this broker")
	} else if _, err := os.Stat(d.Git.Home); err != nil {
		add("broker_home", DoctorFail, true, "broker HOME is missing — run `git-broker-mcp init` to provision it")
	} else if err := gitx.CheckPerms(d.Git.Home); err != nil {
		// CheckPerms' error text embeds the host path — never echo it.
		add("broker_home", DoctorFail, true, "broker HOME permissions are too open (POSIX: group/other must be zero); fix with chmod 700")
	} else {
		add("broker_home", DoctorPass, true, "broker HOME exists with correct permissions")
	}

	// ssh remotes in scope (mechanism only — no subprocess needed).
	sshSeen := false
	for _, r := range granted {
		if r.Origin != "" && originMechanism(r.Origin) == "ssh" {
			sshSeen = true
			break
		}
	}

	// 2. ssh_known_hosts.
	switch {
	case !sshSeen:
		add("ssh_known_hosts", DoctorSkip, false, "no ssh remotes among this token's repos")
	case d.Git == nil:
		add("ssh_known_hosts", DoctorSkip, false, "no git executor configured on this broker")
	default:
		kh := filepath.Join(d.Git.Home, ".ssh", "known_hosts")
		if fi, err := os.Stat(kh); err != nil || fi.Size() == 0 {
			add("ssh_known_hosts", DoctorFail, true, "known_hosts missing or empty in the broker HOME — ssh remotes fail closed under BatchMode; provision it per docs/provisioning.md")
		} else {
			add("ssh_known_hosts", DoctorPass, true, "known_hosts present in the broker HOME")
		}
	}

	// 3-5. origin connectivity, aggregated per mechanism over the granted
	// repos. pass = all in scope pass, skip = none in scope, fail = any
	// fails (without naming which — per-repo detail is in the audit log).
	type agg struct {
		total  int
		failed int
		class  string // first failure class seen
	}
	aggs := map[string]*agg{"https": {}, "ssh": {}, "local": {}}
	if d.Git != nil {
		for _, r := range granted {
			if r.Origin == "" {
				continue
			}
			mech := originMechanism(r.Origin)
			a := aggs[mech]
			a.total++
			// ls-remote through the same redacting wrapper fetch/push use:
			// broker HOME credentials, BatchMode ssh, no prompting.
			if _, err := d.gitTimeout(ctx, r, d.Git.FetchTimeout, "ls-remote", "origin"); err != nil {
				class := classifyOriginError(err)
				a.failed++
				if a.class == "" {
					a.class = class
				}
				d.doctorAudit(tokenID, r.ID, "origin_"+mech, "error", class)
			} else {
				d.doctorAudit(tokenID, r.ID, "origin_"+mech, "ok", "")
			}
		}
	}
	emitOrigin := func(mech string) {
		a := aggs[mech]
		name := "origin_" + mech
		switch {
		case d.Git == nil:
			add(name, DoctorSkip, false, "no git executor configured on this broker")
		case a.total == 0:
			add(name, DoctorSkip, false, "no "+mechLabel[mech]+" origins among this token's repos")
		case a.failed > 0:
			add(name, DoctorFail, true, originFailDetail(mech, a.class))
		default:
			add(name, DoctorPass, true, originPassDetail(mech))
		}
	}
	emitOrigin("https")
	emitOrigin("ssh")
	emitOrigin("local")

	// 6-7. forge CLI discovery + auth, one fixed line per forge, aggregated
	// over the distinct origin hosts of this token's repos of that forge.
	for _, f := range []repos.Forge{repos.ForgeGitHub, repos.ForgeGitLab} {
		cli, ok := forge.CLIFor(f)
		if !ok {
			continue
		}
		name := "forge_auth_" + string(f)
		var hosts []string
		hostRepo := map[string]repos.Repo{}
		n, merge := 0, false
		for _, r := range granted {
			if r.Forge != f {
				continue
			}
			n++
			if d.ACL.Tier(tokenID, r.ID).Allows(acl.TierMerge) {
				merge = true
			}
			if r.Host != "" {
				if _, seen := hostRepo[r.Host]; !seen {
					hostRepo[r.Host] = r
					hosts = append(hosts, r.Host)
				}
			}
		}
		switch {
		case n == 0:
			add(name, DoctorSkip, false, "no "+string(f)+" repos among this token's repos")
		case d.Forge == nil:
			add(name, DoctorFail, merge, string(cli)+" executor not configured on this broker")
		case !d.Forge.Available(cli):
			add(name, DoctorFail, merge, fmt.Sprintf("%s binary not found on the host (set forge.%s_binary to an absolute path)", cli, cli))
		default:
			failed := false
			for _, h := range hosts {
				r := hostRepo[h]
				if err := d.Forge.AuthStatus(ctx, r, cli); err != nil {
					failed = true
					d.doctorAudit(tokenID, r.ID, name, "error", "auth check failed")
				} else {
					d.doctorAudit(tokenID, r.ID, name, "ok", "")
				}
			}
			if failed {
				add(name, DoctorFail, merge, fmt.Sprintf("%s authentication check failed for one or more %s hosts in scope — run `%s auth login` on the broker host (or point forge.%s_config_dir at a provisioned config dir); see the audit log for detail", cli, f, cli, cli))
			} else {
				add(name, DoctorPass, merge, fmt.Sprintf("%s authenticated for all %s host(s) in scope", cli, f))
			}
		}
	}

	// 8. linked_repo — the optional repo argument (the agent's linked
	// project). skip when no repo is passed, keeping the line count fixed.
	if in.Repo == "" {
		add("linked_repo", DoctorSkip, false, "no linked repo passed — agent: if this project is linked, pass its repo ID in the repo argument to check that repo specifically")
	} else {
		var lr *repos.Repo
		for i := range granted {
			if granted[i].ID == in.Repo {
				lr = &granted[i]
				break
			}
		}
		switch {
		case lr == nil:
			add("linked_repo", DoctorSkip, false, "linked repo not accessible to this token — see list_repos for granted repos")
		case lr.Origin == "":
			add("linked_repo", DoctorSkip, false, fmt.Sprintf("linked repo %s has no origin remote — local-only repo", lr.ID))
		case d.Git == nil:
			add("linked_repo", DoctorSkip, false, "no git executor configured on this broker")
		default:
			mech := originMechanism(lr.Origin)
			if _, err := d.gitTimeout(ctx, *lr, d.Git.FetchTimeout, "ls-remote", "origin"); err != nil {
				class := classifyOriginError(err)
				d.doctorAudit(tokenID, lr.ID, "linked_repo", "error", class)
				add("linked_repo", DoctorFail, false, fmt.Sprintf("linked repo %s: %s — see the broker audit log on the host for detail", lr.ID, class))
			} else {
				d.doctorAudit(tokenID, lr.ID, "linked_repo", "ok", "")
				if mech == "local" {
					add("linked_repo", DoctorPass, false, fmt.Sprintf("linked repo %s: local-path origin readable", lr.ID))
				} else {
					add("linked_repo", DoctorPass, false, fmt.Sprintf("linked repo %s: origin reachable and authenticated over %s", lr.ID, mech))
				}
			}
		}
	}

	// 9-10. client-side lines the agent fills in (the broker cannot see the
	// client). The skill line is binary from the agent's viewpoint — it
	// cannot see whether a skill is installed-but-disabled — while the link
	// line distinguishes three states because the agent can read the link
	// file itself.
	add("client_skill", DoctorAgent, false, "agent-reported: report whether the git-broker-client skill is active in this client (pass) or not active — not installed or disabled in the harness (fail — point the user to the README install/enable step)")
	add("client_link", DoctorAgent, false, "agent-reported: report which applies — linked and enabled (.git-broker-mcp.local.json enabled: true → pass); present but opted out (enabled: false → fail, respect the opt-out); no link file (fail — offer the one-time linking flow)")
	return out
}

// mechLabel maps an origin mechanism to its human label.
var mechLabel = map[string]string{"https": "https", "ssh": "ssh", "local": "local-path"}

// originMechanism labels the transport of an origin URL without echoing
// the URL itself — origins are operator-configured and may embed
// credentials in userinfo.
func originMechanism(origin string) string {
	lower := strings.ToLower(strings.TrimSpace(origin))
	switch {
	case strings.HasPrefix(lower, "http://"), strings.HasPrefix(lower, "https://"):
		return "https"
	case strings.HasPrefix(lower, "ssh://"), strings.HasPrefix(lower, "git+ssh://"):
		return "ssh"
	case strings.Contains(lower, "@"): // scp-like syntax: [user@]host:path
		return "ssh"
	default:
		return "local"
	}
}

// classifyOriginError maps an executor error to a hardcoded failure class.
// The raw error text is read only here, server-side, and never emitted.
func classifyOriginError(err error) string {
	var gerr *gitx.Error
	if !errors.As(err, &gerr) {
		return classGeneric
	}
	switch gerr.Code() {
	case gitx.CodeTimeout, gitx.CodeCancelled:
		return classTimeout
	case gitx.CodeBinaryNotFound:
		return classGeneric
	}
	s := strings.ToLower(gerr.Stderr() + " " + gerr.Message())
	switch {
	case doctorContainsAny(s, "permission denied", "publickey", "authentication failed", "could not read username", "invalid credentials", "access denied", "unauthorized", "bad credentials", "401", "403"):
		return classAuth
	case doctorContainsAny(s, "could not resolve host", "failed to connect", "connection refused", "network is unreachable", "no route to host", "connection timed out", "unable to access"):
		return classNetwork
	default:
		return classGeneric
	}
}

// doctorContainsAny reports whether s contains any of the needles.
func doctorContainsAny(s string, needles ...string) bool {
	for _, n := range needles {
		if strings.Contains(s, n) {
			return true
		}
	}
	return false
}

// originFailDetail returns the hardcoded client-visible message for an
// aggregated origin failure. No repo IDs, URLs, or subprocess text.
func originFailDetail(mech, class string) string {
	switch mech {
	case "https":
		switch class {
		case classAuth:
			return "one or more https origins rejected authentication — check the forge host credential in the broker HOME (docs/provisioning.md)"
		case classNetwork:
			return "one or more https origins unreachable — check network/DNS reachability of the forge host"
		case classTimeout:
			return "one or more https origin checks timed out — check network to the forge host"
		default:
			return "one or more https origin checks failed — see the broker audit log on the host for per-repo detail"
		}
	case "ssh":
		switch class {
		case classAuth:
			return "one or more ssh origins rejected authentication — check ssh keys in the broker HOME (docs/provisioning.md)"
		case classNetwork:
			return "one or more ssh origins unreachable — check network to the forge host and known_hosts in the broker HOME"
		case classTimeout:
			return "one or more ssh origin checks timed out — check network to the forge host"
		default:
			return "one or more ssh origin checks failed — see the broker audit log on the host for per-repo detail"
		}
	default: // local
		return "one or more local-path origin checks failed — see the broker audit log on the host for per-repo detail"
	}
}

// originPassDetail returns the hardcoded message for an aggregated pass.
func originPassDetail(mech string) string {
	if mech == "local" {
		return "all local-path origins in scope readable"
	}
	return "all " + mech + " origins in scope reachable and authenticated"
}
