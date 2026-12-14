package web

import (
	"bufio"
	"context"
	"database/sql"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/codentient/nereus/internal/events"
)

// TestHTMXRequestsGetFragments: a plain navigation receives the full
// page; an htmx request (HX-Request) receives only the content fragment,
// so live swaps replace the page body without the layout.
func TestHTMXRequestsGetFragments(t *testing.T) {
	srv := newTestServer(t)
	id := createCompany(t, srv, "Fragile Acme", "goal")
	path := "/companies/" + strconv.FormatInt(id, 10) + "/tasks"

	assert.Contains(t, body(t, get(t, srv, path)), "<!DOCTYPE html>")

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+path, nil)
	require.NoError(t, err)
	req.Header.Set("HX-Request", "true")
	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	frag := body(t, resp)
	assert.NotContains(t, frag, "<!DOCTYPE html>")
	assert.NotContains(t, frag, "<html")
}

// TestAuditPageShowsTrailAndFilters covers the audit view: the trail
// renders newest first with actor labels, the filters narrow it, and an
// empty result says so.
func TestAuditPageShowsTrailAndFilters(t *testing.T) {
	db := newTestStore(t)
	srv := newTestServerWithStore(t, db)
	id := createCompany(t, srv, "Auditable", "goal")
	base := "/companies/" + strconv.FormatInt(id, 10)

	resp := postForm(t, srv, base+"/ledger", url.Values{
		"kind": {"expense"}, "amount": {"12.50"}, "description": {"ink"},
	})
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)

	const rowMarker = `<span class="pill">`
	page := body(t, get(t, srv, base+"/audit"))
	assert.Contains(t, page, "company.created")
	assert.Contains(t, page, "ledger.recorded")
	assert.Contains(t, page, "operator")
	assert.Equal(t, 2, strings.Count(page, rowMarker), "one pill per trail row")

	byType := body(t, get(t, srv, base+"/audit?event_type=ledger.recorded"))
	assert.Equal(t, 1, strings.Count(byType, rowMarker), "the type filter narrows rows")
	assert.Contains(t, byType, "ink")

	byActor := body(t, get(t, srv, base+"/audit?actor=operator"))
	assert.Equal(t, 2, strings.Count(byActor, rowMarker))

	noAgent := body(t, get(t, srv, base+"/audit?actor=agent"))
	assert.Contains(t, noAgent, "No audit events match")

	notFound := get(t, srv, "/companies/99999/audit")
	require.Equal(t, http.StatusNotFound, notFound.StatusCode)
	_ = notFound.Body.Close()
}

// republish keeps announcing an event until the context is done: the SSE
// handler subscribes just after it writes its headers, so a single
// one-shot publish could race the subscription and be missed.
func republish(ctx context.Context, bus *events.Bus, e events.Event) {
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			default:
			}
			bus.Publish(e)
			time.Sleep(50 * time.Millisecond)
		}
	}()
}

// readFrame reads one SSE frame: the event line, then the data lines
// joined back into the payload, then the blank line that ends the frame.
func readFrame(t *testing.T, br *bufio.Reader) (name, data string) {
	t.Helper()
	line, err := br.ReadString('\n')
	require.NoError(t, err)
	name = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
	for {
		l, err := br.ReadString('\n')
		require.NoError(t, err)
		l = strings.TrimRight(l, "\r\n")
		if l == "" {
			return name, data
		}
		require.True(t, strings.HasPrefix(l, "data: "), "frame line without data prefix: %q", l)
		data += strings.TrimPrefix(l, "data: ") + "\n"
	}
}

// TestEventsStreamDeliversViewFragments: for every live view, a connected
// stream answers an announced change with a freshly rendered fragment —
// the view's content and no layout.
func TestEventsStreamDeliversViewFragments(t *testing.T) {
	for _, view := range []string{"tasks", "company", "org", "governance", "audit", "attention"} {
		t.Run(view, func(t *testing.T) {
			db := newTestStore(t)
			bus := events.New()
			srv := newTestServerWithStoreAndBus(t, db, bus)
			id := createCompany(t, srv, "Streamline", "goal")

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			endpoint := srv.URL + "/companies/" + strconv.FormatInt(id, 10) +
				"/events?view=" + view
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
			require.NoError(t, err)
			resp, err := srv.Client().Do(req)
			require.NoError(t, err)
			t.Cleanup(func() { _ = resp.Body.Close() })
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))

			republish(ctx, bus, events.Event{CompanyID: id, Kind: events.KindCompany})
			name, data := readFrame(t, bufio.NewReader(resp.Body))
			assert.Equal(t, string(events.KindCompany), name)
			assert.NotContains(t, data, "<!DOCTYPE html>", "the frame carries a fragment, not a page")
			if view == "company" {
				assert.Contains(t, data, "Streamline")
			}
		})
	}
}

// TestEventsStreamGuards: an unknown company is a 404, and a cross-origin
// page cannot hold the stream open.
func TestEventsStreamGuards(t *testing.T) {
	srv := newTestServer(t)
	id := createCompany(t, srv, "Guarded", "goal")
	base := "/companies/" + strconv.FormatInt(id, 10) + "/events?view=company"

	missing := get(t, srv, "/companies/99999/events?view=company")
	require.Equal(t, http.StatusNotFound, missing.StatusCode)
	_ = missing.Body.Close()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+base, nil)
	require.NoError(t, err)
	req.Header.Set("Origin", "https://evil.example")
	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
}

