// Package archtest holds the architecture tests of Bellona. It consists of
// this test file only: every rule is a function over the parsed Go sources of
// the module, and each rule is unit-tested against synthetic sources before
// it is applied to the real tree. The rules keep the purity of the packages
// that replay depends on, the host-neutral core, the promise that adapters
// write no file and that Bellona never deletes or truncates user data on its
// own, comments in English, and an adapter that never searches PATH.
// golangci-lint holds the rest as rules of .golangci.json: the depguard rules
// for the dependency matrix and the other import bans, and forbidigo with the
// depguard rule no-cli-io and staticcheck ST1001 for the separation of the core
// from command-line I/O (R-CLI-04). This file reads that configuration, checks
// the shape and the completeness of the matrix and that nothing switches the
// architecture linters off, and keeps the rules that a stock linter cannot
// express, including the rule that forbids silencing those linters with a
// directive in a comment.
package archtest

import (
	"cmp"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode"
)

// ---------------------------------------------------------------------------
// Dependency matrix
// ---------------------------------------------------------------------------

// lintConfigFile is the golangci-lint configuration. Its depguard rules hold
// the dependency matrix: for every package of the module that lives under
// internal/, cmd/ or roles/, one rule, named after the package directory,
// lists the module-internal packages that the package's non-test files may
// import. A package that has no rule fails the architecture test: whoever adds
// a package decides its place in the layering and records it there.
//
// internal/engine is the only non-test importer of internal/storage, so only
// the engine can commit events or write artifacts (R-FSM-03, R-PER-03). The
// depguard rule storage-importers enforces that module-wide, outside
// internal/, cmd/ and roles/ as well, and
// TestMatrixLetsOnlyTheEngineImportStorage checks that the matrix agrees.
const lintConfigFile = ".golangci.json"

// managedTrees are the top-level directories whose packages must have a
// depguard rule in the lint configuration: their entry in the dependency
// matrix.
var managedTrees = []string{"internal", "cmd", "roles"}

// purePackages are the packages that state reconstruction depends on. They do
// no I/O, read no clock and draw no randomness (R-PER-06).
var purePackages = []string{
	"internal/strictjson", "internal/domain", "internal/artifact", "internal/fsm", "internal/projection",
}

// bannedPureImports are the standard-library packages that the pure packages
// must not import, besides everything under net/.
var bannedPureImports = []string{
	"os", "os/exec", "os/signal", "os/user", "syscall", "io/fs", "io/ioutil", "path/filepath", "net",
	"math/rand", "math/rand/v2", "crypto/rand", "log", "log/slog", "flag", "unsafe",
}

// bannedPureTimeFuncs are the members of package time that read the clock or
// wait.
var bannedPureTimeFuncs = []string{
	"Now", "Since", "Until", "Sleep", "After", "AfterFunc", "Tick", "NewTicker", "NewTimer",
}

// hostOptionExempt are the trees under internal/ whose non-test files may hold
// string literals that look like command-line options: the adapter of the
// first host, and the test utilities that stand in for a host.
var hostOptionExempt = []string{"internal/runtime/claudecode", "internal/testutil"}

// hostOptionLiteral matches a string value that starts like a long option: two
// hyphens and a letter.
var hostOptionLiteral = regexp.MustCompile(`^--[A-Za-z]`)

// adapterTrees are the trees under internal/ that hold the runtime port and its
// adapters. Their non-test files never write a file (R-WS-08): the agent's
// output travels through the runtime's result, and only the engine writes files.
var adapterTrees = []string{"internal/runtime", "internal/agent"}

// fileWritingOSFuncs are the members of package os that create, modify or
// remove a file or a directory, or open a file in a way that can. OpenFile is
// listed because the flags it takes decide, and an adapter has no use for it.
var fileWritingOSFuncs = []string{
	"Create", "CreateTemp", "OpenFile", "WriteFile", "Mkdir", "MkdirAll", "MkdirTemp", "Rename",
	"Symlink", "Link", "Chmod", "Chown", "Lchown", "Chtimes", "Truncate",
}

// journalFile is the only file that may call a Truncate or Ftruncate method:
// the journal recovers an incomplete trailing record under the Run lock
// (SPEC §12).
const journalFile = "internal/storage/journal.go"

// ---------------------------------------------------------------------------
// Loading the module
// ---------------------------------------------------------------------------

// goFile is one parsed Go source file of the module.
type goFile struct {
	Dir  string // slash-separated directory relative to the module root; "" for the root
	Name string // slash-separated path relative to the module root
	Test bool   // a _test.go file
	File *ast.File
	Fset *token.FileSet
}

func (f goFile) pos(n ast.Node) string { return f.Fset.Position(n.Pos()).String() }

// moduleRoot returns the directory that holds go.mod, searching upward from
// the working directory.
func moduleRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("go.mod not found above the working directory")
		}
		dir = parent
	}
}

// modulePath returns the module path declared by the module directive of a
// go.mod file.
func modulePath(goMod string) (string, error) {
	for line := range strings.Lines(goMod) {
		fields := strings.Fields(stripComment(line))
		if len(fields) >= 2 && fields[0] == "module" {
			return strings.Trim(fields[1], `"`), nil
		}
	}
	return "", errors.New("no module directive in go.mod")
}

func stripComment(line string) string {
	if i := strings.Index(line, "//"); i >= 0 {
		line = line[:i]
	}
	return strings.TrimSpace(line)
}

// loadModule parses every .go file of the module rooted at root. It skips
// .git, directories named testdata, directories whose name starts with "." or
// "_", and directories below the root that hold their own go.mod.
func loadModule(root string) ([]goFile, error) {
	var files []goFile
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p == root {
				return nil
			}
			name := d.Name()
			if name == "testdata" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
				return filepath.SkipDir
			}
			if _, err := os.Stat(filepath.Join(p, "go.mod")); err == nil {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		src, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		fset := token.NewFileSet()
		af, err := parser.ParseFile(fset, rel, src, parser.ParseComments)
		if err != nil {
			return err
		}
		dir := path.Dir(rel)
		if dir == "." {
			dir = ""
		}
		files = append(files, goFile{
			Dir: dir, Name: rel, Test: strings.HasSuffix(rel, "_test.go"), File: af, Fset: fset,
		})
		return nil
	})
	return files, err
}

// ---------------------------------------------------------------------------
// Helpers shared by the rules
// ---------------------------------------------------------------------------

func importPath(spec *ast.ImportSpec) string {
	p, err := strconv.Unquote(spec.Path.Value)
	if err != nil {
		return spec.Path.Value
	}
	return p
}

// localName returns the identifier by which a file refers to the imported
// package: the explicit name, else the last element of the path, skipping a
// trailing major-version element such as v2.
func localName(spec *ast.ImportSpec) string {
	if spec.Name != nil {
		return spec.Name.Name
	}
	elems := strings.Split(importPath(spec), "/")
	last := elems[len(elems)-1]
	if len(elems) > 1 && len(last) > 1 && last[0] == 'v' && strings.Trim(last[1:], "0123456789") == "" {
		last = elems[len(elems)-2]
	}
	return last
}

func inTree(dir, tree string) bool { return dir == tree || strings.HasPrefix(dir, tree+"/") }

func inAnyTree(dir string, trees []string) bool {
	return slices.ContainsFunc(trees, func(t string) bool { return inTree(dir, t) })
}

func nonTest(files []goFile) []goFile {
	return slices.DeleteFunc(slices.Clone(files), func(f goFile) bool { return f.Test })
}

// hasDotImport reports whether f imports pkg with a dot, which hides every
// reference to it from a selector search.
func hasDotImport(f goFile, pkg string) bool {
	return slices.ContainsFunc(f.File.Imports, func(s *ast.ImportSpec) bool {
		return importPath(s) == pkg && s.Name != nil && s.Name.Name == "."
	})
}

// forbidRefs reports every selector expression in f that names one of the
// banned members of an imported package, resolving the local name of the
// import (so a renamed import is caught), and every dot import of such a
// package. banned maps an import path to its banned members.
func forbidRefs(f goFile, banned map[string][]string, why string) []string {
	var out []string
	pkgs := make([]string, 0, len(banned))
	for pkg := range banned {
		pkgs = append(pkgs, pkg)
	}
	slices.Sort(pkgs)
	for _, pkg := range pkgs {
		if hasDotImport(f, pkg) {
			out = append(out, fmt.Sprintf("%s: dot import of %s hides references to it; %s", f.Name, pkg, why))
		}
		for _, spec := range f.File.Imports {
			local := localName(spec)
			if importPath(spec) != pkg || local == "_" || local == "." {
				continue
			}
			ast.Inspect(f.File, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if id, ok := sel.X.(*ast.Ident); ok && id.Name == local && slices.Contains(banned[pkg], sel.Sel.Name) {
					out = append(out, fmt.Sprintf("%s: %s.%s is not allowed here; %s", f.pos(sel), pkg, sel.Sel.Name, why))
				}
				return true
			})
		}
	}
	return out
}

// forbidSelectors reports every selector expression in f whose member name is
// banned, whatever it is applied to. banned reports whether a name is banned.
func forbidSelectors(f goFile, banned func(name string) bool, why string) []string {
	var out []string
	ast.Inspect(f.File, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok && banned(sel.Sel.Name) {
			out = append(out, fmt.Sprintf("%s: a selector named %s is not allowed here; %s", f.pos(sel), sel.Sel.Name, why))
		}
		return true
	})
	return out
}

// ---------------------------------------------------------------------------
// Rules
// ---------------------------------------------------------------------------

// ruleNoRequire (R-TECH-01): go.mod has no require directive.
func ruleNoRequire(goMod string) []string {
	var out []string
	for i, line := range slices.Collect(strings.Lines(goMod)) {
		line = stripComment(line)
		fields := strings.Fields(line)
		if len(fields) > 0 && (fields[0] == "require" || strings.HasPrefix(fields[0], "require(")) {
			out = append(out, fmt.Sprintf("go.mod:%d: require directive %q: the module has no third-party dependency", i+1, line))
		}
	}
	return out
}

// lintConfig is the part of the golangci-lint configuration that the
// architecture test reads; every other member is ignored. The names here are
// the names of the file after decodeLintConfig has lower-cased them.
type lintConfig struct {
	Linters struct {
		Enable   []string `json:"enable"`
		Disable  []string `json:"disable"`
		Settings struct {
			Depguard struct {
				Rules map[string]depguardRule `json:"rules"`
			} `json:"depguard"`
		} `json:"settings"`
		Exclusions struct {
			Generated   string           `json:"generated"`
			Paths       []string         `json:"paths"`
			PathsExcept []string         `json:"paths-except"`
			Presets     []string         `json:"presets"`
			Rules       []map[string]any `json:"rules"`
		} `json:"exclusions"`
	} `json:"linters"`
	Run struct {
		Tests any `json:"tests"`
	} `json:"run"`
	Issues struct {
		New              any `json:"new"`
		NewFromRev       any `json:"new-from-rev"`
		NewFromPatch     any `json:"new-from-patch"`
		NewFromMergeBase any `json:"new-from-merge-base"`
	} `json:"issues"`
}

// depguardRule is the part of one depguard rule that the matrix check reads.
type depguardRule struct {
	ListMode string   `json:"list-mode"`
	Files    []string `json:"files"`
	Allow    []string `json:"allow"`
	Deny     []any    `json:"deny"`
}

// decodeLintConfig decodes the lint configuration the way golangci-lint reads
// it. golangci-lint folds the case of every member name, so a member spelled
// "Disable" or "Exclusions" takes effect there and must not escape the rules
// here. decodeLintConfig therefore lower-cases every member name at every
// depth, including the names of depguard rules, and then matches the members
// of lintConfig exactly. A spelling that golangci-lint does not know, such as
// "en-able" or "listmode", stays unknown, which is why the comparison is not
// left to the looser name matching of encoding/json/v2: that also ignores
// hyphens and underscores. It rejects invalid JSON and an object that holds
// two members whose names differ in case only.
func decodeLintConfig(data []byte) (lintConfig, error) {
	tree, err := decodeFolded(data)
	if err != nil {
		return lintConfig{}, fmt.Errorf("%s: %w", lintConfigFile, err)
	}
	folded, err := json.Marshal(tree)
	if err != nil {
		return lintConfig{}, fmt.Errorf("%s: %w", lintConfigFile, err)
	}
	var cfg lintConfig
	if err := json.Unmarshal(folded, &cfg); err != nil {
		return lintConfig{}, fmt.Errorf("%s: %w", lintConfigFile, err)
	}
	return cfg, nil
}

