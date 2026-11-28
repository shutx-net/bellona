# Bellona

Bellona is a local-first workflow engine that runs existing coding agents as external processes and controls
planning, implementation, evaluation and verification. It does not replace Claude Code or Codex; it is a control
layer above them. Reasoning and semantic judgements are left to the models, while execution order, dependencies,
retries, state transitions and completion criteria are controlled by ordinary code. The engine is written in Go
with the standard library only and targets Linux.

## Status

Pre-release. The current milestone is M1a, the agent runtime, on top of the M0 core contracts (domain types, the Run,
Phase and Attempt transition tables, the event journal with a pure reducer and replay, manifest freezing and
compatibility, and the first formats and sample tasks of the evaluation infrastructure). The agent runtime contract
and the Claude Code adapter launch and supervise one agent as an external process: the launch intent is recorded
before the launch, the agent runs with an explicit environment and argument list, and its result is captured and
validated. Timeouts and staged cancellation stop a Turn that overruns, and the launch receipt, the calls that the host
refused and the usage are recorded per Turn. Bellona still has no `run` command: that arrives with the workspace
pipeline in M1b, so for now an agent is launched only through the engine's library API, and tests drive it against a
stub of the Claude Code CLI. The only command is `bellona version`.

See [SPEC.md](SPEC.md) for the architecture and the roadmap, and [AGENTS.md](AGENTS.md) for the package layout,
the development commands and the project rules.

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
`govulncheck`).

In a checkout where `flake.nix` is not yet tracked by Git, use `nix develop path:. --command ...` instead.
