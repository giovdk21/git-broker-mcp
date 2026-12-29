package tools

import (
	"context"
	"fmt"
	"strings"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/giovdk21/git-broker-mcp/internal/gitx"
)

// SetRepoIdentityInput is the input for the set_repo_identity tool.
type SetRepoIdentityInput struct {
	repoInput
	Name    string `json:"name" jsonschema:"Git author name to set repo-locally (user.name)."`
	Email   string `json:"email" jsonschema:"Git author email to set repo-locally (user.email). Must contain @ and no whitespace."`
	Confirm bool   `json:"confirm" jsonschema:"Must be true: the AGENT confirms it asked the user for this name and email before calling."`
}

// SetRepoIdentityOutput is the result of the set_repo_identity tool.
type SetRepoIdentityOutput struct {
	Name          string `json:"name" jsonschema:"Author name now set repo-locally."`
	Email         string `json:"email" jsonschema:"Author email now set repo-locally."`
	PreviousName  string `json:"previous_name,omitempty" jsonschema:"Repo-local author name before this call (empty when unset)."`
	PreviousEmail string `json:"previous_email,omitempty" jsonschema:"Repo-local author email before this call (empty when unset)."`
}

// setRepoIdentityTool sets the repo-local git author identity on the host
// clone (git config --local user.name/user.email). Repo-local identity wins
// over the broker's config host_identity pin for commits created afterwards
// (see identityArgs), so this is how a client gives a repo its own author
// identity — e.g. a forge noreply address. It affects commits created
// afterwards only; existing commits keep their author (rewriting them is a
// separate, explicit operation the broker never performs automatically).
//
// The broker cannot prompt a human, so the confirm flag makes the client
// attest it asked the user first; the guard tier (read+commit) gates the
// identityToolsGate returns the operator-facing refusal when the identity
// tools are disabled (config identity_tools.enabled), else nil. Both
// set_repo_identity and rewrite_unpushed_identity call it first, before
// any lookup or mutation.
func identityToolsGate(d *Deps, tool string) error {
	if d.IdentityTools.Enabled {
		return nil
	}
	return &gitx.Error{Code: CodeAuthzDenied, Message: fmt.Sprintf("%s is disabled by the operator: set identity_tools.enabled in the broker config (config editor, General section) and restart the broker, then retry", tool)}
}

// mutation itself, and the change is audit-logged with name and email.
func setRepoIdentityTool(d *Deps, tokenID string) mcp.ToolHandlerFor[SetRepoIdentityInput, SetRepoIdentityOutput] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in SetRepoIdentityInput) (*mcp.CallToolResult, SetRepoIdentityOutput, error) {
		var out SetRepoIdentityOutput
		if err := identityToolsGate(d, "set_repo_identity"); err != nil {
			return nil, out, err
		}
		if !in.Confirm {
			return nil, out, &gitx.Error{Code: CodeInvalidArg, Message: "confirm must be true: the agent must ask the user for the name and email before setting the repo identity"}
		}
		if err := validateIdentityName(in.Name); err != nil {
			return nil, out, err
		}
		if err := validateIdentityEmail(in.Email); err != nil {
			return nil, out, err
		}
		repo, err := d.findRepo(in.Repo)
		if err != nil {
			return nil, out, err
		}
		defer d.lock(repo.ID)()

		prevName, _ := d.localConfig(ctx, repo, "user.name")
		prevEmail, _ := d.localConfig(ctx, repo, "user.email")

		// Two-arg form (key, value): works on every git version — the
		// single-arg name=value form is rejected by newer git — and the
		// value is positional, never re-parsed as a flag (validation also
		// rejects leading dashes and CR/LF, which could inject config).
		if _, err := d.git(ctx, repo, "config", "--local", "user.name", in.Name); err != nil {
			return nil, out, err
		}
		if _, err := d.git(ctx, repo, "config", "--local", "user.email", in.Email); err != nil {
			return nil, out, err
		}
		out.Name = in.Name
		out.Email = in.Email
		out.PreviousName = prevName
		out.PreviousEmail = prevEmail
		return nil, out, nil
	}
}

// validateIdentityName rejects empty/overlong names and any control
// characters — above all CR/LF, which could inject extra lines into
// .git/config.
func validateIdentityName(name string) error {
	if strings.TrimSpace(name) == "" {
		return &gitx.Error{Code: CodeInvalidArg, Message: "name must not be empty"}
	}
	if len(name) > 200 {
		return &gitx.Error{Code: CodeInvalidArg, Message: "name is too long (max 200 characters)"}
	}
	if hasControl(name) {
		return &gitx.Error{Code: CodeInvalidArg, Message: "name must not contain control characters (no newlines)"}
	}
	if strings.HasPrefix(name, "-") {
		return &gitx.Error{Code: CodeInvalidArg, Message: fmt.Sprintf("invalid name %q: must not start with '-'", name)}
	}
	if strings.ContainsAny(name, "<>") {
		return &gitx.Error{Code: CodeInvalidArg, Message: fmt.Sprintf("invalid name %q: must not contain '<' or '>'", name)}
	}
	return nil
}

// validateIdentityEmail rejects malformed emails and any whitespace or
// control characters: whitespace would break the config line, and CR/LF
// could inject extra config.
func validateIdentityEmail(email string) error {
	if !strings.Contains(email, "@") {
		return &gitx.Error{Code: CodeInvalidArg, Message: fmt.Sprintf("email %q must contain @", email)}
	}
	if len(email) > 254 {
		return &gitx.Error{Code: CodeInvalidArg, Message: "email is too long (max 254 characters)"}
	}
	for _, r := range email {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return &gitx.Error{Code: CodeInvalidArg, Message: fmt.Sprintf("email %q must not contain whitespace or control characters", email)}
		}
	}
	if strings.HasPrefix(email, "-") {
		return &gitx.Error{Code: CodeInvalidArg, Message: fmt.Sprintf("invalid email %q: must not start with '-'", email)}
	}
	if strings.ContainsAny(email, "<>") {
		return &gitx.Error{Code: CodeInvalidArg, Message: fmt.Sprintf("invalid email %q: must not contain '<' or '>'", email)}
	}
	return nil
}

func hasControl(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}
