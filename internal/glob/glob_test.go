package glob

import "testing"

func TestMatch(t *testing.T) {
	tests := []struct {
		pattern string
		name    string
		want    bool
	}{
		{"feature/*", "feature/foo", true},
		{"feature/*", "feature/foo/bar", false},
		{"feature/*", "feature", false},
		{"feature/*", "feature/", true},
		{"feature/**", "feature", true},
		{"feature/**", "feature/foo", true},
		{"feature/**", "feature/foo/bar", true},
		{"feature/**", "other/foo", false},
		{"**/node_modules/**", "node_modules", true},
		{"**/node_modules/**", "a/node_modules", true},
		{"**/node_modules/**", "a/node_modules/b", true},
		{"**/node_modules/**", "node_modules/b", true},
		{"**/node_modules/**", "a/b", false},
		{"main", "main", true},
		{"main", "master", false},
		{"main", "main/x", false},
		{"agent/?", "agent/x", true},
		{"agent/?", "agent/xy", false},
		{"rel/[ab]", "rel/a", true},
		{"rel/[ab]", "rel/c", false},
		{"rel/[!ab]", "rel/c", true},
		{"rel/[!ab]", "rel/a", false},
		{"*.gen", "x.gen", true},
		{"*.gen", "x.gen/y", false},
		{"**", "a/b/c", true},
		{"**", "", true},
		{"a\\*b", "a*b", true},
		{"a\\*b", "axb", false},
		{"", "", true},
		{"", "x", false},
	}
	for _, tt := range tests {
		got, err := Match(tt.pattern, tt.name)
		if err != nil {
			t.Errorf("Match(%q, %q): unexpected error: %v", tt.pattern, tt.name, err)
			continue
		}
		if got != tt.want {
			t.Errorf("Match(%q, %q) = %v, want %v", tt.pattern, tt.name, got, tt.want)
		}
	}
}

func TestCompileErrors(t *testing.T) {
	for _, pattern := range []string{"a/[bc", "a/[]"} {
		if _, err := Compile(pattern); err == nil {
			t.Errorf("Compile(%q): expected error, got nil", pattern)
		}
	}
}

func TestCompileValid(t *testing.T) {
	for _, pattern := range []string{"", "**", "a/**/b", "*[0-9]", "a/?/c"} {
		if _, err := Compile(pattern); err != nil {
			t.Errorf("Compile(%q): unexpected error: %v", pattern, err)
		}
	}
}
