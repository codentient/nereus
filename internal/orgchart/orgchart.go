// Package orgchart is the org capability: the domain model — agents in a
// company reporting tree — and the service that mutates it. Hiring,
// restructuring, and termination all happen here; every mutation records
// its audit event in the same transaction (design D7). The tree is kept
// cycle-free at the service boundary: a manager may never become one of
// its own descendants, and a terminated agent's reports move up.
package orgchart

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/codentient/nereus/internal/audit"
	"github.com/codentient/nereus/internal/store"
	"github.com/codentient/nereus/internal/tasks"
)

// ErrNotFound is returned when a company or agent id names nothing active
// in scope, so callers can answer with a 404.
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

// Status is an agent's place in the company: active agents appear in the
// org chart; terminated agents stay queryable but leave it.
type Status string

const (
	// StatusActive is a working agent.
	StatusActive Status = "active"
	// StatusTerminated is a departed agent: history remains, chart does not.
	StatusTerminated Status = "terminated"
)

// Agent is one member of a company: a role in the reporting tree plus the
// configuration its runs will use.
type Agent struct {
	ID           int64
	CompanyID    int64
	Name         string
	RoleTitle    string
	ManagerID    *int64
	Capabilities string
	Provider     string
	Model        string
	Instructions string
	Status       Status
	CreatedAt    string
	UpdatedAt    string
}

// Config is the editable part of an agent: its role description and the
// configuration its runs use.
type Config struct {
	RoleTitle    string
	Capabilities string
	Provider     string
	Model        string
	Instructions string
}

// Node is one agent in the tree, with its reports nested under it.
type Node struct {
	Agent    Agent
	Children []*Node
}

// Service is the org capability: the port between the web layer and the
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

// Hire adds an agent to the company under managerID (nil for the top of
// the tree, which is how a company's first agent is hired), recording
// agent.hired in the same transaction. Names are unique per company.
func (s *Service) Hire(ctx context.Context, companyID int64, name string, managerID *int64, cfg Config) (*Agent, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, invalid("agent needs a name")
	}
	if err := validateConfig(cfg); err != nil {
		return nil, err
	}
	var a Agent
	err := store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		if err := s.checkCompany(ctx, tx, companyID); err != nil {
			return err
		}
		var dup int
		row := tx.QueryRowContext(ctx, `SELECT 1 FROM agents WHERE company_id = ? AND name = ?`, companyID, name)
		switch err := row.Scan(&dup); {
		case errors.Is(err, sql.ErrNoRows):
			// Free name; the UNIQUE constraint stays as the backstop.
		case err != nil:
			return fmt.Errorf("check agent name: %w", err)
		default:
			return invalid("an agent named %q already works here", name)
		}
		if err := s.checkManager(ctx, tx, companyID, managerID); err != nil {
			return err
		}
		row = tx.QueryRowContext(ctx, `
			 INSERT INTO agents (company_id, name, role_title, manager_id, capabilities, provider, model, instructions)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			 RETURNING `+agentColumns,
			companyID, name, cfg.RoleTitle, managerID, cfg.Capabilities, cfg.Provider, cfg.Model, cfg.Instructions)
		if err := scanAgent(row, &a); err != nil {
			return fmt.Errorf("insert agent: %w", err)
		}
		return audit.Record(ctx, tx, audit.Event{
			CompanyID: companyID,
			ActorKind: audit.Operator,
			EventType: "agent.hired",
			Payload: payload(map[string]any{
				"id":         a.ID,
				"name":       a.Name,
				"role_title": a.RoleTitle,
				"manager_id": a.ManagerID,
				"provider":   a.Provider,
			}),
		})
	})
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// Tree returns the company's active agents as a forest ordered by name,
// roots first. A manager outside the active set never traps a report: it
// surfaces as a root rather than vanishing.
func (s *Service) Tree(ctx context.Context, companyID int64) ([]*Node, error) {
	agents, err := s.Members(ctx, companyID)
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]*Node, len(agents))
	for i := range agents {
		byID[agents[i].ID] = &Node{Agent: agents[i]}
	}
	var roots []*Node
	for i := range agents {
		n := byID[agents[i].ID]
		if agents[i].ManagerID != nil {
			if parent, ok := byID[*agents[i].ManagerID]; ok {
				parent.Children = append(parent.Children, n)
				continue
			}
		}
		roots = append(roots, n)
	}
	return roots, nil
}

