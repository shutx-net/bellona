package domain

import (
	"errors"
	"fmt"
	"path"
	"strings"
	"testing"
)

func TestCommitIDAndTreeIDValidate(t *testing.T) {
	sha1 := strings.Repeat("0123456789abcdef", 2) + "01234567" // 40 digits
	sha256 := strings.Repeat("0123456789abcdef", 4)            // 64 digits
	valid := []string{sha1, sha256, strings.Repeat("a", 40), strings.Repeat("0", 64)}
	invalid := []string{
		"",
		strings.Repeat("a", 39),
		strings.Repeat("a", 41),
		strings.Repeat("a", 63),
		strings.Repeat("a", 65),
		strings.Repeat("A", 40), // upper case
		strings.Repeat("a", 39) + "G",
		strings.Repeat("a", 39) + "g",
		strings.Repeat("a", 40) + "\n",
		"\n" + strings.Repeat("a", 40),
		" " + strings.Repeat("a", 40),
		strings.Repeat("a", 40) + " ",
		"HEAD",
		"refs/heads/main",
		strings.Repeat("a", 80),
		strings.Repeat("a", 20) + "\x00" + strings.Repeat("a", 19),
	}
	for _, s := range valid {
		if err := CommitID(s).Validate(); err != nil {
			t.Errorf("CommitID(%q).Validate() = %v", s, err)
		}
		if err := TreeID(s).Validate(); err != nil {
			t.Errorf("TreeID(%q).Validate() = %v", s, err)
		}
		if CommitID(s).String() != s || TreeID(s).String() != s {
			t.Errorf("String() changed %q", s)
		}
	}
	for _, s := range invalid {
		if err := CommitID(s).Validate(); !errors.Is(err, ErrInvalidID) {
			t.Errorf("CommitID(%q).Validate() = %v, want ErrInvalidID", s, err)
		}
		if err := TreeID(s).Validate(); !errors.Is(err, ErrInvalidID) {
			t.Errorf("TreeID(%q).Validate() = %v, want ErrInvalidID", s, err)
		}
	}
}

func TestBellonaRefNames(t *testing.T) {
	run := RunID("run-0123456789abcdef")
	attempt := AttemptID("attempt-fedcba9876543210")
	if got, want := IntegrationRef(run), "refs/bellona/runs/run-0123456789abcdef/integration"; got != want {
		t.Errorf("IntegrationRef = %q, want %q", got, want)
	}
	if got, want := CandidateRef(run, attempt), "refs/bellona/runs/run-0123456789abcdef/candidates/attempt-fedcba9876543210"; got != want {
		t.Errorf("CandidateRef = %q, want %q", got, want)
	}
	for _, ref := range []string{IntegrationRef(run), CandidateRef(run, attempt)} {
		if !strings.HasPrefix(ref, BellonaRefPrefix) {
			t.Errorf("%q does not start with %q", ref, BellonaRefPrefix)
		}
		if strings.HasPrefix(ref, "refs/heads/") || strings.HasPrefix(ref, "refs/tags/") {
			t.Errorf("%q names a user branch or tag", ref)
		}
	}
	if BellonaRefPrefix != "refs/bellona/runs/" {
		t.Errorf("BellonaRefPrefix = %q", BellonaRefPrefix)
	}
}

func TestValidateCommandName(t *testing.T) {
	for _, name := range []string{
		"a", "0", "lint", "go.test-1_x", "unit", "9lives", "a.b", "a_b", "a-b", "scope.json",
		strings.Repeat("a", 64),
	} {
		if err := ValidateCommandName(name); err != nil {
			t.Errorf("ValidateCommandName(%q) = %v", name, err)
		}
	}
	tooLong := strings.Repeat("a", 65)
	for _, name := range []string{
		"", "Lint", "-x", ".x", "_x", "a/b", "a b", "a\n", "\na", "a\x00", "é", "A", "x$", "a*", tooLong,
		strings.Repeat("a", 500),
	} {
		err := ValidateCommandName(name)
		if !errors.Is(err, ErrInvalidCommandName) {
			t.Errorf("ValidateCommandName(%q) = %v, want ErrInvalidCommandName", name, err)
			continue
		}
		if len(err.Error()) > 300 {
			t.Errorf("the error for a name of %d bytes is %d bytes long", len(name), len(err.Error()))
		}
	}
	if CommandNamePattern != `^[a-z0-9][a-z0-9._-]{0,63}$` {
		t.Errorf("CommandNamePattern = %q", CommandNamePattern)
	}
}

