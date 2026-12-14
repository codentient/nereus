package company

import (
	"errors"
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

func openService(t *testing.T) *Service {
	t.Helper()
	db, err := store.Open(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return NewService(db)
}

func TestCreateRecordsCompanyAndAuditEvent(t *testing.T) {
	svc := openService(t)

	c, err := svc.Create(t.Context(), "Acme", "Ship the product")
	require.NoError(t, err)
	assert.NotZero(t, c.ID)
	assert.Equal(t, "Acme", c.Name)
	assert.Equal(t, "Ship the product", c.Goal)
	assert.NotEmpty(t, c.CreatedAt)

	var eventType, payload string
	err = svc.db.QueryRowContext(t.Context(),
		`SELECT event_type, payload FROM audit_events WHERE company_id = ?`, c.ID).
		Scan(&eventType, &payload)
	require.NoError(t, err)
	assert.Equal(t, "company.created", eventType)
	assert.Contains(t, payload, `"name":"Acme"`)
	assert.Contains(t, payload, `"goal":"Ship the product"`)
}

func TestCreateTrimsNameAndGoal(t *testing.T) {
	svc := openService(t)

	c, err := svc.Create(t.Context(), "  Acme  ", "  Ship it  ")
	require.NoError(t, err)
	assert.Equal(t, "Acme", c.Name)
	assert.Equal(t, "Ship it", c.Goal)
}

func TestCreateRejectsMissingFields(t *testing.T) {
	svc := openService(t)

	for _, tc := range []struct{ name, goal, want string }{
		{"", "a goal", "company needs a name"},
		{"   ", "a goal", "company needs a name"},
		{"Acme", "", "company needs a goal"},
		{"Acme", "   ", "company needs a goal"},
	} {
		_, err := svc.Create(t.Context(), tc.name, tc.goal)
		require.Error(t, err)
		var ve *ValidationError
		require.ErrorAs(t, err, &ve, "input errors must be validation errors")
		assert.Equal(t, tc.want, err.Error())
	}

	var count int
	require.NoError(t, svc.db.QueryRow(
		`SELECT count(*) FROM companies`).Scan(&count))
	assert.Zero(t, count, "rejected creates must leave no company behind")
}

func TestListOrdersByName(t *testing.T) {
	svc := openService(t)

	_, err := svc.Create(t.Context(), "Zeta", "z")
	require.NoError(t, err)
	_, err = svc.Create(t.Context(), "Alpha", "a")
	require.NoError(t, err)

	companies, err := svc.List(t.Context())
	require.NoError(t, err)
	require.Len(t, companies, 2)
	assert.Equal(t, "Alpha", companies[0].Name)
	assert.Equal(t, "Zeta", companies[1].Name)
}

func TestGetReturnsCompanyOrNotFound(t *testing.T) {
	svc := openService(t)

	c, err := svc.Create(t.Context(), "Acme", "goal")
	require.NoError(t, err)

	got, err := svc.Get(t.Context(), c.ID)
	require.NoError(t, err)
	assert.Equal(t, c.Name, got.Name)

	_, err = svc.Get(t.Context(), c.ID+1000)
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestRecordEntryAppendsAndAudits(t *testing.T) {
	svc := openService(t)

	c, err := svc.Create(t.Context(), "Acme", "goal")
	require.NoError(t, err)

	e, err := svc.RecordEntry(t.Context(), c.ID, KindExpense, 1250, "model spend")
	require.NoError(t, err)
	assert.NotZero(t, e.ID)
	assert.Equal(t, KindExpense, e.Kind)
	assert.Equal(t, int64(1250), e.AmountCents)
	assert.Equal(t, "model spend", e.Description)

	var eventType, payload string
	err = svc.db.QueryRowContext(t.Context(),
		`SELECT event_type, payload FROM audit_events WHERE company_id = ? ORDER BY id DESC LIMIT 1`,
		c.ID).Scan(&eventType, &payload)
	require.NoError(t, err)
	assert.Equal(t, "ledger.recorded", eventType)
	assert.Contains(t, payload, `"amount_cents":1250`)
	assert.Contains(t, payload, `"kind":"expense"`)
}

func TestRecordEntryTrimsDescription(t *testing.T) {
	svc := openService(t)

	c, err := svc.Create(t.Context(), "Acme", "goal")
	require.NoError(t, err)

	e, err := svc.RecordEntry(t.Context(), c.ID, KindRevenue, 100, "  client payment  ")
	require.NoError(t, err)
	assert.Equal(t, "client payment", e.Description)
}

func TestRecordEntryRejectsBadInput(t *testing.T) {
	svc := openService(t)

	c, err := svc.Create(t.Context(), "Acme", "goal")
	require.NoError(t, err)

	for _, tc := range []struct {
		kind        Kind
		amountCents int64
		description string
		want        string
	}{
		{"transfer", 100, "x", `ledger kind must be "revenue" or "expense"`},
		{"", 100, "x", `ledger kind must be "revenue" or "expense"`},
		{KindExpense, 0, "x", "ledger amount must be positive"},
		{KindExpense, -5, "x", "ledger amount must be positive"},
		{KindExpense, 100, "", "ledger entry needs a description"},
		{KindExpense, 100, "   ", "ledger entry needs a description"},
	} {
		_, err := svc.RecordEntry(t.Context(), c.ID, tc.kind, tc.amountCents, tc.description)
		require.Error(t, err)
		var ve *ValidationError
		require.ErrorAs(t, err, &ve)
		assert.Equal(t, tc.want, err.Error())
	}

	var count int
	require.NoError(t, svc.db.QueryRow(
		`SELECT count(*) FROM ledger_entries`).Scan(&count))
	assert.Zero(t, count, "rejected entries must leave no row behind")
}

func TestRecordEntryUnknownCompany(t *testing.T) {
	svc := openService(t)

	_, err := svc.RecordEntry(t.Context(), 9999, KindExpense, 100, "x")
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestEntriesNewestFirstAndScoped(t *testing.T) {
	svc := openService(t)

	a, err := svc.Create(t.Context(), "A", "a")
	require.NoError(t, err)
	b, err := svc.Create(t.Context(), "B", "b")
	require.NoError(t, err)

	_, err = svc.RecordEntry(t.Context(), a.ID, KindExpense, 100, "a first")
	require.NoError(t, err)
	_, err = svc.RecordEntry(t.Context(), b.ID, KindExpense, 200, "b only")
	require.NoError(t, err)
	_, err = svc.RecordEntry(t.Context(), a.ID, KindExpense, 300, "a second")
	require.NoError(t, err)

	entries, err := svc.Entries(t.Context(), a.ID)
	require.NoError(t, err)
	require.Len(t, entries, 2)
	assert.Equal(t, "a second", entries[0].Description)
	assert.Equal(t, "a first", entries[1].Description)

	entries, err = svc.Entries(t.Context(), b.ID)
	require.NoError(t, err)
	require.Len(t, entries, 1, "entries must never leak across companies")
}

func TestBalanceSumsRevenueMinusExpenses(t *testing.T) {
	svc := openService(t)

	c, err := svc.Create(t.Context(), "Acme", "goal")
	require.NoError(t, err)

	b, err := svc.Balance(t.Context(), c.ID)
	require.NoError(t, err)
	assert.Equal(t, Balance{}, b, "an empty ledger balances at zero")

	for _, e := range []struct {
		kind  Kind
		cents int64
	}{
		{KindRevenue, 10000},
		{KindRevenue, 250},
		{KindExpense, 1250},
	} {
		_, err := svc.RecordEntry(t.Context(), c.ID, e.kind, e.cents, "x")
		require.NoError(t, err)
	}

	b, err = svc.Balance(t.Context(), c.ID)
	require.NoError(t, err)
	assert.Equal(t, Balance{RevenueCents: 10250, ExpenseCents: 1250, BalanceCents: 9000}, b)
}

func TestBalanceUnknownCompany(t *testing.T) {
	svc := openService(t)

	_, err := svc.Balance(t.Context(), 9999)
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestCorrectionIsANewEntry(t *testing.T) {
	// The ledger has no edit path: a correction is an offsetting entry, so
	// the original stays and the balance reflects both.
	svc := openService(t)

	c, err := svc.Create(t.Context(), "Acme", "goal")
	require.NoError(t, err)
	_, err = svc.RecordEntry(t.Context(), c.ID, KindExpense, 5000, "wrong amount")
	require.NoError(t, err)
	_, err = svc.RecordEntry(t.Context(), c.ID, KindRevenue, 5000, "correction: voided")
	require.NoError(t, err)

	b, err := svc.Balance(t.Context(), c.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(0), b.BalanceCents)

	entries, err := svc.Entries(t.Context(), c.ID)
	require.NoError(t, err)
	assert.Len(t, entries, 2, "the original entry must survive")
}

func TestCreateOnClosedDBFailsReadably(t *testing.T) {
	svc := openService(t)
	require.NoError(t, svc.db.Close())

	_, err := svc.Create(t.Context(), "Acme", "goal")
	require.Error(t, err)
	var ve *ValidationError
	assert.False(t, errors.As(err, &ve), "store failures are not validation errors")
}

func TestReadsOnClosedDBFailReadably(t *testing.T) {
	svc := openService(t)

	c, err := svc.Create(t.Context(), "Acme", "goal")
	require.NoError(t, err)
	require.NoError(t, svc.db.Close())

	_, err = svc.List(t.Context())
	assert.Error(t, err)
	_, err = svc.Get(t.Context(), c.ID)
	assert.Error(t, err)
	_, err = svc.Entries(t.Context(), c.ID)
	assert.Error(t, err)
}

// forbiddenStatement matches any SQL keyword that would mutate history.
var forbiddenStatement = regexp.MustCompile(`(?i)\b(UPDATE|DELETE)\b`)

// TestNoLedgerMutationPath is the budget-ledger guarantee: entries are
// append-only, so a correction is a new offsetting entry. It parses every
// non-test source file of this package and fails if any string literal
// contains an UPDATE or DELETE — a future "edit entry" feature cannot land
// without deliberately breaking this test.
func TestNoLedgerMutationPath(t *testing.T) {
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
