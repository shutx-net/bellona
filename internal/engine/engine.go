// Package engine is the engine core of Bellona: the one component that commits
// events (SPEC §6, invariant 9). It is a library with no terminal I/O and no
// daemon (R-CLI-04, SPEC §15.1): a caller creates a Run or opens an existing
// one and gets a *Run handle; the handle holds the Run lock until it is
// closed.
//
// # Single writer
//
// Every open Run has one control loop, a goroutine that owns the store, the
// projected state and the bookkeeping of running Attempts (invariants 9 and
// 14, SPEC §10). Callers and workers reach it only through channels. A commit
// goes through one path:
//
//  1. the proposed event is built, encoded, decoded again and applied to the
//     projected state by the reducer; an event that the reducer rejects
//     (fsm.ErrIllegalTransition or projection.ErrInvalidEvent) is returned
//     as an error and nothing is written (R-FSM-02);
//  2. the artifacts that the event refers to are finalized (temporary file,
//     fsync, rename, directory fsync);
//  3. the event is appended and fsynced;
//  4. the snapshot is replaced.
//
// That is the order of R-PER-04. The event that is applied in memory is the
// event as it was encoded and decoded, so the live state and a replay of the
// journal cannot differ. A committed event is logged at Info level with the Run
// ID, the sequence number and the type. A storage failure in steps 2 to 4 stops the Run
// handle (ErrRunFailed): the files are left as the failure left them and the
// next Open recovers.
//
// # Workers
//
// An Attempt runs in a worker goroutine. A worker never touches the store or
// the state: it reports the launch and the result of the execution to the
// control loop through a channel, and the loop commits AttemptStarted and one
// completion event (SPEC §10). The loop commits AttemptScheduled before it
// calls the runtime, so the intent to launch is durable before the launch
// (SPEC §12, Crash recovery).
//
// The three logs of a Turn, stdout.log, stderr.log and events.jsonl in the
// Turn directory of the Attempt, belong to the same hand-over. The control loop
// creates them through the store, after AttemptScheduled is committed and
// before the runtime is called, and gives the writers to the worker. The
// runtime writes the raw output of the process to the first two through
// agent.Request.Stdout and Stderr, and the worker writes one JSON line for each
// agent event to the third. The worker closes all three after Wait returned,
// and reports how many bytes they hold and how many a size cap dropped. A log
// is never an artifact: no event refers to it, Open does not verify it, and
// nothing reads it back, so that a log can never become a second source of
// state (R-CTX-01, R-PER-08). The control loop commits what it learns from the
// Result of Wait; it never looks into a log. When a log cannot be created the
// Run handle stops (ErrRunFailed) with the Attempt still Scheduled and nothing
// launched.
//
// # Result classification
//
// Every execution whose Wait returned a Result ends in exactly one completion
// event, chosen by one function (classify) in a fixed precedence:
//
//  1. a Wait error ends in AttemptOutcomeUnknown;
//  2. an outcome that is not an execution outcome ends in AttemptOutcomeUnknown;
//  3. a launch receipt that contradicts the launch (agent.CheckReceipt), a
//     session ID in the result that differs from the one set at launch, or the
//     stop cause receipt_mismatch, ends in AttemptFailed with the error class
//     MissingEnvironment;
//  4. the stop cause turn_timeout ends in AttemptTimedOut;
//  5. the stop cause cancelled ends in AttemptCancelled;
//  6. the stop cause startup_timeout ends in AttemptFailed without an error
//     class;
//  7. a completed Turn whose output validates ends in AttemptFinished, and
//     otherwise in AttemptFailed with InvalidAgentOutput;
//  8. limit_reached ends in AttemptFailed with TurnLimitReached;
//  9. output_invalid ends in AttemptFailed with InvalidAgentOutput;
//  10. failed or interrupted ends in AttemptFailed, with MissingEnvironment when
//     the host reported refused calls and without an error class otherwise.
//
// Output that a host produced while its Turn was being stopped, or for a
// contradicting receipt, is kept in the logs and never accepted: no output.json
// is written for it. Refused calls never fail an Attempt that produced valid
// output; they are recorded with the Turn. Every Turn that ended with a Result
// is recorded in a Turn record, turn.json, which the completion event refers
// to. It holds the request summary (names of environment variables, never their
// values), the stop and its stages, the launch receipt and its mismatches, the
// refused calls, the models, the usage and the sizes of the logs. The usage is
// also a member of the completion event, so that the projection can aggregate
// it per session.
//
// # Resume
//
// Open takes the Run lock, recovers an incomplete journal tail, checks the
// recorded contract versions, replays the journal, verifies every artifact
// reference and repairs the snapshot. It never calls the runtime: replay has
// no side effects (invariant 13), and Attempts whose outcome is uncertain are
// reported, not rerun (invariant 11). Reconciliation is M3.
//
// Run.Resume continues a Blocked Run (row run-23): it commits RunResumed to the recorded
// resume state, and the next Execute, or the driver that already runs, does what that state
// calls for. It does not look at the cause, so a baseline that still fails, a setup that
// still fails or a limit that is still used up block the Run again at once (SPEC §6.3). A
// Run in RecoveryRequired, WaitingForUser or WaitingApproval is refused with ErrNotAvailable,
// because the reconciliation of an uncertain outcome is M3 and the answers to questions and
// the approval of a plan are M2. Execute never launches an Attempt again that a crash left
// Scheduled or Running (invariant 11): for each of them it commits AttemptOutcomeUnknown
// (row attempt-10), and the Phase and the Run are suspended as RecoveryRequired. A Phase in
// Verifying or Integrating, and a Run in Created or FinalVerification, continue through the
// state-driven steps of the driver. A Run that is not suspended at all, because the process
// that executed it ended or its handle was closed in the middle of the work, needs no
// Resume (it does nothing for such a Run): the next Execute drives it from where the
// journal stands, and a Run in RecoveryRequired stays there, because M1b cannot reconcile
// an uncertain outcome.
//
// # Cancellation
//
// Run.Cancel stops dispatch, asks every running Attempt to cancel (the staged stop of
// R-PROC-04, cancel cause requested) and stops the job on the command lane, waits until
// every execution of the handle has ended and its completion event is committed, and then
// commits RunCancelled with the reason user_request (row run-26). It is refused with
// ErrNeedsReconciliation, committing nothing, while an Attempt is Unknown or one that a
// crash left Scheduled or Running has no execution in the handle, and with ErrTerminal for a
// Completed or Cancelled Run. A handle that is closing serves it too, as long as it has an
// Attempt or a job to wait for, so that a caller whose Close waits can cancel the Run and
// Close returns promptly; when the Run cannot be cancelled, a closing handle still stops its
// workers and its job, and Run.Cancel answers ErrClosed only once Close has returned
// (cancel.go).
//
// Another process cannot reach the handle, so Engine.Cancel writes cancel-request.json into
// the Run directory (storage.RequestCancel, without the Run lock) when another process holds
// the Run. It then opens the Run once more, because the holder may have released it
// meanwhile: if that works, it cancels under the lock and reports Cancelled, and otherwise
// it reports CancelRequested. The control loop of the holder looks for the file when
// Execute starts and then every Options.PollInterval, on Options.After, and cancels as
// Run.Cancel does; it does not look for it while its handle closes. When nobody holds the
// Run, Engine.Cancel opens it, commits RunCancelled itself and closes it: a suspended Run
// has no control loop.
//
// The request file is permanent until M3 decides otherwise. Bellona never removes it, so a
// request that could not be carried out (an Attempt of unknown outcome, which only the
// reconciliation of M3 settles) or that outlived its holder (the Run ended Blocked) cancels
// the Run at the next Execute, a Resume included. Nor does Bellona remove a worktree, a
// candidate or a log.
//
// # Reading a Run
//
// Engine.Read and Engine.Inspect read a Run while another process holds it: they take no lock,
// write nothing, recover nothing and never call the runtime. Read replays the complete
// records of the journal (an incomplete trailing record that another process is appending is
// ignored and left in place, corruption in the middle of the journal is an error) and reads the
// manifest with its size and hash verified. Inspect adds the decoded evidence that events refer
// to, every log with its size and every worktree round (the integration, Phase, verification and
// final worktrees) with its HEAD, its changes (a read-only workspace.Status), the candidate that
// preserves it and whether it holds work that nothing preserves (R-WS-07). That is judged by
// content (workspace.Preservation) and not by the status alone: HeadPreserved says whether a ref
// of Bellona reaches the commit of the HEAD, so that a commit made in a worktree and never
// snapshotted is found, UnpreservedPaths lists the changed paths whose content no candidate holds
// (every gitlink included), and Unpreserved is true for either, and also when Git could not judge.
// The command line reads the state directory through StateRoot and asks for the top level of a
// repository through RepositoryRoot.
//
// # The runtime
//
// An engine has one agent runtime for every role (M1a; several arrive in M5).
// Create asks it to describe itself once, before anything is written, and
// refuses the Run when the settings of a role cannot be honoured: a runtime
// other than this one, an argument or a variable that the adapter owns, or a
// setting that needs a capability that the runtime lacks (agent.ValidateRole).
// It records the resolved runtime and the launch settings of every role in the
// manifest, so a Run keeps the runtime it started with. The launch of an Attempt
// (startAttempt, which the driver calls for every Attempt) refuses to launch with
// a runtime that the manifest does not record for the role (ErrRuntimeMismatch).
//
// There is one exception, the Planner-only plan runtime of a Run with a
// hand-written plan (SPEC §18, decision of M1b). CreateParams.Plan is the plan
// that the user wrote; Options.PlannerRuntime builds from its bytes a second
// runtime that serves the Planner role and no other, and that starts no agent
// (internal/runtime/planfile is the one that the command line passes). The Run
// selects it with agents.planner.runtime, and the manifest lists both runtimes
// and records the Planner as served by the plan runtime, with what that runtime
// can apply, so that the record is truthful (SPEC §12.4). The engine freezes
// the plan at Create, validated and in its canonical encoding, as
// definitions/plan.json, and builds the plan runtime from the frozen bytes at
// Create and again after Open. The reason is that a resumed Run must not depend
// on the user's file still existing or still holding the same plan, and that the
// Run's record of what the Planner produced cannot drift from what the Run
// froze. No other role can use a second runtime before M5.
//
// # Runs with a repository
//
// A Run that names a repository (CreateParams.Repository) works on a Git
// repository that the user owns. Create inspects it through the workspace
// manager (Options.GitPath, the one component that runs Git) and refuses the
// Run, before anything is written, when the engine has no Git or the directory
// is no repository with a commit (ErrNoRepository), when the working tree is
// dirty and workspace.requireCleanRepository is true (ErrDirtyRepository, R-WS-01),
// when the workspace root would lie inside the repository (ErrInvalidWorkspaceRoot,
// R-WS-02), when the directory that the caller read the project configuration from
// (CreateParams.ProjectRoot) is not the top level that Git reports (ErrProjectRootMismatch),
// or when the configuration needs something that M1b cannot honour (ErrNotAvailable, see
// checkAvailable). The caller gets that top level from RepositoryRoot, the one answer of Git,
// so that the configuration that the Run freezes is the one of the repository that it is created
// for; Create compares strictly and writes nothing when they differ. It freezes the repository in the
// manifest: the top level, the commit that HEAD names, the ref it points at, the
// dirty flag, the integration ref refs/bellona/runs/<run-id>/integration and the
// workspace root. Create writes nothing into the repository and creates no
// worktree: the worktrees and the integration ref belong to the workflow driver.
//
// # Time and retry limits
//
// The engine enforces these limits (SPEC §6 invariant 8, §11.2, §14.2; R-FSM-06,
// R-BUD-01, R-PROC-02 to R-PROC-04):
//
//   - the Run time limit, execution.timeout with the policy amendments applied
//     (State.Limits), and the Phase time limit, execution.phaseTimeout of the
//     frozen policy, which an amendment cannot change;
//   - the retry limit of a Phase, 1 + maxPhaseRetries Implementer Attempts per
//     Phase of a Plan Revision (State.Limits), counted by
//     projection.State.PhaseAttemptCount;
//   - the Turn and startup timeouts, which the runtime enforces (R-PROC-02).
//
// Time is the active time of projection.State: the length of the union of the
// intervals in which an Attempt may have a process running, and, since M1b, the
// Verifying interval of each Phase and the FinalVerification interval of the Run,
// so parallel Attempts and checks are not added up and idle time is not charged
// (R-PROC-03). A Verifying interval starts when PhaseVerificationStarted is committed,
// which is when the verification job starts, so the wait for the command lane is not
// charged, and a suspension closes the open intervals of the Phases (a resume reopens
// them), so a suspended Run is not charged. A crash or a Close that interrupts a
// verification, which is no suspension, leaves the interval open until the next round
// of that verification ends; closing that gap needs a start time and the reconciliation
// of M3. The preparation of the Run and the setup of a Phase worktree are not charged:
// no event marks their start, and every command is bounded by its own timeout. The setup of
// a verification worktree is charged, because the Phase is Verifying while it runs, but no
// Phase or Run limit cuts it. The projection reads no clock; the engine passes it the time of
// Options.Clock and the Turn timeout, which also caps the interval of an Attempt
// that a crash left Running.
//
// The launch of an Attempt checks the three limits before it commits anything. It
// refuses with an error that wraps ErrLimitReached and names the limit, and it
// leaves the journal and the Run directory as they were (the one commit that can
// follow a Run time refusal is the suspension below). A launched Attempt gets a
// deadline: the smaller of the remaining Phase time and the remaining Run time,
// measured when the Attempt is launched, as a timer of Options.After (a
// parallel Attempt does not shorten it, because the remaining Run time shrinks at
// wall-clock rate however many Attempts run). When the deadline fires and the
// execution has not ended, the worker calls Execution.Cancel, so the stop is
// staged like every other (R-PROC-04): the Attempt ends AttemptCancelled with the
// cancel cause phase_time_limit or run_time_limit in its Turn record, the Run
// limit winning a tie. A deadline that fires after the execution ended changes
// nothing, and an earlier cancel cause (requested) is kept.
//
// When the Run time is exhausted and no execution of this handle is running, and
// the projected state has no Attempt that is Scheduled, Running or Unknown, the
// control loop suspends the Run: RunSuspended to Blocked with the reason
// limit_reached (row run-22), after the last completion commit and when the launch
// of an Attempt is refused for the Run limit. An Attempt of uncertain outcome, for
// example one that a crash left Running, prevents the suspension, because a
// Blocked Run has no agent process (SPEC §6.3); the reconciliation of M3 decides
// such a Run. A policy amendment of timeout or maxPhaseRetries, which the Run
// accepts while it is Blocked, followed by RunResumed, lets the launch of an Attempt
// go ahead again, because the limits are read from the projected state.
//
// An exhausted Phase time or retry limit decides nothing about the Phase: it only
// refuses the next launch for that Phase, and the Run continues, because other
// Phases can still start. The driver counts such a Phase as unable to progress, so
// that a Run in which nothing else can is Blocked with no_progress. M1b launches no
// second Implementer Attempt for a Phase (there is no retry), so the retry limit is
// never what stops a Phase there. M3 adds the retries, the move of a Phase to Failed
// when its retries or time are used up, and the replan limit; the projection
// already counts replans.
//
// # Workflow driver
//
// Run.Execute starts the workflow driver, a part of the control loop (driver.go).
// The driver is the code that decides which event comes next: it follows every
// request, worker result and job result of the loop and takes the step that the
// state of the Run calls for, until the Run is settled (terminal, suspended, or idle
// with no Attempt and no job running); Execute waits for that and returns the
// state. It commits only through the one commit path above, and only the control
// loop runs it, so the single-writer rule holds. A driver error (a commit that the
// reducer or a contract refuses is a bug) takes no further step and is answered to
// Execute only once no worker and no job is active: the Attempts that run meanwhile are
// not interrupted, and their results are committed. The fixed workflow of M1b (SPEC §6
// and §18) is these steps, and no transition is added to the tables of M0:
//
//   - Created: prepare the Run (driver.go). Create the integration ref at the base
//     commit and a fresh integration worktree, run the workspace.setup commands, and
//     run every required check on the base commit (R-VER-04, R-WS-03, R-INT-01).
//     RunPrepared, or a suspension before any agent is launched;
//   - StrategySelection: StrategySelected, because M1b delegates no decision to a
//     Coordinator;
//   - Planning: one Planner Attempt in the integration worktree, whose output is the
//     plan: the plan runtime serves a hand-written plan and the engine's runtime
//     serves a Run without one. PlanGenerated, once the Attempt binding of the result
//     has been checked (driver.go);
//   - PlanValidation: validate the plan against the Planner contract and the frozen
//     policy and commit PlanAccepted, or block the Run (driver.go);
//   - Executing: dispatch the Phases whose dependencies are all Accepted, in plan
//     order, up to execution.maxConcurrency Implementer Attempts at a time (driver.go);
//     verify each candidate (verify.go); integrate each verified candidate by
//     fast-forward (integrate.go);
//   - FinalVerification: verify the final integration commit in a fresh worktree and
//     complete the Run, or block it (final.go);
//   - every other state: nothing. A Blocked Run goes on when the user resumes it
//     (Run.Resume), a Run in RecoveryRequired waits for the reconciliation of M3, and
//     a Completed or Cancelled Run is final.
//
// Two things come before every one of these steps (cancel.go): a cancellation that
// is under way, and the Attempts that a crash left Scheduled or Running, which are
// marked Unknown and never launched again (invariant 11).
//
// External commands run on the command lane. A job is a goroutine that the loop
// starts with everything it needs (paths, the commands of the frozen policy, the
// log writers that the loop created through the store); it runs Git through
// internal/workspace and the commands through internal/verification, fills the
// logs, and reports one result through a channel. It never touches the store, the
// projected state or the files of the Run, and a job that Close cancelled commits
// nothing. M1b has one lane: at most one job runs at a time across the Run, while
// agent Attempts run concurrently up to maxConcurrency, because the coordination of
// resources arrives in M4 and SPEC §10 says to fall back to serial execution when
// safety cannot be established. Commands are named, from the frozen policy, and run
// with Options.CommandEnv, the Turn timeout and the grace period of the policy; the
// engine never builds a shell string (R-VER-02). Every run of a command has a
// directory with a four-digit run number (the smallest that is free), two logs,
// stdout.log and stderr.log, which the loop creates, and an evidence record,
// evidence.json, which the loop finalizes in the commit of the event that refers to
// it. A command that did not exit with code 0, including one that timed out, was cut
// or never started, is a failed command.
//
// Scheduling reserves a slot when the launch intent is committed and frees it when
// the worker's final result is committed after the process was reaped, so a worker
// never waits for a slot and the processes of every role never exceed maxConcurrency
// (R-SCH-03, R-SCH-06). With a maxConcurrency of 1 one Phase is in flight at a time
// (R-SCH-04, pulled forward from M4), so that a sequential plan integrates by
// fast-forward: a Phase that waits in Recovering, RecoveryRequired or WaitingForUser
// holds the slot like one that is Running, Verifying, IntegrationPending or Integrating,
// so that the next Phase does not start while an earlier one is not over, and the Run is
// then blocked with no_progress, with a detail that names the Ready Phase that is held
// back (holdsThePhaseSlot). Dispatch follows plan order and starts a Phase only when
// every dependency is Accepted (R-SCH-05, in its basic form).
//
// The setup of a Phase worktree runs on the command lane before its Attempt is
// launched, and the evidence of its commands is finalized in the commit of
// AttemptScheduled, which refers to it (its optional evidence member), so that the
// evidence is an artifact that Open verifies and Inspect lists (SPEC §12.2) and not a
// file that no event refers to. The evidence of a setup whose launch did not happen
// after it ran (a limit refused the launch, the Run changed, dispatch or the driver
// stopped) is kept in memory and referred to by the next RunSuspended that the driver
// commits, as many records as the event holds (256 references, domain.MaxEventSize);
// otherwise only the logs of the commands remain.
//
// A candidate is verified by a job on the lane (verify.go). A Phase enters Verifying
// when that job can start (the lane is free, dispatch is not stopped and no other Phase is
// Verifying: PhaseVerificationStarted is committed then), and a Phase whose Implementer
// finished waits in Running until then. The job first checks that the Phase's directory
// is a worktree of the repository (an Implementer can rewrite its .git file) and then
// determines the change set through a private index, so that the worktree's own files stay
// as they were. It compares the net change set, and every commit of base..HEAD on its own,
// with the change scope, the protected paths and the gitlinks (a submodule or a
// repository inside the worktree is a violation in M1b), so that an out-of-scope or
// protected change that a later commit took back out is not hidden, and with the files that
// the Implementer reported (a report is compared and never trusted). What the scope report
// cannot hold (a path with a backslash or bytes that are not UTF-8, more than 65536
// changes, more than 1024 commits) makes it truncated, and a truncated report is a violation:
// nothing that was not inspected passes. A change set that is in scope is snapshotted as a
// candidate commit that a create-only ref anchors,
// refs/bellona/runs/<run-id>/candidates/<attempt-id>, before any check runs (R-INT-03), so
// an Attempt that violates the scope has no candidate and no ref. A candidate ref that
// exists already is not trusted either: the report is computed from the commit that it
// names, and a ref that names no commit, or a commit that does not descend from the base, is
// a violation. The mandatory checks run in a fresh verification worktree at the candidate,
// verify/rev-<revision>/<phase-id>/<round>, after the workspace.setup commands, and never in
// the Phase worktree, which the agent, an earlier round or a check may have changed after
// the snapshot. That worktree must keep the candidate: a setup or a check after which a
// tracked file differs, or HEAD moved, ends the round (untracked byproducts are tolerated and
// seen by the later checks of the round). PhaseIntegrationQueued follows only when every
// setup command and every mandatory check has passed evidence for this candidate (R-VER-01,
// R-ROLE-02): an agent reports, and only the engine accepts.
//
// The loop itself integrates, one candidate at a time and only by fast-forward
// (integrate.go; R-INT-06, R-INT-09, R-INT-10): PhaseIntegrationStarted records the
// intent before the integration ref is moved with a compare-and-swap, and
// PhaseAccepted records the observed value afterwards, so a crash between the two is
// reconciled from the ref (T-20). Each Git call of the integration is bounded on its own
// (integrationGitTimeout, 30 seconds on Options.After). A failure before any update (the ref
// cannot be read or is gone, the ancestry cannot be checked), and an update that failed while
// the ref reads back at the expected commit, leave the ref unchanged: the Run is blocked with
// missing_environment, and a resume concludes the intent. Only a ref that is at neither the
// expected commit nor the target, or one that cannot be read after an update was tried, is
// an unknown outcome. A candidate whose base is no longer the integration head is not
// integrated: M1b never merges (decision OQ2, M4 adds the merge). It stays
// IntegrationPending, with its commit, its ref and its evidence preserved.
//
// When every Phase is Accepted and nothing runs, FinalVerificationStarted (row
// run-11, which the reducer enforces itself: every Phase of the current revision is
// Accepted or Superseded and no Attempt is Scheduled, Running, WaitingForUser or Unknown)
// starts the final verification (final.go): a fresh worktree final/<round> at the final
// integration commit, the workspace.setup commands, and then every required check followed
// by every verificationRef of the plan. The worktree must keep the final commit, like a
// verification worktree: its status is read after the setup and after each check, and a
// tracked file that differs, or a HEAD that moved, ends the round. When every command has
// passed and the evidence passes the gate (one passed record for each command, bound to
// the final commit and its tree), the control loop reads the integration ref once more,
// because a check can move it, and only when it still names the final commit is
// RunCompleted committed (R-FSM-05), with the integration head as the final commit; the
// manifest names the integration ref that points at it, which is what a Completed Run
// reports (R-INT-12). A ref at another commit is an unknown outcome (RecoveryRequired
// with the resume state FinalVerification, which M1b cannot resume), and a ref that cannot
// be read or is gone blocks the Run with missing_environment.
//
// A Run in Created is prepared by one job that runs Git and the commands in order and
// commits one of RunPrepared, a suspension for a failed setup or a Git failure, or a
// suspension for a failed baseline, never with an Attempt scheduled. The preparation
// is not charged to the active time, and a command is bounded by its own timeout. A
// Run that resumes to Created is prepared again in a new round. One event refers to the
// evidence of every command, so a policy whose workspace.setup and
// verification.requiredChecks name more than 256 commands, or whose records would not fit
// in an event, is refused before any ref, worktree or log exists (Blocked, missing_environment,
// resume Created), and so is the dispatch of a Phase whose setup evidence would not fit in
// AttemptScheduled (resume Executing).
//
// Worktrees are created per round (R-WS-02, R-WS-07; worktrees.go). Every worktree
// that the engine creates lies at <workspace root>/<name>/<round>, with the round
// the smallest four-digit number whose path does not exist: the integration
// worktree of a preparation is integration/0001, and a preparation that follows a
// failed baseline, a Close or a crash gets integration/0002 when the earlier round
// created its directory (and the smallest free round otherwise), and so on. The Phase
// worktrees, the verification worktrees of the candidates and the final-verification
// worktree follow the same scheme, with the names rev-<revision>/<phase-id>,
// verify/rev-<revision>/<phase-id> and final. Nothing is reused, cleaned or
// deleted: a setup command or a check can leave a file that Git does not ignore,
// and a later round that ran over it could have a failure masked by it, so every
// round starts from a fresh checkout of its commit and the earlier rounds stay on
// disk as they were. An entry that already exists at a round's path, whatever it
// is, takes that round and is never touched. A user removes the worktrees by hand,
// with git worktree remove.
//
// # Failure endpoints
//
// A failure is committed only when no worker and no job runs (a suspended Run has no
// agent process, SPEC §6.3), and the Run never reaches Completed on any of them. When
// the driver goes idle with several causes, the precedence is unknown_outcome,
// missing_environment, limit_reached, no_progress. A Blocked Run resumes with
// Run.Resume (row run-23) and is blocked again at once when the cause persists
// (SPEC §6.3). M1b retries nothing, replans nothing and has no Evaluator, so a
// Phase that failed waits in Recovering and the Run is Blocked with no_progress when
// no Phase can progress.
//
//	failure                                                       the Run ends in (rows of SPEC §6)                                    resumes at
//	setup or Git fails in the integration worktree                Blocked, missing_environment (run-02)                                Created
//	the evidence of the preparation cannot be recorded (more      Blocked, missing_environment (run-02), before any ref,               Created
//	  than 256 commands, or a record too large for an event)      worktree or log exists
//	a required check fails on the base commit                     Blocked, baseline_failed (run-02), evidence of every check           Created
//	the Planner Attempt fails, times out or is cancelled, or      Blocked, limit_reached (run-22)                                      Planning
//	  the binding of its result does not describe it
//	the Planner cannot be launched (no integration worktree,      Blocked, missing_environment (run-22)                                Planning
//	  no runtime that the Run recorded for it)
//	the plan is invalid                                           Blocked, needs_user (run-22), the reasons in the detail              PlanValidation
//	an Implementer fails, times out, is cancelled, returns        the Phase waits in Recovering with attempt_failed,                   Executing
//	  invalid output or reports a status other than implemented   output_invalid or status_reported (phase-04); later the Run
//	                                                              is Blocked, no_progress (run-13)
//	a candidate violates the change scope (also: a commit of      Recovering, scope_violation, the scope report (phase-07),            Executing
//	  the agent, a gitlink, a path that no report can hold, a     nothing snapshotted; later Blocked, no_progress (run-13)
//	  candidate ref that is not Bellona's)
//	a candidate check fails, times out or is cut, or a check      Recovering, checks_failed, evidence (phase-07), the candidate        Executing
//	  changes a tracked file or moves HEAD of the verification    preserved on its ref; later Blocked, no_progress (run-13)
//	  worktree
//	setup or Git fails in a Phase worktree, or its setup          dispatch stops; Blocked, missing_environment (run-22)                Executing
//	  evidence would not fit in AttemptScheduled
//	setup or Git fails in the verification worktree of a          the Phase stays Verifying and dispatch stops; Blocked,               Executing
//	  candidate, or the setup changes a tracked file or HEAD      missing_environment (run-22), the evidence of what ran
//	a candidate was made on an older integration head             stays IntegrationPending, preserved; Blocked, no_progress (run-13)   Executing
//	Git fails before the integration ref is updated (it cannot    Blocked, missing_environment (run-22), the Phase stays               Executing
//	  be read or is gone, or the update failed, nothing moved)    Integrating; a resume concludes the intent
//	the integration ref is neither the expected nor the           PhaseSuspended RecoveryRequired (phase-19) and the Run               M3
//	  target value, or Git leaves it unknown                      RecoveryRequired, unknown_outcome (run-24)
//	an Attempt ends Unknown, or a crash left it running           AttemptOutcomeUnknown where needed (attempt-10), then as above;      M3
//	                                                              the Attempt is never launched again (invariant 11)
//	final verification fails, or a check changes a tracked file   Blocked, needs_user (run-22); missing_environment for a setup        FinalVerification
//	  or HEAD of the final worktree                               failure or change, a Git failure or an integration ref that
//	                                                              cannot be read; limit_reached when the Run time cut a check
//	the final checks pass but the integration ref names           RecoveryRequired, unknown_outcome (run-24), the evidence             M3
//	  another commit than the one that was verified               referenced; the ref is left where it is
//	the Run time is used up                                       Blocked, limit_reached (run-22)                                      where it was
//	cancellation: Run.Cancel, the request file, a signal          Cancelled, user_request (run-26), after every Attempt and job ended  -
//
// # Scope
//
// The engine commits what the workflow driver decides, what a caller proposes in
// package tests and the outcome of the Attempts that it started. The driver gives
// every role a Bellona-managed worktree and launches every Attempt through the one
// path of the control loop; no exported method launches an Attempt in a directory
// that a caller names, which the tests of this package do through the unexported
// startAttempt. The Turn and startup timeouts and the grace period reach the runtime
// in the request, from the frozen policy.
//
// What the later milestones add (SPEC §18):
//
//   - M2: the Coordinator, the Planner that writes the plan itself (the hand-written
//     plan is M1b's stand-in), plan approval and questions, per-Phase effort, the
//     Standard strategy, the commands of the checks in the Implementer's input,
//     continuation Turns, the completed plan contract and the byproducts of baseline
//     checks (R-VER-05);
//   - M3: the independent Evaluator, retries and replanning (the Recovering and
//     Failed transitions of a Phase, the replan limit, the repair replanning of row
//     run-16), the Strict strategy, the resume --amend command that records a policy
//     amendment, and the reconciliation of an Attempt or an integration whose outcome
//     is unknown (R-REC-03);
//   - M4: the DAG Scheduler with resource locks and the coordination of commands
//     beyond one lane, the merge of a candidate whose base is no longer the head
//     (R-INT-07, R-INT-08, R-INT-11), partial success, and recovery under
//     concurrency.
//
// Condition guards for the later states, reconciliation and the continuation of a
// Turn belong to those milestones.
package engine

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/shutx-net/bellona/internal/agent"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/manifest"
	"github.com/shutx-net/bellona/internal/storage"
	"github.com/shutx-net/bellona/internal/workspace"
)