func TestM1bLayoutPaths(t *testing.T) {
	id := AttemptID("attempt-0123456789abcdef")
	checks := []struct{ got, want string }{
		{PlanInputPath, "definitions/plan.json"},
		{CancelRequestPath, "cancel-request.json"},
		{VerificationDir, "verification"},
		{AttemptInputPath(id), "attempts/attempt-0123456789abcdef/input.json"},
		{ScopeReportPath(id, 1), "attempts/attempt-0123456789abcdef/evidence/0001/scope.json"},
		{ScopeReportPath(id, 42), "attempts/attempt-0123456789abcdef/evidence/0042/scope.json"},
		{CandidateCheckDir(id, 1, "unit"), "attempts/attempt-0123456789abcdef/evidence/0001/checks/unit"},
		{CandidateSetupDir(id, 1, "deps"), "attempts/attempt-0123456789abcdef/evidence/0001/setup/deps"},
		{CandidateSetupDir(id, 42, "go.mod_download"), "attempts/attempt-0123456789abcdef/evidence/0042/setup/go.mod_download"},
		{CheckEvidencePath(CandidateSetupDir(id, 1, "deps")), "attempts/attempt-0123456789abcdef/evidence/0001/setup/deps/evidence.json"},
		{CheckLogPath(CandidateSetupDir(id, 1, "deps"), LogStderr), "attempts/attempt-0123456789abcdef/evidence/0001/setup/deps/stderr.log"},
		{BaselineCheckDir(1, "unit"), "verification/baseline/0001/unit"},
		{BaselineCheckDir(12, "go.test"), "verification/baseline/0012/go.test"},
		{FinalCheckDir(3, "lint"), "verification/final/0003/lint"},
		{SetupDir(IntegrationWorktree, 1, "deps"), "verification/setup/integration/0001/deps"},
		{SetupDir(FinalWorktree, 2, "deps"), "verification/setup/final/0002/deps"},
		{SetupDir(PhaseWorktree(1, "phase-01"), 1, "deps"), "verification/setup/rev-0001/phase-01/0001/deps"},
		{CheckEvidencePath(BaselineCheckDir(1, "unit")), "verification/baseline/0001/unit/evidence.json"},
		{CheckLogPath(BaselineCheckDir(1, "unit"), LogStdout), "verification/baseline/0001/unit/stdout.log"},
		{CheckLogPath(BaselineCheckDir(1, "unit"), LogStderr), "verification/baseline/0001/unit/stderr.log"},
		{IntegrationWorktree, "integration"},
		{FinalWorktree, "final"},
		{PhaseWorktree(1, "phase-01"), "rev-0001/phase-01"},
		{PhaseWorktree(12, "a.b_c-d"), "rev-0012/a.b_c-d"},
		{VerifyWorktree(1, "phase-01"), "verify/rev-0001/phase-01"},
		{VerifyWorktree(12, "a.b_c-d"), "verify/rev-0012/a.b_c-d"},
		{RoundWorktree(VerifyWorktree(1, "phase-01"), 1), "verify/rev-0001/phase-01/0001"},
		{RoundWorktree(VerifyWorktree(9999, "phase-01"), 9999), "verify/rev-9999/phase-01/9999"},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("got %q, want %q", c.got, c.want)
		}
	}
}

