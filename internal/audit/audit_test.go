package audit

import (
	"context"
	"database/sql"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/codentient/nereus/internal/store"
)

// newDB opens a migrated database in a temp directory.
func newDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := store.Open(context.Background(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// seedCompany inserts a company and returns its id.
func seedCompany(t *testing.T, db *sql.DB) int64 {
	t.Helper()
	var id int64
	err := store.WithTx(context.Background(), db, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(context.Background(),
			`INSERT INTO companies (name, goal) VALUES ('Acme', 'Sell things')`)
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	require.NoError(t, err)
	return id
}

// seedAgent inserts an agent under a company and returns its id.
func seedAgent(t *testing.T, db *sql.DB, companyID int64) int64 {
	t.Helper()
	var id int64
	err := store.WithTx(context.Background(), db, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(context.Background(),
			`INSERT INTO agents (company_id, name, role_title, provider, model, instructions)
			 VALUES (?, 'Scout', 'analyst', 'gemini', 'm', 'i')`, companyID)
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	require.NoError(t, err)
	return id
}

func TestRecordCommitsInsideCallersTransaction(t *testing.T) {
	db := newDB(t)
	companyID := seedCompany(t, db)
	agentID := seedAgent(t, db, companyID)
	ctx := context.Background()

	err := store.WithTx(ctx, db, func(tx *sql.Tx) error {
		if err := Record(ctx, tx, Event{
			CompanyID: companyID, ActorKind: Operator, EventType: "company.created",
		}); err != nil {
			return err
		}
		return Record(ctx, tx, Event{
			CompanyID: companyID, ActorKind: Agent, ActorAgentID: &agentID,
			EventType: "task.completed", Payload: `{"task":1}`,
		})
	})
	require.NoError(t, err)

	var kinds []string
	var types []string
	rows, err := db.QueryContext(ctx,
		`SELECT actor_kind, event_type FROM audit_events ORDER BY id`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var kind, typ string
		require.NoError(t, rows.Scan(&kind, &typ))
		kinds = append(kinds, kind)
		types = append(types, typ)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []string{"operator", "agent"}, kinds)
	assert.Equal(t, []string{"company.created", "task.completed"}, types)
}

func TestRecordRollsBackWithTransaction(t *testing.T) {
	db := newDB(t)
	companyID := seedCompany(t, db)
	ctx := context.Background()

	err := store.WithTx(ctx, db, func(tx *sql.Tx) error {
		if err := Record(ctx, tx, Event{
			CompanyID: companyID, ActorKind: Operator, EventType: "company.created",
		}); err != nil {
			return err
		}
		return assert.AnError
	})
	require.ErrorIs(t, err, assert.AnError)

	var count int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM audit_events`).Scan(&count))
	assert.Equal(t, 0, count, "a rolled-back transaction must leave no audit events")
}

func TestRecordValidation(t *testing.T) {
	db := newDB(t)
	companyID := seedCompany(t, db)
	agentID := seedAgent(t, db, companyID)
	agent := &agentID
	negativeAgentID := int64(-1)

	tests := []struct {
		name    string
		event   Event
		wantErr string
	}{
		{
			name:    "missing company",
			event:   Event{ActorKind: Operator, EventType: "x.y"},
			wantErr: "needs a company",
		},
		{
			name:    "missing event type",
			event:   Event{CompanyID: companyID, ActorKind: Operator},
			wantErr: "needs an event type",
		},
		{
			name:    "operator with agent id",
			event:   Event{CompanyID: companyID, ActorKind: Operator, ActorAgentID: agent, EventType: "x.y"},
			wantErr: "operator actor must not carry an agent id",
		},
		{
			name:    "agent without id",
			event:   Event{CompanyID: companyID, ActorKind: Agent, EventType: "x.y"},
			wantErr: "agent actor needs an agent id",
		},
		{
			name:    "negative agent id",
			event:   Event{CompanyID: companyID, ActorKind: Agent, ActorAgentID: &negativeAgentID, EventType: "x.y"},
			wantErr: "agent id must be positive",
		},
		{
			name:    "payload not JSON",
			event:   Event{CompanyID: companyID, ActorKind: Operator, EventType: "x.y", Payload: "not json"},
			wantErr: "payload must be valid JSON",
		},
		{
			name:    "unknown actor kind",
			event:   Event{CompanyID: companyID, ActorKind: "robot", EventType: "x.y"},
			wantErr: `unknown actor kind "robot"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := store.WithTx(context.Background(), db, func(tx *sql.Tx) error {
				return Record(context.Background(), tx, tt.event)
			})
			require.Error(t, err)
			assert.ErrorContains(t, err, tt.wantErr)
		})
	}

	var count int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM audit_events`).Scan(&count))
	assert.Equal(t, 0, count, "invalid events must never reach the table")
}

func TestRecordWrapsForeignKeyViolation(t *testing.T) {
	db := newDB(t)
	err := store.WithTx(context.Background(), db, func(tx *sql.Tx) error {
		return Record(context.Background(), tx, Event{
			CompanyID: 99999, ActorKind: Operator, EventType: "company.created",
		})
	})
	require.Error(t, err)
	assert.ErrorContains(t, err, "record audit event company.created")
}

// forbiddenStatement matches any SQL keyword that would mutate history.
var forbiddenStatement = regexp.MustCompile(`(?i)\b(UPDATE|DELETE)\b`)

// TestNoUpdateOrDeletePath is the design D7 guarantee: the audit trail is
// append-only by construction. It parses every non-test source file of this
// package and fails if any string literal contains an UPDATE or DELETE
// statement — so a future "correction" or "cleanup" feature cannot be added
// without deliberately breaking this test.
func TestNoUpdateOrDeletePath(t *testing.T) {
	entries, err := os.ReadDir(".")
	require.NoError(t, err)
	var scanned int
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		scanned++
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, name, nil, parser.ParseComments)
		require.NoError(t, err)
		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			assert.False(t, forbiddenStatement.MatchString(lit.Value),
				"%s contains a mutating statement: %s", name, lit.Value)
			return true
		})
	}
	require.Positive(t, scanned, "the guard must find the package sources")
}

// TestAuditEventsSurviveRestart proves history is durable, not cached: a
// fresh process (new connection) sees every committed event.
func TestAuditEventsSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(context.Background(), dir)
	require.NoError(t, err)
	companyID := seedCompany(t, db)
	err = store.WithTx(context.Background(), db, func(tx *sql.Tx) error {
		return Record(context.Background(), tx, Event{
			CompanyID: companyID, ActorKind: Operator, EventType: "company.created",
		})
	})
	require.NoError(t, err)
	require.NoError(t, db.Close())

	reopened, err := store.Open(context.Background(), dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })

	var eventType string
	err = reopened.QueryRowContext(context.Background(),
		`SELECT event_type FROM audit_events ORDER BY id DESC LIMIT 1`).Scan(&eventType)
	require.NoError(t, err)
	assert.Equal(t, "company.created", eventType)
}

func TestRecentReturnsNewestFirstWithFilters(t *testing.T) {
	db := newDB(t)
	ctx := context.Background()
	companyID := seedCompany(t, db)
	otherID := seedCompany(t, db)
	agentID := seedAgent(t, db, companyID)

	record := func(e Event) {
		t.Helper()
		require.NoError(t, store.WithTx(ctx, db, func(tx *sql.Tx) error { return Record(ctx, tx, e) }))
	}
	record(Event{CompanyID: companyID, ActorKind: Operator, EventType: "company.created"})
	record(Event{CompanyID: companyID, ActorKind: Agent, ActorAgentID: &agentID, EventType: "task.status_changed"})
	record(Event{CompanyID: companyID, ActorKind: Operator, EventType: "company.created"})
	record(Event{CompanyID: otherID, ActorKind: Operator, EventType: "company.created"})

	got, err := Recent(ctx, db, companyID, Filter{})
	require.NoError(t, err)
	require.Len(t, got, 3, "another company's events must not leak in")
	assert.Equal(t, "company.created", got[0].EventType, "newest first")
	assert.Equal(t, Operator, got[0].ActorKind)
	assert.Nil(t, got[0].ActorAgentID)
	assert.NotEmpty(t, got[0].CreatedAt)
	assert.Equal(t, "task.status_changed", got[1].EventType)
	assert.Equal(t, Agent, got[1].ActorKind)
	require.NotNil(t, got[1].ActorAgentID)
	assert.Equal(t, agentID, *got[1].ActorAgentID)

	byType, err := Recent(ctx, db, companyID, Filter{EventType: "task.status_changed"})
	require.NoError(t, err)
	require.Len(t, byType, 1)

	byAgent, err := Recent(ctx, db, companyID, Filter{ActorKind: Agent})
	require.NoError(t, err)
	require.Len(t, byAgent, 1)

	limited, err := Recent(ctx, db, companyID, Filter{Limit: 2})
	require.NoError(t, err)
	require.Len(t, limited, 2)

	clamped, err := Recent(ctx, db, companyID, Filter{Limit: 1000})
	require.NoError(t, err)
	require.Len(t, clamped, 3, "a limit above the cap still returns what exists")

	none, err := Recent(ctx, db, companyID, Filter{EventType: "no.such.event"})
	require.NoError(t, err)
	assert.Empty(t, none)
}

func TestEventTypesListsDistinctSortedPerCompany(t *testing.T) {
	db := newDB(t)
	ctx := context.Background()
	companyID := seedCompany(t, db)
	otherID := seedCompany(t, db)

	record := func(cid int64, eventType string) {
		t.Helper()
		require.NoError(t, store.WithTx(ctx, db, func(tx *sql.Tx) error {
			return Record(ctx, tx, Event{CompanyID: cid, ActorKind: Operator, EventType: eventType})
		}))
	}
	record(companyID, "task.status_changed")
	record(companyID, "company.created")
	record(companyID, "company.created")
	record(otherID, "zzz.other")

	got, err := EventTypes(ctx, db, companyID)
	require.NoError(t, err)
	assert.Equal(t, []string{"company.created", "task.status_changed"}, got)
}

func TestReadsFailReadablyWithoutTheTable(t *testing.T) {
	db := newDB(t)
	ctx := context.Background()
	_, err := db.ExecContext(ctx, `DROP TABLE audit_events`)
	require.NoError(t, err)

	_, err = Recent(ctx, db, 1, Filter{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "read audit trail")

	_, err = EventTypes(ctx, db, 1)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "read audit event types")
}