// decodeFolded decodes one JSON value into maps, slices and scalars with every
// member name lower-cased (see decodeLintConfig).
func decodeFolded(data []byte) (any, error) {
	var tree any
	if err := json.Unmarshal(data, &tree); err != nil {
		return nil, err
	}
	return foldNames(tree, "")
}

// foldNames returns v with the member names of every object in it lower-cased.
// Two names that differ in case only are an error; path names the place of v
// in the document.
func foldNames(v any, path string) (any, error) {
	switch v := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		origin := make(map[string]string, len(v))
		for _, name := range slices.Sorted(maps.Keys(v)) {
			folded := strings.ToLower(name)
			if other, dup := origin[folded]; dup {
				return nil, fmt.Errorf("members %q and %q of %s differ in case only", other, name, cmp.Or(path, "/"))
			}
			origin[folded] = name
			member, err := foldNames(v[name], path+"/"+strings.ReplaceAll(strings.ReplaceAll(name, "~", "~0"), "/", "~1"))
			if err != nil {
				return nil, err
			}
			out[folded] = member
		}
		return out, nil
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			member, err := foldNames(item, path+"/"+strconv.Itoa(i))
			if err != nil {
				return nil, err
			}
			out[i] = member
		}
		return out, nil
	}
	return v, nil
}

// matrixFromLintConfig decodes the dependency matrix from the depguard rules of
// the lint configuration. A rule whose name starts with a managed tree is a
// matrix rule and must have exactly this shape, so that depguard checks every
// file of the package and nothing else:
//
//	"<dir>": {"list-mode": "strict", "files": ["${base-path}/<dir>/*.go", "!$test"],
//	          "allow": ["$gostd", "<module>/<dep>$", ...]}
//
// A relative glob, a missing "!$test" or an allow entry without "$" would make
// depguard check nothing or too little without any error, which is why the
// shape is fixed. It returns the matrix, keyed by package directory, and the
// violations of the shape. A JSON error, a duplicate rule name included, is
// one violation.
func matrixFromLintConfig(data []byte, modPath string) (map[string][]string, []string) {
	cfg, err := decodeLintConfig(data)
	if err != nil {
		return nil, []string{err.Error()}
	}
	matrix := make(map[string][]string)
	var out []string
	rules := cfg.Linters.Settings.Depguard.Rules
	for _, name := range slices.Sorted(maps.Keys(rules)) {
		r := rules[name]
		pkg := name
		top, _, _ := strings.Cut(pkg, "/")
		if !slices.Contains(managedTrees, top) {
			continue
		}
		bad := func(format string, args ...any) {
			out = append(out, fmt.Sprintf("%s: depguard rule %q: ", lintConfigFile, name)+fmt.Sprintf(format, args...))
		}
		if r.ListMode != "strict" {
			bad(`list-mode is %q, want "strict"`, r.ListMode)
		}
		if want := []string{"${base-path}/" + pkg + "/*.go", "!$test"}; !slices.Equal(r.Files, want) {
			bad("files are %q, want %q", r.Files, want)
		}
		if len(r.Deny) != 0 {
			bad("a matrix rule has no deny list")
		}
		if len(r.Allow) == 0 || r.Allow[0] != "$gostd" {
			bad(`allow must start with "$gostd"`)
		}
		deps := []string{}
		for _, a := range r.Allow[min(1, len(r.Allow)):] {
			dep, ok := strings.CutPrefix(a, modPath+"/")
			if !ok || !strings.HasSuffix(dep, "$") {
				bad(`allow entry %q is not "%s/<dir>$"`, a, modPath)
				continue
			}
			dep = strings.TrimSuffix(dep, "$")
			if slices.Contains(deps, dep) {
				bad("allow lists %s twice", dep)
			}
			deps = append(deps, dep)
		}
		matrix[pkg] = deps
	}
	return matrix, out
}

// ruleMatrixComplete: every package under internal/, cmd/ and roles/ that has
// a non-test file has a matrix rule, and every matrix rule names such a
// package. depguard reports neither: a package without a rule is not checked,
// and a rule whose glob matches no file checks nothing. A nil matrix is one
// that matrixFromLintConfig could not decode and has already reported.
func ruleMatrixComplete(files []goFile, matrix map[string][]string) []string {
	if matrix == nil {
		return nil
	}
	var out []string
	seen := make(map[string]bool)
	for _, f := range nonTest(files) {
		top, _, _ := strings.Cut(f.Dir, "/")
		if !slices.Contains(managedTrees, top) || seen[f.Dir] {
			continue
		}
		seen[f.Dir] = true
		if _, ok := matrix[f.Dir]; !ok {
			out = append(out, fmt.Sprintf("%s: package %s has no depguard rule in %s; add one with the packages it may import", f.Name, f.Dir, lintConfigFile))
		}
	}
	for _, pkg := range slices.Sorted(maps.Keys(matrix)) {
		if !seen[pkg] {
			out = append(out, fmt.Sprintf("%s: depguard rule %q names no package with non-test Go files", lintConfigFile, pkg))
		}
	}
	return out
}

// rulePurity (R-PER-06): the non-test files of the pure packages import none
// of the packages that give access to the outside world and call no function
// that reads the clock or waits.
func rulePurity(files []goFile) []string {
	const why = "this package must stay pure so that replay has no side effects (R-PER-06)"
	var out []string
	for _, f := range nonTest(files) {
		if !inAnyTree(f.Dir, purePackages) {
			continue
		}
		for _, spec := range f.File.Imports {
			p := importPath(spec)
			if slices.Contains(bannedPureImports, p) || strings.HasPrefix(p, "net/") {
				out = append(out, fmt.Sprintf("%s: import %q is not allowed; %s", f.pos(spec), p, why))
			}
		}
		out = append(out, forbidRefs(f, map[string][]string{"time": bannedPureTimeFuncs}, why)...)
	}
	return out
}

// ruleNoHostOptionLiterals (R-RUN-01): host-specific argument names stay out of
// the core. The non-test files under internal/ hold no string literal whose
// value starts with two hyphens and a letter, except those of the adapter of a
// host and of the test utilities (hostOptionExempt). Interpreted and raw string
// literals both count. A test of the core may use such a value, as the
// adapters' owned arguments are test data there.
func ruleNoHostOptionLiterals(files []goFile) []string {
	const why = "host-specific argument names belong to the adapter of the host (R-RUN-01)"
	var out []string
	for _, f := range nonTest(files) {
		if !inTree(f.Dir, "internal") || inAnyTree(f.Dir, hostOptionExempt) {
			continue
		}
		ast.Inspect(f.File, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			if value, err := strconv.Unquote(lit.Value); err == nil && hostOptionLiteral.MatchString(value) {
				out = append(out, fmt.Sprintf("%s: the string %s looks like a command-line option; %s", f.pos(lit), lit.Value, why))
			}
			return true
		})
	}
	return out
}

// ruleRuntimeWritesNoFiles (R-WS-08): the non-test files under internal/runtime
// and internal/agent reference none of the os functions that create, modify or
// remove a file (fileWritingOSFuncs), so that an adapter cannot edit the
// configuration files of a harness. A local name for the import is resolved,
// and a dot import of os is reported, because it hides every reference. The rule
// is a guard rail on the usual calls, not a sandbox.
func ruleRuntimeWritesNoFiles(files []goFile) []string {
	const why = "adapters never write files, so they never edit harness configuration (R-WS-08)"
	var out []string
	for _, f := range nonTest(files) {
		if inAnyTree(f.Dir, adapterTrees) {
			out = append(out, forbidRefs(f, map[string][]string{"os": fileWritingOSFuncs}, why)...)
		}
	}
	return out
}

// ruleNoDeletion (R-PER-10): the non-test files under internal/ and cmd/ never
// remove or truncate anything: no selector named Remove, RemoveAll, Unlink,
// Unlinkat or Rmdir (which also covers the syscall functions of those names),
// and no selector named Truncate or Ftruncate outside journalFile. Bellona
// deletes plans, events and logs only on an explicit user command, which is
// not part of the MVP. The files of
// internal/storage and internal/engine also never create-or-truncate a file:
// they write through temporary files and atomic renames, and the store
// constructors are named CreateRun and OpenRun for that reason.
func ruleNoDeletion(files []goFile) []string {
	const why = "Bellona never deletes or truncates data automatically (R-PER-10)"
	var out []string
	for _, f := range nonTest(files) {
		if !inTree(f.Dir, "internal") && !inTree(f.Dir, "cmd") {
			continue
		}
		guarded := inTree(f.Dir, "internal/storage") || inTree(f.Dir, "internal/engine")
		for _, pkg := range []string{"os", "syscall"} {
			if hasDotImport(f, pkg) {
				out = append(out, fmt.Sprintf("%s: dot import of %s hides references to it; %s", f.Name, pkg, why))
			}
		}
		out = append(out, forbidSelectors(f, func(name string) bool {
			switch name {
			case "Remove", "RemoveAll", "Unlink", "Unlinkat", "Rmdir":
				return true
			case "Truncate", "Ftruncate":
				return f.Name != journalFile
			case "Create", "WriteFile":
				return guarded
			}
			return false
		}, why)...)
		qualified := map[string][]string{}
		if f.Name == journalFile {
			qualified["os"] = []string{"Truncate"} // the journal may truncate a file it holds, not call os.Truncate
		}
		if guarded {
			qualified["os"] = append(qualified["os"], "O_TRUNC")
			qualified["syscall"] = []string{"O_TRUNC"}
		}
		out = append(out, forbidRefs(f, qualified, why)...)
	}
	return out
}

// ruleEnglishComments: documentation and comments are written in English
// (AGENTS.md), so no comment of any Go file, test files included, holds a
// letter outside the Latin script. Digits, punctuation and symbols such as the
// section sign, arrows and the less-than-or-equal sign are not letters, and a
// Latin letter with a diacritic is a Latin letter. The micro sign belongs to no
// script, so it is reported too: write the unit out. The string literals of the
// non-test files are gosmopolitan's, and no linter reads a comment, which is
// why this rule exists. Each comment is reported once.
func ruleEnglishComments(files []goFile) []string {
	var out []string
	for _, f := range files {
		for _, cg := range f.File.Comments {
			for _, c := range cg.List {
				for _, r := range c.Text {
					if unicode.IsLetter(r) && !unicode.Is(unicode.Latin, r) {
						out = append(out, fmt.Sprintf("%s: the comment holds %q, a letter outside the Latin script; write comments in English", f.pos(c), r))
						break
					}
				}
			}
		}
	}
	return out
}

// ruleAdapterSearchesNoPath: the Claude Code adapter has no default executable
// and never searches PATH (package claudecode), so that a caller that forgot to
// name an executable cannot reach whatever claude is on the search path. Its
// non-test files do not reference exec.LookPath. A local name for the import is
// resolved, and a dot import of os/exec is reported, because it hides every
// reference. A caller that wants the CLI from PATH resolves it outside the
// adapter and passes the absolute path in.
func ruleAdapterSearchesNoPath(files []goFile) []string {
	const why = "the adapter runs the absolute executable it is given and never searches PATH"
	var out []string
	for _, f := range nonTest(files) {
		if inTree(f.Dir, "internal/runtime/claudecode") {
			out = append(out, forbidRefs(f, map[string][]string{"os/exec": {"LookPath"}}, why)...)
		}
	}
	return out
}

// architectureLinters are the linters that carry architecture rules in
// .golangci.json. A directive that silences one of them would turn off such a
// rule at one site, which this test never allowed.
var architectureLinters = []string{"depguard", "forbidigo"}