// TestM1bLayoutPathsForTheLongestNames checks that every new Run-relative path
// is a valid Run path, and within MaxPathBytes, for the longest Attempt ID,
// Phase ID and command name.
func TestM1bLayoutPathsForTheLongestNames(t *testing.T) {
	id := AttemptID("attempt-ffffffffffffffff")
	phase := PhaseID(strings.Repeat("p", 64))
	command := strings.Repeat("c", 64)
	if err := phase.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := ValidateCommandName(command); err != nil {
		t.Fatal(err)
	}
	dirs := []string{
		CandidateCheckDir(id, 9999, command),
		CandidateSetupDir(id, 9999, command),
		BaselineCheckDir(9999, command),
		FinalCheckDir(9999, command),
		SetupDir(IntegrationWorktree, 9999, command),
		SetupDir(FinalWorktree, 9999, command),
		SetupDir(PhaseWorktree(9999, phase), 9999, command),
	}
	var paths []string
	for _, dir := range dirs {
		paths = append(paths, dir, CheckEvidencePath(dir), CheckLogPath(dir, LogStdout), CheckLogPath(dir, LogStderr))
	}
	paths = append(paths, PlanInputPath, CancelRequestPath, VerificationDir, AttemptInputPath(id), ScopeReportPath(id, 9999))
	for _, p := range paths {
		if err := ValidateRunPath(p); err != nil {
			t.Errorf("layout path %q is not a valid Run path: %v", p, err)
		}
		if len(p) > MaxPathBytes {
			t.Errorf("layout path %q is %d bytes long, the limit is %d", p, len(p), MaxPathBytes)
		}
	}
	// The worktree names are file system names that stay valid for the longest Phase ID.
	if name := PhaseWorktree(9999, phase); len(name) != len("rev-9999/")+64 {
		t.Errorf("PhaseWorktree = %q", name)
	}
	if name := VerifyWorktree(9999, phase); len(name) != len("verify/rev-9999/")+64 {
		t.Errorf("VerifyWorktree = %q", name)
	}
}

// TestVerifyWorktreeNamesTheRoundsOfTheVerificationOfAPhase checks that the
// verification worktrees have a name of their own, apart from the other
// worktrees and from the rounds of the Phase worktree they verify, and that every
// round path is a clean relative path for the longest Phase ID.
func TestVerifyWorktreeNamesTheRoundsOfTheVerificationOfAPhase(t *testing.T) {
	phase := PhaseID(strings.Repeat("p", 64))
	if err := phase.Validate(); err != nil {
		t.Fatal(err)
	}
	names := map[string]string{
		"integration":          IntegrationWorktree,
		"final":                FinalWorktree,
		"phase worktree":       PhaseWorktree(1, "phase-01"),
		"verify worktree":      VerifyWorktree(1, "phase-01"),
		"verify, other phase":  VerifyWorktree(1, "phase-02"),
		"verify, other rev":    VerifyWorktree(2, "phase-01"),
		"phase worktree of 02": PhaseWorktree(1, "phase-02"),
	}
	for a, na := range names {
		for b, nb := range names {
			if a == b {
				continue
			}
			// No name is the prefix of another one, so no round of one worktree can lie
			// inside the directory of another.
			if na == nb || strings.HasPrefix(na+"/", nb+"/") {
				t.Errorf("the name of the %s (%q) equals or lies inside the name of the %s (%q)", a, na, b, nb)
			}
		}
	}
	if got := VerifyWorktree(1, "phase-01"); got != "verify/"+PhaseWorktree(1, "phase-01") {
		t.Errorf("VerifyWorktree = %q, want the Phase worktree name below verify/", got)
	}
	seen := make(map[string]bool)
	for _, name := range []string{VerifyWorktree(1, phase), VerifyWorktree(9999, phase)} {
		for _, round := range []int{1, 2, 999, 9999} {
			got := RoundWorktree(name, round)
			if path.Clean(got) != got || path.IsAbs(got) || strings.HasPrefix(got, "../") || strings.ContainsAny(got, "\\\x00") {
				t.Errorf("RoundWorktree(%q, %d) = %q is not a clean relative path", name, round, got)
			}
			if seen[got] {
				t.Errorf("RoundWorktree(%q, %d) = %q repeats a path", name, round, got)
			}
			seen[got] = true
		}
	}
}

