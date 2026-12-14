# web-ui Specification

## Purpose

The operator surface: one web application, rendered server-side as HTML
fragments, that shows the org chart, the work, the spend, and the pending
decisions — and updates live without reloads.

## Requirements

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

### Requirement: Provider choice with credential status
The agent hire form and the agent config-edit form SHALL present the provider
as a choice among the providers the system supports: gemini, openai, and
anthropic. Each option SHALL be labeled to say whether that provider's API key
is configured on this server. A provider whose key is not configured SHALL
remain selectable, and the form SHALL make visible that runs using it will fail
until the key is set.

#### Scenario: The hire form lists the supported providers
- **WHEN** the operator opens the hire form
- **THEN** the provider field offers gemini, openai, and anthropic, each marked according to whether its API key is configured on this server

#### Scenario: An unconfigured provider stays selectable
- **WHEN** the operator opens the hire form on a server with no OpenAI API key configured
- **THEN** openai remains among the choices, marked as lacking a key, and the form states that runs using it will fail until the key is set

### Requirement: Model list fetch
The model field SHALL offer the models the selected provider lists, fetched
live from that provider with the server's key when scripting is enabled. The
list is fetched in-process by the serving process, is not persisted, and is
re-fetched after a restart; a restart mid-operation leaves runs to the
existing checkpoint and retry behavior. Without scripting the model field
SHALL be a server-rendered text input with example model names, and the form
SHALL remain fully usable.

#### Scenario: Selecting a configured provider shows its models
- **WHEN** the operator selects a provider whose API key is configured, with scripting enabled
- **THEN** the model field presents the models that provider currently lists

#### Scenario: The form works without scripting
- **WHEN** the operator uses the hire form with scripting disabled
- **THEN** the provider choices and a model text input render server-side, and submitting the form succeeds

### Requirement: Model field locked without a list
When the provider's model list is unavailable — missing key, rejected key,
failed fetch, or an empty list — the hire form's scripted model field SHALL
render disabled with a readable note, and submitting without a model SHALL
fail with a readable error and create no agent. On the agent config-edit
form the field SHALL keep the agent's current model editable, so an
unavailable list does not block unrelated edits.

#### Scenario: The hire form locks the model field without a list
- **WHEN** the operator selects a provider whose model list cannot be fetched, with scripting enabled
- **THEN** the model field renders disabled with a readable note, and a submission without a model is rejected with a readable error and no agent appears in the org chart

#### Scenario: The config-edit form keeps the current model
- **WHEN** the operator edits an agent whose provider's model list cannot be fetched
- **THEN** the model field stays enabled holding the agent's current model, and saving the edit succeeds

#### Scenario: A configured key unlocks the field after restart
- **WHEN** the operator configures the provider's key and restarts the server
- **THEN** the model field presents that provider's models again

### Requirement: Unsupported provider rejected
Submitting the hire or config-edit form with a provider outside the supported
set SHALL fail with a readable error, the form SHALL re-render with the
submitted values preserved, and no agent SHALL be created or changed.

#### Scenario: A made-up provider is rejected
- **WHEN** a hire request names a provider the system does not support
- **THEN** the hire is rejected with a readable error, no agent appears in the org chart, and the form re-renders with the submitted values