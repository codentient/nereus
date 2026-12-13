# Spec Delta — org-chart

## Purpose

The org chart defines the shape of the company: which agents exist, their
roles, who reports to whom, and what each agent can do. Hiring, restructuring,
and termination all happen here, and every change is attributable.

## ADDED Requirements

### Requirement: Hire an agent
The operator SHALL hire an agent into a company by providing a name (unique
within the company), a role title, a manager, a capabilities description
(what the agent does and when it is relevant), and an agent configuration
(model and instructions). The agent SHALL then appear in the org tree under
its manager and in the member list. The first agent of a company SHALL be
hired at the top of the tree.

#### Scenario: Hiring under a manager
- **WHEN** the operator hires "Scout" as a research analyst reporting to "Aria" (COO), with a capabilities description and a configuration
- **THEN** Scout appears under Aria in the org chart and in the member list, and the audit log records `agent.hired`

#### Scenario: Duplicate name is rejected
- **WHEN** the operator hires an agent whose name already exists in the company
- **THEN** the hire fails with a readable error and no partial state remains

### Requirement: Reporting lines form a tree
Every agent except the company's top agent MUST have exactly one manager, and
the reporting lines MUST form a tree with no cycles. Changing an agent's
manager SHALL be possible and SHALL be audited.

#### Scenario: Cycles are rejected
- **WHEN** the operator sets agent A's manager to one of A's own descendants
- **THEN** the change is rejected with a readable error and the chart is unchanged

### Requirement: Terminate an agent
The operator SHALL terminate an agent. A terminated agent MUST disappear from
the active org chart and member list, but its tasks, runs, and audit history
MUST remain queryable. Open tasks assigned to the agent SHALL become
unassigned and appear as needing attention. Termination MUST NOT delete audit
history.

#### Scenario: Terminating an agent with open work
- **WHEN** the operator terminates an agent that holds in-progress tasks
- **THEN** the agent leaves the org chart, its open tasks become unassigned and are flagged for the operator, and the audit log records `agent.terminated`

### Requirement: Agent configuration
Each agent SHALL have a configuration: the model to run and the instructions
that define its role. The operator SHALL be able to edit the configuration
after hiring; changes MUST be audited and MUST apply to subsequent runs
without rewriting past run records.

#### Scenario: Editing instructions
- **WHEN** the operator edits an agent's instructions
- **THEN** subsequent runs use the new instructions, the agent profile shows the updated configuration, and the audit log records the change
