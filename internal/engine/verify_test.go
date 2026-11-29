package engine

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/shutx-net/bellona/internal/artifact"
	"github.com/shutx-net/bellona/internal/config"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/runtime/fake"
	"github.com/shutx-net/bellona/internal/storage"
	"github.com/shutx-net/bellona/internal/strictjson"
	"github.com/shutx-net/bellona/internal/testutil/gitrepo"
	"github.com/shutx-net/bellona/internal/workspace"
)

// Candidate verification (SPEC §9, §10.2 steps 2 and 4, §14.1; R-INT-03, R-ART-06,
// R-ART-07, R-VER-01, R-VER-03, R-VER-07, R-ERR-06, R-ROLE-02; T-06, T-09): the change set
// of the worktree of a Phase in Verifying is checked against the change scope and the
// protected paths before anything is staged, a clean change set is snapshotted as a
// candidate commit on a Bellona ref, and the mandatory checks run on that candidate with
// evidence bound to it. The unit tests come first, then the tests of the pipeline.

// ---------------------------------------------------------------------------
// Unit tests: mandatoryChecks, scopeReport, the encoding, the detail and the gate
// ---------------------------------------------------------------------------

func TestMandatoryChecks(t *testing.T) {
	policy := func(required ...string) config.Config {
		return config.Config{Verification: config.Verification{RequiredChecks: required}}
	}
	for _, c := range []struct {
		name     string
		required []string
		refs     []string
		want     []string
	}{
		{"the required checks come first, then the references of the Phase", []string{"unit-tests", "build"}, []string{"lint", "deps"}, []string{"unit-tests", "build", "lint", "deps"}},
		{"a reference that is required already is not listed again", []string{"unit-tests"}, []string{"lint", "unit-tests"}, []string{"unit-tests", "lint"}},
		{"a name is listed once, at its first place", []string{"a", "b", "a"}, []string{"b", "c", "c"}, []string{"a", "b", "c"}},
		{"no required check", nil, []string{"lint"}, []string{"lint"}},
		{"no reference", []string{"unit-tests"}, nil, []string{"unit-tests"}},
		{"nothing at all", nil, nil, []string{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := mandatoryChecks(policy(c.required...), artifact.PlanPhase{VerificationRefs: c.refs})
			if !slices.Equal(got, c.want) || got == nil {
				t.Errorf("mandatoryChecks = %#v, want %#v", got, c.want)
			}
		})
	}
}

// sha returns a commit ID of 40 copies of the digit.
func sha(digit string) string { return strings.Repeat(digit, 40) }

// reportPhase is the Phase of the unit tests of scopeReport: the change scope
// src/**, tests/** and docs/*.md, and three steps that name test files.
func reportPhase() artifact.PlanPhase {
	return artifact.PlanPhase{
		ID:          "phase-01",
		ChangeScope: []string{"src/**", "tests/**", "docs/*.md"},
		Steps: []artifact.PlanStep{
			{File: "tests/a_test.go", Action: artifact.StepModify, Detail: "change it"},
			{File: "tests/gone_test.go", Action: artifact.StepDelete, Detail: "remove it"},
			{File: "tests/new_test.go", Action: artifact.StepCreate, Detail: "add it"},
		},
	}
}

func parsed(t testing.TB, patterns ...string) []domain.ScopePattern {
	t.Helper()
	ps, err := domain.ParseScopePatterns(patterns)
	if err != nil {
		t.Fatal(err)
	}
	return ps
}

func change(status workspace.Status, path string) workspace.Change {
	return workspace.Change{Path: path, Status: status}
}

// R-ART-06, R-ART-07, R-VER-07: every rule of the scope report. The change scope is
// matched with the Bellona grammar; a protected file that existed and changed is a
// violation unless a step of the Phase names that exact file with the matching action;
// an added file is never protected; the reported files are only compared.
func TestScopeReportRules(t *testing.T) {
	protected := parsed(t, "tests/**", "go.mod")
	for _, c := range []struct {
		name       string
		changes    []workspace.Change
		reported   []string
		notDescend bool
		// the expected lists, and whether the report is a violation
		outOfScope, protected, unreported, reportedUnchanged []string
		violation                                            bool
	}{
		{name: "a change in scope that was reported is clean",
			changes:  []workspace.Change{change(workspace.Added, "src/x.go")},
			reported: []string{"src/x.go"}},
		{name: "a path that no pattern matches is out of scope, whatever the status",
			changes:    []workspace.Change{change(workspace.Added, "other/x.txt"), change(workspace.Modified, "src/y.go"), change(workspace.Deleted, "src/z.go")},
			reported:   []string{"other/x.txt", "src/y.go", "src/z.go"},
			outOfScope: []string{"other/x.txt"}, violation: true},
		{name: "a single star stays within one segment",
			changes:  []workspace.Change{change(workspace.Added, "docs/a.md"), change(workspace.Added, "docs/deep/b.md")},
			reported: []string{"docs/a.md", "docs/deep/b.md"}, outOfScope: []string{"docs/deep/b.md"}, violation: true},
		{name: "a protected file that is modified without a step is protected",
			changes:  []workspace.Change{change(workspace.Modified, "tests/b_test.go")},
			reported: []string{"tests/b_test.go"}, protected: []string{"tests/b_test.go"}, violation: true},
		{name: "a protected file that is modified with a modify step is allowed",
			changes:  []workspace.Change{change(workspace.Modified, "tests/a_test.go")},
			reported: []string{"tests/a_test.go"}},
		{name: "a type change is a change that a modify step allows",
			changes:  []workspace.Change{change(workspace.TypeChanged, "tests/a_test.go"), change(workspace.TypeChanged, "tests/b_test.go")},
			reported: []string{"tests/a_test.go", "tests/b_test.go"}, protected: []string{"tests/b_test.go"}, violation: true},
		{name: "a deleted protected file needs a delete step",
			changes:  []workspace.Change{change(workspace.Deleted, "tests/b_test.go"), change(workspace.Deleted, "tests/gone_test.go")},
			reported: []string{"tests/b_test.go", "tests/gone_test.go"}, protected: []string{"tests/b_test.go"}, violation: true},
		{name: "a modify step does not allow a deletion, and a delete step does not allow a modification",
			changes:  []workspace.Change{change(workspace.Deleted, "tests/a_test.go"), change(workspace.Modified, "tests/gone_test.go")},
			reported: []string{"tests/a_test.go", "tests/gone_test.go"}, protected: []string{"tests/a_test.go", "tests/gone_test.go"}, violation: true},
		{name: "a create step does not allow the change of an existing file",
			changes:  []workspace.Change{change(workspace.Modified, "tests/new_test.go")},
			reported: []string{"tests/new_test.go"}, protected: []string{"tests/new_test.go"}, violation: true},
		{name: "a step names the exact file, not a directory or a look-alike",
			changes:  []workspace.Change{change(workspace.Modified, "tests/a_test.go.orig"), change(workspace.Modified, "tests/sub/a_test.go")},
			reported: []string{"tests/a_test.go.orig", "tests/sub/a_test.go"}, protected: []string{"tests/a_test.go.orig", "tests/sub/a_test.go"}, violation: true},
		{name: "an added file is never protected, with a step or without",
			changes:  []workspace.Change{change(workspace.Added, "tests/new_test.go"), change(workspace.Added, "tests/other_test.go")},
			reported: []string{"tests/new_test.go", "tests/other_test.go"}},
		{name: "a protected file outside the change scope is both",
			changes:  []workspace.Change{change(workspace.Modified, "go.mod")},
			reported: []string{"go.mod"}, outOfScope: []string{"go.mod"}, protected: []string{"go.mod"}, violation: true},
		{name: "unreported and reported-unchanged paths are recorded and are no violation",
			changes:    []workspace.Change{change(workspace.Added, "src/a.go"), change(workspace.Modified, "src/b.go")},
			reported:   []string{"src/b.go", "src/c.go", "docs/d.md"},
			unreported: []string{"src/a.go"}, reportedUnchanged: []string{"docs/d.md", "src/c.go"}},
		{name: "nothing changed and nothing reported is clean",
			changes: nil, reported: nil},
		{name: "a HEAD that left the lineage of the base is a violation without any bad path",
			changes:  []workspace.Change{change(workspace.Added, "src/x.go")},
			reported: []string{"src/x.go"}, notDescend: true, violation: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			cs := workspace.ChangeSet{Base: sha("a"), Head: sha("a"), Descends: !c.notDescend, Changes: c.changes, Tree: sha("b")}
			rep, unrecorded := scopeReport(cs, reportPhase(), protected, c.reported, reportIDs{attempt: "attempt-aaaaaaaaaaaaaa01", revision: 1})
			if err := rep.Validate(); err != nil {
				t.Fatalf("the report does not validate: %v", err)
			}
			want := func(s []string) []string { return append([]string{}, s...) }
			for _, l := range []struct {
				name      string
				got, want []string
			}{
				{"outOfScope", rep.OutOfScope, want(c.outOfScope)}, {"protected", rep.Protected, want(c.protected)},
				{"unreported", rep.Unreported, want(c.unreported)}, {"reportedUnchanged", rep.ReportedUnchanged, want(c.reportedUnchanged)},
			} {
				if !slices.Equal(l.got, l.want) || l.got == nil {
					t.Errorf("%s = %#v, want %#v", l.name, l.got, l.want)
				}
			}
			if rep.Violation() != c.violation {
				t.Errorf("Violation() = %v, want %v", rep.Violation(), c.violation)
			}
			if len(unrecorded) != 0 || rep.Truncated {
				t.Errorf("unrecorded %v, truncated %v, want neither", unrecorded, rep.Truncated)
			}
			if rep.HeadDescendsFromBase == c.notDescend || len(rep.Changes) != len(c.changes) {
				t.Errorf("descends %v with %d changes, want %v and %d", rep.HeadDescendsFromBase, len(rep.Changes), !c.notDescend, len(c.changes))
			}
			for i, ch := range c.changes {
				if got := rep.Changes[i]; got.Path != ch.Path || string(got.Status) != string(ch.Status) {
					t.Errorf("change %d is %+v, want %+v", i, got, ch)
				}
			}
			if rep.AttemptID != "attempt-aaaaaaaaaaaaaa01" || rep.Revision != 1 || rep.PhaseID != "phase-01" ||
				string(rep.Base) != sha("a") || string(rep.Head) != sha("a") {
				t.Errorf("the identifiers of the report are wrong: %+v", rep)
			}
		})
	}
}

// An Implementer's own commit is part of the change set, and the report names the HEAD
// that the worktree has now: the parent of the candidate.
func TestScopeReportRecordsTheHeadOfAnImplementerCommit(t *testing.T) {
	cs := workspace.ChangeSet{Base: sha("a"), Head: sha("c"), Descends: true, Changes: []workspace.Change{change(workspace.Added, "src/x.go")}, Tree: sha("b")}
	rep, _ := scopeReport(cs, reportPhase(), nil, nil, reportIDs{attempt: "attempt-aaaaaaaaaaaaaa01", revision: 1})
	if string(rep.Head) != sha("c") || string(rep.Base) != sha("a") || !rep.HeadDescendsFromBase || rep.Violation() {
		t.Errorf("the report is %+v, want base a, head c, descending and clean", rep)
	}
}

