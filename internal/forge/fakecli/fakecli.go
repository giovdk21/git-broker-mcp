// Package fakecli turns a Go test binary into a fake gh/glab CLI for tests
// of the forge executor (internal/forge) and the forge-backed tools
// (internal/tools). It is imported only by test files, so it never links
// into the broker binary.
//
// Usage: each test package's TestMain calls Dispatch(os.Args) before
// m.Run(). When the code under test executes the test binary as a forge CLI
// (forge.gh_binary / forge.glab_binary pointed at os.Executable()),
// Dispatch runs the fake instead of the test suite. Any other invocation
// (normal `go test`) is ignored.
//
// The fake runs with the repo directory as cwd (the executor sets cmd.Dir)
// and is controlled by files in that directory:
//
//	fakecli-auth-fail     if present, `auth status` exits 1 (preflight failure)
//	fakecli-resp-<n>.out  stdout of the n-th non-auth call (1-based)
//	fakecli-resp-<n>.err  stderr of the n-th non-auth call
//	fakecli-resp-<n>.exit exit code of the n-th non-auth call (default 0)
//	fakecli-calls.jsonl   appended record of every call (argv + forge env),
//	                      including auth preflights (which do not consume
//	                      response numbers)
package fakecli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Dispatch runs the fake CLI when args look like a forge CLI invocation
// (first argument is a known subcommand). It never returns in that case —
// the fake exits the process with the scripted code. It returns false for
// normal test-binary invocations.
func Dispatch(args []string) bool {
	if len(args) < 2 {
		return false
	}
	switch args[1] {
	case "pr", "mr", "issue", "auth", "api", "run", "release", "repo":
	default:
		return false
	}
	run(args[1:])
	return true // unreachable: run exits
}

func run(argv []string) {
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, "fakecli: getwd:", err)
		os.Exit(2)
	}
	record(cwd, argv)

	if argv[0] == "auth" && len(argv) > 1 && argv[1] == "status" {
		if _, err := os.Stat(filepath.Join(cwd, "fakecli-auth-fail")); err == nil {
			fmt.Fprintln(os.Stderr, "fakecli: not logged in to any hosts")
			os.Exit(1)
		}
		fmt.Fprintln(os.Stdout, "Logged in to example.com as fakecli")
		os.Exit(0)
	}

	n := nextCount(cwd)
	code := 0
	if b, err := os.ReadFile(filepath.Join(cwd, fmt.Sprintf("fakecli-resp-%d.exit", n))); err == nil {
		code, _ = strconv.Atoi(strings.TrimSpace(string(b)))
	}
	if b, err := os.ReadFile(filepath.Join(cwd, fmt.Sprintf("fakecli-resp-%d.out", n))); err == nil {
		os.Stdout.Write(b)
	}
	if b, err := os.ReadFile(filepath.Join(cwd, fmt.Sprintf("fakecli-resp-%d.err", n))); err == nil {
		os.Stderr.Write(b)
	}
	os.Exit(code)
}

// nextCount increments and returns the response counter in cwd.
func nextCount(cwd string) int {
	p := filepath.Join(cwd, "fakecli-count")
	n := 0
	if b, err := os.ReadFile(p); err == nil {
		n, _ = strconv.Atoi(strings.TrimSpace(string(b)))
	}
	n++
	if err := os.WriteFile(p, []byte(strconv.Itoa(n)), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "fakecli: write count:", err)
		os.Exit(2)
	}
	return n
}

// CallRecord is one recorded CLI invocation.
type CallRecord struct {
	Argv []string          `json:"argv"`
	Env  map[string]string `json:"env"`
}

// record appends one call record to fakecli-calls.jsonl in cwd. The env
// capture is limited to forge-relevant variables (GH_*, GLAB_*, GITLAB_*).
func record(cwd string, argv []string) {
	env := map[string]string{}
	for _, e := range os.Environ() {
		k, v, ok := strings.Cut(e, "=")
		if !ok {
			continue
		}
		if strings.HasPrefix(k, "GH_") || strings.HasPrefix(k, "GLAB_") || strings.HasPrefix(k, "GITLAB_") {
			env[k] = v
		}
	}
	b, err := json.Marshal(CallRecord{Argv: argv, Env: env})
	if err != nil {
		return
	}
	f, err := os.OpenFile(filepath.Join(cwd, "fakecli-calls.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	f.Write(append(b, '\n'))
}

// ReadCalls reads the recorded calls from dir (the repo cwd).
func ReadCalls(t testing.TB, dir string) []CallRecord {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "fakecli-calls.jsonl"))
	if err != nil {
		return nil
	}
	var out []CallRecord
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line == "" {
			continue
		}
		var r CallRecord
		if err := json.Unmarshal([]byte(line), &r); err == nil {
			out = append(out, r)
		}
	}
	return out
}

// WriteResp scripts the n-th non-auth call's stdout/stderr/exit code in dir.
func WriteResp(t testing.TB, dir string, n int, stdout, stderr string, exit int) {
	t.Helper()
	if stdout != "" {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("fakecli-resp-%d.out", n)), []byte(stdout), 0o600); err != nil {
			t.Fatalf("write resp: %v", err)
		}
	}
	if stderr != "" {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("fakecli-resp-%d.err", n)), []byte(stderr), 0o600); err != nil {
			t.Fatalf("write resp: %v", err)
		}
	}
	if exit != 0 {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("fakecli-resp-%d.exit", n)), []byte(strconv.Itoa(exit)), 0o600); err != nil {
			t.Fatalf("write resp: %v", err)
		}
	}
}
