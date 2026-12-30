package configui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/giovdk21/git-broker-mcp/internal/audit"
	"github.com/giovdk21/git-broker-mcp/internal/config"
)

// Tests for the one-shot config editor. All offline: scan roots contain
// fabricated .git/config repos (no git binary needed), the folder picker is
// injected, and servers under test bind 127.0.0.1 ephemeral ports.

// fakeRepo creates root/rel with a .git/config naming the origin URL.
func fakeRepo(t *testing.T, root, rel, origin string) {
	t.Helper()
	dir := filepath.Join(root, filepath.FromSlash(rel))
	gitDir := filepath.Join(dir, ".git")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := "[core]\n\trepositoryformatversion = 0\n"
	if origin != "" {
		cfg += "[remote \"origin\"]\n\turl = " + origin + "\n"
	}
	if err := os.WriteFile(filepath.Join(gitDir, "config"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
}

// richConfig returns a valid config exercising every field the editor
// manages, plus fields it must preserve untouched.
func richConfig(t *testing.T, root string) *config.Config {
	t.Helper()
	return &config.Config{
		IdentityTools: config.IdentityToolsConfig{Enabled: true},
		Server: config.ServerConfig{
			Listen:         "127.0.0.1:8765",
			Endpoint:       "/mcp",
			AllowedOrigins: []string{"https://console.example.com"},
			PublicURL:      "http://192.168.56.1:8765",
		},
		Scan: config.ScanConfig{
			Roots:    []string{root},
			MaxDepth: 3,
			Exclude:  []string{"**/node_modules/**"},
		},
		ForgeOverrides: map[string]string{"git.internal.example.com": "gitlab"},
		HostIdentity:   config.HostIdentity{Name: "Host Broker", Email: "broker@host.local"},
		Tokens: map[string]config.Token{
			"agent-trusted": {
				Secret: "trusted-secret-0123456789abcdef",
				Repos:  map[string]string{"github.com/org/app": "read+commit+push+merge"},
				Push:   &config.PushRules{Allow: []string{"feature/*"}, Deny: []string{}},
			},
			"agent-readonly": {
				Secret: "readonly-secret-0123456789abcdef",
				Repos:  map[string]string{"github.com/org/app": "read"},
			},
		},
		Audit: config.AuditConfig{Path: filepath.Join(root, "audit.jsonl")},
		Git: config.GitConfig{
			Binary:               filepath.Join(root, "git"),
			HomeDir:              filepath.Join(root, "githome"),
			TimeoutSeconds:       45,
			FetchTimeoutSeconds:  90,
			FetchThrottleSeconds: 10,
		},
		Forge: config.ForgeConfig{
			GHBinary:       filepath.Join(root, "gh"),
			MergeMethod:    "squash",
			DeleteBranch:   true,
			TimeoutSeconds: 30,
		},
		Archive: config.ArchiveConfig{
			UploadMaxMB: 256,
			FileMaxMB:   32,
			TotalMaxMB:  1024,
		},
	}
}

// newTestServer builds an editor over the given config path with a buffer
// audit log and an injected folder picker.
func newTestServer(t *testing.T, configPath string, pickFolder func(ctx context.Context) (string, bool, error)) (*Server, *bytes.Buffer) {
	t.Helper()
	auditBuf := &bytes.Buffer{}
	opts := Options{
		ConfigPath: configPath,
		Audit:      audit.New(auditBuf, "Test Broker <test@host.local>"),
		PickFolder: pickFolder,
	}
	s, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s, auditBuf
}

// pageURL returns the tokened editor URL for an httptest server.
func pageURL(s *Server, ts *httptest.Server) string {
	return ts.URL + "/" + s.PathToken() + "/"
}

// get fetches the editor page.
func get(t *testing.T, url string) (int, string) {
	t.Helper()
	res, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, string(body)
}

// postJSON POSTs a JSON body and returns status + decoded response.
func postJSON(t *testing.T, url string, reqBody any, respBody any) int {
	t.Helper()
	data, err := json.Marshal(reqBody)
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.Post(url, "application/json", bytes.NewReader(data))
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if respBody != nil && len(body) > 0 {
		if err := json.Unmarshal(body, respBody); err != nil {
			t.Fatalf("POST %s: decode response %q: %v", url, body, err)
		}
	}
	return res.StatusCode
}

// extractState pulls the embedded editor state out of the rendered page.
func extractState(t *testing.T, html string) pageState {
	t.Helper()
	const prefix = "const STATE = "
	i := strings.Index(html, prefix)
	if i < 0 {
		t.Fatalf("page has no embedded state")
	}
	var st pageState
	if err := json.NewDecoder(strings.NewReader(html[i+len(prefix):])).Decode(&st); err != nil {
		t.Fatalf("decode embedded state: %v", err)
	}
	return st
}

// saveRequestFromState builds the save request the client JS would send for
// the given page state (no edits).
func saveRequestFromState(st pageState) saveRequest {
	tokens := make([]tokenState, 0, len(st.Tokens))
	for _, tk := range st.Tokens {
		tokens = append(tokens, tokenState{
			ID:         tk.ID,
			ExistingID: tk.ExistingID,
			Push:       tk.Push,
		})
	}
	return saveRequest{
		Roots:    st.Roots,
		Tokens:   tokens,
		Grants:   st.Grants,
		Advanced: st.Advanced,
		General:  st.General,
	}
}

// validSaveRequest builds a minimal valid save request for a fresh editor.
func validSaveRequest(t *testing.T, root, repoID string) saveRequest {
	t.Helper()
	return saveRequest{
		Roots:  []string{root},
		Tokens: []tokenState{{ID: "agent-1", Secret: "0123456789abcdef0123456789abcdef"}},
		Grants: map[string]map[string]string{repoID: {"agent-1": "read+commit"}},
		Advanced: advancedState{
			Listen:    "127.0.0.1:8765",
			Endpoint:  "/mcp",
			HostName:  "Host Broker",
			HostEmail: "broker@host.local",
			AuditPath: filepath.Join(t.TempDir(), "audit.jsonl"),
			MaxDepth:  3,
		},
	}
}

func TestPageRendersLoadedConfig(t *testing.T) {
	root := t.TempDir()
	fakeRepo(t, root, "org/app", "git@github.com:org/app.git")
	cfg := richConfig(t, root)
	path := filepath.Join(t.TempDir(), "config.json")
	if err := config.Save(path, cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}

	s, _ := newTestServer(t, path, nil)
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	code, html := get(t, pageURL(s, ts))
	if code != http.StatusOK {
		t.Fatalf("GET page: HTTP %d", code)
	}
	st := extractState(t, html)

	if !st.ConfigExisted || st.ConfigPath != path {
		t.Errorf("state header = existed %v path %q", st.ConfigExisted, st.ConfigPath)
	}
	if !reflect.DeepEqual(st.Roots, cfg.Scan.Roots) {
		t.Errorf("roots = %v, want %v", st.Roots, cfg.Scan.Roots)
	}
	// Repos discovered server-side with origin-derived IDs and forge badges.
	if len(st.Repos) != 1 || st.Repos[0].ID != "github.com/org/app" || st.Repos[0].Forge != "github" {
		t.Errorf("repos = %+v, want github.com/org/app github", st.Repos)
	}
	// Grants inverted to repo → token → tier.
	wantGrants := map[string]map[string]string{
		"github.com/org/app": {"agent-trusted": "read+commit+push+merge", "agent-readonly": "read"},
	}
	if !reflect.DeepEqual(st.Grants, wantGrants) {
		t.Errorf("grants = %+v, want %+v", st.Grants, wantGrants)
	}
	// Tokens sorted, secrets NOT embedded, push rules carried.
	if len(st.Tokens) != 2 || st.Tokens[0].ID != "agent-readonly" || st.Tokens[1].ID != "agent-trusted" {
		t.Errorf("tokens = %+v", st.Tokens)
	}
	for _, tk := range st.Tokens {
		if tk.Secret != "" {
			t.Errorf("token %q: secret leaked into page state", tk.ID)
		}
		if !tk.HasSecret {
			t.Errorf("token %q: has_secret false, want true", tk.ID)
		}
	}
	trusted := st.Tokens[1]
	if trusted.Push == nil || trusted.Push.Deny == nil || len(trusted.Push.Deny) != 0 {
		t.Errorf("trusted push = %+v, want explicit empty deny", trusted.Push)
	}
	// Advanced fields carried.
	if st.Advanced.Listen != "127.0.0.1:8765" || st.Advanced.MergeMethod != "squash" ||
		st.Advanced.GitTimeoutSeconds != 45 || !st.Advanced.DeleteBranch {
		t.Errorf("advanced = %+v", st.Advanced)
	}
	// No secret anywhere in the HTML.
	for _, secret := range []string{"trusted-secret-0123456789abcdef", "readonly-secret-0123456789abcdef"} {
		if strings.Contains(html, secret) {
			t.Errorf("page HTML contains secret %q", secret)
		}
	}
	if !strings.Contains(html, "$('saved-banner').hidden = false;") {
		t.Error("successful save does not show the saved banner")
	}
	if !strings.Contains(html, "$('idle-extend').hidden = true;") {
		t.Error("successful save does not hide the Extend session button")
	}
}

func TestSaveRoundTrip(t *testing.T) {
	root := t.TempDir()
	fakeRepo(t, root, "org/app", "git@github.com:org/app.git")
	cfg := richConfig(t, root)
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := config.Save(path, cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}
	before, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	s, auditBuf := newTestServer(t, path, nil)
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	// Load → (no edits) → save → reload: identical semantics.
	_, html := get(t, pageURL(s, ts))
	st := extractState(t, html)
	var saveResp map[string]any
	if code := postJSON(t, pageURL(s, ts)+"api/save", saveRequestFromState(st), &saveResp); code != http.StatusOK {
		t.Fatalf("save: HTTP %d %v", code, saveResp)
	}
	after, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load after save: %v", err)
	}
	if !reflect.DeepEqual(before, after) {
		b, _ := json.MarshalIndent(before, "", "  ")
		a, _ := json.MarshalIndent(after, "", "  ")
		t.Errorf("round-trip changed the config:\nbefore: %s\nafter: %s", b, a)
	}
	// Untouched fields preserved.
	if !reflect.DeepEqual(after.ForgeOverrides, cfg.ForgeOverrides) {
		t.Errorf("forge_overrides not preserved: %+v", after.ForgeOverrides)
	}
	if after.Git.HomeDir != cfg.Git.HomeDir {
		t.Errorf("git.home_dir not preserved: %q", after.Git.HomeDir)
	}
	if !after.IdentityTools.Enabled {
		t.Errorf("identity_tools.enabled not preserved through the editor")
	}
	// Explicit empty deny survived the trip through the editor.
	trusted := after.Tokens["agent-trusted"]
	if trusted.Push == nil || trusted.Push.Deny == nil || len(trusted.Push.Deny) != 0 {
		t.Errorf("explicit empty deny lost: %+v", trusted.Push)
	}
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), `"deny": []`) {
		t.Errorf("saved file lost explicit empty deny:\n%s", data)
	}
	// No temp files left behind; mode 0600 on POSIX.
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".config-") {
			t.Errorf("leftover temp file: %s", e.Name())
		}
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("saved config mode = %04o, want 0600", fi.Mode().Perm())
		}
	}
	// The save was audited (summary only — no secrets).
	log := auditBuf.String()
	if !strings.Contains(log, `"tool":"config_save"`) {
		t.Errorf("audit log missing config_save: %s", log)
	}
	if strings.Contains(log, "trusted-secret") || strings.Contains(log, "readonly-secret") {
		t.Errorf("audit log leaked a secret: %s", log)
	}
}

