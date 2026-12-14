package runner

import (
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/codentient/nereus/internal/store"

	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/session/sessiontestsuite"
)

// TestSessionServiceConformance runs the ADK conformance battery against
// the SQL session service: every contract the runner relies on — scoped
// state, event round trips, ID assignment, filters — is checked by the
// suite, so a contract break goes red here.
func TestSessionServiceConformance(t *testing.T) {
	sessiontestsuite.RunServiceTests(t, sessiontestsuite.SuiteOptions{
		SupportsUserProvidedSessionID: true,
		ProvidesServerAssignedEventID: true,
		AppName:                       appName,
	}, func(t *testing.T) session.Service {
		db, err := store.Open(t.Context(), t.TempDir())
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		return NewSQLSessions(db)
	})
}

func openSessions(t *testing.T) (session.Service, *sql.DB) {
	t.Helper()
	db, err := store.Open(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return NewSQLSessions(db), db
}

func TestSessionServiceValidatesRequests(t *testing.T) {
	svc, _ := openSessions(t)
	ctx := t.Context()

	_, err := svc.Create(ctx, &session.CreateRequest{UserID: "u1"})
	assert.ErrorContains(t, err, "app_name and user_id are required")
	_, err = svc.Get(ctx, &session.GetRequest{AppName: appName, UserID: "u1"})
	assert.ErrorContains(t, err, "app_name, user_id, and session_id are required")
	_, err = svc.List(ctx, &session.ListRequest{})
	assert.ErrorContains(t, err, "app_name is required")
	err = svc.Delete(ctx, &session.DeleteRequest{AppName: appName})
	assert.ErrorContains(t, err, "app_name, user_id, and session_id are required")

	created, err := svc.Create(ctx, &session.CreateRequest{AppName: appName, UserID: "u1", SessionID: "s1"})
	require.NoError(t, err)

	err = svc.AppendEvent(ctx, nil, &session.Event{})
	assert.ErrorContains(t, err, "nil session")
	err = svc.AppendEvent(ctx, created.Session, nil)
	assert.ErrorContains(t, err, "nil event")

	// Partial events are not persisted and not an error.
	require.NoError(t, svc.AppendEvent(ctx, created.Session, &session.Event{Partial: true}))
	got, err := svc.Get(ctx, &session.GetRequest{AppName: appName, UserID: "u1", SessionID: "s1"})
	require.NoError(t, err)
	assert.Equal(t, 0, got.Session.Events().Len())

	// Appending to a session that was deleted reports not-found.
	require.NoError(t, svc.Delete(ctx, &session.DeleteRequest{AppName: appName, UserID: "u1", SessionID: "s1"}))
	err = svc.AppendEvent(ctx, created.Session, &session.Event{})
	assert.ErrorIs(t, err, session.ErrNotFound)

	_, err = svc.Get(ctx, &session.GetRequest{AppName: appName, UserID: "u1", SessionID: "s1"})
	assert.ErrorIs(t, err, session.ErrNotFound)
}

func TestSessionServiceStateScopesMerge(t *testing.T) {
	svc, db := openSessions(t)
	ctx := t.Context()

	// App and user state are written through one session's event delta and
	// must surface on a different session of the same app/user, with the
	// session scope winning over both.
	first, err := svc.Create(ctx, &session.CreateRequest{AppName: appName, UserID: "u1", SessionID: "s1"})
	require.NoError(t, err)
	second, err := svc.Create(ctx, &session.CreateRequest{AppName: appName, UserID: "u1", SessionID: "s2"})
	require.NoError(t, err)

	err = svc.AppendEvent(ctx, first.Session, &session.Event{
		Actions: session.EventActions{StateDelta: map[string]any{
			"plain":                     "session-one",
			session.KeyPrefixApp + "a":  "app",
			session.KeyPrefixUser + "u": "user",
		}},
	})
	require.NoError(t, err)

	got, err := svc.Get(ctx, &session.GetRequest{AppName: appName, UserID: "u1", SessionID: "s2"})
	require.NoError(t, err)
	state := got.Session.State()
	v, err := state.Get(session.KeyPrefixApp + "a")
	require.NoError(t, err)
	assert.Equal(t, "app", v)
	v, err = state.Get(session.KeyPrefixUser + "u")
	require.NoError(t, err)
	assert.Equal(t, "user", v)
	_, err = state.Get("plain")
	assert.ErrorIs(t, err, session.ErrStateKeyNotExist, "session state does not leak across sessions")

	// The user scope is per user: another user sees the app state but not
	// the first user's user-state.
	_, err = svc.Create(ctx, &session.CreateRequest{AppName: appName, UserID: "u2", SessionID: "s3"})
	require.NoError(t, err)
	got, err = svc.Get(ctx, &session.GetRequest{AppName: appName, UserID: "u2", SessionID: "s3"})
	require.NoError(t, err)
	_, err = got.Session.State().Get(session.KeyPrefixUser + "u")
	assert.ErrorIs(t, err, session.ErrStateKeyNotExist)

	// Temp keys never persist.
	require.NoError(t, svc.AppendEvent(ctx, second.Session, &session.Event{
		Actions: session.EventActions{StateDelta: map[string]any{session.KeyPrefixTemp + "t": "gone"}},
	}))
	got, err = svc.Get(ctx, &session.GetRequest{AppName: appName, UserID: "u1", SessionID: "s2"})
	require.NoError(t, err)
	_, err = got.Session.State().Get(session.KeyPrefixTemp + "t")
	assert.ErrorIs(t, err, session.ErrStateKeyNotExist)

	var stateRows int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM adk_state`).Scan(&stateRows))
	assert.Equal(t, 3, stateRows, "app, user, and one session key; temp never persists")
}

func TestSessionServiceEventFilters(t *testing.T) {
	svc, _ := openSessions(t)
	ctx := t.Context()
	created, err := svc.Create(ctx, &session.CreateRequest{AppName: appName, UserID: "u1", SessionID: "s1"})
	require.NoError(t, err)

	for range 3 {
		require.NoError(t, svc.AppendEvent(ctx, created.Session, &session.Event{Author: "user"}))
	}

	got, err := svc.Get(ctx, &session.GetRequest{
		AppName: appName, UserID: "u1", SessionID: "s1", NumRecentEvents: 2,
	})
	require.NoError(t, err)
	assert.Equal(t, 2, got.Session.Events().Len())

	got, err = svc.Get(ctx, &session.GetRequest{AppName: appName, UserID: "u1", SessionID: "s1", ExcludeEvents: true})
	require.NoError(t, err)
	assert.Equal(t, 0, got.Session.Events().Len())

	listed, err := svc.List(ctx, &session.ListRequest{AppName: appName, UserID: "u1"})
	require.NoError(t, err)
	require.Len(t, listed.Sessions, 1)
	assert.Equal(t, 3, listed.Sessions[0].Events().Len())
}

func TestSessionServiceStateSnapshotSet(t *testing.T) {
	svc, _ := openSessions(t)
	ctx := t.Context()
	created, err := svc.Create(ctx, &session.CreateRequest{
		AppName: appName, UserID: "u1", SessionID: "s1", State: map[string]any{"k": "v"},
	})
	require.NoError(t, err)
	state := created.Session.State()
	v, err := state.Get("k")
	require.NoError(t, err)
	assert.Equal(t, "v", v)
	require.NoError(t, state.Set("k2", 2))
	v, err = state.Get("k2")
	require.NoError(t, err)
	assert.Equal(t, 2, v)

	// The state snapshot iterates everything stored.
	var count int
	for range state.All() {
		count++
	}
	assert.Equal(t, 2, count)

	// Events index and iterate in append order.
	require.NoError(t, svc.AppendEvent(ctx, created.Session, &session.Event{Author: "user"}))
	require.NoError(t, svc.AppendEvent(ctx, created.Session, &session.Event{Author: "model"}))
	got, err := svc.Get(ctx, &session.GetRequest{AppName: appName, UserID: "u1", SessionID: "s1"})
	require.NoError(t, err)
	events := got.Session.Events()
	require.Equal(t, 2, events.Len())
	assert.Equal(t, "user", events.At(0).Author)
	var authors []string
	for ev := range events.All() {
		authors = append(authors, ev.Author)
	}
	assert.Equal(t, []string{"user", "model"}, authors)
}

func TestSessionServiceAssignsEventIDInPlace(t *testing.T) {
	svc, db := openSessions(t)
	ctx := t.Context()
	created, err := svc.Create(ctx, &session.CreateRequest{AppName: appName, UserID: "u1", SessionID: "s1"})
	require.NoError(t, err)

	ev := &session.Event{Author: "user"}
	require.NoError(t, svc.AppendEvent(ctx, created.Session, ev))
	assert.NotEmpty(t, ev.ID, "the caller's event gets its ID in place")

	// The stored event carries the same ID after a round trip.
	var raw string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT event FROM adk_events LIMIT 1`).Scan(&raw))
	var stored session.Event
	require.NoError(t, json.Unmarshal([]byte(raw), &stored))
	assert.Equal(t, ev.ID, stored.ID)
}