// A change set of more than 65536 changes is recorded up to the bound and is a violation:
// the part that was not inspected must never pass as clean. A reported path that is
// changed beyond the bound is not reported-unchanged.
func TestScopeReportOfMoreThanTheBoundIsTruncated(t *testing.T) {
	var changes []workspace.Change
	for i := range artifact.MaxScopeReportChanges + 1 {
		changes = append(changes, change(workspace.Added, fmt.Sprintf("src/f%06d.go", i)))
	}
	tail := changes[len(changes)-1].Path
	cs := workspace.ChangeSet{Base: sha("a"), Head: sha("a"), Descends: true, Changes: changes, Tree: sha("b")}

	rep, unrecorded := scopeReport(cs, reportPhase(), nil, []string{tail, "src/never-changed.go"}, reportIDs{attempt: "attempt-aaaaaaaaaaaaaa01", revision: 1})

	if err := rep.Validate(); err != nil {
		t.Fatal(err)
	}
	if !rep.Truncated || !rep.Violation() || len(rep.Changes) != artifact.MaxScopeReportChanges || len(unrecorded) != 0 {
		t.Errorf("truncated %v, violation %v, %d changes, unrecorded %d: want a truncated violation of exactly %d changes",
			rep.Truncated, rep.Violation(), len(rep.Changes), len(unrecorded), artifact.MaxScopeReportChanges)
	}
	if !slices.Equal(rep.ReportedUnchanged, []string{"src/never-changed.go"}) {
		t.Errorf("reportedUnchanged = %v, want only the path that was not changed", rep.ReportedUnchanged)
	}
	if len(rep.Unreported) != artifact.MaxScopeReportChanges { // the tail that was reported is not recorded
		t.Errorf("%d unreported paths, want %d", len(rep.Unreported), artifact.MaxScopeReportChanges)
	}
	detail := scopeDetail(rep, unrecorded)
	if !strings.Contains(detail, "too large") || !strings.Contains(detail, strconv.Itoa(artifact.MaxScopeReportChanges)) {
		t.Errorf("the detail %q does not say that the change set is too large", detail)
	}
}

// A path that a scope report cannot hold (a backslash, bytes that are not UTF-8) cannot be
// listed, and it is never dropped silently: the report is a truncated violation, the path is
// returned, and the detail names it.
func TestScopeReportWithPathsThatCannotBeRecordedFailsClosed(t *testing.T) {
	bad := []string{"src/we\\ird.go", "src/\xff.go"}
	cs := workspace.ChangeSet{Base: sha("a"), Head: sha("a"), Descends: true, Tree: sha("b"), Changes: []workspace.Change{
		change(workspace.Added, "src/\xff.go"), change(workspace.Added, "src/ok.go"), change(workspace.Added, "src/we\\ird.go"),
	}}
	rep, unrecorded := scopeReport(cs, reportPhase(), nil, nil, reportIDs{attempt: "attempt-aaaaaaaaaaaaaa01", revision: 1})

	if err := rep.Validate(); err != nil {
		t.Fatalf("the report does not validate: %v", err)
	}
	if !rep.Truncated || !rep.Violation() || len(rep.Changes) != 1 || rep.Changes[0].Path != "src/ok.go" {
		t.Errorf("the report is %+v, want a truncated violation that holds only src/ok.go", rep)
	}
	if !slices.Equal(slices.Sorted(slices.Values(unrecorded)), slices.Sorted(slices.Values(bad))) {
		t.Errorf("unrecorded = %q, want %q", unrecorded, bad)
	}
	detail := scopeDetail(rep, unrecorded)
	for _, p := range bad {
		if !strings.Contains(detail, strconv.Quote(p)) {
			t.Errorf("the detail %q does not name %s", detail, strconv.Quote(p))
		}
	}
}

// recordablePath is the rule of the scope report contract: it must agree with
// artifact.ScopeReport.Validate on every path.
func TestRecordablePathAgreesWithTheScopeReportContract(t *testing.T) {
	for _, p := range []string{
		"a", "a/b", ".gitignore", ".github/workflows/ci.yml", "a b/c d.txt", "caf\u00e9/\u65e5\u672c.txt", "a/..b", "a/b.",
		"", "/a", "a/", "a//b", "./a", "a/./b", "a/../b", "..", ".", "a\\b", "a\x00b", "\xff", "a/\xc3\x28", "a/b/../c", "a\nb",
	} {
		t.Run(strconv.Quote(p), func(t *testing.T) {
			rep := artifact.ScopeReport{
				SchemaVersion: artifact.ScopeReportSchemaVersion, AttemptID: "attempt-aaaaaaaaaaaaaa01", Revision: 1, PhaseID: "phase-01",
				Base: domain.CommitID(sha("a")), Head: domain.CommitID(sha("a")), HeadDescendsFromBase: true,
				Changes:    []artifact.FileChange{{Path: p, Status: artifact.ChangeAdded}},
				OutOfScope: []string{}, Protected: []string{}, Unreported: []string{}, ReportedUnchanged: []string{},
			}
			if contract := rep.Validate() == nil; recordablePath(p) != contract {
				t.Errorf("recordablePath = %v, the contract accepts it: %v", recordablePath(p), contract)
			}
		})
	}
}

// A report that is larger than an artifact can be is cut by halves into a truncated report
// that fits, which is a violation; a report that fits is encoded as it is.
func TestEncodeScopeReportCutsAReportThatIsTooLarge(t *testing.T) {
	cs := workspace.ChangeSet{Base: sha("a"), Head: sha("a"), Descends: true, Tree: sha("b")}
	for i := range 1000 {
		cs.Changes = append(cs.Changes, change(workspace.Added, fmt.Sprintf("other/%s/f%04d.go", strings.Repeat("d", 40), i)))
	}
	rep, _ := scopeReport(cs, reportPhase(), nil, nil, reportIDs{attempt: "attempt-aaaaaaaaaaaaaa01", revision: 1})

	whole, data, err := encodeScopeReport(rep, 1<<30)
	if err != nil || whole.Truncated || len(whole.Changes) != 1000 || len(data) < 100000 {
		t.Fatalf("a report that fits: truncated %v, %d changes, %d bytes, %v", whole.Truncated, len(whole.Changes), len(data), err)
	}
	limit := len(data) / 4
	cut, cutData, err := encodeScopeReport(rep, limit)
	if err != nil {
		t.Fatal(err)
	}
	if len(cutData) > limit || !cut.Truncated || !cut.Violation() || len(cut.Changes) == 0 || len(cut.Changes) >= 1000 {
		t.Errorf("a report that is too large: %d bytes against %d, truncated %v, %d changes", len(cutData), limit, cut.Truncated, len(cut.Changes))
	}
	if err := cut.Validate(); err != nil {
		t.Errorf("the cut report does not validate: %v", err)
	}
	last := cut.Changes[len(cut.Changes)-1].Path
	for _, p := range cut.OutOfScope {
		if p > last {
			t.Errorf("the list holds %q, which is beyond the last recorded change %q", p, last)
		}
	}
	if len(cut.OutOfScope) != len(cut.Changes) {
		t.Errorf("%d out-of-scope paths for %d recorded changes, want one for each", len(cut.OutOfScope), len(cut.Changes))
	}
	if _, _, err := encodeScopeReport(rep, 10); err == nil {
		t.Error("a limit that no report meets was accepted")
	}
}

// The detail of a scope violation names at most ten paths in all, quoted, and counts the
// rest; it says that HEAD left the base's lineage.
func TestScopeDetailNamesAtMostTenPaths(t *testing.T) {
	rep := artifact.ScopeReport{HeadDescendsFromBase: false, Head: domain.CommitID(sha("c")), Base: domain.CommitID(sha("a"))}
	for i := range 8 {
		rep.OutOfScope = append(rep.OutOfScope, fmt.Sprintf("out/f%02d.txt", i))
	}
	for i := range 4 {
		rep.Protected = append(rep.Protected, fmt.Sprintf("tests/p%02d_test.go", i))
	}
	detail := scopeDetail(rep, []string{"a\\b", "c\\d"})

	named := strings.Count(detail, `"out/f`) + strings.Count(detail, `"tests/p`) + strings.Count(detail, `"a\\b"`) + strings.Count(detail, `"c\\d"`)
	if named != maxNamedPaths {
		t.Errorf("the detail names %d paths, want %d:\n%s", named, maxNamedPaths, detail)
	}
	for _, text := range []string{"does not descend from the base commit " + sha("a"), "outside the change scope (8)", "protected files changed without a step that names them (4)", "and 2 more", "and 2 more"} {
		if !strings.Contains(detail, text) {
			t.Errorf("the detail does not hold %q:\n%s", text, detail)
		}
	}
	if !strings.HasPrefix(detail, "scope violation: ") {
		t.Errorf("the detail is %q", detail)
	}
	// With few paths the detail names them all and counts no remainder.
	small := scopeDetail(artifact.ScopeReport{HeadDescendsFromBase: true, OutOfScope: []string{"x/y"}}, nil)
	if small != `scope violation: changed paths outside the change scope (1): "x/y"` {
		t.Errorf("the detail is %q", small)
	}
}

// The gate before PhaseIntegrationQueued (R-VER-01): the evidence must cover the mandatory
// checks exactly, passed, and bound to this candidate.
func TestGateCandidate(t *testing.T) {
	want := candidateTarget{commit: domain.CommitID(sha("c")), tree: domain.TreeID(sha("d")), revision: 1, phase: "phase-01", attempt: "attempt-aaaaaaaaaaaaaa01"}
	exit := func(code int) *int { return &code }
	ev := func(name string, mod func(*artifact.CheckEvidence)) artifact.CheckEvidence {
		e := artifact.CheckEvidence{Kind: artifact.CheckKindCandidate, Command: name, Outcome: artifact.CheckOutcomeExited, ExitCode: exit(0), Target: want.checkTarget()}
		if mod != nil {
			mod(&e)
		}
		return e
	}
	names := []string{"unit-tests", "lint"}
	good := []artifact.CheckEvidence{ev("unit-tests", nil), ev("lint", nil)}
	if err := gateCandidate(nil, nil, names, good, want); err != nil {
		t.Fatalf("the gate refuses good evidence: %v", err)
	}
	if err := gateCandidate(nil, nil, nil, nil, want); err != nil {
		t.Errorf("the gate refuses a candidate with no mandatory check: %v", err)
	}
	for _, c := range []struct {
		name     string
		evidence []artifact.CheckEvidence
		mention  string
	}{
		{"a check that failed", []artifact.CheckEvidence{ev("unit-tests", func(e *artifact.CheckEvidence) { e.ExitCode = exit(1) }), ev("lint", nil)}, `"unit-tests" did not pass`},
		{"a check that timed out", []artifact.CheckEvidence{ev("unit-tests", nil), ev("lint", func(e *artifact.CheckEvidence) { e.Outcome, e.ExitCode = artifact.CheckOutcomeTimedOut, nil })}, `"lint" did not pass (timed_out)`},
		{"a check that was cut", []artifact.CheckEvidence{ev("unit-tests", func(e *artifact.CheckEvidence) { e.Outcome, e.ExitCode = artifact.CheckOutcomeCut, nil }), ev("lint", nil)}, "(cut)"},
		{"a check that did not start", []artifact.CheckEvidence{ev("unit-tests", nil), ev("lint", func(e *artifact.CheckEvidence) { e.Outcome, e.ExitCode = artifact.CheckOutcomeNotStarted, nil })}, "(not_started)"},
		{"missing evidence", []artifact.CheckEvidence{ev("unit-tests", nil)}, `the check "lint" has no evidence`},
		{"extra evidence", []artifact.CheckEvidence{ev("unit-tests", nil), ev("lint", nil), ev("deps", nil)}, `"deps" is not for a mandatory check`},
		{"evidence in another order", []artifact.CheckEvidence{ev("lint", nil), ev("unit-tests", nil)}, `is for "lint", want "unit-tests"`},
		{"evidence of another kind", []artifact.CheckEvidence{ev("unit-tests", func(e *artifact.CheckEvidence) { e.Kind = artifact.CheckKindBaseline }), ev("lint", nil)}, "of kind baseline"},
		{"evidence for another commit", []artifact.CheckEvidence{ev("unit-tests", func(e *artifact.CheckEvidence) { e.Target.Commit = domain.CommitID(sha("e")) }), ev("lint", nil)}, "not this candidate"},
		{"evidence for another tree", []artifact.CheckEvidence{ev("unit-tests", nil), ev("lint", func(e *artifact.CheckEvidence) { e.Target.Tree = domain.TreeID(sha("e")) })}, "not this candidate"},
		{"evidence for another Attempt", []artifact.CheckEvidence{ev("unit-tests", func(e *artifact.CheckEvidence) { e.Target.AttemptID = "attempt-aaaaaaaaaaaaaa02" }), ev("lint", nil)}, "not this candidate"},
		{"evidence for another Phase", []artifact.CheckEvidence{ev("unit-tests", func(e *artifact.CheckEvidence) { e.Target.PhaseID = "phase-02" }), ev("lint", nil)}, "not this candidate"},
		{"evidence for another revision", []artifact.CheckEvidence{ev("unit-tests", func(e *artifact.CheckEvidence) { e.Target.Revision = 2 }), ev("lint", nil)}, "not this candidate"},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := gateCandidate(nil, nil, names, c.evidence, want)
			if err == nil || !strings.Contains(err.Error(), c.mention) {
				t.Errorf("the gate returned %v, want an error that mentions %q", err, c.mention)
			}
		})
	}
}

