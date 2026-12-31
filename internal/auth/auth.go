// Package auth provides bearer-token authentication and Origin validation
// middleware for the broker's HTTP endpoints.
//
// The MCP endpoint requires "Authorization: Bearer <secret>" on every
// request. Secrets are compared in constant time against all configured
// tokens. Browser cross-origin requests are rejected unless the origin is
// configured or same-host; non-browser clients (which send no Origin
// header) are allowed. The data-plane endpoints use OriginMiddleware
// instead: Origin validation only, with the capability URL as the credential.
package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/giovdk21/git-broker-mcp/internal/ratelimit"
)

type contextKey struct{}

// Identity is the authenticated caller, attached to the request context.
type Identity struct {
	TokenID string
}

// IdentityFrom extracts the authenticated identity from a request context.
func IdentityFrom(ctx context.Context) (Identity, bool) {
	id, ok := ctx.Value(contextKey{}).(Identity)
	return id, ok
}

// Authenticator validates bearer tokens and origins.
type Authenticator struct {
	secrets map[string][32]byte // token ID -> SHA-256 of the secret
	origins map[string]bool     // normalized allowed origins

	// FailLimit optionally rate-limits failed bearer authentication per
	// client IP on endpoints behind Middleware: once an IP's failure budget
	// is spent, further requests with a missing or invalid token get 429
	// instead of 401. Origin rejections are not counted. Nil disables the
	// limit. tools.NewHandler installs the MCP endpoint's limit here.
	FailLimit *ratelimit.Limiter
}

// New builds an Authenticator. secrets maps token ID to bearer secret;
// allowedOrigins is a list of exact origins (scheme://host[:port]).
// Secrets are stored as SHA-256 hashes so that comparison never
// short-circuits on length (see authenticate).
func New(secrets map[string]string, allowedOrigins []string) (*Authenticator, error) {
	a := &Authenticator{
		secrets: make(map[string][32]byte, len(secrets)),
		origins: make(map[string]bool, len(allowedOrigins)),
	}
	for id, s := range secrets {
		a.secrets[id] = sha256.Sum256([]byte(s))
	}
	for _, o := range allowedOrigins {
		n, err := NormalizeOrigin(o)
		if err != nil {
			return nil, err
		}
		a.origins[n] = true
	}
	return a, nil
}

// NormalizeOrigin validates an origin string and returns its canonical form:
// lowercase scheme://host[:port], no path. Only http and https schemes are
// accepted — those are the only schemes a browser Origin header can carry.
func NormalizeOrigin(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("invalid origin %q: want scheme://host[:port]", raw)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("invalid origin %q: scheme must be http or https", raw)
	}
	if u.Path != "" && u.Path != "/" {
		return "", fmt.Errorf("invalid origin %q: must not contain a path", raw)
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host), nil
}

// Middleware authenticates every request before it reaches the MCP handler.
// Failures are rejected with 401 (auth) or 403 (origin) before any tool
// dispatch. On success the token identity is attached to the request context.
func (a *Authenticator) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !a.originAllowed(r) {
			http.Error(w, "origin not allowed", http.StatusForbidden)
			return
		}
		id, ok := a.authenticate(r)
		if !ok {
			if a.FailLimit != nil && !a.FailLimit.Allow(ratelimit.ClientIP(r), time.Now()) {
				http.Error(w, "too many failed authentication attempts", http.StatusTooManyRequests)
				return
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="git-broker-mcp"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		ctx := context.WithValue(r.Context(), contextKey{}, id)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// OriginMiddleware applies only the Origin validation, without bearer
// authentication. Used for the data-plane endpoints (/dp/upload,
// /dp/download), where the single-use capability URL in the path is the
// sole credential: browser cross-origin requests are still rejected, but
// no Authorization header is required, so clients whose MCP connector
// holds the bearer secret internally (and never exposes it to the agent)
// can still stream capability-URL transfers.
func (a *Authenticator) OriginMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !a.originAllowed(r) {
			http.Error(w, "origin not allowed", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (a *Authenticator) originAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true // non-browser clients don't send Origin
	}
	u, err := url.Parse(origin)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return false // includes the "null" origin
	}
	if strings.EqualFold(u.Host, r.Host) {
		// Same-host origin: the scheme must also match how the request
		// arrived, so an http:// origin cannot ride on a TLS listener and
		// vice versa. This branch returns before the allowed_origins lookup
		// below, so the allowlist cannot override it: behind a TLS-terminating
		// proxy r.TLS is nil and a same-host https origin is rejected here
		// regardless of allowed_origins. The proxy template's Host rewrite
		// (docs/reverse-proxy.md) is what makes the allowlist path reachable
		// for browser clients.
		switch u.Scheme {
		case "http":
			return r.TLS == nil
		case "https":
			return r.TLS != nil
		default:
			return false
		}
	}
	n, err := NormalizeOrigin(origin)
	if err != nil {
		return false
	}
	return a.origins[n]
}

func (a *Authenticator) authenticate(r *http.Request) (Identity, bool) {
	h := r.Header.Get("Authorization")
	parts := strings.SplitN(h, " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") || parts[1] == "" {
		return Identity{}, false
	}
	presented := sha256.Sum256([]byte(parts[1]))
	var matched string
	for id, sum := range a.secrets {
		// Compare against every secret without early exit so timing does not
		// reveal which token matched. Both sides are fixed-size SHA-256
		// hashes, so ConstantTimeCompare never short-circuits on length
		// either — nothing about the secret (including its length) leaks.
		if subtle.ConstantTimeCompare(sum[:], presented[:]) == 1 {
			matched = id
		}
	}
	if matched == "" {
		return Identity{}, false
	}
	return Identity{TokenID: matched}, true
}
