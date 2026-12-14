package runner

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/codentient/nereus/internal/store"

	"google.golang.org/adk/v2/platform"
	"google.golang.org/adk/v2/session"
)

// appName is the ADK app name every Nereus session is stored under.
const appName = "nereus"

// timeLayout is the format SQLite's datetime functions produce.
const timeLayout = "2006-01-02 15:04:05"

// NewSQLSessions returns a session.Service backed by the SQLite database:
// sessions, events, and scoped state persist across restarts, so a retried
// run resumes with the agent's conversation context.
func NewSQLSessions(db *sql.DB) session.Service {
	return &sqlSessions{db: db}
}

type sqlSessions struct{ db *sql.DB }

// Create stores a new session with its initial state. A client-provided
// session ID is honored; an empty one is generated.
func (s *sqlSessions) Create(ctx context.Context, req *session.CreateRequest) (*session.CreateResponse, error) {
	if req.AppName == "" || req.UserID == "" {
		return nil, fmt.Errorf("session: app_name and user_id are required, got app_name: %q, user_id: %q",
			req.AppName, req.UserID)
	}
	id := req.SessionID
	if id == "" {
		id = platform.NewUUID(ctx)
	}
	err := store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		var one int
		err := tx.QueryRowContext(ctx, `
			SELECT 1 FROM adk_sessions WHERE app_name = ? AND user_id = ? AND session_id = ?`,
			req.AppName, req.UserID, id).Scan(&one)
		switch {
		case err == nil:
			return fmt.Errorf("session: %q already exists", id)
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("session: check existence: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO adk_sessions (app_name, user_id, session_id) VALUES (?, ?, ?)`,
			req.AppName, req.UserID, id); err != nil {
			return fmt.Errorf("session: create: %w", err)
		}
		return writeState(ctx, tx, req.AppName, req.UserID, id, req.State)
	})
	if err != nil {
		return nil, err
	}
	// The new session's state is the merge: app- and user-scoped keys from
	// other sessions are part of what this session sees from the start.
	state, err := s.loadState(ctx, req.AppName, req.UserID, id)
	if err != nil {
		return nil, err
	}
	return &session.CreateResponse{Session: &sqlSession{
		app: req.AppName, user: req.UserID, id: id, state: state, updated: time.Now().UTC(),
	}}, nil
}

// Get returns the session with its merged state and events. State scopes
// merge app < user < session, so a session key shadows a user key of the
// same name.
func (s *sqlSessions) Get(ctx context.Context, req *session.GetRequest) (*session.GetResponse, error) {
	if req.AppName == "" || req.UserID == "" || req.SessionID == "" {
		return nil, fmt.Errorf("session: app_name, user_id, and session_id are required, "+
			"got app_name: %q, user_id: %q, session_id: %q", req.AppName, req.UserID, req.SessionID)
	}
	var updated string
	err := s.db.QueryRowContext(ctx, `
		SELECT updated_at FROM adk_sessions WHERE app_name = ? AND user_id = ? AND session_id = ?`,
		req.AppName, req.UserID, req.SessionID).Scan(&updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: %q", session.ErrNotFound, req.SessionID)
	}
	if err != nil {
		return nil, fmt.Errorf("session: get %q: %w", req.SessionID, err)
	}
	state, err := s.loadState(ctx, req.AppName, req.UserID, req.SessionID)
	if err != nil {
		return nil, err
	}
	events, err := s.loadEvents(ctx, req)
	if err != nil {
		return nil, err
	}
	lastUpdate, err := time.Parse(timeLayout, updated)
	if err != nil {
		return nil, fmt.Errorf("session: parse updated_at %q: %w", updated, err)
	}
	return &session.GetResponse{Session: &sqlSession{
		app: req.AppName, user: req.UserID, id: req.SessionID,
		state: state, events: events, updated: lastUpdate,
	}}, nil
}