func TestArmDeadline(t *testing.T) {
	t.Run("no limit is a nil channel", func(t *testing.T) {
		ch, stop := armDeadline(nil, false)
		defer stop()
		if ch != nil {
			t.Error("a nil timer gave a channel")
		}
	})
	t.Run("a limit that is used up is closed at once", func(t *testing.T) {
		ch, stop := armDeadline(nil, true)
		defer stop()
		for range 2 { // a closed channel serves every command
			select {
			case <-ch:
			default:
				t.Fatal("the channel is open")
			}
		}
	})
	t.Run("the timer closes the channel, which then serves every command", func(t *testing.T) {
		timer := make(chan time.Time, 1)
		ch, stop := armDeadline(timer, false)
		defer stop()
		select {
		case <-ch:
			t.Fatal("the channel is closed before the timer fired")
		default:
		}
		timer <- time.Time{}
		for range 2 {
			select {
			case <-ch:
			case <-testCtx(t).Done():
				t.Fatal("the channel did not close")
			}
		}
	})
}

// ---------------------------------------------------------------------------
// The pipeline
// ---------------------------------------------------------------------------

// writeTree writes the files, a path relative to dir with its content, creating the
// directories. It reports a failure with Errorf, because the Implementer's script that
// calls it runs on the goroutine of the fake runtime.
func writeTree(t testing.TB, dir string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Errorf("write %s: %v", rel, err)
			continue
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Errorf("write %s: %v", rel, err)
		}
	}
}

// implementing returns a fake runtime whose Implementer runs act in its worktree, before
// it returns, and then reports the files as the ones that it changed. gate and started,
// when not nil, hold the execution until gate is closed and signal the call: the files
// are written before the signal.
func implementing(t testing.TB, act func(workspace string), reported []string, gate <-chan struct{}, started chan<- fake.Call) *fake.Runtime {
	t.Helper()
	if reported == nil {
		reported = []string{}
	}
	output := implementationOutputOf(t, reported)
	return fakeRuntime(func(c fake.Call) fake.Behavior {
		if act != nil {
			act(c.Request.Workspace)
		}
		return fake.Behavior{Gate: gate, Started: started, Output: output}
	})
}

