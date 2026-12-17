package runtime

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/codentient/nereus/internal/audit"
	"github.com/codentient/nereus/internal/jobs"
	"github.com/codentient/nereus/internal/orgchart"
	"github.com/codentient/nereus/internal/runner"
	"github.com/codentient/nereus/internal/store"
	"github.com/codentient/nereus/internal/tasks"
)

// fakeRunner stands in for the ADK runner: it records every spec and
// task handed to it, writes the run row the real runner would write, and
// can optionally leave a pending approval behind (settle tests) or fail.
type fakeRunner struct {
	db            *sql.DB
	specs         []runner.Spec
	results       []runner.Result
	tasks         []*runner.Task
	err           error
	leaveApproval bool
	seq           int64
}

func (f *fakeRunner) Run(ctx context.Context, spec runner.Spec, task *runner.Task) (runner.Result, error) {
	f.specs = append(f.specs, spec)
	f.tasks = append(f.tasks, task)
	if f.err != nil {
		return runner.Result{}, f.err
	}
	runID := spec.RunID
	sessID := ""
	if runID == 0 {
		f.seq++
		sessID = fmt.Sprintf("sess-%d", f.seq)
		var taskID any
		if task != nil {
			taskID = task.ID
		}
		res, err := f.db.ExecContext(ctx, `
			INSERT INTO runs (company_id, agent_id, task_id, trigger_kind, session_id)
			VALUES (?, ?, ?, ?, ?)`, spec.CompanyID, spec.AgentID, taskID, spec.TriggerKind, sessID)
		if err != nil {
			return runner.Result{}, err
		}
		runID, err = res.LastInsertId()
		if err != nil {
			return runner.Result{}, err
		}
	} else {
		// A resume continues the same run record, as the ADK runner does.
		if _, err := f.db.ExecContext(ctx, `UPDATE runs SET status = 'running', ended_at = NULL WHERE id = ?`, runID); err != nil {
			return runner.Result{}, err
		}
		if err := f.db.QueryRowContext(ctx, `SELECT session_id FROM runs WHERE id = ?`, runID).Scan(&sessID); err != nil {
			return runner.Result{}, err
		}
	}
	if f.leaveApproval {
		if _, err := f.db.ExecContext(ctx, `
			INSERT INTO approvals (company_id, run_id, question, proposed_action)
			VALUES (?, ?, 'ship it?', 'deploy')`, spec.CompanyID, runID); err != nil {
			return runner.Result{}, err
		}
	}
	if _, err := f.db.ExecContext(ctx, `
		UPDATE runs SET status = 'done', outcome = 'fake done', ended_at = datetime('now') WHERE id = ?`, runID); err != nil {
		return runner.Result{}, err
	}
	res := runner.Result{RunID: runID, SessionID: sessID, Outcome: "fake done", Steps: 1}
	f.results = append(f.results, res)
	return res, nil
}

// harness wires a Service over a temp store, a jobs engine (never
// started: tests call HandleJob directly), and the fake runner.
type harness struct {
	db   *sql.DB
	svc  *Service
	fake *fakeRunner
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	db, err := store.Open(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	fake := &fakeRunner{db: db}
	return &harness{db: db, svc: New(db, jobs.New(db), fake), fake: fake}
}

func seedCompany(t *testing.T, db *sql.DB) int64 {
	t.Helper()
	var id int64
	require.NoError(t, db.QueryRowContext(t.Context(),
		`INSERT INTO companies (name, goal) VALUES ('Acme', 'grow') RETURNING id`).Scan(&id))
	return id
}

func seedAgent(t *testing.T, db *sql.DB, companyID int64) *orgchart.Agent {
	t.Helper()
	a, err := orgchart.NewService(db).Hire(t.Context(), companyID, "Aria", nil, orgchart.Config{
		RoleTitle:    "research analyst",
		Capabilities: "verify claims",
		Provider:     runner.ProviderGemini,
		Model:        "gemini-2.5-flash",
		Instructions: "Verify every claim.",
	})
	require.NoError(t, err)
	return a
}

func seedTask(t *testing.T, db *sql.DB, companyID int64, assignee *int64) *tasks.Task {
	t.Helper()
	task, err := tasks.NewService(db).Create(t.Context(), companyID, nil,
		"Research competitors", "Survey the market.", audit.Operator, nil, &tasks.Assignee{AgentID: assignee})
	require.NoError(t, err)
	return task
}

func seedRun(t *testing.T, db *sql.DB, companyID, agentID int64, taskID *int64, trigger, status string) int64 {
	t.Helper()
	var id int64
	require.NoError(t, db.QueryRowContext(t.Context(),
		`INSERT INTO runs (company_id, agent_id, task_id, trigger_kind, status) VALUES (?, ?, ?, ?, ?) RETURNING id`,
		companyID, agentID, taskID, trigger, status).Scan(&id))
	return id
}

func seedApproval(t *testing.T, db *sql.DB, companyID, runID int64) int64 {
	t.Helper()
	var id int64
	require.NoError(t, db.QueryRowContext(t.Context(),
		`INSERT INTO approvals (company_id, run_id, question, proposed_action)
		 VALUES (?, ?, 'ship it?', 'deploy v2') RETURNING id`,
		companyID, runID).Scan(&id))
	return id
}

func exec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), query, args...)
	require.NoError(t, err)
}

func countOf(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, db.QueryRowContext(t.Context(), query, args...).Scan(&n))
	return n
}

type runState struct {
	Status  string
	Outcome string
	EndedAt sql.NullString
	Cost    int64
	TaskID  sql.NullInt64
}

