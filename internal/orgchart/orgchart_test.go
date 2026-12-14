package orgchart

import (
	"database/sql"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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

func testConfig() Config {
	return Config{
		RoleTitle:    "research analyst",
		Capabilities: "researches topics when a task needs sources",
		Provider:     "anthropic",
		Model:        "claude-sonnet-4-5",
		Instructions: "Verify every claim before reporting.",
	}
}

func hire(t *testing.T, svc *Service, companyID int64, name string, managerID *int64) *Agent {
	t.Helper()
	a, err := svc.Hire(t.Context(), companyID, name, managerID, testConfig())
	require.NoError(t, err)
	return a
}

func TestHireFirstAgentAtTop(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")

	a := hire(t, svc, cid, "Aria", nil)
	assert.NotZero(t, a.ID)
	assert.Nil(t, a.ManagerID)
	assert.Equal(t, StatusActive, a.Status)

	tree, err := svc.Tree(t.Context(), cid)
	require.NoError(t, err)
	require.Len(t, tree, 1)
	assert.Equal(t, "Aria", tree[0].Agent.Name)
	assert.Empty(t, tree[0].Children)

	var eventType, payload string
	err = svc.db.QueryRowContext(t.Context(),
		`SELECT event_type, payload FROM audit_events WHERE company_id = ?`, cid).
		Scan(&eventType, &payload)
	require.NoError(t, err)
	assert.Equal(t, "agent.hired", eventType)
	assert.Contains(t, payload, `"name":"Aria"`)
	assert.Contains(t, payload, `"manager_id":null`)
}

func TestHireUnderManagerNestsTree(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	aria := hire(t, svc, cid, "Aria", nil)
	scout := hire(t, svc, cid, "Scout", &aria.ID)

	tree, err := svc.Tree(t.Context(), cid)
	require.NoError(t, err)
	require.Len(t, tree, 1)
	require.Len(t, tree[0].Children, 1)
	assert.Equal(t, "Scout", tree[0].Children[0].Agent.Name)
	assert.Equal(t, &aria.ID, scout.ManagerID)
}

func TestHireRejectsDuplicateName(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	hire(t, svc, cid, "Aria", nil)

	_, err := svc.Hire(t.Context(), cid, "  Aria  ", nil, testConfig())
	var ve *ValidationError
	assert.ErrorAs(t, err, &ve)
	assert.Contains(t, ve.Msg, "already works here")

	var count int
	require.NoError(t, svc.db.QueryRowContext(t.Context(),
		`SELECT count(*) FROM agents WHERE company_id = ?`, cid).Scan(&count))
	assert.Equal(t, 1, count)
}

func TestHireRejectsIncompleteAgents(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")

	_, err := svc.Hire(t.Context(), cid, "   ", nil, testConfig())
	assert.ErrorContains(t, err, "needs a name")

	for field, cfg := range map[string]func(Config) Config{
		"role title":   func(c Config) Config { c.RoleTitle = ""; return c },
		"capabilities": func(c Config) Config { c.Capabilities = ""; return c },
		"provider":     func(c Config) Config { c.Provider = ""; return c },
		"model":        func(c Config) Config { c.Model = ""; return c },
		"instructions": func(c Config) Config { c.Instructions = ""; return c },
	} {
		_, err := svc.Hire(t.Context(), cid, "Scout", nil, cfg(testConfig()))
		assert.ErrorContains(t, err, "needs a "+field, field)
	}

	var count int
	require.NoError(t, svc.db.QueryRowContext(t.Context(),
		`SELECT count(*) FROM agents`).Scan(&count))
	assert.Zero(t, count)
}

func TestHireRejectsForeignOrInactiveManager(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	other := newCompany(t, svc, "Beta")
	outsider := hire(t, svc, other, "Outsider", nil)

	_, err := svc.Hire(t.Context(), cid, "Scout", &outsider.ID, testConfig())
	assert.ErrorContains(t, err, "manager must be an active agent of this company")

	dead := hire(t, svc, cid, "Temp", nil)
	require.NoError(t, svc.Terminate(t.Context(), cid, dead.ID))
	_, err = svc.Hire(t.Context(), cid, "Scout", &dead.ID, testConfig())
	assert.ErrorContains(t, err, "manager must be an active agent of this company")
}

func TestHireUnknownCompany(t *testing.T) {
	svc := openService(t)

	_, err := svc.Hire(t.Context(), 4242, "Scout", nil, testConfig())
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestGetAgentReturnsAgentWhateverStatus(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	aria := hire(t, svc, cid, "Aria", nil)

	got, err := svc.GetAgent(t.Context(), cid, aria.ID)
	require.NoError(t, err)
	assert.Equal(t, aria.ID, got.ID)
	assert.Equal(t, "Aria", got.Name)
	assert.Equal(t, StatusActive, got.Status)

	// A terminated agent is still returned: the runtime reads configuration
	// through here and decides for itself whether a departed agent wakes.
	bob := hire(t, svc, cid, "Bob", &aria.ID)
	require.NoError(t, svc.Terminate(t.Context(), cid, bob.ID))
	got, err = svc.GetAgent(t.Context(), cid, bob.ID)
	require.NoError(t, err)
	assert.Equal(t, StatusTerminated, got.Status)

	// Another company's agent, or a missing id, is not found.
	other := newCompany(t, svc, "Beta")
	_, err = svc.GetAgent(t.Context(), other, aria.ID)
	assert.ErrorIs(t, err, ErrNotFound)
	_, err = svc.GetAgent(t.Context(), cid, 999999)
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestTreeKeepsOrphansAsRoots(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	aria := hire(t, svc, cid, "Aria", nil)
	scout := hire(t, svc, cid, "Scout", &aria.ID)
	gone := hire(t, svc, cid, "Gone", nil)
	require.NoError(t, svc.Terminate(t.Context(), cid, gone.ID))

	// A report pointing at a manager outside the active set must not be
	// swallowed: it surfaces as a root rather than disappearing.
	_, err := svc.db.ExecContext(t.Context(),
		`UPDATE agents SET manager_id = ? WHERE id = ?`, gone.ID, scout.ID)
	require.NoError(t, err)

	tree, err := svc.Tree(t.Context(), cid)
	require.NoError(t, err)
	require.Len(t, tree, 2)
}

func TestSetManagerMovesAndAudits(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	aria := hire(t, svc, cid, "Aria", nil)
	scout := hire(t, svc, cid, "Scout", &aria.ID)

	require.NoError(t, svc.SetManager(t.Context(), cid, scout.ID, nil))

	agent, err := svc.getActive(t.Context(), svc.db, cid, scout.ID)
	require.NoError(t, err)
	assert.Nil(t, agent.ManagerID)

	var eventType, payload string
	err = svc.db.QueryRowContext(t.Context(),
		`SELECT event_type, payload FROM audit_events WHERE event_type = 'agent.manager_changed'`).
		Scan(&eventType, &payload)
	require.NoError(t, err)
	assert.Contains(t, payload, `"old_manager_id":`)
	assert.Contains(t, payload, `"new_manager_id":null`)
}

func TestSetManagerRejectsCycles(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	aria := hire(t, svc, cid, "Aria", nil)
	scout := hire(t, svc, cid, "Scout", &aria.ID)
	analyst := hire(t, svc, cid, "Analyst", &scout.ID)

	err := svc.SetManager(t.Context(), cid, aria.ID, &analyst.ID)
	assert.ErrorContains(t, err, "own reports")

	after, err := svc.getActive(t.Context(), svc.db, cid, aria.ID)
	require.NoError(t, err)
	assert.Nil(t, after.ManagerID, "the chart is unchanged")

	err = svc.SetManager(t.Context(), cid, aria.ID, &aria.ID)
	assert.ErrorContains(t, err, "cannot manage itself")
}

func TestSetManagerSurvivesCorruptedCycle(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	x := hire(t, svc, cid, "X", nil)
	y := hire(t, svc, cid, "Y", nil)
	z := hire(t, svc, cid, "Z", nil)
	// Build a cycle the service would never allow, behind its back.
	_, err := svc.db.ExecContext(t.Context(),
		`UPDATE agents SET manager_id = CASE id WHEN ? THEN ? WHEN ? THEN ? END WHERE id IN (?, ?)`,
		x.ID, y.ID, y.ID, x.ID, x.ID, y.ID)
	require.NoError(t, err)

	// The walk must terminate on the visited set instead of looping.
	require.NoError(t, svc.SetManager(t.Context(), cid, z.ID, &x.ID))
}

func TestSetManagerForeignAgentIsNotFound(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	other := newCompany(t, svc, "Beta")
	outsider := hire(t, svc, other, "Outsider", nil)

	assert.ErrorIs(t, svc.SetManager(t.Context(), cid, outsider.ID, nil), ErrNotFound)
}

func TestTerminateUnassignsFlagsAndReassigns(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	aria := hire(t, svc, cid, "Aria", nil)
	scout := hire(t, svc, cid, "Scout", &aria.ID)

	openTask, doneTask := int64(0), int64(0)
	for _, tc := range []struct {
		status string
		into   *int64
	}{{"in_progress", &openTask}, {"done", &doneTask}} {
		require.NoError(t, svc.db.QueryRowContext(t.Context(), `
			 INSERT INTO tasks (company_id, title, status, assignee_agent_id)
			 VALUES (?, 'work', ?, ?) RETURNING id`, cid, tc.status, aria.ID).Scan(tc.into))
	}
	// A cancelled task is closed work: termination must not touch it.
	var closedTask int64
	require.NoError(t, svc.db.QueryRowContext(t.Context(), `
		 INSERT INTO tasks (company_id, title, status, assignee_agent_id)
		 VALUES (?, 'closed', 'cancelled', ?) RETURNING id`, cid, aria.ID).Scan(&closedTask))

	require.NoError(t, svc.Terminate(t.Context(), cid, aria.ID))

	var status string
	require.NoError(t, svc.db.QueryRowContext(t.Context(),
		`SELECT status FROM agents WHERE id = ?`, aria.ID).Scan(&status))
	assert.Equal(t, string(StatusTerminated), status)

	var assignee *int64
	var flag, operator int
	require.NoError(t, svc.db.QueryRowContext(t.Context(),
		`SELECT assignee_agent_id, needs_attention, assignee_is_operator FROM tasks WHERE id = ?`,
		openTask).Scan(&assignee, &flag, &operator))
	assert.Nil(t, assignee)
	assert.Equal(t, 1, flag)
	assert.Zero(t, operator)

	var closedAssignee int64
	require.NoError(t, svc.db.QueryRowContext(t.Context(),
		`SELECT assignee_agent_id FROM tasks WHERE id = ?`, closedTask).Scan(&closedAssignee))
	assert.Equal(t, aria.ID, closedAssignee, "closed work keeps its history")

	var doneAssignee int64
	require.NoError(t, svc.db.QueryRowContext(t.Context(),
		`SELECT assignee_agent_id FROM tasks WHERE id = ?`, doneTask).Scan(&doneAssignee))
	assert.Equal(t, aria.ID, doneAssignee)

	// The report moves up to Aria's own manager: nothing, so the top.
	moved, err := svc.getActive(t.Context(), svc.db, cid, scout.ID)
	require.NoError(t, err)
	assert.Nil(t, moved.ManagerID)

	var payload string
	err = svc.db.QueryRowContext(t.Context(),
		`SELECT payload FROM audit_events WHERE event_type = 'agent.terminated'`).Scan(&payload)
	require.NoError(t, err)
	assert.Contains(t, payload, `"reassigned_reports":1`)

	members, err := svc.Members(t.Context(), cid)
	require.NoError(t, err)
	assert.Len(t, members, 1)
}

func TestTerminateTwiceIsNotFound(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	a := hire(t, svc, cid, "Aria", nil)

	require.NoError(t, svc.Terminate(t.Context(), cid, a.ID))
	assert.ErrorIs(t, svc.Terminate(t.Context(), cid, a.ID), ErrNotFound)
}

func TestEditConfigAppliesAndAudits(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	a := hire(t, svc, cid, "Aria", nil)

	cfg := testConfig()
	cfg.Model = "claude-opus-4-6"
	cfg.Instructions = "Cite sources inline."
	edited, err := svc.EditConfig(t.Context(), cid, a.ID, cfg)
	require.NoError(t, err)
	assert.Equal(t, "claude-opus-4-6", edited.Model)
	assert.Equal(t, "Cite sources inline.", edited.Instructions)
	assert.Equal(t, "Aria", edited.Name, "the name is not part of the config")

	var payload string
	err = svc.db.QueryRowContext(t.Context(),
		`SELECT payload FROM audit_events WHERE event_type = 'agent.config_changed'`).Scan(&payload)
	require.NoError(t, err)
	assert.Contains(t, payload, `"model":"claude-opus-4-6"`)

	_, err = svc.EditConfig(t.Context(), cid, a.ID, Config{})
	assert.ErrorContains(t, err, "needs a role title")
}

func TestEditConfigForeignAgentIsNotFound(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	other := newCompany(t, svc, "Beta")
	outsider := hire(t, svc, other, "Outsider", nil)

	_, err := svc.EditConfig(t.Context(), cid, outsider.ID, testConfig())
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestStoreFailureIsNotValidation(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")

	require.NoError(t, svc.db.Close())
	_, err := svc.Hire(t.Context(), cid, "Scout", nil, testConfig())
	assert.Error(t, err)
	var ve *ValidationError
	assert.False(t, errors.As(err, &ve))
}

func TestReadsAndMutationsFailLoudlyOnClosedStore(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	a := hire(t, svc, cid, "Aria", nil)
	other := hire(t, svc, cid, "Scout", &a.ID)

	require.NoError(t, svc.db.Close())

	_, err := svc.Members(t.Context(), cid)
	assert.Error(t, err)
	_, err = svc.Tree(t.Context(), cid)
	assert.Error(t, err)
	assert.Error(t, svc.SetManager(t.Context(), cid, other.ID, nil))
	_, err = svc.EditConfig(t.Context(), cid, a.ID, testConfig())
	assert.Error(t, err)
	assert.Error(t, svc.Terminate(t.Context(), cid, a.ID))
}

func TestUpdateFailuresRollBackEachMutation(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	a := hire(t, svc, cid, "Aria", nil)
	b := hire(t, svc, cid, "Scout", &a.ID)

	// Any agent update aborts: each mutation must surface the failure and
	// leave the chart untouched.
	mustExec(t, svc, `CREATE TRIGGER boom BEFORE UPDATE ON agents
		FOR EACH ROW BEGIN SELECT RAISE(ABORT, 'boom'); END`)

	assert.ErrorContains(t, svc.SetManager(t.Context(), cid, b.ID, nil), "set manager")
	_, err := svc.EditConfig(t.Context(), cid, a.ID, testConfig())
	assert.ErrorContains(t, err, "edit agent config")
	assert.ErrorContains(t, svc.Terminate(t.Context(), cid, a.ID), "terminate agent")
}

func TestReportReassignFailureRollsBackTermination(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	a := hire(t, svc, cid, "Aria", nil)
	hire(t, svc, cid, "Scout", &a.ID)

	// Only moves of the reporting line abort, so the termination's own
	// update succeeds and the reassign failure must roll it back.
	mustExec(t, svc, `CREATE TRIGGER boom BEFORE UPDATE OF manager_id ON agents
		FOR EACH ROW BEGIN SELECT RAISE(ABORT, 'boom'); END`)

	assert.ErrorContains(t, svc.Terminate(t.Context(), cid, a.ID), "reassign reports")

	var status string
	require.NoError(t, svc.db.QueryRowContext(t.Context(),
		`SELECT status FROM agents WHERE id = ?`, a.ID).Scan(&status))
	assert.Equal(t, string(StatusActive), status)
}

func TestAuditFailuresRollBackEachMutation(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	a := hire(t, svc, cid, "Aria", nil)
	b := hire(t, svc, cid, "Scout", &a.ID)

	// An audit write that cannot land means the mutation never happened.
	mustExec(t, svc, `CREATE TRIGGER boom BEFORE INSERT ON audit_events
		FOR EACH ROW BEGIN SELECT RAISE(ABORT, 'boom'); END`)

	_, err := svc.Hire(t.Context(), cid, "Analyst", nil, testConfig())
	assert.Error(t, err)
	assert.Error(t, svc.SetManager(t.Context(), cid, b.ID, nil))
	_, err = svc.EditConfig(t.Context(), cid, a.ID, testConfig())
	assert.Error(t, err)
	assert.Error(t, svc.Terminate(t.Context(), cid, a.ID))

	var count int
	require.NoError(t, svc.db.QueryRowContext(t.Context(),
		`SELECT count(*) FROM agents WHERE status = 'active'`).Scan(&count))
	assert.Equal(t, 2, count)
}

func mustExec(t *testing.T, svc *Service, ddl string) {
	t.Helper()
	_, err := svc.db.ExecContext(t.Context(), ddl)
	require.NoError(t, err)
}

func TestTerminateFailsWhenTaskTableIsGone(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	a := hire(t, svc, cid, "Aria", nil)
	hire(t, svc, cid, "Scout", &a.ID)

	// A half-broken schema must fail the whole transaction, not leave the
	// agent terminated with its tasks untouched. The first read that
	// touches tasks is the open-task list, and it fails inside the
	// transaction.
	_, err := svc.db.ExecContext(t.Context(), `DROP TABLE tasks`)
	require.NoError(t, err)

	assert.ErrorContains(t, svc.Terminate(t.Context(), cid, a.ID), "list agent tasks")

	var status string
	require.NoError(t, svc.db.QueryRowContext(t.Context(),
		`SELECT status FROM agents WHERE id = ?`, a.ID).Scan(&status))
	assert.Equal(t, string(StatusActive), status, "the transaction rolled back")
}

// Two concurrent moves that would close a cycle must not both land: each
// transaction begins immediately and re-reads the committed tree, so the
// second cycle check sees the first move.
func TestConcurrentSetManagerCannotCloseCycle(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	a := hire(t, svc, cid, "Aria", nil)
	b := hire(t, svc, cid, "Scout", nil)

	errs := make([]error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); errs[0] = svc.SetManager(t.Context(), cid, a.ID, &b.ID) }()
	go func() { defer wg.Done(); errs[1] = svc.SetManager(t.Context(), cid, b.ID, &a.ID) }()
	wg.Wait()

	rejected := 0
	for _, err := range errs {
		if err == nil {
			continue
		}
		var ve *ValidationError
		require.ErrorAs(t, err, &ve)
		rejected++
	}
	assert.Equal(t, 1, rejected, "exactly one move may land")

	// The tree stays whole: every agent surfaces exactly once.
	roots, err := svc.Tree(t.Context(), cid)
	require.NoError(t, err)
	seen := map[int64]bool{}
	var walk func(ns []*Node)
	walk = func(ns []*Node) {
		for _, n := range ns {
			require.False(t, seen[n.Agent.ID], "agent %d appears twice", n.Agent.ID)
			seen[n.Agent.ID] = true
			walk(n.Children)
		}
	}
	walk(roots)
	assert.Len(t, seen, 2)
}

// Concurrent same-name hires: one lands, the other is a readable
// validation error rather than a UNIQUE-constraint failure.
func TestConcurrentHireSameNameIsValidation(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")

	errs := make([]error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _, errs[0] = svc.Hire(t.Context(), cid, "Aria", nil, testConfig()) }()
	go func() { defer wg.Done(); _, errs[1] = svc.Hire(t.Context(), cid, "Aria", nil, testConfig()) }()
	wg.Wait()

	landed, rejected := 0, 0
	for _, err := range errs {
		switch err {
		case nil:
			landed++
		default:
			var ve *ValidationError
			require.ErrorAs(t, err, &ve)
			assert.Contains(t, ve.Msg, "already works here")
			rejected++
		}
	}
	assert.Equal(t, 1, landed)
	assert.Equal(t, 1, rejected)
}

// Termination unassigns open tasks one by one, so each unassignment is
// audited on the task's own trail, not only on the agent's.
func TestTerminateAuditsEachUnassignedTask(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	a := hire(t, svc, cid, "Aria", nil)
	for _, title := range []string{"one", "two"} {
		_, err := svc.db.ExecContext(t.Context(),
			`INSERT INTO tasks (company_id, title, assignee_agent_id) VALUES (?, ?, ?)`, cid, title, a.ID)
		require.NoError(t, err)
	}

	require.NoError(t, svc.Terminate(t.Context(), cid, a.ID))

	rows, err := svc.db.QueryContext(t.Context(),
		`SELECT payload FROM audit_events WHERE company_id = ? AND event_type = 'task.assigned' ORDER BY id`, cid)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var payloads []string
	for rows.Next() {
		var p string
		require.NoError(t, rows.Scan(&p))
		payloads = append(payloads, p)
	}
	require.NoError(t, rows.Err())
	require.Len(t, payloads, 2)
	for _, p := range payloads {
		var ev map[string]any
		require.NoError(t, json.Unmarshal([]byte(p), &ev))
		assert.Equal(t, "Aria", ev["from"])
		assert.Equal(t, "", ev["to"])
	}

	var term string
	require.NoError(t, svc.db.QueryRowContext(t.Context(),
		`SELECT payload FROM audit_events WHERE company_id = ? AND event_type = 'agent.terminated'`,
		cid).Scan(&term))
	var summary map[string]any
	require.NoError(t, json.Unmarshal([]byte(term), &summary))
	assert.EqualValues(t, 2, summary["unassigned_tasks"])
}

// A terminated agent has no heartbeat: its schedule goes with it, so no
// wake is ever enqueued for an agent that can no longer work.
func TestTerminateDropsHeartbeatSchedule(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	a := hire(t, svc, cid, "Aria", nil)

	_, err := svc.db.ExecContext(t.Context(), `
		INSERT INTO schedules (company_id, agent_id, interval_seconds, next_wake_at, enabled)
		VALUES (?, ?, 3600, datetime('now', '+1 hour'), 1)`, cid, a.ID)
	require.NoError(t, err)

	require.NoError(t, svc.Terminate(t.Context(), cid, a.ID))

	var n int
	require.NoError(t, svc.db.QueryRowContext(t.Context(),
		`SELECT count(*) FROM schedules WHERE agent_id = ?`, a.ID).Scan(&n))
	assert.Equal(t, 0, n)
}

func TestSetBudgetCapSetsCapAndAudits(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	a := hire(t, svc, cid, "Aria", nil)

	capCents := int64(2500)
	require.NoError(t, svc.SetBudgetCap(t.Context(), cid, a.ID, &capCents))

	var stored sql.NullInt64
	require.NoError(t, svc.db.QueryRowContext(t.Context(),
		`SELECT budget_cap_cents FROM agents WHERE id = ?`, a.ID).Scan(&stored))
	require.True(t, stored.Valid, "the cap is stored")
	assert.EqualValues(t, 2500, stored.Int64)

	var payload string
	require.NoError(t, svc.db.QueryRowContext(t.Context(),
		`SELECT payload FROM audit_events WHERE company_id = ? AND event_type = 'agent.budget_cap_changed'`, cid).
		Scan(&payload))
	assert.Contains(t, payload, `"name":"Aria"`)
	assert.Contains(t, payload, `"cap_cents":2500`)
}

func TestSetBudgetCapClearsCap(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	a := hire(t, svc, cid, "Aria", nil)
	capCents := int64(2500)
	require.NoError(t, svc.SetBudgetCap(t.Context(), cid, a.ID, &capCents))

	require.NoError(t, svc.SetBudgetCap(t.Context(), cid, a.ID, nil))

	var stored sql.NullInt64
	require.NoError(t, svc.db.QueryRowContext(t.Context(),
		`SELECT budget_cap_cents FROM agents WHERE id = ?`, a.ID).Scan(&stored))
	assert.False(t, stored.Valid, "a nil cap clears the column")
}

func TestSetBudgetCapRejectsNegativeAndUnknown(t *testing.T) {
	svc := openService(t)
	cid := newCompany(t, svc, "Acme")
	a := hire(t, svc, cid, "Aria", nil)
	capCents := int64(100)

	negative := int64(-1)
	var ve *ValidationError
	assert.ErrorAs(t, svc.SetBudgetCap(t.Context(), cid, a.ID, &negative), &ve)

	assert.ErrorIs(t, svc.SetBudgetCap(t.Context(), cid, 99999, &capCents), ErrNotFound)
}
