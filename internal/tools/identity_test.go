package tools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/giovdk21/git-broker-mcp/internal/acl"
	"github.com/giovdk21/git-broker-mcp/internal/gitx"
)

// Identity tool + resolution tests. Fully offline: fixtures are local repos
// (the "remote" is a local bare repo), real git required.

// setRepoIdentityGuarded wraps the handler exactly as registerTools does, so
// tests exercise the ACL guard and the audit event, not just the handler.
func setRepoIdentityGuarded(d *Deps, tokenID string) mcp.ToolHandlerFor[SetRepoIdentityInput, SetRepoIdentityOutput] {
	return withGuard(d, tokenID, "set_repo_identity", acl.TierCommit,
		func(in SetRepoIdentityInput) string { return in.Repo },
		func(in SetRepoIdentityInput) map[string]any {
			return map[string]any{"name": in.Name, "email": in.Email}
		},
		setRepoIdentityTool(d, tokenID))
}

// TestSetRepoIdentity checks the tool writes repo-local identity, reports
// the previous values, and audit-logs the change (called through the guard).
func TestSetRepoIdentity(t *testing.T) {
	integrationTest(t)
	f := newRemoteFixture(t) // host clone carries local "Test User <test@example.com>"
	d, auditBuf, _ := newWriteDeps(t, f.root, writerTokensLocal())

	out, err := callTool(t, setRepoIdentityGuarded(d, "writer"), SetRepoIdentityInput{
		repoInput: repoInput{Repo: "no-remote/org/app"},
		Name:      "Alice Example",
		Email:     "alice@example.com",
		Confirm:   true,
	})
	if err != nil {
		t.Fatalf("set_repo_identity: %v", err)
	}
	if out.Name != "Alice Example" || out.Email != "alice@example.com" {
		t.Errorf("out = %+v, want the new identity", out)
	}
	if out.PreviousName != "Test User" || out.PreviousEmail != "test@example.com" {
		t.Errorf("previous = %q <%s>, want Test User <test@example.com>", out.PreviousName, out.PreviousEmail)
	}
	if got := gitOut(t, f.host, "config", "--local", "user.name"); got != "Alice Example" {
		t.Errorf("local user.name = %q", got)
	}
	if got := gitOut(t, f.host, "config", "--local", "user.email"); got != "alice@example.com" {
		t.Errorf("local user.email = %q", got)
	}
	log := auditBuf.String()
	if !strings.Contains(log, `"tool":"set_repo_identity"`) || !strings.Contains(log, "alice@example.com") {
		t.Errorf("audit log missing set_repo_identity event with identity params: %s", log)
	}
}

// TestSetRepoIdentityTierDenied locks the commit-tier gate at the guard:
// a read-only token is refused and nothing is written.
func TestSetRepoIdentityTierDenied(t *testing.T) {
	integrationTest(t)
	f := newRemoteFixture(t)
	d, _, _ := newWriteDeps(t, f.root, []acl.TokenConfig{
		{ID: "reader", Repos: map[string]string{"no-remote/org/app": "read"}},
	})

	_, err := callTool(t, setRepoIdentityGuarded(d, "reader"), SetRepoIdentityInput{
		repoInput: repoInput{Repo: "no-remote/org/app"},
		Name:      "Alice",
		Email:     "alice@example.com",
		Confirm:   true,
	})
	wantCode(t, err, CodeAuthzDenied)
	if got := gitOut(t, f.host, "config", "--local", "user.email"); got != "test@example.com" {
		t.Errorf("local user.email = %q, want unchanged test@example.com", got)
	}
}