func TestSaveAppliesEdits(t *testing.T) {
	root := t.TempDir()
	fakeRepo(t, root, "org/app", "git@github.com:org/app.git")
	cfg := richConfig(t, root)
	path := filepath.Join(t.TempDir(), "config.json")
	if err := config.Save(path, cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}

	s, _ := newTestServer(t, path, nil)
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	_, html := get(t, pageURL(s, ts))
	st := extractState(t, html)
	req := saveRequestFromState(st)

	// Edits: downgrade agent-trusted to read+commit, remove agent-readonly
	// entirely (the schema rejects grant-less tokens — revoking all of a
	// token's access means removing the token), add a new token with a
	// client-generated secret.
	req.Grants["github.com/org/app"]["agent-trusted"] = "read+commit"
	delete(req.Grants["github.com/org/app"], "agent-readonly")
	kept := req.Tokens[:0]
	for _, tk := range req.Tokens {
		if tk.ID != "agent-readonly" {
			kept = append(kept, tk)
		}
	}
	req.Tokens = kept
	req.Tokens = append(req.Tokens, tokenState{ID: "agent-new", Secret: "newsecret-0123456789abcdef"})
	req.Grants["github.com/org/app"]["agent-new"] = "read"
	req.Advanced.Listen = "127.0.0.1:9999"
	req.General.IdentityToolsEnabled = false

	var saveResp map[string]any
	if code := postJSON(t, pageURL(s, ts)+"api/save", req, &saveResp); code != http.StatusOK {
		t.Fatalf("save: HTTP %d %v", code, saveResp)
	}
	after, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := after.Tokens["agent-trusted"].Repos["github.com/org/app"]; got != "read+commit" {
		t.Errorf("agent-trusted tier = %q, want read+commit", got)
	}
	if _, ok := after.Tokens["agent-readonly"]; ok {
		t.Error("agent-readonly should have been removed")
	}
	newTok, ok := after.Tokens["agent-new"]
	if !ok || newTok.Secret != "newsecret-0123456789abcdef" || newTok.Repos["github.com/org/app"] != "read" {
		t.Errorf("agent-new = %+v", newTok)
	}
	if after.Server.Listen != "127.0.0.1:9999" {
		t.Errorf("listen = %q, want edited value", after.Server.Listen)
	}
	if after.IdentityTools.Enabled {
		t.Errorf("identity_tools.enabled = true, want the edited false")
	}
	// Existing token secrets were filled from the loaded config (the page
	// never carried them).
	if after.Tokens["agent-trusted"].Secret != "trusted-secret-0123456789abcdef" {
		t.Errorf("agent-trusted secret not preserved: %q", after.Tokens["agent-trusted"].Secret)
	}
}

