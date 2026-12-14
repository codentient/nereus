# Tasks

## 1. Foundations

- [x] 1.1 Scaffold `cmd/nereus`: `serve` (flags `--addr` default `127.0.0.1:7331`, `--data-dir` default `./data`) and `version`, slog to stderr, `/healthz` endpoint, graceful shutdown — verify: `go build ./...` and `go test ./...` clean with >=90% line/branch coverage on config and flag parsing, and the binary serves `/healthz`
- [x] 1.2 Store and migrations: `modernc.org/sqlite` in WAL mode, `go:embed` migration runner, v0 schema (companies, agents, tasks, task_comments, ledger_entries, runs, run_steps, approvals, audit_events, schedules, jobs), narrow store interfaces over `*sql.DB` — verify: table-driven store tests pass with >=90% coverage; migrations apply on an empty database and are idempotent across restarts
- [x] 1.3 Audit service: append-only event writes inside the caller's transaction, no update or delete path — verify: tests pass with >=90% coverage, including a test asserting no update/delete path exists
- [x] 1.4 UI shell and Hallmark theme: base layout with tokens at `:root` (hallmark scaffold and theme deal), nav and company switcher, vendored htmx and official SSE extension served statically — verify: rendered in a real browser (layout, `:focus-visible`, reduced-motion fallback) and sloplint reports zero failures

## 2. Company and org

- [x] 2.1 Company service and UI: create with required goal and validation errors, list and switch with strict scoping, append-only ledger entries with balance view — verify: tests pass with >=90% coverage; in a browser, create a company, switch isolation holds, record an expense, and see balance plus audit event
- [x] 2.2 Org-chart service and UI: hire (unique name, manager, capabilities description, provider and instructions config; first agent at tree top), tree query with cycle rejection, manager reassignment, termination (open tasks become unassigned and flagged), configuration editing — verify: tests pass with >=90% coverage including cycle and duplicate-name cases; in a browser, hire, edit config, and terminate with full audit trail
- [x] 2.3 Task-tree service and UI: create with parent-chain validation to the company goal, lifecycle statuses including the cancel-parent-with-subtasks choice, assignment and reassignment, comments, why-chain view, board and detail and needs-attention views — verify: tests pass with >=90% coverage including broken-chain rejection; in a browser, create a subtask, walk the why-chain, reassign, and comment

## 3. Execution

- [x] 3.1 Jobs engine: `internal/jobs` with persisted schedules (`next_wake_at`, startup catch-up firing each overdue wake once), leased job queue, bounded worker pool with retries and backoff, startup reaper marking lease-held runs interrupted — verify: restart-continuity tests pass with >=90% coverage covering interrupted runs, single-fire catch-up, and no double-claim
- [x] 3.2 ADK runner: runner seam plus ADK implementation (gemini/openai/anthropic from agent config, session state persisted to SQLite, built-in tools: post comment, create subtask, request approval, record ledger entry, usage metadata recorded as cost) — verify: tests pass with >=90% coverage using a fake model, and a documented live smoke run against a real provider records a run with steps and cost
- [x] 3.3 Runtime glue: `AgentRun` picks assigned work; `TaskRun` step loop checkpoints every step in `run_steps` with retry skipping recorded steps; approval wait and resume via persisted state and continuation jobs; budget check producing `budget_exhausted` skips; on-demand wakes — verify: executor-level tests pass with >=90% coverage covering crash-retry-resume from checkpoint and the approval round trip
- [x] 3.4 Governance UI: approvals view with waiting-on-you list, approve/deny with comment, budget cap settings per agent and task, exhausted states surfaced — verify: tests pass with >=90% coverage; in a browser, a pending request denied with a comment ends the run and the decision is audited
- [x] 3.5 Live updates: in-process event bus feeding SSE through the htmx SSE extension; fragment endpoints for board, runs, approvals, ledger, and a filterable audit view — verify: event-bus tests pass with >=90% coverage, and two browser windows show a task status change and a new audit entry without reload

## 4. Integration

- [x] 4.1 First-run onboarding: empty database lands on guided company creation, then hiring the first agent at the top of its org chart — verify: browser end-to-end run from an empty data directory completes the flow
- [x] 4.2 End-to-end happy path and docs: create company, hire CEO and analyst, task under goal, assign, wake, run, approval request, approve, done, with the audit trail complete — verify: scripted browser end-to-end run passes and the README quickstart commands run as written