// TestSetRepoIdentityConfirmRequired locks the client-confirmation gate.
func TestSetRepoIdentityConfirmRequired(t *testing.T) {
	integrationTest(t)
	f := newRemoteFixture(t)
	d, _, _ := newWriteDeps(t, f.root, writerTokensLocal())

	_, err := callTool(t, setRepoIdentityTool(d, "writer"), SetRepoIdentityInput{
		repoInput: repoInput{Repo: "no-remote/org/app"},
		Name:      "Alice",
		Email:     "alice@example.com",
		Confirm:   false,
	})
	wantCode(t, err, CodeInvalidArg)
	// Nothing was written.
	if got := gitOut(t, f.host, "config", "--local", "user.email"); got != "test@example.com" {
		t.Errorf("local user.email = %q, want unchanged test@example.com", got)
	}
}

// TestSetRepoIdentityValidation locks input validation, above all the
// config-injection guard: CR/LF in name or email must never reach
// .git/config.
func TestSetRepoIdentityValidation(t *testing.T) {
	integrationTest(t)
	f := newRemoteFixture(t)
	d, _, _ := newWriteDeps(t, f.root, writerTokensLocal())
	cfgPath := filepath.Join(f.host, ".git", "config")
	before, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct{ name, email string }{
		{"", "a@example.com"},                                  // empty name
		{strings.Repeat("n", 201), "a@example.com"},            // overlong name
		{"Bad\nName", "a@example.com"},                         // newline in name
		{"Bad\rName", "a@example.com"},                         // CR in name
		{"-dash", "a@example.com"},                             // leading dash in name
		{"Ok<Name", "a@example.com"},                           // angle bracket in name
		{"Ok Name", "no-at-sign"},                              // email without @
		{"Ok Name", "a b@example.com"},                         // space in email
		{"Ok Name", "-a@example.com"},                          // leading dash in email
		{"Ok Name", "a<b@example.com"},                         // angle bracket in email
		{"Ok Name", "a@example.com\n[core]\n\teditor=evil"},    // config injection via email
		{"Ok Name", strings.Repeat("e", 255) + "@example.com"}, // overlong email
	}
	for _, c := range cases {
		_, err := callTool(t, setRepoIdentityTool(d, "writer"), SetRepoIdentityInput{
			repoInput: repoInput{Repo: "no-remote/org/app"},
			Name:      c.name,
			Email:     c.email,
			Confirm:   true,
		})
		wantCode(t, err, CodeInvalidArg)
	}
	after, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Errorf(".git/config modified by rejected inputs:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

// TestSetRepoIdentityRepoNotFound locks the unknown-repo error.
func TestSetRepoIdentityRepoNotFound(t *testing.T) {
	integrationTest(t)
	f := newRemoteFixture(t)
	d, _, _ := newWriteDeps(t, f.root, writerTokensLocal())
	_, err := callTool(t, setRepoIdentityTool(d, "writer"), SetRepoIdentityInput{
		repoInput: repoInput{Repo: "org/missing"},
		Name:      "Alice",
		Email:     "alice@example.com",
		Confirm:   true,
	})
	wantCode(t, err, CodeRepoNotFound)
}

// TestIdentityArgsResolution locks the per-field resolution: repo-local
// fields win, unset fields are pinned to the config host identity.
func TestIdentityArgsResolution(t *testing.T) {
	integrationTest(t)
	f := newRemoteFixture(t)                                // local "Test User <test@example.com>"
	d, _, _ := newWriteDeps(t, f.root, writerTokensLocal()) // AuthorName "Test Broker", AuthorEmail "test@host.local"
	repo, err := d.findRepo("no-remote/org/app")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// Both fields set locally: no pins at all.
	if args := d.identityArgs(ctx, repo); len(args) != 0 {
		t.Errorf("local identity set: want no pins, got %v", args)
	}
	// Only email set locally: name is pinned, email is not.
	gitOut(t, f.host, "config", "--local", "--unset", "user.name")
	want := []string{"-c", "user.name=Test Broker"}
	if args := d.identityArgs(ctx, repo); !reflect.DeepEqual(args, want) {
		t.Errorf("name unset: args = %v, want %v", args, want)
	}
	// Neither set: both pinned to the config host identity (fallback).
	gitOut(t, f.host, "config", "--local", "--unset", "user.email")
	want = []string{"-c", "user.name=Test Broker", "-c", "user.email=test@host.local"}
	if args := d.identityArgs(ctx, repo); !reflect.DeepEqual(args, want) {
		t.Errorf("both unset: args = %v, want %v", args, want)
	}
}

// TestApplyCommitsRepoLocalIdentity is the end-to-end proof: identity set
// via the tool wins on the commits apply_commits creates.
func TestApplyCommitsRepoLocalIdentity(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	host := hostRepo(t, root) // local "Test User <test@example.com>" via initRepo
	d, _, env := newWriteDeps(t, root, writerTokens())
	client := clientClone(t, host)

	// The user confirms a new identity; the agent sets it repo-locally.
	_, err := callTool(t, setRepoIdentityTool(d, "writer"), SetRepoIdentityInput{
		repoInput: repoInput{Repo: "github.com/org/app"},
		Name:      "Alice",
		Email:     "alice@example.com",
		Confirm:   true,
	})
	if err != nil {
		t.Fatalf("set_repo_identity: %v", err)
	}

	// Client makes one commit; the broker replays it.
	base := gitOut(t, host, "rev-parse", "HEAD")
	writeFile(t, client, "file.txt", "hello v2\n")
	commitAll(t, client, "second")
	shas := commitShas(t, client, base+"..HEAD")
	if len(shas) != 1 {
		t.Fatalf("client shas = %v", shas)
	}
	out, err := applyViaUpload(t, d, env, "writer", applyInput("github.com/org/app", "main", base),
		[]string{"second"}, [][]byte{[]byte(formatPatch(t, client, shas[0]))})
	if err != nil {
		t.Fatalf("apply_commits: %v", err)
	}
	if out.Status != "applied" || out.Applied != 1 {
		t.Errorf("out = %+v, want applied with 1 commit", out)
	}
	// The host commit carries the repo-local identity, not the config pin.
	if got := gitOut(t, host, "log", "--format=%an <%ae>", "-1"); got != "Alice <alice@example.com>" {
		t.Errorf("host author = %q, want Alice <alice@example.com>", got)
	}
	// Content is untouched by the identity change.
	if out.TreeSHA != gitOut(t, client, "rev-parse", "HEAD^{tree}") {
		t.Errorf("head tree = %s, want client HEAD tree", out.TreeSHA)
	}
}

// TestSetRepoIdentityDisabledByOperator checks the identity-tools gate: with
// identity_tools.enabled false (the config default), set_repo_identity
// refuses with an operator-facing error before any mutation, and the refusal
// is audit-logged.
func TestSetRepoIdentityDisabledByOperator(t *testing.T) {
	integrationTest(t)
	f := newRemoteFixture(t) // host clone carries local "Test User <test@example.com>"
	d, auditBuf, _ := newWriteDeps(t, f.root, writerTokensLocal())
	d.IdentityTools.Enabled = false

	_, err := callTool(t, setRepoIdentityGuarded(d, "writer"), SetRepoIdentityInput{
		repoInput: repoInput{Repo: "no-remote/org/app"},
		Name:      "Alice Example",
		Email:     "alice@example.com",
		Confirm:   true,
	})
	var gerr *gitx.Error
	if !errors.As(err, &gerr) || gerr.Code() != CodeAuthzDenied {
		t.Fatalf("err = %v, want authz_denied", err)
	}
	if !strings.Contains(gerr.Message(), "identity_tools.enabled") {
		t.Errorf("message missing enable instructions: %s", gerr.Message())
	}
	// No mutation: the repo-local identity is untouched.
	if got := gitOut(t, f.host, "config", "--local", "user.name"); got != "Test User" {
		t.Errorf("local user.name = %q, want Test User (untouched)", got)
	}
	// The refusal is audit-logged.
	if !strings.Contains(auditBuf.String(), `"tool":"set_repo_identity"`) {
		t.Errorf("audit log missing the refused call: %s", auditBuf.String())
	}
}
