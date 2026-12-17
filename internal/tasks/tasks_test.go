package tasks

import (
	"database/sql"
	"errors"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/codentient/nereus/internal/audit"
	"github.com/codentient/nereus/internal/store"
)

func openService(t *testing.T) *Service {
	t.Helper()
	db, err := store.Open(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return NewService(db)
}

func newCompany(t *testing.T, svc *Service, name string) int64 {
	t.Helper()
	var id int64
	err := svc.db.QueryRowContext(t.Context(),
		`INSERT INTO companies (name, goal) VALUES (?, 'a goal') RETURNING id`, name).Scan(&id)
	require.NoError(t, err)
	return id
}

func hireAgent(t *testing.T, svc *Service, companyID int64, name string) int64 {
	t.Helper()
	var id int64
	err := svc.db.QueryRowContext(t.Context(), `
		 INSERT INTO agents (company_id, name, role_title, capabilities, provider, model, instructions)
		 VALUES (?, ?, 'worker', 'works tasks', 'anthropic', 'claude-sonnet-4-5', 'do the work')
		 RETURNING id`, companyID, name).Scan(&id)
	require.NoError(t, err)
	return id
}

func newTask(t *testing.T, svc *Service, companyID int64, parentID *int64, title string) *Task {
	t.Helper()
	tk, err := svc.Create(t.Context(), companyID, parentID, title, "a description", audit.Operator, nil, nil)
	require.NoError(t, err)
	return tk
}

func tasksOf(t *testing.T, svc *Service, companyID int64) []Task {
	t.Helper()
	all, err := svc.All(t.Context(), companyID)
	require.NoError(t, err)
	return all
}

func eventsOf(t *testing.T, svc *Service, companyID int64, eventType string) []string {
	t.Helper()
	rows, err := svc.db.QueryContext(t.Context(),
		`SELECT payload FROM audit_events WHERE company_id = ? AND event_type = ? ORDER BY id`,
		companyID, eventType)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var p string
		require.NoError(t, rows.Scan(&p))
		out = append(out, p)
	}
	require.NoError(t, rows.Err())
	return out
}

func TestAssignedWorkReturnsOnlyOpenAssignedTasks(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	aid := hireAgent(t, svc, cid, "Aria")

	// Open and assigned to Aria: the work a wake picks up.
	open := newTask(t, svc, cid, nil, "Open assigned")
	require.NoError(t, svc.Assign(t.Context(), cid, open.ID, &Assignee{AgentID: &aid}))

	// Assigned but closed: done tasks never wake the agent again.
	done := newTask(t, svc, cid, nil, "Done assigned")
	require.NoError(t, svc.Assign(t.Context(), cid, done.ID, &Assignee{AgentID: &aid}))
	require.NoError(t, svc.SetStatus(t.Context(), cid, done.ID, StatusDone, nil))

	// Open but assigned to someone else.
	other := hireAgent(t, svc, cid, "Bob")
	otherTask := newTask(t, svc, cid, nil, "Other agent")
	require.NoError(t, svc.Assign(t.Context(), cid, otherTask.ID, &Assignee{AgentID: &other}))

	// Open but unassigned.
	newTask(t, svc, cid, nil, "Unassigned")

	got, err := svc.AssignedWork(t.Context(), cid, aid)
	require.NoError(t, err)
	ids := make([]int64, len(got))
	for i, tk := range got {
		ids[i] = tk.ID
	}
	assert.Equal(t, []int64{open.ID}, ids, "only open tasks assigned to this agent, in id order")
}

func TestCreateTopLevelTaskUnderGoal(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")

	tk := newTask(t, svc, cid, nil, "Grow signups by 100")
	assert.NotZero(t, tk.ID)
	assert.Equal(t, cid, tk.CompanyID)
	assert.Nil(t, tk.ParentID)
	assert.Equal(t, StatusTodo, tk.Status)
	assert.False(t, tk.Operator)
	assert.Nil(t, tk.AssigneeAgent)

	events := eventsOf(t, svc, cid, "task.created")
	require.Len(t, events, 1)
	assert.Contains(t, events[0], `"title":"Grow signups by 100"`)
	assert.Contains(t, events[0], `"parent_id":null`)
}