func TestSaveRotatesExistingTokenSecret(t *testing.T) {
	root := t.TempDir()
	fakeRepo(t, root, "org/app", "git@github.com:org/app.git")
	cfg := richConfig(t, root)
	path := filepath.Join(t.TempDir(), "config.json")
	if err := config.Save(path, cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}

	s, auditBuf := newTestServer(t, path, nil)
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	_, html := get(t, pageURL(s, ts))
	for _, want := range []string{"function rotateSecret(t)", "window.confirm", "textContent = 'rotate'", "rotated, unsaved"} {
		if !strings.Contains(html, want) {
			t.Errorf("editor page missing rotate UI %q", want)
		}
	}
	st := extractState(t, html)
	req := saveRequestFromState(st)
	const rotatedSecret = "rotated-secret-0123456789abcdef"
	found := false
	for i := range req.Tokens {
		if req.Tokens[i].ID == "agent-trusted" {
			req.Tokens[i].Secret = rotatedSecret
			found = true
		}
	}
	if !found {
		t.Fatal("agent-trusted missing from save request")
	}

	var saveResp map[string]any
	if code := postJSON(t, pageURL(s, ts)+"api/save", req, &saveResp); code != http.StatusOK {
		t.Fatalf("save rotation: HTTP %d %v", code, saveResp)
	}
	after, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load after rotation: %v", err)
	}
	if got := after.Tokens["agent-trusted"].Secret; got != rotatedSecret {
		t.Errorf("rotated secret = %q, want replacement", got)
	}
	if got := after.Tokens["agent-readonly"].Secret; got != "readonly-secret-0123456789abcdef" {
		t.Errorf("unrelated token secret changed: %q", got)
	}
	if got := after.Tokens["agent-trusted"].Repos["github.com/org/app"]; got != "read+commit+push+merge" {
		t.Errorf("token grants changed during rotation: %q", got)
	}
	if !reflect.DeepEqual(after.Tokens["agent-trusted"].Push, cfg.Tokens["agent-trusted"].Push) {
		t.Errorf("push rules changed during rotation")
	}

	auditText := auditBuf.String()
	if got := strings.Count(auditText, `"tool":"config_token_rotate"`); got != 1 {
		t.Errorf("rotation audit event count = %d, want 1:\n%s", got, auditText)
	}
	if !strings.Contains(auditText, `"token_id":"agent-trusted"`) {
		t.Errorf("rotation audit event missing token ID:\n%s", auditText)
	}
	if strings.Contains(auditText, rotatedSecret) || strings.Contains(auditText, "trusted-secret-0123456789abcdef") {
		t.Errorf("rotation audit contains secret material:\n%s", auditText)
	}
}