// lintDirective reads a line comment as a nolint directive, generously, and
// returns the names in its list of linters, in lower case. ok is false when
// the comment is not a directive: once the leading slashes and spaces are
// removed, the text must start with the word nolint, in any case, and then
// have a space, a colon or its end. A colon starts the list, which runs up to
// the next double slash and holds names separated by commas or white space.
func lintDirective(text string) (names []string, ok bool) {
	if !strings.HasPrefix(text, "//") {
		return nil, false
	}
	const word = "nolint"
	body := strings.TrimLeft(text, "/ ")
	if len(body) < len(word) || !strings.EqualFold(body[:len(word)], word) {
		return nil, false
	}
	rest := body[len(word):]
	if rest != "" && rest[0] != ' ' && rest[0] != ':' {
		return nil, false
	}
	list, hasList := strings.CutPrefix(rest, ":")
	if !hasList {
		return nil, true
	}
	list, _, _ = strings.Cut(list, "//")
	for _, name := range strings.Fields(strings.ReplaceAll(list, ",", " ")) {
		names = append(names, strings.ToLower(name))
	}
	return names, true
}

// silencesArchitecture reports whether a directive with the given names
// silences an architecture linter: it has no names, so it silences every
// linter, or a name contains the name of an architecture linter, or a name
// starts with all. The rule is deliberately stricter than golangci-lint 2.15.0,
// which does not read every one of these comments as a directive for such a
// linter: it splits the list at commas only, compares the directive word and
// the names exactly, and reads only a name that starts with all as all. A
// later version that parses directives more leniently must not reopen the
// bypass, and no such comment exists in the tree.
func silencesArchitecture(names []string) bool {
	return len(names) == 0 || slices.ContainsFunc(names, func(n string) bool {
		return strings.HasPrefix(n, "all") ||
			slices.ContainsFunc(architectureLinters, func(l string) bool { return strings.Contains(n, l) })
	})
}

// ruleNoLintBypass: no comment of any Go file, test files included, is a
// directive that silences an architecture linter. golangci-lint honours such
// a directive and its linter nolintlint accepts it, so without this rule one
// comment would silence a rule that this test never let anyone silence.
// Change .golangci.json deliberately instead.
func ruleNoLintBypass(files []goFile) []string {
	var out []string
	for _, f := range files {
		for _, cg := range f.File.Comments {
			for _, c := range cg.List {
				names, ok := lintDirective(c.Text)
				if !ok {
					continue
				}
				if silencesArchitecture(names) {
					out = append(out, fmt.Sprintf("%s: %s silences an architecture rule; change .golangci.json deliberately instead", f.pos(c), c.Text))
				}
			}
		}
	}
	return out
}

// requiredArchitectureLinters are the architecture linters that
// linters.enable of the lint configuration must list. Every name in
// architectureLinters is protected from being switched off or silenced, and
// each is required in linters.enable as soon as the configuration uses it.
var requiredArchitectureLinters = []string{"depguard", "forbidigo"}

// architectureExclusions lists the entries of linters.exclusions.rules that
// may name an architecture linter. Each is the JSON text of one entry and must
// equal the entry of the lint configuration member for member. Every entry
// needs a reason, which AGENTS.md records with the other choices of the lint
// configuration.
//
// forbidigo has no scope of its own: golangci-lint scopes a linter only
// through exclusion rules. These two entries are its scope, the non-test files
// under internal/, because cmd/ and the tests may do command-line I/O (the
// forbidigo patterns all enforce R-CLI-04). They select by path only, never by
// text or source, which a rewording of a line could slip past.
var architectureExclusions = []string{
	`{"path-except": "^internal/", "linters": ["forbidigo"]}`,
	`{"path": "_test\\.go$", "linters": ["forbidigo"]}`,
}

// namesArchitectureLinter reports whether a linter name of the lint
// configuration is, or could be read as, an architecture linter or all
// linters. It over-approximates in the same way as silencesArchitecture.
func namesArchitectureLinter(name string) bool {
	return silencesArchitecture([]string{strings.ToLower(name)})
}

// stringList returns v as a list of strings; ok is false when v is not one.
func stringList(v any) (list []string, ok bool) {
	items, ok := v.([]any)
	if !ok {
		return nil, false
	}
	for _, item := range items {
		s, ok := item.(string)
		if !ok {
			return nil, false
		}
		list = append(list, s)
	}
	return list, true
}

// lintValueSet reports whether a value of the lint configuration deviates from
// the zero value that means "not set": it is present and neither false nor an
// empty string. An unexpected type counts as set.
func lintValueSet(v any) bool { return v != nil && v != false && v != "" }

