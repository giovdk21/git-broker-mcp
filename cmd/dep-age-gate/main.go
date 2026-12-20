// Command dep-age-gate is a CI supply-chain check: it fails if any Go module
// dependency in the build was released more recently than a minimum age
// (default 14 days), the Go equivalent of pnpm's minimumReleaseAge.
//
// Versions in go.mod are pinned, so the gate fires exactly when someone
// updates a dependency to a release that is still "fresh" — the window in
// which a compromised release is most likely to be discovered and pulled.
//
// Release timestamps come from the module proxy's .info endpoints
// ($module/@v/$version.info). Modules the proxy cannot answer for (private
// modules, replace directives, GOPROXY=direct) are reported as warnings and
// skipped rather than failing the build.
//
// Reviewed exceptions live in a small in-repo file (default
// dep-age-gate.allow), one per line:
//
//	module@version until=YYYY-MM-DD reason="why this fresh release is accepted"
//
// An exception excuses a too-new dependency only until its expiry date
// (inclusive, UTC), so exceptions cannot rot into permanent blind spots.
// Expired, stale (no matching dependency), and no-longer-needed entries are
// reported as warnings so the file stays clean. A malformed line fails the
// run closed (exit 2).
//
// Usage:
//
//	go run ./cmd/dep-age-gate [-age 336h] [-proxy URL] [-allow dep-age-gate.allow]
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

const defaultProxy = "https://proxy.golang.org"

// dep is one module dependency with its pinned version.
type dep struct {
	path    string
	version string
}

// exception is one reviewed, time-boxed allow entry for a fresh release.
type exception struct {
	module  string
	version string
	until   time.Time // midnight UTC; valid through the end of this day
	reason  string
}

// active reports whether the exception still applies at now.
func (e exception) active(now time.Time) bool {
	return now.Before(e.until.Add(24 * time.Hour))
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout))
}

func run(args []string, out io.Writer) int {
	fs := flag.NewFlagSet("dep-age-gate", flag.ContinueOnError)
	age := fs.Duration("age", 14*24*time.Hour, "minimum release age for dependencies")
	proxy := fs.String("proxy", "", "module proxy URL (default: first GOPROXY entry, else "+defaultProxy+")")
	allow := fs.String("allow", "dep-age-gate.allow", "path to the reviewed-exceptions file (missing file means no exceptions)")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	now := time.Now()
	exc, err := loadExceptions(*allow)
	if err != nil {
		fmt.Fprintf(out, "dep-age-gate: %v\n", err)
		return 2 // policy file errors fail closed
	}

	p := *proxy
	if p == "" {
		p = firstProxy()
	}
	deps, err := listDeps()
	if err != nil {
		fmt.Fprintf(out, "dep-age-gate: list modules: %v\n", err)
		return 1
	}
	client := &http.Client{Timeout: 15 * time.Second}
	return check(client, p, deps, *age, now, exc, out)
}

// firstProxy returns the first GOPROXY entry, falling back to the public
// proxy when GOPROXY is direct/off or unreadable.
func firstProxy() string {
	out, err := exec.Command("go", "env", "GOPROXY").Output()
	if err == nil {
		first := strings.TrimSpace(strings.Split(strings.TrimSpace(string(out)), ",")[0])
		if first != "" && first != "direct" && first != "off" {
			return first
		}
	}
	return defaultProxy
}

// listDeps returns the pinned dependencies of the main module (the main
// module itself, which has no version, is skipped).
func listDeps() ([]dep, error) {
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Path}} {{.Version}}", "all").Output()
	if err != nil {
		return nil, err
	}
	var deps []dep
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		path, version, _ := strings.Cut(strings.TrimSpace(line), " ")
		if version == "" {
			continue
		}
		deps = append(deps, dep{path: path, version: version})
	}
	return deps, nil
}

var exceptionRe = regexp.MustCompile(`^(\S+)@(\S+)\s+until=(\d{4}-\d{2}-\d{2})\s+reason="(.*)"$`)

// parseException parses one allow-file line:
// module@version until=YYYY-MM-DD reason="..."
func parseException(line string) (exception, error) {
	m := exceptionRe.FindStringSubmatch(line)
	if m == nil {
		return exception{}, fmt.Errorf("malformed exception %q: want module@version until=YYYY-MM-DD reason=\"...\"", line)
	}
	until, err := time.Parse("2006-01-02", m[3])
	if err != nil {
		return exception{}, fmt.Errorf("bad until date %q: %w", m[3], err)
	}
	return exception{module: m[1], version: m[2], until: until, reason: m[4]}, nil
}

