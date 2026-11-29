# Bellona

Bellona is a local-first workflow engine that runs existing coding agents as external processes and controls
planning, implementation, evaluation and verification. It does not replace Claude Code or Codex; it is a control
layer above them. Reasoning and semantic judgements are left to the models, while execution order, dependencies,
retries, state transitions and completion criteria are controlled by ordinary code. The engine is written in Go
with the standard library only and targets Linux.

## Status

Pre-release. The current milestone is M1b, the workspace pipeline, on top of the M0 core contracts and the M1a
agent runtime (the Claude Code adapter, which launches and supervises one agent per Turn as an external process).
`bellona run` executes a plan that you write by hand, in a Git repository of yours, through final verification:

1. It freezes the state of the repository, creates a Bellona-managed integration ref at the base commit and a
   worktree for it, runs the `workspace.setup` commands, and runs the required checks on the base commit. A
   baseline that fails blocks the Run before any agent starts.
2. It freezes your plan and serves it as the output of the Planner, so the Run passes through planning and plan
   validation like any other.
3. It starts each Phase, in plan order, as soon as the Phases it depends on are accepted, up to
   `execution.maxConcurrency` at a time. Every Implementer is a Claude Code process that works in a worktree of its own,
   created at the current integration commit.
4. After an Implementer ends, Bellona inspects what it left against the Phase's change scope: the net change set and
   every commit the agent made. A change set that passes is snapshotted as a candidate commit that a Bellona ref keeps,
   and Bellona runs the mechanical checks itself, in a fresh verification worktree at the candidate, after the
   `workspace.setup` commands. An agent's report of success is never enough.
5. A verified candidate is integrated into the integration ref by fast-forward, one at a time.
6. When every Phase is accepted, Bellona runs the final checks in a fresh worktree at the final integration commit and
   reads the integration ref once more. Only when it still names that commit is the Run `Completed`. It never declares
   completion on a failure.

