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
4. After an Implementer ends, Bellona inspects the actual change set against the Phase's change scope, snapshots it
   as a candidate commit, and runs the mechanical checks itself. An agent's report of success is never enough.
5. A verified candidate is integrated into the integration ref by fast-forward, one at a time.
6. When every Phase is accepted, Bellona runs the final checks in a fresh worktree at the final integration commit.
   Only then is the Run `Completed`. It never declares completion on a failure.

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
  there is no list of trusted projects: you pass the flag for every Run.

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
- M1b cannot honour three defaults, and `run` refuses a Run that asks for them: `execution.requirePlanApproval` must
  be `false`, `verification.independentReview` must be `none`, and `execution.strategy` must be `phased`. Set them in
  a file, or opt out for one Run with `--plan-approval=false --review none` (and `--strategy phased`).
- `workspace.requireCleanRepository` is `true` by default: the working tree must have no uncommitted change and no
  untracked file that Git does not ignore. A `bellona.json` that you have not committed counts, so commit it, ignore
  it, or use the user file.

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
`cancel` also work while a Run executes, from another terminal; `resume` needs the Run to be suspended:

| Command | What it does |
| --- | --- |
| `bellona status <run-id>` | The state, the reason of a suspension, and the state of each Phase |
| `bellona inspect <run-id>` | Also the Attempts, the candidates, the evidence of every check, and every worktree with its changes |
| `bellona logs <run-id> [<path>]` | List the logs of the Run, or print one |
| `bellona resume <run-id>` | Continue a Blocked Run after you fixed the cause; it never reads the plan file again |
| `bellona cancel <run-id>` | Cancel a Run, also one that another terminal executes (the request is picked up within a second) |
| `bellona version` | The engine and contract versions |

Ctrl-C (or SIGTERM) sent to `run` or `resume` cancels the Run: the agents are stopped in stages, and the Run ends
`Cancelled`. It does not pause it.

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
  `workspace.root` is set), never inside your working tree. Every one is a fresh checkout and none is reused or
  cleaned: `integration/NNNN` for each preparation of the Run, `rev-NNNN/<phase-id>/NNNN` for each start of a Phase,
  and `final/NNNN` for each final verification. `bellona inspect` lists them with their paths, and marks one that
  holds changes that nothing preserves.
- Refs in your repository: `refs/bellona/runs/<run-id>/integration`, and one candidate ref per Implementer Attempt,
  `refs/bellona/runs/<run-id>/candidates/<attempt-id>`, which keep the candidates reachable. Your branches and tags
  are never changed.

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
  scope allows it. Put such files in `.gitignore`.
- **No retry, no replanning and no Evaluator.** A Phase whose Implementer fails, reports something other than
  `implemented`, leaves its change scope or fails a check waits in `Recovering`; when nothing can progress the Run is
  Blocked with `no_progress`, and `resume` blocks it again. A failed final verification blocks the Run with
  `needs_user`. The candidate and its evidence are kept, and `inspect` shows why.
- **The plan is written by hand.** The Planner that writes it arrives in M2, with the approval of a plan, the
  Coordinator and per-Phase effort. The Implementer does not yet get the commands of its Phase's checks; Bellona runs
  them itself.
- **Ctrl-C cancels the Run** (above) and cannot pause it.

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
