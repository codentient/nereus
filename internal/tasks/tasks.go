// Package tasks is the task capability: the domain model — work items in
// a hierarchy where every chain traces back to the company goal — and the
// service that mutates it. Creation, lifecycle, assignment, and comments
// all happen here; every mutation records its audit event in the same
// transaction (design D7). The hierarchy is kept whole at the service
// boundary: a task's parent chain must stay inside its company and end at
// the goal, and new work never grows under a cancelled parent.
package tasks

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/codentient/nereus/internal/audit"
	"github.com/codentient/nereus/internal/store"
)

// ErrNotFound is returned when a task id names nothing in scope, so
// callers can answer with a 404.
var ErrNotFound = errors.New("not found")

// ValidationError marks operator-fixable input, as opposed to a store
// failure, so callers can show the message back on a form.
type ValidationError struct {
	Msg string
}

func (e *ValidationError) Error() string { return e.Msg }

// invalid builds a validation error with a readable message.
func invalid(format string, args ...any) error {
	return &ValidationError{Msg: fmt.Sprintf(format, args...)}
}

// Status is a task's place in its lifecycle.
type Status string

const (
	// StatusTodo is queued, untouched work.
	StatusTodo Status = "todo"
	// StatusInProgress is work someone is actively doing.
	StatusInProgress Status = "in_progress"
	// StatusBlocked is work waiting on something outside it.
	StatusBlocked Status = "blocked"
	// StatusInReview is work finished by its author, awaiting review.
	StatusInReview Status = "in_review"
	// StatusDone is closed, finished work.
	StatusDone Status = "done"
	// StatusCancelled is closed, abandoned work.
	StatusCancelled Status = "cancelled"
)

// Statuses lists every lifecycle status in display order.
var Statuses = []Status{StatusTodo, StatusInProgress, StatusBlocked, StatusInReview, StatusDone, StatusCancelled}

// OpenStatuses are the states that still count as open work: attention
// and cancellation reasons around them. done and cancelled are closed.
var OpenStatuses = []string{string(StatusTodo), string(StatusInProgress), string(StatusBlocked), string(StatusInReview)}

// NeedsSubtaskChoiceError tells the caller that cancelling this task
// needs a decision about its active subtasks: the operator must choose
// whether they are cancelled too, and the choice applies to exactly the
// listed subtasks.
type NeedsSubtaskChoiceError struct {
	Subtasks []Task
}

func (e *NeedsSubtaskChoiceError) Error() string {
	return fmt.Sprintf("cancelling this task leaves %d active subtasks; choose their fate", len(e.Subtasks))
}

// Task is one unit of work: a title, a description, a place in the
// hierarchy, a lifecycle status, at most one assignee, and a flag that
// pulls it into the needs-attention view.
type Task struct {
	ID             int64
	CompanyID      int64
	ParentID       *int64
	Title          string
	Description    string
	Status         Status
	AssigneeAgent  *int64
	Operator       bool
	NeedsAttention bool
	CreatedAt      string
	UpdatedAt      string
}

// Comment is one line of a task's thread: an author and a body.
type Comment struct {
	ID          int64
	TaskID      int64
	AuthorKind  audit.ActorKind
	AuthorAgent *int64
	Body        string
	CreatedAt   string
}

// Assignee is who a task is worked by: an agent, the operator, or nobody.
type Assignee struct {
	// AgentID names an active agent of the company.
	AgentID *int64
	// Operator marks the human running the deployment as the assignee.
	Operator bool
}

// Node is one task in the board tree, with its subtasks nested under it.
type Node struct {
	Task     Task
	Children []*Node
}

// Service is the task capability: the port between the web layer and the
// store.
type Service struct {
	db *sql.DB
}

// querySource is the read surface both *sql.DB and *sql.Tx offer, so the
// checks that gate a write can run through the write's own transaction
// instead of a racy read outside it.
type querySource interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// NewService binds the service to db.
func NewService(db *sql.DB) *Service {
	return &Service{db: db}
}

