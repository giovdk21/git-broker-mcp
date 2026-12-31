package repos

import (
	"net/url"
	"regexp"
	"strings"
)

// scpLike matches scp-like SSH syntax: [user@]host:path (no scheme, no
// leading slash). Local paths are filtered out before this is consulted.
var scpLike = regexp.MustCompile(`^(?:([^@/]+)@)?([^:/]+):(.+)$`)

// ParseOrigin derives the repo slug, host, and forge from an origin URL.
//
// Handled forms: git@github.com:org/app.git, ssh://git@host/org/app.git,
// https://host/org/app.git (also http, git schemes). Local paths (absolute,
// relative, Windows drive/UNC, file://) and unparseable URLs return ok=false;
// the caller then falls back to a path-derived identity with forge none.
//
// The slug is the full URL path minus leading/trailing slashes and a
// trailing ".git" (so GitLab subgroups survive: group/sub/repo). The host is
// the lowercased hostname with any trailing dot (FQDN form) trimmed (used by
// forge routing for GH_HOST / GITLAB_HOST). Origins with non-canonical
// percent-encoding (URL forms) or a literal % (scp-like forms, which do not
// decode) are rejected with ok=false so the caller falls back to a local
// identity rather than risking a collision with a decoded slug.
// The repo ID is composed by the caller as host + "/" + slug, so repos with
// the same path on different hosts never share an identity. Forge
// classification: explicit overrides win, then host heuristics
// (github.com or any host containing "github" -> github; same for gitlab),
// else none.
func ParseOrigin(raw string, overrides map[string]Forge) (slug, host string, forge Forge, ok bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", ForgeNone, false
	}
	var path string
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return "", "", ForgeNone, false
		}
		// Non-canonical percent-encoding is rejected fail-closed: url.Parse
		// decodes the path, so org%2Fapp would yield the same slug as the
		// legitimate org/app origin and collide with its identity. RawPath is
		// set exactly when the raw encoding differs from the canonical
		// re-encoding of the decoded path.
		if u.RawPath != "" {
			return "", "", ForgeNone, false
		}
		switch u.Scheme {
		case "http", "https", "ssh", "git":
			// A trailing dot is the FQDN form of the same DNS host
			// (github.com. == github.com); normalize so both compose the
			// same identity.
			host = strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
			path = u.Path
		default: // includes file://
			return "", "", ForgeNone, false
		}
	} else if isLocalPath(raw) {
		return "", "", ForgeNone, false
	} else if m := scpLike.FindStringSubmatch(raw); m != nil {
		host = strings.TrimSuffix(strings.ToLower(m[2]), ".")
		path = m[3]
		// scp-like paths are not percent-decoded, so a literal % would make
		// the identity depend on which URL form wrote the origin (URL forms
		// decode, this form would not). Reject fail-closed.
		if strings.Contains(path, "%") {
			return "", "", ForgeNone, false
		}
	} else {
		return "", "", ForgeNone, false
	}

	slug = cleanRepoPath(path)
	if slug == "" || host == "" {
		return "", "", ForgeNone, false
	}
	return slug, host, classifyForge(host, overrides), true
}

// OriginMechanism labels the transport of an origin string the same way
// ParseOrigin classifies it, so callers such as the doctor tool aggregate
// checks under the same buckets as the scanner. Returns "https", "ssh", or
// "local". The order mirrors ParseOrigin: URL forms first (gated on "://"),
// then local paths, then scp-like syntax — so a local path containing '@'
// (e.g. a Windows user directory) is never mislabeled ssh. The label never
// echoes the origin itself: origins are operator-configured and may embed
// credentials in userinfo.
func OriginMechanism(raw string) string {
	raw = strings.TrimSpace(raw)
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			// Unparseable URL form: ParseOrigin fails closed and the
			// caller falls back to a local identity.
			return "local"
		}
		switch strings.ToLower(u.Scheme) {
		case "http", "https":
			return "https"
		case "ssh":
			return "ssh"
		default: // git://, git+ssh://, file://, unhandled schemes — none are ssh
			return "local"
		}
	}
	if isLocalPath(raw) {
		return "local"
	}
	if scpLike.MatchString(raw) {
		return "ssh"
	}
	return "local"
}

// isLocalPath reports whether raw is a filesystem path rather than a remote
// URL: absolute POSIX, ./-relative, ~-relative, Windows drive, or UNC.
func isLocalPath(raw string) bool {
	if strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "./") ||
		strings.HasPrefix(raw, "../") || strings.HasPrefix(raw, "~") ||
		strings.HasPrefix(raw, `\\`) {
		return true
	}
	// Windows drive: D:\code or D:/code
	if len(raw) >= 3 && raw[1] == ':' && (raw[2] == '\\' || raw[2] == '/') && isLetter(raw[0]) {
		return true
	}
	return false
}

func isLetter(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

// cleanRepoPath normalizes a URL path to a repo slug: strips one leading and
// any trailing slashes plus a trailing ".git", and rejects empty, dot, or
// traversal segments (so "//app" or "/../app" are refused, not collapsed).
func cleanRepoPath(p string) string {
	p = strings.TrimSuffix(p, "/")
	p = strings.TrimPrefix(p, "/")
	p = strings.TrimSuffix(p, ".git")
	if p == "" {
		return ""
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return ""
		}
	}
	return p
}

// classifyForge maps a hostname to a forge. Explicit overrides win over the
// built-in heuristics.
func classifyForge(host string, overrides map[string]Forge) Forge {
	host = strings.ToLower(host)
	if f, ok := overrides[host]; ok {
		return f
	}
	switch {
	case host == "github.com" || strings.Contains(host, "github"):
		return ForgeGitHub
	case host == "gitlab.com" || strings.Contains(host, "gitlab"):
		return ForgeGitLab
	default:
		return ForgeNone
	}
}