// Sentinel errors. Errors from the reducer match fsm.ErrIllegalTransition or
// projection.ErrInvalidEvent, and errors from storage match the sentinels of
// package storage; the engine adds the following.
var (
	// ErrClosed: the Run handle is closed, or is closing and the call is one that a
	// closing handle does not serve. Run.Cancel is served while the handle still
	// has an Attempt or a job to wait for, so that Close can be cut short, and
	// answers ErrClosed once Close has returned; Resume and Execute answer it as
	// soon as Close was asked for.
	ErrClosed = errors.New("engine: the Run is closed")
	// ErrRunFailed: a storage failure stopped the Run handle. Every later
	// call returns an error that wraps ErrRunFailed and the cause. Close the
	// handle and open the Run again to recover.
	ErrRunFailed = errors.New("engine: the Run handle stopped after a storage failure; close it and open the Run again")
	// ErrNoRuntime: an Attempt was to be launched on an engine without a Runtime,
	// or Create was given a plan on an engine without a Runtime or without a
	// PlannerRuntime.
	ErrNoRuntime = errors.New("engine: no agent runtime is configured")
	// ErrRuntimeMismatch: the runtime of the engine is not the one that the Run
	// recorded for the role, or the manifest records no launch settings for the
	// role. For the Planner of a Run with a hand-written plan the runtime is the
	// plan runtime: the engine has no PlannerRuntime, or the runtime that it
	// builds does not have the name that the Run recorded. The launch refuses
	// before it commits or launches anything.
	ErrRuntimeMismatch = errors.New("engine: the runtime of the engine is not the one the Run recorded for the role")
	// ErrInvalidAttemptSpec: the AttemptSpec cannot be launched, for example
	// because the workspace is missing, relative, not in clean form or not a
	// directory. The launch refuses before it commits or launches anything.
	ErrInvalidAttemptSpec = errors.New("engine: the Attempt spec is invalid")
	// ErrAttemptNotRunning: the Attempt has no running execution in this Run
	// handle: it has ended, or the handle that launched it is gone. An Open
	// never touches an Attempt that a crash left uncertain (invariant 11).
	ErrAttemptNotRunning = errors.New("engine: the Attempt is not running")
	// ErrLimitReached: the launch of an Attempt was refused because a limit of the Run
	// is exhausted: the Run time limit, the Phase time limit or the retry limit
	// of the Phase. The error names the limit. Nothing was launched, and the
	// refusal commits nothing, except that a Run whose time is used up and that
	// has no Attempt left is suspended as Blocked (see the package documentation).
	ErrLimitReached = errors.New("engine: a limit of the Run is reached")
	// ErrNoOutputContract: the role has no output contract yet. The Implementer
	// and, since M1b, the Planner have one; reviews and decisions arrive in M2
	// and M3.
	ErrNoOutputContract = errors.New("engine: the role has no output contract")
	// ErrIncompleteRun: the Run directory has fewer than the two events that
	// every Run starts with (RunCreated and ManifestFrozen), for example
	// after a failure during Create. A Run directory without events.jsonl is
	// reported this way too.
	ErrIncompleteRun = errors.New("engine: the Run is incomplete")
	// ErrInconsistentRun: the frozen files of the Run disagree with the
	// journal, for example the policy limits with ManifestFrozen.
	ErrInconsistentRun = errors.New("engine: the Run files are inconsistent")
	// ErrSnapshotAhead: state.json records an event that the journal does
	// not hold, so committed records are missing from the journal.
	ErrSnapshotAhead = errors.New("engine: the snapshot is ahead of the journal")
	// ErrArtifactRefMismatch: a payload refers to an artifact that no file
	// of the commit provides and that no earlier event registered, or a file
	// of the commit conflicts with a registered artifact.
	ErrArtifactRefMismatch = errors.New("engine: the event refers to an artifact that is not backed by a file")
	// ErrUnknownAttempt: AwaitAttempt named an Attempt that the Run does not
	// have.
	ErrUnknownAttempt = errors.New("engine: unknown Attempt")
	// ErrIncompatible: the Run was recorded under contracts that this engine
	// does not support (manifest.ErrIncompatible). Open refuses it.
	ErrIncompatible = manifest.ErrIncompatible

	// ErrNoRepository: there is no repository to work on. Create matches it when
	// it is given a repository and the engine has no Git (Options.GitPath is
	// empty), or the directory is not absolute, is not inside a Git repository,
	// or the repository has no commit. Run.Execute matches it for a Run without a
	// repository. Create refuses before it writes anything.
	ErrNoRepository = errors.New("engine: there is no usable Git repository")
	// ErrDirtyRepository: the working tree of the repository has uncommitted
	// changes or untracked files that are not ignored, and
	// workspace.requireCleanRepository is true (R-WS-01). Create refuses before it
	// writes anything.
	ErrDirtyRepository = errors.New("engine: the repository has uncommitted changes")
	// ErrNotAvailable: the configuration needs a feature that milestone M1b does
	// not have, for example plan approval or an independent Evaluator. The error
	// names every offending setting and the milestone that brings the feature
	// (see checkAvailable). Create refuses a Run with a repository before it
	// writes anything.
	ErrNotAvailable = errors.New("engine: the configuration needs a feature that is not available yet")
	// ErrInvalidPlan: the hand-written plan does not decode, does not validate, or
	// names a verification command that the configuration does not define
	// (R-CFG-02). Create refuses before it writes anything.
	ErrInvalidPlan = errors.New("engine: the plan is invalid")
	// ErrInvalidWorkspaceRoot: the workspace root of the Run is the repository's
	// top level or Git directory, or lies inside one of them (R-WS-02, SPEC §13):
	// worktrees are never created inside the user's working tree. Create refuses
	// before it writes anything.
	ErrInvalidWorkspaceRoot = errors.New("engine: the workspace root lies inside the repository")
	// ErrProjectRootMismatch: CreateParams.ProjectRoot, the directory that the caller
	// read the project's configuration from, is not the top level of the repository
	// that Git reports for the Run (or the Run has no repository). The configuration
	// that the Run would freeze is then not the one of its repository. Create refuses
	// before it writes anything.
	ErrProjectRootMismatch = errors.New("engine: the project root is not the top level of the repository")
)