// Create adds a task to the company under parentID (nil hangs it directly
// under the company goal), recording task.created in the same
// transaction. The parent chain is validated first: every ancestor must
// belong to this company and be a living task, so a broken chain fails
// with a readable error and nothing is created. kind and agentID say who
// performed the mutation — the operator, or the agent whose tool call
// created it — and are recorded with the task.created event.
func (s *Service) Create(ctx context.Context, companyID int64, parentID *int64, title, description string, kind audit.ActorKind, agentID *int64, asg *Assignee) (*Task, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return nil, invalid("a task needs a title")
	}
	if err := validateAssignee(asg); err != nil {
		return nil, err
	}
	var t Task
	err := store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		if err := s.checkCompany(ctx, tx, companyID); err != nil {
			return err
		}
		if err := s.checkParentChain(ctx, tx, companyID, parentID); err != nil {
			return err
		}
		row := tx.QueryRowContext(ctx, `
			 INSERT INTO tasks (company_id, parent_id, title, description, assignee_agent_id, assignee_is_operator)
			 VALUES (?, ?, ?, ?, ?, ?)
			 RETURNING `+taskColumns,
			companyID, parentID, title, description, assigneeAgent(asg), assigneeOperator(asg))
		if err := scanTask(row, &t); err != nil {
			return fmt.Errorf("insert task: %w", err)
		}
		return audit.Record(ctx, tx, audit.Event{
			CompanyID:    companyID,
			ActorKind:    kind,
			ActorAgentID: agentID,
			EventType:    "task.created",
			Payload: payload(map[string]any{
				"id":          t.ID,
				"title":       t.Title,
				"parent_id":   t.ParentID,
				"assignee":    assigneeName(assigneeAgent(asg), assigneeOperator(asg)),
				"description": t.Description,
			}),
		})
	})
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// Get returns one task of the company; anything else — missing or another
// company's task — is ErrNotFound, so cross-company ids answer with a 404.
func (s *Service) Get(ctx context.Context, companyID, taskID int64) (*Task, error) {
	return s.getTask(ctx, s.db, companyID, taskID)
}

// getTask reads one task through any source: the pool, or the transaction
// whose write is about to depend on what it sees.
func (s *Service) getTask(ctx context.Context, src querySource, companyID, taskID int64) (*Task, error) {
	var t Task
	row := src.QueryRowContext(ctx, taskSelect+` WHERE id = ? AND company_id = ?`, taskID, companyID)
	if err := scanTask(row, &t); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("get task: %w", err)
	}
	return &t, nil
}

// Board returns the company's tasks as a forest ordered by id, roots
// first: the task board.
func (s *Service) Board(ctx context.Context, companyID int64) ([]*Node, error) {
	tasks, err := s.All(ctx, companyID)
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]*Node, len(tasks))
	for i := range tasks {
		byID[tasks[i].ID] = &Node{Task: tasks[i]}
	}
	var roots []*Node
	for i := range tasks {
		n := byID[tasks[i].ID]
		if tasks[i].ParentID != nil {
			if parent, ok := byID[*tasks[i].ParentID]; ok {
				parent.Children = append(parent.Children, n)
				continue
			}
		}
		roots = append(roots, n)
	}
	return roots, nil
}