func TestMissingConfigCreatedOnSave(t *testing.T) {
	root := t.TempDir()
	fakeRepo(t, root, "org/app", "git@github.com:org/app.git")
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json") // does not exist

	s, _ := newTestServer(t, path, nil)
	if s.ConfigExisted() {
		t.Error("ConfigExisted = true for a missing file")
	}
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	// The editor renders defaults instead of failing.
	code, html := get(t, pageURL(s, ts))
	if code != http.StatusOK {
		t.Fatalf("GET page: HTTP %d", code)
	}
	st := extractState(t, html)
	if st.ConfigExisted {
		t.Error("state config_existed = true, want false")
	}
	if st.Advanced.Listen != "127.0.0.1:8765" || st.Advanced.Endpoint != "/mcp" || st.Advanced.MaxDepth != 3 {
		t.Errorf("defaults = %+v", st.Advanced)
	}
	if len(st.Tokens) != 0 || len(st.Roots) != 0 {
		t.Errorf("defaults should start empty: tokens %v roots %v", st.Tokens, st.Roots)
	}

	// Save creates the file (atomic path, 0600 on POSIX).
	req := validSaveRequest(t, root, "github.com/org/app")
	var saveResp map[string]any
	if code := postJSON(t, pageURL(s, ts)+"api/save", req, &saveResp); code != http.StatusOK {
		t.Fatalf("save: HTTP %d %v", code, saveResp)
	}
	loaded, err := config.Load(path)
	if err != nil {
		t.Fatalf("created config does not load: %v", err)
	}
	if loaded.Tokens["agent-1"].Repos["github.com/org/app"] != "read+commit" {
		t.Errorf("created config tokens = %+v", loaded.Tokens)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("created config mode = %04o, want 0600", fi.Mode().Perm())
		}
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".config-") {
			t.Errorf("leftover temp file: %s", e.Name())
		}
	}
}

