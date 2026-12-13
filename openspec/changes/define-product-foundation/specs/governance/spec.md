# Spec Delta — governance

## Purpose

Governance is what makes a company of autonomous agents safe to leave
running: spending stops at caps, consequential actions wait for a human, and
every change is attributable to an actor.

## ADDED Requirements

### Requirement: Budget caps
The operator SHALL set a spending cap per agent and per task, denominated in
the cost recorded by runs. When recorded spend for an agent or task reaches
its cap, no new run SHALL start for it, and the exhausted state MUST be
visible to the operator.

#### Scenario: A cap blocks the next wake
- **WHEN** an agent's recorded spend reaches its cap and its heartbeat fires
- **THEN** no run starts, the wake is recorded as skipped with the reason "budget exhausted", and the agent shows the exhausted state

### Requirement: Approval requests
An agent run SHALL be able to request approval to proceed, carrying a question
and the proposed action. The request SHALL appear in the operator's approvals
view and MUST be answerable (approve or deny, with an optional comment). A
denied request ends the run; the decision and comment MUST be audited.

#### Scenario: Answering an approval request
- **WHEN** an approval request is pending and the operator denies it with a comment
- **THEN** the waiting run ends with the denial and comment recorded, and the approvals view shows the request as resolved

### Requirement: Append-only audit trail
The system SHALL record an append-only audit log covering every mutation:
company, agent, task, and ledger changes; configuration edits; approval
decisions; and run outcomes. Each event SHALL carry a timestamp and an actor
(the operator or a named agent). Events MUST NOT be editable or deletable.
The UI SHALL offer a filterable audit view.

#### Scenario: Attributing mixed activity
- **WHEN** the operator edits an agent's instructions and an agent later completes a task
- **THEN** the audit log shows both events in order, each with its actor and timestamp
