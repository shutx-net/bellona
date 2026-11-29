package domain

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ErrInvalidScopePattern is wrapped by every change-scope pattern error.
var ErrInvalidScopePattern = errors.New("invalid change-scope pattern")

// MaxScopePatternBytes is the longest change-scope pattern.
const MaxScopePatternBytes = 1024

// doubleStar is the segment that matches zero or more path segments.
const doubleStar = "**"

// ScopePattern is a parsed change-scope pattern (SPEC §8, R-ART-06). The
// grammar is small and defined by Bellona: a pattern is a sequence of
// "/"-separated segments that are relative to the repository root. In a
// segment "*" matches any run of characters other than "/", including none,
// and a segment that is exactly "**" matches zero or more whole segments. Every
// other character, including "?", "[" and "]", stands for itself, and matching
// is case-sensitive. A pattern that is absolute, holds a "." or ".." segment, an
// empty segment, a backslash or a leading "!" (negation) is rejected when it is
// parsed.
//
// The standard library's path.Match is not used because it has no "**": a
// pattern such as internal/auth/** or **/*_test.go cannot be written with it,
// and its "*" semantics would differ from the grammar of the SPEC anyway.
// Matching is purpose-built code (Match).
//
// The zero ScopePattern matches no path.
type ScopePattern struct {
	text     string
	segments []string
}

// ParseScopePattern parses one change-scope pattern. Every error wraps
// ErrInvalidScopePattern.
func ParseScopePattern(s string) (ScopePattern, error) {
	bad := func(format string, args ...any) (ScopePattern, error) {
		return ScopePattern{}, fmt.Errorf("%w: %s", ErrInvalidScopePattern, fmt.Sprintf(format, args...))
	}
	switch {
	case s == "":
		return bad("the pattern is empty")
	case len(s) > MaxScopePatternBytes:
		return bad("%d bytes exceed the limit of %d", len(s), MaxScopePatternBytes)
	case !utf8.ValidString(s):
		return bad("the pattern is not valid UTF-8")
	case strings.IndexByte(s, 0) >= 0:
		return bad("the pattern contains a NUL byte")
	case strings.IndexByte(s, '\\') >= 0:
		return bad("%s contains a backslash; use / as the separator", quoteForError(s))
	case s[0] == '/':
		return bad("%s is absolute; patterns are relative to the repository root", quoteForError(s))
	case s[0] == '!':
		return bad("%s starts with !; negation is not supported", quoteForError(s))
	}
	segments := strings.Split(s, "/")
	for i, seg := range segments {
		switch {
		case seg == "" && i == len(segments)-1:
			return bad("%s ends with a slash", quoteForError(s))
		case seg == "":
			return bad("%s has an empty segment", quoteForError(s))
		case seg == "." || seg == "..":
			return bad("%s has a %q segment", quoteForError(s), seg)
		case seg != doubleStar && strings.Contains(seg, doubleStar):
			return bad("segment %s of %s mixes ** with other characters; ** must be a whole segment", quoteForError(seg), quoteForError(s))
		}
	}
	return ScopePattern{text: s, segments: segments}, nil
}

// ParseScopePatterns parses every pattern of ss. The first error names the
// index of the pattern that failed and wraps ErrInvalidScopePattern. It returns
// a non-nil slice for a non-nil or empty input.
func ParseScopePatterns(ss []string) ([]ScopePattern, error) {
	out := make([]ScopePattern, 0, len(ss))
	for i, s := range ss {
		p, err := ParseScopePattern(s)
		if err != nil {
			return nil, fmt.Errorf("pattern %d: %w", i, err)
		}
		out = append(out, p)
	}
	return out, nil
}

// String returns the text that p was parsed from.
func (p ScopePattern) String() string { return p.text }

// Match reports whether the repository-relative path matches p. A path that is
// empty, absolute, holds a NUL byte, or has an empty, "." or ".." segment (so
// every path that is not in the form that path.Clean returns) matches nothing:
// callers pass paths as Git reports them, which are always clean.
//
// Matching works segment by segment with dynamic programming over the pattern
// segments and the path segments, so that several "**" segments cost
// O(pattern segments x path segments) and never backtrack exponentially. A "*"
// inside a segment is matched by a greedy loop that remembers the last "*" and
// takes O(pattern bytes x segment bytes) in the worst case.
func (p ScopePattern) Match(path string) bool {
	segments, ok := splitCleanPath(path)
	return ok && p.matchSegments(segments)
}

// MatchAny reports whether the path matches at least one of ps.
func MatchAny(ps []ScopePattern, path string) bool {
	segments, ok := splitCleanPath(path)
	if !ok {
		return false
	}
	for _, p := range ps {
		if p.matchSegments(segments) {
			return true
		}
	}
	return false
}

// splitCleanPath splits a repository-relative path into its segments. It
// reports false for a path that no pattern can match.
func splitCleanPath(path string) ([]string, bool) {
	if path == "" || path[0] == '/' || strings.IndexByte(path, 0) >= 0 {
		return nil, false
	}
	segments := strings.Split(path, "/")
	for _, seg := range segments {
		if seg == "" || seg == "." || seg == ".." {
			return nil, false
		}
	}
	return segments, true
}

// matchSegments matches the pattern against the segments of a clean path. It
// walks the pattern segments from the last to the first and keeps one row of the
// table: while it handles segment i, next[j] reports whether the segments after i
// match path[j:], and the row it fills, cur[j], reports the same for the segments
// from i on.
func (p ScopePattern) matchSegments(path []string) bool {
	n := len(path)
	next := make([]bool, n+1)
	cur := make([]bool, n+1)
	next[n] = true // an exhausted pattern matches only an exhausted path
	for i := len(p.segments) - 1; i >= 0; i-- {
		seg := p.segments[i]
		if seg == doubleStar {
			// Zero segments (next[j]) or one more segment and the same pattern segment again.
			cur[n] = next[n]
			for j := n - 1; j >= 0; j-- {
				cur[j] = next[j] || cur[j+1]
			}
		} else {
			cur[n] = false
			for j := n - 1; j >= 0; j-- {
				cur[j] = next[j+1] && matchSegment(seg, path[j])
			}
		}
		next, cur = cur, next
	}
	return next[0]
}

// matchSegment matches one pattern segment, in which "*" matches any run of
// bytes, against one path segment. It is the iterative wildcard loop: on a
// mismatch it returns to the last "*" and lets that "*" take one more byte, so
// no recursion or exponential backtracking occurs. A pattern is valid UTF-8, so
// comparing bytes agrees with comparing characters.
func matchSegment(pattern, s string) bool {
	p, i := 0, 0
	star, mark := -1, 0 // the last "*" of the pattern and the byte of s that it has reached
	for i < len(s) {
		switch {
		case p < len(pattern) && pattern[p] == '*':
			star, mark = p, i
			p++
		case p < len(pattern) && pattern[p] == s[i]:
			p++
			i++
		case star >= 0:
			mark++
			i = mark
			p = star + 1
		default:
			return false
		}
	}
	for p < len(pattern) && pattern[p] == '*' {
		p++
	}
	return p == len(pattern)
}

// quoteForError quotes s for an error message and shortens a long one.
func quoteForError(s string) string {
	const limit = 80
	if len(s) > limit {
		return strconv.Quote(s[:limit]) + "..."
	}
	return strconv.Quote(s)
}