// implementationOutputOf is an Implementation result that says implemented and reports
// the files.
func implementationOutputOf(t testing.TB, reported []string) []byte {
	t.Helper()
	data, err := strictjson.Encode(artifact.ImplementationResult{
		SchemaVersion: artifact.ImplementationResultSchemaVersion, Status: artifact.StatusImplemented,
		Summary: "implemented the Phase", ReportedChangedFiles: reported, Issues: []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// writesFiles is the script of an Implementer that writes the files.
func writesFiles(t testing.TB, files map[string]string) func(string) {
	return func(ws string) { writeTree(t, ws, files) }
}

// awaitFifo blocks until a command writes a line to the named pipe, which proves that the
// command runs, without a sleep or a poll.
func awaitFifo(t testing.TB, fifo string) {
	t.Helper()
	up := make(chan error, 1)
	go func() {
		f, err := os.Open(fifo) // blocks until a command opens the pipe for writing
		if err == nil {
			_, err = bufio.NewReader(f).ReadString('\n')
			_ = f.Close()
		}
		up <- err
	}()
	select {
	case err := <-up:
		if err != nil {
			t.Fatal(err)
		}
	case <-testCtx(t).Done():
		t.Fatal("the command did not start")
	}
}

// newFifo makes a named pipe in a temporary directory.
func newFifo(t testing.TB) string {
	t.Helper()
	fifo := filepath.Join(t.TempDir(), "up")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	return fifo
}

// inPhaseWorktrees is a shell script that runs body in a Phase worktree (the path holds
// rev-0001) and does nothing, and passes, anywhere else: the baseline checks run it in the
// integration worktree first.
func inPhaseWorktrees(body string) config.Command {
	return shell(fmt.Sprintf(`case "$PWD" in */rev-0001/*) %s;; esac`, body))
}

// readScopeReport reads the scope report of the Attempt at the run number from the Run
// directory.
func readScopeReport(t testing.TB, runDir string, id domain.AttemptID, run int) artifact.ScopeReport {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(runDir, filepath.FromSlash(domain.ScopeReportPath(id, run))))
	if err != nil {
		t.Fatal(err)
	}
	rep, err := artifact.DecodeScopeReport(data)
	if err != nil {
		t.Fatalf("the scope report does not decode: %v\n%s", err, data)
	}
	return rep
}

// candidateRefs lists the candidate refs of the Run in the repository.
func candidateRefs(t testing.TB, repo string, run domain.RunID) []string {
	t.Helper()
	out := gitrepo.Git(t, repo, "for-each-ref", "--format=%(refname)", "refs/bellona/runs/"+string(run)+"/candidates/")
	if out == "" {
		return nil
	}
	return strings.Split(out, "\n")
}

// gitDirOf returns the Git directory of a worktree.
func gitDirOf(t testing.TB, worktree string) string {
	t.Helper()
	return gitrepo.Git(t, worktree, "rev-parse", "--absolute-git-dir")
}

// phaseRound1 is the worktree of the first dispatch of the Phase.
func phaseRound1(p *pipeline, run *Run, id domain.PhaseID) string {
	return p.worktreeRound(run, domain.PhaseWorktree(1, id), 1)
}

// Every acceptance criterion of a clean candidate (R-INT-03, R-INT-04, R-VER-03): the
// change set of the worktree is snapshotted as a commit with the base as its parent, the
// tree of the worktree, the engine clock's time as its date and a create-only Bellona ref,
// before the checks run; the mandatory checks (the required ones, then the references of
// the Phase that are not listed) ran in a fresh verification worktree at the candidate, never
// in the Phase worktree, in that order with evidence bound to the candidate; and
// PhaseIntegrationQueued names the candidate, its tree and the evidence, the scope report
// first. The worktree's files and index are as they were, and
// the user's checkout is untouched.
func TestVerifyQueuesACleanCandidate(t *testing.T) {
	order := newRecorder(t)
	cmds := map[string]config.Command{
		"unit-tests": shell(order.line("unit-$PWD")), "lint": shell(order.line("lint-$PWD")),
	}
	gate, started := make(chan struct{}), make(chan fake.Call, 1)
	rt := implementing(t, writesFiles(t, map[string]string{"alpha/file.txt": "alpha\n", "alpha/deep/more.txt": "more\n"}),
		[]string{"alpha/file.txt", "alpha/deep/more.txt"}, gate, started)
	p := driven(t, rt, withCommands(nil, []string{"unit-tests"}, cmds))
	run := p.create(planBytes(t, independentPlan(phase1)))
	runDir := p.runDir(run.ID())
	base := headOf(t, p.repo)
	before := markRepo(t, p.repo)
	done := executeAsync(t, run)

	call := receiveCall(t, started, "the Implementer")
	worktree := call.Request.Workspace
	filesBefore := fileSet(t, worktree)
	indexBefore, err := os.ReadFile(filepath.Join(gitDirOf(t, worktree), "index"))
	if err != nil {
		t.Fatal(err)
	}
	close(gate)
	s := awaitSettled(t, done)

	a := implementerOf(t, s, phase1)
	ph := phaseOf(t, s, phase1)
	// The verified candidate was integrated by fast-forward, and the Run completed.
	if ph.State != domain.PhaseStateAccepted || s.Run.State != domain.RunStateCompleted || len(s.Run.Suspensions) != 0 {
		t.Fatalf("the Phase is %s and the Run %s with %+v, want Accepted and a Completed Run", ph.State, s.Run.State, s.Run.Suspensions)
	}

	// The candidate commit.
	ref := domain.CandidateRef(run.ID(), a.ID)
	commit := gitrepo.Git(t, p.repo, "rev-parse", ref)
	if refs := candidateRefs(t, p.repo, run.ID()); !slices.Equal(refs, []string{ref}) {
		t.Errorf("the candidate refs are %v, want only %s", refs, ref)
	}
	if string(ph.Candidate.Commit) != commit || ph.Candidate.AttemptID != a.ID || ph.Candidate.Base != base {
		t.Errorf("the Phase's candidate is %+v, want commit %s of %s on the base %s", ph.Candidate, commit, a.ID, base)
	}
	if parent := gitrepo.Git(t, p.repo, "rev-parse", commit+"^"); parent != string(base) {
		t.Errorf("the candidate's parent is %s, want the base %s", parent, base)
	}
	if got := gitrepo.Git(t, p.repo, "diff", "--name-status", string(base), commit); got != "A\talpha/deep/more.txt\nA\talpha/file.txt" {
		t.Errorf("the candidate changes:\n%s", got)
	}
	tree := gitrepo.Git(t, p.repo, "rev-parse", commit+"^{tree}")
	if string(ph.Candidate.Tree) != tree {
		t.Errorf("the Phase's candidate tree is %s, want %s", ph.Candidate.Tree, tree)
	}
	if got := gitrepo.Git(t, p.repo, "log", "-1", "--format=%at %ct %an <%ae> %cn <%ce>", commit); got != fmt.Sprintf("%d %d Bellona <bellona@localhost> Bellona <bellona@localhost>", pipelineStart.Unix(), pipelineStart.Unix()) {
		t.Errorf("the candidate commit is %q, want the clock's time and the identity of Bellona", got)
	}
	if gitrepo.Git(t, p.repo, "show", "-s", "--format=%G?", commit) != "N" {
		t.Error("the candidate commit is signed")
	}

	// The event and its evidence: the scope report, then the checks in order.
	queued := eventOf[domain.PhaseIntegrationQueued](t, runDir)
	if queued.Revision != 1 || queued.PhaseID != phase1 || queued.AttemptID != a.ID || string(queued.Candidate) != commit || string(queued.Tree) != tree {
		t.Errorf("PhaseIntegrationQueued is %+v, want the candidate %s with the tree %s of %s", queued, commit, tree, a.ID)
	}
	wantPaths := []string{
		domain.ScopeReportPath(a.ID, 1),
		domain.CheckEvidencePath(domain.CandidateCheckDir(a.ID, 1, "unit-tests")),
		domain.CheckEvidencePath(domain.CandidateCheckDir(a.ID, 1, "lint")),
	}
	var gotPaths []string
	for _, r := range queued.Evidence {
		gotPaths = append(gotPaths, r.Path)
	}
	if !slices.Equal(gotPaths, wantPaths) {
		t.Fatalf("the evidence is %v, want %v", gotPaths, wantPaths)
	}
	turn := mustTimeLimits(t, p.cfg).Turn
	verified := p.worktreeRound(run, domain.VerifyWorktree(1, phase1), 1)
	for _, name := range []string{"unit-tests", "lint"} {
		dir := domain.CandidateCheckDir(a.ID, 1, name)
		ev := readEvidence(t, runDir, dir)
		wantTarget := artifact.CheckTarget{Commit: domain.CommitID(commit), Tree: domain.TreeID(tree), Revision: 1, PhaseID: phase1, AttemptID: a.ID}
		if ev.Kind != artifact.CheckKindCandidate || ev.Command != name || !ev.Passed() || ev.Target != wantTarget ||
			ev.Workspace != verified || ev.Timeout != turn.String() || ev.StartedAt.IsZero() || ev.EndedAt.IsZero() {
			t.Errorf("the evidence of %s is %+v, want a passed candidate check in %s targeting %+v", name, ev, verified, wantTarget)
		}
	}
	// The checks ran in the verification worktree, in the order of the list, and none ran in
	// the Phase worktree.
	var ran []string
	for _, line := range order.lines(t) {
		if strings.Contains(line, "/rev-0001/") {
			ran = append(ran, line)
		}
	}
	if want := []string{"unit-" + verified, "lint-" + verified}; !slices.Equal(ran, want) {
		t.Errorf("the checks of the Phase ran as %v, want %v", ran, want)
	}

	// The scope report.
	rep := readScopeReport(t, runDir, a.ID, 1)
	if rep.Violation() || !rep.HeadDescendsFromBase || rep.Base != base || rep.Head != base || rep.Truncated ||
		len(rep.Changes) != 2 || len(rep.OutOfScope)+len(rep.Protected)+len(rep.Unreported)+len(rep.ReportedUnchanged) != 0 {
		t.Errorf("the scope report is %+v, want a clean report of the two files", rep)
	}

	// The worktree and the user's checkout.
	sameFiles(t, "the Phase worktree", filesBefore, fileSet(t, worktree))
	indexAfter, err := os.ReadFile(filepath.Join(gitDirOf(t, worktree), "index"))
	if err != nil || !bytes.Equal(indexBefore, indexAfter) {
		t.Errorf("the index of the worktree changed (%v)", err)
	}
	if got := gitrepo.Git(t, worktree, "rev-parse", "HEAD"); got != string(base) {
		t.Errorf("HEAD of the worktree moved to %s", got)
	}
	if got := gitrepo.Git(t, worktree, "diff", "--cached", "--name-only"); got != "" {
		t.Errorf("the worktree has staged changes: %s", got)
	}
	requireCheckoutUntouched(t, p.repo, before)
	lines := journalLines(t, runDir)
	if at := slices.Index(lines, "PhaseVerificationStarted phase-01"); at < 0 || lines[at+1] != "PhaseIntegrationQueued" {
		t.Errorf("the events are %v, want PhaseIntegrationQueued right after PhaseVerificationStarted", lines)
	}
	equalStates(t, "Replay against the live state", s, replayed(t, runDir))
}

func mustTimeLimits(t testing.TB, cfg config.Config) config.TimeLimits {
	t.Helper()
	tl, err := cfg.TimeLimits()
	if err != nil {
		t.Fatal(err)
	}
	return tl
}

// A Phase whose references repeat a required check runs it once, and a Phase without a
// reference runs the required checks only.
func TestVerifyRunsEveryMandatoryCheckOnce(t *testing.T) {
	order := newRecorder(t)
	cmds := map[string]config.Command{
		"unit-tests": shell(order.line("unit-$PWD")), "lint": shell(order.line("lint-$PWD")), "deps": shell(order.line("deps-$PWD")),
	}
	p := driven(t, implementing(t, nil, nil, nil, nil), withCommands(nil, []string{"unit-tests", "deps"}, cmds))
	plan := samplePlan(func(pl *artifact.Plan) {
		pl.Phases = pl.Phases[:1]
		pl.Phases[0].VerificationRefs = []string{"lint", "deps", "unit-tests"}
	})
	run := p.create(planBytes(t, plan))
	runDir := p.runDir(run.ID())

	s := execute(t, run)

	a := implementerOf(t, s, phase1)
	queued := eventOf[domain.PhaseIntegrationQueued](t, runDir)
	if len(queued.Evidence) != 4 { // the scope report and three checks
		t.Fatalf("the evidence is %+v, want the scope report and three checks", queued.Evidence)
	}
	for i, name := range []string{"unit-tests", "deps", "lint"} {
		if want := domain.CheckEvidencePath(domain.CandidateCheckDir(a.ID, 1, name)); queued.Evidence[i+1].Path != want {
			t.Errorf("evidence %d is %s, want %s", i+1, queued.Evidence[i+1].Path, want)
		}
	}
	var ran []string
	worktree := p.worktreeRound(run, domain.VerifyWorktree(1, phase1), 1)
	for _, line := range order.lines(t) {
		if strings.Contains(line, "/rev-0001/") {
			ran = append(ran, strings.TrimSuffix(line, worktree))
		}
	}
	if want := []string{"unit-", "deps-", "lint-"}; !slices.Equal(ran, want) {
		t.Errorf("the checks ran as %v, want each once in the order %v", ran, want)
	}
}

// A Run without any mandatory check queues a clean candidate with only the scope report as
// its evidence.
func TestVerifyWithoutMandatoryChecksQueuesWithTheScopeReportOnly(t *testing.T) {
	p := driven(t, implementing(t, writesFiles(t, map[string]string{"alpha/a.txt": "a\n"}), []string{"alpha/a.txt"}, nil, nil), withCommands(nil, nil, nil))
	plan := samplePlan(func(pl *artifact.Plan) {
		pl.Phases = pl.Phases[:1]
		pl.Phases[0].VerificationRefs = []string{}
	})
	run := p.create(planBytes(t, plan))
	runDir := p.runDir(run.ID())

	s := execute(t, run)

	a := implementerOf(t, s, phase1)
	queued := eventOf[domain.PhaseIntegrationQueued](t, runDir)
	if got := phaseOf(t, s, phase1).State; got != domain.PhaseStateAccepted ||
		len(queued.Evidence) != 1 || queued.Evidence[0].Path != domain.ScopeReportPath(a.ID, 1) {
		t.Errorf("the Phase is %s with the evidence %+v, want Accepted with the scope report only", got, queued.Evidence)
	}
}

// R-ERR-06, R-INT-03, T-06: a change outside the change scope is a scope violation. The
// Phase is Recovering with the scope report as evidence and a detail that names the path,
// no candidate commit and no ref exist, no check ran, and the worktree's files and index are
// byte for byte as the Implementer left them. The Run, whose only Phase waits in Recovering,
// is blocked with no_progress.
func TestVerifyScopeViolationPreservesTheWorktreeAndSnapshotsNothing(t *testing.T) {
	order := newRecorder(t)
	cmds := map[string]config.Command{"unit-tests": shell(order.line("unit-$PWD")), "lint": shell(order.line("lint-$PWD"))}
	gate, started := make(chan struct{}), make(chan fake.Call, 1)
	rt := implementing(t, writesFiles(t, map[string]string{"alpha/file.txt": "ok\n", "other/x.txt": "out of scope\n"}),
		[]string{"alpha/file.txt", "other/x.txt"}, gate, started)
	p := driven(t, rt, withCommands(nil, []string{"unit-tests"}, cmds))
	run := p.create(planBytes(t, independentPlan(phase1)))
	runDir := p.runDir(run.ID())
	base := headOf(t, p.repo)
	before := markRepo(t, p.repo)
	done := executeAsync(t, run)

	call := receiveCall(t, started, "the Implementer")
	worktree := call.Request.Workspace
	filesBefore := fileSet(t, worktree)
	indexPath := filepath.Join(gitDirOf(t, worktree), "index")
	indexBefore, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	untrackedBefore := gitrepo.Git(t, worktree, "ls-files", "--others", "--exclude-standard")
	close(gate)
	s := awaitSettled(t, done)

	a := implementerOf(t, s, phase1)
	ph := phaseOf(t, s, phase1)
	if ph.State != domain.PhaseStateRecovering || ph.RecoveryCause != domain.PhaseRecoveryCauseScopeViolation {
		t.Fatalf("the Phase is %s (cause %q), want Recovering with scope_violation", ph.State, ph.RecoveryCause)
	}
	recovering := eventOf[domain.PhaseRecovering](t, runDir)
	if len(recovering.Evidence) != 1 || recovering.Evidence[0].Path != domain.ScopeReportPath(a.ID, 1) {
		t.Errorf("the evidence is %+v, want the scope report only", recovering.Evidence)
	}
	if !strings.Contains(recovering.Detail, `"other/x.txt"`) || strings.Contains(recovering.Detail, "alpha/file.txt") {
		t.Errorf("the detail %q must name the path out of scope and no other", recovering.Detail)
	}
	rep := readScopeReport(t, runDir, a.ID, 1)
	if !rep.Violation() || !slices.Equal(rep.OutOfScope, []string{"other/x.txt"}) || len(rep.Changes) != 2 || len(rep.Protected) != 0 ||
		!rep.HeadDescendsFromBase || rep.Base != base || len(rep.Unreported) != 0 {
		t.Errorf("the scope report is %+v, want the violation of other/x.txt among two changes", rep)
	}
	// Nothing was staged: no ref, no check, no change of the worktree.
	if refs := candidateRefs(t, p.repo, run.ID()); refs != nil {
		t.Errorf("the candidate refs are %v, want none", refs)
	}
	if got := gitrepo.Git(t, p.repo, "for-each-ref", "--format=%(refname)", "refs/bellona/"); got != domain.IntegrationRef(run.ID()) {
		t.Errorf("the Bellona refs are %q, want only the integration ref", got)
	}
	for _, line := range order.lines(t) {
		if strings.Contains(line, "/rev-0001/") {
			t.Errorf("a check ran in the worktree of the Phase: %s", line)
		}
	}
	sameFiles(t, "the Phase worktree", filesBefore, fileSet(t, worktree))
	indexAfter, err := os.ReadFile(indexPath)
	if err != nil || !bytes.Equal(indexBefore, indexAfter) {
		t.Errorf("the index of the worktree changed (%v)", err)
	}
	if got := gitrepo.Git(t, worktree, "ls-files", "--others", "--exclude-standard"); got != untrackedBefore || got != "alpha/file.txt\nother/x.txt" {
		t.Errorf("the untracked files of the worktree are %q (were %q), want the two files still untracked", got, untrackedBefore)
	}
	if got := gitrepo.Git(t, worktree, "diff", "--cached", "--name-only"); got != "" {
		t.Errorf("the worktree has staged changes: %s", got)
	}
	if got := gitrepo.Git(t, worktree, "rev-parse", "HEAD"); got != string(base) {
		t.Errorf("HEAD of the worktree moved to %s", got)
	}
	requireCheckoutUntouched(t, p.repo, before)

	sus := suspension(t, s)
	if s.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonNoProgress || !strings.Contains(sus.Detail, "phase-01 Recovering (scope_violation)") {
		t.Errorf("the Run is %s with %+v, want Blocked, no_progress naming phase-01 Recovering (scope_violation)", s.Run.State, sus)
	}
	lines := journalLines(t, runDir)
	if i := indexOf(lines, "PhaseRecovering"); lines[i-1] != "PhaseVerificationStarted phase-01" || lines[i+1] != "RunSuspended" {
		t.Errorf("the events around the recovery are %v", lines[i-1:i+2])
	}
}

// R-VER-07, T-09: a change to or the deletion of an existing protected file is a scope
// violation unless a step of the Phase names that file with the matching action; adding a
// protected-looking file never is.
func TestVerifyProtectedFiles(t *testing.T) {
	src := t.TempDir()
	writeTree(t, src, map[string]string{
		"src/code.go": "package src\n", "tests/keep_test.go": "package tests // keep\n", "tests/gone_test.go": "package tests // gone\n",
	})
	phaseWith := func(steps ...artifact.PlanStep) func(*artifact.Plan) {
		return func(pl *artifact.Plan) {
			pl.Phases = pl.Phases[:1]
			pl.Phases[0].ChangeScope = []string{"src/**", "tests/**"}
			pl.Phases[0].Steps = steps
		}
	}
	step := func(file string, action artifact.StepAction) artifact.PlanStep {
		return artifact.PlanStep{File: file, Action: action, Detail: "do it"}
	}
	modify := map[string]string{"tests/keep_test.go": "package tests // changed\n"}
	remove := func(ws string) { _ = os.Remove(filepath.Join(ws, "tests", "gone_test.go")) }
	for _, c := range []struct {
		name      string
		act       func(ws string)
		steps     []artifact.PlanStep
		protected []string // empty: the candidate is queued
	}{
		{"a protected file that is modified without a step", writesFiles(t, modify), []artifact.PlanStep{step("src/code.go", artifact.StepModify)}, []string{"tests/keep_test.go"}},
		{"a protected file that is modified with a modify step", writesFiles(t, modify), []artifact.PlanStep{step("tests/keep_test.go", artifact.StepModify)}, nil},
		{"a protected file that is deleted without a step", remove, []artifact.PlanStep{step("src/code.go", artifact.StepModify)}, []string{"tests/gone_test.go"}},
		{"a protected file that is deleted with a delete step", remove, []artifact.PlanStep{step("tests/gone_test.go", artifact.StepDelete)}, nil},
		{"a protected file that is deleted with only a modify step", remove, []artifact.PlanStep{step("tests/gone_test.go", artifact.StepModify)}, []string{"tests/gone_test.go"}},
		{"a protected-looking file that is added", writesFiles(t, map[string]string{"tests/new_test.go": "package tests // new\n"}), []artifact.PlanStep{step("src/code.go", artifact.StepModify)}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			gate, started := make(chan struct{}), make(chan fake.Call, 1)
			p := driven(t, implementing(t, c.act, nil, gate, started), func(cfg *config.Config) { cfg.Verification.ProtectedPaths = []string{"tests/**"} })
			p.repo = gitrepo.FromDir(t, src)
			run := p.create(planBytes(t, samplePlan(phaseWith(c.steps...))))
			runDir := p.runDir(run.ID())
			done := executeAsync(t, run)

			call := receiveCall(t, started, "the Implementer")
			worktree := call.Request.Workspace
			filesBefore := fileSet(t, worktree)
			close(gate)
			s := awaitSettled(t, done)

			a := implementerOf(t, s, phase1)
			ph := phaseOf(t, s, phase1)
			if len(c.protected) == 0 {
				if ph.State != domain.PhaseStateAccepted {
					t.Fatalf("the Phase is %s (cause %q), want Accepted", ph.State, ph.RecoveryCause)
				}
				return
			}
			if ph.State != domain.PhaseStateRecovering || ph.RecoveryCause != domain.PhaseRecoveryCauseScopeViolation {
				t.Fatalf("the Phase is %s (cause %q), want Recovering with scope_violation", ph.State, ph.RecoveryCause)
			}
			rep := readScopeReport(t, runDir, a.ID, 1)
			if !slices.Equal(rep.Protected, c.protected) || len(rep.OutOfScope) != 0 {
				t.Errorf("the protected paths are %v and %v are out of scope, want %v protected only", rep.Protected, rep.OutOfScope, c.protected)
			}
			if detail := eventOf[domain.PhaseRecovering](t, runDir).Detail; !strings.Contains(detail, strconv.Quote(c.protected[0])) || !strings.Contains(detail, "protected") {
				t.Errorf("the detail %q does not name the protected file %s", detail, c.protected[0])
			}
			if refs := candidateRefs(t, p.repo, run.ID()); refs != nil {
				t.Errorf("the candidate refs are %v, want none", refs)
			}
			sameFiles(t, "the Phase worktree", filesBefore, fileSet(t, worktree))
			if got := suspension(t, s).Reason; s.Run.State != domain.RunStateBlocked || got != domain.SuspendReasonNoProgress {
				t.Errorf("the Run is %s with %s, want Blocked with no_progress", s.Run.State, got)
			}
		})
	}
}

// HEAD of the worktree that the Implementer left outside the lineage of the base is a scope
// violation, even though the files are in scope: nothing is snapshotted.
func TestVerifyHeadOutsideTheBaseLineageIsAViolation(t *testing.T) {
	unrelated := func(ws string) {
		writeTree(t, ws, map[string]string{"alpha/file.txt": "alpha\n"})
		root := gitrepo.Git(t, ws, "commit-tree", "-m", "unrelated root", "HEAD^{tree}")
		gitrepo.Git(t, ws, "update-ref", "--no-deref", "HEAD", root)
	}
	p := driven(t, implementing(t, unrelated, nil, nil, nil))
	run := p.create(planBytes(t, independentPlan(phase1)))
	runDir := p.runDir(run.ID())

	s := execute(t, run)

	a := implementerOf(t, s, phase1)
	ph := phaseOf(t, s, phase1)
	if ph.State != domain.PhaseStateRecovering || ph.RecoveryCause != domain.PhaseRecoveryCauseScopeViolation {
		t.Fatalf("the Phase is %s (cause %q), want Recovering with scope_violation", ph.State, ph.RecoveryCause)
	}
	rep := readScopeReport(t, runDir, a.ID, 1)
	if rep.HeadDescendsFromBase || !rep.Violation() || len(rep.OutOfScope) != 0 {
		t.Errorf("the scope report is %+v, want a head that does not descend and nothing out of scope", rep)
	}
	if detail := eventOf[domain.PhaseRecovering](t, runDir).Detail; !strings.Contains(detail, "does not descend from the base commit") {
		t.Errorf("the detail is %q", detail)
	}
	if refs := candidateRefs(t, p.repo, run.ID()); refs != nil {
		t.Errorf("the candidate refs are %v, want none", refs)
	}
}

// A path that no scope report can hold is a violation that names it, never a report that
// leaves it out silently.
func TestVerifyPathsThatCannotBeRecordedAreAViolation(t *testing.T) {
	gate, started := make(chan struct{}), make(chan fake.Call, 1)
	p := driven(t, implementing(t, writesFiles(t, map[string]string{
		"alpha/ok.txt": "ok\n", "alpha/we\\ird.txt": "backslash\n", "alpha/\xff.txt": "not UTF-8\n",
	}), nil, gate, started))
	run := p.create(planBytes(t, independentPlan(phase1)))
	runDir := p.runDir(run.ID())
	done := executeAsync(t, run)
	call := receiveCall(t, started, "the Implementer")
	filesBefore := fileSet(t, call.Request.Workspace)
	close(gate)
	s := awaitSettled(t, done)

	a := implementerOf(t, s, phase1)
	if ph := phaseOf(t, s, phase1); ph.State != domain.PhaseStateRecovering || ph.RecoveryCause != domain.PhaseRecoveryCauseScopeViolation {
		t.Fatalf("the Phase is %s (cause %q), want Recovering with scope_violation", ph.State, ph.RecoveryCause)
	}
	rep := readScopeReport(t, runDir, a.ID, 1)
	if !rep.Truncated || !rep.Violation() || len(rep.Changes) != 1 || rep.Changes[0].Path != "alpha/ok.txt" {
		t.Errorf("the scope report is %+v, want a truncated violation that holds alpha/ok.txt only", rep)
	}
	detail := eventOf[domain.PhaseRecovering](t, runDir).Detail
	for _, p := range []string{"alpha/we\\ird.txt", "alpha/\xff.txt"} {
		if !strings.Contains(detail, strconv.Quote(p)) {
			t.Errorf("the detail %q does not name %s", detail, strconv.Quote(p))
		}
	}
	if refs := candidateRefs(t, p.repo, run.ID()); refs != nil {
		t.Errorf("the candidate refs are %v, want none", refs)
	}
	sameFiles(t, "the Phase worktree", filesBefore, fileSet(t, call.Request.Workspace))
}

// A check that fails does not stop the later ones, the candidate stays preserved on its ref,
// and the Phase does not reach IntegrationPending (R-VER-01): PhaseRecovering with
// checks_failed names the failed check and carries the scope report and the evidence of
// every check. The Run is blocked with no_progress.
func TestVerifyFailedCheckPreservesTheCandidateAndDoesNotQueue(t *testing.T) {
	order := newRecorder(t)
	cmds := map[string]config.Command{
		"unit-tests": inPhaseWorktrees("echo boom >&2; exit 1"),
		"lint":       inPhaseWorktrees(order.line("lint-ran")),
	}
	p := driven(t, implementing(t, writesFiles(t, map[string]string{"alpha/file.txt": "alpha\n"}), []string{"alpha/file.txt"}, nil, nil),
		withCommands(nil, []string{"unit-tests"}, cmds))
	run := p.create(planBytes(t, independentPlan(phase1)))
	runDir := p.runDir(run.ID())

	s := execute(t, run)

	a := implementerOf(t, s, phase1)
	ph := phaseOf(t, s, phase1)
	if ph.State != domain.PhaseStateRecovering || ph.RecoveryCause != domain.PhaseRecoveryCauseChecksFailed {
		t.Fatalf("the Phase is %s (cause %q), want Recovering with checks_failed", ph.State, ph.RecoveryCause)
	}
	if ph.Candidate.Commit != "" {
		t.Errorf("the Phase has the candidate %+v, want none: it was not queued", ph.Candidate)
	}
	if n := countEvents(t, runDir, domain.EventPhaseIntegrationQueued); n != 0 {
		t.Errorf("%d PhaseIntegrationQueued events, want none", n)
	}
	ref := domain.CandidateRef(run.ID(), a.ID)
	commit := gitrepo.Git(t, p.repo, "rev-parse", ref)
	if got := gitrepo.Git(t, p.repo, "diff", "--name-only", string(headOf(t, p.repo)), commit); got != "alpha/file.txt" {
		t.Errorf("the preserved candidate changes %q", got)
	}
	recovering := eventOf[domain.PhaseRecovering](t, runDir)
	var got []string
	for _, r := range recovering.Evidence {
		got = append(got, r.Path)
	}
	want := []string{
		domain.ScopeReportPath(a.ID, 1),
		domain.CheckEvidencePath(domain.CandidateCheckDir(a.ID, 1, "unit-tests")),
		domain.CheckEvidencePath(domain.CandidateCheckDir(a.ID, 1, "lint")),
	}
	if !slices.Equal(got, want) {
		t.Fatalf("the evidence is %v, want %v", got, want)
	}
	if !strings.Contains(recovering.Detail, "unit-tests exited with code 1") || strings.Contains(recovering.Detail, "lint exited") || !strings.Contains(recovering.Detail, commit) {
		t.Errorf("the detail %q must name the failed check and the candidate, and not the check that passed", recovering.Detail)
	}
	unit := readEvidence(t, runDir, domain.CandidateCheckDir(a.ID, 1, "unit-tests"))
	if unit.Passed() || unit.Outcome != artifact.CheckOutcomeExited || unit.ExitCode == nil || *unit.ExitCode != 1 ||
		unit.Target.Commit != domain.CommitID(commit) || unit.Target.AttemptID != a.ID {
		t.Errorf("the evidence of the failed check is %+v", unit)
	}
	if log := readCheckLog(t, runDir, domain.CandidateCheckDir(a.ID, 1, "unit-tests"), domain.LogStderr); log != "boom\n" {
		t.Errorf("the stderr log holds %q", log)
	}
	if lint := readEvidence(t, runDir, domain.CandidateCheckDir(a.ID, 1, "lint")); !lint.Passed() {
		t.Errorf("the check after the failed one did not run: %+v", lint)
	}
	if lines := order.lines(t); !slices.Equal(lines, []string{"lint-ran"}) {
		t.Errorf("the recorder holds %v, want the later check to have run once", lines)
	}
	sus := suspension(t, s)
	if s.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonNoProgress || !strings.Contains(sus.Detail, "phase-01 Recovering (checks_failed)") {
		t.Errorf("the Run is %s with %+v, want Blocked, no_progress naming phase-01 Recovering (checks_failed)", s.Run.State, sus)
	}
}

// The Phase and Run time limits cut a check that is running: the check ends as cut with the
// limit that cut it, the checks after it do not start (a failed check), the candidate stays
// on its ref and the Phase is Recovering with checks_failed. A cut by the Run time limit
// also blocks the Run for the limit, once the Phase is settled.
func TestVerifyTimeLimitsCutTheChecks(t *testing.T) {
	const limit = 29 * time.Minute
	for _, c := range []struct {
		name      string
		configure func(*config.Config)
		cutBy     artifact.CancelCause
		reason    domain.SuspendReason
	}{
		{"the Phase time limit", func(cfg *config.Config) { cfg.Execution.PhaseTimeout = limit.String() },
			artifact.CancelCausePhaseTimeLimit, domain.SuspendReasonNoProgress},
		{"the Run time limit", func(cfg *config.Config) { cfg.Execution.Timeout = limit.String() },
			artifact.CancelCauseRunTimeLimit, domain.SuspendReasonLimitReached},
	} {
		t.Run(c.name, func(t *testing.T) {
			fifo := newFifo(t)
			order := newRecorder(t)
			// The first check tells the test that it runs and blocks until the limit cuts it;
			// the second records that it started, which it must not.
			cmds := map[string]config.Command{
				"unit-tests": inPhaseWorktrees(fmt.Sprintf("echo up > '%s'; exec sleep 3600", fifo)),
				"lint":       inPhaseWorktrees(order.line("lint-started")),
			}
			p := driven(t, implementing(t, writesFiles(t, map[string]string{"alpha/file.txt": "alpha\n"}), nil, nil, nil),
				withCommands(nil, []string{"unit-tests"}, cmds), c.configure)
			run := p.create(planBytes(t, independentPlan(phase1)))
			runDir := p.runDir(run.ID())
			done := executeAsync(t, run)

			awaitFifo(t, fifo)
			p.fc.Advance(limit)
			s := awaitSettled(t, done)

			a := implementerOf(t, s, phase1)
			if ph := phaseOf(t, s, phase1); ph.State != domain.PhaseStateRecovering || ph.RecoveryCause != domain.PhaseRecoveryCauseChecksFailed {
				t.Fatalf("the Phase is %s (cause %q), want Recovering with checks_failed", ph.State, ph.RecoveryCause)
			}
			unit := readEvidence(t, runDir, domain.CandidateCheckDir(a.ID, 1, "unit-tests"))
			if unit.Outcome != artifact.CheckOutcomeCut || unit.CutBy != string(c.cutBy) || unit.Passed() {
				t.Errorf("the evidence of the first check is %+v, want cut by %s", unit, c.cutBy)
			}
			lint := readEvidence(t, runDir, domain.CandidateCheckDir(a.ID, 1, "lint"))
			if lint.Outcome != artifact.CheckOutcomeNotStarted || lint.Passed() || lint.Detail == "" {
				t.Errorf("the evidence of the second check is %+v, want not_started with a detail", lint)
			}
			if lines := order.lines(t); len(lines) != 0 {
				t.Errorf("the second check started: %v", lines)
			}
			detail := eventOf[domain.PhaseRecovering](t, runDir).Detail
			if !strings.Contains(detail, "unit-tests was cut by a time limit ("+string(c.cutBy)+")") || !strings.Contains(detail, "lint was not started") {
				t.Errorf("the detail is %q", detail)
			}
			if refs := candidateRefs(t, p.repo, run.ID()); !slices.Equal(refs, []string{domain.CandidateRef(run.ID(), a.ID)}) {
				t.Errorf("the candidate refs are %v, want the preserved candidate", refs)
			}
			if got := suspension(t, s).Reason; s.Run.State != domain.RunStateBlocked || got != c.reason {
				t.Errorf("the Run is %s with %s, want Blocked with %s", s.Run.State, got, c.reason)
			}
		})
	}
}

// A limit that is used up before the checks start leaves every check unstarted, and the
// candidate is still preserved on its ref. The Phase time limit is used up by the open
// Verifying interval that an interrupted verification left (it is charged at most the Turn
// timeout) when the Run is opened again after a long time.
func TestVerifyLimitUsedUpBeforeTheChecksStartLeavesThemUnstarted(t *testing.T) {
	const limit = 29 * time.Minute // below the Turn timeout of 1h, which bounds an open interval
	fifo := newFifo(t)
	order := newRecorder(t)
	cmds := map[string]config.Command{
		"unit-tests": inPhaseWorktrees(fmt.Sprintf("echo up > '%s'; exec sleep 3600", fifo)),
		"lint":       inPhaseWorktrees(order.line("lint-started")),
	}
	p := driven(t, implementing(t, writesFiles(t, map[string]string{"alpha/file.txt": "alpha\n"}), nil, nil, nil),
		withCommands(nil, []string{"unit-tests"}, cmds), func(cfg *config.Config) { cfg.Execution.PhaseTimeout = limit.String() })
	run := p.create(planBytes(t, independentPlan(phase1)))
	id, runDir := run.ID(), p.runDir(run.ID())
	waiting := executeAsync(t, run)
	awaitFifo(t, fifo)
	if err := run.Close(testCtx(t)); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if r := <-waiting; !errors.Is(r.err, ErrClosed) {
		t.Fatalf("the Execute that waited returned %v, want ErrClosed", r.err)
	}
	a := implementerOf(t, replayed(t, runDir), phase1)
	commit := gitrepo.Git(t, p.repo, "rev-parse", domain.CandidateRef(id, a.ID))

	p.fc.Advance(90 * time.Minute)
	reopened, _ := p.open(p.engine(), id, OpenParams{})
	s := execute(t, reopened)

	ph := phaseOf(t, s, phase1)
	if ph.State != domain.PhaseStateRecovering || ph.RecoveryCause != domain.PhaseRecoveryCauseChecksFailed {
		t.Fatalf("the Phase is %s (cause %q), want Recovering with checks_failed", ph.State, ph.RecoveryCause)
	}
	for _, name := range []string{"unit-tests", "lint"} {
		ev := readEvidence(t, runDir, domain.CandidateCheckDir(a.ID, 2, name))
		if ev.Outcome != artifact.CheckOutcomeNotStarted || ev.Passed() || !strings.Contains(ev.Detail, "deadline was reached before the command started") ||
			string(ev.Target.Commit) != commit {
			t.Errorf("the evidence of %s is %+v, want not_started on the preserved candidate %s", name, ev, commit)
		}
	}
	for _, line := range order.lines(t) {
		t.Errorf("a check started: %s", line)
	}
	if refs := candidateRefs(t, p.repo, id); !slices.Equal(refs, []string{domain.CandidateRef(id, a.ID)}) {
		t.Errorf("the candidate refs are %v", refs)
	}
	if got := suspension(t, s).Reason; s.Run.State != domain.RunStateBlocked || got != domain.SuspendReasonNoProgress {
		t.Errorf("the Run is %s with %s, want Blocked with no_progress", s.Run.State, got)
	}
}

// R-ART-07: the Implementer's report is compared with the change set and is not trusted: a
// reported file that did not change and a change that was not reported are recorded in the
// scope report and are no failure.
func TestVerifyReportedFilesThatDifferAreRecordedOnly(t *testing.T) {
	p := driven(t, implementing(t, writesFiles(t, map[string]string{"alpha/a.txt": "a\n", "alpha/b.txt": "b\n"}),
		[]string{"alpha/b.txt", "alpha/ghost.txt", "docs/ghost.md"}, nil, nil))
	run := p.create(planBytes(t, independentPlan(phase1)))
	runDir := p.runDir(run.ID())

	s := execute(t, run)

	a := implementerOf(t, s, phase1)
	if got := phaseOf(t, s, phase1).State; got != domain.PhaseStateAccepted {
		t.Fatalf("the Phase is %s, want Accepted: a report that differs is no failure", got)
	}
	rep := readScopeReport(t, runDir, a.ID, 1)
	if !slices.Equal(rep.Unreported, []string{"alpha/a.txt"}) || !slices.Equal(rep.ReportedUnchanged, []string{"alpha/ghost.txt", "docs/ghost.md"}) || rep.Violation() {
		t.Errorf("the scope report is %+v, want alpha/a.txt unreported and the two ghosts reported but unchanged", rep)
	}
}

// The change set holds what the Implementer committed as well as what it left uncommitted
// and untracked: the candidate's parent is the Implementer's own commit (the HEAD of the
// worktree), and the report names that commit as its head.
func TestVerifyAnImplementerCommitIsTheParentOfTheCandidate(t *testing.T) {
	var mu sync.Mutex
	var commit string
	act := func(ws string) {
		writeTree(t, ws, map[string]string{"alpha/committed.txt": "committed\n"})
		gitrepo.Git(t, ws, "add", "-A")
		gitrepo.Git(t, ws, "commit", "-q", "-m", "the Implementer's own commit")
		mu.Lock()
		commit = gitrepo.Git(t, ws, "rev-parse", "HEAD")
		mu.Unlock()
		writeTree(t, ws, map[string]string{"alpha/uncommitted.txt": "uncommitted\n"})
	}
	p := driven(t, implementing(t, act, []string{"alpha/committed.txt", "alpha/uncommitted.txt"}, nil, nil))
	run := p.create(planBytes(t, independentPlan(phase1)))
	runDir := p.runDir(run.ID())
	base := headOf(t, p.repo)

	s := execute(t, run)

	a := implementerOf(t, s, phase1)
	ph := phaseOf(t, s, phase1)
	if ph.State != domain.PhaseStateAccepted {
		t.Fatalf("the Phase is %s (cause %q), want Accepted", ph.State, ph.RecoveryCause)
	}
	mu.Lock()
	defer mu.Unlock()
	if parent := gitrepo.Git(t, p.repo, "rev-parse", string(ph.Candidate.Commit)+"^"); parent != commit {
		t.Errorf("the candidate's parent is %s, want the Implementer's commit %s", parent, commit)
	}
	if got := gitrepo.Git(t, p.repo, "diff", "--name-only", string(base), string(ph.Candidate.Commit)); got != "alpha/committed.txt\nalpha/uncommitted.txt" {
		t.Errorf("the candidate changes %q against the base", got)
	}
	rep := readScopeReport(t, runDir, a.ID, 1)
	if string(rep.Head) != commit || rep.Base != base || !rep.HeadDescendsFromBase || len(rep.Changes) != 2 || len(rep.Unreported) != 0 {
		t.Errorf("the scope report is %+v, want head %s, base %s and the two files", rep, commit, base)
	}
	if ph.Candidate.Base != base {
		t.Errorf("the candidate's base is %s, want %s", ph.Candidate.Base, base)
	}
}

// R-INT-04: no Git process of the verification runs a hook of the user's repository or a
// hook of the worktree, and the user's checkout is left as it was.
func TestVerifyNeverRunsHooks(t *testing.T) {
	repo, marks := repoWithHooks(t)
	p := driven(t, implementing(t, writesFiles(t, map[string]string{"alpha/file.txt": "alpha\n"}), nil, nil, nil))
	p.repo = repo
	before := markRepo(t, repo)
	run := p.create(planBytes(t, independentPlan(phase1)))

	s := execute(t, run)

	if got := phaseOf(t, s, phase1).State; got != domain.PhaseStateAccepted {
		t.Fatalf("the Phase is %s, want Accepted", got)
	}
	if got := hookMarks(t, marks); got != "" {
		t.Errorf("hooks ran:\n%s", got)
	}
	requireCheckoutUntouched(t, repo, before)
	if len(candidateRefs(t, repo, run.ID())) != 1 {
		t.Error("the candidate has no ref")
	}
}

// A Git failure leaves the Phase in Verifying, stops dispatch and blocks the Run once idle
// with missing_environment and resume Executing, without a candidate; a resume with the
// cause still in place blocks it again, and a resume after the user repaired the worktree
// verifies the Phase. The verification is not started again and again while the Run waits.
func TestVerifyGitFailureLeavesThePhaseVerifyingAndBlocksTheRun(t *testing.T) {
	var mu sync.Mutex
	var gitFile []byte
	var worktree string
	act := func(ws string) {
		writeTree(t, ws, map[string]string{"alpha/file.txt": "alpha\n"})
		data, err := os.ReadFile(filepath.Join(ws, ".git"))
		if err != nil {
			t.Errorf("read the .git file: %v", err)
			return
		}
		mu.Lock()
		gitFile, worktree = data, ws
		mu.Unlock()
		// The worktree no longer names its Git directory: every Git command fails in it.
		if err := os.WriteFile(filepath.Join(ws, ".git"), []byte("gitdir: "+filepath.Join(ws, "missing")+"\n"), 0o644); err != nil {
			t.Errorf("break the .git file: %v", err)
		}
	}
	rt := implementing(t, act, nil, nil, nil)
	p := driven(t, rt)
	run := p.create(planBytes(t, independentPlan(phase1)))
	runDir := p.runDir(run.ID())

	s := execute(t, run)

	ph := phaseOf(t, s, phase1)
	sus := suspension(t, s)
	if ph.State != domain.PhaseStateVerifying || s.Run.State != domain.RunStateBlocked ||
		sus.Reason != domain.SuspendReasonMissingEnvironment || sus.ResumeState != domain.RunStateExecuting {
		t.Fatalf("the Phase is %s and the Run %s with %+v, want Verifying and Blocked, missing_environment, resume Executing", ph.State, s.Run.State, sus)
	}
	if !strings.Contains(sus.Detail, "verifying the candidate of phase phase-01 failed") {
		t.Errorf("the detail is %q", sus.Detail)
	}
	if refs := candidateRefs(t, p.repo, run.ID()); refs != nil {
		t.Errorf("the candidate refs are %v, want none", refs)
	}
	if n := countEvents(t, runDir, domain.EventPhaseRecovering) + countEvents(t, runDir, domain.EventPhaseIntegrationQueued); n != 0 {
		t.Errorf("%d events moved the Phase out of Verifying", n)
	}
	if n := countEvents(t, runDir, domain.EventRunSuspended); n != 1 {
		t.Errorf("%d RunSuspended events, want one: the verification must not start again while the Run waits", n)
	}

	// The cause persists: the resume blocks the Run again.
	mustPropose(t, run, domain.RunResumed{To: domain.RunStateExecuting})
	s = execute(t, run)
	if s.Run.State != domain.RunStateBlocked || suspension(t, s).Reason != domain.SuspendReasonMissingEnvironment || phaseOf(t, s, phase1).State != domain.PhaseStateVerifying {
		t.Errorf("the Run is %s with %+v after a resume without a repair", s.Run.State, s.Run.Suspensions)
	}

	// The user repairs the worktree and resumes.
	mu.Lock()
	if err := os.WriteFile(filepath.Join(worktree, ".git"), gitFile, 0o644); err != nil {
		t.Fatal(err)
	}
	mu.Unlock()
	mustPropose(t, run, domain.RunResumed{To: domain.RunStateExecuting})
	s = execute(t, run)
	if got := phaseOf(t, s, phase1).State; got != domain.PhaseStateAccepted {
		t.Errorf("the Phase is %s after the repair, want Accepted (the Run is %s: %+v)", got, s.Run.State, s.Run.Suspensions)
	}
}

// A job that Close cancelled commits nothing, and the next Execute that meets the Phase in
// Verifying whose candidate ref exists reuses that candidate (the commit, its tree, its
// parent and its date stay as they were, though the clock moved) and rebuilds the scope
// report from the difference between the base and the candidate: the checks run again, under
// the next run number, and the Phase is queued.
func TestVerifyReusesTheCandidateThatAnInterruptedVerificationLeft(t *testing.T) {
	fifo, seen := newFifo(t), filepath.Join(t.TempDir(), "seen")
	// In the Phase worktree the first run of the check records that it ran, tells the test
	// and blocks until Close stops it; the second run passes.
	cmds := map[string]config.Command{"unit-tests": inPhaseWorktrees(
		fmt.Sprintf("if [ -e '%s' ]; then exit 0; fi; touch '%s'; echo up > '%s'; exec sleep 3600", seen, seen, fifo))}
	p := driven(t, implementing(t, writesFiles(t, map[string]string{"alpha/file.txt": "alpha\n"}), []string{"alpha/file.txt"}, nil, nil),
		withCommands(nil, []string{"unit-tests"}, cmds))
	run := p.create(planBytes(t, independentPlan(phase1)))
	id, runDir := run.ID(), p.runDir(run.ID())
	base := headOf(t, p.repo)
	waiting := executeAsync(t, run)

	awaitFifo(t, fifo)
	if err := run.Close(testCtx(t)); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if r := <-waiting; !errors.Is(r.err, ErrClosed) {
		t.Fatalf("the Execute that waited returned %v, want ErrClosed", r.err)
	}
	s := replayed(t, runDir)
	a := implementerOf(t, s, phase1)
	ref := domain.CandidateRef(id, a.ID)
	if got := phaseOf(t, s, phase1).State; got != domain.PhaseStateVerifying {
		t.Fatalf("the Phase is %s after Close, want Verifying: a cancelled job commits nothing", got)
	}
	commit := gitrepo.Git(t, p.repo, "rev-parse", ref)
	tree := gitrepo.Git(t, p.repo, "rev-parse", commit+"^{tree}")
	date := gitrepo.Git(t, p.repo, "log", "-1", "--format=%ct", commit)
	events := len(readEvents(t, runDir))
	if _, err := os.Stat(filepath.Join(runDir, filepath.FromSlash(domain.ScopeReportPath(a.ID, 1)))); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the cancelled job wrote the scope report (%v)", err)
	}

	// The clock moves, so that a second snapshot of the worktree would be another commit.
	p.fc.Advance(5 * time.Minute)
	reopened, _ := p.open(p.engine(), id, OpenParams{})
	s = execute(t, reopened)

	ph := phaseOf(t, s, phase1)
	if ph.State != domain.PhaseStateAccepted || string(ph.Candidate.Commit) != commit || string(ph.Candidate.Tree) != tree {
		t.Fatalf("the Phase is %s with the candidate %+v, want Accepted with the candidate %s of tree %s", ph.State, ph.Candidate, commit, tree)
	}
	if got := gitrepo.Git(t, p.repo, "rev-parse", ref); got != commit {
		t.Errorf("the candidate ref moved from %s to %s", commit, got)
	}
	if got := gitrepo.Git(t, p.repo, "log", "-1", "--format=%ct", commit); got != date || date != fmt.Sprint(pipelineStart.Unix()) {
		t.Errorf("the date of the candidate is %s, want %d: it was not snapshotted again", got, pipelineStart.Unix())
	}
	if refs := candidateRefs(t, p.repo, id); !slices.Equal(refs, []string{ref}) {
		t.Errorf("the candidate refs are %v", refs)
	}
	queued := eventOf[domain.PhaseIntegrationQueued](t, runDir)
	wantPaths := []string{
		domain.ScopeReportPath(a.ID, 2),
		domain.CheckEvidencePath(domain.CandidateCheckDir(a.ID, 2, "unit-tests")),
		domain.CheckEvidencePath(domain.CandidateCheckDir(a.ID, 2, "lint")),
	}
	var gotPaths []string
	for _, r := range queued.Evidence {
		gotPaths = append(gotPaths, r.Path)
	}
	if !slices.Equal(gotPaths, wantPaths) || string(queued.Candidate) != commit {
		t.Fatalf("PhaseIntegrationQueued names the candidate %s with the evidence %v, want %s with %v", queued.Candidate, gotPaths, commit, wantPaths)
	}
	rep := readScopeReport(t, runDir, a.ID, 2)
	if rep.Violation() || rep.Base != base || rep.Head != base || len(rep.Changes) != 1 || rep.Changes[0].Path != "alpha/file.txt" ||
		rep.Changes[0].Status != artifact.ChangeAdded || len(rep.Unreported) != 0 {
		t.Errorf("the rebuilt scope report is %+v", rep)
	}
	ev := readEvidence(t, runDir, domain.CandidateCheckDir(a.ID, 2, "unit-tests"))
	if !ev.Passed() || string(ev.Target.Commit) != commit || string(ev.Target.Tree) != tree {
		t.Errorf("the evidence of the second run is %+v, want a pass on the preserved candidate", ev)
	}
	if first := readEvidenceIfAny(runDir, domain.CandidateCheckDir(a.ID, 1, "unit-tests")); first {
		t.Error("the cancelled run left an evidence record")
	}
	if _, err := os.Stat(filepath.Join(runDir, filepath.FromSlash(domain.CheckLogPath(domain.CandidateCheckDir(a.ID, 1, "unit-tests"), domain.LogStdout)))); err != nil {
		t.Errorf("the log of the cancelled run is gone: %v", err)
	}
	// The verification commits PhaseIntegrationQueued and nothing else of its own; the
	// integration and the completion of the Run follow it.
	after := eventTypes(t, runDir)[events:]
	if want := []domain.EventType{
		domain.EventPhaseIntegrationQueued, domain.EventPhaseIntegrationStarted, domain.EventPhaseAccepted,
		domain.EventFinalVerificationStarted, domain.EventRunCompleted,
	}; !slices.Equal(after, want) {
		t.Errorf("the events committed after the reopen are %v, want %v", after, want)
	}
}