func TestSaveValidationErrors(t *testing.T) {
	root := t.TempDir()
	fakeRepo(t, root, "org/app", "git@github.com:org/app.git")
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")

	s, _ := newTestServer(t, path, nil)
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	// Invalid state: no roots, short secret, no grants.
	req := validSaveRequest(t, root, "github.com/org/app")
	req.Roots = nil
	req.Tokens[0].Secret = "short"
	req.Grants = nil
	var errResp struct {
		Errors []string `json:"errors"`
	}
	if code := postJSON(t, pageURL(s, ts)+"api/save", req, &errResp); code != http.StatusBadRequest {
		t.Fatalf("save: HTTP %d, want 400 (%v)", code, errResp)
	}
	if len(errResp.Errors) == 0 {
		t.Error("expected validation errors")
	}
	// The file was NOT created.
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("config file exists after failed save: %v", err)
	}

	// A new token without a secret is rejected with a clear message.
	req = validSaveRequest(t, root, "github.com/org/app")
	req.Tokens = append(req.Tokens, tokenState{ID: "agent-2"})
	if code := postJSON(t, pageURL(s, ts)+"api/save", req, &errResp); code != http.StatusBadRequest {
		t.Fatalf("save: HTTP %d, want 400", code)
	}
	if !strings.Contains(strings.Join(errResp.Errors, " "), "no secret") {
		t.Errorf("errors = %v, want a no-secret message", errResp.Errors)
	}

	// A token left with zero grants is rejected (the schema forbids empty
	// repo maps — revoking all access means removing the token).
	req = validSaveRequest(t, root, "github.com/org/app")
	req.Tokens = append(req.Tokens, tokenState{ID: "agent-2", Secret: "0123456789abcdef0123456789abcdef"})
	if code := postJSON(t, pageURL(s, ts)+"api/save", req, &errResp); code != http.StatusBadRequest {
		t.Fatalf("save: HTTP %d, want 400", code)
	}
	if !strings.Contains(strings.Join(errResp.Errors, " "), "agent-2") {
		t.Errorf("errors = %v, want a grant-less token message", errResp.Errors)
	}
}

func TestRandomPathTokenRequired(t *testing.T) {
	root := t.TempDir()
	fakeRepo(t, root, "org/app", "git@github.com:org/app.git")
	path := filepath.Join(t.TempDir(), "config.json")
	if err := config.Save(path, richConfig(t, root)); err != nil {
		t.Fatalf("Save: %v", err)
	}
	s, _ := newTestServer(t, path, nil)
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	// Wrong path → 404 for every route.
	for _, p := range []string{"/", "/wrong/", "/wrong/api/save", "/" + s.PathToken() + "x/", "/api/save"} {
		code, _ := get(t, ts.URL+p)
		if code != http.StatusNotFound {
			t.Errorf("GET %s: HTTP %d, want 404", p, code)
		}
	}
	if code := postJSON(t, ts.URL+"/wrong/api/save", map[string]any{}, nil); code != http.StatusNotFound {
		t.Errorf("POST wrong path: HTTP %d, want 404", code)
	}
	// Right path works; wrong method 405.
	if code, _ := get(t, pageURL(s, ts)); code != http.StatusOK {
		t.Errorf("GET tokened page: HTTP %d", code)
	}
	req, _ := http.NewRequest(http.MethodGet, pageURL(s, ts)+"api/save", nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET api/save: HTTP %d, want 405", res.StatusCode)
	}
}

func TestRevealAuditLogged(t *testing.T) {
	root := t.TempDir()
	fakeRepo(t, root, "org/app", "git@github.com:org/app.git")
	path := filepath.Join(t.TempDir(), "config.json")
	if err := config.Save(path, richConfig(t, root)); err != nil {
		t.Fatalf("Save: %v", err)
	}
	s, auditBuf := newTestServer(t, path, nil)
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	// Existing token: secret returned from the loaded config, reveal audited.
	var revealResp struct {
		Secret string `json:"secret"`
	}
	code := postJSON(t, pageURL(s, ts)+"api/reveal",
		map[string]any{"token_id": "agent-trusted"}, &revealResp)
	if code != http.StatusOK || revealResp.Secret != "trusted-secret-0123456789abcdef" {
		t.Errorf("reveal: HTTP %d secret %q", code, revealResp.Secret)
	}
	if !strings.Contains(auditBuf.String(), `"tool":"config_secret_reveal"`) ||
		!strings.Contains(auditBuf.String(), `"token_id":"agent-trusted"`) {
		t.Errorf("audit log missing reveal event: %s", auditBuf.String())
	}

	// New (unsaved) token: client-carried secret echoed, still audited.
	code = postJSON(t, pageURL(s, ts)+"api/reveal",
		map[string]any{"token_id": "agent-new", "secret": "newsecret-0123456789abcdef"}, &revealResp)
	if code != http.StatusOK || revealResp.Secret != "newsecret-0123456789abcdef" {
		t.Errorf("reveal new token: HTTP %d secret %q", code, revealResp.Secret)
	}

	// Unknown token → 404.
	code = postJSON(t, pageURL(s, ts)+"api/reveal", map[string]any{"token_id": "nope"}, &revealResp)
	if code != http.StatusNotFound {
		t.Errorf("reveal unknown: HTTP %d, want 404", code)
	}
}