// Members returns the company's active agents ordered by name: the member
// list, and the candidates a manager can be chosen from.
func (s *Service) Members(ctx context.Context, companyID int64) ([]Agent, error) {
	rows, err := s.db.QueryContext(ctx, agentSelect+`
		 WHERE company_id = ? AND status = 'active'
		 ORDER BY name
		 LIMIT 1000`, // keep one page's render bounded
		companyID)
	if err != nil {
		return nil, fmt.Errorf("list agents: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Agent
	for rows.Next() {
		var a Agent
		if err := scanAgent(rows, &a); err != nil {
			return nil, fmt.Errorf("scan agent: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// SetManager moves agentID under managerID (nil promotes it to the top of
// the tree), recording agent.manager_changed in the same transaction.
// The move is rejected when the new manager is the agent itself or one of
// its own descendants, which would close a cycle.
func (s *Service) SetManager(ctx context.Context, companyID, agentID int64, managerID *int64) error {
	return store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		target, err := s.getActive(ctx, tx, companyID, agentID)
		if err != nil {
			return err
		}
		if managerID != nil {
			if *managerID == agentID {
				return invalid("an agent cannot manage itself")
			}
			if err := s.checkManager(ctx, tx, companyID, managerID); err != nil {
				return err
			}
			if err := s.rejectsCycle(ctx, tx, agentID, *managerID); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `
			 UPDATE agents SET manager_id = ?, updated_at = datetime('now') WHERE id = ?`,
			managerID, agentID); err != nil {
			return fmt.Errorf("set manager: %w", err)
		}
		return audit.Record(ctx, tx, audit.Event{
			CompanyID: companyID,
			ActorKind: audit.Operator,
			EventType: "agent.manager_changed",
			Payload: payload(map[string]any{
				"id":             target.ID,
				"name":           target.Name,
				"old_manager_id": target.ManagerID,
				"new_manager_id": managerID,
			}),
		})
	})
}

// EditConfig replaces the agent's role description and run configuration,
// recording agent.config_changed in the same transaction. Past runs keep
// the configuration they ran with; this only applies to later ones.
func (s *Service) EditConfig(ctx context.Context, companyID, agentID int64, cfg Config) (*Agent, error) {
	if err := validateConfig(cfg); err != nil {
		return nil, err
	}
	var a Agent
	err := store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := s.getActive(ctx, tx, companyID, agentID); err != nil {
			return err
		}
		row := tx.QueryRowContext(ctx, `
			 UPDATE agents SET
			 	role_title = ?, capabilities = ?, provider = ?, model = ?, instructions = ?,
			 	updated_at = datetime('now')
			 WHERE id = ?
			 RETURNING `+agentColumns,
			cfg.RoleTitle, cfg.Capabilities, cfg.Provider, cfg.Model, cfg.Instructions, agentID)
		if err := scanAgent(row, &a); err != nil {
			return fmt.Errorf("edit agent config: %w", err)
		}
		return audit.Record(ctx, tx, audit.Event{
			CompanyID: companyID,
			ActorKind: audit.Operator,
			EventType: "agent.config_changed",
			Payload: payload(map[string]any{
				"id":           a.ID,
				"name":         a.Name,
				"role_title":   a.RoleTitle,
				"provider":     a.Provider,
				"model":        a.Model,
				"instructions": a.Instructions,
			}),
		})
	})
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// SetBudgetCap sets an agent's spending cap in cents; a nil cap removes
// it, and the agent is then never budget-exhausted. The cap is
// denominated in runs.cost_cents — the same unit the budget check
// enforces — and the change is recorded as agent.budget_cap_changed in
// the same transaction.
func (s *Service) SetBudgetCap(ctx context.Context, companyID, agentID int64, capCents *int64) error {
	if capCents != nil && *capCents < 0 {
		return invalid("a budget cap cannot be negative")
	}
	return store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		a, err := s.getActive(ctx, tx, companyID, agentID)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			 UPDATE agents SET budget_cap_cents = ?, updated_at = datetime('now')
			 WHERE id = ?`, capCents, agentID); err != nil {
			return fmt.Errorf("set agent budget cap: %w", err)
		}
		return audit.Record(ctx, tx, audit.Event{
			CompanyID: companyID,
			ActorKind: audit.Operator,
			EventType: "agent.budget_cap_changed",
			Payload: payload(map[string]any{
				"id":        a.ID,
				"name":      a.Name,
				"cap_cents": capCents,
			}),
		})
	})
}

// Terminate removes an agent from the active chart, recording
// agent.terminated in the same transaction. Its reports move up to its own
// manager so the tree stays whole, and its open tasks become unassigned
// and flagged for the operator. History — tasks, runs, audit — stays.
func (s *Service) Terminate(ctx context.Context, companyID, agentID int64) error {
	return store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		target, err := s.getActive(ctx, tx, companyID, agentID)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			 UPDATE agents SET status = 'terminated', updated_at = datetime('now') WHERE id = ?`,
			agentID); err != nil {
			return fmt.Errorf("terminate agent: %w", err)
		}
		// A terminated agent has no heartbeat: the schedule would keep
		// enqueueing wakes for an agent that can no longer work.
		if _, err := tx.ExecContext(ctx, `DELETE FROM schedules WHERE agent_id = ?`, agentID); err != nil {
			return fmt.Errorf("drop heartbeat schedule: %w", err)
		}
		moved, err := tx.ExecContext(ctx, `
			 UPDATE agents SET manager_id = ?, updated_at = datetime('now')
			 WHERE manager_id = ? AND status = 'active'`,
			target.ManagerID, agentID)
		if err != nil {
			return fmt.Errorf("reassign reports: %w", err)
		}
		reports, err := moved.RowsAffected()
		if err != nil {
			return fmt.Errorf("count reassigned reports: %w", err)
		}
		affected, err := s.openTaskIDs(ctx, tx, agentID)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			 UPDATE tasks SET assignee_agent_id = NULL, assignee_is_operator = 0,
			 	needs_attention = 1, updated_at = datetime('now')
			 WHERE assignee_agent_id = ? AND status IN (`+placeholders(len(tasks.OpenStatuses))+`)`,
			append([]any{agentID}, anySlice(tasks.OpenStatuses)...)...); err != nil {
			return fmt.Errorf("unassign tasks: %w", err)
		}
		// The unassignment is a reassignment per task, so each one is
		// audited on the task's own trail, not just on the agent's.
		for _, taskID := range affected {
			if err := audit.Record(ctx, tx, audit.Event{
				CompanyID: companyID,
				ActorKind: audit.Operator,
				EventType: "task.assigned",
				Payload: payload(map[string]any{
					"task_id": taskID,
					"from":    target.Name,
					"to":      "",
				}),
			}); err != nil {
				return err
			}
		}
		return audit.Record(ctx, tx, audit.Event{
			CompanyID: companyID,
			ActorKind: audit.Operator,
			EventType: "agent.terminated",
			Payload: payload(map[string]any{
				"id":                 target.ID,
				"name":               target.Name,
				"reassigned_reports": reports,
				"unassigned_tasks":   len(affected),
			}),
		})
	})
}

// openTaskIDs lists the agent's open tasks: the ones termination unassigns.
func (s *Service) openTaskIDs(ctx context.Context, src querySource, agentID int64) ([]int64, error) {
	rows, err := src.QueryContext(ctx, `
		 SELECT id FROM tasks WHERE assignee_agent_id = ? AND status IN (`+placeholders(len(tasks.OpenStatuses))+`)
		 ORDER BY id`,
		append([]any{agentID}, anySlice(tasks.OpenStatuses)...)...)
	if err != nil {
		return nil, fmt.Errorf("list agent tasks: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan agent task: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// getActive returns the agent as long as it is active in the company;
// anything else — missing, terminated, or another company's agent — is
// ErrNotFound, so cross-company ids answer with a 404.
func (s *Service) getActive(ctx context.Context, src querySource, companyID, agentID int64) (*Agent, error) {
	var a Agent
	row := src.QueryRowContext(ctx, agentSelect+`
		 WHERE id = ? AND company_id = ? AND status = 'active'`, agentID, companyID)
	if err := scanAgent(row, &a); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("get agent: %w", err)
	}
	return &a, nil
}

// GetAgent returns one agent of the company by id, whatever its status;
// anything else — missing or another company's — is ErrNotFound. The
// runtime reads an agent's run configuration through this and decides
// whether a terminated agent still wakes.
func (s *Service) GetAgent(ctx context.Context, companyID, agentID int64) (*Agent, error) {
	var a Agent
	row := s.db.QueryRowContext(ctx, agentSelect+`
		 WHERE id = ? AND company_id = ?`, agentID, companyID)
	if err := scanAgent(row, &a); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("get agent: %w", err)
	}
	return &a, nil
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

// checkManager rejects a manager the tree may not use: one from another
// company or one that is no longer active.
func (s *Service) checkManager(ctx context.Context, src querySource, companyID int64, managerID *int64) error {
	if managerID == nil {
		return nil
	}
	if _, err := s.getActive(ctx, src, companyID, *managerID); err != nil {
		if errors.Is(err, ErrNotFound) {
			return invalid("the manager must be an active agent of this company")
		}
		return err
	}
	return nil
}

// rejectsCycle walks up from the proposed manager; reaching the agent on
// the way means the move would point an agent into its own subtree. The
// visited set keeps a corrupted chain from looping forever.
func (s *Service) rejectsCycle(ctx context.Context, src querySource, agentID, managerID int64) error {
	visited := map[int64]bool{}
	cur := managerID
	for cur != 0 && !visited[cur] {
		visited[cur] = true
		var next sql.NullInt64
		row := src.QueryRowContext(ctx, `SELECT manager_id FROM agents WHERE id = ?`, cur)
		if err := row.Scan(&next); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("walk manager chain: %w", err)
		}
		if next.Valid && next.Int64 == agentID {
			return invalid("that manager is one of this agent's own reports")
		}
		if !next.Valid {
			return nil
		}
		cur = next.Int64
	}
	return nil
}

// validateConfig requires every configured field: an agent without a role,
// capabilities, provider, model, or instructions is not hireable.
func validateConfig(cfg Config) error {
	for _, f := range []struct{ name, v string }{
		{"role title", cfg.RoleTitle},
		{"capabilities", cfg.Capabilities},
		{"provider", cfg.Provider},
		{"model", cfg.Model},
		{"instructions", cfg.Instructions},
	} {
		if strings.TrimSpace(f.v) == "" {
			return invalid("agent needs a %s", f.name)
		}
	}
	return nil
}

// agentColumns is the shared column list for agent reads and RETURNING.
const agentColumns = `id, company_id, name, role_title, manager_id, capabilities,
	provider, model, instructions, status, created_at, updated_at`

const agentSelect = `SELECT ` + agentColumns + ` FROM agents`

// scanAgent fills a Agent from any row source.
func scanAgent(row interface {
	Scan(dest ...any) error
}, a *Agent) error {
	return row.Scan(&a.ID, &a.CompanyID, &a.Name, &a.RoleTitle, &a.ManagerID,
		&a.Capabilities, &a.Provider, &a.Model, &a.Instructions, &a.Status,
		&a.CreatedAt, &a.UpdatedAt)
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

// payload marshals v to JSON for an audit event. v is always plain
// JSON-able values, so a marshal failure cannot occur; an empty payload is
// valid per the audit contract anyway.
func payload(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
