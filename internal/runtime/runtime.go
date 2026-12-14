// Package runtime is the glue between the jobs engine and agent
// execution (design D1, D3, D4): a wake picks the agent's assigned work,
// each task runs through the Runner seam, approval waits park the run on
// persisted state and resume through continuation jobs, and budget checks
// skip wakes whose recorded spend reached a cap. Every state change and
// its audit event commit in one transaction (design D7).
//
// The run record itself belongs to the runner: runner.Run inserts the
// run, records its steps, and finalizes it. The runtime writes run rows
// only for budget skips, and moves runs between waiting_approval,
// cancelled, and the denied-done end state.
package runtime

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/codentient/nereus/internal/audit"
	"github.com/codentient/nereus/internal/events"
	"github.com/codentient/nereus/internal/jobs"
	"github.com/codentient/nereus/internal/orgchart"
	"github.com/codentient/nereus/internal/runner"
	"github.com/codentient/nereus/internal/store"
	"github.com/codentient/nereus/internal/tasks"
)

// Wake names the agent a wake job is for and what woke it. The JSON form
// is wire-compatible with jobs.WakePayload (same company_id/agent_id
// keys), so wakes queued by the heartbeat scheduler unmarshal into it;
// their TriggerKind is empty and agentRun reads them as heartbeats.
type Wake struct {
	CompanyID   int64  `json:"company_id"`
	AgentID     int64  `json:"agent_id"`
	TriggerKind string `json:"trigger_kind,omitempty"`
}

// Decision is the operator's answer to a pending approval.
type Decision string

const (
	// DecisionApprove lets the run continue.
	DecisionApprove Decision = "approved"
	// DecisionDeny ends the run.
	DecisionDeny Decision = "denied"
)

// ErrNotFound is returned when a run or approval id names nothing, or
// names something the operation cannot apply to.
var ErrNotFound = errors.New("runtime: not found")

// ErrAlreadyDecided is returned when an approval is no longer pending:
// another operator answered it, or the run moved on. The web layer turns
// it into a readable "already answered" rather than a server error.
var ErrAlreadyDecided = errors.New("runtime: already decided")

// Executor is the seam between the runtime and whatever actually
// executes wakes (design D1). v0 ships the in-process implementation on
// Service; an external backend becomes a later implementation of the
// same interface.
type Executor interface {
	// Submit queues an on-demand wake for an agent.
	Submit(ctx context.Context, w Wake) error
	// Cancel ends a run that is still running or waiting.
	Cancel(ctx context.Context, runID int64) error
}

// Jobs is the queue port the runtime needs: wakes go on it immediately,
// and an approval's continuation joins the decision's transaction so the
// two commit or roll back together. *jobs.Engine implements it.
type Jobs interface {
	// Enqueue queues a job of the given kind, available at or after
	// availableAt. It returns the job id.
	Enqueue(ctx context.Context, kind, payload string, availableAt time.Time) (int64, error)
	// EnqueueTx queues a job inside an open transaction on the same
	// database.
	EnqueueTx(ctx context.Context, tx *sql.Tx, kind, payload string, availableAt time.Time) (int64, error)
}

// KindResume is a continuation job: it resumes an existing run from its
// checkpoint, after a crash retry or an approval decision.
const KindResume = "resume"

// resumePayload is the JSON body of a KindResume job. ApprovalID is zero
// for a crash retry; the run's own task and session carry the context.
type resumePayload struct {
	RunID      int64 `json:"run_id"`
	ApprovalID int64 `json:"approval_id"`
}

// Approval is an operator-facing approval request: the question an agent
// run asked, the action it proposed, where the run sits, and how — or
// whether — the operator answered. Status is pending, approved, or
// denied; DecidedAt is empty while the request still waits.
type Approval struct {
	ID             int64
	RunID          int64
	CompanyID      int64
	Question       string
	ProposedAction string
	Status         string
	Comment        string
	CreatedAt      string
	DecidedAt      string
	// AgentName and TaskTitle place the request: the agent that asked and
	// the task its run was working, so the operator sees what it is about
	// without another query. TaskID is zero when the run had no task.
	AgentName string
	TaskTitle string
	TaskID    int64
}