func TestSessionServiceDatabaseErrorsSurface(t *testing.T) {
	svc, db := openSessions(t)
	ctx := t.Context()
	created, err := svc.Create(ctx, &session.CreateRequest{AppName: appName, UserID: "u1", SessionID: "s1"})
	require.NoError(t, err)

	_, err = db.ExecContext(ctx, `DROP TABLE adk_sessions`)
	require.NoError(t, err)

	_, err = svc.Create(ctx, &session.CreateRequest{AppName: appName, UserID: "u2", SessionID: "s2"})
	assert.Error(t, err)
	_, err = svc.Get(ctx, &session.GetRequest{AppName: appName, UserID: "u1", SessionID: "s1"})
	assert.Error(t, err)
	_, err = svc.List(ctx, &session.ListRequest{AppName: appName, UserID: "u1"})
	assert.Error(t, err)
	assert.Error(t, svc.Delete(ctx, &session.DeleteRequest{AppName: appName, UserID: "u1", SessionID: "s1"}))
	assert.Error(t, svc.AppendEvent(ctx, created.Session, &session.Event{}))
}

func TestSessionServiceCorruptStateSurfaces(t *testing.T) {
	svc, db := openSessions(t)
	ctx := t.Context()
	created, err := svc.Create(ctx, &session.CreateRequest{
		AppName: appName, UserID: "u1", SessionID: "s1", State: map[string]any{"k": "v"},
	})
	require.NoError(t, err)

	_, err = db.ExecContext(ctx, `UPDATE adk_state SET value = 'garbage'`)
	require.NoError(t, err)

	_, err = svc.Get(ctx, &session.GetRequest{AppName: appName, UserID: "u1", SessionID: "s1"})
	assert.ErrorContains(t, err, "decode state")
	_, err = svc.List(ctx, &session.ListRequest{AppName: appName, UserID: "u1"})
	assert.ErrorContains(t, err, "decode state")
	_ = created
}

