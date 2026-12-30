package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/giovdk21/git-broker-mcp/internal/forge"
	"github.com/giovdk21/git-broker-mcp/internal/gitx"
	"github.com/giovdk21/git-broker-mcp/internal/repos"
)

// Merge-tier tools: the PR/MR lifecycle on GitHub and GitLab repos,
// routed host-side through internal/forge. All forge coordinates (repo slug,
// host) come from the clone's origin — clients supply only the repo ID and
// PR/MR numbers. Forge-side permission failures (the host credential lacks
// the scope) surface as forge.CodeDenied, distinct from broker ACL denials.

const (
	maxPRTitleBytes = 256
	maxPRBodyBytes  = 64 << 10
	maxPRNumber     = 1 << 30 // defensive cap; real numbers are far smaller
)

// forgeCLI resolves the repo's forge CLI, failing with forge_not_supported
// for git-only repos and forge_error when the broker has no forge executor.
func (d *Deps) forgeCLI(repo repos.Repo) (forge.CLI, error) {
	cli, ok := forge.CLIFor(repo.Forge)
	if !ok {
		return "", &gitx.Error{
			Code:    forge.CodeUnsupported,
			Message: fmt.Sprintf("repo %q has forge %q (no GitHub/GitLab origin); forge tools are not supported for git-only repos", repo.ID, repo.Forge),
		}
	}
	if d.Forge == nil {
		return "", &gitx.Error{Code: forge.CodeError, Message: "forge executor is not configured on this broker"}
	}
	return cli, nil
}

func validatePRNumber(n int) error {
	if n <= 0 || n > maxPRNumber {
		return &gitx.Error{Code: CodeInvalidArg, Message: fmt.Sprintf("number must be a positive integer, got %d", n)}
	}
	return nil
}

func validatePRTitle(title string) error {
	if title == "" {
		return &gitx.Error{Code: CodeInvalidArg, Message: "title must not be empty"}
	}
	if len(title) > maxPRTitleBytes {
		return &gitx.Error{Code: CodeInvalidArg, Message: fmt.Sprintf("title is too long (max %d bytes)", maxPRTitleBytes)}
	}
	return nil
}

func validatePRBody(body string, what string) error {
	if len(body) > maxPRBodyBytes {
		return &gitx.Error{Code: CodeInvalidArg, Message: fmt.Sprintf("%s is too long (max %d bytes)", what, maxPRBodyBytes)}
	}
	return nil
}

func validatePRState(state string) error {
	switch state {
	case "", "open", "closed":
		return nil
	}
	return &gitx.Error{Code: CodeInvalidArg, Message: fmt.Sprintf("invalid state %q: must be \"open\" or \"closed\"", state)}
}

// clipStdout caps CLI output embedded in error messages.
func clipStdout(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 300 {
		return s[:300] + "..."
	}
	return s
}

// forgeParams builds the audit params for a forge tool call, including the
// repo's forge classification (looked up host-side).
func (d *Deps) forgeParams(repoID string, extra map[string]any) map[string]any {
	params := map[string]any{}
	if r, ok := d.Scanner.Find(repoID); ok {
		params["forge"] = string(r.Forge)
	}
	for k, v := range extra {
		params[k] = v
	}
	return params
}

// ---- create_pr / create_mr ----

// CreatePRInput is the input for the create_pr and create_mr tools.
type CreatePRInput struct {
	repoInput
	Title        string `json:"title" jsonschema:"PR/MR title (required, max 256 bytes)."`
	Body         string `json:"body,omitempty" jsonschema:"PR/MR description (max 64 KiB)."`
	SourceBranch string `json:"source_branch" jsonschema:"Branch containing the changes. Must exist on the host and be pushed to the forge first (use push)."`
	TargetBranch string `json:"target_branch" jsonschema:"Branch the changes merge into. Must exist on the host."`
}

// CreatePROutput is the result of the create_pr / create_mr tools.
type CreatePROutput struct {
	Number       int    `json:"number" jsonschema:"PR/MR number."`
	Kind         string `json:"kind" jsonschema:"pr (GitHub) or mr (GitLab)."`
	Forge        string `json:"forge" jsonschema:"github or gitlab."`
	URL          string `json:"url" jsonschema:"Web URL of the created PR/MR."`
	Title        string `json:"title" jsonschema:"Echo of the title."`
	SourceBranch string `json:"source_branch" jsonschema:"Echo of the source branch."`
	TargetBranch string `json:"target_branch" jsonschema:"Echo of the target branch."`
}

