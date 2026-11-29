# Bellona — Architecture Specification

- Status: Proposed / pre-implementation
- Scope: Local-first agent workflow engine for software development
- Initial platform: Linux
- Core language: Go (standard-library-first; no third-party Go modules targeted for MVP)
- Workspace isolation: Git worktree only; no Bellona-managed sandbox
- Execution model: Daemon-optional; foreground CLI for MVP
- Durability: Local file journal, immutable artifacts, explicit reconciliation
- Scheduling: Bounded parallel DAG execution and isolated phase worktrees are MVP requirements

## Conventions

The key words MUST, MUST NOT, SHOULD, SHOULD NOT, and MAY are to be interpreted as described in RFC 2119 and RFC 8174 when, and only when, they appear in capitals.

The requirements are in §4 to §15, §17 to §19, and §22, except §11.3. In those sections, a sentence in the imperative ("Record…", "Do not…") or a sentence that uses "must" states a requirement with the force of MUST, unless it uses SHOULD or MAY. A sentence about later or optional work, such as a feature to consider after the MVP, is a plan and not a requirement.

The following are informative: §1 to §3, diagrams, JSON and command examples, §11.3, §16, §20, §21, and §23.

Appendix A gives each requirement an identifier, a milestone, and a strength. It adds no rules. The body states each rule; where the two differ, the body prevails and the index is corrected. A rule that the index does not list is still binding.

## 1. Overview

Bellona is a local-first workflow engine that runs existing coding agents as external processes and controls planning, implementation, evaluation, and verification.

Rather than replacing Claude Code or Codex, Bellona operates as a control layer above them. Unlike orchestrators primarily concerned with issue-level job management, Bellona focuses on the execution flow within individual development tasks.

> Non-deterministic reasoning, deterministic execution.

Reasoning and semantic judgments are delegated to LLMs, while execution order, dependencies, logical role responsibilities, retries, state transitions, and completion criteria are controlled programmatically. OS-level access control is outside the scope of the initial implementation.

## 2. Goals and non-goals

### Goals

- Local-first: No external database or persistent service is required.
- Harness-agnostic: Support Claude Code, Codex, and other harnesses through a common interface.
- Deterministic execution: Prevent state transitions that bypass planning or verification gates.
- Adaptive effort: Allow models to be configured while letting the LLM select effort according to the task or phase.
- Artifact-driven communication: Use structured artifacts for handoffs between agents.
- Independent evaluation: Separate implementation from quality evaluation.
- Recoverability: Reconcile execution state and artifacts after abnormal termination and resume when appropriate.
- Parallel execution: Launch agents for independent phases concurrently, with the engine controlling dependencies, concurrency limits, workspace separation, and integration verification. Sequential execution is a special case with a concurrency limit of one.
- Human-in-the-loop: Present structured decisions to users, accept natural-language answers outside the offered choices, and support safe suspension and resumption.
- Observability: Make execution history, decision rationale, verification results, and execution parameters traceable.

### Non-goals for the initial release

- Implementing an LLM inference runtime or a coding agent itself.
- Distributed workers, clustering, multi-tenancy, or a persistent daemon.
- Continuous synchronization with issue trackers.
- A custom general-purpose workflow DSL or an arbitrary-code plugin framework.
- Dependencies on SQLite or other databases.
- A Bellona-managed sandbox, containers, OS-level access control, or management of harness sandbox settings.
- Frameworks or general-purpose parsers requiring third-party Go libraries. The MVP targets standard-library-only implementation.
- Automatic commits to user branches, pushes, pull request creation, or production deployment. Internal commits on Bellona-managed refs for artifact preservation and integration are part of the MVP (§10.2).

## 3. System architecture

```mermaid
flowchart TD
    U[User / CLI] --> E
    C[Configuration] --> E
    subgraph Control[Control Plane - Go]
        E[Workflow Engine / FSM]
        E --> S[Scheduler]
        E --> P[Policy Manager]
        E --> V[Verification Engine]
        E --> A[Artifact Manager]
        E --> J[Event Journal / State Projection]
        E --> R[Agent Runtime Interface]
        E --> W[Workspace Manager]
        E --> H[Interaction Manager]
        E --> REC[Recovery Manager]
        E --> CB[Context Builder]
        E --> BM[Budget Accounting]
        R --> PS[Process Supervisor]
    end
    H <--> U
    R --> CC[Claude Code Adapter]
    R --> CX[Codex Adapter]
    CC --> L[Agent Sessions]
    CX --> L
    L --> Roles[Coordinator / Planner / Implementer / Evaluator]
    Roles --> O[Untrusted candidate artifacts]
    O --> A
    W --> WS[Run integration / isolated Phase worktrees]
    L --> WS
    V --> WS
    A --> FS[File-based artifact store]
    J --> FS
```

### Components

| Component | Responsibility |
| --- | --- |
| Workflow Engine | Sole authority for state transitions. Controls execution order, failure branches, and termination conditions. |
| Scheduler | Manages phase dependencies, concurrency, and runnable phases. |
| Policy Manager | Validates role-specific model configuration, permitted effort values, budgets, retry and time limits, and logical role restrictions. |
| Agent Runtime | Abstracts host-specific launch, resume, cancellation, and event collection. |
| Verification Engine | Performs typed JSON validation, semantic checks, diff inspection, tests, linting, and other checks; produces evidence. |
| Artifact Manager | Validates and stores artifacts, associating them with revisions and attempts. |
| Event Journal | Appends state changes and preserves execution history. |
| State Projection | Derives current Run, Phase, and Attempt state from events. |
| Workspace Manager | Prepares Git workspaces, manages base revisions, obtains diffs, and handles integration. |
| Interaction Manager | Validates and presents structured questions, adds Other, validates and persists answers, and passes them to the resume target. |
| Recovery Manager | Reconciles uncertain attempts, classifies errors, and determines whether retries or replanning are permitted. |
| Context Builder | Selects role-specific input artifacts, manages size, and constructs handoff context when a session is lost. |
| Budget Accounting | Accounts for execution limits, usage, and retry counts within a single Run. |
| Process Supervisor | Handles process launch, termination, reaping, and timeouts within the adapter. |

These are logical responsibilities, not a requirement to implement each as a separate service or package. The MVP implements only the necessary small Go components.

## 4. Agent roles

Because the term Orchestrator can refer to either a program or an LLM, Bellona calls the program-side component the Workflow Engine and the LLM-side component the Coordinator.

| Role | Kind | Responsibilities | Production code | Plan |
| --- | --- | --- | --- | --- |
| Workflow Engine | Program | Execution control, state transitions, acceptance gates | No direct edits | Accept/version only |
| Coordinator | LLM | Strategy selection, initial effort, exception handling, resource allocation | Read-only | Propose only |
| Planner | LLM | Investigation, design, phase decomposition, acceptance criteria, per-phase effort | Read-only | Produce/revise |
| Implementer | LLM | Implementation, fixes, and tests for the assigned phase | Write in assigned workspace | Read-only |
| Evaluator | LLM | Independent assessment of specification compliance, quality, and regressions | Read-only | Read-only |
| Verification Engine | Program | Mechanical verification and evidence generation | No direct edits | Read-only |

The Coordinator is not a continuously running parent agent. It is launched only when reasoning is needed, such as initial strategy selection, Planner effort selection, failure analysis, replanning, or retry decisions.

The Planner and Evaluator may inspect source code but must not modify it. The table describes logical role contracts, not mandatory OS access controls. Every role runs in a Bellona-managed worktree, never in the user's working tree. Bellona compares the tracked files of the worktree before and after each execution of a read-only role; a change to them is a role contract violation (§14.1), and the output of that Attempt is not accepted. Untracked byproducts of running the software or its tests are not a violation; they are discarded when the worktree is reset (§10.2). Evaluator verification commands run in the Phase worktree after the candidate has been snapshotted (§10.2), or in a dedicated verification worktree checked out at the commit under review. The Evaluator SHOULD exercise the software, for example by running it or its tests, and not only read the diff. A role that can run commands cannot be made read-only by tool restrictions alone, so for such a role the worktree comparison is the check that its contract held.

Agents may report their own completion but cannot determine whether a phase or Run is accepted. The engine verifies the required evidence before granting acceptance.

## 5. Domain model

- **Run**: A workflow execution for one user request.
- **Plan Revision**: An immutable version of an accepted plan. Replanning creates a new revision.
- **Phase**: A unit of work in a plan, with dependencies, acceptance criteria, and an intended change scope.
- **Attempt**: One execution of one role, for a Phase (Implementer, Evaluator) or for the Run (Planner, Coordinator). Every retry receives a new ID, and an Evaluator's execution is an Attempt of its own.
- **Agent Session**: Host-specific conversation and execution context, with a lifecycle independent of a Phase.
- **Turn**: One instruction and its response. An Attempt consists of one Turn, plus one further Turn for each structured-output repair and each continuation after user input. In the MVP, each Turn is one CLI process.
- **Process**: An OS process such as an agent CLI. It need not correspond one-to-one with a Session or Turn.
- **Run Manifest**: A frozen record of configuration, role definitions, contracts, and Runtime information at execution start.
- **Artifact**: Structured output such as plans, results, reviews, and evidence, associated with the Run, Plan Revision, Phase, and Attempt.
- **Event**: A state change committed by the engine, distinct from raw events received from agents.
- **Interaction Request**: A collection of questions requiring user judgment, associated with the originating role, Attempt, plan revision, and resume target.
- **User Answer**: A selection or free-text answer submitted by the user and validated and recorded by Bellona.

In the MVP, a session belongs to one role and one worktree. The engine resumes a session in three cases: to continue an Attempt (structured-output repair or continuation after user input), to run a repair Attempt for the same Phase in the same worktree, and to run a later Planner Attempt of the same Run (plan-validation retries, plan changes requested by the user, and replanning). Reusing a session across Phases is deferred (M6): each Phase has its own worktree, so the session's context would refer to the paths and state of a different worktree. Multiple active Attempts must not run concurrently in one session. An Evaluator must not reuse an Implementer session.

Resuming the Planner keeps its investigation of the codebase. Before a resumed Planner Turn, update the Planner's worktree to the current integration commit, and take the baseline for the role-contract comparison (§4) after that update. Tell the Planner which commits were integrated since its previous Turn and which files they changed. If the session no longer exists, start a new session with the handoff context (§12.3).

## 6. Workflow and state transitions

The initial implementation uses a fixed state machine written in Go. Declarative workflow definitions will be considered only when multiple workflows are actually needed.

Bellona tracks three separate state machines: the Run, each Phase, and each Attempt. The state of the Run must not be overwritten with the state of a single Phase, and multiple Phases may be in different states during a Run. The transition tables below are normative; the diagrams are informative. The engine rejects every transition that is not listed.

### Run states

```mermaid
stateDiagram-v2
    [*] --> Created
    Created --> StrategySelection
    StrategySelection --> Planning
    Planning --> PlanValidation
    PlanValidation --> Planning
    PlanValidation --> WaitingApproval
    PlanValidation --> Executing
    WaitingApproval --> Executing
    WaitingApproval --> Planning
    WaitingApproval --> Cancelled
    Executing --> Planning
    Executing --> FinalVerification
    FinalVerification --> FinalEvaluation
    FinalVerification --> Completed
    FinalVerification --> Planning
    FinalEvaluation --> Completed
    FinalEvaluation --> Planning
    Completed --> [*]
    Cancelled --> [*]
```

The diagram omits the suspended states `WaitingForUser`, `Blocked`, and `RecoveryRequired`, which can be entered from the states named in the table and return to the recorded resume state.

| From | Condition | To |
| --- | --- | --- |
| `Created` | Manifest frozen, workspaces prepared (§13), baseline checks passed (§9) | `StrategySelection` |
| `Created` | Baseline checks failed or the environment is missing | `Blocked` |
| `StrategySelection` | No decision is delegated to the Coordinator, or its decision is validated | `Planning` |
| `Planning` | Plan candidate received | `PlanValidation` |
| `PlanValidation` | Invalid, retry allowed | `Planning` |
| `PlanValidation` | Valid, approval required | `WaitingApproval` |
| `PlanValidation` | Valid, no approval required | `Executing` |
| `WaitingApproval` | Approved (bound to the plan hash, §6.2) | `Executing` |
| `WaitingApproval` | Changes requested with user feedback | `Planning` |
| `WaitingApproval` | Rejected | `Cancelled` |
| `Executing` | All Phases `Accepted`; no active Attempts, unresolved questions, or pending integrations | `FinalVerification` |
| `Executing` | Replan authorized and all active Attempts terminated and reconciled | `Planning` |
| `Executing` | No Phase can make progress, and replanning is not authorized | `Blocked` |
| `FinalVerification` | Checks passed, final review required | `FinalEvaluation` |
| `FinalVerification` | Checks passed, all reviews satisfied | `Completed` |
| `FinalVerification` | Checks failed | `Planning` (repair replanning) |
| `FinalEvaluation` | Accepted, evidence current | `Completed` |
| `FinalEvaluation` | Rejected | `Planning` (repair replanning) |
| `FinalEvaluation` | Evaluator execution failed or returned invalid output, retry allowed | `FinalEvaluation` (new Evaluator Attempt) |
| `StrategySelection`, `Planning`, `Executing`, `FinalEvaluation` | Validated question request and all execution processes reaped | `WaitingForUser` |
| `WaitingForUser` | All mandatory answers received and freshness checks passed (§6.2) | Recorded resume state |
| Any nonterminal state | A Run-wide limit is reached (replan count, Run time, budget, or retries of a Planner, Coordinator, or final Evaluator Attempt), or the issue cannot be resolved without the user, such as a missing environment | `Blocked` |
| `Blocked` | User resumes after resolving the cause or amending the policy (§6.3) | Recorded resume state |
| Any nonterminal state | Unknown external execution outcome | `RecoveryRequired` |
| `RecoveryRequired` | Reconciled (§12.1) | Recorded resume state |
| Any nonterminal state | Cancellation requested and all active Attempts terminated and reconciled | `Cancelled` |

`Completed` and `Cancelled` are the only terminal Run states. `WaitingForUser`, `Blocked`, and `RecoveryRequired` are suspended states: the engine records the state to resume, no agent process is running, and the Run can continue later.

`WaitingForUser` represents a pending design decision and is distinct from `WaitingApproval` (pending plan approval) and `Blocked` (unresolvable issue or execution limit reached). Any role may request input, and after an answer execution returns to the resume target recorded by the engine. See §6.1.

`StrategySelection` launches the Coordinator only when a decision is delegated to it, such as Planner effort with `decidedBy: coordinator`. Otherwise the engine passes through this state without launching an agent.

Plan approval offers three responses: approve, request changes, and reject. Requested changes return to the Planner with the user's feedback; they are recorded separately and do not consume the replan counter. Only rejection cancels the Run.

A final verification or final evaluation failure has no single owning Phase. The engine returns to `Planning`, and the Planner adds repair Phases as a new Plan Revision based on the current integration commit (§10.2). Repair replanning consumes the replan counter. The Direct strategy may omit the Planner but must not bypass mandatory gates.

The engine reads the tables as follows. "Any nonterminal state" includes the suspended states, so a suspended Run can still be blocked, marked `RecoveryRequired`, or cancelled. A row whose source is "any" state never produces a transition from a state to itself; the only self-transitions are the rows that name one, which start a new Evaluator Attempt. Suspensions nest: entering a suspended state records the state that was left, and resuming returns to it, even when that state is itself suspended. Each row is committed by exactly one event, and the event that persists an Implementer's launch intent also moves its Phase from `Ready` to `Running`.

### Phase states

```mermaid
stateDiagram-v2
    [*] --> Pending
    Pending --> Ready
    Ready --> Running
    Running --> Verifying
    Running --> Recovering
    Verifying --> Evaluating
    Verifying --> IntegrationPending
    Verifying --> Recovering
    Evaluating --> IntegrationPending
    Evaluating --> Recovering
    IntegrationPending --> Integrating
    Integrating --> Accepted
    Integrating --> Recovering
    Recovering --> Ready
    Recovering --> Failed
    Accepted --> Superseded
    Accepted --> [*]
    Failed --> [*]
    Superseded --> [*]
```

| From | Condition | To |
| --- | --- | --- |
| `Pending` | All dependencies `Accepted` | `Ready` |
| `Ready` | Slot and all required locks acquired; launch intent persisted | `Running` |
| `Running` | Implementer reported `implemented` and its process was reaped | `Verifying` |
| `Running` | Execution failed, output invalid, or a status other than `implemented` reported | `Recovering` |
| `Verifying` | Checks passed, phase review required | `Evaluating` |
| `Verifying` | Checks passed, review deferred to final evaluation | `IntegrationPending` |
| `Verifying` | Change scope violated, or checks failed on the candidate snapshot (§10.2) | `Recovering` |
| `Evaluating` | Accepted verdict received | `IntegrationPending` |
| `Evaluating` | Rejected verdict received | `Recovering` |
| `Evaluating` | Evaluator execution failed or returned invalid output, retry allowed | `Evaluating` (new Evaluator Attempt) |
| `Evaluating` | Evaluator retries exhausted | `Recovering` |
| `IntegrationPending` | Selected by the serialized integration queue | `Integrating` |
| `Integrating` | Integrated, post-integration evidence valid, integration ref advanced | `Accepted` |
| `Integrating` | Git conflict or post-integration checks failed | `Recovering` |
| `Recovering` | Retry authorized | `Ready` (new Attempt) |
| `Recovering` | The Phase cannot succeed under the current plan and needs replanning | `Failed` |
| `Running`, `Evaluating`, `Recovering` | Validated question request | `WaitingForUser` |
| `WaitingForUser` | Answers received | Recorded resume state |
| `Running`, `Verifying`, `Evaluating`, `Integrating` | Unknown external execution outcome | `RecoveryRequired` |
| `RecoveryRequired` | Reconciled (§12.1) | State determined by reconciliation |
| `Accepted` | A new Plan Revision does not carry the acceptance over | `Superseded` |
| Any state except `Accepted` and `Superseded` | A new Plan Revision removes or redefines the Phase | `Superseded` |

`Recovering` is the state in which the engine classifies the failure (§14.1) and, where reasoning is needed, launches the Coordinator. A Phase that has reached its retry limit stays in `Recovering` and waits: a policy amendment (§6.3) lets it receive a new Attempt, and replanning supersedes it. `Failed` ends a Phase within its Plan Revision; only replanning can replace it. Neither condition blocks the Run by itself, and neither changes the state of independent Phases, which continue (§10). The Run becomes `Blocked` only when no Phase can make progress and replanning is not authorized.

Reconciliation (§12.1) moves a Phase out of `RecoveryRequired` to `Ready`, `Running`, `Verifying`, `Evaluating`, `IntegrationPending`, `Integrating`, `Accepted`, or `Recovering`. It never moves a Phase to `Failed` directly: `Failed` is reached only from `Recovering`.

### Attempt states

An Attempt is one execution of one role: an Implementer or Evaluator working on a Phase, or a Planner or Coordinator working for the Run. Evaluator executions are Attempts of their own, distinct from the Implementer Attempt they review.

| From | Condition | To |
| --- | --- | --- |
| `Scheduled` | Launch confirmed | `Running` |
| `Scheduled` | Launch did not occur (confirmed by reconciliation) | `Abandoned` |
| `Running` | Valid output received and process reaped | `Finished` |
| `Running` | Process failed or output invalid after permitted repairs | `Failed` |
| `Running` | Turn timeout | `TimedOut` |
| `Running` | Cancelled and process reaped | `Cancelled` |
| `Running` | Validated question request and process reaped | `WaitingForUser` |
| `WaitingForUser` | Answers received and the session resumed (next Turn) | `Running` |
| `WaitingForUser` | Session cannot be restored | `Abandoned` (a new Attempt continues, §6.1) |
| `Scheduled`, `Running` | Outcome cannot be determined | `Unknown` |
| `Unknown` | Reconciled (§12.1) | `Finished`, `Failed`, or `Abandoned` |

`Abandoned` Attempts do not consume failure or retry counts. When a failed Planner, Coordinator, or Evaluator Attempt is retried within its limit, the Run and Phase states do not change; the retry is a new Attempt in the same state.

### Mandatory invariants

1. Do not start implementation until an accepted plan exists (or a task contract for Direct execution).
2. A Phase may start only after all its dependencies have been accepted.
3. Do not infer implementation success solely from the process exit code.
4. Accept only artifacts and evidence corresponding to the current Attempt and Plan Revision.
5. Do not grant acceptance if mandatory checks have failed, not run, or become stale.
6. If review is mandatory, an acceptance verdict from an independent Evaluator is required.
7. Complete a Run only after all phases are accepted and final verification of the integrated artifacts succeeds.
8. Stop when retry, replan, time, cost, or other permitted limits are exceeded.
9. Only the Workflow Engine may perform state transitions and artifact acceptance through the supported engine path. Agents must not edit state files or accepted artifacts. The MVP does not, however, provide security guarantees against direct modification by the same OS user.

10. Do not start work that depends on an unanswered mandatory question. Do not accept questions or recommendations as answered or approved by the LLM itself.
11. Do not equate an uncertain external execution outcome with failure. Do not repeat the same work until reconciliation is complete.
12. Freeze the workflow, configuration, and role definitions at Run start. Afterwards, only an explicit, journaled user policy amendment may change execution limits (§6.3). Stop if compatibility cannot be established on resume.
13. State reconstruction through replay must have no side effects. Do not rerun accepted phases while their evidence remains valid.
14. Prohibit concurrent Attempts for the same Phase or Session. A single control loop manages slot reservation, release, and state changes.
15. Produce parallel-phase artifacts in independent worktrees and commit integration, verification, and acceptance serially. Dependencies must be both integrated and accepted. The integration ref only moves forward within a Run.
16. On replanning or cancellation, stop new dispatches and safely terminate and reconcile active Attempts before committing a revision change or termination.

### Recovery decisions

| Condition | Action |
| --- | --- |
| Invalid plan / output | Return schema errors and regenerate within the permitted limits. |
| Mechanical check failed | Collect failure evidence and request a fix or root-cause analysis. |
| Semantic rejection | Pass findings to the Implementer; replan if the plan is defective. |
| Change scope violated | Preserve the worktree state and do not snapshot or integrate it. Have the Implementer remove the out-of-scope changes, or ask the Planner to amend the scope in a new Plan Revision. |
| Insufficient reasoning | The Coordinator may propose a change in effort. |
| Missing environment / permissions | Stop as `Blocked` and report the required user action (§14.1). Ask the user instead only when an answer, rather than a change to the environment, resolves it. Do not attempt to resolve this by increasing effort. |
| Unknown external execution state | Do not automatically rerun before reconciling the workspace, session, and artifacts. |
| Retry or budget exhausted | A Phase at its retry limit waits in `Recovering` while independent Phases continue. When no Phase can make progress, or a Run-wide limit is reached, mark the Run as `Blocked` and report the reason and recovery steps (§6.3). |

Replanning never rewinds the integration ref. The Planner produces the new Plan Revision against the current integration commit and is told which Phases are already integrated. A Phase in the new revision keeps its `Accepted` state only if a Phase with the same ID was `Accepted` in the previous revision and its definition digest and the definition digests of all its transitive dependencies are unchanged. The definition digest covers every Phase field except `execution` and `evaluation`. Every other previously accepted Phase becomes `Superseded`: its commits stay in the integration history, and any rework is expressed as new Phases on top of the current integration commit. Preserve historical evidence.

### 6.1 Human-in-the-loop (HITL)

Bellona provides a common question-and-answer interface independent of harness-specific question tools. When user judgment is needed, an agent returns structured final output indicating `needs_user_input` together with a collection of questions, rather than ordinary chat prose. In the MVP, questions are presented after the non-interactive CLI execution finishes. Relaying native harness input-request events during execution is a future adapter extension.

```mermaid
sequenceDiagram
    participant P as Planner session
    participant B as Bellona
    participant U as User
    P->>B: needs_user_input + questions
    Note over P: Turn completes; CLI process exits
    B->>B: Validate and persist request
    B->>U: Present questions + Other
    U->>B: Submit selections or natural language
    B->>B: Validate and persist answers
    B->>P: Resume session with questions and answers
    P->>B: Updated plan or further questions
    B->>B: Validate plan before implementation
```

- Any Coordinator, Planner, Implementer, or Evaluator may request input. The Workflow Engine may also request approval, but approvals and design questions use distinct event contracts.
- The Planner asks questions when user intent needs clarification, such as ambiguous specifications, multiple reasonable designs, or irreversible changes. It must not interrupt the user for matters it can investigate or decide independently, or merely to select effort.
- When a question is accepted, the engine records its origin, session ID, target revision, and resume state. In the MVP, new dispatches across the Run stop; already-running independent Attempts are supervised until they finish safely, and their results are saved. Commit `WaitingForUser` only after all execution processes are reaped. Defer new integrations after the question arises and reconcile assumptions after answers arrive. Continuing to dispatch independent phases while limiting the scope of a question is a future feature.
- In interactive mode, only Bellona waits on standard input. Agent CLI processes have exited normally, and no inference requests are made while waiting for input.
- In non-interactive mode, persist questions and results from already-started Attempts, reap all execution processes, and then exit Bellona itself. Use a dedicated exit code to signal pending input and allow answers and resumption later. The exact exit code will be defined during implementation.
- Waiting for user input is a normal state and does not consume failure, retry, or replan counts. Execution time limits apply to active processing (§11.2). Time spent waiting for input is measured separately and, by default, does not count toward them.
- Resume the originating session after all mandatory questions have been answered. The resumed execution is the next Turn of the same Attempt, in the same worktree. If the session cannot be restored, mark the Attempt `Abandoned` and continue in a new Attempt and a new session of the same role using the original request, current plan, questions, and answers. If one of these handoff inputs is missing, stop as `Blocked` instead. Reconcile workspace state before resuming work that makes actual changes.
- Answers to Planner questions (including Other) are interpreted by the Planner and incorporated into the plan. Do not pass them directly to the Implementer and bypass plan validation. If an answer to another role requires a plan change, return to the Planner and validate the revised plan.
- Follow-up questions are allowed. Do not fill in unanswered questions automatically on EOF, cancellation, or partial answers. Handle the harness's own tool-permission approvals separately, without altering existing approval settings. Bellona adds permission arguments in two cases only: it removes the tools that start other agents from roles that may not delegate (§11.1), and it generates the rules of scope enforcement when the user enables it (§14).

