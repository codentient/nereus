// Package audit records Nereus's append-only audit trail.
//
// Every mutation — company, agent, task, ledger, configuration, approval,
// run outcome — is recorded here inside the caller's transaction, so state
// and audit land atomically (design D7). The trail has no correction,
// rewrite, or removal path: a fix is a new event. The package test
// TestNoUpdateOrDeletePath enforces that invariant at build time by
// parsing this package's sources for forbidden statements.
package audit

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// ActorKind distinguishes who performed an action.
type ActorKind string

const (
	// Operator is the human running the deployment.
	Operator ActorKind = "operator"
	// Agent is a named AI employee.
	Agent ActorKind = "agent"
)

// Event is one audit record.
type Event struct {
	// CompanyID scopes the event to exactly one company.
	CompanyID int64
	// ActorKind says whether the Operator or an Agent acted.
	ActorKind ActorKind
	// ActorAgentID is required for Agent actors and forbidden for Operator.
	ActorAgentID *int64
	// EventType is a dotted name such as "company.created".
	EventType string
	// Payload carries JSON details; it may be empty.
	Payload string
}

// insert is the only statement this package may run against audit_events.
const insert = `INSERT INTO audit_events (company_id, actor_kind, actor_agent_id, event_type, payload)
VALUES (?, ?, ?, ?, ?)`

// Record writes e inside the caller's transaction tx. The caller commits;
// when Record returns an error nothing was recorded and the caller should
// roll its transaction back.
func Record(ctx context.Context, tx *sql.Tx, e Event) error {
	if err := e.validate(); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, insert,
		e.CompanyID, string(e.ActorKind), e.ActorAgentID, e.EventType, e.Payload)
	if err != nil {
		return fmt.Errorf("record audit event %s: %w", e.EventType, err)
	}
	return nil
}

// validate enforces the event invariants before anything reaches the
// database, so bad events fail with readable messages instead of constraint
// errors far from their cause.
func (e Event) validate() error {
	if e.CompanyID <= 0 {
		return errors.New("audit event needs a company")
	}
	if e.EventType == "" {
		return errors.New("audit event needs an event type")
	}
	switch e.ActorKind {
	case Operator:
		if e.ActorAgentID != nil {
			return fmt.Errorf("audit event %s: operator actor must not carry an agent id", e.EventType)
		}
	case Agent:
		if e.ActorAgentID == nil {
			return fmt.Errorf("audit event %s: agent actor needs an agent id", e.EventType)
		}
		if *e.ActorAgentID <= 0 {
			return fmt.Errorf("audit event %s: agent id must be positive", e.EventType)
		}
	default:
		return fmt.Errorf("unknown actor kind %q", e.ActorKind)
	}
	if e.Payload != "" && !json.Valid([]byte(e.Payload)) {
		return fmt.Errorf("audit event %s: payload must be valid JSON", e.EventType)
	}
	return nil
}

// querySource is the read half of the database the trail queries need, so
// callers may hand in a *sql.DB or a transaction.
type querySource interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// recentLimit caps how many rows one trail read may return: the audit view
// narrows history with filters instead of scrolling without end.
const recentLimit = 200

// Entry is one audit record read back for display. CreatedAt keeps the
// database's TEXT timestamp, the convention the other read models follow.
type Entry struct {
	ID           int64
	ActorKind    ActorKind
	ActorAgentID *int64
	EventType    string
	Payload      string
	CreatedAt    string
}

// Filter narrows a trail read. Zero fields narrow nothing: EventType matches
// one event type exactly, ActorKind matches operator or agent, and Limit
// caps the row count (clamped to recentLimit).
type Filter struct {
	EventType string
	ActorKind ActorKind
	Limit     int
}

// Recent returns the company's audit trail, newest first, narrowed by f.
func Recent(ctx context.Context, qs querySource, companyID int64, f Filter) ([]Entry, error) {
	q := `SELECT id, actor_kind, actor_agent_id, event_type, payload, created_at
FROM audit_events WHERE company_id = ?`
	args := []any{companyID}
	if f.EventType != "" {
		q += ` AND event_type = ?`
		args = append(args, f.EventType)
	}
	if f.ActorKind != "" {
		q += ` AND actor_kind = ?`
		args = append(args, string(f.ActorKind))
	}
	q += ` ORDER BY id DESC LIMIT ?`
	limit := f.Limit
	if limit <= 0 || limit > recentLimit {
		limit = recentLimit
	}
	args = append(args, limit)
	rows, err := qs.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("read audit trail: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Entry
	for rows.Next() {
		var e Entry
		if err := rows.Scan(&e.ID, &e.ActorKind, &e.ActorAgentID, &e.EventType, &e.Payload, &e.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan audit event: %w", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read audit trail: %w", err)
	}
	return out, nil
}

// EventTypes lists the distinct event types recorded for a company in
// alphabetical order, so the audit view can offer them as filter choices.
func EventTypes(ctx context.Context, qs querySource, companyID int64) ([]string, error) {
	rows, err := qs.QueryContext(ctx,
		`SELECT DISTINCT event_type FROM audit_events WHERE company_id = ? ORDER BY event_type`, companyID)
	if err != nil {
		return nil, fmt.Errorf("read audit event types: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, fmt.Errorf("scan audit event type: %w", err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read audit event types: %w", err)
	}
	return out, nil
}