// All returns every task of the company ordered by id.
func (s *Service) All(ctx context.Context, companyID int64) ([]Task, error) {
	rows, err := s.db.QueryContext(ctx, taskSelect+`
		 WHERE company_id = ? ORDER BY id
		 LIMIT 1000`, // keep one page's render bounded
		companyID)
	if err != nil {
		return nil, fmt.Errorf("list tasks: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Task
	for rows.Next() {
		var t Task
		if err := scanTask(rows, &t); err != nil {
			return nil, fmt.Errorf("scan task: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// AssignedWork returns the agent's open work: tasks assigned to it whose
// status is still open, ordered by id. An agent wake works this list; done
// and cancelled tasks are closed and never wake the agent again.
func (s *Service) AssignedWork(ctx context.Context, companyID, agentID int64) ([]Task, error) {
	rows, err := s.db.QueryContext(ctx, taskSelect+`
		 WHERE company_id = ? AND assignee_agent_id = ? AND status IN (`+placeholders(len(OpenStatuses))+`)
		 ORDER BY id`,
		append([]any{companyID, agentID}, anySlice(OpenStatuses)...)...)
	if err != nil {
		return nil, fmt.Errorf("list assigned work: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Task
	for rows.Next() {
		var t Task
		if err := scanTask(rows, &t); err != nil {
			return nil, fmt.Errorf("scan task: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// WhyChain returns the task's ancestors from the top of the chain down to
// its direct parent: the path that answers "why does this exist?".
func (s *Service) WhyChain(ctx context.Context, companyID, taskID int64) ([]Task, error) {
	t, err := s.Get(ctx, companyID, taskID)
	if err != nil {
		return nil, err
	}
	var chain []Task
	visited := map[int64]bool{t.ID: true}
	for t.ParentID != nil && !visited[*t.ParentID] {
		visited[*t.ParentID] = true
		var parent Task
		row := s.db.QueryRowContext(ctx, taskSelect+`
			 WHERE id = ? AND company_id = ?`, *t.ParentID, companyID)
		if err := scanTask(row, &parent); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				// A broken chain surfaces as the break, not a crash.
				break
			}
			return nil, fmt.Errorf("walk parent chain: %w", err)
		}
		chain = append(chain, parent)
		t = &parent
	}
	// Reverse into top-down order: the chain reads goal-ward first.
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}
	return chain, nil
}

// SetStatus moves a task to a new lifecycle status, recording
// task.status_changed in the same transaction. Cancelling a task with
// active subtasks first asks: without listed subtask ids the call fails
// with NeedsSubtaskChoiceError naming them, and the operator's choice
// then applies to exactly those subtasks.
func (s *Service) SetStatus(ctx context.Context, companyID, taskID int64, to Status, subtasks []int64) error {
	if !validStatus(to) {
		return invalid("unknown status %q", to)
	}
	return store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		target, err := s.getTask(ctx, tx, companyID, taskID)
		if err != nil {
			return err
		}
		old := target.Status
		if to != StatusCancelled {
			return s.transition(ctx, tx, companyID, []int64{taskID}, map[int64]Status{taskID: old}, to)
		}
		active, err := s.activeSubtasks(ctx, tx, companyID, taskID)
		if err != nil {
			return err
		}
		ids := []int64{taskID}
		from := map[int64]Status{taskID: old}
		if subtasks != nil {
			if err := validateListed(active, subtasks); err != nil {
				return err
			}
			for _, t := range active {
				if slices.Contains(subtasks, t.ID) {
					ids = append(ids, t.ID)
					from[t.ID] = t.Status
				}
			}
		} else if len(active) > 0 {
			return &NeedsSubtaskChoiceError{Subtasks: active}
		}
		return s.transition(ctx, tx, companyID, ids, from, to)
	})
}

// transition flips the named tasks to one status in one transaction,
// recording one task.status_changed event per task. from carries the
// status each task came from for the audit payload.
func (s *Service) transition(ctx context.Context, tx *sql.Tx, companyID int64, ids []int64, from map[int64]Status, to Status) error {
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `
			 UPDATE tasks SET status = ?, updated_at = datetime('now') WHERE id = ?`,
			string(to), id); err != nil {
			return fmt.Errorf("set task status: %w", err)
		}
		if err := audit.Record(ctx, tx, audit.Event{
			CompanyID: companyID,
			ActorKind: audit.Operator,
			EventType: "task.status_changed",
			Payload: payload(map[string]any{
				"id":   id,
				"from": string(from[id]),
				"to":   string(to),
			}),
		}); err != nil {
			return err
		}
	}
	return nil
}

// Assign gives a task at most one assignee — an agent, the operator, or
// nobody — recording task.assigned in the same transaction. An explicit
// assignment clears the needs-attention flag: the operator has attended.
func (s *Service) Assign(ctx context.Context, companyID, taskID int64, asg *Assignee) error {
	if err := validateAssignee(asg); err != nil {
		return err
	}
	return store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		target, err := s.getTask(ctx, tx, companyID, taskID)
		if err != nil {
			return err
		}
		if asg != nil && asg.AgentID != nil {
			if _, err := s.activeAgent(ctx, tx, companyID, *asg.AgentID); err != nil {
				if errors.Is(err, ErrNotFound) {
					return invalid("the assignee must be an active agent of this company")
				}
				return err
			}
		}
		from := assigneeName(target.AssigneeAgent, target.Operator)
		if _, err := tx.ExecContext(ctx, `
			 UPDATE tasks SET assignee_agent_id = ?, assignee_is_operator = ?, needs_attention = 0,
			 	updated_at = datetime('now')
			 WHERE id = ?`,
			assigneeAgent(asg), assigneeOperator(asg), taskID); err != nil {
			return fmt.Errorf("assign task: %w", err)
		}
		return audit.Record(ctx, tx, audit.Event{
			CompanyID: companyID,
			ActorKind: audit.Operator,
			EventType: "task.assigned",
			Payload: payload(map[string]any{
				"task_id": taskID,
				"from":    from,
				"to":      assigneeName(assigneeAgent(asg), assigneeOperator(asg)),
			}),
		})
	})
}

// SetBudgetCap sets a task's spending cap in cents; a nil cap removes it.
// The cap is denominated in runs.cost_cents — the unit the budget check
// enforces — and the change is recorded as task.budget_cap_changed in the
// same transaction.
func (s *Service) SetBudgetCap(ctx context.Context, companyID, taskID int64, capCents *int64) error {
	if capCents != nil && *capCents < 0 {
		return invalid("a budget cap cannot be negative")
	}
	return store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		t, err := s.getTask(ctx, tx, companyID, taskID)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			 UPDATE tasks SET budget_cap_cents = ?, updated_at = datetime('now')
			 WHERE id = ?`, capCents, taskID); err != nil {
			return fmt.Errorf("set task budget cap: %w", err)
		}
		return audit.Record(ctx, tx, audit.Event{
			CompanyID: companyID,
			ActorKind: audit.Operator,
			EventType: "task.budget_cap_changed",
			Payload: payload(map[string]any{
				"task_id":   t.ID,
				"title":     t.Title,
				"cap_cents": capCents,
			}),
		})
	})
}

// AddComment posts one comment to a task's thread, recording
// task.comment_added in the same transaction. Comments are immutable:
// there is no edit or delete path, so a correction is a new comment.
func (s *Service) AddComment(ctx context.Context, companyID, taskID int64, kind audit.ActorKind, agentID *int64, body string) (*Comment, error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return nil, invalid("a comment needs a body")
	}
	switch kind {
	case audit.Operator, audit.Agent:
	default:
		return nil, invalid("unknown comment author %q", kind)
	}
	var c Comment
	err := store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := s.getTask(ctx, tx, companyID, taskID); err != nil {
			return err
		}
		if kind == audit.Agent {
			if agentID == nil {
				return invalid("an agent comment needs its author")
			}
			if _, err := s.activeAgent(ctx, tx, companyID, *agentID); err != nil {
				if errors.Is(err, ErrNotFound) {
					return invalid("the comment author must be an active agent of this company")
				}
				return err
			}
		} else if agentID != nil {
			return invalid("an operator comment must not carry an agent")
		}
		row := tx.QueryRowContext(ctx, `
			 INSERT INTO task_comments (task_id, author_kind, author_agent_id, body)
			 VALUES (?, ?, ?, ?)
			 RETURNING id, task_id, author_kind, author_agent_id, body, created_at`,
			taskID, string(kind), agentID, body)
		if err := row.Scan(&c.ID, &c.TaskID, &c.AuthorKind, &c.AuthorAgent, &c.Body, &c.CreatedAt); err != nil {
			return fmt.Errorf("insert comment: %w", err)
		}
		return audit.Record(ctx, tx, audit.Event{
			CompanyID:    companyID,
			ActorKind:    kind,
			ActorAgentID: agentID,
			EventType:    "task.comment_added",
			Payload:      payload(map[string]any{"task_id": taskID, "author": string(kind), "body": body}),
		})
	})
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// Comments returns a task's thread oldest first.
func (s *Service) Comments(ctx context.Context, companyID, taskID int64) ([]Comment, error) {
	if _, err := s.Get(ctx, companyID, taskID); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `
		 SELECT id, task_id, author_kind, author_agent_id, body, created_at
		 FROM task_comments WHERE task_id = ? ORDER BY id
		 LIMIT 1000`, // keep one page's render bounded
		taskID)
	if err != nil {
		return nil, fmt.Errorf("list comments: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Comment
	for rows.Next() {
		var c Comment
		if err := rowScan(rows, &c); err != nil {
			return nil, fmt.Errorf("scan comment: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Attention returns the tasks that need a look: the flagged ones and the
// unassigned open ones, ordered by id.
func (s *Service) Attention(ctx context.Context, companyID int64) ([]Task, error) {
	rows, err := s.db.QueryContext(ctx, taskSelect+`
		 WHERE company_id = ? AND (
		 	needs_attention = 1
		 	OR (assignee_agent_id IS NULL AND assignee_is_operator = 0 AND status IN (`+placeholders(len(OpenStatuses))+`))
		 )
		 ORDER BY id
		 LIMIT 1000`, // keep one page's render bounded
		append([]any{companyID}, anySlice(OpenStatuses)...)...)
	if err != nil {
		return nil, fmt.Errorf("list attention tasks: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Task
	for rows.Next() {
		var t Task
		if err := scanTask(rows, &t); err != nil {
			return nil, fmt.Errorf("scan task: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// Children returns the task's direct subtasks, any status, ordered by
// id: the detail page's subtask list.
func (s *Service) Children(ctx context.Context, companyID, parentID int64) ([]Task, error) {
	rows, err := s.db.QueryContext(ctx, taskSelect+`
		 WHERE parent_id = ? AND company_id = ? ORDER BY id`, parentID, companyID)
	if err != nil {
		return nil, fmt.Errorf("list subtasks: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Task
	for rows.Next() {
		var t Task
		if err := scanTask(rows, &t); err != nil {
			return nil, fmt.Errorf("scan subtask: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// activeSubtasks lists the task's subtasks that are still open work.
func (s *Service) activeSubtasks(ctx context.Context, src querySource, companyID, taskID int64) ([]Task, error) {
	rows, err := src.QueryContext(ctx, taskSelect+`
		 WHERE parent_id = ? AND company_id = ? AND status IN (`+placeholders(len(OpenStatuses))+`)
		 ORDER BY id`, append([]any{taskID, companyID}, anySlice(OpenStatuses)...)...)
	if err != nil {
		return nil, fmt.Errorf("list subtasks: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Task
	for rows.Next() {
		var t Task
		if err := scanTask(rows, &t); err != nil {
			return nil, fmt.Errorf("scan subtask: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// validateListed rejects a subtask choice naming anything that is not one
// of the listed active subtasks: the choice applies to exactly the listed
// subtasks, nothing else.
func validateListed(active []Task, listed []int64) error {
	ok := make(map[int64]bool, len(active))
	for _, t := range active {
		ok[t.ID] = true
	}
	for _, id := range listed {
		if !ok[id] {
			return invalid("subtask %d is not one of the active subtasks", id)
		}
	}
	return nil
}

// checkParentChain walks the proposed parent's ancestors: every one must
// belong to this company and be a living task, so the new task's chain
// reaches the company goal. The visited set keeps a corrupted chain from
// looping forever.
func (s *Service) checkParentChain(ctx context.Context, src querySource, companyID int64, parentID *int64) error {
	visited := map[int64]bool{}
	cur := parentID
	for cur != nil && !visited[*cur] {
		visited[*cur] = true
		var p Task
		row := src.QueryRowContext(ctx, taskSelect+` WHERE id = ?`, *cur)
		if err := scanTask(row, &p); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return invalid("the parent task does not exist")
			}
			return fmt.Errorf("get parent: %w", err)
		}
		if p.CompanyID != companyID {
			return invalid("the parent chain must stay inside this company")
		}
		if p.Status == StatusCancelled {
			return invalid("the parent task is cancelled; new work needs a living parent")
		}
		cur = p.ParentID
	}
	return nil
}

// checkCompany rejects a company that does not exist, so cross-company
// work fails before anything is written.
func (s *Service) checkCompany(ctx context.Context, src querySource, companyID int64) error {
	var exists int
	if err := src.QueryRowContext(ctx, `SELECT 1 FROM companies WHERE id = ?`, companyID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("get company: %w", err)
	}
	return nil
}

// activeAgent returns the agent as long as it is active in the company.
func (s *Service) activeAgent(ctx context.Context, src querySource, companyID, agentID int64) (int64, error) {
	var id int64
	err := src.QueryRowContext(ctx, `
		 SELECT id FROM agents WHERE id = ? AND company_id = ? AND status = 'active'`,
		agentID, companyID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return id, err
}

// validateAssignee rejects an assignee that is both an agent and the
// operator: a task has at most one assignee.
func validateAssignee(asg *Assignee) error {
	if asg != nil && asg.AgentID != nil && asg.Operator {
		return invalid("a task has at most one assignee: an agent or the operator")
	}
	return nil
}

// validStatus reports whether s is a lifecycle status.
func validStatus(s Status) bool {
	for _, v := range Statuses {
		if v == s {
			return true
		}
	}
	return false
}

// taskColumns is the shared column list for task reads and RETURNING.
const taskColumns = `id, company_id, parent_id, title, description, status,
	assignee_agent_id, assignee_is_operator, needs_attention, created_at, updated_at`

const taskSelect = `SELECT ` + taskColumns + ` FROM tasks`

// scanTask fills a Task from any row source.
func scanTask(row interface {
	Scan(dest ...any) error
}, t *Task) error {
	return row.Scan(&t.ID, &t.CompanyID, &t.ParentID, &t.Title, &t.Description, &t.Status,
		&t.AssigneeAgent, &t.Operator, &t.NeedsAttention, &t.CreatedAt, &t.UpdatedAt)
}

// rowScan fills a Comment from any row source.
func rowScan(row interface {
	Scan(dest ...any) error
}, c *Comment) error {
	return row.Scan(&c.ID, &c.TaskID, &c.AuthorKind, &c.AuthorAgent, &c.Body, &c.CreatedAt)
}

// placeholders renders ?,?,? for a count of IN-list slots.
func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// anySlice copies a []string into a []any for the driver.
func anySlice(ss []string) []any {
	out := make([]any, len(ss))
	for i, v := range ss {
		out[i] = v
	}
	return out
}

// assigneeAgent reads the agent half of an assignee; nil assignee is
// nobody, the same as no agent.
func assigneeAgent(asg *Assignee) *int64 {
	if asg == nil {
		return nil
	}
	return asg.AgentID
}

// assigneeOperator reads the operator half of an assignee.
func assigneeOperator(asg *Assignee) bool {
	return asg != nil && asg.Operator
}

// assigneeName renders an assignee for an audit payload: an agent id,
// "operator", or null for nobody.
func assigneeName(agentID *int64, operator bool) any {
	switch {
	case agentID != nil:
		return *agentID
	case operator:
		return "operator"
	default:
		return nil
	}
}

// payload marshals v to JSON for an audit event. v is always plain
// JSON-able values, so a marshal failure cannot occur; an empty payload is
// valid per the audit contract anyway.
func payload(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
