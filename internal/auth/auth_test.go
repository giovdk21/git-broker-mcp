package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

const (
	aliceSecret = "secret-alice-0001"
	bobSecret   = "secret-bob-00002"
)

func newTestAuth(t *testing.T) *Authenticator {
	t.Helper()
	a, err := New(map[string]string{
		"alice": aliceSecret,
		"bob":   bobSecret,
	}, []string{"https://app.example.com"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

// roundTrip runs one request through the middleware and records what the
// protected handler saw.
func roundTrip(a *Authenticator, req *http.Request) (status int, identity Identity, identityOK bool) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		identity, identityOK = IdentityFrom(r.Context())
		w.WriteHeader(http.StatusOK)
	})
	rec := httptest.NewRecorder()
	a.Middleware(next).ServeHTTP(rec, req)
	return rec.Code, identity, identityOK
}

func TestValidToken(t *testing.T) {
	a := newTestAuth(t)
	for token, wantID := range map[string]string{"alice": aliceSecret, "bob": bobSecret} {
		req := httptest.NewRequest("POST", "/mcp", nil)
		req.Header.Set("Authorization", "Bearer "+wantID)
		status, id, ok := roundTrip(a, req)
		if status != http.StatusOK || !ok || id.TokenID != token {
			t.Errorf("token %q: status=%d identity=%+v ok=%v", token, status, id, ok)
		}
	}
}

func TestInvalidTokens(t *testing.T) {
	a := newTestAuth(t)
	for name, header := range map[string]string{
		"missing":                            "",
		"wrong secret":                       "Bearer secret-alice-9999",
		"basic auth":                         "Basic dXNlcjpwYXNz",
		"bearer no token":                    "Bearer",
		"empty bearer":                       "Bearer ",
		"wrong scheme case ok but bad token": "bearer wrong",
	} {
		req := httptest.NewRequest("POST", "/mcp", nil)
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		status, _, ok := roundTrip(a, req)
		if status != http.StatusUnauthorized {
			t.Errorf("%s: status=%d, want 401", name, status)
		}
		if ok {
			t.Errorf("%s: identity unexpectedly attached", name)
		}
	}
}

func TestBearerSchemeCaseInsensitive(t *testing.T) {
	a := newTestAuth(t)
	req := httptest.NewRequest("POST", "/mcp", nil)
	req.Header.Set("Authorization", "bearer "+aliceSecret)
	status, id, ok := roundTrip(a, req)
	if status != http.StatusOK || !ok || id.TokenID != "alice" {
		t.Errorf("lowercase bearer: status=%d identity=%+v ok=%v", status, id, ok)
	}
}

func TestOriginValidation(t *testing.T) {
	a := newTestAuth(t)
	tests := []struct {
		name   string
		origin string
		host   string
		want   int
	}{
		{"no origin header", "", "broker.local:8765", http.StatusOK},
		{"configured origin", "https://app.example.com", "broker.local:8765", http.StatusOK},
		{"configured origin case-insensitive", "HTTPS://APP.EXAMPLE.COM", "broker.local:8765", http.StatusOK},
		{"same host", "http://broker.local:8765", "broker.local:8765", http.StatusOK},
		{"same host, https origin on plain-http request", "https://broker.local:8765", "broker.local:8765", http.StatusForbidden},
		{"same host, non-http scheme", "ftp://broker.local:8765", "broker.local:8765", http.StatusForbidden},
		{"evil origin", "https://evil.example.com", "broker.local:8765", http.StatusForbidden},
		{"null origin", "null", "broker.local:8765", http.StatusForbidden},
		{"origin with path", "https://app.example.com/x", "broker.local:8765", http.StatusForbidden},
		{"different port", "http://broker.local:9999", "broker.local:8765", http.StatusForbidden},
	}
	for _, tt := range tests {
		req := httptest.NewRequest("POST", "http://"+tt.host+"/mcp", nil)
		req.Host = tt.host
		if tt.origin != "" {
			req.Header.Set("Origin", tt.origin)
		}
		req.Header.Set("Authorization", "Bearer "+aliceSecret)
		status, _, _ := roundTrip(a, req)
		if status != tt.want {
			t.Errorf("%s: status=%d, want %d", tt.name, status, tt.want)
		}
	}
}

func TestNormalizeOrigin(t *testing.T) {
	good := map[string]string{
		"https://app.example.com":  "https://app.example.com",
		"HTTPS://APP.Example.COM":  "https://app.example.com",
		"http://localhost:3000":    "http://localhost:3000",
		"https://app.example.com/": "https://app.example.com",
	}
	for raw, want := range good {
		got, err := NormalizeOrigin(raw)
		if err != nil || got != want {
			t.Errorf("NormalizeOrigin(%q) = %q, %v; want %q, nil", raw, got, err, want)
		}
	}
	for _, raw := range []string{"", "null", "app.example.com", "https://", "https://app.example.com/path", "ftp://x/y", "ftp://x"} {
		if _, err := NormalizeOrigin(raw); err == nil {
			t.Errorf("NormalizeOrigin(%q): expected error", raw)
		}
	}
}

func TestNewRejectsBadOrigin(t *testing.T) {
	if _, err := New(map[string]string{"a": "secret-secret-001"}, []string{"not-an-origin"}); err == nil {
		t.Error("expected error for bad configured origin")
	}
}