// TestEventsStreamSkipsUnrenderableViews: a view the server cannot render
// (a gone task, an unknown name, a malformed id) produces no frame — the
// next change resynchronizes the page.
func TestEventsStreamSkipsUnrenderableViews(t *testing.T) {
	for _, query := range []string{"task&task=99999", "bogus", "task&task=notanumber"} {
		t.Run(query, func(t *testing.T) {
			db := newTestStore(t)
			bus := events.New()
			srv := newTestServerWithStoreAndBus(t, db, bus)
			id := createCompany(t, srv, "Skippy", "goal")

			ctx, cancel := context.WithTimeout(t.Context(), 700*time.Millisecond)
			defer cancel()
			endpoint := srv.URL + "/companies/" + strconv.FormatInt(id, 10) + "/events?view=" + query
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
			require.NoError(t, err)
			resp, err := srv.Client().Do(req)
			require.NoError(t, err)
			t.Cleanup(func() { _ = resp.Body.Close() })
			require.Equal(t, http.StatusOK, resp.StatusCode)

			republish(ctx, bus, events.Event{CompanyID: id, Kind: events.KindTask})
			line, err := bufio.NewReader(resp.Body).ReadString('\n')
			assert.Error(t, err, "no frame should arrive for an unrenderable view")
			assert.Empty(t, strings.TrimSpace(line))
		})
	}
}

// TestMutationAnnouncesOnBus: committed mutations announce themselves on
// the change bus — the feed that drives the live views.
func TestMutationAnnouncesOnBus(t *testing.T) {
	db := newTestStore(t)
	bus := events.New()
	srv := newTestServerWithStoreAndBus(t, db, bus)
	feed, cancel := bus.Subscribe(0)
	defer cancel()

	id := createCompany(t, srv, "Announced", "goal")
	assert.Equal(t, events.Event{CompanyID: id, Kind: events.KindCompany}, nextEvent(t, feed))

	resp := postForm(t, srv, "/companies/"+strconv.FormatInt(id, 10)+"/ledger", url.Values{
		"kind": {"expense"}, "amount": {"3.00"}, "description": {"paper"},
	})
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	assert.Equal(t, events.Event{CompanyID: id, Kind: events.KindLedger}, nextEvent(t, feed))
}

// seedAuditSQL inserts one audit event directly, for labeling and filter
// cases the HTTP surface would take too many round trips to produce.
func seedAuditSQL(t *testing.T, db *sql.DB, companyID int64, actorKind string, agentID *int64, eventType string) {
	t.Helper()
	_, err := db.ExecContext(t.Context(),
		`INSERT INTO audit_events (company_id, actor_kind, actor_agent_id, event_type) VALUES (?, ?, ?, ?)`,
		companyID, actorKind, agentID, eventType)
	require.NoError(t, err)
}

// TestAuditPageLabelsAgentActors: an agent's events carry the agent's
// name while the chart still lists it, and fall back to the id once the
// agent is gone from the active roster.
func TestAuditPageLabelsAgentActors(t *testing.T) {
	db := newTestStore(t)
	srv := newTestServerWithStore(t, db)
	id := createCompany(t, srv, "Labeled", "goal")
	aria := seedAgentSQL(t, db, id, "Aria")
	bob := seedAgentSQL(t, db, id, "Bob")
	seedAuditSQL(t, db, id, "agent", &aria, "task.status_changed")
	seedAuditSQL(t, db, id, "agent", &bob, "run.skipped")
	// Bob leaves the active roster; labels are computed at render time, so
	// his events fall back to the id while Aria still shows her name.
	_, err := db.ExecContext(t.Context(),
		`UPDATE agents SET status = 'terminated' WHERE id = ?`, bob)
	require.NoError(t, err)

	page := body(t, get(t, srv, "/companies/"+strconv.FormatInt(id, 10)+"/audit"))
	assert.Contains(t, page, "Aria")
	assert.Contains(t, page, "agent #"+strconv.FormatInt(bob, 10))
}

// TestAuditPageStoreFailure: a dead store is a server error, not a blank
// page or a panic.
func TestAuditPageStoreFailure(t *testing.T) {
	db := newTestStore(t)
	srv := newTestServerWithStore(t, db)
	id := createCompany(t, srv, "Broken", "goal")
	require.NoError(t, db.Close())

	resp := get(t, srv, "/companies/"+strconv.FormatInt(id, 10)+"/audit")
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	_ = resp.Body.Close()
}

// TestEventsStreamStoreFailure: the stream refuses a company the store
// cannot confirm.
func TestEventsStreamStoreFailure(t *testing.T) {
	db := newTestStore(t)
	srv := newTestServerWithStore(t, db)
	id := createCompany(t, srv, "Gone", "goal")
	require.NoError(t, db.Close())

	resp := get(t, srv, "/companies/"+strconv.FormatInt(id, 10)+"/events?view=company")
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	_ = resp.Body.Close()
}

// nextEvent waits up to two seconds for one announced event.
func nextEvent(t *testing.T, feed <-chan events.Event) events.Event {
	t.Helper()
	select {
	case e := <-feed:
		return e
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for a bus event")
		return events.Event{}
	}
}
