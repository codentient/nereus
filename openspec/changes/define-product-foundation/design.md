# Design

## Context

Greenfield repository: bootstrap only (module, license, OpenSpec). See
proposal.md for motivation; the six capability specs under `specs/` are the
requirements this design implements. Constraints from the project config:
Go >= 1.27, stdlib-first, testify, >90% line and branch coverage per change,
Hallmark design floor for the UI, single binary, local-first, no external
services in v0, v0 has no accounts. Verified at design time:
`github.com/google/adk-go` ships native model packages for Gemini, OpenAI,
and Anthropic (`model/gemini`, `model/openaimodel`, `model/anthropicmodel`)
and a session-service interface for persisting agent state.

## Goals / Non-Goals

**Goals:**

- One binary, one command (`nereus serve`) yields a running deployment: app
  database, executor, and web UI in a single process — nothing else to
  install or operate.
- Two seams isolate the parts most likely to change: the agent runner (ADK by
  default) and the executor (in-process by default; an external backend —
  e.g. Temporal via its official Helm chart — is a later implementation of
  the same interface, chosen by config).
- Every state change flows through one service layer that writes app state
  and the audit log in a single transaction, so UI handlers and execution
  steps share the same invariants.
- Honest durability: step-level checkpoints, restart-safe schedules, and runs
  that are marked interrupted and retryable rather than silently lost.
- Testable core: restart-continuity tests for the executor, table-driven
  store tests, browser verification for UI.

**Non-Goals:**

- Auth, multi-user, external harness adapters, plugins, scale-out, mobile
  (deferred per proposal — never smuggled in).
- No ORM, no codegen, no SPA toolchain, no user-written JavaScript beyond
  vendored assets.
- No workflow engine in v0 (see D1).

## Decisions

### D1. In-process executor with SQLite job state (no workflow engine in v0)

A small `internal/jobs` package owns scheduling and execution:

- **Schedules**: a persisted row per enabled heartbeat (`interval`,
  `next_wake_at`). A ticker claims due wakes with a SQLite lease; at startup,
  overdue wakes fire once (catch-up). No wake is silently lost.
- **Jobs and workers**: a queued-jobs table; a bounded worker pool claims
  jobs with leases and executes them with bounded retries and backoff, per
  the code standards.
- **Crash semantics**: at startup, a reaper marks runs whose lease is still
  held as `interrupted` with a readable reason; their tasks become retryable
  and schedules resume. In-flight work is never silently double-executed:
  step records are keyed, and a retry skips recorded steps.
- **Executor seam**: the runtime talks to a minimal `Executor` interface
  (submit, cancel). v0 ships the in-process implementation; an external
  backend (Temporal via Helm chart; temporalite or docker-compose for dev)
  becomes a later implementation of the same interface.

Alternatives considered: embedded Temporal server — rejected: dev-grade when
embedded, a heavy dependency tree, a second database, and workflow
determinism constraints on the most interesting code; requiring external
Temporal in v0 — rejected: it breaks the one-command promise to buy
capabilities v0's step granularity does not need (see D4); bare goroutines
with no persisted state — rejected: nothing survives a restart.

### D2. App storage: SQLite, `database/sql`, embedded SQL migrations

Pure-Go driver `modernc.org/sqlite` (no cgo: single static binary, easy
cross-compilation). WAL mode. One database file holds app state, schedules,
jobs, runs, and audit; executor leases are rows in it, kept short-lived.
Migrations are ordered SQL files embedded with `go:embed`, applied at
startup; no ORM, no codegen. Domain services talk to narrow store interfaces
over `*sql.DB`, so a future Postgres driver is a later change, not a
redesign.

- Alternatives: `mattn/go-sqlite3` (cgo — rejected); Postgres for v0
  (rejected: outside the local-first perimeter).

### D3. Agents are ADK agents behind a Runner seam

`runner.Runner` is the only interface the runtime knows:
`Run(ctx, spec, task) → result`. The default implementation builds an ADK
`LlmAgent` per employee from stored config (provider: `gemini`, `openai`, or
`anthropic`; instructions; tools). ADK usage metadata feeds cost recording,
and the ADK session service persists conversation state into SQLite, so a
retried run resumes with context.

- v0 ships a small built-in toolset exposed to agents: post comment, create
  subtask, request approval, record ledger entry. No plugin system (deferred).
- Alternatives: provider SDKs directly (rejected: ADK is the chosen building
  stone and brings tools/evals); a Paperclip-style adapter zoo (explicitly
  deferred — the difference between the products).