func TestCreateSubtaskAndWhyChain(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	parent := newTask(t, svc, cid, nil, "Grow signups by 100")
	child := newTask(t, svc, cid, &parent.ID, "Draft the launch plan")
	grand := newTask(t, svc, cid, &child.ID, "Book the venue")

	chain, err := svc.WhyChain(t.Context(), cid, grand.ID)
	require.NoError(t, err)
	require.Len(t, chain, 2)
	assert.Equal(t, parent.ID, chain[0].ID)
	assert.Equal(t, child.ID, chain[1].ID)

	board, err := svc.Board(t.Context(), cid)
	require.NoError(t, err)
	require.Len(t, board, 1)
	require.Len(t, board[0].Children, 1)
	require.Len(t, board[0].Children[0].Children, 1)
	assert.Equal(t, "Book the venue", board[0].Children[0].Children[0].Task.Title)
}

func TestCreateBrokenChainRejected(t *testing.T) {
	svc := openService(t)
	acme := newCompany(t, svc, "Acme")
	globex := newCompany(t, svc, "Globex")
	foreign := newTask(t, svc, globex, nil, "Their goal work")

	tk, err := svc.Create(t.Context(), acme, &foreign.ID, "Mine", "d", audit.Operator, nil, nil)
	var ve *ValidationError
	require.ErrorAs(t, err, &ve)
	assert.Nil(t, tk)
	assert.Contains(t, ve.Msg, "parent chain")
	assert.Equal(t, ve.Msg, ve.Error())
	assert.Empty(t, tasksOf(t, svc, acme))

	// A missing parent fails the same way, and a cancelled parent refuses
	// new work.
	missing := foreign.ID + 1000
	_, err = svc.Create(t.Context(), acme, &missing, "Mine", "d", audit.Operator, nil, nil)
	require.ErrorAs(t, err, &ve)
	assert.Contains(t, ve.Msg, "does not exist")

	cancelled := newTask(t, svc, acme, nil, "Dead work")
	require.NoError(t, svc.SetStatus(t.Context(), acme, cancelled.ID, StatusCancelled, nil))
	_, err = svc.Create(t.Context(), acme, &cancelled.ID, "Mine", "d", audit.Operator, nil, nil)
	require.ErrorAs(t, err, &ve)
	assert.Contains(t, ve.Msg, "cancelled")
	assert.Len(t, tasksOf(t, svc, acme), 1)
}

// TestCreateRecordsAgentActor pins the audit actor: a task created through
// an agent's tool call is recorded as an agent action, not the operator's.
func TestCreateRecordsAgentActor(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	agentID := hireAgent(t, svc, cid, "Aria")

	tk, err := svc.Create(t.Context(), cid, nil, "T", "d", audit.Agent, &agentID, nil)
	require.NoError(t, err)
	require.NotNil(t, tk)

	var kind string
	var actorAgent sql.NullInt64
	err = svc.db.QueryRowContext(t.Context(),
		`SELECT actor_kind, actor_agent_id FROM audit_events WHERE company_id = ? AND event_type = 'task.created'`, cid).
		Scan(&kind, &actorAgent)
	require.NoError(t, err)
	assert.Equal(t, string(audit.Agent), kind)
	assert.Equal(t, agentID, actorAgent.Int64)
}

func TestCreateValidation(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	agentID := hireAgent(t, svc, cid, "Aria")

	tk, err := svc.Create(t.Context(), cid, nil, "   ", "d", audit.Operator, nil, nil)
	var ve *ValidationError
	require.ErrorAs(t, err, &ve)
	assert.Nil(t, tk)
	assert.Contains(t, ve.Msg, "title")

	both := &Assignee{AgentID: &agentID, Operator: true}
	tk, err = svc.Create(t.Context(), cid, nil, "T", "d", audit.Operator, nil, both)
	require.ErrorAs(t, err, &ve)
	assert.Nil(t, tk)
	assert.Contains(t, ve.Msg, "at most one assignee")

	tk, err = svc.Create(t.Context(), cid+999, nil, "T", "d", audit.Operator, nil, nil)
	assert.ErrorIs(t, err, ErrNotFound)
	assert.Nil(t, tk)

	// A valid assignee lands on the task.
	tk, err = svc.Create(t.Context(), cid, nil, "T", "d", audit.Operator, nil, &Assignee{AgentID: &agentID})
	require.NoError(t, err)
	require.NotNil(t, tk.AssigneeAgent)
	assert.Equal(t, agentID, *tk.AssigneeAgent)
}