// createForge builds the shared create handler. want is the forge the tool
// name is bound to (create_pr → github, create_mr → gitlab); a repo of the
// other forge is rejected with a pointer to the right tool.
func createForge(d *Deps, want repos.Forge, toolName, otherName string) mcp.ToolHandlerFor[CreatePRInput, CreatePROutput] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in CreatePRInput) (*mcp.CallToolResult, CreatePROutput, error) {
		var out CreatePROutput
		repo, err := d.findRepo(in.Repo)
		if err != nil {
			return nil, out, err
		}
		defer d.lock(repo.ID)()

		if err := validatePRTitle(in.Title); err != nil {
			return nil, out, err
		}
		if err := validatePRBody(in.Body, "body"); err != nil {
			return nil, out, err
		}
		cli, err := d.forgeCLI(repo)
		if err != nil {
			return nil, out, err
		}
		if repo.Forge != want {
			return nil, out, &gitx.Error{
				Code:    CodeInvalidArg,
				Message: fmt.Sprintf("repo %q is a %s repo; use %s instead of %s", repo.ID, repo.Forge, otherName, toolName),
			}
		}
		for _, b := range []string{in.SourceBranch, in.TargetBranch} {
			if err := d.checkBranchName(ctx, repo, b); err != nil {
				return nil, out, err
			}
			if _, err := d.resolveBranch(ctx, repo, b); err != nil {
				return nil, out, err
			}
		}

		var args []string
		switch cli {
		case forge.CLIGH:
			// --body is always passed, even when empty: gh refuses to run
			// non-interactively without it (the broker's stdin is the null
			// device and prompts are disabled), and an explicit empty body
			// skips the prompt cleanly.
			args = []string{"pr", "create", "--title", in.Title, "--head", in.SourceBranch, "--base", in.TargetBranch, "--body", in.Body}
		case forge.CLIGLab:
			// glab mr create has no --output flag: it prints the new MR's
			// web URL on stdout, which parseCreateOutput scans. --yes
			// skips the confirmation prompt; --description is always
			// passed (possibly empty) so no prompt is ever needed.
			args = []string{"mr", "create", "--title", in.Title, "--source-branch", in.SourceBranch, "--target-branch", in.TargetBranch, "--yes", "--description", in.Body}
		}
		res, err := d.Forge.Run(ctx, repo, cli, args...)
		if err != nil {
			return nil, out, err
		}
		num, url, err := parseCreateOutput(cli, res.Stdout)
		if err != nil {
			return nil, out, err
		}
		out = CreatePROutput{
			Number:       num,
			Kind:         forge.Kind(cli),
			Forge:        string(repo.Forge),
			URL:          url,
			Title:        in.Title,
			SourceBranch: in.SourceBranch,
			TargetBranch: in.TargetBranch,
		}
		return nil, out, nil
	}
}

// createOutputRE extracts the web URL and PR/MR number from a create
// command's stdout. Both CLIs print the created PR/MR's web URL (gh prints
// it as a single line; glab may print it among other lines), so the whole
// output is scanned line by line.
var createOutputRE = regexp.MustCompile(`https?://\S+?/(?:pull|merge_requests)/(\d+)`)

// parseCreateOutput extracts the number and URL from a create command's
// output by scanning for the forge web URL.
func parseCreateOutput(cli forge.CLI, stdout string) (num int, url string, err error) {
	s := strings.TrimSpace(stdout)
	for _, line := range strings.Split(s, "\n") {
		m := createOutputRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		n, aerr := strconv.Atoi(m[1])
		if aerr == nil && n > 0 {
			return n, m[0], nil
		}
	}
	return 0, "", &gitx.Error{Code: forge.CodeError, Message: fmt.Sprintf("could not parse the PR/MR number from %s output %q", cli, clipStdout(s))}
}

// ---- update_pr ----

// UpdatePRInput is the input for the update_pr tool.
type UpdatePRInput struct {
	repoInput
	Number int    `json:"number" jsonschema:"PR/MR number (positive integer)."`
	Title  string `json:"title,omitempty" jsonschema:"New title (max 256 bytes). Omit to keep the current title."`
	Body   string `json:"body,omitempty" jsonschema:"New description (max 64 KiB). Omit to keep the current description."`
	State  string `json:"state,omitempty" jsonschema:"New state: \"open\" (reopen) or \"closed\" (close). Omit to keep the current state."`
}