func TestScanEndpoint(t *testing.T) {
	root := t.TempDir()
	fakeRepo(t, root, "org/app", "git@github.com:org/app.git")
	fakeRepo(t, root, "group/sub/repo", "git@gitlab.com:group/sub/repo.git")
	fakeRepo(t, root, "local/thing", "")
	path := filepath.Join(t.TempDir(), "config.json")

	s, _ := newTestServer(t, path, nil)
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	var scanResp struct {
		Repos []repoState `json:"repos"`
		Error string      `json:"error"`
	}
	code := postJSON(t, pageURL(s, ts)+"api/scan",
		map[string]any{"roots": []string{root}, "max_depth": 3}, &scanResp)
	if code != http.StatusOK {
		t.Fatalf("scan: HTTP %d %q", code, scanResp.Error)
	}
	got := map[string]string{}
	for _, r := range scanResp.Repos {
		got[r.ID] = r.Forge
	}
	want := map[string]string{"github.com/org/app": "github", "gitlab.com/group/sub/repo": "gitlab", "no-remote/local/thing": "none"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("scan repos = %v, want %v", got, want)
	}

	// Bad max_depth → 400.
	code = postJSON(t, pageURL(s, ts)+"api/scan",
		map[string]any{"roots": []string{root}, "max_depth": 99}, &scanResp)
	if code != http.StatusBadRequest {
		t.Errorf("scan bad depth: HTTP %d, want 400", code)
	}
	// Missing root → 400 (scanner error surfaces).
	code = postJSON(t, pageURL(s, ts)+"api/scan",
		map[string]any{"roots": []string{filepath.Join(root, "nope")}, "max_depth": 3}, &scanResp)
	if code != http.StatusBadRequest {
		t.Errorf("scan missing root: HTTP %d, want 400", code)
	}
}

func TestPickFolderEndpoint(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(t.TempDir(), "config.json")

	// Picker returns a valid absolute dir.
	s, _ := newTestServer(t, path, func(ctx context.Context) (string, bool, error) {
		return root, false, nil
	})
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	var pickResp struct {
		Path      string `json:"path"`
		Cancelled bool   `json:"cancelled"`
		Error     string `json:"error"`
	}
	if code := postJSON(t, pageURL(s, ts)+"api/pick-folder", map[string]any{}, &pickResp); code != http.StatusOK || pickResp.Path != root {
		t.Errorf("pick: HTTP %d %+v", code, pickResp)
	}

	// Cancelled.
	s2, _ := newTestServer(t, path, func(ctx context.Context) (string, bool, error) {
		return "", true, nil
	})
	ts2 := httptest.NewServer(s2.Handler())
	defer ts2.Close()
	if code := postJSON(t, pageURL(s2, ts2)+"api/pick-folder", map[string]any{}, &pickResp); code != http.StatusOK || !pickResp.Cancelled {
		t.Errorf("pick cancelled: HTTP %d %+v", code, pickResp)
	}

	// Picker error → 500 with the message (the page falls back to typed paths).
	s3, _ := newTestServer(t, path, func(ctx context.Context) (string, bool, error) {
		return "", false, fmt.Errorf("no folder dialog available (install zenity or kdialog)")
	})
	ts3 := httptest.NewServer(s3.Handler())
	defer ts3.Close()
	if code := postJSON(t, pageURL(s3, ts3)+"api/pick-folder", map[string]any{}, &pickResp); code != http.StatusInternalServerError ||
		!strings.Contains(pickResp.Error, "zenity") {
		t.Errorf("pick error: HTTP %d %+v", code, pickResp)
	}

	// Picker returns a relative path → 400.
	s4, _ := newTestServer(t, path, func(ctx context.Context) (string, bool, error) {
		return "relative/path", false, nil
	})
	ts4 := httptest.NewServer(s4.Handler())
	defer ts4.Close()
	if code := postJSON(t, pageURL(s4, ts4)+"api/pick-folder", map[string]any{}, &pickResp); code != http.StatusBadRequest {
		t.Errorf("pick relative: HTTP %d, want 400", code)
	}
}

// runResult is Run's outcome in the run-loop tests.
type runResult struct {
	reason string
	err    error
}

// runEditor starts the editor on a real loopback listener and returns the
// base URL plus a channel receiving Run's result.
func runEditor(t *testing.T, s *Server) (string, chan runResult) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	ch := make(chan runResult, 1)
	go func() {
		reason, err := s.Run(context.Background(), ln)
		ch <- runResult{reason, err}
	}()
	return "http://" + ln.Addr().String() + "/" + s.PathToken() + "/", ch
}

