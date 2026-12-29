package acl

import (
	"strings"
	"testing"
)

func TestParseTier(t *testing.T) {
	valid := map[string]Tier{
		"read":                   TierRead,
		"read+commit":            TierCommit,
		"read+commit+push":       TierPush,
		"read+commit+push+merge": TierMerge,
		" read ":                 TierRead,
	}
	for s, want := range valid {
		got, err := ParseTier(s)
		if err != nil || got != want {
			t.Errorf("ParseTier(%q) = %v, %v; want %v, nil", s, got, err, want)
		}
	}
	// Old three-tier strings are rejected (fail-loud, pre-release project).
	for _, s := range []string{"", "write", "read+write", "read+write+merge", "read+merge", "commit", "push", "merge", "admin", "READ"} {
		if _, err := ParseTier(s); err == nil {
			t.Errorf("ParseTier(%q): expected error, got nil", s)
		}
	}
}

func TestTierOrdering(t *testing.T) {
	if !TierRead.Allows(TierRead) {
		t.Error("read should allow read")
	}
	if TierRead.Allows(TierCommit) {
		t.Error("read should not allow commit")
	}
	if !TierCommit.Allows(TierRead) || !TierCommit.Allows(TierCommit) {
		t.Error("commit should allow read and commit")
	}
	if TierCommit.Allows(TierPush) {
		t.Error("commit should not allow push")
	}
	if !TierPush.Allows(TierCommit) || !TierPush.Allows(TierPush) || !TierPush.Allows(TierRead) {
		t.Error("push should allow read, commit, and push")
	}
	if TierPush.Allows(TierMerge) {
		t.Error("push should not allow merge")
	}
	if !TierMerge.Allows(TierMerge) || !TierMerge.Allows(TierPush) ||
		!TierMerge.Allows(TierCommit) || !TierMerge.Allows(TierRead) {
		t.Error("merge should allow everything")
	}
	if TierNone.Allows(TierRead) {
		t.Error("none should allow nothing")
	}
}

func TestTierString(t *testing.T) {
	for tier, want := range map[Tier]string{
		TierNone: "none", TierRead: "read", TierCommit: "read+commit",
		TierPush: "read+commit+push", TierMerge: "read+commit+push+merge",
	} {
		if got := tier.String(); got != want {
			t.Errorf("Tier(%d).String() = %q, want %q", tier, got, want)
		}
	}
}

func TestTierStringRoundTrip(t *testing.T) {
	for _, tier := range []Tier{TierRead, TierCommit, TierPush, TierMerge} {
		got, err := ParseTier(tier.String())
		if err != nil || got != tier {
			t.Errorf("ParseTier(%q) = %v, %v; want %v, nil", tier.String(), got, err, tier)
		}
	}
}

