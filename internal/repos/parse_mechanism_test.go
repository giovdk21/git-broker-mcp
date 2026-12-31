package repos

import "testing"

// TestOriginMechanism locks the shared transport classification the doctor
// tool delegates to. The order mirrors ParseOrigin: URL forms first (gated
// on "://"), then local paths, then scp-like syntax — so an '@' inside a
// local path never reads as ssh.
func TestOriginMechanism(t *testing.T) {
	cases := map[string]string{
		"https://github.com/org/app.git":        "https",
		"http://example.com/org/app.git":        "https",
		"git@github.com:org/app.git":            "ssh",
		"ssh://git@example.com/org/app.git":     "ssh",
		"git://example.com/org/app.git":         "local", // obsolete git protocol — buckets local, not ssh
		"git+ssh://git@example.com/org/app.git": "local", // unsupported by git — fails closed to local
		"/tmp/local/app.git":                    "local",
		`C:\repos\app.git`:                      "local",
		`C:\Users\foo@bar\repo`:                 "local",
		"../rel@path/app.git":                   "local",
		"file:///tmp/app.git":                   "local",
		"https://[::1":                          "local", // unparseable URL form fails closed to local
	}
	for in, want := range cases {
		if got := OriginMechanism(in); got != want {
			t.Errorf("OriginMechanism(%q) = %q, want %q", in, got, want)
		}
	}
}