// Options configures an Engine.
type Options struct {
	// StateRoot is the directory that holds the per-Run directories, the
	// value of storage.StateRoot: a Run lives in <StateRoot>/runs/<run-id>.
	// The caller resolves XDG_STATE_HOME. It must be an absolute path.
	StateRoot string
	// Runtime starts the agents. It may be nil when no Attempt is started. An
	// engine has one runtime for every role, except the Planner of a Run with a
	// hand-written plan (PlannerRuntime). A role whose configuration names another
	// runtime fails validation at Create, and a role without a runtime setting
	// uses this one. The resolution is frozen in the manifest of the Run.
	Runtime agent.Runtime
	// Clock gives the time of events and the time that the limits are measured
	// at. The default is time.Now. It is called from the control loop of each
	// open Run, and from the goroutines of the jobs that supervise a command or a
	// Git process, so it must be safe for concurrent use.
	Clock func() time.Time
	// After starts the deadline timers of the Phase and Run time limits: it
	// returns a channel that receives once, d after the call. The default is
	// time.After. With Clock it is the whole notion of time of the engine, and
	// nothing else in it reads a clock or waits, so a test passes the Now and
	// After of one fake clock and no test sleeps. It is called from the control
	// loop of each open Run, and from the goroutines of its jobs, with a positive
	// d, so it must be safe for concurrent use.
	After func(d time.Duration) <-chan time.Time
	// Rand is the source of Run, Attempt and session IDs. The default is
	// crypto/rand.Reader. The engine serializes the reads, so a source that is
	// not safe for concurrent use is fine.
	Rand io.Reader
	// Logger receives the engine's log records. The default discards them.
	Logger *slog.Logger
	// Faults stops storage operations at crash points. Tests only.
	Faults storage.FaultInjector
	// MaxLogBytes is the size cap of each Turn log, in bytes. Zero means
	// storage.DefaultMaxLogSize (64 MiB). Bytes beyond the cap are not written;
	// the Turn record counts them as dropped.
	MaxLogBytes int64
	// GitPath is the Git executable: an absolute path, or a bare name that
	// internal/runtime/process looks up on Bellona's own PATH. Empty means that the
	// engine has no workspace manager, and Create refuses a Run with a repository
	// (ErrNoRepository). New builds one workspace.Git from it, the only component
	// that runs Git.
	GitPath string
	// GitEnv is the whole environment of every Git process, as NAME=value entries.
	// It is never inherited from the process; the workspace manager removes every
	// GIT_* variable except the few that name configuration files (see package
	// workspace). Typically PATH and HOME.
	GitEnv []string
	// PlannerRuntime builds the Planner-only runtime of a Run with a hand-written
	// plan from the bytes of the plan (the command line passes a function that
	// calls planfile.New). The engine, not the caller, decides which bytes it
	// gets: the plan as the Run froze it, validated and in its canonical encoding,
	// at Create and again after Open. The reason is that a resumed Run must not
	// depend on the user's file still existing or still holding the same plan,
	// and that the Run's record of what the Planner produced cannot drift from
	// what it froze. The function is called with a copy of the bytes, once for a
	// Run handle. The returned runtime must describe itself with the name that
	// agents.planner.runtime of the Run selects, and it serves the Planner role
	// only: no other role can use a second runtime before M5. It may be nil when
	// no Run has a plan; Create refuses a plan then (ErrNoRuntime), and an
	// opened Run that froze a plan cannot launch its Planner (ErrRuntimeMismatch).
	PlannerRuntime func(plan []byte) (agent.Runtime, error)
	// CommandEnv is the whole environment of the workspace setup commands and of the
	// checks, as NAME=value entries (SPEC §9, §13). It is never inherited from the
	// process: the command line passes Bellona's own environment (decision OQ7b),
	// and internal/verification removes from it the variables that tell Git which
	// repository to use (GIT_DIR, GIT_WORK_TREE, GIT_INDEX_FILE and the others), so
	// that a command finds its repository through the worktree it runs in. It is
	// independent of GitEnv, which is the environment of Git itself. Empty gives the
	// commands an empty environment.
	CommandEnv []string
	// PollInterval is the interval at which the control loop of a Run that Execute drives
	// looks for a cancellation request that another process wrote into the Run directory
	// (Engine.Cancel, storage.RequestCancel), counted on After. Zero means one second. A
	// negative value is an error.
	PollInterval time.Duration

	// createLogErr, when set, is asked before the control loop creates a Turn
	// log, with the Run-relative path of the log; a non-nil error stands for a
	// failed creation. Tests only.
	createLogErr func(rel string) error
	// integrationHook, when set, is asked at two points of an integration, after
	// PhaseIntegrationStarted is committed (stageIntent) and after the integration
	// ref was moved (stageUpdated), with the Phase. A non-nil error stands for a
	// crash: the handle stops as after a storage failure, with the journal and the
	// ref as they are. The hook may also change the repository, as a process outside
	// Bellona would, and return nil. Tests only.
	integrationHook func(stage integrationStage, phase domain.PhaseID) error
	// recordVersions, when set, replaces the contract versions that Create
	// records in the manifest. Tests only.
	recordVersions *manifest.Versions
	// supportedVersions, when set, replaces the contract versions that Open
	// supports. Tests only.
	supportedVersions *manifest.Versions
}