// UpdatePROutput is the result of the update_pr tool.
type UpdatePROutput struct {
	Number  int      `json:"number" jsonschema:"PR/MR number."`
	Kind    string   `json:"kind" jsonschema:"pr (GitHub) or mr (GitLab)."`
	Forge   string   `json:"forge" jsonschema:"github or gitlab."`
	Updated []string `json:"updated" jsonschema:"Fields that were changed: any of title, body, state."`
	Message string   `json:"message" jsonschema:"Human-readable summary."`
}

func updatePRTool(d *Deps, tokenID string) mcp.ToolHandlerFor[UpdatePRInput, UpdatePROutput] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in UpdatePRInput) (*mcp.CallToolResult, UpdatePROutput, error) {
		var out UpdatePROutput
		repo, err := d.findRepo(in.Repo)
		if err != nil {
			return nil, out, err
		}
		defer d.lock(repo.ID)()

		if err := validatePRNumber(in.Number); err != nil {
			return nil, out, err
		}
		if err := validatePRState(in.State); err != nil {
			return nil, out, err
		}
		if in.Title == "" && in.Body == "" && in.State == "" {
			return nil, out, &gitx.Error{Code: CodeInvalidArg, Message: "nothing to update: set at least one of title, body, state"}
		}
		if in.Title != "" {
			if err := validatePRTitle(in.Title); err != nil {
				return nil, out, err
			}
		}
		if err := validatePRBody(in.Body, "body"); err != nil {
			return nil, out, err
		}
		cli, err := d.forgeCLI(repo)
		if err != nil {
			return nil, out, err
		}
		n := strconv.Itoa(in.Number)
		var updated []string

		if in.Title != "" || in.Body != "" {
			var args []string
			switch cli {
			case forge.CLIGH:
				args = []string{"pr", "edit", n}
				if in.Title != "" {
					args = append(args, "--title", in.Title)
				}
				if in.Body != "" {
					args = append(args, "--body", in.Body)
				}
			case forge.CLIGLab:
				args = []string{"mr", "update", n}
				if in.Title != "" {
					args = append(args, "--title", in.Title)
				}
				if in.Body != "" {
					args = append(args, "--description", in.Body)
				}
			}
			if _, err := d.Forge.Run(ctx, repo, cli, args...); err != nil {
				return nil, out, err
			}
			if in.Title != "" {
				updated = append(updated, "title")
			}
			if in.Body != "" {
				updated = append(updated, "body")
			}
		}
		if in.State != "" {
			var args []string
			switch cli {
			case forge.CLIGH:
				if in.State == "closed" {
					args = []string{"pr", "close", n}
				} else {
					args = []string{"pr", "reopen", n}
				}
			case forge.CLIGLab:
				if in.State == "closed" {
					args = []string{"mr", "close", n}
				} else {
					args = []string{"mr", "reopen", n}
				}
			}
			if _, err := d.Forge.Run(ctx, repo, cli, args...); err != nil {
				return nil, out, err
			}
			updated = append(updated, "state")
		}
		out = UpdatePROutput{
			Number:  in.Number,
			Kind:    forge.Kind(cli),
			Forge:   string(repo.Forge),
			Updated: updated,
			Message: fmt.Sprintf("updated %s #%d (%s)", forge.Kind(cli), in.Number, strings.Join(updated, ", ")),
		}
		return nil, out, nil
	}
}

// ---- pr_status ----

// PRStatusInput is the input for the pr_status tool.
type PRStatusInput struct {
	repoInput
	Number int `json:"number" jsonschema:"PR/MR number (positive integer)."`
}

// ChecksSummary summarizes the CI checks of a PR/MR.
type ChecksSummary struct {
	Total        int      `json:"total" jsonschema:"Total checks reported by the forge."`
	Passing      int      `json:"passing" jsonschema:"Checks that passed (success, neutral, skipped)."`
	Failing      int      `json:"failing" jsonschema:"Checks that failed."`
	Pending      int      `json:"pending" jsonschema:"Checks still running or queued."`
	FailingNames []string `json:"failing_names,omitempty" jsonschema:"Names of failing checks (capped at 20)."`
}