func newTestACL(t *testing.T) *ACL {
	t.Helper()
	a, err := New([]TokenConfig{
		{ID: "reader", Repos: map[string]string{"github.com/org/app": "read"}},
		{ID: "committer", Repos: map[string]string{"github.com/org/app": "read+commit", "github.com/org/infra": "read+commit+push+merge"}},
		{ID: "pusher", Repos: map[string]string{"github.com/org/app": "read+commit+push"},
			Push: &PushConfig{Allow: []string{"feature/*", "agent/**"}, Deny: []string{"main", "master"}}},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

func TestAuthorizeMatrix(t *testing.T) {
	a := newTestACL(t)
	tests := []struct {
		token, repo string
		required    Tier
		want        bool
	}{
		{"reader", "github.com/org/app", TierRead, true},
		{"reader", "github.com/org/app", TierCommit, false},
		{"reader", "org/other", TierRead, false},
		{"committer", "github.com/org/app", TierCommit, true},
		{"committer", "github.com/org/app", TierPush, false},
		{"committer", "github.com/org/app", TierMerge, false},
		{"committer", "github.com/org/infra", TierMerge, true},
		{"committer", "github.com/org/infra", TierPush, true},
		{"committer", "github.com/org/infra", TierRead, true},
		{"pusher", "github.com/org/app", TierPush, true},
		{"pusher", "github.com/org/app", TierMerge, false},
		{"pusher", "github.com/org/app", TierCommit, true},
		{"nosuchtoken", "github.com/org/app", TierRead, false},
		{"reader", "github.com/org/app", TierNone, false},
	}
	for _, tt := range tests {
		if got := a.Authorize(tt.token, tt.repo, tt.required); got != tt.want {
			t.Errorf("Authorize(%q, %q, %v) = %v, want %v", tt.token, tt.repo, tt.required, got, tt.want)
		}
	}
}

func TestCheckPushDefaults(t *testing.T) {
	a := newTestACL(t)
	// "committer" has no explicit push rules: main/master denied, rest allowed.
	for _, branch := range []string{"main", "master"} {
		if err := a.CheckPush("committer", branch); err == nil {
			t.Errorf("CheckPush(committer, %q): expected denial", branch)
		}
	}
	for _, branch := range []string{"feature/x", "agent/y", "dev"} {
		if err := a.CheckPush("committer", branch); err != nil {
			t.Errorf("CheckPush(committer, %q): unexpected denial: %v", branch, err)
		}
	}
}

func TestCheckPushExplicitRules(t *testing.T) {
	a := newTestACL(t)
	// "pusher": allow feature/* and agent/**, deny main/master.
	if err := a.CheckPush("pusher", "feature/x"); err != nil {
		t.Errorf("feature/x: unexpected denial: %v", err)
	}
	if err := a.CheckPush("pusher", "feature/x/y"); err == nil {
		t.Error("feature/x/y: expected denial (feature/* is single-segment)")
	}
	if err := a.CheckPush("pusher", "agent/x/y"); err != nil {
		t.Errorf("agent/x/y: unexpected denial: %v", err)
	}
	if err := a.CheckPush("pusher", "dev"); err == nil {
		t.Error("dev: expected denial (not in allow list)")
	}
	if err := a.CheckPush("pusher", "main"); err == nil {
		t.Error("main: expected denial (deny wins over allow)")
	}
	if err := a.CheckPush("nosuchtoken", "feature/x"); err == nil {
		t.Error("unknown token: expected error")
	}
}

func TestNewErrors(t *testing.T) {
	if _, err := New([]TokenConfig{{ID: "a", Repos: map[string]string{"r": "bogus"}}}); err == nil {
		t.Error("invalid tier: expected error")
	}
	// Old tier strings fail loud.
	if _, err := New([]TokenConfig{{ID: "a", Repos: map[string]string{"r": "read+write"}}}); err == nil {
		t.Error("old tier string read+write: expected error")
	}
	if _, err := New([]TokenConfig{{ID: "a", Repos: map[string]string{"r": "read+write+merge"}}}); err == nil {
		t.Error("old tier string read+write+merge: expected error")
	}
	if _, err := New([]TokenConfig{
		{ID: "a", Repos: map[string]string{"r": "read"}},
		{ID: "a", Repos: map[string]string{"r": "read"}},
	}); err == nil {
		t.Error("duplicate token ID: expected error")
	}
	if _, err := New([]TokenConfig{{ID: "a", Repos: map[string]string{"r": "read"},
		Push: &PushConfig{Allow: []string{"x/[bd"}}}}); err == nil || !strings.Contains(err.Error(), "push allow") {
		t.Errorf("bad glob: expected push allow error, got %v", err)
	}
}

func TestTokenIDsSorted(t *testing.T) {
	a := newTestACL(t)
	ids := a.TokenIDs()
	want := []string{"committer", "pusher", "reader"}
	if len(ids) != len(want) {
		t.Fatalf("TokenIDs() = %v, want %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Errorf("TokenIDs()[%d] = %q, want %q", i, ids[i], want[i])
		}
	}
}