### 6.2 Input freshness and approval binding

Associate questions and approvals with the originating Attempt, plan revision, relevant base commit, and required artifact identifiers. Treat accepting answers and resuming execution as separate operations. Acquire the Run lock on resume and check whether the worktree or plan assumptions have changed. Do not automatically rebase an existing Run just because the original repository's HEAD has advanced. If changed assumptions affect execution, require Planner reassessment, further questions, or an explicit user decision.

Record question cancellation and invalidation as events. Bind approval to the hash of the relevant plan or artifact, and never reuse it as approval of a modified version. For duplicate answers with identical content, return the existing result or reject the duplicate; do not silently overwrite an existing answer with different content. Design questions, approvals, and harness tool-permission requests have separate contracts.

### 6.3 Blocked runs and policy amendment

`Blocked` is a suspended state, not a terminal one. When a Run becomes `Blocked`, the engine records the reason, the state to resume, and the recovery steps, reaps all execution processes, and exits. Accepted Phases, their evidence, and the integration ref are preserved.

The user continues a `Blocked` Run with `resume` after resolving the cause, for example by fixing the environment or authentication. If the cause is an exhausted limit, the user may raise that limit with an explicit policy amendment. A policy amendment:

- is requested only by the user through the CLI, never by an LLM or by lower-priority configuration;
- may change only execution limits (retry and replan limits, the Run time limit, and per-Turn step and cost caps), not role definitions, contracts, or the workflow. Each change names the limit by its configuration key (`maxPhaseRetries`, `maxReplans`, `timeout`, `maxAgentSteps`, or `maxTurnCostUsd`) and gives the value in canonical text, with `unlimited` for a cap that is not set. The Turn, startup, and Phase timeouts and the cancellation grace period (§14) are frozen with the policy and cannot be amended;
- is accepted only while the Run is `Blocked`;
- is appended to the journal as a `PolicyAmended` event that records the previous value, the new value, and the time. The frozen `manifest.json` and `policy.json` are not rewritten; the effective policy is derived from them plus the amendments in the journal.

After an amendment that raises the Phase retry limit, a Phase waiting in `Recovering` receives a new Attempt. After one that raises the replan limit, replanning can be authorized again. Without an amendment, resuming a Run whose limit is still exhausted returns it to `Blocked`. In M1b, `resume` continues `Blocked` Runs only: it refuses a Run in `RecoveryRequired`, `WaitingForUser`, or `WaitingApproval` and a finished Run, and policy amendments arrive with M3.

## 7. Adaptive effort allocation

Separate model selection from effort selection.

- **Model:** Configure per role through harness settings. Explicit user configuration takes precedence.
- **Initial Coordinator effort:** Start with a configured fixed value or the host default (bootstrap).
- **Planner effort:** A configured fixed value, or selected by the Coordinator based on the initial task when delegated.
- **Implementer effort:** The Planner selects it per phase.
- **Evaluator effort:** The Planner proposes it in the plan based on the evaluation target and risk: per Phase for phase reviews, and once for the final evaluation. Starting an Evaluator does not require a Coordinator launch.
- **Recovery effort:** The Coordinator analyzes the failure and proposes a change.

Do not require users to specify effort every time. The LLM considers complexity, uncertainty, impact, risk, previous failures, and other relevant factors when selecting effort. Reasoning effort may vary between phases even when the model is fixed.

### Capability-aware execution

The adapter exposes supported effort values for each execution host and model; the Policy Manager narrows the permitted range. Present only selectable options to the LLM.

Do not assume that `high` represents the same amount of reasoning across vendors. If the host does not support setting effort or changing it on resume, do not claim the setting was applied. Follow an explicit fallback policy: create a new session, execute with the default, or stop.

Record the requested value, the value passed to the adapter, and the value confirmed by the host (when available) separately. Record the model the same way: a host may serve a Turn with a different model than requested, for example through a configured fallback, or run at a lower effort level than requested, without failing. Where the host does not report the value it applied, record the confirmed value as unknown. Reasoning effort is not a strict budget cap; manage time, token, and other limits independently. Do not treat unmeasurable costs as known values.

## 8. Artifact contracts

Define artifact contracts using versioned, typed Go structs and explicit validation functions. JSON Schema may be used to publish contracts and request structured output from compatible harnesses, but the MVP does not require a general-purpose JSON Schema validator. The examples below are illustrative; formal types and constraints will be finalized during implementation.

Use the standard library's `encoding/json/v2` to read JSON and reject unknown fields, trailing JSON values, missing required fields, nulls, invalid values, and duplicate keys. No Bellona contract uses JSON `null`: an optional or unavailable value is an absent member. Implement semantic constraints, such as dependencies and revisions, through Go validation functions. If JSON Schema descriptors are provided, test their consistency with the types and contracts.

### Attempt binding

Agent output does not contain identifiers that the engine assigns, such as the Plan Revision, the Attempt ID, or the Phase an Attempt works on. An agent could only echo them, and a wrong echo would cost a repair Turn without adding assurance. The engine writes an Attempt binding when it persists launch intent, and it associates each output with the Attempt whose process produced it.

```json
{
  "schemaVersion": 2,
  "attemptId": "attempt-03",
  "role": "implementer",
  "planRevision": 1,
  "phaseId": "phase-01",
  "sessionId": "<uuid>",
  "runtime": "claude-code",
  "model": "sonnet",
  "effort": "high",
  "workspace": "<absolute path of the working directory>",
  "baseCommit": "<commit>"
}
```

The binding records the Attempt, its role, the Plan Revision and the Phase where the role works for one, the session ID assigned before launch, the runtime, the model and effort that were requested, the working directory, and `baseCommit`, the commit that the Attempt's worktree starts from. Members that do not apply are absent; `baseCommit` is required for every role. Binding schema version 1 (M1a) had no `baseCommit`; version 2 (M1b) added it. M3 adds `subject` under a further schema version. `subject` is present for Evaluator Attempts and identifies the Implementer Attempt and the candidate commit under review, for example `{"attemptId": "attempt-03", "commit": "<commit>", "tree": "<tree>"}`. The binding is stored at `attempts/<attempt-id>/attempt.json` (§12) and is the mechanism behind invariant 4: an output is accepted only if its Attempt's binding matches the current Plan Revision and the Phase's current Attempt. References that the agent chooses, such as `dependsOn`, `criterionId`, the `phaseId` of a Coordinator decision, and a recommended option, remain in the output and are validated.

### Plan

```json
{
  "schemaVersion": 1,
  "phases": [
    {
      "id": "phase-01",
      "title": "Implement authorization middleware",
      "goal": "Reject requests from authenticated users who lack the required permission",
      "dependsOn": [],
      "changeScope": ["internal/auth/**"],
      "contextFiles": ["internal/auth/session.go"],
      "steps": [
        {
          "file": "internal/auth/middleware.go",
          "action": "create",
          "detail": "Add middleware that checks the permission before calling the handler"
        }
      ],
      "constraints": ["Do not change the session cookie format"],
      "resources": {"exclusive": []},
      "execution": {
        "effort": "high",
        "rationale": "Security-sensitive changes across authorization paths"
      },
      "evaluation": {"effort": "medium"},
      "acceptanceCriteria": [
        {
          "id": "AC-01",
          "description": "Authenticated users without permission receive HTTP 403",
          "verifiedBy": ["unit-tests", "evaluator"]
        }
      ],
      "verificationRefs": ["unit-tests", "lint"]
    }
  ],
  "finalEvaluation": {"effort": "high"}
}
```

`goal`, `steps`, `constraints`, and `contextFiles` carry the Planner's investigation and design to the Implementer. Without them, the Implementer would receive only a title and acceptance criteria. `steps[].action` is `create`, `modify`, or `delete`, and every step file must lie within the change scope. `evaluation.effort` is the Planner's proposal for the phase review and is used only when phase reviews are enabled; `finalEvaluation.effort` is its proposal for the final evaluation.

Every acceptance criterion names how it is verified in `verifiedBy`: one or more checks from the Phase's `verificationRefs`, the reserved value `evaluator`, or both. Plan validation rejects a criterion without a verification means, a check name that is not in the Phase's `verificationRefs`, and `evaluator` when no Evaluator will run (`independentReview: none`, §10).

The engine assigns the Plan Revision number when it accepts a plan; the Planner does not write it. `verificationRefs` name checks defined in trusted configuration (§9), so a plan cannot introduce its own commands. A narrower check for a Phase is added by defining another named check in configuration.

Plan validation checks ID uniqueness, reference existence, cyclic dependencies, acceptance criteria, permitted effort values, and valid verification references. Treat change scopes as repository-relative paths and reject references outside the directory.

Change-scope patterns use a small grammar defined by Bellona: `/`-separated repository-relative paths in which `*` matches within one path segment and `**` matches zero or more segments. Absolute paths, `..` segments, and negation are rejected. The standard library's `path.Match` does not support `**`, so matching is purpose-built code. A `**` is a whole segment (`a**b` is rejected, and `a/**` also matches `a`); `.` and empty segments, a trailing `/`, and patterns longer than 1024 bytes are rejected; every character other than `*` is literal, and matching is case-sensitive. `verification.protectedPaths` (§9) uses the same grammar.

Plan schema version 1 (M1b) has the members of the example. `resources`, `execution`, `evaluation`, and `finalEvaluation` are optional; every other member is required, and a list may be empty except `phases` and `changeScope`. M1b validates the structure strictly, the Phase graph (unique IDs, existing dependencies, no cycle), at most 256 Phases, a title and a goal that are not blank, one to 256 change-scope patterns in the grammar above, repository-relative step and context files, the step actions, the form of IDs, effort values, and check names, and, against the frozen configuration, that every `verificationRefs` entry names a defined command and that the evidence of every verification the plan implies can be recorded: for each Phase, the workspace setup and the Phase's mandatory checks together with the scope report, and for final verification, the workspace setup and every final check, each within 256 evidence references and within the size of the events that refer to them (§9). A plan that fails this check blocks the Run for the user. M2 completes plan validation: permitted effort values, the verification means of each criterion, step files within the change scope, and the single Phase of Standard. A plan is stored in its canonical encoding. Its JSON Schema, which a host that validates structured output receives as the Planner's output schema, has one top-level object.

### Implementation result

```json
{
  "schemaVersion": 1,
  "status": "implemented",
  "summary": "Authorization middleware and unit tests added",
  "reportedChangedFiles": ["internal/auth/middleware.go", "internal/auth/middleware_test.go"],
  "issues": []
}
```

`implemented` is an agent report and is distinct from `accepted` by Bellona. The engine obtains the actual diff and compares it with the report. The comparison is recorded in the scope report of the Attempt (§10.2): the files that changed without being reported and the files that were reported without changing. Acceptance rests on the actual change set alone, and a discrepancy is not a failure by itself. The scope report also names the gitlinks among the changes and every commit of the Implementer's history whose own changes break the change scope or the protected paths (§10.2), and it says when the inspection was incomplete because the change set, the commits, or a path exceeded what the report can hold, which always fails the Phase. Candidate statuses are `implemented`, `needs_replan`, `blocked`, and `failed`. An Implementer that needs a user decision returns the common `needs_user_input` output instead.

### Evaluation result

```json
{
  "schemaVersion": 1,
  "verdict": "rejected",
  "criteria": [
    {
      "criterionId": "AC-01",
      "result": "fail",
      "evidence": "A request with a session that lacks the permission returned HTTP 200"
    }
  ],
  "findings": [
    {
      "criterionId": "AC-01",
      "severity": "blocking",
      "category": "spec_compliance",
      "file": "internal/auth/middleware.go",
      "evidence": "Missing permission check on an authenticated request path",
      "requiredAction": "Enforce permission check before calling the handler"
    }
  ]
}
```

`criteria` reports every acceptance criterion under review exactly once, with `result` `pass` or `fail` and the evidence for it. A phase review covers the criteria of the Phase, and the final evaluation covers the criteria of every Phase in the accepted plan. The engine rejects an evaluation that omits a criterion, so an Evaluator cannot pass work by not mentioning a criterion.

`verdict` is `accepted` or `rejected`, and `severity` is `blocking` or `advisory`. The verdict must agree with the rest of the output: `accepted` requires every criterion to pass and no `blocking` finding, and `rejected` requires a failed criterion or a `blocking` finding. Anything else is invalid output.

Provide the Evaluator with the original request, accepted plan, actual diff, and verification evidence. Do not share the Implementer's full conversation history by default. The engine binds the review to the Implementer Attempt, candidate commit, and tree recorded in the Evaluator's Attempt binding, which prevents reuse of a review for a different version.

### Coordinator decision

```json
{
  "schemaVersion": 1,
  "action": "retry",
  "phaseId": "phase-01",
  "effort": "high",
  "rationale": "The implementation failed on a cross-cutting authorization case"
}
```

A decision is a proposal, not direct command execution or a state change. The engine executes it only after validating state, target Phase, permissions, budget, and supported capabilities. In the MVP, the engine decides whether a session is resumed by the rule in §5, so neither a plan nor a decision carries a session preference.

### Interaction request and answer

Role-specific artifact contracts allow an agent to return either its normal artifact or the common `needs_user_input` output. This output is the only way for any role to ask the user; no role-specific artifact has a separate status for it. A question request is not treated as successful implementation.

```json
{
  "schemaVersion": 1,
  "status": "needs_user_input",
  "questions": [
    {
      "id": "Q-001",
      "type": "single_choice",
      "question": "Which authentication mechanism should be used?",
      "options": [
        {
          "id": "session",
          "label": "Session-based authentication",
          "description": "Server-side session management"
        },
        {
          "id": "jwt",
          "label": "JWT-based authentication",
          "description": "Stateless token-based authentication"
        }
      ],
      "recommended": "session",
      "rationale": "The application is an internal server-side system."
    }
  ]
}
```

| Question type | Answer contract |
| --- | --- |
| `single_choice` | Exactly one existing option, or free text through Other alone. |
| `multiple_choice` | Multiple existing options, optionally combined with free text through Other. Other alone is also allowed. |
| `confirm` | Explicit Yes / No response. Free text is not a substitute for approval at an approval gate. |
| `text` | Free text. |

**Other is a built-in UI feature.** For choice-based questions, Bellona always appends Other at presentation time instead of asking the Planner to generate it. Reject agent-generated options using the reserved ID `other`. Selecting Other allows natural-language input. Display recommended options and rationale, but do not finalize them without an explicit user answer.

Example answer selecting an existing option:

```json
{
  "questionId": "Q-001",
  "selected": ["session"]
}
```

Example answer using Other:

```json
{
  "questionId": "Q-001",
  "selected": [],
  "customText": "Use Entra ID for SSO and server-side sessions in the application."
}
```

For multiple-choice questions, `selected` and `customText` may be combined. Use `customText` for `text` and a dedicated Boolean for `confirm`. Store the free text verbatim rather than storing Other as an actual option ID.

The engine assigns a Request ID unique within the Run and associates it with question IDs (unique within the request), the originating role, Attempt, Session ID, target plan revision (unset before initial planning), and resume target. Identify answers by the pair of Request ID and question ID; reject input for already answered, invalidated, or different-Run questions. Go validation functions check option IDs, duplicates, selection counts, recommendation references, empty free text, and size limits. Support presenting question sets together and persisting partial answers, but do not transition until all mandatory answers are present.

Pass free text to the next agent as user requirements, without interpreting or executing it as shell arguments or directly changing engine constraints or permission settings. Formal types and size limits will be finalized during implementation.

## 9. Mechanical verification and acceptance

Perform verification independently of the agent's self-reported results.

- Typed JSON structural validation and explicit semantic consistency checks (dependencies, IDs, revisions, permitted values).
- Compare Git diffs against allowed change scopes, including untracked files.
- Tests, linting, type checks, builds, and other checks specified by the user or trusted repository configuration.
- SAST and architecture constraint checks, when they are configured as checks.
- Semantic evaluation of specification compliance and quality by an independent Evaluator.

Verification evidence records the command identifier, exit code, timeout, log references, and target artifact identifiers. Do not execute arbitrary LLM-generated shell strings with control-plane privileges. Resolve verification commands from trusted definitions and execute them in the target worktree. This is not security isolation.

The engine runs a named command, a check or a `workspace.setup` command, as its argument array, never through a shell, in its worktree, with standard input closed. The command receives Bellona's environment without the variables that redirect Git to another repository (`GIT_DIR`, `GIT_WORK_TREE`, `GIT_INDEX_FILE`, `GIT_OBJECT_DIRECTORY`, `GIT_ALTERNATE_OBJECT_DIRECTORIES`, `GIT_COMMON_DIR`, `GIT_NAMESPACE`, `GIT_PREFIX`). Each command is bounded by `execution.turnTimeout` and, where a Phase or Run time limit applies, by the time that remains; a stop is staged as for an agent (§11.2). A command is not started when its stop is already due. Its standard output and standard error go to two logs, and its evidence record states its kind (setup, baseline, candidate, or final), the command and its arguments, the worktree, the target (the commit, and where it applies the tree, the Plan Revision, the Phase, and the Attempt), the timeout applied, the outcome (exited with its exit code, ended by a signal, timed out, cut by a time limit, cancelled, or not started), the start and end times, and the two logs. A check passes only when it exited with code 0; a check that timed out, was cut, was cancelled, or was not started has failed. Each run of a command writes into a new directory (§12), so evidence and logs are never overwritten. The engine relies on the evidence that events refer to: the setup and baseline of the integration worktree (`RunPrepared`), the setup of a Phase worktree (`AttemptScheduled`), the setup and checks of a candidate's verification (`PhaseIntegrationQueued` and `PhaseRecovering`), final verification (`RunCompleted`), and the commands of a failure (`RunSuspended`). When a dispatch does not launch its Implementer after its setup passed, for example because a limit refused the launch or the integration head moved, the engine keeps the setup evidence in memory and refers to it in the next suspension it commits, as far as the limits of that event allow; otherwise, and after a crash, the evidence is not written, and only its logs remain.

The checks of a candidate run in a verification worktree of their own, checked out at the candidate commit after workspace setup (§10.2). After the setup and after each check, the engine reads the state of that worktree: a setup that changed a tracked file or moved HEAD is a missing environment, and a check that changed a tracked file or moved HEAD ends the round as failed, with the remaining checks not started, so that no check sees a tree other than the candidate's. Untracked files that a command leaves in the verification worktree are tolerated and are visible to the later checks of the same round. When a Phase or Run time limit is already used up after the candidate has been snapshotted, and the Phase has at least one check, the engine adds no verification worktree and runs no setup: every setup command and check is recorded as not started, and the Phase goes to `Recovering` with failed checks. A Phase without checks is not judged by the limit, and its setup runs as usual. Final verification guards its worktree the same way, against the final commit (§10.2): a setup that changes a tracked file or moves HEAD is a missing environment, and a check that does so fails final verification, with the remaining checks not started.

Protect the verification itself. `verification.protectedPaths` lists patterns, in the change-scope grammar (§8), for existing tests and check configuration. A candidate that modifies or deletes an existing file matching a protected pattern is a scope violation (§14.1), unless a step of the Phase names that file with the matching action. The rule does not restrict adding new test files.

At Run start, after preparing the integration worktree and running workspace setup (§13), run the required checks once on the base commit. Every preparation of a Run uses a new integration worktree (§13), so a file that setup or a check left behind in an earlier preparation cannot make a later baseline pass or fail. When the workspace setup has passed, and before any baseline check runs, the engine reads the integration worktree: a setup that changed a tracked file, moved HEAD, or left a file that Git does not ignore blocks the Run with a missing environment before any baseline check or agent, and the detail names the paths. The base commit and the configuration are frozen, so a resumed Run passes only once such files are ignored outside the repository's history, in `.git/info/exclude` or in the user's global ignore file; a committed `.gitignore` or a changed `workspace.setup` needs a new Run. A configuration whose setup commands and required checks number more than 256 in all, or whose evidence would not fit in the events that must refer to it, is refused before any log, ref, or worktree is written: the Run is `Blocked` with a missing environment. The engine measures the fit by encoding the largest such events that the configuration allows (§12.2). Likewise, a dispatch whose setup evidence would not fit in `AttemptScheduled` stops dispatch with a missing environment before its worktree is created. If this baseline fails, the Run becomes `Blocked` before any agent is launched and reports the failing checks. Checks that already fail on the base commit would otherwise fail every Phase and consume agent effort on failures that predate the Run. A baseline that fails because of the environment can be resumed after the environment is fixed. A baseline that fails because of the repository itself cannot be repaired within the Run, because the base commit is frozen: cancel the Run, fix the base, and start a new Run.

The baseline run also records the files that the checks create and that are neither tracked nor ignored. Record these paths with the baseline evidence and treat them as ignored for the rest of the Run. Otherwise a check run inside a Phase worktree would add them to the change set, and they would be reported as scope violations.

Give the Implementer the commands of its Phase's checks, so that it can run them and fix failures before it reports `implemented`. This saves repair Attempts, each of which starts a new process. The Implementer's own runs are not evidence: acceptance rests only on the engine's verification of the candidate commit. A self-check that is refused or skipped is not a failure. Whether the Implementer may run the commands depends on the role's permissions (§14). The Phase must declare in `resources.exclusive` the shared resources that its checks use, because the engine does not coordinate a check that the agent runs itself (§10.1).

Mechanical verification does not guarantee complete software correctness, and Evaluator judgments may also be wrong. Prioritize never treating failed or unexecuted mandatory checks as success.

## 10. Adaptive orchestration and scheduling

Bellona has one workflow, the fixed state machine in §6, identified by the workflow version in the Run manifest. A strategy is a named preset of parameters for that workflow, not a separate workflow. It is selected with `execution.strategy` or the `--strategy` CLI option.

| Strategy | Execution |
| --- | --- |
| Direct | A single Implementer and mandatory verification, for small changes. |
| Standard | Planner → Implementer → final Evaluator. |
| Phased | Planner → multiple phases according to dependencies → mechanical verification and evaluation. |
| Strict | Independent evaluation per phase, strict acceptance criteria, and final integration verification. |

Strategies primarily differ in phase granularity, session count, and evaluation frequency. Enforced conditions such as logical operation restrictions, mandatory verification, and budgets remain in effect for every strategy.

The MVP implements Standard, Phased, and Strict. Standard is the same workflow with an initial plan of exactly one Phase. Plan validation enforces the single Phase for the first Plan Revision only, because repair replanning adds Phases in later revisions (§6). No transition is added. Evaluation frequency is set by one setting, `verification.independentReview`: `none` launches no Evaluator, `final` runs the Evaluator only in the final evaluation, and `phase` also runs it for every Phase before integration. Standard and Phased default to `final`. `none` exists so that the Evaluator's contribution can be measured (§19); mechanical verification and final verification still apply. Strict is Phased with `phase` as a minimum that configuration cannot lower.

Direct and strategy selection by the Coordinator are later milestones (M7). Direct omits the Planner, which needs a transition or an engine-generated task contract that the MVP does not define.

The DAG Scheduler considers only phases whose dependencies have been accepted. The absence of dependencies alone does not establish that parallel execution is safe. Consider change scopes, shared resources, Git base revisions, and verification-environment conflicts. Fall back to serial execution when safety cannot be established.

The MVP requires actual concurrent launches of multiple agents. `execution.maxConcurrency` is a positive integer that bounds concurrently running agent processes: two or more permits concurrent execution of eligible phases, and one means sequential execution. With a value of one, the Scheduler also keeps at most one Phase in flight: it dispatches the next Phase only after the current one is `Accepted`, `Failed`, or `Superseded`, so a Phase in `Recovering`, `RecoveryRequired`, or `WaitingForUser` holds back the next one as well, and when no Phase can make progress the Run is blocked with the held-back Phase named. Sequential execution therefore integrates every Phase as a fast-forward. Native harness subagents are not required; supervise independent CLI processes using Go goroutines, channels, and contexts. No persistent daemon or external queue is required.

```mermaid
flowchart TD
    P[Accepted plan / DAG] --> S[Ready queue / bounded scheduler]
    S --> A[Phase A / independent agent + worktree]
    S --> B[Phase B / independent agent + worktree]
    A --> VA[Candidate validation]
    B --> VB[Candidate validation]
    VA --> I[Serialized integration and acceptance]
    VB --> I
    I --> D[Unlock dependent phases]
    D --> S
    I --> F[Final verification when all phases accepted]
```

Run, Phase, and Attempt states and their transitions are defined in §6. An Attempt is a unique execution try, independent of Phase acceptance.

The Scheduler derives the Ready set from the accepted plan and checks dependency acceptance, change scopes, resources, slots, budgets, and waiting states. Break dispatch-order ties by plan order and Phase ID. Reserve a slot when persisting launch intent and release it after confirming agent termination and reaping. Count agent launches for every role, including Evaluators, against the same limit; separately coordinate resource conflicts among verification commands. Until resource locks exist (M4), the engine runs the setup and check commands of a Run one at a time. A worker holding a slot must not wait to acquire another agent slot. Dispatch the next Ready Phase after its dependencies are accepted, without waiting for every other phase to finish.

Workers only return process or verification results through channels; they do not directly modify Run/Phase state, budgets, the event log, or the integration ref. A single control loop validates candidate results and commits events. Completion order may vary across executions, but replay of the recorded event sequence is deterministic.

Failure of an independent Phase does not revoke other phases' successes. In the MVP, independent phases may continue after a recoverable local failure, but dependent phases must not start. Stop new dispatches on Run-wide events such as replanning, uncertain outcomes, overall budget exhaustion, a rate-limit rejection reported by a host, or HITL. During replanning, accept a new Revision only after active Attempts have finished or been cancelled and reconciled; reject late results from older revisions. Preserve artifacts and evidence of independent partial successes, and do not repeat them while their assumptions remain valid.

### 10.1 Resource coordination

Handle DAG dependencies and shared-resource exclusion separately. Even the MVP coordinates overlapping change scopes, the same Phase/Session, the integration ref, and explicitly declared shared resources. The Planner may propose logical resource IDs such as `database:integration-test` or `port:8080` in `resources.exclusive`. Check against trusted configuration and dispatch only when all necessary locks can be acquired together. Serialize execution when change scopes overlap or shared-resource safety cannot be established. Use a fixed acquisition order, and reconcile remaining processes after abnormal termination before releasing locks.