// PRStatusOutput is the result of the pr_status tool.
type PRStatusOutput struct {
	Number         int           `json:"number" jsonschema:"PR/MR number."`
	Kind           string        `json:"kind" jsonschema:"pr (GitHub) or mr (GitLab)."`
	Forge          string        `json:"forge" jsonschema:"github or gitlab."`
	Title          string        `json:"title" jsonschema:"PR/MR title."`
	State          string        `json:"state" jsonschema:"Normalized state: open, closed, or merged."`
	URL            string        `json:"url" jsonschema:"Web URL."`
	Draft          bool          `json:"draft" jsonschema:"Whether the PR/MR is a draft."`
	SourceBranch   string        `json:"source_branch" jsonschema:"Source branch."`
	TargetBranch   string        `json:"target_branch" jsonschema:"Target branch."`
	Mergeable      string        `json:"mergeable,omitempty" jsonschema:"Forge-reported mergeability (gh: MERGEABLE/CONFLICTING/UNKNOWN; glab: detailed merge status)."`
	MergeState     string        `json:"merge_state,omitempty" jsonschema:"gh mergeStateStatus (e.g. CLEAN, BLOCKED); empty for glab."`
	ReviewDecision string        `json:"review_decision,omitempty" jsonschema:"gh reviewDecision (e.g. APPROVED, CHANGES_REQUESTED); empty for glab."`
	Checks         ChecksSummary `json:"checks" jsonschema:"CI checks summary."`
}

func prStatusTool(d *Deps, tokenID string) mcp.ToolHandlerFor[PRStatusInput, PRStatusOutput] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in PRStatusInput) (*mcp.CallToolResult, PRStatusOutput, error) {
		var out PRStatusOutput
		repo, err := d.findRepo(in.Repo)
		if err != nil {
			return nil, out, err
		}
		defer d.lock(repo.ID)()

		if err := validatePRNumber(in.Number); err != nil {
			return nil, out, err
		}
		cli, err := d.forgeCLI(repo)
		if err != nil {
			return nil, out, err
		}
		n := strconv.Itoa(in.Number)

		switch cli {
		case forge.CLIGH:
			res, err := d.Forge.Run(ctx, repo, cli, "pr", "view", n,
				"--json", "number,title,state,url,isDraft,headRefName,baseRefName,mergeable,mergeStateStatus,reviewDecision,statusCheckRollup")
			if err != nil {
				return nil, out, err
			}
			var v ghPRView
			if err := json.Unmarshal([]byte(res.Stdout), &v); err != nil {
				return nil, out, &gitx.Error{Code: forge.CodeError, Message: fmt.Sprintf("could not parse gh pr view output: %v", err)}
			}
			out = PRStatusOutput{
				Number:         v.Number,
				Kind:           "pr",
				Forge:          string(repo.Forge),
				Title:          v.Title,
				State:          strings.ToLower(v.State),
				URL:            v.URL,
				Draft:          v.IsDraft,
				SourceBranch:   v.HeadRefName,
				TargetBranch:   v.BaseRefName,
				Mergeable:      v.Mergeable,
				MergeState:     v.MergeStateStatus,
				ReviewDecision: v.ReviewDecision,
				Checks:         summarizeGHChecks(v.StatusCheckRollup),
			}
		case forge.CLIGLab:
			res, err := d.Forge.Run(ctx, repo, cli, "mr", "view", n, "--output", "json")
			if err != nil {
				return nil, out, err
			}
			var v glabMRView
			if err := json.Unmarshal([]byte(res.Stdout), &v); err != nil {
				return nil, out, &gitx.Error{Code: forge.CodeError, Message: fmt.Sprintf("could not parse glab mr view output: %v", err)}
			}
			mergeable := v.DetailedMergeStatus
			if mergeable == "" {
				mergeable = v.MergeStatus
			}
			out = PRStatusOutput{
				Number:       v.IID,
				Kind:         "mr",
				Forge:        string(repo.Forge),
				Title:        v.Title,
				State:        normalizeGlabState(v.State),
				URL:          v.WebURL,
				Draft:        v.Draft,
				SourceBranch: v.SourceBranch,
				TargetBranch: v.TargetBranch,
				Mergeable:    mergeable,
				Checks:       summarizeGlabPipeline(v.HeadPipeline),
			}
		}
		return nil, out, nil
	}
}