// readEvidenceIfAny reports whether an evidence record exists in the directory.
func readEvidenceIfAny(runDir, dir string) bool {
	_, err := os.Stat(filepath.Join(runDir, filepath.FromSlash(domain.CheckEvidencePath(dir))))
	return err == nil
}

// The run number of a verification round is free for every file that the round writes: a
// scope report that an earlier round finalized, or the directory of its checks, takes the
// number, and so does a log; a round with no check, which creates no log, still gets the
// smallest number whose scope report and check directory are free.
func TestVerifyRoundTakesTheSmallestNumberThatIsFreeForEveryFile(t *testing.T) {
	const attempt domain.AttemptID = "attempt-aaaaaaaaaaaaaa01"
	check := func(run int) string { return domain.CandidateCheckDir(attempt, run, "unit-tests") }
	taken := func(l *loop) func(int) (bool, error) {
		return func(run int) (bool, error) { return l.verifyRunTaken(attempt, run) }
	}
	write := func(t *testing.T, l *loop, rel string) {
		t.Helper()
		if _, err := l.store.WriteArtifact(rel, []byte("{}\n")); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("nothing is taken in a new Run", func(t *testing.T) {
		l := bareLoop(t)
		for run := 1; run <= 3; run++ {
			if used, err := l.verifyRunTaken(attempt, run); err != nil || used {
				t.Errorf("verifyRunTaken(%d) = %v, %v, want free", run, used, err)
			}
		}
		run, logs, err := l.createRoundLogs(nil, taken(l))
		if err != nil || run != 1 || len(logs) != 0 {
			t.Errorf("a round with no check: %d, %d logs, %v, want number 1", run, len(logs), err)
		}
	})
	t.Run("a scope report takes its number, with or without checks", func(t *testing.T) {
		l := bareLoop(t)
		write(t, l, domain.ScopeReportPath(attempt, 1))
		write(t, l, domain.ScopeReportPath(attempt, 2))
		if used, err := l.verifyRunTaken(attempt, 2); err != nil || !used {
			t.Errorf("verifyRunTaken(2) = %v, %v, want taken", used, err)
		}
		run, logs, err := l.createRoundLogs(nil, taken(l))
		if err != nil || run != 3 || len(logs) != 0 {
			t.Errorf("a round with no check: %d, %d logs, %v, want number 3", run, len(logs), err)
		}
		run, logs, err = l.createRoundLogs([]func(int) string{check}, taken(l))
		if err != nil || run != 3 || len(logs) != 1 || logs[0].dir != check(3) {
			t.Fatalf("a round with a check: %d, %d logs, %v, want number 3", run, len(logs), err)
		}
		logs[0].close()
	})
	t.Run("the directory of the checks takes the number, whatever the check", func(t *testing.T) {
		l := bareLoop(t)
		other := func(run int) string { return domain.CandidateCheckDir(attempt, run, "other-check") }
		_, logs, err := l.createRoundLogs([]func(int) string{other}, taken(l)) // round 1 leaves only logs
		if err != nil {
			t.Fatal(err)
		}
		logs[0].close()
		if used, err := l.verifyRunTaken(attempt, 1); err != nil || !used {
			t.Errorf("verifyRunTaken(1) = %v, %v, want taken by the logs of another check", used, err)
		}
		run, logs, err := l.createRoundLogs([]func(int) string{check}, taken(l))
		if err != nil || run != 2 {
			t.Fatalf("the next round: %d, %v, want number 2", run, err)
		}
		logs[0].close()
	})
	t.Run("another Attempt's evidence does not take a number", func(t *testing.T) {
		l := bareLoop(t)
		write(t, l, domain.ScopeReportPath("attempt-aaaaaaaaaaaaaa02", 1))
		if used, err := l.verifyRunTaken(attempt, 1); err != nil || used {
			t.Errorf("verifyRunTaken(1) = %v, %v, want free", used, err)
		}
	})
	t.Run("an error of the probe is returned and creates nothing", func(t *testing.T) {
		l := bareLoop(t)
		boom := errors.New("the probe failed")
		_, _, err := l.createRoundLogs([]func(int) string{check}, func(int) (bool, error) { return false, boom })
		if !errors.Is(err, boom) {
			t.Errorf("createRoundLogs: %v, want the error of the probe", err)
		}
		if _, err := os.Stat(filepath.Join(l.store.Dir(), "attempts")); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("something was created: %v", err)
		}
	})
}