// ruleLintConfigKeepsArchitecture: the lint configuration keeps the
// architecture linters in force. Moving the architecture rules into
// .golangci.json would otherwise open a bypass that this test never allowed:
// one change to that file could switch a rule off without a trace in a code
// comment. The rule reports
//
//   - a required linter that linters.enable does not list, and an architecture
//     linter that linters.disable lists;
//   - an exclusion rule without a linters list, which excludes every linter
//     for the paths, texts or sources that it matches, and an exclusion rule
//     that names an architecture linter and is not equal to an entry of
//     allowed, the JSON texts of the permitted entries;
//   - exclusion paths, paths-except or presets, and generated files that are
//     not linted, because each hides findings from every linter;
//   - issues.new, issues.new-from-rev, issues.new-from-patch and
//     issues.new-from-merge-base, which hide findings on unchanged lines;
//   - run.tests set to anything but true: golangci-lint would stop linting the
//     test files, which the module-wide depguard rules cover. The rule does not
//     ask whether golangci-lint reads a string or a number as false.
func ruleLintConfigKeepsArchitecture(data []byte, required, allowed []string) []string {
	cfg, err := decodeLintConfig(data)
	if err != nil {
		return []string{err.Error()}
	}
	var out []string
	bad := func(format string, args ...any) {
		out = append(out, lintConfigFile+": "+fmt.Sprintf(format, args...))
	}
	allowedEntries := make([]map[string]any, 0, len(allowed))
	for i, text := range allowed {
		tree, err := decodeFolded([]byte(text))
		if err != nil {
			bad("entry %d of architectureExclusions: %v", i, err)
			continue
		}
		entry, ok := tree.(map[string]any)
		if !ok {
			bad("entry %d of architectureExclusions is not a JSON object", i)
			continue
		}
		allowedEntries = append(allowedEntries, entry)
	}

	l := cfg.Linters
	for _, name := range required {
		if !slices.Contains(l.Enable, name) {
			bad("linters.enable does not list %s: the architecture linters stay enabled", name)
		}
	}
	for _, name := range l.Disable {
		if namesArchitectureLinter(name) {
			bad("linters.disable lists %q: the architecture linters stay enabled", name)
		}
	}
	for i, entry := range l.Exclusions.Rules {
		names, ok := stringList(entry["linters"])
		if !ok || len(names) == 0 {
			bad("linters.exclusions.rules[%d] has no linters list, so it excludes every linter for its match", i)
			continue
		}
		if slices.ContainsFunc(names, namesArchitectureLinter) &&
			!slices.ContainsFunc(allowedEntries, func(a map[string]any) bool { return reflect.DeepEqual(a, entry) }) {
			bad("linters.exclusions.rules[%d] excludes an architecture linter and is not an entry of architectureExclusions in internal/archtest", i)
		}
	}
	if len(l.Exclusions.Paths) > 0 {
		bad("linters.exclusions.paths is set: it hides every file that it matches from every linter")
	}
	if len(l.Exclusions.PathsExcept) > 0 {
		bad("linters.exclusions.paths-except is set: it hides every file that it does not match from every linter")
	}
	if len(l.Exclusions.Presets) > 0 {
		bad("linters.exclusions.presets is set: a preset hides findings from every linter")
	}
	if l.Exclusions.Generated != "disable" {
		bad(`linters.exclusions.generated is %q, want "disable": generated files are linted like any other`, l.Exclusions.Generated)
	}
	if v := cfg.Run.Tests; v != nil && v != true {
		bad("run.tests is %#v, want true: golangci-lint would stop linting the test files", v)
	}
	for _, m := range []struct {
		name string
		v    any
	}{
		{"new", cfg.Issues.New},
		{"new-from-rev", cfg.Issues.NewFromRev},
		{"new-from-patch", cfg.Issues.NewFromPatch},
		{"new-from-merge-base", cfg.Issues.NewFromMergeBase},
	} {
		if lintValueSet(m.v) {
			bad("issues.%s is set: it hides findings on unchanged lines", m.name)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// The architecture test on the real tree
// ---------------------------------------------------------------------------

func TestArchitecture(t *testing.T) {
	root, err := moduleRoot()
	if err != nil {
		t.Fatal(err)
	}
	goMod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	modPath, err := modulePath(string(goMod))
	if err != nil {
		t.Fatal(err)
	}
	files, err := loadModule(root)
	if err != nil {
		t.Fatalf("parse the module: %v", err)
	}
	if len(files) == 0 {
		t.Fatal("no Go files found; the loader is broken")
	}
	lintData, err := os.ReadFile(filepath.Join(root, lintConfigFile))
	if err != nil {
		t.Fatal(err)
	}
	matrix, shape := matrixFromLintConfig(lintData, modPath)
	rules := []struct {
		name string
		run  func() []string
	}{
		{"R-TECH-01 go.mod has no require directive", func() []string { return ruleNoRequire(string(goMod)) }},
		{"dependency matrix shape", func() []string { return shape }},
		{"dependency matrix completeness", func() []string { return ruleMatrixComplete(files, matrix) }},
		{"lint config keeps the architecture linters", func() []string {
			return ruleLintConfigKeepsArchitecture(lintData, requiredArchitectureLinters, architectureExclusions)
		}},
		{"no nolint for the architecture linters", func() []string { return ruleNoLintBypass(files) }},
		{"R-PER-06 purity", func() []string { return rulePurity(files) }},
		{"comments in English", func() []string { return ruleEnglishComments(files) }},
		{"the Claude Code adapter searches no PATH", func() []string { return ruleAdapterSearchesNoPath(files) }},
		{"R-RUN-01 no host option literals in the core", func() []string { return ruleNoHostOptionLiterals(files) }},
		{"R-WS-08 adapters write no files", func() []string { return ruleRuntimeWritesNoFiles(files) }},
		{"R-PER-10 no deletion or truncation", func() []string { return ruleNoDeletion(files) }},
	}
	for _, r := range rules {
		t.Run(r.name, func(t *testing.T) {
			for _, v := range r.run() {
				t.Error(v)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Unit tests of the rules against synthetic sources
// ---------------------------------------------------------------------------

const testModule = "example.com/bellona"

// synth parses source as the file name relative to the module root.
func synth(t *testing.T, name, src string) goFile {
	t.Helper()
	fset := token.NewFileSet()
	af, err := parser.ParseFile(fset, name, src, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}
	dir := path.Dir(name)
	if dir == "." {
		dir = ""
	}
	return goFile{Dir: dir, Name: name, Test: strings.HasSuffix(name, "_test.go"), File: af, Fset: fset}
}

// wantViolations checks that the rule reported exactly n violations and that
// the first one mentions each of the given fragments.
func wantViolations(t *testing.T, got []string, n int, fragments ...string) {
	t.Helper()
	if len(got) != n {
		t.Fatalf("got %d violations, want %d:\n%s", len(got), n, strings.Join(got, "\n"))
	}
	for _, frag := range fragments {
		if !strings.Contains(strings.Join(got, "\n"), frag) {
			t.Errorf("violations do not mention %q:\n%s", frag, strings.Join(got, "\n"))
		}
	}
}

func TestRuleNoRequire(t *testing.T) {
	wantViolations(t, ruleNoRequire("module example.com/m\n\ngo 1.27.3\n"), 0)
	wantViolations(t, ruleNoRequire("module example.com/m\n// require example.com/x v1.0.0\n"), 0)
	wantViolations(t, ruleNoRequire("module example.com/m\n\nrequire example.com/x v1.0.0\n"), 1, "go.mod:3")
	wantViolations(t, ruleNoRequire("module example.com/m\n\nrequire (\n\texample.com/x v1.0.0\n)\n"), 1, "go.mod:3")
	wantViolations(t, ruleNoRequire("module m\nrequire(\n\texample.com/x v1\n)\n"), 1, "go.mod:2")
	wantViolations(t, ruleNoRequire("module m\n\trequire example.com/x v1 // indirect\n"), 1)
}

func TestMatrixFromLintConfig(t *testing.T) {
	const ok = `{"linters": {"default": "none", "settings": {"depguard": {"rules": {
		"no-json-v1": {"files": ["$all"], "deny": [{"pkg": "encoding/json$", "desc": "v2"}]},
		"internal/low": {"list-mode": "strict", "files": ["${base-path}/internal/low/*.go", "!$test"], "allow": ["$gostd"]},
		"internal/high": {"list-mode": "strict", "files": ["${base-path}/internal/high/*.go", "!$test"],
			"allow": ["$gostd", "example.com/bellona/internal/low$"]}}}}}}`
	want := map[string][]string{"internal/low": {}, "internal/high": {"internal/low"}}
	matrix, shape := matrixFromLintConfig([]byte(ok), testModule)
	wantViolations(t, shape, 0)
	if !reflect.DeepEqual(matrix, want) {
		t.Errorf("matrix = %v, want %v", matrix, want)
	}

	// golangci-lint reads member names in any case, so the matrix is the same.
	folded := strings.NewReplacer(`"linters"`, `"Linters"`, `"settings"`, `"Settings"`, `"depguard"`, `"DepGuard"`,
		`"rules"`, `"Rules"`, `"list-mode"`, `"List-Mode"`, `"files"`, `"Files"`, `"allow"`, `"ALLOW"`,
		`"internal/low"`, `"Internal/Low"`).Replace(ok)
	matrix, shape = matrixFromLintConfig([]byte(folded), testModule)
	wantViolations(t, shape, 0)
	if !reflect.DeepEqual(matrix, want) {
		t.Errorf("matrix of the folded configuration = %v, want %v", matrix, want)
	}

	// Rules and members outside the managed trees are not matrix rules.
	matrix, shape = matrixFromLintConfig([]byte(`{"linters": {"settings": {"depguard": {"rules": {"tools/gen": {}, "storage-importers": {"files": ["$all"]}}}}}}`), testModule)
	wantViolations(t, shape, 0)
	if len(matrix) != 0 {
		t.Errorf("matrix = %v, want it empty", matrix)
	}

	const (
		files = `"files": ["${base-path}/internal/x/*.go", "!$test"]`
		mode  = `"list-mode": "strict"`
		allow = `"allow": ["$gostd"]`
	)
	for _, tt := range []struct{ name, body, want string }{
		{"no list-mode", `{` + files + `, ` + allow + `}`, `list-mode`},
		{"lax list-mode", `{"list-mode": "lax", ` + files + `, ` + allow + `}`, `list-mode`},
		{"list-mode in another case", `{"List-Mode": "lax", ` + files + `, ` + allow + `}`, `list-mode`},
		{"relative glob", `{` + mode + `, "files": ["internal/x/*.go", "!$test"], ` + allow + `}`, `files`},
		{"recursive glob", `{` + mode + `, "files": ["${base-path}/internal/x/**", "!$test"], ` + allow + `}`, `files`},
		{"glob of another package", `{` + mode + `, "files": ["${base-path}/internal/y/*.go", "!$test"], ` + allow + `}`, `files`},
		{"glob in another case", `{` + mode + `, "Files": ["internal/x/*.go", "!$test"], ` + allow + `}`, `files`},
		{"no !$test", `{` + mode + `, "files": ["${base-path}/internal/x/*.go"], ` + allow + `}`, `files`},
		{"no files", `{` + mode + `, ` + allow + `}`, `files`},
		{"empty allow", `{` + mode + `, ` + files + `, "allow": []}`, `$gostd`},
		{"no allow", `{` + mode + `, ` + files + `}`, `$gostd`},
		{"allow without $gostd", `{` + mode + `, ` + files + `, "allow": ["example.com/bellona/internal/y$"]}`, `$gostd`},
		{"allow entry without $", `{` + mode + `, ` + files + `, "allow": ["$gostd", "example.com/bellona/internal/y"]}`, `allow entry`},
		{"allow prefix entry", `{` + mode + `, ` + files + `, "allow": ["$gostd", "example.com/bellona/"]}`, `allow entry`},
		{"allow entry of another module", `{` + mode + `, ` + files + `, "allow": ["$gostd", "example.com/other/y$"]}`, `allow entry`},
		{"second $gostd", `{` + mode + `, ` + files + `, "allow": ["$gostd", "$gostd"]}`, `allow entry`},
		{"allow lists a package twice", `{` + mode + `, ` + files + `, "allow": ["$gostd", "example.com/bellona/internal/y$", "example.com/bellona/internal/y$"]}`, `twice`},
		{"deny list", `{` + mode + `, ` + files + `, ` + allow + `, "deny": [{"pkg": "os"}]}`, `deny`},
		{"deny list in another case", `{` + mode + `, ` + files + `, ` + allow + `, "DENY": [{"pkg": "os"}]}`, `deny`},
	} {
		rule := `{"linters": {"settings": {"depguard": {"rules": {"internal/x": ` + tt.body + `}}}}}`
		_, shape := matrixFromLintConfig([]byte(rule), testModule)
		if len(shape) == 0 {
			t.Errorf("%s: no violation", tt.name)
			continue
		}
		if !strings.Contains(strings.Join(shape, "\n"), tt.want) {
			t.Errorf("%s: violations do not mention %q:\n%s", tt.name, tt.want, strings.Join(shape, "\n"))
		}
	}

	good := `{` + mode + `, ` + files + `, ` + allow + `}`
	for _, tt := range []struct{ name, config, want string }{
		{"two rule names that differ in case", `{"linters": {"settings": {"depguard": {"rules": {"internal/x": ` + good + `, "Internal/X": ` + good + `}}}}}`, "differ in case only"},
		{"unknown spelling of list-mode", `{"linters": {"settings": {"depguard": {"rules": {"internal/x": {"listmode": "strict", ` + files + `, ` + allow + `}}}}}}`, "list-mode"},
		{"unknown spelling of list-mode with an underscore", `{"linters": {"settings": {"depguard": {"rules": {"internal/x": {"list_mode": "strict", ` + files + `, ` + allow + `}}}}}}`, "list-mode"},
		{"duplicate rule name", `{"linters": {"settings": {"depguard": {"rules": {"internal/x": ` + good + `, "internal/x": ` + good + `}}}}}`, "duplicate"},
		{"duplicate member", `{"linters": {"settings": {"depguard": {"rules": {"internal/x": {` + mode + `, ` + mode + `, ` + files + `, ` + allow + `}}}}}}`, "duplicate"},
		{"members that differ in case only", `{"linters": {"settings": {"depguard": {"rules": {"internal/x": {` + mode + `, "List-Mode": "lax", ` + files + `, ` + allow + `}}}}}}`, "differ in case only"},
		{"two linters objects that differ in case only", `{"linters": {"settings": {"depguard": {"rules": {"internal/x": ` + good + `}}}}, "Linters": {}}`, "differ in case only"},
		{"not JSON", `{"linters": `, lintConfigFile},
		{"empty", ``, lintConfigFile},
		{"allow is not a list", `{"linters": {"settings": {"depguard": {"rules": {"internal/x": {` + mode + `, ` + files + `, "allow": "$gostd"}}}}}}`, lintConfigFile},
	} {
		matrix, shape := matrixFromLintConfig([]byte(tt.config), testModule)
		if len(shape) == 0 {
			t.Errorf("%s: no violation (matrix %v)", tt.name, matrix)
			continue
		}
		if !strings.Contains(strings.Join(shape, "\n"), tt.want) {
			t.Errorf("%s: violations do not mention %q:\n%s", tt.name, tt.want, strings.Join(shape, "\n"))
		}
	}
}

func TestRuleMatrixComplete(t *testing.T) {
	matrix := map[string][]string{"internal/low": {}, "internal/high": {"internal/low"}}
	known := []goFile{synth(t, "internal/low/low.go", `package low`), synth(t, "internal/high/high.go", `package high`)}
	wantViolations(t, ruleMatrixComplete(known, matrix), 0)

	unknown := append(slices.Clone(known),
		synth(t, "internal/newpkg/a.go", `package newpkg`),
		synth(t, "internal/newpkg/b.go", `package newpkg`))
	wantViolations(t, ruleMatrixComplete(unknown, matrix), 1, "package internal/newpkg has no depguard rule")

	for _, name := range []string{"cmd/tool/main.go", "roles/roles.go", "internal/x/y/z.go", "internal/low/sub/a.go"} {
		wantViolations(t, ruleMatrixComplete(append(slices.Clone(known), synth(t, name, `package p`)), matrix), 1, "has no depguard rule")
	}

	// Test files and packages outside internal/, cmd/ and roles/ are not governed.
	exempt := append(slices.Clone(known),
		synth(t, "internal/archtest/only_test.go", `package archtest`),
		synth(t, "tools/gen/gen.go", `package main`))
	wantViolations(t, ruleMatrixComplete(exempt, matrix), 0)

	// A rule for a package that has no non-test file checks nothing.
	stale := []goFile{synth(t, "internal/low/low.go", `package low`), synth(t, "internal/high/high_test.go", `package high`)}
	wantViolations(t, ruleMatrixComplete(stale, matrix), 1, `depguard rule "internal/high" names no package`)
	wantViolations(t, ruleMatrixComplete(nil, matrix), 2, "names no package")

	// Without a matrix there is nothing to compare, and with an empty one every
	// package lacks a rule.
	wantViolations(t, ruleMatrixComplete(known, nil), 0)
	wantViolations(t, ruleMatrixComplete(known, map[string][]string{}), 2, "has no depguard rule")
}

func TestRuleLintConfigKeepsArchitecture(t *testing.T) {
	required := []string{"depguard"}
	const (
		scoped = `{"path": "^internal/x/", "linters": ["forbidigo"]}`
		plain  = `{"path": "_test\\.go$", "linters": ["gosec", "gosmopolitan"]}`
	)
	config := func(linters, issues string) []byte {
		return []byte(`{"linters": {"default": "none", ` + linters + `}` + issues + `}`)
	}
	const (
		enabled     = `"enable": ["errcheck", "depguard", "gosec"]`
		generated   = `"exclusions": {"generated": "disable", "rules": [` + plain + `]}`
		noIssueOpts = `, "issues": {"max-issues-per-linter": 0, "new": false, "new-from-rev": ""}`
	)
	ok := config(enabled+`, `+generated, noIssueOpts)
	wantViolations(t, ruleLintConfigKeepsArchitecture(ok, required, nil), 0)

	// run.tests may be absent, true, or null, which golangci-lint reads as unset
	// (checked against 2.15.0: each keeps linting the test files).
	for _, run := range []string{`, "run": {"relative-path-mode": "gomod"}`, `, "run": {"tests": true}`, `, "run": {"tests": null}`} {
		wantViolations(t, ruleLintConfigKeepsArchitecture(config(enabled+`, `+generated, noIssueOpts+run), required, nil), 0)
	}

	// An entry of the allowlist may name an architecture linter, and only an
	// entry that equals it member for member.
	withScoped := func(entry string) []byte {
		return config(enabled+`, "exclusions": {"generated": "disable", "rules": [`+plain+`, `+entry+`]}`, "")
	}
	wantViolations(t, ruleLintConfigKeepsArchitecture(withScoped(scoped), required, []string{scoped}), 0)
	wantViolations(t, ruleLintConfigKeepsArchitecture(withScoped(scoped), required, []string{`{"linters": ["forbidigo"], "path": "^internal/x/"}`}), 0)
	wantViolations(t, ruleLintConfigKeepsArchitecture(withScoped(`{"Path": "^internal/x/", "Linters": ["forbidigo"]}`), required, []string{scoped}), 0)
	wantViolations(t, ruleLintConfigKeepsArchitecture(withScoped(scoped), required, nil), 1, "not an entry of architectureExclusions")
	wantViolations(t, ruleLintConfigKeepsArchitecture(withScoped(scoped), required, []string{plain}), 1, "not an entry of architectureExclusions")
	wantViolations(t, ruleLintConfigKeepsArchitecture(withScoped(`{"path": "^internal/x/", "linters": ["forbidigo"], "text": "x"}`), required, []string{scoped}), 1, "not an entry")
	wantViolations(t, ruleLintConfigKeepsArchitecture(withScoped(`{"path": "^internal/", "linters": ["forbidigo"]}`), required, []string{scoped}), 1, "not an entry")
	wantViolations(t, ruleLintConfigKeepsArchitecture(withScoped(`{"path": "^internal/x/", "linters": ["forbidigo", "errcheck"]}`), required, []string{scoped}), 1, "not an entry")
	wantViolations(t, ruleLintConfigKeepsArchitecture(withScoped(`{"path": "^internal/x/", "linters": ["depguard"]}`), required, []string{scoped}), 1, "not an entry")
	wantViolations(t, ruleLintConfigKeepsArchitecture(withScoped(scoped), required, []string{`not json`}), 2, "entry 0 of architectureExclusions")
	wantViolations(t, ruleLintConfigKeepsArchitecture(withScoped(scoped), required, []string{`[]`}), 2, "is not a JSON object")
	wantViolations(t, ruleLintConfigKeepsArchitecture(withScoped(scoped), required, []string{`{"Path": "a", "path": "b"}`}), 2, "differ in case only")

	for _, tt := range []struct{ name, config, want string }{
		{"depguard is not enabled", string(config(`"enable": ["errcheck"], `+generated, "")), "does not list depguard"},
		{"no enable list", string(config(generated, "")), "does not list depguard"},
		{"empty enable list", string(config(`"enable": [], `+generated, "")), "does not list depguard"},
		{"depguard enabled under another name", string(config(`"enable": ["Depguard"], `+generated, "")), "does not list depguard"},
		{"depguard is disabled", string(config(enabled+`, "disable": ["depguard"], `+generated, "")), "linters.disable lists"},
		{"depguard is disabled in another case", string(config(enabled+`, "Disable": ["DepGuard"], `+generated, "")), "linters.disable lists"},
		{"depguard is disabled with other linters", string(config(enabled+`, "disable": ["gosec", "xdepguardx"], `+generated, "")), "linters.disable lists"},
		{"forbidigo is disabled", string(config(enabled+`, "disable": ["forbidigo"], `+generated, "")), "linters.disable lists"},
		{"all linters are disabled", string(config(enabled+`, "disable": ["all"], `+generated, "")), "linters.disable lists"},
		{"enable in another case", string(config(`"ENABLE": ["errcheck"], `+generated, "")), "does not list depguard"},
		// A spelling that golangci-lint does not know stays unknown here too, although
		// encoding/json/v2 would match it to the member by ignoring hyphens and underscores.
		{"enable with a hyphen", string(config(`"en-able": ["depguard"], `+generated, "")), "does not list depguard"},
		{"enable with an underscore", string(config(`"en_able": ["depguard"], `+generated, "")), "does not list depguard"},
		{"generated with an underscore", string(config(enabled+`, "exclusions": {"gene_rated": "disable"}`, "")), "exclusions.generated"},

		{"exclusion without linters", string(config(enabled+`, "exclusions": {"generated": "disable", "rules": [{"path": "x"}]}`, "")), "no linters list"},
		{"exclusion with an empty linters list", string(config(enabled+`, "exclusions": {"generated": "disable", "rules": [{"path": "x", "linters": []}]}`, "")), "no linters list"},
		{"exclusion with null linters", string(config(enabled+`, "exclusions": {"generated": "disable", "rules": [{"path": "x", "linters": null}]}`, "")), "no linters list"},
		{"exclusion with linters that is no list", string(config(enabled+`, "exclusions": {"generated": "disable", "rules": [{"path": "x", "linters": "gosec"}]}`, "")), "no linters list"},
		{"exclusion with a linter that is no string", string(config(enabled+`, "exclusions": {"generated": "disable", "rules": [{"path": "x", "linters": [1]}]}`, "")), "no linters list"},
		{"empty exclusion", string(config(enabled+`, "exclusions": {"generated": "disable", "rules": [{}]}`, "")), "no linters list"},
		{"exclusion with a member that differs in case only", string(config(enabled+`, "exclusions": {"generated": "disable", "rules": [{"linters": ["gosec"], "Linters": ["depguard"]}]}`, "")), "differ in case only"},
		{"exclusion of depguard", string(config(enabled+`, "exclusions": {"generated": "disable", "rules": [{"path": "x", "linters": ["gosec", "depguard"]}]}`, "")), "not an entry"},
		{"exclusion of depguard in another case", string(config(enabled+`, "exclusions": {"generated": "disable", "rules": [{"path": "x", "Linters": ["Depguard"]}]}`, "")), "not an entry"},
		{"exclusion of forbidigo", string(config(enabled+`, "exclusions": {"generated": "disable", "rules": [{"path": "x", "linters": ["forbidigo"]}]}`, "")), "not an entry"},
		{"exclusion of all", string(config(enabled+`, "exclusions": {"generated": "disable", "rules": [{"path": "x", "linters": ["all"]}]}`, "")), "not an entry"},

		{"exclusion paths", string(config(enabled+`, "exclusions": {"generated": "disable", "paths": ["internal/engine/"]}`, "")), "exclusions.paths"},
		{"exclusion paths-except", string(config(enabled+`, "exclusions": {"generated": "disable", "paths-except": ["^internal/engine/"]}`, "")), "exclusions.paths-except"},
		{"exclusion presets", string(config(enabled+`, "exclusions": {"generated": "disable", "presets": ["comments"]}`, "")), "exclusions.presets"},
		{"generated files are skipped", string(config(enabled+`, "exclusions": {"generated": "lax"}`, "")), "exclusions.generated"},
		{"generated files are skipped strictly", string(config(enabled+`, "exclusions": {"generated": "strict"}`, "")), "exclusions.generated"},
		{"generated is not set", string(config(enabled+`, "exclusions": {"rules": []}`, "")), "exclusions.generated"},
		{"no exclusions", string(config(enabled, "")), "exclusions.generated"},
		{"generated in another case", string(config(enabled+`, "Exclusions": {"Generated": "lax"}`, "")), "exclusions.generated"},

		{"issues.new", string(config(enabled+`, `+generated, `, "issues": {"new": true}`)), "issues.new "},
		{"issues.new as a string", string(config(enabled+`, `+generated, `, "issues": {"new": "true"}`)), "issues.new "},
		{"issues.new-from-rev", string(config(enabled+`, `+generated, `, "issues": {"new-from-rev": "HEAD~1"}`)), "issues.new-from-rev"},
		{"issues.new-from-patch", string(config(enabled+`, `+generated, `, "Issues": {"New-From-Patch": "a.patch"}`)), "issues.new-from-patch"},
		{"issues.new-from-merge-base", string(config(enabled+`, `+generated, `, "issues": {"new-from-merge-base": "main"}`)), "issues.new-from-merge-base"},

		// golangci-lint 2.15.0 reads a string or a number as a boolean, so "false"
		// and 0 stop the linting of test files like false does.
		{"run.tests is false", string(config(enabled+`, `+generated, `, "run": {"tests": false}`)), "run.tests is false"},
		{"run.tests is the string false", string(config(enabled+`, `+generated, `, "run": {"tests": "false"}`)), `run.tests is "false"`},
		{"run.tests is 0", string(config(enabled+`, `+generated, `, "run": {"tests": 0}`)), "run.tests is"},
		{"run.tests is an empty string", string(config(enabled+`, `+generated, `, "run": {"tests": ""}`)), "run.tests is"},
		{"run.tests in another case", string(config(enabled+`, `+generated, `, "Run": {"Tests": false}`)), "run.tests is false"},

		{"not JSON", `{"linters": `, lintConfigFile},
		{"empty", ``, lintConfigFile},
		{"duplicate member", string(config(enabled+`, "enable": [], `+generated, "")), "duplicate"},
		{"duplicate linters object", `{"linters": {` + enabled + `, ` + generated + `}, "Linters": {"disable": ["depguard"]}}`, "differ in case only"},
		{"enable is not a list", string(config(`"enable": "depguard", `+generated, "")), lintConfigFile},
	} {
		got := ruleLintConfigKeepsArchitecture([]byte(tt.config), required, nil)
		if len(got) == 0 {
			t.Errorf("%s: no violation", tt.name)
			continue
		}
		if !strings.Contains(strings.Join(got, "\n"), tt.want) {
			t.Errorf("%s: violations do not mention %q:\n%s", tt.name, tt.want, strings.Join(got, "\n"))
		}
	}

	// Each required linter is checked, and an architecture linter that is not
	// required may stay out of linters.enable.
	wantViolations(t, ruleLintConfigKeepsArchitecture(ok, []string{"depguard", "forbidigo"}, nil), 1, "does not list forbidigo")
	wantViolations(t, ruleLintConfigKeepsArchitecture(ok, nil, nil), 0)
}

// TestArchitectureExclusionsAreTheForbidigoScope checks the package variables
// themselves, not the rule's parameters: the allowlist holds the two path-only
// entries that scope forbidigo, forbidigo is required, and neither a third
// entry nor a widened one passes.
func TestArchitectureExclusionsAreTheForbidigoScope(t *testing.T) {
	if !slices.Contains(requiredArchitectureLinters, "forbidigo") || !slices.Contains(requiredArchitectureLinters, "depguard") {
		t.Fatalf("requiredArchitectureLinters = %q, want depguard and forbidigo", requiredArchitectureLinters)
	}
	if len(architectureExclusions) != 2 {
		t.Fatalf("architectureExclusions has %d entries, want the two entries that scope forbidigo", len(architectureExclusions))
	}
	entries := make([]map[string]any, len(architectureExclusions))
	for i, text := range architectureExclusions {
		tree, err := decodeFolded([]byte(text))
		if err != nil {
			t.Fatalf("entry %d: %v", i, err)
		}
		entry, ok := tree.(map[string]any)
		if !ok {
			t.Fatalf("entry %d is not a JSON object", i)
		}
		for name := range entry {
			if !slices.Contains([]string{"path", "path-except", "linters"}, name) {
				t.Errorf("entry %d has the member %q; the scope of forbidigo is selected by path only", i, name)
			}
		}
		if list, ok := stringList(entry["linters"]); !ok || !slices.Equal(list, []string{"forbidigo"}) {
			t.Errorf("entry %d linters = %v, want [forbidigo] alone", i, entry["linters"])
		}
		_, hasPath := entry["path"]
		_, hasPathExcept := entry["path-except"]
		if hasPath == hasPathExcept {
			t.Errorf("entry %d must have exactly one of path and path-except", i)
		}
		entries[i] = entry
	}
	encode := func(v any) string {
		text, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(text)
	}
	config := func(enable []string, rules ...string) []byte {
		return []byte(`{"linters": {"default": "none", "enable": ` + encode(enable) +
			`, "exclusions": {"generated": "disable", "rules": [` + strings.Join(rules, ", ") + `]}}}`)
	}
	check := func(enable []string, rules ...string) []string {
		return ruleLintConfigKeepsArchitecture(config(enable, rules...), requiredArchitectureLinters, architectureExclusions)
	}
	enable := append(slices.Clone(requiredArchitectureLinters), "errcheck")
	wantViolations(t, check(enable, architectureExclusions...), 0)
	wantViolations(t, check(enable, architectureExclusions[1], architectureExclusions[0]), 0)

	// forbidigo is required in linters.enable, like depguard.
	wantViolations(t, check([]string{"depguard", "errcheck"}, architectureExclusions...), 1, "does not list forbidigo")
	wantViolations(t, check([]string{"forbidigo"}, architectureExclusions...), 1, "does not list depguard")

	// A third forbidigo entry, whatever it selects, is not on the list.
	for _, extra := range []string{
		`{"path": "^cmd/", "linters": ["forbidigo"]}`,
		`{"path": "_test\\.go$", "linters": ["forbidigo"], "text": "os.Exit"}`,
		`{"linters": ["forbidigo"], "source": "^\\s*os\\.Exit"}`,
		`{"path": "^internal/engine/", "linters": ["depguard"]}`,
		`{"path": "x", "linters": ["Forbidigo"]}`,
	} {
		wantViolations(t, check(enable, append(slices.Clone(architectureExclusions), extra)...), 1, "not an entry of architectureExclusions")
	}

	// A widened entry is no longer the entry on the list: another path, an extra
	// linter, an added text or source member, and a member that selects nothing
	// more but is not on the list.
	for i := range entries {
		for name, mutate := range map[string]func(map[string]any){
			"another path":        func(m map[string]any) { m["path"] = "^internal/engine/" },
			"another path-except": func(m map[string]any) { m["path-except"] = "^cmd/" },
			"an extra linter":     func(m map[string]any) { m["linters"] = []any{"forbidigo", "errcheck"} },
			"an added text":       func(m map[string]any) { m["text"] = "os.Exit" },
			"an added source":     func(m map[string]any) { m["source"] = "^\\s*//" },
			"no linters":          func(m map[string]any) { delete(m, "linters") },
		} {
			widened := maps.Clone(entries[i])
			mutate(widened)
			rules := slices.Clone(architectureExclusions)
			rules[i] = encode(widened)
			if got := check(enable, rules...); len(got) == 0 {
				t.Errorf("entry %d with %s: no violation", i, name)
			}
		}
	}
}

func TestRulePurity(t *testing.T) {
	bad := []struct{ name, src, want string }{
		{"internal/domain/a.go", "package domain\nimport \"os\"", `"os"`},
		{"internal/domain/a.go", "package domain\nimport \"os/exec\"", `"os/exec"`},
		{"internal/domain/a.go", "package domain\nimport \"os/signal\"", `"os/signal"`},
		{"internal/domain/a.go", "package domain\nimport \"os/user\"", `"os/user"`},
		{"internal/domain/a.go", "package domain\nimport \"syscall\"", `"syscall"`},
		{"internal/domain/a.go", "package domain\nimport \"io/fs\"", `"io/fs"`},
		{"internal/domain/a.go", "package domain\nimport \"io/ioutil\"", `"io/ioutil"`},
		{"internal/domain/a.go", "package domain\nimport \"path/filepath\"", `"path/filepath"`},
		{"internal/domain/a.go", "package domain\nimport \"net\"", `"net"`},
		{"internal/domain/a.go", "package domain\nimport \"net/http\"", `"net/http"`},
		{"internal/domain/a.go", "package domain\nimport \"net/http/httptest\"", `"net/http/httptest"`},
		{"internal/domain/a.go", "package domain\nimport \"math/rand\"", `"math/rand"`},
		{"internal/domain/a.go", "package domain\nimport \"math/rand/v2\"", `"math/rand/v2"`},
		{"internal/artifact/a.go", "package artifact\nimport \"crypto/rand\"", `"crypto/rand"`},
		{"internal/fsm/a.go", "package fsm\nimport \"log\"", `"log"`},
		{"internal/fsm/a.go", "package fsm\nimport \"log/slog\"", `"log/slog"`},
		{"internal/projection/a.go", "package projection\nimport \"flag\"", `"flag"`},
		{"internal/strictjson/a.go", "package strictjson\nimport \"unsafe\"", `"unsafe"`},
		{"internal/domain/sub/a.go", "package sub\nimport \"os\"", `"os"`},
		{"internal/domain/a.go", "package domain\nimport \"time\"\nfunc f() { _ = time.Now() }", "time.Now"},
		{"internal/domain/a.go", "package domain\nimport \"time\"\nfunc f(t time.Time) { _ = time.Since(t) }", "time.Since"},
		{"internal/domain/a.go", "package domain\nimport \"time\"\nfunc f(t time.Time) { _ = time.Until(t) }", "time.Until"},
		{"internal/domain/a.go", "package domain\nimport \"time\"\nfunc f() { time.Sleep(1) }", "time.Sleep"},
		{"internal/domain/a.go", "package domain\nimport \"time\"\nfunc f() { <-time.After(1) }", "time.After"},
		{"internal/domain/a.go", "package domain\nimport \"time\"\nfunc f() { time.AfterFunc(1, nil) }", "time.AfterFunc"},
		{"internal/domain/a.go", "package domain\nimport \"time\"\nfunc f() { _ = time.Tick(1) }", "time.Tick"},
		{"internal/domain/a.go", "package domain\nimport \"time\"\nfunc f() { _ = time.NewTicker(1) }", "time.NewTicker"},
		{"internal/domain/a.go", "package domain\nimport \"time\"\nfunc f() { _ = time.NewTimer(1) }", "time.NewTimer"},
		{"internal/domain/a.go", "package domain\nimport clock \"time\"\nfunc f() { _ = clock.Now() }", "time.Now"},
		{"internal/domain/a.go", "package domain\nimport \"time\"\nvar now = time.Now", "time.Now"},
		{"internal/domain/a.go", "package domain\nimport . \"time\"\nfunc f() { _ = Now() }", "dot import of time"},
	}
	for _, tt := range bad {
		wantViolations(t, rulePurity([]goFile{synth(t, tt.name, tt.src)}), 1, tt.want)
	}

	clean := []struct{ name, src string }{
		{"internal/domain/a.go", "package domain\nimport (\"time\"; \"fmt\"; \"regexp\"; \"io\"; \"crypto/sha256\"; \"path\")\nfunc f(t time.Time, d time.Duration) string { return fmt.Sprint(t.Add(d), time.Second, t.UTC(), time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)) }"},
		{"internal/domain/a.go", "package domain\nimport clock \"time\"\nfunc f() clock.Duration { return clock.Second }"},
		{"internal/domain/a.go", "package domain\nimport \"time\"\ntype T struct{ Now func() time.Time }\nfunc (t T) f() time.Time { return t.Now() }"},
		{"internal/domain/a.go", "package domain\nfunc f() { time := 1; _ = time }"},
		{"internal/engine/a.go", "package engine\nimport (\"os\"; \"time\"; \"math/rand/v2\")\nfunc f() { _ = time.Now(); _ = os.Args; _ = rand.IntN(3) }"},
		{"internal/domain/a_test.go", "package domain\nimport (\"os\"; \"time\"; \"math/rand/v2\")\nfunc f() { _ = time.Now(); _ = os.Args; _ = rand.IntN(3) }"},
		{"internal/domainx/a.go", "package domainx\nimport \"os\""},
	}
	for _, tt := range clean {
		wantViolations(t, rulePurity([]goFile{synth(t, tt.name, tt.src)}), 0)
	}
}

func TestRuleNoHostOptionLiterals(t *testing.T) {
	bad := []struct{ name, src, want string }{
		{"internal/engine/a.go", "package engine\nvar a = \"--print\"", `"--print"`},
		{"internal/engine/a.go", "package engine\nvar a = `--print`", "`--print`"},
		{"internal/agent/a.go", "package agent\nvar a = []string{\"-p\", \"--output-format\"}", `"--output-format"`},
		{"internal/agent/a.go", "package agent\nconst a = \"--x\"", `"--x"`},
		{"internal/agent/a.go", "package agent\nfunc f() string { return \"--Verbose=1\" }", `"--Verbose=1"`},
		{"internal/runtime/fake/a.go", "package fake\nvar a = \"--model\"", `"--model"`},
		{"internal/runtime/process/a.go", "package process\nvar a = \"--session-id\"", `"--session-id"`},
		{"internal/runtime/claudecodex/a.go", "package claudecodex\nvar a = \"--model\"", `"--model"`},
		{"internal/testutilx/a.go", "package testutilx\nvar a = \"--model\"", `"--model"`},
		{"internal/engine/a.go", "package engine\nvar a = \"\\x2d\\x2dmodel\"", `\x2d`}, // escapes are decoded
	}
	for _, tt := range bad {
		wantViolations(t, ruleNoHostOptionLiterals([]goFile{synth(t, tt.name, tt.src)}), 1, tt.want, tt.name, "R-RUN-01")
	}

	// Two literals in one file are two violations.
	wantViolations(t, ruleNoHostOptionLiterals([]goFile{synth(t, "internal/engine/a.go",
		"package engine\nvar a, b = \"--one\", \"--two\"")}), 2, "--one")

	clean := []struct{ name, src string }{
		{"internal/engine/a_test.go", "package engine\nvar a = \"--print\""},
		{"internal/agent/a_test.go", "package agent\nvar a = `--print`"},
		{"internal/runtime/claudecode/a.go", "package claudecode\nvar a = \"--output-format\""},
		{"internal/runtime/claudecode/args/a.go", "package args\nvar a = \"--output-format\""},
		{"internal/testutil/claudestub/a.go", "package claudestub\nvar a = \"--output-format\""},
		{"internal/testutil/gitrepo/a.go", "package gitrepo\nvar a = \"--no-verify\""},
		{"cmd/bellona/main.go", "package main\nvar a = \"--version\""},
		{"internal/engine/a.go", "package engine\nvar a = []string{\"-p\", \"-\", \"--\", \"---x\", \"--1\", \"-x\", \"x--y\", \" --x\", \"use --flag\", \"\"}"},
		{"internal/engine/a.go", "package engine\nimport \"strings\"\nfunc f(arg string) bool { return strings.HasPrefix(arg, \"--\") }"},
		{"internal/engine/a.go", "package engine\ntype T struct {\n\tA string `json:\"a\"`\n}"},
	}
	for _, tt := range clean {
		wantViolations(t, ruleNoHostOptionLiterals([]goFile{synth(t, tt.name, tt.src)}), 0)
	}
}

func TestRuleRuntimeWritesNoFiles(t *testing.T) {
	for _, fn := range fileWritingOSFuncs {
		for _, name := range []string{
			"internal/runtime/claudecode/a.go", "internal/runtime/process/a.go", "internal/runtime/fake/a.go",
			"internal/runtime/a.go", "internal/agent/a.go", "internal/agent/sub/a.go",
		} {
			src := "package p\nimport \"os\"\nfunc f() { os." + fn + "() }"
			wantViolations(t, ruleRuntimeWritesNoFiles([]goFile{synth(t, name, src)}), 1, "os."+fn, name, "R-WS-08")
		}
	}

	// A renamed import is resolved, a dot import is reported, and a function
	// value counts as a reference.
	bad := []struct{ name, src, want string }{
		{"internal/runtime/claudecode/a.go", "package p\nimport o \"os\"\nfunc f() { o.WriteFile(\"x\", nil, 0) }", "os.WriteFile"},
		{"internal/runtime/claudecode/a.go", "package p\nimport . \"os\"", "dot import of os"},
		{"internal/agent/a.go", "package p\nimport \"os\"\nvar write = os.Rename", "os.Rename"},
		{"internal/runtime/process/a.go", "package p\nimport \"os\"\nfunc f() { _ = os.OpenFile(\"x\", os.O_RDONLY, 0) }", "os.OpenFile"},
	}
	for _, tt := range bad {
		wantViolations(t, ruleRuntimeWritesNoFiles([]goFile{synth(t, tt.name, tt.src)}), 1, tt.want)
	}

	// Two references in one file are two violations.
	wantViolations(t, ruleRuntimeWritesNoFiles([]goFile{synth(t, "internal/runtime/claudecode/a.go",
		"package p\nimport \"os\"\nfunc f() { os.Create(\"x\"); os.Mkdir(\"y\", 0) }")}), 2, "os.Create", "os.Mkdir")

	clean := []struct{ name, src string }{
		// What an adapter may do with os: read, look, signal, pipe.
		{"internal/runtime/process/a.go", "package p\nimport \"os\"\nfunc f() { os.Open(\"x\"); os.ReadFile(\"x\"); os.ReadDir(\"x\"); os.Stat(\"x\"); os.Pipe(); os.Getenv(\"X\"); os.Executable(); _ = os.O_RDONLY }"},
		// A method of another type with the same name is not os.
		{"internal/runtime/fake/a.go", "package p\ntype w struct{}\nfunc (w) Create(string) error { return nil }\nfunc f(x w) { x.Create(\"p\") }"},
		{"internal/agent/a.go", "package p\nfunc f() { os := 1; _ = os }"},
		// Test files, and packages outside the adapter trees, may write.
		{"internal/runtime/claudecode/a_test.go", "package p\nimport \"os\"\nfunc f() { os.WriteFile(\"x\", nil, 0); os.MkdirAll(\"d\", 0) }"},
		{"internal/runtime/fake/a_test.go", "package p\nimport \"os\"\nfunc f() { os.Create(\"x\") }"},
		{"internal/engine/a.go", "package p\nimport \"os\"\nfunc f() { os.WriteFile(\"x\", nil, 0); os.Rename(\"a\", \"b\") }"},
		{"internal/testutil/gitrepo/a.go", "package p\nimport \"os\"\nfunc f() { os.WriteFile(\"x\", nil, 0) }"},
		{"internal/runtimex/a.go", "package p\nimport \"os\"\nfunc f() { os.Create(\"x\") }"},
		{"internal/agentx/a.go", "package p\nimport \"os\"\nfunc f() { os.Create(\"x\") }"},
		{"cmd/bellona/main.go", "package main\nimport \"os\"\nfunc main() { os.WriteFile(\"x\", nil, 0) }"},
	}
	for _, tt := range clean {
		wantViolations(t, ruleRuntimeWritesNoFiles([]goFile{synth(t, tt.name, tt.src)}), 0)
	}
}

func TestRuleNoDeletion(t *testing.T) {
	bad := []struct{ name, src, want string }{
		{"internal/domain/a.go", "package domain\nimport \"os\"\nfunc f() { os.Remove(\"x\") }", "named Remove"},
		{"internal/domain/a.go", "package domain\nimport \"os\"\nfunc f() { os.RemoveAll(\"x\") }", "named RemoveAll"},
		{"internal/domain/a.go", "package domain\nimport \"os\"\nfunc f() { os.Truncate(\"x\", 0) }", "named Truncate"},
		{"internal/domain/a.go", "package domain\nimport \"syscall\"\nfunc f() { syscall.Unlink(\"x\") }", "named Unlink"},
		{"internal/domain/a.go", "package domain\nimport \"syscall\"\nfunc f() { syscall.Unlinkat(0, \"x\") }", "named Unlinkat"},
		{"internal/domain/a.go", "package domain\nimport \"syscall\"\nfunc f() { syscall.Rmdir(\"x\") }", "named Rmdir"},
		{"internal/domain/a.go", "package domain\nimport \"syscall\"\nfunc f() { syscall.Ftruncate(0, 0) }", "named Ftruncate"},
		{"internal/domain/a.go", "package domain\nimport s \"syscall\"\nfunc f() { s.Unlink(\"x\") }", "named Unlink"},
		{"cmd/bellona/main.go", "package main\nimport \"syscall\"\nfunc main() { syscall.Rmdir(\"x\") }", "named Rmdir"},
		{"cmd/bellona/main.go", "package main\nimport \"syscall\"\nfunc main() { syscall.Ftruncate(0, 0) }", "named Ftruncate"},
		{"internal/workspace/a.go", "package workspace\nfunc f(x interface{ Unlinkat(int, string) error }) { x.Unlinkat(0, \"p\") }", "named Unlinkat"},
		{"internal/engine/a.go", "package engine\nimport \"syscall\"\nfunc f() { syscall.Ftruncate(0, 0) }", "named Ftruncate"},
		{"internal/engine/a.go", "package engine\nimport \"syscall\"\nfunc f() { syscall.Unlink(\"x\") }", "named Unlink"},
		{"internal/storage/store.go", "package storage\nfunc f(file interface{ Ftruncate(int, int64) error }) { file.Ftruncate(0, 0) }", "named Ftruncate"},
		{"internal/storage/artifacts.go", "package storage\nimport \"syscall\"\nfunc f() { syscall.Unlinkat(0, \"x\") }", "named Unlinkat"},
		{"internal/storage/journal.go", "package storage\nimport \"syscall\"\nfunc f() { syscall.Unlink(\"x\") }", "named Unlink"},
		{"internal/storage/journal.go", "package storage\nimport \"syscall\"\nfunc f() { syscall.Rmdir(\"x\") }", "named Rmdir"},
		{"cmd/bellona/main.go", "package main\nimport \"os\"\nfunc main() { os.RemoveAll(\"x\") }", "named RemoveAll"},
		{"internal/workspace/a.go", "package workspace\ntype fsys interface{ Remove(string) error }\nfunc f(x fsys) { x.Remove(\"p\") }", "named Remove"},
		{"internal/workspace/a.go", "package workspace\nfunc f(x interface{ RemoveAll(string) error }) { x.RemoveAll(\"p\") }", "named RemoveAll"},
		{"internal/engine/a.go", "package engine\nfunc f(file interface{ Truncate(int64) error }) { file.Truncate(0) }", "named Truncate"},
		{"internal/storage/store.go", "package storage\nfunc f(file interface{ Truncate(int64) error }) { file.Truncate(0) }", "named Truncate"},
		{"internal/storage/journal.go", "package storage\nimport \"os\"\nfunc f() { os.Truncate(\"x\", 0) }", "os.Truncate"},
		{"internal/storage/store.go", "package storage\nimport \"os\"\nfunc f() { os.Create(\"x\") }", "named Create"},
		{"internal/storage/store.go", "package storage\nimport \"os\"\nfunc f() { os.WriteFile(\"x\", nil, 0) }", "named WriteFile"},
		{"internal/storage/store.go", "package storage\nimport \"os\"\nfunc f() { os.OpenFile(\"x\", os.O_WRONLY|os.O_TRUNC, 0) }", "os.O_TRUNC"},
		{"internal/storage/store.go", "package storage\nimport \"syscall\"\nfunc f() int { return syscall.O_TRUNC }", "syscall.O_TRUNC"},
		{"internal/storage/store.go", "package storage\nimport \"os\"\ntype w interface{ Create(string) error }\nfunc f(x w) { x.Create(\"p\") }", "named Create"},
		{"internal/engine/a.go", "package engine\nimport \"os\"\nfunc f() { os.WriteFile(\"x\", nil, 0) }", "named WriteFile"},
		{"internal/engine/a.go", "package engine\nimport \"os\"\nfunc f() { os.Create(\"x\") }", "named Create"},
		{"internal/engine/a.go", "package engine\nimport \"os\"\nvar _ = os.O_TRUNC", "os.O_TRUNC"},
		{"internal/engine/a.go", "package engine\nimport \"syscall\"\nvar _ = syscall.O_TRUNC", "syscall.O_TRUNC"},
		{"internal/engine/a.go", "package engine\nimport s \"syscall\"\nvar _ = s.O_TRUNC", "syscall.O_TRUNC"},
		{"internal/domain/a.go", "package domain\nimport . \"os\"", "dot import of os"},
		{"cmd/bellona/main.go", "package main\nimport . \"syscall\"", "dot import of syscall"},
	}
	for _, tt := range bad {
		wantViolations(t, ruleNoDeletion([]goFile{synth(t, tt.name, tt.src)}), 1, tt.want)
	}

	clean := []struct{ name, src string }{
		// The journal may call a Truncate method on the file it holds, and
		// Ftruncate where Truncate is allowed.
		{"internal/storage/journal.go", "package storage\nfunc f(file interface{ Truncate(int64) error }) { file.Truncate(0) }"},
		{"internal/storage/journal.go", "package storage\nimport \"syscall\"\nfunc f() { syscall.Ftruncate(0, 0) }"},
		// Atomic writes use temporary files and renames.
		{"internal/storage/store.go", "package storage\nimport \"os\"\nfunc f() { os.CreateTemp(\"\", \"x\"); os.Rename(\"a\", \"b\"); os.OpenFile(\"x\", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600); os.Mkdir(\"d\", 0o700) }"},
		// Only storage and engine are restricted in how they create files.
		{"internal/testutil/gitrepo/a.go", "package gitrepo\nimport \"os\"\nfunc f() { os.WriteFile(\"x\", nil, 0o644); os.Create(\"y\"); _ = os.O_TRUNC }"},
		{"internal/config/a.go", "package config\nimport \"os\"\nfunc f() { os.WriteFile(\"x\", nil, 0o644) }"},
		{"cmd/bellona/main.go", "package main\nimport \"os\"\nfunc main() { os.WriteFile(\"x\", nil, 0o644) }"},
		// Test files and code outside internal/ and cmd/ may delete.
		{"internal/storage/store_test.go", "package storage\nimport \"os\"\nfunc f() { os.RemoveAll(\"x\"); os.Create(\"y\"); os.Truncate(\"z\", 0) }"},
		{"internal/storage/store_test.go", "package storage\nimport \"syscall\"\nfunc f() { syscall.Unlink(\"x\"); syscall.Unlinkat(0, \"x\"); syscall.Rmdir(\"x\"); syscall.Ftruncate(0, 0) }"},
		{"tools/gen/gen.go", "package main\nimport \"os\"\nfunc main() { os.RemoveAll(\"x\") }"},
		{"tools/gen/gen.go", "package main\nimport \"syscall\"\nfunc main() { syscall.Unlink(\"x\"); syscall.Rmdir(\"y\"); syscall.Ftruncate(0, 0) }"},
		{"internal/domain/a.go", "package domain\nimport \"strings\"\nfunc f() string { return strings.TrimSpace(\"x\") }"},
	}
	for _, tt := range clean {
		wantViolations(t, ruleNoDeletion([]goFile{synth(t, tt.name, tt.src)}), 0)
	}
}

func TestRuleEnglishComments(t *testing.T) {
	// The sources hold the non-Latin text in string literals of this file only.
	bad := []struct{ name, src, want string }{
		{"internal/a/a.go", "package p\n// 日本語のコメント\nvar a = 1", "a.go:2"},
		{"internal/a/a.go", "package p\n// \u65e5\u672c\u8a9e\nvar a = 1", "'\u65e5'"},
		{"internal/a/a.go", "package p\nvar a = 1 // правило", "'п'"},
		{"internal/a/a_test.go", "package p\n/* 규칙 */\nvar a = 1", "a_test.go:2"},
		{"internal/a/a.go", "package p\n// the angle θ is in radians\nvar a = 1", "'θ'"},
		{"internal/a/a.go", "package p\n// it takes 5 \u00b5s\nvar a = 1", "'\u00b5'"},
		{"internal/a/a.go", "package p\n// مرحبا\nvar a = 1", "Latin script"},
		{"internal/a/a.go", "package p\n// SPEC §12 and the rule (规则) hold\nvar a = 1", "'规'"},
		{"cmd/bellona/main.go", "// Package main は入口です。\npackage main", "main.go:1"},
		{"tools/gen/gen.go", "package main\nfunc f() {\n\t// 開始\n}", "gen.go:3"},
		{"a.go", "package p\n/* the first line\n   is English, the second is 日本語 */\nvar a = 1", "a.go:2"},
		// Letters of one comment are one violation.
		{"internal/a/a.go", "package p\n// 日本語 русский 한국어\nvar a = 1", "Latin script"},
	}
	for _, tt := range bad {
		wantViolations(t, ruleEnglishComments([]goFile{synth(t, tt.name, tt.src)}), 1, tt.want)
	}
	// Two comments are two violations, also when they are adjacent lines.
	wantViolations(t, ruleEnglishComments([]goFile{synth(t, "internal/a/a.go", "package p\n// 一\n// 二\nvar a = 1 // 三")}), 3)

	clean := []struct{ name, src string }{
		{"internal/a/a.go", "package p\n// SPEC \u00a712: caf\u00e9, na\u00efve, fa\u00e7ade, \u0141\u00f3d\u017a, stra\u00dfe, \u00f8re, 64 MiB, \u2264 3\nvar a = 1"},
		{"internal/a/a.go", "package p\n// An arrow \u2192, a dash \u2014, \u201cquotes\u201d, a bullet \u2022 and a check \u2713 are no letters.\nvar a = 1"},
		{"internal/a/a_test.go", "package p\n/* digits 0123456789 and a combining accent e\u0301 */\nvar a = 1"},
		// A string literal is not a comment, in a test file or not.
		{"internal/a/a.go", "package p\nvar a = \"日本語\" // plain English"},
		{"internal/a/a_test.go", "package p\nvar a = \"русский\"\nvar b = `한국어`"},
		{"internal/a/a.go", "package p\nvar a = 1"},
	}
	for _, tt := range clean {
		wantViolations(t, ruleEnglishComments([]goFile{synth(t, tt.name, tt.src)}), 0)
	}
}

func TestRuleAdapterSearchesNoPath(t *testing.T) {
	bad := []struct{ name, src, want string }{
		{"internal/runtime/claudecode/a.go", "package p\nimport \"os/exec\"\nfunc f() { exec.LookPath(\"claude\") }", "os/exec.LookPath"},
		{"internal/runtime/claudecode/a.go", "package p\nimport x \"os/exec\"\nvar look = x.LookPath", "os/exec.LookPath"},
		{"internal/runtime/claudecode/a.go", "package p\nimport . \"os/exec\"", "dot import of os/exec"},
		{"internal/runtime/claudecode/sub/a.go", "package p\nimport \"os/exec\"\nfunc f() { _, _ = exec.LookPath(\"claude\") }", "never searches PATH"},
	}
	for _, tt := range bad {
		wantViolations(t, ruleAdapterSearchesNoPath([]goFile{synth(t, tt.name, tt.src)}), 1, tt.want)
	}
	// Two references are two violations.
	wantViolations(t, ruleAdapterSearchesNoPath([]goFile{synth(t, "internal/runtime/claudecode/a.go",
		"package p\nimport \"os/exec\"\nfunc f() { exec.LookPath(\"a\"); exec.LookPath(\"b\") }")}), 2)

	clean := []struct{ name, src string }{
		{"internal/runtime/claudecode/a_test.go", "package p\nimport \"os/exec\"\nfunc f() { exec.LookPath(\"claude\") }"},
		{"internal/testutil/gitrepo/a.go", "package p\nimport \"os/exec\"\nfunc f() { exec.LookPath(\"git\") }"},
		{"internal/runtime/claudecodex/a.go", "package p\nimport \"os/exec\"\nfunc f() { exec.LookPath(\"claude\") }"},
		{"internal/runtime/process/a.go", "package p\nimport \"os/exec\"\nfunc f() { exec.LookPath(\"x\") }"},
		{"internal/engine/a.go", "package p\nimport \"os/exec\"\nfunc f() { exec.LookPath(\"x\") }"},
		{"cmd/bellona/main.go", "package main\nimport \"os/exec\"\nfunc main() { exec.LookPath(\"claude\") }"},
		// A comment may mention it, and the adapter may run a command by path.
		{"internal/runtime/claudecode/a.go", "package p\n// A caller that wants PATH resolves it with exec.LookPath first.\nvar a = 1"},
		{"internal/runtime/claudecode/a.go", "package p\nimport \"os/exec\"\nfunc f() { _ = exec.Command(\"/usr/bin/claude\") }"},
		// A method of another type with the same name is not exec.
		{"internal/runtime/claudecode/a.go", "package p\ntype t struct{}\nfunc (t) LookPath(string) {}\nfunc f(x t) { x.LookPath(\"p\") }"},
		{"internal/runtime/claudecode/a.go", "package p\nfunc f() { exec := 1; _ = exec }"},
	}
	for _, tt := range clean {
		wantViolations(t, ruleAdapterSearchesNoPath([]goFile{synth(t, tt.name, tt.src)}), 0)
	}
}

func TestRuleNoLintBypass(t *testing.T) {
	for _, src := range []string{
		"package p\nimport _ \"encoding/json\" //nolint:depguard // because",
		"package p\nvar a = 1 //nolint:forbidigo // because",
		"package p\nvar a = 1 //nolint:errcheck,depguard // because",
		"package p\nvar a = 1 //nolint:all // because",
		"package p\nvar a = 1 //nolint // because",
		"package p\nvar a = 1 // nolint:depguard // because",
		// golangci-lint ignores the case of a linter name, the space around it
		// and extra slashes before the directive, so each of these silences
		// depguard with no other finding.
		"package p\nvar a = 1 //nolint:Depguard // because",
		"package p\nvar a = 1 //nolint:DEPGUARD // because",
		"package p\nvar a = 1 //nolint:ALL // because",
		"package p\nvar a = 1 //nolint:errcheck, depguard // because",
		"package p\nvar a = 1 //nolint: depguard // because",
		"package p\nvar a = 1 ///nolint:depguard // because",
		"package p\nvar a = 1 // //nolint:depguard // because",
		"//nolint:errcheck, DepGuard // because\npackage p",
		// A name that starts with all counts as all.
		"package p\nvar a = 1 //nolint:allx // because",
		"package p\nvar a = 1 //nolint:all because",
		// The rule is deliberately stricter than golangci-lint 2.15.0, which
		// keeps depguard active for each of these: a later version could read
		// them as a directive for depguard.
		"package p\nvar a = 1 //nolint:depguard because",
		"package p\nvar a = 1 //nolint:errcheck,depguard because",
		"package p\nvar a = 1 //nolint:depguardx // because",
		"package p\nvar a = 1 //nolint:forbidigo-x // because",
		"package p\nvar a = 1 //NOLINT:depguard // because",
		"package p\nvar a = 1 //Nolint:forbidigo // because",
		"package p\nvar a = 1 //nolint: // because",
		"package p\nvar a = 1 //nolint:ALLx // because",
	} {
		wantViolations(t, ruleNoLintBypass([]goFile{synth(t, "internal/a/a_test.go", src)}), 1, "architecture rule")
	}
	for _, src := range []string{
		"package p\nvar a = 1 //nolint:errcheck // because",
		"package p\nvar a = 1 //nolint:gosec,errcheck // because",
		"package p\nvar a = 1 //nolint:gosec, errcheck // because",
		"package p\nvar a = 1 //nolint:errcheck // because depguard is not meant here",
		"package p\n// The rule mentions nolint:depguard in prose only.\nvar a = 1",
		// A block comment is no directive, and a directive starts its comment.
		"package p\nvar a = 1 /* nolint:depguard */",
		"package p\nvar a = 1 // because //nolint:depguard",
		"package p\nvar a = 1 //nolintx:depguard",
	} {
		wantViolations(t, ruleNoLintBypass([]goFile{synth(t, "internal/a/a.go", src)}), 0)
	}
}

// ---------------------------------------------------------------------------
// Unit tests of the loader and of the matrix on the real configuration
// ---------------------------------------------------------------------------

func TestModulePath(t *testing.T) {
	for in, want := range map[string]string{
		"module example.com/m\n\ngo 1.27.3\n":        "example.com/m",
		"// c\nmodule   example.com/m // trailing\n": "example.com/m",
		"module \"example.com/quoted\"\ngo 1.27.3\n": "example.com/quoted",
		"go 1.27.3\nmodule github.com/shutx-net/b\n": "github.com/shutx-net/b",
	} {
		if got, err := modulePath(in); err != nil || got != want {
			t.Errorf("modulePath(%q) = %q, %v, want %q", in, got, err, want)
		}
	}
	if _, err := modulePath("go 1.27.3\n"); err == nil {
		t.Error("modulePath accepted a go.mod without a module directive")
	}
}

func TestLocalName(t *testing.T) {
	for in, want := range map[string]string{
		`import "fmt"`:                      "fmt",
		`import "log/slog"`:                 "slog",
		`import "math/rand/v2"`:             "rand",
		`import "encoding/json/v2"`:         "json",
		`import "os/exec"`:                  "exec",
		`import t "time"`:                   "t",
		`import . "time"`:                   ".",
		`import _ "embed"`:                  "_",
		`import "example.com/m/internal/v"`: "v",
	} {
		f := synth(t, "x.go", "package p\n"+in)
		if got := localName(f.File.Imports[0]); got != want {
			t.Errorf("localName(%s) = %q, want %q", in, got, want)
		}
	}
}

func TestLoadModule(t *testing.T) {
	root := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.com/m\n")
	write("main.go", "package main\n")
	write("internal/a/a.go", "package a\nimport \"os\"\n")
	write("internal/a/a_test.go", "package a\n")
	write("internal/a/notes.txt", "not go")
	// Everything below must be skipped; the files do not even parse.
	write("testdata/x.go", "not go at all")
	write("internal/a/testdata/x.go", "not go at all")
	write(".hidden/x.go", "not go at all")
	write("_ignored/x.go", "not go at all")
	write(".git/x.go", "not go at all")
	write("nested/go.mod", "module example.com/nested\n")
	write("nested/n.go", "not go at all")

	files, err := loadModule(root)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range files {
		got = append(got, fmt.Sprintf("%s dir=%q test=%v", f.Name, f.Dir, f.Test))
	}
	want := []string{
		`internal/a/a.go dir="internal/a" test=false`,
		`internal/a/a_test.go dir="internal/a" test=true`,
		`main.go dir="" test=false`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("loaded files = %q, want %q", got, want)
	}

	write("internal/a/broken.go", "package a\nfunc {")
	if _, err := loadModule(root); err == nil {
		t.Error("loadModule accepted a file with a syntax error")
	}
}

// realMatrix decodes the dependency matrix of the module's lint configuration.
func realMatrix(t *testing.T) map[string][]string {
	t.Helper()
	root, err := moduleRoot()
	if err != nil {
		t.Fatal(err)
	}
	goMod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	modPath, err := modulePath(string(goMod))
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(root, lintConfigFile))
	if err != nil {
		t.Fatal(err)
	}
	matrix, shape := matrixFromLintConfig(data, modPath)
	if len(matrix) == 0 || len(shape) > 0 {
		t.Fatalf("no usable matrix in %s: %v", lintConfigFile, shape)
	}
	return matrix
}

func TestMatrixIsConsistent(t *testing.T) {
	matrix := realMatrix(t)
	for pkg, deps := range matrix {
		if !slices.Contains(managedTrees, strings.SplitN(pkg, "/", 2)[0]) {
			t.Errorf("%s is outside the managed trees %v", pkg, managedTrees)
		}
		for _, dep := range deps {
			if _, ok := matrix[dep]; !ok {
				t.Errorf("%s allows %s, which is not in the matrix", pkg, dep)
			}
			if dep == pkg {
				t.Errorf("%s allows itself", pkg)
			}
		}
	}
	// The matrix has no import cycle.
	const (
		visiting = 1
		done     = 2
	)
	state := make(map[string]int)
	var visit func(pkg string, trail []string)
	visit = func(pkg string, trail []string) {
		switch state[pkg] {
		case visiting:
			t.Errorf("dependency cycle: %s -> %s", strings.Join(trail, " -> "), pkg)
			return
		case done:
			return
		}
		state[pkg] = visiting
		for _, dep := range matrix[pkg] {
			visit(dep, append(trail, pkg))
		}
		state[pkg] = done
	}
	for pkg := range matrix {
		visit(pkg, nil)
	}
}

func TestMatrixLetsOnlyTheEngineImportStorage(t *testing.T) {
	matrix := realMatrix(t)
	for pkg, deps := range matrix {
		if pkg != "internal/engine" && slices.Contains(deps, "internal/storage") {
			t.Errorf("%s may import internal/storage; only internal/engine may (R-FSM-03)", pkg)
		}
	}
	if !slices.Contains(matrix["internal/engine"], "internal/storage") {
		t.Error("the engine must be able to import internal/storage")
	}
}

func TestPurePackagesAreInTheMatrix(t *testing.T) {
	matrix := realMatrix(t)
	for _, pkg := range purePackages {
		if _, ok := matrix[pkg]; !ok {
			t.Errorf("pure package %s is not in the matrix", pkg)
		}
		// A pure package depends only on other pure packages.
		for _, dep := range matrix[pkg] {
			if !slices.Contains(purePackages, dep) {
				t.Errorf("pure package %s depends on %s, which is not pure", pkg, dep)
			}
		}
	}
}