func TestSessionServiceCorruptEventSurfaces(t *testing.T) {
	svc, db := openSessions(t)
	ctx := t.Context()
	created, err := svc.Create(ctx, &session.CreateRequest{AppName: appName, UserID: "u1", SessionID: "s1"})
	require.NoError(t, err)
	require.NoError(t, svc.AppendEvent(ctx, created.Session, &session.Event{Author: "user"}))

	_, err = db.ExecContext(ctx, `UPDATE adk_events SET event = 'garbage'`)
	require.NoError(t, err)

	_, err = svc.Get(ctx, &session.GetRequest{AppName: appName, UserID: "u1", SessionID: "s1"})
	assert.ErrorContains(t, err, "decode event")
	_, err = svc.List(ctx, &session.ListRequest{AppName: appName, UserID: "u1"})
	assert.ErrorContains(t, err, "decode event")
}

func TestSessionServiceCorruptTimestampSurfaces(t *testing.T) {
	svc, db := openSessions(t)
	ctx := t.Context()
	created, err := svc.Create(ctx, &session.CreateRequest{AppName: appName, UserID: "u1", SessionID: "s1"})
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE adk_sessions SET updated_at = 'garbage'`)
	require.NoError(t, err)

	_, err = svc.Get(ctx, &session.GetRequest{AppName: appName, UserID: "u1", SessionID: "s1"})
	assert.ErrorContains(t, err, "parse updated_at")
	_, err = svc.List(ctx, &session.ListRequest{AppName: appName, UserID: "u1"})
	assert.ErrorContains(t, err, "parse updated_at")
	_ = created
}

func TestSessionServiceDroppedTablesSurface(t *testing.T) {
	t.Run("state", func(t *testing.T) {
		svc, db := openSessions(t)
		ctx := t.Context()
		created, err := svc.Create(ctx, &session.CreateRequest{AppName: appName, UserID: "u1", SessionID: "s1"})
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, `DROP TABLE adk_state`)
		require.NoError(t, err)

		_, err = svc.Get(ctx, &session.GetRequest{AppName: appName, UserID: "u1", SessionID: "s1"})
		assert.ErrorContains(t, err, "load state")
		err = svc.AppendEvent(ctx, created.Session, &session.Event{
			Actions: session.EventActions{StateDelta: map[string]any{"k": "v"}},
		})
		assert.ErrorContains(t, err, "write state")
	})
	t.Run("events", func(t *testing.T) {
		svc, db := openSessions(t)
		ctx := t.Context()
		created, err := svc.Create(ctx, &session.CreateRequest{AppName: appName, UserID: "u1", SessionID: "s1"})
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, `DROP TABLE adk_events`)
		require.NoError(t, err)

		err = svc.AppendEvent(ctx, created.Session, &session.Event{})
		assert.ErrorContains(t, err, "next seq")
		_, err = svc.Get(ctx, &session.GetRequest{AppName: appName, UserID: "u1", SessionID: "s1"})
		assert.ErrorContains(t, err, "load events")
	})
}

func TestSessionServiceEventAfterFilter(t *testing.T) {
	svc, _ := openSessions(t)
	ctx := t.Context()
	created, err := svc.Create(ctx, &session.CreateRequest{AppName: appName, UserID: "u1", SessionID: "s1"})
	require.NoError(t, err)
	require.NoError(t, svc.AppendEvent(ctx, created.Session, &session.Event{
		Author: "user", Timestamp: time.Now(),
	}))

	// Events at or after the cut survive; earlier ones do not. Events are
	// kept in append order, so the filter tests each one individually.
	got, err := svc.Get(ctx, &session.GetRequest{
		AppName: appName, UserID: "u1", SessionID: "s1", After: time.Now().Add(-time.Hour),
	})
	require.NoError(t, err)
	assert.Equal(t, 1, got.Session.Events().Len())

	got, err = svc.Get(ctx, &session.GetRequest{
		AppName: appName, UserID: "u1", SessionID: "s1", After: time.Now().Add(time.Hour),
	})
	require.NoError(t, err)
	assert.Equal(t, 0, got.Session.Events().Len())
}

func TestSessionServiceStateScopeWriteErrors(t *testing.T) {
	cases := []struct{ name, prefix string }{
		{"app", "app:"}, {"user", "user:"}, {"session", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, db := openSessions(t)
			ctx := t.Context()
			created, err := svc.Create(ctx, &session.CreateRequest{AppName: appName, UserID: "u1", SessionID: "s1"})
			require.NoError(t, err)
			assert.False(t, created.Session.LastUpdateTime().IsZero())

			_, err = db.ExecContext(ctx, `DROP TABLE adk_state`)
			require.NoError(t, err)
			err = svc.AppendEvent(ctx, created.Session, &session.Event{
				Author:  "user",
				Actions: session.EventActions{StateDelta: map[string]any{tc.prefix + "k": "v"}},
			})
			assert.ErrorContains(t, err, "write state")
		})
	}
}

func TestSessionServiceUnmappableState(t *testing.T) {
	svc, _ := openSessions(t)
	ctx := t.Context()

	// A channel cannot be stored as JSON: Create fails when writing state.
	_, err := svc.Create(ctx, &session.CreateRequest{
		AppName: appName, UserID: "u1", SessionID: "s1",
		State: map[string]any{"bad": make(chan int)},
	})
	assert.ErrorContains(t, err, "encode state")

	created, err := svc.Create(ctx, &session.CreateRequest{AppName: appName, UserID: "u1", SessionID: "s2"})
	require.NoError(t, err)
	// The same value riding an event delta fails at event encoding.
	err = svc.AppendEvent(ctx, created.Session, &session.Event{
		Author:  "user",
		Actions: session.EventActions{StateDelta: map[string]any{"bad": make(chan int)}},
	})
	assert.ErrorContains(t, err, "encode event")
}

func TestSessionServiceAppendUpdatesInMemorySession(t *testing.T) {
	svc, _ := openSessions(t)
	ctx := t.Context()
	created, err := svc.Create(ctx, &session.CreateRequest{AppName: appName, UserID: "u1", SessionID: "s1"})
	require.NoError(t, err)

	// The ADK runner holds this object and reads Events() and State() from it
	// after every append without reloading, so each append must be visible in
	// memory, not only in the database.
	require.NoError(t, svc.AppendEvent(ctx, created.Session, &session.Event{Author: "user"}))
	assert.Equal(t, 1, created.Session.Events().Len(), "the appended event is visible without a reload")

	require.NoError(t, svc.AppendEvent(ctx, created.Session, &session.Event{
		Author:  "model",
		Actions: session.EventActions{StateDelta: map[string]any{"k": "v"}},
	}))
	assert.Equal(t, 2, created.Session.Events().Len())
	v, err := created.Session.State().Get("k")
	require.NoError(t, err)
	assert.Equal(t, "v", v, "the state delta is visible without a reload")
}