// A verification round that crashed after it finalized the scope report, and before it
// committed the event that refers to it, leaves that file at run number 1. The next
// Execute verifies under 0002 and leaves 0001 as it was, byte for byte; the candidate that
// the crashed round snapshotted is reused. The Phase has no mandatory check, so the
// round creates no log that could take the number.
func TestVerifyRoundThatCrashedAfterTheScopeReportLeavesItsNumberTaken(t *testing.T) {
	var p *pipeline
	rt := implementing(t, writesFiles(t, map[string]string{"alpha/file.txt": "alpha\n"}), []string{"alpha/file.txt"}, nil, nil)
	// The scope report is the first artifact that the verification finalizes: the crash is
	// injected when the directory of the first scope report has been synced, which is the
	// point at which the artifact is durable and no event refers to it.
	p = newPipeline(t, rt, func(o *Options) {
		o.Faults = func(cp storage.CrashPoint) bool {
			if cp != storage.CrashArtifactDirSynced {
				return false
			}
			found, _ := filepath.Glob(filepath.Join(p.root, "runs", "*", "attempts", "*", "evidence", "*", "scope.json"))
			return len(found) > 0
		}
	})
	p.cfg = pipelineConfig(t, withCommands(nil, nil, nil))
	plan := samplePlan(func(pl *artifact.Plan) {
		pl.Phases = pl.Phases[:1]
		pl.Phases[0].VerificationRefs = []string{}
	})
	run := p.create(planBytes(t, plan))
	id, runDir := run.ID(), p.runDir(run.ID())

	_, err := run.Execute(testCtx(t))
	requireIs(t, err, ErrRunFailed)
	requireIs(t, err, storage.ErrInjectedCrash)
	if err := run.Close(testCtx(t)); err != nil {
		t.Fatalf("Close after the crash: %v", err)
	}

	s := replayed(t, runDir)
	a := implementerOf(t, s, phase1)
	if got := phaseOf(t, s, phase1).State; got != domain.PhaseStateVerifying {
		t.Fatalf("the Phase is %s after the crash, want Verifying: the event was never committed", got)
	}
	first := filepath.Join(runDir, filepath.FromSlash(domain.ScopeReportPath(a.ID, 1)))
	crashed := readFileOf(t, first)
	if rep := readScopeReport(t, runDir, a.ID, 1); rep.Violation() || len(rep.Changes) != 1 {
		t.Fatalf("the crashed round left the report %+v", rep)
	}
	ref := domain.CandidateRef(id, a.ID)
	commit := gitrepo.Git(t, p.repo, "rev-parse", ref)
	events := len(readEvents(t, runDir))

	p.fc.Advance(5 * time.Minute) // a second snapshot would be another commit
	reopened, _ := p.open(p.engine(), id, OpenParams{})
	s = execute(t, reopened)

	ph := phaseOf(t, s, phase1)
	if ph.State != domain.PhaseStateAccepted || string(ph.Candidate.Commit) != commit {
		t.Fatalf("the Phase is %s with the candidate %+v, want Accepted with the candidate %s of the crashed round", ph.State, ph.Candidate, commit)
	}
	queued := eventOf[domain.PhaseIntegrationQueued](t, runDir)
	if len(queued.Evidence) != 1 || queued.Evidence[0].Path != domain.ScopeReportPath(a.ID, 2) {
		t.Errorf("the evidence is %+v, want only the scope report at run 0002", queued.Evidence)
	}
	if got := readFileOf(t, first); got != crashed {
		t.Errorf("the scope report of the crashed round changed:\n%s\nwas:\n%s", got, crashed)
	}
	if rep := readScopeReport(t, runDir, a.ID, 2); rep.Violation() || len(rep.Changes) != 1 || rep.Changes[0].Path != "alpha/file.txt" {
		t.Errorf("the report of the second round is %+v", rep)
	}
	if got := gitrepo.Git(t, p.repo, "rev-parse", ref); got != commit {
		t.Errorf("the candidate ref moved from %s to %s", commit, got)
	}
	// The verification commits PhaseIntegrationQueued and nothing else of its own; the
	// integration and the completion of the Run follow it.
	after := eventTypes(t, runDir)[events:]
	if want := []domain.EventType{
		domain.EventPhaseIntegrationQueued, domain.EventPhaseIntegrationStarted, domain.EventPhaseAccepted,
		domain.EventFinalVerificationStarted, domain.EventRunCompleted,
	}; !slices.Equal(after, want) {
		t.Errorf("the events committed after the reopen are %v, want %v", after, want)
	}
}

