package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/engine"
	"github.com/shutx-net/bellona/internal/projection"
)

// The commands that read a Run, status, inspect and logs, take no lock and write
// nothing (SPEC §15.1): they work while another process executes the Run, and
// they show the Run as of its last complete journal record. The output is plain
// text, one fact per line as "key: value". A key may hold a name ("phase
// phase-01: Accepted"), so that every line is complete by itself and a person can
// search the output with grep. A value of several lines continues on lines that
// start with two spaces.

// runIDArgument validates the run ID that a command takes.
func runIDArgument(d deps, command, arg string) (domain.RunID, int, bool) {
	id := domain.RunID(arg)
	if err := id.Validate(); err != nil {
		return "", usageError(d, fmt.Sprintf("%s: %q is not a run ID: %v", command, arg, err)), false
	}
	return id, 0, true
}

// newReadEngine builds the engine of the commands that need no runtime: the state
// root, and Git when git is not empty (inspect asks Git what a worktree holds).
func newReadEngine(d deps, git string) (*engine.Engine, error) {
	stateRoot, err := engine.StateRoot(d.getenv)
	if err != nil {
		return nil, err
	}
	opts := engine.Options{StateRoot: stateRoot}
	if git != "" {
		opts.GitPath = git
		opts.GitEnv = d.environ()
	}
	return engine.New(opts)
}

// cmdStatus is bellona status <run-id>.
func cmdStatus(args []string, d deps) int {
	flags := newFlagSet("status", d)
	positional, status, done := parsed(flags, args)
	if done {
		return status
	}
	if len(positional) != 1 {
		return usageError(d, "status needs exactly one argument, the run ID")
	}
	id, status, ok := runIDArgument(d, "status", positional[0])
	if !ok {
		return status
	}
	eng, err := newReadEngine(d, "")
	if err != nil {
		return fail(d, err)
	}
	view, err := eng.Read(context.Background(), id)
	if err != nil {
		return failf(d, "status %s: %w", id, err)
	}
	out := &printer{w: d.stdout}
	writeStatus(out, view)
	if out.err != nil {
		return fail(d, out.err)
	}
	return exitOK
}

// cmdInspect is bellona inspect <run-id> [--git <path>].
func cmdInspect(args []string, d deps) int {
	flags := newFlagSet("inspect", d)
	var gitFlag string
	flags.StringVar(&gitFlag, "git", "", "the Git executable (default: git on PATH)")
	positional, status, done := parsed(flags, args)
	if done {
		return status
	}
	if len(positional) != 1 {
		return usageError(d, "inspect needs exactly one argument, the run ID")
	}
	id, status, ok := runIDArgument(d, "inspect", positional[0])
	if !ok {
		return status
	}
	if visited(flags)["git"] && gitFlag == "" {
		return usageError(d, "--git needs a value")
	}
	// Git tells what a worktree holds. Without it the worktrees are still listed,
	// and each one says why its changes are not known.
	wd, err := d.getwd()
	if err != nil {
		return failf(d, "the working directory: %w", err)
	}
	git, err := executable(d, wd, "git", gitFlag)
	if err != nil {
		note(d, "%v; the worktrees are listed without what they hold", err)
		git = ""
	}
	eng, err := newReadEngine(d, git)
	if err != nil {
		return fail(d, err)
	}
	in, err := eng.Inspect(context.Background(), id)
	if err != nil {
		return failf(d, "inspect %s: %w", id, err)
	}
	out := &printer{w: d.stdout}
	writeInspection(out, in)
	if out.err != nil {
		return fail(d, out.err)
	}
	return exitOK
}