The two kinds of lock are held for different periods:

- **Shared-resource locks** are held until both the agent and the associated verification processes stop.
- **Change-scope locks** are acquired at the Phase's first dispatch and held until the Phase becomes `Accepted`, `Failed`, or `Superseded`. A Phase with an overlapping scope therefore starts from an integration commit that already contains the earlier Phase's changes, or after the earlier Phase has ended. Releasing the lock when the processes stop would let the later Phase start from a base without those changes.

Lock ownership follows from Phase state, so it is reconstructed by replay after a suspension or crash.

Worktree separation does not isolate databases, ports, caches, or similar resources. Within-Run locks do not guarantee exclusion against other Runs or processes outside Bellona. Dynamic resource discovery, cross-Run locks, and capacity-based scheduling are future work.

### 10.2 Workspace integration and acceptance (MVP)

1. Freeze the base commit at Run start and prepare a dedicated Bellona integration ref and workspace. At Phase start, record the current accepted integration commit containing its dependencies, create a dedicated worktree from that commit, and run the configured workspace setup (§13). Never allow multiple Implementers to write to the same worktree. The integration ref is `refs/bellona/runs/<run-id>/integration`, created at the base commit. Every worktree that the engine creates is new and lies in a numbered round directory (§13); an Attempt's binding records its worktree, and later steps read it from there.
2. After the Implementer exits, determine the change set: commits made by the agent, uncommitted changes to tracked files, and untracked files that are not ignored. Ignored files are never part of a candidate. Check the change set against the allowed change scope before staging anything. A file outside the scope is a scope violation (§14.1); do not indiscriminately stage unrelated files or secrets. When the scope check passes, snapshot the change set as a candidate commit before running any check, and perform mandatory verification of that candidate commit. Create internal commits only on Bellona-managed refs, without running repository hooks and without requiring commit signing. Files produced by verification or evaluation are not part of the candidate: before a repair Attempt continues in the Phase worktree, reset the worktree to the candidate commit, leaving ignored files in place. Do not automatically apply changes to the user's working tree or branch. The change set is taken relative to the Attempt's base commit through an index of the engine's own, so that neither the files nor the index of the worktree change; it includes the Implementer's own commits when they descend from the base commit, and a HEAD that left the base lineage is a scope violation. Before taking it, the engine checks that the worktree is still a worktree of the repository. Git's replace refs never take part in it, and a repository with a grafts file is refused (§13), so neither can hide a commit or fake the descent from the base commit. Each commit of the Implementer's history is also checked on its own, against the change scope and against the protected files that exist at the base commit, so that a change that a later commit reverts cannot pass; a history of more than 1024 commits, or a change set or path that the scope report cannot hold, is a scope violation. In M1b a change that involves a gitlink, such as an embedded repository, is a scope violation. The candidate commit holds the tree of the whole change set, has the worktree's HEAD as its parent, and is anchored by the ref `refs/bellona/runs/<run-id>/candidates/<attempt-id>` before any check runs. A candidate that a cut-short round left on its ref is inspected again from its own history, like a new one, without looking at the Phase worktree; a ref that names no commit, or a commit that does not descend from the base commit, is a scope violation. The checks run in a new verification worktree checked out at the candidate commit, after workspace setup (§9), never in the Phase worktree. The mandatory checks of a candidate are `verification.requiredChecks` followed by the Phase's `verificationRefs`.
3. Queue verified candidates for integration; break ties between candidates ready at the same time by plan order and Phase ID. Perform one integration at a time. If the integration ref still points at the candidate's base commit, integrate by fast-forwarding to the candidate commit. Otherwise merge the candidate into the current integration commit in a dedicated temporary integration worktree, producing a merge commit so that the candidate commit stays reachable. Do not automatically overwrite or resolve conflicts; preserve candidates and evidence and proceed to a repair Attempt or replanning. A repair Attempt after a conflict or a post-integration failure starts in a new worktree at the current integration commit, with the preserved candidate commit given as a reference. A repair Attempt after a verification failure or a semantic rejection continues in the Phase's existing worktree.
4. Run mandatory integration checks on the integration candidate. A phase review, when enabled, has already taken place on the candidate before integration; the combined result is evaluated in the final evaluation (step 6). Bind evidence to the target commit and its tree; do not reuse verification from an older base as post-integration evidence. When the integration result has the same tree as the verified candidate, as in a fast-forward, the candidate's evidence is valid for it and the checks need not be repeated. Do not advance the accepted integration ref if verification fails.
5. Record the pre-integration ref, candidate commit, and intended integration commit as execution intent. Update the ref to the verified integration commit using a comparison with the expected old commit, then persist the observed result. Commit `PhaseAccepted` only after successful integration and confirmation of valid mandatory evidence. After a crash, reconcile refs, commits, candidates, and evidence rather than blindly repeating uncertain integration operations. Git operations and JSONL writes are not a single transaction. The intent is the event that starts the integration (`PhaseIntegrationStarted`). Before the update, the engine checks that the target descends from the expected commit; a target that does not is never written, and the Run needs reconciliation (`RecoveryRequired`). After the update, the engine reads the ref back. The target means that the integration happened. The expected commit means that nothing changed: a Git failure of this kind stops the Run as `Blocked` with a missing environment, and a resumed Run concludes the integration from the recorded intent. Each of these Git calls has its own time bound of 30 seconds, independent of the configuration, so the read-back after an update gets a bound of its own even when the update ran out of time. A ref that is missing or cannot be read when it is first read, before any update was attempted, also counts as unchanged: the Phase stays `Integrating`, the Run is `Blocked` with a missing environment, and a resumed Run concludes the integration from the recorded intent. Any other value, or a ref that cannot be read after an update, is an unknown external outcome (`RecoveryRequired`). The same reading concludes an integration that a crash interrupted.
6. After all phases are accepted, perform mandatory final verification on the final integration commit and, unless `independentReview` is `none`, the final evaluation. Subsequent integrations may invalidate the semantic assumptions of earlier phases; never complete the Run if final verification fails. Final verification runs in a new worktree at the final integration commit, after workspace setup, with `verification.requiredChecks` followed by every `verificationRefs` entry of the accepted plan, each once, so that a Phase's own checks are repeated on the integrated result. After the setup and after each check, the engine reads the state of the final worktree, as for a candidate (§9): a setup that changed a tracked file or moved HEAD stops the Run as `Blocked` with a missing environment before any check runs, and a check that did so counts as failed whatever its exit status, and the later checks are not started; untracked byproducts are tolerated. When every command has passed, the evidence must hold exactly one passed record for every setup command, bound to the final commit, and for every final check, bound to the final commit and its tree; evidence that does not blocks the Run for the user. The control loop then reads the integration ref and completes the Run only when it still names the final commit: another commit is an unknown external outcome (`RecoveryRequired`), and the ref is left where it is; a ref that is missing or cannot be read stops the Run as `Blocked` with a missing environment. Each of these suspensions refers to the evidence of the commands that ran.
7. The integration ref only moves forward within a Run. Replanning, repair, and superseded Phases add commits on top of the current integration commit and never rewind or rewrite it (§6).

When a Run is `Completed`, Bellona reports the final integration commit and the name of the Bellona-managed ref that points at it (`refs/bellona/runs/<run-id>/integration`). The user applies the result with ordinary Git operations such as merge or cherry-pick. This is how the MVP delivers the result; it has no apply command.

Even with the same plan, integration results may vary with parallel completion order and external LLM responses. Bellona makes execution order, base commits, integration commits, and decisions traceable, but does not guarantee identical source output on every execution.

## 11. Agent runtime abstraction

```go
// The AgentRuntime contract, frozen in M1a (package internal/agent).
// Comments are abbreviated; the package documentation states the details.
type Runtime interface {
    Describe(ctx context.Context) (Description, error)
    Start(ctx context.Context, req Request) (Execution, error)
    Resume(ctx context.Context, sessionID SessionID, req Request) (Execution, error)
}

type Execution interface {
    Events() <-chan Event             // Best-effort observations; closed before Wait returns
    Wait() (Result, error)            // Returns after the process is reaped and its output consumed
    Cancel(ctx context.Context) error // Staged stop (§11.2); ctx bounds only the caller's wait
}

type Description struct {
    Name                   string       // The value of agents.<role>.runtime, such as "claude-code"
    HostVersion            string       // Observed host version; empty when unknown
    Capabilities           Capabilities // Optional features of the host and adapter
    OwnedArgs              []string     // Options that the adapter owns; args must not contain them (§14)
    OwnedEnv               []string     // Variables that the adapter sets itself; env must not name them
    BaselineEnv            []string     // Variables passed from Bellona's environment when set
    MaxRoleDefinitionBytes int          // Longest role definition the adapter can pass; 0 when unlimited
    UsageForm              UsageForm    // turn or session_cumulative (§14.2)
}

type Request struct {
    Role           Role
    Model          string        // Empty means the host default
    Effort         string        // Empty means the host default
    RoleDefinition []byte        // Frozen role definition, passed where the host keeps a system prompt
    Instructions   string        // User message of this Turn; never part of the arguments
    Workspace      string        // Absolute working directory
    Inputs         []ArtifactRef
    OutputSchema   string        // JSON Schema of the final output, if the role has one
    SessionID      SessionID     // Assigned by the engine before launch, where supported
    Limits         TurnLimits    // Per-Turn step and cost caps, where supported (§14.2)
    Timeouts       Timeouts      // Turn timeout, startup timeout, and cancellation grace period (§11.2)
    Customization  Customization // Resolved host customization scope for the role (§14)
    MayDelegate    bool          // False: remove the tools that start other agents (§11.1)
    Env            []string      // Names of additional environment variables to pass (§14)
    ExtraArgs      []string      // User-configured host arguments for the role (§14)
    Stdout, Stderr io.Writer     // Sinks for the raw process output (§12)
}

type Result struct {
    SessionID         SessionID
    Outcome           ExecutionOutcome   // completed, limit_reached, output_invalid, failed, interrupted
    Output            []byte             // Final structured output, if any; never accepted when Stop is set
    ExitCode          int                // -1 when the process was killed by a signal
    Signal            string             // Name of that signal, such as SIGKILL
    Stop              StopCause          // cancelled, turn_timeout, startup_timeout, receipt_mismatch; empty otherwise
    Stages            []StopStage        // interrupt, terminate, kill, cleanup, each with its time
    Detail            string             // Short host-neutral explanation of an outcome other than completed
    Launch            Launch             // What the adapter applied (see below)
    Receipt           *LaunchReceipt     // Configuration the host reported as applied, if any
    PermissionDenials []PermissionDenial // Calls the host refused, if reported
    Models            []string           // Models that served the Turn, if reported
    Usage             Usage              // Tokens, cache tokens, and cost, if reported
    SubagentsSpawned  *int               // Subagents the host started, if reported
    PipesHeldOpen     bool               // A descendant outside the process group held the output open (§11.2)
}
```

`Describe` reports the adapter's identity, the observed host version, the capabilities, and the arguments and environment variables that the adapter owns. It may run the host to learn its version, never an agent. The engine calls it when it creates a Run and before the first launch of a Run that it opened, never while it opens a Run. The capabilities are the session ID before launch, resumption, native structured output, a graceful interrupt, detection of startup, a launch receipt, reporting of refused calls, reporting of usage, the per-Turn step cap, the per-Turn cost cap, the isolated customization scope, removal of the tools that start other agents, read-only subagents, and path-scoped permission rules. `Launch` records what the adapter applied: the resolved working directory, the session ID, the names of the environment variables it passed, the tools it removed, the customization scope, and whether each per-Turn cap was applied.

The role definition reaches the runtime in `RoleDefinition`, separately from `Instructions`. Everything that varies between Turns, such as the Phase, the inputs, and the working directory, is in `Instructions`, the user message (Prompt layout, below).

The runtime enforces the Turn and startup timeouts of the request. The engine enforces the Phase and Run time limits by calling `Cancel` (§11.2). The first stop cause wins, and a later one is ignored. A process that ended on its own before any stop began has no stop cause, even when a timer fires afterwards. The context passed to `Start` bounds the execution: cancelling it stops the execution like `Cancel`. The context passed to `Cancel` bounds only the caller's wait: the stop goes on when it ends, and it begins even when that context is already done.

`Events` carries best-effort observations for the agent event log (§12, §15.1); the engine decides nothing from them. The event kinds are frozen in `internal/agent`: `launched`, `session_started`, `api_retry`, `rate_limit`, `tool_use`, `result`, `stop_stage`, `exited`, `record_discarded`, and `host_record`.

The agent's final message is its output channel. The adapter captures it from the harness's output stream, using host-native structured output where the host supports it, and the engine validates it and writes the stored artifact. Agents do not write artifact files, so no output location has to be reserved inside a worktree or made writable outside it.

Derive the outcome from the host's result, never from the exit code alone: a host can exit successfully after refusing the calls that the task needed.

Everything beyond the session, outcome, output, and exit code is optional, and so is every capability: a session ID assigned before launch, native structured output, a launch receipt, per-Turn step and cost caps, a graceful interrupt, detection of startup, a customization scope, reporting of refused calls and of usage, path-scoped permission rules, removal of the tools that start other agents, and read-only subagents. The core must work when a capability is absent. A role setting that requires an absent capability fails configuration validation at Run start instead of being silently ignored. The engine checks the settings of every role at Run start through the runtime's description, so the configuration needs no knowledge of adapters.

- **Launch receipt.** When the host reports the configuration it applied at session start, the adapter stores it with the Attempt: model, working directory, session ID, host version, permission mode, available tools, loaded extensions, sandbox state, and credential source, but never the credential. A receipt that contradicts a value the adapter itself set, namely the working directory, the session ID, the permission mode under scope enforcement (§14), or the absence of a tool that the adapter removed (§11.1), fails the Attempt as `MissingEnvironment`. The adapter checks the receipt as soon as the host reports it and stops a contradicting execution in stages (§11.2), so that an agent does not go on working in the wrong place; the engine classifies the Attempt with the same check. Values that come from the user's host settings or from `args`, such as tools and permission mode, are recorded but not compared, because the adapter does not interpret `args`. The receipt matters because a host may ignore invalid settings without reporting an error.
- **Refused calls.** Always record the calls that the host refused. A refusal is evidence, not an error: an agent may complete its task another way, and refusals are expected for a role whose tools are restricted. Use refusals to classify a failure only when the Attempt did not produce acceptable output. If a refused call was needed for the task, that failure is `MissingEnvironment`. A refusal caused by a rule that Bellona generated for scope enforcement is different: it means the plan's scope is too narrow, not that the environment is missing. The Implementer reports `needs_replan`, the engine passes the refused paths recorded for the Attempt to the Planner, and recovery follows the scope-amendment path (§6). The Turn record keeps the tool name and the call identifier of each refusal; the input of the call stays only in the raw log.
- **Environment.** The adapter builds the environment of the agent process explicitly instead of inheriting Bellona's. It passes a baseline needed to run the host, such as the home directory, the search path, and the locale, plus the variables named in `agents.<role>.env`. Record the names in the manifest, never the values. Host variables can override the model, the effort level, or the credentials of a run, so an inherited environment would make the requested values unreliable. A variable that the adapter sets itself, such as the host's own wait limit (§11.2), cannot be named in `agents.<role>.env`.
- **Prompt layout.** The role definition SHOULD be identical across the Attempts of a role in a Run, and everything that varies, such as the Phase, the inputs, and the working directory, SHOULD go in the user message. A host that caches prompts can then reuse the role definition across Attempts and worktrees. Reuse across worktrees was observed with one model (§11.3); record cache usage for every Attempt, so that it can be confirmed for the models in use.

The engine ends an Attempt from the result of its execution by the first rule that applies:

1. The runtime failed to start the execution or could not determine how it ended, or it reported an outcome or a stop cause that the contract does not know: `Unknown` (§12.1). A launch can partly happen, so a failed start is not a certain non-launch.
2. The launch receipt contradicts the launch, the session ID that the host reported in its result differs from the one assigned at launch, or the adapter stopped the execution for that reason: `Failed` with `MissingEnvironment`.
3. The Turn timeout stopped the execution: `TimedOut`.
4. The execution was cancelled, also by a Phase or Run time limit: `Cancelled`.
5. The startup timeout stopped the execution: `Failed`, without an error class.
6. The host reported `completed`: the output is validated against the role's contract. Valid output finishes the Attempt (`Finished`); invalid output fails it with `InvalidAgentOutput`.
7. A per-Turn cap was reached: `Failed` with `TurnLimitReached` (§14.1).
8. The host's own structured-output retries failed: `Failed` with `InvalidAgentOutput`.
9. Otherwise: `Failed`, with `MissingEnvironment` when the host reported refused calls and without an error class when it did not.

Output of a Turn that ends under rules 2 to 5 is never accepted, even when it is valid; it stays in the Turn's logs, and the Turn record notes that it was discarded. A refused call never fails an Attempt that produced valid output. Error classes beyond these are finalized in M3 (§14.1).

| Runtime | Initial integration | Possible future integration |
| --- | --- | --- |
| Claude Code | Non-interactive CLI (headless) | Claude Agent SDK |
| Codex | `codex exec` | Codex App Server |

Verify actual arguments, output formats, session resumption, and effort changes against each host's official specifications and real behavior at integration time. Keep host-specific argument names and event formats out of the core.

Use `os/exec` and `context.Context` for process launch. Pass argument arrays rather than concatenated shell strings, and collect output, exit status, and session ID. Account for termination and reaping of descendant processes on cancellation.

MVP input requests are processed after the agent Turn and process finish. Persist the session ID and input request, then use the adapter's resume capability after the user answers. Keep Process, Session, Turn, Phase, and Run lifecycles distinct.

### 11.1 Process, session and turn lifecycle

In the MVP, Bellona launches independent CLI sessions directly rather than delegating to native subagents. Wait for normal agent termination and verify results before proceeding. For the Implementer and the Coordinator, disallow native subagent delegation as a role contract and enforce it within host capabilities, but do not enforce it through a custom sandbox. Where the host lets the adapter remove the tools that start other agents, the adapter removes them for every role that may not delegate: always for the Implementer and the Coordinator, and for the Planner and the Evaluator unless `subagents` is `readOnly`. The rule covers every tool that starts an agent or hands work to one that is already running, and not tools that only list agents or schedule later prompts for the same session; for Claude Code these are `Task`, `Workflow`, `RemoteTrigger`, and `SendMessage` (§11.3). The removal takes precedence over a tool list in `args`. It is meant only to restrict, but a host can react to it by exposing another tool, so the adapter checks the resulting tool list in the launch receipt (§11). Where the host cannot remove the tools, the Run records that the contract is not enforced. Where the host reports subagent use, record it.

The Planner and the Evaluator may use the host's subagents for read-only investigation when `agents.<role>.subagents` is `readOnly`; the default is `none`. Subagents are not Attempts. They run inside the Attempt's slot, the Attempt's output is still the role's own final message, and their usage counts toward the Attempt's usage and caps. Bellona does not schedule them, so they add load beyond `maxConcurrency`, draw on the same quota, and can lengthen the wait after the final answer (§11.2). Their read-only behaviour is checked by the worktree comparison (§4), as for the role itself. A role that delegates needs the host's delegation tool, so a tool allow-list in `args` must include it. Configuration validation rejects `subagents: readOnly` for the Implementer and the Coordinator.

Whether a process is launched per Turn or retained across multiple Turns is the adapter's responsibility. The MVP uses non-interactive `claude -p` / `codex exec` processes and launches a new process for every Turn, including Turns that resume a session. Future integrations such as App Server separate Turn completion from Process termination and release resources at Run completion or cancellation. Every Evaluator Attempt starts in a new session.

Three session rules apply to every adapter. Resume only by explicit session ID, never through a host's selection of the most recent session, which can pick a session of another process. Pass the instructions of a resumed Turn in the user message, because a host may keep the system prompt it recorded when the session started. A host may delete old sessions after a retention period; a session that no longer exists is handled as a session that cannot be restored (§6.1).

### 11.2 Process supervision and timeouts

| Limit | Semantics | Stage |
| --- | --- | --- |
| Startup timeout | Limit startup and required initial response time, where the adapter can detect it. | MVP (within supported capabilities) |
| Turn timeout | Time limit for one external execution. | MVP |
| Phase timeout | Cumulative active execution time including attempts and repairs for a Phase. | MVP |
| Run timeout | Cumulative active execution time for the Run; track input-wait time separately by default. | MVP |
| Cancellation grace period | Time allowed at each waiting stage of a staged stop: after the graceful interrupt, and after the termination signal before forced termination. | MVP |
| Idle timeout / heartbeat | Detect gaps in events without assuming silence during inference is a failure. | P1 |

Active execution time for a Phase or a Run is the wall-clock time during which at least one agent or verification process supervised by Bellona is running for it. An Attempt is charged from its launch intent (`AttemptScheduled`) until its end is recorded: the deadline of a Phase or Run limit is measured when the launch intent is committed, so charging from the same point leaves the used time at or above the limit after a cut, however long the launch took. Time spent by processes running in parallel is not added together. The engine records start and end times in events. For an Attempt interrupted by a crash, the interval whose end was not recorded is charged up to the earlier of the reconciliation time and the Turn timeout. Verification is measured from the events too: the time a Phase spends in `Verifying` counts for the Phase and for the Run, and the time the Run spends in `FinalVerification` counts for the Run. A Phase enters `Verifying` only when its verification starts, so the wait for the command lane is not charged; until then it stays `Running` with its finished Attempt. The verification intervals of the Phases are closed while the Run is suspended or cancelled and opened again when it resumes. When a verification job ends without a verdict, for example because the setup of the verification worktree failed or Git failed, the Phase stays `Verifying` until the Run can be suspended; the suspension names the Phase and the time at which its job ended (`verificationStopped`), and the interval is closed at that time, so the wait for the Attempts that still run is not charged to the Phase. A crash or a closed handle in between leaves the interval open, under the rule that follows. An interval that a crash or a closed handle left open lasts until the event that ends it, the time in which no process ran included; while it stays open, it is charged at most the Turn timeout. Run preparation and the workspace setup of a Phase worktree are not charged; each of their commands is bounded by its own timeout (§9). The workspace setup of a verification worktree is part of the verification and is charged with it, but, like the setup of a Phase worktree, it is not cut by a time limit.

The limits are configured with `execution.startupTimeout`, `turnTimeout`, `phaseTimeout`, `timeout` (the Run), and `cancelGracePeriod` (§14). The runtime enforces the startup and Turn timeouts. The engine enforces the Phase and Run timeouts: before every launch it compares the active time used with the limit and refuses a launch for which the limit is exhausted, and it gives each launched Attempt a deadline, the smaller of the remaining Phase and Run time.

Cancellation is staged. First use the adapter's graceful interrupt, where the host has one, so that the host can end the Turn and record its state. Then send a termination signal to the process group, and force termination after the grace period. The grace period applies at each of the two waiting stages, between the graceful interrupt and the termination signal and between the termination signal and the forced termination, so the signals of a stop span at most about twice the grace period, and the bounded waits after the forced termination (below) can add to the time until the process is reaped; without a graceful interrupt the stop begins with the termination signal. The same stages apply when a Turn times out and when the deadline of a Phase or Run limit expires. The first stop cause wins. An Attempt that is cancelled or times out ends as `Cancelled` or `TimedOut` even if the host produced a result during the graceful interrupt; that output is kept for inspection and is not accepted. An Attempt cut by a Phase or Run limit ends as `Cancelled`, and its Turn record names the limit. An Attempt whose host does not start within the startup timeout ends as `Failed`. Each stop records its stages and their times in the Turn record.

A host may keep its process alive after the final answer to wait for background work that the agent started. The Turn timeout bounds this wait, and the adapter sets the host's own wait limit explicitly where one exists. If the Turn timeout expires during this wait, the Attempt ends as `TimedOut`, and the final answer is kept for inspection and not accepted, as output produced during the graceful interrupt is. The slot stays reserved until the process is reaped (§10).

When the Run time is exhausted, the engine launches no further Attempt. Once no Attempt is running or of uncertain outcome, it suspends the Run as `Blocked`, because a Run-wide limit is reached (§6). Until M3 adds the recovery of such a Phase, an exhausted Phase time only refuses new launches for that Phase: the Phase keeps its state, and independent Phases continue.

Use `context.Context` and `os/signal`. On Linux, use dedicated process groups and reap the process with `Wait`. Do not identify surviving processes by PID alone. Reconcile process creation time and owned execution identifiers; do not terminate processes whose identity is uncertain. When the leader exits, kill what remains of its process group before reaping the leader, so that the group ID cannot be reused in between, and record a `cleanup` stage when a member was still alive. This happens when the leader ended on its own and left processes behind, and also under load after a forced termination, when a member is still dying as the leader's exit is observed; the stages then end with `kill` and `cleanup`. Complete cleanup of descendants that escape the process group is not guaranteed. Such a descendant can hold the output pipes open: the wait for the end of the output is bounded by the grace period, and the Turn record notes that the pipes were held open (`pipesHeldOpen`). Consume stdout and stderr concurrently to avoid deadlocks caused by stalled output or oversized records.

### 11.3 Claude Code adapter notes (informative)

These notes record what was observed and read when this specification was revised (Claude Code 2.1.332, 2026-11-27 and 2026-11-28). They are not requirements. They were the inputs of the M0 capability probe, and the M1a adapter follows them (see the end of this section). Verify each of them again when the host changes.

As the project's current working assumption, the Claude Code adapter uses a subscription login. API-key authentication is not considered for now, so `--bare` is not used. `--safe-mode` implements `hostCustomization: isolated` (decided 2026-11-28; one question about it remains open, see below).

The Agent SDK overview recommends this form of integration for other languages: "To drive the same agent loop from a language other than Python or TypeScript, run the CLI as a subprocess with the `-p` flag and `--output-format json`."