### D4. Run model: a checkpointed step loop

- An agent wake (heartbeat or on-demand) is a job that runs an `AgentRun`:
  it picks the agent's assigned work and works each task as a `TaskRun`.
- `TaskRun`: budget check → step loop. Each step (model call, tool call,
  comment) is recorded in `run_steps` upon completion; a retry skips recorded
  steps and resumes from the last checkpoint with the persisted ADK session.
  Because agent work is already step-granular, checkpointing recovers nearly
  everything a workflow engine's activity cache would provide — completed
  steps are never re-executed.
- Approval waits: the run persists state `waiting_approval` plus an approval
  row, and the worker is released; the approve/deny POST starts a
  continuation job that resumes from the checkpoint. Waiting holds no
  compute and no goroutine, satisfying the agent-runtime spec.
- Budgets: the budget check compares recorded run cost against the agent/task
  cap; over cap, the wake is recorded as skipped with reason
  `budget_exhausted`.
- Status changes and comments go through the shared service layer as the
  executor runs them — never bypassing it.

### D5. Web layer: stdlib `net/http` + `html/template` + HTMX + official SSE extension

Go 1.22+ pattern routing; no router dependency. Each route renders a full
page or a fragment (detected via the htmx request header) from the same
templates. Live updates: an in-process event bus feeds server-sent events;
the official htmx SSE extension performs the swaps — zero user-written
JavaScript, vendored `htmx.min.js` and `sse.js` only.

- Every mutation is a real form POST or link, so the web-ui spec's
  no-JavaScript requirement holds by construction; JS only enhances.
- CSS follows the Hallmark floor: tokens at `:root` (scaffolded by the
  hallmark flow at implementation time), sloplint-clean.
- Alternatives: `templ` (codegen — against the standards); chi/gin (rejected:
  stdlib mux covers v0); Alpine.js (rejected: extra JS dependency).

### D6. CLI surface: stdlib `flag`

`nereus serve [--addr 127.0.0.1:7331] [--data-dir ./data]` and
`nereus version`. The default bind address is loopback: v0 has no accounts,
so it must never be exposed beyond localhost by accident. Config files are
deferred (flags only) until v0 proves otherwise.

### D7. Audit and the service layer

All mutations — UI handlers, execution steps, future CLI — call domain
services; each service writes state and its audit event(s) in one SQLite
transaction. The audit table is append-only by construction: no update or
delete path exists in the service layer, and a test asserts it.

### D8. Code layout

`cmd/nereus` (entry, flags, wiring); `internal/store` (SQLite, migrations);
`internal/audit`; `internal/jobs` (schedules, leases, worker pool, reaper);
domain packages mirroring the capabilities (`internal/company`,
`internal/orgchart`, `internal/tasks`, `internal/runtime`,
`internal/governance`); `internal/runner` (ADK seam); `internal/web`
(handlers, templates, vendored static assets).

## Risks / Trade-offs

- [Hand-rolled durability is unproven at scale] → step-granular checkpoints
  and lease/reaper semantics are covered by restart-continuity tests; the
  executor seam keeps an external backend (Temporal via Helm chart) a
  later, config-level change.
- [A crash between a provider call and its step record can repeat that step]
  → step intent is recorded before execution where possible; side-effecting
  tools are idempotent by key where the provider allows; duplicates are rare,
  visible in run history, and acceptable at v0 scale.
- [adk-go is young (pre-1.0)] → pin the exact version in go.mod; the Runner
  seam isolates it; provider packages verified present at design time.
- [Cost accounting depends on provider usage metadata] → record exactly what
  providers report; missing metadata records as 0 and is flagged, never
  guessed; caps enforce against recorded cost.
- [SQLite single-writer contention] → WAL mode, short transactions, bounded
  worker pool; v0 load is one operator on localhost.
- [Vendored SSE extension is a JS surface] → official extension only; the
  no-JavaScript spec requirement keeps every core action working without it.

## Migration Plan

Greenfield — nothing to migrate. Rollback is stopping the binary and
deleting the data directory; first run creates the schema via migrations.

## Open Questions

- Default heartbeat interval and jitter (configurable per spec; the default
  is an implementation detail decided while building).
- Built-in toolset growth beyond the four named tools — expand as agents
  prove out; does not change v0 specs.
- Worker pool size default — fixed constant or flag; decided while building.
- UI theme and typography — dealt through the hallmark flow at implementation.
