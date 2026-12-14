# Spec Delta — web-ui

## Purpose

The operator surface: one web application, rendered server-side as HTML
fragments, that shows the org chart, the work, the spend, and the pending
decisions — and updates live without reloads.

## ADDED Requirements

### Requirement: Core views
The UI SHALL provide: a company list and switcher, the org chart, a task board
and task detail (including the why-chain to the goal), agent profiles
(configuration, runs, spend), an approvals view, the budget ledger, the audit
log, and company settings. Every view MUST be scoped to the active company.

#### Scenario: Reaching the org chart
- **WHEN** the operator opens the org chart for the active company
- **THEN** they see the reporting tree with each agent's role, and can open an agent's profile from it

### Requirement: Works without JavaScript
Pages SHALL render complete content server-side; the enhancement layer MUST
NOT be required for any core action. With scripting disabled, every page MUST
render and core actions MUST work through ordinary links and form posts.

#### Scenario: Core actions without scripting
- **WHEN** the operator creates a task with JavaScript disabled
- **THEN** the form submits, the task is created, and the task detail page renders

### Requirement: Live updates
The UI SHALL reflect changes to tasks, runs, approvals, the ledger, and the
audit log within a few seconds of the underlying change, without a manual
reload.

#### Scenario: A task completes while watched
- **WHEN** an agent completes a task while its detail page is open
- **THEN** the page shows the new status without a reload

### Requirement: First-run onboarding
Starting Nereus with an empty database SHALL land the operator on a guided
first run: create the first company, then hire the first agent at the top of
its org chart.

#### Scenario: Empty database
- **WHEN** the operator starts Nereus for the first time
- **THEN** the UI presents company creation as the only path forward, and after the company exists, offers to hire the first agent

### Requirement: Design system compliance
The UI MUST follow the project's design floor (Hallmark): every color and font
via tokens declared at the root, visible focus on every interactive element,
reduced-motion fallbacks, and no invented metrics, testimonials, or logos.
The project's sloplint check MUST pass with zero failures.

#### Scenario: Lint gate
- **WHEN** the UI markup and styles are checked with sloplint
- **THEN** the check reports zero failures