// cmdLogs is bellona logs <run-id> [<path>]: without a path it lists every log of
// the Run with its size, and with one of the listed paths it prints that log.
func cmdLogs(args []string, d deps) int {
	flags := newFlagSet("logs", d)
	positional, status, done := parsed(flags, args)
	if done {
		return status
	}
	if len(positional) < 1 || len(positional) > 2 {
		return usageError(d, "logs needs the run ID and, to print one log, its path as the list shows it")
	}
	id, status, ok := runIDArgument(d, "logs", positional[0])
	if !ok {
		return status
	}
	eng, err := newReadEngine(d, "")
	if err != nil {
		return fail(d, err)
	}
	in, err := eng.Inspect(context.Background(), id)
	if err != nil {
		return failf(d, "logs %s: %w", id, err)
	}
	if len(positional) == 1 {
		out := &printer{w: d.stdout}
		for _, l := range in.Logs {
			out.kv(l.Path, strconv.FormatInt(l.Size, 10)+" bytes")
		}
		if out.err != nil {
			return fail(d, out.err)
		}
		return exitOK
	}
	want := path.Clean(positional[1])
	for _, l := range in.Logs {
		if l.Path != want {
			continue
		}
		// Only a path that the list holds is opened, and it is opened inside the
		// Run directory, so that a link in it cannot lead out of it.
		f, err := os.OpenInRoot(in.Dir, l.Path)
		if err != nil {
			return failf(d, "open the log %s: %w", l.Path, err)
		}
		_, err = io.Copy(d.stdout, f)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return failf(d, "print the log %s: %w", l.Path, err)
		}
		return exitOK
	}
	return failf(d, "run %s has no log %q; bellona logs %s lists them", id, positional[1], id)
}

// cmdCancel is bellona cancel <run-id>. When another process executes the Run it
// asks that process, through the request file in the Run directory, to cancel it;
// when nobody holds the Run (it is suspended, or its process is gone) it takes
// the lock and records the cancellation itself (R-CLI-08).
func cmdCancel(args []string, d deps) int {
	flags := newFlagSet("cancel", d)
	positional, status, done := parsed(flags, args)
	if done {
		return status
	}
	if len(positional) != 1 {
		return usageError(d, "cancel needs exactly one argument, the run ID")
	}
	id, status, ok := runIDArgument(d, "cancel", positional[0])
	if !ok {
		return status
	}
	eng, err := newReadEngine(d, "")
	if err != nil {
		return fail(d, err)
	}
	outcome, err := eng.Cancel(context.Background(), id)
	switch {
	case errors.Is(err, engine.ErrTerminal):
		return failf(d, "run %s is already finished, so it cannot be cancelled: %w", id, err)
	case err != nil && outcome != engine.Cancelled:
		return failf(d, "cancel %s: %w", id, err)
	case err != nil:
		fail(d, err) // cancelled, but releasing the Run failed
	}
	out := &printer{w: d.stdout}
	out.kv("run", string(id))
	switch outcome {
	case engine.CancelRequested:
		out.kv("cancel", "requested: another process holds the Run; it cancels the Run when it next looks into the Run directory, which it does about once a second")
	default:
		out.kv("cancel", "recorded: no process held the Run, so the cancellation was committed directly, and the state is now Cancelled")
	}
	if out.err != nil {
		return fail(d, out.err)
	}
	if err != nil {
		return exitError
	}
	return exitOK
}