// TestRoundWorktreeNamesOneRoundOfEveryWorktree checks the path of a round for
// each worktree name, the first and the last round, and that the names of phase 1
// are the prefixes and keep their values.
func TestRoundWorktreeNamesOneRoundOfEveryWorktree(t *testing.T) {
	for _, c := range []struct {
		name  string
		round int
		want  string
	}{
		{IntegrationWorktree, 1, "integration/0001"},
		{IntegrationWorktree, 2, "integration/0002"},
		{IntegrationWorktree, 9999, "integration/9999"},
		{FinalWorktree, 1, "final/0001"},
		{FinalWorktree, 2, "final/0002"},
		{FinalWorktree, 9999, "final/9999"},
		{PhaseWorktree(1, "phase-01"), 1, "rev-0001/phase-01/0001"},
		{PhaseWorktree(12, "a.b_c-d"), 345, "rev-0012/a.b_c-d/0345"},
		{PhaseWorktree(9999, "phase-01"), 9999, "rev-9999/phase-01/9999"},
	} {
		got := RoundWorktree(c.name, c.round)
		if got != c.want {
			t.Errorf("RoundWorktree(%q, %d) = %q, want %q", c.name, c.round, got, c.want)
		}
		if !strings.HasPrefix(got, c.name+"/") {
			t.Errorf("%q does not start with the worktree name %q and a slash", got, c.name)
		}
	}
	// The names are the prefixes and keep the values of phase 1.
	for _, c := range []struct{ got, want string }{
		{IntegrationWorktree, "integration"},
		{FinalWorktree, "final"},
		{PhaseWorktree(1, "phase-01"), "rev-0001/phase-01"},
	} {
		if c.got != c.want {
			t.Errorf("the worktree name is %q, want %q", c.got, c.want)
		}
	}
}

// TestRoundWorktreePathsStayRelativeForTheLongestPhaseID checks that every round
// path of the longest Phase ID is a valid relative path in clean form, with
// path.Clean as the judge, so that no file system function is involved, and that
// distinct rounds give distinct paths.
func TestRoundWorktreePathsStayRelativeForTheLongestPhaseID(t *testing.T) {
	phase := PhaseID(strings.Repeat("p", 64))
	if err := phase.Validate(); err != nil {
		t.Fatal(err)
	}
	seen := make(map[string]bool)
	for _, name := range []string{IntegrationWorktree, FinalWorktree, PhaseWorktree(1, phase), PhaseWorktree(9999, phase)} {
		for _, round := range []int{1, 2, 10, 999, 1000, 9998, 9999} {
			got := RoundWorktree(name, round)
			if path.Clean(got) != got || path.IsAbs(got) || got == "." || got == ".." || strings.HasPrefix(got, "../") {
				t.Errorf("RoundWorktree(%q, %d) = %q is not a clean relative path", name, round, got)
			}
			if strings.ContainsAny(got, "\\\x00") {
				t.Errorf("RoundWorktree(%q, %d) = %q holds a backslash or a NUL byte", name, round, got)
			}
			if seen[got] {
				t.Errorf("RoundWorktree(%q, %d) = %q repeats a path", name, round, got)
			}
			seen[got] = true
			// A round is the last four digits, so the round numbers sort as strings.
			if len(got) != len(name)+len("/0000") {
				t.Errorf("RoundWorktree(%q, %d) = %q, want the name, a slash and four digits", name, round, got)
			}
		}
	}
}