// AgentBudget is one agent's spending position: its cap (nil when the
// agent has none), the spend its runs have recorded, and whether that
// spend has reached the cap. The spend uses the same query the budget
// check enforces, so the governance view never disagrees with it.
type AgentBudget struct {
	ID         int64
	Name       string
	CapCents   *int64
	SpentCents int64
	Exhausted  bool
}

// TaskBudget is one task's spending position, on the AgentBudget pattern.
type TaskBudget struct {
	ID         int64
	Title      string
	CapCents   *int64
	SpentCents int64
	Exhausted  bool
}

// SkippedRun is a wake the budget check refused to run: a run recorded
// skipped with the budget_exhausted outcome. These make the exhausted
// state visible as history, not only as a cap position.
type SkippedRun struct {
	ID        int64
	AgentName string
	TaskTitle string
	CostCents int64
	EndedAt   string
}

// Service is the runtime: it turns wakes into runs, parks and resumes
// approval waits, enforces budget caps, and records every decision.
type Service struct {
	db       *sql.DB
	jobs     Jobs
	runner   runner.Runner
	tasks    *tasks.Service
	orgchart *orgchart.Service
	// bus, when configured, receives the change announcements for the
	// runs and approvals this service commits (design D5).
	bus events.Publisher
}

var _ Executor = (*Service)(nil)

// Option customizes a Service at construction.
type Option func(*Service)

// WithEvents announces the runtime's committed changes on a change bus so
// the web layer can stream them to the browser as SSE. Without one the
// runtime works unchanged; the operator surface then refreshes on
// navigation instead of live.
func WithEvents(p events.Publisher) Option { return func(s *Service) { s.bus = p } }

// New binds the runtime to the database, the job queue that delivers
// its jobs, the runner that executes wakes, and any options.
func New(db *sql.DB, j Jobs, r runner.Runner, opts ...Option) *Service {
	s := &Service{
		db:       db,
		jobs:     j,
		runner:   r,
		tasks:    tasks.NewService(db),
		orgchart: orgchart.NewService(db),
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// publish announces committed changes on the bus, when one is configured.
// It never fails the mutation that calls it: the live feed is an
// enhancement, and a nil bus simply means no live updates.
func (s *Service) publish(companyID int64, kinds ...events.Kind) {
	if s.bus == nil {
		return
	}
	for _, k := range kinds {
		s.bus.Publish(events.Event{CompanyID: companyID, Kind: k})
	}
}

// Submit queues an on-demand wake for the agent (design D1): the wake is
// a jobs.KindWake job carrying the wake payload, available immediately.
func (s *Service) Submit(ctx context.Context, w Wake) error {
	payload, err := json.Marshal(w)
	if err != nil {
		return fmt.Errorf("runtime: marshal wake: %w", err)
	}
	if _, err := s.jobs.Enqueue(ctx, jobs.KindWake, string(payload), time.Now().UTC()); err != nil {
		return fmt.Errorf("runtime: submit wake: %w", err)
	}
	return nil
}

// Cancel ends a run the operator no longer wants: a running or waiting
// run becomes cancelled with a readable outcome. Anything else — a run
// that already ended, or no run at all — is ErrNotFound. The cancellation
// and its audit event commit together.
func (s *Service) Cancel(ctx context.Context, runID int64) error {
	var companyID int64
	if err := store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `SELECT company_id FROM runs WHERE id = ?`, runID).Scan(&companyID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("runtime: cancel run %d: %w", runID, err)
		}
		res, err := tx.ExecContext(ctx, `
			UPDATE runs SET status = 'cancelled', outcome = 'cancelled by operator', ended_at = datetime('now')
			WHERE id = ? AND status IN ('running', 'waiting_approval')`, runID)
		if err != nil {
			return fmt.Errorf("runtime: cancel run %d: %w", runID, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("runtime: cancel run %d: %w", runID, err)
		}
		if n == 0 {
			return ErrNotFound
		}
		return audit.Record(ctx, tx, audit.Event{
			CompanyID: companyID,
			ActorKind: audit.Operator,
			EventType: "run.cancelled",
		})
	}); err != nil {
		return err
	}
	s.publish(companyID, events.KindRun)
	return nil
}

