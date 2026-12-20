package repos

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// readOrigin returns the origin remote URL of the repo at repoPath.
//
// It handles the three on-disk shapes:
//   - .git is a directory: config lives at .git/config.
//   - .git is a file (submodule): it names a gitdir; config lives there.
//   - .git is a file (linked worktree): the gitdir has a commondir file
//     pointing at the main repository, whose config holds the remotes.
func readOrigin(repoPath string) (string, error) {
	dotgit := filepath.Join(repoPath, ".git")
	fi, err := os.Stat(dotgit)
	if err != nil {
		return "", err
	}
	var configPath string
	if fi.IsDir() {
		configPath = filepath.Join(dotgit, "config")
	} else {
		data, err := os.ReadFile(dotgit)
		if err != nil {
			return "", err
		}
		gitdir, err := parseGitdirFile(string(data), repoPath)
		if err != nil {
			return "", err
		}
		configPath = filepath.Join(gitdir, "config")
		if commondir, err := readCommondir(gitdir); err == nil {
			configPath = filepath.Join(commondir, "config")
		}
	}
	data, err := os.ReadFile(configPath)
	if err != nil {
		return "", err
	}
	cfg := parseINI(string(data))
	if remote, ok := cfg[`remote "origin"`]; ok {
		if u, ok := remote["url"]; ok {
			return u, nil
		}
	}
	return "", nil
}

// parseGitdirFile parses a .git file of the form "gitdir: <path>". Relative
// paths resolve against the repo directory.
func parseGitdirFile(content, repoPath string) (string, error) {
	line := strings.TrimSpace(content)
	rest, ok := strings.CutPrefix(line, "gitdir:")
	if !ok {
		return "", fmt.Errorf("invalid .git file: %q", line)
	}
	dir := strings.TrimSpace(rest)
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(repoPath, dir)
	}
	return filepath.Clean(dir), nil
}

// readCommondir reads a worktree gitdir's commondir file. Relative paths
// resolve against the gitdir.
func readCommondir(gitdir string) (string, error) {
	data, err := os.ReadFile(filepath.Join(gitdir, "commondir"))
	if err != nil {
		return "", err
	}
	dir := strings.TrimSpace(string(data))
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(gitdir, dir)
	}
	return filepath.Clean(dir), nil
}

// parseINI parses the subset of git config syntax needed here: [section] and
// [section "subsection"] headers plus key = value pairs. Keys are lowercased
// (git config keys are case-insensitive); section names keep their case.
// Quoted values and line continuations are not interpreted.
func parseINI(data string) map[string]map[string]string {
	out := map[string]map[string]string{}
	section := ""
	for _, line := range strings.Split(data, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.TrimSpace(line[1 : len(line)-1])
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok || section == "" {
			continue
		}
		key = strings.ToLower(strings.TrimSpace(key))
		value = strings.TrimSpace(value)
		if out[section] == nil {
			out[section] = map[string]string{}
		}
		out[section][key] = value
	}
	return out
}