func TestCheckPathsAreClassifiedAndReserved(t *testing.T) {
	id := AttemptID("attempt-0123456789abcdef")
	other := AttemptID("attempt-fedcba9876543210")
	dirs := []string{
		CandidateCheckDir(id, 1, "unit"),
		CandidateSetupDir(id, 1, "deps"),
		CandidateSetupDir(other, 9999, "go.mod"),
		BaselineCheckDir(1, "unit"),
		FinalCheckDir(2, "lint"),
		SetupDir(IntegrationWorktree, 1, "deps"),
		SetupDir(PhaseWorktree(1, "phase-01"), 3, "deps"),
		"verification/x/y",
		"attempts/x/evidence/y/checks/z",
		"attempts/x/evidence/y/setup/z",
	}
	for _, dir := range dirs {
		evidence := CheckEvidencePath(dir)
		if !IsCheckEvidencePath(evidence) || IsCheckLogPath(evidence) || IsReservedPath(evidence) {
			t.Errorf("%q: evidence=%v log=%v reserved=%v, want an artifact path",
				evidence, IsCheckEvidencePath(evidence), IsCheckLogPath(evidence), IsReservedPath(evidence))
		}
		for _, name := range []LogName{LogStdout, LogStderr} {
			p := CheckLogPath(dir, name)
			if !IsCheckLogPath(p) || IsCheckEvidencePath(p) || !IsReservedPath(p) || IsTurnLogPath(p) {
				t.Errorf("%q: log=%v evidence=%v reserved=%v turn=%v, want a reserved check log",
					p, IsCheckLogPath(p), IsCheckEvidencePath(p), IsReservedPath(p), IsTurnLogPath(p))
			}
		}
		// The events log is a Turn log only.
		if p := CheckLogPath(dir, LogEvents); IsCheckLogPath(p) || IsReservedPath(p) {
			t.Errorf("%q: the events log of a command is not a check log", p)
		}
	}

	// Look-alikes that are none of the three.
	for _, p := range []string{
		"",
		"evidence.json",
		"stdout.log",
		"verification",
		"verification/evidence.json", // no directory of a run
		"verification/stdout.log",
		"verification/",
		"verification//stdout.log",
		"verification/a//stdout.log",
		"verification/baseline/0001/unit/stdout",
		"verification/baseline/0001/unit/stdout.log.bak",
		"verification/baseline/0001/unit/Stdout.log",
		"verification/baseline/0001/unit/events.jsonl",
		"verification/baseline/0001/unit/evidence.json.bak",
		"verification/baseline/0001/unit/evidence",
		"verification/baseline/0001/unit/Evidence.json",
		"verification2/baseline/0001/unit/stdout.log",
		"Verification/baseline/0001/unit/stdout.log",
		"x/verification/baseline/0001/unit/stdout.log",
		"attempts/" + string(id) + "/evidence/stdout.log", // no run directory
		"attempts/" + string(id) + "/evidence/evidence.json",
		"attempts/" + string(id) + "/evidence",
		"attempts/" + string(id) + "/stdout.log",
		"attempts/" + string(id) + "/turns/0001/stdout.log", // a Turn log
		"attempts/" + string(id) + "/turns/0001/unit/stdout.log",
		"attempts/" + string(id) + "/evidence/0001/unit/stdout.log", // the checks lie below checks/
		"attempts/" + string(id) + "/evidence/0001/unit/evidence.json",
		"attempts/" + string(id) + "/evidence/0001/checks/stdout.log", // no directory of a check
		"attempts/" + string(id) + "/evidence/0001/checks/evidence.json",
		"attempts/" + string(id) + "/evidence/0001/checks",
		"attempts/" + string(id) + "/evidence/0001/check/unit/stdout.log",
		"attempts/" + string(id) + "/evidence/0001/Checks/unit/stdout.log",
		"attempts/" + string(id) + "/evidence/0001/setup/stdout.log", // no directory of a command
		"attempts/" + string(id) + "/evidence/0001/setup/evidence.json",
		"attempts/" + string(id) + "/evidence/0001/setup",
		"attempts/" + string(id) + "/evidence/0001/Setup/deps/stdout.log",
		"attempts/" + string(id) + "/evidence/0001/setups/deps/stdout.log",
		"attempts/" + string(id) + "/evidence/0001/set-up/deps/evidence.json",
		"attempts/" + string(id) + "/evidence/setup/deps/stdout.log", // no run number
		"attempts/" + string(id) + "/evidence/setup/deps/evidence.json",
		"attempts/" + string(id) + "/evidence/0001/setup/deps/events.jsonl",
		"attempts/" + string(id) + "/evidence/0001/setup//stdout.log",
		"attempts/" + string(id) + "/turns/0001/setup/deps/stdout.log",
		"x/attempts/" + string(id) + "/evidence/0001/setup/deps/stdout.log",
		"attempts/" + string(id) + "/evidence/checks/unit/stdout.log", // no run number
		"attempts/" + string(id) + "/evidences/0001/checks/unit/stdout.log",
		"attempts//evidence/0001/checks/unit/stdout.log",
		"attempts/" + string(id) + "/evidence//checks/unit/stdout.log",
		"attempt/" + string(id) + "/evidence/0001/checks/unit/stdout.log",
		"x/attempts/" + string(id) + "/evidence/0001/checks/unit/stdout.log",
		"plans/" + string(id) + "/evidence/0001/checks/unit/stdout.log",
	} {
		if IsCheckLogPath(p) {
			t.Errorf("IsCheckLogPath(%q) = true", p)
		}
		if IsCheckEvidencePath(p) {
			t.Errorf("IsCheckEvidencePath(%q) = true", p)
		}
	}
	// A Turn log stays a Turn log, and is not a check log.
	turnLog := TurnLogPath(id, 1, LogStdout)
	if !IsTurnLogPath(turnLog) || IsCheckLogPath(turnLog) || !IsReservedPath(turnLog) {
		t.Errorf("%q: turn=%v check=%v reserved=%v", turnLog, IsTurnLogPath(turnLog), IsCheckLogPath(turnLog), IsReservedPath(turnLog))
	}

	// The scope report, the Attempt input, the plan input and the evidence of a
	// check or a setup command are artifacts, never reserved.
	for _, p := range []string{
		ScopeReportPath(id, 1), AttemptInputPath(id), PlanInputPath, VerificationDir,
		CheckEvidencePath(BaselineCheckDir(1, "unit")),
		CheckEvidencePath(CandidateCheckDir(id, 1, "unit")),
		CheckEvidencePath(CandidateSetupDir(id, 1, "deps")),
		"verification/baseline/0001/unit", // the directory itself
	} {
		if IsReservedPath(p) {
			t.Errorf("IsReservedPath(%q) = true, want an artifact path", p)
		}
		if err := ValidateRunPath(p); err != nil {
			t.Errorf("%q: %v", p, err)
		}
	}
	if !IsReservedPath(CancelRequestPath) {
		t.Error("the cancellation request is not reserved")
	}
	for _, p := range []string{"cancel-request.json.bak", "a/cancel-request.json", "cancel-request", "cancel-request.json/x"} {
		if IsReservedPath(p) {
			t.Errorf("IsReservedPath(%q) = true", p)
		}
	}

	// IsScopeReportPath accepts exactly the canonical path of its Attempt.
	for _, n := range []int{1, 2, 9, 10, 99, 100, 1000, 4321, 9999} {
		p := ScopeReportPath(id, n)
		if !IsScopeReportPath(id, p) {
			t.Errorf("IsScopeReportPath(%q) = false", p)
		}
		if IsScopeReportPath(other, p) {
			t.Errorf("IsScopeReportPath accepted %q for another Attempt", p)
		}
	}
	for _, p := range []string{
		"",
		ScopeReportPath(id, 0),     // run numbers start at 1
		ScopeReportPath(id, 10000), // five digits
		ScopeReportPath(id, -1),
		"attempts/" + string(id) + "/evidence/1/scope.json",    // not padded
		"attempts/" + string(id) + "/evidence/+001/scope.json", // signed
		"attempts/" + string(id) + "/evidence/0x01/scope.json",
		"attempts/" + string(id) + "/evidence/0001/Scope.json",
		"attempts/" + string(id) + "/evidence/0001/scope.json/x",
		"attempts/" + string(id) + "/evidence/0001/unit/scope.json",
		"attempts/" + string(id) + "/evidence/0001/checks/scope.json", // a check named scope.json
		"attempts/" + string(id) + "/evidence/0001/checks/scope.json/evidence.json",
		"attempts/" + string(id) + "/evidence/0001/scope.json.bak",
		"attempts/" + string(id) + "/evidence/scope.json",
		"attempts/" + string(id) + "/turns/0001/scope.json",
		"x/attempts/" + string(id) + "/evidence/0001/scope.json",
	} {
		if IsScopeReportPath(id, p) {
			t.Errorf("IsScopeReportPath(%q) = true", p)
		}
	}
	// The scope report is not a check evidence record or a log.
	if p := ScopeReportPath(id, 1); IsCheckEvidencePath(p) || IsCheckLogPath(p) {
		t.Errorf("%q is classified as the evidence or a log of a command", p)
	}
}