// loadExceptions reads the allow file. A missing file means no exceptions.
// Blank lines and #-comments are ignored; malformed lines are an error.
func loadExceptions(path string) ([]exception, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read exceptions file: %w", err)
	}
	var out []exception
	for i, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		e, err := parseException(line)
		if err != nil {
			return nil, fmt.Errorf("%s:%d: %w", path, i+1, err)
		}
		out = append(out, e)
	}
	return out, nil
}

// findException returns the active exception covering d, if any.
func findException(exc []exception, d dep, now time.Time) (exception, bool) {
	for _, e := range exc {
		if e.module == d.path && e.version == d.version && e.active(now) {
			return e, true
		}
	}
	return exception{}, false
}

// check reports the release age of every dependency and returns a process
// exit code: 1 if any release is younger than maxAge without an active
// exception, 0 otherwise.
func check(client *http.Client, proxy string, deps []dep, maxAge time.Duration, now time.Time, exc []exception, out io.Writer) int {
	violations := 0
	tooNew := map[dep]bool{}
	for _, d := range deps {
		t, err := releaseTime(client, proxy, d.path, d.version)
		if err != nil {
			fmt.Fprintf(out, "%-8s%-55s %-15s release time unknown (%v); skipped\n", "WARN", d.path, d.version, err)
			continue
		}
		age := now.Sub(t)
		status := "ok"
		note := ""
		if age < maxAge {
			tooNew[d] = true
			if e, ok := findException(exc, d, now); ok {
				status = "ALLOWED"
				note = fmt.Sprintf("  (exception until %s: %s)", e.until.Format("2006-01-02"), e.reason)
			} else {
				status = "TOO NEW"
				violations++
			}
		}
		fmt.Fprintf(out, "%-8s%-55s %-15s released %s (%.1f days ago)%s\n",
			status, d.path, d.version, t.Format("2006-01-02"), age.Hours()/24, note)
	}

	// Hygiene warnings keep the allow file honest: entries that expired,
	// match nothing, or are no longer needed should be deleted.
	for _, e := range exc {
		d := dep{path: e.module, version: e.version}
		switch {
		case !matchesAny(e, deps):
			fmt.Fprintf(out, "%-8sexception for %s@%s matches no current dependency; delete it\n", "WARN", e.module, e.version)
		case !e.active(now):
			fmt.Fprintf(out, "%-8sexception for %s@%s expired %s; delete it\n", "WARN", e.module, e.version, e.until.Format("2006-01-02"))
		case !tooNew[d]:
			fmt.Fprintf(out, "%-8sexception for %s@%s no longer needed (release is old enough); delete it\n", "WARN", e.module, e.version)
		}
	}

	if violations > 0 {
		fmt.Fprintf(out, "dep-age-gate: FAIL: %d dependencies released less than %.0f days ago\n",
			violations, maxAge.Hours()/24)
		return 1
	}
	fmt.Fprintf(out, "dep-age-gate: OK: all %d dependencies are at least %.0f days old or have an active exception\n",
		len(deps), maxAge.Hours()/24)
	return 0
}

func matchesAny(e exception, deps []dep) bool {
	for _, d := range deps {
		if d.path == e.module && d.version == e.version {
			return true
		}
	}
	return false
}

// infoResponse is the module proxy's .info document.
type infoResponse struct {
	Version string `json:"Version"`
	Time    string `json:"Time"`
}

// releaseTime fetches the release timestamp of one module version from the
// proxy.
func releaseTime(client *http.Client, proxy, path, version string) (time.Time, error) {
	url := strings.TrimRight(proxy, "/") + "/" + escape(path) + "/@v/" + escape(version) + ".info"
	resp, err := client.Get(url)
	if err != nil {
		return time.Time{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return time.Time{}, fmt.Errorf("proxy returned %s", resp.Status)
	}
	var info infoResponse
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return time.Time{}, fmt.Errorf("decode .info: %w", err)
	}
	t, err := time.Parse(time.RFC3339, info.Time)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse time %q: %w", info.Time, err)
	}
	return t, nil
}

// escape applies the module proxy path escaping: every uppercase letter is
// replaced by '!' followed by its lowercase form.
func escape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			b.WriteByte('!')
			c += 'a' - 'A'
		}
		b.WriteByte(c)
	}
	return b.String()
}