// An event holds at most 256 references to evidence, the scope report included: a Phase with
// more mandatory checks than that cannot be verified. PlanValidation refuses such a plan before
// anything is created for it (no Implementer, no check logs, no candidate); startVerify keeps the
// same bound for a plan that another engine accepted, and stops the dispatch with
// missing_environment (TestSuspensionNamesThePhasesWhoseVerificationStopped).
func TestVerifyTooManyMandatoryChecksBlocksTheRun(t *testing.T) {
	cmds := map[string]config.Command{}
	var names []string
	for i := range maxEventEvidence {
		name := fmt.Sprintf("check-%03d", i)
		cmds[name] = shell("exit 0")
		names = append(names, name)
	}
	p := driven(t, implementing(t, nil, nil, nil, nil), withCommands(nil, names, cmds))
	run := p.create(planBytes(t, independentPlan(phase1)))
	runDir := p.runDir(run.ID())

	s := execute(t, run)

	sus := suspension(t, s)
	if s.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonNeedsUser || sus.ResumeState != domain.RunStatePlanValidation ||
		!strings.Contains(sus.Detail, "mandatory checks") {
		t.Fatalf("the Run is %s with %+v, want Blocked with needs_user at PlanValidation naming the checks", s.Run.State, sus)
	}
	if n := len(attemptsOfRole(s, domain.RoleImplementer)); n != 0 {
		t.Errorf("%d Implementer Attempts, want none: the plan is refused before the Phase is dispatched", n)
	}
	if refs := candidateRefs(t, p.repo, run.ID()); refs != nil {
		t.Errorf("the candidate refs are %v, want none", refs)
	}
	if _, err := os.Stat(filepath.Join(runDir, "attempts")); err == nil {
		entries, _ := os.ReadDir(filepath.Join(runDir, "attempts"))
		for _, e := range entries {
			if _, err := os.Stat(filepath.Join(runDir, "attempts", e.Name(), "evidence")); err == nil {
				t.Errorf("the evidence directory of the Attempt %s exists, want nothing created", e.Name())
			}
		}
	}
}

