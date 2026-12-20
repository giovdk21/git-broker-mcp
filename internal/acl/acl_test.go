package acl

import (
	"strings"
	"testing"
)

func TestParseTier(t *testing.T) {
	valid := map[string]Tier{
		"read":             TierRead,
		"read+write":       TierWrite,
		"read+write+merge": TierMerge,
		" read ":           TierRead,
	}
	for s, want := range valid {
		got, err := ParseTier(s)
		if err != nil || got != want {
			t.Errorf("ParseTier(%q) = %v, %v; want %v, nil", s, got, err, want)
		}
	}
	for _, s := range []string{"", "write", "read+merge", "admin", "READ"} {
		if _, err := ParseTier(s); err == nil {
			t.Errorf("ParseTier(%q): expected error, got nil", s)
		}
	}
}

func TestTierOrdering(t *testing.T) {
	if !TierRead.Allows(TierRead) {
		t.Error("read should allow read")
	}
	if TierRead.Allows(TierWrite) {
		t.Error("read should not allow write")
	}
	if !TierWrite.Allows(TierRead) || !TierWrite.Allows(TierWrite) {
		t.Error("write should allow read and write")
	}
	if TierWrite.Allows(TierMerge) {
		t.Error("write should not allow merge")
	}
	if !TierMerge.Allows(TierMerge) || !TierMerge.Allows(TierRead) {
		t.Error("merge should allow everything")
	}
	if TierNone.Allows(TierRead) {
		t.Error("none should allow nothing")
	}
}

func TestTierString(t *testing.T) {
	for tier, want := range map[Tier]string{
		TierNone: "none", TierRead: "read", TierWrite: "read+write", TierMerge: "read+write+merge",
	} {
		if got := tier.String(); got != want {
			t.Errorf("Tier(%d).String() = %q, want %q", tier, got, want)
		}
	}
}

func newTestACL(t *testing.T) *ACL {
	t.Helper()
	a, err := New([]TokenConfig{
		{ID: "reader", Repos: map[string]string{"org/app": "read"}},
		{ID: "writer", Repos: map[string]string{"org/app": "read+write", "org/infra": "read+write+merge"}},
		{ID: "pusher", Repos: map[string]string{"org/app": "read+write"},
			Push: &PushConfig{Allow: []string{"feature/*", "agent/**"}, Deny: []string{"main", "master"}}},
		{ID: "forcer", Repos: map[string]string{"org/app": "read+write"},
			Push: &PushConfig{ForcePush: true}},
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
		{"reader", "org/app", TierRead, true},
		{"reader", "org/app", TierWrite, false},
		{"reader", "org/other", TierRead, false},
		{"writer", "org/app", TierWrite, true},
		{"writer", "org/app", TierMerge, false},
		{"writer", "org/infra", TierMerge, true},
		{"writer", "org/infra", TierRead, true},
		{"nosuchtoken", "org/app", TierRead, false},
		{"reader", "org/app", TierNone, false},
	}
	for _, tt := range tests {
		if got := a.Authorize(tt.token, tt.repo, tt.required); got != tt.want {
			t.Errorf("Authorize(%q, %q, %v) = %v, want %v", tt.token, tt.repo, tt.required, got, tt.want)
		}
	}
}

func TestCheckPushDefaults(t *testing.T) {
	a := newTestACL(t)
	// "writer" has no explicit push rules: main/master denied, rest allowed,
	// no force-push.
	for _, branch := range []string{"main", "master"} {
		if err := a.CheckPush("writer", branch, false); err == nil {
			t.Errorf("CheckPush(writer, %q): expected denial", branch)
		}
	}
	for _, branch := range []string{"feature/x", "agent/y", "dev"} {
		if err := a.CheckPush("writer", branch, false); err != nil {
			t.Errorf("CheckPush(writer, %q): unexpected denial: %v", branch, err)
		}
	}
	if err := a.CheckPush("writer", "feature/x", true); err == nil {
		t.Error("CheckPush(writer, force): expected denial")
	}
}

func TestCheckPushExplicitRules(t *testing.T) {
	a := newTestACL(t)
	// "pusher": allow feature/* and agent/**, deny main/master.
	if err := a.CheckPush("pusher", "feature/x", false); err != nil {
		t.Errorf("feature/x: unexpected denial: %v", err)
	}
	if err := a.CheckPush("pusher", "feature/x/y", false); err == nil {
		t.Error("feature/x/y: expected denial (feature/* is single-segment)")
	}
	if err := a.CheckPush("pusher", "agent/x/y", false); err != nil {
		t.Errorf("agent/x/y: unexpected denial: %v", err)
	}
	if err := a.CheckPush("pusher", "dev", false); err == nil {
		t.Error("dev: expected denial (not in allow list)")
	}
	if err := a.CheckPush("pusher", "main", false); err == nil {
		t.Error("main: expected denial (deny wins over allow)")
	}
	// "forcer": force-push allowed, default deny list still applies.
	if err := a.CheckPush("forcer", "feature/x", true); err != nil {
		t.Errorf("forcer force-push: unexpected denial: %v", err)
	}
	if err := a.CheckPush("forcer", "main", true); err == nil {
		t.Error("forcer main: expected denial")
	}
	if err := a.CheckPush("nosuchtoken", "feature/x", false); err == nil {
		t.Error("unknown token: expected error")
	}
}

func TestNewErrors(t *testing.T) {
	if _, err := New([]TokenConfig{{ID: "a", Repos: map[string]string{"r": "bogus"}}}); err == nil {
		t.Error("invalid tier: expected error")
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
	want := []string{"forcer", "pusher", "reader", "writer"}
	if len(ids) != len(want) {
		t.Fatalf("TokenIDs() = %v, want %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Errorf("TokenIDs()[%d] = %q, want %q", i, ids[i], want[i])
		}
	}
}