// List returns sessions ordered by last update time ascending, so the last
// element is the most recently active one. An empty UserID lists every
// user's sessions of the app.
func (s *sqlSessions) List(ctx context.Context, req *session.ListRequest) (*session.ListResponse, error) {
	if req.AppName == "" {
		return nil, fmt.Errorf("session: app_name is required, got app_name: %q", req.AppName)
	}
	query := `SELECT session_id, user_id, updated_at FROM adk_sessions WHERE app_name = ?`
	args := []any{req.AppName}
	if req.UserID != "" {
		query += ` AND user_id = ?`
		args = append(args, req.UserID)
	}
	query += ` ORDER BY updated_at, user_id, session_id`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("session: list: %w", err)
	}
	defer func() { _ = rows.Close() }()

	// Drain the rows first: the pool holds one connection, so loading state
	// and events per session while this cursor is open would deadlock.
	type listed struct{ user, id, updated string }
	var entries []listed
	for rows.Next() {
		var e listed
		if err := rows.Scan(&e.id, &e.user, &e.updated); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("session: list scan: %w", err)
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("session: list: %w", err)
	}
	_ = rows.Close()

	var sessions []session.Session
	for _, e := range entries {
		state, err := s.loadState(ctx, req.AppName, e.user, e.id)
		if err != nil {
			return nil, err
		}
		events, err := s.loadEvents(ctx, &session.GetRequest{
			AppName: req.AppName, UserID: e.user, SessionID: e.id,
		})
		if err != nil {
			return nil, err
		}
		lastUpdate, err := time.Parse(timeLayout, e.updated)
		if err != nil {
			return nil, fmt.Errorf("session: parse updated_at %q: %w", e.updated, err)
		}
		sessions = append(sessions, &sqlSession{
			app: req.AppName, user: e.user, id: e.id,
			state: state, events: events, updated: lastUpdate,
		})
	}
	return &session.ListResponse{Sessions: sessions}, nil
}

// Delete removes the session with its events and session-scoped state.
// App- and user-scoped state is shared and survives. Deleting a session
// that does not exist is a no-op.
func (s *sqlSessions) Delete(ctx context.Context, req *session.DeleteRequest) error {
	if req.AppName == "" || req.UserID == "" || req.SessionID == "" {
		return fmt.Errorf("session: app_name, user_id, and session_id are required, "+
			"got app_name: %q, user_id: %q, session_id: %q", req.AppName, req.UserID, req.SessionID)
	}
	return store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		for _, q := range []string{
			`DELETE FROM adk_events WHERE app_name = ? AND user_id = ? AND session_id = ?`,
			`DELETE FROM adk_state WHERE app_name = ? AND scope = 'session' AND user_id = ? AND session_id = ?`,
			`DELETE FROM adk_sessions WHERE app_name = ? AND user_id = ? AND session_id = ?`,
		} {
			if _, err := tx.ExecContext(ctx, q, req.AppName, req.UserID, req.SessionID); err != nil {
				return fmt.Errorf("session: delete: %w", err)
			}
		}
		return nil
	})
}