// While dispatch is stopped (a missing environment waits to be reported), the verification
// of a Verifying Phase does not start: otherwise a Git failure would start the same job again
// and again.
func TestVerifyDoesNotStartWhileDispatchIsStopped(t *testing.T) {
	fifo := newFifo(t)
	cmds := map[string]config.Command{"unit-tests": inPhaseWorktrees(fmt.Sprintf("echo up > '%s'; exec sleep 3600", fifo))}
	p := driven(t, implementing(t, nil, nil, nil, nil), withCommands(nil, []string{"unit-tests"}, cmds))
	run := p.create(planBytes(t, independentPlan(phase1)))
	waiting := executeAsync(t, run)
	awaitFifo(t, fifo)
	if err := run.Close(testCtx(t)); err != nil {
		t.Fatalf("Close: %v", err)
	}
	<-waiting
	l := p.loopOf(run)
	rev, _ := l.state.CurrentRevision()
	if got := phaseOf(t, l.state, phase1).State; got != domain.PhaseStateVerifying {
		t.Fatalf("the Phase is %s, want Verifying", got)
	}

	l.sched.environment = &environmentStop{detail: "setup failed in phase-02"}
	if l.stepVerify(rev) || l.job != nil || l.active != 0 || l.sched.verify != nil {
		t.Error("the verification started while dispatch was stopped")
	}
	// A Phase that is Verifying with nothing that runs for it is stuck, which the idle
	// handling reports (it is not hidden as in flight).
	l.sched.environment = nil
	detail, stuck := l.noProgress(rev)
	if !stuck || !strings.Contains(detail, "phase-01 Verifying") {
		t.Errorf("noProgress = %q, %v, want a stuck Run naming phase-01 Verifying", detail, stuck)
	}
}