Your branch and your working tree are never touched. The result is a commit that a Bellona ref points at, and you
apply it yourself (below). What M1b does not do is listed under [Limitations](#limitations-of-m1b): there is no
Planner that writes the plan, no approval step, no independent Evaluator, no retry and no merge of concurrent work.

See [SPEC.md](SPEC.md) for the architecture and the roadmap, and [AGENTS.md](AGENTS.md) for the package layout,
the development commands and the project rules.

## Requirements

Linux, Git, and the Claude Code CLI (`claude`) with a subscription login. Bellona runs `claude` as an external
process for each Implementer Turn and adds no API-key handling. `run` finds `claude` and `git` on `PATH`, or you name
them with `--claude` and `--git`. Build the command with Go (the Nix flake in this repository provides it):

```sh
go build -o bellona ./cmd/bellona
```

Running `bellona run` starts the real Claude Code CLI, which spends your subscription quota and keeps its session
data under `~/.claude/projects`. Bellona never removes that data.

## Configuration

Bellona reads `bellona.json` from two places, and the flags of `run` override both:

- the user file, `$XDG_CONFIG_HOME/bellona/bellona.json` or, without `XDG_CONFIG_HOME`,
  `$HOME/.config/bellona/bellona.json`;
- the project file, `bellona.json` at the top level of the repository, which `run` applies only when you pass
  `--trust-project`. It can define commands that Bellona runs on your machine, so it is never trusted on its own, and
  there is no list of trusted projects: you pass the flag for every Run. The top level is the one that Git reports for
  `--repo` (default: the working directory), with symbolic links resolved: Bellona does not look for a `.git` entry
  itself, so a directory that reaches another repository through a link uses that repository's file, and a `.git`
  entry that is no repository is skipped. `run` hands the same top level to the engine, which refuses the Run before
  it writes anything if its own answer differs.

A minimal file for a Go project, which M1b can run:

```json
{
  "schemaVersion": 2,
  "agents": {
    "implementer": {"args": ["--permission-mode", "acceptEdits"]}
  },
  "execution": {"strategy": "phased", "maxConcurrency": 1, "requirePlanApproval": false},
  "commands": {
    "deps": {"argv": ["go", "mod", "download"]},
    "unit-tests": {"argv": ["go", "test", "./..."]},
    "vet": {"argv": ["go", "vet", "./..."]}
  },
  "verification": {"independentReview": "none", "requiredChecks": ["unit-tests"]},
  "workspace": {"setup": ["deps"]}
}
```

- `commands` are named argument arrays, never shell strings. The plan can only name them (`verificationRefs`), and a
  plan cannot define a command. Each command runs with the Turn timeout of `execution.turnTimeout` as its limit.
  `workspace.setup` runs in every new worktree before anything uses it, and `verification.requiredChecks` run on the
  base commit, on every candidate and on the final commit. The checks that the plan names in `verificationRefs` run
  on the candidate of their Phase and, after the required ones, in the final verification.
- Bellona adds no argument that grants a permission to the host. The Implementer must be able to edit files in its
  worktree without a prompt, so you configure that in `agents.implementer.args`. `--permission-mode acceptEdits` is the
  setting that SPEC §11.3 records as observed to let the host write files in non-interactive mode; a call that still
  needs approval is refused and recorded as evidence. Use whatever your own Claude Code settings call for.
- M1b cannot honour two of the defaults, and `run` refuses a Run that asks for them: `execution.requirePlanApproval`
  (`true` by default) must be `false`, and `verification.independentReview` (`final` by default) must be `none`. Set
  them in a file, or opt out for one Run with `--plan-approval=false --review none`. The default
  `execution.strategy` is `phased`, which is the only strategy M1b has, so it needs no flag; `standard` and `strict`
  are refused, and so is an Implementer whose effort the Planner decides (give it a fixed effort in a file).
- `workspace.requireCleanRepository` is `true` by default: the working tree must have no uncommitted change and no
  untracked file that Git does not ignore. A `bellona.json` that you have not committed counts, so commit it, ignore
  it, or use the user file. A submodule that has moved, or that holds uncommitted changes, counts as well, whatever
  `diff.ignoreSubmodules` or the `ignore` setting of `.gitmodules` says.
- `verification.protectedPaths` takes patterns in the grammar of `changeScope` (see below), so a pattern such as
  `src/`, `./x`, `a//b` or `!x`, which earlier versions accepted, is refused with a message that names it.

## Writing a plan

The plan is a JSON file. `phases` are listed in dispatch order. A Phase names the Phases it depends on, and it can
start only when they are accepted. `changeScope` lists the paths, relative to the repository root, that the
Implementer may change: `*` matches any run of characters within one path segment and `**` as a whole segment matches
any number of segments; there is no absolute path, no `..` and no negation. Each name in `verificationRefs` must be a
command of the configuration. Add a second Phase with `"dependsOn": ["phase-01"]` for a chain.

```json
{
  "schemaVersion": 1,
  "phases": [
    {
      "id": "phase-01",
      "title": "Add the greeting",
      "goal": "Add the function Greeting to internal/greet that returns \"hello\", with a test.",
      "dependsOn": [],
      "changeScope": ["internal/greet/**"],
      "contextFiles": ["go.mod"],
      "steps": [
        {"file": "internal/greet/greet.go", "action": "create", "detail": "Define Greeting"},
        {"file": "internal/greet/greet_test.go", "action": "create", "detail": "Test Greeting"}
      ],
      "constraints": [],
      "acceptanceCriteria": [
        {"id": "AC-01", "description": "go test ./... passes", "verifiedBy": ["unit-tests"]}
      ],
      "verificationRefs": ["unit-tests", "vet"]
    }
  ]
}
```

The goal, the steps and the constraints reach the Implementer as text. M1b validates the plan strictly and tells you
what is wrong; it does not judge whether the plan is a good one.

## Running

Start from a clean working tree in your repository:

```sh
cd /path/to/your/repository
bellona run --plan /path/to/plan.json --trust-project --plan-approval=false --review none "Add the greeting"
```

`run` reads the plan once, at the start. The Run then lives in the state directory (`$XDG_STATE_HOME/bellona`, or
`$HOME/.local/state/bellona`): progress goes to standard error and a summary to standard output. The exit status is
`0` for a Completed Run, `1` for an error, `2` for a usage error, `3` for a Run that is suspended (Blocked or
RecoveryRequired, with the reason on standard output) and `4` for a Cancelled Run. `status`, `inspect`, `logs` and
`cancel` also work while a Run executes, from another terminal:

| Command | What it does |
| --- | --- |
| `bellona status <run-id>` | The state, the reason of a suspension, and the state of each Phase |
| `bellona inspect <run-id>` | Also the Attempts, the candidates, the evidence of every check, and every worktree with its HEAD and its changes (below) |
| `bellona logs <run-id> [<path>]` | List the logs of the Run, or print one |
| `bellona resume <run-id>` | Continue a Blocked Run after you fixed the cause, or a Run that was never suspended and stopped before it was done; it never reads the plan file again (below) |
| `bellona cancel <run-id>` | Cancel a Run, also one that another terminal executes (the request is picked up within a second) |
| `bellona version` | The engine and contract versions |

### Resuming, cancelling and signals

`resume` continues a Blocked Run from the state that its suspension recorded, and it does not look at the cause: if the
baseline still fails, a setup still fails or a limit is still used up, the Run is blocked again at once. It also drives
a Run that is not suspended but stopped before it was done, because the process that executed it ended: a Run that was
left in `Created` (an interrupted preparation, which is prepared again in a new worktree round), or in the middle of
its work, continues from where its journal stands. An Attempt that was left running is never launched again, because
its outcome is unknown: `resume` marks it so and suspends the Run as `RecoveryRequired`. M1b cannot resume a Run in
`RecoveryRequired` (the reconciliation of an uncertain outcome is M3), and `resume` refuses it. This covers a Run
whose integration ref was moved by something else, or whose final checks passed while the ref was no longer at the
final commit. `bellona cancel` can still end such a Run, unless one of its Attempts has an unknown outcome or was left
running. A Completed or Cancelled Run cannot be resumed.

`run` and `resume` cancel the Run on SIGINT (Ctrl-C), SIGTERM, SIGQUIT and SIGHUP, so that the process is never killed
in the middle of a Run with an agent behind it that nothing supervises. SIGHUP is watched only when the process did
not start with it ignored, so `nohup bellona run ...` keeps working. The agents are stopped in stages, and the Run ends
`Cancelled`; a signal does not pause it. A second signal only says that the cancellation is under way. The signals stay
watched until the Run is closed: if the execution ended with an error while an Attempt still runs, closing the Run
waits for the Attempt, and a signal during that wait cancels the Run too, so the Attempt is stopped and the command
returns (exit status 1, because the execution failed). Should the engine ever answer that a closing Run cannot be
cancelled, which it does not today, the first signal says so and a second one gives up the wait: the Attempts that had
not ended stay unknown, and `resume` then suspends the Run as `RecoveryRequired`. SIGPIPE does not kill `bellona`:
a closed standard output or error makes the write fail with an error (EPIPE) instead, which the command reports, so a
reader that went away cannot end a Run in the middle. The read commands report a broken pipe and exit with `1`.

### Applying the result

A Completed Run prints the final commit and the ref that points at it, `refs/bellona/runs/<run-id>/integration`,
and the command to apply it. In the repository, on the branch that should receive the work:

```sh
git merge refs/bellona/runs/<run-id>/integration
```

Bellona never applies anything to your branch or working tree by itself.

## What Bellona leaves on disk

Bellona deletes nothing on its own: no worktree, ref, log or request file, and no session data of the host. A Run
therefore leaves these behind, for you to read and, when you are done, to remove:

- The Run directory in the state directory, with the journal, the artifacts and the logs.
- Worktrees under `<state directory>/runs/<run-id>/worktrees/` (under `<workspace.root>/<run-id>/` when
  `workspace.root` is set), never inside your working tree. Every one is a full checkout, even when your own checkout is
  sparse, and a fresh one: none is reused or cleaned. They are `integration/NNNN` for each preparation of the Run,
  `rev-NNNN/<phase-id>/NNNN` for each start of a Phase, `verify/rev-NNNN/<phase-id>/NNNN` for each verification of a
  candidate (the checks of a candidate run there, and never in the worktree of the Implementer), and `final/NNNN` for
  each final verification. `bellona inspect` lists them with their paths, and marks one that holds work that nothing
  preserves (below).
- Refs in your repository: `refs/bellona/runs/<run-id>/integration`, and a candidate ref for each Implementer Attempt
  whose change set passed the scope check, `refs/bellona/runs/<run-id>/candidates/<attempt-id>`, which keep the
  candidates reachable. An Attempt that leaves its change scope gets no candidate and no ref. Your branches and tags are
  never changed.
- `cancel-request.json` in the Run directory, when `bellona cancel` ran while another process held the Run. The
  request is permanent: Bellona never removes the file, and a request cannot be taken back in M1b (M3 decides whether
  it should have a lifetime). The process that holds the Run finds it and cancels the Run. If that process ended some
  other way first, for example with the Run Blocked, the next `resume` of the Run finds the file and cancels it at
  once. A Run that nobody holds is cancelled directly, and leaves no such file.

`bellona inspect` judges every worktree by what it holds, and prints a line like this for each, with the lines that
belong to it below:

```
worktree rev-0001/phase-01/0001: exists=yes head=<commit> head-preserved=no changes=2 unpreserved=yes attempt=<id> path=<dir>
  change: modified alpha/file.txt
  unpreserved: alpha/file.txt
  warning: ...
```

`head-preserved` says whether a ref of Bellona reaches the commit that the worktree's HEAD names: `no` means that the
worktree holds a commit that nothing keeps (an Implementer's own commit whose change set was never snapshotted, for
example after a scope violation), `unknown` that Git could not judge, and `-` that the worktree is gone. `changes` is
the number of paths that differ from HEAD, listed as `change:` lines. A path that the candidate of the worktree does
not hold, or holds with other content or another mode, is listed as `unpreserved:`; a submodule or a repository
inside the worktree always is, because a gitlink says nothing about the commits and files of the repository it names.
`unpreserved=yes` is printed when the HEAD is not preserved, when a path is unpreserved, or when Git could not judge,
and a `warning:` line says which. Removing such a worktree loses that commit, and the content of every listed path.
An `error:` line says why a worktree could not be read.

To remove a worktree, use Git from your repository, and not `rm -rf`, which leaves the worktree registered as
missing, so that a later round at that path fails:

```sh
git worktree remove <path>             # add --force when the worktree holds changes you do not need
git update-ref -d <ref>                # for a Bellona ref that you no longer need
```

Remove the worktrees of a Run only when you are done with it: a Blocked Run that you resume needs them, and a
failed candidate's worktree holds what the Implementer wrote. If you already deleted a worktree directory by hand,
run `git worktree prune` in the repository. Claude Code keeps its own session data for each working directory under
`~/.claude/projects`, and Bellona leaves that alone too.

## Limitations of M1b

- **Concurrent independent Phases strand all but the first candidate.** Integration is a fast-forward only. Phases that
  run at the same time start from the same integration commit, so after the first one is integrated the others are
  made on an older base. Bellona does not merge: those candidates stay `IntegrationPending`, with their commits, refs
  and evidence preserved, and the Run is Blocked with the reason `no_progress` and never Completed. Merging arrives with
  M4. The default `execution.maxConcurrency` is 2. Until M4, make Phases that must both land depend on each other, or
  run with `maxConcurrency` 1, where one Phase is in flight at a time and every plan integrates. The Implementer
  processes do run concurrently when the limit allows it; that is what the acceptance test of M1b shows.
- **Untracked files that setup creates must be ignored.** A file that a `workspace.setup` command creates in a Phase
  worktree and that Git does not ignore enters the change set of the Phase, and is outside its change scope unless the
  scope allows it. Put such files in `.gitignore`. Bellona checks this when it prepares the Run: after the setup commands
  ran in the fresh integration worktree, and before the baseline checks and any agent, it reads the status of that
  worktree, and a setup that leaves a tracked file changed, moves HEAD or leaves a file that Git does not ignore blocks
  the Run with `missing_environment`. The detail names the first paths. So `workspace.setup` must leave no tracked
  change and only ignored untracked files in a fresh worktree. The base commit and the setup are frozen in the Run, so
  what you can fix and `resume` is the environment: ignore what the setup writes in `.git/info/exclude` or in your
  global ignore file, and the preparation runs again in a new worktree. A `.gitignore` that you commit, or a changed
  `workspace.setup`, needs a new Run (`cancel` this one). A setup that appends to a file that the change scope covers is
  blocked the same way, instead of failing every Phase one by one.
- **A setup or a check must not change a tracked file.** The checks of a candidate and the final checks run in
  worktrees that must keep the commit they check. Bellona reads the status of such a worktree after the
  `workspace.setup` commands and after each check, and a tracked file that differs from the commit, or a HEAD that
  moved, ends the round: a check that does it fails (the Phase waits in `Recovering` with `checks_failed`; in the final
  verification the Run is Blocked with `needs_user`) and the checks after it are not started, and a setup that does it
  blocks the Run with `missing_environment`. A project whose setup or checks rewrite a tracked file, such as a
  lockfile, cannot pass verification until they stop doing that. Untracked byproducts of a check, such as a cache or
  coverage output, are tolerated, and the later checks of the same round see them.
- **Some changes always fail a Phase.** The scope report cannot hold a path with a backslash or with bytes that are
  not valid UTF-8: a change set that has one is not inspected in full, and never passes. A change to a submodule, or a
  repository that an agent or a setup command creates inside the worktree, is a scope violation as well, and so is a
  commit that leaves the scope or touches a protected file even when a later commit takes the change back out:
  every commit the agent made is checked, and a range of more than 1024 commits is a violation too. In each case the
  Phase waits in `Recovering` with the cause `scope_violation` and the scope report, and nothing is snapshotted.
- **No retry, no replanning and no Evaluator.** A Phase whose Implementer fails, reports something other than
  `implemented`, leaves its change scope or fails a check waits in `Recovering`; when nothing can progress the Run is
  Blocked with `no_progress`, and `resume` blocks it again. A failed final verification blocks the Run with
  `needs_user`. The candidate and its evidence are kept, and `inspect` shows why.
- **The plan is written by hand.** The Planner that writes it arrives in M2, with the approval of a plan, the
  Coordinator and per-Phase effort. The Implementer does not yet get the commands of its Phase's checks; Bellona runs
  them itself.
- **A signal cancels the Run** (above) and cannot pause it.
- **Hooks and signing are switched off for Bellona's Git commands, filters are not.** Bellona runs Git with hooks, the
  hooks that the Git configuration defines (Git 2.54 and later) included, and with commit signing switched off, so no
  hook of your repository runs for its internal commits and ref updates. Clean and smudge filters, such as Git LFS,
  still run when a worktree is checked out and when a change set is snapshotted, because the checkout and the snapshot
  would differ from what your own Git records without them. One gap remains on Git 2.54 only: a configuration-based
  hook that only a conditional include defines (`includeIf "gitdir:..."`, for the Git directory of a linked worktree)
  can still run while `git worktree add` creates a worktree. Use Git 2.55 or later, which switches hooks off by event.
- **Replace refs are ignored and a repository with a grafts file is refused.** An agent works in a worktree of your
  repository and can write to its shared Git directory, so it can add replace refs (`git replace`) and a grafts file
  (`.git/info/grafts`), which make Git report other parents than the real ones. Bellona never reads replace refs
  (`GIT_NO_REPLACE_OBJECTS=1` for every Git command) and never reads a grafts file (`GIT_GRAFT_FILE=/dev/null`), so the
  scope check sees the commits as they are. Your own Git still reads a grafts file, so `run` refuses a repository that
  has one, naming the file, and a grafts
  file that appears while a Run is working blocks the Run with `missing_environment` before anything is snapshotted or
  integrated. Remove the file (Bellona never deletes it) and `resume`.

## Development

Go and the other tools come from the Nix flake. Run the tests with:

```sh
nix develop --command go test -race ./...
```

Lint the tree with golangci-lint; the tree must report `0 issues.`:

```sh
nix develop --command golangci-lint run ./...
```

[AGENTS.md](AGENTS.md) lists the other checks that CI runs (formatting, `go vet`, the requirements index and
`govulncheck`). The tests never start the real Claude Code CLI: they run the commands against a stub of it
(`internal/testutil/claudestub`) in temporary repositories.

In a checkout where `flake.nix` is not yet tracked by Git, use `nix develop path:. --command ...` instead.
