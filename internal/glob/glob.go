// Package glob implements the segment-based glob matching used for scan-root
// excludes and per-token branch push rules.
//
// Semantics:
//   - Patterns and names are split into segments on "/".
//   - A pattern segment "**" matches zero or more name segments.
//   - Within any other pattern segment, "*" matches any run of characters
//     (including empty), "?" matches exactly one character, and "[...]" is a
//     character class ("[!...]" negates it). A backslash escapes the next
//     character. All other characters match literally.
//   - The pattern must match the entire name.
//
// Examples:
//
//	"feature/*"          matches "feature/foo" but not "feature/foo/bar"
//	"feature/**"         matches "feature", "feature/foo", "feature/foo/bar"
//	"**/node_modules/**" matches any path containing a node_modules segment
//	"main"               matches only "main"
package glob

import (
	"fmt"
	"regexp"
	"strings"
)

// Glob is a compiled pattern.
type Glob struct {
	segments []segment
}

type segment struct {
	dots bool // true for "**"
	re   *regexp.Regexp
}

// Compile parses pattern into a Glob. It returns an error for malformed
// patterns (e.g. an unterminated character class).
func Compile(pattern string) (*Glob, error) {
	g := &Glob{}
	for _, seg := range strings.Split(pattern, "/") {
		if seg == "**" {
			g.segments = append(g.segments, segment{dots: true})
			continue
		}
		re, err := compileSegment(seg)
		if err != nil {
			return nil, fmt.Errorf("glob %q: segment %q: %w", pattern, seg, err)
		}
		g.segments = append(g.segments, segment{re: re})
	}
	return g, nil
}

func compileSegment(seg string) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(seg); i++ {
		switch c := seg[i]; c {
		case '*':
			b.WriteString(".*")
		case '?':
			b.WriteString(".")
		case '[':
			j := strings.IndexByte(seg[i:], ']')
			if j < 0 {
				return nil, fmt.Errorf("unterminated character class")
			}
			class := seg[i : i+j+1]
			if strings.HasPrefix(class, "[!") {
				class = "[^" + class[2:]
			}
			b.WriteString(class)
			i += j
		case '\\':
			if i+1 < len(seg) {
				i++
				b.WriteString(regexp.QuoteMeta(seg[i : i+1]))
			} else {
				b.WriteString(`\\`)
			}
		default:
			b.WriteString(regexp.QuoteMeta(seg[i : i+1]))
		}
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}

// Match reports whether name matches the compiled pattern.
func (g *Glob) Match(name string) bool {
	return matchSegments(g.segments, strings.Split(name, "/"))
}

func matchSegments(pat []segment, name []string) bool {
	if len(pat) == 0 {
		return len(name) == 0
	}
	if pat[0].dots {
		// "**" matches zero or more segments.
		for i := 0; i <= len(name); i++ {
			if matchSegments(pat[1:], name[i:]) {
				return true
			}
		}
		return false
	}
	if len(name) == 0 || !pat[0].re.MatchString(name[0]) {
		return false
	}
	return matchSegments(pat[1:], name[1:])
}

// Match compiles pattern and reports whether name matches it.
func Match(pattern, name string) (bool, error) {
	g, err := Compile(pattern)
	if err != nil {
		return false, err
	}
	return g.Match(name), nil
}