func TestGetScopesToCompany(t *testing.T) {
	svc := openService(t)
	acme := newCompany(t, svc, "Acme")
	tk := newTask(t, svc, acme, nil, "T")

	got, err := svc.Get(t.Context(), acme, tk.ID)
	require.NoError(t, err)
	assert.Equal(t, tk.ID, got.ID)

	_, err = svc.Get(t.Context(), acme+999, tk.ID)
	assert.ErrorIs(t, err, ErrNotFound)

	_, err = svc.WhyChain(t.Context(), acme+999, tk.ID)
	assert.ErrorIs(t, err, ErrNotFound)

	_, err = svc.Comments(t.Context(), acme+999, tk.ID)
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestSetStatusTransitionsAudited(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	tk := newTask(t, svc, cid, nil, "T")

	require.NoError(t, svc.SetStatus(t.Context(), cid, tk.ID, StatusInProgress, nil))
	got, err := svc.Get(t.Context(), cid, tk.ID)
	require.NoError(t, err)
	assert.Equal(t, StatusInProgress, got.Status)

	require.NoError(t, svc.SetStatus(t.Context(), cid, tk.ID, StatusDone, nil))
	events := eventsOf(t, svc, cid, "task.status_changed")
	require.Len(t, events, 2)
	assert.Contains(t, events[0], `"from":"todo"`)
	assert.Contains(t, events[0], `"to":"in_progress"`)
	assert.Contains(t, events[1], `"from":"in_progress"`)
	assert.Contains(t, events[1], `"to":"done"`)

	err = svc.SetStatus(t.Context(), cid, tk.ID, "nonsense", nil)
	var ve *ValidationError
	assert.ErrorAs(t, err, &ve)

	err = svc.SetStatus(t.Context(), cid+999, tk.ID, StatusDone, nil)
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestCancelWithActiveSubtasksAsksForChoice(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	parent := newTask(t, svc, cid, nil, "Parent")
	first := newTask(t, svc, cid, &parent.ID, "First")
	second := newTask(t, svc, cid, &parent.ID, "Second")
	closed := newTask(t, svc, cid, &parent.ID, "Closed")
	require.NoError(t, svc.SetStatus(t.Context(), cid, closed.ID, StatusDone, nil))

	// Cancelling first asks: the choice names the active subtasks only.
	err := svc.SetStatus(t.Context(), cid, parent.ID, StatusCancelled, nil)
	var choice *NeedsSubtaskChoiceError
	require.ErrorAs(t, err, &choice)
	assert.Contains(t, choice.Error(), "active subtasks")
	require.Len(t, choice.Subtasks, 2)
	assert.ElementsMatch(t, []int64{first.ID, second.ID}, []int64{choice.Subtasks[0].ID, choice.Subtasks[1].ID})

	// A listing that names anything else is rejected.
	err = svc.SetStatus(t.Context(), cid, parent.ID, StatusCancelled, []int64{closed.ID})
	var ve *ValidationError
	require.ErrorAs(t, err, &ve)
	assert.Contains(t, ve.Msg, "not one of the active subtasks")

	// The choice applies to exactly the listed subtasks.
	require.NoError(t, svc.SetStatus(t.Context(), cid, parent.ID, StatusCancelled, []int64{first.ID}))
	got, err := svc.Get(t.Context(), cid, first.ID)
	require.NoError(t, err)
	assert.Equal(t, StatusCancelled, got.Status)
	got, err = svc.Get(t.Context(), cid, second.ID)
	require.NoError(t, err)
	assert.Equal(t, StatusTodo, got.Status, "unlisted subtask keeps its fate")
	got, err = svc.Get(t.Context(), cid, closed.ID)
	require.NoError(t, err)
	assert.Equal(t, StatusDone, got.Status)
	got, err = svc.Get(t.Context(), cid, parent.ID)
	require.NoError(t, err)
	assert.Equal(t, StatusCancelled, got.Status)

	events := eventsOf(t, svc, cid, "task.status_changed")
	// One event for closing the done subtask, one each for the parent and
	// the single listed subtask.
	require.Len(t, events, 3)
	assert.Contains(t, events[1], `"to":"cancelled"`)
	assert.Contains(t, events[2], `"to":"cancelled"`)
}

func TestCancelWithoutSubtasksIsDirect(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	parent := newTask(t, svc, cid, nil, "Parent")
	child := newTask(t, svc, cid, &parent.ID, "Child")
	require.NoError(t, svc.SetStatus(t.Context(), cid, child.ID, StatusCancelled, nil))

	// Every subtask is closed now, so cancelling the parent needs no
	// choice: an empty list means "keep them" and still cancels directly.
	require.NoError(t, svc.SetStatus(t.Context(), cid, parent.ID, StatusCancelled, []int64{}))
	got, err := svc.Get(t.Context(), cid, parent.ID)
	require.NoError(t, err)
	assert.Equal(t, StatusCancelled, got.Status)
}

func TestAssignReassignAndAttention(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	aria := hireAgent(t, svc, cid, "Aria")
	tk := newTask(t, svc, cid, nil, "T")

	// Unassigned open work needs attention.
	attention, err := svc.Attention(t.Context(), cid)
	require.NoError(t, err)
	require.Len(t, attention, 1)
	assert.Equal(t, tk.ID, attention[0].ID)

	require.NoError(t, svc.Assign(t.Context(), cid, tk.ID, &Assignee{AgentID: &aria}))
	got, err := svc.Get(t.Context(), cid, tk.ID)
	require.NoError(t, err)
	require.NotNil(t, got.AssigneeAgent)
	assert.Equal(t, aria, *got.AssigneeAgent)

	attention, err = svc.Attention(t.Context(), cid)
	require.NoError(t, err)
	assert.Empty(t, attention)

	// Reassignment to the operator is audited from the agent to operator.
	require.NoError(t, svc.Assign(t.Context(), cid, tk.ID, &Assignee{Operator: true}))
	got, err = svc.Get(t.Context(), cid, tk.ID)
	require.NoError(t, err)
	assert.True(t, got.Operator)
	assert.Nil(t, got.AssigneeAgent)

	events := eventsOf(t, svc, cid, "task.assigned")
	require.Len(t, events, 2)
	assert.Contains(t, events[0], `"from":null`)
	assert.Contains(t, events[0], `"to":`+itoa(aria))
	assert.Contains(t, events[1], `"from":`+itoa(aria))
	assert.Contains(t, events[1], `"to":"operator"`)

	// Assigning to a stranger or both at once is refused.
	other := newCompany(t, svc, "Globex")
	foreignAgent := hireAgent(t, svc, other, "Outsider")
	err = svc.Assign(t.Context(), cid, tk.ID, &Assignee{AgentID: &foreignAgent})
	var ve *ValidationError
	require.ErrorAs(t, err, &ve)
	assert.Contains(t, ve.Msg, "active agent")

	err = svc.Assign(t.Context(), cid, tk.ID, &Assignee{AgentID: &aria, Operator: true})
	require.ErrorAs(t, err, &ve)

	err = svc.Assign(t.Context(), cid+999, tk.ID, nil)
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestUnassignReturnsTaskToAttention(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	tk := newTask(t, svc, cid, nil, "T")
	require.NoError(t, svc.Assign(t.Context(), cid, tk.ID, &Assignee{Operator: true}))
	require.NoError(t, svc.Assign(t.Context(), cid, tk.ID, nil))

	attention, err := svc.Attention(t.Context(), cid)
	require.NoError(t, err)
	require.Len(t, attention, 1)
	assert.Equal(t, tk.ID, attention[0].ID)

	// Closed unassigned work does not need attention, but a flagged task
	// does whatever its status.
	require.NoError(t, svc.SetStatus(t.Context(), cid, tk.ID, StatusDone, nil))
	attention, err = svc.Attention(t.Context(), cid)
	require.NoError(t, err)
	assert.Empty(t, attention)

	_, err = svc.db.ExecContext(t.Context(), `UPDATE tasks SET needs_attention = 1 WHERE id = ?`, tk.ID)
	require.NoError(t, err)
	attention, err = svc.Attention(t.Context(), cid)
	require.NoError(t, err)
	require.Len(t, attention, 1)
	assert.True(t, attention[0].NeedsAttention)
}

func TestCommentsThreadAndAudit(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	aria := hireAgent(t, svc, cid, "Aria")
	tk := newTask(t, svc, cid, nil, "T")

	c, err := svc.AddComment(t.Context(), cid, tk.ID, audit.Operator, nil, "  Starting work.  ")
	require.NoError(t, err)
	assert.Equal(t, "Starting work.", c.Body)
	assert.Equal(t, audit.Operator, c.AuthorKind)

	_, err = svc.AddComment(t.Context(), cid, tk.ID, audit.Agent, &aria, "Halfway there.")
	require.NoError(t, err)

	comments, err := svc.Comments(t.Context(), cid, tk.ID)
	require.NoError(t, err)
	require.Len(t, comments, 2)
	assert.Equal(t, audit.Agent, comments[1].AuthorKind)
	require.NotNil(t, comments[1].AuthorAgent)
	assert.Equal(t, aria, *comments[1].AuthorAgent)

	events := eventsOf(t, svc, cid, "task.comment_added")
	require.Len(t, events, 2)
	assert.Contains(t, events[1], `"author":"agent"`)
	assert.Contains(t, events[1], `"body":"Halfway there."`)

	_, err = svc.AddComment(t.Context(), cid, tk.ID, audit.Operator, nil, "  ")
	var ve *ValidationError
	require.ErrorAs(t, err, &ve)
	assert.Contains(t, ve.Msg, "body")

	_, err = svc.AddComment(t.Context(), cid, tk.ID, "robot", nil, "hi")
	require.ErrorAs(t, err, &ve)

	_, err = svc.AddComment(t.Context(), cid, tk.ID, audit.Agent, nil, "hi")
	require.ErrorAs(t, err, &ve)
	assert.Contains(t, ve.Msg, "author")

	ghost := hireAgent(t, svc, newCompany(t, svc, "Globex"), "Ghost")
	_, err = svc.AddComment(t.Context(), cid, tk.ID, audit.Agent, &ghost, "hi")
	require.ErrorAs(t, err, &ve)
	assert.Contains(t, ve.Msg, "active agent")

	_, err = svc.AddComment(t.Context(), cid, tk.ID, audit.Operator, &aria, "hi")
	require.ErrorAs(t, err, &ve)
	assert.Contains(t, ve.Msg, "must not carry an agent")

	err = svc.SetStatus(t.Context(), cid, tk.ID+999, StatusDone, nil)
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestStoreFailuresAreErrors(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	tk := newTask(t, svc, cid, nil, "T")
	require.NoError(t, svc.db.Close())

	tk2, err := svc.Create(t.Context(), cid, nil, "T", "d", audit.Operator, nil, nil)
	assert.Error(t, err)
	assert.Nil(t, tk2)

	_, err = svc.Get(t.Context(), cid, tk.ID)
	assert.Error(t, err)
	_, err = svc.Board(t.Context(), cid)
	assert.Error(t, err)
	_, err = svc.All(t.Context(), cid)
	assert.Error(t, err)
	_, err = svc.WhyChain(t.Context(), cid, tk.ID)
	assert.Error(t, err)
	_, err = svc.Comments(t.Context(), cid, tk.ID)
	assert.Error(t, err)
	_, err = svc.Attention(t.Context(), cid)
	assert.Error(t, err)
	assert.Error(t, svc.SetStatus(t.Context(), cid, tk.ID, StatusDone, nil))
	assert.Error(t, svc.Assign(t.Context(), cid, tk.ID, nil))
	_, err = svc.AddComment(t.Context(), cid, tk.ID, audit.Operator, nil, "hi")
	assert.Error(t, err)
}

func TestTransactionRollbackOnAuditFailure(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")

	// A mid-transaction audit failure must roll the task insert back.
	_, err := svc.db.ExecContext(t.Context(), `
		 CREATE TRIGGER audit_block BEFORE INSERT ON audit_events
		 BEGIN SELECT RAISE(ABORT, 'audit blocked'); END`)
	require.NoError(t, err)

	tk, err := svc.Create(t.Context(), cid, nil, "T", "d", audit.Operator, nil, nil)
	assert.Error(t, err)
	assert.Nil(t, tk)
	assert.Empty(t, tasksOf(t, svc, cid))

	// And the same for a status change: the update rolls back too.
	_, err = svc.db.ExecContext(t.Context(), `DROP TRIGGER audit_block`)
	require.NoError(t, err)
	tk2 := newTask(t, svc, cid, nil, "U")
	_, err = svc.db.ExecContext(t.Context(), `
		 CREATE TRIGGER audit_block BEFORE INSERT ON audit_events
		 BEGIN SELECT RAISE(ABORT, 'audit blocked'); END`)
	require.NoError(t, err)
	err = svc.SetStatus(t.Context(), cid, tk2.ID, StatusDone, nil)
	assert.Error(t, err)
	got, err := svc.Get(t.Context(), cid, tk2.ID)
	require.NoError(t, err)
	assert.Equal(t, StatusTodo, got.Status)
}

// itoa renders an int64 for payload assertions.
func itoa(v int64) string {
	return strconv.FormatInt(v, 10)
}

func TestChildrenListsEverySubtask(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	parent := newTask(t, svc, cid, nil, "Parent")
	open := newTask(t, svc, cid, &parent.ID, "Open")
	closed := newTask(t, svc, cid, &parent.ID, "Closed")
	require.NoError(t, svc.SetStatus(t.Context(), cid, closed.ID, StatusDone, nil))

	kids, err := svc.Children(t.Context(), cid, parent.ID)
	require.NoError(t, err)
	require.Len(t, kids, 2)
	assert.Equal(t, open.ID, kids[0].ID)
	assert.Equal(t, closed.ID, kids[1].ID)

	// A task without subtasks has an empty list, not an error.
	kids, err = svc.Children(t.Context(), cid, open.ID)
	require.NoError(t, err)
	assert.Empty(t, kids)
}

func TestWriteFailuresRollBack(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	aria := hireAgent(t, svc, cid, "Aria")
	tk := newTask(t, svc, cid, nil, "T")

	// A failing task UPDATE aborts transitions and assignments alike.
	_, err := svc.db.ExecContext(t.Context(), `
		 CREATE TRIGGER task_block BEFORE UPDATE ON tasks
		 BEGIN SELECT RAISE(ABORT, 'task blocked'); END`)
	require.NoError(t, err)
	assert.Error(t, svc.SetStatus(t.Context(), cid, tk.ID, StatusDone, nil))
	assert.Error(t, svc.Assign(t.Context(), cid, tk.ID, &Assignee{AgentID: &aria}))

	// A failing comment insert aborts the comment and its audit event.
	_, err = svc.db.ExecContext(t.Context(), `
		 CREATE TRIGGER comment_block BEFORE INSERT ON task_comments
		 BEGIN SELECT RAISE(ABORT, 'comment blocked'); END`)
	require.NoError(t, err)
	_, err = svc.AddComment(t.Context(), cid, tk.ID, audit.Operator, nil, "hi")
	assert.Error(t, err)

	// A failing task insert leaves no task behind.
	_, err = svc.db.ExecContext(t.Context(), `
		 CREATE TRIGGER task_ins_block BEFORE INSERT ON tasks
		 BEGIN SELECT RAISE(ABORT, 'task insert blocked'); END`)
	require.NoError(t, err)
	got, err := svc.Create(t.Context(), cid, nil, "T", "d", audit.Operator, nil, nil)
	assert.Error(t, err)
	assert.Nil(t, got)
}

func TestReadFailuresAreErrors(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	tk := newTask(t, svc, cid, nil, "T")

	// A dropped thread table fails the comment query.
	_, err := svc.db.ExecContext(t.Context(), `DROP TABLE task_comments`)
	require.NoError(t, err)
	_, err = svc.Comments(t.Context(), cid, tk.ID)
	assert.Error(t, err)
}

// A create racing the cancel of its parent must not leave open work under
// a cancelled parent: the transactions serialize and each re-reads inside
// its own transaction.
func TestConcurrentCreateUnderCancelKeepsChainLiving(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	p := newTask(t, svc, cid, nil, "Parent")

	errs := make([]error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, errs[0] = svc.Create(t.Context(), cid, &p.ID, "Child", "", audit.Operator, nil, nil)
	}()
	go func() { defer wg.Done(); errs[1] = svc.SetStatus(t.Context(), cid, p.ID, StatusCancelled, nil) }()
	wg.Wait()
	for _, err := range errs {
		if err == nil {
			continue
		}
		var ve *ValidationError
		var ce *NeedsSubtaskChoiceError
		require.True(t, errors.As(err, &ve) || errors.As(err, &ce), "unexpected error %v", err)
	}

	parent, err := svc.Get(t.Context(), cid, p.ID)
	require.NoError(t, err)
	if parent.Status != StatusCancelled {
		return // the cancel never landed; an open child under a living parent is fine
	}
	var open int
	require.NoError(t, svc.db.QueryRowContext(t.Context(), `
		 SELECT count(*) FROM tasks WHERE parent_id = ? AND status IN (`+placeholders(len(OpenStatuses))+`)`,
		append([]any{p.ID}, anySlice(OpenStatuses)...)...).Scan(&open))
	assert.Equal(t, 0, open, "open work under a cancelled parent")
}

func TestSetBudgetCapSetsCapAndAudits(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	tk := newTask(t, svc, cid, nil, "Research")

	capCents := int64(1000)
	require.NoError(t, svc.SetBudgetCap(t.Context(), cid, tk.ID, &capCents))

	var stored sql.NullInt64
	require.NoError(t, svc.db.QueryRowContext(t.Context(),
		`SELECT budget_cap_cents FROM tasks WHERE id = ?`, tk.ID).Scan(&stored))
	require.True(t, stored.Valid, "the cap is stored")
	assert.EqualValues(t, 1000, stored.Int64)

	payloads := eventsOf(t, svc, cid, "task.budget_cap_changed")
	require.Len(t, payloads, 1)
	assert.Contains(t, payloads[0], `"title":"Research"`)
	assert.Contains(t, payloads[0], `"cap_cents":1000`)
}

func TestSetBudgetCapClearsCap(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	tk := newTask(t, svc, cid, nil, "Research")
	capCents := int64(1000)
	require.NoError(t, svc.SetBudgetCap(t.Context(), cid, tk.ID, &capCents))

	require.NoError(t, svc.SetBudgetCap(t.Context(), cid, tk.ID, nil))

	var stored sql.NullInt64
	require.NoError(t, svc.db.QueryRowContext(t.Context(),
		`SELECT budget_cap_cents FROM tasks WHERE id = ?`, tk.ID).Scan(&stored))
	assert.False(t, stored.Valid, "a nil cap clears the column")
}

func TestSetBudgetCapRejectsNegativeAndUnknown(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	tk := newTask(t, svc, cid, nil, "Research")
	capCents := int64(10)

	negative := int64(-5)
	var ve *ValidationError
	assert.ErrorAs(t, svc.SetBudgetCap(t.Context(), cid, tk.ID, &negative), &ve)

	assert.ErrorIs(t, svc.SetBudgetCap(t.Context(), cid, 99999, &capCents), ErrNotFound)
}