// TestCandidateSetupAndChecksNeverShareAPath: the setup commands of the
// verification worktree and the checks of the candidate lie in different
// directories of the same run, whatever the names are, and neither collides with
// the scope report.
func TestCandidateSetupAndChecksNeverShareAPath(t *testing.T) {
	for _, id := range []AttemptID{"attempt-0123456789abcdef", "attempt-ffffffffffffffff"} {
		for _, run := range []int{1, 4321, 9999} {
			report := ScopeReportPath(id, run)
			for _, name := range []string{"deps", "unit", "scope.json", "setup", "checks", "evidence.json", "stdout.log", strings.Repeat("c", 64)} {
				setup, check := CandidateSetupDir(id, run, name), CandidateCheckDir(id, run, name)
				if setup == check || strings.HasPrefix(setup, check+"/") || strings.HasPrefix(check, setup+"/") {
					t.Errorf("setup %q and check %q collide", setup, check)
				}
				if setup == report || strings.HasPrefix(setup, report+"/") || strings.HasPrefix(report, setup+"/") {
					t.Errorf("setup %q collides with the scope report %q", setup, report)
				}
				for _, p := range []string{setup, CheckEvidencePath(setup), CheckLogPath(setup, LogStdout), CheckLogPath(setup, LogStderr)} {
					if err := ValidateRunPath(p); err != nil {
						t.Errorf("path %q is not a valid Run path: %v", p, err)
					}
					if len(p) > MaxPathBytes {
						t.Errorf("path %q is %d bytes long, the limit is %d", p, len(p), MaxPathBytes)
					}
					if IsScopeReportPath(id, p) {
						t.Errorf("IsScopeReportPath(%q) = true", p)
					}
				}
				if !IsCheckEvidencePath(CheckEvidencePath(setup)) || IsCheckLogPath(CheckEvidencePath(setup)) || IsReservedPath(CheckEvidencePath(setup)) {
					t.Errorf("the evidence of setup command %q is misclassified", name)
				}
				for _, l := range []LogName{LogStdout, LogStderr} {
					if p := CheckLogPath(setup, l); !IsCheckLogPath(p) || !IsReservedPath(p) || IsCheckEvidencePath(p) {
						t.Errorf("the log %q of setup command %q is misclassified", p, name)
					}
				}
			}
		}
	}
}