Evidence levels: **observed** means seen in non-interactive runs on one machine, with a small model, with a clean environment, and in most runs with customizations disabled. Most runs used a scratch repository inside the scratch area of a Claude session, which the host treats specially (see Instruction files). The runs of 2026-11-28 on instruction files and `--safe-mode` used a repository and a linked worktree under the XDG state directory, where Bellona creates its worktrees. One further run on 2026-11-28 went through the M1a adapter, with a small model, a subscription login, a temporary Git repository, the default customization scope (`inherit`), and `--permission-mode acceptEdits` in `args`; the table calls it the adapter run. **help** means stated by the CLI's help text. **tools** means read from the tool descriptions that the same CLI version gives the model. **docs** means quoted from code.claude.com.

| Topic | Finding | Evidence |
| --- | --- | --- |
| Prompt | Non-interactive mode reads the prompt from standard input. An option that takes several values absorbs a prompt argument that follows it. | observed |
| Adapter-owned arguments | The M1a adapter owns `-p`, `--print`, `--output-format`, `--input-format`, `--json-schema`, `--session-id`, `-r`, `--resume`, `-c`, `--continue`, `--fork-session`, `--no-session-persistence`, `--model`, `--effort`, `--max-turns`, `--max-budget-usd`, `--verbose`, `--append-system-prompt`, and the customization options `--safe-mode` and `--bare`. It does not own `--disallowedTools`: it uses it to remove the delegation tools, and a user may remove more tools with it. Under scope enforcement, also `--permission-mode`, `--allowedTools`, and `--disallowedTools`. | help; `--max-turns` is in the docs and accepted by the CLI but absent from its help |
| Session ID | `--session-id <uuid>` sets the ID, and the result reports the same ID. | observed |
| Resume | `--resume <id>` worked from a sibling worktree and from an unrelated directory. Two processes resuming one session can lose messages. Interrupted tool calls are not rerun. Transcripts are kept for 30 days by default (`cleanupPeriodDays`). | observed; docs |
| System prompt on resume | The system prompt is recorded on the first request and reused on resume, even when a later launch passes different text. This recording is off by default under `--bare`. | help |
| Result | The JSON result carries `subtype`, `is_error`, `terminal_reason`, `permission_denials`, `structured_output`, `total_cost_usd`, `usage`, `modelUsage`, and `num_turns`. A run that ended in an API error reported `subtype: success` together with `is_error: true` and `terminal_reason: api_error`, and exited with code 1, so `is_error` and `terminal_reason` have to be read as well as `subtype`. | observed |
| Refused calls | With no permission handler, a call that needs approval is refused and the run continues. The process exits with code 0 and `subtype: success`, and `permission_denials` lists the refused calls. | observed |
| Structured output | `--json-schema` returns the object in `structured_output`, also when built-in tools are restricted with `--tools`. The host retries invalid output itself and ends with `error_max_structured_output_retries`. A schema with `anyOf` or `oneOf` at the top level was rejected by the API with error 400. A single object with a `status` field that distinguishes the cases worked, and so did `anyOf` or `oneOf` nested in a property of that object. | observed; docs (Agent SDK) |
| Cost | `total_cost_usd` and `modelUsage` accumulate across resumes of one session. In the adapter run, `modelUsage` reported input, output, cache creation, and cache read tokens, and `total_cost_usd` was present; cache creation and cache read were each about 24,000 tokens. | observed |
| Cost cap | `--max-budget-usd` stops a run on the host's own cost estimate, and spend can pass the cap. | docs |
| Caps reached | `--max-turns` ended a run with `subtype: error_max_turns` and `terminal_reason: max_turns`, and `--max-budget-usd` with `error_max_budget_usd` and `budget_exhausted`. Both set `is_error: true` and exit code 1. | observed |
| Tool restriction | `--tools "Read,Grep,Glob"` removes the other built-in tools. `--disallowedTools "Edit,Write"` does not prevent writes: with `acceptEdits`, a shell redirection created a file. `--permission-mode dontAsk` refuses calls that would prompt and still runs calls matched by `--allowedTools`. Under `dontAsk`, read-only shell commands (`git status`, `git diff`, `git log`, `ls`, `cat`, `pwd`) ran without an allow rule. | observed |
| Scope rules | With `--permission-mode dontAsk`, `--allowedTools "Edit(src/**)"` allowed a write under `src/` and refused one elsewhere, and the rule also governed the Write tool. A `--disallowedTools "Edit(src/protected/**)"` rule overrode the allow rule. User settings were not loaded in these runs. A `permissions.allow` entry in the worktree's tracked `.claude/settings.json` did not widen these rules: the host ignored it with a warning, because the workspace was not trusted. | observed |
| Subagents | The delegation tool is listed as `Task`. The parent's rules applied to a general-purpose subagent: a command matched by `--allowedTools` ran, another was refused, and the refusal appeared in the parent's `permission_denials`. An Explore subagent had only read tools. `--disallowedTools Task` removed the tool, and no subagent was started. Repeated `--disallowedTools` options were merged, and `--disallowedTools Task` removed the tool even when a `--tools` list named it. Removing `Task` made `WebFetch` appear in the tool list as a direct tool. Other tools reach other agents: `Workflow` orchestrates subagents, `RemoteTrigger` creates and runs scheduled tasks in the cloud, and `SendMessage` delivers messages to agents that are already running, including other Claude sessions on the same machine, which `ListAgents` lists. `CronCreate` and `ScheduleWakeup` schedule later prompts for the same session and start no other agent. Removing any of `Workflow`, `RemoteTrigger`, `CronCreate`, `ScheduleWakeup`, or `SendMessage` removed only that tool. `subagent_stats.spawned` matched the number of subagents in four runs. Subagent spend counts toward `--max-budget-usd`. In the adapter run, with `Task`, `Workflow`, `RemoteTrigger`, and `SendMessage` removed, the launch receipt listed none of them and still listed `WebFetch`, `ListAgents`, `CronCreate`, and `ScheduleWakeup`. | observed; tools; docs |
| Prompt cache | A role definition of about 13,000 tokens, passed with `--append-system-prompt`, was written to the cache in one fresh worktree and read from it in another: cache creation fell from about 18,700 to about 5,300 tokens. A second, different definition gave the same pair of values and was not served from the cache of the first. The runs were a few seconds apart. `--exclude-dynamic-system-prompt-sections` made no difference in an earlier probe. | observed |
| Restricted mode | `--restricted` removes the tools that run commands and ignores user, project, and local settings files. | help |
| Permission prompts | `--permission-prompts host` routes prompts to an SDK host or to `--permission-prompt-tool`; `none` denies them. | help |
| Launch receipt | With `--output-format stream-json --verbose`, the first event (`system` / `init`) reports `model`, `cwd`, `session_id`, `permissionMode`, `tools`, `plugins`, `mcp_servers`, `sandbox_enabled`, `claude_code_version`, and `apiKeySource`. It did not report the effort level, also when `--effort` was passed. A debug log did not contain it either. An unknown `--effort` value produced a warning on standard error and the default effort, with exit code 0. `--effort max` with a small model produced no warning or error. In the adapter run, `cwd` was the working directory, `session_id` the ID passed with `--session-id`, `permissionMode` the mode given in `args`, `model` the full model ID, and `apiKeySource` `none` under the subscription login. `mcp_servers` entries are objects with `name`, `status`, and `source`; under `inherit`, servers that the user's account provides were connected, and a server of an installed plugin reported `failed`. `plugins` entries have a `name`. The event also carries `slash_commands`. The tool list of that run, which passed `--json-schema`, also contained a `StructuredOutput` tool. The shape of a plugin entry beyond `name` and the value of `sandbox_enabled` were not observed. | observed |
| Rate-limit events | Every run emitted `rate_limit_event` records of the form `{type, rate_limit_info: {status, resetsAt, rateLimitType, overageStatus, overageDisabledReason, isUsingOverage, unifiedWindows: {five_hour: {utilization, resetsAt, status}, seven_day: {...}}}, uuid, session_id}`. In the adapter run, `status` was `allowed` and `rateLimitType` was `five_hour`. A rejection was not provoked. | observed |
| Silent settings failure | In `-p` mode, settings files that fail validation are ignored without an error. An inline `--settings` value that is not valid JSON was read as a file path and stopped the run with "Settings file not found". | help; observed |
| Customization | Without `--bare`, a `-p` run executes the hooks in the project's settings and connects the servers in its `.mcp.json` without a trust prompt. `--bare` skips hooks, plugin sync, auto memory, and instruction-file discovery, and for Anthropic authentication it reads only an API key. The docs say `--bare` "will become the default for `-p` in a future release". `--safe-mode` disables customizations and keeps normal authentication. Observed: `--safe-mode` left no MCP server connected, kept the permission rules given on the command line, and did not run a PreToolUse hook passed with `--settings`; without `--safe-mode` the same hook blocked the call. `--setting-sources project` alone left the user's MCP servers connected. With a subscription login, a `--bare` run ended with "Not logged in". In a linked worktree, `--safe-mode` stopped the loading of `CLAUDE.md`, auto memory, and the skills of the user and of installed plugins; the skills built into the host were still offered. The launch receipt still listed most installed plugins under `--safe-mode`, so its plugin list does not show which plugins are active. The help states that the hooks of managed plugins still apply. Without `--safe-mode`, the `SessionStart` hooks of installed plugins ran in a `-p` run. | docs; help; observed |
| Auto memory | Auto memory is "Per repository, shared across worktrees". In a default `-p` run an agent that was asked to save a note wrote a memory file, which was stored under the project directory of the main repository, and a run in another worktree of that repository recalled it without tools. Whether an agent saves notes unasked was not observed. With `--safe-mode` the note was not recalled, and a new one could not be saved. The launch receipt of a session in a linked worktree gave the main repository's project directory as its auto memory path (`memory_paths.auto`). | docs; observed |
| Signals | SIGINT in the middle of a Turn: exit code 0 within about 3 seconds, a result with `subtype: error_during_execution` and `terminal_reason: aborted_tools`, and the tool process ended. SIGTERM in the middle of a Turn: exit code 143 within about 3 seconds, no result, and the tool process ended. Tool commands ran in a different process group from the `claude` process, which ended them itself in both cases. | observed; docs |
| Background wait | After the final answer the process can wait for background work. Unless a background command started by the main conversation is still running, it stops after 10 minutes of continuous idle waiting by default (`CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS`). Observed: after the model started a command in the background and answered, the process emitted its result and was still alive when it was signalled a few seconds later. The 10-minute limit itself was not observed. | docs; observed |
| Session data | Each working directory gets its own session data under `~/.claude/projects/`, and `claude purge <path>` deletes it. | observed; help |
| Process identity | The session ID given with `--session-id` appears in the command line of the `claude` process, and its working directory is the worktree. Started in its own session, the process is the leader of its process group. | observed |
| Instruction files | In a repository and in a linked worktree under the XDG state directory, a default `-p` run loaded the `CLAUDE.md` of its working tree, although the directory had never been trusted. With `--safe-mode` it did not. Inside the scratch area of a Claude session, the host did not load `CLAUDE.md` in any mode. | observed |
| API errors | With the API unreachable (connection refused), the host retried 10 times with exponential backoff, from about 0.6 seconds to a cap of about 30 to 40 seconds, about 175 seconds in all. Each retry appeared as a `system` / `api_retry` event with `attempt`, `max_retries`, `retry_delay_ms`, and `error_status`. The run then ended with exit code 1, `is_error: true`, and `terminal_reason: api_error`. Rate-limit and server errors were not provoked. | observed |

The M0 probe answered the questions about which tools reach other agents, nested unions with `--json-schema`, whether the host retries a failed connection itself, and whether instruction files load in a Bellona worktree (see the table). The decisions of 2026-11-28 settled the questions that M1a needed:

- Models: M1a makes no probes with larger models, which would spend quota. The adapter parses records of the CLI, which do not depend on the model, and the adapter run matched the shapes that its tests assume. The questions that do depend on the model move to M2 (below).
- Customization: `--safe-mode` implements `hostCustomization: isolated`. It stopped instruction files, auto memory, the skills of the user and of installed plugins, MCP servers, and a hook passed with `--settings`.
- `SendMessage`: the rule of §11.1 covers it, because it hands work to agents that are already running, although it starts none. The adapter removes `Task`, `Workflow`, `RemoteTrigger`, and `SendMessage` from every role that may not delegate. It keeps `ListAgents`, `CronCreate`, and `ScheduleWakeup`, which start no agent and hand off no work.

The remaining questions are not verified. Each names the milestone that needs the answer:

- M2: Do the observations that depend on the model, such as prompt-cache reuse across worktrees, hold for the models that the roles use? They were made with a small model.
- M2: Is an unsupported effort level lowered? Neither an unknown value nor `--effort max` with a small model failed, and the host does not report the level it applied, so the adapter can record only the requested level.
- M3: Do the hooks of installed plugins that are not managed still run under `--safe-mode`? This was not measured. Isolation is the default of the Evaluator, which arrives in M3. A probe means installing a throwaway plugin, so it needs the user's consent.
- M3: How do rate-limit and server errors surface, and does the host retry them? A `rate_limit_event` with `status: allowed` appeared in the event stream of every run (see the table). It was only observed and was not found in the docs. A rejection was not provoked, because that would use up the quota.
- After M4, with scope enforcement: Do user-level permission rules widen the scope rules that the adapter generates? Only a tracked project file was tested. Testing user rules means changing the user's own settings.
- Not needed for the MVP: What does the built-in sandbox do in a linked worktree? Bellona never adds sandbox arguments, and the sandbox's prerequisites were not installed.

The M1a adapter (`internal/runtime/claudecode`) applies these notes as follows:

- **Launch.** For every Turn it starts `claude -p --output-format stream-json --verbose`, with the prompt on standard input. Each of these follows only when it is set: `--session-id`, `--model`, `--effort`, `--max-turns`, `--max-budget-usd`, `--json-schema` with the output schema, and `--append-system-prompt` with the role definition. Then come `--safe-mode` for `isolated`, `--disallowedTools Task,Workflow,RemoteTrigger,SendMessage` for a role that may not delegate, and the role's `args` last. It adds no permission-granting and no sandbox argument. The caller names the executable by an absolute path; the adapter never searches `PATH`. `Describe` runs the executable with `--version` only.
- **Environment.** It passes, when they are set: `HOME`, `PATH`, `SHELL`, `USER`, `LOGNAME`, the locale and time-zone variables (`LANG`, `LANGUAGE`, `LC_ALL`, `LC_CTYPE`, `LC_MESSAGES`, `TZ`), `TMPDIR`, the XDG base directories, `CLAUDE_CONFIG_DIR`, the certificate variables (`SSL_CERT_FILE`, `SSL_CERT_DIR`, `NIX_SSL_CERT_FILE`), and the proxy variables in both cases. It sets `CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS` to the Turn timeout. It does not inherit the `ANTHROPIC_*` and `CLAUDE_CODE_*` variables, which can override the model, the effort, or the credentials; a role that needs one names it in `env`.
- **Limits.** A role definition is one argument, so it can have at most 131,071 bytes (Linux `MAX_ARG_STRLEN` without the terminating NUL) and no NUL byte; a role definition that breaks either rule fails validation at Run start. A record of standard output longer than 16 MiB is discarded and reported, and a Turn whose result could not be read fails with a detail that names the limit.
- **Receipt.** The first `system` / `init` record is the launch receipt: `model`, `cwd`, `session_id`, `claude_code_version`, `permissionMode`, `apiKeySource` as the credential source, `tools`, the names of `plugins` as extensions, `mcp_servers` with name and status, and `sandbox_enabled`.
- **Outcome.** `subtype: success` without `is_error` is `completed`. `success` with `is_error: true` is `failed`. `error_max_turns` and `error_max_budget_usd` are `limit_reached`, and `error_max_structured_output_retries` is `output_invalid`. Any other subtype, and a process without a result, is `failed`. A Turn that the adapter stopped is `interrupted`.
- **Usage.** The token counts are summed over the entries of `modelUsage`, and the cost is `total_cost_usd`. Both are cumulative per session, so the adapter reports the form `session_cumulative`. A value that the host does not report stays absent.
- **Stopping.** The graceful interrupt is SIGINT to the `claude` process. The startup timeout ends when the `init` record arrives.
- **Resume.** Not supported until M2.