// AppendEvent stores the event and applies its state delta to the scoped
// state. Events that arrive without an ID get one, on the caller's event
// in place. Partial events are not persisted. Temporary ("temp:") state
// keys are trimmed from the stored event: they describe one invocation
// and must not outlive it.
func (s *sqlSessions) AppendEvent(ctx context.Context, curSession session.Session, event *session.Event) error {
	if curSession == nil {
		return errors.New("session: nil session")
	}
	if event == nil {
		return errors.New("session: nil event")
	}
	if event.Partial {
		return nil
	}
	sess, ok := curSession.(*sqlSession)
	if !ok {
		return fmt.Errorf("session: unexpected session type %T for session %q", curSession, curSession.ID())
	}
	if event.ID == "" {
		event.ID = platform.NewUUID(ctx)
	}
	app, user, id := sess.AppName(), sess.UserID(), sess.ID()

	if err := store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		var one int
		err := tx.QueryRowContext(ctx, `
			SELECT 1 FROM adk_sessions WHERE app_name = ? AND user_id = ? AND session_id = ?`,
			app, user, id).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: %q", session.ErrNotFound, id)
		}
		if err != nil {
			return fmt.Errorf("session: check existence: %w", err)
		}

		var nextSeq int
		if err := tx.QueryRowContext(ctx, `
			SELECT COALESCE(MAX(seq), -1) + 1 FROM adk_events WHERE app_name = ? AND user_id = ? AND session_id = ?`,
			app, user, id).Scan(&nextSeq); err != nil {
			return fmt.Errorf("session: next seq: %w", err)
		}

		stored, err := encodeStoredEvent(event)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO adk_events (app_name, user_id, session_id, seq, event) VALUES (?, ?, ?, ?, ?)`,
			app, user, id, nextSeq, stored); err != nil {
			return fmt.Errorf("session: append event: %w", err)
		}
		if err := writeState(ctx, tx, app, user, id, event.Actions.StateDelta); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE adk_sessions SET updated_at = datetime('now') WHERE app_name = ? AND user_id = ? AND session_id = ?`,
			app, user, id); err != nil {
			return fmt.Errorf("session: touch updated_at: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	// Mirror the event into the in-memory snapshot the caller holds: the ADK
	// runner reads Events() and State() from this same object after appending
	// and never reloads, so without this the next model call would build an
	// empty conversation.
	sess.applyEvent(event)
	return nil
}

// trimTempDelta returns event with temporary state keys removed from its
// delta. Temporary keys are runtime-only: they are never persisted and must
// not ride in a stored event. If no temporary keys are present the event is
// returned unchanged.
func trimTempDelta(event *session.Event) *session.Event {
	if len(event.Actions.StateDelta) == 0 {
		return event
	}
	delta := make(map[string]any, len(event.Actions.StateDelta))
	trimmed := false
	for k, v := range event.Actions.StateDelta {
		if strings.HasPrefix(k, session.KeyPrefixTemp) {
			trimmed = true
			continue
		}
		delta[k] = v
	}
	if !trimmed {
		return event
	}
	stored := *event
	stored.Actions.StateDelta = delta
	return &stored
}

// encodeStoredEvent JSON-encodes the event for storage, with temporary
// state keys trimmed from its delta. The caller's event is not modified.
func encodeStoredEvent(event *session.Event) (string, error) {
	b, err := json.Marshal(trimTempDelta(event))
	if err != nil {
		return "", fmt.Errorf("session: encode event: %w", err)
	}
	return string(b), nil
}

// loadState merges the app, user, and session state scopes, session keys
// winning.
func (s *sqlSessions) loadState(ctx context.Context, app, user, id string) (map[string]any, error) {
	merged := map[string]any{}
	scopes := []struct{ scope, u, s string }{
		{"app", "", ""},
		{"user", user, ""},
		{"session", user, id},
	}
	for _, sc := range scopes {
		rows, err := s.db.QueryContext(ctx, `
			SELECT key, value FROM adk_state WHERE app_name = ? AND scope = ? AND user_id = ? AND session_id = ?`,
			app, sc.scope, sc.u, sc.s)
		if err != nil {
			return nil, fmt.Errorf("session: load state: %w", err)
		}
		for rows.Next() {
			var k, v string
			if err := rows.Scan(&k, &v); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("session: load state scan: %w", err)
			}
			var val any
			if err := json.Unmarshal([]byte(v), &val); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("session: decode state %q: %w", k, err)
			}
			merged[k] = val
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("session: load state: %w", err)
		}
		_ = rows.Close()
	}
	return merged, nil
}

