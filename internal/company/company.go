// Package company is the company capability: its domain model — a company
// with a goal and an append-only budget ledger — and the service that
// mutates it. Every mutation records its audit event in the same
// transaction (design D7), and the ledger has no edit or delete path: a
// correction is a new offsetting entry.
package company

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/codentient/nereus/internal/audit"
	"github.com/codentient/nereus/internal/store"
)

// ErrNotFound is returned when a company id names no existing company.
var ErrNotFound = errors.New("company not found")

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

// Kind is a budget ledger entry kind.
type Kind string

const (
	// KindRevenue is money coming in.
	KindRevenue Kind = "revenue"
	// KindExpense is money going out.
	KindExpense Kind = "expense"
)

// Company is one organization: a name, the goal it exists for, and its
// creation time.
type Company struct {
	ID        int64
	Name      string
	Goal      string
	CreatedAt string
}

// LedgerEntry is one immutable line of a company's budget.
type LedgerEntry struct {
	ID          int64
	Kind        Kind
	AmountCents int64
	Description string
	CreatedAt   string
}

// Balance is a company's ledger totals.
type Balance struct {
	RevenueCents int64
	ExpenseCents int64
	BalanceCents int64
}

// Service is the company capability: the port between the web layer and
// the store.
type Service struct {
	db *sql.DB
}

// NewService binds the service to db.
func NewService(db *sql.DB) *Service {
	return &Service{db: db}
}

// Create validates and inserts a company, recording company.created in the
// same transaction. A company never exists without a goal.
func (s *Service) Create(ctx context.Context, name, goal string) (*Company, error) {
	name = strings.TrimSpace(name)
	goal = strings.TrimSpace(goal)
	if name == "" {
		return nil, invalid("company needs a name")
	}
	if goal == "" {
		return nil, invalid("company needs a goal")
	}
	var c Company
	err := store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx,
			`INSERT INTO companies (name, goal) VALUES (?, ?)
			 RETURNING id, name, goal, created_at`, name, goal)
		if err := row.Scan(&c.ID, &c.Name, &c.Goal, &c.CreatedAt); err != nil {
			return fmt.Errorf("insert company: %w", err)
		}
		return audit.Record(ctx, tx, audit.Event{
			CompanyID: c.ID,
			ActorKind: audit.Operator,
			EventType: "company.created",
			Payload:   payload(map[string]string{"name": c.Name, "goal": c.Goal}),
		})
	})
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// List returns every company, ordered by name.
func (s *Service) List(ctx context.Context) ([]Company, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, name, goal, created_at FROM companies ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("list companies: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Company
	for rows.Next() {
		var c Company
		if err := rows.Scan(&c.ID, &c.Name, &c.Goal, &c.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan company: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Get returns the company with id, or ErrNotFound.
func (s *Service) Get(ctx context.Context, id int64) (*Company, error) {
	var c Company
	row := s.db.QueryRowContext(ctx,
		`SELECT id, name, goal, created_at FROM companies WHERE id = ?`, id)
	err := row.Scan(&c.ID, &c.Name, &c.Goal, &c.CreatedAt)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, ErrNotFound
	case err != nil:
		return nil, fmt.Errorf("get company: %w", err)
	}
	return &c, nil
}

// RecordEntry appends one ledger entry to the company's ledger and records
// ledger.recorded in the same transaction. Amounts are positive integer
// cents; the kind decides the sign in balances. Entries are immutable: a
// correction is a new offsetting entry, never an edit.
func (s *Service) RecordEntry(ctx context.Context, companyID int64, kind Kind, amountCents int64, description string) (*LedgerEntry, error) {
	if kind != KindRevenue && kind != KindExpense {
		return nil, invalid("ledger kind must be %q or %q", KindRevenue, KindExpense)
	}
	if amountCents <= 0 {
		return nil, invalid("ledger amount must be positive")
	}
	description = strings.TrimSpace(description)
	if description == "" {
		return nil, invalid("ledger entry needs a description")
	}
	if _, err := s.Get(ctx, companyID); err != nil {
		return nil, err
	}
	var e LedgerEntry
	err := store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx,
			`INSERT INTO ledger_entries (company_id, kind, amount_cents, description)
			 VALUES (?, ?, ?, ?)
			 RETURNING id, kind, amount_cents, description, created_at`,
			companyID, string(kind), amountCents, description)
		if err := row.Scan(&e.ID, &e.Kind, &e.AmountCents, &e.Description, &e.CreatedAt); err != nil {
			return fmt.Errorf("insert ledger entry: %w", err)
		}
		return audit.Record(ctx, tx, audit.Event{
			CompanyID: companyID,
			ActorKind: audit.Operator,
			EventType: "ledger.recorded",
			Payload: payload(map[string]any{
				"id":           e.ID,
				"kind":         string(e.Kind),
				"amount_cents": e.AmountCents,
				"description":  e.Description,
			}),
		})
	})
	if err != nil {
		return nil, err
	}
	return &e, nil
}

// Entries returns the company's ledger, newest first.
func (s *Service) Entries(ctx context.Context, companyID int64) ([]LedgerEntry, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, kind, amount_cents, description, created_at
		 FROM ledger_entries WHERE company_id = ? ORDER BY id DESC
		 LIMIT 1000`, // keep one page's render bounded
		companyID)
	if err != nil {
		return nil, fmt.Errorf("list ledger entries: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []LedgerEntry
	for rows.Next() {
		var e LedgerEntry
		if err := rows.Scan(&e.ID, &e.Kind, &e.AmountCents, &e.Description, &e.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan ledger entry: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// Balance sums the company's ledger: revenue minus expenses, exact cents.
func (s *Service) Balance(ctx context.Context, companyID int64) (Balance, error) {
	if _, err := s.Get(ctx, companyID); err != nil {
		return Balance{}, err
	}
	var revenue, expense int64
	row := s.db.QueryRowContext(ctx, `
		SELECT
			COALESCE(SUM(CASE WHEN kind = 'revenue' THEN amount_cents END), 0),
			COALESCE(SUM(CASE WHEN kind = 'expense' THEN amount_cents END), 0)
		FROM ledger_entries WHERE company_id = ?`, companyID)
	if err := row.Scan(&revenue, &expense); err != nil {
		return Balance{}, fmt.Errorf("balance: %w", err)
	}
	return Balance{
		RevenueCents: revenue,
		ExpenseCents: expense,
		BalanceCents: revenue - expense,
	}, nil
}

// payload marshals v to JSON for an audit event. v is always plain
// JSON-able values, so a marshal failure cannot occur; an empty payload is
// valid per the audit contract anyway.
func payload(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