// TestACheckNamedScopeJSONDoesNotCollideWithTheScopeReport checks that scope.json
// is a valid command name, and that the directory of a check with that name is a
// path of its own: the checks lie below checks/, the scope report beside it. Both
// stay valid Run paths for the longest Attempt ID and the longest command name,
// and the scope report is never taken for check evidence or a log.
func TestACheckNamedScopeJSONDoesNotCollideWithTheScopeReport(t *testing.T) {
	if err := ValidateCommandName("scope.json"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []AttemptID{"attempt-0123456789abcdef", "attempt-ffffffffffffffff"} {
		for _, run := range []int{1, 2, 4321, 9999} {
			report := ScopeReportPath(id, run)
			for _, check := range []string{"scope.json", "scope", "checks", "evidence.json", "stdout.log", strings.Repeat("c", 64)} {
				dir := CandidateCheckDir(id, run, check)
				if dir == report || strings.HasPrefix(dir, report+"/") || strings.HasPrefix(report, dir+"/") {
					t.Errorf("the directory %q of check %q collides with the scope report %q", dir, check, report)
				}
				for _, p := range []string{dir, CheckEvidencePath(dir), CheckLogPath(dir, LogStdout), CheckLogPath(dir, LogStderr)} {
					if err := ValidateRunPath(p); err != nil {
						t.Errorf("path %q of check %q is not a valid Run path: %v", p, check, err)
					}
					if len(p) > MaxPathBytes {
						t.Errorf("path %q is %d bytes long, the limit is %d", p, len(p), MaxPathBytes)
					}
					if IsScopeReportPath(id, p) {
						t.Errorf("IsScopeReportPath(%q) = true", p)
					}
				}
				if !IsCheckEvidencePath(CheckEvidencePath(dir)) || !IsCheckLogPath(CheckLogPath(dir, LogStdout)) || !IsCheckLogPath(CheckLogPath(dir, LogStderr)) {
					t.Errorf("the files of check %q in %q are not classified as check files", check, dir)
				}
			}
			if err := ValidateRunPath(report); err != nil {
				t.Errorf("scope report path %q is not a valid Run path: %v", report, err)
			}
			if !IsScopeReportPath(id, report) || IsCheckEvidencePath(report) || IsCheckLogPath(report) || IsReservedPath(report) {
				t.Errorf("scope report path %q is misclassified", report)
			}
		}
	}
	// Two different commands never share a directory, and a command never shares
	// one with the scope report of another run.
	id := AttemptID("attempt-0123456789abcdef")
	if CandidateCheckDir(id, 1, "scope.json") == ScopeReportPath(id, 1) || CandidateCheckDir(id, 1, "scope.json") == CandidateCheckDir(id, 1, "scope") {
		t.Error("a check named scope.json shares a path")
	}
}

func TestValidatePhaseGraph(t *testing.T) {
	def := func(id string, deps ...string) PhaseDefinition {
		d := PhaseDefinition{ID: PhaseID(id), DependsOn: []PhaseID{}}
		for _, dep := range deps {
			d.DependsOn = append(d.DependsOn, PhaseID(dep))
		}
		return d
	}
	valid := [][]PhaseDefinition{
		{def("a")},
		{def("a"), def("b")},
		{def("a"), def("b", "a"), def("c", "a"), def("d", "b", "c")},
		{def("d", "b", "c"), def("b", "a"), def("c", "a"), def("a")}, // plan order need not be topological
	}
	for i, phases := range valid {
		if err := ValidatePhaseGraph(phases); err != nil {
			t.Errorf("valid graph %d: %v", i, err)
		}
		// PlanAccepted keeps the same rules.
		if err := checkPhaseGraph("/phases", phases); err != nil {
			t.Errorf("valid graph %d, checkPhaseGraph: %v", i, err)
		}
	}
	many := make([]PhaseDefinition, maxPlanPhases+1)
	for i := range many {
		many[i] = def(fmt.Sprintf("p%03d", i))
	}
	tests := []struct {
		name    string
		phases  []PhaseDefinition
		pointer string
	}{
		{"no phase", nil, "/phases"},
		{"empty list", []PhaseDefinition{}, "/phases"},
		{"too many phases", many, "/phases"},
		{"invalid id", []PhaseDefinition{def("a"), def("-b")}, "/phases/1/id"},
		{"duplicate id", []PhaseDefinition{def("a"), def("b"), def("a")}, "/phases/2/id"},
		{"self dependency", []PhaseDefinition{def("a"), def("b", "b")}, "/phases/1/dependsOn/0"},
		{"unknown dependency", []PhaseDefinition{def("a", "x")}, "/phases/0/dependsOn/0"},
		{"repeated dependency", []PhaseDefinition{def("a"), def("b", "a", "a")}, "/phases/1/dependsOn/1"},
		{"invalid dependency id", []PhaseDefinition{def("a", "-")}, "/phases/0/dependsOn/0"},
		{"two cycle", []PhaseDefinition{def("a", "b"), def("b", "a")}, "/phases/0"},
		{"three cycle behind a root", []PhaseDefinition{def("r"), def("a", "r", "c"), def("b", "a"), def("c", "b")}, "/phases/1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidatePhaseGraph(tt.phases)
			if err == nil {
				t.Fatal("ValidatePhaseGraph accepted the graph")
			}
			if !strings.Contains(err.Error(), tt.pointer) {
				t.Errorf("the error does not name %s: %v", tt.pointer, err)
			}
			if want := checkPhaseGraph("/phases", tt.phases); want == nil || want.Error() != err.Error() {
				t.Errorf("ValidatePhaseGraph and checkPhaseGraph disagree: %v and %v", err, want)
			}
		})
	}
}
