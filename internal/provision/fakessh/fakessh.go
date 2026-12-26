// Package fakessh turns a Go test binary into a fake ssh-keygen /
// ssh-keyscan for tests of the init wizard (internal/provision). It is
// imported only by test files, so it never links into the broker binary.
//
// Usage: the test package's TestMain calls Dispatch(os.Args) before
// m.Run(). Tests install the fake with Install, which copies the test
// binary to files named ssh-keygen(.exe) / ssh-keyscan(.exe), and point
// provision.Options.SSHKeygenPath / SSHKeyscanPath at them. Dispatch runs
// the fake when the invoked binary's base name matches; any other
// invocation (normal `go test`) is ignored.
//
// The fake runs with the broker HOME as cwd (the executor sets cmd.Dir)
// and is controlled by files in that directory:
//
//	fakessh-keygen-fail    if present, keygen exits 1
//	fakessh-keyscan-fail   if present, keyscan exits 1
//	fakessh-keyscan.out    stdout of ssh-keyscan (default: one scripted line)
//	fakessh-calls.jsonl    appended record of every call (tool + argv)
package fakessh

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Dispatch runs the fake when the invoked binary is named ssh-keygen or
// ssh-keyscan (matching the installed copies). It never returns in that
// case — the fake exits the process with the scripted code. It returns
// false for normal test-binary invocations.
func Dispatch(args []string) bool {
	if len(args) == 0 {
		return false
	}
	base := strings.TrimSuffix(strings.ToLower(filepath.Base(args[0])), ".exe")
	switch base {
	case "ssh-keygen":
		runKeygen(args[1:])
	case "ssh-keyscan":
		runKeyscan(args[1:])
	default:
		return false
	}
	return true // unreachable: the run* functions exit
}

// CallRecord is one recorded fake invocation.
type CallRecord struct {
	Tool string   `json:"tool"`
	Argv []string `json:"argv"`
}

// record appends one call record to fakessh-calls.jsonl in cwd.
func record(tool string, argv []string) {
	cwd, err := os.Getwd()
	if err != nil {
		return
	}
	b, err := json.Marshal(CallRecord{Tool: tool, Argv: argv})
	if err != nil {
		return
	}
	f, err := os.OpenFile(filepath.Join(cwd, "fakessh-calls.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	f.Write(append(b, '\n'))
}

// ReadCalls reads the recorded calls from dir (the broker HOME cwd).
func ReadCalls(t testing.TB, dir string) []CallRecord {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "fakessh-calls.jsonl"))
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

// runKeygen fakes ssh-keygen. "-lf <file>" prints a scripted fingerprint
// line; otherwise it parses -f <path> and -C <comment> and writes a fake
// keypair (private 0600, public 0644), refusing to overwrite existing
// files like the real tool's fail-closed prompt behavior.
func runKeygen(argv []string) {
	record("ssh-keygen", argv)
	cwd, _ := os.Getwd()

	if hasFlag(argv, "-lf") {
		file := lastArg(argv)
		fmt.Printf("256 SHA256:fakefingerprint0000000000000000000000000000000 %s (ED25519)\n", file)
		os.Exit(0)
	}

	if _, err := os.Stat(filepath.Join(cwd, "fakessh-keygen-fail")); err == nil {
		fmt.Fprintln(os.Stderr, "fakessh: scripted keygen failure")
		os.Exit(1)
	}
	path := flagValue(argv, "-f")
	comment := flagValue(argv, "-C")
	if path == "" {
		fmt.Fprintln(os.Stderr, "fakessh: keygen without -f")
		os.Exit(1)
	}
	if _, err := os.Stat(path); err == nil {
		fmt.Fprintln(os.Stderr, "fakessh: refusing to overwrite existing key")
		os.Exit(1)
	}
	if err := os.WriteFile(path, []byte("FAKE-PRIVATE-KEY "+comment+"\n"), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "fakessh: write private key:", err)
		os.Exit(1)
	}
	pub := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFakeFakeFakeFakeFakeFakeFakeFakeFake " + comment + "\n"
	if err := os.WriteFile(path+".pub", []byte(pub), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "fakessh: write public key:", err)
		os.Exit(1)
	}
	os.Exit(0)
}

// runKeyscan fakes ssh-keyscan <host>: prints the scripted known_hosts
// line(s) from fakessh-keyscan.out, or a deterministic default.
func runKeyscan(argv []string) {
	record("ssh-keyscan", argv)
	cwd, _ := os.Getwd()
	if _, err := os.Stat(filepath.Join(cwd, "fakessh-keyscan-fail")); err == nil {
		fmt.Fprintln(os.Stderr, "fakessh: scripted keyscan failure")
		os.Exit(1)
	}
	host := lastArg(argv)
	if b, err := os.ReadFile(filepath.Join(cwd, "fakessh-keyscan.out")); err == nil {
		os.Stdout.Write(b)
	} else {
		fmt.Printf("%s ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFakeFakeFakeFakeFakeFakeFakeFakeFake\n", host)
	}
	os.Exit(0)
}

// Install copies the test binary to dir/ssh-keygen(.exe) and
// dir/ssh-keyscan(.exe) and returns the paths to point
// provision.Options.SSHKeygenPath / SSHKeyscanPath at.
func Install(t testing.TB, dir string) (keygen, keyscan string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir fakebin: %v", err)
	}
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
	}
	keygen = filepath.Join(dir, "ssh-keygen"+suffix)
	keyscan = filepath.Join(dir, "ssh-keyscan"+suffix)
	for _, dst := range []string{keygen, keyscan} {
		if err := copyFile(exe, dst); err != nil {
			t.Fatalf("install fake %s: %v", dst, err)
		}
	}
	return keygen, keyscan
}

// copyFile copies src to dst (0700).
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o700)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	return out.Close()
}

// hasFlag reports whether argv contains the exact flag.
func hasFlag(argv []string, flag string) bool {
	for _, a := range argv {
		if a == flag {
			return true
		}
	}
	return false
}

// flagValue returns the value following flag in argv, or "".
func flagValue(argv []string, flag string) string {
	for i, a := range argv {
		if a == flag && i+1 < len(argv) {
			return argv[i+1]
		}
	}
	return ""
}

// lastArg returns the final argv element, or "".
func lastArg(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	return argv[len(argv)-1]
}