// when formats a time for the output: UTC, to the second.
func when(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// orDash returns s, or "-" for an empty value, so that a key=value field is never
// empty.
func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// currentSuspension returns the suspension that holds the Run: the top of the stack
// of a suspended Run. A Run that is not suspended has none.
func currentSuspension(st projection.State) (projection.Suspension, bool) {
	if !st.Run.State.Suspended() || len(st.Run.Suspensions) == 0 {
		return projection.Suspension{}, false
	}
	return st.Run.Suspensions[len(st.Run.Suspensions)-1], true
}

// writeStatus prints what status shows: the state of the Run, the reason and the
// detail of the suspension that holds it, each Phase of the current plan with its
// state, and for a Completed Run the final integration commit and the ref that
// holds it.
func writeStatus(p *printer, v engine.View) {
	st := v.State
	p.kv("run", string(v.RunID))
	p.kv("state", string(st.Run.State))
	if s, ok := currentSuspension(st); ok {
		p.kv("reason", string(s.Reason))
		if s.Detail != "" {
			p.kv("detail", s.Detail)
		}
	}
	if st.Run.State == domain.RunStateCancelled && st.Run.CancelReason != "" {
		p.kv("cancel reason", string(st.Run.CancelReason))
	}
	p.kv("created", when(st.Run.CreatedAt))
	p.kv("updated", when(st.Run.UpdatedAt))
	if root := v.Manifest.Repository.Root; root != "" {
		p.kv("repository", root)
	}
	if rev, ok := st.CurrentRevision(); ok {
		p.kv("plan revision", strconv.Itoa(rev.Number))
		for _, ph := range rev.Phases {
			state := string(ph.State)
			if ph.State == domain.PhaseStateRecovering && ph.RecoveryCause != "" {
				state += " (" + string(ph.RecoveryCause) + ")"
			}
			p.kv("phase "+string(ph.ID), state)
		}
	}
	if st.Run.State == domain.RunStateCompleted {
		p.kv("final commit", string(st.Run.IntegrationHead))
		p.kv("integration ref", v.Manifest.Repository.IntegrationRef)
	}
}

// writeSummary prints what run and resume end with: the status, and what to do
// next. For a Completed Run it shows the ordinary Git command that applies the
// result, which is how this milestone delivers it (R-INT-12): Bellona moves only
// its own ref and never a branch of the user.
func writeSummary(p *printer, v engine.View) {
	writeStatus(p, v)
	repo := v.Manifest.Repository
	switch v.State.Run.State {
	case domain.RunStateCompleted:
		p.kv("apply", "git merge "+repo.IntegrationRef)
		p.kv("apply in", repo.Root+", on the branch that should receive the work")
	case domain.RunStateBlocked:
		id := string(v.RunID)
		s, _ := currentSuspension(v.State)
		switch s.Reason {
		case domain.SuspendReasonNoProgress:
			p.kv("next", "this milestone neither retries nor replans a failed Phase; bellona inspect "+id+" shows why, and bellona cancel "+id+" ends the Run")
		case domain.SuspendReasonLimitReached:
			p.kv("next", "a limit of the Run is used up, and a policy amendment (resume --amend) arrives in M3; bellona cancel "+id+" ends the Run")
		default:
			p.kv("next", "fix the cause, then run: bellona resume "+id)
		}
	case domain.RunStateRecoveryRequired:
		id := string(v.RunID)
		p.kv("next", "the Run needs reconciliation (an Attempt or an integration has an uncertain outcome, or the integration ref moved); this milestone cannot resume it (the reconciliation is M3); bellona inspect "+id+" shows the cause, and bellona cancel "+id+" ends the Run when no Attempt has an uncertain outcome")
	}
}

// writeInspection prints what inspect shows: the status, the repository record,
// the Attempts, the candidates, the integrations, the evidence with its result and
// every worktree round, with the ones that hold work that nothing preserves
// marked, because removing such a worktree loses work (R-WS-07): a commit that no
// ref of Bellona reaches (head-preserved=no), or changed paths that no candidate
// holds (listed as "unpreserved:" lines).
func writeInspection(p *printer, in engine.Inspection) {
	writeStatus(p, in.View)
	st := in.State
	repo := in.Manifest.Repository
	if repo.Root != "" {
		p.kv("base commit", string(repo.BaseCommit))
		if repo.BaseRef != "" {
			p.kv("base ref", repo.BaseRef)
		}
		p.kv("base dirty", strconv.FormatBool(repo.Dirty))
		if st.Run.State != domain.RunStateCompleted {
			p.kv("integration ref", repo.IntegrationRef)
		}
		if st.Run.IntegrationHead != "" && st.Run.State != domain.RunStateCompleted {
			p.kv("integration head", string(st.Run.IntegrationHead))
		}
		p.kv("workspace root", repo.WorkspaceRoot)
	}
	for _, a := range st.Attempts {
		fields := []string{
			"role=" + string(a.Role),
			"phase=" + orDash(string(a.PhaseID)),
			"state=" + string(a.State),
			"session=" + orDash(string(a.SessionID)),
		}
		if a.Outcome != "" {
			fields = append(fields, "outcome="+string(a.Outcome))
		}
		if a.ErrorClass != "" {
			fields = append(fields, "error="+string(a.ErrorClass))
		}
		p.kv("attempt "+string(a.ID), strings.Join(fields, " "))
	}
	// A candidate that was queued for integration is in the state. One whose checks
	// failed is not, but its ref anchors it and the worktree of its Attempt names it.
	listed := map[domain.CommitID]bool{}
	if rev, ok := st.CurrentRevision(); ok {
		for _, ph := range rev.Phases {
			if ph.Candidate.Commit != "" {
				listed[ph.Candidate.Commit] = true
				p.kv("candidate "+string(ph.ID), fmt.Sprintf("commit=%s tree=%s base=%s attempt=%s",
					ph.Candidate.Commit, ph.Candidate.Tree, ph.Candidate.Base, ph.Candidate.AttemptID))
			}
		}
	}
	for _, w := range in.Worktrees {
		if a, ok := st.Attempt(w.AttemptID); ok && w.Candidate != "" && !listed[w.Candidate] {
			listed[w.Candidate] = true
			p.kv("candidate "+string(a.PhaseID), fmt.Sprintf("commit=%s attempt=%s (not queued for integration)", w.Candidate, a.ID))
		}
	}
	for _, i := range st.Run.Integrations {
		p.kv("integrated "+string(i.PhaseID), fmt.Sprintf("commit=%s attempt=%s", i.Commit, i.AttemptID))
	}
	for _, e := range in.Evidence {
		if e.Err != "" {
			p.kv("evidence "+e.Path, "error="+e.Err)
			continue
		}
		exit := "-"
		if e.ExitCode != nil {
			exit = strconv.Itoa(*e.ExitCode)
		}
		result := "failed"
		if e.Passed {
			result = "passed"
		}
		p.kv("evidence "+e.Path, fmt.Sprintf("kind=%s command=%s commit=%s phase=%s outcome=%s exit=%s result=%s",
			e.Kind, e.Command, e.Target.Commit, orDash(string(e.Target.PhaseID)), e.Outcome, exit, result))
	}
	for _, w := range in.Worktrees {
		name := domain.RoundWorktree(w.Name, w.Round)
		fields := []string{
			"exists=" + yesNo(w.Exists),
			"head=" + orDash(string(w.Head)),
			"head-preserved=" + headPreserved(w),
			"changes=" + strconv.Itoa(len(w.Changes)),
			"unpreserved=" + yesNo(w.Unpreserved),
		}
		if w.AttemptID != "" {
			fields = append(fields, "attempt="+string(w.AttemptID))
		}
		if w.Candidate != "" {
			fields = append(fields, "candidate="+string(w.Candidate))
		}
		fields = append(fields, "path="+w.Path)
		p.kv("worktree "+name, strings.Join(fields, " "))
		for _, c := range w.Changes {
			p.f("  change: %s %s\n", c.Status, c.Path)
		}
		for _, path := range w.UnpreservedPaths {
			p.f("  unpreserved: %s\n", path)
		}
		for _, warning := range worktreeWarnings(w) {
			p.f("  warning: %s\n", warning)
		}
		if w.Err != "" {
			p.f("  error: %s\n", w.Err)
		}
	}
}

// headPreserved is the value of the head-preserved field of a worktree: yes when a ref of
// Bellona reaches the commit of its HEAD, no when none does, unknown when Git could not say,
// and "-" for a worktree that is not there. The engine sets Err when it could not judge a part
// of the worktree and leaves HeadPreserved false then, so a "no" is printed only for a worktree
// that was judged completely.
func headPreserved(w engine.WorktreeInfo) string {
	switch {
	case !w.Exists:
		return "-"
	case w.HeadPreserved:
		return "yes"
	case w.Err != "":
		return "unknown"
	}
	return "no"
}

// worktreeWarnings says, for each cause, why removing the worktree would lose work
// (R-WS-07). Two things are lost separately: a commit that no ref of Bellona reaches (an
// Implementer's own commit that was never snapshotted, or a commit made in the integration
// worktree, which leaves nothing to see in the changes), and the content of changed paths that
// no candidate holds. A worktree that Git could not judge is reported as such, because the
// engine counts it as unpreserved.
func worktreeWarnings(w engine.WorktreeInfo) []string {
	var out []string
	if w.Exists && w.Head != "" && !w.HeadPreserved && w.Err == "" {
		out = append(out, fmt.Sprintf("the commit %s that this worktree's HEAD names is reachable from no ref of Bellona (a commit that was made in the worktree and never snapshotted); removing the worktree loses it", w.Head))
	}
	if len(w.UnpreservedPaths) > 0 {
		out = append(out, "this worktree holds changes that no candidate preserves; removing it loses them")
	}
	if w.Unpreserved && len(out) == 0 {
		out = append(out, "whether this worktree holds work that nothing preserves could not be determined, so it counts as holding some (see the error below); removing it may lose it")
	}
	return out
}

// yesNo formats a boolean for a key=value field.
func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}
