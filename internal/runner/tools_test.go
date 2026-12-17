package runner

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/codentient/nereus/internal/audit"
	"github.com/codentient/nereus/internal/store"
	"github.com/codentient/nereus/internal/tasks"
)

// seedRunner creates the company, agent, task, and run the tools act on.
func seedRunner(t *testing.T) (*sql.DB, *tasks.Service, int64, int64, int64, int64) {
	t.Helper()
	db, err := store.Open(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	var companyID, agentID int64
	require.NoError(t, db.QueryRowContext(t.Context(),
		`INSERT INTO companies (name, goal) VALUES ('Acme', 'a goal') RETURNING id`).Scan(&companyID))
	require.NoError(t, db.QueryRowContext(t.Context(), `
		INSERT INTO agents (company_id, name, role_title, provider, model, instructions)
		VALUES (?, 'Aria', 'research analyst', 'anthropic', 'claude-sonnet-4-5', 'verify claims')
		RETURNING id`, companyID).Scan(&agentID))

	tasks := tasks.NewService(db)
	tk, err := tasks.Create(t.Context(), companyID, nil, "Research the market", "a description", audit.Operator, nil, nil)
	require.NoError(t, err)

	// approvals.run_id is a foreign key: the tools' run must exist.
	var runID int64
	require.NoError(t, db.QueryRowContext(t.Context(), `
		INSERT INTO runs (company_id, agent_id, trigger_kind) VALUES (?, ?, 'on_demand') RETURNING id`,
		companyID, agentID).Scan(&runID))
	return db, tasks, companyID, agentID, tk.ID, runID
}

func testToolContext(t *testing.T) (*toolContext, int64) {
	t.Helper()
	db, svc, companyID, agentID, taskID, runID := seedRunner(t)
	tc := &toolContext{db: db, tasks: svc, companyID: companyID, agentID: agentID, runID: runID, taskID: taskID}
	return tc, taskID
}

func countAudit(t *testing.T, db *sql.DB, eventType string) int {
	t.Helper()
	var n int
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT count(*) FROM audit_events WHERE event_type = ?`, eventType).Scan(&n))
	return n
}

func TestToolsPostComment(t *testing.T) {
	tc, _ := testToolContext(t)

	res, err := tc.postComment(t.Context(), postCommentArgs{Body: "found the sources"})
	require.NoError(t, err)
	assert.Equal(t, "posted", res.Status)

	var body string
	require.NoError(t, tc.db.QueryRowContext(t.Context(),
		`SELECT body FROM task_comments WHERE id = ?`, res.CommentID).Scan(&body))
	assert.Equal(t, "found the sources", body)
	assert.Equal(t, 1, countAudit(t, tc.db, "task.comment_added"))
}

func TestToolsRequireATask(t *testing.T) {
	tc, _ := testToolContext(t)
	tc.taskID = 0

	_, err := tc.postComment(t.Context(), postCommentArgs{Body: "hello"})
	assert.ErrorContains(t, err, "no task to comment on")
	_, err = tc.createSubtask(t.Context(), createSubtaskArgs{Title: "x"})
	assert.ErrorContains(t, err, "no parent task")
}

func TestToolsCreateSubtask(t *testing.T) {
	tc, taskID := testToolContext(t)

	res, err := tc.createSubtask(t.Context(), createSubtaskArgs{Title: "Gather sources", Description: "five each"})
	require.NoError(t, err)
	assert.Equal(t, "created", res.Status)
	assert.True(t, res.Unassigned)

	var parent sql.NullInt64
	var title string
	require.NoError(t, tc.db.QueryRowContext(t.Context(),
		`SELECT parent_id, title FROM tasks WHERE id = ?`, res.TaskID).Scan(&parent, &title))
	assert.Equal(t, taskID, parent.Int64)
	assert.Equal(t, "Gather sources", title)
	// The seed task and the subtask each audit a creation.
	assert.Equal(t, 2, countAudit(t, tc.db, "task.created"))
}

func TestToolsRequestApproval(t *testing.T) {
	tc, _ := testToolContext(t)

	res, err := tc.requestApproval(t.Context(), requestApprovalArgs{
		Question:       "Spend $50 on data?",
		ProposedAction: "buy the dataset",
	})
	require.NoError(t, err)
	assert.Equal(t, "pending", res.Status)

	var question, status string
	require.NoError(t, tc.db.QueryRowContext(t.Context(),
		`SELECT question, status FROM approvals WHERE id = ?`, res.ApprovalID).Scan(&question, &status))
	assert.Equal(t, "Spend $50 on data?", question)
	assert.Equal(t, "pending", status)
	assert.Equal(t, 1, countAudit(t, tc.db, "approval.requested"))
}

func TestToolsRecordLedger(t *testing.T) {
	tc, _ := testToolContext(t)

	res, err := tc.recordLedger(t.Context(), ledgerArgs{
		Kind: "data purchase", AmountCents: 5000, Description: "market dataset",
	})
	require.NoError(t, err)
	assert.Equal(t, "recorded", res.Status)
	assert.Equal(t, int64(5000), res.AmountCents)

	var kind string
	var amount int64
	require.NoError(t, tc.db.QueryRowContext(t.Context(),
		`SELECT kind, amount_cents FROM ledger_entries WHERE id = ?`, res.EntryID).Scan(&kind, &amount))
	assert.Equal(t, "data purchase", kind)
	assert.EqualValues(t, 5000, amount)
	assert.Equal(t, 1, countAudit(t, tc.db, "ledger.entry"))

	_, err = tc.recordLedger(t.Context(), ledgerArgs{Kind: "x", Description: "zero"})
	assert.ErrorContains(t, err, "amount must not be zero")
}

func TestToolsBuildsTheV0Set(t *testing.T) {
	tc, _ := testToolContext(t)
	tools, err := tc.tools()
	require.NoError(t, err)

	var names []string
	for _, tl := range tools {
		names = append(names, tl.Name())
		assert.False(t, tl.IsLongRunning())
		assert.NotEmpty(t, tl.Description())
	}
	assert.Equal(t, []string{"post_comment", "create_subtask", "request_approval", "record_ledger_entry"}, names)
}
