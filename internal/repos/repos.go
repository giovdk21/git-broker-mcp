// Package repos discovers git repositories under configured scan roots and
// derives each repo's identity (host/slug, e.g. github.com/org/app) and forge
// from the clone's origin URL. The broker never clones: the operator places
// clones on disk and the scanner exposes them per token + ACL.
package repos

import (
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/giovdk21/git-broker-mcp/internal/glob"
)

// Forge identifies the forge a repo's origin belongs to. Forge routing
// (git vs gh vs glab) is a host-side decision derived from this value.
type Forge string

const (
	ForgeNone   Forge = "none"   // git-only
	ForgeGitHub Forge = "github" // route via gh
	ForgeGitLab Forge = "gitlab" // route via glab
)

// Repo is one discovered repository.
type Repo struct {
	ID     string // repo identity, e.g. "github.com/org/app" — host + "/" + slug
	Slug   string // origin URL path, e.g. "org/app" — what forge commands render from; empty when the origin is unparseable
	Path   string // absolute path on the host
	Forge  Forge
	Origin string // raw origin URL; empty if none or unparseable
	Host   string // lowercased origin hostname; empty when the origin is unparseable
}

// LocalPseudoHost is the reserved identity qualifier for repos without a
// parseable origin remote: their IDs take the form no-remote/<path>. It is
// reserved — an origin whose hostname equals it is refused at scan time
// (isReservedHost), so a real host can never collide with a local repo's ID.
const LocalPseudoHost = "no-remote"

// isReservedHost reports whether host collides with LocalPseudoHost,
// case-insensitively and ignoring a trailing dot (FQDN form).
func isReservedHost(host string) bool {
	return strings.EqualFold(strings.TrimSuffix(host, "."), LocalPseudoHost)
}

// Scanner walks the configured scan roots and caches the discovery result.
type Scanner struct {
	roots     []string
	maxDepth  int
	exclude   []*glob.Glob
	overrides map[string]Forge

	mu    sync.RWMutex
	repos []Repo
}

// NewScanner builds a Scanner. excludePatterns use the internal/glob
// semantics, matched against the slash-separated path relative to each root.
// forgeOverrides maps a lowercased hostname to "github", "gitlab", or "none"
// and wins over the built-in host heuristics.
func NewScanner(roots []string, maxDepth int, excludePatterns []string, forgeOverrides map[string]string) (*Scanner, error) {
	s := &Scanner{roots: roots, maxDepth: maxDepth, overrides: map[string]Forge{}}
	for _, pat := range excludePatterns {
		g, err := glob.Compile(pat)
		if err != nil {
			return nil, fmt.Errorf("exclude pattern: %w", err)
		}
		s.exclude = append(s.exclude, g)
	}
	for host, f := range forgeOverrides {
		switch Forge(f) {
		case ForgeGitHub, ForgeGitLab, ForgeNone:
			s.overrides[strings.ToLower(host)] = Forge(f)
		default:
			return nil, fmt.Errorf("forge override for %q: invalid forge %q", host, f)
		}
	}
	return s, nil
}

// Repos returns the cached discovery result.
func (s *Scanner) Repos() []Repo {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]Repo(nil), s.repos...)
}

// Find returns the cached repo with the given ID.
func (s *Scanner) Find(id string) (Repo, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, r := range s.repos {
		if r.ID == id {
			return r, true
		}
	}
	return Repo{}, false
}

// Rescan re-runs discovery over all roots and replaces the cache.
func (s *Scanner) Rescan() error {
	repos, err := s.scan()
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.repos = repos
	s.mu.Unlock()
	return nil
}

func (s *Scanner) scan() ([]Repo, error) {
	var out []Repo
	seen := map[string]string{} // repo ID -> path of the first root that claimed it
	for _, root := range s.roots {
		root = filepath.Clean(root)
		if err := s.walkRoot(root, &out, seen); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Scanner) walkRoot(root string, out *[]Repo, seen map[string]string) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == root {
				return err
			}
			slog.Warn("scan: skipping unreadable path", "path", path, "error", err)
			return nil
		}
		if !d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		depth := 0
		if rel != "." {
			depth = strings.Count(rel, string(filepath.Separator)) + 1
		}
		if depth > s.maxDepth {
			return filepath.SkipDir
		}
		if rel != "." && s.excluded(filepath.ToSlash(rel)) {
			return filepath.SkipDir
		}
		if !isRepo(path) {
			return nil
		}
		repo, err := s.describe(path, root, rel)
		if err != nil {
			slog.Error("scan: skipping repo", "path", path, "error", err)
			return filepath.SkipDir
		}
		if first, dup := seen[repo.ID]; dup {
			slog.Warn("scan: duplicate repo ID, keeping first root",
				"id", repo.ID, "kept", first, "ignored", path)
		} else {
			seen[repo.ID] = path
			*out = append(*out, repo)
		}
		return filepath.SkipDir // never descend into a repo (.git internals, submodules)
	})
}

func (s *Scanner) excluded(relSlash string) bool {
	for _, g := range s.exclude {
		if g.Match(relSlash) {
			return true
		}
	}
	return false
}

// isRepo reports whether path contains a .git entry (directory or file —
// the latter covers worktrees and submodules).
func isRepo(path string) bool {
	_, err := os.Stat(filepath.Join(path, ".git"))
	return err == nil
}

// describe builds the Repo for a discovered directory. The repo ID is
// composed as host + "/" + slug from the origin URL when parseable, so the
// same path on different hosts yields distinct identities; an origin whose
// hostname is the reserved LocalPseudoHost is refused. Otherwise the ID falls
// back to LocalPseudoHost + "/" + the relative path under the scan root (a
// repo sitting directly at a root uses the root's base name), the forge is
// none (git-only), and Slug stays empty — forge commands refuse to run
// without an origin slug.
func (s *Scanner) describe(path, root, rel string) (Repo, error) {
	r := Repo{Path: path, Forge: ForgeNone}
	origin, err := readOrigin(path)
	if err == nil && origin != "" {
		r.Origin = origin
		if slug, host, forge, ok := ParseOrigin(origin, s.overrides); ok {
			if isReservedHost(host) {
				return Repo{}, fmt.Errorf("origin host %q is reserved for repos without a remote; use a different hostname or exclude this path from the scan", host)
			}
			r.ID = host + "/" + slug
			r.Slug = slug
			r.Host = host
			r.Forge = forge
			return r, nil
		}
	}
	var base string
	if rel == "." {
		base = filepath.Base(root)
	} else {
		base = filepath.ToSlash(rel)
	}
	r.ID = LocalPseudoHost + "/" + base
	return r, nil
}