// loadEvents returns the session's events in append order, applying the
// request's filters: ExcludeEvents drops them all, NumRecentEvents keeps
// only the tail in append order, and After keeps events at or after the
// time. Events are tested individually rather than binary-searched: they
// are kept in append order, which need not be timestamp order.
func (s *sqlSessions) loadEvents(ctx context.Context, req *session.GetRequest) ([]*session.Event, error) {
	if req.ExcludeEvents {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT event FROM adk_events WHERE app_name = ? AND user_id = ? AND session_id = ? ORDER BY seq`,
		req.AppName, req.UserID, req.SessionID)
	if err != nil {
		return nil, fmt.Errorf("session: load events: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var events []*session.Event
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("session: load events scan: %w", err)
		}
		var ev session.Event
		if err := json.Unmarshal([]byte(raw), &ev); err != nil {
			return nil, fmt.Errorf("session: decode event: %w", err)
		}
		if !req.After.IsZero() && ev.Timestamp.Before(req.After) {
			continue
		}
		events = append(events, &ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("session: load events: %w", err)
	}
	if req.NumRecentEvents > 0 && len(events) > req.NumRecentEvents {
		events = events[len(events)-req.NumRecentEvents:]
	}
	return events, nil
}

// writeState upserts state keys into their scope rows. Temporary keys are
// never persisted.
func writeState(ctx context.Context, tx *sql.Tx, app, user, id string, state map[string]any) error {
	for k, v := range state {
		switch {
		case strings.HasPrefix(k, session.KeyPrefixTemp):
			continue
		case strings.HasPrefix(k, session.KeyPrefixApp):
			if err := upsertState(ctx, tx, app, "app", "", "", k, v); err != nil {
				return err
			}
		case strings.HasPrefix(k, session.KeyPrefixUser):
			if err := upsertState(ctx, tx, app, "user", user, "", k, v); err != nil {
				return err
			}
		default:
			if err := upsertState(ctx, tx, app, "session", user, id, k, v); err != nil {
				return err
			}
		}
	}
	return nil
}

func upsertState(ctx context.Context, tx *sql.Tx, app, scope, user, id, key string, value any) error {
	b, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("session: encode state %q: %w", key, err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO adk_state (app_name, scope, user_id, session_id, key, value)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (app_name, scope, user_id, session_id, key) DO UPDATE SET value = excluded.value`,
		app, scope, user, id, key, string(b)); err != nil {
		return fmt.Errorf("session: write state %q: %w", key, err)
	}
	return nil
}

// sqlSession is one stored session: its scoped state and its events. The ADK
// runner holds one of these for the whole run and reads Events() and State()
// from it after every AppendEvent without reloading, so AppendEvent must
// mirror each event back into it; mu guards the mutable fields.
type sqlSession struct {
	app     string
	user    string
	id      string
	mu      sync.Mutex
	state   map[string]any
	events  []*session.Event
	updated time.Time
}

func (s *sqlSession) ID() string      { return s.id }
func (s *sqlSession) AppName() string { return s.app }
func (s *sqlSession) UserID() string  { return s.user }

func (s *sqlSession) State() session.State { return &sqlState{mu: &s.mu, values: s.state} }

func (s *sqlSession) Events() session.Events {
	s.mu.Lock()
	defer s.mu.Unlock()
	return sqlEvents(slices.Clone(s.events))
}

func (s *sqlSession) LastUpdateTime() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.updated
}

// applyEvent mirrors an appended event into the live snapshot: the state delta
// is merged in and the event joins the list with temporary keys trimmed. This
// is what makes each turn visible to the runner's next model call, which reads
// this same object instead of reloading from the database.
func (s *sqlSession) applyEvent(event *session.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if event.Actions.StateDelta != nil {
		if s.state == nil {
			s.state = make(map[string]any)
		}
		maps.Copy(s.state, event.Actions.StateDelta)
	}
	s.events = append(s.events, trimTempDelta(event))
	if !event.Timestamp.IsZero() {
		s.updated = event.Timestamp
	}
}

// sqlState is a live view of a session's merged state, guarded by the owning
// session's mutex. Set updates it in place; persistence happens when the state
// rides an event's delta through AppendEvent, the way ADK flows state changes.
type sqlState struct {
	mu     *sync.Mutex
	values map[string]any
}

func (st *sqlState) Get(key string) (any, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	v, ok := st.values[key]
	if !ok {
		return nil, session.ErrStateKeyNotExist
	}
	return v, nil
}

func (st *sqlState) Set(key string, value any) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.values[key] = value
	return nil
}

func (st *sqlState) All() iter.Seq2[string, any] {
	st.mu.Lock()
	snapshot := maps.Clone(st.values)
	st.mu.Unlock()
	return maps.All(snapshot)
}

// sqlEvents is an ordered event list.
type sqlEvents []*session.Event

func (evs sqlEvents) All() iter.Seq[*session.Event] { return slices.Values(evs) }
func (evs sqlEvents) Len() int                      { return len(evs) }
func (evs sqlEvents) At(i int) *session.Event       { return evs[i] }