// HandleJob is the jobs.Handler for the runtime's jobs: KindWake runs
// the agent's wake, KindResume continues an existing run, and any other
// kind is an error. A wake whose agent is gone returns an error so the
// engine retries it; a wake of an agent with no work is a no-op.
func (s *Service) HandleJob(ctx context.Context, job jobs.Job) error {
	switch job.Kind {
	case jobs.KindWake:
		var w Wake
		if err := json.Unmarshal([]byte(job.Payload), &w); err != nil {
			return fmt.Errorf("runtime: wake payload: %w", err)
		}
		return s.agentRun(ctx, w)
	case KindResume:
		var p resumePayload
		if err := json.Unmarshal([]byte(job.Payload), &p); err != nil {
			return fmt.Errorf("runtime: resume payload: %w", err)
		}
		return s.resume(ctx, p)
	default:
		return fmt.Errorf("runtime: unknown job kind %q", job.Kind)
	}
}

// DecideApproval records the operator's answer to a pending approval.
// The decision, its audit event, and its consequence — the run end on a
// denial, the resume job on an approval — commit in one transaction, so
// a crash cannot leave a decided approval with its run parked forever.
// The decision is guarded on status: a concurrent double-decide loses
// instead of overwriting the first or resuming twice. companyID scopes
// the lookup: an approval belonging to another company is not found.
func (s *Service) DecideApproval(ctx context.Context, companyID, approvalID int64, d Decision, comment string) error {
	if d != DecisionApprove && d != DecisionDeny {
		return fmt.Errorf("runtime: unknown decision %q", d)
	}
	var runID int64
	err := s.db.QueryRowContext(ctx,
		`SELECT run_id FROM approvals WHERE id = ? AND company_id = ?`, approvalID, companyID).
		Scan(&runID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("runtime: load approval %d: %w", approvalID, err)
	}
	eventType := "approval.decided"
	if d == DecisionDeny {
		eventType = "approval.denied"
	}
	payload, err := json.Marshal(struct {
		ApprovalID int64  `json:"approval_id"`
		Decision   string `json:"decision"`
		Comment    string `json:"comment"`
	}{approvalID, string(d), comment})
	if err != nil {
		return fmt.Errorf("runtime: marshal decision payload: %w", err)
	}
	var resume []byte
	if d == DecisionApprove {
		resume, err = json.Marshal(resumePayload{RunID: runID, ApprovalID: approvalID})
		if err != nil {
			return fmt.Errorf("runtime: marshal resume payload: %w", err)
		}
	}
	err = store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		// The status guard makes the decision atomic: a concurrent
		// double-decide loses here instead of overwriting the winner.
		res, err := tx.ExecContext(ctx,
			`UPDATE approvals SET status = ?, comment = ?, decided_at = datetime('now')
			 WHERE id = ? AND status = 'pending'`,
			string(d), comment, approvalID)
		if err != nil {
			return fmt.Errorf("runtime: decide approval %d: %w", approvalID, err)
		}
		decided, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("runtime: decide approval %d: %w", approvalID, err)
		}
		if decided == 0 {
			return fmt.Errorf("%w: approval %d is not pending", ErrAlreadyDecided, approvalID)
		}
		if err := audit.Record(ctx, tx, audit.Event{
			CompanyID: companyID,
			ActorKind: audit.Operator,
			EventType: eventType,
			Payload:   string(payload),
		}); err != nil {
			return err
		}
		if d == DecisionDeny {
			// End the waiting run; the guard keeps a late denial from
			// touching a run that already moved on.
			if _, err := tx.ExecContext(ctx,
				`UPDATE runs SET status = 'done', outcome = ?, ended_at = datetime('now')
				 WHERE id = ? AND status = 'waiting_approval'`,
				fmt.Sprintf("denied by operator: %q", comment), runID); err != nil {
				return fmt.Errorf("runtime: end run %d after denial: %w", runID, err)
			}
			return nil
		}
		// The continuation commits with the decision: a worker can only
		// ever see an approval that is durably approved.
		if _, err := s.jobs.EnqueueTx(ctx, tx, KindResume, string(resume), time.Now().UTC()); err != nil {
			return fmt.Errorf("runtime: enqueue resume for run %d: %w", runID, err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.publish(companyID, events.KindApproval, events.KindRun)
	return nil
}

// RetryRun retries a run the startup reaper marked interrupted: it queues
// the continuation job that resumes the same run record from its last
// recorded step, with the agent's session context intact. Only an
// interrupted run is retryable.
func (s *Service) RetryRun(ctx context.Context, runID int64) error {
	var status string
	err := s.db.QueryRowContext(ctx, `SELECT status FROM runs WHERE id = ?`, runID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("runtime: load run %d: %w", runID, err)
	}
	if status != "interrupted" {
		return fmt.Errorf("runtime: run %d is %s, not interrupted", runID, status)
	}
	payload, err := json.Marshal(resumePayload{RunID: runID})
	if err != nil {
		return fmt.Errorf("runtime: marshal resume payload for run %d: %w", runID, err)
	}
	if _, err := s.jobs.Enqueue(ctx, KindResume, string(payload), time.Now().UTC()); err != nil {
		return fmt.Errorf("runtime: enqueue retry for run %d: %w", runID, err)
	}
	return nil
}

// agentRun is one wake: it verifies the agent still works, checks the
// agent's budget, and runs each assigned task. A terminated agent or an
// agent with no open work is a no-op; an exhausted budget records a
// skipped run instead.
func (s *Service) agentRun(ctx context.Context, w Wake) error {
	agent, err := s.orgchart.GetAgent(ctx, w.CompanyID, w.AgentID)
	if err != nil {
		return err
	}
	if agent.Status != orgchart.StatusActive {
		return nil
	}
	if w.TriggerKind == "" {
		// A scheduler-queued wake carries no trigger kind: a due
		// heartbeat schedule IS a heartbeat.
		w.TriggerKind = runner.TriggerHeartbeat
	}
	exhausted, err := s.agentBudgetExhausted(ctx, w.AgentID)
	if err != nil {
		return err
	}
	if exhausted {
		return s.recordSkipped(ctx, w.CompanyID, w.AgentID, nil, w.TriggerKind)
	}
	work, err := s.tasks.AssignedWork(ctx, w.CompanyID, w.AgentID)
	if err != nil {
		return err
	}
	for _, task := range work {
		if err := s.taskRun(ctx, agent, task, w.TriggerKind); err != nil {
			return err
		}
	}
	return nil
}

// taskRun runs one assigned task through the runner: its own budget cap
// first, then the run itself. A pending approval the run leaves behind
// parks it in waiting_approval.
func (s *Service) taskRun(ctx context.Context, agent *orgchart.Agent, task tasks.Task, trigger string) error {
	exhausted, err := s.taskBudgetExhausted(ctx, task.ID)
	if err != nil {
		return err
	}
	if exhausted {
		return s.recordSkipped(ctx, agent.CompanyID, agent.ID, &task.ID, trigger)
	}
	spec := runner.Spec{
		CompanyID:    agent.CompanyID,
		AgentID:      agent.ID,
		Name:         agent.Name,
		Instructions: agent.Instructions,
		Provider:     agent.Provider,
		Model:        agent.Model,
		TriggerKind:  trigger,
	}
	res, err := s.runner.Run(ctx, spec, &runner.Task{ID: task.ID, Title: task.Title, Description: task.Description})
	if err != nil {
		return err
	}
	if err := s.settle(ctx, res); err != nil {
		return err
	}
	s.publish(agent.CompanyID, events.KindRun, events.KindTask)
	return nil
}

// settle parks a run that ended with a pending approval: the run holds
// no compute while it waits, its persisted record is the wait state, and
// the approval decision resumes it.
func (s *Service) settle(ctx context.Context, res runner.Result) error {
	var pending int
	err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FROM approvals WHERE run_id = ? AND status = 'pending'`, res.RunID).Scan(&pending)
	if err != nil {
		return fmt.Errorf("runtime: check approvals for run %d: %w", res.RunID, err)
	}
	if pending == 0 {
		return nil
	}
	if _, err := s.db.ExecContext(ctx,
		`UPDATE runs SET status = 'waiting_approval', ended_at = NULL WHERE id = ?`, res.RunID); err != nil {
		return fmt.Errorf("runtime: park run %d waiting for approval: %w", res.RunID, err)
	}
	return nil
}

// resume continues an existing run from its checkpoint: a crash retry or
// an approval decision carries the same run record and session forward.
// A terminated agent ends the run instead — there is nobody to resume.
func (s *Service) resume(ctx context.Context, p resumePayload) error {
	var companyID, agentID int64
	var taskID sql.NullInt64
	var sessionID, trigger string
	err := s.db.QueryRowContext(ctx,
		`SELECT company_id, agent_id, task_id, session_id, trigger_kind FROM runs WHERE id = ?`, p.RunID).
		Scan(&companyID, &agentID, &taskID, &sessionID, &trigger)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("runtime: resume run %d: %w", p.RunID, ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("runtime: load run %d: %w", p.RunID, err)
	}
	agent, err := s.orgchart.GetAgent(ctx, companyID, agentID)
	if err != nil {
		return err
	}
	if agent.Status != orgchart.StatusActive {
		if _, err := s.db.ExecContext(ctx, `
			UPDATE runs SET status = 'done', outcome = 'agent no longer active', ended_at = datetime('now')
			WHERE id = ?`, p.RunID); err != nil {
			return fmt.Errorf("runtime: finalize run %d: %w", p.RunID, err)
		}
		s.publish(companyID, events.KindRun)
		return nil
	}
	message, err := s.resumeMessage(ctx, p, taskID)
	if err != nil {
		return err
	}
	spec := runner.Spec{
		CompanyID:    companyID,
		AgentID:      agentID,
		Name:         agent.Name,
		Instructions: agent.Instructions,
		Provider:     agent.Provider,
		Model:        agent.Model,
		SessionID:    sessionID,
		RunID:        p.RunID,
		TriggerKind:  trigger,
		Message:      message,
	}
	// A resumed task run carries its task so the runner's tools keep their
	// task context; the task is loaded from the run's record. A task-less
	// wake resumes without one.
	var runTask *runner.Task
	if taskID.Valid {
		tk, err := s.tasks.Get(ctx, companyID, taskID.Int64)
		if err != nil {
			return fmt.Errorf("runtime: resume run %d: load task %d: %w", p.RunID, taskID.Int64, err)
		}
		runTask = &runner.Task{ID: tk.ID, Title: tk.Title, Description: tk.Description}
	}
	res, err := s.runner.Run(ctx, spec, runTask)
	if err != nil {
		return err
	}
	if err := s.settle(ctx, res); err != nil {
		return err
	}
	s.publish(companyID, events.KindRun, events.KindTask)
	return nil
}

// resumeMessage renders the user message a resumed run carries: the
// operator's approval decision, or a plain continue prompt from the last
// recorded step.
func (s *Service) resumeMessage(ctx context.Context, p resumePayload, taskID sql.NullInt64) (string, error) {
	if p.ApprovalID == 0 {
		if taskID.Valid {
			return fmt.Sprintf("Resume task %d, continuing from your last step.", taskID.Int64), nil
		}
		return "Resume your work, continuing from your last step.", nil
	}
	var question, proposed, comment string
	err := s.db.QueryRowContext(ctx,
		`SELECT question, proposed_action, comment FROM approvals WHERE id = ?`, p.ApprovalID).
		Scan(&question, &proposed, &comment)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("runtime: resume run %d: approval %d: %w", p.RunID, p.ApprovalID, ErrNotFound)
	}
	if err != nil {
		return "", fmt.Errorf("runtime: load approval %d: %w", p.ApprovalID, err)
	}
	return fmt.Sprintf("The operator approved your request: %s. Proposed: %s. %s Continue.", question, proposed, comment), nil
}

// agentBudgetExhausted reports whether the agent's recorded spend has
// reached its cap. Caps are denominated in runs.cost_cents (governance
// spec); a NULL cap means the agent is never budget-exhausted.
func (s *Service) agentBudgetExhausted(ctx context.Context, agentID int64) (bool, error) {
	return s.budgetExhausted(ctx,
		`SELECT budget_cap_cents FROM agents WHERE id = ?`,
		`SELECT COALESCE(SUM(cost_cents), 0) FROM runs WHERE agent_id = ?`,
		agentID)
}

// taskBudgetExhausted reports whether a task's recorded spend has reached
// its cap, on the same pattern as the agent cap.
func (s *Service) taskBudgetExhausted(ctx context.Context, taskID int64) (bool, error) {
	return s.budgetExhausted(ctx,
		`SELECT budget_cap_cents FROM tasks WHERE id = ?`,
		`SELECT COALESCE(SUM(cost_cents), 0) FROM runs WHERE task_id = ?`,
		taskID)
}

// budgetExhausted reads a cap and the recorded spend through single-row
// queries: the pool holds one connection, so no rows are left open
// between queries.
func (s *Service) budgetExhausted(ctx context.Context, capQuery, spendQuery string, id int64) (bool, error) {
	var cap sql.NullInt64
	if err := s.db.QueryRowContext(ctx, capQuery, id).Scan(&cap); err != nil {
		return false, fmt.Errorf("runtime: read budget cap %d: %w", id, err)
	}
	if !cap.Valid {
		return false, nil
	}
	var spent int64
	if err := s.db.QueryRowContext(ctx, spendQuery, id).Scan(&spent); err != nil {
		return false, fmt.Errorf("runtime: read recorded spend %d: %w", id, err)
	}
	return spent >= cap.Int64, nil
}

// recordSkipped writes the budget skip: a run row with status 'skipped'
// and the budget_exhausted outcome, plus the audit event, in one
// transaction. The runner never sees a skipped wake.
func (s *Service) recordSkipped(ctx context.Context, companyID, agentID int64, taskID *int64, trigger string) error {
	if err := store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO runs (company_id, agent_id, task_id, trigger_kind, status, outcome, ended_at)
			VALUES (?, ?, ?, ?, 'skipped', 'budget_exhausted', datetime('now'))`,
			companyID, agentID, taskID, trigger); err != nil {
			return fmt.Errorf("runtime: record skipped run: %w", err)
		}
		return audit.Record(ctx, tx, audit.Event{
			CompanyID:    companyID,
			ActorKind:    audit.Agent,
			ActorAgentID: &agentID,
			EventType:    "run.skipped",
		})
	}); err != nil {
		return err
	}
	s.publish(companyID, events.KindRun)
	return nil
}