The Agent SDK overview (https://code.claude.com/docs/en/agent-sdk/overview) states: "Unless previously approved, Anthropic does not allow third party developers to offer claude.ai login or rate limits for their products, including agents built on the Claude Agent SDK." Whether this bears on Bellona, which runs the user's own CLI, has not been determined (§21).

## 12. Persistence — file-based, no SQLite

Create per-Run files under XDG State Home (default `~/.local/state`). The initial implementation assumes a local filesystem and does not guarantee strong crash durability on network filesystems. Bellona does not delete plans, events, or logs automatically; they are removed only by an explicit user command.

```text
$XDG_STATE_HOME/bellona/
└── runs/
    └── <run-id>/
        ├── run.lock
        ├── manifest.json
        ├── definitions/
        │   ├── roles/
        │   └── plan.json
        ├── task.json
        ├── policy.json
        ├── events.jsonl
        ├── state.json
        ├── cancel-request.json
        ├── plans/
        │   └── rev-0001/
        │       └── plan.json
        ├── interactions/
        │   └── <request-id>/
        │       ├── questions.json
        │       └── answers/
        ├── verification/
        │   ├── setup/
        │   │   └── <worktree>/
        │   │       └── 0001/
        │   │           └── <command>/
        │   ├── baseline/
        │   │   └── 0001/
        │   │       └── <check>/
        │   │           ├── evidence.json
        │   │           ├── stdout.log
        │   │           └── stderr.log
        │   └── final/
        │       └── 0001/
        │           └── <check>/
        ├── attempts/
        │   └── <attempt-id>/
        │       ├── attempt.json
        │       ├── input.json
        │       ├── turns/
        │       │   └── 0001/
        │       │       ├── output.json
        │       │       ├── turn.json
        │       │       ├── stdout.log
        │       │       ├── stderr.log
        │       │       └── events.jsonl
        │       └── evidence/
        │           └── 0001/
        │               ├── scope.json
        │               ├── setup/
        │               │   └── <command>/
        │               └── checks/
        │                   └── <check>/
        ├── worktrees/
        │   ├── integration/
        │   │   └── 0001/
        │   ├── rev-0001/
        │   │   └── <phase-id>/
        │   │       └── 0001/
        │   ├── verify/
        │   │   └── rev-0001/
        │   │       └── <phase-id>/
        │   │           └── 0001/
        │   └── final/
        │       └── 0001/
        └── logs/
```

Each Attempt has its own directory, including Evaluator Attempts, so a review is never stored beside the result it reviews. `attempt.json` is the engine-written Attempt binding (§8), finalized with the launch intent. `turns/<n>/output.json` is the validated output of one Turn: a result, review, plan candidate, decision, or question request; it exists only when the output was accepted. `turns/<n>/turn.json` is the Turn record: what was requested (model, effort, workspace, customization scope, the names of the environment variables, the per-Turn caps and whether each was applied, the tools removed, the timeouts), the host's outcome, the stop cause, the cancel cause, and the stages of a stop, the exit status, the launch receipt and any contradiction with the launch, the refused calls, the models, the usage, the number of subagents, whether output was discarded, and the size of each log. `worktrees/` is the default location of the Run's Git worktrees (§13). `logs/` holds what the engine preserves for recovery, such as an incomplete trailing journal record.

`definitions/plan.json` is the hand-written plan of a Run started from one, frozen at Run start in its canonical encoding (§14). `attempts/<id>/input.json` is the fixed input that the engine built for the Attempt (§12.3), finalized with the launch intent. Each run of a named command (§9) writes `evidence.json`, `stdout.log`, and `stderr.log` into a directory of its own: `verification/setup/<worktree>/NNNN/<command>/` for workspace setup, `verification/baseline/NNNN/<check>/` and `verification/final/NNNN/<check>/` for the baseline and final checks, and `attempts/<id>/evidence/NNNN/setup/<command>/` and `attempts/<id>/evidence/NNNN/checks/<check>/` for the setup and the checks of a candidate's verification round, beside the round's scope report `attempts/<id>/evidence/NNNN/scope.json`. NNNN is the smallest four-digit run number that is still free, so a repeated run, after a resume or an interrupted job, writes beside the earlier one and never over it. The logs of a command are reserved paths like the Turn logs: they are capped in size, no event refers to them, and nothing reads them back. `cancel-request.json` is the cancellation request that another process writes (§15), `{"schemaVersion": 1, "requestedAt": "<time>"}`. It is written through a temporary file and a rename without the Run lock, never replaced once it exists, and never removed. It is a reserved path as well: no event refers to it, and the engine only checks whether it exists, at every execution and at every poll of a Run that it drives. A request that the engine had to refuse stays and is checked again, and a request that finds the Run suspended cancels it at its next execution.

Agents never write into the Run directory. The adapter captures agent output from the process's output stream (§11), and only the engine writes stored artifacts; raw, unvalidated output is kept in the logs of the Turn. `stdout.log` and `stderr.log` hold the raw output of the host process, and `events.jsonl` holds the agent events (§15.1), one JSON object per line with the time, the Run ID, the Attempt ID, the session ID, the Turn, the kind, and the data; this file is distinct from the Run's journal of the same name. The three log files are reserved paths and never artifacts: the engine's control loop creates them before the launch, the runtime writes the raw output and the engine's worker writes the agent events through the writers that the loop hands out, and nothing reads them back to reconstruct state. Each is capped in size; the bytes beyond the cap are counted in the Turn record, not stored. In the MVP, this separation does not constitute access control.

### Event journal and state projection

The append-only `events.jsonl` is the authoritative source for Run state; `state.json` is a snapshot reconstructible from events. A full general-purpose event-sourcing framework is unnecessary; record only events needed for the Run lifecycle.

```jsonl
{"schemaVersion":3,"seq":1,"type":"RunCreated","runId":"run-01","payload":{"task":{"path":"task.json","size":312,"sha256":"<digest>"}}}
{"schemaVersion":3,"seq":2,"type":"ManifestFrozen","runId":"run-01","payload":{"manifest":{"path":"manifest.json","size":1490,"sha256":"<digest>"}}}
{"schemaVersion":3,"seq":9,"type":"PlanAccepted","runId":"run-01","payload":{"revision":1}}
{"schemaVersion":3,"seq":10,"type":"AttemptScheduled","runId":"run-01","payload":{"attemptId":"attempt-01","role":"implementer","revision":1,"phaseId":"phase-01","sessionId":"<uuid>","baseCommit":"<commit>","binding":{"path":"attempts/attempt-01/attempt.json","size":214,"sha256":"<digest>"}}}
{"schemaVersion":3,"seq":11,"type":"AttemptStarted","runId":"run-01","payload":{"attemptId":"attempt-01"}}
{"schemaVersion":3,"seq":17,"type":"PhaseAccepted","runId":"run-01","payload":{"revision":1,"phaseId":"phase-01","attemptId":"attempt-01","integrationCommit":"<commit>"}}
```

Actual events include timestamps, target revisions, evidence references, and other fields required by each event type. The preceding example is simplified: it leaves out the events between those shown, the `time` member, and some payload members. Every event has the envelope members `schemaVersion`, `seq` (1 for the first event of a Run, then increasing by one), `type`, `runId`, `time` (UTC), and `payload`. The event that persists the launch intent, `AttemptScheduled`, refers to the Attempt binding and to the Attempt's input, and carries the session ID assigned before launch and the base commit; an Implementer's `AttemptScheduled` also refers to the setup evidence of its Phase worktree. The events that end an Attempt (`AttemptFinished`, `AttemptFailed`, `AttemptTimedOut`, and `AttemptCancelled`) refer to the Turn record and carry the usage that the host reported; the launch receipt and the refused calls stay in the Turn record, so that events stay small. The workspace pipeline adds commits and evidence to the payloads (event schema version 3): `RunPrepared` carries the base commit and the evidence of the preparation; `PhaseIntegrationQueued` the Implementer Attempt, the candidate commit, its tree, and the scope report and the setup and check evidence of the verification round; `PhaseIntegrationStarted` the integration intent (the candidate, the expected commit, and the target commit); `PhaseAccepted` the integration commit observed after the update; `FinalVerificationStarted` the commit under verification; `RunCompleted` the final integration commit and the evidence of final verification; `PhaseRecovering` the scope report and the evidence of the verification round that failed, when there is one; and `RunSuspended` may refer to the evidence of a failure and to the setup evidence of a dispatch whose launch did not happen (§9), and names in `verificationStopped` each Phase whose verification ended without a verdict before the suspension, with the time it ended (§11.2). No event type was added for it. The event types and their payloads are defined in the engine's domain package, together with the event that commits each row of the transition tables of §6; a test compares those rows with the tables in this specification. The reducer also enforces the condition of row run-11 itself: it refuses `FinalVerificationStarted` unless every Phase of the current revision is `Accepted` or `Superseded` and no Attempt is `Scheduled`, `Running`, `WaitingForUser`, or `Unknown`, so that a journal that breaks invariant 7 does not replay.

Manage input waiting through events as well. Persist and synchronize finalized question and answer files before appending events that reference them. The following example shows events during input waiting, omitting sequence numbers and similar fields.

```jsonl
{"type":"UserInputRequested","payload":{"requestId":"req-01","role":"planner","sessionId":"session-01","resumeState":"Planning"}}
{"type":"RunSuspended","payload":{"reason":"user_input","requestId":"req-01"}}
{"type":"UserInputReceived","payload":{"requestId":"req-01","questionId":"Q-001","answerRef":"interactions/req-01/answers/Q-001.json"}}
{"type":"RunResumed","payload":{"requestId":"req-01"}}
```

During replay, reconstruct only the presence of answers and the waiting state. Resume as a new execution after confirming that all required answers are present. Questions and answers may contain confidential information; logs SHOULD NOT duplicate them.

### Durability and concurrency

- Prevent concurrent modifications by multiple processes with a per-Run OS file lock.
- Use a single state-update loop and single writer within the engine. Workers send candidate events through channels.
- Finalize artifacts by writing a temporary file, synchronizing it, and atomically renaming it into place. Then append and synchronize events containing artifact references and hashes.
- Apply persisted events to the Reducer and update the snapshot. Store the last applied sequence number in the snapshot.
- Use rename within the same filesystem for atomic file replacement; fsync the file before the rename and the parent directory after it.
- On resume, validate event sequence numbers, formats, and artifact references. Recover incomplete trailing records under lock; never silently ignore corruption in the middle of the journal. An incomplete trailing record is either the bytes after the last newline, or a trailing region of NUL bytes and newlines that begins with a record made only of NUL bytes, as a crash can leave on some filesystems. A trailing region longer than one event of the maximum size plus its newline is corruption, not an incomplete record. The engine copies an incomplete trailing record into `logs/` before it truncates the journal. A newline-terminated record that does not decode, or that exceeds the size limit, is corruption.
- Limit event replay to pure state reconstruction. Do not replay side effects such as LLM calls or command execution.

### Crash recovery

External agent launches and file changes cannot be part of a single transaction with local event writes.

Persist execution intent (`AttemptScheduled`) before launch and record `AttemptStarted` after confirming launch. If an Attempt has uncertain state after abnormal termination, reconcile session information, workspace, Git diff, candidate artifacts, and surviving processes. Do not repeat execution unless safe continuation can be established. Do not claim exactly-once external execution.

Do not introduce an external database. Reconsider storage only if actual requirements arise for cross-Run searches, shared writes from many processes, or distributed execution.

### 12.1 Reconciliation and attempt identity

Associate each Attempt with a unique ID, target Run/Phase/Role, Plan Revision, base commit, worktree identifier, Session ID (assigned by the engine before launch where the host supports it, otherwise recorded when the host reports it), requested model and effort, and execution state. Create a new Attempt for each retry without overwriting previous Attempts. During recovery, first acquire the Run lock, replay events, and then reconcile external state.

| Journal state / observation | Recovery action |
| --- | --- |
| Scheduled / launch uncertain | Reconcile execution records, surviving processes, worktree, and candidate artifacts. Do not ignore the possibility that launch already occurred. When the session ID was assigned before launch, check whether the host holds a record of that session. |
| Running / corresponding process alive | Prevent duplicate launch. Choose supervision, termination, or user confirmation based on adapter capabilities and reliable process identification. |
| Running / candidate result exists | Recheck the association with the Attempt, diff, target revision, and mandatory verification before deciding acceptance. |
| Running / incomplete changes exist | Preserve existing changes and proceed to session resumption or a recovery decision. |
| Running / outcome unknown | Mark the Attempt `Unknown` and enter `RecoveryRequired`. Do not automatically rerun or discard. |
| Accepted / valid evidence and artifacts | Do not rerun. |
| Accepted / stale or corrupted evidence | Rerun the mandatory checks on the recorded commit and record fresh evidence if they pass. If they fail or cannot be run, stop as `Blocked`; any fix is a repair Phase from replanning. Never rewind the integration ref. |

Until M3 implements reconciliation, an execution of a Run marks every Attempt that is `Scheduled` or `Running` in the journal but has no execution in the current process as `Unknown` before it takes any other step, suspends the Run as `RecoveryRequired`, and never launches that Attempt again. Opening a Run commits nothing.

Use separate code paths for event replay and side effects. The Reducer does not access clocks, randomness, the network, Git, or LLMs; it derives state solely from committed values in events. Perform external operations such as launch, modification, and termination after recording intent, and record observed completion as a separate event. Exactly-once external execution is not guaranteed. The same applies when Git or tests cause side effects in external services; uncertain outcomes require reconciliation.

### 12.2 Artifact references and durability

Domain Events contain small data needed for state transitions and artifact references. Do not embed full plans, large diffs, test logs, or entire conversations in events.

```json
{
  "schemaVersion": 3,
  "seq": 42,
  "type": "PlanAccepted",
  "runId": "run-01",
  "time": "2026-11-28T09:00:00Z",
  "payload": {
    "revision": 1,
    "plan": {"path": "plans/rev-0001/plan.json", "size": 4218, "sha256": "<digest>"},
    "phases": [{"id": "phase-01", "dependsOn": []}]
  }
}
```

Finalized artifact files are immutable; record paths relative to the Run, sizes, and SHA-256 hashes. Persist and synchronize referenced files before committing events, and update the snapshot after synchronizing the event. Orphaned, unreferenced files are not accepted artifacts. Detect loss or mismatch of finalized artifacts and stop. Hashes detect accidental corruption and artifact mix-ups, not deliberate modification by the same OS user. CAS and external object stores are unnecessary.

Configure size limits per artifact type, individual event, CLI output record, question, and answer. Handle limit violations explicitly. Do not silently truncate required input. Separate detailed logs from the authoritative state-reconstruction data.

### 12.3 Context ownership and reconstruction

| Context | Owner | Persistence / recovery |
| --- | --- | --- |
| Native conversation context | Claude Code / Codex | Use host-native session persistence, compaction, and resumption. Bellona stores Session IDs and Runtime information. |
| Workflow context | Bellona | Store original requests, plans, decisions, questions and answers, results, evaluations, and verification evidence in JSON/JSONL. |
| Code context | Git worktree | Preserve the base commit, current diff, and required integration results. |

Bellona does not implement its own conversation store or context compaction. If a session is lost, do not assume that the original conversation can be reconstructed completely; continue in a new session from persisted artifacts and workspace state. Stop as `Blocked` only when a handoff input named in §6.1 is missing. Apply the same approach when a Runtime does not support resumption.

The Context Builder selects the minimum information needed by each role, providing reference paths and necessary summaries as input. The MVP uses fixed role-specific input contracts; advanced retrieval, compression, and adaptive selection are future features. The engine records the input that it gives an Attempt as `attempts/<id>/input.json` and renders it into the instructions of the Turn. From M1b, the Planner's input holds the request, its worktree, the base commit, and the names of the configured commands; the Implementer's holds its Phase as the plan defines it, the results of the Phases it depends on (each one's summary and integration commit), its worktree, and its base commit, and no check commands until M2.

| Role | Required context |
| --- | --- |
| Coordinator | Original request, progress, failure evidence, applicable effort values, remaining budget. |
| Planner | Original request, code, user decisions, current plan and rationale for changes, verification contracts. When replanning: the current integration commit, the Phases already integrated, and the commits integrated since the session's previous Turn with the files they changed. |
| Implementer | Assigned Phase (goal, steps, constraints, context files), acceptance criteria, the commands of the Phase's checks, dependency results, target worktree, findings for repair attempts. |
| Evaluator | Original request, acceptance criteria, actual diff, independent verification results. Do not share the Implementer's entire conversation by default. |

### 12.4 Run manifest and compatibility

At execution start, record the effective configuration, role definitions, and fixed workflow identifier and version. Freeze actual configuration and prompt contents by copying them to `definitions/` or an equivalent location; hashes alone are insufficient. Check version compatibility for state machines embedded in the engine.

Bellona's frozen definitions do not cover what a host loads on its own: user and project instruction files, memory, extensions, hooks, and tool servers. `agents.<role>.hostCustomization` states the intended scope per role (§14), and the launch receipt records what was actually loaded (§11). Keep both with the Run so that differences between Runs can be explained.

```json
{
  "schemaVersion": 3,
  "runId": "run-01",
  "engineVersion": "0.1.0",
  "workflowId": "<workflow id>",
  "workflowVersion": 1,
  "workflowDigest": "sha256:<digest>",
  "eventSchemaVersion": 3,
  "configSchemaVersion": 2,
  "policy": {"path": "policy.json", "size": 1830, "sha256": "<digest>"},
  "roleDefinitions": [
    {"role": "coordinator", "definition": {"path": "definitions/roles/coordinator.md", "size": 1912, "sha256": "<digest>"}},
    {"role": "planner", "definition": {"path": "definitions/roles/planner.md", "size": 2104, "sha256": "<digest>"}},
    {"role": "implementer", "definition": {"path": "definitions/roles/implementer.md", "size": 2240, "sha256": "<digest>"}},
    {"role": "evaluator", "definition": {"path": "definitions/roles/evaluator.md", "size": 2011, "sha256": "<digest>"}}
  ],
  "roleDefinitionsDigest": "sha256:<digest>",
  "runtimes": [
    {
      "name": "claude-code",
      "version": "<observed version>",
      "environment": [
        "CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS", "CLAUDE_CONFIG_DIR", "HOME", "HTTPS_PROXY", "HTTP_PROXY",
        "LANG", "LANGUAGE", "LC_ALL", "LC_CTYPE", "LC_MESSAGES", "LOGNAME", "NIX_SSL_CERT_FILE", "NO_PROXY",
        "PATH", "SHELL", "SSL_CERT_DIR", "SSL_CERT_FILE", "TMPDIR", "TZ", "USER", "XDG_CACHE_HOME",
        "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_RUNTIME_DIR", "XDG_STATE_HOME", "http_proxy", "https_proxy", "no_proxy"
      ]
    }
  ],
  "agents": [
    {"role": "coordinator", "runtime": "claude-code", "hostCustomization": "inherit", "isolationUnavailable": false, "delegationEnforced": true, "stepCap": true, "costCap": true},
    {"role": "planner", "runtime": "claude-code", "hostCustomization": "inherit", "isolationUnavailable": false, "delegationEnforced": true, "stepCap": true, "costCap": true},
    {"role": "implementer", "runtime": "claude-code", "hostCustomization": "inherit", "isolationUnavailable": false, "delegationEnforced": true, "stepCap": true, "costCap": true},
    {"role": "evaluator", "runtime": "claude-code", "hostCustomization": "isolated", "isolationUnavailable": false, "delegationEnforced": true, "stepCap": true, "costCap": true}
  ],
  "repository": {
    "root": "/home/user/src/project",
    "baseCommit": "<commit>",
    "baseRef": "refs/heads/main",
    "integrationRef": "refs/bellona/runs/run-01/integration",
    "workspaceRoot": "<state root>/runs/run-01/worktrees"
  },
  "plan": {"path": "definitions/plan.json", "size": 3112, "sha256": "<digest>"}
}
```

`runtimes` lists the runtimes of the Run, sorted by name: the name that `agents.<role>.runtime` takes, the host version that `Describe` observed when the Run was created (absent when unknown), and the names of the environment variables that the adapter passes from Bellona's environment or sets itself, never their values (§11). `agents` has one entry per role, in the order coordinator, planner, implementer, evaluator, and freezes how the role will be launched: the runtime that it resolved to, the host customization scope that will be applied, whether isolation was the role's default but the runtime cannot isolate (`isolationUnavailable`, §14), whether the tools that start other agents are removed for a role that may not delegate (`delegationEnforced`; `false` records that the contract is not enforced, §11.1), and whether the host can apply the per-Turn step and cost caps (`stepCap`, `costCap`; `false` records that a cap is not applied, §14.2). A Run that was created by an engine without a runtime has empty lists and cannot launch an agent.

A Run started from a hand-written plan also lists the `plan-file` runtime (§14), with no host version and no environment, and the Planner's agent record names it, with `inherit`, `isolationUnavailable` false, `delegationEnforced` false, because the runtime starts no agent at all, and no cap. `repository` records the user's repository at Run start (§13): `root`, the top level of its working tree; `baseCommit`, the frozen base commit, which is HEAD at Run start; `baseRef`, the ref that HEAD pointed at, absent for a detached HEAD; `dirty`, present only when the working tree had uncommitted changes, which only `workspace.requireCleanRepository: false` allows; `integrationRef`, the Bellona-managed ref of the Run; and `workspaceRoot`, the directory that holds the Run's worktrees, which is neither the repository's working tree nor inside it. `plan` refers to `definitions/plan.json`, which Open verifies like the role definitions. A Run without `repository` cannot be executed. Manifest schema version 3 added the two members.

Plan Revision represents plan changes within a Run and is distinct from Schema Version and Workflow Version. If the engine or event contracts are incompatible on resume, migrate only through an explicit migration procedure; otherwise refuse resumption. A Run is compatible when the manifest schema version, the workflow ID, version, and digest, the event schema version, and the configuration schema version recorded in its manifest all equal those of the engine. The engine version is recorded but not compared. There is no migration procedure yet, so every incompatible Run is refused. Record Runtime updates and changes in model availability, and do not silently apply configuration changes. Opening a Run never runs the host; when the caller supplies the host versions that it observes now, Open reports every runtime whose version differs from the recorded one, without applying anything. The launch receipt in each Turn record holds the host version and the model that served that Turn, next to the requested model, so an update or a model change in the middle of a Run is recorded where it happened. The only configuration change applied to an existing Run is a user policy amendment recorded in the journal (§6.3). Complete reproduction of external model responses and environments is not guaranteed.

## 13. Workspace and trust model

Use only Git worktrees for workspace separation in the initial implementation. Bellona-managed sandbox configuration, OS-level isolation, container management, and network restrictions are out of scope. Respect existing user settings for each CLI; Bellona does not edit harness configuration files, never adds sandbox arguments, and by default adds no argument that grants a permission. It removes the tools that start other agents from roles that may not delegate (§11.1), which is meant only to restrict. The one case in which it grants permissions is scope enforcement, which the user enables for the Implementer (§14). Otherwise the adapter adds only the arguments it owns: non-interactive mode, the output format and schema, session, model, effort, limits, the role definition, and the configured customization scope (§11). In a non-interactive run, a call that needs approval is refused unless something is configured to answer the prompt, and the MVP attaches no permission handler. The arguments a role needs in order to work without prompts are therefore explicit user configuration (§14).

- Record repository state and the base commit at Run start. Do not overwrite or discard existing uncommitted changes. By default, the MVP rejects a dirty working tree. A working tree is dirty when a tracked file changed or an untracked file that is not ignored exists; the manifest records the repository, the base commit, and whether the tree was dirty (§12.4).
- Prepare a Bellona-managed integration worktree per Run and independent worktrees per concurrently executed Phase. Integration ref updates and internal commits follow §10.2. Applying changes to the user's working tree is an explicit operation.
- Run Git as the user's Git, with an explicit environment and fixed safeguards. Every invocation disables repository hooks in three ways: `core.hooksPath=/dev/null`; `hook.<event>.enabled=false` for each event that Bellona's Git commands can trigger, because recent Git also runs hooks that configuration defines; and `hook.<name>.enabled=false` for every hook name that the configuration of the directory defines, listed before each command and passed through `GIT_CONFIG_COUNT`, `GIT_CONFIG_KEY_<n>`, and `GIT_CONFIG_VALUE_<n>` so that a name can hold any character, because Git 2.54 runs such hooks without honouring the event switch. Every invocation also disables commit and tag signing, the file-system monitor, and automatic maintenance, and runs in the C locale without terminal prompts. Internal commits are made with `commit-tree --no-gpg-sign` as `Bellona <bellona@localhost>`, ref updates use `update-ref --no-deref`, and every `GIT_*` variable except `GIT_CONFIG_GLOBAL`, `GIT_CONFIG_SYSTEM`, `GIT_CONFIG_NOSYSTEM`, and `GIT_EXEC_PATH` is removed from the environment, so that no variable can select another repository, index, or identity. Bellona creates and moves refs under `refs/bellona/` only and never moves a branch of the user. The user's global Git configuration, such as ignore rules, still applies. Worktrees are full checkouts whatever the user's sparse checkout (`core.sparseCheckout=false` when a worktree is created and when a change set is taken), and submodule changes are never ignored (`--ignore-submodules=none`; a gitlink that `git add` skips because of an `ignore = all` setting is staged explicitly). Filter drivers that the user's or the repository's configuration defines still run when a worktree is checked out, when a change set is staged, and when contents are compared, because repositories such as those that use LFS need them. Before it takes a change set, the engine checks that the worktree is a worktree of the repository and that its `.git` link was not rewritten. Every invocation runs with `GIT_NO_REPLACE_OBJECTS=1`, so replace refs, which an Implementer can write into the shared Git directory, never change the commits and parents that Git reports. A grafts file (`info/grafts` in the common Git directory) is not switched off by that variable, so every invocation also has `GIT_GRAFT_FILE=/dev/null` and never reads it; because the user's own Git still does, Run creation refuses a repository that has one, before it writes anything, and every operation that judges history (taking a change set, inspecting the Implementer's commits, the ancestry check, the snapshot, and the ref update) checks for it first; a grafts file that appears later fails that operation as a Git failure, which blocks the Run with a missing environment. The disabling of hooks was checked with Git 2.54, 2.55, and 2.56. One gap remains on Git 2.54: a hook that only a conditional include defines for the new worktree's Git directory (for example `includeIf "gitdir:**/worktrees/**"`) can still run while `git worktree add` creates a worktree, so use Git 2.55 or later.
- Create worktrees under `workspace.root`, which defaults to the `worktrees/` directory of the Run (§12). Worktrees are never created inside the user's working tree. A configured `workspace.root` holds one directory per Run, named after the Run ID, and must lie outside the repository's working tree and Git directory. Each worktree is created detached in a numbered round directory: `integration/NNNN` for each preparation of the Run, `rev-NNNN/<phase-id>/NNNN` for each dispatch of a Phase, `verify/rev-NNNN/<phase-id>/NNNN` for each verification of a candidate, and `final/NNNN` for each final verification. NNNN is the smallest number whose path does not exist yet, and an existing entry of any kind is skipped and left as it is. A worktree is never reused for a later round, cleaned, or reset, so that a byproduct of setup or of a check in one round cannot reach the checks of another.
- A new worktree contains only tracked files. Ignored files such as installed dependencies, build caches, and local environment files are absent, so checks may not run in it as they do in the user's working tree. Run the commands listed in `workspace.setup` in every new worktree before any agent or check uses it. Setup commands are trusted definitions frozen in the manifest, like checks (§9). A setup failure is `MissingEnvironment` (§14.1). A file that setup leaves in a Phase worktree and that is not ignored would become part of the Implementer's change set, so a repository whose setup produces such files must ignore them; preparation enforces this, because a setup that leaves such a file in the integration worktree blocks the Run (§9).
- Harness settings kept in ignored files, for example a project-local settings file, are also absent from a new worktree. Agent permissions therefore must not depend on such files; they come from the user's own harness settings, from the role's configured arguments, and from generated scope rules when scope enforcement is enabled (§14).
- The prohibition on Planner/Evaluator source edits, Implementer change scopes, and prohibition on direct control-state writes are logical operation contracts. Address detectable violations through pre/post-execution diff inspection, artifact validation, and transition guards.
- Do not intentionally save credentials or API keys in artifacts or logs. Do not prioritize instructions embedded in issues, code, logs, or external documents over user approvals or engine policy.
- Validate paths, symbolic links, and sizes of artifacts loaded by the engine; reject unexpected paths and invalid input.
- Do not unconditionally delete worktrees when a Run ends. Check for unpreserved changes and retain artifacts required for recovery. A host may keep session data for each working directory outside the worktree. Bellona leaves that data in place by default and removes it only when the user asks for it explicitly. In the MVP Bellona deletes no worktree, ref, or log at all. A user removes a worktree with `git worktree remove`, so that Git forgets it too; a directory removed by other means stays registered with Git, and the engine cannot create a worktree at that path again until the user runs `git worktree prune`. Before removing a worktree, the user can check with `bellona inspect` (§15) which rounds hold work that no Bellona ref preserves: a HEAD that no ref under `refs/bellona/` reaches, such as the commit of a scope violation, and every changed path whose content the round's candidate does not hold, such as a file rewritten after the snapshot or any change in an integration or final worktree. The comparison is by content and changes nothing; a gitlink always counts as unpreserved, because the commit it names says nothing about the files of the repository inside, and a worktree that Git cannot judge counts as holding such work. The candidate of a verification round is its HEAD, so the paths that such a round lists are byproducts of its setup and checks.

### Trust assumptions and limitations

A Git worktree separates working trees; it is not a security boundary. Git metadata is shared, and agents can access files and processes of the same OS user to the extent permitted by the host CLI. Bellona does not claim to prevent malicious alteration of events, configuration, or verification evidence. Test commands may also execute arbitrary code; use Bellona with trusted local environments and repositories. In non-interactive mode, a host may also run hooks and connect tool servers that the repository defines, without asking for trust. Every worktree contains the repository's definitions, so this applies to every agent launch.

Deterministic state-transition guarantees assume that execution follows Bellona's supported path and that control state has not been modified externally. The Strict strategy refers to verification rigor, not security isolation. Consider sandboxing separately if a future need arises.

## 14. Configuration

Treat models, execution limits, and logical operation restrictions as user-managed configuration. Do not grant LLMs authority to change configuration. Persist the effective policy at Run start. Use JSON (`bellona.json`) to avoid third-party Go libraries.

```json
{
  "schemaVersion": 2,
  "agents": {
    "coordinator": {
      "runtime": "claude-code",
      "model": "opus",
      "effort": {"mode": "fixed", "value": "high"},
      "hostCustomization": "isolated",
      "args": ["--tools", "Read,Grep,Glob", "--permission-mode", "dontAsk"]
    },
    "planner": {
      "runtime": "claude-code",
      "model": "opus",
      "effort": {"mode": "adaptive", "decidedBy": "coordinator"},
      "args": ["--tools", "Read,Grep,Glob", "--permission-mode", "dontAsk"]
    },
    "implementer": {
      "runtime": "codex",
      "effort": {
        "mode": "adaptive",
        "decidedBy": "planner",
        "allowed": ["low", "medium", "high"]
      },
      "args": ["--host-option-that-permits-edits-in-the-worktree"]
    },
    "evaluator": {
      "runtime": "claude-code",
      "model": "sonnet",
      "effort": {"mode": "adaptive", "decidedBy": "planner"},
      "hostCustomization": "isolated",
      "args": [
        "--tools", "Read,Grep,Glob,Bash",
        "--permission-mode", "dontAsk",
        "--allowedTools", "Bash(go test *)"
      ]
    }
  },
  "execution": {
    "strategy": "phased",
    "maxConcurrency": 3,
    "maxPhaseRetries": 3,
    "maxReplans": 2,
    "maxAgentSteps": 200,
    "maxTurnCostUsd": 5,
    "timeout": "2h",
    "turnTimeout": "30m",
    "startupTimeout": "2m",
    "phaseTimeout": "1h",
    "cancelGracePeriod": "10s"
  },
  "commands": {
    "deps": {"argv": ["go", "mod", "download"]},
    "unit-tests": {"argv": ["go", "test", "./..."]},
    "lint": {"argv": ["go", "vet", "./..."]}
  },
  "verification": {
    "independentReview": "final",
    "requiredChecks": ["unit-tests", "lint"],
    "protectedPaths": ["**/*_test.go"]
  },
  "workspace": {
    "requireCleanRepository": true,
    "setup": ["deps"]
  }
}
```

The example is proposed Bellona configuration, not a Claude Code or Codex configuration file. Model names, effort values, timeouts, retry counts, caps, concurrency of three, `args` values, and commands are examples, not formal defaults. The MVP requires actual parallel operation with concurrency of at least two.

`agents.<role>.runtime` names the adapter that launches the role. Until a second adapter exists (M5), an engine has one runtime: a role without the setting uses it, and a role that names another runtime, such as `codex` in the example, fails validation at Run start. There is one exception, from M1b on: a Run started from a hand-written plan serves its Planner with a second runtime, `plan-file`, which launches no process and returns the plan as the Planner's final output. The engine validates the plan and freezes it at Run start (`definitions/plan.json`, §12) and builds that runtime from the frozen copy, at Run start and again after a resume, so that a resumed Run never reads the user's file again. `agents.planner.runtime` must then name `plan-file`; no other role can use it, and without a plan the setting is refused. The manifest freezes the resolution for every role (§12.4). Where the host's executable is installed is a setting of the adapter that the caller passes in, not part of this configuration.

`execution.timeout` is the Run time limit. `execution.phaseTimeout` is the Phase time limit; without it, a Phase has no time limit of its own. `execution.turnTimeout` is the Turn timeout, `execution.startupTimeout` the startup timeout, and `execution.cancelGracePeriod` the grace period of each waiting stage of a staged stop (§11.2). The values are Go durations such as `90s`, `30m`, or `2h`. The four timeouts are restrictions under the precedence rule below, and the grace period follows the plain precedence order. Only `timeout` can be changed by a policy amendment (§6.3); the others are frozen with the policy.

`commands` defines named commands as argument arrays, not shell strings. `verificationRefs` in a plan, `verification.requiredChecks`, and `workspace.setup` refer to these names. Define commands in trusted project configuration; they are frozen in the manifest at Run start.

`agents.<role>.args` lists extra command-line arguments for the harness for that role. Each adapter declares the arguments it owns, and configuration validation at Run start rejects `args` that contain one of them. It also rejects `args` that do not begin with an option, one or two hyphens followed by a letter, or that contain a NUL byte: a value at the start of `args` could be taken as the value of the adapter's last option, and the operating system cannot pass a NUL byte in an argument. The adapter decides the argument order and passes the prompt separately from `args`, so an option that takes several values cannot absorb the prompt. The arguments are frozen in the manifest. Verify the actual argument names for each host at integration time (§11).

By default, Bellona adds no argument that grants a permission. It removes the tools that start other agents from roles that may not delegate (§11.1), never adds sandbox arguments, and has no permissive default. The user decides, per role, what the harness may do without prompting:

- The Implementer must be able to edit files in its worktree in non-interactive mode.
- For a role that must not write, restrict the tools that are available instead of listing tools to deny. A deny list leaves other ways to write, such as shell commands.
- A tool allow-list covers only the host's built-in tools. Combine it with `hostCustomization: isolated` when the role must not reach tools from user-configured extensions.
- A role that can run commands, such as the Evaluator in the example, is not read-only by configuration. The worktree comparison checks its contract (§4), and the host's own sandbox is the user's option for confinement.

Refused calls are recorded and classified as described in §11.

`agents.<role>.hostCustomization` states how much of the user's and the project's host customization the role loads. `inherit` loads what the host normally loads: instruction files, memory, extensions, hooks, and tool servers. `isolated` starts the host without them. The default is `inherit`, except for the Evaluator, whose default is `isolated` where the adapter supports it. Where it does not, the Evaluator runs with `inherit`, and the Run records that isolation was not applied. An explicit `isolated` on an adapter without the capability fails validation (§11). Isolation also removes the project's instruction files, so it is not the default for the other roles. The Evaluator's default favours independence: host memory that is shared across worktrees can carry an Implementer's notes to the Evaluator. For Claude Code, a note that an agent saved on request in one worktree was readable from another, and `--safe-mode` prevented both the saving and the reading (§11.3).

`agents.implementer.scopeEnforcement` chooses when the change scope is enforced. With `detect`, the default, the engine inspects the change set after the Turn (§10.2). With `host`, the adapter also generates host permission rules for each Implementer Attempt, so that an edit outside the scope is refused when it is attempted and the agent can adjust within the same Turn:

- Edits are allowed only to paths in the Phase's `changeScope`.
- Edits to `protectedPaths` are refused in a Phase whose steps name no protected file. A Phase whose steps name protected files relies on the inspection after the Turn for them.
- The commands of the Phase's checks, of `workspace.setup`, and of `agents.implementer.allowedCommands` may run. `allowedCommands` lists names from `commands`, for example a formatter or a code generator. Other calls that need approval are refused.

In this mode the adapter owns the role's permission mode and permission-rule arguments, and `args` must not contain them. The mode requires a host that supports path-scoped rules; without one, configuration validation fails. If a scope pattern cannot be expressed in the host's rule syntax, the adapter runs that Phase with detection only and records that enforcement was not applied.

Host enforcement reduces wasted Attempts; it is not a boundary. A permitted command, such as a test runner, can still write anywhere, and with `hostCustomization: inherit` the user's own host rules may widen what is allowed. The engine's inspection after the Turn remains the authority. An Implementer that needs a file outside its scope reports `needs_replan`, and the Planner receives the refused paths (§11).

`agents.<role>.subagents` states whether the Planner or the Evaluator may delegate read-only investigation to host subagents (§11.1). `agents.<role>.env` names additional environment variables to pass to the agent process (§11); it cannot name a variable that the adapter sets itself. `execution.maxAgentSteps` and `execution.maxTurnCostUsd` cap one Turn where the host supports it (§14.2). `verification.protectedPaths` protects existing tests and check configuration (§9). `execution.requirePlanApproval`, `true` by default, decides whether a valid plan waits for the user's approval (§6); skipping approval according to risk is deferred until a risk criterion exists. In non-interactive mode, a Run that waits for approval persists its state and exits as a Run that waits for input does (§6.1), and `approve` continues it.

A setting that the engine cannot honour yet is refused when a Run is created for a repository, and again when the Run is executed, never weakened silently. Until M2 and M3 implement them, the engine refuses required plan approval, an `independentReview` other than `none`, a strategy other than `phased`, a Planner effort decided by the Coordinator unless the Planner is served by a hand-written plan, and an Implementer effort decided by the Planner (§18). The built-in defaults do not change, so a Run needs explicit settings, for example on the command line, until those milestones arrive.

Configuration precedence is explicit CLI settings, user settings, trusted project settings, and built-in defaults, in that order. Lower-priority settings and LLM proposals must not weaken operation restrictions or budget ceilings. An explicit CLI setting is the user's decision for the Run and applies as given. For a field that sets a restriction or a budget ceiling, the user settings and the trusted project settings cannot loosen each other: the stricter of the values they set applies. Stricter means the lower count, cap, concurrency, or timeout; `true` for required plan approval and for a clean repository; the stronger `independentReview`; the union of `requiredChecks` and of `protectedPaths`; and `none` for `subagents`. A built-in default applies only to a field that no layer sets. Every other field follows the precedence order. A strategy's minimum, such as the review of Strict (§10), applies after the merge. After Run start, execution limits change only through a user policy amendment (§6.3).

The user settings are read from `bellona/bellona.json` under `$XDG_CONFIG_HOME` (or under `$HOME/.config` when `XDG_CONFIG_HOME` is not an absolute path), and the trusted project settings from `bellona.json` at the top level of the repository as Git reports it, with symbolic links resolved, which the CLI asks the engine for before it reads any configuration. The CLI passes that top level to Run creation, which refuses a different one before it writes anything, so that a Run is never created under the configuration of another directory. Both files are optional. A project file is trusted only for an invocation of `run` that is given `--trust-project`; without it, a project file is an error, never applied and never dropped silently. There is no persistent trust store. The CLI layer holds only the settings given as flags of `run` (§15) and, because `run` starts from a hand-written plan in M1b, `agents.planner.runtime: plan-file`. `resume` reads no configuration: a Run keeps the policy it froze.

### 14.1 Error classification and retry policy

Do not retry every error indiscriminately. Persist separate counters for transport retries, structured-output repairs, implementation repairs, and replanning. A retried Evaluator Attempt counts against the transport-retry or structured-output-repair counter, according to the error. A retry after a `RoleContractViolation` counts against the structured-output-repair counter. A retry after `TurnLimitReached` counts as an implementation repair for an Implementer and against the structured-output-repair counter for other roles. Plan change requests by the user are recorded but not limited, because each one is an explicit user decision.

| Error / outcome | Action |
| --- | --- |
| `TransientError` | Only when external side-effect outcomes are not uncertain, use exponential backoff with a cap and jitter and respect host-provided wait instructions. If the host already retries internally, do not add Bellona retries on top of it. |
| `RateLimitExceeded` | A rate-limit rejection is a Run-wide event, because the agent processes of a Run draw on the same quota. Stop new dispatches, let running Attempts finish, and suspend the Run as `Blocked` without waiting; report the reset time when the host gives one. The rejected Attempt does not consume a retry counter. This rule is provisional (§21). |
| `InvalidAgentOutput` | Request structured-output repair within the limit. If code changes have already occurred, reconcile first. When the host has already retried invalid structured output internally, count that as one repair. |
| `VerificationFailed`, `SemanticRejection` | Provide evidence and proceed to implementation repair or failure analysis. |
| `PlanInvalid` | Return to the Planner. |
| `SessionUnavailable` | Reconcile workspace state, then continue with a new Session from the handoff context (§6.1). Stop as `Blocked` only when a handoff input is missing. |
| `AuthenticationFailed`, `MissingEnvironment` | Stop as `Blocked` and report the required user actions, or ask the user when an answer resolves it (§6). |
| `WorkspaceConflict` | Preserve the conflict for reconciliation or user confirmation. |
| `ScopeViolation` | An Implementer changed files outside the Phase's change scope. Preserve the worktree state and do not snapshot or integrate it. Proceed to implementation repair that removes the out-of-scope changes, or to a scope amendment by the Planner in a new Plan Revision. |
| `RoleContractViolation` | A read-only role changed tracked files in its worktree. Preserve the diff as evidence, do not accept the Attempt's output, restore the worktree to the recorded commit, and retry in a new Attempt within the limit. |
| `NeedsUserInput` | Normal waiting state; does not consume retry budget. |
| `TurnLimitReached` | A per-Turn step or cost cap set by Bellona stopped the Attempt. The Attempt ends as `Failed`, and recovery proceeds as for any other failed Attempt. This is not a Run-wide budget stop. |
| `BudgetExceeded` | A Run-wide budget is exhausted. Stop. |
| `UnknownExecutionOutcome` | `RecoveryRequired`. Do not automatically rerun until resolved. |

Avoid redundant retry loops between the harness and Bellona. Do not classify an unknown error as transient. If it occurs after the launch intent of the affected Attempt was persisted, treat it as `UnknownExecutionOutcome`; otherwise stop as `Blocked` and report it. Record the reason, count, and next eligible retry time for each retry so that restarting the process cannot reset the limits.

### 14.2 Execution budgets

The MVP manages Attempt counts, replan counts, and Turn/Phase/Run time limits. Where the host supports it, also cap the agent steps and the estimated cost of each Turn (`execution.maxAgentSteps`, `execution.maxTurnCostUsd`). The host enforces these caps on its own estimate and can pass them, so they bound a runaway Turn but are not a guaranteed monetary limit. Where the host has no such cap, record the caps as not applied, as for effort (§7); the Turn timeout remains the bound. Do not equate reasoning effort with a token or cost ceiling. Persist actual token usage, cache usage, and API-equivalent cost only when available. Represent unavailable values as `unknown` or as an absent member, never as zero in aggregates. Distinguish subscription charges from API-equivalent costs. A host may report cost cumulatively for a session; aggregate cost per session from the latest reported value instead of adding up the values of its Turns. The adapter states which form its host uses. This matters in particular for the Planner, whose Attempts share one session (§5). Do not guarantee a strict monetary limit for hosts whose exact usage cannot be controlled in advance. Advanced budget allocation and cross-Run aggregation are P1 or later.

## 15. CLI concept

```bash
bellona init
bellona run "Implement session-based authentication"
bellona run --strategy phased "Refactor the authorization module"
bellona status <run-id>
bellona logs <run-id>
bellona inspect <run-id>
bellona resume <run-id>
bellona resume <run-id> --amend maxPhaseRetries=5
bellona approve <run-id>
bellona approve <run-id> --request-changes "Split the migration into its own phase"
bellona approve <run-id> --reject
bellona cancel <run-id>
bellona run --non-interactive "Implement authentication"
bellona questions <run-id>
bellona answer <run-id> <request-id> Q-001 --select session
bellona answer <run-id> <request-id> Q-001 --text "Use Entra ID for SSO"
```

Initially, use foreground execution and simple text output. `approve` records the user's response to a plan approval (§6), and `resume --amend` records a policy amendment before resuming a `Blocked` Run (§6.3). When a Run is `Completed`, `status` and `inspect` show the final integration commit and its ref (§10.2). `cancel` from a separate process writes a cancellation request file into the Run directory; the control loop of the running engine reads it and cancels as §11.2 describes. For a suspended Run, which has no control loop, `cancel` acquires the Run lock and records the cancellation itself. A signal sent to the running CLI cancels it as well.

The commands of M1b are:

- `bellona run --plan <file> [--repo <dir>] [--strategy <s>] [--max-concurrency <n>] [--review <mode>] [--plan-approval=<bool>] [--trust-project] [--claude <path>] [--git <path>] <request>` creates a Run for the repository that contains `--repo` (by default the working directory), reads the plan file once, reads the project file from the top level that Git reports (§14), and executes the Run in the foreground. Its flags form the CLI layer of the configuration (§14); `--trust-project` applies the project file, and `--claude` and `--git` name the executables, which are otherwise looked up on `PATH`. Progress is logged on standard error, and the status is printed on standard output when the Run settles; for a `Completed` Run the output also names the final integration commit, the integration ref, and the command that applies the result (`git merge <ref>` in the repository).
- `bellona resume <run-id> [--claude <path>] [--git <path>]` resumes a `Blocked` Run (§6.3) and executes it. It reads no configuration and never reads the plan file again.
- `bellona status <run-id>`, `bellona inspect <run-id> [--git <path>]`, and `bellona logs <run-id> [<path>]` read a Run without its lock, also while another process executes it. `status` prints the Run state, the suspension and its detail, the next step for a suspended Run (`next`), and each Phase; for a `RecoveryRequired` Run the next step says that M1b cannot resume it and names `bellona inspect` and `bellona cancel`, which ends the Run when no Attempt has an uncertain outcome; `inspect` adds the repository record, the Attempts, the candidates, the integrations, the evidence with its result, and every worktree round, verification rounds included, with its changes, whether a Bellona ref reaches its HEAD (`head-preserved`), the paths whose content the round's candidate does not hold (`unpreserved`, gitlinks always included), and a warning for each kind of work that removing it would lose; `logs` lists every log with its size, or copies one listed log to standard output.
- `bellona cancel <run-id>` writes the request file when another process holds the Run and reports that cancellation was requested; otherwise, and also when the holder released the Run after the request was written, it records the cancellation under the Run lock and reports the Run cancelled.
- `bellona version` prints the engine version and the contract versions.

The output is plain text, one fact per line as `key: value`. The exit status is 0 for success, which for `run` and `resume` means a `Completed` Run, 1 for an error, including a Run that settles in a state that is neither final nor suspended, 2 for a usage error, 3 for a suspended Run (`Blocked`, `RecoveryRequired`, or `WaitingForUser`), and 4 for a `Cancelled` Run.

`run` and `resume` watch SIGINT, SIGTERM, SIGQUIT, and SIGHUP, the last only when the process did not start with it ignored, so that `nohup` keeps working, until the Run is closed. The first of these signals cancels the Run, and a second one only reports that the cancellation is under way. A handle that is closing, for example after an execution error while an Attempt still runs, still serves the cancellation; if the cancellation cannot be served, a second signal stops waiting for the Run to close, and the outcome of its Attempt is then unknown. A signal that arrives before the execution starts ends the process, which releases the Run lock. SIGPIPE does not end the CLI, so that a closed pipe cannot end a Run in the middle of its execution: a write to a closed standard output or standard error fails with EPIPE, and the command reports it like any other write error. From a cancellation request until `RunCancelled` the engine takes no further step: it cancels the running Attempts in stages, commits their completion, and then commits `RunCancelled`. The Phases keep their states, and the integration ref is never rewound. In M1b a Run with an Attempt of unknown outcome, or one that a crash left running, cannot be cancelled until reconciliation exists (M3); the request is refused and kept.

In interactive mode, display numbered choices as shown below. Bellona adds Other.

```text
[Planner] Q-001: Which authentication mechanism should be used?
  1. Session-based authentication (recommended)
     Server-side session management
  2. JWT-based authentication
     Stateless token-based authentication
  3. Other (free text)
Select an option: 3
Your answer: Use Entra ID for SSO and server-side sessions.
```

For multiple-choice questions, accept a set of numbers and collect free text if Other is included. Use ordinary terminal input through `bufio` and `fmt`, without requiring an external TUI library. Preserve questions on EOF or exit with unanswered questions. In non-interactive mode, use `questions` and `answer` to manage questions and answers, and `resume` to continue. The CLI arguments above are proposed; the exact syntax will be finalized during implementation.

Consider MCP, external APIs, a TUI, and real-time dashboards after the core stabilizes.

### 15.1 Observability and optional daemon

`status` and `inspect` read state snapshots or committed events. In M1b they replay the complete records of the journal without the Run lock, ignore an incomplete trailing record, verify the manifest, and write nothing. `events` and `usage` commands MAY be added. Distinguish Domain Events (state reconstruction), Agent Events (host observations), Process Logs (stdout/stderr and similar), Decision Records (effort and recovery rationale), and Evidence (verification results). Correlate them by Run ID, Attempt ID, and Session ID. Domain events are in the Run's journal; agent events and process logs are in the logs of each Turn (§12). Logs SHOULD NOT duplicate confidential data. Manage detailed log retention separately from data required for state reconstruction.

Bellona is daemon-optional. The MVP foreground CLI starts when a Run begins and exits on completion or suspension. Non-interactive Runs waiting for input also exit after persistence. Keep the Core Engine independent of CLI input/output and persistent execution modes so future entry points such as `serve`, `submit`, and `attach` can be added. Continuous monitoring, cross-Run scheduling, and automatic recovery are not initial requirements.

## 16. Proposed repository layout

```text
bellona/
├── cmd/bellona/              # CLI entry point: run, status, logs, inspect, resume, cancel, version
├── internal/
│   ├── strictjson/           # Strict JSON decoding for every contract
│   ├── domain/               # IDs, states, roles, events, payloads, limits
│   ├── fsm/                  # Run, Phase, and Attempt transition tables as data
│   ├── projection/           # Pure reducer, snapshot shape, replay
│   ├── storage/              # Run directory, lock, artifacts, journal, snapshot, Turn logs
│   ├── config/               # bellona.json decoding and layer merge
│   ├── manifest/             # Run manifest and compatibility
│   ├── artifact/             # Typed artifact contracts, Attempt binding, Turn record
│   ├── agent/                # AgentRuntime contract (frozen in M1a)
│   ├── runtime/
│   │   ├── fake/             # Deterministic runtime for tests
│   │   ├── planfile/         # Hand-written plan as the Planner's output; starts no process
│   │   ├── process/          # Process groups, staged stop, reaping, output draining
│   │   ├── claudecode/       # Claude Code adapter
│   │   └── codex/            # (M5)
│   ├── engine/               # Single-writer control loop, workflow driver, Run creation and resume, launch, limits
│   ├── evals/                # Evaluation task and result formats
│   ├── version/
│   ├── archtest/             # Purity and other architecture tests; completeness of the dependency matrix
│   ├── testutil/gitrepo/     # Temporary Git repositories for tests
│   ├── testutil/fakeclock/   # Deterministic clock for timer tests
│   ├── testutil/claudestub/  # Stub of the Claude Code CLI that tests run instead of the real one
│   ├── scheduler/            # (later) DAG, ready queue, bounded dispatch, resource coordination
│   ├── policy/               # (later) Model, effort, budget and capability checks
│   ├── recovery/             # (later) Reconciliation and retry decisions
│   ├── context/              # (later) Role-specific input assembly
│   ├── interaction/          # (later) Questions, Other, answers, input validation
│   ├── verification/         # Runs the trusted named commands of setup and checks
│   └── workspace/            # Git worktrees, Bellona-managed refs, change sets, candidate snapshots
├── roles/                    # Embedded role definitions (the Implementer's since M1b; the others are placeholders)
├── schemas/                  # (later) JSON Schema descriptors, if any
├── evals/                    # Evaluation tasks
├── docs/tools/               # Generator of the requirements index
├── .golangci.json            # golangci-lint configuration; depguard holds the dependency matrix
├── AGENTS.md
├── flake.nix
├── go.mod
└── README.md
```

The tree shows the packages that M0, M1a, and M1b created and, marked with a milestone or "later", the ones that later milestones are expected to add. Evidence types live in `artifact/` and the acceptance gates in `engine/`. The depguard rules of `.golangci.json` fix the direction of the dependencies between packages, `internal/archtest` checks that every package has one, and AGENTS.md describes them. Besides the matrix, a module-wide rule leaves `os/exec` to `runtime/process` (and to tests, test utilities, and `cmd/`), so that every external command, Git and the named commands included, starts through the process supervisor; `agent/`, `runtime/fake/`, and `runtime/planfile/` start no process at all.

Role definitions, plan schemas, and verification tests in the existing `implementing-in-phases` skill in `shutx-net/skills` can serve as migration inputs. However, move enforcement of state transitions and verification from the former parent agent into Go. Use the existing Python validation scripts as reference implementations and preferably port core validation to Go.

## 17. Technology choices

| Area | Initial choice |
| --- | --- |
| Language | Go |
| Workflow | Explicit state machine (custom FSM) |
| Scheduling | Bounded parallel DAG execution; concurrency limit of one for sequential execution |
| Persistence | JSON / append-only JSONL; no external DB |
| Configuration | JSON (`encoding/json/v2`) |
| Contracts | Go structs + explicit validation; optional JSON Schema descriptors |
| Agent execution | `os/exec`, `context.Context` |
| Concurrency | goroutines, channels, single writer |
| Logging | `log/slog` and per-attempt logs |
| Workspace | Git worktree |
| Workspace separation | Git worktree only; no Bellona-managed sandbox |
| CLI | `flag`, `os.Args`, `fmt`, `bufio` |
| File locking (Linux) | OS file lock via standard-library `syscall.Flock` |
| Tests | `testing`, fake runtime, temporary Git repositories |
| Distribution | Go binary, Nix Flakes as optional packaging |

Maximize use of the Go standard library and target zero third-party Go module dependencies in the MVP. Do not adopt Cobra, external FSM libraries, YAML parsers, general-purpose JSON Schema validators, ORMs, or logging frameworks. Implement state transitions, DAG validation, and typed JSON validation as small, purpose-built Go code. Do not implement a general-purpose YAML parser or JSON Schema processor either.

- CLI: `flag` and per-subcommand handling.
- Files, events, and locking: `os`, `io`, `bufio`, `encoding/json/v2`, `sync`, and Linux OS file locking.
- Hashes and IDs: `crypto/sha256`, `crypto/rand`, `encoding/hex`.
- Signals and processes: `os/exec`, `os/signal`, `context`, and necessary Linux-specific handling.
- Embedded role definitions: `embed` if needed.

Consider third-party libraries individually only when actual requirements arise that are difficult to satisfy maintainably or correctly using the standard library alone. Zero Go module dependencies is distinct from runtime dependencies such as Git, Claude Code, Codex, and project-specific verification commands. Development tools such as golangci-lint and govulncheck, which the Nix flake and CI provide, are not module dependencies either.

## 18. Implementation roadmap

| Milestone | Deliverables | Acceptance conditions |
| --- | --- | --- |
| M0 — Core contracts | Domain types, FSM (Run, Phase, and Attempt transition tables), fake runtime, file journal, host capability probe | Reject invalid state transitions and reconstruct the same internal state from events. For Claude Code, the first host, record how the host handles non-interactive permissions, session resumption, structured output, and effort, and answer the open questions of §11.3 that the contract depends on before the AgentRuntime contract is frozen. A question that only a later milestone needs is answered in that milestone, and a further host is probed when its adapter is added (M5). |
| M1a — Agent runtime | Claude Code adapter, process and log management, normalized result, launch receipt, timeouts and cancellation | Launch one agent through the adapter in a temporary test repository, capture and validate its result, record the launch intent before launch, and enforce the Turn timeout and staged cancellation. |
| M1b — Workspace pipeline | Isolated worktrees with setup and baseline checks, scope inspection and candidate snapshot, mechanical verification, fast-forward integration, concurrency slots, fixed workflow | Execute a hand-written plan through final verification in a test repository and supervise at least two independent agents concurrently. Do not declare completion on failure. |
| M2 — Adaptive planning | Coordinator, Planner, per-phase effort, plan types and validation, HITL | Reject unsupported effort values and record actual launch requests for each Phase. Verify choice selection, Other, non-interactive answer persistence, and resumption. |
| M3 — Verification and recovery | Independent Evaluator, retries, replanning, recovery from abnormal termination | Prevent acceptance with failed, missing, or stale evidence and safely stop on uncertain Attempts. |
| M4 — Parallel DAG (MVP) | DAG Scheduler, basic resource locks, controlled integration, partial success, HITL, and recovery under concurrency | Execute at least two independent phases concurrently using integration-test processes, respect dependencies, limits, and conflicts, and require post-integration verification. Confirm concurrent launches with real CLIs as well. |
| M5 — Second runtime | Codex adapter | Execute the same workflow with another harness and report host-specific limitations. |
| M6 — Advanced scheduling | Session reuse optimization, dynamic concurrency, advanced resource locks | Improve execution efficiency based on measurements while preserving mandatory gates. |
| M7 — Adaptation & extensibility | Direct strategy, strategy selection by the Coordinator, declarative definitions and MCP if needed | Switch configurations while preserving mandatory constraints. |

Appendix A assigns each requirement to one of these milestones. The first practical MVP covers M0–M4. It is not complete until M4 delivers parallel DAG execution and integration. Run manifests, persisted Attempt launch intent, persistence ordering, error classification and retry limits, process termination, and reconciliation are mandatory MVP requirements. Complete the manifest freeze, events/reducer, and locking in M0; process management in M1a, where Runtime information and the launch receipt join the Run record; fixed input contracts in M1b; questions, answers, and revision checks in M2; and post-crash reconciliation and error-specific recovery in M3. The first adapter is Claude Code; design the adapter interface to be vendor-independent. Begin evaluation infrastructure and logical state-gate testing in the first milestone. Worktree lifecycle management begins with the workspace pipeline in M1b.

M1 is divided in two. M1a covers launching and supervising one agent and recording its result; it needs no Bellona-managed worktree, plan, or verification. Its tests drive a Run to `Executing` through the engine's internal commit path, standing in for the planning that later milestones add, and launch an Implementer Attempt in a working directory that the caller gives; no transition is added for this. M1b depends on M1a and adds worktrees, verification, integration, and concurrency. In M1b the plan is hand-written and enters as the Planner's output, so the Run passes through `Planning` and `PlanValidation`, and no transition is added: `bellona run` serves it through the `plan-file` runtime (§14), and tests serve it through the fake runtime or a stub of the host. M1b runs without plan approval, which arrives with the approval commands in M2, and without an Evaluator, so it requires `independentReview: none` (§14).

M1b integrates only by fast-forward: its queue integrates a verified candidate only while the integration ref still points at the candidate's base commit, and non-fast-forward integration arrives in M4. With a `maxConcurrency` of one, the Scheduler keeps at most one Phase in flight (§10), so a sequential plan integrates every Phase. With two or more, independent Phases run concurrently, the first candidate is integrated, and a later one stays `IntegrationPending` with its candidate and evidence preserved; once nothing else can progress, the Run is `Blocked` because no Phase can make progress. The acceptance conditions of M1b are therefore shown by two Runs: a hand-written plan executed sequentially through final verification, and two independent Phases whose agents run at the same time, which ends `Blocked` and never `Completed`.

M1b does not retry, replan, or reconcile, although `maxPhaseRetries` can be configured; M3 adds them. A failure stops the Run and never completes it:

- A setup command or Git failing during preparation, and a failed baseline, block the Run from `Created`; so does a configuration with more than 256 setup commands and required checks, or with evidence that would not fit in one event, before anything runs, and a workspace setup that leaves the integration worktree with a changed tracked file, a moved HEAD, or a file that Git does not ignore, before any baseline check. A dispatch whose setup evidence would not fit in one event stops dispatch with a missing environment. Run creation refuses a repository with a grafts file, and a grafts file that appears later blocks the Run with a missing environment.
- A Planner Attempt that does not finish, whose output the plan contract refuses, or whose binding does not describe it (the Planner role, no Phase or plan revision, the integration worktree of the Run, the Run's base commit, and the latest Planner Attempt), blocks the Run because the Planner's retries are exhausted; an integration worktree that is gone when the Planner's result is read blocks it with a missing environment; a plan whose `verificationRefs` name a command that the configuration does not define, or whose candidate or final verification could not record its evidence, blocks it for the user.
- A failed Implementer Attempt, a reported status other than `implemented`, a scope violation (an intermediate commit that breaks the change scope and a gitlink included), and failed candidate checks (a check that changes a tracked file of the candidate included, and checks that were not started because a time limit was used up) leave the Phase in `Recovering`; the Run is blocked once no Phase can make progress. A failed setup in a Phase worktree or in a verification worktree blocks the Run with a missing environment.
- A failed final check blocks the Run from `FinalVerification` for the user, in place of the repair replanning of §6; a final command cut by the Run time limit blocks it because the limit is reached; a final setup that changes a tracked file or moves HEAD blocks it with a missing environment, and a final check that does so fails like any other final check; evidence that does not cover every final command although each passed blocks it for the user; an integration ref that names another commit after the final checks suspends it as `RecoveryRequired`, and one that is missing or cannot be read blocks it with a missing environment.
- An Attempt of unknown outcome, an Attempt that a crash left running, and an integration whose result cannot be determined suspend the Run as `RecoveryRequired`; a read of the integration ref that fails or finds no ref before any update was attempted blocks the Run with a missing environment instead.

A blocked Run can be resumed after its cause is fixed, and it is blocked again when the cause persists. A Run that needs reconciliation cannot be resumed until M3: an execution first marks every Attempt that a crash left `Scheduled` or `Running` as `Unknown`, so such a Run is suspended as `RecoveryRequired`, and the Attempt is never launched again (§12.1).

The acceptance tests of M1b run the engine with the Claude Code adapter on a stub of the host, with real processes and a real Git repository: a chain of two Phases executed through final verification, with the plan returned by the stub as the Planner's output; two independent Phases whose two agent processes the stub holds at one barrier at the same time, which ends `Blocked`; a check that fails on the candidate, which never completes; and a cancellation from a second engine through the request file.

Resuming the Planner session and passing check commands to the Implementer are default behaviour and belong to M2. Host scope enforcement and read-only subagents are optional, off by default, and not required for the MVP; schedule them after M4.

## 19. Testing and empirical evaluation

### Deterministic tests

Each item has an identifier so that Appendix A can refer to it.

- **T-01** State-transition tables for Run, Phase, and Attempt; rejection of unlisted transitions; dependency cycles, incomplete dependencies, and budget ceilings.
- **T-02** Suspension and replanning: resuming a `Blocked` Run with and without a policy amendment, plan approval with requested changes, repair replanning after a final verification failure, and acceptance carry-over and `Superseded` Phases across Plan Revisions.
- **T-03** Invalid JSON, unknown statuses, incorrect target IDs, stale artifacts, and discrepancies between reported and actual diffs.
- **T-04** Event replay, partial writes, snapshot corruption, duplicate launches, and abnormal termination.
- **T-05** Success, failure, timeout, cancellation, and replanning using a fake runtime.
- **T-06** Worktree creation and deletion, workspace setup, a failing baseline blocking the Run before any agent launch, preservation of uncommitted changes, detection of unexpected diffs, scope violations, changes made by read-only roles, rejection of path traversal, invalid artifacts, and corrupt events. OS-level isolation testing is outside the MVP scope.
- **T-07** HITL: Single and multiple selection, automatic addition of Other and preservation of free text, rejection of empty input, unknown IDs, duplicate answers, and invalidated questions; partial answers, EOF, suspension and resumption, follow-up questions, resume-target checks, prohibition of implementation before required answers, and agent termination while awaiting input.
- **T-08** Runtime contract: rejection of adapter-owned arguments in `args`, a prompt that is not absorbed by multi-value options, a session ID assigned before launch and recorded with the launch intent, a launch receipt stored per Attempt, an Attempt failing when the receipt reports a different working directory or session ID, refused calls recorded without failing an Attempt that succeeded, a per-Turn cap ending the Attempt as `Failed` without stopping the Run, cost aggregated per session from cumulative values, an explicitly built child environment, staged cancellation, and output from a cancelled Attempt not being accepted.
- **T-09** Verification integrity: rejection of an evaluation that omits a criterion or whose verdict contradicts its criteria, rejection of a criterion without a verification means at plan validation, changes to protected paths without a matching step treated as scope violations, rejection of a first-revision Standard plan with more than one Phase, and acceptance of repair Phases in later revisions of a Standard plan.
- **T-10** Host capabilities: Planner Attempts resuming one session, with the worktree updated first and the role-contract baseline taken after the update; check commands present in the Implementer's input; baseline byproducts excluded from change sets; under `scopeEnforcement: host`, rules generated from the Phase, permission options in `args` rejected, a refusal by a generated rule not classified as `MissingEnvironment`, and a `needs_replan` report following the scope-amendment path; the tools that start other agents removed for a role that may not delegate, an Attempt failing when the launch receipt still lists one of them, subagent use recorded where the host reports it, and `subagents: readOnly` rejected for the Implementer and the Coordinator.
- **T-11** Integration tests using actual CLI adapters (optional execution).
- **T-12** Fault injection: Abnormal termination immediately after synchronizing AttemptScheduled, immediately after process launch, immediately after implementation completes, immediately after artifact finalization, and after event synchronization but before snapshot update. Confirm existing diffs are preserved and uncertain external operations are not automatically rerun.
- **T-13** Replay: Confirm no side effects such as LLM or Git operations, identical state from identical event sequences, and detection of corruption, missing records, and stale references.
- **T-14** Manifest: Detect configuration and role-definition changes, incompatible versions, and Runtime updates. Prevent unauthorized application to older Runs.
- **T-15** Retry / timeout: Error-specific limits, separation of waiting and active processing time, counter persistence across resumption, cancellation and child-process reaping, and prevention of erroneous termination during silent execution.
- **T-16** Context: Reconstruction from artifacts when a session is unavailable, isolation of Implementer conversation history from Evaluators, and explicit termination when required input exceeds size limits.
- **T-17** HITL freshness: Detect cancelled questions, revision mismatches, stale approvals, and worktree changes while awaiting answers.
- **T-18** MVP parallelism: Use test processes with synchronization barriers to confirm at least two concurrent executions. Verify sequential behavior with `maxConcurrency=1` (one Phase in flight, every integration a fast-forward), concurrency-limit enforcement, prohibition of premature dependent-phase launch, immediate dispatch after dependency acceptance, rejection of dependency cycles, and prevention of duplicate launches for the same Phase/Session.
- **T-19** Parallel integration: Confirm isolated worktrees, different completion orders, serialization of overlapping change scopes and shared resources, change-scope locks held until the earlier Phase is accepted or has ended, non-destructive stopping on Git conflicts, invalidation and regeneration of evidence after integration, reuse of candidate evidence only when the integrated tree is identical, an integration ref that never moves backward, and preservation of user branches.
- **T-20** Parallel recovery: Preserve partial successes on individual failures; stop new dispatches and reap processes during HITL, replanning, and cancellation; reject late results from older revisions; reconcile crashes immediately before and after integration ref updates; and detect state-update data races with `go test -race`.

### Comparative evaluations

Compare the following variants over multiple trials using the same task set, models, verification conditions, initial code, and comparable budgets.

| Variant | Description |
| --- | --- |
| Baseline A | Single agent + mandatory checks |
| Baseline B | Fixed-effort Planner + Implementer |
| Variant C | Adaptive-effort Planner + Implementer |
| Variant D | Adaptive effort + independent Evaluator |
| Variant E | Variant D + session reuse / parallel scheduling |

Evaluation metrics include independent acceptance-test pass rate, regressions, unnecessary changes, execution time, measurable tokens and costs, retry count, and plan revision count. Do not use model self-evaluation alone as a success metric. When comparing with fixed effort, test whether quality improves at a comparable budget or cost decreases at comparable quality. Run Baseline B at each permitted effort level, so that adaptive effort is compared with the best fixed level and not with an arbitrary one. Baseline B and Variant C use `independentReview: none`. Until the Direct strategy exists, run Baseline A outside Bellona with the same checks. Report token use and cost as a multiple of Baseline A.

Calibrate the Evaluator separately: measure its miss rate on diffs with seeded defects and its false-rejection rate on correct diffs.

Improvements from adaptive effort allocation and multi-agent execution are hypotheses; their effects in Bellona have not yet been validated.

## 20. References and design influences

- [OpenAI Symphony](https://github.com/openai/symphony) — Programmatic execution control, workspace management, retries, and state management.
- [OpenAI Harness Engineering](https://openai.com/index/harness-engineering/) — Mechanical constraints and repository-based knowledge management.
- [Anthropic: Harness design for long-running application development](https://www.anthropic.com/research/harness-design-long-running-apps) — Separation of planning, implementation, and evaluation, and revisiting configurations as model capabilities change.
- [Agentless](https://arxiv.org/abs/2407.01489) — Software repair through fixed stages.
- [shutx-net/skills — implementing-in-phases](https://github.com/shutx-net/skills/tree/main/skills/implementing-in-phases) — The phased implementation skill that inspired Bellona.

### Workflow engine references

- [Temporal — Activity Definition](https://docs.temporal.io/activity-definition) / [Durable Execution](https://docs.temporal.io/durable-execution) — History-based recovery and risks of repeating external side effects.
- [LangGraph — Persistence](https://docs.langchain.com/oss/python/langgraph/persistence) / [Interrupts](https://docs.langchain.com/oss/python/langgraph/interrupts) — Checkpoints, preservation of partial successes, and HITL.
- [AWS Step Functions — Error handling](https://docs.aws.amazon.com/step-functions/latest/dg/concepts-error-handling.html) / [Redrive](https://docs.aws.amazon.com/step-functions/latest/dg/redrive-executions.html) — Error classification, retries, and resuming from failed steps.
- [Azure Durable Functions — Orchestrator code constraints](https://learn.microsoft.com/en-us/azure/azure-functions/durable/durable-functions-code-constraints) — Deterministic replay and precautions when changing active workflows.
- [Argo Workflows — Synchronization](https://argo-workflows.readthedocs.io/en/latest/synchronization/) — DAGs and shared-resource exclusion.
- [OpenAI Symphony — SPEC.md](https://github.com/openai/symphony/blob/main/SPEC.md) — External process supervision, workspaces, and reconciliation.
- [Dagu — Agent internals](https://docs.dagu.sh/writing-workflows/agent-internals) — File-based execution state, resumption after waiting for input, and execution limits.

These specifications inform the design; they do not imply that Bellona has equivalent fault tolerance, performance, or distributed execution capabilities. No empirical comparison has been conducted.

## 21. Open design decisions

The following decisions should be finalized when implementation begins. The host capability items that the AgentRuntime contract and the configuration schema depended on were settled by the M0 capability probe and the decisions of M1a, which froze the contract; the host items that remain do not change it. The decisions of M1b settled where the configuration files live and how a project becomes trusted (§14), the naming and retention of the internal refs (§10.2, §13), the source of a hand-written plan (§14), and the timeout, environment, and final set of the verification commands (§9, §10.2). The other items do not require a change to the initial architecture.

- Formal typed fields of the artifacts that later milestones introduce, such as plans, reviews, decisions, and questions, and the scope of any JSON Schema descriptors. M0 fixed the contracts of events, the snapshot, the manifest, and the configuration, and M1a extended them and added the Attempt binding and the Turn record. M1b fixed plan schema version 1 as a provisional subset that M2 completes (§8), added the check evidence, the scope report, and the inputs of the Planner and the Implementer (§9, §10.2, §12.3), and extended the binding, the events, the snapshot, and the manifest.
- Exact CLI operations for preserving and deleting worktrees. M1b has none: Bellona deletes no worktree, and the user removes one with `git worktree remove` (§13).
- The capabilities of Codex. It has not been probed as Claude Code was (§11.3).
- Migration procedures. The compatibility rule is fixed (§12.4), and no migration exists yet.
- Whether the hooks of installed plugins that are not managed still run under `--safe-mode`, which implements `hostCustomization: isolated` for Claude Code (§11.3).
- Formal error codes, and confirmation of the provisional defaults and limits set in M0 and M1a: strategy `phased`, `maxConcurrency` 2, `maxPhaseRetries` 3, `maxReplans` 2, `timeout` 2 hours, `turnTimeout` 1 hour, `startupTimeout` 2 minutes, no `phaseTimeout`, `cancelGracePeriod` 10 seconds, plan approval required, `independentReview: final`, a clean repository required, and no per-Turn step or cost cap; at most 64 KiB per event, 1 KiB per text value in an event, 16 MiB per artifact, 64 MiB for the snapshot, 16 MiB per record of a host's output, and 64 MiB per Turn log file. M1b adds no default: it bounds each setup and check command by `turnTimeout` and caps each command log like a Turn log.
- Formal configuration contracts for shared-resource IDs.
- Whether a persistent trust store, bound to the content of a project's configuration file, should replace the trust given per invocation (§14).
- Authentication and licensing terms of each host when Bellona is distributed (§11.3). As the project's current working assumption, Bellona uses a subscription login and does not consider API-key authentication.
- Whether to wait for a short reset time after a rate-limit rejection instead of suspending the Run, once the host is known to report the reset time reliably.
- Whether failure-driven replanning should resume the Planner session or start a new one. A resumed session keeps its investigation but may hold on to a defective plan.
- How the Direct strategy leaves out planning: by a transition or by a task contract that the engine generates. Decide when M7 starts.

## 22. Architectural commitments

1. Implement the Bellona core in Go.
2. Exclude external databases and SQLite from the initial configuration.
3. The Workflow Engine is the sole authority for state transitions and acceptance.
4. Separate model configuration from effort selection; the LLM dynamically proposes effort.
5. Treat Planner, Implementer, and Evaluator as distinct roles with different responsibilities and logical operation contracts.
6. Separate Phase from Agent Session.
7. Prioritize structured artifacts, independent verification, and reconstructible history.
8. Provide bounded parallel DAG execution from the MVP; sequential execution is a special case with a concurrency limit of one. Preserve independent worktrees, serialized integration, and mandatory verification.
9. Separate workspaces through Git worktrees; exclude a Bellona-managed sandbox and sandbox configuration management from the initial architecture.
10. Prefer the Go standard library and target zero third-party Go module dependencies in the MVP. Use JSON configuration and typed Go code for artifact validation.
11. Make HITL a first-class feature and automatically append Other to choice-based design questions. Do not proceed with dependent work while mandatory questions remain unanswered; interpret and revalidate answers through the appropriate role.

12. Separate external operation execution from history replay and reconcile Attempts with uncertain outcomes. Do not guarantee exactly-once execution.
13. Freeze Run definitions and execution policies, change execution limits only through journaled user amendments, and bind artifacts and evidence using immutable references.
14. Delegate conversation context to existing harnesses and retain workflow context in Bellona.
15. Treat Process, Session, Turn, Phase, and Run as distinct concepts; use independent CLI processes in the MVP.
16. Do not require a persistent daemon. Separate the core from its entry points.

## 23. Design review against established workflow engines

| Reference engine | Relevant pattern | Bellona adoption / boundary |
| --- | --- | --- |
| Temporal | Event history, external-operation retries and timeouts | File-based events, pure reducer, and Attempt reconciliation. Distributed workers, a service, and general-purpose code replay are unnecessary. |
| LangGraph | Checkpoints, interrupts, preservation of partial successes | Committed Phase/Attempt states, HITL, and role-specific input contracts. No custom LLM conversation store. |
| AWS Step Functions | Retry/Catch, Redrive, payload limits | Error classification and limits, preservation of completed phases, and artifact references. Defer a general-purpose state-machine DSL. |
| Azure Durable Functions | Persisted history, determinism, version compatibility | Side-effect-free reducer, Run manifest, and rejection of incompatible resumption. |
| Argo Workflows | DAGs, mutexes/semaphores, artifact management | Adopt parallel DAG scheduling, basic resource locks, and serialized integration in the MVP. Advanced resource management comes later. No Kubernetes dependency. |
| OpenAI Symphony | Programmatic supervision, workspaces, reconciliation | Independent CLI sessions, Git worktrees, and Attempt recovery. Issue monitoring and persistent operation are optional. |
| Dagu | Local workflows, file persistence, HITL | JSON/JSONL, exit and resume while waiting for input, frozen definitions, and execution limits. |

### Implementation priority

| Priority | Required design elements |
| --- | --- |
| P0 — MVP | Event store/reducer, Attempt management and Run locking, Run manifest, artifact references and hashes, independent CLI launch and termination, error classification and limits, reconciliation, HITL, fixed role-specific context, basic verification and execution-time management, per-Turn caps and usage recording, parallel DAG scheduler, concurrency limits, basic resource locks, Phase worktrees, serialized integration and post-integration verification, and preservation of partial successes. |
| P1 — Hardening | Advanced context builder, advanced budget allocation and cross-Run usage aggregation, detailed event and log inspection, heartbeat/idle detection, and additional compatibility and recovery tests. |
| P2 — Scheduling optimization | Dynamic concurrency, cross-Run and advanced resource locks, scope-limited HITL, and snapshot optimization when needed. |
| P3 — Extensibility | Optional daemon, MCP, external API, and declarative format when multiple workflows are needed. |

P0 hashes are a basic requirement for artifact-reference and recovery integrity. Do not introduce complex CAS or tamper-prevention mechanisms. Limit each item to what can be implemented within a single Go binary; do not introduce SQLite, a custom sandbox, or third-party Go frameworks.

## Appendix A. Requirements index

This index gives each requirement of the body an identifier, the milestone in which it first has to hold, a strength, and the deterministic tests of §19 that name it. It adds no rules (see Conventions). Identifiers are stable: do not renumber them when rows are added or removed.

This appendix is generated by `docs/tools/gen_index.py`. To change it, edit the rows in that script and run it; do not edit the tables by hand.

- **Milestone**: the milestones of §18, where M1 is divided into M1a and M1b. M0 to M4 form the MVP and correspond to P0 in §23. `Post-MVP` marks hardening items that §23 lists as P1 and optional features that have no milestone. M6 corresponds to P2, and M7 to P3.
- **Strength**: MUST, SHOULD, or MAY as defined in Conventions.
- **Tests**: the items of §19 that name the behaviour. A dash means that no deterministic test in §19 names it yet. T-11, the tests with real CLI adapters, is not counted as coverage.
- A requirement that begins with "If … enabled" applies only when that optional feature is offered.

### Requirements by milestone

| Milestone | Requirements |
| --- | --- |
| M0 | R-FSM-01, R-FSM-02, R-FSM-03, R-ART-01, R-SCH-07, R-RUN-18, R-PER-01, R-PER-02, R-PER-03, R-PER-04, R-PER-05, R-PER-06, R-PER-07, R-PER-10, R-MAN-01, R-MAN-02, R-WS-06, R-CFG-01, R-CLI-04, R-TECH-01, R-TECH-02, R-TECH-03 |
| M1a | R-FSM-06, R-RUN-01, R-RUN-02, R-RUN-03, R-RUN-04, R-RUN-05, R-RUN-06, R-RUN-07, R-RUN-09, R-RUN-10, R-RUN-15, R-RUN-17, R-RUN-20, R-PROC-01, R-PROC-02, R-PROC-03, R-PROC-04, R-PROC-05, R-PER-08, R-PER-09, R-REC-01, R-REC-05, R-CTX-01, R-MAN-03, R-MAN-04, R-WS-05, R-WS-08, R-CFG-03, R-ERR-05, R-BUD-01, R-BUD-02, R-BUD-03, R-CLI-05, R-CLI-06 |
| M1b | R-ROLE-02, R-FSM-04, R-FSM-05, R-FSM-18, R-ART-02, R-ART-06, R-ART-07, R-VER-01, R-VER-02, R-VER-03, R-VER-04, R-VER-07, R-SCH-03, R-SCH-06, R-INT-01, R-INT-02, R-INT-03, R-INT-04, R-INT-06, R-INT-09, R-INT-10, R-INT-12, R-RUN-12, R-CTX-02, R-WS-01, R-WS-02, R-WS-03, R-WS-07, R-WS-09, R-WS-10, R-CFG-02, R-ERR-06, R-CLI-01, R-CLI-08 |
| M2 | R-ROLE-01, R-FSM-07, R-FSM-08, R-FSM-19, R-HITL-01, R-HITL-02, R-HITL-03, R-HITL-04, R-HITL-05, R-HITL-06, R-HITL-07, R-HITL-08, R-HITL-09, R-HITL-10, R-HITL-11, R-HITL-12, R-HITL-13, R-HITL-14, R-HITL-15, R-EFF-01, R-EFF-02, R-EFF-03, R-EFF-04, R-ART-03, R-ART-04, R-ART-05, R-ART-10, R-VER-05, R-VER-06, R-SCH-01, R-RUN-08, R-RUN-11, R-RUN-14, R-CTX-04, R-WS-04, R-CLI-02 |
| M3 | R-ROLE-03, R-FSM-09, R-FSM-10, R-FSM-11, R-FSM-12, R-FSM-13, R-FSM-14, R-FSM-15, R-FSM-16, R-EFF-05, R-ART-08, R-ART-09, R-VER-08, R-VER-09, R-SCH-02, R-SCH-10, R-INT-05, R-RUN-13, R-PROC-06, R-REC-02, R-REC-03, R-REC-04, R-CTX-03, R-ERR-01, R-ERR-02, R-ERR-04, R-ERR-07, R-CLI-03 |
| M4 | R-FSM-17, R-SCH-04, R-SCH-05, R-SCH-08, R-SCH-09, R-SCH-11, R-RES-01, R-RES-02, R-RES-03, R-RES-04, R-INT-07, R-INT-08, R-INT-11, R-ERR-03, R-TECH-04 |
| M5 | R-RUN-19 |
| M6 | R-SCH-12 |
| M7 | R-SCH-13 |
| Post-MVP | R-RUN-16, R-PROC-07, R-CFG-04, R-CLI-07 |

### Roles

| ID | Requirement | Section | Milestone | Strength | Tests |
| --- | --- | --- | --- | --- | --- |
| R-ROLE-01 | Launch the Coordinator only when reasoning is needed; it is not a continuously running parent agent. | §4 | M2 | MUST | — |
| R-ROLE-02 | Let agents report completion, but grant acceptance only in the engine, after it has verified the required evidence. | §4 | M1b | MUST | — |
| R-ROLE-03 | Have the Evaluator exercise the software, for example by running it or its tests, and not only read the diff. | §4 | M3 | SHOULD | — |

### State model and gates

| ID | Requirement | Section | Milestone | Strength | Tests |
| --- | --- | --- | --- | --- | --- |
| R-FSM-01 | Track the state of the Run, of each Phase, and of each Attempt separately. | §6 | M0 | MUST | T-01 |
| R-FSM-02 | Reject every transition that the Run, Phase, and Attempt tables do not list. | §6 | M0 | MUST | T-01 |
| R-FSM-03 | Let only the Workflow Engine perform state transitions and artifact acceptance (invariant 9). | §6 | M0 | MUST | — |
| R-FSM-04 | Do not start implementation before an accepted plan exists (invariant 1). | §6 | M1b | MUST | — |
| R-FSM-05 | Complete a Run only after every Phase is accepted and final verification succeeds (invariant 7). | §6 | M1b | MUST | — |
| R-FSM-06 | Stop when a retry, replan, time, or other permitted limit is exceeded (invariant 8). | §6 | M1a | MUST | T-01, T-15 |
| R-FSM-07 | Record the state to resume when a Run is suspended, and keep no agent process running while it is suspended. | §6 | M2 | MUST | T-02, T-07 |
| R-FSM-08 | Offer approve, request changes, and reject for plan approval; a change request does not consume the replan counter. | §6 | M2 | MUST | T-02 |
| R-FSM-09 | Return to planning after a final verification or final evaluation failure, with repair Phases in a new Plan Revision. | §6 | M3 | MUST | T-02 |
| R-FSM-10 | Keep a Phase at its retry limit waiting in `Recovering`, and block the Run only when no Phase can make progress and replanning is not authorized. | §6 | M3 | MUST | — |
| R-FSM-11 | On replanning or cancellation, stop new dispatches and terminate and reconcile active Attempts before committing the change (invariant 16). | §6 | M3 | MUST | T-20 |
| R-FSM-12 | Never rewind the integration ref when replanning; plan the new revision against the current integration commit. | §6 | M3 | MUST | T-19 |
| R-FSM-13 | Carry acceptance over to a new revision only when the Phase ID, its definition digest, and the digests of its transitive dependencies are unchanged; other accepted Phases become `Superseded`. | §6 | M3 | MUST | T-02 |
| R-FSM-14 | Treat `Blocked` as resumable, and preserve accepted Phases, their evidence, and the integration ref. | §6.3 | M3 | MUST | T-02 |
| R-FSM-15 | Accept a policy amendment only from the user through the CLI and only for execution limits, and record it as a `PolicyAmended` event without rewriting the frozen files. | §6.3 | M3 | MUST | T-02 |
| R-FSM-16 | Do not equate an uncertain external outcome with failure, and do not repeat the work before reconciliation is complete (invariant 11). | §6 | M3 | MUST | T-12 |
| R-FSM-17 | Start a Phase only after all its dependencies are accepted and integrated (invariants 2 and 15). | §6 | M4 | MUST | T-01, T-18 |
| R-FSM-18 | Prohibit concurrent Attempts for the same Phase or session, and manage slots and state changes in a single control loop (invariant 14). | §6 | M1b | MUST | T-18 |
| R-FSM-19 | Require the user's approval of a valid plan by default, and let `execution.requirePlanApproval` turn it off. | §14 | M2 | MUST | — |

### Human in the loop

| ID | Requirement | Section | Milestone | Strength | Tests |
| --- | --- | --- | --- | --- | --- |
| R-HITL-01 | Accept a question from any role only as the common `needs_user_input` output, and never treat a question request as successful implementation. | §8 | M2 | MUST | — |
| R-HITL-02 | Assign each request an ID that is unique within the Run, and bind it to the originating role, Attempt, session, plan revision, and resume target. | §8 | M2 | MUST | T-07 |
| R-HITL-03 | When a question is accepted, stop new dispatches across the Run, let running Attempts finish, and commit `WaitingForUser` only after every execution process is reaped. | §6.1 | M2 | MUST | T-07, T-20 |
| R-HITL-04 | In non-interactive mode, persist the questions, reap all processes, and exit with a dedicated exit code so that answers and resumption can follow later. | §6.1 | M2 | MUST | T-07 |
| R-HITL-05 | Do not charge waiting for input to failure, retry, or replan counts, and measure waiting time separately from active time. | §6.1 | M2 | MUST | T-15 |
| R-HITL-06 | Resume the originating session as the next Turn of the same Attempt; if the session cannot be restored, mark the Attempt `Abandoned` and continue in a new Attempt with the handoff context, or stop as `Blocked` when a handoff input is missing. | §6.1 | M2 | MUST | T-07, T-16 |
| R-HITL-07 | Have the Planner interpret answers into the plan; never pass an answer to the Implementer in a way that bypasses plan validation. | §6.1 | M2 | MUST | — |
| R-HITL-08 | Do not start work that depends on an unanswered mandatory question, never fill in answers automatically, and never treat a recommendation as an answer (invariant 10). | §6, §6.1 | M2 | MUST | T-07 |
| R-HITL-09 | Append Other to every choice question at presentation time, reject an agent option with the reserved ID `other`, and store free text verbatim. | §8 | M2 | MUST | T-07 |
| R-HITL-10 | Validate answers against the contract of the question type, and reject input for answered, invalidated, or other-Run questions. | §8 | M2 | MUST | T-07 |
| R-HITL-11 | Bind an approval to the hash of the plan or artifact, and never reuse it for a modified version. | §6.2 | M2 | MUST | T-17 |
| R-HITL-12 | On resume, check whether the worktree or the plan assumptions changed; do not rebase a Run automatically, and require reassessment when the change affects execution. | §6.2 | M2 | MUST | T-17 |
| R-HITL-13 | Record cancellation and invalidation of questions as events, and never overwrite an existing answer with different content. | §6.2 | M2 | MUST | T-07, T-17 |
| R-HITL-14 | Pass free text to the next agent as user requirements; never execute it as shell arguments or let it change engine constraints. | §8 | M2 | MUST | — |
| R-HITL-15 | Have the Planner ask the user only when user intent needs clarification, not for matters it can investigate or decide itself. | §6.1 | M2 | MUST | — |

### Effort

| ID | Requirement | Section | Milestone | Strength | Tests |
| --- | --- | --- | --- | --- | --- |
| R-EFF-01 | Select the model and the effort separately, and do not require the user to specify effort for every Run. | §7 | M2 | MUST | — |
| R-EFF-02 | Offer the LLM only effort values that the adapter supports and the policy permits. | §7 | M2 | MUST | — |
| R-EFF-03 | Record the requested value, the value passed to the adapter, and the value confirmed by the host separately, for the effort and for the model; record an unreported value as unknown. | §7 | M2 | MUST | — |
| R-EFF-04 | When the host cannot set the effort, or cannot change it on resume, do not claim that it was applied; follow an explicit fallback policy. | §7 | M2 | MUST | — |
| R-EFF-05 | Take the Evaluator's effort from the Planner's proposal in the plan; do not launch the Coordinator to start an Evaluator. | §7 | M3 | MUST | — |

### Artifact contracts

| ID | Requirement | Section | Milestone | Strength | Tests |
| --- | --- | --- | --- | --- | --- |
| R-ART-01 | Validate artifacts with typed structures, and reject unknown fields, trailing values, missing required fields, nulls, invalid values, and duplicate keys. | §8 | M0 | MUST | T-03 |
| R-ART-02 | Keep engine-assigned identifiers out of agent output; write an Attempt binding with the launch intent, and accept an output only when its binding matches the current Plan Revision and Attempt (invariant 4). | §8 | M1b | MUST | T-03 |
| R-ART-03 | Validate plans for unique IDs, existing references, acyclic dependencies, acceptance criteria, permitted effort values, verification references, and repository-relative scopes. | §8 | M2 | MUST | T-01 |
| R-ART-04 | Require every acceptance criterion to name its verification means in `verifiedBy`, and reject a criterion that has none or names an unavailable one. | §8 | M2 | MUST | T-09 |
| R-ART-05 | Require every step file to lie within the change scope, and let only the engine assign the Plan Revision number. | §8 | M2 | MUST | — |
| R-ART-06 | Match change scopes with the Bellona pattern grammar, and reject absolute paths, `..` segments, and negation. | §8 | M1b | MUST | T-06 |
| R-ART-07 | Treat `implemented` as a report only, and compare the reported changed files with the actual diff. | §8 | M1b | MUST | T-03 |
| R-ART-08 | Reject an evaluation that omits an acceptance criterion or whose verdict disagrees with its criteria and findings. | §8 | M3 | MUST | T-09 |
| R-ART-09 | Bind each review to the Implementer Attempt, the candidate commit, and the tree, so that it cannot be reused for another version. | §8 | M3 | MUST | T-03 |
| R-ART-10 | Treat a Coordinator decision as a proposal, and execute it only after validating state, target Phase, permissions, budget, and capabilities. | §8 | M2 | MUST | — |

### Verification

| ID | Requirement | Section | Milestone | Strength | Tests |
| --- | --- | --- | --- | --- | --- |
| R-VER-01 | Verify independently of the agent's report, and never grant acceptance when a mandatory check failed, did not run, or is stale (invariant 5). | §9 | M1b | MUST | — |
| R-VER-02 | Run only named checks that are resolved from trusted definitions; never execute a shell string that an LLM generated. | §9 | M1b | MUST | — |
| R-VER-03 | Record in the evidence the command identifier, exit code, timeout, log references, and target identifiers. | §9 | M1b | MUST | — |
| R-VER-04 | Run the required checks on the base commit at Run start, and block the Run before any agent launch when this baseline fails. | §9 | M1b | MUST | T-06 |
| R-VER-05 | Record the files that the checks create in the baseline run, and treat them as ignored for the rest of the Run. | §9 | M2 | MUST | T-10 |
| R-VER-06 | Give the Implementer the commands of its Phase's checks; do not use its own runs as evidence, and do not treat a refused self-check as a failure. | §9 | M2 | MUST | T-10 |
| R-VER-07 | Treat a change to, or the deletion of, an existing protected file as a scope violation unless a step of the Phase names the file with that action. | §9 | M1b | MUST | T-09 |
| R-VER-08 | When review is mandatory, require an accepted verdict from an independent Evaluator before acceptance (invariant 6). | §6 | M3 | MUST | — |
| R-VER-09 | Set the evaluation frequency with `independentReview` (`none`, `final`, `phase`), and keep mechanical and final verification under `none`. | §10 | M3 | MUST | — |

### Strategies and scheduling

| ID | Requirement | Section | Milestone | Strength | Tests |
| --- | --- | --- | --- | --- | --- |
| R-SCH-01 | Implement Standard and Phased as presets of the one workflow, and enforce the single Phase of Standard for the first Plan Revision only. | §10 | M2 | MUST | T-09 |
| R-SCH-02 | Implement Strict as Phased with `phase` as a review minimum that configuration cannot lower. | §10 | M3 | MUST | — |
| R-SCH-03 | Bound the concurrently running agent processes of every role by `maxConcurrency`, and launch at least two agents concurrently when it allows. | §10 | M1b | MUST | T-18 |
| R-SCH-04 | With `maxConcurrency` of one, keep at most one Phase in flight. | §10 | M4 | MUST | T-18 |
| R-SCH-05 | Derive the Ready set from the accepted plan, break ties by plan order and Phase ID, and dispatch a Phase as soon as its dependencies are accepted. | §10 | M4 | MUST | T-18 |
| R-SCH-06 | Reserve a slot when the launch intent is persisted and release it after the process is reaped; a worker that holds a slot never waits for another. | §10 | M1b | MUST | T-18 |
| R-SCH-07 | Have workers return results through channels only, and let a single control loop validate results and commit events. | §10 | M0 | MUST | T-20 |
| R-SCH-08 | Keep the successes of independent Phases when one Phase fails, do not start its dependents, and do not repeat preserved work while its assumptions hold. | §10 | M4 | MUST | T-20 |
| R-SCH-09 | Stop new dispatches on Run-wide events: replanning, an uncertain outcome, budget exhaustion, a rate-limit rejection, or a question to the user. | §10 | M4 | MUST | T-20 |
| R-SCH-10 | Accept a new revision only after active Attempts have finished or been cancelled and reconciled, and reject late results from older revisions. | §10 | M3 | MUST | T-20 |
| R-SCH-11 | Fall back to serial execution when parallel safety cannot be established. | §10 | M4 | MUST | T-19 |
| R-SCH-12 | Optimize session reuse, dynamic concurrency, and advanced resource locks from measurements, while preserving the mandatory gates. | §18 | M6 | MUST | — |
| R-SCH-13 | Add the Direct strategy and strategy selection by the Coordinator. | §10 | M7 | MUST | — |

### Resource coordination

| ID | Requirement | Section | Milestone | Strength | Tests |
| --- | --- | --- | --- | --- | --- |
| R-RES-01 | Check declared resource IDs against trusted configuration, acquire all needed locks together in a fixed order, and dispatch only when they are held. | §10.1 | M4 | MUST | T-19 |
| R-RES-02 | Hold shared-resource locks until the agent and its verification processes have stopped. | §10.1 | M4 | MUST | T-19 |
| R-RES-03 | Hold change-scope locks from a Phase's first dispatch until it is `Accepted`, `Failed`, or `Superseded`. | §10.1 | M4 | MUST | T-19 |
| R-RES-04 | Derive lock ownership from Phase state so that replay reconstructs it. | §10.1 | M4 | MUST | — |

### Workspace integration

| ID | Requirement | Section | Milestone | Strength | Tests |
| --- | --- | --- | --- | --- | --- |
| R-INT-01 | Freeze the base commit at Run start, use a dedicated integration ref and workspace, and never apply changes to the user's branch or working tree automatically. | §10.2 | M1b | MUST | T-06, T-19 |
| R-INT-02 | Create a dedicated worktree for each Phase from the current accepted integration commit, and never let two Implementers write to one worktree. | §10.2 | M1b | MUST | T-19 |
| R-INT-03 | Determine the change set, check it against the change scope before staging, and snapshot it as a candidate commit before any check runs. | §10.2 | M1b | MUST | T-06 |
| R-INT-04 | Create internal commits only on Bellona-managed refs, without running repository hooks and without requiring signing. | §10.2 | M1b | MUST | — |
| R-INT-05 | Reset the Phase worktree to the candidate commit before a repair Attempt continues in it. | §10.2 | M3 | MUST | — |
| R-INT-06 | Integrate a candidate by fast-forward when the integration ref still points at its base commit. | §10.2 | M1b | MUST | T-18 |
| R-INT-07 | Integrate one candidate at a time, and use a merge commit when the ref has moved; never resolve conflicts automatically. | §10.2 | M4 | MUST | T-19 |
| R-INT-08 | Run the mandatory checks on the integration candidate, reuse candidate evidence only for an identical tree, and do not advance the ref when verification fails. | §10.2 | M4 | MUST | T-19 |
| R-INT-09 | Record the integration intent, update the ref by comparison with the expected old commit, persist the observed result, and commit `PhaseAccepted` only afterwards. | §10.2 | M1b | MUST | T-20 |
| R-INT-10 | Move the integration ref only forward within a Run (invariant 15). | §10.2 | M1b | MUST | T-19 |
| R-INT-11 | After a conflict or a post-integration failure, start the repair Attempt in a new worktree at the current integration commit, with the preserved candidate as a reference. | §10.2 | M4 | MUST | — |
| R-INT-12 | When a Run is `Completed`, report the final integration commit and the Bellona-managed ref that points at it. | §10.2 | M1b | MUST | — |

### Agent runtime

| ID | Requirement | Section | Milestone | Strength | Tests |
| --- | --- | --- | --- | --- | --- |
| R-RUN-01 | Keep host-specific argument names and event formats out of the core. | §11 | M1a | MUST | — |
| R-RUN-02 | Take the agent's final message as its output; agents write no artifact files, and only the engine writes stored artifacts. | §11 | M1a | MUST | — |
| R-RUN-03 | Derive the outcome of an execution from the host's result, never from the exit code alone (invariant 3). | §11 | M1a | MUST | — |
| R-RUN-04 | Treat every capability beyond the basic result as optional, and fail configuration validation at Run start when a role setting requires an absent capability. | §11 | M1a | MUST | — |
| R-RUN-05 | Store the launch receipt with the Attempt, and fail the Attempt when the receipt contradicts a value that the adapter set. | §11 | M1a | MUST | T-08 |
| R-RUN-06 | Record refused calls, and use them to classify a failure only when the Attempt produced no acceptable output. | §11 | M1a | MUST | T-08 |
| R-RUN-07 | Build the environment of the agent process explicitly, and record variable names but never values. | §11 | M1a | MUST | T-08 |
| R-RUN-08 | Keep the role definition identical across the Attempts of a role, and put variable content in the user message. | §11 | M2 | SHOULD | — |
| R-RUN-09 | Reject `args` that contain an adapter-owned argument, and pass the prompt separately from `args`. | §14 | M1a | MUST | T-08 |
| R-RUN-10 | Assign the session ID before launch where the host supports it, and record it with the launch intent. | §12.1 | M1a | MUST | T-08 |
| R-RUN-11 | Resume only by explicit session ID, and pass the instructions of a resumed Turn in the user message. | §11.1 | M2 | MUST | — |
| R-RUN-12 | Bind a session to one role and one worktree, never run two Attempts in one session at once, and never let an Evaluator reuse an Implementer session. | §5 | M1b | MUST | T-18 |
| R-RUN-13 | Start every Evaluator Attempt in a new session. | §11.1 | M3 | MUST | — |
| R-RUN-14 | Resume the Planner session for later Planner Attempts, after updating its worktree to the current integration commit and taking the comparison baseline. | §5 | M2 | MUST | T-10 |
| R-RUN-15 | Remove the host's tools that start other agents from every role that may not delegate, where the host allows it, check the launch receipt for them, and record subagent use where the host reports it. | §11.1 | M1a | MUST | T-10 |
| R-RUN-16 | If read-only subagents are enabled for the Planner or the Evaluator, treat them as part of the Attempt, and reject the setting for the Implementer and the Coordinator. | §11.1 | Post-MVP | MUST | T-10 |
| R-RUN-17 | Launch each role as an independent CLI process, with a new process for every Turn in the MVP. | §11.1 | M1a | MUST | — |
| R-RUN-18 | Probe the capabilities of Claude Code and answer the open questions that the contract depends on before the AgentRuntime contract is frozen; probe a further host when its adapter is added. | §18 | M0 | MUST | — |
| R-RUN-19 | Run the same workflow with a second host adapter, and report host-specific limitations. | §18 | M5 | MUST | — |
| R-RUN-20 | Record cache usage for every Attempt. | §11 | M1a | MUST | — |

### Process supervision

| ID | Requirement | Section | Milestone | Strength | Tests |
| --- | --- | --- | --- | --- | --- |
| R-PROC-01 | Launch agents in dedicated process groups, reap them with `Wait`, and consume stdout and stderr concurrently. | §11.2 | M1a | MUST | T-15 |
| R-PROC-02 | Enforce the startup, Turn, Phase, and Run timeouts and the cancellation grace period. | §11.2 | M1a | MUST | T-05, T-15 |
| R-PROC-03 | Measure active time as wall-clock time with at least one supervised process running, without adding parallel processes together. | §11.2 | M1a | MUST | — |
| R-PROC-04 | Cancel in stages: a graceful interrupt, termination of the process group, and forced termination after the grace period; apply the same stages when a Turn times out. | §11.2 | M1a | MUST | T-08, T-15 |
| R-PROC-05 | End a cancelled or timed-out Attempt as `Cancelled` or `TimedOut`, and do not accept output produced during the graceful interrupt. | §11.2 | M1a | MUST | T-08 |
| R-PROC-06 | Never identify a surviving process by PID alone, and do not terminate a process whose identity is uncertain. | §11.2 | M3 | MUST | — |
| R-PROC-07 | Detect idle agents from gaps in events, without treating silence during inference as a failure. | §11.2 | Post-MVP | MUST | T-15 |

### Persistence

| ID | Requirement | Section | Milestone | Strength | Tests |
| --- | --- | --- | --- | --- | --- |
| R-PER-01 | Keep per-Run files under the XDG state directory, and introduce no external database. | §12 | M0 | MUST | — |
| R-PER-02 | Treat the append-only `events.jsonl` as the authority for Run state, and `state.json` as a snapshot that can be rebuilt from it. | §12 | M0 | MUST | T-04, T-13 |
| R-PER-03 | Prevent concurrent modification with a per-Run OS file lock, and use a single writer inside the engine. | §12 | M0 | MUST | — |
| R-PER-04 | Finalize an artifact by temporary file, sync, and atomic rename before appending the event that references it, and update the snapshot after the event is synchronized. | §12 | M0 | MUST | T-04, T-12 |
| R-PER-05 | On resume, validate sequence numbers, formats, and artifact references; recover an incomplete trailing record, and never ignore corruption in the middle of the journal. | §12 | M0 | MUST | T-04, T-13 |
| R-PER-06 | Keep replay free of side effects: the Reducer derives state only from committed event values (invariant 13). | §12.1 | M0 | MUST | T-13 |
| R-PER-07 | Put only small data and artifact references (path, size, SHA-256) in events; keep finalized artifacts immutable, and stop when one is lost or does not match. | §12.2 | M0 | MUST | T-13 |
| R-PER-08 | Configure size limits for artifacts, events, output records, questions, and answers, and never truncate required input silently. | §12.2 | M1a | MUST | T-16 |
| R-PER-09 | Give each Attempt its own directory with its binding and per-Turn outputs; agents never write into the Run directory. | §12 | M1a | MUST | — |
| R-PER-10 | Do not delete plans, events, or logs automatically; remove them only on an explicit user command. | §12 | M0 | MUST | — |

### Recovery and reconciliation

| ID | Requirement | Section | Milestone | Strength | Tests |
| --- | --- | --- | --- | --- | --- |
| R-REC-01 | Persist the launch intent before launch, record the confirmed launch afterwards, and record observed completion as a separate event. | §12 | M1a | MUST | T-12 |
| R-REC-02 | On recovery, acquire the Run lock, replay events, and then reconcile external state as the reconciliation table prescribes. | §12.1 | M3 | MUST | T-12 |
| R-REC-03 | Mark an Attempt whose outcome cannot be determined `Unknown`, enter `RecoveryRequired`, and neither rerun nor discard it automatically. | §12.1 | M3 | MUST | T-12 |
| R-REC-04 | Do not rerun an accepted Phase while its evidence is valid; when the evidence is stale or corrupt, rerun the checks on the recorded commit. | §12.1 | M3 | MUST | — |
| R-REC-05 | Create a new Attempt for every retry, and never overwrite an earlier Attempt. | §12.1 | M1a | MUST | — |

### Context

| ID | Requirement | Section | Milestone | Strength | Tests |
| --- | --- | --- | --- | --- | --- |
| R-CTX-01 | Store the workflow context in Bellona and leave the conversation context to the host; implement no conversation store or compaction. | §12.3 | M1a | MUST | — |
| R-CTX-02 | Give each role the context that the role table requires, as a fixed input contract. | §12.3 | M1b | MUST | — |
| R-CTX-03 | Do not share the Implementer's conversation with the Evaluator. | §12.3 | M3 | MUST | T-16 |
| R-CTX-04 | When a session is lost or the host cannot resume, continue in a new session from persisted artifacts and workspace state, and stop as `Blocked` only when a handoff input is missing. | §12.3 | M2 | MUST | T-16 |

### Run manifest

| ID | Requirement | Section | Milestone | Strength | Tests |
| --- | --- | --- | --- | --- | --- |
| R-MAN-01 | Freeze the effective configuration, the role definitions, and the workflow version at Run start by copying their contents (invariant 12). | §12.4 | M0 | MUST | T-14 |
| R-MAN-02 | Refuse to resume when the engine or the event contracts are incompatible, unless an explicit migration applies. | §12.4 | M0 | MUST | T-14 |
| R-MAN-03 | Record Runtime updates and changes in model availability, and apply no configuration change to an existing Run except a journaled policy amendment. | §12.4 | M1a | MUST | T-14 |
| R-MAN-04 | Keep the intended host customization scope and the launch receipt with the Run. | §12.4 | M1a | MUST | T-08 |

### Workspace

| ID | Requirement | Section | Milestone | Strength | Tests |
| --- | --- | --- | --- | --- | --- |
| R-WS-01 | Record the repository state at Run start, reject a dirty working tree by default, and never overwrite uncommitted changes. | §13 | M1b | MUST | T-06 |
| R-WS-02 | Create worktrees under `workspace.root`, never inside the user's working tree, and run every role in a Bellona-managed worktree. | §13 | M1b | MUST | T-06 |
| R-WS-03 | Run the `workspace.setup` commands in every new worktree before use, and classify a setup failure as `MissingEnvironment`. | §13 | M1b | MUST | T-06 |
| R-WS-04 | Compare the tracked files of the worktree before and after each execution of a read-only role, and do not accept the output when they changed. | §4 | M2 | MUST | T-06 |
| R-WS-05 | Do not save credentials or API keys in artifacts or logs. | §13 | M1a | MUST | — |
| R-WS-06 | Validate the paths, symbolic links, and sizes of artifacts that the engine loads. | §13 | M0 | MUST | T-06 |
| R-WS-07 | Do not delete worktrees unconditionally at the end of a Run; check for unpreserved changes first. | §13 | M1b | MUST | T-06 |
| R-WS-08 | Never edit harness configuration files or add sandbox arguments, and add no argument that grants a permission unless scope enforcement is enabled. | §13 | M1a | MUST | — |
| R-WS-09 | Use Git worktrees as the only workspace separation. | §13 | M1b | MUST | — |
| R-WS-10 | Leave the host's per-directory session data in place when a worktree is removed, unless the user asks for its removal. | §13 | M1b | MUST | — |

### Configuration

| ID | Requirement | Section | Milestone | Strength | Tests |
| --- | --- | --- | --- | --- | --- |
| R-CFG-01 | Keep models, limits, and restrictions in user-managed JSON configuration, and never let an LLM or a lower-priority setting weaken restrictions or budget ceilings. | §14 | M0 | MUST | — |
| R-CFG-02 | Define commands as named argument arrays, and resolve plan references, required checks, and workspace setup by name. | §14 | M1b | MUST | — |
| R-CFG-03 | Apply the host customization scope of each role: `inherit` by default, and `isolated` by default for the Evaluator where the adapter supports it. | §14 | M1a | MUST | — |
| R-CFG-04 | If scope enforcement is enabled, generate the role's permission rules from the Phase, own the permission arguments, record a fallback to detection, and keep the inspection after the Turn as the authority. | §14 | Post-MVP | MUST | T-10 |

### Errors and retries

| ID | Requirement | Section | Milestone | Strength | Tests |
| --- | --- | --- | --- | --- | --- |
| R-ERR-01 | Classify errors as the error table prescribes, and keep separate persisted counters for transport retries, structured-output repairs, implementation repairs, and replanning. | §14.1 | M3 | MUST | T-15 |
| R-ERR-02 | Retry a transient error only when the outcome of external side effects is certain, with capped backoff and jitter, and without stacking retries on those of the host. | §14.1 | M3 | MUST | — |
| R-ERR-03 | Treat a rate-limit rejection as a Run-wide event: stop new dispatches, suspend the Run as `Blocked` without waiting, and do not charge the rejected Attempt to a retry counter. | §14.1 | M4 | MUST | — |
| R-ERR-04 | Record the reason, the count, and the next eligible retry time of every retry, so that a restart cannot reset the limits. | §14.1 | M3 | MUST | T-15 |
| R-ERR-05 | End an Attempt that reaches a per-Turn cap as `Failed`, without stopping the Run. | §14.1 | M1a | MUST | T-08 |
| R-ERR-06 | Preserve the worktree state on a scope violation, and do not snapshot or integrate it. | §14.1 | M1b | MUST | T-06 |
| R-ERR-07 | Do not classify an unknown error as transient: treat it as `UnknownExecutionOutcome` after the launch intent was persisted, and stop as `Blocked` otherwise. | §14.1 | M3 | MUST | — |

### Budgets

| ID | Requirement | Section | Milestone | Strength | Tests |
| --- | --- | --- | --- | --- | --- |
| R-BUD-01 | Manage Attempt counts, replan counts, and the Turn, Phase, and Run time limits. | §14.2 | M1a | MUST | T-01, T-15 |
| R-BUD-02 | Cap the agent steps and the estimated cost of each Turn where the host supports it, and record the caps as not applied where it does not. | §14.2 | M1a | MUST | T-08 |
| R-BUD-03 | Persist usage and cost only when the host reports them, never record an unavailable value as zero, and aggregate cumulative cost per session. | §14.2 | M1a | MUST | T-08 |

### CLI and observability

| ID | Requirement | Section | Milestone | Strength | Tests |
| --- | --- | --- | --- | --- | --- |
| R-CLI-01 | Provide `run`, `status`, `logs`, `inspect`, `resume`, and `cancel` as a foreground CLI with text output. | §15 | M1b | MUST | — |
| R-CLI-02 | Provide `questions`, `answer`, and `approve`; show numbered choices with Other, and preserve questions on EOF. | §15 | M2 | MUST | T-07 |
| R-CLI-03 | Record a policy amendment with `resume --amend` before resuming a `Blocked` Run. | §15 | M3 | MUST | T-02 |
| R-CLI-04 | Keep the core engine independent of CLI input and output and of persistent execution modes, and require no daemon. | §15.1 | M0 | MUST | — |
| R-CLI-05 | Distinguish domain events, agent events, process logs, decision records, and evidence, and correlate them by Run, Attempt, and session ID. | §15.1 | M1a | MUST | — |
| R-CLI-06 | Keep confidential data out of logs where it would only be duplicated. | §15.1 | M1a | SHOULD | — |
| R-CLI-07 | Add `events` and `usage` commands when they are needed. | §15.1 | Post-MVP | MAY | — |
| R-CLI-08 | Deliver `cancel` from another process through a cancellation request file that the control loop reads; for a suspended Run, record the cancellation under the Run lock. | §15 | M1b | MUST | — |

### Technology and evaluation

| ID | Requirement | Section | Milestone | Strength | Tests |
| --- | --- | --- | --- | --- | --- |
| R-TECH-01 | Implement the core in Go with the standard library, and add no third-party Go module in the MVP unless a requirement cannot be met maintainably or correctly without one. | §17 | M0 | MUST | — |
| R-TECH-02 | Test with the standard `testing` package, a fake runtime, and temporary Git repositories. | §17 | M0 | MUST | — |
| R-TECH-03 | Begin the evaluation infrastructure in the first milestone. | §18 | M0 | MUST | — |
| R-TECH-04 | Compare the variants of section 19 under the same task set, models, checks, and budgets, and do not use model self-evaluation alone as a success metric. | §19 | M4 | MUST | — |