func TestServerExitsAfterSave(t *testing.T) {
	root := t.TempDir()
	fakeRepo(t, root, "org/app", "git@github.com:org/app.git")
	path := filepath.Join(t.TempDir(), "config.json")
	s, _ := newTestServer(t, path, nil)
	base, ch := runEditor(t, s)

	req := validSaveRequest(t, root, "github.com/org/app")
	var saveResp map[string]any
	if code := postJSON(t, base+"api/save", req, &saveResp); code != http.StatusOK {
		t.Fatalf("save: HTTP %d %v", code, saveResp)
	}
	select {
	case res := <-ch:
		if res.err != nil {
			t.Fatalf("Run: %v", res.err)
		}
		if res.reason != "saved" {
			t.Errorf("reason = %q, want saved", res.reason)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("editor did not exit after save")
	}
	// The config file was written.
	if _, err := config.Load(path); err != nil {
		t.Errorf("saved config does not load: %v", err)
	}
}

func TestIdleTimeoutExits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	auditBuf := &bytes.Buffer{}
	s, err := New(Options{
		ConfigPath:  path,
		Audit:       audit.New(auditBuf, "test"),
		IdleTimeout: 300 * time.Millisecond,
		PickFolder:  func(ctx context.Context) (string, bool, error) { return "", true, nil },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, ch := runEditor(t, s)
	select {
	case res := <-ch:
		if res.err != nil {
			t.Fatalf("Run: %v", res.err)
		}
		if res.reason != "idle" {
			t.Errorf("reason = %q, want idle", res.reason)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("editor did not exit on idle timeout")
	}
	// Nothing was saved.
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("config file exists after idle exit: %v", err)
	}
}

func TestExtendResetsIdleTimeout(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	auditBuf := &bytes.Buffer{}
	s, err := New(Options{
		ConfigPath:  path,
		Audit:       audit.New(auditBuf, "test"),
		IdleTimeout: 2 * time.Second, // seconds-granularity deadlines need margin
		PickFolder:  func(ctx context.Context) (string, bool, error) { return "", true, nil },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	base, ch := runEditor(t, s)

	// The page render embeds the idle countdown fields.
	res, err := http.Get(base)
	if err != nil {
		t.Fatalf("GET page: %v", err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if !strings.Contains(string(body), "idle_deadline_unix") || !strings.Contains(string(body), "idle_timeout_seconds") {
		t.Errorf("page render missing idle countdown fields")
	}

	// Let half the timeout pass, then extend: the deadline must move into
	// the future and the server must still be alive past the original
	// deadline (the extend request reset the idle timer).
	time.Sleep(1 * time.Second)
	var extResp map[string]any
	if code := postJSON(t, base+"api/extend", map[string]any{}, &extResp); code != http.StatusOK {
		t.Fatalf("extend: HTTP %d %v", code, extResp)
	}
	deadline, ok := extResp["idle_deadline_unix"].(float64)
	if !ok || deadline <= float64(time.Now().Unix()) {
		t.Errorf("extend deadline = %v, want a future unix time", extResp["idle_deadline_unix"])
	}
	time.Sleep(1500 * time.Millisecond) // past the original 2s deadline, before the extended one
	select {
	case res := <-ch:
		t.Fatalf("editor exited early after extend: reason=%q err=%v", res.reason, res.err)
	default:
	}

	// And it still exits on idle eventually (nothing saved).
	select {
	case res := <-ch:
		if res.err != nil {
			t.Fatalf("Run: %v", res.err)
		}
		if res.reason != "idle" {
			t.Errorf("reason = %q, want idle", res.reason)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("editor did not exit on idle timeout after extend")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("config file exists after idle exit: %v", err)
	}
}

func TestInterruptExitsWithoutSaving(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	auditBuf := &bytes.Buffer{}
	s, err := New(Options{
		ConfigPath: path,
		Audit:      audit.New(auditBuf, "test"),
		PickFolder: func(ctx context.Context) (string, bool, error) { return "", true, nil },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan runResult, 1)
	go func() {
		reason, err := s.Run(ctx, ln)
		ch <- runResult{reason, err}
	}()
	// Let the server start, then interrupt (Ctrl-C).
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case res := <-ch:
		if res.err != nil {
			t.Fatalf("Run: %v", res.err)
		}
		if res.reason != "interrupt" {
			t.Errorf("reason = %q, want interrupt", res.reason)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("editor did not exit on interrupt")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("config file exists after interrupt: %v", err)
	}
}

func TestNewRefusesCorruptConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte("{ not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(Options{ConfigPath: path}); err == nil {
		t.Error("New succeeded on a corrupt config, want error")
	} else if !strings.Contains(err.Error(), "unusable") {
		t.Errorf("error = %v, want 'unusable'", err)
	}
}

// TestHostIdentityHintPrefill checks that a NEW config prefills
// host_identity from the hint (full, partial, and absent), and that an
// existing config keeps its stored identity regardless of the hint.
func TestHostIdentityHintPrefill(t *testing.T) {
	dir := t.TempDir()

	// Full hint on a missing config.
	s, err := New(Options{
		ConfigPath:       filepath.Join(dir, "a.json"),
		HostIdentityHint: config.HostIdentity{Name: "Ada Lovelace", Email: "ada@example.com"},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if s.cfg.HostIdentity.Name != "Ada Lovelace" || s.cfg.HostIdentity.Email != "ada@example.com" {
		t.Errorf("identity = %+v, want full hint", s.cfg.HostIdentity)
	}

	// Partial hint: empty fields keep the placeholder.
	s2, err := New(Options{
		ConfigPath:       filepath.Join(dir, "b.json"),
		HostIdentityHint: config.HostIdentity{Name: "Ada Lovelace"},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if s2.cfg.HostIdentity.Name != "Ada Lovelace" || s2.cfg.HostIdentity.Email != "broker@host.local" {
		t.Errorf("identity = %+v, want hint name + placeholder email", s2.cfg.HostIdentity)
	}

	// No hint: built-in placeholder.
	s3, err := New(Options{ConfigPath: filepath.Join(dir, "c.json")})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if s3.cfg.HostIdentity.Name != "Host Broker" || s3.cfg.HostIdentity.Email != "broker@host.local" {
		t.Errorf("identity = %+v, want placeholder", s3.cfg.HostIdentity)
	}

	// Existing config: hint ignored, stored identity kept.
	existingPath := filepath.Join(dir, "d.json")
	stored := &config.Config{
		Server:       config.ServerConfig{Listen: "127.0.0.1:8765", Endpoint: "/mcp"},
		Scan:         config.ScanConfig{Roots: []string{dir}, MaxDepth: 1},
		HostIdentity: config.HostIdentity{Name: "Stored Name", Email: "stored@example.com"},
		Tokens: map[string]config.Token{
			"t": {Secret: "0123456789abcdef", Repos: map[string]string{"github.com/org/app": "read"}},
		},
		Audit: config.AuditConfig{Path: filepath.Join(dir, "audit.jsonl")},
	}
	data, err := json.Marshal(stored)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(existingPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	s4, err := New(Options{
		ConfigPath:       existingPath,
		HostIdentityHint: config.HostIdentity{Name: "Hint Name", Email: "hint@example.com"},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if s4.cfg.HostIdentity.Name != "Stored Name" || s4.cfg.HostIdentity.Email != "stored@example.com" {
		t.Errorf("identity = %+v, want stored identity (hint ignored)", s4.cfg.HostIdentity)
	}
}

// TestPageFourTierUI locks the four-tier checkbox hierarchy (ADR 0005) in the
// rendered page: four permission checkboxes (read/commit/push/merge), the
// four new tier strings in the bulk setter, and no leftover three-tier
// strings anywhere in the page.
func TestPageFourTierUI(t *testing.T) {
	root := t.TempDir()
	fakeRepo(t, root, "org/app", "git@github.com:org/app.git")
	cfg := richConfig(t, root)
	path := filepath.Join(t.TempDir(), "config.json")
	if err := config.Save(path, cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}

	s, _ := newTestServer(t, path, nil)
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	code, html := get(t, pageURL(s, ts))
	if code != http.StatusOK {
		t.Fatalf("GET page: HTTP %d", code)
	}

	// The four new tier strings appear in the bulk setter dropdown.
	for _, tier := range []string{"read", "read+commit", "read+commit+push", "read+commit+push+merge"} {
		if !strings.Contains(html, `value="`+tier+`"`) {
			t.Errorf("bulk setter missing option %q", tier)
		}
	}

	// The checkbox rendering loop iterates the four permissions.
	if !strings.Contains(html, `['read', 'commit', 'push', 'merge']`) {
		t.Error("checkbox loop does not iterate [read, commit, push, merge]")
	}

	// The JS tier helpers know all four tiers.
	for _, fn := range []string{"permsOfTier", "tierOfPerms", "setPerm"} {
		if !strings.Contains(html, "function "+fn) {
			t.Errorf("page missing JS helper %s", fn)
		}
	}
	if !strings.Contains(html, "read+commit+push+merge") {
		t.Error("page JS missing the top tier string")
	}

	// No leftover three-tier strings anywhere in the page.
	for _, stale := range []string{"read+write", `"write"`, "'write'", "perms.write", "p.write"} {
		if strings.Contains(html, stale) {
			t.Errorf("page contains stale three-tier reference %q", stale)
		}
	}

	// Legend describes all four tiers.
	for _, word := range []string{"<strong>read</strong>", "<strong>commit</strong>", "<strong>push</strong>", "<strong>merge</strong>"} {
		if !strings.Contains(html, word) {
			t.Errorf("legend missing %s", word)
		}
	}
}
