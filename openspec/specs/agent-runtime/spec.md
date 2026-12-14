# agent-runtime Specification

## Purpose

How agents do work: scheduled heartbeats and on-demand wakes run each agent
through a checkpointed executor, so schedules survive restarts, no wake is
silently lost, and a crashed run is marked interrupted and retryable instead
of vanishing.

## Requirements

### Requirement: Scheduled heartbeats
The operator SHALL enable or disable a periodic heartbeat per agent, with an
interval. When enabled, the system SHALL wake the agent on schedule; each wake
reviews the agent's assigned work and acts on it. Heartbeat schedules MUST
persist across restarts: a wake that came due while the process was down MUST
fire once at startup, and no wake MUST be silently lost. Disabling the
heartbeat MUST stop future wakes; a wake already in flight SHALL complete or
be marked interrupted and retryable.

#### Scenario: A heartbeat survives a restart
- **WHEN** the process restarts while an agent with a 15-minute heartbeat has a wake in flight, and one more wake came due during the downtime
- **THEN** the in-flight run is completed or marked interrupted and retryable, the due wake fires once at startup, and every wake appears in the agent's history

### Requirement: On-demand wake
The operator SHALL be able to wake an agent immediately from the agent's
profile or after assigning it work. The wake SHALL be recorded as a run like
any heartbeat wake.

#### Scenario: Waking after assignment
- **WHEN** the operator assigns a task to an idle agent and triggers a wake
- **THEN** a run starts for that agent and appears in run history within moments

### Requirement: Checkpointed task execution
When an agent works a task, the execution SHALL record each step (model call,
tool call, comment) as a run step upon completion. A run interrupted by a
crash SHALL be marked interrupted with a readable reason and SHALL be
retryable; a retry MUST skip steps already recorded and resume from the last
checkpoint with the agent's persisted session context. Runs and their steps
MUST survive restarts. In v0 execution lives in the serving process — an
in-process executor over persisted job state; no external backend is involved.

#### Scenario: Retry after a crash
- **WHEN** a run is interrupted mid-task after three steps were recorded, and the operator retries it
- **THEN** the retry resumes after step three without re-executing recorded steps, with the agent's session context intact

### Requirement: Waiting for a human decision
An agent run SHALL be able to pause waiting for a human decision — an approval
or an answer — and resume when the decision arrives. While waiting, the run
MUST hold no compute (its state is a persisted record) and MUST appear in a
"waiting on you" view.

#### Scenario: Approval resumes a run
- **WHEN** a run waits for approval and the operator approves or denies it
- **THEN** the run resumes with the decision recorded, or ends with the denial recorded — either way the decision is audited

### Requirement: Run history
Every run — heartbeat, on-demand, or task-driven — SHALL be listed per agent
and per task with status, start and end times, and an outcome summary. History
MUST survive restarts and MUST NOT be silently purged in v0.

#### Scenario: History after failure
- **WHEN** a run fails because the model provider rejects the request
- **THEN** the run shows a failed status with the readable provider error, and the failure is visible in both the agent's and the task's history