// Approvals returns the company's approval requests for the governance
// view: the pending ones first — the waiting-on-you list — then the
// decided ones most recent first. Each carries the agent and task its run
// belongs to, so a request reads in context without another query.
func (s *Service) Approvals(ctx context.Context, companyID int64) ([]Approval, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT ap.id, ap.run_id, ap.company_id, ap.question, ap.proposed_action,
		       ap.status, ap.comment, ap.created_at, COALESCE(ap.decided_at, ''),
		       ag.name, COALESCE(tk.title, ''), COALESCE(r.task_id, 0)
		FROM approvals ap
		JOIN runs r ON r.id = ap.run_id
		JOIN agents ag ON ag.id = r.agent_id
		LEFT JOIN tasks tk ON tk.id = r.task_id
		WHERE ap.company_id = ?
		ORDER BY (ap.status = 'pending') DESC, ap.created_at DESC, ap.id DESC
		LIMIT 1000`, // keep one page's render bounded
		companyID)
	if err != nil {
		return nil, fmt.Errorf("runtime: list approvals: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Approval
	for rows.Next() {
		var a Approval
		if err := rows.Scan(&a.ID, &a.RunID, &a.CompanyID, &a.Question, &a.ProposedAction,
			&a.Status, &a.Comment, &a.CreatedAt, &a.DecidedAt, &a.AgentName, &a.TaskTitle, &a.TaskID); err != nil {
			return nil, fmt.Errorf("runtime: scan approval: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// AgentBudgets returns every active agent's spending position: its cap,
// the recorded spend of its runs, and whether the cap is reached. The sum
// matches the enforcement query exactly (SUM of cost_cents over the
// agent's runs), so the view and the budget check never disagree.
func (s *Service) AgentBudgets(ctx context.Context, companyID int64) ([]AgentBudget, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT a.id, a.name, a.budget_cap_cents, COALESCE(SUM(r.cost_cents), 0)
		FROM agents a
		LEFT JOIN runs r ON r.agent_id = a.id
		WHERE a.company_id = ? AND a.status = 'active'
		GROUP BY a.id, a.name, a.budget_cap_cents
		ORDER BY a.name
		LIMIT 1000`, // keep one page's render bounded
		companyID)
	if err != nil {
		return nil, fmt.Errorf("runtime: agent budgets: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []AgentBudget
	for rows.Next() {
		var b AgentBudget
		var cap sql.NullInt64
		if err := rows.Scan(&b.ID, &b.Name, &cap, &b.SpentCents); err != nil {
			return nil, fmt.Errorf("runtime: scan agent budget: %w", err)
		}
		if cap.Valid {
			c := cap.Int64
			b.CapCents = &c
			b.Exhausted = b.SpentCents >= c
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// TaskBudgets returns every task's spending position on the AgentBudgets
// pattern, the company's tasks ordered by id.
func (s *Service) TaskBudgets(ctx context.Context, companyID int64) ([]TaskBudget, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT t.id, t.title, t.budget_cap_cents, COALESCE(SUM(r.cost_cents), 0)
		FROM tasks t
		LEFT JOIN runs r ON r.task_id = t.id
		WHERE t.company_id = ?
		GROUP BY t.id, t.title, t.budget_cap_cents
		ORDER BY t.id
		LIMIT 1000`, // keep one page's render bounded
		companyID)
	if err != nil {
		return nil, fmt.Errorf("runtime: task budgets: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []TaskBudget
	for rows.Next() {
		var b TaskBudget
		var cap sql.NullInt64
		if err := rows.Scan(&b.ID, &b.Title, &cap, &b.SpentCents); err != nil {
			return nil, fmt.Errorf("runtime: scan task budget: %w", err)
		}
		if cap.Valid {
			c := cap.Int64
			b.CapCents = &c
			b.Exhausted = b.SpentCents >= c
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// SkippedRuns returns the company's budget skips — the wakes the budget
// check refused to run — newest first, up to limit. They surface the
// exhausted state as a history, not only as a cap position.
func (s *Service) SkippedRuns(ctx context.Context, companyID int64, limit int) ([]SkippedRun, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT r.id, ag.name, COALESCE(tk.title, ''), r.cost_cents, COALESCE(r.ended_at, '')
		FROM runs r
		JOIN agents ag ON ag.id = r.agent_id
		LEFT JOIN tasks tk ON tk.id = r.task_id
		WHERE r.company_id = ? AND r.outcome = 'budget_exhausted'
		ORDER BY r.id DESC
		LIMIT ?`,
		companyID, limit)
	if err != nil {
		return nil, fmt.Errorf("runtime: skipped runs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []SkippedRun
	for rows.Next() {
		var sr SkippedRun
		if err := rows.Scan(&sr.ID, &sr.AgentName, &sr.TaskTitle, &sr.CostCents, &sr.EndedAt); err != nil {
			return nil, fmt.Errorf("runtime: scan skipped run: %w", err)
		}
		out = append(out, sr)
	}
	return out, rows.Err()
}
