# Spec Delta — company

## Purpose

The company is the first-class container for everything Nereus runs: a named
organization with a goal, a budget ledger, and members — human operators and
AI agents. One deployment runs any number of companies, fully isolated from
each other.

## ADDED Requirements

### Requirement: Company creation
The system SHALL let the operator create a company with a name and a goal —
one sentence stating why the company exists. A company MUST NOT exist without
a goal; creation without one MUST fail with a readable error.

#### Scenario: Operator creates a company
- **WHEN** the operator submits a company name and goal from the UI
- **THEN** the company exists with that goal, appears in the company list, and the audit log records a `company.created` event

#### Scenario: Creation without a goal is rejected
- **WHEN** the operator submits a company with an empty goal
- **THEN** no company is created and the form shows a validation error

### Requirement: Company scoping
The system SHALL keep every company's data isolated: org chart, tasks, ledger,
runs, approvals, and audit events belong to exactly one company. All views
MUST be scoped to the active company.

#### Scenario: Switching companies
- **WHEN** the operator switches the active company from A to B
- **THEN** every view shows only B's data, and no A data is reachable from B's views

### Requirement: Budget ledger
The system SHALL maintain an append-only ledger of budget entries per company.
Each entry records an amount (revenue or expense), a description, and a
timestamp. Entries MUST NOT be edited or deleted; a correction is a new
offsetting entry. The ledger view SHALL show total revenue, total expenses,
and the balance.

#### Scenario: Recording an expense
- **WHEN** the operator records a 12.50 expense described as "model spend"
- **THEN** the balance drops by 12.50, the entry appears in the ledger, and the audit log records it

### Requirement: Membership
The system SHALL track company members: the operator and every agent hired
into the company. An agent MUST belong to exactly one company.

#### Scenario: Agent visibility across companies
- **WHEN** an agent is hired into company A
- **THEN** the agent appears in A's member list and is not visible anywhere in company B
