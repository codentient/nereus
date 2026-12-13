# Proposal

## Why

Agent frameworks (Google ADK, CrewAI, LangGraph) make building one agent easy;
running a *company* of them is still unsolved. Paperclip proved the category,
but it is TypeScript and its agents run through an adapter zoo of external
harnesses. Nereus is the same category done differently: one Go binary with no
external services, agents that are first-class ADK agents, and execution that
is honest about failure — every step of agent work is checkpointed, a crash
interrupts a run for retry instead of losing it, and approval waits cost
nothing. The license (Apache 2.0 + Commons Clause) keeps every feature free
forever while blocking resale of the software itself.

## What Changes

- Establish Nereus as a product: a self-hosted control plane for AI agent
  companies. One deployment runs companies; every employee is an AI agent;
  the org chart, task hierarchy, budgets, approvals, and audit trail live in
  one place.
- Introduce six new capabilities (below). This change defines the whole v0
  perimeter; everything is in v0 scope unless listed as deferred.
- Stack components touched by this change:
  - **Storage**: SQLite (pure-Go driver), single file, local-first.
  - **Execution**: an in-process executor — persisted schedules, leased jobs,
    step-level checkpoints — behind an executor seam that admits an external
    backend (e.g. Temporal, deployed via Helm chart) post-v0.
  - **ADK**: `github.com/google/adk-go` behind a runner seam; every employee
    is an ADK agent (model, instructions, tools per agent).
  - **UI**: server-rendered HTML (Go `html/template` + HTMX fragments, SSE
    live updates). No SPA build step, no user-written JavaScript beyond
    vendored htmx.
- v0 has no accounts: a single operator on localhost.

Deferred (named so they are never smuggled into v0): multi-user accounts and
auth; external harness adapters (Claude Code, Codex runners); plugin
marketplace; multi-node scaling; mobile clients.

## Capabilities

### New Capabilities

- `company`: company lifecycle — creation with a goal, the budget ledger
  (revenue and expense entries), and membership of humans and agents.
- `org-chart`: agents as employees — hiring with role, manager, capabilities
  description, and ADK configuration; reporting lines; termination; the org
  tree as a queryable structure.
- `task-tree`: hierarchical work — every task exists in service of a parent,
  tracing to the company goal; assignment to agents or the operator; status
  lifecycle; subtasks and comments.
- `agent-runtime`: how agents work — scheduled heartbeats and on-demand wakes
  as Temporal workflows; task execution as durable workflows over the ADK
  runner; waiting for human input; run history.
- `governance`: the lines that hold the company together — budget caps that
  stop execution, approval gates that require a human decision, and an
  append-only audit trail of every mutation.
- `web-ui`: the operator surface — org chart, task board, agent profiles,
  audit log, company settings as server-rendered fragments with live updates.

### Modified Capabilities

None — greenfield repository, no existing specs.

## Impact

- New codebase; no existing code, APIs, or data to migrate.
- New dependencies: `github.com/google/adk-go`, a pure-Go SQLite driver, HTMX
  and its SSE extension as vendored static assets. All must be justified
  against the stdlib-first standard.
- License: Apache 2.0 + Commons Clause governs the repository and every
  future contribution; the README and LICENSE state the no-selling condition.