// Engine creates Runs and opens them again. It holds no per-Run state, so one
// Engine may serve many Runs, from several goroutines.
type Engine struct {
	stateRoot string
	runtime   agent.Runtime
	clock     func() time.Time
	after     func(time.Duration) <-chan time.Time
	rand      io.Reader
	logger    *slog.Logger
	faults    storage.FaultInjector
	maxLog    int64
	// git is the workspace manager, nil when Options.GitPath is empty.
	git *workspace.Git
	// plannerRuntime is Options.PlannerRuntime.
	plannerRuntime func(plan []byte) (agent.Runtime, error)
	// commandEnv is a copy of Options.CommandEnv.
	commandEnv []string
	// pollInterval is Options.PollInterval with its default applied.
	pollInterval time.Duration

	createLogErr      func(rel string) error
	integrationHook   func(stage integrationStage, phase domain.PhaseID) error
	recordVersions    *manifest.Versions
	supportedVersions *manifest.Versions
}

// New returns an Engine for the options. StateRoot must be absolute.
func New(opts Options) (*Engine, error) {
	if !filepath.IsAbs(opts.StateRoot) {
		return nil, fmt.Errorf("engine: the state root %q is not an absolute path", opts.StateRoot)
	}
	if opts.PollInterval < 0 {
		return nil, fmt.Errorf("engine: the poll interval %s is negative", opts.PollInterval)
	}
	e := &Engine{
		stateRoot:         filepath.Clean(opts.StateRoot),
		runtime:           opts.Runtime,
		clock:             opts.Clock,
		after:             opts.After,
		rand:              opts.Rand,
		logger:            opts.Logger,
		faults:            opts.Faults,
		maxLog:            opts.MaxLogBytes,
		plannerRuntime:    opts.PlannerRuntime,
		commandEnv:        slices.Clone(opts.CommandEnv),
		pollInterval:      opts.PollInterval,
		createLogErr:      opts.createLogErr,
		integrationHook:   opts.integrationHook,
		recordVersions:    opts.recordVersions,
		supportedVersions: opts.supportedVersions,
	}
	if e.clock == nil {
		e.clock = time.Now
	}
	if e.after == nil {
		e.after = time.After
	}
	if e.pollInterval == 0 {
		e.pollInterval = defaultPollInterval
	}
	if e.rand == nil {
		e.rand = rand.Reader
	}
	e.rand = &lockedReader{r: e.rand}
	if e.logger == nil {
		e.logger = slog.New(slog.DiscardHandler)
	}
	if opts.GitPath != "" {
		g, err := workspace.New(workspace.Options{
			Git: opts.GitPath, Env: opts.GitEnv, Grace: gitGrace, Clock: clockAdapter{now: e.clock, after: e.after},
		})
		if err != nil {
			return nil, fmt.Errorf("engine: the workspace manager: %w", err)
		}
		e.git = g
	}
	return e, nil
}

// gitGrace is the wait at each stage of the staged stop of a Git process.
const gitGrace = 5 * time.Second

// clockAdapter gives the Clock and After options the method set that the
// packages that supervise external commands take (workspace.Clock, and
// verification.Clock), so that a test with one fake clock controls every timer
// of the engine.
type clockAdapter struct {
	now   func() time.Time
	after func(time.Duration) <-chan time.Time
}

func (c clockAdapter) Now() time.Time { return c.now() }

func (c clockAdapter) After(d time.Duration) <-chan time.Time { return c.after(d) }

// lockedReader serializes reads from a source that may not be safe for
// concurrent use.
type lockedReader struct {
	mu sync.Mutex
	r  io.Reader
}

func (l *lockedReader) Read(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.r.Read(p)
}
