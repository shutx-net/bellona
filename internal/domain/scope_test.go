package domain

import (
	"errors"
	"strings"
	"testing"
)

func TestParseScopePatternAccepts(t *testing.T) {
	for _, s := range []string{
		"internal/auth/**", // the SPEC examples
		"**/*_test.go",
		"**",
		"*",
		"*.go",
		"a",
		"a/b/c.go",
		"a/**/b",
		"**/**",
		"a/*/b",
		"*/*",
		"a*b",
		"*a*",
		// Characters that are not special stand for themselves, including the
		// ones that other glob dialects use, a leading dot of a segment, and
		// "!" that does not start the pattern.
		"a?b", "[abc]", "a[0-9]", ".github/**", "..a/b", "a../b", "a..b/c", "a!b", "a/!b", "é/**", "a b/c", "*.t*",
		strings.Repeat("a", MaxScopePatternBytes), // the longest pattern
	} {
		p, err := ParseScopePattern(s)
		if err != nil {
			t.Errorf("ParseScopePattern(%q): %v", s, err)
			continue
		}
		if p.String() != s {
			t.Errorf("String() = %q, want %q", p.String(), s)
		}
	}
}

func TestParseScopePatternRejects(t *testing.T) {
	long := strings.Repeat("a", MaxScopePatternBytes+1)
	tests := []struct{ name, in string }{
		{"empty", ""},
		{"absolute", "/a"},
		{"absolute glob", "/**"},
		{"dot", "."},
		{"dot segment", "./a"},
		{"inner dot segment", "a/./b"},
		{"trailing dot segment", "a/."},
		{"dot dot", ".."},
		{"leading dot dot", "../a"},
		{"inner dot dot", "a/../b"},
		{"trailing dot dot", "a/.."},
		{"empty segment", "a//b"},
		{"leading empty segment", "//a"},
		{"trailing slash", "a/"},
		{"slash only", "/"},
		{"backslash", `a\b`},
		{"backslash alone", `\`},
		{"NUL", "a\x00b"},
		{"NUL alone", "\x00"},
		{"invalid UTF-8", "a\xffb"},
		{"truncated UTF-8", "a\xc3"},
		{"negation", "!a"},
		{"negated double star", "!**"},
		{"negated glob", "!*.go"},
		{"double star suffix", "a**"},
		{"double star prefix", "**x"},
		{"double star inside", "a**b"},
		{"double star suffix segment", "a/b**"},
		{"double star prefix segment", "a/**b/c"},
		{"triple star", "***"},
		{"triple star segment", "a/***/b"},
		{"two double stars in a segment", "****"},
		{"1025 bytes", long},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := ParseScopePattern(tt.in)
			if !errors.Is(err, ErrInvalidScopePattern) {
				t.Fatalf("ParseScopePattern(%q) = %v, want ErrInvalidScopePattern", tt.in, err)
			}
			if p.String() != "" || p.Match("a") {
				t.Errorf("a rejected pattern returned a usable value: %+v", p)
			}
			if len(err.Error()) > 400 {
				t.Errorf("the error of a long pattern is %d bytes long; it must shorten the pattern", len(err.Error()))
			}
		})
	}
}

func TestParseScopePatterns(t *testing.T) {
	ps, err := ParseScopePatterns([]string{"a/**", "**/*_test.go"})
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 2 || ps[0].String() != "a/**" || ps[1].String() != "**/*_test.go" {
		t.Errorf("ParseScopePatterns = %v", ps)
	}
	for _, in := range [][]string{nil, {}} {
		got, err := ParseScopePatterns(in)
		if err != nil || got == nil || len(got) != 0 {
			t.Errorf("ParseScopePatterns(%v) = %v, %v, want an empty non-nil slice", in, got, err)
		}
	}
	_, err = ParseScopePatterns([]string{"ok", "also/ok", "../bad", "/worse"})
	if !errors.Is(err, ErrInvalidScopePattern) {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(err.Error(), "pattern 2") {
		t.Errorf("the error does not name the index of the first bad pattern: %v", err)
	}
}

func TestScopePatternMatch(t *testing.T) {
	tests := []struct {
		pattern string
		match   []string
		reject  []string
	}{
		{
			pattern: "internal/auth/**",
			match:   []string{"internal/auth/x.go", "internal/auth/a/b.go", "internal/auth/a/b/c/d", "internal/auth"},
			reject:  []string{"internal/authz/x.go", "internal/x.go", "internal", "x/internal/auth/x.go", "auth/x.go", "internal/Auth/x.go"},
		},
		{
			pattern: "**/*_test.go",
			match:   []string{"x_test.go", "a/b/x_test.go", "a/x_test.go", "_test.go", "a/_test.go"},
			reject:  []string{"x_test.go/y", "x.go", "a/x_test.go.bak", "a/x_test.GO", "a/test.go"},
		},
		{
			pattern: "*.go",
			match:   []string{"a.go", ".go", "main.go"},
			reject:  []string{"a/b.go", "a.go/b", "a.gox", "a.GO", "a"},
		},
		{
			pattern: "**",
			match:   []string{"a", "a/b", "a/b/c/d/e", ".hidden", "weird name/with space"},
			reject:  []string{},
		},
		{
			pattern: "a/**/b",
			match:   []string{"a/b", "a/x/b", "a/x/y/b"},
			reject:  []string{"a", "b", "a/b/c", "a/x/b/c", "x/a/b", "a/xb"},
		},
		{
			pattern: "a/**",
			match:   []string{"a", "a/b", "a/b/c"},
			reject:  []string{"b", "ab/c", "b/a"},
		},
		{
			pattern: "**/a/**",
			match:   []string{"a", "x/a", "a/x", "x/a/y", "a/a", "x/y/a/z/w"},
			reject:  []string{"b", "x/b", "ab", "x/ab/y"},
		},
		{
			pattern: "**/**",
			match:   []string{"a", "a/b"},
			reject:  []string{},
		},
		{
			pattern: "a/*/b",
			match:   []string{"a/x/b", "a/ /b", "a/*/b"},
			reject:  []string{"a/b", "a/x/y/b", "a//b", "a/x/b/c"},
		},
		{
			pattern: "*",
			match:   []string{"a", "README", ".gitignore"},
			reject:  []string{"a/b"},
		},
		{
			pattern: "a*b",
			match:   []string{"ab", "axb", "axxb", "a*b", "aabb", "ab_ab"},
			reject:  []string{"a", "b", "ba", "abc", "xab", "a/b"},
		},
		{
			pattern: "*a*b*",
			match:   []string{"ab", "xaxbx", "aab", "bab", "a_b"},
			reject:  []string{"ba", "a", "b", "a/b"},
		},
		{
			pattern: "go.*",
			match:   []string{"go.mod", "go.sum", "go."},
			reject:  []string{"gomod", "xgo.mod", "go"},
		},
		{
			// "?" and the brackets are ordinary characters.
			pattern: "a?b",
			match:   []string{"a?b"},
			reject:  []string{"axb", "ab", "a?bc", "a/b"},
		},
		{
			pattern: "[ab]",
			match:   []string{"[ab]"},
			reject:  []string{"a", "b", "ab"},
		},
		{
			pattern: "a[0-9]",
			match:   []string{"a[0-9]"},
			reject:  []string{"a1", "a5"},
		},
		{
			pattern: "docs/README.md",
			match:   []string{"docs/README.md"},
			reject:  []string{"docs/readme.md", "docs/README.md/x", "docs", "x/docs/README.md", "README.md"},
		},
		{
			pattern: "é/*",
			match:   []string{"é/x", "é/é"},
			reject:  []string{"e/x", "é"},
		},
		{
			pattern: "a b/c",
			match:   []string{"a b/c"},
			reject:  []string{"ab/c", "a  b/c"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.pattern, func(t *testing.T) {
			p, err := ParseScopePattern(tt.pattern)
			if err != nil {
				t.Fatal(err)
			}
			for _, path := range tt.match {
				if !p.Match(path) {
					t.Errorf("%q does not match %q", tt.pattern, path)
				}
				if !MatchAny([]ScopePattern{p}, path) {
					t.Errorf("MatchAny does not match %q against %q", path, tt.pattern)
				}
			}
			for _, path := range tt.reject {
				if p.Match(path) {
					t.Errorf("%q matches %q", tt.pattern, path)
				}
				if MatchAny([]ScopePattern{p}, path) {
					t.Errorf("MatchAny matches %q against %q", path, tt.pattern)
				}
			}
		})
	}
}

func TestScopePatternMatchesOnlyCleanRelativePaths(t *testing.T) {
	everything, err := ParseScopePattern("**")
	if err != nil {
		t.Fatal(err)
	}
	star, err := ParseScopePattern("*")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		"",
		"/",
		"/a",
		"/a/b",
		".",
		"..",
		"./a",
		"../a",
		"a/./b",
		"a/../b",
		"a/..",
		"a/.",
		"a//b",
		"a/",
		"a/b/",
		"//a",
		"a\x00b",
	} {
		if everything.Match(path) || star.Match(path) {
			t.Errorf("a pattern matches the path %q that is not clean and relative", path)
		}
		if MatchAny([]ScopePattern{everything, star}, path) {
			t.Errorf("MatchAny matches %q", path)
		}
	}
	// Characters that Git allows in a name are matched as they are, so that no
	// file can hide from a pattern such as ** by its name.
	for _, path := range []string{`a\b`, "a\nb", "a\tb", "\xff\xfe", "dir/\xffname", ".hidden/..x", "a...b", "..."} {
		if !everything.Match(path) {
			t.Errorf("** does not match %q", path)
		}
	}
}

func TestScopePatternZeroValueMatchesNothing(t *testing.T) {
	var p ScopePattern
	for _, path := range []string{"a", "a/b", "", "."} {
		if p.Match(path) {
			t.Errorf("the zero pattern matches %q", path)
		}
	}
	if p.String() != "" {
		t.Errorf("String() = %q", p.String())
	}
	if MatchAny(nil, "a") || MatchAny([]ScopePattern{}, "a") || MatchAny([]ScopePattern{p}, "a") {
		t.Error("MatchAny without a matching pattern returned true")
	}
}

func TestScopeMatchAny(t *testing.T) {
	ps, err := ParseScopePatterns([]string{"docs/**", "**/*_test.go", "Makefile"})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"docs/a.md", "x/y_test.go", "Makefile", "y_test.go"} {
		if !MatchAny(ps, path) {
			t.Errorf("MatchAny(%q) = false", path)
		}
	}
	for _, path := range []string{"main.go", "docs2/a.md", "x/Makefile", "makefile", ""} {
		if MatchAny(ps, path) {
			t.Errorf("MatchAny(%q) = true", path)
		}
	}
}

// TestScopePatternMatchingIsNotExponential feeds the matcher inputs that make a
// recursive backtracking implementation take exponential time. The cases do not
// match, because a matching case returns early even in a naive implementation.
// The test asserts nothing about time: it must finish, and the race detector run
// of the whole suite would time out if it did not.
func TestScopePatternMatchingIsNotExponential(t *testing.T) {
	// Twenty "**" segments, each followed by a literal, against two hundred
	// segments that never reach the final literal.
	var parts []string
	for range 20 {
		parts = append(parts, "**", "a")
	}
	parts = append(parts, "**", "b")
	p, err := ParseScopePattern(strings.Join(parts, "/"))
	if err != nil {
		t.Fatal(err)
	}
	path := strings.TrimSuffix(strings.Repeat("a/", 200), "/")
	if p.Match(path) {
		t.Errorf("%q matches a path without a b segment", p)
	}
	if !p.Match(path + "/b") {
		t.Error("the same pattern does not match once a b segment ends the path")
	}

	// Twenty "**" segments only: they match everything, quickly.
	all, err := ParseScopePattern(strings.TrimSuffix(strings.Repeat("**/", 20), "/"))
	if err != nil {
		t.Fatal(err)
	}
	if !all.Match(path) {
		t.Error("twenty ** segments do not match a long path")
	}
	if !all.Match("a") {
		t.Error("twenty ** segments do not match a single segment")
	}

	// Many "*" inside one segment against a long run that cannot match: the
	// segment matcher must not backtrack recursively.
	star, err := ParseScopePattern(strings.Repeat("a*", 30) + "b")
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("a", 4000)
	if star.Match(long) {
		t.Error("a*a*...b matches a run of a")
	}
	if !star.Match(long + "b") {
		t.Error("a*a*...b does not match a run of a that ends in b")
	}
	// The same shape inside a longer path, with "**" around it.
	nested, err := ParseScopePattern("**/" + strings.Repeat("a*", 30) + "b/**")
	if err != nil {
		t.Fatal(err)
	}
	if nested.Match(strings.Repeat(long+"/", 5) + "x") {
		t.Error("the nested pattern matches runs of a without a b")
	}
	if !nested.Match("x/" + long + "b/y/z") {
		t.Error("the nested pattern does not match a run of a that ends in b")
	}
}

func TestScopePatternErrorsAreShort(t *testing.T) {
	_, err := ParseScopePattern("/" + strings.Repeat("a", 900))
	if err == nil || len(err.Error()) > 300 {
		t.Errorf("an absolute pattern of 901 bytes: error of %d bytes", len(err.Error()))
	}
}
