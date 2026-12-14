# Spec Delta — task-tree

## Purpose

All work in Nereus is a task in a hierarchy where every task exists in service
of a parent and every chain traces back to the company goal. This is what
keeps autonomous work explainable: any task can answer "why does this exist?".

## ADDED Requirements

### Requirement: Tasks trace to the company goal
The operator or an agent SHALL create a task with a title, description,
assignee (agent or operator), and a parent. Every task MUST trace through its
parents to the company goal; top-level tasks hang directly under the goal.
Creation of a task whose parent chain does not reach the company goal MUST
fail.

#### Scenario: Creating a subtask
- **WHEN** "Draft the launch plan" is created as a child of "Grow signups by 100"
- **THEN** the task appears under its parent, and its why-chain shows the path up to the company goal

#### Scenario: Broken chain is rejected
- **WHEN** a task is submitted whose parent does not trace to the company goal
- **THEN** creation fails with a readable error and no task is created

### Requirement: Task lifecycle
A task SHALL have a status: todo, in progress, blocked, in review, done, or
cancelled. The operator and assigned agents SHALL be able to move a task
through these statuses; every status change MUST be audited. Cancelling a
task with active subtasks SHALL require the operator to choose whether the
subtasks are cancelled too.

#### Scenario: Cancelling a parent with active subtasks
- **WHEN** the operator cancels a task that has subtasks in progress
- **THEN** the system asks whether to cancel the subtasks as well, and applies the choice to exactly the listed subtasks

### Requirement: Assignment
A task SHALL have at most one assignee: an agent or the operator. The operator
SHALL be able to assign and reassign; reassignment MUST be audited. Unassigned
tasks SHALL be visible in a needs-attention view.

#### Scenario: Reassigning work
- **WHEN** the operator reassigns a task from one agent to another
- **THEN** the new agent sees the task, the previous agent no longer does, and the audit log records the change

### Requirement: Comments
Tasks SHALL carry a comment thread. The operator and agents SHALL be able to
post comments; comments MUST be visible to everyone with access to the company
and MUST be part of the audit trail.

#### Scenario: Agent reports progress
- **WHEN** an agent posts a comment on a task it works on
- **THEN** the comment appears in the task's thread with author and timestamp, and the audit log records it