func runStateOf(t *testing.T, db *sql.DB, runID int64) runState {
	t.Helper()
	var st runState
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT status, outcome, ended_at, cost_cents, task_id FROM runs WHERE id = ?`, runID).
		Scan(&st.Status, &st.Outcome, &st.EndedAt, &st.Cost, &st.TaskID))
	return st
}

type auditRow struct {
	ActorKind    string
	ActorAgentID sql.NullInt64
	Payload      string
}

func auditOf(t *testing.T, db *sql.DB, companyID int64, eventType string) []auditRow {
	t.Helper()
	rows, err := db.QueryContext(t.Context(),
		`SELECT actor_kind, actor_agent_id, payload FROM audit_events WHERE company_id = ? AND event_type = ?`,
		companyID, eventType)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var out []auditRow
	for rows.Next() {
		var r auditRow
		require.NoError(t, rows.Scan(&r.ActorKind, &r.ActorAgentID, &r.Payload))
		out = append(out, r)
	}
	require.NoError(t, rows.Err())
	return out
}

func jobsOfKind(t *testing.T, db *sql.DB, kind string) []jobs.Job {
	t.Helper()
	rows, err := db.QueryContext(t.Context(),
		`SELECT id, kind, payload, attempts FROM jobs WHERE kind = ? ORDER BY id`, kind)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var out []jobs.Job
	for rows.Next() {
		var j jobs.Job
		require.NoError(t, rows.Scan(&j.ID, &j.Kind, &j.Payload, &j.Attempts))
		out = append(out, j)
	}
	require.NoError(t, rows.Err())
	return out
}

// wakeJob builds the jobs.Job HandleJob would be handed for a wake.
func wakeJob(w Wake) jobs.Job {
	payload, err := json.Marshal(w)
	if err != nil {
		panic(err)
	}
	return jobs.Job{Kind: jobs.KindWake, Payload: string(payload)}
}

// TestRetryRunResumesCheckpointedRun is the crash-retry-resume path: an
// interrupted run with recorded steps and a session is retried through a
// KindResume job, the same run record continues, and no second run row
// appears.
func TestRetryRunResumesCheckpointedRun(t *testing.T) {
	h := newHarness(t)
	company := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, company)
	task := seedTask(t, h.db, company, &agent.ID)
	runID := seedRun(t, h.db, company, agent.ID, &task.ID, runner.TriggerOnDemand, "interrupted")
	exec(t, h.db, `UPDATE runs SET session_id = 'sess-7' WHERE id = ?`, runID)
	for seq := 0; seq < 3; seq++ {
		exec(t, h.db, `INSERT INTO run_steps (run_id, seq, kind, detail) VALUES (?, ?, 'model', 'step')`, runID, seq)
	}

	require.NoError(t, h.svc.RetryRun(t.Context(), runID))
	resumes := jobsOfKind(t, h.db, KindResume)
	require.Len(t, resumes, 1)
	var p resumePayload
	require.NoError(t, json.Unmarshal([]byte(resumes[0].Payload), &p))
	assert.Equal(t, runID, p.RunID)
	assert.Zero(t, p.ApprovalID, "a crash retry carries no approval")

	require.NoError(t, h.svc.HandleJob(t.Context(), resumes[0]))
	require.Len(t, h.fake.specs, 1)
	assert.Equal(t, runID, h.fake.specs[0].RunID, "the resume continues the same run")
	assert.Equal(t, "sess-7", h.fake.specs[0].SessionID, "with the session context intact")
	require.Len(t, h.fake.tasks, 1)
	assert.Equal(t, task.ID, h.fake.tasks[0].ID, "the resume carries the run's task for its tools")

	assert.Equal(t, "done", runStateOf(t, h.db, runID).Status)
	assert.Equal(t, 1, countOf(t, h.db, `SELECT count(*) FROM runs WHERE agent_id = ?`, agent.ID),
		"no second run row is created")
	assert.Equal(t, 3, countOf(t, h.db, `SELECT count(*) FROM run_steps WHERE run_id = ?`, runID),
		"recorded steps are not re-recorded")
}

// TestDecideApprovalApproveResumesRun covers the approval round trip:
// the decision is recorded and audited, a continuation job is queued, and
// handling it resumes the same run carrying the decision.
func TestDecideApprovalApproveResumesRun(t *testing.T) {
	h := newHarness(t)
	company := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, company)
	task := seedTask(t, h.db, company, &agent.ID)
	runID := seedRun(t, h.db, company, agent.ID, &task.ID, runner.TriggerHeartbeat, "waiting_approval")
	approvalID := seedApproval(t, h.db, company, runID)

	require.NoError(t, h.svc.DecideApproval(t.Context(), company, approvalID, DecisionApprove, "looks good"))

	var status string
	var decidedAt sql.NullString
	require.NoError(t, h.db.QueryRowContext(t.Context(),
		`SELECT status, decided_at FROM approvals WHERE id = ?`, approvalID).Scan(&status, &decidedAt))
	assert.Equal(t, "approved", status)
	assert.True(t, decidedAt.Valid, "the decision is timestamped")

	events := auditOf(t, h.db, company, "approval.decided")
	require.Len(t, events, 1)
	assert.Equal(t, "operator", events[0].ActorKind)
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(events[0].Payload), &payload))
	assert.EqualValues(t, approvalID, payload["approval_id"])
	assert.Equal(t, "approved", payload["decision"])
	assert.Equal(t, "looks good", payload["comment"])

	resumes := jobsOfKind(t, h.db, KindResume)
	require.Len(t, resumes, 1, "an approval queues the continuation job")
	var p resumePayload
	require.NoError(t, json.Unmarshal([]byte(resumes[0].Payload), &p))
	assert.Equal(t, runID, p.RunID)
	assert.Equal(t, approvalID, p.ApprovalID)

	require.NoError(t, h.svc.HandleJob(t.Context(), resumes[0]))
	require.Len(t, h.fake.specs, 1)
	assert.Equal(t, runID, h.fake.specs[0].RunID, "the run resumes on the same record")
	assert.Contains(t, h.fake.specs[0].Message, "ship it?", "the decision carries the question")
	assert.Contains(t, h.fake.specs[0].Message, "deploy v2")
	assert.Contains(t, h.fake.specs[0].Message, "looks good")
	assert.Equal(t, "done", runStateOf(t, h.db, runID).Status)
}

// TestDecideApprovalDenyEndsRun covers the denial half: the waiting run
// ends with the denial recorded, the decision is audited, and no resume
// job is queued.
func TestDecideApprovalDenyEndsRun(t *testing.T) {
	h := newHarness(t)
	company := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, company)
	runID := seedRun(t, h.db, company, agent.ID, nil, runner.TriggerHeartbeat, "waiting_approval")
	approvalID := seedApproval(t, h.db, company, runID)

	require.NoError(t, h.svc.DecideApproval(t.Context(), company, approvalID, DecisionDeny, "no"))

	var status string
	require.NoError(t, h.db.QueryRowContext(t.Context(),
		`SELECT status FROM approvals WHERE id = ?`, approvalID).Scan(&status))
	assert.Equal(t, "denied", status)

	events := auditOf(t, h.db, company, "approval.denied")
	require.Len(t, events, 1)
	assert.Equal(t, "operator", events[0].ActorKind)

	st := runStateOf(t, h.db, runID)
	assert.Equal(t, "done", st.Status, "a denied run ends")
	assert.Contains(t, st.Outcome, "denied")
	assert.Contains(t, st.Outcome, "no", "the comment is recorded")
	assert.Empty(t, jobsOfKind(t, h.db, KindResume), "a denial queues no continuation")
	assert.Empty(t, h.fake.specs, "the runner is never called for a denial")
}

// TestAgentBudgetSkipRecordsSkippedRun covers the governance cap: an
// agent whose recorded spend reached its cap wakes into a skipped run,
// never a new running or done run.
func TestAgentBudgetSkipRecordsSkippedRun(t *testing.T) {
	h := newHarness(t)
	company := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, company)
	exec(t, h.db, `UPDATE agents SET budget_cap_cents = 100 WHERE id = ?`, agent.ID)
	spent := seedRun(t, h.db, company, agent.ID, nil, runner.TriggerHeartbeat, "done")
	exec(t, h.db, `UPDATE runs SET cost_cents = 150 WHERE id = ?`, spent)

	require.NoError(t, h.svc.HandleJob(t.Context(), wakeJob(Wake{
		CompanyID: company, AgentID: agent.ID, TriggerKind: runner.TriggerHeartbeat,
	})))

	assert.Equal(t, 1, countOf(t, h.db,
		`SELECT count(*) FROM runs WHERE agent_id = ? AND status IN ('running', 'done')`, agent.ID),
		"no new running or done run starts")
	skipped := countOf(t, h.db,
		`SELECT count(*) FROM runs WHERE agent_id = ? AND status = 'skipped'`, agent.ID)
	assert.Equal(t, 1, skipped)
	var outcome string
	var taskID sql.NullInt64
	require.NoError(t, h.db.QueryRowContext(t.Context(),
		`SELECT outcome, task_id FROM runs WHERE agent_id = ? AND status = 'skipped'`, agent.ID).
		Scan(&outcome, &taskID))
	assert.Equal(t, "budget_exhausted", outcome)
	assert.False(t, taskID.Valid, "an agent-level skip carries no task")

	events := auditOf(t, h.db, company, "run.skipped")
	require.Len(t, events, 1)
	assert.Equal(t, "agent", events[0].ActorKind)
	assert.EqualValues(t, agent.ID, events[0].ActorAgentID.Int64)
}

// TestTaskBudgetSkipCarriesTaskID covers the per-task cap on the same
// pattern: the skipped run names the task it could not run.
func TestTaskBudgetSkipCarriesTaskID(t *testing.T) {
	h := newHarness(t)
	company := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, company)
	task := seedTask(t, h.db, company, &agent.ID)
	exec(t, h.db, `UPDATE tasks SET budget_cap_cents = 50 WHERE id = ?`, task.ID)
	spent := seedRun(t, h.db, company, agent.ID, &task.ID, runner.TriggerHeartbeat, "done")
	exec(t, h.db, `UPDATE runs SET cost_cents = 60 WHERE id = ?`, spent)

	require.NoError(t, h.svc.HandleJob(t.Context(), wakeJob(Wake{
		CompanyID: company, AgentID: agent.ID, TriggerKind: runner.TriggerHeartbeat,
	})))

	assert.Empty(t, h.fake.specs, "the runner is never called for an exhausted task")
	var taskID sql.NullInt64
	var outcome string
	require.NoError(t, h.db.QueryRowContext(t.Context(),
		`SELECT task_id, outcome FROM runs WHERE status = 'skipped'`).Scan(&taskID, &outcome))
	assert.EqualValues(t, task.ID, taskID.Int64, "the skipped run carries the task")
	assert.Equal(t, "budget_exhausted", outcome)
	assert.Len(t, auditOf(t, h.db, company, "run.skipped"), 1)
}

// TestOnDemandWakeRunsAssignedWork covers the on-demand path end to end:
// Submit queues a wake job, and handling it runs the agent's assigned
// work through the runner.
func TestOnDemandWakeRunsAssignedWork(t *testing.T) {
	h := newHarness(t)
	company := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, company)
	task := seedTask(t, h.db, company, &agent.ID)

	require.NoError(t, h.svc.Submit(t.Context(), Wake{
		CompanyID: company, AgentID: agent.ID, TriggerKind: runner.TriggerOnDemand,
	}))
	wakes := jobsOfKind(t, h.db, jobs.KindWake)
	require.Len(t, wakes, 1, "Submit queues exactly one wake job")
	var w Wake
	require.NoError(t, json.Unmarshal([]byte(wakes[0].Payload), &w))
	assert.Equal(t, company, w.CompanyID)
	assert.Equal(t, agent.ID, w.AgentID)
	assert.Equal(t, runner.TriggerOnDemand, w.TriggerKind)

	require.NoError(t, h.svc.HandleJob(t.Context(), wakes[0]))
	require.Len(t, h.fake.specs, 1)
	assert.Equal(t, agent.ID, h.fake.specs[0].AgentID)
	assert.Equal(t, runner.TriggerOnDemand, h.fake.specs[0].TriggerKind)
	require.NotNil(t, h.fake.tasks[0])
	assert.Equal(t, task.ID, h.fake.tasks[0].ID, "the assigned task is what the agent wakes on")
	assert.Equal(t, task.Title, h.fake.tasks[0].Title)

	st := runStateOf(t, h.db, h.fake.results[0].RunID)
	assert.Equal(t, "done", st.Status)
	assert.EqualValues(t, task.ID, st.TaskID.Int64)
}

// TestWakeOfTerminatedAgentIsNoop covers the terminated-agent wake: the
// job succeeds without doing anything and no run row appears.
func TestWakeOfTerminatedAgentIsNoop(t *testing.T) {
	h := newHarness(t)
	company := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, company)
	require.NoError(t, orgchart.NewService(h.db).Terminate(t.Context(), company, agent.ID))

	require.NoError(t, h.svc.HandleJob(t.Context(), wakeJob(Wake{
		CompanyID: company, AgentID: agent.ID, TriggerKind: runner.TriggerHeartbeat,
	})))
	assert.Empty(t, h.fake.specs)
	assert.Zero(t, countOf(t, h.db, `SELECT count(*) FROM runs`))
}

// TestWakeOfMissingAgentRetries covers the job-retry path: an agent that
// names nothing is an error, so the engine retries the wake.
func TestWakeOfMissingAgentRetries(t *testing.T) {
	h := newHarness(t)
	company := seedCompany(t, h.db)
	err := h.svc.HandleJob(t.Context(), wakeJob(Wake{
		CompanyID: company, AgentID: 999999, TriggerKind: runner.TriggerHeartbeat,
	}))
	require.Error(t, err)
}

// TestWakeWithNoWorkIsNoop covers the heartbeat review with nothing to
// do: the wake succeeds and no run is recorded.
func TestWakeWithNoWorkIsNoop(t *testing.T) {
	h := newHarness(t)
	company := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, company)

	require.NoError(t, h.svc.HandleJob(t.Context(), wakeJob(Wake{
		CompanyID: company, AgentID: agent.ID, TriggerKind: runner.TriggerHeartbeat,
	})))
	assert.Empty(t, h.fake.specs)
	assert.Zero(t, countOf(t, h.db, `SELECT count(*) FROM runs`))
}

// TestCancelEndsWaitingRun covers the operator cancel: a waiting run is
// cancelled with a readable outcome and an audit event, and anything the
// cancel cannot apply to is ErrNotFound.
func TestCancelEndsWaitingRun(t *testing.T) {
	h := newHarness(t)
	company := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, company)
	runID := seedRun(t, h.db, company, agent.ID, nil, runner.TriggerHeartbeat, "waiting_approval")

	require.NoError(t, h.svc.Cancel(t.Context(), runID))
	st := runStateOf(t, h.db, runID)
	assert.Equal(t, "cancelled", st.Status)
	assert.Equal(t, "cancelled by operator", st.Outcome)
	assert.True(t, st.EndedAt.Valid)
	events := auditOf(t, h.db, company, "run.cancelled")
	require.Len(t, events, 1)
	assert.Equal(t, "operator", events[0].ActorKind)

	assert.ErrorIs(t, h.svc.Cancel(t.Context(), runID), ErrNotFound, "a cancelled run cannot be cancelled again")
	assert.ErrorIs(t, h.svc.Cancel(t.Context(), 999999), ErrNotFound, "a missing run is not found")
}

// TestSettleParksRunOnPendingApproval covers the approval wait: a run
// that ends with a pending approval is parked in waiting_approval and
// holds no end time while it waits.
func TestSettleParksRunOnPendingApproval(t *testing.T) {
	h := newHarness(t)
	h.fake.leaveApproval = true
	company := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, company)
	task := seedTask(t, h.db, company, &agent.ID)

	require.NoError(t, h.svc.HandleJob(t.Context(), wakeJob(Wake{
		CompanyID: company, AgentID: agent.ID, TriggerKind: runner.TriggerHeartbeat,
	})))
	require.Len(t, h.fake.specs, 1)
	st := runStateOf(t, h.db, h.fake.results[0].RunID)
	assert.Equal(t, "waiting_approval", st.Status)
	assert.False(t, st.EndedAt.Valid, "a waiting run holds no end time")
	assert.EqualValues(t, task.ID, st.TaskID.Int64, "the parked run names its task")
}

// TestResumeOfTerminatedAgentEndsRun covers the resume path's guard: a
// run whose agent has left the company is finalized, never resumed.
func TestResumeOfTerminatedAgentEndsRun(t *testing.T) {
	h := newHarness(t)
	company := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, company)
	runID := seedRun(t, h.db, company, agent.ID, nil, runner.TriggerHeartbeat, "interrupted")
	require.NoError(t, orgchart.NewService(h.db).Terminate(t.Context(), company, agent.ID))

	require.NoError(t, h.svc.RetryRun(t.Context(), runID))
	resumes := jobsOfKind(t, h.db, KindResume)
	require.Len(t, resumes, 1)
	require.NoError(t, h.svc.HandleJob(t.Context(), resumes[0]))

	assert.Empty(t, h.fake.specs, "the runner is never called")
	st := runStateOf(t, h.db, runID)
	assert.Equal(t, "done", st.Status)
	assert.Equal(t, "agent no longer active", st.Outcome)
}

// TestSchedulerWakeDefaultsToHeartbeat covers the wire compatibility
// with the jobs scheduler: a wake payload without a trigger kind (as the
// heartbeat scheduler queues) is read as a heartbeat.
func TestSchedulerWakeDefaultsToHeartbeat(t *testing.T) {
	h := newHarness(t)
	company := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, company)
	seedTask(t, h.db, company, &agent.ID)
	payload, err := json.Marshal(jobs.WakePayload{CompanyID: company, AgentID: agent.ID})
	require.NoError(t, err)

	require.NoError(t, h.svc.HandleJob(t.Context(), jobs.Job{Kind: jobs.KindWake, Payload: string(payload)}))
	require.Len(t, h.fake.specs, 1)
	assert.Equal(t, runner.TriggerHeartbeat, h.fake.specs[0].TriggerKind)
}

// TestHandleJobRejectsBadJobs covers the dispatch guards: an unknown
// kind, a malformed payload, a missing run, and a missing approval all
// fail with readable errors.
func TestHandleJobRejectsBadJobs(t *testing.T) {
	h := newHarness(t)
	company := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, company)
	runID := seedRun(t, h.db, company, agent.ID, nil, runner.TriggerHeartbeat, "interrupted")

	missingApproval, err := json.Marshal(resumePayload{RunID: runID, ApprovalID: 999999})
	require.NoError(t, err)
	missingRun, err := json.Marshal(resumePayload{RunID: 999999})
	require.NoError(t, err)

	tests := []struct {
		name  string
		job   jobs.Job
		check func(error)
	}{
		{name: "unknown kind", job: jobs.Job{Kind: "nope", Payload: "{}"}},
		{name: "malformed wake payload", job: jobs.Job{Kind: jobs.KindWake, Payload: "{"}},
		{name: "malformed resume payload", job: jobs.Job{Kind: KindResume, Payload: "{"}},
		{name: "missing run", job: jobs.Job{Kind: KindResume, Payload: string(missingRun)},
			check: func(err error) { assert.ErrorIs(t, err, ErrNotFound) }},
		{name: "missing approval", job: jobs.Job{Kind: KindResume, Payload: string(missingApproval)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := h.svc.HandleJob(t.Context(), tt.job)
			require.Error(t, err)
			if tt.check != nil {
				tt.check(err)
			}
		})
	}
	assert.Empty(t, h.fake.specs, "no bad job reaches the runner")
}

// TestDecideApprovalGuards covers the decision guards: a missing
// approval, an unknown decision, and an approval already decided all
// fail, and none of them touch the run or the queue.
func TestDecideApprovalGuards(t *testing.T) {
	h := newHarness(t)
	company := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, company)
	runID := seedRun(t, h.db, company, agent.ID, nil, runner.TriggerHeartbeat, "waiting_approval")
	approvalID := seedApproval(t, h.db, company, runID)
	exec(t, h.db, `UPDATE approvals SET status = 'denied' WHERE id = ?`, approvalID)

	assert.ErrorIs(t, h.svc.DecideApproval(t.Context(), company, 999999, DecisionApprove, ""), ErrNotFound)
	require.Error(t, h.svc.DecideApproval(t.Context(), company, approvalID, Decision("maybe"), ""))
	require.Error(t, h.svc.DecideApproval(t.Context(), company, approvalID, DecisionDeny, ""),
		"an approval that is not pending cannot be decided again")
	assert.Empty(t, jobsOfKind(t, h.db, KindResume))
	assert.Equal(t, "waiting_approval", runStateOf(t, h.db, runID).Status, "a rejected decision parks nothing")
}

// TestDecideApprovalConcurrentDoubleDecide covers the race the status
// guard closes: two decides on one approval — a double-click across two
// tabs — yield exactly one decision and exactly one continuation.
func TestDecideApprovalConcurrentDoubleDecide(t *testing.T) {
	h := newHarness(t)
	company := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, company)
	runID := seedRun(t, h.db, company, agent.ID, nil, runner.TriggerHeartbeat, "waiting_approval")
	approvalID := seedApproval(t, h.db, company, runID)

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = h.svc.DecideApproval(t.Context(), company, approvalID, DecisionApprove, "go")
		}()
	}
	wg.Wait()

	succeeded, already := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			succeeded++
		case errors.Is(err, ErrAlreadyDecided):
			already++
		default:
			t.Errorf("unexpected decide error: %v", err)
		}
	}
	assert.Equal(t, 1, succeeded, "exactly one decide wins the status guard")
	assert.Equal(t, 1, already, "the loser is told it was already decided")
	assert.Len(t, jobsOfKind(t, h.db, KindResume), 1, "one approval queues one continuation")
}

// TestDecideApprovalCrossCompanyIsNotFound covers the company scoping:
// an approval reached through another company's path is not found, never
// decided.
func TestDecideApprovalCrossCompanyIsNotFound(t *testing.T) {
	h := newHarness(t)
	companyA := seedCompany(t, h.db)
	companyB := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, companyB)
	runID := seedRun(t, h.db, companyB, agent.ID, nil, runner.TriggerHeartbeat, "waiting_approval")
	approvalID := seedApproval(t, h.db, companyB, runID)

	assert.ErrorIs(t, h.svc.DecideApproval(t.Context(), companyA, approvalID, DecisionApprove, ""), ErrNotFound)
	var status string
	require.NoError(t, h.db.QueryRowContext(t.Context(),
		`SELECT status FROM approvals WHERE id = ?`, approvalID).Scan(&status))
	assert.Equal(t, "pending", status, "a foreign approval is untouched")
}

// TestRetryRunGuards covers the retry guards: only an interrupted run is
// retryable, and a missing run is not found.
func TestRetryRunGuards(t *testing.T) {
	h := newHarness(t)
	company := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, company)
	done := seedRun(t, h.db, company, agent.ID, nil, runner.TriggerHeartbeat, "done")

	assert.ErrorIs(t, h.svc.RetryRun(t.Context(), 999999), ErrNotFound)
	require.Error(t, h.svc.RetryRun(t.Context(), done))
	assert.Empty(t, jobsOfKind(t, h.db, KindResume), "a rejected retry queues nothing")
}

// TestResumeWithoutTaskUsesGenericMessage covers the continue prompt for
// a resumed run that carries no task.
func TestResumeWithoutTaskUsesGenericMessage(t *testing.T) {
	h := newHarness(t)
	company := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, company)
	runID := seedRun(t, h.db, company, agent.ID, nil, runner.TriggerHeartbeat, "interrupted")

	require.NoError(t, h.svc.RetryRun(t.Context(), runID))
	resumes := jobsOfKind(t, h.db, KindResume)
	require.Len(t, resumes, 1)
	require.NoError(t, h.svc.HandleJob(t.Context(), resumes[0]))
	require.Len(t, h.fake.specs, 1)
	assert.Contains(t, h.fake.specs[0].Message, "continuing from your last step")
	assert.Equal(t, runID, h.fake.specs[0].RunID)
	require.Len(t, h.fake.tasks, 1)
	assert.Nil(t, h.fake.tasks[0], "a task-less wake resumes without a task")
}

// closedService builds a Service over a closed database: every operation
// fails, exercising the paths that must fail readably instead of panicking.
func closedService(t *testing.T) *Service {
	t.Helper()
	db, err := store.Open(t.Context(), t.TempDir())
	require.NoError(t, err)
	require.NoError(t, db.Close())
	return New(db, jobs.New(db), &fakeRunner{})
}

// brokenEngineService builds a Service whose reads work but whose job
// engine cannot enqueue: the paths that queue work fail visibly instead
// of silently dropping it. (An approval's continuation now joins the
// decision's transaction, so it cannot fail through a broken engine.)
func brokenEngineService(t *testing.T, db *sql.DB, fake *fakeRunner) *Service {
	t.Helper()
	closed, err := store.Open(t.Context(), t.TempDir())
	require.NoError(t, err)
	require.NoError(t, closed.Close())
	return New(db, jobs.New(closed), fake)
}

// blockRunWrites installs a trigger that aborts run updates matching
// when (a SQL WHEN clause, or empty for every update), so a test can
// force the runtime's write paths to fail against a real database error.
func blockRunWrites(t *testing.T, db *sql.DB, when string) {
	t.Helper()
	exec(t, db, `CREATE TRIGGER fail_run_write BEFORE UPDATE ON runs `+when+`
		BEGIN SELECT RAISE(ABORT, 'run update blocked'); END`)
}

// TestServiceFailsReadablyOnClosedDatabase covers every entry point
// against a closed database: each fails with an error and nothing hangs.
func TestServiceFailsReadablyOnClosedDatabase(t *testing.T) {
	svc := closedService(t)
	ctx := t.Context()
	require.Error(t, svc.Submit(ctx, Wake{CompanyID: 1, AgentID: 1}))
	require.Error(t, svc.Cancel(ctx, 1))
	require.Error(t, svc.DecideApproval(ctx, 1, 1, DecisionApprove, ""))
	require.Error(t, svc.RetryRun(ctx, 1))
	payload, err := json.Marshal(resumePayload{RunID: 1})
	require.NoError(t, err)
	require.Error(t, svc.HandleJob(ctx, jobs.Job{Kind: KindResume, Payload: string(payload)}))
	require.Error(t, svc.HandleJob(ctx, wakeJob(Wake{CompanyID: 1, AgentID: 1})))
}

// TestDecideApprovalApproveRollsBackWhenResumeCannotBeQueued covers the
// atomicity guarantee: the continuation queues inside the decision's
// transaction, so when it cannot be enqueued the decision rolls back with
// it — the approval stays pending, unaudited, and the caller learns.
func TestDecideApprovalApproveRollsBackWhenResumeCannotBeQueued(t *testing.T) {
	h := newHarness(t)
	company := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, company)
	runID := seedRun(t, h.db, company, agent.ID, nil, runner.TriggerHeartbeat, "waiting_approval")
	approvalID := seedApproval(t, h.db, company, runID)
	exec(t, h.db, `CREATE TRIGGER fail_job_insert BEFORE INSERT ON jobs
		BEGIN SELECT RAISE(ABORT, 'job insert blocked'); END`)

	require.Error(t, h.svc.DecideApproval(t.Context(), company, approvalID, DecisionApprove, ""))

	var status string
	require.NoError(t, h.db.QueryRowContext(t.Context(),
		`SELECT status FROM approvals WHERE id = ?`, approvalID).Scan(&status))
	assert.Equal(t, "pending", status, "the decision rolled back with its continuation")
	assert.Empty(t, auditOf(t, h.db, company, "approval.decided"))
	assert.Empty(t, jobsOfKind(t, h.db, KindResume))
}

// TestRetryRunFailsWhenResumeCannotBeQueued covers the queue failure on
// retry: the interrupted run is untouched and no job is recorded.
func TestRetryRunFailsWhenResumeCannotBeQueued(t *testing.T) {
	h := newHarness(t)
	company := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, company)
	runID := seedRun(t, h.db, company, agent.ID, nil, runner.TriggerHeartbeat, "interrupted")

	svc := brokenEngineService(t, h.db, h.fake)
	require.Error(t, svc.RetryRun(t.Context(), runID))
	assert.Equal(t, "interrupted", runStateOf(t, h.db, runID).Status)
	assert.Empty(t, jobsOfKind(t, h.db, KindResume))
}

// TestWakeFailsWhenRunnerFails covers a provider failure mid-wake: the
// error reaches the job handler so the engine retries the wake.
func TestWakeFailsWhenRunnerFails(t *testing.T) {
	h := newHarness(t)
	h.fake.err = errors.New("provider down")
	company := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, company)
	seedTask(t, h.db, company, &agent.ID)

	require.Error(t, h.svc.HandleJob(t.Context(), wakeJob(Wake{
		CompanyID: company, AgentID: agent.ID, TriggerKind: runner.TriggerHeartbeat,
	})))
}

// TestResumeFailsWhenRunnerFails covers the same provider failure on the
// resume path.
func TestResumeFailsWhenRunnerFails(t *testing.T) {
	h := newHarness(t)
	h.fake.err = errors.New("provider down")
	company := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, company)
	runID := seedRun(t, h.db, company, agent.ID, nil, runner.TriggerHeartbeat, "interrupted")

	require.NoError(t, h.svc.RetryRun(t.Context(), runID))
	resumes := jobsOfKind(t, h.db, KindResume)
	require.Len(t, resumes, 1)
	require.Error(t, h.svc.HandleJob(t.Context(), resumes[0]))
	assert.Equal(t, "interrupted", runStateOf(t, h.db, runID).Status, "the run is left for another retry")
}

// TestCancelFailsWhenRunUpdateIsBlocked covers a database error on the
// cancellation: nothing changes, no audit event lands, and the rollback
// keeps the pair atomic.
func TestCancelFailsWhenRunUpdateIsBlocked(t *testing.T) {
	h := newHarness(t)
	company := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, company)
	runID := seedRun(t, h.db, company, agent.ID, nil, runner.TriggerHeartbeat, "waiting_approval")
	blockRunWrites(t, h.db, "")

	require.Error(t, h.svc.Cancel(t.Context(), runID))
	assert.Equal(t, "waiting_approval", runStateOf(t, h.db, runID).Status)
	assert.Empty(t, auditOf(t, h.db, company, "run.cancelled"))
}

// TestDenialRollsBackWhenRunEndCannotBeRecorded covers the denial whose
// run end hits a database error: decision, audit, and run end share one
// transaction, so all of it rolls back — the approval stays pending —
// and the caller learns.
func TestDenialRollsBackWhenRunEndCannotBeRecorded(t *testing.T) {
	h := newHarness(t)
	company := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, company)
	runID := seedRun(t, h.db, company, agent.ID, nil, runner.TriggerHeartbeat, "waiting_approval")
	approvalID := seedApproval(t, h.db, company, runID)
	blockRunWrites(t, h.db, "")

	require.Error(t, h.svc.DecideApproval(t.Context(), company, approvalID, DecisionDeny, "no"))

	var status string
	require.NoError(t, h.db.QueryRowContext(t.Context(),
		`SELECT status FROM approvals WHERE id = ?`, approvalID).Scan(&status))
	assert.Equal(t, "pending", status, "the denial rolled back with the run end")
	assert.Empty(t, auditOf(t, h.db, company, "approval.denied"))
	assert.Equal(t, "waiting_approval", runStateOf(t, h.db, runID).Status, "the run did not move")
}

// TestDecideApprovalFailsWhenApprovalUpdateIsBlocked covers a database
// error inside the decision transaction: the whole transaction rolls
// back, leaving the approval pending, unaudited, and unqueued.
func TestDecideApprovalFailsWhenApprovalUpdateIsBlocked(t *testing.T) {
	h := newHarness(t)
	company := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, company)
	runID := seedRun(t, h.db, company, agent.ID, nil, runner.TriggerHeartbeat, "waiting_approval")
	approvalID := seedApproval(t, h.db, company, runID)
	exec(t, h.db, `CREATE TRIGGER fail_approval_update BEFORE UPDATE ON approvals
		BEGIN SELECT RAISE(ABORT, 'approval update blocked'); END`)

	require.Error(t, h.svc.DecideApproval(t.Context(), company, approvalID, DecisionApprove, ""))

	var status string
	require.NoError(t, h.db.QueryRowContext(t.Context(),
		`SELECT status FROM approvals WHERE id = ?`, approvalID).Scan(&status))
	assert.Equal(t, "pending", status, "the rolled-back decision left the approval pending")
	assert.Empty(t, auditOf(t, h.db, company, "approval.decided"))
	assert.Empty(t, jobsOfKind(t, h.db, KindResume))
	assert.Equal(t, "waiting_approval", runStateOf(t, h.db, runID).Status)
}

// TestSettleFailsWhenRunCannotBeParked covers the approval wait whose
// park update hits a database error: the failure reaches the handler.
func TestSettleFailsWhenRunCannotBeParked(t *testing.T) {
	h := newHarness(t)
	h.fake.leaveApproval = true
	company := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, company)
	seedTask(t, h.db, company, &agent.ID)
	blockRunWrites(t, h.db, `WHEN new.status = 'waiting_approval'`)

	require.Error(t, h.svc.HandleJob(t.Context(), wakeJob(Wake{
		CompanyID: company, AgentID: agent.ID, TriggerKind: runner.TriggerHeartbeat,
	})))
	require.Len(t, h.fake.results, 1)
	st := runStateOf(t, h.db, h.fake.results[0].RunID)
	assert.Equal(t, "done", st.Status, "the run kept the outcome the runner recorded")
}

// TestSkippedRunFailsWhenInsertIsBlocked covers the budget skip whose
// run insert hits a database error: no skip row lands and the handler
// fails so the wake is retried.
func TestSkippedRunFailsWhenInsertIsBlocked(t *testing.T) {
	h := newHarness(t)
	company := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, company)
	exec(t, h.db, `UPDATE agents SET budget_cap_cents = 100 WHERE id = ?`, agent.ID)
	spent := seedRun(t, h.db, company, agent.ID, nil, runner.TriggerHeartbeat, "done")
	exec(t, h.db, `UPDATE runs SET cost_cents = 150 WHERE id = ?`, spent)
	exec(t, h.db, `CREATE TRIGGER fail_run_insert BEFORE INSERT ON runs
		BEGIN SELECT RAISE(ABORT, 'run insert blocked'); END`)

	require.Error(t, h.svc.HandleJob(t.Context(), wakeJob(Wake{
		CompanyID: company, AgentID: agent.ID, TriggerKind: runner.TriggerHeartbeat,
	})))
	assert.Zero(t, countOf(t, h.db, `SELECT count(*) FROM runs WHERE status = 'skipped'`))
	assert.Empty(t, auditOf(t, h.db, company, "run.skipped"))
}

// TestResumeFinalizeFailsWhenRunUpdateIsBlocked covers the terminated
// agent's resume whose finalize update hits a database error.
func TestResumeFinalizeFailsWhenRunUpdateIsBlocked(t *testing.T) {
	h := newHarness(t)
	company := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, company)
	runID := seedRun(t, h.db, company, agent.ID, nil, runner.TriggerHeartbeat, "interrupted")
	require.NoError(t, orgchart.NewService(h.db).Terminate(t.Context(), company, agent.ID))
	blockRunWrites(t, h.db, `WHEN new.outcome = 'agent no longer active'`)

	require.NoError(t, h.svc.RetryRun(t.Context(), runID))
	resumes := jobsOfKind(t, h.db, KindResume)
	require.Len(t, resumes, 1)
	require.Error(t, h.svc.HandleJob(t.Context(), resumes[0]))
	assert.Equal(t, "interrupted", runStateOf(t, h.db, runID).Status, "the finalize failed, the run waits")
}

// TestSettleFailsWhenApprovalsAreGone covers a settle against a database
// whose approvals table no longer exists: the count query fails and the
// error reaches the handler.
func TestSettleFailsWhenApprovalsAreGone(t *testing.T) {
	h := newHarness(t)
	company := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, company)
	seedTask(t, h.db, company, &agent.ID)
	exec(t, h.db, `DROP TABLE approvals`)

	require.Error(t, h.svc.HandleJob(t.Context(), wakeJob(Wake{
		CompanyID: company, AgentID: agent.ID, TriggerKind: runner.TriggerHeartbeat,
	})))
}

// TestResumeMessageFailsWhenApprovalsAreGone covers the resume whose
// approval lookup fails against a database with no approvals table.
func TestResumeMessageFailsWhenApprovalsAreGone(t *testing.T) {
	h := newHarness(t)
	company := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, company)
	runID := seedRun(t, h.db, company, agent.ID, nil, runner.TriggerHeartbeat, "interrupted")
	exec(t, h.db, `DROP TABLE approvals`)

	payload, err := json.Marshal(resumePayload{RunID: runID, ApprovalID: 7})
	require.NoError(t, err)
	require.Error(t, h.svc.HandleJob(t.Context(), jobs.Job{Kind: KindResume, Payload: string(payload)}))
	assert.Empty(t, h.fake.specs, "the runner is never reached")
}

func TestApprovalsPendingFirstWithContext(t *testing.T) {
	h := newHarness(t)
	company := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, company)
	task := seedTask(t, h.db, company, &agent.ID)

	// An older decided approval and a newer pending one.
	decidedRun := seedRun(t, h.db, company, agent.ID, nil, runner.TriggerHeartbeat, "done")
	decided := seedApproval(t, h.db, company, decidedRun)
	exec(t, h.db, `UPDATE approvals SET status = 'approved', decided_at = datetime('now') WHERE id = ?`, decided)
	pendingRun := seedRun(t, h.db, company, agent.ID, &task.ID, runner.TriggerHeartbeat, "waiting_approval")
	pending := seedApproval(t, h.db, company, pendingRun)

	got, err := h.svc.Approvals(t.Context(), company)
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, "pending", got[0].Status, "pending approvals come first")
	assert.Equal(t, pending, got[0].ID)
	assert.Equal(t, "Aria", got[0].AgentName)
	assert.Equal(t, "Research competitors", got[0].TaskTitle)
	assert.Equal(t, task.ID, got[0].TaskID)
	assert.Equal(t, "ship it?", got[0].Question)
	assert.Equal(t, "deploy v2", got[0].ProposedAction)
	assert.Equal(t, company, got[0].CompanyID)
	assert.Equal(t, "approved", got[1].Status)
	assert.Equal(t, decided, got[1].ID)
}

func TestAgentBudgetsReportCapSpendAndExhaustion(t *testing.T) {
	h := newHarness(t)
	company := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, company)
	exec(t, h.db, `UPDATE agents SET budget_cap_cents = 100 WHERE id = ?`, agent.ID)
	spent := seedRun(t, h.db, company, agent.ID, nil, runner.TriggerHeartbeat, "done")
	exec(t, h.db, `UPDATE runs SET cost_cents = 150 WHERE id = ?`, spent)

	got, err := h.svc.AgentBudgets(t.Context(), company)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "Aria", got[0].Name)
	require.NotNil(t, got[0].CapCents)
	assert.EqualValues(t, 100, *got[0].CapCents)
	assert.EqualValues(t, 150, got[0].SpentCents)
	assert.True(t, got[0].Exhausted, "spend at or over the cap is exhausted")
}

func TestAgentBudgetsExcludesRetiredAndShowsNoCap(t *testing.T) {
	h := newHarness(t)
	company := seedCompany(t, h.db)
	seedAgent(t, h.db, company) // Aria: active, no cap
	bo, err := orgchart.NewService(h.db).Hire(t.Context(), company, "Bo", nil, orgchart.Config{
		RoleTitle: "ops", Capabilities: "x", Provider: runner.ProviderGemini, Model: "m", Instructions: "i",
	})
	require.NoError(t, err)
	exec(t, h.db, `UPDATE agents SET status = 'retired' WHERE id = ?`, bo.ID)

	got, err := h.svc.AgentBudgets(t.Context(), company)
	require.NoError(t, err)
	require.Len(t, got, 1, "retired agents are not listed")
	assert.Equal(t, "Aria", got[0].Name)
	assert.Nil(t, got[0].CapCents, "no cap set")
	assert.False(t, got[0].Exhausted)
	assert.EqualValues(t, 0, got[0].SpentCents)
}

func TestTaskBudgetsReportCapSpendAndExhaustion(t *testing.T) {
	h := newHarness(t)
	company := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, company)
	task := seedTask(t, h.db, company, &agent.ID)
	exec(t, h.db, `UPDATE tasks SET budget_cap_cents = 50 WHERE id = ?`, task.ID)
	spent := seedRun(t, h.db, company, agent.ID, &task.ID, runner.TriggerHeartbeat, "done")
	exec(t, h.db, `UPDATE runs SET cost_cents = 60 WHERE id = ?`, spent)

	got, err := h.svc.TaskBudgets(t.Context(), company)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "Research competitors", got[0].Title)
	require.NotNil(t, got[0].CapCents)
	assert.EqualValues(t, 50, *got[0].CapCents)
	assert.EqualValues(t, 60, got[0].SpentCents)
	assert.True(t, got[0].Exhausted)
}

func TestSkippedRunsListsBudgetExhaustedWithLimit(t *testing.T) {
	h := newHarness(t)
	company := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, company)
	task := seedTask(t, h.db, company, &agent.ID)

	for range 2 {
		r := seedRun(t, h.db, company, agent.ID, &task.ID, runner.TriggerHeartbeat, "skipped")
		exec(t, h.db, `UPDATE runs SET outcome = 'budget_exhausted', cost_cents = 10, ended_at = datetime('now') WHERE id = ?`, r)
	}
	done := seedRun(t, h.db, company, agent.ID, &task.ID, runner.TriggerHeartbeat, "done")
	exec(t, h.db, `UPDATE runs SET cost_cents = 5, ended_at = datetime('now') WHERE id = ?`, done)

	got, err := h.svc.SkippedRuns(t.Context(), company, 1)
	require.NoError(t, err)
	require.Len(t, got, 1, "the limit bounds the page")
	assert.Equal(t, "Aria", got[0].AgentName)
	assert.Equal(t, "Research competitors", got[0].TaskTitle)
	assert.EqualValues(t, 10, got[0].CostCents)
	assert.NotEmpty(t, got[0].EndedAt)

	all, err := h.svc.SkippedRuns(t.Context(), company, 20)
	require.NoError(t, err)
	assert.Len(t, all, 2, "only budget_exhausted runs are skipped runs")
}