// ghPRView is the parsed subset of gh pr view --json output.
type ghPRView struct {
	Number            int    `json:"number"`
	Title             string `json:"title"`
	State             string `json:"state"`
	URL               string `json:"url"`
	IsDraft           bool   `json:"isDraft"`
	HeadRefName       string `json:"headRefName"`
	BaseRefName       string `json:"baseRefName"`
	Mergeable         string `json:"mergeable"`
	MergeStateStatus  string `json:"mergeStateStatus"`
	ReviewDecision    string `json:"reviewDecision"`
	StatusCheckRollup []struct {
		Name       string `json:"name"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
	} `json:"statusCheckRollup"`
}

// glabMRView is the parsed subset of glab mr view --output json output.
type glabMRView struct {
	IID                 int    `json:"iid"`
	Title               string `json:"title"`
	State               string `json:"state"`
	WebURL              string `json:"web_url"`
	Draft               bool   `json:"draft"`
	SourceBranch        string `json:"source_branch"`
	TargetBranch        string `json:"target_branch"`
	MergeStatus         string `json:"merge_status"`
	DetailedMergeStatus string `json:"detailed_merge_status"`
	HeadPipeline        *struct {
		Status string `json:"status"`
	} `json:"head_pipeline"`
}

// normalizeGlabState maps GitLab MR states (opened/closed/merged/locked) to
// the normalized open/closed/merged vocabulary.
func normalizeGlabState(state string) string {
	switch strings.ToLower(state) {
	case "opened":
		return "open"
	case "locked":
		return "closed"
	default:
		return strings.ToLower(state)
	}
}

// summarizeGHChecks classifies gh statusCheckRollup entries. Conclusions
// SUCCESS/NEUTRAL/SKIPPED pass; FAILURE/TIMED_OUT/CANCELLED/ACTION_REQUIRED/
// STARTUP_FAILURE fail; everything else (no conclusion yet) is pending.
func summarizeGHChecks(rollup []struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
}) ChecksSummary {
	var s ChecksSummary
	for _, c := range rollup {
		s.Total++
		switch strings.ToUpper(c.Conclusion) {
		case "SUCCESS", "NEUTRAL", "SKIPPED":
			s.Passing++
		case "FAILURE", "TIMED_OUT", "CANCELLED", "ACTION_REQUIRED", "STARTUP_FAILURE":
			s.Failing++
			if len(s.FailingNames) < 20 {
				s.FailingNames = append(s.FailingNames, c.Name)
			}
		default:
			s.Pending++
		}
	}
	return s
}

// summarizeGlabPipeline reduces a GitLab head pipeline to a one-entry checks
// summary (per-job detail is available via ci_status).
func summarizeGlabPipeline(p *struct {
	Status string `json:"status"`
}) ChecksSummary {
	if p == nil || p.Status == "" {
		return ChecksSummary{}
	}
	s := ChecksSummary{Total: 1}
	switch strings.ToLower(p.Status) {
	case "success", "skipped":
		s.Passing = 1
	case "failed", "canceled":
		s.Failing = 1
	default:
		s.Pending = 1
	}
	return s
}

// ---- approve_pr ----

// ApprovePRInput is the input for the approve_pr tool.
type ApprovePRInput struct {
	repoInput
	Number int `json:"number" jsonschema:"PR/MR number (positive integer)."`
}

// ApprovePROutput is the result of the approve_pr tool.
type ApprovePROutput struct {
	Number  int    `json:"number" jsonschema:"PR/MR number."`
	Kind    string `json:"kind" jsonschema:"pr (GitHub) or mr (GitLab)."`
	Forge   string `json:"forge" jsonschema:"github or gitlab."`
	Message string `json:"message" jsonschema:"Human-readable summary."`
}

func approvePRTool(d *Deps, tokenID string) mcp.ToolHandlerFor[ApprovePRInput, ApprovePROutput] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in ApprovePRInput) (*mcp.CallToolResult, ApprovePROutput, error) {
		var out ApprovePROutput
		repo, err := d.findRepo(in.Repo)
		if err != nil {
			return nil, out, err
		}
		defer d.lock(repo.ID)()

		if err := validatePRNumber(in.Number); err != nil {
			return nil, out, err
		}
		cli, err := d.forgeCLI(repo)
		if err != nil {
			return nil, out, err
		}
		n := strconv.Itoa(in.Number)
		var args []string
		switch cli {
		case forge.CLIGH:
			args = []string{"pr", "review", n, "--approve"}
		case forge.CLIGLab:
			args = []string{"mr", "approve", n}
		}
		if _, err := d.Forge.Run(ctx, repo, cli, args...); err != nil {
			return nil, out, err
		}
		out = ApprovePROutput{
			Number:  in.Number,
			Kind:    forge.Kind(cli),
			Forge:   string(repo.Forge),
			Message: fmt.Sprintf("approved %s #%d", forge.Kind(cli), in.Number),
		}
		return nil, out, nil
	}
}

// ---- merge_pr ----

// MergePRInput is the input for the merge_pr tool.
type MergePRInput struct {
	repoInput
	Number int `json:"number" jsonschema:"PR/MR number (positive integer)."`
	// Method overrides the broker's forge.merge_method default for this
	// call: "merge", "squash", or "rebase".
	Method string `json:"method,omitempty" jsonschema:"Merge method: merge, squash, or rebase. Default: the broker's forge.merge_method config (merge)."`
	// DeleteBranch overrides the broker's forge.delete_branch default for
	// this call.
	DeleteBranch *bool `json:"delete_branch,omitempty" jsonschema:"Delete the source branch after merging. Default: the broker's forge.delete_branch config (false)."`
}

// MergePROutput is the result of the merge_pr tool.
type MergePROutput struct {
	Number       int    `json:"number" jsonschema:"PR/MR number."`
	Kind         string `json:"kind" jsonschema:"pr (GitHub) or mr (GitLab)."`
	Forge        string `json:"forge" jsonschema:"github or gitlab."`
	Method       string `json:"method" jsonschema:"Merge method used."`
	DeleteBranch bool   `json:"delete_branch" jsonschema:"Whether the source branch is deleted after merging."`
	Message      string `json:"message" jsonschema:"Human-readable summary."`
}

func mergePRTool(d *Deps, tokenID string) mcp.ToolHandlerFor[MergePRInput, MergePROutput] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in MergePRInput) (*mcp.CallToolResult, MergePROutput, error) {
		var out MergePROutput
		repo, err := d.findRepo(in.Repo)
		if err != nil {
			return nil, out, err
		}
		defer d.lock(repo.ID)()

		if err := validatePRNumber(in.Number); err != nil {
			return nil, out, err
		}
		method := in.Method
		if method == "" {
			method = d.DefaultMergeMethod
			if method == "" {
				method = "merge"
			}
		}
		switch method {
		case "merge", "squash", "rebase":
		default:
			return nil, out, &gitx.Error{Code: CodeInvalidArg, Message: fmt.Sprintf("invalid method %q: must be merge, squash, or rebase", method)}
		}
		deleteBranch := d.DefaultMergeDeleteBranch
		if in.DeleteBranch != nil {
			deleteBranch = *in.DeleteBranch
		}
		cli, err := d.forgeCLI(repo)
		if err != nil {
			return nil, out, err
		}
		n := strconv.Itoa(in.Number)

		var args []string
		switch cli {
		case forge.CLIGH:
			args = []string{"pr", "merge", n, "--" + method}
			// Always pass an explicit value: bare --delete-branch means
			// =true and =false is identical to omitting the flag, but the
			// explicit form keeps the broker's intent visible in argv/audit
			// and symmetric with glab. Note: GitHub's repo-level
			// "Automatically delete head branches" setting is server-side
			// and wins even over an explicit =false (cli/cli#11508).
			args = append(args, "--delete-branch="+strconv.FormatBool(deleteBranch))
		case forge.CLIGLab:
			// --auto-merge=false: merge immediately, matching gh pr merge
			// semantics, instead of glab's default "merge when pipeline
			// succeeds".
			args = []string{"mr", "merge", n, "--yes", "--auto-merge=false"}
			switch method {
			case "squash":
				args = append(args, "--squash")
			case "rebase":
				args = append(args, "--rebase")
			}
			// Always pass an explicit value so the broker's intent is
			// unambiguous in argv/audit; how the flag interacts with the
			// project's "delete source branch by default" setting is
			// GitLab's documented behavior (see the glab mr merge docs).
			args = append(args, "--remove-source-branch="+strconv.FormatBool(deleteBranch))
		}
		if _, err := d.Forge.Run(ctx, repo, cli, args...); err != nil {
			return nil, out, err
		}
		out = MergePROutput{
			Number:       in.Number,
			Kind:         forge.Kind(cli),
			Forge:        string(repo.Forge),
			Method:       method,
			DeleteBranch: deleteBranch,
			Message:      fmt.Sprintf("merged %s #%d (%s method)", forge.Kind(cli), in.Number, method),
		}
		return nil, out, nil
	}
}
